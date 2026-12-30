//go:build unix

package agenttest

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

// failingTB records a helper's failure the way testing.T reports it, without
// failing this test. Fatalf ends the calling goroutine as testing.T's does.
type failingTB struct {
	testing.TB
	failures []string
}

func (r *failingTB) Helper() {}

func (r *failingTB) Fatalf(format string, args ...any) {
	r.failures = append(r.failures, fmt.Sprintf(format, args...))
	runtime.Goexit()
}

// runToEnd runs fn on its own goroutine, since a failing helper ends the
// calling goroutine.
func runToEnd(fn func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	<-done
}

func TestMkfifoAtCreatesWriterlessNamedPipe(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "nested", "pipe")
	MkfifoAt(t, path)
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("%s mode = %v, want a named pipe", path, info.Mode())
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer func() { _ = f.Close() }()
	var buf [1]byte
	if n, err := f.Read(buf[:]); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("read of the writerless pipe = %d, %v; want 0, io.EOF", n, err)
	}
}

func TestWithinFIFODeadlineReturnsCallValue(t *testing.T) {
	t.Parallel()
	got := WithinFIFODeadline(t, time.Minute, "returning call", func() string { return "value" })
	if got != "value" {
		t.Fatalf("WithinFIFODeadline = %q, want the call's returned value %q", got, "value")
	}
}

func TestWithinFIFODeadlineFailsWhenCallBlocks(t *testing.T) {
	t.Parallel()
	const what = "sentinel-blocked-operation"
	rec := &failingTB{TB: t}
	release := make(chan struct{})
	defer close(release)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		runToEnd(func() {
			_ = WithinFIFODeadline(rec, 20*time.Millisecond, what, func() int {
				<-release
				return 1
			})
		})
	}()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("WithinFIFODeadline did not fail the blocked call at its deadline")
	}
	if len(rec.failures) != 1 {
		t.Fatalf("blocked call recorded %d failures, want one", len(rec.failures))
	}
	if !strings.Contains(rec.failures[0], what) {
		t.Fatalf("failure %q does not name the blocked operation %q", rec.failures[0], what)
	}
}
