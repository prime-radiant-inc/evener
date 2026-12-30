package execenv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unsafe"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/searchresult"
	"primeradiant.com/evener/internal/testswap"
)

// writeGrepTruncationTree lays out three files with one match each, a fourth
// file holding three matching lines for a search of one named file, context
// windows apart, and files for the result and count caps.
func writeGrepTruncationTree(t *testing.T, root string) {
	t.Helper()
	files := map[string]string{
		"tree/a.txt":         "needle a\n",
		"tree/b.txt":         "needle b\n",
		"tree/c.txt":         "needle c\n",
		"three.txt":          "needle 1\nneedle 2\nneedle 3\n",
		"ctx/apart":          "hit 1\nx\ny\nz\nhit 2\n",
		"cap/many.txt":       strings.Repeat("match line\n", 20),
		"capneedle/many.txt": strings.Repeat("needle\n", 20),
		"capcount/a.txt":     "hit\n",
		"capcount/b.txt":     "hit\n",
		"capcount/c.txt":     "hit\n",
		"capcount/d.txt":     "hit\n",
		"capcount/e.txt":     "hit\n",
	}
	for name, content := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// checkGrepTruncation asks each output mode for three results under a cap of
// two and under a cap of three. A search the cap cut shows the first two
// results and then, after a blank line, a note saying it was cut and how to
// see the rest (#4186: a note never reads as a result); a search
// that found exactly as many results as the cap allows says nothing, so a
// model can tell a complete result from a partial one (#4169).
func checkGrepTruncation(t *testing.T, arm string, env *LocalExecutionEnvironment, root string) {
	t.Helper()
	const note = "[results truncated at 2; narrow the path or glob_filter, or raise max_results]"
	// One named file has one files_with_matches or count row, so only its
	// content can hold three results.
	for _, tc := range []struct{ path, mode string }{
		{"tree", "content"}, {"tree", "files_with_matches"}, {"tree", "count"}, {"three.txt", "content"},
	} {
		path, mode := tc.path, tc.mode
		cut, err := env.Grep(t.Context(), "needle", filepath.Join(root, path), "", false, 2, mode)
		if err != nil {
			t.Fatalf("%s: grep %s %s (cap 2): %v", arm, path, mode, err)
		}
		lines := strings.Split(cut, "\n")
		if len(lines) != 4 || lines[2] != "" || lines[3] != note {
			t.Errorf("%s: grep %s %s with three results and a cap of 2 = %q, want two results, a blank line, then %q", arm, path, mode, cut, note)
		}
		whole, err := env.Grep(t.Context(), "needle", filepath.Join(root, path), "", false, 3, mode)
		if err != nil {
			t.Fatalf("%s: grep %s %s (cap 3): %v", arm, path, mode, err)
		}
		if len(strings.Split(whole, "\n")) != 3 || strings.Contains(whole, "truncated") {
			t.Errorf("%s: grep %s %s with three results and a cap of 3 = %q, want the three results and no note", arm, path, mode, whole)
		}
	}
}

// TestGrepCapDisclosure pins the note a cut search shows and how the results
// cap counts output rows: context lines and separators included, exact-cap
// output without a note, and count rows capped with the same note, across the
// fallback, ripgrep and sandboxed arms.
func TestGrepCapDisclosure(t *testing.T) {
	type grepCapCase struct {
		name string
		run  func(t *testing.T)
	}
	root := t.TempDir()
	writeGrepTruncationTree(t, root)
	arms := grepShapeArms(t, root)
	cases := []grepCapCase{
		{
			name: "fallback and ripgrep disclose a cap cut",
			run: func(t *testing.T) {
				checkGrepTruncation(t, "fallback", arms[0].env, root)
				if len(arms) < 2 {
					t.Skip("ripgrep not installed; cannot check the rg arm")
				}
				checkGrepTruncation(t, "ripgrep", arms[1].env, root)
			},
		},
		{
			name: "sandboxed arm discloses a cap cut",
			run: func(t *testing.T) {
				env, _, worktree := sandboxedEnv(t, sandbox.ModeRestricted)
				writeGrepTruncationTree(t, worktree)
				checkGrepTruncation(t, "sandboxed", env, worktree)
			},
		},
	}
	for _, sc := range []grepShapeCase{
		{name: "the cap counts context lines and separators", path: "ctx/apart", pattern: "hit", context: 1, maxResults: 4, want: []string{
			"1:hit 1", "2-x", "--", "4-z", "", grepTruncationNote(4),
		}},
		{name: "output exactly at the cap has no note", path: "ctx/apart", pattern: "hit", context: 1, maxResults: 5, want: []string{
			"1:hit 1", "2-x", "--", "4-z", "5:hit 2",
		}},
		{name: "the result cap keeps the first five matching lines", path: "cap", pattern: "match", maxResults: 5, want: []string{
			"cap/many.txt:1:match line",
			"cap/many.txt:2:match line",
			"cap/many.txt:3:match line",
			"cap/many.txt:4:match line",
			"cap/many.txt:5:match line",
			"",
			grepTruncationNote(5),
		}},
		{name: "the fallback result cap keeps three matching lines", path: "capneedle", pattern: "needle", maxResults: 3, want: []string{
			"capneedle/many.txt:1:needle",
			"capneedle/many.txt:2:needle",
			"capneedle/many.txt:3:needle",
			"",
			grepTruncationNote(3),
		}},
		{name: "count mode reports every matching file under the cap", path: "capcount", pattern: "hit", mode: "count", want: []string{
			"capcount/a.txt:1",
			"capcount/b.txt:1",
			"capcount/c.txt:1",
			"capcount/d.txt:1",
			"capcount/e.txt:1",
		}},
		{name: "count mode caps matching rows with the truncation note", path: "capcount", pattern: "hit", mode: "count", maxResults: 3, want: []string{
			"capcount/a.txt:1",
			"capcount/b.txt:1",
			"capcount/c.txt:1",
			"",
			grepTruncationNote(3),
		}},
	} {
		cases = append(cases, grepCapCase{
			name: sc.name,
			run:  func(t *testing.T) { runGrepShapeCase(t, arms, sc) },
		})
	}
	for _, tc := range cases {
		t.Run(tc.name, tc.run)
	}
}

// stubGrepRetainedBytes shrinks the retained-output byte budget and restores
// it when the test ends, so fixture-sized result lines can cross it without
// megabytes.
func stubGrepRetainedBytes(t *testing.T, n int) {
	t.Helper()
	testswap.Swap(t, &grepRetainedBytes, n)
}

// A search's retained output is bounded by bytes, not only by maxResults:
// every emitted line can be as long as the read cap, so a hundred matching
// lines of that shape would retain gigabytes before the join doubles them
// (#4574 round 10, HIGH). The byte budget cuts the way the results cap does
// — the line that crosses it is left out with everything after it, and a
// note says so — while an ordinary search, whose output sits far below the
// budget, comes back unchanged.
func TestGrepBoundsItsRetainedOutputByBytes(t *testing.T) {
	// Not parallel: stubGrepRetainedBytes swaps the package's byte budget.
	stubGrepRetainedBytes(t, 240)
	// 58-byte fixture lines, 60-byte emitted lines once the "N:" prefix
	// counts: the budget measures what is retained, the formatted line.
	lines := make([]string, 5)
	for i := range lines {
		lines[i] = "needle" + strings.Repeat("a", 52) // 58 bytes
	}
	a, err := newGrepAccum("needle", false, 100, "content", 0)
	if err != nil {
		t.Fatal(err)
	}
	a.feed(".", []byte(strings.Join(lines, "\n")+"\n"))
	entries, notes := searchresult.Split(a.finish())
	want := make([]string, 4)
	for i, l := range lines[:4] {
		want[i] = fmt.Sprintf("%d:%s", i+1, l)
	}
	if entries != strings.Join(want, "\n") {
		t.Errorf("five 60-byte matches under a 240-byte budget = %q, want the first four lines %q: the fifth crosses the budget and must be left out", entries, strings.Join(want, "\n"))
	}
	if notes == "" {
		t.Error("byte-budget cut omitted its note: a model must not read the first lines as all the matches")
	}

	// One line longer than the whole budget leaves nothing retained, and
	// the note says why the result is empty.
	huge := "needle" + strings.Repeat("b", 300)
	a2, err := newGrepAccum("needle", false, 100, "content", 0)
	if err != nil {
		t.Fatal(err)
	}
	a2.feed(".", []byte(huge+"\n"))
	entries, notes = searchresult.Split(a2.finish())
	if entries != "" {
		t.Errorf("a 306-byte match under a 240-byte budget = %q, want no entries: a line that alone crosses the budget cannot be retained", entries)
	}
	if notes == "" {
		t.Error("a single over-budget match omitted its note: the empty result must say why")
	}
}

// The same bound holds with the real constants: a named 10 MiB file of ten
// matching 1 MiB lines retains at most the byte budget's worth, cut at the
// line that crosses it, while count mode — one small row — still reports
// every match.
func TestGrepRetainsAtMostTheByteBudgetFromALargeNamedFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	big := filepath.Join(root, "big.log")
	line := "needle" + strings.Repeat("x", 1<<20-len("needle"))
	if err := os.WriteFile(big, bytes.Repeat([]byte(line+"\n"), 10), 0o644); err != nil {
		t.Fatal(err)
	}
	env := NewLocalExecutionEnvironment(root)
	defer env.Cleanup()
	env.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }

	got, err := env.Grep(t.Context(), "needle", big, "", false, 100, "content")
	if err != nil {
		t.Fatal(err)
	}
	entries, notes := searchresult.Split(got)
	gotLines := strings.Split(entries, "\n")
	// 8 MiB admits seven whole 1 MiB lines once each "N:" prefix counts;
	// the eighth crosses it.
	if len(gotLines) != 7 || len(entries) > grepRetainedBytes+10 {
		t.Errorf("ten 1 MiB matches under the byte budget = %d lines, %d bytes, want seven lines within %d bytes", len(gotLines), len(entries), grepRetainedBytes)
	}
	if notes == "" {
		t.Error("byte-budget cut omitted its note")
	}
	got, err = env.Grep(t.Context(), "needle", big, "", false, 100, "count")
	if err != nil {
		t.Fatal(err)
	}
	entries, notes = searchresult.Split(got)
	if entries != "10" || notes != "" {
		t.Errorf("count mode under the byte budget = %q (notes %q), want the one row 10 and no note: counting retains no lines", entries, notes)
	}
}

// The streaming search's before-context ring is retention too: a context
// line longer than its share of the retained budget keeps its tail — the
// part adjacent to the match the context orients — with the cut disclosed
// in the line itself.
func TestGrepStreamTruncatesOversizedContextToItsByteShare(t *testing.T) {
	// Not parallel: stubGrepRetainedBytes swaps the package's byte budget.
	stubGrepRetainedBytes(t, 300)
	ctx1 := "filler" + strings.Repeat("a", 139) + "END1" // 150 bytes
	ctx2 := "filler" + strings.Repeat("b", 139) + "END2" // 150 bytes
	a, err := newGrepAccum("needle", false, 100, "content", 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.feedLargeFile(t.Context(), strings.NewReader(ctx1+"\n"+ctx2+"\nneedle\n")); err != nil {
		t.Fatal(err)
	}
	entries, notes := searchresult.Split(a.finish())
	gotLines := strings.Split(entries, "\n")
	if len(gotLines) != 3 || gotLines[2] != "3:needle" {
		t.Fatalf("two truncated context lines and a match = %q, want three lines ending in the match", entries)
	}
	for i, want := range []string{"END1", "END2"} {
		if !strings.HasSuffix(gotLines[i], want) {
			t.Errorf("context line %d = %q, want its tail kept: the tail is the end adjacent to the match", i+1, gotLines[i])
		}
		if len(gotLines[i]) > 102 { // "1-" prefix + the 100-byte share
			t.Errorf("context line %d is %d bytes, want at most its 100-byte share plus the line-number prefix", i+1, len(gotLines[i]))
		}
	}
	if notes != "" {
		t.Errorf("context truncation raised a result note %q, want none: the whole output fits the budget", notes)
	}
}

// ctxOmissionPattern captures the count a context-truncation marker reports.
var ctxOmissionPattern = regexp.MustCompile(`^\[\.\.\. (\d+) bytes omitted \.\.\.\]`)

// TestTruncateContextLineReportsTheBytesItRemoves pins the omission count to
// the bytes the marker actually replaced. The marker's own length depends on
// the digit width of the count it reports, so a count computed from a
// one-digit placeholder while the tail is sliced with the final marker's
// length removes one more byte than it admits: a 150-byte line trimmed to 100
// reported 75 omitted but dropped 76.
func TestTruncateContextLineReportsTheBytesItRemoves(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ n, keep int }{
		{150, 100},
		{128, 64},
		{1000, 100},
		{1500, 200},
		{20000, 32},
		{1000, 20}, // no room for any tail: the marker alone, disclosing all of it
	} {
		text := strings.Repeat("x", tc.n)
		out := truncateContextLine([]byte(text), tc.keep)
		m := ctxOmissionPattern.FindStringSubmatch(out)
		if m == nil {
			t.Fatalf("truncateContextLine(%d-byte line, keep %d) = %q, want an omission marker", tc.n, tc.keep, out)
		}
		reported, err := strconv.Atoi(m[1])
		if err != nil {
			t.Fatalf("truncateContextLine(%d-byte line, keep %d): unparsable count %q", tc.n, tc.keep, m[1])
		}
		removed := tc.n - (len(out) - len(m[0]))
		if reported != removed {
			t.Fatalf("truncateContextLine(%d-byte line, keep %d) reports %d bytes omitted but removes %d (%q)", tc.n, tc.keep, reported, removed, out)
		}
	}
}

// TestGrepWholeFileFeedEmitsBeforeContextWhole pins the in-memory scan's
// before-context against the streaming bound: a file read whole holds its
// lines as views of the caller's buffer, so a long context line is emitted in
// full, bounded only by the retained-output budget the emitted row already
// answers to. The per-line clipping is the streaming windows' own necessity —
// their buffer scrolls, so the context ring there must own, and bound, what
// it holds.
func TestGrepWholeFileFeedEmitsBeforeContextWhole(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 1<<20) // past the per-line share context_lines=10 allots, well under the retained cap
	a, err := newGrepAccum("needle", false, 100, "content", 10)
	if err != nil {
		t.Fatalf("newGrepAccum: %v", err)
	}
	if a.feed("log.jsonl", []byte(long+"\nneedle\n")) {
		t.Fatal("a two-line file stopped the walk")
	}
	out := a.finish()
	if !strings.Contains(out, "-1-"+long) {
		t.Fatalf("the whole-file scan clipped its before-context line: %d-byte output", len(out))
	}
	if strings.Contains(out, "bytes omitted") {
		t.Fatalf("the whole-file scan disclosed a context clip that never happened: %q", out[:min(len(out), 120)])
	}

	// The streaming windows are the other policy, and must stay so: their
	// views die with the window that holds them, so the context ring owns a
	// copy clipped to its share — the clip the marker discloses.
	path := filepath.Join(t.TempDir(), "corpus.txt")
	if err := os.WriteFile(path, []byte(long+"\nneedle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	streamed, err := newGrepAccum("needle", false, 100, "content", 10)
	if err != nil {
		t.Fatalf("newGrepAccum: %v", err)
	}
	if _, err := streamed.feedLargeFile(t.Context(), f); err != nil {
		t.Fatalf("feedLargeFile: %v", err)
	}
	streamedOut := streamed.finish()
	if !strings.Contains(streamedOut, "needle") {
		t.Fatalf("the streaming scan lost the match: %q", streamedOut[:min(len(streamedOut), 120)])
	}
	if !strings.Contains(streamedOut, "bytes omitted") {
		t.Fatalf("the streaming scan stopped clipping its held before-context: %d-byte output", len(streamedOut))
	}
}

// floodFixture writes an executable that emits record bytes from a file whose
// size exceeds the 8 MiB capture cap, standing in for a ripgrep search whose
// stdout is a real record stream too large to hold.
func floodFixture(t *testing.T, dir, name string, record []byte, minBytes int) (
	string, string,
) {
	t.Helper()
	rec := filepath.Join(dir, name+".records")
	var buf bytes.Buffer
	for buf.Len() < minBytes {
		buf.Write(record)
	}
	if err := os.WriteFile(rec, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nexec cat " + shellQuotePath(rec) + "\n"
	exe := filepath.Join(dir, name)
	writeExecFixture(t, exe, script)
	return exe, rec
}

// shellQuotePath single-quotes a fixture path for the sh fixture scripts; the
// paths the tests mint carry no quotes, so the simple wrap is exact.
func shellQuotePath(p string) string { return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'" }

// TestGrepArmsDiscloseByteTruncationTheSameWay runs the same fixture through
// both grep arms and requires the same byte-truncation DISCLOSURE: the same note
// after the blank-line separator. The result SETS differ by design — on an
// overflow the rg arm parses ripgrep's own retained records so it keeps
// ripgrep's exclusion rules, while the native arm walks with its own (#4621 M2)
// — so equality of entries is deliberately not required. Before the round-1 fix
// the rg arm emitted no note at all while the native arm did.
func TestGrepArmsDiscloseByteTruncationTheSameWay(t *testing.T) {
	// Not parallel: shrinks the package-wide grepRetainedBytes budget.
	root := t.TempDir()
	const files = 6
	// Each matching line is long, so a handful of retained lines already cross
	// the shrunken byte budget.
	line := strings.Repeat("n", 200) + "NEEDLE"
	for i := 1; i <= files; i++ {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("f%02d.txt", i)), []byte(line+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	origRetained := grepRetainedBytes
	grepRetainedBytes = 512
	t.Cleanup(func() { grepRetainedBytes = origRetained })

	// Native arm: ripgrep unavailable, so the walk itself applies the budget.
	nativeEnv := NewLocalExecutionEnvironment(root)
	defer nativeEnv.Cleanup()
	nativeEnv.lookPath = func(string) (string, error) { return "", errors.New("rg unavailable") }
	nativeOut, err := nativeEnv.Grep(context.Background(), "NEEDLE", root, "", false, 1_000_000, "content")
	if err != nil {
		t.Fatalf("native arm: %v", err)
	}
	if !strings.Contains(nativeOut, "retained-output cap") {
		t.Fatalf("native arm did not disclose the byte truncation: %q", nativeOut)
	}

	// rg arm: a fake rg whose stdout is a valid record stream well past the cap.
	record := []byte(filepath.Join(root, "flood", "f.txt") + "\x001:NEEDLE\n")
	rg, _ := floodFixture(t, t.TempDir(), "rg", record, 9<<20)
	rgEnv := NewLocalExecutionEnvironment(root)
	defer rgEnv.Cleanup()
	rgEnv.lookPath = func(name string) (string, error) {
		if name != "rg" {
			return "", fmt.Errorf("unexpected lookup %q", name)
		}
		return rg, nil
	}
	rgOut, err := rgEnv.Grep(context.Background(), "NEEDLE", root, "", false, 1_000_000, "content")
	if err != nil {
		t.Fatalf("rg arm: %v", err)
	}
	_, nativeNotes := searchresult.Split(nativeOut)
	_, rgNotes := searchresult.Split(rgOut)
	if nativeNotes == "" {
		t.Fatalf("native arm carried no disclosure note: %q", nativeOut)
	}
	// The rg arm's note block opens with the same byte-truncation note and then
	// shows the stream's last records (rgCapture's tail), which the native arm's
	// line-by-line retention has no counterpart for.
	if !strings.HasPrefix(rgNotes, nativeNotes) {
		t.Fatalf("grep arms disclosed byte truncation differently:\n rg notes     = %q\n native notes = %q", rgNotes, nativeNotes)
	}
}

func TestGrepAccum_ClonesRowTextAwayFromFileBuffer(t *testing.T) {
	t.Parallel()

	// A retained row whose string data still lies inside the string it was cut
	// from would pin that whole string in memory.
	backing := strings.Repeat("y", 256<<10) + "\nshort_marker_hit\n" + strings.Repeat("z", 256<<10)
	bStart := uintptr(unsafe.Pointer(unsafe.StringData(backing)))
	bEnd := bStart + uintptr(len(backing))
	idx := strings.Index(backing, "short_marker_hit")
	sub := backing[idx : idx+len("short_marker_hit")]

	a, err := newGrepAccum("short_marker_hit", false, 10, "content", 0)
	if err != nil {
		t.Fatalf("newGrepAccum: %v", err)
	}
	a.emitLine("big.log", "big.log", false, 1, ":", sub)
	if len(a.rows) != 1 {
		t.Fatalf("rows = %+v, want 1 row", a.rows)
	}
	rowPtr := uintptr(unsafe.Pointer(unsafe.StringData(a.rows[0].Text)))
	if rowPtr >= bStart && rowPtr < bEnd {
		t.Fatalf("row.Text aliases large backing string (ptr=0x%x in [0x%x, 0x%x))", rowPtr, bStart, bEnd)
	}
}

func TestGrepStream_ClippedContextLineSetsResultTruncatedOnlyWhenEmitted(t *testing.T) {
	t.Parallel()

	// Share one context width across both cases so the 1 MiB line is guaranteed
	// to exceed grepRetainedBytes/(ctxWidth+1) (~762 KiB) and get clipped in both.
	const ctxWidth = 10
	longLine := strings.Repeat("a", 1<<20)
	if len(longLine) <= grepRetainedBytes/(ctxWidth+1) {
		t.Fatalf("test setup: longLine len %d must exceed context share %d", len(longLine), grepRetainedBytes/(ctxWidth+1))
	}

	// 1. Clipped line immediately precedes the match -> emitted -> resultTruncated() must be true.
	aEmitted, err := newGrepAccum("ERROR_MARKER", false, 100, "content", ctxWidth)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := aEmitted.feedLargeFile(t.Context(), strings.NewReader(longLine+"\nERROR_MARKER\n")); err != nil {
		t.Fatal(err)
	}
	if !aEmitted.resultTruncated() {
		t.Fatal("expected resultTruncated()=true when a clipped before-context line is emitted")
	}

	// 2. Clipped line is pushed out of the 10-line ring before the match -> NOT emitted -> resultTruncated() stays false.
	aEvicted, err := newGrepAccum("ERROR_MARKER", false, 100, "content", ctxWidth)
	if err != nil {
		t.Fatal(err)
	}
	body := longLine + "\n" + strings.Repeat("filler\n", ctxWidth+2) + "ERROR_MARKER\n"
	if _, err := aEvicted.feedLargeFile(t.Context(), strings.NewReader(body)); err != nil {
		t.Fatal(err)
	}
	if aEvicted.resultTruncated() {
		t.Fatal("expected resultTruncated()=false when clipped line was evicted before the match")
	}
}
