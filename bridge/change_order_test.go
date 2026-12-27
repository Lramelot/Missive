package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waConsumerApplication"

	"go.mau.fi/mautrix-meta/pkg/messagix/table"
)

func TestOlderEditNeverReplacesANewerOne(t *testing.T) {
	at := time.Now().Add(-time.Minute).Truncate(time.Second)
	last := "edition 2"
	item := archiveText(archiveChat(), testPeerID, "D1", "original", at)
	item.editText, item.editMS = &last, at.Add(20*time.Second).UnixMilli()
	edit := e2eeEdit(archiveChat(), archiveChat(), waKey("D1", true, "", ""), "edition 1")
	edit.Info.Timestamp = at.Add(5 * time.Second)
	for name, archiveFirst := range map[string]bool{"kept edit": false, "late edit": true} {
		b, _ := groupBackend(t)
		b.ensureE2EEThread(archiveChat())
		if archiveFirst {
			b.applyArchive(testPeerID, []archiveItem{item})
			b.handleFBMessage(edit)
		} else {
			b.handleFBMessage(edit)
			b.applyArchive(testPeerID, []archiveItem{item})
		}
		if m, _ := b.store.FindMessage("D1"); m.Text != last {
			t.Errorf("%s: got %q", name, m.Text)
		}
	}
}

func TestLocalEditAlwaysApplies(t *testing.T) {
	b, _, _ := encryptedBackend(t, nil)
	b.waSendFn = func(context.Context, threadRec, *waConsumerApplication.ConsumerApplication) error { return nil }
	now := time.Now()
	receiveText(b, testSelf, "W1", "un", now)
	ahead := now.Add(time.Hour).UnixMilli()
	b.store.ApplyEdit("W1", "deux", nil, ahead)
	if err := b.EditMessage(context.Background(), testPeerID, "W1", "trois"); err != nil {
		t.Fatal(err)
	}
	if m, _ := b.store.FindMessage("W1"); m.Text != "trois" {
		t.Fatalf("my own edit must win over a clock that runs ahead, got %q", m.Text)
	}
	if m, _ := b.store.MergeMessage(Message{ID: "W1", Text: "deux", Edited: true}, ahead); m.Text != "trois" {
		t.Fatalf("the archive must not bring the previous edit back, got %q", m.Text)
	}
}

func TestSameSecondOfTheSocketWins(t *testing.T) {
	s := NewStore()
	s.PutMessage(Message{ID: "m", ThreadID: "5", Text: "a", TimestampMS: 1})
	s.SetReaction("m", "7", "B", 10_000)
	s.ApplyEdit("m", "socket", nil, 10_000)
	if s.MergeReaction("m", "7", "A", 10_400) {
		t.Fatal("reaction of the same second replaced")
	}
	if m, _ := s.MergeMessage(Message{ID: "m", Text: "archive", Edited: true}, 10_400); m.Text != "socket" {
		t.Fatal("edit of the same second replaced")
	}
	s.MergeMessage(Message{ID: "m", Text: "archive", Edited: true}, 20_400)
	if m, _ := s.ApplyEdit("m", "socket 2", nil, 20_000); m.Text != "socket 2" {
		t.Fatal("the socket only knows the second of an edit, it must win over the archive")
	}
}

func TestEditTimesSurviveARestart(t *testing.T) {
	s := NewStore()
	s.PutMessage(Message{ID: "m", ThreadID: "5", Text: "a", TimestampMS: 1})
	s.ApplyEdit("m", "recent", nil, 50_000)
	path := filepath.Join(t.TempDir(), "c.json")
	if err := s.Save(path); err != nil {
		t.Fatal(err)
	}
	disk := NewStore()
	if err := disk.Load(path); err != nil {
		t.Fatal(err)
	}
	if m, _ := disk.MergeMessage(Message{ID: "m", Text: "ancienne", Edited: true}, 20_000); m.Text != "recent" {
		t.Fatalf("got %q", m.Text)
	}
}

func TestArchivedEditLeavesAnUnsentMessage(t *testing.T) {
	s := NewStore()
	s.PutMessage(Message{ID: "m", ThreadID: "5", Text: "a", TimestampMS: 1})
	s.MarkUnsent("m")
	if _, changed := s.MergeMessage(Message{ID: "m", Text: "b", Edited: true}, 20_000); changed {
		t.Fatal("an unsent message was changed")
	}
}

func TestMovedFloorKeepsTheOldest(t *testing.T) {
	s := NewStore()
	s.UpdateThread("1", func(rec *threadRec) { rec.GapFloorMS = 1_000 })
	s.UpdateThread("2", func(rec *threadRec) { rec.GapFloorMS = 5_000 })
	s.MoveThread("1", "2")
	if rec, _ := s.Thread("2"); rec.GapFloorMS != 1_000 {
		t.Fatalf("got %d", rec.GapFloorMS)
	}
}

func TestSwitchToEncryptedKeepsTheReadState(t *testing.T) {
	at := time.Now().Add(-time.Hour).UnixMilli()
	facebook := func(read int64) *table.LSTable {
		return &table.LSTable{
			LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{{
				ThreadKey: testLegacyFB, ThreadType: table.ONE_TO_ONE, ThreadName: "Camille",
				LastActivityTimestampMs: at, LastReadWatermarkTimestampMs: read, MuteExpireTimeMs: -1, FolderName: "archived",
			}},
			LSInsertMessage: []*table.LSInsertMessage{
				{ThreadKey: testLegacyFB, MessageId: "mid.$1", Text: "a", TimestampMs: at - 3000, SenderId: 7},
				{ThreadKey: testLegacyFB, MessageId: "mid.$2", Text: "b", TimestampMs: at - 2000, SenderId: 7},
				{ThreadKey: testLegacyFB, MessageId: "mid.$3", Text: "c", TimestampMs: at, SenderId: 7},
			},
		}
	}
	for name, c := range map[string]struct {
		read, hybrid int64
		unread       int
	}{
		"no server mark":    {at, 0, 0},
		"late server mark":  {at, at - 600_000, 0},
		"one unread":        {at - 2000, 0, 1},
		"newer server mark": {at - 2000, at, 0},
	} {
		b, _, _ := loggedInBackend(t)
		b.handleTable(facebook(c.read), modeHistory)
		b.handleTable(hybridRow(at, c.hybrid), modeLive)
		rec := peerRec(b)
		if rec.UnreadCount != c.unread || rec.LastReadMS != max(c.read, c.hybrid) {
			t.Errorf("%s: %d unread, want %d; read %+d", name, rec.UnreadCount, c.unread, rec.LastReadMS-at)
		}
		if rec.MuteExpireMS != -1 || rec.Folder != FolderArchived || rec.Name != "Camille" {
			t.Errorf("%s: mute %d folder %q name %q", name, rec.MuteExpireMS, rec.Folder, rec.Name)
		}
	}
	s := NewStore()
	s.UpdateThread("1", func(rec *threadRec) {
		rec.LastReadMS, rec.SentReadMS, rec.MarkedReadMS, rec.MuteExpireMS, rec.Folder, rec.Name, rec.UnreadCount = 5_000, 5_000, 1_000, -1, FolderArchived, "ancien", 3
	})
	s.UpdateThread("2", func(rec *threadRec) {
		rec.LastReadMS, rec.MarkedReadMS, rec.MuteExpireMS, rec.Folder, rec.Name = 9_000, 8_000, 7_000, FolderInbox, "nouveau"
	})
	s.MoveThread("1", "2")
	if rec, _ := s.Thread("2"); rec.UnreadCount != 3 || rec.LastReadMS != 9_000 || rec.SentReadMS != 0 || rec.MarkedReadMS != 1_000 || rec.MuteExpireMS != 7_000 || rec.Folder != FolderInbox || rec.Name != "nouveau" {
		t.Errorf("the encrypted thread must keep its own settings: %+v", rec)
	}
}

func TestMessagesBeforeMyAnswerAreRead(t *testing.T) {
	base := time.Now().Add(-time.Hour).Truncate(time.Second).UnixMilli()
	for name, c := range map[string]struct {
		read int64
		want int
	}{"read mark": {base, 1}, "no read mark": {0, 0}} {
		b, _, _ := encryptedBackend(t, nil)
		putIncoming(b, testPeerID, "in1", testPeerID, base+1000)
		b.store.PutMessage(Message{ID: "out", ThreadID: testPeerID, SenderID: testSelf, IsOutgoing: true, TimestampMS: base + 2000})
		putIncoming(b, testPeerID, "in2", testPeerID, base+60_000)
		b.store.UpdateThread(testPeerID, func(rec *threadRec) { rec.LastReadMS, rec.LastActivityMS = c.read, base+60_000 })
		b.store.UpdateThread(testPeerID, func(rec *threadRec) { b.store.recountUnreadLocked(rec, false) })
		if got := peerRec(b).UnreadCount; got != c.want {
			t.Errorf("%s: unread %d, want %d", name, got, c.want)
		}
	}
}

func TestDeletingAnOldMessageKeepsANewerServerPreview(t *testing.T) {
	s := NewStore()
	s.PutMessage(Message{ID: "a", ThreadID: "5", Text: "a", TimestampMS: 1_000})
	s.PutMessage(Message{ID: "b", ThreadID: "5", Text: "b", TimestampMS: 5_000})
	s.UpdateThread("5", func(rec *threadRec) { rec.Snippet, rec.SnippetMS, rec.LastActivityMS = "serveur", 9_000, 9_000 })
	s.RemoveMessage("b")
	if rec, _ := s.Thread("5"); rec.Snippet != "serveur" {
		t.Fatalf("got %q", rec.Snippet)
	}
}

func TestOldFacebookRowKeepsADeletedPreview(t *testing.T) {
	b, _, _ := encryptedBackend(t, nil)
	b.handleTable(hybridRow(0, 0), modeHistory)
	at := time.Now().Truncate(time.Second)
	receiveText(b, testPeerID, "m1", "x", at)
	b.handleFBMessage(e2eeRevoke(archiveChat(), archiveChat(), waKey("m1", true, "", "")))
	b.handleTable(&table.LSTable{LSUpdateOrInsertThread: []*table.LSUpdateOrInsertThread{{
		ThreadKey: testLegacyFB, ThreadType: table.ONE_TO_ONE, LastActivityTimestampMs: at.Add(time.Minute).UnixMilli(), Snippet: "ancien fil",
	}}}, modeLive)
	if rec := peerRec(b); !rec.SnippetDeleted || rec.Snippet != "" {
		t.Fatalf("a row of the old Facebook thread must not change the preview: %q deleted %v", rec.Snippet, rec.SnippetDeleted)
	}
}

func TestOpeningAThreadRepairsADeletedPreview(t *testing.T) {
	b, buf, _ := recordingBackend(t)
	b.store.PutMessage(Message{ID: "m", ThreadID: "5", TimestampMS: 1_000, Deleted: true})
	b.store.UpdateThread("5", func(rec *threadRec) { rec.LastActivityMS = 9_000 })
	if _, err := b.Messages(context.Background(), "5", 0, 10, false); err != nil {
		t.Fatal(err)
	}
	if rec, _ := b.store.Thread("5"); !rec.SnippetDeleted || !lastThreadEvent(t, buf, "5").SnippetDeleted {
		t.Fatal("a deleted last message must reach the preview")
	}
}

func TestOlderReadKeepsTheNewerPendingMark(t *testing.T) {
	b, _, _ := encryptedBackend(t, func(rec *threadRec) { rec.PendingReadMS = 9_000 })
	b.clearPendingRead(testPeerID, 5_000)
	if !b.readPending(testPeerID) {
		t.Fatal("a newer mark was dropped")
	}
}

func TestActivityDuringTheReadStaysUnread(t *testing.T) {
	s := NewStore()
	s.UpdateThread("5", func(rec *threadRec) { rec.LastActivityMS, rec.UnreadCount = 9_000, 1 })
	s.MarkThreadRead("5", 5_000)
	if rec, _ := s.Thread("5"); rec.UnreadCount != 1 {
		t.Fatalf("got %d", rec.UnreadCount)
	}
}
