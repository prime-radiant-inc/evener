package execenv

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
)

// writeScopingFixtureAt writes the same tree as writeScopingFixture into an
// existing directory, so callers that need a specific root (e.g. a sandboxed
// worktree) can reuse the fixture without a fresh t.TempDir().
func writeScopingFixtureAt(t *testing.T, dir string) {
	t.Helper()
	files := map[string]string{
		".gitignore":                      "node_modules/\n*.log\n",
		".git/HEAD":                       "ref: refs/heads/main\n",
		".claude/worktrees/x/scratch.txt": "scratch\n",
		"node_modules/pkg/index.js":       "module.exports = {}\n",
		"build.log":                       "build output\n",
		"src/main.go":                     "package main\n",
	}
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// grepArm is one environment and the grep entry point a folded test pins.
type grepArm struct {
	envArm
	grep func(env *LocalExecutionEnvironment, pattern, path, globFilter string, maxResults int, outputMode string) (string, error)
}

// grepArms returns the plain and sandboxed grep entry points a folded test
// runs its body against.
func grepArms() []grepArm {
	return []grepArm{
		{
			envArm: plainEnvArm(),
			grep: func(env *LocalExecutionEnvironment, pattern, path, globFilter string, maxResults int, outputMode string) (string, error) {
				return env.grepNative(context.Background(), pattern, path, globFilter, false, maxResults, outputMode)
			},
		},
		{
			envArm: sandboxedEnvArm(),
			grep: func(env *LocalExecutionEnvironment, pattern, path, globFilter string, maxResults int, outputMode string) (string, error) {
				return env.Grep(context.Background(), pattern, path, globFilter, false, maxResults, outputMode)
			},
		},
	}
}

// writeScopingFixture builds a tree that exercises every unscoped-search noise
// source named in the bug report: VCS internals (.git), a worktree scratch
// dir (.claude/worktrees/x), a gitignored dependency dir (node_modules), a
// gitignored file pattern (*.log), and one ordinary tracked file (src/main.go)
// that must always survive filtering.
func writeScopingFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeScopingFixtureAt(t, dir)
	return dir
}

// TestGlob_ScopedDefaultsExcludeDotAndIgnoredPaths pins both arms' default
// glob scoping: the tracked file survives while VCS internals, worktree
// scratch dirs, gitignored dependency dirs and gitignored file patterns stay
// out. The sandboxed arm routes through sandboxFS.glob (env.Sandbox set),
// which duplicates rather than shares the off path's exclusion wiring in
// securepath_browse.go — without it a divergence between the two
// implementations would go undetected.
func TestGlob_ScopedDefaultsExcludeDotAndIgnoredPaths(t *testing.T) {
	for _, arm := range envArms() {
		t.Run(arm.name, func(t *testing.T) {
			env, dir := arm.build(t)
			writeScopingFixtureAt(t, dir)

			got, err := env.Glob(t.Context(), "**/*", dir)
			if err != nil {
				t.Fatalf("Glob: %v", err)
			}

			for _, want := range []string{"main.go"} {
				found := false
				for _, m := range got {
					if strings.HasSuffix(m, want) {
						found = true
					}
				}
				if !found {
					t.Fatalf("expected tracked file %q in default (scoped) glob results, got: %v", want, got)
				}
			}

			for _, noise := range []string{".git", ".claude", "node_modules", "build.log"} {
				for _, m := range got {
					if strings.Contains(m, noise) {
						t.Fatalf("expected %q to be excluded from default glob results, but found %q in: %v", noise, m, got)
					}
				}
			}
		})
	}
}

// TestGlob_IncludeIgnoredRestoresScopedPaths pins both arms' include_ignored
// behaviour: passing true restores every path the defaults excluded.
func TestGlob_IncludeIgnoredRestoresScopedPaths(t *testing.T) {
	for _, arm := range envArms() {
		t.Run(arm.name, func(t *testing.T) {
			env, dir := arm.build(t)
			writeScopingFixtureAt(t, dir)

			got, err := env.Glob(t.Context(), "**/*", dir, true)
			if err != nil {
				t.Fatalf("Glob: %v", err)
			}

			for _, want := range []string{".git", ".claude", "node_modules", "build.log"} {
				found := false
				for _, m := range got {
					if strings.Contains(m, want) {
						found = true
					}
				}
				if !found {
					t.Fatalf("expected include_ignored=true to restore %q, got: %v", want, got)
				}
			}
		})
	}
}

// TestGrepNative_ScopedDefaultsExcludeDotAndIgnored pins both arms' default
// grep scoping: a common needle in every fixture file surfaces only the
// ordinary tracked file. The sandboxed arm routes through sandboxFS.grepNative
// (env.Sandbox set), which is the code path a real sandboxed session always
// uses for grep — see LocalExecutionEnvironment.Grep.
func TestGrepNative_ScopedDefaultsExcludeDotAndIgnored(t *testing.T) {
	for _, arm := range grepArms() {
		t.Run(arm.name, func(t *testing.T) {
			env, dir := arm.build(t)
			writeScopingFixtureAt(t, dir)
			// Overwrite every fixture file's content with a common needle so a
			// single grep pattern would match all of them if scoping failed to
			// exclude any.
			for _, rel := range []string{
				".git/HEAD",
				".claude/worktrees/x/scratch.txt",
				"node_modules/pkg/index.js",
				"build.log",
				"src/main.go",
			} {
				full := filepath.Join(dir, filepath.FromSlash(rel))
				if err := os.WriteFile(full, []byte("needle\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			result, err := arm.grep(env, "needle", dir, "", 100, "files_with_matches")
			if err != nil {
				t.Fatalf("grep: %v", err)
			}

			if !strings.Contains(result, "main.go") {
				t.Fatalf("expected tracked file to match, got: %q", result)
			}
			for _, noise := range []string{".git", ".claude", "node_modules", "build.log"} {
				if strings.Contains(result, noise) {
					t.Fatalf("expected %q to be excluded from grep results, got: %q", noise, result)
				}
			}
		})
	}
}

// TestGrepNative_GlobFilterSelectsHiddenAndIgnoredFiles pins the adopted
// ripgrep -g override semantics (#6201) on both arms: an explicit glob filter
// selects the dot-prefixed and gitignored FILES it names, so they are searched
// instead of dropped by the defaults. The override never un-prunes a
// directory — hidden and gitignored directories stay excluded even when the
// filter matches a file inside them, exactly as ripgrep behaves — and with no
// filter the defaults hold unchanged (pinned by the test above). The sandboxed
// arm mirrors the plain path through sandboxFS.grepNative, which shares the
// walk but must be pinned separately: it is the code path a real sandboxed
// session always uses.
func TestGrepNative_GlobFilterSelectsHiddenAndIgnoredFiles(t *testing.T) {
	for _, arm := range grepArms() {
		t.Run(arm.name, func(t *testing.T) {
			env, dir := arm.build(t)
			writeScopingFixtureAt(t, dir)
			// A hidden file at a visited level; every file that could match gets
			// the needle so one pattern surfaces exactly what scoping lets
			// through.
			for _, rel := range []string{".hidden-probe", "build.log", "node_modules/pkg/index.js", "src/main.go"} {
				full := filepath.Join(dir, filepath.FromSlash(rel))
				if err := os.WriteFile(full, []byte("needle\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			// The filter names the gitignored file: it is searched, and nothing else is.
			result, err := arm.grep(env, "needle", dir, "build.log", 100, "files_with_matches")
			if err != nil {
				t.Fatalf("grep(build.log): %v", err)
			}
			if !strings.Contains(result, "build.log") {
				t.Fatalf("expected the gitignored file named by the glob filter to be searched, got: %q", result)
			}
			if strings.Contains(result, "main.go") {
				t.Fatalf("expected the glob filter to select only build.log, got: %q", result)
			}

			// The filter names the hidden file: it is searched.
			result, err = arm.grep(env, "needle", dir, ".hidden-probe", 100, "files_with_matches")
			if err != nil {
				t.Fatalf("grep(.hidden-probe): %v", err)
			}
			if !strings.Contains(result, ".hidden-probe") {
				t.Fatalf("expected the hidden file named by the glob filter to be searched, got: %q", result)
			}

			// A filter matching a basename inside a pruned directory resurrects
			// nothing: node_modules is a gitignored directory, so its file stays
			// excluded however the filter names it.
			result, err = arm.grep(env, "needle", dir, "index.js", 100, "files_with_matches")
			if err != nil {
				t.Fatalf("grep(index.js): %v", err)
			}
			if strings.Contains(result, "node_modules") {
				t.Fatalf("expected a gitignored directory to stay pruned despite a filter naming a file inside it, got: %q", result)
			}
		})
	}
}

// TestGrepNative_GlobFilterOverridesHiddenAndGitignoredFiles pins the adopted
// ripgrep -g override semantics (#6201): an explicit glob filter selects the
// dot-prefixed and gitignored FILES it names, so they are searched instead of
// dropped by the defaults. The override never un-prunes a directory — hidden
// and gitignored directories stay excluded even when the filter matches a
// file inside them, exactly as ripgrep behaves — and with no filter the
// defaults hold unchanged (pinned by the test above).
func TestGrepNative_GlobFilterOverridesHiddenAndGitignoredFiles(t *testing.T) {
	dir := writeScopingFixture(t)
	// A hidden file at a visited level; every file that could match gets the
	// needle so one pattern surfaces exactly what scoping lets through.
	for _, rel := range []string{".hidden-probe", "build.log", "node_modules/pkg/index.js", "src/main.go"} {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.WriteFile(full, []byte("needle\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	env := NewLocalExecutionEnvironment(dir)

	// The filter names the gitignored file: it is searched, and nothing else is.
	result, err := env.grepNative(context.Background(), "needle", dir, "build.log", false, 100, "files_with_matches")
	if err != nil {
		t.Fatalf("grepNative(build.log): %v", err)
	}
	if !strings.Contains(result, "build.log") {
		t.Fatalf("expected the gitignored file named by the glob filter to be searched, got: %q", result)
	}
	if strings.Contains(result, "main.go") {
		t.Fatalf("expected the glob filter to select only build.log, got: %q", result)
	}

	// The filter names the hidden file: it is searched.
	result, err = env.grepNative(context.Background(), "needle", dir, ".hidden-probe", false, 100, "files_with_matches")
	if err != nil {
		t.Fatalf("grepNative(.hidden-probe): %v", err)
	}
	if !strings.Contains(result, ".hidden-probe") {
		t.Fatalf("expected the hidden file named by the glob filter to be searched, got: %q", result)
	}

	// A filter matching a basename inside a pruned directory resurrects
	// nothing: node_modules is a gitignored directory, so its file stays
	// excluded however the filter names it.
	result, err = env.grepNative(context.Background(), "needle", dir, "index.js", false, 100, "files_with_matches")
	if err != nil {
		t.Fatalf("grepNative(index.js): %v", err)
	}
	if strings.Contains(result, "node_modules") {
		t.Fatalf("expected a gitignored directory to stay pruned despite a filter naming a file inside it, got: %q", result)
	}
}

// TestSandboxedGrepNative_GlobFilterOverridesHiddenAndGitignoredFiles mirrors
// TestGrepNative_GlobFilterOverridesHiddenAndGitignoredFiles for the sandboxed
// path (sandboxFS.grepNative), which shares the walk but must be pinned
// separately: it is the code path a real sandboxed session always uses.
func TestSandboxedGrepNative_GlobFilterOverridesHiddenAndGitignoredFiles(t *testing.T) {
	env, _, worktree := sandboxedEnv(t, sandbox.ModeReadOnly)
	writeScopingFixtureAt(t, worktree)
	for _, rel := range []string{".hidden-probe", "build.log", "node_modules/pkg/index.js", "src/main.go"} {
		full := filepath.Join(worktree, filepath.FromSlash(rel))
		if err := os.WriteFile(full, []byte("needle\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	result, err := env.Grep(context.Background(), "needle", worktree, "build.log", false, 100, "files_with_matches")
	if err != nil {
		t.Fatalf("Grep(build.log): %v", err)
	}
	if !strings.Contains(result, "build.log") {
		t.Fatalf("expected the gitignored file named by the glob filter to be searched, got: %q", result)
	}

	result, err = env.Grep(context.Background(), "needle", worktree, ".hidden-probe", false, 100, "files_with_matches")
	if err != nil {
		t.Fatalf("Grep(.hidden-probe): %v", err)
	}
	if !strings.Contains(result, ".hidden-probe") {
		t.Fatalf("expected the hidden file named by the glob filter to be searched, got: %q", result)
	}

	result, err = env.Grep(context.Background(), "needle", worktree, "index.js", false, 100, "files_with_matches")
	if err != nil {
		t.Fatalf("Grep(index.js): %v", err)
	}
	if strings.Contains(result, "node_modules") {
		t.Fatalf("expected a gitignored directory to stay pruned despite a filter naming a file inside it, got: %q", result)
	}
}

// TestSandboxedGrepNative_GlobFilterNeverSurfacesAMaskedPath pins the one
// hard constraint of the override (#6201): a positive glob never surfaces a
// masked permission-boundary path. The masked check runs before the filter is
// consulted, so a file in a denylisted directory stays excluded no matter what
// the filter names, while an unmasked file the same filter names is searched.
func TestSandboxedGrepNative_GlobFilterNeverSurfacesAMaskedPath(t *testing.T) {
	env, home, _ := sandboxedEnvWithDenylist(t, sandbox.ModeReadOnly, filepath.Join("~", "vault"))
	if err := os.MkdirAll(filepath.Join(home, "vault"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "vault", "needle.txt"), []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "needle.txt"), []byte("needle\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	result, err := env.Grep(context.Background(), "needle", home, "needle.txt", false, 100, "files_with_matches")
	if err != nil {
		t.Fatalf("Grep(needle.txt): %v", err)
	}
	if strings.Contains(result, "vault") {
		t.Fatalf("expected the masked path to stay excluded despite the glob filter naming a file inside it, got: %q", result)
	}
	if !strings.Contains(result, "needle.txt") {
		t.Fatalf("expected the unmasked file the filter names to be searched, got: %q", result)
	}
}

// TestGlobWithExclusions_ReportsExcludedCountWhenFullyFiltered proves D2: a
// glob pattern that only matches paths the default dotfile/gitignore
// exclusion drops returns zero matches AND a non-zero excluded count, so a
// caller can tell "genuinely nothing matched" apart from "everything matched
// was filtered out". include_ignored=true must restore both the match and
// report zero excluded (nothing was filtered).
func TestGlobWithExclusions_ReportsExcludedCountWhenFullyFiltered(t *testing.T) {
	dir := writeScopingFixture(t)
	env := NewLocalExecutionEnvironment(dir)

	matches, excluded, err := env.GlobWithExclusions(t.Context(), "node_modules/**/*.js", dir, false)
	if err != nil {
		t.Fatalf("GlobWithExclusions: %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("expected no matches (node_modules is gitignored), got: %v", matches)
	}
	if excluded == 0 {
		t.Fatal("expected a non-zero excluded count for a fully-filtered glob")
	}

	matches, excluded, err = env.GlobWithExclusions(t.Context(), "node_modules/**/*.js", dir, true)
	if err != nil {
		t.Fatalf("GlobWithExclusions include_ignored: %v", err)
	}
	if len(matches) != 1 {
		t.Fatalf("expected include_ignored=true to restore the match, got: %v", matches)
	}
	if excluded != 0 {
		t.Fatalf("expected excluded=0 when include_ignored is set, got %d", excluded)
	}
}

// TestSandboxedGlobWithExclusions_ReportsExcludedCountWhenFullyFiltered mirrors
// TestGlobWithExclusions_ReportsExcludedCountWhenFullyFiltered for the
// sandboxed path (sandboxFS.glob).
func TestSandboxedGlobWithExclusions_ReportsExcludedCountWhenFullyFiltered(t *testing.T) {
	env, _, worktree := sandboxedEnv(t, sandbox.ModeReadOnly)
	writeScopingFixtureAt(t, worktree)

	matches, excluded, err := env.GlobWithExclusions(t.Context(), "node_modules/**/*.js", worktree, false)
	if err != nil {
		t.Fatalf("GlobWithExclusions: %v", err)
	}
	if len(matches) != 0 {
		t.Fatalf("expected no matches (node_modules is gitignored), got: %v", matches)
	}
	if excluded == 0 {
		t.Fatal("expected a non-zero excluded count for a fully-filtered sandboxed glob")
	}
}

// TestGrepNative_ReportsExclusionWhenFullyFiltered proves D2's grep half: a
// pattern that only matches inside a gitignored path (node_modules) returns
// an explanatory "0 matches; N ... excluded" string rather than a bare "",
// which would be indistinguishable from a genuine no-match.
func TestGrepNative_ReportsExclusionWhenFullyFiltered(t *testing.T) {
	dir := writeScopingFixture(t)
	env := NewLocalExecutionEnvironment(dir)

	result, err := env.grepNative(context.Background(), "module\\.exports", dir, "", false, 100, "content")
	if err != nil {
		t.Fatalf("grepNative: %v", err)
	}
	if result == "" {
		t.Fatal("expected an explanatory message, not a bare empty string, for a fully-excluded grep")
	}
	if !strings.Contains(result, "0 matches") || !strings.Contains(result, "excluded") {
		t.Fatalf("expected an exclusion explanation, got: %q", result)
	}
}

// TestSandboxedGrepNative_ReportsExclusionWhenFullyFiltered mirrors
// TestGrepNative_ReportsExclusionWhenFullyFiltered for the sandboxed path.
func TestSandboxedGrepNative_ReportsExclusionWhenFullyFiltered(t *testing.T) {
	env, _, worktree := sandboxedEnv(t, sandbox.ModeReadOnly)
	writeScopingFixtureAt(t, worktree)

	result, err := env.Grep(context.Background(), "module\\.exports", worktree, "", false, 100, "content")
	if err != nil {
		t.Fatalf("Grep: %v", err)
	}
	if result == "" {
		t.Fatal("expected an explanatory message, not a bare empty string, for a fully-excluded sandboxed grep")
	}
	if !strings.Contains(result, "0 matches") || !strings.Contains(result, "excluded") {
		t.Fatalf("expected an exclusion explanation, got: %q", result)
	}
}
