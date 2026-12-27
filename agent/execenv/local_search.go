package execenv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/searchresult"
)

// ListDirectory returns the entries under path (resolved relative to RootDir),
// recursing up to depth levels (depth <= 0 is treated as 1). Entries are sorted
// by name within each directory, nested names are prefixed with their relative
// path, and file sizes are populated.
func (e *LocalExecutionEnvironment) ListDirectory(path string, depth int) ([]DirEntry, error) {
	return e.listDirectory(path, depth, false)
}

// ListVisibleDirectory is ListDirectory without dot entries. It never reads
// a dot directory, so a large .git beneath path costs it nothing.
func (e *LocalExecutionEnvironment) ListVisibleDirectory(path string, depth int) ([]DirEntry, error) {
	return e.listDirectory(path, depth, true)
}

func (e *LocalExecutionEnvironment) listDirectory(path string, depth int, visibleOnly bool) ([]DirEntry, error) {
	if depth <= 0 {
		depth = 1
	}
	if sfs := e.sandbox(); sfs != nil {
		defer sfs.release()
		// Sandboxed: fd-anchored recursive walk (each subdir re-opened beneath its
		// parent fd with O_NOFOLLOW; masked entries skipped; symlinks not followed).
		return sfs.listDir("list_dir", e.resolve(path), depth, visibleOnly)
	}
	root := e.resolve(path)
	var out []DirEntry
	if err := listDirWalk(context.Background(), root, "", depth, &out, nil, visibleOnly); err != nil {
		return nil, err
	}
	return out, nil
}

// ListDirectoryWithBudget implements DirListBudgeter: ListDirectory as a
// context-aware, budgeted page/walk. The walk stops once it has collected
// enough entries to answer the page the budget was built for (#2375) — or
// when the budget's bounds refuse — rather than enumerating the whole
// requested subtree; a cancelled context aborts it. Depth is clamped to
// MaxListDirDepth. What the walk collected is returned whole; slicing it
// into the rendered page is the caller's.
func (e *LocalExecutionEnvironment) ListDirectoryWithBudget(ctx context.Context, path string, depth int, budget *DirListBudget) ([]DirEntry, error) {
	if budget == nil {
		return nil, errors.New("list_dir requires a budget: pass execenv.NewDirListBudget(offset, limit, charBudget)")
	}
	if depth <= 0 {
		depth = 1
	}
	depth = min(depth, MaxListDirDepth)
	if sfs := e.sandbox(); sfs != nil {
		defer sfs.release()
		// Sandboxed: fd-anchored recursive walk (each subdir re-opened beneath
		// its parent fd with O_NOFOLLOW; masked entries skipped; symlinks not
		// followed) under the same bounds.
		return sfs.listDirBudgeted(ctx, "list_dir", e.resolve(path), depth, budget)
	}
	root := e.resolve(path)
	var out []DirEntry
	if err := listDirWalk(ctx, root, "", depth, &out, budget, false); err != nil {
		return nil, err
	}
	return out, nil
}

// Glob returns absolute paths matching pattern (doublestar syntax) under
// basePath, which defaults to RootDir and is resolved relative to RootDir when
// not absolute. Results are sorted by modification time, newest first, with
// ties broken by path.
//
// Dotfiles/dirs (.git, .claude/worktrees/x, ...) and gitignored paths are
// excluded by default, matching grepNative's long-standing hidden-file skip
// plus new .gitignore awareness; pass includeIgnored(true) to restore them.
//
// The walk is bounded by ctx: cancelling it aborts an in-flight glob and
// returns ctx's error. It is also bounded by cycle detection — it will not
// list a directory that is the same file as one of its own ancestors — so a
// `**` pattern over a tree that links back into itself still terminates while
// a directory symlink that points elsewhere is followed and matched normally.
// (The sandboxed walk is stricter: it never follows a symlink at all, which is
// a policy boundary rather than a termination measure.)
func (e *LocalExecutionEnvironment) Glob(ctx context.Context, pattern string, basePath string, includeIgnored ...bool) ([]string, error) {
	matches, _, err := e.GlobWithExclusions(ctx, pattern, basePath, len(includeIgnored) > 0 && includeIgnored[0])
	return matches, err
}

// globBaseFS opens the filesystem the off-sandbox glob walks, rooted at the
// resolved base directory; a variable so tests can drive the exported entry
// point over a filesystem they control. budget is threaded through so a
// bounded implementation can charge what it reads while listing, and ctx down
// to boundedDirFS so its chunk loop can observe cancellation.
var globBaseFS = func(ctx context.Context, dir string, budget *GlobBudget) fs.FS {
	return boundedDirFS{FS: os.DirFS(dir), budget: budget, ctx: ctx}
}

// GlobWithBudget implements GlobBudgeter: same matching as Glob, but the
// caller supplies budget and reads what the call had to cut off it once the
// call returns (see GlobBudget.TruncatedAt), rather than being refused a
// truncated listing outright the way GlobWithExclusions is.
func (e *LocalExecutionEnvironment) GlobWithBudget(ctx context.Context, pattern string, basePath string, includeIgnored bool, budget *GlobBudget) ([]string, int, error) {
	if budget == nil {
		return nil, 0, errors.New("glob requires a budget: pass execenv.NewGlobBudget() or call GlobWithExclusions for an internally budgeted call")
	}
	patterns, err := expandSearchPattern(pattern)
	if err != nil {
		return nil, 0, err
	}
	base := strings.TrimSpace(basePath)
	if base == "" {
		base = e.RootDir
	}
	if !filepath.IsAbs(base) {
		base = filepath.Join(e.RootDir, base)
	}
	if sfs := e.sandbox(); sfs != nil {
		defer sfs.release()
		// Sandboxed: the base is policy-checked and the walk refuses symlink
		// traversal (no out-of-root match) and drops masked matches.
		return sfs.globCached(ctx, "glob", base, pattern, includeIgnored, budget, e.ignoreMatcherCacheFor())
	}
	fsys := cancelFS{ctx: ctx, fsys: globBaseFS(ctx, base, budget)}
	var ignores *ignoreSet
	if !includeIgnored {
		// No masking concept off the sandboxed path: no-op skip.
		var err error
		ignores, err = loadIgnoreSetCached(ctx, fsys, nil, budget, ignoreScopeForPatterns(patterns), base, e.ignoreMatcherCacheFor())
		if err != nil {
			return nil, 0, err
		}
	}
	abs, excluded, err := globExpandedMatches(ctx, fsys, base, patterns, includeIgnored, ignores, budget, nil)
	if err != nil {
		return nil, 0, err
	}
	if err := sortPathsByMtimeDesc(ctx, abs); err != nil {
		return nil, 0, err
	}
	return abs, excluded, nil
}

// GlobWithExclusions is Glob's exclusion-reporting core: same matching as
// Glob, but it also reports how many candidate matches the default
// dotfile/gitignore exclusion dropped, so a fully-filtered result can be told
// apart from a genuinely empty one (see the "silent-empty is the enemy" global
// constraint). The count never includes matches dropped by sandbox masking —
// that's a separate security boundary, not something to describe to the caller
// as "gitignored".
//
// The budget backing this call belongs to GlobWithExclusions alone, so a
// caller here has no way to learn a listing was cut short: a truncation
// comes back as an error rather than a plausible-looking short list. A
// caller that wants the partial list uses GlobWithBudget with its own budget
// instead.
func (e *LocalExecutionEnvironment) GlobWithExclusions(ctx context.Context, pattern string, basePath string, includeIgnored bool) ([]string, int, error) {
	budget := NewGlobBudget()
	matches, excluded, err := e.GlobWithBudget(ctx, pattern, basePath, includeIgnored, budget)
	if err != nil {
		return nil, 0, err
	}
	if truncatedAt := budget.TruncatedAt(); truncatedAt > 0 {
		return nil, 0, fmt.Errorf("glob matched more than %d candidates, the cap for one call, so the result would have been incomplete: narrow the pattern or its base directory, or call GlobWithBudget with a budget to get the partial list", truncatedAt)
	}
	return matches, excluded, nil
}

// DefaultGrepMaxResults is the result cap Grep applies when the caller's
// maxResults is <= 0. The grep tool's schema advertises this same default
// and its pin test asserts the advertised number against this constant.
const DefaultGrepMaxResults = 100

// Grep searches for pattern under path (defaulting to RootDir), using ripgrep
// when available and falling back to a native Go regex search otherwise.
// globFilter restricts which files are searched, caseInsensitive enables
// case-insensitive matching, and maxResults caps the output (default 100).
// outputMode selects the result format: "files_with_matches", "count", or
// matching lines otherwise.
// resolveGrepDir resolves a grep path argument against the environment root: a
// blank path means the root, and a relative path is joined under it. It is the
// pure directory-resolution core shared by Grep's ripgrep and native-fallback arms.
func resolveGrepDir(path, rootDir string) string {
	dir := strings.TrimSpace(path)
	if dir == "" {
		dir = rootDir
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(rootDir, dir)
	}
	return dir
}

// buildRipgrepArgs builds the ripgrep argument vector for a Grep call. It is the
// pure arg-construction core: a fixed no-heading / no-color prefix, then exactly
// one output-mode flag (files-with-matches / count / line-number), then a NUL
// path delimiter and the per-file size cap, then optional case-insensitivity
// and glob filter, then the trailing pattern and directory.
func buildRipgrepArgs(outputMode string, caseInsensitive bool, globFilter, pattern, dir string, contextLines int) []string {
	filters := []string(nil)
	if strings.TrimSpace(globFilter) != "" {
		filters = []string{globFilter}
	}
	return buildRipgrepArgsWithFilters(outputMode, caseInsensitive, filters, pattern, dir, contextLines)
}

func buildRipgrepArgsWithFilters(outputMode string, caseInsensitive bool, globFilters []string, pattern, dir string, contextLines int) []string {
	// --line-buffered flushes each matching record so a timeout can keep the
	// complete ones. rgCapture cancels rg once the retained cap and its tail
	// window have arrived, bounding the extra flush cost on large match streams.
	args := []string{"--no-heading", "--color", "never", "--line-buffered"}
	switch outputMode {
	case "files_with_matches":
		args = append(args, "--files-with-matches")
	case "count":
		args = append(args, "--count")
	default:
		args = append(args, "--line-number")
	}
	// --null ends each path with a NUL in place of its ":" or "-" (or line
	// ending), so ripgrepOutputLines can find the whole path even when the
	// name holds a newline.
	// --max-filesize mirrors the native reader's per-file cap: rg skips a
	// file whose size already exceeds it, exactly as grepCappedRead stops and
	// the walk skips the file, so an oversized file is treated the same with
	// and without ripgrep.
	args = append(args, "--null", "--max-filesize", strconv.Itoa(grepMaxFileBytes))
	args = append(args, ripgrepIgnoreArgs(dir)...)
	if caseInsensitive {
		args = append(args, "-i")
	}
	for _, globFilter := range globFilters {
		if strings.TrimSpace(globFilter) != "" {
			args = append(args, "-g", globFilter)
		}
	}
	// -C (context lines) only has an effect on content output: files-with-matches
	// and count report per-file, not per-line, so surrounding lines have nothing
	// to attach to there.
	if contextLines > 0 && (outputMode == "" || outputMode == "content") {
		args = append(args, "-C", strconv.Itoa(contextLines))
	}
	// A literal "--" ends rg's option parsing, so a pattern that itself looks
	// like a flag (e.g. "--font-size-body") is treated as the positional search
	// string instead of being parsed (and silently mishandled) as an option.
	args = append(args, "--", pattern, dir)
	return args
}

// ripgrepIgnoreArgs keeps the ignore file that hides a session directory from
// git (sandbox.InUserTempDir) out of a search in it. The native walks read no
// ignore file above their base.
func ripgrepIgnoreArgs(dir string) []string {
	if sandbox.InUserTempDir(dir) {
		return []string{"--no-ignore-parent"}
	}
	return nil
}

// Grep searches path for pattern, honoring the glob filter, case
// sensitivity, result cap, output mode, and context window the caller asked
// for.
func (e *LocalExecutionEnvironment) Grep(ctx context.Context, pattern string, path string, globFilter string, caseInsensitive bool, maxResults int, outputMode string, contextLines ...int) (string, error) {
	res, err := e.GrepStructured(ctx, pattern, path, globFilter, caseInsensitive, maxResults, outputMode, contextLines...)
	return res.Text, err
}

// GrepStructured runs Grep and returns both the formatted text output and the
// exact structured rows captured before path formatting.
func (e *LocalExecutionEnvironment) GrepStructured(ctx context.Context, pattern string, path string, globFilter string, caseInsensitive bool, maxResults int, outputMode string, contextLines ...int) (StructuredGrepResult, error) {
	globFilters, err := expandGrepFilter(globFilter)
	if err != nil {
		return StructuredGrepResult{}, err
	}
	// One budget bounds the whole search across both the rg subprocess and the
	// native directory walk. Best-effort disclosure helpers on the rg arm still
	// check the caller's ctx so an expired search budget omits the note rather
	// than failing a completed search.
	timeout := e.effectiveGrepTimeout(defaultGrepTimeout)
	grepCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ctxLines := grepContextLines(contextLines)
	dir := resolveGrepDir(path, e.RootDir)

	if sfs := e.sandbox(); sfs != nil {
		defer sfs.release()
		// Sandboxed sessions always use the denylist-aware, symlink-refusing native
		// walk, EVEN when ripgrep is present. The rg subprocess is still UNCONFINED
		// in M2 — only its base is policy-checked, so it would read masked/denylisted
		// descendants under an allowed base (e.g. ~/.ssh when the base is $HOME in
		// read-only). Its kernel wrapping is M3 defense-in-depth, not something to
		// rely on here: correctness over speed for a sandboxed session. grepNative
		// policy-checks the base itself and skips masked subtrees.
		res, err := sfs.grepNativeStructured(grepCtx, pattern, dir, globFilter, caseInsensitive, maxResults, outputMode, ctxLines, nil, e.ignoreMatcherCacheFor(), e.RootDir)
		return finishNativeGrep(ctx, outputMode, res, err)
	}

	// Targets ripgrep cannot bound never reach it (see grepTakesNativeArm);
	// the native walk applies the pseudo-root skip and the per-file read cap.
	if grepTakesNativeArm(dir) {
		res, err := e.grepNativeSkippingStructured(grepCtx, pattern, dir, globFilter, caseInsensitive, maxResults, outputMode, ctxLines, nil, e.RootDir)
		return finishNativeGrep(ctx, outputMode, res, err)
	}
	rg, err := e.findExecutable("rg")
	if err != nil {
		// Fallback to native Go regex search when ripgrep is absent
		res, err := e.grepNativeSkippingStructured(grepCtx, pattern, dir, globFilter, caseInsensitive, maxResults, outputMode, ctxLines, nil, e.RootDir)
		return finishNativeGrep(ctx, outputMode, res, err)
	}

	args := buildRipgrepArgsWithFilters(outputMode, caseInsensitive, globFilters, pattern, dir, ctxLines)

	if maxResults <= 0 {
		maxResults = DefaultGrepMaxResults
	}
	// ExecArgv, not ExecCommand: ripgrep gets a real argument vector, so no
	// shell ever parses the pattern, directory, or glob filter. The old
	// ExecCommand string rendered each token with shellquote.Literal (POSIX
	// single quoting), but on Windows ExecCommand runs the line through
	// cmd.exe, which treats a single quote as ordinary text and offers no
	// reliable way to neutralize '&' or '%'. A pattern like "foo&whoami" or
	// "%VAR%" therefore stayed live there. Portable and shell-free beats
	// platform-specific quoting: with argv in hand there is nothing to
	// escape on any platform.
	filesOnly := outputMode == "files_with_matches"
	oneFile := grepTargetsOneFile(dir)
	// Bound ripgrep's stdout at the capture itself, then parse the bounded bytes
	// with the same formatter the native arm's lines go through, so the result
	// keeps ripgrep's own exclusion rules by construction (rgCapture).
	capture := newRgCapture(dir, filesOnly, grepRetainedBytes)
	capture.oneFile = oneFile
	capture.hasMatch = func(records string) bool {
		return ripgrepEntriesUsable(ripgrepOutputEntries(records, dir, e.RootDir, oneFile, outputMode), outputMode)
	}
	// Stop rg once the retained cap plus tail window are in hand and retained
	// output holds a complete match, instead of letting a huge match stream
	// pay line-buffered flush costs scanning the rest of the tree.
	matchCtx, cancelMatch := context.WithCancel(grepCtx)
	defer cancelMatch()
	capture.stop = cancelMatch
	res, err := e.execPreparedCommandStdout(matchCtx, e.commands().Argv(rg, args...), max(1, int(timeout.Milliseconds())), e.RootDir, nil, capture)
	if cerr := ctx.Err(); cerr != nil {
		return StructuredGrepResult{}, cerr
	}
	capped := capture.capped()
	partial, completed := grepRgOutcome(err, res.TimedOut, capped)
	if completed {
		if partial {
			head := capture.partialHead(filesOnly, oneFile)
			entries := ripgrepOutputEntries(head, dir, e.RootDir, oneFile, outputMode)
			if !ripgrepEntriesUsable(entries, outputMode) {
				if joined, ok := capture.partialContiguous(filesOnly, oneFile); ok {
					entries = ripgrepOutputEntries(joined, dir, e.RootDir, oneFile, outputMode)
				}
				if !ripgrepEntriesUsable(entries, outputMode) {
					if tail := capture.partialWindow(filesOnly, oneFile); tail != "" {
						if tailEntries := ripgrepOutputEntries(tail, dir, e.RootDir, oneFile, outputMode); ripgrepEntriesUsable(tailEntries, outputMode) {
							entries = tailEntries
						}
					}
				}
			}
			kept := entries[:min(len(entries), maxResults)]
			if !ripgrepEntriesUsable(kept, outputMode) {
				return StructuredGrepResult{Text: grepTimeoutNoRowsSummary}, err
			}
			var notes []string
			if capture.total > capture.capBytes {
				notes = append(notes, grepRetainedTruncationNote())
			}
			notes = appendGrepTruncationNote(notes, len(entries), maxResults)
			notes = append(notes, searchresult.GrepTimeoutNote)
			if cerr := ctx.Err(); cerr != nil {
				return StructuredGrepResult{}, cerr
			}
			return formatRipgrepResult(entries, notes, maxResults, true), nil
		}
		// Keep the first maxResults lines. In content mode that counts context
		// lines and "--" separators too, which is what the grep tool's
		// max_results promises ("lines, file paths, or count entries by output
		// mode", tool.DefGrep) and what the native scan counts, so with
		// context_lines a cut can fall inside a match's context.
		view := capture.view(filesOnly)
		// A capture that left nothing out holds the stream in two pieces: the
		// head, and the tail's records, which are the stream's own final ones
		// whenever the cap fell on a record boundary (wholeStream). Parsing them
		// together keeps a record the cap landed on whole instead of losing it to
		// the tail note it does not need — nothing was omitted.
		source := view.head
		if whole := view.wholeStream(); whole != "" {
			source = whole
		}
		entries := ripgrepOutputEntries(source, dir, e.RootDir, oneFile, outputMode)
		if capped && !ripgrepEntriesUsable(entries, outputMode) {
			if tail := capture.partialWindow(filesOnly, oneFile); tail != "" {
				if tailEntries := ripgrepOutputEntries(tail, dir, e.RootDir, oneFile, outputMode); ripgrepEntriesUsable(tailEntries, outputMode) {
					entries = tailEntries
				}
			}
		}
		var notes []string
		retained := view.omitted > 0 || capped
		if retained {
			// The capture left bytes out; the note discloses that exactly as the
			// native arm's retained-output budget does, and the stream's last
			// records ride in the same note so the model still sees how the
			// matches end — never as rows past maxResults.
			notes = append(notes, grepRetainedTruncationNote())
		}
		// The tail is shown whenever the cap did something to the stream: it left
		// bytes out, or it cut a tail record at its slot. Gating on the omission
		// alone lost the tail of a boundary-ending cap that omitted nothing, with
		// no disclosure at all.
		if view.omitted > 0 || view.cut > 0 {
			if tail := rgTailNote(view, capped); tail != "" {
				notes = append(notes, tail)
			}
		}
		notes = appendGrepTruncationNote(notes, len(entries), maxResults)
		// rg skips over-cap files by --max-filesize without a trace in its
		// output, so the same omission note the native walk's finishWalk
		// composes is composed here, from ripgrep's own views of the tree.
		oversized, cerr := bestEffortCount(ctx, func() (int, error) {
			return e.grepRgOversizeCount(grepCtx, rg, dir, globFilters)
		})
		if cerr != nil {
			return StructuredGrepResult{}, cerr
		}
		notes = grepOmissionNotes(notes, "", oversized, 0)
		if err := ctx.Err(); err != nil {
			return StructuredGrepResult{}, err
		}
		truncated := retained || view.cut > 0 || len(entries) > maxResults || oversized > 0
		return formatRipgrepResult(entries, notes, maxResults, truncated), nil
	}
	// Exit code 1 means "no matches" for rg.
	if res.ExitCode == 1 && res.exitStatusKnown && !capped {
		// A directory whose only matching files were over-cap was not
		// searched to its end: the empty says so rather than reading as
		// "genuinely no matches".
		oversized, cerr := bestEffortCount(ctx, func() (int, error) {
			return e.grepRgOversizeCount(grepCtx, rg, dir, globFilters)
		})
		if cerr != nil {
			return StructuredGrepResult{}, cerr
		}
		if err := ctx.Err(); err != nil {
			return StructuredGrepResult{}, err
		}
		// The native walk knows how many paths the default exclusions
		// skipped, so the rg arm asks the same engine for its own view.
		// ripgrep's ignore rules differ (it honors .ignore and global
		// excludes, and needs a git repository for .gitignore), so a count
		// from rg's listings would not read the same as the fallback's.
		ignored, ierr := bestEffortCount(ctx, func() (int, error) {
			return e.countNativeExcluded(grepCtx, dir, globFilters)
		})
		if ierr != nil {
			return StructuredGrepResult{}, ierr
		}
		notes := grepOmissionNotes(nil, "", oversized, ignored)
		if len(notes) > 0 {
			return StructuredGrepResult{Text: searchresult.WithNotes("", notes...), Truncated: oversized > 0}, nil
		}
		return StructuredGrepResult{Truncated: oversized > 0}, nil
	}
	// Non-timeout failures show a bounded one-line summary, never rg's raw
	// NUL-framed stdout. The original error stays intact for typed inspection.
	return StructuredGrepResult{Text: grepFailureSummary(res.Stderr, err)}, err
}

const grepTimeoutNoRowsSummary = "grep timed out before returning a complete match; narrow path or glob_filter"

// finishNativeGrep applies the timeout result rule to an ordinary Grep native
// dispatch: usable emitted rows become a successful partial result, while an
// expired search with no usable row keeps its deadline error and short summary.
func finishNativeGrep(callerCtx context.Context, outputMode string, res StructuredGrepResult, err error) (StructuredGrepResult, error) {
	if cerr := callerCtx.Err(); cerr != nil {
		return StructuredGrepResult{}, cerr
	}
	if err == nil {
		return res, nil
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		return res, err
	}
	if !grepRowsUsable(res.Rows, outputMode) {
		return StructuredGrepResult{Text: grepTimeoutNoRowsSummary}, err
	}
	res.Text = appendGrepNote(res.Text, searchresult.GrepTimeoutNote)
	res.Truncated = true
	return res, nil
}

// usableGrepRow reports whether a retained row is a complete match for the
// requested output mode rather than a context, separator or partial record.
func usableGrepRow(row StructuredGrepRow, outputMode string) bool {
	if row.Path == "" {
		return false
	}
	switch outputMode {
	case "files_with_matches":
		return true
	case "count":
		return row.Count > 0
	default:
		return row.Line > 0 && !row.IsContext
	}
}

func grepRowsUsable(rows []StructuredGrepRow, outputMode string) bool {
	return slices.ContainsFunc(rows, func(row StructuredGrepRow) bool {
		return usableGrepRow(row, outputMode)
	})
}

func ripgrepEntriesUsable(entries []ripgrepEntry, outputMode string) bool {
	return slices.ContainsFunc(entries, func(ent ripgrepEntry) bool {
		return ent.hasRow && usableGrepRow(ent.row, outputMode)
	})
}

// appendGrepNote keeps existing notes and appends note as the last one.
func appendGrepNote(text, note string) string {
	entries, notes := searchresult.Split(text)
	if notes == "" {
		return searchresult.WithNotes(entries, note)
	}
	return searchresult.WithNotes(entries, notes, note)
}

func formatRipgrepResult(entries []ripgrepEntry, notes []string, maxResults int, truncated bool) StructuredGrepResult {
	kept := entries[:min(len(entries), maxResults)]
	lines := make([]string, len(kept))
	rows := make([]StructuredGrepRow, 0, len(kept))
	for i, ent := range kept {
		lines[i] = ent.line
		if ent.hasRow {
			row := ent.row
			row.Path = strings.Clone(row.Path)
			row.Text = strings.Clone(row.Text)
			rows = append(rows, row)
		}
	}
	text := strings.Join(lines, "\n")
	if len(notes) > 0 {
		text = searchresult.WithNotes(text, notes...)
	}
	return StructuredGrepResult{Text: text, Rows: rows, Truncated: truncated}
}

func appendGrepTruncationNote(notes []string, entryCount, maxResults int) []string {
	if entryCount > maxResults {
		return append(notes, grepTruncationNote(maxResults))
	}
	return notes
}

// grepRgOutcome classifies the rg wait result. A reported deadline keeps the
// timeout path even if the capture hit its cap while draining; capture-initiated
// cancellation is recovered only when no different command error was reported,
// so genuine child failures remain failures.
func grepRgOutcome(err error, timedOut, capped bool) (partial, completed bool) {
	partial = timedOut && errors.Is(err, context.DeadlineExceeded)
	completed = err == nil || partial || (capped && errors.Is(err, context.Canceled))
	return partial, completed
}

// grepContextLines is the context window an optional contextLines argument
// asks for: its first value when positive, else 0.
func grepContextLines(contextLines []int) int {
	if len(contextLines) > 0 && contextLines[0] > 0 {
		return contextLines[0]
	}
	return 0
}

// bestEffortCount reads one disclosure count for the search's omission notes.
// A count that failed without the search's cancellation is no note: the
// disclosure is best-effort and must not assert a count it could not obtain —
// a failed listing is not an empty one — so it reads as zero; a count that
// failed because the search was cancelled reports the cancellation instead.
func bestEffortCount(ctx context.Context, count func() (int, error)) (int, error) {
	n, err := count()
	if err != nil {
		if cancelErr := ctx.Err(); cancelErr != nil {
			return 0, cancelErr
		}
		return 0, nil
	}
	return n, nil
}

// grepRgOversizeCount reports how many candidate files ripgrep leaves out of
// a directory search by --max-filesize, so the rg arm can disclose the same
// omissions the native walk's finishWalk does. One --files listing names the
// candidates rg would search, its ignore rules included, and each named path
// is then stat'd: a path over the read cap is one rg skips. That is the same
// set the two-listing form computed — rg's --max-filesize skips exactly the
// files whose size exceeds the cap — from one tree walk instead of two, and
// it keeps the count rg's own view of the tree rather than a guess about
// which files it would search. A named file never needs the count (an
// over-cap one routes to the native arm), a cancelled search reports its
// cancellation, and a failed listing or a path that vanished between listing
// and stat returns none: the disclosure is best-effort and never fails the
// search it describes.
func (e *LocalExecutionEnvironment) grepRgOversizeCount(ctx context.Context, rg, dir string, globFilters []string) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if grepTargetsOneFile(dir) {
		return 0, nil
	}
	return e.grepRgListFiles(ctx, rg, dir, globFilters)
}

// grepRgListFiles counts the files one rg --files listing of dir names that
// exceed the read cap, the set the search itself skips by --max-filesize.
// --null keeps the paths separable; they are stat'd as they stream through
// and only the count is kept, so a listing of any size is never retained.
// rg exits 1 for a listing that found no file, so both 0 and 1 are a
// listing's answers; anything else is a failure, which propagates so the
// caller suppresses the note rather than deriving a count from a half-read
// listing, while a cancellation is the search's error to report. A path that
// vanished between the listing and its stat is not over the cap: it is no
// longer a candidate, and a best-effort disclosure must not count it.
func (e *LocalExecutionEnvironment) grepRgListFiles(ctx context.Context, rg, dir string, globFilters []string) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	args := append([]string{"--files", "--null"}, ripgrepIgnoreArgs(dir)...)
	for _, globFilter := range globFilters {
		if strings.TrimSpace(globFilter) != "" {
			args = append(args, "-g", globFilter)
		}
	}
	args = append(args, "--", dir)
	over := &oversizePathCounter{ctx: ctx, base: e.RootDir}
	res, err := e.execPreparedCommandStdout(ctx, e.commands().Argv(rg, args...), max(1, int(e.effectiveGrepTimeout(defaultGrepTimeout).Milliseconds())), e.RootDir, nil, over)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return 0, cerr
		}
		if res.ExitCode != 0 && (res.ExitCode != 1 || !res.exitStatusKnown) {
			return 0, err
		}
	}
	if over.failed != nil {
		return 0, over.failed
	}
	return over.n, nil
}

// countNativeExcluded counts the paths the default dotfile and gitignore rules
// skip beneath dir, using the same walk and ignore engine as the native grep
// arm so an empty rg-arm result carries the fallback's note and count exactly.
// The walk stops at the ignore decision, so it never opens a file.
// The optional globFilters make the count honest under the -g override
// (#6201): a dotfile or gitignored path the filter names is surfaced by both
// arms, so it is no longer a path "the default rules skipped" and must not be
// disclosed as one. With no filter the count is the pure default-exclusion
// tally, as before.
func (e *LocalExecutionEnvironment) countNativeExcluded(ctx context.Context, dir string, globFilters []string) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return 0, err
	}
	if !info.IsDir() {
		// A named file is searched deliberately: the default exclusions never
		// apply to it, so there is nothing to disclose.
		return 0, nil
	}
	budget := newGlobBudget("grep")
	fsys := grepAdmitFS{
		FS:         cancelFS{ctx: ctx, fsys: boundedDirFS{FS: os.DirFS(dir), budget: budget, ctx: ctx}},
		root:       dir,
		ctx:        ctx,
		rootPseudo: grepRootIsPseudo(dir),
	}
	walk := grepTreeWalk{
		ctx:         ctx,
		countOnly:   true,
		root:        dir,
		globFilters: globFilters,
		ignoreFS:    fsys,
		ignoreRoot:  dir,
		ignoreCache: e.ignoreMatcherCacheFor(),
		budget:      budget,
		walk:        func(fn fs.WalkDirFunc) error { return grepWalk(fsys, ".", fn) },
	}
	excluded, _, err := walk.runCounts()
	return excluded, err
}

// maxListedPathBytes bounds one NUL-delimited path a listing may print. No
// filesystem accepts a path near this length, so a run that reaches it is not
// a listing of paths, and holding it would make the count retain whatever the
// stream held.
const maxListedPathBytes = 64 << 10

var errOversizeListing = errors.New("ripgrep listing does not delimit paths")

// oversizePathCounter counts the NUL-delimited paths in an rg --files
// listing whose file exceeds the read cap, retaining nothing: each path is
// stat'd as its delimiter arrives and then dropped, so a listing costs one
// path and one pipe block of memory whatever its size. A partial path at the
// end of a write is held until its delimiter arrives, because a path may
// straddle two writes.
type oversizePathCounter struct {
	ctx context.Context
	// base resolves a listed path that ripgrep printed relative: rg prints
	// paths as it was given them, and the listing runs in the environment's
	// root, so a relative one is relative to that root and never to this
	// process's own working directory.
	base string
	// partial holds the bytes of a path whose delimiter has not arrived yet.
	partial []byte
	// failed records the first stat error that is not a vanished path; the
	// count is then not rg's and the caller suppresses the note.
	failed error
	n      int
}

func (c *oversizePathCounter) Write(p []byte) (int, error) {
	// Consuming p as paths advance a local cursor, so the count reported to
	// the writer stays the bytes it handed over: a short write here would
	// stall the pipe the listing streams through.
	written := len(p)
	for {
		delim := bytes.IndexByte(p, 0)
		if delim < 0 {
			// A path may straddle two writes, but no real path is longer than
			// the filesystem's limit: a run that grows past it is not a
			// listing of paths, and holding it would make the count retain
			// whatever the stream held.
			if len(c.partial)+len(p) > maxListedPathBytes {
				c.partial = c.partial[:0]
				c.failed = errOversizeListing
				return written, nil
			}
			c.partial = append(c.partial, p...)
			return written, nil
		}
		// The path is the held partial plus this write's bytes up to the
		// delimiter; both are consumed here, so the buffer is reused rather
		// than appended to in place.
		c.partial = append(c.partial, p[:delim]...)
		c.stat(c.partial)
		c.partial = c.partial[:0]
		p = p[delim+1:]
	}
}

// stat counts one listed path when its size exceeds the read cap, rg's own
// --max-filesize boundary. A vanished path is skipped: the listing named it,
// nothing carries it now, and it is no candidate to disclose.
func (c *oversizePathCounter) stat(path []byte) {
	if c.failed != nil || len(path) == 0 {
		return
	}
	if err := c.ctx.Err(); err != nil {
		c.failed = err
		return
	}
	name := string(path)
	if !filepath.IsAbs(name) {
		name = filepath.Join(c.base, name)
	}
	info, err := os.Stat(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		c.failed = err
		return
	}
	if info.Size() > int64(grepMaxFileBytes) {
		c.n++
	}
}

// grepTargetsOneFile reports whether a grep's resolved target names a single
// file rather than a directory to walk.
func grepTargetsOneFile(dir string) bool {
	info, err := os.Stat(dir)
	return err == nil && !info.IsDir()
}

// grepDisplayPath formats targetPath for grep output: relative to displayRoot
// when under displayRoot, or as a clean absolute path when outside it (#6176).
func grepDisplayPath(targetPath, displayRoot string) string {
	if displayRoot != "" {
		absTarget := targetPath
		if filepath.IsAbs(displayRoot) && !filepath.IsAbs(absTarget) {
			absTarget = filepath.Join(displayRoot, absTarget)
		}
		rel, err := filepath.Rel(displayRoot, absTarget)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return rel
		}
	}
	return filepath.Clean(targetPath)
}

// ripgrepOutputLines splits ripgrep's --null output into lines in the shape
// the native fallback (grepNative) gives, so a search reads the same whether
// or not ripgrep is installed (#6176 supersedes #3259): no trailing newline,
// each path relative to displayRoot when under it, and written as GrepPath gives it.
// rg echoes the directory it was given in front of every path and ends the
// path with a NUL, so a line starting with that directory holds a path up to
// its NUL, even one holding a newline; any other line (a "--" between context
// groups) is plain text. A single named file's files-with-matches output is its
// display path; content and count lines for a single file carry no path from either.
//
// rg searches files in parallel and prints each file's lines together, in
// the order the files finish, so the lines come back sorted by path in the
// native walk's order, each file's own lines in order: the cap then keeps the
// same lines on every run, with or without ripgrep (#3284). Sorting here rather than with rg's --sort path keeps the search
// parallel. A "--" between two files' lines is set again between them after
// the sort; one inside a file stays where it is.
type ripgrepEntry struct {
	line   string
	row    StructuredGrepRow
	hasRow bool
}

func parseRipgrepValueRow(path, text, outputMode string) StructuredGrepRow {
	switch outputMode {
	case "files_with_matches":
		return StructuredGrepRow{Path: path}
	case "count":
		if n, err := strconv.Atoi(text); err == nil {
			return StructuredGrepRow{Path: path, Count: n}
		}
		return StructuredGrepRow{Path: path, Text: text}
	default:
		i := 0
		for i < len(text) && text[i] >= '0' && text[i] <= '9' {
			i++
		}
		if i > 0 && i < len(text) && (text[i] == ':' || text[i] == '-') {
			if n, err := strconv.Atoi(text[:i]); err == nil && n > 0 {
				return StructuredGrepRow{
					Path:      path,
					Line:      n,
					Text:      text[i+1:],
					IsContext: text[i] == '-',
				}
			}
		}
		return StructuredGrepRow{Path: path, Text: text}
	}
}

func ripgrepOutputEntries(stdout, dir, displayRoot string, oneFile bool, outputMode string) []ripgrepEntry {
	filesOnly := outputMode == "files_with_matches"
	if oneFile {
		disp := grepDisplayPath(dir, displayRoot)
		if filesOnly {
			if strings.TrimSpace(stdout) == "" {
				return nil
			}
			return []ripgrepEntry{{
				line:   GrepPath(disp),
				row:    StructuredGrepRow{Path: disp},
				hasRow: true,
			}}
		}
		rawLines := fileLines(stdout)
		if len(rawLines) == 0 {
			return nil
		}
		entries := make([]ripgrepEntry, len(rawLines))
		for i, l := range rawLines {
			if l == "--" {
				entries[i] = ripgrepEntry{line: l}
				continue
			}
			entries[i] = ripgrepEntry{line: l, row: parseRipgrepValueRow(disp, l, outputMode), hasRow: true}
		}
		return entries
	}
	prefix := strings.TrimSuffix(dir, string(filepath.Separator)) + string(filepath.Separator)
	type fileBlock struct {
		rel     string
		parts   []string // rel split into path segments: the sort key, computed once
		entries []ripgrepEntry
	}
	var blocks []fileBlock
	pendingSeparator, separated := false, false
	for rest := stdout; rest != ""; {
		var rel string
		var ent ripgrepEntry
		path, afterPath, cut := strings.Cut(rest, "\x00")
		switch {
		case cut && strings.HasPrefix(path, prefix) && filesOnly:
			disp := grepDisplayPath(path, displayRoot)
			rel, rest = disp, afterPath
			ent = ripgrepEntry{
				line:   GrepPath(disp),
				row:    StructuredGrepRow{Path: disp},
				hasRow: true,
			}
		case cut && strings.HasPrefix(path, prefix):
			var text string
			disp := grepDisplayPath(path, displayRoot)
			rel = disp
			text, rest, _ = strings.Cut(afterPath, "\n")
			ent = ripgrepEntry{
				line:   GrepPath(disp) + ripgrepPathSeparator(text) + text,
				row:    parseRipgrepValueRow(disp, text, outputMode),
				hasRow: true,
			}
		default:
			var line string
			line, rest, _ = strings.Cut(rest, "\n")
			if line == "--" {
				// A separator between context groups belongs inside a
				// block only when the next line is the same file's.
				pendingSeparator = true
				continue
			}
			// Any other line without a path stays with the lines around it.
			if n := len(blocks); n > 0 {
				rel = blocks[n-1].rel
			}
			ent = ripgrepEntry{line: line, row: StructuredGrepRow{Path: rel, Text: line}, hasRow: true}
		}
		if n := len(blocks); n > 0 && blocks[n-1].rel == rel {
			if pendingSeparator {
				blocks[n-1].entries = append(blocks[n-1].entries, ripgrepEntry{line: "--"})
			}
			blocks[n-1].entries = append(blocks[n-1].entries, ent)
		} else {
			separated = separated || pendingSeparator
			blocks = append(blocks, fileBlock{
				rel:     rel,
				parts:   strings.Split(rel, string(filepath.Separator)),
				entries: []ripgrepEntry{ent},
			})
		}
		pendingSeparator = false
	}
	// Compare one path segment at a time, the native walk's order: a
	// directory's files come before a sibling file whose name extends the
	// directory's ("ctx/m.txt" before "ctx.txt").
	slices.SortStableFunc(blocks, func(a, b fileBlock) int {
		return slices.Compare(a.parts, b.parts)
	})
	var entries []ripgrepEntry
	for i, block := range blocks {
		if i > 0 && separated {
			entries = append(entries, ripgrepEntry{line: "--"})
		}
		entries = append(entries, block.entries...)
	}
	return entries
}

// ripgrepPathSeparator is the separator --null replaced after a path on a
// content or count line: "-" before a context line ("12-text"), else ":".
func ripgrepPathSeparator(text string) string {
	digits := strings.TrimLeft(text, "0123456789")
	if len(digits) < len(text) && strings.HasPrefix(digits, "-") {
		return "-"
	}
	return ":"
}

func (e *LocalExecutionEnvironment) grepNative(ctx context.Context, pattern, path, globFilter string, caseInsensitive bool, maxResults int, outputMode string, contextLines ...int) (string, error) {
	return e.grepNativeSkipping(ctx, pattern, path, globFilter, caseInsensitive, maxResults, outputMode, grepContextLines(contextLines), nil, e.RootDir)
}

// grepNativeSkipping is grepNative, except that it never searches a file for
// which skip, when not nil, reports true. skip gets the file's slash path
// relative to the searched directory. A skipped file is left out before the
// result cap, so it never uses up a result.
func (e *LocalExecutionEnvironment) grepNativeSkipping(ctx context.Context, pattern, path, globFilter string, caseInsensitive bool, maxResults int, outputMode string, ctxLines int, skip func(rel string) bool, displayRoot ...string) (string, error) {
	res, err := e.grepNativeSkippingStructured(ctx, pattern, path, globFilter, caseInsensitive, maxResults, outputMode, ctxLines, skip, displayRoot...)
	return res.Text, err
}

func (e *LocalExecutionEnvironment) grepNativeSkippingStructured(ctx context.Context, pattern, path, globFilter string, caseInsensitive bool, maxResults int, outputMode string, ctxLines int, skip func(rel string) bool, displayRoot ...string) (StructuredGrepResult, error) {
	dispRoot := e.RootDir
	if len(displayRoot) > 0 {
		dispRoot = displayRoot[0]
	}
	globFilters, err := expandGrepFilter(globFilter)
	if err != nil {
		return StructuredGrepResult{}, err
	}
	a, err := newGrepAccum(pattern, caseInsensitive, maxResults, outputMode, ctxLines)
	if err != nil {
		return StructuredGrepResult{}, err
	}
	a.displayRoot = dispRoot
	path = filepath.Clean(path)
	// Walk a directory from its own fs.FS root so returned paths remain relative
	// to the requested directory. An explicitly named file is rooted at its
	// parent instead; fs.WalkDir needs the basename in that case, while grep's
	// output contract still treats the file as ".".
	walkRoot := "."
	singleFile := false
	if info, statErr := os.Lstat(path); statErr == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			// fs.WalkDir follows a symlink when it is the walk root. Keep the
			// recursive no-directory-symlink-follow contract by classifying the
			// target before constructing the DirFS. A symlink to a regular file
			// remains an explicitly named file and is read through as before.
			target, targetErr := os.Stat(path)
			targetRegular := targetErr == nil && target.Mode().IsRegular()
			if !targetRegular {
				return StructuredGrepResult{}, nil
			}
		}
		if !info.IsDir() {
			walkRoot = filepath.Base(path)
			singleFile = true
			a.namedFile = true
			a.namedFilePath = grepDisplayPath(path, dispRoot)
			path = filepath.Dir(path)
		}
	}
	if !singleFile {
		a.baseDir = path
	}
	// fs.WalkDir does not descend through directory symlinks, matching the
	// secureDirFS policy on the sandboxed arm while retaining file-symlink
	// behavior for the unsandboxed fallback.
	budget := newGlobBudget("grep")
	// Reads go through grepAdmitFS rather than os.DirFS's blocking Open;
	// cancellation and the listing budgets stay wrapped underneath it. A
	// named target is the walk root's own file, so only that arm admits a
	// device (see grepAdmitFS.admitDevice).
	fsys := grepAdmitFS{
		FS:          cancelFS{ctx: ctx, fsys: boundedDirFS{FS: os.DirFS(path), budget: budget, ctx: ctx}},
		root:        path,
		ctx:         ctx,
		admitDevice: singleFile,
		rootPseudo:  grepRootIsPseudo(path),
	}
	// No masking concept off the sandboxed path: no-op skip. A named file's
	// search is the file's own entry, so no directory of it is ever listed and
	// the ignore set stays empty — the same empty set the old discovery pass
	// built from a filesystem rooted at the file itself.
	ignoreFS := fsys
	ignoreRoot := path
	walk := grepTreeWalk{
		ctx:         ctx,
		acc:         a,
		globFilters: globFilters,
		skip:        skip,
		root:        path,
		ignoreFS:    ignoreFS,
		ignoreRoot:  ignoreRoot,
		ignoreCache: e.ignoreMatcherCacheFor(),
		budget:      budget,
		walk:        func(fn fs.WalkDirFunc) error { return grepWalk(fsys, walkRoot, fn) },
		read:        func(p string) ([]byte, error) { return grepReadFileCapped(fsys, p) },
		namedFile:   singleFile,
	}
	if singleFile {
		// A file named as the target is a deliberate request: search the over-cap
		// regular behind it in bounded windows. A device keeps the capped skip —
		// its stream never ends, so bounding it is the cap's job, not the
		// window's.
		walk.largeNamedFile = func(p string) error {
			opened, oerr := fsys.Open(p)
			if oerr != nil {
				return nil //nolint:nilerr // best-effort grep: an unreadable file is skipped
			}
			cf, ok := opened.(*grepCtxFile)
			if !ok {
				_ = opened.Close()
				return nil
			}
			info, ierr := cf.Stat()
			if ierr != nil || !info.Mode().IsRegular() {
				_ = opened.Close()
				return nil //nolint:nilerr // best-effort grep: an unreadable file is skipped
			}
			stop, serr := a.feedLargeFile(cf.ctx, cf.File)
			_ = cf.Close()
			if serr != nil {
				if cancelErr := ctx.Err(); cancelErr != nil {
					return cancelErr
				}
				return nil //nolint:nilerr // best-effort grep: a stalled or failed stream is skipped, like an unreadable file
			}
			if stop {
				return filepath.SkipAll
			}
			return nil
		}
	}
	out, err := walk.run()
	return a.structured(out), err
}
