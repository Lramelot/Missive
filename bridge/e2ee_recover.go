package main

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"sync"
	"time"

	"go.mau.fi/whatsmeow/proto/waArmadilloApplication"
	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

const (
	maxPendingChanges   = 200
	maxRecoveryEntries  = 500
	archivedLiveWindow  = 2 * time.Minute
	otidTimestampOffset = 22
	unreadablePages     = 5
)

var undecryptableDelays = []time.Duration{20 * time.Second, 90 * time.Second}

func otidTimestamp(messageID string) int64 {
	otid, err := strconv.ParseInt(messageID, 10, 64)
	if err != nil {
		return 0
	}
	return otid >> otidTimestampOffset
}

func waMessageTimestamp(messageID string, at time.Time) int64 {
	ms := at.UnixMilli()
	if sent := otidTimestamp(messageID); ms%1000 == 0 && sent/1000 == ms/1000 {
		return sent
	}
	return ms
}

func waMessageReadMark(msg Message) int64 {
	if msg.TimestampMS == otidTimestamp(msg.ID) {
		return waReadTimestamp(msg.TimestampMS - msg.TimestampMS%1000)
	}
	return waReadTimestamp(msg.TimestampMS)
}

type pendingChanges struct {
	mu    sync.Mutex
	convs []fbConversion
}

func (p *pendingChanges) add(conv fbConversion) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.convs = append(p.convs, conv)
	if extra := len(p.convs) - maxPendingChanges; extra > 0 {
		p.convs = slices.Delete(p.convs, 0, extra)
	}
}

func (p *pendingChanges) take(threadID, messageID string) []fbConversion {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []fbConversion
	p.convs = slices.DeleteFunc(p.convs, func(conv fbConversion) bool {
		match := conv.threadID == threadID && (conv.editID == messageID || conv.revokeID == messageID)
		if match {
			out = append(out, conv)
		}
		return match
	})
	return out
}

func (p *pendingChanges) clear() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.convs = nil
}

func (b *MetaBackend) keepForLater(conv fbConversion, targetID string) bool {
	if _, known := b.store.MessageInThread(conv.threadID, targetID); known {
		return false
	}
	if b.store.IsHidden(targetID) {
		return true
	}
	b.log.Info().Str("message_id", targetID).Bool("revoke", conv.revokeID != "").Msg("Keeping an encrypted change until its message arrives")
	b.pending.add(conv)
	if _, known := b.store.MessageInThread(conv.threadID, targetID); known {
		b.pending.take(conv.threadID, targetID)
		return false
	}
	return true
}

func (b *MetaBackend) replayPending(msg Message) Message {
	for _, conv := range b.pending.take(msg.ThreadID, msg.ID) {
		if !b.authorizedWATarget(conv, conv.revokeID != "") {
			b.log.Warn().Str("message_id", msg.ID).Msg("Ignoring a kept encrypted change of a message the sender does not own")
			continue
		}
		var updated Message
		var ok bool
		if conv.editID != "" {
			updated, ok = b.store.ApplyEdit(conv.editID, conv.editText, conv.editMentions, conv.editMS)
		} else {
			updated, ok = b.store.MarkUnsent(conv.revokeID)
		}
		if ok {
			updated.ClientID = msg.ClientID
			msg = updated
		}
	}
	return msg
}

func (b *MetaBackend) noteArchived(msg Message) {
	now := time.Now()
	b.archivedLive.Range(func(id, at any) bool {
		if now.Sub(at.(time.Time)) > archivedLiveWindow {
			b.archivedLive.Delete(id)
		}
		return true
	})
	if isLiveTimestamp(msg.TimestampMS) && !msg.Deleted {
		b.archivedLive.Store(msg.ID, now)
	}
}

func (b *MetaBackend) takeArchived(messageID string) bool {
	at, ok := b.archivedLive.LoadAndDelete(messageID)
	return ok && time.Since(at.(time.Time)) <= archivedLiveWindow
}

type undecryptableJobs struct {
	mu      sync.Mutex
	running map[string]bool
	tries   map[string]map[string]int
}

func (u *undecryptableJobs) add(threadID, messageID string) (start bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.tries == nil {
		u.running = make(map[string]bool)
		u.tries = make(map[string]map[string]int)
	}
	if u.tries[threadID] == nil {
		u.tries[threadID] = make(map[string]int)
	}
	if _, known := u.tries[threadID][messageID]; known {
		return false
	}
	u.tries[threadID][messageID] = 0
	start = !u.running[threadID]
	u.running[threadID] = true
	return start
}

func (u *undecryptableJobs) next(threadID string, stored func(id string) bool) (try int, more bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	try = len(undecryptableDelays)
	for id, count := range u.tries[threadID] {
		if count < try && !stored(id) {
			try = count
		}
	}
	if try < len(undecryptableDelays) {
		return try, true
	}
	u.running[threadID] = false
	if len(u.tries[threadID]) > maxRecoveryEntries {
		delete(u.tries, threadID)
	}
	return 0, false
}

func (u *undecryptableJobs) tried(threadID string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for id := range u.tries[threadID] {
		u.tries[threadID][id]++
	}
}

func (u *undecryptableJobs) stop(threadID string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.running, threadID)
	delete(u.tries, threadID)
}

func (b *MetaBackend) recoverUndecryptable(info types.MessageInfo) {
	if info.ID == "" || info.Category == "peer" || (info.Chat.Server != types.MessengerServer && info.Chat.Server != types.GroupServer) {
		return
	}
	threadID := info.Chat.User
	if !b.undecryptable.add(threadID, info.ID) {
		return
	}
	life, gen := b.lifeCtx(), b.generation()
	goSafe(b.log, "recover_undecryptable", func() {
		stored := func(id string) bool {
			_, ok := b.store.FindMessage(id)
			return ok || b.store.IsHidden(id)
		}
		for {
			try, more := b.undecryptable.next(threadID, stored)
			if !more {
				return
			}
			if !b.sleep(life, undecryptableDelays[try]) || b.generation() != gen {
				b.undecryptable.stop(threadID)
				return
			}
			if _, more = b.undecryptable.next(threadID, stored); !more {
				return
			}
			b.undecryptable.tried(threadID)
			b.recoverLatestPage(life, info.Chat, gen)
		}
	})
}

func (b *MetaBackend) recoverLatestPage(ctx context.Context, chat types.JID, gen uint64) {
	key := chat.User + "|latest"
	if _, running := b.backfills.LoadOrStore(key, true); running {
		return
	}
	defer b.backfills.Delete(key)
	if !b.takeBackfillSlot(ctx) {
		return
	}
	defer b.freeBackfillSlot()
	ctx, cancel := context.WithTimeout(ctx, backfillTimeout)
	defer cancel()
	rec, _ := b.store.Thread(b.ensureE2EEThread(chat))
	known := b.store.MessageIDs(rec.ID)
	oldest, _ := b.store.OldestMessage(rec.ID)
	if page := b.latestPage()(ctx, rec); !page.ok || b.generation() != gen {
		return
	}
	b.persistSoon()
	b.emitCaughtUp(rec.ID, b.store.MessagesNotIn(rec.ID, math.MaxInt64, known), b.missedSince(rec, oldest.TimestampMS))
}

func (b *MetaBackend) noteUnreadable(info types.MessageInfo) {
	if info.ID == "" || info.Category == "peer" || info.Timestamp.IsZero() || (info.Chat.Server != types.MessengerServer && info.Chat.Server != types.GroupServer) {
		return
	}
	b.store.NoteUnreadable(b.ensureE2EEThread(info.Chat), info.ID, info.Timestamp.UnixMilli())
	b.persistSoon()
}

func (b *MetaBackend) dueUnreadable(threadID string, now time.Time) map[string]int64 {
	due := b.store.StillUnreadable(threadID)
	maps.DeleteFunc(due, func(id string, ms int64) bool {
		last, tried := b.unreadableTries.Load(id)
		return tried && now.Sub(last.(time.Time)) < max(checkInterval, now.Sub(time.UnixMilli(ms))/2)
	})
	return due
}

func (b *MetaBackend) retryUnreadable(rec threadRec) {
	if !b.historyEnrolled() || len(b.dueUnreadable(rec.ID, time.Now())) == 0 {
		return
	}
	key := rec.ID + "|unreadable"
	if _, running := b.backfills.LoadOrStore(key, true); running {
		return
	}
	gen := b.generation()
	b.runLimited(key, "retry_unreadable", func(ctx context.Context) {
		_, svc, err := b.historyClient()
		if err != nil {
			return
		}
		known := b.store.MessageIDs(rec.ID)
		oldest, _ := b.store.OldestMessage(rec.ID)
		due := b.dueUnreadable(rec.ID, time.Now())
		for pages := 0; len(due) > 0 && pages < unreadablePages; pages++ {
			if pages > 0 && !b.sleep(ctx, backfillDelay) {
				break
			}
			window, _ := b.store.OldestEncrypted(rec.ID)
			before := window.TimestampMS
			for _, ms := range due {
				before = max(before, ms)
			}
			page, _ := b.fetchHistoryPage(ctx, svc, rec, before+1000, historyPageSize)
			if b.generation() != gen {
				return
			}
			if !page.ok {
				break
			}
			for id, ms := range due {
				if _, stored := b.store.FindMessage(id); stored || ms >= page.oldestMS || !page.hasMore || ms == before || before == window.TimestampMS {
					b.unreadableTries.Store(id, time.Now())
					delete(due, id)
				}
			}
		}
		b.store.StillUnreadable(rec.ID)
		b.persistSoon()
		b.emitCaughtUp(rec.ID, b.store.MessagesNotIn(rec.ID, math.MaxInt64, known), b.missedSince(rec, oldest.TimestampMS))
	})
}

func payloadKind(evt *events.FBMessage) (kind string, technical bool) {
	switch message := evt.Message.(type) {
	case *waConsumerApplication.ConsumerApplication:
		switch payload := message.GetPayload().GetPayload().(type) {
		case *waConsumerApplication.ConsumerApplication_Payload_Signal, *waConsumerApplication.ConsumerApplication_Payload_SubProtocol:
			return fmt.Sprintf("%T", payload), true
		case *waConsumerApplication.ConsumerApplication_Payload_ApplicationData:
			return fmt.Sprintf("%T %T", payload, payload.ApplicationData.GetApplicationContent()), false
		default:
			return fmt.Sprintf("%T", payload), false
		}
	case *waArmadilloApplication.Armadillo:
		switch payload := message.GetPayload().GetPayload().(type) {
		case *waArmadilloApplication.Armadillo_Payload_Signal, *waArmadilloApplication.Armadillo_Payload_SubProtocol:
			return fmt.Sprintf("%T", payload), true
		case *waArmadilloApplication.Armadillo_Payload_ApplicationData:
			data := payload.ApplicationData.GetApplicationData()
			_, technical := data.(*waArmadilloApplication.Armadillo_ApplicationData_MetadataSync)
			return fmt.Sprintf("%T", data), technical
		default:
			return fmt.Sprintf("%T", payload), false
		}
	}
	return fmt.Sprintf("%T", evt.Message), false
}
