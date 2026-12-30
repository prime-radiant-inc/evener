package worktree

import (
	"errors"
	"os"
	"slices"
	"testing"
)

func TestCheckoutLocationOf(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	path := addWorktree(t, root, "topic", base)
	run := makeGitRunner(t, root)
	if got, ok := CheckoutLocation(run, "topic"); !ok || got != CanonicalOrClean(path) {
		t.Fatalf("checkout for topic = %q, %v; want %s", got, ok, path)
	}
	runGit(t, path, "checkout", "--detach")
	if got, ok := CheckoutLocation(run, "topic"); ok || got != "" {
		t.Fatalf("detached checkout reported as %q, %v", got, ok)
	}
	if got, ok := CheckoutLocation(makeGitRunner(t, t.TempDir()), "topic"); ok || got != "" {
		t.Fatalf("failed lookup reported as %q, %v", got, ok)
	}
}

func TestResolveBaseFromActiveRootEmpty(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	lane := addWorktree(t, root, "topic", base)
	tip := commitFile(t, lane, "work", "content", "advance topic")
	sha, err := ResolveBase(makeGitRunner(t, root), lane, "")
	if err != nil || sha != tip {
		t.Fatalf("base = %q, %v; want active HEAD %s", sha, err, tip)
	}
}

func TestResolveBaseFromActiveRootWithRef(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	lane := addWorktree(t, root, "topic", base)
	tip := commitFile(t, lane, "work", "content", "advance topic")
	sha, err := ResolveBase(makeGitRunner(t, root), root, " topic ")
	if err != nil || sha != tip {
		t.Fatalf("base = %q, %v; want explicit ref %s", sha, err, tip)
	}
}

func TestResolveBaseFromActiveRootDashPrefix(t *testing.T) {
	t.Parallel()
	if _, err := ResolveBase(nil, "/repo", " --inject"); err == nil {
		t.Fatal("accepted a flag as a base ref")
	}
}

func TestResolveBaseFromActiveRootWhitespace(t *testing.T) {
	t.Parallel()
	if _, err := ResolveBase(nil, "/repo", "ref with space"); err == nil {
		t.Fatal("accepted whitespace within a base ref")
	}
}

func TestResolveBaseFromActiveRootUnresolvable(t *testing.T) {
	t.Parallel()
	root, _ := initRepo(t)
	if sha, err := ResolveBase(makeGitRunner(t, root), root, "badref"); err == nil || sha != "" {
		t.Fatalf("unknown ref resolved to %q, %v", sha, err)
	}
}

func TestResolveBaseFromActiveRootEmptySHA(t *testing.T) {
	t.Parallel()
	run := func(args ...string) (string, error) { return "  \n", nil }
	if _, err := ResolveBase(run, "/repo", ""); err == nil {
		t.Fatal("accepted empty Git output as a commit")
	}
}

func TestCovBranchAtRoot(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	lane := addWorktree(t, root, "topic", base)
	run := makeGitRunner(t, root)
	if got := BranchAtRoot(run, lane); got != "topic" {
		t.Fatalf("branch at %s = %q", lane, got)
	}
	runGit(t, lane, "checkout", "--detach")
	if got := BranchAtRoot(run, lane); got != "" {
		t.Fatalf("detached branch = %q", got)
	}
	if got := BranchAtRoot(run, t.TempDir()); got != "" {
		t.Fatalf("branch outside repo = %q", got)
	}
}

func TestCovBranchExists(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		branch string
		output string
		err    error
		want   bool
	}{
		{"nonexistent", "", &os.PathError{Op: "git", Path: ".", Err: os.ErrNotExist}, false},
		{"test-branch", "refs/heads/test-branch", nil, true},
	} {
		run := func(args ...string) (string, error) {
			want := []string{"show-ref", "--verify", "--quiet", "refs/heads/" + tc.branch}
			if !slices.Equal(args, want) {
				t.Fatalf("git args = %v, want %v", args, want)
			}
			return tc.output, tc.err
		}
		if got := BranchExists(run, tc.branch); got != tc.want {
			t.Errorf("BranchExists(%q) = %v, want %v", tc.branch, got, tc.want)
		}
	}
}

func TestLaneAheadCount(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		output string
		err    error
		want   int
		ok     bool
	}{
		{"valid count", "5\n", nil, 5, true},
		{"zero count", "0\n", nil, 0, true},
		{"git error", "", errors.New("git failed"), 0, false},
		{"non-numeric output", "not-a-number\n", nil, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(args ...string) (string, error) {
				want := []string{"-C", "/path", "rev-list", "--count", "baseSHA..HEAD"}
				if !slices.Equal(args, want) {
					t.Fatalf("git args = %v, want %v", args, want)
				}
				return tc.output, tc.err
			}
			if n, _, ok := AheadCount(run, "/path", "baseSHA", ""); n != tc.want || ok != tc.ok {
				t.Fatalf("n=%d ok=%v, want %d, %v", n, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestLaneAheadCountWhitespaceTrimmed(t *testing.T) {
	t.Parallel()
	run := func(args ...string) (string, error) { return "  42  \n", nil }
	if n, _, ok := AheadCount(run, "/path", "baseSHA", ""); !ok || n != 42 {
		t.Fatalf("n=%d ok=%v, want 42", n, ok)
	}
}
