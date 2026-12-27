package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func TestEncryptedMessageTime(t *testing.T) {
	sec := time.Now().Truncate(time.Second)
	epochID := func(at time.Time) string { return fmt.Sprint(at.UnixMilli()<<22 | 42) }
	for name, c := range map[string]struct {
		id   string
		at   time.Time
		want time.Time
	}{
		"same second":        {epochID(sec.Add(700 * time.Millisecond)), sec, sec.Add(700 * time.Millisecond)},
		"another second":     {epochID(sec.Add(-time.Second)), sec, sec},
		"not a number":       {"3EB0ABCDEF", sec, sec},
		"already in archive": {epochID(sec.Add(700 * time.Millisecond)), sec.Add(200 * time.Millisecond), sec.Add(200 * time.Millisecond)},
	} {
		b, _ := groupBackend(t)
		b.handleFBMessage(archiveText(archiveChat(), testPeerID, c.id, "x", c.at).evt)
		if m, _ := b.store.FindMessage(c.id); m.TimestampMS != c.want.UnixMilli() {
			t.Errorf("%s: got %d want %d", name, m.TimestampMS, c.want.UnixMilli())
		}
	}
}

func TestReplyOfTheSameSecondFollowsTheQuestion(t *testing.T) {
	b, _ := groupBackend(t)
	sec := time.Now().Truncate(time.Second)
	id := func(ms int64) string { return fmt.Sprint((sec.UnixMilli()+ms)<<22 | 42) }
	b.handleFBMessage(archiveText(archiveChat(), testSelf, id(100), "question", sec).evt)
	b.store.UpdateThread(testPeerID, func(rec *threadRec) { rec.LastReadMS = sec.UnixMilli() + 100 })
	b.handleFBMessage(archiveText(archiveChat(), testPeerID, id(600), "reponse", sec).evt)
	msgs := b.store.Messages(testPeerID, 0, 10)
	view, _ := b.store.ThreadView(testPeerID)
	if msgs[len(msgs)-1].Text != "reponse" || view.UnreadCount != 1 || view.Snippet != "reponse" {
		t.Fatalf("last %q, unread %d, snippet %q", msgs[len(msgs)-1].Text, view.UnreadCount, view.Snippet)
	}
	b.handleWAReceipt(&events.Receipt{MessageSource: waTypes.MessageSource{Chat: archiveChat(), Sender: waTypes.NewJID(testSelf, waTypes.MessengerServer)}, MessageIDs: []string{id(600)}, Timestamp: sec, Type: waTypes.ReceiptTypeReadSelf})
	if rec, _ := b.store.Thread(testPeerID); rec.UnreadCount != 0 || rec.LastReadMS != sec.UnixMilli()+600 {
		t.Fatalf("a receipt of the same second must cover its message, got %d unread, read up to +%d", rec.UnreadCount, rec.LastReadMS-sec.UnixMilli())
	}
	b.store.UpdateThread(testPeerID, func(rec *threadRec) { rec.LastReadMS, rec.UnreadCount = 0, 1 })
	b.handleWAReceipt(&events.Receipt{MessageSource: waTypes.MessageSource{Chat: archiveChat(), Sender: waTypes.NewJID(testSelf, waTypes.MessengerServer)}, Timestamp: sec, Type: waTypes.ReceiptTypeReadSelf})
	if view, _ = b.store.ThreadView(testPeerID); view.UnreadCount != 0 {
		t.Fatal("the read comparison must keep its margin of one second")
	}
	msg, _ := b.store.FindMessage(id(600))
	if got := waMessageReadMark(msg); got != sec.UnixMilli()+999 {
		t.Fatalf("the read mark must cover the whole second, got +%d", got-sec.UnixMilli())
	}
}

func TestEditAndRevokeWaitForTheirMessage(t *testing.T) {
	b, buf := groupBackend(t)
	logs := &syncBuffer{}
	b.log = capturingLog(logs)
	chat, self := archiveChat(), waTypes.NewJID(testSelf, waTypes.MessengerServer)
	b.ensureE2EEThread(chat)
	b.handleFBMessage(e2eeEdit(chat, chat, waKey("LIVE", true, "", ""), "apres"))
	b.handleFBMessage(e2eeEdit(chat, chat, waKey("ARCHIVED", true, "", ""), "corrige"))
	b.handleFBMessage(e2eeEdit(chat, self, waKey("FORGED", true, "", ""), "faux"))
	b.handleFBMessage(e2eeRevoke(chat, chat, waKey("GONE", true, "", "")))
	b.handleFBMessage(archiveText(chat, testPeerID, "LIVE", "avant", time.Now()).evt)
	b.handleFBMessage(archiveText(chat, testPeerID, "FORGED", "vrai", time.Now()).evt)
	b.handleFBMessage(archiveText(chat, testPeerID, "GONE", "secret", time.Now()).evt)
	b.applyArchive(testPeerID, []archiveItem{archiveText(chat, testPeerID, "ARCHIVED", "avant", time.Now().Add(-time.Hour))})
	text := func(id string) string { m, _ := b.store.FindMessage(id); return m.Text }
	if text("LIVE") != "apres" || text("ARCHIVED") != "corrige" || text("FORGED") != "vrai" {
		t.Fatalf("got %q %q %q", text("LIVE"), text("ARCHIVED"), text("FORGED"))
	}
	if m, _ := b.store.FindMessage("GONE"); !m.Deleted {
		t.Fatal("the revoke received first must be applied")
	}
	var announced []string
	for _, raw := range eventsOf(t, buf, EventMessage) {
		announced = append(announced, string(raw))
	}
	if all := strings.Join(announced, "\n"); len(announced) != 2 || !strings.Contains(all, "apres") || strings.Contains(all, "avant") || strings.Contains(all, "GONE") {
		t.Fatalf("the message must be announced with its final content, and never when revoked: %s", all)
	}
	out := strings.Join(logs.Lines(), "\n")
	if !strings.Contains(out, "until its message arrives") || !strings.Contains(out, "does not own") {
		t.Fatalf("an unknown target and a refused author must be told apart: %s", out)
	}
	if strings.Contains(out, "apres") || strings.Contains(out, "faux") {
		t.Fatal("the text must never be logged")
	}
}

func TestPendingChangesAreBounded(t *testing.T) {
	b, _ := groupBackend(t)
	for i := range maxPendingChanges + 5 {
		b.handleFBMessage(e2eeEdit(archiveChat(), archiveChat(), waKey(fmt.Sprint("P", i), true, "", ""), "x"))
	}
	if n := len(b.pending.convs); n != maxPendingChanges || b.pending.convs[0].editID != "P5" {
		t.Fatalf("the oldest changes must be dropped, got %d", n)
	}
	b.resetAccountState()
	if len(b.pending.convs) != 0 {
		t.Fatal("another account must not get the pending changes")
	}
}

func undecryptable(id string, chat waTypes.JID) *events.UndecryptableMessage {
	return &events.UndecryptableMessage{Info: waTypes.MessageInfo{MessageSource: waTypes.MessageSource{Chat: chat, Sender: chat}, ID: id, Timestamp: time.Now()}}
}

func TestUndecryptableMessageIsReadFromTheArchive(t *testing.T) {
	b, buf := groupBackend(t)
	b.ensureE2EEThread(archiveChat())
	b.store.PutMessage(Message{ID: "seen", ThreadID: testPeerID, TimestampMS: time.Now().Add(-time.Hour).UnixMilli()})
	waits := make(chan time.Duration, 10)
	release := make(chan struct{}, 10)
	b.stubSleep(func(ctx context.Context, d time.Duration) bool {
		if d == persistDelay {
			return ctx.Err() == nil
		}
		waits <- d
		select {
		case <-release:
		case <-ctx.Done():
		}
		return ctx.Err() == nil
	})
	var pages atomic.Int32
	b.latestPageFn = func(ctx context.Context, rec threadRec) pageResult {
		if pages.Add(1) == 2 {
			b.applyArchive(rec.ID, []archiveItem{archiveText(archiveChat(), testPeerID, "U1", "x", time.Now()), archiveText(archiveChat(), testPeerID, "U2", "x", time.Now())})
		}
		return pageResult{ok: true}
	}
	for _, id := range []string{"U1", "U2", "U1"} {
		b.handleWAEvent(context.Background(), nil, nil, undecryptable(id, archiveChat()))
	}
	if first := nextWait(t, waits); first != 20*time.Second || pages.Load() != 0 {
		t.Fatalf("the first try must wait 20 s, got %v", first)
	}
	release <- struct{}{}
	if second := nextWait(t, waits); second != 90*time.Second || pages.Load() != 1 {
		t.Fatalf("the second try must wait 90 s, got %v after %d pages", second, pages.Load())
	}
	release <- struct{}{}
	waitFor(t, 5*time.Second, func() bool { return len(backfilledIDs(t, buf)) == 2 })
	if got := backfilledIDs(t, buf); !slices.Equal(got, []string{"U1", "U2"}) || pages.Load() != 2 || len(waits) != 0 {
		t.Fatalf("both messages must come from the same request, got %v after %d pages", got, pages.Load())
	}
}

func TestUndecryptableTriesAreLimited(t *testing.T) {
	b, buf := groupBackend(t)
	b.ensureE2EEThread(archiveChat())
	var pages, waits atomic.Int32
	b.stubSleep(func(ctx context.Context, d time.Duration) bool {
		if d != persistDelay {
			waits.Add(1)
		}
		return ctx.Err() == nil
	})
	b.latestPageFn = func(ctx context.Context, rec threadRec) pageResult {
		pages.Add(1)
		return pageResult{ok: true}
	}
	b.recoverUndecryptable(undecryptable("U1", archiveChat()).Info)
	idle := func() bool {
		b.undecryptable.mu.Lock()
		defer b.undecryptable.mu.Unlock()
		return !b.undecryptable.running[testPeerID]
	}
	waitFor(t, 5*time.Second, idle)
	b.recoverUndecryptable(undecryptable("U1", archiveChat()).Info)
	b.recoverUndecryptable(undecryptable("ST", waTypes.StatusBroadcastJID).Info)
	time.Sleep(50 * time.Millisecond)
	if pages.Load() != 2 || waits.Load() != 2 || !idle() {
		t.Fatalf("a message must be looked for twice at most, got %d", pages.Load())
	}
	b.store.PutMessage(Message{ID: "U2", ThreadID: testPeerID, TimestampMS: time.Now().UnixMilli()})
	b.recoverUndecryptable(undecryptable("U2", archiveChat()).Info)
	waitFor(t, 5*time.Second, idle)
	if pages.Load() != 2 || len(eventsOf(t, buf, EventMessage))+len(eventsOf(t, buf, EventBackfilled)) != 0 {
		t.Fatal("a message that arrived in the meantime must not cost a request")
	}
}

func TestUnreadableContentIsLogged(t *testing.T) {
	b, buf := groupBackend(t)
	logs := &syncBuffer{}
	b.log = capturingLog(logs)
	evt := func(id string, app *waConsumerApplication.ConsumerApplication_Payload) *events.FBMessage {
		out := archiveText(archiveChat(), testPeerID, id, "secret", time.Now()).evt
		out.Message = &waConsumerApplication.ConsumerApplication{Payload: app}
		return out
	}
	b.handleFBMessage(evt("N1", &waConsumerApplication.ConsumerApplication_Payload{}))
	b.handleFBMessage(evt("N2", &waConsumerApplication.ConsumerApplication_Payload{Payload: &waConsumerApplication.ConsumerApplication_Payload_ApplicationData{ApplicationData: &waConsumerApplication.ConsumerApplication_ApplicationData{}}}))
	b.handleFBMessage(evt("N3", &waConsumerApplication.ConsumerApplication_Payload{Payload: &waConsumerApplication.ConsumerApplication_Payload_Signal{}}))
	b.handleFBMessage(evt("N4", &waConsumerApplication.ConsumerApplication_Payload{Payload: &waConsumerApplication.ConsumerApplication_Payload_SubProtocol{}}))
	out := strings.Join(logs.Lines(), "\n")
	if !strings.Contains(out, "N1") || !strings.Contains(out, "N2") || !strings.Contains(out, "ApplicationData") {
		t.Fatalf("an unreadable message must be logged with its type: %s", out)
	}
	if strings.Contains(out, "N3") || strings.Contains(out, "N4") {
		t.Fatalf("technical messages must stay silent: %s", out)
	}
	if len(eventsOf(t, buf, EventMessage)) != 0 || b.store.MessageCount(testPeerID) != 0 {
		t.Fatal("nothing must be shown in their place")
	}
}

func TestMessageInsertedByTheArchiveIsStillAnnouncedLive(t *testing.T) {
	b, buf := groupBackend(t)
	b.ensureE2EEThread(archiveChat())
	b.store.UpdateThread(testPeerID, func(rec *threadRec) { rec.LastReadMS = time.Now().Add(-time.Hour).UnixMilli() })
	now := time.Now()
	old := now.Add(-time.Hour)
	b.applyArchive(testPeerID, []archiveItem{archiveText(archiveChat(), testPeerID, "OLD", "vieux", old), archiveText(archiveChat(), testPeerID, "M1", "frais", now)})
	unread := func() int { view, _ := b.store.ThreadView(testPeerID); return view.UnreadCount }
	for range 2 {
		b.handleFBMessage(archiveText(archiveChat(), testPeerID, "M1", "frais", now).evt)
		b.handleFBMessage(archiveText(archiveChat(), testPeerID, "OLD", "vieux", old).evt)
	}
	if n := len(eventsOf(t, buf, EventMessage)); n != 1 || unread() != 1 {
		t.Fatalf("the message must be announced once, got %d events and %d unread", n, unread())
	}
	b.applyArchive(testPeerID, []archiveItem{archiveText(archiveChat(), testPeerID, "M2", "frais", now)})
	b.archivedLive.Store("M2", now.Add(-3*time.Minute))
	b.handleFBMessage(archiveText(archiveChat(), testPeerID, "M2", "frais", now).evt)
	if n := len(eventsOf(t, buf, EventMessage)); n != 1 {
		t.Fatal("the archive must be trusted after two minutes")
	}
}

func TestRedeliveredMessageKeepsItsEdit(t *testing.T) {
	b, buf := groupBackend(t)
	at := time.Now()
	b.handleFBMessage(archiveText(archiveChat(), testPeerID, "D1", "avant", at).evt)
	b.handleFBMessage(e2eeEdit(archiveChat(), archiveChat(), waKey("D1", true, "", ""), "apres"))
	updates := updatesOf(t, buf)
	b.handleFBMessage(archiveText(archiveChat(), testPeerID, "D1", "avant", at).evt)
	if m, _ := b.store.FindMessage("D1"); m.Text != "apres" || !m.Edited || updatesOf(t, buf) != updates {
		t.Fatalf("a message delivered twice must keep its edit, got %q", m.Text)
	}
}
