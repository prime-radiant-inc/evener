// Package archivefixture builds synthetic archives for transcript tests only.
package archivefixture

import (
	"crypto/sha256"
	"encoding/binary"
	"os"
	"testing"

	"github.com/klauspost/compress/zstd"
)

const (
	testArchiveMagic       = 0x184d2a50
	testArchiveTag         = "EVENERAR"
	testArchiveVersion     = 1
	testArchiveHeader      = 32
	testArchiveEntry       = 4 + sha256.Size
	testArchiveDigest      = sha256.Size
	archiveFixtureFrameLen = 4 << 20
)

type Entry struct {
	CompressedLength uint32
	DecodedDigest    [sha256.Size]byte
}

func Build(logical uint64, entries []Entry, frames [][]byte) []byte {
	headerSize := testArchiveHeader + len(entries)*testArchiveEntry + testArchiveDigest
	header := make([]byte, headerSize)
	binary.LittleEndian.PutUint32(header[0:4], testArchiveMagic)
	binary.LittleEndian.PutUint32(header[4:8], uint32(headerSize-8))
	copy(header[8:16], testArchiveTag)
	binary.LittleEndian.PutUint32(header[16:20], testArchiveVersion)
	binary.LittleEndian.PutUint64(header[20:28], logical)
	binary.LittleEndian.PutUint32(header[28:32], uint32(len(entries)))
	for i, e := range entries {
		off := testArchiveHeader + i*testArchiveEntry
		binary.LittleEndian.PutUint32(header[off:off+4], e.CompressedLength)
		copy(header[off+4:off+testArchiveEntry], e.DecodedDigest[:])
	}
	sum := sha256.Sum256(header[:headerSize-testArchiveDigest])
	copy(header[headerSize-testArchiveDigest:], sum[:])
	out := make([]byte, 0, len(header))
	out = append(out, header...)
	for _, frame := range frames {
		out = append(out, frame...)
	}
	return out
}

func Encode(t testing.TB, src []byte) []byte {
	t.Helper()
	var entries []Entry
	var frames [][]byte
	size := len(src)
	for len(src) > 0 {
		block := src[:min(len(src), archiveFixtureFrameLen)]
		frame := Frame(t, block)
		frames = append(frames, frame)
		entries = append(entries, Entry{uint32(len(frame)), sha256.Sum256(block)})
		src = src[len(block):]
	}
	return Build(uint64(size), entries, frames)
}

func Replace(t testing.TB, path string, plain []byte) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	tmp := path + ".fixture"
	if err := os.WriteFile(tmp, Encode(t, plain), info.Mode().Perm()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmp, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func Frame(t testing.TB, src []byte) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithEncoderCRC(true))
	if err != nil {
		t.Fatal(err)
	}
	out := enc.EncodeAll(src, nil)
	if err := enc.Close(); err != nil {
		t.Fatal(err)
	}
	return out
}
