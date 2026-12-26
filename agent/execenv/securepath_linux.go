//go:build linux

package execenv

import "golang.org/x/sys/unix"

// canonicalRecheckRequired is false on Linux: ext4/xfs/btrfs are case-sensitive,
// so a path with its links resolved is spelled as the kernel would report it. The
// file tools judge that resolved path as well as the requested one (realPathIn),
// which leaves the fd re-check as a second layer: a path the kernel can't report
// (/proc unavailable, or a path over PATH_MAX) is not a refusal.
const canonicalRecheckRequired = false

// secureStatLeafFlags open a stat's leaf beneath its admitted parent fd
// without following it. The canonical recheck never runs on Linux (the flag
// above is false), so these exist to keep the shared stat code compiling.
var secureStatLeafFlags = unix.O_NOFOLLOW | unix.O_CLOEXEC
