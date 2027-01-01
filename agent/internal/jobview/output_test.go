package jobview

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/identifier"
)

func writeOutputFixture(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "out.log")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write output fixture: %v", err)
	}
	return path
}

func TestReadClosedJobOutputChecksTheRecordTotal(t *testing.T) {
	t.Parallel()
	const content = "hello world\n"
	path := writeOutputFixture(t, content)
	rec := &jobstore.JobRecord{Status: jobstore.StatusCompleted, OutputBytes: 999}
	got, err := ReadClosedOutput(path, rec, 1024, false)
	if err == nil || len(got.Content) != 0 || got.TotalBytes != 0 || got.Truncated {
		t.Fatalf("mismatched OutputBytes: got %+v, %v, want an error without output", got, err)
	}
	rec.OutputBytes = int64(len(content))
	if got, err := ReadClosedOutput(path, rec, 1024, false); err != nil || got.TotalBytes != rec.OutputBytes {
		t.Fatalf("matching record: total %d, %v", got.TotalBytes, err)
	}
	running := &jobstore.JobRecord{Status: jobstore.StatusRunning, OutputBytes: 999}
	if _, err := ReadClosedOutput(path, running, 1024, false); err != nil {
		t.Fatalf("non-terminal record should skip the total check: %v", err)
	}
}

func TestCovReadClosedJobOutput(t *testing.T) {
	t.Parallel()
	const content = "line1\nline2\nline3\n"
	path := writeOutputFixture(t, content)
	if _, err := ReadClosedOutput(path, nil, -1, false); !errors.Is(err, jobstore.ErrInvalidLimit) {
		t.Fatalf("negative limit: %v, want ErrInvalidLimit", err)
	}
	if _, err := ReadClosedOutput(filepath.Join(filepath.Dir(path), "missing.log"), nil, 100, false); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file: %v, want ErrNotExist", err)
	}
	rec := &jobstore.JobRecord{Status: jobstore.StatusCompleted, OutputBytes: 99}
	if _, err := ReadClosedOutput(path, rec, 100, false); err == nil {
		t.Fatal("a total that disagrees with the record should be refused")
	}
	got, err := ReadClosedOutput(path, nil, 100, false)
	if err != nil || string(got.Content) != content || got.TotalBytes != int64(len(content)) || got.Truncated {
		t.Fatalf("whole read = %+v, %v; want the complete content", got, err)
	}
}

// A closed file can hold bytes older than the retention cap. The reader starts
// at the first visible lifetime offset even before compaction.
func TestClosedOutputFileReadersStartAtTheVisibleStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	out, err := jobstore.OpenOutput(path, int64(len("new-1\nnew-2\n")))
	if err != nil {
		t.Fatal(err)
	}
	for _, chunk := range []string{"old-a\nold-b\n", "new-1\nnew-2\n"} {
		if _, err := out.Append([]byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	total := int64(len("old-a\nold-b\nnew-1\nnew-2\n"))
	tail, err := ReadClosedOutput(path, nil, 1024, false)
	if err != nil || string(tail.Content) != "new-1\nnew-2\n" || tail.TotalBytes != total || !tail.Truncated {
		t.Fatalf("tail = %+v, %v; want the visible bytes, truncated", tail, err)
	}
	head, err := ReadClosedOutput(path, nil, 6, true)
	if err != nil || string(head.Content) != "new-1\n" || !head.Truncated {
		t.Fatalf("head = %+v, %v; want the first visible line, truncated", head, err)
	}
}

// Only a window's own cut can trim bytes. The page offset must count the
// returned tail, even when alignment made it shorter than the requested size.
func checkEdgeWindow(t *testing.T, content string, maxBytes int, fromHead bool, want string) []byte {
	t.Helper()
	got, err := ReadClosedOutput(writeOutputFixture(t, content), nil, maxBytes, fromHead)
	if err != nil {
		t.Fatal(err)
	}
	if string(got.Content) != want || got.TotalBytes != int64(len(content)) || got.Truncated != (len(content) > maxBytes) {
		t.Fatalf("window = (%x, %d, %v), want (%x, %d, %v)", got.Content, got.TotalBytes, got.Truncated, want, len(content), len(content) > maxBytes)
	}
	if !fromHead {
		page, found, err := OutputPageResult(jobstore.OutputWindowSnapshot{
			Content: got.Content, Start: got.TotalBytes - int64(len(got.Content)), End: got.TotalBytes, TotalBytes: got.TotalBytes,
		}, true, nil)
		if err != nil || !found || page.OffsetBytes != int64(len(content)-len(want)) || page.TotalBytes-page.OffsetBytes != int64(len(got.Content)) {
			t.Fatalf("tail projection = %+v, found=%v err=%v, want offset %d describing %d bytes", page, found, err, len(content)-len(want), len(want))
		}
	}
	return got.Content
}

func TestReadClosedJobOutputHeadAlignsMidRuneWindowEnd(t *testing.T) {
	t.Parallel()
	out := checkEdgeWindow(t, "😀😀", 6, true, "😀")
	if !utf8.Valid(out) {
		t.Fatalf("head is not valid UTF-8: %x", out)
	}
}

func TestReadClosedJobOutputTailAlignsMidRuneWindowStart(t *testing.T) {
	t.Parallel()
	out := checkEdgeWindow(t, "😀😀", 6, false, "😀")
	if !utf8.Valid(out) {
		t.Fatalf("tail is not valid UTF-8: %x", out)
	}
	if r, _ := utf8.DecodeRune(out); r == utf8.RuneError {
		t.Fatalf("tail starts with a replacement character: %x", out)
	}
}

func TestReadClosedJobOutputHeadWindowEdges(t *testing.T) {
	t.Parallel()
	checkEdgeWindow(t, "😀😀", 4, true, "😀")
	checkEdgeWindow(t, "😀", 2, true, "")
	checkASCIIWindows(t, true)
}

func TestReadClosedJobOutputTailWindowOnRuneBoundaryUnchanged(t *testing.T) {
	t.Parallel()
	checkEdgeWindow(t, "😀😀", 4, false, "😀")
}

func TestReadClosedJobOutputTailWindowNarrowerThanRuneIsEmpty(t *testing.T) {
	t.Parallel()
	checkEdgeWindow(t, "😀", 2, false, "")
}

func TestReadClosedJobOutputTailASCIIWindowsByteIdentical(t *testing.T) {
	t.Parallel()
	checkASCIIWindows(t, false)
}

func checkASCIIWindows(t *testing.T, fromHead bool) {
	t.Helper()
	const content = "abcdefghij"
	path := writeOutputFixture(t, content)
	for n := 0; n <= len(content)+2; n++ {
		size := min(n, len(content))
		want := content[len(content)-size:]
		if fromHead {
			want = content[:size]
		}
		got, err := ReadClosedOutput(path, nil, n, fromHead)
		if err != nil || string(got.Content) != want {
			t.Fatalf("window(%d) = %q, %v, want %q", n, got.Content, err, want)
		}
	}
}

func TestReadClosedJobOutputHeadKeepsWholeFileIntact(t *testing.T) {
	t.Parallel()
	content := string([]byte{'a', 'b', 0xF0, 0x9F})
	checkEdgeWindow(t, content, 10, true, content)
}

// Binary output is legal here, and alignment must not censor it. It skips
// CONTINUATION bytes at the window start and nothing else: a window opening on a
// byte that is invalid UTF-8 but not a continuation byte passes through whole, a
// whole retained file that happens to start with continuation bytes is never
// cut (we did not make that cut), and a run of continuation bytes longer than
// any rune could leave loses only the three a 4-byte rune could account for.
func TestReadClosedJobOutputTailKeepsInvalidUTF8(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		content []byte
		bytes   int
		want    []byte
	}{
		{
			name:    "invalid lead byte at the cut",
			content: []byte{'a', 'b', 0xFF, 0xFE, 'c'},
			bytes:   3,
			want:    []byte{0xFF, 0xFE, 'c'},
		},
		{
			name:    "whole file fits, continuation bytes first",
			content: []byte{0x80, 0x81, 0x82, 0x83},
			bytes:   10,
			want:    []byte{0x80, 0x81, 0x82, 0x83},
		},
		{
			name:    "continuation run longer than a rune keeps the rest",
			content: []byte{0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80},
			bytes:   6,
			want:    []byte{0x80, 0x80, 0x80},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			checkEdgeWindow(t, string(tc.content), tc.bytes, false, string(tc.want))
		})
	}
}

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

const outputTestProject = "current-0000000001"

func TestOpenJobOutputFileRefusesNonRegularLeaf(t *testing.T) {
	for _, replacement := range []string{"symlink", "fifo"} {
		t.Run(replacement, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "output.log")
			switch replacement {
			case "symlink":
				target := filepath.Join(dir, "target.log")
				if err := os.WriteFile(target, []byte("must not read\n"), 0o600); err != nil {
					t.Fatalf("write symlink target: %v", err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			case "fifo":
				if _, err := exec.LookPath("mkfifo"); err != nil {
					t.Skip("mkfifo unavailable")
				}
				if out, err := exec.Command("mkfifo", path).CombinedOutput(); err != nil {
					t.Skipf("mkfifo unavailable: %v (%s)", err, out)
				}
			}

			type result struct {
				f   *os.File
				err error
			}
			done := make(chan result, 1)
			go func() {
				f, err := openJobOutputFile(path)
				done <- result{f: f, err: err}
			}()
			select {
			case got := <-done:
				if got.err == nil {
					if got.f != nil {
						_ = got.f.Close()
					}
					t.Fatal("openJobOutputFile accepted a non-regular leaf")
				}
			case <-time.After(3 * time.Second):
				if replacement == "fifo" {
					unblock, err := os.OpenFile(path, os.O_RDWR, 0)
					if err == nil {
						_ = unblock.Close()
					}
				}
				t.Fatal("openJobOutputFile blocked on a FIFO")
			}
		})
	}
}

func checkSymlinkedOutputDir(t *testing.T, link, target, relativeOutput string) {
	t.Helper()
	attackerPath := filepath.Join(target, relativeOutput)
	if err := os.MkdirAll(filepath.Dir(attackerPath), 0o700); err != nil {
		t.Fatalf("create attacker tree: %v", err)
	}
	if err := os.WriteFile(attackerPath, []byte("must not read\n"), 0o600); err != nil {
		t.Fatalf("write attacker output: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	path := filepath.Join(link, relativeOutput)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("output must be reachable through the symlink: %v", err)
	}
	f, err := openJobOutputFile(path)
	if f != nil {
		_ = f.Close()
	}
	if err == nil || f != nil {
		t.Fatalf("openJobOutputFile(%q) = %v, %v, want symlink refusal", path, f, err)
	}
}

func TestOpenJobOutputFileRefusesSymlinkedIntermediateDir(t *testing.T) {
	sessions := filepath.Join(t.TempDir(), "evener", "projects", "deadbeef", "sessions")
	checkSymlinkedOutputDir(t, sessions, filepath.Join(t.TempDir(), "sessions"), filepath.Join("owner", "jobs", "output.log"))
}

func TestOpenJobOutputFileOpensLegacyNamedBucket(t *testing.T) {
	stateHome := t.TempDir()
	path := filepath.Join(stateHome, "evener", "projects", "deadbeef", "sessions", "owner", "jobs", "output.log")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("create legacy bucket tree: %v", err)
	}
	if err := os.WriteFile(path, []byte("legacy bucket output\n"), 0o600); err != nil {
		t.Fatalf("write output: %v", err)
	}

	f, err := openJobOutputFile(path)
	if err != nil {
		t.Fatalf("openJobOutputFile: %v", err)
	}
	defer func() { _ = f.Close() }()
	got, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	if string(got) != "legacy bucket output\n" {
		t.Fatalf("content = %q, want legacy bucket output", got)
	}
}

func TestOpenJobOutputFileRefusesRegularReplacementDuringOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output.log")
	if err := os.WriteFile(path, []byte("original\n"), 0o600); err != nil {
		t.Fatalf("write original: %v", err)
	}

	originalLstat := lstatJobOutputFile
	t.Cleanup(func() { lstatJobOutputFile = originalLstat })
	lstatJobOutputFile = func(name string) (os.FileInfo, error) {
		info, err := originalLstat(name)
		if err != nil || name != path {
			return info, err
		}
		replacement := path + ".replacement"
		if err := os.WriteFile(replacement, []byte("replacement\n"), 0o600); err != nil {
			return nil, err
		}
		if err := os.Rename(replacement, path); err != nil {
			return nil, err
		}
		return info, nil
	}

	f, err := openJobOutputFile(path)
	if f != nil {
		_ = f.Close()
	}
	if err == nil {
		t.Fatal("openJobOutputFile accepted a regular replacement between Lstat and open")
	}
}

func TestReadLocalJobOutputSnapshotsRetryWithFreshDescriptor(t *testing.T) {
	for _, api := range []string{"snapshot", "window"} {
		t.Run(api, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "output.log")
			output, err := jobstore.CreateOutputNoSync(path, 4)
			if err != nil {
				t.Fatalf("create output: %v", err)
			}
			t.Cleanup(func() { _ = output.Close() })
			if _, err := output.Append([]byte("AAAA")); err != nil {
				t.Fatalf("append original: %v", err)
			}
			stale, err := os.Open(path)
			if err != nil {
				t.Fatalf("open pre-prune output: %v", err)
			}
			// Five bytes take the file past twice the cap, so this append
			// compacts and replaces the file the stale descriptor holds.
			if _, err := output.Append([]byte("BBBBB")); err != nil {
				_ = stale.Close()
				t.Fatalf("append replacement: %v", err)
			}

			originalOpen := openJobOutputFile
			t.Cleanup(func() { openJobOutputFile = originalOpen })
			opens := 0
			openJobOutputFile = func(name string) (*os.File, error) {
				opens++
				if opens == 1 {
					return stale, nil
				}
				return originalOpen(name)
			}

			var content []byte
			switch api {
			case "snapshot":
				got, err := ReadClosedOutput(path, nil, 4, false)
				if err != nil {
					t.Fatalf("readLocalJobOutputSnapshot: %v", err)
				}
				content = got.Content
			case "window":
				got, err := ReadOutputWindow(path, output.RetainedStart(), 4)
				if err != nil {
					t.Fatalf("readLocalJobOutputWindowSnapshot: %v", err)
				}
				content = got.Content
			}
			if opens != 2 || string(content) != "BBBB" {
				t.Fatalf("opens=%d content=%q, want two opens and post-prune bytes", opens, content)
			}
		})
	}
}

// TestJobOutputOpenRootAnchorsAtProjects pins the descriptor-walk root for a
// job output path in the evener projects layout. The walk must be bounded to
// the projects directory that contains the path's bucket, not re-rooted at the
// state home: the state home's evener/ and evener/projects/ prefixes and the
// bucket are already validated by the locate step (validateLayoutPrefix), so
// rooting the walk above projects/ only walks ancestors the read does not need.
func TestJobOutputOpenRootAnchorsAtProjects(t *testing.T) {
	t.Parallel()
	stateHome := t.TempDir()
	bucket := filepath.Join(stateHome, "evener", "projects", outputTestProject)
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	projectsDir := filepath.Join(stateHome, "evener", "projects")

	outputPath := filepath.Join(bucket, "sessions", owner, "jobs", jobID+".log")
	if got := jobOutputOpenRoot(outputPath); got != projectsDir {
		t.Fatalf("jobOutputOpenRoot = %q, want projects dir %q", got, projectsDir)
	}

	// A legacy-named bucket (not a valid project id) is anchored the same way,
	// never a deeper ancestor below projects/.
	legacyBucket := filepath.Join(stateHome, "evener", "projects", "deadbeef")
	legacyOutput := filepath.Join(legacyBucket, "sessions", owner, "jobs", jobID+".log")
	if got := jobOutputOpenRoot(legacyOutput); got != projectsDir {
		t.Fatalf("legacy jobOutputOpenRoot = %q, want projects dir %q", got, projectsDir)
	}

	// A path outside the layout has no walk root; the open falls back to the
	// no-follow leaf form.
	if got := jobOutputOpenRoot(filepath.Join(t.TempDir(), "output.log")); got != "" {
		t.Fatalf("non-layout jobOutputOpenRoot = %q, want empty", got)
	}
}

// TestOpenJobOutputFileRefusesSymlinkedProjectsRoot proves the projects-dir
// anchor is no-followed: a projects directory swapped for a symlink after the
// locate is refused at the root open (O_NOFOLLOW), not followed. Without the
// no-follow root open this path would resolve through the symlink and read the
// attacker tree's output.
func TestOpenJobOutputFileRefusesSymlinkedProjectsRoot(t *testing.T) {
	t.Parallel()
	projects := filepath.Join(t.TempDir(), "evener", "projects")
	checkSymlinkedOutputDir(t, projects, filepath.Join(t.TempDir(), "projects"), filepath.Join(outputTestProject, "sessions", "owner", "jobs", "output.log"))
}

// TestClampJobTailBytes covers all three branches of ClampPageBytes
func TestClampJobTailBytes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		in   int64
		want int
	}{
		{"zero", 0, jobOutputPageDefaultBytes},
		{"negative", -1, jobOutputPageDefaultBytes},
		{"max exceeded", jobOutputPageMaxBytes + 100, jobOutputPageMaxBytes},
		{"exact max", jobOutputPageMaxBytes, jobOutputPageMaxBytes},
		{"normal", 1024, 1024},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClampPageBytes(tc.in); got != tc.want {
				t.Fatalf("ClampPageBytes(%d) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}
}

// TestJobOutputPageFromWindow keeps selected offsets distinct from storage bounds.
func TestJobOutputPageFromWindow(t *testing.T) {
	t.Parallel()
	w := jobstore.OutputWindowSnapshot{
		Content: []byte("hello"), Start: 0, End: 5, TotalBytes: 5, RetainedStart: 0,
	}
	got, found, err := OutputPageResult(w, true, nil)
	if err != nil || !found || got.Data != "hello" || got.TotalBytes != 5 || got.OffsetBytes != 0 || got.BytesReturned != 5 || got.Encoding != "utf8" {
		t.Fatalf("got = %+v", got)
	}

	w.Start, w.End, w.TotalBytes = 3, 8, 8
	w.RetainedStart = 1
	got, found, err = OutputPageResult(w, true, nil)
	if err != nil || !found || got.OffsetBytes != 3 || got.BytesReturned != 5 || got.RetainedStartBytes != 1 || got.OffsetBytes <= got.RetainedStartBytes {
		t.Fatalf("earlier retained output bounds = %+v, found=%v err=%v", got, found, err)
	}
}
