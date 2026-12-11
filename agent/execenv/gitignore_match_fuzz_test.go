package execenv

import (
	"strings"
	"testing"
	"testing/fstest"

	gitignore "github.com/sabhiram/go-gitignore"
)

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
