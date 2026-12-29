package worktree

import "testing"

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
