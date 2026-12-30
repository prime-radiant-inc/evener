//go:build unix

package agent

import "syscall"

// A symlink or FIFO can replace the checked file before the write probe.
const atifProbeFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK
