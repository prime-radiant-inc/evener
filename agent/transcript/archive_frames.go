package transcript

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"sync"

	"github.com/klauspost/compress/zstd"
)

// ErrArchiveRead marks a failed transcript archive read or validation. A
// reader must not cache a damaged archive as an empty transcript.
var ErrArchiveRead = errors.New("cannot read transcript archive")

var errInvalidArchive = errors.New("invalid transcript archive")

const (
	archiveMagic     = 0x184d2a50
	archiveFrameSize = 4 << 20

	archiveVersion           = 1
	archiveTag               = "EVENERAR"
	archiveMaxFrames         = 16
	archiveMaxLogicalSize    = archiveFrameSize * archiveMaxFrames
	archiveMaxCompressedSize = archiveFrameSize + (1 << 16)
	archiveEntrySize         = 4 + sha256.Size
	archiveMetadataSize      = 4 + 4 + len(archiveTag) + 4 + 8 + 4
	archiveDigestSize        = sha256.Size
	archiveMinWindowSize     = 1 << 10
	archiveMaxBlockSize      = 128 << 10
)

func archiveInvalidError() error {
	return errors.Join(ErrArchiveRead, errInvalidArchive)
}

func archiveReadError(err error) error {
	if err == nil {
		return ErrArchiveRead
	}
	if errors.Is(err, ErrArchiveRead) {
		return err
	}
	return errors.Join(ErrArchiveRead, err)
}

type archiveEntry struct {
	offset int64
	length int
	digest [sha256.Size]byte
}

type archiveReader struct {
	src    io.ReaderAt
	size   int64
	frames []archiveEntry

	mu         sync.Mutex
	cached     int
	block      []byte
	compressed []byte
	decoder    *zstd.Decoder
}

func openArchive(f *os.File, physical int64) (*io.SectionReader, error) {
	a, err := readArchive(f, physical)
	if err != nil {
		return nil, err
	}
	return io.NewSectionReader(a, 0, a.size), nil
}

func readArchive(src io.ReaderAt, physical int64) (*archiveReader, error) {
	size, frames, err := parseArchiveLayout(src, physical)
	if err != nil {
		return nil, err
	}
	return &archiveReader{src: src, size: size, frames: frames, cached: -1}, nil
}

func parseArchiveLayout(src io.ReaderAt, physical int64) (int64, []archiveEntry, error) {
	minHeader := int64(archiveMetadataSize + archiveEntrySize + archiveDigestSize)
	if physical < minHeader {
		return 0, nil, archiveInvalidError()
	}
	var prefix [archiveMetadataSize]byte
	if _, err := src.ReadAt(prefix[:], 0); err != nil {
		return 0, nil, archiveReadError(err)
	}
	if binary.LittleEndian.Uint32(prefix[0:4]) != archiveMagic ||
		string(prefix[8:16]) != archiveTag ||
		binary.LittleEndian.Uint32(prefix[16:20]) != archiveVersion {
		return 0, nil, archiveInvalidError()
	}
	payloadLen := binary.LittleEndian.Uint32(prefix[4:8])
	logical := binary.LittleEndian.Uint64(prefix[20:28])
	if logical == 0 || logical > archiveMaxLogicalSize {
		return 0, nil, archiveInvalidError()
	}
	count := binary.LittleEndian.Uint32(prefix[28:32])
	wantCount := uint32((int64(logical) + archiveFrameSize - 1) / archiveFrameSize)
	if count == 0 || count != wantCount || count > archiveMaxFrames {
		return 0, nil, archiveInvalidError()
	}
	headerSize := int64(archiveMetadataSize) + int64(count)*archiveEntrySize + archiveDigestSize
	if payloadLen != uint32(headerSize-8) || physical < headerSize {
		return 0, nil, archiveInvalidError()
	}

	header := make([]byte, headerSize)
	if _, err := src.ReadAt(header, 0); err != nil {
		return 0, nil, archiveReadError(err)
	}
	if binary.LittleEndian.Uint32(header[0:4]) != archiveMagic ||
		binary.LittleEndian.Uint32(header[4:8]) != payloadLen ||
		string(header[8:16]) != archiveTag ||
		binary.LittleEndian.Uint32(header[16:20]) != archiveVersion ||
		binary.LittleEndian.Uint64(header[20:28]) != logical ||
		binary.LittleEndian.Uint32(header[28:32]) != count {
		return 0, nil, archiveInvalidError()
	}
	digestOffset := len(header) - archiveDigestSize
	var wantDigest [archiveDigestSize]byte
	copy(wantDigest[:], header[digestOffset:])
	if sha256.Sum256(header[:digestOffset]) != wantDigest {
		return 0, nil, archiveInvalidError()
	}

	frames := make([]archiveEntry, count)
	offset := headerSize
	for i := range frames {
		entryOffset := archiveMetadataSize + i*archiveEntrySize
		length := int(binary.LittleEndian.Uint32(header[entryOffset : entryOffset+4]))
		if length <= 0 || length > archiveMaxCompressedSize {
			return 0, nil, archiveInvalidError()
		}
		var digest [sha256.Size]byte
		copy(digest[:], header[entryOffset+4:entryOffset+archiveEntrySize])
		if offset > physical || int64(length) > physical-offset {
			return 0, nil, archiveInvalidError()
		}
		frames[i] = archiveEntry{offset: offset, length: length, digest: digest}
		offset += int64(length)
	}
	if offset != physical {
		return 0, nil, archiveInvalidError()
	}
	return int64(logical), frames, nil
}

func (a *archiveReader) ReadAt(p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if off < 0 {
		return 0, archiveInvalidError()
	}
	if off >= a.size {
		return 0, io.EOF
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	n := 0
	for n < len(p) {
		if off >= a.size {
			return n, io.EOF
		}
		idx := int(off / archiveFrameSize)
		if idx < 0 || idx >= len(a.frames) {
			return n, archiveInvalidError()
		}
		if err := a.decodeFrame(idx); err != nil {
			return n, err
		}
		inFrame := off - int64(idx)*archiveFrameSize
		if inFrame < 0 || inFrame >= int64(len(a.block)) {
			return n, archiveInvalidError()
		}
		m := copy(p[n:], a.block[inFrame:])
		n += m
		off += int64(m)
	}
	return n, nil
}

// resetCache releases the decoder and cached block. The caller must hold a.mu
// once the reader is shared.
func (a *archiveReader) resetCache() {
	if a.decoder != nil {
		a.decoder.Close()
		a.decoder = nil
	}
	a.cached = -1
	a.block = nil
	a.compressed = nil
}

func (a *archiveReader) decodeFrame(idx int) error {
	if idx == a.cached {
		return nil
	}
	entry := a.frames[idx]
	if entry.length <= 0 || entry.length > archiveMaxCompressedSize || entry.offset < 0 {
		return archiveInvalidError()
	}
	frameLen := min(int64(archiveFrameSize), a.size-int64(idx)*archiveFrameSize)
	if frameLen <= 0 || frameLen > archiveFrameSize {
		return archiveInvalidError()
	}
	expected := int(frameLen)
	// The validated table bounds every input. Share one scratch buffer
	// across frame reads, including when adjacent lengths differ slightly.
	if cap(a.compressed) < entry.length {
		var largest int
		for _, frame := range a.frames {
			largest = max(largest, frame.length)
		}
		a.compressed = make([]byte, largest)
	}
	compressed := a.compressed[:entry.length]
	if _, err := a.src.ReadAt(compressed, entry.offset); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		a.resetCache()
		return archiveReadError(err)
	}
	if err := validateArchiveFrame(compressed, expected); err != nil {
		a.resetCache()
		return err
	}
	if a.decoder == nil {
		dec, err := zstd.NewReader(nil,
			zstd.WithDecoderConcurrency(1),
			zstd.WithDecoderLowmem(true),
			zstd.WithDecoderMaxMemory(archiveFrameSize),
			zstd.WithDecodeAllCapLimit(true),
		)
		if err != nil {
			a.resetCache()
			return archiveReadError(err)
		}
		a.decoder = dec
	}
	// ReadAt copies bytes out under the reader lock. Reuse that frame but
	// keep the decoder's output limit exact even for a shorter final frame.
	if cap(a.block) < expected {
		a.block = make([]byte, 0, expected)
	}
	out, err := a.decoder.DecodeAll(compressed, a.block[:0:expected])
	if err != nil {
		a.resetCache()
		return archiveReadError(err)
	}
	if len(out) != expected || sha256.Sum256(out) != entry.digest {
		a.resetCache()
		return archiveInvalidError()
	}
	a.block = out
	a.cached = idx
	return nil
}

func validateArchiveFrame(frame []byte, expected int) error {
	var h zstd.Header
	if err := h.Decode(frame); err != nil {
		return archiveReadError(err)
	}
	if h.Skippable || h.DictionaryID != 0 {
		return archiveInvalidError()
	}
	if h.HasFCS && h.FrameContentSize != uint64(expected) {
		return archiveInvalidError()
	}
	window := h.WindowSize
	if h.SingleSegment {
		window = max(h.FrameContentSize, uint64(archiveMinWindowSize))
	}
	if window < archiveMinWindowSize || window > archiveFrameSize {
		return archiveInvalidError()
	}
	off := h.HeaderSize
	if off < 4 || off > len(frame) {
		return archiveInvalidError()
	}
	for {
		if len(frame)-off < 3 {
			return archiveInvalidError()
		}
		bh := uint32(frame[off]) | uint32(frame[off+1])<<8 | uint32(frame[off+2])<<16
		off += 3
		last := bh&1 != 0
		blockType := (bh >> 1) & 3
		blockSize := int(bh >> 3)
		if blockSize > archiveMaxBlockSize {
			return archiveInvalidError()
		}
		payload := blockSize
		switch blockType {
		case 0, 2:
		case 1:
			payload = 1
		default:
			return archiveInvalidError()
		}
		if payload > len(frame)-off {
			return archiveInvalidError()
		}
		off += payload
		if last {
			break
		}
	}
	if h.HasCheckSum {
		if len(frame)-off < 4 {
			return archiveInvalidError()
		}
		off += 4
	}
	if off != len(frame) {
		return archiveInvalidError()
	}
	return nil
}
