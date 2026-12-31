package transcript

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/schema"
)

const idleMaxRecord = 8 << 20

// History exposes JSONL bytes and offsets on one open generation. A rename
// leaves existing readers on that generation until they close it.
type History interface {
	io.ReadCloser
	io.ReaderAt
	io.Seeker
	Stat() (os.FileInfo, error)
}

// OpenHistory opens a native or archived transcript without materializing it.
func OpenHistory(path string) (History, error) {
	return OpenHistoryFile(os.Open(path))
}

// OpenHistoryFile accepts the result of an open, including confined opens.
// It closes the file on failure; on success the caller closes the History.
func OpenHistoryFile(f *os.File, err error) (History, error) {
	if err != nil {
		return nil, err
	}
	h, err := historyFromFile(f)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	archive, ok := h.(*archivedHistory)
	if !ok {
		return h, nil
	}
	session, named := strings.CutSuffix(filepath.Base(f.Name()), schema.SessionTranscriptSuffix)
	if !named || session == "" {
		return h, nil
	}
	// Verify the opened generation without advancing the caller's cursor.
	src := io.NewSectionReader(archive, 0, archive.Size())
	if err := checkArchiveSession(src, session); err != nil {
		_ = archive.Close()
		return nil, archiveReadError(err)
	}
	return h, nil
}

func checkArchiveSession(src io.Reader, session string) error {
	header, err := ReadHeader(context.Background(), bufio.NewReader(src), DefaultMaxLineBytes)
	if err != nil {
		return err
	}
	if session != "" && header.SessionID != session {
		return &SessionIDMismatchError{HeaderSessionID: header.SessionID, RequestedSessionID: session}
	}
	return nil
}

func historyFromFile(f *os.File) (History, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	// Attention can also read a pipe. Only regular files can be archives.
	if !info.Mode().IsRegular() {
		return f, nil
	}
	archived, err := hasArchiveHeader(f)
	if err != nil {
		return nil, err
	}
	if !archived {
		return f, nil
	}
	src, err := openArchive(f, info.Size())
	if err != nil {
		return nil, err
	}
	return &archivedHistory{src, f}, nil
}

func hasArchiveHeader(f *os.File) (bool, error) {
	var prefix [16]byte
	n, err := f.ReadAt(prefix[:], 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	if n == 0 {
		return false, errors.Join(ErrUnsupportedFormat, ErrMissingHeader)
	}
	magic := binary.LittleEndian.AppendUint32(nil, archiveMagic)
	if bytes.HasPrefix(prefix[:n], magic) {
		return true, nil
	}
	// The skippable frame length contains a raw NUL, which is never
	// valid JSONL. Reject damaged magic before any plain-tail repair.
	if bytes.HasPrefix(magic, prefix[:n]) || bytes.IndexByte(prefix[:n], 0) >= 0 {
		return false, ErrArchiveRead
	}
	// Native readers skip blank lines and validate the full header. The
	// offline upgrader also needs to inspect historical JSON headers.
	if p := bytes.TrimSpace(prefix[:n]); len(p) > 0 && p[0] != '{' {
		return false, ErrUnsupportedFormat
	}
	return false, nil
}

// StatHistory reports logical size and the opened file's physical identity.
// A metadata probe needs only the archive table, not a decoded frame.
func StatHistory(path string) (os.FileInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	h, err := historyFromFile(f)
	// Search must see a changed stamp even when a plain file becomes empty
	// or unreadable by the transcript parser. Archive damage is a read error.
	if errors.Is(err, ErrUnsupportedFormat) && !errors.Is(err, ErrArchiveRead) {
		return f.Stat()
	}
	if err != nil {
		return nil, err
	}
	return h.Stat()
}

type archivedHistory struct {
	*io.SectionReader
	file *os.File
}

func (h *archivedHistory) reader() *archiveReader {
	src, _, _ := h.Outer()
	return src.(*archiveReader)
}

// ReleaseArchiveBuffers drops an idle history's decoder and frame buffers
// without closing the file or invalidating its frame table. Plain files need
// no cleanup.
func ReleaseArchiveBuffers(r io.ReaderAt) {
	h, ok := r.(*archivedHistory)
	if !ok {
		return
	}
	a := h.reader()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.resetCache()
}

func (h *archivedHistory) Close() error {
	a := h.reader()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.resetCache()
	return h.file.Close()
}

func (h *archivedHistory) Stat() (os.FileInfo, error) {
	info, err := h.file.Stat()
	if err != nil {
		return nil, err
	}
	return historyInfo{info, h.Size(), h.reader().digest}, nil
}

// Sys still describes the on-disk file for index and checkpoint identity.
type historyInfo struct {
	os.FileInfo
	length int64
	digest [archiveDigestSize]byte
}

func (s historyInfo) Size() int64 { return s.length }

// ArchiveDigest returns the verified table digest for an archived history.
// Plain histories have no sealed generation and return an empty string.
func ArchiveDigest(info os.FileInfo) string {
	if s, ok := info.(historyInfo); ok {
		return hex.EncodeToString(s.digest[:])
	}
	return ""
}
