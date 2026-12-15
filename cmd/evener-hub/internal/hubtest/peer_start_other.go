//go:build !linux

package hubtest

import "time"

// peerStartTimestamp returns the current UTC time; only Linux bounds a
// process start to a clock tick.
func peerStartTimestamp() time.Time {
	return time.Now().UTC()
}
