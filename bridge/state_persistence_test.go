package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/cookies"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	"go.mau.fi/mautrix-meta/pkg/messagix/types"
	waTypes "go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func loadedClient(t *testing.T, b *MetaBackend) *messagix.Client {
	t.Helper()
	b.mu.Lock()
	client := b.newClientLocked()
	b.client = client
	b.connState = StateConnected
	b.mu.Unlock()
	loadClientState(t, client)
	return client
}

func loadClientState(t *testing.T, client *messagix.Client) {
	t.Helper()
	state := fmt.Sprintf(`{"Configs":{"VersionID":1,"BrowserConfigTable":{}},"SyncStore":{"1":{},"2":{},"95":{},"104":{}},"Timestamp":%q}`, time.Now().Format(time.RFC3339))
	if err := client.LoadState(json.RawMessage(state)); err != nil {
		t.Fatal(err)
	}
}

func cachedOnDisk(b *MetaBackend, messageID string) bool {
	disk := NewStore()
	if err := disk.Load(b.path(cacheFile)); err != nil {
		return false
	}
	_, ok := disk.FindMessage(messageID)
	return ok
}

func cursorTable(cursor, messageID string) *table.LSTable {
	return &table.LSTable{
		LSExecuteFirstBlockForSyncTransactionV4: []*table.LSExecuteFirstBlockForSyncTransactionV4{{DatabaseID: 1, NextCursor: cursor}},
		LSInsertMessage: []*table.LSInsertMessage{
			{ThreadKey: 5, MessageId: messageID, TimestampMs: time.Now().Add(-time.Hour).UnixMilli(), SenderId: 7, Text: "nuit"},
		},
	}
}

func TestConnectionStateNeverGetsAheadOfTheCache(t *testing.T) {
	b, _, _ := loggedInBackend(t)
	client := loadedClient(t, b)
	b.handleMetaEvent(client, context.Background(), cursorTable("cursor-1", "mid.$one"))
	state, err := readSecretFile(b.path(stateFile), b.log)
	if err != nil || !strings.Contains(string(state), "cursor-1") {
		t.Fatalf("the cursor must be saved after a live table: %v", err)
	}
	if !cachedOnDisk(b, "mid.$one") {
		t.Fatal("the message behind the saved cursor must be on disk")
	}

	if err := os.Remove(b.path(cacheFile)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(b.path(cacheFile), 0o700); err != nil {
		t.Fatal(err)
	}
	b.handleMetaEvent(client, context.Background(), cursorTable("cursor-2", "mid.$two"))
	b.saveState(client, true)
	if err := b.persist(); err == nil {
		t.Fatal("persist must report a cache that cannot be written")
	}
	state, err = readSecretFile(b.path(stateFile), b.log)
	if err != nil || !strings.Contains(string(state), "cursor-1") || strings.Contains(string(state), "cursor-2") {
		t.Fatalf("a cursor must not be saved when the cache write fails: %v", err)
	}
	if err := os.Remove(b.path(cacheFile)); err != nil {
		t.Fatal(err)
	}
}

func TestPersistSoonGroupsWrites(t *testing.T) {
	b, _, _ := loggedInBackend(t)
	b.ensureE2EEThread(waTypes.NewJID(testPeerID, waTypes.MessengerServer))
	entered := make(chan time.Duration, 10)
	release := make(chan struct{})
	b.stubSleep(func(ctx context.Context, d time.Duration) bool {
		entered <- d
		select {
		case <-release:
		case <-ctx.Done():
		}
		return ctx.Err() == nil
	})
	for i := range 20 {
		b.recordNewMessage(Message{ID: fmt.Sprint("m", i), ThreadID: testPeerID, SenderID: testPeerID, TimestampMS: int64(1_000 + i), Text: "x"}, false)
	}
	select {
	case d := <-entered:
		if d != persistDelay {
			t.Fatalf("a new message must be saved after %v, got %v", persistDelay, d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a new message must schedule a save")
	}
	if cachedOnDisk(b, "m0") {
		t.Fatal("the writes must be grouped, not immediate")
	}
	close(release)
	waitFor(t, 5*time.Second, func() bool { return cachedOnDisk(b, "m19") })
	if n := len(entered); n > 1 {
		t.Fatalf("twenty messages must not schedule %d saves", n+1)
	}
}

func TestPersistSoonNeverBlocks(t *testing.T) {
	b, _, _ := loggedInBackend(t)
	b.sessionMu.Lock()
	b.mu.Lock()
	b.store.mu.Lock()
	done := make(chan struct{})
	go func() {
		for range 10 {
			b.persistSoon()
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("persistSoon must be callable under any lock")
	}
	b.store.mu.Unlock()
	b.mu.Unlock()
	b.sessionMu.Unlock()
}

func TestTablesScheduleASaveOnlyWhenTheyChangeTheStore(t *testing.T) {
	b, _, _ := loggedInBackend(t)
	var sleeps atomic.Int32
	b.stubSleep(func(ctx context.Context, d time.Duration) bool {
		sleeps.Add(1)
		return true
	})
	b.handleTable(&table.LSTable{}, modeLive)
	time.Sleep(50 * time.Millisecond)
	if sleeps.Load() != 0 {
		t.Fatal("a table without changes must not schedule a save")
	}
	b.handleTable(cursorTable("c", "mid.$x"), modeHistory)
	waitFor(t, 5*time.Second, func() bool { return cachedOnDisk(b, "mid.$x") })
}

func TestEncryptedEditsAndRevokesAreSavedSoon(t *testing.T) {
	b, _, _ := loggedInBackend(t)
	b.stubSleep(func(ctx context.Context, d time.Duration) bool { return true })
	b.store.PutMessage(Message{ID: "W1", ThreadID: testPeerID, SenderID: testPeerID, TimestampMS: 1_000, Text: "x"})
	b.applyEditOrRevoke(fbConversion{reactTarget: "W1", reactActor: testPeerID, reactEmoji: "👍", reactTS: 2_000})
	waitFor(t, 5*time.Second, func() bool {
		disk := NewStore()
		return disk.Load(b.path(cacheFile)) == nil && disk.ReactionOf("W1", testPeerID) == "👍"
	})
}

func TestOfflineSyncCompletedSavesAtOnce(t *testing.T) {
	b, _, _ := loggedInBackend(t)
	logs := &syncBuffer{}
	b.log = capturingLog(logs)
	b.waOfflineSyncing.Store(true)
	b.store.PutMessage(Message{ID: "offline", ThreadID: testPeerID, TimestampMS: 1_000})
	b.handleWAEvent(context.Background(), nil, nil, &events.OfflineSyncCompleted{Count: 3})
	if !cachedOnDisk(b, "offline") {
		t.Fatal("the end of the offline queue must be saved at once")
	}
	if b.waOfflineSyncing.Load() || !strings.Contains(strings.Join(logs.Lines(), "\n"), `"count":3`) {
		t.Fatal("the end of the offline queue must be logged")
	}
}

func TestConnectionStateIsSavedOnceTheThreadListIsRefreshed(t *testing.T) {
	b, _, _ := loggedInBackend(t)
	b.mu.Lock()
	client := b.newClientLocked()
	b.client = client
	b.mu.Unlock()
	b.onConnected(client)
	if _, err := os.Stat(b.path(stateFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("messagix has no state to dump yet when it reports the connection: %v", err)
	}
	b.refreshFn = func(ctx context.Context, client *messagix.Client) bool {
		loadClientState(t, client)
		return false
	}
	b.syncThreads(context.Background(), client, false)
	if _, err := os.Stat(b.path(stateFile)); err != nil {
		t.Fatalf("the state must be saved once the thread list is refreshed: %v", err)
	}
}

func TestFlushSavesTheCacheAndTheState(t *testing.T) {
	b, _, _ := loggedInBackend(t)
	loadedClient(t, b)
	b.store.PutMessage(Message{ID: "last", ThreadID: "5", TimestampMS: 1_000})
	b.Flush()
	if _, err := os.Stat(b.path(stateFile)); err != nil || !cachedOnDisk(b, "last") {
		t.Fatalf("flush must write the cache and the connection state: %v", err)
	}
}

func writeSessionFiles(t *testing.T, dir string, withCookies bool) {
	t.Helper()
	if err := writeSecretFile(dir+"/"+sessionFile, []byte(`{"user":{"id":"4242","name":"Me"}}`)); err != nil {
		t.Fatal(err)
	}
	if withCookies {
		if err := writeSecretFile(dir+"/"+cookiesFile, []byte(`{"c_user":"4242","xs":"x","datr":"d"}`)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCacheIsKeptButHiddenWhileLoggedOut(t *testing.T) {
	dir := t.TempDir()
	writeSessionFiles(t, dir, true)
	b, err := NewMetaBackend(dir, "", NewOutput(&syncBuffer{}, zerolog.Nop()), zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	b.store.UpdateThread("5", func(rec *threadRec) { rec.Name = "Camille" })
	b.store.PutMessage(Message{ID: "m1", ThreadID: "5", TimestampMS: 1_000, Text: "gardé"})
	b.invalidateSession()
	if !cachedOnDisk(b, "m1") {
		t.Fatal("the cache must be saved before the session is invalidated")
	}
	if _, err := os.Stat(b.path(cookiesFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("invalidated cookies must be deleted")
	}
	b.Close()

	buf := &syncBuffer{}
	reopened, err := NewMetaBackend(dir, "", NewOutput(buf, zerolog.Nop()), zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reopened.Close)
	if _, ok := reopened.store.FindMessage("m1"); !ok {
		t.Fatal("the cache of the known account must be loaded without cookies")
	}
	disp := NewDispatcher(reopened, NewOutput(buf, zerolog.Nop()), zerolog.Nop())
	commands := []string{
		`"cmd":"threads"`,
		`"cmd":"messages","params":{"thread_id":"5"}`,
		`"cmd":"search","params":{"query":"gard"}`,
		`"cmd":"media_history","params":{"thread_id":"5"}`,
		`"cmd":"search_users","params":{"query":"Cam"}`,
		`"cmd":"open_thread","params":{"user_id":"5"}`,
		`"cmd":"export_thread","params":{"thread_id":"5","dir":` + fmt.Sprintf("%q", t.TempDir()) + `,"format":"json"}`,
		`"cmd":"save_media","params":{"thread_id":"5","dir":` + fmt.Sprintf("%q", t.TempDir()) + `}`,
	}
	for i, cmd := range commands {
		disp.HandleLine([]byte(fmt.Sprintf(`{"id":%d,%s}`, i+1, cmd)))
	}
	disp.Wait()
	for i, cmd := range commands {
		resp, ok := responseFor(t, buf, int64(i+1))
		body, _ := resp["error"].(map[string]any)
		if !ok || body["code"] != CodeNotLoggedIn {
			t.Errorf("%s must answer not_logged_in while logged out, got %v", cmd, resp)
		}
	}
	reopened.mu.Lock()
	reopened.cookies = &cookies.Cookies{Platform: types.Messenger}
	reopened.mu.Unlock()
	if threads, err := reopened.Threads(context.Background(), 10); err != nil || len(threads) != 1 {
		t.Fatalf("the cache must be available again once logged in: %v %v", threads, err)
	}
}

type flushOrderBackend struct {
	*ctxBackend
}

func (f *flushOrderBackend) Flush() {
	f.mu.Lock()
	f.order = append(f.order, "flush")
	f.mu.Unlock()
}

func TestShutdownSavesBeforeWaitingForRequests(t *testing.T) {
	lb, disp, _ := newLimitBackend(t)
	blocking := &flushOrderBackend{ctxBackend: &ctxBackend{limitBackend: lb, entered: make(chan struct{})}}
	disp.backend = blocking
	disp.HandleLine([]byte(`{"id":1,"cmd":"status"}`))
	<-blocking.entered
	disp.Shutdown(shutdownWait)
	lb.mu.Lock()
	defer lb.mu.Unlock()
	if strings.Join(lb.order, ",") != "flush,cancelled,close" {
		t.Fatalf("the backend must save before anything else, got %v", lb.order)
	}
	if shutdownWait > time.Second {
		t.Fatalf("the app only leaves about 3 s to the bridge, got %v for the requests alone", shutdownWait)
	}
}
