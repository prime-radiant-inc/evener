//go:build linux

package hubtest

import (
	"errors"
	"time"

	"golang.org/x/sys/unix"
)

// PeerStartTimestamp waits two whole Linux clock ticks after the child is
// running. The child starts inside its process-start tick, so this passes the
// verifier's end-of-start-tick upper bound plus its one-tick read-gap bound.
func PeerStartTimestamp() time.Time {
	hz, err := clockTicks()
	if err != nil {
		panic(err)
	}
	tick := time.Second / time.Duration(hz)
	if tick*time.Duration(hz) < time.Second {
		tick++
	}
	time.Sleep(2 * tick)
	return time.Now().UTC()
}

func clockTicks() (uint64, error) {
	auxv, err := unix.Auxv()
	if err != nil {
		return 0, err
	}
	for _, entry := range auxv {
		if entry[0] == 17 && entry[1] > 0 { // AT_CLKTCK
			return uint64(entry[1]), nil
		}
	}
	return 0, errors.New("AT_CLKTCK not found")
}
