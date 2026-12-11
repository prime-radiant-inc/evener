package execenv

import (
	"bytes"
	"strings"
	"testing"
	"unsafe"
)

func TestGrepAccum_ClonesRowTextAwayFromFileBuffer(t *testing.T) {
	t.Parallel()

	// Build a large file buffer containing one short match so any retained row
	// whose string data pointer still lies inside the converted file string would
	// pin the entire buffer in memory.
	pad := bytes.Repeat([]byte("x"), 256<<10)
	var content []byte
	content = append(content, pad...)
	content = append(content, '\n')
	content = append(content, []byte("short_marker_hit")...)
	content = append(content, '\n')
	content = append(content, pad...)
	content = append(content, '\n')

	a, err := newGrepAccum("short_marker_hit", false, 10, "content", 0)
	if err != nil {
		t.Fatalf("newGrepAccum: %v", err)
	}
	a.feed("big.log", content)
	if len(a.rows) != 1 || a.rows[0].Text != "short_marker_hit" {
		t.Fatalf("rows = %+v, want single match short_marker_hit", a.rows)
	}
	// Verify the row's Text does not share a large backing string by checking
	// that scanning a string directly via feed produces an independent allocation
	// (re-verify via unsafe pointer range against an explicit string buffer).
	textPtr := uintptr(unsafe.Pointer(unsafe.StringData(a.rows[0].Text)))
	// feed converts []byte -> string internally, so also verify via emitLine
	// directly on a known backing string whose address range we control.
	backing := strings.Repeat("y", 256<<10) + "\nshort_marker_hit\n" + strings.Repeat("z", 256<<10)
	bStart := uintptr(unsafe.Pointer(unsafe.StringData(backing)))
	bEnd := bStart + uintptr(len(backing))
	idx := strings.Index(backing, "short_marker_hit")
	sub := backing[idx : idx+len("short_marker_hit")]

	a2, err := newGrepAccum("short_marker_hit", false, 10, "content", 0)
	if err != nil {
		t.Fatalf("newGrepAccum: %v", err)
	}
	a2.emitLine("big.log", "big.log", false, 1, ":", sub)
	if len(a2.rows) != 1 {
		t.Fatalf("a2.rows = %+v, want 1 row", a2.rows)
	}
	rowPtr := uintptr(unsafe.Pointer(unsafe.StringData(a2.rows[0].Text)))
	if rowPtr >= bStart && rowPtr < bEnd {
		t.Fatalf("row.Text aliases large backing string (ptr=0x%x in [0x%x, 0x%x), textPtr=0x%x)", rowPtr, bStart, bEnd, textPtr)
	}
}

func TestGrepStream_ClippedContextLineSetsResultTruncatedOnlyWhenEmitted(t *testing.T) {
	t.Parallel()

	// Share one context width across both cases so the 1 MiB line is guaranteed
	// to exceed grepRetainedBytes/(ctxWidth+1) (~762 KiB) and get clipped in both.
	const ctxWidth = 10
	longLine := strings.Repeat("a", 1<<20)
	if len(longLine) <= grepRetainedBytes/(ctxWidth+1) {
		t.Fatalf("test setup: longLine len %d must exceed context share %d", len(longLine), grepRetainedBytes/(ctxWidth+1))
	}

	// 1. Clipped line immediately precedes the match -> emitted -> resultTruncated() must be true.
	aEmitted, err := newGrepAccum("ERROR_MARKER", false, 100, "content", ctxWidth)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := aEmitted.feedLargeFile(t.Context(), strings.NewReader(longLine+"\nERROR_MARKER\n")); err != nil {
		t.Fatal(err)
	}
	if !aEmitted.resultTruncated() {
		t.Fatal("expected resultTruncated()=true when a clipped before-context line is emitted")
	}

	// 2. Clipped line is pushed out of the 10-line ring before the match -> NOT emitted -> resultTruncated() stays false.
	aEvicted, err := newGrepAccum("ERROR_MARKER", false, 100, "content", ctxWidth)
	if err != nil {
		t.Fatal(err)
	}
	body := longLine + "\n" + strings.Repeat("filler\n", ctxWidth+2) + "ERROR_MARKER\n"
	if _, err := aEvicted.feedLargeFile(t.Context(), strings.NewReader(body)); err != nil {
		t.Fatal(err)
	}
	if aEvicted.resultTruncated() {
		t.Fatal("expected resultTruncated()=false when clipped line was evicted before the match")
	}
}
