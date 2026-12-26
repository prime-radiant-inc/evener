//go:build windows

package sandbox

import "os"

// SessionTmpSupported reports whether this platform can host a world-usable
// session temp directory (session_tmp.go). False here: it is defined by POSIX
// mode bits (0711 parents, 1777 sticky directory) that Windows does not have,
// and there is no POSIX uid for a child to become, so callers keep the
// pre-existing session-scratch export rather than switching TMPDIR to a directory
// that cannot exist.
const SessionTmpSupported = false

// scratchInfoOwnedByProcess reports whether info describes an entry. Windows has
// no POSIX uid to compare: a directory created under the process's token is that
// user's, and a session temp directory's permission semantics do not exist there
// at all. No Windows directory passes the temp base check, so NewSessionTmp finds
// no base and this merely keeps the package building.
func scratchInfoOwnedByProcess(info os.FileInfo) bool {
	return info != nil
}
