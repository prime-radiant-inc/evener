//go:build darwin

package hub

import "golang.org/x/sys/unix"

func nativeHandleTestVolume(fs *unix.Statfs_t) bool {
	return fs.Flags&unix.MNT_LOCAL != 0 && unix.ByteSliceToString(fs.Fstypename[:]) == "apfs"
}
