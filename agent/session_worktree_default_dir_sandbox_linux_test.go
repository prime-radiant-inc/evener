package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/identifier"
)

// newSandboxedDefaultDirRepo creates a sandboxed session in mode using the
// default WorktreeDir ("") whose state root lives outside the main checkout.
// Callers must be serial top-level tests because newSandboxedWorktreeRepo
// adjusts the package-wide close pass budget.
func newSandboxedDefaultDirRepo(t *testing.T, mode sandbox.Mode) (r *wtRepo, outside string) {
	t.Helper()
	r, outside = newSandboxedWorktreeRepo(t)
	if mode != sandbox.ModeWorkspaceWrite {
		r.setEnv(r.sandboxed(t, mode, r.mainRoot))
	}
	return r, outside
}

// REAL bwrap: default WorktreeDir ("") puts Evener-managed lanes under the
// state root outside mainRepoRoot. Sandboxed sessions in workspace-write and
// restricted modes must be able to remove, dispose, prune, and close-retire
// those lanes via the scoped host-side descriptor-safe removal path.
func TestSandboxedDefaultDirRetiresManagedLanes(t *testing.T) {
	// Serial: newSandboxedWorktreeRepo adjusts the process-wide close pass budget.
	ctx := context.Background()
	modes := []sandbox.Mode{sandbox.ModeWorkspaceWrite, sandbox.ModeRestricted}
	for _, mode := range modes {
		t.Run("mode="+mode.String(), func(t *testing.T) {
			named := func(t *testing.T, r *wtRepo, name string) (string, string) {
				return name, r.createAndLeave(t, name)
			}
			delegate := func(t *testing.T, r *wtRepo, _ string) (string, string) {
				id, lane, _ := r.seedStableIsolationLane(t)
				return id, lane
			}
			cases := []struct {
				name       string
				seed       func(*testing.T, *wtRepo) (string, string)
				op         func(*testing.T, *wtRepo, string, string) error
				branchKept bool
			}{
				{
					name: "remove",
					seed: func(t *testing.T, r *wtRepo) (string, string) { return named(t, r, "boxed") },
					op: func(_ *testing.T, r *wtRepo, name, _ string) error {
						_, err := r.s.worktreeRemove(ctx, name, false, false, false)
						return err
					},
					branchKept: true,
				},
				{
					name: "remove with branch",
					seed: func(t *testing.T, r *wtRepo) (string, string) { return named(t, r, "boxed") },
					op: func(_ *testing.T, r *wtRepo, name, _ string) error {
						_, err := r.s.worktreeRemove(ctx, name, false, false, true)
						return err
					},
				},
				{
					name: "remove nested name",
					seed: func(t *testing.T, r *wtRepo) (string, string) { return named(t, r, "nested/boxed") },
					op: func(_ *testing.T, r *wtRepo, name, _ string) error {
						_, err := r.s.worktreeRemove(ctx, name, false, false, true)
						return err
					},
				},
				{
					name: "sweep",
					seed: func(t *testing.T, r *wtRepo) (string, string) { return named(t, r, "boxed") },
					op: func(_ *testing.T, r *wtRepo, _, _ string) error {
						res, err := r.s.worktreeSweep(ctx, 0)
						if err == nil && len(res.Removed) == 0 {
							return fmt.Errorf("sweep removed nothing; skipped=%+v", res.Skipped)
						}
						return err
					},
				},
				{
					name: "dispose",
					seed: func(t *testing.T, r *wtRepo) (string, string) { return delegate(t, r, "") },
					op: func(_ *testing.T, r *wtRepo, name, _ string) error {
						_, err := r.s.worktreeDispose(ctx, name, worktree.DisposeOptions{})
						return err
					},
				},
				{
					name: "dispose keeping branch",
					seed: func(t *testing.T, r *wtRepo) (string, string) { return delegate(t, r, "") },
					op: func(_ *testing.T, r *wtRepo, name, _ string) error {
						_, err := r.s.worktreeDispose(ctx, name, worktree.DisposeOptions{KeepBranch: true})
						return err
					},
					branchKept: true,
				},
				{
					name: "close",
					seed: func(t *testing.T, r *wtRepo) (string, string) { return delegate(t, r, "") },
					op: func(_ *testing.T, r *wtRepo, _, _ string) error {
						r.s.disposeDelegateLanesAtClose(ctx)
						return nil
					},
				},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					r, _ := newSandboxedDefaultDirRepo(t, mode)
					bystander := r.createAndLeave(t, "sibling")
					if err := os.WriteFile(filepath.Join(bystander, "kept"), nil, 0o644); err != nil {
						t.Fatalf("write kept: %v", err)
					}
					name, path := tc.seed(t, r)
					if err := tc.op(t, r, name, path); err != nil {
						t.Fatalf("%s: %v", tc.name, err)
					}
					if _, err := os.Lstat(path); !os.IsNotExist(err) {
						t.Fatalf("lane still exists at %s (lstat err=%v)", path, err)
					}
					r.assertOnlyRegistered(t, []string{bystander})
					if got := r.branchExists(t, name); got != tc.branchKept {
						t.Fatalf("branch %q exists = %v, want %v", name, got, tc.branchKept)
					}
				})
			}
		})
	}
}

// REAL bwrap: a workspace-write session whose state dir sits under /tmp still
// has its default-dir managed lanes hidden by bwrap's private /tmp mount unless
// cleanup adds the scoped read-only bind for the verified lane.
func TestSandboxedDefaultDirUnderTmpRetiresManagedLanes(t *testing.T) {
	// Serial: newSandboxedWorktreeRepo adjusts the process-wide close pass budget.
	ctx := context.Background()
	tmpState, err := os.MkdirTemp("/tmp", "evener-worktree-tmp-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(tmpState); err != nil {
			t.Errorf("remove tmp state root: %v", err)
		}
	})
	if tmpState, err = filepath.EvalSymlinks(tmpState); err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	r, _ := newSandboxedDefaultDirRepo(t, sandbox.ModeWorkspaceWrite)
	stateDir := filepath.Join(tmpState, "evener", "projects", "sandboxed")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}
	r.s.stateDir, r.s.cfg.StateDir, r.s.delegateController.stateDir, r.stateDir = stateDir, stateDir, stateDir, stateDir
	r.setEnv(r.sandboxed(t, sandbox.ModeWorkspaceWrite, r.mainRoot))

	bystander := r.createAndLeave(t, "sibling")
	if err := os.WriteFile(filepath.Join(bystander, "kept"), nil, 0o644); err != nil {
		t.Fatalf("write kept: %v", err)
	}
	namedPath := r.createAndLeave(t, "boxed")
	if _, err := r.s.worktreeRemove(ctx, "boxed", false, false, true); err != nil {
		t.Fatalf("remove under /tmp: %v", err)
	}
	if _, err := os.Lstat(namedPath); !os.IsNotExist(err) {
		t.Fatalf("lane still exists at %s (lstat err=%v)", namedPath, err)
	}
	id, delegateLane, _ := r.seedStableIsolationLane(t)
	if _, err := r.s.worktreeDispose(ctx, id, worktree.DisposeOptions{}); err != nil {
		t.Fatalf("dispose under /tmp: %v", err)
	}
	if _, err := os.Lstat(delegateLane); !os.IsNotExist(err) {
		t.Fatalf("delegate lane still exists at %s (lstat err=%v)", delegateLane, err)
	}
	_, closeLane, _ := r.seedStableIsolationLane(t)
	r.s.disposeDelegateLanesAtClose(ctx)
	if _, err := os.Lstat(closeLane); !os.IsNotExist(err) {
		t.Fatalf("close-time delegate lane still exists at %s (lstat err=%v)", closeLane, err)
	}
	r.assertOnlyRegistered(t, []string{bystander})
}

// REAL bwrap: sweep 3 of sweep clears prunable registry entries for both
// record-backed default-dir lanes and record-less legacy records-dir lanes
// whose directories were deleted out of band.
func TestSandboxedDefaultDirSweepClearsPrunableRegistryEntry(t *testing.T) {
	// Serial: newSandboxedWorktreeRepo adjusts the process-wide close pass budget.
	t.Run("record-backed default dir", func(t *testing.T) {
		r, _ := newSandboxedDefaultDirRepo(t, sandbox.ModeWorkspaceWrite)
		bystander := r.createAndLeave(t, "sibling")
		if err := os.WriteFile(filepath.Join(bystander, "kept"), nil, 0o644); err != nil {
			t.Fatalf("write kept: %v", err)
		}
		path := r.createAndLeave(t, "vanished")
		// Remove only the lane folder so the sidecar remains and git marks the
		// registration prunable.
		if err := os.RemoveAll(path); err != nil {
			t.Fatalf("RemoveAll: %v", err)
		}
		res, err := r.s.worktreeSweep(context.Background(), 0)
		if err != nil {
			t.Fatalf("worktreeSweep: %v", err)
		}
		if !res.RegistryPruned {
			t.Fatalf("RegistryPruned = false, skipReason=%q", res.RegistrySkipReason)
		}
		r.assertOnlyRegistered(t, []string{bystander})
	})

	t.Run("record-less legacy records dir", func(t *testing.T) {
		r, _ := newSandboxedDefaultDirRepo(t, sandbox.ModeWorkspaceWrite)
		bystander := r.createAndLeave(t, "sibling")
		if err := os.WriteFile(filepath.Join(bystander, "kept"), nil, 0o644); err != nil {
			t.Fatalf("write kept: %v", err)
		}
		st := r.s.worktreeStateSnapshot()
		legacyDir := filepath.Join(st.recordsRoot, st.project.ID)
		legacyPath := filepath.Join(legacyDir, "legacy-gone")
		r.addUnmanagedWorktreeAt(t, legacyPath, "legacy-branch")
		if err := os.RemoveAll(legacyDir); err != nil {
			t.Fatalf("RemoveAll legacy dir: %v", err)
		}
		res, err := r.s.worktreeSweep(context.Background(), 0)
		if err != nil {
			t.Fatalf("worktreeSweep: %v", err)
		}
		if !res.RegistryPruned {
			t.Fatalf("RegistryPruned = false, skipReason=%q", res.RegistrySkipReason)
		}
		if !r.branchExists(t, "legacy-branch") {
			t.Fatal("legacy-branch was deleted while clearing its stale registration")
		}
		r.assertOnlyRegistered(t, []string{bystander})
	})
}

// REAL bwrap: ModeReadOnly, symlinked lanes, symlinked holder directories, and
// non-managed / external worktrees outside the trusted project holder must all
// stay refused.
func TestSandboxedDefaultDirRefusesReadOnlyExternalAndSymlinkedLanes(t *testing.T) {
	// Serial: newSandboxedWorktreeRepo adjusts the process-wide close pass budget.
	ctx := context.Background()

	t.Run("read-only sandbox refuses remove and dispose", func(t *testing.T) {
		r, _ := newSandboxedDefaultDirRepo(t, sandbox.ModeWorkspaceWrite)
		path := r.createAndLeave(t, "boxed")
		id, lane, _ := r.seedStableIsolationLane(t)
		r.setEnv(r.sandboxed(t, sandbox.ModeReadOnly, r.mainRoot))

		if _, err := r.s.worktreeRemove(ctx, "boxed", false, false, true); err == nil {
			t.Fatal("read-only sandbox removed managed lane")
		}
		if _, err := r.s.worktreeDispose(ctx, id, worktree.DisposeOptions{}); err == nil {
			t.Fatal("read-only sandbox disposed delegate lane")
		}
		r.porcelainEntry(t, path)
		r.porcelainEntry(t, lane)
	})

	t.Run("external worktree outside managed holder gets no grant", func(t *testing.T) {
		r, outside := newSandboxedDefaultDirRepo(t, sandbox.ModeWorkspaceWrite)
		external := filepath.Join(outside, "external-holder", "ext")
		if err := os.MkdirAll(filepath.Dir(external), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		r.addUnmanagedWorktreeAt(t, external, "ext-branch")
		st := r.s.worktreeStateSnapshot()
		metaDir := metaDirForProject(filepath.Join(st.recordsRoot, st.project.ID))
		if err := os.MkdirAll(metaDir, 0o755); err != nil {
			t.Fatalf("mkdir meta: %v", err)
		}
		sc := worktree.Sidecar{
			Name:         "ext",
			Path:         external,
			Branch:       "ext-branch",
			BaseSHA:      strings.TrimSpace(wtGit(t, r.mainRoot, "rev-parse", "HEAD")),
			OriginalRoot: r.mainRoot,
		}
		if err := worktree.WriteSidecarExcl(metaDir, "ext", sc); err != nil {
			t.Fatalf("WriteSidecarExcl: %v", err)
		}
		run, control, done, err := r.s.worktreeControlRun(ctx, r.mainRoot)
		if err != nil {
			t.Fatalf("worktreeControlRun: %v", err)
		}
		defer done()
		removalControl, doneRemoval := r.s.worktreeRemovalControl(control, metaDir, external, sc)
		defer doneRemoval()
		if removalControl != control {
			t.Fatal("external worktree outside trusted holder received a control grant")
		}
		if err := requireRemovableLane(run, removalControl, external); err == nil {
			t.Fatal("requireRemovableLane allowed an external worktree outside trusted holder")
		}
		r.porcelainEntry(t, external)
	})

	t.Run("symlink at lane path is refused without touching target", func(t *testing.T) {
		r, outside := newSandboxedDefaultDirRepo(t, sandbox.ModeWorkspaceWrite)
		path := r.createAndLeave(t, "boxed")
		bystander := filepath.Join(outside, "bystander-dir", "boxed")
		if err := os.MkdirAll(filepath.Dir(bystander), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		r.addUnmanagedWorktreeAt(t, bystander, "bystander")
		if err := os.Rename(path, path+"-aside"); err != nil {
			t.Fatalf("rename: %v", err)
		}
		if err := os.Symlink(bystander, path); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if _, err := r.s.worktreeRemove(ctx, "boxed", true, true, true); err == nil {
			t.Fatal("remove followed symlink at lane path")
		}
		r.porcelainEntry(t, bystander)
	})

	t.Run("symlink at holder dir gets no grant", func(t *testing.T) {
		r, outside := newSandboxedDefaultDirRepo(t, sandbox.ModeWorkspaceWrite)
		path := r.createAndLeave(t, "boxed")
		holder := filepath.Dir(path)
		elsewhere := filepath.Join(outside, "real-holder")
		if err := os.Rename(holder, elsewhere); err != nil {
			t.Fatalf("rename holder: %v", err)
		}
		if err := os.Symlink(elsewhere, holder); err != nil {
			t.Fatalf("symlink holder: %v", err)
		}
		if _, err := r.s.worktreeRemove(ctx, "boxed", true, true, true); err == nil {
			t.Fatal("remove followed symlink at holder directory")
		}
		if _, err := os.Stat(filepath.Join(elsewhere, "boxed", ".git")); err != nil {
			t.Fatalf("symlink target lane was disturbed: %v", err)
		}
	})

	t.Run("in-checkout lane receives no extra grant", func(t *testing.T) {
		r, _ := newSandboxedDefaultDirRepo(t, sandbox.ModeWorkspaceWrite)
		r.s.cfg.WorktreeDir = filepath.Join(".evener", "worktrees")
		lane := r.createAndLeave(t, "inside")
		st := r.s.worktreeStateSnapshot()
		metaDir := metaDirForProject(filepath.Join(st.recordsRoot, st.project.ID))
		sc, err := worktree.ReadSidecar(metaDir, "inside")
		if err != nil {
			t.Fatalf("ReadSidecar: %v", err)
		}
		_, control, done, err := r.s.worktreeControlRun(ctx, r.mainRoot)
		if err != nil {
			t.Fatalf("worktreeControlRun: %v", err)
		}
		defer done()
		if !identifier.PathUnder(lane, r.mainRoot) {
			t.Fatalf("expected %s under %s", lane, r.mainRoot)
		}
		removalControl, doneRemoval := r.s.worktreeRemovalControl(control, metaDir, lane, sc)
		defer doneRemoval()
		if removalControl != control {
			t.Fatal("in-checkout lane must not receive an extra control grant")
		}
	})
}

// REAL bwrap: when a delegate worktree is created through an absolute
// worktree_dir that is itself a symlink to an external directory (the holder
// project directory underneath it is a real directory), dispose and close-time
// retirement must grant the resolved holder path so openLinkedWorktree matches
// git's resolved gitdir pointer. When the symlink points into /tmp, the
// read-only inspection bind must also check and bind the resolved lane path so
// Bubblewrap's private /tmp mount does not hide it.
func TestSandboxedSymlinkedWorktreeDirBaseDisposesDelegateLane(t *testing.T) {
	// Serial: newSandboxedWorktreeRepo adjusts the process-wide close pass budget.
	ctx := context.Background()
	for _, intoTmp := range []bool{false, true} {
		name := "var_tmp"
		if intoTmp {
			name = "into_tmp"
		}
		t.Run(name, func(t *testing.T) {
			r, outside := newSandboxedDefaultDirRepo(t, sandbox.ModeWorkspaceWrite)
			var target string
			if intoTmp {
				tmpTarget, err := os.MkdirTemp("/tmp", "evener-wt-link-target-*")
				if err != nil {
					t.Fatalf("MkdirTemp: %v", err)
				}
				t.Cleanup(func() {
					if err := os.RemoveAll(tmpTarget); err != nil {
						t.Errorf("remove tmp target: %v", err)
					}
				})
				if target, err = filepath.EvalSymlinks(tmpTarget); err != nil {
					t.Fatalf("EvalSymlinks: %v", err)
				}
			} else {
				target = filepath.Join(outside, "real-wt-base")
				if err := os.MkdirAll(target, 0o755); err != nil {
					t.Fatalf("mkdir target: %v", err)
				}
			}
			linkBase := filepath.Join(outside, "link-wt-base")
			if err := os.Symlink(target, linkBase); err != nil {
				t.Fatalf("symlink base: %v", err)
			}
			r.s.cfg.WorktreeDir = linkBase
			id, lane, _ := r.seedStableIsolationLane(t)
			if _, err := r.s.worktreeDispose(ctx, id, worktree.DisposeOptions{}); err != nil {
				t.Fatalf("dispose via symlinked worktree_dir base: %v", err)
			}
			if _, err := os.Lstat(lane); !os.IsNotExist(err) {
				t.Fatalf("lane still exists at %s (lstat err=%v)", lane, err)
			}
			resolvedLane := filepath.Join(target, filepath.Base(filepath.Dir(lane)), filepath.Base(lane))
			if _, err := os.Lstat(resolvedLane); !os.IsNotExist(err) {
				t.Fatalf("resolved lane still exists at %s (lstat err=%v)", resolvedLane, err)
			}
		})
	}
}
