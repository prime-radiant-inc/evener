package agent

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"primeradiant.com/evener/agent/schema"
)

const (
	maxDirDepth  = 3   // how deep to show directories
	maxFileDepth = 2   // how deep to show files (shallower to save tokens)
	maxEntries   = 200 // cap tree entries to keep prompt manageable

	// maxWorkspaceMetaFileBytes is a backstop far above any real go.mod,
	// package.json or Makefile. It only stops a pathological file from
	// exhausting the daemon that hosts every session.
	maxWorkspaceMetaFileBytes = 16 << 20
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

	entries, truncated := walkTree(root, maxEntries)
	ws.Tree = formatTree(root, entries, truncated, maxEntries)
	ws.BuildInfo = detectBuildSystem(root)

	return ws
}

// treeEntry represents a file or directory in the workspace.
type treeEntry struct {
	RelPath string // relative to workspace root
	IsDir   bool
	Size    int64
	Depth   int
}

type treeNode struct {
	entry    treeEntry
	children []*treeNode
}

func isEligibleWorkspaceEntry(de os.DirEntry, depth int) bool {
	name := de.Name()
	return !strings.HasPrefix(name, ".") && (de.IsDir() && !excludedDirs[name] || !de.IsDir() && depth <= maxFileDepth)
}

// walkTree collects directory entries breadth-first with round-robin sibling
// selection up to maxDirDepth and entryLimit, returning them in tree order.
func walkTree(root string, entryLimit int) ([]treeEntry, bool) {
	info, err := os.Stat(root)
	if err != nil || !info.IsDir() {
		return nil, false
	}

	rootNode := &treeNode{}
	parents := []*treeNode{rootNode}
	selectedCount := 0
	truncated := false

	for depth := 0; depth <= maxDirDepth && len(parents) > 0 && (selectedCount < entryLimit || !truncated); depth++ {
		if selectedCount >= entryLimit {
			for _, p := range parents {
				dirEntries, _ := workspaceReadDir(filepath.Join(root, p.entry.RelPath))
				if slices.ContainsFunc(dirEntries, func(de os.DirEntry) bool { return isEligibleWorkspaceEntry(de, depth) }) {
					truncated = true
					break
				}
			}
			break
		}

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
				child := &treeNode{entry: treeEntry{RelPath: filepath.Join(p.entry.RelPath, de.Name()), IsDir: de.IsDir(), Size: size, Depth: depth}}
				p.children = append(p.children, child)
				selectedCount++
				if child.entry.IsDir {
					nextParents = append(nextParents, child)
				}
			}
		}
		for pi := range parents {
			if len(candidates[pi]) > nextIdx[pi] {
				truncated = true
				break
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
	return entries, truncated
}

// formatTree renders entries as a compact indented tree. Directories get their
// own lines; files within a directory are grouped on one comma-separated line.
func formatTree(root string, entries []treeEntry, truncated bool, entryLimit int) string {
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
		_, _ = fmt.Fprintf(&b, "  ... (truncated, >%d entries)\n", entryLimit)
	}
	return strings.TrimRight(b.String(), "\n")
}

// detectBuildSystem examines the workspace for build system files and
// extracts useful metadata (targets, scripts, project type). Every lookup goes
// through one os.Root, so no absolute path, "..", or symlink pulls a file from
// outside the workspace into the model prompt.
func detectBuildSystem(dir string) string {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return ""
	}
	defer func() { _ = root.Close() }() // read-only handle; close error is immaterial

	var parts []string

	// Makefile: extract targets.
	if targets := parseMakefileTargets(root, "Makefile"); len(targets) > 0 {
		parts = append(parts, "Makefile targets: "+strings.Join(targets, ", "))
	} else if targets := parseMakefileTargets(root, "makefile"); len(targets) > 0 {
		parts = append(parts, "Makefile targets: "+strings.Join(targets, ", "))
	}

	// package.json: extract scripts.
	if scripts := parsePackageJsonScripts(root, "package.json"); len(scripts) > 0 {
		parts = append(parts, "package.json scripts: "+strings.Join(scripts, ", "))
	}

	// CMakeLists.txt.
	if _, err := root.Stat("CMakeLists.txt"); err == nil {
		parts = append(parts, "CMake project (CMakeLists.txt)")
	}

	// go.mod.
	if b, ok := readWorkspaceMetaFile(root, "go.mod"); ok {
		for line := range strings.SplitSeq(string(b), "\n") {
			if mod, ok := strings.CutPrefix(line, "module "); ok {
				parts = append(parts, "Go module (go.mod): "+mod)
				break
			}
		}
	}

	// Cargo.toml.
	if _, err := root.Stat("Cargo.toml"); err == nil {
		parts = append(parts, "Rust project (Cargo.toml)")
	}

	// pyproject.toml or setup.py.
	if _, err := root.Stat("pyproject.toml"); err == nil {
		parts = append(parts, "Python project (pyproject.toml)")
	} else if _, err := root.Stat("setup.py"); err == nil {
		parts = append(parts, "Python project (setup.py)")
	}

	// pytest.ini or setup.cfg with pytest section.
	if _, err := root.Stat("pytest.ini"); err == nil {
		parts = append(parts, "pytest configured (pytest.ini)")
	}

	// Dockerfile.
	if _, err := root.Stat("Dockerfile"); err == nil {
		parts = append(parts, "Dockerfile present")
	}
	if _, err := root.Stat("docker-compose.yml"); err == nil {
		parts = append(parts, "docker-compose.yml present")
	} else if _, err := root.Stat("docker-compose.yaml"); err == nil {
		parts = append(parts, "docker-compose.yaml present")
	}

	return strings.Join(parts, "\n")
}

// readWorkspaceMetaFile reads one build-hint file inside root. Only a regular
// file within the cap counts; a FIFO, device, directory, link out of root, or
// oversized file reads as absent. The open is nonblocking so a FIFO cannot
// stall the scan waiting for a writer.
func readWorkspaceMetaFile(root *os.Root, name string) ([]byte, bool) {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }() // read-only handle; close error is immaterial

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	b, err := io.ReadAll(io.LimitReader(f, maxWorkspaceMetaFileBytes+1))
	if err != nil {
		return nil, false
	}
	if len(b) > maxWorkspaceMetaFileBytes {
		slog.Warn("workspace build hint skipped: file exceeds size cap", "file", name, "cap_bytes", maxWorkspaceMetaFileBytes)
		return nil, false
	}
	return b, true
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
func parseMakefileTargets(root *os.Root, name string) []string {
	var targets []string
	seen := make(map[string]bool)
	if !appendMakefileTargets(root, name, &targets, seen, 0) {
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
	b, ok := readWorkspaceMetaFile(root, path)
	if !ok {
		return true // an absent file (missing Makefile, bad include) isn't a scan error
	}

	scanner := bufio.NewScanner(bytes.NewReader(b))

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

	// A scan error (a line over the 64KB token limit) looks
	// identical to a clean EOF unless we check Err(): Scan() returns false
	// for both. Treat a scan error the same as a file we couldn't open at
	// all, rather than silently returning a partial, misleadingly-"complete"
	// target list.
	return scanner.Err() == nil
}

// parsePackageJsonScripts extracts script names from a package.json file.
func parsePackageJsonScripts(root *os.Root, name string) []string {
	b, ok := readWorkspaceMetaFile(root, name)
	if !ok {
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
