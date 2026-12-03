//go:build linux

package hub

import "syscall"

// setDaemonNice raises the daemon's niceness. Spawned and resumed daemons are
// started with Setsid (daemonSysProcAttr), so the daemon's pid is also its
// process group, and PRIO_PGRP raises every thread it already runs in one
// kernel operation. Linux keeps niceness per thread and a command inherits it
// from the thread that forks it, so raising only the thread-group leader would
// leave the daemon's shells and builds at the hub's own priority. Threads
// created later inherit the raised niceness from the threads that create them.
func setDaemonNice(pid, nice int) error {
	return syscall.Setpriority(syscall.PRIO_PGRP, pid, nice)
}
