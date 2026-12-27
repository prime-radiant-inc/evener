//go:build unix

package plugins

import (
	"syscall"
	"testing"
)

// A conventional mask exposes accidentally public directory creation.
func pinPermissiveUmask(t *testing.T) {
	t.Helper()
	pinUmask(t, 0o022)
}

// pinUmask changes the process-wide mask. Only serial tests may call it.
func pinUmask(t *testing.T, mask int) {
	t.Helper()
	previous := syscall.Umask(mask)
	t.Cleanup(func() { syscall.Umask(previous) })
}
