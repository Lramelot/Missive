package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/dgw"
	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"
	"go.mau.fi/mautrix-meta/pkg/messagix/securehistory"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	"go.mau.fi/mautrix-meta/pkg/messagix/types"
	"go.mau.fi/whatsmeow"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func networkError() error {
	return &url.Error{Op: "Get", URL: "https://example.invalid", Err: &net.OpError{Op: "dial", Err: errors.New("network is unreachable")}}
}

func offlineE2EE(t *testing.T, b *MetaBackend) *whatsmeow.Client {
	t.Helper()
	b.e2eeMu.Lock()
	defer b.e2eeMu.Unlock()
	container, err := b.containerLocked(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	cli := whatsmeow.NewClient(container.NewDevice(), nil)
	b.e2ee = cli
	return cli
}

func recordedWaits(b *MetaBackend) chan time.Duration {
	waits := make(chan time.Duration, 100)
	b.stubSleep(func(ctx context.Context, d time.Duration) bool {
		waits <- d
		return false
	})
	return waits
}

func nextWait(t *testing.T, waits chan time.Duration) time.Duration {
	t.Helper()
	select {
	case d := <-waits:
		return d
	case <-time.After(5 * time.Second):
		t.Fatal("nothing was scheduled")
		return 0
	}
}

func liveBackend(t *testing.T) (*MetaBackend, *messagix.Client, *syncBuffer) {
	t.Helper()
	b, buf, _ := loggedInBackend(t)
	client := loadedClient(t, b)
	ctx, cancel := context.WithCancel(context.Background())
	b.mu.Lock()
	b.connCtx, b.connCancel = ctx, cancel
	b.mu.Unlock()
	return b, client, buf
}

func blockedConnect(b *MetaBackend) *atomic.Int32 {
	var calls atomic.Int32
	b.connectFn = func(ctx context.Context) error {
		calls.Add(1)
		<-ctx.Done()
		return ctx.Err()
	}
	return &calls
}

func TestConnectionLimitsAreShort(t *testing.T) {
	backoff, keepAlive := messagix.MaxConnectBackoff, whatsmeow.KeepAliveMaxFailTime
	t.Cleanup(func() { messagix.MaxConnectBackoff, whatsmeow.KeepAliveMaxFailTime = backoff, keepAlive })
	applyConnectionLimits()
	if messagix.MaxConnectBackoff != 30*time.Second || whatsmeow.KeepAliveMaxFailTime != time.Minute || maxConnectBackoff != time.Minute || e2eeDownLimit != 90*time.Second {
		t.Fatalf("unexpected limits %v %v %v %v", messagix.MaxConnectBackoff, whatsmeow.KeepAliveMaxFailTime, maxConnectBackoff, e2eeDownLimit)
	}
}

func TestE2EEReconnectWaitIsCapped(t *testing.T) {
	b, _, _ := loggedInBackend(t)
	cli := offlineE2EE(t, b)
	capE2EEReconnects(cli)
	for _, count := range []int{1, 15, 16, 400} {
		cli.AutoReconnectErrors = count
		if !cli.AutoReconnectHook(errors.New("offline")) {
			t.Fatal("the encrypted socket must keep reconnecting")
		}
		if wait := time.Duration(cli.AutoReconnectErrors) * 2 * time.Second; wait > 30*time.Second || (count < 15 && cli.AutoReconnectErrors != count) {
			t.Fatalf("after %d failures the next wait is %v", count, wait)
		}
	}
}

func TestMissingPageVersionIsRetriedSlowly(t *testing.T) {
	b, _, _ := loggedInBackend(t)
	rec := &recordingEmitter{}
	b.out = rec
	var waits []time.Duration
	b.stubSleep(func(ctx context.Context, d time.Duration) bool {
		waits = append(waits, d)
		return true
	})
	calls := 0
	b.connectFn = func(ctx context.Context) error {
		calls++
		if calls <= 12 {
			return fmt.Errorf("page: %w", httpclient.ErrVersionIDNotFound)
		}
		return nil
	}
	b.connectLoop(context.Background())
	if calls != 13 {
		t.Fatalf("a page without a version must be retried, got %d attempts", calls)
	}
	if last := waits[len(waits)-1]; last <= maxConnectBackoff || slices.Max(waits) > versionErrorBackoff {
		t.Fatalf("the waits must grow up to %v, got %v", versionErrorBackoff, waits)
	}
	for _, evt := range rec.snapshot() {
		if evt.State == StateError {
			t.Fatalf("a page without a version is not a fatal error: %+v", evt)
		}
	}
}

func TestWakeInterruptsTheRetryWait(t *testing.T) {
	b, _, _ := loggedInBackend(t)
	waiting := make(chan struct{}, 10)
	b.stubSleep(func(ctx context.Context, d time.Duration) bool {
		waiting <- struct{}{}
		<-ctx.Done()
		return false
	})
	var calls atomic.Int32
	b.connectFn = func(ctx context.Context) error {
		calls.Add(1)
		return networkError()
	}
	if err := b.Connect(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-waiting
	if err := b.Wake(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-waiting
	if calls.Load() != 2 {
		t.Fatalf("a wake must retry at once, got %d attempts", calls.Load())
	}
	for range 5 {
		if err := b.Wake(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if calls.Load() != 2 {
		t.Fatalf("wakes must be grouped, got %d attempts", calls.Load())
	}
	b.mu.Lock()
	b.lastWake = time.Now().Add(-wakeInterval)
	b.mu.Unlock()
	if err := b.Wake(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-waiting
	if calls.Load() != 3 {
		t.Fatalf("a later wake must retry again, got %d attempts", calls.Load())
	}
}

func TestWakeRestartsOnlyAConnectionStoppedByAnError(t *testing.T) {
	for _, c := range []struct {
		state    string
		loggedIn bool
		want     int32
	}{{StateError, true, 1}, {"", true, 0}, {StateError, false, 0}} {
		b, _, _ := loggedInBackend(t)
		calls := blockedConnect(b)
		b.mu.Lock()
		b.connState = c.state
		if !c.loggedIn {
			b.cookies = nil
		}
		b.mu.Unlock()
		if err := b.Wake(context.Background()); err != nil {
			t.Fatal(err)
		}
		if c.want == 0 {
			time.Sleep(50 * time.Millisecond)
		} else {
			waitFor(t, 5*time.Second, func() bool { return calls.Load() > 0 })
		}
		if calls.Load() != c.want {
			t.Errorf("state %q logged in %v: %d attempts, want %d", c.state, c.loggedIn, calls.Load(), c.want)
		}
	}
}

func TestWakeOnlyTouchesASettledOrWaitingSocket(t *testing.T) {
	now := time.Now()
	for name, c := range map[string]struct {
		open    bool
		state   string
		up      time.Duration
		retryIn time.Duration
		want    wakeAction
	}{
		"settled":          {true, StateConnected, time.Hour, 0, wakeReset},
		"just connected":   {true, StateConnected, time.Second, 0, wakeNothing},
		"still syncing":    {true, StateDisconnected, time.Hour, 0, wakeNothing},
		"waiting to retry": {false, StateDisconnected, time.Hour, 20 * time.Second, wakeConnect},
		"dialing":          {false, StateDisconnected, time.Hour, -time.Second, wakeNothing},
	} {
		b, _, _ := loggedInBackend(t)
		b.mu.Lock()
		b.connState = c.state
		b.lsUpMS = now.Add(-c.up).UnixMilli()
		b.lsRetryUntil = now.Add(c.retryIn)
		b.mu.Unlock()
		if got := b.lsWakeAction(c.open, now); got != c.want {
			t.Errorf("%s: got %d want %d", name, got, c.want)
		}
		if c.want == wakeConnect && b.lsWakeAction(c.open, now) != wakeNothing {
			t.Errorf("%s: the same wait must not be interrupted twice", name)
		}
	}
}

func TestDisconnectionRecordsTheRetryWindow(t *testing.T) {
	b, client, _ := liveBackend(t)
	retryIn := func() time.Duration {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.lsRetryUntil.IsZero() {
			return 0
		}
		return time.Until(b.lsRetryUntil)
	}
	b.mu.Lock()
	b.lsUpMS = time.Now().Add(-time.Hour).UnixMilli()
	b.mu.Unlock()
	b.handleMetaEvent(client, context.Background(), &messagix.TransientDisconnectEvent{Err: errors.New("eof"), ConnectionAttempts: 1})
	if got := retryIn(); got != 0 {
		t.Fatalf("messagix redials a long connection at once, got a window of %v", got)
	}
	b.handleMetaEvent(client, context.Background(), &messagix.TransientDisconnectEvent{Err: errors.New("dial"), ConnectionAttempts: 3})
	if got := retryIn(); got <= 7*time.Second || got > 8*time.Second {
		t.Fatalf("the third attempt waits 8 s, got %v", got)
	}
	b.handleMetaEvent(client, context.Background(), &messagix.TransientDisconnectEvent{Err: errors.New("dial"), ConnectionAttempts: 40})
	if got := retryIn(); got > messagix.MaxConnectBackoff {
		t.Fatalf("the window must follow the messagix cap, got %v", got)
	}
}

func TestAlreadyOpenSocketIsNotReportedAsDisconnected(t *testing.T) {
	b, client, buf := liveBackend(t)
	b.handleMetaEvent(client, context.Background(), &messagix.TransientDisconnectEvent{Err: dgw.ErrSocketAlreadyOpen, ConnectionAttempts: 1})
	if n := len(eventsOf(t, buf, EventConnection)); n != 0 {
		t.Fatalf("an open socket is not a disconnection, got %d events", n)
	}
}

func TestWakeReplacesAnEncryptedClientThatWaits(t *testing.T) {
	b, client, _ := liveBackend(t)
	opened := unopenedE2EE(t, b)
	cli := offlineE2EE(t, b)
	b.wakeE2EE(context.Background(), client)
	if current := b.currentE2EE(); current == cli || current == nil || opened.Load() != 1 {
		t.Fatal("a wake must replace an encrypted client that waits to reconnect")
	}
}

func TestDemoWake(t *testing.T) {
	buf := &syncBuffer{}
	out := NewOutput(buf, zerolog.Nop())
	demo := NewDemoBackend(t.TempDir(), "", out, zerolog.Nop())
	t.Cleanup(demo.Close)
	disp := NewDispatcher(demo, out, zerolog.Nop())
	disp.HandleLine([]byte(`{"id":1,"cmd":"wake"}`))
	disp.Wait()
	resp, ok := responseFor(t, buf, 1)
	if !ok || resp["ok"] != true {
		t.Fatalf("wake must answer an empty result, got %v", resp)
	}
}

func TestFullReconnectReportsRefusal(t *testing.T) {
	b, _, _ := liveBackend(t)
	calls := blockedConnect(b)
	if !b.fullReconnect("test", true) {
		t.Fatal("the first full reconnect must run")
	}
	waitFor(t, 5*time.Second, func() bool { return calls.Load() == 1 })
	if b.fullReconnect("test", true) {
		t.Fatal("a second full reconnect within two minutes must be refused")
	}
	b.mu.Lock()
	b.reconnecting = true
	b.mu.Unlock()
	if !b.fullReconnect("test", true) {
		t.Fatal("a full reconnect already running must count as started")
	}
	b.mu.Lock()
	b.reconnecting = false
	b.lastFullReco = time.Time{}
	saved := b.cookies
	b.cookies = nil
	b.mu.Unlock()
	if b.fullReconnect("test", true) {
		t.Fatal("a logged out backend must not reconnect")
	}
	b.mu.Lock()
	b.cookies = saved
	b.mu.Unlock()
}

func TestNetworkFailuresKeepTheConnectionState(t *testing.T) {
	for name, c := range map[string]struct {
		err  error
		keep bool
	}{
		"network":     {networkError(), true},
		"invalidated": {&url.Error{Op: "Get", URL: "https://example.invalid", Err: httpclient.ErrTokenInvalidated}, false},
		"other":       {errors.New("bad token"), false},
	} {
		b, client, _ := liveBackend(t)
		blockedConnect(b)
		cli := offlineE2EE(t, b)
		b.saveState(client, true)
		b.handleWAEvent(context.Background(), client, cli, &events.CATRefreshError{Error: c.err})
		waitFor(t, 5*time.Second, func() bool {
			b.mu.Lock()
			defer b.mu.Unlock()
			return !b.lastFullReco.IsZero() && !b.reconnecting
		})
		if _, err := os.Stat(b.path(stateFile)); (err == nil) != c.keep {
			t.Errorf("%s: state kept %v, want %v", name, err == nil, c.keep)
		}
	}
}

func TestDeadEncryptedClientIsReplacedWhenFullReconnectIsRefused(t *testing.T) {
	for name, evt := range map[string]any{
		"token refresh":   &events.CATRefreshError{Error: errors.New("cat")},
		"generic failure": &events.ConnectFailure{Reason: events.ConnectFailureGeneric},
	} {
		b, client, buf := liveBackend(t)
		waits := recordedWaits(b)
		cli := offlineE2EE(t, b)
		b.mu.Lock()
		b.lastFullReco = time.Now().Add(-30 * time.Second)
		b.mu.Unlock()
		b.handleWAEvent(context.Background(), client, cli, evt)
		if d := nextWait(t, waits); d < 5*time.Second {
			t.Errorf("%s: the encrypted retry must be spaced, got %v", name, d)
		}
		if b.currentE2EE() != nil || b.e2eeRetries.Load() != 1 {
			t.Errorf("%s: the dead encrypted client must be replaced", name)
		}
		if n := len(eventsOf(t, buf, EventE2EEConnection)); n != 1 {
			t.Errorf("%s: %d encrypted connection events", name, n)
		}
	}
}

func TestEncryptedClientDownTooLongIsReplacedOnce(t *testing.T) {
	b, _, _ := liveBackend(t)
	waits := recordedWaits(b)
	unopenedE2EE(t, b)
	cli := offlineE2EE(t, b)
	now := time.Now()
	var watch e2eeWatch
	ctx := context.Background()
	b.checkE2EE(ctx, &watch, now)
	b.checkE2EE(ctx, &watch, now.Add(e2eeDownLimit))
	if b.currentE2EE() != cli {
		t.Fatal("whatsmeow must be given 90 s to reconnect by itself")
	}
	b.setConnState(StateDisconnected)
	b.checkE2EE(ctx, &watch, now.Add(2*e2eeDownLimit))
	b.setConnState(StateConnected)
	b.checkE2EE(ctx, &watch, now.Add(3*e2eeDownLimit))
	if b.currentE2EE() != cli {
		t.Fatal("the encrypted downtime must be counted while the main connection is up")
	}
	b.checkE2EE(ctx, &watch, now.Add(4*e2eeDownLimit+time.Second))
	replaced := b.currentE2EE()
	if replaced == cli || replaced == nil {
		t.Fatal("an encrypted client down for more than 90 s must be replaced")
	}
	b.checkE2EE(ctx, &watch, now.Add(10*e2eeDownLimit))
	b.restartE2EE(ctx, cli, nil)
	if len(waits) != 0 || b.currentE2EE() != replaced {
		t.Fatal("a client must be replaced only once")
	}
	b.restartE2EE(ctx, replaced, nil)
	first := nextWait(t, waits)
	next := offlineE2EE(t, b)
	b.restartE2EE(ctx, next, nil)
	if second := nextWait(t, waits); second <= first {
		t.Fatalf("the replacement delay must grow, got %v then %v", first, second)
	}
}

func TestStableEncryptedConnectionForgetsDeviceResets(t *testing.T) {
	b, _, _ := loggedInBackend(t)
	b.e2eeResets.Store(maxE2EEDeviceResets)
	now := time.Now()
	b.e2eeUpMS.Store(now.UnixMilli())
	var watch e2eeWatch
	b.checkE2EE(context.Background(), &watch, now.Add(9*time.Minute))
	if b.e2eeResets.Load() != maxE2EEDeviceResets {
		t.Fatal("the device resets must be kept until the connection is stable")
	}
	b.checkE2EE(context.Background(), &watch, now.Add(10*time.Minute))
	if b.e2eeResets.Load() != 0 {
		t.Fatal("ten stable minutes must clear the device resets")
	}
}

func TestDeviceResetAsksForAHeavySync(t *testing.T) {
	b, client, _ := liveBackend(t)
	recordedWaits(b)
	b.lastHeavySync.Store(time.Now().UnixMilli())
	b.heavyRetryMS.Store(time.Now().Add(time.Minute).UnixMilli())
	b.resetE2EEDevice(context.Background(), offlineE2EE(t, b), client)
	if !b.shouldRunHeavySync(false) {
		t.Fatal("a new encrypted device must read the history again")
	}
}

func TestEncryptedConnectionEvents(t *testing.T) {
	b, client, buf := liveBackend(t)
	ctx := context.Background()
	cli := offlineE2EE(t, b)
	b.handleWAEvent(ctx, client, cli, &events.Connected{})
	b.handleWAEvent(ctx, client, cli, &events.Disconnected{})
	stale := whatsmeow.NewClient(cli.Store, nil)
	b.handleWAEvent(ctx, client, stale, &events.Connected{})
	b.handleWAEvent(ctx, client, stale, &events.Disconnected{})
	b.giveUpE2EE(cli, "gone")
	var states []string
	for _, raw := range eventsOf(t, buf, EventE2EEConnection) {
		states = append(states, string(raw))
	}
	want := `{"state":"connected"} {"state":"disconnected"} {"state":"error","detail":"gone"}`
	if got := strings.Join(states, " "); got != want {
		t.Fatalf("got %s want %s", got, want)
	}
	if len(eventsOf(t, buf, EventConnection)) != 0 {
		t.Fatal("the encrypted socket must not change the main connection state")
	}
}

func historySyncBackend(t *testing.T, svc historyService) (*MetaBackend, *messagix.Client, *syncBuffer) {
	t.Helper()
	b, _, _ := newHistoryBackend(t, &fakeHistory{})
	logs := &syncBuffer{}
	b.log = capturingLog(logs)
	b.historyFactory = func(*messagix.Client) historyService { return svc }
	if err := b.setHistoryDevice(&securehistory.Device{ID: "d", BackupID: "b"}, true); err != nil {
		t.Fatal(err)
	}
	b.ensureE2EEThread(waTypes.NewJID(testPeerID, waTypes.MessengerServer))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	b.mu.Lock()
	b.connCtx, b.connCancel = ctx, cancel
	b.mu.Unlock()
	b.stubSleep(func(ctx context.Context, d time.Duration) bool { return false })
	b.refreshFn = func(context.Context, *messagix.Client) bool { return false }
	client := b.currentClient()
	loadClientState(t, client)
	return b, client, logs
}

type failingHistory struct {
	fakeHistory
	mu      sync.Mutex
	err     error
	fetched []string
}

func (f *failingHistory) FetchPage(ctx context.Context, device *securehistory.Device, chat waTypes.JID, selfID int64, beforeMS int64, count int) (*historyPage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetched = append(f.fetched, chat.User)
	if f.err != nil {
		return nil, f.err
	}
	return &historyPage{}, nil
}

func (f *failingHistory) reads() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.fetched)
}

func (f *failingHistory) setErr(err error) {
	f.mu.Lock()
	f.err = err
	f.mu.Unlock()
}

func TestSyncAskedDuringASyncRunsAgainOnce(t *testing.T) {
	b, client, _ := historySyncBackend(t, &failingHistory{})
	entered := make(chan struct{}, 10)
	release := make(chan struct{})
	var refreshes atomic.Int32
	b.refreshFn = func(context.Context, *messagix.Client) bool {
		refreshes.Add(1)
		entered <- struct{}{}
		<-release
		return false
	}
	go b.syncThreads(context.Background(), client, false)
	<-entered
	for range 3 {
		b.syncThreads(context.Background(), client, false)
	}
	close(release)
	waitFor(t, 5*time.Second, func() bool { return refreshes.Load() == 2 && !b.syncing.Load() })
	time.Sleep(50 * time.Millisecond)
	if refreshes.Load() != 2 {
		t.Fatalf("the requests made during a sync must be replayed once, got %d syncs", refreshes.Load())
	}
}

func TestReplayedSyncKeepsTheFirstSyncAndSkipsADeadConnection(t *testing.T) {
	b, client, logs := historySyncBackend(t, &failingHistory{})
	b.lastHeavySync.Store(time.Now().UnixMilli())
	b.syncing.Store(true)
	b.syncThreads(context.Background(), client, true)
	b.setConnState(StateDisconnected)
	b.finishSync()
	time.Sleep(50 * time.Millisecond)
	if b.syncing.Load() || strings.Contains(strings.Join(logs.Lines(), "\n"), "Applied encrypted history") {
		t.Fatal("a sync must not be replayed on a dead connection")
	}
	b.setConnState(StateConnected)
	b.syncThreads(context.Background(), client, false)
	if out := strings.Join(logs.Lines(), "\n"); !strings.Contains(out, "Applied encrypted history") {
		t.Fatalf("the pending first sync must be merged into the next one: %s", out)
	}
}

func TestFailedHeavySyncIsRetriedAfterADelay(t *testing.T) {
	fake := &failingHistory{err: errors.New("offline")}
	b, client, _ := historySyncBackend(t, fake)
	previous := time.Now().Add(-heavySyncInterval).UnixMilli()
	b.lastHeavySync.Store(previous)
	b.syncThreads(context.Background(), client, false)
	if len(fake.reads()) != 1 || b.lastHeavySync.Load() != previous {
		t.Fatal("a failed heavy sync must not count as done")
	}
	b.syncThreads(context.Background(), client, false)
	if len(fake.reads()) != 1 {
		t.Fatal("a failed heavy sync must wait before the next try")
	}
	if wait := time.Until(time.UnixMilli(b.heavyRetryMS.Load())); wait < 100*time.Second || wait > heavySyncRetryDelay {
		t.Fatalf("the next try must wait two minutes, got %v", wait)
	}
	b.heavyRetryMS.Store(time.Now().UnixMilli())
	fake.setErr(nil)
	b.syncThreads(context.Background(), client, false)
	if len(fake.reads()) != 2 || time.Since(time.UnixMilli(b.lastHeavySync.Load())) > time.Minute {
		t.Fatal("a successful retry must be recorded")
	}
}

func TestHeavySyncWithoutHistoryServiceIsNotDone(t *testing.T) {
	b, client, _ := historySyncBackend(t, &failingHistory{})
	b.setConnState(StateDisconnected)
	b.syncThreads(context.Background(), client, false)
	if b.lastHeavySync.Load() != 0 {
		t.Fatal("a heavy sync that could not reach the history must not count as done")
	}
}

type hookWriter struct {
	mu   sync.Mutex
	hook func(line string)
}

func (h *hookWriter) Write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hook(string(p))
	return len(p), nil
}

func TestHistoryIsReadBeforeThePaginationThenOnlyForNewThreads(t *testing.T) {
	fake := &failingHistory{}
	b, client, _ := historySyncBackend(t, fake)
	client.PostHandlePublishResponse(&table.LSTable{LSUpsertSyncGroupThreadsRange: []*table.LSUpsertSyncGroupThreadsRange{{SyncGroup: syncGroupInbox, HasMoreBefore: true, ParentThreadKey: -1}}})
	var readBefore []string
	paginated := false
	b.log = b.log.Output(&hookWriter{hook: func(line string) {
		if !paginated && strings.Contains(line, "Failed to fetch more threads") {
			paginated = true
			readBefore = fake.reads()
			b.ensureE2EEThread(waTypes.NewJID("777", waTypes.MessengerServer))
		}
	}})
	b.syncThreads(context.Background(), client, true)
	if !paginated || !slices.Equal(readBefore, []string{testPeerID}) {
		t.Fatalf("the known threads must be read before the pagination, got %v (paginated %v)", readBefore, paginated)
	}
	if got := fake.reads(); !slices.Equal(got, []string{testPeerID, "777"}) {
		t.Fatalf("only the threads found by the pagination must be read after it, got %v", got)
	}
}

func TestExpiredPageTokens(t *testing.T) {
	fake := &failingHistory{}
	b, client, _ := historySyncBackend(t, fake)
	b.refreshFn = func(context.Context, *messagix.Client) bool { return true }
	calls := blockedConnect(b)
	b.mu.Lock()
	b.lastFullReco = time.Now()
	b.mu.Unlock()
	b.syncThreads(context.Background(), client, false)
	if len(fake.reads()) != 1 || !b.isCurrent(client) {
		t.Fatal("the sync must go on when the full reconnect is refused")
	}
	b.mu.Lock()
	b.lastFullReco = time.Time{}
	b.mu.Unlock()
	b.lastHeavySync.Store(0)
	b.syncThreads(context.Background(), client, false)
	if len(fake.reads()) != 1 || b.isCurrent(client) {
		t.Fatal("expired page tokens must reload the page, whatever the connection was started from")
	}
	waitFor(t, 5*time.Second, func() bool { return calls.Load() == 1 })
}

func TestHistoryAskingForAReloadReconnectsOnce(t *testing.T) {
	fake := &failingHistory{err: fmt.Errorf("page: %w", types.ErrPleaseReloadPage)}
	b, client, _ := historySyncBackend(t, fake)
	b.ensureE2EEThread(waTypes.NewJID("777", waTypes.MessengerServer))
	calls := blockedConnect(b)
	if err := b.applyHistory(context.Background(), fake, b.e2eeThreads()); !errors.Is(err, types.ErrPleaseReloadPage) {
		t.Fatalf("the reload request must be reported, got %v", err)
	}
	waitFor(t, 5*time.Second, func() bool { return calls.Load() == 1 })
	time.Sleep(50 * time.Millisecond)
	if calls.Load() != 1 || b.isCurrent(client) {
		t.Fatalf("the page must be reloaded once, got %d", calls.Load())
	}
}

func TestThreadListEnd(t *testing.T) {
	ranges := func(group int64, more bool) *table.LSTable {
		return &table.LSTable{LSUpsertSyncGroupThreadsRange: []*table.LSUpsertSyncGroupThreadsRange{{SyncGroup: group, HasMoreBefore: more, ParentThreadKey: -1}}}
	}
	if !threadListEnded(ranges(syncGroupE2EE, false), syncGroupE2EE) {
		t.Fatal("a last range must end the pagination at once")
	}
	if threadListEnded(ranges(syncGroupE2EE, true), syncGroupE2EE) || threadListEnded(ranges(syncGroupInbox, false), syncGroupE2EE) || threadListEnded(&table.LSTable{}, syncGroupE2EE) {
		t.Fatal("only the end of the encrypted list may stop the pagination")
	}
	if threadRangeWait > 4*time.Second {
		t.Fatalf("a missing range must not hold the sync for %v", threadRangeWait)
	}
}

func staleThreads(b *MetaBackend, count int) {
	now := time.Now().UnixMilli()
	for i := range count {
		id := fmt.Sprint(100 + i)
		b.store.PutMessage(Message{ID: "old" + id, ThreadID: id, TimestampMS: now - 90_000_000})
		b.store.UpdateThread(id, func(rec *threadRec) { rec.LastActivityMS = now - int64(i)*1000 })
	}
}

func TestEveryStaleThreadIsCaughtUpAfterASync(t *testing.T) {
	for _, first := range []bool{false, true} {
		b, client, _ := historySyncBackend(t, &failingHistory{})
		b.stubSleep(func(ctx context.Context, d time.Duration) bool { return ctx.Err() == nil })
		staleThreads(b, 25)
		var pages, running, most atomic.Int32
		b.latestPageFn = func(ctx context.Context, rec threadRec) pageResult {
			n := running.Add(1)
			defer running.Add(-1)
			for seen := most.Load(); n > seen && !most.CompareAndSwap(seen, n); seen = most.Load() {
			}
			time.Sleep(time.Millisecond)
			b.store.PutMessage(Message{ID: "new" + rec.ID, ThreadID: rec.ID, TimestampMS: rec.LastActivityMS})
			pages.Add(1)
			return pageResult{ok: true}
		}
		b.syncThreads(context.Background(), client, first)
		waitFor(t, 10*time.Second, func() bool { return pages.Load() == 25 })
		if most.Load() > int32(cap(b.backfillSem)) {
			t.Fatalf("first %v: %d catch-ups ran at once", first, most.Load())
		}
	}
}

func TestPeriodicRefresh(t *testing.T) {
	b, client, _ := historySyncBackend(t, &failingHistory{})
	calls := blockedConnect(b)
	staleThreads(b, 1)
	var refreshes, pages atomic.Int32
	b.refreshFn = func(context.Context, *messagix.Client) bool { refreshes.Add(1); return false }
	b.latestPageFn = func(ctx context.Context, rec threadRec) pageResult { pages.Add(1); return pageResult{ok: true} }
	b.syncing.Store(true)
	b.refreshPeriodically()
	b.syncing.Store(false)
	b.setConnState(StateDisconnected)
	b.refreshPeriodically()
	if refreshes.Load() != 0 {
		t.Fatal("the periodic refresh must leave a running sync or a dead connection alone")
	}
	b.setConnState(StateConnected)
	b.refreshPeriodically()
	waitFor(t, 5*time.Second, func() bool { return pages.Load() == 1 })
	if refreshes.Load() != 1 || b.syncing.Load() || calls.Load() != 0 || !b.isCurrent(client) {
		t.Fatal("the periodic refresh must refresh the list once without reconnecting")
	}
}
