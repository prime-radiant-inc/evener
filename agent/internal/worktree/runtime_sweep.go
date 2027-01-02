package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/filecheck"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

// OrphanedBasis names which arm of OrphanedDelegateMarker found the parent
// unable to act.
type OrphanedBasis int

const (
	OrphanedByInactivity OrphanedBasis = iota
	OrphanedByDisposal
)

// OrphanedDelegateMarker reports whether reason is a delegate marker whose
// parent can no longer claim the lane.
func (r Runtime) OrphanedDelegateMarker(ctx context.Context, reason string, minInactivity time.Duration, now time.Time, memo map[string]delegatestore.State) (Marker, OrphanedBasis, bool) {
	m, ok := ParseMarker(reason)
	if !ok || m.DelegateID == "" || m.SessionID == "" || m.SessionID == r.deps.SessionID {
		return Marker{}, 0, false
	}
	stateDir := r.host.Snapshot().StateDir
	if stateDir == "" {
		return Marker{}, 0, false
	}
	if info, err := os.Stat(schema.SessionTranscriptPath(stateDir, m.SessionID)); err == nil {
		if now.Sub(info.ModTime()) >= minInactivity && !r.OwnerProbe().ParentMayBeLive(m) {
			return m, OrphanedByInactivity, true
		}
	} else if os.IsNotExist(err) {
		return m, OrphanedByInactivity, true
	}
	if ParentStoreClosedDelegate(ctx, stateDir, m.SessionID, m.DelegateID, memo) {
		return m, OrphanedByDisposal, true
	}
	return Marker{}, 0, false
}

// ParentStoreClosedDelegate reports whether the parent's delegate store records
// the delegate's isolation disposal.
func ParentStoreClosedDelegate(ctx context.Context, stateDir, parentSID, delegateID string, memo map[string]delegatestore.State) bool {
	owner := DelegateJournalOwner(stateDir, parentSID)
	state, ok := memo[owner]
	if !ok {
		events, _, err := delegatestore.ScanEvents(ctx, schema.SessionDelegateJournalPath(stateDir, owner), delegatestore.ScanLimits{})
		if err != nil {
			return false
		}
		state, err = delegatestore.Fold(events)
		if err != nil {
			return false
		}
		memo[owner] = state
	}
	agg, exists := state[delegateID]
	return exists && !agg.Resumable && agg.NotResumableReason == StableWorktreeDisposalReason
}

// DelegateJournalOwner resolves the root session whose delegate journal owns sid.
func DelegateJournalOwner(stateDir, sid string) string {
	if meta, err := schema.LoadSessionMeta(stateDir, sid); err == nil {
		if root := strings.TrimSpace(meta.JobTreeRootSessionID); root != "" {
			return root
		}
	}
	return sid
}

// ReleaseOrphanedDelegateMarker releases the lock on lanePath iff it still
// carries expected and (for inactivity) the parent remains inactive.
func (r Runtime) ReleaseOrphanedDelegateMarker(files execenv.FileMutator, lanePath string, expected Marker, basis OrphanedBasis, minInactivity time.Duration, beforeRelease func(string)) (bool, error) {
	if r.OccupiesManagedLane(lanePath) {
		return false, nil
	}
	var recheck func() bool
	if basis == OrphanedByInactivity {
		recheck = func() bool { return r.ParentStillInactive(expected, minInactivity) }
	}
	return ReleaseClaimedLock(files, lanePath, expected, beforeRelease, recheck, r.host.EmitWarning)
}

// ParentStillInactive re-verifies that m's parent remains inactive without a
// live process hosting its tree.
func (r Runtime) ParentStillInactive(m Marker, minInactivity time.Duration) bool {
	if r.OwnerProbe().ParentMayBeLive(m) {
		return false
	}
	stateDir := r.host.Snapshot().StateDir
	info, err := os.Stat(schema.SessionTranscriptPath(stateDir, m.SessionID))
	if err != nil {
		return os.IsNotExist(err)
	}
	return time.Since(info.ModTime()) >= minInactivity
}

// SweepPolicy parameterizes the shared collection sweeps.
type SweepPolicy struct {
	DelegateOnly             bool
	Grace                    time.Duration
	Collection               Collection
	AbortOnError             bool
	PrepareDispose           func(delegateID string) error
	AfterDispose             func(delegateID string)
	ReclaimStrandedOwnMarker bool
	ReclaimOrphanedDelegates time.Duration
}

// DefaultSweepPolicy returns the model-facing manage_worktree sweep policy.
func DefaultSweepPolicy() SweepPolicy {
	return SweepPolicy{
		AbortOnError:             true,
		ReclaimStrandedOwnMarker: true,
		Collection:               Explicit,
	}
}

// Sweep runs all three sweep passes in order.
func (r Runtime) Sweep(ctx context.Context, orphanedDelegateDays float64, beforeStrandedRelease func(string)) (SweepResult, error) {
	st, err := r.LifecyclePrelude("sweep", false)
	if err != nil {
		return SweepResult{}, err
	}
	run, control, done, err := r.ControlRun(ctx, st.MainRepoRoot)
	if err != nil {
		return SweepResult{}, err
	}
	defer done()

	owned := ReadIndex(run, st.RecordsRoot, st.Project, r.deps.WorktreeDir)
	metaDir := owned.MetaDir
	out, err := run("worktree", "list", "--porcelain")
	if err != nil {
		return SweepResult{}, fmt.Errorf("manage_worktree sweep: listing worktrees: %w", err)
	}
	managed := owned.Entries(ParsePorcelain(out))

	sweep1Policy := DefaultSweepPolicy()
	sweep1Policy.ReclaimOrphanedDelegates = time.Duration(orphanedDelegateDays * float64(24*time.Hour))
	removed1, skipped1, unlocked1 := r.CollectRegisteredLanes(ctx, run, control, managed, metaDir, sweep1Policy, beforeStrandedRelease)
	removed2, skipped2, err := r.ReconcileOrphanSidecars(ctx, run, managed, metaDir, DefaultSweepPolicy())
	if err != nil {
		return SweepResult{}, err
	}
	result := SweepResult{
		Removed:  append(removed1, removed2...),
		Skipped:  append(skipped1, skipped2...),
		Unlocked: unlocked1,
	}
	ran, skipReason, err := r.PruneGitRegistry(run, control, owned)
	if err != nil {
		return SweepResult{}, err
	}
	result.RegistryPruned = ran
	result.RegistrySkipReason = skipReason
	return result, nil
}

// RunLaneResidueSweep executes one automatic residue-collection pass and
// returns true when ctx was cancelled during the pass.
func (r Runtime) RunLaneResidueSweep(ctx context.Context, policy SweepPolicy, beforeStrandedRelease func(string)) (budgetHit bool) {
	defer func() {
		if ctx.Err() != nil {
			budgetHit = true
		}
	}()
	st := r.ResolveState(false)
	if st.Env == nil || st.MainRepoRoot == "" || st.RecordsRoot == "" {
		return false
	}
	run, control, done, err := r.ControlRun(ctx, st.MainRepoRoot)
	if err != nil {
		return false
	}
	defer done()
	owned := ReadIndex(run, st.RecordsRoot, st.Project, r.deps.WorktreeDir)
	metaDir := owned.MetaDir
	out, err := run("worktree", "list", "--porcelain")
	if err != nil {
		return false
	}
	managed := owned.Entries(ParsePorcelain(out))
	_, _, _ = r.CollectRegisteredLanes(ctx, run, control, managed, metaDir, policy, beforeStrandedRelease)
	out, err = run("worktree", "list", "--porcelain")
	if err != nil {
		return false
	}
	managed = owned.Entries(ParsePorcelain(out))
	_, _, _ = r.ReconcileOrphanSidecars(ctx, run, managed, metaDir, policy)
	return false
}

// CollectRegisteredLanes disposes eligible registered managed worktrees.
func (r Runtime) CollectRegisteredLanes(ctx context.Context, run GitRunner, control *execenv.LocalExecutionEnvironment, managed []ManagedEntry, metaDir string, policy SweepPolicy, beforeStrandedRelease func(string)) (removed, skipped, unlocked []SweepEntry) {
	now := time.Now()
	var orphanMemo map[string]delegatestore.State
	if policy.ReclaimOrphanedDelegates > 0 {
		orphanMemo = make(map[string]delegatestore.State)
	}
	for _, e := range managed {
		if ctx.Err() != nil {
			break
		}
		lockSt := e.LockState(r.deps.SessionID, "")
		staleOwnMarker := policy.ReclaimStrandedOwnMarker && lockSt == OwnSession && !r.OccupiesManagedLane(e.Path)
		orphanMark := Marker{}
		orphanBasis := OrphanedByInactivity
		if policy.ReclaimOrphanedDelegates > 0 && lockSt == Foreign && e.LockReason != "" {
			if m, basis, orphaned := r.OrphanedDelegateMarker(ctx, e.LockReason, policy.ReclaimOrphanedDelegates, now, orphanMemo); orphaned {
				orphanMark, orphanBasis = m, basis
			}
		}
		if !staleOwnMarker && orphanMark.DelegateID == "" && Decide(EvSweepCandidate, lockSt) == ActSkip {
			reason := "locked"
			if e.LockReason != "" {
				reason = fmt.Sprintf("locked (%s)", e.LockReason)
				if m, ok := ParseMarker(e.LockReason); ok && m.DelegateID != "" && policy.ReclaimStrandedOwnMarker {
					reason = fmt.Sprintf("locked (%s); %s", e.LockReason, r.OwnerProbe().Liveness(m))
				}
			}
			skipped = append(skipped, SweepEntry{Name: e.Name, Path: e.Path, Reason: reason})
			continue
		}
		if e.Record == nil {
			skipped = append(skipped, SweepEntry{Name: e.Name, Path: e.Path, Reason: "sidecar-less"})
			continue
		}
		sc := *e.Record
		if err := LaneOutOfReach(sc, e.Path); err != nil {
			skipped = append(skipped, SweepEntry{Name: e.Name, Path: e.Path, Reason: err.Error()})
			continue
		}
		if orphanMark.DelegateID != "" && sc.DelegateID != orphanMark.DelegateID {
			skipped = append(skipped, SweepEntry{Name: e.Name, Path: e.Path, Reason: "locked (" + e.LockReason + ")"})
			continue
		}
		if policy.DelegateOnly && sc.DelegateID == "" {
			skipped = append(skipped, SweepEntry{Name: e.Name, Path: e.Path, Reason: "not a delegate lane"})
			continue
		}
		ignoredIdleDelegateID := ""
		if policy.PrepareDispose != nil {
			ignoredIdleDelegateID = sc.DelegateID
		}
		if live := r.host.LiveWorkUnder(e.Path, ignoredIdleDelegateID); len(live) > 0 {
			skipped = append(skipped, SweepEntry{Name: e.Name, Path: e.Path, Reason: "live work: " + strings.Join(live, ", ")})
			continue
		}
		removalControl, doneRemoval := r.RemovalControl(control, metaDir, e.Path, sc)
		laneRun, doneRead := r.LaneReadRunner(ctx, run, control, metaDir, e.Path, sc)
		doneLane := func() {
			doneRead()
			doneRemoval()
		}
		if err := RequireRemovableLane(run, removalControl, e.Path); err != nil {
			doneLane()
			skipped = append(skipped, SweepEntry{Name: e.Name, Path: e.Path, Reason: err.Error()})
			continue
		}
		orphanReleased := false
		if orphanMark.DelegateID != "" {
			released, relErr := r.ReleaseOrphanedDelegateMarker(control, e.Path, orphanMark, orphanBasis, policy.ReclaimOrphanedDelegates, beforeStrandedRelease)
			if relErr != nil {
				doneLane()
				skipped = append(skipped, SweepEntry{Name: e.Name, Path: e.Path, Reason: "releasing orphaned delegate marker: " + relErr.Error()})
				continue
			}
			if !released {
				doneLane()
				skipped = append(skipped, SweepEntry{Name: e.Name, Path: e.Path, Reason: "lock changed since listing"})
				continue
			}
			orphanReleased = true
		}
		if policy.Grace > 0 {
			if age, ageErr := SidecarAge(metaDir, e.Name); ageErr == nil && age < policy.Grace {
				doneLane()
				skipped = append(skipped, SweepEntry{Name: e.Name, Path: e.Path, Reason: "in-grace"})
				continue
			}
		}
		disposable, reasonTag, dErr := policy.Collection.CheckLane(laneRun, run, e.Path, sc)
		if dErr != nil || !disposable {
			doneLane()
			if orphanReleased {
				unlocked = append(unlocked, SweepEntry{Name: e.Name, Path: e.Path, Reason: reasonTag})
				continue
			}
			skipped = append(skipped, SweepEntry{Name: e.Name, Path: e.Path, Reason: reasonTag})
			continue
		}
		if staleOwnMarker {
			released, relErr := r.ReleaseStrandedOwnMarker(control, e.Path, beforeStrandedRelease)
			if relErr != nil {
				doneLane()
				skipped = append(skipped, SweepEntry{Name: e.Name, Path: e.Path, Reason: "releasing stranded own marker: " + relErr.Error()})
				continue
			}
			if !released {
				doneLane()
				skipped = append(skipped, SweepEntry{Name: e.Name, Path: e.Path, Reason: "lock changed since listing"})
				continue
			}
		}
		warning, cErr := r.CollectLane(laneRun, removalControl, metaDir, e.Name, sc.BranchOrName(), e.Path, true, policy)
		doneLane()
		if cErr != nil {
			if staleOwnMarker {
				RestoreLockMarker(control, e.Path, FormatSessionMarker(r.deps.SessionID), "stranded own", r.host.EmitWarning)
			}
			if orphanReleased {
				RestoreLockMarker(control, e.Path, e.LockReason, "orphaned delegate", r.host.EmitWarning)
			}
			skipped = append(skipped, SweepEntry{Name: e.Name, Path: e.Path, Reason: "not collected: " + cErr.Error()})
			continue
		}
		if warning != "" {
			reasonTag += ". " + warning
		}
		removed = append(removed, SweepEntry{
			Name: e.Name, Path: e.Path,
			WorktreeRemoved: true, BranchRemoved: true, SidecarRemoved: true,
			Reason: reasonTag,
		})
	}
	return removed, skipped, unlocked
}

// ReleaseStrandedOwnMarker releases the lock on lanePath iff it still carries
// this session's own marker and the session does not occupy the lane.
func (r Runtime) ReleaseStrandedOwnMarker(files execenv.FileMutator, lanePath string, beforeRelease func(string)) (bool, error) {
	if r.OccupiesManagedLane(lanePath) {
		return false, nil
	}
	return ReleaseClaimedLock(files, lanePath, Marker{SessionID: r.deps.SessionID}, beforeRelease, nil, r.host.EmitWarning)
}

// CollectLane removes one lane's worktree (when registered), branch, and sidecar.
func (r Runtime) CollectLane(run GitRunner, control *execenv.LocalExecutionEnvironment, metaDir, name, branch, path string, hasWorktree bool, policy SweepPolicy) (warning string, err error) {
	if policy.PrepareDispose != nil {
		if err := policy.PrepareDispose(name); err != nil {
			return "", fmt.Errorf("preparing stable delegate %q for disposal: %w", name, err)
		}
	}
	if hasWorktree {
		if warning, err = RemoveLane(run, control, path, false); err != nil {
			return "", fmt.Errorf("removing %s: %w", path, err)
		}
	}
	if policy.AfterDispose != nil {
		policy.AfterDispose(name)
	}
	if _, err := run("branch", "-D", branch); err != nil {
		gone, probeErr := BranchGone(run, branch)
		if probeErr != nil || !gone {
			return "", fmt.Errorf("deleting branch %q: %w", branch, err)
		}
	}
	if err := r.DeleteSidecar(metaDir, name); err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("deleting sidecar for %q: %w", name, err)
	}
	return warning, nil
}

func ctxCancelled(ctx context.Context) bool {
	return ctx.Err() != nil
}

// ReconcileOrphanSidecars reconciles sidecars without a registered worktree.
func (r Runtime) ReconcileOrphanSidecars(ctx context.Context, run GitRunner, managed []ManagedEntry, metaDir string, policy SweepPolicy) (removed, skipped []SweepEntry, err error) {
	registered, unrecorded := make(map[string]bool), make(map[string]bool)
	for _, e := range managed {
		if e.Record != nil {
			registered[e.Name] = true
		} else {
			unrecorded[e.Name] = true
		}
	}
	sidecars, corrupt, listErr := ListSidecarsWithErrors(metaDir)
	if listErr != nil {
		if os.IsNotExist(listErr) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("manage_worktree sweep: listing metadata: %w", listErr)
	}
	grace := policy.Grace
	if grace == 0 {
		grace = ReconcileGrace
	}
	for _, ce := range corrupt {
		if ctxCancelled(ctx) {
			break
		}
		if registered[ce.Name] || unrecorded[ce.Name] {
			continue
		}
		age, ageErr := SidecarAge(metaDir, ce.Name)
		switch ClassifyCorruptReservation(ce.Error, age, ageErr, grace) {
		case CorruptReservationInGrace:
			skipped = append(skipped, SweepEntry{Name: ce.Name, Reason: "in-grace"})
		case CorruptReservationStaleCorrupt:
			skipped = append(skipped, SweepEntry{Name: ce.Name, Reason: "corrupt sidecar: " + ce.Error.Error()})
		}
	}
	for _, sc := range sidecars {
		if ctxCancelled(ctx) {
			break
		}
		if registered[sc.Name] {
			continue
		}
		if policy.DelegateOnly && sc.DelegateID == "" {
			skipped = append(skipped, SweepEntry{Name: sc.Name, Reason: "not a delegate lane"})
			continue
		}
		if !sc.WorktreeRemoved {
			lanePath := sc.LanePath(filepath.Dir(metaDir))
			err := LaneOutOfReach(sc, lanePath)
			if err == nil {
				err = RequireLaneNotMoved(run, sc, lanePath)
			}
			if err != nil {
				skipped = append(skipped, SweepEntry{Name: sc.Name, Reason: err.Error()})
				continue
			}
		}
		age, ageErr := SidecarAge(metaDir, sc.Name)
		if ageErr == nil && age < grace {
			skipped = append(skipped, SweepEntry{Name: sc.Name, Reason: "in-grace"})
			continue
		}
		branch := sc.BranchOrName()
		if !BranchExists(run, branch) {
			if err := r.DeleteSidecar(metaDir, sc.Name); err != nil && !os.IsNotExist(err) {
				if policy.AbortOnError {
					return nil, nil, fmt.Errorf("manage_worktree sweep: deleting stale sidecar %q: %w", sc.Name, err)
				}
				skipped = append(skipped, SweepEntry{Name: sc.Name, Reason: "collect race: " + err.Error()})
				continue
			}
			removed = append(removed, SweepEntry{Name: sc.Name, SidecarRemoved: true, Reason: "stale sidecar (no worktree, no branch)"})
			continue
		}
		tipOut, tErr := run("rev-parse", "--verify", "refs/heads/"+branch)
		if tErr != nil {
			skipped = append(skipped, SweepEntry{Name: sc.Name, Reason: "rev-parse failed: " + tErr.Error()})
			continue
		}
		tip := strings.TrimSpace(tipOut)
		if sc.WorktreeRemoved && Adopted(tip, sc.BaseSHA, sc.TipSHAAtRemoval) {
			if err := r.DeleteSidecar(metaDir, sc.Name); err != nil && !os.IsNotExist(err) {
				if policy.AbortOnError {
					return nil, nil, fmt.Errorf("manage_worktree sweep: deleting adopted sidecar %q: %w", sc.Name, err)
				}
				skipped = append(skipped, SweepEntry{Name: sc.Name, Reason: "collect race: " + err.Error()})
				continue
			}
			removed = append(removed, SweepEntry{Name: sc.Name, SidecarRemoved: true, Reason: "adopted"})
			continue
		}
		disposable, reasonTag, dErr := policy.Collection.CheckTip(run, tip, sc)
		if dErr != nil || !disposable {
			skipped = append(skipped, SweepEntry{Name: sc.Name, Reason: reasonTag})
			continue
		}
		if policy.PrepareDispose != nil {
			if err := policy.PrepareDispose(sc.Name); err != nil {
				skipped = append(skipped, SweepEntry{Name: sc.Name, Reason: "prepare disposal: " + err.Error()})
				continue
			}
		}
		if _, err := run("branch", "-D", branch); err != nil {
			reason := "checked out"
			if loc, ok := CheckoutLocation(run, branch); ok {
				reason = "checked out at " + loc
			}
			skipped = append(skipped, SweepEntry{Name: sc.Name, Reason: reason})
			continue
		}
		if policy.AfterDispose != nil {
			policy.AfterDispose(sc.Name)
		}
		if err := r.DeleteSidecar(metaDir, sc.Name); err != nil && !os.IsNotExist(err) {
			if policy.AbortOnError {
				return nil, nil, fmt.Errorf("manage_worktree sweep: deleting sidecar %q: %w", sc.Name, err)
			}
			skipped = append(skipped, SweepEntry{Name: sc.Name, Reason: "collect race: " + err.Error()})
			continue
		}
		removed = append(removed, SweepEntry{Name: sc.Name, BranchRemoved: true, SidecarRemoved: true, Reason: reasonTag})
	}
	return removed, skipped, nil
}

// PruneGitRegistry performs sweep pass 3 (git registry hygiene).
func (r Runtime) PruneGitRegistry(run GitRunner, control *execenv.LocalExecutionEnvironment, owned Index) (ran bool, skipReason string, err error) {
	out, err := run("worktree", "list", "--porcelain")
	if err != nil {
		return false, "", fmt.Errorf("manage_worktree sweep: registry pass: listing worktrees: %w", err)
	}
	var prunable []string
	for _, e := range ParsePorcelain(out) {
		if !e.Prunable {
			continue
		}
		prunable = append(prunable, e.Path)
		_, record, _ := owned.Lookup(e.Path)
		if record == nil && !UnderManagedDir(CanonicalOrClean(e.Path), owned.RecordsDir) {
			return false, fmt.Sprintf("non-managed prunable entry: %s (%s)", e.Path, e.PrunableReason), nil
		}
		if _, err := os.Lstat(e.Path); !os.IsNotExist(err) {
			return false, fmt.Sprintf("prunable entry %s is still on disk (%s); git worktree repair, run without a path in the main checkout, can restore it", e.Path, e.PrunableReason), nil
		}
		if record != nil {
			if err := LaneOutOfReach(*record, e.Path); err != nil {
				return false, fmt.Sprintf("prunable entry %s: %v", e.Path, err), nil
			}
		}
		n, err := RecordOnlyCommits(run, e)
		if err != nil {
			return false, fmt.Sprintf("cannot check the detached HEAD %s of %s: %v", e.Head, e.Path, err), nil
		}
		if n > 0 {
			return false, fmt.Sprintf("%s holds %d commit(s) at %s that no branch holds; put them on a branch, then sweep again", e.Path, n, e.Head), nil
		}
	}
	if Sandboxed(control) {
		var stuck []string
		for _, path := range prunable {
			var (
				removalControl *execenv.LocalExecutionEnvironment
				doneRemoval    func()
			)
			if _, record, _ := owned.Lookup(path); record != nil {
				removalControl, doneRemoval = r.RemovalControl(control, owned.MetaDir, path, *record)
			} else if UnderManagedDir(CanonicalOrClean(path), owned.RecordsDir) {
				removalControl, doneRemoval = r.RemovalControlForHolder(control, path, owned.RecordsDir)
			} else {
				removalControl, doneRemoval = control, func() {}
			}
			err := removalControl.RemoveWorktree(path, func(string) error { return errors.New("the worktree is back") })
			doneRemoval()
			if err != nil {
				stuck = append(stuck, fmt.Sprintf("cannot remove the registry entry of %s: %v", path, err))
			}
		}
		return len(stuck) == 0, strings.Join(stuck, "; "), nil
	}
	if _, err := run("worktree", "prune"); err != nil {
		return false, "", fmt.Errorf("manage_worktree sweep: git worktree prune: %w", err)
	}
	return true, "", nil
}

// ManagedWorktreeExists reports whether worktreePath carries a .git pointer.
func ManagedWorktreeExists(worktreePath string) bool {
	_, err := os.Stat(filepath.Join(worktreePath, ".git"))
	return err == nil
}

// ManagedLaneHolder validates that lanePath is an Evener-managed lane outside
// mainRoot under one of the project's trusted worktree directories.
func ManagedLaneHolder(worktreeDir, mainRoot, metaDir, lanePath string, sc Sidecar) (cleanLane, holder string, ok bool) {
	cleanLane = filepath.Clean(lanePath)
	if identifier.PathUnder(cleanLane, mainRoot) || identifier.PathUnder(CanonicalOrClean(cleanLane), CanonicalOrClean(mainRoot)) {
		return "", "", false
	}
	if ValidateName(sc.Name) != nil || CanonicalOrClean(sc.OriginalRoot) != CanonicalOrClean(mainRoot) {
		return "", "", false
	}
	holder, ok = strings.CutSuffix(cleanLane, string(filepath.Separator)+filepath.FromSlash(sc.Name))
	if !ok || holder == "" {
		return "", "", false
	}
	recordsDir := CanonicalOrClean(filepath.Dir(metaDir))
	recordsRoot := filepath.Dir(recordsDir)
	project := identifier.Project{ID: filepath.Base(recordsDir), CanonicalPath: CanonicalOrClean(mainRoot)}
	holder, ok = TrustedHolder(worktreeDir, holder, recordsRoot, recordsDir, project)
	if !ok {
		return "", "", false
	}
	return cleanLane, holder, true
}

// TrustedHolder reports whether holder names one of the project's trusted
// managed worktree directories without following a symlink at holder itself.
func TrustedHolder(worktreeDir, holder, recordsRoot, recordsDir string, project identifier.Project) (string, bool) {
	if fi, err := os.Lstat(holder); err == nil && (fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir()) {
		return "", false
	}
	holderKey := filepath.Join(CanonicalOrClean(filepath.Dir(holder)), filepath.Base(holder))
	defaultDir, _ := CreationDir(recordsRoot, project, "")
	candidates := []string{defaultDir, recordsDir}
	if worktreeDir != "" {
		if configuredDir, err := CreationDir(recordsRoot, project, worktreeDir); err == nil &&
			!identifier.PathUnder(configuredDir, project.CanonicalPath) {
			candidates = append(candidates, configuredDir)
		}
	}
	for _, c := range candidates {
		if c == "" {
			continue
		}
		if fi, err := os.Lstat(c); err == nil && (fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir()) {
			continue
		}
		if holderKey == filepath.Join(CanonicalOrClean(filepath.Dir(c)), filepath.Base(c)) {
			return holderKey, true
		}
	}
	return "", false
}

// RemovalControl returns a control env authorized for host removal checks on lanePath.
func (r Runtime) RemovalControl(control *execenv.LocalExecutionEnvironment, metaDir, lanePath string, sc Sidecar) (*execenv.LocalExecutionEnvironment, func()) {
	noop := func() {}
	if control == nil || !Sandboxed(control) || control.Sandbox.Mode == sandbox.ModeReadOnly {
		return control, noop
	}
	mainRoot := control.WorkingDirectory()
	_, holder, ok := ManagedLaneHolder(r.deps.WorktreeDir, mainRoot, metaDir, lanePath, sc)
	if !ok {
		return control, noop
	}
	return borrowRemovalControl(control, mainRoot, holder, r.endScratch)
}

// RemovalControlForHolder borrows a scoped control policy over holder for a
// record-less entry already verified under Evener's managed recordsDir.
func (r Runtime) RemovalControlForHolder(control *execenv.LocalExecutionEnvironment, lanePath, holder string) (*execenv.LocalExecutionEnvironment, func()) {
	noop := func() {}
	if control == nil || !Sandboxed(control) || control.Sandbox.Mode == sandbox.ModeReadOnly {
		return control, noop
	}
	mainRoot := control.WorkingDirectory()
	cleanLane := filepath.Clean(lanePath)
	if identifier.PathUnder(cleanLane, mainRoot) || identifier.PathUnder(CanonicalOrClean(cleanLane), CanonicalOrClean(mainRoot)) {
		return control, noop
	}
	if fi, err := os.Lstat(holder); err == nil && (fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir()) {
		return control, noop
	}
	return borrowRemovalControl(control, mainRoot, holder, r.endScratch)
}

func borrowRemovalControl(control *execenv.LocalExecutionEnvironment, mainRoot, holder string, endScratch func(execenv.ExecutionEnvironment)) (*execenv.LocalExecutionEnvironment, func()) {
	granted := control.WithWorkingDirectory(mainRoot)
	if err := granted.SandboxReRootError(); err != nil {
		endScratch(granted)
		return control, func() {}
	}
	if err := granted.UseControlPolicy(mainRoot, holder); err != nil {
		endScratch(granted)
		return control, func() {}
	}
	return granted, func() { endScratch(granted) }
}

// LaneReadRunner returns a GitRunner granting read-only visibility of lanePath
// when a restricted or private-mount workspace-write sandbox must inspect it.
func (r Runtime) LaneReadRunner(ctx context.Context, run GitRunner, control *execenv.LocalExecutionEnvironment, metaDir, lanePath string, sc Sidecar) (GitRunner, func()) {
	noop := func() {}
	if control == nil || !Sandboxed(control) || control.Sandbox.Mode == sandbox.ModeReadOnly {
		return run, noop
	}
	mainRoot := control.WorkingDirectory()
	cleanLane, resolvedHolder, ok := ManagedLaneHolder(r.deps.WorktreeDir, mainRoot, metaDir, lanePath, sc)
	if !ok {
		return run, noop
	}
	resolvedLane := filepath.Join(resolvedHolder, filepath.FromSlash(sc.Name))
	hiddenPrivateMount := control.Sandbox.Mode == sandbox.ModeWorkspaceWrite &&
		(identifier.PathUnder(resolvedLane, "/tmp") || identifier.PathUnder(resolvedLane, "/dev/shm"))
	if control.Sandbox.Mode != sandbox.ModeRestricted && !hiddenPrivateMount {
		return run, noop
	}
	if err := filecheck.SymlinkErrorDeep(resolvedLane, resolvedHolder); err != nil {
		return run, noop
	}
	if fi, err := os.Lstat(resolvedLane); err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return run, noop
	}
	readControl := control.WithWorkingDirectory(mainRoot)
	if err := readControl.SandboxReRootError(); err != nil {
		r.endScratch(readControl)
		return run, noop
	}
	if err := readControl.UseControlPolicy(mainRoot); err != nil {
		r.endScratch(readControl)
		return run, noop
	}
	if err := readControl.UseControlReadRoots(resolvedLane); err != nil {
		r.endScratch(readControl)
		return run, noop
	}
	readRun := r.NewGitRunner(ctx, readControl)
	wrapped := func(args ...string) (string, error) {
		if len(args) >= 2 && args[0] == "-C" {
			argPath := filepath.Clean(args[1])
			if argPath == cleanLane || argPath == resolvedLane {
				rewritten := append([]string{"-C", resolvedLane}, args[2:]...)
				return readRun(rewritten...)
			}
		}
		if len(args) >= 3 && args[0] == "worktree" && args[1] == "unlock" {
			argPath := filepath.Clean(args[2])
			if argPath == cleanLane || argPath == resolvedLane {
				rewritten := append([]string{"worktree", "unlock", resolvedLane}, args[3:]...)
				return run(rewritten...)
			}
		}
		return run(args...)
	}
	return wrapped, func() { r.endScratch(readControl) }
}

// Sandboxed reports whether env confines the commands it runs.
func Sandboxed(env *execenv.LocalExecutionEnvironment) bool {
	return env.Sandbox != nil && env.Sandbox.Enforced()
}

// RequireRemovableLane checks preconditions before removing lanePath.
func RequireRemovableLane(run GitRunner, control *execenv.LocalExecutionEnvironment, lanePath string) error {
	if err := RequireNoNestedWorktree(run, lanePath); err != nil {
		return err
	}
	if err := RequireLaneNamesItsEntry(control.WorkingDirectory(), lanePath); err != nil {
		return err
	}
	if !Sandboxed(control) {
		return nil
	}
	if err := control.CheckWorktreeRemovable(lanePath); err != nil {
		return fmt.Errorf("the sandbox cannot remove the worktree %s, so remove it from an unsandboxed session: %w", lanePath, err)
	}
	return nil
}

// RemoveLane deletes the worktree at lanePath and git's registry entry for it.
func RemoveLane(run GitRunner, control *execenv.LocalExecutionEnvironment, lanePath string, force bool) (warning string, err error) {
	if Sandboxed(control) {
		return "", control.RemoveWorktree(lanePath, func(entryPath string) error {
			if force {
				return nil
			}
			return RequireNothingToLose(run, lanePath, entryPath)
		})
	}
	args := []string{"worktree", "remove"}
	if force {
		args = append(args, "--force")
	}
	if _, err := run(append(args, "--", lanePath)...); err != nil {
		porcelain, listErr := ReadPorcelain(run)
		if _, registered := EntryAt(porcelain, lanePath); listErr != nil || registered {
			return "", errors.Join(err, listErr)
		}
	}
	if _, err := os.Lstat(lanePath); !os.IsNotExist(err) {
		return fmt.Sprintf("Git could not delete everything in %s; delete the rest by hand.", lanePath), nil
	}
	return "", nil
}

// RemoveFreshLane removes a lane added by a failed operation.
func RemoveFreshLane(run GitRunner, control *execenv.LocalExecutionEnvironment, lanePath string, endScratch func(execenv.ExecutionEnvironment)) (warning string, err error) {
	if err := RequireNoNestedWorktree(run, lanePath); err != nil {
		return "", err
	}
	mainRoot := control.WorkingDirectory()
	if !Sandboxed(control) || identifier.PathUnder(lanePath, mainRoot) {
		return RemoveLane(run, control, lanePath, true)
	}
	granted := control.WithWorkingDirectory(mainRoot)
	defer endScratch(granted)
	if err := granted.SandboxReRootError(); err != nil {
		return "", err
	}
	if err := granted.UseControlPolicy(mainRoot, filepath.Dir(CanonicalOrClean(lanePath))); err != nil {
		return "", err
	}
	return RemoveLane(run, granted, lanePath, true)
}

// DisposeUnchangedLaneMechanics executes the lock-release, worktree removal,
// branch disposition, and sidecar cleanup steps for a delegate lane whose
// resumability is already closed.
func (r Runtime) DisposeUnchangedLaneMechanics(
	run GitRunner,
	control *execenv.LocalExecutionEnvironment,
	st LockState,
	lane IsolationLane,
	metaDir string,
	downgrade DowngradePolicy,
	forceRemove bool,
	beforeRemove func(string),
) (outcome LaneDisposalOutcome, note string) {
	if lane.Branch == "" {
		r.host.EmitWarning(fmt.Sprintf("delegate lane %s reached disposal without a resolved branch; left untouched", lane.DelegateID))
		return LaneDeclined, "its branch was never resolved"
	}
	lanePath := filepath.Clean(lane.Path)
	switch Decide(EvDisposeUnchanged, st) {
	case ActUnlock:
		TouchSidecar(metaDir, lane.DelegateID)
		if _, err := run("worktree", "unlock", lanePath); err != nil {
			return LaneDeclined, ""
		}
	case ActNone:
	default:
		return LaneDeclined, ""
	}
	if beforeRemove != nil {
		beforeRemove(lanePath)
	}
	warning, err := RemoveLane(run, control, lanePath, forceRemove)
	if err != nil {
		switch downgrade {
		case DowngradeRelockKeep:
			marker := FormatDelegateMarker(lane.DelegateID, r.deps.SessionID)
			if _, lockErr := run("worktree", "lock", "--reason", marker, lanePath); lockErr != nil {
				r.host.EmitWarning(fmt.Sprintf("delegate lane %s kept after eviction but its lock could not be re-acquired at %s: %v", lane.DelegateID, lanePath, lockErr))
			}
			return LaneKept, fmt.Sprintf("%s at %s (not removed: %v; re-locked)", lane.DelegateID, lanePath, err)
		default:
			return LaneKept, fmt.Sprintf("%s at %s (not removed: %v; kept unlocked)", lane.DelegateID, lanePath, err)
		}
	}
	if lane.KeepBranch {
		r.RecordKeptLaneBranch(run, lane, metaDir)
		return LaneDisposed, warning
	}
	if _, err := run("branch", "-D", lane.Branch); err != nil {
		r.host.EmitWarning(fmt.Sprintf("delegate lane branch delete failed for %s: %v", lane.DelegateID, err))
	}
	_ = DeleteSidecar(metaDir, lane.DelegateID)
	return LaneDisposed, warning
}

// UnlockLaneIfOwn touches the sidecar and unlocks lanePath when the state
// machine allows releasing the caller's marker.
func UnlockLaneIfOwn(run GitRunner, ev LockEvent, st LockState, lanePath, metaDir, delegateID string) bool {
	switch Decide(ev, st) {
	case ActUnlock:
		TouchSidecar(metaDir, delegateID)
		if _, err := run("worktree", "unlock", lanePath); err != nil {
			return false
		}
		return true
	case ActNone:
		TouchSidecar(metaDir, delegateID)
		return true
	default:
		return false
	}
}

// EvaluateCloseLane evaluates whether a delegate isolation lane can be
// collected automatically at session close and returns a diagnostic note when kept.
func EvaluateCloseLane(laneRun GitRunner, lanePath string, lane IsolationLane, sc Sidecar) (collectible bool, note string) {
	ok, _, evalErr := Automatic.CheckLane(laneRun, laneRun, lanePath, sc)
	if evalErr != nil {
		return false, lane.DelegateID + " at " + lanePath + " (state unverifiable)"
	}
	if ok {
		return true, ""
	}
	dirty := "dirty unknown"
	if clean, _, cleanErr := CleanTree(laneRun, lanePath); cleanErr == nil {
		dirty = fmt.Sprintf("dirty=%t", !clean)
	}
	ahead := "ahead unknown"
	if count, _, countOK := AheadCount(laneRun, lanePath, sc.BaseSHA, lane.Branch); countOK {
		ahead = fmt.Sprintf("%d ahead", count)
	}
	return false, fmt.Sprintf("%s at %s (branch %s, %s, %s)", lane.DelegateID, lanePath, lane.Branch, ahead, dirty)
}

// ReLockLanes attempts to re-lock each undisposed lane and returns the ones
// whose re-lock failed and should be retried later.
func (r Runtime) ReLockLanes(local *execenv.LocalExecutionEnvironment, lanes []IsolationLane, failureMsg func(IsolationLane) string) []IsolationLane {
	var pending []IsolationLane
	for _, lane := range lanes {
		if r.ReLockOwnLane(local, lane) == ReLockFailed {
			if failureMsg != nil {
				r.host.EmitWarning(failureMsg(lane))
			}
			pending = append(pending, lane)
		}
	}
	return pending
}
