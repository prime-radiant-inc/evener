package execenv

import (
	"runtime"
	"slices"
	"strings"
	"testing"
)

// The read_file and edit windows present a whole (already capped) file as
// lines. Splitting the whole file into per-line strings amplifies a
// newline-heavy file at the read cap into ~16 bytes of slice header for every
// line — gigabytes past the cap the read just enforced — so the windows are
// streamed instead. The boundary tables below pin byte-identical output; the
// allocation probes pin that no window materializes every line (issue #4556).

func TestNumberLinesWindowBoundaries(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		text       string
		offsetLine *int
		limitLines *int
		want       string
	}{
		{name: "whole file", text: "a\nb\nc", want: "1\ta\n2\tb\n3\tc\n"},
		{name: "offset past the first line", text: "a\nb\nc", offsetLine: new(2), want: "2\tb\n3\tc\n"},
		{name: "limit short of the end", text: "a\nb\nc", limitLines: new(2), want: "1\ta\n2\tb\n"},
		{name: "limit from an offset", text: "a\nb\nc", offsetLine: new(2), limitLines: new(1), want: "2\tb\n"},
		{name: "offset past the end", text: "a\nb\nc", offsetLine: new(4), want: ""},
		{name: "trailing newline is not an extra row", text: "a\n", want: "1\ta\n"},
		{name: "offset past a single-line file", text: "a\n", offsetLine: new(2), want: ""},
		{name: "offset past a trailing newline", text: "a\n", offsetLine: new(3), want: ""},
		{name: "empty file is one empty line", text: "", want: "1\t\n"},
		{name: "crlf normalized before numbering", text: "a\r\nb", want: "1\ta\n2\tb\n"},
		{name: "interior empty line with a trailing newline", text: "a\n\nb\n", want: "1\ta\n2\t\n3\tb\n"},
		{name: "genuine trailing blank line stays a row", text: "a\n\n", want: "1\ta\n2\t\n"},
		{name: "lone newline is one empty row", text: "\n", want: "1\t\n"},
		{name: "single line beyond a large limit", text: "a", limitLines: new(5), want: "1\ta\n"},
		{name: "last line from an offset", text: "a\nb", offsetLine: new(2), limitLines: new(5), want: "2\tb\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := NumberLines(tc.text, tc.offsetLine, tc.limitLines); got != tc.want {
				t.Fatalf("NumberLines(%q, %v, %v) = %q, want %q", tc.text, tc.offsetLine, tc.limitLines, got, tc.want)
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
		{
			name:       "unaligned partial line suppresses unsupported column",
			content:    "status = pending review\nkeep this line",
			old:        "approval\nkeep this line",
			wantRegion: "L1:\nstatus = pending review\nkeep this line",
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
// TestNumberLinesBoundsWindowAllocationOnALineHeavyFile pins the bound the
// reviewer's measurement demanded: numbering a line-heavy buffer near the read
// cap must not allocate per line for every line in it.
func TestNumberLinesBoundsWindowAllocationOnALineHeavyFile(t *testing.T) {
	text := strings.Repeat("\n", 32<<20)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	NumberLines(text, nil, nil)
	runtime.ReadMemStats(&after)
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 1<<20 {
		t.Fatalf("numbering a %d-byte line-heavy buffer allocated %d bytes, want a streamed window", len(text), allocated)
	}
}

// Not parallel: the allocation measurement must exclude sibling test activity.
// TestFindFuzzyMatchBoundsAllocationOnALineHeavyFile pins the same bound on
// edit_file's fuzzy scan.
func TestFindFuzzyMatchBoundsAllocationOnALineHeavyFile(t *testing.T) {
	content := strings.Repeat("\n", 32<<20)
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
	content := strings.Repeat("\n", 32<<20)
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
	content := strings.Repeat("\n", 32<<20)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, _ = nearestFileRegion(content, "absent thing")
	runtime.ReadMemStats(&after)
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 1<<20 {
		t.Fatalf("nearest-region over a %d-byte line-heavy buffer allocated %d bytes, want a streamed scan", len(content), allocated)
	}
}

// TestEachLineYieldsSplitSegments guards the streaming primitive itself: it
// must yield exactly the segments strings.Split(text, "\n") yields, including
// the final (possibly empty) one, and stop the moment visit says so.
func TestEachLineYieldsSplitSegments(t *testing.T) {
	t.Parallel()
	for _, text := range []string{"", "a", "a\n", "\n", "a\nb", "a\nb\n", "\n\n", "a\r\nb"} {
		want := strings.Split(text, "\n")
		var got []string
		eachLine(text, func(line string) bool {
			got = append(got, line)
			return false
		})
		if !slices.Equal(got, want) {
			t.Fatalf("eachLine(%q) = %q, want %q", text, got, want)
		}
		got = got[:0]
		eachLine(text, func(line string) bool {
			got = append(got, line)
			return true
		})
		if len(got) != 1 {
			t.Fatalf("eachLine(%q) visited %d segments after stop, want 1", text, len(got))
		}
	}
}
