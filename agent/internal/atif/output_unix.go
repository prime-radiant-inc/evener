//go:build unix

package atif

import "syscall"

// A symlink or FIFO can replace the checked file before the write probe.
const probeFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK
