package hub

import (
	"context"
	"maps"
	"slices"
	"sync"

	"primeradiant.com/evener/appwire"
)

const rosterBatchLimit = 256

func (o *sessionOperations) rosterBroker() *attentionBroker {
	if o.navigation != nil {
		return &o.navigation.roster
	}
	return &o.roster
}

type rosterIdentity struct{ Ref, InstanceID string }

// enrichDiscovery joins through the identities used by roster publication,
// never through a reconstructed thread/session fallback. Only the derived
// level and its observation moment cross, so fresher row ask facts win skew.
func (b *attentionBroker) enrichDiscovery(threads []appwire.Thread) {
	b.mu.Lock()
	defer b.mu.Unlock()
	byRef := make(map[string]appwire.AttentionEntry, len(b.identities))
	for id, identity := range b.identities {
		if entry, ok := b.latest[id]; ok {
			byRef[identity.Ref] = entry
		}
	}
	for i := range threads {
		row := &threads[i].Evener
		row.AttentionLevel, row.AttentionAsOf = "", 0
		if row.Kind == "subagent" {
			continue
		}
		if entry, ok := byRef[row.Ref]; ok {
			row.AttentionLevel, row.AttentionAsOf = entry.Level, entry.PublishedAt
		}
	}
}

type attentionBroker struct {
	mu          sync.Mutex
	latest      map[string]appwire.AttentionEntry
	identities  map[string]rosterIdentity
	revision    uint64
	changed     chan struct{}
	subscribers map[*rosterSubscription]struct{}
}

// Publish replaces the entire map. Project checks can read this cut without
// holding the broker lock while resolving navigation.
func (b *attentionBroker) snapshot() (map[string]appwire.AttentionEntry, uint64, <-chan struct{}) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.changed == nil {
		b.changed = make(chan struct{})
	}
	return b.latest, b.revision, b.changed
}

// Project membership may change while every attention fact stays the same.
// Recheck on each publication, including republish, and replace the view when
// a known row changes scope. Never turn loss of permission into a disappearance.
func (o *sessionOperations) watchProjectRoster(ctx context.Context, view appwire.ManagerView) <-chan appwire.SessionWatchUpdate {
	updates := make(chan appwire.SessionWatchUpdate)
	go func() {
		defer close(updates)
		broker := o.rosterBroker()
		sub := rosterSubscription{missingRefs: make(map[string]bool)}
		var previous map[string]appwire.AttentionEntry
		var output chan appwire.SessionWatchUpdate
		for {
			latest, revision, changed := broker.snapshot()
			var update appwire.SessionRosterUpdate
			if latest != nil {
				allowed := o.managerTargets(ctx, view)
				current := make(map[string]appwire.AttentionEntry)
				refresh := previous == nil || output != nil
				for id, entry := range latest {
					if !allowed(entry.Ref) {
						continue
					}
					current[id] = appwire.CloneAttentionEntry(entry)
					if _, wasVisible := sub.baseline[id]; !wasVisible && previous[id].Ref == entry.Ref {
						refresh = true
					}
				}
				if !refresh {
					for id, entry := range sub.baseline {
						if visible, ok := current[id]; ok && visible.Ref == entry.Ref {
							continue
						}
						if !allowed(entry.Ref) {
							refresh = true
							break
						}
					}
				}
				if !refresh {
					update = sub.delta(revision, current)
				}
				if refresh || len(update.Events) > rosterBatchLimit {
					clear(sub.missingRefs)
					update = initialRosterUpdate(revision, current)
				}
				previous, sub.baseline = latest, current
				if update.Initial || len(update.Events) > 0 {
					output = updates
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-changed:
				continue
			case output <- appwire.SessionWatchUpdate{Roster: &update}:
				output = nil
			}
			select {
			case <-ctx.Done():
				return
			case <-changed:
			}
		}
	}()
	return updates
}

type rosterSubscription struct {
	Updates     <-chan appwire.SessionRosterUpdate
	Cancel      func()
	updates     chan appwire.SessionRosterUpdate
	callerRef   string
	baseline    map[string]appwire.AttentionEntry
	missingRefs map[string]bool
}

// Subscribe registers before publication can advance the initial snapshot.
func (b *attentionBroker) Subscribe(caller appwire.ManagerView) (*rosterSubscription, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	updates := make(chan appwire.SessionRosterUpdate, 1)
	sub := &rosterSubscription{Updates: updates, updates: updates, callerRef: caller.Ref}
	sub.baseline = b.filtered(sub)
	sub.missingRefs = make(map[string]bool)
	// An unpublished broker has no empty view to announce; its first
	// publication supplies this subscriber's initial snapshot.
	if b.latest != nil {
		updates <- initialRosterUpdate(b.revision, sub.baseline)
	}
	if b.subscribers == nil {
		b.subscribers = make(map[*rosterSubscription]struct{})
	}
	b.subscribers[sub] = struct{}{}
	sub.Cancel = func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if _, ok := b.subscribers[sub]; ok {
			delete(b.subscribers, sub)
			close(updates)
		}
	}
	return sub, nil
}

func sortedRosterIDs(entries map[string]appwire.AttentionEntry) []string {
	ids := make([]string, 0, len(entries))
	for id := range entries {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func initialRosterUpdate(revision uint64, entries map[string]appwire.AttentionEntry) appwire.SessionRosterUpdate {
	update := appwire.SessionRosterUpdate{Revision: revision, Initial: true}
	for _, id := range sortedRosterIDs(entries) {
		entry := entries[id]
		kind := entry.Level
		// The vocabulary has no waiting kind: a waiting row rides the
		// snapshot's idle state, its level carrying waiting.
		if kind == "working" || kind == "waiting" {
			kind = "idle"
		}
		update.Events = append(update.Events, appwire.RosterEvent{AttentionEntry: entry, Kind: kind})
	}
	return update
}

func (b *attentionBroker) filtered(sub *rosterSubscription) map[string]appwire.AttentionEntry {
	current := make(map[string]appwire.AttentionEntry)
	for id, entry := range b.latest {
		identity, ok := b.identities[id]
		if ok && identity.Ref != "" && identity.Ref != sub.callerRef {
			current[id] = appwire.CloneAttentionEntry(entry)
		}
	}
	return current
}

// Republish publishes the last published view again. A disappeared row is
// confirmed on the publish after the one that marked it missing, so a wake
// that skips rebuilding still calls this: the second publish of the same
// absence is what confirms it.
func (b *attentionBroker) Republish() {
	b.mu.Lock()
	entries, identities := b.latest, b.identities
	b.mu.Unlock()
	// Publish replaces latest and identities before it consults the
	// identity lookup, so the closure must read the maps captured above,
	// not the broker's own.
	b.Publish(entries, func(id string) (rosterIdentity, bool) {
		ident, ok := identities[id]
		return ident, ok
	})
}

// Publish advances each subscriber's baseline even when no actionable delta is sent.
// Its channel operations are nonblocking, including replacement after a racing read.
func (b *attentionBroker) Publish(entries map[string]appwire.AttentionEntry, identity func(string) (rosterIdentity, bool)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	// A broker with no published view has no authoritative empty snapshot to
	// offer; its first publication is every existing subscriber's initial.
	firstPublication := b.latest == nil
	b.latest = make(map[string]appwire.AttentionEntry, len(entries))
	b.identities = make(map[string]rosterIdentity, len(entries))
	for id, entry := range entries {
		ident, ok := identity(id)
		if !ok || ident.Ref == "" {
			continue
		}
		entry.Ref = ident.Ref
		entry.RosterInstanceID = ident.InstanceID
		b.latest[id], b.identities[id] = appwire.CloneAttentionEntry(entry), ident
	}
	b.revision++
	if b.changed != nil {
		close(b.changed)
		b.changed = nil
	}
	for sub := range b.subscribers {
		current := b.filtered(sub)
		if firstPublication {
			sub.baseline = current
			update := initialRosterUpdate(b.revision, current)
			select {
			case sub.updates <- update:
			default:
			}
			continue
		}
		update := sub.delta(b.revision, current)
		changed := !maps.EqualFunc(sub.baseline, current, func(a, b appwire.AttentionEntry) bool {
			// A refreshed derivation moment does not invalidate pending deltas.
			a.PublishedAt = b.PublishedAt
			return appwire.EqualAttentionEntry(a, b)
		})
		sub.baseline = current
		if len(update.Events) == 0 {
			if changed {
				// A pending update describes an old population. Refresh its
				// initial snapshot, or request a resync if it was a delta.
				select {
				case pending := <-sub.updates:
					if pending.Initial {
						update = initialRosterUpdate(b.revision, current)
					} else {
						update = appwire.SessionRosterUpdate{Revision: b.revision, Resync: true}
					}
					select {
					case sub.updates <- update:
					default:
					}
				default:
				}
			}
			continue
		}
		if len(update.Events) > rosterBatchLimit {
			update = appwire.SessionRosterUpdate{Revision: b.revision, Resync: true}
		}
		select {
		case sub.updates <- update:
			// No older update was pending.
		default:
			// The consumer may drain the channel after the full-buffer test.
			// An absent pending update must never turn this into a blocking receive.
			var pending appwire.SessionRosterUpdate
			var hadPending bool
			select {
			case pending = <-sub.updates:
				hadPending = true
			default:
			}
			if pending.Initial {
				update = initialRosterUpdate(b.revision, current)
			} else if hadPending {
				update = appwire.SessionRosterUpdate{Revision: b.revision, Resync: true}
			}
			select {
			case sub.updates <- update:
			default:
			}
		}
	}
}

func (sub *rosterSubscription) delta(revision uint64, current map[string]appwire.AttentionEntry) appwire.SessionRosterUpdate {
	update := appwire.SessionRosterUpdate{Revision: revision}
	currentRefs := make(map[string]bool, len(current))
	for _, id := range sortedRosterIDs(current) {
		entry := current[id]
		currentRefs[entry.Ref] = true
		delete(sub.missingRefs, entry.Ref)
		previous, existed := sub.baseline[id]
		kind := ""
		switch {
		case !existed || previous.RosterInstanceID != entry.RosterInstanceID:
			kind = "new"
		case entry.Level == "needs_you" && (previous.Level != entry.Level || previous.AskPending != entry.AskPending || previous.ApprovalPending != entry.ApprovalPending || previous.NeedsResponse != entry.NeedsResponse || previous.AwaitingAnswer != entry.AwaitingAnswer || previous.AskBootGeneration != entry.AskBootGeneration || previous.AskRevision != entry.AskRevision):
			kind = "needs_you"
		case entry.Level == "error" && previous.Level != entry.Level:
			kind = "error"
		}
		if kind != "" {
			update.Events = append(update.Events, appwire.RosterEvent{AttentionEntry: entry, Kind: kind})
		}
	}
	for _, id := range sortedRosterIDs(sub.baseline) {
		// Clear replaces the session ID without removing its workspace ref.
		if _, ok := current[id]; !ok && !currentRefs[sub.baseline[id].Ref] {
			entry := sub.baseline[id]
			if !sub.missingRefs[entry.Ref] {
				// Clear can leave one attention tick without a live entry.
				// Keep it in the effective baseline until absence is confirmed.
				sub.missingRefs[entry.Ref] = true
				current[id] = entry
				continue
			}
			delete(sub.missingRefs, entry.Ref)
			update.Events = append(update.Events, appwire.RosterEvent{AttentionEntry: sub.baseline[id], Kind: "disappeared"})
		}
	}
	return update
}
