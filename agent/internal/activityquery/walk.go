package activityquery

import (
	"errors"
	"os"
	"path/filepath"
	"slices"

	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// BindSources freezes the physical journals before the first bounded scan.
func (index *Index) BindSources(walk *Walk, stateDir string, owners map[string]bool, admission uint64) error {
	walk.Admission = admission
	for owner := range owners {
		walk.Owners = append(walk.Owners, owner)
	}
	slices.Sort(walk.Owners)
	for _, owner := range walk.Owners {
		path := filepath.Join(schema.SessionWorkDir(stateDir, owner), "jobs.jsonl")
		info, err := os.Stat(path)
		if err != nil && !os.IsNotExist(err) {
			sourceErr := SourceReadError("session job source unavailable", err)
			if !index.ExcludeUnavailableSource(walk, owner, sourceErr) {
				return sourceErr
			}
			continue
		}
		if info != nil {
			walk.cutoffs[owner] = info.Size()
		} else {
			walk.cutoffs[owner] = 0
		}
	}
	walk.SourcesReady = true
	return nil
}

// Independent journals remain readable when a sibling is unavailable. A walk
// keeps that source excluded; a fresh root read can admit it after recovery.
// Context cancellation and source-incarnation changes still invalidate the read.
func (index *Index) ExcludeUnavailableSource(walk *Walk, owner string, err error) bool {
	var wire appwire.WireError
	if len(walk.Owners) < 2 || !errors.As(err, &wire) || wire.Code != appwire.CodeUnavailable {
		return false
	}
	if walk.UnavailableSources == nil {
		walk.UnavailableSources = make(map[string]bool)
	}
	walk.UnavailableSources[owner] = true
	walk.Issues = append(walk.Issues, appwire.SessionActivityIssue{Ref: bucketref.LocalScheme + owner, Code: "unavailable"})
	if source := index.Jobs[owner]; source != nil {
		source.Complete = false
	}
	return true
}

func (index *Index) StartRows(walk *Walk, watch bool) {
	if !walk.ready {
		_, walk.highwater, _ = index.NextKey(walk, Key{}, watch)
		walk.ready = true
	}
}

// NextKey visits only the next bounded candidates without sorting historical rows.
func (index *Index) NextKey(walk *Walk, after Key, watch bool) (string, Key, bool) {
	var selected Key
	selectedOwner := ""
	found := false
	for _, owner := range walk.Owners {
		source := index.Jobs[owner]
		if source == nil || walk.UnavailableSources[owner] {
			continue
		}
		keys := source.jobKeys
		if watch {
			keys = source.watchKeys
		}
		position := positionBefore(keys, after)
		if position >= 0 && (!found || selected.before(keys[position])) {
			selected = keys[position]
			selectedOwner = owner
			found = true
		}
	}
	return selectedOwner, selected, found
}

func JobEligible(record *jobstore.JobRecord) bool {
	return record != nil && record.Type == jobstore.JobShell && record.Background
}

func (walk *Walk) readable(owner string) bool {
	_, found := slices.BinarySearch(walk.Owners, owner)
	return found && !walk.UnavailableSources[owner]
}

func (index *Index) Job(walk *Walk, scope appwire.SessionActivityScope, owner string, key Key) *jobstore.JobRecord {
	source := index.Jobs[owner]
	record := source.Jobs[key.ID]
	if !JobEligible(record) || source.creationOffsets["job:"+key.ID] > walk.cutoffs[owner] || walk.highwater.before(key) || !index.ShowsJob(scope, owner, record, walk.readable) {
		return nil
	}
	return record
}

func (walk *Walk) Watch(source *JobIndex, owner string, key Key, owners map[string]bool) (*jobstore.WatchRecord, string) {
	record := source.Watches[key.ID]
	receiver, ok := watchInScope(source, key.ID, record, owner, owners)
	if !ok || source.creationOffsets["watch:"+key.ID] > walk.cutoffs[owner] || walk.highwater.before(key) {
		return nil, ""
	}
	return record, receiver
}

// watchInScope returns the receiver when record remains representable and lies
// within owners. A watch is representable while active or retained in Ended; an
// omitted receiver names the journal's owner.
func watchInScope(source *JobIndex, id string, record *jobstore.WatchRecord, owner string, owners map[string]bool) (string, bool) {
	if record == nil {
		return "", false
	}
	receiver := record.ReceiverSessionID
	if receiver == "" {
		receiver = owner
	}
	if !owners[receiver] || (!record.Active && !slices.Contains(source.Ended, id)) {
		return "", false
	}
	return receiver, true
}

// SummarizeWatch reports whether the ranged folded watch record contributes to
// a session activity summary for owners and whether its recorded state already
// proves completion. A selected watch whose recorded state does not prove
// completion needs its holder's live count to prove armed or completed.
func (source *JobIndex) SummarizeWatch(id string, record *jobstore.WatchRecord, owner string, owners map[string]bool) (selected, completed bool) {
	if _, ok := watchInScope(source, id, record, owner, owners); !ok {
		return false, false
	}
	return true, !record.Active
}

// ShowsJob reports whether the scope shows the record in holder's journal. A
// journal also holds copies its children forwarded. Session scope shows none of
// them; subtree scope shows one only when the owner's journal cannot state the
// job itself. readable reports whether the scope read a session's journal.
func (index *Index) ShowsJob(scope appwire.SessionActivityScope, holder string, record *jobstore.JobRecord, readable func(owner string) bool) bool {
	owner := record.OwnerSessionID
	if jobstore.OwnedBy(holder, owner) {
		return true
	}
	if scope == appwire.SessionActivityScopeSession {
		return false
	}
	source := index.Jobs[owner]
	if source == nil || !readable(owner) {
		return true
	}
	stated := source.Jobs[record.JobID]
	return stated == nil || !jobstore.OwnedBy(owner, stated.OwnerSessionID)
}

func (walk *Walk) BindDelegateSource(rootID, path string) error {
	if _, ok := walk.cutoffs[rootID]; !ok {
		info, statErr := os.Stat(path)
		if statErr != nil && !os.IsNotExist(statErr) {
			return SourceReadError("delegate source unavailable", statErr)
		}
		if info != nil {
			walk.cutoffs[rootID] = info.Size()
		} else {
			walk.cutoffs[rootID] = 0
		}
	}
	return nil
}

func (walk *Walk) StartDelegates(keys []Key, after Key, admission uint64) int {
	if !walk.ready {
		walk.Admission = admission
		if len(keys) > 0 {
			walk.highwater = keys[len(keys)-1]
		}
		walk.ready = true
	}
	return positionBefore(keys, after)
}

func positionBefore(keys []Key, after Key) int {
	if after.ID == "" {
		return len(keys) - 1
	}
	at, _ := slices.BinarySearchFunc(keys, after, Key.compare)
	return at - 1
}

func (walk *Walk) AboveHighwater(key Key) bool { return walk.highwater.before(key) }

func (walk *Walk) Admitted(rootID string, admission uint64) bool {
	if cutoff, retained := walk.cutoffs[rootID]; retained {
		return admission <= uint64(cutoff)
	}
	return admission <= walk.Admission
}

// Created parentage is immutable, so a page only needs the ancestry of the
// candidates it visits, even when the session has a long settled history.
func OwnsDelegate(state delegatestore.State, row *delegatestore.Aggregate, sessionID string, scope appwire.SessionActivityScope) bool {
	for remaining := len(state); row != nil && remaining > 0; remaining-- {
		owner, parent := delegateParent(state, row)
		if owner == sessionID {
			return true
		}
		if scope != appwire.SessionActivityScopeSubtree {
			return false
		}
		row = parent
	}
	return false
}

func DelegateOwner(state delegatestore.State, row *delegatestore.Aggregate) string {
	owner, _ := delegateParent(state, row)
	return owner
}

// ParentDelegateID identifies logical ownership; OwnerSessionID can name the
// physical root that admitted a nested delegate's runtime.
func delegateParent(state delegatestore.State, row *delegatestore.Aggregate) (string, *delegatestore.Aggregate) {
	if row == nil {
		return "", nil
	}
	parentID := row.Descriptor.ParentDelegateID
	if parentID == "" {
		return row.Descriptor.OwnerSessionID, nil
	}
	if parent := state[parentID]; parent != nil {
		return parent.Descriptor.ChildSessionID, parent
	}
	return "", nil
}

// SubtreeOwners is sessionID and every session below it in state's
// delegate tree.
func SubtreeOwners(state delegatestore.State, sessionID string) map[string]bool {
	owners := map[string]bool{sessionID: true}
	// Membership inspection is in-memory; Created parentage is the authority.
	changed := true
	for changed {
		changed = false
		for _, row := range state {
			if row != nil && owners[DelegateOwner(state, row)] && !owners[row.Descriptor.ChildSessionID] {
				owners[row.Descriptor.ChildSessionID] = true
				changed = true
			}
		}
	}
	return owners
}
