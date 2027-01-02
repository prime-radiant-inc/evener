package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
)

// WorktreeDisposeResult is the structured outcome of a successful dispose operation.
type WorktreeDisposeResult struct {
	DelegateID      string
	LanePath        string
	Branch          string
	BranchKept      bool
	AlreadyDisposed bool
	Message         string
	Warning         string
}

// WorktreeUnlockResult is the structured outcome of a successful unlock operation.
type WorktreeUnlockResult struct {
	DelegateID string
	LanePath   string
	Branch     string
	Message    string
}

var (
	errWorktreeLaneBusy             = errors.New("delegate lane is busy")
	errWorktreeLaneLockNotOwned     = errors.New("delegate lane lock is not this parent's")
	errWorktreeLaneRuntimeUntracked = errors.New("delegate lane has an untracked resident runtime")
	errWorktreeRuntimeRelease       = errors.New("resident runtime release failed")
)

func isDelegateID(id string) bool { return strings.HasPrefix(id, "dlg_") }

func worktreeDelegateOwnerError(op, id string, err error) error {
	if errors.Is(err, errDelegateNotControllable) {
		return fmt.Errorf("invalid_request: manage_worktree %s: %s is not a direct worktree-isolated delegate of this session: %w", op, id, err)
	}
	return fmt.Errorf("invalid_request: manage_worktree %s: %w", op, err)
}

type delegateLaneAdmission struct {
	id        string
	state     delegateWorktreeSnapshot
	lanePath  string
	metaDir   string
	record    worktree.Sidecar
	recordErr error
}

func (s *Session) worktreeDispose(ctx context.Context, id string, opts worktree.DisposeOptions) (WorktreeDisposeResult, error) {
	lane, release, err := s.acquireDelegateLaneOp("dispose", "disposing", id, nil)
	if err != nil {
		return WorktreeDisposeResult{}, err
	}
	defer release()
	return s.disposeDelegateLane(ctx, lane, opts)
}

func (s *Session) worktreeUnlock(ctx context.Context, id string) (WorktreeUnlockResult, error) {
	lane, release, err := s.acquireDelegateLaneOp("unlock", "unlocking", id, errWorktreeLaneBusy)
	if err != nil {
		return WorktreeUnlockResult{}, err
	}
	defer release()
	return s.unlockDelegateLane(ctx, lane)
}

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
		if fenced {
			s.delegateController.endSubtreeLaneHandoff(id)
		}
		s.endDispose()
	}()
	if s.delegateController == nil {
		return delegateLaneAdmission{}, nil, fmt.Errorf("manage_worktree %s: stable delegate controller is unavailable", op)
	}
	if s.delegateController.beginSubtreeLaneHandoff(id) != laneHandoffAcquired {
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
	metaDir, record, recordErr := worktree.LaneRecord(s.currentStateDir(), id, lanePath)
	return delegateLaneAdmission{id: id, state: state, lanePath: lanePath, metaDir: metaDir, record: record, recordErr: recordErr},
		func() {
			s.delegateController.endSubtreeLaneHandoff(id)
			s.endDispose()
		}, nil
}

func (s *Session) disposeDelegateLane(ctx context.Context, lane delegateLaneAdmission, opts worktree.DisposeOptions) (WorktreeDisposeResult, error) {
	id, state, lanePath, metaDir := lane.id, lane.state, lane.lanePath, lane.metaDir
	resumabilityClosed := !state.resumable
	alreadyDisposed := resumabilityClosed && state.notResumableReason == stableWorktreeDisposalReason
	sc, scErr := lane.record, lane.recordErr
	if scErr != nil && resumabilityClosed {
		if worktree.CheckoutPresent(lanePath) {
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
	laneDirPresent := worktree.CheckoutPresent(lanePath)
	if err := requireRemovableLane(run, removalControl, lanePath); err != nil {
		return WorktreeDisposeResult{}, fmt.Errorf("manage_worktree dispose: %s: %w", id, err)
	}
	if !laneDirPresent && !opts.ForceDirty {
		if err := worktree.LaneOutOfReach(sc, lanePath); err != nil {
			return WorktreeDisposeResult{}, fmt.Errorf("manage_worktree dispose: %s: %w (pass force_dirty to dispose of it anyway)", id, err)
		}
	}
	if err := worktree.RequireLaneNotMoved(run, sc, lanePath); err != nil {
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
	porcelain, lockErr := worktree.ReadPorcelain(run)
	if lockErr != nil {
		return WorktreeDisposeResult{}, fmt.Errorf("manage_worktree dispose: %s lock state could not be verified: %w", id, lockErr)
	}
	entry, _ := worktree.EntryAt(porcelain, lanePath)
	st := entry.LockState(s.id, id)
	if worktree.Decide(worktree.EvDisposeUnchanged, st) == worktree.ActRefuse && (laneDirPresent || !opts.KeepBranch) {
		return WorktreeDisposeResult{}, fmt.Errorf("manage_worktree dispose: %s is locked by another owner; not the disposer's lane to reclaim", id)
	}
	var err error
	if laneDirPresent {
		err = opts.CheckCheckout(laneRun, id, lanePath, sc)
	} else if !alreadyDisposedHalfRemoved {
		err = opts.CheckRemainingBranch(run, id, sc)
	}
	warning := ""
	if err == nil && (!laneDirPresent || opts.Force || opts.KeepBranch) {
		warning, err = worktree.CheckRecordOnlyCommits(run, "dispose", porcelain, lanePath, opts.Force)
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
		laneGone := isolationLane{delegateID: id, path: lanePath, branch: sc.BranchOrName(), keepBranch: opts.KeepBranch}
		if opts.KeepBranch && !sc.WorktreeRemoved {
			result, err := s.keepHalfRemovedBranch(run, removalControl, laneGone, metaDir)
			scratchWarn := ""
			if err == nil {
				var subSess *Session
				if sub != nil {
					subSess = sub.sess
				} else {
					subSess = state.runtime
				}
				scratchWarn = s.disposeOwnedChildScratch(state.descriptor.ChildSessionID, subSess)
			}
			result.AlreadyDisposed = true
			result.Warning = strings.TrimSpace(warning + " " + scratchWarn)
			return result, err
		}
		if err := s.releaseDeadLaneRecord(run, removalControl, laneGone); err != nil {
			return WorktreeDisposeResult{}, fmt.Errorf("manage_worktree dispose: %s: %w", id, err)
		}
		result := s.disposeAlreadyDisposedRemnants(run, id, lanePath, metaDir, sc)
		var subSess *Session
		if sub != nil {
			subSess = sub.sess
		} else {
			subSess = state.runtime
		}
		scratchWarn := s.disposeOwnedChildScratch(state.descriptor.ChildSessionID, subSess)
		result.Warning = strings.TrimSpace(warning + " " + scratchWarn)
		return result, nil
	}
	gateConsumed = true
	result, err := s.disposeStableExecute(budgetCtx, laneRun, removalControl, state, lanePath, metaDir, sc.BranchOrName(), sub, laneDirPresent, st, opts, alreadyDisposed)
	if err == nil && !worktree.CheckoutPresent(lanePath) {
		result.Warning = strings.TrimSpace(result.Warning + " " + warning)
	}
	return result, err
}

func (s *Session) disposeStableExecute(ctx context.Context, run worktree.GitRunner, control *execenv.LocalExecutionEnvironment, state delegateWorktreeSnapshot, lanePath, metaDir, branch string, sub *subagent, lanePresent bool, st worktree.LockState, opts worktree.DisposeOptions, alreadyClosed bool) (WorktreeDisposeResult, error) {
	id := state.delegateID
	if sub != nil && sub.sess != nil {
		teardownChildSession(ctx, sub.sess)
		s.subagents.removeSession(state.descriptor.ChildSessionID, sub.sess)
	}
	runtime := state.runtime
	if runtime == nil && sub != nil {
		runtime = sub.sess
	}
	s.delegateController.detachReleasedLaneRuntime(id, runtime)
	s.publishReleasedWatchActivity(runtime)
	lane := isolationLane{delegateID: id, path: lanePath, branch: branch, keepBranch: opts.KeepBranch}
	if branch == "" {
		s.emit(events.WarningData{Message: fmt.Sprintf("delegate lane %s reached disposal without a resolved branch; left untouched", id)})
		return WorktreeDisposeResult{}, fmt.Errorf("manage_worktree dispose: %s resumability is closed but its branch was never resolved; residue retained at %s; left for sweep", id, lanePath)
	}
	if !lanePresent && opts.KeepBranch {
		result, err := s.keepHalfRemovedBranch(run, control, lane, metaDir)
		if err == nil {
			result.Warning = strings.TrimSpace(result.Warning + " " + s.disposeOwnedChildScratch(state.descriptor.ChildSessionID, runtime))
		}
		result.AlreadyDisposed = alreadyClosed
		return result, err
	}
	outcome, note := s.disposeUnchangedLaneMechanics(run, control, st, lane, metaDir, downgradeUnlockKeep, opts.ForceDirty)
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
		scratchWarn := s.disposeOwnedChildScratch(state.descriptor.ChildSessionID, runtime)
		branchFate := "deleted"
		if opts.KeepBranch {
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
			BranchKept:      opts.KeepBranch,
			AlreadyDisposed: alreadyClosed,
			Message:         message,
			Warning:         strings.TrimSpace(note + " " + scratchWarn),
		}, nil
	}
}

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

func (s *Session) releaseDeadLaneRecord(run worktree.GitRunner, control *execenv.LocalExecutionEnvironment, lane isolationLane) error {
	porcelain, err := worktree.ReadPorcelain(run)
	if err != nil {
		return fmt.Errorf("listing worktrees: %w", err)
	}
	entry, ok := worktree.EntryAt(porcelain, lane.path)
	if !ok {
		return nil
	}
	if entry.Locked {
		if worktree.Decide(worktree.EvDisposeUnchanged, entry.LockState(s.id, lane.delegateID)) != worktree.ActUnlock {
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

func (s *Session) disposeAlreadyDisposedRemnants(run worktree.GitRunner, id, lanePath, metaDir string, sc worktree.Sidecar) WorktreeDisposeResult {
	branch := sc.BranchOrName()
	if sc.WorktreeRemoved {
		return WorktreeDisposeResult{DelegateID: id, LanePath: lanePath, Branch: branch, BranchKept: true, AlreadyDisposed: true,
			Message: fmt.Sprintf("Delegate %s was already disposed; its branch %s is kept.", id, branch)}
	}
	branchDeleted := false
	if tipOut, tErr := run("rev-parse", "refs/heads/"+branch); tErr == nil {
		tip := strings.TrimSpace(tipOut)
		if disposable, _, dErr := worktree.Explicit.CheckTip(run, tip, sc); dErr == nil && disposable {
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
	return WorktreeDisposeResult{DelegateID: id, LanePath: lanePath, Branch: branch, AlreadyDisposed: true, Message: msg}
}

func disposeAlreadyDisposedGone(id, lanePath string, scErr error) WorktreeDisposeResult {
	msg := fmt.Sprintf("Delegate %s was already disposed; its lane and sidecar are already gone.", id)
	if !os.IsNotExist(scErr) {
		msg = fmt.Sprintf("Delegate %s was already disposed; its sidecar could not be read (%v), but the durable disposed mark is authoritative and its lane is gone.", id, scErr)
	}
	return WorktreeDisposeResult{DelegateID: id, LanePath: lanePath, Branch: id, AlreadyDisposed: true, Message: msg}
}

func (s *Session) delegateDisposeControlEnv(originalRoot string) (*execenv.LocalExecutionEnvironment, error) {
	return s.delegateLaneControlEnv(originalRoot)
}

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

func (s *Session) delegateLaneProvenanceConflict(lanePath, originalRoot string) (string, bool) {
	local, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		return "", false
	}
	laneMain := worktree.ResolveLaneMainRoot(local, lanePath)
	if laneMain == "" || filepath.Clean(laneMain) == filepath.Clean(originalRoot) {
		return "", false
	}
	return laneMain, true
}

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

func (jm *jobManager) watchesTargeting(id, receiverSessionID string) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for cfg := range jm.watches.Values() {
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
	for cfg := range jm.watches.Detached() {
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

func (s *Session) unlockDelegateLane(ctx context.Context, lane delegateLaneAdmission) (WorktreeUnlockResult, error) {
	id, state, lanePath, metaDir := lane.id, lane.state, lane.lanePath, lane.metaDir
	if !worktree.CheckoutPresent(lanePath) {
		return WorktreeUnlockResult{}, fmt.Errorf("manage_worktree unlock: %s lane at %s is not present", id, lanePath)
	}
	sc, scErr := lane.record, lane.recordErr
	if scErr != nil {
		return WorktreeUnlockResult{}, fmt.Errorf("manage_worktree unlock: %s sidecar unreadable; cannot resolve its git control environment: %w", id, scErr)
	}
	originalRoot := strings.TrimSpace(sc.OriginalRoot)
	if originalRoot == "" {
		return WorktreeUnlockResult{}, fmt.Errorf("manage_worktree unlock: %s sidecar has no original_root; cannot resolve its git control environment", id)
	}
	if laneMain, conflict := s.delegateLaneProvenanceConflict(lanePath, originalRoot); conflict {
		return WorktreeUnlockResult{}, fmt.Errorf("manage_worktree unlock: %s lane at %s resolves to main root %s but its sidecar records %s; refusing on a provenance mismatch", id, lanePath, laneMain, originalRoot)
	}
	controlEnv, envErr := s.delegateLaneControlEnv(originalRoot)
	if envErr != nil {
		return WorktreeUnlockResult{}, fmt.Errorf("manage_worktree unlock: %s: %w", id, envErr)
	}
	defer endEnvironmentScratch(controlEnv)
	budgetCtx, cancelBudget := ensureCloseBudget(ctx)
	defer cancelBudget()
	run := s.newWorktreeGitRunner(budgetCtx, controlEnv)
	sub, liveErr := s.delegateLaneLiveWork("unlock", "unlocking", id, state, lanePath, true)
	if liveErr != nil {
		return WorktreeUnlockResult{}, liveErr
	}
	if s.delegateController.delegateHasResidentDescendants(id) {
		return WorktreeUnlockResult{}, fmt.Errorf("manage_worktree unlock: %s still has resident descendant delegates; close or dispose them before unlocking its lane", id)
	}
	if sub != nil {
		if !sub.trySetDisposeGate() {
			return WorktreeUnlockResult{}, fmt.Errorf("manage_worktree unlock: %s became active while unlocking; retry once it is idle: %w", id, errWorktreeLaneBusy)
		}
		defer sub.clearDisposeGate()
		var err error
		state, err = s.delegateController.stableWorktreeSnapshotForOwner(s, id)
		if err != nil {
			return WorktreeUnlockResult{}, worktreeDelegateOwnerError("unlock", id, err)
		}
		rechecked, liveErr := s.delegateLaneLiveWork("unlock", "unlocking", id, state, lanePath, true)
		if liveErr != nil {
			return WorktreeUnlockResult{}, liveErr
		}
		sub = rechecked
	}
	entry, lockErr := worktree.ReadEntry(run, lanePath)
	if lockErr != nil {
		return WorktreeUnlockResult{}, fmt.Errorf("manage_worktree unlock: %s lock state could not be verified: %w", id, lockErr)
	}
	if !entry.Locked {
		return WorktreeUnlockResult{}, fmt.Errorf("manage_worktree unlock: %s lane at %s is not locked with its own evener:dlg: marker (unlocked); refusing: %w", id, lanePath, errWorktreeLaneLockNotOwned)
	}
	reason := entry.LockReason
	if worktree.Decide(worktree.EvUnlockDelegate, entry.LockState(s.id, id)) != worktree.ActUnlock {
		return WorktreeUnlockResult{}, fmt.Errorf("manage_worktree unlock: %s lane at %s is not locked with its own evener:dlg: marker (%s); refusing: %w", id, lanePath, reason, errWorktreeLaneLockNotOwned)
	}
	if marker, markerOK := worktree.ParseMarker(reason); !markerOK || marker.SessionID != s.id {
		return WorktreeUnlockResult{}, fmt.Errorf("manage_worktree unlock: %s lane at %s is locked with %s, whose recorded owner is not this parent; refusing: %w", id, lanePath, reason, errWorktreeLaneLockNotOwned)
	}
	if err := s.updateWorktreeSidecar(metaDir, id, func(*worktree.Sidecar) {}); err != nil {
		return WorktreeUnlockResult{}, fmt.Errorf("manage_worktree unlock: refreshing %s's sidecar before releasing its lane: %w", id, err)
	}
	evicted := false
	if sub != nil && sub.sess != nil {
		released := sub.sess
		if relErr := released.releaseChildRuntimeForRetirement(ctx); relErr != nil && !errors.Is(relErr, errRetirementTeardownSpent) {
			return WorktreeUnlockResult{}, fmt.Errorf("manage_worktree unlock: releasing delegate %s's resident runtime failed; the lane lock is still held and the child retained: %w", id, errors.Join(errWorktreeRuntimeRelease, relErr))
		}
		s.subagents.removeSession(state.descriptor.ChildSessionID, released)
		s.delegateController.detachReleasedLaneRuntime(id, released)
		s.publishReleasedWatchActivity(released)
		evicted = true
	}
	if _, err := run("worktree", "unlock", lanePath); err != nil {
		suffix := ""
		if evicted {
			suffix = " (the resident runtime was already released; its resumability and worktree are untouched, and the lane remains locked)"
		}
		return WorktreeUnlockResult{}, fmt.Errorf("manage_worktree unlock: releasing the lock on %s: %w%s", lanePath, err, suffix)
	}
	return WorktreeUnlockResult{
		DelegateID: id,
		LanePath:   lanePath,
		Branch:     sc.BranchOrName(),
		Message: fmt.Sprintf(
			"Released delegate %s's isolation lane lock at %s without retiring it; the delegate's resumability, worktree, branch and uncommitted work are untouched. The lane is now switchable like any managed worktree, and a later send re-locks it.",
			id, lanePath),
	}, nil
}

func (s *Session) disposeDelegateLanesAtClose(ctx context.Context) {
	if s.delegateController == nil {
		return
	}
	local, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		return
	}
	delegates := s.delegateController.ownedStableWorktreeSnapshots(s)
	if len(delegates) == 0 {
		return
	}
	budgetCtx, cancel := ensureCloseBudget(ctx)
	defer cancel()
	var kept, tail []string
	for _, delegate := range delegates {
		lane := isolationLane{delegateID: delegate.delegateID, path: delegate.descriptor.WorkingDir}
		if budgetCtx.Err() != nil {
			if note := s.touchUnlockLaneTail(local, lane); note != "" {
				tail = append(tail, note)
			}
			continue
		}
		note, wasKept := s.disposeOneDelegateLane(budgetCtx, local, delegate)
		if budgetCtx.Err() != nil {
			if tailNote := s.touchUnlockLaneTail(local, lane); tailNote != "" {
				tail = append(tail, tailNote)
			}
			continue
		}
		if wasKept {
			kept = append(kept, note)
		}
	}
	if len(kept) > 0 {
		s.emit(events.WarningData{
			Message: "kept " + strconv.Itoa(len(kept)) + " isolation worktree lane(s) not collected automatically (unmerged or squash-merged), dirty, or unverifiable at session close: " + strings.Join(kept, "; "),
		})
	}
	if len(tail) > 0 {
		s.emit(events.WarningData{
			Message: "close budget exhausted; " + strconv.Itoa(len(tail)) + " isolation worktree lane(s) touched+unlocked without disposal (evaluation skipped, left resumable for sweep): " + strings.Join(tail, "; "),
		})
		if len(tail) > laneTailWarnThreshold {
			s.emit(events.WarningData{
				Message: "delegate lane close tail of " + strconv.Itoa(len(tail)) + " lane(s) exceeded threshold " + strconv.Itoa(laneTailWarnThreshold) + ": this session leaked more isolation lanes than a bounded close pass can collect",
			})
		}
	}
}

func (s *Session) disposeOneDelegateLane(ctx context.Context, local *execenv.LocalExecutionEnvironment, delegate delegateWorktreeSnapshot) (note string, kept bool) {
	lane := isolationLane{delegateID: delegate.delegateID, path: delegate.descriptor.WorkingDir}
	lanePath := filepath.Clean(lane.path)
	if lanePath == "" || lanePath == "." {
		return "", false
	}
	switch s.delegateController.beginSubtreeLaneHandoff(lane.delegateID) {
	case laneHandoffAcquired:
		defer s.delegateController.endSubtreeLaneHandoff(lane.delegateID)
	case laneHandoffAlreadyCovered:
	default:
		return lane.delegateID + " at " + lanePath + " (descendant admission in flight; retained)", true
	}
	if _, err := os.Stat(filepath.Join(lanePath, ".git")); err != nil {
		return "", false
	}
	controlEnv, _, done, ok := worktree.LaneControlEnv(local, s.currentStateDir(), lanePath)
	if !ok {
		return "", false
	}
	defer done()
	run := s.newWorktreeGitRunner(ctx, controlEnv)
	metaDir, sc, scErr := worktree.LaneRecord(s.currentStateDir(), lane.delegateID, lanePath)
	if scErr != nil {
		return "", false
	}
	lane.branch = sc.BranchOrName()
	entry, lockErr := worktree.ReadEntry(run, lanePath)
	if lockErr != nil {
		return "", false
	}
	st := entry.LockState(s.id, lane.delegateID)
	laneRun, doneRead := s.worktreeLaneReadRunner(ctx, run, controlEnv, metaDir, lanePath, sc)
	defer doneRead()
	collectible, _, evalErr := worktree.Automatic.CheckLane(laneRun, laneRun, lanePath, sc)
	if evalErr != nil || !collectible {
		if !s.unlockLaneIfOwn(run, worktree.EvDisposeChanged, st, lanePath, metaDir, lane.delegateID) {
			return "", false
		}
		if evalErr != nil {
			return lane.delegateID + " at " + lanePath + " (state unverifiable)", true
		}
		dirty := "dirty unknown"
		if clean, _, cleanErr := worktree.CleanTree(laneRun, lanePath); cleanErr == nil {
			dirty = fmt.Sprintf("dirty=%t", !clean)
		}
		ahead := "ahead unknown"
		if count, _, ok := worktree.AheadCount(laneRun, lanePath, sc.BaseSHA, lane.branch); ok {
			ahead = fmt.Sprintf("%d ahead", count)
		}
		return fmt.Sprintf("%s at %s (branch %s, %s, %s)", lane.delegateID, lanePath, lane.branch, ahead, dirty), true
	}
	removalControl, doneRemoval := s.worktreeRemovalControl(controlEnv, metaDir, lanePath, sc)
	defer doneRemoval()
	if err := requireRemovableLane(run, removalControl, lanePath); err != nil {
		if !s.unlockLaneIfOwn(run, worktree.EvDisposeChanged, st, lanePath, metaDir, lane.delegateID) {
			return "", false
		}
		return lane.delegateID + " at " + lanePath + " (" + err.Error() + ")", true
	}
	closedState, _, plans, closeErr := s.delegateController.closeStableWorktreeResumability(s, lane.delegateID, stableWorktreeDisposalReason, true)
	if closeErr != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("delegate lane resumability closure failed for %s: %v", lane.delegateID, closeErr)})
		return lane.delegateID + " at " + lanePath + " (resumability closure failed; retained intact)", true
	}
	s.delegateController.emitDelegateUpdates(plans)
	runtime := closedState.runtime
	if runtime == nil {
		runtime = delegate.runtime
	}
	outcome, cleanupNote := s.disposeUnchangedLaneMechanics(laneRun, removalControl, st, lane, metaDir, downgradeUnlockKeep, false)
	if outcome == laneKept {
		return cleanupNote + " (resumability closed; retained residue)", true
	}
	if outcome == laneDeclined {
		if cleanupNote != "" {
			return lane.delegateID + " at " + lanePath + " (resumability closed; retained residue: " + cleanupNote + ")", true
		}
		return lane.delegateID + " at " + lanePath + " (resumability closed; retained residue because the cleanup lock could not be released or ownership changed)", true
	}
	scratchWarn := s.disposeOwnedChildScratch(closedState.descriptor.ChildSessionID, runtime)
	cleanupNote = strings.TrimSpace(cleanupNote + " " + scratchWarn)
	if cleanupNote != "" {
		s.emit(events.WarningData{Message: cleanupNote})
	}
	return "", false
}

func (s *Session) touchUnlockLaneTail(local *execenv.LocalExecutionEnvironment, lane isolationLane) string {
	lanePath := filepath.Clean(lane.path)
	if s.delegateController != nil {
		switch s.delegateController.beginSubtreeLaneHandoff(lane.delegateID) {
		case laneHandoffAcquired:
			defer s.delegateController.endSubtreeLaneHandoff(lane.delegateID)
		case laneHandoffAlreadyCovered:
		default:
			return lane.delegateID + " at " + lanePath + " (descendant admission in flight; lock retained)"
		}
	}
	if _, err := os.Stat(filepath.Join(lanePath, ".git")); err != nil {
		return ""
	}
	controlEnv, _, done, ok := worktree.LaneControlEnv(local, s.currentStateDir(), lanePath)
	if !ok {
		return ""
	}
	defer done()
	run := s.newWorktreeGitRunner(context.Background(), controlEnv)
	metaDir, _, err := worktree.LaneRecord(s.currentStateDir(), lane.delegateID, lanePath)
	if err != nil {
		return ""
	}
	entry, lsErr := worktree.ReadEntry(run, lanePath)
	if lsErr != nil {
		touchSidecar(metaDir, lane.delegateID)
		return lane.delegateID + " at " + lanePath + " (lock state unverifiable)"
	}
	st := entry.LockState(s.id, lane.delegateID)
	s.unlockLaneIfOwn(run, worktree.EvDisposeChanged, st, lanePath, metaDir, lane.delegateID)
	return lane.delegateID + " at " + lanePath
}

func touchSidecar(metaDir, delegateID string) {
	worktree.TouchSidecar(metaDir, delegateID)
}

func (s *Session) disposeUnchangedLaneMechanics(run worktree.GitRunner, control *execenv.LocalExecutionEnvironment, st worktree.LockState, lane isolationLane, metaDir string, downgrade downgradePolicy, forceRemove bool) (outcome laneDisposalOutcome, note string) {
	if lane.branch == "" {
		s.emit(events.WarningData{Message: fmt.Sprintf("delegate lane %s reached disposal without a resolved branch; left untouched", lane.delegateID)})
		return laneDeclined, "its branch was never resolved"
	}
	lanePath := filepath.Clean(lane.path)
	switch worktree.Decide(worktree.EvDisposeUnchanged, st) {
	case worktree.ActUnlock:
		touchSidecar(metaDir, lane.delegateID)
		if _, err := run("worktree", "unlock", lanePath); err != nil {
			return laneDeclined, ""
		}
	case worktree.ActNone:
	default:
		return laneDeclined, ""
	}
	if s.worktree.Seams.DisposeBeforeRemove != nil {
		s.worktree.Seams.DisposeBeforeRemove(lanePath)
	}
	warning, err := removeLane(run, control, lanePath, forceRemove)
	if err != nil {
		switch downgrade {
		case downgradeRelockKeep:
			marker := worktree.FormatDelegateMarker(lane.delegateID, s.id)
			if _, lockErr := run("worktree", "lock", "--reason", marker, lanePath); lockErr != nil {
				s.emit(events.WarningData{Message: fmt.Sprintf("delegate lane %s kept after eviction but its lock could not be re-acquired at %s: %v", lane.delegateID, lanePath, lockErr)})
			}
			return laneKept, fmt.Sprintf("%s at %s (not removed: %v; re-locked)", lane.delegateID, lanePath, err)
		default:
			return laneKept, fmt.Sprintf("%s at %s (not removed: %v; kept unlocked)", lane.delegateID, lanePath, err)
		}
	}
	if lane.keepBranch {
		s.recordKeptLaneBranch(run, lane, metaDir)
		return laneDisposed, warning
	}
	if _, err := run("branch", "-D", lane.branch); err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("delegate lane branch delete failed for %s: %v", lane.delegateID, err)})
	}
	_ = worktree.DeleteSidecar(metaDir, lane.delegateID)
	return laneDisposed, warning
}

func (s *Session) recordKeptLaneBranch(run worktree.GitRunner, lane isolationLane, metaDir string) {
	if err := s.recordRemovedLane(run, metaDir, lane.delegateID, lane.branch, false); err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("delegate lane %s removal record: %v", lane.delegateID, err)})
	}
}

func (s *Session) unlockLaneIfOwn(run worktree.GitRunner, ev worktree.LockEvent, st worktree.LockState, lanePath, metaDir, delegateID string) bool {
	switch worktree.Decide(ev, st) {
	case worktree.ActUnlock:
		touchSidecar(metaDir, delegateID)
		if _, err := run("worktree", "unlock", lanePath); err != nil {
			return false
		}
		return true
	case worktree.ActNone:
		touchSidecar(metaDir, delegateID)
		return true
	default:
		return false
	}
}

func (s *Session) inspectDelegateLaneLock(local *execenv.LocalExecutionEnvironment, lane isolationLane) (delegateLaneLockPlan, error) {
	return s.worktreeRuntime().InspectDelegateLaneLock(local, lane.toWorktree())
}

func (s *Session) lockDelegateLane(local *execenv.LocalExecutionEnvironment, lane isolationLane) error {
	return s.worktreeRuntime().LockDelegateLane(local, lane.toWorktree())
}

func (s *Session) resumeReLockOwnLanes() {
	work, admitted := s.beginEnvWork("resume-lane-relock")
	if !admitted {
		return
	}
	defer s.endEnvWork(work)
	local, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		return
	}
	lanes := s.undisposedOwnedLanes()
	if len(lanes) == 0 {
		return
	}
	var pending []isolationLane
	for _, lane := range lanes {
		if s.reLockOwnLane(local, lane) == reLockFailed {
			s.emit(events.WarningData{
				Message: fmt.Sprintf("delegate lane %s at %s could not be re-locked on resume; it stays exposed to automatic residue collection until a retry succeeds", lane.delegateID, lane.path),
			})
			pending = append(pending, lane)
		}
	}
	if len(pending) == 0 {
		return
	}
	s.mu.Lock()
	s.pendingReLock = pending
	s.mu.Unlock()
	if s.isSubagentSession() {
		s.armLaneReLockRetryTimer()
	}
}

func (s *Session) undisposedOwnedLanes() []isolationLane {
	if s == nil || s.delegateController == nil {
		return nil
	}
	var lanes []isolationLane
	for _, delegate := range s.delegateController.ownedStableWorktreeSnapshots(s) {
		if !delegate.resumable || delegate.descriptor.WorkingDir == "" {
			continue
		}
		lanes = append(lanes, isolationLane{delegateID: delegate.delegateID, path: delegate.descriptor.WorkingDir, markerSessionID: s.id})
	}
	return lanes
}

func (s *Session) reLockOwnLane(local *execenv.LocalExecutionEnvironment, lane isolationLane) reLockOutcome {
	return s.worktreeRuntime().ReLockOwnLane(local, lane.toWorktree())
}

func (s *Session) reviveRevalidateDelegateLane(local *execenv.LocalExecutionEnvironment, lane isolationLane) error {
	return s.worktreeRuntime().ReviveRevalidateDelegateLane(local, lane.toWorktree())
}

func (s *Session) validateDrivenDelegateLane(sub *subagent) bool {
	if s == nil || sub == nil || sub.sess == nil || s.delegateController == nil {
		return true
	}
	delegateID := sub.sess.owningDelegateID
	if delegateID == "" {
		return true
	}
	if err := s.revalidateLaneForLaunch(delegateID); err != nil {
		s.emit(events.WarningData{
			Message: fmt.Sprintf("delegate %s's lane failed revalidation before a notification turn: %v", delegateID, err),
		})
		return false
	}
	return true
}

func (s *Session) revalidateLaneForLaunch(delegateID string) error {
	if s == nil || s.delegateController == nil || delegateID == "" {
		return nil
	}
	local, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		return nil
	}
	lane, ok := s.delegateController.isolatedLaneForDelegate(delegateID)
	if !ok {
		return nil
	}
	s.delegateController.refreshLaneParentActivityEvidence(delegateID)
	return s.reviveRevalidateDelegateLane(local, lane)
}

const activityEvidenceRefreshFloor = time.Minute

var minOrphanedDelegateDays = (activityEvidenceRefreshFloor + 2*delegateActivityPublishInterval).Hours() / 24

func (s *Session) refreshActivityEvidence(sessionID string) {
	if s == nil || sessionID == "" {
		return
	}
	path := schema.SessionTranscriptPath(s.stateDir, sessionID)
	now := s.sclock().Now()
	if info, err := os.Stat(path); err == nil && now.Sub(info.ModTime()) < activityEvidenceRefreshFloor {
		return
	}
	_ = os.Chtimes(path, now, now)
}

func (s *Session) startLaneEvidenceTicker(ctx context.Context) (stop func()) {
	if s == nil || s.owningDelegateID == "" || s.delegateController == nil {
		return func() {}
	}
	tickerCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := s.sclock().NewTicker(delegateActivityPublishInterval)
		defer ticker.Stop()
		for {
			select {
			case <-tickerCtx.Done():
				return
			case <-ticker.C():
				s.delegateController.refreshLaneParentActivityEvidence(s.owningDelegateID)
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func (s *Session) managedJobStarted() {
	if s == nil || s.owningDelegateID == "" || s.delegateController == nil {
		return
	}
	s.laneEvidenceMu.Lock()
	s.laneEvidenceJobs++
	if s.laneEvidenceJobs == 1 {
		s.laneEvidenceStop = s.startLaneEvidenceTicker(s.sessionCtx)
	}
	s.laneEvidenceMu.Unlock()
}

func (s *Session) managedJobFinished() {
	if s == nil {
		return
	}
	s.laneEvidenceMu.Lock()
	if s.laneEvidenceJobs > 0 {
		s.laneEvidenceJobs--
	}
	if s.laneEvidenceJobs == 0 && s.laneEvidenceStop != nil {
		stop := s.laneEvidenceStop
		s.laneEvidenceStop = nil
		stop()
	}
	s.laneEvidenceMu.Unlock()
	s.publishHoldAfterJobLeftRunning()
}

func (s *Session) publishHoldAfterJobLeftRunning() {
	if s == nil || s.delegateController == nil || s.owningDelegateID == "" {
		return
	}
	s.delegateController.publishDelegateHold(s.ID(), s.owningDelegateID)
}

func (s *Session) retryPendingReLocks() {
	s.mu.Lock()
	pending := s.pendingReLock
	s.pendingReLock = nil
	s.mu.Unlock()
	if len(pending) == 0 {
		return
	}
	local, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		return
	}
	for _, lane := range pending {
		if s.reLockOwnLane(local, lane) == reLockFailed {
			s.emit(events.WarningData{
				Message: fmt.Sprintf("delegate lane %s at %s could not be re-locked on retry; it remains exposed to automatic residue collection", lane.delegateID, lane.path),
			})
		}
	}
}

func (s *Session) armLaneReLockRetryTimer() {
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return
	}
	s.laneReLockRetryTimer = s.sclock().AfterFunc(laneSweepDelay, s.fireLaneReLockRetry)
	s.mu.Unlock()
}

func (s *Session) fireLaneReLockRetry() {
	work, ok := s.beginEnvWork("lane-relock-retry")
	if !ok {
		s.armLaneReLockRetryTimer()
		return
	}
	defer s.endEnvWork(work)
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return
	}
	s.sweepWG.Add(1)
	s.mu.Unlock()
	defer s.sweepWG.Done()
	s.retryPendingReLocks()
}

func (s *Session) stopLaneReLockRetryTimer() {
	s.mu.Lock()
	t := s.laneReLockRetryTimer
	s.laneReLockRetryTimer = nil
	s.mu.Unlock()
	if t != nil {
		t.Stop()
	}
}

func (s *Session) armLaneResidueSweepTimer() {
	if s.isSubagentSession() {
		return
	}
	if _, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment); !ok {
		return
	}
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return
	}
	s.laneSweepTimer = s.sclock().AfterFunc(laneSweepDelay, s.fireOpenLaneResidueSweep)
	s.mu.Unlock()
}

func (s *Session) fireOpenLaneResidueSweep() {
	work, ok := s.beginEnvWork("lane-residue-sweep")
	if !ok {
		s.armLaneResidueSweepTimer()
		return
	}
	defer s.endEnvWork(work)
	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		return
	}
	s.sweepWG.Add(1)
	s.mu.Unlock()
	defer s.sweepWG.Done()
	s.retryPendingReLocks()
	s.runLaneResidueSweep(context.Background())
}

func (s *Session) stopLaneResidueSweepTimer() {
	s.mu.Lock()
	t := s.laneSweepTimer
	s.laneSweepTimer = nil
	s.mu.Unlock()
	if t != nil {
		t.Stop()
	}
}

func (s *Session) disposeLaneResidueAtClose(ctx context.Context) {
	if s.isSubagentSession() {
		return
	}
	if _, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment); !ok {
		return
	}
	if s.runLaneResidueSweep(ctx) {
		s.emit(events.WarningData{
			Message: "close budget exhausted; delegate-lane residue sweep left remaining foreign lanes for the next open-pass sweep",
		})
	}
}

func (s *Session) runLaneResidueSweep(ctx context.Context) (budgetHit bool) {
	return s.worktreeRuntime().RunLaneResidueSweep(ctx, s.residueSweepPolicy(), s.worktree.Seams.BeforeStrandedMarkerRelease)
}

func (s *Session) residueSweepPolicy() laneSweepPolicy {
	owned := s.ownedDelegateIDSet()
	disposed := map[string]delegateWorktreeSnapshot{}
	return laneSweepPolicy{
		DelegateOnly: true,
		Grace:        laneGrace,
		AbortOnError: false,
		Collection:   worktree.Automatic,
		PrepareDispose: func(delegateID string) error {
			if owned[delegateID] {
				snap, err := s.prepareStableLaneDisposalSnapshot(delegateID)
				if err != nil {
					return err
				}
				disposed[delegateID] = snap
			}
			return nil
		},
		AfterDispose: func(delegateID string) {
			if snap, ok := disposed[delegateID]; ok {
				if warn := s.disposeOwnedChildScratch(snap.descriptor.ChildSessionID, snap.runtime); warn != "" {
					s.emit(events.WarningData{Message: warn})
				}
			}
		},
	}
}

func (s *Session) ownedDelegateIDSet() map[string]bool {
	owned := map[string]bool{}
	if s == nil || s.delegateController == nil {
		return owned
	}
	for _, delegate := range s.delegateController.ownedStableWorktreeSnapshots(s) {
		owned[delegate.delegateID] = true
	}
	return owned
}

func (s *Session) prepareStableLaneDisposal(delegateID string) error {
	_, err := s.prepareStableLaneDisposalSnapshot(delegateID)
	return err
}

func (s *Session) prepareStableLaneDisposalSnapshot(delegateID string) (delegateWorktreeSnapshot, error) {
	if s == nil || s.delegateController == nil {
		return delegateWorktreeSnapshot{}, errors.New("stable delegate controller unavailable")
	}
	closedState, _, plans, err := s.delegateController.closeStableWorktreeResumability(s, delegateID, stableWorktreeDisposalReason, true)
	if err != nil {
		return delegateWorktreeSnapshot{}, err
	}
	s.delegateController.emitDelegateUpdates(plans)
	return closedState, nil
}
