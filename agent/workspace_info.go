package agent

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/schema"
)

const (
	maxDirDepth  = 3   // how deep to show directories
	maxFileDepth = 2   // how deep to show files (shallower to save tokens)
	maxEntries   = 200 // cap tree entries to keep prompt manageable
)

// excludedDirs are directories skipped during workspace scanning.
var excludedDirs = map[string]bool{
	".git":          true,
	".hg":           true,
	".svn":          true,
	"node_modules":  true,
	"__pycache__":   true,
	".tox":          true,
	".mypy_cache":   true,
	".pytest_cache": true,
	"venv":          true,
	".venv":         true,
	".eggs":         true,
	"dist":          true,
	".cache":        true,
}

var (
	workspaceEntryInfo = os.DirEntry.Info
	workspaceReadDir   = os.ReadDir
)

// ScanWorkspace walks the working directory and returns structured context
// about its contents: a directory tree and build system information.
func ScanWorkspace(root string) schema.WorkspaceInfo {
	var ws schema.WorkspaceInfo

	entries, truncated, omitted, rootOmitted := walkTreeWithSummary(root, maxEntries)
	ws.Tree = formatTreeWithSummary(root, entries, truncated, omitted, rootOmitted, maxEntries)
	ws.BuildInfo = detectBuildSystem(root)

	return ws
}

// treeEntry represents a file or directory in the workspace.
type treeEntry struct {
	RelPath      string // relative to workspace root
	IsDir        bool
	Size         int64
	Depth        int
	OmittedBelow int
}

type treeNode struct {
	entry    treeEntry
	top      *treeNode
	children []*treeNode
}

func isEligibleWorkspaceEntry(de os.DirEntry, depth int) bool {
	name := de.Name()
	return !strings.HasPrefix(name, ".") && (de.IsDir() && !excludedDirs[name] || !de.IsDir() && depth <= maxFileDepth)
}

// walkTree collects directory entries up to maxDirDepth and entryLimit.
func walkTree(root string, entryLimit int) ([]treeEntry, bool) {
	entries, truncated, _, _ := walkTreeWithSummary(root, entryLimit)
	return entries, truncated
}

func walkTreeWithSummary(root string, entryLimit int) ([]treeEntry, bool, int, int) {
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return nil, false, 0, 0
	}

	rootNode := &treeNode{}
	parents := []*treeNode{rootNode}
	selectedCount := 0
	var truncated bool
	var omitted, rootOmitted int
	recordOmission := func(depth int, top *treeNode, count int) {
		truncated = true
		omitted += count
		if depth == 0 {
			rootOmitted += count
		} else if top != nil {
			top.entry.OmittedBelow += count
		}
	}

	for depth := 0; depth <= maxDirDepth && len(parents) > 0 && (selectedCount < entryLimit || !truncated); depth++ {
		candidates := make([][]os.DirEntry, len(parents))
		for pi, p := range parents {
			dirEntries, err := workspaceReadDir(filepath.Join(root, p.entry.RelPath))
			if err != nil {
				continue
			}
			var eligible []os.DirEntry
			for _, de := range dirEntries {
				if isEligibleWorkspaceEntry(de, depth) {
					eligible = append(eligible, de)
				}
			}
			if selectedCount >= entryLimit {
				if len(eligible) > 0 {
					recordOmission(depth, p.top, len(eligible))
				}
				continue
			}
			slices.SortFunc(eligible, func(a, b os.DirEntry) int {
				if a.IsDir() != b.IsDir() {
					if a.IsDir() {
						return -1
					}
					return 1
				}
				return strings.Compare(a.Name(), b.Name())
			})
			candidates[pi] = eligible
		}
		if selectedCount >= entryLimit {
			break
		}

		var nextParents []*treeNode
		nextIdx := make([]int, len(parents))
		for progressed := true; progressed && selectedCount < entryLimit; {
			progressed = false
			for pi := 0; pi < len(parents) && selectedCount < entryLimit; pi++ {
				p := parents[pi]
				idx := nextIdx[pi]
				if idx >= len(candidates[pi]) {
					continue
				}
				progressed = true
				nextIdx[pi] = idx + 1
				de := candidates[pi][idx]
				var size int64
				if fi, err := workspaceEntryInfo(de); err == nil {
					size = fi.Size()
				}
				child := &treeNode{entry: treeEntry{RelPath: filepath.Join(p.entry.RelPath, de.Name()), IsDir: de.IsDir(), Size: size, Depth: depth}, top: p.top}
				if depth == 0 {
					child.top = child
				}
				p.children = append(p.children, child)
				selectedCount++
				if child.entry.IsDir {
					nextParents = append(nextParents, child)
				}
			}
		}
		for pi, p := range parents {
			if rem := len(candidates[pi]) - nextIdx[pi]; rem > 0 {
				recordOmission(depth, p.top, rem)
			}
		}
		parents = nextParents
	}

	var entries []treeEntry
	var emit func(n *treeNode)
	emit = func(n *treeNode) {
		for _, c := range n.children {
			entries = append(entries, c.entry)
			if c.entry.IsDir {
				emit(c)
			}
		}
	}
	emit(rootNode)
	return entries, truncated, omitted, rootOmitted
}

// formatTree renders entries as a compact indented tree. Directories get their
// own lines; files within a directory are grouped on one comma-separated line.
func formatTree(root string, entries []treeEntry, truncated bool, entryLimit int) string {
	return formatTreeWithSummary(root, entries, truncated, 0, 0, entryLimit)
}

func formatTreeWithSummary(root string, entries []treeEntry, truncated bool, omitted, rootOmitted, entryLimit int) string {
	if len(entries) == 0 {
		return ""
	}

	var b strings.Builder
	b.WriteString(root)
	b.WriteString("/\n")

	var pendingFiles []string
	pendingDepth := -1

	flushFiles := func() {
		if len(pendingFiles) == 0 {
			return
		}
		indent := strings.Repeat("  ", pendingDepth+1)
		b.WriteString(indent)
		b.WriteString(strings.Join(pendingFiles, ", "))
		b.WriteString("\n")
		pendingFiles = nil
	}

	for _, e := range entries {
		if e.IsDir {
			flushFiles()
			indent := strings.Repeat("  ", e.Depth+1)
			b.WriteString(indent)
			b.WriteString(filepath.Base(e.RelPath))
			b.WriteString("/\n")
		} else {
			if e.Depth != pendingDepth {
				flushFiles()
				pendingDepth = e.Depth
			}
			pendingFiles = append(pendingFiles, filepath.Base(e.RelPath))
		}
	}
	flushFiles()

	if truncated {
		_, _ = fmt.Fprintf(&b, "  ... (truncated, >%d entries", entryLimit)
		if omitted > 0 {
			_, _ = fmt.Fprintf(&b, "; %d omitted", omitted)
			if rootOmitted > 0 {
				_, _ = fmt.Fprintf(&b, " (%d top-level)", rootOmitted)
			}
		}
		var partial []string
		for _, e := range entries {
			if e.Depth == 0 && e.IsDir && e.OmittedBelow > 0 {
				partial = append(partial, e.RelPath+"/")
			}
		}
		if len(partial) > 12 {
			partial = append(partial[:12], fmt.Sprintf("and %d more", len(partial)-12))
		}
		if len(partial) > 0 {
			_, _ = fmt.Fprintf(&b, "; not fully expanded: %s", strings.Join(partial, ", "))
		}
		b.WriteString(")\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// detectBuildSystem examines the workspace root for build system files and
// extracts useful metadata (targets, scripts, project type).
func detectBuildSystem(root string) string {
	var parts []string

	// Makefile: extract targets.
	if targets := parseMakefileTargets(filepath.Join(root, "Makefile")); len(targets) > 0 {
		parts = append(parts, "Makefile targets: "+strings.Join(targets, ", "))
	} else if targets := parseMakefileTargets(filepath.Join(root, "makefile")); len(targets) > 0 {
		parts = append(parts, "Makefile targets: "+strings.Join(targets, ", "))
	}

	// package.json: extract scripts.
	if scripts := parsePackageJsonScripts(filepath.Join(root, "package.json")); len(scripts) > 0 {
		parts = append(parts, "package.json scripts: "+strings.Join(scripts, ", "))
	}

	// CMakeLists.txt.
	if _, err := os.Stat(filepath.Join(root, "CMakeLists.txt")); err == nil {
		parts = append(parts, "CMake project (CMakeLists.txt)")
	}

	// go.mod.
	if b, err := os.ReadFile(filepath.Join(root, "go.mod")); err == nil {
		for line := range strings.SplitSeq(string(b), "\n") {
			if mod, ok := strings.CutPrefix(line, "module "); ok {
				parts = append(parts, "Go module (go.mod): "+mod)
				break
			}
		}
	}

	// Cargo.toml.
	if _, err := os.Stat(filepath.Join(root, "Cargo.toml")); err == nil {
		parts = append(parts, "Rust project (Cargo.toml)")
	}

	// pyproject.toml or setup.py.
	if _, err := os.Stat(filepath.Join(root, "pyproject.toml")); err == nil {
		parts = append(parts, "Python project (pyproject.toml)")
	} else if _, err := os.Stat(filepath.Join(root, "setup.py")); err == nil {
		parts = append(parts, "Python project (setup.py)")
	}

	// pytest.ini or setup.cfg with pytest section.
	if _, err := os.Stat(filepath.Join(root, "pytest.ini")); err == nil {
		parts = append(parts, "pytest configured (pytest.ini)")
	}

	// Dockerfile.
	if _, err := os.Stat(filepath.Join(root, "Dockerfile")); err == nil {
		parts = append(parts, "Dockerfile present")
	}
	if _, err := os.Stat(filepath.Join(root, "docker-compose.yml")); err == nil {
		parts = append(parts, "docker-compose.yml present")
	} else if _, err := os.Stat(filepath.Join(root, "docker-compose.yaml")); err == nil {
		parts = append(parts, "docker-compose.yaml present")
	}

	return strings.Join(parts, "\n")
}

// makefileAssignment matches a variable assignment operator (":=", "::=",
// "+=", "?=" or plain "="). A naive "has = but no :" test treats
// "LDFLAGS := x" as a rule named LDFLAGS, because ":=" contains both
// characters. Plain "=" (GNU make's recursive assignment) must be included
// too: without it, a line like "FUZZ_SEED_REPLAY = for m in …" reads as an
// assignment only as long as its value holds no colon — the moment it does
// (a sed expression, a host:port), the value's first colon gets parsed as a
// rule's, mining bogus targets out of it.
var makefileAssignment = regexp.MustCompile(`^[^:=#]*(::?=|\+=|\?=|=)`)

// makefileInclude matches an "include"/"-include" line, with or without the
// "$(dir $(lastword $(MAKEFILE_LIST)))" prefix make/*.mk-style splits use to
// resolve relative to the including file, capturing the path or glob.
var makefileInclude = regexp.MustCompile(`^-?include\s+(?:\$\(dir \$\(lastword \$\(MAKEFILE_LIST\)\)\))?(\S+)`)

// parseMakefileTargets extracts target names from a Makefile, following
// "include"/"-include" directives one level deep so a split Makefile (a root
// of variables and an include line, with rules living in included files)
// still yields its real targets. Only includes named targets (not pattern
// rules or implicit rules).
func parseMakefileTargets(path string) []string {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return nil
	}
	defer func() { _ = root.Close() }()

	var targets []string
	seen := make(map[string]bool)
	if !appendMakefileTargets(root, filepath.Base(path), &targets, seen, 0) {
		return nil
	}
	return targets
}

// appendMakefileTargets scans one Makefile, appending any targets it finds
// to *targets (skipping names already in seen), and follows include lines
// one level deeper (depth+1). Recursion is capped at depth 0: only a
// top-level include is followed, so an included file's own include lines
// are left alone. That bounds the recursion to a single hop, which is all
// the split Makefile needs, without requiring a visited-file cycle check.
// root confines every include read to the top-level Makefile's directory.
// Unlike Make itself, workspace discovery must not let an absolute path, ..,
// or an escaping symlink pull external file contents into the model prompt.
// Returns false on a scan error, telling the caller to discard the whole
// (now-partial) result rather than publish it as if it were complete.
func appendMakefileTargets(root *os.Root, path string, targets *[]string, seen map[string]bool, depth int) bool {
	f, err := root.Open(path)
	if err != nil {
		return true // an unreadable file (missing Makefile, bad include) isn't a scan error
	}
	defer func() { _ = f.Close() }() // read-only handle; close error is immaterial

	scanner := bufio.NewScanner(f)

	for scanner.Scan() {
		line := scanner.Text()

		// Skip comments and empty lines.
		if strings.HasPrefix(line, "#") || strings.TrimSpace(line) == "" {
			continue
		}

		// Skip lines starting with whitespace (recipe lines).
		if len(line) > 0 && (line[0] == '\t' || line[0] == ' ') {
			continue
		}

		// Skip variable assignments.
		if makefileAssignment.MatchString(line) {
			continue
		}

		// Follow includes one level deep: the split Makefile's root pulls in
		// make/*.mk, and the real targets live there.
		if m := makefileInclude.FindStringSubmatch(line); m != nil && depth == 0 {
			pattern := filepath.ToSlash(m[1])
			matches, _ := fs.Glob(root.FS(), pattern)
			for _, inc := range matches {
				if !appendMakefileTargets(root, inc, targets, seen, depth+1) {
					return false
				}
			}
			continue
		}

		// Target lines: "name:" or "name: deps"
		if idx := strings.Index(line, ":"); idx > 0 {
			// Skip pattern rules (contain %).
			targetPart := line[:idx]
			if strings.Contains(targetPart, "%") {
				continue
			}

			// Skip special targets.
			if strings.HasPrefix(targetPart, ".") {
				continue
			}

			// May have multiple targets: "a b c: deps"
			for t := range strings.FieldsSeq(targetPart) {
				t = strings.TrimSpace(t)
				if t != "" && !seen[t] {
					*targets = append(*targets, t)
					seen[t] = true
				}
			}
		}
	}

	// A scan error (I/O failure or a line over the 64KB token limit) looks
	// identical to a clean EOF unless we check Err(): Scan() returns false
	// for both. Treat a scan error the same as a file we couldn't open at
	// all, rather than silently returning a partial, misleadingly-"complete"
	// target list.
	return scanner.Err() == nil
}

// parsePackageJsonScripts extracts script names from a package.json file.
func parsePackageJsonScripts(path string) []string {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}

	var pkg struct {
		Scripts map[string]string `json:"scripts"`
	}
	if err := json.Unmarshal(b, &pkg); err != nil {
		return nil
	}

	return slices.Sorted(maps.Keys(pkg.Scripts))
}
