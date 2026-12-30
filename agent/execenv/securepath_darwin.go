//go:build darwin

package execenv

import (
	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/sandbox"
)

// canonicalRecheckRequired is true on macOS: the default APFS volume is
// case-insensitive and unicode-normalization-insensitive, so the kernel opens
// ".SSH" as the real ".ssh" while the pre-open textual denylist check (byte-exact)
// would miss it. The fd re-check on the kernel's true-cased path is therefore
// mandatory here; if it cannot be performed, the operation fails closed.
const canonicalRecheckRequired = true

// policyNeedsCaseRecheck always returns false on Darwin because
// canonicalRecheckRequired is already unconditionally true.
func policyNeedsCaseRecheck(*sandbox.ResolvedPolicy) bool { return false }

// secureStatLeafFlags open a stat's leaf beneath its admitted parent fd
// without following it: O_SYMLINK opens a symlink leaf as itself (not its
// target), and O_EVTONLY opens without requiring read permission.
const secureStatLeafFlags = unix.O_SYMLINK | unix.O_EVTONLY | unix.O_CLOEXEC
