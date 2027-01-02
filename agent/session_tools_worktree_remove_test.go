package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/worktree"
)

// These are integration tests for the manage_worktree remove arm (spec §5
// remove). They reuse wtRepo/wtGit/wtLaunchSession from
// session_tools_worktree_create_test.go and session_tools_worktree_switch_test.go.
//
// This file is MIXED across the two lane harnesses; see docs/developing-evener/testing.md for the
// rule. A test whose subject is evener's own decision-making — which refusal rung
// fires, its error text, the restore-state bookkeeping, what evener wrote to its
// own sidecar — runs on the scripted git boundary (scriptedLaneRepo, driven
// through wtRepo's shared operation helpers). These stay on real git because
// their subject IS git's observable behavior:
//
//   - TestWorktreeRemove_BasicDispositionMatrix (the clean and force-dirty
//     arms) — clean proves real git deregistration and its porcelain registry;
//     force_dirty proves evener passes git's own force flag, which the scripted
//     remove ignores.
//   - TestWorktreeRemove_UntrackedDirtyRefusal — real git reports the untracked
//     file in its status output, and the refusal names it.
//   - TestWorktreeRemove_ForceDoesNotDiscardUncommitted — the dirty edit is to
//     a tracked file; the scripted model derives only untracked dirtiness, so
//     modified tracked files remain unmodeled and belong on real git.
//   - TestWorktreeRemove_DeleteBranchMergedDeletesAfterGate,
//     ...DeleteBranchUnmergedRefusesEvidenceSidecarKept,
//     ...DeleteBranchMergeTargetUnknownRefusesWithEvidence,
//     ...DetachedHeadReviewRefusesNeverInvokesLowercaseD — real ancestry. The
//     scripted model has no commit graph and refuses `merge-base --is-ancestor`
//     and `cherry` verdicts as unmodeled, so the real merge gate needs real git.
//   - TestWorktreeRemove_BranchCheckedOutElsewhereSurfacesLocation — git's own
//     one-checkout-per-branch rule and the location it reports
//   - TestWorktreeRemove_OwnMarkerCrashResidueAutoUnlocksAndProceeds — the proof
//     that the auto-unlock really happened is that git's `worktree remove`, which
//     refuses a locked entry, then succeeded. The model does not check locks on
//     remove, so a converted version would pass even if the unlock were skipped.
//   - TestWorktreeRemove_RemoveCurrentRestoresAndRelocks — real lock/unlock
//     effects read back through real `--porcelain`
//   - TestWorktreeRemove_DeleteSidecarFailsOnPermissionDenied,
//     ...CrashResidueUnlockFailsOnPermissionDenied,
//     ...RemoveCurrentUnlockBeforeRestoreFailsOnPermissionDenied — git's own
//     failure writing its lock marker into a read-only internal directory
//   - TestWorktreeRemove_TargetLockInspectionErrorsWhenGitUnavailable — the
//     absence of a git binary

// removeOp drives the remove operation through the registered tool surface.
func (r *wtRepo) removeOp(t *testing.T, args map[string]any) (map[string]any, error) {
	t.Helper()
	rt := r.s.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("registry is missing manage_worktree")
	}
	full := map[string]any{"operation": "remove"}
	maps.Copy(full, args)
	out, err := rt.Exec(t.Context(), r.s.currentEnv(), full)
	if err != nil {
		return nil, err
	}
	m, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("remove result is %T, want map[string]any", out)
	}
	return m, nil
}

func gitArgvRecordingRepoShim(t *testing.T, repoRoot string) (logPath string) {
	t.Helper()
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not available")
	}
	logPath = filepath.Join(t.TempDir(), "argv.log")
	script := "#!/bin/sh\necho \"$*\" >> '" + logPath + "'\nexec '" + realGit + "' \"$@\"\n"
	writeRepoGitShim(t, repoRoot, script)
	return logPath
}

// --- 1: clean remove ---

// TestWorktreeRemove_NotInGitRepo covers worktreeRemove's own "not in a git
// repository" guard.
func TestWorktreeRemove_NotInGitRepo(t *testing.T) {
	t.Parallel()
	dir := t.TempDir() // not a git repo at all; no git boundary is reached
	s := newSession(t, withDir(dir))
	_, err := s.worktreeRemove(context.Background(), "x", false, false, false)
	if err == nil || !strings.Contains(err.Error(), "not in a git repository") {
		t.Fatalf("remove outside a git repo: err = %v, want the not-in-a-git-repository error", err)
	}
}

// TestWorktreeRemove_DispatchRequiresName covers the manage_worktree tool
// dispatch layer's own "name is required" guard for the "remove" operation,
// mirroring TestWorktreeCreate_RejectsInvalidName's empty-name case for
// create but for remove's own case arm.
func TestWorktreeRemove_DispatchRequiresName(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	_, err := r.removeOp(t, map[string]any{"name": ""})
	if err == nil || !strings.Contains(err.Error(), "name is required") {
		t.Fatalf("remove with empty name: err = %v, want it to contain %q", err, "name is required")
	}
}

// TestWorktreeRemove_TargetLockInspectionErrorsWhenGitUnavailable covers a
// remove that cannot read git's worktree list, which says whether the target is
// locked and what else is inside it: it keeps the target.
//
// REAL git: the subject is the ABSENCE of a git binary; a scripted runner would
// answer every command, leaving nothing missing to prove anything about.
func TestWorktreeRemove_TargetLockInspectionErrorsWhenGitUnavailable(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	path := r.addManagedWorktreeFixture(t, "lane")
	restore := hideGitInRepo(t, r.mainRoot)

	_, err := r.removeOp(t, map[string]any{"name": "lane"})
	restore()
	if err == nil {
		t.Fatal("remove succeeded with git hidden")
	}
	r.assertLaneManageable(t, "lane", path)
}

// TestWorktreeRemove_CrashResidueUnlockFailsOnPermissionDenied covers step
// 3's EvRemoveTarget ActUnlockProceed branch's own `git worktree unlock`
// failure: the target carries this session's own stale marker (crash
// residue) while the session is NOT currently inside it, so Decide resolves
// to ActUnlockProceed — but the unlock command itself fails because its
// internal .git/worktrees/<id> directory is read-only.
//
// REAL git: the failure under test is git's own, removing its lock marker from a
// directory it cannot write.
func TestWorktreeRemove_CrashResidueUnlockFailsOnPermissionDenied(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	path := r.addManagedWorktreeFixture(t, "lane")
	// Simulate a crash that left this session's own lock behind on a
	// worktree it is not currently in (mirrors
	// TestWorktreeRemove_OwnMarkerCrashResidueAutoUnlocksAndProceeds' setup).
	ownReason := worktree.FormatSessionMarker(r.s.id)
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", ownReason, path)

	internalDir := worktreeInternalDir(t, r.mainRoot, path)
	chmodReadOnly(t, internalDir)

	_, err := r.removeOp(t, map[string]any{"name": "lane"})
	if err == nil || !strings.Contains(err.Error(), "unlocking crash-residue lock") {
		t.Fatalf("remove with the crash-residue unlock failing: err = %v, want the unlocking-crash-residue-lock error", err)
	}
}

// TestWorktreeRemove_SidecarGarbageJSONErrors covers step 5's sidecar-read
// error branch for a genuinely corrupt (not merely absent) sidecar: garbage
// JSON makes worktree.ReadSidecar fail with a decode error, which is NOT
// os.IsNotExist, so remove must surface it as a distinct "reading metadata"
// error rather than the "no metadata sidecar" unmanaged-provenance message.
func TestWorktreeRemove_SidecarGarbageJSONErrors(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	path := sr.addManagedLane(t, "lane")
	canonicalMain := r.canonicalMain(t)
	metaDir := r.metaDir(t, canonicalMain)
	sidecarPath := filepath.Join(metaDir, worktree.EncodeSidecarName("lane")+".json")
	if err := os.WriteFile(sidecarPath, []byte("not valid json{{{"), 0o644); err != nil {
		t.Fatalf("corrupt sidecar: %v", err)
	}

	_, err := r.removeOp(t, map[string]any{"name": "lane", "force": true})
	if err == nil || !strings.Contains(err.Error(), "reading metadata") {
		t.Fatalf("remove with a corrupt sidecar: err = %v, want the reading-metadata error", err)
	}
	if _, statErr := os.Stat(filepath.Join(path, ".git")); statErr != nil {
		t.Errorf("worktree removed despite the sidecar read failure: %v", statErr)
	}
}

// TestWorktreeRemove_DirtyCheckErrorsOnSecondPorcelainCallSurfacesCleanTreeError
// covers step 6's CleanTree error branch: the earlier lock inspection call (1st
// `worktree list --porcelain`, step 3) must succeed, but the `git -C <target>
// status --porcelain=v1 --untracked-files=all` call CleanTree makes must
// fail.
func TestWorktreeRemove_DirtyCheckErrorsWhenStatusFails(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	path := sr.addManagedLane(t, "lane")

	sr.failGitArgs("-C", path, "status", "--porcelain=v1", "--untracked-files=all")

	_, err := sr.wt().removeOp(t, map[string]any{"name": "lane"})
	if err == nil || !strings.Contains(err.Error(), "checking for uncommitted changes") {
		t.Fatalf("remove with the dirtiness-check status call failing: err = %v, want the checking-for-uncommitted-changes error", err)
	}
}

// TestWorktreeRemove_UnmanagedProvenanceRefused covers remove targets that
// resolve to no managed sidecar record and are refused before any removal.
func TestWorktreeRemove_UnmanagedProvenanceRefused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		args     map[string]any
		arrange  func(t *testing.T, r *wtRepo)
		wantText string
	}{
		{
			name: "nonexistent lane",
			args: map[string]any{"name": "never-created"},
		},
		{
			name: "target escapes managed dir through symlink",
			args: map[string]any{"name": "escape", "force": true},
			arrange: func(t *testing.T, r *wtRepo) {
				canonicalMain := r.canonicalMain(t)
				target := r.managedPath(t, canonicalMain, "escape")
				if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
					t.Fatalf("mkdir managed dir: %v", err)
				}
				outside := t.TempDir()
				if err := os.Symlink(outside, target); err != nil {
					t.Fatalf("symlink escape: %v", err)
				}
			},
			wantText: "is not a managed worktree",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newScriptedLaneRepo(t).wt()
			if tc.arrange != nil {
				tc.arrange(t, r)
			}
			_, err := r.removeOp(t, tc.args)
			if err == nil {
				t.Fatalf("remove of %s: expected an error", tc.name)
			}
			if tc.wantText != "" && !strings.Contains(err.Error(), tc.wantText) {
				t.Errorf("error = %q, want it to contain %q", err.Error(), tc.wantText)
			}
		})
	}
}

// force does not replace a missing record: a worktree without one is not
// evener's to remove.
func TestWorktreeRemove_ForceKeepsLaneWithoutSidecar(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	const name = "sidecar-less"
	path := h.createExitedLane(t, name)
	if err := worktree.DeleteSidecar(h.metaDir(), name); err != nil {
		t.Fatalf("delete sidecar fixture: %v", err)
	}

	out, err := h.exec(map[string]any{"operation": "remove", "name": name, "force": true, "delete_branch": true})
	if err == nil {
		t.Fatalf("forced sidecar-less removal = %#v, want a refusal", out)
	}
	if h.git.entry(path) == nil {
		t.Fatal("refused removal took the lane")
	}
	if _, exists := h.git.branches[name]; !exists {
		t.Fatalf("refused removal deleted branch %q", name)
	}
}

// REAL git: the clean arm proves git really deregistered the worktree, and the
// force_dirty arm proves evener actually passes git's force flag — the scripted
// model's remove ignores force, so a converted force case would pass without it.
func TestWorktreeRemove_BasicDispositionMatrix(t *testing.T) {
	t.Run("clean", func(t *testing.T) {
		t.Parallel()
		r := newWorktreeRepo(t)
		canonicalMain := r.canonicalMain(t)
		metaDir := r.metaDir(t, canonicalMain)
		res, err := r.create(t, map[string]any{"name": "clean-lane"})
		if err != nil {
			t.Fatalf("create clean-lane: %v", err)
		}
		cleanPath := res["path"].(string)

		out, err := r.removeOp(t, map[string]any{"name": "clean-lane"})
		if err != nil {
			t.Fatalf("clean remove: %v", err)
		}
		if out["path"] != cleanPath {
			t.Errorf("clean remove path = %v, want %s", out["path"], cleanPath)
		}
		if out["branch_deleted"] != false {
			t.Errorf("clean branch_deleted = %v, want false (delete_branch not requested)", out["branch_deleted"])
		}
		if _, statErr := os.Stat(cleanPath); !os.IsNotExist(statErr) {
			t.Errorf("clean-lane worktree dir survived remove: err=%v", statErr)
		}
		out2 := wtGit(t, r.mainRoot, "worktree", "list", "--porcelain")
		for _, e := range worktree.ParsePorcelain(out2) {
			if filepath.Clean(e.Path) == filepath.Clean(cleanPath) {
				t.Errorf("git worktree list still shows removed clean-lane: %+v", e)
			}
		}
		// delete_branch was not requested: the branch survives, and the sidecar
		// stays (marked worktree_removed) per spec §5 remove step 10.
		if !branchExistsInRepo(t, r.mainRoot, "clean-lane") {
			t.Error("clean-lane branch removed despite delete_branch not being requested")
		}
		sc, scErr := worktree.ReadSidecar(metaDir, "clean-lane")
		if scErr != nil {
			t.Fatalf("read clean-lane sidecar: %v", scErr)
		}
		if !sc.WorktreeRemoved {
			t.Error("clean-lane sidecar worktree_removed not marked true")
		}
		if sc.TipSHAAtRemoval != r.head {
			t.Errorf("clean-lane sidecar tip_sha_at_removal = %q, want %q", sc.TipSHAAtRemoval, r.head)
		}
	})

	t.Run("force dirty", func(t *testing.T) {
		t.Parallel()
		r := newWorktreeRepo(t)
		res, err := r.create(t, map[string]any{"name": "force-dirty-lane"})
		if err != nil {
			t.Fatalf("create force-dirty-lane: %v", err)
		}
		forcePath := res["path"].(string)
		if err := os.WriteFile(filepath.Join(forcePath, "dirty.txt"), []byte("uncommitted\n"), 0o644); err != nil {
			t.Fatalf("write force-dirty-lane dirty file: %v", err)
		}
		if _, err := r.removeOp(t, map[string]any{"name": "force-dirty-lane", "force_dirty": true}); err != nil {
			t.Fatalf("force_dirty remove: %v", err)
		}
		if _, statErr := os.Stat(forcePath); !os.IsNotExist(statErr) {
			t.Errorf("force-dirty-lane worktree dir survived remove: err=%v", statErr)
		}
	})
}

// TestWorktreeRemove_UntrackedDirtyRefusal covers the refusal to remove a lane
// holding an untracked file without force_dirty; real git reports the
// untracked file in its status output.
func TestWorktreeRemove_UntrackedDirtyRefusal(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	res, err := r.create(t, map[string]any{"name": "dirty-lane"})
	if err != nil {
		t.Fatalf("create dirty-lane: %v", err)
	}
	dirtyPath := res["path"].(string)
	if err := os.WriteFile(filepath.Join(dirtyPath, "dirty.txt"), []byte("uncommitted\n"), 0o644); err != nil {
		t.Fatalf("write dirty-lane dirty file: %v", err)
	}
	before := r.s.currentEnv().WorkingDirectory()
	_, err = r.removeOp(t, map[string]any{"name": "dirty-lane"})
	if err == nil {
		t.Fatal("expected remove of dirty-lane without force to error")
	}
	if !strings.Contains(err.Error(), "has uncommitted changes") {
		t.Errorf("dirty-lane error = %q, want it to explain uncommitted changes", err.Error())
	}
	if !strings.Contains(err.Error(), "dirty.txt") {
		t.Errorf("dirty-lane error must list the offending file, got: %v", err)
	}
	if got := r.s.currentEnv().WorkingDirectory(); got != before {
		t.Errorf("env changed on a refused dirty-lane remove: got %q, want unchanged %q", got, before)
	}
	if _, statErr := os.Stat(dirtyPath); statErr != nil {
		t.Errorf("dirty-lane removed despite the refusal: %v", statErr)
	}
}

// force_dirty is the consent that removes a lane with uncommitted changes, and a
// session standing in that lane is returned to its root.
func TestWorktreeRemove_ForceDirtyRemovesDirtyCurrentLane(t *testing.T) {
	t.Parallel()
	h, faults := newWorktreeFaultSession(t)
	const name = "dirty-current"
	path := scriptedCreate(t, h, name)
	faults.dirty[path] = "?? uncommitted.txt\n"

	out, err := h.exec(map[string]any{"operation": "remove", "name": name, "force_dirty": true, "delete_branch": true})
	if err != nil {
		t.Fatalf("forced dirty current removal: %v", err)
	}
	if out["branch_deleted"] != true || h.git.entry(path) != nil {
		t.Fatalf("forced dirty removal = %#v, entry=%#v", out, h.git.entry(path))
	}
	h.requireNoSidecar(t, name)
	h.requireAtRoot(t)
}

// A remove that is refused or fails keeps the lane, its branch and its sidecar,
// and leaves the session where it was.
func TestWorktreeRemove_RefusalLeavesLaneBranchAndSidecar(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		args      map[string]any
		setup     func(h *scriptedWorktreeSession, f *worktreeFaults, name, path string)
		check     func(h *scriptedWorktreeSession, path string)
		noSidecar bool
	}{
		{
			name: "lock listing fails",
			setup: func(_ *scriptedWorktreeSession, f *worktreeFaults, _, _ string) {
				f.listErr = errors.New("scripted remove list failure")
			},
		},
		{
			name:      "no sidecar and no force",
			noSidecar: true,
			setup: func(h *scriptedWorktreeSession, _ *worktreeFaults, name, _ string) {
				if err := worktree.DeleteSidecar(h.metaDir(), name); err != nil {
					h.t.Fatalf("delete sidecar fixture: %v", err)
				}
			},
		},
		{
			name: "uncommitted changes",
			setup: func(_ *scriptedWorktreeSession, f *worktreeFaults, _, path string) {
				f.dirty[path] = "?? must-survive.txt\n"
			},
		},
		{
			name: "force does not bypass the uncommitted changes guard",
			args: map[string]any{"force": true},
			setup: func(_ *scriptedWorktreeSession, f *worktreeFaults, _, path string) {
				f.dirty[path] = "?? must-survive.txt\n"
			},
		},
		{
			name: "own crash residue lock cannot be released",
			setup: func(h *scriptedWorktreeSession, f *worktreeFaults, _, path string) {
				h.setLock(path, worktree.FormatSessionMarker(h.s.id))
				f.unlockErr[path] = errors.New("scripted residue unlock failure")
			},
			check: func(h *scriptedWorktreeSession, path string) { h.requireOwnLock(h.t, path) },
		},
		{
			name: "git worktree remove fails",
			setup: func(_ *scriptedWorktreeSession, f *worktreeFaults, _, path string) {
				f.removeErr[path] = errors.New("scripted remove failure")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, faults := newWorktreeFaultSession(t)
			const name = "guarded"
			path := h.createExitedLane(t, name)
			tc.setup(h, faults, name, path)

			args := map[string]any{"operation": "remove", "name": name, "delete_branch": true}
			maps.Copy(args, tc.args)
			if _, err := h.exec(args); err == nil {
				t.Fatal("remove succeeded")
			}
			if h.git.entry(path) == nil {
				t.Fatal("refused remove deregistered the lane")
			}
			if _, ok := h.git.branches[name]; !ok {
				t.Fatal("refused remove deleted the branch")
			}
			if !tc.noSidecar {
				sc, err := worktree.ReadSidecar(h.metaDir(), name)
				if err != nil {
					t.Fatalf("refused remove lost the sidecar: %v", err)
				}
				if sc.WorktreeRemoved {
					t.Fatal("refused remove marked the sidecar removed")
				}
			}
			if tc.check != nil {
				tc.check(h, path)
			}
			h.requireAtRoot(t)
		})
	}
}

// --- 4: delete_branch on a merged branch deletes with -D after the gate ---

// REAL git: the gate's MERGED verdict comes from real ancestry after a real
// fast-forward, and the branch really leaves the ref store.
func TestWorktreeRemove_DeleteBranchMergedDeletesAfterGate(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	path := r.addManagedWorktreeFixture(t, "lane")
	if err := os.WriteFile(filepath.Join(path, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	wtGit(t, path, "add", "a.txt")
	wtGit(t, path, "commit", "-m", "advance lane")

	// Fast-forward main to lane's tip so the ancestry arm holds.
	wtGit(t, r.mainRoot, "merge", "--ff-only", "lane")

	out, err := r.removeOp(t, map[string]any{"name": "lane", "delete_branch": true})
	if err != nil {
		t.Fatalf("remove: %v", err)
	}
	if out["branch_deleted"] != true {
		t.Errorf("branch_deleted = %v, want true (lane is merged into main)", out["branch_deleted"])
	}
	if branchExistsInRepo(t, r.mainRoot, "lane") {
		t.Error("branch survived a merged delete_branch remove")
	}
	canonicalMain := r.canonicalMain(t)
	if _, scErr := worktree.ReadSidecar(r.metaDir(t, canonicalMain), "lane"); !os.IsNotExist(scErr) {
		t.Errorf("sidecar survived: err=%v", scErr)
	}
}

// TestWorktreeRemove_DeleteBranchTipLookupErrorsKeepsBranch covers
// worktreeRemove's own delete_branch tipErr branch: the `rev-parse --verify
// refs/heads/<name>` call the branch-tip lookup makes fails, surfaced as a
// "branch not found" BranchKeptReason rather than aborting the whole call
// (the worktree is already removed by step 8 at this point).
func TestWorktreeRemove_DeleteBranchTipLookupErrorsKeepsBranch(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	sr.addManagedLane(t, "lane")

	sr.failGitArgs("rev-parse", "--verify", "refs/heads/lane")

	out, err := sr.wt().removeOp(t, map[string]any{"name": "lane", "delete_branch": true})
	if err != nil {
		t.Fatalf("remove: %v", err)
	}
	if out["branch_deleted"] != false {
		t.Errorf("branch_deleted = %v, want false", out["branch_deleted"])
	}
	reason, _ := out["branch_kept_reason"].(string)
	if !strings.Contains(reason, "not found") {
		t.Errorf("branch_kept_reason = %q, want it to explain the branch lookup failed", reason)
	}
	// The branch itself is untouched (the failure was in inspecting it, not
	// deleting it) — it still exists.
	if !sr.branchExists(t, "lane") {
		t.Error("branch removed despite the tip lookup failing")
	}
}

// TestWorktreeRemove_DeleteBranchMergeTargetUnknownRefusesWithEvidence
// covers worktree.Merged's TargetUnknown arm surfacing through
// worktreeRemove's own delete_branch evidence message: the lane's recorded
// merge_target branch no longer exists anywhere (deleted after the lane was
// created), so Merged cannot judge it at all.
//
// REAL git: TargetUnknown is a fact about the real ref store — neither a local
// nor a remote-tracking ref by that name resolves — and the lane must carry a
// real commit past its base for the gate to be consulted at all.
func TestWorktreeRemove_DeleteBranchMergeTargetUnknownRefusesWithEvidence(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	wtGit(t, r.mainRoot, "checkout", "-q", "-b", "feature")
	path := r.addManagedWorktreeFixture(t, "lane")
	if err := os.WriteFile(filepath.Join(path, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	wtGit(t, path, "add", "a.txt")
	wtGit(t, path, "commit", "-m", "advance lane")
	// The recorded merge_target ("feature") is gone: the lane's sidecar still
	// names it, but no local or remote-tracking ref by that name exists.
	wtGit(t, r.mainRoot, "checkout", "-q", "main")
	wtGit(t, r.mainRoot, "branch", "-D", "feature")

	canonicalMain := r.canonicalMain(t)
	sc, scErr := worktree.ReadSidecar(r.metaDir(t, canonicalMain), "lane")
	if scErr != nil {
		t.Fatalf("read sidecar: %v", scErr)
	}
	if sc.MergeTarget != "feature" {
		t.Fatalf("fixture invalid: sidecar merge_target = %q, want feature", sc.MergeTarget)
	}

	out, err := r.removeOp(t, map[string]any{"name": "lane", "delete_branch": true})
	if err != nil {
		t.Fatalf("remove: %v", err)
	}
	if out["branch_deleted"] != false {
		t.Errorf("branch_deleted = %v, want false (merge target unknown)", out["branch_deleted"])
	}
	reason, _ := out["branch_kept_reason"].(string)
	if !strings.Contains(reason, "merge target unknown") {
		t.Errorf("branch_kept_reason = %q, want it to explain the merge target is unknown", reason)
	}
	if !branchExistsInRepo(t, r.mainRoot, "lane") {
		t.Error("branch removed despite an unknown merge target")
	}
}

// A merge check that cannot answer never counts as merged: the branch and its
// sidecar survive the failed remove.
func TestWorktreeRemove_MergeCheckFailureKeepsBranchAndSidecar(t *testing.T) {
	t.Parallel()
	h, faults := newWorktreeFaultSession(t)
	const name = "merge-error"
	path := h.createExitedLane(t, name)
	h.git.entry(path).head = "tip-merge-error"
	h.git.branches[name] = "tip-merge-error"
	faults.mergeMode = worktreeFaultMergeError

	if _, err := h.exec(map[string]any{"operation": "remove", "name": name, "delete_branch": true}); err == nil {
		t.Fatal("remove accepted a merge check failure")
	}
	if got := h.git.branches[name]; got != "tip-merge-error" {
		t.Fatalf("merge check failure changed branch %q to %q", name, got)
	}
	if _, err := worktree.ReadSidecar(h.metaDir(), name); err != nil {
		t.Fatalf("merge check failure lost the sidecar: %v", err)
	}
}

// TestWorktreeRemove_DeleteSidecarFailsOnPermissionDenied covers step 10's
// sidecar-deletion error branch (the branch-deleted arm): the metadata
// directory is made read-only right before the merged-branch delete lands,
// so the branch itself deletes cleanly but removing its now-orphaned
// sidecar file fails with a genuine permission error.
//
// REAL git: reaching the branch-deleted arm at all needs a real MERGED verdict
// over real commits, and the assertion that only the sidecar cleanup failed is
// checked against the real ref store.
func TestWorktreeRemove_DeleteSidecarFailsOnPermissionDenied(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	path := r.addManagedWorktreeFixture(t, "lane")
	if err := os.WriteFile(filepath.Join(path, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	wtGit(t, path, "add", "a.txt")
	wtGit(t, path, "commit", "-m", "advance lane")
	wtGit(t, r.mainRoot, "merge", "--ff-only", "lane")

	canonicalMain := r.canonicalMain(t)
	metaDir := r.metaDir(t, canonicalMain)
	chmodReadOnly(t, metaDir)

	_, err := r.removeOp(t, map[string]any{"name": "lane", "delete_branch": true})
	if err == nil || !strings.Contains(err.Error(), "deleting sidecar") {
		t.Fatalf("remove with a read-only metaDir: err = %v, want the deleting-sidecar error", err)
	}
	// The branch itself really was deleted (git's own dir, unaffected by
	// metaDir's permissions) — only the sidecar cleanup failed.
	if branchExistsInRepo(t, r.mainRoot, "lane") {
		t.Error("branch survived despite the merged-branch delete gate passing")
	}
}

// TestWorktreeRemove_MarkSidecarRemovedFailsOnPermissionDenied covers step
// 10's sidecar-mark-removed error branch (the survives, not-deleted arm):
// the sidecar FILE itself (not its directory) is made read-only, so
// UpdateSidecar's read succeeds but its atomic replace refuses the
// write-permission check on the unwritable target.
func TestWorktreeRemove_MarkSidecarRemovedFailsOnPermissionDenied(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	path := sr.addManagedLane(t, "lane")

	canonicalMain := r.canonicalMain(t)
	metaDir := r.metaDir(t, canonicalMain)
	sidecarPath := filepath.Join(metaDir, worktree.EncodeSidecarName("lane")+".json")
	if os.Getuid() == 0 {
		t.Skip("running as root: file permissions do not restrict writes")
	}
	if err := os.Chmod(sidecarPath, 0o444); err != nil {
		t.Fatalf("chmod sidecar read-only: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(sidecarPath, 0o644) })

	// No delete_branch: the worktree itself is removed cleanly (step 8), but
	// marking the surviving sidecar worktree_removed (step 10) fails.
	_, err := r.removeOp(t, map[string]any{"name": "lane"})
	if err == nil || !strings.Contains(err.Error(), "marking sidecar removed") {
		t.Fatalf("remove with a read-only sidecar file: err = %v, want the marking-sidecar-removed error", err)
	}
	if _, statErr := os.Stat(filepath.Join(path, ".git")); !os.IsNotExist(statErr) {
		t.Errorf("worktree survived despite step 8 succeeding: err=%v", statErr)
	}
}

// A remove whose sidecar bookkeeping fails reports the failure rather than
// claiming the lane cleanly removed.
func TestWorktreeRemove_SidecarBookkeepingFailureIsAnError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		deleteBranch bool
		seams        worktreeTestSeams
	}{
		{"marking the sidecar removed", false, worktreeTestSeams{updateSidecar: func(string, string, func(*worktree.Sidecar)) error {
			return errors.New("scripted update failure")
		}}},
		{"deleting the sidecar", true, worktreeTestSeams{deleteSidecar: func(string, string) error {
			return errors.New("scripted delete failure")
		}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, _ := newWorktreeFaultSession(t)
			const name = "bookkeeping"
			h.createExitedLane(t, name)
			installWorktreeSeams(t, h.s, tc.seams)

			if _, err := h.s.worktreeRemove(context.Background(), name, false, false, tc.deleteBranch); err == nil {
				t.Fatal("remove accepted a sidecar bookkeeping failure")
			}
		})
	}
}

// --- 5: delete_branch on an unmerged branch refuses with evidence, keeps the branch and sidecar ---

// REAL git: the refusal needs a genuinely UNMERGED tip. The scripted model has
// no commit graph and refuses `merge-base --is-ancestor` and `cherry` verdicts
// as unmodeled, so this ancestry arm stays on real git.
func TestWorktreeRemove_DeleteBranchUnmergedRefusesEvidenceSidecarKept(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	path := r.addManagedWorktreeFixture(t, "lane")
	if err := os.WriteFile(filepath.Join(path, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	wtGit(t, path, "add", "a.txt")
	wtGit(t, path, "commit", "-m", "advance lane")
	laneTip := strings.TrimSpace(wtGit(t, path, "rev-parse", "HEAD"))

	// main is NOT advanced: lane is never merged.
	logPath := gitArgvRecordingRepoShim(t, r.mainRoot)

	out, err := r.removeOp(t, map[string]any{"name": "lane", "delete_branch": true})
	if err != nil {
		t.Fatalf("remove: %v", err)
	}
	if out["branch_deleted"] != false {
		t.Errorf("branch_deleted = %v, want false (lane is unmerged)", out["branch_deleted"])
	}
	reason, _ := out["branch_kept_reason"].(string)
	if reason == "" {
		t.Fatal("expected branch_kept_reason evidence for an unmerged refusal")
	}
	if !strings.Contains(reason, `branch "lane" is not merged into`) {
		t.Errorf("branch_kept_reason = %q, want it to say the branch is not merged into the target", reason)
	}
	if b, readErr := os.ReadFile(logPath); readErr == nil {
		for line := range strings.SplitSeq(strings.TrimSpace(string(b)), "\n") {
			fields := stripSafeWorktreeGitArgs(strings.Fields(line))
			if len(fields) >= 2 && fields[0] == "branch" && fields[1] == "-d" {
				t.Fatalf("git branch -d was invoked despite evener's merge gate: %q", line)
			}
		}
	}
	if !branchExistsInRepo(t, r.mainRoot, "lane") {
		t.Error("branch was deleted despite being unmerged")
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Errorf("worktree dir survived remove: err=%v", statErr)
	}

	canonicalMain := r.canonicalMain(t)
	sc, scErr := worktree.ReadSidecar(r.metaDir(t, canonicalMain), "lane")
	if scErr != nil {
		t.Fatalf("sidecar deleted despite the unmerged refusal: %v", scErr)
	}
	if !sc.WorktreeRemoved {
		t.Error("sidecar worktree_removed not marked true")
	}
	if sc.TipSHAAtRemoval != laneTip {
		t.Errorf("sidecar tip_sha_at_removal = %q, want lane's tip %q", sc.TipSHAAtRemoval, laneTip)
	}
}

// force is the consent that deletes a branch the merge gate would keep; without
// it the branch of an unmerged lane survives the remove.
func TestWorktreeRemove_ForceDeletesUnmergedBranch(t *testing.T) {
	t.Parallel()
	h, faults := newWorktreeFaultSession(t)
	faults.mergeMode = worktreeFaultUnmerged

	kept := h.createExitedLane(t, "unmerged")
	h.git.entry(kept).head = "tip-unmerged"
	h.git.branches["unmerged"] = "tip-unmerged"
	out, err := h.exec(map[string]any{"operation": "remove", "name": "unmerged", "delete_branch": true})
	if err != nil {
		t.Fatalf("unmerged removal: %v", err)
	}
	if out["branch_deleted"] != false {
		t.Fatalf("unmerged branch disposition = %#v, want kept", out)
	}
	if _, ok := h.git.branches["unmerged"]; !ok {
		t.Fatal("unmerged branch was deleted without force")
	}

	forced := h.createExitedLane(t, "forced")
	h.git.entry(forced).head = "tip-forced"
	h.git.branches["forced"] = "tip-forced"
	out, err = h.exec(map[string]any{"operation": "remove", "name": "forced", "force": true, "delete_branch": true})
	if err != nil || out["branch_deleted"] != true {
		t.Fatalf("forced branch deletion = (%#v, %v)", out, err)
	}
	if _, ok := h.git.branches["forced"]; ok {
		t.Fatal("forced removal kept the branch")
	}
	h.requireNoSidecar(t, "forced")
}

// --- 6: detached-HEAD-review fixture — evener's own gate refuses where `-d` would succeed ---

// REAL git: the trap only exists against real git — `branch -d` under a real
// detached HEAD at the lane's tip would succeed, and the argv log that proves
// evener never issued it comes from a real git shim.
func TestWorktreeRemove_DetachedHeadReviewRefusesNeverInvokesLowercaseD(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	path := r.addManagedWorktreeFixture(t, "feature")
	if err := os.WriteFile(filepath.Join(path, "f.txt"), []byte("f\n"), 0o644); err != nil {
		t.Fatalf("write f.txt: %v", err)
	}
	wtGit(t, path, "add", "f.txt")
	wtGit(t, path, "commit", "-m", "advance feature")
	featureTip := strings.TrimSpace(wtGit(t, path, "rev-parse", "HEAD"))

	// Detach the main checkout's HEAD directly at feature's tip. Under a
	// review-of-the-tip workflow this is exactly the scenario rev-6 review
	// caught: `git branch -d feature` run from here would see feature as
	// trivially merged into the current (detached) HEAD and succeed — but
	// main's actual branch ref never moved, so evener's own gate (which never
	// consults HEAD) must refuse.
	wtGit(t, r.mainRoot, "checkout", "--detach", featureTip)

	logPath := gitArgvRecordingRepoShim(t, r.mainRoot)

	out, err := r.removeOp(t, map[string]any{"name": "feature", "delete_branch": true})
	if err != nil {
		t.Fatalf("remove: %v", err)
	}
	if out["branch_deleted"] != false {
		t.Errorf("branch_deleted = %v, want false (evener's gate must refuse despite `-d` would succeed here)", out["branch_deleted"])
	}
	if !branchExistsInRepo(t, r.mainRoot, "feature") {
		t.Error("branch was deleted despite the detached-HEAD-review trap")
	}

	log, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("read shim log: %v", readErr)
	}
	logStr := string(log)
	if logStr == "" {
		t.Fatal("shim recorded no git invocations; the shim was not exercised")
	}
	for line := range strings.SplitSeq(strings.TrimSpace(logStr), "\n") {
		fields := stripSafeWorktreeGitArgs(strings.Fields(line))
		for i, f := range fields {
			if f == "-d" && i > 0 && fields[0] == "branch" {
				t.Fatalf("git branch -d was invoked (must always be -D, gated): %q", line)
			}
		}
	}
}

// Commits made on a detached HEAD have no ref, so removing the lane folder
// leaves them unreferenced.
func TestWorktreeRemove_DetachedHeadCommitsNeedForce(t *testing.T) {
	t.Parallel()
	// onBranch keeps a second ref on the commit, so removal loses nothing.
	for _, tc := range []struct {
		name     string
		args     map[string]any
		onBranch bool
		removed  bool
	}{
		{name: "refused", args: map[string]any{}},
		{name: "refused with delete_branch", args: map[string]any{"delete_branch": true}},
		{name: "refused with force_dirty", args: map[string]any{"force_dirty": true}},
		{name: "force discards", args: map[string]any{"force": true}, removed: true},
		{name: "commit held by a branch", args: map[string]any{}, onBranch: true, removed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			lanePath, tip := r.commitDetachedLane(t)
			if tc.onBranch {
				wtGit(t, lanePath, "branch", "holder")
			}

			tc.args["name"] = "lane"
			_, err := r.removeOp(t, tc.args)

			if tc.removed {
				if err != nil || worktree.CheckoutPresent(lanePath) {
					t.Fatalf("remove: err=%v, lane present=%t, want removed", err, worktree.CheckoutPresent(lanePath))
				}
				return
			}
			if err == nil || !worktree.CheckoutPresent(lanePath) {
				t.Fatalf("remove: err=%v, lane present=%t, want a refusal", err, worktree.CheckoutPresent(lanePath))
			}
			if got := strings.TrimSpace(wtGit(t, lanePath, "rev-parse", "HEAD")); got != tip {
				t.Errorf("lane HEAD = %s, want %s", got, tip)
			}
			if !r.branchExists(t, "lane") {
				t.Error("refusal deleted the lane branch")
			}
		})
	}
}

// Forcing past detached-HEAD commits names the commit, so it can be recovered.
func TestWorktreeRemove_ForceReportsDiscardedDetachedHead(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	_, tip := r.commitDetachedLane(t)

	out, err := r.removeOp(t, map[string]any{"name": "lane", "force": true})
	if err != nil {
		t.Fatalf("remove: %v", err)
	}
	if warning, _ := out["warning"].(string); !strings.Contains(warning, tip) {
		t.Errorf("warning = %q, want the discarded HEAD %s", warning, tip)
	}
}

// A lane with nothing for HEAD to lose is removable without force.
func TestWorktreeRemove_NoHeadCommitToLose(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		args    map[string]any
		prepare func(t *testing.T, lanePath string)
	}{
		{name: "unborn HEAD", args: map[string]any{}, prepare: func(t *testing.T, lanePath string) {
			wtGit(t, lanePath, "switch", "--orphan", "empty")
		}},
		{name: "folder already gone", args: map[string]any{"force_dirty": true}, prepare: func(t *testing.T, lanePath string) {
			if err := os.RemoveAll(lanePath); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			lanePath := r.createExitedLane(t)
			tc.prepare(t, lanePath)
			tc.args["name"] = "lane"

			if _, err := r.removeOp(t, tc.args); err != nil {
				t.Fatalf("remove: %v", err)
			}
		})
	}
}

// createExitedLane creates the managed worktree "lane" and leaves it.
func (r *wtRepo) createExitedLane(t *testing.T) string {
	t.Helper()
	created, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}
	return created["path"].(string)
}

func (r *wtRepo) commitDetachedLane(t *testing.T) (path, tip string) {
	t.Helper()
	path = r.createExitedLane(t)
	wtGit(t, path, "checkout", "--detach")
	commitStableLaneChange(t, path)
	return path, strings.TrimSpace(wtGit(t, path, "rev-parse", "HEAD"))
}

// With the folder moved away, the worktree record is the only thing holding the
// commits, and removing the lane drops it.
func TestWorktreeRemove_MissingFolderDetachedCommitsNeedForce(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		force   bool
		removed bool
	}{
		{name: "refused"},
		{name: "force discards", force: true, removed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			lanePath, tip := r.commitDetachedLane(t)
			if err := os.Rename(lanePath, lanePath+".moved"); err != nil {
				t.Fatal(err)
			}

			out, err := r.removeOp(t, map[string]any{"name": "lane", "force_dirty": true, "force": tc.force})

			recorded := strings.Contains(wtGit(t, r.mainRoot, "worktree", "list", "--porcelain"), "HEAD "+tip)
			if tc.removed {
				if err != nil || recorded {
					t.Fatalf("remove: err=%v, record present=%t, want removed", err, recorded)
				}
				if warning, _ := out["warning"].(string); !strings.Contains(warning, tip) {
					t.Errorf("warning = %q, want the discarded HEAD %s", warning, tip)
				}
				return
			}
			if err == nil || !recorded {
				t.Fatalf("remove: err=%v, record present=%t, want a refusal", err, recorded)
			}
		})
	}
}

// --- 7: branch checked out elsewhere surfaces the checkout location ---

// REAL git: the only refusal in play is git's own one-checkout-per-branch rule,
// and the surfaced location is the path git itself reports.
func TestWorktreeRemove_BranchCheckedOutElsewhereSurfacesLocation(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	r.addManagedWorktreeFixture(t, "lane")

	// A second, non-managed checkout of the SAME branch (--force bypasses
	// git's normal one-checkout-per-branch rule) — lane is unchanged, so
	// evener's merge gate passes trivially, and the only refusal is git's own
	// "branch checked out elsewhere" rule at the `branch -D` step.
	otherPath := filepath.Join(realTempDirForTest(t), "other-checkout")
	wtGit(t, r.mainRoot, "worktree", "add", "--force", otherPath, "lane")

	out, err := r.removeOp(t, map[string]any{"name": "lane", "delete_branch": true})
	if err != nil {
		t.Fatalf("remove: %v", err)
	}
	if out["branch_deleted"] != false {
		t.Errorf("branch_deleted = %v, want false (checked out elsewhere)", out["branch_deleted"])
	}
	reason, _ := out["branch_kept_reason"].(string)
	if !strings.Contains(reason, otherPath) {
		t.Errorf("branch_kept_reason = %q, want it to name the checkout location %s", reason, otherPath)
	}
	if !branchExistsInRepo(t, r.mainRoot, "lane") {
		t.Error("branch was deleted despite being checked out elsewhere")
	}
}

// --- 8: foreign lock refuses regardless of force ---

func TestWorktreeRemove_ForeignLockRefusesRegardlessOfForce(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	path := sr.addManagedLane(t, "lane")

	foreignReason := worktree.FormatSessionMarker("01FOREIGNSESSIONID0000003")
	sr.setLaneLock(t, path, foreignReason)

	_, err := sr.wt().removeOp(t, map[string]any{"name": "lane", "force": true})
	if err == nil {
		t.Fatal("expected remove of a foreign-locked target to be refused even with force")
	}
	if !strings.Contains(err.Error(), foreignReason) {
		t.Errorf("error must name the foreign lock reason %q, got: %v", foreignReason, err)
	}
	if !strings.Contains(err.Error(), "force does not override a lock") {
		t.Errorf("error = %q, want it to contain %q", err.Error(), "force does not override a lock")
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Errorf("worktree removed despite the foreign-lock refusal: %v", statErr)
	}
	if got := sr.laneLockReason(t, path); got != foreignReason {
		t.Errorf("foreign lock mutated: got %q, want unchanged %q", got, foreignReason)
	}
}

// --- 9: own-marker crash residue auto-unlocks and proceeds ---

// REAL git: the proof that the auto-unlock happened is that git's own `worktree
// remove` — which refuses a LOCKED entry — then succeeded. The scripted model
// does not check locks on remove, so a converted version would pass even if the
// unlock were skipped entirely.
func TestWorktreeRemove_OwnMarkerCrashResidueAutoUnlocksAndProceeds(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	path := r.addManagedWorktreeFixture(t, "lane")

	// Simulate a crash that left this session's own lock behind on a
	// worktree it is not currently in.
	ownReason := worktree.FormatSessionMarker(r.s.id)
	wtGit(t, r.mainRoot, "worktree", "lock", "--reason", ownReason, path)

	if _, err := r.removeOp(t, map[string]any{"name": "lane"}); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Errorf("worktree survived remove of its own crash-residue lock: err=%v", statErr)
	}
}

// A refused remove of the lane the session occupies leaves the session in it,
// still holding its own lock unless another owner holds the lane.
func TestWorktreeRemove_CurrentLaneRefusalKeepsSessionInIt(t *testing.T) {
	t.Parallel()
	const foreign = "evener:foreign-current"
	cases := []struct {
		name    string
		args    map[string]any
		setup   func(h *scriptedWorktreeSession, f *worktreeFaults, path string)
		foreign bool
	}{
		{
			name: "uncommitted changes",
			setup: func(_ *scriptedWorktreeSession, f *worktreeFaults, path string) {
				f.dirty[path] = "?? uncommitted.txt\n"
			},
		},
		{
			name: "force does not bypass the uncommitted changes guard",
			args: map[string]any{"force": true},
			setup: func(_ *scriptedWorktreeSession, f *worktreeFaults, path string) {
				f.dirty[path] = "?? uncommitted.txt\n"
			},
		},
		{
			name:    "foreign lock",
			foreign: true,
			setup:   func(h *scriptedWorktreeSession, _ *worktreeFaults, path string) { h.setLock(path, foreign) },
		},
		{
			name: "own lock cannot be released before the restore",
			setup: func(_ *scriptedWorktreeSession, f *worktreeFaults, path string) {
				f.unlockErr[path] = errors.New("scripted remove unlock failure")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, faults := newWorktreeFaultSession(t)
			const name = "current"
			path := scriptedCreate(t, h, name)
			tc.setup(h, faults, path)

			args := map[string]any{"operation": "remove", "name": name}
			maps.Copy(args, tc.args)
			if _, err := h.exec(args); err == nil {
				t.Fatal("remove of the current lane succeeded")
			}
			h.requireCurrent(t, path, true)
			if tc.foreign {
				h.requireForeignLock(t, path, foreign)
			} else {
				h.requireOwnLock(t, path)
			}
			if _, err := worktree.ReadSidecar(h.metaDir(), name); err != nil {
				t.Fatalf("refused remove lost the sidecar: %v", err)
			}
		})
	}
}

// --- 10: remove-current restores and applies the restore-land relock rule ---

// TestWorktreeRemove_RemoveCurrentUnlockBeforeRestoreFailsOnPermissionDenied
// covers step 7's unlockAtRestore branch's own `git worktree unlock`
// failure: the session is currently inside the target with its own marker
// (EvRemoveCurrent -> ActUnlock), but the internal .git/worktrees/<id>
// directory backing the target has been made read-only.
//
// REAL git: the failure under test is git's own, removing its lock marker from a
// directory it cannot write.
func TestWorktreeRemove_RemoveCurrentUnlockBeforeRestoreFailsOnPermissionDenied(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	if !r.porcelainEntry(t, path).Locked {
		t.Fatal("fixture invalid: expected the lane to be locked (session is inside it)")
	}

	internalDir := worktreeInternalDir(t, r.mainRoot, path)
	chmodReadOnly(t, internalDir)

	_, err = r.removeOp(t, map[string]any{"name": "lane"})
	if err == nil || !strings.Contains(err.Error(), "unlocking before restore") {
		t.Fatalf("remove-current with the unlock-before-restore failing: err = %v, want the unlocking-before-restore error", err)
	}
}

// TestWorktreeRemove_GitWorktreeRemoveCommandFails covers step 8's own
// `git worktree remove` failure branch: every earlier check (lock, live
// work, sidecar ownership, dirtiness) passes, but the removal command itself
// fails.
func TestWorktreeRemove_GitWorktreeRemoveCommandFails(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	path := sr.addManagedLane(t, "lane")

	sr.failGitArgs("worktree", "remove", "--", path)

	_, err := sr.wt().removeOp(t, map[string]any{"name": "lane"})
	if err == nil || !strings.Contains(err.Error(), "git worktree remove failed") {
		t.Fatalf("remove with the git worktree remove command failing: err = %v, want the git-worktree-remove-failed error", err)
	}
	if _, statErr := os.Stat(filepath.Join(path, ".git")); statErr != nil {
		t.Errorf("worktree gone despite the remove command failing: %v", statErr)
	}
}

// REAL git: the restore-land rule's effect is a lock that really lands in git's
// registry on a lane git itself reports as unlocked, and the removed lane really
// leaves the registry.
func TestWorktreeRemove_RemoveCurrentRestoresAndRelocks(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	s2, r2, launchPath, pathWork := wtLaunchSession(t, r)

	if r2.porcelainEntry(t, launchPath).Locked {
		t.Fatal("launch worktree should still be unlocked before remove-current")
	}
	if !r2.porcelainEntry(t, pathWork).Locked {
		t.Fatal("work worktree should be locked (session is inside it)")
	}

	out, err := r2.removeOp(t, map[string]any{"name": "work"})
	if err != nil {
		t.Fatalf("remove-current: %v", err)
	}
	if out["path"] != pathWork {
		t.Errorf("remove path = %v, want %s", out["path"], pathWork)
	}
	if warning, _ := out["warning"].(string); warning != "" {
		t.Errorf("unexpected warning restoring into an unlocked managed launch root: %q", warning)
	}

	if got := s2.currentEnv().WorkingDirectory(); got != launchPath {
		t.Errorf("currentEnv WorkingDirectory = %q, want restored to %q", got, launchPath)
	}
	if _, statErr := os.Stat(pathWork); !os.IsNotExist(statErr) {
		t.Errorf("work worktree survived remove-current: err=%v", statErr)
	}

	// The restore landed in a managed worktree (launch) that was unlocked —
	// the idempotent restore-land rule must have taken this session's lock on
	// it (spec §5 "Restores follow the same rule").
	e := r2.porcelainEntry(t, launchPath)
	want := worktree.FormatSessionMarker(s2.id)
	if !e.Locked || e.LockReason != want {
		t.Errorf("launch worktree lock after remove-current = (%v,%q), want (%v,%q)", e.Locked, e.LockReason, true, want)
	}
}

// --- 11: remove-current with no safe restore env refuses ---

func TestWorktreeRemove_RemoveCurrentNoSafeRestoreEnvRefuses(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	canonicalMain := r.canonicalMain(t)
	launchPath := r.managedPath(t, canonicalMain, "launch")
	sr.addLane(t, "launch", launchPath)

	// A session launched directly inside a managed worktree, having never
	// gone through create/switch — no restore env was ever saved. Give it a
	// real sidecar (as a genuine prior `create` would have) so the isolated
	// behavior under test is step 7's no-safe-restore-env refusal, not step
	// 5's unmanaged-provenance refusal.
	r2 := sr.sessionAt(t, launchPath).wt()
	s2 := r2.s
	metaDir := r2.metaDir(t, canonicalMain)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatalf("mkdir metaDir: %v", err)
	}
	sc := worktree.Sidecar{
		Name:           "launch",
		Branch:         "launch",
		BaseSHA:        r.head,
		OriginalRoot:   canonicalMain,
		CreatorSession: s2.id,
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
	}
	if err := worktree.WriteSidecarExcl(metaDir, "launch", sc); err != nil {
		t.Fatalf("write sidecar: %v", err)
	}

	_, err := r2.removeOp(t, map[string]any{"name": "launch"})
	if err == nil {
		t.Fatal("expected remove-current with no safe restore env to be refused")
	}
	if !strings.Contains(err.Error(), "restore") {
		t.Errorf("error should explain the missing restore env, got: %v", err)
	}
	if !strings.Contains(err.Error(), "no safe restore env") {
		t.Errorf("error = %q, want it to contain %q", err.Error(), "no safe restore env")
	}
	if !strings.Contains(err.Error(), "refusing to remove the active root") {
		t.Errorf("error = %q, want it to contain %q", err.Error(), "refusing to remove the active root")
	}
	if _, statErr := os.Stat(launchPath); statErr != nil {
		t.Errorf("launch worktree removed despite the refusal: %v", statErr)
	}
	if got := s2.currentEnv().WorkingDirectory(); got != launchPath {
		t.Errorf("currentEnv WorkingDirectory = %q, want unchanged %q", got, launchPath)
	}
}

// TestWorktreeRemove_RemoveCurrentNoSafeRestoreEnvRefusesThroughSymlinkedLaunch
// is the symlinked-launch-path variant of
// TestWorktreeRemove_RemoveCurrentNoSafeRestoreEnvRefuses: the session's
// active root reaches the same managed worktree through a differently-spelled
// symlink rather than the canonical join of projectDir+name. The
// currentlyInside comparison in worktreeRemove must canonicalize the active
// root the same way canonicalTarget is already canonicalized, or this reads
// as "not inside" and mis-routes into the non-inside removal path — deleting
// the directory the session is actually rooted in, out from under it, with no
// safe-restore-env refusal and no warning.
func TestWorktreeRemove_RemoveCurrentNoSafeRestoreEnvRefusesThroughSymlinkedLaunch(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	canonicalMain := r.canonicalMain(t)
	launchPath := r.managedPath(t, canonicalMain, "launch")
	sr.addLane(t, "launch", launchPath)

	// A symlink elsewhere pointing at the real worktree directory, spelled
	// differently from the canonical projectDir+name join.
	aliasDir := t.TempDir()
	aliasPath := filepath.Join(aliasDir, "launch-alias")
	if err := os.Symlink(launchPath, aliasPath); err != nil {
		t.Fatalf("symlink launch alias: %v", err)
	}

	// A session launched directly inside the worktree via the symlinked
	// spelling, having never gone through create/switch — no restore env was
	// ever saved. Give it a real sidecar (as a genuine prior `create` would
	// have) so the isolated behavior under test is step 7's
	// no-safe-restore-env refusal, not step 5's unmanaged-provenance refusal.
	r2 := sr.sessionAt(t, aliasPath).wt()
	s2 := r2.s
	metaDir := r2.metaDir(t, canonicalMain)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatalf("mkdir metaDir: %v", err)
	}
	sc := worktree.Sidecar{
		Name:           "launch",
		Branch:         "launch",
		BaseSHA:        r.head,
		OriginalRoot:   canonicalMain,
		CreatorSession: s2.id,
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
	}
	if err := worktree.WriteSidecarExcl(metaDir, "launch", sc); err != nil {
		t.Fatalf("write sidecar: %v", err)
	}

	_, err := r2.removeOp(t, map[string]any{"name": "launch"})
	if err == nil {
		t.Fatal("expected remove-current (via symlinked launch path) with no safe restore env to be refused")
	}
	if !strings.Contains(err.Error(), "restore") {
		t.Errorf("error should explain the missing restore env, got: %v", err)
	}
	if _, statErr := os.Stat(launchPath); statErr != nil {
		t.Errorf("launch worktree removed despite the refusal: %v", statErr)
	}
	if got := s2.currentEnv().WorkingDirectory(); got != aliasPath {
		t.Errorf("currentEnv WorkingDirectory = %q, want unchanged %q", got, aliasPath)
	}
}

// --- 12: live-work guard, via the test-only stub seam ---

func TestWorktreeRemove_LiveWorkGuardRefusesViaStub(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	path := sr.addManagedLane(t, "lane")

	// worktreeLiveWorkStub stands in for Task 20's background-shell-job
	// launch-workdir field (spec §5 remove step 4's "New plumbing"); this
	// test exercises the guard CALL that Task 15 wires into the remove flow,
	// not the real job-store scan.
	r.s.worktree.Seams.LiveWorkStub = func(p string) []string {
		if p == filepath.Clean(path) {
			return []string{"job_abc123 (shell, running)"}
		}
		return nil
	}

	_, err := r.removeOp(t, map[string]any{"name": "lane", "force": true})
	if err == nil {
		t.Fatal("expected remove to be refused by the live-work guard")
	}
	if !strings.Contains(err.Error(), "job_abc123") {
		t.Errorf("error should surface the live-work evidence, got: %v", err)
	}
	if !strings.Contains(err.Error(), "live work under") {
		t.Errorf("error = %q, want it to contain %q", err.Error(), "live work under")
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Errorf("worktree removed despite the live-work guard: %v", statErr)
	}

	// Clearing the stub lets the same remove proceed.
	r.s.worktree.Seams.LiveWorkStub = nil
	if _, err := r.removeOp(t, map[string]any{"name": "lane"}); err != nil {
		t.Fatalf("remove after clearing the stub: %v", err)
	}
}

// A subagent whose session has no environment is never reported as live work.
func TestWorktreeLiveWorkUnder_IgnoresSubagentWithoutEnvironment(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	child := &Session{id: "no-environment-child"}
	h.s.subagents.track(&subagent{id: child.id, sess: child})
	t.Cleanup(func() { h.s.subagents.remove(child.id) })

	if live := h.s.liveWorkUnder(h.root); len(live) != 0 {
		t.Fatalf("live work = %v, want none", live)
	}
}

func removalCandidate(t *testing.T) (*scriptedLaneRepo, string) {
	t.Helper()
	sr := newScriptedLaneRepo(t)
	path := sr.addManagedLane(t, "lane")
	return sr, path
}

// When more than one remove guard would refuse, the earlier one wins and the
// later ones are never consulted: the lock check precedes the live-work scan,
// which precedes provenance, which precedes the dirtiness probe. A refusal
// leaves the lane in place.

func TestWorktreeRemove_ForeignLockIsRefusedBeforeLiveWorkIsScanned(t *testing.T) {
	t.Parallel()
	sr, path := removalCandidate(t)
	r := sr.wt()
	sr.setLaneLock(t, path, worktree.FormatSessionMarker("01FOREIGNSESSIONID0000004"))

	var scans atomic.Int32
	r.s.worktree.Seams.LiveWorkStub = func(string) []string {
		scans.Add(1)
		return []string{"job_abc123 (shell, running)"}
	}

	if _, err := r.removeOp(t, map[string]any{"name": "lane"}); err == nil {
		t.Fatal("remove of a foreign-locked, busy lane was not refused")
	}
	if got := scans.Load(); got != 0 {
		t.Errorf("live-work scan ran %d times after the lock already refused", got)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("lane removed despite the refusal: %v", err)
	}
}

func TestWorktreeRemove_LiveWorkIsRefusedBeforeTheDirtinessProbe(t *testing.T) {
	t.Parallel()
	sr, path := removalCandidate(t)
	r := sr.wt()
	r.s.worktree.Seams.LiveWorkStub = func(p string) []string {
		if p == filepath.Clean(path) {
			return []string{"job_abc123 (shell, running)"}
		}
		return nil
	}

	if _, err := r.removeOp(t, map[string]any{"name": "lane"}); err == nil {
		t.Fatal("remove of a lane with live work was not refused")
	}
	if sr.sawGitCommand("-C", path, "status") {
		t.Error("dirtiness probe ran after the live-work guard already refused")
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("lane removed despite the refusal: %v", err)
	}
}

func TestWorktreeRemove_MissingProvenanceIsRefusedBeforeTheDirtinessProbe(t *testing.T) {
	t.Parallel()
	sr, path := removalCandidate(t)
	r := sr.wt()
	metaDir := r.metaDir(t, r.canonicalMain(t))
	if err := r.s.worktreeRuntime().DeleteSidecar(metaDir, "lane"); err != nil {
		t.Fatalf("delete sidecar: %v", err)
	}

	if _, err := r.removeOp(t, map[string]any{"name": "lane"}); err == nil {
		t.Fatal("remove of a lane with no sidecar was not refused without force")
	}
	if sr.sawGitCommand("-C", path, "status") {
		t.Error("dirtiness probe ran after the provenance guard already refused")
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("lane removed despite the refusal: %v", err)
	}
}

// The negative assertions above are only meaningful if a remove that passes
// every guard does reach the dirtiness probe.
func TestWorktreeRemove_ACleanRemoveReachesTheDirtinessProbe(t *testing.T) {
	t.Parallel()
	sr, path := removalCandidate(t)

	if _, err := sr.wt().removeOp(t, map[string]any{"name": "lane"}); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if !sr.sawGitCommand("-C", path, "status") {
		t.Error("dirtiness probe was not recorded for a remove that passed every guard")
	}
}

// --- 13: cross-creator sidecar refuses without force ---

// TestWorktreeRemove_CrossCreatorUnlockedLaneProceeds covers the F1
// relaxation: an UNLOCKED lane created by another session is routine cleanup —
// the occupancy lock (not creator identity) is the safety mechanism, so remove
// proceeds without force. (A foreign-LOCKED lane is still refused at step 3;
// committed work is still protected by the merge gate; uncommitted work by
// force_dirty.) This inverts the pre-F1 cross-creator refusal.
func TestWorktreeRemove_CrossCreatorUnlockedLaneProceeds(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	path := sr.addManagedLane(t, "shared")

	r2 := sr.sessionAt(t, sr.mainRoot).wt()
	if r2.s.id == sr.s.id {
		t.Fatal("sessionAt returned the same session id")
	}

	if _, err := r2.removeOp(t, map[string]any{"name": "shared"}); err != nil {
		t.Fatalf("cross-creator remove of an unlocked lane should proceed without force, got: %v", err)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Errorf("worktree survived the cross-creator remove: err=%v", statErr)
	}
}

// TestWorktreeRemove_ForceDoesNotDiscardUncommitted covers the F3 fix: force
// overrides provenance/merge gating but NOT uncommitted work; a dirty tree is
// still refused (needs force_dirty), so forcing past a provenance refusal
// cannot silently discard an edit. The live S5 eval caught exactly this loss.
//
// REAL git: the scripted model derives only untracked dirtiness; the edit here is
// to a tracked file, whose modified status it leaves unmodeled, so real git is
// needed to prove the refusal fires.
func TestWorktreeRemove_ForceDoesNotDiscardUncommitted(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	path := r.addManagedWorktreeFixture(t, "dirtylane")
	// dirty the lane's checkout (uncommitted edit)
	if err := os.WriteFile(filepath.Join(path, "main.go"), []byte("package main // dirty\n"), 0o644); err != nil {
		t.Fatalf("dirty write: %v", err)
	}

	// force:true (no force_dirty) must still refuse and preserve the edit.
	_, err := r.removeOp(t, map[string]any{"name": "dirtylane", "force": true})
	if err == nil {
		t.Fatal("force alone must not discard an uncommitted edit")
	}
	if !strings.Contains(err.Error(), "uncommitted changes") || !strings.Contains(err.Error(), "force_dirty") {
		t.Errorf("dirty refusal should name uncommitted changes and force_dirty, got: %v", err)
	}

	// force_dirty:true removes it.
	if _, err := r.removeOp(t, map[string]any{"name": "dirtylane", "force_dirty": true}); err != nil {
		t.Fatalf("force_dirty remove should succeed: %v", err)
	}
}

// TestWorktreeRemove_PreservesLateDirtyWithoutForceDirty covers the race
// between the force_dirty=false preflight and git's final removal. The real-Git
// runner wrapper mutates this disposable fixture only after the real status
// command has reported clean, so the final real `git worktree remove` sees the
// edit that the preflight could not have observed. This must refuse with
// force=true alone; only force_dirty is consent to discard the late edit.
func TestWorktreeRemove_PreservesLateDirtyWithoutForceDirty(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	path := r.addManagedWorktreeFixture(t, "late-dirty-lane")
	lateDirty := []byte("late dirty edit\n")
	var injected atomic.Bool
	withWorktreeGitRunner(t, r.s, func(_ context.Context, next worktree.GitRunner, args []string) (string, error, bool) {
		if len(args) != 5 || args[0] != "-C" || args[1] != path ||
			args[2] != "status" || args[3] != "--porcelain=v1" ||
			args[4] != "--untracked-files=all" {
			return "", nil, false
		}
		out, err := next(args...)
		if err == nil && injected.CompareAndSwap(false, true) {
			if writeErr := os.WriteFile(filepath.Join(path, "main.go"), lateDirty, 0o644); writeErr != nil {
				return out, writeErr, true
			}
		}
		return out, err, true
	})

	_, err := r.removeOp(t, map[string]any{"name": "late-dirty-lane", "force": true})
	if err == nil {
		t.Fatal("force alone must refuse a late uncommitted edit")
	}
	if !strings.Contains(err.Error(), "git worktree remove failed") {
		t.Fatalf("late dirty refusal = %v, want git's final worktree-remove refusal", err)
	}
	if !injected.Load() {
		t.Fatal("late-dirty mutation did not run after the real clean preflight")
	}
	got, readErr := os.ReadFile(filepath.Join(path, "main.go"))
	if readErr != nil {
		t.Fatalf("read preserved late edit: %v", readErr)
	}
	if !bytes.Equal(got, lateDirty) {
		t.Errorf("late edit = %q, want %q", got, lateDirty)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Errorf("worktree removed despite final dirty refusal: %v", statErr)
	}
}

// --- 14: remove-current whose restore lands in a foreign-locked managed
// launch root surfaces a warning (mirrors
// TestWorktreeExit_RestoringIntoManagedLaunchRootIdempotentRelockForeignWarns,
// exercising applyRestoreLandRelock's ActWarnCoOccupy arm through remove's
// own dispatch-layer warning plumbing rather than exit's) ---

func TestWorktreeRemove_RemoveCurrentForeignLockedRestoreWarns(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	launch, launchPath, pathWork := sr.launchSession(t)
	s2, r2 := launch.s, launch.wt()

	// Simulate another session/tool claiming the launch worktree while s2 was
	// away in "work".
	foreignReason := worktree.FormatSessionMarker("01FOREIGNSESSIONID0000002")
	sr.setLaneLock(t, launchPath, foreignReason)

	out, err := r2.removeOp(t, map[string]any{"name": "work"})
	if err != nil {
		t.Fatalf("remove-current must warn-and-continue on a foreign-locked restore target, not refuse: %v", err)
	}
	if out["path"] != pathWork {
		t.Errorf("remove path = %v, want %s", out["path"], pathWork)
	}
	warning, _ := out["warning"].(string)
	if warning == "" {
		t.Fatal("expected a surfaced warning for a foreign-locked restore target")
	}
	if !strings.Contains(warning, foreignReason) {
		t.Errorf("warning = %q, want it to name the foreign reason %q", warning, foreignReason)
	}
	if msg, _ := out["message"].(string); !strings.Contains(msg, "Warning:") {
		t.Errorf("message = %q, want it to append the Warning: suffix", msg)
	}

	// The session still lands there despite the foreign lock (a restore
	// cannot be refused), and the removed worktree is gone.
	if got := s2.currentEnv().WorkingDirectory(); got != launchPath {
		t.Errorf("currentEnv WorkingDirectory = %q, want %q", got, launchPath)
	}
	if _, statErr := os.Stat(pathWork); !os.IsNotExist(statErr) {
		t.Errorf("work worktree survived remove-current: err=%v", statErr)
	}
	// The foreign lock on the launch worktree is left untouched (co-occupy,
	// not a forced takeover).
	if got := sr.laneLockReason(t, launchPath); got != foreignReason {
		t.Errorf("launch worktree lock = %q, want untouched %q", got, foreignReason)
	}
}

// remove has no environment swap, so nothing about it was ever admitted on the
// close fence: it read the registry, unlocked crash residue, removed a
// worktree, and deleted a branch and a sidecar, all on git forked into the
// process table a concurrent close reaps. The fence has to cover the whole
// operation, not just the swap some operations happen to perform.
func TestWorktreeRemove_CloseWaitsForTheOperationItInterrupts(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	if _, err := r.create(t, map[string]any{"name": "a"}); err != nil {
		t.Fatalf("create a: %v", err)
	}
	// Creating b leaves a — unlocked and removable — and puts the session in b,
	// so the close's own close-time unlock targets b and never touches a.
	if _, err := r.create(t, map[string]any{"name": "b"}); err != nil {
		t.Fatalf("create b: %v", err)
	}

	cleanupObserved := make(chan struct{})
	closeBegun := make(chan struct{})
	closeDone := make(chan struct{})
	var cleanupDuringOp, holding atomic.Bool
	r.s.cfg.testOnly.envCleanupObserved = func(execenv.ExecutionEnvironment) { close(cleanupObserved) }
	r.s.cfg.testOnly.closeAfterDisposeSweepJoin = func() { close(closeBegun) }
	closeAwaiting := observeCloseAwaitingEnvWork(r.s)

	// Begin the close from inside the operation, at remove's first git command.
	// Installed after the setup creates, and the close cannot have run one
	// earlier because this hook is what starts it, so the first registry read to
	// arrive is remove's own.
	withWorktreeGitRunner(t, r.s, func(_ context.Context, _ worktree.GitRunner, args []string) (string, error, bool) {
		if len(args) >= 2 && args[0] == "worktree" && args[1] == "list" &&
			holding.CompareAndSwap(false, true) {
			go func() {
				defer close(closeDone)
				r.s.Close()
			}()
			<-closeBegun
			if closeWalkedPastHeldWork(t, closeAwaiting, cleanupObserved) {
				cleanupDuringOp.Store(true)
			}
		}
		return "", nil, false
	})

	_, removeErr := r.removeOp(t, map[string]any{"name": "a"})

	// Checked before the join: a hook that never fired means no close was ever
	// started, and waiting on closeDone would hang instead of reporting that.
	if !holding.Load() {
		t.Fatal("remove never read the worktree registry; the test observed nothing")
	}
	<-closeDone

	if cleanupDuringOp.Load() {
		t.Error("the close cleaned the session's environment while the remove it interrupted was still running")
	}
	_ = removeErr // the operation's own verdict under a concurrent close is not this test's subject
}

// The fence is only worth as much as its position in the close. Joining the
// admitted work just before environment cleanup leaves every close-time
// worktree step — disposing delegate lanes, sweeping residue, unlocking the
// session's own lane, closing the stores that record all of it — running
// concurrently with an operation that is still moving locks and lanes around.
// The join belongs before any of that.
func TestWorktreeRemove_CloseDefersItsOwnLaneCleanupUntilTheOperationReturns(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	if _, err := r.create(t, map[string]any{"name": "a"}); err != nil {
		t.Fatalf("create a: %v", err)
	}
	resB, err := r.create(t, map[string]any{"name": "b"})
	if err != nil {
		t.Fatalf("create b: %v", err)
	}
	// Lane b is the session's own occupied worktree, so the unlock of b is
	// close's own lane cleanup and nothing the remove of a would ever issue.
	laneB := resB["path"].(string)

	closeBegun := make(chan struct{})
	closeDone := make(chan struct{})
	ownLaneUnlocked := make(chan struct{})
	var unlockedOnce sync.Once
	var cleanupDuringOp, holding atomic.Bool

	r.s.cfg.testOnly.closeAfterDisposeSweepJoin = func() { close(closeBegun) }
	closeAwaiting := observeCloseAwaitingEnvWork(r.s)
	withWorktreeGitRunner(t, r.s, func(_ context.Context, _ worktree.GitRunner, args []string) (string, error, bool) {
		if len(args) == 3 && args[0] == "worktree" && args[1] == "unlock" && args[2] == laneB {
			unlockedOnce.Do(func() { close(ownLaneUnlocked) })
		}
		if len(args) >= 2 && args[0] == "worktree" && args[1] == "list" &&
			holding.CompareAndSwap(false, true) {
			go func() {
				defer close(closeDone)
				r.s.Close()
			}()
			<-closeBegun
			if closeWalkedPastHeldWork(t, closeAwaiting, ownLaneUnlocked) {
				cleanupDuringOp.Store(true)
			}
		}
		return "", nil, false
	})

	_, removeErr := r.removeOp(t, map[string]any{"name": "a"})

	if !holding.Load() {
		t.Fatal("remove never read the worktree registry; the test observed nothing")
	}
	<-closeDone

	if cleanupDuringOp.Load() {
		t.Error("the close unlocked its own lane while the remove it interrupted was still moving locks around")
	}
	_ = removeErr // the operation's own verdict under a concurrent close is not this test's subject
}

// A manage_worktree call that arrives once the session is closing cannot be
// fenced: close may already be past its join, so the operation would lock
// lanes, remove worktrees and write sidecars against an environment whose
// process table is being reaped and whose stores are closing. The admission's
// refusal IS the answer, and it has to reach the caller instead of being
// dropped on the floor while the operation runs anyway.
func TestWorktreeOps_DispatchWhileClosingIsRefusedAndRunsNoGit(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	r.s.Close()

	var calls atomic.Int64
	withWorktreeGitRunner(t, r.s, func(_ context.Context, _ worktree.GitRunner, _ []string) (string, error, bool) {
		calls.Add(1)
		return "", nil, false
	})

	rt := r.s.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("registry is missing manage_worktree")
	}
	for _, op := range []map[string]any{
		{"operation": "create", "name": "lane"},
		{"operation": "switch", "name": "lane"},
		{"operation": "adopt", "path": "/tmp/lane"},
		{"operation": "remove", "name": "lane"},
		{"operation": "exit"},
		{"operation": "list"},
		{"operation": "sweep"},
	} {
		name := op["operation"].(string)
		t.Run(name, func(t *testing.T) {
			_, err := rt.Exec(context.Background(), r.s.currentEnv(), op)
			if !errors.Is(err, errWorktreeOpWhileClosing) {
				t.Errorf("%s dispatched while closing = %v, want the closing refusal", name, err)
			}
		})
	}

	if got := calls.Load(); got != 0 {
		t.Errorf("the refused operations ran %d git commands, want none", got)
	}
}

// This file is the behavior surface for issue #4671: a session whose recorded
// working directory (its "anchor") has been deleted out from under it. Each
// test asserts behavior — a typed error, or a side effect that did or did not
// happen — never copy.

// anchorGoneRepo creates one live managed lane and then a second lane that the
// session enters, and deletes the second lane's directory. The session is left
// anchored at a path that no longer exists, while its restore environment still
// names the live main root — exactly the state a `git worktree remove` from the
// main checkout leaves a running session in. Returns the repo, the dead lane
// path, and the still-live lane path.
func anchorGoneRepo(t *testing.T) (r *wtRepo, dead, live string) {
	t.Helper()
	r = newWorktreeRepo(t)
	liveRes, err := r.create(t, map[string]any{"name": "live-lane"})
	if err != nil {
		t.Fatalf("create live lane: %v", err)
	}
	live = liveRes["path"].(string)
	deadRes, err := r.create(t, map[string]any{"name": "dead-lane"})
	if err != nil {
		t.Fatalf("create dead lane: %v", err)
	}
	dead = deadRes["path"].(string)
	if got := r.s.currentEnv().WorkingDirectory(); filepath.Clean(got) != filepath.Clean(dead) {
		t.Fatalf("session anchor = %q, want the dead lane %q", got, dead)
	}
	if err := os.RemoveAll(dead); err != nil {
		t.Fatalf("delete dead lane directory: %v", err)
	}
	if _, statErr := os.Stat(dead); !os.IsNotExist(statErr) {
		t.Fatalf("dead lane directory still present after removal: %v", statErr)
	}
	return r, dead, live
}

// T1: `list` must enumerate the lanes that exist without dying on the lstat of
// a path that is gone.
func TestWorktreeDeadAnchor_ListEnumeratesLiveLanes(t *testing.T) {
	t.Parallel()
	r, dead, live := anchorGoneRepo(t)

	res, err := r.s.worktreeRuntime().List(t.Context())
	if err != nil {
		t.Fatalf("worktreeList with a dead anchor = %v, want no error", err)
	}
	entries := res.Entries
	if _, ok := worktreeEntryByPath(entries, live); !ok {
		t.Fatalf("list did not report the live lane %q; entries = %+v", live, entries)
	}
	// The lane whose directory was removed with a bare delete stays in git's
	// registry, so list reports it rather than dropping it silently, still
	// carrying this session's lock (git does not mark a locked worktree prunable).
	deadEntry, ok := worktreeEntryByPath(entries, dead)
	if !ok {
		t.Fatalf("list dropped the deleted lane %q entirely; entries = %+v", dead, entries)
	}
	if !deadEntry.Locked {
		t.Fatalf("deleted lane %q reported unlocked; entries = %+v", dead, entries)
	}
}

// worktreeEntryByPath finds the listed entry for path (cleaned comparison).
func worktreeEntryByPath(entries []WorktreeListEntry, path string) (WorktreeListEntry, bool) {
	for _, e := range entries {
		if filepath.Clean(e.Path) == filepath.Clean(path) {
			return e, true
		}
	}
	return WorktreeListEntry{}, false
}

// The other mutating operations refuse with the same named error rather than
// leaking the lstat (issue #4671: every operation names the dead path).
func TestWorktreeDeadAnchor_MutatingOpsRefuseNamed(t *testing.T) {
	t.Parallel()
	r, dead, live := anchorGoneRepo(t)

	check := func(op string, err error) {
		t.Helper()
		var gone *worktreeAnchorGoneError
		if !errors.As(err, &gone) {
			t.Fatalf("%s error = %v, want *worktreeAnchorGoneError", op, err)
		}
		if filepath.Clean(gone.Path) != filepath.Clean(dead) {
			t.Fatalf("%s named path %q, want the dead lane %q", op, gone.Path, dead)
		}
	}
	_, createErr := r.create(t, map[string]any{"name": "another"})
	check("create", createErr)
	_, removeErr := r.s.worktreeRemove(t.Context(), "live-lane", false, false, false)
	check("remove", removeErr)
	_, sweepErr := r.s.worktreeRuntime().Sweep(t.Context(), 0, r.s.worktree.Seams.BeforeStrandedMarkerRelease)
	check("sweep", sweepErr)

	// Each refusal aborts before touching anything: create made no lane, remove
	// did not take the live lane, and the live lane is still on disk.
	if _, statErr := os.Stat(r.managedPath(t, r.canonicalMain(t), "another")); !os.IsNotExist(statErr) {
		t.Fatalf("refused create left a lane behind: %v", statErr)
	}
	if _, statErr := os.Stat(live); statErr != nil {
		t.Fatalf("refused remove took the live lane: %v", statErr)
	}
}

// T2: `switch` and `exit` must refuse with the named dead-anchor error, naming
// the dead path, and must not move the session's environment.
func TestWorktreeDeadAnchor_SwitchAndExitRefuseNamed(t *testing.T) {
	t.Parallel()
	r, dead, _ := anchorGoneRepo(t)

	before := r.s.currentEnv().WorkingDirectory()

	_, swErr := r.switchOp(t, map[string]any{"name": "live-lane"})
	var swGone *worktreeAnchorGoneError
	if !errors.As(swErr, &swGone) {
		t.Fatalf("switch error = %v, want *worktreeAnchorGoneError", swErr)
	}
	if filepath.Clean(swGone.Path) != filepath.Clean(dead) {
		t.Fatalf("switch named path %q, want the dead lane %q", swGone.Path, dead)
	}
	if got := r.s.currentEnv().WorkingDirectory(); filepath.Clean(got) != filepath.Clean(before) {
		t.Fatalf("switch moved the environment to %q despite a dead anchor", got)
	}

	_, exErr := r.exitOp(t)
	var exGone *worktreeAnchorGoneError
	if !errors.As(exErr, &exGone) {
		t.Fatalf("exit error = %v, want *worktreeAnchorGoneError", exErr)
	}
	if filepath.Clean(exGone.Path) != filepath.Clean(dead) {
		t.Fatalf("exit named path %q, want the dead lane %q", exGone.Path, dead)
	}
	if r.s.worktree.RestoreEnv() == nil {
		t.Fatal("exit cleared the restore env despite refusing")
	}
	if got := r.s.currentEnv().WorkingDirectory(); filepath.Clean(got) != filepath.Clean(before) {
		t.Fatalf("exit moved the environment to %q despite a dead anchor", got)
	}
}

// T4: a worktree-isolated delegate spawn must degrade to the named recovery
// error, not the raw resolve-project lstat.
func TestWorktreeDeadAnchor_IsolatedDelegateSpawnRefusesNamed(t *testing.T) {
	t.Parallel()
	r, dead, _ := anchorGoneRepo(t)

	result := r.s.createDelegate(t.Context(), delegateArgs{Task: "isolated work", Isolation: "worktree"})
	if result.Err == nil {
		t.Fatal("isolated delegate spawn succeeded against a dead anchor")
	}
	var gone *worktreeAnchorGoneError
	if !errors.As(result.Err, &gone) {
		t.Fatalf("isolated spawn error = %v, want *worktreeAnchorGoneError", result.Err)
	}
	if filepath.Clean(gone.Path) != filepath.Clean(dead) {
		t.Fatalf("isolated spawn named path %q, want the dead lane %q", gone.Path, dead)
	}
}

// Preservation: with a live anchor, listing still works exactly as before.
func TestWorktreeDeadAnchor_LiveAnchorListStillWorks(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)

	listRes, err := r.s.worktreeRuntime().List(t.Context())
	if err != nil {
		t.Fatalf("worktreeList with a live anchor = %v, want no error", err)
	}
	entries := listRes.Entries
	if _, ok := worktreeEntryByPath(entries, path); !ok {
		t.Fatalf("list did not report the created lane %q; entries = %+v", path, entries)
	}
}

// Task 20: real liveWorkUnder plumbing (spec §5 remove step 4, §7
// liveWorkUnder). These tests exercise the production scan directly — real
// background shell jobs and real live subagent envs — never the
// worktreeLiveWorkStub test seam
// (session_tools_worktree_remove_test.go's stub tests cover the guard CALL
// site only).
//
// The subject throughout is evener's own guard: what liveWorkUnder enumerates from
// evener's shell jobs, stable delegate descriptors, and subagent envs, and how
// remove and sweep respond to it.
// The blockers stay real (real background shell jobs, real child sessions); only
// the lane the guard is asked about is built on the scripted git boundary
// (scriptedLaneRepo, driven through wtRepo's shared operation helpers). See
// docs/developing-evener/testing.md for the rule.

// --- real background shell job ---

// TestWorktreeRemove_LiveWorkGuardRefusesRealBackgroundShellJob covers the
// brief's core failing-test list: a background shell job launched with its
// working dir rooted exactly at the worktree records that launch workdir,
// liveWorkUnder finds it, and remove refuses even after the session has
// since switched elsewhere (spec §5 remove step 4: "A child may have been
// started with a working dir under a worktree while the parent has already
// switched elsewhere").
func TestWorktreeRemove_LiveWorkGuardRefusesRealBackgroundShellJob(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)

	// Launch the background shell job exactly the way the registered shell
	// tool does (session_tools_shell.go): WorkingDir comes from the executing
	// env, not the model. The session is currently inside the lane, so this
	// is the "equal to path" case.
	env := r.s.currentEnv()
	se, ok := env.(execenv.StreamingExecutor)
	if !ok {
		t.Fatal("session env does not support streaming")
	}
	shellRes := runShell(context.Background(), r.s.jobManager, se, shelltool.Request{
		Command:    "sleep 30",
		Background: true,
		WorkingDir: env.WorkingDirectory(),
	})
	if shellRes.JobID == "" || !shellRes.RunningInBackground {
		t.Fatalf("shell result = %+v, want a running background job", shellRes)
	}

	// Switch elsewhere: the parent leaves the lane, but the background job's
	// recorded launch workdir still points at it.
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}

	if _, err := r.removeOp(t, map[string]any{"name": "lane", "force": true}); err == nil {
		t.Fatal("expected remove to be refused by the live shell job")
	} else if !strings.Contains(err.Error(), shellRes.JobID) {
		t.Errorf("error should surface the live job id, got: %v", err)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Errorf("worktree removed despite the live shell job: %v", statErr)
	}

	// Stop the job; once it has left jm.running, remove proceeds.
	if _, err := r.s.jobManager.stop(shellRes.JobID); err != nil {
		t.Fatalf("stop: %v", err)
	}
	waitForShellDone(t, r.s.jobManager, shellRes.JobID)
	if _, err := r.removeOp(t, map[string]any{"name": "lane"}); err != nil {
		t.Fatalf("remove after the shell job stopped: %v", err)
	}
}

// --- real live subagent env ---

// TestWorktreeRemove_LiveWorkGuardRefusesLiveSubagentEnv covers the brief's
// "subagent envs enumerated too": a live subagent (no delegate job record —
// plain subagents mint none, subagents.go) rooted under (not at) the
// worktree still refuses removal, and it does so via the child's CURRENT
// env, not a launch-time snapshot.
func TestWorktreeRemove_LiveWorkGuardRefusesLiveSubagentEnv(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	nested := filepath.Join(path, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}

	// sub.id mirrors production (subagents.go: "id: subSess.id") — liveWorkUnder
	// reports the live CHILD SESSION's id (child.id), the identifier that
	// actually appears in job records and tool-visible ids, not an arbitrary
	// subagent-local label.
	child := newSession(t, withDir(nested), withConfig(worktreeTestSessionConfig()))
	sub := &subagent{id: child.id, sess: child}
	r.s.subagents.track(sub)

	if _, err := r.removeOp(t, map[string]any{"name": "lane", "force": true}); err == nil {
		t.Fatal("expected remove to be refused by the live subagent env")
	} else if !strings.Contains(err.Error(), child.id) {
		t.Errorf("error should surface the live subagent id %q, got: %v", child.id, err)
	}
	if _, statErr := os.Stat(path); statErr != nil {
		t.Errorf("worktree removed despite the live subagent: %v", statErr)
	}

	r.s.subagents.remove(child.id)
	if _, err := r.removeOp(t, map[string]any{"name": "lane"}); err != nil {
		t.Fatalf("remove after untracking the subagent: %v", err)
	}
}

// --- negative: unrelated live work must not false-positive ---

// TestWorktreeRemove_LiveWorkGuardIgnoresUnrelatedWork checks a live shell
// job rooted in a SIBLING worktree lane (a different worktree under the same
// Project.ID); that unrelated sibling shell job does not block removing the
// target lane.
func TestWorktreeRemove_LiveWorkGuardIgnoresUnrelatedWork(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	target, err := r.create(t, map[string]any{"name": "target-lane"})
	if err != nil {
		t.Fatalf("create target: %v", err)
	}
	targetPath := target["path"].(string)
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}
	sibling, err := r.create(t, map[string]any{"name": "sibling-lane"})
	if err != nil {
		t.Fatalf("create sibling: %v", err)
	}
	siblingPath := sibling["path"].(string)

	env := r.s.currentEnv()
	se, ok := env.(execenv.StreamingExecutor)
	if !ok {
		t.Fatal("session env does not support streaming")
	}
	shellRes := runShell(context.Background(), r.s.jobManager, se, shelltool.Request{
		Command:    "sleep 30",
		Background: true,
		WorkingDir: env.WorkingDirectory(),
	})
	if shellRes.JobID == "" || !shellRes.RunningInBackground {
		t.Fatalf("shell result = %+v, want a running background job", shellRes)
	}
	t.Cleanup(func() {
		_, _ = r.s.jobManager.stop(shellRes.JobID)
	})
	if siblingPath != env.WorkingDirectory() {
		t.Fatalf("sibling lane path mismatch: %q vs %q", siblingPath, env.WorkingDirectory())
	}

	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit sibling: %v", err)
	}
	if _, err := r.removeOp(t, map[string]any{"name": "target-lane"}); err != nil {
		t.Fatalf("remove target-lane refused by unrelated live work: %v", err)
	}
	if _, statErr := os.Stat(targetPath); statErr == nil {
		t.Errorf("target-lane still present after a clean remove")
	}
}

// TestWorktreeLiveWorkUnder_SkipsSubagentEmptyWorkingDirectory covers
// liveWorkUnder's defensive skip for a tracked subagent whose env reports an
// empty WorkingDirectory() — a state a real LocalExecutionEnvironment never
// produces (RootDir is always non-empty), but reachable via any other
// ExecutionEnvironment implementation, so the scan must not treat "" as a
// (false) match against every target path via identifier.PathUnder's "under root"
// arithmetic. A SECOND, genuinely live subagent rooted under the target lane
// is tracked alongside it to prove the skip doesn't swallow real live work.
//
// The sibling branch (a tracked subagent whose env is nil) is not exercised
// here: forcing that state by directly nilling a live *Session's env field
// breaks the session's OTHER invariants (session_lifecycle.go's close path
// dereferences the env unconditionally and panics), so it is not a state a
// real *Session can safely reach — see the doc comment on that branch in
// liveWorkUnder itself.
func TestWorktreeLiveWorkUnder_SkipsSubagentEmptyWorkingDirectory(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	nested := filepath.Join(path, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}

	emptyWDChild := newSession(t, withDir(r.mainRoot), withConfig(worktreeTestSessionConfig()))
	emptyWDChild.mu.Lock()
	emptyWDChild.env = &timeoutEnv{wd: ""}
	emptyWDChild.mu.Unlock()
	r.s.subagents.track(&subagent{id: emptyWDChild.id, sess: emptyWDChild})
	t.Cleanup(func() { r.s.subagents.remove(emptyWDChild.id) })
	// Restore a real env before the session's own Close() cleanup runs.
	t.Cleanup(func() {
		emptyWDChild.mu.Lock()
		emptyWDChild.env = execenv.NewLocalExecutionEnvironment(r.mainRoot)
		emptyWDChild.mu.Unlock()
	})

	liveChild := newSession(t, withDir(nested), withConfig(worktreeTestSessionConfig()))
	r.s.subagents.track(&subagent{id: liveChild.id, sess: liveChild})
	t.Cleanup(func() { r.s.subagents.remove(liveChild.id) })

	live := r.s.liveWorkUnder(path)
	found := false
	for _, l := range live {
		if strings.Contains(l, liveChild.id) {
			found = true
		}
		if strings.Contains(l, emptyWDChild.id) {
			t.Errorf("liveWorkUnder reported the empty-WorkingDirectory subagent: %v", live)
		}
	}
	if !found {
		t.Errorf("liveWorkUnder = %v, want it to still find the genuinely live subagent %s", live, liveChild.id)
	}
}

// --- remove refusal legibility: dispose hint ---

func seedStableRetainedDelegateAtPath(t *testing.T, s *Session, path, isolation string) (delegateID, childID string) {
	t.Helper()
	c := s.delegateController
	delegateID = c.newDelegateID()
	childID = "child-" + delegateID
	descriptor := delegatestore.Descriptor{
		ChildSessionID:   childID,
		TranscriptRef:    bucketref.RefFor("", childID),
		OwnerSessionID:   s.id,
		VisibleSessionID: s.id,
		Task:             "stable retained fixture",
		AgentType:        "default",
		ToolNameCeiling:  []string{"communicate"},
		WorkingDir:       path,
		LocalEnvPolicy:   "default",
		Isolation:        isolation,
		Resumable:        true,
	}
	c.mu.Lock()
	_, err := c.appendLocked(delegatestore.Event{
		Kind:       delegatestore.EventDelegateCreated,
		DelegateID: delegateID,
		Created:    &delegatestore.DelegateCreated{Descriptor: descriptor},
	})
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("append delegate: %v", err)
	}
	return delegateID, childID
}

// TestWorktreeRemove_RetainedIdleDelegate_SuggestsDispose covers the brief's
// refusal-copy deliverable (spec §P1 step 3): when remove is blocked ONLY by
// retained, idle delegate children, the refusal names the delegate id and
// suggests `manage_worktree op=dispose id=<dlg_…>` instead of dead-ending the
// caller with an opaque "live work" refusal it (correctly) will not bypass.
// force is deliberately false here: this pins the HINT text on the plain
// refusal path. WS8 Task 2's force-cascade tests
// (session_tools_worktree_remove_force_dispose_test.go) cover what force:true
// does instead — it attempts the sanctioned dispose cascade rather than just
// suggesting it, so the stable retained descriptor remains scoped to these
// hint-text assertions.
func TestWorktreeRemove_RetainedIdleDelegate_SuggestsDispose(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	nested := filepath.Join(path, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}

	delegateID, childID := seedStableRetainedDelegateAtPath(t, r.s, nested, "worktree")

	_, err = r.removeOp(t, map[string]any{"name": "lane", "force": false})
	if err == nil {
		t.Fatal("expected remove to be refused by the retained idle delegate")
	}
	msg := err.Error()
	if !strings.Contains(msg, childID) {
		t.Errorf("refusal should still name the blocker %q, got: %v", childID, msg)
	}
	if !strings.Contains(msg, delegateID) {
		t.Errorf("refusal should name the delegate id %q, got: %v", delegateID, msg)
	}
	if !strings.Contains(msg, "op=dispose") {
		t.Errorf("refusal should suggest op=dispose, got: %v", msg)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("lane should remain after refusal: %v", err)
	}
}

// TestWorktreeRemove_RetainedIdleSubagent_NoDisposeHint keeps an unowned
// retained idle subagent as a removal blocker without suggesting an operation
// that can only reclaim an isolated worktree lane.
func TestWorktreeRemove_RetainedIdleSubagent_NoDisposeHint(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	nested := filepath.Join(path, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}

	child := newSession(t, withDir(nested), withConfig(worktreeTestSessionConfig()))
	r.s.subagents.track(&subagent{id: child.id, sess: child})

	_, err = r.removeOp(t, map[string]any{"name": "lane", "force": true})
	if err == nil {
		t.Fatal("expected remove to be refused by the retained ordinary delegate")
	}
	msg := err.Error()
	if !strings.Contains(msg, child.id) {
		t.Errorf("refusal should still name the blocker %q, got: %v", child.id, msg)
	}
	if strings.Contains(msg, "op=dispose") {
		t.Errorf("ordinary delegate must not get a dispose hint, got: %v", msg)
	}
}

// TestWorktreeRemove_RunningBlocker_NoDisposeHint confirms the hint fires ONLY
// when every blocker is a retained idle delegate: a genuine running shell under
// the lane (alongside the retained delegate) leaves the generic refusal in
// place, since disposing the idle delegate would not clear the running work.
func TestWorktreeRemove_RunningBlocker_NoDisposeHint(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	nested := filepath.Join(path, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}

	env := r.s.currentEnv()
	se, ok := env.(execenv.StreamingExecutor)
	if !ok {
		t.Fatal("session env does not support streaming")
	}
	shellRes := runShell(context.Background(), r.s.jobManager, se, shelltool.Request{
		Command:    "sleep 30",
		Background: true,
		WorkingDir: env.WorkingDirectory(),
	})
	if shellRes.JobID == "" || !shellRes.RunningInBackground {
		t.Fatalf("shell result = %+v, want a running background job", shellRes)
	}
	t.Cleanup(func() { _, _ = r.s.jobManager.stop(shellRes.JobID) })
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}

	_, _ = seedStableRetainedDelegateAtPath(t, r.s, nested, "worktree")

	_, err = r.removeOp(t, map[string]any{"name": "lane", "force": true})
	if err == nil {
		t.Fatal("expected remove to be refused")
	}
	if strings.Contains(err.Error(), "op=dispose") {
		t.Errorf("running shell blocker must NOT get a dispose hint, got: %v", err)
	}
}

// TestWorktreeRemove_RetainedIdleSharedDelegate_ForceRetiresIt covers #1610: a
// lane that hosted the caller's own shared-workspace delegates (the default
// isolation, no lane of their own) could never be removed. The retained-idle
// children were reported honestly as blockers, but neither the dispose hint nor
// remove's force cascade could resolve them, because resolution only knew
// worktree-isolated delegates. Force now retires exactly those children —
// owned, retained-idle, shared-workspace, recorded working directory under the
// lane — and closes their durable resumability before tearing the process down.
func TestWorktreeRemove_RetainedIdleSharedDelegate_ForceRetiresIt(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	nested := filepath.Join(path, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}

	child := newSession(t, withDir(nested), withConfig(worktreeTestSessionConfig()))
	delegateID := seedRetainedSharedDelegateAtPath(t, r.s, child, nested)

	_, err = r.removeOp(t, map[string]any{"name": "lane", "force": false})
	if err == nil {
		t.Fatal("expected remove to be refused by the retained idle shared delegate")
	}
	msg := err.Error()
	if !strings.Contains(msg, child.id) {
		t.Errorf("refusal should name the blocker %q, got: %v", child.id, msg)
	}
	if !strings.Contains(msg, "force") {
		t.Errorf("refusal should point at the force cascade, got: %v", msg)
	}
	if strings.Contains(msg, "op=dispose") {
		t.Errorf("a shared-workspace child has no lane to dispose; got: %v", msg)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("lane should remain after refusal: %v", err)
	}

	res, err = r.removeOp(t, map[string]any{"name": "lane", "force": true})
	if err != nil {
		t.Fatalf("force remove of a lane with a retained idle shared delegate: %v", err)
	}
	if r.s.subagents.get(child.id) != nil {
		t.Fatal("retained shared-workspace subagent stayed tracked after the force cascade")
	}
	aggregate := delegateAggregateSnapshot(t, r.s.delegateController, delegateID)
	if aggregate.Resumable || aggregate.NotResumableReason == "" {
		t.Fatalf("shared delegate after lane removal = %#v, want permanently closed with %q", aggregate, sharedWorkspaceLaneRemovalReason)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("lane still present after the force cascade")
	}
	if warning, _ := res["warning"].(string); warning == "" {
		t.Fatal("remove result carries no warning for the retired shared-workspace child")
	}
}

// newSharedRetainedLane builds a clean lane with one retained-idle shared
// delegate whose working directory is under it.
func newSharedRetainedLane(t *testing.T) (*wtRepo, string, *Session, string) {
	t.Helper()
	r := newScriptedLaneRepo(t).wt()
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	nested := filepath.Join(path, "nested")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatalf("mkdir nested: %v", err)
	}
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}
	child := newSession(t, withDir(nested), withConfig(worktreeTestSessionConfig()))
	delegateID := seedRetainedSharedDelegateAtPath(t, r.s, child, nested)
	return r, path, child, delegateID
}

// TestWorktreeRemove_RetainedIdleSharedDelegate_ArmedWatchRefusesRetirement
// mirrors the isolated-delegate disposal guard: closing the receiver while an
// armed or pending watch still targets it leaves a registration that outlives
// the child and fails its later deliveries.
func TestWorktreeRemove_RetainedIdleSharedDelegate_ArmedWatchRefusesRetirement(t *testing.T) {
	t.Parallel()
	r, path, child, delegateID := newSharedRetainedLane(t)
	key := watchKey{
		VisibleSessionID:   r.s.id,
		Target:             "job_source",
		SendTo:             watch.StableReceiverTarget,
		ReceiverSessionID:  child.id,
		ReceiverDelegateID: delegateID,
	}
	cfg := &watchConfig{
		watchID:            "w1",
		target:             "job_source",
		send:               &watch.Send{To: watch.StableReceiverTarget},
		receiverSessionID:  child.id,
		receiverDelegateID: delegateID,
		stableReceiver:     true,
	}
	r.s.jobManager.mu.Lock()
	r.s.jobManager.watches.Put(key, cfg)
	r.s.jobManager.mu.Unlock()

	if _, err := r.removeOp(t, map[string]any{"name": "lane", "force": true}); err == nil {
		t.Fatal("remove retired a shared-workspace child that was the target of an armed watch")
	}
	if r.s.subagents.get(child.id) == nil {
		t.Fatal("watched shared-workspace child was retired")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("lane was removed while its child was watched: %v", err)
	}
	aggregate := delegateAggregateSnapshot(t, r.s.delegateController, delegateID)
	if !aggregate.Resumable {
		t.Fatal("watched shared-workspace child had its resumability closed")
	}

	r.s.jobManager.mu.Lock()
	r.s.jobManager.watches.Remove(key)
	r.s.jobManager.mu.Unlock()
	if _, err := r.removeOp(t, map[string]any{"name": "lane", "force": true}); err != nil {
		t.Fatalf("remove after clearing the watch: %v", err)
	}
	if r.s.subagents.get(child.id) != nil {
		t.Fatal("shared-workspace child stayed tracked after the watch was cleared")
	}
}

// TestWorktreeRemove_RetainedIdleSharedDelegate_CompetingActivityRefused pins
// the disposal gate at the point of effect: a notification drive or finalizer
// that started after the live-work scan must refuse retirement rather than be
// torn down underneath. The gate is acquired atomically with the quiescence
// check, so the refusal holds for both states.
func TestWorktreeRemove_RetainedIdleSharedDelegate_CompetingActivityRefused(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		set  func(*subagent)
	}{
		{"notification drive", func(sub *subagent) { sub.driving = true }},
		{"finalizer", func(sub *subagent) { sub.finalizing = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, path, child, delegateID := newSharedRetainedLane(t)
			sub := r.s.subagents.get(child.id)
			if sub == nil {
				t.Fatal("shared child was not tracked")
			}
			sub.mu.Lock()
			tc.set(sub)
			sub.mu.Unlock()

			if err := r.s.retireRetainedSharedChild(context.Background(), path, child.id); err == nil {
				t.Fatalf("retirement proceeded while a %s was in flight", tc.name)
			}
			if r.s.subagents.get(child.id) == nil {
				t.Fatalf("child was retired while a %s was in flight", tc.name)
			}
			aggregate := delegateAggregateSnapshot(t, r.s.delegateController, delegateID)
			if !aggregate.Resumable {
				t.Fatalf("child resumability closed while a %s was in flight", tc.name)
			}

			sub.mu.Lock()
			sub.driving, sub.finalizing = false, false
			sub.mu.Unlock()
			if err := r.s.retireRetainedSharedChild(context.Background(), path, child.id); err != nil {
				t.Fatalf("retirement after the %s settled: %v", tc.name, err)
			}
			if r.s.subagents.get(child.id) != nil {
				t.Fatalf("child stayed tracked after the %s settled", tc.name)
			}
		})
	}
}

// seedRetainedSharedDelegateAtPath seeds a durable shared-workspace delegate
// descriptor for child and tracks the child as its resident retained subagent,
// the production shape liveWorkUnder reports: a child whose recorded working
// directory is under the lane, with no isolation lane of its own.
func seedRetainedSharedDelegateAtPath(t *testing.T, s *Session, child *Session, path string) (delegateID string) {
	t.Helper()
	c := s.delegateController
	delegateID = c.newDelegateID()
	descriptor := delegatestore.Descriptor{
		ChildSessionID:   child.id,
		TranscriptRef:    bucketref.RefFor("", child.id),
		OwnerSessionID:   s.id,
		VisibleSessionID: s.id,
		Task:             "shared retained fixture",
		AgentType:        "default",
		ToolNameCeiling:  []string{"communicate"},
		WorkingDir:       path,
		LocalEnvPolicy:   "default",
		Resumable:        true,
	}
	c.mu.Lock()
	_, err := c.appendLocked(delegatestore.Event{
		Kind:       delegatestore.EventDelegateCreated,
		DelegateID: delegateID,
		Created:    &delegatestore.DelegateCreated{Descriptor: descriptor},
	})
	c.mu.Unlock()
	if err != nil {
		t.Fatalf("append shared delegate: %v", err)
	}
	child.owningDelegateID = delegateID
	s.subagents.track(&subagent{id: child.id, sess: child, stableDescriptor: &descriptor})
	return delegateID
}

type scriptedWorktreeEntry struct {
	path       string
	branch     string
	head       string
	lockReason string
	managed    bool
}

// scriptedWorktreeGit is a deliberately small semantic model of the Git
// commands reached by the create/switch/exit/list lifecycle. Unsupported
// argv fail loudly so adding a new production command cannot silently turn the
// harness into a permissive mock.
type scriptedWorktreeGit struct {
	// mu serializes run so concurrent callers see a consistent model: a
	// session's close can sweep lane residue while an op it refused is still
	// rolling its own git changes back. Real git does not queue the loser of
	// such an overlap — it fails it with a lock-exists error — so this is a
	// stand-in for that exclusion, not a model of it.
	mu          sync.Mutex
	root        string
	branches    map[string]string
	entries     map[string]*scriptedWorktreeEntry
	calls       [][]string
	failNextAdd bool
}

func newScriptedWorktreeGit(root string) *scriptedWorktreeGit {
	return &scriptedWorktreeGit{
		root:     root,
		branches: map[string]string{"main": "base-sha"},
		entries:  make(map[string]*scriptedWorktreeEntry),
	}
}

func (g *scriptedWorktreeGit) entry(path string) *scriptedWorktreeEntry {
	return g.entries[filepath.Clean(path)]
}

func (g *scriptedWorktreeGit) run(args ...string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = append(g.calls, append([]string(nil), args...))

	switch {
	case scriptedArgs(args, "version"):
		return "git version 2.45.0\n", nil
	case len(args) == 3 && args[0] == "check-ref-format" && args[1] == "--branch":
		// Only evener's own ValidateName is modeled here. Git's additional
		// reserved-name rules (HEAD, "@", ".lock" suffixes, …) are NOT modeled:
		// a test that exists to prove real git rejects such a name must use the
		// real-git harness, or it would be asserting against this fake's
		// hardcoding rather than against git.
		if worktree.ValidateName(args[2]) != nil {
			return "", fmt.Errorf("scripted git: invalid branch %q", args[2])
		}
		return "", nil
	case len(args) == 4 && args[0] == "show-ref" && args[1] == "--verify" && args[2] == "--quiet":
		name := strings.TrimPrefix(args[3], "refs/heads/")
		if _, ok := g.branches[name]; !ok {
			return "", fmt.Errorf("scripted git: branch %q does not exist", name)
		}
		return "", nil
	case len(args) >= 2 && args[0] == "worktree":
		return g.runWorktree(args)
	case len(args) >= 3 && args[0] == "-C":
		return g.runAtPath(args)
	case len(args) == 3 && args[0] == "rev-parse" && args[1] == "--verify":
		return g.resolveRef(args[2])
	case len(args) == 2 && args[0] == "rev-parse":
		// Bare `rev-parse <ref>`: the form used to read a branch tip whose
		// worktree is already gone. Resolution is the same as --verify.
		return g.resolveRef(args[1])
	case len(args) == 3 && args[0] == "for-each-ref":
		return g.forEachRef(args[2]), nil
	case len(args) == 4 && args[0] == "merge-base" && args[1] == "--is-ancestor",
		len(args) == 4 && args[0] == "cherry":
		// Ancestry and patch-equivalence are verdicts over a commit graph the
		// model does not have. An unconditional success here reads as "merged"
		// for every lane, which satisfies a merged-outcome assertion without
		// the production predicate being exercised.
		return "", scriptedUnmodeledVerdict(args)
	case len(args) == 3 && args[0] == "branch" && args[1] == "-D":
		if args[2] == "main" {
			return "", errors.New("scripted git: refusing to delete main")
		}
		if _, ok := g.branches[args[2]]; !ok {
			return "", fmt.Errorf("scripted git: branch %q does not exist", args[2])
		}
		delete(g.branches, args[2])
		return "", nil
	default:
		return "", fmt.Errorf("scripted git: unsupported argv %q", args)
	}
}

// scriptedUnmodeledVerdict reports a command whose answer is a git verdict the
// model has no state to derive — merge state or working-tree dirtiness. It
// errors instead of answering so an assertion that depends on the verdict
// fails loudly, per docs/developing-evener/testing.md's rule that the model never stubs the
// specific answer an assertion is looking for.
// sawCommand reports whether any recorded argv starts with prefix.
func (g *scriptedWorktreeGit) sawCommand(prefix ...string) bool {
	for _, call := range g.calls {
		if len(call) < len(prefix) {
			continue
		}
		if scriptedArgs(call[:len(prefix)], prefix...) {
			return true
		}
	}
	return false
}

func scriptedUnmodeledVerdict(args []string) error {
	return fmt.Errorf("scripted git: %q is a verdict the model does not derive; assert it on the real-git harness", args)
}

func scriptedArgs(got []string, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func (g *scriptedWorktreeGit) runWorktree(args []string) (string, error) {
	if scriptedArgs(args, "worktree", "list", "--porcelain") {
		return g.porcelain(), nil
	}
	if len(args) == 10 && args[1] == "add" && args[2] == "--lock" && args[3] == "--reason" && args[5] == "-b" && args[7] == "--" {
		return g.add(args[4], args[6], args[8], args[9])
	}
	if len(args) == 5 && args[1] == "lock" && args[2] == "--reason" {
		entry := g.entry(args[4])
		if entry == nil {
			return "", fmt.Errorf("scripted git: lock target %q does not exist", args[4])
		}
		// Not modeled: real git refuses to lock an already-locked worktree
		// ("already locked"); this overwrites the reason. No test relies on
		// the refusal, and one that needs it must use the real-git harness.
		entry.lockReason = args[3]
		return "", nil
	}
	if len(args) == 3 && args[1] == "unlock" {
		entry := g.entry(args[2])
		if entry == nil {
			return "", fmt.Errorf("scripted git: unlock target %q does not exist", args[2])
		}
		entry.lockReason = ""
		return "", nil
	}
	if len(args) >= 4 && args[1] == "remove" {
		path := filepath.Clean(args[len(args)-1])
		if _, ok := g.entries[path]; !ok {
			return "", fmt.Errorf("scripted git: remove target %q does not exist", path)
		}
		if err := os.RemoveAll(path); err != nil {
			return "", err
		}
		delete(g.entries, path)
		return "", nil
	}
	if scriptedArgs(args, "worktree", "prune") {
		return "", nil
	}
	return "", fmt.Errorf("scripted git: unsupported worktree argv %q", args)
}

func (g *scriptedWorktreeGit) add(lockReason, name, path, baseSHA string) (string, error) {
	if g.failNextAdd {
		g.failNextAdd = false
		return "", errors.New("scripted git: injected worktree add failure")
	}
	path = filepath.Clean(path)
	if _, exists := g.branches[name]; exists {
		return "", fmt.Errorf("scripted git: branch %q already exists", name)
	}
	if _, exists := g.entries[path]; exists {
		return "", fmt.Errorf("scripted git: worktree %q already exists", path)
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		return "", err
	}
	id := strings.NewReplacer("/", "-", "\\", "-").Replace(name)
	gitDir := filepath.Join(g.root, ".git", "worktrees", id)
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(path, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o644); err != nil {
		return "", err
	}
	// The entry points back at its worktree, as git writes it.
	if err := os.WriteFile(filepath.Join(gitDir, "gitdir"), []byte(filepath.Join(path, ".git")+"\n"), 0o644); err != nil {
		return "", err
	}
	g.branches[name] = baseSHA
	g.entries[path] = &scriptedWorktreeEntry{path: path, branch: name, head: baseSHA, lockReason: lockReason, managed: true}
	return "", nil
}

func (g *scriptedWorktreeGit) runAtPath(args []string) (string, error) {
	path := filepath.Clean(args[1])
	branch, head, ok := g.pathState(path)
	if !ok {
		return "", fmt.Errorf("scripted git: path %q is not a worktree", path)
	}

	switch {
	case len(args) == 6 && args[2] == "rev-parse" && args[3] == "--verify" && args[4] == "--quiet":
		return g.resolveAtPath(path, strings.TrimSuffix(args[5], "^{commit}"))
	case len(args) == 4 && args[2] == "rev-parse" && args[3] == "HEAD":
		return head + "\n", nil
	case len(args) == 6 && args[2] == "symbolic-ref" && args[3] == "--quiet" && args[4] == "--short" && args[5] == "HEAD":
		return branch + "\n", nil
	case len(args) == 5 && args[2] == "status" && args[3] == "--porcelain=v1" && args[4] == "--untracked-files=all":
		return g.porcelainStatus(path)
	case len(args) == 5 && args[2] == "rev-list" && args[3] == "--count":
		return "", scriptedUnmodeledVerdict(args)
	default:
		return "", fmt.Errorf("scripted git: unsupported -C argv %q", args)
	}
}

// porcelainStatus derives the porcelain status of a worktree from its real
// directory: the model never commits, so every file present other than git's
// own `.git` pointer is untracked. Dirtiness is read from state the model
// actually has instead of being answered with a constant clean, so a test that
// writes a file into a lane now gets a genuinely dirty verdict.
//
// Only untracked files are derived. Modified and staged tracked files remain
// unmodeled — an assertion that needs either belongs on the real-git harness.
func (g *scriptedWorktreeGit) porcelainStatus(path string) (string, error) {
	var lines []string
	err := filepath.WalkDir(path, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != path && d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == ".git" && filepath.Dir(p) == path {
			return nil
		}
		rel, relErr := filepath.Rel(path, p)
		if relErr != nil {
			return relErr
		}
		lines = append(lines, "?? "+filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("scripted git: status %s: %w", path, err)
	}
	if len(lines) == 0 {
		return "", nil
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n") + "\n", nil
}

func (g *scriptedWorktreeGit) pathState(path string) (branch, head string, ok bool) {
	if path == g.root {
		return "main", g.branches["main"], true
	}
	entry := g.entry(path)
	if entry == nil {
		return "", "", false
	}
	return entry.branch, entry.head, true
}

func (g *scriptedWorktreeGit) resolveAtPath(path, ref string) (string, error) {
	_, head, ok := g.pathState(path)
	if !ok {
		return "", fmt.Errorf("scripted git: unknown path %q", path)
	}
	if ref == "HEAD" {
		return head + "\n", nil
	}
	return g.resolveRef(ref)
}

func (g *scriptedWorktreeGit) resolveRef(ref string) (string, error) {
	ref = strings.TrimPrefix(ref, "refs/heads/")
	if sha, ok := g.branches[ref]; ok {
		return sha + "\n", nil
	}
	if ref == "base-sha" {
		return ref + "\n", nil
	}
	return "", fmt.Errorf("scripted git: ref %q does not exist", ref)
}

// forEachRef answers the pattern forms evener reaches: an exact refs/heads/<name>
// (the branch-existence probe) from the model's own ref set. Remote-tracking
// patterns are not modeled and match nothing.
func (g *scriptedWorktreeGit) forEachRef(pattern string) string {
	name, ok := strings.CutPrefix(pattern, "refs/heads/")
	if !ok {
		return ""
	}
	if _, exists := g.branches[name]; exists {
		return "refs/heads/" + name + "\n"
	}
	return ""
}

func (g *scriptedWorktreeGit) porcelain() string {
	paths := make([]string, 0, len(g.entries))
	for path := range g.entries {
		paths = append(paths, path)
	}
	slices.Sort(paths)

	var b strings.Builder
	b.WriteString("worktree ")
	b.WriteString(g.root)
	b.WriteString("\nHEAD ")
	b.WriteString(g.branches["main"])
	b.WriteString("\nbranch refs/heads/main\n\n")
	for _, path := range paths {
		entry := g.entries[path]
		b.WriteString("worktree ")
		b.WriteString(entry.path)
		b.WriteString("\nHEAD ")
		b.WriteString(entry.head)
		b.WriteString("\nbranch refs/heads/")
		b.WriteString(entry.branch)
		b.WriteByte('\n')
		if entry.lockReason != "" {
			b.WriteString("locked ")
			b.WriteString(entry.lockReason)
			b.WriteByte('\n')
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func (h *scriptedWorktreeSession) managedPath(name string) string {
	return filepath.Join(h.s.currentStateDir(), "worktrees", resolvedProjectID(h.t, h.s.currentEnv(), h.root), filepath.FromSlash(name))
}

func (h *scriptedWorktreeSession) metaDir() string {
	return worktree.MetaDir(filepath.Dir(h.managedPath("placeholder")))
}

func (h *scriptedWorktreeSession) addExternal(name string) string {
	h.t.Helper()
	path := filepath.Join(h.root, "external-"+name)
	if h.git.entry(path) != nil {
		return path
	}
	if _, exists := h.git.branches[name]; exists {
		h.t.Fatalf("scripted external branch %q already exists", name)
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		h.t.Fatalf("create external worktree %q: %v", path, err)
	}
	gitDir := filepath.Join(h.root, ".git", "worktrees", "external-"+name)
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		h.t.Fatalf("create external git dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(path, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o644); err != nil {
		h.t.Fatalf("write external .git pointer: %v", err)
	}
	h.git.branches[name] = "base-sha"
	h.git.entries[filepath.Clean(path)] = &scriptedWorktreeEntry{
		path: filepath.Clean(path), branch: name, head: "base-sha", managed: false,
	}
	return filepath.Clean(path)
}

func (h *scriptedWorktreeSession) hasRestoreEnv() bool {
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	return h.s.worktree.RestoreEnv() != nil
}

func (h *scriptedWorktreeSession) exitToRoot(t *testing.T) {
	t.Helper()
	if !h.hasRestoreEnv() {
		h.requireAtRoot(t)
		return
	}
	if _, err := h.exec(map[string]any{"operation": "exit"}); err != nil {
		t.Fatalf("exit to root: %v", err)
	}
	h.requireAtRoot(t)
}

func (h *scriptedWorktreeSession) requireNoSidecar(t *testing.T, name string) {
	t.Helper()
	if _, err := worktree.ReadSidecar(h.metaDir(), name); !os.IsNotExist(err) {
		t.Fatalf("sidecar %q survived an aborted create: %v", name, err)
	}
}

func scriptedCreate(t *testing.T, h *scriptedWorktreeSession, name string) string {
	t.Helper()
	out, err := h.exec(map[string]any{"operation": "create", "name": name})
	if err != nil {
		t.Fatalf("create %q: %v", name, err)
	}
	path, ok := out["path"].(string)
	if !ok || path == "" {
		t.Fatalf("create %q path = %#v", name, out["path"])
	}
	if out["branch"] != name {
		t.Fatalf("create %q branch = %#v", name, out["branch"])
	}
	return path
}

type worktreeFaultMergeMode uint8

const (
	worktreeFaultMerged worktreeFaultMergeMode = iota
	worktreeFaultUnmerged
	worktreeFaultCherry
	worktreeFaultMergeError
)

type worktreeFaults struct {
	git *scriptedWorktreeGit

	dirty       map[string]string
	statusErr   map[string]error
	headErr     map[string]error
	ahead       map[string]string
	deleteErr   map[string]error
	lockErr     map[string]error
	unlockErr   map[string]error
	removeErr   map[string]error
	refErr      map[string]error
	checkRefErr map[string]error
	versionErr  error

	symbolicRefErr map[string]error
	pruneErr       error

	listErr    error
	listAppend string
	mergeMode  worktreeFaultMergeMode
}

func newWorktreeFaultSession(t *testing.T) (*scriptedWorktreeSession, *worktreeFaults) {
	t.Helper()
	h := newScriptedWorktreeSession(t)
	faults := &worktreeFaults{
		git:         h.git,
		dirty:       make(map[string]string),
		statusErr:   make(map[string]error),
		headErr:     make(map[string]error),
		ahead:       make(map[string]string),
		deleteErr:   make(map[string]error),
		lockErr:     make(map[string]error),
		unlockErr:   make(map[string]error),
		removeErr:   make(map[string]error),
		refErr:      make(map[string]error),
		checkRefErr: make(map[string]error),

		symbolicRefErr: make(map[string]error),
	}
	h.s.cfg.testOnly.worktreeGitRunner = func(context.Context, execenv.ExecutionEnvironment) worktree.GitRunner {
		return faults.run
	}
	return h, faults
}

func (f *worktreeFaults) run(args ...string) (string, error) {
	if scriptedArgs(args, "version") && f.versionErr != nil {
		f.record(args)
		return "", f.versionErr
	}
	if len(args) == 3 && args[0] == "check-ref-format" && args[1] == "--branch" {
		if err := f.checkRefErr[args[2]]; err != nil {
			f.record(args)
			return "", err
		}
	}
	if scriptedArgs(args, "worktree", "list", "--porcelain") {
		f.record(args)
		if f.listErr != nil {
			return "", f.listErr
		}
		return f.git.porcelain() + f.listAppend, nil
	}
	if len(args) >= 4 && args[0] == "worktree" && args[1] == "remove" {
		path := filepath.Clean(args[len(args)-1])
		if err := f.removeErr[path]; err != nil {
			f.record(args)
			return "", err
		}
	}
	if scriptedArgs(args, "worktree", "prune") && f.pruneErr != nil {
		f.record(args)
		return "", f.pruneErr
	}
	if len(args) == 5 && args[0] == "worktree" && args[1] == "lock" && args[2] == "--reason" {
		path := filepath.Clean(args[4])
		if err := f.lockErr[path]; err != nil {
			f.record(args)
			return "", err
		}
	}
	if len(args) == 3 && args[0] == "worktree" && args[1] == "unlock" {
		path := filepath.Clean(args[2])
		if err := f.unlockErr[path]; err != nil {
			f.record(args)
			return "", err
		}
	}
	if len(args) == 3 && args[0] == "branch" && args[1] == "-D" {
		if err := f.deleteErr[args[2]]; err != nil {
			f.record(args)
			return "", err
		}
	}
	if len(args) == 3 && args[0] == "rev-parse" && args[1] == "--verify" {
		name := strings.TrimPrefix(args[2], "refs/heads/")
		if err := f.refErr[name]; err != nil {
			f.record(args)
			return "", err
		}
	}
	if len(args) >= 4 && args[0] == "-C" {
		path := filepath.Clean(args[1])
		if len(args) == 6 && args[2] == "symbolic-ref" && args[3] == "--quiet" && args[4] == "--short" && args[5] == "HEAD" {
			if err := f.symbolicRefErr[path]; err != nil {
				f.record(args)
				return "", err
			}
		}
		if len(args) == 5 && args[2] == "status" && args[3] == "--porcelain=v1" && args[4] == "--untracked-files=all" {
			if err := f.statusErr[path]; err != nil {
				f.record(args)
				return "", err
			}
			if out, ok := f.dirty[path]; ok {
				f.record(args)
				return out, nil
			}
		}
		if len(args) == 4 && args[2] == "rev-parse" && args[3] == "HEAD" {
			if err := f.headErr[path]; err != nil {
				f.record(args)
				return "", err
			}
		}
		if len(args) == 5 && args[2] == "rev-list" && args[3] == "--count" {
			if out, ok := f.ahead[path]; ok {
				f.record(args)
				return out, nil
			}
		}
	}
	if len(args) == 4 && args[0] == "merge-base" && args[1] == "--is-ancestor" {
		switch f.mergeMode {
		case worktreeFaultUnmerged, worktreeFaultCherry:
			f.record(args)
			return "", scriptedGitExitError("not an ancestor")
		case worktreeFaultMergeError:
			f.record(args)
			return "", errors.New("scripted merge-base failure")
		default: // worktreeFaultMerged: an ancestor, the pre-bc1e4a064 unconditional
			// answer this zero-value mode's name promises. bc1e4a064 hardened the
			// raw scripted model to refuse this verdict outright ("no test reaches
			// them today"), so a caller that falls through to it now gets an
			// unmodeled-verdict error instead of the merged result this mode
			// exists to script.
			f.record(args)
			return "", nil
		}
	}
	if len(args) == 4 && args[0] == "cherry" {
		switch f.mergeMode {
		case worktreeFaultUnmerged:
			f.record(args)
			return "+ unmatched\n", nil
		case worktreeFaultCherry:
			f.record(args)
			return "- equivalent\n", nil
		case worktreeFaultMergeError:
			f.record(args)
			return "", errors.New("scripted cherry failure")
		default: // worktreeFaultMerged: same pre-bc1e4a064 unconditional answer.
			f.record(args)
			return "", nil
		}
	}
	return f.git.run(args...)
}

func (f *worktreeFaults) record(args []string) {
	f.git.calls = append(f.git.calls, append([]string(nil), args...))
}

func worktreeFaultWriteSidecar(t *testing.T, h *scriptedWorktreeSession, name, base string, removed bool, tipAtRemoval string, old bool) {
	t.Helper()
	metaDir := h.metaDir()
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatalf("mkdir sidecar metadata: %v", err)
	}
	sc := worktree.Sidecar{
		Name:            name,
		Branch:          name,
		BaseSHA:         base,
		MergeTarget:     "main",
		OriginalRoot:    h.root,
		CreatorSession:  h.s.id,
		WorktreeRemoved: removed,
		TipSHAAtRemoval: tipAtRemoval,
		CreatedAt:       "2026-01-01T00:00:00Z",
	}
	if err := worktree.WriteSidecarExcl(metaDir, name, sc); err != nil {
		t.Fatalf("write sidecar %q: %v", name, err)
	}
	if old {
		path := filepath.Join(metaDir, worktree.EncodeSidecarName(name)+".json")
		then := time.Now().Add(-worktree.ReconcileGrace - time.Second)
		if err := os.Chtimes(path, then, then); err != nil {
			t.Fatalf("age sidecar %q: %v", name, err)
		}
	}
}

func worktreeFaultEntries(t *testing.T, out map[string]any, key string) []map[string]any {
	t.Helper()
	entries, ok := out[key].([]map[string]any)
	if !ok {
		t.Fatalf("%s entries = %T, want []map[string]any", key, out[key])
	}
	return entries
}

func worktreeFaultEntryHas(entries []map[string]any, name, reasonPart string) bool {
	for _, entry := range entries {
		if entry["name"] != name {
			continue
		}
		return reasonPart == "" || strings.Contains(fmt.Sprint(entry["reason"]), reasonPart)
	}
	return false
}
