//go:build linux || darwin

package transcript

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/identifier"
)

func restoreIdle(f *os.File, session string) error {
	// Two resumed writers must drop their shared claims before waiting.
	if err := unshareTranscript(f); err != nil {
		return err
	}
	if err := lockTranscript(f, unix.LOCK_EX); err != nil {
		return err
	}
	defer func() { _ = lockTranscript(f, unix.LOCK_UN) }()
	info, err := currentTranscriptFile(f)
	if err != nil {
		return err
	}
	if err := checkTranscriptTombstone(f.Name()); err != nil {
		return err
	}
	a, err := readArchive(f, info.Size())
	if err != nil {
		return err
	}
	defer a.resetCache()
	src := io.NewSectionReader(a, 0, a.size)
	if err := checkArchiveSession(src, session); err != nil {
		return err
	}
	if _, err := restoreArchive(f, info, a); err != nil {
		return err
	}
	// Resume must reopen the now-plain name and join its current append tail.
	return errRetiredTranscript
}

func restoreArchive(f *os.File, source os.FileInfo, cold *archiveReader) (published bool, err error) {
	dir, err := openTranscriptDir(f.Name())
	if err != nil {
		return false, err
	}
	defer func() { _ = dir.Close() }()
	if err := checkWriterFile(f, source); err != nil {
		return false, err
	}
	name := restoreStagePath(f.Name())
	if err := discardIdleStage(name); err != nil {
		return false, err
	}
	base := filepath.Base(name)
	cloned, err := cloneIdleStage(f, dir, base, source)
	if err != nil {
		return false, err
	}
	flags := unix.O_RDWR | unix.O_NOFOLLOW | unix.O_CLOEXEC | unix.O_NONBLOCK
	if !cloned {
		flags |= unix.O_CREAT | unix.O_EXCL
	}
	fd, err := unix.Openat(int(dir.Fd()), base, flags, 0600)
	if err != nil {
		return false, err
	}
	dst := os.NewFile(uintptr(fd), name)
	defer func() { err = errors.Join(err, dst.Close()) }()
	if err := lockTranscript(dst, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return false, err
	}
	if _, err := currentTranscriptFile(dst); err != nil {
		return false, err
	}
	defer func() {
		if !published {
			err = errors.Join(err, unlinkIdleStage(dst))
		}
	}()
	if err := prepareIdleMetadata(f, dst, source); err != nil {
		return false, err
	}
	if cloned {
		if err := dst.Truncate(0); err != nil {
			return false, err
		}
	}
	var scratch []byte
	if err := reserveIdleRestore(dst, cold.size); err != nil {
		return false, err
	}
	// The reader is private to this restore. Write each verified block
	// directly, including any block already decoded to read the header.
	for i := range cold.frames {
		if err := cold.decodeFrame(i); err != nil {
			return false, err
		}
		if _, err := dst.Write(cold.block); err != nil {
			return false, err
		}
		if i == 0 {
			// The final decoded block can have a smaller capacity.
			scratch = cold.block
		}
	}
	cold.resetCache()
	if err := finishIdleMetadata(dst, source); err != nil {
		return false, err
	}
	if err := dst.Sync(); err != nil {
		return false, err
	}
	stage, err := currentTranscriptFile(dst)
	if err != nil {
		return false, err
	}
	if err := verifyIdleMetadata(f, dst, source); err != nil {
		return false, err
	}
	if err := verifyIdleStage(name, stage, cold, scratch); err != nil {
		return false, err
	}
	return publishIdleStage(dir, f, dst, source, stage)
}

func verifyIdleStage(name string, stage os.FileInfo, cold *archiveReader, scratch []byte) error {
	f, err := identifier.OpenRegularNoFollow(name)
	if err != nil {
		return err
	}
	h, err := OpenHistoryFile(f, nil)
	if err != nil {
		return err
	}
	defer func() { _ = h.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if _, compressed := h.(*archivedHistory); compressed || !os.SameFile(stage, info) {
		return ErrArchiveRead
	}
	info, err = h.Stat()
	if err != nil {
		return err
	}
	if info.Size() != cold.size {
		return ErrArchiveRead
	}
	// The source table binds each digest to its logical position and size.
	for i, frame := range cold.frames {
		off := int64(i) * archiveFrameSize
		block := scratch[:min(archiveFrameSize, cold.size-off)]
		if _, err := h.ReadAt(block, off); err != nil {
			return err
		}
		if sha256.Sum256(block) != frame.digest {
			return ErrArchiveRead
		}
	}
	return nil
}

// Process-cut tests stop a real publisher immediately on either side of rename.
var idlePublicationBarrier func(dir *os.File, published bool)

func publishIdleStage(dir, src, dst *os.File, source, stage os.FileInfo) (bool, error) {
	if err := checkWriterFile(src, source); err != nil {
		return false, err
	}
	if err := verifyIdleMetadata(src, dst, source); err != nil {
		return false, err
	}
	current, err := currentTranscriptFile(dst)
	if err != nil {
		return false, err
	}
	if current.Size() != stage.Size() || idleChangeTime(current.Sys().(*syscall.Stat_t)) != idleChangeTime(stage.Sys().(*syscall.Stat_t)) {
		return false, ErrArchiveRead
	}
	if err := src.Sync(); err != nil {
		return false, err
	}
	if err := dir.Sync(); err != nil {
		return false, err
	}
	if err := checkTranscriptDir(dir); err != nil {
		return false, err
	}
	if idlePublicationBarrier != nil {
		idlePublicationBarrier(dir, false)
	}
	fd := int(dir.Fd())
	if err := unix.Renameat(fd, filepath.Base(dst.Name()), fd, filepath.Base(src.Name())); err != nil {
		return false, err
	}
	if idlePublicationBarrier != nil {
		idlePublicationBarrier(dir, true)
	}
	if err := dir.Sync(); err != nil {
		return true, fmt.Errorf("%w: %w", fsatomic.ErrPublished, err)
	}
	return true, nil
}
