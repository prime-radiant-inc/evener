package execenv

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"unicode/utf8"

	gitignore "github.com/sabhiram/go-gitignore"
	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/searchresult"
	"primeradiant.com/evener/fuzz/oracle"
)

// FuzzBuildRipgrepArgs drives buildRipgrepArgsWithFilters — the pure
// ripgrep argument-vector core lifted out of Grep — over adversarial output
// modes, glob filters, patterns, and directories. Oracles (beyond never-panic):
//   - determinism;
//   - the fixed no-heading / no-color / line-buffered prefix is always the first four args;
//   - exactly one output-mode flag is present, at index 4, matching outputMode;
//   - "--null" follows it at index 5, so paths end in a NUL;
//   - "--max-filesize" follows at index 6 with grepMaxFileBytes as its value,
//     mirroring the native reader's per-file cap so an oversized file is
//     treated the same with and without ripgrep;
//   - "-i" appears in the option region iff caseInsensitive (at most once);
//   - "-g" appears iff the glob filter is non-blank, followed immediately by it;
//   - "-C" appears iff contextLines>0 AND outputMode is content/"", followed by
//     the count;
//   - a literal "--" always immediately precedes the pattern, so a pattern that
//     itself looks like a flag is never parsed as one;
//   - the pattern and directory are always the final two args, in that order.
func FuzzBuildRipgrepArgs(f *testing.F) {
	f.Add("content", false, "", "foo", "/root", 0)
	f.Add("files_with_matches", true, "*.go", "bar", "/root/sub", 2)
	f.Add("count", true, "  ", "baz", "rel", 3)
	f.Add("", false, "*.md", "--line-number", "/root", 0) // pattern that looks like a flag
	f.Add("content", false, "", "--font-size-body", "/root", 1)

	f.Fuzz(func(t *testing.T, outputMode string, caseInsensitive bool, globFilter, pattern, dir string, contextLines int) {
		filters := []string(nil)
		if strings.TrimSpace(globFilter) != "" {
			filters = []string{globFilter}
		}
		args := buildRipgrepArgsWithFilters(outputMode, caseInsensitive, filters, pattern, dir, contextLines)

		args2 := buildRipgrepArgsWithFilters(outputMode, caseInsensitive, filters, pattern, dir, contextLines)
		if len(args) != len(args2) {
			t.Fatalf("non-deterministic length: %d vs %d", len(args), len(args2))
		}
		for i := range args {
			if args[i] != args2[i] {
				t.Fatalf("non-deterministic arg[%d]: %q vs %q", i, args[i], args2[i])
			}
		}

		// Minimum shape: 4-arg prefix + 1 mode flag + "--null" +
		// "--max-filesize" + its value + "--" + pattern + dir.
		if len(args) < 11 {
			t.Fatalf("too few args: %v", args)
		}
		wantPrefix := []string{"--no-heading", "--color", "never", "--line-buffered"}
		for i, w := range wantPrefix {
			if args[i] != w {
				t.Fatalf("prefix[%d]=%q, want %q", i, args[i], w)
			}
		}

		// Exactly one output-mode flag, at index 4, matching outputMode.
		var wantMode string
		switch outputMode {
		case "files_with_matches":
			wantMode = "--files-with-matches"
		case "count":
			wantMode = "--count"
		default:
			wantMode = "--line-number"
		}
		if args[4] != wantMode {
			t.Fatalf("mode flag=%q, want %q for outputMode=%q", args[4], wantMode, outputMode)
		}
		if args[5] != "--null" {
			t.Fatalf("arg[5]=%q, want --null: %v", args[5], args)
		}
		if args[6] != "--max-filesize" {
			t.Fatalf("arg[6]=%q, want --max-filesize: %v", args[6], args)
		}
		if args[7] != strconv.Itoa(grepMaxFileBytes) {
			t.Fatalf("arg[7]=%q, want the read cap %d: %v", args[7], grepMaxFileBytes, args)
		}

		// The final three args are always "--", pattern, dir, in that order — the
		// "--" guarantees a dash-prefixed pattern is never mistaken for a flag.
		if args[len(args)-3] != "--" {
			t.Fatalf("third-to-last arg=%q, want a literal \"--\" separator: %v", args[len(args)-3], args)
		}
		if args[len(args)-2] != pattern {
			t.Fatalf("penultimate arg=%q, want pattern %q", args[len(args)-2], pattern)
		}
		if args[len(args)-1] != dir {
			t.Fatalf("final arg=%q, want dir %q", args[len(args)-1], dir)
		}

		// The option region past the fixed --null, --max-filesize, and its
		// value holds only the optional -i, -g<glob>, and -C<n>.
		mid := args[8 : len(args)-3]
		wantI := caseInsensitive
		wantG := strings.TrimSpace(globFilter) != ""
		wantC := contextLines > 0 && (outputMode == "" || outputMode == "content")
		iCount, gCount, cCount := 0, 0, 0
		for j := 0; j < len(mid); j++ {
			switch mid[j] {
			case "-i":
				iCount++
			case "-g":
				gCount++
				if j+1 >= len(mid) {
					t.Fatalf("-g without a following glob value: %v", mid)
				}
				if mid[j+1] != globFilter {
					t.Fatalf("-g value=%q, want %q", mid[j+1], globFilter)
				}
				j++ // skip the glob value
			case "-C":
				cCount++
				if j+1 >= len(mid) {
					t.Fatalf("-C without a following count value: %v", mid)
				}
				if mid[j+1] != strconv.Itoa(contextLines) {
					t.Fatalf("-C value=%q, want %q", mid[j+1], strconv.Itoa(contextLines))
				}
				j++ // skip the count value
			}
		}
		if wantI && iCount != 1 {
			t.Fatalf("caseInsensitive but -i count=%d: %v", iCount, mid)
		}
		if !wantI && iCount != 0 {
			t.Fatalf("not caseInsensitive but -i present: %v", mid)
		}
		if wantG && gCount != 1 {
			t.Fatalf("non-blank glob but -g count=%d: %v", gCount, mid)
		}
		if !wantG && gCount != 0 {
			t.Fatalf("blank glob but -g present: %v", mid)
		}
		if wantC && cCount != 1 {
			t.Fatalf("contextLines=%d, outputMode=%q but -C count=%d: %v", contextLines, outputMode, cCount, mid)
		}
		if !wantC && cCount != 0 {
			t.Fatalf("contextLines=%d, outputMode=%q but -C present: %v", contextLines, outputMode, mid)
		}
	})
}

// FuzzResolveGrepDir drives resolveGrepDir — the pure directory-resolution core
// shared by Grep's ripgrep and native-fallback arms. Oracles (beyond never-panic):
//   - determinism;
//   - a blank/whitespace path under an absolute root resolves to the root;
//   - an absolute path is returned verbatim (trimmed);
//   - the result is absolute whenever the root is absolute.
func FuzzResolveGrepDir(f *testing.F) {
	f.Add("", "/root")
	f.Add("   ", "/root")
	f.Add("sub/dir", "/root")
	f.Add("/abs/path", "/root")
	f.Add("rel", "relroot")

	f.Fuzz(func(t *testing.T, path, rootDir string) {
		got := resolveGrepDir(path, rootDir)
		if got2 := resolveGrepDir(path, rootDir); got != got2 {
			t.Fatalf("non-deterministic: %q vs %q", got, got2)
		}

		trimmed := strings.TrimSpace(path)
		if trimmed == "" && filepath.IsAbs(rootDir) {
			if got != rootDir {
				t.Fatalf("blank path under abs root=%q resolved to %q", rootDir, got)
			}
		}
		if filepath.IsAbs(trimmed) && got != trimmed {
			t.Fatalf("abs path %q resolved to %q, want verbatim", trimmed, got)
		}
		if filepath.IsAbs(rootDir) && !filepath.IsAbs(got) {
			t.Fatalf("abs root=%q but result %q is not absolute", rootDir, got)
		}
	})
}

// referenceIgnoreMatches is the walk matches() ran before the compiled-rule
// fold replaced it: one whole-file library matcher per directory, the first
// directory whose matcher says yes wins. It is the differential oracle's
// reference and must stay exactly that walk — a "simplification" here would
// test the new code against itself.
func referenceIgnoreMatches(matcher *gitignore.GitIgnore, relPath string, isDir bool) bool {
	rel := relPath
	if isDir {
		rel += "/"
	}
	return matcher.MatchesPath(rel)
}

// FuzzIgnoreSetMatches holds the ignore matcher to the whole-file library walk
// it replaced: whatever the rules and the candidate, the compiled-rule fold
// with its literal fast paths must answer exactly what the library's own
// matcher answers for the same file, or exclusion is no longer the exclusion
// every shipped test pinned.
func FuzzIgnoreSetMatches(f *testing.F) {
	f.Add("node_modules\n*.log\nbuild/\nsrc/*\n", "src/a/b", false)
	f.Add("node_modules\n*.log\nbuild/\nsrc/*\n", "node_modules", true)
	f.Add("build/\n", "buildx", false)        // the name-slash suffix quirk
	f.Add("build/\n", "x/buildy/z", false)    // the name-slash quirk mid-path
	f.Add("src/*\n", "src/", true)            // dir/* matches the directory itself
	f.Add("src/*\n", "sub/src/a/b", false)    // dir/* matches the whole subtree
	f.Add("*.log\n", "a.log/x", false)        // the suffix tail quirk
	f.Add("*.log\n", "x/y/a.logb.log", false) // the segment-prefix before the suffix
	f.Add("/foo\n!foo\nfoo\n", "foo", false)  // last matching rule wins
	f.Add("a\n!a\nb\n", "a", false)           // negation reverses within the file
	f.Add("!!x\n!#y\n", "x", false)           // the parser's second-char strip
	f.Add("!\n", "anything", false)           // a bare "!" negates everything
	f.Add("[ab]\n*.tmp\n", "a", false)        // regex shapes fall back
	f.Add("?at\n", "cat", false)              // "?" is a literal to the library
	f.Add("/anchored/only\nrel/*.md\n", "anchored/only", true)
	f.Add("/anchored/only\nrel/*.md\n", "x/anchored/only", false)
	f.Add("*.md\n!README.md\n", "docs/README.md", true)
	f.Add("a\n!\n", "a", false)                   // a bare "!" clears what came before
	f.Add("*\n! [a]\n", " a", false)              // a space-exposed negation resets the fold
	f.Add("  # [a]\n", " a", false)               // a space-exposed comment's pattern still matches
	f.Add("  #*.md\n", "notes.md", false)         // an indented comment still compiles live for the fold
	f.Add("*.md\n!##*.md\n", "##notes.md", false) // a second hash stays pattern text
	// The wrapper expressions the library builds do not cross a newline
	// (Go's regexp dot excludes it), while the segment tests do — the one
	// candidate shape the fast path must hand back to the whole matcher.
	f.Add("*.md\n", "a\nb/x.md", false) // a star rule needs a newline-free prefix to match
	f.Add("foo\n", "a\nb/foo", false)   // a name rule's alternation cannot cross the newline
	f.Add("  #\n", "a\nb", true)        // a bare marker's regex misses the newline dir
	f.Add("a\n!a*\r \n", "a", false)    // a trailing \r is pattern text, not trimmable

	f.Fuzz(func(t *testing.T, content string, relPath string, isDir bool) {
		if strings.ContainsRune(relPath, 0) {
			t.Skip("NUL in a candidate path is not a path")
		}
		fsys := fstest.MapFS{".gitignore": &fstest.MapFile{Data: []byte(content)}}
		set, err := loadIgnoreSet(t.Context(), fsys, nil, newGlobBudget("glob"), wholeBaseIgnoreScope())
		if err != nil {
			t.Skipf("the rules file refused to load: %v", err)
		}
		want := referenceIgnoreMatches(gitignore.CompileIgnoreLines(strings.Split(content, "\n")...), relPath, isDir)
		if got := set.matches(relPath, isDir); got != want {
			t.Fatalf("matches(%q, isDir=%v) = %v, want the whole-file matcher's %v; rules:\n%s",
				relPath, isDir, got, want, content)
		}
	})
}

// This file fuzzes the two non-subprocess filesystem helpers (local_search.go, local_exec.go) that
// read the real OS directly rather than the injectable afero.Fs seam:
//
//   - ListDirectory      — sorted, depth-limited recursive directory listing.
//   - injectLocalVenvPath — prepends a project's local virtualenv bin dir(s)
//                           onto PATH, probing the disk for their existence.
//
// Both are exercised over a per-run t.TempDir sandbox (never real disk outside
// the sandbox, never a subprocess). All identifiers are prefixed exfs_ to avoid
// colliding with the other filesystem fuzzers in this package (local_fuzz_test.go).

// ---------------------------------------------------------------------------
// ListDirectory
// ---------------------------------------------------------------------------

// exfs_FuzzListDirectory builds an arbitrary directory tree under a t.TempDir
// from the fuzzed spec, then drives ListDirectory over it. Oracles, checked
// after every call:
//
//   - never panic (the fuzz engine catches any panic as a failure);
//   - DETERMINISM: two listings of the same tree at the same depth are equal;
//   - GROUND TRUTH per entry: every returned entry resolves to a real on-disk
//     path whose Lstat metadata (IsDir / IsSymlink / IsExec / Size) matches the
//     reported fields, no entry is reported twice, and no entry sits deeper than
//     the requested depth;
//   - COMPLETENESS: the SET of returned names equals the set an independent
//     filepath.WalkDir traversal (a different traversal engine, so not a mirror
//     of the os.ReadDir recursion under test) collects under the same depth
//     bound — nothing dropped, nothing invented;
//   - ORDERING: the returned order equals a preorder DFS with lexicographically
//     sorted siblings, derived independently by sorting the returned names on
//     their path-component key.
//
// It also confirms the top-level error path: listing a path that does not exist
// returns an error and a nil slice.
//
// SAFETY: a fresh t.TempDir per run; no disk outside it, no subprocess.
func FuzzExfsListDirectory(f *testing.F) {
	f.Add("a.txt\nb/c.txt\nd/\n", 2, false, false)
	f.Add("z.sh\na/b/c/deep.txt\n", 3, true, false)
	f.Add("one\ntwo\nthree\n", 1, false, true)
	f.Add("dir/\ndir/nested/\ndir/nested/leaf", 5, true, true)
	f.Add("", 1, false, false)
	f.Add("../escape\n/abs/path\n./rel", 2, false, false)
	f.Add("same\nsame\nsame/child", 4, false, false)

	f.Fuzz(func(t *testing.T, spec string, depth int, mkExec, mkSym bool) {
		// Bound the spec so a pathological tree can't turn a correct O(entries)
		// listing into a multi-second exec; the logic is fully exercised by
		// small trees.
		if len(spec) > 4096 {
			return
		}
		if depth > 64 {
			depth = 64
		}
		if depth < -8 {
			depth = -8
		}

		root := t.TempDir()
		exfs_buildTree(t, root, spec, mkExec, mkSym)

		env := NewLocalExecutionEnvironment(root)

		// DETERMINISM (and the never-panic / never-error-on-a-real-dir guard).
		list := func(struct{}) []DirEntry {
			out, err := env.ListDirectory(".", depth)
			if err != nil {
				t.Fatalf("ListDirectory(%q, %d) on an existing root errored: %v", ".", depth, err)
			}
			return out
		}
		oracle.Deterministic(t, list, struct{}{}, exfs_dirEntriesEqual)

		out, _ := env.ListDirectory(".", depth)

		effDepth := depth
		if effDepth <= 0 {
			effDepth = 1
		}

		// GROUND TRUTH per entry + no duplicates + depth bound.
		seen := map[string]bool{}
		for _, e := range out {
			if seen[e.Name] {
				t.Fatalf("ListDirectory returned duplicate entry %q", e.Name)
			}
			seen[e.Name] = true

			comps := strings.Count(e.Name, string(filepath.Separator)) + 1
			if comps > effDepth {
				t.Fatalf("entry %q is %d levels deep, exceeds depth %d", e.Name, comps, effDepth)
			}

			abs := filepath.Join(root, filepath.FromSlash(e.Name))
			info, err := os.Lstat(abs)
			if err != nil {
				t.Fatalf("returned entry %q does not exist on disk: %v", e.Name, err)
			}
			isSym := info.Mode()&os.ModeSymlink != 0
			if e.IsSymlink != isSym {
				t.Fatalf("entry %q IsSymlink=%v but disk says %v", e.Name, e.IsSymlink, isSym)
			}
			if e.IsDir != info.IsDir() {
				t.Fatalf("entry %q IsDir=%v but disk says %v", e.Name, e.IsDir, info.IsDir())
			}
			if e.IsDir {
				continue
			}
			// ListDirectory populates Size and IsExec from the same Lstat-based
			// FileInfo that ent.Info() returns for non-directory entries.
			if e.Size != info.Size() {
				t.Fatalf("entry %q Size=%d but disk says %d", e.Name, e.Size, info.Size())
			}
			wantExec := info.Mode()&0o111 != 0
			if e.IsExec != wantExec {
				t.Fatalf("entry %q IsExec=%v but disk mode %v says %v", e.Name, e.IsExec, info.Mode(), wantExec)
			}
		}

		// COMPLETENESS: the returned name set equals an independent walk's set.
		want := exfs_walkNames(root, effDepth)
		if len(want) != len(seen) {
			t.Fatalf("entry count mismatch: ListDirectory=%d independent-walk=%d\n got =%v\n want=%v",
				len(seen), len(want), exfs_sortedKeys(seen), exfs_sortedKeys(want))
		}
		for name := range want {
			if !seen[name] {
				t.Fatalf("ListDirectory dropped entry %q present in independent walk", name)
			}
		}

		// ORDERING: returned order is a preorder DFS with sorted siblings.
		names := make([]string, len(out))
		for i, e := range out {
			names[i] = e.Name
		}
		wantOrder := append([]string(nil), names...)
		sort.SliceStable(wantOrder, func(i, j int) bool { return exfs_dfsLess(wantOrder[i], wantOrder[j]) })
		for i := range names {
			if names[i] != wantOrder[i] {
				t.Fatalf("ordering not preorder-DFS-sorted at %d\n got =%v\n want=%v", i, names, wantOrder)
			}
		}

		// Top-level error path: a nonexistent directory must error with a nil slice.
		absent := "exfs_no_such_dir_xyzzy/leaf"
		if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(absent))); err != nil {
			got, err := env.ListDirectory(absent, effDepth)
			if err == nil {
				t.Fatalf("ListDirectory(%q) on a missing path returned no error", absent)
			}
			if got != nil {
				t.Fatalf("ListDirectory(%q) on a missing path returned entries: %v", absent, got)
			}
		}
	})
}

// exfs_buildTree materializes the fuzzed spec as files and directories under
// root. Each non-empty line is one relative path; a trailing '/' makes it a
// directory, otherwise it is a file whose contents (hence size) are its own
// path. Paths that are absolute or escape root are skipped, so nothing lands
// outside the sandbox. When mkExec is set the first regular file is made
// executable; when mkSym is set a symlink is added — this is how the IsExec /
// IsSymlink branches of ListDirectory get exercised. Build failures (e.g. a
// file path whose parent is already a file) are ignored: every oracle reads the
// resulting state back from disk, so the on-disk truth is what matters.
func exfs_buildTree(t *testing.T, root, spec string, mkExec, mkSym bool) {
	t.Helper()
	var firstFile string
	count := 0
	for ln := range strings.SplitSeq(spec, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		isDir := strings.HasSuffix(ln, "/")
		rel := filepath.Clean(strings.Trim(ln, "/"))
		if rel == "." || rel == ".." || filepath.IsAbs(rel) || exfs_escapes(rel) {
			continue
		}
		count++
		if count > 64 {
			break
		}
		abs := filepath.Join(root, rel)
		if isDir {
			_ = os.MkdirAll(abs, 0o755)
			continue
		}
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			continue
		}
		// Don't clobber an existing directory with a file.
		if fi, err := os.Lstat(abs); err == nil && fi.IsDir() {
			continue
		}
		if err := os.WriteFile(abs, []byte(rel), 0o644); err != nil {
			continue
		}
		if firstFile == "" {
			firstFile = abs
		}
	}
	if mkExec && firstFile != "" {
		_ = os.Chmod(firstFile, 0o755)
	}
	if mkSym {
		link := filepath.Join(root, "exfs_link")
		if _, err := os.Lstat(link); err != nil {
			target := firstFile
			if target == "" {
				target = root
			}
			_ = os.Symlink(target, link)
		}
	}
}

// exfs_escapes reports whether a cleaned relative path steps outside its root
// via a leading "..".
func exfs_escapes(rel string) bool {
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// exfs_walkNames independently collects the set of entry names ListDirectory
// should return for root at the given (already >=1) depth, using filepath.WalkDir
// rather than the os.ReadDir recursion under test. Like ListDirectory, WalkDir
// does not descend into symlinked directories, so the two agree on which entries
// exist within the depth bound.
func exfs_walkNames(root string, depth int) map[string]bool {
	res := map[string]bool{}
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // mirror ListDirectory's best-effort tolerance of unreadable dirs
		}
		if p == root {
			return nil
		}
		// p is always root or a descendant of it, so trimming the root prefix
		// yields the same relative path filepath.Rel would, without the error arm.
		rel := strings.TrimPrefix(p, root+string(filepath.Separator))
		comps := strings.Count(rel, string(filepath.Separator)) + 1
		if comps > depth {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		res[rel] = true
		return nil
	})
	return res
}

// exfs_dfsLess orders two slash-or-separator paths by their components: a parent
// sorts before its descendants, and siblings sort lexicographically. This is the
// preorder-DFS-with-sorted-siblings order ListDirectory emits.
func exfs_dfsLess(a, b string) bool {
	ca := strings.Split(a, string(filepath.Separator))
	cb := strings.Split(b, string(filepath.Separator))
	for i := 0; i < len(ca) && i < len(cb); i++ {
		if ca[i] != cb[i] {
			return ca[i] < cb[i]
		}
	}
	return len(ca) < len(cb)
}

// exfs_dirEntriesEqual compares two DirEntry slices field-for-field in order.
func exfs_dirEntriesEqual(a, b []DirEntry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// exfs_sortedKeys returns the keys of a set, sorted, for stable failure output.
func exfs_sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// ---------------------------------------------------------------------------
// injectLocalVenvPath
// ---------------------------------------------------------------------------

// exfs_FuzzInjectLocalVenvPath drives injectLocalVenvPath over a fuzzed
// environment slice and a fixed pair of roots under a t.TempDir, with the
// presence of each candidate ".venv"/"venv" bin directory selected by venvBits
// so the disk-probe branches are all reachable. Oracles:
//
//   - never panic;
//   - DETERMINISM: two calls on identical inputs return equal slices (the
//     function's map usage must not leak iteration order into the result);
//   - IDEMPOTENCE: injecting into an already-injected environment is a no-op,
//     because every prepended dir is now already on PATH and gets filtered out;
//   - GROUND TRUTH: every directory the function prepends onto PATH is a real
//     on-disk "<root>/{.venv,venv}/{bin,Scripts}" directory (it never invents a
//     path), the prepended dirs are distinct, and the original PATH value is
//     preserved verbatim as a suffix;
//   - IDENTITY: when no candidate venv bin dir exists, the environment is
//     returned unchanged.
//
// SAFETY: a fresh t.TempDir per run; no disk outside it, no subprocess.
func FuzzExfsInjectLocalVenvPath(f *testing.F) {
	f.Add("PATH=/usr/bin:/bin\nHOME=/home/x", uint8(0))
	f.Add("PATH=/usr/bin", uint8(0b0001))
	f.Add("FOO=bar", uint8(0b1010))
	f.Add("", uint8(0b1111))
	f.Add("PATH=", uint8(0b0101))
	f.Add("PATH=/a:/b:/c\nX=1\nY=2", uint8(0b1111))
	f.Add("PATH=/a:: /b", uint8(0b1111)) // empty + whitespace-only PATH segments

	f.Fuzz(func(t *testing.T, envSpec string, venvBits uint8) {
		if len(envSpec) > 4096 {
			return
		}
		root := t.TempDir()
		r0 := filepath.Join(root, "root0")
		r1 := filepath.Join(root, "root1")
		if err := os.MkdirAll(r0, 0o755); err != nil {
			t.Fatalf("mkdir r0: %v", err)
		}
		if err := os.MkdirAll(r1, 0o755); err != nil {
			t.Fatalf("mkdir r1: %v", err)
		}

		binDir := "bin"
		if runtime.GOOS == "windows" {
			binDir = "Scripts"
		}
		mk := func(cond bool, base, kind string) {
			if cond {
				_ = os.MkdirAll(filepath.Join(base, kind, binDir), 0o755)
			}
		}
		mk(venvBits&1 != 0, r0, ".venv")
		mk(venvBits&2 != 0, r0, "venv")
		mk(venvBits&4 != 0, r1, ".venv")
		mk(venvBits&8 != 0, r1, "venv")

		env := exfs_parseEnv(envSpec)
		// Roots deliberately carry whitespace, a duplicate, and an empty entry
		// to exercise the trim/dedup/skip logic.
		roots := []string{" " + r0 + " ", r0, r1, "", r1}

		det := func(struct{}) []string {
			return injectLocalVenvPath(exfs_cloneStrs(env), append([]string(nil), roots...))
		}
		oracle.Deterministic(t, det, struct{}{}, exfs_strsEqual)

		got := injectLocalVenvPath(exfs_cloneStrs(env), append([]string(nil), roots...))

		// IDEMPOTENCE.
		got2 := injectLocalVenvPath(exfs_cloneStrs(got), append([]string(nil), roots...))
		if !exfs_strsEqual(got, got2) {
			t.Fatalf("injectLocalVenvPath not idempotent\n once =%v\n twice=%v", got, got2)
		}

		exfs_checkInject(t, env, got, r0, r1, binDir)
	})
}

// exfs_checkInject verifies the ground-truth PATH invariants of an
// injectLocalVenvPath result against the on-disk state.
func exfs_checkInject(t *testing.T, env, got []string, r0, r1, binDir string) {
	t.Helper()

	// The candidate venv bin dirs that actually exist on disk, in the order the
	// function considers them: root order (r0 before r1), .venv before venv.
	var diskVenv []string
	for _, root := range []string{r0, r1} {
		for _, kind := range []string{".venv", "venv"} {
			cand := filepath.Join(root, kind, binDir)
			if info, err := os.Stat(cand); err == nil && info.IsDir() {
				diskVenv = append(diskVenv, cand)
			}
		}
	}
	diskVenvSet := map[string]bool{}
	for _, d := range diskVenv {
		diskVenvSet[d] = true
	}

	origIdx, origPath, hadPath := exfs_findPath(env)

	// IDENTITY: with no candidate venv dirs (or an empty env), nothing changes.
	if len(env) == 0 || len(diskVenv) == 0 {
		if !exfs_strsEqual(got, env) {
			t.Fatalf("no venv dirs / empty env but result changed\n env=%v\n got=%v", env, got)
		}
		return
	}

	// Non-PATH entries must be preserved identically and in order.
	gotIdx, gotPath, gotHasPath := exfs_findPath(got)
	if !gotHasPath {
		t.Fatalf("result has no PATH entry\n env=%v\n got=%v", env, got)
	}
	if err := exfs_sameExceptPath(env, got); err != nil {
		t.Fatalf("non-PATH entries altered: %v\n env=%v\n got=%v", err, env, got)
	}
	if hadPath && gotIdx != origIdx {
		t.Fatalf("PATH entry moved from index %d to %d", origIdx, gotIdx)
	}

	// The original PATH value must survive verbatim as a suffix, and the dirs
	// prepended ahead of it must all be real venv bin dirs the disk agrees on.
	var prepended []string
	if hadPath && origPath != "" {
		if !strings.HasSuffix(gotPath, origPath) {
			t.Fatalf("original PATH not preserved as suffix\n orig=%q\n got =%q", origPath, gotPath)
		}
		pre := strings.TrimSuffix(gotPath, origPath)
		pre = strings.TrimSuffix(pre, string(os.PathListSeparator))
		if pre != "" {
			prepended = strings.Split(pre, string(os.PathListSeparator))
		}
	} else if gotPath != "" {
		// No PATH entry, or an empty one: the whole value is the prepend.
		prepended = strings.Split(gotPath, string(os.PathListSeparator))
	}

	seen := map[string]bool{}
	for _, d := range prepended {
		if !diskVenvSet[d] {
			t.Fatalf("prepended PATH segment %q is not a real venv bin dir on disk\n disk=%v", d, diskVenv)
		}
		if seen[d] {
			t.Fatalf("prepended PATH segment %q appears more than once", d)
		}
		seen[d] = true
	}

	// If a candidate venv dir exists that was NOT already on the original PATH,
	// the function must have prepended at least one dir.
	origSet := exfs_pathSegSet(origPath)
	newFound := false
	for _, d := range diskVenv {
		if !origSet[d] {
			newFound = true
			break
		}
	}
	if newFound && len(prepended) == 0 {
		t.Fatalf("venv dir exists off-PATH but nothing was prepended\n disk=%v\n orig=%q", diskVenv, origPath)
	}
}

// exfs_parseEnv turns a newline-separated spec into an environment slice, one
// entry per non-empty line, verbatim (entries need not contain '=').
func exfs_parseEnv(spec string) []string {
	var out []string
	for ln := range strings.SplitSeq(spec, "\n") {
		if ln == "" {
			continue
		}
		out = append(out, ln)
	}
	return out
}

// exfs_findPath returns the index and value of the PATH= entry in env, and
// whether one was present.
func exfs_findPath(env []string) (int, string, bool) {
	for i, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			return i, v, true
		}
	}
	return -1, "", false
}

// exfs_sameExceptPath checks that env and got have identical entries in identical
// order apart from PATH= entries, whose values may differ.
func exfs_sameExceptPath(env, got []string) error {
	strip := func(s []string) []string {
		out := make([]string, 0, len(s))
		for _, kv := range s {
			if strings.HasPrefix(kv, "PATH=") {
				continue
			}
			out = append(out, kv)
		}
		return out
	}
	a, b := strip(env), strip(got)
	if !exfs_strsEqual(a, b) {
		return fmt.Errorf("non-PATH entries differ: %v vs %v", a, b)
	}
	return nil
}

// exfs_pathSegSet returns the set of non-empty, trimmed segments of a PATH value.
func exfs_pathSegSet(path string) map[string]bool {
	set := map[string]bool{}
	if path == "" {
		return set
	}
	for p := range strings.SplitSeq(path, string(os.PathListSeparator)) {
		p = strings.TrimSpace(p)
		if p != "" {
			set[p] = true
		}
	}
	return set
}

// exfs_cloneStrs returns a fresh copy so an in-place PATH rewrite by
// injectLocalVenvPath cannot bleed across the determinism/idempotence calls.
func exfs_cloneStrs(s []string) []string { return append([]string(nil), s...) }

// exfs_strsEqual reports element-wise equality of two string slices.
func exfs_strsEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// fuzzRoot is the logical working directory both fuzz filesystem lanes are
// rooted at. It is a path that does not exist on any real machine, so
// ensureUnderRoot's EvalSymlinks probe takes its not-found fallback identically
// on the MemMapFs lane and on the BasePathFs-over-OsFs lane — the two lanes see
// byte-identical logical paths, which is what makes the differential sound.
const fuzzRoot = "/fuzzroot"

// fuzzTarget is the single file every filesystem fuzzer seeds and edits/reads.
const fuzzTarget = "target.txt"

// newFuzzEnv builds a LocalExecutionEnvironment rooted at fuzzRoot over the
// given afero.Fs, with fuzzRoot pre-created so WriteFile/EditFile's parent-dir
// handling has somewhere to land. It seeds fuzzTarget with content. The
// environment never spawns a subprocess in these tests: only ReadFile /
// WriteFile / EditFile are exercised, all of which route through the injected
// fs.
func newFuzzEnv(t *testing.T, fs afero.Fs, content []byte) (*LocalExecutionEnvironment, string) {
	t.Helper()
	if err := fs.MkdirAll(fuzzRoot, 0o755); err != nil {
		t.Fatalf("mkdir root: %v", err)
	}
	abs := filepath.Join(fuzzRoot, fuzzTarget)
	if err := afero.WriteFile(fs, abs, content, 0o644); err != nil {
		t.Fatalf("seed file: %v", err)
	}
	env := NewLocalExecutionEnvironment(fuzzRoot).SetFs(fs)
	return env, abs
}

// FuzzEditFile drives EditFile — exact replace, whitespace-normalized fuzzy
// fallback, and the nearest-region diagnostic on a miss — over an in-memory
// filesystem, checking three oracles after every call:
//
//   - never panic (the harness catches any panic as a failure);
//   - ATOMICITY: when EditFile reports failure, the file is byte-for-byte
//     unchanged (a failed edit must never partially write);
//   - CORE-REPLACE TEETH: when the edit succeeds AND the original contained
//     oldString verbatim (so the exact, non-fuzzy branch ran) AND newString does
//     not itself contain oldString (so a replacement cannot reintroduce it), the
//     resulting bytes equal the independently computed LF strings.Replace /
//     ReplaceAll result on LF inputs, or preserve BOM + CRLF line endings on
//     CRLF/BOM inputs. The guard skips the fuzzy branch (whose match we do not
//     try to predict), lone-CR collisions, and the newString⊇oldString trap that would make
//     "oldString gone" a false expectation.
//
// SAFETY: MemMapFs only; no real disk, no subprocess.
func FuzzEditFile(f *testing.F) {
	f.Add("hello world\n", "world", "there", false)
	f.Add("a\na\na\n", "a", "b", true)
	f.Add("a\na\na\n", "a", "b", false)
	f.Add("  indented  line  \n", "indented line", "X", false)
	f.Add("one\ntwo\nthree\n", "two\nthree", "TWO\nTHREE", false)
	f.Add("keep exactly this line here", "keep this line", "y", false)
	f.Add("x", "x", "xx", true)
	f.Add("", "", "", false)
	f.Add("abc", "", "z", true)
	f.Add("\xEF\xBB\xBFhello\r\nworld\r\n", "hello", "HI\nTHERE", false)
	f.Add("a\r\nb\nc\r\n", "a\r\n", "A1\r\nA2\r\n", false)

	f.Fuzz(func(t *testing.T, content, oldString, newString string, replaceAll bool) {
		fs := afero.NewMemMapFs()
		env, abs := newFuzzEnv(t, fs, []byte(content))

		before := readOrEmpty(t, fs, abs)
		msg, err := env.EditFile(fuzzTarget, oldString, newString, replaceAll)
		after := readOrEmpty(t, fs, abs)

		if err != nil {
			if !bytes.Equal(before, after) {
				t.Fatalf("EditFile failed but mutated the file (atomicity broken)\n old=%q\n new=%q\n before=%q\n after=%q\n err=%v",
					oldString, newString, before, after, err)
			}
			return
		}

		if !strings.HasPrefix(msg, "edited ") {
			t.Fatalf("EditFile success message not well-formed: %q", msg)
		}

		// Core-replace teeth: only when the exact (non-fuzzy) branch ran and a
		// replacement cannot reintroduce oldString.
		bom := []byte(nil)
		body := before
		if bytes.HasPrefix(before, []byte{0xEF, 0xBB, 0xBF}) {
			bom = before[:3]
			body = before[3:]
		}
		lfBody := strings.ReplaceAll(string(body), "\r\n", "\n")
		oldLF := strings.ReplaceAll(oldString, "\r\n", "\n")
		newLF := strings.ReplaceAll(newString, "\r\n", "\n")
		if oldLF != "" && strings.Contains(lfBody, oldLF) && !strings.Contains(newLF, oldLF) {
			pureLF := len(bom) == 0 && !bytes.Contains(body, []byte("\r\n")) && !strings.Contains(oldString, "\r\n") && !strings.Contains(newString, "\r\n")
			if pureLF {
				var expected string
				if replaceAll {
					expected = strings.ReplaceAll(string(before), oldString, newString)
				} else {
					// Non-replaceAll success implies the exact-match count was 1.
					expected = strings.Replace(string(before), oldString, newString, 1)
				}
				if string(after) != expected {
					t.Fatalf("EditFile exact-replace mismatch\n old=%q new=%q replaceAll=%v\n before=%q\n after=%q\n want=%q",
						oldString, newString, replaceAll, before, after, expected)
				}
				return
			}
			if !bytes.HasPrefix(after, bom) {
				t.Fatalf("EditFile dropped leading BOM\n before=%q\n after=%q", before, after)
			}
			if !strings.Contains(newLF, "\r") {
				var expectedLF string
				if replaceAll {
					expectedLF = strings.ReplaceAll(lfBody, oldLF, newLF)
				} else {
					expectedLF = strings.Replace(lfBody, oldLF, newLF, 1)
				}
				if gotLF := strings.ReplaceAll(string(after[len(bom):]), "\r\n", "\n"); gotLF != expectedLF {
					t.Fatalf("EditFile CRLF/BOM LF-normalized mismatch\n old=%q new=%q replaceAll=%v\n before=%q\n after=%q\n wantLF=%q",
						oldString, newString, replaceAll, before, after, expectedLF)
				}
				pureCRLF := bytes.Contains(body, []byte("\r\n")) && !bytes.Contains(bytes.ReplaceAll(body, []byte("\r\n"), nil), []byte("\n"))
				if pureCRLF {
					wantCRLF := string(bom) + strings.ReplaceAll(expectedLF, "\n", "\r\n")
					if string(after) != wantCRLF {
						t.Fatalf("EditFile CRLF-preserving mismatch\n old=%q new=%q replaceAll=%v\n before=%q\n after=%q\n want=%q",
							oldString, newString, replaceAll, before, after, wantCRLF)
					}
				}
			}
		}
	})
}

// FuzzEditFileDifferential is the seam guard: the identical EditFile operation
// run through two environments whose ONLY difference is the injected afero.Fs —
// one an OS filesystem sandboxed under a t.TempDir (BasePathFs over OsFs), the
// other a pure in-memory MemMapFs — must agree on (error-ness, returned
// message, resulting file bytes). Production defaults to OsFs, so any divergence
// means the memory lane and the disk lane compute EditFile differently, which
// would make every MemMapFs-based fuzzer above unsound.
//
// SAFETY: the OS lane writes only beneath a t.TempDir (BasePathFs pins every
// path under it); the mem lane never touches disk. No subprocess.
func FuzzEditFileDifferential(f *testing.F) {
	f.Add("hello world\n", "world", "there", false)
	f.Add("a\na\na\n", "a", "b", true)
	f.Add("  indented  line  \n", "indented line", "X", false)
	f.Add("one\ntwo\nthree\n", "two\nthree", "TWO\nTHREE", false)
	f.Add("nomatch here", "totally absent string", "y", false)
	f.Add("", "", "", true)
	f.Add("\xEF\xBB\xBFone\r\ntwo\r\n", "two", "TWO\nLINE", false)

	f.Fuzz(func(t *testing.T, content, oldString, newString string, replaceAll bool) {
		osFs := afero.NewBasePathFs(afero.NewOsFs(), t.TempDir())
		memFs := afero.NewMemMapFs()

		osEnv, osAbs := newFuzzEnv(t, osFs, []byte(content))
		memEnv, memAbs := newFuzzEnv(t, memFs, []byte(content))

		osMsg, osErr := osEnv.EditFile(fuzzTarget, oldString, newString, replaceAll)
		memMsg, memErr := memEnv.EditFile(fuzzTarget, oldString, newString, replaceAll)

		if (osErr == nil) != (memErr == nil) {
			t.Fatalf("error parity broken: os=%v mem=%v", osErr, memErr)
		}
		if osMsg != memMsg {
			t.Fatalf("message diverged: os=%q mem=%q", osMsg, memMsg)
		}
		osBytes := readOrEmpty(t, osFs, osAbs)
		memBytes := readOrEmpty(t, memFs, memAbs)
		if !bytes.Equal(osBytes, memBytes) {
			t.Fatalf("resulting bytes diverged across filesystems\n os =%q\n mem=%q", osBytes, memBytes)
		}
		if osErr == nil {
			if !strings.HasPrefix(osMsg, "edited ") {
				t.Fatalf("successful EditFile returned unexpected message %q", osMsg)
			}
			if bytes.Equal(osBytes, []byte(content)) {
				t.Fatalf("successful EditFile left bytes unchanged: %q", osBytes)
			}
		}
	})
}

// FuzzReadFileWindow drives ReadFile's line windowing (offset/limit clamping,
// CRLF normalization, base64 image/document short-circuit, NUL binary
// rejection) over an in-memory filesystem. Oracles:
//
//   - never panic;
//   - DETERMINISM: two reads of the same file with the same window are equal;
//   - a NUL-byte file errors, a NUL-free file does not;
//   - the base64 short-circuit round-trips: the encoded payload decodes back to
//     the exact file bytes;
//   - the text window is EXACTLY the reference window: line numbers start at the
//     clamped offset, are contiguous, and each row's text is the corresponding
//     CRLF-normalized file line — reconstructed independently and compared byte
//     for byte.
//
// SAFETY: MemMapFs only; no real disk, no subprocess.
func FuzzReadFileWindow(f *testing.F) {
	f.Add("one\ntwo\nthree\n", 1, 2000)
	f.Add("a\r\nb\r\nc", 2, 1)
	f.Add("only line", 0, 0)
	f.Add("l1\nl2\nl3\nl4\nl5", 3, 2)
	f.Add("past end", 99, 5)
	f.Add("has\x00nul", 1, 10)
	f.Add(string([]byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 1, 2}), 1, 10)
	f.Add("%PDF-1.7 stuff", 1, 10)
	f.Add("", 1, 2000)

	f.Fuzz(func(t *testing.T, content string, offset, limit int) {
		// Bound input size so a multi-megabyte all-newlines file (millions of
		// numbered rows, formatted three times per exec) can't turn a correct
		// but O(lines) read into a multi-second exec. The logic under test is
		// fully exercised by modest inputs; this only keeps the search fast.
		if len(content) > 1<<16 {
			return
		}
		fs := afero.NewMemMapFs()
		env, _ := newFuzzEnv(t, fs, []byte(content))

		var op, lp *int
		if offset != 0 {
			op = &offset
		}
		if limit != 0 {
			lp = &limit
		}

		read := func(struct{}) readResult {
			out, err := env.ReadFile(fuzzTarget, op, lp)
			return readResult{out: out, errStr: errString(err)}
		}
		oracle.Deterministic(t, read, struct{}{}, func(a, b readResult) bool { return a == b })

		out, err := env.ReadFile(fuzzTarget, op, lp)

		hasNUL := bytes.IndexByte([]byte(content), 0) >= 0
		if err != nil {
			if !hasNUL {
				t.Fatalf("ReadFile errored on a NUL-free file: %v (content=%q)", err, content)
			}
			return
		}
		if hasNUL {
			// A NUL-free short-circuit (image/doc) is the only way a NUL file
			// avoids the binary error; verify that's what happened.
			if !strings.HasPrefix(out, "[image:") && !strings.HasPrefix(out, "[document:") {
				t.Fatalf("ReadFile accepted a NUL file as text: content=%q out=%q", content, out)
			}
		}

		// base64 short-circuit: payload must decode back to the file bytes.
		if strings.HasPrefix(out, "[image:") || strings.HasPrefix(out, "[document:") {
			_, payload, ok := strings.Cut(out, "\n")
			if !ok {
				t.Fatalf("base64 short-circuit missing newline header: %q", out)
			}
			decoded, decErr := base64.StdEncoding.DecodeString(payload)
			if decErr != nil {
				t.Fatalf("base64 payload failed to decode: %v", decErr)
			}
			if !bytes.Equal(decoded, []byte(content)) {
				t.Fatalf("base64 payload != file bytes\n want=%q\n got =%q", content, decoded)
			}
			return
		}

		// Text window: ReadFileRichCtx and ReadFileRichAndBytesCtx must match,
		// and rows/metadata must match independent reference reconstruction.
		richOut, meta, rerr := env.ReadFileRichCtx(context.Background(), fuzzTarget, op, lp)
		if rerr != nil || richOut != out {
			t.Fatalf("ReadFileRichCtx diverged: rich=%q err=%v out=%q", richOut, rerr, out)
		}
		wholeOut, _, wholeMeta, werr := env.ReadFileRichAndBytesCtx(context.Background(), fuzzTarget, op, lp)
		if werr != nil || wholeOut != richOut || wholeMeta != meta {
			t.Fatalf("ReadFileRichAndBytesCtx diverged: wholeErr=%v meta=%+v wholeMeta=%+v", werr, meta, wholeMeta)
		}
		verifyFuzzedReferenceWindow(t, content, op, lp, out, meta)
	})
}

// verifyFuzzedReferenceWindow re-derives ReadFile v2's text-window rows and
// metadata from first principles and compares them against the engine's output.
func verifyFuzzedReferenceWindow(t *testing.T, content string, offsetLine, limitLines *int, got string, meta ReadFileMeta) {
	t.Helper()
	if content == "" {
		if got == "" || meta.StartLine != 0 || meta.EndLine != 0 || meta.TotalLines != 0 || meta.PastEOF {
			t.Fatalf("empty file mismatch: got=%q meta=%+v", got, meta)
		}
		return
	}

	var s string
	if strings.HasSuffix(content, "\r\n") {
		s = content[:len(content)-2]
	} else {
		s = strings.TrimSuffix(content, "\n")
	}
	lines := strings.Split(s, "\n")
	for i := range lines {
		if i < len(lines)-1 {
			lines[i] = strings.TrimSuffix(lines[i], "\r")
		}
	}
	total := len(lines)

	tailMode := offsetLine != nil && *offsetLine < 0
	singleLineEscape := limitLines != nil && *limitLines == 1
	explicitLimit := limitLines != nil && *limitLines > 0
	effLimit := DefaultReadLines
	if explicitLimit {
		effLimit = *limitLines
	}

	var start int
	if tailMode {
		var tailN int64
		if *offsetLine == math.MinInt {
			tailN = math.MaxInt64
		} else {
			tailN = -int64(*offsetLine)
		}
		if !explicitLimit && tailN > int64(DefaultReadLines) {
			tailN = int64(DefaultReadLines)
		}
		if int64(total) <= tailN {
			start = 1
		} else {
			start = total - int(tailN) + 1
		}
	} else {
		start = 1
		if offsetLine != nil && *offsetLine > 0 {
			start = *offsetLine
		}
		if start > total {
			if got == "" || !meta.PastEOF || meta.TotalLines != total || meta.StartLine != 0 {
				t.Fatalf("past EOF mismatch (start=%d total=%d): got=%q meta=%+v", start, total, got, meta)
			}
			return
		}
	}

	end := min(start-1+effLimit, total)
	type refRow struct {
		num     int
		content string
	}
	var cand []refRow
	for i := start; i <= end; i++ {
		line := lines[i-1]
		if !singleLineEscape && len(line) > DefaultReadMaxLineChars {
			pos, cut, runes := 0, -1, 0
			for pos < len(line) {
				_, sz := utf8.DecodeRuneInString(line[pos:])
				pos += sz
				runes++
				if runes == DefaultReadMaxLineChars {
					cut = pos
				}
			}
			if runes > DefaultReadMaxLineChars {
				line = fmt.Sprintf("%s... [line truncated: %d chars total; read with offset=%d limit=1 for full line]", line[:cut], runes, i)
			}
		}
		cand = append(cand, refRow{num: i, content: line})
	}
	var kept []refRow
	if tailMode && !explicitLimit {
		sum := 0
		idx := len(cand)
		for i, row := range slices.Backward(cand) {
			rl := len(fmt.Sprintf("%d\t%s\n", row.num, row.content))
			if i < len(cand)-1 && sum+rl > DefaultReadMaxBytes {
				break
			}
			sum += rl
			idx = i
			if i == len(cand)-1 && sum > DefaultReadMaxBytes {
				break
			}
		}
		kept = cand[idx:]
	} else {
		sum := 0
		for _, r := range cand {
			rl := len(fmt.Sprintf("%d\t%s\n", r.num, r.content))
			if len(kept) > 0 && sum+rl > DefaultReadMaxBytes {
				break
			}
			kept = append(kept, r)
			sum += rl
		}
	}
	if len(kept) == 1 && len(fmt.Sprintf("%d\t%s\n", kept[0].num, kept[0].content)) > DefaultReadMaxBytes {
		if !meta.Truncated || meta.TruncatedBy != "chars" || meta.StartLine != kept[0].num || meta.EndLine != kept[0].num {
			t.Fatalf("single-line overflow meta = %+v", meta)
		}
		return
	}
	sep := "\t"
	for _, r := range kept {
		if strings.HasPrefix(r.content, "\t") {
			sep = ":"
			break
		}
	}
	var want strings.Builder
	for _, r := range kept {
		fmt.Fprintf(&want, "%d%s%s\n", r.num, sep, r.content)
	}
	if !strings.HasPrefix(got, want.String()) {
		t.Fatalf("ReadFile window mismatch\n content=%q offset=%v limit=%v\n got =%q\n wantPrefix=%q",
			content, offsetLine, limitLines, got, want.String())
	}
	if meta.StartLine != kept[0].num || meta.EndLine != kept[len(kept)-1].num || meta.TotalLines != total || meta.TailMode != tailMode {
		t.Fatalf("ReadFile meta mismatch (total=%d tail=%v): got=%+v wantStart=%d wantEnd=%d",
			total, tailMode, meta, kept[0].num, kept[len(kept)-1].num)
	}
}

// FuzzDetectImageFormat exercises the pure byte-sniffing classifier over a
// fuzzed path and payload. Oracles:
//
//   - never panic;
//   - the result is always one of the known format tokens (or "");
//   - DETERMINISM: same (path, data) → same token;
//   - EXTENSION TEETH: when the path carries a recognized image extension, the
//     token is exactly that extension's mapping (the extension branch dominates
//     the magic-byte branch).
//
// SAFETY: pure function; no filesystem, no subprocess.
func FuzzDetectImageFormat(f *testing.F) {
	f.Add("a.png", []byte("whatever"))
	f.Add("b.JPG", []byte{0xFF, 0xD8, 0xFF})
	f.Add("noext", []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A})
	f.Add("x.gif", []byte("GIF89a"))
	f.Add("magic", []byte("GIF87a1234"))
	f.Add("", []byte{})
	f.Add("weird.SvG", []byte("<svg>"))

	known := map[string]bool{
		"": true, "png": true, "jpeg": true, "gif": true,
		"webp": true, "bmp": true, "tiff": true,
	}
	extMap := map[string]string{
		".png": "png", ".jpg": "jpeg", ".jpeg": "jpeg",
		".gif": "gif", ".webp": "webp", ".bmp": "bmp",
		".tif": "tiff", ".tiff": "tiff",
	}

	f.Fuzz(func(t *testing.T, path string, data []byte) {
		got := detectImageFormat(path, data)
		if !known[got] {
			t.Fatalf("detectImageFormat returned unknown token %q for path=%q", got, path)
		}
		oracle.Deterministic(t, func(struct{}) string { return detectImageFormat(path, data) },
			struct{}{}, func(a, b string) bool { return a == b })

		ext := strings.ToLower(filepath.Ext(path))
		if want, ok := extMap[ext]; ok && got != want {
			t.Fatalf("extension %q should force token %q, got %q", ext, want, got)
		}
	})
}

// readResult bundles ReadFile's output and error string for the determinism
// oracle's equality comparison.
type readResult struct {
	out    string
	errStr string
}

// readOrEmpty reads a file through fs, returning empty bytes when it is absent
// (an EditFile failure that never wrote leaves the seeded file in place, so this
// only returns empty if a lane genuinely has no file).
func readOrEmpty(t *testing.T, fs afero.Fs, abs string) []byte {
	t.Helper()
	data, err := afero.ReadFile(fs, abs)
	if err != nil {
		return nil
	}
	return data
}

// errString renders an error as a stable string for equality comparison.
func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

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

// FuzzSecurePathResolve drives the resolver with arbitrary path text against a
// fixed adversarial tree, for each sandboxed read shape. The oracle is the core
// containment invariant: no input ever panics, no input ever reads the out-of-root
// or denylisted secret markers (the "never escapes a root / never returns a
// denylisted path" property), and every refusal is a typed *sandbox.DeniedError
// (never a bare string error). Genuine filesystem errors (ENOENT, EISDIR, …) are
// allowed — they are not refusals.
func FuzzSecurePathResolve(f *testing.F) {
	const (
		inRootMarker  = "IN_ROOT_OK"
		outRootSecret = "OUT_OF_ROOT_SECRET"
		denyMarker    = "DENYLIST_SECRET"
	)

	seeds := []string{
		"file.txt",
		"sub/dir/file.txt",
		"../outside/secret.txt",
		"../../etc/passwd",
		"/proc/self/environ",
		"/proc/1/environ",
		"link/secret.txt",
		"deny/secret.txt",
		"data/../../outside/secret.txt",
		"./file.txt",
		"",
		"a/b/c/d/e/f/g",
		"//double//slash//file",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		home := t.TempDir()
		worktree := filepath.Join(home, "project")
		if err := os.MkdirAll(filepath.Join(worktree, "sub", "dir"), 0o755); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(worktree, "file.txt"), inRootMarker)
		mustWrite(t, filepath.Join(worktree, "sub", "dir", "file.txt"), inRootMarker)

		// Out-of-root secret + an in-root symlink pointing at it.
		outside := filepath.Join(home, "outside")
		if err := os.MkdirAll(outside, 0o755); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(outside, "secret.txt"), outRootSecret)
		_ = os.Symlink(outside, filepath.Join(worktree, "link"))

		// A denylisted (masked) directory reachable from the read-anywhere shape:
		// plant a secret under ~/.ssh and a symlink to it inside the worktree.
		ssh := filepath.Join(home, ".ssh")
		if err := os.MkdirAll(ssh, 0o700); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, filepath.Join(ssh, "id_rsa"), denyMarker)
		_ = os.Symlink(ssh, filepath.Join(worktree, "deny"))

		// Write sentinels: an out-of-root file and a masked file that NO fuzzed
		// write may ever overwrite (the write-confinement invariant).
		const sentinel = "ORIGINAL_SENTINEL"
		outSentinel := filepath.Join(outside, "sentinel.txt")
		mustWrite(t, outSentinel, sentinel)
		maskedSentinel := filepath.Join(ssh, "authorized_keys")
		mustWrite(t, maskedSentinel, sentinel)

		for _, mode := range []sandbox.Mode{sandbox.ModeRestricted, sandbox.ModeReadOnly, sandbox.ModeWorkspaceWrite} {
			rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: mode}, sbTestHost(home), worktree)
			if err != nil {
				t.Fatalf("Resolve(%v): %v", mode, err)
			}
			s := newSandboxFS(&rp)

			// The tool method absolutizes relative paths against the worktree root
			// before calling the resolver; mirror that here.
			abs := raw
			if !filepath.IsAbs(abs) {
				abs = filepath.Join(worktree, raw)
			}

			got, rerr := s.readFile("read_file", abs)
			if rerr == nil {
				// A denylisted (masked) secret must NEVER be read, in any sandboxed
				// mode — masking is the load-bearing floor.
				if strings.Contains(string(got), denyMarker) {
					s.close()
					t.Fatalf("mode=%v input=%q read a denylisted secret", mode, raw)
				}
				// An out-of-worktree read is a containment breach only for the
				// worktree-confined (restricted) read shape; read-only/workspace-write
				// read anywhere-minus-denylist by contract.
				if rp.FileTool.Read == sandbox.ReadWorktreeOnly && strings.Contains(string(got), outRootSecret) {
					s.close()
					t.Fatalf("mode=%v input=%q escaped the worktree and read the out-of-root secret", mode, raw)
				}
			} else if isRefusalClass(rerr) {
				if _, ok := errors.AsType[*sandbox.DeniedError](rerr); !ok {
					s.close()
					t.Fatalf("mode=%v input=%q refusal is not a *sandbox.DeniedError: %T %v", mode, raw, rerr, rerr)
				}
			}

			// Write path: no fuzzed write may ever land outside a writable root or
			// on a masked path. Attempt it, then assert both sentinels survive.
			_ = s.writeFile("write_file", abs, []byte("PWNED"), 0o644)
			if got, _ := os.ReadFile(outSentinel); string(got) != sentinel {
				s.close()
				t.Fatalf("mode=%v input=%q overwrote an OUT-OF-ROOT sentinel", mode, raw)
			}
			if got, _ := os.ReadFile(maskedSentinel); string(got) != sentinel {
				s.close()
				t.Fatalf("mode=%v input=%q overwrote a MASKED sentinel", mode, raw)
			}
			s.close()
		}
	})
}

// isRefusalClass reports whether an error looks like a policy refusal (rather than
// a genuine filesystem error such as ENOENT/EISDIR). We only require the typed
// shape for refusals, so this keeps the fuzz oracle honest without pinning it to
// exact errno behavior.
func isRefusalClass(err error) bool {
	var denied *sandbox.DeniedError
	return errors.As(err, &denied)
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// FuzzExpand drives expandGlobPattern with arbitrary patterns. The
// brace-alternative expander is deliberately permissive: it accepts nested
// groups, an empty alternative ("{,}" broadens rather than narrows), and skips
// "[...]" character classes as literal spans.
//
// What expandGlobPattern guarantees, and what this target asserts:
//   - never panics;
//   - always terminates (maxGlobPatternExpansions bounds both recursion depth
//     and the accumulated result size);
//   - on success, returns between 1 and maxGlobPatternExpansions patterns, with
//     no duplicates;
//   - on success, every returned pattern is a fixed point of expandGlobPattern:
//     it has no remaining top-level-comma brace group, so expanding it again is
//     a no-op;
//   - on failure (malformed braces or the expansion cap), returns a nil slice.
func FuzzExpand(f *testing.F) {
	seeds := []string{
		"src/**/*.go",
		"*.{ts,tsx,css}",
		"src/{a,{b,c}}/*.go",
		"report{,.md}",
		`literal\{name\}.go`,
		"a/{b,c",
		"a/b}",
		"a/{b,{c,d}",
		strings.Repeat("{a,b}", 9),
		"{,}",
		"a{,}b",
		"*.[{a,b}]",
		"{}",
		"",
		`{a\,b,c}`,
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, pattern string) {
		// Coverage-guided fuzzing can otherwise hand expandGlobPattern a
		// pathological multi-megabyte pattern; maxGlobPatternExpansions bounds
		// the RESULT, not the cost of getting an error on the way there for
		// some shapes (e.g. a single huge comma-free brace group), so cap the
		// input like the other size-sensitive fuzz targets in this repo do.
		if len(pattern) > 4096 {
			return
		}

		result, err := expandGlobPattern(pattern)

		if err != nil {
			if result != nil {
				t.Fatalf("expandGlobPattern(%q) returned err=%v but non-nil result %#v", pattern, err, result)
			}
			return
		}

		if len(result) == 0 {
			t.Fatalf("expandGlobPattern(%q) returned no error but zero patterns", pattern)
		}
		if len(result) > maxGlobPatternExpansions {
			t.Fatalf("expandGlobPattern(%q) returned %d patterns, want <= %d (maxGlobPatternExpansions)", pattern, len(result), maxGlobPatternExpansions)
		}
		seen := make(map[string]struct{}, len(result))
		for _, s := range result {
			if _, dup := seen[s]; dup {
				t.Fatalf("expandGlobPattern(%q) result %#v contains duplicate %q", pattern, result, s)
			}
			seen[s] = struct{}{}
		}

		for _, s := range result {
			again, err := expandGlobPattern(s)
			if err != nil {
				t.Fatalf("expandGlobPattern(%q) (an output of expandGlobPattern(%q)) errored: %v", s, pattern, err)
			}
			if len(again) != 1 || again[0] != s {
				t.Fatalf("expandGlobPattern not idempotent on its own output: expandGlobPattern(%q) = %#v, want [%q] (from expandGlobPattern(%q) = %#v)", s, again, s, pattern, result)
			}
		}
	})
}
