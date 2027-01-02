package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/identifier"
)

// Type aliases preserving the public root agent API surface unchanged.
type (
	WorktreeResult       = worktree.CreateResult
	WorktreeSwitchResult = worktree.SwitchResult
	WorktreeExitResult   = worktree.ExitResult
	WorktreeRemoveResult = worktree.RemoveResult
	WorktreeAdoptResult  = worktree.AdoptResult
	WorktreeListEntry    = worktree.ListEntry
	WorktreeListResult   = worktree.ListResult
	WorktreeSweepEntry   = worktree.SweepEntry
	WorktreeSweepResult  = worktree.SweepResult

	worktreeCreateCoreResult = worktree.CreateCoreResult
	removeTarget             = worktree.RemoveTarget
)

var (
	errWorktreeOutsideManagedRoot   = worktree.ErrOutsideManagedRoot
	errWorktreeDetachedHead         = worktree.ErrDetachedHead
	errWorktreeBranchNameMismatch   = worktree.ErrBranchNameMismatch
	errWorktreeLockedByAnotherOwner = worktree.ErrLockedByAnotherOwner
	errWorktreeAlreadyManaged       = worktree.ErrAlreadyManaged
)

const (
	defaultWorktreeListLimit = 15
	maxWorktreeListLimit     = 15
)

type worktreeGuard struct {
	beginOp      func(label string) (envWorkID, bool)
	endOp        func(envWorkID)
	create       func(ctx context.Context, name, baseRef string) (WorktreeResult, error)
	switchByName func(ctx context.Context, name string) (WorktreeSwitchResult, error)
	switchByPath func(ctx context.Context, path string) (WorktreeSwitchResult, error)
	adoptOp      func(ctx context.Context, path string) (WorktreeAdoptResult, error)
	exitOp       func(ctx context.Context) (WorktreeExitResult, error)
	removeOp     func(ctx context.Context, name string, force, forceDirty, deleteBranch bool) (WorktreeRemoveResult, error)
	listOp       func(ctx context.Context, pagination ...int) (WorktreeListResult, error)
	sweepOp      func(ctx context.Context, orphanedDelegateDays float64) (WorktreeSweepResult, error)
	disposeOp    func(ctx context.Context, id string, opts worktree.DisposeOptions) (WorktreeDisposeResult, error)
	unlockOp     func(ctx context.Context, id string) (WorktreeUnlockResult, error)
	disposeOnly  func() bool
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

func worktreeOpLabel(operation string, args map[string]any) string {
	return worktree.OpLabel(operation, args)
}

func (s *Session) useWorktreeControlPolicy(env *execenv.LocalExecutionEnvironment, root string) error {
	if hook := s.cfg.testOnly.worktree.useControlPolicy; hook != nil {
		return hook(env, root)
	}
	return env.UseControlPolicy(root)
}

func (s *Session) writeWorktreeSidecar(dir, name string, sidecar worktree.Sidecar) error {
	if hook := s.cfg.testOnly.worktree.writeSidecar; hook != nil {
		return hook(dir, name, sidecar)
	}
	return worktree.WriteSidecarExcl(dir, name, sidecar)
}

func (s *Session) deleteWorktreeSidecar(dir, name string) error {
	if hook := s.cfg.testOnly.worktree.deleteSidecar; hook != nil {
		return hook(dir, name)
	}
	return worktree.DeleteSidecar(dir, name)
}

func (s *Session) updateWorktreeSidecar(dir, name string, mutate func(*worktree.Sidecar)) error {
	if hook := s.cfg.testOnly.worktree.updateSidecar; hook != nil {
		return hook(dir, name, mutate)
	}
	return worktree.UpdateSidecar(dir, name, mutate)
}

func registerWorktreeTool(reg *tool.Registry, deps *toolDeps) error {
	return deps.register(reg, tool.RegisteredTool{
		Definition: tool.DefManageWorktree(),
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = env
			operation, _ := args["operation"].(string)
			if operation != "dispose" && deps.worktreeGuard.disposeOnly != nil && deps.worktreeGuard.disposeOnly() {
				return nil, fmt.Errorf("manage_worktree %s: refused — you run inside your own isolation worktree lane, so you may only dispose your own delegates' lanes (operation=dispose); creating, switching, listing, removing, sweeping, or unlocking worktrees could disturb the sibling lanes your parent created", operation)
			}
			if deps.worktreeGuard.beginOp != nil {
				admission, ok := deps.worktreeGuard.beginOp(worktreeOpLabel(operation, args))
				if !ok {
					return nil, fmt.Errorf("manage_worktree %s: %w", operation, errWorktreeOpWhileClosing)
				}
				defer deps.worktreeGuard.endOp(admission)
			}
			switch operation {
			case "create":
				name, _ := args["name"].(string)
				if strings.TrimSpace(name) == "" {
					return nil, errors.New("manage_worktree create: name is required")
				}
				baseRef, _ := args["base_ref"].(string)
				res, err := deps.worktreeGuard.create(ctx, name, baseRef)
				if err != nil {
					return nil, err
				}
				return map[string]any{
					"status":         "created",
					"path":           res.Path,
					"branch":         res.Branch,
					"base_sha":       res.BaseSHA,
					"main_repo_root": res.MainRoot,
					"message": fmt.Sprintf(
						"Created and entered worktree %q at %s (branch %s, base %s). Subsequent tools operate inside it; use manage_worktree exit to return to the main checkout.",
						name, res.Path, res.Branch, worktree.ShortSHA(res.BaseSHA)),
				}, nil
			case "switch":
				name, hasName := args["name"].(string)
				path, hasPath := args["path"].(string)
				nameSet := hasName && strings.TrimSpace(name) != ""
				pathSet := hasPath && strings.TrimSpace(path) != ""
				if nameSet == pathSet {
					return nil, errors.New("manage_worktree switch: exactly one of name or path is required")
				}
				var (
					res WorktreeSwitchResult
					err error
				)
				if nameSet {
					res, err = deps.worktreeGuard.switchByName(ctx, name)
				} else {
					res, err = deps.worktreeGuard.switchByPath(ctx, path)
				}
				if err != nil {
					return nil, err
				}
				status, msg := "switched", fmt.Sprintf(
					"Entered worktree at %s (branch %s). Subsequent tools operate inside it; use manage_worktree exit to return.",
					res.Path, res.Branch)
				if res.NoOp {
					status, msg = "unchanged", fmt.Sprintf("Already in worktree at %s (branch %s); no-op.", res.Path, res.Branch)
				}
				return map[string]any{
					"status":  status,
					"path":    res.Path,
					"branch":  res.Branch,
					"message": msg,
				}, nil
			case "adopt":
				path, _ := args["path"].(string)
				if strings.TrimSpace(path) == "" {
					return nil, errors.New("manage_worktree adopt: path is required")
				}
				res, err := deps.worktreeGuard.adoptOp(ctx, path)
				if err != nil {
					return nil, err
				}
				return map[string]any{
					"status":   "adopted",
					"path":     res.Path,
					"name":     res.Name,
					"branch":   res.Branch,
					"base_sha": res.BaseSHA,
					"message": fmt.Sprintf(
						"Adopted the worktree at %s as managed worktree %q (branch %s). It is now switchable by name and subject to remove and sweep like any worktree evener created.",
						res.Path, res.Name, res.Branch),
				}, nil
			case "exit":
				res, err := deps.worktreeGuard.exitOp(ctx)
				if err != nil {
					return nil, err
				}
				msg := fmt.Sprintf("Exited worktree %s; restored to %s.", res.LeftPath, res.RestoredRoot)
				out := map[string]any{
					"status":        "exited",
					"restored_root": res.RestoredRoot,
					"left_path":     res.LeftPath,
				}
				if res.Warning != "" {
					msg += " Warning: " + res.Warning
					out["warning"] = res.Warning
				}
				out["message"] = msg
				return out, nil
			case "remove":
				name, _ := args["name"].(string)
				if strings.TrimSpace(name) == "" {
					return nil, errors.New("manage_worktree remove: name is required")
				}
				force, _ := args["force"].(bool)
				forceDirty, _ := args["force_dirty"].(bool)
				deleteBranch, _ := args["delete_branch"].(bool)
				res, err := deps.worktreeGuard.removeOp(ctx, name, force, forceDirty, deleteBranch)
				if err != nil {
					return nil, err
				}
				msg := fmt.Sprintf("Removed worktree %q at %s.", name, res.Path)
				if deleteBranch {
					if res.BranchDeleted {
						msg += fmt.Sprintf(" Branch %q deleted.", res.Branch)
					} else {
						msg += fmt.Sprintf(" Branch %q NOT deleted: %s", res.Branch, res.BranchKeptReason)
					}
				}
				if res.Warning != "" {
					msg += " Warning: " + res.Warning
				}
				out := map[string]any{
					"status":         "removed",
					"path":           res.Path,
					"branch":         res.Branch,
					"branch_deleted": res.BranchDeleted,
					"message":        msg,
				}
				if res.BranchKeptReason != "" {
					out["branch_kept_reason"] = res.BranchKeptReason
				}
				if res.Warning != "" {
					out["warning"] = res.Warning
				}
				return out, nil
			case "list":
				limit := defaultWorktreeListLimit
				var hasLimit bool
				if raw, ok := args["limit"]; ok {
					hasLimit = true
					switch v := raw.(type) {
					case float64:
						if v <= 0 {
							return nil, ErrWorktreeInvalidLimit
						}
						limit = int(min(v, 1<<30))
					case int:
						if v <= 0 {
							return nil, ErrWorktreeInvalidLimit
						}
						limit = v
					default:
						return nil, fmt.Errorf("invalid limit type %T", raw)
					}
				}
				if limit > maxWorktreeListLimit {
					limit = maxWorktreeListLimit
				}
				offset := 0
				var hasOffset bool
				if raw, ok := args["offset"]; ok {
					hasOffset = true
					switch v := raw.(type) {
					case float64:
						if v < 0 {
							return nil, ErrWorktreeInvalidOffset
						}
						offset = int(min(v, 1<<30))
					case int:
						if v < 0 {
							return nil, ErrWorktreeInvalidOffset
						}
						offset = v
					default:
						return nil, fmt.Errorf("invalid offset type %T", raw)
					}
				}
				res, err := deps.worktreeGuard.listOp(ctx, limit, offset)
				if err != nil {
					return nil, err
				}
				out := make([]map[string]any, len(res.Entries))
				for i, e := range res.Entries {
					out[i] = worktreeListEntryToMap(e)
				}
				strays := make([]map[string]any, len(res.Unmanaged))
				for i, e := range res.Unmanaged {
					strays[i] = worktreeUnmanagedEntryToMap(e)
				}
				ret := map[string]any{
					"status":    "listed",
					"entries":   out,
					"unmanaged": strays,
					"message":   worktreeListSummaryPagedWithTotals(res.Entries, res.Unmanaged, res.Truncated, res.NextOffset, res.TotalEntries, res.TotalUnmanaged),
				}
				if res.Truncated || hasLimit || hasOffset || offset > 0 {
					ret["total_entries"] = res.TotalEntries
					ret["total_unmanaged"] = res.TotalUnmanaged
					ret["truncated"] = res.Truncated
					if res.Truncated {
						ret["next_offset"] = res.NextOffset
					}
				}
				return ret, nil
			case "sweep":
				for _, selector := range []string{"name", "id", "path"} {
					if value, _ := args[selector].(string); strings.TrimSpace(value) != "" {
						return nil, fmt.Errorf("manage_worktree sweep: %s is not accepted; sweep covers every managed worktree in this project; to clear one lane use remove with name and delete_branch=true, or dispose with the id of a worktree-isolated delegate this session owns", selector)
					}
				}
				orphanedDays, _ := args["orphaned_delegate_days"].(float64)
				if orphanedDays > 0 && orphanedDays < minOrphanedDelegateDays {
					return nil, fmt.Errorf("orphaned_delegate_days %.6g is below the supported minimum %.6g days: a live tree's activity evidence refreshes at most once a minute, so a shorter threshold could release a lane under a running delegate", orphanedDays, minOrphanedDelegateDays)
				}
				res, err := deps.worktreeGuard.sweepOp(ctx, orphanedDays)
				if err != nil {
					return nil, err
				}
				removed := worktreeSweepEntryMaps(res.Removed)
				skipped := worktreeSweepEntryMaps(res.Skipped)
				unlocked := worktreeSweepEntryMaps(res.Unlocked)
				msg := fmt.Sprintf("Removed %d, skipped %d.", len(removed), len(skipped))
				if len(unlocked) > 0 {
					msg += fmt.Sprintf(" Unlocked %d orphaned delegate lane(s), kept: their work is not disposable.", len(unlocked))
				}
				if res.RegistryPruned {
					msg += " Git worktree registry pruned."
				} else if res.RegistrySkipReason != "" {
					msg += " Registry hygiene sweep skipped: " + res.RegistrySkipReason
				}
				return map[string]any{
					"status":               "swept",
					"removed":              removed,
					"skipped":              skipped,
					"unlocked":             unlocked,
					"registry_pruned":      res.RegistryPruned,
					"registry_skip_reason": res.RegistrySkipReason,
					"message":              msg,
				}, nil
			case "dispose":
				id, _ := args["id"].(string)
				force, _ := args["force"].(bool)
				forceDirty, _ := args["force_dirty"].(bool)
				keepBranch, _ := args["keep_branch"].(bool)
				res, err := deps.worktreeGuard.disposeOp(ctx, id, worktree.DisposeOptions{Force: force, ForceDirty: forceDirty, KeepBranch: keepBranch})
				if err != nil {
					return nil, err
				}
				status := "disposed"
				if res.AlreadyDisposed {
					status = "already_disposed"
				}
				ret := map[string]any{
					"status":      status,
					"id":          res.DelegateID,
					"path":        res.LanePath,
					"branch":      res.Branch,
					"branch_kept": res.BranchKept,
					"message":     res.Message,
				}
				if res.Warning != "" {
					ret["warning"] = res.Warning
				}
				return ret, nil
			case "unlock":
				id, _ := args["id"].(string)
				res, err := deps.worktreeGuard.unlockOp(ctx, id)
				if err != nil {
					return nil, err
				}
				return map[string]any{
					"status":  "unlocked",
					"id":      res.DelegateID,
					"path":    res.LanePath,
					"branch":  res.Branch,
					"message": res.Message,
				}, nil
			default:
				return nil, fmt.Errorf("manage_worktree: unknown operation %q", operation)
			}
		},
	})
}

func (s *Session) worktreeCreateCore(ctx context.Context, active *execenv.LocalExecutionEnvironment, name, branch, baseRef string, ev worktree.LockEvent, lockReason, errPrefix string, sidecarMutate func(*worktree.Sidecar)) (worktreeCreateCoreResult, error) {
	return s.worktreeRuntime().CreateCore(ctx, active, name, branch, baseRef, ev, lockReason, errPrefix, sidecarMutate)
}

func (s *Session) takeBackFailedAdd(mainRoot, lanePath, lockReason, branch, metaDir, name string) error {
	return s.worktreeRuntime().TakeBackFailedAdd(mainRoot, lanePath, lockReason, branch, metaDir, name)
}

func (s *Session) rollbackFreshWorktree(run worktree.GitRunner, control *execenv.LocalExecutionEnvironment, lanePath, branch, metaDir, sidecarName string) error {
	return s.worktreeRuntime().RollbackFresh(run, control, lanePath, branch, metaDir, sidecarName)
}

func (s *Session) worktreeCreate(ctx context.Context, name, baseRef string) (WorktreeResult, error) {
	if err := s.worktreeAnchorGone(); err != nil {
		return WorktreeResult{}, err
	}
	active, ok := s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		return WorktreeResult{}, errWorktreeLocalEnvRequired
	}
	marker := worktree.FormatSessionMarker(s.id)
	res, err := s.worktreeCreateCore(ctx, active, name, name, baseRef, worktree.EvCreate, marker, "manage_worktree create", nil)
	if err != nil {
		return WorktreeResult{}, err
	}
	defer res.Done()
	entered := false
	createAdmission, createFenced := s.beginEnvWork("create " + res.Path)
	defer func() {
		if createFenced {
			defer s.endEnvWork(createAdmission)
		}
		if entered {
			return
		}
		if createFenced {
			s.relabelEnvWork(createAdmission, "create rollback for "+res.Path)
		}
		run, control, done, err := s.worktreeCleanupRun(res.MainRoot)
		if err != nil {
			s.emit(events.WarningData{Message: fmt.Sprintf("rolling back worktree %s after a failed create failed: %v", res.Path, err)})
			return
		}
		defer done()
		if rbErr := s.rollbackFreshWorktree(run, control, res.Path, res.Branch, res.MetaDir, name); rbErr != nil {
			s.emit(events.WarningData{Message: fmt.Sprintf("rolling back worktree %s after a failed create failed: %v", res.Path, rbErr)})
		}
	}()
	if err := s.leaveCurrentWorktree(res.Run); err != nil {
		return WorktreeResult{}, err
	}
	if err := s.enterWorktree(res.Path, true); err != nil {
		return WorktreeResult{}, err
	}
	entered = true
	return WorktreeResult{Path: res.Path, Branch: res.Branch, BaseSHA: res.BaseSHA, MainRoot: res.MainRoot}, nil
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
	res, err := s.worktreeCreateCore(ctx, active, delegateID, branch, "", worktree.EvDelegateCreate, lockReason, `delegate isolation:"worktree"`, func(sc *worktree.Sidecar) {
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
	run, control, done, err := s.worktreeCleanupRun(project.CanonicalPath)
	if err != nil {
		return
	}
	defer done()
	_ = s.rollbackFreshWorktree(run, control, lanePath, branch, worktree.MetaDir(filepath.Join(recordsRoot, project.ID)), delegateID)
}

func (s *Session) worktreeEnterManaged(st worktreeState, run worktree.GitRunner, path string) (WorktreeSwitchResult, error) {
	target := filepath.Clean(path)
	errContext := "target"
	if st.CurrentWorktree != "" && filepath.Clean(st.CurrentWorktree) == target {
		errContext = "current worktree"
	}
	porcelain, err := worktree.ReadPorcelain(run)
	if err != nil {
		return WorktreeSwitchResult{}, fmt.Errorf("manage_worktree switch: inspecting the %s lock: %w", errContext, err)
	}
	return s.worktreeEnterManagedWithPorcelain(st, run, target, porcelain)
}

func (s *Session) worktreeEnterManagedWithPorcelain(st worktreeState, run worktree.GitRunner, path string, porcelain []worktree.PorcelainEntry) (WorktreeSwitchResult, error) {
	target := filepath.Clean(path)
	entry, _ := worktree.EntryAt(porcelain, target)
	lock := entry.Occupancy(target, s.id)
	if st.CurrentWorktree != "" && filepath.Clean(st.CurrentWorktree) == target {
		if err := lock.CheckCurrent(); err != nil {
			return WorktreeSwitchResult{}, err
		}
		return WorktreeSwitchResult{Path: target, Branch: worktree.BranchAtRoot(run, target), NoOp: true}, nil
	}
	if _, err := os.Stat(filepath.Join(target, ".git")); err != nil {
		return WorktreeSwitchResult{}, fmt.Errorf("manage_worktree switch: no worktree at %s", target)
	}
	acquired, err := lock.Enter(run)
	if err != nil {
		return WorktreeSwitchResult{}, err
	}
	entered := false
	if acquired {
		switchAdmission, switchFenced := s.beginEnvWork("switch to " + target)
		defer func() {
			if switchFenced {
				defer s.endEnvWork(switchAdmission)
			}
			if entered {
				return
			}
			if switchFenced {
				s.relabelEnvWork(switchAdmission, "switch target unlock for "+target)
			}
			unlock, _, done, err := s.worktreeCleanupRun(st.MainRepoRoot)
			if err != nil {
				s.emit(events.WarningData{Message: fmt.Sprintf("unlocking switch target %s after a failed switch failed: %v", target, err)})
				return
			}
			defer done()
			if _, unlockErr := unlock("worktree", "unlock", target); unlockErr != nil {
				s.emit(events.WarningData{Message: fmt.Sprintf("unlocking switch target %s after a failed switch failed: %v", target, unlockErr)})
			}
		}()
	}
	if err := s.leaveCurrentWorktreeFromPorcelain(run, porcelain); err != nil {
		return WorktreeSwitchResult{}, err
	}
	if err := s.enterWorktree(target, true); err != nil {
		return WorktreeSwitchResult{}, err
	}
	entered = true
	return WorktreeSwitchResult{Path: target, Branch: worktree.BranchAtRoot(run, target)}, nil
}

func (s *Session) worktreeSwitchByName(ctx context.Context, name string) (WorktreeSwitchResult, error) {
	if err := worktree.ValidateName(name); err != nil {
		return WorktreeSwitchResult{}, fmt.Errorf("manage_worktree switch: %w", err)
	}
	st, err := s.worktreeLifecyclePrelude("switch", false)
	if err != nil {
		return WorktreeSwitchResult{}, err
	}
	run, _, done, err := s.worktreeControlRun(ctx, st.MainRepoRoot)
	if err != nil {
		return WorktreeSwitchResult{}, err
	}
	defer done()
	owned := worktree.ReadIndex(run, st.RecordsRoot, st.Project, s.cfg.WorktreeDir)
	target, record := owned.ByName(name)
	if record == nil {
		if _, err := os.Stat(target); err == nil {
			return s.worktreeSwitchByPath(ctx, target)
		}
	} else if err := worktree.RequireLaneNotMoved(run, *record, target); err != nil {
		return WorktreeSwitchResult{}, fmt.Errorf("manage_worktree switch: %w", err)
	}
	return s.worktreeEnterManaged(st, run, target)
}

func (s *Session) worktreeSwitchByPath(ctx context.Context, rawPath string) (WorktreeSwitchResult, error) {
	st, err := s.worktreeLifecyclePrelude("switch", false)
	if err != nil {
		return WorktreeSwitchResult{}, err
	}
	canonicalArg, err := filepath.EvalSymlinks(rawPath)
	if err != nil {
		return WorktreeSwitchResult{}, fmt.Errorf("manage_worktree switch: path %q does not exist", rawPath)
	}
	canonicalArg = filepath.Clean(canonicalArg)
	run, _, done, err := s.worktreeControlRun(ctx, st.MainRepoRoot)
	if err != nil {
		return WorktreeSwitchResult{}, err
	}
	defer done()
	porcelain, err := worktree.ReadPorcelain(run)
	if err != nil {
		return WorktreeSwitchResult{}, fmt.Errorf("manage_worktree switch: listing worktrees: %w", err)
	}
	var matchedPath, matchedBranch string
	found := false
	for _, e := range porcelain {
		cp, evErr := filepath.EvalSymlinks(e.Path)
		if evErr != nil {
			continue
		}
		if filepath.Clean(cp) == canonicalArg {
			matchedPath, matchedBranch, found = e.Path, strings.TrimPrefix(e.Branch, "refs/heads/"), true
			break
		}
	}
	if !found {
		return WorktreeSwitchResult{}, fmt.Errorf("manage_worktree switch: %q is not a worktree registered to this repository", rawPath)
	}
	owned := worktree.ReadIndex(run, st.RecordsRoot, st.Project, s.cfg.WorktreeDir)
	if owned.Records(canonicalArg) {
		return s.worktreeEnterManagedWithPorcelain(st, run, matchedPath, porcelain)
	}
	if st.CurrentWorktree != "" && filepath.Clean(st.CurrentWorktree) == filepath.Clean(matchedPath) {
		return WorktreeSwitchResult{Path: matchedPath, Branch: matchedBranch, NoOp: true}, nil
	}
	if err := s.leaveCurrentWorktreeFromPorcelain(run, porcelain); err != nil {
		return WorktreeSwitchResult{}, err
	}
	if err := s.enterWorktree(matchedPath, false); err != nil {
		return WorktreeSwitchResult{}, err
	}
	return WorktreeSwitchResult{Path: matchedPath, Branch: matchedBranch}, nil
}

func (s *Session) worktreeAdopt(ctx context.Context, rawPath string) (WorktreeAdoptResult, error) {
	return s.worktreeRuntime().Adopt(ctx, rawPath)
}

func (s *Session) worktreeExit(ctx context.Context) (WorktreeExitResult, error) {
	return s.worktreeRuntime().ExitOp(ctx, func(lane string) {
		s.mu.Lock()
		s.worktree.SetCurrent(lane, true)
		s.mu.Unlock()
	})
}

func (s *Session) applyRestoreLandRelockFromPorcelain(run worktree.GitRunner, restoredRoot string, owned worktree.Index, porcelain []worktree.PorcelainEntry) (string, error) {
	lane, warning, err := s.worktreeRuntime().ApplyRestoreLandRelockFromPorcelain(run, restoredRoot, owned, porcelain)
	if err != nil {
		return "", err
	}
	if lane != "" {
		s.mu.Lock()
		s.worktree.SetCurrent(lane, true)
		s.mu.Unlock()
	}
	return warning, nil
}

func (s *Session) worktreeList(ctx context.Context, pagination ...int) (WorktreeListResult, error) {
	return s.worktreeRuntime().List(ctx, pagination...)
}

func partitionWorktreeListEntries(entries []WorktreeListEntry) (managed, unmanaged []WorktreeListEntry) {
	return worktree.PartitionListEntries(entries)
}

func worktreeUnmanagedEntryToMap(e WorktreeListEntry) map[string]any {
	return worktree.UnmanagedEntryToMap(e)
}

func worktreeListSummary(entries, unmanaged []WorktreeListEntry) string {
	return worktree.ListSummary(entries, unmanaged)
}

func worktreeListSummaryPagedWithTotals(entries, unmanaged []WorktreeListEntry, truncated bool, nextOffset, totalEntries, totalUnmanaged int) string {
	return worktree.ListSummaryPagedWithTotals(entries, unmanaged, truncated, nextOffset, totalEntries, totalUnmanaged)
}

func worktreeListEntryToMap(e WorktreeListEntry) map[string]any {
	return worktree.ListEntryToMap(e)
}

func worktreeSweepEntryToMap(e WorktreeSweepEntry) map[string]any {
	return worktree.SweepEntryToMap(e)
}

func worktreeSweepEntryMaps(es []WorktreeSweepEntry) []map[string]any {
	return worktree.SweepEntryMaps(es)
}

func worktreeUnmanagedSummary(unmanaged []WorktreeListEntry) string {
	return worktree.UnmanagedSummary(unmanaged)
}

func worktreeUnmanagedSummaryPaged(unmanaged []WorktreeListEntry, totalUnmanaged int) string {
	return worktree.UnmanagedSummaryPaged(unmanaged, totalUnmanaged)
}

func ctxCancelled(ctx context.Context) bool {
	return ctx.Err() != nil
}

func (s *Session) worktreeSweep(ctx context.Context, orphanedDelegateDays float64) (WorktreeSweepResult, error) {
	return s.worktreeRuntime().Sweep(ctx, orphanedDelegateDays, s.worktree.Seams.BeforeStrandedMarkerRelease)
}

func sweepPolicy() laneSweepPolicy {
	return worktree.DefaultSweepPolicy()
}

func (s *Session) collectRegisteredLanes(ctx context.Context, run worktree.GitRunner, control *execenv.LocalExecutionEnvironment, managed []worktree.ManagedEntry, metaDir string, policy laneSweepPolicy) (removed, skipped, unlocked []WorktreeSweepEntry) {
	return s.worktreeRuntime().CollectRegisteredLanes(ctx, run, control, managed, metaDir, policy, s.worktree.Seams.BeforeStrandedMarkerRelease)
}

func (s *Session) reconcileOrphanSidecars(ctx context.Context, run worktree.GitRunner, managed []worktree.ManagedEntry, metaDir string, policy laneSweepPolicy) (removed, skipped []WorktreeSweepEntry, err error) {
	return s.worktreeRuntime().ReconcileOrphanSidecars(ctx, run, managed, metaDir, policy)
}

func (s *Session) collectLane(run worktree.GitRunner, control *execenv.LocalExecutionEnvironment, metaDir, name, branch, path string, hasWorktree bool, policy laneSweepPolicy) (warning string, err error) {
	return s.worktreeRuntime().CollectLane(run, control, metaDir, name, branch, path, hasWorktree, policy)
}

func (s *Session) releaseStrandedOwnMarker(files execenv.FileMutator, lanePath string) (released bool, err error) {
	return s.worktreeRuntime().ReleaseStrandedOwnMarker(files, lanePath, s.worktree.Seams.BeforeStrandedMarkerRelease)
}

func (s *Session) pruneGitRegistry(run worktree.GitRunner, control *execenv.LocalExecutionEnvironment, owned worktree.Index) (ran bool, skipReason string, err error) {
	return s.worktreeRuntime().PruneGitRegistry(run, control, owned)
}

func (s *Session) orphanedDelegateMarker(ctx context.Context, reason string, minInactivity time.Duration, now time.Time, memo map[string]delegatestore.State) (worktree.Marker, orphanedBasis, bool) {
	return s.worktreeRuntime().OrphanedDelegateMarker(ctx, reason, minInactivity, now, memo)
}

func (s *Session) parentStoreClosedDelegate(ctx context.Context, parentSID, delegateID string, memo map[string]delegatestore.State) bool {
	return worktree.ParentStoreClosedDelegate(ctx, s.stateDir, parentSID, delegateID, memo)
}

func (s *Session) releaseOrphanedDelegateMarker(files execenv.FileMutator, lanePath string, expected worktree.Marker, basis orphanedBasis, minInactivity time.Duration) (bool, error) {
	return s.worktreeRuntime().ReleaseOrphanedDelegateMarker(files, lanePath, expected, basis, minInactivity, s.worktree.Seams.BeforeStrandedMarkerRelease)
}

func (s *Session) parentStillInactive(m worktree.Marker, minInactivity time.Duration) bool {
	return s.worktreeRuntime().ParentStillInactive(m, minInactivity)
}

func delegateJournalOwner(stateDir, sid string) string {
	return worktree.DelegateJournalOwner(stateDir, sid)
}

func managedWorktreeExists(worktreePath string) bool {
	return worktree.ManagedWorktreeExists(worktreePath)
}

func guardRemoveDirty(run worktree.GitRunner, sc worktree.Sidecar, target string, forceDirty bool) error {
	return worktree.GuardRemoveDirty(run, sc, target, forceDirty)
}

func deleteRemovedBranch(run worktree.GitRunner, result *WorktreeRemoveResult, branch string, sc worktree.Sidecar, force, deleteBranch bool) error {
	return worktree.DeleteRemovedBranch(run, result, branch, sc, force, deleteBranch)
}

func (s *Session) recordRemovedLane(run worktree.GitRunner, metaDir, name, branch string, branchDeleted bool) error {
	return s.worktreeRuntime().RecordRemovedLane(run, metaDir, name, branch, branchDeleted)
}

func (s *Session) resolveRemoveTarget(st worktreeState, run worktree.GitRunner, name string) (removeTarget, error) {
	return s.worktreeRuntime().ResolveRemoveTarget(st, run, name)
}

func (s *Session) worktreeRemove(ctx context.Context, name string, force, forceDirty, deleteBranch bool) (WorktreeRemoveResult, error) {
	if err := worktree.ValidateName(name); err != nil {
		return WorktreeRemoveResult{}, fmt.Errorf("manage_worktree remove: %w", err)
	}
	st, err := s.worktreeLifecyclePrelude("remove", false)
	if err != nil {
		return WorktreeRemoveResult{}, err
	}
	run, control, done, err := s.worktreeControlRun(ctx, st.MainRepoRoot)
	if err != nil {
		return WorktreeRemoveResult{}, err
	}
	defer done()
	rt, err := s.resolveRemoveTarget(st, run, name)
	if err != nil {
		return WorktreeRemoveResult{}, err
	}
	target := rt.Path
	removalControl, doneRemoval := s.worktreeRemovalControl(control, rt.Owned.MetaDir, target, rt.Record)
	defer doneRemoval()
	laneRun, doneRead := s.worktreeLaneReadRunner(ctx, run, control, rt.Owned.MetaDir, target, rt.Record)
	defer doneRead()
	if err := requireRemovableLane(run, removalControl, target); err != nil {
		return WorktreeRemoveResult{}, fmt.Errorf("manage_worktree remove: %w", err)
	}
	activeLane, _ := rt.Owned.LaneHolding(st.Env.WorkingDirectory())
	currentlyInside := activeLane == worktree.CanonicalOrClean(target)
	porcelain, err := worktree.ReadPorcelain(run)
	if err != nil {
		return WorktreeRemoveResult{}, fmt.Errorf("manage_worktree remove: inspecting the target lock: %w", err)
	}
	entry, _ := worktree.EntryAt(porcelain, target)
	unlockAtRestore, err := entry.Occupancy(target, s.id).BeforeRemoval(run, currentlyInside)
	if err != nil {
		return WorktreeRemoveResult{}, err
	}
	forceCascade, err := s.guardRemoveLiveWork(target, force)
	if err != nil {
		return WorktreeRemoveResult{}, err
	}
	branch := rt.Record.BranchOrName()
	if err := guardRemoveDirty(laneRun, rt.Record, target, forceDirty); err != nil {
		return WorktreeRemoveResult{}, err
	}
	discardWarning, err := worktree.CheckRecordOnlyCommits(run, "remove", porcelain, target, force)
	if err != nil {
		return WorktreeRemoveResult{}, err
	}
	removeWarning, err := s.restoreFromRemovedWorktree(run, rt, porcelain, currentlyInside, unlockAtRestore)
	if err != nil {
		return WorktreeRemoveResult{}, err
	}
	cascadeWarning := ""
	if n := len(forceCascade.SharedChildIDs); n > 0 {
		cascadeWarning = fmt.Sprintf("Retired %d retained shared-workspace subagent(s) so the lane could be removed.", n)
	}
	var retiredShared []retiredSharedScratch
	if forceCascade.count() > 0 {
		var cascaded WorktreeRemoveResult
		var extraWarn string
		var finished bool
		cascaded, retiredShared, extraWarn, finished, err = s.disposeRetainedIdleBeforeRemove(ctx, run, rt, branch, forceCascade, cascadeWarning)
		if err != nil {
			return WorktreeRemoveResult{}, err
		}
		cascadeWarning = strings.TrimSpace(cascadeWarning + " " + extraWarn)
		if finished {
			var scratchWarns []string
			for _, child := range retiredShared {
				if warn := s.disposeOwnedChildScratch(child.id, child.sess); warn != "" {
					scratchWarns = append(scratchWarns, warn)
				}
			}
			if len(scratchWarns) > 0 {
				cascaded.Warning = strings.TrimSpace(cascaded.Warning + " " + strings.Join(scratchWarns, "; "))
			}
			return cascaded, nil
		}
	}
	leftoverWarning, err := removeLane(laneRun, removalControl, target, forceDirty)
	if err != nil {
		return WorktreeRemoveResult{}, fmt.Errorf("manage_worktree remove: git worktree remove failed: %w", err)
	}
	var scratchWarns []string
	for _, child := range retiredShared {
		if warn := s.disposeOwnedChildScratch(child.id, child.sess); warn != "" {
			scratchWarns = append(scratchWarns, warn)
		}
	}
	warnings := slices.DeleteFunc(append([]string{removeWarning, cascadeWarning, discardWarning, leftoverWarning}, scratchWarns...), func(w string) bool { return w == "" })
	result := WorktreeRemoveResult{Path: target, Branch: branch, Warning: strings.Join(warnings, " ")}
	if err := deleteRemovedBranch(run, &result, branch, rt.Record, force, deleteBranch); err != nil {
		return WorktreeRemoveResult{}, err
	}
	if err := s.recordRemovedLane(run, rt.Owned.MetaDir, name, branch, result.BranchDeleted); err != nil {
		return WorktreeRemoveResult{}, err
	}
	return result, nil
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

func (s *Session) restoreFromRemovedWorktree(run worktree.GitRunner, rt removeTarget, porcelain []worktree.PorcelainEntry, currentlyInside, unlockAtRestore bool) (string, error) {
	st, target := rt.State, rt.Path
	var removeWarning string
	if currentlyInside {
		if st.RestoreEnv == nil {
			return "", errors.New("manage_worktree remove: no safe restore env for the currently-occupied worktree (it was never entered via manage_worktree); refusing to remove the active root")
		}
		if unlockAtRestore {
			if _, err := run("worktree", "unlock", target); err != nil {
				return "", fmt.Errorf("manage_worktree remove: unlocking before restore: %w", err)
			}
		}
		restoredRoot, _, err := s.exitWorktree()
		if err != nil {
			return "", err
		}
		warning, err := s.applyRestoreLandRelockFromPorcelain(run, restoredRoot, rt.Owned, porcelain)
		if err != nil {
			return "", err
		}
		removeWarning = warning
	}
	return removeWarning, nil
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
		if managedWorktreeExists(target) {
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
