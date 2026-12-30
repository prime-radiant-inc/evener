package jobview

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestShellInlineDigestWholeLines(t *testing.T) {
	t.Parallel()
	// Lines whose boundaries do not align with the per-side byte budget, so a naive
	// byte cut would leave a partial line fragment at the head's end / tail's start.
	var lines []string
	for i := range 200 {
		lines = append(lines, fmt.Sprintf("line%03d: %s", i, strings.Repeat("x", 23)))
	}
	full := strings.Join(lines, "\n") + "\n"
	orig := map[string]bool{}
	for _, l := range lines {
		orig[l] = true
	}

	d := InlineDigest(full, int64(len(full)), 0, 0, 0, "")

	// Split into the head (before the elision marker) and tail (after it). Every
	// rendered line must be a complete original line — no mid-line fragments.
	head, rest, opened := strings.Cut(d, "…[")
	_, tail, closed := strings.Cut(rest, "]…\n")
	if !opened || !closed || head == "" || tail == "" || !strings.HasPrefix(full, head) || !strings.HasSuffix(full, tail) {
		t.Fatalf("expected original lines on both sides of the digest marker:\n%s", d)
	}
	for _, section := range []string{head, tail} {
		for l := range strings.SplitSeq(strings.Trim(section, "\n"), "\n") {
			if l == "" {
				continue
			}
			if !orig[l] {
				t.Fatalf("digest contains a non-whole line fragment: %q\nfull digest:\n%s", l, d)
			}
		}
	}
}

const digestByteCount = `\b\d+(?:\.\d+)? [KMGT]?B\b`
const digestCountField = digestByteCount + `([^;\n]*);`

var digestLabels = regexp.MustCompile(`…\[` + digestCountField + `(?: ` + digestCountField + `)?`)

func checkDigestLabels(t *testing.T, digest string, dropped int64) {
	t.Helper()
	// The original output can itself contain marker-like text.
	for _, fields := range digestLabels.FindAllStringSubmatch(digest, -1) {
		omitted, lost := strings.TrimSpace(fields[1]), strings.TrimSpace(fields[2])
		if omitted != "" && omitted != lost && (lost != "") == (dropped > 0) {
			return
		}
	}
	t.Fatalf("expected distinct labels for omitted and dropped byte counts (dropped=%d):\n%s", dropped, digest)
}

func TestAssembleOutputDigest(t *testing.T) {
	t.Parallel()
	head := []byte("h1\nh2\n")
	tail := []byte("t1\nt2\n")

	// Only eviction adds a second count for bytes that cannot be recovered.
	sizes := regexp.MustCompile(digestByteCount)
	for _, tc := range []struct {
		total, dropped int64
		wantSizes      []string
	}{
		{1000, 0, []string{"988 B"}},
		{9_000_000, 1_000_000, []string{"7.6 MB", "976.6 KB"}},
	} {
		got := assembleOutputDigest(head, tail, tc.total, tc.dropped, "")
		if !strings.HasPrefix(got, string(head)+"…[") || !strings.HasSuffix(got, "]…\n"+string(tail)) {
			t.Fatalf("digest must bracket the marker with head and tail:\n%s", got)
		}
		if !strings.Contains(got, "read_transcript(transcript_ref=<ref>, offset_bytes=") {
			t.Fatalf("digest missing recovery hint:\n%s", got)
		}
		if counts := sizes.FindAllString(got, -1); !slices.Equal(counts, tc.wantSizes) {
			t.Fatalf("digest byte counts = %v, want %v:\n%s", counts, tc.wantSizes, got)
		}
		// A saved turn can recover its entire middle. Eviction must leave
		// that same first field intact and account for lost bytes separately.
		turn := assembleTranscriptTurnDigest(head, tail, tc.total-tc.dropped, 1)
		recoverable, _, ok := strings.Cut(turn, ";")
		if !ok || !strings.HasPrefix(got, recoverable+";") {
			t.Fatalf("recoverable bytes differ for the same retained output:\n%s\n%s", got, turn)
		}
		checkDigestLabels(t, got, tc.dropped)
		if strings.Contains(got, "~") {
			t.Fatalf("digest must not fabricate a line-count estimate:\n%s", got)
		}
	}
}

// The marker must name the exact omitted lifetime byte range and the
// offset_bytes continuation, not only a human-readable byte count.
func TestAssembleOutputDigestStatesOmittedByteRange(t *testing.T) {
	t.Parallel()
	got := assembleOutputDigest([]byte("aaa\n"), []byte("zzz\n"), 1000, 0, "")
	if !strings.Contains(got, "[4,996)") {
		t.Fatalf("marker must state the omitted lifetime byte range [4,996):\n%s", got)
	}
	if !strings.Contains(got, "offset_bytes=4)") {
		t.Fatalf("marker must offer the offset_bytes continuation at 4:\n%s", got)
	}

	// A retained output that starts at lifetime byte 100: the range and the
	// continuation offset move with the retention boundary.
	got = assembleOutputDigest([]byte("aaa\n"), []byte("zzz\n"), 1000, 100, "")
	if !strings.Contains(got, "[104,996)") {
		t.Fatalf("evicted marker must include the retained start in its range [104,996):\n%s", got)
	}
	if !strings.Contains(got, "offset_bytes=104)") {
		t.Fatalf("evicted marker must offer the offset_bytes continuation at 104:\n%s", got)
	}
}

// The retention boundary contributes to the advertised lifetime offsets.
func TestShellInlineDigestMarkerUsesLifetimeOffsets(t *testing.T) {
	t.Parallel()
	full := strings.Repeat("012345678\n", 400) // 4000 bytes
	got := InlineDigest(full, 5000, 1000, 0, 0, "")
	if !strings.Contains(got, "[1510,4490)") {
		t.Fatalf("digest must state the omitted lifetime range [1510,4490):\n%s", got)
	}
	if !strings.Contains(got, "offset_bytes=1510)") {
		t.Fatalf("digest must offer the offset_bytes continuation at 1510:\n%s", got)
	}
}

var lineByteCases = []struct {
	name, in    string
	n           int
	first, last string
	wantN       int
	wantMore    bool
}{
	{"two of five", "l1\nl2\nl3\nl4\nl5\n", 2, "l1\nl2\n", "l4\nl5\n", 2, true},
	{"all when n exceeds", "l1\nl2\n", 5, "l1\nl2\n", "l1\nl2\n", 2, false},
	{"no trailing newline", "l1\nl2", 1, "l1\n", "l2", 1, true},
	{"single partial line", "only", 3, "only", "only", 1, false},
	{"empty", "", 2, "", "", 0, false},
}

func TestFirstLineBytes(t *testing.T) {
	t.Parallel()
	for _, c := range lineByteCases {
		t.Run(c.name, func(t *testing.T) {
			got, n, more := firstLineBytes([]byte(c.in), c.n)
			if string(got) != c.first || n != c.wantN || more != c.wantMore {
				t.Fatalf("firstLineBytes(%q,%d) = (%q,%d,%v), want (%q,%d,%v)", c.in, c.n, got, n, more, c.first, c.wantN, c.wantMore)
			}
		})
	}
}

func TestLastLineBytes(t *testing.T) {
	t.Parallel()
	for _, c := range lineByteCases {
		t.Run(c.name, func(t *testing.T) {
			got, n, more := lastLineBytes([]byte(c.in), c.n)
			if string(got) != c.last || n != c.wantN || more != c.wantMore {
				t.Fatalf("lastLineBytes(%q,%d) = (%q,%d,%v), want (%q,%d,%v)", c.in, c.n, got, n, more, c.last, c.wantN, c.wantMore)
			}
		})
	}
}

func TestToolOutputFold_PreviewStaysWithin32KiBOnLongSingleLine(t *testing.T) {
	t.Parallel()
	const ref = "job:job_0123456789abcdef_0123456789ab"
	footer := fmt.Sprintf(`[exit 0 · output windowed · read_transcript(transcript_ref=%q)]`, ref)
	for _, raw := range []string{strings.Repeat("A", 40_000), strings.Repeat("界", 14_000)} {
		got := OneTurnPreview(raw, int64(len(raw)), 0, ref, footer)
		if len(got) > 32<<10 || !utf8.ValidString(got) || !strings.HasSuffix(got, "\n"+footer) {
			t.Fatalf("preview must fit 32 KiB with complete runes and footer, got %d bytes", len(got))
		}
		if !strings.Contains(got, fmt.Sprintf("read_transcript(transcript_ref=%q, offset_bytes=", ref)) {
			t.Fatal("preview lost the continuation for the original job")
		}
	}
}

func TestToolOutputFold_DigestWithRefPreserves500ByteFinalDiagnosticLine(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	for i := range 60 {
		fmt.Fprintf(&b, "build step %02d ok %s\n", i, strings.Repeat("p", 40))
	}
	finalDiag := "FINAL_DIAG_500: " + strings.Repeat("d", 483) + "\n"
	b.WriteString(finalDiag)
	raw := b.String()

	got := InlineDigest(raw, int64(len(raw)), 0, 0, 6_000, "job:job_0123456789abcdef_0123456789ab")
	if !strings.HasSuffix(got, finalDiag) {
		t.Fatalf("digest with transcriptRef dropped 500-byte final diagnostic line:\n%s", got)
	}
}
