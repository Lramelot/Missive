package main

import (
	"context"
	"slices"
	"testing"
	"time"

	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
)

func serveHistory(b *MetaBackend, p *pagedThread) {
	b.latestPageFn, b.pageBeforeFn = nil, nil
	b.taskFn = func(_ context.Context, tasks ...socket.Task) (*table.LSTable, error) {
		older := p.msgs
		if before, ok := tasks[0].(*socket.FetchMessagesTask); ok {
			older = p.msgs[:slices.IndexFunc(p.msgs, func(m Message) bool { return m.TimestampMS >= before.ReferenceTimestampMs })]
		}
		start := max(0, len(older)-historyPageSize)
		return lsHistoryTable(older[start:], start > 0), nil
	}
}

func TestARecentPageDoesNotHideAHole(t *testing.T) {
	for name, mode := range map[string]tableMode{"live": modeLive, "refresh": modeHistory} {
		t.Run(name, func(t *testing.T) {
			b, _, p := gapBackend(t, 30)
			loadedClient(t, b)
			serveHistory(b, p)
			b.store.UpdateThread("5", func(rec *threadRec) { rec.IsGroup, rec.LastActivityMS = true, gapSeenMS })
			b.handleTable(lsHistoryTable(p.msgs[len(p.msgs)-historyPageSize:], true), mode)
			openThread(t, b, "5")
			var lost []string
			for _, m := range p.msgs[5:] {
				if _, ok := b.store.FindMessage(m.ID); !ok {
					lost = append(lost, m.ID)
				}
			}
			rec, _ := b.store.Thread("5")
			if len(lost) > 0 {
				t.Fatalf("floor=%d needsCatchUp=%v, %d messages lost for good after opening the thread: %v", rec.GapFloorMS, b.needsCatchUp(rec), len(lost), lost)
			}
		})
	}
}

func TestASingleMessagePageDoesNotHideAHole(t *testing.T) {
	b, _, p := gapBackend(t, 2)
	loadedClient(t, b)
	serveHistory(b, p)
	b.store.UpdateThread("5", func(rec *threadRec) { rec.IsGroup, rec.LastActivityMS = true, gapSeenMS })
	b.handleTable(lsHistoryTable(p.msgs[len(p.msgs)-1:], true), modeLive)
	openThread(t, b, "5")
	if _, ok := b.store.FindMessage("n0000"); !ok {
		t.Fatal("the message before the page is lost for good, opening the thread does not bring it back")
	}
}

func TestAHoleIsFilledInOrder(t *testing.T) {
	b, _, p := gapBackend(t, 70)
	loadedClient(t, b)
	serveHistory(b, p)
	b.store.UpdateThread("5", func(rec *threadRec) { rec.LastActivityMS = gapSeenMS })
	b.handleTable(lsHistoryTable(p.msgs[len(p.msgs)-historyPageSize:], true), modeLive)
	openThread(t, b, "5")
	var got, want []string
	for _, m := range b.store.Messages("5", 0, 1000) {
		got = append(got, m.ID)
	}
	for _, m := range p.msgs[len(p.msgs)-len(got):] {
		want = append(want, m.ID)
	}
	if len(got) < 71 || !slices.Equal(got, want) {
		t.Fatalf("got %v", got)
	}
}

func TestALateAnswerDoesNotCloseTheGap(t *testing.T) {
	b, _, p := gapBackend(t, 60)
	retry := make(chan struct{})
	b.stubSleep(func(ctx context.Context, d time.Duration) bool {
		if d == catchUpRetryDelays[0] {
			<-retry
		}
		return ctx.Err() == nil
	})
	loadedClient(t, b)
	b.latestPageFn, b.pageBeforeFn = nil, nil
	asked := make(chan socket.Task, 20)
	b.taskFn = func(_ context.Context, tasks ...socket.Task) (*table.LSTable, error) {
		asked <- tasks[0]
		return nil, nil
	}
	answer := func(task socket.Task) {
		older := p.msgs
		if before, ok := task.(*socket.FetchMessagesTask); ok {
			older = p.msgs[:slices.IndexFunc(p.msgs, func(m Message) bool { return m.TimestampMS >= before.ReferenceTimestampMs })]
		}
		start := max(0, len(older)-historyPageSize)
		b.handleTable(lsHistoryTable(older[start:], start > 0), modeHistory)
	}
	rec, _ := b.store.Thread("5")
	scrollCtx, cancel := context.WithCancel(context.Background())
	scrolled := make(chan bool)
	go func() { scrolled <- b.fetchOlderPage(scrollCtx, rec, 0, 20) }()
	scroll := <-asked
	cancel()
	<-scrolled
	done := make(chan threadRec, 1)
	go func() { done <- catchUpNow(b, "5") }()
	latest := <-asked
	time.Sleep(20 * time.Millisecond)
	answer(scroll)
	time.Sleep(50 * time.Millisecond)
	answer(latest)
	close(retry)
	for stop := false; !stop; {
		select {
		case task := <-asked:
			answer(task)
		case <-time.After(500 * time.Millisecond):
			stop = true
		}
	}
	<-done
	b.taskFn = nil
	serveHistory(b, p)
	openThread(t, b, "5")
	rec, _ = b.store.Thread("5")
	if got := b.store.MessageCount("5"); got != len(p.msgs) {
		t.Fatalf("floor=%d needsCatchUp=%v, %d of %d messages, even after opening the thread again", rec.GapFloorMS, b.needsCatchUp(rec), got, len(p.msgs))
	}
}

func TestAMessageJustBeforeTheFloorIsFound(t *testing.T) {
	b, _, p := gapBackend(t, 59)
	lost := Message{ID: "lost", ThreadID: "5", TimestampMS: gapSeenMS - 1_500}
	p.msgs = slices.Insert(p.msgs, 5, lost)
	b.freezeGapFloors()
	rec := catchUpNow(b, "5")
	if _, ok := b.store.FindMessage("lost"); !ok {
		t.Fatalf("floor=%d needsCatchUp=%v, the message 1.5 s before the floor is never read", rec.GapFloorMS, b.needsCatchUp(rec))
	}
}

func TestAMessageWithoutRangeIsNotLost(t *testing.T) {
	b, _, p := gapBackend(t, 2)
	loadedClient(t, b)
	serveHistory(b, p)
	b.store.UpdateThread("5", func(rec *threadRec) { rec.LastActivityMS = gapSeenMS })
	orphan, next := p.msgs[6], p.msgs[7]
	b.handleTable(&table.LSTable{LSUpsertMessage: []*table.LSUpsertMessage{{ThreadKey: 5, MessageId: orphan.ID, TimestampMs: orphan.TimestampMS, SenderId: 7, Text: "x"}}}, modeLive)
	b.handleTable(&table.LSTable{LSInsertMessage: []*table.LSInsertMessage{{ThreadKey: 5, MessageId: next.ID, TimestampMs: next.TimestampMS, SenderId: 7, Text: "y"}}}, modeLive)
	openThread(t, b, "5")
	if _, ok := b.store.FindMessage(orphan.ID); !ok {
		t.Fatalf("%s was dropped and the next message hides it", orphan.ID)
	}
}

func TestALastMessageWithoutRangeIsFound(t *testing.T) {
	b, _, p := gapBackend(t, 1)
	loadedClient(t, b)
	serveHistory(b, p)
	b.store.UpdateThread("5", func(rec *threadRec) { rec.LastActivityMS = gapSeenMS })
	orphan := p.msgs[6]
	b.handleTable(&table.LSTable{
		LSUpdateOrInsertThread: []*table.LSUpdateOrInsertThread{{ThreadKey: 5, LastActivityTimestampMs: orphan.TimestampMS}},
		LSUpsertMessage:        []*table.LSUpsertMessage{{ThreadKey: 5, MessageId: orphan.ID, TimestampMs: orphan.TimestampMS, SenderId: 7, Text: "x"}},
	}, modeLive)
	openThread(t, b, "5")
	if _, ok := b.store.FindMessage(orphan.ID); !ok {
		t.Fatal("the activity of the thread must bring it back")
	}
}

func TestAMessageWithoutRangeDoesNotHideOlderOnes(t *testing.T) {
	b, _, p := gapBackend(t, 3)
	loadedClient(t, b)
	serveHistory(b, p)
	orphan := p.msgs[8]
	b.handleTable(&table.LSTable{LSUpsertMessage: []*table.LSUpsertMessage{{ThreadKey: 5, MessageId: orphan.ID, TimestampMs: orphan.TimestampMS, SenderId: 7, Text: "x"}}}, modeLive)
	openThread(t, b, "5")
	if got := b.store.MessageCount("5"); got < 4 {
		t.Fatalf("got %d messages, the ones before the orphan are lost", got)
	}
}

func groupSnapshot(status table.SyncStatus, ms int64) *table.LSTable {
	return &table.LSTable{
		LSExecuteFirstBlockForSyncTransactionV4: []*table.LSExecuteFirstBlockForSyncTransactionV4{{DatabaseID: 1, CurrentCursor: "old", NextCursor: "new", SyncStatus: status}},
		LSDeleteThenInsertThread:                []*table.LSDeleteThenInsertThread{{ThreadKey: 55, ThreadType: table.GROUP_THREAD, LastActivityTimestampMs: ms}},
		LSInsertNewMessageRange:                 []*table.LSInsertNewMessageRange{{ThreadKey: 55, MinTimestampMs: ms, MinMessageId: "mid.$last", MaxTimestampMs: ms, HasMoreBefore: true}},
		LSUpsertMessage:                         []*table.LSUpsertMessage{{ThreadKey: 55, MessageId: "mid.$last", TimestampMs: ms, SenderId: 7, Text: "dernier"}},
	}
}

func announcedGapBackend(t *testing.T) (*MetaBackend, *messagix.Client, int64) {
	t.Helper()
	b, client, _ := liveBackend(t)
	b.stubSleep(func(ctx context.Context, d time.Duration) bool { return ctx.Err() == nil })
	seen := time.Now().Add(-10 * time.Minute).UnixMilli()
	b.store.UpdateThread("55", func(rec *threadRec) { rec.IsGroup, rec.LastActivityMS = true, seen })
	b.store.PutMessage(Message{ID: "mid.$seen", ThreadID: "55", SenderID: "8", TimestampMS: seen})
	b.latestPageFn = func(context.Context, threadRec) pageResult {
		b.store.PutMessage(Message{ID: "mid.$lost", ThreadID: "55", SenderID: "8", TimestampMS: seen + 60_000})
		return pageResult{ok: true, oldestMS: seen - 60_000, oldestID: "mid.$old", hasMore: true}
	}
	return b, client, seen
}

func TestLiveResyncAnnouncesItsGap(t *testing.T) {
	b, client, _ := announcedGapBackend(t)
	b.handleMetaEvent(client, context.Background(), groupSnapshot(table.SyncStatusResync, time.Now().UnixMilli()))
	openThread(t, b, "55")
	if _, ok := b.store.FindMessage("mid.$lost"); !ok {
		rec, _ := b.store.Thread("55")
		t.Fatalf("the range starts after the last known message, floor %d, needsCatchUp %v", rec.GapFloorMS, b.needsCatchUp(rec))
	}
}

func TestAnAddedPollOptionKeepsItsLine(t *testing.T) {
	for name, tbl := range map[string]*table.LSTable{
		"add_option": {
			LSInsertMessage:   []*table.LSInsertMessage{{ThreadKey: 55, MessageId: "mid.$opt", TimestampMs: time.Now().UnixMilli(), SenderId: 8, IsAdminMessage: true, Text: "Théo added \"Tacos\" to the poll."}},
			LSAddPollOptionV2: []*table.LSAddPollOptionV2{{OptionID: 13, PollID: 900, OptionText: "Tacos", ThreadKey: 55, MessageID: "mid.$opt", MessageEventType: table.PollEventAddOption}},
		},
		"history": {
			LSInsertNewMessageRange: []*table.LSInsertNewMessageRange{{ThreadKey: 55, MinTimestampMs: 1, MinMessageId: "mid.$opt"}},
			LSUpsertMessage:         []*table.LSUpsertMessage{{ThreadKey: 55, MessageId: "mid.$opt", TimestampMs: time.Now().UnixMilli(), SenderId: 8, IsAdminMessage: true, Text: "Théo added \"Tacos\" to the poll."}},
			LSAddPollOptionV2:       []*table.LSAddPollOptionV2{{OptionID: 13, PollID: 900, OptionText: "Tacos", ThreadKey: 55, MessageID: "mid.$opt", MessageEventType: table.PollEventAddOption}},
		},
		"add_and_vote": {
			LSInsertMessage:   []*table.LSInsertMessage{{ThreadKey: 55, MessageId: "mid.$opt", TimestampMs: time.Now().UnixMilli(), SenderId: 8, IsAdminMessage: true, Text: "Théo added \"Tacos\" to the poll."}},
			LSAddPollOptionV2: []*table.LSAddPollOptionV2{{OptionID: 13, PollID: 900, OptionText: "Tacos", ThreadKey: 55, MessageID: "mid.$opt", MessageEventType: table.PollEventAddVotedOption}},
			LSAddPollVoteV2:   []*table.LSAddPollVote{{OptionID: 13, PollID: 900, ContactID: 8, ThreadKey: 55, MessageID: "mid.$opt", MessageEventType: table.PollEventAddVotedOption}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			b, _ := groupBackend(t)
			b.handleTable(tbl, modeLive)
			line, ok := b.store.FindMessage("mid.$opt")
			if !ok || !line.System {
				t.Fatalf("the line has a text but was not stored: found=%v", ok)
			}
			if line.Text != "Théo a ajouté « Tacos » au sondage" {
				t.Fatalf("got %q", line.Text)
			}
		})
	}
}

func TestMergedThreadAnnouncesTheMessagesItBringsIn(t *testing.T) {
	for _, dated := range []struct {
		name     string
		legacy   int64
		announce bool
	}{{"between two shown messages", 200, true}, {"older than the list", 50, false}} {
		t.Run(dated.name, func(t *testing.T) {
			b, buf, _ := loggedInBackend(t)
			b.store.UpdateThread("777", func(rec *threadRec) { rec.IsGroup, rec.E2EE = true, true })
			b.store.UpdateThread("555", func(rec *threadRec) { rec.IsGroup = true })
			b.store.PutMessage(Message{ID: "wa-1", ThreadID: "777", SenderID: "7", TimestampMS: 100})
			b.store.PutMessage(Message{ID: "wa-2", ThreadID: "777", SenderID: "7", TimestampMS: 300})
			b.store.PutMessage(Message{ID: "mid.$legacy", ThreadID: "555", SenderID: "8", TimestampMS: dated.legacy})

			b.handleTable(&table.LSTable{
				LSVerifyHybridThreadExists: []*table.LSVerifyHybridThreadExists{{ThreadKey: 555, ThreadJID: 777, ThreadType: table.ENCRYPTED_OVER_WA_GROUP, LastActivityTimestampMS: 300}},
			}, modeLive)

			if _, ok := b.store.MessageInThread("777", "mid.$legacy"); !ok {
				t.Fatal("setup: the message must have moved")
			}
			seen := map[string]int{}
			for _, event := range backfilledEvents(t, buf) {
				if event.Missed {
					t.Fatal("a moved message must not be announced as missed")
				}
				for _, msg := range event.Messages {
					seen[event.ThreadID+"/"+msg.ID]++
				}
			}
			if dated.announce && seen["777/mid.$legacy"] != 1 {
				t.Fatalf("the app never hears about the moved message, got %v", seen)
			}
			if seen["777/wa-1"]+seen["777/wa-2"] != 0 {
				t.Fatalf("known messages must not be sent again, got %v", seen)
			}
		})
	}
}

type countingSocket struct{ resets int }

func (c *countingSocket) IsConnected() bool             { return true }
func (c *countingSocket) ForceReconnect()               { c.resets++ }
func (c *countingSocket) Connect(context.Context) error { return nil }

func TestASilentConnectionIsReopened(t *testing.T) {
	b, _, _ := loggedInBackend(t)
	now := time.Now()
	b.lsUpMS = now.Add(-time.Hour).UnixMilli()
	at := func(ago time.Duration) []Message { return []Message{{ID: "m", TimestampMS: now.Add(-ago).UnixMilli()}} }
	client := &countingSocket{}
	b.reviveLS(client, nil, now)
	b.reviveLS(client, at(2*time.Hour), now)
	b.reviveLS(client, at(10*time.Second), now)
	if client.resets != 0 {
		t.Fatal("old messages and messages still on their way prove nothing")
	}
	b.reviveLS(client, at(20*time.Minute), now)
	b.reviveLS(client, at(20*time.Minute), now.Add(time.Minute))
	if client.resets != 1 {
		t.Fatalf("a message missed while connected must reopen the connection once, got %d", client.resets)
	}
	b.reviveLS(client, at(20*time.Minute), now.Add(reviveInterval))
	if client.resets != 2 {
		t.Fatalf("got %d", client.resets)
	}
}

func TestTheListAnswerDoesNotMoveTheLiveCursor(t *testing.T) {
	b, _, _ := loggedInBackend(t)
	client := loadedClient(t, b)
	block := func(cursor string) []*table.LSExecuteFirstBlockForSyncTransactionV4 {
		return []*table.LSExecuteFirstBlockForSyncTransactionV4{{DatabaseID: 1, CurrentCursor: "seen", NextCursor: cursor}}
	}
	client.PostHandlePublishResponse(&table.LSTable{LSExecuteFirstBlockForSyncTransactionV4: block("live")})
	page := inboxPage(20, 4_000_000, true)
	page.LSExecuteFirstBlockForSyncTransactionV4 = block("list")
	b.taskFn = func(context.Context, ...socket.Task) (*table.LSTable, error) { return page, nil }
	b.stubSleep(func(ctx context.Context, d time.Duration) bool { return true })
	b.store.SetListed(5_000_000)
	b.inboxEnd.Store(inboxRange(inboxPage(10, 9_000_000, true)))
	b.readMissedThreads(context.Background(), client, 9_500_000)
	if got := client.GetCursor(syncGroupInbox); got != "live" || b.store.Listed() != 9_500_000 {
		t.Fatalf("the cursor must only follow what the live stream delivered, got %q", got)
	}
}

func TestALiveResyncWithoutRowsAnnouncesEveryGap(t *testing.T) {
	b, client, seen := announcedGapBackend(t)
	b.handleMetaEvent(client, context.Background(), &table.LSTable{
		LSExecuteFirstBlockForSyncTransactionV4: []*table.LSExecuteFirstBlockForSyncTransactionV4{{DatabaseID: 1, CurrentCursor: "old", NextCursor: "new", SyncStatus: table.SyncStatusResync}},
	})
	if rec, _ := b.store.Thread("55"); rec.GapFloorMS != seen {
		t.Fatalf("got the floor %d, a later message would hide what the reset skipped", rec.GapFloorMS)
	}
}
