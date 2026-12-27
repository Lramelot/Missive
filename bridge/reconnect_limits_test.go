package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	"go.mau.fi/mautrix-meta/pkg/messagix/types"
	"go.mau.fi/whatsmeow"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

type fakeAccount int64

func (a fakeAccount) GetUsername() string  { return "" }
func (a fakeAccount) GetName() string      { return "Me" }
func (a fakeAccount) GetAvatarURL() string { return "" }
func (a fakeAccount) GetFBID() int64       { return int64(a) }

func pageOf(account fakeAccount, err error) func(context.Context, *messagix.Client) (types.UserInfo, *table.LSTable, error) {
	return func(context.Context, *messagix.Client) (types.UserInfo, *table.LSTable, error) {
		return account, &table.LSTable{}, err
	}
}

func unopenedE2EE(t *testing.T, b *MetaBackend) (opened *atomic.Int32) {
	t.Helper()
	b.e2eeMu.Lock()
	defer b.e2eeMu.Unlock()
	container, err := b.containerLocked(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	b.waDevice = container.NewDevice()
	b.waDevice.ID = &waTypes.JID{User: testSelf, Device: 1, Server: waTypes.MessengerServer}
	opened = &atomic.Int32{}
	b.waConnectFn = func(*whatsmeow.Client) error {
		opened.Add(1)
		return nil
	}
	return opened
}

func e2eeStates(t *testing.T, buf *syncBuffer) string {
	t.Helper()
	var states []string
	for _, raw := range eventsOf(t, buf, EventE2EEConnection) {
		states = append(states, string(raw))
	}
	return strings.Join(states, " ")
}

func elapseSinceFullReconnect(b *MetaBackend, d time.Duration) {
	b.mu.Lock()
	b.lastFullReco = b.lastFullReco.Add(-d)
	b.mu.Unlock()
}

func TestRepeatedFullReconnectsAreSpacedOut(t *testing.T) {
	b, _, _ := liveBackend(t)
	blockedConnect(b)
	var ran []int
	for minute := 0; minute <= 200; minute += 2 {
		if b.fullReconnect("encrypted socket rejected the session", true) {
			ran = append(ran, minute)
		}
		elapseSinceFullReconnect(b, 2*time.Minute)
	}
	if want := []int{0, 2, 6, 14, 30, 62, 122, 182}; !slices.Equal(ran, want) {
		t.Fatalf("the page must be reloaded less and less often, at most once an hour: got %v want %v", ran, want)
	}
}

func TestStableConnectionOrNewLoginForgetsTheReloads(t *testing.T) {
	for name, forget := range map[string]func(b *MetaBackend){
		"stable": func(b *MetaBackend) {
			b.e2eeUpMS.Store(time.Now().Add(-e2eeStableTime).UnixMilli())
			b.checkE2EE(context.Background(), &e2eeWatch{}, time.Now())
		},
		"logout": func(b *MetaBackend) {
			saved, sess := b.cookies, b.sess
			if err := b.Logout(context.Background()); err != nil {
				t.Fatal(err)
			}
			b.mu.Lock()
			b.cookies, b.sess = saved, sess
			b.mu.Unlock()
		},
		"login": func(b *MetaBackend) { loginAgain(t, b) },
	} {
		b, _, _ := liveBackend(t)
		blockedConnect(b)
		for range 5 {
			elapseSinceFullReconnect(b, time.Hour)
			if !b.fullReconnect("test", true) {
				t.Fatal("an hour must always be enough")
			}
		}
		elapseSinceFullReconnect(b, fullReconnectGap)
		if b.fullReconnect("test", true) {
			t.Fatalf("%s: two minutes must not be enough after five reloads", name)
		}
		forget(b)
		if !b.fullReconnect("test", true) {
			t.Errorf("%s: the reloads must be forgotten", name)
		}
	}
}

func loginAgain(t *testing.T, b *MetaBackend) {
	t.Helper()
	b.loadPageFn = pageOf(999, nil)
	if _, err := b.Login(context.Background(), map[string]string{"xs": "x", "c_user": testSelf, "datr": "d", "sb": "s"}); err != nil {
		t.Fatal(err)
	}
}

func TestRateLimitedPageIsRetriedSlowly(t *testing.T) {
	b, _, _ := loggedInBackend(t)
	var waits []time.Duration
	b.stubSleep(func(ctx context.Context, d time.Duration) bool {
		waits = append(waits, d)
		return len(waits) < 15
	})
	b.connectFn = func(ctx context.Context) error { return fmt.Errorf("page: %w", httpclient.ErrRateLimited) }
	b.connectLoop(context.Background())
	if last := waits[len(waits)-1]; last < 4*time.Minute || slices.Max(waits) > versionErrorBackoff {
		t.Fatalf("a rate limited page must be asked at most every five minutes or so, got %v", waits)
	}
}

func TestKeepAliveCutIsADisconnection(t *testing.T) {
	b, client, buf := liveBackend(t)
	cli := offlineE2EE(t, b)
	b.store.PutMessage(Message{ID: "m", ThreadID: "5", TimestampMS: 1_000})
	b.store.UpdateThread("5", func(rec *threadRec) { rec.LastActivityMS = 1_000 })
	ctx := context.Background()
	floor := func() int64 {
		rec, _ := b.store.Thread("5")
		return rec.GapFloorMS
	}
	b.handleWAEvent(ctx, client, cli, &events.Connected{})
	b.handleWAEvent(ctx, client, cli, &events.KeepAliveTimeout{ErrorCount: 1, LastSuccess: time.Now().Add(-30 * time.Second)})
	if floor() != 0 || b.e2eeUpMS.Load() == 0 {
		t.Fatal("a single lost ping is not a cut")
	}
	b.handleWAEvent(ctx, client, cli, &events.KeepAliveTimeout{ErrorCount: 9, LastSuccess: time.Now().Add(-5 * time.Minute)})
	if got := e2eeStates(t, buf); got != `{"state":"connected"} {"state":"disconnected"}` || floor() != 1_000 || b.e2eeUpMS.Load() != 0 {
		t.Fatalf("whatsmeow cuts the socket without a Disconnected event: events %s, floor %d, up %d", got, floor(), b.e2eeUpMS.Load())
	}
}

func TestDetachedClientIsCutBeforeItsPlaceIsFree(t *testing.T) {
	for name, detach := range map[string]func(b *MetaBackend, cli *whatsmeow.Client){
		"detach": func(b *MetaBackend, cli *whatsmeow.Client) { b.detachE2EE(cli) },
		"device reset": func(b *MetaBackend, cli *whatsmeow.Client) {
			b.resetE2EEDevice(context.Background(), cli, nil)
		},
	} {
		b, _, _ := liveBackend(t)
		recordedWaits(b)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		accepted := make(chan net.Conn, 1)
		go func() {
			if c, err := ln.Accept(); err == nil {
				accepted <- c
			}
		}()
		cli := offlineE2EE(t, b)
		cli.MessengerConfig = &whatsmeow.MessengerConfig{BaseURL: "http://127.0.0.1", WebsocketURL: "ws://" + ln.Addr().String()}
		go cli.Connect()
		conn := <-accepted
		detached := make(chan struct{})
		go func() {
			detach(b, cli)
			close(detached)
		}()
		free := false
		for range 20 {
			time.Sleep(10 * time.Millisecond)
			if b.e2eeMu.TryLock() {
				free = free || b.e2ee == nil
				b.e2eeMu.Unlock()
			}
		}
		conn.Close()
		ln.Close()
		<-detached
		if free {
			t.Errorf("%s: another client could start while the old one was still connecting", name)
		}
		if b.currentE2EE() != nil {
			t.Errorf("%s: the old client keeps its place", name)
		}
	}
}

func TestDownEncryptedClientIsReplacedWithoutAGap(t *testing.T) {
	b, _, _ := liveBackend(t)
	waits := recordedWaits(b)
	opened := unopenedE2EE(t, b)
	ctx, client, _ := b.liveConnection()
	b.startE2EE(ctx, client)
	now := time.Now()
	var watch e2eeWatch
	var replaced []int
	for minute := range 60 {
		before := b.currentE2EE()
		b.checkE2EE(ctx, &watch, now.Add(time.Duration(minute)*time.Minute))
		if after := b.currentE2EE(); after == nil {
			t.Fatalf("no encrypted client is left at minute %d", minute)
		} else if after != before {
			replaced = append(replaced, minute)
		}
	}
	if want := []int{2, 7, 15, 27, 39, 51}; !slices.Equal(replaced, want) {
		t.Fatalf("the replacements must be spaced up to ten minutes, got %v want %v", replaced, want)
	}
	if len(waits) != 0 || int(opened.Load()) != len(replaced)+1 {
		t.Fatalf("each replacement must connect at once, got %d waits and %d connections", len(waits), opened.Load())
	}
}

func TestEncryptedClientIsCappedWhenItConnects(t *testing.T) {
	b, client, _ := liveBackend(t)
	unopenedE2EE(t, b)
	ctx, _, _ := b.liveConnection()
	b.startE2EE(ctx, client)
	cli := b.currentE2EE()
	if cli == nil || cli.AutoReconnectHook == nil {
		t.Fatal("the reconnections of the encrypted client are not capped")
	}
	cli.AutoReconnectErrors = 400
	if !cli.AutoReconnectHook(errors.New("offline")) || cli.AutoReconnectErrors != maxE2EEReconnectErrors {
		t.Fatalf("got %d failures counted", cli.AutoReconnectErrors)
	}
}

func TestOnlyOneEncryptedRetryIsPending(t *testing.T) {
	b, client, _ := liveBackend(t)
	release := make(chan struct{})
	var waiting, woken atomic.Int32
	b.stubSleep(func(ctx context.Context, d time.Duration) bool {
		if d <= persistDelay {
			return ctx.Err() == nil
		}
		if waiting.Add(1) > 6 {
			return false
		}
		<-release
		woken.Add(1)
		return true
	})
	b.mu.Lock()
	b.sess.User.ID = "0"
	ctx := b.connCtx
	b.mu.Unlock()
	for range 6 {
		b.startE2EE(ctx, client)
	}
	waitFor(t, 5*time.Second, func() bool { return waiting.Load() == 6 })
	close(release)
	waitFor(t, 5*time.Second, func() bool { return woken.Load() == 6 && b.e2eeRetries.Load() >= 7 })
	time.Sleep(50 * time.Millisecond)
	if got := b.e2eeRetries.Load(); got != 7 {
		t.Fatalf("six failures must leave one pending retry, got %d attempts", got-6)
	}
}

func TestEncryptedRetryOfAnOldConnectionStops(t *testing.T) {
	b, client, _ := liveBackend(t)
	slept := make(chan struct{}, 10)
	b.stubSleep(func(ctx context.Context, d time.Duration) bool {
		if d > persistDelay {
			slept <- struct{}{}
		}
		return len(slept) < 2
	})
	b.mu.Lock()
	b.sess.User.ID = "0"
	b.client = nil
	b.mu.Unlock()
	b.scheduleE2EERetry(context.Background(), client)
	<-slept
	time.Sleep(50 * time.Millisecond)
	if got := b.e2eeRetries.Load(); got != 1 {
		t.Fatalf("a replaced connection must not start the encrypted client again, got %d attempts", got)
	}
}

func TestEncryptedCutsReachTheApp(t *testing.T) {
	want := `{"state":"connected"} {"state":"disconnected"}`
	b, client, buf := liveBackend(t)
	blockedConnect(b)
	b.handleWAEvent(context.Background(), client, offlineE2EE(t, b), &events.Connected{})
	b.fullReconnect("test", true)
	if got := e2eeStates(t, buf); got != want {
		t.Errorf("full reconnect: got %s", got)
	}
	b, client, buf = liveBackend(t)
	recordedWaits(b)
	unopenedE2EE(t, b)
	b.waConnectFn = func(*whatsmeow.Client) error { return errors.New("refused") }
	b.emitE2EEConnection(StateConnected, "")
	b.startE2EE(context.Background(), client)
	if got := e2eeStates(t, buf); got != want {
		t.Errorf("failed start: got %s", got)
	}
}

func TestStaleEncryptedClientIsCutWhenItConnects(t *testing.T) {
	b, client, _ := liveBackend(t)
	stale := offlineE2EE(t, b)
	current := offlineE2EE(t, b)
	b.handleWAEvent(context.Background(), client, stale, &events.Connected{})
	if !stale.DangerousInternals().IsExpectedDisconnect() {
		t.Fatal("a replaced encrypted client must stop connecting")
	}
	b.handleWAEvent(context.Background(), client, current, &events.Connected{})
	if current.DangerousInternals().IsExpectedDisconnect() || b.currentE2EE() != current {
		t.Fatal("the current encrypted client must stay connected")
	}
}

func TestRejectedStateIsNotWrittenBack(t *testing.T) {
	b, client, _ := liveBackend(t)
	blockedConnect(b)
	b.saveState(client, true)
	b.store.PutMessage(Message{ID: "m", ThreadID: "5", TimestampMS: 1_000})
	b.store.saveMu.Lock()
	saved, dropped := make(chan struct{}), make(chan struct{})
	go func() {
		b.saveState(client, true)
		close(saved)
	}()
	time.Sleep(50 * time.Millisecond)
	go func() {
		b.fullReconnect("test", true)
		close(dropped)
	}()
	time.Sleep(50 * time.Millisecond)
	b.store.saveMu.Unlock()
	<-saved
	<-dropped
	b.saveState(client, true)
	if _, err := os.Stat(b.path(stateFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the rejected tokens are written back after their removal")
	}
}

func TestEveryDisconnectionFreezesTheGapFloors(t *testing.T) {
	ctx := context.Background()
	for name, cut := range map[string]func(b *MetaBackend, client *messagix.Client){
		"main socket": func(b *MetaBackend, client *messagix.Client) {
			b.handleMetaEvent(client, ctx, &messagix.TransientDisconnectEvent{Err: errors.New("eof"), ConnectionAttempts: 1})
		},
		"encrypted socket": func(b *MetaBackend, client *messagix.Client) {
			b.handleWAEvent(ctx, client, offlineE2EE(t, b), &events.Disconnected{})
		},
		"encrypted client restarted": func(b *MetaBackend, client *messagix.Client) {
			recordedWaits(b)
			b.restartE2EE(ctx, offlineE2EE(t, b), client)
		},
		"full reconnect": func(b *MetaBackend, client *messagix.Client) {
			blockedConnect(b)
			b.fullReconnect("test", true)
		},
		"page load": func(b *MetaBackend, client *messagix.Client) {
			b.loadPageFn = pageOf(0, errors.New("offline"))
			b.connectOnce(ctx)
		},
		"login": func(b *MetaBackend, client *messagix.Client) { loginAgain(t, b) },
	} {
		b, client, _ := liveBackend(t)
		b.store.UpdateThread("5", func(rec *threadRec) { rec.LastActivityMS = 1_000 })
		b.store.PutMessage(Message{ID: "m", ThreadID: "5", TimestampMS: 1_000})
		cut(b, client)
		if rec, _ := b.store.Thread("5"); rec.GapFloorMS != 1_000 {
			t.Errorf("%s: floor %d", name, rec.GapFloorMS)
		}
	}
}

func TestLoadedCacheHasItsGapFloors(t *testing.T) {
	b, _, dir := loggedInBackend(t)
	b.store.UpdateThread("5", func(rec *threadRec) { rec.LastActivityMS = 1_000 })
	b.store.PutMessage(Message{ID: "m", ThreadID: "5", TimestampMS: 1_000})
	b.Close()
	next, err := NewMetaBackend(dir, "", NewOutput(&syncBuffer{}, zerolog.Nop()), zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(next.Close)
	if rec, ok := next.store.Thread("5"); !ok || rec.GapFloorMS != 1_000 {
		t.Fatalf("the downtime of the bridge is a cut: known %v floor %d", ok, rec.GapFloorMS)
	}
}

func TestWakeReachesBothSockets(t *testing.T) {
	b, _, _ := liveBackend(t)
	opened := unopenedE2EE(t, b)
	cli := offlineE2EE(t, b)
	b.mu.Lock()
	b.connState = StateDisconnected
	b.lsRetryUntil = time.Now().Add(time.Minute)
	b.mu.Unlock()
	if err := b.Wake(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool {
		b.mu.Lock()
		ls := b.lsRetryUntil.IsZero()
		b.mu.Unlock()
		current := b.currentE2EE()
		return ls && current != nil && current != cli && opened.Load() == 1
	})
}

type fakeSocket struct {
	open             bool
	resets, connects int
}

func (f *fakeSocket) IsConnected() bool             { return f.open }
func (f *fakeSocket) ForceReconnect()               { f.resets++ }
func (f *fakeSocket) ResetConnection()              { f.resets++ }
func (f *fakeSocket) Connect(context.Context) error { f.connects++; return nil }

func TestWakeReopensTheOpenSockets(t *testing.T) {
	b, _, _ := liveBackend(t)
	settled := time.Now().Add(-time.Hour).UnixMilli()
	b.mu.Lock()
	b.lsUpMS = settled
	b.mu.Unlock()
	ls := &fakeSocket{open: true}
	b.wakeLS(context.Background(), ls)
	if ls.resets != 1 || ls.connects != 0 {
		t.Fatalf("an open main socket must be reopened: %+v", ls)
	}
	b.mu.Lock()
	b.lsRetryUntil = time.Now().Add(time.Minute)
	b.mu.Unlock()
	waiting := &fakeSocket{}
	b.wakeLS(context.Background(), waiting)
	if waiting.resets != 0 || waiting.connects != 1 {
		t.Fatalf("a waiting main socket must connect at once: %+v", waiting)
	}
	for name, c := range map[string]struct {
		open   bool
		up     int64
		resets int
	}{
		"settled": {true, settled, 1},
		"recent":  {true, time.Now().UnixMilli(), 0},
		"closed":  {false, settled, 0},
	} {
		b.e2eeUpMS.Store(c.up)
		wa := &fakeSocket{open: c.open}
		if open := b.resetOpenE2EE(wa); open != c.open || wa.resets != c.resets {
			t.Errorf("%s: open %v, %d resets", name, open, wa.resets)
		}
	}
}

func TestTeardownDropsTheEncryptedClient(t *testing.T) {
	b, _, _ := liveBackend(t)
	offlineE2EE(t, b)
	b.teardown(false)
	if b.currentE2EE() != nil {
		t.Fatal("the encrypted client outlives its connection")
	}
}

func TestWakeRestartsAfterACheckpoint(t *testing.T) {
	b, _, _ := loggedInBackend(t)
	var calls atomic.Int32
	b.connectFn = func(ctx context.Context) error {
		if calls.Add(1) == 1 {
			return fmt.Errorf("page: %w", httpclient.ErrCheckpointRequired)
		}
		<-ctx.Done()
		return ctx.Err()
	}
	if err := b.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool { return calls.Load() == 1 })
	time.Sleep(50 * time.Millisecond)
	if err := b.Wake(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool { return calls.Load() == 2 })
}

func TestConnectionIsWatched(t *testing.T) {
	b, _, _ := loggedInBackend(t)
	blockedConnect(b)
	b.watchEvery = 5 * time.Millisecond
	b.e2eeResets.Store(maxE2EEDeviceResets)
	b.e2eeUpMS.Store(time.Now().Add(-time.Hour).UnixMilli())
	if err := b.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, func() bool { return b.e2eeResets.Load() == 0 })
}

func TestWatchRefreshesEveryQuarterHour(t *testing.T) {
	b, _, _ := historySyncBackend(t, &failingHistory{})
	refreshes := 0
	b.refreshFn = func(context.Context, *messagix.Client) bool { refreshes++; return false }
	last := time.Now()
	start := last
	var watch e2eeWatch
	for minute := range 46 {
		b.watchTick(context.Background(), &watch, &last, start.Add(time.Duration(minute)*time.Minute))
	}
	if refreshes != 3 || refreshInterval != 15*time.Minute {
		t.Fatalf("got %d refreshes in 45 minutes", refreshes)
	}
}

func TestPeriodicRefreshReloadsAnExpiredPage(t *testing.T) {
	b, client, _ := historySyncBackend(t, &failingHistory{})
	calls := blockedConnect(b)
	staleThreads(b, 1)
	var pages atomic.Int32
	b.refreshFn = func(context.Context, *messagix.Client) bool { return true }
	b.latestPageFn = func(ctx context.Context, rec threadRec) pageResult { pages.Add(1); return pageResult{ok: true} }
	b.refreshPeriodically()
	waitFor(t, 5*time.Second, func() bool { return calls.Load() == 1 })
	if b.isCurrent(client) || pages.Load() != 0 {
		t.Fatal("expired page tokens must reload the page before anything else is asked")
	}
}

func TestBridgeStartsWithTheShortLimits(t *testing.T) {
	const key = "MISSIVE_TEST_DATA_DIR"
	if dir := os.Getenv(key); dir != "" {
		os.Args = []string{"bridge", "--data-dir", dir}
		flag.CommandLine = flag.NewFlagSet("bridge", flag.ExitOnError)
		if code := run(); code != 0 || messagix.MaxConnectBackoff != lsReconnectLimit || whatsmeow.KeepAliveMaxFailTime != e2eeKeepAliveFail {
			t.Fatalf("exit %d, limits %v and %v", code, messagix.MaxConnectBackoff, whatsmeow.KeepAliveMaxFailTime)
		}
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestBridgeStartsWithTheShortLimits$")
	cmd.Env = append(os.Environ(), key+"="+t.TempDir())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
}
