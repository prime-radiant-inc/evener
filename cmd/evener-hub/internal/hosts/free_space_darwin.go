//go:build darwin

package hosts

import "golang.org/x/sys/unix"

// StateRootFreeSpace reports the free bytes available to an unprivileged
// process on the filesystem carrying path. It is the free-space half of
// evener/host/running's health predicate: the unprivileged-available block
// count (f_bavail), never the free-reserved count (f_bfree). Darwin's statfs
// has no fragment-size field, and its f_bsize is the block size the counts are
// expressed in, so the available bytes are f_bavail * f_bsize there.
func StateRootFreeSpace(path string) (uint64, error) {
	var stat unix.Statfs_t
	if err := unix.Statfs(path, &stat); err != nil {
		return 0, err
	}
	if stat.Bsize == 0 {
		return 0, unix.EINVAL
	}
	return stat.Bavail * uint64(stat.Bsize), nil
}
