package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/rs/zerolog"

	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/cookies"
	"go.mau.fi/mautrix-meta/pkg/messagix/dgw"
	"go.mau.fi/mautrix-meta/pkg/messagix/endpoints"
	"go.mau.fi/mautrix-meta/pkg/messagix/httpclient"
	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	"go.mau.fi/mautrix-meta/pkg/messagix/types"
)

type lsCall []any

func lsPayload(calls ...lsCall) string {
	steps := []any{1}
	sp := []string{}
	for _, call := range calls {
		name := call[0].(string)
		sp = append(sp, name)
		args := []any{5, name}
		for _, arg := range call[1:] {
			switch v := arg.(type) {
			case int64:
				args = append(args, []any{19, itoa(v)})
			case nil:
				args = append(args, []any{9})
			default:
				args = append(args, v)
			}
		}
		steps = append(steps, args)
	}
	inner, _ := json.Marshal(map[string]any{"name": nil, "step": steps})
	outer, _ := json.Marshal(map[string]any{"payload": string(inner), "sp": sp})
	return string(outer)
}

func withRequest(payload string, id int64) []byte {
	var m map[string]any
	_ = json.Unmarshal([]byte(payload), &m)
	m["request_id"] = id
	out, _ := json.Marshal(m)
	return out
}

func syncBlock(db int64, current, next string) lsCall {
	return lsCall{"executeFirstBlockForSyncTransaction", db, int64(1), current, next, int64(1), false, int64(0), false, int64(1)}
}

func groupRow(key, activity int64) lsCall {
	return lsCall{"updateOrInsertThread", activity, int64(0), "dernier", "Groupe", "", false, int64(0), key, int64(0), int64(2), "inbox", "", int64(0), int64(0), int64(0), int64(0), int64(0),
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil}
}

func groupMessage(key, at int64, id, text string) lsCall {
	call := make(lsCall, 78)
	call[0], call[1], call[4], call[6], call[9], call[11] = "insertMessage", text, key, at, id, int64(7)
	return call
}

type fakeGateway struct {
	t        *testing.T
	url      string
	mu       sync.Mutex
	conn     *websocket.Conn
	db1      dgw.StreamID
	db1Alive bool
	cursors  []string
	tasks    []string
	db1Reply func(cursor string) string
	onTask   func(label, payload string) []lsCall
	dials    atomic.Int32
	direct   func(label string) []lsCall
	down     atomic.Bool
}

func (g *fakeGateway) write(frames ...dgw.Frame) {
	var b []byte
	for _, f := range frames {
		b = f.MarshalAppend(b)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	_ = g.conn.Write(context.Background(), websocket.MessageBinary, b)
}

func (g *fakeGateway) push(payload string) bool {
	g.mu.Lock()
	alive, id := g.db1Alive, g.db1
	g.mu.Unlock()
	if alive {
		g.write(&dgw.DataFrame{StreamID: id, Payload: []byte(payload)})
	}
	return alive
}

func (g *fakeGateway) endDB1() {
	g.mu.Lock()
	g.db1Alive = false
	id := g.db1
	g.mu.Unlock()
	g.write(&dgw.EndOfDataFrame{StreamID: id})
}

func (g *fakeGateway) handle(f *dgw.DataFrame) {
	var req struct {
		Payload   string `json:"payload"`
		RequestID int64  `json:"request_id"`
		Type      int    `json:"type"`
	}
	if err := json.Unmarshal(f.Payload, &req); err != nil {
		g.t.Errorf("request: %v", err)
		return
	}
	g.write(&dgw.EstablishStreamFrame{StreamID: f.StreamID, RawParameters: json.RawMessage(`{"code":200}`)}, &dgw.AckFrame{StreamID: f.StreamID, AckID: f.AckID})
	if req.Type == 3 {
		var batch struct {
			Tasks []struct {
				Label   string `json:"label"`
				Payload string `json:"payload"`
			} `json:"tasks"`
		}
		_ = json.Unmarshal([]byte(req.Payload), &batch)
		var direct []lsCall
		if g.direct != nil && len(batch.Tasks) > 0 {
			direct = g.direct(batch.Tasks[0].Label)
		}
		g.write(&dgw.DataFrame{StreamID: f.StreamID, Payload: withRequest(lsPayload(direct...), req.RequestID)})
		for _, task := range batch.Tasks {
			g.mu.Lock()
			g.tasks = append(g.tasks, task.Label)
			g.mu.Unlock()
			if calls := g.onTask(task.Label, task.Payload); calls != nil {
				g.push(lsPayload(calls...))
			}
		}
		return
	}
	var query struct {
		Database int64   `json:"database"`
		Cursor   *string `json:"last_applied_cursor"`
	}
	_ = json.Unmarshal([]byte(req.Payload), &query)
	cursor := ""
	if query.Cursor != nil {
		cursor = *query.Cursor
	}
	reply := lsPayload(syncBlock(query.Database, cursor, cursor))
	if query.Database == 1 {
		g.mu.Lock()
		g.db1, g.db1Alive = f.StreamID, true
		g.cursors = append(g.cursors, cursor)
		g.mu.Unlock()
		reply = g.db1Reply(cursor)
		if !strings.Contains(reply, "executeFirstBlock") {
			g.mu.Lock()
			g.db1Alive = false
			g.mu.Unlock()
		}
	}
	g.write(&dgw.DataFrame{StreamID: f.StreamID, Payload: withRequest(reply, req.RequestID)})
}

func newFakeGateway(t *testing.T) *fakeGateway {
	g := &fakeGateway{t: t, onTask: func(string, string) []lsCall { return nil }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ws" || g.down.Load() {
			http.Error(w, "no", http.StatusNotFound)
			return
		}
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		conn.SetReadLimit(-1)
		g.dials.Add(1)
		g.mu.Lock()
		g.conn = conn
		g.mu.Unlock()
		for {
			_, data, err := conn.Read(context.Background())
			if err != nil {
				return
			}
			for len(data) > 0 {
				if data[0] == byte(dgw.FrameTypeEstabStream) {
					data = data[6+int(data[3])+int(data[4])<<8+int(data[5])<<16:]
					continue
				}
				frame := dgw.CheckFrameType(data)
				if data, err = frame.Unmarshal(data); err != nil {
					t.Errorf("frame: %v", err)
					return
				}
				switch f := frame.(type) {
				case *dgw.PingFrame:
					g.write(&dgw.PongFrame{})
				case *dgw.DataFrame:
					copied := *f
					copied.Payload = append([]byte(nil), f.Payload...)
					go g.handle(&copied)
				}
			}
		}
	}))
	g.url = server.URL
	previous := make(map[string]string)
	for name, url := range endpoints.MessengerEndpoints {
		previous[name] = url
		endpoints.MessengerEndpoints[name] = server.URL + "/"
	}
	endpoints.MessengerEndpoints["dgw_lightspeed"] = "ws" + strings.TrimPrefix(server.URL, "http") + "/ws"
	t.Cleanup(func() {
		for name, url := range previous {
			endpoints.MessengerEndpoints[name] = url
		}
		server.CloseClientConnections()
	})
	return g
}

func dumpedConnection(t *testing.T, cursor string, at time.Time) []byte {
	t.Helper()
	configs := httpclient.NewConfigs(nil)
	configs.VersionID = 1
	configs.MessengerOpenWrite = true
	configs.BrowserConfigTable.CurrentUserInitialData.AccountID = testSelf
	configs.BrowserConfigTable.CurrentUserInitialData.UserID = testSelf
	configs.BrowserConfigTable.CurrentUserInitialData.AppID = "1"
	other := "x"
	raw, err := json.Marshal(map[string]any{
		"Configs": configs,
		"SyncStore": map[int64]*socket.QueryMetadata{
			1: {LastAppliedCursor: &cursor, SyncChannel: socket.MailBox},
			2: {LastAppliedCursor: &other}, 95: {LastAppliedCursor: &other}, 104: {LastAppliedCursor: &other},
		},
		"Timestamp": at,
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func openBackend(t *testing.T, dir string) (*MetaBackend, *syncBuffer) {
	t.Helper()
	buf := &syncBuffer{}
	b, err := NewMetaBackend(dir, "", NewOutput(buf, zerolog.Nop()), zerolog.New(io.Discard).Level(zerolog.InfoLevel))
	if err != nil {
		t.Fatal(err)
	}
	return b, buf
}

const groupSeenMS, groupLastMS = int64(1_798_365_000_000), int64(1_798_387_320_000)

func seedGroup(t *testing.T, dir, cursor string, stateAt time.Time) {
	t.Helper()
	b, _ := openBackend(t, dir)
	c := &cookies.Cookies{Platform: types.Messenger}
	c.UpdateValues(map[cookies.MetaCookieName]string{"c_user": testSelf, "xs": "x", "datr": "d", "fr": "f", "sb": "s"})
	b.mu.Lock()
	b.cookies, b.sess = c, &session{User: User{ID: testSelf, Name: "Me"}}
	b.mu.Unlock()
	b.store.SetSelfID(testSelf)
	b.store.PutMessage(Message{ID: "mid.$own", ThreadID: "5", TimestampMS: groupSeenMS, SenderID: testSelf, IsOutgoing: true, Text: "seen"})
	b.store.UpdateThread("5", func(rec *threadRec) { rec.IsGroup, rec.ThreadType, rec.LastActivityMS = true, 2, groupSeenMS })
	b.Close()
	if err := writeSecretFile(b.path(stateFile), dumpedConnection(t, cursor, stateAt)); err != nil {
		t.Fatal(err)
	}
}

func connectOffline(t *testing.T, b *MetaBackend, buf *syncBuffer) *messagix.Client {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := b.connectOnce(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, func() bool { return strings.Contains(strings.Join(buf.Lines(), "\n"), `"state":"connected"`) })
	return b.currentClient()
}

func listRange(activityMS int64, more bool, key int64) lsCall {
	parent := int64(-1)
	if !more {
		parent = 0
	}
	return lsCall{"upsertSyncGroupThreadsRange", int64(1), parent, activityMS, more, false, key}
}

func groupPage() []lsCall {
	msg := groupMessage(5, groupLastMS, "mid.$last", "x")
	msg[0] = "upsertMessage"
	return []lsCall{{"insertNewMessageRange", int64(5), groupSeenMS, groupLastMS, "mid.$own", "mid.$last", groupSeenMS, groupLastMS, true, false, nil}, msg}
}

func TestASilentStreamIsReopenedThenReloaded(t *testing.T) {
	for name, reply := range map[string]string{
		"refused": lsPayload(lsCall{"handleSyncFailure", int64(1), "cursor expired"}),
		"empty":   lsPayload(),
	} {
		t.Run(name, func(t *testing.T) {
			g := newFakeGateway(t)
			g.db1Reply = func(string) string { return reply }
			g.onTask = func(string, string) []lsCall { return groupPage() }
			dir := t.TempDir()
			seedGroup(t, dir, "saved", time.Now().Add(-23*time.Hour))
			b, buf := openBackend(t, dir)
			defer b.Close()
			b.listWait = 300 * time.Millisecond
			b.stubSleep(instantSleep)
			b.syncing.Store(true)
			client := connectOffline(t, b, buf)
			b.refreshThreads(context.Background(), client)
			waitFor(t, 10*time.Second, func() bool { return g.dials.Load() == 2 && client.IsConnected() && b.connectedSince(client) != 0 })
			var loads atomic.Int32
			b.loadPageFn = func(_ context.Context, c *messagix.Client) (types.UserInfo, *table.LSTable, error) {
				loads.Add(1)
				if err := c.LoadState(dumpedConnection(t, "fresh", time.Now())); err != nil {
					return nil, nil, err
				}
				user, err := c.GetCurrentAccount()
				return user, nil, err
			}
			b.refreshThreads(context.Background(), client)
			waitFor(t, 10*time.Second, func() bool {
				g.mu.Lock()
				defer g.mu.Unlock()
				return loads.Load() == 1 && g.cursors[len(g.cursors)-1] == "fresh"
			})
		})
	}
}

func TestAQuietGroupIsRepairedByAnswersFromTheStream(t *testing.T) {
	g := newFakeGateway(t)
	g.db1Reply = func(cursor string) string { return lsPayload(syncBlock(1, cursor, cursor)) }
	recent := groupLastMS + 10_000_000
	g.onTask = func(label, payload string) []lsCall {
		switch {
		case label == "209":
			return groupPage()
		case label == "145" && strings.Contains(payload, itoa(recent)):
			return []lsCall{groupRow(5, groupLastMS), listRange(groupLastMS, false, 5)}
		case label == "145":
			return []lsCall{groupRow(1000, recent), listRange(recent, true, 1000)}
		}
		return nil
	}
	dir := t.TempDir()
	seedGroup(t, dir, "saved", time.Now().Add(-23*time.Hour))
	b, buf := openBackend(t, dir)
	defer b.Close()
	b.syncing.Store(true)
	client := connectOffline(t, b, buf)
	if b.refreshThreads(context.Background(), client) {
		t.Fatal("the stream answered")
	}
	b.readMissedThreads(context.Background(), client, 1)
	if b.store.Listed() != 1 {
		t.Fatal("the whole list was read")
	}
	b.catchUpStaleThreads()
	waitFor(t, 5*time.Second, func() bool { return b.store.MessageCount("5") == 2 })
}

func TestARefusedListIsNotASilentStream(t *testing.T) {
	for name, cut := range map[string]bool{"refused": false, "network lost": true} {
		t.Run(name, func(t *testing.T) {
			g := newFakeGateway(t)
			g.db1Reply = func(cursor string) string { return lsPayload(syncBlock(1, cursor, cursor)) }
			g.direct = func(label string) []lsCall {
				if label == "145" && !cut {
					return []lsCall{{"handleFailedTask", int64(1), "", "rate limited"}}
				}
				return nil
			}
			g.onTask = func(label, _ string) []lsCall {
				if label == "145" && cut {
					g.down.Store(true)
					g.mu.Lock()
					_ = g.conn.CloseNow()
					g.mu.Unlock()
				}
				return nil
			}
			dir := t.TempDir()
			seedGroup(t, dir, "saved", time.Now().Add(-time.Hour))
			b, buf := openBackend(t, dir)
			defer b.Close()
			b.listWait = time.Second
			b.stubSleep(instantSleep)
			b.syncing.Store(true)
			client := connectOffline(t, b, buf)
			for range 3 {
				b.refreshThreads(context.Background(), client)
			}
			time.Sleep(100 * time.Millisecond)
			b.mu.Lock()
			defer b.mu.Unlock()
			if b.silences != 0 || b.client != client {
				t.Fatalf("counted %d silences", b.silences)
			}
		})
	}
}
