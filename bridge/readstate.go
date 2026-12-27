package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"time"

	"go.mau.fi/whatsmeow/types"

	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
)

const (
	maxReadReceiptIDs = 100
	maxReadSentIDs    = 5000
	afterSendReadWait = 5 * time.Second
	replayReadsWait   = time.Minute
	replayReadDelay   = 500 * time.Millisecond
)

type noSendReadMark struct{}

var sendCommands = map[string]bool{"send": true, "send_media": true, "send_voice": true, "forward": true}

func sendReadContext(ctx context.Context, req *Request) context.Context {
	if !sendCommands[req.Cmd] {
		return ctx
	}
	var p struct {
		MarkRead *bool `json:"mark_read"`
	}
	if json.Unmarshal(req.Params, &p) == nil && p.MarkRead != nil && !*p.MarkRead {
		return context.WithValue(ctx, noSendReadMark{}, true)
	}
	return ctx
}

func sendMarksRead(ctx context.Context) bool {
	skip, _ := ctx.Value(noSendReadMark{}).(bool)
	return !skip
}

type waReadBatch struct {
	sender types.JID
	ids    []types.MessageID
}

type e2eeReadPlan struct {
	receipts []waReadBatch
	tasks    []*socket.ThreadMarkReadTask
	inferred bool
	readUpTo int64
}

func (s *Store) HybridFBKey(waKey int64) (int64, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.hybridKeyLocked(waKey, true)
}

func (s *Store) ThreadMessages(threadID string) []Message {
	s.mu.RLock()
	defer s.mu.RUnlock()
	sorted := s.sortedMessages(threadID)
	out := make([]Message, len(sorted))
	for i, msg := range sorted {
		out[i] = *msg
	}
	return out
}

func waReadTimestamp(ms int64) int64 {
	if ms%1000 == 0 {
		return ms + 999
	}
	return ms
}

func (b *MetaBackend) planE2EERead(rec threadRec, upToMS int64) e2eeReadPlan {
	var plan e2eeReadPlan
	key, _ := strconv.ParseInt(rec.ID, 10, 64)
	fbKey, mapped := b.store.HybridFBKey(key)
	if !mapped && !rec.IsGroup && key != 0 {
		fbKey, mapped, plan.inferred = key, true, true
	}
	marks := make(map[int64]int64)
	var candidates []Message
	for _, msg := range b.store.ThreadMessages(rec.ID) {
		if msg.TimestampMS > upToMS {
			break
		}
		plan.readUpTo = max(plan.readUpTo, msg.TimestampMS)
		if isLSMessageID(msg.ID) {
			threadKey := key
			if mapped {
				threadKey = fbKey
			}
			marks[threadKey] = max(marks[threadKey], msg.TimestampMS)
			continue
		}
		if mapped {
			marks[fbKey] = max(marks[fbKey], waMessageReadMark(msg))
		}
		if msg.IsOutgoing || msg.TimestampMS <= rec.MetaReadMS {
			continue
		}
		if _, sent := b.readSent.Load(msg.ID); sent {
			continue
		}
		candidates = append(candidates, msg)
	}
	if len(candidates) > maxReadReceiptIDs {
		candidates = candidates[len(candidates)-maxReadReceiptIDs:]
	}
	index := make(map[types.JID]int)
	for _, msg := range candidates {
		var sender types.JID
		if rec.IsGroup {
			sender = types.NewJID(msg.SenderID, types.MessengerServer)
		}
		i, ok := index[sender]
		if !ok {
			i = len(plan.receipts)
			index[sender] = i
			plan.receipts = append(plan.receipts, waReadBatch{sender: sender})
		}
		plan.receipts[i].ids = append(plan.receipts[i].ids, msg.ID)
	}
	if rec.UnreadCount == 0 && rec.MarkedReadMS >= plan.readUpTo {
		return plan
	}
	threadKeys := make([]int64, 0, len(marks))
	for threadKey, watermark := range marks {
		if threadKey != 0 && watermark > 0 {
			threadKeys = append(threadKeys, threadKey)
		}
	}
	slices.SortFunc(threadKeys, cmp.Compare[int64])
	for _, threadKey := range threadKeys {
		syncGroup := int64(syncGroupInbox)
		if mapped && threadKey == fbKey {
			syncGroup = syncGroupE2EE
		}
		plan.tasks = append(plan.tasks, &socket.ThreadMarkReadTask{
			ThreadId:            threadKey,
			LastReadWatermarkTs: marks[threadKey],
			SyncGroup:           syncGroup,
		})
	}
	return plan
}

func (b *MetaBackend) sendWAReadReceipt(ctx context.Context, chat, sender types.JID, ids []types.MessageID) error {
	if b.waReadFn != nil {
		return b.waReadFn(ctx, chat, sender, ids)
	}
	cli, err := b.waitE2EE(ctx)
	if err != nil {
		return err
	}
	return cli.MarkRead(ctx, ids, time.Now(), chat, sender)
}

func (b *MetaBackend) readPending(threadID string) bool {
	rec, ok := b.store.Thread(threadID)
	return ok && rec.PendingReadMS > 0
}

func (b *MetaBackend) keepPendingRead(rec threadRec, upToMS int64) {
	b.store.UpdateExistingThread(rec.ID, func(r *threadRec) {
		if r.PendingReadMS == 0 {
			r.PendingMetaMS = rec.MetaReadMS
		}
		r.PendingMetaMS = min(r.PendingMetaMS, rec.MetaReadMS)
		r.PendingReadMS = max(r.PendingReadMS, upToMS)
	})
	b.persistSoon()
}

func (b *MetaBackend) clearPendingRead(threadID string, upToMS int64) {
	b.store.UpdateExistingThread(threadID, func(r *threadRec) {
		if r.PendingReadMS <= upToMS {
			r.PendingReadMS, r.PendingMetaMS = 0, 0
		}
	})
	b.persistSoon()
}

func (b *MetaBackend) replayReads() {
	b.replayMu.Lock()
	defer b.replayMu.Unlock()
	gen := b.generation()
	replayed := false
	for _, known := range b.e2eeThreads() {
		rec, ok := b.store.Thread(known.ID)
		if !ok || rec.PendingReadMS == 0 {
			continue
		}
		if (replayed && !b.sleep(b.lifeCtx(), replayReadDelay)) || b.generation() != gen {
			return
		}
		replayed = true
		ctx, cancel := context.WithTimeout(b.lifeCtx(), replayReadsWait)
		err := b.markReadE2EE(ctx, rec, rec.PendingReadMS)
		cancel()
		if err != nil {
			b.log.Warn().Err(err).Str("thread_id", rec.ID).Msg("Failed to send a kept read mark")
		}
	}
}

func (b *MetaBackend) markReadE2EE(ctx context.Context, rec threadRec, upToMS int64) error {
	pending := rec.PendingReadMS > 0
	if pending {
		rec.MetaReadMS = min(rec.MetaReadMS, rec.PendingMetaMS)
	}
	plan := b.planE2EERead(rec, upToMS)
	chat := chatJIDFor(rec)
	var errs []error
	for _, batch := range plan.receipts {
		if err := b.sendWAReadReceipt(ctx, chat, batch.sender, batch.ids); err != nil {
			errs = append(errs, err)
			continue
		}
		for _, id := range batch.ids {
			b.markReadSent(id)
		}
	}
	if len(errs) > 0 {
		b.keepPendingRead(rec, upToMS)
		return newError(CodeInternal, "failed to mark encrypted chat as read: %v", errors.Join(errs...))
	}
	marked := len(plan.tasks) > 0
	for _, task := range plan.tasks {
		if _, err := b.runTasks(ctx, task); err != nil {
			marked = false
			if plan.inferred {
				b.log.Debug().Err(err).Int64("sync_group", task.SyncGroup).Msg("Mark-read on the inferred Facebook key was not accepted")
				continue
			}
			errs = append(errs, err)
		}
	}
	if marked {
		b.store.UpdateThread(rec.ID, func(r *threadRec) {
			r.MarkedReadMS = max(r.MarkedReadMS, plan.readUpTo)
		})
	}
	if len(errs) > 0 {
		if pending {
			b.keepPendingRead(rec, upToMS)
		}
		return newError(CodeInternal, "failed to mark encrypted chat as read: %v", errors.Join(errs...))
	}
	if pending {
		b.clearPendingRead(rec.ID, upToMS)
	}
	return nil
}

func (b *MetaBackend) markReadAfterSend(ctx context.Context, threadID string) {
	if !sendMarksRead(ctx) {
		return
	}
	rec, ok := b.store.Thread(threadID)
	if !ok || !rec.E2EE {
		return
	}
	upToMS := max(rec.LastActivityMS, b.store.LatestTimestamp(threadID))
	b.queueAfterSend(threadID, func() {
		ctx, cancel := context.WithTimeout(b.lifeCtx(), afterSendReadWait)
		defer cancel()
		current, ok := b.store.Thread(threadID)
		if !ok {
			return
		}
		if err := b.markReadE2EE(ctx, current, upToMS); err != nil {
			b.log.Warn().Err(err).Msg("Failed to mark the encrypted chat read after sending")
		}
	})
}

func (b *MetaBackend) queueAfterSend(threadID string, job func()) {
	done := make(chan struct{})
	b.afterSendMu.Lock()
	if b.afterSendTail == nil {
		b.afterSendTail = make(map[string]chan struct{})
	}
	prev := b.afterSendTail[threadID]
	b.afterSendTail[threadID] = done
	b.afterSendMu.Unlock()
	goSafe(b.log, "after_send", func() {
		defer func() {
			close(done)
			b.afterSendMu.Lock()
			if b.afterSendTail[threadID] == done {
				delete(b.afterSendTail, threadID)
			}
			b.afterSendMu.Unlock()
		}()
		if prev != nil {
			<-prev
		}
		job()
	})
}

func (b *MetaBackend) markReadSent(id string) {
	if _, loaded := b.readSent.LoadOrStore(id, struct{}{}); loaded {
		return
	}
	if b.readSentCount.Add(1) > maxReadSentIDs {
		b.clearReadSent()
		b.readSent.Store(id, struct{}{})
		b.readSentCount.Add(1)
	}
}

func (b *MetaBackend) clearReadSent() {
	b.readSent.Range(func(key, _ any) bool {
		b.readSent.Delete(key)
		return true
	})
	b.readSentCount.Store(0)
}

func (b *MetaBackend) readSentSize() int {
	n := 0
	b.readSent.Range(func(_, _ any) bool {
		n++
		return true
	})
	return n
}
