package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	waTypes "go.mau.fi/whatsmeow/types"

	"go.mau.fi/mautrix-meta/pkg/messagix/securehistory"
	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
)

func lsHistoryTable(msgs []Message, more bool) *table.LSTable {
	first, last := msgs[0], msgs[len(msgs)-1]
	tbl := &table.LSTable{LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{
		ThreadKey: 5, MinTimestampMs: first.TimestampMS, MinMessageId: first.ID, MaxTimestampMs: last.TimestampMS, HasMoreBefore: more,
	}}}
	for _, m := range msgs {
		tbl.LSUpsertMessage = append(tbl.LSUpsertMessage, &table.LSUpsertMessage{ThreadKey: 5, MessageId: m.ID, TimestampMs: m.TimestampMS, SenderId: 7, Text: "x"})
	}
	return tbl
}

func TestOlderPageDoesNotAnswerTheCatchUp(t *testing.T) {
	b, _, p := gapBackend(t, 60)
	loadedClient(t, b)
	b.latestPageFn, b.pageBeforeFn = nil, nil
	asked := make(chan socket.Task, 20)
	b.taskFn = func(_ context.Context, tasks ...socket.Task) (*table.LSTable, error) {
		asked <- tasks[0]
		return nil, nil
	}
	answer := func(task socket.Task) {
		older := p.msgs
		if before, ok := task.(*socket.FetchMessagesTask); ok {
			older = p.msgs[:slices.IndexFunc(p.msgs, func(m Message) bool { return m.TimestampMS >= before.ReferenceTimestampMs })]
		}
		start := max(0, len(older)-historyPageSize)
		b.handleTable(lsHistoryTable(older[start:], start > 0), modeHistory)
	}
	rec, _ := b.store.Thread("5")
	go b.fetchOlderPage(context.Background(), rec, 0, 20)
	scroll := <-asked
	done := make(chan threadRec)
	go func() { done <- catchUpNow(b, "5") }()
	var early []socket.Task
	select {
	case task := <-asked:
		early = append(early, task)
	case <-time.After(100 * time.Millisecond):
	}
	answer(scroll)
	for _, task := range early {
		answer(task)
	}
	for {
		select {
		case task := <-asked:
			answer(task)
		case rec := <-done:
			if got := b.store.MessageCount("5"); rec.GapFloorMS != 0 || got != len(p.msgs) {
				t.Fatalf("the answer to a scroll-back must not close the gap: floor %d, %d of %d messages", rec.GapFloorMS, got, len(p.msgs))
			}
			return
		}
	}
}

func TestWaitingHistoryRequestStopsWithItsContext(t *testing.T) {
	b, _, _ := gapBackend(t, 1)
	client := loadedClient(t, b)
	asked := make(chan struct{}, 2)
	b.taskFn = func(ctx context.Context, tasks ...socket.Task) (*table.LSTable, error) {
		asked <- struct{}{}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	first, stopFirst := context.WithCancel(context.Background())
	defer stopFirst()
	go b.requestHistory(first, client, "5", &socket.CreateThreadTask{ThreadFBID: 5, SyncGroup: 1})
	<-asked
	second, stopSecond := context.WithCancel(context.Background())
	stopSecond()
	if page := b.requestHistory(second, client, "5", &socket.CreateThreadTask{ThreadFBID: 5, SyncGroup: 1}); page.ok || len(asked) != 0 {
		t.Fatal("a cancelled request must not wait for its turn")
	}
}

type partialHistory struct {
	failingHistory
	broken map[string]error
}

func (f *partialHistory) FetchPage(ctx context.Context, device *securehistory.Device, chat waTypes.JID, selfID int64, beforeMS int64, count int) (*historyPage, error) {
	page, err := f.failingHistory.FetchPage(ctx, device, chat, selfID, beforeMS, count)
	if broken := cmp.Or(f.broken[chat.User], ctx.Err()); broken != nil {
		return nil, broken
	}
	return page, err
}

func TestOnlyTheFailedThreadsAreReadAgain(t *testing.T) {
	fake := &partialHistory{broken: map[string]error{"1000": errors.New("archive thread was not found"), "1001": errors.New("offline")}}
	b, client, _ := historySyncBackend(t, fake)
	b.store.RemoveThread(testPeerID)
	now := time.Now().UnixMilli()
	for i := range 68 {
		id := fmt.Sprint(1000 + i)
		b.ensureE2EEThread(waTypes.NewJID(id, waTypes.MessengerServer))
		b.store.PutMessage(Message{ID: "m" + id, ThreadID: id, TimestampMS: now - 1_000_000})
		b.store.UpdateThread(id, func(rec *threadRec) { rec.LastActivityMS = now - 1_000_000 })
	}
	b.freezeGapFloors()
	b.syncThreads(context.Background(), client, true)
	if n := len(fake.reads()); n != 68 {
		t.Fatalf("the first sync must read every thread, got %d", n)
	}
	again := func() []string {
		before := len(fake.reads())
		b.heavyRetryMS.Store(0)
		b.syncThreads(context.Background(), client, false)
		return fake.reads()[before:]
	}
	if got := again(); !slices.Equal(got, []string{"1001"}) {
		t.Fatalf("a reconnection must only read the thread that failed, got %v", got)
	}
	delete(fake.broken, "1001")
	if got := again(); !slices.Equal(got, []string{"1001"}) {
		t.Fatalf("the failed thread must be read until it works, got %v", got)
	}
	if got := again(); len(got) != 0 || b.shouldRunHeavySync(false) {
		t.Fatalf("a complete sync must be recorded, got %v", got)
	}
}

func TestInterruptedHeavySyncReadsTheRemainingThreads(t *testing.T) {
	fake := &partialHistory{}
	b, client, _ := historySyncBackend(t, fake)
	now := time.Now().UnixMilli()
	putIncoming(b, testPeerID, "m", testPeerID, now-1_000_000)
	b.lastHeavySync.Store(0)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b.runHeavySync(ctx, client, b.e2eeThreads(), 0)
	b.heavyRetryMS.Store(0)
	before := len(fake.reads())
	b.syncThreads(context.Background(), client, false)
	if got := fake.reads()[before:]; !slices.Equal(got, []string{testPeerID}) {
		t.Fatalf("a thread the first sync never reached must be read later, got %v", got)
	}
}

func TestMissingArchiveEndsTheHistory(t *testing.T) {
	fake := &partialHistory{broken: map[string]error{testPeerID: errors.New("archive thread was not found")}}
	b, _, _ := historySyncBackend(t, fake)
	now := time.Now().UnixMilli()
	putIncoming(b, testPeerID, "a", testPeerID, now-900_000)
	b.freezeGapFloors()
	putIncoming(b, testPeerID, "b", testPeerID, now-100_000)
	if !b.needsCatchUp(peerRec(b)) {
		t.Fatal("the thread must need a catch-up first")
	}
	b.runCatchUp(context.Background(), peerRec(b), b.generation())
	if rec := peerRec(b); b.needsCatchUp(rec) || rec.GapFloorMS != 0 {
		t.Fatalf("a thread without an archive must not be asked again, floor %d", rec.GapFloorMS)
	}
	fake.broken[testPeerID] = errors.New("archive server rejected the range request")
	b.store.UpdateThread(testPeerID, func(rec *threadRec) { rec.GapFloorMS = now - 900_000 })
	b.runCatchUp(context.Background(), peerRec(b), b.generation())
	if rec := peerRec(b); rec.GapFloorMS == 0 {
		t.Fatal("any other refusal must keep the floor")
	}
}

func TestStoredMessageAboveTheFloorNeedsACatchUp(t *testing.T) {
	b, _, _ := loggedInBackend(t)
	b.store.PutMessage(Message{ID: "m", ThreadID: "5", TimestampMS: 200_000})
	b.store.UpdateThread("5", func(rec *threadRec) { rec.LastActivityMS, rec.GapFloorMS = 100_000, 100_000 })
	if rec, _ := b.store.Thread("5"); !b.needsCatchUp(rec) {
		t.Fatal("a stored message above the floor needs a catch-up")
	}
}

func TestUndatedPageKeepsTheFloor(t *testing.T) {
	b, _, _ := gapBackend(t, 30)
	b.freezeGapFloors()
	b.latestPageFn = func(context.Context, threadRec) pageResult { return pageResult{ok: true, hasMore: true} }
	calls := 0
	b.pageBeforeFn = func(context.Context, threadRec, Message) pageResult { calls++; return pageResult{} }
	if rec := catchUpNow(b, "5"); rec.GapFloorMS != gapSeenMS || calls != 0 {
		t.Fatalf("a page without a date proves nothing, floor %d after %d requests", rec.GapFloorMS, calls)
	}
}

func TestPageWithoutProgressStopsTheWalk(t *testing.T) {
	b, _, _ := gapBackend(t, 60)
	calls := 0
	b.pageBeforeFn = func(_ context.Context, _ threadRec, ref Message) pageResult {
		calls++
		return pageResult{ok: true, oldestMS: ref.TimestampMS, oldestID: ref.ID, hasMore: true}
	}
	if catchUpNow(b, "5"); calls != 1 {
		t.Fatalf("a page that does not move must stop the walk, got %d requests", calls)
	}
}

func TestHistorySettlesTheActivity(t *testing.T) {
	fake := &windowHistory{pageSize: historyPageSize}
	at := time.Now().Add(-time.Hour)
	b, _ := archiveBackend(t, fake, at.Add(10*time.Minute))
	b.stubSleep(func(context.Context, time.Duration) bool { return false })
	fake.items = []archiveItem{archiveText(archiveChat(), testPeerID, "a", "x", at)}
	b.applyArchive(testPeerID, fake.items)
	readArchive(t, b, fake)
	if b.needsCatchUp(peerRec(b)) {
		t.Fatal("an activity already read from the archive must wait for its next try")
	}
}

type hookedHistory struct {
	windowHistory
	hook func()
}

func (h *hookedHistory) FetchPage(ctx context.Context, device *securehistory.Device, chat waTypes.JID, selfID int64, beforeMS int64, count int) (*historyPage, error) {
	page, err := h.windowHistory.FetchPage(ctx, device, chat, selfID, beforeMS, count)
	h.hook()
	return page, err
}

func TestHistoryOfAnotherAccountIsNotAnnounced(t *testing.T) {
	at := time.Now().Add(-time.Hour)
	fake := &hookedHistory{windowHistory: windowHistory{pageSize: historyPageSize, items: []archiveItem{
		archiveText(archiveChat(), testPeerID, "a", "x", at), archiveText(archiveChat(), testPeerID, "b", "x", at.Add(time.Minute)),
	}}}
	b, buf := archiveBackend(t, &fake.windowHistory, at.Add(10*time.Minute))
	b.applyArchive(testPeerID, fake.items[:1])
	b.stubSleep(func(context.Context, time.Duration) bool { return false })
	fake.hook = func() {
		b.mu.Lock()
		b.gen++
		b.mu.Unlock()
	}
	n, err := b.applyHistoryThread(context.Background(), fake, peerRec(b), time.Now().Add(historyFutureSlack).UnixMilli())
	if _, settled := b.catchUps.Load(testPeerID); n != 0 || err != nil || settled || len(backfilledEvents(t, buf)) != 0 {
		t.Fatalf("history read for another account must be dropped: %d messages, settled %v, %d events", n, settled, len(backfilledEvents(t, buf)))
	}
}

func TestRoundArchiveCursorCostsOneRequest(t *testing.T) {
	sec := time.Now().Add(-time.Hour).Truncate(time.Second)
	fake := &windowHistory{pageSize: 20}
	for i := range 60 {
		fake.items = append(fake.items, archiveText(archiveChat(), testPeerID, "m"+itoa(int64(100+i)), "x", sec.Add(time.Duration(i)*time.Second)))
	}
	b, _ := archiveBackend(t, fake, sec)
	if _, err := b.fetchArchiveBefore(context.Background(), fake, peerRec(b), Message{ID: "z", TimestampMS: sec.Add(50 * time.Second).UnixMilli()}, 20); err != nil || len(fake.befores) != 1 {
		t.Fatalf("got %d requests (%v)", len(fake.befores), err)
	}
}

func TestRangeWithoutAnIDUsesItsOldestMessage(t *testing.T) {
	page := lsPage(&table.UpsertMessages{
		Range:    &table.LSInsertNewMessageRange{MinTimestampMs: 4_000, HasMoreBefore: true},
		Messages: []*table.WrappedMessage{{LSInsertMessage: &table.LSInsertMessage{MessageId: "mid.$a", TimestampMs: 4_000}}},
	})
	if page.oldestID != "mid.$a" {
		t.Fatalf("got %q", page.oldestID)
	}
}

func TestFilledGapIsSavedSoon(t *testing.T) {
	b, _, _ := gapBackend(t, 10)
	b.stopSaver()
	<-b.saverDone
	select {
	case <-b.persistWake:
	default:
	}
	catchUpNow(b, "5")
	if len(b.persistWake) != 1 {
		t.Fatal("the cleared floor is not scheduled for saving")
	}
}
