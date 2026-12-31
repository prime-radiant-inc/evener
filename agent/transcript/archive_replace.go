//go:build linux || darwin

package transcript

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/identifier"
)

// ErrIdleRecordTooLarge marks a record that exceeds the idle archive limit.
// It wraps ErrLineTooLong.
var ErrIdleRecordTooLarge = fmt.Errorf("idle archive record limit: %w", ErrLineTooLong)

// ArchiveIdle stages a settled history without holding up the foreground.
// The caller must validate the family before staging and run publish under
// its nonblocking admission, owner and metadata claims. An uncalled publish
// leaves the original authoritative. The bool reports an actual rename, even
// if a subsequent durability barrier failed.
func (scratch *IdleBatch) ArchiveIdle(ctx context.Context, path, session string, before time.Time, admit func(publish func() error) error) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if admit == nil {
		return false, errors.ErrUnsupported
	}
	f, err := openTranscriptAppendFile(path)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	info, err := currentTranscriptFile(f)
	if err != nil {
		return false, err
	}
	if ok, err := idleCandidate(f, info, before); err != nil || !ok {
		return false, err
	}
	src := io.NewSectionReader(f, 0, info.Size())
	digest := sha256.New()
	scan := &idleScanReader{ctx: ctx, src: io.TeeReader(src, digest)}
	scratch.prepare(src.Size())
	result, err := scanTranscript(ctx, scan, idleMaxRecord, nil, LineBuffer{buf: scratch.line})
	if err != nil || result.TornTail {
		return false, err
	}
	if session == "" || result.Header.SessionID != session {
		return false, &SessionIDMismatchError{HeaderSessionID: result.Header.SessionID, RequestedSessionID: session}
	}
	return replaceIdle(ctx, f, info, nil, digest.Sum(nil), admit, scratch)
}

// IdleCandidate screens scheduled work without scanning records. Defer files
// with at most 4 KiB allocated to save attempts for larger histories.
// ArchiveIdle independently checks eligibility and measures actual savings.
func IdleCandidate(path string, before time.Time) (bool, error) {
	// A path observation can only skip work. The opened file must still
	// qualify independently if the name changes during the inspection.
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return false, &os.PathError{Op: "lstat", Path: path, Err: err}
	}
	if st.Mode&unix.S_IFMT == unix.S_IFREG {
		if st.Blocks <= 4096/512 || !time.Unix(st.Mtim.Unix()).Before(before) {
			return false, nil
		}
	}
	f, err := identifier.OpenRegularNoFollow(path)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	return idleCandidate(f, info, before)
}

func idleCandidate(f *os.File, info os.FileInfo, before time.Time) (bool, error) {
	if info.Size() == 0 || info.Size() >= archiveMaxLogicalSize || !info.ModTime().Before(before) ||
		time.Since(info.ModTime()) < time.Hour || info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return false, nil
	}
	if err := checkTranscriptTombstone(f.Name()); err != nil {
		return false, err
	}
	if cold, err := hasArchiveHeader(f); cold || err != nil {
		return false, err
	}
	// No recovery or backwards scan through an unbounded torn record.
	var last [1]byte
	if _, err := f.ReadAt(last[:], info.Size()-1); err != nil {
		return false, err
	}
	return last[0] == '\n', nil
}

// Native reads drain long records to distinguish them from a torn tail.
// The final newline is known here, so stop at the first oversized fragment.
type idleScanReader struct {
	ctx  context.Context
	src  io.Reader
	line int
}

func (r *idleScanReader) Read(buf []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := r.src.Read(buf)
	for p := buf[:n]; len(p) > 0; {
		line, rest, complete := bytes.Cut(p, []byte{'\n'})
		r.line += len(line)
		if r.line > idleMaxRecord {
			if err != nil && err != io.EOF {
				return 0, err
			}
			return 0, ErrIdleRecordTooLarge
		}
		if complete {
			r.line = 0
		}
		p = rest
	}
	return n, err
}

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
	ctx := context.Background()
	src := io.NewSectionReader(a, 0, a.size)
	if err := checkArchiveSession(src, session); err != nil {
		return err
	}
	if _, err := replaceIdle(ctx, f, info, a, nil, nil, &IdleBatch{size: a.size}); err != nil {
		return err
	}
	// Resume must reopen the now-plain name and join its current append tail.
	return errRetiredTranscript
}

// For a restore the source is already exclusive. For compression the digest
// binds the checked native scan to the verified stage and the final reread.
func replaceIdle(ctx context.Context, f *os.File, source os.FileInfo, cold *archiveReader, digest []byte, admit func(func() error) error, scratch *IdleBatch) (published bool, err error) {
	dir, err := openTranscriptDir(f.Name())
	if err != nil {
		return false, err
	}
	defer func() { _ = dir.Close() }()
	if err := checkWriterFile(f, source); err != nil {
		return false, err
	}
	restore := cold != nil
	name := idleStagePath(f.Name())
	if restore {
		name = restoreStagePath(f.Name())
	}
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
	var frames []archiveEntry
	if restore {
		frames = cold.frames
		if err := reserveIdleRestore(dst, cold.size); err != nil {
			return false, err
		}
		// The reader is private to this restore. Write each verified block
		// directly, including any block already decoded to read the header.
		for i := range frames {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			if err := cold.decodeFrame(i); err != nil {
				return false, err
			}
			if _, err := dst.Write(cold.block); err != nil {
				return false, err
			}
			if i == 0 {
				// The final decoded block can have a smaller capacity.
				scratch.block = cold.block
			}
		}
		cold.resetCache()
	} else if err := scratch.encode(ctx, dst, io.NewSectionReader(f, 0, source.Size())); err != nil {
		return false, err
	}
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
	if !restore && stage.Sys().(*syscall.Stat_t).Blocks >= source.Sys().(*syscall.Stat_t).Blocks {
		return false, nil
	}
	if err := verifyIdleMetadata(f, dst, source); err != nil {
		return false, err
	}
	if err := verifyIdleStage(ctx, name, stage, digest, frames, scratch); err != nil {
		return false, err
	}
	publish := func() error {
		if !restore {
			if err := lockTranscript(f, unix.LOCK_EX|unix.LOCK_NB); err != nil {
				if errors.Is(err, unix.EWOULDBLOCK) {
					return nil
				}
				return err
			}
			defer func() { _ = lockTranscript(f, unix.LOCK_UN) }()
			if err := checkIdleDigest(ctx, f, source.Size(), digest, errArchiveSourceChanged); err != nil {
				return err
			}
		}
		published, err = publishIdleStage(ctx, dir, f, dst, source, stage)
		if published {
			// Admission ends when publish returns. A waiting deletion must
			// find neither generation still locked by the converter.
			err = errors.Join(err, lockTranscript(dst, unix.LOCK_UN))
		}
		return err
	}
	if restore {
		err = publish()
	} else {
		err = admit(publish)
	}
	return published, err
}

func verifyIdleStage(ctx context.Context, name string, stage os.FileInfo, digest []byte, frames []archiveEntry, scratch *IdleBatch) error {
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
	archive, compressed := h.(*archivedHistory)
	if compressed == (frames != nil) || !os.SameFile(stage, info) {
		return ErrArchiveRead
	}
	info, err = h.Stat()
	if err != nil {
		return err
	}
	if info.Size() != scratch.size {
		return ErrArchiveRead
	}
	if compressed {
		// This private handle has not been read or shared. The decoder
		// overwrites both buffers with the reopened stage's own bytes.
		a := archive.reader()
		a.block, a.compressed = scratch.block, scratch.compressed
		return checkIdleDigest(ctx, h, scratch.size, digest, ErrArchiveRead)
	}
	// The source table binds each digest to its logical position and size.
	for i, frame := range frames {
		if err := ctx.Err(); err != nil {
			return err
		}
		off := int64(i) * archiveFrameSize
		block := scratch.block[:min(archiveFrameSize, scratch.size-off)]
		if _, err := h.ReadAt(block, off); err != nil {
			return err
		}
		if sha256.Sum256(block) != frame.digest {
			return ErrArchiveRead
		}
	}
	return nil
}

func checkIdleDigest(ctx context.Context, r io.ReaderAt, size int64, digest []byte, mismatch error) error {
	h := sha256.New()
	buf := make([]byte, 64<<10)
	for off := int64(0); off < size; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := min(int64(len(buf)), size-off)
		if _, err := r.ReadAt(buf[:n], off); err != nil {
			return err
		}
		_, _ = h.Write(buf[:n])
		off += n
	}
	if !bytes.Equal(h.Sum(nil), digest) {
		return mismatch
	}
	return nil
}

// Process-cut tests stop a real publisher immediately on either side of rename.
var idlePublicationBarrier func(dir *os.File, published bool)

func publishIdleStage(ctx context.Context, dir, src, dst *os.File, source, stage os.FileInfo) (bool, error) {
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
	if err := ctx.Err(); err != nil {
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
