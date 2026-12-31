//go:build linux || darwin

package hub

import (
	"errors"
	"sync"

	"golang.org/x/sys/unix"
)

var recoverInheritedChildWaitsOnce sync.Once

// recoverInheritedChildWaits snapshots the direct children present at hub
// process entry and starts one exact-PID wait for each. An in-place exec keeps
// the PID and drops the old image's waiters, so these children would stay
// zombies unless the replacement waits for them. Running once at process entry,
// before the hub can spawn a command, keeps fresh children with their own
// waiters. It sends no signals.
func recoverInheritedChildWaits() {
	recoverInheritedChildWaitsOnce.Do(func() {
		for _, pid := range snapshotDirectChildPIDs() {
			go waitForDirectChild(pid)
		}
	})
}

func waitForDirectChild(pid int) {
	var status unix.WaitStatus
	for {
		if _, err := unix.Wait4(pid, &status, 0, nil); !errors.Is(err, unix.EINTR) {
			return
		}
	}
}
