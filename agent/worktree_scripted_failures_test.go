package agent

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
)

// These tests cover porcelain-listing failure branches that are reached only
// after an earlier listing succeeded. A `git` shim cannot express that: the
// runner memoizes `worktree list --porcelain` (cachingWorktreeRunner), so
// "fail the Nth call" no longer maps onto "fail this particular read". They
// drive the branch through the scripted GitRunner seam instead, which names the
// read being failed rather than counting subprocesses.

// scriptedGitRunner installs a runner for s that delegates to real git except
// where script says otherwise. script receives the argv and returns
// (stdout, err, handled); handled=false falls through to real git.
//
// Delegating rather than faking everything keeps these tests honest: only the
// single command under test is synthetic, and the surrounding operation runs
// against the real repository exactly as before.
func scriptedGitRunner(s *Session, script func(args []string) (string, error, bool)) {
	s.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
		delegate := gitRunner(ctx, env)
		return func(args ...string) (string, error) {
			if out, err, handled := script(args); handled {
				return out, err
			}
			return delegate(args...)
		}
	}
}

// withWorktreeGitRunner installs a runner seam for s that chains any seam
// already installed and falls back to the production runner otherwise. It
// restores the prior seam when the test ends. intercept may observe or perturb
// a command; when it reports handled true its result is used and the command is
// not run again, otherwise the command runs normally.
func withWorktreeGitRunner(t *testing.T, s *Session, intercept func(ctx context.Context, inner worktree.GitRunner, args []string) (out string, err error, handled bool)) {
	t.Helper()
	base := s.cfg.testOnly.worktreeGitRunner
	t.Cleanup(func() { s.cfg.testOnly.worktreeGitRunner = base })
	s.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
		inner := gitRunner(ctx, env)
		if base != nil {
			inner = base(ctx, env)
		}
		return func(args ...string) (string, error) {
			if out, err, handled := intercept(ctx, inner, args); handled {
				return out, err
			}
			return inner(args...)
		}
	}
}

// withScriptedGitRunner installs script behind withWorktreeGitRunner.
func withScriptedGitRunner(t *testing.T, s *Session, script func(args []string) (string, error, bool)) {
	t.Helper()
	withWorktreeGitRunner(t, s, func(_ context.Context, _ worktree.GitRunner, args []string) (string, error, bool) {
		return script(args)
	})
}

// recordWorktreeGitCalls installs a runner seam that records each command's
// argv and passes the command through to real git. The returned function
// returns a copy of the calls recorded so far.
func recordWorktreeGitCalls(t *testing.T, s *Session) func() [][]string {
	t.Helper()
	var mu sync.Mutex
	var calls [][]string
	withWorktreeGitRunner(t, s, func(_ context.Context, _ worktree.GitRunner, args []string) (string, error, bool) {
		mu.Lock()
		calls = append(calls, slices.Clone(args))
		mu.Unlock()
		return "", nil, false
	})
	return func() [][]string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(calls)
	}
}

// requireNoGitCherryCalls checks that at least one git command was recorded
// and none of them was git cherry.
func requireNoGitCherryCalls(t *testing.T, calls [][]string) {
	t.Helper()
	if len(calls) == 0 {
		t.Fatal("no git calls recorded; the no-cherry assertion is vacuous")
	}
	for _, args := range calls {
		if len(args) > 0 && args[0] == "cherry" {
			t.Fatalf("git cherry must never run at close; recorded calls: %v", calls)
		}
	}
}

// requireNoGitBranchLowercaseDCalls checks that at least one git command was
// recorded and none was git branch -d.
func requireNoGitBranchLowercaseDCalls(t *testing.T, calls [][]string) {
	t.Helper()
	if len(calls) == 0 {
		t.Fatal("no git calls recorded; the branch-delete assertion is vacuous")
	}
	for _, args := range calls {
		if len(args) == 0 || args[0] != "branch" {
			continue
		}
		if slices.Contains(args[1:], "-d") {
			t.Fatalf("git branch -d must never run on this path; recorded calls: %v", calls)
		}
	}
}

// failNthPorcelainRead returns a script that fails the nth (1-based)
// `worktree list --porcelain` it sees and passes everything else through.
// Counting happens at the seam BELOW the cache, so n counts real reads — the
// reads the production code actually issues — not memo hits.
func failNthPorcelainRead(n int, stderr string) func(args []string) (string, error, bool) {
	seen := 0
	return func(args []string) (string, error, bool) {
		if !isWorktreePorcelainList(args) {
			return "", nil, false
		}
		seen++
		if seen == n {
			return "", &gitCmdError{code: 1, args: args, stderr: stderr}, true
		}
		return "", nil, false
	}
}

// pruneGitRegistry's own registry-hygiene listing failing.
//
// Sweep 3 only issues a fresh read when an earlier sweep changed the registry —
// the runner memoizes the listing otherwise — so this seeds a collectible lane
// for sweep 1 to remove. That removal invalidates the memo, sweep 3 re-reads,
// and this fails that read.
func TestWorktreeSweep_Sweep3_ListingFails(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	r.addManagedWorktreeFixture(t, "collectible-lane")
	scriptedGitRunner(r.s, failNthPorcelainRead(2, "forced sweep-3 listing failure"))

	_, err := r.sweepOp(t)
	if err == nil || !strings.Contains(err.Error(), "registry pass: listing worktrees") {
		t.Fatalf("prune with sweep 3's listing failing: err = %v, want the sweep-3 listing error", err)
	}
}

// The paired case, so the two prune listings stay distinguishable: sweep 1's
// initial scan failing reports the plain listing error, not sweep 3's.
func TestWorktreeSweep_InitialListingFails(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	scriptedGitRunner(r.s, failNthPorcelainRead(1, "forced initial listing failure"))

	_, err := r.sweepOp(t)
	if err == nil || !strings.Contains(err.Error(), "listing worktrees") {
		t.Fatalf("prune with the initial listing failing: err = %v, want the listing error", err)
	}
	if strings.Contains(err.Error(), "sweep 3") {
		t.Fatalf("initial-listing failure reported as sweep 3: %v", err)
	}
}

// The lock rule still applies on the happy path: a managed lane left unlocked by
// a clean close is re-locked with this session's marker on re-entry. This is the
// behavior the deleted branch sat next to, and it stays covered.
func TestResumeWorktreeReentry_ManagedUnlockedRelocksFromSharedListing(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	wtGit(t, r.mainRoot, "worktree", "unlock", path)

	meta := schema.SessionMeta{WorktreePath: path, WorktreeManaged: true, WorktreeRestoreRoot: r.mainRoot}
	r.s.resumeWorktreeReentry(meta)

	if got := r.s.currentEnv().WorkingDirectory(); got != path {
		t.Fatalf("currentEnv WorkingDirectory = %q, want the re-entered lane %q", got, path)
	}
	entry := r.porcelainEntry(t, path)
	want := worktree.FormatSessionMarker(r.s.id)
	if !entry.Locked || entry.LockReason != want {
		t.Fatalf("lock = (%v,%q), want locked with %q", entry.Locked, entry.LockReason, want)
	}
}

// failGitArgsFrom returns a scriptedGitRunner script that fails every
// invocation whose argv matches argv exactly, starting with the nth (1-based)
// such match, and passes everything else through to real git. Failing "from
// the nth" rather than "the nth only" is what a spent deadline looks like from
// the caller's side: once the budget is gone, every later read fails too.
func failGitArgsFrom(n int, argv ...string) func([]string) (string, error, bool) {
	seen := 0
	return func(args []string) (string, error, bool) {
		if !scriptedArgs(args, argv...) {
			return "", nil, false
		}
		seen++
		if seen < n {
			return "", nil, false
		}
		return "", &gitCmdError{code: 1, args: args, stderr: "forced read failure"}, true
	}
}

func statusArgv(lanePath string) []string {
	return []string{"-C", lanePath, "status", "--porcelain=v1", "--untracked-files=all"}
}

func revListArgv(lanePath, baseSHA string) []string {
	return []string{"-C", lanePath, "rev-list", "--count", baseSHA + "..HEAD"}
}
