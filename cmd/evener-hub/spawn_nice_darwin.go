//go:build darwin

package hub

import "syscall"

// setDaemonNice raises the daemon's niceness. Darwin keeps one niceness per
// process, so the single call covers every thread it runs.
func setDaemonNice(pid, nice int) error {
	return syscall.Setpriority(syscall.PRIO_PROCESS, pid, nice)
}
