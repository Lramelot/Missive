package main

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"time"

	"go.mau.fi/mautrix-meta/pkg/messagix"
	"go.mau.fi/mautrix-meta/pkg/messagix/graphql"
	"go.mau.fi/mautrix-meta/pkg/messagix/socket"
	"go.mau.fi/mautrix-meta/pkg/messagix/table"
	"go.mau.fi/mautrix-meta/pkg/messagix/types"
)

const (
	syncGroupInbox        = 1
	syncGroupE2EE         = 95
	threadRefreshTimeout  = 25 * time.Second
	listAnswerTimeout     = 8 * time.Second
	silenceConfirmDelay   = 15 * time.Second
	silentReloadInterval  = 6 * time.Hour
	maxInboxThreadPages   = 5
	maxMissedThreadPages  = 10
	listedSlack           = 5 * time.Minute
	maxE2EEThreadPages    = 10
	contactBatchSize      = 10
	maxContactsPerSync    = 200
	contactFetchTimeout   = 30 * time.Second
	firstPageActivityRef  = 9999999999999
	threadPageDelay       = 500 * time.Millisecond
	targetInboxThreadSize = 100
	threadRangeWait       = 4 * time.Second
	heavySyncInterval     = 30 * time.Minute
	heavySyncRetryDelay   = 2 * time.Minute
	threadListDelay       = 2 * time.Second
	threadListInterval    = time.Minute
)

func (b *MetaBackend) emitReady() {
	b.out.Emit(EventThreads, ThreadsEvent{Threads: b.store.ListThreads(0)})
	b.out.Emit(EventReady, ReadyEvent{User: b.currentUser()})
}

func (b *MetaBackend) syncThreads(ctx context.Context, client *messagix.Client, first bool) {
	b.startSync(ctx, client, first, first)
}

func (b *MetaBackend) startSync(ctx context.Context, client *messagix.Client, first, announce bool) {
	b.syncMu.Lock()
	started := b.syncing.CompareAndSwap(false, true)
	b.syncPending = b.syncPending || !started
	b.syncPendingFirst = b.syncPendingFirst || first
	if started {
		first, b.syncPendingFirst = b.syncPendingFirst, false
	}
	b.syncMu.Unlock()
	if started {
		b.runSync(ctx, client, first, announce)
	} else if announce {
		b.emitReady()
	}
}

func (b *MetaBackend) finishSync() {
	b.syncMu.Lock()
	pending := b.syncPending
	b.syncPending = false
	b.syncing.Store(false)
	b.syncMu.Unlock()
	if !pending {
		return
	}
	if ctx, client, ok := b.liveConnection(); ok {
		goSafe(b.log, "sync_threads", func() { b.startSync(ctx, client, false, false) })
	}
}

func (b *MetaBackend) runSync(ctx context.Context, client *messagix.Client, first, announce bool) {
	defer b.finishSync()
	startedMS := time.Now().UnixMilli()
	refreshCtx, cancel := context.WithTimeout(ctx, threadRefreshTimeout)
	expired := b.refreshThreads(refreshCtx, client)
	cancel()
	if ctx.Err() != nil || !b.isCurrent(client) {
		return
	}
	if announce {
		b.emitReady()
	}
	b.saveState(client, true)
	if expired && b.fullReconnect("thread list unavailable", true) {
		return
	}
	b.readMissedThreads(ctx, client, min(startedMS, b.store.NewestActivity()))
	previousHeavy := b.lastHeavySync.Load()
	heavy := b.shouldRunHeavySync(first)
	threads := b.e2eeThreads()
	if heavy {
		due := threads
		if !first && previousHeavy != 0 {
			due = b.threadsWithNews(threads)
		}
		b.runHeavySync(ctx, client, due, previousHeavy)
		b.refreshExpiringAvatars(ctx)
	}
	goSafe(b.log, "stale_catch_up", func() {
		if b.sleep(ctx, staleCatchUpDelay) {
			b.catchUpStaleThreads()
		}
	})
	if first && ctx.Err() == nil {
		b.paginateThreads(ctx, client, syncGroupInbox, maxInboxThreadPages, func() bool {
			return b.store.ThreadCount() < targetInboxThreadSize
		})
		b.paginateE2EEThreads(ctx, client, maxE2EEThreadPages)
		b.runHeavySync(ctx, client, b.discoveredThreads(threads), previousHeavy)
	}
	if heavy && ctx.Err() == nil {
		b.logThreadSummary(first)
	}
}

func (b *MetaBackend) runHeavySync(ctx context.Context, client *messagix.Client, threads []threadRec, previous int64) {
	stamp := b.lastHeavySync.Load()
	b.resolveMissingContacts(ctx, client)
	if !b.historyEnrolled() {
		return
	}
	_, svc, err := b.historyClient()
	if err == nil {
		previous = max(previous, 1)
		err = b.applyHistory(ctx, svc, threads)
	}
	if err != nil && b.lastHeavySync.CompareAndSwap(stamp, previous) {
		b.heavyRetryMS.Store(time.Now().Add(heavySyncRetryDelay).UnixMilli())
	}
}

func (b *MetaBackend) threadsWithNews(threads []threadRec) []threadRec {
	return slices.DeleteFunc(slices.Clone(threads), func(rec threadRec) bool {
		_, due := b.historyDue.Load(rec.ID)
		return !due && b.store.MessageCount(rec.ID) > 0 && !b.needsCatchUp(rec)
	})
}

func (b *MetaBackend) discoveredThreads(known []threadRec) []threadRec {
	return slices.DeleteFunc(b.e2eeThreads(), func(rec threadRec) bool {
		return slices.ContainsFunc(known, func(k threadRec) bool { return k.ID == rec.ID })
	})
}

func (b *MetaBackend) refreshPeriodically() {
	ctx, client, ok := b.liveConnection()
	if !ok || !b.syncing.CompareAndSwap(false, true) {
		return
	}
	defer b.finishSync()
	startedMS := time.Now().UnixMilli()
	refreshCtx, cancel := context.WithTimeout(ctx, threadRefreshTimeout)
	expired := b.refreshThreads(refreshCtx, client)
	cancel()
	if expired && b.fullReconnect("thread list unavailable", true) {
		return
	}
	b.readMissedThreads(ctx, client, min(startedMS, b.store.NewestActivity()))
	if ctx.Err() == nil {
		b.catchUpStaleThreads()
	}
}

type messagixStateView struct {
	Configs struct {
		VersionID          int64
		BrowserConfigTable struct {
			LSPlatformMessengerSyncParams struct {
				Contact string `json:"contact"`
			}
		}
	}
}

func (b *MetaBackend) messagixSyncConfig(client *messagix.Client) (int64, string, error) {
	b.stateMu.Lock()
	raw, err := client.DumpState()
	b.stateMu.Unlock()
	if err != nil {
		return 0, "", err
	} else if raw == nil {
		return 0, "", errors.New("messagix state not available yet")
	}
	return parseMessagixSyncConfig(raw)
}

func parseMessagixSyncConfig(raw []byte) (int64, string, error) {
	var view messagixStateView
	if err := json.Unmarshal(raw, &view); err != nil {
		return 0, "", err
	} else if view.Configs.VersionID == 0 {
		return 0, "", errors.New("messagix version id unknown")
	}
	return view.Configs.VersionID, view.Configs.BrowserConfigTable.LSPlatformMessengerSyncParams.Contact, nil
}

func (b *MetaBackend) syncE2EEThreadList(ctx context.Context, client *messagix.Client) error {
	version, params, err := b.messagixSyncConfig(client)
	if err != nil {
		return err
	}
	vars := &graphql.LSPlatformGraphQLLightspeedVariables{Database: syncGroupE2EE, Version: version}
	if params != "" {
		vars.SyncParams = params
	}
	tbl, err := client.GetHTTP().MakeLSRequest(ctx, vars, 1)
	if err != nil {
		return err
	}
	b.log.Debug().
		Int("thread_rows", len(tbl.LSUpdateOrInsertThread)+len(tbl.LSDeleteThenInsertThread)).
		Int("hybrid_rows", len(tbl.LSVerifyHybridThreadExists)).
		Msg("Synced encrypted thread list")
	b.handleTable(tbl, modeHistory)
	b.applySync(client, tbl)
	return nil
}

func (b *MetaBackend) requestE2EEThreadList() {
	if _, _, ok := b.liveConnection(); !ok || !b.threadListAsked.CompareAndSwap(false, true) {
		return
	}
	life, gen := b.lifeCtx(), b.generation()
	goSafe(b.log, "e2ee_thread_list", func() {
		since := time.Duration(time.Now().UnixMilli()-b.threadListMS.Load()) * time.Millisecond
		slept := b.sleep(life, max(threadListDelay, threadListInterval-since))
		b.threadListAsked.Store(false)
		ctx, client, ok := b.liveConnection()
		if !slept || !ok || b.generation() != gen {
			return
		}
		b.threadListMS.Store(time.Now().UnixMilli())
		ctx, cancel := context.WithTimeout(ctx, threadRefreshTimeout)
		defer cancel()
		sync := b.threadListFn
		if sync == nil {
			sync = b.syncE2EEThreadList
		}
		if err := sync(ctx, client); err != nil {
			b.log.Warn().Err(err).Msg("Failed to sync the list after an unknown encrypted thread")
		}
	})
}

func (b *MetaBackend) paginateE2EEThreads(ctx context.Context, client *messagix.Client, maxPages int) {
	for page := 0; page < maxPages; page++ {
		keyStore := client.GetSyncGroupKeyStore(syncGroupE2EE)
		if keyStore == nil || !keyStore.HasMoreBefore {
			return
		}
		prevMin, prevActivity := keyStore.MinThreadKey, keyStore.MinLastActivityTimestampMs
		gen := client.ThreadRangeGeneration(syncGroupE2EE)
		_, tbl, err := client.FetchMoreThreads(ctx, syncGroupE2EE)
		if err != nil {
			b.log.Warn().Err(err).Msg("Failed to fetch more encrypted threads")
			return
		}
		if tbl != nil {
			b.handleTable(tbl, modeHistory)
			if threadListEnded(tbl, syncGroupE2EE) {
				return
			}
		}
		waitCtx, cancel := context.WithTimeout(ctx, threadRangeWait)
		err = client.WaitForThreadRange(waitCtx, syncGroupE2EE, gen)
		cancel()
		keyStore = client.GetSyncGroupKeyStore(syncGroupE2EE)
		b.log.Debug().Err(err).Int("page", page).Bool("more", keyStore != nil && keyStore.HasMoreBefore).Msg("Encrypted thread page")
		if err != nil || keyStore == nil || (keyStore.MinThreadKey == prevMin && keyStore.MinLastActivityTimestampMs == prevActivity) {
			return
		}
		if !sleepCtx(ctx, threadPageDelay) {
			return
		}
	}
}

func threadListEnded(tbl *table.LSTable, syncGroup int64) bool {
	return slices.ContainsFunc(tbl.LSUpsertSyncGroupThreadsRange, func(r *table.LSUpsertSyncGroupThreadsRange) bool {
		return r.SyncGroup == syncGroup && !r.HasMoreBefore
	})
}

func (b *MetaBackend) shouldRunHeavySync(first bool) bool {
	now := time.Now().UnixMilli()
	last := b.lastHeavySync.Load()
	if !first && (now < b.heavyRetryMS.Load() || last != 0 && now-last < heavySyncInterval.Milliseconds()) {
		return false
	}
	return b.lastHeavySync.CompareAndSwap(last, now)
}

func (b *MetaBackend) refreshThreads(ctx context.Context, client *messagix.Client) (tokensExpired bool) {
	b.inboxEnd.Store(nil)
	if b.refreshFn != nil {
		return b.refreshFn(ctx, client)
	}
	if err := b.syncE2EEThreadList(ctx, client); err != nil {
		b.log.Warn().Err(err).Msg("Failed to sync encrypted thread list")
		tokensExpired = errors.Is(err, types.ErrPleaseReloadPage)
	}
	end, silent, err := b.requestThreads(ctx, client, 0, firstPageActivityRef)
	if err != nil {
		b.log.Warn().Err(err).Msg("Failed to refresh thread list")
	} else if silent {
		b.confirmSilence(client)
	}
	b.inboxEnd.Store(end)
	return tokensExpired
}

func (b *MetaBackend) connectedSince(client *messagix.Client) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.client != client || b.connState != StateConnected {
		return 0
	}
	return b.lsUpMS
}

func (b *MetaBackend) confirmSilence(client *messagix.Client) {
	received, since := b.streamTables.Load(), b.connectedSince(client)
	if since == 0 {
		return
	}
	life := b.lifeCtx()
	goSafe(b.log, "silent_stream", func() {
		if b.sleep(life, silenceConfirmDelay) && b.streamTables.Load() == received && b.connectedSince(client) == since {
			b.onSilence(client, time.Now())
		}
	})
}

func (b *MetaBackend) onSilence(client lsSocket, now time.Time) {
	b.mu.Lock()
	b.silences++
	reload := b.silences > 1 && now.Sub(b.silentReload) >= silentReloadInterval
	revive := b.silences == 1 && b.mayReviveLocked(now)
	b.mu.Unlock()
	b.log.Warn().Bool("reload", reload).Bool("reconnect", revive).Msg("Meta did not answer the thread list request")
	if revive {
		client.ForceReconnect()
	}
	if reload && b.fullReconnect("live stream silent", true) {
		b.mu.Lock()
		b.silentReload = now
		b.mu.Unlock()
	}
}

func (b *MetaBackend) requestThreads(ctx context.Context, client *messagix.Client, key, activityMS int64) (end *table.LSUpsertSyncGroupThreadsRange, silent bool, err error) {
	for len(b.listRanges) > 0 {
		<-b.listRanges
	}
	received := b.streamTables.Load()
	tbl, err := b.executeSendTasks(ctx, client, &socket.FetchThreadsTask{
		ParentThreadKey:            -1,
		ReferenceThreadKey:         key,
		ReferenceActivityTimestamp: activityMS,
		SyncGroup:                  syncGroupInbox,
		Cursor:                     client.GetCursor(syncGroupInbox),
	})
	if err != nil {
		return nil, false, err
	}
	if tbl != nil {
		b.handleTable(tbl, modeHistory)
		if lsTaskFailure(tbl) != nil {
			return nil, false, errors.New("Meta rejected the thread list request")
		}
		b.applySync(client, threadRangesOnly(tbl))
		end = inboxRange(tbl)
		if end != nil || len(tbl.LSDeleteThenInsertThread)+len(tbl.LSUpdateOrInsertThread) > 0 {
			return end, false, nil
		}
	}
	timer := time.NewTimer(b.listWait)
	defer timer.Stop()
	for {
		select {
		case end = <-b.listRanges:
			if !end.HasMoreBefore || end.MinLastActivityTimestampMS < activityMS {
				return end, false, nil
			}
		case <-timer.C:
			return nil, b.streamTables.Load() == received, nil
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
}

func (b *MetaBackend) noteStreamTable(tbl *table.LSTable) {
	blocks := tbl.GetLSExecuteFirstBlockForSyncTransactionV4()
	if len(blocks) > 0 && !slices.ContainsFunc(blocks, func(block *table.LSExecuteFirstBlockForSyncTransactionV4) bool {
		return block.DatabaseID == syncGroupInbox
	}) {
		return
	}
	b.streamTables.Add(1)
	b.mu.Lock()
	b.silences = 0
	b.mu.Unlock()
	if end := inboxRange(tbl); end != nil {
		select {
		case b.listRanges <- end:
		default:
		}
	}
}

func threadRangesOnly(tbl *table.LSTable) *table.LSTable {
	return &table.LSTable{LSUpsertSyncGroupThreadsRange: tbl.LSUpsertSyncGroupThreadsRange}
}

func inboxRange(tbl *table.LSTable) *table.LSUpsertSyncGroupThreadsRange {
	for _, r := range tbl.LSUpsertSyncGroupThreadsRange {
		if r.SyncGroup == syncGroupInbox && (r.ParentThreadKey == -1 || r.ParentThreadKey == 0 && !r.HasMoreBefore) {
			return r
		}
	}
	return nil
}

func (b *MetaBackend) readMissedThreads(ctx context.Context, client *messagix.Client, startedMS int64) {
	end := b.inboxEnd.Swap(nil)
	if end == nil {
		return
	}
	since := b.store.Listed() - listedSlack.Milliseconds()
	rest, ok := b.readThreadsUntil(ctx, client, end, since)
	if !ok || ctx.Err() != nil || !b.isCurrent(client) {
		return
	}
	later := b.store.ListRest()
	if rest != nil && since > 0 {
		if later != nil {
			since = min(since, later.SinceMS)
		}
		b.store.SetListRest(restOfList(rest, since))
		later = nil
	}
	b.store.SetListed(startedMS)
	b.persistSoon()
	if later == nil {
		return
	}
	rest, ok = b.readThreadsUntil(ctx, client, &table.LSUpsertSyncGroupThreadsRange{MinThreadKey: later.Key, MinLastActivityTimestampMS: later.ActivityMS, HasMoreBefore: true}, later.SinceMS)
	if !ok || ctx.Err() != nil || !b.isCurrent(client) {
		return
	}
	b.store.SetListRest(restOfList(rest, later.SinceMS))
	b.persistSoon()
}

type unreadList struct {
	Key        int64 `json:"key"`
	ActivityMS int64 `json:"activity_ms"`
	SinceMS    int64 `json:"since_ms"`
}

func restOfList(end *table.LSUpsertSyncGroupThreadsRange, sinceMS int64) *unreadList {
	if end == nil {
		return nil
	}
	return &unreadList{Key: end.MinThreadKey, ActivityMS: end.MinLastActivityTimestampMS, SinceMS: sinceMS}
}

func (b *MetaBackend) readThreadsUntil(ctx context.Context, client *messagix.Client, end *table.LSUpsertSyncGroupThreadsRange, sinceMS int64) (rest *table.LSUpsertSyncGroupThreadsRange, ok bool) {
	for page := 0; end.HasMoreBefore && end.MinLastActivityTimestampMS > sinceMS; page++ {
		if page == maxMissedThreadPages {
			return end, true
		}
		if !b.sleep(ctx, threadPageDelay) {
			return nil, false
		}
		next := b.readThreadsBefore(ctx, client, end)
		if next == nil || next.HasMoreBefore && next.MinLastActivityTimestampMS >= end.MinLastActivityTimestampMS {
			return nil, false
		}
		end = next
	}
	return nil, true
}

func (b *MetaBackend) readThreadsBefore(ctx context.Context, client *messagix.Client, end *table.LSUpsertSyncGroupThreadsRange) *table.LSUpsertSyncGroupThreadsRange {
	ctx, cancel := context.WithTimeout(ctx, threadRefreshTimeout)
	defer cancel()
	next, _, err := b.requestThreads(ctx, client, end.MinThreadKey, end.MinLastActivityTimestampMS)
	if err != nil {
		b.log.Warn().Err(err).Msg("Failed to read the rest of the thread list")
	}
	return next
}

func (b *MetaBackend) paginateThreads(ctx context.Context, client *messagix.Client, syncGroup int64, maxPages int, wantMore func() bool) {
	var prevMin int64
	for page := 0; page < maxPages; page++ {
		if wantMore != nil && !wantMore() {
			return
		}
		gen := client.ThreadRangeGeneration(syncGroup)
		keyStore, tbl, err := client.FetchMoreThreads(ctx, syncGroup)
		if err != nil {
			b.log.Warn().Err(err).Int64("sync_group", syncGroup).Msg("Failed to fetch more threads")
			return
		} else if tbl == nil {
			return
		}
		b.handleTable(tbl, modeHistory)
		waitCtx, cancel := context.WithTimeout(ctx, b.listWait)
		_ = client.WaitForThreadRange(waitCtx, syncGroup, gen)
		cancel()
		if keyStore == nil || !keyStore.HasMoreBefore || keyStore.MinThreadKey == prevMin {
			return
		}
		prevMin = keyStore.MinThreadKey
		if !sleepCtx(ctx, threadPageDelay) {
			return
		}
	}
}

func (b *MetaBackend) resolveMissingContacts(ctx context.Context, client *messagix.Client) {
	var missing []string
	for _, id := range b.store.Stats().ContactsMissing {
		if _, requested := b.contactsRequested.Load(id); !requested {
			missing = append(missing, id)
		}
	}
	if len(missing) > maxContactsPerSync {
		missing = missing[:maxContactsPerSync]
	}
	b.fetchContacts(ctx, client, missing)
}

func (b *MetaBackend) fetchContacts(ctx context.Context, client *messagix.Client, ids []string) {
	for start := 0; start < len(ids); start += contactBatchSize {
		end := min(start+contactBatchSize, len(ids))
		tasks := make([]socket.Task, 0, end-start)
		for _, id := range ids[start:end] {
			contactID, err := strconv.ParseInt(id, 10, 64)
			if err != nil || contactID <= 0 {
				continue
			}
			b.contactsRequested.Store(id, true)
			tasks = append(tasks, &socket.GetContactsFullTask{ContactID: contactID})
		}
		if len(tasks) == 0 {
			continue
		}
		tbl, err := client.ExecuteTasks(ctx, tasks...)
		if err != nil {
			b.log.Warn().Err(err).Int("count", len(tasks)).Msg("Failed to fetch contacts")
			return
		}
		b.handleTable(contactsOnly(tbl), modeHistory)
	}
}

func contactsOnly(tbl *table.LSTable) *table.LSTable {
	if tbl == nil {
		return nil
	}
	return &table.LSTable{
		LSDeleteThenInsertContact: tbl.LSDeleteThenInsertContact,
		LSVerifyContactRowExists:  tbl.LSVerifyContactRowExists,
	}
}

func (b *MetaBackend) ensureContact(id string) {
	if id == "" || id == b.store.SelfID() {
		return
	}
	if c, ok := b.store.Contact(id); ok && c.Name != "" {
		return
	}
	if _, already := b.contactsRequested.LoadOrStore(id, true); already {
		return
	}
	client := b.currentClient()
	if client == nil {
		b.contactsRequested.Delete(id)
		return
	}
	life := b.lifeCtx()
	goSafe(b.log, "fetch_contact", func() {
		ctx, cancel := context.WithTimeout(life, contactFetchTimeout)
		defer cancel()
		b.fetchContacts(ctx, client, []string{id})
	})
}

func (b *MetaBackend) logThreadSummary(initial bool) {
	st := b.store.Stats()
	byType := make(map[string]int, len(st.ByType))
	for tt, n := range st.ByType {
		byType[strconv.FormatInt(tt, 10)] = n
	}
	known, online := b.store.PresenceStats()
	b.log.Info().
		Bool("initial", initial).
		Int("presence_known", known).
		Int("presence_online", online).
		Int64("presence_updates_ls", b.presenceLS.Load()).
		Int64("presence_updates_e2ee", b.presenceE2EE.Load()).
		Any("threads_by_type", byType).
		Int("one_to_one", st.OneToOne).
		Int("one_to_one_unnamed", st.OneToOneNoName).
		Int("e2ee_one_to_one", st.E2EEOneToOne).
		Int("e2ee_one_to_one_unnamed", st.E2EENoName).
		Int("e2ee_one_to_one_without_activity", st.E2EENoActivity).
		Msg("Thread sync summary")
}
