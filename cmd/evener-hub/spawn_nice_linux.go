//go:build linux

package hub

import (
	"fmt"
	"io"
	"runtime"
	"syscall"
)

// startDaemonWithNice runs start on an OS thread raised to nice, so the daemon
// that thread forks inherits the niceness from its first instruction. Linux
// keeps niceness per thread and copies it when a thread forks, so a thread
// that starts after the daemon is already running cannot pass the configured
// priority on. The launcher thread is locked and then retired with its
// goroutine instead of returning to the hub's thread pool, leaving the hub's
// own threads at their priority. A refused raise warns once and still starts
// the daemon, because losing the knob must not cost the session.
func startDaemonWithNice[T any](nice int, hubLog io.Writer, start func() (T, int, error)) (T, error) {
	if nice <= 0 {
		value, _, err := start()
		return value, err
	}
	type outcome struct {
		value T
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		// Exiting while still locked makes the runtime terminate this OS
		// thread rather than reuse it for hub work.
		runtime.LockOSThread()
		if err := syscall.Setpriority(syscall.PRIO_PROCESS, 0, nice); err != nil {
			_, _ = fmt.Fprintf(hubLog, "warning: set daemon nice=%d for the launch: %v\n", nice, err)
		}
		value, _, err := start()
		done <- outcome{value: value, err: err}
	}()
	result := <-done
	return result.value, result.err
}
