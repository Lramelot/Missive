package main

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types/events"

	"go.mau.fi/mautrix-meta/pkg/messagix/table"
)

func lastThreadEvent(t *testing.T, buf *syncBuffer, threadID string) Thread {
	t.Helper()
	var last Thread
	for _, raw := range eventsOf(t, buf, EventThreads) {
		var event ThreadsEvent
		if err := json.Unmarshal(raw, &event); err != nil {
			t.Fatal(err)
		}
		for _, thread := range event.Threads {
			if thread.ID == threadID {
				last = thread
			}
		}
	}
	return last
}

func checkPreview(t *testing.T, b *MetaBackend, buf *syncBuffer, threadID, snippet string, deleted bool, activity int64) {
	t.Helper()
	view, _ := b.store.ThreadView(threadID)
	for _, got := range []Thread{view, lastThreadEvent(t, buf, threadID)} {
		if got.Snippet != snippet || got.SnippetDeleted != deleted || got.LastActivityMS != activity {
			t.Fatalf("want preview %q deleted=%v, got %q deleted=%v activity %+d", snippet, deleted, got.Snippet, got.SnippetDeleted, got.LastActivityMS-activity)
		}
	}
}

func TestEncryptedEditAndRevokeRefreshThePreview(t *testing.T) {
	b, buf, _ := encryptedBackend(t, nil)
	sec := time.Now().Truncate(time.Second)
	receiveText(b, testPeerID, "m0", "premier", sec.Add(-time.Minute))
	receiveText(b, testPeerID, "m1", "avant", sec)
	edit := func(id, text string) *events.FBMessage {
		return e2eeEdit(archiveChat(), archiveChat(), waKey(id, true, "", ""), text)
	}
	b.handleFBMessage(edit("m0", "premier corrige"))
	checkPreview(t, b, buf, testPeerID, "avant", false, sec.UnixMilli())
	b.handleFBMessage(edit("m1", "apres"))
	checkPreview(t, b, buf, testPeerID, "apres", false, sec.UnixMilli())
	b.handleFBMessage(e2eeRevoke(archiveChat(), archiveChat(), waKey("m1", true, "", "")))
	checkPreview(t, b, buf, testPeerID, "", true, sec.UnixMilli())
	if _, err := b.Messages(context.Background(), testPeerID, 0, 10, false); err != nil {
		t.Fatal(err)
	}
	checkPreview(t, b, buf, testPeerID, "", true, sec.UnixMilli())
	b.handleTable(encryptedRow(sec.UnixMilli()+543, 0), modeHistory)
	checkPreview(t, b, buf, testPeerID, "", true, sec.UnixMilli()+543)
	receiveText(b, testPeerID, "m2", "suivant", sec.Add(time.Second))
	checkPreview(t, b, buf, testPeerID, "suivant", false, sec.Add(time.Second).UnixMilli())
}

func TestArchivedEditAndRevokeRefreshThePreview(t *testing.T) {
	b, buf, _ := encryptedBackend(t, nil)
	at := time.Now().Add(-10 * time.Minute)
	b.applyArchive(testPeerID, []archiveItem{archiveText(archiveChat(), testPeerID, "m1", "avant", at)})
	edited := archiveText(archiveChat(), testPeerID, "m1", "avant", at)
	text := "apres"
	edited.editText = &text
	b.applyArchive(testPeerID, []archiveItem{edited})
	checkPreview(t, b, buf, testPeerID, "apres", false, at.UnixMilli())
	b.applyArchive(testPeerID, []archiveItem{{evt: e2eeRevoke(archiveChat(), archiveChat(), waKey("m1", true, "", ""))}})
	checkPreview(t, b, buf, testPeerID, "", true, at.UnixMilli())
}

func TestMessageReceivedAlreadyUnsentHasADeletedPreview(t *testing.T) {
	b, buf, _ := encryptedBackend(t, nil)
	sec := time.Now().Truncate(time.Second)
	receiveText(b, testPeerID, "m0", "premier", sec.Add(-time.Minute))
	b.handleFBMessage(e2eeRevoke(archiveChat(), archiveChat(), waKey("m1", true, "", "")))
	receiveText(b, testPeerID, "m1", "retire", sec)
	checkPreview(t, b, buf, testPeerID, "", true, sec.UnixMilli())
	b.store.PutMessage(Message{ID: "m2", ThreadID: testPeerID, TimestampMS: sec.UnixMilli() + 1, Text: "suivant"})
	if view, _ := b.store.ThreadView(testPeerID); view.Snippet != "suivant" || view.SnippetDeleted {
		t.Fatalf("a newer stored message must win: %+v", view)
	}
	b.store.UpdateThread("5", func(rec *threadRec) { rec.Snippet, rec.LastActivityMS = "vu", sec.UnixMilli() })
	b.store.PutMessage(Message{ID: "m3", ThreadID: "5", TimestampMS: sec.UnixMilli() + 1, Deleted: true})
	if view, _ := b.store.ThreadView("5"); view.Snippet != "" || !view.SnippetDeleted {
		t.Fatalf("a newer deleted message must win: %+v", view)
	}
}

func TestChangingAnOlderMessageKeepsTheServerPreview(t *testing.T) {
	b, buf, _ := recordingBackend(t)
	now := time.Now().UnixMilli()
	for i, id := range []string{"mid.$a", "mid.$b", "mid.$c"} {
		b.store.PutMessage(Message{ID: id, ThreadID: "5", SenderID: "7", Text: id, TimestampMS: now - 9000 + int64(i)*3000})
	}
	b.store.UpdateThread("5", func(rec *threadRec) { rec.Snippet, rec.LastActivityMS = "a reagi", now })
	b.handleTable(&table.LSTable{
		LSEditMessage:   []*table.LSEditMessage{{MessageID: "mid.$a", Text: "x"}},
		LSDeleteMessage: []*table.LSDeleteMessage{{ThreadKey: 5, MessageId: "mid.$b"}},
	}, modeLive)
	checkPreview(t, b, buf, "5", "a reagi", false, now)
}

func TestDeletingForMeRestoresThePreviousPreview(t *testing.T) {
	b, buf, _ := encryptedBackend(t, nil)
	sec := time.Now().Truncate(time.Second)
	receiveText(b, testPeerID, "m0", "ancien", sec.Add(-time.Minute))
	receiveText(b, testPeerID, "m1", "premier", sec.Add(-5*time.Second))
	receiveText(b, testPeerID, "m2", "dernier", sec)
	for _, step := range []struct{ id, preview string }{{"m0", "dernier"}, {"m2", "premier"}, {"m1", ""}} {
		if err := b.DeleteForMe(context.Background(), testPeerID, step.id); err != nil {
			t.Fatal(err)
		}
		if _, err := b.Messages(context.Background(), testPeerID, 0, 10, false); err != nil {
			t.Fatal(err)
		}
		checkPreview(t, b, buf, testPeerID, step.preview, false, sec.UnixMilli())
	}
}

func TestFacebookChangesRefreshThePreview(t *testing.T) {
	b, buf, _ := recordingBackend(t)
	now := time.Now().UnixMilli()
	insert := func(id, text string, ts int64) {
		b.handleTable(&table.LSTable{LSInsertMessage: []*table.LSInsertMessage{{ThreadKey: 5, MessageId: id, TimestampMs: ts, SenderId: 999, Text: text}}}, modeLive)
	}
	insert("mid.$a", "un", now-3000)
	insert("mid.$b", "deux", now-2000)
	b.handleTable(&table.LSTable{LSEditMessage: []*table.LSEditMessage{{MessageID: "mid.$b", Text: "deux bis"}}}, modeLive)
	checkPreview(t, b, buf, "5", "deux bis", false, now-2000)
	if err := b.EditMessage(context.Background(), "5", "mid.$b", "deux ter"); err != nil {
		t.Fatal(err)
	}
	checkPreview(t, b, buf, "5", "deux ter", false, now-2000)
	b.handleTable(&table.LSTable{LSDeleteMessage: []*table.LSDeleteMessage{{ThreadKey: 5, MessageId: "mid.$b"}}}, modeLive)
	checkPreview(t, b, buf, "5", "un", false, now-2000)
	b.handleTable(&table.LSTable{LSDeleteThenInsertMessage: []*table.LSDeleteThenInsertMessage{{ThreadKey: 5, MessageId: "mid.$a", IsUnsent: true}}}, modeLive)
	checkPreview(t, b, buf, "5", "", true, now-2000)
	row := func(activity int64, text string) *table.LSTable {
		return &table.LSTable{LSUpdateOrInsertThread: []*table.LSUpdateOrInsertThread{{ThreadKey: 5, ThreadType: table.ONE_TO_ONE, LastActivityTimestampMs: activity, Snippet: text}}}
	}
	b.handleTable(row(now-2000, "texte du serveur"), modeLive)
	checkPreview(t, b, buf, "5", "", true, now-2000)
	b.handleTable(&table.LSTable{LSUpdateThreadSnippet: []*table.LSUpdateThreadSnippet{{ThreadKey: 5, Snippet: "texte du serveur"}}}, modeLive)
	checkPreview(t, b, buf, "5", "", true, now-2000)
	b.handleTable(row(now, "plus recent"), modeLive)
	checkPreview(t, b, buf, "5", "plus recent", false, now)
	insert("mid.$c", "trois", now+10)
	if err := b.Unsend(context.Background(), "5", "mid.$c"); err != nil {
		t.Fatal(err)
	}
	checkPreview(t, b, buf, "5", "", true, now+10)
}
