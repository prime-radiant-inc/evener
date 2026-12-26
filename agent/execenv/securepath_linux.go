//go:build linux

package execenv

import "golang.org/x/sys/unix"

// canonicalRecheckRequired is false on Linux: ext4/xfs/btrfs are case-sensitive
// and RESOLVE_NO_SYMLINKS makes lexical path cleaning match kernel resolution, so
// the pre-open textual denylist check is already authoritative. The fd re-check is
// pure defense-in-depth here and may be skipped if /proc is unavailable.
const canonicalRecheckRequired = false

// secureStatLeafFlags open a stat's leaf beneath its admitted parent fd
// without following it. The canonical recheck never runs on Linux (the flag
// above is false), so these exist to keep the shared stat code compiling.
var secureStatLeafFlags = unix.O_NOFOLLOW | unix.O_CLOEXEC
