package agent

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/identifier"
)

// worktreeSweep performs the sweep operation (spec §5 sweep, all three
// sweeps in order): registered managed worktrees, sidecar reconciliation,
// then git registry hygiene.
func (s *Session) worktreeSweep(ctx context.Context, orphanedDelegateDays float64) (WorktreeSweepResult, error) {
	st, err := s.worktreeLifecyclePrelude("sweep", false)
	if err != nil {
		return WorktreeSweepResult{}, err
	}
	run, control, done, err := s.worktreeControlRun(ctx, st.mainRepoRoot)
	if err != nil {
		return WorktreeSweepResult{}, err
	}
	defer done()

	owned := s.managedWorktreesFor(run, st.recordsRoot, st.project)
	metaDir := owned.metaDir

	out, err := run("worktree", "list", "--porcelain")
	if err != nil {
		return WorktreeSweepResult{}, fmt.Errorf("manage_worktree sweep: listing worktrees: %w", err)
	}
	managed := owned.entries(worktree.ParsePorcelain(out))

	sweep1Policy := sweepPolicy()
	sweep1Policy.reclaimOrphanedDelegates = time.Duration(orphanedDelegateDays * float64(24*time.Hour))
	removed1, skipped1, unlocked1 := s.collectRegisteredLanes(ctx, run, control, managed, metaDir, sweep1Policy)
	removed2, skipped2, err := s.reconcileOrphanSidecars(ctx, run, managed, metaDir, sweepPolicy())
	if err != nil {
		return WorktreeSweepResult{}, err
	}

	result := WorktreeSweepResult{
		Removed:  append(removed1, removed2...),
		Skipped:  append(skipped1, skipped2...),
		Unlocked: unlocked1,
	}

	ran, skipReason, err := s.pruneGitRegistry(run, control, owned)
	if err != nil {
		return WorktreeSweepResult{}, err
	}
	result.RegistryPruned = ran
	result.RegistrySkipReason = skipReason

	return result, nil
}

// laneSweepPolicy parameterizes the shared collection sweeps (spec §P3
// "Implementation parameterizes both sweep passes"). The model-facing `sweep`
// op passes sweepPolicy() (unchanged behavior — abort on the first mutation
// failure, no grace, every managed worktree in scope, the full unchanged/merged
// disposability test). The no-model-in-the-loop P3 residue collector passes a
// policy that narrows scope to delegate lanes past a grace window, swaps in the
// local-refs-only D0-auto predicate, appends a Disposed mark for its own store's
// records, and — critically — treats every per-lane mutation failure as a lost
// race (skip-and-continue) rather than aborting the whole pass.
type laneSweepPolicy struct {
	// delegateOnly restricts collection to sidecars carrying a DelegateID (P3
	// residue collection); sweep collects any managed lane.
	delegateOnly bool
	// grace, when > 0, skips any sidecar whose file mtime is younger than it
	// (P3's revival/hand-off window, keyed on the touched-on-KEEP mtime). The
	// sweep op's pass 1 disables it (0); pass 2 keeps worktree.ReconcileGrace.
	grace time.Duration
	// disposableAt judges an entry that still has a live worktree (sweep 1): it
	// runs any cleanliness/tip checks itself and returns (ok, reasonTag, err).
	// A non-nil err is always a soft per-lane skip in BOTH policies.
	disposableAt func(run worktree.GitRunner, lanePath string, sc worktree.Sidecar) (ok bool, headSHA, reason string, err error)
	// disposableBranch judges a branch with no registered worktree (sweep 2).
	disposableBranch func(run worktree.GitRunner, tip, baseSHA, mergeTarget string) (ok bool, reason string, err error)
	// abortOnError selects what a record that cannot be deleted does to pass 2:
	// true → the sweep returns the error and aborts (the sweep op); false → the record is
	// reported skipped and the sweep continues (P3: ENOENT is a normal race loss).
	abortOnError bool
	// prepareDispose, when non-nil, durably closes a stable delegate before the
	// first destructive collection operation.
	prepareDispose func(delegateID string) error
	// reclaimStrandedOwnMarker lets the sweep collect a lane carrying this
	// session's own marker while the session does not occupy it. Only the
	// model-facing sweep sets it: it is a tool call serialized against the
	// session's own create/switch, whereas the timer-driven residue sweep can run
	// between a switch taking its marker and recording the lane as current.
	// It is also the switch that turns on the owner-liveness verdict annotation
	// on skipped delegate lanes: the residue sweep discards every skip reason
	// it builds, so the probe's rendezvous scan and session-meta walk would be
	// pure cost there — including during a budgeted close.
	reclaimStrandedOwnMarker bool
	// reclaimOrphanedDelegates, when > 0, lets the sweep release a locked
	// delegate lane whose parent session provably cannot act as its disposer
	// (orphanedDelegateMarker): the parent's store records the delegate's
	// isolation disposal, or the parent session is gone or has been inactive
	// at least this long. The operator-directed orphan arm (#5471); the
	// model-facing sweep sets it only when the caller passes
	// orphaned_delegate_days.
	reclaimOrphanedDelegates time.Duration
}

// ctxCancelled reports whether ctx's deadline/cancellation has fired. It exists
// as a named predicate so the sweeps' per-lane budget check reads as a control
// decision rather than an error inspection preceding a nil-error return.
func ctxCancelled(ctx context.Context) bool {
	return ctx.Err() != nil
}

// sweepPolicy reproduces the model-facing `sweep` behavior exactly (spec
// §5): every managed lane in scope, no grace, abort on the first record that
// cannot be reconciled, the full unchanged-or-merged disposability test (both the
// ancestry and cherry arms), and no Disposed mark.
func sweepPolicy() laneSweepPolicy {
	return laneSweepPolicy{
		abortOnError:             true,
		reclaimStrandedOwnMarker: true,
		disposableAt: func(run worktree.GitRunner, lanePath string, sc worktree.Sidecar) (bool, string, string, error) {
			clean, offending, cErr := worktree.CleanTree(run, lanePath)
			if cErr != nil {
				return false, "", "status check failed: " + cErr.Error(), cErr
			}
			if !clean {
				return false, "", "dirty: " + strings.Join(offending, ", "), nil
			}
			tipOut, tErr := run("-C", lanePath, "rev-parse", "HEAD")
			if tErr != nil {
				return false, "", "rev-parse HEAD failed: " + tErr.Error(), tErr
			}
			head := strings.TrimSpace(tipOut)
			ok, reason, dErr := disposableOrMergeCheckFailure(run, head, sc.BaseSHA, sc.MergeTarget)
			return ok, head, reason, dErr
		},
		disposableBranch: disposableOrMergeCheckFailure,
	}
}

// disposableOrMergeCheckFailure is disposableReason with a failed merge check
// reported as the skip reason, alongside the error that decides whether the
// sweep aborts.
func disposableOrMergeCheckFailure(run worktree.GitRunner, tip, baseSHA, mergeTarget string) (bool, string, error) {
	disposable, reasonTag, dErr := disposableReason(run, tip, baseSHA, mergeTarget)
	if dErr != nil {
		return false, "merge check failed: " + dErr.Error(), dErr
	}
	return disposable, reasonTag, nil
}

// collectRegisteredLanes disposes of registered managed worktrees (spec §5
// sweep pass 1): a worktree is collected (dir + branch + sidecar removed)
// iff it is unlocked (or carries only this session's own stale marker, which is
// no obstacle — see staleOwnMarker below), has no live work under it, has a
// sidecar, passes the policy's grace/delegate filters, and is disposable per
// the policy predicate.
// Every entry that fails one of those tests is reported skipped with the reason,
// and so is one whose git query or removal fails: a lane that cannot be collected
// does not keep the others. The sweep stops early once ctx is cancelled: the P3
// close pass's shared budget, or the sweep request. It writes registry and lane
// files through control, the env run's git runs in, under the control policy.
func (s *Session) collectRegisteredLanes(ctx context.Context, run worktree.GitRunner, control *execenv.LocalExecutionEnvironment, managed []managedEntry, metaDir string, policy laneSweepPolicy) (removed, skipped, unlocked []WorktreeSweepEntry) {
	// One clock per pass: every lane's staleness is judged against the same
	// instant. The orphan memo holds one folded store state per parent
	// session, so a pass over many lanes of one parent folds that parent's
	// journal once.
	now := time.Now()
	var orphanMemo map[string]delegatestore.State
	if policy.reclaimOrphanedDelegates > 0 {
		orphanMemo = make(map[string]delegatestore.State)
	}
	for _, e := range managed {
		if ctxCancelled(ctx) {
			break
		}
		// Not locked: the occupancy rule, owner-independent (spec §5 sweep 1;
		// EvSweepCandidate skips any locked state regardless of whose marker).
		lockSt := worktree.Unlocked
		if e.Locked {
			lockSt = worktree.ClassifyReason(e.LockReason, s.id, "")
		}
		// A lane carrying THIS session's own marker while the session does not
		// occupy it is crash residue — what a process death inside the lane, or a
		// resume whose re-entry was refused before the lane was recorded as
		// current, leaves behind. `remove` and `switch` already treat that residue
		// as unlocked-for-us (spec §5), so sweep is the one operation that stranded
		// a lane under its own owner: it skipped the marker, leaving the lane
		// locked and un-collectible until a later close swept it. The marker is
		// therefore no obstacle to ELIGIBILITY here — but it is released only on
		// the path that actually collects the lane (just before collectLane), never
		// during evaluation. Eagerly unlocking a lane this pass then skips (dirty,
		// unmerged, in-grace, live work, not a delegate lane) is what would expose
		// it: the lock is the only thing stopping another session's sweep, and its
		// live-work view cannot see this session's work under the lane. Only our
		// own marker is ever released; a foreign or delegate marker stays the skip
		// it was, so another live session's occupancy is never taken.
		staleOwnMarker := policy.reclaimStrandedOwnMarker && lockSt == worktree.OwnSession && !s.occupiesManagedLane(e.Path)
		// An orphaned delegate marker is the one foreign lock this pass may
		// treat as absent (#5471): its parent's disposal lifecycle is the
		// lock's only sanctioned releaser and provably cannot act. The
		// release itself waits for the rungs below, and only the marker the
		// plan was made around is ever released — the claim protocol re-reads
		// the lock before touching it.
		orphanMark := worktree.Marker{}
		orphanBasis := orphanedByInactivity
		if policy.reclaimOrphanedDelegates > 0 && lockSt == worktree.Foreign && e.LockReason != "" {
			if m, basis, orphaned := s.orphanedDelegateMarker(ctx, e.LockReason, policy.reclaimOrphanedDelegates, now, orphanMemo); orphaned {
				orphanMark, orphanBasis = m, basis
			}
		}
		if !staleOwnMarker && orphanMark.DelegateID == "" && worktree.Decide(worktree.EvSweepCandidate, lockSt) == worktree.ActSkip {
			reason := "locked"
			if e.LockReason != "" {
				reason = fmt.Sprintf("locked (%s)", e.LockReason)
				// A delegate marker's owner session tree gets a liveness
				// verdict appended (issue #5471): a lane whose owning tree
				// looks dead is the issue's stuck population — invisible
				// behind a bare locked reason — and a live or unverifiable
				// owner must not be mistaken for one. REPORTING ONLY: the
				// verdict never changes this skip or any collection; the
				// lane is appended skipped below whatever it says, and
				// acting on it is the manual recipe in
				// docs/developing-evener/worktrees.md (a model or human
				// decision). Plain session markers and reasonless locks
				// keep their bare reason. The probe runs only for the
				// model-facing sweep (reclaimStrandedOwnMarker, the policy's
				// model-facing-only field): the automatic residue sweeps
				// discard every skip reason, so the probe there is pure cost.
				if m, ok := worktree.ParseMarker(e.LockReason); ok && m.DelegateID != "" && policy.reclaimStrandedOwnMarker {
					reason = fmt.Sprintf("locked (%s); %s", e.LockReason, s.delegateLaneOwnerLiveness(m))
				}
			}
			skipped = append(skipped, WorktreeSweepEntry{Name: e.Name, Path: e.Path, Reason: reason})
			continue
		}

		// Has a sidecar: provenance unknown otherwise, not ours to judge.
		if e.Record == nil {
			skipped = append(skipped, WorktreeSweepEntry{Name: e.Name, Path: e.Path, Reason: "sidecar-less"})
			continue
		}
		sc := *e.Record
		if err := laneOutOfReach(sc, e.Path); err != nil {
			skipped = append(skipped, WorktreeSweepEntry{Name: e.Name, Path: e.Path, Reason: err.Error()})
			continue
		}
		if orphanMark.DelegateID != "" && sc.DelegateID != orphanMark.DelegateID {
			// Provenance: the marker and the sidecar must name the same
			// delegate, or the lane is not the orphan the plan was made
			// around.
			skipped = append(skipped, WorktreeSweepEntry{Name: e.Name, Path: e.Path, Reason: "locked (" + e.LockReason + ")"})
			continue
		}

		if policy.delegateOnly && sc.DelegateID == "" {
			skipped = append(skipped, WorktreeSweepEntry{Name: e.Name, Path: e.Path, Reason: "not a delegate lane"})
			continue
		}

		ignoredIdleDelegateID := ""
		if policy.prepareDispose != nil {
			ignoredIdleDelegateID = sc.DelegateID
		}
		// No live work under it (belt and braces alongside the lock). P3 may
		// omit only the exact idle descriptor whose lane it is preparing to
		// close; an ordinary sweep and all other work remain strict blockers.
		if live := s.liveWorkUnderExceptIdleDelegate(e.Path, ignoredIdleDelegateID); len(live) > 0 {
			skipped = append(skipped, WorktreeSweepEntry{Name: e.Name, Path: e.Path, Reason: "live work: " + strings.Join(live, ", ")})
			continue
		}
		// Before any lock is released and before prepareDispose closes a
		// delegate for good.
		removalControl, doneRemoval := s.worktreeRemovalControl(control, metaDir, e.Path, sc)
		laneRun, doneRead := s.worktreeLaneReadRunner(ctx, run, control, metaDir, e.Path, sc)
		doneLane := func() {
			doneRead()
			doneRemoval()
		}
		if err := requireRemovableLane(run, removalControl, e.Path); err != nil {
			doneLane()
			skipped = append(skipped, WorktreeSweepEntry{Name: e.Name, Path: e.Path, Reason: err.Error()})
			continue
		}
		orphanReleased := false
		if orphanMark.DelegateID != "" {
			released, relErr := s.releaseOrphanedDelegateMarker(control, e.Path, orphanMark, orphanBasis, policy.reclaimOrphanedDelegates)
			if relErr != nil {
				doneLane()
				skipped = append(skipped, WorktreeSweepEntry{Name: e.Name, Path: e.Path, Reason: "releasing orphaned delegate marker: " + relErr.Error()})
				continue
			}
			if !released {
				doneLane()
				skipped = append(skipped, WorktreeSweepEntry{Name: e.Name, Path: e.Path, Reason: "lock changed since listing"})
				continue
			}
			orphanReleased = true
		}
		if policy.grace > 0 {
			if age, ageErr := worktree.SidecarAge(metaDir, e.Name); ageErr == nil && age < policy.grace {
				doneLane()
				skipped = append(skipped, WorktreeSweepEntry{Name: e.Name, Path: e.Path, Reason: "in-grace"})
				continue
			}
		}

		disposable, headSHA, reasonTag, dErr := policy.disposableAt(laneRun, e.Path, sc)
		if dErr == nil && disposable {
			ok, reason, bErr := judgeLaneBranch(run, sc.BranchOrName(), headSHA, sc.BaseSHA, sc.MergeTarget, policy.disposableBranch)
			if bErr != nil || !ok {
				disposable, reasonTag, dErr = ok, reason, bErr
			}
		}
		// The unlock is the deliverable for a lane the release opened but this
		// pass cannot collect — not disposable, or not provably disposable: the
		// lane stays, visible to the merge and force paths that were the only
		// cleanup before, and to a later sweep once its work lands.
		if dErr != nil || !disposable {
			doneLane()
			if orphanReleased {
				unlocked = append(unlocked, WorktreeSweepEntry{Name: e.Name, Path: e.Path, Reason: reasonTag})
				continue
			}
			skipped = append(skipped, WorktreeSweepEntry{Name: e.Name, Path: e.Path, Reason: reasonTag})
			continue
		}

		// Collect: remove the worktree, delete the branch (-D, the merge gate
		// above already passed — spec §5 sweep 1's closing note, remove step 9's
		// rationale for never trusting `-d`), delete the sidecar. The optional
		// Disposed mark is appended after the remove and before the branch delete
		// (spec §P3: own-store records only).
		//
		// A lane that only survived the eligibility gate because its marker is
		// this session's own, stale one (staleOwnMarker) is released here — at the
		// one point where the pass has committed to collecting it, and after every
		// skip rung that could have kept the lane (and needed its lock) has been
		// passed. The release routes through the same EvLeave rule close uses, so a
		// foreign or delegate marker is still left untouched.
		//
		// The verdict that got us here came from the ONE `worktree list` snapshot
		// taken at the top of the pass, which every earlier lane's git calls have
		// since aged, so the marker is claimed and read in a single atomic step
		// (releaseStrandedOwnMarker): a marker someone else released since the
		// snapshot (a human running the documented `git worktree unlock` recovery,
		// or a second process on the same session id) and another session then
		// took is never unlocked, which would hand this lane's removal to sweep
		// while that session is rooted in it. A lane whose lock is no longer ours
		// is skipped, not collected.
		if staleOwnMarker {
			released, relErr := s.releaseStrandedOwnMarker(control, e.Path)
			if relErr != nil {
				doneLane()
				skipped = append(skipped, WorktreeSweepEntry{Name: e.Name, Path: e.Path, Reason: "releasing stranded own marker: " + relErr.Error()})
				continue
			}
			if !released {
				doneLane()
				skipped = append(skipped, WorktreeSweepEntry{Name: e.Name, Path: e.Path, Reason: "lock changed since listing"})
				continue
			}
		}
		warning, cErr := s.collectLane(laneRun, removalControl, metaDir, e.Name, sc.BranchOrName(), e.Path, true, policy)
		doneLane()
		if cErr != nil {
			// The release was made for a removal that did not happen. Put the
			// marker back so a lane this pass could not collect is exactly as
			// protected as it was, rather than left open to another session's
			// sweep (whose live-work view cannot see this session's work under it).
			if staleOwnMarker {
				s.restoreStrandedOwnMarker(control, e.Path)
			}
			if orphanReleased {
				s.restoreOrphanedDelegateMarker(control, e.Path, e.LockReason)
			}
			skipped = append(skipped, WorktreeSweepEntry{Name: e.Name, Path: e.Path, Reason: "not collected: " + cErr.Error()})
			continue
		}
		if warning != "" {
			reasonTag += ". " + warning
		}
		removed = append(removed, WorktreeSweepEntry{
			Name: e.Name, Path: e.Path,
			WorktreeRemoved: true, BranchRemoved: true, SidecarRemoved: true,
			Reason: reasonTag,
		})
	}

	return removed, skipped, unlocked
}

// releaseClaimedLock releases a lane's lock iff the lock file still carries
// the marker matches() accepts, reporting whether it did. It is false, with
// nothing released, when the lane is now unlocked or carries some other
// marker. matches sees the raw lock-file bytes. recheck, when non-nil, is a
// final eligibility check run after the claim has verified the marker — the
// claim holds the lock at that point, so it can re-derive a premise that can
// go stale between the plan and the release. A false verdict puts the lock
// back and reports nothing released.
//
// Confirming the marker and unlocking cannot be two steps: between a check and
// `git worktree unlock` the marker can be released (the documented manual
// recovery, or a second process on the same session id) and the lane taken by
// another session, whose lock the unlock would then remove. Git has no
// owner-checked unlock, so the lock file itself is claimed with a rename, which
// moves exactly the file that was there at that instant. The claimed content
// is then read: the expected marker is deleted (the lane is unlocked), anything
// else is put back without displacing a lock taken since. The lock file is
// read first, so a foreign lock is taken away only when it replaced the
// expected marker between that read and the claim, and then only until the
// restore.
//
// That instant is the floor, not an oversight: a filesystem has no
// compare-and-delete, so no protocol can keep git's lock effective across
// inspecting a file it is about to remove. Reaching it takes the expected
// marker being removed and another session's lock appearing between the read
// and the rename, and costs a foreign lane its lock only if a third process
// then collects it in those microseconds (or this process dies before the
// restore). Every other ordering leaves the foreign lock in place.
//
// The control policy's write authority applies exactly as it does to the
// sandboxed `git worktree remove` that follows: a session whose policy withholds
// registry writes is refused before the lock is touched (requireWritableDir).
func (s *Session) releaseClaimedLock(files execenv.FileMutator, lanePath string, matches func([]byte) bool, claimPrefix string, recheck func() bool) (released bool, err error) {
	entry, err := laneRegistryEntry(files, lanePath)
	if err != nil {
		return false, err
	}
	defer entry.Close()
	// Look before claiming: the claim briefly takes the lock away, so a lock
	// that is plainly not the expected one is never touched.
	reason, readErr := entry.read("locked")
	if os.IsNotExist(readErr) {
		return false, nil
	}
	if readErr != nil {
		return false, readErr
	}
	if !matches(reason) {
		return false, nil
	}
	if err := requireWritableDir(files, entry.path); err != nil {
		return false, err
	}
	if s.worktreeBeforeStrandedMarkerRelease != nil {
		s.worktreeBeforeStrandedMarkerRelease(lanePath)
	}
	claimed := claimPrefix + "-" + rand.Text()
	if err := entry.create(claimed, nil); err != nil {
		return false, err
	}
	if err := entry.rename("locked", claimed); err != nil {
		_ = entry.remove(claimed)
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	claimedReason, claimedErr := entry.read(claimed)
	if claimedErr == nil && matches(claimedReason) {
		if recheck != nil && !recheck() {
			// The premise the release was planned on no longer holds, and the
			// claim is holding the lock: put it back. A lock re-taken in the
			// meantime wins, as in the mismatch restore below.
			if linkErr := entry.link(claimed, "locked"); linkErr != nil && !os.IsExist(linkErr) {
				return false, fmt.Errorf("restoring the lock claimed from %s: %w", lanePath, linkErr)
			}
			_ = entry.remove(claimed)
			return false, nil
		}
		// The lane is already unlocked; a leftover claim file is harmless to git.
		if rmErr := entry.remove(claimed); rmErr != nil {
			s.emit(events.WarningData{Message: fmt.Sprintf("removing the released lock claim %s failed: %v", entry.file(claimed), rmErr)})
		}
		return true, nil
	}
	// Not the expected marker, or unreadable: restore it. Link fails when a
	// lock was taken in the meantime, and that newer lock stays.
	if linkErr := entry.link(claimed, "locked"); linkErr != nil && !os.IsExist(linkErr) {
		return false, fmt.Errorf("restoring the lock claimed from %s: %w", lanePath, linkErr)
	}
	_ = entry.remove(claimed)
	if claimedErr != nil {
		return false, fmt.Errorf("reading the claimed lock from %s: %w", lanePath, claimedErr)
	}
	return false, nil
}

// releaseStrandedOwnMarker releases the lock on a lane iff it still carries this
// session's own marker and the session does not occupy the lane, reporting
// whether it did. It is false, with nothing released, when the lane is now
// unlocked, carries a foreign or delegate marker, or is occupied after all.
// The claim protocol is the shared releaseClaimedLock's.
func (s *Session) releaseStrandedOwnMarker(files execenv.FileMutator, lanePath string) (released bool, err error) {
	if s.occupiesManagedLane(lanePath) {
		return false, nil
	}
	return s.releaseClaimedLock(files, lanePath, s.isOwnMarker, "locked.release", nil)
}

// requireWritableDir proves, through the control environment's policy-checked
// file layer, that dir is writable under the control policy: it writes and
// removes a probe file there. For a worktree registry entry, the lock file
// itself is then edited through the entry's no-symlink descriptor
// (registryEntry), which has the exclusive-create and hard-link semantics the
// claim and restore depend on and the file layer does not offer.
func requireWritableDir(files execenv.FileMutator, dir string) error {
	probe := filepath.Join(dir, ".evener-write-probe")
	if err := files.WriteFileRaw(probe, nil, 0o644); err != nil {
		return err
	}
	return files.RemovePath(probe)
}

// isOwnMarker reports whether the contents of a lock file are this session's
// own occupancy marker.
func (s *Session) isOwnMarker(lockFileContents []byte) bool {
	return worktree.ClassifyReason(strings.TrimSpace(string(lockFileContents)), s.id, "") == worktree.OwnSession
}

// laneGitDir is a lane's registry entry as its `.git` pointer file names it.
func laneGitDir(lanePath string) (string, error) {
	pointer, err := identifier.ReadGitPointerFile(filepath.Join(lanePath, ".git"))
	if err != nil {
		return "", err
	}
	gitdir, ok := identifier.PointerTarget(string(pointer), lanePath)
	if !ok {
		return "", fmt.Errorf("%s/.git is not a worktree pointer", lanePath)
	}
	return gitdir, nil
}

// laneRegistryEntry opens the registry entry that holds lanePath's lock. The
// common git dir above the registry is resolved once; the registry and the
// entry are then opened with no symlink, so either replaced by a link is
// refused. Under a control policy the common dir must be the policy's own.
func laneRegistryEntry(files execenv.FileMutator, lanePath string) (*registryEntry, error) {
	gitdir, err := laneGitDir(lanePath)
	if err != nil {
		return nil, err
	}
	registry := filepath.Dir(gitdir)
	if filepath.Base(registry) != "worktrees" {
		return nil, fmt.Errorf("%s/.git does not name a worktree registry entry", lanePath)
	}
	commonDir := identifier.ResolveClean(filepath.Dir(registry))
	if local, ok := files.(*execenv.LocalExecutionEnvironment); ok && local.Sandbox != nil &&
		local.Sandbox.Git.CommonDir != "" && commonDir != local.Sandbox.Git.CommonDir {
		return nil, fmt.Errorf("%s is not a worktree of %s", lanePath, local.Sandbox.Git.CommonDir)
	}
	return openRegistryEntry(filepath.Join(commonDir, "worktrees"), filepath.Base(gitdir))
}

// restoreLockMarker writes a lock file carrying reason back onto a lane whose
// release was made for a collection that then failed, so a lane this pass
// could not collect keeps the protection it had. It writes the lock file
// directly, exactly as the release removed it: the failure may be the sweep
// request's own cancellation, and every git query on that request's runner
// would then fail the same way and leave the lane unlocked. Creating the file
// exclusively makes it a no-op when the lane is gone (a remove that succeeded
// before a later step failed has nothing left to lock) and when the lane was
// locked since — a newer lock is never displaced. what names the marker kind
// in warnings. Best-effort: a failure warns, and the lane is left as the
// failure found it.
func (s *Session) restoreLockMarker(files execenv.FileMutator, lanePath, reason, what string) {
	entry, err := laneRegistryEntry(files, lanePath)
	if err != nil {
		if !os.IsNotExist(err) {
			s.emit(events.WarningData{Message: fmt.Sprintf("re-locking %s worktree marker at %s after a failed collection failed: %v", what, lanePath, err)})
		}
		return
	}
	defer entry.Close()
	if err := entry.create("locked", []byte(reason+"\n")); err != nil && !os.IsExist(err) {
		s.emit(events.WarningData{Message: fmt.Sprintf("re-locking %s worktree marker at %s after a failed collection failed: %v", what, lanePath, err)})
	}
}

// restoreStrandedOwnMarker puts this session's own marker back on a lane
// whose collection failed after its release, through the shared
// restoreLockMarker.
func (s *Session) restoreStrandedOwnMarker(files execenv.FileMutator, lanePath string) {
	s.restoreLockMarker(files, lanePath, worktree.FormatSessionMarker(s.id), "stranded own")
}

// collectLane runs the collection mechanics for one lane (spec §5 sweep 1 /
// §P3): removeLane (only when a worktree is registered), then — for
// a policy that marks — the own-store Disposed mark, then `branch -D`, then the
// sidecar delete. A lane a concurrent collector removed first is no error, so
// this one continues the remaining cleanup. Other failures are returned
// wrapped. The mark is best-effort inside markDisposed itself, so it never
// blocks the branch/sidecar cleanup. warning is removeLane's.
// collectLane deletes the lane's branch via the branch parameter — a
// parent-named delegate lane's branch differs from the name its sidecar and
// directory are keyed by.
func (s *Session) collectLane(run worktree.GitRunner, control *execenv.LocalExecutionEnvironment, metaDir, name, branch, path string, hasWorktree bool, policy laneSweepPolicy) (warning string, err error) {
	if policy.prepareDispose != nil {
		if err := policy.prepareDispose(name); err != nil {
			return "", fmt.Errorf("preparing stable delegate %q for disposal: %w", name, err)
		}
	}
	if hasWorktree {
		if warning, err = removeLane(run, control, path, false); err != nil {
			return "", fmt.Errorf("removing %s: %w", path, err)
		}
	}
	if _, err := run("branch", "-D", branch); err != nil {
		// Another path may have completed this deletion first (a dispose that
		// deletes the branch before its worktree, or a collection whose sidecar
		// outlived the branch). An already-absent branch is this step's success
		// state, so continue to the sidecar delete. Doubt is non-destructive, as
		// in the worktree remove above: a branch that still exists, or a probe
		// that could not answer, stays a real failure.
		gone, probeErr := branchGone(run, branch)
		if probeErr != nil || !gone {
			return "", fmt.Errorf("deleting branch %q: %w", branch, err)
		}
	}
	if err := s.deleteWorktreeSidecar(metaDir, name); err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("deleting sidecar for %q: %w", name, err)
	}
	return warning, nil
}

// laneBranchTip resolves the branch a lane's removal deletes, whose commits the
// lane's HEAD need not reach: another commit or branch may be checked out.
// exists is false when there is no such branch to delete.
func laneBranchTip(run worktree.GitRunner, branch string) (tip string, exists bool, err error) {
	out, err := run("rev-parse", "--verify", "refs/heads/"+branch)
	if err != nil {
		if gone, probeErr := branchGone(run, branch); probeErr == nil && gone {
			return "", false, nil
		}
		return "", false, fmt.Errorf("resolving branch %q: %w", branch, err)
	}
	return strings.TrimSpace(out), true, nil
}

// judgeLaneBranch applies judge to the branch a lane's removal deletes, whose
// commits the lane's HEAD need not reach. headSHA is a tip the caller has
// already found disposable. A branch confirmed absent, or still at headSHA,
// passes without another judgment and with no reason.
func judgeLaneBranch(run worktree.GitRunner, branch, headSHA, baseSHA, mergeTarget string, judge func(run worktree.GitRunner, tip, baseSHA, mergeTarget string) (bool, string, error)) (ok bool, reason string, err error) {
	tip, exists, err := laneBranchTip(run, branch)
	if err != nil {
		return false, "branch check failed: " + err.Error(), err
	}
	if !exists || tip == headSHA {
		return true, "", nil
	}
	return judge(run, tip, baseSHA, mergeTarget)
}

// disposableReason judges whether tip is disposable per spec §5's shared
// unchanged/merged test: tip == baseSHA (unchanged), or merged into
// mergeTarget's recorded tip (never HEAD). reason is "unchanged",
// "merged (ancestry)", "merged (cherry)", "merge target unknown", or
// "unmerged" — always set, whether or not disposable is true, so callers can
// use it directly as a skip reason on the false path.
func disposableReason(run worktree.GitRunner, tip, baseSHA, mergeTarget string) (disposable bool, reason string, err error) {
	if tip == baseSHA {
		return true, "unchanged", nil
	}
	mr, err := worktree.Merged(run, tip, mergeTarget, baseSHA)
	if err != nil {
		return false, "", err
	}
	switch {
	case mr.Merged:
		return true, fmt.Sprintf("merged (%s)", mr.Arm), nil
	case mr.TargetUnknown:
		return false, "merge target unknown", nil
	default:
		return false, "unmerged", nil
	}
}

// reconcileOrphanSidecars reconciles metadata sidecars with no matching
// registered worktree (spec §5 sweep pass 2): a sidecar younger than
// worktree.ReconcileGrace (judged by file mtime) is left alone as
// possibly-racing-create residue; older ones are resolved per the branch's
// current state (gone → stale, adopted → sidecar dropped, disposable →
// branch+sidecar deleted, checked out elsewhere → skipped, unmerged →
// kept as residue).
func (s *Session) reconcileOrphanSidecars(ctx context.Context, run worktree.GitRunner, managed []managedEntry, metaDir string, policy laneSweepPolicy) (removed, skipped []WorktreeSweepEntry, err error) {
	// A record-less worktree can share its name with a record elsewhere, so
	// only a recorded one stands for that record.
	registered, unrecorded := make(map[string]bool), make(map[string]bool)
	for _, e := range managed {
		if e.Record != nil {
			registered[e.Name] = true
		} else {
			unrecorded[e.Name] = true
		}
	}

	sidecars, corrupt, err := worktree.ListSidecarsWithErrors(metaDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("manage_worktree sweep: listing metadata: %w", err)
	}

	// grace defaults to worktree.ReconcileGrace (the sweep op's racing-create window);
	// P3 overrides it with laneGrace.
	grace := policy.grace
	if grace == 0 {
		grace = worktree.ReconcileGrace
	}

	// A reserved name whose bytes do not decode — a crash-torn create that no
	// error path could clean up — is invisible to ListSidecars, so reconciliation
	// must surface it rather than skip it: the name stays uncreatable until a
	// human removes the file, and naming it here is how that repair is
	// discoverable. It is reported, never deleted: malformed metadata does not
	// authorize a destructive cleanup. The same grace that protects an in-flight
	// create's not-yet-written sidecar applies here, so a create caught between
	// its O_EXCL open and its write is not misreported as corrupt.
	for _, ce := range corrupt {
		if ctxCancelled(ctx) {
			break
		}
		if registered[ce.Name] || unrecorded[ce.Name] {
			continue // a live registered worktree exists; sweep 1 already reports it "sidecar-less"
		}
		age, ageErr := worktree.SidecarAge(metaDir, ce.Name)
		switch worktree.ClassifyCorruptReservation(ce.Error, age, ageErr, grace) {
		case worktree.CorruptReservationInGrace:
			skipped = append(skipped, WorktreeSweepEntry{Name: ce.Name, Reason: "in-grace"})
		case worktree.CorruptReservationStaleCorrupt:
			skipped = append(skipped, WorktreeSweepEntry{
				Name:   ce.Name,
				Reason: "corrupt sidecar: " + ce.Error.Error(),
			})
		default:
			// None: not an undecodable record. Indeterminate: deleted between the
			// listing read and the age probe. Neither has anything to report.
		}
	}

	for _, sc := range sidecars {
		if ctxCancelled(ctx) {
			break
		}
		if registered[sc.Name] {
			continue // a live registered worktree exists; sweep 1's job, not reconciliation's
		}
		if policy.delegateOnly && sc.DelegateID == "" {
			skipped = append(skipped, WorktreeSweepEntry{Name: sc.Name, Reason: "not a delegate lane"})
			continue
		}
		if !sc.WorktreeRemoved {
			lanePath := sc.LanePath(filepath.Dir(metaDir))
			err := laneOutOfReach(sc, lanePath)
			if err == nil {
				err = requireLaneNotMoved(run, sc, lanePath)
			}
			if err != nil {
				skipped = append(skipped, WorktreeSweepEntry{Name: sc.Name, Reason: err.Error()})
				continue
			}
		}

		age, ageErr := worktree.SidecarAge(metaDir, sc.Name)
		if ageErr == nil && age < grace {
			skipped = append(skipped, WorktreeSweepEntry{Name: sc.Name, Reason: "in-grace"})
			continue
		}

		branch := sc.BranchOrName()
		if !branchExists(run, branch) {
			if err := s.deleteWorktreeSidecar(metaDir, sc.Name); err != nil && !os.IsNotExist(err) {
				if policy.abortOnError {
					return nil, nil, fmt.Errorf("manage_worktree sweep: deleting stale sidecar %q: %w", sc.Name, err)
				}
				skipped = append(skipped, WorktreeSweepEntry{Name: sc.Name, Reason: "collect race: " + err.Error()})
				continue
			}
			removed = append(removed, WorktreeSweepEntry{Name: sc.Name, SidecarRemoved: true, Reason: "stale sidecar (no worktree, no branch)"})
			continue
		}

		tipOut, tErr := run("rev-parse", "--verify", "refs/heads/"+branch)
		if tErr != nil {
			skipped = append(skipped, WorktreeSweepEntry{Name: sc.Name, Reason: "rev-parse failed: " + tErr.Error()})
			continue
		}
		tip := strings.TrimSpace(tipOut)

		// Adopted: the branch survived a prior branch-kept removal and the
		// user has since built on it (tip is neither the recorded base nor
		// the tip evener recorded at removal time) — evener's claim expires.
		if sc.WorktreeRemoved && worktree.Adopted(tip, sc.BaseSHA, sc.TipSHAAtRemoval) {
			if err := s.deleteWorktreeSidecar(metaDir, sc.Name); err != nil && !os.IsNotExist(err) {
				if policy.abortOnError {
					return nil, nil, fmt.Errorf("manage_worktree sweep: deleting adopted sidecar %q: %w", sc.Name, err)
				}
				skipped = append(skipped, WorktreeSweepEntry{Name: sc.Name, Reason: "collect race: " + err.Error()})
				continue
			}
			removed = append(removed, WorktreeSweepEntry{Name: sc.Name, SidecarRemoved: true, Reason: "adopted"})
			continue
		}

		// Not adopted (tip == base_sha, tip == tip_sha_at_removal, or no
		// removal record): eligible for the merge-gated branch deletion.
		disposable, reasonTag, dErr := policy.disposableBranch(run, tip, sc.BaseSHA, sc.MergeTarget)
		if dErr != nil {
			skipped = append(skipped, WorktreeSweepEntry{Name: sc.Name, Reason: reasonTag})
			continue
		}
		if !disposable {
			skipped = append(skipped, WorktreeSweepEntry{Name: sc.Name, Reason: reasonTag})
			continue
		}

		// The branch is disposable — an orphan branch+sidecar left when a crash
		// interrupted a prior collection between the worktree remove and branch
		// -D. The branch delete is the destructive step here (no worktree remains
		// to remove), so it can legitimately be refused (checked out elsewhere);
		// the own-store Disposed mark is therefore appended only once it succeeds.
		if policy.prepareDispose != nil {
			if err := policy.prepareDispose(sc.Name); err != nil {
				skipped = append(skipped, WorktreeSweepEntry{Name: sc.Name, Reason: "prepare disposal: " + err.Error()})
				continue
			}
		}
		if _, err := run("branch", "-D", branch); err != nil {
			reason := "checked out"
			if loc, ok := checkoutLocationOf(run, branch); ok {
				reason = "checked out at " + loc
			}
			skipped = append(skipped, WorktreeSweepEntry{Name: sc.Name, Reason: reason})
			continue
		}
		if err := s.deleteWorktreeSidecar(metaDir, sc.Name); err != nil && !os.IsNotExist(err) {
			if policy.abortOnError {
				return nil, nil, fmt.Errorf("manage_worktree sweep: deleting sidecar %q: %w", sc.Name, err)
			}
			skipped = append(skipped, WorktreeSweepEntry{Name: sc.Name, Reason: "collect race: " + err.Error()})
			continue
		}
		removed = append(removed, WorktreeSweepEntry{Name: sc.Name, BranchRemoved: true, SidecarRemoved: true, Reason: reasonTag})
	}

	return removed, skipped, nil
}

// pruneGitRegistry runs repo-wide `git worktree prune` registry hygiene
// (spec §5 sweep pass 3) only when every `prunable`-annotated porcelain
// entry is one of evener's; a non-managed prunable entry (a
// user's own sibling worktree, momentarily or permanently absent) makes this
// deliberately not this tool's call to deregister, and the whole sweep is
// skipped with a reason naming the entry. It is also skipped while a worktree is
// still on disk, where only its .git file is missing or damaged, or out of reach,
// or a prunable entry's detached HEAD holds commits nothing else does. A sandboxed
// session removes each prunable entry itself, for removeLane's reason.
func (s *Session) pruneGitRegistry(run worktree.GitRunner, control *execenv.LocalExecutionEnvironment, owned managedWorktrees) (ran bool, skipReason string, err error) {
	out, err := run("worktree", "list", "--porcelain")
	if err != nil {
		// Named for this pass: the sweep op reads the listing twice (pass 1 and
		// here), and an identical message left the two failure paths
		// indistinguishable in both errors and tests.
		return false, "", fmt.Errorf("manage_worktree sweep: registry pass: listing worktrees: %w", err)
	}
	var prunable []string
	for _, e := range worktree.ParsePorcelain(out) {
		if !e.Prunable {
			continue
		}
		prunable = append(prunable, e.Path)
		// A worktree beside the records can be deleted together with its record.
		// It is not out of reach then: the state directory is the session's own.
		_, record, _ := owned.lookup(e.Path)
		if record == nil && !isUnderManagedDir(canonicalOrClean(e.Path), owned.recordsDir) {
			return false, fmt.Sprintf("non-managed prunable entry: %s (%s)", e.Path, e.PrunableReason), nil
		}
		if _, err := os.Lstat(e.Path); !os.IsNotExist(err) {
			return false, fmt.Sprintf("prunable entry %s is still on disk (%s); git worktree repair, run without a path in the main checkout, can restore it", e.Path, e.PrunableReason), nil
		}
		if record != nil {
			if err := laneOutOfReach(*record, e.Path); err != nil {
				return false, fmt.Sprintf("prunable entry %s: %v", e.Path, err), nil
			}
		}
		// With the folder gone, the registry record is all that holds a
		// detached HEAD.
		n, err := recordOnlyCommits(run, e)
		if err != nil {
			return false, fmt.Sprintf("cannot check the detached HEAD %s of %s: %v", e.Head, e.Path, err), nil
		}
		if n > 0 {
			return false, fmt.Sprintf("%s holds %d commit(s) at %s that no branch holds; put them on a branch, then sweep again", e.Path, n, e.Head), nil
		}
	}
	if sandboxed(control) {
		var stuck []string
		for _, path := range prunable {
			var (
				removalControl *execenv.LocalExecutionEnvironment
				doneRemoval    func()
			)
			if _, record, _ := owned.lookup(path); record != nil {
				removalControl, doneRemoval = s.worktreeRemovalControl(control, owned.metaDir, path, *record)
			} else if isUnderManagedDir(canonicalOrClean(path), owned.recordsDir) {
				removalControl, doneRemoval = s.worktreeRemovalControlForHolder(control, path, owned.recordsDir)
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

// resolveBaseFromActiveRoot resolves baseRef to an explicit commit SHA against
// activeRoot (spec §2 "Base resolution"). An absent base defaults to HEAD.
// baseRef is trimmed and rejected for whitespace, control characters, or a
// leading '-' before git sees it, so an option-like value can never be
// interpreted as a flag.
func resolveBaseFromActiveRoot(run worktree.GitRunner, activeRoot, baseRef string) (string, error) {
	ref := strings.TrimSpace(baseRef)
	if ref == "" {
		ref = "HEAD"
	}
	if strings.HasPrefix(ref, "-") {
		return "", fmt.Errorf("manage_worktree create: base_ref %q must not start with %q", ref, "-")
	}
	if strings.ContainsFunc(ref, func(r rune) bool { return r <= ' ' }) {
		return "", fmt.Errorf("manage_worktree create: base_ref %q must not contain whitespace or control characters", ref)
	}
	out, err := run("-C", activeRoot, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	sha := strings.TrimSpace(out)
	if err == nil && sha == "" {
		err = errors.New("git named no commit")
	}
	if err != nil {
		return "", fmt.Errorf("manage_worktree create: base_ref %q cannot be resolved to a commit from %s: %w", ref, activeRoot, err)
	}
	return sha, nil
}

// branchExists reports whether refs/heads/<name> already exists.
func branchExists(run worktree.GitRunner, name string) bool {
	_, err := run("show-ref", "--verify", "--quiet", "refs/heads/"+name)
	return err == nil
}

// branchGone reports whether refs/heads/<name> is confirmed absent. It uses
// for-each-ref, which exits 0 when the pattern matches nothing, so a non-nil
// error means the probe itself could not answer and callers must treat it as
// doubt, not as absence: unlike branchExists, this distinguishes the two.
func branchGone(run worktree.GitRunner, name string) (bool, error) {
	out, err := run("for-each-ref", "--format=%(refname)", "refs/heads/"+name)
	if err != nil {
		return false, err
	}
	// for-each-ref also matches a literal pattern as a prefix up to a slash, so
	// refs/heads/foo matches refs/heads/foo/bar. Only an exact refname line means
	// the branch itself still exists; a descendant line means foo is gone.
	want := "refs/heads/" + name
	for line := range strings.SplitSeq(out, "\n") {
		if strings.TrimSpace(line) == want {
			return false, nil
		}
	}
	return true, nil
}

// managedWorktreeExists reports whether a managed worktree already lives at
// worktreePath (a directory carrying a .git pointer), so create only suggests
// switch when switch would actually succeed (spec §3 step 4).
func managedWorktreeExists(worktreePath string) bool {
	_, err := os.Stat(filepath.Join(worktreePath, ".git"))
	return err == nil
}

// branchAtRoot returns the branch checked out at root, or "" when root is on a
// detached HEAD (spec §6 merge_target).
func branchAtRoot(run worktree.GitRunner, root string) string {
	out, err := run("-C", root, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}
