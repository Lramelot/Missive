package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
)

func encryptedBackend(t *testing.T, fn func(rec *threadRec)) (*MetaBackend, *syncBuffer, *taskRecorder) {
	t.Helper()
	b, buf, rec := recordingBackend(t)
	b.ensureE2EEThread(archiveChat())
	if fn != nil {
		b.store.UpdateThread(testPeerID, fn)
	}
	return b, buf, rec
}

func receiveText(b *MetaBackend, sender, id, text string, at time.Time) {
	b.handleFBMessage(archiveText(archiveChat(), sender, id, text, at).evt)
}

func peerRec(b *MetaBackend) threadRec {
	rec, _ := b.store.Thread(testPeerID)
	return rec
}

func encryptedRow(activity, read int64) *table.LSTable {
	return &table.LSTable{LSUpdateOrInsertThread: []*table.LSUpdateOrInsertThread{{
		ThreadKey: testPeer, ThreadType: table.ENCRYPTED_OVER_WA_ONE_TO_ONE, LastActivityTimestampMs: activity, LastReadWatermarkTimestampMs: read,
	}}}
}

func hybridRow(activity, read int64) *table.LSTable {
	return &table.LSTable{LSVerifyHybridThreadExists: []*table.LSVerifyHybridThreadExists{{
		ThreadKey: testLegacyFB, ThreadJID: testPeer, ThreadType: table.ENCRYPTED_OVER_WA_ONE_TO_ONE, LastActivityTimestampMS: activity, LastReadWatermarkTimestampMS: read,
	}}}
}

func readSelf(b *MetaBackend, at time.Time, ids ...string) {
	b.handleWAReceipt(&events.Receipt{
		MessageSource: waTypes.MessageSource{Chat: archiveChat(), Sender: waTypes.NewJID(testSelf, waTypes.MessengerServer)},
		MessageIDs:    ids,
		Timestamp:     at,
		Type:          waTypes.ReceiptTypeReadSelf,
	})
}

func TestOfflineMessagesAreCountedUnread(t *testing.T) {
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	b, _, _ := encryptedBackend(t, func(rec *threadRec) {
		rec.LastReadMS, rec.LastActivityMS = base.UnixMilli(), base.UnixMilli()
	})
	at := func(i int) time.Time { return base.Add(time.Duration(i) * time.Minute) }
	b.applyArchive(testPeerID, []archiveItem{archiveText(archiveChat(), testPeerID, "old", "x", at(-1))})
	for i := range 5 {
		receiveText(b, testPeerID, fmt.Sprintf("m%d", i), "x", at(i+1))
	}
	b.recordNewMessage(Message{ID: "sys", ThreadID: testPeerID, TimestampMS: at(5).UnixMilli(), System: true, Text: "x"}, false)
	b.recordNewMessage(Message{ID: "del", ThreadID: testPeerID, TimestampMS: at(5).UnixMilli(), Deleted: true}, false)
	if n := peerRec(b).UnreadCount; n != 5 {
		t.Fatalf("5 messages received while away must count, got %d", n)
	}
	for name, tbl := range map[string]*table.LSTable{"list": encryptedRow(at(5).UnixMilli(), base.UnixMilli()), "hybrid": hybridRow(at(5).UnixMilli(), base.UnixMilli())} {
		b.handleTable(tbl, modeHistory)
		if n := peerRec(b).UnreadCount; n != 5 {
			t.Fatalf("%s row must keep the count, got %d", name, n)
		}
	}
	readSelf(b, at(2))
	if n := peerRec(b).UnreadCount; n != 3 {
		t.Fatalf("a partial read must leave 3 messages, got %d", n)
	}
	b.handleTable(hybridRow(at(5).UnixMilli(), at(3).UnixMilli()), modeHistory)
	if n := peerRec(b).UnreadCount; n != 2 {
		t.Fatalf("a newer mark in the list must leave 2 messages, got %d", n)
	}
	b.handleTable(&table.LSTable{LSMarkThreadReadV2: []*table.LSMarkThreadReadV2{{ThreadKey: testPeer, LastReadWatermarkTimestampMs: at(4).UnixMilli() + 999}}}, modeLive)
	if n := peerRec(b).UnreadCount; n != 1 {
		t.Fatalf("a partial Facebook read must leave 1 message, got %d", n)
	}
	b.handleTable(encryptedRow(at(5).UnixMilli()+543, at(5).UnixMilli()+543), modeHistory)
	if n := peerRec(b).UnreadCount; n != 0 {
		t.Fatalf("a full read must clear the count, got %d", n)
	}
}

func TestUnreadIsNotGuessedWithoutAReadMark(t *testing.T) {
	b, _, _ := encryptedBackend(t, nil)
	base := time.Now().Add(-time.Hour)
	for i := range 3 {
		receiveText(b, testPeerID, fmt.Sprintf("m%d", i), "x", base.Add(time.Duration(i)*time.Minute))
	}
	if n := peerRec(b).UnreadCount; n != 0 {
		t.Fatalf("a thread without a read mark must not count its history, got %d", n)
	}
	b.handleTable(encryptedRow(base.Add(2*time.Minute).UnixMilli(), 0), modeHistory)
	if n := peerRec(b).UnreadCount; n != 1 {
		t.Fatalf("the list row must flag the thread once, got %d", n)
	}
}

func TestActivityBeyondTheReadMarkIsUnreadWithoutItsMessage(t *testing.T) {
	b, _, _ := encryptedBackend(t, func(rec *threadRec) { rec.LastReadMS = readBaseMS })
	for _, tbl := range []*table.LSTable{encryptedRow(readBaseMS+60_000, readBaseMS), hybridRow(readBaseMS+60_000, readBaseMS)} {
		b.store.UpdateThread(testPeerID, func(rec *threadRec) { rec.UnreadCount = 0 })
		b.handleTable(tbl, modeHistory)
		if n := peerRec(b).UnreadCount; n != 1 {
			t.Fatalf("an unseen activity must be unread, got %d", n)
		}
	}
	readSelf(b, time.UnixMilli(readBaseMS+30_000))
	if n := peerRec(b).UnreadCount; n != 1 {
		t.Fatalf("a read below the activity must keep the thread unread, got %d", n)
	}
}

func TestServerUnreadCountIsKept(t *testing.T) {
	b, _, _ := recordingBackend(t)
	row := func(read, unread int64) *table.LSTable {
		return &table.LSTable{LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{{
			ThreadKey: 5, ThreadType: table.ONE_TO_ONE, LastActivityTimestampMs: readBaseMS + 9000, LastReadWatermarkTimestampMs: read, UnreadMessageCount: unread,
		}}}
	}
	unread := func() int { rec, _ := b.store.Thread("5"); return rec.UnreadCount }
	b.handleTable(row(readBaseMS, 4), modeHistory)
	if unread() != 4 {
		t.Fatalf("the server count must be used, got %d", unread())
	}
	putIncoming(b, "5", "mid.$a", "7", readBaseMS+8000)
	putIncoming(b, "5", "mid.$b", "7", readBaseMS+9000)
	b.store.UpdateThread("5", func(rec *threadRec) {
		rec.readUpTo(readBaseMS + 8000)
		rec.UnreadCount = 1
	})
	b.handleTable(row(readBaseMS, 4), modeHistory)
	if unread() != 1 {
		t.Fatalf("a count older than the local read must be ignored, got %d", unread())
	}
	b.handleTable(row(readBaseMS+8000, 4), modeHistory)
	b.handleTable(row(readBaseMS+8000, 0), modeHistory)
	if unread() != 4 {
		t.Fatalf("a row without a new mark must not change the count, got %d", unread())
	}
	b.handleTable(row(readBaseMS+8500, 0), modeHistory)
	if unread() != 1 {
		t.Fatalf("a newer mark must recount, got %d", unread())
	}
}

func TestUpsertedMessagesRefreshTheThread(t *testing.T) {
	b, buf, _ := recordingBackend(t)
	now := time.Now().UnixMilli()
	b.store.PutMessage(Message{ID: "mid.$old", ThreadID: "5", SenderID: "7", TimestampMS: now - 3_600_000, Text: "vieux"})
	b.store.UpdateThread("5", func(rec *threadRec) {
		rec.Snippet, rec.SnippetMS, rec.LastActivityMS, rec.LastReadMS = "vieux", now-3_600_000, now-3_600_000, now-3_600_000
	})
	b.handleTable(&table.LSTable{
		LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{ThreadKey: 5, MinTimestampMs: now - 7_200_000, MaxTimestampMs: now - 30_000, HasMoreBefore: true}},
		LSUpsertMessage: []*table.LSUpsertMessage{
			{ThreadKey: 5, MessageId: "mid.$older", TimestampMs: now - 7_200_000, SenderId: 7, Text: "ancien"},
			{ThreadKey: 5, MessageId: "mid.$new", TimestampMs: now - 30_000, SenderId: 7, Text: "nouveau"},
		},
	}, modeLive)
	view, _ := b.store.ThreadView("5")
	if view.Snippet != "nouveau" || view.UnreadCount != 1 || view.LastActivityMS != now-30_000 {
		t.Fatalf("the thread must follow the loaded messages: %q unread=%d", view.Snippet, view.UnreadCount)
	}
	if len(eventsOf(t, buf, EventThreads)) != 1 || len(eventsOf(t, buf, EventMessage)) != 0 {
		t.Fatal("a page must refresh the thread without announcing a live message")
	}
}

func TestOwnLastMessageKeepsTheThreadRead(t *testing.T) {
	sec := time.Now().Truncate(time.Second)
	b, _, _ := encryptedBackend(t, nil)
	receiveText(b, testSelf, "mine", "depuis mon telephone", sec)
	for _, tbl := range []*table.LSTable{encryptedRow(sec.UnixMilli()+543, sec.UnixMilli()-60_000), hybridRow(sec.UnixMilli()+543, sec.UnixMilli()-60_000)} {
		b.handleTable(tbl, modeHistory)
		if n := peerRec(b).UnreadCount; n != 0 {
			t.Fatalf("my own last message must not make the thread unread, got %d", n)
		}
	}
	b.handleTable(encryptedRow(sec.UnixMilli()+1500, sec.UnixMilli()-60_000), modeHistory)
	if n := peerRec(b).UnreadCount; n != 1 {
		t.Fatalf("an activity one second later comes from someone else, got %d", n)
	}
	receiveText(b, testSelf, "mine2", "encore", sec.Add(1800*time.Millisecond))
	b.handleTable(encryptedRow(sec.UnixMilli()+2100, sec.UnixMilli()-60_000), modeHistory)
	if n := peerRec(b).UnreadCount; n != 0 {
		t.Fatalf("an activity 300 ms after my message is my message, got %d", n)
	}
	now := time.Now().UnixMilli()
	putIncoming(b, "5", "mid.$before", "7", now-1000)
	b.handleTable(&table.LSTable{
		LSUpdateOrInsertThread: []*table.LSUpdateOrInsertThread{{ThreadKey: 5, ThreadType: table.ONE_TO_ONE, LastActivityTimestampMs: now, LastReadWatermarkTimestampMs: now - 60_000}},
		LSInsertMessage:        []*table.LSInsertMessage{{ThreadKey: 5, MessageId: "mid.$mine", TimestampMs: now, SenderId: 999, Text: "x"}},
	}, modeLive)
	if rec, _ := b.store.Thread("5"); rec.UnreadCount != 0 {
		t.Fatalf("my message delivered with its thread row must leave it read, got %d", rec.UnreadCount)
	}
}

func TestReplyInTheSecondOfMyMessageIsUnread(t *testing.T) {
	sec := time.Now().Truncate(time.Second)
	for name, offsets := range map[string][2]time.Duration{
		"rounded": {0, 0},
		"mixed":   {200 * time.Millisecond, 0},
		"precise": {200 * time.Millisecond, 700 * time.Millisecond},
	} {
		b, _, _ := encryptedBackend(t, nil)
		receiveText(b, testSelf, "mine", "moi", sec.Add(offsets[0]))
		receiveText(b, testPeerID, "reply", "lui", sec.Add(offsets[1]))
		if n := peerRec(b).UnreadCount; n != 1 {
			t.Fatalf("%s: the reply must be unread, got %d", name, n)
		}
		b.handleTable(encryptedRow(sec.UnixMilli()+offsets[1].Milliseconds(), sec.UnixMilli()-60_000), modeHistory)
		if n := peerRec(b).UnreadCount; n != 1 {
			t.Fatalf("%s: the list row must keep the reply unread, got %d", name, n)
		}
	}
}

func TestReadingAReplyOfTheSameMillisecondClearsIt(t *testing.T) {
	b, _, _ := recordingBackend(t)
	now := time.Now().UnixMilli()
	b.recordNewMessage(Message{ID: "mid.$mine", ThreadID: "5", SenderID: testSelf, IsOutgoing: true, Text: "x", TimestampMS: now}, true)
	b.recordNewMessage(Message{ID: "mid.$reply", ThreadID: "5", SenderID: "7", Text: "x", TimestampMS: now}, true)
	if rec, _ := b.store.Thread("5"); rec.UnreadCount != 1 {
		t.Fatalf("the reply must be unread, got %d", rec.UnreadCount)
	}
	if err := b.MarkRead(context.Background(), "5"); err != nil {
		t.Fatal(err)
	}
	b.handleTable(&table.LSTable{LSUpdateOrInsertThread: []*table.LSUpdateOrInsertThread{{ThreadKey: 5, ThreadType: table.ONE_TO_ONE, LastActivityTimestampMs: now}}}, modeHistory)
	if rec, _ := b.store.Thread("5"); rec.UnreadCount != 0 {
		t.Fatalf("a read reply must stay read, got %d", rec.UnreadCount)
	}
}

func TestMessageReceivedWhileMarkingReadStaysUnread(t *testing.T) {
	base := time.Now().Truncate(time.Second)
	b, _, _ := encryptedBackend(t, func(rec *threadRec) {
		rec.UnreadCount, rec.LastActivityMS = 1, base.Add(-10*time.Second).UnixMilli()
	})
	putIncoming(b, testPeerID, "a", testPeerID, base.Add(-10*time.Second).UnixMilli())
	b.waReadFn = func(ctx context.Context, chat, sender waTypes.JID, ids []waTypes.MessageID) error {
		receiveText(b, testPeerID, "b", "arrive pendant l'envoi", base.Add(-time.Second))
		receiveText(b, testPeerID, "c", "aussi", base)
		return nil
	}
	if err := b.MarkRead(context.Background(), testPeerID); err != nil {
		t.Fatal(err)
	}
	if rec := peerRec(b); rec.UnreadCount != 2 || rec.LastReadMS >= base.UnixMilli() {
		t.Fatalf("the new messages were never read, got %d unread", rec.UnreadCount)
	}
}

func TestRefusedReceiptHoldsTheReadMark(t *testing.T) {
	ts := time.Now().Add(-time.Minute).Truncate(time.Second).UnixMilli()
	b, _, rec := encryptedBackend(t, func(r *threadRec) { r.UnreadCount, r.LastActivityMS = 1, ts })
	reads := recordWAReads(b)
	reads.fail = func(waTypes.JID) error { return errors.New("encrypted chat connection is not available") }
	putIncoming(b, testPeerID, "m1", testPeerID, ts)
	if err := b.MarkRead(context.Background(), testPeerID); err == nil {
		t.Fatal("the failure must reach the app")
	}
	if r := peerRec(b); r.UnreadCount != 0 || r.LastReadMS != ts || r.PendingReadMS != ts || len(markReadTasks(rec)) != 0 {
		t.Fatalf("the local read must apply and Facebook must wait: %+v with %d tasks", r, len(markReadTasks(rec)))
	}
	b.handleTable(&table.LSTable{LSMarkThreadReadV2: []*table.LSMarkThreadReadV2{{ThreadKey: testPeer, LastReadWatermarkTimestampMs: ts + 999}}}, modeLive)
	reads.fail = nil
	if err := b.MarkRead(context.Background(), testPeerID); err != nil {
		t.Fatal(err)
	}
	calls := reads.snapshot()
	if len(calls) != 2 || !slices.Equal(calls[1].ids, []string{"m1"}) {
		t.Fatalf("the receipt must survive the Facebook echo: %+v", calls)
	}
	if b.readPending(testPeerID) {
		t.Fatal("a sent read must not stay pending")
	}
}

func TestKeptReadIsReplayedUpToItsOwnMark(t *testing.T) {
	base := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	b, _, rec := encryptedBackend(t, nil)
	ts := base.UnixMilli()
	putIncoming(b, testPeerID, "seen", testPeerID, ts)
	b.store.UpdateThread(testPeerID, func(r *threadRec) { r.UnreadCount, r.LastActivityMS = 1, ts })
	reads := recordWAReads(b)
	reads.fail = func(waTypes.JID) error { return errors.New("offline") }
	if err := b.MarkRead(context.Background(), testPeerID); err == nil {
		t.Fatal("the failure must reach the app")
	}
	receiveText(b, testPeerID, "unseen", "x", base.Add(5*time.Minute))
	b.replayReads()
	if !b.readPending(testPeerID) || len(markReadTasks(rec)) != 0 {
		t.Fatal("a failed replay must keep the mark for the next connection")
	}
	if err := b.store.Save(b.path(cacheFile)); err != nil {
		t.Fatal(err)
	}
	if err := b.store.Load(b.path(cacheFile)); err != nil {
		t.Fatal(err)
	}
	reads.fail = nil
	cli := offlineE2EE(t, b)
	b.handleWAEvent(context.Background(), nil, cli, &events.Connected{})
	waitFor(t, 5*time.Second, func() bool { return !b.readPending(testPeerID) })
	calls := reads.snapshot()
	if last := calls[len(calls)-1]; len(calls) != 3 || !slices.Equal(last.ids, []string{"seen"}) {
		t.Fatalf("only what was on screen must be read: %+v", calls)
	}
	want := socket.ThreadMarkReadTask{ThreadId: testPeer, LastReadWatermarkTs: ts + 999, SyncGroup: 95}
	if tasks := markReadTasks(rec); len(tasks) != 1 || tasks[0] != want {
		t.Fatalf("the watermark must stop at the kept mark: %+v", tasks)
	}
	if r := peerRec(b); r.UnreadCount != 1 {
		t.Fatalf("the unseen message must stay unread, got %d", r.UnreadCount)
	}
	b.replayReads()
	if len(reads.snapshot()) != 3 {
		t.Fatal("a sent mark must not be replayed again")
	}
}

func TestMissedMessagesAreFlagged(t *testing.T) {
	base := time.Now().Add(-time.Hour).Truncate(time.Second)
	at := func(i int) time.Time { return base.Add(time.Duration(i) * time.Minute) }
	b, buf, _ := encryptedBackend(t, func(rec *threadRec) { rec.LastReadMS = base.UnixMilli() })
	flags := func() []bool {
		var out []bool
		for _, event := range backfilledEvents(t, buf) {
			out = append(out, event.Missed)
		}
		return out
	}
	receiveText(b, testPeerID, "m1", "x", at(1))
	receiveText(b, testSelf, "m2", "x", at(2))
	b.latestPageFn = func(ctx context.Context, rec threadRec) pageResult {
		b.applyArchive(rec.ID, []archiveItem{archiveText(archiveChat(), testPeerID, "m3", "x", at(3))})
		return pageResult{ok: true}
	}
	b.runCatchUp(context.Background(), peerRec(b), b.generation())
	b.latestPageFn = func(ctx context.Context, rec threadRec) pageResult {
		b.applyArchive(rec.ID, []archiveItem{archiveText(archiveChat(), testPeerID, "m0", "x", at(0))})
		return pageResult{ok: true}
	}
	b.runCatchUp(context.Background(), peerRec(b), b.generation())
	b.olderPageFn = func(ctx context.Context, rec threadRec, beforeMS int64, count int) bool {
		b.applyArchive(rec.ID, []archiveItem{archiveText(archiveChat(), testPeerID, "p", "x", at(-9))})
		return true
	}
	b.runBackfill(context.Background(), peerRec(b), 0, 1, b.generation())
	if got := flags(); !slices.Equal(got, []bool{true, false, true, false, false}) {
		t.Fatalf("only new incoming messages are missed, got %v for %v", got, backfilledIDs(t, buf))
	}
}

func TestMissedFacebookMessagesAreFlaggedOnce(t *testing.T) {
	b, buf, _ := recordingBackend(t)
	now := time.Now().UnixMilli()
	page := func(key int64, id string, ts int64) *table.LSTable {
		return &table.LSTable{
			LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{ThreadKey: key, MinTimestampMs: ts, MaxTimestampMs: ts}},
			LSUpsertMessage:         []*table.LSUpsertMessage{{ThreadKey: key, MessageId: id, TimestampMs: ts, SenderId: 7, Text: "x"}},
		}
	}
	missed := func() bool {
		all := backfilledEvents(t, buf)
		return all[len(all)-1].Missed
	}
	b.handleTable(page(5, "mid.$first", now-600_000), modeHistory)
	if missed() {
		t.Fatal("the first page of a thread is not a missed message")
	}
	b.handleTable(page(5, "mid.$second", now-300_000), modeHistory)
	if !missed() {
		t.Fatal("a message received outside live must be flagged")
	}
	b.latestPageFn = func(ctx context.Context, rec threadRec) pageResult {
		b.handleTable(page(5, "mid.$fourth", now-100_000), modeHistory)
		return pageResult{ok: true, oldestMS: now - 100_000, oldestID: "mid.$fourth", hasMore: true}
	}
	b.pageBeforeFn = func(ctx context.Context, rec threadRec, ref Message) pageResult {
		b.handleTable(page(5, "mid.$third", now-200_000), modeHistory)
		return pageResult{ok: true, oldestMS: now - 200_000, oldestID: "mid.$third"}
	}
	b.stubSleep(func(ctx context.Context, d time.Duration) bool { return ctx.Err() == nil })
	before := len(backfilledEvents(t, buf))
	b.backfills.Store("5|latest", true)
	rec, _ := b.store.Thread("5")
	b.runCatchUp(context.Background(), rec, b.generation())
	if _, stored := b.store.FindMessage("mid.$third"); !stored {
		t.Fatal("the second page must be read")
	}
	flagged := 0
	for _, event := range backfilledEvents(t, buf)[before:] {
		if event.Missed {
			flagged++
		}
	}
	if flagged != 1 {
		t.Fatalf("a catch-up must be flagged once, got %d", flagged)
	}
}

func TestMessageDeliveredDuringTheCatchUpIsFlaggedOnce(t *testing.T) {
	base := time.Now().Add(-time.Hour)
	b, buf, _ := encryptedBackend(t, nil)
	putIncoming(b, testPeerID, "old", testPeerID, base.UnixMilli())
	b.latestPageFn = func(ctx context.Context, rec threadRec) pageResult {
		receiveText(b, testPeerID, "m1", "x", base.Add(time.Minute))
		return pageResult{ok: true}
	}
	b.runCatchUp(context.Background(), peerRec(b), b.generation())
	if all := backfilledEvents(t, buf); len(all) != 2 || !all[0].Missed || all[1].Missed {
		t.Fatalf("the message must be flagged once: %+v", all)
	}
}

func TestFirstRestoreIsNotMissed(t *testing.T) {
	base := time.Now().Add(-time.Hour)
	fake := &windowHistory{pageSize: historyPageSize}
	for i := range 3 {
		fake.items = append(fake.items, archiveText(archiveChat(), testPeerID, fmt.Sprintf("m%d", i), "x", base.Add(time.Duration(i)*time.Minute)))
	}
	for _, restoring := range []bool{true, false} {
		b, buf := archiveBackend(t, fake, base.Add(2*time.Minute))
		b.applyArchive(testPeerID, fake.items[:1])
		var err error
		if restoring {
			err = b.RestoreHistory(context.Background(), testPIN)
		} else {
			err = b.applyHistory(context.Background(), fake, b.e2eeThreads())
		}
		all := backfilledEvents(t, buf)
		if err != nil || len(all) != 1 || all[0].Missed == restoring {
			t.Fatalf("restoring=%v: %v %+v", restoring, err, all)
		}
	}
}
