package execenv

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"primeradiant.com/evener/agent/internal/cappedoutput"
	"primeradiant.com/evener/agent/searchresult"
	"primeradiant.com/evener/identifier"
)

// This file holds the platform-independent browse logic (the writability
// pre-check and the shared grep matching/formatting core) and builds on every
// platform. The fd-anchored glob and native-grep walks live in
// securepath_browse_fdops_unix.go (linux/darwin); securepath_other.go supplies
// fail-closed stand-ins elsewhere.

// checkWritable reports whether a write to abs would be permitted by the policy
// (writable-root membership, not masked, not a protected git surface) WITHOUT
// opening or creating anything. It is a textual pre-check used to deny an edit up
// front (e.g. in read-only mode) before reading the file; the authoritative,
// fd-based check still runs in writeFile, so this can only be more permissive and
// never wrongly allows a write.
func (s *sandboxFS) checkWritable(tool, abs string) error {
	abs = filepath.Clean(abs)
	// A per-invocation grant is judged by the write itself (grantedWriteParent),
	// which applies the grant's target, masking, and git-protection checks.
	if s.isGranted(abs) {
		return nil
	}
	if len(s.policy.FileTool.WriteRoots) == 0 {
		return s.denyOutsideRoots(tool, abs, denyReasonWriteDenied, true)
	}
	if _, _, ok := containingRoot(s.policy.FileTool.WriteRoots, abs); !ok {
		return s.denyOutsideRoots(tool, abs, denyReasonOutsideWrite, true)
	}
	if s.underMaskedForWrite(abs) {
		return s.deny(tool, abs, denyReasonMasked)
	}
	if s.underProtected(abs) {
		return s.deny(tool, abs, denyReasonProtected)
	}
	return nil
}

// grepAccum accumulates native-grep results across files. It is the shared core of
// the off-mode and sandboxed native grep so their output modes stay identical.
type grepAccum struct {
	re           *regexp.Regexp
	outputMode   string
	maxResults   int
	contextLines int
	results      []string
	rows         []StructuredGrepRow
	// pathPrefix rebases result names for memory search. An empty prefix keeps
	// ordinary grep's search-base-relative and unnamed-single-file output.
	pathPrefix string
	// displayRoot, when non-empty, formats returned file paths relative to
	// displayRoot when under it, or as absolute paths when outside it (#6176).
	displayRoot string
	// baseDir is the searched directory on disk.
	baseDir string
	// namedFile indicates the grep target is a single explicit file.
	namedFile bool
	// namedFilePath is the displayed path for a single named file.
	namedFilePath string
	// truncated records that the walk found a result past maxResults, so
	// finish adds grepTruncationNote as a note.
	truncated bool
	// retained is the byte size of the results held so far; emit stops at
	// grepRetainedBytes.
	retained int
	// retainedTruncated records that a result line crossed the
	// retained-byte budget, which emit leaves out with everything after it,
	// so finishNotes adds the byte-truncation note.
	retainedTruncated bool
	// overlongSkipped counts lines the named-file streaming path left out
	// because a line longer than grepMaxFileBytes cannot be searched without
	// holding it whole; the walk never streams, so it stays zero there.
	// finishNotes turns it into the incompleteness note.
	overlongSkipped int
	// oversizedSkipped counts directory-walk files larger than grepMaxFileBytes
	// recorded by finishWalk so structured callers observe incompleteness directly.
	oversizedSkipped int
	// contextClipped records that at least one emitted before-context line was
	// shortened by truncateContextLine during large-file streaming.
	contextClipped bool
}

// compileGrepPattern compiles a grep pattern as the native search reads it.
func compileGrepPattern(pattern string, caseInsensitive bool) (*regexp.Regexp, error) {
	flags := ""
	if caseInsensitive {
		flags = "(?i)"
	}
	re, err := regexp.Compile(flags + pattern)
	if err != nil {
		return nil, fmt.Errorf("invalid regex: %w", err)
	}
	return re, nil
}

// CheckGrepArgs reports the error a grep would give for its pattern or its
// glob filter's brace syntax before searching anything, so a caller that
// searches nothing can still refuse bad arguments.
func CheckGrepArgs(pattern, globFilter string, caseInsensitive bool) error {
	if _, err := expandGrepFilter(globFilter); err != nil {
		return err
	}
	_, err := compileGrepPattern(pattern, caseInsensitive)
	return err
}

// newGrepAccum compiles the pattern (with optional case-insensitivity) and
// initializes the accumulator; maxResults defaults to 100 when non-positive.
// contextLines (0-10, validated by the caller) adds that many lines of
// surrounding context around each match in "content"/"" output mode; it has no
// effect on "files_with_matches" or "count", which report per-file, not
// per-line.
func newGrepAccum(pattern string, caseInsensitive bool, maxResults int, outputMode string, contextLines int) (*grepAccum, error) {
	re, err := compileGrepPattern(pattern, caseInsensitive)
	if err != nil {
		return nil, err
	}
	if maxResults <= 0 {
		maxResults = DefaultGrepMaxResults
	}
	if contextLines < 0 {
		contextLines = 0
	}
	return &grepAccum{
		re:           re,
		outputMode:   outputMode,
		maxResults:   maxResults,
		contextLines: contextLines,
	}, nil
}

// resultName rebases only the path field, before escaping and formatting.
// A rebased explicit file has a real name, rather than grep's "." sentinel.
// rawPath preserves the unquoted display path for structured rows.
func (a *grepAccum) resultName(relPath string) (name, rawPath string, singleFile bool) {
	if a.pathPrefix != "" {
		relPath = filepath.Join(a.pathPrefix, relPath)
		return GrepPath(relPath), relPath, relPath == "."
	}
	if a.namedFile || relPath == "." {
		disp := a.namedFilePath
		if disp == "" {
			disp = "."
		}
		return GrepPath(disp), disp, true
	}
	if a.baseDir != "" {
		fullPath := filepath.Join(a.baseDir, relPath)
		disp := grepDisplayPath(fullPath, a.displayRoot)
		return GrepPath(disp), disp, false
	}
	return GrepPath(relPath), relPath, false
}

// feed scans one file's lines and records matches per output mode; it returns true
// when it found a result past maxResults, which it leaves out, and the walk
// should stop. Stopping at the result past the cap rather than at the cap
// itself tells a result cut short from one that held exactly maxResults.
//
// A relPath of "." means the search target was the file itself (the walk root),
// not a file found under a directory. Ripgrep omits the filename entirely when
// given a single explicit file argument, so content and count output do the
// same here; otherwise the tool's output would differ between environments with
// and without rg on PATH. A path is written as GrepPath gives it. A
// binary file (one holding a NUL byte) is skipped.
//
// The line walk is the streaming scan's own (grepStream), so a file read whole
// and the same file streamed in windows answer identically — and the walk
// touches no bytes it does not need to: lines are handed to the scan as views
// of the buffer the reader already produced, and only emitted output and held
// context ever copy a line's bytes.
func (a *grepAccum) feed(relPath string, data []byte) (stop bool) {
	if bytes.IndexByte(data, 0) >= 0 {
		return false
	}
	name, rawPath, singleFile := a.resultName(relPath)
	s := &grepStream{a: a, name: name, rawPath: rawPath, singleFile: singleFile, last: -1, afterEnd: -1}
	// Lines as rg counts them: a newline ends the line it terminates — a
	// final one ends the last line rather than starting another, and an empty
	// file has none at all. A segment left after the last newline is a line;
	// nothing left after it is not.
	for i := 0; len(data) > 0; i++ {
		sep := bytes.IndexByte(data, '\n')
		var line []byte
		if sep < 0 {
			line, data = data, nil
		} else {
			line, data = data[:sep], data[sep+1:]
		}
		if s.line(i, line) {
			return true
		}
	}
	return s.eof()
}

// fileLines is a file's lines as rg counts them: none in an empty file, and
// no empty line after a final newline, which ends the last line rather than
// starting another.
func fileLines(text string) []string {
	if text == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(text, "\n"), "\n")
}

// emitLine writes line index k of a file as a content line: "12:text" for a
// named file, else "path:12:text", with sep in place of ":" on a context line.
func (a *grepAccum) emitLine(name, rawPath string, singleFile bool, k int, sep, text string) (stop bool) {
	row := &StructuredGrepRow{
		Path:      rawPath,
		Line:      k + 1,
		Text:      text,
		IsContext: sep == "-",
	}
	return a.emitRow(renderGrepLine(name, singleFile, k+1, sep, text), row)
}

// renderGrepLine renders one content line: "12:text" for a single-file or
// unnamed search, else "path:12:text", with sep in place of ":" on a context
// line. It appends into one builder instead of Sprintf's reflection so a
// search emitting many rows does not pay a format parse per row.
func renderGrepLine(name string, singleFile bool, line int, sep, text string) string {
	var b strings.Builder
	b.Grow(len(name) + len(text) + 2*len(sep) + digitCount(line))
	if !singleFile {
		b.WriteString(name)
		b.WriteString(sep)
	}
	var num [24]byte
	b.Write(strconv.AppendInt(num[:0], int64(line), 10))
	b.WriteString(sep)
	b.WriteString(text)
	return b.String()
}

// emit adds one content output line, or reports the cap cut it off.
func (a *grepAccum) emit(line string) (stop bool) {
	return a.emitRow(line, nil)
}

func (a *grepAccum) emitRow(line string, row *StructuredGrepRow) (stop bool) {
	if len(a.results) >= a.maxResults {
		return a.cutAtCap()
	}
	if a.retained+len(line) > grepRetainedBytes {
		return a.cutAtRetainedCap()
	}
	a.results = append(a.results, line)
	a.retained += len(line)
	if row != nil {
		// Clone row strings so short matches never pin whole-file backing buffers.
		cloned := *row
		cloned.Path = strings.Clone(cloned.Path)
		cloned.Text = strings.Clone(cloned.Text)
		a.rows = append(a.rows, cloned)
	}
	return false
}

// cutAtCap records that feed found a result past maxResults, which it leaves
// out, and returns feed's stop.
func (a *grepAccum) cutAtCap() (stop bool) {
	a.truncated = true
	return true
}

// cutAtRetainedCap records that a result line crossed grepRetainedBytes,
// which emit leaves out with everything after it, and returns feed's stop.
func (a *grepAccum) cutAtRetainedCap() (stop bool) {
	a.retainedTruncated = true
	return true
}

// grepStream applies the whole-file feed's rules to one file as its lines
// arrive in bounded windows, so a file larger than grepMaxFileBytes can be
// searched without ever holding it whole. The output order is the feed's:
// a match's before-context is known at the match, and its after-context
// lines are emitted the moment each arrives — the same lines, in the same
// order, the whole-file feed prints in its deferred blocks. A line is
// handed to the scan as a byte view; the scan materializes a line's bytes
// only where output needs them — an emitted row, or context held for a later
// match.
type grepStream struct {
	a          *grepAccum
	name       string
	rawPath    string
	singleFile bool
	// recent holds the last contextLines non-matching lines, for a match's
	// before-context.
	recent []streamLine
	// transient marks a scan whose lines are views into a buffer the scan
	// does not own — the streaming windows scroll and reuse theirs — so its
	// context ring must copy (and clip) what it holds. A whole-file scan's
	// views point into the caller's own buffer and are held as views.
	transient bool
	// last is the last line written from this file, afterEnd the last line
	// the latest match's after-context reaches; both -1 when none yet.
	last, afterEnd int
	// count is the matches seen so far (count mode).
	count int
	// done marks a files_with_matches row already emitted; no later line
	// of this file can add output.
	done bool
}

type streamLine struct {
	idx     int
	text    []byte // the held line: a view for a whole-file scan, an owned copy for a transient one
	clipped bool
}

// line applies the feed's rules to line index i (0-based); stop is the
// feed's: the results cap cut the output off. text is a view into the file's
// bytes and is materialized only where output needs it.
func (s *grepStream) line(i int, text []byte) (stop bool) {
	a := s.a
	switch a.outputMode {
	case "files_with_matches":
		if s.done || !a.re.Match(text) {
			return false
		}
		s.done = true
		return a.emitRow(s.name, &StructuredGrepRow{Path: s.rawPath})
	case "count":
		if a.re.Match(text) {
			s.count++
		}
		return false
	}
	if !a.re.Match(text) {
		if i > s.afterEnd {
			s.remember(i, text)
			return false
		}
		// Inside the latest match's after-context: emit the context line
		// the moment it arrives, as the whole-file feed emits it in its
		// next block or the trailing one.
		if a.emitLine(s.name, s.rawPath, s.singleFile, i, "-", string(text)) {
			return true
		}
		s.last = i
		return false
	}
	start := max(s.last+1, i-a.contextLines)
	if a.contextLines > 0 && len(a.results) > 0 && (s.last < 0 || start > s.last+1) && a.emit("--") {
		return true
	}
	for _, held := range s.recent {
		if held.idx < start || held.idx > i-1 {
			continue
		}
		if a.emitLine(s.name, s.rawPath, s.singleFile, held.idx, "-", string(held.text)) {
			return true
		}
		if held.clipped {
			a.contextClipped = true
		}
		s.last = held.idx
	}
	if a.emitLine(s.name, s.rawPath, s.singleFile, i, ":", string(text)) {
		return true
	}
	s.last, s.afterEnd = i, i+a.contextLines
	return false
}

// remember holds a non-matching line for a later match's before-context.
// A transient scan's views die with the window they came from, so the ring
// owns a copy, clipped to the share that keeps the whole ring inside the
// retained budget; a whole-file scan holds the view itself, and what it
// emits is bounded only by the emitted row's own retained budget, as the
// whole-file feed always was.
func (s *grepStream) remember(i int, text []byte) {
	if s.a.contextLines <= 0 {
		return
	}
	if s.transient {
		share := grepRetainedBytes / (s.a.contextLines + 1)
		s.recent = append(s.recent, streamLine{
			idx:     i,
			text:    []byte(truncateContextLine(text, share)),
			clipped: len(text) > share,
		})
	} else {
		s.recent = append(s.recent, streamLine{idx: i, text: text})
	}
	if len(s.recent) > s.a.contextLines {
		s.recent = s.recent[len(s.recent)-s.a.contextLines:]
	}
}

// truncateContextLine keeps the tail of a before-context line longer than
// keep — the tail is the end adjacent to the match the context orients —
// headed by a marker disclosing how much was left out, so the cut shows in
// the output itself. The share a caller passes keeps the whole ring within
// the retained budget while the match it exists to orient keeps room of its
// own. The line arrives as a byte view: only the kept tail is materialized.
func truncateContextLine(text []byte, keep int) string {
	if len(text) <= keep {
		return string(text)
	}
	// The tail is sliced with the final marker's length, so the reported count
	// must be the fixed point of n = len(text)-keep+len(marker(n)): a count
	// computed from a shorter placeholder would under-report by the digits the
	// marker grew. Iterate; the count rises by at most one digit per step and
	// settles there.
	omitted := len(text) - keep + len(fmt.Sprintf(cappedoutput.OmissionMarkerPlain, 0))
	for {
		next := len(text) - keep + len(fmt.Sprintf(cappedoutput.OmissionMarkerPlain, omitted))
		if next == omitted {
			break
		}
		omitted = next
	}
	marker := fmt.Sprintf(cappedoutput.OmissionMarkerPlain, omitted)
	if len(marker) >= keep {
		// No room for any of the line: the marker alone, disclosing all of it.
		return fmt.Sprintf(cappedoutput.OmissionMarkerPlain, len(text))
	}
	return marker + string(text[len(text)-keep+len(marker):])
}

// eof finishes the file: count mode emits its one row, exactly as the
// whole-file feed does after scanning the last line.
func (s *grepStream) eof() (stop bool) {
	if s.a.outputMode == "count" && s.count > 0 {
		row := &StructuredGrepRow{Path: s.rawPath, Count: s.count}
		if s.singleFile {
			return s.a.emitRow(strconv.Itoa(s.count), row)
		}
		return s.a.emitRow(s.name+":"+strconv.Itoa(s.count), row)
	}
	return false
}

// grepFileSelected reports the skip and glob-filter decision for the file
// named name, at slash path rel: a file skip names (when skip is not nil) or
// outside the glob filters is left out. Dotfile and ignore rules are the
// CALLER's — both walk callers consult this first so a glob filter can
// override those defaults (#6201). The error return is vestigial — a pattern
// filepath.Match cannot parse reads as no-match, not an error.
func grepFileSelected(name, rel string, globFilters []string, skip func(rel string) bool) (bool, error) {
	if skip != nil && skip(rel) {
		return false, nil
	}
	if len(globFilters) == 0 {
		return true, nil
	}
	return matchesAnyGrepFilter(name, globFilters)
}

// finish renders the accumulated results in the requested output mode, then
// grepTruncationNote as a note (searchresult.WithNotes) when the cap left
// results out.
func (a *grepAccum) finish() string {
	out, notes := a.finishNotes()
	if len(notes) > 0 {
		return searchresult.WithNotes(out, notes...)
	}
	return out
}

// structured packages rendered grep text with the exact rows and incompleteness
// state accumulated alongside it.
func (a *grepAccum) structured(text string) StructuredGrepResult {
	return StructuredGrepResult{Text: text, Rows: a.rows, Truncated: a.resultTruncated()}
}

// finishNotes renders the accumulated results and the notes the search owes
// about them: the truncation notes when a cap — results or retained bytes —
// left some out.
func (a *grepAccum) finishNotes() (out string, notes []string) {
	out = strings.Join(a.results, "\n")
	if a.truncated {
		notes = append(notes, grepTruncationNote(a.maxResults))
	}
	if a.retainedTruncated {
		notes = append(notes, grepRetainedTruncationNote())
	}
	if a.overlongSkipped > 0 {
		notes = append(notes, grepOverlongNote(a.overlongSkipped))
	}
	return out, notes
}

// feedLargeFile searches the over-cap regular file behind r in windows of
// grepStreamWindowBytes, applying the feed's rules line by line, so a file
// named as the search target — a deliberate request the capped read refused
// (#4574 round 4, MEDIUM) — still yields its matches without any read
// holding it whole. f is rewound first: the capped read leaves it partway
// in. The scan ends at the first window holding a NUL byte, the content the
// whole-file feed treats as binary, with matches from earlier windows
// standing; a single line longer than grepMaxFileBytes is skipped — its
// number spent, the scan resuming after it, its length alone deciding,
// never where a window happens to fall, and the omission disclosed in the
// finish note — rather than held whole. A
// cancelled context — checked between windows, because an ordinary regular
// file takes no read deadline and a growing one can outlast any scan — or
// a stalled read ends the scan. stop is the feed's: the results cap cut the
// output off.
//
// It does not route through readBounded, which reads a whole input to EOF
// under one limit: this is a streaming window scan with no single read to
// bound. It shares readBounded's arming point instead — armStreamDeadline for
// the stall deadline and the ctx watcher, plus the ctx check between windows —
// so its time bound and cancellation discipline are the same ones.
func (a *grepAccum) feedLargeFile(ctx context.Context, r io.ReadSeeker) (stop bool, err error) {
	if _, err := r.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if f, ok := r.(*os.File); ok {
		disarm := armStreamDeadline(ctx, f)
		defer disarm()
	}
	// Only named targets stream; memory search supplies their scope-relative name.
	name, rawPath, singleFile := a.resultName(".")
	s := &grepStream{a: a, name: name, rawPath: rawPath, singleFile: singleFile, last: -1, afterEnd: -1, transient: true}
	buf := make([]byte, grepStreamWindowBytes)
	var pending []byte
	i, skipping, binary := 0, false, false
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		n, rerr := r.Read(buf)
		if n > 0 {
			if bytes.IndexByte(buf[:n], 0) >= 0 {
				binary = true
				break
			}
			chunk := buf[:n]
			if skipping {
				end := bytes.IndexByte(chunk, '\n')
				if end < 0 {
					chunk = nil
				} else {
					skipping = false
					i++
					chunk = chunk[end+1:]
				}
			}
			if len(chunk) > 0 {
				pending = append(pending, chunk...)
				for {
					sep := bytes.IndexByte(pending, '\n')
					if sep < 0 {
						break
					}
					line := pending[:sep]
					pending = pending[sep+1:]
					// A completed line is admitted by its own length — the
					// same boundary the unfinished tail below applies — so
					// window alignment can never decide admission.
					if len(line) > grepMaxFileBytes {
						s.a.overlongSkipped++
						i++
						continue
					}
					if s.line(i, line) {
						return true, nil
					}
					i++
				}
				if len(pending) > grepMaxFileBytes {
					// A line as long as the whole per-file read budget
					// cannot be searched without holding it whole.
					s.a.overlongSkipped++
					skipping = true
					pending = nil
				}
			}
		}
		if rerr != nil {
			if !errors.Is(rerr, io.EOF) {
				if cerr := ctx.Err(); cerr != nil {
					return false, cerr
				}
				if errors.Is(rerr, os.ErrDeadlineExceeded) {
					return false, errGrepStreamStalled
				}
				return false, rerr
			}
			break
		}
		if s.done {
			break
		}
	}
	if !binary && !skipping && len(pending) > 0 {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if s.line(i, pending) {
			return true, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	return s.eof(), nil
}

// finishWalk is finish for a walk that left paths out: excludedByIgnore
// dotfile/gitignored ones, oversized ones past the read cap. Silent-empty is
// the enemy (D2): when the walk found nothing, a note tells "no matches
// among the files searched, but N were skipped by the default dotfile/
// gitignore exclusion" from "genuinely no matches" — grep has no
// include_ignored knob, so that one is informational rather than a
// suggestion to retry — while over-cap files are worth knowing about
// however many matches came back, and each one can still be searched by
// naming it directly.
func (a *grepAccum) finishWalk(excludedByIgnore, oversized int) string {
	a.oversizedSkipped = oversized
	out, notes := a.finishNotes()
	notes = grepOmissionNotes(notes, out, oversized, excludedByIgnore)
	if len(notes) > 0 {
		return searchresult.WithNotes(out, notes...)
	}
	return out
}

func (a *grepAccum) resultTruncated() bool {
	return a.truncated || a.retainedTruncated || a.overlongSkipped > 0 || a.oversizedSkipped > 0 || a.contextClipped
}

// grepOmissionNotes appends the notes both grep arms owe for files they left
// out: over-cap files first, then — only when nothing matched — the ignore
// rules' exclusions. out is the result text the notes describe.
func grepOmissionNotes(notes []string, out string, oversized, excludedByIgnore int) []string {
	if oversized > 0 {
		notes = append(notes, grepOversizeNote(oversized))
	}
	if out == "" && excludedByIgnore > 0 {
		notes = append(notes, grepExclusionNote(excludedByIgnore))
	}
	return notes
}

// grepExclusionNote explains an empty result that the default dotfile and
// gitignore rules could have made empty. Both grep arms compose it, so a
// fully-filtered search reads the same with and without ripgrep (#4222).
func grepExclusionNote(excludedByIgnore int) string {
	return fmt.Sprintf("0 matches; %d dotfile/gitignored path(s) were excluded from the search", excludedByIgnore)
}

// grepTreeWalk is the directory walk both native grep arms run: the
// unsandboxed grepNativeSkipping and the sandboxed sandboxFS.grepNative differ
// only in the filesystem they walk, whether a masked subtree exists, and how a
// file named as the target is handled, so each fills in those and calls run.
type grepTreeWalk struct {
	ctx         context.Context
	acc         *grepAccum
	globFilters []string
	skip        func(rel string) bool
	// root is the on-disk directory the walk is rooted at: pseudo-filesystem
	// directories beneath it are skipped unless root is itself one.
	root string
	// ignoreFS is read for .gitignore discovery; budget is shared with the
	// walk's own listings.
	ignoreFS fs.FS
	budget   *GlobBudget
	// ignoreRoot is the absolute root ignoreFS walks, so a cached matcher from
	// this call cannot be confused with one built for a different base that
	// happens to name the same relative rules path. ignoreCache is the
	// environment's matcher cache; nil reads and compiles uncached.
	ignoreRoot  string
	ignoreCache *ignoreMatcherCache
	// walk visits every entry beneath root; read returns one file's capped bytes
	// by its path in the walked filesystem.
	walk func(fn fs.WalkDirFunc) error
	read func(rel string) ([]byte, error)
	// masked reports an absolute path the sandbox policy hides; nil off the
	// sandbox, where nothing is masked.
	masked func(abs string) bool
	// namedFile means the walk's single entry is the file the caller named, which
	// grep reports as ".". largeNamedFile then searches it in bounded windows when
	// it is past the read cap, instead of leaving it out as an oversize file.
	namedFile      bool
	largeNamedFile func(rel string) error
	// countOnly stops after the selection and ignore decisions: the caller
	// wants only how many paths the default exclusions skipped (selection is
	// still decided, so the count honors the glob-filter override, #6201), so
	// no file is read.
	countOnly bool
}

func (w grepTreeWalk) isMasked(abs string) bool { return w.masked != nil && w.masked(abs) }

func (w grepTreeWalk) run() (string, error) {
	excludedByIgnore, oversized, err := w.runCounts()
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			// The deadline interrupted the walk after earlier files may already
			// have emitted rows; render those rather than the empty walk text.
			return w.acc.finish(), err
		}
		return "", err
	}
	return w.acc.finishWalk(excludedByIgnore, oversized), nil
}

// runCounts walks the tree and returns how many paths the default dotfile and
// gitignore rules skipped, and how many files the read cap left out. run uses
// both; the rg arm's empty-result disclosure uses the first.
func (w grepTreeWalk) runCounts() (excludedByIgnore, oversized int, err error) {
	// The ignore set grows during the walk itself: fs.WalkDir visits every
	// directory's ancestors before the directory, and a .gitignore's rules
	// apply only to paths beneath it, so the set's answer for any path is
	// complete by the time that path is visited. One walk lists each directory
	// once instead of paying a separate rule-discovery pass over the same tree.
	// A named file is the walk's only entry, so no directory is visited and no
	// rules load — the same empty set the old discovery pass produced from a
	// filesystem rooted at the file itself.
	ignores := &ignoreSet{}
	err = w.walk(func(p string, d fs.DirEntry, walkErr error) error {
		if cancelErr := w.ctx.Err(); cancelErr != nil {
			return cancelErr
		}
		if walkErr != nil {
			// Rule discovery rides this walk, so a budget refusal can surface
			// nowhere else: swallowing it here would report a partial tree as
			// complete and silently under-exclude everything after it.
			if _, refused := errors.AsType[*globBudgetError](walkErr); refused {
				return walkErr
			}
			return nil //nolint:nilerr // best-effort grep: skip unreadable / symlink-refused entries and keep walking
		}
		// p is the path in the walked filesystem; rel is the name grep matches
		// rules against and reports, which for a named file is ".".
		rel := p
		if w.namedFile {
			rel = "."
		}
		// abs is needed only by the mask check and, for a directory that
		// survives the dot/gitignore skips below, the pseudo-filesystem check.
		// Off the sandbox there is no mask, so a file never needs it at all;
		// joining lazily keeps that per-entry allocation off the walk's hot
		// path.
		var abs string
		if w.masked != nil {
			abs = filepath.Join(w.root, p)
			if w.isMasked(abs) {
				if d.IsDir() {
					return fs.SkipDir // never descend into a masked subtree
				}
				return nil
			}
		}
		if d.IsDir() {
			if p != "." {
				if strings.HasPrefix(d.Name(), ".") {
					return fs.SkipDir
				}
				if ignores.matches(rel, true) {
					excludedByIgnore++
					return fs.SkipDir
				}
				if abs == "" {
					abs = filepath.Join(w.root, p)
				}
				if walkSkipsPseudoDir(w.root, abs) {
					return fs.SkipDir
				}
			}
			// fs.WalkDir never follows a directory symlink, so this walk cannot
			// cycle back into itself the way the glob pattern walk's ancestor
			// check has to guard against — the same reason the listing charge
			// below is always cycleSafe. Charged only here, once the
			// masked/dot/gitignore skips above have already passed, so a
			// directory the walk is about to skip anyway costs nothing.
			if berr := w.budget.listing(true); berr != nil {
				return berr
			}
			// The directory's own .gitignore loads after the listing charge and
			// before the walk descends — git's own order, parents before
			// children — so every entry below carries the rules that apply to
			// it. A gitignored directory never gets here, so its own rules are
			// never read, which is also git's answer: ripgrep does not descend
			// an excluded directory to look for re-inclusion rules inside it.
			if err := w.loadDirIgnores(ignores, p); err != nil {
				return err
			}
			return nil
		}
		// An explicit glob filter overrides the hidden-file and gitignore
		// defaults, matching ripgrep's -g: a dot-prefixed or gitignored file
		// the filter names is searched rather than dropped (#6201). Directories
		// keep their default pruning either way (ripgrep never descends a
		// hidden or gitignored directory for a -g naming something inside it),
		// and a masked path is never filter-whitelisted — the masked check
		// above already returned. With no filter every file is selected, so
		// the defaults below drop hidden and gitignored files as before.
		selected, selErr := grepFileSelected(d.Name(), rel, w.globFilters, w.skip)
		if selErr != nil {
			return selErr
		}
		if !selected || len(w.globFilters) == 0 {
			if strings.HasPrefix(d.Name(), ".") {
				return nil
			}
			if ignores.matches(rel, false) {
				excludedByIgnore++
				return nil
			}
		}
		if w.countOnly || !selected {
			return nil
		}
		data, rerr := w.read(p)
		if rerr != nil {
			if cancelErr := w.ctx.Err(); cancelErr != nil {
				return cancelErr
			}
			if errors.Is(rerr, errGrepFileTooLarge) {
				if w.largeNamedFile != nil {
					return w.largeNamedFile(p)
				}
				oversized++
			}
			return nil //nolint:nilerr // best-effort grep: skip unreadable files and keep walking
		}
		if w.acc.feed(filepath.FromSlash(rel), data) {
			return fs.SkipAll
		}
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	if err := w.ctx.Err(); err != nil {
		return 0, 0, err
	}
	return excludedByIgnore, oversized, nil
}

// loadDirIgnores reads dir's own .gitignore into set. The caller has already
// decided the subtree is searched — masked, dot, gitignored, and pseudo skips
// all passed, and the listing charged — so the read rides the same budget as
// the walk itself. Masking is per path: an unmasked directory can still hold
// a masked .gitignore, and the base itself is never masked while a .gitignore
// directly inside it can be, so the file's path clears masking on its own
// before it is read.
func (w grepTreeWalk) loadDirIgnores(set *ignoreSet, dir string) error {
	rel := ".gitignore"
	if dir != "." {
		rel = dir + "/.gitignore"
	}
	if w.isMasked(filepath.Join(w.root, rel)) {
		return nil
	}
	matcher, rules, _, err := readIgnoreRules(w.ctx, w.ignoreFS, w.ignoreRoot, rel, w.budget, w.ignoreCache)
	if err != nil {
		return err
	}
	if len(rules) > 0 {
		set.dirs = append(set.dirs, ignoreDir{rel: dir, fastRules: fastRulesIfLiteral(rules), wholeFile: matcher})
	}
	return nil
}

// grepTruncationNote is the note on a grep result the cap cut short, so a
// model never reads the results it got as all there are.
func grepTruncationNote(maxResults int) string {
	return fmt.Sprintf("[results truncated at %d; narrow the path or glob_filter, or raise max_results]", maxResults)
}

// grepRetainedTruncationNote is the note on a search whose retained output
// crossed the byte budget: the results it returned are not all there are,
// and the ones missing were cut for their size, not for lack of matches.
func grepRetainedTruncationNote() string {
	return fmt.Sprintf("[results truncated at the %d-byte retained-output cap; later matches omitted]", grepRetainedBytes)
}

// grepOversizeNote is the note on a walk that left files larger than the
// read cap out of the search: the matches it returned are not all there
// are, and the way to search one of the files it skipped is to name it.
func grepOversizeNote(n int) string {
	return fmt.Sprintf("%d file(s) larger than the %d-byte read cap were left out; name one directly to search it", n, grepMaxFileBytes)
}

// grepOverlongNote is the note on a named-file search that left lines longer
// than the read cap out: the model must not read the matches it got — or an
// empty — as all the file held.
func grepOverlongNote(n int) string {
	return fmt.Sprintf("%d line(s) longer than the %d-byte read cap were left out; no line that long can be searched without holding it whole", n, grepMaxFileBytes)
}

// pseudoFsRoots are the pseudo-filesystem mount points a file-tree walk must
// not descend into from outside: their contents are runtime state — process
// tables, kernel parameters, device streams — rather than files to search,
// and some are effectively unbounded (/proc/kcore presents as a regular file
// of ~128TB, so a search of / that reaches it reads without limit, #4480). A
// search explicitly rooted inside one still searches it, the way a file
// named as the target under one is still read; the skip applies to a walk
// entering the tree from outside.
var pseudoFsRoots = []string{"/proc", "/sys", "/dev"}

// pseudoRootCovers reports whether path lies at or under root, applying the
// /dev/shm carve. root and path must be in the SAME form — both textual, or both
// symlink-resolved — so the containment test compares like with like.
// carveName is the production root name the carve keys on; a caller passing a
// resolved root passes the ORIGINAL root here, so a stubbed root list (the
// tests' own names) never has the /dev carve applied.
func pseudoRootCovers(carveName, root, path string) bool {
	if !identifier.PathUnder(path, root) {
		return false
	}
	if carveName == "/dev" && isDevShm(path) {
		return false
	}
	return true
}

// isPseudoFsPath reports whether path names pseudo-filesystem content: one of
// the pseudoFsRoots, or anything under one. Only an absolute path can — a
// relative path resolves under the environment root, a real tree — so on a
// platform without these mount points nothing is ever pseudo. /dev/shm is
// carved back out: it is a tmpfs of ordinary bounded files — the RAM staging
// area even the test gates mint their scratch under — not a device tree, so
// a search rooted there is a search of real files and must not be rerouted.
// The carve is keyed on the production /dev entry itself, so a list that
// names its own roots (the tests' stubs) never has it applied.
func isPseudoFsPath(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	path = filepath.Clean(path)
	for _, root := range pseudoFsRoots {
		if pseudoRootCovers(root, root, path) {
			return true
		}
	}
	return false
}

// walkSkipsPseudoDir reports whether a walk rooted at the absolute path root
// must refuse to descend into the directory at the absolute path dir: only a
// pseudo-filesystem directory reached from outside the pseudo tree is
// skipped. A search rooted inside /proc searches it — naming that tree is a
// deliberate request, like naming /dev/zero as the path target.
func walkSkipsPseudoDir(root, dir string) bool {
	return isPseudoFsPath(dir) && !isPseudoFsPath(root)
}

// pseudoFsPathResolved reports whether path names pseudo-filesystem content
// once BOTH it and the pseudo roots are resolved through symlinks. The textual
// isPseudoFsPath alone is not spelling-independent: a pseudo root reached
// through a symlinked ancestor — the tests stub one under macOS /tmp, itself a
// link to /private/tmp — is reported by the kernel under the canonical parent,
// so a resolved candidate and a textually spelled root would never match.
//
// The per-directory walk skip keeps the textual form so a walk pays no syscall
// per directory; the callers that must be spelling-independent — a search root
// (grepRootIsPseudo) and a symlink named as the target or selected in a walk
// (pseudoStreamed) — resolve here. A caller that already has the resolved form
// (grepTakesNativeArm) calls pseudoResolvedCovers instead of resolving twice. A
// path or root that cannot be resolved keeps its textual spelling.
func pseudoFsPathResolved(path string) bool {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		resolved = ""
	}
	return pseudoResolvedCovers(path, resolved)
}

// pseudoResolvedCovers reports whether path names pseudo-filesystem content,
// given its already-computed symlink-resolved form (empty when it could not be
// resolved). A caller that has resolved path once passes it here rather than
// resolving a second time.
func pseudoResolvedCovers(path, resolved string) bool {
	if isPseudoFsPath(path) {
		return true
	}
	if resolved == "" {
		return false
	}
	for _, root := range pseudoFsRoots {
		canon := root
		if r, rerr := filepath.EvalSymlinks(root); rerr == nil {
			canon = r
		}
		if pseudoRootCovers(root, canon, resolved) {
			return true
		}
	}
	return false
}

// isDevShm reports whether the path is /dev/shm or under it.
func isDevShm(path string) bool {
	return path == "/dev/shm" || strings.HasPrefix(path, "/dev/shm/")
}

// grepRootIsPseudo reports whether the walk root itself names pseudo-filesystem
// content, under any spelling: a search rooted there is a deliberate request to
// search that tree, and every regular file it reads is a stream whose descriptor
// must keep the nonblocking flag.
func grepRootIsPseudo(root string) bool {
	return pseudoFsPathResolved(root)
}

// grepReachesPseudoRoot reports whether a walk from the absolute directory
// dir would reach one of the pseudoFsRoots: dir is the filesystem root —
// every absolute path's ancestor — or a proper ancestor of one of them. A
// dir that is itself a pseudo root reaches nothing: it is searched, with
// each file's read bounded, rather than refused.
func grepReachesPseudoRoot(dir string) bool {
	dir = filepath.Clean(dir)
	for _, root := range pseudoFsRoots {
		if dir == string(filepath.Separator) || strings.HasPrefix(filepath.Clean(root), dir+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// grepMaxFileBytes bounds how much of one file a grep reads. A file is a
// stream as far as the reader is concerned — /proc/kcore presents as a
// regular file of ~128TB and /dev/zero as a size-0 source that never ends —
// so the read itself has to stop somewhere, and a file with more bytes than
// this is skipped the way a binary or unreadable one is (#4480). 16 MiB sits
// far above any file a text search reads whole while keeping one file's
// transient bytes a rounding error against the process's memory. A variable
// so a test can exercise the skip with a fixture-sized file.
var grepMaxFileBytes = 16 << 20

// grepRetainedBytes bounds the bytes of result lines a search retains across
// every file: an emitted line can be as long as the read cap, so a hundred
// matching lines of that shape retain gigabytes before the join doubles
// them. 8 MiB matches the tool output channel's own capture cap
// (cappedoutput.Buffer), so the search never retains more than the channel
// delivers anyway, and an ordinary search's output sits far below it. A
// variable so a test can exercise the cut with fixture-sized lines.
var grepRetainedBytes = 8 << 20

// errGrepFileTooLarge reports a source with more bytes than grepMaxFileBytes;
// the walk's unreadable-file handling skips the file and keeps walking.
var errGrepFileTooLarge = errors.New("file exceeds the grep read cap")

// grepStreamWindowBytes bounds one read of the over-cap streaming search: a
// file named as the target is searched window by window, never held whole.
// A variable so a test can force the window boundaries with a small file.
var grepStreamWindowBytes = 1 << 20

// grepCappedRead reads r until grepMaxFileBytes and reports errGrepFileTooLarge
// when more bytes remain, so an effectively-unbounded source costs one bounded
// read instead of the whole file.
func grepCappedRead(r io.Reader) ([]byte, error) {
	if f, ok := r.(*grepCtxFile); ok {
		return grepCappedReadFile(f.ctx, f.File)
	}
	data, over, err := readBounded(context.Background(), r, nil, int64(grepMaxFileBytes))
	if err != nil {
		return nil, err
	}
	if over {
		return nil, errGrepFileTooLarge
	}
	return data, nil
}

// grepCtxFile is the file grepAdmitFS hands back: the admitted descriptor
// plus the context its read must honor. The reader seams' signature is
// ctx-less (grepReadFileCapped), so the context travels with the file instead.
type grepCtxFile struct {
	*os.File
	ctx context.Context
}

// grepReadStallTimeout bounds how long one file's capped read may take: an
// admitted stream with no writer — an idle pty master, a device nobody
// feeds — would otherwise hold the read forever, because the byte cap only
// counts bytes that arrive (#4574 round 3, HIGH). Matches the 30s ordinary
// grep budget so the native bound is never the tighter one; the confined
// search's 10s caller deadline still cancels the read earlier.
var grepReadStallTimeout = 30 * time.Second

// errGrepStreamStalled reports a read that hit grepReadStallTimeout without
// finishing; the walk's unreadable-file handling skips the file and keeps
// walking.
var errGrepStreamStalled = errors.New("stream read stalled")

// grepCappedReadFile is grepCappedRead for a descriptor the runtime poller
// owns: the read arms a deadline that cancellation yanks to now, so a
// blocked stream read ends promptly either way. A regular file is not
// pollable — SetReadDeadline refuses it — and never blocks past its data,
// so it falls through to the plain capped read.
func grepCappedReadFile(ctx context.Context, f *os.File) ([]byte, error) {
	data, over, err := readBounded(ctx, f, f, int64(grepMaxFileBytes))
	if err != nil {
		return nil, err
	}
	if over {
		return nil, errGrepFileTooLarge
	}
	return data, nil
}

// readDeadlineSetter is the read-deadline seam of a pollable handle. *os.File
// implements it; an ordinary regular file's handle refuses a deadline, and an
// in-memory test filesystem's file does not implement it at all.
type readDeadlineSetter interface {
	SetReadDeadline(time.Time) error
}

// readBounded is the single bounded-read constructor every file read shares:
// it caps the bytes at limit, arms the stall deadline, and watches ctx — so a
// byte-bounded read is time-bounded and cancellable by construction, and no
// site can wire one without the others. f, when non-nil, is the pollable
// descriptor whose deadline is armed; r is what is read (f itself, or a
// limiter over it). overflow reports that the input held more than limit. A
// stall surfaces as errGrepStreamStalled and a cancellation as the context's
// error.
func readBounded(ctx context.Context, r io.Reader, f readDeadlineSetter, limit int64) (data []byte, overflow bool, err error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if f != nil {
		disarm := armStreamDeadline(ctx, f)
		defer disarm()
	}
	// A read that cannot take a deadline — an ordinary regular file refuses
	// SetReadDeadline — never fails for a cancellation on its own, so check ctx
	// before each read: a cancelled read must stop rather than finish and let
	// the caller write on a cancelled call (#4621 round 4, MEDIUM 1).
	data, err = io.ReadAll(io.LimitReader(ctxReadGuard{ctx: ctx, r: r}, limit+1))
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return nil, false, cerr
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return nil, false, errGrepStreamStalled
		}
		return nil, false, err
	}
	// io.ReadAll may return with the last read already satisfied before ctx was
	// cancelled; a successful read of a cancelled call is still no data.
	if cerr := ctx.Err(); cerr != nil {
		return nil, false, cerr
	}
	return data, int64(len(data)) > limit, nil
}

// ctxReadGuard fails a read once ctx is done, so a read that cannot arm a
// deadline still stops promptly on cancellation. A context that can never be
// cancelled reads straight through.
type ctxReadGuard struct {
	ctx context.Context
	r   io.Reader
}

func (g ctxReadGuard) Read(p []byte) (int, error) {
	if err := g.ctx.Err(); err != nil {
		return 0, err
	}
	return g.r.Read(p)
}

// armStreamDeadline arms f's read deadline for grepReadStallTimeout, watched
// by ctx: cancellation yanks the deadline to now, so a blocked read ends
// promptly either way. A descriptor the runtime poller does not own — the
// ordinary blocking regular file, an in-memory test handle — refuses the
// deadline and arms nothing; such a read never blocks past its data. The
// returned disarm clears the deadline and stops the watcher.
func armStreamDeadline(ctx context.Context, f readDeadlineSetter) (disarm func()) {
	if err := f.SetReadDeadline(time.Now().Add(grepReadStallTimeout)); err != nil {
		return func() {}
	}
	watched := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			// Yank the deadline: the poller wakes the blocked read with a
			// deadline error, which the caller maps back to ctx.
			_ = f.SetReadDeadline(time.Now())
		case <-watched:
		}
	}()
	return func() {
		_ = f.SetReadDeadline(time.Time{})
		close(watched)
	}
}

// readIgnoreFileBytes reads up to limit bytes of an ignore file with the
// same deadline-and-cancellation treatment the search reads have: an
// admitted regular stream that never becomes readable — /proc/kmsg behind a
// .gitignore symlink — would otherwise park the read on the runtime poller
// with nothing bounding the wait (#4574 round 8). A stall surfaces as
// errGrepStreamStalled, which readIgnoreFile's unreadable-skip class
// already answers; a cancellation maps to itself there.
func readIgnoreFileBytes(f fs.File, limit int64) ([]byte, error) {
	ctx := context.Background()
	var deadline readDeadlineSetter
	if cf, ok := f.(*grepCtxFile); ok {
		ctx, deadline = cf.ctx, cf.File
	}
	// Cap the reader at limit BEFORE readBounded: readBounded peeks one byte
	// past its limit, so without this an ignore file supplying exactly limit
	// bytes and then stalling would block that peek until the stall deadline,
	// and readIgnoreFile would swallow the stall as unreadable rather than make
	// its over-cap refusal (#4621 round 2, M5). The caller charges its budget
	// from len(data), so it still sees the exactly-limit read and refuses.
	data, _, err := readBounded(ctx, io.LimitReader(f, limit), deadline, limit)
	if err != nil {
		return nil, err
	}
	return data, nil
}

// grepReadFileCapped reads one file of a grep walk through fsys, bounded by
// grepMaxFileBytes. It is the default of both arms' reader seams, so a test
// stubbing a seam replaces the failure it injects, not the cap.
func grepReadFileCapped(fsys fs.FS, name string) ([]byte, error) {
	f, err := fsys.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return grepCappedRead(f)
}

// grepAdmitFS is the filesystem the off arm's grep walk reads through: it
// answers Open itself with a nonblocking, type-checked open of the file
// under root, following symlinks as the off arm always has, so a FIFO or
// socket entry — or a device reached during a walk — is refused instead of
// blocking the open until a peer appears (#4574 round 1's HIGH finding: a
// readerless FIFO hung a path=/ search indefinitely, because no context
// check can interrupt a blocked open). Everything else — ReadDir, Stat, the
// listing budgets — stays the wrapped filesystem's job.
type grepAdmitFS struct {
	fs.FS
	// root is the absolute directory the wrapped filesystem is rooted at; a
	// direct open needs it because os.DirFS's own Open is blocking.
	root string
	// ctx is checked before an open: this layer replaces cancelFS's Open for
	// reads, so it inherits that check.
	ctx context.Context
	// admitDevice lets the search's own named target be a device, which is
	// still read, bounded by grepMaxFileBytes. Naming /dev/zero is a
	// deliberate request; a FIFO or socket is never admitted, deliberate or
	// not, because reading one needs a peer that may never appear.
	admitDevice bool
	// rootPseudo reports whether the walk root itself resolves inside a
	// pseudo root: every file this search opens is a pseudo-rooted stream
	// then, so each open keeps the nonblocking flag without resolving the
	// file's own path.
	rootPseudo bool
}

func (f grepAdmitFS) Open(name string) (fs.File, error) {
	if err := f.ctx.Err(); err != nil {
		return nil, err
	}
	if !fs.ValidPath(name) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrInvalid}
	}
	full := filepath.Join(f.root, filepath.FromSlash(name))
	file, err := openRegularFollow(full, f.admitDevice, f.pseudoStreamed(full))
	if err != nil {
		return nil, err
	}
	return &grepCtxFile{File: file, ctx: f.ctx}, nil
}

// pseudoStreamed reports whether full names a file whose resolved path sits
// inside a pseudo root — the walk root already does, or the leaf is a
// symlink alias into one. Such a file is a stream that can block in read(2)
// although it stats regular (/proc/kmsg), so its descriptor must keep
// O_NONBLOCK for the capped read's deadline to reach it (#4574 round 4).
func (f grepAdmitFS) pseudoStreamed(full string) bool {
	if f.rootPseudo {
		return true
	}
	if info, err := os.Lstat(full); err != nil || info.Mode()&os.ModeSymlink == 0 {
		return false
	}
	return pseudoFsPathResolved(full)
}

// ReadDir and Stat forward to the wrapped filesystem rather than letting
// fs.ReadDir fall back to Open plus the directory's own ReadDir — the same
// trap boundedDirFS.Stat documents for its own embedding: the fallback would
// bypass boundedDirFS's chunked, budgeted listing, and a directory large
// enough to matter would materialize whole before any budget could refuse.
func (f grepAdmitFS) ReadDir(name string) ([]fs.DirEntry, error) {
	return fs.ReadDir(f.FS, name)
}

func (f grepAdmitFS) Stat(name string) (fs.FileInfo, error) {
	return fs.Stat(f.FS, name)
}

// grepTakesNativeArm reports whether the resolved grep target must take the
// native walk rather than ripgrep, whatever rg would do with it. ripgrep has
// no per-file read bound of its own: --max-filesize is metadata-based, so a
// stream that stats small (a FIFO, /proc/kmsg) is searched to its end, and rg
// ignores the flag outright for a file named on its command line. The
// targets that must not reach it: a search root that reaches or sits inside
// a pseudo-filesystem root (/proc/kcore alone presents as a ~128TB regular
// file, #4480), a named non-regular file (rg would block on a FIFO, stream a
// device), and a named file over the read cap (the native arm skips it, as
// both arms skip an oversized file found in a walk).
func grepTakesNativeArm(dir string) bool {
	// Resolve the target once and reuse it for both spelling-independent tests: a
	// search root that reaches or sits inside a pseudo-filesystem root. A symlink
	// alias can spell pseudo content as an ordinary path — /tmp/proc-alias ->
	// /proc — so the CONTENT case needs the resolved form
	// (pseudoResolvedCovers), and a target that resolves to an ANCESTOR of a
	// pseudo root needs it too (grepReachesPseudoRoot). Resolution walks
	// ancestors and leaf alike and needs no permission beyond stat.
	resolved, rerr := filepath.EvalSymlinks(dir)
	if pseudoResolvedCovers(dir, resolved) || grepReachesPseudoRoot(dir) {
		return true
	}
	if rerr == nil && grepReachesPseudoRoot(resolved) {
		return true
	}
	info, err := os.Stat(dir)
	if err != nil || info.IsDir() {
		return false
	}
	return !info.Mode().IsRegular() || info.Size() > int64(grepMaxFileBytes)
}

// sortPathStat is the stat the glob result ordering runs on; a variable so
// tests can observe how many times each path is stat'ed.
var sortPathStat = os.Stat

// sortPathsByMtimeDesc sorts paths newest-modification-first, ties broken by
// path. Shared by the off and sandboxed glob so their ordering is identical.
//
// Every path is stat'ed once up front rather than from inside the comparator,
// which stat'ed O(n log n) times and left a large result set sorting for
// seconds with nothing watching ctx. The stat loop checks ctx between paths,
// so a cancelled glob stops here too and says so instead of handing back a
// half-ordered list.
func sortPathsByMtimeDesc(ctx context.Context, paths []string) error {
	type dated struct {
		path     string
		mod      time.Time
		modKnown bool
	}
	entries := make([]dated, len(paths))
	for i, p := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries[i] = dated{path: p}
		if info, err := sortPathStat(p); err == nil {
			entries[i].mod, entries[i].modKnown = info.ModTime(), true
		}
	}
	compareDated := func(a, b dated) int {
		// A path whose stat failed has no modification time to order by, so
		// it falls back to path order — as it did when the comparator stat'ed.
		if a.modKnown && b.modKnown {
			if c := b.mod.Compare(a.mod); c != 0 {
				return c
			}
		}
		return cmp.Compare(a.path, b.path)
	}
	slices.SortStableFunc(entries, compareDated)
	for i, e := range entries {
		paths[i] = e.path
	}
	return nil
}
