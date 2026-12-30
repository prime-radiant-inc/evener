package execenv

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/searchresult"
	"primeradiant.com/evener/internal/testwait"
)

// neverEndingSeeker is an injectable large-file source for the streaming
// scan: every Read hands over one window of matching text and the source
// never ends, so a test can watch the scan's windows happen and cancel it
// mid-scan. The reads counter is what makes the cancellation observable.
type neverEndingSeeker struct {
	window []byte
	reads  atomic.Int64
}

func (r *neverEndingSeeker) Read(p []byte) (int, error) {
	r.reads.Add(1)
	return copy(p, r.window), nil
}

func (r *neverEndingSeeker) Seek(int64, int) (int64, error) { return 0, nil }

// A search cancelled while the streaming scan is mid-file must stop reading
// between windows and report the cancellation (#4574 round 5, medium 1:
// ordinary regular files take no read deadline, so without a check between
// windows a cancelled scan reads the whole file — and a continuously growing
// log scans indefinitely).
func TestGrepStreamScanStopsWhenCanceledMidScan(t *testing.T) {
	// Not parallel: stubGrepStreamWindowBytes swaps the package's window.
	stubGrepStreamWindowBytes(t, 16)
	a, err := newGrepAccum("needle", false, 100, "content", 0)
	if err != nil {
		t.Fatal(err)
	}
	src := &neverEndingSeeker{window: []byte("needle line here\n")}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := a.feedLargeFile(ctx, src)
		done <- err
	}()

	// Let the scan deliver a few windows, then cancel it.
	testwait.Until(t, "the streaming scan to read its first windows", func() bool { return src.reads.Load() >= 3 })
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled mid-scan stream = %v, want context.Canceled", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("canceled scan kept scanning: feedLargeFile never returned")
	}
}

// A search already cancelled when the scan starts reads nothing.
func TestGrepStreamScanRefusesACanceledSearch(t *testing.T) {
	// Not parallel: stubGrepStreamWindowBytes swaps the package's window.
	stubGrepStreamWindowBytes(t, 16)
	a, err := newGrepAccum("needle", false, 100, "content", 0)
	if err != nil {
		t.Fatal(err)
	}
	src := &neverEndingSeeker{window: []byte("needle line here\n")}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := a.feedLargeFile(ctx, src); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled-before-start scan = %v, want context.Canceled", err)
	}
	if src.reads.Load() != 0 {
		t.Fatalf("canceled scan read %d windows, want none", src.reads.Load())
	}
}

// cancelAfterChecksContext cancels itself once it has been asked checks times
// whether it is still live.
type cancelAfterChecksContext struct {
	context.Context
	cancel context.CancelFunc
	checks atomic.Int64
}

func (c *cancelAfterChecksContext) Err() error {
	if c.checks.Add(-1) == 0 {
		c.cancel()
	}
	return c.Context.Err()
}

// The sandboxed named-file path must hand a cancellation that lands during
// the streaming scan back as the search's error, not convert it into
// successful empty output. With one-byte windows the scan asks once a byte, so
// the ten-thousandth check falls inside it.
func TestSandboxedGrepStreamSearchReturnsTheCancellationError(t *testing.T) {
	// Not parallel: stubGrepMaxFileBytes and stubGrepStreamWindowBytes swap
	// the package's cap and window.
	env, _, worktree := sandboxedEnv(t, sandbox.ModeRestricted)
	big := filepath.Join(worktree, "big.log")
	if err := os.WriteFile(big, bytes.Repeat([]byte("filler line\n"), 90_000), 0o600); err != nil {
		t.Fatal(err)
	}
	stubGrepMaxFileBytes(t, 64)
	stubGrepStreamWindowBytes(t, 1)

	inner, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx := &cancelAfterChecksContext{Context: inner, cancel: cancel}
	ctx.checks.Store(10_000)
	// Below Grep, whose timeout context would answer for this one.
	sfs := env.sandbox()
	defer sfs.release()
	if _, err := sfs.grepNativeStructured(ctx, "needle", big, "", false, 100, "content", 0, nil, env.ignoreMatcherCacheFor(), env.RootDir); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled sandboxed stream search = %v, want context.Canceled", err)
	}
	if left := ctx.checks.Load(); left > 0 || left < -100 {
		t.Fatalf("the search made %d more checks after its cancellation, want it to stop there", -left)
	}
}

// The streaming scan admits an over-cap line by its length alone, never by
// where the read windows happen to fall: a matching line of exactly the read
// cap is searched at every window size, one a byte past it is searched at
// none, and a preceding newline — which shifts every window boundary —
// changes only the line's number, not whether it is searched (#4574 round 5,
// medium 4).
func TestGrepStreamAdmitsOverCapLinesByLengthNotAlignment(t *testing.T) {
	// Not parallel: stubGrepMaxFileBytes and stubGrepStreamWindowBytes swap
	// the package's cap and window.
	root := t.TempDir()
	atCap := "needle" + strings.Repeat("x", 64-len("needle"))
	pastCap := "needle" + strings.Repeat("x", 64-len("needle")+1)
	filler := strings.Repeat("plain line\n", 10)
	files := map[string]string{
		"atcap.log":   atCap + "\n" + filler,
		"pastcap.log": pastCap + "\n" + filler,
		"shift.log":   "\n" + atCap + "\n" + filler,
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	env := NewLocalExecutionEnvironment(root)
	defer env.Cleanup()
	env.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }

	stubGrepMaxFileBytes(t, 64)
	for _, window := range []int{8, 16, 32, 64, 65, 1000} {
		stubGrepStreamWindowBytes(t, window)
		got, err := env.Grep(t.Context(), "needle", filepath.Join(root, "atcap.log"), "", false, 100, "content")
		if err != nil {
			t.Fatalf("window %d: at-cap line: %v", window, err)
		}
		if want := "1:" + atCap; got != want {
			t.Errorf("window %d: at-cap matching line = %q, want %q", window, got, want)
		}
		got, err = env.Grep(t.Context(), "needle", filepath.Join(root, "pastcap.log"), "", false, 100, "content")
		if err != nil {
			t.Fatalf("window %d: past-cap line: %v", window, err)
		}
		entries, notes := searchresult.Split(got)
		if entries != "" {
			t.Errorf("window %d: past-cap matching line = %q, want it skipped at every window size", window, got)
		}
		if notes == "" {
			t.Errorf("window %d: past-cap matching line omitted the incompleteness note", window)
		}
	}
	for _, window := range []int{8, 1000} {
		stubGrepStreamWindowBytes(t, window)
		got, err := env.Grep(t.Context(), "needle", filepath.Join(root, "shift.log"), "", false, 100, "content")
		if err != nil {
			t.Fatalf("window %d: shifted line: %v", window, err)
		}
		if want := "2:" + atCap; got != want {
			t.Errorf("window %d: shifted at-cap matching line = %q, want %q: a preceding newline must not change admission", window, got, want)
		}
	}
}
