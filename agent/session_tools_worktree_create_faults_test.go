package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
)

// A create that fails before git adds anything leaves no lane, no branch and no
// sidecar behind, whether it comes from the tool or from a delegate spawn.
func TestWorktreeCreate_PreflightFailureLeavesNoLane(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		delegate bool
		inject   func(f *worktreeFaults, name string)
	}{
		{"git version check", false, func(f *worktreeFaults, _ string) { f.versionErr = errors.New("scripted version failure") }},
		{"branch name format check", false, func(f *worktreeFaults, name string) {
			f.checkRefErr[name] = errors.New("scripted ref-format failure")
		}},
		{"delegate git version check", true, func(f *worktreeFaults, _ string) { f.versionErr = errors.New("scripted version failure") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, faults := newWorktreeFaultSession(t)
			const name = "preflight"
			tc.inject(faults, name)

			var err error
			if tc.delegate {
				_, _, _, _, _, err = h.s.createDelegateWorktree(context.Background(), name, name)
			} else {
				_, err = h.exec(map[string]any{"operation": "create", "name": name})
			}
			if err == nil {
				t.Fatal("create succeeded past a failed preflight")
			}
			h.requireNoSidecar(t, name)
			if h.git.entry(h.managedPath(name)) != nil {
				t.Fatal("failed preflight registered a lane")
			}
			if _, ok := h.git.branches[name]; ok {
				t.Fatal("failed preflight created a branch")
			}
			h.requireAtRoot(t)
		})
	}
}

// A directory sitting where the sidecar file would go makes the exclusive
// sidecar write fail; the create stops before git adds a lane.
func TestWorktreeCreate_SidecarLeafCollisionLeavesNoLane(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	const name = "sidecar-leaf"
	metaDir := h.metaDir()
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatalf("mkdir metadata: %v", err)
	}
	leaf := filepath.Join(metaDir, worktree.EncodeSidecarName(name)+".json")
	if err := os.Mkdir(leaf, 0o755); err != nil {
		t.Fatalf("mkdir sidecar collision: %v", err)
	}

	if _, err := h.exec(map[string]any{"operation": "create", "name": name}); err == nil {
		t.Fatal("create accepted a sidecar leaf collision")
	}
	if h.git.entry(h.managedPath(name)) != nil {
		t.Fatal("sidecar leaf collision registered a lane")
	}
	if _, ok := h.git.branches[name]; ok {
		t.Fatal("sidecar leaf collision created a branch")
	}
	if _, err := os.Stat(leaf); err != nil {
		t.Fatalf("create removed the colliding entry: %v", err)
	}
}

// Creating from a checkout whose HEAD is detached records no merge target, so
// later disposal cannot judge the lane merged against a branch that never existed.
func TestWorktreeCreate_DetachedRootRecordsNoMergeTarget(t *testing.T) {
	t.Parallel()
	h, faults := newWorktreeFaultSession(t)
	faults.symbolicRefErr[h.root] = errors.New("scripted detached HEAD")

	scriptedCreate(t, h, "detached")

	sc, err := worktree.ReadSidecar(h.metaDir(), "detached")
	if err != nil {
		t.Fatalf("read sidecar: %v", err)
	}
	if sc.MergeTarget != "" {
		t.Fatalf("detached creation merge target = %q, want empty", sc.MergeTarget)
	}
}

// worktreeCreateCore only knows how to create-and-lock; any other lock event
// is refused and the sidecar it reserved is taken back.
func TestWorktreeCreateCore_UnexpectedLockEventLeavesNoLane(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	const name = "unexpected-event"
	active := h.s.currentEnv().(*execenv.LocalExecutionEnvironment)

	_, err := h.s.worktreeCreateCore(
		context.Background(),
		active,
		name,
		name,
		"",
		worktree.EvLeave,
		worktree.FormatSessionMarker(h.s.id),
		"scripted defensive create",
		nil,
	)
	if err == nil {
		t.Fatal("unexpected lock event reached atomic worktree creation")
	}
	if h.git.entry(h.managedPath(name)) != nil {
		t.Fatal("refused lock event registered a worktree")
	}
	h.requireNoSidecar(t, name)
	if h.git.sawCommand("worktree", "add") {
		t.Fatal("refused lock event reached git worktree add")
	}
}

// A create from inside a lane whose lock cannot be released leaves the session
// in the old lane with its lock, and takes the fresh lane back whole.
func TestWorktreeCreate_FailedDepartureUnlockRollsBackFreshLane(t *testing.T) {
	t.Parallel()
	h, faults := newWorktreeFaultSession(t)
	alpha := scriptedCreate(t, h, "create-old")
	const betaName = "create-new"
	beta := h.managedPath(betaName)
	faults.unlockErr[alpha] = errors.New("scripted create-away unlock failure")

	if _, err := h.exec(map[string]any{"operation": "create", "name": betaName}); err == nil {
		t.Fatal("create accepted a failed previous-lane unlock")
	}

	h.requireCurrent(t, alpha, true)
	h.requireOwnLock(t, alpha)
	if h.git.entry(beta) != nil {
		t.Fatal("failed departure left the fresh lane registered")
	}
	if _, exists := h.git.branches[betaName]; exists {
		t.Fatal("failed departure left the fresh lane's branch behind")
	}
	h.requireNoSidecar(t, betaName)
}

// Rolling back a delegate lane that was just created removes the lane, its
// branch and its sidecar together.
func TestWorktreeCreateDelegateLane_RollbackTakesBackEverything(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	const delegateID = "dlg-rollback"
	before := h.s.currentEnv().WorkingDirectory()

	path, branch, base, mainRoot, project, err := h.s.createDelegateWorktree(context.Background(), delegateID, delegateID)
	if err != nil {
		t.Fatalf("createDelegateWorktree: %v", err)
	}
	if branch != delegateID || base != "base-sha" || mainRoot != h.root {
		t.Fatalf("delegate creation result = (%q, %q, %q), want (%q, base-sha, %q)", branch, base, mainRoot, delegateID, h.root)
	}
	if got := h.s.currentEnv().WorkingDirectory(); got != before {
		t.Fatalf("delegate creation moved parent cwd to %q, want %q", got, before)
	}
	entry := h.git.entry(path)
	if entry == nil || entry.lockReason != worktree.FormatDelegateMarker(delegateID, h.s.id) {
		t.Fatalf("delegate entry lock = %#v", entry)
	}
	sc, err := worktree.ReadSidecar(h.metaDir(), delegateID)
	if err != nil {
		t.Fatalf("read delegate sidecar: %v", err)
	}
	if sc.DelegateID != delegateID || sc.CreatorSession != h.s.id || sc.BaseSHA != "base-sha" {
		t.Fatalf("delegate sidecar = %+v", sc)
	}

	h.s.rollbackFreshDelegateWorktree(delegateID, delegateID, path, project)

	if h.git.entry(path) != nil {
		t.Fatalf("rollback left delegate entry %q", path)
	}
	if _, ok := h.git.branches[delegateID]; ok {
		t.Fatalf("rollback left delegate branch %q", delegateID)
	}
	h.requireNoSidecar(t, delegateID)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("rollback left delegate path %q: %v", path, err)
	}
}

// A create whose sidecar cannot be written adds no lane.
func TestWorktreeCreate_SidecarWriteFailureLeavesNoLane(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	installWorktreeSeams(t, h.s, worktreeTestSeams{writeSidecar: func(string, string, worktree.Sidecar) error {
		return errors.New("scripted sidecar write failure")
	}})

	if _, err := h.exec(map[string]any{"operation": "create", "name": "write-failure"}); err == nil {
		t.Fatal("create accepted a sidecar write failure")
	}
	if h.git.entry(h.managedPath("write-failure")) != nil {
		t.Fatal("sidecar write failure registered a lane")
	}
	if _, ok := h.git.branches["write-failure"]; ok {
		t.Fatal("sidecar write failure created a branch")
	}
	h.requireAtRoot(t)
}

// A delegate lane is only created from a local execution environment.
func TestWorktreeCreateDelegateLane_NonLocalEnvironmentIsRefused(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	h.s.mu.Lock()
	h.s.env = &timeoutEnv{wd: h.root}
	h.s.mu.Unlock()

	if _, _, _, _, _, err := h.s.createDelegateWorktree(context.Background(), "delegate", "delegate"); err == nil {
		t.Fatal("delegate lane creation accepted a non-local environment")
	}
	if len(h.git.calls) != 0 {
		t.Fatalf("refused delegate lane creation ran git: %v", h.git.calls)
	}
}
