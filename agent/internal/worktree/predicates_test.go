package worktree

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/gittest"
)

// makeGitRunner builds a GitRunner rooted at repoRoot, wired directly to a
// real `git` binary via os/exec so a non-zero exit surfaces as an
// *exec.ExitError (satisfying the exitCoder contract predicates.go relies
// on to distinguish e.g. `merge-base --is-ancestor`'s exit 1 from a genuine
// failure).
func makeGitRunner(t *testing.T, repoRoot string) GitRunner {
	t.Helper()
	return func(args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir = repoRoot
		cmd.Env = append(cmd.Env,
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
			"HOME="+repoRoot,
		)
		var stdout strings.Builder
		var stderr strings.Builder
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		if err != nil {
			return stdout.String(), &gitRunError{args: args, stderr: stderr.String(), err: err}
		}
		return stdout.String(), nil
	}
}

// gitRunError wraps a git invocation's failure, forwarding ExitCode() so
// errors.As(err, &exitCoder) sees through to the underlying
// *exec.ExitError exactly as a straight-through wrapper would.
type gitRunError struct {
	args   []string
	stderr string
	err    error
}

func (e *gitRunError) Error() string {
	return "git " + strings.Join(e.args, " ") + ": " + e.err.Error() + ": " + e.stderr
}

func (e *gitRunError) Unwrap() error { return e.err }

func (e *gitRunError) ExitCode() int {
	if ee, ok := errors.AsType[*exec.ExitError](e.err); ok {
		return ee.ExitCode()
	}
	return -1
}

var predicateRepoTemplate struct {
	sync.Once
	root string
	sha  string
	err  error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if predicateRepoTemplate.root != "" {
		_ = os.RemoveAll(filepath.Dir(predicateRepoTemplate.root))
	}
	os.Exit(code)
}

// initRepo creates a fresh git repo at <tmp>/repo with an initial commit on
// "main" and returns its root path plus the initial commit's SHA.
func initRepo(t *testing.T) (root, initialSHA string) {
	t.Helper()
	predicateRepoTemplate.Do(func() {
		predicateRepoTemplate.root, predicateRepoTemplate.sha, predicateRepoTemplate.err = buildPredicateRepoTemplate(runGitRaw)
	})
	if predicateRepoTemplate.err != nil {
		t.Fatalf("build repo template: %v", predicateRepoTemplate.err)
	}

	root = filepath.Join(t.TempDir(), "repo")
	if err := os.CopyFS(root, os.DirFS(predicateRepoTemplate.root)); err != nil {
		t.Fatalf("copy repo template: %v", err)
	}
	return root, predicateRepoTemplate.sha
}

func buildPredicateRepoTemplate(run gittest.Runner) (root, initialSHA string, err error) {
	base, err := os.MkdirTemp("", "evener-worktree-predicate-template-*")
	if err != nil {
		return "", "", err
	}
	root = filepath.Join(base, "repo")
	if err := os.MkdirAll(root, 0o755); err != nil {
		return root, "", err
	}
	if _, err := run(root, "init", "-q", "-b", "main"); err != nil {
		return root, "", err
	}
	if _, err := run(root, "config", "user.email", "test@example.com"); err != nil {
		return root, "", err
	}
	if _, err := run(root, "config", "user.name", "Test"); err != nil {
		return root, "", err
	}
	if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("hi\n"), 0o644); err != nil {
		return root, "", err
	}
	if _, err := run(root, "add", "f.txt"); err != nil {
		return root, "", err
	}
	if _, err := run(root, "-c", "maintenance.auto=false", "commit", "-q", "-m", "init"); err != nil {
		return root, "", err
	}
	out, err := run(root, "rev-parse", "HEAD")
	if err != nil {
		return root, "", err
	}
	return root, strings.TrimSpace(out), nil
}

func TestPredicateFixturePublishesAfterSeedMaintenance(t *testing.T) {
	probe := gittest.NewMaintenanceProbe()
	root, _, err := buildPredicateRepoTemplate(probe.Run(runGitRaw))
	if root != "" {
		dir := filepath.Dir(root)
		t.Cleanup(func() {
			if removeErr := os.RemoveAll(dir); removeErr != nil {
				t.Errorf("remove fixture: %v", removeErr)
			}
		})
	}
	if err != nil {
		t.Fatalf("build repo template: %v", err)
	}

	destination := filepath.Join(t.TempDir(), "repo")
	if err := os.CopyFS(destination, os.DirFS(root)); err != nil {
		t.Fatalf("copy repo template: %v", err)
	}
	probe.Published()

	select {
	case <-probe.Ready:
		<-probe.Exited
	default:
	}
	if probe.MutatorErr != nil {
		t.Fatalf("maintenance mutator: %v", probe.MutatorErr)
	}
	if probe.PublishedWhileActive {
		t.Fatal("fixture publication overlapped the post-commit maintenance mutator")
	}
}

func TestPredicateFixtureSetupErrorRetainsCleanupRoot(t *testing.T) {
	root, _, err := buildPredicateRepoTemplate(func(string, ...string) (string, error) {
		return "", errors.New("injected setup error")
	})
	if root != "" {
		dir := filepath.Dir(root)
		t.Cleanup(func() {
			if removeErr := os.RemoveAll(dir); removeErr != nil {
				t.Errorf("remove fixture: %v", removeErr)
			}
			if _, statErr := os.Stat(dir); !errors.Is(statErr, os.ErrNotExist) {
				t.Errorf("fixture root remains after cleanup: %v", statErr)
			}
		})
		if _, statErr := os.Stat(dir); statErr != nil {
			t.Fatalf("fixture root was not retained: %v", statErr)
		}
	} else {
		t.Fatal("setup error did not retain fixture root")
	}
	if err == nil {
		t.Fatal("injected setup error was not returned")
	}
}

// addWorktree adds a worktree at <root>/<name> on a new branch <name>
// forked from base, returning the worktree's path.
func addWorktree(t *testing.T, root, name, base string) string {
	t.Helper()
	wtPath := filepath.Join(root, name)
	runGit(t, root, "worktree", "add", "-q", wtPath, "-b", name, base)
	return wtPath
}

// commitFile writes content to name inside dir and commits it.
func commitFile(t *testing.T, dir, name, content, msg string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	runGit(t, dir, "add", name)
	runGit(t, dir, "commit", "-q", "-m", msg)
	return strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD"))
}

// --- CleanTree ---

func TestCleanTree_Clean(t *testing.T) {
	t.Parallel()
	root, _ := initRepo(t)
	run := makeGitRunner(t, root)

	clean, offending, err := CleanTree(run, root)
	if err != nil {
		t.Fatalf("CleanTree: %v", err)
	}
	if !clean {
		t.Fatalf("expected clean, got dirty with offending=%v", offending)
	}
	if len(offending) != 0 {
		t.Fatalf("expected no offending lines, got %v", offending)
	}
}

func TestCleanTree_DirtyModified(t *testing.T) {
	t.Parallel()
	root, _ := initRepo(t)
	run := makeGitRunner(t, root)

	if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("changed\n"), 0o644); err != nil {
		t.Fatalf("write f.txt: %v", err)
	}

	clean, offending, err := CleanTree(run, root)
	if err != nil {
		t.Fatalf("CleanTree: %v", err)
	}
	if clean {
		t.Fatalf("expected dirty, got clean")
	}
	if len(offending) != 1 || !strings.Contains(offending[0], "f.txt") {
		t.Fatalf("expected one offending line mentioning f.txt, got %v", offending)
	}
}

func TestCleanTree_DirtyUntracked(t *testing.T) {
	t.Parallel()
	root, _ := initRepo(t)
	run := makeGitRunner(t, root)

	if err := os.WriteFile(filepath.Join(root, "new.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatalf("write new.txt: %v", err)
	}

	clean, offending, err := CleanTree(run, root)
	if err != nil {
		t.Fatalf("CleanTree: %v", err)
	}
	if clean {
		t.Fatalf("expected dirty, got clean")
	}
	if len(offending) != 1 || !strings.Contains(offending[0], "new.txt") {
		t.Fatalf("expected one offending line mentioning new.txt, got %v", offending)
	}
}

// --- Unchanged ---

func TestUnchanged_CleanAndTipEqualsBase(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	wt := addWorktree(t, root, "lane", base)
	run := makeGitRunner(t, root)

	got, err := Unchanged(run, wt, base)
	if err != nil {
		t.Fatalf("Unchanged: %v", err)
	}
	if !got {
		t.Fatalf("expected unchanged=true")
	}
}

func TestUnchanged_CleanButTipMoved(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	wt := addWorktree(t, root, "lane", base)
	commitFile(t, wt, "lane.txt", "lane work\n", "lane commit")
	run := makeGitRunner(t, root)

	got, err := Unchanged(run, wt, base)
	if err != nil {
		t.Fatalf("Unchanged: %v", err)
	}
	if got {
		t.Fatalf("expected unchanged=false (tip moved)")
	}
}

func TestUnchanged_DirtyButTipEqualsBase(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	wt := addWorktree(t, root, "lane", base)
	if err := os.WriteFile(filepath.Join(wt, "scratch.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatalf("write scratch.txt: %v", err)
	}
	run := makeGitRunner(t, root)

	got, err := Unchanged(run, wt, base)
	if err != nil {
		t.Fatalf("Unchanged: %v", err)
	}
	if got {
		t.Fatalf("expected unchanged=false (dirty)")
	}
}

// --- Merged: fixture 1, true merge (merge commit) → ancestry arm ---

func TestMerged_TrueMerge_AncestryArm(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	wt := addWorktree(t, root, "lane", base)
	tip := commitFile(t, wt, "lane.txt", "lane work\n", "lane commit")

	// Merge lane into main with a real merge commit (--no-ff).
	runGit(t, root, "merge", "-q", "--no-ff", "-m", "merge lane", "lane")

	run := makeGitRunner(t, root)
	result, err := Merged(run, tip, "main", base)
	if err != nil {
		t.Fatalf("Merged: %v", err)
	}
	if !result.Merged {
		t.Fatalf("expected merged=true, got %+v", result)
	}
	if result.Arm != "ancestry" {
		t.Fatalf("expected arm=ancestry, got %+v", result)
	}
	if result.TargetRef != "refs/heads/main" {
		t.Fatalf("expected TargetRef=refs/heads/main, got %+v", result)
	}
}

// --- Merged: fixture 2, fast-forward merge → ancestry arm ---

func TestMerged_FastForward_AncestryArm(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	wt := addWorktree(t, root, "lane", base)
	tip := commitFile(t, wt, "lane.txt", "lane work\n", "lane commit")

	// Fast-forward main to lane's tip (main never diverged).
	runGit(t, root, "merge", "-q", "--ff-only", "lane")

	run := makeGitRunner(t, root)
	result, err := Merged(run, tip, "main", base)
	if err != nil {
		t.Fatalf("Merged: %v", err)
	}
	if !result.Merged || result.Arm != "ancestry" {
		t.Fatalf("expected merged=true arm=ancestry, got %+v", result)
	}
}

// --- Merged: fixture 3, rebase-merge → cherry arm ---

func TestMerged_RebaseMerge_CherryArm(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	wt := addWorktree(t, root, "lane", base)
	tip := commitFile(t, wt, "lane.txt", "lane work\n", "lane commit")

	// Advance main independently so the lane must be rebased, not ff'd.
	commitFile(t, root, "main.txt", "main work\n", "main commit")

	// Rebase the lane onto main's new tip, then fast-forward main onto the
	// rebased lane. The lane branch itself still points at the ORIGINAL
	// (pre-rebase) commit — ancestry must fail; only cherry can recognize
	// this.
	runGit(t, wt, "rebase", "-q", "main")
	runGit(t, root, "merge", "-q", "--ff-only", "lane")

	run := makeGitRunner(t, root)
	result, err := Merged(run, tip, "main", base)
	if err != nil {
		t.Fatalf("Merged: %v", err)
	}
	if !result.Merged {
		t.Fatalf("expected merged=true, got %+v", result)
	}
	if result.Arm != "cherry" {
		t.Fatalf("expected arm=cherry, got %+v", result)
	}
}

// --- Merged: fixture 4, single-commit squash merge → cherry arm ---

func TestMerged_SingleCommitSquash_CherryArm(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	wt := addWorktree(t, root, "lane", base)
	tip := commitFile(t, wt, "lane.txt", "lane work\n", "lane commit")

	// Squash-merge lane into main: content lands, but as a NEW commit with
	// a different tree/parent history than the lane's own commit.
	runGit(t, root, "merge", "-q", "--squash", "lane")
	runGit(t, root, "commit", "-q", "-m", "squash lane")

	run := makeGitRunner(t, root)
	result, err := Merged(run, tip, "main", base)
	if err != nil {
		t.Fatalf("Merged: %v", err)
	}
	if !result.Merged {
		t.Fatalf("expected merged=true, got %+v", result)
	}
	if result.Arm != "cherry" {
		t.Fatalf("expected arm=cherry, got %+v", result)
	}
}

// --- Merged: fixture 5, multi-commit squash merge → NOT merged (documented
// undetectable case per spec §5/§11) ---

func TestMerged_MultiCommitSquash_NotDetected(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	wt := addWorktree(t, root, "lane", base)
	commitFile(t, wt, "a.txt", "a\n", "lane commit A")
	tip := commitFile(t, wt, "b.txt", "b\n", "lane commit B")

	// Squash-merge lane (two commits) into main as a single new commit. The
	// squash commit is the SUM of the lane; no per-commit equivalence
	// exists, so cherry cannot recognize either lane commit individually.
	runGit(t, root, "merge", "-q", "--squash", "lane")
	runGit(t, root, "commit", "-q", "-m", "squash lane (2 commits)")

	run := makeGitRunner(t, root)
	result, err := Merged(run, tip, "main", base)
	if err != nil {
		t.Fatalf("Merged: %v", err)
	}
	if result.Merged {
		t.Fatalf("expected merged=false (multi-commit squash is documented undetectable), got %+v", result)
	}
}

// --- Merged: fixture 6, detached-HEAD main root reviewing the tip → NOT
// merged (rev-6 destruction case: HEAD must never be consulted) ---

func TestMerged_DetachedHEADReviewingTip_NotMerged(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	wt := addWorktree(t, root, "lane", base)
	tip := commitFile(t, wt, "lane.txt", "lane work\n", "lane commit")

	// main never merged lane. Now the user checks out the lane's tip
	// SHA detached in the MAIN repo root, "reviewing" it — this must not
	// make Merged consult HEAD and see the tip as its own ancestor.
	runGit(t, root, "checkout", "-q", "--detach", tip)

	run := makeGitRunner(t, root)
	result, err := Merged(run, tip, "main", base)
	if err != nil {
		t.Fatalf("Merged: %v", err)
	}
	if result.Merged {
		t.Fatalf("expected merged=false (HEAD must not be consulted), got %+v", result)
	}
}

// --- Merged: fixture 7, local target branch parked behind but
// refs/remotes/origin/<target> contains the merge → merged via
// remote-tracking tip ---

func TestMerged_RemoteTrackingTipAheadOfLocal(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	wt := addWorktree(t, root, "lane", base)
	tip := commitFile(t, wt, "lane.txt", "lane work\n", "lane commit")

	// Set up a bare "remote", clone-equivalent via a local path remote, so
	// we get real refs/remotes/origin/* refs from an actual fetch.
	remoteDir := filepath.Join(t.TempDir(), "origin.git")
	runGit(t, root, "init", "-q", "--bare", remoteDir)
	runGit(t, root, "remote", "add", "origin", remoteDir)
	// Push main (still at base) so origin/main exists...
	runGit(t, root, "push", "-q", "origin", "main")

	// ...then merge lane into main LOCALLY-BUT-SEPARATELY: simulate "origin
	// has the merge, local main is parked behind" by merging on a scratch
	// clone and pushing that, leaving local main untouched at base.
	scratch := filepath.Join(t.TempDir(), "scratch")
	runGit(t, root, "clone", "-q", remoteDir, scratch)
	runGit(t, scratch, "config", "user.email", "test@example.com")
	runGit(t, scratch, "config", "user.name", "Test")
	// The bare remote's HEAD symref may still point at a never-pushed
	// default branch (e.g. "master"), which would leave the clone's
	// checkout unborn — check out the pushed branch explicitly.
	runGit(t, scratch, "checkout", "-q", "-B", "main", "origin/main")
	runGit(t, scratch, "fetch", "-q", root, "lane:lane")
	runGit(t, scratch, "merge", "-q", "--no-ff", "-m", "merge lane", "lane")
	runGit(t, scratch, "push", "-q", "origin", "main")

	// Refresh origin/main's remote-tracking ref in root without moving
	// local main.
	runGit(t, root, "fetch", "-q", "origin")

	// Confirm the setup: local main must still be at base (behind), and
	// refs/remotes/origin/main must differ from it.
	localMainSHA := strings.TrimSpace(runGit(t, root, "rev-parse", "refs/heads/main"))
	if localMainSHA != base {
		t.Fatalf("fixture setup: expected local main to stay at base %s, got %s", base, localMainSHA)
	}
	remoteMainSHA := strings.TrimSpace(runGit(t, root, "rev-parse", "refs/remotes/origin/main"))
	if remoteMainSHA == base {
		t.Fatalf("fixture setup: expected refs/remotes/origin/main to be ahead of base")
	}

	run := makeGitRunner(t, root)
	result, err := Merged(run, tip, "main", base)
	if err != nil {
		t.Fatalf("Merged: %v", err)
	}
	if !result.Merged {
		t.Fatalf("expected merged=true via remote-tracking tip, got %+v", result)
	}
	if result.TargetRef != "refs/remotes/origin/main" {
		t.Fatalf("expected TargetRef=refs/remotes/origin/main, got %+v", result)
	}
}

// --- Merged: fixture 8, target branch deleted entirely → TargetUnknown ---

func TestMerged_TargetBranchDeleted_TargetUnknown(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	wt := addWorktree(t, root, "lane", base)
	tip := commitFile(t, wt, "lane.txt", "lane work\n", "lane commit")

	run := makeGitRunner(t, root)
	result, err := Merged(run, tip, "does-not-exist", base)
	if err != nil {
		t.Fatalf("Merged: %v", err)
	}
	if result.Merged {
		t.Fatalf("expected merged=false, got %+v", result)
	}
	if !result.TargetUnknown {
		t.Fatalf("expected TargetUnknown=true, got %+v", result)
	}
}

func TestMerged_EmptyMergeTarget_TargetUnknown(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	wt := addWorktree(t, root, "lane", base)
	tip := commitFile(t, wt, "lane.txt", "lane work\n", "lane commit")

	run := makeGitRunner(t, root)
	result, err := Merged(run, tip, "", base)
	if err != nil {
		t.Fatalf("Merged: %v", err)
	}
	if result.Merged {
		t.Fatalf("expected merged=false, got %+v", result)
	}
	if !result.TargetUnknown {
		t.Fatalf("expected TargetUnknown=true, got %+v", result)
	}
}

// --- CleanTree / Unchanged: real git error paths ---

func TestCleanTree_ErrorOnNonexistentPath(t *testing.T) {
	t.Parallel()
	root, _ := initRepo(t)
	run := makeGitRunner(t, root)

	_, _, err := CleanTree(run, filepath.Join(root, "does-not-exist"))
	if err == nil {
		t.Fatalf("CleanTree on a nonexistent path = nil error, want error")
	}
}

func TestUnchanged_PropagatesCleanTreeError(t *testing.T) {
	t.Parallel()
	root, _ := initRepo(t)
	run := makeGitRunner(t, root)

	_, err := Unchanged(run, filepath.Join(root, "does-not-exist"), "deadbeef")
	if err == nil {
		t.Fatalf("Unchanged on a nonexistent path = nil error, want error")
	}
}

// TestUnchanged_ErrorOnUnbornHEAD covers rev-parse HEAD's own failure mode
// (distinct from CleanTree's): a freshly `git init`'d repo with no commits
// has an unborn HEAD, so `status --porcelain` still succeeds (empty tree,
// clean) but `rev-parse HEAD` genuinely fails.
func TestUnchanged_ErrorOnUnbornHEAD(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "unborn")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	runGit(t, root, "init", "-q", "-b", "main")
	run := makeGitRunner(t, root)

	_, err := Unchanged(run, root, "deadbeef")
	if err == nil {
		t.Fatalf("Unchanged against an unborn HEAD = nil error, want error")
	}
}

// --- isAncestor / isBehind / cherryEquivalent / checkMerged: direct
// white-box tests of the unexported arms (same package), covering error and
// edge branches that Merged's fixtures above don't reach on their own. ---

func TestIsAncestor_GenuineFailureNotExitOne(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	run := makeGitRunner(t, root)

	// A well-formed but nonexistent object: merge-base --is-ancestor fails
	// with "fatal: Not a valid object name" (exit 128, not the "not an
	// ancestor" exit 1) — a genuine failure, distinct from a negative result.
	_, err := isAncestor(run, "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef", base)
	if err == nil {
		t.Fatalf("isAncestor with an unknown object = nil error, want a genuine failure")
	}
}

func TestIsBehind_EqualSHAs(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	run := makeGitRunner(t, root)

	behind, err := isBehind(run, base, base)
	if err != nil {
		t.Fatalf("isBehind: %v", err)
	}
	if behind {
		t.Fatalf("isBehind(sha, sha) = true, want false (short-circuit on equal SHAs)")
	}
}

func TestCherryEquivalent_ErrorOnBadRef(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	run := makeGitRunner(t, root)

	_, err := cherryEquivalent(run, "not-a-real-ref", base, base)
	if err == nil {
		t.Fatalf("cherryEquivalent with a bad ref = nil error, want error")
	}
}

// TestCherryEquivalent_ZeroCommitsSinceBase covers the "nothing to check"
// branch: base..tip has no commits, so `git cherry` emits nothing. Per the
// doc comment this must NOT be treated as cherry-merged (that's Unchanged's
// case) — false, not true.
func TestCherryEquivalent_ZeroCommitsSinceBase(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	run := makeGitRunner(t, root)

	got, err := cherryEquivalent(run, base, base, base)
	if err != nil {
		t.Fatalf("cherryEquivalent: %v", err)
	}
	if got {
		t.Fatalf("cherryEquivalent with zero commits since base = true, want false")
	}
}

func TestCheckMerged_PropagatesIsAncestorError(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	run := makeGitRunner(t, root)

	_, _, err := checkMerged(run, "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef", base, base)
	if err == nil {
		t.Fatalf("checkMerged with an unknown tip = nil error, want error")
	}
}

func TestCheckMerged_PropagatesCherryEquivalentError(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	wt := addWorktree(t, root, "lane", base)
	tip := commitFile(t, wt, "lane.txt", "lane work\n", "lane commit")
	run := makeGitRunner(t, root)

	// isAncestor(tip, "unrelated-branch") is a genuine "false, no error" (tip
	// is not an ancestor of a branch that shares no history via a valid
	// ref)... but to reach cherryEquivalent's error arm specifically, the
	// ancestry check must succeed (false) and then cherry itself must fail —
	// use a nonexistent base ref to fail the `git cherry` invocation while
	// letting merge-base -is-ancestor succeed as "not an ancestor" against a
	// real (but unrelated) target.
	other := addWorktree(t, root, "other", base)
	otherTip := commitFile(t, other, "other.txt", "other work\n", "other commit")

	_, _, err := checkMerged(run, tip, otherTip, "not-a-real-ref")
	if err == nil {
		t.Fatalf("checkMerged with a bad base ref = nil error, want error")
	}
}

// --- remoteTrackingTips: error and parsing edge cases ---

func TestRemoteTrackingTips_ErrorOutsideRepo(t *testing.T) {
	t.Parallel()
	notARepo := t.TempDir()
	run := makeGitRunner(t, notARepo)

	_, err := remoteTrackingTips(run, "main")
	if err == nil {
		t.Fatalf("remoteTrackingTips outside a repo = nil error, want error")
	}
}

// TestRemoteTrackingTips_SkipsMalformedLine feeds remoteTrackingTips a fake
// GitRunner that returns a for-each-ref line with no space separator. Real
// `git for-each-ref --format="%(refname) %(objectname)"` output always
// contains the literal space from the format string, so this shape cannot
// occur from a real git invocation — this is a defensive tolerance in the
// line parser itself (strings.Cut's ok=false arm), exercised directly
// against a scripted stand-in for the git binary rather than asserting
// anything about the stand-in's own behavior.
func TestRemoteTrackingTips_SkipsMalformedLine(t *testing.T) {
	run := func(args ...string) (string, error) {
		return "malformed-line-no-space\nrefs/remotes/origin/main deadbeef\n", nil
	}
	tips, err := remoteTrackingTips(run, "main")
	if err != nil {
		t.Fatalf("remoteTrackingTips: %v", err)
	}
	if len(tips) != 1 || tips[0].ref != "refs/remotes/origin/main" || tips[0].sha != "deadbeef" {
		t.Fatalf("expected the malformed line skipped and the well-formed one kept, got %+v", tips)
	}
}

// --- Merged: local target ref missing entirely, only a remote-tracking tip
// exists (the !localExists append arm) ---

func TestMerged_LocalTargetMissingRemoteTrackingOnly(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	wt := addWorktree(t, root, "lane", base)
	tip := commitFile(t, wt, "lane.txt", "lane work\n", "lane commit")

	// Build "feature" on a scratch clone, merge lane into it, push to a bare
	// remote as origin/feature — then never create a local "feature" branch
	// in root at all, so refs/heads/feature does not exist but
	// refs/remotes/origin/feature does.
	remoteDir := filepath.Join(t.TempDir(), "origin.git")
	runGit(t, root, "init", "-q", "--bare", remoteDir)
	runGit(t, root, "remote", "add", "origin", remoteDir)
	runGit(t, root, "push", "-q", "origin", "main:feature")

	scratch := filepath.Join(t.TempDir(), "scratch")
	runGit(t, root, "clone", "-q", remoteDir, scratch)
	runGit(t, scratch, "config", "user.email", "test@example.com")
	runGit(t, scratch, "config", "user.name", "Test")
	runGit(t, scratch, "checkout", "-q", "-B", "feature", "origin/feature")
	runGit(t, scratch, "fetch", "-q", root, "lane:lane")
	runGit(t, scratch, "merge", "-q", "--no-ff", "-m", "merge lane", "lane")
	runGit(t, scratch, "push", "-q", "origin", "feature")

	runGit(t, root, "fetch", "-q", "origin")

	// Confirm the fixture: no local "feature" branch in root.
	if _, err := exec.Command("git", "-C", root, "rev-parse", "--verify", "refs/heads/feature").CombinedOutput(); err == nil {
		t.Fatalf("fixture setup: expected refs/heads/feature to NOT exist locally")
	}

	run := makeGitRunner(t, root)
	result, err := Merged(run, tip, "feature", base)
	if err != nil {
		t.Fatalf("Merged: %v", err)
	}
	if !result.Merged {
		t.Fatalf("expected merged=true via the remote-only target, got %+v", result)
	}
	if result.TargetRef != "refs/remotes/origin/feature" {
		t.Fatalf("expected TargetRef=refs/remotes/origin/feature, got %+v", result)
	}
}

// --- Merged: deep error propagation from its three git-calling helpers.
// Scripted stand-ins are used here (rather than a real repo) because these
// specifically are genuine-failure branches of git subcommands invoked
// several calls deep inside Merged's own control flow, not reachable by
// shaping real repo state without also changing which arm executes. Each
// assertion is about Merged's own error-propagation logic, not about the
// stand-in. ---

func TestMerged_PropagatesRemoteTrackingTipsError(t *testing.T) {
	run := func(args ...string) (string, error) {
		if len(args) > 0 && args[0] == "for-each-ref" {
			return "", errors.New("simulated for-each-ref failure")
		}
		return "", &gitRunError{args: args, err: errors.New("not found")}
	}
	_, err := Merged(run, "tip-sha", "main", "base-sha")
	if err == nil {
		t.Fatalf("Merged with a failing for-each-ref = nil error, want error")
	}
}

func TestMerged_PropagatesIsBehindError(t *testing.T) {
	const localSHA = "1111111111111111111111111111111111111111"
	const remoteSHA = "2222222222222222222222222222222222222222"
	run := func(args ...string) (string, error) {
		switch {
		case len(args) > 0 && args[0] == "rev-parse" && args[1] == "--verify":
			return localSHA, nil
		case len(args) > 0 && args[0] == "for-each-ref":
			return "refs/remotes/origin/main " + remoteSHA + "\n", nil
		case len(args) > 0 && args[0] == "merge-base":
			return "", &gitRunError{args: args, err: errors.New("simulated merge-base failure")}
		}
		return "", &gitRunError{args: args, err: errors.New("unexpected call")}
	}
	_, err := Merged(run, "tip-sha", "main", "base-sha")
	if err == nil {
		t.Fatalf("Merged with a failing isBehind merge-base = nil error, want error")
	}
}

func TestMerged_PropagatesCheckMergedError(t *testing.T) {
	const localSHA = "1111111111111111111111111111111111111111"
	run := func(args ...string) (string, error) {
		switch {
		case len(args) > 0 && args[0] == "rev-parse" && args[1] == "--verify":
			return localSHA, nil
		case len(args) > 0 && args[0] == "for-each-ref":
			// No remote-tracking tips: only the local candidate reaches
			// checkMerged, so this exercises checkMerged's error arm (line
			// 250-252) rather than isBehind's (already covered above).
			return "", nil
		case len(args) > 0 && args[0] == "merge-base":
			return "", &gitRunError{args: args, err: errors.New("simulated merge-base failure")}
		}
		return "", &gitRunError{args: args, err: errors.New("unexpected call")}
	}
	_, err := Merged(run, "tip-sha", "main", "base-sha")
	if err == nil {
		t.Fatalf("Merged with a failing checkMerged arm = nil error, want error")
	}
}

// --- MergedAncestryLocal: the automatic-disposal-safe tier (local
// refs/heads ancestry only; no remote-tracking evidence, no cherry arm) ---

// loggingRunner wraps inner, appending each invocation's joined args to log,
// so a test can assert which git subcommands ran (e.g. that `git cherry`
// never executed).
func loggingRunner(inner GitRunner, log *[]string) GitRunner {
	return func(args ...string) (string, error) {
		*log = append(*log, strings.Join(args, " "))
		return inner(args...)
	}
}

// (a) lane merged into the LOCAL branch target → true, ancestry arm.
func TestMergedAncestryLocal_MergedIntoLocalBranch_True(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	wt := addWorktree(t, root, "lane", base)
	tip := commitFile(t, wt, "lane.txt", "lane work\n", "lane commit")
	runGit(t, root, "merge", "-q", "--no-ff", "-m", "merge lane", "lane")

	run := makeGitRunner(t, root)
	result, err := MergedAncestryLocal(run, tip, "main")
	if err != nil {
		t.Fatalf("MergedAncestryLocal: %v", err)
	}
	if !result.Merged || result.Arm != "ancestry" {
		t.Fatalf("expected merged=true arm=ancestry, got %+v", result)
	}
	if result.TargetRef != "refs/heads/main" {
		t.Fatalf("expected TargetRef=refs/heads/main, got %+v", result)
	}
}

// (b) merge_target resolves ONLY to refs/remotes/* and ancestry against that
// tracking tip holds — MergedAncestryLocal must still return false (a stale
// tracking ref left by an upstream force-push can contain the lane tip while
// the recreated upstream branch does not, so it is not auto-trustworthy).
// Also asserts `git cherry` never ran: the patch-equivalence arm is excluded
// entirely from the automatic tier.
func TestMergedAncestryLocal_RemoteTrackingOnly_FalseNoCherry(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	wt := addWorktree(t, root, "lane", base)
	tip := commitFile(t, wt, "lane.txt", "lane work\n", "lane commit")

	// Build "feature" on a scratch clone, merge lane into it, push to a bare
	// remote as origin/feature — never create a local "feature" branch, so
	// only refs/remotes/origin/feature exists and it DOES contain the merge.
	remoteDir := filepath.Join(t.TempDir(), "origin.git")
	runGit(t, root, "init", "-q", "--bare", remoteDir)
	runGit(t, root, "remote", "add", "origin", remoteDir)
	runGit(t, root, "push", "-q", "origin", "main:feature")

	scratch := filepath.Join(t.TempDir(), "scratch")
	runGit(t, root, "clone", "-q", remoteDir, scratch)
	runGit(t, scratch, "config", "user.email", "test@example.com")
	runGit(t, scratch, "config", "user.name", "Test")
	runGit(t, scratch, "checkout", "-q", "-B", "feature", "origin/feature")
	runGit(t, scratch, "fetch", "-q", root, "lane:lane")
	runGit(t, scratch, "merge", "-q", "--no-ff", "-m", "merge lane", "lane")
	runGit(t, scratch, "push", "-q", "origin", "feature")
	runGit(t, root, "fetch", "-q", "origin")

	// Sanity: the loose two-arm Merged WOULD accept this via the remote tip.
	loose, err := Merged(makeGitRunner(t, root), tip, "feature", base)
	if err != nil {
		t.Fatalf("Merged (sanity): %v", err)
	}
	if !loose.Merged || loose.TargetRef != "refs/remotes/origin/feature" {
		t.Fatalf("fixture sanity: expected loose Merged via remote tip, got %+v", loose)
	}

	var log []string
	run := loggingRunner(makeGitRunner(t, root), &log)
	result, err := MergedAncestryLocal(run, tip, "feature")
	if err != nil {
		t.Fatalf("MergedAncestryLocal: %v", err)
	}
	if result.Merged {
		t.Fatalf("expected merged=false (remote-tracking evidence is not auto-trustworthy), got %+v", result)
	}
	if !result.TargetUnknown {
		t.Fatalf("expected TargetUnknown=true (no local branch), got %+v", result)
	}
	for _, call := range log {
		if strings.HasPrefix(call, "cherry ") || call == "cherry" {
			t.Fatalf("git cherry must never run in the automatic tier; call log: %v", log)
		}
	}
}

// (c) unmerged lane → false.
func TestMergedAncestryLocal_Unmerged_False(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	wt := addWorktree(t, root, "lane", base)
	tip := commitFile(t, wt, "lane.txt", "lane work\n", "lane commit")

	run := makeGitRunner(t, root)
	result, err := MergedAncestryLocal(run, tip, "main")
	if err != nil {
		t.Fatalf("MergedAncestryLocal: %v", err)
	}
	if result.Merged {
		t.Fatalf("expected merged=false (lane never merged), got %+v", result)
	}
	if result.TargetRef != "refs/heads/main" {
		t.Fatalf("expected TargetRef=refs/heads/main, got %+v", result)
	}
}

// (d) empty target → TargetUnknown, merged=false.
func TestMergedAncestryLocal_EmptyTarget_TargetUnknown(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	wt := addWorktree(t, root, "lane", base)
	tip := commitFile(t, wt, "lane.txt", "lane work\n", "lane commit")

	run := makeGitRunner(t, root)
	result, err := MergedAncestryLocal(run, tip, "")
	if err != nil {
		t.Fatalf("MergedAncestryLocal: %v", err)
	}
	if result.Merged || !result.TargetUnknown {
		t.Fatalf("expected merged=false TargetUnknown=true, got %+v", result)
	}
}

// (d) deleted target (no local branch, no remote tip) → TargetUnknown.
func TestMergedAncestryLocal_DeletedTarget_TargetUnknown(t *testing.T) {
	t.Parallel()
	root, base := initRepo(t)
	wt := addWorktree(t, root, "lane", base)
	tip := commitFile(t, wt, "lane.txt", "lane work\n", "lane commit")

	run := makeGitRunner(t, root)
	result, err := MergedAncestryLocal(run, tip, "does-not-exist")
	if err != nil {
		t.Fatalf("MergedAncestryLocal: %v", err)
	}
	if result.Merged || !result.TargetUnknown {
		t.Fatalf("expected merged=false TargetUnknown=true, got %+v", result)
	}
}

// Error propagation: an unknown tip object makes isAncestor genuinely fail
// (exit 128, not the exit-1 negative result), which must surface as an error.
func TestMergedAncestryLocal_PropagatesIsAncestorError(t *testing.T) {
	t.Parallel()
	root, _ := initRepo(t)
	run := makeGitRunner(t, root)

	_, err := MergedAncestryLocal(run, "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef", "main")
	if err == nil {
		t.Fatalf("MergedAncestryLocal with an unknown tip = nil error, want a genuine failure")
	}
}

// --- Adopted: truth table ---

func TestAdopted_TruthTable(t *testing.T) {
	const base = "base-sha"
	const removal = "removal-sha"
	const moved = "moved-sha"

	tests := []struct {
		name         string
		tip          string
		base         string
		tipAtRemoval string
		want         bool
	}{
		{"moved tip is adopted", moved, base, removal, true},
		{"tip equals base is not adopted", base, base, removal, false},
		{"tip equals tipAtRemoval is not adopted", removal, base, removal, false},
		{"reset back to base is not adopted", base, base, moved, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Adopted(tt.tip, tt.base, tt.tipAtRemoval)
			if got != tt.want {
				t.Fatalf("Adopted(%q, %q, %q) = %v, want %v", tt.tip, tt.base, tt.tipAtRemoval, got, tt.want)
			}
		})
	}
}

func TestCleanTree(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		prepare   func(t *testing.T, root string)
		target    func(root string) string
		wantClean bool
		wantLines int
		wantErr   bool
	}{
		{
			name:      "clean worktree",
			wantClean: true,
		},
		{
			name: "modified tracked file",
			prepare: func(t *testing.T, root string) {
				if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("changed\n"), 0o644); err != nil {
					t.Fatalf("write f.txt: %v", err)
				}
			},
			wantClean: false,
			wantLines: 1,
		},
		{
			name: "untracked file",
			prepare: func(t *testing.T, root string) {
				if err := os.WriteFile(filepath.Join(root, "new.txt"), []byte("new\n"), 0o644); err != nil {
					t.Fatalf("write new.txt: %v", err)
				}
			},
			wantClean: false,
			wantLines: 1,
		},
		{
			name:    "nonexistent path",
			target:  func(root string) string { return filepath.Join(root, "does-not-exist") },
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root, _ := initRepo(t)
			if tt.prepare != nil {
				tt.prepare(t, root)
			}
			path := root
			if tt.target != nil {
				path = tt.target(root)
			}
			clean, offending, err := CleanTree(makeGitRunner(t, root), path)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("CleanTree(%s) = clean=%v, offending=%v, nil error, want error", tt.name, clean, offending)
				}
				return
			}
			if err != nil {
				t.Fatalf("CleanTree: %v", err)
			}
			if clean != tt.wantClean {
				t.Fatalf("clean = %v, want %v (offending=%v)", clean, tt.wantClean, offending)
			}
			if len(offending) != tt.wantLines {
				t.Fatalf("len(offending) = %d, want %d: %v", len(offending), tt.wantLines, offending)
			}
		})
	}
}

func TestUnchanged(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		prepare func(t *testing.T, root, base string)
		path    func(root string) string
		tip     func(root, base string) string
		want    bool
		wantErr bool
		unborn  bool
	}{
		{
			name: "clean tree and tip equals base",
			want: true,
		},
		{
			name: "clean tree but tip moved",
			prepare: func(t *testing.T, root, base string) {
				commitFile(t, root, "moved.txt", "moved\n", "moved")
			},
			tip:  func(root, base string) string { return "moved-tip" },
			want: false,
		},
		{
			name: "dirty tree but tip equals base",
			prepare: func(t *testing.T, root, base string) {
				if err := os.WriteFile(filepath.Join(root, "dirty.txt"), []byte("dirty\n"), 0o644); err != nil {
					t.Fatalf("write dirty.txt: %v", err)
				}
			},
			want: false,
		},
		{
			name:    "nonexistent path propagates clean tree error",
			path:    func(root string) string { return filepath.Join(root, "does-not-exist") },
			wantErr: true,
		},
		{
			name:    "unborn HEAD error",
			wantErr: true,
			unborn:  true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var root, base string
			if tt.unborn {
				root = filepath.Join(t.TempDir(), "unborn")
				if err := os.Mkdir(root, 0o755); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				runGit(t, root, "init", "-q", "-b", "main")
				base = "deadbeef"
			} else {
				root, base = initRepo(t)
				if tt.prepare != nil {
					tt.prepare(t, root, base)
				}
			}
			path := root
			if tt.path != nil {
				path = tt.path(root)
			}
			tip := base
			if tt.tip != nil {
				tip = tt.tip(root, base)
			}
			got, err := Unchanged(makeGitRunner(t, root), path, tip)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("Unchanged = %v, nil error, want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("Unchanged: %v", err)
			}
			if got != tt.want {
				t.Fatalf("Unchanged = %v, want %v", got, tt.want)
			}
		})
	}
}

// pushLaneMergeToRemoteTracking builds a bare origin, publishes the fixture's
// main (or a named branch created from main), merges the lane branch into a
// scratch clone, pushes the result, and fetches it back into root.
func pushLaneMergeToRemoteTracking(t *testing.T, root, branch string) {
	t.Helper()
	remoteDir := filepath.Join(t.TempDir(), "origin.git")
	runGit(t, root, "init", "-q", "--bare", remoteDir)
	runGit(t, root, "remote", "add", "origin", remoteDir)
	if branch == "main" {
		runGit(t, root, "push", "-q", "origin", "main")
	} else {
		runGit(t, root, "push", "-q", "origin", "main:"+branch)
	}
	scratch := filepath.Join(t.TempDir(), "scratch")
	runGit(t, root, "clone", "-q", remoteDir, scratch)
	runGit(t, scratch, "config", "user.email", "test@example.com")
	runGit(t, scratch, "config", "user.name", "Test")
	runGit(t, scratch, "checkout", "-q", "-B", branch, "origin/"+branch)
	runGit(t, scratch, "fetch", "-q", root, "lane:lane")
	runGit(t, scratch, "merge", "-q", "--no-ff", "-m", "merge lane", "lane")
	runGit(t, scratch, "push", "-q", "origin", branch)
	runGit(t, root, "fetch", "-q", "origin")
}

func TestMerged(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		prepare       func(t *testing.T, root, wt, base, tip string) string
		target        string
		wantMerged    bool
		wantArm       string
		wantTargetRef string
		wantUnknown   bool
	}{
		{
			name: "true merge ancestry arm",
			prepare: func(t *testing.T, root, wt, base, tip string) string {
				runGit(t, root, "merge", "-q", "--no-ff", "-m", "merge lane", "lane")
				return ""
			},
			target:        "main",
			wantMerged:    true,
			wantArm:       "ancestry",
			wantTargetRef: "refs/heads/main",
		},
		{
			name: "fast forward ancestry arm",
			prepare: func(t *testing.T, root, wt, base, tip string) string {
				runGit(t, root, "merge", "-q", "--ff-only", "lane")
				return ""
			},
			target:     "main",
			wantMerged: true,
			wantArm:    "ancestry",
		},
		{
			name: "rebase merge cherry arm",
			prepare: func(t *testing.T, root, wt, base, tip string) string {
				commitFile(t, root, "main.txt", "main work\n", "main commit")
				runGit(t, wt, "rebase", "-q", "main")
				runGit(t, root, "merge", "-q", "--ff-only", "lane")
				return ""
			},
			target:     "main",
			wantMerged: true,
			wantArm:    "cherry",
		},
		{
			name: "single commit squash cherry arm",
			prepare: func(t *testing.T, root, wt, base, tip string) string {
				runGit(t, root, "merge", "-q", "--squash", "lane")
				runGit(t, root, "commit", "-q", "-m", "squash lane")
				return ""
			},
			target:     "main",
			wantMerged: true,
			wantArm:    "cherry",
		},
		{
			name: "multi commit squash not detected",
			prepare: func(t *testing.T, root, wt, base, tip string) string {
				commitFile(t, wt, "a.txt", "a\n", "lane commit A")
				newTip := commitFile(t, wt, "b.txt", "b\n", "lane commit B")
				runGit(t, root, "merge", "-q", "--squash", "lane")
				runGit(t, root, "commit", "-q", "-m", "squash lane (2 commits)")
				return newTip
			},
			target:     "main",
			wantMerged: false,
		},
		{
			name: "detached head reviewing tip not merged",
			prepare: func(t *testing.T, root, wt, base, tip string) string {
				runGit(t, root, "checkout", "-q", "--detach", tip)
				return ""
			},
			target:     "main",
			wantMerged: false,
		},
		{
			name: "remote tracking tip ahead of local",
			prepare: func(t *testing.T, root, wt, base, tip string) string {
				pushLaneMergeToRemoteTracking(t, root, "main")
				return ""
			},
			target:        "main",
			wantMerged:    true,
			wantTargetRef: "refs/remotes/origin/main",
		},
		{
			name:        "target branch deleted",
			target:      "does-not-exist",
			wantMerged:  false,
			wantUnknown: true,
		},
		{
			name:        "empty merge target",
			target:      "",
			wantMerged:  false,
			wantUnknown: true,
		},
		{
			name: "local target missing remote tracking only",
			prepare: func(t *testing.T, root, wt, base, tip string) string {
				pushLaneMergeToRemoteTracking(t, root, "feature")
				if err := exec.Command("git", "-C", root, "rev-parse", "--verify", "--quiet", "refs/heads/feature").Run(); err == nil {
					t.Fatalf("fixture invariant violated: refs/heads/feature exists locally")
				}
				return ""
			},
			target:        "feature",
			wantMerged:    true,
			wantTargetRef: "refs/remotes/origin/feature",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root, base := initRepo(t)
			wt := addWorktree(t, root, "lane", base)
			tip := commitFile(t, wt, "lane.txt", "lane work\n", "lane commit")
			if tt.prepare != nil {
				if returned := tt.prepare(t, root, wt, base, tip); returned != "" {
					tip = returned
				}
			}
			result, err := Merged(makeGitRunner(t, root), tip, tt.target, base)
			if err != nil {
				t.Fatalf("Merged: %v", err)
			}
			if result.Merged != tt.wantMerged {
				t.Fatalf("Merged = %+v, want Merged=%v", result, tt.wantMerged)
			}
			if tt.wantArm != "" && result.Arm != tt.wantArm {
				t.Fatalf("Arm = %q, want %q (result=%+v)", result.Arm, tt.wantArm, result)
			}
			if tt.wantTargetRef != "" && result.TargetRef != tt.wantTargetRef {
				t.Fatalf("TargetRef = %q, want %q (result=%+v)", result.TargetRef, tt.wantTargetRef, result)
			}
			if result.TargetUnknown != tt.wantUnknown {
				t.Fatalf("TargetUnknown = %v, want %v (result=%+v)", result.TargetUnknown, tt.wantUnknown, result)
			}
		})
	}
}

func TestMerged_PropagatesErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		run  GitRunner
	}{
		{
			name: "remote tracking tips error",
			run: func(args ...string) (string, error) {
				switch args[0] {
				case "rev-parse":
					return "local-tip\n", nil
				case "for-each-ref":
					return "", errors.New("for-each-ref failed")
				default:
					return "", nil
				}
			},
		},
		{
			name: "isBehind error",
			run: func(args ...string) (string, error) {
				switch args[0] {
				case "rev-parse":
					return "local-tip\n", nil
				case "for-each-ref":
					return "refs/remotes/origin/main remote-tip\n", nil
				case "merge-base":
					return "", errors.New("merge-base failed")
				default:
					return "", nil
				}
			},
		},
		{
			name: "checkMerged error",
			run: func(args ...string) (string, error) {
				switch args[0] {
				case "rev-parse":
					return "local-tip\n", nil
				case "merge-base":
					return "", errors.New("merge-base failed")
				default:
					return "", nil
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := Merged(tt.run, "tip-sha", "main", "base-sha"); err == nil {
				t.Fatalf("Merged = nil error, want propagated error")
			}
		})
	}
}

func TestMergedAncestryLocal(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		prepare      func(t *testing.T, root, wt, base, tip string) string
		target       string
		tip          string
		want         MergedResult
		wantErr      bool
		forbidCherry bool
	}{
		{
			name: "merged into local branch",
			prepare: func(t *testing.T, root, wt, base, tip string) string {
				runGit(t, root, "merge", "-q", "--no-ff", "-m", "merge lane", "lane")
				return ""
			},
			target: "main",
			want:   MergedResult{Merged: true, Arm: "ancestry", TargetRef: "refs/heads/main"},
		},
		{
			name:   "unmerged",
			target: "main",
			want:   MergedResult{TargetRef: "refs/heads/main"},
		},
		{
			name:   "empty target",
			target: "",
			want:   MergedResult{TargetUnknown: true},
		},
		{
			name:   "deleted target",
			target: "does-not-exist",
			want:   MergedResult{TargetUnknown: true},
		},
		{
			name:    "unknown tip propagates isAncestor error",
			target:  "main",
			tip:     "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
			wantErr: true,
		},
		{
			name: "remote tracking only is target unknown and never runs cherry",
			prepare: func(t *testing.T, root, wt, base, tip string) string {
				pushLaneMergeToRemoteTracking(t, root, "feature")
				return ""
			},
			target:       "feature",
			want:         MergedResult{TargetUnknown: true},
			forbidCherry: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			root, base := initRepo(t)
			wt := addWorktree(t, root, "lane", base)
			tip := commitFile(t, wt, "lane.txt", "lane work\n", "lane commit")
			if tt.prepare != nil {
				if returned := tt.prepare(t, root, wt, base, tip); returned != "" {
					tip = returned
				}
			}
			run := makeGitRunner(t, root)
			testTip := tip
			if tt.tip != "" {
				testTip = tt.tip
			}
			var calls []string
			if tt.forbidCherry {
				run = loggingRunner(run, &calls)
				loose, err := Merged(run, tip, tt.target, base)
				if err != nil {
					t.Fatalf("Merged loose: %v", err)
				}
				if !loose.Merged || loose.TargetRef != "refs/remotes/origin/feature" {
					t.Fatalf("Merged loose = %+v, want merged via refs/remotes/origin/feature", loose)
				}
				calls = nil
			}
			result, err := MergedAncestryLocal(run, testTip, tt.target)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("MergedAncestryLocal = %+v, nil error, want error", result)
				}
				return
			}
			if err != nil {
				t.Fatalf("MergedAncestryLocal: %v", err)
			}
			if result != tt.want {
				t.Fatalf("MergedAncestryLocal = %+v, want %+v", result, tt.want)
			}
			if tt.forbidCherry {
				for _, call := range calls {
					if strings.HasPrefix(call, "cherry") {
						t.Fatalf("MergedAncestryLocal ran git cherry: %q", call)
					}
				}
			}
		})
	}
}
