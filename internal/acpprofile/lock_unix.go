//go:build linux || darwin

package acpprofile

import (
	"os"

	"golang.org/x/sys/unix"
)

func lockRegistry(f *os.File) error {
	for {
		err := unix.Flock(int(f.Fd()), unix.LOCK_EX)
		if err != unix.EINTR {
			return err
		}
	}
}
