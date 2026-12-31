//go:build darwin

package hub

import (
	"os"

	"golang.org/x/sys/unix"
)

// snapshotDirectChildPIDs lists processes whose kernel-reported parent is this
// process. Direct children that already exited are included as zombies.
func snapshotDirectChildPIDs() []int {
	processes, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil
	}
	self := os.Getpid()
	var pids []int
	for _, process := range processes {
		if int(process.Eproc.Ppid) != self {
			continue
		}
		if pid := int(process.Proc.P_pid); pid > 0 && pid != self {
			pids = append(pids, pid)
		}
	}
	return pids
}
