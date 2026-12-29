package admission

import "testing"

// TestCovFirstQueueLine covers the preview line's first-line selection.
func TestCovFirstQueueLine(t *testing.T) {
	t.Parallel()
	// No newline — returns full string with trailing CR trimmed.
	if got := firstQueueLine("hello"); got != "hello" {
		t.Fatalf("no newline: got %q", got)
	}

	// With newline — returns first line.
	if got := firstQueueLine("line1\nline2\nline3"); got != "line1" {
		t.Fatalf("with newline: got %q", got)
	}

	// Trailing CR trimmed.
	if got := firstQueueLine("hello\r"); got != "hello" {
		t.Fatalf("trailing CR: got %q", got)
	}

	// Newline + trailing CR on first line.
	if got := firstQueueLine("hello\r\nworld"); got != "hello" {
		t.Fatalf("CR+newline: got %q", got)
	}

	// Empty string.
	if got := firstQueueLine(""); got != "" {
		t.Fatalf("empty: got %q", got)
	}

	// Only newline.
	if got := firstQueueLine("\nrest"); got != "" {
		t.Fatalf("only newline: got %q", got)
	}
}

// TestCovQueuedEntryPreviewLine covers Input.PreviewLine.
func TestCovQueuedEntryPreviewLine(t *testing.T) {
	t.Parallel()
	// Text present — returns first line.
	got := (Input[testImage]{Text: "hello world"}).PreviewLine()
	if got != "hello world" {
		t.Fatalf("text present: got %q", got)
	}

	// Text with newline — first line only.
	got = (Input[testImage]{Text: "line1\nline2"}).PreviewLine()
	if got != "line1" {
		t.Fatalf("multiline text: got %q", got)
	}

	// Empty text, one image — [image].
	got = (Input[testImage]{Images: []testImage{{}}}).PreviewLine()
	if got != "[image]" {
		t.Fatalf("one image: got %q", got)
	}

	// Empty text, multiple images — [N images].
	got = (Input[testImage]{Images: []testImage{{}, {}, {}}}).PreviewLine()
	if got != "[3 images]" {
		t.Fatalf("3 images: got %q", got)
	}

	// Empty text, no images — empty.
	got = (Input[testImage]{}).PreviewLine()
	if got != "" {
		t.Fatalf("empty entry: got %q", got)
	}

	// Whitespace-only text, one image — [image].
	got = (Input[testImage]{Text: "  \n  ", Images: []testImage{{}}}).PreviewLine()
	if got != "[image]" {
		t.Fatalf("whitespace text + image: got %q", got)
	}
}
