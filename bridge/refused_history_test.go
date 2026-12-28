package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
)

func absent(b *MetaBackend, msgs []Message) int {
	return len(slices.DeleteFunc(slices.Clone(msgs), func(m Message) bool { return has(b, m.ID) }))
}

func (p *pagedThread) serve(task socket.Task) *table.LSTable {
	older := p.msgs
	if before, ok := task.(*socket.FetchMessagesTask); ok {
		if cut := slices.IndexFunc(p.msgs, func(m Message) bool { return m.TimestampMS >= before.ReferenceTimestampMs }); cut >= 0 {
			older = p.msgs[:cut]
		}
	}
	start := max(0, len(older)-historyPageSize)
	return lsHistoryTable(older[start:], start > 0)
}

func servedGap(t *testing.T, missing int) (*MetaBackend, *pagedThread) {
	t.Helper()
	b, _, p := gapBackend(t, missing)
	loadedClient(t, b)
	b.latestPageFn, b.pageBeforeFn = nil, nil
	b.store.RemoveMessage("seen")
	for i := range p.msgs {
		p.msgs[i].ID = "mid.$" + p.msgs[i].ID
	}
	b.store.PutMessage(p.msgs[5])
	return b, p
}

func lateThreads(t *testing.T, count int, answer *table.LSTable) (*MetaBackend, *atomic.Int32) {
	t.Helper()
	b, _, _ := loggedInBackend(t)
	loadedClient(t, b)
	b.stubSleep(instantSleep)
	b.lsUpMS = time.Now().UnixMilli()
	asked := &atomic.Int32{}
	b.taskFn = func(context.Context, ...socket.Task) (*table.LSTable, error) {
		asked.Add(1)
		return answer, nil
	}
	for i := range count {
		id := itoa(int64(100 + i))
		b.store.PutMessage(Message{ID: "mid.$" + id, ThreadID: id, TimestampMS: 1_000_000})
		b.store.UpdateThread(id, func(rec *threadRec) { rec.IsGroup, rec.LastActivityMS = true, 9_000_000 })
	}
	return b, asked
}

func TestRefusedCatchUpsStopTogether(t *testing.T) {
	b, asked := lateThreads(t, 30, &table.LSTable{LSHandleFailedTask: []*table.LSHandleFailedTask{{Message: "rate limited"}}})
	idle := func() bool {
		running := false
		b.backfills.Range(func(any, any) bool { running = true; return false })
		return !running
	}
	for range 5 {
		b.catchUpStaleThreads()
		time.Sleep(50 * time.Millisecond)
		waitFor(t, 5*time.Second, idle)
	}
	stopped := asked.Load()
	if stopped > 20 {
		t.Fatalf("%d requests for 30 late threads while Meta refuses them", stopped)
	}
	waiting := slices.IndexFunc(b.store.ListThreads(0), func(thread Thread) bool {
		_, asked := b.checks.Load(thread.ID)
		return !asked
	})
	for range 5 {
		openThread(t, b, b.store.ListThreads(0)[waiting].ID)
	}
	if got := asked.Load() - stopped; got != 2 {
		t.Fatalf("an opened thread must be asked for once, got %d requests", got)
	}
}

func TestThePauseGrowsAndEndsWithAnAnswer(t *testing.T) {
	var r historyRefusals
	now := time.Now()
	if r.note("a", now) != 0 || r.note("a", now) != 0 || r.paused(now) {
		t.Fatal("a single thread must not stop the others")
	}
	for _, want := range []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 30 * time.Minute, 30 * time.Minute} {
		r.note("a", now)
		if got := r.note("b", now); got != want || !r.paused(now) {
			t.Fatalf("got a pause of %v instead of %v", got, want)
		}
		now = now.Add(want)
	}
	r.note("a", now)
	r.note("b", now)
	r.forget()
	r.note("a", now)
	if r.paused(now) || r.note("b", now) != time.Minute {
		t.Fatal("an answer must end the pause")
	}
}

func TestAnOldMessageDoesNotAnswerACatchUp(t *testing.T) {
	b, p := servedGap(t, 60)
	last := p.msgs[len(p.msgs)-1].TimestampMS
	b.store.PutMessage(Message{ID: "mid.$live", ThreadID: "5", TimestampMS: last + 5_000})
	b.store.UpdateThread("5", func(rec *threadRec) { rec.GapFloorMS, rec.LastActivityMS = gapSeenMS, last+5_000 })
	var once sync.Once
	b.taskFn = func(_ context.Context, tasks ...socket.Task) (*table.LSTable, error) {
		once.Do(func() {
			b.handleTable(&table.LSTable{LSUpsertMessage: []*table.LSUpsertMessage{{ThreadKey: 5, MessageId: "mid.$old", TimestampMs: gapSeenMS - 400_000, SenderId: 7, Text: "x"}}}, modeLive)
		})
		return p.serve(tasks[0]), nil
	}
	openThread(t, b, "5")
	if lost := absent(b, p.msgs[5:]); lost > 0 {
		t.Fatalf("%d messages lost", lost)
	}
}

func TestAGapFoundDuringACatchUpIsKept(t *testing.T) {
	for name, scrolling := range map[string]bool{"alone": false, "while scrolling": true} {
		t.Run(name, func(t *testing.T) { gapFoundDuringACatchUp(t, scrolling) })
	}
}

func gapFoundDuringACatchUp(t *testing.T, scrolling bool) {
	b, _, p := gapBackend(t, 60)
	before := b.pageBeforeFn
	all := slices.Clone(p.msgs)
	last := p.msgs[len(p.msgs)-1].TimestampMS
	for i := range 41 {
		all = append(all, Message{ID: fmt.Sprintf("z%04d", i), ThreadID: "5", TimestampMS: last + int64(i+1)*10_000})
	}
	var once sync.Once
	b.pageBeforeFn = func(ctx context.Context, rec threadRec, ref Message) pageResult {
		page := before(ctx, rec, ref)
		once.Do(func() {
			if scrolling {
				waiter := b.addFetchWaiter("5")
				defer b.removeFetchWaiter("5", waiter)
			}
			b.handleTable(lsHistoryTable(all[len(all)-1:], true), modeLive)
			p.msgs = all
		})
		return page
	}
	catchUpNow(b, "5")
	b.checks.Clear()
	openThread(t, b, "5")
	if lost := absent(b, all[5:]); lost > 0 {
		t.Fatalf("%d messages lost", lost)
	}
}

func TestAPageBehindTheKnownMessagesIsNotTheLatest(t *testing.T) {
	b, p := servedGap(t, 60)
	b.store.UpdateThread("5", func(rec *threadRec) { rec.LastActivityMS = gapSeenMS })
	creates := 0
	b.taskFn = func(_ context.Context, tasks ...socket.Task) (*table.LSTable, error) {
		if before, ok := tasks[0].(*socket.FetchMessagesTask); ok && before.ReferenceMessageId == "mid.$seen" {
			return lsHistoryTable(p.msgs[:5], false), nil
		} else if ok {
			return p.serve(tasks[0]), nil
		}
		if creates++; creates == 1 {
			return &table.LSTable{LSHandleFailedTask: []*table.LSHandleFailedTask{{Message: "no"}}}, nil
		}
		return p.serve(tasks[0]), nil
	}
	for range 2 {
		b.checks.Clear()
		openThread(t, b, "5")
	}
	if lost := absent(b, p.msgs[5:]); lost > 0 || b.latestByMessage.Load() {
		t.Fatalf("%d messages lost after %d thread requests", lost, creates)
	}
}

func TestAStaleThreadPageIsAskedAnotherWay(t *testing.T) {
	b, p := servedGap(t, 15)
	b.taskFn = func(_ context.Context, tasks ...socket.Task) (*table.LSTable, error) {
		if _, ok := tasks[0].(*socket.FetchMessagesTask); ok {
			return p.serve(tasks[0]), nil
		}
		return lsHistoryTable(p.msgs[:6], true), nil
	}
	openThread(t, b, "5")
	if lost := absent(b, p.msgs[5:]); lost > 0 {
		t.Fatalf("%d messages lost", lost)
	}
}

func TestALateClockDoesNotHideTheLatestMessage(t *testing.T) {
	b, p := servedGap(t, 1)
	now := time.Now().UnixMilli()
	p.msgs = []Message{{ID: "mid.$a", ThreadID: "5", TimestampMS: now - 60_000}, {ID: "mid.$new", ThreadID: "5", TimestampMS: now + 40_000}}
	b.store.PutMessage(p.msgs[0])
	b.store.UpdateThread("5", func(rec *threadRec) { rec.LastActivityMS = now - 60_000 })
	b.latestByMessage.Store(true)
	b.taskFn = func(_ context.Context, tasks ...socket.Task) (*table.LSTable, error) { return p.serve(tasks[0]), nil }
	openThread(t, b, "5")
	if !has(b, "mid.$new") {
		t.Fatal("a message dated after the local clock was left out")
	}
}

func TestAMessageWithoutRangeReopensAnArchivedThread(t *testing.T) {
	b, p := servedGap(t, 1)
	b.taskFn = func(_ context.Context, tasks ...socket.Task) (*table.LSTable, error) { return p.serve(tasks[0]), nil }
	b.store.UpdateThread("5", func(rec *threadRec) { rec.LastActivityMS, rec.Folder = gapSeenMS, FolderArchived })
	missed := p.msgs[6]
	b.handleTable(&table.LSTable{LSUpsertMessage: []*table.LSUpsertMessage{{ThreadKey: 5, MessageId: missed.ID, TimestampMs: missed.TimestampMS, SenderId: 7, Text: "x"}}}, modeLive)
	openThread(t, b, "5")
	if rec, _ := b.store.Thread("5"); !has(b, missed.ID) || rec.Folder == FolderArchived {
		t.Fatalf("got the folder %q", rec.Folder)
	}
}

func TestRepeatedReconnectionsAreSpacedOut(t *testing.T) {
	b, _, _ := loggedInBackend(t)
	client := &countingSocket{}
	start := time.Now()
	for quarter := range 96 {
		now := start.Add(time.Duration(quarter) * 15 * time.Minute)
		b.reviveLS(client, []Message{{ID: "x", TimestampMS: now.Add(-3 * time.Minute).UnixMilli()}}, now)
	}
	if client.resets < 2 || client.resets > 7 {
		t.Fatalf("got %d reconnections in a day", client.resets)
	}
}

func TestOtherDatabasesDoNotProveTheInboxIsAlive(t *testing.T) {
	b, _, _ := loggedInBackend(t)
	block := func(db int64) *table.LSTable {
		return &table.LSTable{LSExecuteFirstBlockForSyncTransactionV4: []*table.LSExecuteFirstBlockForSyncTransactionV4{{DatabaseID: db}}}
	}
	b.silences = 1
	b.noteStreamTable(block(syncGroupE2EE))
	if b.streamTables.Load() != 0 || b.silences != 1 {
		t.Fatal("a table of another database was counted")
	}
	b.noteStreamTable(block(syncGroupInbox))
	if b.streamTables.Load() != 1 || b.silences != 0 {
		t.Fatal("a table of the inbox was not counted")
	}
}

func TestTheCursorIsSavedBeforeTheConnectionIsDropped(t *testing.T) {
	b, _, _ := loggedInBackend(t)
	client := loadedClient(t, b)
	move := func(cursor string) {
		client.PostHandlePublishResponse(&table.LSTable{LSExecuteFirstBlockForSyncTransactionV4: []*table.LSExecuteFirstBlockForSyncTransactionV4{{DatabaseID: 1, CurrentCursor: client.GetCursor(1), NextCursor: cursor}}})
	}
	move("handled")
	b.teardown(true)
	move("ignored")
	b.saveState(client, true)
	raw, err := readSecretFile(b.path(stateFile), zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		SyncStore map[int64]*socket.QueryMetadata
	}
	if err = json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if got := saved.SyncStore[1].LastAppliedCursor; got == nil || *got != "handled" {
		t.Fatalf("got the cursor %v", got)
	}
}

func TestAnOldTryDoesNotHideNewActivity(t *testing.T) {
	b, p := servedGap(t, 15)
	b.catchUps.Store("5", &catchUpTry{activityMS: gapSeenMS + 5_000, count: 3})
	b.taskFn = func(_ context.Context, tasks ...socket.Task) (*table.LSTable, error) {
		if _, ok := tasks[0].(*socket.FetchMessagesTask); ok {
			return p.serve(tasks[0]), nil
		}
		return lsHistoryTable(p.msgs[:6], true), nil
	}
	openThread(t, b, "5")
	if lost := absent(b, p.msgs[5:]); lost > 0 {
		t.Fatalf("%d messages lost", lost)
	}
}

func TestAStaleAnswerGoesBackToTheFirstRequest(t *testing.T) {
	b, p := servedGap(t, 15)
	b.stubSleep(func(ctx context.Context, _ time.Duration) bool { return sleepCtx(ctx, 50*time.Millisecond) })
	b.latestByMessage.Store(true)
	b.taskFn = func(_ context.Context, tasks ...socket.Task) (*table.LSTable, error) {
		if _, ok := tasks[0].(*socket.FetchMessagesTask); ok {
			return lsHistoryTable(p.msgs[:6], true), nil
		}
		return p.serve(tasks[0]), nil
	}
	openThread(t, b, "5")
	waitFor(t, 5*time.Second, func() bool { return absent(b, p.msgs[5:]) == 0 })
}

func TestARetrySkippedByAPauseComesBack(t *testing.T) {
	b, p := servedGap(t, 15)
	release := make(chan struct{})
	b.stubSleep(func(ctx context.Context, d time.Duration) bool {
		if d == catchUpRetryDelays[0] {
			<-release
		}
		return ctx.Err() == nil
	})
	var late atomic.Bool
	b.taskFn = func(_ context.Context, tasks ...socket.Task) (*table.LSTable, error) {
		if late.Load() {
			return p.serve(tasks[0]), nil
		}
		return lsHistoryTable(p.msgs[:6], true), nil
	}
	rec, _ := b.store.Thread("5")
	b.startCatchUp(rec)
	waitFor(t, 5*time.Second, func() bool {
		_, tried := b.catchUps.Load("5")
		_, running := b.backfills.Load("5|latest")
		return tried && !running
	})
	late.Store(true)
	b.refusals.note("8", time.Now())
	b.refusals.note("9", time.Now())
	close(release)
	waitFor(t, 5*time.Second, func() bool { _, tried := b.catchUps.Load("5"); return !tried })
	b.refusals.forget()
	b.catchUpStaleThreads()
	waitFor(t, 5*time.Second, func() bool { return absent(b, p.msgs[5:]) == 0 })
}

func TestAShortThreadWithoutRangesIsSettled(t *testing.T) {
	b, _ := lateThreads(t, 0, nil)
	first, second := Message{ID: "mid.$1", TimestampMS: gapSeenMS}, Message{ID: "mid.$2", TimestampMS: gapSeenMS + 60_000}
	b.store.PutMessage(Message{ID: first.ID, ThreadID: "5", TimestampMS: gapSeenMS})
	b.store.UpdateThread("5", func(rec *threadRec) { rec.IsGroup, rec.LastActivityMS = true, second.TimestampMS })
	b.taskFn = func(_ context.Context, tasks ...socket.Task) (*table.LSTable, error) {
		if before, ok := tasks[0].(*socket.FetchMessagesTask); ok && before.ReferenceTimestampMs <= gapSeenMS {
			return &table.LSTable{LSHandleFailedTask: []*table.LSHandleFailedTask{{Message: "end"}}}, nil
		}
		page := lsHistoryTable([]Message{first, second}, true)
		page.LSInsertNewMessageRange = nil
		return page, nil
	}
	if rec := catchUpNow(b, "5"); rec.GapFloorMS != 0 || b.needsCatchUp(rec) || b.store.MessageCount("5") != 2 {
		t.Fatalf("a complete thread is asked for again and again, floor %d", rec.GapFloorMS)
	}
}

func TestAnOldArchivedThreadStaysArchived(t *testing.T) {
	b, _, _ := loggedInBackend(t)
	b.handleTable(&table.LSTable{
		LSVerifyThreadExists: []*table.LSVerifyThreadExists{{ThreadKey: 5, ThreadType: table.GROUP_THREAD, FolderName: "archived"}},
		LSUpsertMessage:      []*table.LSUpsertMessage{{ThreadKey: 5, MessageId: "mid.$x", TimestampMs: 1_000_000, SenderId: 7, Text: "x"}},
	}, modeHistory)
	if rec, _ := b.store.Thread("5"); rec.Folder != FolderArchived {
		t.Fatalf("got the folder %q", rec.Folder)
	}
}

func TestAnotherAccountStartsWithoutPauses(t *testing.T) {
	b, _, _ := loggedInBackend(t)
	now := time.Now()
	b.store.SetListRest(&unreadList{Key: 777, ActivityMS: 9_000_000, SinceMS: 5})
	b.refusals.note("8", now)
	b.refusals.note("9", now)
	b.silences, b.silentReload, b.lsRevives, b.lsRevived = 4, now, 5, now
	b.latestByMessage.Store(true)
	if err := b.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	if b.store.ListRest() != nil || b.refusals.paused(now) || b.silences != 0 || !b.silentReload.IsZero() || b.lsRevives != 0 || !b.lsRevived.IsZero() || b.latestByMessage.Load() {
		t.Fatal("the previous account left its state behind")
	}
}
