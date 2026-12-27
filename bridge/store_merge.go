package main

import (
	"bytes"
	"cmp"
	"slices"
	"time"
)

const maxHiddenMessages = 500

func (s *Store) FreezeGapFloors() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gapFreezes++
	changed := false
	for id, rec := range s.threads {
		if rec.GapFloorMS == 0 && s.pinGapFloorLocked(id, rec) > 0 {
			changed = true
		}
	}
	return changed
}

func (s *Store) pinGapFloorLocked(id string, rec *threadRec) int64 {
	if rec.GapFloorMS == 0 {
		if latest := s.latestMessageLocked(id); latest != nil && latest.TimestampMS > 0 {
			rec.GapFloorMS = latest.TimestampMS
			s.gen++
		}
	}
	return rec.GapFloorMS
}

func (s *Store) PinGapFloor(threadID string) (floorMS int64, freezes uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec := s.threads[threadID]; rec != nil {
		floorMS = s.pinGapFloorLocked(threadID, rec)
	}
	return floorMS, s.gapFreezes
}

func (s *Store) ClearGapFloor(threadID string, freezes uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rec := s.threads[threadID]; rec != nil && rec.GapFloorMS != 0 && s.gapFreezes == freezes {
		rec.GapFloorMS = 0
		s.gen++
	}
}

func (s *Store) AddMessage(msg Message) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, known := s.messages[s.msgThread[msg.ID]][msg.ID]; known {
		return false
	}
	s.putLocked(msg)
	return true
}

func (s *Store) MergeMessage(msg Message, editMS int64) (Message, bool) {
	return s.UpdateMessage(msg.ID, func(m *Message) bool {
		if m.Deleted {
			return false
		}
		changed := false
		if msg.Edited && (editMS == 0 || editMS > waReadTimestamp(s.editTimes[m.ID])) {
			if !m.Edited || m.Text != msg.Text {
				m.Text, m.Mentions, m.Edited = msg.Text, msg.Mentions, true
				changed = true
			}
			if editMS > 0 {
				s.editTimes[m.ID] = editMS
			}
		}
		if len(m.Attachments) == 0 && len(msg.Attachments) > 0 {
			m.Attachments = msg.Attachments
			changed = true
		}
		return changed
	})
}

func (s *Store) ApplyEdit(messageID, text string, mentions []Mention, editMS int64) (Message, bool) {
	return s.UpdateMessage(messageID, func(m *Message) bool {
		if editMS > 0 && waReadTimestamp(editMS) < s.editTimes[messageID] {
			return false
		}
		s.editTimes[messageID] = max(s.editTimes[messageID], editMS)
		if m.Text == text && m.Edited && slices.Equal(m.Mentions, mentions) {
			return false
		}
		m.Text, m.Mentions, m.Edited = text, mentions, true
		return true
	})
}

func (s *Store) NextEditTime(messageID string) int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return max(time.Now().UnixMilli(), s.editTimes[messageID]+1)
}

func (s *Store) NewestActivity() (newest int64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, rec := range s.threads {
		newest = max(newest, rec.LastActivityMS)
	}
	for _, msgs := range s.messages {
		for _, msg := range msgs {
			newest = max(newest, msg.TimestampMS)
		}
	}
	return newest
}

func (s *Store) CompleteMedia(messageID, attachmentID string, rec mediaRec, refreshed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := mediaKey(messageID, attachmentID)
	old := s.media[key]
	switch {
	case old == nil:
		s.media[key] = &rec
	case refreshed && !bytes.Equal(old.WATransport, rec.WATransport):
		old.WATransport = rec.WATransport
	default:
		return
	}
	s.gen++
}

func (s *Store) traceReactionRemovalLocked(messageID, actorID, emoji string, timestampMS int64) {
	removals := s.reactionRemovals[messageID]
	switch {
	case emoji != "":
		delete(removals, actorID)
	case timestampMS > removals[actorID]:
		if removals == nil {
			removals = make(map[string]int64)
			s.reactionRemovals[messageID] = removals
		}
		removals[actorID] = timestampMS
		s.gen++
	}
	if len(removals) == 0 {
		delete(s.reactionRemovals, messageID)
	}
}

func (s *Store) MergeReaction(messageID, actorID, emoji string, timestampMS int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	known := max(s.reactionTimes[messageID][actorID], s.reactionRemovals[messageID][actorID])
	if known > 0 && timestampMS <= waReadTimestamp(known) {
		return false
	}
	previous := s.reactions[messageID][actorID]
	s.setReactionLocked(messageID, actorID, emoji, timestampMS)
	return previous != emoji
}

func (s *Store) HideMessage(messageID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if slices.Contains(s.hidden, messageID) {
		return
	}
	s.hidden = append(s.hidden, messageID)
	if extra := len(s.hidden) - maxHiddenMessages; extra > 0 {
		s.hidden = slices.Delete(s.hidden, 0, extra)
	}
	s.gen++
}

func (s *Store) IsHidden(messageID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Contains(s.hidden, messageID)
}

func (s *Store) OldestEncrypted(threadID string) (Message, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, msg := range s.sortedMessages(threadID) {
		if !isLSMessageID(msg.ID) {
			return *msg, true
		}
	}
	return Message{}, false
}

func (s *Store) MoveThread(from, to string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	old, ok := s.threads[from]
	if !ok {
		return false
	}
	rec := s.threads[to]
	if rec == nil {
		rec = &threadRec{ID: to}
		s.threads[to] = rec
	}
	if rec.GapFloorMS == 0 || (old.GapFloorMS > 0 && old.GapFloorMS < rec.GapFloorMS) {
		rec.GapFloorMS = old.GapFloorMS
	}
	if len(rec.Pinned) == 0 {
		rec.Pinned = old.Pinned
	}
	if old.LastReadMS > rec.LastReadMS {
		rec.LastReadMS, rec.SentReadMS = old.LastReadMS, old.SentReadMS
	}
	rec.MarkedReadMS = min(rec.MarkedReadMS, old.MarkedReadMS)
	rec.UnreadCount = max(rec.UnreadCount, old.UnreadCount)
	rec.MuteExpireMS = cmp.Or(rec.MuteExpireMS, old.MuteExpireMS)
	rec.Folder = cmp.Or(rec.Folder, old.Folder)
	rec.Name = cmp.Or(rec.Name, old.Name)
	if s.messages[to] == nil {
		s.messages[to] = make(map[string]*Message, len(s.messages[from]))
	}
	for id, msg := range s.messages[from] {
		msg.ThreadID = to
		s.messages[to][id] = msg
		s.msgThread[id] = to
	}
	for _, poll := range s.polls {
		if poll.ThreadID == from {
			poll.ThreadID = to
		}
	}
	delete(s.threads, from)
	delete(s.messages, from)
	delete(s.hasMoreBefore, from)
	s.gen++
	return true
}
