package admission

import (
	"strconv"
	"strings"
	"testing"
	"unicode"

	"primeradiant.com/evener/agent/schema"
)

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

func TestS2Cov_QueuedEntryPreviewLine(t *testing.T) {
	t.Parallel()
	const caption = "hello world"
	for _, entry := range []Input[testImage]{
		{Text: caption},
		{Text: caption + "\nsecond line"},
		{Text: caption + "\r\nsecond line", Images: []testImage{{}}},
		{Text: caption, Files: []schema.AttachedFile{{Path: "p"}}},
	} {
		if got := entry.PreviewLine(); got != caption {
			t.Errorf("first line of %+v = %q, want %q", entry, got, caption)
		}
	}
}

func TestCovQueuedEntryPreviewLine(t *testing.T) {
	t.Parallel()
	if got := (Input[testImage]{}).PreviewLine(); got != "" {
		t.Fatalf("empty entry: got %q", got)
	}
	entry := Input[testImage]{Images: []testImage{{}}}
	one := entry.PreviewLine()
	if one == "" {
		t.Fatal("missing single image preview")
	}
	for _, blank := range []string{"   ", "  \n  "} {
		entry.Text = blank
		if got := entry.PreviewLine(); got != one {
			t.Errorf("blank caption %q changed the image preview from %q to %q", blank, one, got)
		}
	}
	for _, n := range []int{2, 3} {
		images := Input[testImage]{Images: make([]testImage, n)}.PreviewLine()
		files := Input[testImage]{Files: make([]schema.AttachedFile, n)}.PreviewLine()
		if images == one || images == files || !strings.Contains(images, strconv.Itoa(n)) || !strings.Contains(files, strconv.Itoa(n)) {
			t.Errorf("previews %q and %q do not distinguish %d images from %d files", images, files, n, n)
		}
	}
}

func TestQueuedEntryPreviewLineIntegration(t *testing.T) {
	t.Parallel()
	t.Run("text", func(t *testing.T) {
		preview := Input[testImage]{Text: "first line\nsecond line"}.PreviewLine()
		if preview != "first line" {
			t.Fatalf("preview = %q", preview)
		}
	})
	for _, tc := range []struct {
		name string
		n    int
	}{
		{"single image", 1},
		{"multiple images", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			preview := Input[testImage]{Images: make([]testImage, tc.n)}.PreviewLine()
			files := Input[testImage]{Files: make([]schema.AttachedFile, tc.n)}.PreviewLine()
			if preview == "" || preview == files {
				t.Fatalf("image preview %q, file preview %q", preview, files)
			}
			var wantCount string
			if tc.n > 1 {
				wantCount = strconv.Itoa(tc.n)
			}
			if count := strings.TrimFunc(preview, func(r rune) bool { return !unicode.IsDigit(r) }); count != wantCount {
				t.Fatalf("count in preview %q = %q, want %q", preview, count, wantCount)
			}
		})
	}
	t.Run("empty", func(t *testing.T) {
		preview := Input[testImage]{}.PreviewLine()
		if preview != "" {
			t.Fatalf("preview = %q", preview)
		}
	})
}
