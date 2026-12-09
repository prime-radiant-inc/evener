package acpbridge

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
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
	if reaped := ReapVendorGroup(dir, "thread"); reaped != 1 {
		t.Fatalf("reaped %d groups, want the claimed vendor", reaped)
	}
	// The killed leader is a child of this test process: reap it before a
	// group probe can read it as still present.
	_, _ = cmd.Process.Wait()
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

// A vendor that exits on its own while a descendant keeps running is the leak
// the claim exists for: the leader is gone from /proc, the group is not, and
// no new group can have formed under the departed leader's id.
func TestReapVendorGroupEndsDescendantsAfterLeaderExit(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "grandchild-pid")
	cmd := vendorGroupFixture(t, fmt.Sprintf(`sh -c 'echo $$ > %q; exec sleep 300' & sleep 1`, marker))
	started, ok := procgroup.ProcessStartTime(cmd.Process.Pid)
	if !ok {
		t.Fatal("no group identity")
	}
	if err := SaveVendorGroup(dir, "thread", cmd.Process.Pid, started); err != nil {
		t.Fatal(err)
	}
	var grandchild int
	testwait.Until(t, "vendor descendant to record its pid", func() bool {
		data, err := os.ReadFile(marker)
		if err != nil {
			return false
		}
		grandchild, err = strconv.Atoi(strings.TrimSpace(string(data)))
		return err == nil
	})
	// The leader exits on its own; only the descendant holds the group.
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if reaped := ReapVendorGroup(dir, "thread"); reaped != 1 {
		t.Fatalf("reaped %d groups with the leader gone, want the descendants", reaped)
	}
	processGone(t, grandchild)
}
