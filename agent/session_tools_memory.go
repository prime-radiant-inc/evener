package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/filetool"
	"primeradiant.com/evener/agent/internal/frontmatter"
	"primeradiant.com/evener/agent/internal/memoryview"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/memorypages"
)

func registerMemoryTools(reg *tool.Registry, s *Session) error {
	if s.cfg.DisableMemory || s.cfg.MemoryStateRoot == "" {
		return nil
	}
	tools := []tool.RegisteredTool{
		{Definition: tool.DefMemoryRead(), ReadOnly: true, Exec: s.execMemoryRead},
		{Definition: tool.DefMemoryWrite(), Exec: s.execMemoryWrite},
		{Definition: tool.DefMemoryEdit(), Exec: s.execMemoryEdit},
		{Definition: tool.MemoryDefinition(tool.DefGrep(), "memory_search"), ReadOnly: true, Exec: s.execMemorySearch},
		{Definition: tool.DefMemoryDelete(), Exec: s.execMemoryDelete},
	}
	for _, registered := range tools {
		registered.Exec = s.scopeRelativeMemoryErrors(registered.Exec)
		if err := reg.Register(registered); err != nil {
			return err
		}
	}
	return nil
}

// memoryFileArgs changes only path authority; shared executors own file semantics.
func (s *Session) memoryFileArgs(args map[string]any, key, operation string) (*execenv.LocalExecutionEnvironment, map[string]any, func(), error) {
	scope := tool.StringArg(args, "scope")
	if _, err := s.memoryScopeBinding(scope); err != nil {
		return nil, nil, nil, err
	}
	path := tool.StringArg(args, key)
	if key == "path" && path == "" {
		path = "."
	}
	path, err := MemoryLocalPath(path)
	if err != nil {
		return nil, nil, nil, err
	}
	env, release, err := s.acquireMemoryEnvironment(scope)
	if err != nil {
		return nil, nil, nil, err
	}
	forwarded := maps.Clone(args)
	forwarded[key] = filepath.Join(env.WorkingDirectory(), path)
	if err := s.beforeMemoryIO(scope, operation); err != nil {
		release()
		return nil, nil, nil, err
	}
	return env, forwarded, release, nil
}

// scopeRelativeText is text with root, a scope's host directory, named "."
// and each path under it named relative to it, the way the memory tools take
// paths. The shared executors run on host paths (memoryFileArgs), so their
// summaries and errors name them, and a model that copied one back would be
// refused.
//
// Almost any byte can be part of a file name, so a match is rewritten only
// where the text sets it off as a path: it starts the text or follows one of
// pathOpeners, and is followed by a separator (a path under root, whatever
// its name starts with), or ends the text or comes before one of pathClosers
// (root itself). Anywhere else, such
// as "<root>~old" or "x<root>/page.md", the text is left as it is: a host
// path left in a message is better than a wrong relative one.
func scopeRelativeText(root, text string) string {
	if root == "" || !strings.Contains(text, root) {
		return text
	}
	var b strings.Builder
	for {
		before, rest, found := strings.Cut(text, root)
		b.WriteString(before)
		if !found {
			return b.String()
		}
		text = rest
		if before != "" && !strings.ContainsRune(pathOpeners, rune(before[len(before)-1])) {
			b.WriteString(root)
			continue
		}
		under, isUnder := strings.CutPrefix(rest, string(filepath.Separator))
		switch {
		case isUnder && under == "":
			b.WriteString(".")
			text = under
		case isUnder:
			text = under
		case endsPath(rest):
			b.WriteString(".")
		default:
			b.WriteString(root)
		}
	}
}

// pathOpeners and pathClosers are the bytes that set a path off in a tool's
// summary or error: whitespace, quotes, brackets, and the colon that ends the
// path in "open <path>: <reason>".
const (
	pathOpeners = " \t\n\"'`(["
	pathClosers = " \t\n\"'`)]:"
)

// endsPath reports whether rest, the text after a path, starts with what ends
// one.
func endsPath(rest string) bool {
	return rest == "" || strings.ContainsRune(pathClosers, rune(rest[0]))
}

// memoryScopeRoot is the host directory of scope, the working directory of
// its memory environment, or "" when the scope is not bound.
func (s *Session) memoryScopeRoot(scope string) string {
	relative, err := s.memoryScopeBinding(scope)
	if err != nil {
		return ""
	}
	return filepath.Join(s.cfg.MemoryStateRoot, relative)
}

// scopeRelativeMemoryErrors wraps a memory tool's executor so that, when it
// fails, the error and any output returned with it name paths relative to the
// scope root (scopeRelativeText), whichever step failed. An error message is
// rewritten whole, including any page text it quotes; a successful result is
// left to the tool, since a read or search returns page text as stored. A
// failure to open the memory state directory itself, above every scope, can
// still name that host directory: it names no page, so there is no relative
// path for it, and the person fixing the fault needs to see which directory.
func (s *Session) scopeRelativeMemoryErrors(exec func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error)) func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
	return func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
		out, err := exec(ctx, env, args)
		if err == nil {
			return out, nil
		}
		root := s.memoryScopeRoot(tool.StringArg(args, "scope"))
		if text, ok := out.(string); ok {
			out = scopeRelativeText(root, text)
		}
		if message := scopeRelativeText(root, err.Error()); message != err.Error() {
			err = memoryPathError{err: err, message: message}
		}
		return out, err
	}
}

// memoryPathError is a memory tool's error with scope-relative paths in its
// message; errors.Is and errors.As still see the original.
type memoryPathError struct {
	err     error
	message string
}

func (e memoryPathError) Error() string { return e.message }
func (e memoryPathError) Unwrap() error { return e.err }

// ErrMemoryIndexGenerated refuses a write, edit or delete of the generated
// index; the index is rendered from the scope's pages, never stored.
var ErrMemoryIndexGenerated = errors.New(tool.MemoryIndexGenerated)

// ErrMemoryPathControlCharacter refuses a write or edit of a path holding a
// control character (execenv.PathHasControl), which no index line can link to.
var ErrMemoryPathControlCharacter = errors.New("memory path holds a control character, such as a newline; choose a name without one")

// MemoryLocalPath validates that page is relative to its scope root and never
// escapes it.
func MemoryLocalPath(page string) (string, error) {
	if !filepath.IsLocal(page) {
		return "", errors.New("memory path must be relative and remain in its scope")
	}
	return page, nil
}

const (
	memoryMissingWhenNote           = "\n\nThis page has no when line in its frontmatter. Add when: <one line> saying when a future session needs this page: the moments it would otherwise get this wrong, at the level that covers all of them."
	memoryUnreadableFrontmatterNote = "\n\nThis page's frontmatter is not valid YAML, so its index line falls back to its first heading. Fix the frontmatter; quote a value that contains a colon."
)

// stampMemoryPage is raw, the bytes a tool is about to write to the file at
// rel, through the shared StampMemoryPage rule.
func (s *Session) stampMemoryPage(rel string, raw []byte) (stamped []byte, notes string) {
	return StampMemoryPage(rel, raw, s.sclock().Now(), s.ID())
}

// StampMemoryPage is raw, the bytes a tool is about to write to the file at
// rel, the slash path its scope lists it at, with the updated and by stamps
// set when the file is a Markdown page, and the notes the tool result should
// end with. A description or evidence value left unquoted around a colon is
// quoted first (memorypages.RepairFrontmatter), so the page parses without a second
// call. The stamps go into the tool's one write, so no second
// read-modify-write can undo another session's write or delete. Any other
// file passes through unchanged.
func StampMemoryPage(rel string, raw []byte, now time.Time, by string) (stamped []byte, notes string) {
	if path.Ext(rel) != ".md" || !memorypages.IsPagePath(rel) {
		return raw, ""
	}
	// updated is written by hand, unquoted, so it reads back as a YAML date.
	// Valid frontmatter that can't take a key line, such as a flow mapping,
	// stays unstamped rather than unreadable.
	stamped = frontmatter.SetField(memorypages.RepairFrontmatter(raw), "updated: "+now.UTC().Format(time.DateOnly)+"\n")
	stamped = frontmatter.SetField(stamped, frontmatter.YAMLField("by", by))
	switch page := memorypages.ParsePage(rel, stamped, time.Time{}); {
	case page.Unreadable:
		notes = memoryUnreadableFrontmatterNote
	case page.When == "":
		notes = memoryMissingWhenNote
	}
	return stamped, notes
}

// MemoryReadIsMedia reports whether the native image or document parsers
// recognize a read's content at path as media. memory_read is text-only, so a
// surface read refuses what these detect instead of returning base64.
func MemoryReadIsMedia(path, content string) bool {
	return tool.ParseImageResult(path, content) != nil || tool.ParseDocumentResult(path, content) != nil
}

// execOwnMemoryWrite runs a write, edit or delete of one memory file. It
// refuses the generated index. write passes the bytes it is about to write
// through stamp. Once the operation succeeds the result gets the page's
// notes and is recorded as the session's own: the page's line is patched
// into its index baseline, and a page it read gets its new record, so
// neither is echoed back.
func (s *Session) execOwnMemoryWrite(args map[string]any, operation string, write func(env *execenv.LocalExecutionEnvironment, forwarded map[string]any, stamp func([]byte) []byte) (any, error)) (any, error) {
	scope, file := tool.StringArg(args, "scope"), filepath.Clean(tool.StringArg(args, "file_path"))
	if memorypages.IsIndexPath(file) {
		return nil, ErrMemoryIndexGenerated
	}
	// A delete still takes such a path, so a file named that way from
	// outside the tools can be removed.
	if operation != "delete" && execenv.PathHasControl(file) {
		return nil, ErrMemoryPathControlCharacter
	}
	env, forwarded, release, err := s.memoryFileArgs(args, "file_path", operation)
	if err != nil {
		return nil, err
	}
	defer release()
	// The page is stamped and its line patched under the path its scope
	// lists it at, which on a case-insensitive filesystem can differ from
	// file's case. It is looked up before the operation, while a page being
	// deleted still exists. A write looks again after it, so a page it
	// creates is listed under its own name even beside one differing only in
	// case; an edit needs no second look, as it only changes a file that
	// exists.
	listed := memorypages.ListedPagePath(env, filepath.ToSlash(file))
	var notes string
	stamp := func(raw []byte) []byte {
		var stamped []byte
		stamped, notes = s.stampMemoryPage(listed, raw)
		return stamped
	}
	// Only the executor's own summary is rewritten; a page's bytes never pass
	// through here.
	out, err := write(env, forwarded, stamp)
	if err != nil {
		return out, err
	}
	if text, ok := out.(string); ok {
		out = scopeRelativeText(env.WorkingDirectory(), text)
	}
	if operation == "write" {
		listed = memorypages.ListedPagePath(env, filepath.ToSlash(file))
	}
	if text, ok := out.(string); ok && notes != "" {
		out = text + notes
	}
	s.recordOwnMemoryWrite(env, scope, listed)
	return out, nil
}

func (s *Session) execMemoryWrite(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
	page, err := memorypages.PageFromFields(tool.StringArg(args, "when"), tool.StringArg(args, "content"))
	if err != nil {
		return nil, err
	}
	return s.execOwnMemoryWrite(args, "write", func(env *execenv.LocalExecutionEnvironment, forwarded map[string]any, stamp func([]byte) []byte) (any, error) {
		forwarded["content"] = string(stamp([]byte(page)))
		return filetool.Write(ctx, env, forwarded, s.fileToolTracker(env))
	})
}

// memoryPageSizeLimit is the size, in bytes, past which memory_read notes that
// a page is long.
const memoryPageSizeLimit = 4096

// memoryPageSizeNote is the note memory_read appends to a page of size bytes.
// It points at the gardening-memory skill only when the session can use it;
// otherwise it says what a page should hold.
func memoryPageSizeNote(size int, withSkill bool) string {
	kb := (size + 1023) / 1024 // round up, so a page just over the limit never reads as at it
	if withSkill {
		return fmt.Sprintf("\n\nThis page is long (%d KB). Use the gardening-memory skill to learn how to fix it.", kb)
	}
	return fmt.Sprintf("\n\nThis page is long (%d KB). A memory page should hold one fact.", kb)
}

// memoryIndexRowRange parses the 1-based line numbers of the first and last
// numbered rows rendered by execenv.NumberLines.
func memoryIndexRowRange(rendered string) (first, last int, ok bool) {
	trimmed := strings.TrimSuffix(rendered, "\n")
	if trimmed == "" {
		return 0, 0, false
	}
	parseRowNum := func(line string) (int, bool) {
		sep := strings.IndexAny(line, "\t:")
		if sep <= 0 {
			return 0, false
		}
		n, err := strconv.Atoi(strings.TrimSpace(line[:sep]))
		return n, err == nil && n > 0
	}
	firstLine, _, _ := strings.Cut(trimmed, "\n")
	lastLine := trimmed
	if _, after, found := strings.CutLast(trimmed, "\n"); found {
		lastLine = after
	}
	f, okF := parseRowNum(firstLine)
	l, okL := parseRowNum(lastLine)
	if !okF || !okL {
		return 0, 0, false
	}
	return f, l, true
}

// MemoryIndexSliceFooter returns the continuation footer for a sliced
// MEMORY.md index read when the rendered window ends before the last line.
func MemoryIndexSliceFooter(body, rendered, scope, toolName string) string {
	totalLines := strings.Count(body, "\n") + 1
	start, end, ok := memoryIndexRowRange(rendered)
	if !ok || end >= totalLines {
		return ""
	}
	return fmt.Sprintf("\n[Showing lines %d-%d of %d; read more with %s(scope=%q, file_path=\"MEMORY.md\", offset=%d)]",
		start, end, totalLines, toolName, scope, end+1)
}

// memoryGardeningSkillAvailable reports whether the session can load and
// follow the gardening-memory skill: it can save memory (the skill fixes pages
// with the save tools, which no delegate has), use_skill is callable and the
// skill is advertised to the model.
func (s *Session) memoryGardeningSkillAvailable() bool {
	if !s.skillAvailableToSession(gardeningMemorySkillName) || !s.canInstructTool("use_skill") {
		return false
	}
	for _, descriptor := range s.skills.ModelEntries() {
		if descriptor.CatalogName == gardeningMemorySkillName {
			return true
		}
	}
	return false
}

func (s *Session) execMemoryRead(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
	scope, file := tool.StringArg(args, "scope"), filepath.Clean(tool.StringArg(args, "file_path"))
	env, forwarded, release, err := s.memoryFileArgs(args, "file_path", "read")
	if err != nil {
		return nil, err
	}
	defer release()
	if memorypages.IsIndexPath(file) {
		var rendered memoryview.Projection
		if err := s.renderMemoryScope(ctx, env, &rendered); err != nil {
			return nil, err
		}
		if rendered.Status == "missing" {
			return "This scope has no pages yet.", nil
		}
		body := strings.TrimSuffix(rendered.Index, "\n")
		offset, limit := tool.OptionalIntArg(args, "offset"), tool.OptionalIntArg(args, "limit")
		out := execenv.NumberLines(body, offset, limit)
		return out + MemoryIndexSliceFooter(body, out, scope, s.providerVisibleToolName("memory_read")), nil
	}
	// Capture the bytes this read loaded, so the page's record is exactly what
	// the session saw. They are the whole page even for an offset or limit
	// read, which therefore records the whole page as of that read.
	var raw []byte
	out, err := filetool.ReadWith(ctx, forwarded, s.fileToolTracker(env), func(path string, offset, limit *int) (string, execenv.ReadFileMeta, error) {
		text, loaded, meta, err := env.ReadFileRichAndBytesCtx(ctx, path, offset, limit)
		raw = loaded
		return text, meta, err
	})
	// Every page read is tracked for change notices.
	if err == nil {
		size := len(raw)
		// Another session may change the page between the read and its
		// record; the record still holds what this read loaded.
		recordErr := s.beforeMemoryIO(scope, "record")
		if recordErr != nil {
			raw = nil
		}
		// Keyed as the scope lists the page, so a write naming it in another
		// case finds this record.
		listed := filepath.FromSlash(memorypages.ListedPagePath(env, filepath.ToSlash(file)))
		s.memoryMu.Lock()
		s.memoryView.RecordContent(scope, listed, raw, recordErr, true)
		s.memoryMu.Unlock()
		// A long page gets a note pointing at what a page should be.
		if size > memoryPageSizeLimit {
			note := memoryPageSizeNote(size, s.memoryGardeningSkillAvailable())
			switch text := out.(type) {
			case string:
				out = text + note
			case tool.TextResult:
				text.Output += note
				if text.FullOutput != "" {
					text.FullOutput += note
				}
				out = text
			}
		}
	}
	return out, err
}
func (s *Session) execMemoryEdit(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
	return s.execOwnMemoryWrite(args, "edit", func(env *execenv.LocalExecutionEnvironment, forwarded map[string]any, stamp func([]byte) []byte) (any, error) {
		return filetool.EditWith(forwarded, s.fileToolTracker(env), func(path string, edits []execenv.FileEdit) (string, error) {
			return env.EditFileBatchWithCtx(ctx, path, edits, stamp)
		})
	})
}

// execMemorySearch searches a scope's files. A scope a session without
// memory_write has not migrated still has its hand-written root MEMORY.md,
// which memory_read answers with the generated index instead, so the search
// never searches that file.
func (s *Session) execMemorySearch(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
	env, forwarded, release, err := s.memoryFileArgs(args, "path", "search")
	if err != nil {
		return nil, err
	}
	defer release()
	return MemorySearch(ctx, env, filepath.Clean(tool.StringArg(args, "path")), forwarded)
}

// MemorySearch runs the shared memory_search semantics over env's scope.
// pagePath is the scope-relative path the call targeted, and args carries the
// decoded call with its path resolved into env. A scope a session without
// memory_write has not migrated still has its hand-written root MEMORY.md,
// which memory_read answers with the generated index instead, so the search
// never searches that file.
func MemorySearch(ctx context.Context, env *execenv.LocalExecutionEnvironment, pagePath string, args map[string]any) (string, error) {
	g := filetool.ParseFileGrepArgs(args)
	target := filepath.Clean(pagePath)
	if memorypages.IsIndexPath(target) {
		// A search of the index itself finds nothing, but bad arguments are
		// still an error.
		return "", execenv.CheckGrepArgs(g.Pattern, g.Glob, g.CaseInsensitive)
	}
	var skip func(rel string) bool
	if target == "." {
		skip = memorypages.IsIndexPath
	}
	return env.GrepConfinedFiles(ctx, g.Pattern, g.Path, g.Glob, g.CaseInsensitive, g.MaxResults, g.OutputMode, g.ContextLines, skip)
}

// DecodeMemoryEdits decodes a memory_edit call's edits array into the file
// edits the shared executors apply.
func DecodeMemoryEdits(args map[string]any) ([]execenv.FileEdit, error) {
	return filetool.ParseFileEdits(args)
}

func (s *Session) execMemoryDelete(_ context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
	return s.execOwnMemoryWrite(args, "delete", func(env *execenv.LocalExecutionEnvironment, forwarded map[string]any, _ func([]byte) []byte) (any, error) {
		path := tool.StringArg(forwarded, "file_path")
		guard := s.fileToolTracker(env)
		warn := guard.ReadBeforeWriteWarning(path)
		// Only a removal can leave a directory empty; deleting a missing
		// file stays a no-op.
		existed := env.FileExists(path)
		if err := env.RemoveConfinedFile(path); err != nil {
			return nil, err
		}
		guard.TrackChange(path, true)
		if existed {
			PruneEmptyMemoryDirectories(env, path)
		}
		return warn + "Removed or already absent: " + path, nil
	})
}

// PruneEmptyMemoryDirectories removes the directories above file, an absolute
// path in env's scope, that are left empty, deepest first, up to but never
// including the scope root. It stops at the first one it can't remove; a
// failure leaves only an empty directory, which holds no page, so it is not
// reported. A write that opened a directory before it is removed here fails
// rather than landing in the detached directory, as the kernel creates no
// entry in a removed directory (TestConfinedWriteIntoAPrunedDirectoryFails),
// so a racing write is never lost and can be retried.
func PruneEmptyMemoryDirectories(env *execenv.LocalExecutionEnvironment, file string) {
	root := env.WorkingDirectory()
	rel, err := filepath.Rel(root, file)
	if err != nil {
		return
	}
	for dir := filepath.Dir(rel); dir != "."; dir = filepath.Dir(dir) {
		if env.RemoveConfinedEmptyDirectory(filepath.Join(root, dir)) != nil {
			return
		}
	}
}
