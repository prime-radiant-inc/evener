package execenv

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/searchresult"
	"primeradiant.com/evener/fuzz/oracle"
)

// egrep_file is one file the reference scan knows about: its path relative to
// the search root, its raw bytes, and whether it is dot-prefixed. The
// reference enumerates these directly (rather than re-walking the tree) so it
// is an INDEPENDENT oracle for grepNative's walk — if grepNative wrongly
// surfaced a hidden file no glob selected, a skipped binary, or a
// glob-filtered file, its output would carry a line the reference never
// produced and the equality check would fire.
type egrep_file struct {
	rel     string
	content []byte
	hidden  bool
}

// egrep_scan re-derives grepNative's per-line matching from first principles for
// the three output modes, over the fixed set of participating files in the
// fixed walk order (root files lexically, then the visible subdir). It mirrors
// exactly the production predicates — the #6201 override (a hidden file joins
// only when the glob filter selects it; without a filter it is excluded),
// binary (NUL) skip, glob match on the base name with
// filepath.Match's error swallowed to "no match", raw split on '\n' with no CRLF
// normalization, regex per line — but shares no code with grepNative.
//
// It returns the ordered content-mode matches ("rel:lineno:line"), the per-file
// match counts, and the ordered list of files that had at least one match. The
// caller applies the maxResults cap to these, matching grepNative's cross-file
// running cap.
func egrep_scan(files []egrep_file, re *regexp.Regexp, globFilter string) (content []string, counts map[string]int, withMatches []string) {
	counts = map[string]int{}
	for _, f := range files {
		if f.hidden && globFilter == "" {
			continue // the #6201 default: a hidden file is excluded without an explicit filter
		}
		if bytes.IndexByte(f.content, 0) >= 0 {
			continue // binary skip
		}
		if globFilter != "" {
			matched, _ := filepath.Match(globFilter, filepath.Base(f.rel))
			if !matched {
				continue
			}
		}
		fileHad := false
		// Lines as rg counts them: a final newline ends the last line rather
		// than starting an empty one, and an empty file has no lines.
		lines := strings.Split(string(f.content), "\n")
		if len(f.content) == 0 || bytes.HasSuffix(f.content, []byte("\n")) {
			lines = lines[:len(lines)-1]
		}
		for i, line := range lines {
			if re.MatchString(line) {
				content = append(content, fmt.Sprintf("%s:%d:%s", f.rel, i+1, line))
				counts[f.rel]++
				fileHad = true
			}
		}
		if fileHad {
			withMatches = append(withMatches, f.rel)
		}
	}
	return content, counts, withMatches
}

// egrep_countOutput renders the reference count-mode output the way grepNative
// does: "rel:count" for every file with a nonzero count, in walk order, which
// for this fixture's names (no file shares a directory's name) is lexical.
func egrep_countOutput(counts map[string]int) string {
	var out []string
	for file, n := range counts {
		out = append(out, fmt.Sprintf("%s:%d", file, n))
	}
	slices.Sort(out)
	return strings.Join(out, "\n")
}

// egrep_effMax mirrors grepNative's maxResults defaulting: any value <= 0
// becomes 100.
func egrep_effMax(maxResults int) int {
	if maxResults <= 0 {
		return DefaultGrepMaxResults
	}
	return maxResults
}

// FuzzEgrepGrepNative drives grepNative — the native (ripgrep-absent) text
// search in agent/execenv/local_search.go — over a fuzzed tree of files, a fuzzed
// regex, and the full option space (case-insensitivity, glob filter, output
// mode, maxResults cap). grepNative reads the REAL OS filesystem directly (it
// does not route through the afero SetFs seam), so the tree is materialized
// under a t.TempDir; nothing escapes the sandbox and no subprocess is spawned
// (rg is bypassed by calling grepNative directly).
//
// The tree fixes a layout that exercises every walk branch: two root files with
// distinct extensions (glob + multi-file ordering), a visible subdir file
// (recursion + relPath joining), a hidden file (excluded by default, surfaced
// when the glob filter selects it — the #6201 override), and a hidden dir
// (always skipped). Contents A/B/C are fuzzed; the hidden entries are constant.
//
// Oracles:
//   - NEVER PANIC (any panic fails the test).
//   - REGEX-ERROR PARITY: grepNative errors iff the (flag-prefixed) pattern
//     fails to compile; on error it yields no output.
//   - REFERENCE EQUALITY (content mode, cap lifted): the output equals, byte for
//     byte and in order, an independent line scan of the participating,
//     non-binary, glob-passing files — proving matches are real regex hits AT
//     their claimed file:line, that none are missing, and that the hidden file
//     joins exactly when the glob selects it while binary/filtered files stay
//     excluded.
//   - CAP CONSISTENCY: with the fuzzed (possibly small/zero/negative) maxResults,
//     content-mode output equals the first effMax lines of the uncapped output —
//     the exact cross-file running-cap contract.
//   - COUNT / FILES-WITH-MATCHES parity: both modes equal their reference
//     renderings derived from the same scan.
//   - DETERMINISM: a repeated content-mode call returns identical output.
func FuzzEgrepGrepNative(f *testing.F) {
	f.Add("hello world\nfoo\nhello again", "bar\nhello", "sub hello", "hel", uint8(0))
	f.Add("a\na\na", "a\na", "a", "b\nb", uint8(0b0000_0011))             // mode bits
	f.Add("MixedCase\nline", "other", "CASE", "case", uint8(0b0000_0001)) // case-insensitive
	f.Add("x1\nx2\nx3\nx4\nx5", "y", "z", "x", uint8(0b1110_0000))        // tiny maxResults
	f.Add("alpha\nbeta", "gamma", "delta", "^a", uint8(0b0000_1000))      // glob bits
	f.Add("has\x00nul\nvisible", "clean", "more", "vis", uint8(0))        // binary skip on file A
	f.Add("", "", "", "", uint8(0))
	f.Add("", "", "", "x", uint8(0b0000_1000))        // glob "*" surfaces the hidden file (#6201)
	f.Add("aaa", "bbb", "ccc", "(unclosed", uint8(0)) // invalid regex

	f.Fuzz(func(t *testing.T, contentA, contentB, contentC, pattern string, opts uint8) {
		// Bound sizes so an all-newlines megabyte (millions of formatted rows) or
		// a pathological program-sized pattern can't turn a correct O(n) scan into
		// a multi-second exec. The logic is fully exercised by modest inputs.
		if len(contentA)+len(contentB)+len(contentC) > 1<<16 || len(pattern) > 4096 {
			return
		}

		caseInsensitive := opts&0b0000_0001 != 0
		mode := []string{"content", "count", "files_with_matches"}[((opts>>1)&0b11)%3]
		globFilter := []string{"", "*", "*.txt", "*.md", "["}[((opts>>3)&0b111)%5]
		fuzzMax := int(opts>>5) - 1 // spans -1..6, covering <=0 default and small caps

		root := t.TempDir()
		// Visible files (fuzzed content) in the fixed lexical walk order.
		visible := []egrep_file{
			{rel: "a.txt", content: []byte(contentA)},
			{rel: "b.md", content: []byte(contentB)},
			{rel: filepath.Join("sub", "c.txt"), content: []byte(contentC)},
		}
		for _, vf := range visible {
			abs := filepath.Join(root, vf.rel)
			if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", abs, err)
			}
			if err := os.WriteFile(abs, vf.content, 0o644); err != nil {
				t.Fatalf("write %s: %v", abs, err)
			}
		}
		// The hidden file: excluded by default, and its content always matches the
		// pattern, so a wrongly-surfaced line (glob absent) or a wrongly-missing
		// one (glob selecting it) breaks reference equality either way.
		hiddenFile := egrep_file{rel: ".hidden.txt", content: []byte(pattern + "\nshadow"), hidden: true}
		if err := os.WriteFile(filepath.Join(root, hiddenFile.rel), hiddenFile.content, 0o644); err != nil {
			t.Fatalf("write %s: %v", hiddenFile.rel, err)
		}
		// A hidden directory is always skipped, however the filter is spelled.
		mustSkip(t, filepath.Join(root, ".git", "config"), []byte(pattern))

		env := NewLocalExecutionEnvironment(root)

		flags := ""
		if caseInsensitive {
			flags = "(?i)"
		}
		refRe, compileErr := regexp.Compile(flags + pattern)

		// Regex-error parity: grepNative's sole error path is regex compilation.
		_, contentErr := env.grepNative(context.Background(), pattern, root, globFilter, caseInsensitive, 1<<20, "content")
		if (compileErr != nil) != (contentErr != nil) {
			t.Fatalf("regex-error parity broken: compile=%v grepNative=%v (pattern=%q ci=%v)",
				compileErr, contentErr, pattern, caseInsensitive)
		}
		if compileErr != nil {
			return // invalid regex: nothing more to check
		}

		// Walk order: the hidden root file sorts before the visible ones.
		refContent, refCounts, refFiles := egrep_scan(append([]egrep_file{hiddenFile}, visible...), refRe, globFilter)

		// Reference equality (content mode, cap lifted).
		gotFull, err := env.grepNative(context.Background(), pattern, root, globFilter, caseInsensitive, 1<<20, "content")
		if err != nil {
			t.Fatalf("grepNative content errored unexpectedly: %v", err)
		}
		wantFull := strings.Join(refContent, "\n")
		if gotFull != wantFull {
			t.Fatalf("content-mode reference mismatch\n pattern=%q ci=%v glob=%q\n got =%q\n want=%q",
				pattern, caseInsensitive, globFilter, gotFull, wantFull)
		}

		// Determinism: repeat the same call, expect identical output.
		oracle.Deterministic(t, func(struct{}) string {
			out, _ := env.grepNative(context.Background(), pattern, root, globFilter, caseInsensitive, 1<<20, "content")
			return out
		}, struct{}{}, func(a, b string) bool { return a == b })

		// Cap consistency: fuzzed maxResults keeps exactly the first effMax
		// matches, then the truncation note when more matches exist.
		gotCapped, err := env.grepNative(context.Background(), pattern, root, globFilter, caseInsensitive, fuzzMax, "content")
		if err != nil {
			t.Fatalf("grepNative capped content errored: %v", err)
		}
		eff := egrep_effMax(fuzzMax)
		wantCapped := strings.Join(refContent, "\n")
		if len(refContent) > eff {
			wantCapped = searchresult.WithNotes(strings.Join(refContent[:eff], "\n"), grepTruncationNote(eff))
		}
		if gotCapped != wantCapped {
			t.Fatalf("cap consistency broken (max=%d eff=%d)\n got =%q\n want=%q",
				fuzzMax, eff, gotCapped, wantCapped)
		}

		// Soundness spot-check independent of the reference: every emitted content
		// line is a genuine regex hit at its claimed position.
		if gotCapped != "" {
			entries, _ := searchresult.Split(gotCapped)
			for ln := range strings.SplitSeq(entries, "\n") {
				egrep_verifyMatchLine(t, ln, refRe, append([]egrep_file{hiddenFile}, visible...))
			}
		}

		// Count-mode parity.
		gotCount, err := env.grepNative(context.Background(), pattern, root, globFilter, caseInsensitive, 1<<20, "count")
		if err != nil {
			t.Fatalf("grepNative count errored: %v", err)
		}
		if want := egrep_countOutput(refCounts); gotCount != want {
			t.Fatalf("count-mode reference mismatch\n got =%q\n want=%q", gotCount, want)
		}

		// Files-with-matches parity (ordered, cap lifted).
		gotFiles, err := env.grepNative(context.Background(), pattern, root, globFilter, caseInsensitive, 1<<20, "files_with_matches")
		if err != nil {
			t.Fatalf("grepNative files_with_matches errored: %v", err)
		}
		if want := strings.Join(refFiles, "\n"); gotFiles != want {
			t.Fatalf("files_with_matches reference mismatch\n got =%q\n want=%q", gotFiles, want)
		}

		// Exercise the fuzz-selected mode too, so the selector's branches are all
		// reachable; its output already validated above by the per-mode oracles.
		if _, err := env.grepNative(context.Background(), pattern, root, globFilter, caseInsensitive, fuzzMax, mode); err != nil {
			t.Fatalf("grepNative mode=%q errored: %v", mode, err)
		}
	})
}

// mustSkip writes a file under a hidden directory — a path grepNative must
// never surface, since hidden directories stay pruned however the filter is
// spelled (#6201) — creating parents as needed.
func mustSkip(t *testing.T, abs string, content []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", abs, err)
	}
	if err := os.WriteFile(abs, content, 0o644); err != nil {
		t.Fatalf("write %s: %v", abs, err)
	}
}

// egrep_verifyMatchLine asserts a content-mode output line "rel:lineno:text" is a
// real hit: text is the (lineno-1)th '\n'-split line of the file at rel, and the
// regex matches it. It is a reference-independent soundness check.
func egrep_verifyMatchLine(t *testing.T, ln string, re *regexp.Regexp, files []egrep_file) {
	t.Helper()
	// Split off "rel:lineno:" — rel may itself contain ':' only if a filename
	// did, which our fixed layout never does, so the first two colons delimit.
	rel, rest, ok := strings.Cut(ln, ":")
	if !ok {
		t.Fatalf("malformed content line (no colon): %q", ln)
	}
	lineNoStr, text, ok := strings.Cut(rest, ":")
	if !ok {
		t.Fatalf("malformed content line (one colon): %q", ln)
	}
	if !re.MatchString(text) {
		t.Fatalf("emitted line does not match the pattern: %q", ln)
	}
	for _, fl := range files {
		if fl.rel != rel {
			continue
		}
		var lineNo int
		if _, err := fmt.Sscanf(lineNoStr, "%d", &lineNo); err != nil {
			t.Fatalf("bad line number %q in %q", lineNoStr, ln)
		}
		lines := strings.Split(string(fl.content), "\n")
		if lineNo < 1 || lineNo > len(lines) {
			t.Fatalf("line number %d out of range for %s in %q", lineNo, rel, ln)
		}
		if lines[lineNo-1] != text {
			t.Fatalf("emitted text != actual file line\n line=%q\n file=%q", text, lines[lineNo-1])
		}
		return
	}
	t.Fatalf("emitted rel %q is not one of the visible files (leaked a skipped file?): %q", rel, ln)
}
