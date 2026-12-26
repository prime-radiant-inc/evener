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

// loggingRunner wraps inner, appending each invocation's joined args to log,
// so a test can assert which git subcommands ran (e.g. that `git cherry`
// never executed).
func loggingRunner(inner GitRunner, log *[]string) GitRunner {
	return func(args ...string) (string, error) {
		*log = append(*log, strings.Join(args, " "))
		return inner(args...)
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
		wantFile  string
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
			wantFile:  "f.txt",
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
			wantFile:  "new.txt",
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
			if tt.wantFile != "" && !strings.Contains(offending[0], tt.wantFile) {
				t.Fatalf("expected offending line mentioning %s, got %v", tt.wantFile, offending)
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
		want    bool
		wantErr bool
		unborn  bool
	}{
		{
			name: "clean tree and tip equals base",
			prepare: func(t *testing.T, root, base string) {
				addWorktree(t, root, "lane", base)
			},
			path: func(root string) string { return filepath.Join(root, "lane") },
			want: true,
		},
		{
			name: "clean tree but tip moved",
			prepare: func(t *testing.T, root, base string) {
				wt := addWorktree(t, root, "lane", base)
				commitFile(t, wt, "lane.txt", "lane work\n", "lane commit")
			},
			path: func(root string) string { return filepath.Join(root, "lane") },
			want: false,
		},
		{
			name: "dirty tree but tip equals base",
			prepare: func(t *testing.T, root, base string) {
				wt := addWorktree(t, root, "lane", base)
				if err := os.WriteFile(filepath.Join(wt, "scratch.txt"), []byte("dirty\n"), 0o644); err != nil {
					t.Fatalf("write scratch.txt: %v", err)
				}
			},
			path: func(root string) string { return filepath.Join(root, "lane") },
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
			got, err := Unchanged(makeGitRunner(t, root), path, base)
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
				localMainSHA := strings.TrimSpace(runGit(t, root, "rev-parse", "refs/heads/main"))
				if localMainSHA != base {
					t.Fatalf("fixture setup: expected local main to stay at base %s, got %s", base, localMainSHA)
				}
				remoteMainSHA := strings.TrimSpace(runGit(t, root, "rev-parse", "refs/remotes/origin/main"))
				if remoteMainSHA == base {
					t.Fatalf("fixture setup: expected refs/remotes/origin/main to be ahead of base")
				}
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
