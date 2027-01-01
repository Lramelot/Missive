package main

import (
	"context"
	"strconv"
	"time"

	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
)

func (b *MetaBackend) Threads(ctx context.Context, limit int) ([]Thread, error) {
	if err := b.requireLogin(); err != nil {
		return nil, err
	}
	threads := b.store.ListThreads(limit)
	b.ordering.markAnnounced(threads)
	return threads, nil
}

func parseThreadKey(threadID string) (int64, error) {
	key, err := strconv.ParseInt(threadID, 10, 64)
	if err != nil || key <= 0 {
		return 0, newError(CodeNotFound, "unknown thread %s", threadID)
	}
	return key, nil
}

func (b *MetaBackend) Messages(ctx context.Context, threadID string, beforeMS int64, limit int, fetchMissing bool) ([]Message, error) {
	if err := b.requireLogin(); err != nil {
		return nil, err
	}
	rec, ok := b.store.Thread(threadID)
	if !ok {
		return nil, newError(CodeNotFound, "unknown thread %s", threadID)
	}
	b.opened.Store(threadID, true)
	msgs := b.store.Messages(threadID, beforeMS, limit)
	if len(msgs) < limit && fetchMissing {
		b.startBackfill(rec, beforeMS, limit-len(msgs))
	}
	if beforeMS == 0 && len(msgs) > 0 {
		b.refreshSnippet(msgs[len(msgs)-1])
	}
	if beforeMS == 0 && fetchMissing && (b.needsCatchUp(rec) && (rec.E2EE || !b.refusals.paused(time.Now())) || len(msgs) > 0 && b.needsCheck(threadID)) {
		b.queueCatchUp(rec, true)
	}
	if beforeMS == 0 && fetchMissing {
		b.retryUnreadable(rec)
	}
	return msgs, nil
}

func (b *MetaBackend) refreshSnippet(newest Message) {
	changed := false
	b.store.UpdateThread(newest.ThreadID, func(rec *threadRec) {
		before, deleted := rec.Snippet, rec.SnippetDeleted
		applySnippet(rec, newest, newest.TimestampMS)
		changed = rec.Snippet != before || rec.SnippetDeleted != deleted
	})
	if !changed {
		return
	}
	if view, ok := b.store.ThreadView(newest.ThreadID); ok {
		b.out.Emit(EventThreads, ThreadsEvent{Threads: []Thread{view}})
	}
}

func (b *MetaBackend) emitUpdated(msg Message) {
	b.emitMessage(EventMessageUpdate, msg)
	if threadID, changed := b.store.RefreshSnippet(msg.ID); changed {
		b.persistSoon()
		b.emitThread(threadID)
	}
}

func (b *MetaBackend) fetchLatestPage(ctx context.Context, rec threadRec) pageResult {
	if rec.E2EE {
		if !b.historyEnrolled() {
			return pageResult{}
		}
		_, svc, err := b.historyClient()
		if err != nil {
			return pageResult{}
		}
		page, _ := b.fetchHistoryPage(ctx, svc, rec, time.Now().Add(historyFutureSlack).UnixMilli(), historyPageSize)
		return page
	}
	key, err := parseThreadKey(rec.ID)
	if err != nil {
		return pageResult{}
	}
	b.mu.Lock()
	client := b.client
	connected := b.connState == StateConnected
	b.mu.Unlock()
	if client == nil || !connected {
		return pageResult{}
	}
	newest, known := b.store.NewestLSMessage(rec.ID)
	b.latestAsked.Store(rec.ID, true)
	defer b.latestAsked.Delete(rec.ID)
	var page pageResult
	if !known || !b.latestByMessage.Load() {
		page = b.requestHistory(ctx, client, rec.ID, &socket.CreateThreadTask{ThreadFBID: key, SyncGroup: 1})
		if page.ok && (!b.missesNews(rec) || b.triedFor(rec)) {
			return page
		}
	}
	if known && ctx.Err() == nil {
		ref := newest
		ref.TimestampMS = max(newest.TimestampMS, rec.LastActivityMS, time.Now().Add(historyFutureSlack).UnixMilli()) + 1
		other := b.requestHistory(ctx, client, rec.ID, messagesBeforeTask(client, key, ref))
		recent := other.ok && other.newestMS >= newest.TimestampMS
		if !page.ok {
			b.latestByMessage.Store(recent && !b.missesNews(rec))
		}
		if recent {
			return other
		}
	}
	if !page.ok && ctx.Err() == nil && b.connectedSince(client) != 0 {
		b.noteRefusal(rec.ID)
	}
	return page
}

func (b *MetaBackend) missesNews(rec threadRec) bool {
	return rec.LastActivityMS > b.store.LatestTimestamp(rec.ID)+catchUpSlackMS
}

func (b *MetaBackend) triedFor(rec threadRec) bool {
	try, ok := b.catchUps.Load(rec.ID)
	return ok && try.(*catchUpTry).activityMS >= rec.LastActivityMS
}

func (b *MetaBackend) fetchOlderPage(ctx context.Context, rec threadRec, beforeMS int64, count int) bool {
	if more, known := b.store.HasMoreBefore(rec.ID); known && !more {
		if _, hasAny := b.store.OldestMessage(rec.ID); hasAny {
			return false
		}
	}
	if rec.E2EE {
		if !b.historyEnrolled() {
			return false
		}
		_, svc, err := b.historyClient()
		if err != nil {
			return false
		}
		_, err = b.fetchArchiveBefore(ctx, svc, rec, b.archiveReference(rec, beforeMS), max(count, historyPageSize))
		return err == nil
	}
	key, err := parseThreadKey(rec.ID)
	if err != nil {
		return false
	}
	b.mu.Lock()
	client := b.client
	connected := b.connState == StateConnected
	b.mu.Unlock()
	if client == nil || !connected {
		return false
	}
	return b.fetchHistory(ctx, client, rec.ID, key)
}

func (b *MetaBackend) addFetchWaiter(threadID string) chan pageResult {
	ch := make(chan pageResult, 1)
	b.fetchMu.Lock()
	b.fetchWaiters[threadID] = append(b.fetchWaiters[threadID], ch)
	b.fetchMu.Unlock()
	return ch
}

func (b *MetaBackend) awaitsHistory(threadID string) bool {
	b.fetchMu.Lock()
	defer b.fetchMu.Unlock()
	return len(b.fetchWaiters[threadID]) > 0
}

func (b *MetaBackend) removeFetchWaiter(threadID string, ch chan pageResult) {
	b.fetchMu.Lock()
	defer b.fetchMu.Unlock()
	waiters := b.fetchWaiters[threadID]
	for i, w := range waiters {
		if w == ch {
			b.fetchWaiters[threadID] = append(waiters[:i], waiters[i+1:]...)
			break
		}
	}
	if len(b.fetchWaiters[threadID]) == 0 {
		delete(b.fetchWaiters, threadID)
	}
}

func (b *MetaBackend) notifyFetchWaiters(threadID string, page pageResult) {
	b.fetchMu.Lock()
	waiters := b.fetchWaiters[threadID]
	delete(b.fetchWaiters, threadID)
	b.fetchMu.Unlock()
	for _, ch := range waiters {
		ch <- page
	}
}

func (b *MetaBackend) fetchHistory(ctx context.Context, client *messagix.Client, threadID string, key int64) bool {
	var task socket.Task
	if oldest, ok := b.store.OldestMessage(threadID); ok {
		task = messagesBeforeTask(client, key, oldest)
	} else {
		task = &socket.CreateThreadTask{ThreadFBID: key, SyncGroup: 1}
	}
	return b.requestHistory(ctx, client, threadID, task).ok
}

func messagesBeforeTask(client *messagix.Client, key int64, ref Message) *socket.FetchMessagesTask {
	return &socket.FetchMessagesTask{
		ThreadKey:            key,
		Direction:            0,
		ReferenceTimestampMs: ref.TimestampMS,
		ReferenceMessageId:   ref.ID,
		SyncGroup:            1,
		Cursor:               client.GetCursor(1),
	}
}

func (b *MetaBackend) fetchPageBefore(ctx context.Context, rec threadRec, ref Message) pageResult {
	if rec.E2EE {
		if !b.historyEnrolled() {
			return pageResult{}
		}
		_, svc, err := b.historyClient()
		if err != nil {
			return pageResult{}
		}
		page, _ := b.fetchArchiveBefore(ctx, svc, rec, ref, historyPageSize)
		return page
	}
	key, err := parseThreadKey(rec.ID)
	if err != nil {
		return pageResult{}
	}
	b.mu.Lock()
	client := b.client
	connected := b.connState == StateConnected
	b.mu.Unlock()
	if client == nil || !connected {
		return pageResult{}
	}
	return b.requestHistory(ctx, client, rec.ID, messagesBeforeTask(client, key, ref))
}

func (b *MetaBackend) requestHistory(ctx context.Context, client *messagix.Client, threadID string, task socket.Task) pageResult {
	slot, _ := b.historyTurns.LoadOrStore(threadID, make(chan struct{}, 1))
	turn := slot.(chan struct{})
	select {
	case turn <- struct{}{}:
		defer func() { <-turn }()
	case <-ctx.Done():
		return pageResult{}
	}
	waiter := b.addFetchWaiter(threadID)
	defer b.removeFetchWaiter(threadID, waiter)
	tbl, err := b.executeSendTasks(ctx, client, task)
	if err != nil {
		b.log.Err(err).Str("thread_id", threadID).Msg("Failed to request message history")
		return pageResult{}
	}
	if tbl != nil {
		b.handleTable(tbl, modeHistory)
	}
	if err = lsTaskFailure(tbl); err != nil {
		b.log.Warn().Str("thread_id", threadID).Str("task", task.GetLabel()).Msg("Meta rejected a request for message history")
		return pageResult{}
	}
	timer := time.NewTimer(historyFetchTimeout)
	defer timer.Stop()
	select {
	case page := <-waiter:
		b.refusals.forget()
		return page
	case <-timer.C:
		b.log.Warn().Str("thread_id", threadID).Str("task", task.GetLabel()).Strs("answer", tbl.NonNilFields()).Msg("Timed out waiting for message history")
		return pageResult{}
	case <-ctx.Done():
		return pageResult{}
	}
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

const liveMessageWindow = 2 * time.Minute

func (b *MetaBackend) emitMessage(event string, msg Message) {
	b.out.Emit(event, b.store.Decorate(msg))
}

func isLiveTimestamp(ts int64) bool {
	return ts >= time.Now().Add(-liveMessageWindow).UnixMilli()
}

func (b *MetaBackend) recordNewMessage(msg Message, live bool) {
	if b.store.IsHidden(msg.ID) {
		return
	}
	oldest, _ := b.store.OldestMessage(msg.ThreadID)
	archived := false
	if !b.store.AddMessage(msg) {
		stored, changed := b.store.MergeMessage(msg, 0)
		if !live || !b.takeArchived(msg.ID) || stored.Deleted {
			if changed {
				b.persistSoon()
				b.emitUpdated(stored)
			}
			return
		}
		msg, archived = stored, true
	}
	defer b.persistSoon()
	msg = b.replayPending(msg)
	if live && !msg.Deleted {
		b.applyMessageToThread(msg, archived)
		b.emitLive(msg)
	} else {
		b.applyHistoryToThread(msg)
		if msg.TimestampMS >= oldest.TimestampMS {
			b.emitBackfilled(msg.ThreadID, []Message{msg}, 0)
		}
	}
	if view, ok := b.store.ThreadView(msg.ThreadID); ok {
		b.out.Emit(EventThreads, ThreadsEvent{Threads: []Thread{view}})
	}
}

func (b *MetaBackend) emitLive(msg Message) {
	if countsAsUnread(&msg) {
		if _, announced := b.missed.LoadOrStore(msg.ID, true); announced {
			return
		}
	}
	b.logLate([]Message{msg}, true)
	b.emitMessage(EventMessage, msg)
}

func (b *MetaBackend) emitBackfilled(threadID string, msgs []Message, missedSinceMS int64) {
	msgs = b.store.CurrentMessages(msgs)
	if len(msgs) == 0 {
		return
	}
	missed := b.flagMissed(msgs, missedSinceMS)
	b.out.Emit(EventBackfilled, MessagesBackfilledEvent{ThreadID: threadID, Messages: msgs, Missed: missed})
}

func (b *MetaBackend) flagMissed(msgs []Message, missedSinceMS int64) (missed bool) {
	for i := range msgs {
		if !countsAsUnread(&msgs[i]) || msgs[i].TimestampMS < missedSinceMS {
			continue
		}
		if _, announced := b.missed.LoadOrStore(msgs[i].ID, true); !announced {
			missed = true
		}
	}
	return missed
}

func applySnippet(rec *threadRec, msg Message, latest int64) {
	rec.LastActivityMS = max(rec.LastActivityMS, msg.TimestampMS)
	if msg.TimestampMS < latest || msg.TimestampMS < rec.SnippetMS {
		return
	}
	if s := snippetFor(msg); s != "" || msg.Deleted {
		rec.Snippet, rec.SnippetDeleted = s, msg.Deleted
		rec.SnippetMS = msg.TimestampMS
	}
}

func reopenArchived(rec *threadRec, msg Message) {
	if rec.Folder == FolderArchived && countsAsUnread(&msg) && msg.TimestampMS > rec.LastActivityMS {
		rec.Folder = FolderInbox
	}
}

func (b *MetaBackend) applyHistoryToThread(msg Message) {
	if !b.store.HasThread(msg.ThreadID) {
		return
	}
	latest := b.store.LatestTimestamp(msg.ThreadID)
	b.store.UpdateThread(msg.ThreadID, func(rec *threadRec) {
		if rec.LastActivityMS > 0 {
			reopenArchived(rec, msg)
		}
		applySnippet(rec, msg, latest)
		b.store.recountUnreadLocked(rec, msg.IsOutgoing && rec.sentUpTo(msg.TimestampMS))
	})
}

func (b *MetaBackend) applyMessageToThread(msg Message, archived bool) {
	if !b.store.HasThread(msg.ThreadID) {
		return
	}
	latest := b.store.LatestTimestamp(msg.ThreadID)
	b.store.UpdateThread(msg.ThreadID, func(rec *threadRec) {
		reopenArchived(rec, msg)
		applySnippet(rec, msg, latest)
		if msg.IsOutgoing {
			rec.UnreadCount = 0
			rec.sentUpTo(msg.TimestampMS)
			return
		}
		sure, doubtful := rec.unreadSince(msg.TimestampMS)
		switch {
		case !sure && !doubtful:
		case archived && rec.LastReadMS > 0:
			rec.UnreadCount = max(rec.UnreadCount, 1)
		default:
			rec.UnreadCount++
		}
	})
}

func (b *MetaBackend) MarkRead(ctx context.Context, threadID string) error {
	if err := b.requireLogin(); err != nil {
		return err
	}
	rec, ok := b.store.Thread(threadID)
	if !ok {
		return newError(CodeNotFound, "unknown thread %s", threadID)
	}
	watermark := max(rec.LastActivityMS, b.store.LatestTimestamp(threadID))
	if watermark == 0 {
		watermark = time.Now().UnixMilli()
	}
	var readErr error
	if rec.E2EE {
		if readErr = b.markReadE2EE(ctx, rec, watermark); readErr != nil && !b.readPending(threadID) {
			return readErr
		}
	} else if rec.UnreadCount > 0 || rec.MarkedReadMS < watermark {
		key, err := parseThreadKey(threadID)
		if err != nil {
			return err
		}
		if _, err = b.runTasks(ctx, &socket.ThreadMarkReadTask{ThreadId: key, LastReadWatermarkTs: watermark, SyncGroup: syncGroupInbox}); err != nil {
			return err
		}
		b.store.UpdateThread(threadID, func(rec *threadRec) { rec.MarkedReadMS = max(rec.MarkedReadMS, watermark) })
	}
	b.store.MarkThreadRead(threadID, watermark)
	if view, ok := b.store.ThreadView(threadID); ok {
		b.out.Emit(EventThreads, ThreadsEvent{Threads: []Thread{view}})
	}
	return readErr
}
