//go:build darwin || linux

package transcript

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
	"primeradiant.com/evener/identifier"
)

func openTranscriptAppendFile(path string) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	if file == nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("open transcript target %q", path)
	}
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, fmt.Errorf("transcript target %q is %w", path, identifier.ErrNotRegularFile)
	}
	return file, nil
}
