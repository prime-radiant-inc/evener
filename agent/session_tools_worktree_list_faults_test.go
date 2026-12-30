package agent

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
)

// List is best effort per lane: unreadable metadata fields and a lane whose
// directory has vanished never drop lanes from the result.
func TestWorktreeList_UnreadableFieldsDoNotDropLanes(t *testing.T) {
	t.Parallel()
	h, faults := newWorktreeFaultSession(t)
	h.createExitedLane(t, "healthy")
	dirtyPath := h.createExitedLane(t, "list-dirty")
	faults.dirty[dirtyPath] = "?? list-dirty.txt\n"
	faults.ahead[dirtyPath] = "not-an-int\n"
	if err := worktree.UpdateSidecar(h.metaDir(), "list-dirty", func(sc *worktree.Sidecar) { sc.CreatedAt = "invalid-time" }); err != nil {
		t.Fatalf("rewrite sidecar: %v", err)
	}
	missingPath := h.createExitedLane(t, "missing-dir")
	if err := os.RemoveAll(missingPath); err != nil {
		t.Fatalf("remove lane directory: %v", err)
	}

	out, err := h.exec(map[string]any{"operation": "list"})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	entries := worktreeFaultEntries(t, out, "entries")
	for _, name := range []string{"healthy", "list-dirty", "missing-dir"} {
		if !worktreeFaultEntryHas(entries, name, "") {
			t.Fatalf("list omitted %q: %#v", name, entries)
		}
	}
}

func TestWorktreeList_NotInGitRepo(t *testing.T) {
	t.Parallel()
	s := newSession(t, withDir(t.TempDir()))
	if st := s.worktreeStateSnapshot(); st.err != nil || st.env == nil || st.mainRepoRoot != "" {
		t.Fatalf("expected a local directory outside a repository: root=%q err=%v", st.mainRepoRoot, st.err)
	}
	scriptedGitRunner(s, func(args []string) (string, error, bool) {
		t.Fatalf("list ran git outside a repository: %v", args)
		return "", nil, false
	})
	if _, err := s.worktreeList(t.Context()); err == nil {
		t.Fatal("list accepted a directory outside a repository")
	}
}

// TestWorktreeList_ListWorktreesErrorsWhenGitUnavailable covers step 1's
// own `git worktree list --porcelain` error branch.
func TestWorktreeList_ListWorktreesErrorsWhenGitUnavailable(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	scriptedGitRunner(r.s, func(args []string) (string, error, bool) {
		return "", errWorktreeGitUnavailable, scriptedArgs(args, "worktree", "list", "--porcelain")
	})

	_, err := r.listOp(t)
	if !errors.Is(err, errWorktreeGitUnavailable) {
		t.Fatalf("list lost the worktree enumeration failure: %v", err)
	}
}

// TestWorktreeList_GitUnavailableLifecycleOpsErrorClearly stays on REAL git:
// its subject is the absence of a git binary — ResolveMainRepoRoot's structural
// walk succeeding over a real repo with PATH emptied, and a lifecycle op failing
// through a real absent subprocess. A scripted runner would answer every command
// and there would be no missing binary to prove anything about.
func TestWorktreeList_GitUnavailableLifecycleOpsErrorClearly(t *testing.T) {
	r := newWorktreeRepo(t)
	r.createExitedLane(t)

	// Hide git entirely.
	t.Setenv("PATH", t.TempDir())
	if _, lookErr := exec.LookPath("git"); lookErr == nil {
		t.Skip("git still resolvable after PATH override; cannot prove the no-git path")
	}

	// ResolveMainRepoRoot's structural walk needs no git binary at all (the
	// execenv-level guarantee is proven directly in
	// agent/execenv/gitpath_mainroot_test.go's
	// TestResolveMainRepoRoot_StructuralWithoutGit; this corroborates it at
	// the manage_worktree call site, over the main checkout root itself).
	got := execenv.ResolveMainRepoRoot(r.s.currentEnv().(*execenv.LocalExecutionEnvironment), r.mainRoot)
	if got != r.canonicalMain(t) {
		t.Fatalf("ResolveMainRepoRoot without git = %q, want %q (main root, resolved structurally)", got, r.canonicalMain(t))
	}

	// A lifecycle operation (list) needs an actual git subprocess and must
	// fail cleanly (a non-nil error, not a panic and not a silent empty
	// success) when it is unavailable.
	_, err := r.listOp(t)
	var exit interface{ ExitCode() int }
	if !errors.As(errors.Unwrap(err), &exit) || exit.ExitCode() != 127 {
		t.Fatalf("list did not wrap the missing git executable failure: %v", err)
	}
}

func (r *wtRepo) listedLaneSummary(t *testing.T, name string) (map[string]any, string) {
	t.Helper()
	out, err := r.listOp(t)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	msg, _ := out["message"].(string)
	if !strings.Contains(msg, name) {
		t.Fatalf("summary omitted lane %q: %s", name, msg)
	}
	return findEntry(t, listEntries(t, out), name), msg
}

// TestWorktreeList_UnreadableStateReportsUnknownNotClean covers the direction a
// failed git read must fall in. list's dirty/ahead reads are best-effort, and
// their zero values ("clean", "0 ahead") are exactly the answer a model reads
// as "this lane holds nothing; abandoning it is safe". A read that failed must
// therefore be reported as unknown, both in the structured entry and in the
// summary message a model may read on its own.
func TestWorktreeList_UnreadableStateReportsUnknownNotClean(t *testing.T) {
	t.Run("status unreadable", func(t *testing.T) {
		t.Parallel()
		r := newWorktreeRepo(t)
		lane := r.addManagedWorktreeFixture(t, "status-unreadable")
		_, clean := r.listedLaneSummary(t, "status-unreadable")
		scriptedGitRunner(r.s, failGitArgsFrom(1, statusArgv(lane)...))

		e, msg := r.listedLaneSummary(t, "status-unreadable")
		if e["dirty_unknown"] != true {
			t.Errorf("dirty_unknown = %v, want true when the status read failed", e["dirty_unknown"])
		}
		if msg == clean {
			t.Errorf("summary must not present an unreadable tree as clean; got: %s", msg)
		}
	})

	t.Run("ahead count unreadable", func(t *testing.T) {
		t.Parallel()
		r := newWorktreeRepo(t)
		lane := r.addManagedWorktreeFixture(t, "ahead-unreadable")
		commitInWorktree(t, lane, "a.txt", "a\n", "advance ahead-unreadable")
		_, one := r.listedLaneSummary(t, "ahead-unreadable")
		// Keep the merge state fixed while changing only the count probe.
		argv := revListArgv(lane, r.head)
		scriptedGitRunner(r.s, func(args []string) (string, error, bool) {
			return "0\n", nil, scriptedArgs(args, argv...)
		})
		_, zero := r.listedLaneSummary(t, "ahead-unreadable")
		scriptedGitRunner(r.s, failGitArgsFrom(1, argv...))

		e, msg := r.listedLaneSummary(t, "ahead-unreadable")
		if e["ahead_unknown"] != true {
			t.Errorf("ahead_unknown = %v, want true when the rev-list read failed", e["ahead_unknown"])
		}
		if zero == one {
			t.Errorf("summary did not distinguish the readable counts: %s", one)
		}
		if msg == zero || msg == one {
			t.Errorf("summary reported an unreadable ahead count as a known count: %s", msg)
		}
	})

	// The readable case must stay unflagged, so the unknown flags cannot be
	// satisfied by setting them unconditionally.
	t.Run("readable state is not unknown", func(t *testing.T) {
		t.Parallel()
		r := newWorktreeRepo(t)
		r.addManagedWorktreeFixture(t, "readable")

		e, _ := r.listedLaneSummary(t, "readable")
		if e["dirty_unknown"] != false || e["ahead_unknown"] != false {
			t.Errorf("readable lane flagged unknown: dirty_unknown=%v ahead_unknown=%v", e["dirty_unknown"], e["ahead_unknown"])
		}
	})
}
