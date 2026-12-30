package retainedoutput

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"testing"
)

func TestReadRetainedPageReconstructsExactBytes(t *testing.T) {
	t.Parallel()
	want := bytes.Repeat([]byte("0123456789abcdef"), 2560) // exactly 40 KiB
	reader := bytes.NewReader(want)
	var got []byte
	var offset int64
	var pageSizes []int64
	for {
		page, err := ReadPage(reader, 0, int64(len(want)), offset)
		if err != nil {
			t.Fatalf("ReadPage(%d): %v", offset, err)
		}
		decoded := decodeRetainedPage(t, page)
		got = append(got, decoded...)
		pageSizes = append(pageSizes, page.BytesReturned)
		if page.Continuation == nil {
			break
		}
		if page.Continuation.OffsetBytes != offset+int64(len(decoded)) {
			t.Fatalf("continuation = %d, want %d", page.Continuation.OffsetBytes, offset+int64(len(decoded)))
		}
		offset = page.Continuation.OffsetBytes
	}
	if !bytes.Equal(got, want) {
		t.Fatal("page gap or overlap")
	}
	wantSizes := []int64{16 << 10, 16 << 10, 8 << 10}
	if fmt.Sprint(pageSizes) != fmt.Sprint(wantSizes) {
		t.Fatalf("page sizes = %v, want fixed pages %v", pageSizes, wantSizes)
	}
}

func TestReadRetainedPageUsesBase64WhenFixedBoundaryIsInvalidUTF8(t *testing.T) {
	t.Parallel()
	want := append(bytes.Repeat([]byte{'a'}, (16<<10)-1), []byte("é-tail")...)
	page, err := ReadPage(bytes.NewReader(want), 0, int64(len(want)), 0)
	if err != nil {
		t.Fatalf("ReadPage: %v", err)
	}
	if page.Encoding != "base64" || page.BytesReturned != 16<<10 {
		t.Fatalf("page = %+v, want fixed 16 KiB base64 page", page)
	}
	if got := decodeRetainedPage(t, page); !bytes.Equal(got, want[:16<<10]) {
		t.Fatal("base64 page did not preserve boundary bytes")
	}
	if page.Continuation == nil || page.Continuation.OffsetBytes != 16<<10 {
		t.Fatalf("continuation = %+v, want 16384", page.Continuation)
	}
}

func TestReadRetainedPageValidatesEOFAndLifetimeOffsets(t *testing.T) {
	t.Parallel()
	t.Run("retained lifetime offset", func(t *testing.T) {
		const retainedStart = int64(73)
		data := []byte("retained tail")
		page, err := ReadPage(bytes.NewReader(data), retainedStart, retainedStart+int64(len(data)), retainedStart)
		if err != nil {
			t.Fatalf("ReadPage: %v", err)
		}
		if page.OffsetBytes != retainedStart || page.TotalBytes != 86 || page.Data != string(data) || page.Continuation != nil {
			t.Fatalf("page = %+v, want lifetime-offset retained tail", page)
		}
	})

	t.Run("exact EOF", func(t *testing.T) {
		page, err := ReadPage(bytes.NewReader([]byte("abc")), 0, 3, 3)
		if err != nil {
			t.Fatalf("ReadPage at EOF: %v", err)
		}
		if page.OffsetBytes != 3 || page.BytesReturned != 0 || page.Continuation != nil {
			t.Fatalf("EOF page = %+v", page)
		}
	})

	for _, offset := range []int64{-1, 4, math.MaxInt64} {
		_, err := ReadPage(bytes.NewReader([]byte("abc")), 0, 3, offset)
		if !errors.Is(err, ErrOffsetOutOfRange) {
			t.Fatalf("offset %d error = %v, want ErrOffsetOutOfRange", offset, err)
		}
	}
	_, err := ReadPage(bytes.NewReader([]byte("tail")), 10, 14, 9)
	if !errors.Is(err, errRetainedOffsetUnavailable) {
		t.Fatalf("pruned offset error = %v, want errRetainedOffsetUnavailable", err)
	}
}

func TestRetainedPageWithContinuation(t *testing.T) {
	t.Parallel()
	data := bytes.Repeat([]byte("hello"), 20)
	page, err := ReadPageWithMaxBytes(bytes.NewReader(data), 0, int64(len(data)), 0, 5)
	if err != nil {
		t.Fatal(err)
	}
	if page.Data != "hello" || page.BytesReturned != 5 {
		t.Fatalf("page = %+v", page)
	}
	if page.Continuation == nil || page.Continuation.OffsetBytes != 5 {
		t.Fatalf("continuation = %v", page.Continuation)
	}
}

func TestReadRetainedPage_NilReader(t *testing.T) {
	t.Parallel()
	_, err := ReadPage(nil, 0, 10, 0)
	if err == nil {
		t.Fatal("expected error for nil reader")
	}
}

func TestReadRetainedPage_InvalidBounds(t *testing.T) {
	t.Parallel()
	// retainedStart < 0
	_, err := ReadPage(bytes.NewReader([]byte("x")), -1, 10, 0)
	if err == nil {
		t.Fatal("expected error for negative retainedStart")
	}
	// total < retainedStart
	_, err = ReadPage(bytes.NewReader([]byte("x")), 10, 5, 0)
	if err == nil {
		t.Fatal("expected error for total < retainedStart")
	}
}

func TestReadRetainedPage_ReadError(t *testing.T) {
	t.Parallel()
	_, err := ReadPage(failingReaderAt{}, 0, 10, 0)
	if !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("read failure = %v, want ErrClosedPipe", err)
	}
}

func TestReadRetainedPage_ShortRead(t *testing.T) {
	t.Parallel()
	_, err := ReadPage(shortReaderAt{}, 0, 100, 0)
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("short read = %v, want ErrUnexpectedEOF", err)
	}
}

func TestReadRetainedPage_NegativeOffset(t *testing.T) {
	t.Parallel()
	_, err := ReadPage(bytes.NewReader([]byte("x")), 0, 10, -5)
	if !errors.Is(err, ErrOffsetOutOfRange) {
		t.Fatalf("expected ErrOffsetOutOfRange, got %v", err)
	}
}

func TestReadRetainedPage_OffsetBeforeRetainedStart(t *testing.T) {
	t.Parallel()
	_, err := ReadPage(bytes.NewReader([]byte("tail")), 10, 14, 5)
	if !errors.Is(err, errRetainedOffsetUnavailable) {
		t.Fatalf("expected errRetainedOffsetUnavailable, got %v", err)
	}
}

func TestReadRetainedPage_OffsetBeyondTotal(t *testing.T) {
	t.Parallel()
	_, err := ReadPage(bytes.NewReader([]byte("abc")), 0, 3, 100)
	if !errors.Is(err, ErrOffsetOutOfRange) {
		t.Fatalf("expected ErrOffsetOutOfRange, got %v", err)
	}
}

func TestReadRetainedPage_EmptyContent(t *testing.T) {
	t.Parallel()
	page, err := ReadPage(bytes.NewReader([]byte("abc")), 0, 3, 3)
	if err != nil {
		t.Fatalf("ReadPage at EOF: %v", err)
	}
	if page.BytesReturned != 0 || page.Data != "" || page.Continuation != nil {
		t.Fatalf("EOF page = %+v", page)
	}
}

func decodeRetainedPage(t *testing.T, page Page) []byte {
	t.Helper()
	switch page.Encoding {
	case "utf8":
		return []byte(page.Data)
	case "base64":
		decoded, err := base64.StdEncoding.DecodeString(page.Data)
		if err != nil {
			t.Fatalf("decode page: %v", err)
		}
		return decoded
	default:
		t.Fatalf("unknown page encoding %q", page.Encoding)
		return nil
	}
}

type failingReaderAt struct{}

func (failingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	return 0, io.ErrClosedPipe
}

type shortReaderAt struct{}

func (shortReaderAt) ReadAt(p []byte, off int64) (int, error) {
	return 1, nil // always returns 1 byte, not enough
}
