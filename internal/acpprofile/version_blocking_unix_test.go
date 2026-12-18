//go:build linux || darwin

package acpprofile

import (
	"path/filepath"
	"syscall"
	"testing"
)

// blockingProbeBody returns a probe body that blocks on a readerless FIFO, so
// the timeout leg never depends on an ambient sleep binary being on the
// filtered PATH a probe receives.
func blockingProbeBody(t *testing.T) string {
	t.Helper()
	fifo := filepath.Join(t.TempDir(), "blocked-probe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("named pipes unavailable here: %v", err)
	}
	return "#!/bin/sh\nread x < \"" + fifo + "\"\n"
}
