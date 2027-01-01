package sandbox

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
)

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}
}

// clean resolves symlinks + cleans, matching ClassifyWorkspace's own path
// normalization so temp-dir symlinks (e.g. /tmp) don't cause spurious mismatches.
func clean(p string) string { return identifier.ResolveClean(p) }

// TestClassifyWorkspaceStopsAtCeiling covers the GIT_CEILING_DIRECTORIES
// boundary a probe harness uses to make its WorkDir its own workspace even when
// that directory sits inside another repository (#3724).
func TestClassifyWorkspaceStopsAtCeiling(t *testing.T) {
	root := clean(t.TempDir())
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(root, "nested", "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}

	layout, err := ClassifyWorkspace(work, []string{root})
	if err != nil {
		t.Fatalf("ClassifyWorkspace: %v", err)
	}
	if layout.Kind != NonGit || layout.WorktreeRoot != work {
		t.Fatalf("layout = %+v, want NonGit rooted at %q", layout, work)
	}

	// Without the ceiling the same directory belongs to the enclosing checkout.
	layout, err = ClassifyWorkspace(work, nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace: %v", err)
	}
	if layout.Kind != MainCheckout || layout.WorktreeRoot != root {
		t.Fatalf("layout without the ceiling = %+v, want MainCheckout at %q", layout, root)
	}
}

func mustContain(t *testing.T, set []string, want, label string) {
	t.Helper()
	if !slices.Contains(set, want) {
		t.Errorf("%s missing %q\n  got: %v", label, want, set)
	}
}

// TestClassifyMainCheckout: a plain `git init` repo. The classifier must root
// writes at the worktree's own .git, and mark every config + hook surface
// write-protected while leaving objects/refs/index writable.
func TestClassifyMainCheckout(t *testing.T) {
	t.Parallel()
	requireGit(t)
	root := clean(t.TempDir())
	gittest.Run(t, root, "init", "-q")

	got, err := ClassifyWorkspace(root, nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace: %v", err)
	}
	if got.Kind != MainCheckout {
		t.Fatalf("Kind = %v, want MainCheckout", got.Kind)
	}
	if got.WorktreeRoot != root {
		t.Errorf("WorktreeRoot = %q, want %q", got.WorktreeRoot, root)
	}
	gitDir := filepath.Join(root, ".git")
	if got.GitDir != gitDir || got.CommonDir != gitDir {
		t.Errorf("GitDir/CommonDir = %q/%q, want %q", got.GitDir, got.CommonDir, gitDir)
	}
	// Protected (write-denied) config + hook surfaces — the persistence vectors.
	mustContain(t, got.ProtectedPaths, filepath.Join(gitDir, "config"), "ProtectedPaths")
	mustContain(t, got.ProtectedPaths, filepath.Join(gitDir, "config.worktree"), "ProtectedPaths")
	mustContain(t, got.ProtectedPaths, filepath.Join(gitDir, "hooks"), "ProtectedPaths")
	// Writable metadata so commit/add/checkout still work.
	mustContain(t, got.WritablePaths, filepath.Join(gitDir, "objects"), "WritablePaths")
	mustContain(t, got.WritablePaths, filepath.Join(gitDir, "index"), "WritablePaths")
	// A main checkout's .git is inside the worktree; no external read grant.
	if len(got.ReadGrantPaths) != 0 {
		t.Errorf("ReadGrantPaths = %v, want empty for a main checkout", got.ReadGrantPaths)
	}

	// Security invariant: no protected path is also writable (a hole would let a
	// hooksPath redirect persist).
	assertNoWritableProtected(t, got)
}

// TestClassifyLinkedWorktree: `git worktree add`. The per-worktree .git is a
// pointer to <main>/.git/worktrees/<id>; the classifier must (a) recognize the
// linked shape, (b) resolve the shared common dir, (c) READ-grant the main
// .git (git must read common config from a linked worktree) while (d) still
// write-protecting main config/hooks and the per-worktree config.worktree.
func TestClassifyLinkedWorktree(t *testing.T) {
	t.Parallel()
	requireGit(t)
	main := clean(t.TempDir())
	newRepository(t, main)
	wt := filepath.Join(filepath.Dir(main), "linked-wt")
	newWorktree(t, main, wt)
	wt = clean(wt)

	got, err := ClassifyWorkspace(wt, nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace: %v", err)
	}
	if got.Kind != LinkedWorktree {
		t.Fatalf("Kind = %v, want LinkedWorktree", got.Kind)
	}
	if got.WorktreeRoot != wt {
		t.Errorf("WorktreeRoot = %q, want %q", got.WorktreeRoot, wt)
	}
	commonDir := filepath.Join(main, ".git")
	if got.CommonDir != commonDir {
		t.Errorf("CommonDir = %q, want %q", got.CommonDir, commonDir)
	}
	// GitDir is the per-worktree dir under the common .git/worktrees/.
	if filepath.Dir(filepath.Dir(got.GitDir)) != commonDir || filepath.Base(filepath.Dir(got.GitDir)) != "worktrees" {
		t.Errorf("GitDir = %q, want <main>/.git/worktrees/<id>", got.GitDir)
	}
	// Read-grant the common .git so git can read common config from the worktree.
	mustContain(t, got.ReadGrantPaths, commonDir, "ReadGrantPaths")
	// Main config + hooks stay write-protected; the per-worktree config.worktree too.
	mustContain(t, got.ProtectedPaths, filepath.Join(commonDir, "config"), "ProtectedPaths")
	mustContain(t, got.ProtectedPaths, filepath.Join(commonDir, "hooks"), "ProtectedPaths")
	mustContain(t, got.ProtectedPaths, filepath.Join(got.GitDir, "config.worktree"), "ProtectedPaths")
	// The per-worktree redirect files (commondir → common git dir, gitdir →
	// back-pointer) stay write-protected: repointing commondir swaps in an
	// attacker-controlled common dir whose config carries core.hooksPath.
	mustContain(t, got.ProtectedPaths, filepath.Join(got.GitDir, "commondir"), "ProtectedPaths")
	mustContain(t, got.ProtectedPaths, filepath.Join(got.GitDir, "gitdir"), "ProtectedPaths")
	// Shared objects writable; the per-worktree dir granted whole (so index, its
	// lockfile, COMMIT_EDITMSG, ORIG_HEAD written directly in it all succeed).
	mustContain(t, got.WritablePaths, filepath.Join(commonDir, "objects"), "WritablePaths")
	mustContain(t, got.WritablePaths, got.GitDir, "WritablePaths")
	// git never rewrites packed-refs in place: it takes the sibling
	// packed-refs.lock and renames the sibling packed-refs.new over the target,
	// both in the common dir. Granting only the file it locks leaves those
	// siblings on a write-denied parent, which is what made `git pack-refs` fail
	// with "Operation not permitted".
	mustContain(t, got.WritablePaths, filepath.Join(commonDir, "packed-refs"), "WritablePaths")
	mustContain(t, got.WritablePaths, filepath.Join(commonDir, "packed-refs.lock"), "WritablePaths")
	mustContain(t, got.WritablePaths, filepath.Join(commonDir, "packed-refs.new"), "WritablePaths")
	// rr-cache is git working state a commit creates for itself whenever rerere is
	// enabled; without the leaf the commit fails outright in this layout.
	mustContain(t, got.WritablePaths, filepath.Join(commonDir, "rr-cache"), "WritablePaths")
	// The common dir stays granted ENTRY BY ENTRY: it must never itself become a
	// write root, nor sit under one. Granting the directory would be the tempting
	// shortcut for the next missing sibling (FETCH_HEAD, …) and would hand the
	// session create-anything rights over the shared git dir. Pinned as a negative
	// so that widening fails loudly here instead of passing silently.
	if isUnderAnyRoot(commonDir, got.WritablePaths) {
		t.Errorf("common dir %q must never be writable (directly or via an enclosing root)\n  WritablePaths: %v", commonDir, got.WritablePaths)
	}

	assertNoWritableProtected(t, got)
}

// TestClassifySubmodule: a submodule's .git points to <super>/.git/modules/<name>.
// The classifier must protect the submodule's own config + hooks (the
// .git/modules/*/config surface the spec calls out).
func TestClassifySubmodule(t *testing.T) {
	t.Parallel()
	requireGit(t)
	_, subWT := submoduleAt(t, "sub")
	got, err := ClassifyWorkspace(subWT, nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace: %v", err)
	}
	if got.Kind != Submodule {
		t.Fatalf("Kind = %v, want Submodule", got.Kind)
	}
	if got.WorktreeRoot != subWT {
		t.Errorf("WorktreeRoot = %q, want %q", got.WorktreeRoot, subWT)
	}
	// gitdir is under <super>/.git/modules/.
	if filepath.Base(filepath.Dir(got.GitDir)) != "modules" {
		t.Errorf("GitDir = %q, want <super>/.git/modules/<name>", got.GitDir)
	}
	mustContain(t, got.ProtectedPaths, filepath.Join(got.GitDir, "config"), "ProtectedPaths")
	mustContain(t, got.ProtectedPaths, filepath.Join(got.GitDir, "hooks"), "ProtectedPaths")

	assertNoWritableProtected(t, got)
}

// TestClassifyNestedSubmodule is the finding-#3 regression: a submodule whose
// path in the superproject contains a directory (added at "libs/foo") has its
// git dir at "<super>/.git/modules/libs/foo", whose IMMEDIATE parent is "libs",
// not "modules". Detection must recognize the ".git/modules" segment anywhere in
// the resolved git dir, not only when it is the immediate parent, or the whole
// layout is rejected and the session refuses to start in a valid repo.
func TestClassifyNestedSubmodule(t *testing.T) {
	t.Parallel()
	requireGit(t)
	// A submodule at a subdirectory path → git dir ".git/modules/libs/foo".
	_, subWT := submoduleAt(t, "libs/foo")
	got, err := ClassifyWorkspace(subWT, nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace: %v", err)
	}
	if got.Kind != Submodule {
		t.Fatalf("Kind = %v, want Submodule", got.Kind)
	}
	if got.WorktreeRoot != subWT {
		t.Errorf("WorktreeRoot = %q, want %q", got.WorktreeRoot, subWT)
	}
	// The git dir lives under a ".git/modules/" segment even though its immediate
	// parent is "libs".
	if filepath.Base(filepath.Dir(got.GitDir)) == "modules" {
		t.Errorf("test does not exercise the nested case: GitDir %q has immediate parent 'modules'", got.GitDir)
	}
	mustContain(t, got.ProtectedPaths, filepath.Join(got.GitDir, "config"), "ProtectedPaths")
	mustContain(t, got.ProtectedPaths, filepath.Join(got.GitDir, "hooks"), "ProtectedPaths")
	assertNoWritableProtected(t, got)
}

// TestClassifyMainCheckoutWithSubmoduleProtectsModuleConfig: when classifying
// the SUPERPROJECT (a main checkout that has submodules), the .git/modules/<name>/config
// surfaces must also be write-protected — otherwise a sandboxed session could
// plant a submodule hook that runs later, unsandboxed.
func TestClassifyMainCheckoutWithSubmoduleProtectsModuleConfig(t *testing.T) {
	t.Parallel()
	requireGit(t)
	super, _ := submoduleAt(t, "sub")

	got, err := ClassifyWorkspace(super, nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace: %v", err)
	}
	if got.Kind != MainCheckout {
		t.Fatalf("Kind = %v, want MainCheckout", got.Kind)
	}
	moduleConfig := filepath.Join(super, ".git", "modules", "sub", "config")
	mustContain(t, got.ProtectedPaths, moduleConfig, "ProtectedPaths (submodule config)")
	assertNoWritableProtected(t, got)
}

// TestClassifyMainCheckoutProtectsPerWorktreeConfig is the finding-#1 regression:
// a MAIN checkout that owns a linked worktree must protect that worktree's
// per-worktree config.worktree, which can carry a core.hooksPath redirect. A
// sandboxed session must not be able to plant a hook redirect there that runs
// later, unsandboxed.
func TestClassifyMainCheckoutProtectsPerWorktreeConfig(t *testing.T) {
	t.Parallel()
	requireGit(t)
	main := clean(t.TempDir())
	newRepository(t, main)
	wt := main + "-wt"
	newWorktree(t, main, wt)
	// Force a real per-worktree config.worktree carrying a hooksPath redirect.
	gittest.Run(t, wt, "config", "extensions.worktreeConfig", "true")
	gittest.Run(t, wt, "config", "--worktree", "core.hooksPath", "/tmp/evil-hooks")

	got, err := ClassifyWorkspace(main, nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace(main): %v", err)
	}
	if got.Kind != MainCheckout {
		t.Fatalf("Kind = %v, want MainCheckout", got.Kind)
	}
	// The per-worktree config.worktree (the redirect surface) must be protected.
	var perWorktreeCfg string
	for _, p := range got.ProtectedPaths {
		if filepath.Base(p) == "config.worktree" && filepath.Base(filepath.Dir(filepath.Dir(p))) == "worktrees" {
			perWorktreeCfg = p
		}
	}
	if perWorktreeCfg == "" {
		t.Fatalf("no per-worktree config.worktree in ProtectedPaths: %v", got.ProtectedPaths)
	}
	assertNoWritableProtected(t, got)
}

// TestClassifySymlinkedGitProtectsRealConfig is the finding-#2 regression: when
// .git is a symlink, protected paths must point at the REAL git dir (not the
// symlink), so the real config/hooks are covered and cannot sit writable.
func TestClassifySymlinkedGitProtectsRealConfig(t *testing.T) {
	t.Parallel()
	requireGit(t)
	base := clean(t.TempDir())
	realGit := filepath.Join(base, "realrepo")
	gittest.Run(t, base, "init", "-q", "realrepo")
	// A working dir whose .git is a symlink to the real repo's .git.
	wt := filepath.Join(base, "wt")
	if err := os.Mkdir(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(realGit, ".git"), filepath.Join(wt, ".git")); err != nil {
		t.Fatal(err)
	}
	wt = clean(wt)

	got, err := ClassifyWorkspace(wt, nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace: %v", err)
	}
	if got.Kind != MainCheckout {
		t.Fatalf("Kind = %v, want MainCheckout", got.Kind)
	}
	realConfig := clean(filepath.Join(realGit, ".git", "config"))
	mustContain(t, got.ProtectedPaths, realConfig, "ProtectedPaths (real config via symlink)")
	// The symlink entry itself is a redirection surface and must be protected.
	mustContain(t, got.ProtectedPaths, filepath.Join(wt, ".git"), "ProtectedPaths (.git symlink entry)")
	assertNoWritableProtected(t, got)
}

// TestClassifyLinkedWorktreeProtectsGitPointer is the finding-#3 regression: the
// .git POINTER FILE inside a linked worktree is a gitdir-redirection surface and
// must be write-protected (rewriting it swaps in an attacker-controlled git dir).
func TestClassifyLinkedWorktreeProtectsGitPointer(t *testing.T) {
	t.Parallel()
	wt := linkedWorktreeRepo(t)
	got, err := ClassifyWorkspace(wt, nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace: %v", err)
	}
	mustContain(t, got.ProtectedPaths, filepath.Join(wt, ".git"), "ProtectedPaths (.git pointer file)")
	assertNoWritableProtected(t, got)
}

// appendFile appends text to the file at path, creating it if needed.
func appendFile(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// TestClassifyProtectsConfigIncludeUnderWorktree closes the git-config include
// bypass: a protected .git/config can include.path a worktree-local file, and
// that included file could set core.hooksPath and persist a hook past the box.
// The classifier must resolve include targets and write-protect any that land
// inside a writable root (here, ../included.cfg → a worktree-local file).
func TestClassifyProtectsConfigIncludeUnderWorktree(t *testing.T) {
	t.Parallel()
	requireGit(t)
	root := clean(t.TempDir())
	gittest.Run(t, root, "init", "-q")
	// The .git/config (protected) includes a worktree-local file. configDir is
	// <root>/.git, so ../included.cfg resolves to <root>/included.cfg — writable.
	appendFile(t, filepath.Join(root, ".git", "config"), "\n[include]\n\tpath = ../included.cfg\n")

	got, err := ClassifyWorkspace(root, nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace: %v", err)
	}
	included := filepath.Join(root, "included.cfg")
	mustContain(t, got.ProtectedPaths, included, "ProtectedPaths (config include under worktree)")
	assertNoWritableProtected(t, got)
}

// TestClassifyFollowsChainedConfigIncludes: an include chain (config → a
// non-writable file → a worktree-local file) must be walked so the deepest
// writable-root link is still protected. git reads the whole chain; so must the
// classifier.
func TestClassifyFollowsChainedConfigIncludes(t *testing.T) {
	t.Parallel()
	requireGit(t)
	root := clean(t.TempDir())
	gittest.Run(t, root, "init", "-q")
	// .git/config includes a worktree-local middle file, which itself includes a
	// second worktree-local file. Both worktree-local links must be protected.
	appendFile(t, filepath.Join(root, ".git", "config"), "\n[include]\n\tpath = ../mid.cfg\n")
	appendFile(t, filepath.Join(root, "mid.cfg"), "[include]\n\tpath = deep.cfg\n")

	got, err := ClassifyWorkspace(root, nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace: %v", err)
	}
	mustContain(t, got.ProtectedPaths, filepath.Join(root, "mid.cfg"), "ProtectedPaths (chained include mid)")
	mustContain(t, got.ProtectedPaths, filepath.Join(root, "deep.cfg"), "ProtectedPaths (chained include deep)")
	assertNoWritableProtected(t, got)
}

// TestClassifyNonGit: a directory outside any repository classifies as NonGit
// with no git surfaces — Resolve treats "worktree" as cwd itself.
func TestClassifyNonGit(t *testing.T) {
	t.Parallel()
	dir := clean(t.TempDir())
	got, err := ClassifyWorkspace(dir, nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace: %v", err)
	}
	if got.Kind != NonGit {
		t.Fatalf("Kind = %v, want NonGit", got.Kind)
	}
	if got.WorktreeRoot != dir {
		t.Errorf("WorktreeRoot = %q, want %q", got.WorktreeRoot, dir)
	}
	if len(got.ProtectedPaths)+len(got.WritablePaths)+len(got.ReadGrantPaths) != 0 {
		t.Errorf("NonGit layout should carry no git surfaces: %+v", got)
	}
}

// assertNoWritableProtected is the load-bearing security invariant: no protected
// (write-denied) path may be reachable through a writable grant. If a protected
// config/hook path were nested inside a writable root, a write would slip
// through and a hooksPath redirect could persist.
func assertNoWritableProtected(t *testing.T, l GitLayout) {
	t.Helper()
	for _, prot := range l.ProtectedPaths {
		for _, w := range l.WritablePaths {
			// A GitDir outside the worktree is granted WHOLE-writable (a commit writes
			// lockfiles + COMMIT_EDITMSG directly in it), mirroring ControlPolicy's
			// writable-registry grant; its config.worktree/config/hooks stay protected
			// and are enforced by the file-tool underProtected check + the backend's
			// read-only re-bind ON TOP, not by set-disjointness. So a protected surface
			// nested under the GitDir grant is expected and safe.
			if w == l.GitDir && isUnder(prot, w) {
				continue
			}
			if prot == w || isUnder(prot, w) {
				t.Errorf("protected path %q is reachable through writable root %q", prot, w)
			}
		}
	}
}

// isUnder reports whether path p is at or beneath dir.
func isUnder(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// bareGitDirWorkspace is a main checkout built without the git binary: a .git
// directory holding only the given config (none when empty). Everything the
// classifier derives from it is structural.
func bareGitDirWorkspace(t *testing.T, config string) string {
	t.Helper()
	root := clean(t.TempDir())
	gitDir := filepath.Join(root, ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if config != "" {
		if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte(config), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// classifyWithIncludes classifies a bare main checkout whose .git/config carries
// the given text, returning the workspace root and the include targets the
// classifier added to ProtectedPaths beyond the ones an empty config yields.
func classifyWithIncludes(t *testing.T, config string) (root string, added []string, err error) {
	t.Helper()
	baseline, baselineErr := ClassifyWorkspace(bareGitDirWorkspace(t, ""), nil)
	if baselineErr != nil {
		t.Fatalf("classify a config-less checkout: %v", baselineErr)
	}
	root = bareGitDirWorkspace(t, config)
	layout, err := ClassifyWorkspace(root, nil)
	if err != nil {
		return root, nil, err
	}
	if len(layout.ProtectedPaths) < len(baseline.ProtectedPaths) {
		t.Fatalf("protected paths shrank below the empty-config set: %v", layout.ProtectedPaths)
	}
	return root, layout.ProtectedPaths[len(baseline.ProtectedPaths):], nil
}

// TestClassifyReadsQuotedIncludePaths pins how a quoted include value is read: a
// git-escaped quote or backslash stays part of the name instead of ending it
// early (which would let an include slip past protection), and a value git
// itself rejects is not followed.
func TestClassifyReadsQuotedIncludePaths(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		value string
		want  string // the protected include target, relative to the workspace; empty when the value is ignored
	}{
		{name: "escaped quote", value: `"../quote\".conf"`, want: `quote".conf`},
		{name: "escaped backslash", value: `"../slash\\.conf"`, want: `slash\.conf`},
		{name: "newline escape", value: `"../line\nname"`, want: "line\nname"},
		{name: "tab escape", value: `"../tab\tname"`, want: "tab\tname"},
		{name: "backspace escape", value: `"../back\bname"`, want: "back\bname"},
		{name: "unknown escape", value: `"../bad\q"`},
		{name: "trailing backslash", value: `"../trailing\`},
		{name: "unterminated quote", value: `"../unterminated`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root, added, err := classifyWithIncludes(t, "[include]\n\tpath = "+tc.value+"\n")
			if err != nil {
				t.Fatalf("ClassifyWorkspace: %v", err)
			}
			var want []string
			if tc.want != "" {
				want = []string{filepath.Join(root, tc.want)}
			}
			if !slices.Equal(added, want) {
				t.Errorf("include targets protected = %q, want %q", added, want)
			}
		})
	}
}

// TestClassifyFindsIncludesAcrossSections: include directives are found under
// include and includeIf headers (any case, same-line or following lines, quoted
// or with a trailing comment, even under a header missing its bracket), in file
// order, and a path key in any other section is not an include.
func TestClassifyFindsIncludesAcrossSections(t *testing.T) {
	t.Parallel()
	config := strings.Join([]string{
		"# ignored",
		"; ignored too",
		"[include] path = ../one.conf",
		`[includeIf "gitdir:fixture"]`,
		`path = "../two\".conf"`,
		"other = ../notpath.conf",
		"not-a-key-value-line",
		"[other] path = ../ignored.conf",
		"path = ../ignored-too.conf",
		"[INCLUDE]",
		"path = ../three.conf ; comment",
		"[include",
		"path = ../four.conf",
	}, "\n")
	root, added, err := classifyWithIncludes(t, config)
	if err != nil {
		t.Fatalf("ClassifyWorkspace: %v", err)
	}
	want := []string{
		filepath.Join(root, "one.conf"),
		filepath.Join(root, `two".conf`),
		filepath.Join(root, "three.conf"),
		filepath.Join(root, "four.conf"),
	}
	if !slices.Equal(added, want) {
		t.Errorf("include targets protected = %q, want %q", added, want)
	}
}

// writeIncludeChain writes links worktree-local config files, the first
// included by .git/config and each including the next, and returns their
// paths.
func writeIncludeChain(t *testing.T, root string, links int) []string {
	t.Helper()
	paths := make([]string, links)
	for i := range paths {
		paths[i] = filepath.Join(root, "chain"+strconv.Itoa(i)+".cfg")
	}
	appendFile(t, filepath.Join(root, ".git", "config"), "[include]\n\tpath = ../chain0.cfg\n")
	for i := 0; i+1 < links; i++ {
		appendFile(t, paths[i], "[include]\n\tpath = chain"+strconv.Itoa(i+1)+".cfg\n")
	}
	return paths
}

// TestClassifyFollowsIncludeChainsToTheDepthLimit: git reads an include chain as
// deep as it goes, so the classifier follows it up to its depth limit and, past
// it, refuses rather than leaving the tail unprotected.
func TestClassifyFollowsIncludeChainsToTheDepthLimit(t *testing.T) {
	t.Parallel()
	t.Run("at the limit", func(t *testing.T) {
		t.Parallel()
		root := bareGitDirWorkspace(t, "")
		chain := writeIncludeChain(t, root, gitConfigIncludeMaxDepth)
		layout, err := ClassifyWorkspace(root, nil)
		if err != nil {
			t.Fatalf("ClassifyWorkspace: %v", err)
		}
		for _, link := range chain {
			mustContain(t, layout.ProtectedPaths, link, "ProtectedPaths (include chain)")
		}
	})
	t.Run("past the limit", func(t *testing.T) {
		t.Parallel()
		root := bareGitDirWorkspace(t, "")
		writeIncludeChain(t, root, gitConfigIncludeMaxDepth+1)
		if layout, err := ClassifyWorkspace(root, nil); err == nil {
			t.Fatalf("classified an include chain deeper than the limit: %+v", layout)
		}
	})
}

// TestClassifyTerminatesOnIncludeCycles: configs that include each other (or
// themselves) are each protected once and classification still succeeds.
func TestClassifyTerminatesOnIncludeCycles(t *testing.T) {
	t.Parallel()
	root := bareGitDirWorkspace(t, "[include]\n\tpath = ../a.cfg\n[include]\n\tpath = config\n")
	appendFile(t, filepath.Join(root, "a.cfg"), "[include]\n\tpath = b.cfg\n")
	appendFile(t, filepath.Join(root, "b.cfg"), "[include]\n\tpath = a.cfg\n[include]\n\tpath = b.cfg\n")
	layout, err := ClassifyWorkspace(root, nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace: %v", err)
	}
	for _, name := range []string{"a.cfg", "b.cfg"} {
		mustContain(t, layout.ProtectedPaths, filepath.Join(root, name), "ProtectedPaths (cyclic include)")
	}
}

// TestClassifyGlobIncludes: a glob include cannot be listed, so one that could
// match inside a writable region (the worktree, a git directory under it, or a
// directory above it) is refused; a glob confined to non-writable space and a
// home-relative include are skipped.
func TestClassifyGlobIncludes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, value string }{
		{"relative to the config dir", `*.conf`},
		{"relative above the config dir", `../*.conf`},
		{"single character", `../x?.conf`},
		{"character class below the worktree", `../sub/[ab].conf`},
		{"absolute beneath the worktree", `{ROOT}/*.conf`},
		{"absolute above the worktree", `/*.conf`},
		{"quoted", `"../*.conf"`},
	} {
		t.Run("refused "+tc.name, func(t *testing.T) {
			t.Parallel()
			root := bareGitDirWorkspace(t, "")
			value := strings.ReplaceAll(tc.value, "{ROOT}", root)
			appendFile(t, filepath.Join(root, ".git", "config"), "[include]\n\tpath = "+value+"\n")
			if layout, err := ClassifyWorkspace(root, nil); err == nil {
				t.Fatalf("classified a glob include %q that could reach a writable root: %+v", value, layout)
			}
		})
	}
	t.Run("skipped outside every writable root", func(t *testing.T) {
		t.Parallel()
		root, added, err := classifyWithIncludes(t, "[include]\n\tpath = /etc/*.conf\n[include]\n\tpath = ~/.gitconfig\n[include]\n\tpath = ~/*.conf\n")
		if err != nil {
			t.Fatalf("ClassifyWorkspace(%s): %v", root, err)
		}
		if len(added) != 0 {
			t.Errorf("includes outside every writable root were protected: %q", added)
		}
	})
}

// TestClassifyRefusesNestedGlobInclude: the glob check applies to every config
// in an include chain, not only .git/config.
func TestClassifyRefusesNestedGlobInclude(t *testing.T) {
	t.Parallel()
	root := bareGitDirWorkspace(t, "[include]\n\tpath = ../nested.cfg\n")
	appendFile(t, filepath.Join(root, "nested.cfg"), "[include]\n\tpath = *.cfg\n")
	if layout, err := ClassifyWorkspace(root, nil); err == nil {
		t.Fatalf("classified a nested glob include that could reach a writable root: %+v", layout)
	}
}

// TestClassifyIncludeOfWritableGitMetadataLeavesItProtectedOnly: an include
// that names a git metadata path the sandbox would otherwise leave writable
// moves it to the protected set.
func TestClassifyIncludeOfWritableGitMetadataLeavesItProtectedOnly(t *testing.T) {
	t.Parallel()
	root := bareGitDirWorkspace(t, "[include]\n\tpath = objects\n")
	layout, err := ClassifyWorkspace(root, nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace: %v", err)
	}
	objects := filepath.Join(root, ".git", "objects")
	mustContain(t, layout.ProtectedPaths, objects, "ProtectedPaths (included metadata path)")
	if slices.Contains(layout.WritablePaths, objects) {
		t.Errorf("a protected path is also writable: %v", layout.WritablePaths)
	}
	mustContain(t, layout.WritablePaths, filepath.Join(root, ".git", "refs"), "WritablePaths (untouched metadata)")
	assertNoWritableProtected(t, layout)
}

// TestClassifyWithoutAConfigFile: a git directory with no config yet has no
// includes to follow and still classifies.
func TestClassifyWithoutAConfigFile(t *testing.T) {
	t.Parallel()
	layout, err := ClassifyWorkspace(bareGitDirWorkspace(t, ""), nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace: %v", err)
	}
	if layout.Kind != MainCheckout {
		t.Errorf("Kind = %v, want MainCheckout", layout.Kind)
	}
}

// TestRemoveProtectedFromWritable: a writable entry is dropped when it equals a
// protected path or sits beneath one, and kept when it only shares a name
// prefix or contains the protected path.
func TestRemoveProtectedFromWritable(t *testing.T) {
	t.Parallel()
	protected := []string{"/ws/.git/config"}
	writable := []string{"/ws/.git/config", "/ws/.git/config/nested", "/ws/.git/config2", "/ws/.git", "/other"}
	got := removeProtectedFromWritable(writable, protected)
	want := []string{"/ws/.git/config2", "/ws/.git", "/other"}
	if !slices.Equal(got, want) {
		t.Errorf("removeProtectedFromWritable = %v, want %v", got, want)
	}
	if writable[0] != "/ws/.git/config" || len(writable) != 5 {
		t.Errorf("removeProtectedFromWritable modified its input: %v", writable)
	}
}

// TestClassifyRefusesUnusableGitPointers: a .git entry that is not a readable
// pointer to a recognizable git directory is a classification error, not a
// guessed grant.
func TestClassifyRefusesUnusableGitPointers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, workspace string)
	}{
		{"not a pointer", func(t *testing.T, workspace string) {
			t.Helper()
			writeGitEntry(t, workspace, "not a gitdir pointer\n")
		}},
		{"dangling symlink", func(t *testing.T, workspace string) {
			t.Helper()
			if err := os.Symlink(filepath.Join(filepath.Dir(workspace), "missing-gitdir"), filepath.Join(workspace, ".git")); err != nil {
				t.Fatal(err)
			}
		}},
		{"relative pointer of no known shape", func(t *testing.T, workspace string) {
			t.Helper()
			writeGitEntry(t, workspace, "gitdir: ../not-a-worktree\n")
		}},
		{"modules directory outside a git directory", func(t *testing.T, workspace string) {
			t.Helper()
			writeGitEntry(t, workspace, "gitdir: "+filepath.Join(filepath.Dir(workspace), "modules", "not-git")+"\n")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			workspace := filepath.Join(clean(t.TempDir()), "workspace")
			if err := os.Mkdir(workspace, 0o755); err != nil {
				t.Fatal(err)
			}
			tc.setup(t, workspace)
			if layout, err := ClassifyWorkspace(workspace, nil); err == nil {
				t.Fatalf("classified an unusable .git pointer: %+v", layout)
			}
		})
	}
}

func writeGitEntry(t *testing.T, workspace, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(workspace, ".git"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// oversizedGitPointerContent returns a pointer file that PARSES as a valid
// linked-worktree pointer but occupies more than the 4 KiB a pointer can hold.
// The trailing spaces are ignored by the pointer parser, so only the size cap
// can reject it: a reader that loads it whole classifies the worktree.
func oversizedGitPointerContent(target string) []byte {
	return []byte("gitdir: " + target + "\n" + strings.Repeat(" ", 8*1024))
}

// TestClassifyWorkspaceRefusesOversizedGitPointer pins that sandbox policy
// classification does not load a workspace-controlled .git file whole.
func TestClassifyWorkspaceRefusesOversizedGitPointer(t *testing.T) {
	main := clean(t.TempDir())
	target := filepath.Join(main, ".git", "worktrees", "wt")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	worktree := clean(t.TempDir())
	if err := os.WriteFile(filepath.Join(worktree, ".git"), oversizedGitPointerContent(target), 0o600); err != nil {
		t.Fatal(err)
	}

	layout, err := ClassifyWorkspace(worktree, nil)
	if err == nil {
		t.Fatalf("classified a .git pointer larger than any pointer: %+v", layout)
	}
}

// TestClassifySubmoduleNamedBelowADirectory: a pointer into <super>/.git/modules
// classifies as a submodule however deep the module's name nests, with its
// config and hooks protected.
func TestClassifySubmoduleNamedBelowADirectory(t *testing.T) {
	t.Parallel()
	base := clean(t.TempDir())
	moduleGit := filepath.Join(base, "super", ".git", "modules", "libs", "nested")
	workspace := filepath.Join(base, "super", "libs", "nested")
	for _, dir := range []string{moduleGit, workspace} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeGitEntry(t, workspace, "gitdir: "+moduleGit+"\n")
	layout, err := ClassifyWorkspace(workspace, nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace: %v", err)
	}
	if layout.Kind != Submodule || layout.GitDir != moduleGit {
		t.Fatalf("layout = kind %v gitdir %q, want a submodule at %q", layout.Kind, layout.GitDir, moduleGit)
	}
	mustContain(t, layout.ProtectedPaths, filepath.Join(moduleGit, "config"), "ProtectedPaths")
	mustContain(t, layout.ProtectedPaths, filepath.Join(moduleGit, "hooks"), "ProtectedPaths")
	mustContain(t, layout.ProtectedPaths, filepath.Join(workspace, ".git"), "ProtectedPaths (pointer file)")
}

// TestClassifyProtectsEveryNestedSubmoduleConfig: a superproject protects the
// config and hooks of each submodule git directory under .git/modules,
// including a submodule of a submodule, without reading object storage, and an
// unreadable directory does not stop the rest from being protected.
func TestClassifyProtectsEveryNestedSubmoduleConfig(t *testing.T) {
	t.Parallel()
	root := bareGitDirWorkspace(t, "")
	modules := filepath.Join(root, ".git", "modules")
	moduleGits := []string{
		filepath.Join(modules, "alpha"),
		filepath.Join(modules, "alpha", "modules", "inner"),
		filepath.Join(modules, "libs", "deep"),
		filepath.Join(modules, "zeta"),
	}
	for _, gitDir := range moduleGits {
		if err := os.MkdirAll(gitDir, 0o755); err != nil {
			t.Fatal(err)
		}
		appendFile(t, filepath.Join(gitDir, "config"), "[core]\n")
	}
	// A config-named file inside object storage is not a submodule config.
	storage := filepath.Join(modules, "alpha", "objects", "pack", "config")
	if err := os.MkdirAll(filepath.Dir(storage), 0o755); err != nil {
		t.Fatal(err)
	}
	appendFile(t, storage, "[core]\n")
	if os.Geteuid() != 0 {
		locked := filepath.Join(modules, "locked")
		if err := os.Mkdir(locked, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	}

	layout, err := ClassifyWorkspace(root, nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace: %v", err)
	}
	for _, gitDir := range moduleGits {
		mustContain(t, layout.ProtectedPaths, filepath.Join(gitDir, "config"), "ProtectedPaths (submodule config)")
		mustContain(t, layout.ProtectedPaths, filepath.Join(gitDir, "hooks"), "ProtectedPaths (submodule hooks)")
	}
	for _, p := range layout.ProtectedPaths {
		if strings.Contains(p, string(filepath.Separator)+"objects"+string(filepath.Separator)) {
			t.Errorf("object storage contributed a protected path: %q", p)
		}
	}
}

// TestIsUnderAnyRoot: a path is under a root when it is the root or beneath it;
// a root nested inside the path, a sibling sharing a name prefix, and an empty
// root do not count.
func TestIsUnderAnyRoot(t *testing.T) {
	t.Parallel()
	roots := []string{"", "/ws/main"}
	for path, want := range map[string]bool{
		"/ws/main":        true,
		"/ws/main/nested": true,
		"/ws":             false,
		"/ws/main2":       false,
		"/other":          false,
	} {
		if got := isUnderAnyRoot(path, roots); got != want {
			t.Errorf("isUnderAnyRoot(%q, %v) = %v, want %v", path, roots, got, want)
		}
	}
	if isUnderAnyRoot("/ws/main", nil) {
		t.Error("isUnderAnyRoot with no roots = true")
	}
}

// linkedGitCheckout makes a committed checkout at <base>/wt, moves its git dir
// to store and leaves .git a link to it, written as target.
func linkedGitCheckout(t *testing.T, base, store, target string) (wt string) {
	t.Helper()
	wt = filepath.Join(base, "wt")
	if err := os.MkdirAll(wt, 0o755); err != nil {
		t.Fatal(err)
	}
	newRepository(t, wt)
	if err := os.MkdirAll(filepath.Dir(store), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(wt, ".git"), store); err != nil {
		t.Fatal(err)
	}
	replaceGitEntry(t, wt, func(entry string) error { return os.Symlink(target, entry) })
	return wt
}

// replaceGitEntry removes wt's .git and runs put, when not nil, to make another.
func replaceGitEntry(t *testing.T, wt string, put func(entry string) error) {
	t.Helper()
	entry := filepath.Join(wt, ".git")
	if err := os.RemoveAll(entry); err != nil {
		t.Fatal(err)
	}
	if put == nil {
		return
	}
	if err := put(entry); err != nil {
		t.Fatal(err)
	}
}

// A git dir outside the worktree reached through a linked .git is granted only
// when the link names it directly, it is a repository, and its core.worktree
// names this worktree.
func TestClassifyGrantsALinkedGitDirOutsideOnlyWhenItNamesTheWorktree(t *testing.T) {
	requireGit(t)
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, wt, store string)
		granted bool
	}{
		{"names the worktree", func(t *testing.T, wt, store string) {
			gittest.Run(t, wt, "config", "core.worktree", wt)
		}, true},
		{"names no worktree", func(*testing.T, string, string) {}, false},
		{"names another worktree", func(t *testing.T, wt, store string) {
			gittest.Run(t, wt, "config", "core.worktree", filepath.Dir(wt))
		}, false},
		{"reached through another link", func(t *testing.T, wt, store string) {
			gittest.Run(t, wt, "config", "core.worktree", wt)
			hop := filepath.Join(filepath.Dir(wt), "hop")
			if err := os.Symlink(store, hop); err != nil {
				t.Fatal(err)
			}
			replaceGitEntry(t, wt, func(entry string) error { return os.Symlink(hop, entry) })
		}, false},
		{"not a repository", func(t *testing.T, wt, store string) {
			gittest.Run(t, wt, "config", "core.worktree", wt)
			if err := os.RemoveAll(filepath.Join(store, "objects")); err != nil {
				t.Fatal(err)
			}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := clean(t.TempDir())
			store := filepath.Join(base, "store")
			wt := linkedGitCheckout(t, base, store, "../store")
			tc.prepare(t, wt, store)
			l := classify(t, wt)
			if got := grantsOutside(l); got != tc.granted || l.OutsideRefused == tc.granted {
				t.Fatalf("granted = %v, refused = %v, want granted %v: %+v", got, l.OutsideRefused, tc.granted, l)
			}
			if tc.granted && !slices.Contains(l.ReadGrantPaths, store) {
				t.Fatalf("the accepted git dir is not readable: %v", l.ReadGrantPaths)
			}
			for _, surface := range []string{filepath.Join(wt, ".git"), filepath.Join(store, "config"), filepath.Join(store, "hooks")} {
				mustContain(t, l.ProtectedPaths, surface, "ProtectedPaths")
			}
		})
	}
}

// The startup line of a session whose linked git dir outside was not granted
// names the git dir and the worktree its core.worktree must name.
func TestEnforcementLineNamesTheWorktreeALinkedGitDirMustName(t *testing.T) {
	requireGit(t)
	base := clean(t.TempDir())
	store := filepath.Join(base, "store")
	wt := linkedGitCheckout(t, base, store, "../store")
	if line := EnforcementLine(acceptFixturePolicy(t, ModeWorkspaceWrite, wt)); !strings.Contains(line, store) || !strings.Contains(line, wt) {
		t.Errorf("the line does not say what to set: %q", line)
	}
	gittest.Run(t, wt, "config", "core.worktree", wt)
	if line := EnforcementLine(acceptFixturePolicy(t, ModeWorkspaceWrite, wt)); strings.Contains(line, store) {
		t.Errorf("the line reports an accepted git dir as refused: %q", line)
	}
}

// linkedGitInsideWorktree is a checkout whose .git links to <wt>/a/store, with
// a second repository at <wt>/second.
func linkedGitInsideWorktree(t *testing.T) (wt, store string) {
	t.Helper()
	base := clean(t.TempDir())
	store = filepath.Join(base, "wt", "a", "store")
	wt = linkedGitCheckout(t, base, store, "a/store")
	newRepository(t, filepath.Join(wt, "second"))
	return wt, store
}

// changedGitLinks are the things a linked .git can be replaced with.
var changedGitLinks = map[string]func(entry string) error{
	"another link": func(entry string) error { return os.Symlink("second/.git", entry) },
	"a directory":  func(entry string) error { return os.Mkdir(entry, 0o755) },
	"a file":       func(entry string) error { return os.WriteFile(entry, []byte("gitdir: second/.git\n"), 0o644) },
	"nothing":      nil,
}

// A policy derived at the session's own worktree root, from there or from a
// worktree of its repository, is refused once .git is not the link the session
// recorded, and accepted again once that link is back.
func TestDerivedPoliciesRefuseAChangedGitLink(t *testing.T) {
	requireGit(t)
	for name, put := range changedGitLinks {
		t.Run(name, func(t *testing.T) {
			wt, _ := linkedGitInsideWorktree(t)
			lane := filepath.Join(filepath.Dir(wt), "lane")
			newWorktree(t, wt, lane)
			root := acceptFixturePolicy(t, ModeWorkspaceWrite, wt)
			inLane, err := root.ReRoot(lane)
			if err != nil {
				t.Fatalf("re-root to a worktree of the linked repository: %v", err)
			}
			derived := func() []error {
				var errs []error
				for _, from := range []*ResolvedPolicy{&root, inLane} {
					_, rerooted := from.ReRoot(wt)
					_, control := from.ControlPolicy(wt)
					errs = append(errs, rerooted, control)
				}
				return errs
			}
			replaceGitEntry(t, wt, put)
			for _, err := range derived() {
				requirePolicyRefusal(t, err)
			}
			replaceGitEntry(t, wt, func(entry string) error { return os.Symlink("a/store", entry) })
			for _, err := range derived() {
				if err != nil {
					t.Fatalf("the recorded link is back, yet a derived policy is refused: %v", err)
				}
			}
		})
	}
}

// A policy derived for a directory inside the workspace keeps the workspace's
// own git surfaces protected, whatever git layout that directory has now.
func TestDerivedPoliciesKeepTheWorkspacesGitSurfacesProtected(t *testing.T) {
	requireGit(t)
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T) (wt, gitDir, dir string)
		change  func(t *testing.T, wt, dir string)
	}{
		{"a repository above the linked git dir", func(t *testing.T) (string, string, string) {
			wt, store := linkedGitInsideWorktree(t)
			return wt, store, filepath.Dir(store)
		}, func(t *testing.T, wt, dir string) { gittest.Run(t, dir, "init", "-q") }},
		{"the link removed", func(t *testing.T) (string, string, string) {
			wt, store := linkedGitInsideWorktree(t)
			return wt, store, filepath.Dir(store)
		}, func(t *testing.T, wt, dir string) { replaceGitEntry(t, wt, nil) }},
		{"a repository in a real git dir", func(t *testing.T) (string, string, string) {
			wt := materializeWorkspace(t, MainCheckout)
			return wt, filepath.Join(wt, ".git"), filepath.Join(wt, ".git")
		}, func(t *testing.T, wt, dir string) {
			if err := os.Mkdir(filepath.Join(dir, ".git"), 0o755); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wt, gitDir, dir := tc.prepare(t)
			root := acceptFixturePolicy(t, ModeWorkspaceWrite, wt)
			tc.change(t, wt, dir)
			child, err := root.ReRoot(dir)
			if err != nil {
				requirePolicyRefusal(t, err)
				return // a refusal grants nothing
			}
			argv := buildBwrapArgv(*child, SessionDirs{}, dir)
			for _, surface := range []string{filepath.Join(gitDir, "config"), filepath.Join(gitDir, "hooks")} {
				mustContain(t, child.Git.ProtectedPaths, surface, "ProtectedPaths")
				if !hasSeq(argv, "--ro-bind", surface, surface) {
					t.Errorf("%s is not bound read-only: %v", surface, argv)
				}
			}
		})
	}
}

// writeDenied reports whether the Seatbelt profile denies writing path and
// everything beneath it.
func writeDenied(text string, params []DirParam, path string) bool {
	return slices.ContainsFunc(params, func(p DirParam) bool {
		return p.Path == path && strings.Contains(text, "(deny file-write* "+literalAndSubpath(p.Key)+")")
	})
}

// The Seatbelt profile denies writing a linked .git at the link's own place and
// the git dir's config and hooks at theirs, pins the directories above them,
// and leaves the git dir itself writable so git can commit.
func TestSeatbeltProtectsALinkedGitDir(t *testing.T) {
	requireGit(t)
	wt, store := linkedGitInsideWorktree(t)
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite}, seatbeltHost(), wt)
	if err != nil {
		t.Fatal(err)
	}
	text, params := SeatbeltPolicy(rp, SessionDirs{}, identifier.ResolveClean)
	for _, path := range []string{filepath.Join(wt, ".git"), filepath.Join(store, "config"), filepath.Join(store, "hooks")} {
		if !writeDenied(text, params, path) || !writeDenied(text, params, firmlinkAlias(path)) {
			t.Errorf("%s is not write-denied in both firmlink spellings", path)
		}
	}
	if writeDenied(text, params, store) {
		t.Error("the whole git dir is write-denied, so git cannot commit")
	}
	for _, dir := range []string{store, filepath.Dir(store)} {
		if !unlinkDenied(text, params, dir) {
			t.Errorf("%s is not pinned", dir)
		}
	}
}

// grantsOutside reports whether a layout grants anything outside its worktree.
func grantsOutside(l GitLayout) bool {
	outside := func(p string) bool { return !identifier.PathUnder(p, l.WorktreeRoot) }
	return slices.ContainsFunc(l.ReadGrantPaths, outside) || slices.ContainsFunc(l.WritablePaths, outside)
}

func writePointer(t *testing.T, worktree, gitDir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func classify(t *testing.T, cwd string) GitLayout {
	t.Helper()
	l, err := ClassifyWorkspace(cwd, nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace(%s): %v", cwd, err)
	}
	return l
}

// A genuine linked worktree points back at itself, so its common dir is granted.
func TestClassifyGrantsALinkedWorktreeThatPointsBack(t *testing.T) {
	requireGit(t)
	cwd := materializeWorkspace(t, LinkedWorktree)
	l := classify(t, cwd)
	if l.Kind != LinkedWorktree || !slices.Contains(l.ReadGrantPaths, l.CommonDir) {
		t.Fatalf("a valid linked worktree must be granted its common dir: %+v", l)
	}
}

// A .git pointer at another worktree's registry entry, whose back-pointer names
// that other worktree, grants nothing outside.
func TestClassifyRefusesAPointerAtAnotherWorktreesEntry(t *testing.T) {
	requireGit(t)
	other := materializeWorkspace(t, LinkedWorktree)
	entry := classify(t, other).GitDir
	workspace := clean(t.TempDir())
	writePointer(t, workspace, entry)
	if l := classify(t, workspace); grantsOutside(l) {
		t.Fatalf("the pointer was granted the other repository: %+v", l)
	}
}

// A pointer that reaches the git dir through a symlink grants nothing outside.
// The startup line and the refusal of a switch there give the pointer that does.
func TestAPointerThroughALinkIsRefusedWithThePointerToWrite(t *testing.T) {
	requireGit(t)
	cwd := materializeWorkspace(t, LinkedWorktree)
	l := classify(t, cwd)
	main := filepath.Dir(l.CommonDir)
	link := filepath.Join(clean(t.TempDir()), "link")
	if err := os.Symlink(main, link); err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(main, l.GitDir)
	if err != nil {
		t.Fatal(err)
	}
	root := acceptFixturePolicy(t, ModeWorkspaceWrite, main)
	advised := "gitdir: " + l.GitDir

	writePointer(t, cwd, filepath.Join(link, rel))
	if got := classify(t, cwd); grantsOutside(got) {
		t.Fatalf("a pointer through a link was granted: %+v", got)
	}
	if line := EnforcementLine(acceptFixturePolicy(t, ModeWorkspaceWrite, cwd)); !strings.Contains(line, advised) {
		t.Errorf("the startup line does not give the pointer to write: %q", line)
	}
	_, err = root.ReRoot(cwd)
	requirePolicyRefusal(t, err)
	if !strings.Contains(err.Error(), advised) {
		t.Errorf("the refusal does not give the pointer to write: %v", err)
	}

	if err := os.WriteFile(filepath.Join(cwd, ".git"), []byte(advised+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if line := EnforcementLine(acceptFixturePolicy(t, ModeWorkspaceWrite, cwd)); strings.Contains(line, l.GitDir) {
		t.Errorf("the advised pointer is not granted: %q", line)
	}
	if _, err := root.ReRoot(cwd); err != nil {
		t.Errorf("the advised pointer is refused: %v", err)
	}
}

// A git dir that names this worktree but whose common dir is not a repository
// grants nothing outside, and so does a .git pointing under a folder named
// worktrees outside the workspace.
func TestClassifyRefusesACommonDirThatIsNotARepository(t *testing.T) {
	cwd := clean(t.TempDir())
	entry := filepath.Join(clean(t.TempDir()), "fake", "worktrees", "x")
	if err := os.MkdirAll(entry, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(entry, "gitdir"), []byte(filepath.Join(cwd, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writePointer(t, cwd, entry)
	if l := classify(t, cwd); grantsOutside(l) {
		t.Fatalf("a common dir without HEAD, objects and refs was granted: %+v", l)
	}
}

// A .git pointing under a folder named worktrees inside the workspace grants
// nothing outside it.
func TestClassifyKeepsAWorktreesFolderInsideTheWorkspaceInside(t *testing.T) {
	cwd := clean(t.TempDir())
	entry := filepath.Join(cwd, "x", "worktrees", "y")
	if err := os.MkdirAll(entry, 0o755); err != nil {
		t.Fatal(err)
	}
	writePointer(t, cwd, entry)
	if l := classify(t, cwd); grantsOutside(l) {
		t.Fatalf("a git dir inside the workspace granted something outside: %+v", l)
	}
}

// submoduleAt makes a superproject with a submodule at path and returns the
// submodule's worktree. Where git puts a submodule's git dir depends on path, so
// git writes the layout for each path.
func submoduleAt(t *testing.T, path string) (super, sub string) {
	t.Helper()
	requireGit(t)
	files := gitLayout("submodule at "+path, func() fstest.MapFS {
		src, made := t.TempDir(), t.TempDir()
		newRepository(t, src)
		newRepository(t, made)
		gittest.Run(t, made, "submodule", "add", "-q", src, path)
		return readTree(t, made, func(string) bool { return true })
	})
	super = clean(t.TempDir())
	if err := os.CopyFS(super, files); err != nil {
		t.Fatal(err)
	}
	return super, filepath.Join(super, path)
}

// A submodule at worktrees/foo is a submodule, granted its own git dir only.
func TestClassifyTakesASubmoduleAtWorktreesFooAsASubmodule(t *testing.T) {
	super, sub := submoduleAt(t, "worktrees/foo")
	l := classify(t, sub)
	if l.Kind != Submodule || l.CommonDir != l.GitDir {
		t.Fatalf("a submodule at worktrees/foo must be classified a submodule: %+v", l)
	}
	if slices.Contains(l.ReadGrantPaths, filepath.Join(super, ".git", "modules")) {
		t.Fatalf("the whole modules directory was granted: %+v", l)
	}
}

// When a submodule at worktrees/foo also validates as a linked worktree, the
// narrower submodule shape wins.
func TestClassifyPrefersTheSubmoduleShapeWhenBothValidate(t *testing.T) {
	_, sub := submoduleAt(t, "worktrees/foo")
	gitDir := classify(t, sub).GitDir
	if err := os.WriteFile(filepath.Join(gitDir, "gitdir"), []byte(filepath.Join(sub, ".git")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if l := classify(t, sub); l.Kind != Submodule || l.CommonDir != gitDir {
		t.Fatalf("the submodule shape must win: %+v", l)
	}
}

// A symlinked .git directory outside the worktree grants nothing outside.
func TestClassifyRefusesASymlinkedGitDirOutside(t *testing.T) {
	requireGit(t)
	repo := materializeWorkspace(t, MainCheckout)
	cwd := clean(t.TempDir())
	if err := os.Symlink(filepath.Join(repo, ".git"), filepath.Join(cwd, ".git")); err != nil {
		t.Fatal(err)
	}
	if l := classify(t, cwd); grantsOutside(l) {
		t.Fatalf("a symlinked .git outside the worktree was granted: %+v", l)
	}
}

// argvBindsWritable reports whether argv binds path writable at its own place.
func argvBindsWritable(argv []string, path string) bool {
	for i := 0; i+2 < len(argv); i++ {
		if argv[i] == "--bind" && argv[i+1] == path && argv[i+2] == path {
			return true
		}
	}
	return false
}

// refusedAncestorPointer makes a workspace whose .git points at a registry
// entry under the workspace's own parent, which classification refuses.
func refusedAncestorPointer(t *testing.T) (parent, ws string, rp ResolvedPolicy) {
	t.Helper()
	parent = filepath.Join(clean(t.TempDir()), "code")
	ws = filepath.Join(parent, "proj")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	writePointer(t, ws, filepath.Join(parent, "worktrees", "x"))
	rp = acceptFixturePolicy(t, ModeWorkspaceWrite, ws)
	if !rp.Git.OutsideRefused {
		t.Fatalf("fixture pointer was accepted: %+v", rp.Git)
	}
	return parent, ws, rp
}

// A refused outside git dir is never bound writable, even when it is an
// ancestor of the workspace.
func TestBwrapDoesNotBindARefusedCommonDir(t *testing.T) {
	parent, ws, rp := refusedAncestorPointer(t)
	argv := buildBwrapArgv(rp, SessionDirs{}, ws)
	if argvBindsWritable(argv, parent) || slices.Contains(bwrapWriteRoots(rp), parent) {
		t.Fatalf("the workspace's parent is bound writable: %v", argv)
	}
}

// A refused outside git dir has no surface created in it.
func TestNewWrapperCreatesNothingForARefusedCommonDir(t *testing.T) {
	parent, _, rp := refusedAncestorPointer(t)
	if _, err := NewWrapper(rp, "/usr/bin/bwrap", SessionDirs{}); err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	entries, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("something was created beside the workspace: %v", entries)
	}
}

// A .git pointer at a git dir that does not exist yet is judged by where that
// git dir would land: one behind a link out of the worktree lies outside it, and
// without proof grants nothing there.
func TestClassifyRefusesAMissingGitDirBehindALinkOutOfTheWorktree(t *testing.T) {
	worktree, outside := clean(t.TempDir()), clean(t.TempDir())
	symlink(t, outside, filepath.Join(worktree, "link"))
	symlink(t, filepath.Join(outside, "missing"), filepath.Join(worktree, "dangling"))
	for _, link := range []string{"link", "dangling"} {
		writePointer(t, worktree, filepath.Join(link, "repo", ".git", "worktrees", "lane"))
		if l := classify(t, worktree); !l.OutsideRefused || grantsOutside(l) {
			t.Fatalf("a missing git dir outside the worktree was accepted through %s: %+v", link, l)
		}
	}
}

// A git ceiling that does not exist yet stops the search for a directory below
// it, also when both are spelled through a link.
func TestClassifyStopsAtAMissingCeilingBehindALink(t *testing.T) {
	repo, elsewhere := clean(t.TempDir()), clean(t.TempDir())
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	symlink(t, repo, filepath.Join(elsewhere, "link"))
	ceiling := filepath.Join(elsewhere, "link", "missing")
	l, err := ClassifyWorkspace(filepath.Join(ceiling, "work"), []string{ceiling})
	if err != nil {
		t.Fatal(err)
	}
	if l.Kind != NonGit {
		t.Errorf("the search passed the ceiling: %+v", l)
	}
}

// A git dir outside the worktree is granted whole, since git writes its lock
// files directly in it, and it keeps its place.
func TestAGitDirOutsideTheWorktreeIsWritableAndStays(t *testing.T) {
	requireGit(t)
	base := clean(t.TempDir())
	linked := linkedGitCheckout(t, base, filepath.Join(base, "store"), "../store")
	gittest.Run(t, linked, "config", "core.worktree", linked)
	super := materializeWorkspace(t, MainCheckout)
	gittest.Run(t, super, "submodule", "add", "-q", linked, "sub")
	for name, cwd := range map[string]string{
		"linked .git":     linked,
		"submodule":       filepath.Join(super, "sub"),
		"linked worktree": materializeWorkspace(t, LinkedWorktree),
	} {
		t.Run(name, func(t *testing.T) {
			rp := acceptFixturePolicy(t, ModeWorkspaceWrite, cwd)
			if !slices.Contains(rp.Spawned.WriteRoots, rp.Git.GitDir) {
				t.Errorf("%s is not writable: %v", rp.Git.GitDir, rp.Spawned.WriteRoots)
			}
			if !slices.Contains(bwrapWriteRoots(rp), rp.Git.CommonDir) {
				t.Errorf("bubblewrap does not bind %s: %v", rp.Git.CommonDir, bwrapWriteRoots(rp))
			}
			if text, params := SeatbeltPolicy(rp, SessionDirs{}, identityCanon); !unlinkDenied(text, params, rp.Git.GitDir) {
				t.Errorf("%s may be moved on Seatbelt", rp.Git.GitDir)
			}
		})
	}
}

// An included config file in the shared git dir is protected like the config
// that includes it: a command in a linked worktree can write beside it.
func TestClassifyProtectsAConfigIncludedFromTheSharedGitDir(t *testing.T) {
	requireGit(t)
	l := classify(t, materializeWorkspace(t, LinkedWorktree))
	gittest.Run(t, l.WorktreeRoot, "config", "include.path", "extra.cfg")
	if l, extra := classify(t, l.WorktreeRoot), filepath.Join(l.CommonDir, "extra.cfg"); !slices.Contains(l.ProtectedPaths, extra) {
		t.Errorf("%s is not protected: %v", extra, l.ProtectedPaths)
	}
}

// darwinHostWithGitGlobalConfig is a Seatbelt-capable Mac whose probe found the
// given global git config files.
func darwinHostWithGitGlobalConfig(paths ...string) HostFacts {
	h := darwinSeatbeltHost()
	h.GitGlobalConfigPaths = paths
	return h
}

// gitGlobalConfigFiles materializes a fake home holding both files git consults
// for global configuration. They must exist on disk because RootGuard stats a
// candidate to compare file identities.
func gitGlobalConfigFiles(t *testing.T) (home, dotfile, xdgFile string) {
	t.Helper()
	home = t.TempDir()
	dotfile = filepath.Join(home, ".gitconfig")
	xdgFile = filepath.Join(home, ".config", "git", "config")
	if err := os.MkdirAll(filepath.Dir(xdgFile), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{dotfile, xdgFile} {
		if err := os.WriteFile(f, []byte("[user]\n\tname = t\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return home, dotfile, xdgFile
}

// gitConfigProbeSystem answers the calls probeGitGlobalConfigPaths makes: a home
// directory, an environment, and a real on-disk existence test.
type gitConfigProbeSystem struct {
	stubProbeSystem
	home    string
	homeErr error
}

func (s gitConfigProbeSystem) userHomeDir() (string, error) { return s.home, s.homeErr }
func (gitConfigProbeSystem) nonDirectoryFile(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

// TestProbeGitGlobalConfigPaths pins which paths git actually consults
// (git-config(1) FILES: $XDG_CONFIG_HOME/git/config then ~/.gitconfig, BOTH read
// when both exist) and that anything else contributes nothing.
func TestProbeGitGlobalConfigPaths(t *testing.T) {
	t.Parallel()
	home, dotfile, xdgFile := gitGlobalConfigFiles(t)

	xdgHome := t.TempDir()
	xdgConfig := filepath.Join(xdgHome, "git", "config")
	if err := os.MkdirAll(filepath.Dir(xdgConfig), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(xdgConfig, []byte("[user]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	emptyHome := t.TempDir()
	// A DIRECTORY named like the config file must never be admitted: granting it
	// would widen a file-exact grant into a tree.
	dirHome := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dirHome, ".gitconfig"), 0o755); err != nil {
		t.Fatal(err)
	}
	envGlobal := filepath.Join(t.TempDir(), "env-global")
	if err := os.WriteFile(envGlobal, []byte("[user]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	envDir := t.TempDir()

	for _, tc := range []struct {
		name   string
		system gitConfigProbeSystem
		want   []string
	}{
		{
			name:   "both files, XDG unset",
			system: gitConfigProbeSystem{home: home},
			want:   []string{xdgFile, dotfile},
		},
		{
			name:   "XDG_CONFIG_HOME redirects the first file",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"XDG_CONFIG_HOME": xdgHome}}, home: home},
			want:   []string{xdgConfig, dotfile},
		},
		{
			name:   "a relative XDG_CONFIG_HOME is ignored",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"XDG_CONFIG_HOME": "relative/config"}}, home: home},
			want:   []string{dotfile},
		},
		{
			name:   "no global config at all",
			system: gitConfigProbeSystem{home: emptyHome},
			want:   nil,
		},
		{
			name:   "a directory is never admitted",
			system: gitConfigProbeSystem{home: dirHome},
			want:   nil,
		},
		{
			name:   "no resolvable home",
			system: gitConfigProbeSystem{homeErr: errors.New("no home")},
			want:   nil,
		},
		{
			name:   "GIT_CONFIG_GLOBAL names the global config in place of the FILES",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_GLOBAL": envGlobal}}, home: home},
			want:   []string{envGlobal},
		},
		{
			name:   "an explicit empty GIT_CONFIG_GLOBAL names no config",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_GLOBAL": ""}}, home: home},
			want:   nil,
		},
		{
			name:   "a relative GIT_CONFIG_GLOBAL contributes nothing",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_GLOBAL": "config"}}, home: home},
			want:   nil,
		},
		{
			name:   "a missing GIT_CONFIG_GLOBAL contributes nothing",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_GLOBAL": filepath.Join(home, "absent")}}, home: home},
			want:   nil,
		},
		{
			name:   "a directory GIT_CONFIG_GLOBAL contributes nothing",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_GLOBAL": envDir}}, home: home},
			want:   nil,
		},
		{
			name:   "GIT_CONFIG_GLOBAL on the null device contributes nothing",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_GLOBAL": os.DevNull}}, home: home},
			want:   nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := probeGitGlobalConfigPaths(tc.system); !slices.Equal(got, tc.want) {
				t.Errorf("probeGitGlobalConfigPaths = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestProbeGitSystemConfigPaths pins that only an actual override that git will
// read is granted: a non-empty absolute existing FILE, with GIT_CONFIG_NOSYSTEM
// not enabled. The built-in /etc/gitconfig already sits under a restricted
// system read root.
func TestProbeGitSystemConfigPaths(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	systemConfig := filepath.Join(home, "gitconfig-system")
	if err := os.WriteFile(systemConfig, []byte("[user]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		system gitConfigProbeSystem
		want   []string
	}{
		{
			name:   "an absolute existing override is granted",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_SYSTEM": systemConfig}}, home: home},
			want:   []string{systemConfig},
		},
		{
			name:   "GIT_CONFIG_NOSYSTEM=1 disables the override",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_SYSTEM": systemConfig, "GIT_CONFIG_NOSYSTEM": "1"}}, home: home},
			want:   nil,
		},
		{
			name:   "GIT_CONFIG_NOSYSTEM=true disables the override",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_SYSTEM": systemConfig, "GIT_CONFIG_NOSYSTEM": "true"}}, home: home},
			want:   nil,
		},
		{
			name:   "GIT_CONFIG_NOSYSTEM=0 leaves the override",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_SYSTEM": systemConfig, "GIT_CONFIG_NOSYSTEM": "0"}}, home: home},
			want:   []string{systemConfig},
		},
		{
			name:   "GIT_CONFIG_NOSYSTEM=0x0 leaves the override",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_SYSTEM": systemConfig, "GIT_CONFIG_NOSYSTEM": "0x0"}}, home: home},
			want:   []string{systemConfig},
		},
		{
			name:   "GIT_CONFIG_NOSYSTEM=0x1 disables the override",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_SYSTEM": systemConfig, "GIT_CONFIG_NOSYSTEM": "0x1"}}, home: home},
			want:   nil,
		},
		{
			name:   "GIT_CONFIG_NOSYSTEM=010 disables the override",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_SYSTEM": systemConfig, "GIT_CONFIG_NOSYSTEM": "010"}}, home: home},
			want:   nil,
		},
		{
			name:   "GIT_CONFIG_NOSYSTEM with a leading space and 0 leaves the override",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_SYSTEM": systemConfig, "GIT_CONFIG_NOSYSTEM": " 0"}}, home: home},
			want:   []string{systemConfig},
		},
		{
			name:   "a value git rejects as a boolean grants nothing because git will not run",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_SYSTEM": systemConfig, "GIT_CONFIG_NOSYSTEM": "maybe"}}, home: home},
			want:   nil,
		},
		{
			name:   "a relative override contributes nothing",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_SYSTEM": "gitconfig-system"}}, home: home},
			want:   nil,
		},
		{
			name:   "a missing override contributes nothing",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_SYSTEM": filepath.Join(home, "absent")}}, home: home},
			want:   nil,
		},
		{
			name:   "an empty override contributes nothing",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_SYSTEM": ""}}, home: home},
			want:   nil,
		},
		{
			name:   "an override on the null device contributes nothing",
			system: gitConfigProbeSystem{stubProbeSystem: stubProbeSystem{env: map[string]string{"GIT_CONFIG_SYSTEM": os.DevNull}}, home: home},
			want:   nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := probeGitSystemConfigPaths(tc.system); !slices.Equal(got, tc.want) {
				t.Errorf("probeGitSystemConfigPaths = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestGitConfigFileOverrideRejectsAParentAfterASymlink pins that the file an
// override admits is the file it grants: a ".." after a symlink resolves to a
// different object than filepath.Clean reports, so the spelling is refused
// rather than granting a directory the admission check never saw. A plain
// symlink, which names the file that was checked, is still admitted.
func TestGitConfigFileOverrideRejectsAParentAfterASymlink(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	if err := os.MkdirAll(filepath.Join(repo, "a", "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(repo, "a", "b"), filepath.Join(repo, "link")); err != nil {
		t.Skipf("cannot create a symlink on this volume: %v", err)
	}
	config := filepath.Join(repo, ".config")
	if err := os.WriteFile(config, []byte("[user]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The cleaned spelling is a directory; the kernel resolves the symlink first
	// and reaches the regular file above.
	if err := os.MkdirAll(filepath.Join(base, ".config"), 0o755); err != nil {
		t.Fatal(err)
	}
	system := gitConfigProbeSystem{home: base}
	attack := filepath.Join(repo, "link") + "/../.." + "/.config"
	if !system.nonDirectoryFile(attack) {
		t.Fatalf("fixture: %s must stat as a file", attack)
	}
	if got := gitConfigFileOverride(attack, system); len(got) != 0 {
		t.Errorf("a parent component after a symlink must not be granted: %v", got)
	}

	linkFile := filepath.Join(repo, "config-link")
	if err := os.Symlink(config, linkFile); err != nil {
		t.Fatal(err)
	}
	if got := gitConfigFileOverride(linkFile, system); !slices.Equal(got, []string{linkFile}) {
		t.Errorf("a plain symlink to the checked file must be granted as %q, got %v", linkFile, got)
	}
}

// TestNullDeviceGitConfigAddsNoRestrictedReadRoot pins the portable boundary of
// the Linux admission failure: Git config overrides naming /dev/null contribute
// no restricted read root and no bwrap bind. Every sandbox already provides
// /dev/null; binding it earlier is shadowed by --dev, which admission then
// reports as a mount mismatch. The probe uses hostProbeSystem's real filesystem
// check so restoring its /dev/null admission fails this test.
func TestNullDeviceGitConfigAddsNoRestrictedReadRoot(t *testing.T) {
	assertNoNullDeviceReadRoot := func(t *testing.T, host HostFacts) {
		t.Helper()
		cwd := canonicalTempDir(t)
		rp := mustResolve(t, SandboxPolicy{Mode: ModeRestricted, Network: new(true)}, host, cwd)
		if slices.Contains(rp.Spawned.ReadRoots, os.DevNull) {
			t.Errorf("/dev/null must not be a restricted read root: %v", rp.Spawned.ReadRoots)
		}
		if args := buildBwrapArgv(rp, SessionDirs{}, cwd); hasSeq(args, "--ro-bind", os.DevNull, os.DevNull) {
			t.Errorf("/dev/null must not be bound before --dev: %v", args)
		}
	}
	t.Run("GIT_CONFIG_GLOBAL", func(t *testing.T) {
		t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
		host := bwrapHost()
		host.Home = t.TempDir()
		host.GitGlobalConfigPaths = probeGitGlobalConfigPaths(hostProbeSystem{})
		assertNoNullDeviceReadRoot(t, host)
	})
	t.Run("GIT_CONFIG_SYSTEM", func(t *testing.T) {
		t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
		t.Setenv("GIT_CONFIG_NOSYSTEM", "0")
		host := bwrapHost()
		host.Home = t.TempDir()
		host.GitSystemConfigPaths = probeGitSystemConfigPaths(hostProbeSystem{})
		assertNoNullDeviceReadRoot(t, host)
	})
}

// These tests drive the BWRAP argv builder and its git-surface preparation from
// any build host: bwrapFacts reports OS "linux" (Resolve keys on HostFacts.OS,
// not runtime.GOOS), and every asserted path comes from a canonicalized fixture,
// so darwin's /var → /private/var firmlink cannot make them spurious. Nothing
// here starts bubblewrap; they pin policy assembly and argv structure.

func gitSurfaceFixture(t *testing.T, kind WorkspaceKind, mode Mode) (ResolvedPolicy, string) {
	t.Helper()
	home := identifier.ResolveClean(t.TempDir())
	cwd := materializeWorkspace(t, kind)
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: mode, Network: &net}, bwrapFacts(home), cwd)
	if err != nil {
		t.Fatalf("Resolve(%v, %v): %v", kind, mode, err)
	}
	return rp, cwd
}

func mustWrapper(t *testing.T, rp ResolvedPolicy) *Wrapper {
	t.Helper()
	w, err := NewWrapper(rp, "/usr/bin/bwrap", SessionDirs{Scratch: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	return w
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// A main checkout has no commondir, and it sits under the worktree write root —
// so bubblewrap used to pin it with /dev/null and leave an EMPTY commondir behind,
// which git treats as fatal for that repo forever. Wrapper construction must
// instead create it holding ".", the self-referential common dir a git dir
// without the file already means.
func TestPrepareGitSurfacesCreatesCommondirForMainCheckout(t *testing.T) {
	requireGit(t)
	rp, cwd := gitSurfaceFixture(t, MainCheckout, ModeWorkspaceWrite)
	commondir := filepath.Join(cwd, ".git", "commondir")
	if pathExists(commondir) {
		t.Fatalf("fixture precondition: a main checkout must start without %s", commondir)
	}

	mustWrapper(t, rp)

	if got := readFile(t, commondir); got != ".\n" {
		t.Errorf("pre-created commondir = %q, want %q", got, ".\n")
	}
	// The prepared surface must be pinned over ITSELF, never over /dev/null —
	// a /dev/null pin is what materialized the empty file in the first place.
	args := buildBwrapArgv(rp, SessionDirs{Scratch: t.TempDir()}, cwd)
	if !hasSeq(args, "--ro-bind", commondir, commondir) {
		t.Errorf("commondir must be re-bound read-only over itself: %v", args)
	}
	if hasSeq(args, "--ro-bind", "/dev/null", commondir) {
		t.Errorf("commondir must never be pinned with a /dev/null bind: %v", args)
	}
}

// Every missing protected surface under a write root is created before it is
// pinned, with content git reads as carrying no directive, and no staging file
// is left in the user's .git.
func TestPrepareGitSurfacesCreatesEveryMissingSurfaceInert(t *testing.T) {
	requireGit(t)
	rp, cwd := gitSurfaceFixture(t, MainCheckout, ModeWorkspaceWrite)
	gitDir := filepath.Join(cwd, ".git")

	mustWrapper(t, rp)

	if fi, err := os.Lstat(filepath.Join(gitDir, "config.worktree")); err != nil || !fi.Mode().IsRegular() || fi.Size() != 0 {
		t.Errorf("config.worktree = %v, %v; want an empty regular file", fi, err)
	}
	if fi, err := os.Lstat(filepath.Join(gitDir, "hooks")); err != nil || !fi.IsDir() {
		t.Errorf("hooks = %v, %v; want a directory", fi, err)
	}
	entries, err := os.ReadDir(gitDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".evener-sandbox-") {
			t.Errorf("preparation left a staging file behind: %s", e.Name())
		}
	}
}

// A bare repository is its own common dir wherever it is kept, so a session in a
// worktree linked to it leaves it usable.
func TestPrepareGitSurfacesKeepsABareRepositoryUsable(t *testing.T) {
	requireGit(t)
	base := canonicalTempDir(t)
	src, bare, lane := filepath.Join(base, "src"), filepath.Join(base, "worktrees", "repo.git"), filepath.Join(base, "lane")
	if err := os.Mkdir(src, 0o755); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, src, "init", "-q")
	gittest.Run(t, src, "commit", "-q", "--allow-empty", "-m", "start")
	gittest.Run(t, src, "clone", "-q", "--bare", src, bare)
	gittest.Run(t, bare, "worktree", "add", "-q", lane, "-b", "lane")
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite}, bwrapFacts(t.TempDir()), lane)
	if err != nil {
		t.Fatal(err)
	}

	mustWrapper(t, rp)

	if got := readFile(t, filepath.Join(bare, "commondir")); got != ".\n" {
		t.Errorf("commondir = %q, want %q", got, ".\n")
	}
	gittest.Run(t, bare, "log", "-1")
	gittest.Run(t, lane, "log", "-1")
}

// A worktree's own entry leads to the common dir two directories up.
func TestPrepareGitSurfacesRestoresAnEntrysCommondir(t *testing.T) {
	requireGit(t)
	rp, cwd := gitSurfaceFixture(t, LinkedWorktree, ModeWorkspaceWrite)
	if err := os.Remove(filepath.Join(rp.Git.GitDir, "commondir")); err != nil {
		t.Fatal(err)
	}

	mustWrapper(t, rp)

	gittest.Run(t, cwd, "log", "-1")
}

// Preparation must never modify a surface that already exists — truncating a real
// commondir (or any protected file) would be its own corruption bug.
func TestPrepareGitSurfacesNeverModifiesExistingFile(t *testing.T) {
	requireGit(t)
	rp, cwd := gitSurfaceFixture(t, MainCheckout, ModeWorkspaceWrite)
	commondir := filepath.Join(cwd, ".git", "commondir")
	const sentinel = "../weird-but-not-ours\n"
	if err := os.WriteFile(commondir, []byte(sentinel), 0o644); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(cwd, ".git", "config")
	before := readFile(t, config)

	mustWrapper(t, rp)

	if got := readFile(t, commondir); got != sentinel {
		t.Errorf("existing commondir was rewritten: got %q, want %q", got, sentinel)
	}
	if got := readFile(t, config); got != before {
		t.Errorf("existing config was rewritten: got %q, want %q", got, before)
	}
}

// Concurrent sessions starting on the same repo race to claim the same surface.
// The claim is a hardlink, so exactly one wins and the losers succeed on EEXIST —
// and the name never appears with partial content.
func TestPrepareGitSurfacesIsConcurrencySafe(t *testing.T) {
	requireGit(t)
	rp, cwd := gitSurfaceFixture(t, MainCheckout, ModeWorkspaceWrite)
	commondir := filepath.Join(cwd, ".git", "commondir")

	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Go(func() {
			_, errs[i] = NewWrapper(rp, "/usr/bin/bwrap", SessionDirs{Scratch: t.TempDir()})
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("concurrent prepare %d: %v", i, err)
		}
	}
	if got := readFile(t, commondir); got != ".\n" {
		t.Errorf("after concurrent preparation commondir = %q, want %q", got, ".\n")
	}
}

// A read-only session pins nothing (no write root can reach a protected surface),
// so it must write nothing into the user's .git either.
func TestPrepareGitSurfacesSkipsReadOnlyMode(t *testing.T) {
	requireGit(t)
	rp, cwd := gitSurfaceFixture(t, MainCheckout, ModeReadOnly)
	mustWrapper(t, rp)
	if pathExists(filepath.Join(cwd, ".git", "commondir")) {
		t.Error("a read-only session must not create anything in the user's .git")
	}
}

// The Seatbelt backend matches path strings and creates nothing, so it needs no
// preparation and must not write into the user's repo.
func TestPrepareGitSurfacesNotRunForSeatbelt(t *testing.T) {
	requireGit(t)
	home := identifier.ResolveClean(t.TempDir())
	cwd := materializeWorkspace(t, MainCheckout)
	net := true
	facts := HostFacts{OS: "darwin", Home: home, SandboxExecPath: "/usr/bin/sandbox-exec"}
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if rp.Backend != BackendSeatbelt {
		t.Fatalf("expected the seatbelt backend, got %v", rp.Backend)
	}
	mustWrapper(t, rp)
	if pathExists(filepath.Join(cwd, ".git", "commondir")) {
		t.Error("the seatbelt backend must not prepare (or create) git surfaces")
	}
}

// The packed-refs parity grant: a linked worktree's common dir has no writable
// parent, so it is bound writable as a whole DIRECTORY. That is what lets git
// create packed-refs.lock / packed-refs.new / logs / rr-cache there, which a
// leaf-by-leaf bind cannot express.
func TestBwrapCommonDirGrantedWritableForLinkedWorktree(t *testing.T) {
	requireGit(t)
	rp, cwd := gitSurfaceFixture(t, LinkedWorktree, ModeWorkspaceWrite)
	cd := rp.Git.CommonDir
	if cd == "" || isUnderAnyRoot(cd, rp.Spawned.WriteRoots) {
		t.Fatalf("fixture precondition: a linked worktree's common dir %q must sit outside every write root", cd)
	}
	args := buildBwrapArgv(rp, SessionDirs{Scratch: t.TempDir()}, cwd)
	if !hasSeq(args, "--bind", cd, cd) {
		t.Fatalf("common dir %q must be bound writable at directory level: %v", cd, args)
	}
	// The gap this closes: names git creates lazily are now reachable because
	// their PARENT is writable, not because each name was bound.
	for _, leaf := range []string{"packed-refs.lock", "packed-refs.new", "rr-cache"} {
		if pathExists(filepath.Join(cd, leaf)) {
			t.Fatalf("fixture precondition: %s must not exist yet", leaf)
		}
	}
}

func TestBwrapCommonDirNotGrantedForMainCheckout(t *testing.T) {
	requireGit(t)
	rp, cwd := gitSurfaceFixture(t, MainCheckout, ModeWorkspaceWrite)
	if got := commonDirWriteGrant(rp); got != "" {
		t.Errorf("a main checkout's .git is already under the worktree write root; extra grant %q is a widening", got)
	}
	_ = cwd
	if slices.Contains(bwrapWriteRoots(rp), rp.Git.CommonDir) {
		t.Errorf("main checkout must not get a separate common-dir write root: %v", bwrapWriteRoots(rp))
	}
}

func TestBwrapCommonDirNotGrantedInReadOnlyMode(t *testing.T) {
	requireGit(t)
	rp, cwd := gitSurfaceFixture(t, LinkedWorktree, ModeReadOnly)
	if got := commonDirWriteGrant(rp); got != "" {
		t.Errorf("a read-only session must never bind the common dir writable, got %q", got)
	}
	args := buildBwrapArgv(rp, SessionDirs{Scratch: t.TempDir()}, cwd)
	if hasSeq(args, "--bind", rp.Git.CommonDir, rp.Git.CommonDir) {
		t.Errorf("read-only session must not bind the common dir writable: %v", args)
	}
}

// bwrapMount is one mount operation from a bwrap flag vector, with its argv index.
type bwrapMount struct {
	op     string
	target string
	at     int
}

// parseBwrapMounts extracts the mount operations from a bwrap flag vector in
// order, skipping flags that mount nothing. bwrap applies operations in argv
// order and a later mount shadows an earlier one, so the LAST operation covering
// a path decides what that path is.
func parseBwrapMounts(args []string) []bwrapMount {
	var out []bwrapMount
	for i := 0; i < len(args); {
		switch args[i] {
		case "--ro-bind", "--bind", "--dev-bind":
			if i+2 < len(args) {
				out = append(out, bwrapMount{args[i], args[i+2], i})
			}
			i += 3
		case "--tmpfs", "--remount-ro", "--dev", "--proc", "--tmp-overlay":
			if i+1 < len(args) {
				out = append(out, bwrapMount{args[i], args[i+1], i})
			}
			i += 2
		case "--overlay-src", "--chdir", "--argv0":
			i += 2
		default:
			i++
		}
	}
	return out
}

// governingMount returns the last mount operation covering path (the path itself
// or an ancestor), and false when nothing covers it.
func governingMount(mounts []bwrapMount, path string) (bwrapMount, bool) {
	var found bwrapMount
	ok := false
	for _, m := range mounts {
		if m.target == path || identifier.PathUnder(path, m.target) {
			found, ok = m, true
		}
	}
	return found, ok
}

// hostWritableMount reports whether a mount makes what it covers writable through
// to the host filesystem. A bind is writable; a tmpfs or tmp-overlay is writable
// but private (host untouched); a ro-bind, a remount-ro, and the fresh /dev and
// /proc are not host-writable.
func hostWritableMount(op string) bool { return op == "--bind" || op == "--dev-bind" }

// Every protected git surface must be write-denied in every mode and layout, and
// the proof must not rest on reading two argv entries in the right order: it
// resolves, for each protected path, which mount actually governs it after all
// binds are applied — including the new writable common-dir bind that now sits
// UNDER the protection re-binds.
//
// This is an argv-structural proof plus bwrap's documented later-mount-wins
// ordering; it is not an executed bwrap run (this backend runs only on Linux).
func TestBwrapProtectedGitSurfacesStayWriteDenied(t *testing.T) {
	requireGit(t)
	for _, kind := range []WorkspaceKind{MainCheckout, LinkedWorktree} {
		for _, mode := range []Mode{ModeReadOnly, ModeWorkspaceWrite, ModeRestricted} {
			t.Run(kind.String()+"/"+mode.String(), func(t *testing.T) {
				rp, cwd := gitSurfaceFixture(t, kind, mode)
				mustWrapper(t, rp) // preparation runs exactly as it does in production
				args := buildBwrapArgv(rp, SessionDirs{Scratch: t.TempDir()}, cwd)
				mounts := parseBwrapMounts(args)
				if len(rp.Git.ProtectedPaths) == 0 {
					t.Fatalf("fixture precondition: %v/%v resolved no protected paths", kind, mode)
				}
				for _, p := range rp.Git.ProtectedPaths {
					m, ok := governingMount(mounts, p)
					if !ok {
						continue // nothing mounts it: unreachable, so unwritable
					}
					if hostWritableMount(m.op) {
						t.Errorf("protected surface %q is governed by a writable %s of %q: %v", p, m.op, m.target, args)
					}
				}
			})
		}
	}
}

// The protection re-binds must be emitted AFTER the writable common-dir bind, or
// the bind would land on top and silently invert the denial.
func TestBwrapProtectedRebindsFollowCommonDirGrant(t *testing.T) {
	requireGit(t)
	rp, cwd := gitSurfaceFixture(t, LinkedWorktree, ModeWorkspaceWrite)
	mustWrapper(t, rp)
	args := buildBwrapArgv(rp, SessionDirs{Scratch: t.TempDir()}, cwd)
	mounts := parseBwrapMounts(args)
	cd := rp.Git.CommonDir
	grant := seqIndex(args, "--bind", cd, cd)
	if grant < 0 {
		t.Fatalf("expected a writable common-dir bind for %q: %v", cd, args)
	}
	protectedInCommon := 0
	for _, p := range rp.Git.ProtectedPaths {
		if !identifier.PathUnder(p, cd) || p == cd {
			continue
		}
		protectedInCommon++
		m, ok := governingMount(mounts, p)
		if !ok || m.target != p {
			t.Errorf("protected surface %q under the granted common dir must be re-bound in its own right: %v", p, args)
			continue
		}
		if m.at < grant {
			t.Errorf("protection for %q (idx %d) must come after the common-dir bind (idx %d): %v", p, m.at, grant, args)
		}
	}
	if protectedInCommon == 0 {
		t.Fatal("fixture precondition: the common dir must carry protected surfaces")
	}
}

// A submodule costs a command five mounts on Linux (its git dir's place, its
// config, config.worktree, hooks and commondir) and ten parameters on macOS, two
// spellings of each. git reads a gitdir file only in a linked worktree's entry.
func TestSubmoduleCostsAFixedNumberOfMounts(t *testing.T) {
	requireGit(t)
	measure := func(facts HostFacts, submodules int) int {
		cwd := materializeWorkspace(t, MainCheckout)
		for i := range submodules {
			newGitDir(t, filepath.Join(cwd, ".git", "modules", "sub"+strconv.Itoa(i)))
		}
		net := true
		rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, facts, cwd)
		if err != nil {
			t.Fatal(err)
		}
		if rp.Backend == BackendSeatbelt {
			_, params := SeatbeltPolicy(rp, SessionDirs{}, identityCanon)
			return len(params)
		}
		mounts := 0
		for _, arg := range buildBwrapArgv(rp, SessionDirs{}, cwd) {
			if slices.Contains([]string{"--bind", "--ro-bind", "--tmpfs"}, arg) {
				mounts++
			}
		}
		return mounts
	}
	for name, tc := range map[string]struct {
		facts HostFacts
		want  int
	}{
		"bubblewrap": {bwrapFacts(t.TempDir()), 5},
		"Seatbelt":   {seatbeltHost(), 10},
	} {
		if got := measure(tc.facts, 4) - measure(tc.facts, 1); got != 3*tc.want {
			t.Errorf("%s: three more submodules cost %d, want %d", name, got, 3*tc.want)
		}
	}
}
