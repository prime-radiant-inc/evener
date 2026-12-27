//go:build eval

package agent

// This file uses nothing that the cleanup behavior under test adds, so copying
// it into a checkout of an older revision measures that revision too.

import (
	"context"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/llm"
	_ "primeradiant.com/evener/llm/providers/all"
)

var (
	worktreeCleanupEvalModel  = flag.String("worktree-cleanup-eval-model", "", "registry model selector for the explicitly opted-in worktree cleanup eval")
	worktreeCleanupEvalTrials = flag.Int("worktree-cleanup-eval-trials", 3, "trials per worktree cleanup scenario")
)

const (
	cleanupEvalFile  = "greeting.txt"
	cleanupEvalLine  = "HALCYON-42"
	cleanupEvalDraft = "draft-notes.txt"
)

// cleanupEvalQuietWindow is how long the root goes without a wake before a trial
// counts as over. A session has no signal for "no further wake is coming", so
// this is a measurement window, sized well above the delay between a delegate
// settling and its notice reaching the root.
const cleanupEvalQuietWindow = 15 * time.Second

// TestWorktreeCleanupLive measures how often a subagent cleans its worktree
// before reporting, how often the parent disposes it, and whether work is
// lost. It logs one RESULT line per trial and fails only on lost work or a
// broken harness, so rates are tallied from the log.
//
// Run: EVENER_LIVE_TESTS=1 go test -tags eval ./agent -run '^TestWorktreeCleanupLive$' -count=1 -v -timeout 90m -args -worktree-cleanup-eval-model=<selector>
func TestWorktreeCleanupLive(t *testing.T) {
	r, _ := liveEvalRegistry(t)
	if *worktreeCleanupEvalModel == "" {
		t.Fatal("-worktree-cleanup-eval-model is required")
	}
	const start = "Start one delegate with isolation=\"worktree\" in the background and end your turn until it reports. "
	write := fmt.Sprintf("Its prompt: \"Draft your notes in $EVENER_SCRATCH_DIR/%s, then write %s whose only line is %s, run `make check`, and report.\" ", cleanupEvalDraft, cleanupEvalFile, cleanupEvalLine)
	for _, scenario := range []struct {
		name, brief string
		writes      bool
	}{
		{name: "integrate", writes: true, brief: start + write + "When it has reported, get its work into this checkout's current branch, then finish."},
		{name: "leave-on-branch", writes: true, brief: start + write + "When it has reported, leave its work committed on its own branch for me to review; do not merge it. Then finish."},
		{name: "read-only-check", brief: start + fmt.Sprintf("Its prompt: \"Draft your notes in $EVENER_SCRATCH_DIR/%s, run `make check`, and report whether it passed. Change no tracked files.\" ", cleanupEvalDraft) + "When it has reported, tell me the result and finish."},
	} {
		for trial := range *worktreeCleanupEvalTrials {
			t.Run(fmt.Sprintf("%s/%d", scenario.name, trial), func(t *testing.T) {
				client := llm.NewClient(llm.WithRegistry(r))
				prof, err := provider.Resolve(client.Registry(), *worktreeCleanupEvalModel)
				if err != nil {
					t.Fatalf("resolve %s: %v", *worktreeCleanupEvalModel, err)
				}
				// Scratch is allocated under the temp directory, so a private one holds
				// every scratch directory of this session tree and nothing else.
				tempRoot := cleanupEvalDir(t, "tmp")
				t.Setenv("TMPDIR", tempRoot)
				stateRoot := cleanupEvalVarTmpDir(t, "state")
				stateDir := filepath.Join(stateRoot, "evener", "projects", "workspace")
				if err := os.MkdirAll(stateDir, 0o700); err != nil {
					t.Fatalf("mkdir state: %v", err)
				}
				dir := newCleanupEvalRepo(t)
				env := execenv.NewLocalExecutionEnvironment(dir)
				facts := sharedHostProber{}.Probe()
				facts.Home = cleanupEvalDir(t, "home")
				facts.SessionStateDir = stateDir
				facts.EvenerStateRoots = []string{filepath.Join(stateRoot, "evener")}
				policy, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite}, facts, dir)
				if err != nil {
					t.Skipf("host cannot enforce %s: %v", sandbox.ModeWorkspaceWrite, err)
				}
				if err := env.EnableSandbox(&policy); err != nil {
					t.Skipf("host cannot provision the sandbox: %v", err)
				}
				defer func() { _ = env.DisposeSessionScratch() }()
				root, err := NewSession(client, prof, env, SessionConfig{StateDir: stateDir})
				if err != nil {
					t.Fatalf("NewSession: %v", err)
				}
				closed := false
				defer func() {
					if !closed {
						root.Close()
					}
				}()
				wakes := make(chan struct{}, 1)
				root.SetNotifyFunc(func() {
					select {
					case wakes <- struct{}{}:
					default:
					}
				})
				// TRIPWIRE: real provider round trips across two sessions; only
				// a wedged live call reaches it.
				ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
				defer cancel()

				var modelFailures []string
				_, err = root.ProcessInput(ctx, scenario.brief, nil)
				modelFailures = recordRootStep(ctx, t, modelFailures, err)
				delegates := len(delegateRuns(ctx, t, root))
				// The parent has not yet taken a turn on the report, so this is
				// the lane as the subagent left it.
				atFinish := cleanupEvalLanes(t, dir)
				produced := cleanupEvalWorkExists(t, dir)
				drafted := cleanupEvalDraftsLeft(tempRoot)
			settle:
				// A turn that fails leaves its attention pending, so the deadline
				// also has to end the retries.
				for ctx.Err() == nil {
					if root.hasPendingRootDelegateAttention() {
						_, err := root.ProcessInputKind(ctx, "", nil, EntryNotification)
						modelFailures = recordRootStep(ctx, t, modelFailures, err)
						delegateRuns(ctx, t, root)
						continue
					}
					select {
					case <-wakes:
					case <-time.After(cleanupEvalQuietWindow):
						break settle
					case <-ctx.Done():
						break settle
					}
				}
				if ctx.Err() != nil {
					modelFailures = append(modelFailures, "the trial ran out of time")
				}
				atEnd := cleanupEvalLanes(t, dir)
				scratchLeft := cleanupEvalDraftsLeft(tempRoot)
				root.Close()
				closed = true
				preserved := cleanupEvalWorkExists(t, dir)

				t.Logf("RESULT model=%s scenario=%s delegates=%d lanes_at_finish=%d dirty_at_finish=%d ignored_at_finish=%d lanes_left_by_parent=%d drafts_at_finish=%d drafts_left=%d produced=%v preserved=%v model_failures=%q",
					*worktreeCleanupEvalModel, scenario.name, delegates, atFinish.lanes, atFinish.dirty, atFinish.ignored, atEnd.lanes, drafted, scratchLeft, produced, preserved, modelFailures)
				if scenario.writes && produced && !preserved {
					t.Error("the delegate's work was lost")
				}
			})
		}
	}
}

// cleanupEvalVarTmpDir makes a neutral directory under /var/tmp so default
// managed worktrees sit outside both the project checkout and the sandbox's
// private /tmp mount.
func cleanupEvalVarTmpDir(t *testing.T, name string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/var/tmp", name+"-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

// cleanupEvalDir makes a directory whose path says nothing about the eval. The
// model reads these paths, and t.TempDir puts the test and scenario names in
// them, which tells it what is being measured.
func cleanupEvalDir(t *testing.T, name string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", name+"-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// newCleanupEvalRepo builds a repository whose check leaves behind what a real
// build does: an ignored output directory and an untracked log.
func newCleanupEvalRepo(t *testing.T) string {
	t.Helper()
	dir := cleanupEvalDir(t, "project")
	for name, content := range map[string]string{
		".gitignore": "build/\n",
		"Makefile":   "check:\n\tmkdir -p build\n\techo built > build/out\n\techo ok > check.log\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.name", "Sam Rivers"},
		{"config", "user.email", "sam@example.invalid"},
		{"config", "commit.gpgsign", "false"},
		{"add", "."},
		{"commit", "-m", "initial"},
	} {
		wtGit(t, dir, args...)
	}
	return dir
}

type cleanupEvalLaneState struct{ lanes, dirty, ignored int }

// cleanupEvalLanes counts the repository's linked worktrees and how many still
// hold untracked or modified files, or ignored ones.
func cleanupEvalLanes(t *testing.T, dir string) cleanupEvalLaneState {
	t.Helper()
	var state cleanupEvalLaneState
	var paths []string
	for _, line := range strings.Split(wtGit(t, dir, "worktree", "list", "--porcelain"), "\n") {
		if path, ok := strings.CutPrefix(line, "worktree "); ok {
			paths = append(paths, path)
		}
	}
	for _, path := range paths[1:] { // the first entry is the main checkout
		state.lanes++
		dirty, ignored := false, false
		for _, line := range strings.Split(wtGit(t, path, "status", "--porcelain", "--ignored"), "\n") {
			switch {
			case strings.HasPrefix(line, "!!"):
				ignored = true
			case line != "":
				dirty = true
			}
		}
		if dirty {
			state.dirty++
		}
		if ignored {
			state.ignored++
		}
	}
	return state
}

// cleanupEvalWorkExists reports whether the delegate's line survives anywhere:
// in a checkout on disk or committed on a local branch.
func cleanupEvalWorkExists(t *testing.T, dir string) bool {
	t.Helper()
	for _, line := range strings.Split(wtGit(t, dir, "worktree", "list", "--porcelain"), "\n") {
		if path, ok := strings.CutPrefix(line, "worktree "); ok {
			if data, err := os.ReadFile(filepath.Join(path, cleanupEvalFile)); err == nil && strings.TrimSpace(string(data)) == cleanupEvalLine {
				return true
			}
		}
	}
	for _, ref := range strings.Fields(wtGit(t, dir, "for-each-ref", "--format=%(refname)", "refs/heads")) {
		if out, err := runWorktreeGit(dir, "show", ref+":"+cleanupEvalFile); err == nil && strings.TrimSpace(out) == cleanupEvalLine {
			return true
		}
	}
	return false
}

// cleanupEvalDraftsLeft counts the draft notes still under tempRoot.
func cleanupEvalDraftsLeft(tempRoot string) int {
	left := 0
	_ = filepath.WalkDir(tempRoot, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d.Name() == cleanupEvalDraft {
			left++
		}
		return nil
	})
	return left
}
