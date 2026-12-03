//go:build !linux && !darwin

package hub

import "io"

// startDaemonWithNice starts the daemon as-is; Unix scheduling priorities are
// unavailable where the daemon launcher runs.
func startDaemonWithNice[T any](nice int, hubLog io.Writer, start func() (T, int, error)) (T, error) {
	value, _, err := start()
	return value, err
}
