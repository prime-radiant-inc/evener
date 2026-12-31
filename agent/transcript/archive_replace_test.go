//go:build linux || darwin

package transcript

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/transcript/internal/archivefixture"
)

func TestIdleRestoreLargeHeader(t *testing.T) {
	path, history := idleProcessFixture(t)
	plain := append(bytes.Repeat([]byte{32}, 8<<20), history...)
	archivefixture.Replace(t, path, plain)
	w, _, err := OpenWriterForSession(path, sharedFileHeader.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(idleBytes(t, path), plain) {
		t.Fatal("restore changed physical bytes")
	}
}

func idleProcessFixture(t *testing.T) (string, []byte) {
	t.Helper()
	w, path := newRecordWriter(t)
	idleRecord(t, w, strings.Repeat("a", 128<<10))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	ageIdleFile(t, path)
	return path, idleBytes(t, path)
}

func ageIdleFile(t *testing.T, path string) {
	t.Helper()
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

func idleStat(t *testing.T, path string) os.FileInfo {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

func idleLogicalBytes(t *testing.T, path string) []byte {
	t.Helper()
	h, err := OpenHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	data, err := io.ReadAll(h)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestIdleRestoreStageVerification(t *testing.T) {
	_, history := idleProcessFixture(t)
	header, record, _ := bytes.Cut(history, []byte{'\n'})
	plain := bytes.Repeat([]byte{'\n'}, 2*archiveFrameSize+137)
	copy(plain, header)
	copy(plain[archiveFrameSize:], record)
	body := archivefixture.Encode(t, plain)
	a, err := readArchive(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	dst := writeTestArchiveFile(t, plain)
	scratch := make([]byte, archiveFrameSize)
	verify := func() error {
		return verifyIdleStage(dst.Name(), idleStat(t, dst.Name()), a, scratch)
	}
	if err := verify(); err != nil {
		t.Fatal(err)
	}
	write := func(data []byte, off int) {
		t.Helper()
		if _, err := dst.WriteAt(data, int64(off)); err != nil {
			t.Fatal(err)
		}
	}
	last := len(plain) - 1
	write([]byte{plain[last] ^ 1}, last)
	if err := verify(); !errors.Is(err, ErrArchiveRead) {
		t.Fatalf("damaged short frame: %v", err)
	}
	write(plain[last:], last)
	write(plain[archiveFrameSize:2*archiveFrameSize], 0)
	write(plain[:archiveFrameSize], archiveFrameSize)
	if err := verify(); !errors.Is(err, ErrArchiveRead) {
		t.Fatalf("reordered frames: %v", err)
	}
}

func seedArchive(t *testing.T, path string) {
	t.Helper()
	archivefixture.Replace(t, path, idleBytes(t, path))
}
func TestIdleRestoreOffsets(t *testing.T) {
	path, plain := idleProcessFixture(t)
	before := idleStat(t, path)
	seedArchive(t, path)
	cold := idleStat(t, path)
	if cold.Size() >= before.Size() || !cold.ModTime().Equal(before.ModTime()) || !bytes.Equal(idleLogicalBytes(t, path), plain) {
		t.Fatalf("archive: %d -> %d", before.Size(), cold.Size())
	}
	w, _, ranges, err := openWriter(path, sharedFileHeader.SessionID, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if len(ranges) != 1 || ranges[0].Offset+ranges[0].Length != int64(len(plain)) || !bytes.Equal(idleBytes(t, path), plain) {
		t.Fatal("wrong restored range or contents")
	}
	if idleRecord(t, w, "late").Offset != int64(len(plain)) {
		t.Fatal("lost append boundary")
	}
}
