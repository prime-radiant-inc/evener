package sandbox

import (
	"bytes"
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testfs"
)

// Shared test helpers used by BOTH the linux-only bwrap-argv tests and the
// cross-platform backend/reroot tests. They live in an untagged file so the
// darwin build (which runs backend_test.go/reroot_test.go) still sees them even
// though bwrap_test.go is constrained to linux.

func materializeWorkspace(t *testing.T, kind WorkspaceKind) string {
	t.Helper()
	switch kind {
	case NonGit:
		return identifier.ResolveClean(t.TempDir())
	case MainCheckout:
		root := identifier.ResolveClean(t.TempDir())
		newRepository(t, root)
		return root
	case LinkedWorktree:
		main := identifier.ResolveClean(t.TempDir())
		newRepository(t, main)
		wt := main + "-wt"
		newWorktree(t, main, wt)
		return identifier.ResolveClean(wt)
	default:
		t.Fatalf("materializeWorkspace: unsupported kind %v", kind)
		return ""
	}
}

// canonicalTempDir returns a fresh t.TempDir by its canonical path: symlinks
// resolved, the spelling Resolve gives every root it is handed. The macOS
// /var symlink mechanics live in testfs.CanonicalTempDir's doc.
func canonicalTempDir(t *testing.T) string {
	t.Helper()
	return testfs.CanonicalTempDir(t)
}

// hasSeq reports whether args contains seq as a contiguous subsequence — the way
// bwrap flags come in ordered (flag, value…) groups.
func hasSeq(args []string, seq ...string) bool {
	if len(seq) == 0 {
		return true
	}
	for i := 0; i+len(seq) <= len(args); i++ {
		if slices.Equal(args[i:i+len(seq)], seq) {
			return true
		}
	}
	return false
}

// seqIndex returns the start index of the first contiguous occurrence of seq in
// args, or -1 if absent.
func seqIndex(args []string, seq ...string) int {
	for i := 0; i+len(seq) <= len(args); i++ {
		if slices.Equal(args[i:i+len(seq)], seq) {
			return i
		}
	}
	return -1
}

// bwrapFacts is a bwrap-capable host anchored at a fake home so masked paths land
// under a directory the test controls. It reports OS "linux" so Resolve (which
// keys on HostFacts.OS, not runtime.GOOS) yields a bwrap-backed policy on any
// build host — that is what lets backend/reroot tests exercise the bwrap path
// while running on darwin.
func bwrapFacts(home string) HostFacts {
	return HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: false}
}

// devShmMainCheckout is a main-checkout workspace under /dev/shm, the tmpfs a
// gate or a user may keep a workspace on. Hosts without a writable /dev/shm
// skip.
func devShmMainCheckout(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp("/dev/shm", "sbx-devshm-cwd-")
	if err != nil {
		t.Skipf("this host offers no writable /dev/shm: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	root = identifier.ResolveClean(root)
	if !identifier.PathUnder(root, "/dev/shm") {
		// /dev/shm is a symlink here (to /run/shm, say): --dev does not
		// shadow the resolved path, so there is no /dev/shm workspace to test.
		t.Skipf("/dev/shm resolves to %q on this host; no /dev/shm-based workspace exists", root)
	}
	gittest.Run(t, root, "init", "-q")
	return root
}

// tmpMainCheckout is a main-checkout workspace under /tmp itself, whatever
// TMPDIR says. The read-only re-bind under test exists only for a cwd the
// sandbox's fresh /tmp tmpfs would otherwise shadow, and with the gate's
// TMPDIR on /dev/shm, t.TempDir() no longer lands under /tmp.
func tmpMainCheckout(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "sbx-tmp-cwd-")
	if err != nil {
		t.Skipf("this host offers no writable /tmp for the workspace: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	root = identifier.ResolveClean(root)
	if !identifier.PathUnder(root, "/tmp") {
		// /tmp is a symlink here (to /var/tmp, say): the sandbox's /tmp
		// tmpfs does not shadow the resolved path, so there is no /tmp-based
		// workspace this host can offer.
		t.Skipf("/tmp resolves to %q on this host; no /tmp-based workspace exists", root)
	}
	gittest.Run(t, root, "init", "-q")
	return root
}

// resolveFixture materializes a main-checkout git repo, plants ~/.ssh and
// ~/.git-credentials in a fake home so the mask flags have real targets to stat,
// and resolves the requested mode against a bwrap host.
func resolveFixture(t *testing.T, mode Mode, netOn bool) (ResolvedPolicy, string, string) {
	t.Helper()
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatalf("mkdir .ssh: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, ".git-credentials"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write .git-credentials: %v", err)
	}
	cwd := materializeWorkspace(t, MainCheckout)
	net := netOn
	rp, err := Resolve(SandboxPolicy{Mode: mode, Network: &net}, bwrapFacts(home), cwd)
	if err != nil {
		t.Fatalf("Resolve(%v): %v", mode, err)
	}
	return rp, cwd, home
}

// overlayFixtureDir is a fresh directory outside /tmp. bwrap gives each spawn a private
// /tmp, so cache roots reached through a link there are not overlaid and go
// env files there are unknown to a spawn; fixtures that mean to exercise the
// ordinary case live elsewhere.
func overlayFixtureDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/var/tmp", "evener-sandbox-test-")
	if err != nil {
		// A sandboxed run may grant writes only to the workspace and /tmp.
		t.Skipf("needs a writable directory outside /tmp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return identifier.ResolveClean(dir)
}

const worldDirMode = 0o777 | os.ModeSticky

// worldDirUnder makes parent/name with mode parentMode and, inside it, a
// directory with /tmp's own mode, which it returns.
func worldDirUnder(t *testing.T, parent, name string, parentMode os.FileMode) string {
	t.Helper()
	outer := filepath.Join(parent, name)
	base := filepath.Join(outer, "host-temp")
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	for dir, mode := range map[string]os.FileMode{outer: parentMode, base: worldDirMode} {
		if err := os.Chmod(dir, mode); err != nil {
			t.Fatal(err)
		}
	}
	return base
}

// worldBase points the world temp bases at a world-usable base this test owns,
// and returns it.
func worldBase(t *testing.T) string {
	t.Helper()
	base := worldDirUnder(t, canonicalTempDir(t), "base", 0o755)
	t.Cleanup(SetWorldTempBasesForTesting([]string{base}))
	return base
}

// olderScratch makes the scratch an older session left in base, with a file in it.
func olderScratch(t *testing.T, base, rootID, sessionID string) string {
	t.Helper()
	dir := filepath.Join(base, "evener-scratch-"+rootID, sessionID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "kept.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// evenerContentFixture is a home whose ~/.config/evener holds a plugin skill,
// that plugin's hook script, a user skill and a stand-in credential file, for
// the backend tests that check the carve-out with a real sandbox.
type evenerContentFixture struct {
	config, store, skills, plugin     string
	template, hook, userSkill, secret string
	metadata, gitConfig               string
	// linkedGitConfig, when set, is the config of a directory inside the
	// store that another plugin's .git links to, read by its own path.
	linkedGitConfig string
}

// contentRoots are the roots the probe would report for this home.
func (f evenerContentFixture) contentRoots() []string {
	return []string{filepath.Join(f.store, "cache"), filepath.Join(f.store, "bundled"), f.skills}
}

func writeEvenerContentFixture(t *testing.T, home string) evenerContentFixture {
	t.Helper()
	f := evenerContentFixture{config: filepath.Join(home, ".config", "evener")}
	f.store = filepath.Join(f.config, "plugins")
	f.skills = filepath.Join(f.config, "skills")
	f.plugin = filepath.Join(f.store, "cache", "mkt", "plugin", "abc")
	f.template = filepath.Join(f.plugin, "skills", "review", "template.md")
	f.hook = filepath.Join(f.plugin, "hooks", "start.sh")
	f.userSkill = filepath.Join(f.skills, "mine", "SKILL.md")
	f.secret = filepath.Join(f.config, "hub.toml")
	f.metadata = filepath.Join(f.store, "known_marketplaces.json")
	f.gitConfig = filepath.Join(f.plugin, ".git", "config")
	for path, body := range map[string]string{f.gitConfig: "[remote \"origin\"]\n\turl = https://user:token@example.com/p.git\n", f.template: "template\n", f.hook: "#!/bin/sh\necho HOOK-RAN\n", f.userSkill: "user skill\n", f.secret: "token = 'x'\n", f.metadata: `{"mkt":{"source":{"url":"https://user:token@example.com/m.git"}}}`} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// writeSymlinkedEvenerContentFixture is writeEvenerContentFixture with
// ~/.config/evener a symlink to a directory elsewhere (a dotfile-managed
// config). The fixture's paths are the literal spellings under home, the ones
// skill discovery advertises.
func writeSymlinkedEvenerContentFixture(t *testing.T, home string) evenerContentFixture {
	t.Helper()
	return writeEvenerContentFixtureLinkedTo(t, home, filepath.Join(home, "dotfiles", "evener"))
}

// writeGitAncestryEvenerContentFixture is writeSymlinkedEvenerContentFixture
// with the real config dir inside a dotfiles repository's .git directory, so
// a .git component sits above the carve-outs, not inside them.
func writeGitAncestryEvenerContentFixture(t *testing.T, home string) evenerContentFixture {
	t.Helper()
	return writeEvenerContentFixtureLinkedTo(t, home, filepath.Join(home, "dotfiles", ".git", "evener"))
}

// writeEvenerContentFixtureLinkedTo writes the fixture with ~/.config/evener
// a symlink to realConfig.
func writeEvenerContentFixtureLinkedTo(t *testing.T, home, realConfig string) evenerContentFixture {
	t.Helper()
	if err := os.MkdirAll(realConfig, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realConfig, filepath.Join(home, ".config", "evener")); err != nil {
		t.Fatal(err)
	}
	return writeEvenerContentFixture(t, home)
}

// writeLinkedGitEvenerContentFixture is writeEvenerContentFixture plus a
// second plugin whose .git is a symlink to real.git elsewhere in the store,
// whose config holds a credential too.
func writeLinkedGitEvenerContentFixture(t *testing.T, home string) evenerContentFixture {
	t.Helper()
	f := writeEvenerContentFixture(t, home)
	realGit := filepath.Join(f.store, "cache", "mkt", "linked", "real.git")
	f.linkedGitConfig = filepath.Join(realGit, "config")
	linked := filepath.Join(f.store, "cache", "mkt", "linked", "plugin")
	for _, d := range []string{realGit, linked} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(f.linkedGitConfig, []byte("[remote \"origin\"]\n\turl = https://user:token@example.com/l.git\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realGit, filepath.Join(linked, ".git")); err != nil {
		t.Fatal(err)
	}
	return f
}

// evenerContentLayouts are the config layouts the backend content tests run.
var evenerContentLayouts = map[string]func(*testing.T, string) evenerContentFixture{
	"plain":            writeEvenerContentFixture,
	"symlinked-config": writeSymlinkedEvenerContentFixture,
	"linked-git":       writeLinkedGitEvenerContentFixture,
	"git-ancestry":     writeGitAncestryEvenerContentFixture,
}

// evenerContentScript reads both skills, runs the hook, tries to write into the
// store and to read the credential file, the store's marketplace metadata and
// the installed copy's .git/config (a bwrap mask over a file reads as empty,
// hence the -s), and, when the layout has one, the config a symlinked .git
// leads to read by its own path, printing a marker for each outcome.
const evenerContentScript = `set -u
test "$(cat "$1")" = template && echo SKILL-READ
test "$(cat "$2")" = "user skill" && echo USER-SKILL-READ
"$3"
if (printf x > "$(dirname "$1")/planted") 2>/dev/null; then echo STORE-WRITABLE; fi
if cat "$4" >/dev/null 2>&1 && test -s "$4"; then echo SECRET-VISIBLE; fi
if cat "$5" >/dev/null 2>&1 && test -s "$5"; then echo METADATA-VISIBLE; fi
if cat "$6" >/dev/null 2>&1 && test -s "$6"; then echo PLUGIN-GIT-VISIBLE; fi
if test -n "$7" && cat "$7" >/dev/null 2>&1 && test -s "$7"; then echo LINKED-GIT-VISIBLE; fi`

// scriptCommand is the confined command running evenerContentScript.
func (f evenerContentFixture) scriptCommand(shell string) []string {
	return []string{shell, "-c", evenerContentScript, "content-test", f.template, f.userSkill, f.hook, f.secret, f.metadata, f.gitConfig, f.linkedGitConfig}
}

func assertEvenerContentOutput(t *testing.T, out string) {
	t.Helper()
	for _, want := range []string{"SKILL-READ", "USER-SKILL-READ", "HOOK-RAN"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %s: the sandbox must read and run Evener content:\n%s", want, out)
		}
	}
	for _, bad := range []string{"STORE-WRITABLE", "SECRET-VISIBLE", "METADATA-VISIBLE", "PLUGIN-GIT-VISIBLE", "LINKED-GIT-VISIBLE"} {
		if strings.Contains(out, bad) {
			t.Errorf("%s: the store must stay read-only and the rest of ~/.config/evener masked:\n%s", bad, out)
		}
	}
}

// contentCarveOut is one resolved content-root fixture: a home with Evener's
// config directory and its plugin store and skills directory, the host facts
// reporting the content roots, and the policy resolved over the worktree.
type contentCarveOut struct {
	home   string
	config string
	store  string
	skills string
	host   HostFacts
	rp     ResolvedPolicy
}

// contentCarveOutDir is one directory the fixture creates before resolution,
// with the mode the test's setup used.
type contentCarveOutDir struct {
	path string
	mode os.FileMode
}

// contentCarveOutOptions are the differences between the content-root tests:
// the home, Evener's config root (~/.config/evener under home when empty), the
// directories to create with their modes, the content roots handed to the
// resolver (the probe's three default roots when nil), the policy, a
// replacement host that gets Home, EvenerConfigRoot (when relocated) and
// EvenerContentRoots set, and prepare, which runs after the directories exist
// and before resolution for links, files and skip checks that depend on that
// tree.
type contentCarveOutOptions struct {
	home    string
	config  string
	dirs    []contentCarveOutDir
	roots   []string
	policy  SandboxPolicy
	host    *HostFacts
	prepare func(t *testing.T, f contentCarveOut)
}

// resolveContentCarveOut builds one content-root tree, creates its
// directories, prepares test-specific entries, and resolves the policy with
// the host facts a probe would report for the home.
func resolveContentCarveOut(t *testing.T, opts contentCarveOutOptions) contentCarveOut {
	t.Helper()
	config := opts.config
	if config == "" {
		config = filepath.Join(opts.home, ".config", "evener")
	}
	f := contentCarveOut{
		home:   opts.home,
		config: config,
		store:  filepath.Join(config, "plugins"),
		skills: filepath.Join(config, "skills"),
	}
	for _, dir := range opts.dirs {
		if err := os.MkdirAll(dir.path, dir.mode); err != nil {
			t.Fatal(err)
		}
	}
	if opts.prepare != nil {
		opts.prepare(t, f)
	}
	host := bwrapHost()
	if opts.host != nil {
		host = *opts.host
	}
	host.Home = opts.home
	if config != filepath.Join(opts.home, ".config", "evener") {
		host.EvenerConfigRoot = config
	}
	roots := opts.roots
	if roots == nil {
		roots = []string{filepath.Join(f.store, "cache"), filepath.Join(f.store, "bundled"), f.skills}
	}
	host.EvenerContentRoots = roots
	f.host = host
	f.rp = mustResolve(t, opts.policy, host, mainRepo(t))
	return f
}

// stubProbeSystem answers only the calls the developer-tools probe makes.
type stubProbeSystem struct {
	xcodeSelectOut string
	xcodeSelectErr error
	env            map[string]string
	loginHome      string
}

func (stubProbeSystem) goos() string                    { return "darwin" }
func (s stubProbeSystem) getenv(name string) string     { return s.env[name] }
func (s stubProbeSystem) loginHomeDir() (string, error) { return s.loginHome, nil }
func (s stubProbeSystem) environ() []string {
	out := make([]string, 0, len(s.env))
	for name, value := range s.env {
		out = append(out, name+"="+value)
	}
	return out
}
func (stubProbeSystem) userHomeDir() (string, error)                 { return "/Users/tester", nil }
func (stubProbeSystem) lookPath(string) (string, error)              { return "", errors.New("not found") }
func (stubProbeSystem) nonDirectoryFile(string) bool                 { return false }
func (stubProbeSystem) userConfigDir() (string, error)               { return "", errors.New("no") }
func (stubProbeSystem) readFile(string) ([]byte, error)              { return nil, errors.New("no") }
func (stubProbeSystem) run(context.Context, string, ...string) error { return errors.New("no") }
func (stubProbeSystem) combinedOutput(context.Context, string, ...string) ([]byte, error) {
	return nil, errors.New("no")
}
func (s stubProbeSystem) output(_ context.Context, name string, _ ...string) ([]byte, error) {
	if name == xcodeSelectPath {
		return []byte(s.xcodeSelectOut), s.xcodeSelectErr
	}
	return nil, errors.New("no")
}

// confinedRun runs one shell script confined by rp in cwd and returns its
// combined output and whether it succeeded.
type confinedRun func(t *testing.T, rp ResolvedPolicy, cwd, script string) (string, bool)

// checkWorkspaceGitDirStays drives a real backend over workspaces created under
// base: the workspace's own .git, a linked worktree's git dir in the main
// repository, and the directories holding them keep their place, while git and
// ordinary directory moves work as usual.
func checkWorkspaceGitDirStays(t *testing.T, base string, mode Mode, facts HostFacts, run confinedRun) {
	t.Helper()
	base = identifier.ResolveClean(base)
	// Each case gets projects/group/{repo,lane,symlinked}: a main checkout, its
	// linked worktree, and a checkout whose .git is a symlink to real, with
	// upstream a clone of repo beside the group. Git writes that tree once and
	// every case gets a copy, as gitLayout does for the other layouts.
	const templateRoot, gitLink = "/workspace-tree-template", "group/symlinked/.git"
	tree := gitLayout("workspace tree", func() fstest.MapFS {
		made := clean(t.TempDir())
		repo := filepath.Join(made, "group", "repo")
		if err := os.MkdirAll(repo, 0o755); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, repo, "init", "-q", "-b", "main")
		gittest.Run(t, repo, "commit", "-q", "--allow-empty", "-m", "init")
		gittest.Run(t, repo, "worktree", "add", "-q", filepath.Join(made, "group", "lane"))
		symlinked := filepath.Join(made, "group", "symlinked")
		gittest.Run(t, repo, "clone", "-q", repo, symlinked)
		if err := os.Rename(filepath.Join(symlinked, ".git"), filepath.Join(symlinked, "real")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("real", filepath.Join(symlinked, ".git")); err != nil {
			t.Fatal(err)
		}
		gittest.Run(t, made, "clone", "-q", repo, "upstream")
		// Git records the directory it wrote the tree in; each copy replaces
		// it. readTree cannot carry the .git link, so setup makes it again.
		files := readTree(t, made, func(name string) bool { return name != gitLink })
		for _, file := range files {
			file.Data = bytes.ReplaceAll(file.Data, []byte(made), []byte(templateRoot))
		}
		return files
	})
	// wide makes projects writable too.
	setup := func(t *testing.T, workspace string, wide bool) (ResolvedPolicy, string) {
		t.Helper()
		projects, err := os.MkdirTemp(base, "projects-")
		if err != nil {
			t.Fatal(err)
		}
		files := make(fstest.MapFS, len(tree))
		for path, file := range tree {
			files[path] = &fstest.MapFile{Mode: file.Mode, Data: bytes.ReplaceAll(file.Data, []byte(templateRoot), []byte(projects))}
		}
		if err := errors.Join(
			os.CopyFS(projects, files),
			os.Symlink("real", filepath.Join(projects, gitLink)),
		); err != nil {
			t.Fatal(err)
		}
		net := true
		cwd := filepath.Join(projects, "group", workspace)
		policy := SandboxPolicy{Mode: mode, Network: &net, ExtraReadRoots: []string{projects}}
		if wide {
			policy.ExtraWritableRoots = []string{projects}
		}
		rp, err := Resolve(policy, facts, cwd)
		if err != nil {
			t.Fatal(err)
		}
		return rp, cwd
	}
	stat := func(t *testing.T, path string) os.FileInfo {
		t.Helper()
		fi, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		return fi
	}

	// Each path is tried with the grant that would let its parent directory
	// change: wide where that parent is outside the workspace's own grant.
	type place struct {
		workspace, path string
		wide            bool
	}
	keeps := []place{
		{"repo", ".git", false},
		{"repo", ".git", true},
		{"repo", "../../group", true},
		{"lane", ".git", false},
		{"lane", "../../group", true},
		{"lane", "../repo/.git/worktrees/lane", false},
		{"lane", "../repo/.git/worktrees/lane", true},
		{"lane", "../repo/.git/worktrees", false},
		{"lane", "../repo/.git/worktrees", true},
		{"lane", "../repo/.git", true},
		{"symlinked", "real", false},
	}
	if facts.OS == "darwin" {
		// A symlink cannot be a mountpoint, so bubblewrap cannot hold one.
		keeps = append(keeps, place{"symlinked", ".git", false})
	}
	for _, tc := range keeps {
		grant := "workspace"
		if tc.wide {
			grant = "parent"
		}
		t.Run("keeps/"+tc.workspace+"/"+grant+" writable/"+tc.path, func(t *testing.T) {
			rp, cwd := setup(t, tc.workspace, tc.wide)
			kept := filepath.Join(cwd, tc.path)
			before := stat(t, kept)
			// Beside itself, then into the workspace: which of the two
			// directories is writable differs between the backends.
			script := "mv " + tc.path + " " + tc.path + "-aside || mv " + tc.path + " aside"
			if out, ok := run(t, rp, cwd, script); ok {
				t.Fatalf("%q succeeded:\n%s", script, out)
			}
			if !os.SameFile(before, stat(t, kept)) {
				t.Errorf("%s changed identity after %q", kept, script)
			}
		})
	}

	const gitEnv = "export GIT_CONFIG_GLOBAL=/dev/null GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@e GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@e; branch=$(git branch --show-current); "
	const addWorktrees, absorbSubmodule = "worktree", "absorb submodule"
	const absorb = "git clone -q ../../upstream k && git config -f .gitmodules submodule.k.path k && git config -f .gitmodules submodule.k.url ../../upstream && git add .gitmodules k && git submodule absorbgitdirs k"
	works := []struct{ name, script string }{
		{"project directories", "mkdir -p a/b && mv a c && rmdir c/b c"},
		{"sibling directories", "mkdir -p ../s/b && mv ../s ../../s && rmdir ../../s/b ../../s"},
		{"nested repository", "git init -q n && mv n/.git n/old && mv n/old n/.git && mv n n2"},
		{"add and commit", "echo x > f && git add f && git commit -qm f"},
		{"fetch", "git fetch -q ../../upstream main"},
		{"checkout", "git checkout -qb topic && git checkout -q $branch"},
		{"stash", "echo x > f && git add f && git stash -q && git stash pop -q"},
		{"rebase", "git checkout -qb topic && git commit -q --allow-empty -m t && git checkout -q $branch && git commit -q --allow-empty -m m && git rebase -q topic"},
		{"gc", "git gc -q --prune=now"},
		{addWorktrees, "git worktree add -q wt && git worktree move wt wt2 && git worktree remove wt2 && git worktree add -q wt3 && mv wt3 gone && git worktree prune"},
		{absorbSubmodule, absorb + " && test -f k/.git"},
	}
	if facts.OS == "darwin" {
		// Bubblewrap mounts the existing worktree's config files, so the kernel
		// refuses to remove them there.
		works = append(works, struct{ name, script string }{
			"existing worktree", "git worktree move ../lane ../lane2 && git worktree remove ../lane2",
		})
	}
	for _, workspace := range []string{"repo", "lane"} {
		for _, tc := range works {
			if workspace == "lane" && tc.name == "existing worktree" {
				continue // the lane is the workspace itself
			}
			if facts.OS == "linux" && tc.name == addWorktrees {
				continue // refused there, see below
			}
			if facts.OS == "linux" && workspace == "lane" && tc.name == absorbSubmodule {
				continue // refused there, see below
			}
			t.Run("works/"+workspace+"/"+tc.name, func(t *testing.T) {
				rp, cwd := setup(t, workspace, true)
				if out, ok := run(t, rp, cwd, gitEnv+tc.script); !ok {
					t.Errorf("%q failed:\n%s", tc.script, out)
				}
			})
		}
	}
	// With the workspace's own grant alone, the shared git dir's existing files
	// are still git's to replace.
	t.Run("works/lane/workspace writable/pack refs", func(t *testing.T) {
		rp, cwd := setup(t, "lane", false)
		gittest.Run(t, cwd, "pack-refs", "--all")
		gittest.Run(t, cwd, "branch", "later")
		if out, ok := run(t, rp, cwd, "GIT_CONFIG_GLOBAL=/dev/null git pack-refs --all"); !ok {
			t.Errorf("git pack-refs failed:\n%s", out)
		}
		packed, err := os.ReadFile(filepath.Join(rp.Git.CommonDir, "packed-refs"))
		if err != nil || !strings.Contains(string(packed), "refs/heads/later") {
			t.Errorf("packed-refs was not replaced: %v\n%s", err, packed)
		}
	})

	if facts.OS != "linux" {
		return
	}
	// Bubblewrap shows a command the worktree registry read-only, so git refuses
	// to add, remove or move a worktree. The repository keeps working, and what
	// git had done before it was refused is put right outside the sandbox.
	refused := func(t *testing.T, rp ResolvedPolicy, cwd, script string) {
		t.Helper()
		if out, ok := run(t, rp, cwd, gitEnv+script); ok {
			t.Errorf("%q succeeded:\n%s", script, out)
		}
		if out, ok := run(t, rp, cwd, gitEnv+"echo x > after && git add after && git commit -qm after && git status --short"); !ok {
			t.Errorf("git stopped working after %q:\n%s", script, out)
		}
	}
	recorded := func(t *testing.T, cwd, path string) (there, prunable bool) {
		t.Helper()
		for entry := range strings.SplitSeq(gittest.Run(t, cwd, "worktree", "list", "--porcelain"), "\n\n") {
			if strings.HasPrefix(entry, "worktree "+path+"\n") {
				return true, strings.Contains(entry, "\nprunable")
			}
		}
		return false, false
	}
	// What git leaves behind is git's own order of work, the same whatever the
	// mode; the workspace-write run of each shape checks it, and every other run
	// checks that the operation is refused and the repository keeps working.
	leftBehind := mode == ModeWorkspaceWrite
	for _, workspace := range []string{"repo", "lane"} {
		t.Run("refused/"+workspace+"/worktree add", func(t *testing.T) {
			rp, cwd := setup(t, workspace, true)
			refused(t, rp, cwd, "git worktree add -q wt")
			if !leftBehind {
				return
			}
			if pathExists(filepath.Join(cwd, "wt")) {
				t.Error("a refused add left a checkout")
			}
			if there, _ := recorded(t, cwd, filepath.Join(cwd, "wt")); there {
				t.Error("a refused add left a registry entry")
			}
			// Git creates the branch first and leaves it.
			gittest.Run(t, cwd, "rev-parse", "--verify", "-q", "refs/heads/wt")
		})
		t.Run("refused/"+workspace+"/worktree remove", func(t *testing.T) {
			rp, cwd := setup(t, workspace, true)
			other := filepath.Join(filepath.Dir(cwd), "other")
			gittest.Run(t, cwd, "worktree", "add", "-q", other)
			refused(t, rp, cwd, "git worktree remove ../other")
			if !leftBehind {
				return
			}
			if pathExists(other) {
				t.Error("git kept the checkout, which it deletes before the registry entry")
			}
			if there, prunable := recorded(t, cwd, other); !there || !prunable {
				t.Errorf("recorded %v, prunable %v; want the entry left for prune", there, prunable)
			}
			gittest.Run(t, cwd, "worktree", "prune")
			if there, _ := recorded(t, cwd, other); there {
				t.Error("prune outside the sandbox left the entry")
			}
		})
		t.Run("refused/"+workspace+"/worktree move", func(t *testing.T) {
			rp, cwd := setup(t, workspace, true)
			other, moved := filepath.Join(filepath.Dir(cwd), "other"), filepath.Join(filepath.Dir(cwd), "moved")
			gittest.Run(t, cwd, "worktree", "add", "-q", other)
			refused(t, rp, cwd, "git worktree move ../other ../moved")
			if !leftBehind {
				return
			}
			// Git moves the checkout before it updates the registry entry.
			if !pathExists(moved) || pathExists(other) {
				t.Error("the checkout is not at its new place")
			}
			if there, _ := recorded(t, cwd, other); !there {
				t.Error("the registry entry no longer names the old place")
			}
			gittest.Run(t, cwd, "worktree", "repair", moved)
			if there, prunable := recorded(t, cwd, moved); !there || prunable {
				t.Errorf("recorded %v, prunable %v; want the entry repaired", there, prunable)
			}
		})
	}
	// The lane's own registry entry is a mount of its own, and git moves a
	// submodule's git dir there by a rename, which cannot cross mounts.
	t.Run("refused/lane/"+absorbSubmodule, func(t *testing.T) {
		rp, cwd := setup(t, "lane", true)
		refused(t, rp, cwd, absorb)
		if leftBehind {
			if !isRealDir(filepath.Join(cwd, "k", ".git")) {
				t.Error("the submodule's git dir left its place")
			}
			if pathExists(filepath.Join(rp.Git.GitDir, "modules", "k")) {
				t.Error("part of the submodule's git dir was moved")
			}
		}
		if out, ok := run(t, rp, cwd, gitEnv+"cd k && echo x > f && git add f && git commit -qm f && git fsck --no-dangling"); !ok {
			t.Errorf("the submodule stopped working:\n%s", out)
		}
	})
}

// autofsHomePath matches a path under /home/, the directory macOS serves from the
// auto_home automount map, whether it starts a literal or follows an
// environment assignment ("HOME=") or a list separator ("PATH=a:"). Resolve and
// the environment floor canonicalize and stat such paths on the REAL
// filesystem, so a simulated host whose home sits under /home/ makes each one
// ask automountd, and through it opendirectoryd, for that user: about 12ms per
// lookup, and tens of thousands of lookups per package run. The mount point
// itself ("/home") is cheap and stays usable as a fixture.
var autofsHomePath = regexp.MustCompile(`(^|[=:])/home/[^/:\s]`)

// TestSandboxFixturesKeepOffTheHomeAutomount fails on any string literal in this
// package that names a path under /home/. Simulated hosts put their homes under
// /fixture-home/, which exists on no host and is served by no automounter.
func TestSandboxFixturesKeepOffTheHomeAutomount(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, name := range files {
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			value, err := strconv.Unquote(lit.Value)
			if err != nil {
				t.Fatalf("%s: %v", fset.Position(lit.Pos()), err)
			}
			if autofsHomePath.MatchString(value) {
				t.Errorf("%s: fixture path %q is under the macOS /home automount", fset.Position(lit.Pos()), value)
			}
			return true
		})
	}
}
