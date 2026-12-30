package transcript

import (
	"os"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/schema"
)

// Darwin flock and byte locks interact, so local handles share byte zero and
// leave byte one to the append tail. A publisher claims the entire file.
func shareTranscript(f *os.File, try bool) error {
	return schema.LockTranscriptByte(f, 0, unix.F_RDLCK, !try)
}

func unshareTranscript(f *os.File) error {
	return schema.LockTranscriptByte(f, 0, unix.F_UNLCK, false)
}
