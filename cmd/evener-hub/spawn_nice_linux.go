//go:build linux

package hub

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// setDaemonNice raises the niceness of every thread the daemon already runs.
// Linux keeps niceness per thread and inherits it from the thread that forks a
// child, so raising only the thread-group leader (the pid) leaves the daemon's
// shells and builds at the hub's own priority. Threads created after this call
// inherit the raised niceness from the threads that create them.
func setDaemonNice(pid, nice int) error {
	taskDir := filepath.Join("/proc/"+strconv.Itoa(pid), "task")
	tasks, err := os.ReadDir(taskDir)
	if err != nil {
		return err
	}
	var firstErr error
	for _, task := range tasks {
		tid, err := strconv.Atoi(task.Name())
		if err != nil {
			continue
		}
		// A thread that exits between the read and the call is already out of
		// reach; the rest of the daemon still gets the priority.
		if err := syscall.Setpriority(syscall.PRIO_PROCESS, tid, nice); err != nil && !errors.Is(err, syscall.ESRCH) && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
