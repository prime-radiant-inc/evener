//go:build evenerfuzz

package transcriptview

import (
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/runetrim"
)

// FuzzArTruncRunes drives runetrim.TruncRunes over fuzzed text and a bounded limit.
// Oracles: BOUNDED (≤ limit+1 runes, the +1 being the ellipsis), VALID UTF-8,
// PASSTHROUGH (inputs already within the limit are returned byte-identical), and
// DETERMINISM.
func FuzzArTruncRunes(f *testing.F) {
	seeds := []struct {
		s     string
		limit uint16
	}{
		{"", 10},
		{"short", 10},
		{"exactlyten", 10},
		{"this is a longer string than the limit", 10},
		{"héllo wörld 世界 🌍", 5},
		{strings.Repeat("é", 5000), 300},
		{"\x00\x01\x02control", 4},
	}
	for _, s := range seeds {
		f.Add(s.s, s.limit)
	}

	f.Fuzz(func(t *testing.T, s string, limit16 uint16) {
		limit := int(limit16)
		out := runetrim.TruncRunes(s, limit)

		if n := utf8.RuneCountInString(out); n > limit+1 {
			t.Fatalf("runetrim.TruncRunes exceeded limit+1: %d > %d (limit=%d)", n, limit+1, limit)
		}
		if utf8.ValidString(s) && !utf8.ValidString(out) {
			t.Fatalf("runetrim.TruncRunes emitted invalid UTF-8 from valid input")
		}
		if utf8.RuneCountInString(s) <= limit && out != s {
			t.Fatalf("runetrim.TruncRunes mangled an in-limit string: %q → %q", s, out)
		}
		if out2 := runetrim.TruncRunes(s, limit); out != out2 {
			t.Fatalf("runetrim.TruncRunes non-deterministic")
		}
	})
}

// FuzzArFirstLineClamp drives runetrim.FirstLineClamp over fuzzed multi-line text.
// Oracles: BOUNDED (≤ limit+1 runes), SINGLE LINE (no embedded newline — a
// clamped title can never span rows), NO SURROUNDING WHITESPACE (fields are
// flattened), VALID UTF-8, and DETERMINISM.
func FuzzArFirstLineClamp(f *testing.F) {
	seeds := []struct {
		s     string
		limit uint16
	}{
		{"", 20},
		{"one line", 20},
		{"   \n\n  first real line  \nsecond", 20},
		{"a very long single line that must be clamped down to size", 10},
		{"\t\t\n   spaced    out    words   \n", 100},
		{strings.Repeat("世界 ", 500), 50},
		{"line with\ttabs and    runs", 120},
	}
	for _, s := range seeds {
		f.Add(s.s, s.limit)
	}

	f.Fuzz(func(t *testing.T, s string, limit16 uint16) {
		limit := int(limit16)
		out := runetrim.FirstLineClamp(s, limit)

		if strings.ContainsAny(out, "\n\r") {
			t.Fatalf("runetrim.FirstLineClamp produced a multi-line result: %q", out)
		}
		if n := utf8.RuneCountInString(out); n > limit+1 {
			t.Fatalf("runetrim.FirstLineClamp exceeded limit+1: %d > %d", n, limit+1)
		}
		if out != strings.TrimSpace(out) {
			t.Fatalf("runetrim.FirstLineClamp left surrounding whitespace: %q", out)
		}
		if utf8.ValidString(s) && !utf8.ValidString(out) {
			t.Fatalf("runetrim.FirstLineClamp emitted invalid UTF-8 from valid input")
		}
		if out2 := runetrim.FirstLineClamp(s, limit); out != out2 {
			t.Fatalf("runetrim.FirstLineClamp non-deterministic")
		}
	})
}

// The full=true path is also driven for the never-panic floor (verbatim, no clamp).
func FuzzArTruncateBody(f *testing.F) {
	seeds := []string{
		"",
		"single line",
		"a\nb\nc\n",
		strings.Repeat("line\n", resultBodyWholeMax+50),
		strings.Repeat("x", resultLineMaxRunes+200) + "\nshort",
		"  \n\n\t\n   \n", // all-blank
		strings.Repeat("世界é🌍 ", resultLineMaxRunes) + "\n" + strings.Repeat("row\n", 40),
	}
	for _, s := range seeds {
		f.Add(s)
	}

	// Small indent (2 spaces) + ellipsis rune + a little slack.
	const perLineAllowance = 5

	f.Fuzz(func(t *testing.T, body string) {
		// full=true: never-panic floor only.
		_ = truncateBody(body, true)

		out := truncateBody(body, false)

		for _, line := range strings.Split(out, "\n") {
			if n := utf8.RuneCountInString(line); n > resultLineMaxRunes+perLineAllowance {
				t.Fatalf("truncateBody line exceeds clamp: %d runes > %d\n  line=%q", n, resultLineMaxRunes+perLineAllowance, line)
			}
		}

		if len(nonEmptyLines(body)) > resultBodyWholeMax && !strings.Contains(out, "lines elided") {
			t.Fatalf("truncateBody condensed a >%d-line body but has no elision marker:\n%s", resultBodyWholeMax, out)
		}

		if utf8.ValidString(body) && !utf8.ValidString(out) {
			t.Fatalf("truncateBody emitted invalid UTF-8 from valid input")
		}
		if out2 := truncateBody(body, false); out != out2 {
			t.Fatalf("truncateBody non-deterministic")
		}
	})
}
