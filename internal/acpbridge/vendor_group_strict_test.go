//go:build linux

package acpbridge

import (
	"errors"
	"fmt"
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

// TestReapVendorGroupStrictReportsUnsignallableGroup pins the strict reap's
// refusal to signal a group the caller may not touch, before and after the
// signal. A non-root test cannot create a foreign-uid group, so the seam makes
// the probe report EPERM; the real probe is restored at the end of each case as
// a mutation witness (the same claim then reaps successfully).
func TestReapVendorGroupStrictReportsUnsignallableGroup(t *testing.T) {
	if !procgroup.ProcessGroupsSupported {
		t.Skip("process groups are unsupported on this platform")
	}
	realProbe := vendorGroupProbe
	t.Cleanup(func() { vendorGroupProbe = realProbe })

	t.Run("before the signal", func(t *testing.T) {
		dir := t.TempDir()
		exited := exec.Command("true")
		if err := exited.Run(); err != nil {
			t.Fatal(err)
		}
		if err := SaveVendorGroup(dir, "thread", exited.Process.Pid, time.Now()); err != nil {
			t.Fatal(err)
		}
		vendorGroupProbe = func(int) error { return syscall.EPERM }
		err := ReapVendorGroupStrict(dir, "thread")
		if !errors.Is(err, syscall.EPERM) {
			t.Fatalf("strict reap of a group the caller may not signal: %v, want EPERM", err)
		}
		if _, statErr := os.Stat(filepath.Join(dir, "sessions", "thread", "acp-vendor-group.json")); statErr != nil {
			t.Fatalf("refused strict reap spent the claim: %v", statErr)
		}
		// Mutation witness: the dead pid probes ESRCH, so the same claim is
		// reaped by the real probe.
		vendorGroupProbe = realProbe
		if err := ReapVendorGroupStrict(dir, "thread"); err != nil {
			t.Fatalf("strict reap with the real probe: %v", err)
		}
		if _, statErr := os.Stat(filepath.Join(dir, "sessions", "thread", "acp-vendor-group.json")); !os.IsNotExist(statErr) {
			t.Fatalf("successful strict reap left the claim: %v", statErr)
		}
	})

	t.Run("after the signal", func(t *testing.T) {
		dir := t.TempDir()
		cmd := exec.Command("sleep", "300")
		cmd.SysProcAttr = procgroup.SysProcAttr()
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			procgroup.Kill(cmd.Process.Pid)
			_ = cmd.Wait()
		})
		started, ok := procgroup.ProcessStartTime(cmd.Process.Pid)
		if !ok {
			t.Fatal("no group identity")
		}
		if err := SaveVendorGroup(dir, "thread", cmd.Process.Pid, started); err != nil {
			t.Fatal(err)
		}
		vendorGroupProbe = func(int) error { return syscall.EPERM }
		// The refusal comes only after the whole exit bound, which passes on
		// the bubble's clock.
		synctest.Test(t, func(t *testing.T) {
			begin := time.Now()
			err := ReapVendorGroupStrict(dir, "thread")
			if !errors.Is(err, syscall.EPERM) {
				t.Fatalf("strict reap whose post-signal probe failed: %v, want EPERM", err)
			}
			if waited := time.Since(begin); waited < vendorGroupExitTimeout {
				t.Fatalf("strict reap gave up after %v, want it to wait the %v exit bound: %v", waited, vendorGroupExitTimeout, err)
			}
		})
		if _, statErr := os.Stat(filepath.Join(dir, "sessions", "thread", "acp-vendor-group.json")); statErr != nil {
			t.Fatalf("unconfirmed strict reap spent the claim: %v", statErr)
		}
		// Reap the killed leader, then let the real probe confirm the group is
		// gone (mutation witness).
		_ = cmd.Wait()
		vendorGroupProbe = realProbe
		if err := ReapVendorGroupStrict(dir, "thread"); err != nil {
			t.Fatalf("strict reap with the real probe: %v", err)
		}
	})
}

// linuxProcessState reads one /proc status letter for pid, or 0 when the
// kernel no longer reports the process.
func linuxProcessState(pid int) byte {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0
	}
	// comm (field 2) is parenthesized and may itself contain parentheses, so
	// the state follows the last closing paren.
	last := strings.LastIndexByte(string(data), ')')
	if last < 0 || last+2 >= len(data) {
		return 0
	}
	return data[last+2]
}

// TestReapVendorGroupStrictReportsUnconfirmedExit pins the strict preflight's
// refusal to call a group gone when its exit cannot be confirmed. A group whose
// leader stays in the process table as a zombie keeps answering process-group
// probes after the signal, so the reap waits its exit bound, reports the
// unconfirmed exit, and leaves the claim for a later retry instead of spending
// it on a group it cannot prove ended.
func TestReapVendorGroupStrictReportsUnconfirmedExit(t *testing.T) {
	if !procgroup.ProcessGroupsSupported {
		t.Skip("process groups are unsupported on this platform")
	}
	dir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "descendant-pid")
	// The leader starts one descendant that holds the same group, then exits.
	// The test does not reap it, so the group id keeps answering probes.
	cmd := exec.Command("sh", "-c", fmt.Sprintf(`sh -c 'echo $$ > %q; exec sleep 300' & exit 0`, marker))
	cmd.SysProcAttr = procgroup.SysProcAttr()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		procgroup.Kill(cmd.Process.Pid)
		_ = cmd.Wait()
	})
	started, ok := procgroup.ProcessStartTime(cmd.Process.Pid)
	if !ok {
		t.Fatal("no group identity")
	}
	if err := SaveVendorGroup(dir, "thread", cmd.Process.Pid, started); err != nil {
		t.Fatal(err)
	}
	var descendant int
	testwait.Until(t, "the vendor descendant to record its pid", func() bool {
		data, err := os.ReadFile(marker)
		if err != nil {
			return false
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
		if err != nil {
			return false
		}
		descendant = pid
		return true
	})
	testwait.Until(t, "the vendor leader to become a zombie", func() bool {
		return linuxProcessState(cmd.Process.Pid) == 'Z'
	})

	begin := time.Now()
	err := ReapVendorGroupStrict(dir, "thread")
	if err == nil {
		t.Fatal("strict reap reported success for a group whose exit it cannot confirm")
	}
	if waited := time.Since(begin); waited < vendorGroupExitTimeout {
		t.Fatalf("strict reap gave up after %v, want it to wait the %v exit bound: %v", waited, vendorGroupExitTimeout, err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "sessions", "thread", "acp-vendor-group.json")); statErr != nil {
		t.Fatalf("failed strict reap spent the claim: %v", statErr)
	}
	// The signal did reach the claimed group: the descendant that held it is
	// gone even though the leader's zombie entry keeps the group id alive.
	testwait.Until(t, "the claimed descendant to leave the process table", func() bool {
		return syscall.Kill(descendant, 0) == syscall.ESRCH
	})
}
