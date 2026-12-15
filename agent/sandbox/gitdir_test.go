package sandbox

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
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

// A deinitialized submodule's object stores are not module search space, but
// its worktrees and modules dirs can still hold nested submodule paths.
func TestModuleConfigProtectionsSkipsDeinitializedObjectStores(t *testing.T) {
	root := clean(t.TempDir())
	moduleGit := filepath.Join(root, "modules", "outer")
	for _, sub := range []string{"objects/pack", "refs/heads", "logs", "worktrees/inner", "modules/nested"} {
		if err := os.MkdirAll(filepath.Join(moduleGit, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{moduleGit, filepath.Join(moduleGit, "worktrees", "inner"), filepath.Join(moduleGit, "modules", "nested")} {
		if err := os.WriteFile(filepath.Join(dir, "config"), []byte("[core]\n\trepositoryformatversion = 0\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{
		filepath.Join(moduleGit, "objects", "pack", "sentinel"),
		filepath.Join(moduleGit, "refs", "heads", "sentinel"),
		filepath.Join(moduleGit, "logs", "sentinel"),
	} {
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	oldWalk := gitWalkDir
	var walked []string
	gitWalkDir = func(root string, fn fs.WalkDirFunc) error {
		return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			walked = append(walked, path)
			return fn(path, d, err)
		})
	}
	defer func() { gitWalkDir = oldWalk }()

	got := moduleConfigProtections(root)
	mustContain(t, got, filepath.Join(moduleGit, "modules", "nested", "config"), "nested module config")
	mustContain(t, got, filepath.Join(moduleGit, "worktrees", "inner", "config"), "nested worktrees path config")
	for _, skip := range []string{"objects", "refs", "logs"} {
		prefix := filepath.Join(moduleGit, skip) + string(filepath.Separator)
		for _, p := range walked {
			if strings.HasPrefix(p, prefix) {
				t.Errorf("walked %q under %s; deinitialized object store must be pruned", p, skip)
			}
		}
	}
}

// A config larger than the bounded read cap still contributes its includes;
// include scanning streams from the validated descriptor.
func TestClassifyLargeConfigStillFollowsIncludes(t *testing.T) {
	t.Parallel()
	root := clean(t.TempDir())
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	included := filepath.Join(root, ".git", "included.cfg")
	if err := os.WriteFile(included, []byte("[core]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var config strings.Builder
	for config.Len() <= gitMetadataMaxBytes {
		config.WriteString("# padding padding padding padding padding\n")
	}
	config.WriteString("[include]\n\tpath = included.cfg\n")
	if err := os.WriteFile(filepath.Join(root, ".git", "config"), []byte(config.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := ClassifyWorkspace(root, nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace: %v", err)
	}
	mustContain(t, got.ProtectedPaths, included, "ProtectedPaths (include in large config)")
}

// TestClassifyMainCheckoutProtectsContentNamedSubmodule is the
// F-8699387093 regression: a submodule registered at a path whose first
// component is objects, refs, logs, or worktrees has its git dir under
// .git/modules/<name>/..., and the modules walk must not prune those names as
// if they were object-store subtrees.
func TestClassifyMainCheckoutProtectsContentNamedSubmodule(t *testing.T) {
	t.Parallel()
	requireGit(t)
	for _, tc := range []struct {
		name   string
		path   string
		marker string
	}{
		{name: "objects", path: "objects/foo", marker: "config"},
		{name: "refs", path: "refs/foo", marker: "config"},
		{name: "logs", path: "logs/foo", marker: "config"},
		{name: "worktrees", path: "worktrees/foo", marker: "config"},
		// A planted config inside a path-component dir must not turn its
		// child content-named dir into a prune candidate.
		{name: "nested content names", path: "objects/refs/foo", marker: "objects/config"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base := clean(t.TempDir())
			upstream := filepath.Join(base, "upstream")
			super := filepath.Join(base, "super")
			gittest.Run(t, base, "init", "-q", "upstream")
			gittest.Run(t, upstream, "commit", "-q", "--allow-empty", "-m", "init")
			gittest.Run(t, base, "init", "-q", "super")
			gittest.Run(t, super, "commit", "-q", "--allow-empty", "-m", "init")
			gittest.Run(t, super, "-c", "protocol.file.allow=always", "submodule", "add", "-q", upstream, tc.path)
			super = clean(super)
			// A config file planted outside the protected registry must not
			// make the walk prune the real submodule path.
			marker := filepath.Join(super, ".git", "modules", tc.marker)
			if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(marker, []byte("[core]\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			got, err := ClassifyWorkspace(super, nil)
			if err != nil {
				t.Fatalf("ClassifyWorkspace: %v", err)
			}
			if got.Kind != MainCheckout {
				t.Fatalf("Kind = %v, want MainCheckout", got.Kind)
			}
			moduleGitDir := filepath.Join(super, ".git", "modules", tc.path)
			mustContain(t, got.ProtectedPaths, filepath.Join(moduleGitDir, "config"), "ProtectedPaths (submodule config)")
			mustContain(t, got.ProtectedPaths, filepath.Join(moduleGitDir, "hooks"), "ProtectedPaths (submodule hooks)")
			assertNoWritableProtected(t, got)
		})
	}
}

// An initialized submodule can keep core.worktree in config.worktree when
// extensions.worktreeConfig is enabled. Pointer discovery must honor that
// Git-supported location and Git's precedence when config also sets it.
func TestClassifySubmoduleWorktreeConfigPointer(t *testing.T) {
	t.Parallel()
	requireGit(t)
	for _, tc := range []struct {
		name    string
		primary string
	}{
		{name: "config.worktree only"},
		{name: "config.worktree overrides config", primary: "../../../decoy"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base := clean(t.TempDir())
			upstream := filepath.Join(base, "upstream")
			super := filepath.Join(base, "super")
			gittest.Run(t, base, "init", "-q", "upstream")
			gittest.Run(t, upstream, "commit", "-q", "--allow-empty", "-m", "init")
			gittest.Run(t, base, "init", "-q", "super")
			gittest.Run(t, super, "commit", "-q", "--allow-empty", "-m", "init")
			gittest.Run(t, super, "-c", "protocol.file.allow=always", "submodule", "add", "-q", upstream, "sub")
			moduleDir := filepath.Join(super, ".git", "modules", "sub")
			gittest.Run(t, super, "config", "-f", filepath.Join(moduleDir, "config"), "extensions.worktreeConfig", "true")
			if tc.primary == "" {
				gittest.Run(t, super, "config", "-f", filepath.Join(moduleDir, "config"), "--unset", "core.worktree")
			} else {
				gittest.Run(t, super, "config", "-f", filepath.Join(moduleDir, "config"), "core.worktree", tc.primary)
			}
			gittest.Run(t, super, "config", "-f", filepath.Join(moduleDir, "config.worktree"), "core.worktree", "../../../sub")
			subWT := clean(filepath.Join(super, "sub"))
			// Git's own selection is the oracle: config.worktree must win.
			if root := gittest.Run(t, subWT, "rev-parse", "--show-toplevel"); root != subWT {
				t.Fatalf("git worktree = %q, want %q", root, subWT)
			}
			var decoyPointer string
			if tc.primary != "" {
				decoy := clean(filepath.Join(moduleDir, tc.primary))
				if err := os.MkdirAll(decoy, 0o755); err != nil {
					t.Fatal(err)
				}
				decoyPointer = filepath.Join(decoy, ".git")
				if err := os.WriteFile(decoyPointer, []byte("gitdir: "+moduleDir+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			super = clean(super)

			got, err := ClassifyWorkspace(super, nil)
			if err != nil {
				t.Fatalf("ClassifyWorkspace: %v", err)
			}
			mustContain(t, got.ProtectedPaths, filepath.Join(subWT, ".git"), "ProtectedPaths (config.worktree submodule pointer)")
			if decoyPointer != "" && slices.Contains(got.ProtectedPaths, decoyPointer) {
				t.Errorf("lower-priority config core.worktree won: %q", decoyPointer)
			}
			assertNoWritableProtected(t, got)
		})
	}
}

// A config file that is a symlink is read at its target, but relative includes
// resolve from the logical file's directory, matching how git names the file.
func TestClassifySymlinkedConfigUsesLogicalIncludeDir(t *testing.T) {
	t.Parallel()
	requireGit(t)
	base := clean(t.TempDir())
	root := filepath.Join(base, "repo")
	gittest.Run(t, base, "init", "-q", "repo")
	external := filepath.Join(base, "external")
	if err := os.MkdirAll(external, 0o755); err != nil {
		t.Fatal(err)
	}
	realConfig := filepath.Join(external, "config")
	if err := os.WriteFile(realConfig, []byte("[include]\n\tpath = included.cfg\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, ".git", "config")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realConfig, filepath.Join(root, ".git", "config")); err != nil {
		t.Fatal(err)
	}
	logicalInclude := filepath.Join(root, ".git", "included.cfg")
	if err := os.WriteFile(logicalInclude, []byte("[core]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root = clean(root)

	got, err := ClassifyWorkspace(root, nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace: %v", err)
	}
	mustContain(t, got.ProtectedPaths, logicalInclude, "ProtectedPaths (include beside logical config)")
}

// Git uses the last core.worktree value in each file, and config.worktree takes
// precedence over config when extensions.worktreeConfig is enabled.
func TestClassifySubmoduleWorktreeLastValueWins(t *testing.T) {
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
	moduleDir := filepath.Join(super, ".git", "modules", "sub")
	for _, name := range []string{"decoy-a", "decoy-b", "decoy-c"} {
		decoy := filepath.Join(super, name)
		if err := os.MkdirAll(decoy, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(decoy, ".git"), []byte("gitdir: "+moduleDir+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Run(t, super, "config", "-f", filepath.Join(moduleDir, "config"), "core.worktree", "../../../decoy-a")
	gittest.Run(t, super, "config", "-f", filepath.Join(moduleDir, "config"), "--add", "core.worktree", "../../../decoy-b")
	gittest.Run(t, super, "config", "-f", filepath.Join(moduleDir, "config"), "extensions.worktreeConfig", "true")
	gittest.Run(t, super, "config", "-f", filepath.Join(moduleDir, "config.worktree"), "core.worktree", "../../../decoy-c")
	gittest.Run(t, super, "config", "-f", filepath.Join(moduleDir, "config.worktree"), "--add", "core.worktree", "../../../sub")
	subWT := clean(filepath.Join(super, "sub"))
	if root := gittest.Run(t, subWT, "rev-parse", "--show-toplevel"); root != subWT {
		t.Fatalf("git worktree = %q, want %q", root, subWT)
	}
	super = clean(super)

	got, err := ClassifyWorkspace(super, nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace: %v", err)
	}
	mustContain(t, got.ProtectedPaths, filepath.Join(subWT, ".git"), "ProtectedPaths (last config.worktree value)")
	for _, name := range []string{"decoy-a", "decoy-b", "decoy-c"} {
		if slices.Contains(got.ProtectedPaths, filepath.Join(super, name, ".git")) {
			t.Errorf("earlier core.worktree value won: %q", filepath.Join(super, name, ".git"))
		}
	}
}

// TestClassifyDeinitializedSubmoduleIgnoresLooseConfigRef is a PR #8899 review
// regression: a deinitialized submodule keeps its module git dir, including a
// loose branch named "config". The walk must require a HEAD marker before treating
// a config file as a git dir, or refs/heads/config would be mistaken for one.
func TestClassifyDeinitializedSubmoduleIgnoresLooseConfigRef(t *testing.T) {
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
	gittest.Run(t, super, "submodule", "deinit", "-q", "-f", "sub")
	moduleDir := filepath.Join(super, ".git", "modules", "sub")
	gittest.Run(t, super, "--git-dir="+moduleDir, "branch", "config", "HEAD")
	super = clean(super)

	got, err := ClassifyWorkspace(super, nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace: %v", err)
	}
	loose := filepath.Join(super, ".git", "modules", "sub", "refs", "heads", "commondir")
	if slices.Contains(got.ProtectedPaths, loose) {
		t.Errorf("loose refs/heads/config was treated as a module git dir: %q", loose)
	}
	mustContain(t, got.ProtectedPaths, filepath.Join(super, ".git", "modules", "sub", "config"), "ProtectedPaths (real submodule config)")
}

// A main checkout's .git is inside its writable worktree root, so submodule
// metadata under a linked worktree's own worktrees/<id>/modules is writable too
// and must be protected. The checkout .git pointer stays scoped to the lane
// worktree, which is the active checkout only for that lane's own session.
func TestMainCheckoutProtectsLinkedWorktreeSubmodule(t *testing.T) {
	t.Parallel()
	requireGit(t)
	base := clean(t.TempDir())
	upstream := filepath.Join(base, "upstream")
	main := filepath.Join(base, "main")
	gittest.Run(t, base, "init", "-q", "upstream")
	gittest.Run(t, upstream, "commit", "-q", "--allow-empty", "-m", "init")
	gittest.Run(t, base, "init", "-q", "main")
	gittest.Run(t, main, "commit", "-q", "--allow-empty", "-m", "init")
	lane := filepath.Join(base, "lane")
	gittest.Run(t, main, "worktree", "add", "-q", lane)
	gittest.Run(t, lane, "-c", "protocol.file.allow=always", "submodule", "add", "-q", upstream, "sub")
	main = clean(main)
	lane = clean(lane)
	home := clean(t.TempDir())
	net := true
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite, Network: &net}, bwrapFacts(home), main)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if rp.Git.Kind != MainCheckout {
		t.Fatalf("Kind = %v, want MainCheckout", rp.Git.Kind)
	}
	moduleGitDir := filepath.Join(main, ".git", "worktrees", "lane", "modules", "sub")
	if !isUnderAnyRoot(moduleGitDir, rp.Spawned.WriteRoots) {
		t.Fatalf("fixture: lane module storage is not under the session write roots: %v", rp.Spawned.WriteRoots)
	}
	mustContain(t, rp.Git.ProtectedPaths, filepath.Join(moduleGitDir, "config"), "ProtectedPaths (linked worktree submodule config)")
	mustContain(t, rp.Git.ProtectedPaths, filepath.Join(moduleGitDir, "hooks"), "ProtectedPaths (linked worktree submodule hooks)")
	if slices.Contains(rp.Git.ProtectedPaths, filepath.Join(lane, "sub", ".git")) {
		t.Errorf("main checkout protected a checkout pointer outside its active worktree: %q", filepath.Join(lane, "sub", ".git"))
	}
}

// A submodule initialized in a linked worktree stores its git dir under that
// worktree's own worktrees/<id>/modules. Its config, hooks, and checkout pointer
// must be protected just like a main checkout's submodule.
func TestClassifyLinkedWorktreeProtectsOwnSubmodule(t *testing.T) {
	t.Parallel()
	requireGit(t)
	base := clean(t.TempDir())
	upstream := filepath.Join(base, "upstream")
	main := filepath.Join(base, "main")
	gittest.Run(t, base, "init", "-q", "upstream")
	gittest.Run(t, upstream, "commit", "-q", "--allow-empty", "-m", "init")
	gittest.Run(t, base, "init", "-q", "main")
	gittest.Run(t, main, "commit", "-q", "--allow-empty", "-m", "init")
	lane := filepath.Join(base, "lane")
	gittest.Run(t, main, "worktree", "add", "-q", lane)
	gittest.Run(t, lane, "-c", "protocol.file.allow=always", "submodule", "add", "-q", upstream, "sub")
	lane = clean(lane)
	main = clean(main)

	got, err := ClassifyWorkspace(lane, nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace: %v", err)
	}
	if got.Kind != LinkedWorktree {
		t.Fatalf("Kind = %v, want LinkedWorktree", got.Kind)
	}
	moduleGitDir := filepath.Join(main, ".git", "worktrees", "lane", "modules", "sub")
	mustContain(t, got.ProtectedPaths, filepath.Join(moduleGitDir, "config"), "ProtectedPaths (linked worktree submodule config)")
	mustContain(t, got.ProtectedPaths, filepath.Join(moduleGitDir, "hooks"), "ProtectedPaths (linked worktree submodule hooks)")
	mustContain(t, got.ProtectedPaths, filepath.Join(lane, "sub", ".git"), "ProtectedPaths (linked worktree submodule pointer)")
	assertNoWritableProtected(t, got)
}

// A registration for a name that was never cloned must not make the walk prune a
// real submodule whose name extends that prefix through a content-named
// component.
func TestClassifyRegisteredNamePrefixDoesNotPruneRealSubmodule(t *testing.T) {
	t.Parallel()
	requireGit(t)
	base := clean(t.TempDir())
	upstream := filepath.Join(base, "upstream")
	super := filepath.Join(base, "super")
	gittest.Run(t, base, "init", "-q", "upstream")
	gittest.Run(t, upstream, "commit", "-q", "--allow-empty", "-m", "init")
	gittest.Run(t, base, "init", "-q", "super")
	gittest.Run(t, super, "commit", "-q", "--allow-empty", "-m", "init")
	// Register a name whose git dir is never created, then add a real submodule
	// whose name extends it through a content-named component.
	gittest.Run(t, super, "config", "-f", ".git/config", "submodule.foo.url", upstream)
	gittest.Run(t, super, "-c", "protocol.file.allow=always", "submodule", "add", "-q", "--name", "foo/objects/bar", upstream, "bar")
	super = clean(super)

	got, err := ClassifyWorkspace(super, nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace: %v", err)
	}
	moduleGitDir := filepath.Join(super, ".git", "modules", "foo", "objects", "bar")
	mustContain(t, got.ProtectedPaths, filepath.Join(moduleGitDir, "config"), "ProtectedPaths (real submodule config under registered prefix)")
	mustContain(t, got.ProtectedPaths, filepath.Join(moduleGitDir, "hooks"), "ProtectedPaths (real submodule hooks under registered prefix)")
	mustContain(t, got.ProtectedPaths, filepath.Join(super, "bar", ".git"), "ProtectedPaths (real submodule pointer under registered prefix)")
	assertNoWritableProtected(t, got)
}

// TestClassifyMainCheckoutProtectsSubmoduleGitPointer is the X-9a0e8b5ee9
// regression: each submodule's in-worktree .git pointer file redirects git to
// its real git dir, so it must be write-protected exactly like the classified
// workspace's own .git pointer.
func TestClassifyMainCheckoutProtectsSubmoduleGitPointer(t *testing.T) {
	t.Parallel()
	requireGit(t)
	base := clean(t.TempDir())
	upstream := filepath.Join(base, "upstream")
	super := filepath.Join(base, "super")
	gittest.Run(t, base, "init", "-q", "upstream")
	gittest.Run(t, upstream, "commit", "-q", "--allow-empty", "-m", "init")
	gittest.Run(t, base, "init", "-q", "super")
	gittest.Run(t, super, "commit", "-q", "--allow-empty", "-m", "init")
	gittest.Run(t, super, "-c", "protocol.file.allow=always", "submodule", "add", "-q", upstream, "libs/foo")
	// A submodule whose registered name differs from its path: the protected
	// module config's core.worktree is the authority for the pointer location.
	gittest.Run(t, super, "-c", "protocol.file.allow=always", "submodule", "add", "-q", "--name", "custom-name", upstream, "libs/bar")
	super = clean(super)

	got, err := ClassifyWorkspace(super, nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace: %v", err)
	}
	if got.Kind != MainCheckout {
		t.Fatalf("Kind = %v, want MainCheckout", got.Kind)
	}
	mustContain(t, got.ProtectedPaths, filepath.Join(super, "libs", "foo", ".git"), "ProtectedPaths (submodule .git pointer)")
	mustContain(t, got.ProtectedPaths, filepath.Join(super, "libs", "bar", ".git"), "ProtectedPaths (renamed submodule .git pointer)")
	assertNoWritableProtected(t, got)
}

// TestClassifyMainCheckoutProtectsLinkedWorktreeRedirects is the X-4387ce51db
// regression: a MAIN checkout that owns a linked worktree must protect that
// worktree's commondir and gitdir redirect files, not only its config surfaces.
// Repointing commondir makes git read an attacker-planted common config.
func TestClassifyMainCheckoutProtectsLinkedWorktreeRedirects(t *testing.T) {
	t.Parallel()
	requireGit(t)
	main := clean(t.TempDir())
	gittest.Run(t, main, "init", "-q")
	gittest.Run(t, main, "commit", "-q", "--allow-empty", "-m", "init")
	wt := main + "-wt"
	gittest.Run(t, main, "worktree", "add", "-q", wt)

	got, err := ClassifyWorkspace(main, nil)
	if err != nil {
		t.Fatalf("ClassifyWorkspace(main): %v", err)
	}
	if got.Kind != MainCheckout {
		t.Fatalf("Kind = %v, want MainCheckout", got.Kind)
	}
	wtDir := filepath.Join(main, ".git", "worktrees", filepath.Base(wt))
	for _, leaf := range []string{"config", "config.worktree", "hooks", "commondir", "gitdir"} {
		mustContain(t, got.ProtectedPaths, filepath.Join(wtDir, leaf), "ProtectedPaths (linked worktree "+leaf+")")
	}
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
