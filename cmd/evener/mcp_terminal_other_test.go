//go:build !linux

package main

import (
	"errors"
	"os"
	"testing"
)

// openMCPTestPTY has no portable pseudo-terminal allocator here; the terminal
// secret prompt test skips on these platforms.
func openMCPTestPTY(t *testing.T) (master, slave *os.File, ok bool) {
	t.Helper()
	return nil, nil, false
}

func mcpPTYEchoEnabled(*os.File) (bool, error) {
	return false, errors.New("pseudo terminal echo state is unavailable on this platform")
}
