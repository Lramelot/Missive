package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
)

type inboxPages struct {
	pages  []*table.LSTable
	asked  []int64
	failAt int
}

func inboxPage(key, activityMS int64, more bool) *table.LSTable {
	return &table.LSTable{
		LSDeleteThenInsertThread:      []*table.LSDeleteThenInsertThread{{ThreadKey: key, ThreadType: table.GROUP_THREAD, LastActivityTimestampMs: activityMS}},
		LSUpsertSyncGroupThreadsRange: []*table.LSUpsertSyncGroupThreadsRange{{SyncGroup: syncGroupInbox, ParentThreadKey: -1, MinLastActivityTimestampMS: activityMS, MinThreadKey: key, HasMoreBefore: more}},
	}
}

func (p *inboxPages) run(_ context.Context, tasks ...socket.Task) (*table.LSTable, error) {
	task := tasks[0].(*socket.FetchThreadsTask)
	p.asked = append(p.asked, task.ReferenceThreadKey)
	if len(p.asked) == p.failAt {
		return nil, errors.New("offline")
	}
	return p.pages[len(p.asked)-1], nil
}

func listBackend(t *testing.T, pages *inboxPages) (*MetaBackend, func(first *table.LSTable, startedMS int64)) {
	t.Helper()
	b, _, _ := loggedInBackend(t)
	client := loadedClient(t, b)
	b.stubSleep(func(ctx context.Context, d time.Duration) bool { return ctx.Err() == nil })
	b.taskFn = pages.run
	return b, func(first *table.LSTable, startedMS int64) {
		b.handleTable(first, modeHistory)
		b.inboxEnd.Store(inboxRange(first))
		b.readMissedThreads(context.Background(), client, startedMS)
	}
}

func TestAQuietGroupBehindTheFirstPageIsCaughtUp(t *testing.T) {
	pages := &inboxPages{pages: []*table.LSTable{inboxPage(20, 8_000_000, true), inboxPage(5, 6_000_000, true), inboxPage(30, 4_000_000, true)}}
	b, refresh := listBackend(t, pages)
	b.store.PutMessage(Message{ID: "known", ThreadID: "5", TimestampMS: 5_000_000})
	b.store.UpdateThread("5", func(rec *threadRec) { rec.IsGroup, rec.LastActivityMS = true, 5_000_000 })
	b.store.SetListed(5_500_000)
	refresh(inboxPage(10, 9_000_000, true), 9_500_000)
	if rec, _ := b.store.Thread("5"); rec.LastActivityMS != 6_000_000 || !b.needsCatchUp(rec) {
		t.Fatalf("a group with news behind the first page must be noticed, last activity %d", rec.LastActivityMS)
	}
	if !slices.Equal(pages.asked, []int64{10, 20, 5}) {
		t.Fatalf("the list must be read until the last checked time, got %v", pages.asked)
	}
	pages.asked = nil
	refresh(inboxPage(10, 9_000_000, true), 9_600_000)
	if len(pages.asked) != 0 {
		t.Fatalf("a first page that reaches the last checked time is enough, got %v", pages.asked)
	}
}

func TestAnIncompleteThreadListIsReadAgain(t *testing.T) {
	pages := &inboxPages{failAt: 2, pages: []*table.LSTable{inboxPage(20, 8_000_000, true), nil, inboxPage(20, 8_000_000, true), inboxPage(30, 4_000_000, true)}}
	b, refresh := listBackend(t, pages)
	b.store.SetListed(5_000_000)
	refresh(inboxPage(10, 9_000_000, true), 9_500_000)
	if got := b.store.Listed(); got != 5_000_000 {
		t.Fatalf("a failed page must not mark the list as read, got %d", got)
	}
	refresh(inboxPage(10, 9_000_000, true), 9_600_000)
	if got := b.store.Listed(); got != 9_600_000 || len(pages.asked) != 4 {
		t.Fatalf("the next refresh must finish the list, got %d after %v", got, pages.asked)
	}
	b.inboxEnd.Store(nil)
	b.readMissedThreads(context.Background(), b.currentClient(), 9_900_000)
	if got := b.store.Listed(); got != 9_600_000 {
		t.Fatalf("a refresh without an answer proves nothing, got %d", got)
	}
}

func TestReadingTheThreadListIsBounded(t *testing.T) {
	pages := &inboxPages{}
	for i := range int64(maxMissedThreadPages + 5) {
		pages.pages = append(pages.pages, inboxPage(100+i, 8_000_000-i, true))
	}
	b, refresh := listBackend(t, pages)
	refresh(inboxPage(10, 9_000_000, true), 9_500_000)
	if len(pages.asked) != maxMissedThreadPages || b.store.Listed() != 9_500_000 {
		t.Fatalf("got %d requests, list read at %d", len(pages.asked), b.store.Listed())
	}
	stuck := &inboxPages{pages: []*table.LSTable{inboxPage(10, 9_700_000, true)}}
	b.taskFn = stuck.run
	refresh(inboxPage(10, 9_700_000, true), 9_800_000)
	if len(stuck.asked) != 1 {
		t.Fatalf("a page that does not move back must stop the reading, got %v", stuck.asked)
	}
}

func TestEverySyncReadsTheWholeList(t *testing.T) {
	for name, sync := range map[string]func(b *MetaBackend, client *messagix.Client){
		"connection": func(b *MetaBackend, client *messagix.Client) { b.syncThreads(context.Background(), client, true) },
		"resync":     func(b *MetaBackend, client *messagix.Client) { b.syncThreads(context.Background(), client, false) },
		"periodic":   func(b *MetaBackend, _ *messagix.Client) { b.refreshPeriodically() },
	} {
		t.Run(name, func(t *testing.T) {
			b, client, _ := historySyncBackend(t, &failingHistory{})
			b.stubSleep(func(ctx context.Context, d time.Duration) bool { return ctx.Err() == nil })
			now := time.Now().UnixMilli()
			missed := now - 20*3_600_000
			b.store.PutMessage(Message{ID: "known", ThreadID: "777", TimestampMS: missed - 21_600_000})
			b.store.UpdateThread("777", func(rec *threadRec) { rec.IsGroup, rec.LastActivityMS = true, missed-21_600_000 })
			for i := range 120 {
				b.store.UpdateThread(strconv.Itoa(1000+i), func(rec *threadRec) { rec.LastActivityMS = now - 40*3_600_000 })
			}
			b.refreshFn = func(context.Context, *messagix.Client) bool {
				b.inboxEnd.Store(inboxRange(inboxPage(1000, now-60_000, true)))
				return false
			}
			b.taskFn = (&inboxPages{pages: []*table.LSTable{inboxPage(777, missed, false)}}).run
			asked := make(chan string, 200)
			b.latestPageFn = func(_ context.Context, rec threadRec) pageResult { asked <- rec.ID; return pageResult{ok: true} }
			sync(b, client)
			for {
				select {
				case id := <-asked:
					if id == "777" {
						return
					}
				case <-time.After(5 * time.Second):
					t.Fatal("the quiet group was never asked for its messages")
				}
			}
		})
	}
}

func TestTheListReadTimeIsKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache.json")
	store := NewStore()
	store.SetListed(7_000)
	if err := store.Save(path); err != nil {
		t.Fatal(err)
	}
	next := NewStore()
	if err := next.Load(path); err != nil || next.Listed() != 7_000 {
		t.Fatalf("got %d, %v", next.Listed(), err)
	}
	next.Clear()
	if next.Listed() != 0 {
		t.Fatal("another account must start from nothing")
	}
}

func TestTheRestOfALongListIsReadLater(t *testing.T) {
	pages := &inboxPages{}
	for i := range int64(maxMissedThreadPages + 1) {
		pages.pages = append(pages.pages, inboxPage(100+i, 8_900_000_000-i*1_000_000, true))
	}
	pages.pages = append(pages.pages, inboxPage(5, 8_800_000_000, false))
	b, refresh := listBackend(t, pages)
	b.store.PutMessage(Message{ID: "known", ThreadID: "5", TimestampMS: 5_000_000})
	b.store.UpdateThread("5", func(rec *threadRec) { rec.IsGroup, rec.LastActivityMS = true, 5_000_000 })
	b.store.SetListed(5_500_000)
	saved := filepath.Join(t.TempDir(), "saved.json")
	for i := range int64(3) {
		_ = os.Remove(saved)
		waitFor(t, 5*time.Second, func() bool {
			b.store.SetListRest(b.store.ListRest())
			_ = b.store.Save(saved)
			_, err := os.Stat(saved)
			return err == nil
		})
		b.store.SetListRest(nil)
		if err := b.store.Load(saved); err != nil {
			t.Fatal(err)
		}
		refresh(inboxPage(10, 9_000_000_000, true), 9_500_000_000+i*900_000)
	}
	if rec, _ := b.store.Thread("5"); rec.LastActivityMS != 8_800_000_000 || len(pages.asked) != maxMissedThreadPages+2 {
		t.Fatalf("last activity %d after %d pages", rec.LastActivityMS, len(pages.asked))
	}
}

func TestAFastClockDoesNotSkipTheList(t *testing.T) {
	b, _, _ := liveBackend(t)
	newest := time.Now().Add(-time.Hour).UnixMilli()
	b.store.UpdateThread("5", func(rec *threadRec) { rec.LastActivityMS = newest })
	b.refreshFn = func(context.Context, *messagix.Client) bool {
		b.inboxEnd.Store(inboxRange(inboxPage(5, newest, false)))
		return false
	}
	b.refreshPeriodically()
	if got := b.store.Listed(); got != newest {
		t.Fatalf("the list is marked as read %v after the last known activity", time.Duration(got-newest)*time.Millisecond)
	}
}
