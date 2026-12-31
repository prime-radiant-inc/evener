//go:build linux || darwin

package transcript

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"

	"github.com/spf13/afero"
	"golang.org/x/sys/unix"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
)

func openTranscriptDir(path string) (*os.File, error) {
	return os.OpenFile(filepath.Dir(path), os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
}

func checkTranscriptDir(dir *os.File) error {
	info, err := dir.Stat()
	if err != nil {
		return err
	}
	named, err := os.Lstat(dir.Name())
	if err != nil {
		return err
	}
	if !os.SameFile(info, named) {
		return errRetiredTranscript
	}
	return nil
}

// GuardRemoval excludes creates even when the transcript is absent. Never
// wait for a writer under the name claim. Keep both through the sweep.
func GuardRemoval(path string) (func(), error) {
	dir, err := openTranscriptDir(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	releaseName, err := schema.TryTranscriptName(path)
	if err != nil {
		return nil, err
	}
	var f *os.File
	release := sync.OnceFunc(func() {
		if f != nil {
			_ = lockTranscript(f, unix.LOCK_UN)
			_ = f.Close()
		}
		releaseName()
	})
	f, err = identifier.OpenRegularNoFollow(path)
	if err == nil {
		if err = lockTranscript(f, unix.LOCK_EX|unix.LOCK_NB); err == nil {
			_, err = currentTranscriptFile(f)
		}
	} else if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err == nil {
		err = checkTranscriptDir(dir)
	}
	if err == nil {
		// An active stager owns its cleanup and must not delay a delete.
		for _, name := range []string{idleStagePath(path), restoreStagePath(path)} {
			if err = idleStageCleanupError(discardIdleStageAt(dir, filepath.Base(name))); err != nil {
				break
			}
		}
	}
	if err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// Hidden names are outside both history discovery and ID-prefixed sweeps.
func idleStagePath(path string) string {
	return filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".idle-stage")
}

// A speculative stager can outlive its generation. Never make the first
// foreground restore contend for that stager's slot.
func restoreStagePath(path string) string {
	return filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".restore-stage")
}

// ReapIdleStage charges one attempt for an exact stage name, even if the slot
// is busy or has been replaced since discovery.
func ReapIdleStage(dir *os.File, name string) (bool, error) {
	stem, ok := strings.CutPrefix(name, ".")
	if !ok {
		return false, nil
	}
	id, _, _ := strings.Cut(stem, ".")
	if identifier.ValidateSessionID(id) != nil {
		return false, nil
	}
	base := id + schema.SessionTranscriptSuffix
	if name == restoreStagePath(base) {
		stateDir := filepath.Dir(dir.Name())
		if schema.SessionsDir(stateDir) != dir.Name() {
			return true, nil
		}
		if err := checkTranscriptDir(dir); err != nil {
			return true, idleStageCleanupError(err)
		}
		// A foreground restore owns its source exclusively before it can
		// create and lock the stage. Never steal the slot in that gap.
		src, err := openIdleEntry(dir, base)
		if err != nil {
			return true, idleStageCleanupError(err)
		}
		if src != nil {
			// Even a shared source lock would make a foreground removal
			// skip this session. Yield before that lock and drop it first.
			release, err := schema.TryPublishTranscript(stateDir, id)
			if err != nil {
				_ = src.Close()
				if errors.Is(err, schema.ErrTranscriptBusy) {
					return true, nil
				}
				return true, idleStageCleanupError(err)
			}
			defer release()
			defer func() { _ = src.Close() }()
			if err := shareTranscript(src, true); err != nil {
				return true, idleStageCleanupError(err)
			}
			defer func() { _ = unshareTranscript(src) }()
			if _, err := currentTranscriptFile(src); err != nil {
				return true, idleStageCleanupError(err)
			}
		}
	} else if name != idleStagePath(base) {
		return false, nil
	}
	return true, idleStageCleanupError(discardIdleStageAt(dir, name))
}

func idleStageCleanupError(err error) error {
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, errors.ErrUnsupported) ||
		errors.Is(err, os.ErrNotExist) || errors.Is(err, errRetiredTranscript) {
		return nil
	}
	return err
}

func discardIdleStage(name string) error {
	dir, err := openTranscriptDir(name)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return discardIdleStageAt(dir, filepath.Base(name))
}

// Refuse aliases before opening or locking anything. A missing entry is
// normal for both deleted sources and slots already retired by a stager.
func openIdleEntry(dir *os.File, name string) (*os.File, error) {
	defer runtime.KeepAlive(dir)
	fd := int(dir.Fd())
	var before, parent unix.Stat_t
	err := unix.Fstatat(fd, name, &before, unix.AT_SYMLINK_NOFOLLOW)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := unix.Fstat(fd, &parent); err != nil {
		return nil, err
	}
	if before.Dev != parent.Dev || before.Mode&unix.S_IFMT != unix.S_IFREG || before.Nlink != 1 || int(before.Uid) != os.Geteuid() {
		return nil, errors.ErrUnsupported
	}
	entry, err := unix.Openat(fd, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	var opened unix.Stat_t
	if err := unix.Fstat(entry, &opened); err != nil {
		_ = unix.Close(entry)
		return nil, err
	}
	if before.Dev != opened.Dev || before.Ino != opened.Ino {
		_ = unix.Close(entry)
		return nil, errRetiredTranscript
	}
	return os.NewFile(uintptr(entry), filepath.Join(dir.Name(), name)), nil
}

func discardIdleStageAt(dir *os.File, name string) error {
	f, err := openIdleEntry(dir, name)
	if f == nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if err := lockTranscript(f, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return err
	}
	defer func() { _ = lockTranscript(f, unix.LOCK_UN) }()
	if err := checkTranscriptDir(dir); err != nil {
		return err
	}
	defer runtime.KeepAlive(dir)
	return unlinkIdleStageAt(f, int(dir.Fd()), name)
}

func unlinkIdleStage(f *os.File) error {
	return unlinkIdleStageAt(f, unix.AT_FDCWD, f.Name())
}

func unlinkIdleStageAt(f *os.File, dirfd int, name string) error {
	info, err := currentTranscriptFile(f)
	if err != nil {
		return err
	}
	stat := info.Sys().(*syscall.Stat_t)
	if stat.Nlink != 1 || int(stat.Uid) != os.Geteuid() || info.Mode() != info.Mode().Perm() {
		return errors.ErrUnsupported
	}
	return unix.Unlinkat(dirfd, name, 0)
}

// HoldForPublication extends a fork writer's shared claim through checked
// Close and the metadata save that distinguishes a complete child from debris.
func HoldForPublication(path string) (os.FileInfo, func(), error) {
	f, err := openTranscriptAppendFile(path)
	if err != nil {
		return nil, nil, err
	}
	if err := shareTranscript(f, true); err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	release := sync.OnceFunc(func() {
		_ = unshareTranscript(f)
		_ = f.Close()
	})
	info, err := currentTranscriptFile(f)
	if err == nil {
		err = checkTranscriptTombstone(path)
	}
	if err != nil {
		release()
		return nil, nil, err
	}
	return info, release, nil
}

// CheckForkOutput runs under GuardRemoval. Another writer could have joined
// and closed during replay. Without receipts only a bare header is ours.
func CheckForkOutput(path, id string, entryBytes int64) error {
	f, err := identifier.OpenRegularNoFollow(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	line, complete, n, err := ReadLine(bufio.NewReader(io.LimitReader(f, info.Size()-entryBytes)), DefaultMaxLineBytes)
	if err != nil || !complete || info.Size()-n != entryBytes {
		return errors.Join(errArchiveSourceChanged, err)
	}
	h, err := DecodeHeader(line)
	if err != nil || h.SessionID != id {
		return errors.Join(errArchiveSourceChanged, err)
	}
	return nil
}

// ResumeFork opens an interrupted copy without the normal resume scan's
// truncation. The caller holds GuardRemoval through Close and publication, so
// no other writer can join this tail. Verify the entire prefix before touching
// the workspace, and verify the workspace before extending the prefix.
func ResumeFork(path string, expected os.FileInfo, header Header, prefix []Entry, deliveries []schema.Turn, recoverWorkspace func() error) (writer *Writer, copied int, err error) {
	f, err := openTranscriptAppendFile(path)
	if err != nil {
		return nil, 0, err
	}
	defer func() {
		if writer == nil {
			_ = f.Close()
		}
	}()

	if err := checkWriterFile(f, expected); err != nil {
		return nil, 0, err
	}
	info, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	stat := info.Sys().(*syscall.Stat_t)
	if stat.Nlink != 1 || int(stat.Uid) != os.Geteuid() || info.Size() != expected.Size() {
		return nil, 0, os.ErrExist
	}
	mismatch := errors.New("child transcript does not match the requested fork")
	r := bufio.NewReader(io.LimitReader(f, info.Size()))
	line, complete, offset, err := ReadLine(r, DefaultMaxLineBytes)
	if err != nil || !complete {
		return nil, 0, errors.Join(mismatch, err)
	}
	actual, err := DecodeHeader(line)
	if err != nil || actual.CreatedAt.IsZero() {
		return nil, 0, errors.Join(mismatch, err)
	}
	header.Kind, header.FormatVersion, header.CreatedAt = "header", FormatVersion, actual.CreatedAt
	want, err := json.Marshal(header)
	if err != nil || !bytes.Equal(line, want) {
		return nil, 0, errors.Join(mismatch, err)
	}
	var suffix []byte
	for offset < info.Size() {
		var turn schema.Turn
		switch {
		case copied < len(prefix):
			turn = prefix[copied].Turn
		case copied < len(prefix)+len(deliveries):
			// Only a complete delivery proves its minted identity and payload.
			line, complete, _, err = ReadLine(r, DefaultMaxLineBytes)
			if err != nil || !complete {
				return nil, 0, errors.Join(mismatch, err)
			}
			e, err := DecodeEntry(line)
			if err != nil || identifier.ValidateTurnID(e.Turn.TurnID) != nil || e.Turn.Timestamp.IsZero() {
				return nil, 0, errors.Join(mismatch, err)
			}
			turn = deliveries[copied-len(prefix)]
			turn.Timestamp = e.Turn.Timestamp
			stamp(&turn, e.Turn.TurnID, schema.TurnSpanDelivery)
		default:
			return nil, 0, mismatch
		}
		want, err := json.Marshal(Entry{Kind: "entry", Seq: copied, Turn: turn, MachineryFlagged: true})
		if err != nil {
			return nil, 0, err
		}
		if copied < len(prefix) {
			want = append(want, '\n')
			line = make([]byte, min(int64(len(want)), info.Size()-offset))
			if _, err := io.ReadFull(r, line); err != nil {
				return nil, 0, err
			}
			suffix = want[len(line):]
			want = want[:len(line)]
		} else {
			offset++ // ReadLine strips the delimiter.
		}
		if !bytes.Equal(line, want) {
			return nil, 0, mismatch
		}
		offset += int64(len(line))
		copied++
	}
	if end, err := f.Seek(0, io.SeekEnd); err != nil || end != offset {
		return nil, 0, errors.Join(mismatch, err)
	}
	if recoverWorkspace != nil {
		if err := recoverWorkspace(); err != nil {
			return nil, 0, err
		}
	}
	if len(suffix) != 0 {
		if _, err := f.Write(suffix); err != nil {
			return nil, 0, err
		}
		offset += int64(len(suffix))
	}
	if err := f.Sync(); err != nil {
		return nil, 0, err
	}
	tail := &appendTail{nextSeq: copied, nextOrdinal: uint64(copied), recordedLength: offset}
	return newWriterOnTail(afero.NewOsFs(), f, tail, header, 0), copied, nil
}
