package acpbridge

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/execsupport/procgroup"
	"primeradiant.com/evener/internal/testwait"
)

// vendorGroupFixture starts a process group shaped like a vendor tree: a
// leader in its own group with a descendant that would outlive it. The
// returned leader is unreaped until the test waits on it.
func vendorGroupFixture(t *testing.T, script string) *exec.Cmd {
	t.Helper()
	if !procgroup.ProcessGroupsSupported {
		t.Skip("process groups are unsupported on this platform")
	}
	cmd := exec.Command("sh", "-c", script)
	cmd.SysProcAttr = procgroup.SysProcAttr()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		procgroup.Kill(cmd.Process.Pid)
		_, _ = cmd.Process.Wait()
	})
	return cmd
}

func vendorGroupGone(t *testing.T, pgid int) {
	t.Helper()
	testwait.Until(t, "process group to end", func() bool {
		return procgroup.GroupProbe(pgid) != nil
	})
}

// processGone waits for one process to leave the table. The caller must have
// reaped a child it owns: a zombie the caller holds still answers signal 0.
func processGone(t *testing.T, pid int) {
	t.Helper()
	testwait.Until(t, "process to end", func() bool {
		proc, err := os.FindProcess(pid)
		if err != nil {
			return true
		}
		return proc.Signal(syscall.Signal(0)) != nil
	})
}

func TestReapVendorGroupEndsSurvivingGroupAndSpendsClaim(t *testing.T) {
	dir := t.TempDir()
	cmd := vendorGroupFixture(t, "sleep 300 & sleep 300")
	started, ok := procgroup.ProcessStartTime(cmd.Process.Pid)
	if !ok {
		t.Fatal("no group identity")
	}
	if err := SaveVendorGroup(dir, "thread", cmd.Process.Pid, started); err != nil {
		t.Fatal(err)
	}
	// The killed leader is a child of this test process: collect it as soon as it
	// ends, as init does for a departed worker's vendor, so the reap can confirm
	// the group is gone.
	collected := make(chan struct{})
	go func() {
		defer close(collected)
		_, _ = cmd.Process.Wait()
	}()
	if reaped := ReapVendorGroup(dir, "thread"); reaped != 1 {
		t.Fatalf("reaped %d groups, want the claimed vendor", reaped)
	}
	<-collected
	vendorGroupGone(t, cmd.Process.Pid)
	if reaped := ReapVendorGroup(dir, "thread"); reaped != 0 {
		t.Fatalf("spent claim reaped %d groups", reaped)
	}
	if _, err := os.Stat(filepath.Join(dir, "sessions", "thread", "acp-vendor-group.json")); !os.IsNotExist(err) {
		t.Fatalf("claim survived the reap: %v", err)
	}
	// A retired claim reaps nothing and is already gone.
	if err := SaveVendorGroup(dir, "thread", cmd.Process.Pid, started); err != nil {
		t.Fatal(err)
	}
	RetireVendorGroup(dir, "thread")
	if reaped := ReapVendorGroup(dir, "thread"); reaped != 0 {
		t.Fatalf("retired claim reaped %d groups", reaped)
	}
}

func TestReapVendorGroupRefusesUnmatchedIdentity(t *testing.T) {
	dir := t.TempDir()
	cmd := vendorGroupFixture(t, "sleep 300")
	started, ok := procgroup.ProcessStartTime(cmd.Process.Pid)
	if !ok {
		t.Fatal("no group identity")
	}
	// A start time no live process carries stands in for a recycled pid.
	if err := SaveVendorGroup(dir, "thread", cmd.Process.Pid, started.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if reaped := ReapVendorGroup(dir, "thread"); reaped != 0 {
		t.Fatalf("reaped %d groups against an unmatched identity", reaped)
	}
	if alive, ok := procgroup.ProcessStartTime(cmd.Process.Pid); !ok || !alive.Equal(started) {
		t.Fatalf("group ended without a matching identity: alive=%v ok=%t", alive, ok)
	}
}

// claimedVendorSurvivor claims a vendor group whose leader has exited and been
// collected while a descendant keeps running, and returns the group id and the
// descendant's pid.
func claimedVendorSurvivor(t *testing.T, stateDir string) (pgid, descendant int) {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "descendant-pid")
	cmd := vendorGroupFixture(t, fmt.Sprintf(`sh -c 'echo $$ > %q; exec sleep 300' & wait`, marker))
	started, ok := procgroup.ProcessStartTime(cmd.Process.Pid)
	if !ok {
		t.Fatal("no group identity")
	}
	if err := SaveVendorGroup(stateDir, "thread", cmd.Process.Pid, started); err != nil {
		t.Fatal(err)
	}
	testwait.Until(t, "vendor descendant to record its pid", func() bool {
		data, err := os.ReadFile(marker)
		if err != nil {
			return false
		}
		descendant, err = strconv.Atoi(strings.TrimSpace(string(data)))
		return err == nil
	})
	// End the leader alone; only the descendant holds the group.
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_, _ = cmd.Process.Wait()
	return cmd.Process.Pid, descendant
}

// A vendor that exits on its own while a descendant keeps running is the leak
// the claim exists for: the leader is gone from /proc, the group is not, and
// no new group can have formed under the departed leader's id.
func TestReapVendorGroupEndsDescendantsAfterLeaderExit(t *testing.T) {
	dir := t.TempDir()
	_, descendant := claimedVendorSurvivor(t, dir)
	if reaped := ReapVendorGroup(dir, "thread"); reaped != 1 {
		t.Fatalf("reaped %d groups with the leader gone, want the descendants", reaped)
	}
	processGone(t, descendant)
}

// startGroupEcho adds a process to a running group and returns a check that it
// still answers. A killed process stays visible for a moment, so only an answer
// proves that nothing killed it.
func startGroupEcho(t *testing.T, pgid int) func() error {
	t.Helper()
	cmd := exec.Command("cat")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: pgid}
	childIn, in, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	out, childOut, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdin, cmd.Stdout = childIn, childOut
	err = cmd.Start()
	_, _ = childIn.Close(), childOut.Close()
	if err != nil {
		t.Fatal(err)
	}
	// Collect it as soon as it ends, so the group can be seen to go.
	collected := make(chan struct{})
	go func() {
		defer close(collected)
		_ = cmd.Wait()
	}()
	t.Cleanup(func() {
		_, _ = in.Close(), out.Close()
		_ = cmd.Process.Kill()
		<-collected
	})
	return func() error {
		if _, err := in.Write([]byte("x")); err != nil {
			return err
		}
		_, err := io.ReadFull(out, make([]byte, 1))
		return err
	}
}

// A group the caller may not signal is never the reap's to end. A strict reap
// first waits its bound, since the same answer can come from a dead group that
// is not collected yet; an ordinary reap leaves the claim for a later pass at
// once. A non-root test cannot create a foreign-uid group, so the seam reports
// EPERM for a group that is really running and really killable.
func TestReapVendorGroupLeavesAnUnsignallableGroupAlone(t *testing.T) {
	dir := t.TempDir()
	pgid, descendant := claimedVendorSurvivor(t, dir)
	claimPath := filepath.Join(dir, "sessions", "thread", "acp-vendor-group.json")
	realProbe := vendorGroupProbe
	t.Cleanup(func() { vendorGroupProbe = realProbe })
	vendorGroupProbe = func(int) error { return syscall.EPERM }
	echo := startGroupEcho(t, pgid)

	requireClaimed := func(t *testing.T) {
		t.Helper()
		if _, err := os.Stat(claimPath); err != nil {
			t.Fatalf("the refused reap spent the claim: %v", err)
		}
	}
	// Both waits are measured on the bubble's clock.
	synctest.Test(t, func(t *testing.T) {
		begin := time.Now()
		if reaped := ReapVendorGroup(dir, "thread"); reaped != 0 {
			t.Fatalf("ordinary reap signaled %d groups", reaped)
		}
		if waited := time.Since(begin); waited != 0 {
			t.Fatalf("ordinary reap waited %v for a group that may not be its own", waited)
		}
		requireClaimed(t)

		err := ReapVendorGroupStrict(dir, "thread")
		if !errors.Is(err, syscall.EPERM) {
			t.Fatalf("strict reap of a group the caller may not signal: %v, want EPERM", err)
		}
		if waited := time.Since(begin); waited < vendorGroupExitTimeout {
			t.Fatalf("strict reap gave up after %v, want it to wait the %v exit bound", waited, vendorGroupExitTimeout)
		}
		requireClaimed(t)
	})

	if err := echo(); err != nil {
		t.Fatalf("the refused reaps killed the group: %v", err)
	}

	// With the real probe the same claim is the caller's: the reap ends the group
	// and spends the claim.
	vendorGroupProbe = realProbe
	if err := ReapVendorGroupStrict(dir, "thread"); err != nil {
		t.Fatalf("strict reap with the real probe: %v", err)
	}
	processGone(t, descendant)
	if _, err := os.Stat(claimPath); !os.IsNotExist(err) {
		t.Fatalf("successful strict reap left the claim: %v", err)
	}
}

// A reap that cannot confirm the signaled group left the process table must
// keep the claim: the strict preflight of a tree deletion has to see it and
// refuse to unlink the session's files under a group that may still live.
func TestReapVendorGroupKeepsClaimUntilExitIsConfirmed(t *testing.T) {
	dir := t.TempDir()
	cmd := vendorGroupFixture(t, "sleep 300 & sleep 300")
	started, ok := procgroup.ProcessStartTime(cmd.Process.Pid)
	if !ok {
		t.Fatal("no group identity")
	}
	if err := SaveVendorGroup(dir, "thread", cmd.Process.Pid, started); err != nil {
		t.Fatal(err)
	}
	claimPath := filepath.Join(dir, "sessions", "thread", "acp-vendor-group.json")
	realProbe := vendorGroupProbe
	t.Cleanup(func() { vendorGroupProbe = realProbe })

	// The signal reached the group, but its members still answer the probe, so
	// the reap cannot prove the group ended.
	vendorGroupProbe = func(int) error { return nil }
	if reaped := ReapVendorGroup(dir, "thread"); reaped != 1 {
		t.Fatalf("reaped %d groups, want the signaled vendor", reaped)
	}
	if _, err := os.Stat(claimPath); err != nil {
		t.Fatalf("reap spent the claim before the group's exit: %v", err)
	}
	// Reap the killed leader so the group id answers only the probe seam.
	_, _ = cmd.Process.Wait()

	// The strict preflight still sees the claim and refuses to clear it while
	// the group's exit remains unconfirmed.
	if err := ReapVendorGroupStrict(dir, "thread"); err == nil {
		t.Fatal("strict reap accepted a group whose exit it cannot confirm")
	}
	if _, err := os.Stat(claimPath); err != nil {
		t.Fatalf("unconfirmed strict reap spent the claim: %v", err)
	}

	// Once the group is gone, the spent claim is cleared.
	vendorGroupProbe = func(int) error { return syscall.ESRCH }
	if reaped := ReapVendorGroup(dir, "thread"); reaped != 0 {
		t.Fatalf("reap of an exited group signaled %d groups", reaped)
	}
	if _, err := os.Stat(claimPath); !os.IsNotExist(err) {
		t.Fatalf("claim survived a confirmed exit: %v", err)
	}
}

// Retiring a claim must not spend it while any member of the group still
// lives: the session close that precedes it waits only on the leader, not on
// the descendants the leader left in its group.
func TestRetireVendorGroupKeepsClaimWhileGroupMemberLives(t *testing.T) {
	dir := t.TempDir()
	cmd := vendorGroupFixture(t, "sleep 300 & sleep 300")
	started, ok := procgroup.ProcessStartTime(cmd.Process.Pid)
	if !ok {
		t.Fatal("no group identity")
	}
	if err := SaveVendorGroup(dir, "thread", cmd.Process.Pid, started); err != nil {
		t.Fatal(err)
	}
	claimPath := filepath.Join(dir, "sessions", "thread", "acp-vendor-group.json")
	RetireVendorGroup(dir, "thread")
	if _, err := os.Stat(claimPath); err != nil {
		t.Fatalf("retire spent the claim of a live group: %v", err)
	}

	// End the group, then confirm its exit through the probe seam so the test
	// does not race a descendant leaving the process table.
	realProbe := vendorGroupProbe
	t.Cleanup(func() { vendorGroupProbe = realProbe })
	procgroup.Kill(cmd.Process.Pid)
	_, _ = cmd.Process.Wait()
	vendorGroupProbe = func(int) error { return syscall.ESRCH }
	RetireVendorGroup(dir, "thread")
	if _, err := os.Stat(claimPath); !os.IsNotExist(err) {
		t.Fatalf("retire kept the claim of an exited group: %v", err)
	}
}
