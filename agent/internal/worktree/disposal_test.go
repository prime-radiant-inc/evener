package worktree

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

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
