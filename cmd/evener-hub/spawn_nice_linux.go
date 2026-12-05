//go:build linux

package hub

import (
	"fmt"
	"io"
	"os"
	"runtime"
	"syscall"
)

// startDaemonWithNice runs start on an OS thread raised to nice, so the daemon
// that thread forks inherits the niceness from its first instruction. Linux
// keeps niceness per thread and copies it when a thread forks, so a thread
// that starts after the daemon is already running cannot pass the configured
// priority on. The launcher thread is locked and then retired with its
// goroutine instead of returning to the hub's thread pool, leaving the hub's
// own threads at their priority. The process's initial thread is the one
// thread the runtime can never retire: there the raise moves to a second
// thread, and the initial thread returns to the scheduler untouched. A
// refused raise warns once and still starts the daemon, because losing the
// knob must not cost the session.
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
		launch := func() outcome {
			if err := syscall.Setpriority(syscall.PRIO_PROCESS, 0, nice); err != nil {
				_, _ = fmt.Fprintf(hubLog, "warning: set daemon nice=%d for the launch: %v\n", nice, err)
			}
			value, _, err := start()
			return outcome{value: value, err: err}
		}
		var result outcome
		if syscall.Gettid() == os.Getpid() {
			// The initial thread cannot be retired: exiting it while locked
			// parks it forever, wedged at the niceness it just set, and the
			// hub process would then report that niceness as its own. Holding
			// it locked keeps every other goroutine off it, so the inner
			// goroutine is guaranteed a different thread to raise and retire.
			inner := make(chan outcome, 1)
			go func() {
				runtime.LockOSThread()
				inner <- launch()
			}()
			result = <-inner
			runtime.UnlockOSThread()
		} else {
			result = launch()
		}
		done <- result
	}()
	result := <-done
	return result.value, result.err
}
