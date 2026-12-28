package main

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand/v2"
	"strconv"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	"go.mau.fi/whatsmeow/proto/waMsgApplication"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	_ "modernc.org/sqlite"

	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/methods"
)

const (
	maxE2EEDeviceResets = 3
	maxE2EEBackoff      = 10 * time.Minute
	e2eeWaitTimeout     = 15 * time.Second
	waDialectSQLite3    = "sqlite3"

	maxE2EEReconnectErrors = 15
	e2eeDownLimit          = 90 * time.Second
	e2eeStableTime         = 10 * time.Minute
)

func (b *MetaBackend) containerLocked(ctx context.Context) (*sqlstore.Container, error) {
	if b.waContainer != nil {
		return b.waContainer, nil
	}
	if err := ensurePrivateFile(b.path(waDBFile)); err != nil {
		b.log.Warn().Err(err).Msg("Failed to create the device store with private permissions")
	}
	dsn := b.path(waDBFile) + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open whatsmeow database: %w", err)
	}
	db.SetMaxOpenConns(1)
	container := sqlstore.NewWithDB(db, waDialectSQLite3, waLog.Zerolog(b.log.With().Str("component", "whatsmeow-store").Logger()))
	if err = container.Upgrade(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to upgrade whatsmeow database: %w", err)
	}
	b.waContainer = container
	return container, nil
}

func (b *MetaBackend) deleteWADevice(ctx context.Context, deviceID uint16) {
	b.e2eeMu.Lock()
	defer b.e2eeMu.Unlock()
	container, err := b.containerLocked(ctx)
	if err != nil {
		b.log.Err(err).Msg("Failed to open device store")
		return
	}
	devices, err := container.GetAllDevices(ctx)
	if err != nil {
		b.log.Err(err).Msg("Failed to list devices")
		return
	}
	for _, dev := range devices {
		if dev.ID != nil && dev.ID.Device == deviceID && dev.ID.Server == types.MessengerServer {
			if err = dev.Delete(ctx); err != nil {
				b.log.Err(err).Msg("Failed to delete E2EE device")
			}
		}
	}
	b.waDevice = nil
}

func (b *MetaBackend) stopE2EE() {
	b.e2eeMu.Lock()
	cli := b.e2ee
	b.e2ee = nil
	b.waDevice = nil
	b.e2eeMu.Unlock()
	b.e2eeUpMS.Store(0)
	b.e2eeRetries.Store(0)
	if cli != nil {
		cli.Disconnect()
	}
}

func (b *MetaBackend) startE2EE(ctx context.Context, client *messagix.Client) {
	err := b.connectE2EE(ctx, client)
	if err == nil || ctx.Err() != nil {
		return
	}
	b.log.Err(err).Msg("Failed to connect E2EE client")
	b.emitE2EEConnection(StateDisconnected, "")
	b.scheduleE2EERetry(ctx, client)
}

func e2eeBackoff(attempt int32, rnd float64) time.Duration {
	base := min(5*time.Second<<min(attempt, 8), maxE2EEBackoff)
	return min(jittered(base, rnd), maxE2EEBackoff)
}

func (b *MetaBackend) scheduleE2EERetry(ctx context.Context, client *messagix.Client) {
	attempt := b.e2eeRetries.Add(1)
	wait := e2eeBackoff(attempt, rand.Float64())
	b.log.Info().Dur("retry_in", wait).Int32("attempt", attempt).Msg("Scheduling E2EE reconnect")
	id := b.e2eeRetryID.Add(1)
	goSafe(b.log, "e2ee_retry", func() {
		if !b.sleep(ctx, wait) || !b.isCurrent(client) || b.e2eeRetryID.Load() != id {
			return
		}
		b.startE2EE(ctx, client)
	})
}

func (b *MetaBackend) connectE2EE(ctx context.Context, client *messagix.Client) error {
	self := b.selfIDOrEmpty()
	fbid, err := strconv.ParseInt(self, 10, 64)
	if err != nil || fbid == 0 {
		return fmt.Errorf("unknown own user ID")
	}
	b.mu.Lock()
	var deviceID uint16
	if b.sess != nil {
		deviceID = b.sess.WADeviceID
	}
	b.mu.Unlock()

	b.e2eeMu.Lock()
	defer b.e2eeMu.Unlock()
	if b.e2ee != nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	container, err := b.containerLocked(ctx)
	if err != nil {
		return err
	}
	dev := b.waDevice
	if dev == nil && deviceID != 0 {
		dev, err = container.GetDevice(ctx, types.JID{User: self, Device: deviceID, Server: types.MessengerServer})
		if err != nil {
			return fmt.Errorf("failed to load E2EE device: %w", err)
		}
		if dev == nil {
			b.log.Warn().Uint16("device_id", deviceID).Msg("Stored E2EE device not found, registering a new one")
		}
	}
	isNew := dev == nil
	if isNew {
		dev = container.NewDevice()
	}
	client.SetDevice(dev)
	if isNew {
		b.log.Info().Msg("Registering new E2EE device")
		if err = client.RegisterE2EE(ctx, fbid); err != nil {
			return fmt.Errorf("failed to register E2EE device: %w", err)
		}
		if err = dev.Save(ctx); err != nil {
			return fmt.Errorf("failed to save E2EE device: %w", err)
		}
		b.mu.Lock()
		if b.sess != nil {
			b.sess.WADeviceID = dev.ID.Device
			b.saveSessionLocked()
		}
		b.mu.Unlock()
	}
	b.waDevice = dev
	cli, err := client.PrepareE2EEClient()
	if err != nil {
		return fmt.Errorf("failed to prepare E2EE client: %w", err)
	}
	capE2EEReconnects(cli)
	cli.AddEventHandler(func(evt any) {
		b.handleWAEvent(ctx, client, cli, evt)
	})
	b.beginOfflineSync(ctx)
	connect := (*whatsmeow.Client).Connect
	if b.waConnectFn != nil {
		connect = b.waConnectFn
	}
	if err = connect(cli); err != nil {
		cli.Disconnect()
		return fmt.Errorf("failed to connect E2EE socket: %w", err)
	}
	b.e2ee = cli
	return nil
}

func capE2EEReconnects(cli *whatsmeow.Client) {
	cli.AutoReconnectHook = func(error) bool {
		cli.AutoReconnectErrors = min(cli.AutoReconnectErrors, maxE2EEReconnectErrors)
		return true
	}
}

func (b *MetaBackend) emitE2EEConnection(state, detail string) {
	b.out.Emit(EventE2EEConnection, E2EEConnectionEvent{State: state, Detail: redactText(detail)})
}

func (b *MetaBackend) wakeE2EE(ctx context.Context, client *messagix.Client) {
	cli := b.currentE2EE()
	if cli == nil || b.resetOpenE2EE(cli) {
		return
	}
	if b.dropE2EE(cli) {
		b.startE2EE(ctx, client)
	}
}

type waSocket interface {
	IsConnected() bool
	ResetConnection()
}

func (b *MetaBackend) resetOpenE2EE(cli waSocket) (open bool) {
	if !cli.IsConnected() {
		return false
	}
	if up := b.e2eeUpMS.Load(); up != 0 && time.Now().UnixMilli()-up >= wakeSettleTime.Milliseconds() {
		cli.ResetConnection()
	}
	return true
}

type e2eeWatch struct {
	cli       *whatsmeow.Client
	downSince time.Time
	limit     time.Duration
}

func (b *MetaBackend) checkE2EE(ctx context.Context, watch *e2eeWatch, now time.Time) {
	if up := b.e2eeUpMS.Load(); up != 0 && now.UnixMilli()-up >= e2eeStableTime.Milliseconds() {
		b.e2eeResets.Store(0)
		b.forgetFullReconnects()
	}
	_, client, connected := b.liveConnection()
	cli := b.currentE2EE()
	limit := max(watch.limit, e2eeDownLimit)
	switch {
	case cli != nil && cli.IsConnected():
		*watch = e2eeWatch{}
	case !connected || cli == nil:
		*watch = e2eeWatch{limit: limit}
	case watch.cli != cli:
		*watch = e2eeWatch{cli: cli, downSince: now, limit: limit}
	case now.Sub(watch.downSince) > limit:
		*watch = e2eeWatch{limit: min(2*limit, maxE2EEBackoff)}
		b.log.Warn().Msg("E2EE socket stayed down, replacing the client")
		if b.dropE2EE(cli) {
			b.startE2EE(ctx, client)
		}
	}
}

func (b *MetaBackend) reconnectAfterE2EEFailure(ctx context.Context, cli *whatsmeow.Client, client *messagix.Client, reason string, dropState bool) {
	if !b.fullReconnect(reason, dropState) {
		b.restartE2EE(ctx, cli, client)
	}
}

func (b *MetaBackend) currentE2EE() *whatsmeow.Client {
	b.e2eeMu.Lock()
	defer b.e2eeMu.Unlock()
	return b.e2ee
}

func (b *MetaBackend) resetE2EEDevice(ctx context.Context, cli *whatsmeow.Client, client *messagix.Client) {
	if !b.allowE2EEReset() {
		b.giveUpE2EE(cli, "encrypted chat device registration keeps failing; encrypted chats are unavailable until the next login")
		return
	}
	b.e2eeMu.Lock()
	if b.e2ee != cli {
		b.e2eeMu.Unlock()
		return
	}
	cli.Disconnect()
	b.freezeGapFloors()
	b.e2ee = nil
	dev := b.waDevice
	b.waDevice = nil
	b.e2eeMu.Unlock()
	b.e2eeUpMS.Store(0)
	b.lastHeavySync.Store(0)
	b.heavyRetryMS.Store(0)
	b.emitE2EEConnection(StateDisconnected, "")
	if dev != nil {
		if err := dev.Delete(ctx); err != nil {
			b.log.Warn().Err(err).Msg("Failed to delete E2EE device")
		}
	}
	b.mu.Lock()
	if b.sess != nil {
		b.sess.WADeviceID = 0
		b.saveSessionLocked()
	}
	b.mu.Unlock()
	b.scheduleE2EERetry(ctx, client)
}

func (b *MetaBackend) handleWAEvent(ctx context.Context, client *messagix.Client, cli *whatsmeow.Client, rawEvt any) {
	defer b.recoverHandler("wa_event")
	switch evt := rawEvt.(type) {
	case *events.FBMessage:
		b.handleFBMessage(evt)
	case *events.UndecryptableMessage:
		b.log.Warn().
			Str("message_id", evt.Info.ID).
			Stringer("chat", evt.Info.Chat).
			Bool("unavailable", evt.IsUnavailable).
			Msg("Received undecryptable E2EE message")
		if evt.DecryptFailMode != events.DecryptFailHide {
			b.noteUnreadable(evt.Info)
		}
		b.recoverUndecryptable(evt.Info)
	case *events.ChatPresence:
		if evt.Sender.User == b.store.SelfID() {
			return
		}
		b.out.Emit(EventTyping, TypingEvent{
			ThreadID: evt.Chat.User,
			UserID:   evt.Sender.User,
			Typing:   evt.State == types.ChatPresenceComposing,
		})
	case *events.Receipt:
		b.handleWAReceipt(evt)
	case *events.Connected:
		if b.currentE2EE() != cli {
			cli.Disconnect()
			return
		}
		b.log.Info().Msg("Connected to E2EE socket")
		b.e2eeUpMS.Store(time.Now().UnixMilli())
		b.e2eeRetries.Store(0)
		b.e2eeLogoutRetried.Store(false)
		b.emitE2EEConnection(StateConnected, "")
		goSafe(b.log, "e2ee_presence", func() {
			b.sendActivePresence(ctx, cli)
			b.subscribePresence(ctx, cli)
		})
		goSafe(b.log, "replay_reads", b.replayReads)
	case *events.OfflineSyncCompleted:
		b.waOfflineSyncing.Store(false)
		b.log.Info().Int("count", evt.Count).Msg("Encrypted offline sync completed")
		b.persist()
	case *events.Presence:
		if evt.From.User == "" || evt.From.User == b.store.SelfID() {
			return
		}
		b.countPresence(&b.presenceE2EE, "e2ee")
		presence := PresenceEvent{UserID: evt.From.User, Online: !evt.Unavailable}
		if !evt.LastSeen.IsZero() {
			presence.LastSeenMS = evt.LastSeen.UnixMilli()
		} else if presence.Online {
			presence.LastSeenMS = time.Now().UnixMilli()
		}
		b.out.Emit(EventPresence, presence)
		if b.store.SetPresence(presence.UserID, presence.Online, presence.LastSeenMS, 0) {
			b.emitThreadsWithUser(presence.UserID)
		}
	case *events.Disconnected:
		b.log.Info().Msg("Disconnected from E2EE socket")
		b.noteE2EEDown(cli)
	case *events.KeepAliveTimeout:
		if time.Since(evt.LastSuccess) > whatsmeow.KeepAliveMaxFailTime {
			b.log.Info().Int("errors", evt.ErrorCount).Msg("E2EE socket cut after failed keepalives")
			b.noteE2EEDown(cli)
		}
	case *events.CATRefreshError:
		b.log.Err(evt.Error).Msg("E2EE crypto auth token refresh failed")
		goSafe(b.log, "full_reconnect", func() {
			b.reconnectAfterE2EEFailure(ctx, cli, client, "CAT refresh failed", !catFailureKeepsState(evt.Error))
		})
	case events.PermanentDisconnect:
		b.log.Error().Str("reason", evt.PermanentDisconnectDescription()).Msg("E2EE socket permanently disconnected")
		switch b.classifyE2EEDisconnect(evt) {
		case e2eeActionReset:
			goSafe(b.log, "e2ee_reset", func() { b.resetE2EEDevice(ctx, cli, client) })
		case e2eeActionFullReconnect:
			goSafe(b.log, "full_reconnect", func() {
				b.reconnectAfterE2EEFailure(ctx, cli, client, "encrypted socket rejected the session", true)
			})
		case e2eeActionGiveUp:
			goSafe(b.log, "e2ee_give_up", func() {
				b.giveUpE2EE(cli, "encrypted chats were logged out again; they stay unavailable until the next login")
			})
		default:
			goSafe(b.log, "e2ee_restart", func() { b.restartE2EE(ctx, cli, client) })
		}
	}
}

type e2eeAction int

const (
	e2eeActionRetry e2eeAction = iota
	e2eeActionReset
	e2eeActionFullReconnect
	e2eeActionGiveUp
)

func (b *MetaBackend) classifyE2EEDisconnect(evt events.PermanentDisconnect) e2eeAction {
	switch e := evt.(type) {
	case *events.LoggedOut:
		if b.e2eeLogoutRetried.Swap(true) {
			return e2eeActionGiveUp
		}
		return e2eeActionReset
	case *events.ConnectFailure:
		switch e.Reason {
		case events.ConnectFailureNotFound, events.ConnectFailureClientUnknown:
			return e2eeActionReset
		case events.ConnectFailureGeneric:
			return e2eeActionFullReconnect
		}
	}
	return e2eeActionRetry
}

func (b *MetaBackend) allowE2EEReset() bool {
	return b.e2eeResets.Add(1) <= maxE2EEDeviceResets
}

func (b *MetaBackend) detachE2EE(cli *whatsmeow.Client) bool {
	b.e2eeMu.Lock()
	defer b.e2eeMu.Unlock()
	cli.Disconnect()
	current := b.e2ee == cli
	if current {
		b.e2ee = nil
	}
	return current
}

func (b *MetaBackend) noteE2EEDown(cli *whatsmeow.Client) {
	b.freezeGapFloors()
	if b.currentE2EE() == cli {
		b.e2eeUpMS.Store(0)
		b.emitE2EEConnection(StateDisconnected, "")
	}
}

func (b *MetaBackend) dropE2EE(cli *whatsmeow.Client) bool {
	if !b.detachE2EE(cli) {
		return false
	}
	b.e2eeUpMS.Store(0)
	b.freezeGapFloors()
	b.emitE2EEConnection(StateDisconnected, "")
	return true
}

func (b *MetaBackend) restartE2EE(ctx context.Context, cli *whatsmeow.Client, client *messagix.Client) {
	if b.dropE2EE(cli) {
		b.scheduleE2EERetry(ctx, client)
	}
}

func (b *MetaBackend) giveUpE2EE(cli *whatsmeow.Client, detail string) {
	b.detachE2EE(cli)
	b.e2eeUpMS.Store(0)
	b.log.Error().Msg("Encrypted chat connection given up")
	b.emitE2EEConnection(StateError, detail)
}

const (
	presencePeers       = 20
	offlineSyncDeadline = time.Minute
)

func (b *MetaBackend) sendActivePresence(ctx context.Context, cli *whatsmeow.Client) {
	presence := types.PresenceUnavailable
	if b.active.Load() {
		presence = types.PresenceAvailable
	}
	if err := cli.SendPresence(ctx, presence); err != nil {
		b.log.Debug().Err(err).Msg("Failed to set E2EE presence")
	}
}

func (b *MetaBackend) SetActive(ctx context.Context, active bool) error {
	if b.active.Swap(active) == active {
		return nil
	}
	cli := b.currentE2EE()
	client := b.currentClient()
	life := b.lifeCtx()
	goSafe(b.log, "set_active", func() {
		ctx, cancel := context.WithTimeout(life, 30*time.Second)
		defer cancel()
		b.reportAppState(ctx, client, active)
		if cli != nil && cli.IsConnected() {
			b.sendActivePresence(ctx, cli)
			if active {
				b.subscribePresence(ctx, cli)
			}
		}
	})
	return nil
}

func (b *MetaBackend) beginOfflineSync(ctx context.Context) {
	b.waOfflineSyncing.Store(true)
	goSafe(b.log, "offline_sync_deadline", func() {
		if sleepCtx(ctx, offlineSyncDeadline) {
			b.waOfflineSyncing.Store(false)
		}
	})
}

func (b *MetaBackend) presencePeers() []string {
	var peers []string
	for _, th := range b.store.ListThreads(0) {
		if len(peers) == presencePeers {
			break
		}
		if th.E2EE && !th.IsGroup && th.PeerID != "" {
			peers = append(peers, th.PeerID)
		}
	}
	return peers
}

func (b *MetaBackend) subscribePresence(ctx context.Context, cli *whatsmeow.Client) {
	subscribed, failed := 0, 0
	for _, peer := range b.presencePeers() {
		if ctx.Err() != nil {
			return
		}
		if err := cli.SubscribePresence(ctx, types.NewJID(peer, types.MessengerServer)); err != nil {
			b.log.Debug().Err(err).Msg("Failed to subscribe to presence")
			failed++
			continue
		}
		subscribed++
	}
	b.log.Info().Int("subscribed", subscribed).Int("failed", failed).Msg("Subscribed to encrypted chat presence")
}

func (b *MetaBackend) ensureE2EEThread(chat types.JID) string {
	threadID := chat.User
	known, exists := b.store.Thread(threadID)
	if known.E2EE {
		return threadID
	}
	isGroup := chat.Server == types.GroupServer
	b.store.UpdateThread(threadID, func(rec *threadRec) {
		rec.E2EE = true
		rec.IsGroup = isGroup
		if isGroup {
			rec.ThreadType = 16
		} else {
			rec.ThreadType = 15
			rec.PeerID = threadID
		}
	})
	if !exists {
		b.requestE2EEThreadList()
	}
	return threadID
}

func chatJIDFor(rec threadRec) types.JID {
	server := types.MessengerServer
	if rec.IsGroup {
		server = types.GroupServer
	}
	return types.JID{User: rec.ID, Server: server}
}

func (b *MetaBackend) waitE2EE(ctx context.Context) (*whatsmeow.Client, error) {
	deadline := time.Now().Add(e2eeWaitTimeout)
	for {
		if cli := b.currentE2EE(); cli != nil && cli.IsConnected() {
			return cli, nil
		}
		if time.Now().After(deadline) {
			return nil, newError(CodeNotConnected, "encrypted chat connection is not available")
		}
		if !sleepCtx(ctx, 250*time.Millisecond) {
			return nil, newError(CodeNotConnected, "cancelled")
		}
	}
}

func (b *MetaBackend) sendFBMessage(ctx context.Context, rec threadRec, content *waConsumerApplication.ConsumerApplication, meta *waMsgApplication.MessageApplication_Metadata, messageID string) (time.Time, error) {
	if b.waSendFn != nil {
		if err := b.waSendFn(ctx, rec, content); err != nil {
			return time.Time{}, err
		}
		return time.Now(), nil
	}
	if !b.connectedState() {
		return time.Time{}, newError(CodeNotConnected, "not connected")
	}
	cli, err := b.waitE2EE(ctx)
	if err != nil {
		return time.Time{}, err
	}
	resp, err := cli.SendFBMessage(ctx, chatJIDFor(rec), content, meta, whatsmeow.SendRequestExtra{ID: messageID})
	if err != nil {
		return time.Time{}, newError(CodeInternal, "failed to send encrypted message: %v", err)
	}
	return resp.Timestamp, nil
}

func (b *MetaBackend) sendE2EE(ctx context.Context, rec threadRec, text string, replyTo *Message, clientID string, mentions []Mention) (string, error) {
	content := &waConsumerApplication.ConsumerApplication{
		Payload: &waConsumerApplication.ConsumerApplication_Payload{
			Payload: &waConsumerApplication.ConsumerApplication_Payload_Content{
				Content: &waConsumerApplication.ConsumerApplication_Content{
					Content: &waConsumerApplication.ConsumerApplication_Content_MessageText{
						MessageText: waOutgoingText(text, mentions),
					},
				},
			},
		},
	}
	meta := waQuotedMeta(replyTo)
	if meta.QuotedMessage == nil {
		replyTo = nil
	}
	messageID := strconv.FormatInt(methods.GenerateEpochID(), 10)
	sentAt, err := b.sendFBMessage(ctx, rec, content, meta, messageID)
	if err != nil {
		return "", err
	}
	b.uploadSentToHistory(chatJIDFor(rec), messageID, "", content, meta)
	ts := waMessageTimestamp(messageID, sentAt)
	if sentAt.IsZero() {
		ts = time.Now().UnixMilli()
	}
	user := b.currentUser()
	msg := Message{
		ID:          messageID,
		ThreadID:    rec.ID,
		SenderID:    user.ID,
		SenderName:  user.Name,
		Text:        text,
		TimestampMS: ts,
		IsOutgoing:  true,
		Attachments: []Attachment{},
		ClientID:    clientID,
		Mentions:    mentions,
	}
	if replyTo != nil {
		msg.ReplyToID = replyTo.ID
	}
	b.recordNewMessage(msg, true)
	b.markReadAfterSend(ctx, rec.ID)
	return messageID, nil
}
