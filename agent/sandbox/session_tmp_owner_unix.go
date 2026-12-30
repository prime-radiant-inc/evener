//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package sandbox

import (
	"os"
	"syscall"
)

// SessionTmpSupported reports whether this platform can host a world-usable
// session temp directory (session_tmp.go). Its whole contract is POSIX mode
// bits — 0711 parents a foreign uid can traverse and a 1777 sticky directory it
// can write — and its reason to exist is a descendant that deliberately becomes
// another user. Neither holds on Windows, where callers keep the pre-existing
// session-scratch export instead of switching TMPDIR to a directory that cannot
// exist.
const SessionTmpSupported = true

// scratchInfoOwnedByProcess reports whether the entry info describes is owned by
// this process's user. Temp bases are shared, so a directory that is not ours
// must never be treated as ours: the caller fails closed on false. It reads the
// uid from a stat the caller already holds, because the entry could change hands
// between two.
func scratchInfoOwnedByProcess(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return int(stat.Uid) == os.Getuid()
}
