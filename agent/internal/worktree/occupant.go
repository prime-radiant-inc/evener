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
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/rendezvous"
)

// StableWorktreeDisposalReason is the durable resumability-closure reason
// recorded when a stable worktree-isolated delegate's lane is disposed.
const StableWorktreeDisposalReason = "isolation_disposed"

// Shared sentinels returned across manage_worktree and delegate-lane operations.
var (
	ErrLocalEnvRequired = errors.New("manage_worktree requires a local execution environment")
	ErrOpWhileClosing   = errors.New("the session is closing; operation refused")
	ErrInvalidLimit     = errors.New("limit must be greater than 0")
	ErrInvalidOffset    = errors.New("offset must be non-negative")
	ErrDelegateLaneHeld = errors.New("lane held by another session")
)

// OccupantSeams groups the optional per-session test hooks owned by Occupant.
// All fields are zero in production.
type OccupantSeams struct {
	LiveWorkStub                func(path string) []string
	DisposeBeforeRemove         func(lanePath string)
	BeforeStrandedMarkerRelease func(lanePath string)
	RendezvousDir               string
}

// Occupant holds a session's mutable native worktree occupancy state and
// worktree test seams. Callers synchronize access with the owning session's
// mutex; Occupant itself holds no lock and performs no I/O while accessed.
type Occupant struct {
	restoreEnv     *execenv.LocalExecutionEnvironment
	currentPath    string
	currentManaged bool
	gitVersionOK   bool
	Seams          OccupantSeams
}

// Lane is the occupied managed or path-entered worktree a replacement session
// inherits from its predecessor.
type Lane struct {
	Path        string
	Dir         string
	Managed     bool
	RestoreRoot string
}

// OccupancySnapshot is a detached read of the session's mutable occupancy
// fields taken under Session.mu before performing I/O or git calls.
type OccupancySnapshot struct {
	ActiveEnv      *execenv.LocalExecutionEnvironment
	StateDir       string
	RestoreEnv     *execenv.LocalExecutionEnvironment
	CurrentPath    string
	CurrentManaged bool
	GitVersionOK   bool
	RendezvousDir  string
}

// State is the resolved occupancy snapshot returned by ResolveState.
type State struct {
	Env             *execenv.LocalExecutionEnvironment
	RestoreEnv      *execenv.LocalExecutionEnvironment
	Project         identifier.Project
	MainRepoRoot    string
	RecordsRoot     string
	CurrentWorktree string
	CurrentManaged  bool
	Err             error
}

// ResolutionError formats State.Err with the calling operation name.
func (st State) ResolutionError(operation string) error {
	if st.Err == nil {
		return nil
	}
	return fmt.Errorf("manage_worktree %s: %w", operation, st.Err)
}

// Transition is a value-out effect describing an atomic environment swap and
// Occupant update installed by Host.ApplyTransition under Session.mu.
type Transition struct {
	Next           *execenv.LocalExecutionEnvironment
	SaveRestore    bool
	RestoreEnv     *execenv.LocalExecutionEnvironment
	CurrentPath    string
	CurrentManaged bool
	ClearRestore   bool
}

// ResumeOutcome captures pre-init resume re-entry state so Session can install
// the environment and buffer warnings without pre-init Emit plumbing.
type ResumeOutcome struct {
	Env      *execenv.LocalExecutionEnvironment
	Warnings []string
}

// AnchorGoneError reports that the session's recorded working directory no
// longer exists.
type AnchorGoneError struct{ Path string }

func (e *AnchorGoneError) Error() string {
	return fmt.Sprintf(
		"session working directory %s no longer exists; re-anchor the session to an existing directory (for example the main checkout) or run git worktree operations from the main checkout",
		e.Path)
}

// TestSeams holds optional per-session failure injection hooks from session
// configuration. All fields are zero in production.
type TestSeams struct {
	UseControlPolicy       func(*execenv.LocalExecutionEnvironment, string) error
	EnterWorktree          func(string, bool) error
	EnterWorktreeAfterSwap func()
	WriteSidecar           func(string, string, Sidecar) error
	DeleteSidecar          func(string, string) error
	UpdateSidecar          func(string, string, func(*Sidecar)) error
	BeforeLaneLockRewrite  func(string)
	GitRunner              func(context.Context, execenv.ExecutionEnvironment) GitRunner
}

// Deps holds immutable per-session configuration and concrete collaborators.
type Deps struct {
	SessionID     string
	WorktreeDir   string
	RendezvousDir string
	IsSubagent    bool
	Now           func() time.Time
	RecordsRoot   func(stateDir string, project identifier.Project) (string, error)
	CleanupBudget func(closeCtx context.Context) time.Duration
	EndScratch    func(execenv.ExecutionEnvironment)
	Seams         TestSeams
}

// Host supplies only the session-level boundaries worktree operations cannot
// perform directly. Session owns s.mu, s.env, envWork, disposeWG, sweepWG,
// delegateController, subagents, and jobManager.
type Host interface {
	Snapshot() OccupancySnapshot
	ApplyTransition(t Transition) error
	SetGitVersionOK()
	LiveWorkUnder(path, ignoredDelegateID string) []string
	EmitWarning(message string)
	CleanupContext() context.Context
	RunEnvWork(label string, fn func(relabel func(string)))
}

// Runtime coordinates occupancy and manage_worktree operations using immutable
// Deps and the 7-method zero-lock Host interface.
type Runtime struct {
	deps Deps
	host Host
}

// NewRuntime builds a Runtime bound to deps and host.
func NewRuntime(deps Deps, host Host) Runtime {
	return Runtime{deps: deps, host: host}
}

// Snapshot reads Occupant fields together with the caller's active env and
// stateDir. Callers hold Session.mu.
func (o *Occupant) Snapshot(active *execenv.LocalExecutionEnvironment, stateDir string) OccupancySnapshot {
	return OccupancySnapshot{
		ActiveEnv:      active,
		StateDir:       stateDir,
		RestoreEnv:     o.restoreEnv,
		CurrentPath:    o.currentPath,
		CurrentManaged: o.currentManaged,
		GitVersionOK:   o.gitVersionOK,
		RendezvousDir:  o.Seams.RendezvousDir,
	}
}

// Lane returns the occupied lane view using activeDir. Callers hold Session.mu.
func (o *Occupant) Lane(activeDir string) Lane {
	restoreRoot := ""
	if o.restoreEnv != nil {
		restoreRoot = o.restoreEnv.WorkingDirectory()
	}
	lane := Lane{
		Path:        o.currentPath,
		Managed:     o.currentManaged,
		RestoreRoot: restoreRoot,
	}
	if lane.Path != "" {
		lane.Dir = DirectoryInLane(activeDir, lane.Path)
	}
	return lane
}

// RestoreEnv returns the parked pre-worktree environment. Callers hold Session.mu.
func (o *Occupant) RestoreEnv() *execenv.LocalExecutionEnvironment { return o.restoreEnv }

// CurrentPath returns the occupied worktree path. Callers hold Session.mu.
func (o *Occupant) CurrentPath() string { return o.currentPath }

// CurrentManaged reports whether the occupied path is managed. Callers hold Session.mu.
func (o *Occupant) CurrentManaged() bool { return o.currentManaged }

// GitVersionOK reports whether the git version preflight succeeded. Callers hold Session.mu.
func (o *Occupant) GitVersionOK() bool { return o.gitVersionOK }

// SetGitVersionOK records the git version preflight result. Callers hold Session.mu.
func (o *Occupant) SetGitVersionOK(ok bool) { o.gitVersionOK = ok }

// ApplyTransition applies an env-swap occupancy transition. Callers hold Session.mu.
func (o *Occupant) ApplyTransition(t Transition) {
	if t.ClearRestore {
		o.restoreEnv = nil
	} else if t.SaveRestore {
		o.restoreEnv = t.RestoreEnv
	}
	o.currentPath = t.CurrentPath
	o.currentManaged = t.CurrentManaged
}

// SetCurrent records the occupied path and managed flag. Callers hold Session.mu.
func (o *Occupant) SetCurrent(path string, managed bool) {
	o.currentPath = path
	o.currentManaged = managed
}

// Reset replaces all mutable occupancy fields. Callers hold Session.mu or own
// the session exclusively during construction/tests.
func (o *Occupant) Reset(path string, managed bool, restore *execenv.LocalExecutionEnvironment) {
	o.currentPath = path
	o.currentManaged = managed
	o.restoreEnv = restore
}

// OwnerProbeFor constructs an OwnerProbe from snapshot, configured fallback,
// envvar, and rendezvous default directory.
func OwnerProbeFor(sessionID, stateDir, seamDir, cfgDir string) OwnerProbe {
	probe := OwnerProbe{
		SessionID:     sessionID,
		StateDir:      stateDir,
		RendezvousDir: seamDir,
	}
	if probe.RendezvousDir == "" {
		probe.RendezvousDir = cfgDir
	}
	if probe.RendezvousDir == "" {
		probe.RendezvousDir = envvars.EVENERRunDir.Getenv()
	}
	if probe.RendezvousDir == "" {
		probe.RendezvousDir, _ = rendezvous.DefaultDir()
	}
	return probe
}

// OwnerProbe returns the session's OwnerProbe from a locked occupancy snapshot.
func (r Runtime) OwnerProbe() OwnerProbe {
	snap := r.host.Snapshot()
	return OwnerProbeFor(r.deps.SessionID, snap.StateDir, snap.RendezvousDir, r.deps.RendezvousDir)
}

// OpLabel names a manage_worktree call for a close-fence warning.
func OpLabel(operation string, args map[string]any) string {
	label := "manage_worktree " + operation
	for _, key := range []string{"name", "path", "id"} {
		if target, ok := args[key].(string); ok && strings.TrimSpace(target) != "" {
			return label + " " + strings.TrimSpace(target)
		}
	}
	return label
}

func (r Runtime) now() time.Time {
	if r.deps.Now != nil {
		return r.deps.Now()
	}
	return time.Now()
}

func (r Runtime) endScratch(env execenv.ExecutionEnvironment) {
	if r.deps.EndScratch != nil {
		r.deps.EndScratch(env)
		return
	}
	if local, ok := env.(*execenv.LocalExecutionEnvironment); ok && local != nil {
		_ = local.DisposeSessionScratch()
	}
}

func (r Runtime) useControlPolicy(env *execenv.LocalExecutionEnvironment, root string) error {
	if r.deps.Seams.UseControlPolicy != nil {
		return r.deps.Seams.UseControlPolicy(env, root)
	}
	return env.UseControlPolicy(root)
}

// WriteSidecar writes a new sidecar exclusively, routing through the configured test seam when set.
func (r Runtime) WriteSidecar(dir, name string, sc Sidecar) error {
	if r.deps.Seams.WriteSidecar != nil {
		return r.deps.Seams.WriteSidecar(dir, name, sc)
	}
	return WriteSidecarExcl(dir, name, sc)
}

// DeleteSidecar deletes a sidecar, routing through the configured test seam when set.
func (r Runtime) DeleteSidecar(dir, name string) error {
	if r.deps.Seams.DeleteSidecar != nil {
		return r.deps.Seams.DeleteSidecar(dir, name)
	}
	return DeleteSidecar(dir, name)
}

// UpdateSidecar updates a sidecar in place, routing through the configured test seam when set.
func (r Runtime) UpdateSidecar(dir, name string, mutate func(*Sidecar)) error {
	if r.deps.Seams.UpdateSidecar != nil {
		return r.deps.Seams.UpdateSidecar(dir, name, mutate)
	}
	return UpdateSidecar(dir, name, mutate)
}

// NewGitRunner returns the porcelain-caching lifecycle GitRunner.
func (r Runtime) NewGitRunner(ctx context.Context, env execenv.ExecutionEnvironment) GitRunner {
	if scripted := r.deps.Seams.GitRunner; scripted != nil {
		return CachePorcelain(scripted(ctx, env))
	}
	return CachePorcelain(NewGitRunner(ctx, env))
}

// ControlEnv returns a local env rooted at mainRepoRoot under the control
// sandbox policy.
func (r Runtime) ControlEnv(mainRepoRoot string) (*execenv.LocalExecutionEnvironment, error) {
	local := r.host.Snapshot().ActiveEnv
	if local == nil {
		return nil, ErrLocalEnvRequired
	}
	control := local.WithWorkingDirectory(mainRepoRoot)
	if err := control.SandboxReRootError(); err != nil {
		return nil, err
	}
	if err := r.useControlPolicy(control, mainRepoRoot); err != nil {
		return nil, err
	}
	return control, nil
}

// ControlRun builds a GitRunner over a fresh control env rooted at mainRepoRoot.
func (r Runtime) ControlRun(ctx context.Context, mainRepoRoot string) (GitRunner, *execenv.LocalExecutionEnvironment, func(), error) {
	control, err := r.ControlEnv(mainRepoRoot)
	if err != nil {
		return nil, nil, nil, err
	}
	return r.NewGitRunner(ctx, control), control, func() { r.endScratch(control) }, nil
}

// CleanupRun is ControlRun bound to a fresh context sized by CleanupBudget.
func (r Runtime) CleanupRun(mainRepoRoot string) (GitRunner, *execenv.LocalExecutionEnvironment, func(), error) {
	budget := time.Duration(GitTimeoutMS) * time.Millisecond
	if r.deps.CleanupBudget != nil {
		budget = r.deps.CleanupBudget(r.host.CleanupContext())
	}
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	run, control, dispose, err := r.ControlRun(ctx, mainRepoRoot)
	if err != nil {
		cancel()
		return nil, nil, nil, err
	}
	return run, control, func() { cancel(); dispose() }, nil
}

// EnsureGitVersion runs the once-per-session git-version preflight.
func (r Runtime) EnsureGitVersion(run GitRunner) error {
	if r.host.Snapshot().GitVersionOK {
		return nil
	}
	if err := CheckGitVersion(run); err != nil {
		return fmt.Errorf("manage_worktree create: %w", err)
	}
	r.host.SetGitVersionOK()
	return nil
}

// LeaveCurrent unlocks the managed worktree the session currently occupies, if any.
func (r Runtime) LeaveCurrent(run GitRunner) error {
	oldPath := r.host.Snapshot().CurrentPath
	if oldPath == "" {
		return nil
	}
	entry, err := ReadEntry(run, oldPath)
	if err != nil {
		return fmt.Errorf("manage_worktree: inspecting the current worktree lock: %w", err)
	}
	return leaveWorktree(run, entry.Occupancy(oldPath, r.deps.SessionID))
}

// LeaveCurrentFromPorcelain unlocks the currently occupied worktree using an
// already-read porcelain listing.
func (r Runtime) LeaveCurrentFromPorcelain(run GitRunner, porcelain []PorcelainEntry) error {
	oldPath := r.host.Snapshot().CurrentPath
	if oldPath == "" {
		return nil
	}
	entry, _ := EntryAt(porcelain, oldPath)
	return leaveWorktree(run, entry.Occupancy(oldPath, r.deps.SessionID))
}

func leaveWorktree(run GitRunner, lock Occupancy) error {
	if err := lock.Leave(run); err != nil {
		return fmt.Errorf("manage_worktree: unlocking the current worktree: %w", err)
	}
	return nil
}

// OccupiesManagedLane reports whether path is the managed lane this session is
// standing in (recorded current path or active env root under path).
func (r Runtime) OccupiesManagedLane(path string) bool {
	snap := r.host.Snapshot()
	target := CanonicalOrClean(path)
	if snap.CurrentPath != "" && CanonicalOrClean(snap.CurrentPath) == target {
		return true
	}
	return snap.ActiveEnv != nil && identifier.PathUnder(CanonicalOrClean(snap.ActiveEnv.WorkingDirectory()), target)
}

// ResolveState snapshots occupancy fields and resolves the canonical Project
// and records root outside Session.mu.
func (r Runtime) ResolveState(allowAnchorFallback bool) State {
	snap := r.host.Snapshot()
	st := State{
		Env:             snap.ActiveEnv,
		RestoreEnv:      snap.RestoreEnv,
		CurrentWorktree: snap.CurrentPath,
		CurrentManaged:  snap.CurrentManaged,
	}
	if snap.ActiveEnv == nil {
		return st
	}
	resolveEnv, resolvePath := snap.ActiveEnv, snap.ActiveEnv.WorkingDirectory()
	if !DirectoryExists(resolvePath) {
		restoreRoot := ""
		if snap.RestoreEnv != nil {
			restoreRoot = snap.RestoreEnv.WorkingDirectory()
		}
		if !allowAnchorFallback || restoreRoot == "" || !DirectoryExists(restoreRoot) {
			st.Err = &AnchorGoneError{Path: resolvePath}
			return st
		}
		resolveEnv, resolvePath = snap.RestoreEnv, restoreRoot
	}
	project, err := ResolveProject(resolveEnv, resolvePath)
	if err != nil {
		st.Err = err
		return st
	}
	st.Project = project
	if ProjectIsGitCheckout(project) {
		st.MainRepoRoot = project.CanonicalPath
		st.RecordsRoot, st.Err = r.deps.RecordsRoot(snap.StateDir, project)
	}
	return st
}

// LifecyclePrelude runs the shared entry checks for lifecycle operations.
func (r Runtime) LifecyclePrelude(op string, allowAnchorFallback bool) (State, error) {
	st := r.ResolveState(allowAnchorFallback)
	if err := st.ResolutionError(op); err != nil {
		return st, err
	}
	if st.Env == nil {
		return st, ErrLocalEnvRequired
	}
	if st.MainRepoRoot == "" {
		return st, fmt.Errorf("manage_worktree %s: not in a git repository", op)
	}
	return st, nil
}

// AnchorGone returns AnchorGoneError when the active local working directory is gone.
func (r Runtime) AnchorGone() error {
	local := r.host.Snapshot().ActiveEnv
	if local == nil {
		return nil
	}
	anchor := local.WorkingDirectory()
	if DirectoryExists(anchor) {
		return nil
	}
	return &AnchorGoneError{Path: anchor}
}

// Enter swaps the session environment to path and records occupancy.
func (r Runtime) Enter(path string, managed bool) error {
	if hook := r.deps.Seams.EnterWorktree; hook != nil {
		if err := hook(path, managed); err != nil {
			return err
		}
	}
	snap := r.host.Snapshot()
	if snap.ActiveEnv == nil {
		return nil
	}
	next := snap.ActiveEnv.WithWorkingDirectory(path)
	if err := next.SandboxReRootError(); err != nil {
		return err
	}
	t := Transition{
		Next:           next,
		SaveRestore:    snap.RestoreEnv == nil,
		RestoreEnv:     snap.ActiveEnv,
		CurrentPath:    path,
		CurrentManaged: managed,
	}
	if err := r.host.ApplyTransition(t); err != nil {
		return err
	}
	if hook := r.deps.Seams.EnterWorktreeAfterSwap; hook != nil {
		hook()
	}
	return nil
}

// Exit restores the saved pre-worktree environment and clears occupancy.
func (r Runtime) Exit() (string, bool, error) {
	restore := r.host.Snapshot().RestoreEnv
	if restore == nil {
		return "", false, nil
	}
	if err := r.host.ApplyTransition(Transition{Next: restore, ClearRestore: true}); err != nil {
		return "", false, err
	}
	return restore.WorkingDirectory(), true, nil
}

// AdoptLane computes the Occupant state for an inherited lane before publishing
// a replacement session.
func (r Runtime) AdoptLane(env execenv.ExecutionEnvironment, lane Lane, occ *Occupant) error {
	path := strings.TrimSpace(lane.Path)
	if path == "" {
		return nil
	}
	canonical := CanonicalOrClean(path)
	restoreRoot := strings.TrimSpace(lane.RestoreRoot)
	if restoreRoot == "" {
		if project, err := ResolveProject(env, canonical); err == nil {
			restoreRoot = project.CanonicalPath
		}
	}
	var restore *execenv.LocalExecutionEnvironment
	if local, ok := env.(*execenv.LocalExecutionEnvironment); ok &&
		restoreRoot != "" && CanonicalOrClean(restoreRoot) != canonical {
		restore = local.WithWorkingDirectory(restoreRoot)
		if err := restore.SandboxReRootError(); err != nil {
			return err
		}
	}
	occ.Reset(canonical, lane.Managed, restore)
	return nil
}

// TransferLaneTo rewrites this session's managed-lane occupancy marker to
// newSessionID and returns an undo function.
func (r Runtime) TransferLaneTo(newSessionID string) (func(), error) {
	newSessionID = strings.TrimSpace(newSessionID)
	if newSessionID == "" {
		return nil, errors.New("replacement session id is required")
	}
	st := r.ResolveState(false)
	if st.Err != nil {
		return nil, st.Err
	}
	if st.CurrentWorktree == "" || st.MainRepoRoot == "" || !st.CurrentManaged {
		return nil, nil
	}
	path := st.CurrentWorktree
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(GitTimeoutMS)*time.Millisecond)
	defer cancel()
	run, files, done, err := r.ControlRun(ctx, st.MainRepoRoot)
	if err != nil {
		return nil, err
	}
	defer done()
	entry, err := ReadEntry(run, path)
	if err != nil {
		return nil, fmt.Errorf("inspect the lane lock: %w", err)
	}
	if entry.LockState(r.deps.SessionID, "") != OwnSession {
		return nil, nil
	}
	oldMarker := FormatSessionMarker(r.deps.SessionID)
	newMarker := FormatSessionMarker(newSessionID)
	if err := RewriteLaneLock(files, path, oldMarker, newMarker, r.deps.Seams.BeforeLaneLockRewrite); err != nil {
		return nil, fmt.Errorf("rewrite the lane lock for the replacement: %w", err)
	}
	return func() {
		_, undoFiles, undoDone, err := r.CleanupRun(st.MainRepoRoot)
		if err != nil {
			return
		}
		defer undoDone()
		_ = RewriteLaneLock(undoFiles, path, newMarker, oldMarker, r.deps.Seams.BeforeLaneLockRewrite)
	}, nil
}

// ResumeReentry re-enters a persisted active worktree before initSessionState
// runs, mutating occ directly (pre-init construction) and returning the new env
// and any warnings to buffer.
func (r Runtime) ResumeReentry(env execenv.ExecutionEnvironment, stateDir string, worktreePath string, managed bool, restoreRoot string, envWorkingDir string, occ *Occupant) (ResumeOutcome, error) {
	path := strings.TrimSpace(worktreePath)
	if path == "" {
		return ResumeOutcome{}, nil
	}
	local, ok := env.(*execenv.LocalExecutionEnvironment)
	if !ok {
		return ResumeOutcome{}, nil
	}
	restoreRoot = strings.TrimSpace(restoreRoot)
	target := filepath.Clean(path)
	var outcome ResumeOutcome

	reroot := func(dir string) (*execenv.LocalExecutionEnvironment, error) {
		next := local.WithWorkingDirectory(dir)
		if err := next.SandboxReRootError(); err != nil {
			return nil, fmt.Errorf("sandbox re-root refused for %s: %w", dir, err)
		}
		if err := next.ContinueAppsDir(local); err != nil {
			return nil, err
		}
		next.AdoptSessionScratch(local)
		return next, nil
	}

	notice := func(reason string) {
		if restoreRoot != "" {
			if info, err := os.Stat(restoreRoot); err != nil || !info.IsDir() {
				reason += fmt.Sprintf("; staying in %s because the recorded restore root %s is gone",
					local.WorkingDirectory(), restoreRoot)
			} else {
				next, err := reroot(restoreRoot)
				if next != nil {
					outcome.Env = next
					reason += "; resuming at " + restoreRoot
				}
				if err != nil {
					outcome.Warnings = append(outcome.Warnings, err.Error())
				}
			}
		}
		outcome.Warnings = append(outcome.Warnings, reason)
	}

	if !CheckoutPresent(target) {
		notice(fmt.Sprintf("previous working directory %s no longer exists", target))
		return outcome, nil
	}
	rootedAtTarget := local.WithWorkingDirectory(target)
	defer func() { _ = rootedAtTarget.DisposeSessionScratch() }()
	project, err := identifier.ResolveProjectWith(target, execenv.NewProjectResolver(rootedAtTarget))
	if err != nil {
		notice(fmt.Sprintf("previous working directory %s is no longer part of a git repository (%v)", target, err))
		return outcome, nil
	}
	mainRoot := project.CanonicalPath
	controlEnv := local.WithControlPolicy(mainRoot)
	defer func() { _ = controlEnv.DisposeSessionScratch() }()
	run := r.NewGitRunner(context.Background(), controlEnv)
	if managed {
		recordsRoot, rootErr := r.deps.RecordsRoot(stateDir, project)
		if rootErr != nil {
			notice(fmt.Sprintf("previous managed worktree %s could not be resolved (%v)", target, rootErr))
			return outcome, nil
		}
		canonicalTarget := CanonicalOrClean(target)
		owned := ReadIndex(run, recordsRoot, project, r.deps.WorktreeDir)
		if !owned.Records(canonicalTarget) {
			notice(fmt.Sprintf("previous managed worktree %s is not one of this project's managed worktrees", target))
			return outcome, nil
		}
		target = canonicalTarget
	}

	entries, err := ReadPorcelain(run)
	if err != nil {
		notice(fmt.Sprintf("previous working directory %s could not be verified as a worktree (%v)", target, err))
		return outcome, nil
	}
	var entry PorcelainEntry
	registered := false
	for _, e := range entries {
		if CanonicalOrClean(e.Path) == target {
			entry = e
			registered = true
			break
		}
	}
	if !registered {
		notice(fmt.Sprintf("previous working directory %s is no longer a registered worktree", target))
		return outcome, nil
	}

	if managed {
		switch Decide(EvResumeReenter, entry.LockState(r.deps.SessionID, "")) {
		case ActLock:
			marker := FormatSessionMarker(r.deps.SessionID)
			if _, err := run("worktree", "lock", "--reason", marker, target); err != nil {
				notice(fmt.Sprintf("failed to re-lock previous worktree %s (%v)", target, err))
				return outcome, nil
			}
		case ActAdopt:
		default:
			occupant := entry.LockReason
			if occupant == "" {
				occupant = "an unknown owner"
			}
			notice(fmt.Sprintf("previous worktree %s is now locked by %s", target, occupant))
			return outcome, nil
		}
	}

	reentered, err := reroot(DirectoryInLane(envWorkingDir, target))
	if err != nil {
		return outcome, err
	}
	outcome.Env = reentered
	var parked *execenv.LocalExecutionEnvironment
	if restoreRoot != "" {
		candidate := local.WithWorkingDirectory(restoreRoot)
		if err := candidate.SandboxReRootError(); err != nil {
			outcome.Warnings = append(outcome.Warnings, fmt.Sprintf(
				"could not prepare a confined restore environment at %s (%v); leaving the worktree stays unavailable rather than running unconfined",
				restoreRoot, err))
		} else {
			parked = candidate
		}
	}
	occ.Reset(target, managed, parked)
	return outcome, nil
}

// InitInsideLock applies the idempotent EvInitInside lock rule for a root
// session launched inside a managed worktree, returning warnings to buffer and
// the lane to record (empty when nothing was entered).
func (r Runtime) InitInsideLock() (lane string, warnings []string) {
	if r.deps.IsSubagent {
		return "", nil
	}
	snap := r.host.Snapshot()
	if snap.CurrentPath != "" || snap.ActiveEnv == nil {
		return "", nil
	}
	local := snap.ActiveEnv
	activeRoot := CanonicalOrClean(local.WorkingDirectory())
	project, err := identifier.ResolveProjectWith(activeRoot, execenv.NewProjectResolver(local))
	if err != nil {
		return "", []string{fmt.Sprintf("could not resolve the session's project; managed worktree occupancy was not checked: %v", err)}
	}
	if !ProjectIsGitCheckout(project) {
		return "", nil
	}
	recordsRoot, err := r.deps.RecordsRoot(snap.StateDir, project)
	if err != nil {
		return "", []string{fmt.Sprintf("could not resolve managed worktree state: %v", err)}
	}
	controlEnv := local.WithControlPolicy(project.CanonicalPath)
	defer func() { _ = controlEnv.DisposeSessionScratch() }()
	run := r.NewGitRunner(context.Background(), controlEnv)
	lane, ok := ReadIndex(run, recordsRoot, project, r.deps.WorktreeDir).LaneHolding(activeRoot)
	if !ok {
		return "", nil
	}
	entry, err := ReadEntry(run, lane)
	if err != nil {
		return "", []string{fmt.Sprintf("could not inspect the lock on worktree %s at session start: %v", lane, err)}
	}
	switch Decide(EvInitInside, entry.LockState(r.deps.SessionID, "")) {
	case ActLock:
		marker := FormatSessionMarker(r.deps.SessionID)
		if _, err := run("worktree", "lock", "--reason", marker, lane); err != nil {
			return "", []string{fmt.Sprintf("failed to lock worktree %s at session start: %v", lane, err)}
		}
	case ActAdopt:
	case ActWarnCoOccupy:
		occupant := entry.LockReason
		if occupant == "" {
			occupant = "an unknown owner"
		}
		warnings = append(warnings, fmt.Sprintf("session started inside worktree %s, which is locked by %s; continuing and co-occupying it", lane, occupant))
	}
	return lane, warnings
}

// IsolationLane names one stable worktree-isolated delegate lane.
type IsolationLane struct {
	DelegateID      string
	Path            string
	Branch          string
	KeepBranch      bool
	MarkerSessionID string
}

// DowngradePolicy selects how a late-dirty remove refusal is handled during
// close-time or live delegate-lane disposal.
type DowngradePolicy int

const (
	DowngradeRelockKeep DowngradePolicy = iota
	DowngradeUnlockKeep
)

// LaneDisposalOutcome classifies the result of unchanged-lane disposal mechanics.
type LaneDisposalOutcome int

const (
	LaneDisposed LaneDisposalOutcome = iota
	LaneKept
	LaneDeclined
)

// TouchSidecar rewrites the lane's sidecar in place (identical content, fresh
// mtime) so P3's grace keys on a recent timestamp for a KEPT lane.
func TouchSidecar(metaDir, delegateID string) {
	_ = UpdateSidecar(metaDir, delegateID, func(*Sidecar) {})
}

// ReLockOutcome is the result of one lane's resume re-lock attempt.
type ReLockOutcome int

const (
	ReLockDone ReLockOutcome = iota
	ReLockSkipped
	ReLockFailed
)

// DelegateLaneLockPlan is the EvDelegateRevive decision for one isolation lane.
type DelegateLaneLockPlan int

const (
	DelegateLaneGone DelegateLaneLockPlan = iota
	DelegateLaneNoRepo
	DelegateLaneUnlocked
	DelegateLaneUnrecorded
	DelegateLaneAdopt
	DelegateLaneRefuse
	DelegateLaneUnverifiable
)

// InspectDelegateLaneLock classifies one isolation lane's git lock through
// Decide(EvDelegateRevive, ...).
func (r Runtime) InspectDelegateLaneLock(local *execenv.LocalExecutionEnvironment, lane IsolationLane) (DelegateLaneLockPlan, error) {
	lanePath := filepath.Clean(lane.Path)
	if _, err := os.Stat(filepath.Join(lanePath, ".git")); err != nil {
		return DelegateLaneGone, nil
	}
	stateDir := r.host.Snapshot().StateDir
	controlEnv, _, done, ok := LaneControlEnv(local, stateDir, lanePath)
	if !ok {
		return DelegateLaneNoRepo, nil
	}
	defer done()
	run := r.NewGitRunner(context.Background(), controlEnv)
	entry, lsErr := ReadEntry(run, lanePath)
	if lsErr != nil {
		return DelegateLaneUnverifiable, lsErr
	}
	st := entry.LockState(r.deps.SessionID, lane.DelegateID)
	switch Decide(EvDelegateRevive, st) {
	case ActLock:
		_, _, err := LaneRecord(stateDir, filepath.Base(lanePath), lanePath)
		switch {
		case err == nil:
			return DelegateLaneUnlocked, nil
		case os.IsNotExist(err), errors.Is(err, ErrCorruptSidecar):
			return DelegateLaneUnrecorded, nil
		}
		return DelegateLaneUnverifiable, err
	case ActAdopt:
		return DelegateLaneAdopt, nil
	default:
		return DelegateLaneRefuse, nil
	}
}

// LockDelegateLane takes the evener:dlg: marker on an unlocked lane.
func (r Runtime) LockDelegateLane(local *execenv.LocalExecutionEnvironment, lane IsolationLane) error {
	lanePath := filepath.Clean(lane.Path)
	controlEnv, _, done, ok := LaneControlEnv(local, r.host.Snapshot().StateDir, lanePath)
	if !ok {
		return errors.New("delegate lane is no longer part of a git repository")
	}
	defer done()
	run := r.NewGitRunner(context.Background(), controlEnv)
	_, err := run("worktree", "lock", "--reason", FormatDelegateMarker(lane.DelegateID, lane.MarkerSessionID), lanePath)
	return err
}

// ReLockOwnLane re-takes this session's evener:dlg: lock on one undisposed lane.
func (r Runtime) ReLockOwnLane(local *execenv.LocalExecutionEnvironment, lane IsolationLane) ReLockOutcome {
	plan, inspectErr := r.InspectDelegateLaneLock(local, lane)
	if inspectErr != nil {
		return ReLockFailed
	}
	switch plan {
	case DelegateLaneAdopt:
		return ReLockDone
	case DelegateLaneGone, DelegateLaneNoRepo, DelegateLaneUnrecorded, DelegateLaneRefuse:
		return ReLockSkipped
	case DelegateLaneUnlocked:
		if err := r.LockDelegateLane(local, lane); err != nil {
			return ReLockFailed
		}
		return ReLockDone
	default:
		return ReLockFailed
	}
}

// ReviveRevalidateDelegateLane re-establishes the evener:dlg: marker before
// revival hands the lane back to a child runtime.
func (r Runtime) ReviveRevalidateDelegateLane(local *execenv.LocalExecutionEnvironment, lane IsolationLane) error {
	plan, inspectErr := r.InspectDelegateLaneLock(local, lane)
	if inspectErr != nil {
		return fmt.Errorf("revalidating delegate lane %s at %s: %w", lane.DelegateID, lane.Path, inspectErr)
	}
	switch plan {
	case DelegateLaneAdopt, DelegateLaneUnrecorded:
		return nil
	case DelegateLaneGone:
		return fmt.Errorf("delegate lane %s at %s is gone; refusing revival into a removed checkout", lane.DelegateID, lane.Path)
	case DelegateLaneUnlocked:
		if err := r.LockDelegateLane(local, lane); err != nil {
			if recheck, reErr := r.InspectDelegateLaneLock(local, lane); reErr == nil && recheck == DelegateLaneAdopt {
				return nil
			}
			return fmt.Errorf("re-locking delegate lane %s at %s before revival: %w", lane.DelegateID, lane.Path, err)
		}
		return nil
	case DelegateLaneRefuse:
		return fmt.Errorf("delegate lane %s at %s is %w; refusing revival into a checkout this session does not own", lane.DelegateID, lane.Path, ErrDelegateLaneHeld)
	case DelegateLaneNoRepo:
		return fmt.Errorf("delegate lane %s at %s is no longer part of a git repository; refusing revival", lane.DelegateID, lane.Path)
	default:
		return fmt.Errorf("revalidating delegate lane %s at %s: unverifiable lock state", lane.DelegateID, lane.Path)
	}
}

// UnlockOwnManagedAtClose releases every managed worktree this session's own
// marker still holds on a clean close, using the caller-provided release budget.
func (r Runtime) UnlockOwnManagedAtClose(releaseBudget time.Duration) {
	st := r.ResolveState(false)
	if st.Env == nil || st.MainRepoRoot == "" || st.RecordsRoot == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), releaseBudget)
	defer cancel()
	run, _, done, err := r.ControlRun(ctx, st.MainRepoRoot)
	if err != nil {
		return
	}
	defer done()
	owned := ReadIndex(run, st.RecordsRoot, st.Project, r.deps.WorktreeDir)
	porcelain, err := ReadPorcelain(run)
	if err != nil {
		r.host.EmitWarning(fmt.Sprintf("unlocking own worktree locks under %s at close failed: %v", owned.CreateDir, err))
		return
	}
	for _, e := range owned.Entries(porcelain) {
		if e.Record == nil {
			continue
		}
		if err := e.Occupancy(e.Path, r.deps.SessionID).Leave(run); err != nil {
			r.host.EmitWarning(fmt.Sprintf("unlocking own worktree %s at close failed: %v", e.Path, err))
		}
	}
}
