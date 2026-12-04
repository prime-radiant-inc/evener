package hub

import (
	"errors"
	"io"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/cmd/evener-hub/internal/hostlock"
)

func TestParseHubOptionsWaitLock(t *testing.T) {
	t.Parallel()
	t.Run("defaults to zero", func(t *testing.T) {
		t.Parallel()
		opts, err := parseHubOptions(nil, io.Discard)
		if err != nil {
			t.Fatalf("parseHubOptions: %v", err)
		}
		if opts.waitLock != 0 {
			t.Fatalf("waitLock = %v, want 0", opts.waitLock)
		}
	})
	t.Run("accepts a duration", func(t *testing.T) {
		t.Parallel()
		opts, err := parseHubOptions([]string{"--wait-lock", "10s"}, io.Discard)
		if err != nil {
			t.Fatalf("parseHubOptions: %v", err)
		}
		if opts.waitLock != 10*time.Second {
			t.Fatalf("waitLock = %v, want 10s", opts.waitLock)
		}
	})
	t.Run("rejects a negative duration", func(t *testing.T) {
		t.Parallel()
		if _, err := parseHubOptions([]string{"--wait-lock", "-1s"}, io.Discard); err == nil {
			t.Fatal("parseHubOptions accepted a negative --wait-lock")
		}
	})
}

// acquireProcessLock is the hub startup's lock step. With a wait budget it must
// outlast a holder that releases, and fail with the flock error when the holder
// stays past the budget. waitLock == 0 keeps the direct fail-fast seam.
func TestAcquireProcessLockWaitLock(t *testing.T) {
	t.Parallel()
	newRuntime := func(opts hubOptions, root string) *hubRuntime {
		return &hubRuntime{opts: opts, deps: defaultMainDeps(), stderr: io.Discard, hubStateRoot: root}
	}
	waitOpts := func(t *testing.T, wait string) hubOptions {
		t.Helper()
		opts, err := parseHubOptions([]string{"--wait-lock", wait}, io.Discard)
		if err != nil {
			t.Fatalf("parseHubOptions: %v", err)
		}
		return opts
	}

	t.Run("waits for a releasing holder", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		holder, err := hostlock.AcquireLock(filepath.Join(root, "hub.lock"))
		if err != nil {
			t.Fatalf("AcquireLock: %v", err)
		}
		go func() {
			time.Sleep(100 * time.Millisecond)
			holder()
		}()

		release, err := newRuntime(waitOpts(t, "2s"), root).acquireProcessLock()
		if err != nil {
			t.Fatalf("acquireProcessLock: %v", err)
		}
		release()
	})

	t.Run("fails when held past the deadline", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		holder, err := hostlock.AcquireLock(filepath.Join(root, "hub.lock"))
		if err != nil {
			t.Fatalf("AcquireLock: %v", err)
		}
		defer holder()

		if _, err := newRuntime(waitOpts(t, "150ms"), root).acquireProcessLock(); !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Fatalf("acquireProcessLock error = %v, want the flock contention error", err)
		}
	})
}
