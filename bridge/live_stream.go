package main

import (
	"context"
	"encoding/json"
	"time"

	"github.com/rs/zerolog"

	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
)

const (
	bumpDelay        = 500 * time.Millisecond
	bumpInterval     = 5 * time.Second
	bumpIntervalMax  = 5 * time.Minute
	bumpThreads      = 2
	bumpListWait     = 3 * time.Second
	bumpRecency      = 15 * time.Minute
	streamEndDelay   = time.Second
	streamEndGap     = 5 * time.Minute
	streamSteadyTime = 10 * time.Minute
	openWriteMaxAge  = messagix.MaxCachedStateAgeWithoutOpenWrite
	openWriteRecheck = 12 * time.Hour
	lateMessageDelay = 10 * time.Second

	streamClosedLog = "Close called for persistent stream"
)

type openWriteView struct {
	Configs struct {
		MessengerOpenWrite *bool
	}
	Timestamp time.Time
}

func knowsOpenWrite(state []byte) bool {
	var view openWriteView
	return json.Unmarshal(state, &view) == nil && view.Configs.MessengerOpenWrite != nil
}

func isMailboxBump(tbl *table.LSTable) bool {
	blocks := tbl.GetLSExecuteFirstBlockForSyncTransactionV4()
	if len(blocks) != 1 || blocks[0].DatabaseID != syncGroupInbox || len(tbl.LSUpsertSequenceId) == 0 {
		return false
	}
	for _, field := range tbl.NonNilFields() {
		switch field {
		case "LSExecuteFirstBlockForSyncTransaction", "LSExecuteFirstBlockForSyncTransactionV4",
			"LSExecuteFinallyBlockForSyncTransaction", "LSUpsertSequenceId", "LSDisableSyncForSyncGroup":
		default:
			return false
		}
	}
	return true
}

func isMailboxSnapshot(tbl *table.LSTable) bool {
	return len(tbl.LSDeleteThenInsertThread) > 0 && len(tbl.LSUpsertSyncGroupThreadsRange) == 0 &&
		len(tbl.GetLSExecuteFirstBlockForSyncTransactionV4()) == 0
}

func (b *MetaBackend) catchUpSnapshot(tbl *table.LSTable) {
	for _, t := range tbl.LSDeleteThenInsertThread {
		rec, ok := b.store.Thread(itoa(b.store.MapThreadKey(t.ThreadKey)))
		if !ok || rec.E2EE {
			continue
		}
		known := b.store.LatestTimestamp(rec.ID)
		if known == 0 {
			known = max(rec.LastReadMS, b.seenMS.Load())
		}
		if rec.LastActivityMS > known && !b.triedFor(rec) || b.needsCatchUp(rec) {
			b.startCatchUp(rec)
		}
	}
}

func (b *MetaBackend) noteMailboxBump(client *messagix.Client) {
	if b.connectedSince(client) == 0 {
		return
	}
	b.mu.Lock()
	if b.bumpPending {
		b.mu.Unlock()
		return
	}
	b.bumpPending = true
	interval := min(bumpInterval<<min(b.idleBumps, 10), bumpIntervalMax)
	wait := max(bumpDelay, interval-time.Since(b.lastBump))
	b.mu.Unlock()
	life := b.lifeCtx()
	goSafe(b.log, "mailbox_bump", func() {
		slept := b.sleep(life, wait)
		ctx, client, ok := b.liveConnection()
		b.mu.Lock()
		b.bumpPending = false
		if !slept || !ok {
			b.mu.Unlock()
			return
		}
		b.lastBump = time.Now()
		b.idleBumps++
		b.mu.Unlock()
		b.log.Info().Msg("Meta announced a change without its content")
		b.readRecentList(ctx, client)
		b.checkRecentThreads(time.Now())
		b.recheckOpenWrite(client, time.Now())
	})
}

func (b *MetaBackend) readRecentList(ctx context.Context, client *messagix.Client) {
	if !b.syncing.CompareAndSwap(false, true) {
		return
	}
	defer b.finishSync()
	ctx, cancel := context.WithTimeout(ctx, bumpListWait)
	defer cancel()
	if _, _, err := b.requestThreads(ctx, client, 0, firstPageActivityRef); err != nil {
		b.log.Debug().Err(err).Msg("No recent thread list after the announcement")
	}
	b.catchUpStaleThreads()
}

func (b *MetaBackend) checkRecentThreads(now time.Time) {
	checked := 0
	for _, view := range b.store.ListThreads(0) {
		if checked == bumpThreads || view.LastActivityMS < now.Add(-bumpRecency).UnixMilli() {
			return
		}
		if rec, ok := b.store.Thread(view.ID); ok && !rec.E2EE {
			b.startCatchUp(rec)
			checked++
		}
	}
}

func (b *MetaBackend) recheckOpenWrite(client *messagix.Client, now time.Time) {
	b.mu.Lock()
	recent := now.Sub(b.openWriteChecked) < openWriteRecheck
	b.mu.Unlock()
	if recent {
		return
	}
	b.stateMu.Lock()
	state, err := client.DumpState()
	b.stateMu.Unlock()
	var view openWriteView
	if err != nil || state == nil || json.Unmarshal(state, &view) != nil || view.Configs.MessengerOpenWrite == nil ||
		*view.Configs.MessengerOpenWrite || now.Sub(view.Timestamp) < openWriteMaxAge {
		return
	}
	if b.fullReconnect("mailbox only announces changes", true) {
		b.mu.Lock()
		b.openWriteChecked = now
		b.mu.Unlock()
	}
}

type streamEndHook struct {
	minLevel zerolog.Level
	ended    func()
}

func (h streamEndHook) Run(e *zerolog.Event, level zerolog.Level, message string) {
	if message == streamClosedLog {
		h.ended()
	}
	if level < h.minLevel {
		e.Discard()
	}
}

func (b *MetaBackend) messagixLogger(client func() *messagix.Client) zerolog.Logger {
	log := b.log.With().Str("component", "messagix").Logger()
	return log.Level(min(log.GetLevel(), zerolog.DebugLevel)).
		Hook(streamEndHook{minLevel: log.GetLevel(), ended: func() { b.noteStreamEnd(client()) }})
}

func (b *MetaBackend) noteStreamEnd(client *messagix.Client) {
	since := b.connectedSince(client)
	b.mu.Lock()
	if since == 0 || b.streamEndSeen == since {
		b.mu.Unlock()
		return
	}
	b.streamEndSeen = since
	if time.Now().UnixMilli()-since >= streamSteadyTime.Milliseconds() {
		b.streamEnds = 0
	}
	wait := streamEndDelay
	if b.streamEnds > 0 {
		wait = max(wait, streamEndGap<<min(b.streamEnds-1, 3)-time.Since(b.lastStreamEnd))
	}
	b.mu.Unlock()
	life := b.lifeCtx()
	goSafe(b.log, "stream_end", func() {
		if !b.sleep(life, wait) || !client.IsConnected() || b.connectedSince(client) != since {
			return
		}
		b.mu.Lock()
		b.streamEnds++
		b.lastStreamEnd = time.Now()
		b.mu.Unlock()
		b.log.Warn().Msg("Meta closed a live stream, reconnecting")
		client.ForceReconnect()
	})
}

func (b *MetaBackend) logLate(msgs []Message, live bool) {
	if len(msgs) == 0 {
		return
	}
	oldest := time.Duration(0)
	for _, msg := range msgs {
		oldest = max(oldest, time.Since(time.UnixMilli(msg.TimestampMS)))
	}
	if !live || oldest >= lateMessageDelay {
		b.log.Info().Bool("live", live).Int("messages", len(msgs)).Dur("delay", oldest).Msg("Messages arrived late")
	}
}
