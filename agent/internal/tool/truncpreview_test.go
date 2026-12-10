package tool

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/schema"
)

func TestTruncPreview_ExtractNotableMiddleLines(t *testing.T) {
	t.Parallel()

	t.Run("rescues_failure_lines_capped_at_8_lines_and_2048_bytes", func(t *testing.T) {
		t.Parallel()
		var b strings.Builder
		for i := range 20 {
			fmt.Fprintf(&b, "ok line %02d\n", i)
		}
		b.WriteString("--- FAIL: TestWidgetCrash (0.01s)\n")
		b.WriteString("panic: nil pointer dereference\n")
		b.WriteString("ERROR: database connection refused\n")
		b.WriteString("FATAL: unrecoverable state\n")
		b.WriteString("Traceback (most recent call last):\n")
		b.WriteString("ValueError: invalid payload\n")
		b.WriteString("Exception: boom\n")
		b.WriteString("FAIL: pkg/widget\n")
		b.WriteString("ERROR: ninth failure line should be capped\n")
		b.WriteString("ok final line\n")

		got := ExtractNotableMiddleLines(b.String(), 8, 2048)
		if len(got) != 8 {
			t.Fatalf("len = %d, want 8: %v", len(got), got)
		}
		joined := strings.Join(got, "\n")
		for _, want := range []string{
			"TestWidgetCrash",
			"panic: nil pointer dereference",
			"database connection refused",
			"unrecoverable state",
			"Traceback",
			"ValueError: invalid payload",
			"Exception: boom",
			"FAIL: pkg/widget",
		} {
			if !strings.Contains(joined, want) {
				t.Errorf("missing expected marker %q in %v", want, got)
			}
		}
		if strings.Contains(joined, "ninth failure line") {
			t.Errorf("exceeded maxLines=8: %v", got)
		}
		if len(joined) > 2048 {
			t.Errorf("joined bytes = %d, want <= 2048", len(joined))
		}
	})

	t.Run("excludes_visible_end_lines_before_cap_so_later_failures_rescue", func(t *testing.T) {
		t.Parallel()
		var mid []string
		var tail []string
		for i := range 9 {
			longErr := fmt.Sprintf("ERROR %d: %s", i, strings.Repeat("x", 320))
			mid = append(mid, longErr)
			tail = append(tail, longErr)
		}
		mid = append(mid, "--- FAIL: TestNinthDistinctFailure (0.01s)")
		got := ExtractNotableMiddleLines(strings.Join(mid, "\n"), 8, 2048, "", strings.Join(tail, "\n"))
		if len(got) != 1 || !strings.Contains(got[0], "TestNinthDistinctFailure") {
			t.Fatalf("got = %v, want only TestNinthDistinctFailure after excluding long visible tail lines", got)
		}
	})

	t.Run("grep_mode_ignores_failure_words_in_filename_and_keeps_full_row", func(t *testing.T) {
		t.Parallel()
		var rows []string
		for i := range 10 {
			rows = append(rows, fmt.Sprintf("logs/error.log:%d:INFO heartbeat ok", i+1))
		}
		rows = append(rows,
			"logs/error.log-11-context line ok",
			`"2026-07-01T10:30:00-error.log":12:INFO heartbeat ok`,
			`"2026-07-01T10:30:00\"-error.log"-13-context line ok`,
			"svc/handler.go:42:--- FAIL: TestActualFailure (0.02s)",
		)
		got := ExtractNotableGrepMiddleLines(strings.Join(rows, "\n"), 8, 2048)
		if len(got) != 1 || got[0] != "svc/handler.go:42:--- FAIL: TestActualFailure (0.02s)" {
			t.Fatalf("got = %v, want only full handler.go row", got)
		}

		quotedFail := `"2026-07-01T10:30:00-app.log":14:--- FAIL: TestQuotedPathFailure (0.01s)`
		gotFail := ExtractNotableGrepMiddleLines(quotedFail, 8, 2048)
		if len(gotFail) != 1 || gotFail[0] != quotedFail {
			t.Fatalf("gotFail = %v, want full quoted row %q", gotFail, quotedFail)
		}
	})

	t.Run("ignores_non_boundary_words_and_deduplicates", func(t *testing.T) {
		t.Parallel()
		omitted := strings.Join([]string{
			"--- PASS: TestErrorHandling (0.00s)",
			"ok  primeradiant.com/evener/agent 0.12s",
			"failover complete with 0 errors",
			"error_count=0",
			"ERROR: repeated timeout",
			"ERROR: repeated timeout",
			"PANIC: distinct crash",
		}, "\n")
		got := ExtractNotableMiddleLines(omitted, 8, 2048)
		if len(got) != 2 {
			t.Fatalf("got %d lines %v, want 2 deduplicated failure lines", len(got), got)
		}
		if got[0] != "ERROR: repeated timeout" || got[1] != "PANIC: distinct crash" {
			t.Fatalf("unexpected lines: %v", got)
		}
	})

	t.Run("single_50kib_line_with_multibyte_utf8_caps_at_256_runes_and_valid_utf8", func(t *testing.T) {
		t.Parallel()
		// Place multi-byte runes ("🚀" = 4 bytes, "語" = 3 bytes) across boundaries
		// and put "error" deep inside a 50 KiB single-line log.
		prefix := strings.Repeat("a語", 6000)
		middle := ` {"level":"error","msg":"🚀💥🔥 crash ` + strings.Repeat("語", 300) + `"} `
		suffix := strings.Repeat("b🚀", 6000)
		line := prefix + middle + suffix
		if len(line) < 50*1024 {
			t.Fatalf("fixture len = %d, want >= 50 KiB", len(line))
		}

		got := ExtractNotableMiddleLines(line, 8, 2048)
		if len(got) != 1 {
			t.Fatalf("got %d lines, want 1", len(got))
		}
		if !utf8.ValidString(got[0]) {
			t.Fatalf("line is not valid UTF-8: %q", got[0])
		}
		if rc := utf8.RuneCountInString(got[0]); rc > 256 {
			t.Fatalf("rune count = %d, want <= 256", rc)
		}
		if !strings.Contains(got[0], "error") {
			t.Fatalf("windowed single-line excerpt dropped the 'error' marker: %q", got[0])
		}
		if len(got[0]) > 2048 {
			t.Fatalf("byte len = %d, want <= 2048", len(got[0]))
		}
		if strings.ContainsRune(got[0], '\uFFFD') {
			t.Fatalf("windowing split a valid UTF-8 rune into U+FFFD: %q", got[0])
		}
	})

	t.Run("windowing_around_4byte_emojis_does_not_emit_replacement_char", func(t *testing.T) {
		t.Parallel()
		line := strings.Repeat("a", 300) + " error " + strings.Repeat("🚀", 180)
		got := ExtractNotableMiddleLines(line, 8, 2048)
		if len(got) != 1 {
			t.Fatalf("got %d lines, want 1", len(got))
		}
		if !utf8.ValidString(got[0]) || strings.ContainsRune(got[0], '\uFFFD') {
			t.Fatalf("windowing split trailing emoji rune: %q", got[0])
		}
	})

	t.Run("enforces_byte_budget_across_multibyte_lines", func(t *testing.T) {
		t.Parallel()
		var lines []string
		for i := range 8 {
			lines = append(lines, fmt.Sprintf("ERROR %d: %s", i, strings.Repeat("🚀", 240)))
		}
		got := ExtractNotableMiddleLines(strings.Join(lines, "\n"), 8, 2048)
		total := len(strings.Join(got, "\n"))
		if total > 2048 {
			t.Fatalf("total bytes = %d, want <= 2048", total)
		}
		for i, l := range got {
			if !utf8.ValidString(l) || utf8.RuneCountInString(l) > 256 {
				t.Fatalf("line %d invalid UTF-8 or >256 runes: valid=%v runes=%d", i, utf8.ValidString(l), utf8.RuneCountInString(l))
			}
		}
	})
}

func TestTruncPreview_SummarizeJSONShape(t *testing.T) {
	t.Parallel()

	t.Run("object_keys_and_more_count", func(t *testing.T) {
		t.Parallel()
		obj := `{"k1":1,"k2":2,"k3":3,"k4":4,"k5":5,"k6":6,"k7":7,"k8":8,"k9":9,"k10":10,"k11":11,"k12":12,"k13":13,"k14":{"nested":"x"}}`
		got := SummarizeJSONShape(obj)
		for _, want := range []string{"k1", "k12", "+2"} {
			if !strings.Contains(got, want) {
				t.Fatalf("SummarizeJSONShape(object) = %q, missing %q", got, want)
			}
		}
		if strings.Contains(got, "k13") || strings.Contains(got, "nested") {
			t.Fatalf("SummarizeJSONShape(object) leaked >12th or nested key: %q", got)
		}
	})

	t.Run("quotes_and_escapes_keys_containing_commas", func(t *testing.T) {
		t.Parallel()
		got := SummarizeJSONShape(`{"Portland, OR":1,"Seattle, WA":2}`)
		for _, want := range []string{`"Portland, OR"`, `"Seattle, WA"`} {
			if !strings.Contains(got, want) {
				t.Fatalf("SummarizeJSONShape = %q, missing quoted key %q", got, want)
			}
		}
	})

	t.Run("array_of_120_objects", func(t *testing.T) {
		t.Parallel()
		var items []string
		for i := range 120 {
			items = append(items, fmt.Sprintf(`{"id":"ISS-%d","title":"Bug","assignee":"a","body":%q}`, i+1, strings.Repeat("x", 380)))
		}
		payload := "[" + strings.Join(items, ",") + "]"
		got := SummarizeJSONShape(payload)
		for _, want := range []string{"120", "id", "title", "assignee", "body"} {
			if !strings.Contains(got, want) {
				t.Fatalf("SummarizeJSONShape(array) = %q, missing %q", got, want)
			}
		}
	})

	t.Run("rejects_invalid_truncated_non_json_and_trailing_tokens", func(t *testing.T) {
		t.Parallel()
		cases := []string{
			"",
			"   ",
			"[INFO] starting service [ok]",
			`[{"id":1},{"id":`,
			`{"a":1} {"b":2}`,
			`{"a": undefined}`,
			`"plain string"`,
			`12345`,
		}
		for _, in := range cases {
			if got := SummarizeJSONShape(in); got != "" {
				t.Errorf("SummarizeJSONShape(%q) = %q, want empty", in, got)
			}
		}
	})

	t.Run("fast_guards_over_8mib_and_20000_level_nesting", func(t *testing.T) {
		t.Parallel()
		deep := strings.Repeat("[", 20_000) + strings.Repeat("]", 20_000)
		if got := SummarizeJSONShape(deep); got != "" {
			t.Fatalf("SummarizeJSONShape(20k deep) = %q, want empty", got)
		}
		oversize := `{"a":"` + strings.Repeat("x", (8<<20)+64) + `"}`
		if got := SummarizeJSONShape(oversize); got != "" {
			t.Fatalf("SummarizeJSONShape(>8 MiB) = %q, want empty", got)
		}
	})
}

func TestTruncPreview_FormatTruncationHintsPrioritizesFailuresAndCompleteKeys(t *testing.T) {
	t.Parallel()
	var pairs []string
	for i := range 12 {
		pairs = append(pairs, fmt.Sprintf(`%q:"ok"`, fmt.Sprintf("trace_%02d_%s", i, strings.Repeat("k", 2400))))
	}
	shape := SummarizeJSONShape("{" + strings.Join(pairs, ",") + "}")
	if shape == "" {
		t.Fatal("expected non-empty JSON shape")
	}
	notable := []string{"--- FAIL: TestHiddenInJSON (0.01s)"}
	got := FormatTruncationHints(shape, notable, 8192)
	if len(got) > 8192 {
		t.Fatalf("len = %d, want <= 8192", len(got))
	}
	if !strings.Contains(got, "TestHiddenInJSON") {
		t.Fatalf("long JSON shape crowded out failure excerpt:\n%s", got)
	}
	// Kept keys must remain complete quoted literals and report omitted key count.
	if !strings.Contains(got, "trace_00_") || !strings.Contains(got, "+9 more)") {
		t.Fatalf("shape line did not preserve complete keys and +M more count:\n%s", got)
	}
	if strings.Contains(got, "trace_03_") {
		t.Fatalf("unexpected partial 4th key in bounded shape:\n%s", got)
	}

	// Even when the first key alone exceeds the remaining shape budget, failure lines survive cleanly.
	hugeFirst := SummarizeJSONShape(fmt.Sprintf(`{%q:"x","b":"y"}`, strings.Repeat("z", 5000)))
	gotHuge := FormatTruncationHints(hugeFirst, notable, 2048)
	if len(gotHuge) > 2048 || !strings.Contains(gotHuge, "TestHiddenInJSON") {
		t.Fatalf("huge single key broke budget or dropped failure line:\n%s", gotHuge)
	}
	if shapeLine, _, _ := strings.Cut(gotHuge, "\n"); strings.Contains(shapeLine, `"`) && !strings.HasSuffix(shapeLine, ")") {
		t.Fatalf("shape line left unclosed quote/paren: %q", shapeLine)
	}
}

func TestTruncPreview_OmittedSliceBoundsSafety(t *testing.T) {
	t.Parallel()
	full := "0123456789"
	cases := []struct {
		name     string
		full     string
		strategy schema.TruncationStrategy
		head     int
		tail     int
		want     string
	}{
		{"head_middle", full, schema.TruncHead, 4, 0, "456789"},
		{"head_oob", full, schema.TruncHead, 99, 0, ""},
		{"head_neg", full, schema.TruncHead, -5, 0, full},
		{"tail_prefix", full, schema.TruncTail, 0, 3, "0123456"},
		{"tail_oob", full, schema.TruncTail, 0, 99, ""},
		{"tail_neg", full, schema.TruncTail, 0, -5, full},
		{"head_tail_mid", full, schema.TruncHeadTail, 3, 2, "34567"},
		{"head_tail_overlap", full, schema.TruncHeadTail, 8, 8, ""},
		{"head_tail_neg", full, schema.TruncHeadTail, -2, -3, full},
		{"empty_full", "", schema.TruncHeadTail, 5, 5, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := OmittedSlice(tc.full, tc.strategy, tc.head, tc.tail); got != tc.want {
				t.Fatalf("OmittedSlice(%q, %q, %d, %d) = %q, want %q", tc.full, tc.strategy, tc.head, tc.tail, got, tc.want)
			}
		})
	}
}
