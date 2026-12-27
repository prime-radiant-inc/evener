package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
)

// WorktreeDisposeResult is the structured outcome of a successful dispose
// operation (spec §P1): the disposed / kept-after-eviction / already-disposed
// report with the lane path and branch.
type WorktreeDisposeResult struct {
	DelegateID string
	LanePath   string
	Branch     string
	// BranchKept reports that the lane folder is gone and Branch was left in
	// place on request.
	BranchKept      bool
	AlreadyDisposed bool
	Message         string
	// Warning names a HEAD whose commits force discarded, and a folder git could
	// not delete all of.
	Warning string
}

const stableWorktreeDisposalReason = "isolation_disposed"

// disposeOptions is what a dispose may give up or keep. The zero value refuses
// to lose anything and deletes the branch.
type disposeOptions struct {
	force      bool // discard unmerged commits
	forceDirty bool // discard uncommitted changes
	keepBranch bool // remove the folder and keep the branch
}

// worktreeDispose implements the model-facing dispose operation (spec §P1): it
// retires a delegate's isolation worktree lane by id after a validation ladder
// (ownership + quiescence, delivery quiescence, subtree quiescence, dispose-gate
// the retained child, foreign-lock refusal, D0-model evaluation). It is wrapped
// by the closing gate (beginDispose/endDispose): a session already closing
// refuses the op, and an admitted op holds disposeWG so Close() joins it before
// draining (spec §P1 "Dispose-turn vs own-close protocol").
func (s *Session) worktreeDispose(ctx context.Context, id string, opts disposeOptions) (WorktreeDisposeResult, error) {
	lane, release, err := s.acquireDelegateLaneOp("dispose", "disposing", id, nil)
	if err != nil {
		return WorktreeDisposeResult{}, err
	}
	defer release()
	return s.disposeDelegateLane(ctx, lane, opts)
}

// isDelegateID reports whether id has the delegate id shape (dlg_…). Only a
// delegate lane can be disposed; a bare worktree name or job id is refused as an
// invalid_request rather than silently missing.
func isDelegateID(id string) bool { return strings.HasPrefix(id, "dlg_") }

// worktreeDelegateOwnerError maps an ownership or snapshot error to the
// model-facing invalid_request form for a delegate-lane operation.
func worktreeDelegateOwnerError(op, id string, err error) error {
	if errors.Is(err, errDelegateNotControllable) {
		return fmt.Errorf("invalid_request: manage_worktree %s: %s is not a direct worktree-isolated delegate of this session: %w", op, id, err)
	}
	return fmt.Errorf("invalid_request: manage_worktree %s: %w", op, err)
}

// delegateLaneAdmission is the shared admission context of a delegate-lane
// operation: the validated delegate id, its stable owner snapshot, the resolved
// lane path, and what laneRecord found for it.
type delegateLaneAdmission struct {
	id        string
	state     delegateWorktreeSnapshot
	lanePath  string
	metaDir   string
	record    worktree.Sidecar
	recordErr error
}

// acquireDelegateLaneOp runs the admission ladder every delegate-lane
// operation (dispose, unlock) holds before it may touch a lane: id
// validation, the closing gate (spec §P1: beginDispose/endDispose, so
// Close() joins an admitted op before draining its lanes), the subtree
// handoff fence, the stable owner snapshot, and the lane-path resolution.
// The returned release must be deferred by the caller; it releases the
// fence and the close-gate registration in the reverse order they were
// acquired. Unwinding a refused admission is the helper's own deferred
// job, so a future refusal added mid-ladder cannot leak the fence or the
// close-gate registration. action names the operation's gerund in the
// busy refusal; busyWrap, when non-nil, is wrapped into that refusal so
// callers can classify it.
//
// err is a named return so the deferred unwind below can observe which
// return statement fired; a plain local would read as nil on every refusal
// and leak the close-gate registration.
func (s *Session) acquireDelegateLaneOp(op, action, id string, busyWrap error) (admission delegateLaneAdmission, release func(), err error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return delegateLaneAdmission{}, nil, fmt.Errorf("invalid_request: manage_worktree %s: id is required", op)
	}
	if !isDelegateID(id) {
		return delegateLaneAdmission{}, nil, fmt.Errorf("invalid_request: manage_worktree %s: %q is not a delegate id", op, id)
	}
	if !s.beginDispose() {
		return delegateLaneAdmission{}, nil, fmt.Errorf("manage_worktree %s: session is closing", op)
	}
	fenced := false
	defer func() {
		if err == nil {
			return
		}
		// A refused admission unwinds exactly what it acquired, in reverse:
		// the subtree fence, then the close-gate registration.
		if fenced {
			s.delegateController.endSubtreeLaneHandoff(id)
		}
		s.endDispose()
	}()
	if s.delegateController == nil {
		return delegateLaneAdmission{}, nil, fmt.Errorf("manage_worktree %s: stable delegate controller is unavailable", op)
	}
	// Fence the whole subtree before the quiescence snapshot and keep it
	// through the lane operation: the point-in-time reads below cannot see a
	// cold-restore commit, and a descendant that starts after the read would
	// run in a lane being operated on.
	if s.delegateController.beginSubtreeLaneHandoff(id) != laneHandoffAcquired {
		// Distinguish a permanent ownership refusal from the retryable busy
		// path: a caller retrying an id it can never operate on must be told so.
		if ownerErr := s.delegateController.stableWorktreeOwnerError(s, id); ownerErr != nil {
			return delegateLaneAdmission{}, nil, worktreeDelegateOwnerError(op, id, ownerErr)
		}
		busyErr := fmt.Errorf("manage_worktree %s: %s became active while %s; retry once it is idle", op, id, action)
		if busyWrap != nil {
			busyErr = fmt.Errorf("%w: %w", busyErr, busyWrap)
		}
		return delegateLaneAdmission{}, nil, busyErr
	}
	fenced = true
	state, snapshotErr := s.delegateController.stableWorktreeSnapshotForOwner(s, id)
	if snapshotErr != nil {
		return delegateLaneAdmission{}, nil, worktreeDelegateOwnerError(op, id, snapshotErr)
	}
	lanePath := filepath.Clean(strings.TrimSpace(state.descriptor.WorkingDir))
	if lanePath == "" || lanePath == "." {
		return delegateLaneAdmission{}, nil, fmt.Errorf("manage_worktree %s: %s has no recorded lane path", op, id)
	}
	metaDir, record, recordErr := s.laneRecord(id, lanePath)
	return delegateLaneAdmission{id: id, state: state, lanePath: lanePath, metaDir: metaDir, record: record, recordErr: recordErr},
		func() {
			s.delegateController.endSubtreeLaneHandoff(id)
			s.endDispose()
		}, nil
}

// disposeDelegateLane performs explicit isolation disposal from the
// admitted lane's stable delegate descriptor and controller state. jobs.jsonl
// remains solely the shell/watch authority and is never consulted for delegate
// ownership or lifecycle.
func (s *Session) disposeDelegateLane(ctx context.Context, lane delegateLaneAdmission, opts disposeOptions) (WorktreeDisposeResult, error) {
	id, state, lanePath, metaDir := lane.id, lane.state, lane.lanePath, lane.metaDir
	resumabilityClosed := !state.resumable
	alreadyDisposed := resumabilityClosed && state.notResumableReason == stableWorktreeDisposalReason
	sc, scErr := lane.record, lane.recordErr
	if scErr != nil && resumabilityClosed {
		if laneWorktreePresent(lanePath) {
			return WorktreeDisposeResult{
				DelegateID:      id,
				LanePath:        lanePath,
				Branch:          id,
				AlreadyDisposed: alreadyDisposed,
				Message:         fmt.Sprintf("Delegate %s resumability was already closed for %s; retained residue at %s because its sidecar is unreadable: %v", id, state.notResumableReason, lanePath, scErr),
			}, nil
		}
		result := disposeAlreadyDisposedGone(id, lanePath, scErr)
		result.AlreadyDisposed = alreadyDisposed
		if !alreadyDisposed {
			result.Message = fmt.Sprintf("Disposed delegate %s after permanent closure %s; its lane and sidecar were already gone.", id, state.notResumableReason)
		}
		return result, nil
	}
	if scErr != nil {
		return WorktreeDisposeResult{}, fmt.Errorf("manage_worktree dispose: %s sidecar unreadable; cannot resolve its git control environment: %w", id, scErr)
	}
	originalRoot := strings.TrimSpace(sc.OriginalRoot)
	if originalRoot == "" {
		return WorktreeDisposeResult{}, fmt.Errorf("manage_worktree dispose: %s sidecar has no original_root; cannot resolve its git control environment", id)
	}
	controlEnv, envErr := s.delegateDisposeControlEnv(originalRoot)
	if envErr != nil {
		return WorktreeDisposeResult{}, fmt.Errorf("manage_worktree dispose: %s: %w", id, envErr)
	}
	defer endEnvironmentScratch(controlEnv)
	budgetCtx, cancelBudget := ensureCloseBudget(ctx)
	defer cancelBudget()
	run := s.newWorktreeGitRunner(budgetCtx, controlEnv)
	removalControl, doneRemoval := s.worktreeRemovalControl(controlEnv, metaDir, lanePath, sc)
	defer doneRemoval()
	laneRun, doneRead := s.worktreeLaneReadRunner(budgetCtx, run, controlEnv, metaDir, lanePath, sc)
	defer doneRead()
	laneDirPresent := laneWorktreePresent(lanePath)
	// Before resumability is closed, which cannot be undone.
	if err := requireRemovableLane(run, removalControl, lanePath); err != nil {
		return WorktreeDisposeResult{}, fmt.Errorf("manage_worktree dispose: %s: %w", id, err)
	}

	if !laneDirPresent && !opts.forceDirty {
		if err := laneOutOfReach(sc, lanePath); err != nil {
			return WorktreeDisposeResult{}, fmt.Errorf("manage_worktree dispose: %s: %w (pass force_dirty to dispose of it anyway)", id, err)
		}
	}
	if err := requireLaneNotMoved(run, sc, lanePath); err != nil {
		return WorktreeDisposeResult{}, fmt.Errorf("manage_worktree dispose: %s: %w", id, err)
	}
	if laneDirPresent {
		if laneMain, conflict := s.delegateLaneProvenanceConflict(lanePath, originalRoot); conflict {
			return WorktreeDisposeResult{}, fmt.Errorf("manage_worktree dispose: %s lane at %s resolves to main root %s but its sidecar records %s; refusing on a provenance mismatch", id, lanePath, laneMain, originalRoot)
		}
	}
	alreadyDisposedHalfRemoved := alreadyDisposed && !laneDirPresent
	sub, liveErr := s.delegateLaneLiveWork("dispose", "disposing", id, state, lanePath, false)
	if liveErr != nil {
		return WorktreeDisposeResult{}, liveErr
	}

	gateArmed := false
	if sub != nil {
		if !sub.trySetDisposeGate() {
			return WorktreeDisposeResult{}, fmt.Errorf("manage_worktree dispose: %s became active while disposing; retry once it is idle", id)
		}
		gateArmed = true
	}
	gateConsumed := false
	defer func() {
		if gateArmed && !gateConsumed {
			sub.clearDisposeGate()
		}
	}()

	// Git can still have the lane registered, and locked, when its folder is gone.
	porcelain, lockErr := readWorktreePorcelain(run)
	if lockErr != nil {
		return WorktreeDisposeResult{}, fmt.Errorf("manage_worktree dispose: %s lock state could not be verified: %w", id, lockErr)
	}
	st := worktree.Unlocked
	if locked, reason := lockStateFromPorcelain(porcelain, lanePath); locked {
		st = worktree.ClassifyReason(reason, s.id, id)
	}
	// Of a lane whose folder is gone, keep_branch takes only git's record, and
	// leaves that too when another owner has locked it.
	if worktree.Decide(worktree.EvDisposeUnchanged, st) == worktree.ActRefuse && (laneDirPresent || !opts.keepBranch) {
		return WorktreeDisposeResult{}, fmt.Errorf("manage_worktree dispose: %s is locked by another owner; not the disposer's lane to reclaim", id)
	}

	var err error
	if laneDirPresent {
		err = s.disposeEvaluateLane(laneRun, id, lanePath, sc, opts)
	} else if !alreadyDisposedHalfRemoved && !opts.keepBranch {
		err = s.disposeEvaluateHalfRemoved(run, id, sc, opts.force)
	}
	// What only the lane's HEAD holds goes with git's record of the lane, and
	// disposeEvaluateLane judges that HEAD only when neither flag is set.
	warning := ""
	if err == nil && (!laneDirPresent || opts.force || opts.keepBranch) {
		warning, err = guardUnreferencedCommits(run, "dispose", porcelain, lanePath, opts.force)
	}
	if err != nil {
		return WorktreeDisposeResult{}, err
	}

	closedState, already, plans, closeErr := s.delegateController.closeStableWorktreeResumability(s, id, stableWorktreeDisposalReason, false)
	if closeErr != nil {
		if errors.Is(closeErr, errDelegateTargetBusy) {
			return WorktreeDisposeResult{}, fmt.Errorf("manage_worktree dispose: %s became active while disposing; retry once it is idle", id)
		}
		return WorktreeDisposeResult{}, fmt.Errorf("manage_worktree dispose: close resumability: %w", closeErr)
	}
	s.delegateController.emitDelegateUpdates(plans)
	state = closedState
	alreadyDisposed = already && state.notResumableReason == stableWorktreeDisposalReason
	if alreadyDisposedHalfRemoved {
		laneGone := isolationLane{delegateID: id, path: lanePath, branch: sc.BranchOrName(), keepBranch: opts.keepBranch}
		// No removal record means the disposal died before settling the branch.
		if opts.keepBranch && !sc.WorktreeRemoved {
			result, err := s.keepHalfRemovedBranch(run, removalControl, laneGone, metaDir)
			result.AlreadyDisposed, result.Warning = true, warning
			return result, err
		}
		if err := s.releaseDeadLaneRecord(run, removalControl, laneGone); err != nil {
			return WorktreeDisposeResult{}, fmt.Errorf("manage_worktree dispose: %s: %w", id, err)
		}
		result := s.disposeAlreadyDisposedRemnants(run, id, lanePath, metaDir, sc)
		result.Warning = warning
		return result, nil
	}
	gateConsumed = true
	result, err := s.disposeStableExecute(budgetCtx, laneRun, removalControl, state, lanePath, metaDir, sc.BranchOrName(), sub, laneDirPresent, st, opts, alreadyDisposed)
	// A lane retained after all has discarded nothing.
	if err == nil && !laneWorktreePresent(lanePath) {
		result.Warning = strings.TrimSpace(result.Warning + " " + warning)
	}
	return result, err
}

// disposeStableExecute receives the lane's git branch (Sidecar.BranchOrName())
// separately from the delegate id because a parent-named lane's branch differs
// from every id-keyed surface.
func (s *Session) disposeStableExecute(ctx context.Context, run worktree.GitRunner, control *execenv.LocalExecutionEnvironment, state delegateWorktreeSnapshot, lanePath, metaDir, branch string, sub *subagent, lanePresent bool, st worktree.LockState, opts disposeOptions, alreadyClosed bool) (WorktreeDisposeResult, error) {
	id := state.delegateID
	if sub != nil && sub.sess != nil {
		teardownChildSession(ctx, sub.sess)
		s.subagents.removeSession(state.descriptor.ChildSessionID, sub.sess)
	}
	// The child record is gone, so the controller pointer must go with it:
	// cleanup that keeps the lane (late dirty residue, a failed git call) leaves
	// a retry able to proceed instead of refusing it as an untracked runtime.
	runtime := state.runtime
	if runtime == nil && sub != nil {
		runtime = sub.sess
	}
	s.delegateController.detachReleasedLaneRuntime(id, runtime)
	s.publishReleasedWatchActivity(runtime)
	lane := isolationLane{delegateID: id, path: lanePath, branch: branch, keepBranch: opts.keepBranch}
	if branch == "" {
		// A lane record that reaches disposal without a resolved branch (a
		// future caller's omission) must not have its sidecar deleted with the
		// real branch stranded behind it, whichever arm would run. Touch
		// nothing; the lane stays exactly as it is, left for sweep.
		s.emit(events.WarningData{Message: fmt.Sprintf("delegate lane %s reached disposal without a resolved branch; left untouched", id)})
		return WorktreeDisposeResult{}, fmt.Errorf("manage_worktree dispose: %s resumability is closed but its branch was never resolved; residue retained at %s; left for sweep", id, lanePath)
	}
	if !lanePresent && opts.keepBranch {
		result, err := s.keepHalfRemovedBranch(run, control, lane, metaDir)
		result.AlreadyDisposed = alreadyClosed
		return result, err
	}
	outcome, note := s.disposeUnchangedLaneMechanics(run, control, st, lane, metaDir, downgradeUnlockKeep, opts.forceDirty)
	switch outcome {
	case laneKept:
		return WorktreeDisposeResult{
			DelegateID:      id,
			LanePath:        lanePath,
			Branch:          branch,
			AlreadyDisposed: alreadyClosed,
			Message:         fmt.Sprintf("Closed delegate %s resumability but retained residue: %s. The lane remains non-resumable and requires validation or manual cleanup.", id, note),
		}, nil
	case laneDeclined:
		return WorktreeDisposeResult{}, fmt.Errorf("manage_worktree dispose: %s resumability is closed but cleanup retained residue at %s because its lock could not be released; left for sweep", id, lanePath)
	default:
		branchFate := "deleted"
		if opts.keepBranch {
			branchFate = "kept"
		}
		message := fmt.Sprintf("Disposed delegate %s: removed its worktree lane at %s and %s branch %s.", id, lanePath, branchFate, branch)
		if !lanePresent {
			message = fmt.Sprintf("Disposed delegate %s: its worktree was already gone; cleaned up its branch %s and record.", id, branch)
		}
		return WorktreeDisposeResult{
			DelegateID:      id,
			LanePath:        lanePath,
			Branch:          branch,
			BranchKept:      opts.keepBranch,
			AlreadyDisposed: alreadyClosed,
			Message:         message,
			Warning:         note,
		}, nil
	}
}

// keepHalfRemovedBranch finishes keep_branch disposal of a lane whose folder is
// gone. It never deletes the branch, and on any failure it leaves the lane's
// record in place.
func (s *Session) keepHalfRemovedBranch(run worktree.GitRunner, control *execenv.LocalExecutionEnvironment, lane isolationLane, metaDir string) (WorktreeDisposeResult, error) {
	result := WorktreeDisposeResult{DelegateID: lane.delegateID, LanePath: lane.path, Branch: lane.branch}
	if _, err := run("rev-parse", "--verify", "refs/heads/"+lane.branch); err != nil {
		return result, fmt.Errorf("manage_worktree dispose: %s branch %s could not be confirmed; nothing was deleted: %w", lane.delegateID, lane.branch, err)
	}
	if err := s.releaseDeadLaneRecord(run, control, lane); err != nil {
		return result, fmt.Errorf("manage_worktree dispose: %s: %w", lane.delegateID, err)
	}
	s.recordKeptLaneBranch(run, lane, metaDir)
	result.BranchKept = true
	result.Message = fmt.Sprintf("Disposed delegate %s: its worktree was already gone; kept branch %s.", lane.delegateID, lane.branch)
	return result, nil
}

// releaseDeadLaneRecord removes git's record of a lane whose folder is gone, so
// that its branch can be checked out again. A lock other than this disposer's
// own marker stays, and the record with it.
func (s *Session) releaseDeadLaneRecord(run worktree.GitRunner, control *execenv.LocalExecutionEnvironment, lane isolationLane) error {
	porcelain, err := readWorktreePorcelain(run)
	if err != nil {
		return fmt.Errorf("listing worktrees: %w", err)
	}
	entry, ok := porcelainEntryAt(porcelain, lane.path)
	if !ok {
		return nil
	}
	if entry.Locked {
		if worktree.Decide(worktree.EvDisposeUnchanged, worktree.ClassifyReason(entry.LockReason, s.id, lane.delegateID)) != worktree.ActUnlock {
			return nil
		}
		if _, err := run("worktree", "unlock", lane.path); err != nil {
			return fmt.Errorf("unlocking the dead worktree record: %w", err)
		}
	}
	if _, err := removeLane(run, control, lane.path, false); err != nil {
		return fmt.Errorf("removing the dead worktree record: %w", err)
	}
	return nil
}

// disposeEvaluateLane applies the dirty-tree and ancestry checks before a
// stable delegate lane is removed.
func (s *Session) disposeEvaluateLane(run worktree.GitRunner, id, lanePath string, sc worktree.Sidecar, opts disposeOptions) error {
	clean, _, cErr := worktree.CleanTree(run, lanePath)
	if cErr != nil {
		return fmt.Errorf("manage_worktree dispose: %s clean-tree check: %w", id, cErr)
	}
	if !clean && !opts.forceDirty {
		return fmt.Errorf("manage_worktree dispose: %s has uncommitted changes; pass force_dirty to discard them", id)
	}

	if opts.keepBranch {
		if branch := sc.BranchOrName(); !branchExists(run, branch) {
			return fmt.Errorf("manage_worktree dispose: %s has no branch %s to keep", id, branch)
		}
		return nil
	}
	tipOut, tErr := run("-C", lanePath, "rev-parse", "HEAD")
	if tErr != nil {
		return fmt.Errorf("manage_worktree dispose: %s tip resolution: %w", id, tErr)
	}
	tip := strings.TrimSpace(tipOut)
	disposable, reason, dErr := disposableReason(run, tip, sc.BaseSHA, sc.MergeTarget)
	if dErr != nil {
		return fmt.Errorf("manage_worktree dispose: %s merge evaluation: %w", id, dErr)
	}
	if !disposable && !opts.force {
		aheadDesc := "unmerged commit(s) unknown"
		if ahead, _, ok := laneAheadCount(run, lanePath, sc.BaseSHA, ""); ok {
			aheadDesc = fmt.Sprintf("%d unmerged commit(s)", ahead)
		}
		return fmt.Errorf("manage_worktree dispose: %s has %s (%s); merge them first or pass force to discard them", id, aheadDesc, reason)
	}
	if opts.force {
		return nil
	}
	branch := sc.BranchOrName()
	ok, reason, bErr := judgeLaneBranch(run, branch, tip, sc.BaseSHA, sc.MergeTarget, disposableOrMergeCheckFailure)
	if bErr != nil {
		return fmt.Errorf("manage_worktree dispose: %s: %w", id, bErr)
	}
	if !ok {
		return fmt.Errorf("manage_worktree dispose: %s branch %s holds commits that are not checked out in the lane (%s); merge them first, keep them with keep_branch, or pass force to discard them", id, branch, reason)
	}
	return nil
}

// disposeEvaluateHalfRemoved judges the half-removed residue arm (spec §P1
// step 6): the lane dir is gone but the record, branch, and sidecar remain (a
// crash between `git worktree remove` and `branch -D`). The branch tip is judged
// via the OriginalRoot env; it returns nil when the tip is collectible and a
// refusal error naming the state otherwise.
func (s *Session) disposeEvaluateHalfRemoved(run worktree.GitRunner, id string, sc worktree.Sidecar, force bool) error {
	laneBranch := sc.BranchOrName()
	tipOut, tErr := run("rev-parse", "refs/heads/"+laneBranch)
	if tErr != nil {
		return fmt.Errorf("manage_worktree dispose: %s lane is gone and its branch tip could not be resolved: %w", id, tErr)
	}
	tip := strings.TrimSpace(tipOut)
	disposable, reason, dErr := disposableReason(run, tip, sc.BaseSHA, sc.MergeTarget)
	if dErr != nil {
		return fmt.Errorf("manage_worktree dispose: %s branch evaluation: %w", id, dErr)
	}
	if !disposable && !force {
		return fmt.Errorf("manage_worktree dispose: %s lane is half-removed (worktree gone, branch %s remains, %s); merge it or pass force to delete the branch", id, laneBranch, reason)
	}
	return nil
}

// disposeAlreadyDisposedRemnants runs the idempotent already-disposed cleanup
// (spec §P1 step 1): a re-issued dispose is a no-op that best-effort clears any
// remnants (the branch if its tip judges D0-model-collectible, the sidecar) and
// reports already-disposed. It never refuses.
func (s *Session) disposeAlreadyDisposedRemnants(run worktree.GitRunner, id, lanePath, metaDir string, sc worktree.Sidecar) WorktreeDisposeResult {
	branch := sc.BranchOrName()
	if sc.WorktreeRemoved {
		// The removal record marks a branch left in place on purpose.
		return WorktreeDisposeResult{DelegateID: id, LanePath: lanePath, Branch: branch, BranchKept: true, AlreadyDisposed: true,
			Message: fmt.Sprintf("Delegate %s was already disposed; its branch %s is kept.", id, branch)}
	}
	branchDeleted := false
	if tipOut, tErr := run("rev-parse", "refs/heads/"+branch); tErr == nil {
		tip := strings.TrimSpace(tipOut)
		if disposable, _, dErr := disposableReason(run, tip, sc.BaseSHA, sc.MergeTarget); dErr == nil && disposable {
			if _, delErr := run("branch", "-D", branch); delErr == nil {
				branchDeleted = true
			}
		}
	}
	_ = worktree.DeleteSidecar(metaDir, id)
	msg := fmt.Sprintf("Delegate %s was already disposed; cleaned up remnants.", id)
	if branchDeleted {
		msg = fmt.Sprintf("Delegate %s was already disposed; deleted its leftover branch and sidecar.", id)
	}
	return WorktreeDisposeResult{
		DelegateID:      id,
		LanePath:        lanePath,
		Branch:          branch,
		AlreadyDisposed: true,
		Message:         msg,
	}
}

// disposeAlreadyDisposedGone reports the idempotent already-disposed no-op for a
// lane whose sidecar is already gone (spec §P1 step 1): a completed dispose
// deleted the branch and sidecar, so there is nothing left to clean and no
// control env to resolve. A not-exist sidecar is the ordinary fully-torn-down
// case; any other read error means the durable disposed mark is still ground
// truth but cleanup was degraded (permissions/corruption), which the message
// notes. It never refuses — the durable Disposed mark is authoritative.
func disposeAlreadyDisposedGone(id, lanePath string, scErr error) WorktreeDisposeResult {
	msg := fmt.Sprintf("Delegate %s was already disposed; its lane and sidecar are already gone.", id)
	if !os.IsNotExist(scErr) {
		msg = fmt.Sprintf("Delegate %s was already disposed; its sidecar could not be read (%v), but the durable disposed mark is authoritative and its lane is gone.", id, scErr)
	}
	return WorktreeDisposeResult{
		DelegateID:      id,
		LanePath:        lanePath,
		Branch:          id,
		AlreadyDisposed: true,
		Message:         msg,
	}
}

// delegateDisposeControlEnv builds the git control env for a dispose op rooted
// at the sidecar's OriginalRoot (spec §P1: the main repo root, resolved from the
// sidecar rather than by walking up from the possibly-gone lane), mirroring
// delegate revival's control-env dance. It fails closed when the session env is
// not local or the control sandbox policy cannot be satisfied.
func (s *Session) delegateDisposeControlEnv(originalRoot string) (*execenv.LocalExecutionEnvironment, error) {
	return s.delegateLaneControlEnv(originalRoot)
}

// delegateLaneControlEnv builds the git control env for an operation on one
// delegate lane rooted at the sidecar's OriginalRoot (spec §P1: the main repo
// root, resolved from the sidecar rather than by walking up from the possibly
// gone lane), mirroring delegate revival's control-env dance. It fails closed
// when the session env is not local or the control sandbox policy cannot be
// satisfied.
func (s *Session) delegateLaneControlEnv(originalRoot string) (*execenv.LocalExecutionEnvironment, error) {
	local, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		return nil, errors.New("delegate lane operations require a local execution environment")
	}
	controlEnv := local.WithWorkingDirectory(originalRoot)
	if err := controlEnv.SandboxReRootError(); err != nil {
		return nil, err
	}
	if err := s.useDelegateWorktreeControlPolicy(controlEnv, originalRoot); err != nil {
		return nil, err
	}
	return controlEnv, nil
}

// delegateLaneProvenanceConflict reports whether lanePath resolves to a
// different main root than the sidecar records. A conflict means the lane at
// that path may belong to another checkout, so no operation may run git from
// the recorded root against it.
func (s *Session) delegateLaneProvenanceConflict(lanePath, originalRoot string) (string, bool) {
	local, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		return "", false
	}
	laneMain := resolveLaneMainRoot(local, lanePath)
	if laneMain == "" || filepath.Clean(laneMain) == filepath.Clean(originalRoot) {
		return "", false
	}
	return laneMain, true
}

// delegateLaneLiveWork clears the quiescence ladder shared by dispose and
// unlock: the delegate may have no running or unfinished work, no armed or
// pending watch send targeting it, no outstanding work in its delegate
// subtree, and no live background shell rooted in its lane. It returns the
// resident child subagent, when one is tracked, so the caller can arm the
// dispose gate and release that exact runtime. op and action name the caller in
// the refusal ("dispose"/"disposing", "unlock"/"unlocking"). allowSpentTeardown
// skips the child's subtree read when its one-time teardown pass is already
// spent: its job store is closed, so the read errors rather than observing
// work, and a spent pass means the child is closing and cannot run. Dispose
// keeps the strict read; unlock needs the skip so #4530's retry can proceed
// after a release that reported failure after consuming the pass.
func (s *Session) delegateLaneLiveWork(op, action, id string, state delegateWorktreeSnapshot, lanePath string, allowSpentTeardown bool) (*subagent, error) {
	if state.active || state.currentRunOpen || state.pendingStopSeq != 0 {
		return nil, fmt.Errorf("manage_worktree %s: %s still has running or unfinished work; wait for it to finish", op, id)
	}
	if s.subtreeWatchesTargeting(id, state.descriptor.ChildSessionID) {
		return nil, fmt.Errorf("manage_worktree %s: %s is the target of an armed or pending watch send; clear the watch before %s", op, id, action)
	}

	childID := state.descriptor.ChildSessionID
	sub := s.subagents.get(childID)
	if state.runtime != nil && (sub == nil || sub.sess == nil) {
		// The controller still names a resident runtime that is not in the
		// subagent registry: the operation cannot verify or release it, so no
		// lane handoff may proceed under it.
		return nil, fmt.Errorf("manage_worktree %s: %s has a resident runtime that is not tracked in the subagent registry; refusing: %w", op, id, errWorktreeLaneRuntimeUntracked)
	}
	if sub != nil && sub.sess != nil {
		if !allowSpentTeardown || !sub.sess.retirementTeardownSpent() {
			outstanding, outstandingErr := sub.sess.treeHasOutstandingWork()
			if outstandingErr != nil {
				return nil, fmt.Errorf("manage_worktree %s: %s subtree check: %w", op, id, outstandingErr)
			}
			if outstanding {
				return nil, fmt.Errorf("manage_worktree %s: %s still has outstanding work in its delegate subtree; wait for it to finish", op, id)
			}
		}
	}
	if shells := s.liveShellsUnderTree(lanePath); len(shells) > 0 {
		return nil, fmt.Errorf("manage_worktree %s: %s has live background shell(s) rooted in its lane: %s", op, id, strings.Join(shells, ", "))
	}
	return sub, nil
}

// laneWorktreePresent reports whether the lane directory still exists as a
// linked worktree (its .git file present). A missing lane routes dispose to the
// half-removed residue arm.
func laneWorktreePresent(lanePath string) bool {
	_, err := os.Stat(filepath.Join(lanePath, ".git"))
	return err == nil
}

// laneAheadCount returns how many commits the lane holds past its recorded
// base: the larger of its HEAD's count and, when branch is named, that
// branch's, whose commits need not be checked out. No disposal is decided on it,
// so an unresolvable HEAD count reports ok=false rather than a bogus 0.
// branchCounted reports that n covers the named branch too, without which a zero
// says nothing about the branch.
func laneAheadCount(run worktree.GitRunner, lanePath, baseSHA, branch string) (n int, branchCounted, ok bool) {
	count := func(tip string) (int, error) {
		return revListCount(run, "-C", lanePath, "rev-list", "--count", baseSHA+".."+tip)
	}
	n, err := count("HEAD")
	if err != nil {
		return 0, false, false
	}
	if branch != "" {
		if held, err := count("refs/heads/" + branch); err == nil {
			n, branchCounted = max(n, held), true
		}
	}
	return n, branchCounted, true
}

// revListCount runs a `rev-list --count` command and parses the number it
// prints.
func revListCount(run worktree.GitRunner, args ...string) (int, error) {
	out, err := run(args...)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(out))
}

// subtreeWatchesTargeting reports whether any watch anywhere in s's subtree
// targets id, the delegate being disposed. receiverSessionID is id's own
// child session ID (the receiver identity a stable-receiver watch on id
// carries; #695), threaded unchanged through the recursion.
func (s *Session) subtreeWatchesTargeting(id, receiverSessionID string) bool {
	if s.jobManager != nil && s.jobManager.watchesTargeting(id, receiverSessionID) {
		return true
	}
	for _, sub := range s.subagents.directSubagents() {
		if sub.sess != nil && sub.sess.subtreeWatchesTargeting(id, receiverSessionID) {
			return true
		}
	}
	return false
}

// watchesTargeting reports whether any armed watch config sends to id, any
// pending/terminal-flush watch-send frame resolves send_to id, or a
// stable-receiver watch's receiver identity names id, in this job manager.
// Read under jm.mu.
//
// A stable-receiver watch (the observer-sidecar class, #655,
// configureStableWatchOnSource) synthesizes send.To as the
// stableWatchReceiverTarget sentinel, never the delegate ID
// (applyStableReceiverWatchSend), so the plain send.To/ResolvedSendTo checks
// above never match id for that class of watch. watchConfigMatchesReceiver —
// the same receiver-keyed matching liveWatchSummariesForReceiver and the
// #655 job_stop live-watch inventory use — catches it by receiver identity
// instead: id plus receiverSessionID (id's own child session ID, resolved by
// the caller).
//
// This does NOT catch the structurally distinct descendant-receiver watch
// class configureDescendantReceiverWatch installs (job_watch source="job_…"
// against a descendant's concrete job): that class always stamps an empty
// ReceiverDelegateID (session.ID() only, never owningDelegateID), so
// watchConfigMatchesReceiver — which requires both fields — can never match
// it here. That gap is real but verified benign (#695 adversarial review,
// round 2): the watch lives in the OWNER descendant's own job manager, which
// Session.close's subagent cascade also tears down (jobManager.
// closeRuntimeState deletes it from jm.watches, and routeWatchNotifications
// separately refuses on jm.closing) synchronously, within the same dispose
// call, before a disposed receiver could ever see a delivery — see
// TestDescendantReceiverWatchSurvivesJobManagerClose.
func (jm *jobManager) watchesTargeting(id, receiverSessionID string) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for _, cfg := range jm.watches {
		if cfg.send != nil && cfg.send.To == id {
			return true
		}
		for key := range cfg.pending {
			if key.ResolvedSendTo == id {
				return true
			}
		}
		if watchConfigMatchesReceiver(cfg, receiverSessionID, id) {
			return true
		}
	}
	for cfg := range jm.terminalFlush {
		for key := range cfg.pending {
			if key.ResolvedSendTo == id {
				return true
			}
		}
		if watchConfigMatchesReceiver(cfg, receiverSessionID, id) {
			return true
		}
	}
	return false
}
