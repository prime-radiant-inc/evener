package hubcore

import (
	"context"
	"maps"
	"reflect"
	"slices"
	"sync"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
)

// RemoteSourceSnapshot is the source-owned portion of one remote navigation
// snapshot. Threads are the source's last complete page walk, Complete says
// whether that walk reached a terminal page, and IncompleteIDs identifies
// malformed or conflicting rows that must not authorize a favorite decision.
type RemoteSourceSnapshot struct {
	Threads       []appwire.Thread
	Complete      bool
	IncompleteIDs []string
	// Tombstoned marks a per-source entry the refresh re-applied from a durable
	// removed-host tombstone (registry spec 08 §15): the source is not
	// registered, the rows are the removed host's retained last-known-good
	// rows, and the tree/action logic must force them non-live with
	// capabilities disabled. The rows keep their metadata for display.
	Tombstoned bool
	// RowsTruncated carries the tombstone's truncation indicator: the retained
	// projection dropped rows at the persistence bound, so consumers must
	// render the rows as an incomplete set, never as the whole history.
	RowsTruncated bool
}

// RemoteThreadSnapshot is one atomically published remote navigation unit.
// The cache assigns Generation when it stores the unit; readers receive
// defensive copies of every slice and map-backed value.
type RemoteThreadSnapshot struct {
	Threads    []appwire.Thread
	Complete   bool
	Sources    map[string]RemoteSourceSnapshot
	Generation uint64
}

// RemoteThreadCache holds the most recent remote-source thread snapshot so a
// tree render never blocks on a network hop. A background refresher stores one
// complete unit and the tree read path consumes one complete unit.
type RemoteThreadCache struct {
	mu       sync.RWMutex
	snapshot RemoteThreadSnapshot
	hook     onChangeHook
	// generations maps each registered source to the identity generation its
	// current registration carries, assigned from nextGeneration — the same
	// shape hostreg's registry chose: one cache-wide monotonic counter,
	// per-name state only for live names. A refresh walk captures a source's
	// generation immediately before it reads that source, and
	// Store rejects the source's rows when the generation moved
	// underneath the read, so neither a remove — the entry drops, and an
	// absent source mismatches every capture — nor a remove/re-add — the
	// re-registration assigns a strictly newer generation — can publish the
	// old registration's rows under the re-added name. Entries exist only
	// for registered sources: removal deletes rather than tombstones, so
	// churn over distinct names cannot grow the map or the publish-time
	// scan.
	generations    map[string]uint64
	nextGeneration uint64
	// A later complete list supersedes targeted reads; an overlapping
	// or retained list must not roll a subscribed row back.
	walk         uint64
	lastComplete map[string]uint64
	statuses     map[string]*remoteStatus
}

type remoteStatus struct {
	appwire.Thread
	walk, generation uint64
}

func (c *RemoteThreadCache) BeginWalk() {
	c.mu.Lock()
	c.walk++
	c.mu.Unlock()
}

// RefreshStatus only reads an existing row from its attached owner. This
// metadata read carries neither subscription intent nor a transcript.
func (c *RemoteThreadCache) RefreshStatus(ctx context.Context, registry *appsource.Registry, source appsource.Source, key, threadID string) {
	id := source.ID()
	c.mu.RLock()
	generation, walk := c.generations[id], c.walk
	rows := c.snapshot.Sources[id]
	i := slices.IndexFunc(rows.Threads, func(t appwire.Thread) bool { return t.Evener.Ref == key && t.ID == threadID })
	if rows.Tombstoned || i < 0 || generation == 0 {
		c.mu.RUnlock()
		return
	}
	instanceID := rows.Threads[i].Evener.InstanceID
	c.mu.RUnlock()
	owner, _ := registry.Source(id)
	reader, ok := source.(appsource.ThreadMetadataReadSource)
	if owner != source || !ok {
		return
	}
	result, err := reader.ReadThreadMetadata(ctx, key)
	row := result.Thread
	if err != nil || row.Source != id || row.Evener.Ref != key || row.ID != threadID || row.Evener.InstanceID != instanceID {
		return
	}
	c.mu.Lock()
	if ctx.Err() == nil && generation == c.generations[id] && walk >= c.lastComplete[id] {
		c.statuses[key] = &remoteStatus{row, c.walk, generation}
		if c.snapshot.updateStatus(map[string]*remoteStatus{key: c.statuses[key]}) {
			c.snapshot.Generation++
			c.hook.FireOutside(c.mu.Unlock)
			return
		}
	}
	c.mu.Unlock()
}

func (s RemoteThreadSnapshot) updateStatus(updates map[string]*remoteStatus) bool {
	changed := false
	apply := func(rows []appwire.Thread) {
		for i := range rows {
			t := updates[rows[i].Evener.Ref]
			if t == nil || rows[i].ID != t.ID || rows[i].Source != t.Source || rows[i].Evener.InstanceID != t.Evener.InstanceID {
				continue
			}
			row := rows[i]
			row.Status = t.Status
			e, fresh := &row.Evener, t.Evener
			e.ActiveTurnID, e.ActiveTurnStartedAt = fresh.ActiveTurnID, fresh.ActiveTurnStartedAt
			e.LastTurnEndedAt, e.LastMessage, e.Failure = fresh.LastTurnEndedAt, fresh.LastMessage, fresh.Failure
			e.AskPending, e.PendingQuestion, e.PendingAsk = fresh.AskPending, fresh.PendingQuestion, fresh.PendingAsk
			e.AwaitingAnswer, e.AwaitingAnswerTurnID = fresh.AwaitingAnswer, fresh.AwaitingAnswerTurnID
			e.PendingEscalations, e.PendingACPPermissions = fresh.PendingEscalations, fresh.PendingACPPermissions
			if !reflect.DeepEqual(rows[i], row) {
				rows[i] = appwire.CloneThread(row)
				changed = true
			}
		}
	}
	apply(s.Threads)
	for _, source := range s.Sources {
		apply(source.Threads)
	}
	return changed
}

// SetOnChange installs the post-commit content-change hook. The callback is
// intentionally invoked outside the cache lock so consumers may capture the
// source immediately without lock inversion.
func (c *RemoteThreadCache) SetOnChange(fn func()) { c.mu.Lock(); c.hook.Set(fn); c.mu.Unlock() }

// Store atomically publishes snapshot as one unit, assigning a monotonic
// Generation (ignoring any caller Generation) and invoking onChange outside the
// cache lock when the normalized snapshot changes.
//
// When sourceGenerations is nil, no per-source staleness filtering runs. When
// non-nil (the background refresher path, which captures each source's
// generation via SourceGeneration immediately before reading it), every row and
// per-source entry whose source is uncaptured or whose current generation differs
// from sourceGenerations[sourceID] is dropped before publishing. Tombstoned
// entries remain exempt until that source name registers again.
func (c *RemoteThreadCache) Store(snapshot RemoteThreadSnapshot, sourceGenerations map[string]uint64) {
	c.mu.Lock()
	snapshot = c.withoutStaleSources(snapshot, sourceGenerations)
	for id, source := range snapshot.Sources {
		if source.Complete && !source.Tombstoned && c.generations[id] != 0 {
			c.lastComplete[id] = c.walk
		}
	}
	maps.DeleteFunc(c.statuses, func(_ string, update *remoteStatus) bool {
		source, ok := snapshot.Sources[update.Source]
		return !ok || source.Tombstoned || c.generations[update.Source] != update.generation || update.walk < c.lastComplete[update.Source]
	})
	owned := len(c.statuses) != 0
	if owned {
		snapshot = cloneRemoteThreadSnapshot(snapshot)
		snapshot.updateStatus(c.statuses)
	}
	previous := c.snapshot
	previous = normalizeRemoteThreadSnapshot(previous)
	snapshot = normalizeRemoteThreadSnapshot(snapshot)
	if reflect.DeepEqual(previous.Threads, snapshot.Threads) && previous.Complete == snapshot.Complete && reflect.DeepEqual(previous.Sources, snapshot.Sources) {
		c.mu.Unlock()
		return
	}
	if !owned {
		snapshot = cloneRemoteThreadSnapshot(snapshot)
	}
	snapshot.Generation = c.snapshot.Generation + 1
	c.snapshot = snapshot
	c.hook.FireOutside(c.mu.Unlock)
}

// RegisterSource records sourceID's registration and assigns it the next
// identity generation. The hub's host manager calls it whenever a host's
// source registers — every configured entry at startup and every runtime add — and
// the source registry's construction does it for configured hosts, so the
// cache knows which registration of the name a walk is walking: RemoveSource
// deletes the entry, a re-add assigns a strictly newer generation, and Store
// compares the two to reject a walk captured under a stale
// registration. Without the comparison, a refresh that started before a
// remove/re-add published the old host's rows under the new host's identity.
// Registering a name that is already registered refreshes its generation
// too: the caller cannot observe the interleaving, and a stale walk's rows
// must not slide in through it. Callers pair it with the registration's
// visibility: the generation is assigned before the source becomes
// enumerable, so a walk that reads a source always finds a generation to
// capture at read time — an uncaptured source was already gone when the walk
// read it, so the publish drops its rows as unowned. An empty ID does
// nothing.
func (c *RemoteThreadCache) RegisterSource(sourceID string) {
	if sourceID == "" {
		return
	}
	c.mu.Lock()
	c.nextGeneration++
	if c.generations == nil {
		c.generations = make(map[string]uint64)
		c.lastComplete = make(map[string]uint64)
		c.statuses = make(map[string]*remoteStatus)
	}
	c.generations[sourceID] = c.nextGeneration
	c.mu.Unlock()
}

// SourceGeneration returns sourceID's current identity generation and whether
// the source is registered. The background walk captures a source's generation
// with this immediately before it reads the source, so the publish compares
// the registration that owned the read against the one live at the publish: a
// remove or remove/re-add between the read and the publish moves the
// generation, and the read's rows drop instead of publishing under a
// registration that no longer owns them. A source absent here was removed —
// or never registered — so a walk that reads one
// anyway must leave it uncaptured and let the publish drop its rows as
// unowned.
func (c *RemoteThreadCache) SourceGeneration(sourceID string) (uint64, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	generation, ok := c.generations[sourceID]
	return generation, ok
}

// RemoveSource drops every cached row the snapshot walk attributed to
// sourceID, and the source's own per-source snapshot with them, so a host
// removed at runtime cannot keep rendering its last-refreshed sessions as
// live until the refresher's next tick rewrites the cache — the source
// registry no longer resolves the removed ID, so sourceOnline fail-opens
// and the stale rows would read as live.
//
// The removal also deletes the source's registration generation: a refresh that
// was walking while the remove committed holds a capture of the old
// generation, and Store rejects every captured source whose
// registration is gone — an absent source mismatches any capture — so the late
// publish cannot republish the removed host's rows. No per-name state
// survives the removal, so the cache's bookkeeping stays bounded by the live
// source set. Row ownership uses the row's Source when it carries one, else its
// parsed ref. An empty ID does nothing; a source the cache holds no
// rows for loses only its generation — the snapshot rewrite stays a no-op
// prune that publishes no generation, mirroring Store's no-op discipline.
func (c *RemoteThreadCache) RemoveSource(sourceID string) {
	if sourceID == "" {
		return
	}
	c.mu.Lock()
	delete(c.generations, sourceID)
	delete(c.lastComplete, sourceID)
	maps.DeleteFunc(c.statuses, func(_ string, u *remoteStatus) bool { return u.Source == sourceID })
	previous := normalizeRemoteThreadSnapshot(c.snapshot)
	threads := make([]appwire.Thread, 0, len(previous.Threads))
	for _, thread := range previous.Threads {
		if remoteThreadOwnedBySource(thread, sourceID) {
			continue
		}
		threads = append(threads, thread)
	}
	_, hadSource := previous.Sources[sourceID]
	if !hadSource && len(threads) == len(previous.Threads) {
		c.mu.Unlock()
		return
	}
	delete(previous.Sources, sourceID)
	snapshot := RemoteThreadSnapshot{
		Threads:  threads,
		Complete: previous.Complete,
		Sources:  previous.Sources,
	}
	snapshot.Generation = c.snapshot.Generation + 1
	c.snapshot = cloneRemoteThreadSnapshot(snapshot)
	c.hook.FireOutside(c.mu.Unlock)
}

// withoutStaleSources strips every stale source's rows and per-source entry
// from the incoming publish. A source is stale when the walk captured its
// generation and the cache's current generation for it differs — the source
// was removed after the walk started (its registration, and with it the
// generation entry, is gone: an absent source mismatches every capture) or
// removed and re-added (the re-registration assigned a strictly newer
// generation). RemoveSource pruned the removed sources' rows from the current
// snapshot, but a refresh that captured its walk before the remove can finish
// and publish afterwards, repopulating rows the removal committed to dropping
// — or, across a remove/re-add, rows from the old host under the new host's
// identity. The filter uses RemoveSource's own ownership rule, so what a
// prune drops cannot come back in through a publish.
//
// A source the walk did not capture is stale unconditionally. The
// production walk captures every source it reads (immediately before the
// read), so an uncaptured row owner means no registration is known to own
// the rows: the source was already removed when the walk read it — its
// registry snapshot lagged the removal — or the publish names a source the
// walk never read. A source can register after the walk's registry
// enumeration, be read by the walk, and be removed and re-added before the
// publish; the first registration's rows must not publish under the
// re-added identity, so "live at publish time" proves nothing about who
// owns them. The immediacy a live-check would serve moves to the read-time
// capture: a source that registers mid-walk is captured when the walk reads
// it and still publishes on that tick. Callers hold mu.
func (c *RemoteThreadCache) withoutStaleSources(snapshot RemoteThreadSnapshot, captured map[string]uint64) RemoteThreadSnapshot {
	if captured == nil {
		// A nil capture skips staleness filtering; an empty non-nil map
		// still filters every source as uncaptured.
		return snapshot
	}
	// The tombstone tags the incoming snapshot carries: a tombstone-sourced
	// entry's rows are owned by the tombstone, not by a registration, until
	// the name registers again.
	var tombstoned map[string]struct{}
	for sourceID, source := range snapshot.Sources {
		if !source.Tombstoned {
			continue
		}
		if tombstoned == nil {
			tombstoned = make(map[string]struct{})
		}
		tombstoned[sourceID] = struct{}{}
	}
	sourceStale := func(sourceID string) bool {
		if _, isTombstone := tombstoned[sourceID]; isTombstone {
			// A tombstone-sourced row is owned by the tombstone until the name
			// registers again: the removal deleted the registration
			// generation, and a re-add assigns a strictly newer one, whose own
			// new-generation publication supersedes the tombstone merge. So
			// "registered now" is exactly the re-add condition, and the rows
			// drop instead of publishing under the re-added identity.
			_, registered := c.generations[sourceID]
			return registered
		}
		generation, walked := captured[sourceID]
		if !walked {
			// No read-time capture claims the source's rows: the walk read it
			// after its registration was already gone, or the publish names a
			// source the walk never read. Either way no registration is known
			// to own the rows — and "currently live" is not ownership: an
			// add → read → remove → re-add sequence leaves the rows with the
			// replaced registration — so they cannot publish.
			return true
		}
		return c.generations[sourceID] != generation
	}
	threads := make([]appwire.Thread, 0, len(snapshot.Threads))
	for _, thread := range snapshot.Threads {
		if !remoteThreadSourceStale(thread, sourceStale) {
			threads = append(threads, thread)
		}
	}
	snapshot.Threads = threads
	// Sources stays the caller's map — the publish must not mutate the
	// snapshot it was handed — so stale entries drop from a copy, made only
	// when there is something to drop.
	var sources map[string]RemoteSourceSnapshot
	for sourceID := range snapshot.Sources {
		if !sourceStale(sourceID) {
			continue
		}
		if sources == nil {
			sources = make(map[string]RemoteSourceSnapshot, len(snapshot.Sources))
			maps.Copy(sources, snapshot.Sources)
		}
		delete(sources, sourceID)
	}
	if sources != nil {
		snapshot.Sources = sources
	}
	return snapshot
}

// remoteThreadSourceID resolves the source a snapshot walk attributed thread
// to: the row's own Source when it carries one, else its parsed ref's
// source ID. Both the staleness test and the ownership rule below resolve
// through it, so they cannot disagree about which source owns a row. ok is
// false when neither carries a usable source (a ref that fails to parse).
func remoteThreadSourceID(thread appwire.Thread) (string, bool) {
	if thread.Source != "" {
		return thread.Source, true
	}
	ref, err := appwire.ParseRef(thread.Evener.Ref)
	if err != nil {
		return "", false
	}
	return ref.SourceID, true
}

// remoteThreadSourceStale reports whether the snapshot walk attributed thread
// to a source whose registration moved since the walk captured it.
func remoteThreadSourceStale(thread appwire.Thread, sourceStale func(string) bool) bool {
	sourceID, ok := remoteThreadSourceID(thread)
	if !ok {
		return false
	}
	return sourceStale(sourceID)
}

// remoteThreadOwnedBySource reports whether the snapshot walk attributed
// thread to sourceID, so RemoveSource drops the rows a stored snapshot
// grouped under the ID.
func remoteThreadOwnedBySource(thread appwire.Thread, sourceID string) bool {
	owner, ok := remoteThreadSourceID(thread)
	if !ok {
		return false
	}
	return owner == sourceID
}

func normalizeRemoteThreadSnapshot(snapshot RemoteThreadSnapshot) RemoteThreadSnapshot {
	if snapshot.Threads == nil {
		snapshot.Threads = []appwire.Thread{}
	}
	if snapshot.Sources == nil {
		snapshot.Sources = map[string]RemoteSourceSnapshot{}
	}
	for id, source := range snapshot.Sources {
		if source.Threads == nil {
			source.Threads = []appwire.Thread{}
		}
		if source.IncompleteIDs == nil {
			source.IncompleteIDs = []string{}
		}
		snapshot.Sources[id] = source
	}
	return snapshot
}

func (c *RemoteThreadCache) Get() []appwire.Thread {
	return c.Snapshot().Threads
}

func (c *RemoteThreadCache) Snapshot() RemoteThreadSnapshot {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return cloneRemoteThreadSnapshot(c.snapshot)
}

// Generation returns the revision marker without cloning the retained
// snapshot. Callers that only need invalidation identity should use this
// method rather than Snapshot.
func (c *RemoteThreadCache) Generation() uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.snapshot.Generation
}

func cloneRemoteThreadSnapshot(snapshot RemoteThreadSnapshot) RemoteThreadSnapshot {
	out := RemoteThreadSnapshot{
		Threads:    cloneThreads(snapshot.Threads),
		Complete:   snapshot.Complete,
		Generation: snapshot.Generation,
	}
	if snapshot.Sources != nil {
		out.Sources = make(map[string]RemoteSourceSnapshot, len(snapshot.Sources))
		for id, source := range snapshot.Sources {
			out.Sources[id] = RemoteSourceSnapshot{
				Threads:       cloneThreads(source.Threads),
				Complete:      source.Complete,
				IncompleteIDs: append([]string(nil), source.IncompleteIDs...),
				Tombstoned:    source.Tombstoned,
				RowsTruncated: source.RowsTruncated,
			}
		}
	}
	return out
}

func cloneThreads(threads []appwire.Thread) []appwire.Thread {
	if threads == nil {
		return nil
	}
	out := make([]appwire.Thread, len(threads))
	for i := range threads {
		out[i] = appwire.CloneThread(threads[i])
	}
	return out
}
