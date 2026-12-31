//go:build linux || darwin

package hubcore

// TryCurrentTranscriptFamily yields to an index update rather than holding
// foreground admission while waiting on the catalog.
func (i *PastIndex) TryCurrentTranscriptFamily(members []PastEntry) bool {
	if len(members) == 0 || !i.mu.TryRLock() {
		return false
	}
	defer i.mu.RUnlock()
	for _, member := range members {
		if member.row == nil {
			return false
		}
		current, ok := i.byID[member.row.ID]
		if !ok || current.row == nil || member.Derived() || current.Derived() || current.StateDir != member.StateDir ||
			current.row.Revision != member.row.Revision || !current.row.UpdatedAt.Equal(member.row.UpdatedAt) {
			return false
		}
	}
	return true
}

// TryReserveInactive shares the foreground resume token. Neither the registry
// nor the token may be waited on while publishing a transcript.
func (r *ResumeLocks) TryReserveInactive(id string) (release func(), ok bool) {
	if !r.mu.TryLock() {
		return nil, false
	}
	defer r.mu.Unlock()
	recovery := r.recovery[id]
	_, replacing := r.pendingReplacements[id]
	if r.closed || len(r.active[id]) > 0 || r.pendingLaunches[id] != nil || replacing ||
		recovery.Stopping > 0 || (recovery.ResumeRequired && !recovery.ExitConfirmed) {
		return nil, false
	}
	m := r.locks[id]
	if m == nil {
		// An empty channel is an already held token, as in For followed by Lock.
		m = &ResumeMutex{token: make(chan struct{}, 1)}
		r.locks[id] = m
	} else if !m.TryLock() {
		return nil, false
	}
	return m.Unlock, true
}

// TryOwnershipSnapshot reads one roster publication or yields to a writer.
func (r *Roster) TryOwnershipSnapshot() (OwnershipSnapshot, bool) {
	if !r.mu.TryRLock() {
		return OwnershipSnapshot{}, false
	}
	defer r.mu.RUnlock()
	return OwnershipSnapshot{RosterSnapshot: r.snapshotLocked(), Confirmed: r.confirmedLocked()}, true
}

// TryDeleted yields to foreground deletion even during family revalidation
// under exclusive publication claims.
func (s *DeletionStore) TryDeleted(id string) bool {
	if s == nil || !s.mu.TryLock() {
		return false
	}
	snapshot := s.state
	s.mu.Unlock()
	ref, _ := normalizeDeletionLookup("", id)
	state, ok := snapshot.targetState(ref)
	return ok && state == DeletionStateDeleted
}

// TryUndeleted checks all stable targets, including children stored outside
// their deleting project. Records are immutable after commitLocked publishes them.
func (s *DeletionStore) TryUndeleted(ids map[string]bool) bool {
	if !s.mu.TryLock() {
		return false
	}
	records := s.state.Records
	s.mu.Unlock()
	for _, record := range records {
		if ids[record.RootThreadID] {
			return false
		}
		for _, target := range record.Targets {
			if ids[target.ThreadID] {
				return false
			}
		}
	}
	return true
}
