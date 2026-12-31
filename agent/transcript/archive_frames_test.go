package transcript

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/transcript/internal/archivefixture"

	"github.com/klauspost/compress/zstd"
)

const (
	testArchiveMagic       = 0x184d2a50
	testArchiveTag         = "EVENERAR"
	testArchiveVersion     = 1
	testArchiveHeader      = 32
	testArchiveEntry       = 4 + sha256.Size
	testArchiveDigest      = sha256.Size
	archiveFixtureSize     = (4 << 20) + 137
	archiveFixtureFrameLen = 4 << 20
	testMaxFrames          = (math.MaxUint32 - (testArchiveHeader - 8) - testArchiveDigest) / testArchiveEntry
)

// archiveTestSource returns deterministic printable bytes with a long period
// so frame boundaries, digests and table entries all see distinct content.
func archiveTestSource(size int) []byte {
	// Both i and i>>4 advance by a multiple of 95 every 16*95 bytes.
	var period [16 * 95]byte
	for i := range period {
		period[i] = byte(32 + (i*131+(i>>4)*17)%95)
	}
	return bytes.Repeat(period[:], (size+len(period)-1)/len(period))[:size]
}

func rehashTestHeader(data []byte) {
	if len(data) < testArchiveHeader {
		return
	}
	count := int(binary.LittleEndian.Uint32(data[28:32]))
	headerSize := testArchiveHeader + count*testArchiveEntry + testArchiveDigest
	if headerSize > len(data) {
		return
	}
	sum := sha256.Sum256(data[:headerSize-testArchiveDigest])
	copy(data[headerSize-testArchiveDigest:headerSize], sum[:])
}

// rawZstdFrame builds one valid raw-block zstd frame with the given window
// descriptor and no frame content size or checksum.
func rawZstdFrame(src []byte, windowDescriptor byte) []byte {
	frame := make([]byte, 0, 4+1+1+3+len(src))
	frame = append(frame, 0x28, 0xb5, 0x2f, 0xfd, 0x00, windowDescriptor)
	blockHeader := uint32(1) | uint32(len(src))<<3
	frame = append(frame, byte(blockHeader), byte(blockHeader>>8), byte(blockHeader>>16))
	return append(frame, src...)
}

func writeTestArchiveFile(t *testing.T, data []byte) *os.File {
	t.Helper()
	path := filepath.Join(t.TempDir(), "archive")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func openTestArchive(t *testing.T, data []byte) *io.SectionReader {
	t.Helper()
	f := writeTestArchiveFile(t, data)
	sr, err := openArchive(f, int64(len(data)))
	if err != nil {
		t.Fatalf("openArchive: %v", err)
	}
	return sr
}

func TestArchiveFrames(t *testing.T) {
	t.Run("roundtrip", func(t *testing.T) { testArchiveFramesRoundtrip(t, archivefixture.Encode) })
	t.Run("writer roundtrip", func(t *testing.T) { testArchiveFramesRoundtrip(t, encodeTestArchive) })
	t.Run("fixed independent fixture", testArchiveFramesFixture)
	t.Run("random access", testArchiveFramesRandomAccess)
	t.Run("concurrent reads", testArchiveFramesConcurrentReads)
	t.Run("cancelled encode", testArchiveFramesCancelledEncode)
	t.Run("reject invalid metadata", testArchiveFramesInvalidMetadata)
	t.Run("reject frame damage", testArchiveFramesFrameDamage)
	t.Run("lazy frame decode", testArchiveFramesLazyFrameDecode)
}

func testArchiveFramesRoundtrip(t *testing.T, encode func(testing.TB, []byte) []byte) {
	cases := []struct {
		name string
		size int
	}{
		{"short", 137},
		{"exact frame", archiveFrameSize},
		{"cross frame one byte", archiveFrameSize + 1},
		{"cross frame remainder", archiveFrameSize + 137},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := archiveTestSource(tc.size)
			data := encode(t, src)
			sr := openTestArchive(t, data)
			if sr.Size() != int64(len(src)) {
				t.Fatalf("Size() = %d, want %d", sr.Size(), len(src))
			}
			decoded, err := io.ReadAll(sr)
			if err != nil {
				t.Fatalf("ReadAll: %v", err)
			}
			if !bytes.Equal(decoded, src) {
				t.Fatalf("decoded bytes differ: got %d bytes, want %d", len(decoded), len(src))
			}
			if n, err := sr.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
				t.Fatalf("Read at EOF = (%d, %v), want (0, EOF)", n, err)
			}
			if _, err := sr.Seek(0, io.SeekStart); err != nil {
				t.Fatalf("Seek: %v", err)
			}
			again, err := io.ReadAll(sr)
			if err != nil {
				t.Fatalf("ReadAll after seek: %v", err)
			}
			if !bytes.Equal(again, src) {
				t.Fatal("decoded bytes after seek differ")
			}

			// A standard zstd decoder skips the table frame and decodes every
			// compressed frame concatenated into the original bytes.
			skip := 8 + int(binary.LittleEndian.Uint32(data[4:8]))
			zr, err := zstd.NewReader(bytes.NewReader(data[skip:]))
			if err != nil {
				t.Fatalf("zstd.NewReader: %v", err)
			}
			standard, err := io.ReadAll(zr)
			zr.Close()
			if err != nil {
				t.Fatalf("standard zstd ReadAll: %v", err)
			}
			if !bytes.Equal(standard, src) {
				t.Fatal("standard zstd decoder did not recover the original bytes")
			}
		})
	}
}

func testArchiveFramesFixture(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "archive_frames.archive"))
	if err != nil {
		t.Fatal(err)
	}
	src := archiveTestSource(archiveFixtureSize)
	if got := binary.LittleEndian.Uint32(data[0:4]); got != testArchiveMagic {
		t.Fatalf("fixture magic = %#x, want %#x", got, testArchiveMagic)
	}
	if got := binary.LittleEndian.Uint32(data[4:8]); got != 128 {
		t.Fatalf("fixture payload length = %d, want 128", got)
	}
	if got := string(data[8:16]); got != testArchiveTag {
		t.Fatalf("fixture tag = %q, want %q", got, testArchiveTag)
	}
	if got := binary.LittleEndian.Uint32(data[16:20]); got != testArchiveVersion {
		t.Fatalf("fixture version = %d, want %d", got, testArchiveVersion)
	}
	if got := binary.LittleEndian.Uint64(data[20:28]); got != uint64(len(src)) {
		t.Fatalf("fixture logical size = %d, want %d", got, len(src))
	}
	if got := binary.LittleEndian.Uint32(data[28:32]); got != 2 {
		t.Fatalf("fixture frame count = %d, want 2", got)
	}
	for i, start := range []int{0, archiveFixtureFrameLen} {
		end := min(start+archiveFixtureFrameLen, len(src))
		want := sha256.Sum256(src[start:end])
		off := testArchiveHeader + i*testArchiveEntry + 4
		if !bytes.Equal(data[off:off+sha256.Size], want[:]) {
			t.Fatalf("fixture entry %d digest does not match source", i)
		}
	}
	headerSize := testArchiveHeader + 2*testArchiveEntry + testArchiveDigest
	wantHeader := sha256.Sum256(data[:headerSize-testArchiveDigest])
	if !bytes.Equal(data[headerSize-testArchiveDigest:headerSize], wantHeader[:]) {
		t.Fatal("fixture header digest does not cover its header and table")
	}

	sr := openTestArchive(t, data)
	if sr.Size() != int64(len(src)) {
		t.Fatalf("fixture Size() = %d, want %d", sr.Size(), len(src))
	}
	decoded, err := io.ReadAll(sr)
	if err != nil {
		t.Fatalf("fixture ReadAll: %v", err)
	}
	if !bytes.Equal(decoded, src) {
		t.Fatal("fixture decoded bytes differ from source")
	}
	off := int64(archiveFixtureFrameLen - 50)
	buf := make([]byte, 100)
	if n, err := sr.ReadAt(buf, off); err != nil || n != len(buf) {
		t.Fatalf("fixture ReadAt across frame boundary = (%d, %v)", n, err)
	}
	if !bytes.Equal(buf, src[off:off+int64(len(buf))]) {
		t.Fatal("fixture ReadAt across frame boundary returned wrong bytes")
	}
	skip := 8 + int(binary.LittleEndian.Uint32(data[4:8]))
	zr, err := zstd.NewReader(bytes.NewReader(data[skip:]))
	if err != nil {
		t.Fatalf("fixture zstd.NewReader: %v", err)
	}
	standard, err := io.ReadAll(zr)
	zr.Close()
	if err != nil {
		t.Fatalf("fixture standard zstd ReadAll: %v", err)
	}
	if !bytes.Equal(standard, src) {
		t.Fatal("stock zstd decoder did not recover fixture source")
	}
}

func testArchiveFramesRandomAccess(t *testing.T) {
	src := archiveTestSource(archiveFrameSize + 137)
	sr := openTestArchive(t, archivefixture.Encode(t, src))
	if sr.Size() != int64(len(src)) {
		t.Fatalf("Size() = %d, want %d", sr.Size(), len(src))
	}
	offsets := []int64{0, 1, 4095, 4096, archiveFrameSize - 1, archiveFrameSize, archiveFrameSize + 1, int64(len(src)) - 1}
	for _, off := range offsets {
		for _, n := range []int{1, 7, 128} {
			if off+int64(n) > int64(len(src)) {
				continue
			}
			buf := make([]byte, n)
			got, err := sr.ReadAt(buf, off)
			if err != nil {
				t.Fatalf("ReadAt(%d, %d): %v", off, n, err)
			}
			if got != n {
				t.Fatalf("ReadAt(%d, %d) = %d bytes, want %d", off, n, got, n)
			}
			if !bytes.Equal(buf, src[off:off+int64(n)]) {
				t.Fatalf("ReadAt(%d, %d) returned wrong bytes", off, n)
			}
		}
	}
	crossOff := int64(archiveFrameSize - 100)
	cross := make([]byte, 200)
	if n, err := sr.ReadAt(cross, crossOff); err != nil || n != len(cross) {
		t.Fatalf("cross ReadAt = (%d, %v), want (%d, nil)", n, err, len(cross))
	}
	if !bytes.Equal(cross, src[crossOff:crossOff+int64(len(cross))]) {
		t.Fatal("cross ReadAt returned wrong bytes")
	}
	if n, err := sr.ReadAt(make([]byte, 1), int64(len(src))); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("ReadAt at EOF = (%d, %v), want (0, EOF)", n, err)
	}
	if n, err := sr.ReadAt(make([]byte, 1), int64(len(src))+5); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("ReadAt past EOF = (%d, %v), want (0, EOF)", n, err)
	}
	tail := make([]byte, 20)
	if n, err := sr.ReadAt(tail, int64(len(src))-10); n != 10 || !errors.Is(err, io.EOF) {
		t.Fatalf("ReadAt crossing EOF = (%d, %v), want (10, EOF)", n, err)
	}
	if !bytes.Equal(tail[:10], src[len(src)-10:]) {
		t.Fatal("ReadAt crossing EOF returned wrong bytes")
	}
	pos, err := sr.Seek(archiveFrameSize-5, io.SeekStart)
	if err != nil || pos != archiveFrameSize-5 {
		t.Fatalf("Seek = (%d, %v), want (%d, nil)", pos, err, archiveFrameSize-5)
	}
	seekBuf := make([]byte, 20)
	if n, err := sr.Read(seekBuf); err != nil || n != len(seekBuf) {
		t.Fatalf("Read after Seek = (%d, %v), want (%d, nil)", n, err, len(seekBuf))
	}
	if !bytes.Equal(seekBuf, src[archiveFrameSize-5:archiveFrameSize-5+20]) {
		t.Fatal("Read after Seek returned wrong bytes")
	}
	pos, err = sr.Seek(0, io.SeekEnd)
	if err != nil || pos != int64(len(src)) {
		t.Fatalf("SeekEnd = (%d, %v), want (%d, nil)", pos, err, len(src))
	}
}

func testArchiveFramesConcurrentReads(t *testing.T) {
	src := archiveTestSource(archiveFrameSize + 137)
	sr := openTestArchive(t, archivefixture.Encode(t, src))
	const workers = 8
	const iterations = 40
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			buf := make([]byte, 2048)
			for i := range iterations {
				off := int64((w*7919 + i*104729) % len(src))
				n := 1 + (w*31+i*17)%len(buf)
				if off+int64(n) > int64(len(src)) {
					n = len(src) - int(off)
				}
				got, err := sr.ReadAt(buf[:n], off)
				if err != nil {
					t.Errorf("worker %d ReadAt(%d, %d): %v", w, off, n, err)
					return
				}
				if got != n {
					t.Errorf("worker %d ReadAt(%d, %d) = %d bytes, want %d", w, off, n, got, n)
					return
				}
				if !bytes.Equal(buf[:n], src[off:off+int64(n)]) {
					t.Errorf("worker %d ReadAt(%d, %d) returned wrong bytes", w, off, n)
					return
				}
			}
		}(w)
	}
	wg.Wait()
}

func testArchiveFramesInvalidMetadata(t *testing.T) {
	baseline := archivefixture.Encode(t, archiveTestSource(137))
	baselineHeader := testArchiveHeader + testArchiveEntry + testArchiveDigest
	extraFrame := archivefixture.Frame(t, []byte("trailing frame"))
	cases := []struct {
		name  string
		build func([]byte) ([]byte, int64)
	}{
		{"empty file", func([]byte) ([]byte, int64) { return []byte{}, 0 }},
		{"not an archive", func([]byte) ([]byte, int64) {
			data := []byte("{\"kind\":\"USER_INPUT\"}\n")
			return data, int64(len(data))
		}},
		{"truncated magic", func(b []byte) ([]byte, int64) { return b[:2], 2 }},
		{"truncated tag", func(b []byte) ([]byte, int64) { return b[:12], 12 }},
		{"wrong magic", func(b []byte) ([]byte, int64) {
			b[0] = 0x51
			rehashTestHeader(b)
			return b, int64(len(b))
		}},
		{"wrong tag", func(b []byte) ([]byte, int64) {
			b[8] ^= 0xff
			rehashTestHeader(b)
			return b, int64(len(b))
		}},
		{"unknown version", func(b []byte) ([]byte, int64) {
			binary.LittleEndian.PutUint32(b[16:20], testArchiveVersion+1)
			rehashTestHeader(b)
			return b, int64(len(b))
		}},
		{"zero logical length", func(b []byte) ([]byte, int64) {
			binary.LittleEndian.PutUint64(b[20:28], 0)
			rehashTestHeader(b)
			return b, int64(len(b))
		}},
		{"wrapped frame count", func(b []byte) ([]byte, int64) {
			binary.LittleEndian.PutUint64(b[20:28], (1<<32)*archiveFixtureFrameLen+137)
			rehashTestHeader(b)
			return b, int64(len(b))
		}},
		{"overflowing logical length", func(b []byte) ([]byte, int64) {
			binary.LittleEndian.PutUint64(b[20:28], math.MaxUint64)
			rehashTestHeader(b)
			return b, int64(len(b))
		}},
		{"truncated large index", func(b []byte) ([]byte, int64) {
			const count = testMaxFrames
			binary.LittleEndian.PutUint32(b[4:8], testArchiveHeader-8+count*testArchiveEntry+testArchiveDigest)
			binary.LittleEndian.PutUint64(b[20:28], count*archiveFixtureFrameLen)
			binary.LittleEndian.PutUint32(b[28:32], count)
			return b, math.MaxInt64
		}},
		{"wrong frame count", func(b []byte) ([]byte, int64) {
			binary.LittleEndian.PutUint32(b[28:32], 0)
			rehashTestHeader(b)
			return b, int64(len(b))
		}},
		{"forged payload length", func(b []byte) ([]byte, int64) {
			binary.LittleEndian.PutUint32(b[4:8], binary.LittleEndian.Uint32(b[4:8])+1)
			rehashTestHeader(b)
			return b, int64(len(b))
		}},
		{"damaged header digest", func(b []byte) ([]byte, int64) {
			b[baselineHeader-1] ^= 0xff
			return b, int64(len(b))
		}},
		{"zero compressed length", func(b []byte) ([]byte, int64) {
			binary.LittleEndian.PutUint32(b[testArchiveHeader:testArchiveHeader+4], 0)
			rehashTestHeader(b)
			return b, int64(len(b))
		}},
		{"oversized compressed length", func(b []byte) ([]byte, int64) {
			binary.LittleEndian.PutUint32(b[testArchiveHeader:testArchiveHeader+4], uint32((4<<20)+(1<<20)))
			rehashTestHeader(b)
			return b, int64(len(b))
		}},
		{"trailing byte", func(b []byte) ([]byte, int64) {
			b = append(b, 0)
			return b, int64(len(b))
		}},
		{"trailing zstd frame", func(b []byte) ([]byte, int64) {
			b = append(b, extraFrame...)
			return b, int64(len(b))
		}},
		{"truncated frame", func(b []byte) ([]byte, int64) {
			b = b[:len(b)-1]
			return b, int64(len(b))
		}},
		{"physical short", func(b []byte) ([]byte, int64) { return b, int64(len(b) - 1) }},
		{"physical long", func(b []byte) ([]byte, int64) { return b, int64(len(b) + 1) }},
		{"physical zero", func(b []byte) ([]byte, int64) { return b, 0 }},
		{"physical negative", func(b []byte) ([]byte, int64) { return b, -1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data, physical := tc.build(append([]byte(nil), baseline...))
			f := writeTestArchiveFile(t, data)
			sr, err := openArchive(f, physical)
			if err == nil {
				_ = sr
				t.Fatalf("openArchive accepted %s", tc.name)
			}
			if !errors.Is(err, ErrArchiveRead) {
				t.Fatalf("openArchive error = %v, want ErrArchiveRead", err)
			}
		})
	}
}

func testArchiveFramesFrameDamage(t *testing.T) {
	src := archiveTestSource(137)
	digest := sha256.Sum256(src)
	frameA := archivefixture.Frame(t, src)
	headerSize := testArchiveHeader + testArchiveEntry + testArchiveDigest

	t.Run("entry digest mismatch", func(t *testing.T) {
		data := archivefixture.Encode(t, src)
		data[testArchiveHeader+4] ^= 0xff
		rehashTestHeader(data)
		sr := openTestArchive(t, data)
		buf := make([]byte, len(src))
		if _, err := sr.ReadAt(buf, 0); !errors.Is(err, ErrArchiveRead) {
			t.Fatalf("ReadAt error = %v, want ErrArchiveRead", err)
		}
	})

	t.Run("bad digest after a cached read", func(t *testing.T) {
		plain := archiveTestSource(archiveFrameSize + 137)
		data := archivefixture.Encode(t, plain)
		data[testArchiveHeader+testArchiveEntry+4] ^= 0xff
		rehashTestHeader(data)
		sr := openTestArchive(t, data)
		buf := make([]byte, 137)
		for range 2 {
			if n, err := sr.ReadAt(buf, 0); err != nil || n != len(buf) || !bytes.Equal(buf, plain[:len(buf)]) {
				t.Fatalf("intact first frame = (%d, %v), wrong bytes or length", n, err)
			}
			if n, err := sr.ReadAt(buf, archiveFrameSize); n != 0 || !errors.Is(err, ErrArchiveRead) {
				t.Fatalf("damaged final frame = (%d, %v)", n, err)
			}
		}
	})

	t.Run("corrupted zstd checksum", func(t *testing.T) {
		data := archivefixture.Encode(t, src)
		var h zstd.Header
		if err := h.Decode(data[headerSize:]); err != nil {
			t.Fatal(err)
		}
		if !h.HasCheckSum {
			t.Fatal("encoded frame has no zstd content checksum")
		}
		data[len(data)-1] ^= 0xff
		sr := openTestArchive(t, data)
		buf := make([]byte, len(src))
		if _, err := sr.ReadAt(buf, 0); !errors.Is(err, ErrArchiveRead) {
			t.Fatalf("ReadAt error = %v, want ErrArchiveRead", err)
		}
	})

	t.Run("window too large", func(t *testing.T) {
		frame := rawZstdFrame(src, 0x68) // windowLog 23: an 8 MiB window
		var h zstd.Header
		if err := h.Decode(frame); err != nil {
			t.Fatal(err)
		}
		if h.SingleSegment || h.WindowSize <= uint64(archiveFrameSize) {
			t.Fatalf("frame window = %d, single = %v, want > %d", h.WindowSize, h.SingleSegment, archiveFrameSize)
		}
		data := archivefixture.Build(uint64(len(src)), []archivefixture.Entry{{CompressedLength: uint32(len(frame)), DecodedDigest: digest}}, [][]byte{frame})
		sr := openTestArchive(t, data)
		buf := make([]byte, len(src))
		if _, err := sr.ReadAt(buf, 0); !errors.Is(err, ErrArchiveRead) {
			t.Fatalf("ReadAt error = %v, want ErrArchiveRead", err)
		}
	})

	t.Run("excess output with frame content size", func(t *testing.T) {
		frame := archivefixture.Frame(t, bytes.Repeat([]byte{'x'}, 300))
		var h zstd.Header
		if err := h.Decode(frame); err != nil {
			t.Fatal(err)
		}
		if !h.HasFCS || h.FrameContentSize != 300 {
			t.Fatalf("frame content size = %d (present %v), want 300", h.FrameContentSize, h.HasFCS)
		}
		data := archivefixture.Build(100, []archivefixture.Entry{{CompressedLength: uint32(len(frame)), DecodedDigest: digest}}, [][]byte{frame})
		sr := openTestArchive(t, data)
		buf := make([]byte, 100)
		if _, err := sr.ReadAt(buf, 0); !errors.Is(err, ErrArchiveRead) {
			t.Fatalf("ReadAt error = %v, want ErrArchiveRead", err)
		}
	})

	t.Run("excess output without frame content size", func(t *testing.T) {
		frame := rawZstdFrame(bytes.Repeat([]byte{'x'}, 200), 0x00) // 1 KiB window
		var h zstd.Header
		if err := h.Decode(frame); err != nil {
			t.Fatal(err)
		}
		if h.HasFCS {
			t.Fatal("streaming frame unexpectedly carries frame content size")
		}
		data := archivefixture.Build(100, []archivefixture.Entry{{CompressedLength: uint32(len(frame)), DecodedDigest: digest}}, [][]byte{frame})
		sr := openTestArchive(t, data)
		buf := make([]byte, 100)
		if _, err := sr.ReadAt(buf, 0); !errors.Is(err, ErrArchiveRead) {
			t.Fatalf("ReadAt error = %v, want ErrArchiveRead", err)
		}
	})

	emptyFrame := archivefixture.Frame(t, nil)
	skippable := []byte{0x50, 0x2a, 0x4d, 0x18, 0, 0, 0, 0}
	extraFrames := []struct {
		name string
		raw  []byte
	}{
		{"second zstd frame in entry", append(append([]byte(nil), frameA...), archivefixture.Frame(t, []byte("second"))...)},
		{"empty zstd frame in entry", append(append([]byte(nil), frameA...), emptyFrame...)},
		{"empty zstd frame before content", append(append([]byte(nil), emptyFrame...), frameA...)},
		{"skippable frame in entry", append(append([]byte(nil), frameA...), skippable...)},
		{"skippable frame as entry", append([]byte(nil), skippable...)},
	}
	for _, tc := range extraFrames {
		t.Run(tc.name, func(t *testing.T) {
			data := archivefixture.Build(uint64(len(src)), []archivefixture.Entry{{CompressedLength: uint32(len(tc.raw)), DecodedDigest: digest}}, [][]byte{tc.raw})
			sr := openTestArchive(t, data)
			buf := make([]byte, len(src))
			if _, err := sr.ReadAt(buf, 0); !errors.Is(err, ErrArchiveRead) {
				t.Fatalf("ReadAt error = %v, want ErrArchiveRead", err)
			}
		})
	}
}

func testArchiveFramesLazyFrameDecode(t *testing.T) {
	src := archiveTestSource(archiveFrameSize + 137)
	data := archivefixture.Encode(t, src)
	count := int(binary.LittleEndian.Uint32(data[28:32]))
	if count != 2 {
		t.Fatalf("frame count = %d, want 2", count)
	}
	headerSize := testArchiveHeader + count*testArchiveEntry + testArchiveDigest
	frame0Len := int(binary.LittleEndian.Uint32(data[testArchiveHeader : testArchiveHeader+4]))
	frame1Off := headerSize + frame0Len
	if frame1Off >= len(data) {
		t.Fatalf("frame 1 offset %d beyond archive length %d", frame1Off, len(data))
	}
	corrupted := append([]byte(nil), data...)
	for i := 0; i < 8 && frame1Off+i < len(corrupted); i++ {
		corrupted[frame1Off+i] = 0
	}
	f := writeTestArchiveFile(t, corrupted)
	sr, err := openArchive(f, int64(len(corrupted)))
	if err != nil {
		t.Fatalf("openArchive rejected damaged later frame: %v", err)
	}
	buf := make([]byte, archiveFrameSize)
	n, err := sr.ReadAt(buf, 0)
	if err != nil || n != len(buf) {
		t.Fatalf("ReadAt frame 0 = (%d, %v), want (%d, nil)", n, err, len(buf))
	}
	if !bytes.Equal(buf, src[:archiveFrameSize]) {
		t.Fatal("ReadAt frame 0 returned wrong bytes")
	}
	part := make([]byte, 257)
	partOff := int64(archiveFrameSize - 400)
	n, err = sr.ReadAt(part, partOff)
	if err != nil || n != len(part) {
		t.Fatalf("ReadAt inside frame 0 = (%d, %v), want (%d, nil)", n, err, len(part))
	}
	if !bytes.Equal(part, src[partOff:partOff+int64(len(part))]) {
		t.Fatal("ReadAt inside frame 0 returned wrong bytes")
	}
	if _, err := sr.ReadAt(make([]byte, 1), int64(archiveFrameSize)); !errors.Is(err, ErrArchiveRead) {
		t.Fatalf("ReadAt damaged frame 1 error = %v, want ErrArchiveRead", err)
	}
	cross := make([]byte, 16)
	n, err = sr.ReadAt(cross, int64(archiveFrameSize-8))
	if n != 8 || !errors.Is(err, ErrArchiveRead) {
		t.Fatalf("ReadAt across into damaged frame = (%d, %v), want (8, ErrArchiveRead)", n, err)
	}
	if !bytes.Equal(cross[:8], src[archiveFrameSize-8:archiveFrameSize]) {
		t.Fatal("ReadAt across damaged frame corrupted intact prefix")
	}
}

func FuzzArchiveFrames(f *testing.F) {
	plain := []byte("seed transcript archive frame content\n")
	valid := archivefixture.Encode(f, plain)
	f.Add(valid)
	f.Add([]byte{})
	f.Add([]byte("{\"kind\":\"USER_INPUT\"}\n"))
	badHeaderDigest := append([]byte(nil), valid...)
	badHeaderDigest[len(badHeaderDigest)-1] ^= 0xff
	f.Add(badHeaderDigest)
	forgedLength := append([]byte(nil), valid...)
	binary.LittleEndian.PutUint32(forgedLength[4:8], binary.LittleEndian.Uint32(forgedLength[4:8])+1)
	f.Add(forgedLength)
	f.Add(append(append([]byte(nil), valid...), 0))

	const maxFuzzInput = 128 << 10
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > maxFuzzInput {
			return
		}
		a, err := readArchive(bytes.NewReader(data), int64(len(data)))
		if err != nil {
			if !errors.Is(err, ErrArchiveRead) {
				t.Fatalf("invalid archive error %v does not wrap ErrArchiveRead", err)
			}
			return
		}
		if a.size <= 0 || len(a.frames) == 0 {
			t.Fatalf("accepted layout with size=%d frames=%d", a.size, len(a.frames))
		}
		for _, off := range []int64{0, a.size - 1} {
			var b [1]byte
			n, err := a.ReadAt(b[:], off)
			if err != nil {
				if !errors.Is(err, ErrArchiveRead) {
					t.Fatalf("ReadAt error %v does not wrap ErrArchiveRead", err)
				}
				continue
			}
			if n != 1 {
				t.Fatalf("ReadAt(%d) = %d bytes, want 1", off, n)
			}
		}
	})
}
func newArchiveScratch(size int64) *IdleBatch {
	var batch IdleBatch
	batch.prepare(size)
	return &batch
}

func encodeTestArchive(t testing.TB, src []byte) []byte {
	t.Helper()
	dstPath := filepath.Join(t.TempDir(), "archive")
	dst, err := os.OpenFile(dstPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := newArchiveScratch(int64(len(src))).encode(t.Context(), dst, bytes.NewReader(src)); err != nil {
		_ = dst.Close()
		t.Fatalf("encodeArchive: %v", err)
	}
	if err := dst.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

type cancelAfterReader struct {
	r         io.Reader
	remaining int64
	cancel    context.CancelFunc
}

func (c *cancelAfterReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.remaining -= int64(n)
	if c.remaining <= 0 && c.cancel != nil {
		c.cancel()
		c.cancel = nil
	}
	return n, err
}

func testArchiveFramesCancelledEncode(t *testing.T) {
	t.Run("before start", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		dstPath := filepath.Join(t.TempDir(), "out")
		dst, err := os.OpenFile(dstPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		err = newArchiveScratch(512).encode(ctx, dst, bytes.NewReader(archiveTestSource(512)))
		if !errors.Is(err, context.Canceled) {
			_ = dst.Close()
			t.Fatalf("encodeArchive error = %v, want context.Canceled", err)
		}
		if err := dst.Close(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("between frames", func(t *testing.T) {
		src := archiveTestSource(archiveFrameSize + 500)
		srcPath := filepath.Join(t.TempDir(), "src")
		if err := os.WriteFile(srcPath, src, 0o600); err != nil {
			t.Fatal(err)
		}
		srcFile, err := os.Open(srcPath)
		if err != nil {
			t.Fatal(err)
		}
		defer srcFile.Close()
		ctx, cancel := context.WithCancel(context.Background())
		reader := &cancelAfterReader{r: srcFile, remaining: archiveFrameSize, cancel: cancel}
		dstPath := filepath.Join(t.TempDir(), "out")
		dst, err := os.OpenFile(dstPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		err = newArchiveScratch(int64(len(src))).encode(ctx, dst, reader)
		if !errors.Is(err, context.Canceled) {
			_ = dst.Close()
			t.Fatalf("encodeArchive error = %v, want context.Canceled", err)
		}
		stat, err := dst.Stat()
		if err != nil {
			_ = dst.Close()
			t.Fatal(err)
		}
		if _, openErr := openArchive(dst, stat.Size()); !errors.Is(openErr, ErrArchiveRead) {
			_ = dst.Close()
			t.Fatalf("partial archive open error = %v, want ErrArchiveRead", openErr)
		}
		if err := dst.Close(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("invalid input", func(t *testing.T) {
		dir := t.TempDir()
		for _, tc := range []struct {
			name string
			size int64
			src  []byte
			want error
		}{
			{"zero size", 0, archiveTestSource(32), errInvalidArchive},
			{"negative size", -1, archiveTestSource(32), errInvalidArchive},
			{"largest index", testMaxFrames * archiveFixtureFrameLen, nil, io.EOF},
			{"unrepresentable index", testMaxFrames*archiveFixtureFrameLen + 1, nil, errInvalidArchive},
			{"short source", 64, archiveTestSource(32), io.ErrUnexpectedEOF},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dstPath := filepath.Join(dir, tc.name)
				dst, err := os.OpenFile(dstPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
				if err != nil {
					t.Fatal(err)
				}
				err = newArchiveScratch(tc.size).encode(context.Background(), dst, bytes.NewReader(tc.src))
				if !errors.Is(err, tc.want) {
					_ = dst.Close()
					t.Fatalf("encodeArchive: got %v, want %v", err, tc.want)
				}
				if err := dst.Close(); err != nil {
					t.Fatal(err)
				}
			})
		}
	})
}
