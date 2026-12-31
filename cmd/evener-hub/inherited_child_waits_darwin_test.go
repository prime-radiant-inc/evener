//go:build darwin

package hub

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// darwinZombieState is SZOMB from XNU's <sys/proc.h>.
const darwinZombieState = 5

func inheritedChildState(pid int) (exists, zombie bool, detail string) {
	processes, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	if err != nil {
		if errors.Is(err, unix.ESRCH) || errors.Is(err, unix.ENOENT) {
			return false, false, fmt.Sprintf("pid %d gone", pid)
		}
		return true, false, fmt.Sprintf("pid %d sysctl: %v", pid, err)
	}
	if len(processes) == 0 {
		return false, false, fmt.Sprintf("pid %d gone", pid)
	}
	state := processes[0].Proc.P_stat
	return true, state == darwinZombieState, fmt.Sprintf("pid %d state %d", pid, state)
}
