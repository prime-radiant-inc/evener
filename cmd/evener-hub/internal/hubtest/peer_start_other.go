//go:build !linux

package hubtest

import "time"

// PeerStartTimestamp returns the current UTC time; only Linux bounds a
// process start to a clock tick.
func PeerStartTimestamp() time.Time {
	return time.Now().UTC()
}
