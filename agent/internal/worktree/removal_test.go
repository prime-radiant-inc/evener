package worktree

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/internal/testfs"
)

// newRemovalLane builds a real repository with one linked worktree at canonical
// paths, so git's registry spelling compares equal to the fixture's.
func newRemovalLane(t *testing.T) (main, lane string) {
	t.Helper()
	main, lane = gittest.NewLinkedWorktree(t)
	return CanonicalOrClean(main), CanonicalOrClean(lane)
}

// commitLaneFile writes content to name inside lane and commits it.
func commitLaneFile(t *testing.T, lane, name, content string) {
	t.Helper()
	path := filepath.Join(lane, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", name, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	gittest.Run(t, lane, "add", name)
	gittest.Run(t, lane, "commit", "-q", "-m", "track "+name)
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
		_, lane := newRemovalLane(t)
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
	commitLaneFile(t, lane, "tracked.txt", "base\n")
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
		_, lane, _, entry := newLosingLane(t)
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
			for _, arg := range args {
				if arg == "ls-files" {
					return "", sentinel
				}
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
