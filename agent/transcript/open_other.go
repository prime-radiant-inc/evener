//go:build !linux && !darwin

package transcript

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

const noFollowTranscript = 0

func (*IdleBatch) ArchiveIdle(context.Context, string, string, time.Time, func(func() error) error) (bool, error) {
	return false, errors.ErrUnsupported
}

func GuardRemoval(string) (func(), error) { return nil, errors.ErrUnsupported }

func HoldForPublication(string) (os.FileInfo, func(), error) {
	return nil, nil, errors.ErrUnsupported
}

func CheckForkOutput(string, string, int64) error { return errors.ErrUnsupported }

func ResumeFork(string, os.FileInfo, Header, []Entry, []schema.Turn, func() error) (*Writer, int, error) {
	return nil, 0, errors.ErrUnsupported
}

func pinFile(name string, info os.FileInfo) (*os.File, error) {
	if !os.SameFile(info, info) {
		return nil, nil
	}
	return os.Open(name)
}

func releasePin(pin *os.File) { _ = pin.Close() }

func createTranscript(fs afero.Fs, path string) (afero.File, *appendTail, error) {
	return createAppendTail(path, func() (afero.File, error) {
		return fs.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	})
}

func abortHeader(fs afero.Fs, f afero.File, tail *appendTail, path string) {
	_ = f.Close()
	tail.release()
	_ = fs.Remove(path)
}

func attachForResume(open func() (afero.File, error), _ string) (afero.File, *appendTail, error) {
	attachMu.Lock()
	defer attachMu.Unlock()
	return attachLocked(open, "open transcript for resume")
}

func openTranscriptAppendFile(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return nil, err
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
