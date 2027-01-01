package execenv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/sandbox"
)

// newEditFileEnv creates a fresh local environment with content written to
// path, returning the environment and the absolute file path for assertions.
func newEditFileEnv(t *testing.T, path, content string) (*LocalExecutionEnvironment, string) {
	t.Helper()
	dir := t.TempDir()
	env := NewLocalExecutionEnvironment(dir)
	if _, err := env.WriteFile(path, content); err != nil {
		t.Fatal(err)
	}
	return env, filepath.Join(dir, path)
}

// readEditFile returns the file's bytes at path, failing the test on read error.
func readEditFile(t *testing.T, path string) string {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(got)
}

// Compile-time check that the local environment implements the batch editor
// interface the table drives.
var _ BatchFileEditor = (*LocalExecutionEnvironment)(nil)

type editBatchCase struct {
	name         string
	content      string
	edits        []FileEdit
	want         string
	wantSummary  string
	refuse       bool
	wantErrHas   []string
	wantErrOmits []string
}

// TestEditFileBatch_ApplyOrRefuse pins the batch-edit contract: disjoint and
// touching spans apply in file order; a missing, empty, ambiguous, overlapping,
// or no-op batch refuses without writing; line endings, a BOM, and blank-line
// tolerance round-trip; and the finish hook runs exactly on success.
func TestEditFileBatch_ApplyOrRefuse(t *testing.T) {
	t.Parallel()

	cases := []editBatchCase{
		{
			name:    "disjoint edits in forward order",
			content: "alpha\nbeta\ngamma\n",
			edits: []FileEdit{
				{OldString: "alpha", NewString: "ALPHA"},
				{OldString: "gamma", NewString: "GAMMA"},
			},
			want: "ALPHA\nbeta\nGAMMA\n",
		},
		{
			name:    "disjoint edits in reverse order",
			content: "first\nsecond\nthird\n",
			edits: []FileEdit{
				{OldString: "third", NewString: "THIRD"},
				{OldString: "first", NewString: "FIRST"},
			},
			want: "FIRST\nsecond\nTHIRD\n",
		},
		{
			// [0,3) and [3,6) touch without overlapping.
			name:    "adjacent touching spans",
			content: "aaabbbccc",
			edits: []FileEdit{
				{OldString: "bbb", NewString: "BBB"},
				{OldString: "aaa", NewString: "AAA"},
			},
			want: "AAABBBccc",
		},
		{
			name:    "edit 0 matches edit 1 misses",
			content: "one\ntwo\nthree\n",
			edits: []FileEdit{
				{OldString: "one", NewString: "ONE"},
				{OldString: "missing", NewString: "MISSING"},
			},
			refuse: true,
		},
		{
			name:    "empty old_string in batch",
			content: "keep me\n",
			edits: []FileEdit{
				{OldString: "keep", NewString: "KEEP"},
				{OldString: "", NewString: "bad"},
			},
			refuse: true,
		},
		{
			name:    "empty edits slice",
			content: "keep me\n",
			refuse:  true,
		},
		{
			name:    "partial overlap",
			content: "abcdefg\n",
			edits: []FileEdit{
				{OldString: "abcd", NewString: "W"},
				{OldString: "cdef", NewString: "Z"},
			},
			refuse:     true,
			wantErrHas: []string{"[0]", "[1]"},
		},
		{
			name:    "nested span",
			content: "prefix middle suffix\n",
			edits: []FileEdit{
				{OldString: "prefix middle suffix", NewString: "ALL"},
				{OldString: "middle", NewString: "MID"},
			},
			refuse:     true,
			wantErrHas: []string{"[0]", "[1]"},
		},
		{
			name:    "identical duplicate edits",
			content: "unique token here\n",
			edits: []FileEdit{
				{OldString: "unique token", NewString: "ONE"},
				{OldString: "unique token", NewString: "TWO"},
			},
			refuse:     true,
			wantErrHas: []string{"[0]", "[1]"},
		},
		{
			name:    "replace_all overlapping another edit",
			content: "foo bar\nbaz bar\n",
			edits: []FileEdit{
				{OldString: "bar", NewString: "BAR", ReplaceAll: true},
				{OldString: "baz bar", NewString: "BAZ"},
			},
			refuse:     true,
			wantErrHas: []string{"[0]", "[1]"},
		},
		{
			name:    "ascii self-overlapping needle in banana is ambiguous",
			content: "banana",
			edits:   []FileEdit{{OldString: "ana", NewString: "X", ReplaceAll: false}},
			refuse:  true,
		},
		{
			name:    "replace_all consumes self-overlapping ascii matches",
			content: "banana",
			edits:   []FileEdit{{OldString: "ana", NewString: "X", ReplaceAll: true}},
			want:    "bXna",
		},
		{
			// "αβαβα" has two overlapping occurrences of "αβα": [0,6) and [4,10).
			name:    "utf8 self-overlapping needle in αβαβα is ambiguous",
			content: "αβαβα",
			edits:   []FileEdit{{OldString: "αβα", NewString: "X", ReplaceAll: false}},
			refuse:  true,
		},
		{
			name:    "replace_all consumes utf8 self-overlapping matches in αβαβα",
			content: "αβαβα",
			edits:   []FileEdit{{OldString: "αβα", NewString: "X", ReplaceAll: true}},
			want:    "Xβα",
		},
		{
			// "βαβα" has exactly one occurrence of "αβα" at [2,8); byte-stepping idx+1 must not misfire.
			name:    "utf8 single match in βαβα",
			content: "βαβα",
			edits:   []FileEdit{{OldString: "αβα", NewString: "X", ReplaceAll: false}},
			want:    "βX",
		},
		{
			// "βαβαβα" has two overlapping occurrences of "αβα" after "β".
			name:    "utf8 self-overlapping needle after prefix in βαβαβα is ambiguous",
			content: "βαβαβα",
			edits:   []FileEdit{{OldString: "αβα", NewString: "X", ReplaceAll: false}},
			refuse:  true,
		},
		{
			name:    "replace_all consumes utf8 self-overlapping matches in βαβαβα",
			content: "βαβαβα",
			edits:   []FileEdit{{OldString: "αβα", NewString: "X", ReplaceAll: true}},
			want:    "βXβα",
		},
		{
			name:    "single exact no-op",
			content: "hello world\n",
			edits:   []FileEdit{{OldString: "world", NewString: "world"}},
			refuse:  true,
		},
		{
			name:    "adjacent cancelling edits",
			content: "abc",
			edits: []FileEdit{
				{OldString: "a", NewString: "ab"},
				{OldString: "bc", NewString: "c"},
			},
			refuse: true,
		},
		{
			name:    "fuzzy whitespace cleanup succeeds",
			content: "  foo   bar  \n",
			edits:   []FileEdit{{OldString: "foo bar", NewString: "foo bar"}},
			want:    "foo bar\n",
		},
		{
			name:    "pure CRLF with UTF-8 BOM preserves BOM and CRLF",
			content: "\xEF\xBB\xBFfirst\r\nsecond\r\nthird\r\n",
			edits: []FileEdit{
				{OldString: "first", NewString: "FIRST\nLINE2"},
				{OldString: "third", NewString: "THIRD"},
			},
			want: "\xEF\xBB\xBFFIRST\r\nLINE2\r\nsecond\r\nTHIRD\r\n",
		},
		{
			name:    "editing one line in a mixed file keeps untouched line endings",
			content: "a\r\nb\nc\r\n",
			edits:   []FileEdit{{OldString: "a", NewString: "A"}},
			want:    "A\r\nb\nc\r\n",
		},
		{
			name:    "CRLF-first mixed endings use CRLF for replacements only",
			content: "a\r\nb\nc\r\n",
			edits:   []FileEdit{{OldString: "a\r\n", NewString: "A1\r\nA2\r\n"}},
			want:    "A1\r\nA2\r\nb\nc\r\n",
		},
		{
			name:    "CRLF in OldString and NewString on LF file preserves LF",
			content: "one\ntwo\nthree\n",
			edits:   []FileEdit{{OldString: "one\r\ntwo\r\n", NewString: "ONE\r\nTWO\r\n"}},
			want:    "ONE\nTWO\nthree\n",
		},
		{
			name:    "LF-first mixed endings use LF for replacements only",
			content: "a\nb\r\nc\n",
			edits:   []FileEdit{{OldString: "b", NewString: "B1\nB2"}},
			want:    "a\nB1\nB2\r\nc\n",
		},
		{
			// The lone CR inside the second line must survive the edit as a content
			// byte: match offsets and the per-line terminator bookkeeping are both
			// indexed against a CRLF-only fold, so folding the lone CR into a
			// newline would move the match window and shift every later line's
			// restored terminator.
			name:    "a lone CR in content stays content, not a line ending",
			content: "first\r\nsec\rlast\r\nthird\n",
			edits:   []FileEdit{{OldString: "sec", NewString: "SEC"}},
			want:    "first\r\nSEC\rlast\r\nthird\n",
		},
		{
			name:    "missing blank line replaces exact unique span",
			content: "function a() {\n  return 1\n}\n\nfunction boundaryRank(x) {\n  return x\n}\n",
			edits:   []FileEdit{{OldString: "}\nfunction boundaryRank(x) {", NewString: "}\n\nfunction boundaryRank(x, y) {"}},
			want:    "function a() {\n  return 1\n}\n\nfunction boundaryRank(x, y) {\n  return x\n}\n",
		},
		{
			name:    "extra blank line in old_string replaces exact unique span",
			content: "function a() {\n  return 1\n}\nfunction boundaryRank(x) {\n  return x\n}\n",
			edits:   []FileEdit{{OldString: "}\n\nfunction boundaryRank(x) {", NewString: "}\nfunction boundaryRank(x, y) {"}},
			want:    "function a() {\n  return 1\n}\nfunction boundaryRank(x, y) {\n  return x\n}\n",
		},
		{
			name:    "missing blank line combined with tabs vs spaces",
			content: "func a() {\n\tif ok {\n\t\treturn\n\t}\n\n\tfmt.Println(1)\n}\n",
			edits:   []FileEdit{{OldString: "  }\n  fmt.Println(1)", NewString: "\t}\n\n\tfmt.Println(2)"}},
			want:    "func a() {\n\tif ok {\n\t\treturn\n\t}\n\n\tfmt.Println(2)\n}\n",
		},
		{
			name:    "ambiguous duplicate fails and leaves file untouched",
			content: "}\n\nfunction dup() {\n  return 1\n}\n\nfunction dup() {\n  return 2\n}\n",
			edits:   []FileEdit{{OldString: "}\nfunction dup() {", NewString: "}\nfunction renamed() {"}},
			refuse:  true,
		},
		{
			name:    "replace_all does not use blank-line fallback",
			content: "}\n\nfunction boundaryRank(x) {\n  return x\n}\n",
			edits:   []FileEdit{{OldString: "}\nfunction boundaryRank(x) {", NewString: "}\nfunction renamed(x) {", ReplaceAll: true}},
			refuse:  true,
		},
		{
			name:    "trailing newline in old_string requires a terminator in the file",
			content: "Overview\nVersion 1",
			edits:   []FileEdit{{OldString: "Overview\n\nVersion 1\n", NewString: "Overview\nVersion 2\n"}},
			refuse:  true,
		},
		{
			name:    "leading blank line in old_string does not corrupt boundaries",
			content: "top\n}\n\n\nfunction boundaryRank(x) {\n  return x\n}\n",
			edits:   []FileEdit{{OldString: "\n}\nfunction boundaryRank(x) {", NewString: "REPLACED"}},
			refuse:  true,
		},
		{
			name:    "trailing whitespace-only line in old_string does not corrupt boundaries",
			content: "top\n}\n\n\nfunction boundaryRank(x) {\n  return x\n}\n",
			edits:   []FileEdit{{OldString: "}\nfunction boundaryRank(x) {\n\t ", NewString: "REPLACED"}},
			refuse:  true,
		},
		{
			name:    "batch edits apply atomically",
			content: "const v = 1\n}\n\nfunction boundaryRank(x) {\n  return x\n}\n",
			edits: []FileEdit{
				{OldString: "const v = 1", NewString: "const v = 2"},
				{OldString: "}\nfunction boundaryRank(x) {", NewString: "}\n\nfunction boundaryRank(x, y) {"},
			},
			want: "const v = 2\n}\n\nfunction boundaryRank(x, y) {\n  return x\n}\n",
		},
		{
			name:    "batch aborts on ambiguous blank-line fallback",
			content: "const v = 1\n}\n\nfunction dup() {\n  return 1\n}\n\nfunction dup() {\n  return 2\n}\n",
			edits: []FileEdit{
				{OldString: "const v = 1", NewString: "const v = 2"},
				{OldString: "}\nfunction dup() {", NewString: "}\nfunction renamed() {"},
			},
			refuse: true,
		},
		{
			name:    "unchanged leading paragraph break",
			content: "Overview\n\nDetails\nVersion 1\n",
			edits:   []FileEdit{{OldString: "Overview\nDetails\nVersion 1", NewString: "Overview\nDetails\nVersion 2"}},
			want:    "Overview\n\nDetails\nVersion 2\n",
		},
		{
			name:    "boundary blank gap before changed line",
			content: "Overview\n\nVersion 1\n",
			edits:   []FileEdit{{OldString: "Overview\nVersion 1", NewString: "Overview\nVersion 2"}},
			want:    "Overview\n\nVersion 2\n",
		},
		{
			name:    "explicit blank-line edit is honored",
			content: "Overview\n\nVersion 1\n",
			edits:   []FileEdit{{OldString: "Overview\nVersion 1", NewString: "Overview\n\n\nVersion 2"}},
			want:    "Overview\n\n\nVersion 2\n",
		},
		{
			name:    "shared prefix and suffix preserve internal and boundary blanks",
			content: "a\n\nold\n\nb\n\nc\n",
			edits:   []FileEdit{{OldString: "a\nold\nb\nc", NewString: "a\nnew\nb\nc"}},
			want:    "a\n\nnew\n\nb\n\nc\n",
		},
		{
			name:    "pure deletion keeps single paragraph break",
			content: "a\n\ndrop\n\nb\n",
			edits:   []FileEdit{{OldString: "a\ndrop\nb", NewString: "a\nb"}},
			want:    "a\n\nb\n",
		},
		{
			name:    "pure insertion preserves blank break once",
			content: "a\n\nb\n",
			edits:   []FileEdit{{OldString: "a\nb", NewString: "a\nmid\nb"}},
			want:    "a\nmid\n\nb\n",
		},
		{
			name:    "pure append and prepend preserve internal blank line",
			content: "a\n\nb\n",
			edits:   []FileEdit{{OldString: "a\nb", NewString: "a\nb\nc"}},
			want:    "a\n\nb\nc\n",
		},
		{
			name:    "pure prepend preserves internal blank line",
			content: "a\n\nb\n",
			edits:   []FileEdit{{OldString: "a\nb", NewString: "z\na\nb"}},
			want:    "z\na\n\nb\n",
		},
		{
			name:    "old_string ending with one trailing newline matches without doubling the file's newline",
			content: "Overview\nVersion 1\nFooter\n",
			edits:   []FileEdit{{OldString: "Overview\n\nVersion 1\n", NewString: "Overview\n\nVersion 2\n"}},
			want:    "Overview\nVersion 2\nFooter\n",
		},
		{
			name:    "CRLF file preserves CRLF endings and blank break",
			content: "Overview\r\n\r\nDetails\r\nVersion 1\r\n",
			edits:   []FileEdit{{OldString: "Overview\nDetails\nVersion 1", NewString: "Overview\nDetails\nVersion 2"}},
			want:    "Overview\r\n\r\nDetails\r\nVersion 2\r\n",
		},
		{
			name:    "terminator match on a CRLF file keeps CRLF endings",
			content: "Overview\r\nVersion 1\r\nFooter\r\n",
			edits:   []FileEdit{{OldString: "Overview\n\nVersion 1\n", NewString: "Overview\n\nVersion 2\n"}},
			want:    "Overview\r\nVersion 2\r\nFooter\r\n",
		},
		{
			name:    "terminator match with a new_string that omits the terminator drops one newline",
			content: "Overview\nVersion 1\nFooter\n",
			edits:   []FileEdit{{OldString: "Overview\n\nVersion 1\n", NewString: "Overview\n\nVersion 2"}},
			want:    "Overview\nVersion 2Footer\n",
		},
		{
			name:    "tab-indented unchanged context keeps real indentation and blank line",
			content: "\tOverview\n\n\tDetails\n\tVersion 1\n",
			edits:   []FileEdit{{OldString: "  Overview\n  Details\n  Version 1", NewString: "  Overview\n  Details\n\tVersion 2"}},
			want:    "\tOverview\n\n\tDetails\n\tVersion 2\n",
		},
		{
			name:    "changed first and last lines preserve interior paragraph breaks",
			content: "Status 1\n\nP1\n\nP2\n\nOwner 1\n",
			edits:   []FileEdit{{OldString: "Status 1\nP1\nP2\nOwner 1", NewString: "Status 2\nP1\nP2\nOwner 2"}},
			want:    "Status 2\n\nP1\n\nP2\n\nOwner 2\n",
		},
		{
			name:    "explicit blank-line reduction before changed line is honored",
			content: "Heading\n\nOld text\n\nFooter\n",
			edits:   []FileEdit{{OldString: "Heading\n\nOld text\nFooter", NewString: "Heading\nNew text\nFooter"}},
			want:    "Heading\nNew text\n\nFooter\n",
		},
		{
			name:    "explicit blank-line removal between unchanged lines is honored",
			content: "Heading\n\nBody\n\nFooter\n",
			edits:   []FileEdit{{OldString: "Heading\n\nBody\nFooter", NewString: "Heading\nBody\nFooter"}},
			want:    "Heading\nBody\n\nFooter\n",
		},
		{
			name:    "file-indented new_string with unindented old_string preserves interior paragraph break",
			content: "Status 1\n\tP1\n\n\tP2\nOwner 1\n",
			edits:   []FileEdit{{OldString: "Status 1\nP1\nP2\nOwner 1", NewString: "Status 2\n\tP1\n\tP2\nOwner 2"}},
			want:    "Status 2\n\tP1\n\n\tP2\nOwner 2\n",
		},
		{
			name:    "identical old and new on blank-tolerant match fails as no-op",
			content: "Overview\n\nVersion 1\n",
			edits:   []FileEdit{{OldString: "Overview\nVersion 1", NewString: "Overview\nVersion 1"}},
			refuse:  true,
		},
		{
			name:    "batch preserves blanks",
			content: "Header\nOverview\n\nDetails\nVersion 1\n",
			edits: []FileEdit{
				{OldString: "Header", NewString: "Title"},
				{OldString: "Overview\nDetails\nVersion 1", NewString: "Overview\nDetails\nVersion 2"},
			},
			want: "Title\nOverview\n\nDetails\nVersion 2\n",
		},
		{
			// Second edit touches "Overview", which sits inside the full blank-tolerant
			// matched span even though it is unchanged context: overlap must still reject.
			name:    "overlap across full blank-tolerant matched span is rejected",
			content: "Header\nOverview\n\nDetails\nVersion 1\n",
			edits: []FileEdit{
				{OldString: "Overview", NewString: "Summary"},
				{OldString: "Overview\nDetails\nVersion 1", NewString: "Overview\nDetails\nVersion 2"},
			},
			refuse: true,
		},
		{
			// old_string spans two lines but with normalized (single-space) whitespace.
			name:        "fuzzy multi-line window replaces matched lines",
			content:     "line one\n    indented two\n\tindented three\nline four\n",
			edits:       []FileEdit{{OldString: "indented two\nindented three", NewString: "REPLACED"}},
			want:        "line one\nREPLACED\nline four\n",
			wantSummary: "whitespace normalization",
		},
		{
			// Exact match fails, but fuzzy (whitespace-normalized) match should succeed.
			name:        "fuzzy single-line whitespace match replaces the line",
			content:     "func foo() {\n\tbar := 1\n\tbaz  :=  2\n}\n",
			edits:       []FileEdit{{OldString: "baz := 2", NewString: "baz := 42"}},
			want:        "func foo() {\n\tbar := 1\nbaz := 42\n}\n",
			wantSummary: "whitespace normalization",
		},
		{
			name:         "wholly dissimilar old_string reports not found without nearest region",
			content:      "aaaa\nbbbb\ncccc\n",
			edits:        []FileEdit{{OldString: "qqqqqqqqzzzzzzzz", NewString: "X"}},
			refuse:       true,
			wantErrHas:   []string{"old_string not found"},
			wantErrOmits: []string{"nearest text"},
		},
		{
			name:       "duplicate exact match without replace_all is refused",
			content:    "dup\ndup\n",
			edits:      []FileEdit{{OldString: "dup", NewString: "X", ReplaceAll: false}},
			refuse:     true,
			wantErrHas: []string{"not unique"},
		},
		{
			name:        "replace_all replaces every exact match",
			content:     "x\nx\nx\n",
			edits:       []FileEdit{{OldString: "x", NewString: "Y", ReplaceAll: true}},
			want:        "Y\nY\nY\n",
			wantSummary: "3 replacements",
		},
		{
			name:    "wholly wrong old_string fails",
			content: "func foo() {}\n",
			edits:   []FileEdit{{OldString: "completely_nonexistent_string", NewString: "replacement"}},
			refuse:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, path := newEditFileEnv(t, "file.txt", tc.content)
			finishCalled := false
			res, err := env.EditFileBatchWithCtx(context.Background(), "file.txt", tc.edits, func(b []byte) []byte {
				finishCalled = true
				return b
			})
			if tc.refuse {
				if err == nil {
					t.Fatal("expected refusal, got nil error")
				}
				if finishCalled {
					t.Fatal("finish hook must not run on refused batch")
				}
				if got := readEditFile(t, path); got != tc.content {
					t.Fatalf("refused batch mutated file: got %q, want %q", got, tc.content)
				}
				msg := err.Error()
				for _, want := range tc.wantErrHas {
					if !strings.Contains(msg, want) {
						t.Fatalf("error missing %q:\n%s", want, msg)
					}
				}
				for _, omit := range tc.wantErrOmits {
					if strings.Contains(msg, omit) {
						t.Fatalf("error should omit %q:\n%s", omit, msg)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("EditFileBatchWithCtx: %v", err)
			}
			if !finishCalled {
				t.Fatal("success did not call finish hook")
			}
			if res == "" {
				t.Fatal("expected non-empty summary")
			}
			if tc.wantSummary != "" && !strings.Contains(res, tc.wantSummary) {
				t.Fatalf("summary %q missing %q", res, tc.wantSummary)
			}
			if got := readEditFile(t, path); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestEditFileBatch_MultiErrorCollectionAndNearestCap(t *testing.T) {
	t.Parallel()
	content := strings.Join([]string{
		"line 1 filler",
		"alpha target here",
		"line 3 filler",
		"beta target here",
		"line 5 filler",
		"gamma target here",
		"line 7 filler",
		"delta target here",
	}, "\n") + "\n"
	env, path := newEditFileEnv(t, "multi.txt", content)

	_, err := env.EditFileBatchCtx(context.Background(), "multi.txt", []FileEdit{
		{OldString: "alpha target extra", NewString: "A"},
		{OldString: "beta target extra", NewString: "B"},
		{OldString: "gamma target extra", NewString: "C"},
		{OldString: "delta target extra", NewString: "D"},
	})
	if err == nil {
		t.Fatal("expected error when all 4 edits miss")
	}
	errMsg := err.Error()
	for i := range 4 {
		idxToken := fmt.Sprintf("[%d]", i)
		if !strings.Contains(errMsg, idxToken) {
			t.Fatalf("expected error to report edit index %s, got:\n%s", idxToken, errMsg)
		}
	}
	// Nearest-region snippets are capped at 3 and carry 1-based L<n>: prefixes.
	lineMarkerRe := regexp.MustCompile(`(?m)^L\d+:$`)
	markers := lineMarkerRe.FindAllString(errMsg, -1)
	if len(markers) != 3 {
		t.Fatalf("expected 3 nearest-region snippets, got %d (%v) in:\n%s", len(markers), markers, errMsg)
	}
	for _, wantMarker := range []string{"L2:", "L4:", "L6:"} {
		if !strings.Contains(errMsg, wantMarker) {
			t.Fatalf("expected %s in nearest-region snippets, got:\n%s", wantMarker, errMsg)
		}
	}
	if strings.Contains(errMsg, "L8:") {
		t.Fatalf("4th missed edit should not include nearest-region L8:, got:\n%s", errMsg)
	}
	if got := readEditFile(t, path); got != content {
		t.Fatalf("file mutated on multi-miss: got %q", got)
	}
}

func TestEditMissShowsOriginalDrift(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		content    string
		old        string
		actual     string
		wantDetail string
		wantRegion string
	}{
		{
			name:       "curly apostrophe",
			content:    "don’t\n",
			old:        "don't",
			actual:     "don’t",
			wantDetail: "first difference at L1, column 4: wanted '\\'', got '\\u2019'",
			wantRegion: "L1:\ndon’t",
		},
		{
			name:       "curly double quote",
			content:    "“go”\n",
			old:        "\"go\"",
			actual:     "“go”",
			wantDetail: "first difference at L1, column 1: wanted '\"', got '\\u201c'",
			wantRegion: "L1:\n“go”",
		},
		{
			name:       "en dash",
			content:    "a–b\n",
			old:        "a-b",
			actual:     "a–b",
			wantDetail: "first difference at L1, column 2: wanted '-', got '\\u2013'",
			wantRegion: "L1:\na–b",
		},
		{
			name:       "tab versus space at threshold",
			content:    "ship date Monday\n",
			old:        "ship\tdate Friday",
			actual:     "ship date Monday",
			wantDetail: "first difference at L1, column 5: wanted '\\t', got ' '",
			wantRegion: "L1:\nship date Monday",
		},
		{
			name:       "short line at end of line",
			content:    "ship\n",
			old:        "ship Friday",
			actual:     "ship",
			wantDetail: "first difference at L1, column 5: wanted ' ', got end of line",
			wantRegion: "L1:\nship",
		},
		{
			name:       "requested lines past EOF",
			content:    "header\nship Friday",
			old:        "header\nship Friday\nextra",
			actual:     "header\nship Friday",
			wantDetail: "first difference at L2, column 12: wanted '\\n', got EOF",
			wantRegion: "L1:\nheader\nship Friday",
		},
		{
			name:       "requested line after final newline hits EOF",
			content:    "header\nship Friday\n",
			old:        "header\nship Friday\nextra",
			actual:     "header\nship Friday\n",
			wantDetail: "first difference at L3, column 1: wanted 'e', got EOF",
			wantRegion: "L1:\nheader\nship Friday\n",
		},
		{
			name:       "multiline old string starts at first-line suffix",
			content:    "status = ready\nship Monday",
			old:        "ready\nship Friday",
			actual:     "ready\nship Monday",
			wantDetail: "first difference at L2, column 6: wanted 'F', got 'M'",
			wantRegion: "L1:\nstatus = ready\nship Monday",
		},
		{
			name:       "folded mismatch reports column one instead of interior prefix",
			content:    "deny requests from localhost",
			old:        "allow requests from localhost",
			actual:     "deny requests from localhost",
			wantDetail: "first difference at L1, column 1: wanted 'a', got 'd'",
			wantRegion: "L1:\ndeny requests from localhost",
		},
		{
			name:       "first character change keeps first-difference detail",
			content:    "var x = 1",
			old:        "let x = 1",
			actual:     "var x = 1",
			wantDetail: "first difference at L1, column 1: wanted 'l', got 'v'",
			wantRegion: "L1:\nvar x = 1",
		},
		{
			name:       "leading newline starts after empty first-line suffix",
			content:    "## Schedule\nship Monday\nbring a map",
			old:        "\nship Friday\nbring a map",
			actual:     "\nship Monday\nbring a map",
			wantDetail: "first difference at L2, column 6: wanted 'F', got 'M'",
			wantRegion: "L1:\n## Schedule\nship Monday\nbring a map",
		},
		{
			name:       "multiline folded suffix aligns end of line before newline",
			content:    "prefix: don’t, then don’t\nship Friday",
			old:        "don't\nship Friday",
			actual:     "don’t\nship Friday",
			wantDetail: "first difference at L1, column 24: wanted '\\'', got '\\u2019'",
			wantRegion: "L1:\nprefix: don’t, then don’t\nship Friday",
		},
		{
			name:       "single-line suffix with requested newline at EOF",
			content:    "version = latest",
			old:        "latest\n",
			actual:     "latest",
			wantDetail: "first difference at L1, column 17: wanted '\\n', got EOF",
			wantRegion: "L1:\nversion = latest",
		},
		{
			name:       "folded substring reports difference at file column",
			content:    "title = \"don’t\"",
			old:        "don't",
			actual:     "don’t",
			wantDetail: "first difference at L1, column 13: wanted '\\'', got '\\u2019'",
			wantRegion: "L1:\ntitle = \"don’t\"",
		},
		{
			name:       "folded indented line preserves matching leading whitespace",
			content:    "\treturn \"don’t\"",
			old:        "\treturn \"don't\"",
			actual:     "\treturn \"don’t\"",
			wantDetail: "first difference at L1, column 13: wanted '\\'', got '\\u2019'",
			wantRegion: "L1:\n\treturn \"don’t\"",
		},
		{
			name:       "folded mid-line match preserves file column after indentation",
			content:    "\tstatus = \"don’t\"",
			old:        "don't",
			actual:     "don’t",
			wantDetail: "first difference at L1, column 15: wanted '\\'', got '\\u2019'",
			wantRegion: "L1:\n\tstatus = \"don’t\"",
		},
		{
			name:       "missing final newline at EOF",
			content:    "header\nship Friday",
			old:        "header\nship Friday\n",
			actual:     "header\nship Friday",
			wantDetail: "first difference at L2, column 12: wanted '\\n', got EOF",
			wantRegion: "L1:\nheader\nship Friday",
		},
		{
			name:       "missing second trailing newline at EOF",
			content:    "title\nbody\n",
			old:        "title\nbody\n\n",
			actual:     "title\nbody\n",
			wantDetail: "first difference at L3, column 1: wanted '\\n', got EOF",
			wantRegion: "L1:\ntitle\nbody\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env, path := newEditFileEnv(t, "drift.txt", tc.content)
			_, err := env.EditFile("drift.txt", tc.old, "FIXED", false)
			if err == nil {
				t.Fatal("expected edit miss")
			}
			msg := err.Error()
			if !strings.Contains(msg, tc.wantDetail) {
				t.Fatalf("error missing detail %q:\n%s", tc.wantDetail, msg)
			}
			prompt := "nearest text in the file (check the target and preserve intervening edits):\n" + tc.wantRegion
			if !strings.Contains(msg, prompt) {
				t.Fatalf("error missing review prompt and region %q:\n%s", prompt, msg)
			}
			if strings.Contains(msg, "copy it exactly") {
				t.Fatalf("error still tells caller to copy exactly:\n%s", msg)
			}
			if got := readEditFile(t, path); got != tc.content {
				t.Fatalf("file changed on miss: got %q, want %q", got, tc.content)
			}
			if _, err := env.EditFile("drift.txt", tc.actual, "FIXED", false); err != nil {
				t.Fatalf("retry with actual text: %v", err)
			}
			if got := readEditFile(t, path); !strings.Contains(got, "FIXED") {
				t.Fatalf("retry did not apply: file = %q", got)
			}
		})
	}
}

func TestEditFileBatch_FuzzySubstringGuardAndAmbiguityLines(t *testing.T) {
	t.Parallel()

	t.Run("fuzzy substring guard", func(t *testing.T) {
		t.Parallel()
		orig := "prefix  alpha   beta\n  alpha   beta\n"
		env, path := newEditFileEnv(t, "sub.txt", orig)
		_, err := env.EditFileBatchCtx(context.Background(), "sub.txt", []FileEdit{
			{OldString: "alpha beta", NewString: "REPLACED", ReplaceAll: false},
		})
		if err == nil {
			t.Fatal("expected ambiguity error when fuzzy match appears as substring on line 1")
		}
		if got := readEditFile(t, path); got != orig {
			t.Fatalf("file mutated: got %q, want %q", got, orig)
		}
	})

	t.Run("two whitespace-variant lines report both line numbers", func(t *testing.T) {
		t.Parallel()
		orig := "header\n  foo   bar\nmiddle\n\tfoo\tbar\nfooter\n"
		env, path := newEditFileEnv(t, "ambig.txt", orig)
		_, err := env.EditFileBatchCtx(context.Background(), "ambig.txt", []FileEdit{
			{OldString: "foo bar", NewString: "X", ReplaceAll: false},
		})
		if err == nil {
			t.Fatal("expected ambiguity error for two fuzzy matches")
		}
		msg := err.Error()
		if !strings.Contains(msg, "2") || !strings.Contains(msg, "4") {
			t.Fatalf("expected 1-based line numbers 2 and 4 in error, got:\n%s", msg)
		}
		if got := readEditFile(t, path); got != orig {
			t.Fatalf("file mutated: got %q", got)
		}
	})

	t.Run("whitespace-only fuzzy miss leaves file unchanged", func(t *testing.T) {
		t.Parallel()
		orig := "one\n\nthree\n"
		env, path := newEditFileEnv(t, "ws.txt", orig)
		if _, err := env.EditFileBatchCtx(context.Background(), "ws.txt", []FileEdit{
			{OldString: "\t  ", NewString: "X", ReplaceAll: false},
		}); err == nil {
			t.Fatal("expected miss for whitespace-only OldString")
		}
		if got := readEditFile(t, path); got != orig {
			t.Fatalf("file mutated: got %q", got)
		}
	})

	t.Run("fuzzy ReplaceAll updates all whitespace-variant lines by offset", func(t *testing.T) {
		t.Parallel()
		orig := "prefix  foo   bar\n  foo   bar\n\tfoo\tbar\n"
		env, path := newEditFileEnv(t, "allfuzzy.txt", orig)
		if _, err := env.EditFileBatchCtx(context.Background(), "allfuzzy.txt", []FileEdit{
			{OldString: "foo bar", NewString: "REPLACED", ReplaceAll: true},
		}); err != nil {
			t.Fatalf("fuzzy ReplaceAll failed: %v", err)
		}
		want := "prefix  foo   bar\nREPLACED\nREPLACED\n"
		if got := readEditFile(t, path); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
}

func TestEditFileBatch_ReadFileBOMRoundTrip(t *testing.T) {
	t.Parallel()
	orig := "\xEF\xBB\xBFfirst\r\nsecond\r\n"
	env, path := newEditFileEnv(t, "bom_read.txt", orig)
	readOut, err := env.ReadFile("bom_read.txt", nil, nil)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	// Extract line 1 payload after the "1\t" prefix just as a model does.
	firstLine, _, _ := strings.Cut(readOut, "\n")
	_, line1Body, ok := strings.Cut(firstLine, "\t")
	if !ok || !strings.HasPrefix(line1Body, "\xEF\xBB\xBF") {
		t.Fatalf("expected ReadFile line 1 to carry leading BOM, got %q", firstLine)
	}
	if _, err := env.EditFileBatchCtx(context.Background(), "bom_read.txt", []FileEdit{
		{OldString: line1Body, NewString: "\xEF\xBB\xBFFIRST"},
	}); err != nil {
		t.Fatalf("EditFileBatchCtx with BOM copied from ReadFile failed: %v", err)
	}
	want := "\xEF\xBB\xBFFIRST\r\nsecond\r\n"
	if got := readEditFile(t, path); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	// Bare BOM alone must never be stripped into an empty match.
	if _, err := env.EditFileBatchCtx(context.Background(), "bom_read.txt", []FileEdit{
		{OldString: "\xEF\xBB\xBF", NewString: "X"},
	}); err == nil {
		t.Fatal("expected bare BOM OldString to fail rather than match empty text")
	}
}

// Not parallel: mutates package-level MaxEditFileSpans and MaxEditFileOutputBytes.
func TestEditFileBatch_ResourceBounds(t *testing.T) {
	origSpans := MaxEditFileSpans
	origOut := MaxEditFileOutputBytes
	t.Cleanup(func() {
		MaxEditFileSpans = origSpans
		MaxEditFileOutputBytes = origOut
	})

	t.Run("span limit across all 4 match paths", func(t *testing.T) {
		MaxEditFileSpans = 3
		dir := t.TempDir()
		env := NewLocalExecutionEnvironment(dir)

		// Exact limit (3 spans) succeeds.
		if _, err := env.WriteFile("ok.txt", "e1\ne2\n  f  3  \n"); err != nil {
			t.Fatal(err)
		}
		if _, err := env.EditFileBatchCtx(context.Background(), "ok.txt", []FileEdit{
			{OldString: "e1", NewString: "E1"},
			{OldString: "e2", NewString: "E2"},
			{OldString: "f 3", NewString: "F3"},
		}); err != nil {
			t.Fatalf("exact span limit should succeed: %v", err)
		}

		// +1 via unique exact fails.
		origExact := "e1\ne2\ne3\ne4\n"
		if _, err := env.WriteFile("exact1.txt", origExact); err != nil {
			t.Fatal(err)
		}
		if _, err := env.EditFileBatchCtx(context.Background(), "exact1.txt", []FileEdit{
			{OldString: "e1", NewString: "E1"},
			{OldString: "e2", NewString: "E2"},
			{OldString: "e3", NewString: "E3"},
			{OldString: "e4", NewString: "E4"},
		}); err == nil {
			t.Fatal("expected span-limit error on 4th unique exact match")
		}
		if got, _ := os.ReadFile(filepath.Join(dir, "exact1.txt")); string(got) != origExact {
			t.Fatalf("file mutated on unique exact span-limit refusal: %q", got)
		}

		// +1 via exact replace_all fails.
		origAll := "x\nx\nx\nx\n"
		if _, err := env.WriteFile("exactall.txt", origAll); err != nil {
			t.Fatal(err)
		}
		if _, err := env.EditFileBatchCtx(context.Background(), "exactall.txt", []FileEdit{
			{OldString: "x", NewString: "X", ReplaceAll: true},
		}); err == nil {
			t.Fatal("expected span-limit error on exact replace_all")
		}
		if got, _ := os.ReadFile(filepath.Join(dir, "exactall.txt")); string(got) != origAll {
			t.Fatalf("file mutated on exact replace_all span-limit refusal: %q", got)
		}

		// +1 via unique fuzzy fails.
		origUFuzzy := "e1\ne2\ne3\n  f  4  \n"
		if _, err := env.WriteFile("ufuzzy.txt", origUFuzzy); err != nil {
			t.Fatal(err)
		}
		if _, err := env.EditFileBatchCtx(context.Background(), "ufuzzy.txt", []FileEdit{
			{OldString: "e1", NewString: "E1"},
			{OldString: "e2", NewString: "E2"},
			{OldString: "e3", NewString: "E3"},
			{OldString: "f 4", NewString: "F4"},
		}); err == nil {
			t.Fatal("expected span-limit error on 4th unique fuzzy match")
		}
		if got, _ := os.ReadFile(filepath.Join(dir, "ufuzzy.txt")); string(got) != origUFuzzy {
			t.Fatalf("file mutated on unique fuzzy span-limit refusal: %q", got)
		}

		// +1 via fuzzy replace_all fails.
		origFFuzzy := "  a  b\n\ta\tb\na   b\n  a\tb\n"
		if _, err := env.WriteFile("ffuzzy.txt", origFFuzzy); err != nil {
			t.Fatal(err)
		}
		if _, err := env.EditFileBatchCtx(context.Background(), "ffuzzy.txt", []FileEdit{
			{OldString: "a b", NewString: "X", ReplaceAll: true},
		}); err == nil {
			t.Fatal("expected span-limit error on fuzzy replace_all")
		}
		if got, _ := os.ReadFile(filepath.Join(dir, "ffuzzy.txt")); string(got) != origFFuzzy {
			t.Fatalf("file mutated on fuzzy replace_all span-limit refusal: %q", got)
		}
	})

	t.Run("CRLF replace_all exceeding output byte cap fails before writing", func(t *testing.T) {
		MaxEditFileSpans = 100
		MaxEditFileOutputBytes = 20
		dir := t.TempDir()
		env := NewLocalExecutionEnvironment(dir)
		orig := "x\r\nx\r\nx\r\n"
		writeTestFile(t, filepath.Join(dir, "cap.txt"), orig)
		// Replacing "x" with "12\n34" on a CRLF file expands each to "12\r\n34" (6 bytes):
		// 3*6 + 6 (\r\n * 3) = 24 bytes > 20. (Without CRLF expansion it would be 3*5 + 6 = 21.)
		// Use "1\n23" -> LF=4 (3*4+6=18 <= 20), CRLF=5 (3*5+6=21 > 20) to prove CRLF scalar length is checked!
		finishCalled := false
		if _, err := env.EditFileBatchWithCtx(context.Background(), "cap.txt", []FileEdit{
			{OldString: "x", NewString: "1\n23", ReplaceAll: true},
		}, func(b []byte) []byte {
			finishCalled = true
			return b
		}); err == nil {
			t.Fatal("expected output byte cap error")
		}
		if finishCalled {
			t.Fatal("finish must not be called when output cap is exceeded")
		}
		if got, _ := os.ReadFile(filepath.Join(dir, "cap.txt")); string(got) != orig {
			t.Fatalf("file mutated on output-cap refusal: %q", got)
		}
	})

	t.Run("mixed CRLF/LF restored length decides the cap before writing", func(t *testing.T) {
		MaxEditFileSpans = 100
		MaxEditFileOutputBytes = 20
		dir := t.TempDir()
		env := NewLocalExecutionEnvironment(dir)

		// The LF-normalized output is 15 bytes, but restoring each line's own
		// terminator (two of the three are CRLF) makes it exactly 20, so the
		// edit fits the cap.
		origAtCap := "x\r\nx\nx\r\n"
		writeTestFile(t, filepath.Join(dir, "atcap.txt"), origAtCap)
		if _, err := env.EditFileBatchCtx(context.Background(), "atcap.txt", []FileEdit{
			{OldString: "x", NewString: "1\n23", ReplaceAll: true},
		}); err != nil {
			t.Fatalf("edit at the restored-length cap failed: %v", err)
		}
		wantAtCap := "1\r\n23\r\n1\r\n23\n1\r\n23\r\n"
		if got, _ := os.ReadFile(filepath.Join(dir, "atcap.txt")); string(got) != wantAtCap {
			t.Fatalf("at-cap output = %q, want %q", got, wantAtCap)
		}

		// A third CRLF terminator pushes the restored output to 21 bytes, one
		// over the cap, though the LF-normalized output is still 15 bytes. The
		// refusal must name the restored length and happen before writing.
		origOver := "x\r\nx\r\nx\r\n"
		writeTestFile(t, filepath.Join(dir, "over.txt"), origOver)
		finishCalled := false
		_, err := env.EditFileBatchWithCtx(context.Background(), "over.txt", []FileEdit{
			{OldString: "x", NewString: "1\n23", ReplaceAll: true},
		}, func(b []byte) []byte {
			finishCalled = true
			return b
		})
		if err == nil || !strings.Contains(err.Error(), "would be 21 bytes") {
			t.Fatalf("expected a 21-byte restored-length cap error, got %v", err)
		}
		if finishCalled {
			t.Fatal("finish must not be called when the restored-length cap is exceeded")
		}
		if got, _ := os.ReadFile(filepath.Join(dir, "over.txt")); string(got) != origOver {
			t.Fatalf("over-cap file mutated: %q", got)
		}
	})
}

func TestEditFileBatch_UnconfinedAtomicWriteAndPermissions(t *testing.T) {
	t.Parallel()

	t.Run("unconfined edit writes in place preserving inode identity and mode", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		env := NewLocalExecutionEnvironment(dir)
		p := filepath.Join(dir, "tagged.txt")
		if err := os.WriteFile(p, []byte("alpha\nbeta\n"), 0o750); err != nil {
			t.Fatal(err)
		}
		beforeInfo, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := env.EditFileBatchCtx(context.Background(), "tagged.txt", []FileEdit{
			{OldString: "alpha", NewString: "ALPHA"},
			{OldString: "beta", NewString: "BETA"},
		}); err != nil {
			t.Fatalf("EditFileBatchCtx: %v", err)
		}
		afterInfo, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if !os.SameFile(beforeInfo, afterInfo) {
			t.Fatal("unconfined edit replaced the file inode instead of writing in place")
		}
		if afterInfo.Mode().Perm() != beforeInfo.Mode().Perm() {
			t.Fatalf("mode changed: got %o, want %o", afterInfo.Mode().Perm(), beforeInfo.Mode().Perm())
		}
		got, _ := os.ReadFile(p)
		if string(got) != "ALPHA\nBETA\n" {
			t.Fatalf("got %q, want %q", got, "ALPHA\nBETA\n")
		}
	})

	t.Run("read-only target 0444 in writable dir is refused", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("POSIX non-root chmod permissions required")
		}
		dir := t.TempDir()
		env := NewLocalExecutionEnvironment(dir)
		p := filepath.Join(dir, "ro.txt")
		orig := "before\n"
		if err := os.WriteFile(p, []byte(orig), 0o444); err != nil {
			t.Fatal(err)
		}
		if _, err := env.EditFileBatchCtx(context.Background(), "ro.txt", []FileEdit{
			{OldString: "before", NewString: "after"},
		}); err == nil {
			t.Fatal("expected write refusal on 0444 target file")
		}
		got, _ := os.ReadFile(p)
		if string(got) != orig {
			t.Fatalf("0444 file mutated: %q", got)
		}
	})

	t.Run("symlink on OsFs updates target keeping symlink intact and preserves mode", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("symlinks require privileges on Windows")
		}
		dir := t.TempDir()
		realDir := filepath.Join(dir, "real")
		mkdirAll(t, realDir)
		realPath := filepath.Join(realDir, "target.sh")
		if err := os.WriteFile(realPath, []byte("echo old1\necho old2\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(realPath, 0o755); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(dir, "link.sh")
		if err := os.Symlink(realPath, linkPath); err != nil {
			t.Fatal(err)
		}
		env := NewLocalExecutionEnvironment(dir)
		if _, err := env.EditFileBatchCtx(context.Background(), "link.sh", []FileEdit{
			{OldString: "old1", NewString: "new1"},
			{OldString: "old2", NewString: "new2"},
		}); err != nil {
			t.Fatalf("EditFileBatchCtx through symlink failed: %v", err)
		}
		info, err := os.Lstat(linkPath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			t.Fatal("expected link.sh to remain a symlink")
		}
		got, err := os.ReadFile(realPath)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "echo new1\necho new2\n" {
			t.Fatalf("target content = %q", got)
		}
		tinfo, err := os.Stat(realPath)
		if err != nil {
			t.Fatal(err)
		}
		if tinfo.Mode().Perm() != 0o755 {
			t.Fatalf("target mode = %o, want 0755", tinfo.Mode().Perm())
		}
	})

	t.Run("MemMapFs and BasePathFs stay in injected namespace", func(t *testing.T) {
		t.Parallel()
		// Use a logical path that cannot exist on the host OS root.
		logicalRoot := "/nonexistent-evener-namespace-root"
		for name, fs := range map[string]afero.Fs{
			"MemMapFs":   afero.NewMemMapFs(),
			"BasePathFs": afero.NewBasePathFs(afero.NewOsFs(), t.TempDir()),
		} {
			if err := fs.MkdirAll(logicalRoot, 0o755); err != nil {
				t.Fatalf("%s MkdirAll: %v", name, err)
			}
			target := filepath.Join(logicalRoot, "file.txt")
			if err := afero.WriteFile(fs, target, []byte("a\nb\n"), 0o600); err != nil {
				t.Fatalf("%s WriteFile: %v", name, err)
			}
			env := NewLocalExecutionEnvironment(logicalRoot).SetFs(fs)
			if _, err := env.EditFileBatchCtx(context.Background(), "file.txt", []FileEdit{
				{OldString: "a", NewString: "A"},
				{OldString: "b", NewString: "B"},
			}); err != nil {
				t.Fatalf("%s EditFileBatchCtx: %v", name, err)
			}
			got, err := afero.ReadFile(fs, target)
			if err != nil {
				t.Fatalf("%s ReadFile: %v", name, err)
			}
			if string(got) != "A\nB\n" {
				t.Fatalf("%s got %q, want %q", name, got, "A\nB\n")
			}
		}
	})
}

func TestEditFileBatch_ConfinedAtomicityAndSymlinkRefusal(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("confined fd sandbox requires Unix")
	}

	root := t.TempDir()
	env, err := NewConfinedFileEnvironment(root, "scope")
	if err != nil {
		t.Fatal(err)
	}
	defer env.Cleanup()

	scopeDir := env.WorkingDirectory()
	if _, err := env.WriteFile("ok.txt", "one\ntwo\nthree\n"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(scopeDir, "ok.txt"), 0o640); err != nil {
		t.Fatal(err)
	}

	// Multi-edit succeeds atomically and preserves regular file permissions.
	if _, err := env.EditFileBatchCtx(context.Background(), "ok.txt", []FileEdit{
		{OldString: "three", NewString: "THREE"},
		{OldString: "one", NewString: "ONE"},
	}); err != nil {
		t.Fatalf("confined EditFileBatchCtx failed: %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(scopeDir, "ok.txt"))
	if string(got) != "ONE\ntwo\nTHREE\n" {
		t.Fatalf("got %q", got)
	}
	if info, serr := os.Stat(filepath.Join(scopeDir, "ok.txt")); serr != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("confined edit mode = %v (err=%v), want 0640", info.Mode().Perm(), serr)
	}

	// Confined env refuses symlink targets.
	realOutside := filepath.Join(t.TempDir(), "secret.txt")
	writeTestFile(t, realOutside, "secret\n")
	linkPath := filepath.Join(scopeDir, "escape.txt")
	if err := os.Symlink(realOutside, linkPath); err != nil {
		t.Fatal(err)
	}
	_, err = env.EditFileBatchCtx(context.Background(), "escape.txt", []FileEdit{
		{OldString: "secret", NewString: "pwned"},
	})
	if _, denied := errors.AsType[*sandbox.DeniedError](err); !denied {
		t.Fatalf("expected sandbox.DeniedError on symlink in confined env, got %v", err)
	}
	if b, _ := os.ReadFile(realOutside); string(b) != "secret\n" {
		t.Fatalf("symlink target mutated: %q", b)
	}

	// Confined env denies read-only / masked / outside-root paths before matching (even for invalid edits).
	outsideTarget := filepath.Join(root, "outside.txt")
	writeTestFile(t, outsideTarget, "outside\n")
	_, err = env.EditFileBatchCtx(context.Background(), outsideTarget, []FileEdit{
		{OldString: "", NewString: "bad"},
	})
	if _, denied := errors.AsType[*sandbox.DeniedError](err); !denied {
		t.Fatalf("expected sandbox.DeniedError before input/match check on outside path, got %v", err)
	}
}

func TestEditFile_BlankLineTolerantOversizedInterior(t *testing.T) {
	t.Parallel()
	var midFile, midOld []string
	for i := range 127 {
		line := fmt.Sprintf("interior line %d", i)
		midFile = append(midFile, line)
		midOld = append(midOld, line)
		if i == 60 {
			midFile = append(midFile, "")
		}
	}
	// 129 non-blank lines with both endpoints changed (om=129, nm=129 > 16384)
	// and an omitted interior blank line: must refuse cleanly rather than drop the blank line.
	orig := "Header\nStart 1\n" + strings.Join(midFile, "\n") + "\nEnd 1\n"
	oldStr := "Start 1\n" + strings.Join(midOld, "\n") + "\nEnd 1"
	newStr := "Start 2\n" + strings.Join(midOld, "\n") + "\nEnd 2"

	env, singlePath := newEditFileEnv(t, "single.txt", orig)
	batchPath := filepath.Join(filepath.Dir(singlePath), "batch.txt")
	if _, err := env.EditFile("single.txt", oldStr, newStr, false); err == nil {
		t.Fatal("expected blank-tolerant fallback refusal when unaligned interior exceeds alignment cap")
	}
	if got := readEditFile(t, singlePath); got != orig {
		t.Fatal("single EditFile mutated file after refusing oversized blank-tolerant edit")
	}

	if _, err := env.WriteFile("batch.txt", orig); err != nil {
		t.Fatal(err)
	}
	if _, err := env.EditFileBatchCtx(context.Background(), "batch.txt", []FileEdit{
		{OldString: "Header", NewString: "Title"},
		{OldString: oldStr, NewString: newStr},
	}); err == nil {
		t.Fatal("expected atomic batch refusal when blank-tolerant edit exceeds alignment cap")
	}
	if got := readEditFile(t, batchPath); got != orig {
		t.Fatal("batch mutated file after refusing oversized blank-tolerant edit")
	}

	// Same 130+ line block with only one interior line changed: prefix/suffix
	// trimming shrinks om*nm to 1 <= 16384, so it still succeeds and keeps the blank line.
	localNew := append([]string(nil), midOld...)
	localNew[20] = "interior line 20 updated"
	localNewStr := "Start 1\n" + strings.Join(localNew, "\n") + "\nEnd 1"
	wantLocal := append([]string(nil), midFile...)
	wantLocal[20] = "interior line 20 updated"
	want := "Header\nStart 1\n" + strings.Join(wantLocal, "\n") + "\nEnd 1\n"
	if _, err := env.EditFile("single.txt", oldStr, localNewStr, false); err != nil {
		t.Fatalf("localized edit in 130-line block failed: %v", err)
	}
	if got := readEditFile(t, singlePath); got != want {
		t.Fatal("localized large-block edit did not preserve interior blank line")
	}
}

// findFuzzyMatch returns the file's first whitespace-normalized match for
// oldString, or "" if no match. It delegates to findFuzzyMatchSpans so
// existing direct test callers (line_window_test.go) continue to exercise
// findFuzzyMatchSpans.
func findFuzzyMatch(content, oldString string) string {
	// Every accepted span is non-empty and non-overlapping, so content cannot
	// hold more than len(content) of them.
	spans, _, _, _ := findFuzzyMatchSpans(content, oldString, true, len(content)+1)
	if len(spans) == 0 {
		return ""
	}
	return content[spans[0].start:spans[0].end]
}

// TestFindFuzzyMatchSpans pins every accepted span as an exact byte range of
// the file content (the returned offsets slice the file's own whitespace
// variant of the needle, not a normalized copy), the ambiguous candidate line
// numbers, the span budget, and the blank-line-tolerant unique fallback.
func TestFindFuzzyMatchSpans(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		content    string
		old        string
		replaceAll bool
		maxSpans   int
		wantSpans  []string
		wantAmbig  []int
		wantLimit  bool
		wantBlank  bool
	}{
		// single line span slices the file bytes pins that every accepted
		// span is an exact byte range of the file content: the returned offsets must
		// slice the file's own whitespace variant of the needle, not a normalized copy.
		// Also applies to "multi line span slices the file bytes".
		{
			name:      "single line span slices the file bytes",
			content:   "alpha\n  foo    bar  \n\tbaz\tqux\nomega\n",
			old:       "foo bar",
			maxSpans:  10,
			wantSpans: []string{"  foo    bar  "},
		},
		{
			name:      "multi line span slices the file bytes",
			content:   "alpha\n  foo    bar  \n\tbaz\tqux\nomega\n",
			old:       "foo bar\nbaz qux",
			maxSpans:  10,
			wantSpans: []string{"  foo    bar  \n\tbaz\tqux"},
		},
		// whitespace-only needle matches nothing in single mode guards the whitespace-only
		// needle: normalizing to "" must match nothing, in either collection mode, so
		// a tab-only old_string never selects an empty line.
		// Also applies to "whitespace-only needle matches nothing in replace_all mode".
		{
			name:     "whitespace-only needle matches nothing in single mode",
			content:  "one\n\nthree\n",
			old:      "\t  ",
			maxSpans: 10,
		},
		{
			name:       "whitespace-only needle matches nothing in replace_all mode",
			content:    "one\n\nthree\n",
			old:        "\t  ",
			replaceAll: true,
			maxSpans:   10,
		},
		// ambiguous matches report candidate line numbers pins the single-match contract:
		// two or more distinct whitespace variants are ambiguous, and the candidates
		// name their 1-based file lines without rescanning.
		// Also applies to "ambiguous candidate lines stop at ten".
		{
			name:      "ambiguous matches report candidate line numbers",
			content:   "  foo bar\nmiddle\n\tfoo\tbar\nother\nfoo   bar\n",
			old:       "foo bar",
			maxSpans:  10,
			wantAmbig: []int{1, 3, 5},
		},
		// The candidate list stops at ten lines even when more variants match.
		{
			name:      "ambiguous candidate lines stop at ten",
			content:   "  foo bar\n" + strings.Repeat("middle\n  foo bar\n", 11),
			old:       "foo bar",
			maxSpans:  100,
			wantAmbig: []int{1, 3, 5, 7, 9, 11, 13, 15, 17, 19},
		},
		// replace_all collects each whitespace variant pins replace_all collection:
		// every whitespace variant is returned by offset, and a matched multi-line
		// window is consumed so its overlapping successor windows are not emitted.
		// Also applies to "replace_all consumes a matched multi-line window" and "replace_all collects non-overlapping multi-line windows".
		{
			name:       "replace_all collects each whitespace variant",
			content:    "  foo bar\nmiddle\n\tfoo\tbar\nfoo   bar\n",
			old:        "foo bar",
			replaceAll: true,
			maxSpans:   100,
			wantSpans:  []string{"  foo bar", "\tfoo\tbar", "foo   bar"},
		},
		{
			name:       "replace_all consumes a matched multi-line window",
			content:    "a\na\na",
			old:        "a\na",
			replaceAll: true,
			maxSpans:   100,
			wantSpans:  []string{"a\na"},
		},
		{
			name:       "replace_all collects non-overlapping multi-line windows",
			content:    "a\na\nmid\na\na",
			old:        "a\na",
			replaceAll: true,
			maxSpans:   100,
			wantSpans:  []string{"a\na", "a\na"},
		},
		// zero span budget rejects single match pins the span budget: a budget that is
		// already used up rejects the first match, and exceeding the budget discards
		// every collected span rather than returning a partial result.
		// Also applies to "span budget discards every collected span".
		{
			name:      "zero span budget rejects single match",
			content:   "foo bar\n",
			old:       "foo bar",
			maxSpans:  0,
			wantLimit: true,
		},
		{
			name:       "span budget discards every collected span",
			content:    "foo bar\nmid\nfoo bar\nmid\nfoo bar\n",
			old:        "foo bar",
			replaceAll: true,
			maxSpans:   2,
			wantLimit:  true,
		},
		// Single-match mode never adds a second span, so a one-span budget must
		// not turn a second distinct match into an overflow: ambiguity outranks
		// the budget and reports its candidate lines instead.
		{
			name:      "one span budget reports ambiguity instead of overflow",
			content:   "  foo bar\nmiddle\n\tfoo\tbar\n",
			old:       "foo bar",
			maxSpans:  1,
			wantAmbig: []int{1, 3},
		},
		{
			name:      "missing blank line unique match",
			content:   "alpha\n}\n\nfunction boundaryRank(x) {\n  return x\n}\n",
			old:       "}\nfunction boundaryRank(x) {",
			maxSpans:  10,
			wantSpans: []string{"}\n\nfunction boundaryRank(x) {"},
			wantBlank: true,
		},
		{
			name:      "extra blank line in oldString unique match",
			content:   "alpha\n}\nfunction boundaryRank(x) {\n  return x\n}\n",
			old:       "}\n\nfunction boundaryRank(x) {",
			maxSpans:  10,
			wantSpans: []string{"}\nfunction boundaryRank(x) {"},
			wantBlank: true,
		},
		{
			name:      "missing blank line combined with tabs vs spaces",
			content:   "pkg\n\t}\n\n\tfunction   boundaryRank(x) {\n\t\treturn x\n\t}\n",
			old:       "  }\n  function boundaryRank(x) {",
			maxSpans:  10,
			wantSpans: []string{"\t}\n\n\tfunction   boundaryRank(x) {"},
			wantBlank: true,
		},
		{
			name:      "ambiguous blank-line fallback reports candidate lines",
			content:   "}\n\nfunction f() {\n  return 1\n}\n\nfunction f() {\n  return 2\n}\n",
			old:       "}\nfunction f() {",
			maxSpans:  10,
			wantAmbig: []int{1, 5},
		},
		{
			name:      "self-overlapping blank-separated repeats are ambiguous",
			content:   "foo()\n\nfoo()\n\nfoo()\n",
			old:       "foo()\nfoo()",
			maxSpans:  10,
			wantAmbig: []int{1, 3},
		},
		{
			name:       "replace_all disables blank-line fallback",
			content:    "alpha\n}\n\nfunction boundaryRank(x) {\n  return x\n}\n",
			old:        "}\nfunction boundaryRank(x) {",
			replaceAll: true,
			maxSpans:   10,
		},
		{
			name:      "terminator is included in the matched span",
			content:   "Overview\nVersion 1\nFooter\n",
			old:       "Overview\n\nVersion 1\n",
			maxSpans:  10,
			wantSpans: []string{"Overview\nVersion 1\n"},
			wantBlank: true,
		},
		{
			name:     "terminator is required in the file",
			content:  "Overview\nVersion 1",
			old:      "Overview\n\nVersion 1\n",
			maxSpans: 10,
		},
		{
			name:      "unterminated EOF occurrence is not a second match",
			content:   "Overview\nVersion 1\nmid\nOverview\nVersion 1",
			old:       "Overview\n\nVersion 1\n",
			maxSpans:  10,
			wantSpans: []string{"Overview\nVersion 1\n"},
			wantBlank: true,
		},
		{
			name:     "trailing blank line disables fallback",
			content:  "Overview\nVersion 1\nFooter\n",
			old:      "Overview\n\nVersion 1\n\n",
			maxSpans: 10,
		},
		{
			name:     "trailing whitespace-only line in oldString disables fallback",
			content:  "Overview\nVersion 1\nFooter\n",
			old:      "Overview\n\nVersion 1\n  \n",
			maxSpans: 10,
		},
		{
			name:     "leading blank line disables fallback",
			content:  "alpha\n}\n\n\nfunction boundaryRank(x) {\n  return x\n}\n",
			old:      "\n}\nfunction boundaryRank(x) {",
			maxSpans: 10,
		},
		{
			name:     "leading whitespace-only line disables fallback",
			content:  "alpha\n}\n\n\nfunction boundaryRank(x) {\n  return x\n}\n",
			old:      "   \n}\nfunction boundaryRank(x) {",
			maxSpans: 10,
		},
		{
			name:     "trailing whitespace-only line after brace disables fallback",
			content:  "alpha\n}\n\n\nfunction boundaryRank(x) {\n  return x\n}\n",
			old:      "}\nfunction boundaryRank(x) {\n\t ",
			maxSpans: 10,
		},
		{
			name:      "maxSpans zero rejects blank-line fallback",
			content:   "alpha\n}\n\nfunction boundaryRank(x) {\n  return x\n}\n",
			old:       "}\nfunction boundaryRank(x) {",
			maxSpans:  0,
			wantLimit: true,
		},
		{
			name:      "maxSpans one budget reports ambiguous blank-line fallback",
			content:   "}\n\nfunction f() {\n}\n\nfunction f() {\n",
			old:       "}\nfunction f() {",
			maxSpans:  1,
			wantAmbig: []int{1, 4},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spans, ambigLines, limitExceeded, blankTolerant := findFuzzyMatchSpans(tc.content, tc.old, tc.replaceAll, tc.maxSpans)
			if limitExceeded != tc.wantLimit || blankTolerant != tc.wantBlank {
				t.Fatalf("findFuzzyMatchSpans(%q, %q, %v, %d): limitExceeded=%v blankTolerant=%v, want %v %v",
					tc.content, tc.old, tc.replaceAll, tc.maxSpans, limitExceeded, blankTolerant, tc.wantLimit, tc.wantBlank)
			}
			if (ambigLines == nil) != (tc.wantAmbig == nil) || !slices.Equal(ambigLines, tc.wantAmbig) {
				t.Fatalf("findFuzzyMatchSpans(%q, %q, %v, %d): ambigLines = %v, want %v",
					tc.content, tc.old, tc.replaceAll, tc.maxSpans, ambigLines, tc.wantAmbig)
			}
			if (spans == nil) != (tc.wantSpans == nil) || len(spans) != len(tc.wantSpans) {
				t.Fatalf("findFuzzyMatchSpans(%q, %q, %v, %d): spans = %v, want %v",
					tc.content, tc.old, tc.replaceAll, tc.maxSpans, spans, tc.wantSpans)
			}
			for i, want := range tc.wantSpans {
				if got := tc.content[spans[i].start:spans[i].end]; got != want {
					t.Fatalf("findFuzzyMatchSpans(%q, %q, %v, %d): span %d = %q, want %q",
						tc.content, tc.old, tc.replaceAll, tc.maxSpans, i, got, want)
				}
			}
		})
	}
}

func TestReconcileBlankTolerantReplacement(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		matched string
		old     string
		new     string
		want    string
	}{
		{
			name:    "entire block changed returns newString verbatim",
			matched: "a\n\nb",
			old:     "a\nb",
			new:     "x\ny",
			want:    "x\ny",
		},
		{
			name:    "identical old and new returns matched verbatim",
			matched: "a\n\nb",
			old:     "a\nb",
			new:     "a\nb",
			want:    "a\n\nb",
		},
		{
			name:    "explicit blank count expansion rolls back shared prefix blank",
			matched: "Overview\n\n\nVersion 1",
			old:     "Overview\n\nVersion 1",
			new:     "Overview\n\n\n\nVersion 2",
			want:    "Overview\n\n\n\nVersion 2",
		},
		{
			name:    "explicit blank count expansion rolls back shared suffix blank",
			matched: "Version 1\n\n\nFooter",
			old:     "Version 1\n\nFooter",
			new:     "Version 2\n\n\n\nFooter",
			want:    "Version 2\n\n\n\nFooter",
		},
		{
			name:    "insertion after shared blank keeps file gap before insertion",
			matched: "a\n\n\n\nb",
			old:     "a\n\nb",
			new:     "a\n\nmid\nb",
			want:    "a\n\n\n\nmid\nb",
		},
		{
			name:    "insertion before shared blank keeps file gap after insertion",
			matched: "a\n\n\n\nb",
			old:     "a\n\nb",
			new:     "a\nmid\n\nb",
			want:    "a\nmid\n\n\n\nb",
		},
		{
			name:    "pure deletion of trailing line leaves no orphan blank",
			matched: "a\n\ndrop",
			old:     "a\ndrop",
			new:     "a",
			want:    "a",
		},
		{
			name:    "pure deletion of leading line leaves no orphan blank",
			matched: "drop\n\nb",
			old:     "drop\nb",
			new:     "b",
			want:    "b",
		},
		{
			name:    "pure deletion between prefix and suffix falls back to postGap",
			matched: "a\ndrop\n\nb",
			old:     "a\ndrop\nb",
			new:     "a\nb",
			want:    "a\n\nb",
		},
		{
			name:    "changed first and last lines preserve interior paragraph breaks",
			matched: "Status 1\n\nP1\n\nP2\n\nOwner 1",
			old:     "Status 1\nP1\nP2\nOwner 1",
			new:     "Status 2\nP1\nP2\nOwner 2",
			want:    "Status 2\n\nP1\n\nP2\n\nOwner 2",
		},
		{
			name:    "explicit boundary blank reduction to zero is honored",
			matched: "Heading\n\nOld text\n\nFooter",
			old:     "Heading\n\nOld text\nFooter",
			new:     "Heading\nNew text\nFooter",
			want:    "Heading\nNew text\n\nFooter",
		},
		{
			name:    "explicit blank removal between unchanged lines is honored",
			matched: "Heading\n\nBody\n\nFooter",
			old:     "Heading\n\nBody\nFooter",
			new:     "Heading\nBody\nFooter",
			want:    "Heading\nBody\n\nFooter",
		},
		{
			name:    "explicit blank removal on pure deletion is honored",
			matched: "a\n\ndrop\nb\n\nc",
			old:     "a\n\ndrop\nb\nc",
			new:     "a\nb\nc",
			want:    "a\nb\n\nc",
		},
		{
			name:    "explicit blank removal on pure insertion is honored",
			matched: "a\n\nb\n\nc",
			old:     "a\n\nb\nc",
			new:     "a\nmid\nb\nc",
			want:    "a\nmid\nb\n\nc",
		},
		{
			name:    "new_string using real file indentation anchors interior blank break",
			matched: "Status 1\n\tP1\n\n\tP2\nOwner 1",
			old:     "Status 1\nP1\nP2\nOwner 1",
			new:     "Status 2\n\tP1\n\tP2\nOwner 2",
			want:    "Status 2\n\tP1\n\n\tP2\nOwner 2",
		},
		{
			name:    "explicit re-indentation matching neither old nor file is honored",
			matched: "Status 1\n\tP1\n\n\tP2\nOwner 1",
			old:     "Status 1\n  P1\n  P2\nOwner 1",
			new:     "Status 1\n    P1\n  P2\nOwner 1",
			want:    "Status 1\n    P1\n\n\tP2\nOwner 1",
		},
		{
			name:    "explicit blank count edit around file-indented anchor is honored",
			matched: "Status 1\n\tP1\n\n\tP2\n\nOwner 1",
			old:     "Status 1\nP1\n\nP2\nOwner 1",
			new:     "Status 2\n\tP1\n\tP2\nOwner 2",
			want:    "Status 2\n\tP1\n\tP2\n\nOwner 2",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := reconcileBlankTolerantReplacement(tc.matched, tc.old, tc.new)
			if !ok || got != tc.want {
				t.Fatalf("reconcileBlankTolerantReplacement(%q, %q, %q) = (%q, %v), want (%q, true)", tc.matched, tc.old, tc.new, got, ok, tc.want)
			}
		})
	}

	t.Run("oversized unaligned interior returns ok=false while localized large edit returns ok=true", func(t *testing.T) {
		t.Parallel()
		var oldBody, newBody []string
		for i := range 130 {
			oldBody = append(oldBody, "old"+strings.Repeat("x", i%5+1))
			newBody = append(newBody, "new"+strings.Repeat("y", i%5+1))
		}
		matched := "Head1\n\nHead2\n\n" + strings.Join(oldBody, "\n") + "\n\nTail1\n\nTail2"
		oldStr := "Head1\nHead2\n" + strings.Join(oldBody, "\n") + "\nTail1\nTail2"
		newStr := "Head1\nHead2\n" + strings.Join(newBody, "\n") + "\nTail1\nTail2"
		if got, ok := reconcileBlankTolerantReplacement(matched, oldStr, newStr); ok || got != "" {
			t.Fatalf("oversized interior = (%q, %v), want (\"\", false)", got, ok)
		}

		localBody := append([]string(nil), oldBody...)
		localBody[65] = "changed middle line"
		localNew := "Head1\nHead2\n" + strings.Join(localBody, "\n") + "\nTail1\nTail2"
		want := "Head1\n\nHead2\n\n" + strings.Join(localBody, "\n") + "\n\nTail1\n\nTail2"
		got, ok := reconcileBlankTolerantReplacement(matched, oldStr, localNew)
		if !ok || got != want {
			t.Fatalf("localized large-block reconciliation = (%q, %v), want (%q, true)", got, ok, want)
		}
	})
}

// TestNearestFileRegion_IncludesOneBasedLineNumber pins the near-miss
// diagnostic's line number: the snippet must say which 1-based file line the
// region starts on, not just show its text.
func TestNearestFileRegion_IncludesOneBasedLineNumber(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		content string
		old     string
		want    string
	}{
		{name: "second line", content: "one\ntwo\nthree\n", old: "two\nthree", want: "L2:\ntwo\nthree"},
		{name: "fourth line", content: "zero\nzero\nzero\ntarget line\n", old: "target line", want: "L4:\ntarget line"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got, _ := nearestFileRegion(tc.content, tc.old); got != tc.want {
				t.Fatalf("nearestFileRegion(%q, %q) = %q, want %q", tc.content, tc.old, got, tc.want)
			}
		})
	}
}

func TestNearestEditLineUsesAlignedContext(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		content  string
		old      []string
		wantLine int
		wantTied bool
	}{
		{
			name:     "later line rescues changed header",
			content:  "intro\nheader changed\nship Friday\n",
			old:      []string{"header old", "ship Friday"},
			wantLine: 2,
		},
		{
			name:     "later line rescues blank header",
			content:  "intro\n\nship Friday\n",
			old:      []string{"", "ship Friday"},
			wantLine: 2,
		},
		{
			name:     "identical headings follow their stronger context",
			content:  "heading\nother\ntail\nheading\nship Friday\nmore\n",
			old:      []string{"heading", "ship Friday"},
			wantLine: 4,
		},
		{
			name:     "tied blocks keep earliest and flag tie",
			content:  "head\nship Friday\nhead\nship Friday\n",
			old:      []string{"head", "ship Friday"},
			wantLine: 1,
			wantTied: true,
		},
		{
			name:     "better score resets tie",
			content:  "head weak\nother\nhead weak\nfiller\nhead\nship Friday\n",
			old:      []string{"head", "ship Friday"},
			wantLine: 5,
		},
		{
			name:     "later brace alone does not rescue",
			content:  "unrelated\n}\n",
			old:      []string{"head", "}"},
			wantLine: 0,
		},
		{
			name:     "all blank request has no candidate",
			content:  "a\n\n",
			old:      []string{"", ""},
			wantLine: 0,
		},
		{
			name:     "empty file has no candidate",
			content:  "",
			old:      []string{"ship Friday"},
			wantLine: 0,
		},
		{
			name:     "short EOF window uses available lines",
			content:  "header changed\nship Friday",
			old:      []string{"header old", "ship Friday", "later"},
			wantLine: 1,
		},
		{
			name:     "blank middle line kept in place",
			content:  "intro\nhead\n\nship Friday\n",
			old:      []string{"head", "", "ship Friday"},
			wantLine: 2,
		},
		{
			name:     "punctuation folding locates line",
			content:  "intro\nhead\ndon’t\n",
			old:      []string{"head", "don't"},
			wantLine: 2,
		},
		{
			name:     "exact normalized context outranks substring template",
			content:  "[service]\nretries = 5\nmode = production\n# [service] example\nretries =\nmode =\n",
			old:      []string{"[service]", "retries = 3", "mode = production"},
			wantLine: 1,
		},
		{
			name:     "substring lines still locate partial-line edit",
			content:  "intro\n# [service] example\nretries =\nmode =\n",
			old:      []string{"[service]", "retries = 3", "mode = production"},
			wantLine: 2,
		},
		{
			name:     "equal substring candidates still tie",
			content:  "# [service] example\nretries =\nmode =\nseparator\n# [service] example\nretries =\nmode =\n",
			old:      []string{"[service]", "retries = 3", "mode = production"},
			wantLine: 1,
			wantTied: true,
		},
		{
			name:     "rounding-only score difference keeps earliest tie",
			content:  "owner = a\nfeature off\ncache ready\nowner = b\nfeature on\ncache stale\n",
			old:      []string{"owner = old", "feature on", "cache ready"},
			wantLine: 1,
			wantTied: true,
		},
		{
			name:     "later-line fallback survives when first-line anchor is gone",
			content:  "unrelated\n# inserted comment\nmode = safe\nowner = team\n",
			old:      []string{"setting = old", "mode = safe", "owner = team"},
			wantLine: 2,
		},
		{
			name:     "later-line fallback survives two-line comment when anchor is gone",
			content:  "# inserted one\n# inserted two\nprepare()\ncommit()\n",
			old:      []string{"func target() {", "prepare()", "commit()"},
			wantLine: 2,
		},
		{
			name:     "partial first-line similarity is not suppressed by earlier anchor",
			content:  "owner: old\nfiller\nowner: new\nship Friday\ndeploy Saturday\n",
			old:      []string{"owner: old", "ship Friday", "deploy Saturday"},
			wantLine: 3,
		},
		{
			name:     "limit two allows non-overlapping candidate below anchor",
			content:  "setting = old\nfiller\n# other\nmode = safe\n",
			old:      []string{"setting = old", "mode = safe"},
			wantLine: 1,
			wantTied: true,
		},
		{
			name:     "partial first-line score does not veto exact later line",
			content:  "timeout = 3\nattempts = 5\nmode = production\n",
			old:      []string{"retries = 3", "mode = production"},
			wantLine: 2,
		},
		{
			name:     "similar subsection heading competes despite exact preceding heading",
			content:  "## Deployment\n### Deployment (production)\nrun migrations\nrestart workers\n",
			old:      []string{"## Deployment", "run migrations", "restart workers"},
			wantLine: 2,
		},
		{
			name:     "repeated exact heading is distinguished by later context",
			content:  "[production]\nretries = 1\nmode = dry\n[production]\nretries = 3\nmode = active\n",
			old:      []string{"[production]", "retries = 3", "mode = active"},
			wantLine: 4,
		},
		{
			name:     "missing heading still rescues matching trailing lines",
			content:  "[staging]\nretries = 3\nmode = active\n",
			old:      []string{"[production]", "retries = 3", "mode = active"},
			wantLine: 1,
		},
		{
			name:     "distant exact first line does not hijack stronger trailing block",
			content:  "[production]\nunrelated marker\nanother marker\n[staging]\nretries = 3\nmode = active\n",
			old:      []string{"[production]", "retries = 3", "mode = active"},
			wantLine: 4,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			line, tied := NearestEditLine(strings.SplitSeq(tc.content, "\n"), tc.old)
			if line != tc.wantLine || tied != tc.wantTied {
				t.Fatalf("NearestEditLine = (%d, %v), want (%d, %v)", line, tied, tc.wantLine, tc.wantTied)
			}
		})
	}
}

func TestFindFuzzyMatchWindowBoundaries(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		content string
		old     string
		want    string
	}{
		{name: "single-line match keeps the file's spacing", content: "  x  \nb", old: "x", want: "  x  "},
		{name: "multi-line window match keeps each line's spacing", content: "q\n  x\n", old: "q\n x", want: "q\n  x"},
		{name: "window spanning two whole lines", content: "p\nq\n", old: "p\nq", want: "p\nq"},
		{name: "single-line pass wins over the window pass", content: "m\nn\n", old: "n\n", want: "n"},
		{name: "no match", content: "a\nb\nc", old: "zzz", want: ""},
		{name: "window order is not the match", content: "a\nb", old: "b\na", want: ""},
		{name: "empty content", content: "", old: "x", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := findFuzzyMatch(tc.content, tc.old); got != tc.want {
				t.Fatalf("findFuzzyMatch(%q, %q) = %q, want %q", tc.content, tc.old, got, tc.want)
			}
		})
	}
}

func TestNearestFileRegionWindowBoundaries(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		content string
		old     string
		want    string
	}{
		{name: "window spans the matching line and the next", content: "one\ntwo\nthree", old: "two\nthree", want: "L2:\ntwo\nthree"},
		{name: "window past the end keeps the trailing empty segment", content: "alpha\nneedle line\n", old: "needle line\nmore", want: "L2:\nneedle line\n"},
		{name: "nothing similar enough", content: "one\ntwo\nthree", old: "four five", want: ""},
		{name: "empty content", content: "", old: "x", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got, _ := nearestFileRegion(tc.content, tc.old); got != tc.want {
				t.Fatalf("nearestFileRegion(%q, %q) = %q, want %q", tc.content, tc.old, got, tc.want)
			}
		})
	}
}

func TestNearestRegionLimitsAndAmbiguity(t *testing.T) {
	t.Parallel()

	t.Run("nine line request clips after eight complete lines", func(t *testing.T) {
		t.Parallel()
		lines := []string{"one", "two", "three", "four", "five", "six", "seven", "eight", "nine"}
		content := strings.Join(lines, "\n") + "\n"
		oldLines := slices.Clone(lines)
		oldLines[len(oldLines)-1] = "nint"
		region, detail := nearestFileRegion(content, strings.Join(oldLines, "\n"))
		wantPrefix := "L1:\n" + strings.Join(lines[:8], "\n")
		if !strings.HasPrefix(region, wantPrefix) {
			t.Fatalf("region = %q, want prefix %q", region, wantPrefix)
		}
		if strings.Contains(region, "\nnine") {
			t.Fatalf("region included the ninth line: %q", region)
		}
		if !strings.Contains(region, "clipped") || !strings.Contains(region, "inspect the target") {
			t.Fatalf("region missing explicit clipping advice: %q", region)
		}
		if detail != "" {
			t.Fatalf("detail = %q, want empty for equal displayed lines", detail)
		}
	})

	t.Run("multibyte line over byte cap stops before partial line", func(t *testing.T) {
		t.Parallel()
		long := strings.Repeat("é", 1024) + "’"
		oldLong := strings.Repeat("é", 1024) + "'"
		region, detail := nearestFileRegion("keep\n"+long+"\n", "keep\n"+oldLong)
		if !strings.HasPrefix(region, "L1:\nkeep\n") {
			t.Fatalf("region = %q, want complete first line at L1", region)
		}
		if strings.Contains(region, "é") {
			t.Fatalf("region included any part of the oversized multibyte line: %q", region)
		}
		if !strings.Contains(region, "clipped") || !strings.Contains(region, "inspect the target") {
			t.Fatalf("region missing explicit clipping advice: %q", region)
		}
		if detail != "" {
			t.Fatalf("detail = %q, want empty when the difference would be clipped", detail)
		}
	})

	t.Run("oversized first line keeps location", func(t *testing.T) {
		t.Parallel()
		long := strings.Repeat("é", 1024) + "’"
		oldLong := strings.Repeat("é", 1024) + "'"
		region, detail := nearestFileRegion("intro\n"+long+"\n", oldLong)
		if !strings.HasPrefix(region, "L2:\n") {
			t.Fatalf("region = %q, want location L2 for oversized first line", region)
		}
		if strings.Contains(region, "é") {
			t.Fatalf("region included part of the oversized first line: %q", region)
		}
		if !strings.Contains(region, "clipped") || !strings.Contains(region, "inspect the target") {
			t.Fatalf("region missing explicit clipping advice: %q", region)
		}
		if detail != "" {
			t.Fatalf("detail = %q, want empty for clipped oversized line", detail)
		}
	})

	t.Run("duplicate candidates keep earliest and mark tie", func(t *testing.T) {
		t.Parallel()
		content := "alpha block\nship Friday\nseparator\nalpha block\nship Friday\n"
		region, detail := nearestFileRegion(content, "alpha block\nship Friday")
		wantPrefix := "L1:\nalpha block\nship Friday\n"
		if !strings.HasPrefix(region, wantPrefix) {
			t.Fatalf("region = %q, want earliest candidate %q", region, wantPrefix)
		}
		if !strings.Contains(region, "tied") || !strings.Contains(region, "inspect the target") {
			t.Fatalf("region missing explicit tie advice: %q", region)
		}
		if detail != "" {
			t.Fatalf("detail = %q, want empty for equal displayed lines", detail)
		}
	})
}

func TestNearestRegionFoldedWhitespaceAndAmbiguity(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		content    string
		old        string
		wantRegion string
		wantDetail string
	}{
		{
			name:       "mismatched leading whitespace aligns at column one",
			content:    "\treturn \"don’t\"",
			old:        "  return \"don't\"",
			wantRegion: "L1:\n\treturn \"don’t\"",
			wantDetail: "first difference at L1, column 1: wanted ' ', got '\\t'",
		},
		{
			name:       "different leading whitespace widths align at column one",
			content:    "    return \"don’t\"",
			old:        "  return \"don't\"",
			wantRegion: "L1:\n    return \"don’t\"",
			wantDetail: "first difference at L1, column 3: wanted 'r', got ' '",
		},
		{
			name:       "indented want starting mid-line is ambiguous",
			content:    "prefix  don’t",
			old:        "  don't",
			wantRegion: "L1:\nprefix  don’t",
		},
		{
			name:       "repeated folded substring is ambiguous",
			content:    "say \"don’t\" or \"don’t\"",
			old:        "don't",
			wantRegion: "L1:\nsay \"don’t\" or \"don’t\"",
		},
		{
			name:       "ambiguous folded first line suppresses later-line detail",
			content:    "prefix  don’t\nship Monday",
			old:        "  don't\nship Friday",
			wantRegion: "L1:\nprefix  don’t\nship Monday",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			region, detail := nearestFileRegion(tc.content, tc.old)
			if region != tc.wantRegion {
				t.Fatalf("region = %q, want %q", region, tc.wantRegion)
			}
			if detail != tc.wantDetail {
				t.Fatalf("detail = %q, want %q", detail, tc.wantDetail)
			}
		})
	}
}

func TestFirstDifferenceDetailAtEOFWithoutRemainingWantedRunes(t *testing.T) {
	t.Parallel()
	if got := firstDifferenceDetailFrom(1, "same", "same", 0, true); got != "" {
		t.Fatalf("detail = %q, want empty when both values ended", got)
	}
}

// Not parallel: the allocation measurement must exclude sibling test activity.
// TestFindFuzzyMatchBoundsAllocationOnALineHeavyFile pins the same bound on
// edit_file's fuzzy scan.
func TestFindFuzzyMatchBoundsAllocationOnALineHeavyFile(t *testing.T) {
	content := strings.Repeat("\n", lineHeavyBytes)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	findFuzzyMatch(content, "absent")
	runtime.ReadMemStats(&after)
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 1<<20 {
		t.Fatalf("fuzzy-matching a %d-byte line-heavy buffer allocated %d bytes, want a streamed scan", len(content), allocated)
	}
}

// Not parallel: the allocation measurement must exclude sibling test activity.
// TestFindFuzzyMatchBlankLineFallbackBoundsAllocationOnALineHeavyFile pins the
// streaming bound when a multi-line needle misses the fixed-window pass and
// enters the blank-line-tolerant fallback over a newline-heavy buffer.
func TestFindFuzzyMatchBlankLineFallbackBoundsAllocationOnALineHeavyFile(t *testing.T) {
	content := strings.Repeat("\n", lineHeavyBytes)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	spans, ambigLines, limitExceeded, blankTolerant := findFuzzyMatchSpans(content, "absent1\nabsent2", false, 10)
	runtime.ReadMemStats(&after)
	if spans != nil || ambigLines != nil || limitExceeded || blankTolerant {
		t.Fatalf("unexpected match on all-newline buffer: (%v, %v, %v, %v)", spans, ambigLines, limitExceeded, blankTolerant)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 1<<20 {
		t.Fatalf("blank-line fallback over a %d-byte line-heavy buffer allocated %d bytes, want a streamed scan", len(content), allocated)
	}
}

// Not parallel: the allocation measurement must exclude sibling test activity.
// TestNearestFileRegionBoundsAllocationOnALineHeavyFile pins the same bound on
// edit_file's nearest-region diagnostic.
func TestNearestFileRegionBoundsAllocationOnALineHeavyFile(t *testing.T) {
	content := strings.Repeat("\n", lineHeavyBytes)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, _ = nearestFileRegion(content, "absent thing")
	runtime.ReadMemStats(&after)
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 1<<20 {
		t.Fatalf("nearest-region over a %d-byte line-heavy buffer allocated %d bytes, want a streamed scan", len(content), allocated)
	}
}
