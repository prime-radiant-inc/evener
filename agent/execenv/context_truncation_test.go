package execenv

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// ctxOmissionPattern captures the count a context-truncation marker reports.
var ctxOmissionPattern = regexp.MustCompile(`^\[\.\.\. (\d+) bytes omitted \.\.\.\]`)

// TestTruncateContextLineReportsTheBytesItRemoves pins the omission count to
// the bytes the marker actually replaced. The marker's own length depends on
// the digit width of the count it reports, so a count computed from a
// one-digit placeholder while the tail is sliced with the final marker's
// length removes one more byte than it admits: a 150-byte line trimmed to 100
// reported 75 omitted but dropped 76.
func TestTruncateContextLineReportsTheBytesItRemoves(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ n, keep int }{
		{150, 100},
		{128, 64},
		{1000, 100},
		{1500, 200},
		{20000, 32},
		{1000, 20}, // no room for any tail: the marker alone, disclosing all of it
	} {
		text := strings.Repeat("x", tc.n)
		out := truncateContextLine([]byte(text), tc.keep)
		m := ctxOmissionPattern.FindStringSubmatch(out)
		if m == nil {
			t.Fatalf("truncateContextLine(%d-byte line, keep %d) = %q, want an omission marker", tc.n, tc.keep, out)
		}
		reported, err := strconv.Atoi(m[1])
		if err != nil {
			t.Fatalf("truncateContextLine(%d-byte line, keep %d): unparsable count %q", tc.n, tc.keep, m[1])
		}
		removed := tc.n - (len(out) - len(m[0]))
		if reported != removed {
			t.Fatalf("truncateContextLine(%d-byte line, keep %d) reports %d bytes omitted but removes %d (%q)", tc.n, tc.keep, reported, removed, out)
		}
	}
}

// TestGrepWholeFileFeedEmitsBeforeContextWhole pins the in-memory scan's
// before-context against the streaming bound: a file read whole holds its
// lines as views of the caller's buffer, so a long context line is emitted in
// full, bounded only by the retained-output budget the emitted row already
// answers to. The per-line clipping is the streaming windows' own necessity —
// their buffer scrolls, so the context ring there must own, and bound, what
// it holds.
func TestGrepWholeFileFeedEmitsBeforeContextWhole(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 1<<20) // past the per-line share context_lines=10 allots, well under the retained cap
	a, err := newGrepAccum("needle", false, 100, "content", 10)
	if err != nil {
		t.Fatalf("newGrepAccum: %v", err)
	}
	if a.feed("log.jsonl", []byte(long+"\nneedle\n")) {
		t.Fatal("a two-line file stopped the walk")
	}
	out := a.finish()
	if !strings.Contains(out, "-1-"+long) {
		t.Fatalf("the whole-file scan clipped its before-context line: %d-byte output", len(out))
	}
	if strings.Contains(out, "bytes omitted") {
		t.Fatalf("the whole-file scan disclosed a context clip that never happened: %q", out[:min(len(out), 120)])
	}

	// The streaming windows are the other policy, and must stay so: their
	// views die with the window that holds them, so the context ring owns a
	// copy clipped to its share — the clip the marker discloses.
	path := filepath.Join(t.TempDir(), "corpus.txt")
	if err := os.WriteFile(path, []byte(long+"\nneedle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	streamed, err := newGrepAccum("needle", false, 100, "content", 10)
	if err != nil {
		t.Fatalf("newGrepAccum: %v", err)
	}
	if _, err := streamed.feedLargeFile(t.Context(), f); err != nil {
		t.Fatalf("feedLargeFile: %v", err)
	}
	streamedOut := streamed.finish()
	if !strings.Contains(streamedOut, "needle") {
		t.Fatalf("the streaming scan lost the match: %q", streamedOut[:min(len(streamedOut), 120)])
	}
	if !strings.Contains(streamedOut, "bytes omitted") {
		t.Fatalf("the streaming scan stopped clipping its held before-context: %d-byte output", len(streamedOut))
	}
}
