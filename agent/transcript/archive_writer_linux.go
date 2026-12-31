package transcript

import (
	"os"

	"golang.org/x/sys/unix"
)

func shareTranscript(f *os.File, try bool) error {
	how := unix.LOCK_SH
	if try {
		how |= unix.LOCK_NB
	}
	return lockTranscript(f, how)
}

func unshareTranscript(f *os.File) error {
	return lockTranscript(f, unix.LOCK_UN)
}
