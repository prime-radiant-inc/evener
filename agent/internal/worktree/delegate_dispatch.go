package worktree

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/execenv"
)

// DisposeResult is the structured outcome of a successful dispose operation.
type DisposeResult struct {
	DelegateID      string
	LanePath        string
	Branch          string
	BranchKept      bool
	AlreadyDisposed bool
	Message         string
	Warning         string
}

// UnlockResult is the structured outcome of a successful unlock operation.
type UnlockResult struct {
	DelegateID string
	LanePath   string
	Branch     string
	Message    string
}

// Shared delegate-lane sentinels.
var (
	ErrLaneBusy             = errors.New("delegate lane is busy")
	ErrLaneLockNotOwned     = errors.New("delegate lane lock is not this parent's")
	ErrLaneRuntimeUntracked = errors.New("delegate lane has an untracked resident runtime")
	ErrRuntimeRelease       = errors.New("resident runtime release failed")
)

// IsDelegateID reports whether id has the delegate identifier prefix.
func IsDelegateID(id string) bool { return strings.HasPrefix(id, "dlg_") }

// DelegateDisposeOnlyRefusal returns the error for a non-dispose operation
// attempted from a dispose-only worktree-isolated session.
func DelegateDisposeOnlyRefusal(operation string) error {
	return fmt.Errorf("manage_worktree %s: refused — you run inside your own isolation worktree lane, so you may only dispose your own delegates' lanes (operation=dispose); creating, switching, listing, removing, sweeping, or unlocking worktrees could disturb the sibling lanes your parent created", operation)
}

// DisposeAlreadyDisposedGone formats the idempotent dispose result when a
// permanently closed delegate's lane and sidecar are already absent.
func DisposeAlreadyDisposedGone(id, lanePath string, scErr error) DisposeResult {
	msg := fmt.Sprintf("Delegate %s was already disposed; its lane and sidecar are already gone.", id)
	if !os.IsNotExist(scErr) {
		msg = fmt.Sprintf("Delegate %s was already disposed; its sidecar could not be read (%v), but the durable disposed mark is authoritative and its lane is gone.", id, scErr)
	}
	return DisposeResult{DelegateID: id, LanePath: lanePath, Branch: id, AlreadyDisposed: true, Message: msg}
}

// DisposeAlreadyDisposedRemnants cleans up leftover branch/sidecar residue for
// an already-disposed delegate whose checkout is gone.
func DisposeAlreadyDisposedRemnants(run GitRunner, id, lanePath, metaDir string, sc Sidecar) DisposeResult {
	branch := sc.BranchOrName()
	if sc.WorktreeRemoved {
		return DisposeResult{
			DelegateID:      id,
			LanePath:        lanePath,
			Branch:          branch,
			BranchKept:      true,
			AlreadyDisposed: true,
			Message:         fmt.Sprintf("Delegate %s was already disposed; its branch %s is kept.", id, branch),
		}
	}
	branchDeleted := false
	if tipOut, tErr := run("rev-parse", "refs/heads/"+branch); tErr == nil {
		tip := strings.TrimSpace(tipOut)
		if disposable, _, dErr := Explicit.CheckTip(run, tip, sc); dErr == nil && disposable {
			if _, delErr := run("branch", "-D", branch); delErr == nil {
				branchDeleted = true
			}
		}
	}
	_ = DeleteSidecar(metaDir, id)
	msg := fmt.Sprintf("Delegate %s was already disposed; cleaned up remnants.", id)
	if branchDeleted {
		msg = fmt.Sprintf("Delegate %s was already disposed; deleted its leftover branch and sidecar.", id)
	}
	return DisposeResult{DelegateID: id, LanePath: lanePath, Branch: branch, AlreadyDisposed: true, Message: msg}
}

// KeepHalfRemovedBranch confirms the branch still exists, releases the dead
// worktree registry entry, and records the kept branch in the sidecar.
func (r Runtime) KeepHalfRemovedBranch(run GitRunner, control *execenv.LocalExecutionEnvironment, lane IsolationLane, metaDir string) (DisposeResult, error) {
	result := DisposeResult{DelegateID: lane.DelegateID, LanePath: lane.Path, Branch: lane.Branch}
	if _, err := run("rev-parse", "--verify", "refs/heads/"+lane.Branch); err != nil {
		return result, fmt.Errorf("manage_worktree dispose: %s branch %s could not be confirmed; nothing was deleted: %w", lane.DelegateID, lane.Branch, err)
	}
	if err := r.ReleaseDeadLaneRecord(run, control, lane); err != nil {
		return result, fmt.Errorf("manage_worktree dispose: %s: %w", lane.DelegateID, err)
	}
	r.RecordKeptLaneBranch(run, lane, metaDir)
	result.BranchKept = true
	result.Message = fmt.Sprintf("Disposed delegate %s: its worktree was already gone; kept branch %s.", lane.DelegateID, lane.Branch)
	return result, nil
}

// ReleaseDeadLaneRecord unlocks (when owned by this session) and removes a
// registered worktree entry whose checkout directory is already absent.
func (r Runtime) ReleaseDeadLaneRecord(run GitRunner, control *execenv.LocalExecutionEnvironment, lane IsolationLane) error {
	porcelain, err := ReadPorcelain(run)
	if err != nil {
		return fmt.Errorf("listing worktrees: %w", err)
	}
	entry, ok := EntryAt(porcelain, lane.Path)
	if !ok {
		return nil
	}
	if entry.Locked {
		if Decide(EvDisposeUnchanged, entry.LockState(r.deps.SessionID, lane.DelegateID)) != ActUnlock {
			return nil
		}
		if _, err := run("worktree", "unlock", lane.Path); err != nil {
			return fmt.Errorf("unlocking the dead worktree record: %w", err)
		}
	}
	if _, err := RemoveLane(run, control, lane.Path, false); err != nil {
		return fmt.Errorf("removing the dead worktree record: %w", err)
	}
	return nil
}

// RecordKeptLaneBranch records the removed-worktree/kept-branch state in the
// delegate's sidecar and emits a warning if updating fails.
func (r Runtime) RecordKeptLaneBranch(run GitRunner, lane IsolationLane, metaDir string) {
	if err := r.RecordRemovedLane(run, metaDir, lane.DelegateID, lane.Branch, false); err != nil {
		r.host.EmitWarning(fmt.Sprintf("delegate lane %s removal record: %v", lane.DelegateID, err))
	}
}

// LaneProvenanceConflict reports whether lanePath resolves to a different main
// repository root than originalRoot recorded in its sidecar.
func LaneProvenanceConflict(local *execenv.LocalExecutionEnvironment, lanePath, originalRoot string) (string, bool) {
	if local == nil {
		return "", false
	}
	laneMain := ResolveLaneMainRoot(local, lanePath)
	if laneMain == "" || filepath.Clean(laneMain) == filepath.Clean(originalRoot) {
		return "", false
	}
	return laneMain, true
}

// CheckDelegateUnlockLock verifies lanePath is locked with this parent
// session's own evener:dlg: marker before unlocking.
func (r Runtime) CheckDelegateUnlockLock(run GitRunner, lanePath, id string) error {
	entry, lockErr := ReadEntry(run, lanePath)
	if lockErr != nil {
		return fmt.Errorf("manage_worktree unlock: %s lock state could not be verified: %w", id, lockErr)
	}
	if !entry.Locked {
		return fmt.Errorf("manage_worktree unlock: %s lane at %s is not locked with its own evener:dlg: marker (unlocked); refusing: %w", id, lanePath, ErrLaneLockNotOwned)
	}
	reason := entry.LockReason
	if Decide(EvUnlockDelegate, entry.LockState(r.deps.SessionID, id)) != ActUnlock {
		return fmt.Errorf("manage_worktree unlock: %s lane at %s is not locked with its own evener:dlg: marker (%s); refusing: %w", id, lanePath, reason, ErrLaneLockNotOwned)
	}
	if marker, markerOK := ParseMarker(reason); !markerOK || marker.SessionID != r.deps.SessionID {
		return fmt.Errorf("manage_worktree unlock: %s lane at %s is locked with %s, whose recorded owner is not this parent; refusing: %w", id, lanePath, reason, ErrLaneLockNotOwned)
	}
	return nil
}

// FormatUnlockResult formats the successful manage_worktree unlock result.
func FormatUnlockResult(id, lanePath, branch string) UnlockResult {
	return UnlockResult{
		DelegateID: id,
		LanePath:   lanePath,
		Branch:     branch,
		Message: fmt.Sprintf(
			"Released delegate %s's isolation lane lock at %s without retiring it; the delegate's resumability, worktree, branch and uncommitted work are untouched. The lane is now switchable like any managed worktree, and a later send re-locks it.",
			id, lanePath),
	}
}

// ParseListArgs parses and validates manage_worktree list pagination arguments.
func ParseListArgs(args map[string]any) (limit, offset int, hasLimit, hasOffset bool, err error) {
	limit = defaultListLimit
	if raw, ok := args["limit"]; ok {
		hasLimit = true
		switch v := raw.(type) {
		case float64:
			if v <= 0 {
				return 0, 0, false, false, ErrInvalidLimit
			}
			limit = int(min(v, 1<<30))
		case int:
			if v <= 0 {
				return 0, 0, false, false, ErrInvalidLimit
			}
			limit = v
		default:
			return 0, 0, false, false, fmt.Errorf("invalid limit type %T", raw)
		}
	}
	if limit > maxListLimit {
		limit = maxListLimit
	}
	if raw, ok := args["offset"]; ok {
		hasOffset = true
		switch v := raw.(type) {
		case float64:
			if v < 0 {
				return 0, 0, false, false, ErrInvalidOffset
			}
			offset = int(min(v, 1<<30))
		case int:
			if v < 0 {
				return 0, 0, false, false, ErrInvalidOffset
			}
			offset = v
		default:
			return 0, 0, false, false, fmt.Errorf("invalid offset type %T", raw)
		}
	}
	return limit, offset, hasLimit, hasOffset, nil
}

// ParseSweepArgs validates manage_worktree sweep selector restrictions and
// orphaned_delegate_days lower bound.
func ParseSweepArgs(args map[string]any, minOrphanedDays float64) (float64, error) {
	for _, selector := range []string{"name", "id", "path"} {
		if value, _ := args[selector].(string); strings.TrimSpace(value) != "" {
			return 0, fmt.Errorf("manage_worktree sweep: %s is not accepted; sweep covers every managed worktree in this project; to clear one lane use remove with name and delete_branch=true, or dispose with the id of a worktree-isolated delegate this session owns", selector)
		}
	}
	orphanedDays, _ := args["orphaned_delegate_days"].(float64)
	if orphanedDays > 0 && orphanedDays < minOrphanedDays {
		return 0, fmt.Errorf("orphaned_delegate_days %.6g is below the supported minimum %.6g days: a live tree's activity evidence refreshes at most once a minute, so a shorter threshold could release a lane under a running delegate", orphanedDays, minOrphanedDays)
	}
	return orphanedDays, nil
}

// FormatCreateResponse renders a CreateResult into its tool output map.
func FormatCreateResponse(name string, res CreateResult) map[string]any {
	return map[string]any{
		"status":         "created",
		"path":           res.Path,
		"branch":         res.Branch,
		"base_sha":       res.BaseSHA,
		"main_repo_root": res.MainRoot,
		"message": fmt.Sprintf(
			"Created and entered worktree %q at %s (branch %s, base %s). Subsequent tools operate inside it; use manage_worktree exit to return to the main checkout.",
			name, res.Path, res.Branch, ShortSHA(res.BaseSHA)),
	}
}

// FormatSwitchResponse renders a SwitchResult into its tool output map.
func FormatSwitchResponse(res SwitchResult) map[string]any {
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
	}
}

// FormatAdoptResponse renders an AdoptResult into its tool output map.
func FormatAdoptResponse(res AdoptResult) map[string]any {
	return map[string]any{
		"status":   "adopted",
		"path":     res.Path,
		"name":     res.Name,
		"branch":   res.Branch,
		"base_sha": res.BaseSHA,
		"message": fmt.Sprintf(
			"Adopted the worktree at %s as managed worktree %q (branch %s). It is now switchable by name and subject to remove and sweep like any worktree evener created.",
			res.Path, res.Name, res.Branch),
	}
}

// FormatExitResponse renders an ExitResult into its tool output map.
func FormatExitResponse(res ExitResult) map[string]any {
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
	return out
}

// FormatRemoveResponse renders a RemoveResult into its tool output map.
func FormatRemoveResponse(name string, deleteBranch bool, res RemoveResult) map[string]any {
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
	return out
}

// FormatListResponse renders a ListResult into its tool output map.
func FormatListResponse(res ListResult, hasLimit, hasOffset bool, offset int) map[string]any {
	out := make([]map[string]any, len(res.Entries))
	for i, e := range res.Entries {
		out[i] = ListEntryToMap(e)
	}
	strays := make([]map[string]any, len(res.Unmanaged))
	for i, e := range res.Unmanaged {
		strays[i] = UnmanagedEntryToMap(e)
	}
	ret := map[string]any{
		"status":    "listed",
		"entries":   out,
		"unmanaged": strays,
		"message":   ListSummaryPagedWithTotals(res.Entries, res.Unmanaged, res.Truncated, res.NextOffset, res.TotalEntries, res.TotalUnmanaged),
	}
	if res.Truncated || hasLimit || hasOffset || offset > 0 {
		ret["total_entries"] = res.TotalEntries
		ret["total_unmanaged"] = res.TotalUnmanaged
		ret["truncated"] = res.Truncated
		if res.Truncated {
			ret["next_offset"] = res.NextOffset
		}
	}
	return ret
}

// FormatSweepResponse renders a SweepResult into its tool output map.
func FormatSweepResponse(res SweepResult) map[string]any {
	removed := SweepEntryMaps(res.Removed)
	skipped := SweepEntryMaps(res.Skipped)
	unlocked := SweepEntryMaps(res.Unlocked)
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
	}
}

// FormatDisposeResponse renders a DisposeResult into its tool output map.
func FormatDisposeResponse(res DisposeResult) map[string]any {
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
	return ret
}

// FormatUnlockResponse renders an UnlockResult into its tool output map.
func FormatUnlockResponse(res UnlockResult) map[string]any {
	return map[string]any{
		"status":  "unlocked",
		"id":      res.DelegateID,
		"path":    res.LanePath,
		"branch":  res.Branch,
		"message": res.Message,
	}
}

// Dispatch parses manage_worktree arguments, runs the requested operation, and
// formats the tool response. create, switch, adopt, exit, list, and sweep execute
// directly on r; remove, dispose, and unlock delegate to the caller's
// session-coupled functions (remove also runs on r when removeFn is nil).
func (r Runtime) Dispatch(
	ctx context.Context,
	args map[string]any,
	minOrphanedDays float64,
	beforeStrandedRelease func(string),
	recordLanded func(lane string),
	removeFn func(ctx context.Context, name string, force, forceDirty, deleteBranch bool) (RemoveResult, error),
	disposeFn func(ctx context.Context, id string, opts DisposeOptions) (DisposeResult, error),
	unlockFn func(ctx context.Context, id string) (UnlockResult, error),
) (any, error) {
	operation, _ := args["operation"].(string)
	switch operation {
	case "create":
		name, _ := args["name"].(string)
		if strings.TrimSpace(name) == "" {
			return nil, errors.New("manage_worktree create: name is required")
		}
		baseRef, _ := args["base_ref"].(string)
		res, err := r.Create(ctx, name, baseRef)
		if err != nil {
			return nil, err
		}
		return FormatCreateResponse(name, res), nil
	case "switch":
		name, hasName := args["name"].(string)
		path, hasPath := args["path"].(string)
		nameSet := hasName && strings.TrimSpace(name) != ""
		pathSet := hasPath && strings.TrimSpace(path) != ""
		if nameSet == pathSet {
			return nil, errors.New("manage_worktree switch: exactly one of name or path is required")
		}
		var (
			res SwitchResult
			err error
		)
		if nameSet {
			res, err = r.SwitchByName(ctx, name)
		} else {
			res, err = r.SwitchByPath(ctx, path)
		}
		if err != nil {
			return nil, err
		}
		return FormatSwitchResponse(res), nil
	case "adopt":
		path, _ := args["path"].(string)
		if strings.TrimSpace(path) == "" {
			return nil, errors.New("manage_worktree adopt: path is required")
		}
		res, err := r.Adopt(ctx, path)
		if err != nil {
			return nil, err
		}
		return FormatAdoptResponse(res), nil
	case "exit":
		res, err := r.ExitOp(ctx, recordLanded)
		if err != nil {
			return nil, err
		}
		return FormatExitResponse(res), nil
	case "remove":
		name, _ := args["name"].(string)
		if strings.TrimSpace(name) == "" {
			return nil, errors.New("manage_worktree remove: name is required")
		}
		force, _ := args["force"].(bool)
		forceDirty, _ := args["force_dirty"].(bool)
		deleteBranch, _ := args["delete_branch"].(bool)
		var (
			res RemoveResult
			err error
		)
		if removeFn != nil {
			res, err = removeFn(ctx, name, force, forceDirty, deleteBranch)
		} else {
			res, err = r.Remove(ctx, name, force, forceDirty, deleteBranch, recordLanded, nil, nil)
		}
		if err != nil {
			return nil, err
		}
		return FormatRemoveResponse(name, deleteBranch, res), nil
	case "list":
		limit, offset, hasLimit, hasOffset, err := ParseListArgs(args)
		if err != nil {
			return nil, err
		}
		res, err := r.List(ctx, limit, offset)
		if err != nil {
			return nil, err
		}
		return FormatListResponse(res, hasLimit, hasOffset, offset), nil
	case "sweep":
		orphanedDays, err := ParseSweepArgs(args, minOrphanedDays)
		if err != nil {
			return nil, err
		}
		res, err := r.Sweep(ctx, orphanedDays, beforeStrandedRelease)
		if err != nil {
			return nil, err
		}
		return FormatSweepResponse(res), nil
	case "dispose":
		id, _ := args["id"].(string)
		force, _ := args["force"].(bool)
		forceDirty, _ := args["force_dirty"].(bool)
		keepBranch, _ := args["keep_branch"].(bool)
		res, err := disposeFn(ctx, id, DisposeOptions{Force: force, ForceDirty: forceDirty, KeepBranch: keepBranch})
		if err != nil {
			return nil, err
		}
		return FormatDisposeResponse(res), nil
	case "unlock":
		id, _ := args["id"].(string)
		res, err := unlockFn(ctx, id)
		if err != nil {
			return nil, err
		}
		return FormatUnlockResponse(res), nil
	default:
		return nil, fmt.Errorf("manage_worktree: unknown operation %q", operation)
	}
}
