//go:build linux || darwin

package hostlock

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// acquireHeld acquires a fresh lock and arranges its release at cleanup, so a
// test that needs a held lock only has to name it.
func acquireHeld(t *testing.T) (path string, release func()) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "hub.lock")
	release, err := AcquireLock(path)
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	t.Cleanup(release)
	return path, release
}

// A waiting acquire must take ownership as soon as a holder releases, rather
// than failing on the first contention.
func TestAcquireLockWaitAcquiresWhenHolderReleases(t *testing.T) {
	t.Parallel()
	path, holder := acquireHeld(t)
	released := make(chan struct{})
	go func() {
		defer close(released)
		time.Sleep(100 * time.Millisecond)
		holder()
	}()

	release, err := AcquireLockWait(context.Background(), path, 2*time.Second)
	if err != nil {
		t.Fatalf("AcquireLockWait: %v", err)
	}
	if release == nil {
		t.Fatal("AcquireLockWait returned a nil release")
	}
	release()
	<-released
}

// A lock held past the wait budget keeps the underlying flock contention
// error, not a context or deadline error invented by the wait loop.
func TestAcquireLockWaitFailsAfterDeadline(t *testing.T) {
	t.Parallel()
	path, _ := acquireHeld(t)

	_, err := AcquireLockWait(context.Background(), path, 150*time.Millisecond)
	if err == nil {
		t.Fatal("AcquireLockWait acquired a lock that stayed held")
	}
	if !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatalf("error = %v, want the flock contention error", err)
	}
}

// A holder that releases after the last scheduled poll but before the deadline
// must still let the waiter acquire: the deadline path makes one last attempt
// instead of returning the previous poll's contention error.
func TestAcquireLockWaitChecksOnceMoreAtDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		path, holder := acquireHeld(t)
		// The poll cadence is 25ms, so a 120ms budget puts the last scheduled
		// poll at 100ms and leaves a 20ms window before the deadline. Release
		// in the middle of that window on the bubble's fake clock.
		go func() {
			time.Sleep(110 * time.Millisecond)
			holder()
		}()

		release, err := AcquireLockWait(context.Background(), path, 120*time.Millisecond)
		if err != nil {
			t.Fatalf("AcquireLockWait missed a lock released before its deadline: %v", err)
		}
		release()
	})
}

func TestAcquireLockWaitReturnsContextError(t *testing.T) {
	t.Parallel()
	t.Run("already canceled", func(t *testing.T) {
		t.Parallel()
		path, _ := acquireHeld(t)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := AcquireLockWait(ctx, path, 10*time.Second)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
	})
	t.Run("canceled while waiting", func(t *testing.T) {
		t.Parallel()
		path, _ := acquireHeld(t)

		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(50*time.Millisecond, cancel)
		_, err := AcquireLockWait(ctx, path, 10*time.Second)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
	})
}

// A non-contention failure (here: the lock parent is a regular file) is a
// permanent refusal. It must not be retried for the whole budget.
func TestAcquireLockWaitDoesNotRetryNonContention(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(blocker, "hub.lock")

	done := make(chan error, 1)
	go func() {
		_, err := AcquireLockWait(context.Background(), path, 10*time.Second)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("AcquireLockWait succeeded through a blocking file")
		}
		if !errors.Is(err, syscall.ENOTDIR) {
			t.Fatalf("error = %v, want a non-contention path error", err)
		}
	case <-time.After(time.Second):
		t.Fatal("AcquireLockWait retried a non-contention error")
	}
}

// A non-positive wait keeps today's single nonblocking attempt.
func TestAcquireLockWaitNonPositiveFailsFast(t *testing.T) {
	t.Parallel()
	path, _ := acquireHeld(t)

	for _, wait := range []time.Duration{0, -time.Second} {
		done := make(chan error, 1)
		go func(wait time.Duration) {
			_, err := AcquireLockWait(context.Background(), path, wait)
			done <- err
		}(wait)
		select {
		case err := <-done:
			if !errors.Is(err, syscall.EWOULDBLOCK) {
				t.Fatalf("wait %v: error = %v, want the flock contention error", wait, err)
			}
		case <-time.After(time.Second):
			t.Fatalf("wait %v blocked instead of failing fast", wait)
		}
	}
}
