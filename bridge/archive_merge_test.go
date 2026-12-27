package main

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waArmadilloBackupCommon"
	"go.mau.fi/whatsmeow/proto/waArmadilloBackupMessage"
	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	"go.mau.fi/whatsmeow/proto/waMsgApplication"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"go.mau.fi/mautrix-meta/pkg/messagix/securehistory"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
)

func updatesOf(t *testing.T, buf *syncBuffer) int {
	t.Helper()
	return len(eventsOf(t, buf, EventMessageUpdate))
}

func TestArchiveKeepsNewerEditReactionAndTime(t *testing.T) {
	b, buf := groupBackend(t)
	at := time.Now().Add(-time.Minute).Truncate(time.Second)
	b.handleFBMessage(archiveText(archiveChat(), testPeerID, "D1", "avant", at).evt)
	b.handleFBMessage(e2eeEdit(archiveChat(), archiveChat(), waKey("D1", true, "", ""), "apres"))
	b.store.SetReaction("D1", testPeerID, "B", at.Add(30*time.Second).UnixMilli())
	item := archiveText(archiveChat(), testPeerID, "D1", "avant", at.Add(400*time.Millisecond))
	item.reactions = map[string]string{testPeerID: "A"}
	item.reactTS = map[string]int64{testPeerID: at.Add(10 * time.Second).UnixMilli()}
	updates := updatesOf(t, buf)
	b.applyArchive(testPeerID, []archiveItem{item})
	old := "premiere version"
	item.editText, item.editMS = &old, at.Add(5*time.Second).UnixMilli()
	b.applyArchive(testPeerID, []archiveItem{item})
	m, _ := b.store.FindMessage("D1")
	deco := b.store.Decorate(m)
	if m.Text != "apres" || !m.Edited || len(deco.Reactions) != 1 || deco.Reactions[0].Emoji != "B" || m.TimestampMS != at.UnixMilli() {
		t.Fatalf("an older archive must not win: text %q edited %v reactions %+v shift %d", m.Text, m.Edited, deco.Reactions, m.TimestampMS-at.UnixMilli())
	}
	if n := updatesOf(t, buf) - updates; n != 0 {
		t.Fatalf("an unchanged message must not be announced, got %d updates", n)
	}
}

func TestArchiveChangesAreAnnouncedOnce(t *testing.T) {
	b, buf := groupBackend(t)
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	b.handleFBMessage(archiveText(archiveChat(), testPeerID, "D1", "avant", at).evt)
	item := archiveText(archiveChat(), testPeerID, "D1", "avant", at.Add(300*time.Millisecond))
	text := "apres"
	item.editText, item.editMS = &text, at.Add(time.Minute).UnixMilli()
	item.reactions = map[string]string{testPeerID: "A"}
	item.reactTS = map[string]int64{testPeerID: at.Add(10 * time.Second).UnixMilli()}
	for range 2 {
		b.applyArchive(testPeerID, []archiveItem{item})
	}
	m, ok := lastUpdate(t, buf, "D1")
	if n := updatesOf(t, buf); !ok || n != 1 || m.Text != "apres" || !m.Edited || len(m.Reactions) != 1 {
		t.Fatalf("the edit and the reaction of the archive must be announced once, got %d updates, %+v", n, m)
	}
}

func TestArchiveCompletesMissingAttachments(t *testing.T) {
	b, buf := groupBackend(t)
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	b.ensureE2EEThread(archiveChat())
	b.store.PutMessage(Message{ID: "bare", ThreadID: testPeerID, SenderID: testPeerID, TimestampMS: at.UnixMilli()})
	b.store.PutMessage(Message{ID: "full", ThreadID: testPeerID, SenderID: testPeerID, TimestampMS: at.UnixMilli(), Attachments: []Attachment{{ID: "local", Kind: "image"}}})
	lat, long := 48.85, 2.35
	location := &waConsumerApplication.ConsumerApplication_Content{Content: &waConsumerApplication.ConsumerApplication_Content_LocationMessage{LocationMessage: &waConsumerApplication.ConsumerApplication_LocationMessage{
		Location: &waConsumerApplication.ConsumerApplication_Location{DegreesLatitude: &lat, DegreesLongitude: &long},
	}}}
	for _, id := range []string{"bare", "full"} {
		b.applyArchive(testPeerID, []archiveItem{{evt: &events.FBMessage{
			Info:    waTypes.MessageInfo{MessageSource: waTypes.MessageSource{Chat: archiveChat(), Sender: archiveChat()}, ID: id, Timestamp: at},
			Message: wrapConsumerContent(location),
		}}})
	}
	bare, _ := b.store.FindMessage("bare")
	full, _ := b.store.FindMessage("full")
	if len(bare.Attachments) != 1 || bare.Attachments[0].Kind != "location" || len(full.Attachments) != 1 || full.Attachments[0].ID != "local" {
		t.Fatalf("only the missing attachments must be completed: %+v %+v", bare.Attachments, full.Attachments)
	}
	if _, ok := lastUpdate(t, buf, "bare"); !ok || updatesOf(t, buf) != 1 {
		t.Fatalf("the completed message must be announced alone, got %d updates", updatesOf(t, buf))
	}
}

func TestCompletedMediaKeepsTheDownloadedFile(t *testing.T) {
	s := NewStore()
	s.CompleteMedia("m", "a", mediaRec{Kind: "image", WATransport: []byte("old")}, false)
	s.SetMediaPath("m", "a", "C:/media/a.jpg", "image/jpeg")
	s.CompleteMedia("m", "a", mediaRec{Kind: "video", WATransport: []byte("other")}, false)
	if rec, _ := s.Media("m", "a"); string(rec.WATransport) != "old" || rec.Kind != "image" {
		t.Fatalf("a known media must be kept, got %+v", rec)
	}
	s.CompleteMedia("m", "a", mediaRec{WATransport: []byte("fresh")}, true)
	if rec, _ := s.Media("m", "a"); string(rec.WATransport) != "fresh" || rec.Path != "C:/media/a.jpg" || rec.MimeType != "image/jpeg" {
		t.Fatalf("a path renewed by the archive must keep the file, got %+v", rec)
	}
}

func TestRemovedReactionStaysRemoved(t *testing.T) {
	b, buf := groupBackend(t)
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	b.handleFBMessage(archiveText(archiveChat(), testPeerID, "R1", "x", at).evt)
	b.store.SetReaction("R1", testPeerID, "A", at.Add(time.Second).UnixMilli())
	b.store.SetReaction("R1", testPeerID, "", at.Add(2*time.Second).UnixMilli())
	path := filepath.Join(t.TempDir(), "c.json")
	if err := b.store.Save(path); err != nil {
		t.Fatal(err)
	}
	if err := b.store.Load(path); err != nil {
		t.Fatal(err)
	}
	reactions := func(emoji string, ts time.Time) int {
		item := archiveText(archiveChat(), testPeerID, "R1", "x", at)
		item.reactions = map[string]string{testPeerID: emoji}
		item.reactTS = map[string]int64{testPeerID: ts.UnixMilli()}
		b.applyArchive(testPeerID, []archiveItem{item})
		m, _ := b.store.FindMessage("R1")
		return len(b.store.Decorate(m).Reactions)
	}
	if reactions("A", at.Add(time.Second)) != 0 {
		t.Fatal("a removed reaction must not come back after a restart")
	}
	if reactions("B", at.Add(5*time.Second)) != 1 {
		t.Fatal("a reaction newer than the removal must be applied")
	}
	if reactions("", at.Add(6*time.Second)) != 0 {
		t.Fatal("a removal newer than the reaction must be applied")
	}
	if n := updatesOf(t, buf); n != 2 {
		t.Fatalf("each reaction changed by the archive must be announced, got %d updates", n)
	}
}

func backupOf(t *testing.T, evt *events.FBMessage) *waArmadilloBackupMessage.BackupMessage {
	t.Helper()
	raw, err := marshalSentFBMessage(evt.Message.(*waConsumerApplication.ConsumerApplication), &waMsgApplication.MessageApplication_Metadata{})
	if err != nil {
		t.Fatal(err)
	}
	return &waArmadilloBackupMessage.BackupMessage{
		Metadata: &waArmadilloBackupCommon.Metadata{MessageID: proto.String(evt.Info.ID), SenderID: proto.String(evt.Info.Sender.User)},
		Payload:  &waArmadilloBackupMessage.BackupMessage_EncryptedTransportMessage{EncryptedTransportMessage: raw},
	}
}

func TestArchivedRevokesNeedTheirAuthor(t *testing.T) {
	b, buf := groupBackend(t)
	chat, self := archiveChat(), waTypes.NewJID(testSelf, waTypes.MessengerServer)
	at := time.Now().Add(-time.Hour)
	deleted := func(id string) bool { m, _ := b.store.FindMessage(id); return m.Deleted }
	for _, id := range []string{"K1", "K2", "K3", "K4", "K5"} {
		b.handleFBMessage(archiveText(chat, testPeerID, id, "x", at).evt)
	}
	b.applyArchive(testPeerID, []archiveItem{{evt: e2eeRevoke(chat, chat, waKey("K1", true, "", ""))}})
	forged := e2eeRevoke(chat, self, waKey("K2", false, "", ""))
	forged.Info.IsFromMe = true
	b.applyArchive(testPeerID, []archiveItem{{evt: forged}})
	if !deleted("K1") || deleted("K2") {
		t.Fatalf("only the author may revoke in the archive: %v %v", deleted("K1"), deleted("K2"))
	}
	for id, sender := range map[string]waTypes.JID{"K3": chat, "K4": self} {
		message := &securehistory.DecryptedMessage{
			Message:       &securehistory.DecryptedProtobuf{TimestampMS: at.UnixMilli(), Message: backupOf(t, archiveText(chat, testPeerID, id, "x", at).evt)},
			Supplementals: map[string]*securehistory.DecryptedProtobuf{"revoke": {TimestampMS: at.UnixMilli() + 1, Message: backupOf(t, e2eeRevoke(chat, sender, waKey(id, false, "", "")))}},
		}
		item, err := decodeArchiveMessage(chat, testSelf, message)
		if err != nil || len(item.revokes) != 1 {
			t.Fatalf("the supplemental revoke must be decoded: %+v %v", item, err)
		}
		b.applyArchive(testPeerID, []archiveItem{*item})
	}
	if !deleted("K3") || deleted("K4") {
		t.Fatalf("only the author may revoke with a supplemental: %v %v", deleted("K3"), deleted("K4"))
	}
	empty := archiveText(chat, testPeerID, "K5", "x", at)
	empty.evt.Message = nil
	b.applyArchive(testPeerID, []archiveItem{empty})
	if m, _ := b.store.FindMessage("K5"); m.Deleted || m.Text != "x" {
		t.Fatal("an unreadable archive entry is not a deletion")
	}
	if n := updatesOf(t, buf); n != 2 {
		t.Fatalf("each deletion must be announced once, got %d", n)
	}
}

func TestEmptyArchivedTransportIsNotADeletion(t *testing.T) {
	message := &securehistory.DecryptedMessage{Message: &securehistory.DecryptedProtobuf{
		TimestampMS: 1_000,
		Message: &waArmadilloBackupMessage.BackupMessage{
			Metadata: &waArmadilloBackupCommon.Metadata{MessageID: proto.String("K1"), SenderID: proto.String(testPeerID)},
			Payload:  &waArmadilloBackupMessage.BackupMessage_EncryptedTransportEvent{},
		},
	}}
	if item, err := decodeArchiveMessage(archiveChat(), testSelf, message); item != nil || err != nil {
		t.Fatalf("an empty transport event must be ignored, got %+v %v", item, err)
	}
}

func TestMessageDeletedForMeStaysAway(t *testing.T) {
	b, buf := groupBackend(t)
	at := time.Now().Add(-time.Hour)
	b.handleFBMessage(archiveText(archiveChat(), testPeerID, "X0", "x", at.Add(-time.Minute)).evt)
	b.handleFBMessage(archiveText(archiveChat(), testPeerID, "X1", "x", at).evt)
	if err := b.DeleteForMe(context.Background(), testPeerID, "X1"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "c.json")
	if err := b.store.Save(path); err != nil {
		t.Fatal(err)
	}
	if err := b.store.Load(path); err != nil {
		t.Fatal(err)
	}
	before := len(buf.Lines())
	b.applyArchive(testPeerID, []archiveItem{archiveText(archiveChat(), testPeerID, "X1", "x", at)})
	b.handleFBMessage(archiveText(archiveChat(), testPeerID, "X1", "x", at).evt)
	if _, ok := b.store.FindMessage("X1"); ok || len(buf.Lines()) != before {
		t.Fatal("a message deleted for me must not come back")
	}
	for i := range maxHiddenMessages + 10 {
		b.store.HideMessage(fmt.Sprint("h", i))
	}
	if len(b.store.hidden) != maxHiddenMessages || b.store.IsHidden("h9") || !b.store.IsHidden("h10") {
		t.Fatalf("the list must keep the last %d messages, got %d", maxHiddenMessages, len(b.store.hidden))
	}
}

func TestEveryMessageAfterTheOldestOneIsEmitted(t *testing.T) {
	b, buf, _ := newTestMetaBackend(t)
	b.store.SetSelfID(testSelf)
	at := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	b.handleFBMessage(archiveText(archiveChat(), testPeerID, "S1", "un", at.Add(-time.Minute)).evt)
	b.handleFBMessage(archiveText(archiveChat(), testSelf, "OUT", "reponse", at).evt)
	b.handleFBMessage(archiveText(archiveChat(), testPeerID, "S2", "deux", at).evt)
	b.handleFBMessage(archiveText(archiveChat(), testPeerID, "IN", "question", at.Add(-30*time.Second)).evt)
	b.handleFBMessage(archiveText(archiveChat(), testPeerID, "ANCIENT", "x", at.Add(-time.Hour)).evt)
	if got := backfilledIDs(t, buf); !slices.Equal(got, []string{"IN", "OUT", "S1", "S2"}) {
		t.Fatalf("got %v", got)
	}

	ts := at.UnixMilli()
	b.store.PutMessage(Message{ID: "mid.$a", ThreadID: "5", TimestampMS: ts - 60_000})
	b.store.PutMessage(Message{ID: "mid.$b", ThreadID: "5", TimestampMS: ts})
	b.handleTable(&table.LSTable{LSInsertMessage: []*table.LSInsertMessage{
		{ThreadKey: 5, MessageId: "mid.$c", TimestampMs: ts - 30_000, SenderId: 7},
		{ThreadKey: 5, MessageId: "mid.$d", TimestampMs: ts, SenderId: 7},
		{ThreadKey: 5, MessageId: "mid.$e", TimestampMs: ts - 90_000, SenderId: 7},
	}}, modeHistory)
	if got := backfilledIDs(t, buf); !slices.Contains(got, "mid.$c") || !slices.Contains(got, "mid.$d") || slices.Contains(got, "mid.$e") {
		t.Fatalf("got %v", got)
	}
}

func TestEmptyThreadHistoryIsEmittedWhenTheAppAskedForIt(t *testing.T) {
	at := time.Now().Add(-time.Hour)
	for _, asked := range []bool{true, false} {
		fake := &windowHistory{pageSize: historyPageSize}
		fake.items = []archiveItem{archiveText(archiveChat(), testPeerID, "first", "x", at)}
		b, buf := archiveBackend(t, fake, at)
		if asked {
			if _, err := b.Messages(context.Background(), testPeerID, 0, 10, false); err != nil {
				t.Fatal(err)
			}
		}
		readArchive(t, b, fake)
		if got := len(backfilledIDs(t, buf)) == 1; got != asked {
			t.Fatalf("asked %v: emitted %v", asked, got)
		}
	}
}

func TestArchivePagingKeepsTheMessagesOfTheSameSecond(t *testing.T) {
	sec := time.Now().Add(-time.Hour).Truncate(time.Second)
	otid := func(ms int64) string { return fmt.Sprint((sec.UnixMilli()+ms)<<22 | 42) }
	for name, known := range map[string]string{"whole second": "same2", "epoch id": otid(100)} {
		fake := &windowHistory{pageSize: historyPageSize}
		fake.items = []archiveItem{
			archiveText(archiveChat(), testPeerID, "before", "x", sec.Add(-5*time.Second)),
			archiveText(archiveChat(), testPeerID, "same1", "x", sec.Add(300*time.Millisecond)),
			archiveText(archiveChat(), testPeerID, known, "x", sec.Add(700*time.Millisecond)),
		}
		b, buf := archiveBackend(t, fake, sec)
		b.handleFBMessage(archiveText(archiveChat(), testPeerID, known, "x", sec).evt)
		rec, _ := b.store.Thread(testPeerID)
		b.runBackfill(context.Background(), rec, 0, 5, b.generation())
		if got := backfilledIDs(t, buf); !slices.Contains(got, "same1") || !slices.Contains(got, "before") {
			t.Fatalf("%s: a message of the same second was skipped: %v, cursors %v", name, got, fake.befores)
		}
	}
}

func TestArchivePagingLeavesASecondFullOfKnownMessages(t *testing.T) {
	sec := time.Now().Add(-time.Hour).Truncate(time.Second)
	fake := &windowHistory{pageSize: historyPageSize}
	fake.items = append(fake.items, archiveText(archiveChat(), testPeerID, "before", "x", sec.Add(-time.Minute)))
	for i := range 30 {
		fake.items = append(fake.items, archiveText(archiveChat(), testPeerID, fmt.Sprintf("s%02d", i), "x", sec))
	}
	b, _ := archiveBackend(t, fake, sec)
	b.applyArchive(testPeerID, fake.items[1:])
	rec, _ := b.store.Thread(testPeerID)
	b.fetchOlderHistory(context.Background(), rec, 0, 20)
	if _, ok := b.store.FindMessage("before"); !ok || len(fake.befores) != 2 {
		t.Fatalf("a page of known messages must not stop the paging, cursors %v", fake.befores)
	}
}

func TestSwitchToEncryptedKeepsTheConversation(t *testing.T) {
	b, buf, _ := newTestMetaBackend(t)
	b.store.SetSelfID(testSelf)
	at := time.Now().Add(-time.Hour)
	b.handleTable(&table.LSTable{
		LSDeleteThenInsertThread: []*table.LSDeleteThenInsertThread{{ThreadKey: testLegacyFB, ThreadType: table.ONE_TO_ONE, LastActivityTimestampMs: at.UnixMilli()}},
		LSInsertMessage:          []*table.LSInsertMessage{{ThreadKey: testLegacyFB, MessageId: "mid.$h", Text: "ancien", TimestampMs: at.UnixMilli(), SenderId: 7}},
		LSUpsertReaction:         []*table.LSUpsertReaction{{ThreadKey: testLegacyFB, MessageId: "mid.$h", ActorId: 7, Reaction: "A"}},
	}, modeHistory)
	b.store.PutMedia("mid.$h", "a", mediaRec{Kind: "image", URL: "https://example.org/a"})
	b.freezeGapFloors()
	b.ensureE2EEThread(archiveChat())
	b.store.PutMessage(Message{ID: "E1", ThreadID: testPeerID, TimestampMS: at.UnixMilli() + 60_000})
	b.handleTable(&table.LSTable{
		LSVerifyHybridThreadExists: []*table.LSVerifyHybridThreadExists{{ThreadKey: testLegacyFB, ThreadJID: testPeer, ThreadType: table.ENCRYPTED_OVER_WA_ONE_TO_ONE, LastActivityTimestampMS: at.UnixMilli()}},
	}, modeLive)
	msgs := b.store.Messages(testPeerID, 0, 10)
	if len(msgs) != 2 || msgs[0].ID != "mid.$h" || msgs[0].ThreadID != testPeerID || len(msgs[0].Reactions) != 1 {
		t.Fatalf("the messages must move to the encrypted thread, got %+v", msgs)
	}
	if m, ok := b.store.FindMessage("mid.$h"); !ok || m.ThreadID != testPeerID {
		t.Fatal("the message index must follow the move")
	}
	if _, ok := b.store.Media("mid.$h", "a"); !ok {
		t.Fatal("the media must be kept")
	}
	rec, _ := b.store.Thread(testPeerID)
	if rec.GapFloorMS != at.UnixMilli() || !rec.E2EE || b.store.HasThread(itoa(testLegacyFB)) {
		t.Fatalf("the floor must follow the messages and the old thread must go: %+v", rec)
	}
	if len(eventsOf(t, buf, EventThreadRemoved)) != 1 {
		t.Fatal("the app must still learn that the old thread is gone")
	}
}

func TestArchivePagingIgnoresTheMovedMessages(t *testing.T) {
	base := time.Now().Add(-24 * time.Hour)
	fake := &windowHistory{pageSize: historyPageSize}
	for i := range 40 {
		fake.items = append(fake.items, archiveText(archiveChat(), testPeerID, fmt.Sprintf("m%02d", i), "x", base.Add(time.Duration(i)*time.Minute)))
	}
	b, buf := archiveBackend(t, fake, base.Add(39*time.Minute))
	moved := base.Add(-time.Hour).UnixMilli()
	b.store.PutMessage(Message{ID: "mid.$old", ThreadID: testPeerID, TimestampMS: moved})
	b.applyArchive(testPeerID, fake.items[20:])
	rec, _ := b.store.Thread(testPeerID)
	b.runBackfill(context.Background(), rec, moved, 5, b.generation())
	if got := backfilledIDs(t, buf); len(got) != 20 || got[0] != "m00" {
		t.Fatalf("the archive between the moved messages and the cache must be read, got %v", got)
	}
}
