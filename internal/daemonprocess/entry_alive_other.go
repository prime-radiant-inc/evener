//go:build !linux && !darwin

package daemonprocess

// entryProcessAlive cannot inspect a PID on this platform. Any positive PID is
// assumed alive, keeping a stale entry rather than dropping a live session.
func entryProcessAlive(pid int) bool {
	return pid > 0
}
