package execenv

import (
	"strings"
	"testing"
	"unsafe"
)

func TestGrepAccum_ClonesRowTextAwayFromFileBuffer(t *testing.T) {
	t.Parallel()

	// A retained row whose string data still lies inside the string it was cut
	// from would pin that whole string in memory.
	backing := strings.Repeat("y", 256<<10) + "\nshort_marker_hit\n" + strings.Repeat("z", 256<<10)
	bStart := uintptr(unsafe.Pointer(unsafe.StringData(backing)))
	bEnd := bStart + uintptr(len(backing))
	idx := strings.Index(backing, "short_marker_hit")
	sub := backing[idx : idx+len("short_marker_hit")]

	a, err := newGrepAccum("short_marker_hit", false, 10, "content", 0)
	if err != nil {
		t.Fatalf("newGrepAccum: %v", err)
	}
	a.emitLine("big.log", "big.log", false, 1, ":", sub)
	if len(a.rows) != 1 {
		t.Fatalf("rows = %+v, want 1 row", a.rows)
	}
	rowPtr := uintptr(unsafe.Pointer(unsafe.StringData(a.rows[0].Text)))
	if rowPtr >= bStart && rowPtr < bEnd {
		t.Fatalf("row.Text aliases large backing string (ptr=0x%x in [0x%x, 0x%x))", rowPtr, bStart, bEnd)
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
