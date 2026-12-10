package execenv

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

// countRemainingLinesReference is the retired per-line loop, kept as the
// differential oracle: count newlines without inspecting bytes for NUL, adding
// one for a final unterminated line. inLine says the window stopped partway
// through a line (its terminator has not been seen).
func countRemainingLinesReference(ctx context.Context, pending *[]byte, refill func() (bool, error), inLine bool) (int, error) {
	count := 0
	sawBytes := inLine
	for {
		cur := *pending
		if len(cur) > 0 {
			sawBytes = true
			pos := 0
			for {
				i := bytes.IndexByte(cur[pos:], '\n')
				if i < 0 {
					break
				}
				count++
				pos += i + 1
				sawBytes = false
			}
			if pos < len(cur) {
				sawBytes = true
			}
			*pending = nil
		}
		ok, err := refill()
		if err != nil {
			return 0, err
		}
		if !ok {
			if sawBytes {
				count++
			}
			return count, nil
		}
		if err := ctx.Err(); err != nil {
			return 0, err
		}
	}
}

// countRemainingInChunks feeds countRemainingLines an initial pending slice and
// a refill over chunks, the shape the scanners hand it after their window.
func countRemainingInChunks(t *testing.T, count func(context.Context, *[]byte, func() (bool, error), bool) (int, error), initial []byte, chunks [][]byte, inLine bool) (int, error) {
	t.Helper()
	pending := initial
	next := 0
	refill := func() (bool, error) {
		if next >= len(chunks) {
			return false, nil
		}
		pending = chunks[next]
		next++
		return true, nil
	}
	return count(t.Context(), &pending, refill, inLine)
}

// TestCountRemainingLinesMatchesRetiredLoop is the differential for the
// bytes.Count rewrite: every body is counted through both loops at every chunk
// size, with and without a line already in flight. The bodies pin the boundary
// rules the loop must keep: a newline ends its line, a final unterminated
// fragment is one more line, and an empty tail is no line at all.
func TestCountRemainingLinesMatchesRetiredLoop(t *testing.T) {
	t.Parallel()
	bodies := []string{
		"",
		"a",
		"a\n",
		"\n",
		"\n\n",
		"a\nb",
		"a\nb\n",
		"a\nb\nc",
		"a\r\nb\r\n",
		"row\nrow\nrow\n",
		"row\nrow\nrow",
		"trailing blank\n\n\n",
		"no newline at all but long enough to cross chunks",
		"first\nsecond\nthird\nfourth\nfifth\n",
	}
	chunkSizes := []int{1, 2, 3, 5, 7, 64, 1 << 20}
	for _, body := range bodies {
		for _, size := range chunkSizes {
			var chunks [][]byte
			for rest := []byte(body); len(rest) > 0; {
				n := min(size, len(rest))
				chunks = append(chunks, rest[:n])
				rest = rest[n:]
			}
			for _, inLine := range []bool{false, true} {
				for _, initial := range [][]byte{nil, []byte("head of a line")} {
					got, gotErr := countRemainingInChunks(t, countRemainingLines, initial, chunks, inLine)
					want, wantErr := countRemainingInChunks(t, countRemainingLinesReference, initial, chunks, inLine)
					if (gotErr == nil) != (wantErr == nil) || got != want {
						t.Errorf("body=%q chunk=%d inLine=%v initial=%q: got (%d, %v), want (%d, %v)",
							body, size, inLine, initial, got, gotErr, want, wantErr)
					}
				}
			}
		}
	}
}

// TestCountRemainingLinesPropagatesRefillFailure pins the error arm both loops
// share: a refill failure is reported, not counted as EOF.
func TestCountRemainingLinesPropagatesRefillFailure(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("refill-sentinel")
	pending := []byte("partial")
	refill := func() (bool, error) { return false, sentinel }
	if _, err := countRemainingLines(t.Context(), &pending, refill, false); !errors.Is(err, sentinel) {
		t.Fatalf("refill failure = %v, want sentinel", err)
	}
}

// BenchmarkCountRemainingLines prices the post-window newline count of a
// two-megabyte file: the shape a bounded read of a file at or below
// ReadTotalLinesScanCap pays when it stops before EOF.
func BenchmarkCountRemainingLines(b *testing.B) {
	const (
		row   = "a representative row of text\n"
		chunk = readWindowChunk
	)
	body := bytes.Repeat([]byte(row), (2<<20)/len(row))
	chunks := make([][]byte, 0, (len(body)+chunk-1)/chunk)
	for rest := body; len(rest) > 0; {
		n := min(chunk, len(rest))
		chunks = append(chunks, rest[:n])
		rest = rest[n:]
	}
	run := func(b *testing.B, count func(context.Context, *[]byte, func() (bool, error), bool) (int, error)) {
		b.Helper()
		b.ReportAllocs()
		b.SetBytes(int64(len(body)))
		for i := 0; i < b.N; i++ {
			pending := []byte(nil)
			next := 0
			refill := func() (bool, error) {
				if next >= len(chunks) {
					return false, nil
				}
				pending = chunks[next]
				next++
				return true, nil
			}
			if _, err := count(context.Background(), &pending, refill, false); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.Run("bytes_count", func(b *testing.B) { run(b, countRemainingLines) })
	b.Run("retired", func(b *testing.B) { run(b, countRemainingLinesReference) })
}
