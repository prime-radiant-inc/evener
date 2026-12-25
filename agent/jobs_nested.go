package agent

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/provenance"
)

func (s *Session) ownerJobManagerFor(jobID string) (*jobManager, *jobstore.JobRecord) {
	if s == nil || s.jobManager == nil || s.jobManager.store == nil {
		return nil, nil
	}
	rec, err := s.jobManager.store.LoadJob(jobID)
	if err != nil {
		return nil, nil
	}
	if rec == nil || (rec.ParentJobID == "" && rec.ParentDelegateID == "") || rec.OwnerSessionID == "" || rec.OwnerSessionID == s.id {
		return nil, rec
	}
	if s.subagents == nil {
		return nil, rec
	}
	sub := s.subagents.get(rec.OwnerSessionID)
	if sub == nil || sub.sess == nil || sub.sess.jobManager == nil {
		return nil, rec
	}
	if rec.ParentDelegateID != "" && sub.sess.owningDelegateID != rec.ParentDelegateID {
		return nil, rec
	}
	sub.mu.Lock()
	closed := sub.closed
	sub.mu.Unlock()
	if closed {
		return nil, rec
	}
	owner := sub.sess.jobManager
	if owner.store == nil {
		return nil, rec
	}
	if _, err := owner.store.LoadJob(jobID); errors.Is(err, jobstore.ErrStoreClosed) {
		return nil, rec
	}
	return owner, rec
}

// walkDescendantJobs implements job_list(include_descendants=true) (spec §2): it
// walks the LIVE descendant tree at read time, surfacing the caller's own jobs
// (depth 0) plus every live descendant's jobs, each annotated with its
// owner_session_id and the depth of the store it was surfaced from.
//
// Leaf-lock discipline: each store is read independently under its own lock (via
// listWithError, which loads + locks that one jobManager); no jobManager lock is
// held across the recursion. Children are enumerated through s.subagents and
// only LIVE (non-closed) children are recursed into — a dead descendant's
// terminal record survives only as the forwarded copy in an ancestor store.
//
// Dedupe rule: the owner session's record (OwnerSessionID == that store's
// session) is authoritative; a forwarded copy of the same job_id found in an
// ancestor store is suppressed in favor of the owner record discovered by
// recursing into the live child. Each job_id therefore appears once, at its
// real owner's depth — except a dead descendant's job, whose only surviving row
// is the forwarded copy at the ancestor store's depth.
func (s *Session) walkDescendantJobs(filter listFilter) ([]jobListEntry, int, error) {
	merged := map[string]descendantWalkRow{}
	if err := s.collectDescendantJobs(s, 0, filter, merged); err != nil {
		return nil, 0, err
	}

	rows := make([]descendantWalkRow, 0, len(merged))
	for _, row := range merged {
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b descendantWalkRow) int { return newestJobFirst(a.rec, b.rec) })
	total := len(rows)
	if filter.Offset > 0 {
		if filter.Offset >= len(rows) {
			rows = nil
		} else {
			rows = rows[filter.Offset:]
		}
	}
	if filter.Limit > 0 && len(rows) > filter.Limit {
		rows = rows[:filter.Limit]
	}

	jobs := make([]jobListEntry, 0, len(rows))
	for _, row := range rows {
		jobs = append(jobs, projectDescendantWalkRow(s, row))
	}
	return jobs, total, nil
}

func projectDescendantWalkRow(viewer *Session, row descendantWalkRow) jobListEntry {
	// Project against the row's owner session (the T11 advisory), defaulting
	// to the caller for safety when no owner was recorded.
	projectSession := row.ownerSess
	if projectSession == nil {
		projectSession = viewer
	}
	entry := projectJobRecordForViewer(viewer, projectSession, row.rec)
	entry.Depth = row.depth
	return entry
}

// keepIncomingDescendantRow decides whether an incoming record replaces the row
// already merged for its job id during the descendant walk. An owner record wins
// over a forwarded copy; between two records of the same authority the
// already-recorded (shallower) one is kept. It is the pure dedupe decision core of
// collectDescendantJobs's merge loop (existingIsOwner is consulted only when seen).
func keepIncomingDescendantRow(seen, existingIsOwner, incomingIsOwner bool) bool {
	if seen && (existingIsOwner || !incomingIsOwner) {
		return false
	}
	return true
}

type descendantWalkRow struct {
	rec       *jobstore.JobRecord
	depth     int
	isOwner   bool
	ownerSess *Session
}

// collectDescendantJobs reads node's store (leaf-lock), merges its rows into
// merged with the owner-authoritative dedupe rule, then recurses into node's
// LIVE direct children at depth+1.
func (s *Session) collectDescendantJobs(node *Session, depth int, filter listFilter, merged map[string]descendantWalkRow) error {
	jm, err := sessionJobManager(node)
	if err != nil {
		// The caller's own store (depth 0) error is surfaced — a depth-0 failure
		// is the same failure plain job_list reports, and swallowing it would
		// silently return an empty list with success. A descendant store error
		// (depth >= 1) stays best-effort: a dead descendant store is expected, and
		// its terminal copy survives as the forwarded copy in an ancestor store.
		if depth == 0 {
			return err
		}
		return nil
	}
	// IncludeNested surfaces forwarded copies in this store so a dead
	// descendant's terminal copy survives; Limit is cleared so the global sort
	// and limit apply once over the merged set, not per store.
	storeFilter := filter
	storeFilter.IncludeNested = true
	storeFilter.IncludeDescendants = false
	storeFilter.Limit = 0
	storeFilter.Offset = 0
	recs, _, err := jm.listWithError(storeFilter)
	if err != nil {
		if depth == 0 {
			return err
		}
		return nil
	}
	for _, rec := range recs {
		isOwner := rec.OwnerSessionID == jm.sessionID
		existing, seen := merged[rec.JobID]
		// Owner record wins over a forwarded copy. Between two records of the
		// same authority the shallower (already-recorded) one is kept.
		if !keepIncomingDescendantRow(seen, existing.isOwner, isOwner) {
			continue
		}
		// ownerSess is the session this row was read from (node), so the LIST
		// projection keys resumability on the owner, not the root caller (the
		// T11 advisory; mirrors the depth >= 2 read path).
		merged[rec.JobID] = descendantWalkRow{rec: rec, depth: depth, isOwner: isOwner, ownerSess: node}
	}

	if node.subagents == nil {
		return nil
	}
	for _, child := range node.liveSubagentSessions() {
		_ = s.collectDescendantJobs(child, depth+1, filter, merged)
	}
	return nil
}

// liveSubagentSessions returns the live (non-closed) direct-child sessions. The
// closed flag is read under each sub's own lock; the manager mutex is released
// before any child store is touched, preserving the manager-outer/sub-inner
// lock order and the leaf-lock discipline of the walk.
func (s *Session) liveSubagentSessions() []*Session {
	if s.subagents == nil {
		return nil
	}
	s.subagents.mu.Lock()
	subs := make([]*subagent, 0, len(s.subagents.subs))
	for _, sub := range s.subagents.subs {
		subs = append(subs, sub)
	}
	s.subagents.mu.Unlock()

	live := make([]*Session, 0, len(subs))
	for _, sub := range subs {
		if sub == nil || sub.sess == nil {
			continue
		}
		sub.mu.Lock()
		closed := sub.closed
		sub.mu.Unlock()
		if closed {
			continue
		}
		live = append(live, sub.sess)
	}
	return live
}

// hasWorkingSubagent reports whether a direct child is still at work
// (subagentActive): running, driven, or finalizing a generation until its
// finalize tail has delivered the report. A finished child's runtime kept warm
// for a quick follow-up is not. Only direct children are read: a child's
// generation cannot finish while its own delegates still run, since its
// finalization drains its subtree first.
func (s *Session) hasWorkingSubagent() bool {
	for _, sub := range s.liveDirectSubagents() {
		if active, _ := s.subagentActive(sub); active {
			return true
		}
	}
	return false
}

// liveSubagentSessionsBounded returns the live ordinary-subagent descendant
// sessions of s, treating any session whose ID is in stopIDs as a leaf: it
// neither reports nor descends past one. A live delegate runtime is tracked as a
// subagent of its parent (delegateRuntime.adopt -> subagents.track), so without
// this boundary a session would appear in the subtree of every delegate ancestor
// and delegate-anchoring would depend on map iteration order. Passing the live
// delegate runtime sessions as stopIDs confines each session to its NEAREST
// delegate ancestor.
func (s *Session) liveSubagentSessionsBounded(stopIDs map[string]struct{}) []*Session {
	if s == nil {
		return nil
	}
	var out []*Session
	var walk func(node *Session)
	walk = func(node *Session) {
		for _, child := range node.liveSubagentSessions() {
			if child == nil {
				continue
			}
			if _, stop := stopIDs[child.ID()]; stop {
				continue
			}
			out = append(out, child)
			walk(child)
		}
	}
	walk(s)
	return out
}

// liveDirectSubagents returns the live (non-closed) direct-child subagents,
// matching liveSubagentSessions's leaf-lock discipline: the manager mutex is
// released before each sub.mu is taken, and the closed flag is read under the
// sub's own lock. The drive-signal reader (spec §3) needs the *subagent (not just
// its Session) to apply the live/idle guard and launch the drive turn.
func (s *Session) liveDirectSubagents() []*subagent {
	if s.subagents == nil {
		return nil
	}
	s.subagents.mu.Lock()
	subs := make([]*subagent, 0, len(s.subagents.subs))
	for _, sub := range s.subagents.subs {
		subs = append(subs, sub)
	}
	s.subagents.mu.Unlock()

	live := make([]*subagent, 0, len(subs))
	for _, sub := range subs {
		if sub == nil || sub.sess == nil {
			continue
		}
		sub.mu.Lock()
		closed := sub.closed
		sub.mu.Unlock()
		if closed {
			continue
		}
		live = append(live, sub)
	}
	return live
}

// liveSubagentSession returns the live (non-closed) direct-child session for id,
// or nil. The closed flag is read under the sub's own lock, matching
// liveSubagentSessions's leaf-lock discipline.
func liveSubagentSession(mgr *subagentManager, id string) *Session {
	if mgr == nil {
		return nil
	}
	sub := mgr.get(id)
	if sub == nil || sub.sess == nil {
		return nil
	}
	sub.mu.Lock()
	closed := sub.closed
	sub.mu.Unlock()
	if closed {
		return nil
	}
	return sub.sess
}

var nestedFindJobRecord = findJobRecord

func (s *Session) nestedOrLocalJobManager(jobID string) (*jobManager, *jobstore.JobRecord, error) {
	local, err := sessionJobManager(s)
	if err != nil {
		return nil, nil, err
	}
	owner, forwarded := s.ownerJobManagerFor(jobID)
	if owner == nil {
		if forwarded != nil {
			return local, forwarded, nil
		}
		rec, err := nestedFindJobRecord(local, jobID)
		return local, rec, err
	}
	rec, err := nestedFindJobRecord(owner, jobID)
	if err != nil {
		if errors.Is(err, jobstore.ErrStoreClosed) && forwarded != nil {
			return local, forwarded, nil
		}
		return nil, nil, err
	}
	return owner, rec, nil
}

// resolveDescendantJobOwner resolves a job owned by a session at depth >= 2 in
// the live subtree (spec §2): the one-hop ownerJobManagerFor reaches only direct
// children, so a grandchild-or-deeper owner is found by recursing the LIVE
// subtree (DFS through liveSubagentSessions, the same enumeration
// collectDescendantJobs uses) and applying the existing single-hop
// ownerJobManagerFor step at each hop until the owner store holds the job_id. It
// returns the owner's jobManager, the owner Session (the load-bearing T11
// advisory: projection and resumability must key on the owner, not the root
// caller), the owner's DIRECT PARENT session (where the single-hop forwarded
// terminal copy lands — the closed-store read fallback resolves against it; for
// a direct child of the caller the parent IS the caller), the owner's record,
// and whether the owner was found.
//
// Leaf-lock discipline matches the walk: each store is read under its own lock
// (ownerJobManagerFor loads the node's store; liveSubagentSessions takes each
// sub.mu only to read the closed flag), and NO jobManager or session lock is
// held across the recursion.
func (s *Session) resolveDescendantJobOwner(jobID string) (*jobManager, *Session, *Session, *jobstore.JobRecord, bool) {
	if s == nil {
		return nil, nil, nil, nil, false
	}
	for _, child := range s.liveSubagentSessions() {
		// One single-hop step at this node: a job owned by a DIRECT child of
		// child is reachable through child.ownerJobManagerFor. The owner's direct
		// parent is therefore child.
		if owner, rec := child.ownerJobManagerFor(jobID); owner != nil {
			ownerSess := liveSubagentSession(child.subagents, rec.OwnerSessionID)
			if found, err := findJobRecord(owner, jobID); err == nil && ownerSess != nil {
				return owner, ownerSess, child, found, true
			}
		}
		// The child itself may own the job (a depth >= 2 owner with no further
		// descendants below it). Its direct parent is s.
		if child.jobManager != nil && child.jobManager.store != nil {
			if rec, err := child.jobManager.store.LoadJob(jobID); err == nil && rec != nil && rec.OwnerSessionID == child.id {
				return child.jobManager, child, s, rec, true
			}
		}
		// Recurse deeper into the live subtree.
		if owner, ownerSess, ownerParent, rec, ok := child.resolveDescendantJobOwner(jobID); ok {
			return owner, ownerSess, ownerParent, rec, ok
		}
	}
	return nil, nil, nil, nil, false
}

func (s *Session) stopNestedOrLocal(jobID string) (*jobstore.JobRecord, error) {
	local, err := sessionJobManager(s)
	if err != nil {
		return nil, err
	}
	owner, forwarded := s.ownerJobManagerFor(jobID)
	if owner != nil {
		// Spec 5.8's not_controllable path is reserved for future cross-process
		// owners; a live in-process owner routes directly to its job manager.
		rec, err := owner.stop(jobID)
		if err != nil {
			return rec, err
		}
		return rec, nil
	}
	if forwarded != nil && (forwarded.ParentJobID != "" || forwarded.ParentDelegateID != "") && forwarded.OwnerSessionID != s.id {
		if forwarded.Status.IsTerminal() {
			return forwarded.Clone(), nil
		}
		if guidance := s.notControllableDescendantError(jobID); guidance != nil {
			return nil, guidance
		}
		return nil, fmt.Errorf("not_controllable: nested job %q owner runtime is not live", jobID)
	}
	// A non-direct descendant (a grandchild-or-deeper job the caller neither owns
	// nor reaches through a direct child) is not directly controllable: the caller
	// must stop its direct delegate to cascade-stop the subtree (spec §2). This is
	// surfaced as guidance rather than silently routed.
	if guidance := s.notControllableDescendantError(jobID); guidance != nil {
		return nil, guidance
	}
	rec, err := local.stop(jobID)
	if err != nil {
		return rec, err
	}
	return rec, nil
}

// notControllableDescendantError returns the spec §2 non-direct-descendant
// guidance error if jobID is owned by a session in the caller's live subtree
// other than a direct child it owns the job through. It names the owning
// descendant session and the direct delegate the caller CAN stop to cascade-stop
// the subtree. Returns nil when jobID is not such a descendant.
func (s *Session) notControllableDescendantError(jobID string) error {
	child := s.directChildOwningDescendant(jobID)
	if child == nil {
		return nil
	}
	_, _, _, ownerRec, _ := s.resolveDescendantJobOwner(jobID)
	ownerID := child.id
	if ownerRec != nil && ownerRec.OwnerSessionID != "" {
		ownerID = ownerRec.OwnerSessionID
	}
	handle := child.owningDelegateID
	if handle == "" {
		return fmt.Errorf("not_controllable: job %q is owned by descendant session %q, not your direct delegate; stop your direct delegate for session %q to cascade-stop its subtree", jobID, ownerID, child.id)
	}
	return fmt.Errorf("not_controllable: job %q is owned by descendant session %q; stop your direct delegate %q to cascade-stop its subtree", jobID, ownerID, handle)
}

func (s *Session) stopChildren(parentJobID string) ([]*jobstore.JobRecord, error) {
	local, err := sessionJobManager(s)
	if err != nil {
		return nil, err
	}
	recs, err := local.store.LoadJobsWhere(func(rec *jobstore.JobRecord) bool {
		return rec.ParentJobID == parentJobID && !rec.Status.IsTerminal()
	})
	if err != nil {
		return nil, err
	}

	var stopped []*jobstore.JobRecord
	var stopErr error
	for jobID := range recs {
		stoppedRec, err := s.stopNestedOrLocal(jobID)
		if err != nil {
			stopErr = errors.Join(stopErr, err)
			continue
		}
		if stoppedRec != nil {
			stopped = append(stopped, stoppedRec)
		}
	}
	return stopped, stopErr
}

// stopDelegateSubtreeAndWait stops every managed shell in a stable delegate's
// live session subtree, then joins the exact runs observed by that stop. The
// traversal holds no job-manager or session lock across recursion or waits.
func (s *Session) stopDelegateSubtreeAndWait(childSession *Session) ([]*jobstore.JobRecord, error) {
	stopped, receipts, stopErr := s.stopDelegateSubtreeWithReceipts(childSession)
	for _, receipt := range receipts {
		stopErr = errors.Join(stopErr, receipt.wait())
	}
	return stopped, stopErr
}

func (s *Session) stopDelegateSubtreeWithReceipts(childSession *Session) ([]*jobstore.JobRecord, []jobStopReceipt, error) {
	if childSession == nil {
		return nil, nil, nil
	}
	var stopped []*jobstore.JobRecord
	var receipts []jobStopReceipt
	var stopErr error
	for _, grandchild := range childSession.liveSubagentSessions() {
		recs, childReceipts, err := s.stopDelegateSubtreeWithReceipts(grandchild)
		stopped = append(stopped, recs...)
		receipts = append(receipts, childReceipts...)
		stopErr = errors.Join(stopErr, err)
	}
	jm := childSession.jobManager
	if jm == nil || jm.store == nil {
		return stopped, receipts, stopErr
	}
	managerStopped, managerReceipts, err := jm.stopRunningWithReceipts()
	stopped = append(stopped, managerStopped...)
	receipts = append(receipts, managerReceipts...)
	stopErr = errors.Join(stopErr, err)
	if jm.stopReceiptsAfterCapture != nil {
		jm.stopReceiptsAfterCapture()
	}
	return stopped, receipts, stopErr
}

// directChildOwningDescendant returns the caller's direct-child session whose
// LIVE subtree owns jobID (spec §2's non-direct-descendant case). It is used to
// build the not_controllable guidance: a caller cannot directly control a job it
// does not own, but it CAN stop the direct delegate at the top of that job's
// subtree. Returns nil if jobID is not a known descendant of any live direct
// child. Leaf-lock: the per-hop resolution is the same single-hop step the live
// walk uses; no lock is held across the recursion.
func (s *Session) directChildOwningDescendant(jobID string) *Session {
	if s == nil {
		return nil
	}
	for _, child := range s.liveSubagentSessions() {
		// The direct child itself owns the job (a one-hop descendant).
		if child.jobManager != nil && child.jobManager.store != nil {
			if rec, err := child.jobManager.store.LoadJob(jobID); err == nil && rec != nil && rec.OwnerSessionID == child.id {
				return child
			}
		}
		// A session deeper in this child's live subtree owns the job (two+ hops).
		if _, _, _, _, ok := child.resolveDescendantJobOwner(jobID); ok {
			return child
		}
	}
	return nil
}

func (jm *jobManager) forwardLocked(e jobstore.Event) error {
	if jm.forward == nil || (jm.parentJobID == "" && jm.parentDelegateID == "") {
		return nil
	}
	return jm.forward(e)
}

func (jm *jobManager) forwardSnapshot(e jobstore.Event) error {
	jm.mu.Lock()
	forward := jm.forward
	parentJobID := jm.parentJobID
	parentDelegateID := jm.parentDelegateID
	jm.mu.Unlock()
	if forward == nil || (parentJobID == "" && parentDelegateID == "") {
		return nil
	}
	return forward(e)
}

func (jm *jobManager) recoverForwardedTerminalEvents() error {
	jm.mu.Lock()
	forward := jm.forward
	parentJobID := jm.parentJobID
	parentDelegateID := jm.parentDelegateID
	jm.mu.Unlock()
	if forward == nil || (parentJobID == "" && parentDelegateID == "") {
		return nil
	}

	recs, err := jm.store.LoadJobsWhere(func(rec *jobstore.JobRecord) bool {
		return jm.shouldRecoverForwardedTerminalRecord(rec, parentJobID, parentDelegateID)
	})
	if err != nil {
		return err
	}
	for _, rec := range recs {
		startedAt := rec.StartedAt
		if err := forward(jobstore.Event{
			Kind:             jobstore.EventJobStarted,
			TS:               startedAt,
			JobID:            rec.JobID,
			Type:             rec.Type,
			Command:          rec.Command,
			Background:       rec.Background,
			Intent:           rec.Intent,
			WorkingDir:       rec.WorkingDir,
			Task:             rec.Task,
			Description:      rec.Description,
			ParentSessionID:  rec.ParentSessionID,
			OwnerSessionID:   rec.OwnerSessionID,
			VisibleToSession: rec.VisibleToSession,
			ParentJobID:      rec.ParentJobID,
			ParentDelegateID: rec.ParentDelegateID,
			OriginTurnID:     rec.OriginTurnID,
			OriginToolCallID: rec.OriginToolCallID,
			OriginItemID:     rec.OriginItemID,
			StartedAt:        &startedAt,
			OutputPath:       rec.OutputPath,
			Provenance:       provenance.Clone(rec.Provenance),
		}); err != nil {
			return err
		}
		if err := forward(recordedEnd(rec, jm.now())); err != nil {
			return err
		}
	}
	return nil
}

// recordedEnd is the job_finished event that gives a copy of rec the end rec
// has. now dates an end that carries no time of its own.
func recordedEnd(rec *jobstore.JobRecord, now time.Time) jobstore.Event {
	if rec.EndedAt != nil {
		now = *rec.EndedAt
	}
	return jobstore.Event{
		Kind:                   jobstore.EventJobFinished,
		TS:                     now,
		JobID:                  rec.JobID,
		Status:                 rec.Status,
		Reason:                 rec.Reason,
		ExhaustionBudget:       rec.ExhaustionBudget,
		ExhaustionLimit:        rec.ExhaustionLimit,
		ExitCode:               rec.ExitCode,
		EndedAt:                rec.EndedAt,
		OutputBytes:            rec.OutputBytes,
		StructuredResult:       rec.StructuredResult,
		StructuredResultValid:  rec.StructuredResultValid,
		StructuredResultReason: rec.StructuredResultReason,
		TerminalGen:            rec.TerminalGen,
		Provenance:             provenance.Clone(rec.Provenance),
	}
}

// endsRecordedByOwners returns the end of each copied job whose owner's journal
// records one. The owners' session directories lie beside dir, the one the
// copies are in. It only reads the journals: an owner at work has its own open.
// One that cannot be read does not keep back the ends the others record: they
// are returned along with the error. The journal of a closed owner is not read:
// its jobs are lost.
func endsRecordedByOwners(dir string, copies map[string]*jobstore.JobRecord, closed map[string]bool, now time.Time) (map[string]jobstore.Event, error) {
	owned := make(map[string]map[string]bool)
	ends := make(map[string]jobstore.Event)
	for jobID, rec := range copies {
		if closed[rec.OwnerSessionID] {
			reapBackgroundProcessGroup(rec)
			for _, end := range jobstore.Reconcile(map[string]*jobstore.JobRecord{jobID: rec}, nil, now) {
				end.Provenance = provenance.Clone(rec.Provenance)
				ends[jobID] = end
			}
			continue
		}
		if owned[rec.OwnerSessionID] == nil {
			owned[rec.OwnerSessionID] = make(map[string]bool)
		}
		owned[rec.OwnerSessionID][jobID] = true
	}
	var unread []error
	for _, ownerID := range slices.Sorted(maps.Keys(owned)) {
		jobIDs := owned[ownerID]
		recorded, _, err := jobstore.ReadEventsWhere(filepath.Join(filepath.Dir(dir), ownerID, "jobs.jsonl"), func(event *jobstore.Event) bool { return jobIDs[event.JobID] })
		if err != nil {
			unread = append(unread, err)
			continue
		}
		for jobID, rec := range jobstore.Fold(recorded) {
			if rec.Status.IsTerminal() && rec.TerminalGen != "" {
				ends[jobID] = recordedEnd(rec, now)
			}
		}
	}
	return ends, errors.Join(unread...)
}

// adoptOwnerEnds gives each of copies the end its owner's journal records, and
// passes that on to the sessions above.
func (jm *jobManager) adoptOwnerEnds(copies map[string]*jobstore.JobRecord) (unread, err error) {
	_, closed := jm.delegateController.unavailableDelegateSessions()
	ends, unread := endsRecordedByOwners(jm.dir, copies, closed, jm.now())
	for _, jobID := range slices.Sorted(maps.Keys(ends)) {
		if err := jm.forwardEvent(ends[jobID]); err != nil {
			return unread, err
		}
	}
	return unread, nil
}

// adoptEndsOf gives the copies of ownerSessionID's commands the ends that its
// journal records by now.
func (jm *jobManager) adoptEndsOf(ownerSessionID string) error {
	copies, err := jm.store.LoadJobsWhere(func(rec *jobstore.JobRecord) bool {
		return rec.Status == jobstore.StatusRunning && rec.OwnerSessionID == ownerSessionID
	})
	if err != nil {
		return err
	}
	return errors.Join(jm.adoptOwnerEnds(copies))
}

func (jm *jobManager) recoverForwardedPendingNotifications() error {
	jm.mu.Lock()
	forward := jm.forward
	parentJobID := jm.parentJobID
	parentDelegateID := jm.parentDelegateID
	jm.mu.Unlock()
	if forward == nil || (parentJobID == "" && parentDelegateID == "") {
		return nil
	}

	recs, err := jm.store.LoadJobsWhere(func(rec *jobstore.JobRecord) bool {
		return rec.NotifyState == jobstore.NotifyPending && jm.shouldRecoverForwardedTerminalRecord(rec, parentJobID, parentDelegateID)
	})
	if err != nil {
		return err
	}
	for _, rec := range recs {
		if err := forward(jobstore.Event{
			Kind:        jobstore.EventJobNotificationPending,
			TS:          jm.recoveredEventTime(rec),
			JobID:       rec.JobID,
			TerminalGen: rec.TerminalGen,
			Provenance:  provenance.Clone(recordNotificationProvenance(rec)),
		}); err != nil {
			return err
		}
	}
	return nil
}

func (jm *jobManager) shouldRecoverForwardedTerminalRecord(rec *jobstore.JobRecord, parentJobID, parentDelegateID string) bool {
	if rec == nil ||
		(rec.ParentJobID != parentJobID || rec.ParentDelegateID != parentDelegateID) ||
		rec.OwnerSessionID != jm.sessionID ||
		!rec.Status.IsTerminal() ||
		rec.TerminalGen == "" {
		return false
	}
	return rec.Status != jobstore.StatusFailed || rec.Reason != "forward_failed"
}

func (jm *jobManager) recoveredEventTime(rec *jobstore.JobRecord) time.Time {
	if rec.EndedAt != nil {
		return *rec.EndedAt
	}
	return jm.now()
}

var forwardEventAfterAppend func(*jobManager)

// alreadyForwarded reports whether this journal already holds the forwarded
// event: a job_started for the job, or a job_finished or job_notification_pending
// for the same terminal generation. Child restore re-forwards every terminal
// record the child owns so a forward interrupted by a crash is repaired; this
// check is what keeps a completed forward from being repeated on each restore.
func (jm *jobManager) alreadyForwarded(e jobstore.Event) (bool, error) {
	switch e.Kind {
	case jobstore.EventJobStarted, jobstore.EventJobFinished, jobstore.EventJobNotificationPending:
	default:
		return false, nil
	}
	return jm.store.HasJobEvent(e.Kind, e.JobID, e.TerminalGen)
}

func (jm *jobManager) forwardEvent(e jobstore.Event) error {
	e.VisibleToSession = jm.sessionID
	// The copy lands in an ancestor's journal, which a crash reap or a sibling
	// branch's repair scans; the live group identity stays in the owner's own
	// journal, where only the owner's loss may reap it (#4843 review).
	e.ProcessGroupID, e.ProcessStartTime = 0, nil
	if held, err := jm.alreadyForwarded(e); err != nil {
		return err
	} else if held {
		return nil
	}
	if err := jm.store.Append(e); err != nil {
		return err
	}
	if forwardEventAfterAppend != nil {
		forwardEventAfterAppend(jm)
	}
	if e.Kind != jobstore.EventJobNotificationPending || jm.enqueue == nil {
		return nil
	}
	rec, err := jm.store.LoadJob(e.JobID)
	if err != nil {
		return err
	}
	if rec == nil || !jobstore.ShouldDeliver(rec) {
		return nil
	}
	// Owner-scoped notifications (spec §3/§10 drive-down): a forwarded event only
	// ever arrives from a CHILD, so the record is owned by a descendant, never by
	// this session. Appending it above preserves visibility (the parent can still
	// job_list down the tree) and the drive signal, but pushing it onto this
	// session's rail would interrupt the parent about a job it did not create. The
	// owner (the subagent) renders it on its own rail and is driven; this session
	// is notified only about its own jobs (incl. its direct delegates, which
	// finalize through the parent's own jm.enqueue, not forwardEvent). This is the
	// live counterpart of the restore-path filter in armPendingTerminalNotifications.
	if rec.OwnerSessionID != "" && rec.OwnerSessionID != jm.sessionID {
		return nil
	}
	jm.enqueue(jobNotificationFromRecord(rec))
	return nil
}
