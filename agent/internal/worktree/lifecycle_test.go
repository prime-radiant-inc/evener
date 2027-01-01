package worktree

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testfs"
)

func creationIndex(t *testing.T, setting string, mode sandbox.Mode) (Index, *execenv.LocalExecutionEnvironment) {
	t.Helper()
	root := testfs.CanonicalTempDir(t)
	testfs.WriteFile(t, filepath.Join(root, ".git", "HEAD"), "ref: refs/heads/main\n")
	project := identifier.Project{ID: "project", CanonicalPath: root}
	records := filepath.Join(testfs.CanonicalTempDir(t), "worktrees")
	control := execenv.NewLocalExecutionEnvironment(root)
	t.Cleanup(control.Cleanup)
	if mode != sandbox.ModeOff {
		policy, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: mode}, sandbox.HostFacts{
			OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true,
		}, root)
		if err != nil {
			t.Fatal(err)
		}
		control.Sandbox = &policy
		if err := control.UseControlPolicy(root); err != nil {
			t.Fatal(err)
		}
	}
	return ReadIndex(nil, records, project, setting), control
}

func TestPrepareCreationCheckoutEntries(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, existing, wantIgnore string }{
		{"missing directory", "", "*\n"},
		{"existing ignore", ".gitignore", "mine\n"},
		{"unrecorded file", "other/file", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owned, control := creationIndex(t, ".lanes", sandbox.ModeOff)
			if tc.existing != "" {
				testfs.WriteFile(t, filepath.Join(owned.CreateDir, tc.existing), "mine\n")
			}
			discard, err := owned.PrepareCreation(control, "topic/lane", EvCreate)
			if err != nil {
				t.Fatal(err)
			}
			discard()
			if info, err := os.Stat(filepath.Join(owned.CreateDir, "topic")); err != nil || !info.IsDir() {
				t.Fatalf("nested worktree parent: %v, %v", info, err)
			}
			got, err := os.ReadFile(filepath.Join(owned.CreateDir, ".gitignore"))
			if tc.wantIgnore == "" {
				if !os.IsNotExist(err) {
					t.Fatalf("unrecorded file hidden: ignore=%q err=%v", got, err)
				}
			} else if err != nil || string(got) != tc.wantIgnore {
				t.Fatalf("ignore=%q err=%v, want %q", got, err, tc.wantIgnore)
			}
		})
	}
}

func TestPrepareCreationRefusesCheckoutLink(t *testing.T) {
	t.Parallel()
	owned, control := creationIndex(t, ".lanes", sandbox.ModeOff)
	target := t.TempDir()
	if err := os.Symlink(target, owned.CreateDir); err != nil {
		t.Fatal(err)
	}
	if _, err := owned.PrepareCreation(control, "topic/lane", EvCreate); err == nil {
		t.Fatal("accepted a link in the checkout")
	}
	if got, err := os.Readlink(owned.CreateDir); err != nil || got != target {
		t.Fatalf("original link=%q err=%v, want %q", got, err, target)
	}
	if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
		t.Fatalf("link target: %v, %v", entries, err)
	}
}

func TestPrepareCreationExternalGrantAndDiscard(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		exists, populate bool
	}{
		{name: "new"},
		{name: "existing", exists: true},
		{name: "populated after preparation", populate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owned, control := creationIndex(t, "", sandbox.ModeWorkspaceWrite)
			lane := filepath.Join(owned.CreateDir, "topic", "lane")
			if tc.exists {
				if err := os.MkdirAll(lane, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			before := len(control.Sandbox.Spawned.WriteRoots)
			discard, err := owned.PrepareCreation(control, "topic/lane", EvDelegateCreate)
			if err != nil {
				t.Fatal(err)
			}
			if roots := control.Sandbox.Spawned.WriteRoots; len(roots) != before+1 || !slices.Contains(roots, lane) {
				t.Fatalf("git write roots: %v, want only %s added", roots, lane)
			}
			var denied *sandbox.DeniedError
			if err := control.WriteFileRaw(filepath.Join(owned.CreateDir, "topic", "sibling"), nil, 0o644); !errors.As(err, &denied) {
				t.Fatalf("sibling write: %v, want denial", err)
			}
			if tc.populate {
				if err := control.WriteFileRaw(filepath.Join(lane, "work"), []byte("mine"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			discard()
			entries, err := os.ReadDir(lane)
			switch {
			case tc.exists:
				if err != nil || len(entries) != 0 {
					t.Fatalf("existing lane after discard: %v, %v", entries, err)
				}
			case tc.populate:
				if err != nil || len(entries) != 1 || entries[0].Name() != "work" {
					t.Fatalf("populated lane after discard: %v, %v", entries, err)
				}
			default:
				if !os.IsNotExist(err) {
					t.Fatalf("new lane after discard: %v, %v", entries, err)
				}
			}
		})
	}
}

func TestPrepareCreationHonorsReadOnlyControl(t *testing.T) {
	t.Parallel()
	checkout, control := creationIndex(t, ".lanes", sandbox.ModeReadOnly)
	var denied *sandbox.DeniedError
	if _, err := checkout.PrepareCreation(control, "lane", EvCreate); !errors.As(err, &denied) {
		t.Fatalf("ignore write: %v, want denial", err)
	}
	external, control := creationIndex(t, "", sandbox.ModeReadOnly)
	if _, err := external.PrepareCreation(control, "lane", EvCreate); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(external.CreateDir, "lane")); !os.IsNotExist(err) {
		t.Fatalf("read-only preparation made a lane: %v", err)
	}
}

func TestGuardUnreferencedCommits_GitFailureIsReported(t *testing.T) {
	t.Parallel()
	root, _ := initRepo(t)
	run := makeGitRunner(t, root)
	entries := []PorcelainEntry{{Path: root, Head: "missing-revision", Detached: true}}
	_, err := CheckRecordOnlyCommits(run, "dispose", entries, root, false)
	if _, ok := errors.AsType[*exec.ExitError](err); !ok {
		t.Fatalf("expected underlying Git exit error, got %v", err)
	}
	if warning, err := CheckRecordOnlyCommits(run, "dispose", entries, root, true); err != nil || warning != "" {
		t.Fatalf("forced disposal with no count: warning=%q err=%v", warning, err)
	}
}

func TestDisposableReasonUnchanged(t *testing.T) {
	t.Parallel()
	// An unchanged lane needs no access to a merge target.
	disposable, reason, err := disposableReason(nil, "abc123", "abc123", "main")
	if err != nil || !disposable || reason == "" {
		t.Fatalf("disposable=%v reason=%q err=%v", disposable, reason, err)
	}
}

func TestDisposableReasonGitError(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	ok, _, err := disposableReason(makeGitRunner(t, root), "missing-tip", base, "main")
	if err == nil || ok {
		t.Fatalf("unresolvable tip: disposable=%v err=%v", ok, err)
	}
}

func TestDisposalChecksTheBranchIndependentOfCheckout(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	path := addWorktree(t, root, "topic", base)
	sc := Sidecar{Name: "delegate", Branch: "topic", BaseSHA: base, MergeTarget: "main"}
	run := makeGitRunner(t, root)
	lane := makeGitRunner(t, path)
	commitFile(t, path, "work", "unmerged", "work on topic")
	runGit(t, path, "checkout", "--detach", base)

	for _, opts := range []DisposeOptions{{}, {ForceDirty: true}, {Force: true}, {KeepBranch: true}} {
		err := opts.CheckCheckout(lane, sc.Name, path, sc)
		if (err == nil) != (opts.Force || opts.KeepBranch) {
			t.Errorf("clean checkout at base, options %+v: %v", opts, err)
		}
	}
	if err := os.WriteFile(filepath.Join(path, "pending"), []byte("not committed"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, opts := range []DisposeOptions{{Force: true}, {KeepBranch: true}, {ForceDirty: true, KeepBranch: true}} {
		err := opts.CheckCheckout(lane, sc.Name, path, sc)
		if (err == nil) != opts.ForceDirty {
			t.Errorf("dirty checkout, options %+v: %v", opts, err)
		}
	}
	runGit(t, root, "worktree", "remove", "--force", path)
	for _, opts := range []DisposeOptions{{}, {ForceDirty: true}, {Force: true}, {KeepBranch: true}} {
		err := opts.CheckRemainingBranch(run, sc.Name, sc)
		if (err == nil) != (opts.Force || opts.KeepBranch) {
			t.Errorf("checkout gone, options %+v: %v", opts, err)
		}
	}
	runGit(t, root, "branch", "-D", sc.Branch)
	if err := (DisposeOptions{Force: true}).CheckRemainingBranch(run, sc.Name, sc); err == nil {
		t.Fatal("accepted an unresolved branch tip")
	}
}

func TestOnlyExplicitCollectionAcceptsPatchEquivalentBranch(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	path := addWorktree(t, root, "topic", base)
	sc := Sidecar{Name: "delegate", Branch: "topic", BaseSHA: base, MergeTarget: "main"}
	tip := commitFile(t, path, "work", "merged", "work on topic")
	commitFile(t, root, "work", "merged", "same patch on main, distinct commit")
	runGit(t, path, "checkout", "--detach", base)
	run := makeGitRunner(t, root)
	lane := makeGitRunner(t, path)
	for mode, want := range map[Collection]bool{Automatic: false, Explicit: true} {
		if ok, _, err := mode.CheckLane(lane, run, path, sc); err != nil || ok != want {
			t.Errorf("mode %v: checkout at base, branch patch-equivalent: %v, %v", mode, ok, err)
		}
		if ok, _, err := mode.CheckTip(run, tip, sc); err != nil || ok != want {
			t.Errorf("mode %v: branch only: %v, %v", mode, ok, err)
		}
	}
}

// newRemovalLane builds a real repository with one linked worktree at canonical
// paths, so git's registry spelling compares equal to the fixture's.
func newRemovalLane(t *testing.T) (main, lane string) {
	t.Helper()
	main, lane = gittest.NewLinkedWorktree(t)
	return CanonicalOrClean(main), CanonicalOrClean(lane)
}

// REAL git: a lane's .git file must name the registry entry git has for it,
// because git does not remove a worktree whose .git file names another place.
func TestRequireLaneNamesItsEntry(t *testing.T) {
	t.Parallel()
	t.Run("names its entry", func(t *testing.T) {
		t.Parallel()
		main, lane := newRemovalLane(t)
		if err := RequireLaneNamesItsEntry(main, lane); err != nil {
			t.Fatalf("valid worktree refused: %v", err)
		}
	})
	t.Run("missing lane", func(t *testing.T) {
		t.Parallel()
		main, lane := newRemovalLane(t)
		if err := os.RemoveAll(lane); err != nil {
			t.Fatalf("remove lane: %v", err)
		}
		if err := RequireLaneNamesItsEntry(main, lane); err != nil {
			t.Fatalf("missing lane refused: %v", err)
		}
	})
	t.Run("unregistered lane", func(t *testing.T) {
		t.Parallel()
		main, lane := newRemovalLane(t)
		stray := filepath.Join(filepath.Dir(lane), "stray")
		if err := os.MkdirAll(stray, 0o755); err != nil {
			t.Fatalf("mkdir stray: %v", err)
		}
		if err := os.WriteFile(filepath.Join(stray, ".git"), []byte("gitdir: /nowhere\n"), 0o644); err != nil {
			t.Fatalf("write stray .git: %v", err)
		}
		if err := RequireLaneNamesItsEntry(main, stray); err != nil {
			t.Fatalf("unregistered lane refused: %v", err)
		}
	})
	t.Run("points at another worktree", func(t *testing.T) {
		t.Parallel()
		main, lane := newRemovalLane(t)
		other := filepath.Join(filepath.Dir(lane), "other")
		gittest.Run(t, main, "worktree", "add", "-q", other, "-b", "other")
		pointer, err := os.ReadFile(filepath.Join(other, ".git"))
		if err != nil {
			t.Fatalf("read other .git: %v", err)
		}
		if err := os.WriteFile(filepath.Join(lane, ".git"), pointer, 0o644); err != nil {
			t.Fatalf("write lane .git: %v", err)
		}
		if err := RequireLaneNamesItsEntry(main, lane); err == nil {
			t.Fatal("accepted a .git file naming another worktree")
		}
	})
	t.Run("malformed pointer", func(t *testing.T) {
		t.Parallel()
		main, lane := newRemovalLane(t)
		if err := os.WriteFile(filepath.Join(lane, ".git"), []byte("not a gitdir pointer\n"), 0o644); err != nil {
			t.Fatalf("write lane .git: %v", err)
		}
		if err := RequireLaneNamesItsEntry(main, lane); err == nil {
			t.Fatal("accepted a malformed .git pointer")
		}
	})
	t.Run("without a .git file", func(t *testing.T) {
		t.Parallel()
		main, lane := newRemovalLane(t)
		if err := os.Remove(filepath.Join(lane, ".git")); err != nil {
			t.Fatalf("remove lane .git: %v", err)
		}
		if err := RequireLaneNamesItsEntry(main, lane); err == nil {
			t.Fatal("accepted a worktree without a .git file")
		}
	})
}

// REAL git: another worktree strictly inside a lane is its own owner's work and
// git would delete it with the lane; a worktree whose directory is already gone
// holds nothing.
func TestRequireNoNestedWorktree(t *testing.T) {
	t.Parallel()
	t.Run("no nested worktree", func(t *testing.T) {
		t.Parallel()
		main, lane := newRemovalLane(t)
		if err := RequireNoNestedWorktree(makeGitRunner(t, main), lane); err != nil {
			t.Fatalf("lane with no nested worktree refused: %v", err)
		}
	})
	t.Run("sibling sharing the lane's name prefix", func(t *testing.T) {
		t.Parallel()
		main, lane := newRemovalLane(t)
		sibling := lane + "-other"
		gittest.Run(t, main, "worktree", "add", "-q", sibling, "-b", "sibling")
		if err := RequireNoNestedWorktree(makeGitRunner(t, main), lane); err != nil {
			t.Fatalf("lane with a name-prefix sibling refused: %v", err)
		}
	})
	t.Run("nested worktree", func(t *testing.T) {
		t.Parallel()
		main, lane := newRemovalLane(t)
		nested := addNestedWorktree(t, main, lane)
		if err := RequireNoNestedWorktree(makeGitRunner(t, main), lane); err == nil {
			t.Fatalf("accepted a lane holding the nested worktree %s", nested)
		}
		if _, err := os.Lstat(nested); err != nil {
			t.Fatalf("refusal removed the nested worktree: %v", err)
		}
	})
	t.Run("nested worktree deleted by hand", func(t *testing.T) {
		t.Parallel()
		main, lane := newRemovalLane(t)
		nested := addNestedWorktree(t, main, lane)
		if err := os.RemoveAll(nested); err != nil {
			t.Fatalf("remove nested worktree: %v", err)
		}
		run := makeGitRunner(t, main)
		entries, err := ReadPorcelain(run)
		if err != nil {
			t.Fatalf("read porcelain: %v", err)
		}
		if _, listed := EntryAt(entries, nested); !listed {
			t.Fatalf("fixture no longer lists the deleted nested worktree %s", nested)
		}
		if err := RequireNoNestedWorktree(run, lane); err != nil {
			t.Fatalf("refused a lane whose nested worktree directory is gone: %v", err)
		}
	})
	t.Run("registry read error", func(t *testing.T) {
		t.Parallel()
		lane := "/lane"
		sentinel := errors.New("scripted porcelain failure")
		run := func(...string) (string, error) { return "", sentinel }
		if err := RequireNoNestedWorktree(run, lane); !errors.Is(err, sentinel) {
			t.Fatalf("registry read error = %v, want %v", err, sentinel)
		}
	})
}

func addNestedWorktree(t *testing.T, main, lane string) string {
	t.Helper()
	nested := filepath.Join(lane, ".worktrees", "inner")
	if err := os.MkdirAll(filepath.Dir(nested), 0o755); err != nil {
		t.Fatalf("mkdir nested parent: %v", err)
	}
	head := strings.TrimSpace(gittest.Run(t, main, "rev-parse", "HEAD"))
	gittest.Run(t, main, "worktree", "add", "-q", "-b", "inner", "--", nested, head)
	return nested
}

// REAL git: a missing lane is out of reach only when the directory holding it
// is missing too, unless it lives inside a checkout that is still there.
func TestLaneOutOfReach(t *testing.T) {
	t.Parallel()
	t.Run("lane present", func(t *testing.T) {
		t.Parallel()
		main, lane := newRemovalLane(t)
		sc := Sidecar{Name: filepath.Base(lane), OriginalRoot: main}
		if err := LaneOutOfReach(sc, lane); err != nil {
			t.Fatalf("present lane reported out of reach: %v", err)
		}
	})
	t.Run("lane deleted, holder remains", func(t *testing.T) {
		t.Parallel()
		main, lane := newRemovalLane(t)
		sc := Sidecar{Name: filepath.Base(lane), OriginalRoot: main}
		if err := os.RemoveAll(lane); err != nil {
			t.Fatalf("remove lane: %v", err)
		}
		if err := LaneOutOfReach(sc, lane); err != nil {
			t.Fatalf("deleted lane with its holder present reported out of reach: %v", err)
		}
	})
	t.Run("lane deleted with its directory", func(t *testing.T) {
		t.Parallel()
		main, _ := newRemovalLane(t)
		holderRoot := filepath.Join(testfs.CanonicalTempDir(t), "worktrees", "project")
		lane := filepath.Join(holderRoot, "work")
		gittest.Run(t, main, "worktree", "add", "-q", lane, "-b", "work")
		sc := Sidecar{Name: "work", OriginalRoot: main}
		if err := os.RemoveAll(lane); err != nil {
			t.Fatalf("remove lane: %v", err)
		}
		if err := os.RemoveAll(holderRoot); err != nil {
			t.Fatalf("remove holder: %v", err)
		}
		if err := LaneOutOfReach(sc, lane); err == nil {
			t.Fatalf("missing lane %s with its holder gone was treated as deleted", lane)
		}
	})
	t.Run("deleted inside a checkout that remains", func(t *testing.T) {
		t.Parallel()
		main, _ := newRemovalLane(t)
		lane := filepath.Join(main, ".evener", "worktrees", "project", "work")
		sc := Sidecar{Name: "work", OriginalRoot: main}
		if err := LaneOutOfReach(sc, lane); err != nil {
			t.Fatalf("deleted managed lane inside its checkout reported out of reach: %v", err)
		}
	})
	t.Run("deleted inside a missing checkout", func(t *testing.T) {
		t.Parallel()
		main, _ := newRemovalLane(t)
		lane := filepath.Join(main, ".evener", "worktrees", "project", "work")
		sc := Sidecar{Name: "work", OriginalRoot: main}
		if err := os.RemoveAll(main); err != nil {
			t.Fatalf("remove checkout: %v", err)
		}
		if err := LaneOutOfReach(sc, lane); err == nil {
			t.Fatalf("missing lane %s with its checkout gone was treated as deleted", lane)
		}
	})
	t.Run("nested name strips its holder", func(t *testing.T) {
		t.Parallel()
		main, _ := newRemovalLane(t)
		holder := filepath.Join(filepath.Dir(main), "state", "worktrees", "project")
		if err := os.MkdirAll(holder, 0o755); err != nil {
			t.Fatalf("mkdir holder: %v", err)
		}
		lane := filepath.Join(holder, "parent", "child")
		sc := Sidecar{Name: "parent/child", OriginalRoot: main}
		if err := LaneOutOfReach(sc, lane); err != nil {
			t.Fatalf("deleted nested-named lane reported out of reach: %v", err)
		}
	})
	t.Run("record name does not match the lane suffix", func(t *testing.T) {
		t.Parallel()
		main, _ := newRemovalLane(t)
		holder := filepath.Join(filepath.Dir(main), "elsewhere")
		if err := os.MkdirAll(holder, 0o755); err != nil {
			t.Fatalf("mkdir holder: %v", err)
		}
		lane := filepath.Join(holder, "work")
		sc := Sidecar{Name: "renamed", OriginalRoot: main}
		if err := LaneOutOfReach(sc, lane); err != nil {
			t.Fatalf("deleted lane whose holder remains reported out of reach: %v", err)
		}
	})
}

func newLosingLane(t *testing.T) (main, lane string, run GitRunner, entry string) {
	t.Helper()
	main, lane = newRemovalLane(t)
	commitFile(t, lane, "tracked.txt", "base\n", "track tracked.txt")
	run = makeGitRunner(t, main)
	entry = strings.TrimSpace(gittest.Run(t, lane, "rev-parse", "--absolute-git-dir"))
	return main, lane, run, entry
}

// REAL git: an unforced removal is refused for anything git's own check keeps:
// uncommitted changes, or an initialized submodule whose repository may hold
// commits no other copy has.
func TestRequireNothingToLose(t *testing.T) {
	t.Parallel()
	t.Run("clean worktree", func(t *testing.T) {
		t.Parallel()
		_, lane, run, entry := newLosingLane(t)
		if err := RequireNothingToLose(run, lane, entry); err != nil {
			t.Fatalf("clean worktree refused: %v", err)
		}
	})
	t.Run("modified tracked file", func(t *testing.T) {
		t.Parallel()
		_, lane, run, entry := newLosingLane(t)
		if err := os.WriteFile(filepath.Join(lane, "tracked.txt"), []byte("changed\n"), 0o644); err != nil {
			t.Fatalf("modify tracked file: %v", err)
		}
		if err := RequireNothingToLose(run, lane, entry); err == nil {
			t.Fatal("accepted a worktree with a modified tracked file")
		}
	})
	t.Run("untracked file", func(t *testing.T) {
		t.Parallel()
		_, lane, run, entry := newLosingLane(t)
		if err := os.WriteFile(filepath.Join(lane, "new.txt"), []byte("new\n"), 0o644); err != nil {
			t.Fatalf("write untracked file: %v", err)
		}
		if err := RequireNothingToLose(run, lane, entry); err == nil {
			t.Fatal("accepted a worktree with an untracked file")
		}
	})
	t.Run("status failure", func(t *testing.T) {
		t.Parallel()
		lane, entry := "/lane", "/entry"
		sentinel := errors.New("scripted status failure")
		run := func(...string) (string, error) { return "", sentinel }
		if err := RequireNothingToLose(run, lane, entry); !errors.Is(err, sentinel) {
			t.Fatalf("status failure = %v, want %v", err, sentinel)
		}
	})
	t.Run("ls-files failure", func(t *testing.T) {
		t.Parallel()
		_, lane, baseRun, entry := newLosingLane(t)
		sentinel := errors.New("scripted ls-files failure")
		run := func(args ...string) (string, error) {
			if slices.Contains(args, "ls-files") {
				return "", sentinel
			}
			return baseRun(args...)
		}
		if err := RequireNothingToLose(run, lane, entry); !errors.Is(err, sentinel) {
			t.Fatalf("ls-files failure = %v, want %v", err, sentinel)
		}
	})
	t.Run("submodule repository in the lane", func(t *testing.T) {
		t.Parallel()
		_, lane, run, entry := newLosingLane(t)
		head := strings.TrimSpace(gittest.Run(t, lane, "rev-parse", "HEAD"))
		gittest.Run(t, lane, "clone", "--quiet", lane, filepath.Join(lane, "vendored", "sub"))
		gittest.Run(t, lane, "update-index", "--add", "--cacheinfo", "160000,"+head+",vendored/sub")
		gittest.Run(t, lane, "commit", "-q", "-m", "submodule")
		if status := gittest.Run(t, lane, "status", "--porcelain"); status != "" {
			t.Fatalf("submodule fixture is not clean: %q", status)
		}
		if err := RequireNothingToLose(run, lane, entry); err == nil {
			t.Fatal("accepted a clean lane holding a gitlink repository in its tree")
		}
	})
	t.Run("uninitialized submodule", func(t *testing.T) {
		t.Parallel()
		_, lane, run, entry := newLosingLane(t)
		head := strings.TrimSpace(gittest.Run(t, lane, "rev-parse", "HEAD"))
		if err := os.MkdirAll(filepath.Join(lane, "vendored", "sub"), 0o755); err != nil {
			t.Fatalf("mkdir submodule path: %v", err)
		}
		gittest.Run(t, lane, "update-index", "--add", "--cacheinfo", "160000,"+head+",vendored/sub")
		gittest.Run(t, lane, "commit", "-q", "-m", "submodule")
		if status := gittest.Run(t, lane, "status", "--porcelain"); status != "" {
			t.Fatalf("submodule fixture is not clean: %q", status)
		}
		if err := RequireNothingToLose(run, lane, entry); err != nil {
			t.Fatalf("uninitialized submodule refused: %v", err)
		}
	})
	t.Run("initialized submodule in the worktree modules directory", func(t *testing.T) {
		t.Parallel()
		main, _ := newRemovalLane(t)
		base := filepath.Dir(main)
		origin := filepath.Join(base, "sub-origin")
		gittest.Run(t, base, "init", "-q", origin)
		gittest.Run(t, origin, "commit", "-q", "--allow-empty", "-m", "sub")
		gittest.Run(t, main, "submodule", "add", "-q", origin, "sub")
		gittest.Run(t, main, "commit", "-q", "-m", "submodule")
		lane := filepath.Join(base, "with-submodule")
		gittest.Run(t, main, "worktree", "add", "-q", lane, "-b", "with-submodule")
		gittest.Run(t, lane, "submodule", "update", "--init")
		if status := gittest.Run(t, lane, "status", "--porcelain"); status != "" {
			t.Fatalf("submodule fixture is not clean: %q", status)
		}
		entry := strings.TrimSpace(gittest.Run(t, lane, "rev-parse", "--absolute-git-dir"))
		if _, err := os.Lstat(filepath.Join(entry, "modules")); err != nil {
			t.Fatalf("fixture has no worktree modules directory: %v", err)
		}
		if err := RequireNothingToLose(makeGitRunner(t, main), lane, entry); err == nil {
			t.Fatal("accepted a clean lane with initialized submodules")
		}
	})
}

// fakeVersionRunner returns a GitRunner that ignores its args and always
// returns the canned stdout/err — CheckGitVersion only ever calls
// run("version"), so a fake here is testing the real input surface (git's
// stdout), not mocked internal behavior.
func fakeVersionRunner(stdout string, err error) GitRunner {
	return func(args ...string) (string, error) {
		return stdout, err
	}
}

func TestParseGitVersion(t *testing.T) {
	tests := []struct {
		name      string
		in        string
		wantMajor int
		wantMinor int
		wantOK    bool
	}{
		{"plain", "git version 2.43.0", 2, 43, true},
		{"old patch", "git version 2.32.9", 2, 32, true},
		{"windows suffix", "git version 2.33.0.windows.1", 2, 33, true},
		{"boundary exact", "git version 2.33.0", 2, 33, true},
		{"major 3", "git version 3.0.0", 3, 0, true},
		{"garbage", "not a version string at all", 0, 0, false},
		{"empty", "", 0, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			major, minor, ok := parseGitVersion(tt.in)
			if ok != tt.wantOK {
				t.Fatalf("parseGitVersion(%q) ok = %v, want %v", tt.in, ok, tt.wantOK)
			}
			if !tt.wantOK {
				return
			}
			if major != tt.wantMajor || minor != tt.wantMinor {
				t.Fatalf("parseGitVersion(%q) = %d.%d, want %d.%d", tt.in, major, minor, tt.wantMajor, tt.wantMinor)
			}
		})
	}
}

func TestCheckGitVersion_OK(t *testing.T) {
	tests := []string{
		"git version 2.43.0",
		"git version 2.33.0.windows.1",
		"git version 2.33.0",
		"git version 3.0.0",
	}
	for _, out := range tests {
		t.Run(out, func(t *testing.T) {
			if err := CheckGitVersion(fakeVersionRunner(out, nil)); err != nil {
				t.Fatalf("CheckGitVersion(%q) = %v, want nil", out, err)
			}
		})
	}
}

func TestCheckGitVersion_TooOld(t *testing.T) {
	err := CheckGitVersion(fakeVersionRunner("git version 2.32.9", nil))
	if err == nil {
		t.Fatal("CheckGitVersion(2.32.9) = nil, want an error")
	}
	if !strings.Contains(err.Error(), "2.33") {
		t.Fatalf("error %q does not name the required floor 2.33", err.Error())
	}
	if !strings.Contains(err.Error(), "2.32") {
		t.Fatalf("error %q does not name the found version 2.32.9", err.Error())
	}
}

func TestCheckGitVersion_Unparseable(t *testing.T) {
	err := CheckGitVersion(fakeVersionRunner("garbage output\n", nil))
	if err == nil {
		t.Fatal("CheckGitVersion(garbage) = nil, want an error")
	}
	if !strings.Contains(err.Error(), "2.33") {
		t.Fatalf("error %q does not name the required floor 2.33", err.Error())
	}
	if !strings.Contains(err.Error(), "garbage output") {
		t.Fatalf("error %q does not name the unparseable output", err.Error())
	}
}

func TestCheckGitVersion_RunnerErrorPropagates(t *testing.T) {
	sentinel := errors.New("exec: git not found")
	err := CheckGitVersion(fakeVersionRunner("", sentinel))
	if err == nil {
		t.Fatal("CheckGitVersion with a runner error = nil, want an error")
	}
	if !errors.Is(err, sentinel) {
		t.Fatalf("error %v does not wrap the runner error %v", err, sentinel)
	}
}

// TestCheckGitVersion_RealGit invokes the actual `git version` on PATH
// through a GitRunner built directly on os/exec (not the fake above) — the
// happy-path proof that CheckGitVersion works against real git output, not
// just canned strings.
func TestCheckGitVersion_RealGit(t *testing.T) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}
	run := func(args ...string) (string, error) {
		out, err := exec.Command(gitPath, args...).Output()
		return string(out), err
	}
	if err := CheckGitVersion(run); err != nil {
		t.Fatalf("CheckGitVersion against the real git binary = %v, want nil (test host git must be >= 2.33)", err)
	}
}
