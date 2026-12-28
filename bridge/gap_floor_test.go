package main

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	waTypes "go.mau.fi/whatsmeow/types"

	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/securehistory"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
)

const gapSeenMS = 1_000_000

type pagedThread struct {
	b      *MetaBackend
	mu     sync.Mutex
	msgs   []Message
	latest int
	refs   []int64
	failAt int
	onPage func(page int)
}

func (p *pagedThread) page(beforeMS int64) pageResult {
	older := p.msgs
	if beforeMS > 0 {
		cut := slices.IndexFunc(p.msgs, func(m Message) bool { return m.TimestampMS >= beforeMS })
		if cut >= 0 {
			older = p.msgs[:cut]
		}
	}
	start := max(0, len(older)-historyPageSize)
	for _, msg := range older[start:] {
		p.b.store.PutMessage(msg)
	}
	if start == len(older) {
		return pageResult{ok: true}
	}
	return pageResult{ok: true, oldestMS: older[start].TimestampMS, oldestID: older[start].ID, hasMore: start > 0}
}

func (p *pagedThread) pages() (latest int, refs []int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.latest, slices.Clone(p.refs)
}

func gapBackend(t *testing.T, missing int) (*MetaBackend, *syncBuffer, *pagedThread) {
	t.Helper()
	b, buf, _ := loggedInBackend(t)
	b.stubSleep(func(ctx context.Context, d time.Duration) bool { return ctx.Err() == nil })
	p := &pagedThread{b: b}
	for i := range 5 {
		p.msgs = append(p.msgs, Message{ID: fmt.Sprintf("a%d", i), ThreadID: "5", TimestampMS: int64(gapSeenMS - (5-i)*10_000)})
	}
	p.msgs = append(p.msgs, Message{ID: "seen", ThreadID: "5", TimestampMS: gapSeenMS})
	for i := range missing {
		p.msgs = append(p.msgs, Message{ID: fmt.Sprintf("n%04d", i), ThreadID: "5", TimestampMS: gapSeenMS + int64(i+1)*10_000})
	}
	b.store.PutMessage(p.msgs[5])
	b.store.UpdateThread("5", func(rec *threadRec) { rec.LastActivityMS = p.msgs[len(p.msgs)-1].TimestampMS })
	b.latestPageFn = func(context.Context, threadRec) pageResult {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.latest++
		return p.page(0)
	}
	b.pageBeforeFn = func(_ context.Context, _ threadRec, ref Message) pageResult {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.refs = append(p.refs, ref.TimestampMS)
		if len(p.refs) == p.failAt {
			return pageResult{}
		}
		if p.onPage != nil {
			p.onPage(len(p.refs))
		}
		return p.page(ref.TimestampMS)
	}
	return b, buf, p
}

func catchUpNow(b *MetaBackend, threadID string) threadRec {
	rec, _ := b.store.Thread(threadID)
	b.runCatchUp(context.Background(), rec, b.generation())
	rec, _ = b.store.Thread(threadID)
	return rec
}

func TestGapFloorIsFrozenOnceAndPersisted(t *testing.T) {
	b, _, dir := loggedInBackend(t)
	floor := func(s *Store, id string) int64 {
		rec, _ := s.Thread(id)
		return rec.GapFloorMS
	}
	b.store.PutMessage(Message{ID: "a", ThreadID: "5", TimestampMS: 1_000})
	b.store.PutMessage(Message{ID: "b", ThreadID: "5", TimestampMS: 2_000})
	b.store.UpdateThread("5", func(rec *threadRec) {})
	b.store.UpdateThread("6", func(rec *threadRec) { rec.LastActivityMS = 9_000 })
	b.freezeGapFloors()
	if floor(b.store, "5") != 2_000 || floor(b.store, "6") != 0 {
		t.Fatalf("the floor must be the latest known message, got %d and %d", floor(b.store, "5"), floor(b.store, "6"))
	}
	b.store.PutMessage(Message{ID: "c", ThreadID: "5", TimestampMS: 50_000})
	b.freezeGapFloors()
	if floor(b.store, "5") != 2_000 {
		t.Fatalf("a floor must never be raised by a new freeze, got %d", floor(b.store, "5"))
	}
	b.persist()
	disk := NewStore()
	if err := disk.Load(filepath.Join(dir, cacheFile)); err != nil {
		t.Fatal(err)
	}
	if floor(disk, "5") != 2_000 {
		t.Fatal("the floor must survive a restart")
	}
}

func TestNeedsCatchUp(t *testing.T) {
	for name, c := range map[string]struct {
		latest, activity, floor int64
		want                    bool
	}{
		"idle":                          {100_000, 100_000, 0, false},
		"idle after a freeze":           {100_000, 100_000, 100_000, false},
		"within the slack":              {101_500, 101_500, 100_000, false},
		"newer message above the floor": {200_000, 200_000, 100_000, true},
		"newer activity":                {100_000, 200_000, 0, true},
		"newer activity and a floor":    {100_000, 200_000, 100_000, true},
		"never opened":                  {0, 200_000, 0, false},
	} {
		b, _, _ := loggedInBackend(t)
		if c.latest > 0 {
			b.store.PutMessage(Message{ID: "m", ThreadID: "5", TimestampMS: c.latest})
		}
		b.store.UpdateThread("5", func(rec *threadRec) { rec.LastActivityMS, rec.GapFloorMS = c.activity, c.floor })
		rec, _ := b.store.Thread("5")
		if got := b.needsCatchUp(rec); got != c.want {
			t.Errorf("%s: got %v", name, got)
		}
	}
}

func TestInitialTableDoesNotHideTheGap(t *testing.T) {
	b, _, p := gapBackend(t, 30)
	b.store.UpdateThread("5", func(rec *threadRec) { rec.LastActivityMS = gapSeenMS })
	b.freezeGapFloors()
	last := p.msgs[len(p.msgs)-1]
	b.handleTable(&table.LSTable{
		LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{{ThreadKey: 5, ThreadType: table.ONE_TO_ONE, LastActivityTimestampMs: last.TimestampMS}},
		LSInsertNewMessageRange:  []*table.LSInsertNewMessageRange{{ThreadKey: 5, MinTimestampMs: last.TimestampMS, MinMessageId: last.ID, MaxTimestampMs: last.TimestampMS, HasMoreBefore: true}},
		LSUpsertMessage:          []*table.LSUpsertMessage{{ThreadKey: 5, MessageId: last.ID, TimestampMs: last.TimestampMS, SenderId: 7, Text: "dernier"}},
	}, modeHistory)
	rec, _ := b.store.Thread("5")
	if rec.GapFloorMS != gapSeenMS || !b.needsCatchUp(rec) {
		t.Fatalf("the message of the initial table must not move the floor, got %d", rec.GapFloorMS)
	}
	if _, err := b.Messages(context.Background(), "5", 0, 1, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool {
		rec, _ := b.store.Thread("5")
		return rec.GapFloorMS == 0
	})
	if got := b.store.MessageCount("5"); got < 31 {
		t.Fatalf("opening the thread must fill the gap, got %d messages", got)
	}
}

func TestGapWalkReadsOnePageWhenItReachesTheFloor(t *testing.T) {
	b, buf, p := gapBackend(t, 10)
	rec := catchUpNow(b, "5")
	latest, refs := p.pages()
	if latest != 1 || len(refs) != 0 || rec.GapFloorMS != 0 || b.needsCatchUp(rec) {
		t.Fatalf("one page reaching the cache must be enough, got %d+%d pages, floor %d", latest, len(refs), rec.GapFloorMS)
	}
	if events := backfilledEvents(t, buf); len(events) != 1 || events[0].Messages[len(events[0].Messages)-1].ID != "n0009" {
		t.Fatalf("the recovered messages must reach the app, got %+v", events)
	}
}

func TestGapWalkContinuesThroughKnownPages(t *testing.T) {
	b, _, p := gapBackend(t, 60)
	b.freezeGapFloors()
	for _, msg := range p.msgs[len(p.msgs)-25:] {
		b.store.PutMessage(msg)
	}
	rec := catchUpNow(b, "5")
	if got := b.store.MessageCount("5"); got < 61 || rec.GapFloorMS != 0 {
		t.Fatalf("a hole behind recent messages must be filled, got %d messages, floor %d", got, rec.GapFloorMS)
	}
}

func TestFailedGapWalkIsResumed(t *testing.T) {
	b, _, p := gapBackend(t, 100)
	p.failAt = 3
	rec := catchUpNow(b, "5")
	if rec.GapFloorMS != gapSeenMS || !b.needsCatchUp(rec) || b.store.MessageCount("5") != 61 {
		t.Fatalf("a failed page must keep the floor, got floor %d and %d messages", rec.GapFloorMS, b.store.MessageCount("5"))
	}
	_, before := p.pages()
	rec = catchUpNow(b, "5")
	if rec.GapFloorMS != 0 || b.needsCatchUp(rec) || b.store.MessageCount("5") < 101 {
		t.Fatalf("the next pass must finish the gap, got floor %d and %d messages", rec.GapFloorMS, b.store.MessageCount("5"))
	}
	_, after := p.pages()
	if next := after[len(before):]; len(next) != 3 || next[0] != before[2] {
		t.Fatalf("the next pass must resume where the previous one stopped, got %v after %v", next, before)
	}
}

func TestGapWalkIsCappedThenResumed(t *testing.T) {
	b, _, p := gapBackend(t, 300)
	rec := catchUpNow(b, "5")
	latest, refs := p.pages()
	if latest+len(refs) != catchUpFreshPages || rec.GapFloorMS != gapSeenMS || !b.needsCatchUp(rec) {
		t.Fatalf("a pass must stop after %d pages of new messages, got %d, floor %d", catchUpFreshPages, latest+len(refs), rec.GapFloorMS)
	}
	time.Sleep(50 * time.Millisecond)
	if again, _ := p.pages(); again != 1 {
		t.Fatal("a capped pass must not start again by itself")
	}
	rec = catchUpNow(b, "5")
	if rec.GapFloorMS != 0 || b.store.MessageCount("5") < 301 {
		t.Fatalf("the next pass must finish the gap, got floor %d and %d messages", rec.GapFloorMS, b.store.MessageCount("5"))
	}
}

func TestGapWalkReadsAtMostFortyPages(t *testing.T) {
	b, _, p := gapBackend(t, 1000)
	b.freezeGapFloors()
	for _, msg := range p.msgs {
		b.store.PutMessage(msg)
	}
	rec := catchUpNow(b, "5")
	latest, refs := p.pages()
	if latest+len(refs) != catchUpMaxPages || rec.GapFloorMS != gapSeenMS {
		t.Fatalf("a pass must stop after %d pages, got %d, floor %d", catchUpMaxPages, latest+len(refs), rec.GapFloorMS)
	}
}

func TestExhaustedHistoryClearsTheFloor(t *testing.T) {
	b, _, p := gapBackend(t, 30)
	p.msgs = p.msgs[6:]
	if rec := catchUpNow(b, "5"); rec.GapFloorMS != 0 || b.store.MessageCount("5") != 31 {
		t.Fatalf("the start of the history must clear the floor, got %d with %d messages", rec.GapFloorMS, b.store.MessageCount("5"))
	}
}

func TestFreezeDuringAGapWalkKeepsTheFloor(t *testing.T) {
	b, _, p := gapBackend(t, 30)
	p.onPage = func(int) { b.freezeGapFloors() }
	if rec := catchUpNow(b, "5"); rec.GapFloorMS != gapSeenMS {
		t.Fatalf("a connection lost during the walk must keep the floor, got %d", rec.GapFloorMS)
	}
	p.onPage = nil
	if rec := catchUpNow(b, "5"); rec.GapFloorMS != 0 {
		t.Fatalf("the next pass must clear the floor, got %d", rec.GapFloorMS)
	}
}

func TestActivityWithoutMessageIsRetriedThenAbandoned(t *testing.T) {
	b, _, _ := loggedInBackend(t)
	b.store.PutMessage(Message{ID: "seen", ThreadID: "5", TimestampMS: gapSeenMS})
	b.store.UpdateThread("5", func(rec *threadRec) { rec.LastActivityMS = 10_000_000 })
	waits := make(chan time.Duration, 10)
	var mu sync.Mutex
	pages := 0
	count := func() int { mu.Lock(); defer mu.Unlock(); return pages }
	b.stubSleep(func(ctx context.Context, d time.Duration) bool {
		if d != persistDelay {
			waits <- d
		}
		return ctx.Err() == nil
	})
	b.latestPageFn = func(context.Context, threadRec) pageResult {
		mu.Lock()
		defer mu.Unlock()
		pages++
		return pageResult{ok: true}
	}
	if rec := catchUpNow(b, "5"); b.needsCatchUp(rec) {
		t.Fatal("the same activity must wait for its next try")
	}
	for _, want := range []time.Duration{15 * time.Second, time.Minute, 5 * time.Minute} {
		if got := nextWait(t, waits); got != want {
			t.Fatalf("got a retry after %v, want %v", got, want)
		}
	}
	waitFor(t, 5*time.Second, func() bool { return count() == 4 })
	time.Sleep(50 * time.Millisecond)
	rec, _ := b.store.Thread("5")
	if count() != 4 || len(waits) != 0 || b.needsCatchUp(rec) {
		t.Fatalf("the activity must be abandoned after three retries, got %d pages", count())
	}
	b.store.UpdateThread("5", func(rec *threadRec) { rec.LastActivityMS = 20_000_000 })
	if rec, _ = b.store.Thread("5"); !b.needsCatchUp(rec) {
		t.Fatal("a newer activity must be caught up")
	}
}

func TestReconnectionForgetsAbandonedActivities(t *testing.T) {
	for name, forget := range map[string]func(b *MetaBackend){
		"reconnection": func(b *MetaBackend) { b.onConnected(messagix.NewClient(b.cookies, b.log, b.messagixConfig())) },
		"account":      func(b *MetaBackend) { b.resetAccountState() },
	} {
		b, _, _ := loggedInBackend(t)
		b.store.PutMessage(Message{ID: "seen", ThreadID: "5", TimestampMS: gapSeenMS})
		b.store.UpdateThread("5", func(rec *threadRec) { rec.LastActivityMS = 10_000_000 })
		b.catchUps.Store("5", &catchUpTry{activityMS: 10_000_000, count: len(catchUpRetryDelays)})
		rec, _ := b.store.Thread("5")
		if b.needsCatchUp(rec) {
			t.Fatal("an abandoned activity must not be fetched")
		}
		forget(b)
		if !b.needsCatchUp(rec) {
			t.Fatalf("%s: the abandoned activities must be forgotten", name)
		}
	}
}

func TestFetchWaiterGetsTheRangeOfItsThread(t *testing.T) {
	b, _, _ := loggedInBackend(t)
	five, six := b.addFetchWaiter("5"), b.addFetchWaiter("6")
	b.handleTable(&table.LSTable{
		LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{
			{ThreadKey: 5, MinTimestampMs: 4_000, MinMessageId: "mid.$min", MaxTimestampMs: 9_000, HasMoreBefore: true},
			{ThreadKey: 6, MinTimestampMs: 7_000, MinMessageId: "mid.$other"},
		},
		LSUpsertMessage: []*table.LSUpsertMessage{{ThreadKey: 5, MessageId: "mid.$a", TimestampMs: 8_000, SenderId: 7}},
	}, modeHistory)
	if got := <-five; got != (pageResult{ok: true, oldestMS: 4_000, oldestID: "mid.$min", hasMore: true, newestMS: 8_000}) {
		t.Fatalf("bad page %+v", got)
	}
	if got := <-six; got != (pageResult{ok: true, oldestMS: 7_000, oldestID: "mid.$other"}) {
		t.Fatalf("bad page %+v", got)
	}
}

func archiveChat() waTypes.JID { return waTypes.NewJID(testPeerID, waTypes.MessengerServer) }

func archiveBackend(t *testing.T, fake *windowHistory, activity time.Time) (*MetaBackend, *syncBuffer) {
	t.Helper()
	b, buf, _ := newHistoryBackend(t, &fake.fakeHistory)
	b.historyFactory = func(*messagix.Client) historyService { return fake }
	b.stubSleep(func(ctx context.Context, d time.Duration) bool { return ctx.Err() == nil })
	b.handleTable(&table.LSTable{
		LSVerifyHybridThreadExists: []*table.LSVerifyHybridThreadExists{{ThreadKey: testLegacyFB, ThreadJID: testPeer, ThreadType: table.ENCRYPTED_OVER_WA_ONE_TO_ONE, LastActivityTimestampMS: activity.UnixMilli()}},
	}, modeHistory)
	if err := b.setHistoryDevice(&securehistory.Device{ID: "device-1", BackupID: "backup-1"}, true); err != nil {
		t.Fatal(err)
	}
	return b, buf
}

func readArchive(t *testing.T, b *MetaBackend, fake *windowHistory) int {
	t.Helper()
	rec, _ := b.store.Thread(testPeerID)
	n, err := b.applyHistoryThread(context.Background(), fake, rec, time.Now().Add(historyFutureSlack).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestArchiveHoleBehindALiveMessageIsFilled(t *testing.T) {
	base := time.Now().Add(-time.Hour)
	fake := &windowHistory{pageSize: historyPageSize}
	for i := range 45 {
		fake.items = append(fake.items, archiveText(archiveChat(), testPeerID, fmt.Sprintf("m%02d", i), "x", base.Add(time.Duration(i)*time.Second)))
	}
	b, _ := archiveBackend(t, fake, base.Add(44*time.Second))
	b.applyArchive(testPeerID, fake.items[:5])
	b.freezeGapFloors()
	b.applyArchive(testPeerID, fake.items[44:])
	if readArchive(t, b, fake) != 39 || b.store.MessageCount(testPeerID) != 45 {
		t.Fatalf("got %d messages after %d pages", b.store.MessageCount(testPeerID), len(fake.befores))
	}
	pages := len(fake.befores)
	if readArchive(t, b, fake) != 0 || len(fake.befores) != pages+1 {
		t.Fatalf("a thread without news must cost one page, got %d", len(fake.befores)-pages)
	}
}

func TestArchiveBeyondTheFirstPageWaitsForASlot(t *testing.T) {
	base := time.Now().Add(-time.Hour)
	fake := &windowHistory{pageSize: historyPageSize}
	for i := range 45 {
		fake.items = append(fake.items, archiveText(archiveChat(), testPeerID, fmt.Sprintf("m%02d", i), "x", base.Add(time.Duration(i)*time.Second)))
	}
	b, _ := archiveBackend(t, fake, base.Add(44*time.Second))
	b.applyArchive(testPeerID, fake.items[:5])
	for range cap(b.backfillSem) {
		b.backfillSem <- struct{}{}
	}
	rec, _ := b.store.Thread(testPeerID)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := b.applyHistoryThread(ctx, fake, rec, time.Now().Add(historyFutureSlack).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if rec, _ = b.store.Thread(testPeerID); len(fake.befores) != 1 || rec.GapFloorMS == 0 {
		t.Fatalf("the walk must share the slots of the catch-ups, got %d pages and floor %d", len(fake.befores), rec.GapFloorMS)
	}
}

func TestWakeOnlyReadsTheThreadsWithNews(t *testing.T) {
	fake := &failingHistory{}
	b, client, _ := historySyncBackend(t, fake)
	now := time.Now().UnixMilli()
	for i, id := range []string{testPeerID, "777", "778"} {
		b.ensureE2EEThread(waTypes.NewJID(id, waTypes.MessengerServer))
		b.store.PutMessage(Message{ID: "m" + id, ThreadID: id, TimestampMS: now - 1_000_000 - int64(i)})
		b.store.UpdateThread(id, func(rec *threadRec) { rec.LastActivityMS = now - 1_000_000 })
	}
	b.freezeGapFloors()
	b.store.UpdateThread("777", func(rec *threadRec) { rec.LastActivityMS = now })
	b.lastHeavySync.Store(now - 2*heavySyncInterval.Milliseconds())
	b.syncThreads(context.Background(), client, false)
	if got := fake.reads(); !slices.Equal(got, []string{"777"}) {
		t.Fatalf("only the thread with news may cost a request after a sleep, got %v", got)
	}
	b.syncThreads(context.Background(), client, true)
	if got := fake.reads(); len(got) != 4 {
		t.Fatalf("the first sync must read every encrypted thread, got %v", got)
	}
}
