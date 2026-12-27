//go:build linux || darwin

package acpbridge

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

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
		if _, err := in.WriteString("x"); err != nil {
			return err
		}
		_, err := io.ReadFull(out, make([]byte, 1))
		return err
	}
}

// A group the caller may not signal is never the reap's to end. A strict reap
// first waits its bound, since the same answer can come from a dead group that
// is not collected yet; an ordinary reap and a retiring worker leave the claim
// for a later pass at once. A non-root test cannot create a foreign-uid group,
// so the seam reports EPERM for a group that is really running and really
// killable.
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
		RetireVendorGroup(dir, "thread")
		if waited := time.Since(begin); waited != 0 {
			t.Fatalf("ordinary reap and retire waited %v for a group that may not be theirs", waited)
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
