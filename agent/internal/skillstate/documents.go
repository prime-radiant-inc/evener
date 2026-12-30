package skillstate

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/identifier"
)

const skillDocContainment = "use_skill: companion doc escapes or is unreachable inside skill directory"

// NormalizeDocPath validates a companion name relative to its skill directory.
func NormalizeDocPath(raw string) (string, error) {
	doc := strings.TrimPrefix(strings.TrimSpace(raw), "./")
	if doc == "" {
		return "", errors.New("use_skill: doc must name a companion file inside the skill directory")
	}
	if strings.ContainsAny(doc, "\\\x00") || !fs.ValidPath(doc) || doc == "." || strings.EqualFold(doc, "SKILL.md") {
		return "", errors.New("use_skill: doc must be a relative companion path; omit doc to load SKILL.md")
	}
	return doc, nil
}

// ResolveDocPath returns the skill root and the path for read_file. Without
// an environment that admits path checks, both stay lexical.
func ResolveDocPath(cenv execenv.FileStater, meta skill.SkillMeta, doc string) (skillRoot, readPath string) {
	skillRoot, skillFile := meta.Dir, meta.SkillFile
	readPath = filepath.Join(skillRoot, filepath.FromSlash(doc))
	if cenv == nil {
		return skillRoot, readPath
	}
	// Resolving the skill directory's own symlink is safe only when the
	// sandbox admitted it: an unadmitted path keeps its lexical form so no
	// host check answers whether it exists or what type it is.
	if entry, err := cenv.LstatPath(skillRoot); err == nil && entry.Mode&os.ModeSymlink != 0 {
		if realBase, err := filepath.EvalSymlinks(skillRoot); err == nil {
			skillRoot = realBase
			skillFile = filepath.Join(realBase, filepath.Base(skillFile))
			readPath = filepath.Join(skillRoot, filepath.FromSlash(doc))
		}
	}
	// A doc missing beneath an admitted skill root may delegate through a
	// symlinked SKILL.md to the directory that link names. A denied root
	// reaches neither branch, so an unreadable path is never probed.
	if _, candErr := cenv.LstatPath(readPath); errors.Is(candErr, os.ErrNotExist) && !hasConfinedDocSymlink(cenv, skillRoot, doc) {
		if sfEntry, sfErr := cenv.LstatPath(skillFile); sfErr == nil && sfEntry.Mode&os.ModeSymlink != 0 {
			if realSkillFile, err := filepath.EvalSymlinks(skillFile); err == nil {
				skillRoot = filepath.Dir(realSkillFile)
				readPath = filepath.Join(skillRoot, filepath.FromSlash(doc))
			}
		}
	}
	return skillRoot, readPath
}

// CheckDocPath rejects a companion path that resolves outside the
// admitted skill directory. A sandbox denial is left to read_file (and its
// escalation); another resolution failure is containment only for a symlinked
// doc component, so a plain missing file still reaches read_file.
func CheckDocPath(cenv execenv.FileStater, skillRoot, targetPath, doc string) error {
	docSymlink := hasConfinedDocSymlink(cenv, skillRoot, doc)
	realTarget, err := cenv.RealpathPath(targetPath)
	if _, denied := sandbox.AsDenied(err); denied {
		return nil
	}
	if err != nil {
		if docSymlink {
			return errors.New(skillDocContainment)
		}
		return nil
	}
	realRoot, err := cenv.RealpathPath(skillRoot)
	if _, denied := sandbox.AsDenied(err); denied {
		return nil
	}
	if err != nil || filepath.Clean(realTarget) == filepath.Clean(realRoot) || !identifier.PathUnder(realTarget, realRoot) {
		return errors.New(skillDocContainment)
	}
	return nil
}

// hasConfinedDocSymlink reports whether any component of doc beneath dir is a
// symbolic link, judged only through the environment's read admission.
func hasConfinedDocSymlink(cenv execenv.FileStater, dir, doc string) bool {
	current := dir
	for part := range strings.SplitSeq(doc, "/") {
		current = filepath.Join(current, part)
		entry, err := cenv.LstatPath(current)
		if err != nil {
			return false
		}
		if entry.Mode&os.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

// DocContent recovers a companion doc's own Markdown from one
// read_file result. Row prefixes and the window or truncation notices read_file
// attaches are presentation, not document text, so Notice carries them
// separately and Content stays renderable Markdown.
func DocContent(res tool.ExecResult) (content, notice string) {
	sv, _ := res.StructuredValue.(map[string]any)
	numbered, hasNumbered := sv["numbered"].(bool)
	if !hasNumbered {
		numbered = res.ReadStartLine > 0 && res.ReadEndLine >= res.ReadStartLine
	}
	headerLines, _ := sv["header_lines"].(int)
	shownLines, _ := sv["shown_lines"].(int)
	lines := strings.Split(res.Output, "\n")
	switch {
	case !res.Truncated && numbered && res.ReadStartLine > 0 && res.ReadEndLine >= res.ReadStartLine:
		body, rest := stripNumberedWindow(lines, res.ReadStartLine, res.ReadEndLine)
		return strings.Join(body, "\n"), joinReadNotices(rest)
	case !res.Truncated && res.ReadUnnumberedTail && shownLines > 0:
		headerLines = max(0, min(headerLines, len(lines)))
		end := min(headerLines+shownLines, len(lines))
		var noticeLines []string
		noticeLines = append(noticeLines, lines[:headerLines]...)
		noticeLines = append(noticeLines, lines[end:]...)
		return strings.Join(lines[headerLines:end], "\n"), joinReadNotices(noticeLines)
	case !res.Truncated && !numbered && res.ReadStartLine == 0 && !res.ReadUnnumberedTail:
		if res.ReadPastEOF || strings.HasPrefix(strings.TrimSpace(res.Output), "[") {
			return "", strings.TrimSpace(res.Output)
		}
		return res.Output, ""
	default:
		return stripNumberedReadLines(lines, numbered)
	}
}

// stripNumberedWindow removes read_file's compact row prefixes from a numbered
// window. The first row fixes the separator, so numbered-looking content cannot
// change it mid-window; rest is every line after the window, which carries the
// window's notice.
func stripNumberedWindow(lines []string, startLine, endLine int) (body, rest []string) {
	expected := startLine
	var sep byte
	i := 0
	for ; i < len(lines) && expected <= endLine; i++ {
		line := lines[i]
		prefix := strconv.Itoa(expected)
		if !strings.HasPrefix(line, prefix) || len(line) <= len(prefix) {
			continue
		}
		ch := line[len(prefix)]
		if sep == 0 && (ch == '\t' || ch == ':') {
			sep = ch
		}
		if sep != 0 && ch == sep {
			body = append(body, line[len(prefix)+1:])
			expected++
		}
	}
	return body, lines[i:]
}

// stripNumberedReadLines rewrites an output the registry truncated: row
// prefixes are presentation, and bracketed window or truncation notices belong
// in Notice rather than inside the document Markdown.
func stripNumberedReadLines(lines []string, numbered bool) (content, notice string) {
	var sep byte
	if numbered {
		for _, line := range lines {
			if _, ch := readRowPrefixLen(line); ch != 0 {
				sep = ch
				break
			}
		}
	}
	var body, notices []string
	for _, line := range lines {
		if n, ch := readRowPrefixLen(line); n > 0 && ch == sep {
			body = append(body, line[n:])
			continue
		}
		if isReadNoticeLine(line) {
			notices = append(notices, strings.TrimSpace(line))
			continue
		}
		body = append(body, line)
	}
	return strings.Join(body, "\n"), strings.Join(notices, "\n")
}

// readRowPrefixLen measures a "<digits><sep>" read_file row prefix and reports
// its separator: a tab, or a colon when tab-indented content forced the window
// onto colons.
func readRowPrefixLen(line string) (int, byte) {
	digits := 0
	for digits < len(line) && line[digits] >= '0' && line[digits] <= '9' {
		digits++
	}
	if digits == 0 || digits >= len(line) {
		return 0, 0
	}
	if ch := line[digits]; ch == '\t' || ch == ':' {
		return digits + 1, ch
	}
	return 0, 0
}

// isReadNoticeLine reports whether line is one of read_file's bracketed window
// or truncation notices rather than document content.
func isReadNoticeLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "[") {
		return false
	}
	return strings.HasPrefix(trimmed, "[lines ") ||
		strings.HasPrefix(trimmed, "[Lines ") ||
		strings.Contains(trimmed, "truncated") ||
		strings.Contains(trimmed, "were cut")
}

// joinReadNotices joins the non-empty lines of a read_file trailer.
func joinReadNotices(lines []string) string {
	var notices []string
	for _, line := range lines {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			notices = append(notices, trimmed)
		}
	}
	return strings.Join(notices, "\n")
}
