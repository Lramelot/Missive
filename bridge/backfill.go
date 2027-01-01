package main

import (
	"context"
	"math"
	"slices"
	"sync"
	"time"
)

const (
	backfillRounds         = 3
	backfillDelay          = 400 * time.Millisecond
	backfillTimeout        = 90 * time.Second
	maxConcurrentBackfills = 2
)

func (b *MetaBackend) startBackfill(rec threadRec, beforeMS int64, want int) {
	key := rec.ID + "|older"
	if _, running := b.backfills.LoadOrStore(key, true); running {
		return
	}
	gen := b.generation()
	b.runLimited(key, "backfill", func(ctx context.Context) {
		b.runBackfill(ctx, rec, beforeMS, want, gen)
	})
}

func (b *MetaBackend) runLimited(key, name string, job func(ctx context.Context)) {
	life := b.lifeCtx()
	goSafe(b.log, name, func() {
		defer b.backfills.Delete(key)
		if !b.takeBackfillSlot(life) {
			return
		}
		defer b.freeBackfillSlot()
		ctx, cancel := context.WithTimeout(life, backfillTimeout)
		defer cancel()
		job(ctx)
	})
}

func (b *MetaBackend) takeBackfillSlot(ctx context.Context) bool {
	select {
	case b.backfillSem <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (b *MetaBackend) freeBackfillSlot() { <-b.backfillSem }

const (
	catchUpSlackMS    = 2000
	staleCatchUpDelay = 8 * time.Second
	catchUpFreshPages = 10
	catchUpMaxPages   = 40
	checkInterval     = 5 * time.Minute
	checkRetryDelay   = time.Minute
	gapMarginMS       = 10_000
	lateLiveDelay     = 2 * time.Minute
	reviveInterval    = 30 * time.Minute
	reviveMax         = 8 * time.Hour
	reviveMemory      = 24 * time.Hour
	refusalLimit      = 2
	refusalPause      = time.Minute
	refusalPauseMax   = 30 * time.Minute
)

var catchUpRetryDelays = []time.Duration{15 * time.Second, time.Minute, 5 * time.Minute}

type pageResult struct {
	ok       bool
	oldestMS int64
	oldestID string
	hasMore  bool
	newestMS int64
}

type historyRefusals struct {
	mu      sync.Mutex
	threads map[string]bool
	until   time.Time
	pauses  int
}

func (r *historyRefusals) paused(now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return now.Before(r.until)
}

func (r *historyRefusals) note(threadID string, now time.Time) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if now.Before(r.until) {
		return 0
	}
	if r.threads == nil {
		r.threads = make(map[string]bool)
	}
	r.threads[threadID] = true
	if len(r.threads) < refusalLimit {
		return 0
	}
	pause := min(refusalPause<<min(r.pauses, 10), refusalPauseMax)
	r.threads, r.until = nil, now.Add(pause)
	r.pauses++
	return pause
}

func (r *historyRefusals) lift() {
	r.mu.Lock()
	r.until = time.Time{}
	r.mu.Unlock()
}

func (r *historyRefusals) forget() {
	r.mu.Lock()
	r.threads, r.until, r.pauses = nil, time.Time{}, 0
	r.mu.Unlock()
}

type catchUpTry struct {
	activityMS int64
	count      int
}

type gapCursor struct {
	topMS int64
	ref   Message
}

func (b *MetaBackend) freezeGapFloors() {
	if b.store.FreezeGapFloors() {
		b.persistSoon()
	}
}

func (b *MetaBackend) catchUpStaleThreads() {
	for _, view := range b.store.ListThreads(0) {
		if rec, ok := b.store.Thread(view.ID); ok {
			if b.needsCatchUp(rec) {
				b.startCatchUp(rec)
			}
			b.retryUnreadable(rec)
		}
	}
}

func (b *MetaBackend) needsCatchUp(rec threadRec) bool {
	latest := b.store.LatestTimestamp(rec.ID)
	if latest == 0 {
		return false
	}
	if rec.GapFloorMS > 0 && max(rec.LastActivityMS, latest) > rec.GapFloorMS+catchUpSlackMS {
		return true
	}
	if rec.LastActivityMS <= latest+catchUpSlackMS {
		return false
	}
	return !b.triedFor(rec)
}

func (b *MetaBackend) needsCheck(threadID string) bool {
	due, known := b.checks.Load(threadID)
	return !known || time.Now().UnixMilli() >= due.(int64)
}

func (b *MetaBackend) planCheck(threadID string, delay time.Duration) {
	b.checks.Store(threadID, time.Now().Add(delay).UnixMilli())
}

func (b *MetaBackend) startCatchUp(rec threadRec) { b.queueCatchUp(rec, false) }

func (b *MetaBackend) queueCatchUp(rec threadRec, asked bool) {
	paused := func() bool { return !asked && !rec.E2EE && b.refusals.paused(time.Now()) }
	if paused() {
		b.catchUps.Delete(rec.ID)
		return
	}
	key := rec.ID + "|latest"
	if _, running := b.backfills.LoadOrStore(key, true); running {
		return
	}
	gen := b.generation()
	b.runLimited(key, "catch_up", func(ctx context.Context) {
		if paused() {
			b.catchUps.Delete(rec.ID)
			return
		}
		b.runCatchUp(ctx, rec, gen)
	})
}

func (b *MetaBackend) noteRefusal(threadID string) {
	pause := b.refusals.note(threadID, time.Now())
	if pause == 0 {
		return
	}
	b.log.Warn().Dur("pause", pause).Msg("Several requests for message history failed, pausing")
	life, gen := b.lifeCtx(), b.generation()
	goSafe(b.log, "history_pause", func() {
		if b.sleep(life, pause) && b.generation() == gen {
			b.catchUpStaleThreads()
		}
	})
}

func (b *MetaBackend) runCatchUp(ctx context.Context, rec threadRec, gen uint64) {
	oldest, _ := b.store.OldestMessage(rec.ID)
	fresh, ok := b.fillGap(ctx, rec, b.latestPage(), b.pageBefore())
	if b.generation() != gen {
		return
	}
	if !ok {
		b.planCheck(rec.ID, checkRetryDelay)
		if rec.E2EE || !b.refusals.paused(time.Now()) {
			b.settleCatchUp(rec, gen)
		}
		return
	}
	if len(fresh) > 0 {
		if !rec.E2EE {
			b.mu.Lock()
			b.idleBumps = 0
			b.mu.Unlock()
		}
	}
	b.planCheck(rec.ID, checkInterval)
	b.settleCatchUp(rec, gen)
	since := b.missedSince(rec, oldest.TimestampMS)
	b.logLate(slices.DeleteFunc(slices.Clone(fresh), func(m Message) bool { return m.TimestampMS < since }), false)
	b.emitCaughtUp(rec.ID, fresh, since)
	if _, client, ok := b.liveConnection(); ok && !rec.E2EE {
		b.reviveLS(client, fresh, time.Now())
	}
}

func (b *MetaBackend) reviveLS(client lsSocket, fresh []Message, now time.Time) {
	b.mu.Lock()
	since := b.lsUpMS + lateLiveDelay.Milliseconds()
	silent := slices.ContainsFunc(fresh, func(m Message) bool {
		return m.TimestampMS > since && m.TimestampMS < now.Add(-lateLiveDelay).UnixMilli()
	}) && b.mayReviveLocked(now)
	b.mu.Unlock()
	if silent {
		b.log.Warn().Msg("Messages were not delivered live, reconnecting")
		client.ForceReconnect()
	}
}

func (b *MetaBackend) mayReviveLocked(now time.Time) bool {
	ago := now.Sub(b.lsRevived)
	if ago >= reviveMemory {
		b.lsRevives = 0
	}
	if b.lsRevives > 0 && ago < min(reviveInterval<<min(b.lsRevives-1, 10), reviveMax) {
		return false
	}
	b.lsRevived = now
	b.lsRevives++
	return true
}

func (b *MetaBackend) markSeen() {
	seen := b.store.NewestActivity()
	if seen == 0 {
		seen = time.Now().UnixMilli()
	}
	b.seenMS.Store(seen)
}

func (b *MetaBackend) missedSince(rec threadRec, oldestMS int64) int64 {
	if oldestMS > 0 {
		return oldestMS
	}
	return max(rec.LastReadMS, b.seenMS.Load()) + 1
}

func (b *MetaBackend) emitCaughtUp(threadID string, fresh []Message, missedSinceMS int64) {
	if len(fresh) == 0 {
		return
	}
	b.emitBackfilled(threadID, fresh, missedSinceMS)
	if view, ok := b.store.ThreadView(threadID); ok {
		b.out.Emit(EventThreads, ThreadsEvent{Threads: []Thread{view}})
	}
}

func (b *MetaBackend) settleCatchUp(rec threadRec, gen uint64) {
	if current, ok := b.store.Thread(rec.ID); ok {
		rec = current
	}
	latest := b.store.LatestTimestamp(rec.ID)
	if latest == 0 || rec.LastActivityMS <= latest+catchUpSlackMS {
		b.catchUps.Delete(rec.ID)
		return
	}
	try := &catchUpTry{activityMS: rec.LastActivityMS}
	if previous, ok := b.catchUps.Load(rec.ID); ok && previous.(*catchUpTry).activityMS == rec.LastActivityMS {
		try.count = previous.(*catchUpTry).count + 1
	}
	b.catchUps.Store(rec.ID, try)
	if try.count >= len(catchUpRetryDelays) {
		return
	}
	life := b.lifeCtx()
	goSafe(b.log, "catch_up_retry", func() {
		if !b.sleep(life, catchUpRetryDelays[try.count]) || b.generation() != gen {
			return
		}
		if current, ok := b.catchUps.Load(rec.ID); !ok || current != any(try) {
			return
		}
		if rec, ok := b.store.Thread(rec.ID); ok {
			b.startCatchUp(rec)
		}
	})
}

func (b *MetaBackend) latestPage() func(ctx context.Context, rec threadRec) pageResult {
	if b.latestPageFn != nil {
		return b.latestPageFn
	}
	return b.fetchLatestPage
}

func (b *MetaBackend) pageBefore() func(ctx context.Context, rec threadRec, ref Message) pageResult {
	if b.pageBeforeFn != nil {
		return b.pageBeforeFn
	}
	return b.fetchPageBefore
}

func (b *MetaBackend) fillGap(ctx context.Context, rec threadRec, latest func(ctx context.Context, rec threadRec) pageResult, before func(ctx context.Context, rec threadRec, ref Message) pageResult) ([]Message, bool) {
	known := b.store.MessageIDs(rec.ID)
	floor, freezes := b.store.PinGapFloor(rec.ID)
	defer b.persistSoon()
	page := latest(ctx, rec)
	if !page.ok {
		return nil, false
	}
	top := b.store.LatestTimestamp(rec.ID)
	var walked gapCursor
	if saved, ok := b.gapCursors.Load(rec.ID); ok {
		walked = saved.(gapCursor)
	}
	stored, freshPages := len(known), 0
	for pages := 1; ; pages++ {
		if count := b.store.MessageCount(rec.ID); count > stored {
			stored = count
			freshPages++
		}
		if floor == 0 || !page.hasMore || (page.oldestMS > 0 && page.oldestMS <= floor-gapMarginMS) {
			b.store.ClearGapFloor(rec.ID, freezes)
			b.gapCursors.Delete(rec.ID)
			break
		}
		if page.oldestMS == 0 {
			break
		}
		ref := Message{ID: page.oldestID, TimestampMS: page.oldestMS}
		if ref.TimestampMS <= walked.topMS && walked.ref.TimestampMS < ref.TimestampMS {
			ref = walked.ref
		}
		b.gapCursors.Store(rec.ID, gapCursor{topMS: top, ref: ref})
		if freshPages >= catchUpFreshPages || pages >= catchUpMaxPages || !b.sleep(ctx, backfillDelay) {
			break
		}
		page = before(ctx, rec, ref)
		if !page.ok || (page.hasMore && page.oldestMS >= ref.TimestampMS) {
			if ref.TimestampMS <= floor && (page.ok || !rec.E2EE && b.connectedSince(b.currentClient()) != 0) {
				b.store.ClearGapFloor(rec.ID, freezes)
				b.gapCursors.Delete(rec.ID)
			}
			break
		}
	}
	return b.store.MessagesNotIn(rec.ID, math.MaxInt64, known), true
}

func (b *MetaBackend) runBackfill(ctx context.Context, rec threadRec, beforeMS int64, want int, gen uint64) {
	known := b.store.MessageIDs(rec.ID)
	ceiling := b.backfillCeiling(rec, beforeMS)
	found := 0
	for round := 0; round < backfillRounds && found < want; round++ {
		if round > 0 && !sleepCtx(ctx, backfillDelay) {
			break
		}
		before := b.store.MessageCount(rec.ID)
		fetch := b.olderPageFn
		if fetch == nil {
			fetch = b.fetchOlderPage
		}
		if !fetch(ctx, rec, beforeMS, want-found) {
			break
		}
		added := b.store.MessageCount(rec.ID) - before
		if added <= 0 {
			break
		}
		found += added
	}
	if b.generation() != gen {
		return
	}
	fresh := b.store.MessagesNotIn(rec.ID, ceiling, known)
	if len(fresh) == 0 {
		return
	}
	b.out.Emit(EventBackfilled, MessagesBackfilledEvent{ThreadID: rec.ID, Messages: fresh})
}

func (b *MetaBackend) backfillCeiling(rec threadRec, beforeMS int64) int64 {
	oldest, ok := b.store.OldestMessage(rec.ID)
	if ok && rec.E2EE {
		if oldest, ok = b.store.OldestEncrypted(rec.ID); !ok {
			return math.MaxInt64
		}
	}
	if ok {
		return max(beforeMS, oldest.TimestampMS+1, archiveCursor(oldest))
	}
	if beforeMS > 0 {
		return beforeMS
	}
	return math.MaxInt64
}
