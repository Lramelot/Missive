package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waArmadilloApplication"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
)

func TestIncomingMessageReopensAnArchivedThread(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	cases := []struct {
		name, folder, sender string
		activity, at         time.Time
		want                 string
	}{
		{"live", FolderArchived, testPeerID, now.Add(-time.Hour), now, FolderInbox},
		{"offline", FolderArchived, testPeerID, now.Add(-time.Hour), now.Add(-30 * time.Minute), FolderInbox},
		{"older than the activity", FolderArchived, testPeerID, now.Add(-10 * time.Minute), now.Add(-30 * time.Minute), FolderArchived},
		{"mine", FolderArchived, testSelf, now.Add(-time.Hour), now, FolderArchived},
		{"request", FolderRequests, testPeerID, now.Add(-time.Hour), now, FolderRequests},
		{"spam", FolderSpam, testPeerID, now.Add(-time.Hour), now, FolderSpam},
	}
	for _, c := range cases {
		b, _, _ := encryptedBackend(t, func(rec *threadRec) { rec.Folder, rec.LastActivityMS = c.folder, c.activity.UnixMilli() })
		receiveText(b, c.sender, "m1", "coucou", c.at)
		if folder := peerRec(b).Folder; folder != c.want {
			t.Errorf("%s: got %q", c.name, folder)
		}
	}
	b, _, _ := encryptedBackend(t, func(rec *threadRec) { rec.Folder = FolderArchived })
	b.applyArchive(testPeerID, []archiveItem{archiveText(archiveChat(), testPeerID, "m1", "x", now.Add(-time.Hour))})
	if folder := peerRec(b).Folder; folder != FolderArchived {
		t.Errorf("history of a thread without known activity must not reopen it, got %q", folder)
	}
}

func TestEncryptedMessageConvertsAFacebookThread(t *testing.T) {
	b, _, _ := loggedInBackend(t)
	b.store.UpdateThread(testPeerID, func(rec *threadRec) {
		rec.ThreadType, rec.Name, rec.Folder = int64(table.ONE_TO_ONE), "Camille", FolderArchived
	})
	b.store.UpdateThread("66", func(rec *threadRec) { rec.ThreadType, rec.IsGroup = int64(table.GROUP_THREAD), true })
	b.ensureE2EEThread(archiveChat())
	b.ensureE2EEThread(waTypes.NewJID("66", waTypes.GroupServer))
	if rec := peerRec(b); !rec.E2EE || rec.ThreadType != 15 || rec.PeerID != testPeerID || rec.IsGroup || rec.Name != "Camille" || rec.Folder != FolderArchived {
		t.Fatalf("the thread must become encrypted and keep its name and folder: %+v", rec)
	}
	if rec, _ := b.store.Thread("66"); !rec.E2EE || rec.ThreadType != 16 || !rec.IsGroup {
		t.Fatalf("the group must become encrypted: %+v", rec)
	}
}

func TestUnknownEncryptedThreadsAskForTheListOnce(t *testing.T) {
	b, client, _ := liveBackend(t)
	waits, release := make(chan time.Duration, 10), make(chan struct{})
	b.stubSleep(func(ctx context.Context, d time.Duration) bool {
		if d == persistDelay {
			return ctx.Err() == nil
		}
		waits <- d
		<-release
		return ctx.Err() == nil
	})
	synced := make(chan bool, 10)
	b.threadListFn = func(ctx context.Context, got *messagix.Client) error {
		synced <- got == client
		return nil
	}
	unknown := func(id string) { b.ensureE2EEThread(waTypes.NewJID(id, waTypes.MessengerServer)) }
	b.store.UpdateThread("74", func(rec *threadRec) {})
	unknown("74")
	if b.threadListAsked.Load() {
		t.Fatal("a known thread must not ask for the list")
	}
	unknown("71")
	unknown("72")
	unknown("71")
	if wait := nextWait(t, waits); wait != threadListDelay {
		t.Fatalf("the first list must be asked quickly, got %v", wait)
	}
	release <- struct{}{}
	if !<-synced {
		t.Fatal("the live client must be used")
	}
	unknown("71")
	unknown("73")
	if wait := nextWait(t, waits); wait <= 50*time.Second || wait > threadListInterval {
		t.Fatalf("the next list must wait for a minute, got %v", wait)
	}
	release <- struct{}{}
	<-synced
	if len(waits) != 0 || len(synced) != 0 {
		t.Fatal("known threads must not ask for the list")
	}
}

func TestDeletingTheOldKeyKeepsTheEncryptedThread(t *testing.T) {
	hybrid := []*table.LSVerifyHybridThreadExists{{ThreadKey: testLegacyFB, ThreadJID: testPeer, ThreadType: table.ENCRYPTED_OVER_WA_ONE_TO_ONE}}
	mapping := []*table.LSUpdateThreadAuthorityAndMappingWithOTIDFromJID{{ThreadKey: testLegacyFB, ThreadJID: testPeer}}
	cases := []struct {
		name string
		tbl  *table.LSTable
		kept bool
	}{
		{"delete then hybrid", &table.LSTable{LSVerifyHybridThreadExists: hybrid, LSDeleteThread: []*table.LSDeleteThread{{ThreadKey: testLegacyFB}}}, true},
		{"delete the old key", &table.LSTable{LSDeleteThread: []*table.LSDeleteThread{{ThreadKey: testLegacyFB}}}, true},
		{"request on the old key", &table.LSTable{LSDeleteMessageRequest: []*table.LSDeleteMessageRequest{{ThreadKey: testLegacyFB}}}, true},
		{"delete the active thread", &table.LSTable{LSVerifyHybridThreadExists: hybrid, LSDeleteThread: []*table.LSDeleteThread{{ThreadKey: testPeer}}}, true},
		{"delete the mapped thread", &table.LSTable{LSUpdateThreadAuthorityAndMappingWithOTIDFromJID: mapping, LSDeletePartialThread: []*table.LSDeletePartialThread{{ThreadKey: testLegacyFB}}}, true},
		{"delete the thread", &table.LSTable{LSDeleteThread: []*table.LSDeleteThread{{ThreadKey: testPeer}}}, false},
		{"delete for me", &table.LSTable{LSDeletePartialThread: []*table.LSDeletePartialThread{{ThreadKey: testLegacyFB}}}, false},
	}
	for _, c := range cases {
		b, _, _ := loggedInBackend(t)
		b.handleTable(&table.LSTable{LSVerifyHybridThreadExists: hybrid}, modeHistory)
		receiveText(b, testPeerID, "m1", "coucou", time.Now())
		b.handleTable(c.tbl, modeLive)
		if kept := b.store.HasThread(testPeerID) && b.store.MessageCount(testPeerID) == 1; kept != c.kept {
			t.Errorf("%s: kept=%v", c.name, kept)
		}
	}
}

func metadataSync(sender, chatID string, action *waArmadilloApplication.Armadillo_ApplicationData_MetadataSyncAction_SyncChatAction) *events.FBMessage {
	evt := archiveText(archiveChat(), sender, "sync", "", time.Now()).evt
	action.ChatID = proto.String(chatID)
	evt.Message = &waArmadilloApplication.Armadillo{Payload: &waArmadilloApplication.Armadillo_Payload{Payload: &waArmadilloApplication.Armadillo_Payload_ApplicationData{ApplicationData: &waArmadilloApplication.Armadillo_ApplicationData{
		ApplicationData: &waArmadilloApplication.Armadillo_ApplicationData_MetadataSync{MetadataSync: &waArmadilloApplication.Armadillo_ApplicationData_MetadataSyncNotification{
			Actions: []*waArmadilloApplication.Armadillo_ApplicationData_MetadataSyncAction{{
				ActionType: &waArmadilloApplication.Armadillo_ApplicationData_MetadataSyncAction_ChatAction{ChatAction: action},
			}},
		}},
	}}}}
	return evt
}

func TestEncryptedChatDeleteIsApplied(t *testing.T) {
	remove := func() *waArmadilloApplication.Armadillo_ApplicationData_MetadataSyncAction_SyncChatAction {
		return &waArmadilloApplication.Armadillo_ApplicationData_MetadataSyncAction_SyncChatAction{
			Action: &waArmadilloApplication.Armadillo_ApplicationData_MetadataSyncAction_SyncChatAction_ChatDelete{ChatDelete: &waArmadilloApplication.Armadillo_ApplicationData_MetadataSyncAction_SyncChatAction_ActionChatDelete{}},
		}
	}
	b, buf, _ := encryptedBackend(t, nil)
	logs := &syncBuffer{}
	b.log = capturingLog(logs)
	b.handleFBMessage(metadataSync(testPeerID, testPeerID, remove()))
	b.handleFBMessage(metadataSync(testSelf, testPeerID, &waArmadilloApplication.Armadillo_ApplicationData_MetadataSyncAction_SyncChatAction{
		Action: &waArmadilloApplication.Armadillo_ApplicationData_MetadataSyncAction_SyncChatAction_ChatArchive{ChatArchive: &waArmadilloApplication.Armadillo_ApplicationData_MetadataSyncAction_SyncChatAction_ActionChatArchive{}},
	}))
	if !b.store.HasThread(testPeerID) || peerRec(b).Folder != "" {
		t.Fatal("only my own delete may change the thread")
	}
	if out := strings.Join(logs.Lines(), "\n"); !strings.Contains(out, "SyncChatAction_ChatArchive") || strings.Contains(out, testPeerID) {
		t.Fatalf("the other actions are logged by type only: %s", out)
	}
	for _, chatID := range []string{archiveChat().String(), testPeerID, "@", ""} {
		b.handleFBMessage(metadataSync(testSelf, chatID, remove()))
	}
	if b.store.HasThread(testPeerID) || len(eventsOf(t, buf, EventThreadRemoved)) != 1 {
		t.Fatal("my delete must remove the thread once, without creating it again")
	}
}
