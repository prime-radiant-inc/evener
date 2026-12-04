//go:build darwin

package hub

import (
	"errors"
	"fmt"
	"io"
	"syscall"
)

// startDaemonWithNice starts the daemon and then raises its niceness. Darwin
// keeps one niceness per process, so the call covers every thread the daemon
// runs. A child that already exited is silent; a refused raise warns once and
// never fails the launch.
func startDaemonWithNice[T any](nice int, hubLog io.Writer, start func() (T, int, error)) (T, error) {
	value, pid, err := start()
	if err != nil {
		return value, err
	}
	if nice > 0 && pid > 0 {
		if err := syscall.Setpriority(syscall.PRIO_PROCESS, pid, nice); err != nil && !errors.Is(err, syscall.ESRCH) {
			_, _ = fmt.Fprintf(hubLog, "warning: set daemon nice=%d for pid %d: %v\n", nice, pid, err)
		}
	}
	return value, nil
}
