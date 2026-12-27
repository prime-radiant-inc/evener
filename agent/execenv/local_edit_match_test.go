package execenv

import (
	"slices"
	"strings"
	"testing"
)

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
		{
			name:      "ambiguous matches report candidate line numbers",
			content:   "  foo bar\nmiddle\n\tfoo\tbar\nother\nfoo   bar\n",
			old:       "foo bar",
			maxSpans:  10,
			wantAmbig: []int{1, 3, 5},
		},
		{
			name:      "ambiguous candidate lines stop at ten",
			content:   "  foo bar\n" + strings.Repeat("middle\n  foo bar\n", 11),
			old:       "foo bar",
			maxSpans:  100,
			wantAmbig: []int{1, 3, 5, 7, 9, 11, 13, 15, 17, 19},
		},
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

// TestFindFuzzyMatchSpans_SingleAndMultiLineOffsets pins that every accepted
// span is an exact byte range of the file content: the returned offsets must
// slice the file's own whitespace variant of the needle, not a normalized copy.
func TestFindFuzzyMatchSpans_SingleAndMultiLineOffsets(t *testing.T) {
	t.Parallel()
	content := "alpha\n  foo    bar  \n\tbaz\tqux\nomega\n"

	t.Run("single line", func(t *testing.T) {
		t.Parallel()
		spans, ambigLines, limitExceeded, blankTolerant := findFuzzyMatchSpans(content, "foo bar", false, 10)
		if limitExceeded || ambigLines != nil || len(spans) != 1 || blankTolerant {
			t.Fatalf("findFuzzyMatchSpans single-line = (%v, %v, %v, %v), want one non-blank-tolerant span", spans, ambigLines, limitExceeded, blankTolerant)
		}
		want := "  foo    bar  "
		start := strings.Index(content, want)
		if got := content[spans[0].start:spans[0].end]; got != want {
			t.Fatalf("single-line span = %q, want %q", got, want)
		}
		if spans[0].start != start || spans[0].end != start+len(want) {
			t.Fatalf("single-line offsets = [%d,%d), want [%d,%d)", spans[0].start, spans[0].end, start, start+len(want))
		}
	})

	t.Run("multi line", func(t *testing.T) {
		t.Parallel()
		spans, ambigLines, limitExceeded, blankTolerant := findFuzzyMatchSpans(content, "foo bar\nbaz qux", false, 10)
		if limitExceeded || ambigLines != nil || len(spans) != 1 || blankTolerant {
			t.Fatalf("findFuzzyMatchSpans multi-line = (%v, %v, %v, %v), want one non-blank-tolerant span", spans, ambigLines, limitExceeded, blankTolerant)
		}
		want := "  foo    bar  \n\tbaz\tqux"
		start := strings.Index(content, want)
		if got := content[spans[0].start:spans[0].end]; got != want {
			t.Fatalf("multi-line span = %q, want %q", got, want)
		}
		if spans[0].start != start || spans[0].end != start+len(want) {
			t.Fatalf("multi-line offsets = [%d,%d), want [%d,%d)", spans[0].start, spans[0].end, start, start+len(want))
		}
	})
}

// TestFindFuzzyMatchSpans_EmptyNormalizedNeedle guards the whitespace-only
// needle: normalizing to "" must match nothing, in either collection mode, so
// a tab-only old_string never selects an empty line.
func TestFindFuzzyMatchSpans_EmptyNormalizedNeedle(t *testing.T) {
	t.Parallel()
	content := "one\n\nthree\n"
	for _, replaceAll := range []bool{false, true} {
		spans, ambigLines, limitExceeded, blankTolerant := findFuzzyMatchSpans(content, "\t  ", replaceAll, 10)
		if spans != nil || ambigLines != nil || limitExceeded || blankTolerant {
			t.Fatalf("findFuzzyMatchSpans(whitespace-only, replaceAll=%v) = (%v, %v, %v, %v), want (nil, nil, false, false)",
				replaceAll, spans, ambigLines, limitExceeded, blankTolerant)
		}
	}
}

// TestFindFuzzyMatchSpans_AmbiguousLineNumbers pins the single-match contract:
// two or more distinct whitespace variants are ambiguous, and the candidates
// name their 1-based file lines without rescanning.
func TestFindFuzzyMatchSpans_AmbiguousLineNumbers(t *testing.T) {
	t.Parallel()
	content := "  foo bar\nmiddle\n\tfoo\tbar\nother\nfoo   bar\n"
	spans, ambigLines, limitExceeded, _ := findFuzzyMatchSpans(content, "foo bar", false, 10)
	if spans != nil {
		t.Fatalf("ambiguous match returned spans %v, want nil", spans)
	}
	if limitExceeded {
		t.Fatalf("ambiguous match reported a span-limit overflow")
	}
	if want := []int{1, 3, 5}; !slices.Equal(ambigLines, want) {
		t.Fatalf("ambiguous line numbers = %v, want %v", ambigLines, want)
	}

	// The candidate list stops at ten lines even when more variants match.
	var many strings.Builder
	for i := range 12 {
		if i > 0 {
			many.WriteString("middle\n")
		}
		many.WriteString("  foo bar\n")
	}
	spans, ambigLines, limitExceeded, _ = findFuzzyMatchSpans(many.String(), "foo bar", false, 100)
	if spans != nil || limitExceeded {
		t.Fatalf("many-variant match = (%v, %v, %v), want nil spans without overflow", spans, ambigLines, limitExceeded)
	}
	if want := []int{1, 3, 5, 7, 9, 11, 13, 15, 17, 19}; !slices.Equal(ambigLines, want) {
		t.Fatalf("capped ambiguous line numbers = %v, want %v", ambigLines, want)
	}
}

// TestFindFuzzyMatchSpans_ReplaceAllNonOverlapping pins replace_all collection:
// every whitespace variant is returned by offset, and a matched multi-line
// window is consumed so its overlapping successor windows are not emitted.
func TestFindFuzzyMatchSpans_ReplaceAllNonOverlapping(t *testing.T) {
	t.Parallel()

	t.Run("single line", func(t *testing.T) {
		t.Parallel()
		content := "  foo bar\nmiddle\n\tfoo\tbar\nfoo   bar\n"
		spans, ambigLines, limitExceeded, _ := findFuzzyMatchSpans(content, "foo bar", true, 100)
		if limitExceeded || ambigLines != nil {
			t.Fatalf("replace_all single-line = (%v, %v, %v)", spans, ambigLines, limitExceeded)
		}
		want := []string{"  foo bar", "\tfoo\tbar", "foo   bar"}
		if len(spans) != len(want) {
			t.Fatalf("replace_all single-line spans = %v, want %d", spans, len(want))
		}
		for i, w := range want {
			if got := content[spans[i].start:spans[i].end]; got != w {
				t.Fatalf("replace_all single-line span %d = %q, want %q", i, got, w)
			}
		}
	})

	t.Run("multi line window consumed", func(t *testing.T) {
		t.Parallel()
		content := "a\na\na"
		spans, ambigLines, limitExceeded, _ := findFuzzyMatchSpans(content, "a\na", true, 100)
		if limitExceeded || ambigLines != nil {
			t.Fatalf("replace_all multi-line = (%v, %v, %v)", spans, ambigLines, limitExceeded)
		}
		if len(spans) != 1 {
			t.Fatalf("replace_all overlapping windows spans = %v, want exactly one", spans)
		}
		if got := content[spans[0].start:spans[0].end]; got != "a\na" {
			t.Fatalf("replace_all multi-line span = %q, want %q", got, "a\na")
		}
	})

	t.Run("multi line non-overlapping sequence", func(t *testing.T) {
		t.Parallel()
		content := "a\na\nmid\na\na"
		spans, ambigLines, limitExceeded, _ := findFuzzyMatchSpans(content, "a\na", true, 100)
		if limitExceeded || ambigLines != nil {
			t.Fatalf("replace_all multi-line sequence = (%v, %v, %v)", spans, ambigLines, limitExceeded)
		}
		if len(spans) != 2 {
			t.Fatalf("replace_all multi-line sequence spans = %v, want two", spans)
		}
		for i, want := range []string{"a\na", "a\na"} {
			if got := content[spans[i].start:spans[i].end]; got != want {
				t.Fatalf("replace_all multi-line sequence span %d = %q, want %q", i, got, want)
			}
		}
	})
}

// TestFindFuzzyMatchSpans_MaxSpansLimit pins the span budget: a budget that is
// already used up rejects the first match, and exceeding the budget discards
// every collected span rather than returning a partial result.
func TestFindFuzzyMatchSpans_MaxSpansLimit(t *testing.T) {
	t.Parallel()

	t.Run("zero budget single match", func(t *testing.T) {
		t.Parallel()
		spans, ambigLines, limitExceeded, _ := findFuzzyMatchSpans("foo bar\n", "foo bar", false, 0)
		if !limitExceeded || spans != nil || ambigLines != nil {
			t.Fatalf("maxSpans=0 = (%v, %v, %v), want (nil, nil, true)", spans, ambigLines, limitExceeded)
		}
	})

	t.Run("two span budget three matches", func(t *testing.T) {
		t.Parallel()
		content := "foo bar\nmid\nfoo bar\nmid\nfoo bar\n"
		spans, ambigLines, limitExceeded, _ := findFuzzyMatchSpans(content, "foo bar", true, 2)
		if !limitExceeded || spans != nil || ambigLines != nil {
			t.Fatalf("maxSpans=2 with three matches = (%v, %v, %v), want (nil, nil, true)", spans, ambigLines, limitExceeded)
		}
	})

	// Single-match mode never adds a second span, so a one-span budget must
	// not turn a second distinct match into an overflow: ambiguity outranks
	// the budget and reports its candidate lines instead.
	t.Run("one span budget two matches reports ambiguity", func(t *testing.T) {
		t.Parallel()
		content := "  foo bar\nmiddle\n\tfoo\tbar\n"
		spans, ambigLines, limitExceeded, _ := findFuzzyMatchSpans(content, "foo bar", false, 1)
		if limitExceeded || spans != nil {
			t.Fatalf("maxSpans=1 with two matches = (%v, %v, %v), want ambiguity without overflow", spans, ambigLines, limitExceeded)
		}
		if want := []int{1, 3}; !slices.Equal(ambigLines, want) {
			t.Fatalf("ambiguous line numbers = %v, want %v", ambigLines, want)
		}
	})
}

func TestFindFuzzyMatchSpans_BlankLineTolerantUniqueFallback(t *testing.T) {
	t.Parallel()

	t.Run("missing blank line unique match", func(t *testing.T) {
		t.Parallel()
		content := "alpha\n}\n\nfunction boundaryRank(x) {\n  return x\n}\n"
		old := "}\nfunction boundaryRank(x) {"
		spans, ambigLines, limitExceeded, blankTolerant := findFuzzyMatchSpans(content, old, false, 10)
		if limitExceeded || ambigLines != nil || len(spans) != 1 || !blankTolerant {
			t.Fatalf("findFuzzyMatchSpans = (%v, %v, %v, %v), want one blank-tolerant span", spans, ambigLines, limitExceeded, blankTolerant)
		}
		want := "}\n\nfunction boundaryRank(x) {"
		if got := content[spans[0].start:spans[0].end]; got != want {
			t.Fatalf("matched span = %q, want %q", got, want)
		}
	})

	t.Run("extra blank line in oldString unique match", func(t *testing.T) {
		t.Parallel()
		content := "alpha\n}\nfunction boundaryRank(x) {\n  return x\n}\n"
		old := "}\n\nfunction boundaryRank(x) {"
		spans, ambigLines, limitExceeded, blankTolerant := findFuzzyMatchSpans(content, old, false, 10)
		if limitExceeded || ambigLines != nil || len(spans) != 1 || !blankTolerant {
			t.Fatalf("findFuzzyMatchSpans = (%v, %v, %v, %v), want one blank-tolerant span", spans, ambigLines, limitExceeded, blankTolerant)
		}
		want := "}\nfunction boundaryRank(x) {"
		if got := content[spans[0].start:spans[0].end]; got != want {
			t.Fatalf("matched span = %q, want %q", got, want)
		}
	})

	t.Run("missing blank line combined with tabs vs spaces", func(t *testing.T) {
		t.Parallel()
		content := "pkg\n\t}\n\n\tfunction   boundaryRank(x) {\n\t\treturn x\n\t}\n"
		old := "  }\n  function boundaryRank(x) {"
		spans, ambigLines, limitExceeded, blankTolerant := findFuzzyMatchSpans(content, old, false, 10)
		if limitExceeded || ambigLines != nil || len(spans) != 1 || !blankTolerant {
			t.Fatalf("findFuzzyMatchSpans = (%v, %v, %v, %v), want one blank-tolerant span", spans, ambigLines, limitExceeded, blankTolerant)
		}
		want := "\t}\n\n\tfunction   boundaryRank(x) {"
		if got := content[spans[0].start:spans[0].end]; got != want {
			t.Fatalf("matched span = %q, want %q", got, want)
		}
	})

	t.Run("ambiguous duplicate reports candidate lines", func(t *testing.T) {
		t.Parallel()
		content := "}\n\nfunction f() {\n  return 1\n}\n\nfunction f() {\n  return 2\n}\n"
		old := "}\nfunction f() {"
		spans, ambigLines, limitExceeded, blankTolerant := findFuzzyMatchSpans(content, old, false, 10)
		if spans != nil || limitExceeded || blankTolerant {
			t.Fatalf("ambiguous blank-line fallback = (%v, %v, %v, %v), want nil spans without overflow", spans, ambigLines, limitExceeded, blankTolerant)
		}
		if want := []int{1, 5}; !slices.Equal(ambigLines, want) {
			t.Fatalf("ambiguous lines = %v, want %v", ambigLines, want)
		}
	})

	t.Run("self-overlapping blank-separated repeats are ambiguous", func(t *testing.T) {
		t.Parallel()
		content := "foo()\n\nfoo()\n\nfoo()\n"
		spans, ambigLines, limitExceeded, blankTolerant := findFuzzyMatchSpans(content, "foo()\nfoo()", false, 10)
		if spans != nil || limitExceeded || blankTolerant {
			t.Fatalf("self-overlapping match = (%v, %v, %v, %v), want ambiguity", spans, ambigLines, limitExceeded, blankTolerant)
		}
		if want := []int{1, 3}; !slices.Equal(ambigLines, want) {
			t.Fatalf("ambiguous lines = %v, want %v", ambigLines, want)
		}
	})

	t.Run("replaceAll disables blank-line fallback", func(t *testing.T) {
		t.Parallel()
		content := "alpha\n}\n\nfunction boundaryRank(x) {\n  return x\n}\n"
		old := "}\nfunction boundaryRank(x) {"
		spans, ambigLines, limitExceeded, blankTolerant := findFuzzyMatchSpans(content, old, true, 10)
		if spans != nil || ambigLines != nil || limitExceeded || blankTolerant {
			t.Fatalf("replaceAll blank-line fallback = (%v, %v, %v, %v), want (nil, nil, false, false)", spans, ambigLines, limitExceeded, blankTolerant)
		}
	})

	t.Run("trailing newline in oldString is matched as a terminator", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name    string
			content string
			old     string
			want    string // empty means the fallback declines
		}{
			{
				name:    "included in the matched span",
				content: "Overview\nVersion 1\nFooter\n",
				old:     "Overview\n\nVersion 1\n",
				want:    "Overview\nVersion 1\n",
			},
			{
				name:    "required in the file",
				content: "Overview\nVersion 1",
				old:     "Overview\n\nVersion 1\n",
			},
			{
				name:    "unterminated EOF occurrence is not a second match",
				content: "Overview\nVersion 1\nmid\nOverview\nVersion 1",
				old:     "Overview\n\nVersion 1\n",
				want:    "Overview\nVersion 1\n",
			},
			{
				name:    "trailing blank line still disables fallback",
				content: "Overview\nVersion 1\nFooter\n",
				old:     "Overview\n\nVersion 1\n\n",
			},
			{
				name:    "trailing whitespace-only line still disables fallback",
				content: "Overview\nVersion 1\nFooter\n",
				old:     "Overview\n\nVersion 1\n  \n",
			},
			{
				name:    "leading blank line disables fallback",
				content: "alpha\n}\n\n\nfunction boundaryRank(x) {\n  return x\n}\n",
				old:     "\n}\nfunction boundaryRank(x) {",
			},
			{
				name:    "leading whitespace-only line disables fallback",
				content: "alpha\n}\n\n\nfunction boundaryRank(x) {\n  return x\n}\n",
				old:     "   \n}\nfunction boundaryRank(x) {",
			},
			{
				name:    "trailing whitespace-only line disables fallback",
				content: "alpha\n}\n\n\nfunction boundaryRank(x) {\n  return x\n}\n",
				old:     "}\nfunction boundaryRank(x) {\n\t ",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				spans, ambigLines, limitExceeded, blankTolerant := findFuzzyMatchSpans(tc.content, tc.old, false, 10)
				if tc.want == "" {
					if spans != nil || ambigLines != nil || limitExceeded || blankTolerant {
						t.Fatalf("findFuzzyMatchSpans(%q) = (%v, %v, %v, %v), want declined", tc.content, spans, ambigLines, limitExceeded, blankTolerant)
					}
					return
				}
				if limitExceeded || ambigLines != nil || len(spans) != 1 || !blankTolerant {
					t.Fatalf("findFuzzyMatchSpans(%q) = (%v, %v, %v, %v), want one blank-tolerant span", tc.content, spans, ambigLines, limitExceeded, blankTolerant)
				}
				if got := tc.content[spans[0].start:spans[0].end]; got != tc.want {
					t.Fatalf("matched span = %q, want %q", got, tc.want)
				}
			})
		}
	})

	t.Run("maxSpans budget respected on fallback", func(t *testing.T) {
		t.Parallel()
		content := "alpha\n}\n\nfunction boundaryRank(x) {\n  return x\n}\n"
		old := "}\nfunction boundaryRank(x) {"
		spans, ambigLines, limitExceeded, blankTolerant := findFuzzyMatchSpans(content, old, false, 0)
		if !limitExceeded || spans != nil || ambigLines != nil || blankTolerant {
			t.Fatalf("maxSpans=0 fallback = (%v, %v, %v, %v), want (nil, nil, true, false)", spans, ambigLines, limitExceeded, blankTolerant)
		}

		dup := "}\n\nfunction f() {\n}\n\nfunction f() {\n"
		spans, ambigLines, limitExceeded, blankTolerant = findFuzzyMatchSpans(dup, "}\nfunction f() {", false, 1)
		if limitExceeded || spans != nil || blankTolerant || !slices.Equal(ambigLines, []int{1, 4}) {
			t.Fatalf("maxSpans=1 ambiguous fallback = (%v, %v, %v, %v), want ambig [1 4]", spans, ambigLines, limitExceeded, blankTolerant)
		}
	})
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
