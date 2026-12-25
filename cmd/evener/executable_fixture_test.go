package main

import (
	"os"
	"syscall"
	"testing"
)

// writeExecutable writes a script the test then has executed. It holds
// syscall.ForkLock for reading across the write: a fork elsewhere in the test
// binary would otherwise hand its child the open descriptor, and executing the
// script fails while any process has it open for writing.
func writeExecutable(t testing.TB, path, script string) {
	t.Helper()
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write executable %s: %v", path, err)
	}
}
