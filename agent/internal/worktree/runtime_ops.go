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
	"primeradiant.com/evener/identifier"
)

// CreateResult is what a successful create returns.
type CreateResult struct {
	Path     string
	Branch   string
	BaseSHA  string
	MainRoot string
}

// SwitchResult is what a successful switch returns.
type SwitchResult struct {
	Path   string
	Branch string
	NoOp   bool
}

// ExitResult is what a successful exit returns.
type ExitResult struct {
	RestoredRoot string
	LeftPath     string
	Warning      string
}

// RemoveResult is what a successful remove returns.
type RemoveResult struct {
	Path             string
	Branch           string
	BranchDeleted    bool
	BranchKeptReason string
	Warning          string
}

// AdoptResult is what a successful adopt returns.
type AdoptResult struct {
	Path    string
	Name    string
	Branch  string
	BaseSHA string
}

// ListEntry is one worktree in the manage_worktree list result.
type ListEntry struct {
	Name           string
	Path           string
	Branch         string
	Current        bool
	Locked         bool
	LockReason     string
	Prunable       bool
	PrunableReason string

	HasMetadata    bool
	CreatorSession string
	DelegateID     string
	CreatedAt      string
	AgeSeconds     float64

	Dirty              bool
	DirtyUnknown       bool
	BaseSHA            string
	AheadCommits       int
	AheadUnknown       bool
	MergeTarget        string
	Merged             bool
	MergedArm          string
	MergeTargetUnknown bool
}

// ListResult holds the paged results and metadata of a list operation.
type ListResult struct {
	Entries        []ListEntry
	Unmanaged      []ListEntry
	TotalEntries   int
	TotalUnmanaged int
	Truncated      bool
	NextOffset     int
}

// SweepEntry is one worktree or sidecar the sweep touched or skipped.
type SweepEntry struct {
	Name            string
	Path            string
	WorktreeRemoved bool
	BranchRemoved   bool
	SidecarRemoved  bool
	Reason          string
}

// SweepResult is the outcome of the sweep operation.
type SweepResult struct {
	Removed            []SweepEntry
	Skipped            []SweepEntry
	Unlocked           []SweepEntry
	RegistryPruned     bool
	RegistrySkipReason string
}

// DisposeResult is the outcome of a delegate lane dispose operation.
type DisposeResult struct {
	DelegateID      string
	Path            string
	Branch          string
	AlreadyDisposed bool
	Kept            bool
	KeptReason      string
	WorktreeRemoved bool
	BranchDeleted   bool
	SidecarRemoved  bool
	Warning         string
}

// UnlockResult is the outcome of a delegate lane unlock operation.
type UnlockResult struct {
	DelegateID string
	LanePath   string
	Branch     string
	Message    string
}

// DisposeAlreadyDisposedGone builds the DisposeResult for an already-disposed
// delegate whose lane directory is no longer present.
func DisposeAlreadyDisposedGone(id, lanePath string, scErr error) DisposeResult {
	res := DisposeResult{
		DelegateID:      id,
		Path:            lanePath,
		AlreadyDisposed: true,
	}
	if scErr != nil && !os.IsNotExist(scErr) {
		res.Warning = fmt.Sprintf("delegate %s was already disposed, and its lane at %s is gone, but its sidecar could not be read: %v", id, lanePath, scErr)
	}
	return res
}

// CreateCoreResult carries CreateCore's outputs.
type CreateCoreResult struct {
	Path, Branch, BaseSHA, MainRoot string
	MetaDir                         string
	Project                         identifier.Project
	Run                             GitRunner
	Done                            func()
}

// CreateCore performs the shared git-level portion of managed-worktree creation.
func (r Runtime) CreateCore(ctx context.Context, active *execenv.LocalExecutionEnvironment, name, branch, baseRef string, ev LockEvent, lockReason, errPrefix string, sidecarMutate func(*Sidecar)) (CreateCoreResult, error) {
	activeRoot := active.WorkingDirectory()
	project, err := ResolveProject(active, activeRoot)
	if err != nil {
		return CreateCoreResult{}, fmt.Errorf("%s: resolve project: %w", errPrefix, err)
	}
	if !ProjectIsGitCheckout(project) {
		return CreateCoreResult{}, fmt.Errorf("%s: not in a git repository", errPrefix)
	}
	mr := project.CanonicalPath
	run, controlEnv, done, cerr := r.ControlRun(ctx, mr)
	if cerr != nil {
		return CreateCoreResult{}, cerr
	}
	handedOff := false
	defer func() {
		if !handedOff {
			done()
		}
	}()

	recordsRoot, err := r.deps.RecordsRoot(r.host.Snapshot().StateDir, project)
	if err != nil {
		return CreateCoreResult{}, err
	}
	if _, err := CreationDir(recordsRoot, project, r.deps.WorktreeDir); err != nil {
		return CreateCoreResult{}, fmt.Errorf("%s: %w", errPrefix, err)
	}
	owned := ReadIndex(run, recordsRoot, project, r.deps.WorktreeDir)
	worktreePath := owned.CreationPath(name)
	metaDir := owned.MetaDir
	if err := owned.RequireCreateDirInReach(); err != nil {
		return CreateCoreResult{}, fmt.Errorf("%s: %w", errPrefix, err)
	}
	if verr := ValidateName(name); verr != nil {
		return CreateCoreResult{}, fmt.Errorf("%s: %w", errPrefix, verr)
	}
	if verr := r.EnsureGitVersion(run); verr != nil {
		return CreateCoreResult{}, verr
	}
	if _, verr := run("check-ref-format", "--branch", branch); verr != nil {
		return CreateCoreResult{}, fmt.Errorf("%s: %q is not a valid git branch name", errPrefix, branch)
	}
	baseSHA, err := ResolveBase(run, activeRoot, baseRef)
	if err != nil {
		return CreateCoreResult{}, err
	}
	if BranchExists(run, branch) {
		msg := fmt.Sprintf("%s: branch %q already exists", errPrefix, branch)
		if path, _ := owned.ByName(name); ManagedWorktreeExists(path) {
			msg += "; use manage_worktree switch to enter its worktree"
		}
		return CreateCoreResult{}, errors.New(msg)
	}
	porcelain, err := ReadPorcelain(run)
	if err != nil {
		return CreateCoreResult{}, fmt.Errorf("%s: listing worktrees: %w", errPrefix, err)
	}
	if _, taken := EntryAt(porcelain, worktreePath); taken {
		return CreateCoreResult{}, fmt.Errorf("%s: git already has a worktree at %s", errPrefix, worktreePath)
	}
	mergeTarget := BranchAtRoot(run, activeRoot)
	if mkErr := os.MkdirAll(metaDir, 0o755); mkErr != nil {
		return CreateCoreResult{}, fmt.Errorf("%s: create metadata dir: %w", errPrefix, mkErr)
	}
	if claims, cErr := ListSidecars(metaDir); cErr == nil {
		for _, c := range claims {
			if c.Name != name && c.BranchOrName() == branch {
				return CreateCoreResult{}, fmt.Errorf("%s: branch %q is claimed by worktree %q; run manage_worktree sweep or pick another branch", errPrefix, branch, c.Name)
			}
		}
	} else if !os.IsNotExist(cErr) {
		return CreateCoreResult{}, fmt.Errorf("%s: listing worktree claims: %w", errPrefix, cErr)
	}
	sc := Sidecar{
		Name:           name,
		Path:           CanonicalOrClean(worktreePath),
		Branch:         branch,
		BaseSHA:        baseSHA,
		MergeTarget:    mergeTarget,
		OriginalRoot:   project.CanonicalPath,
		CreatorSession: r.deps.SessionID,
		CreatedAt:      r.now().UTC().Format(time.RFC3339),
	}
	if sidecarMutate != nil {
		sidecarMutate(&sc)
	}
	if werr := r.writeSidecar(metaDir, name, sc); werr != nil {
		if os.IsExist(werr) {
			if corrErr := CorruptStaleReservation(metaDir, name, ReconcileGrace); corrErr != nil {
				return CreateCoreResult{}, fmt.Errorf("%s: worktree %q is reserved by a corrupt sidecar (%w); remove that file to repair", errPrefix, name, corrErr)
			}
			return CreateCoreResult{}, fmt.Errorf("%s: a worktree named %q is already being created", errPrefix, name)
		}
		return CreateCoreResult{}, fmt.Errorf("%s: write sidecar: %w", errPrefix, werr)
	}

	discardLane, err := owned.PrepareCreation(controlEnv, name, ev)
	if err != nil {
		_ = r.deleteSidecar(metaDir, name)
		return CreateCoreResult{}, fmt.Errorf("%s: %w", errPrefix, err)
	}
	if _, addErr := run("worktree", "add", "--lock", "--reason", lockReason, "-b", branch, "--", worktreePath, baseSHA); addErr != nil {
		addErr = fmt.Errorf("%s: git worktree add failed: %w", errPrefix, addErr)
		if err := r.TakeBackFailedAdd(mr, worktreePath, lockReason, branch, metaDir, name); err != nil {
			return CreateCoreResult{}, errors.Join(addErr, fmt.Errorf("taking back the worktree %q: %w", name, err))
		}
		discardLane()
		return CreateCoreResult{}, addErr
	}

	handedOff = true
	return CreateCoreResult{
		Path:     worktreePath,
		Branch:   branch,
		BaseSHA:  baseSHA,
		MainRoot: project.CanonicalPath,
		MetaDir:  metaDir,
		Project:  project,
		Run:      run,
		Done:     done,
	}, nil
}

// TakeBackFailedAdd removes what a failed `git worktree add` left at lanePath.
func (r Runtime) TakeBackFailedAdd(mainRoot, lanePath, lockReason, branch, metaDir, name string) error {
	run, control, done, err := r.CleanupRun(mainRoot)
	if err != nil {
		return err
	}
	defer done()
	porcelain, err := ReadPorcelain(run)
	if err != nil {
		return err
	}
	if entry, registered := EntryAt(porcelain, lanePath); registered && entry.LockReason == lockReason {
		return r.RollbackFresh(run, control, lanePath, branch, metaDir, name)
	}
	return r.deleteSidecar(metaDir, name)
}

// RollbackFresh takes back a just-created, still-empty managed worktree.
func (r Runtime) RollbackFresh(run GitRunner, control *execenv.LocalExecutionEnvironment, lanePath, branch, metaDir, sidecarName string) error {
	var errs []error
	if _, err := run("worktree", "unlock", lanePath); err != nil {
		errs = append(errs, fmt.Errorf("unlocking the lane: %w", err))
	}
	warning, err := RemoveFreshLane(run, control, lanePath, r.endScratch)
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("removing the lane: %w", err))...)
	}
	if warning != "" {
		errs = append(errs, errors.New(warning))
	}
	if _, err := run("branch", "-D", branch); err != nil {
		errs = append(errs, fmt.Errorf("deleting branch %s: %w", branch, err))
	}
	if err := r.deleteSidecar(metaDir, sidecarName); err != nil {
		errs = append(errs, fmt.Errorf("deleting the sidecar: %w", err))
	}
	return errors.Join(errs...)
}

// Adopt sentinels for classifying refusals without matching prose.
var (
	ErrOutsideManagedRoot   = errors.New("outside the managed worktree root")
	ErrDetachedHead         = errors.New("detached HEAD")
	ErrBranchNameMismatch   = errors.New("a managed worktree's directory name must equal its branch name")
	ErrLockedByAnotherOwner = errors.New("locked by another owner")
	ErrAlreadyManaged       = errors.New("already managed")
)

// Adopt converts an unmanaged worktree under the managed root into a managed one.
func (r Runtime) Adopt(ctx context.Context, rawPath string) (AdoptResult, error) {
	st, err := r.LifecyclePrelude("adopt", false)
	if err != nil {
		return AdoptResult{}, err
	}
	canonicalArg, err := filepath.EvalSymlinks(rawPath)
	if err != nil {
		return AdoptResult{}, fmt.Errorf("manage_worktree adopt: path %q does not exist", rawPath)
	}
	canonicalArg = filepath.Clean(canonicalArg)

	run, _, done, err := r.ControlRun(ctx, st.MainRepoRoot)
	if err != nil {
		return AdoptResult{}, err
	}
	defer done()
	porcelain, err := ReadPorcelain(run)
	if err != nil {
		return AdoptResult{}, fmt.Errorf("manage_worktree adopt: listing worktrees: %w", err)
	}
	var entry PorcelainEntry
	found := false
	for _, e := range porcelain {
		cp, evErr := filepath.EvalSymlinks(e.Path)
		if evErr != nil {
			continue
		}
		if filepath.Clean(cp) == canonicalArg {
			entry, found = e, true
			break
		}
	}
	if !found {
		return AdoptResult{}, fmt.Errorf("manage_worktree adopt: %q is not a worktree registered to this repository", rawPath)
	}

	owned := ReadIndex(run, st.RecordsRoot, st.Project, r.deps.WorktreeDir)
	name, record, creationDir := owned.Lookup(canonicalArg)
	if record != nil {
		return AdoptResult{}, fmt.Errorf("manage_worktree adopt: %s is %w as %q; adopt only takes over unmanaged worktrees", entry.Path, ErrAlreadyManaged, name)
	}
	if !creationDir {
		return AdoptResult{}, fmt.Errorf(
			"manage_worktree adopt: %s is %w %s; only worktrees under it can be adopted (you can still switch to it by path)",
			entry.Path, ErrOutsideManagedRoot, owned.CreateDir)
	}
	if verr := ValidateName(name); verr != nil {
		return AdoptResult{}, fmt.Errorf("manage_worktree adopt: %s cannot be adopted: %w", entry.Path, verr)
	}
	branch := strings.TrimPrefix(entry.Branch, "refs/heads/")
	if branch == "" {
		return AdoptResult{}, fmt.Errorf("manage_worktree adopt: %s has a %w; check out branch %q in it first", entry.Path, ErrDetachedHead, name)
	}
	if branch != name {
		return AdoptResult{}, fmt.Errorf(
			"manage_worktree adopt: %s has branch %q checked out but would be managed under the name %q; %w",
			entry.Path, branch, name, ErrBranchNameMismatch)
	}
	if entry.Locked {
		if lockSt := entry.LockState(r.deps.SessionID, ""); lockSt != OwnSession {
			detail := entry.LockReason
			if detail == "" {
				detail = "no reason given"
			}
			return AdoptResult{}, fmt.Errorf(
				"manage_worktree adopt: %s is %w (%s); refusing to claim a worktree someone else occupies",
				entry.Path, ErrLockedByAnotherOwner, detail)
		}
	}

	metaDir := owned.MetaDir
	existing, scErr := ReadSidecar(metaDir, name)
	replacing := scErr == nil
	switch {
	case replacing && !existing.WorktreeRemoved:
		return AdoptResult{}, fmt.Errorf("manage_worktree adopt: %s is %w as %q; adopt only takes over unmanaged worktrees", entry.Path, ErrAlreadyManaged, name)
	case replacing && existing.BranchOrName() != branch:
		return AdoptResult{}, fmt.Errorf("manage_worktree adopt: the name %q belongs to a removed worktree whose branch %q was kept; delete that branch and run sweep first", name, existing.BranchOrName())
	case !replacing && !os.IsNotExist(scErr):
		return AdoptResult{}, fmt.Errorf("manage_worktree adopt: reading metadata: %w", scErr)
	}

	mergeTarget := BranchAtRoot(run, st.MainRepoRoot)
	baseSHA := ""
	if mergeTarget != "" {
		if mb, mbErr := run("merge-base", "refs/heads/"+name, "refs/heads/"+mergeTarget); mbErr == nil {
			baseSHA = strings.TrimSpace(mb)
		}
	}
	if mkErr := os.MkdirAll(metaDir, 0o755); mkErr != nil {
		return AdoptResult{}, fmt.Errorf("manage_worktree adopt: create metadata dir: %w", mkErr)
	}
	sc := Sidecar{
		Name:           name,
		Path:           entry.Path,
		Branch:         branch,
		BaseSHA:        baseSHA,
		MergeTarget:    mergeTarget,
		OriginalRoot:   st.MainRepoRoot,
		CreatorSession: r.deps.SessionID,
		CreatedAt:      r.now().UTC().Format(time.RFC3339),
	}
	werr := scErr
	if replacing {
		werr = r.updateSidecar(metaDir, name, func(rec *Sidecar) { *rec = sc })
	}
	if os.IsNotExist(werr) {
		werr = r.writeSidecar(metaDir, name, sc)
	}
	if werr != nil {
		if os.IsExist(werr) {
			return AdoptResult{}, fmt.Errorf("manage_worktree adopt: %s is already being adopted", entry.Path)
		}
		return AdoptResult{}, fmt.Errorf("manage_worktree adopt: write sidecar: %w", werr)
	}
	return AdoptResult{Path: entry.Path, Name: name, Branch: branch, BaseSHA: baseSHA}, nil
}

// ValidateExitRestoreTarget reports whether the saved restore environment still
// names an existing checkout resolving to the session's project.
func ValidateExitRestoreTarget(st State) error {
	restoreRoot := st.RestoreEnv.WorkingDirectory()
	usable := false
	if DirectoryExists(restoreRoot) {
		project, err := ResolveProject(st.RestoreEnv, restoreRoot)
		usable = err == nil && project.CanonicalPath == st.Project.CanonicalPath
	}
	if usable {
		return nil
	}
	current := st.CurrentWorktree
	if current == "" && st.Env != nil {
		current = st.Env.WorkingDirectory()
	}
	return fmt.Errorf(
		"manage_worktree exit: restore target %s no longer exists or is not a usable worktree of this project; leaving the session in %s. Recreate the restore worktree at %s, or switch to an existing worktree to continue",
		restoreRoot, current, restoreRoot)
}

// ApplyRestoreLandRelockFromPorcelain applies EvRestoreLand to the lane
// restoredRoot sits in and returns the lane to record (empty if not managed)
// plus any co-occupying warning.
func (r Runtime) ApplyRestoreLandRelockFromPorcelain(run GitRunner, restoredRoot string, owned Index, porcelain []PorcelainEntry) (lane string, warning string, err error) {
	lane, ok := owned.LaneHolding(restoredRoot)
	if !ok {
		return "", "", nil
	}
	entry, _ := EntryAt(porcelain, lane)
	warning, err = entry.Occupancy(lane, r.deps.SessionID).Restore(run)
	if err != nil {
		return "", "", err
	}
	return lane, warning, nil
}

// ExitOp performs the exit operation (leave, restore, optional restore-land relock).
func (r Runtime) ExitOp(ctx context.Context, recordLanded func(lane string)) (ExitResult, error) {
	st := r.ResolveState(false)
	if err := st.ResolutionError("exit"); err != nil {
		return ExitResult{}, err
	}
	if st.RestoreEnv == nil {
		return ExitResult{}, errors.New("manage_worktree exit: not in a worktree")
	}
	leftPath := st.CurrentWorktree
	if err := ValidateExitRestoreTarget(st); err != nil {
		return ExitResult{}, err
	}
	var run GitRunner
	var porcelain []PorcelainEntry
	if st.MainRepoRoot != "" {
		rRun, _, done, err := r.ControlRun(ctx, st.MainRepoRoot)
		if err != nil {
			return ExitResult{}, err
		}
		defer done()
		run = rRun
		porcelain, err = ReadPorcelain(run)
		if err != nil {
			return ExitResult{}, fmt.Errorf("manage_worktree: inspecting the current worktree lock: %w", err)
		}
		if err := r.LeaveCurrentFromPorcelain(run, porcelain); err != nil {
			return ExitResult{}, err
		}
	}
	restoredRoot, _, err := r.Exit()
	if err != nil {
		return ExitResult{}, err
	}
	result := ExitResult{RestoredRoot: restoredRoot, LeftPath: leftPath}
	if run != nil {
		owned := ReadIndex(run, st.RecordsRoot, st.Project, r.deps.WorktreeDir)
		lane, warning, err := r.ApplyRestoreLandRelockFromPorcelain(run, restoredRoot, owned, porcelain)
		if err != nil {
			return ExitResult{}, err
		}
		if lane != "" && recordLanded != nil {
			recordLanded(lane)
		}
		result.Warning = warning
	}
	return result, nil
}

// RemoveTarget is the worktree resolved before remove mutates anything.
type RemoveTarget struct {
	State  State
	Name   string
	Owned  Index
	Record Sidecar
	Path   string
}

// ResolveRemoveTarget resolves and confines a managed worktree target by name.
func (r Runtime) ResolveRemoveTarget(st State, run GitRunner, name string) (RemoveTarget, error) {
	owned := ReadIndex(run, st.RecordsRoot, st.Project, r.deps.WorktreeDir)
	path, _ := owned.ByName(name)
	target := filepath.Clean(path)
	_, record, _ := owned.Lookup(target)
	if record == nil || record.Name != name {
		if _, err := ReadSidecar(owned.MetaDir, name); err != nil && !os.IsNotExist(err) {
			return RemoveTarget{}, fmt.Errorf("manage_worktree remove: reading metadata: %w", err)
		}
		return RemoveTarget{}, fmt.Errorf("manage_worktree remove: %s is not a managed worktree", name)
	}
	if err := RequireLaneNotMoved(run, *record, target); err != nil {
		return RemoveTarget{}, fmt.Errorf("manage_worktree remove: %w", err)
	}
	return RemoveTarget{State: st, Name: name, Owned: owned, Record: *record, Path: target}, nil
}

// GuardRemoveDirty runs the remove uncommitted-changes preflight.
func GuardRemoveDirty(run GitRunner, sc Sidecar, target string, forceDirty bool) error {
	if !forceDirty {
		if err := LaneOutOfReach(sc, target); err != nil {
			return fmt.Errorf("manage_worktree remove: %w (use force_dirty to remove anyway)", err)
		}
		if _, err := os.Lstat(target); os.IsNotExist(err) {
			return nil
		}
		clean, offending, err := CleanTree(run, target)
		if err != nil {
			return fmt.Errorf("manage_worktree remove: checking for uncommitted changes: %w", err)
		}
		if !clean {
			return fmt.Errorf("manage_worktree remove: %s has uncommitted changes (use force_dirty to remove anyway):\n%s", target, strings.Join(offending, "\n"))
		}
	}
	return nil
}

// DeleteRemovedBranch executes step 9 of remove and updates result.
func DeleteRemovedBranch(run GitRunner, result *RemoveResult, branch string, sc Sidecar, force, deleteBranch bool) error {
	if !deleteBranch {
		return nil
	}
	tipOut, tipErr := run("rev-parse", "--verify", "refs/heads/"+branch)
	if tipErr != nil {
		result.BranchKeptReason = fmt.Sprintf("branch %q not found: %v", branch, tipErr)
		return nil
	}
	tipSHA := strings.TrimSpace(tipOut)
	passesGate := force
	var evidence string
	if !passesGate {
		if tipSHA == sc.BaseSHA {
			passesGate = true
		} else {
			mr, mErr := Merged(run, tipSHA, sc.MergeTarget, sc.BaseSHA)
			if mErr != nil {
				return fmt.Errorf("manage_worktree remove: checking merge status: %w", mErr)
			}
			switch {
			case mr.Merged:
				passesGate = true
			case mr.TargetUnknown:
				evidence = fmt.Sprintf("branch %q merge target unknown; tip %s not verified merged; re-invoke with force to delete anyway", branch, ShortSHA(tipSHA))
			default:
				evidence = fmt.Sprintf("branch %q is not merged into %s (tip %s); neither ancestry nor patch-equivalence holds; merge first or re-invoke with force to delete anyway", branch, mr.TargetRef, ShortSHA(tipSHA))
			}
		}
	}
	if passesGate {
		if _, err := run("branch", "-D", branch); err != nil {
			result.BranchKeptReason = fmt.Sprintf("git refused to delete branch %q: %v", branch, err)
		} else {
			result.BranchDeleted = true
		}
	} else {
		result.BranchKeptReason = evidence
	}
	return nil
}

// RecordRemovedLane executes step 10 of remove (sidecar deletion or removal mark).
func (r Runtime) RecordRemovedLane(run GitRunner, metaDir, name, branch string, branchDeleted bool) error {
	if branchDeleted {
		if err := r.deleteSidecar(metaDir, name); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("manage_worktree remove: deleting sidecar: %w", err)
		}
		return nil
	}
	tipOut, tipErr := run("rev-parse", "--verify", "refs/heads/"+branch)
	if tipErr == nil {
		tipSHA := strings.TrimSpace(tipOut)
		if err := r.updateSidecar(metaDir, name, func(sc *Sidecar) {
			sc.WorktreeRemoved = true
			sc.TipSHAAtRemoval = tipSHA
		}); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("manage_worktree remove: marking sidecar removed: %w", err)
		}
	}
	return nil
}

const (
	defaultListLimit       = 15
	maxListLimit           = 15
	maxSummaryItemsUnpaged = 10
	maxSummaryItemsPaged   = 5
)

// PartitionListEntries splits entries into managed (with metadata) and unmanaged.
func PartitionListEntries(entries []ListEntry) (managed, unmanaged []ListEntry) {
	for _, e := range entries {
		if e.HasMetadata {
			managed = append(managed, e)
			continue
		}
		unmanaged = append(unmanaged, e)
	}
	return managed, unmanaged
}

// UnmanagedEntryToMap renders an unmanaged list entry to its tool-result shape.
func UnmanagedEntryToMap(e ListEntry) map[string]any {
	return map[string]any{
		"path":            e.Path,
		"branch":          e.Branch,
		"current":         e.Current,
		"locked":          e.Locked,
		"lock_reason":     e.LockReason,
		"prunable":        e.Prunable,
		"prunable_reason": e.PrunableReason,
	}
}

func cappedJoin[T any](items []T, maxItems int, render func(T) string) string {
	capped := len(items) > maxItems
	limit := min(len(items), maxItems)
	parts := make([]string, limit)
	for i := range parts {
		parts[i] = render(items[i])
	}
	joined := strings.Join(parts, "; ")
	if capped {
		joined += fmt.Sprintf("; and %d more", len(items)-maxItems)
	}
	return joined
}

func unmanagedItem(e ListEntry) string {
	branch := e.Branch
	if branch == "" {
		branch = "detached HEAD"
	}
	return fmt.Sprintf("%s (%s)", e.Path, branch)
}

func UnmanagedSummary(unmanaged []ListEntry) string {
	return unmanagedSummary(unmanaged)
}

func UnmanagedSummaryPaged(unmanaged []ListEntry, totalUnmanaged int) string {
	return unmanagedSummaryPaged(unmanaged, totalUnmanaged)
}

func unmanagedSummary(unmanaged []ListEntry) string {
	if len(unmanaged) == 0 {
		return ""
	}
	joined := cappedJoin(unmanaged, maxSummaryItemsUnpaged, unmanagedItem)
	return fmt.Sprintf(
		" %d unmanaged worktree(s) under the managed root, which evener never sweeps and never removes without force — use manage_worktree adopt with the path to take one over: %s.",
		len(unmanaged), joined)
}

func unmanagedSummaryPaged(unmanaged []ListEntry, totalUnmanaged int) string {
	if totalUnmanaged == 0 {
		return ""
	}
	if len(unmanaged) == 0 {
		return fmt.Sprintf(" 0 of %d unmanaged worktree(s) under the managed root.", totalUnmanaged)
	}
	joined := cappedJoin(unmanaged, maxSummaryItemsPaged, unmanagedItem)
	return fmt.Sprintf(
		" %d of %d unmanaged worktree(s) under the managed root, which evener never sweeps and never removes without force — use manage_worktree adopt with the path to take one over: %s.",
		len(unmanaged), totalUnmanaged, joined)
}

func managedItem(e ListEntry) string {
	ahead := fmt.Sprintf("%d ahead", e.AheadCommits)
	if e.AheadUnknown {
		ahead = "ahead unknown"
	}
	state := "clean"
	switch {
	case e.DirtyUnknown:
		state = "dirty unknown"
	case e.Dirty:
		state = "dirty"
	}
	merged := "unmerged"
	if e.Merged {
		merged = "merged"
	}
	return fmt.Sprintf("%s (%s, %s, %s)", e.Name, ahead, state, merged)
}

// ListSummary builds the human-readable list message.
func ListSummary(entries, unmanaged []ListEntry) string {
	return ListSummaryPagedWithTotals(entries, unmanaged, false, 0, len(entries), len(unmanaged))
}

// ListSummaryPagedWithTotals builds the paged human-readable list message.
func ListSummaryPagedWithTotals(entries, unmanaged []ListEntry, truncated bool, nextOffset, totalEntries, totalUnmanaged int) string {
	paged := truncated || nextOffset > 0 || totalEntries != len(entries) || totalUnmanaged != len(unmanaged)
	msg := ""
	if !paged {
		if len(entries) == 0 {
			msg = "0 managed worktree(s)." + unmanagedSummary(unmanaged)
		} else {
			joined := cappedJoin(entries, maxSummaryItemsUnpaged, managedItem)
			msg = fmt.Sprintf("%d managed worktree(s): %s.", len(entries), joined) + unmanagedSummary(unmanaged)
		}
	} else {
		if len(entries) == 0 {
			msg = fmt.Sprintf("0 of %d managed worktree(s).", totalEntries) + unmanagedSummaryPaged(unmanaged, totalUnmanaged)
		} else {
			joined := cappedJoin(entries, maxSummaryItemsPaged, managedItem)
			msg = fmt.Sprintf("%d of %d managed worktree(s): %s.", len(entries), totalEntries, joined) + unmanagedSummaryPaged(unmanaged, totalUnmanaged)
		}
		if truncated {
			msg += fmt.Sprintf(" (offset=%d for next page)", nextOffset)
		}
	}
	return msg
}

// ListEntryToMap renders a ListEntry to its tool-result shape.
func ListEntryToMap(e ListEntry) map[string]any {
	return map[string]any{
		"name":                 e.Name,
		"path":                 e.Path,
		"branch":               e.Branch,
		"current":              e.Current,
		"locked":               e.Locked,
		"lock_reason":          e.LockReason,
		"prunable":             e.Prunable,
		"prunable_reason":      e.PrunableReason,
		"has_metadata":         e.HasMetadata,
		"creator_session":      e.CreatorSession,
		"delegate_id":          e.DelegateID,
		"created_at":           e.CreatedAt,
		"age_seconds":          e.AgeSeconds,
		"dirty":                e.Dirty,
		"dirty_unknown":        e.DirtyUnknown,
		"base_sha":             e.BaseSHA,
		"ahead_commits":        e.AheadCommits,
		"ahead_unknown":        e.AheadUnknown,
		"merge_target":         e.MergeTarget,
		"merged":               e.Merged,
		"merged_arm":           e.MergedArm,
		"merge_target_unknown": e.MergeTargetUnknown,
	}
}

// SweepEntryToMap renders a SweepEntry to its tool-result shape.
func SweepEntryToMap(e SweepEntry) map[string]any {
	return map[string]any{
		"name":             e.Name,
		"path":             e.Path,
		"worktree_removed": e.WorktreeRemoved,
		"branch_removed":   e.BranchRemoved,
		"sidecar_removed":  e.SidecarRemoved,
		"reason":           e.Reason,
	}
}

// SweepEntryMaps renders a slice of SweepEntry values to tool-result maps.
func SweepEntryMaps(es []SweepEntry) []map[string]any {
	out := make([]map[string]any, len(es))
	for i, e := range es {
		out[i] = SweepEntryToMap(e)
	}
	return out
}

// List performs the manage_worktree list operation.
func (r Runtime) List(ctx context.Context, pagination ...int) (ListResult, error) {
	st, err := r.LifecyclePrelude("list", true)
	if err != nil {
		return ListResult{}, err
	}
	run, _, done, err := r.ControlRun(ctx, st.MainRepoRoot)
	if err != nil {
		return ListResult{}, err
	}
	defer done()

	out, err := run("worktree", "list", "--porcelain")
	if err != nil {
		return ListResult{}, fmt.Errorf("manage_worktree list: listing worktrees: %w", err)
	}
	owned := ReadIndex(run, st.RecordsRoot, st.Project, r.deps.WorktreeDir)
	managedPorcelain := owned.Entries(ParsePorcelain(out))

	totalManaged, totalUnmanaged := 0, 0
	for _, e := range managedPorcelain {
		if e.Record != nil {
			totalManaged++
		} else {
			totalUnmanaged++
		}
	}
	limit := defaultListLimit
	offset := 0
	if len(pagination) > 0 && pagination[0] > 0 {
		limit = pagination[0]
	}
	if limit > maxListLimit {
		limit = maxListLimit
	}
	if len(pagination) > 1 && pagination[1] > 0 {
		offset = pagination[1]
	}

	var page []ManagedEntry
	truncated := false
	nextOffset := 0
	totalItems := len(managedPorcelain)
	if offset < totalItems {
		remaining := totalItems - offset
		take := min(limit, remaining)
		page = managedPorcelain[offset : offset+take]
		if remaining > take {
			truncated = true
			nextOffset = offset + take
		}
	}

	activeRoot := filepath.Clean(st.Env.WorkingDirectory())
	now := r.now()
	entries := make([]ListEntry, 0, len(page))
	unmanaged := make([]ListEntry, 0)
	for _, e := range page {
		entry := ListEntry{
			Name:           e.Name,
			Path:           e.Path,
			Branch:         strings.TrimPrefix(e.Branch, "refs/heads/"),
			Current:        filepath.Clean(e.Path) == activeRoot,
			Locked:         e.Locked,
			LockReason:     e.LockReason,
			Prunable:       e.Prunable,
			PrunableReason: e.PrunableReason,
		}
		if sc := e.Record; sc != nil {
			entry.HasMetadata = true
			entry.CreatorSession = sc.CreatorSession
			entry.DelegateID = sc.DelegateID
			entry.CreatedAt = sc.CreatedAt
			entry.BaseSHA = sc.BaseSHA
			entry.MergeTarget = sc.MergeTarget
			if created, perr := time.Parse(time.RFC3339, sc.CreatedAt); perr == nil {
				entry.AgeSeconds = now.Sub(created).Seconds()
			}
		}
		if _, statErr := os.Stat(e.Path); statErr == nil {
			if clean, _, cErr := CleanTree(run, e.Path); cErr == nil {
				entry.Dirty = !clean
			} else {
				entry.DirtyUnknown = true
			}
			if entry.HasMetadata && entry.BaseSHA == "" {
				entry.AheadUnknown = true
			}
			if entry.HasMetadata && entry.BaseSHA != "" {
				laneBranch := e.Record.BranchOrName()
				if entry.Branch == laneBranch {
					laneBranch = ""
				}
				if n, _, ok := AheadCount(run, e.Path, entry.BaseSHA, laneBranch); ok {
					entry.AheadCommits = n
				} else {
					entry.AheadUnknown = true
				}
				if merged, err := laneMerged(run, e.Path, laneBranch, entry.BaseSHA, entry.MergeTarget); err == nil {
					entry.Merged = merged.Merged
					entry.MergedArm = merged.Arm
					entry.MergeTargetUnknown = merged.TargetUnknown
				}
			}
		}
		if entry.HasMetadata {
			entries = append(entries, entry)
		} else {
			unmanaged = append(unmanaged, entry)
		}
	}

	return ListResult{
		Entries:        entries,
		Unmanaged:      unmanaged,
		TotalEntries:   totalManaged,
		TotalUnmanaged: totalUnmanaged,
		Truncated:      truncated,
		NextOffset:     nextOffset,
	}, nil
}

func laneMerged(run GitRunner, lanePath, branch, baseSHA, mergeTarget string) (MergedResult, error) {
	head, err := run("-C", lanePath, "rev-parse", "HEAD")
	if err != nil {
		return MergedResult{}, err
	}
	tips := []string{strings.TrimSpace(head)}
	if branch != "" {
		tip, exists, err := BranchTip(run, branch)
		if err != nil {
			return MergedResult{}, err
		}
		if exists {
			tips = append(tips, tip)
		}
	}
	var result MergedResult
	for _, tip := range tips {
		if tip == baseSHA {
			continue
		}
		result, err = Merged(run, tip, mergeTarget, baseSHA)
		if err != nil || !result.Merged {
			return result, err
		}
	}
	return result, nil
}
