//go:build unix

package agenttest

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// MkfifoAt creates a writerless named pipe at path, creating parent
// directories first.
func MkfifoAt(t testing.TB, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("mkfifo %s: %v", path, err)
	}
}

// WithinFIFODeadline runs call in its own goroutine and fails the test if it
// has not returned within budget, naming the operation what. A loader read
// that opens a writerless FIFO with a blocking open parks forever, so FIFO
// probes run under this tripwire instead of hanging the suite.
func WithinFIFODeadline[T any](t testing.TB, budget time.Duration, what string, call func() T) T {
	t.Helper()
	done := make(chan T, 1)
	go func() { done <- call() }()
	select {
	case result := <-done:
		return result
	case <-time.After(budget):
		t.Fatalf("%s did not return (a FIFO was opened with a blocking open)", what)
		var zero T
		return zero
	}
}
