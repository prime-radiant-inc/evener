//go:build darwin

package hub

import (
	"errors"
	"testing"

	"golang.org/x/sys/unix"
)

func nativeHandleTestVolume(fs *unix.Statfs_t) bool {
	return fs.Flags&unix.MNT_LOCAL != 0 && unix.ByteSliceToString(fs.Fstypename[:]) == "apfs"
}

func TestLegacyTranscriptHandlesDarwinStorage(t *testing.T) {
	for _, tc := range []struct {
		name  string
		flags uint32
		want  error
	}{
		{"hfs", unix.MNT_LOCAL, nil},
		{"apfs", 0, nil},
		{"apfs", unix.MNT_LOCAL, unix.EBADF},
	} {
		fs := unix.Statfs_t{Flags: tc.flags}
		copy(fs.Fstypename[:], tc.name)
		// Only supported volumes should reach the kernel with this invalid descriptor.
		if clear, err := checkLegacyTranscriptFD(^uintptr(0), &fs); clear || !errors.Is(err, tc.want) {
			t.Errorf("%s flags=%#x: clear=%t, err=%v, want false, %v", tc.name, tc.flags, clear, err, tc.want)
		}
	}
}
