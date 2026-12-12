package main

import (
	"context"
	"math"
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
		select {
		case b.backfillSem <- struct{}{}:
		case <-life.Done():
			return
		}
		defer func() { <-b.backfillSem }()
		ctx, cancel := context.WithTimeout(life, backfillTimeout)
		defer cancel()
		job(ctx)
	})
}

const (
	catchUpSlackMS      = 2000
	staleCatchUpDelay   = 8 * time.Second
	staleCatchUpThreads = 10
	catchUpGapPages     = 10
	catchUpGapMinFresh  = 10
)

func (b *MetaBackend) catchUpStaleThreads() {
	for _, view := range b.store.ListThreads(staleCatchUpThreads) {
		if rec, ok := b.store.Thread(view.ID); ok && b.needsCatchUp(rec) {
			b.startCatchUp(rec)
		}
	}
}

func (b *MetaBackend) needsCatchUp(rec threadRec) bool {
	latest := b.store.LatestTimestamp(rec.ID)
	if latest == 0 || rec.LastActivityMS <= latest+catchUpSlackMS {
		return false
	}
	if done, ok := b.catchUps.Load(rec.ID); ok && done.(int64) >= rec.LastActivityMS {
		return false
	}
	return true
}

func (b *MetaBackend) startCatchUp(rec threadRec) {
	key := rec.ID + "|latest"
	if _, running := b.backfills.LoadOrStore(key, true); running {
		return
	}
	gen := b.generation()
	b.runLimited(key, "catch_up", func(ctx context.Context) {
		b.runCatchUp(ctx, rec, gen)
	})
}

func (b *MetaBackend) runCatchUp(ctx context.Context, rec threadRec, gen uint64) {
	known := b.store.MessageIDs(rec.ID)
	latestKnown := b.store.LatestTimestamp(rec.ID)
	fetch := b.latestPageFn
	if fetch == nil {
		fetch = b.fetchLatestPage
	}
	if !fetch(ctx, rec) || b.generation() != gen {
		return
	}
	b.catchUps.Store(rec.ID, rec.LastActivityMS)
	fresh := b.fillCatchUpGap(ctx, rec, known, latestKnown, b.pageBefore())
	if len(fresh) == 0 || b.generation() != gen {
		return
	}
	b.out.Emit(EventBackfilled, MessagesBackfilledEvent{ThreadID: rec.ID, Messages: fresh})
	if view, ok := b.store.ThreadView(rec.ID); ok {
		b.out.Emit(EventThreads, ThreadsEvent{Threads: []Thread{view}})
	}
}

func (b *MetaBackend) pageBefore() func(ctx context.Context, rec threadRec, ref Message) bool {
	if b.pageBeforeFn != nil {
		return b.pageBeforeFn
	}
	return b.fetchPageBefore
}

func (b *MetaBackend) fillCatchUpGap(ctx context.Context, rec threadRec, known map[string]bool, latestKnown int64, fetch func(ctx context.Context, rec threadRec, ref Message) bool) []Message {
	fresh := b.store.MessagesNotIn(rec.ID, math.MaxInt64, known)
	if latestKnown == 0 {
		return fresh
	}
	added := len(fresh)
	for page := 0; page < catchUpGapPages && added >= catchUpGapMinFresh; page++ {
		oldest := fresh[0]
		if oldest.TimestampMS <= latestKnown || !sleepCtx(ctx, backfillDelay) {
			break
		}
		if !fetch(ctx, rec, oldest) {
			break
		}
		next := b.store.MessagesNotIn(rec.ID, math.MaxInt64, known)
		added = len(next) - len(fresh)
		fresh = next
	}
	return fresh
}

func (b *MetaBackend) runBackfill(ctx context.Context, rec threadRec, beforeMS int64, want int, gen uint64) {
	known := b.store.MessageIDs(rec.ID)
	ceiling := beforeMS
	if ceiling == 0 {
		ceiling = math.MaxInt64
		if oldest, ok := b.store.OldestMessage(rec.ID); ok {
			ceiling = oldest.TimestampMS + 1
		}
	}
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
