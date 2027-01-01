package main

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/coder/websocket"
	"go.mau.fi/whatsmeow"

	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/dgw"
	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	"go.mau.fi/mautrix-meta/pkg/messagix/types"
	"go.mau.fi/util/exhttp"
)

const (
	lsReconnectLimit  = 30 * time.Second
	e2eeKeepAliveFail = time.Minute
	wakeInterval      = 5 * time.Second
	wakeSettleTime    = 10 * time.Second
	lsSteadyTime      = 90 * time.Second
	watchInterval     = time.Minute
	refreshInterval   = 15 * time.Minute
	fullReconnectGap  = 2 * time.Minute
	fullReconnectMax  = time.Hour
)

func applyConnectionLimits() {
	messagix.MaxConnectBackoff = lsReconnectLimit
	whatsmeow.KeepAliveMaxFailTime = e2eeKeepAliveFail
}

func (b *MetaBackend) messagixConfig() *messagix.Config {
	return &messagix.Config{ClientSettings: exhttp.SensibleClientSettings}
}

func (b *MetaBackend) newClientLocked() *messagix.Client {
	var client *messagix.Client
	client = messagix.NewClient(b.cookies, b.messagixLogger(func() *messagix.Client { return client }), b.messagixConfig())
	client.SetEventHandler(func(ctx context.Context, evt any) {
		b.handleMetaEvent(client, ctx, evt)
	})
	return client
}

func (b *MetaBackend) currentClient() *messagix.Client {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.client
}

func (b *MetaBackend) Connect(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cookies == nil {
		return newError(CodeNotLoggedIn, "not logged in")
	}
	if b.connCancel != nil {
		return nil
	}
	b.startConnectLocked()
	return nil
}

func (b *MetaBackend) startConnectLocked() {
	connCtx, cancel := context.WithCancel(b.lifeCtx())
	connCtx = b.log.WithContext(connCtx)
	b.connCtx = connCtx
	b.connCancel = cancel
	b.connState = StateConnecting
	b.readySent = false
	b.lsRetryUntil = time.Time{}
	b.skipRetry = nil
	goSafe(b.log, "connect", func() { b.connectLoop(connCtx) })
	goSafe(b.log, "watch_connection", func() { b.watchConnection(connCtx) })
}

func (b *MetaBackend) liveConnection() (context.Context, *messagix.Client, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	ok := b.client != nil && b.connState == StateConnected && b.connCtx != nil && b.connCtx.Err() == nil
	return b.connCtx, b.client, ok
}

func (b *MetaBackend) Wake(ctx context.Context) error {
	b.catchUps.Clear()
	b.checks.Clear()
	b.refusals.lift()
	b.latestByMessage.Store(false)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cookies == nil || b.reconnecting || time.Since(b.lastWake) < wakeInterval {
		return nil
	}
	b.lastWake = time.Now()
	if b.connCancel == nil {
		if b.connState == StateError {
			b.startConnectLocked()
		}
		return nil
	}
	if b.skipRetry != nil {
		b.skipRetry()
		return nil
	}
	connCtx, client := b.connCtx, b.client
	if client == nil {
		return nil
	}
	goSafe(b.log, "wake_ls", func() { b.wakeLS(connCtx, client) })
	goSafe(b.log, "wake_e2ee", func() { b.wakeE2EE(connCtx, client) })
	return nil
}

type wakeAction int

const (
	wakeNothing wakeAction = iota
	wakeReset
	wakeConnect
)

func (b *MetaBackend) lsWakeAction(socketOpen bool, now time.Time) wakeAction {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case socketOpen && b.connState == StateConnected && now.UnixMilli()-b.lsUpMS >= wakeSettleTime.Milliseconds():
		return wakeReset
	case !socketOpen && now.Before(b.lsRetryUntil):
		b.lsRetryUntil = time.Time{}
		return wakeConnect
	}
	return wakeNothing
}

type lsSocket interface {
	IsConnected() bool
	ForceReconnect()
	Connect(ctx context.Context) error
}

func (b *MetaBackend) wakeLS(ctx context.Context, client lsSocket) {
	switch b.lsWakeAction(client.IsConnected(), time.Now()) {
	case wakeReset:
		client.ForceReconnect()
	case wakeConnect:
		if err := client.Connect(ctx); err != nil {
			b.log.Warn().Err(err).Msg("Failed to reconnect after wake")
		}
	}
}

func (b *MetaBackend) noteLSDown(attempts int) {
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lsRetryUntil = time.Time{}
	if b.connState != StateConnected || now.UnixMilli()-b.lsUpMS < lsSteadyTime.Milliseconds() {
		b.lsRetryUntil = now.Add(min(time.Second<<min(attempts, 9), messagix.MaxConnectBackoff))
	}
}

func (b *MetaBackend) watchConnection(ctx context.Context) {
	ticker := time.NewTicker(b.watchEvery)
	defer ticker.Stop()
	lastRefresh := time.Now()
	var watch e2eeWatch
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			b.watchTick(ctx, &watch, &lastRefresh, now)
		}
	}
}

func (b *MetaBackend) watchTick(ctx context.Context, watch *e2eeWatch, lastRefresh *time.Time, now time.Time) {
	b.checkE2EE(ctx, watch, now)
	if now.Sub(*lastRefresh) >= refreshInterval {
		*lastRefresh = now
		b.refreshPeriodically()
	}
}

func (b *MetaBackend) setConnState(state string) {
	b.mu.Lock()
	b.connState = state
	b.mu.Unlock()
}

func (b *MetaBackend) emitConnection(state, detail string, permanent bool) {
	b.setConnState(state)
	b.out.Emit(EventConnection, ConnectionEvent{State: state, Detail: redactText(detail), Permanent: permanent})
}

func jittered(d time.Duration, rnd float64) time.Duration {
	return time.Duration(float64(d) * (0.8 + 0.4*rnd))
}

func connectBackoff(attempt int, rnd float64, limit time.Duration) time.Duration {
	base := min(time.Second<<min(attempt, 9), limit)
	return min(jittered(base, rnd), limit)
}

func (b *MetaBackend) waitRetry(ctx context.Context, wait time.Duration) (ok, woken bool) {
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	b.mu.Lock()
	if ctx.Err() == nil {
		b.skipRetry = cancel
	}
	b.mu.Unlock()
	ok = b.sleep(waitCtx, wait)
	b.mu.Lock()
	if ctx.Err() == nil {
		b.skipRetry = nil
	}
	b.mu.Unlock()
	woken = waitCtx.Err() != nil && ctx.Err() == nil
	return ok || woken, woken
}

func (b *MetaBackend) connectAttempt(ctx context.Context) error {
	if b.connectFn != nil {
		return b.connectFn(ctx)
	}
	return b.connectOnce(ctx)
}

func (b *MetaBackend) connectLoop(ctx context.Context) {
	b.emitConnection(StateConnecting, "", false)
	limit := maxConnectBackoff
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			wait := connectBackoff(attempt, rand.Float64(), limit)
			b.log.Info().Dur("retry_in", wait).Int("attempt", attempt).Msg("Retrying connection")
			ok, woken := b.waitRetry(ctx, wait)
			if !ok {
				return
			}
			if woken {
				attempt = 0
			}
		}
		err := b.connectAttempt(ctx)
		if err == nil || ctx.Err() != nil {
			return
		}
		b.log.Err(err).Int("attempt", attempt+1).Msg("Connection attempt failed")
		permanent, invalidate := classifyConnectError(err)
		if invalidate {
			b.emitConnection(StateError, err.Error(), true)
			b.invalidateSession()
			return
		}
		if permanent {
			b.emitConnection(StateError, err.Error(), true)
			b.stopConnect(ctx)
			return
		}
		limit = maxConnectBackoff
		if errors.Is(err, httpclient.ErrVersionIDNotFound) || errors.Is(err, httpclient.ErrRateLimited) {
			limit = versionErrorBackoff
		}
		b.emitConnection(StateConnecting, fmt.Sprintf("retry %d", attempt+1), false)
	}
}

func (b *MetaBackend) stopConnect(ctx context.Context) {
	b.mu.Lock()
	if b.connCtx == ctx && b.connCancel != nil {
		b.connCancel()
		b.connCancel = nil
		b.connCtx = nil
	}
	b.mu.Unlock()
}

func classifyConnectError(err error) (permanent, invalidate bool) {
	var lsErr *types.ErrorResponse
	switch {
	case errors.Is(err, httpclient.ErrTokenInvalidated):
		return true, true
	case errors.As(err, &lsErr) && lsErr.ErrorCode == 1357053:
		return true, true
	case errors.Is(err, httpclient.ErrCheckpointRequired),
		errors.Is(err, httpclient.ErrChallengeRequired),
		errors.Is(err, httpclient.ErrConsentRequired),
		errors.Is(err, httpclient.ErrAccountSuspended):
		return true, false
	default:
		return false, false
	}
}

func (b *MetaBackend) loadPage(ctx context.Context, client *messagix.Client) (types.UserInfo, *table.LSTable, error) {
	if b.loadPageFn != nil {
		return b.loadPageFn(ctx, client)
	}
	return client.LoadMessagesPage(ctx)
}

func (b *MetaBackend) connectOnce(ctx context.Context) error {
	b.mu.Lock()
	if b.cookies == nil {
		b.mu.Unlock()
		return httpclient.ErrTokenInvalidated
	}
	gen := b.gen
	client := b.client
	if client == nil {
		client = b.newClientLocked()
		b.client = client
	}
	pending := b.pendingTable
	pendingFresh := pending != nil && time.Since(b.pendingAt) < pendingTableMaxAge
	b.pendingTable = nil
	b.mu.Unlock()

	var initial *table.LSTable
	switch {
	case pendingFresh:
		initial = pending
	case b.loadCachedState(client):
		b.log.Info().Msg("Reconnecting with cached state")
	default:
		b.freezeGapFloors()
		info, tbl, err := b.loadPage(ctx, client)
		if err != nil {
			return err
		}
		if b.generation() != gen {
			return context.Canceled
		}
		if strconv.FormatInt(info.GetFBID(), 10) != b.selfIDOrEmpty() && b.selfIDOrEmpty() != "" {
			return fmt.Errorf("%w: account changed", httpclient.ErrTokenInvalidated)
		}
		b.updateUser(userFromInfo(info))
		initial = tbl
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if b.generation() != gen {
		return context.Canceled
	}
	if initial != nil {
		b.handleTable(initial, modeHistory)
	}
	b.lsCatchingUp.Store(true)
	return client.Connect(ctx)
}

func (b *MetaBackend) teardown(saveState bool) (wasConnected bool) {
	if client := b.currentClient(); client != nil && saveState {
		b.saveState(client, true)
	}
	b.mu.Lock()
	client := b.client
	cancel := b.connCancel
	wasConnected = b.connState == StateConnected
	b.client = nil
	b.connCancel = nil
	b.connCtx = nil
	b.connState = ""
	b.readySent = false
	b.lsRetryUntil = time.Time{}
	b.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	b.stopE2EE()
	if client != nil {
		b.stateMu.Lock()
		b.droppedClient = client
		b.stateMu.Unlock()
		client.Disconnect()
	}
	return
}

func (b *MetaBackend) forgetFullReconnects() {
	b.mu.Lock()
	b.fullRecos = 0
	b.mu.Unlock()
}

func (b *MetaBackend) fullReconnect(reason string, dropState bool) bool {
	b.mu.Lock()
	if b.reconnecting {
		b.mu.Unlock()
		return true
	}
	gap := min(fullReconnectGap<<min(max(b.fullRecos-1, 0), 5), fullReconnectMax)
	if b.cookies == nil || time.Since(b.lastFullReco) < gap {
		b.mu.Unlock()
		b.log.Info().Str("reason", reason).Msg("Full reconnect refused")
		return false
	}
	b.reconnecting = true
	b.lastFullReco = time.Now()
	b.fullRecos++
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		b.reconnecting = false
		b.mu.Unlock()
	}()
	b.log.Info().Str("reason", reason).Msg("Doing full reconnect")
	b.freezeGapFloors()
	b.teardown(!dropState)
	b.emitE2EEConnection(StateDisconnected, "")
	if dropState {
		_ = os.Remove(b.path(stateFile))
	}
	b.mu.Lock()
	if b.cookies != nil && b.connCancel == nil {
		b.startConnectLocked()
	}
	b.mu.Unlock()
	return true
}

func catFailureKeepsState(err error) bool {
	permanent, _ := classifyConnectError(err)
	return !permanent && exhttp.IsNetworkError(err)
}

func (b *MetaBackend) isCurrent(client *messagix.Client) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.client == client
}

func (b *MetaBackend) handleMetaEvent(client *messagix.Client, ctx context.Context, rawEvt any) {
	defer b.recoverHandler("meta_event")
	if !b.isCurrent(client) {
		return
	}
	switch evt := rawEvt.(type) {
	case *table.LSTable:
		if slices.ContainsFunc(evt.GetLSExecuteFirstBlockForSyncTransactionV4(), func(block *table.LSExecuteFirstBlockForSyncTransactionV4) bool {
			return block.DatabaseID == syncGroupInbox && block.SyncStatus == table.SyncStatusResync
		}) {
			b.freezeGapFloors()
		}
		b.handleTable(evt, modeLive)
		b.applySync(client, evt)
		if isMailboxSnapshot(evt) {
			b.catchUpSnapshot(evt)
		} else {
			b.noteStreamTable(evt)
		}
		if isMailboxBump(evt) {
			b.noteMailboxBump(client)
		}
		b.saveState(client, false)
	case *messagix.ConnectedEvent:
		b.onConnected(client)
	case *messagix.ReconnectedEvent:
		b.onConnected(client)
	case *messagix.TransientDisconnectEvent:
		b.lsCatchingUp.Store(true)
		b.noteLSDown(evt.ConnectionAttempts)
		b.freezeGapFloors()
		if errors.Is(evt.Err, dgw.ErrSocketAlreadyOpen) {
			return
		}
		detail := ""
		if evt.Err != nil {
			detail = evt.Err.Error()
		}
		b.emitConnection(StateDisconnected, detail, false)
		if errors.Is(evt.Err, messagix.ErrFatalSocketSyncError) {
			goSafe(b.log, "full_reconnect", func() { b.fullReconnect("socket sync failed", true) })
		}
	case *messagix.PermanentErrorEvent:
		detail := ""
		if evt.Err != nil {
			detail = evt.Err.Error()
		}
		if websocket.CloseStatus(evt.Err) == dgw.CloseStatusUnauthorized {
			b.emitConnection(StateError, detail, true)
			goSafe(b.log, "invalidate_session", b.invalidateSession)
		} else {
			b.emitConnection(StateError, detail, false)
		}
	default:
		b.log.Debug().Type("event_type", rawEvt).Msg("Unhandled messagix event")
	}
}

func (b *MetaBackend) onConnected(client *messagix.Client) {
	b.lsCatchingUp.Store(false)
	b.catchUps.Clear()
	b.checks.Clear()
	b.latestByMessage.Store(false)
	b.mu.Lock()
	b.connState = StateConnected
	b.lsUpMS = time.Now().UnixMilli()
	b.lsRetryUntil = time.Time{}
	firstReady := !b.readySent
	b.readySent = true
	connCtx := b.connCtx
	b.mu.Unlock()
	b.out.Emit(EventConnection, ConnectionEvent{State: StateConnected})
	b.saveState(client, true)
	if connCtx == nil {
		return
	}
	goSafe(b.log, "start_e2ee", func() { b.startE2EE(connCtx, client) })
	goSafe(b.log, "sync_threads", func() { b.syncThreads(connCtx, client, firstReady) })
}

func (b *MetaBackend) connectedClient(ctx context.Context) (*messagix.Client, error) {
	b.mu.Lock()
	client := b.client
	state := b.connState
	b.mu.Unlock()
	if client == nil || state == "" {
		return nil, newError(CodeNotConnected, "not connected")
	}
	if err := client.WaitUntilCanSendMessages(ctx, sendWaitTimeout); err != nil {
		return nil, newError(CodeNotConnected, "not connected: %v", err)
	}
	return client, nil
}
