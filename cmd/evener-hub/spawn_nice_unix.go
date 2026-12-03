//go:build linux || darwin

package hub

import (
	"errors"
	"fmt"
	"io"
	"syscall"
)

// applyDaemonNice raises pid's scheduling niceness to nice on the hub's
// behalf, so a daemon and everything it runs sit below the hub on a shared
// machine. It is best effort: a refused call (EPERM under a seccomp policy, a
// container without the capability) is reported once per launch and never
// fails the spawn, because losing the knob must not cost the session. ESRCH
// is silent: the child already exited, and the rendezvous wait reports that
// exit itself.
func applyDaemonNice(pid, nice int, hubLog io.Writer) {
	if nice <= 0 || pid <= 0 {
		return
	}
	if err := syscall.Setpriority(syscall.PRIO_PROCESS, pid, nice); err != nil && !errors.Is(err, syscall.ESRCH) {
		_, _ = fmt.Fprintf(hubLog, "warning: set daemon nice=%d for pid %d: %v\n", nice, pid, err)
	}
}
