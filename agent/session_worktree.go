package agent

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

// WorktreeLane is the occupied managed or path-entered worktree a replacement
// session inherits from its predecessor.
type WorktreeLane = worktree.Lane

type (
	worktreeState           = worktree.State
	worktreeAnchorGoneError = worktree.AnchorGoneError
	downgradePolicy         = worktree.DowngradePolicy
	laneDisposalOutcome     = worktree.LaneDisposalOutcome
	reLockOutcome           = worktree.ReLockOutcome
	delegateLaneLockPlan    = worktree.DelegateLaneLockPlan
	orphanedBasis           = worktree.OrphanedBasis
	laneSweepPolicy         = worktree.SweepPolicy
)

// worktreeTestSeams provides per-session failure injection at filesystem and
// sandbox boundaries. Zero in production.
type worktreeTestSeams struct {
	useControlPolicy      func(*execenv.LocalExecutionEnvironment, string) error
	enterWorktree         func(string, bool) error
	writeSidecar          func(string, string, worktree.Sidecar) error
	deleteSidecar         func(string, string) error
	updateSidecar         func(string, string, func(*worktree.Sidecar)) error
	beforeLaneLockRewrite func(string)
}

func (s worktreeTestSeams) toWorktree(gitRunner func(context.Context, execenv.ExecutionEnvironment) worktree.GitRunner, afterSwap func()) worktree.TestSeams {
	return worktree.TestSeams{
		UseControlPolicy:       s.useControlPolicy,
		EnterWorktree:          s.enterWorktree,
		EnterWorktreeAfterSwap: afterSwap,
		WriteSidecar:           s.writeSidecar,
		DeleteSidecar:          s.deleteSidecar,
		UpdateSidecar:          s.updateSidecar,
		BeforeLaneLockRewrite:  s.beforeLaneLockRewrite,
		GitRunner:              gitRunner,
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
	laneDisposed                 = worktree.LaneDisposed
	laneKept                     = worktree.LaneKept
	laneDeclined                 = worktree.LaneDeclined
	reLockDone                   = worktree.ReLockDone
	reLockSkipped                = worktree.ReLockSkipped
	reLockFailed                 = worktree.ReLockFailed
	delegateLaneGone             = worktree.DelegateLaneGone
	delegateLaneNoRepo           = worktree.DelegateLaneNoRepo
	delegateLaneUnlocked         = worktree.DelegateLaneUnlocked
	delegateLaneUnrecorded       = worktree.DelegateLaneUnrecorded
	delegateLaneAdopt            = worktree.DelegateLaneAdopt
	delegateLaneRefuse           = worktree.DelegateLaneRefuse
	delegateLaneUnverifiable     = worktree.DelegateLaneUnverifiable
	orphanedByInactivity         = worktree.OrphanedByInactivity
	orphanedByDisposal           = worktree.OrphanedByDisposal
)

var (
	errWorktreeLocalEnvRequired = worktree.ErrLocalEnvRequired
	errWorktreeOpWhileClosing   = worktree.ErrOpWhileClosing
	ErrWorktreeInvalidLimit     = worktree.ErrInvalidLimit
	ErrWorktreeInvalidOffset    = worktree.ErrInvalidOffset
	errDelegateLaneHeld         = worktree.ErrDelegateLaneHeld
)

// worktreeHost implements worktree.Host (6 methods, zero Lock/Unlock/*Locked).
type worktreeHost struct{ s *Session }

func (h worktreeHost) Snapshot() worktree.OccupancySnapshot {
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	local, _ := h.s.env.(*execenv.LocalExecutionEnvironment)
	return h.s.worktree.Snapshot(local, h.s.stateDir)
}

func (h worktreeHost) ApplyTransition(t worktree.Transition) error {
	record := func() {
		h.s.worktree.ApplyTransition(t)
	}
	if err := h.s.swapEnvAndRefresh(t.Next, record); err != nil {
		return err
	}
	if t.AfterEnter {
		if hook := h.s.cfg.testOnly.enterWorktreeAfterSwap; hook != nil {
			hook()
		}
	}
	return nil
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
		Seams:         s.cfg.testOnly.worktree.toWorktree(s.cfg.testOnly.worktreeGitRunner, s.cfg.testOnly.enterWorktreeAfterSwap),
	}
	return worktree.NewRuntime(deps, worktreeHost{s: s})
}

func (s *Session) currentStateDir() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stateDir
}

func (s *Session) ensureWorktreeGitVersion(run worktree.GitRunner) error {
	return s.worktreeRuntime().EnsureGitVersion(run)
}

func (s *Session) leaveCurrentWorktree(run worktree.GitRunner) error {
	return s.worktreeRuntime().LeaveCurrent(run)
}

func (s *Session) leaveCurrentWorktreeFromPorcelain(run worktree.GitRunner, porcelain []worktree.PorcelainEntry) error {
	return s.worktreeRuntime().LeaveCurrentFromPorcelain(run, porcelain)
}

func (s *Session) occupiesManagedLane(path string) bool {
	return s.worktreeRuntime().OccupiesManagedLane(path)
}

func (s *Session) worktreeControlRun(ctx context.Context, mainRepoRoot string) (worktree.GitRunner, *execenv.LocalExecutionEnvironment, func(), error) {
	return s.worktreeRuntime().ControlRun(ctx, mainRepoRoot)
}

func (s *Session) worktreeCleanupRun(mainRepoRoot string) (worktree.GitRunner, *execenv.LocalExecutionEnvironment, func(), error) {
	return s.worktreeRuntime().CleanupRun(mainRepoRoot)
}

func (s *Session) newWorktreeGitRunner(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
	return s.worktreeRuntime().NewGitRunner(ctx, env)
}

func (s *Session) worktreeControlEnv(mainRepoRoot string) (*execenv.LocalExecutionEnvironment, error) {
	return s.worktreeRuntime().ControlEnv(mainRepoRoot)
}

func (s *Session) worktreeLifecyclePrelude(op string, allowAnchorFallback bool) (worktreeState, error) {
	return s.worktreeRuntime().LifecyclePrelude(op, allowAnchorFallback)
}

func (s *Session) worktreeStateSnapshot() worktreeState {
	return s.worktreeRuntime().ResolveState(false)
}

func (s *Session) worktreeStateSnapshotWith(allowAnchorFallback bool) worktreeState {
	return s.worktreeRuntime().ResolveState(allowAnchorFallback)
}

func (s *Session) worktreeAnchorGone() error {
	return s.worktreeRuntime().AnchorGone()
}

func (s *Session) worktreeRecordsRootForProject(stateDir string, project identifier.Project) (string, error) {
	if project.ID == "" || project.CanonicalPath == "" {
		return "", worktreeRecordsEmptyProjectErr()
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

func worktreeRecordsEmptyProjectErr() error {
	return errEmptyProjectIdentity
}

var errEmptyProjectIdentity = errLiteral("resolve managed worktree state: project identity is empty")

type errLiteral string

func (e errLiteral) Error() string { return string(e) }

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
		s.mu.Lock()
		s.worktree.SetCurrent(lane, true)
		s.mu.Unlock()
	}
}

func (s *Session) worktreeOwnerProbe() worktree.OwnerProbe {
	return s.worktreeRuntime().OwnerProbe()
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

func (s *Session) worktreeRemovalControl(control *execenv.LocalExecutionEnvironment, metaDir, lanePath string, sc worktree.Sidecar) (*execenv.LocalExecutionEnvironment, func()) {
	return s.worktreeRuntime().RemovalControl(control, metaDir, lanePath, sc)
}

func (s *Session) worktreeLaneReadRunner(ctx context.Context, run worktree.GitRunner, control *execenv.LocalExecutionEnvironment, metaDir, lanePath string, sc worktree.Sidecar) (worktree.GitRunner, func()) {
	return s.worktreeRuntime().LaneReadRunner(ctx, run, control, metaDir, lanePath, sc)
}

func sandboxed(env *execenv.LocalExecutionEnvironment) bool {
	return worktree.Sandboxed(env)
}

func requireRemovableLane(run worktree.GitRunner, control *execenv.LocalExecutionEnvironment, lanePath string) error {
	return worktree.RequireRemovableLane(run, control, lanePath)
}

func removeLane(run worktree.GitRunner, control *execenv.LocalExecutionEnvironment, lanePath string, force bool) (string, error) {
	return worktree.RemoveLane(run, control, lanePath, force)
}

func removeFreshLane(run worktree.GitRunner, control *execenv.LocalExecutionEnvironment, lanePath string) (string, error) {
	return worktree.RemoveFreshLane(run, control, lanePath, endEnvironmentScratch)
}

func (s *Session) managedLaneHolder(mainRoot, metaDir, lanePath string, sc worktree.Sidecar) (cleanLane, holder string, ok bool) {
	return worktree.ManagedLaneHolder(s.cfg.WorktreeDir, mainRoot, metaDir, lanePath, sc)
}

func (s *Session) trustedWorktreeHolder(holder, recordsRoot, recordsDir string, project identifier.Project) (string, bool) {
	return worktree.TrustedHolder(s.cfg.WorktreeDir, holder, recordsRoot, recordsDir, project)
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

const (
	subagentRunningLabel      = " (subagent, running)"
	subagentRetainedIdleLabel = " (subagent, retained — idle)"
)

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

const defaultLaneClosePassBudget = 15 * time.Minute

var (
	laneClosePassBudgetMu        sync.RWMutex
	laneClosePassBudgetOverrides []*closePassBudgetOverride
	laneTailWarnThreshold        = 50
	laneSweepDelay               = 10 * time.Minute
	laneGrace                    = 30 * time.Minute
	closeBudgetMintHook          func()
	ObserveCloseStopJoinBudget   func(stopDeadline, cascadeDeadline time.Time, cascadeBudget time.Duration)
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
