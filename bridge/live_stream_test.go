package main

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/dgw"
	"go.mau.fi/mautrix-meta/pkg/messagix/securehistory"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	"go.mau.fi/mautrix-meta/pkg/messagix/types"
)

func quietGateway(t *testing.T) *fakeGateway {
	g := newFakeGateway(t)
	g.db1Reply = func(cursor string) string { return lsPayload(syncBlock(1, cursor, cursor)) }
	return g
}

func connectGroup(t *testing.T) (*MetaBackend, *syncBuffer, *messagix.Client) {
	t.Helper()
	dir := t.TempDir()
	seedGroup(t, dir, "saved", time.Now().Add(-time.Hour))
	b, buf := openBackend(t, dir)
	t.Cleanup(b.Close)
	b.listWait = 100 * time.Millisecond
	b.stubSleep(instantSleep)
	b.syncing.Store(true)
	client := connectOffline(t, b, buf)
	b.mu.Lock()
	b.connCtx = context.Background()
	b.mu.Unlock()
	return b, buf, client
}

func sequenceBump() *table.LSTable {
	return &table.LSTable{
		LSExecuteFirstBlockForSyncTransaction: []*table.LSExecuteFirstBlockForSyncTransaction{{DatabaseID: syncGroupInbox, CurrentCursor: "a", NextCursor: "b"}},
		LSUpsertSequenceId:                    []*table.LSUpsertSequenceID{{LastAppliedMailboxSequenceId: 9}},
	}
}

func TestAStreamClosedByMetaIsReopenedAtOnce(t *testing.T) {
	g := quietGateway(t)
	_, _, client := connectGroup(t)
	g.endDB1()
	waitFor(t, 10*time.Second, func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.dials.Load() == 2 && g.db1Alive && client.IsConnected()
	})
}

func TestARepeatedStreamEndWaitsLonger(t *testing.T) {
	g := quietGateway(t)
	b, _, client := connectGroup(t)
	var mu sync.Mutex
	var waits []time.Duration
	b.stubSleep(func(_ context.Context, d time.Duration) bool {
		mu.Lock()
		defer mu.Unlock()
		waits = append(waits, d)
		return false
	})
	for ends, want := range []time.Duration{streamEndDelay, streamEndGap, 2 * streamEndGap, 4 * streamEndGap, 8 * streamEndGap, 8 * streamEndGap} {
		b.mu.Lock()
		b.streamEnds, b.lastStreamEnd, b.streamEndSeen = ends, time.Now(), 0
		b.mu.Unlock()
		b.noteStreamEnd(client)
		waitFor(t, 5*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return slices.ContainsFunc(waits, func(d time.Duration) bool { return d <= want && d > want-time.Second/2 })
		})
	}
	if g.dials.Load() != 1 {
		t.Fatal("reconnected without waiting")
	}
}

func TestStreamsClosedTogetherCountOnce(t *testing.T) {
	g := quietGateway(t)
	b, _, client := connectGroup(t)
	release := make(chan struct{})
	b.stubSleep(func(context.Context, time.Duration) bool { <-release; return true })
	for range 4 {
		b.noteStreamEnd(client)
	}
	close(release)
	waitFor(t, 10*time.Second, func() bool { return g.dials.Load() == 2 && client.IsConnected() })
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.streamEnds != 1 {
		t.Fatalf("counted %d closures", b.streamEnds)
	}
}

func TestASteadyConnectionForgetsEarlierClosures(t *testing.T) {
	quietGateway(t)
	b, _, client := connectGroup(t)
	waits := make(chan time.Duration, 4)
	b.stubSleep(func(_ context.Context, d time.Duration) bool { waits <- d; return false })
	b.mu.Lock()
	b.streamEnds, b.lastStreamEnd = 5, time.Now().Add(-streamSteadyTime)
	b.lsUpMS = time.Now().Add(-streamSteadyTime).UnixMilli()
	b.mu.Unlock()
	b.noteStreamEnd(client)
	if wait := <-waits; wait != streamEndDelay {
		t.Fatalf("waited %v", wait)
	}
}

func TestTheFirstAnswerOfAConnectionIsNotABump(t *testing.T) {
	g := newFakeGateway(t)
	g.db1Reply = func(cursor string) string {
		return lsPayload(syncBlock(1, cursor, cursor), lsCall{"upsertSequenceId", int64(9)})
	}
	dir := t.TempDir()
	seedGroup(t, dir, "saved", time.Now().Add(-time.Hour))
	b, buf := openBackend(t, dir)
	defer b.Close()
	var bumps atomic.Int32
	b.stubSleep(func(_ context.Context, d time.Duration) bool {
		if d == bumpDelay {
			bumps.Add(1)
		}
		return true
	})
	b.syncing.Store(true)
	connectOffline(t, b, buf)
	time.Sleep(50 * time.Millisecond)
	if bumps.Load() != 0 {
		t.Fatal("the answer to the connection was taken for an announcement")
	}
}

func TestABumpOutlivesItsConnection(t *testing.T) {
	quietGateway(t)
	b, _, client := connectGroup(t)
	release := make(chan struct{})
	b.stubSleep(func(context.Context, time.Duration) bool { <-release; return true })
	b.noteMailboxBump(client)
	b.setConnState(StateDisconnected)
	close(release)
	pending := func() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.bumpPending }
	waitFor(t, 5*time.Second, func() bool { return !pending() })
	if b.idleBumps != 0 {
		t.Fatal("counted without a check")
	}
}

func TestAnAnnouncementFindsAQuietThread(t *testing.T) {
	g := quietGateway(t)
	now := time.Now().UnixMilli()
	g.onTask = func(label, _ string) []lsCall {
		if label != "145" {
			return nil
		}
		return []lsCall{groupRow(5, now), listRange(now-1000, true, 5)}
	}
	b, _, client := connectGroup(t)
	asked := make(chan string, 4)
	b.latestPageFn = func(_ context.Context, rec threadRec) pageResult {
		asked <- rec.ID
		return pageResult{}
	}
	b.syncing.Store(false)
	b.noteMailboxBump(client)
	select {
	case id := <-asked:
		if id != "5" {
			t.Fatalf("asked for %s", id)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the quiet thread was not read")
	}
}

func TestAnotherAccountStartsWithoutEarlierWaits(t *testing.T) {
	b, _ := openBackend(t, t.TempDir())
	defer b.Close()
	b.idleBumps, b.streamEnds = 4, 4
	b.lastBump, b.lastStreamEnd, b.openWriteChecked = time.Now(), time.Now(), time.Now()
	b.resetAccountState()
	if b.idleBumps+b.streamEnds != 0 || !b.lastBump.IsZero() || !b.lastStreamEnd.IsZero() || !b.openWriteChecked.IsZero() {
		t.Fatal("kept the waits of the other account")
	}
}

func TestADrainedConnectionIsReplaced(t *testing.T) {
	g := quietGateway(t)
	_, _, client := connectGroup(t)
	g.write(&dgw.DrainFrame{})
	waitFor(t, 10*time.Second, func() bool { return g.dials.Load() == 2 && client.IsConnected() })
}

func TestTheLibraryDebugLinesStayOutOfTheLog(t *testing.T) {
	var out bytes.Buffer
	b := &MetaBackend{log: zerolog.New(&out).Level(zerolog.InfoLevel)}
	log := b.messagixLogger(func() *messagix.Client { return nil })
	log.Debug().Msg("hidden")
	log.Debug().Msg(streamClosedLog)
	log.Info().Msg("shown")
	if got := out.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "shown") {
		t.Fatalf("logged %q", got)
	}
}

func TestAnEmptyAnnouncementFetchesTheMessage(t *testing.T) {
	g := quietGateway(t)
	now := time.Now().UnixMilli()
	g.onTask = func(label, _ string) []lsCall {
		if label != "209" {
			return nil
		}
		msg := groupMessage(5, now, "mid.$hidden", "x")
		msg[0] = "upsertMessage"
		return []lsCall{{"insertNewMessageRange", int64(5), now, now, "mid.$hidden", "mid.$hidden", now, now, false, false, nil}, msg}
	}
	b, _, client := connectGroup(t)
	b.store.PutMessage(Message{ID: "mid.$known", ThreadID: "5", TimestampMS: now - 60_000, SenderID: "7"})
	b.store.UpdateThread("5", func(rec *threadRec) { rec.LastActivityMS, rec.GapFloorMS = now-60_000, 0 })
	b.syncing.Store(false)
	b.handleMetaEvent(client, context.Background(), sequenceBump())
	waitFor(t, 5*time.Second, func() bool { _, ok := b.store.FindMessage("mid.$hidden"); return ok })
	waitFor(t, 5*time.Second, func() bool { b.mu.Lock(); defer b.mu.Unlock(); return b.idleBumps == 0 })
}

func TestEmptyAnnouncementsWithoutNewsAreCheckedLessOften(t *testing.T) {
	quietGateway(t)
	b, _, client := connectGroup(t)
	var mu sync.Mutex
	var waits []time.Duration
	b.stubSleep(func(_ context.Context, d time.Duration) bool {
		mu.Lock()
		defer mu.Unlock()
		waits = append(waits, d.Round(time.Second/2))
		return true
	})
	for range 9 {
		b.noteMailboxBump(client)
		waitFor(t, 5*time.Second, func() bool { b.mu.Lock(); defer b.mu.Unlock(); return !b.bumpPending })
	}
	mu.Lock()
	defer mu.Unlock()
	want := []time.Duration{bumpDelay, 2 * bumpInterval, 4 * bumpInterval, 8 * bumpInterval, 16 * bumpInterval, 32 * bumpInterval, bumpIntervalMax, bumpIntervalMax, bumpIntervalMax}
	if !slices.Equal(waits, want) {
		t.Fatalf("waited %v", waits)
	}
}

func TestOnlyAnEmptyInboxChangeIsABump(t *testing.T) {
	if !isMailboxBump(sequenceBump()) {
		t.Fatal("missed the bump")
	}
	other := sequenceBump()
	other.LSExecuteFirstBlockForSyncTransaction[0].DatabaseID = syncGroupE2EE
	full := sequenceBump()
	full.LSInsertMessage = []*table.LSInsertMessage{{ThreadKey: 5, MessageId: "m"}}
	for name, tbl := range map[string]*table.LSTable{"other database": other, "with content": full, "nothing": {}} {
		if isMailboxBump(tbl) {
			t.Errorf("%s: taken for a bump", name)
		}
	}
}

func TestASnapshotFetchesThreadsWithNews(t *testing.T) {
	b, _ := openBackend(t, t.TempDir())
	defer b.Close()
	now := time.Now().UnixMilli()
	b.seenMS.Store(now - 60_000)
	asked := make(chan string, 8)
	b.latestPageFn = func(_ context.Context, rec threadRec) pageResult {
		asked <- rec.ID
		return pageResult{ok: true}
	}
	b.store.PutMessage(Message{ID: "mid.$a", ThreadID: "5", TimestampMS: now - 50_000, SenderID: "7"})
	b.store.PutMessage(Message{ID: "mid.$b", ThreadID: "6", TimestampMS: now, SenderID: "7"})
	b.store.PutMessage(Message{ID: "mid.$c", ThreadID: "7", TimestampMS: now - 500, SenderID: "7"})
	row := func(key, at int64) *table.LSDeleteThenInsertThread {
		return &table.LSDeleteThenInsertThread{ThreadKey: key, ThreadType: table.GROUP_THREAD, LastActivityTimestampMs: at, FolderName: "inbox"}
	}
	tbl := &table.LSTable{LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{row(5, now), row(6, now), row(7, now), row(8, now), row(9, now-90_000)}}
	if !isMailboxSnapshot(tbl) {
		t.Fatal("not taken for a snapshot")
	}
	b.handleMetaEvent(nil, context.Background(), tbl)
	waitFor(t, 5*time.Second, func() bool { return len(asked) >= 3 })
	got := []string{<-asked, <-asked, <-asked}
	slices.Sort(got)
	if !slices.Equal(got, []string{"5", "7", "8"}) {
		t.Fatalf("asked for %v", got)
	}
	time.Sleep(50 * time.Millisecond)
	if len(asked) != 0 {
		t.Fatalf("also asked for %s", <-asked)
	}
}

func TestAStateFromAnOlderVersionIsNotReused(t *testing.T) {
	quietGateway(t)
	dir := t.TempDir()
	seedGroup(t, dir, "saved", time.Now())
	b, _ := openBackend(t, dir)
	defer b.Close()
	old := bytes.Replace(dumpedConnection(t, "saved", time.Now()), []byte(`"MessengerOpenWrite":true`), []byte(`"Old":1`), 1)
	if err := writeSecretFile(b.path(stateFile), old); err != nil {
		t.Fatal(err)
	}
	loaded := errors.New("page loaded")
	b.loadPageFn = func(context.Context, *messagix.Client) (types.UserInfo, *table.LSTable, error) {
		return nil, nil, loaded
	}
	if err := b.connectOnce(context.Background()); !errors.Is(err, loaded) {
		t.Fatalf("connected with the old state: %v", err)
	}
}

func TestAnOldPageIsReadAgainWhenTheInboxGoesSilent(t *testing.T) {
	for name, c := range map[string]struct {
		openWrite bool
		age       time.Duration
		want      bool
	}{
		"old page":    {false, 3 * time.Hour, true},
		"recent page": {false, time.Hour, false},
		"known":       {true, 3 * time.Hour, false},
	} {
		t.Run(name, func(t *testing.T) {
			quietGateway(t)
			dir := t.TempDir()
			now := time.Now()
			seedGroup(t, dir, "saved", now)
			b, buf := openBackend(t, dir)
			defer b.Close()
			b.syncing.Store(true)
			state := dumpedConnection(t, "saved", now)
			if !c.openWrite {
				state = bytes.Replace(state, []byte(`"MessengerOpenWrite":true`), []byte(`"MessengerOpenWrite":false`), 1)
			}
			if err := writeSecretFile(b.path(stateFile), state); err != nil {
				t.Fatal(err)
			}
			client := connectOffline(t, b, buf)
			b.loadPageFn = func(ctx context.Context, _ *messagix.Client) (types.UserInfo, *table.LSTable, error) {
				<-ctx.Done()
				return nil, nil, ctx.Err()
			}
			b.recheckOpenWrite(client, now.Add(c.age))
			if b.isCurrent(client) == c.want {
				t.Fatalf("reloaded: %v", !c.want)
			}
			if c.want && b.openWriteChecked.IsZero() {
				t.Fatal("the next announcement would reload again")
			}
		})
	}
}

func TestABackupWithoutPINCountsAsNone(t *testing.T) {
	for name, err := range map[string]error{"no backup": securehistory.ErrNoBackup, "no PIN": nil} {
		if _, got := requirePIN(&securehistory.Backup{ID: "1"}, err); !errors.Is(got, securehistory.ErrNoPINBackup) {
			t.Errorf("%s: %v", name, got)
		}
	}
	other := errors.New("other")
	if _, got := requirePIN(nil, other); !errors.Is(got, other) {
		t.Errorf("other error: %v", got)
	}
}
