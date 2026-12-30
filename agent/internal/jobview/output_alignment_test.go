package jobview

import (
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/jobstore"
)

// Only a window's own cut can trim bytes. The page offset must count the
// returned tail, even when alignment made it shorter than the requested size.
func checkEdgeWindow(t *testing.T, content string, maxBytes int, fromHead bool, want string) []byte {
	t.Helper()
	got, err := ReadClosedOutput(writeOutputFixture(t, content), nil, maxBytes, fromHead)
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Content) != want || got.TotalBytes != int64(len(content)) || got.Truncated != (len(content) > maxBytes) {
		t.Fatalf("window = (%x, %d, %v), want (%x, %d, %v)", got.Content, got.TotalBytes, got.Truncated, want, len(content), len(content) > maxBytes)
	}
	if !fromHead {
		page, found, err := OutputPageResult(jobstore.OutputWindowSnapshot{
			Content: got.Content, Start: got.TotalBytes - int64(len(got.Content)), End: got.TotalBytes, TotalBytes: got.TotalBytes,
		}, true, nil)
		if err != nil || !found || page.OffsetBytes != int64(len(content)-len(want)) || page.TotalBytes-page.OffsetBytes != int64(len(got.Content)) {
			t.Fatalf("tail projection = %+v, found=%v err=%v, want offset %d describing %d bytes", page, found, err, len(content)-len(want), len(want))
		}
	}
	return got.Content
}

func TestReadClosedJobOutputHeadAlignsMidRuneWindowEnd(t *testing.T) {
	t.Parallel()
	out := checkEdgeWindow(t, "😀😀", 6, true, "😀")
	if !utf8.Valid(out) {
		t.Fatalf("head is not valid UTF-8: %x", out)
	}
}

func TestReadClosedJobOutputTailAlignsMidRuneWindowStart(t *testing.T) {
	t.Parallel()
	out := checkEdgeWindow(t, "😀😀", 6, false, "😀")
	if !utf8.Valid(out) {
		t.Fatalf("tail is not valid UTF-8: %x", out)
	}
	if r, _ := utf8.DecodeRune(out); r == utf8.RuneError {
		t.Fatalf("tail starts with a replacement character: %x", out)
	}
}

func TestReadClosedJobOutputHeadWindowEdges(t *testing.T) {
	t.Parallel()
	checkEdgeWindow(t, "😀😀", 4, true, "😀")
	checkEdgeWindow(t, "😀", 2, true, "")
	checkASCIIWindows(t, true)
}

func TestReadClosedJobOutputTailWindowOnRuneBoundaryUnchanged(t *testing.T) {
	t.Parallel()
	checkEdgeWindow(t, "😀😀", 4, false, "😀")
}

func TestReadClosedJobOutputTailWindowNarrowerThanRuneIsEmpty(t *testing.T) {
	t.Parallel()
	checkEdgeWindow(t, "😀", 2, false, "")
}

func TestReadClosedJobOutputTailASCIIWindowsByteIdentical(t *testing.T) {
	t.Parallel()
	checkASCIIWindows(t, false)
}

func checkASCIIWindows(t *testing.T, fromHead bool) {
	t.Helper()
	const content = "abcdefghij"
	path := writeOutputFixture(t, content)
	for n := 0; n <= len(content)+2; n++ {
		size := min(n, len(content))
		want := content[len(content)-size:]
		if fromHead {
			want = content[:size]
		}
		got, err := ReadClosedOutput(path, nil, n, fromHead)
		if err != nil || string(got.Content) != want {
			t.Fatalf("window(%d) = %q, %v, want %q", n, got.Content, err, want)
		}
	}
}

func TestReadClosedJobOutputHeadKeepsWholeFileIntact(t *testing.T) {
	t.Parallel()
	content := string([]byte{'a', 'b', 0xF0, 0x9F})
	checkEdgeWindow(t, content, 10, true, content)
}

// Binary output is legal here, and alignment must not censor it. It skips
// CONTINUATION bytes at the window start and nothing else: a window opening on a
// byte that is invalid UTF-8 but not a continuation byte passes through whole, a
// whole retained file that happens to start with continuation bytes is never
// cut (we did not make that cut), and a run of continuation bytes longer than
// any rune could leave loses only the three a 4-byte rune could account for.
func TestReadClosedJobOutputTailKeepsInvalidUTF8(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		content []byte
		bytes   int
		want    []byte
	}{
		{
			name:    "invalid lead byte at the cut",
			content: []byte{'a', 'b', 0xFF, 0xFE, 'c'},
			bytes:   3,
			want:    []byte{0xFF, 0xFE, 'c'},
		},
		{
			name:    "whole file fits, continuation bytes first",
			content: []byte{0x80, 0x81, 0x82, 0x83},
			bytes:   10,
			want:    []byte{0x80, 0x81, 0x82, 0x83},
		},
		{
			name:    "continuation run longer than a rune keeps the rest",
			content: []byte{0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80},
			bytes:   6,
			want:    []byte{0x80, 0x80, 0x80},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			checkEdgeWindow(t, string(tc.content), tc.bytes, false, string(tc.want))
		})
	}
}
