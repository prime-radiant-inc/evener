package tool

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestApplyPatchMismatchAfterMatchingPrefix(t *testing.T) {
	dir := t.TempDir()
	content := strings.Join([]string{
		"func first() {",
		"\tmodel := \"openai/gpt-5\"",
		"\treturn model",
		"}",
		"",
		"func second() {",
		"\tmodel := \"openai/gpt-5\"",
		"\tconfig := loadConfig()",
		"\treturn config",
		"}",
		"",
	}, "\n")
	if err := os.WriteFile(filepath.Join(dir, "f.go"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	patch := "*** Begin Patch\n*** Update File: f.go\n@@\n \tmodel := \"openai/gpt-5\"\n \tconfig := loadConfig()\n \tMISSING_LINE()\n+\tadded()\n*** End Patch\n"
	_, _, err := ApplyPatch(t.Context(), testMutator(dir), patch)
	if err == nil {
		t.Fatal("expected patch mismatch")
	}
	assertPatchMismatch(t, err, 2, "\tMISSING_LINE()", "\treturn config", 9)
}

func TestNearestIndexesSelection(t *testing.T) {
	cases := []struct {
		name       string
		indexes    []int
		failedLine int
		limit      int
		want       []int
	}{
		{name: "passthrough len<=limit", indexes: []int{3, 1, 2}, failedLine: 0, limit: 5, want: []int{3, 1, 2}},
		{name: "prefix when no failed line", indexes: []int{10, 20, 30, 40}, failedLine: 0, limit: 2, want: []int{10, 20}},
		{name: "distance sort around failed line", indexes: []int{0, 5, 10}, failedLine: 7, limit: 2, want: []int{5, 10}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := nearestIndexes(tc.indexes, tc.failedLine, tc.limit)
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("got %v, want %v", got, tc.want)
				}
			}
		})
	}
}

func TestSeekLineSequenceTiers(t *testing.T) {
	cases := []struct {
		name    string
		lines   []string
		pattern []string
		start   int
		want    int
	}{
		{name: "empty pattern returns start", lines: []string{"a", "b"}, pattern: nil, start: 1, want: 1},
		{name: "pattern longer than lines", lines: []string{"a"}, pattern: []string{"a", "b"}, start: 0, want: -1},
		{name: "start past end", lines: []string{"a", "b", "c"}, pattern: []string{"a"}, start: 5, want: -1},
		{name: "exact match", lines: []string{"alpha", "beta", "gamma"}, pattern: []string{"beta"}, start: 0, want: 1},
		{name: "trim-right match", lines: []string{"beta  ", "x"}, pattern: []string{"beta"}, start: 0, want: 0},
		{name: "trim-both match", lines: []string{"  beta"}, pattern: []string{"beta"}, start: 0, want: 0},
		{name: "unicode-normalized match", lines: []string{"say “hi”"}, pattern: []string{"say \"hi\""}, start: 0, want: 0},
		{name: "fuzzy internal whitespace match", lines: []string{"const  value = 1"}, pattern: []string{"const value = 1"}, start: 0, want: 0},
		{name: "no match", lines: []string{"a", "b"}, pattern: []string{"zzz"}, start: 0, want: -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := seekLineSequence(tc.lines, tc.pattern, tc.start); got != tc.want {
				t.Fatalf("seekLineSequence = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestIndexOfLineNormalization(t *testing.T) {
	cases := []struct {
		name  string
		lines []string
		want  string
		start int
		exp   int
	}{
		{name: "exact", lines: []string{"a", "b", "c"}, want: "b", start: 0, exp: 1},
		{name: "whitespace normalized", lines: []string{"a", "  b  c "}, want: "b c", start: 0, exp: 1},
		{name: "unicode normalized", lines: []string{"say “hi”"}, want: "say \"hi\"", start: 0, exp: 0},
		{name: "not found", lines: []string{"a"}, want: "zzz", start: 0, exp: -1},
		{name: "blank want returns not found", lines: []string{"a", "b"}, want: "   ", start: 0, exp: -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := indexOfLine(tc.lines, tc.want, tc.start); got != tc.exp {
				t.Fatalf("indexOfLine = %d, want %d", got, tc.exp)
			}
		})
	}
}

func TestParseV4APatchErrors(t *testing.T) {
	cases := []struct {
		name    string
		patch   string
		wantSub string
	}{
		{
			name:    "missing begin patch",
			patch:   "not a patch\n",
			wantSub: "expected '*** Begin Patch'",
		},
		{
			name:    "missing end patch",
			patch:   "*** Begin Patch\n*** Add File: x.txt\n+hi",
			wantSub: "missing '*** End Patch'",
		},
		{
			name:    "add file expecting plus line",
			patch:   "*** Begin Patch\n*** Add File: x.txt\nnot a plus\n*** End Patch\n",
			wantSub: "expected '+' line",
		},
		{
			name:    "unexpected line",
			patch:   "*** Begin Patch\nrandom junk\n*** End Patch\n",
			wantSub: "unexpected line",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseV4APatch(tc.patch)
			if err == nil {
				t.Fatalf("expected error for patch %q", tc.patch)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("error %q missing %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestLineAtBounds(t *testing.T) {
	lines := []string{"a", "b"}
	if lineAt(lines, -1) != "" {
		t.Errorf("negative idx should return empty")
	}
	if lineAt(lines, 2) != "" {
		t.Errorf("out-of-range idx should return empty")
	}
	if lineAt(lines, 1) != "b" {
		t.Errorf("in-range idx wrong")
	}
}

func TestLineMatchesModeTiers(t *testing.T) {
	cases := []struct {
		name string
		a    string
		b    string
		mode lineMatchMode
		want bool
	}{
		{name: "exact equal", a: "x", b: "x", mode: matchExact, want: true},
		{name: "trim right", a: "x  ", b: "x", mode: matchTrimRight, want: true},
		{name: "trim both", a: "  x  ", b: "x", mode: matchTrimBoth, want: true},
		{name: "unicode normalized", a: " x ", b: "x", mode: matchUnicodeNormalized, want: true},
		{name: "fuzzy line", a: "x", b: "x", mode: matchFuzzyLine, want: true},
		{name: "unknown mode", a: "x", b: "x", mode: lineMatchMode(999), want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := lineMatchesMode(tc.a, tc.b, tc.mode); got != tc.want {
				t.Errorf("lineMatchesMode(%q, %q, %v) = %v, want %v", tc.a, tc.b, tc.mode, got, tc.want)
			}
		})
	}
}

func TestHintFromHunk(t *testing.T) {
	if got := hintFromHunk([]string{" one", "-two", "+TWO"}); got != "" {
		t.Errorf("hintFromHunk with no @@ = %q, want empty", got)
	}
	if got := hintFromHunk([]string{"@@ funcSig", " one"}); got != "funcSig" {
		t.Errorf("hintFromHunk = %q", got)
	}
}

func TestFormatExpectedLines(t *testing.T) {
	many := make([]string, 15)
	for i := range many {
		many[i] = "line"
	}
	out := formatExpectedLines(many)
	if !strings.Contains(out, "3 more lines omitted") {
		t.Errorf("expected omission note, got:\n%s", out)
	}

	short := formatExpectedLines([]string{"only"})
	if strings.Contains(short, "omitted") {
		t.Errorf("short list should not omit: %s", short)
	}
}

func TestMismatchLineForMissingSequence(t *testing.T) {
	cases := []struct {
		name       string
		lines      []string
		want       string
		searchFrom int
		wantLine   int
	}{
		{name: "no match fallback", lines: []string{"a", "b", "c"}, want: "zzz", searchFrom: 1, wantLine: 2},
		{name: "empty file", lines: nil, want: "x", searchFrom: 0, wantLine: 0},
		{name: "match returns one-based line", lines: []string{"a", "target", "c"}, want: "target", searchFrom: 0, wantLine: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mismatchLineForMissingSequence(tc.lines, tc.want, tc.searchFrom); got != tc.wantLine {
				t.Errorf("mismatchLineForMissingSequence = %d, want %d", got, tc.wantLine)
			}
		})
	}
}

// ApplyPatch returns an error when an Update targets a file that does not
// exist.
func TestApplyPatchUpdateMissingFile(t *testing.T) {
	dir := t.TempDir()
	patch := "*** Begin Patch\n*** Update File: nope.txt\n@@\n one\n-two\n+TWO\n three\n*** End Patch\n"
	if _, _, err := ApplyPatch(t.Context(), testMutator(dir), patch); err == nil {
		t.Fatalf("expected error updating a missing file")
	}
}

// A confined policy rejects deletion outside its root.
func TestApplyPatchDeleteTraversalRejected(t *testing.T) {
	dir := t.TempDir()
	patch := "*** Begin Patch\n*** Delete File: ../escape.txt\n*** End Patch\n"
	if _, _, err := ApplyPatch(t.Context(), confinedPatchMutator(t, dir), patch); err == nil {
		t.Fatalf("expected traversal delete to be rejected")
	}
	_ = os.WriteFile(filepath.Join(dir, "gone.txt"), []byte("x\n"), 0o644)
	if _, _, err := ApplyPatch(t.Context(), confinedPatchMutator(t, dir), "*** Begin Patch\n*** Delete File: gone.txt\n*** End Patch\n"); err != nil {
		t.Fatalf("normal delete failed: %v", err)
	}
}
