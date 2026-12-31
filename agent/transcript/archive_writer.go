//go:build linux || darwin

package transcript

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/spf13/afero"
	"github.com/spf13/afero/mem"
	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/identifier"
)

const noFollowTranscript = unix.O_NOFOLLOW

var errRetiredTranscript = errors.New("transcript replaced during open")

// An exclusive whole-file lock excludes every writer. The separate byte-one
// claim prevents two processes from allocating sequence numbers independently.
// Both locks belong to open descriptions, so closing an unrelated reader does
// not drop them. No kernel wait is allowed under the local tail registry.
func pinFile(name string, info os.FileInfo) (*os.File, error) {
	if _, memory := info.(*mem.FileInfo); memory {
		return nil, nil
	}
	pin, err := openTranscriptAppendFile(name)
	if err != nil {
		return nil, err
	}
	if err = shareTranscript(pin, true); err == nil {
		err = schema.LockTranscriptByte(pin, 1, unix.F_WRLCK, false)
	}
	if err == nil {
		err = checkWriterFile(pin, info)
	}
	if err != nil {
		releasePin(pin)
		return nil, err
	}
	return pin, nil
}

// The pin never writes. A concurrent fork may still have a copy when
// the last writer closes, so explicitly drop both claims on this description.
func releasePin(pin *os.File) {
	_ = schema.LockTranscriptByte(pin, 1, unix.F_UNLCK, false)
	_ = unshareTranscript(pin)
	_ = pin.Close()
}

func lockTranscript(f *os.File, how int) error {
	for {
		if err := unix.Flock(int(f.Fd()), how); err != unix.EINTR {
			return err
		}
	}
}

func checkTranscriptTombstone(path string) error {
	base, ok := strings.CutSuffix(path, schema.SessionTranscriptSuffix)
	if !ok {
		return nil
	}
	_, err := os.Lstat(base + schema.SessionMetaTombstoneSuffix)
	if err == nil {
		return schema.ErrSessionDeleted
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func currentTranscriptFile(f *os.File) (os.FileInfo, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	named, err := os.Lstat(f.Name())
	if err != nil {
		return nil, err
	}
	if !named.Mode().IsRegular() {
		return nil, identifier.ErrNotRegularFile
	}
	if !os.SameFile(info, named) {
		return nil, errRetiredTranscript
	}
	return info, nil
}

func checkWriterFile(f *os.File, opened os.FileInfo) error {
	info, err := currentTranscriptFile(f)
	if err != nil {
		return err
	}
	if !os.SameFile(info, opened) {
		return errRetiredTranscript
	}
	return checkTranscriptTombstone(f.Name())
}

// Hold this name against removal until the newly created file is pinned.
// O_EXCL also refuses a dangling symlink at the destination.
func createTranscript(fs afero.Fs, path string) (afero.File, *appendTail, error) {
	parent := filepath.Dir(path)
	info, err := fs.Stat(parent)
	if err != nil {
		return nil, nil, err
	}
	create := func() (afero.File, error) {
		return fs.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	}
	if _, memory := info.(*mem.FileInfo); memory {
		return createAppendTail(path, create)
	}
	dir, err := os.Open(parent)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = dir.Close() }()
	if opened, err := dir.Stat(); err != nil || !os.SameFile(info, opened) {
		return nil, nil, errRetiredTranscript
	}
	release, err := schema.TryTranscriptName(path)
	if err != nil {
		return nil, nil, err
	}
	defer release()
	if named, err := os.Stat(parent); err != nil || !os.SameFile(info, named) {
		return nil, nil, errRetiredTranscript
	}
	if err := checkTranscriptTombstone(path); err != nil {
		return nil, nil, err
	}
	return registerCreation(path, func() (afero.File, *appendTail, error) {
		f, err := create()
		if err != nil {
			return nil, nil, fmt.Errorf("create transcript file: %w", err)
		}
		tail, err := attachFile(f)
		if err != nil {
			if !errors.Is(err, unix.EWOULDBLOCK) {
				discardUnpinnedCreation(dir, filepath.Base(path), f)
			}
			_ = f.Close()
			return nil, nil, err
		}
		return f, tail, nil
	})
}

// Both the name claim and attachMu are still held. The exclusive creator's
// open handle prevents inode reuse even when no descriptor is left for a pin.
func discardUnpinnedCreation(dir *os.File, name string, f afero.File) {
	info, err := f.Stat()
	if err != nil || info.Size() != 0 {
		return
	}
	created, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	var named unix.Stat_t
	fd := int(dir.Fd())
	if err := unix.Fstatat(fd, name, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil ||
		named.Dev != created.Dev || named.Ino != created.Ino || named.Size != 0 ||
		named.Mode&unix.S_IFMT != unix.S_IFREG || named.Nlink != 1 || int(named.Uid) != os.Geteuid() {
		return
	}
	_ = unix.Unlinkat(fd, name, 0)
}

// A local opener can join and even close between the header write and a
// failing sync. Only a sole creator with no recorded prefix can retire it.
func abortHeader(fs afero.Fs, f afero.File, tail *appendTail, path string) {
	attachMu.Lock()
	defer attachMu.Unlock()
	defer tail.release()
	_ = f.Close()
	if tail.pin != nil {
		openTails.mu.Lock()
		sole := tail.refs == 1
		openTails.mu.Unlock()
		if !sole || tail.recordedLength != 0 {
			return
		}
		if _, err := currentTranscriptFile(tail.pin); err != nil {
			return
		}
	}
	_ = fs.Remove(path)
}

// Keep the original handle for scan, repair and append. A wrapper may hide
// the descriptor, but must identify the same file through its Stat and Name.
func attachForResume(open func() (afero.File, error), session string) (afero.File, *appendTail, error) {
	// Allow a racing archive and restore, but bound a persistently unstable name.
	for range 4 {
		f, err := open()
		if err != nil {
			return nil, nil, fmt.Errorf("open transcript for resume: %w", err)
		}
		tail, err := claimForResume(f, session)
		if err == nil {
			return f, tail, nil
		}
		_ = f.Close()
		if !errors.Is(err, errRetiredTranscript) {
			return nil, nil, err
		}
	}
	return nil, nil, errRetiredTranscript
}

func claimForResume(f afero.File, session string) (*appendTail, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	native, ok := f.(*os.File)
	if !ok {
		if _, memory := info.(*mem.FileInfo); memory {
			return &appendTail{}, nil
		}
		if !os.SameFile(info, info) {
			return nil, fmt.Errorf("cannot identify wrapped transcript %s", f.Name())
		}
		native, err = openTranscriptAppendFile(f.Name())
		if err != nil {
			return nil, err
		}
		defer func() { _ = native.Close() }()
	}
	if err := shareTranscript(native, false); err != nil {
		return nil, err
	}
	// For a plain file the tail's pin takes over before this claim ends.
	defer func() { _ = unshareTranscript(native) }()
	if err := checkWriterFile(native, info); err != nil {
		return nil, err
	}
	archived, err := hasArchiveHeader(native)
	// Never claim the sequence byte from a creator still writing its header.
	// Let the native scan diagnose nonempty, incomplete JSONL before repair.
	if errors.Is(err, ErrMissingHeader) || (err != nil && !errors.Is(err, ErrUnsupportedFormat)) {
		return nil, err
	}
	if archived {
		return nil, restoreIdle(native, session)
	}
	// A prior restorer may have died between rename and directory sync.
	if err := fsatomic.SyncDir(filepath.Dir(native.Name())); err != nil {
		return nil, err
	}
	attachMu.Lock()
	defer attachMu.Unlock()
	if err := checkWriterFile(native, info); err != nil {
		return nil, err
	}
	return acquireAppendTail(f.Name(), info)
}
