package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

// WorktreeLane is the occupied managed or path-entered worktree a replacement
// session inherits from its predecessor.
type WorktreeLane = worktree.Lane

// WorktreeResult is what a successful manage_worktree create returns.
type WorktreeResult = worktree.CreateResult

// WorktreeSwitchResult is what a successful manage_worktree switch returns.
type WorktreeSwitchResult = worktree.SwitchResult

// WorktreeExitResult is what a successful manage_worktree exit returns.
type WorktreeExitResult = worktree.ExitResult

// WorktreeRemoveResult is what a successful manage_worktree remove returns.
type WorktreeRemoveResult = worktree.RemoveResult

// WorktreeAdoptResult is what a successful manage_worktree adopt returns.
type WorktreeAdoptResult = worktree.AdoptResult

// WorktreeListEntry is one worktree entry in a manage_worktree list result.
type WorktreeListEntry = worktree.ListEntry

// WorktreeListResult holds the paged results of a manage_worktree list operation.
type WorktreeListResult = worktree.ListResult

// WorktreeSweepEntry is one worktree or sidecar reported by manage_worktree sweep.
type WorktreeSweepEntry = worktree.SweepEntry

// WorktreeSweepResult is the outcome of a manage_worktree sweep operation.
type WorktreeSweepResult = worktree.SweepResult

// WorktreeDisposeResult is the structured outcome of a successful dispose operation.
type WorktreeDisposeResult = worktree.DisposeResult

// WorktreeUnlockResult is the structured outcome of a successful unlock operation.
type WorktreeUnlockResult = worktree.UnlockResult

type (
	worktreeState           = worktree.State
	worktreeAnchorGoneError = worktree.AnchorGoneError
	removeTarget            = worktree.RemoveTarget
	laneSweepPolicy         = worktree.SweepPolicy
)

// worktreeTestSeams provides per-session failure injection at filesystem and
// sandbox boundaries. Zero in production.
type worktreeTestSeams struct {
	useControlPolicy       func(*execenv.LocalExecutionEnvironment, string) error
	enterWorktree          func(string, bool) error
	enterWorktreeAfterSwap func()
	writeSidecar           func(string, string, worktree.Sidecar) error
	deleteSidecar          func(string, string) error
	updateSidecar          func(string, string, func(*worktree.Sidecar)) error
	beforeLaneLockRewrite  func(string)
	gitRunner              func(context.Context, execenv.ExecutionEnvironment) worktree.GitRunner
}

func (s worktreeTestSeams) toWorktree() worktree.TestSeams {
	return worktree.TestSeams{
		UseControlPolicy:       s.useControlPolicy,
		EnterWorktree:          s.enterWorktree,
		EnterWorktreeAfterSwap: s.enterWorktreeAfterSwap,
		WriteSidecar:           s.writeSidecar,
		DeleteSidecar:          s.deleteSidecar,
		UpdateSidecar:          s.updateSidecar,
		BeforeLaneLockRewrite:  s.beforeLaneLockRewrite,
		GitRunner:              s.gitRunner,
	}
}

// isolationLane names one stable worktree-isolated delegate lane.
type isolationLane struct {
	delegateID      string
	path            string
	branch          string
	keepBranch      bool
	markerSessionID string
}

func (l isolationLane) toWorktree() worktree.IsolationLane {
	return worktree.IsolationLane{
		DelegateID:      l.delegateID,
		Path:            l.path,
		Branch:          l.branch,
		KeepBranch:      l.keepBranch,
		MarkerSessionID: l.markerSessionID,
	}
}

const (
	stableWorktreeDisposalReason = worktree.StableWorktreeDisposalReason
	downgradeRelockKeep          = worktree.DowngradeRelockKeep
	downgradeUnlockKeep          = worktree.DowngradeUnlockKeep
	laneKept                     = worktree.LaneKept
	laneDeclined                 = worktree.LaneDeclined
	subagentRunningLabel         = " (subagent, running)"
	subagentRetainedIdleLabel    = " (subagent, retained — idle)"
	activityEvidenceRefreshFloor = time.Minute
	defaultLaneClosePassBudget   = 15 * time.Minute
)

var (
	errWorktreeLocalEnvRequired     = worktree.ErrLocalEnvRequired
	errWorktreeOpWhileClosing       = worktree.ErrOpWhileClosing
	errWorktreeOutsideManagedRoot   = worktree.ErrOutsideManagedRoot
	errWorktreeDetachedHead         = worktree.ErrDetachedHead
	errWorktreeBranchNameMismatch   = worktree.ErrBranchNameMismatch
	errWorktreeLockedByAnotherOwner = worktree.ErrLockedByAnotherOwner
	errWorktreeAlreadyManaged       = worktree.ErrAlreadyManaged
	// ErrWorktreeInvalidLimit is returned when manage_worktree list receives a limit <= 0.
	ErrWorktreeInvalidLimit = worktree.ErrInvalidLimit
	// ErrWorktreeInvalidOffset is returned when manage_worktree list receives a negative offset.
	ErrWorktreeInvalidOffset        = worktree.ErrInvalidOffset
	errDelegateLaneHeld             = worktree.ErrDelegateLaneHeld
	errWorktreeLaneBusy             = worktree.ErrLaneBusy
	errWorktreeLaneLockNotOwned     = worktree.ErrLaneLockNotOwned
	errWorktreeLaneRuntimeUntracked = worktree.ErrLaneRuntimeUntracked
	errWorktreeRuntimeRelease       = worktree.ErrRuntimeRelease
	errEmptyProjectIdentity         = errors.New("resolve managed worktree state: project identity is empty")
	minOrphanedDelegateDays         = (activityEvidenceRefreshFloor + 2*delegateActivityPublishInterval).Hours() / 24
)

// worktreeHost implements worktree.Host (7 lock-free methods).
type worktreeHost struct{ s *Session }

func (h worktreeHost) Snapshot() worktree.OccupancySnapshot {
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	local, _ := h.s.env.(*execenv.LocalExecutionEnvironment)
	return h.s.worktree.Snapshot(local, h.s.stateDir)
}

func (h worktreeHost) ApplyTransition(t worktree.Transition) error {
	return h.s.swapEnvAndRefresh(t.Next, func() {
		h.s.worktree.ApplyTransition(t)
	})
}

func (h worktreeHost) SetGitVersionOK() {
	h.s.mu.Lock()
	h.s.worktree.SetGitVersionOK(true)
	h.s.mu.Unlock()
}

func (h worktreeHost) LiveWorkUnder(path, ignoredDelegateID string) []string {
	return h.s.liveWorkUnderExceptIdleDelegate(path, ignoredDelegateID)
}

func (h worktreeHost) EmitWarning(message string) {
	h.s.emit(events.WarningData{Message: message})
}

func (h worktreeHost) CleanupContext() context.Context {
	return h.s.shutdown.current()
}

func (h worktreeHost) RunEnvWork(label string, fn func(relabel func(string))) {
	id, fenced := h.s.beginEnvWork(label)
	if fenced {
		defer h.s.endEnvWork(id)
		fn(func(next string) { h.s.relabelEnvWork(id, next) })
		return
	}
	fn(func(string) {})
}

func (s *Session) worktreeRuntime() worktree.Runtime {
	deps := worktree.Deps{
		SessionID:     s.id,
		WorktreeDir:   s.cfg.WorktreeDir,
		RendezvousDir: s.cfg.RendezvousDir,
		IsSubagent:    s.isSubagentSession(),
		Now:           func() time.Time { return s.sclock().Now() },
		RecordsRoot:   s.worktreeRecordsRootForProject,
		CleanupBudget: closePassBudget,
		EndScratch:    endEnvironmentScratch,
		Seams:         s.cfg.testOnly.worktree.toWorktree(),
	}
	return worktree.NewRuntime(deps, worktreeHost{s: s})
}

type worktreeGuard struct {
	beginOp     func(label string) (envWorkID, bool)
	endOp       func(envWorkID)
	disposeOnly func() bool
	dispatch    func(ctx context.Context, args map[string]any) (any, error)
}

func (s *Session) worktreeDisposeOnlySurface() bool {
	return s.worktreeDisposeOnly
}

func (s *Session) serveDisposeOnlyWorktreeTool() error {
	existing := s.reg.Get("manage_worktree")
	if existing == nil {
		return nil
	}
	s.worktreeDisposeOnly = true
	t := *existing
	t.Definition = tool.DefManageWorktreeDisposeOnly()
	t.Schema = nil
	t.Execute = nil
	if seam := s.cfg.testOnly.registerTool; seam != nil {
		return seam(s.reg, t)
	}
	return s.reg.Register(t)
}

func registerWorktreeTool(reg *tool.Registry, deps *toolDeps) error {
	return deps.register(reg, tool.RegisteredTool{
		Definition: tool.DefManageWorktree(),
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = env
			operation, _ := args["operation"].(string)
			if operation != "dispose" && deps.worktreeGuard.disposeOnly != nil && deps.worktreeGuard.disposeOnly() {
				return nil, worktree.DelegateDisposeOnlyRefusal(operation)
			}
			if deps.worktreeGuard.beginOp != nil {
				admission, ok := deps.worktreeGuard.beginOp(worktree.OpLabel(operation, args))
				if !ok {
					return nil, fmt.Errorf("manage_worktree %s: %w", operation, errWorktreeOpWhileClosing)
				}
				defer deps.worktreeGuard.endOp(admission)
			}
			return deps.worktreeGuard.dispatch(ctx, args)
		},
	})
}

func (s *Session) dispatchWorktreeTool(ctx context.Context, args map[string]any) (any, error) {
	return s.worktreeRuntime().Dispatch(
		ctx,
		args,
		minOrphanedDelegateDays,
		s.worktree.Seams.BeforeStrandedMarkerRelease,
		s.recordLandedWorktree,
		s.worktreeRemove,
		s.worktreeDispose,
		s.worktreeUnlock,
	)
}

func (s *Session) recordLandedWorktree(lane string) {
	s.mu.Lock()
	s.worktree.SetCurrent(lane, true)
	s.mu.Unlock()
}

func (s *Session) currentStateDir() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stateDir
}

func (s *Session) newWorktreeGitRunner(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
	return s.worktreeRuntime().NewGitRunner(ctx, env)
}

func (s *Session) worktreeAnchorGone() error {
	return s.worktreeRuntime().AnchorGone()
}

func (s *Session) worktreeRecordsRootForProject(stateDir string, project identifier.Project) (string, error) {
	if project.ID == "" || project.CanonicalPath == "" {
		return "", errEmptyProjectIdentity
	}
	if stateDir != "" {
		return filepath.Join(stateDir, "worktrees"), nil
	}
	projectDir, err := RuntimeDirForProjectWithStateHome(project, "")
	if err != nil {
		return "", err
	}
	return filepath.Join(projectDir, "worktrees"), nil
}

func (s *Session) enterWorktree(path string, managed bool) error {
	return s.worktreeRuntime().Enter(path, managed)
}

func (s *Session) adoptWorktreeLane(env execenv.ExecutionEnvironment, lane WorktreeLane) error {
	return s.worktreeRuntime().AdoptLane(env, lane, &s.worktree)
}

// WorktreeLane returns the lane this session occupies from live session state.
func (s *Session) WorktreeLane() WorktreeLane {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.worktree.Lane(s.env.WorkingDirectory())
}

// TransferWorktreeLaneTo rewrites this session's managed-lane occupancy marker
// to the replacement session.
func (s *Session) TransferWorktreeLaneTo(newSessionID string) (func(), error) {
	return s.worktreeRuntime().TransferLaneTo(newSessionID)
}

func (s *Session) exitWorktree() (string, bool, error) {
	return s.worktreeRuntime().Exit()
}

func (s *Session) resumeWorktreeReentry(meta schema.SessionMeta) error {
	outcome, err := s.worktreeRuntime().ResumeReentry(
		s.env, s.stateDir,
		meta.WorktreePath, meta.WorktreeManaged, meta.WorktreeRestoreRoot, meta.EnvInfo.WorkingDir,
		&s.worktree,
	)
	if outcome.Env != nil {
		s.env = outcome.Env
	}
	for _, msg := range outcome.Warnings {
		s.pendingTranscriptWarnings = append(s.pendingTranscriptWarnings, events.WarningData{Message: msg})
	}
	return err
}

func (s *Session) applyInitInsideWorktreeLock() {
	lane, warnings := s.worktreeRuntime().InitInsideLock()
	for _, msg := range warnings {
		s.pendingTranscriptWarnings = append(s.pendingTranscriptWarnings, events.WarningData{Message: msg})
	}
	if lane != "" {
		s.recordLandedWorktree(lane)
	}
}

func (s *Session) acquireSessionLivelock() {
	if s.isSubagentSession() {
		return
	}
	stateDir := s.currentStateDir()
	if stateDir == "" {
		return
	}
	release, applied, err := schema.AcquireSessionLivelock(stateDir, s.id)
	if err != nil || !applied || release == nil {
		return
	}
	s.mu.Lock()
	s.livelockRelease = release
	s.mu.Unlock()
}

func (s *Session) releaseSessionLivelock() {
	s.mu.Lock()
	release := s.livelockRelease
	s.livelockRelease = nil
	s.mu.Unlock()
	if release != nil {
		release()
	}
}

func (s *Session) createDelegateWorktree(ctx context.Context, delegateID, branch string) (path, laneBranch, baseSHA, mainRoot string, project identifier.Project, err error) {
	active, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		return "", "", "", "", identifier.Project{}, errors.New(`delegate isolation:"worktree" requires a local execution environment`)
	}
	if branch == "" {
		branch = delegateID
	}
	lockReason := worktree.FormatDelegateMarker(delegateID, s.id)
	res, err := s.worktreeRuntime().CreateCore(ctx, active, delegateID, branch, "", worktree.EvDelegateCreate, lockReason, `delegate isolation:"worktree"`, func(sc *worktree.Sidecar) {
		sc.DelegateID = delegateID
	})
	if err != nil {
		return "", "", "", "", identifier.Project{}, err
	}
	res.Done()
	return res.Path, res.Branch, res.BaseSHA, res.MainRoot, res.Project, nil
}

func (s *Session) rollbackFreshDelegateWorktree(delegateID, branch, lanePath string, project identifier.Project) {
	if project.ID == "" || project.CanonicalPath == "" {
		return
	}
	recordsRoot, err := s.worktreeRecordsRootForProject(s.currentStateDir(), project)
	if err != nil {
		return
	}
	rt := s.worktreeRuntime()
	run, control, done, err := rt.CleanupRun(project.CanonicalPath)
	if err != nil {
		return
	}
	defer done()
	_ = rt.RollbackFresh(run, control, lanePath, branch, worktree.MetaDir(filepath.Join(recordsRoot, project.ID)), delegateID)
}

func (s *Session) worktreeRemove(ctx context.Context, name string, force, forceDirty, deleteBranch bool) (WorktreeRemoveResult, error) {
	var (
		forceCascade  retainedIdleDisposal
		retiredShared []retiredSharedScratch
	)
	guardLive := func(target string, allowForce bool) (bool, string, error) {
		plan, err := s.guardRemoveLiveWork(target, allowForce)
		if err != nil {
			return false, "", err
		}
		forceCascade = plan
		cascadeWarning := ""
		if n := len(plan.SharedChildIDs); n > 0 {
			cascadeWarning = fmt.Sprintf("Retired %d retained shared-workspace subagent(s) so the lane could be removed.", n)
		}
		return plan.count() > 0, cascadeWarning, nil
	}
	runCascade := func(ctx context.Context, run worktree.GitRunner, rt removeTarget, branch, cascadeWarning string) (WorktreeRemoveResult, func() []string, string, bool, error) {
		cascaded, retired, extraWarn, finished, err := s.disposeRetainedIdleBeforeRemove(ctx, run, rt, branch, forceCascade, cascadeWarning)
		if err != nil {
			return WorktreeRemoveResult{}, nil, "", false, err
		}
		retiredShared = retired
		cleanupScratch := func() []string {
			var scratchWarns []string
			for _, child := range retiredShared {
				if warn := s.disposeOwnedChildScratch(child.id, child.sess); warn != "" {
					scratchWarns = append(scratchWarns, warn)
				}
			}
			return scratchWarns
		}
		return cascaded, cleanupScratch, extraWarn, finished, nil
	}
	return s.worktreeRuntime().Remove(ctx, name, force, forceDirty, deleteBranch, s.recordLandedWorktree, guardLive, runCascade)
}

func (s *Session) liveWorkUnder(path string) []string {
	return s.liveWorkUnderExceptIdleDelegate(path, "")
}

func (s *Session) liveWorkUnderExceptIdleDelegate(path, ignoredDelegateID string) []string {
	s.mu.Lock()
	stub := s.worktree.Seams.LiveWorkStub
	s.mu.Unlock()
	if stub != nil {
		return stub(path)
	}

	target := worktree.CanonicalOrClean(path)
	var live []string

	if s.jobManager != nil {
		for _, h := range s.jobManager.liveShellHandles() {
			if identifier.PathUnder(worktree.CanonicalOrClean(h.dir), target) {
				live = append(live, h.handle)
			}
		}
	}

	stableByChild := make(map[string]delegateWorktreeSnapshot)
	stableDescriptorUnderTarget := make(map[string]bool)
	if s.delegateController != nil {
		for _, row := range s.delegateController.stableWorktreeSnapshots() {
			childID := strings.TrimSpace(row.descriptor.ChildSessionID)
			lanePath := strings.TrimSpace(row.descriptor.WorkingDir)
			if childID == "" || lanePath == "" {
				continue
			}
			stableByChild[childID] = row
			if !identifier.PathUnder(worktree.CanonicalOrClean(lanePath), target) {
				continue
			}
			if row.delegateID == ignoredDelegateID && !row.active {
				stableDescriptorUnderTarget[childID] = true
				continue
			}
			label := subagentRetainedIdleLabel
			if row.active {
				label = subagentRunningLabel
			}
			live = append(live, childID+label)
			stableDescriptorUnderTarget[childID] = true
		}
	}

	if s.subagents != nil {
		for _, sub := range s.subagents.directSubagents() {
			child := sub.sess
			env := child.currentEnv()
			if env == nil {
				continue
			}
			wd := env.WorkingDirectory()
			if wd == "" {
				continue
			}
			if !identifier.PathUnder(worktree.CanonicalOrClean(wd), target) {
				continue
			}
			if stable, ok := stableByChild[child.id]; ok {
				if stableDescriptorUnderTarget[child.id] {
					continue
				}
				label := subagentRetainedIdleLabel
				if stable.active {
					label = subagentRunningLabel
				}
				live = append(live, child.id+label)
				continue
			}
			sub.mu.Lock()
			active := sub.running || sub.driving
			sub.mu.Unlock()
			if active {
				live = append(live, child.id+subagentRunningLabel)
			} else {
				live = append(live, child.id+subagentRetainedIdleLabel)
			}
		}
	}
	return live
}

type retainedIdleDisposal struct {
	StableDelegateIDs []string
	SharedChildIDs    []string
}

func (d retainedIdleDisposal) count() int {
	return len(d.StableDelegateIDs) + len(d.SharedChildIDs)
}

func (s *Session) retainedIdleDisposal(target string, handles []string) (retainedIdleDisposal, bool) {
	var plan retainedIdleDisposal
	if len(handles) == 0 || s.delegateController == nil {
		return plan, false
	}
	owned := s.delegateController.ownedStableSnapshots(s)
	byChild := make(map[string]delegateWorktreeSnapshot, len(owned))
	for _, row := range owned {
		if childID := strings.TrimSpace(row.descriptor.ChildSessionID); childID != "" {
			byChild[childID] = row
		}
	}
	canonicalTarget := worktree.CanonicalOrClean(target)
	for _, h := range handles {
		childID, ok := strings.CutSuffix(h, subagentRetainedIdleLabel)
		if !ok {
			return retainedIdleDisposal{}, false
		}
		row, ok := byChild[childID]
		if !ok || row.active {
			return retainedIdleDisposal{}, false
		}
		if row.descriptor.Isolation == "worktree" {
			plan.StableDelegateIDs = append(plan.StableDelegateIDs, row.delegateID)
			continue
		}
		if s.subagents == nil {
			return retainedIdleDisposal{}, false
		}
		sub := s.subagents.get(childID)
		if sub == nil || sub.sess == nil || sub.sess.owningDelegateID != row.delegateID {
			return retainedIdleDisposal{}, false
		}
		recorded := worktree.CanonicalOrClean(strings.TrimSpace(row.descriptor.WorkingDir))
		if recorded == "" || !identifier.PathUnder(recorded, canonicalTarget) {
			return retainedIdleDisposal{}, false
		}
		plan.SharedChildIDs = append(plan.SharedChildIDs, childID)
	}
	if plan.count() != len(handles) {
		return retainedIdleDisposal{}, false
	}
	return plan, true
}

func (s *Session) disposeHintForRetainedIdle(target string, handles []string) string {
	plan, ok := s.retainedIdleDisposal(target, handles)
	if !ok {
		return ""
	}
	var hints []string
	if len(plan.StableDelegateIDs) > 0 {
		suggestions := make([]string, 0, len(plan.StableDelegateIDs))
		for _, dlg := range plan.StableDelegateIDs {
			suggestions = append(suggestions, "manage_worktree op=dispose id="+dlg)
		}
		hints = append(hints, "dispose the retained, idle delegate lane(s) to proceed, or pass force to remove to have it dispose them automatically: "+strings.Join(suggestions, "; "))
	}
	if len(plan.SharedChildIDs) > 0 {
		hints = append(hints, "pass force to remove to retire the retained, idle shared-workspace subagent(s) "+strings.Join(plan.SharedChildIDs, ", ")+" whose recorded working directory is under this lane")
	}
	return "All blockers are retained, idle children holding no live work; " + strings.Join(hints, "; or ") +
		"; force also lets delete_branch delete a branch with unmerged commits, so keep delete_branch off unless those commits landed or the user chose to discard them"
}

func (s *Session) guardRemoveLiveWork(target string, force bool) (retainedIdleDisposal, error) {
	var forceCascade retainedIdleDisposal
	if live := s.liveWorkUnder(target); len(live) > 0 {
		eligible := false
		if force {
			if plan, ok := s.retainedIdleDisposal(target, live); ok {
				forceCascade = plan
				eligible = true
			}
		}
		if !eligible {
			if hint := s.disposeHintForRetainedIdle(target, live); hint != "" {
				return retainedIdleDisposal{}, fmt.Errorf("manage_worktree remove: live work under %s: %s. %s", target, strings.Join(live, ", "), hint)
			}
			return retainedIdleDisposal{}, fmt.Errorf("manage_worktree remove: live work under %s: %s", target, strings.Join(live, ", "))
		}
	}
	return forceCascade, nil
}

type retiredSharedScratch struct {
	id   string
	sess *Session
}

func (s *Session) disposeRetainedIdleBeforeRemove(ctx context.Context, run worktree.GitRunner, rt removeTarget, branch string, cascade retainedIdleDisposal, cascadeWarning string) (result WorktreeRemoveResult, retired []retiredSharedScratch, extraWarning string, finished bool, err error) {
	name, target := rt.Name, rt.Path
	targetIsCascadeLane := slices.Contains(cascade.StableDelegateIDs, name)
	var disposeWarnings []string
	for _, dlg := range cascade.StableDelegateIDs {
		res, err := s.worktreeDispose(ctx, dlg, worktree.DisposeOptions{})
		if err != nil {
			return WorktreeRemoveResult{}, nil, "", false, fmt.Errorf(
				"manage_worktree remove: cannot first dispose retained-idle lane %s: %w. "+
					"remove's force runs the sanctioned cascade only and never widens dispose's own gates; "+
					"run `manage_worktree op=dispose id=%s force=true` yourself if you mean to discard that lane's work",
				dlg, err, dlg)
		}
		if res.Warning != "" {
			disposeWarnings = append(disposeWarnings, res.Warning)
		}
	}
	extraWarning = strings.Join(disposeWarnings, "; ")
	for _, childID := range cascade.SharedChildIDs {
		var childSess *Session
		if s.subagents != nil {
			if sub := s.subagents.get(childID); sub != nil {
				childSess = sub.sess
			}
		}
		if err := s.retireRetainedSharedChild(ctx, target, childID); err != nil {
			return WorktreeRemoveResult{}, nil, "", false, err
		}
		retired = append(retired, retiredSharedScratch{id: childID, sess: childSess})
	}
	if targetIsCascadeLane {
		if worktree.ManagedWorktreeExists(target) {
			return WorktreeRemoveResult{}, nil, "", false, fmt.Errorf("manage_worktree remove: %s became dirty during the cascade and was kept by dispose, not removed; it remains resumable via delegate_send or a later remove/dispose", target)
		}
		return WorktreeRemoveResult{Path: target, Branch: branch, BranchDeleted: !worktree.BranchExists(run, branch), Warning: strings.TrimSpace(cascadeWarning + " " + extraWarning)}, retired, extraWarning, true, nil
	}
	if live := s.liveWorkUnder(target); len(live) > 0 {
		return WorktreeRemoveResult{}, nil, "", false, fmt.Errorf("manage_worktree remove: live work under %s: %s", target, strings.Join(live, ", "))
	}
	return WorktreeRemoveResult{}, retired, extraWarning, false, nil
}

func (s *Session) retireRetainedSharedChild(ctx context.Context, lanePath, childID string) error {
	if s.subagents == nil || s.delegateController == nil {
		return fmt.Errorf("manage_worktree remove: retained shared-workspace subagent %s cannot be resolved; retry", childID)
	}
	sub := s.subagents.get(childID)
	if sub == nil || sub.sess == nil {
		return fmt.Errorf("manage_worktree remove: retained shared-workspace subagent %s is no longer tracked; retry", childID)
	}
	if !sub.trySetDisposeGate() {
		return fmt.Errorf("manage_worktree remove: retained shared-workspace subagent %s became active; retry once it is idle", childID)
	}
	gateHeld := true
	defer func() {
		if gateHeld {
			sub.clearDisposeGate()
		}
	}()
	recorded := worktree.CanonicalOrClean(strings.TrimSpace(sub.sess.currentEnv().WorkingDirectory()))
	if recorded == "" || !identifier.PathUnder(recorded, worktree.CanonicalOrClean(lanePath)) {
		return fmt.Errorf("manage_worktree remove: retained shared-workspace subagent %s no longer works under %s; retry", childID, lanePath)
	}
	if s.subtreeWatchesTargeting(sub.sess.owningDelegateID, childID) {
		return fmt.Errorf("manage_worktree remove: retained shared-workspace subagent %s is the target of an armed or pending watch; clear the watch before removing the lane", childID)
	}
	plans, err := s.delegateController.closeSharedDelegateResumability(s, sub.sess.owningDelegateID, sharedWorkspaceLaneRemovalReason)
	if err != nil {
		return fmt.Errorf("manage_worktree remove: closing retained shared-workspace subagent %s: %w", childID, err)
	}
	s.delegateController.emitDelegateUpdates(plans)
	if err := teardownChildSessionWithPolicy(ctx, sub.sess, releaseTerminal); err != nil {
		return fmt.Errorf("manage_worktree remove: retiring retained shared-workspace subagent %s: %w", childID, err)
	}
	s.subagents.removeSession(childID, sub.sess)
	s.delegateController.detachReleasedLaneRuntime(sub.sess.owningDelegateID, sub.sess)
	gateHeld = false
	return nil
}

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
	if !worktree.IsDelegateID(id) {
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
		result := worktree.DisposeAlreadyDisposedGone(id, lanePath, scErr)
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
	controlEnv, envErr := s.delegateLaneControlEnv(originalRoot)
	if envErr != nil {
		return WorktreeDisposeResult{}, fmt.Errorf("manage_worktree dispose: %s: %w", id, envErr)
	}
	defer endEnvironmentScratch(controlEnv)
	budgetCtx, cancelBudget := ensureCloseBudget(ctx)
	defer cancelBudget()
	rt := s.worktreeRuntime()
	run := rt.NewGitRunner(budgetCtx, controlEnv)
	removalControl, doneRemoval := rt.RemovalControl(controlEnv, metaDir, lanePath, sc)
	defer doneRemoval()
	laneRun, doneRead := rt.LaneReadRunner(budgetCtx, run, controlEnv, metaDir, lanePath, sc)
	defer doneRead()
	laneDirPresent := worktree.CheckoutPresent(lanePath)
	if err := worktree.RequireRemovableLane(run, removalControl, lanePath); err != nil {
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
		laneGone := worktree.IsolationLane{DelegateID: id, Path: lanePath, Branch: sc.BranchOrName(), KeepBranch: opts.KeepBranch}
		if opts.KeepBranch && !sc.WorktreeRemoved {
			result, err := rt.KeepHalfRemovedBranch(run, removalControl, laneGone, metaDir)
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
		if err := rt.ReleaseDeadLaneRecord(run, removalControl, laneGone); err != nil {
			return WorktreeDisposeResult{}, fmt.Errorf("manage_worktree dispose: %s: %w", id, err)
		}
		result := worktree.DisposeAlreadyDisposedRemnants(run, id, lanePath, metaDir, sc)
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
	result, err := s.disposeStableExecute(budgetCtx, rt, laneRun, removalControl, state, lanePath, metaDir, sc.BranchOrName(), sub, laneDirPresent, st, opts, alreadyDisposed)
	if err == nil && !worktree.CheckoutPresent(lanePath) {
		result.Warning = strings.TrimSpace(result.Warning + " " + warning)
	}
	return result, err
}

func (s *Session) disposeStableExecute(ctx context.Context, rt worktree.Runtime, run worktree.GitRunner, control *execenv.LocalExecutionEnvironment, state delegateWorktreeSnapshot, lanePath, metaDir, branch string, sub *subagent, lanePresent bool, st worktree.LockState, opts worktree.DisposeOptions, alreadyClosed bool) (WorktreeDisposeResult, error) {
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
	lane := worktree.IsolationLane{DelegateID: id, Path: lanePath, Branch: branch, KeepBranch: opts.KeepBranch}
	if branch == "" {
		s.emit(events.WarningData{Message: fmt.Sprintf("delegate lane %s reached disposal without a resolved branch; left untouched", id)})
		return WorktreeDisposeResult{}, fmt.Errorf("manage_worktree dispose: %s resumability is closed but its branch was never resolved; residue retained at %s; left for sweep", id, lanePath)
	}
	if !lanePresent && opts.KeepBranch {
		result, err := rt.KeepHalfRemovedBranch(run, control, lane, metaDir)
		if err == nil {
			result.Warning = strings.TrimSpace(result.Warning + " " + s.disposeOwnedChildScratch(state.descriptor.ChildSessionID, runtime))
		}
		result.AlreadyDisposed = alreadyClosed
		return result, err
	}
	outcome, note := rt.DisposeUnchangedLaneMechanics(run, control, st, lane, metaDir, downgradeUnlockKeep, opts.ForceDirty, s.worktree.Seams.DisposeBeforeRemove)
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
	local, _ := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	return worktree.LaneProvenanceConflict(local, lanePath, originalRoot)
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
	rt := s.worktreeRuntime()
	run := rt.NewGitRunner(budgetCtx, controlEnv)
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
	if err := rt.CheckDelegateUnlockLock(run, lanePath, id); err != nil {
		return WorktreeUnlockResult{}, err
	}
	if err := rt.UpdateSidecar(metaDir, id, func(*worktree.Sidecar) {}); err != nil {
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
	return worktree.FormatUnlockResult(id, lanePath, sc.BranchOrName()), nil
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
	lane := worktree.IsolationLane{DelegateID: delegate.delegateID, Path: delegate.descriptor.WorkingDir}
	lanePath := filepath.Clean(lane.Path)
	if lanePath == "" || lanePath == "." {
		return "", false
	}
	switch s.delegateController.beginSubtreeLaneHandoff(lane.DelegateID) {
	case laneHandoffAcquired:
		defer s.delegateController.endSubtreeLaneHandoff(lane.DelegateID)
	case laneHandoffAlreadyCovered:
	default:
		return lane.DelegateID + " at " + lanePath + " (descendant admission in flight; retained)", true
	}
	if _, err := os.Stat(filepath.Join(lanePath, ".git")); err != nil {
		return "", false
	}
	controlEnv, _, done, ok := worktree.LaneControlEnv(local, s.currentStateDir(), lanePath)
	if !ok {
		return "", false
	}
	defer done()
	rt := s.worktreeRuntime()
	run := rt.NewGitRunner(ctx, controlEnv)
	metaDir, sc, scErr := worktree.LaneRecord(s.currentStateDir(), lane.DelegateID, lanePath)
	if scErr != nil {
		return "", false
	}
	lane.Branch = sc.BranchOrName()
	entry, lockErr := worktree.ReadEntry(run, lanePath)
	if lockErr != nil {
		return "", false
	}
	st := entry.LockState(s.id, lane.DelegateID)
	laneRun, doneRead := rt.LaneReadRunner(ctx, run, controlEnv, metaDir, lanePath, sc)
	defer doneRead()
	collectible, evalNote := worktree.EvaluateCloseLane(laneRun, lanePath, lane, sc)
	if !collectible {
		if !worktree.UnlockLaneIfOwn(run, worktree.EvDisposeChanged, st, lanePath, metaDir, lane.DelegateID) {
			return "", false
		}
		return evalNote, true
	}
	removalControl, doneRemoval := rt.RemovalControl(controlEnv, metaDir, lanePath, sc)
	defer doneRemoval()
	if err := worktree.RequireRemovableLane(run, removalControl, lanePath); err != nil {
		if !worktree.UnlockLaneIfOwn(run, worktree.EvDisposeChanged, st, lanePath, metaDir, lane.DelegateID) {
			return "", false
		}
		return lane.DelegateID + " at " + lanePath + " (" + err.Error() + ")", true
	}
	closedState, _, plans, closeErr := s.delegateController.closeStableWorktreeResumability(s, lane.DelegateID, stableWorktreeDisposalReason, true)
	if closeErr != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("delegate lane resumability closure failed for %s: %v", lane.DelegateID, closeErr)})
		return lane.DelegateID + " at " + lanePath + " (resumability closure failed; retained intact)", true
	}
	s.delegateController.emitDelegateUpdates(plans)
	runtime := closedState.runtime
	if runtime == nil {
		runtime = delegate.runtime
	}
	outcome, cleanupNote := rt.DisposeUnchangedLaneMechanics(laneRun, removalControl, st, lane, metaDir, downgradeUnlockKeep, false, s.worktree.Seams.DisposeBeforeRemove)
	if outcome == laneKept {
		return cleanupNote + " (resumability closed; retained residue)", true
	}
	if outcome == laneDeclined {
		if cleanupNote != "" {
			return lane.DelegateID + " at " + lanePath + " (resumability closed; retained residue: " + cleanupNote + ")", true
		}
		return lane.DelegateID + " at " + lanePath + " (resumability closed; retained residue because the cleanup lock could not be released or ownership changed)", true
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
		worktree.TouchSidecar(metaDir, lane.delegateID)
		return lane.delegateID + " at " + lanePath + " (lock state unverifiable)"
	}
	st := entry.LockState(s.id, lane.delegateID)
	worktree.UnlockLaneIfOwn(run, worktree.EvDisposeChanged, st, lanePath, metaDir, lane.delegateID)
	return lane.delegateID + " at " + lanePath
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
	wtLanes := make([]worktree.IsolationLane, len(lanes))
	for i, lane := range lanes {
		wtLanes[i] = lane.toWorktree()
	}
	failed := s.worktreeRuntime().ReLockLanes(local, wtLanes, func(l worktree.IsolationLane) string {
		return fmt.Sprintf("delegate lane %s at %s could not be re-locked on resume; it stays exposed to automatic residue collection until a retry succeeds", l.DelegateID, l.Path)
	})
	if len(failed) == 0 {
		return
	}
	pending := make([]isolationLane, len(failed))
	for i, l := range failed {
		pending[i] = isolationLane{delegateID: l.DelegateID, path: l.Path, markerSessionID: l.MarkerSessionID}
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
	return s.worktreeRuntime().ReviveRevalidateDelegateLane(local, lane.toWorktree())
}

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

// laneEvidenceState guards the managed-job lane-evidence hold: the count of
// this session's running managed jobs while it is a delegate child, and the
// evidence ticker the first job started. A leaf like delegateDrain, the job
// manager calls in and out of it at lifecycle transitions.
// LOCK ORDER: mu is a leaf; the hold's ticker goroutine never re-enters it.
type laneEvidenceState struct {
	mu   sync.Mutex
	jobs int
	stop func()
}

func (s *Session) managedJobStarted() {
	if s == nil || s.owningDelegateID == "" || s.delegateController == nil {
		return
	}
	s.laneEvidence.mu.Lock()
	s.laneEvidence.jobs++
	if s.laneEvidence.jobs == 1 {
		s.laneEvidence.stop = s.startLaneEvidenceTicker(s.sessionCtx)
	}
	s.laneEvidence.mu.Unlock()
}

func (s *Session) managedJobFinished() {
	if s == nil {
		return
	}
	s.laneEvidence.mu.Lock()
	if s.laneEvidence.jobs > 0 {
		s.laneEvidence.jobs--
	}
	if s.laneEvidence.jobs == 0 && s.laneEvidence.stop != nil {
		stop := s.laneEvidence.stop
		s.laneEvidence.stop = nil
		stop()
	}
	s.laneEvidence.mu.Unlock()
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
	wtLanes := make([]worktree.IsolationLane, len(pending))
	for i, lane := range pending {
		wtLanes[i] = lane.toWorktree()
	}
	_ = s.worktreeRuntime().ReLockLanes(local, wtLanes, func(l worktree.IsolationLane) string {
		return fmt.Sprintf("delegate lane %s at %s could not be re-locked on retry; it remains exposed to automatic residue collection", l.DelegateID, l.Path)
	})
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
	s.worktreeRuntime().RunLaneResidueSweep(context.Background(), s.residueSweepPolicy(), s.worktree.Seams.BeforeStrandedMarkerRelease)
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
	if s.worktreeRuntime().RunLaneResidueSweep(ctx, s.residueSweepPolicy(), s.worktree.Seams.BeforeStrandedMarkerRelease) {
		s.emit(events.WarningData{
			Message: "close budget exhausted; delegate-lane residue sweep left remaining foreign lanes for the next open-pass sweep",
		})
	}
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

var (
	laneClosePassBudgetMu        sync.RWMutex
	laneClosePassBudgetOverrides []*closePassBudgetOverride
	laneTailWarnThreshold        = 50
	laneSweepDelay               = 10 * time.Minute
	laneGrace                    = 30 * time.Minute
	closeBudgetMintHook          func()
	// ObserveCloseStopJoinBudget is a test observation seam called when
	// closeStopJoinContext bounds a stop join under a cascade deadline.
	ObserveCloseStopJoinBudget func(stopDeadline, cascadeDeadline time.Time, cascadeBudget time.Duration)
)

type closePassBudgetOverride struct{ budget time.Duration }

func laneClosePassBudget() time.Duration {
	laneClosePassBudgetMu.RLock()
	defer laneClosePassBudgetMu.RUnlock()
	if n := len(laneClosePassBudgetOverrides); n > 0 {
		return laneClosePassBudgetOverrides[n-1].budget
	}
	return defaultLaneClosePassBudget
}

// SetLaneClosePassBudget installs a temporary close-cascade budget and returns
// a restore function.
func SetLaneClosePassBudget(d time.Duration) (restore func()) {
	override := &closePassBudgetOverride{budget: d}
	laneClosePassBudgetMu.Lock()
	laneClosePassBudgetOverrides = append(laneClosePassBudgetOverrides, override)
	laneClosePassBudgetMu.Unlock()

	return sync.OnceFunc(func() {
		laneClosePassBudgetMu.Lock()
		defer laneClosePassBudgetMu.Unlock()
		for i, active := range laneClosePassBudgetOverrides {
			if active != override {
				continue
			}
			laneClosePassBudgetOverrides = slices.Delete(laneClosePassBudgetOverrides, i, i+1)
			return
		}
	})
}

type closeBudgetContextKey struct{}

func closePassBudget(ctx context.Context) time.Duration {
	if ctx != nil {
		if budget, ok := ctx.Value(closeBudgetContextKey{}).(time.Duration); ok {
			return budget
		}
	}
	return laneClosePassBudget()
}

func ensureCloseBudget(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if _, ok := ctx.Value(closeBudgetContextKey{}).(time.Duration); ok {
		return ctx, func() {}
	}
	budget := laneClosePassBudget()
	ctx = context.WithValue(ctx, closeBudgetContextKey{}, budget)
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	if closeBudgetMintHook != nil {
		closeBudgetMintHook()
	}
	timed, cancelTimeout := context.WithTimeout(ctx, budget)
	if cutoff, ok := closeStopJoinCutoff(timed); ok {
		timed = context.WithValue(timed, closeCascadePublicationKey{}, cutoff)
	}
	return timed, cancelTimeout
}

func closeStopJoinCutoff(ctx context.Context) (time.Time, bool) {
	cascadeDeadline, bounded := ctx.Deadline()
	if !bounded {
		return time.Time{}, false
	}
	return time.Now().Add(closeStopJoinBudget(time.Until(cascadeDeadline), closePassBudget(ctx))), true
}

type closeCascadePublicationKey struct{}

func closeCascadePublicationContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	deadline, minted := ctx.Value(closeCascadePublicationKey{}).(time.Time)
	if !minted {
		cutoff, cancel := closeStopJoinContext(ctx)
		if d, ok := cutoff.Deadline(); ok {
			cutoff = context.WithValue(cutoff, closeCascadePublicationKey{}, d)
		}
		return cutoff, cancel
	}
	cutoff, cancel := context.WithDeadline(ctx, deadline)
	return context.WithValue(cutoff, closeCascadePublicationKey{}, deadline), cancel
}

func laneCloseReleaseBudget(ctx context.Context) time.Duration {
	return closePassBudget(ctx) / 2
}

func closeStopJoinContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	cascadeBudget := closePassBudget(ctx)
	budget := cascadeBudget / 2
	cascadeDeadline, bounded := ctx.Deadline()
	if bounded {
		budget = closeStopJoinBudget(time.Until(cascadeDeadline), cascadeBudget)
	}
	stopCtx, cancel := context.WithTimeout(ctx, budget)
	if bounded {
		if stopDeadline, ok := stopCtx.Deadline(); ok {
			if ObserveCloseStopJoinBudget != nil {
				ObserveCloseStopJoinBudget(stopDeadline, cascadeDeadline, cascadeBudget)
			}
		}
	}
	return stopCtx, cancel
}

// CloseStopJoinBudgetForCascade applies the stop-join split using the immutable
// budget captured by the initiating close cascade.
func CloseStopJoinBudgetForCascade(remaining, cascadeBudget time.Duration) time.Duration {
	return closeStopJoinBudget(remaining, cascadeBudget)
}

func closeStopJoinBudget(remaining, cascadeBudget time.Duration) time.Duration {
	budget := cascadeBudget / 2
	if remaining < budget {
		budget = remaining / 2
	}
	return budget
}

func (s *Session) unlockOwnManagedWorktreeAtClose(closeCtx context.Context) {
	s.worktreeRuntime().UnlockOwnManagedAtClose(laneCloseReleaseBudget(closeCtx))
}
