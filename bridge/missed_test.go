package main

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types/events"

	"go.mau.fi/mautrix-meta/pkg/messagix/table"
)

func missedEvents(t *testing.T, buf *syncBuffer) (missed int) {
	t.Helper()
	for _, event := range backfilledEvents(t, buf) {
		if event.Missed {
			missed++
		}
	}
	return missed
}

func TestMissedHistoryComesWithItsUnreadCount(t *testing.T) {
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	fake := &windowHistory{pageSize: historyPageSize, items: []archiveItem{archiveText(archiveChat(), testPeerID, "N1", "coucou", at)}}
	b, _, _ := historySyncBackend(t, fake)
	buf := &syncBuffer{}
	b.out = NewOutput(buf, b.log)
	b.seenMS.Store(at.Add(-time.Hour).UnixMilli())
	b.handleTable(encryptedRow(at.UnixMilli(), at.Add(-time.Second).UnixMilli()), modeHistory)
	before := len(eventsOf(t, buf, EventThreads))
	if _, err := b.applyHistoryThread(context.Background(), fake, peerRec(b), time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	threads := eventsOf(t, buf, EventThreads)[before:]
	if len(threads) != 1 || missedEvents(t, buf) != 1 {
		t.Fatalf("the thread must follow its missed messages at once, got %d threads and %d missed", len(threads), missedEvents(t, buf))
	}
	var event ThreadsEvent
	if err := json.Unmarshal(threads[0], &event); err != nil || len(event.Threads) != 1 || event.Threads[0].UnreadCount != 1 {
		t.Fatalf("got %+v, %v", event, err)
	}
}

func TestBackfilledMessageIsSentAsStored(t *testing.T) {
	now := time.Now().UnixMilli()
	for name, catchingUp := range map[string]bool{"received offline": false, "during the catch-up": true} {
		b, buf, _ := recordingBackend(t)
		putIncoming(b, "5", "seen", "7", now-900_000)
		b.lsCatchingUp.Store(true)
		if catchingUp {
			b.backfills.Store("5|latest", true)
		}
		b.handleTable(&table.LSTable{
			LSInsertMessage: []*table.LSInsertMessage{
				{ThreadKey: 5, MessageId: "m1", TimestampMs: now - 600_000, SenderId: 7, Text: "avant"},
				{ThreadKey: 5, MessageId: "m2", TimestampMs: now - 500_000, SenderId: 7, Text: "retiré"},
			},
			LSEditMessage:    []*table.LSEditMessage{{MessageID: "m1", Text: "après", EditCount: 1}},
			LSDeleteMessage:  []*table.LSDeleteMessage{{ThreadKey: 5, MessageId: "m2"}},
			LSUpsertReaction: []*table.LSUpsertReaction{{ThreadKey: 5, MessageId: "m1", ActorId: 7, Reaction: "A"}},
		}, modeLive)
		events := backfilledEvents(t, buf)
		if len(events) != 1 || len(events[0].Messages) != 1 || events[0].Missed == catchingUp {
			t.Fatalf("%s: got %+v", name, events)
		}
		if msg := events[0].Messages[0]; msg.Text != "après" || !msg.Edited || len(msg.Reactions) != 1 {
			t.Errorf("%s: the event must match what `messages` answers, got %+v", name, msg)
		}
	}
}

func TestMessageDeletedInItsOwnTableIsNotSent(t *testing.T) {
	now := time.Now().UnixMilli()
	b, buf, _ := recordingBackend(t)
	putIncoming(b, "5", "seen", "7", now-900_000)
	b.lsCatchingUp.Store(true)
	b.handleTable(&table.LSTable{
		LSInsertMessage: []*table.LSInsertMessage{{ThreadKey: 5, MessageId: "m1", TimestampMs: now - 600_000, SenderId: 7, Text: "retiré"}},
		LSDeleteMessage: []*table.LSDeleteMessage{{ThreadKey: 5, MessageId: "m1"}},
	}, modeLive)
	if events := backfilledEvents(t, buf); len(events) != 0 {
		t.Fatalf("got %+v", events)
	}
}

func TestFirstMessageOfAnEncryptedConversationIsMissed(t *testing.T) {
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	for name, c := range map[string]struct {
		seen, read time.Time
		restoring  bool
		want       int
	}{
		"arrived while asleep":  {at.Add(-time.Hour), at.Add(-time.Second), false, 1},
		"never read":            {at.Add(-time.Hour), time.UnixMilli(0), false, 1},
		"already read":          {at.Add(-time.Hour), at, false, 0},
		"older than the cache":  {at.Add(time.Minute), at.Add(-time.Second), false, 0},
		"first history restore": {at.Add(-time.Hour), at.Add(-time.Second), true, 0},
	} {
		item := archiveText(archiveChat(), testPeerID, "N1", "coucou", at)
		fake := &windowHistory{pageSize: historyPageSize, items: []archiveItem{item}}
		b, client, _ := historySyncBackend(t, fake)
		buf := &syncBuffer{}
		b.out = NewOutput(buf, b.log)
		b.store.RemoveThread(testPeerID)
		b.seenMS.Store(c.seen.UnixMilli())
		b.lastHeavySync.Store(time.Now().Add(-time.Hour).UnixMilli())
		b.handleTable(encryptedRow(at.UnixMilli(), c.read.UnixMilli()), modeHistory)
		if c.restoring {
			if err := b.RestoreHistory(context.Background(), testPIN); err != nil {
				t.Fatal(err)
			}
		} else {
			b.syncThreads(context.Background(), client, false)
		}
		b.handleFBMessage(item.evt)
		if got := missedEvents(t, buf); b.store.MessageCount(testPeerID) != 1 || got != c.want {
			t.Errorf("%s: %d missed events, want %d", name, got, c.want)
		}
		if n := len(backfilledEvents(t, buf)); n != c.want {
			t.Errorf("%s: a thread nobody opened must stay silent, got %d events", name, n)
		}
	}
}

func TestFirstMessageOfAFacebookConversationIsMissed(t *testing.T) {
	now := time.Now().UnixMilli()
	for name, c := range map[string]struct {
		seen   int64
		opened bool
		want   int
	}{
		"arrived while asleep": {now - 9_000_000, false, 1},
		"older than the cache": {now, false, 0},
		"opened by the app":    {now - 9_000_000, true, 0},
	} {
		b, buf, _ := recordingBackend(t)
		b.seenMS.Store(c.seen)
		if c.opened {
			b.backfills.Store("77|older", true)
		}
		b.handleTable(&table.LSTable{
			LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{{ThreadKey: 77, ThreadType: table.ONE_TO_ONE, LastActivityTimestampMs: now - 600_000, LastReadWatermarkTimestampMs: now - 700_000, UnreadMessageCount: 1}},
			LSInsertNewMessageRange:  []*table.LSInsertNewMessageRange{{ThreadKey: 77, MinTimestampMs: now - 600_000, MaxTimestampMs: now - 600_000}},
			LSUpsertMessage:          []*table.LSUpsertMessage{{ThreadKey: 77, MessageId: "mid.$first", TimestampMs: now - 600_000, SenderId: 77, Text: "x"}},
		}, modeLive)
		if got := missedEvents(t, buf); got != c.want {
			t.Errorf("%s: %d missed events, want %d", name, got, c.want)
		}
	}
}

func TestRecoveredPageOfANewConversationIsNotMissedWhenOld(t *testing.T) {
	b, buf, _ := encryptedBackend(t, nil)
	b.stubSleep(func(ctx context.Context, d time.Duration) bool { return ctx.Err() == nil })
	b.latestPageFn = func(ctx context.Context, rec threadRec) pageResult {
		b.applyArchive(rec.ID, []archiveItem{archiveText(archiveChat(), testPeerID, "old", "x", time.Now().Add(-24*time.Hour))})
		return pageResult{ok: true}
	}
	b.recoverLatestPage(context.Background(), archiveChat(), b.generation())
	if n := len(backfilledEvents(t, buf)); n != 1 || missedEvents(t, buf) != 0 {
		t.Fatalf("an old page is not a missed message, got %d events", n)
	}
}

func TestSeenMarkStartsAtTheNewestKnownActivity(t *testing.T) {
	b, _, dir := loggedInBackend(t)
	if since := time.Since(time.UnixMilli(b.seenMS.Load())); since > time.Minute {
		t.Fatalf("an empty cache knows nothing, everything before now is old: %v", since)
	}
	b.store.UpdateThread("5", func(rec *threadRec) { rec.LastActivityMS = 4_000 })
	b.store.PutMessage(Message{ID: "m", ThreadID: "6", TimestampMS: 9_000})
	b.Close()
	next, err := NewMetaBackend(dir, "", b.out, b.log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(next.Close)
	if got := next.seenMS.Load(); got != 9_000 {
		t.Fatalf("got %d", got)
	}
	next.store.Clear()
	loginAgain(t, next)
	if since := time.Since(time.UnixMilli(next.seenMS.Load())); since > time.Minute {
		t.Fatalf("a new account must not announce its old messages, got %v", since)
	}
}

func TestLiveMessageIsNotMissed(t *testing.T) {
	now := time.Now().UnixMilli()
	for name, receive := range map[string]func(b *MetaBackend){
		"encrypted": func(b *MetaBackend) {
			b.recordNewMessage(Message{ID: "live", ThreadID: "5", SenderID: "7", TimestampMS: now}, true)
		},
		"facebook": func(b *MetaBackend) {
			b.handleTable(&table.LSTable{LSInsertMessage: []*table.LSInsertMessage{{ThreadKey: 5, MessageId: "live", TimestampMs: now, SenderId: 7, Text: "x"}}}, modeLive)
		},
	} {
		b, buf, p := gapBackend(t, 30)
		p.onPage = func(int) { receive(b) }
		for i := range p.msgs {
			p.msgs[i].IsOutgoing = true
		}
		catchUpNow(b, "5")
		if live := len(eventsOf(t, buf, EventMessage)); live != 1 || missedEvents(t, buf) != 0 {
			t.Errorf("%s: a message announced live must not be missed too, got %d live and %d missed", name, live, missedEvents(t, buf))
		}
	}
}

func TestMissedMessageIsNotAnnouncedLiveToo(t *testing.T) {
	b, buf, _ := encryptedBackend(t, func(rec *threadRec) { rec.LastReadMS = 1000 })
	putIncoming(b, testPeerID, "old", testPeerID, time.Now().Add(-time.Hour).UnixMilli())
	item := archiveText(archiveChat(), testPeerID, "M1", "x", time.Now().Add(-40*time.Second))
	b.latestPageFn = func(ctx context.Context, rec threadRec) pageResult {
		b.applyArchive(rec.ID, []archiveItem{item})
		return pageResult{ok: true}
	}
	b.runCatchUp(context.Background(), peerRec(b), b.generation())
	unread := peerRec(b).UnreadCount
	b.handleFBMessage(item.evt)
	if live := len(eventsOf(t, buf, EventMessage)); live != 0 || missedEvents(t, buf) != 1 || peerRec(b).UnreadCount != unread {
		t.Fatalf("the message must be announced once: %d live, %d missed, unread %d then %d", live, missedEvents(t, buf), unread, peerRec(b).UnreadCount)
	}
}

func TestMessageOfTheOldestInstantIsEmitted(t *testing.T) {
	b, buf, _ := recordingBackend(t)
	putIncoming(b, "5", "a", "7", 5_000)
	b.recordNewMessage(Message{ID: "b", ThreadID: "5", SenderID: "7", TimestampMS: 5_000}, false)
	b.recordNewMessage(Message{ID: "c", ThreadID: "5", SenderID: "7", TimestampMS: 4_999}, false)
	if got := backfilledIDs(t, buf); len(got) != 1 || got[0] != "b" {
		t.Fatalf("got %v", got)
	}
}

func TestReadElsewhereIsNotSentAgain(t *testing.T) {
	b, _, _ := encryptedBackend(t, nil)
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	receiveText(b, testPeerID, "m1", "x", at)
	reads := recordWAReads(b)
	b.handleWAReceipt(&events.Receipt{MessageSource: archiveText(archiveChat(), testSelf, "r", "", at).evt.Info.MessageSource, MessageIDs: []string{"m1"}, Timestamp: at.Add(time.Minute), Type: "read-self"})
	if err := b.MarkRead(context.Background(), testPeerID); err != nil {
		t.Fatal(err)
	}
	if calls := reads.snapshot(); len(calls) != 0 {
		t.Fatalf("a message read on another device needs no receipt: %+v", calls)
	}
}
