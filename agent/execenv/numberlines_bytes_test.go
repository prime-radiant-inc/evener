package execenv

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// numberLinesGolden pins NumberLines' numbered-row contract: 1-based line
// numbers, CRLF line endings, explicit offsets and limits (including nil
// bounds), empty input, and offsets past the end of the text. Expectations
// are explicit values, so a change to the formatter cannot drift silently.
var numberLinesGolden = []struct {
	name string
	text string
	off  *int
	lim  *int
	want string
}{
	{"lone CR at end", "a\r", new(1), new(10), "1\ta\r\n"},
	{"lone CR at end offset2", "a\r", new(2), new(10), ""},
	{"CRLF single", "a\r\n", new(1), new(10), "1\ta\n"},
	{"CRLF two rows", "a\r\nb\r\n", new(1), new(10), "1\ta\n2\tb\n"},
	{"CRLF offset 2", "a\r\nb\r\n", new(2), new(10), "2\tb\n"},
	{"CRLF window 1", "a\r\nb\r\nc\r\n", new(2), new(1), "2\tb\n"},
	{"empty", "", new(1), new(10), "1\t\n"},
	{"only newline", "\n", new(1), new(10), "1\t\n"},
	{"nil offset and limit", "a", nil, nil, "1\ta\n"},
	{"offset past single line", "a\n", new(2), new(10), ""},
	{"offset past end with nil limit", "a\nb", new(5), nil, ""},
	{"trailing blanks", "a\n\n\n", new(1), new(10), "1\ta\n2\t\n3\t\n"},
	{"mixed endings", "a\r\nb\nc\r\n", new(1), new(10), "1\ta\n2\tb\n3\tc\n"},
	{"mixed endings window", "a\r\nb\nc", new(2), new(1), "2\tb\n"},
	{"CR mid line", "a\rb\nc", new(1), new(10), "1\ta\rb\n2\tc\n"},
	{"no trailing newline", "a\nb", new(2), new(10), "2\tb\n"},
}

// TestNumberLinesMatchesGolden pins the line-numbering contract against the
// golden table's explicit expectations.
func TestNumberLinesMatchesGolden(t *testing.T) {
	for _, tc := range numberLinesGolden {
		if got := NumberLines(tc.text, tc.off, tc.lim); got != tc.want {
			t.Errorf("%s: NumberLines(%q) = %q, want %q", tc.name, tc.text, got, tc.want)
		}
	}
}

// TestReadFileWindowMatchesWindowedContract confirms the read_file path still
// numbers from the requested offset and stops at the limit, on a file large
// enough that the window sits far from both ends.
func TestReadFileWindowMatchesWindowedContract(t *testing.T) {
	var sb strings.Builder
	for range 5000 {
		sb.WriteString("row\n")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "rows.txt"), []byte(sb.String()), 0o644); err != nil {
		t.Fatalf("write rows.txt: %v", err)
	}
	env := NewLocalExecutionEnvironment(dir)

	offset, limit := 2500, 3
	got, meta, err := env.ReadFileRichCtx(t.Context(), "rows.txt", &offset, &limit)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	want := "2500\trow\n2501\trow\n2502\trow\n"
	if !strings.HasPrefix(got, want) {
		t.Fatalf("window = %q, want %q", got, want)
	}
	if meta.StartLine != 2500 || meta.EndLine != 2502 || meta.TotalLines != 5000 || meta.Truncated {
		t.Fatalf("meta = %+v, want 2500..2502 of 5000 untruncated", meta)
	}
}
