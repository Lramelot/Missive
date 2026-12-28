package main

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

func quietThread(t *testing.T) (*MetaBackend, *syncBuffer, *atomic.Int32, *atomic.Bool) {
	t.Helper()
	b, buf, _ := loggedInBackend(t)
	b.store.PutMessage(Message{ID: "known", ThreadID: "5", TimestampMS: 1_000_000})
	b.store.UpdateThread("5", func(rec *threadRec) { rec.LastActivityMS = 1_000_000 })
	calls, works := &atomic.Int32{}, &atomic.Bool{}
	works.Store(true)
	b.latestPageFn = func(ctx context.Context, rec threadRec) pageResult {
		calls.Add(1)
		if !works.Load() {
			return pageResult{}
		}
		b.recordNewMessage(Message{ID: "unannounced", ThreadID: rec.ID, TimestampMS: 2_000_000, SenderID: "7", Text: "x"}, false)
		return pageResult{ok: true, oldestMS: 900_000, oldestID: "known"}
	}
	return b, buf, calls, works
}

func openThread(t *testing.T, b *MetaBackend, id string) {
	t.Helper()
	if _, err := b.Messages(context.Background(), id, 0, 1, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool {
		_, running := b.backfills.Load(id + "|latest")
		return !running
	})
}

func TestOpeningAThreadFindsMessagesMetaNeverAnnounced(t *testing.T) {
	b, buf, calls, _ := quietThread(t)
	openThread(t, b, "5")
	if got := backfilledIDs(t, buf); !slices.Contains(got, "unannounced") {
		t.Fatalf("the latest page must be read again although the thread looks up to date, got %v", got)
	}
	if rec, _ := b.store.Thread("5"); rec.LastActivityMS != 2_000_000 || rec.Snippet != "x" {
		t.Fatalf("the list must follow the found message, got %d", rec.LastActivityMS)
	}
	openThread(t, b, "5")
	if calls.Load() != 1 {
		t.Fatalf("a thread checked a moment ago must not be asked again, got %d requests", calls.Load())
	}
}

func TestWakeChecksTheThreadAgain(t *testing.T) {
	b, _, calls, _ := quietThread(t)
	openThread(t, b, "5")
	for range 2 {
		if err := b.Wake(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	openThread(t, b, "5")
	if calls.Load() != 2 {
		t.Fatalf("a requested resync must ask Meta again, got %d requests", calls.Load())
	}
}

func TestAFailedCheckIsTriedAgainLater(t *testing.T) {
	b, buf, calls, works := quietThread(t)
	works.Store(false)
	openThread(t, b, "5")
	openThread(t, b, "5")
	if calls.Load() != 1 {
		t.Fatalf("a failed check must wait before the next one, got %d requests", calls.Load())
	}
	works.Store(true)
	b.checks.Store("5", time.Now().UnixMilli())
	openThread(t, b, "5")
	if got := backfilledIDs(t, buf); calls.Load() != 2 || !slices.Contains(got, "unannounced") {
		t.Fatalf("the check must be done once it is due, got %d requests and %v", calls.Load(), got)
	}
}
