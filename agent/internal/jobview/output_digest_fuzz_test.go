//go:build evenerfuzz

package jobview

import (
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

// digestMarkerBudget allows room for both byte counts, the recovery hint and a newline.
const digestMarkerBudget = 512

func FuzzArShellInlineDigest(f *testing.F) {
	type seed struct {
		full           string
		total, dropped int64
	}
	seeds := []seed{
		{"", 0, 0},
		{"one line no newline", 19, 0},
		{"a\nb\nc\n", 6, 0},
		{strings.Repeat("x\n", 1000), 2000, 0},
		{strings.Repeat("y", 100000), 100000, 5000},
		// A long output with no newlines at all (partial-line trim never fires).
		{strings.Repeat("z", 4096), 4096, 0},
		{"héllo\n世界\n" + strings.Repeat("é", 5000), 999999, 12345},
	}
	for _, s := range seeds {
		f.Add(s.full, s.total, s.dropped)
	}

	f.Fuzz(func(t *testing.T, full string, total, dropped int64) {
		out := InlineDigest(full, total, dropped, 0, 0, "")

		// BOUNDED — independent of input size.
		limit := 2*shellDigestHalfBytes + digestMarkerBudget
		if len(out) > limit {
			t.Fatalf("InlineDigest exceeded bound: %d bytes > %d (input %d bytes)", len(out), limit, len(full))
		}

		// ELISION MARKER: when the digest is strictly smaller than the source, the
		// middle was dropped and must be announced.
		if len(out) < len(full) {
			checkDigestLabels(t, out, dropped)
			if !strings.Contains(out, "offset_bytes=") || !strings.Contains(out, "]…\n") {
				t.Fatalf("InlineDigest dropped bytes (%d→%d) but has no recovery marker:\n%s", len(full), len(out), out)
			}
		}

		// VALID UTF-8 preservation.
		if utf8.ValidString(full) && !utf8.ValidString(out) {
			t.Fatalf("InlineDigest produced invalid UTF-8 from valid input")
		}

		// DETERMINISM.
		if out2 := InlineDigest(full, total, dropped, 0, 0, ""); out != out2 {
			t.Fatalf("InlineDigest non-deterministic")
		}
	})
}

// FuzzArAssembleOutputDigest drives assembleOutputDigest over fuzzed head/tail
// byte slices and counters. Oracles beyond never-panic:
//
//   - STRUCTURE: the output contains the head bytes, the tail bytes, and exactly
//     one elision marker between them.
//   - NON-NEGATIVE ELISION: the marker never reports a negative byte count — the
//     elided figure is clamped at zero even when head+tail exceed total.
//   - DETERMINISM.
func FuzzArAssembleOutputDigest(f *testing.F) {
	type seed struct {
		head, tail     string
		total, dropped int64
	}
	seeds := []seed{
		{"", "", 0, 0},
		{"head\n", "tail\n", 100, 0},
		{"head no newline", "tail\n", 50, 10},
		{"h", "t", 1 << 40, 1 << 20},
		{"héad\n", "täil\n", -5, -5}, // negative counters must not panic
		{strings.Repeat("a", 600), strings.Repeat("b", 600), 2000, 500},
	}
	for _, s := range seeds {
		f.Add(s.head, s.tail, s.total, s.dropped)
	}

	f.Fuzz(func(t *testing.T, head, tail string, total, dropped int64) {
		out := assembleOutputDigest([]byte(head), []byte(tail), total, dropped, "")
		rest, ok := strings.CutPrefix(out, head)
		if !ok {
			t.Fatalf("assembleOutputDigest dropped the head bytes")
		}
		marker, ok := strings.CutSuffix(rest, tail)
		if !ok {
			t.Fatalf("assembleOutputDigest dropped the tail bytes")
		}
		if strings.Count(marker, "…[") != 1 || !strings.HasSuffix(marker, "]…\n") {
			t.Fatalf("expected one marker between head and tail, got %q", marker)
		}
		checkDigestLabels(t, marker, dropped)
		// The marker must never advertise a negative elided count. humanBytes of a
		// negative number would begin with '-'; the clamp forbids it.
		if strings.Contains(marker, "-") {
			t.Fatalf("assembleOutputDigest reported a negative byte count:\n%s", out)
		}

		if out2 := assembleOutputDigest([]byte(head), []byte(tail), total, dropped, ""); out != out2 {
			t.Fatalf("assembleOutputDigest non-deterministic")
		}
	})
}

// FuzzArHumanBytes drives humanBytes over arbitrary counts. Oracles:
//
//   - never panics (including at the int64 extremes);
//   - DETERMINISM;
//   - SUB-KIB EXACTNESS: any value below 1024 renders as "<n> B" exactly, so the
//     small-count path stays lossless.
func FuzzArHumanBytes(f *testing.F) {
	for _, n := range []int64{0, 1, 1023, 1024, 1025, 1 << 20, 1 << 40, 9223372036854775807, -1} {
		f.Add(n)
	}
	f.Fuzz(func(t *testing.T, n int64) {
		s := humanBytes(n)
		if s == "" {
			t.Fatalf("humanBytes(%d) returned empty", n)
		}
		if s2 := humanBytes(n); s != s2 {
			t.Fatalf("humanBytes non-deterministic for %d", n)
		}
		if n >= 0 && n < 1024 {
			if s != strconv.FormatInt(n, 10)+" B" {
				t.Fatalf("humanBytes(%d) = %q, want exact %q", n, s, strconv.FormatInt(n, 10)+" B")
			}
		}
	})
}
