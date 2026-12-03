//go:build !linux && !darwin

package hub

import "io"

// applyDaemonNice is a no-op where Unix scheduling priorities are unavailable.
func applyDaemonNice(int, int, io.Writer) {}
