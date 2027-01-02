//go:build linux

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// Under bubblewrap a session's commands see the worktree registry read-only,
// while evener's own worktree operations edit it through the control policy.

// shellIn reports whether script exited 0 in env.

func shellIn(t *testing.T, env execenv.ExecutionEnvironment, script string) bool {
	t.Helper()
	res, err := env.ExecCommand(context.Background(), script, 30_000, "", nil)
	t.Logf("%q: exit %d %v\n%s%s", script, res.ExitCode, err, res.Stdout, res.Stderr)
	return err == nil && res.ExitCode == 0
}

func (r *wtRepo) requireLock(t *testing.T, path string, want bool) {
	t.Helper()
	if registered, locked, reason := r.laneLocked(t, path); !registered || locked != want {
		t.Errorf("registered %v, locked %v (%q); want locked %v", registered, locked, reason, want)
	}
}

const commitInLane = "echo change > lane-file && git add lane-file && git commit -qm change"

func TestSandboxedSessionManagesWorktrees(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	r, _ := newSandboxedWorktreeRepo(t)
	main := r.s.currentEnv()
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	lane := res["path"].(string)
	r.requireLock(t, lane, true)
	if !shellIn(t, r.s.currentEnv(), commitInLane) {
		t.Error("a command could not commit in the worktree the session created")
	}
	if shellIn(t, main, "git -C '"+lane+"' commit -q --allow-empty -m other") {
		t.Error("a command in the main checkout committed in another worktree")
	}
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit: %v", err)
	}
	r.requireLock(t, lane, false)
	if _, err := r.switchOp(t, map[string]any{"name": "lane"}); err != nil {
		t.Fatalf("switch: %v", err)
	}
	r.requireLock(t, lane, true)
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit after switch: %v", err)
	}
	stray := r.addUnmanagedWorktreeAt(t, filepath.Join(filepath.Dir(lane), "stray"), "stray")
	if _, err := r.adoptOp(t, map[string]any{"path": stray}); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	out, err := r.listOp(t)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if entries, ok := out["entries"].([]map[string]any); !ok || len(entries) != 2 {
		t.Errorf("list = %v, want both worktrees", out)
	}
}

// Every step works in both writable modes, from the main checkout and from a
// linked worktree, and a removed worktree leaves nothing in git's registry.
func TestSandboxedWorktreeLifecycle(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	ctx := context.Background()
	for _, mode := range []sandbox.Mode{sandbox.ModeWorkspaceWrite, sandbox.ModeRestricted} {
		for _, linked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s linked=%v", mode, linked), func(t *testing.T) {
				t.Parallel()
				r, beyond := newSandboxedWorktreeRepo(t)
				base := r.addUnmanagedWorktreeAt(t, filepath.Join(beyond, "base"), "base")
				env := r.sandboxed(t, mode, r.mainRoot)
				creator := env
				if linked {
					env = r.sandboxed(t, mode, base)
					// Restricted git at the main checkout cannot read the linked
					// worktree a new one would start from.
					if mode != sandbox.ModeRestricted {
						creator = env
					}
				}
				create := func(name string) string {
					t.Helper()
					r.setEnv(creator)
					defer r.setEnv(env)
					return r.createAndLeave(t, name)
				}
				// The session switches to the lane, commits there and leaves.
				commit := func(name string) {
					t.Helper()
					if _, err := r.s.worktreeRuntime().SwitchByName(ctx, name); err != nil {
						t.Fatalf("switch to %s: %v", name, err)
					}
					if !shellIn(t, r.s.currentEnv(), commitInLane) {
						t.Errorf("a command could not commit in %s", name)
					}
					if _, err := r.s.worktreeRuntime().ExitOp(ctx, r.s.recordLandedWorktree); err != nil {
						t.Fatalf("exit %s: %v", name, err)
					}
				}

				outside := create("outside")
				commit("outside")
				r.s.cfg.WorktreeDir = filepath.Join(".evener", "worktrees")
				for _, keepBranch := range []bool{false, true} {
					name := fmt.Sprintf("removed-%v", keepBranch)
					create(name)
					commit(name)
					if _, err := r.s.worktreeRemove(ctx, name, true, false, !keepBranch); err != nil {
						t.Errorf("remove, keeping the branch %v: %v", keepBranch, err)
					}
					r.setEnv(creator)
					id, lane, _ := r.seedStableIsolationLane(t)
					r.setEnv(env)
					child := env.WithWorkingDirectory(lane)
					if !shellIn(t, child, commitInLane) {
						t.Error("the delegate could not commit in its worktree")
					}
					_ = child.DisposeSessionScratch()
					if _, err := r.s.worktreeDispose(ctx, id, worktree.DisposeOptions{Force: !keepBranch, KeepBranch: keepBranch}); err != nil {
						t.Errorf("dispose, keeping the branch %v: %v", keepBranch, err)
					}
					for _, branch := range []string{name, id} {
						if got := r.branchExists(t, branch); got != keepBranch {
							t.Errorf("branch %s exists = %v, want %v", branch, got, keepBranch)
						}
					}
				}

				kept := []string{base, outside}
				for _, path := range kept {
					if err := os.WriteFile(filepath.Join(path, "kept"), nil, 0o644); err != nil {
						t.Fatal(err)
					}
				}
				r.assertOnlyRegistered(t, kept)
			})
		}
	}
}

func TestSandboxedDelegateCommitsInItsWorktreeAndTheParentMerges(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	r, _ := newSandboxedWorktreeRepo(t)
	id, lane, _ := r.seedStableIsolationLane(t)
	r.requireLock(t, lane, true)
	parent := r.s.currentEnv().(*execenv.LocalExecutionEnvironment)
	child := parent.WithWorkingDirectory(lane)
	t.Cleanup(func() { _ = child.DisposeSessionScratch() })
	if !shellIn(t, child, commitInLane) {
		t.Fatal("the delegate could not commit in its worktree")
	}
	if !shellIn(t, parent, "git merge -q "+id+" && test -f lane-file") {
		t.Error("the parent could not merge the delegate's branch")
	}
	if _, err := r.unlockThroughTool(t, id); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	r.requireLock(t, lane, false)
}

func TestSandboxedSessionReleasesAndRetakesDelegateWorktrees(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	for name, release := range map[string]func(r *wtRepo, id, lane string){
		"close": func(r *wtRepo, _, _ string) { r.s.disposeDelegateLanesAtClose(context.Background()) },
		"close out of time": func(r *wtRepo, id, lane string) {
			local := r.s.currentEnv().(*execenv.LocalExecutionEnvironment)
			r.s.touchUnlockLaneTail(local, isolationLane{delegateID: id, path: lane})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, _ := newSandboxedWorktreeRepo(t)
			id, lane, _ := r.seedStableIsolationLane(t)
			commitStableLaneChange(t, lane) // a changed lane is kept, and unlocked
			r.requireLock(t, lane, true)
			release(r, id, lane)
			r.requireLock(t, lane, false)
			r.s.resumeReLockOwnLanes()
			r.requireLock(t, lane, true)
		})
	}
}

func TestSandboxedSessionRetakesItsWorktreeWhenItStartsAgain(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	r, _ := newSandboxedWorktreeRepo(t)
	lane := r.addManagedWorktreeFixture(t, "lane")
	r.requireLock(t, lane, false)
	if err := r.s.resumeWorktreeReentry(schema.SessionMeta{
		ID: r.s.id, WorktreePath: lane, WorktreeManaged: true, WorktreeRestoreRoot: r.mainRoot,
	}); err != nil {
		t.Fatalf("re-entry: %v", err)
	}
	r.requireLock(t, lane, true)

	r = newWorktreeRepo(t)
	lane = r.addManagedWorktreeFixture(t, "lane")
	r.setEnv(r.sandboxed(t, sandbox.ModeWorkspaceWrite, lane))
	r.s.applyInitInsideWorktreeLock()
	r.requireLock(t, lane, true)
}

// Git deletes a worktree's checkout before its registry entry, so a removal
// tried in a sandboxed command leaves the entry, which evener's prune clears from
// a sandboxed session or any other.
func TestSweepClearsWhatASandboxedWorktreeRemovalLeft(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	for _, sandboxed := range []bool{true, false} {
		t.Run(fmt.Sprintf("sandboxed=%v", sandboxed), func(t *testing.T) {
			t.Parallel()
			r, _ := newSandboxedWorktreeRepo(t)
			r.s.cfg.WorktreeDir = filepath.Join(".evener", "worktrees")
			lane := r.createAndLeave(t, "lane")
			if shellIn(t, r.s.currentEnv(), "git worktree remove '"+lane+"'") {
				t.Fatal("a sandboxed command removed a registry entry")
			}
			if registered, _, _ := r.laneLocked(t, lane); !registered || r.lanePresent(lane) {
				t.Fatalf("registered %v, present %v; want the checkout gone and the entry left", registered, r.lanePresent(lane))
			}
			if !sandboxed {
				r.setEnv(execenv.NewLocalExecutionEnvironment(r.mainRoot))
			}
			if _, err := r.sweepOp(t); err != nil {
				t.Fatalf("prune: %v", err)
			}
			if _, err := os.Lstat(filepath.Join(r.mainRoot, ".git", "worktrees", "lane")); !os.IsNotExist(err) {
				t.Errorf("prune left the registry entry: %v", err)
			}
		})
	}
}

// Regressions for the owner-liveness verdict's rendezvous arm (issue #5471's
// reporting PR). Linux-only: the daemon identity check reads the process
// start time from /proc (procgroup.ProcessStartTime), and the tests pin verdicts that
// depend on establishing or refuting that identity.
//
//   - An independently resumed coordinator (serve --resume of a
//     subagent that kept its lineage) has its own rendezvous entry while its
//     original root's livelock sits free; the entry must be attributed to
//     the tree by resolving its session identity to the same root, or the
//     coordinator's nested lanes read dead-looking.
//   - A crashed daemon's stale rendezvous entry can be worn by a
//     pid an unrelated process reused; signal-0 liveness alone must not read
//     that as owner-live. A refuted identity is residue (not live evidence);
//     an identity that cannot be established is doubt (owner-unverifiable).

// seedSubagentSession writes a subagent session meta whose parent chain leads
// to parent: the shape a coordinator resumed on its own id retains.
func seedSubagentSession(t *testing.T, stateDir, sid, parent string) {
	t.Helper()
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
		ID: sid, IsSubagent: true, ParentSessionID: parent,
	}); err != nil {
		t.Fatalf("seed coordinator meta: %v", err)
	}
}

// seedRendezvousEntry writes one daemon entry naming sid under the session's
// rendezvous seam, with the daemon registration time a real entry carries.
func seedRendezvousEntry(t *testing.T, dir, sid string, pid int, startedAt time.Time) {
	t.Helper()
	entry, err := json.Marshal(map[string]any{
		"pid":        pid,
		"session_id": sid,
		"started_at": startedAt.UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatalf("marshal rendezvous entry: %v", err)
	}
	// List only reads files named <pid>.json — the file name carries the
	// entry's process identity.
	if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(pid)+".json"), entry, 0o644); err != nil {
		t.Fatalf("seed rendezvous entry: %v", err)
	}
}

// TestWorktreeSweepReportsLiveOwnerViaIndependentlyResumedCoordinator:
// the lane's delegate marker names a coordinator whose original
// root's process is gone — its livelock file is present-but-free — but the
// coordinator was resumed on its own id and registered a rendezvous entry.
// The entry must be attributed to the tree by its session identity's root,
// not by string-matching the walked root, or this live owner's lane reads
// dead-looking. The lane is still not collected.
func TestWorktreeSweepReportsLiveOwnerViaIndependentlyResumedCoordinator(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	dir := hermeticRendezvous(t, r)
	root := identifier.MustNewSessionID()
	coordinator := identifier.MustNewSessionID()
	seedOwnerRootSession(t, r.stateDir, root)
	seedSubagentSession(t, r.stateDir, coordinator, root)
	// The original root's process is gone: present-but-free livelock.
	if err := os.WriteFile(schema.SessionLivelockPath(r.stateDir, root), nil, 0o600); err != nil {
		t.Fatalf("seed free livelock: %v", err)
	}
	// The resumed coordinator's own daemon entry: this test process is the
	// live daemon, registered now (after it started).
	seedRendezvousEntry(t, dir, coordinator, os.Getpid(), time.Now().UTC())

	marker := worktree.FormatDelegateMarker("dlg_reportcoord01", coordinator)
	path := lockLaneWithDelegateMarker(t, r, "coordinator-lane", "dlg_reportcoord01", coordinator)
	requireLaneReportedSkippedAndKept(t, r, "coordinator-lane", path, "locked ("+marker+"); owner-live")
}

// TestWorktreeSweepRefutesReusedPidRendezvousEntry: the entry's
// pid is alive — but it began long after the entry's daemon registered, so
// the pid was reused by an unrelated process and the entry is a dead daemon's
// residue. Signal-0 liveness alone would read owner-live and hide this
// abandoned lane behind the recipe; the identity check refutes it and the
// free livelock reports the tree dead-looking. Still not collected.
func TestWorktreeSweepRefutesReusedPidRendezvousEntry(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	dir := hermeticRendezvous(t, r)
	root := identifier.MustNewSessionID()
	seedOwnerRootSession(t, r.stateDir, root)
	if err := os.WriteFile(schema.SessionLivelockPath(r.stateDir, root), nil, 0o600); err != nil {
		t.Fatalf("seed free livelock: %v", err)
	}
	// A stale entry: registered an hour ago by a daemon that has since died,
	// whose pid this test process now happens to reuse.
	seedRendezvousEntry(t, dir, root, os.Getpid(), time.Now().UTC().Add(-time.Hour))

	marker := worktree.FormatDelegateMarker("dlg_reportreuse01", root)
	path := lockLaneWithDelegateMarker(t, r, "reused-pid-lane", "dlg_reportreuse01", root)
	requireLaneReportedSkippedAndKept(t, r, "reused-pid-lane", path, "locked ("+marker+"); owner-dead-looking")
}

// TestWorktreeSweepUnverifiableWhenDaemonIdentityCannotBeEstablished:
// the entry carries no registration time, so whether its pid
// still names the daemon that wrote it cannot be established. The verdict is
// doubt — owner-unverifiable — even though the pid is alive and the root's
// livelock sits free; an unverifiable entry must never license a
// dead-looking report. Still not collected.
func TestWorktreeSweepUnverifiableWhenDaemonIdentityCannotBeEstablished(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	dir := hermeticRendezvous(t, r)
	root := identifier.MustNewSessionID()
	seedOwnerRootSession(t, r.stateDir, root)
	if err := os.WriteFile(schema.SessionLivelockPath(r.stateDir, root), nil, 0o600); err != nil {
		t.Fatalf("seed free livelock: %v", err)
	}
	// An entry with no started_at: the identity comparison has nothing to
	// verify against.
	seedRendezvousEntry(t, dir, root, os.Getpid(), time.Time{})

	marker := worktree.FormatDelegateMarker("dlg_reportunest01", root)
	path := lockLaneWithDelegateMarker(t, r, "unestablishable-lane", "dlg_reportunest01", root)
	requireLaneReportedSkippedAndKept(t, r, "unestablishable-lane", path, "locked ("+marker+"); owner-unverifiable")
}

// TestWorktreeSweepReportsLiveOwnerViaRendezvous: the
// rendezvous arm for a root that carries no livelock at all — a live
// rendezvous pid is the evidence that still proves it alive, now verified as
// the daemon that wrote the entry. The lane is still not collected.
func TestWorktreeSweepReportsLiveOwnerViaRendezvous(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	dir := hermeticRendezvous(t, r)
	owner := identifier.MustNewSessionID()
	seedOwnerRootSession(t, r.stateDir, owner)
	seedRendezvousEntry(t, dir, owner, os.Getpid(), time.Now().UTC())

	marker := worktree.FormatDelegateMarker("dlg_reportrendez01", owner)
	path := lockLaneWithDelegateMarker(t, r, "rendezvous-owner-lane", "dlg_reportrendez01", owner)
	requireLaneReportedSkippedAndKept(t, r, "rendezvous-owner-lane", path, "locked ("+marker+"); owner-live")
}

// TestWorktreeSweep_OrphanArmWithholdsReleaseForRendezvousLiveOwner: the same
// no-livelock owner under the inactivity arm's own gate. A daemon from before
// livelock support never writes a livelock, and a resumed process that finds
// the flock held runs without one — for both, the verified rendezvous entry
// is the live-process witness. An owner the liveness oracle proves live
// withholds the stale-evidence release, or the arm collects a live tree's
// clean checkout mid-work: the reporting verdict and the release decision
// must not disagree.
func TestWorktreeSweep_OrphanArmWithholdsReleaseForRendezvousLiveOwner(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	dir := hermeticRendezvous(t, r)
	parentSID := identifier.MustNewSessionID()
	const dlg = "dlg_034rendezvous0000"
	seedOwnerRootSession(t, r.stateDir, parentSID)
	lane := r.delegateLane(t, "orphan-rendezvous-live", dlg, parentSID)
	seedOrphanParent(t, r, parentSID, dlg, "", time.Now().Add(-30*24*time.Hour))
	// No livelock file at all — the shape of a daemon from before livelock
	// support — and this test process is the live daemon the tree's
	// rendezvous entry names, verified by its start time.
	seedRendezvousEntry(t, dir, parentSID, os.Getpid(), time.Now().UTC())

	out, err := r.sweepOrphanedOp(t, 7)
	if err != nil {
		t.Fatalf("prune with a rendezvous-live owner: %v", err)
	}
	if findSweepEntry(t, sweepEntries(t, out, "removed"), "orphan-rendezvous-live") != nil {
		t.Fatalf("a rendezvous-proven live owner's lane was collected on stale-evidence inactivity: %+v", out)
	}
	if e := findSweepEntry(t, sweepEntries(t, out, "unlocked"), "orphan-rendezvous-live"); e != nil {
		t.Fatalf("a rendezvous-proven live owner's lane was reported unlocked: %+v", e)
	}
	if _, locked, reason := r.laneLocked(t, lane); !locked {
		t.Errorf("a rendezvous-proven live owner's lane was released: %q", reason)
	}
}

// TestWorktreeSweep_OrphanArmWithholdsReleaseForRendezvousDoubt: doubt of the
// live kind withholds too. An attributed rendezvous entry whose pid is alive
// but whose daemon identity cannot be established — no registration time
// recorded, or no start-time reader on the platform, darwin among them — is
// the only witness a pre-livelock daemon may have. Uncertainty about whether
// that pid is the tree's live daemon is not permission to reclaim: the
// inactivity release is withheld until the doubt resolves, and the reporting
// verdict for the same tree still says owner-unverifiable.
func TestWorktreeSweep_OrphanArmWithholdsReleaseForRendezvousDoubt(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	dir := hermeticRendezvous(t, r)
	parentSID := identifier.MustNewSessionID()
	const dlg = "dlg_034rendezvous0001"
	seedOwnerRootSession(t, r.stateDir, parentSID)
	lane := r.delegateLane(t, "orphan-rendezvous-doubt", dlg, parentSID)
	seedOrphanParent(t, r, parentSID, dlg, "", time.Now().Add(-30*24*time.Hour))
	// No livelock, and the tree's one witness is a live pid this test process
	// owns — attributed to the tree, but registered with no start time, so
	// whether it still names the daemon that wrote the entry cannot be
	// established.
	seedRendezvousEntry(t, dir, parentSID, os.Getpid(), time.Time{})

	out, err := r.sweepOrphanedOp(t, 7)
	if err != nil {
		t.Fatalf("prune with a rendezvous doubt owner: %v", err)
	}
	if findSweepEntry(t, sweepEntries(t, out, "removed"), "orphan-rendezvous-doubt") != nil {
		t.Fatalf("a lane whose only witness is unresolved doubt of a live daemon was collected on stale-evidence inactivity: %+v", out)
	}
	if e := findSweepEntry(t, sweepEntries(t, out, "unlocked"), "orphan-rendezvous-doubt"); e != nil {
		t.Fatalf("a lane whose only witness is unresolved doubt of a live daemon was reported unlocked: %+v", e)
	}
	if _, locked, reason := r.laneLocked(t, lane); !locked {
		t.Errorf("a lane whose only witness is unresolved doubt of a live daemon was released: %q", reason)
	}
}

// TestWorktreeSweepHeldLivelockOutranksUnestablishableEntry: conclusive live
// evidence takes precedence over doubt. The
// tree's root process holds its livelock, and an attributed rendezvous entry
// whose daemon identity cannot be established (no registration time) is only
// doubt — it must not turn the verdict owner-unverifiable when the livelock
// is held. The lane is still not collected.
func TestWorktreeSweepHeldLivelockOutranksUnestablishableEntry(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	dir := hermeticRendezvous(t, r)
	root := identifier.MustNewSessionID()
	seedOwnerRootSession(t, r.stateDir, root)
	release, applied, err := schema.AcquireSessionLivelock(r.stateDir, root)
	if err != nil || !applied || release == nil {
		t.Fatalf("hold root livelock: applied=%t err=%v", applied, err)
	}
	defer release()
	// An attributed entry whose identity cannot be established: a live pid
	// with no registration time.
	seedRendezvousEntry(t, dir, root, os.Getpid(), time.Time{})

	marker := worktree.FormatDelegateMarker("dlg_reportunestheld01", root)
	path := lockLaneWithDelegateMarker(t, r, "unestablishable-held-lane", "dlg_reportunestheld01", root)
	requireLaneReportedSkippedAndKept(t, r, "unestablishable-held-lane", path, "locked ("+marker+"); owner-live")
}

// TestWorktreeSweepGonePidEntryDoesNotBlockDeadLooking: a demonstrably gone
// pid is residue, not doubt. A stale
// rendezvous entry whose daemon's process is gone (here a short-lived child
// that already exited and was reaped) must be discarded, not treated as an
// unavailable start time that defers the verdict — the free livelock's
// dead-looking report is exactly what recovery needs here. The lane is still
// not collected.
func TestWorktreeSweepGonePidEntryDoesNotBlockDeadLooking(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	dir := hermeticRendezvous(t, r)
	root := identifier.MustNewSessionID()
	seedOwnerRootSession(t, r.stateDir, root)
	if err := os.WriteFile(schema.SessionLivelockPath(r.stateDir, root), nil, 0o600); err != nil {
		t.Fatalf("seed free livelock: %v", err)
	}
	// The dead daemon: a child that already exited and was reaped, so its
	// pid is demonstrably gone.
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatalf("run the short-lived daemon child: %v", err)
	}
	seedRendezvousEntry(t, dir, root, gone.Process.Pid, time.Now().UTC())

	marker := worktree.FormatDelegateMarker("dlg_reportgonepid01", root)
	path := lockLaneWithDelegateMarker(t, r, "gone-pid-lane", "dlg_reportgonepid01", root)
	requireLaneReportedSkippedAndKept(t, r, "gone-pid-lane", path, "locked ("+marker+"); owner-dead-looking")
}

// TestWorktreeSweepHonorsConfiguredRendezvousRunDir: the
// probe must read the rendezvous directory the hosting daemon actually
// registers in — serve's effective run dir, carried by the session config —
// not the platform default. A daemon run with a non-default --run-dir has
// its verifiable live entry there, and an older daemon's root (one that
// predates livelocks, so no livelock file exists) is found live through it.
// The lane is still not collected.
func TestWorktreeSweepHonorsConfiguredRendezvousRunDir(t *testing.T) {
	t.Parallel()
	runDir := t.TempDir()
	cfg := worktreeTestSessionConfig()
	cfg.RendezvousDir = runDir
	// No hermetic seam here: this test exercises the config-carried
	// directory, exactly as serve supplies it.
	r := newWorktreeRepoWithConfig(t, cfg)
	root := identifier.MustNewSessionID()
	seedOwnerRootSession(t, r.stateDir, root)
	// No livelock file: the owner predates livelocks; the rendezvous entry
	// is its only live evidence, and it lives in the configured run dir.
	seedRendezvousEntry(t, runDir, root, os.Getpid(), time.Now().UTC())

	marker := worktree.FormatDelegateMarker("dlg_reportrundir01", root)
	path := lockLaneWithDelegateMarker(t, r, "run-dir-lane", "dlg_reportrundir01", root)
	requireLaneReportedSkippedAndKept(t, r, "run-dir-lane", path, "locked ("+marker+"); owner-live")
}

// newSandboxedDefaultDirRepo creates a sandboxed session in mode using the
// default WorktreeDir ("") whose state root lives outside the main checkout.
// Callers must be serial top-level tests because newSandboxedWorktreeRepo
// adjusts the package-wide close pass budget.
func newSandboxedDefaultDirRepo(t *testing.T, mode sandbox.Mode) (r *wtRepo, outside string) {
	t.Helper()
	r, outside = newSandboxedWorktreeRepo(t)
	if mode != sandbox.ModeWorkspaceWrite {
		r.setEnv(r.sandboxed(t, mode, r.mainRoot))
	}
	return r, outside
}

// REAL bwrap: default WorktreeDir ("") puts Evener-managed lanes under the
// state root outside mainRepoRoot. Sandboxed sessions in workspace-write and
// restricted modes must be able to remove, dispose, prune, and close-retire
// those lanes via the scoped host-side descriptor-safe removal path.
func TestSandboxedDefaultDirRetiresManagedLanes(t *testing.T) {
	// Serial: newSandboxedWorktreeRepo adjusts the process-wide close pass budget.
	ctx := context.Background()
	modes := []sandbox.Mode{sandbox.ModeWorkspaceWrite, sandbox.ModeRestricted}
	for _, mode := range modes {
		t.Run("mode="+mode.String(), func(t *testing.T) {
			named := func(t *testing.T, r *wtRepo, name string) (string, string) {
				return name, r.createAndLeave(t, name)
			}
			delegate := func(t *testing.T, r *wtRepo, _ string) (string, string) {
				id, lane, _ := r.seedStableIsolationLane(t)
				return id, lane
			}
			cases := []struct {
				name       string
				seed       func(*testing.T, *wtRepo) (string, string)
				op         func(*testing.T, *wtRepo, string, string) error
				branchKept bool
			}{
				{
					name: "remove",
					seed: func(t *testing.T, r *wtRepo) (string, string) { return named(t, r, "boxed") },
					op: func(_ *testing.T, r *wtRepo, name, _ string) error {
						_, err := r.s.worktreeRemove(ctx, name, false, false, false)
						return err
					},
					branchKept: true,
				},
				{
					name: "remove with branch",
					seed: func(t *testing.T, r *wtRepo) (string, string) { return named(t, r, "boxed") },
					op: func(_ *testing.T, r *wtRepo, name, _ string) error {
						_, err := r.s.worktreeRemove(ctx, name, false, false, true)
						return err
					},
				},
				{
					name: "remove nested name",
					seed: func(t *testing.T, r *wtRepo) (string, string) { return named(t, r, "nested/boxed") },
					op: func(_ *testing.T, r *wtRepo, name, _ string) error {
						_, err := r.s.worktreeRemove(ctx, name, false, false, true)
						return err
					},
				},
				{
					name: "sweep",
					seed: func(t *testing.T, r *wtRepo) (string, string) { return named(t, r, "boxed") },
					op: func(_ *testing.T, r *wtRepo, _, _ string) error {
						res, err := r.s.worktreeRuntime().Sweep(ctx, 0, r.s.worktree.Seams.BeforeStrandedMarkerRelease)
						if err == nil && len(res.Removed) == 0 {
							return fmt.Errorf("sweep removed nothing; skipped=%+v", res.Skipped)
						}
						return err
					},
				},
				{
					name: "dispose",
					seed: func(t *testing.T, r *wtRepo) (string, string) { return delegate(t, r, "") },
					op: func(_ *testing.T, r *wtRepo, name, _ string) error {
						_, err := r.s.worktreeDispose(ctx, name, worktree.DisposeOptions{})
						return err
					},
				},
				{
					name: "dispose keeping branch",
					seed: func(t *testing.T, r *wtRepo) (string, string) { return delegate(t, r, "") },
					op: func(_ *testing.T, r *wtRepo, name, _ string) error {
						_, err := r.s.worktreeDispose(ctx, name, worktree.DisposeOptions{KeepBranch: true})
						return err
					},
					branchKept: true,
				},
				{
					name: "close",
					seed: func(t *testing.T, r *wtRepo) (string, string) { return delegate(t, r, "") },
					op: func(_ *testing.T, r *wtRepo, _, _ string) error {
						r.s.disposeDelegateLanesAtClose(ctx)
						return nil
					},
				},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					r, _ := newSandboxedDefaultDirRepo(t, mode)
					bystander := r.createAndLeave(t, "sibling")
					if err := os.WriteFile(filepath.Join(bystander, "kept"), nil, 0o644); err != nil {
						t.Fatalf("write kept: %v", err)
					}
					name, path := tc.seed(t, r)
					if err := tc.op(t, r, name, path); err != nil {
						t.Fatalf("%s: %v", tc.name, err)
					}
					if _, err := os.Lstat(path); !os.IsNotExist(err) {
						t.Fatalf("lane still exists at %s (lstat err=%v)", path, err)
					}
					r.assertOnlyRegistered(t, []string{bystander})
					if got := r.branchExists(t, name); got != tc.branchKept {
						t.Fatalf("branch %q exists = %v, want %v", name, got, tc.branchKept)
					}
				})
			}
		})
	}
}

// REAL bwrap: a workspace-write session whose state dir sits under /tmp still
// has its default-dir managed lanes hidden by bwrap's private /tmp mount unless
// cleanup adds the scoped read-only bind for the verified lane.
func TestSandboxedDefaultDirUnderTmpRetiresManagedLanes(t *testing.T) {
	// Serial: newSandboxedWorktreeRepo adjusts the process-wide close pass budget.
	ctx := context.Background()
	tmpState, err := os.MkdirTemp("/tmp", "evener-worktree-tmp-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(tmpState); err != nil {
			t.Errorf("remove tmp state root: %v", err)
		}
	})
	if tmpState, err = filepath.EvalSymlinks(tmpState); err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	r, _ := newSandboxedDefaultDirRepo(t, sandbox.ModeWorkspaceWrite)
	stateDir := filepath.Join(tmpState, "evener", "projects", "sandboxed")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}
	r.s.stateDir, r.s.cfg.StateDir, r.s.delegateController.stateDir, r.stateDir = stateDir, stateDir, stateDir, stateDir
	r.setEnv(r.sandboxed(t, sandbox.ModeWorkspaceWrite, r.mainRoot))

	bystander := r.createAndLeave(t, "sibling")
	if err := os.WriteFile(filepath.Join(bystander, "kept"), nil, 0o644); err != nil {
		t.Fatalf("write kept: %v", err)
	}
	namedPath := r.createAndLeave(t, "boxed")
	if _, err := r.s.worktreeRemove(ctx, "boxed", false, false, true); err != nil {
		t.Fatalf("remove under /tmp: %v", err)
	}
	if _, err := os.Lstat(namedPath); !os.IsNotExist(err) {
		t.Fatalf("lane still exists at %s (lstat err=%v)", namedPath, err)
	}
	id, delegateLane, _ := r.seedStableIsolationLane(t)
	if _, err := r.s.worktreeDispose(ctx, id, worktree.DisposeOptions{}); err != nil {
		t.Fatalf("dispose under /tmp: %v", err)
	}
	if _, err := os.Lstat(delegateLane); !os.IsNotExist(err) {
		t.Fatalf("delegate lane still exists at %s (lstat err=%v)", delegateLane, err)
	}
	_, closeLane, _ := r.seedStableIsolationLane(t)
	r.s.disposeDelegateLanesAtClose(ctx)
	if _, err := os.Lstat(closeLane); !os.IsNotExist(err) {
		t.Fatalf("close-time delegate lane still exists at %s (lstat err=%v)", closeLane, err)
	}
	r.assertOnlyRegistered(t, []string{bystander})
}

// REAL bwrap: sweep 3 of sweep clears prunable registry entries for both
// record-backed default-dir lanes and record-less legacy records-dir lanes
// whose directories were deleted out of band.
func TestSandboxedDefaultDirSweepClearsPrunableRegistryEntry(t *testing.T) {
	// Serial: newSandboxedWorktreeRepo adjusts the process-wide close pass budget.
	t.Run("record-backed default dir", func(t *testing.T) {
		r, _ := newSandboxedDefaultDirRepo(t, sandbox.ModeWorkspaceWrite)
		bystander := r.createAndLeave(t, "sibling")
		if err := os.WriteFile(filepath.Join(bystander, "kept"), nil, 0o644); err != nil {
			t.Fatalf("write kept: %v", err)
		}
		path := r.createAndLeave(t, "vanished")
		// Remove only the lane folder so the sidecar remains and git marks the
		// registration prunable.
		if err := os.RemoveAll(path); err != nil {
			t.Fatalf("RemoveAll: %v", err)
		}
		res, err := r.s.worktreeRuntime().Sweep(context.Background(), 0, r.s.worktree.Seams.BeforeStrandedMarkerRelease)
		if err != nil {
			t.Fatalf("worktreeSweep: %v", err)
		}
		if !res.RegistryPruned {
			t.Fatalf("RegistryPruned = false, skipReason=%q", res.RegistrySkipReason)
		}
		r.assertOnlyRegistered(t, []string{bystander})
	})

	t.Run("record-less legacy records dir", func(t *testing.T) {
		r, _ := newSandboxedDefaultDirRepo(t, sandbox.ModeWorkspaceWrite)
		bystander := r.createAndLeave(t, "sibling")
		if err := os.WriteFile(filepath.Join(bystander, "kept"), nil, 0o644); err != nil {
			t.Fatalf("write kept: %v", err)
		}
		st := r.s.worktreeRuntime().ResolveState(false)
		legacyDir := filepath.Join(st.RecordsRoot, st.Project.ID)
		legacyPath := filepath.Join(legacyDir, "legacy-gone")
		r.addUnmanagedWorktreeAt(t, legacyPath, "legacy-branch")
		if err := os.RemoveAll(legacyDir); err != nil {
			t.Fatalf("RemoveAll legacy dir: %v", err)
		}
		res, err := r.s.worktreeRuntime().Sweep(context.Background(), 0, r.s.worktree.Seams.BeforeStrandedMarkerRelease)
		if err != nil {
			t.Fatalf("worktreeSweep: %v", err)
		}
		if !res.RegistryPruned {
			t.Fatalf("RegistryPruned = false, skipReason=%q", res.RegistrySkipReason)
		}
		if !r.branchExists(t, "legacy-branch") {
			t.Fatal("legacy-branch was deleted while clearing its stale registration")
		}
		r.assertOnlyRegistered(t, []string{bystander})
	})
}

// REAL bwrap: ModeReadOnly, symlinked lanes, symlinked holder directories, and
// non-managed / external worktrees outside the trusted project holder must all
// stay refused.
func TestSandboxedDefaultDirRefusesReadOnlyExternalAndSymlinkedLanes(t *testing.T) {
	// Serial: newSandboxedWorktreeRepo adjusts the process-wide close pass budget.
	ctx := context.Background()

	t.Run("read-only sandbox refuses remove and dispose", func(t *testing.T) {
		r, _ := newSandboxedDefaultDirRepo(t, sandbox.ModeWorkspaceWrite)
		path := r.createAndLeave(t, "boxed")
		id, lane, _ := r.seedStableIsolationLane(t)
		r.setEnv(r.sandboxed(t, sandbox.ModeReadOnly, r.mainRoot))

		if _, err := r.s.worktreeRemove(ctx, "boxed", false, false, true); err == nil {
			t.Fatal("read-only sandbox removed managed lane")
		}
		if _, err := r.s.worktreeDispose(ctx, id, worktree.DisposeOptions{}); err == nil {
			t.Fatal("read-only sandbox disposed delegate lane")
		}
		r.porcelainEntry(t, path)
		r.porcelainEntry(t, lane)
	})

	t.Run("external worktree outside managed holder gets no grant", func(t *testing.T) {
		r, outside := newSandboxedDefaultDirRepo(t, sandbox.ModeWorkspaceWrite)
		external := filepath.Join(outside, "external-holder", "ext")
		if err := os.MkdirAll(filepath.Dir(external), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		r.addUnmanagedWorktreeAt(t, external, "ext-branch")
		st := r.s.worktreeRuntime().ResolveState(false)
		metaDir := worktree.MetaDir(filepath.Join(st.RecordsRoot, st.Project.ID))
		if err := os.MkdirAll(metaDir, 0o755); err != nil {
			t.Fatalf("mkdir meta: %v", err)
		}
		sc := worktree.Sidecar{
			Name:         "ext",
			Path:         external,
			Branch:       "ext-branch",
			BaseSHA:      strings.TrimSpace(wtGit(t, r.mainRoot, "rev-parse", "HEAD")),
			OriginalRoot: r.mainRoot,
		}
		if err := worktree.WriteSidecarExcl(metaDir, "ext", sc); err != nil {
			t.Fatalf("WriteSidecarExcl: %v", err)
		}
		run, control, done, err := r.s.worktreeRuntime().ControlRun(ctx, r.mainRoot)
		if err != nil {
			t.Fatalf("worktreeControlRun: %v", err)
		}
		defer done()
		removalControl, doneRemoval := r.s.worktreeRuntime().RemovalControl(control, metaDir, external, sc)
		defer doneRemoval()
		if removalControl != control {
			t.Fatal("external worktree outside trusted holder received a control grant")
		}
		if err := worktree.RequireRemovableLane(run, removalControl, external); err == nil {
			t.Fatal("requireRemovableLane allowed an external worktree outside trusted holder")
		}
		r.porcelainEntry(t, external)
	})

	t.Run("symlink at lane path is refused without touching target", func(t *testing.T) {
		r, outside := newSandboxedDefaultDirRepo(t, sandbox.ModeWorkspaceWrite)
		path := r.createAndLeave(t, "boxed")
		bystander := filepath.Join(outside, "bystander-dir", "boxed")
		if err := os.MkdirAll(filepath.Dir(bystander), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		r.addUnmanagedWorktreeAt(t, bystander, "bystander")
		if err := os.Rename(path, path+"-aside"); err != nil {
			t.Fatalf("rename: %v", err)
		}
		if err := os.Symlink(bystander, path); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if _, err := r.s.worktreeRemove(ctx, "boxed", true, true, true); err == nil {
			t.Fatal("remove followed symlink at lane path")
		}
		r.porcelainEntry(t, bystander)
	})

	t.Run("symlink at holder dir gets no grant", func(t *testing.T) {
		r, outside := newSandboxedDefaultDirRepo(t, sandbox.ModeWorkspaceWrite)
		path := r.createAndLeave(t, "boxed")
		holder := filepath.Dir(path)
		elsewhere := filepath.Join(outside, "real-holder")
		if err := os.Rename(holder, elsewhere); err != nil {
			t.Fatalf("rename holder: %v", err)
		}
		if err := os.Symlink(elsewhere, holder); err != nil {
			t.Fatalf("symlink holder: %v", err)
		}
		if _, err := r.s.worktreeRemove(ctx, "boxed", true, true, true); err == nil {
			t.Fatal("remove followed symlink at holder directory")
		}
		if _, err := os.Stat(filepath.Join(elsewhere, "boxed", ".git")); err != nil {
			t.Fatalf("symlink target lane was disturbed: %v", err)
		}
	})

	t.Run("in-checkout lane receives no extra grant", func(t *testing.T) {
		r, _ := newSandboxedDefaultDirRepo(t, sandbox.ModeWorkspaceWrite)
		r.s.cfg.WorktreeDir = filepath.Join(".evener", "worktrees")
		lane := r.createAndLeave(t, "inside")
		st := r.s.worktreeRuntime().ResolveState(false)
		metaDir := worktree.MetaDir(filepath.Join(st.RecordsRoot, st.Project.ID))
		sc, err := worktree.ReadSidecar(metaDir, "inside")
		if err != nil {
			t.Fatalf("ReadSidecar: %v", err)
		}
		_, control, done, err := r.s.worktreeRuntime().ControlRun(ctx, r.mainRoot)
		if err != nil {
			t.Fatalf("worktreeControlRun: %v", err)
		}
		defer done()
		if !identifier.PathUnder(lane, r.mainRoot) {
			t.Fatalf("expected %s under %s", lane, r.mainRoot)
		}
		removalControl, doneRemoval := r.s.worktreeRuntime().RemovalControl(control, metaDir, lane, sc)
		defer doneRemoval()
		if removalControl != control {
			t.Fatal("in-checkout lane must not receive an extra control grant")
		}
	})
}

// REAL bwrap: when a delegate worktree is created through an absolute
// worktree_dir that is itself a symlink to an external directory (the holder
// project directory underneath it is a real directory), dispose and close-time
// retirement must grant the resolved holder path so openLinkedWorktree matches
// git's resolved gitdir pointer. When the symlink points into /tmp, the
// read-only inspection bind must also check and bind the resolved lane path so
// Bubblewrap's private /tmp mount does not hide it.
func TestSandboxedSymlinkedWorktreeDirBaseDisposesDelegateLane(t *testing.T) {
	// Serial: newSandboxedWorktreeRepo adjusts the process-wide close pass budget.
	ctx := context.Background()
	for _, intoTmp := range []bool{false, true} {
		name := "var_tmp"
		if intoTmp {
			name = "into_tmp"
		}
		t.Run(name, func(t *testing.T) {
			r, outside := newSandboxedDefaultDirRepo(t, sandbox.ModeWorkspaceWrite)
			var target string
			if intoTmp {
				tmpTarget, err := os.MkdirTemp("/tmp", "evener-wt-link-target-*")
				if err != nil {
					t.Fatalf("MkdirTemp: %v", err)
				}
				t.Cleanup(func() {
					if err := os.RemoveAll(tmpTarget); err != nil {
						t.Errorf("remove tmp target: %v", err)
					}
				})
				if target, err = filepath.EvalSymlinks(tmpTarget); err != nil {
					t.Fatalf("EvalSymlinks: %v", err)
				}
			} else {
				target = filepath.Join(outside, "real-wt-base")
				if err := os.MkdirAll(target, 0o755); err != nil {
					t.Fatalf("mkdir target: %v", err)
				}
			}
			linkBase := filepath.Join(outside, "link-wt-base")
			if err := os.Symlink(target, linkBase); err != nil {
				t.Fatalf("symlink base: %v", err)
			}
			r.s.cfg.WorktreeDir = linkBase
			id, lane, _ := r.seedStableIsolationLane(t)
			if _, err := r.s.worktreeDispose(ctx, id, worktree.DisposeOptions{}); err != nil {
				t.Fatalf("dispose via symlinked worktree_dir base: %v", err)
			}
			if _, err := os.Lstat(lane); !os.IsNotExist(err) {
				t.Fatalf("lane still exists at %s (lstat err=%v)", lane, err)
			}
			resolvedLane := filepath.Join(target, filepath.Base(filepath.Dir(lane)), filepath.Base(lane))
			if _, err := os.Lstat(resolvedLane); !os.IsNotExist(err) {
				t.Fatalf("resolved lane still exists at %s (lstat err=%v)", resolvedLane, err)
			}
		})
	}
}

// sandboxedLaneClosePassBudget outlasts the test binary's own timeout, which is
// the one bound on a cleanup in these tests.
const sandboxedLaneClosePassBudget = time.Hour

// newSandboxedWorktreeRepo is a workspace-write session under real bwrap. The
// state root sits under outside, in /var/tmp: beyond the main checkout and the
// private /tmp the sandbox mounts, so the sandbox cannot write its lanes.
//
// A test that uses this fixture, directly or through newCheckoutLanesRepo with
// sandboxed set, runs as a serial top-level test (no t.Parallel), because the
// fixture changes the process-wide close pass budget. That budget reaches every
// subtest of the test running at the same time, sandboxed or not; none of them
// expects a cleanup to be cut off by it.
func newSandboxedWorktreeRepo(t *testing.T) (r *wtRepo, outside string) {
	t.Helper()
	// A lane cleanup must finish inside the close pass's wall-clock budget,
	// and under real bwrap each of its git commands is a sandboxed process
	// whose cost follows the host's load: about a fifth of a second on a
	// quiet host and several times that on a busy one, enough for a cleanup
	// to outrun the budget and report residue it was never meant to leave.
	// These tests prove what a cleanup does, not how fast the host is, so the
	// budget cannot end one here. The budget itself is tested where it is the
	// subject (session_worktree_close_test.go).
	t.Cleanup(SetLaneClosePassBudget(sandboxedLaneClosePassBudget))
	outside, err := os.MkdirTemp("/var/tmp", "evener-worktree-sandbox-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	// Registered before the session's own cleanup, so it runs after that: a
	// session saves its state when it closes.
	t.Cleanup(func() {
		if err := os.RemoveAll(outside); err != nil {
			t.Errorf("remove the state root: %v", err)
		}
	})
	if outside, err = filepath.EvalSymlinks(outside); err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	r = newWorktreeRepo(t)
	stateDir := filepath.Join(outside, "evener", "projects", "sandboxed")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatalf("mkdir state: %v", err)
	}
	r.s.stateDir, r.s.cfg.StateDir, r.s.delegateController.stateDir, r.stateDir = stateDir, stateDir, stateDir, stateDir

	r.setEnv(r.sandboxed(t, sandbox.ModeWorkspaceWrite, r.mainRoot))
	return r, outside
}

// sandboxed returns an environment at dir under real bwrap in mode.
func (r *wtRepo) sandboxed(t *testing.T, mode sandbox.Mode, dir string) *execenv.LocalExecutionEnvironment {
	t.Helper()
	facts := sharedHostProber{}.Probe()
	facts.Home = t.TempDir()
	facts.SessionStateDir = r.stateDir
	facts.EvenerStateRoots = []string{filepath.Dir(filepath.Dir(r.stateDir))}
	network := true
	policy, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: mode, Network: &network}, facts, dir)
	if err != nil {
		sandboxtest.SkipWithoutBwrap(t, "host cannot enforce %s: %v", mode, err)
	}
	env := execenv.NewLocalExecutionEnvironment(dir)
	if err := env.EnableSandbox(&policy); err != nil {
		sandboxtest.SkipWithoutBwrap(t, "host cannot provision the sandbox: %v", err)
	}
	t.Cleanup(func() { _ = env.DisposeSessionScratch() })
	return env
}

func (r *wtRepo) setEnv(env *execenv.LocalExecutionEnvironment) {
	r.s.mu.Lock()
	r.s.env = env
	r.s.mu.Unlock()
}

// REAL bwrap: the claim is what the kernel lets the lifecycle's git write.
func TestSandboxedSessionCreatesWorktreesOutsideTheCheckout(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	r, outside := newSandboxedWorktreeRepo(t)

	// Evener's git runs no hooks, but a checkout filter the repository
	// configures still runs under the create's grant. This one reaches for
	// another lane and for the directory the lanes share.
	sibling := r.createAndLeave(t, "sibling")
	intrusions := []string{filepath.Join(sibling, "intruder"), filepath.Join(filepath.Dir(sibling), "intruder")}
	wtGit(t, r.mainRoot, "config", "filter.probe.smudge", "touch ran-filter; touch '"+intrusions[0]+"' '"+intrusions[1]+"'; cat")
	if err := os.MkdirAll(filepath.Join(r.mainRoot, ".git", "info"), 0o755); err != nil {
		t.Fatalf("mkdir info: %v", err)
	}
	if err := os.WriteFile(filepath.Join(r.mainRoot, ".git", "info", "attributes"), []byte("* filter=probe\n"), 0o644); err != nil {
		t.Fatalf("write attributes: %v", err)
	}

	path := r.createAndLeave(t, "boxed")
	if _, err := os.Stat(filepath.Join(path, "ran-filter")); err != nil {
		t.Fatalf("the filter did not run in the new lane: %v", err)
	}
	for _, intrusion := range intrusions {
		if _, err := os.Stat(intrusion); !os.IsNotExist(err) {
			t.Fatalf("the filter wrote %s outside the new lane (stat err %v)", intrusion, err)
		}
	}

	// A symlink where the lane would go is refused, not granted.
	elsewhere := filepath.Join(outside, "elsewhere")
	if err := os.Mkdir(elsewhere, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(filepath.Dir(sibling), "linked")); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	if res, err := r.s.worktreeRuntime().Create(context.Background(), "linked", ""); err == nil {
		t.Fatalf("created %s through a symlink", res.Path)
	}
	if held, err := os.ReadDir(elsewhere); err != nil || len(held) != 0 {
		t.Fatalf("the symlink's target was written: %v (err %v)", held, err)
	}
	// So is one above the lane: the grant follows no link below the configured
	// directory.
	redirected := filepath.Join(outside, "redirected")
	if err := os.Mkdir(redirected, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.Symlink(elsewhere, filepath.Join(redirected, resolvedProjectID(t, r.s.currentEnv(), r.mainRoot))); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	r.s.cfg.WorktreeDir = redirected
	if res, err := r.s.worktreeRuntime().Create(context.Background(), "redirected", ""); err == nil {
		t.Fatalf("created %s through a symlink", res.Path)
	}
	if held, err := os.ReadDir(elsewhere); err != nil || len(held) != 0 {
		t.Fatalf("the symlink's target was written: %v (err %v)", held, err)
	}
	r.s.cfg.WorktreeDir = filepath.Join(outside, "custom")
	custom := r.createAndLeave(t, "custom")
	r.s.cfg.WorktreeDir = ""
	_, delegateLane, _ := r.seedStableIsolationLane(t)
	for _, lane := range []string{path, custom, delegateLane} {
		if _, err := os.Stat(filepath.Join(lane, ".git")); err != nil {
			t.Fatalf("lane is not on the host: %v", err)
		}
	}

	// A failed add leaves no empty lane behind.
	wtGit(t, r.mainRoot, "config", "filter.probe.smudge", "false")
	wtGit(t, r.mainRoot, "config", "filter.probe.required", "true")
	if res, err := r.s.worktreeRuntime().Create(context.Background(), "doomed", ""); err == nil {
		t.Fatalf("created %s despite a failing checkout filter", res.Path)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(sibling), "doomed")); !os.IsNotExist(err) {
		t.Fatalf("the failed create left its directory (stat err %v)", err)
	}
	wtGit(t, r.mainRoot, "config", "--remove-section", "filter.probe")

	if _, err := r.s.worktreeRuntime().SwitchByName(context.Background(), "boxed"); err != nil {
		t.Fatalf("switch: %v", err)
	}
	res, err := r.s.currentEnv().ExecCommand(context.Background(), "git commit --allow-empty -m in-lane", 30000, "", nil)
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("commit in the lane: exit %d err %v: %s", res.ExitCode, err, res.Stderr)
	}
}

// REAL bwrap: git worktree remove deletes the registry files it can before it
// reports the lane it cannot, so no operation may hand it a lane outside both
// the main checkout and Evener's trusted managed worktree directories (for
// example, a lane left under a previous custom worktree_dir).
func TestSandboxedSessionKeepsLanesItCannotWrite(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	ctx := context.Background()
	r, outside := newSandboxedWorktreeRepo(t)
	r.s.cfg.WorktreeDir = filepath.Join(outside, "old-worktrees")
	path := r.createAndLeave(t, "boxed")
	id, lane, _ := r.seedStableIsolationLane(t)
	r.s.cfg.WorktreeDir = ""

	intact := func(after, lanePath string) {
		t.Helper()
		r.porcelainEntry(t, lanePath)
		wtGit(t, lanePath, "status", "--porcelain")
		if t.Failed() {
			t.Fatalf("after %s: %s is no longer a working worktree", after, lanePath)
		}
	}
	resumable := func(after string) {
		t.Helper()
		intact(after, lane)
		state, err := r.s.delegateController.stableWorktreeSnapshotForOwner(r.s, id)
		if err != nil || !state.resumable {
			t.Fatalf("after %s: delegate resumable = %v (err %v), want true", after, state.resumable, err)
		}
	}

	if _, err := r.s.worktreeRemove(ctx, "boxed", false, false, true); err == nil {
		t.Fatal("removed a lane the sandbox cannot write")
	}
	intact("remove", path)
	if _, err := r.s.worktreeDispose(ctx, id, worktree.DisposeOptions{}); err == nil {
		t.Fatal("disposed a lane the sandbox cannot write")
	}
	resumable("dispose")

	if _, err := r.s.worktreeRuntime().Sweep(ctx, 0, r.s.worktree.Seams.BeforeStrandedMarkerRelease); err != nil {
		t.Fatalf("prune: %v", err)
	}
	intact("sweep", path)
	resumable("sweep")

	r.s.disposeDelegateLanesAtClose(ctx)
	resumable("close")
}

// REAL bwrap: a create that fails after git added the lane takes it back, though
// nothing else a sandboxed session does may remove a lane outside its checkout.
func TestSandboxedSessionRollsBackAFailedCreate(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	for _, delegate := range []bool{true, false} {
		t.Run(fmt.Sprintf("delegate=%v", delegate), func(t *testing.T) {
			t.Parallel()
			r, _ := newSandboxedWorktreeRepo(t)
			sibling := r.createAndLeave(t, "sibling")
			if err := os.WriteFile(filepath.Join(sibling, "kept"), nil, 0o644); err != nil {
				t.Fatalf("write kept: %v", err)
			}
			var name, lane string
			if delegate {
				name, lane, _ = r.seedStableIsolationLane(t)
				r.s.rollbackFreshDelegateWorktree(name, name, lane, r.s.worktreeRuntime().ResolveState(false).Project)
			} else {
				name, lane = "nested/boxed", filepath.Join(filepath.Dir(sibling), "nested", "boxed")
				boom := errors.New("injected enter failure")
				installWorktreeSeams(t, r.s, worktreeTestSeams{enterWorktree: func(string, bool) error { return boom }})
				if _, err := r.s.worktreeRuntime().Create(context.Background(), name, ""); !errors.Is(err, boom) {
					t.Fatalf("create error = %v, want the injected one", err)
				}
			}
			assertNoDelegateLane(t, r, name, lane)
			r.assertOnlyRegistered(t, []string{sibling})
		})
	}
}

// REAL bwrap: stopping a create kills git before it can undo what it did, so
// evener looks for a worktree and takes it back. Otherwise the lane would be
// locked, with no record to remove or prune it by.
func TestSandboxedSessionTakesBackACancelledCreate(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	for _, inCheckout := range []bool{false, true} {
		t.Run(fmt.Sprintf("in checkout=%v", inCheckout), func(t *testing.T) {
			t.Parallel()
			r, _ := newSandboxedWorktreeRepo(t)
			if inCheckout {
				r.s.cfg.WorktreeDir = filepath.Join(".evener", "worktrees")
			}
			sibling := r.createAndLeave(t, "sibling")
			if err := os.WriteFile(filepath.Join(sibling, "kept"), nil, 0o644); err != nil {
				t.Fatalf("write kept: %v", err)
			}
			started := filepath.Join(r.mainRoot, "started")
			if err := os.WriteFile(filepath.Join(r.mainRoot, ".gitattributes"), []byte("README filter=slow\n"), 0o644); err != nil {
				t.Fatalf("write .gitattributes: %v", err)
			}
			wtGit(t, r.mainRoot, "add", ".gitattributes")
			wtGit(t, r.mainRoot, "commit", "-m", "a slow checkout")
			wtGit(t, r.mainRoot, "config", "filter.slow.smudge", "touch "+started+"; sleep 60; cat")

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			created := make(chan error, 1)
			go func() {
				_, err := r.s.worktreeRuntime().Create(ctx, "boxed", "")
				created <- err
			}()
			testwait.Until(t, "the checkout to reach the slow filter", func() bool {
				_, err := os.Lstat(started)
				return err == nil
			})
			cancel()
			if err := <-created; err == nil {
				t.Fatal("the cancelled create succeeded")
			}

			assertNoDelegateLane(t, r, "boxed", filepath.Join(filepath.Dir(sibling), "boxed"))
			r.assertOnlyRegistered(t, []string{sibling})
			wtGit(t, r.mainRoot, "config", "--remove-section", "filter.slow")
			r.createAndLeave(t, "boxed")
		})
	}
}

// newCheckoutLanesRepo is a session whose worktrees live inside the checkout,
// beside a second lane and a hand-made worktree that no removal of another lane
// may touch. Each bystander holds an untracked file, so nothing collects it.
// With sandboxed set it builds on newSandboxedWorktreeRepo, so the test using it
// must be a serial top-level test.
func newCheckoutLanesRepo(t *testing.T, sandboxed bool) (r *wtRepo, bystanders []string) {
	t.Helper()
	if sandboxed {
		r, _ = newSandboxedWorktreeRepo(t)
	} else {
		r = newWorktreeRepo(t)
	}
	r.s.cfg.WorktreeDir = filepath.Join(".evener", "worktrees")
	bystanders = []string{
		r.createAndLeave(t, "sibling"),
		r.addUnmanagedWorktreeAt(t, filepath.Join(r.mainRoot, "bystander", "worktrees", "boxed"), "handmade"),
	}
	for _, path := range bystanders {
		if err := os.WriteFile(filepath.Join(path, "kept"), nil, 0o644); err != nil {
			t.Fatalf("write kept: %v", err)
		}
	}
	return r, bystanders
}

// assertWorktreesIntact fails unless every path is a working worktree that still
// holds its untracked file.
func (r *wtRepo) assertWorktreesIntact(t *testing.T, paths []string) {
	t.Helper()
	for _, path := range paths {
		r.porcelainEntry(t, path)
		if status := strings.TrimSpace(wtGit(t, path, "status", "--porcelain")); status != "?? kept" {
			t.Fatalf("status of %s = %q, want only its untracked file", path, status)
		}
	}
}

// assertOnlyRegistered fails unless git's registry holds exactly the worktrees
// at paths, all of them intact.
func (r *wtRepo) assertOnlyRegistered(t *testing.T, paths []string) {
	t.Helper()
	r.assertWorktreesIntact(t, paths)
	entries, err := os.ReadDir(filepath.Join(r.mainRoot, ".git", "worktrees"))
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != len(paths) {
		t.Fatalf("registry holds %v, want one entry for each of %v", entries, paths)
	}
}

// REAL bwrap: the sandbox keeps files in every registry entry read-only, so each
// operation that removes a lane has to clear the entry some other way than by
// running git in the sandbox.
func TestSandboxedSessionRemovesLanesInsideTheCheckout(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	ctx := context.Background()
	named := func(t *testing.T, r *wtRepo) (string, string) { return "boxed", r.createAndLeave(t, "boxed") }
	delegate := func(t *testing.T, r *wtRepo) (string, string) {
		id, lane, _ := r.seedStableIsolationLane(t)
		return id, lane
	}
	for _, tc := range []struct {
		name string
		seed func(*testing.T, *wtRepo) (name, path string)
		op   func(t *testing.T, r *wtRepo, name, path string) error
		// branchKept also means the record stays, marked removed.
		branchKept bool
	}{
		{"remove", named, func(_ *testing.T, r *wtRepo, name, _ string) error {
			_, err := r.s.worktreeRemove(ctx, name, false, false, false)
			return err
		}, true},
		{"remove with its branch", named, func(_ *testing.T, r *wtRepo, name, _ string) error {
			_, err := r.s.worktreeRemove(ctx, name, false, false, true)
			return err
		}, false},
		{"remove dirty", named, func(t *testing.T, r *wtRepo, name, path string) error {
			r.writeUntracked(t, path)
			_, err := r.s.worktreeRemove(ctx, name, false, true, true)
			return err
		}, false},
		// What a removal stopped partway leaves on another file system.
		{"remove partly deleted", named, func(t *testing.T, r *wtRepo, name, path string) error {
			tracked := strings.Fields(wtGit(t, path, "ls-files"))
			if err := os.Remove(filepath.Join(path, tracked[0])); err != nil {
				t.Fatalf("remove: %v", err)
			}
			if _, err := r.s.worktreeRemove(ctx, name, false, false, true); err == nil {
				t.Error("remove took a partial lane without force_dirty")
			}
			_, err := r.s.worktreeRemove(ctx, name, false, true, true)
			return err
		}, false},
		{"dispose", delegate, func(_ *testing.T, r *wtRepo, name, _ string) error {
			_, err := r.s.worktreeDispose(ctx, name, worktree.DisposeOptions{})
			return err
		}, false},
		{"dispose keeping the branch", delegate, func(_ *testing.T, r *wtRepo, name, _ string) error {
			_, err := r.s.worktreeDispose(ctx, name, worktree.DisposeOptions{KeepBranch: true})
			return err
		}, true},
		{"dispose keeping the branch of a deleted folder", delegate, func(t *testing.T, r *wtRepo, name, path string) error {
			if err := os.Chmod(filepath.Join(path, "cache", "module"), 0o755); err != nil {
				t.Fatalf("chmod: %v", err)
			}
			deleteLaneFolder(t, path)
			_, err := r.s.worktreeDispose(ctx, name, worktree.DisposeOptions{KeepBranch: true})
			return err
		}, true},
		{"sweep", named, func(_ *testing.T, r *wtRepo, _, _ string) error {
			_, err := r.s.worktreeRuntime().Sweep(ctx, 0, r.s.worktree.Seams.BeforeStrandedMarkerRelease)
			return err
		}, false},
		{"close", delegate, func(_ *testing.T, r *wtRepo, _, _ string) error {
			r.s.disposeDelegateLanesAtClose(ctx)
			return nil
		}, false},
		{"rollback", delegate, func(_ *testing.T, r *wtRepo, name, path string) error {
			r.s.rollbackFreshDelegateWorktree(name, name, path, r.s.worktreeRuntime().ResolveState(false).Project)
			return nil
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, bystanders := newCheckoutLanesRepo(t, true)
			name, path := tc.seed(t, r)
			r.leaveReadOnlyCache(t, path)
			if err := tc.op(t, r, name, path); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Fatalf("the lane is still at %s (lstat err %v)", path, err)
			}
			r.assertOnlyRegistered(t, bystanders)
			if got := r.branchExists(t, name); got != tc.branchKept {
				t.Fatalf("branch exists = %v, want %v", got, tc.branchKept)
			}
			sc, err := worktree.ReadSidecar(r.metaDir(t, r.mainRoot), name)
			if tc.branchKept && (err != nil || !sc.WorktreeRemoved) {
				t.Fatalf("record = %+v (err %v), want it marked removed", sc, err)
			}
			if !tc.branchKept && !os.IsNotExist(err) {
				t.Fatalf("record = %+v (err %v), want none", sc, err)
			}
		})
	}
}

// REAL bwrap: a removal that is interrupted while the lane is deleted leaves
// something the same operation, or sweep, can finish.
func TestInterruptedSandboxedRemovalIsFinishedByRetrying(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	ctx := context.Background()
	remove := func(r *wtRepo, name string) error {
		_, err := r.s.worktreeRemove(ctx, name, false, false, true)
		return err
	}
	dispose := func(r *wtRepo, name string) error {
		_, err := r.s.worktreeDispose(ctx, name, worktree.DisposeOptions{})
		return err
	}
	disposeKeeping := func(r *wtRepo, name string) error {
		_, err := r.s.worktreeDispose(ctx, name, worktree.DisposeOptions{KeepBranch: true})
		return err
	}
	sweep := func(r *wtRepo, _ string) error {
		_, err := r.s.worktreeRuntime().Sweep(ctx, 0, r.s.worktree.Seams.BeforeStrandedMarkerRelease)
		return err
	}
	for _, tc := range []struct {
		name             string
		delegate, closed bool
		finish           func(*wtRepo, string) error
		// recordKept is for sweep, which leaves a fresh record to a later run, and
		// for keep_branch. The branch stays with the record.
		recordKept bool
	}{
		{"remove", false, false, remove, false},
		{"sweep", false, false, sweep, true},
		{"dispose", true, false, dispose, false},
		// dispose closes the delegate for good before it removes the lane.
		{"dispose again", true, true, dispose, false},
		{"dispose keeping the branch", true, false, disposeKeeping, true},
		{"dispose again keeping the branch", true, true, disposeKeeping, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r, bystanders := newCheckoutLanesRepo(t, true)
			var name, path string
			if tc.delegate {
				name, path, _ = r.seedStableIsolationLane(t)
			} else {
				name, path = "boxed", r.createAndLeave(t, "boxed")
			}
			if tc.closed {
				if err := func() error { _, err := r.s.prepareStableLaneDisposalSnapshot(name); return err }(); err != nil {
					t.Fatalf("prepareStableLaneDisposal: %v", err)
				}
				r.unlockLane(t, path)
			}
			moved := filepath.Join(worktreeInternalDir(t, r.mainRoot, path), "evener-removed-lane")
			if err := os.Rename(path, moved); err != nil {
				t.Fatalf("rename: %v", err)
			}
			if err := os.Remove(filepath.Join(moved, ".git")); err != nil {
				t.Fatalf("remove: %v", err)
			}

			if err := tc.finish(r, name); err != nil {
				t.Fatalf("retry: %v", err)
			}
			if _, err := os.Lstat(path); !os.IsNotExist(err) {
				t.Fatalf("the lane is still at %s (lstat err %v)", path, err)
			}
			r.assertOnlyRegistered(t, bystanders)
			if _, err := worktree.ReadSidecar(r.metaDir(t, r.mainRoot), name); os.IsNotExist(err) == tc.recordKept {
				t.Fatalf("record read err = %v, want kept %v", err, tc.recordKept)
			}
			if got := r.branchExists(t, name); got != tc.recordKept {
				t.Fatalf("branch exists = %v, want %v", got, tc.recordKept)
			}
		})
	}
}

// REAL bwrap: without force, a clean lane is kept for an initialized submodule,
// whose repository may hold the only copy of its commits.
func TestSandboxedRemovalKeepsAnInitializedSubmodule(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	for _, initialized := range []bool{true, false} {
		t.Run(fmt.Sprintf("initialized=%v", initialized), func(t *testing.T) {
			t.Parallel()
			r, bystanders := newCheckoutLanesRepo(t, true)
			lane := r.createAndLeave(t, "boxed")
			submodule := filepath.Join(lane, "vendored", "sub")
			head := strings.TrimSpace(wtGit(t, lane, "rev-parse", "HEAD"))
			if initialized {
				wtGit(t, lane, "clone", "--quiet", lane, submodule)
			} else if err := os.MkdirAll(submodule, 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			wtGit(t, lane, "update-index", "--add", "--cacheinfo", "160000,"+head+",vendored/sub")
			wtGit(t, lane, "commit", "-m", "a submodule")
			if status := wtGit(t, lane, "status", "--porcelain"); status != "" {
				t.Fatalf("the lane is not clean: %q", status)
			}

			_, err := r.s.worktreeRemove(context.Background(), "boxed", true, false, false)
			if initialized {
				if err == nil {
					t.Fatal("remove took the submodule without force_dirty")
				}
				r.porcelainEntry(t, lane)
				wtGit(t, submodule, "rev-parse", "HEAD")
				_, err = r.s.worktreeRemove(context.Background(), "boxed", true, true, false)
			}
			if err != nil {
				t.Fatalf("remove: %v", err)
			}
			r.assertOnlyRegistered(t, bystanders)
		})
	}
}

// Git says what is in a lane, so the check reads no ignored directory: one that
// cannot be read is no obstacle.
func TestLossCheckReadsNoIgnoredDirectory(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root reads unreadable directories")
	}
	r := newWorktreeRepo(t)
	lane := r.createAndLeave(t, "cached")
	if err := os.WriteFile(filepath.Join(lane, ".gitignore"), []byte("cache/\n"), 0o644); err != nil {
		t.Fatalf("write .gitignore: %v", err)
	}
	wtGit(t, lane, "add", ".gitignore")
	wtGit(t, lane, "commit", "-m", "ignore the cache")
	if err := errors.Join(os.Mkdir(filepath.Join(lane, "cache"), 0o755), os.Mkdir(filepath.Join(lane, "cache", "sealed"), 0)); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	run, _, done, err := r.s.worktreeRuntime().ControlRun(context.Background(), r.mainRoot)
	if err != nil {
		t.Fatalf("worktreeControlRun: %v", err)
	}
	defer done()
	entry := strings.TrimSpace(wtGit(t, lane, "rev-parse", "--absolute-git-dir"))
	if err := worktree.RequireNothingToLose(run, lane, entry); err != nil {
		t.Fatalf("a clean lane is not removable: %v", err)
	}
}

// REAL bwrap for the sandboxed half: a command can swap the lane, or a directory
// above it, for a link to a worktree nobody asked to remove.
func TestRemovalFollowsNoLink(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	ctx := context.Background()
	links := map[string]func(t *testing.T, r *wtRepo, lane, bystander string){
		"lane": func(t *testing.T, _ *wtRepo, lane, bystander string) {
			if err := os.Rename(lane, lane+"-aside"); err != nil {
				t.Fatalf("rename: %v", err)
			}
			if err := os.Symlink(bystander, lane); err != nil {
				t.Fatalf("symlink: %v", err)
			}
		},
		"ancestor": func(t *testing.T, r *wtRepo, _, _ string) {
			if err := os.Rename(filepath.Join(r.mainRoot, ".evener"), filepath.Join(r.mainRoot, "aside")); err != nil {
				t.Fatalf("rename: %v", err)
			}
			if err := os.Symlink("bystander", filepath.Join(r.mainRoot, ".evener")); err != nil {
				t.Fatalf("symlink: %v", err)
			}
		},
	}
	for _, sandboxed := range []bool{true, false} {
		for where, link := range links {
			for _, delegate := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s sandboxed=%v delegate=%v", where, sandboxed, delegate), func(t *testing.T) {
					t.Parallel()
					r, bystanders := newCheckoutLanesRepo(t, sandboxed)
					var name, lane string
					if delegate {
						name, lane, _ = r.seedStableIsolationLane(t)
					} else {
						name, lane = "boxed", r.createAndLeave(t, "boxed")
					}
					// Clean, and where the link leads, so nothing but the
					// link's refusal keeps it.
					bystander := filepath.Join(r.mainRoot, "bystander", "worktrees", name)
					if delegate {
						r.addUnmanagedWorktreeAt(t, bystander, "bystander")
					} else if err := os.Remove(filepath.Join(bystanders[1], "kept")); err != nil {
						t.Fatalf("remove kept: %v", err)
					}
					link(t, r, lane, bystander)
					intact := func(after string) {
						t.Helper()
						r.porcelainEntry(t, bystander)
						if status := wtGit(t, bystander, "status", "--porcelain"); status != "" {
							t.Fatalf("after %s: status of the hand-made worktree = %q", after, status)
						}
					}

					if delegate {
						if _, err := r.s.worktreeDispose(ctx, name, worktree.DisposeOptions{Force: true, ForceDirty: true}); err == nil {
							t.Error("dispose followed the link")
						}
						intact("dispose")
						r.s.disposeDelegateLanesAtClose(ctx)
						intact("close")
						r.s.rollbackFreshDelegateWorktree(name, name, lane, r.s.worktreeRuntime().ResolveState(false).Project)
						intact("rollback")
						return
					}
					if _, err := r.s.worktreeRuntime().Sweep(ctx, 0, r.s.worktree.Seams.BeforeStrandedMarkerRelease); err != nil {
						t.Fatalf("sweep: %v", err)
					}
					intact("sweep")
					if _, err := r.s.worktreeRemove(ctx, name, true, true, true); err == nil {
						t.Error("remove followed the link")
					}
					intact("remove")
				})
			}
		}
	}
}

// leaveReadOnlyCache puts what a Go module cache leaves in the worktree at path:
// files nobody can delete before making their directory writable. git ignores it.
func (r *wtRepo) leaveReadOnlyCache(t *testing.T, path string) {
	t.Helper()
	r.ignoreEverywhere(t, "cache/")
	module := filepath.Join(path, "cache", "module")
	if err := os.MkdirAll(module, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(module, "file"), nil, 0o444); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.Chmod(module, 0o555); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(module, 0o755) })
}

// REAL git: git drops a worktree from its list even when it cannot delete all of
// its files, and then never finds it again. That is a removed worktree with a
// folder left over, so its branch and record go too.
func TestALaneGitCannotDeleteIsRemovedButItsFolder(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root deletes from read-only directories")
	}
	ctx := context.Background()
	named := func(t *testing.T, r *wtRepo) (string, string) { return "boxed", r.createAndLeave(t, "boxed") }
	delegate := func(t *testing.T, r *wtRepo) (string, string) {
		id, lane, _ := r.seedStableIsolationLane(t)
		return id, lane
	}
	for name, tc := range map[string]struct {
		seed func(*testing.T, *wtRepo) (name, path string)
		op   func(t *testing.T, r *wtRepo, name string)
	}{
		"remove": {named, func(t *testing.T, r *wtRepo, name string) {
			res, err := r.s.worktreeRemove(ctx, name, false, false, true)
			if err != nil || res.Warning == "" {
				t.Errorf("remove = %+v, %v, want a warning about the folder", res, err)
			}
		}},
		"dispose": {delegate, func(t *testing.T, r *wtRepo, name string) {
			for range 2 {
				if _, err := r.s.worktreeDispose(ctx, name, worktree.DisposeOptions{}); err != nil {
					t.Errorf("dispose: %v", err)
				}
			}
		}},
		"sweep": {named, func(t *testing.T, r *wtRepo, _ string) {
			if _, err := r.s.worktreeRuntime().Sweep(ctx, 0, r.s.worktree.Seams.BeforeStrandedMarkerRelease); err != nil {
				t.Errorf("prune: %v", err)
			}
		}},
		"close": {delegate, func(_ *testing.T, r *wtRepo, _ string) {
			r.s.disposeDelegateLanesAtClose(ctx)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, bystanders := newCheckoutLanesRepo(t, false)
			name, path := tc.seed(t, r)
			r.leaveReadOnlyCache(t, path)

			tc.op(t, r, name)
			r.assertOnlyRegistered(t, bystanders)
			if _, err := os.Lstat(filepath.Join(path, "cache", "module", "file")); err != nil {
				t.Fatalf("git could delete the folder after all: %v", err)
			}
			if r.branchExists(t, name) {
				t.Error("the branch is still there")
			}
			if _, err := worktree.ReadSidecar(r.metaDir(t, r.mainRoot), name); !os.IsNotExist(err) {
				t.Errorf("record read err = %v, want none", err)
			}
		})
	}
}

// REAL git and bwrap: prune goes on past a lane it cannot remove, says so, and
// finishes it once it can.
func TestSweepGoesPastALaneItCannotRemove(t *testing.T) {
	// Serial: the sandboxed fixture changes the process-wide close pass budget.
	ctx := context.Background()
	for _, sandboxed := range []bool{true, false} {
		for name, obstruct := range map[string]func(t *testing.T, lane string) (unblock func()){
			// Nobody's to delete without force.
			"an initialized submodule": func(t *testing.T, lane string) func() {
				submodule := filepath.Join(lane, "vendored", "sub")
				wtGit(t, lane, "clone", "--quiet", lane, submodule)
				wtGit(t, submodule, "checkout", "--quiet", strings.Fields(wtGit(t, lane, "ls-files", "--stage", "vendored/sub"))[1])
				return func() {
					if err := os.Rename(filepath.Join(submodule, ".git"), filepath.Join(filepath.Dir(lane), "submodule.git")); err != nil {
						t.Fatalf("rename: %v", err)
					}
				}
			},
			"a directory nobody can open": func(t *testing.T, lane string) func() {
				if !sandboxed || os.Geteuid() == 0 {
					t.Skip("only evener's own removal has to finish with everything deleted")
				}
				sealed := filepath.Join(lane, "cache", "sealed")
				if err := errors.Join(os.Mkdir(filepath.Dir(sealed), 0o755), os.Mkdir(sealed, 0)); err != nil {
					t.Fatalf("mkdir: %v", err)
				}
				entry := worktreeInternalDir(t, filepath.Dir(filepath.Dir(filepath.Dir(lane))), lane)
				open := func() {
					for _, dir := range []string{sealed, filepath.Join(entry, "evener-removed-lane", "cache", "sealed")} {
						_ = os.Chmod(dir, 0o755)
					}
				}
				t.Cleanup(open)
				return open
			},
		} {
			t.Run(fmt.Sprintf("%s, sandboxed=%v", name, sandboxed), func(t *testing.T) {
				t.Parallel()
				r, bystanders := newCheckoutLanesRepo(t, sandboxed)
				r.ignoreEverywhere(t, "cache/")
				wtGit(t, r.mainRoot, "update-index", "--add", "--cacheinfo", "160000,"+r.head+",vendored/sub")
				wtGit(t, r.mainRoot, "commit", "-m", "a submodule")
				removable := []string{"aaa", "zzz"}
				for _, name := range removable {
					r.createAndLeave(t, name)
				}
				stuck := r.createAndLeave(t, "mmm")
				unblock := obstruct(t, stuck)

				res, err := r.s.worktreeRuntime().Sweep(ctx, 0, r.s.worktree.Seams.BeforeStrandedMarkerRelease)
				if err != nil {
					t.Fatalf("prune: %v", err)
				}
				for _, name := range removable {
					if r.branchExists(t, name) {
						t.Errorf("prune left %s: removed %+v, skipped %+v", name, res.Removed, res.Skipped)
					}
				}
				r.assertWorktreesIntact(t, bystanders)
				r.porcelainEntry(t, stuck)
				if !r.branchExists(t, "mmm") {
					t.Error("prune deleted the branch of the lane it could not remove")
				}

				unblock()
				if _, err := r.s.worktreeRemove(ctx, "mmm", false, true, true); err != nil {
					t.Fatalf("remove once it can be: %v", err)
				}
				r.assertOnlyRegistered(t, bystanders)
			})
		}
	}
}

func TestLinuxEnforcedSandboxKeepsTrustedResourcesOutsideModelShellMask(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	worktree := filepath.Join(home, "wt")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	facts := sandbox.RealProber{}.Probe()
	if !facts.BwrapCapable {
		sandboxtest.SkipWithoutBwrap(t, "real enforced Linux sandbox is unavailable")
	}
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: sandbox.ModeRestricted, Network: new(true)}, facts, worktree)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(worktree)
	if err := env.EnableSandbox(&rp); err != nil {
		sandboxtest.SkipWithoutBwrap(t, "real enforced Linux sandbox is unavailable: %v", err)
	}
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), env, SessionConfig{
		MaxSubagentDepth: 1,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	local, ok := sess.env.(*execenv.LocalExecutionEnvironment)
	if !ok || local.Sandbox == nil || !local.Sandbox.Enforced() || local.Wrapper == nil {
		t.Fatalf("session must retain an enforced sandbox: %#v", sess.env)
	}
	if !slices.Contains(local.Sandbox.MaskedPaths, "/sys") {
		t.Fatalf("enforced sandbox policy does not mask /sys: %v", local.Sandbox.MaskedPaths)
	}

	// The model-facing shell must not be able to inspect the cgroup files that
	// the trusted launch snapshot reads. This is the security boundary under test.
	result, err := local.ExecCommand(context.Background(), `if [ -e /sys/fs/cgroup/cpu.max ] || [ -e /sys/fs/cgroup/memory.max ] || [ -e /sys/fs/cgroup/cpu/cpu.cfs_quota_us ] || [ -e /sys/fs/cgroup/memory/memory.limit_in_bytes ]; then printf visible; fi`, 5000, worktree, nil)
	if err != nil {
		t.Fatalf("model-facing /sys probe: %v", err)
	}
	if strings.TrimSpace(result.Stdout) != "" {
		t.Fatalf("model-facing shell unexpectedly reached masked cgroup files: %q", result.Stdout)
	}

	resources := sess.envInfo.Resources
	if resources == nil || resources.CPUs <= 0 || resources.MemoryMB <= 0 {
		t.Skip("host does not expose finite CPU and memory cgroup caps")
	}
	_, warning, _ := sess.renderSystemPrompt(local)
	if warning != "" {
		t.Fatalf("render system prompt: %s", warning)
	}
	caps, ok := promptResourceCaps(t, sess)
	if !ok {
		t.Fatal("rendered environment omitted finite resource payload")
	}
	if caps.CPUs != resources.CPUs || caps.MemoryMB != resources.MemoryMB {
		t.Fatalf("rendered resource payload = %+v, want cpus=%v memory_mb=%d",
			caps, resources.CPUs, resources.MemoryMB)
	}
}
