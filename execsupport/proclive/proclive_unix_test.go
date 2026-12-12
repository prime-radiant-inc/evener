//go:build unix

package proclive

import (
	"os"
	"testing"
)

// TestAliveCountsAProcessThisCallerCannotSignal pins the EPERM answer: a
// process that exists but refuses our signal 0 is alive. PID 1 is owned by
// root and always exists, so a non-root caller's probe comes back EPERM —
// an implementation that read that as death would drop live daemons from
// every owner that waits on this answer. Root cannot observe the branch
// (its own probe succeeds), so this pins from the non-root side only.
func TestAliveCountsAProcessThisCallerCannotSignal(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root can signal PID 1, so this run cannot observe the EPERM answer")
	}
	if !Alive(1) {
		t.Error("Alive(1) = false, want true: a process answering EPERM to signal 0 exists, which is liveness")
	}
}
