package retainedoutput

import (
	"bufio"
	"bytes"
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
)

func TestAppendRetainedHistory(t *testing.T) {
	t.Parallel()
	// contextLines == 0: history is truncated to empty.
	h := []string{"a", "b"}
	h = appendRetainedHistory(h, "c", 0)
	if len(h) != 0 {
		t.Fatalf("expected empty history for contextLines=0, got %v", h)
	}

	// contextLines == 2: history accumulates up to 2 entries.
	h = appendRetainedHistory(nil, "a", 2)
	h = appendRetainedHistory(h, "b", 2)
	h = appendRetainedHistory(h, "c", 2)
	if len(h) != 2 || h[0] != "b" || h[1] != "c" {
		t.Fatalf("expected [b c], got %v", h)
	}
}

func TestRetainedAfterContext(t *testing.T) {
	t.Parallel()
	// contextLines == 0: returns nil.
	if got := retainedAfterContext(nil, 0, false); got != nil {
		t.Fatalf("expected nil for contextLines=0, got %v", got)
	}

	// Normal case with 2 context lines.
	lines := []retainedSearchLine{
		{content: []byte("a"), complete: true},
		{content: []byte("b"), complete: true},
		{content: []byte("c"), complete: true},
	}
	got := retainedAfterContext(lines, 2, false)
	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("expected [a b], got %v", got)
	}

	// Oversized line should be skipped.
	lines = []retainedSearchLine{
		{content: nil, oversized: true},
		{content: []byte("ok"), complete: true},
	}
	got = retainedAfterContext(lines, 2, false)
	if len(got) != 1 || got[0] != "ok" {
		t.Fatalf("expected [ok], got %v", got)
	}

	// Incomplete line with deferEOF should be skipped.
	lines = []retainedSearchLine{
		{content: []byte("partial"), complete: false},
		{content: []byte("ok"), complete: true},
	}
	got = retainedAfterContext(lines, 2, true)
	if len(got) != 1 || got[0] != "ok" {
		t.Fatalf("expected [ok], got %v", got)
	}
}

func TestValidateRetainedWindow(t *testing.T) {
	t.Parallel()
	// Valid window.
	w := jobstore.OutputWindowSnapshot{
		RetainedStart: 0, TotalBytes: 100, Start: 0, End: 10, Content: make([]byte, 10),
	}
	if err := validateRetainedWindow(w, 0); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Invalid: RetainedStart < 0.
	w.RetainedStart = -1
	if err := validateRetainedWindow(w, 0); err == nil {
		t.Fatal("expected error for negative RetainedStart")
	}
	w.RetainedStart = 0

	// Invalid: TotalBytes < RetainedStart.
	w.TotalBytes = -1
	if err := validateRetainedWindow(w, 0); err == nil {
		t.Fatal("expected error for TotalBytes < RetainedStart")
	}
	w.TotalBytes = 100

	// Invalid: Start != requested.
	if err := validateRetainedWindow(w, 5); err == nil {
		t.Fatal("expected error for Start != requested")
	}

	// Invalid: End < Start.
	w.End = -1
	if err := validateRetainedWindow(w, 0); err == nil {
		t.Fatal("expected error for End < Start")
	}
	w.End = 10

	// Invalid: End > TotalBytes.
	w.End = 200
	if err := validateRetainedWindow(w, 0); err == nil {
		t.Fatal("expected error for End > TotalBytes")
	}
	w.End = 10

	// Invalid: content length mismatch.
	w.Content = make([]byte, 5)
	if err := validateRetainedWindow(w, 0); err == nil {
		t.Fatal("expected error for content length mismatch")
	}
	w.Content = make([]byte, 10)

	// Invalid: requested < RetainedStart (pruned).
	w.RetainedStart = 10
	if err := validateRetainedWindow(w, 0); err == nil {
		t.Fatal("expected error for pruned offset")
	}
}

func TestRetainedLineScanner_Next(t *testing.T) {
	t.Parallel()
	// Empty input — returns false, no error.
	s := &retainedLineScanner{
		r:      bufio.NewReader(bytes.NewBuffer(nil)),
		offset: 0,
	}
	line, ok, err := s.next()
	if ok || err != nil {
		t.Fatalf("empty input: ok=%v err=%v", ok, err)
	}

	// Single line without newline at EOF.
	s = &retainedLineScanner{
		r:      bufio.NewReader(bytes.NewBufferString("hello")),
		offset: 0,
	}
	line, ok, err = s.next()
	if !ok || err != nil {
		t.Fatalf("no newline: ok=%v err=%v", ok, err)
	}
	if line.complete {
		t.Fatal("expected incomplete line without newline")
	}
	if string(line.content) != "hello" {
		t.Fatalf("content = %q", line.content)
	}
}

func TestNextRetainedSearchLine_PendingAndEOF(t *testing.T) {
	t.Parallel()
	// Pending lines are returned first.
	pending := []retainedSearchLine{{content: []byte("pending"), start: 0, end: 7, complete: true}}
	eof := false
	scanner := &retainedLineScanner{r: bufio.NewReader(bytes.NewBuffer(nil)), offset: 0}
	line, ok, err := nextRetainedSearchLine(scanner, &pending, &eof)
	if !ok || err != nil || string(line.content) != "pending" {
		t.Fatalf("pending: ok=%v err=%v line=%+v", ok, err, line)
	}
	if len(pending) != 0 {
		t.Fatal("pending not drained")
	}

	// EOF returns false, no error.
	eof = true
	_, ok, err = nextRetainedSearchLine(scanner, &pending, &eof)
	if ok || err != nil {
		t.Fatalf("eof: ok=%v err=%v", ok, err)
	}
}

func TestFinishRetainedSearchLine(t *testing.T) {
	t.Parallel()
	// Oversized line returns as-is.
	line := retainedSearchLine{oversized: true}
	if got := finishRetainedSearchLine(line, []byte("x")); !got.oversized {
		t.Fatal("oversized line should remain oversized")
	}

	// Complete line with trailing newline strips it.
	line = retainedSearchLine{complete: true}
	got := finishRetainedSearchLine(line, []byte("hello\n"))
	if string(got.content) != "hello" {
		t.Fatalf("content = %q, want 'hello'", got.content)
	}

	// Complete line with \r\n strips both.
	line = retainedSearchLine{complete: true}
	got = finishRetainedSearchLine(line, []byte("hello\r\n"))
	if string(got.content) != "hello" {
		t.Fatalf("content = %q, want 'hello'", got.content)
	}

	// Content exceeding max line bytes becomes oversized.
	line = retainedSearchLine{complete: true}
	longContent := bytes.Repeat([]byte("x"), retainedSearchMaxLineBytes+1)
	got = finishRetainedSearchLine(line, longContent)
	if !got.oversized {
		t.Fatal("expected oversized for content > maxLineBytes")
	}
}
