package proclive

import (
	"os"
	"os/exec"
	"testing"
)

// TestAliveKeepsTheGuardPinsNonPidsDown runs everywhere: on a platform with
// no probe the conservative answer is still "positive pid only", so a zero or
// negative pid — 0 names the caller's own process group and a negative pid
// names every signalable process — never reads as alive.
func TestAliveKeepsTheGuardPinsNonPidsDown(t *testing.T) {
	t.Parallel()
	if Alive(0) {
		t.Error("Alive(0) = true, want false: 0 names the process group, not a process")
	}
	if Alive(-1) {
		t.Error("Alive(-1) = true, want false: a negative pid names every signalable process, not one")
	}
}

// TestAliveAnswersForTheCallingProcess runs everywhere: the caller itself is
// the one process every platform agrees is alive.
func TestAliveAnswersForTheCallingProcess(t *testing.T) {
	t.Parallel()
	if !Alive(os.Getpid()) {
		t.Errorf("Alive(current pid) = false, want true")
	}
}

// TestAliveReportsAReapedProcessGone pins the ESRCH answer on a pid that
// exited and was reaped, so no other clause can claim it.
func TestAliveReportsAReapedProcessGone(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Skip("cannot spawn a child to reap in this environment")
	}
	if Alive(cmd.Process.Pid) {
		t.Errorf("Alive(reaped pid %d) = true, want false", cmd.Process.Pid)
	}
}
