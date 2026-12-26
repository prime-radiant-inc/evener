//go:build linux

package sandbox

import (
	"errors"
	"io/fs"
	"testing"

	"golang.org/x/sys/unix"
)

// TestOpenBeneathRetriesAnInterruptedOpen: an openat2 interrupted by a signal is
// retried, so the caller sees the open's real outcome.
func TestOpenBeneathRetriesAnInterruptedOpen(t *testing.T) {
	orig := openat2
	t.Cleanup(func() { openat2 = orig })
	calls := 0
	openat2 = func(int, string, *unix.OpenHow) (int, error) {
		calls++
		if calls == 1 {
			return -1, unix.EINTR
		}
		return -1, fs.ErrNotExist
	}
	if _, err := OpenBeneath(-1, "missing", unix.O_RDONLY, 0); !errors.Is(err, fs.ErrNotExist) || calls != 2 {
		t.Fatalf("OpenBeneath = %v after %d calls, want ErrNotExist after a retry", err, calls)
	}
}
