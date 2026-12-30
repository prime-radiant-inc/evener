package agent

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/identifier"
)

// WorktreeLane is the occupied managed or path-entered worktree a replacement
// session inherits from its predecessor. Dir is where in the worktree the
// predecessor runs, and so where the caller builds the replacement. RestoreRoot is
// the pre-worktree home the hub groups the lane under and exit/remove restores to;
// empty means init resolves it from the lane's own repository. It is a config
// input, not a persisted mirror of SessionMeta's three worktree fields.
type WorktreeLane struct {
	Path        string
	Dir         string
	Managed     bool
	RestoreRoot string
}

// currentStateDir reads s.stateDir under s.mu.
func (s *Session) currentStateDir() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stateDir
}

// ensureWorktreeGitVersion runs the once-per-session git-version preflight
// (spec §3 step 6). worktree.CheckGitVersion always re-runs, so this memoizes a
// successful result on the session.
func (s *Session) ensureWorktreeGitVersion(run worktree.GitRunner) error {
	s.mu.Lock()
	done := s.worktreeGitVersionOK
	s.mu.Unlock()
	if done {
		return nil
	}
	if err := worktree.CheckGitVersion(run); err != nil {
		return fmt.Errorf("manage_worktree create: %w", err)
	}
	s.mu.Lock()
	s.worktreeGitVersionOK = true
	s.mu.Unlock()
	return nil
}

// leaveCurrentWorktree unlocks the managed worktree the session currently
// occupies, if any, routing the decision through Decide (spec §5 table row
// "leave old worktree (switch-away, create-away, exit, clean close)" —
// EvLeave). Every caller runs it before swapping s.env away, while
// s.worktreeCurrentPath still names the worktree being left: create's step 7
// (create-away), switch's step 3 (switch-away, after locking the new target
// first), and exit's step 2.
func (s *Session) leaveCurrentWorktree(run worktree.GitRunner) error {
	s.mu.Lock()
	oldPath := s.worktreeCurrentPath
	s.mu.Unlock()
	if oldPath == "" {
		return nil
	}

	entry, err := worktree.ReadEntry(run, oldPath)
	if err != nil {
		return fmt.Errorf("manage_worktree: inspecting the current worktree lock: %w", err)
	}
	return leaveWorktree(run, entry.Occupancy(oldPath, s.id))
}

func (s *Session) leaveCurrentWorktreeFromPorcelain(run worktree.GitRunner, porcelain []worktree.PorcelainEntry) error {
	s.mu.Lock()
	oldPath := s.worktreeCurrentPath
	s.mu.Unlock()
	if oldPath == "" {
		return nil
	}

	entry, _ := worktree.EntryAt(porcelain, oldPath)
	return leaveWorktree(run, entry.Occupancy(oldPath, s.id))
}

func leaveWorktree(run worktree.GitRunner, lock worktree.Occupancy) error {
	if err := lock.Leave(run); err != nil {
		return fmt.Errorf("manage_worktree: unlocking the current worktree: %w", err)
	}
	return nil
}

// occupiesManagedLane reports whether path is the managed lane this session is
// standing in: the lane create/switch recorded as current, or the lane the
// active environment is rooted in or beneath (a session launched or resumed
// directly inside a managed worktree never went through create/switch). A session legitimately
// holds its own occupancy marker on that lane; the identical marker on any other
// lane is crash residue (spec §5: "a worktree found locked with the session's
// own marker while the session is not occupying it ... is the session's to
// release"). The comparison canonicalizes both sides, so a persisted symlink
// alias of the occupied lane is not mistaken for residue.
func (s *Session) occupiesManagedLane(path string) bool {
	s.mu.Lock()
	current := s.worktreeCurrentPath
	local, _ := s.env.(*execenv.LocalExecutionEnvironment)
	s.mu.Unlock()
	target := worktree.CanonicalOrClean(path)
	if current != "" && worktree.CanonicalOrClean(current) == target {
		return true
	}
	return local != nil && identifier.PathUnder(worktree.CanonicalOrClean(local.WorkingDirectory()), target)
}

// worktreeControlRun builds a GitRunner over the control env rooted at
// mainRepoRoot (spec §2 "Git control environment"), for lifecycle git calls
// that must run outside the (possibly worktree-rooted) user-facing env. It also
// returns that env, for an op that edits the worktree registry's files or removes
// a lane itself and must do so under the control policy's write authority.
func (s *Session) worktreeControlRun(ctx context.Context, mainRepoRoot string) (worktree.GitRunner, *execenv.LocalExecutionEnvironment, func(), error) {
	control, err := s.worktreeControlEnv(mainRepoRoot)
	if err != nil {
		return nil, nil, nil, err
	}
	return s.newWorktreeGitRunner(ctx, control), control, func() { endEnvironmentScratch(control) }, nil
}

// worktreeCleanupRun is worktreeControlRun on a context of its own, bounded by
// close-cascade budget — the budget the close disposal pass spends
// (session_worktree_close.go); the close-time cleanup runners themselves are
// deliberately unbudgeted. A rollback of a refused or failed op must not
// inherit the request context, which the close that refused the swap has
// already cancelled. The returned done cancels the context and disposes the
// control environment; the caller runs it when the rollback is over.
func (s *Session) worktreeCleanupRun(mainRepoRoot string) (worktree.GitRunner, *execenv.LocalExecutionEnvironment, func(), error) {
	closeCtx := s.shutdown.current()
	budget := closePassBudget(closeCtx)
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	run, control, dispose, err := s.worktreeControlRun(ctx, mainRepoRoot)
	if err != nil {
		cancel()
		return nil, nil, nil, err
	}
	return run, control, func() { cancel(); dispose() }, nil
}

// newWorktreeGitRunner returns the lifecycle Git boundary for this session.
// Production uses worktree.NewGitRunner; package-agent tests can inject a scripted runner
// through testConfig to exercise the real orchestration without a subprocess.
// The returned runner memoizes `git worktree list --porcelain` for its own
// lifetime (see worktree.CachePorcelain): a pass that evaluates several lanes
// reads the listing once instead of once per lane, and any command that could
// change the listing drops the memo. Each call here mints a fresh runner, so a
// cached listing never crosses operations.
func (s *Session) newWorktreeGitRunner(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
	if scripted := s.cfg.testOnly.worktreeGitRunner; scripted != nil {
		return worktree.CachePorcelain(scripted(ctx, env))
	}
	return worktree.CachePorcelain(worktree.NewGitRunner(ctx, env))
}

// worktreeControlEnv returns a local env rooted at mainRepoRoot for lifecycle
// git commands (spec §2 "Git control environment", §7 controlEnv()). The
// user-facing s.env may be rooted inside a worktree after create/switch, and
// ExecCommand rejects a workingDir outside its RootDir; WithWorkingDirectory
// re-roots unconditionally and shares PID/fs with the parent, so this control
// env can target the main root without disturbing the confined tool env. Errors
// when the session env is not a LocalExecutionEnvironment (spec §2: env
// swapping and local git worktree management are unsupported otherwise).
//
// The control env is a clone built for one op, and its first git command
// mints a scratch dir and takes its lease; nothing references the clone once
// the op returns, so the op disposes it (worktreeControlRun's done, the create
// core's Done) or each op leaves a directory with a held lease behind.
func (s *Session) worktreeControlEnv(mainRepoRoot string) (*execenv.LocalExecutionEnvironment, error) {
	local, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		return nil, errWorktreeLocalEnvRequired
	}
	control := local.WithWorkingDirectory(mainRepoRoot)
	// Carry the CONTROL sandbox policy (main repo + .git/worktrees registry
	// writable; config/hooks denied) rather than the current worktree's tool
	// policy, so lifecycle git can manage the registry. Fail closed if the host
	// cannot satisfy it — the lifecycle op is refused, not run unscoped.
	if err := control.SandboxReRootError(); err != nil {
		return nil, err
	}
	if err := s.useWorktreeControlPolicy(control, mainRepoRoot); err != nil {
		return nil, err
	}
	return control, nil
}

// errWorktreeLocalEnvRequired is the one refusal the manage_worktree
// entry checks and the control-env builder share: the session's environment
// is not a local execution environment, so no lifecycle operation can run.
var errWorktreeLocalEnvRequired = errors.New("manage_worktree requires a local execution environment")

// worktreeLifecyclePrelude is the shared entry of the manage_worktree
// lifecycle ops: the occupancy snapshot (with the dead-anchor policy the
// caller names — only list passes true, resolving the project from the live
// restore root so surviving lanes are still enumerated, issue #4671), the
// dead-anchor refusal, the local-environment requirement, and the main-repo
// requirement. It deliberately stops short of opening the control runner:
// remove's target resolver never runs git, and switch-by-path and adopt
// canonicalize their argument before the control env exists.
func (s *Session) worktreeLifecyclePrelude(op string, allowAnchorFallback bool) (worktreeState, error) {
	st := s.worktreeStateSnapshotWith(allowAnchorFallback)
	if err := st.resolutionError(op); err != nil {
		return st, err
	}
	if st.env == nil {
		return st, errWorktreeLocalEnvRequired
	}
	if st.mainRepoRoot == "" {
		return st, fmt.Errorf("manage_worktree %s: not in a git repository", op)
	}
	return st, nil
}

// worktreeStateSnapshot returns the session occupancy snapshot with the strict
// anchor policy that refuses a dead anchor
// rather than falling back. See worktreeStateSnapshotWith.
func (s *Session) worktreeStateSnapshot() worktreeState {
	return s.worktreeStateSnapshotWith(false)
}

// worktreeStateSnapshotWith is worktreeStateSnapshot with an explicit
// dead-anchor policy. It reads the mutable occupancy fields under s.mu, then
// resolves the canonical Project and records root OUTSIDE the lock (project
// resolution may fork git; s.mu must never be held across a subprocess — spec
// §7). When the session's active working directory is not an existing
// directory, a snapshot that does not allow a fallback carries the named
// worktreeAnchorGoneError, so every caller fails honestly instead of leaking
// the bare resolve-project lstat (issue #4671). allowAnchorFallback is set only
// by `list`, which resolves the project from the live restore root so the lanes
// that still exist are still enumerated. The fallback is deliberately NOT
// global: it would otherwise silently re-enable close-time unlocking, the
// residue sweep, and adopt/remove/sweep under a dead anchor.
func (s *Session) worktreeStateSnapshotWith(allowAnchorFallback bool) worktreeState {
	s.mu.Lock()
	local, _ := s.env.(*execenv.LocalExecutionEnvironment)
	restore := s.worktreeRestoreEnv
	current := s.worktreeCurrentPath
	managed := s.worktreeCurrentManaged
	stateDir := s.stateDir
	s.mu.Unlock()

	st := worktreeState{env: local, restoreEnv: restore, currentWorktree: current, currentManaged: managed}
	if local == nil {
		return st
	}
	// The anchor is the session's working directory; resolving project identity
	// from a missing path is the lstat failure this guards against.
	resolveEnv, resolvePath := local, local.WorkingDirectory()
	if !worktree.DirectoryExists(resolvePath) {
		restoreRoot := ""
		if restore != nil {
			restoreRoot = restore.WorkingDirectory()
		}
		if !allowAnchorFallback || restoreRoot == "" || !worktree.DirectoryExists(restoreRoot) {
			st.err = &worktreeAnchorGoneError{path: resolvePath}
			return st
		}
		resolveEnv, resolvePath = restore, restoreRoot
	}
	project, err := worktree.ResolveProject(resolveEnv, resolvePath)
	if err != nil {
		st.err = err
		return st
	}
	st.project = project
	if worktree.ProjectIsGitCheckout(project) {
		st.mainRepoRoot = project.CanonicalPath
		st.recordsRoot, st.err = s.worktreeRecordsRootForProject(stateDir, project)
	}
	return st
}

// worktreeAnchorGone returns the named dead-anchor error when the session's
// active local working directory no longer exists, else nil. create and the
// worktree-isolated delegate spawn both resolve their project and base commit
// from that directory without going through worktreeStateSnapshot, so they
// need the check directly (issue #4671).
func (s *Session) worktreeAnchorGone() error {
	local, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		return nil
	}
	anchor := local.WorkingDirectory()
	if worktree.DirectoryExists(anchor) {
		return nil
	}
	return &worktreeAnchorGoneError{path: anchor}
}

func (st worktreeState) resolutionError(operation string) error {
	if st.err == nil {
		return nil
	}
	return fmt.Errorf("manage_worktree %s: %w", operation, st.err)
}

// worktreeRecordsRootForProject derives the directory project's worktree records
// live under: <stateDir>/worktrees when a runtime state dir launched the session,
// else the agent-owned project state dir plus /worktrees. It never imports
// cmdutil (spec §6).
func (s *Session) worktreeRecordsRootForProject(stateDir string, project identifier.Project) (string, error) {
	if project.ID == "" || project.CanonicalPath == "" {
		return "", errors.New("resolve managed worktree state: project identity is empty")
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

// enterWorktree swaps s.env to WithWorkingDirectory(path), saving the prior
// env the first time (single
// saved env, not a stack — spec §7 "env-restore model") and recording the
// occupied worktree path and whether it is evener-managed. The swap always uses
// WithWorkingDirectory so PID/fs sharing survives (spec §7 "WithWorkingDirectory
// correctness"). The env swap + refresh runs outside s.mu (swapEnvAndRefresh
// forks git for the snapshot); manage_worktree is serialized in the tool
// stream, so nothing else swaps the env concurrently.
func (s *Session) enterWorktree(path string, managed bool) error {
	if hook := s.cfg.testOnly.worktree.enterWorktree; hook != nil {
		if err := hook(path, managed); err != nil {
			return err
		}
	}
	s.mu.Lock()
	local, ok := s.env.(*execenv.LocalExecutionEnvironment)
	if !ok {
		s.mu.Unlock()
		return nil
	}
	saveRestore := s.worktreeRestoreEnv == nil
	prior := local
	next := local.WithWorkingDirectory(path)
	s.mu.Unlock()

	// Fail closed: when the sandbox policy could not be re-anchored to the new
	// worktree (a mode+net the host cannot satisfy at this target), next carries a
	// nil Sandbox/Wrapper plus the sticky refusal — refuse the switch and leave the
	// session in its prior (confined) env rather than running unconfined in the new
	// worktree. ReRoot's contract is that a worktree switch is refused here.
	if err := next.SandboxReRootError(); err != nil {
		return err
	}

	// The occupancy is recorded under the swap's own install lock hold: the
	// parked environment must be visible to a close the moment next is.
	record := func() {
		if saveRestore {
			s.worktreeRestoreEnv = prior
		}
		s.worktreeCurrentPath = path
		s.worktreeCurrentManaged = managed
	}
	if err := s.swapEnvAndRefresh(next, record); err != nil {
		return err
	}
	if hook := s.cfg.testOnly.enterWorktreeAfterSwap; hook != nil {
		hook()
	}
	return nil
}

// adoptWorktreeLane records a fresh session's inherited lane. The caller builds
// the session inside the lane and transfers the predecessor's occupancy lock
// before publishing it, so init must not run applyInitInsideWorktreeLock (which
// would classify the predecessor's live marker as foreign and warn).
func (s *Session) adoptWorktreeLane(env execenv.ExecutionEnvironment, lane WorktreeLane) error {
	path := strings.TrimSpace(lane.Path)
	if path == "" {
		return nil
	}
	canonical := worktree.CanonicalOrClean(path)
	restoreRoot := strings.TrimSpace(lane.RestoreRoot)
	if restoreRoot == "" {
		if project, err := worktree.ResolveProject(env, canonical); err == nil {
			restoreRoot = project.CanonicalPath
		}
	}
	var restore *execenv.LocalExecutionEnvironment
	if local, ok := env.(*execenv.LocalExecutionEnvironment); ok &&
		restoreRoot != "" && worktree.CanonicalOrClean(restoreRoot) != canonical {
		restore = local.WithWorkingDirectory(restoreRoot)
		// A parked restore env the host cannot re-anchor would run unconfined
		// if exit later swapped to it. Refuse the adoption before publishing
		// the session, exactly as enterWorktree refuses a bad switch.
		if err := restore.SandboxReRootError(); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.worktreeCurrentPath = canonical
	s.worktreeCurrentManaged = lane.Managed
	s.worktreeRestoreEnv = restore
	s.mu.Unlock()
	return nil
}

// WorktreeLane returns the lane this session occupies, from the live session
// state rather than a persisted meta read. thread/clear uses it as the
// replacement's placement input (#2957).
func (s *Session) WorktreeLane() WorktreeLane {
	s.mu.Lock()
	defer s.mu.Unlock()
	restoreRoot := ""
	if s.worktreeRestoreEnv != nil {
		restoreRoot = s.worktreeRestoreEnv.WorkingDirectory()
	}
	lane := WorktreeLane{
		Path:        s.worktreeCurrentPath,
		Managed:     s.worktreeCurrentManaged,
		RestoreRoot: restoreRoot,
	}
	if lane.Path != "" {
		lane.Dir = worktree.DirectoryInLane(s.env.WorkingDirectory(), lane.Path)
	}
	return lane
}

// TransferWorktreeLaneTo rewrites this session's managed-lane occupancy marker
// to the replacement session. It runs while the predecessor is still live, so
// the lane is never unlocked between owners: the lock file is rewritten in
// place under the control policy's write authority, and the undo rewrites the
// old marker the same way. An unmanaged, unlocked or foreign lane is a no-op.
func (s *Session) TransferWorktreeLaneTo(newSessionID string) (func(), error) {
	newSessionID = strings.TrimSpace(newSessionID)
	if newSessionID == "" {
		return nil, errors.New("replacement session id is required")
	}
	st := s.worktreeStateSnapshot()
	if st.err != nil {
		return nil, st.err
	}
	if st.currentWorktree == "" || st.mainRepoRoot == "" || !st.currentManaged {
		return nil, nil
	}
	path := st.currentWorktree
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(worktree.GitTimeoutMS)*time.Millisecond)
	defer cancel()
	run, files, done, err := s.worktreeControlRun(ctx, st.mainRepoRoot)
	if err != nil {
		return nil, err
	}
	defer done()
	entry, err := worktree.ReadEntry(run, path)
	if err != nil {
		return nil, fmt.Errorf("inspect the lane lock: %w", err)
	}
	if entry.LockState(s.id, "") != worktree.OwnSession {
		return nil, nil
	}
	oldMarker := worktree.FormatSessionMarker(s.id)
	newMarker := worktree.FormatSessionMarker(newSessionID)
	if err := s.rewriteLaneLock(files, path, oldMarker, newMarker); err != nil {
		return nil, fmt.Errorf("rewrite the lane lock for the replacement: %w", err)
	}
	return func() {
		_, undoFiles, undoDone, err := s.worktreeCleanupRun(st.mainRepoRoot)
		if err != nil {
			return
		}
		defer undoDone()
		_ = s.rewriteLaneLock(undoFiles, path, newMarker, oldMarker)
	}, nil
}

// rewriteLaneLock replaces the lane lock file's marker without unlocking it:
// through the lane's registry entry descriptor (laneRegistryEntry), the
// expected marker is verified and then replaced in one step, so a competing git
// worktree lock sees the path occupied throughout and the edit stays in the
// entry it opened. The control policy's write authority is checked before
// anything is written.
func (s *Session) rewriteLaneLock(files execenv.FileMutator, lanePath, expected, marker string) error {
	entry, err := laneRegistryEntry(files, lanePath)
	if err != nil {
		return err
	}
	defer entry.Close()
	current, err := entry.read("locked")
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(current)) != expected {
		return errors.New("lane lock is no longer the expected marker")
	}
	if err := requireWritableDir(files, entry.path); err != nil {
		return err
	}
	if hook := s.cfg.testOnly.worktree.beforeLaneLockRewrite; hook != nil {
		hook(lanePath)
	}
	return entry.replace("locked", []byte(marker+"\n"))
}

// exitWorktree restores the saved pre-worktree env and clears it so the next
// enter saves afresh. It
// returns ok=false when no restore env was saved (the session is not in a
// worktree entered via the tool), and an error when the swap was refused
// because the session is closing. This is the env-restore primitive only; the
// operation-level `exit` semantics (own-marker unlock, restore-land idempotent
// lock rule) layer on top of this.
func (s *Session) exitWorktree() (string, bool, error) {
	s.mu.Lock()
	restore := s.worktreeRestoreEnv
	s.mu.Unlock()
	if restore == nil {
		return "", false, nil
	}

	record := func() {
		s.worktreeRestoreEnv = nil
		s.worktreeCurrentPath = ""
		s.worktreeCurrentManaged = false
	}
	if err := s.swapEnvAndRefresh(restore, record); err != nil {
		return "", false, err
	}
	return restore.WorkingDirectory(), true, nil
}

// liveWorkUnder reports live child, delegate and shell working directories
// at or under path, for the remove
// and sweep guards (spec §5 remove step 4). Shell launch directories come from
// shell JobRecords. Delegate lanes, lifecycle, and child identities come from
// stable controller descriptors; a resident child's current env additionally
// covers a delegate that switched worktrees after launch. It is best-effort
// and read-only: a shell command that `cd`s after launch is invisible to it
// (spec §5 remove step 4). worktreeLiveWorkStub, a test-only seam, takes
// precedence when set (see its doc comment on the Session struct) so unit tests
// can exercise the guard call without spinning up real jobs.
func (s *Session) liveWorkUnder(path string) []string {
	return s.liveWorkUnderExceptIdleDelegate(path, "")
}

// liveWorkUnderExceptIdleDelegate omits one exact stable descriptor only when
// it is idle. The P3 collector uses this after resolving an owned lane's
// sidecar so the lane does not block its own authorized disposal; active work,
// descendants, shells, and every other retained descriptor still block it.
func (s *Session) liveWorkUnderExceptIdleDelegate(path, ignoredDelegateID string) []string {
	s.mu.Lock()
	stub := s.worktreeLiveWorkStub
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
				// Defensive: every *Session's env is set at construction and
				// stays non-nil for its whole life (session_lifecycle.go's
				// close path dereferences it unconditionally, so a nil env
				// would already be broken well before liveWorkUnder could
				// observe it). Kept as a guard against the ExecutionEnvironment
				// interface's zero value rather than assuming every caller of
				// subagents.track upholds the invariant forever.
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
			// Honest label (spec §P1 step 3): a retained child that is neither
			// running a task nor mid-drive holds no live work of its own — it is
			// idle terminal history the dispose op can reclaim. Labeling it
			// "running" (as this scan once did unconditionally) dead-ends a model
			// trying to remove a clean, merged lane, because it correctly refuses
			// to bypass what looks like a live-work guard.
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

// subagentRunningLabel and subagentRetainedIdleLabel are the two live-work
// labels liveWorkUnder attaches to a child session rooted under a target path.
// The retained-idle label is also the signal the remove refusal keys on to
// offer a dispose suggestion (disposeHintForRetainedIdle).
const (
	subagentRunningLabel      = " (subagent, running)"
	subagentRetainedIdleLabel = " (subagent, retained — idle)"
)

// retainedIdleDisposal is the sanctioned way a force remove clears its
// retained-idle blockers. Worktree-isolated delegates are disposed by id
// (their own lane is a separate worktree); shared-workspace children are
// retired in place, because the lane being removed IS their working directory.
type retainedIdleDisposal struct {
	StableDelegateIDs []string
	SharedChildIDs    []string
}

func (d retainedIdleDisposal) count() int {
	return len(d.StableDelegateIDs) + len(d.SharedChildIDs)
}

// retainedIdleDisposal resolves every live-work blocker in handles to an owned,
// retained-idle child this remove may sanction, returning ok=false the moment
// any blocker fails to resolve — a running shell, delegate job, or driving child
// (not a retained-idle subagent at all), a child with no matching owned
// delegate record, or a shared child whose recorded working directory is not
// under target. It backs both disposeHintForRetainedIdle's refusal-copy
// suggestion and worktreeRemove's force cascade (spec §P1 step 3; the
// force-cascade addendum), so the two stay in lockstep: whatever the hint
// offers to retire is exactly what force goes on to retire.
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
		// A shared-workspace child has no lane of its own: the lane being
		// removed is where it ran. Only the resident child this session tracks,
		// with the owned delegate record naming the same session, is reclaimable.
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

// disposeHintForRetainedIdle returns a remove-refusal suffix naming the
// sanctioned way forward, but ONLY when every live-work blocker in handles
// resolves to an owned retained-idle child (retainedIdleDisposal). A
// worktree-isolated delegate is disposed by id; a shared-workspace child is
// retired by the force cascade itself, because it has no lane of its own. It
// returns "" (leaving the generic refusal in place) when the blockers cannot
// all be resolved that way.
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
