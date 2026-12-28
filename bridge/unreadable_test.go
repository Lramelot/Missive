package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waArmadilloBackupCommon"
	"go.mau.fi/whatsmeow/proto/waArmadilloBackupMessage"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waConsumerApplication"
	"go.mau.fi/whatsmeow/proto/waMsgApplication"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/cookies"
	"go.mau.fi/mautrix-meta/pkg/messagix/securehistory"
	"go.mau.fi/mautrix-meta/pkg/messagix/types"
)

const archiveGroup = "100200300"

var archiveGroupChat = waTypes.NewJID(archiveGroup, waTypes.GroupServer)

func recoveryIdle(b *MetaBackend, threadID string) func() bool {
	return func() bool {
		b.undecryptable.mu.Lock()
		defer b.undecryptable.mu.Unlock()
		return !b.undecryptable.running[threadID]
	}
}

func instantSleep(ctx context.Context, d time.Duration) bool { return ctx.Err() == nil }

func has(b *MetaBackend, id string) bool {
	_, ok := b.store.FindMessage(id)
	return ok
}

func unreadableArchive(t *testing.T) (*MetaBackend, *windowHistory, time.Time) {
	t.Helper()
	fake := &windowHistory{pageSize: historyPageSize}
	b, _ := archiveBackend(t, fake, time.Now().Add(-time.Hour))
	at := time.Now().Add(-10 * time.Minute)
	b.applyArchive(testPeerID, []archiveItem{archiveText(archiveChat(), testPeerID, "before", "x", at.Add(-time.Minute))})
	fake.items = append(fake.items, archiveText(archiveChat(), testPeerID, "before", "x", at.Add(-time.Minute)))
	return b, fake, at
}

func lostAt(at time.Time) waTypes.MessageInfo {
	info := undecryptable("LOST", archiveChat()).Info
	info.Timestamp = at
	return info
}

func reopen(b *MetaBackend) {
	b.catchUpStaleThreads()
	b.Messages(context.Background(), testPeerID, 0, 1, true)
	time.Sleep(100 * time.Millisecond)
}

func TestAnUnreadableMessageIsReadOnceTheArchiveHasIt(t *testing.T) {
	b, fake, at := unreadableArchive(t)
	b.handleWAEvent(context.Background(), nil, nil, &events.UndecryptableMessage{Info: lostAt(at)})
	waitFor(t, 5*time.Second, recoveryIdle(b, testPeerID))
	receiveText(b, testPeerID, "after", "x", time.Now())
	fake.mu.Lock()
	reads := len(fake.befores)
	fake.items = append(fake.items, archiveText(archiveChat(), testPeerID, "LOST", "x", at), archiveText(archiveChat(), testPeerID, "after", "x", time.Now()))
	fake.mu.Unlock()
	reopen(b)
	if !has(b, "LOST") {
		t.Fatalf("message now in the archive is never read: %d reads before, %d after", reads, len(fake.befores))
	}
}

func TestAnUnreadableMessageSurvivesABusyThread(t *testing.T) {
	b, fake, at := unreadableArchive(t)
	fake.items = append(fake.items, archiveText(archiveChat(), testPeerID, "LOST", "x", at))
	b.backfills.Store(testPeerID+"|latest", true)
	b.handleWAEvent(context.Background(), nil, nil, &events.UndecryptableMessage{Info: lostAt(at)})
	waitFor(t, 5*time.Second, recoveryIdle(b, testPeerID))
	b.backfills.Delete(testPeerID + "|latest")
	receiveText(b, testPeerID, "after", "x", time.Now())
	reopen(b)
	if !has(b, "LOST") {
		t.Fatalf("tries %v spent with %d requests", b.undecryptable.tries, len(fake.befores))
	}
}

func TestAnUnreadableMessageSurvivesARestart(t *testing.T) {
	b, fake, at := unreadableArchive(t)
	b.stubSleep(func(ctx context.Context, d time.Duration) bool { <-ctx.Done(); return false })
	fake.items = append(fake.items, archiveText(archiveChat(), testPeerID, "LOST", "x", at), archiveText(archiveChat(), testPeerID, "after", "x", time.Now()))
	b.handleWAEvent(context.Background(), nil, nil, &events.UndecryptableMessage{Info: lostAt(at)})
	receiveText(b, testPeerID, "after", "x", time.Now())
	b.persist()
	b.Close()
	next, err := NewMetaBackend(b.dataDir, "", NewOutput(&syncBuffer{}, zerolog.Nop()), zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(next.Close)
	next.stubSleep(instantSleep)
	if len(next.store.Messages(testPeerID, 0, 10)) != 2 {
		t.Fatal("setup: cache not reloaded")
	}
	next.mu.Lock()
	next.cookies = &cookies.Cookies{Platform: types.Messenger}
	next.client = messagix.NewClient(next.cookies, zerolog.Nop(), next.messagixConfig())
	next.connState = StateConnected
	next.historyFactory = func(*messagix.Client) historyService { return fake }
	next.mu.Unlock()
	if !next.historyEnrolled() {
		t.Fatal("setup: history device not reloaded")
	}
	reopen(next)
	if !has(next, "LOST") {
		rec, _ := next.store.Thread(testPeerID)
		t.Fatalf("after a restart nothing points to the hole: floor %d, lost at %d, needsCatchUp %v", rec.GapFloorMS, at.UnixMilli(), next.needsCatchUp(rec))
	}
}

func TestAnUnreadableMessageIsReadBehindNewerOnes(t *testing.T) {
	b, fake, at := unreadableArchive(t)
	fake.items = append(fake.items, archiveText(archiveChat(), testPeerID, "LOST", "x", at))
	for i := range 25 {
		id, when := fmt.Sprintf("n%02d", i), at.Add(time.Duration(i+1)*time.Second)
		fake.items = append(fake.items, archiveText(archiveChat(), testPeerID, id, "x", when))
		receiveText(b, testPeerID, id, "x", when)
	}
	b.handleWAEvent(context.Background(), nil, nil, &events.UndecryptableMessage{Info: lostAt(at)})
	waitFor(t, 5*time.Second, recoveryIdle(b, testPeerID))
	reopen(b)
	if !has(b, "LOST") {
		t.Fatalf("the archive holds the message but only the last page was read, %d requests", len(fake.befores))
	}
}

func TestAnUnreadableMessageIsReadOnceThePINIsEntered(t *testing.T) {
	for name, floored := range map[string]bool{"pinned at start": true, "new thread": false} {
		t.Run(name, func(t *testing.T) {
			b, fake, at := unreadableArchive(t)
			b.setHistoryDevice(nil, false)
			if floored {
				b.freezeGapFloors()
			}
			fake.items = append(fake.items, archiveText(archiveChat(), testPeerID, "LOST", "x", at))
			for i := range 30 {
				id, when := fmt.Sprintf("n%02d", i), at.Add(time.Duration(i+1)*time.Second)
				fake.items = append(fake.items, archiveText(archiveChat(), testPeerID, id, "x", when))
				receiveText(b, testPeerID, id, "x", when)
			}
			b.handleWAEvent(context.Background(), nil, nil, &events.UndecryptableMessage{Info: lostAt(at)})
			waitFor(t, 5*time.Second, recoveryIdle(b, testPeerID))
			reopen(b)
			if has(b, "LOST") || len(fake.befores) != 0 {
				t.Fatal("setup: nothing can be read without the PIN")
			}
			b.setHistoryDevice(&securehistory.Device{ID: "device-1", BackupID: "backup-1"}, true)
			readArchive(t, b, fake)
			reopen(b)
			waitFor(t, 5*time.Second, func() bool { return has(b, "LOST") })
		})
	}
}

func TestAnUnreadableMessageIsNotAskedForever(t *testing.T) {
	b, fake, at := unreadableArchive(t)
	b.handleWAEvent(context.Background(), nil, nil, &events.UndecryptableMessage{Info: lostAt(at)})
	waitFor(t, 5*time.Second, recoveryIdle(b, testPeerID))
	reopen(b)
	fake.mu.Lock()
	reads := len(fake.befores)
	fake.mu.Unlock()
	for range 10 {
		b.catchUpStaleThreads()
		b.Messages(context.Background(), testPeerID, 0, 1, true)
	}
	time.Sleep(100 * time.Millisecond)
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.befores) != reads {
		t.Fatalf("%d more requests for a message that stays unreadable", len(fake.befores)-reads)
	}
	hidden := &events.UndecryptableMessage{Info: lostAt(at), DecryptFailMode: events.DecryptFailHide}
	hidden.Info.ID = "REACTION"
	b.handleWAEvent(context.Background(), nil, nil, hidden)
	if _, noted := b.store.StillUnreadable(testPeerID)["REACTION"]; noted {
		t.Fatal("a reaction never becomes a message and must not be looked for")
	}
}

func TestAReplacedDeviceLooksForWhatItMissed(t *testing.T) {
	b, client, _ := liveBackend(t)
	recordedWaits(b)
	receiveText(b, testPeerID, "before", "x", time.Now().Add(-time.Minute))
	b.resetE2EEDevice(context.Background(), offlineE2EE(t, b), client)
	receiveText(b, testPeerID, "after", "x", time.Now())
	if rec := peerRec(b); !b.needsCatchUp(rec) {
		t.Fatalf("messages sent during the replacement are never looked for: floor %d", rec.GapFloorMS)
	}
}

func backupStanza(t *testing.T, id string, at time.Time) []byte {
	t.Helper()
	consumer, _ := proto.Marshal(archiveText(archiveGroupChat, "7", id, "texte "+id, at).evt.Message.(*waConsumerApplication.ConsumerApplication))
	app, _ := proto.Marshal(&waMsgApplication.MessageApplication{Payload: &waMsgApplication.MessageApplication_Payload{Content: &waMsgApplication.MessageApplication_Payload_SubProtocol{
		SubProtocol: &waMsgApplication.MessageApplication_SubProtocolPayload{SubProtocol: &waMsgApplication.MessageApplication_SubProtocolPayload_ConsumerMessage{
			ConsumerMessage: &waCommon.SubProtocol{Payload: consumer, Version: proto.Int32(whatsmeow.FBConsumerMessageVersion)},
		}},
	}}})
	raw, err := proto.Marshal(&waArmadilloBackupMessage.BackupMessage{
		Metadata: &waArmadilloBackupCommon.Metadata{MessageID: &id, SenderID: proto.String("7"), TimestampMS: proto.Int64(at.UnixMilli())},
		Payload:  &waArmadilloBackupMessage.BackupMessage_EncryptedTransportMessage{EncryptedTransportMessage: app},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAnUnreadableReactionKeepsItsMessage(t *testing.T) {
	b, _, _ := newHistoryBackend(t, &fakeHistory{})
	b.stubSleep(instantSleep)
	logs := &syncBuffer{}
	b.log = capturingLog(logs)
	base := time.Now().Add(-time.Hour).Truncate(time.Millisecond)
	b.ensureE2EEThread(archiveGroupChat)
	b.applyArchive(archiveGroup, []archiveItem{archiveText(archiveGroupChat, "7", "m0", "x", base)})
	b.freezeGapFloors()
	var messages []any
	for i := range 4 {
		id, at := fmt.Sprint("m", i), base.Add(time.Duration(i)*time.Minute)
		stanzas := map[string]any{"top_level_protobuf_unencrypted": map[string]any{"unencrypted_protobuf": backupStanza(t, id, at), "protobuf_timestamp_ms": fmt.Sprint(at.UnixMilli())}}
		if i == 2 {
			stanzas["supplemental_protobufs"] = []any{map[string]any{"encrypted_protobuf_stanza": []byte{1}, "epoch_id": "unknown", "epoch_anon_id": "x", "protobuf_timestamp_ms": "1", "supplemental_key": "reaction:8", "supplemental_otid": "r"}}
		}
		messages = append(messages, map[string]any{"otid": id, "protobuf_stanzas": stanzas})
	}
	body, _ := json.Marshal(map[string]any{"data": map[string]any{"viewer": map[string]any{"encrypted_backup": map[string]any{"mailbox": map[string]any{"messages_from_selected_threads": []any{map[string]any{
		"encrypted_messages": messages,
		"message_range_info": map[string]any{"has_more_before": false, "has_more_after": false, "next_message_timestamp_ms_before": fmt.Sprint(base.UnixMilli()), "next_message_timestamp_ms_after": "0"},
	}}}}}}})
	client := b.currentClient()
	client.GetHTTP().SetTransportOverride(roundTrip(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body)), Request: r}, nil
	}))
	svc := realHistory{c: &securehistory.Client{HTTP: client.GetHTTP(), AppID: "1"}}
	b.historyFactory = func(*messagix.Client) historyService { return svc }
	if err := b.setHistoryDevice(&securehistory.Device{ID: "d", MailboxRootKey: []byte{1}, OCMFClientState: []byte{1}, BackupID: "backup-1"}, true); err != nil {
		t.Fatal(err)
	}
	rec, _ := b.store.Thread(archiveGroup)
	if rec.GapFloorMS != base.UnixMilli() {
		t.Fatalf("setup: floor %d", rec.GapFloorMS)
	}
	if _, err := b.applyHistoryThread(context.Background(), svc, rec, time.Now().Add(historyFutureSlack).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if !has(b, "m1") || !has(b, "m3") {
		t.Fatal("setup: the other messages must be read")
	}
	rec, _ = b.store.Thread(archiveGroup)
	if !has(b, "m2") {
		t.Fatalf("m2 is readable but was dropped with its reaction; floor %d, needsCatchUp %v, bridge log %q", rec.GapFloorMS, b.needsCatchUp(rec), logs.Lines())
	}
}

func archiveReads(fake *windowHistory) int {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	return len(fake.befores)
}

func TestAnUnreadableMessageBehindTheWindowLeavesNoHole(t *testing.T) {
	b, fake, at := unreadableArchive(t)
	b.stubSleep(func(ctx context.Context, d time.Duration) bool { <-ctx.Done(); return false })
	start := at.Add(-24 * time.Hour)
	b.store.NoteUnreadable(testPeerID, "LOST", start.UnixMilli())
	fake.items = nil
	for i := range 100 {
		id, when := fmt.Sprintf("n%03d", i), start.Add(time.Duration(i)*time.Minute)
		if i == 0 {
			id = "LOST"
		}
		fake.items = append(fake.items, archiveText(archiveChat(), testPeerID, id, "x", when))
		if i >= 60 {
			receiveText(b, testPeerID, id, "x", when)
		}
	}
	b.store.RemoveMessage("before")
	b.stubSleep(instantSleep)
	rec := peerRec(b)
	b.retryUnreadable(rec)
	waitFor(t, 5*time.Second, func() bool { _, running := b.backfills.Load(testPeerID + "|unreadable"); return !running })
	oldest, _ := b.store.OldestMessage(testPeerID)
	for _, item := range fake.items {
		if ms := item.evt.Info.Timestamp.UnixMilli(); ms >= oldest.TimestampMS && !has(b, item.evt.Info.ID) {
			t.Fatalf("%s is missing in the middle of the thread", item.evt.Info.ID)
		}
	}
}

func TestABurstOfUnreadableMessagesIsReadPageByPage(t *testing.T) {
	b, fake, at := unreadableArchive(t)
	fake.items = nil
	for i := range maxUnreadablePerThread * 30 {
		id, when := fmt.Sprintf("n%04d", i), at.Add(time.Duration(i)*time.Second-time.Hour)
		if i%30 == 29 {
			b.store.NoteUnreadable(testPeerID, id, when.UnixMilli())
			continue
		}
		fake.items = append(fake.items, archiveText(archiveChat(), testPeerID, id, "x", when))
	}
	b.applyArchive(testPeerID, fake.items[:1])
	before := archiveReads(fake)
	reopen(b)
	if reads := archiveReads(fake) - before; reads == 0 || reads > unreadablePages+1 {
		t.Fatalf("%d archive requests in a row", reads)
	}
}

func TestResolvedMessagesMakeRoomForNewHoles(t *testing.T) {
	b, _, at := unreadableArchive(t)
	b.stubSleep(func(ctx context.Context, d time.Duration) bool { <-ctx.Done(); return false })
	b.store.NoteUnreadable(testPeerID, "LOST", at.Add(-time.Second).UnixMilli())
	for i := range maxUnreadablePerThread {
		id, when := fmt.Sprintf("R%02d", i), at.Add(time.Duration(i)*time.Second)
		b.store.NoteUnreadable(testPeerID, id, when.UnixMilli())
		receiveText(b, testPeerID, id, "x", when)
	}
	if left := b.store.StillUnreadable(testPeerID); len(left) != 1 || left["LOST"] == 0 {
		t.Fatalf("got %d noted messages", len(left))
	}
	for i := range maxUnreadablePerThread {
		b.store.NoteUnreadable(testPeerID, fmt.Sprintf("N%02d", i), at.Add(2*time.Minute).UnixMilli())
	}
	if left := b.store.StillUnreadable(testPeerID); len(left) != maxUnreadablePerThread || left["LOST"] != 0 {
		t.Fatalf("the oldest hole must leave first, got %d noted messages", len(left))
	}
}

func TestALateClockDoesNotRepeatArchiveRequests(t *testing.T) {
	b, _, _ := unreadableArchive(t)
	now := time.Now()
	b.store.NoteUnreadable(testPeerID, "LOST", now.Add(3*time.Minute).UnixMilli())
	b.unreadableTries.Store("LOST", now)
	if len(b.dueUnreadable(testPeerID, now.Add(checkInterval-time.Second))) != 0 || len(b.dueUnreadable(testPeerID, now.Add(checkInterval))) != 1 {
		t.Fatal("a message must be asked for at most once per interval")
	}
}

type failingWindow struct {
	*windowHistory
	failFrom, calls int
}

func (f *failingWindow) FetchPage(ctx context.Context, device *securehistory.Device, chat waTypes.JID, selfID, beforeMS int64, count int) (*historyPage, error) {
	if f.calls++; f.calls >= f.failFrom {
		return nil, errors.New("offline")
	}
	return f.windowHistory.FetchPage(ctx, device, chat, selfID, beforeMS, count)
}

func TestAMessageFoundBeforeAFailureIsAnnounced(t *testing.T) {
	fake := &failingWindow{windowHistory: &windowHistory{pageSize: historyPageSize}, failFrom: 2}
	b, buf := archiveBackend(t, fake.windowHistory, time.Now().Add(-time.Hour))
	b.historyFactory = func(*messagix.Client) historyService { return fake }
	at := time.Now().Add(-50 * time.Minute)
	b.applyArchive(testPeerID, []archiveItem{archiveText(archiveChat(), testPeerID, "before", "x", at.Add(-time.Minute))})
	for i := range 40 {
		id, when := fmt.Sprintf("n%02d", i), at.Add(time.Duration(i)*time.Second)
		fake.items = append(fake.items, archiveText(archiveChat(), testPeerID, id, "x", when))
		if i == 0 || i == 39 {
			b.store.NoteUnreadable(testPeerID, id, when.UnixMilli())
		} else {
			b.applyArchive(testPeerID, fake.items[len(fake.items)-1:])
		}
	}
	b.retryUnreadable(peerRec(b))
	waitFor(t, 5*time.Second, func() bool {
		for _, event := range backfilledEvents(t, buf) {
			for _, msg := range event.Messages {
				if msg.ID == "n39" {
					return true
				}
			}
		}
		return false
	})
}
