package main

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
)

const endSeenMS = 1_000_000

func endMessages() []Message {
	return []Message{
		{ID: "mid.$t1", TimestampMS: endSeenMS + 60_000}, {ID: "mid.$t2", TimestampMS: endSeenMS + 90_000},
		{ID: "mid.$me", TimestampMS: endSeenMS + 200_000}, {ID: "mid.$t3", TimestampMS: endSeenMS + 22_000_000},
	}
}

func endRow() *table.LSTable {
	return &table.LSTable{LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{{ThreadKey: 5, ThreadType: table.GROUP_THREAD, LastActivityTimestampMs: endSeenMS + 22_000_000}}}
}

func endGroup(t *testing.T) *MetaBackend {
	t.Helper()
	b, _, _ := loggedInBackend(t)
	loadedClient(t, b)
	b.store.UpdateThread("5", func(rec *threadRec) { rec.IsGroup, rec.LastActivityMS = true, endSeenMS })
	b.store.PutMessage(Message{ID: "mid.$seen", ThreadID: "5", TimestampMS: endSeenMS, IsOutgoing: true})
	return b
}

func TestAnAnswerWithoutMessagesIsAskedAnotherWay(t *testing.T) {
	b := endGroup(t)
	var mu sync.Mutex
	var asked []socket.Task
	b.taskFn = func(_ context.Context, tasks ...socket.Task) (*table.LSTable, error) {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, tasks[0])
		if _, ok := tasks[0].(*socket.FetchMessagesTask); ok {
			return lsHistoryTable(append([]Message{{ID: "mid.$older", TimestampMS: endSeenMS - 60_000}, {ID: "mid.$seen", TimestampMS: endSeenMS}}, endMessages()...), true), nil
		}
		return &table.LSTable{LSHandleFailedTask: []*table.LSHandleFailedTask{{Message: "no"}}}, nil
	}
	openThread(t, b, "5")
	if got := b.store.MessageCount("5"); got != 6 {
		t.Fatalf("got %d messages of 6", got)
	}
	mu.Lock()
	ref, ok := asked[len(asked)-1].(*socket.FetchMessagesTask)
	first := len(asked)
	mu.Unlock()
	if !ok || first != 2 || ref.ReferenceMessageId != "mid.$seen" || ref.ReferenceTimestampMs < time.Now().Add(-time.Minute).UnixMilli() {
		t.Fatalf("got %d requests, the last one is %+v", first, ref)
	}
	b.checks.Clear()
	openThread(t, b, "5")
	mu.Lock()
	defer mu.Unlock()
	if len(asked) != 3 {
		t.Fatalf("the request that works must be used first from then on, got %d requests", len(asked))
	}
}

func TestMessagesWithoutRangeAnswerARequest(t *testing.T) {
	b := endGroup(t)
	b.taskFn = func(context.Context, ...socket.Task) (*table.LSTable, error) {
		page := lsHistoryTable(append([]Message{{ID: "mid.$older", TimestampMS: endSeenMS - 60_000}}, endMessages()...), true)
		page.LSInsertNewMessageRange = nil
		return page, nil
	}
	openThread(t, b, "5")
	if got := b.store.MessageCount("5"); got != 6 {
		t.Fatalf("got %d messages of 6", got)
	}
}

func TestAnUnansweredCatchUpIsTriedAgainAndLogged(t *testing.T) {
	b := endGroup(t)
	b.handleTable(endRow(), modeHistory)
	logs := &syncBuffer{}
	b.log = zerolog.New(logs).Level(zerolog.InfoLevel)
	var asked atomic.Int32
	retries := make(chan time.Duration, 20)
	b.stubSleep(func(ctx context.Context, d time.Duration) bool {
		if d != persistDelay {
			retries <- d
		}
		return false
	})
	b.taskFn = func(context.Context, ...socket.Task) (*table.LSTable, error) {
		asked.Add(1)
		return &table.LSTable{LSHandleFailedTask: []*table.LSHandleFailedTask{{Message: "a secret name"}}}, nil
	}
	rec, _ := b.store.Thread("5")
	b.startCatchUp(rec)
	select {
	case d := <-retries:
		if d != catchUpRetryDelays[0] {
			t.Fatalf("got a retry after %v", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a catch-up without an answer must be tried again")
	}
	lines := strings.Join(logs.Lines(), "\n")
	if asked.Load() != 2 || !strings.Contains(lines, "rejected") || strings.Contains(lines, "secret") {
		t.Fatalf("%d requests, log: %s", asked.Load(), lines)
	}
}
