package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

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
	gittest.Run(t, main, "init", "-q")
	gittest.Run(t, main, "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(filepath.Dir(main), "linked-wt")
	gittest.Run(t, main, "worktree", "add", "-q", wt)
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
	base := clean(t.TempDir())
	upstream := filepath.Join(base, "upstream")
	super := filepath.Join(base, "super")
	gittest.Run(t, base, "init", "-q", "upstream")
	gittest.Run(t, upstream, "commit", "-q", "--allow-empty", "-m", "init")
	gittest.Run(t, base, "init", "-q", "super")
	gittest.Run(t, super, "commit", "-q", "--allow-empty", "-m", "init")
	gittest.Run(t, super, "-c", "protocol.file.allow=always", "submodule", "add", "-q", upstream, "sub")

	subWT := clean(filepath.Join(super, "sub"))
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
	base := clean(t.TempDir())
	upstream := filepath.Join(base, "upstream")
	super := filepath.Join(base, "super")
	gittest.Run(t, base, "init", "-q", "upstream")
	gittest.Run(t, upstream, "commit", "-q", "--allow-empty", "-m", "init")
	gittest.Run(t, base, "init", "-q", "super")
	gittest.Run(t, super, "commit", "-q", "--allow-empty", "-m", "init")
	// A submodule at a subdirectory path → git dir ".git/modules/libs/foo".
	gittest.Run(t, super, "-c", "protocol.file.allow=always", "submodule", "add", "-q", upstream, "libs/foo")

	subWT := clean(filepath.Join(super, "libs", "foo"))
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
	base := clean(t.TempDir())
	upstream := filepath.Join(base, "upstream")
	super := clean(filepath.Join(base, "super"))
	gittest.Run(t, base, "init", "-q", "upstream")
	gittest.Run(t, upstream, "commit", "-q", "--allow-empty", "-m", "init")
	gittest.Run(t, base, "init", "-q", "super")
	gittest.Run(t, super, "commit", "-q", "--allow-empty", "-m", "init")
	gittest.Run(t, super, "-c", "protocol.file.allow=always", "submodule", "add", "-q", upstream, "sub")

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
	gittest.Run(t, main, "init", "-q")
	gittest.Run(t, main, "commit", "-q", "--allow-empty", "-m", "init")
	wt := main + "-wt"
	gittest.Run(t, main, "worktree", "add", "-q", wt)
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
			// The per-worktree GitDir is granted WHOLE-writable (a commit writes
			// lockfiles + COMMIT_EDITMSG directly in it), mirroring ControlPolicy's
			// writable-registry grant; its config.worktree/config/hooks stay protected
			// and are enforced by the file-tool underProtected check + the backend's
			// read-only re-bind ON TOP, not by set-disjointness. So a protected surface
			// nested under the GitDir grant is expected and safe.
			if l.Kind == LinkedWorktree && w == l.GitDir && isUnder(prot, w) {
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
