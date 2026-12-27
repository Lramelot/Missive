package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	waTypes "go.mau.fi/whatsmeow/types"

	"go.mau.fi/mautrix-meta/pkg/messagix/securehistory"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
)

type windowHistory struct {
	fakeHistory
	mu       sync.Mutex
	items    []archiveItem
	befores  []int64
	pageSize int
}

func (w *windowHistory) FetchPage(ctx context.Context, device *securehistory.Device, chat waTypes.JID, selfID int64, beforeMS int64, count int) (*historyPage, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.befores = append(w.befores, beforeMS)
	var older []archiveItem
	for _, item := range w.items {
		if item.evt.Info.Timestamp.UnixMilli() < beforeMS {
			older = append(older, item)
		}
	}
	count = min(count, w.pageSize)
	start := max(0, len(older)-count)
	return &historyPage{items: older[start:], hasMore: start > 0}, nil
}

func backfilledEvents(t *testing.T, buf *syncBuffer) []MessagesBackfilledEvent {
	t.Helper()
	var out []MessagesBackfilledEvent
	for _, raw := range eventsOf(t, buf, EventBackfilled) {
		var event MessagesBackfilledEvent
		if err := json.Unmarshal(raw, &event); err != nil {
			t.Fatal(err)
		}
		out = append(out, event)
	}
	return out
}

func TestEncryptedHistorySyncFillsTheGapAfterTheCache(t *testing.T) {
	chat := waTypes.NewJID(testPeerID, waTypes.MessengerServer)
	base := time.Now().Add(-time.Hour)
	fake := &windowHistory{pageSize: historyPageSize}
	for i := range 45 {
		fake.items = append(fake.items, archiveText(chat, testPeerID, fmt.Sprintf("m%02d", i), "texte", base.Add(time.Duration(i)*time.Second)))
	}
	b, buf, _ := newHistoryBackend(t, &fake.fakeHistory)
	b.handleTable(&table.LSTable{
		LSVerifyHybridThreadExists: []*table.LSVerifyHybridThreadExists{{ThreadKey: testLegacyFB, ThreadJID: testPeer, ThreadType: table.ENCRYPTED_OVER_WA_ONE_TO_ONE, LastActivityTimestampMS: base.Add(44 * time.Second).UnixMilli()}},
	}, modeHistory)
	if err := b.setHistoryDevice(&securehistory.Device{ID: "device-1", BackupID: "backup-1"}, true); err != nil {
		t.Fatal(err)
	}
	b.applyArchive(testPeerID, fake.items[:5])
	rec, ok := b.store.Thread(testPeerID)
	if !ok {
		t.Fatal("encrypted thread missing")
	}

	n, err := b.applyHistoryThread(context.Background(), fake, rec, time.Now().Add(historyFutureSlack).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if n != 40 || b.store.MessageCount(testPeerID) != 45 {
		t.Fatalf("every message between the cache and the newest page must be fetched, got %d new, %d stored", n, b.store.MessageCount(testPeerID))
	}
	if len(fake.befores) != 3 {
		t.Fatalf("the gap must be walked back until the cache is reached, got %d pages", len(fake.befores))
	}
	events := backfilledEvents(t, buf)
	if len(events) != 1 || len(events[0].Messages) != 40 || events[0].Messages[0].ID != "m05" || events[0].Messages[39].ID != "m44" {
		t.Fatalf("the recovered messages must reach the app in order, got %+v", events)
	}
}

func TestEncryptedHistorySyncStopsWhenThePageReachesTheCache(t *testing.T) {
	chat := waTypes.NewJID(testPeerID, waTypes.MessengerServer)
	base := time.Now().Add(-time.Hour)
	fake := &windowHistory{pageSize: historyPageSize}
	for i := range 30 {
		fake.items = append(fake.items, archiveText(chat, testPeerID, fmt.Sprintf("m%02d", i), "texte", base.Add(time.Duration(i)*time.Second)))
	}
	b, buf, _ := newHistoryBackend(t, &fake.fakeHistory)
	b.handleTable(&table.LSTable{
		LSVerifyHybridThreadExists: []*table.LSVerifyHybridThreadExists{{ThreadKey: testLegacyFB, ThreadJID: testPeer, ThreadType: table.ENCRYPTED_OVER_WA_ONE_TO_ONE, LastActivityTimestampMS: base.Add(29 * time.Second).UnixMilli()}},
	}, modeHistory)
	if err := b.setHistoryDevice(&securehistory.Device{ID: "device-1", BackupID: "backup-1"}, true); err != nil {
		t.Fatal(err)
	}
	b.applyArchive(testPeerID, fake.items[:27])
	rec, _ := b.store.Thread(testPeerID)

	n, err := b.applyHistoryThread(context.Background(), fake, rec, time.Now().Add(historyFutureSlack).UnixMilli())
	if err != nil || n != 3 {
		t.Fatalf("three new messages expected, got %d (%v)", n, err)
	}
	if len(fake.befores) != 1 {
		t.Fatalf("a page that overlaps the cache must not fetch further, got %d pages", len(fake.befores))
	}
	if events := backfilledEvents(t, buf); len(events) != 1 || len(events[0].Messages) != 3 {
		t.Fatalf("the new messages must reach the app, got %+v", events)
	}
}

func TestCatchUpWalksBackToTheCache(t *testing.T) {
	b, buf, _ := loggedInBackend(t)
	b.store.PutMessage(Message{ID: "seen", ThreadID: "5", TimestampMS: 1_000_000})
	b.store.UpdateThread("5", func(rec *threadRec) { rec.LastActivityMS = 3_000_000 })
	put := func(from, to int) {
		for i := from; i < to; i++ {
			b.store.PutMessage(Message{ID: fmt.Sprintf("n%02d", i), ThreadID: "5", TimestampMS: 2_000_000 + int64(i)*1_000})
		}
	}
	b.latestPageFn = func(ctx context.Context, rec threadRec) pageResult {
		put(30, 50)
		return pageResult{ok: true, oldestMS: 2_030_000, oldestID: "n30", hasMore: true}
	}
	var mu sync.Mutex
	var refs []string
	b.pageBeforeFn = func(ctx context.Context, rec threadRec, ref Message) pageResult {
		mu.Lock()
		refs = append(refs, ref.ID)
		mu.Unlock()
		switch ref.ID {
		case "n30":
			put(10, 30)
			return pageResult{ok: true, oldestMS: 2_010_000, oldestID: "n10", hasMore: true}
		case "n10":
			put(4, 10)
			return pageResult{ok: true, oldestMS: 900_000, oldestID: "earlier", hasMore: true}
		}
		return pageResult{}
	}

	if _, err := b.Messages(context.Background(), "5", 0, 10, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, func() bool { return len(eventsOf(t, buf, EventBackfilled)) > 0 })
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(refs, []string{"n30", "n10"}) {
		t.Fatalf("catch-up must page back from the oldest recovered message, got %v", refs)
	}
	events := backfilledEvents(t, buf)
	if len(events) != 1 || len(events[0].Messages) != 46 {
		t.Fatalf("the whole gap must be pushed to the app, got %+v", events)
	}
}

func TestCatchUpWithFewNewMessagesFetchesOnePage(t *testing.T) {
	b, buf, _ := loggedInBackend(t)
	b.store.PutMessage(Message{ID: "seen", ThreadID: "5", TimestampMS: 1_000_000})
	b.store.UpdateThread("5", func(rec *threadRec) { rec.LastActivityMS = 3_000_000 })
	b.latestPageFn = func(ctx context.Context, rec threadRec) pageResult {
		b.store.PutMessage(Message{ID: "new", ThreadID: "5", TimestampMS: 3_000_000})
		return pageResult{ok: true, oldestMS: 1_000_000, oldestID: "seen", hasMore: true}
	}
	called := make(chan struct{}, 1)
	b.pageBeforeFn = func(ctx context.Context, rec threadRec, ref Message) pageResult {
		called <- struct{}{}
		return pageResult{}
	}
	if _, err := b.Messages(context.Background(), "5", 0, 1, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool { return len(eventsOf(t, buf, EventBackfilled)) > 0 })
	select {
	case <-called:
		t.Fatal("a page that reaches the cache cannot hide a gap and must not page further")
	default:
	}
}
