package acpbridge

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"primeradiant.com/evener/execsupport/procgroup"
	"primeradiant.com/evener/internal/testwait"
)

// A killed process stays in the process table until its parent collects it, and
// macOS answers a probe of a group holding only such processes with EPERM. Both
// reaps must wait for the collection instead of taking that answer for a group
// they may not signal.
func TestReapVendorGroupWaitsForKilledProcessesToBeCollected(t *testing.T) {
	for name, reap := range map[string]func(stateDir, sessionID string) error{
		"strict": ReapVendorGroupStrict,
		"ordinary": func(stateDir, sessionID string) error {
			if reaped := ReapVendorGroup(stateDir, sessionID); reaped != 1 {
				return fmt.Errorf("reaped %d groups, want the claimed vendor", reaped)
			}
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			cmd := vendorGroupFixture(t, "sleep 300")
			started, ok := procgroup.ProcessStartTime(cmd.Process.Pid)
			if !ok {
				t.Fatal("no group identity")
			}
			if err := SaveVendorGroup(dir, "thread", cmd.Process.Pid, started); err != nil {
				t.Fatal(err)
			}
			// The probe stays real. Watching it collects the leader only after the
			// reap has probed the group with the leader dead and uncollected; macOS
			// reports no start time for such a process.
			realProbe := vendorGroupProbe
			t.Cleanup(func() { vendorGroupProbe = realProbe })
			probedUncollected := false
			vendorGroupProbe = func(pgid int) error {
				if _, running := procgroup.ProcessStartTime(pgid); running || probedUncollected {
					return realProbe(pgid)
				}
				probedUncollected = true
				err := realProbe(pgid)
				_, _ = cmd.Process.Wait()
				return err
			}
			if err := reap(dir, "thread"); err != nil {
				t.Fatalf("reap of a killed group: %v", err)
			}
			if !probedUncollected {
				t.Fatal("the reap never probed the group before its leader was collected")
			}
			if _, err := os.Stat(filepath.Join(dir, "sessions", "thread", "acp-vendor-group.json")); !os.IsNotExist(err) {
				t.Fatalf("claim survived a confirmed exit: %v", err)
			}
		})
	}
}

// The vendor can also be dead and uncollected before the reap sends anything. A
// strict reap waits for it to be collected instead of refusing the delete.
func TestReapVendorGroupStrictWaitsForADeadGroupToBeCollected(t *testing.T) {
	dir := t.TempDir()
	cmd := vendorGroupFixture(t, "sleep 300")
	started, ok := procgroup.ProcessStartTime(cmd.Process.Pid)
	if !ok {
		t.Fatal("no group identity")
	}
	if err := SaveVendorGroup(dir, "thread", cmd.Process.Pid, started); err != nil {
		t.Fatal(err)
	}
	procgroup.Kill(cmd.Process.Pid)
	testwait.Until(t, "the vendor to be dead and uncollected", func() bool {
		_, running := procgroup.ProcessStartTime(cmd.Process.Pid)
		return !running && errors.Is(procgroup.GroupProbe(cmd.Process.Pid), syscall.EPERM)
	})
	// The probe stays real. Watching it collects the leader only after the reap
	// has had its first answer.
	realProbe := vendorGroupProbe
	t.Cleanup(func() { vendorGroupProbe = realProbe })
	probes := 0
	vendorGroupProbe = func(pgid int) error {
		err := realProbe(pgid)
		if probes++; probes == 1 {
			_, _ = cmd.Process.Wait()
		}
		return err
	}
	if err := ReapVendorGroupStrict(dir, "thread"); err != nil {
		t.Fatalf("strict reap of a dead group: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sessions", "thread", "acp-vendor-group.json")); !os.IsNotExist(err) {
		t.Fatalf("claim survived a confirmed exit: %v", err)
	}
}
