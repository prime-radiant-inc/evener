package workspace

import (
	"bufio"
	"bytes"
	"cmp"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/envvars/userdirs"
)

// InstructionDoc holds a single loaded project instruction file: its identifier path and raw content.
type InstructionDoc struct {
	// Path is a stable, human-friendly identifier for the instruction file (relative to git root when available).
	// The personal doc is the exception: a display path outside the repo, with the home directory collapsed to "~".
	Path string
	// Content is the raw file content (may be truncated when total budget is exceeded).
	Content string
}

type instructionDocEntry struct {
	path       string
	size, kept int
}

// InstructionOverflow records the files in each budget that overflowed.
type InstructionOverflow struct {
	personal instructionDocEntry
	project  []instructionDocEntry
}

const (
	projectDocByteBudget = 32 * 1024
	projectDocTruncMark  = "[Project instructions truncated at 32KB]"
	userDocTruncMark     = "[Personal instructions truncated at 32KB]"
)

// PersonalDocPath is the personal instructions file a session reads: the path
// its launcher configured, or the default under the user config root. A
// relative path is never trusted, whichever way it was named. A daemon would
// resolve it against its own working directory and read whatever file the
// repository put there as the user's standing instructions, so a root that
// cannot be resolved (empty; userdirs.DefaultConfigRoot is never relative)
// and an operator's `--agents-doc ./x` are both refused. The hub only ever hands
// an absolute path, and LoadUserDoc already reports an empty path as an absent
// doc.
func PersonalDocPath(configured, defaultFile string) string {
	// Trimmed to match RestoreSessionFromMetaWithConfig, which trims the
	// override it stores, and LoadUserDoc, which trims the path it reads: a
	// hub's concrete root with stray whitespace still names the same file.
	path := strings.TrimSpace(configured)
	if path == "" {
		path = userdirs.Subdir(userdirs.DefaultConfigRoot(), defaultFile)
	}
	if !filepath.IsAbs(path) {
		return ""
	}
	return path
}

// LoadProjectDocs discovers and loads project instruction files from git root (or working directory when not
// in a git repo) down to the current working directory. Files are loaded in depth order (root first; deeper
// files have higher precedence) and filtered by the active provider profile (caller-provided list).
func LoadProjectDocs(env execenv.ExecutionEnvironment, filenames ...string) ([]InstructionDoc, *InstructionOverflow) {
	if env == nil {
		return nil, nil
	}

	cwd := strings.TrimSpace(env.WorkingDirectory())
	if cwd == "" {
		return nil, nil
	}
	// Resolve symlinks so cwd and git root use consistent paths (macOS /var -> /private/var).
	if resolved, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = resolved
	}

	root := cwd
	if gr := execenv.GitRootOrEmpty(env, cwd); gr != "" {
		root = gr
	}

	dirs := execenv.DirsFromRootToCwd(root, cwd)
	used := 0
	out := []InstructionDoc{}
	var entries []instructionDocEntry
	truncated := false
	for _, dir := range dirs {
		relDir := "."
		if r, err := filepath.Rel(root, dir); err == nil {
			relDir = r
		}
		for _, name := range filenames {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			path := filepath.Join(dir, name)
			if truncated {
				if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
					entries = append(entries, instructionDocEntry{path: projectDocKey(relDir, name), size: int(info.Size())})
				}
				continue
			}
			content, size, ok := readInstruction(path, projectDocByteBudget-used, false)
			if !ok {
				continue
			}
			key := projectDocKey(relDir, name)
			kept := size
			if size > projectDocByteBudget-used {
				content, kept = truncateDoc(content, projectDocByteBudget-used, projectDocTruncMark)
				truncated = true
			} else {
				used += size
			}
			out = append(out, InstructionDoc{Path: key, Content: content})
			entries = append(entries, instructionDocEntry{path: key, size: size, kept: kept})
		}
	}
	if !truncated {
		return out, nil
	}
	return out, &InstructionOverflow{project: entries}
}

func projectDocKey(relDir, name string) string {
	if relDir != "." && relDir != "" {
		return filepath.Join(relDir, name)
	}
	return name
}

// LoadInstructionDocs is a session's whole instruction set: the personal doc
// at userDocPath first, then the repo's project docs. The two byte budgets are
// separate, each the size of projectDocByteBudget, so a long personal doc can
// never silence a repo's instructions and a long repo doc can never silence
// the user's own; each side truncates with its own marker.
func LoadInstructionDocs(env execenv.ExecutionEnvironment, userDocPath string, filenames ...string) ([]InstructionDoc, *InstructionOverflow) {
	user, size, ok := loadUserDoc(userDocPath, projectDocByteBudget)
	project, overflow := LoadProjectDocs(env, filenames...)
	if !ok {
		if project == nil {
			project = []InstructionDoc{}
		}
		return project, overflow
	}
	if size > projectDocByteBudget {
		if overflow == nil {
			overflow = &InstructionOverflow{}
		}
		cut, kept := truncateDoc(user.Content, projectDocByteBudget, userDocTruncMark)
		user.Content = cut
		overflow.personal = instructionDocEntry{path: user.Path, size: size, kept: kept}
	}
	return append([]InstructionDoc{user}, project...), overflow
}

// Warning renders the file accounting with the caller's diagnostic path sanitizer.
func (o *InstructionOverflow) Warning(sanitizeWarningText func(string) string) events.WarningData {
	var parts []string
	if o.personal.size > 0 {
		parts = append(parts, formatInstructionOverflow("personal instruction doc", []instructionDocEntry{o.personal}, sanitizeWarningText))
	}
	if len(o.project) > 0 {
		parts = append(parts, formatInstructionOverflow("project instruction docs", o.project, sanitizeWarningText))
	}
	return events.WarningData{
		Source:  string(diagnostic.SourceEvener),
		Code:    "instruction_docs_truncated",
		Title:   "Instruction docs truncated",
		Message: strings.Join(parts, "; "),
		Hint:    fmt.Sprintf("Trim the listed instruction files or move reference details into linked docs so they fit within the %d KB budget.", projectDocByteBudget/1024),
	}
}

// LoadUserDoc reads the personal instructions file at path. ok is false when
// the path is empty or the file is missing or blank. Path is the display path
// the prompt labels the block with: the home directory collapsed to "~", so
// the model sees "~/.config/evener/AGENTS.md" rather than a machine-specific
// absolute path.
func LoadUserDoc(path string) (InstructionDoc, bool) {
	doc, _, ok := loadUserDoc(path, -1)
	return doc, ok
}

func loadUserDoc(path string, limit int) (InstructionDoc, int, bool) {
	path = strings.TrimSpace(path)
	if path == "" {
		return InstructionDoc{}, 0, false
	}
	content, size, ok := readInstruction(path, limit, true)
	if !ok {
		return InstructionDoc{}, 0, false
	}
	return InstructionDoc{Path: tildeCollapse(path), Content: content}, size, true
}

// Read one byte past the prompt budget to distinguish exact fits and locate
// a split rune. Only the standalone personal-doc reader requests the full file.
func readInstruction(path string, limit int, skipBlank bool) (string, int, bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, false
	}
	defer func() { _ = f.Close() }()
	var r io.Reader = f
	if limit >= 0 {
		r = io.LimitReader(f, int64(limit)+1)
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return "", 0, false
	}
	if limit < 0 || len(b) <= limit {
		return string(b), len(b), !skipBlank || len(bytes.TrimSpace(b)) != 0
	}
	// An oversized personal file can be blank, even when the prefix ends
	// partway through a whitespace rune. Decode across the read boundary.
	var tail io.Reader = f
	consumed := len(b)
	if skipBlank {
		reader := bufio.NewReader(io.MultiReader(bytes.NewReader(b), f))
		consumed = 0
		for {
			r, n, err := reader.ReadRune()
			if err != nil {
				return "", 0, false
			}
			consumed += n
			if !unicode.IsSpace(r) {
				break
			}
		}
		tail = reader
	}
	if info, err := f.Stat(); err == nil && info.Mode().IsRegular() && info.Size() >= int64(len(b)) {
		return string(b), int(info.Size()), true
	}
	// Streams have no reliable stat size. Count the rest without retaining it.
	n, err := io.Copy(io.Discard, tail)
	return string(b), consumed + int(n), err == nil
}

// tildeCollapse rewrites a path under the home directory as "~/...".
func tildeCollapse(path string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	rel, err := filepath.Rel(home, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return path
	}
	return "~/" + filepath.ToSlash(rel)
}

// truncateDoc cuts content to remain bytes, appends mark, and returns the
// truncated text along with the number of original content bytes kept.
func truncateDoc(content string, remain int, mark string) (string, int) {
	if remain < len(content) {
		remain = max(remain, 0)
		// The budget is bytes but the prompt must stay valid UTF-8, so the cut
		// lands on the last whole rune that fits.
		for remain > 0 && !utf8.RuneStart(content[remain]) {
			remain--
		}
		content = content[:remain]
	}
	kept := len(content)
	if !strings.HasSuffix(content, "\n") {
		content += "\n"
	}
	return content + mark + "\n", kept
}

func formatInstructionOverflow(label string, entries []instructionDocEntry, sanitizeWarningText func(string) string) string {
	var total int
	var actions, omitted, files []string
	for _, e := range entries {
		total += e.size
		p := cmp.Or(sanitizeWarningText(e.path), "(unnamed)")
		sizeStr := formatByteCount(e.size)
		files = append(files, p+" "+sizeStr)
		if e.kept == 0 && e.size > 0 {
			omitted = append(omitted, p)
		} else if e.kept < e.size {
			actions = append(actions, fmt.Sprintf("%s truncated (kept %s of %s)", p, formatByteCount(e.kept), sizeStr))
		}
	}
	if len(omitted) > 0 {
		actions = append(actions, "omitted "+strings.Join(omitted, ", "))
	}
	summary := fmt.Sprintf("%s (%s) exceeded the %d KB budget (%s): %s",
		label, formatByteCount(total), projectDocByteBudget/1024, formatByteCount(projectDocByteBudget), strings.Join(actions, ", "))
	if len(files) > 1 {
		summary += " (files: " + strings.Join(files, ", ") + ")"
	}
	return summary
}

func formatByteCount(n int) string {
	s := strconv.Itoa(n)
	var b strings.Builder
	b.Grow(len(s) + len(s)/3 + 2)
	for i := range len(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteByte(s[i])
	}
	b.WriteString(" B")
	return b.String()
}
