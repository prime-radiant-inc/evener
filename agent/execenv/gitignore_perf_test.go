package execenv

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	gitignore "github.com/sabhiram/go-gitignore"
)

// globBenchTree writes the working tree these benchmarks search: 20 packages
// of 5 subdirectories, a rules file at the root and in every fourth package,
// ignored files and directories among the sources, and a dot-directory holding
// a second copy of the layout, the way a scratch checkout does. No rule names
// the dot-directory, so only its leading dot keeps ignore discovery out of it.
// The tree is fixed, so the counts the benchmarks report compare across
// checkouts.
func globBenchTree(b *testing.B) (root string) {
	b.Helper()
	root = b.TempDir()
	write := func(rel, data string) {
		full := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(data), 0o644); err != nil {
			b.Fatal(err)
		}
	}
	// The root rules are all literal, so every path is tested by string scans.
	// One negation or character class sends its whole file to the regex
	// matcher, so those sit in the package files, which few paths reach.
	write(".gitignore", "/out\ncache/\nvendored\n*.log\nreports/*\n")
	for p := range 20 {
		pkg := fmt.Sprintf("pkg%02d", p)
		if p%4 == 0 {
			write(pkg+"/.gitignore", "*.tmp\n/generated/\n*.py[co]\n!keep.tmp\n")
		}
		write(pkg+"/cache/entry.bin", "")
		write(pkg+"/generated/types.go", "")
		for d := range 5 {
			dir := fmt.Sprintf("%s/sub%d", pkg, d)
			for _, name := range []string{"a.go", "b.go", "c.md", "d.txt", "e.tmp", "f.pyc", "g.log", "keep.tmp"} {
				write(dir+"/"+name, "")
			}
			write(".scratch/"+dir+"/a.go", "")
		}
	}
	return root
}

// BenchmarkGlobBraceExpansion measures one brace-expanded glob that expands
// to two recursive patterns under one prefix, which is the shape the shared
// walk collapses into a single traversal. It reports the directory listings the
// call charged its budget, next to the wall time, because the listing count is
// what sharing the walk moves and, unlike the wall time, it does not move with
// host load.
func BenchmarkGlobBraceExpansion(b *testing.B) {
	root := globBenchTree(b)
	env := NewLocalExecutionEnvironment(root)
	const pattern = "pkg00/**/*.{go,md}"
	reportListings := func(b *testing.B, budget *GlobBudget, matches int) {
		b.Helper()
		if matches == 0 {
			b.Fatalf("expected matches under %s", pattern)
		}
		if at := budget.TruncatedAt(); at != 0 {
			b.Fatalf("call was truncated at budget %d, so its listing count is a floor rather than the walk's cost", at)
		}
		b.ReportMetric(float64(budget.listings), "listings/op")
		// Both arms must report the same value here: the shared walk changes
		// what is traversed, never what is found.
		b.ReportMetric(float64(matches), "matches/op")
	}

	b.Run("per-pattern", func(b *testing.B) {
		// The loop the shared walk replaces: one walk per expanded alternative,
		// each matching the filesystem alone and merging with a seen set.
		patterns, err := expandSearchPattern(pattern)
		if err != nil {
			b.Fatalf("expandSearchPattern: %v", err)
		}
		var last *GlobBudget
		var count int
		for b.Loop() {
			budget := NewGlobBudget()
			fsys := cancelFS{ctx: b.Context(), fsys: globBaseFS(b.Context(), root, budget)}
			ignores, err := loadIgnoreSet(b.Context(), fsys, nil, budget, ignoreScopeForPatterns(patterns))
			if err != nil {
				b.Fatalf("loadIgnoreSet: %v", err)
			}
			seen := make(map[string]struct{})
			for _, p := range patterns {
				found, err := globMatches(b.Context(), fsys, p, budget)
				if err != nil {
					b.Fatalf("globMatches(%q): %v", p, err)
				}
				for _, m := range found {
					drop, err := globMatchExcluded(b.Context(), fsys, ignores, m.path, m.mode)
					if err != nil {
						b.Fatalf("globMatchExcluded: %v", err)
					}
					if drop {
						continue
					}
					seen[filepath.Join(root, m.path)] = struct{}{}
				}
			}
			last, count = budget, len(seen)
		}
		b.StopTimer()
		reportListings(b, last, count)
	})

	b.Run("shared-walk", func(b *testing.B) {
		var last *GlobBudget
		var count int
		for b.Loop() {
			budget := NewGlobBudget()
			matches, _, err := env.GlobWithBudget(b.Context(), pattern, "", false, budget)
			if err != nil {
				b.Fatalf("GlobWithBudget: %v", err)
			}
			last, count = budget, len(matches)
		}
		b.StopTimer()
		reportListings(b, last, count)
	})
}

// BenchmarkIgnoreMatcherReuse measures what the matcher cache buys, through the
// ENTRY POINT a tool call actually uses: env.GlobWithBudget. That distinction is
// load-bearing — an earlier version of this benchmark called
// loadIgnoreSetCached with a cache handed to it, which measured the helper and
// stayed green while no production call site passed a cache at all. It reports
// two per-call metrics, both load-independent: the matcher compiles, one per
// rules file on a cold call and none on a repeat over an unchanged tree, and
// the directory listings the call charged its budget, which the cache does not
// change. The listings rise if ignore discovery descends into the tree's
// dot-directory.
//
// The two arms differ only in whether the environment keeps its cache: the
// "unwarmed" arm gets a fresh environment each iteration, which is what a
// session that has not searched this tree yet looks like, and the "reused" arm
// keeps one environment, so only its first call compiles.
func BenchmarkIgnoreMatcherReuse(b *testing.B) {
	root := globBenchTree(b)
	const pattern = "**/*.{go,md}"
	compiles := new(int)
	orig := compileIgnoreLines
	compileIgnoreLines = func(lines ...string) *gitignore.GitIgnore {
		*compiles++
		return orig(lines...)
	}
	defer func() { compileIgnoreLines = orig }()

	b.Run("cold-environment", func(b *testing.B) {
		for b.Loop() {
			*compiles = 0
			// A fresh environment per iteration: nothing is cached yet, which is
			// the cost a session paid on every call before this change.
			env := NewLocalExecutionEnvironment(root)
			budget := NewGlobBudget()
			if _, _, err := env.GlobWithBudget(b.Context(), pattern, "", false, budget); err != nil {
				b.Fatalf("GlobWithBudget: %v", err)
			}
			b.ReportMetric(float64(*compiles), "compiles/op")
			b.ReportMetric(float64(budget.listings), "listings/op")
		}
	})
	b.Run("reused-environment", func(b *testing.B) {
		env := NewLocalExecutionEnvironment(root)
		// Warm the cache before timing: this arm is a session whose rules files
		// are already compiled, so its per-op compile count is exactly zero.
		if _, _, err := env.GlobWithBudget(b.Context(), pattern, "", false, NewGlobBudget()); err != nil {
			b.Fatalf("warming GlobWithBudget: %v", err)
		}
		for b.Loop() {
			*compiles = 0
			budget := NewGlobBudget()
			if _, _, err := env.GlobWithBudget(b.Context(), pattern, "", false, budget); err != nil {
				b.Fatalf("GlobWithBudget: %v", err)
			}
			b.ReportMetric(float64(*compiles), "compiles/op")
			b.ReportMetric(float64(budget.listings), "listings/op")
		}
	})
}

// BenchmarkIgnoreSetMatches measures the exclusion check itself: one
// ignoreSet built from the tree's .gitignore files, one pass of matches() over
// every path in it, files and directories both. The rule fold answers a
// file of literal rules with string scans and runs the regex only for a file
// carrying other syntax, so this is the cost the fast paths leave.
func BenchmarkIgnoreSetMatches(b *testing.B) {
	root := globBenchTree(b)
	fsys := os.DirFS(root)
	set, err := loadIgnoreSet(b.Context(), fsys, nil, newGlobBudget("glob"), wholeBaseIgnoreScope())
	if err != nil {
		b.Fatalf("loadIgnoreSet: %v", err)
	}
	var files, dirs []string
	err = fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // best-effort candidate collection
		}
		if p == "." {
			return nil
		}
		if d.IsDir() {
			dirs = append(dirs, p)
			return nil
		}
		files = append(files, p)
		return nil
	})
	if err != nil {
		b.Fatalf("collecting candidates: %v", err)
	}
	b.ReportAllocs()
	hits := 0
	for b.Loop() {
		hits = 0
		for _, p := range files {
			if set.matches(p, false) {
				hits++
			}
		}
		for _, p := range dirs {
			if set.matches(p, true) {
				hits++
			}
		}
	}
	b.ReportMetric(float64(hits), "excluded/op")
}
