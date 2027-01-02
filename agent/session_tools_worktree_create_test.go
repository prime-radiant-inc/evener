package agent

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest/sessiontest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/devtool/shardrun"
)

// These are integration tests for the manage_worktree create arm (spec §3),
// driving create through the session tool surface and the worktreeCreate handler
// directly.
//
// This file also DEFINES the real-git harness (wtRepo, newWorktreeRepo, wtGit,
// worktreeBaseRepo, addManagedWorktreeFixture, …) that the whole worktree test
// family shares, and it is MIXED across the two lane harnesses; see
// docs/developing-evener/testing.md for the rule. A test whose subject is evener's own
// decision-making — argument validation, which refusal rung fires, what evener
// wrote to its own sidecar, the preflight — runs on the scripted git boundary.
// These stay on real git because their subject IS git's observable behavior:
//
//   - TestManagedWorktreeStorageUsesOneProjectIDFromMainAndLinkedCheckout — a
//     real linked checkout's git common directory
//   - TestWorktreeCreate_CreatesWorktreeWithGitPointer — the .git pointer file
//   - TestWorktreeCreate_SwapsEnvIntoWorktree — a real checkout of files
//   - TestWorktreeCreate_AtomicLockWithOwnMarker — `worktree add --lock` really
//     locking the registry entry
//   - TestWorktreeCreate_AddFailureCleansSidecarSameCall — git's own D/F ref-lock
//     failure is what the cleanup reacts to
//   - TestWorktreeCreate_BaseIsActiveWorktreeHead — a real advanced HEAD
//   - TestWorktreeCreate_CreateAwayUnlocksOldWorktree — real lock/unlock effects
//   - TestWorktreeCreate_ExplicitBaseRefs — real resolution of a sha, tag,
//     branch and remote-tracking ref
//   - TestWorktreeCreate_RejectsGitReservedNameHEAD — git's own ref rules

var (
	wtBaseRepoOnce sync.Once
	wtBaseRepoPath string
	wtBaseRepoHead string
	errWtBaseRepo  error

	sharedSessionWorkspace string
	sharedAgentTempRoot    string
	intgMCPServerDir       string
)

func TestMain(m *testing.M) {
	memoryEvalCaptureSources()
	sessiontest.PinGoPaths()

	// When evener dev agent-shards launches this binary as a shard, its
	// -test.run regex arrives through a file (see shardrun). flag.Parse must
	// run first so the command line's (absent) -test.run cannot clobber it.
	flag.Parse()
	if err := shardrun.ConfigureRunFile(); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "agent TestMain: %v\n", err)
		os.Exit(2)
	}

	// The worktree tests reach git through `sh -c "git …"`, so PATH order decides
	// which git binary every call pays for. See prependFastGitToPath: no-op off
	// macOS and whenever the fast path cannot be resolved safely.
	fastGitDirForTest = prependFastGitToPath()

	process := sessiontest.IsolateHome()
	// Pin the config home every test inherits, so a session whose launch
	// snapshot forks `go env` in a config home a test moved itself is refused at
	// the fork (config_home_fork_guard.go).
	pinTestSnapshotConfigHome()
	process.IsolateTools()
	memoryEvalToolchainRoot, errMemoryEvalToolchain = memoryEvalCaptureToolchain()
	sharedWorkspace, err := os.MkdirTemp("", "evener-agent-workspace-*")
	if err == nil {
		_ = os.Chmod(sharedWorkspace, 0o555)
		sharedSessionWorkspace = sharedWorkspace
	}
	sharedTempRoot, err := os.MkdirTemp("", "evener-agent-fixtures-*")
	if err == nil {
		sharedAgentTempRoot = sharedTempRoot
	}
	process.IsolateCredentials()
	pinSharedHostProbeEnvironment()

	code := sessiontest.Run(m)

	if wtBaseRepoPath != "" {
		_ = os.RemoveAll(wtBaseRepoPath)
	}
	process.RemoveHomeAndGitConfig()
	if sharedWorkspace != "" {
		_ = os.Chmod(sharedWorkspace, 0o755)
		_ = os.RemoveAll(sharedWorkspace)
	}
	if sharedAgentTempRoot != "" {
		_ = os.RemoveAll(sharedAgentTempRoot)
	}
	if intgMCPServerDir != "" {
		_ = os.RemoveAll(intgMCPServerDir)
	}
	process.Exit(code)
}

func packageFixtureTempDir(t *testing.T, pattern string) string {
	t.Helper()
	if sharedAgentTempRoot == "" {
		return t.TempDir()
	}
	dir, err := os.MkdirTemp(sharedAgentTempRoot, pattern)
	if err != nil {
		t.Fatalf("MkdirTemp %s: %v", pattern, err)
	}
	return dir
}

// wtRepo is a real git repo plus a session rooted at it, with the managed
// worktree root pointed at an isolated temp state dir so tests never touch the
// user's real state home.
type wtRepo struct {
	s        *Session
	mainRoot string // canonical (symlink-resolved) repo root
	stateDir string // s.stateDir; worktrees land under <stateDir>/worktrees
	head     string // SHA of the initial commit
}

// runWorktreeGit runs a git command in dir under the process environment,
// which TestMain's gittest.IsolateProcess has already isolated.
func runWorktreeGit(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func wtGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := runWorktreeGit(dir, args...)
	if err != nil {
		t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return out
}

func worktreeBaseRepo(t *testing.T) (string, string) {
	t.Helper()
	wtBaseRepoOnce.Do(func() {
		wtBaseRepoPath, wtBaseRepoHead, errWtBaseRepo = buildWorktreeBaseRepo(runWorktreeGit)
	})
	if errWtBaseRepo != nil {
		t.Fatalf("worktree base repo: %v", errWtBaseRepo)
	}
	return wtBaseRepoPath, wtBaseRepoHead
}

// buildWorktreeBaseRepo builds the repo worktreeBaseRepo caches for the whole
// package run, so it lives in the package's fixture root, not the current
// TMPDIR: a test that points TMPDIR at its own t.TempDir would otherwise leave
// the cache naming a directory its cleanup removed.
func buildWorktreeBaseRepo(run gittest.Runner) (path, head string, err error) {
	dir, err := os.MkdirTemp(sharedAgentTempRoot, "evener-worktree-base-*")
	if err != nil {
		return "", "", err
	}
	if _, err := run(dir, "init", "-b", "main"); err != nil {
		return dir, "", fmt.Errorf("git init: %w", err)
	}
	if _, err := run(dir, "config", "user.email", "test@example.com"); err != nil {
		return dir, "", fmt.Errorf("git config user.email: %w", err)
	}
	if _, err := run(dir, "config", "user.name", "Test"); err != nil {
		return dir, "", fmt.Errorf("git config user.name: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte("main-checkout\n"), 0o644); err != nil {
		return dir, "", fmt.Errorf("write README: %w", err)
	}
	if _, err := run(dir, "add", "README"); err != nil {
		return dir, "", fmt.Errorf("git add README: %w", err)
	}
	if _, err := run(dir, "-c", "maintenance.auto=false", "commit", "-m", "initial"); err != nil {
		return dir, "", fmt.Errorf("git commit: %w", err)
	}
	head, err = run(dir, "rev-parse", "HEAD")
	if err != nil {
		return dir, "", fmt.Errorf("git rev-parse HEAD: %w", err)
	}
	return dir, strings.TrimSpace(head), nil
}

func copyWorktreeBaseRepo(t *testing.T, dst string) {
	t.Helper()
	base, _ := worktreeBaseRepo(t)
	copyWorktreeBaseRepoFrom(t, base, dst)
}

// TestWorktreeBaseRepoLivesOutsideItsFirstUsersTempDir pins the CI trip from
// the round-30 run: the base repo is a package fixture that must outlive the
// test that first builds it, so it must be placed under the temp root the
// process started with — never under an isolated test's own t.TempDir, which
// Go removes when that test ends, taking the fixture and every later
// consumer's copy with it. The red reproduces when this test is the first
// user (the -run isolation mirrors the CI ordering that made the
// TMPDIR-isolated retirement test the builder); in a full-suite run an
// earlier user may already have built it, and the assertion holds either way.
func TestWorktreeBaseRepoLivesOutsideItsFirstUsersTempDir(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	base, _ := worktreeBaseRepo(t)
	if strings.HasPrefix(filepath.Clean(base), filepath.Clean(os.TempDir())+string(os.PathSeparator)) {
		t.Fatalf("the worktree base repo %q was built inside the isolated TMPDIR %q: the package fixture dies with this test's cleanup", base, os.TempDir())
	}
}

func copyWorktreeBaseRepoFrom(t *testing.T, base, dst string) {
	t.Helper()
	for _, rel := range []string{
		"README",
		filepath.Join(".git", "HEAD"),
		filepath.Join(".git", "config"),
		filepath.Join(".git", "index"),
		filepath.Join(".git", "refs", "heads", "main"),
	} {
		copyWorktreeFixtureRelFile(t, base, dst, rel)
	}
	objectsDir := filepath.Join(base, ".git", "objects")
	if err := filepath.WalkDir(objectsDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(base, path)
		if err != nil {
			return err
		}
		return linkWorktreeFixtureRelFileNoTest(base, dst, rel)
	}); err != nil {
		t.Fatalf("copy worktree base repo objects: %v", err)
	}
}

func TestWorktreeFixturePublishesAfterSeedMaintenance(t *testing.T) {
	t.Parallel()
	probe := gittest.NewMaintenanceProbe()
	base, _, err := buildWorktreeBaseRepo(probe.Run(runWorktreeGit))
	if base != "" {
		t.Cleanup(func() {
			if removeErr := os.RemoveAll(base); removeErr != nil {
				t.Errorf("remove fixture: %v", removeErr)
			}
		})
	}
	if err != nil {
		t.Fatalf("build worktree base repo: %v", err)
	}

	destination := filepath.Join(t.TempDir(), "repo")
	copyWorktreeBaseRepoFrom(t, base, destination)
	probe.Published()

	select {
	case <-probe.Ready:
		<-probe.Exited
	default:
	}
	if probe.MutatorErr != nil {
		t.Fatalf("maintenance mutator: %v", probe.MutatorErr)
	}
	if probe.PublishedWhileActive {
		t.Fatal("fixture publication overlapped the post-commit maintenance mutator")
	}
}

func copyWorktreeFixtureRelFile(t *testing.T, srcRoot, dstRoot, rel string) {
	t.Helper()
	if err := copyWorktreeFixtureRelFileNoTest(srcRoot, dstRoot, rel); err != nil {
		t.Fatalf("copy worktree base repo %s: %v", rel, err)
	}
}

func copyWorktreeFixtureRelFileNoTest(srcRoot, dstRoot, rel string) error {
	src := filepath.Join(srcRoot, rel)
	dst := filepath.Join(dstRoot, rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	return copyWorktreeFixtureFile(src, dst, info.Mode().Perm())
}

func linkWorktreeFixtureRelFileNoTest(srcRoot, dstRoot, rel string) error {
	src := filepath.Join(srcRoot, rel)
	dst := filepath.Join(dstRoot, rel)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := os.Link(src, dst); err == nil {
		return nil
	}
	return copyWorktreeFixtureRelFileNoTest(srcRoot, dstRoot, rel)
}

func copyWorktreeFixtureFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func worktreeTestSessionConfig() SessionConfig {
	return SessionConfig{
		MaxSubagentDepth: 1,
		testOnly: testConfig{
			skipGitSnapshot:             true,
			minimalSystemPrompt:         true,
			minimalWorktreeToolRegistry: true,
			noSyncJobStore:              true,
		},
	}
}

// newWorktreeRepo builds a real one-commit git repo and a session rooted at it.
func newWorktreeRepo(t *testing.T) *wtRepo {
	t.Helper()
	return newWorktreeRepoWithConfig(t, worktreeTestSessionConfig())
}

func newWorktreeRepoWithConfig(t *testing.T, cfg SessionConfig, opts ...sessionOpt) *wtRepo {
	t.Helper()
	root := packageFixtureTempDir(t, "worktree-repo-*")
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	copyWorktreeBaseRepo(t, root)
	_, head := worktreeBaseRepo(t)

	s := newSession(t, append([]sessionOpt{withDir(root), withConfig(cfg)}, opts...)...)
	stateDir, err := filepath.EvalSymlinks(packageFixtureTempDir(t, "worktree-state-*"))
	if err != nil {
		t.Fatalf("EvalSymlinks state: %v", err)
	}
	s.stateDir = stateDir
	// The delegate controller was already built off the pre-fixture default
	// state dir (empty), and cfg.StateDir — what a fresh spawn's subCfg
	// actually inherits for the child's own transcript writes — was never
	// touched either. All three have to agree with the fixture's real state
	// dir, or a spawned delegate's write and the parent's read-back land in
	// different places.
	s.delegateController.stateDir = stateDir
	s.cfg.StateDir = stateDir
	s.mu.Lock()
	// Most worktree fixture tests cover lifecycle behavior, not the git-version
	// preflight. The old-git tests reset this flag to exercise that path.
	s.worktree.SetGitVersionOK(true)
	s.mu.Unlock()

	return &wtRepo{s: s, mainRoot: root, stateDir: stateDir, head: head}
}

func (r *wtRepo) requireGitVersionPreflight() {
	r.s.mu.Lock()
	r.s.worktree.SetGitVersionOK(false)
	r.s.mu.Unlock()
}

// create drives the create operation through the registered tool surface,
// returning the structured result map.
func (r *wtRepo) create(t *testing.T, args map[string]any) (map[string]any, error) {
	t.Helper()
	rt := r.s.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("registry is missing manage_worktree")
	}
	full := map[string]any{"operation": "create"}
	maps.Copy(full, args)
	out, err := rt.Exec(t.Context(), r.s.currentEnv(), full)
	if err != nil {
		return nil, err
	}
	m, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("create result is %T, want map[string]any", out)
	}
	return m, nil
}

// REAL git: the resolver's job is to follow a genuine linked checkout's git
// common directory back to the same canonical project, which needs a real
// `worktree add` and a real .git pointer to follow.
func TestManagedWorktreeStorageUsesOneProjectIDFromMainAndLinkedCheckout(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	mainProject := resolvedProjectID(t, r.s.currentEnv(), r.mainRoot)

	mainPath := r.managedPath(t, r.mainRoot, "main-lane")
	mainResult, err := r.create(t, map[string]any{"name": "main-lane"})
	if err != nil {
		t.Fatalf("create from main checkout: %v", err)
	}
	if got := mainResult["path"]; got != mainPath {
		t.Fatalf("main create path = %v, want %s", got, mainPath)
	}
	if filepath.Base(filepath.Dir(mainPath)) != mainProject {
		t.Fatalf("main create project directory = %q, want %q", filepath.Base(filepath.Dir(mainPath)), mainProject)
	}

	// Return to the main checkout, then create a linked checkout and invoke the
	// same managed operation from there. The resolver must follow the linked
	// worktree's Git common directory and select the same canonical Project.ID.
	if _, err := r.exitOp(t); err != nil {
		t.Fatalf("exit main-lane: %v", err)
	}
	linkedRoot := r.addSiblingWorktree(t, "linked-checkout", "linked-checkout")
	linkedEnv := r.s.currentEnv().(*execenv.LocalExecutionEnvironment).WithWorkingDirectory(linkedRoot)
	r.s.mu.Lock()
	r.s.env = linkedEnv
	r.s.mu.Unlock()
	linkedProject := resolvedProjectID(t, linkedEnv, linkedRoot)
	if linkedProject != mainProject {
		t.Fatalf("linked checkout Project.ID = %q, want main checkout ID %q", linkedProject, mainProject)
	}

	linkedPath := filepath.Join(r.stateDir, "worktrees", mainProject, "linked-lane")
	linkedResult, err := r.create(t, map[string]any{"name": "linked-lane"})
	if err != nil {
		t.Fatalf("create from linked checkout: %v", err)
	}
	if got := linkedResult["path"]; got != linkedPath {
		t.Fatalf("linked create path = %v, want %s", got, linkedPath)
	}
}

// porcelainEntry finds the porcelain record for the worktree at path (cleaned
// comparison), failing if absent.
func (r *wtRepo) porcelainEntry(t *testing.T, path string) worktree.PorcelainEntry {
	t.Helper()
	out := wtGit(t, r.mainRoot, "worktree", "list", "--porcelain")
	want := filepath.Clean(path)
	for _, e := range worktree.ParsePorcelain(out) {
		if filepath.Clean(e.Path) == want {
			return e
		}
	}
	t.Fatalf("no porcelain entry for %s in:\n%s", path, out)
	return worktree.PorcelainEntry{}
}

func (r *wtRepo) metaDir(t *testing.T, canonicalMain string) string {
	return filepath.Join(r.stateDir, "worktrees", resolvedProjectID(t, r.s.currentEnv(), canonicalMain), ".meta")
}

func (r *wtRepo) addManagedWorktreeFixture(t *testing.T, name string) string {
	t.Helper()
	canonicalMain := r.canonicalMain(t)
	path := r.managedPath(t, canonicalMain, name)
	metaDir := r.metaDir(t, canonicalMain)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatalf("mkdir metaDir: %v", err)
	}
	mergeTarget := strings.TrimSpace(wtGit(t, r.mainRoot, "branch", "--show-current"))
	sc := worktree.Sidecar{
		Name:           name,
		Branch:         name,
		BaseSHA:        r.head,
		MergeTarget:    mergeTarget,
		OriginalRoot:   canonicalMain,
		CreatorSession: r.s.id,
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
	}
	if err := worktree.WriteSidecarExcl(metaDir, name, sc); err != nil {
		t.Fatalf("write sidecar: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir worktree parent: %v", err)
	}
	wtGit(t, r.mainRoot, "worktree", "add", "-b", name, "--", path, r.head)
	return path
}

// --- Tests ---

// REAL git: the claim is that a linked worktree's ".git" is a POINTER FILE, a
// fact about git's own on-disk layout.
func TestWorktreeCreate_CreatesWorktreeWithGitPointer(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	res, err := r.create(t, map[string]any{"name": "feature-a"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path, _ := res["path"].(string)
	if path == "" {
		t.Fatal("create result has no path")
	}
	// Worktree dir exists with a .git pointer FILE (linked worktrees use a file).
	info, err := os.Stat(filepath.Join(path, ".git"))
	if err != nil {
		t.Fatalf("stat .git pointer: %v", err)
	}
	if info.IsDir() {
		t.Errorf(".git in a linked worktree must be a pointer file, got a directory")
	}
	if got := res["branch"]; got != "feature-a" {
		t.Errorf("branch = %v, want feature-a", got)
	}
	if got := res["base_sha"]; got != r.head {
		t.Errorf("base_sha = %v, want %s", got, r.head)
	}
}

// REAL git: the swapped env is proven against a real CHECKOUT — the worktree's
// own copy of README that only `git worktree add` materializes.
func TestWorktreeCreate_SwapsEnvIntoWorktree(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)

	if got := r.s.currentEnv().WorkingDirectory(); got != path {
		t.Fatalf("after create, currentEnv WorkingDirectory = %q, want %q", got, path)
	}
	// A file placed only in the worktree resolves through the swapped env, and
	// the read is confined to the worktree root.
	if err := os.WriteFile(filepath.Join(path, "only-in-worktree.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatalf("write worktree file: %v", err)
	}
	got, err := r.s.currentEnv().ReadFile("only-in-worktree.txt", nil, nil)
	if err != nil {
		t.Fatalf("read via swapped env: %v", err)
	}
	if !strings.Contains(got, "hi") {
		t.Errorf("read content = %q, want it to contain %q", got, "hi")
	}
	// The checked-out README is the worktree's copy.
	if _, statErr := os.Stat(filepath.Join(path, "README")); statErr != nil {
		t.Errorf("worktree README not checked out: %v", statErr)
	}
	// The main checkout never saw the worktree-only file.
	if _, statErr := os.Stat(filepath.Join(r.mainRoot, "only-in-worktree.txt")); !os.IsNotExist(statErr) {
		t.Errorf("worktree-only file leaked into the main checkout")
	}
}

// REAL git: the published path is the linked checkout git actually created and
// the session installed, not a requested argument or a synthetic fixture path.
func TestWorktreeCreate_PublishesInstalledCWD(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	ctx := t.Context()
	changed := make(chan string, 8)
	r.s.ConsumeEventsLossless(func(ev events.SessionEvent) {
		if data, ok := ev.Data.(events.EnvironmentChangedData); ok {
			changed <- data.WorkingDir
		}
	}, func() {})

	result, err := r.create(t, map[string]any{"name": "document-lane"})
	if err != nil {
		t.Fatal(err)
	}
	want := result["path"].(string)
	select {
	case got := <-changed:
		if got != want {
			t.Fatalf("published cwd = %q, want %q", got, want)
		}
		if installed := r.s.currentEnv().WorkingDirectory(); installed != got {
			t.Fatalf("published %q before installation %q", got, installed)
		}
	case <-ctx.Done():
		t.Fatal("installed cwd was not published")
	}
}

// REAL git: the subject is that `worktree add --lock --reason` really lands a
// lock in git's registry, read back through real `--porcelain` output.
func TestWorktreeCreate_AtomicLockWithOwnMarker(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	res, err := r.create(t, map[string]any{"name": "locked-lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	e := r.porcelainEntry(t, res["path"].(string))
	if !e.Locked {
		t.Fatal("fresh worktree is not locked; create must add --lock atomically")
	}
	want := worktree.FormatSessionMarker(r.s.id)
	if e.LockReason != want {
		t.Errorf("lock reason = %q, want %q", e.LockReason, want)
	}
}

func TestWorktreeCreate_WritesSidecarProvenance(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	res, err := r.create(t, map[string]any{"name": "prov"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	canonicalMain := res["main_repo_root"].(string)
	sc, err := worktree.ReadSidecar(r.metaDir(t, canonicalMain), "prov")
	if err != nil {
		t.Fatalf("read sidecar: %v", err)
	}
	if sc.Name != "prov" || sc.Branch != "prov" {
		t.Errorf("sidecar name/branch = %q/%q, want prov/prov", sc.Name, sc.Branch)
	}
	if sc.BaseSHA != r.head {
		t.Errorf("sidecar base_sha = %q, want %q", sc.BaseSHA, r.head)
	}
	if sc.CreatorSession != r.s.id {
		t.Errorf("sidecar creator = %q, want %q", sc.CreatorSession, r.s.id)
	}
	if sc.MergeTarget != "main" {
		t.Errorf("sidecar merge_target = %q, want main", sc.MergeTarget)
	}
	if sc.OriginalRoot != canonicalMain {
		t.Errorf("sidecar original_root = %q, want %q", sc.OriginalRoot, canonicalMain)
	}
}

// REAL git: the failure the same-call cleanup reacts to is git's own refs/heads
// directory/file ref-lock conflict, which only the git binary produces.
func TestWorktreeCreate_AddFailureCleansSidecarSameCall(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	// A branch "feature" makes "feature/foo" a directory/file ref conflict: the
	// name passes every earlier check but `git worktree add -b feature/foo`
	// dies at git's ref lock. Sidecar-first ordering means the sidecar must be
	// cleaned in the same call.
	wtGit(t, r.mainRoot, "branch", "feature", r.head)

	_, err := r.create(t, map[string]any{"name": "feature/foo"})
	if err == nil {
		t.Fatal("expected create to fail on the D/F ref conflict")
	}
	canonicalMain, _ := filepath.EvalSymlinks(r.mainRoot)
	// The sidecar for feature/foo must be gone (same-call cleanup).
	if _, statErr := worktree.ReadSidecar(r.metaDir(t, canonicalMain), "feature/foo"); !os.IsNotExist(statErr) {
		t.Errorf("sidecar for feature/foo survived a failed add: err=%v", statErr)
	}
	// The branch must not have been created.
	if branchExistsInRepo(t, r.mainRoot, "feature/foo") {
		t.Errorf("branch feature/foo was created despite the failed add")
	}
	// The session env was not swapped into a nonexistent worktree.
	if got := r.s.currentEnv().WorkingDirectory(); got != r.mainRoot {
		t.Errorf("env swapped to %q on a failed create; want it to stay at %q", got, r.mainRoot)
	}
}

// REAL git: a lane cut with `worktree add -b` on a branch that differs from its
// directory name is a registry effect — the branch really exists, the lane
// really checks it out — and only git can prove it. The sidecar must record the
// two independently: the directory name stays the machine key, the branch
// carries the human-facing name (the delegate-lane branch-names design).
func TestWorktreeCreateCore_BranchDiffersFromName(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	active := r.s.currentEnv().(*execenv.LocalExecutionEnvironment)
	res, err := r.s.worktreeRuntime().CreateCore(t.Context(), active, "lane-dir", "feat/mnemonic", "", worktree.EvCreate, worktree.FormatSessionMarker(r.s.id), "manage_worktree create", nil)
	if err != nil {
		t.Fatalf("worktreeCreateCore: %v", err)
	}
	defer res.Done()
	if res.Branch != "feat/mnemonic" {
		t.Errorf("result Branch = %q, want feat/mnemonic", res.Branch)
	}
	if filepath.Base(res.Path) != "lane-dir" {
		t.Errorf("lane path = %q, want a directory named lane-dir", res.Path)
	}
	if !branchExistsInRepo(t, r.mainRoot, "feat/mnemonic") {
		t.Error("branch feat/mnemonic was not created")
	}
	e := r.porcelainEntry(t, res.Path)
	if e.Branch != "refs/heads/feat/mnemonic" {
		t.Errorf("lane's checked-out branch = %q, want refs/heads/feat/mnemonic", e.Branch)
	}
	sc, err := worktree.ReadSidecar(r.metaDir(t, res.MainRoot), "lane-dir")
	if err != nil {
		t.Fatalf("read sidecar: %v", err)
	}
	if sc.Name != "lane-dir" || sc.Branch != "feat/mnemonic" {
		t.Errorf("sidecar name/branch = %q/%q, want lane-dir/feat/mnemonic", sc.Name, sc.Branch)
	}
}

// REAL git: the base default is proven by really ADVANCING one worktree's HEAD
// with a commit and watching the next create resolve against it.
func TestWorktreeCreate_BaseIsActiveWorktreeHead(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	// Create A off main's HEAD, then advance A with a new commit.
	resA, err := r.create(t, map[string]any{"name": "A"})
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	pathA := resA["path"].(string)
	if err := os.WriteFile(filepath.Join(pathA, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	wtGit(t, pathA, "add", "a.txt")
	wtGit(t, pathA, "commit", "-m", "advance A")
	headA := strings.TrimSpace(wtGit(t, pathA, "rev-parse", "HEAD"))
	if headA == r.head {
		t.Fatal("A's HEAD did not advance")
	}

	// The session is now inside A. Creating B must default its base to A's tip
	// (the ACTIVE root), not main's.
	resB, err := r.create(t, map[string]any{"name": "B"})
	if err != nil {
		t.Fatalf("create B: %v", err)
	}
	if got := resB["base_sha"]; got != headA {
		t.Errorf("B base_sha = %v, want A's active HEAD %s (not main %s)", got, headA, r.head)
	}
}

// REAL git: both halves of the lock move (A unlocked, B locked) are read out of
// git's own registry via real `--porcelain`.
func TestWorktreeCreate_CreateAwayUnlocksOldWorktree(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	resA, err := r.create(t, map[string]any{"name": "A"})
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	pathA := resA["path"].(string)
	if !r.porcelainEntry(t, pathA).Locked {
		t.Fatal("A should be locked right after create")
	}

	resB, err := r.create(t, map[string]any{"name": "B"})
	if err != nil {
		t.Fatalf("create B: %v", err)
	}
	pathB := resB["path"].(string)

	// Creating B from inside A is a leave of A: A is now unlocked, B is locked.
	if r.porcelainEntry(t, pathA).Locked {
		t.Errorf("A stayed locked after create-away; the old worktree must be unlocked")
	}
	eB := r.porcelainEntry(t, pathB)
	if !eB.Locked || eB.LockReason != worktree.FormatSessionMarker(r.s.id) {
		t.Errorf("B lock = (%v,%q), want locked with %q", eB.Locked, eB.LockReason, worktree.FormatSessionMarker(r.s.id))
	}
}

// REAL git: each case's point is that real base-ref resolution accepts a sha, a
// tag, a branch and a remote-tracking ref, all resolving to the same commit.
func TestWorktreeCreate_ExplicitBaseRefs(t *testing.T) {
	cases := []struct {
		name  string
		ref   func(*wtRepo) string
		setup func(*testing.T, *wtRepo)
	}{
		{name: "from-sha", ref: func(r *wtRepo) string { return r.head }},
		{
			name: "from-tag",
			ref:  func(*wtRepo) string { return "v1" },
			setup: func(t *testing.T, r *wtRepo) {
				wtGit(t, r.mainRoot, "tag", "v1", r.head)
			},
		},
		{
			name: "from-branch",
			ref:  func(*wtRepo) string { return "side" },
			setup: func(t *testing.T, r *wtRepo) {
				wtGit(t, r.mainRoot, "branch", "side", r.head)
			},
		},
		{
			name: "from-remote",
			ref:  func(*wtRepo) string { return "origin/main" },
			setup: func(t *testing.T, r *wtRepo) {
				wtGit(t, r.mainRoot, "update-ref", "refs/remotes/origin/main", r.head)
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			if c.setup != nil {
				c.setup(t, r)
			}
			ref := c.ref(r)
			res, err := r.create(t, map[string]any{"name": c.name, "base_ref": ref})
			if err != nil {
				t.Fatalf("create base_ref=%q: %v", ref, err)
			}
			if got := res["base_sha"]; got != r.head {
				t.Errorf("base_sha = %v, want %s (base_ref %q)", got, r.head, ref)
			}
		})
	}
}

func TestWorktreeCreate_RejectsBadBaseRefs(t *testing.T) {
	t.Parallel()
	cases := []struct{ name, ref, why, wantText string }{
		{"leading-dash", "-x", "option-like", `base_ref "-x" must not start with "-"`},
		{"internal-space", "a b", "whitespace", ""},
		{"nonexistent", "no-such-ref", "unresolvable", `base_ref "no-such-ref" cannot be resolved to a commit from`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			sr := newScriptedLaneRepo(t)
			_, err := sr.wt().create(t, map[string]any{"name": c.name, "base_ref": c.ref})
			if err == nil {
				t.Fatalf("expected create to reject %s base_ref %q", c.why, c.ref)
			}
			if c.wantText != "" && !strings.Contains(err.Error(), c.wantText) {
				t.Errorf("error = %q, want it to contain %q", err.Error(), c.wantText)
			}
			// No worktree registered for a rejected base.
			if sr.branchExists(t, c.name) {
				t.Errorf("branch %q created despite a rejected base_ref", c.name)
			}
			if sr.sawGitCommand("worktree", "add") {
				t.Errorf("git worktree add was invoked despite the rejected base_ref: %q", sr.gitCalls())
			}
		})
	}
}

func TestWorktreeCreate_BranchExistsSuggestsSwitchOnlyWhenManaged(t *testing.T) {
	t.Parallel()
	// (a) A plain branch with no managed worktree: error, NO switch suggestion.
	t.Run("unmanaged branch", func(t *testing.T) {
		t.Parallel()
		sr := newScriptedLaneRepo(t)
		r := sr.wt()
		sr.seedBranch(t, "plain")
		_, err := r.create(t, map[string]any{"name": "plain"})
		if err == nil {
			t.Fatal("expected an error for an existing branch")
		}
		if !strings.Contains(err.Error(), `branch "plain" already exists`) {
			t.Errorf("error = %q, want it to contain %q", err.Error(), `branch "plain" already exists`)
		}
		if strings.Contains(err.Error(), "switch") {
			t.Errorf("must not suggest switch when no managed worktree exists: %v", err)
		}
	})

	// (b) A managed worktree already exists: error DOES suggest switch.
	t.Run("managed worktree", func(t *testing.T) {
		t.Parallel()
		r := newScriptedLaneRepo(t).wt()
		if _, err := r.create(t, map[string]any{"name": "dup"}); err != nil {
			t.Fatalf("first create: %v", err)
		}
		_, err := r.create(t, map[string]any{"name": "dup"})
		if err == nil {
			t.Fatal("expected an error re-creating an existing name")
		}
		if !strings.Contains(err.Error(), `branch "dup" already exists`) {
			t.Errorf("error = %q, want it to contain %q", err.Error(), `branch "dup" already exists`)
		}
		if !strings.Contains(err.Error(), "use manage_worktree switch to enter its worktree") {
			t.Errorf("error = %q, want a switch suggestion for an existing managed worktree", err.Error())
		}
		if !strings.Contains(err.Error(), "switch") {
			t.Errorf("expected a switch suggestion for an existing managed worktree: %v", err)
		}
	})
}

func TestWorktreeCreate_RejectsInvalidName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, bad, wantText string }{
		{"empty", "", ""},
		{"leading-dash", "-lead", ""},
		{"space", "has space", `worktree name "has space" must match ^[A-Za-z0-9_][A-Za-z0-9_./-]*$`},
		{"double-dot", "a..b", ""},
		{"trailing-slash", "trailing/", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sr := newScriptedLaneRepo(t)
			_, err := sr.wt().create(t, map[string]any{"name": tc.bad})
			if err == nil {
				t.Fatalf("expected create to reject name %q", tc.bad)
			}
			if tc.wantText != "" && !strings.Contains(err.Error(), tc.wantText) {
				t.Errorf("error = %q, want it to contain %q", err.Error(), tc.wantText)
			}
			if calls := sr.gitCalls(); len(calls) != 0 {
				t.Errorf("git was invoked before the name-validation error fired: %q", calls)
			}
		})
	}
}

func TestWorktreeCreate_NotInGitRepo(t *testing.T) {
	t.Parallel()
	dir := t.TempDir() // no `git init`
	s := newSession(t, withDir(dir))

	_, err := s.worktreeRuntime().Create(context.Background(), "x", "")
	if err == nil {
		t.Fatal("expected create outside a git repo to error")
	}
	if !strings.Contains(err.Error(), "not in a git repository") {
		t.Errorf("error = %q, want it to contain %q", err.Error(), "not in a git repository")
	}
}

func TestWorktreeCreate_NonLocalEnvErrors(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	// Swap the session env to a non-local one; create must refuse clearly.
	r.s.mu.Lock()
	r.s.env = &timeoutEnv{wd: r.mainRoot}
	r.s.mu.Unlock()

	_, err := r.s.worktreeRuntime().Create(context.Background(), "x", "")
	if err == nil || !strings.Contains(err.Error(), "local execution environment") {
		t.Fatalf("want a clear non-local-env error, got %v", err)
	}
}

func TestWorktreeCreate_TooOldGitPreflightErrors(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	r.requireGitVersionPreflight()

	// The boundary reports an ancient version. The preflight must refuse before
	// any lifecycle git call.
	sr.reportGitVersion("2.20.0")

	_, err := r.create(t, map[string]any{"name": "x"})
	if err == nil {
		t.Fatal("want a too-old-git preflight error, got nil")
	}
	for _, wantElem := range []string{"too old", "2.33", "no degraded mode"} {
		if !strings.Contains(err.Error(), wantElem) {
			t.Errorf("error = %q, want it to contain %q", err.Error(), wantElem)
		}
	}
}

// TestWorktreeCreateCore_ControlEnvNonLocalEnvErrors covers
// worktreeCreateCore's own worktreeControlEnv failure branch. Every real
// caller (worktreeCreate, createDelegateWorktree) captures `active` from
// s.currentEnv() and passes it straight through, so `active` and s.env are
// always in sync in normal use — but worktreeCreateCore resolves the main
// repo root from the `active` PARAMETER while its later control-env lookup
// reads s.currentEnv() fresh, so a caller that decouples the two (as a
// direct unit test, exactly as done here) can make the second lookup see a
// non-local env even though `active` itself is a perfectly valid local one.
func TestWorktreeCreateCore_ControlEnvNonLocalEnvErrors(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	active := r.s.currentEnv().(*execenv.LocalExecutionEnvironment)

	r.s.mu.Lock()
	r.s.env = &timeoutEnv{wd: r.mainRoot}
	r.s.mu.Unlock()

	marker := worktree.FormatSessionMarker(r.s.id)
	_, err := r.s.worktreeRuntime().CreateCore(context.Background(), active, "x", "x", "", worktree.EvCreate, marker, "test", nil)
	if err == nil || !strings.Contains(err.Error(), "local execution environment") {
		t.Fatalf("worktreeCreateCore with a decoupled non-local session env: err = %v, want a local-execution-environment error", err)
	}
}

// TestWorktreeCreate_RejectsGitReservedNameHEAD covers the check-ref-format
// gate specifically (distinct from ValidateName's own regex, which is a
// deliberately permissive SUBSET of git's real rules per its doc comment):
// "HEAD" matches ValidateName's regex and every explicit ValidateName check
// (no dots, no leading dash, no path components), but git's own
// `check-ref-format --branch` rejects it as a reserved name.
//
// REAL git: the whole subject is git's own reserved-name rule. The scripted
// boundary deliberately does not model it (see
// session_tools_worktree_scripted_test.go's check-ref-format arm), so a
// converted version would prove nothing.
func TestWorktreeCreate_RejectsGitReservedNameHEAD(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	if err := worktree.ValidateName("HEAD"); err != nil {
		t.Fatalf("fixture invalid: ValidateName(HEAD) = %v, want nil (must pass ValidateName to reach check-ref-format)", err)
	}
	_, err := r.create(t, map[string]any{"name": "HEAD"})
	if err == nil || !strings.Contains(err.Error(), "is not a valid git branch name") {
		t.Fatalf("create HEAD: err = %v, want the check-ref-format rejection message", err)
	}
}

// TestWorktreeCreate_MetaDirMkdirFailsWhenProjectDirIsAFile covers step 5's
// MkdirAll(metaDir) failure branch: a plain FILE occupying the exact path a
// managed worktree's project directory would live at makes MkdirAll fail
// with ENOTDIR, before any sidecar write or git call.
func TestWorktreeCreate_MetaDirMkdirFailsWhenProjectDirIsAFile(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	canonicalMain := r.canonicalMain(t)
	projectDir := filepath.Dir(r.managedPath(t, canonicalMain, "x"))
	if err := os.MkdirAll(filepath.Dir(projectDir), 0o755); err != nil {
		t.Fatalf("mkdir worktreeRoot: %v", err)
	}
	if err := os.WriteFile(projectDir, []byte("blocking file\n"), 0o644); err != nil {
		t.Fatalf("write blocking file at projectDir: %v", err)
	}

	_, err := r.create(t, map[string]any{"name": "x"})
	if err == nil || !strings.Contains(err.Error(), "create metadata dir") {
		t.Fatalf("create with a file blocking the project dir: err = %v, want a metadata-dir creation error", err)
	}
}

// TestWorktreeCreate_SidecarAlreadyExistsRace covers WriteSidecarExcl's
// os.IsExist branch directly through create: a sidecar file already sitting
// at the exact path create would write (simulating a concurrent create that
// won the race) makes the O_EXCL write fail with EEXIST, surfaced as the
// distinct "already being created" message rather than a generic write
// error.
func TestWorktreeCreate_SidecarAlreadyExistsRace(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	canonicalMain := r.canonicalMain(t)
	metaDir := r.metaDir(t, canonicalMain)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatalf("mkdir metaDir: %v", err)
	}
	sc := worktree.Sidecar{
		Name:           "x",
		Branch:         "x",
		BaseSHA:        r.head,
		OriginalRoot:   canonicalMain,
		CreatorSession: "someone-else",
		CreatedAt:      "2026-01-01T00:00:00Z",
	}
	if err := worktree.WriteSidecarExcl(metaDir, "x", sc); err != nil {
		t.Fatalf("pre-seed sidecar: %v", err)
	}

	_, err := r.create(t, map[string]any{"name": "x"})
	if err == nil || !strings.Contains(err.Error(), "already being created") {
		t.Fatalf("create racing an existing sidecar: err = %v, want the already-being-created message", err)
	}
	// The pre-seeded sidecar (someone else's in-flight create) must survive
	// untouched — create must not clobber or delete a sidecar it didn't write.
	got, rerr := worktree.ReadSidecar(metaDir, "x")
	if rerr != nil {
		t.Fatalf("pre-seeded sidecar was removed: %v", rerr)
	}
	if got.CreatorSession != "someone-else" {
		t.Errorf("pre-seeded sidecar mutated: creator = %q, want %q", got.CreatorSession, "someone-else")
	}
}

// TestWorktreeCreate_CorruptReservationSurfaced: a create that died between its
// O_EXCL open and its write leaves a malformed sidecar that ListSidecars hides.
// Once that residue is past the reconciliation grace, a retry's O_EXCL write
// fails with EEXIST and create must name the corrupt reservation (repairable by
// hand) instead of reporting a live create that is not happening — and must not
// delete the file, since malformed metadata does not authorize a destructive
// cleanup. A fresh undecodable file is deliberately NOT named (see the sibling
// case below): it may be the winner of a live race mid-write.
func TestWorktreeCreate_CorruptReservationSurfaced(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	canonicalMain := r.canonicalMain(t)
	metaDir := r.metaDir(t, canonicalMain)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatalf("mkdir metaDir: %v", err)
	}
	corruptPath := filepath.Join(metaDir, worktree.EncodeSidecarName("x")+".json")
	if err := os.WriteFile(corruptPath, []byte("{torn"), 0o644); err != nil {
		t.Fatalf("seed corrupt sidecar: %v", err)
	}
	ageSidecar(t, metaDir, "x", worktree.ReconcileGrace+time.Minute)

	_, err := r.create(t, map[string]any{"name": "x"})
	if err == nil || !strings.Contains(err.Error(), "reserved by a corrupt sidecar") {
		t.Fatalf("create over a corrupt reservation: err = %v, want a corrupt-reservation message", err)
	}
	if _, statErr := os.Stat(corruptPath); statErr != nil {
		t.Errorf("create removed the corrupt reservation: %v", statErr)
	}
}

// TestWorktreeCreate_FreshUndecodableReservationReadsAsInFlight: an undecodable
// sidecar younger than the reconciliation grace is indistinguishable from the
// winner of a live concurrent create caught between its O_EXCL open and its
// write, so create must fall back to the "already being created" message and
// must never advise removing that file.
func TestWorktreeCreate_FreshUndecodableReservationReadsAsInFlight(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	canonicalMain := r.canonicalMain(t)
	metaDir := r.metaDir(t, canonicalMain)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatalf("mkdir metaDir: %v", err)
	}
	// Zero bytes, exactly what a winner's file looks like before its write.
	if err := os.WriteFile(filepath.Join(metaDir, worktree.EncodeSidecarName("y")+".json"), nil, 0o644); err != nil {
		t.Fatalf("seed empty sidecar: %v", err)
	}

	_, err := r.create(t, map[string]any{"name": "y"})
	if err == nil || !strings.Contains(err.Error(), "already being created") {
		t.Fatalf("create over a fresh undecodable reservation: err = %v, want the already-being-created message", err)
	}
}

// TestWorktreeCreate_WorktreeParentMkdirFailsWhenPathComponentIsAFile covers
// step 6's MkdirAll(filepath.Dir(worktreePath)) failure branch for a
// slash-nested name: a plain FILE occupying the exact path the worktree's
// parent directory would live at makes MkdirAll fail with ENOTDIR, AFTER the
// sidecar has already been written — so the failure path must also clean up
// the just-written sidecar (proven here, not just the error text).
func TestWorktreeCreate_WorktreeParentMkdirFailsWhenPathComponentIsAFile(t *testing.T) {
	t.Parallel()
	r := newScriptedLaneRepo(t).wt()
	canonicalMain := r.canonicalMain(t)
	// name "blocked/nested" needs a parent dir at managedPath(.., "blocked");
	// occupy that exact path with a file instead.
	blocked := r.managedPath(t, canonicalMain, "blocked")
	if err := os.MkdirAll(filepath.Dir(blocked), 0o755); err != nil {
		t.Fatalf("mkdir project dir: %v", err)
	}
	if err := os.WriteFile(blocked, []byte("blocking file\n"), 0o644); err != nil {
		t.Fatalf("write blocking file: %v", err)
	}

	_, err := r.create(t, map[string]any{"name": "blocked/nested"})
	if err == nil || !strings.Contains(err.Error(), "create worktree parent dir") {
		t.Fatalf("create with a file blocking the worktree parent dir: err = %v, want a parent-dir creation error", err)
	}
	metaDir := r.metaDir(t, canonicalMain)
	if _, rerr := worktree.ReadSidecar(metaDir, "blocked/nested"); !os.IsNotExist(rerr) {
		t.Errorf("sidecar survived a failed worktree-parent mkdir: err=%v, want it cleaned up", rerr)
	}
}

// Git shims match the argv that reaches the executable.
var safeWorktreeGitArgs = []string{"-c", "core.hooksPath=/dev/null", "-c", "core.fsmonitor=false"}

func stripSafeWorktreeGitArgs(args []string) []string {
	if len(args) >= len(safeWorktreeGitArgs) && slices.Equal(args[:len(safeWorktreeGitArgs)], safeWorktreeGitArgs) {
		return args[len(safeWorktreeGitArgs):]
	}
	return args
}

// TestWorktreeCreate_HardenedGitFlagsSuppressHooks pins that internal
// managed-worktree git commands disable repo hooks so untrusted post-checkout
// hooks never execute during worktree creation.
func TestWorktreeCreate_HardenedGitFlagsSuppressHooks(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	sentinel := seedPoisonousHookRepo(t, r.mainRoot)

	_, err := r.create(t, map[string]any{"name": "hardened-lane"})
	if err != nil {
		t.Fatalf("create with poisonous post-checkout hook: %v", err)
	}
	if _, statErr := os.Stat(sentinel); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("post-checkout hook executed during manage_worktree create: sentinel stat=%v", statErr)
	}
}

func seedPoisonousHookRepo(t *testing.T, repoRoot string) string {
	t.Helper()
	hooksDir := filepath.Join(repoRoot, ".git", "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatalf("mkdir hooks: %v", err)
	}
	sentinel := filepath.Join(repoRoot, ".git", "post-checkout-pwned")
	hookScript := "#!/bin/sh\necho pwned > '" + sentinel + "'\nexit 1\n"
	writeExecUnderForkLock(t, filepath.Join(hooksDir, "post-checkout"), hookScript)
	return sentinel
}

// branchExistsInRepo reports whether refs/heads/<name> exists in the repo at
// root, via a throwaway git invocation (separate from the tool's own check).
func branchExistsInRepo(t *testing.T, root, name string) bool {
	t.Helper()
	cmd := exec.Command("git", "show-ref", "--verify", "--quiet", "refs/heads/"+name)
	cmd.Dir = root
	return cmd.Run() == nil
}

// TestMainAppliesTheShardRunFile pins the TestMain wiring evener dev
// agent-shards depends on to hand each shard its tests.
func TestMainAppliesTheShardRunFile(t *testing.T) {
	t.Parallel()
	shardrun.RequireTestMainAppliesRunFile(t)
}

// A create that fails before git adds anything leaves no lane, no branch and no
// sidecar behind, whether it comes from the tool or from a delegate spawn.
func TestWorktreeCreate_PreflightFailureLeavesNoLane(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		delegate bool
		inject   func(f *worktreeFaults, name string)
	}{
		{"git version check", false, func(f *worktreeFaults, _ string) { f.versionErr = errors.New("scripted version failure") }},
		{"branch name format check", false, func(f *worktreeFaults, name string) {
			f.checkRefErr[name] = errors.New("scripted ref-format failure")
		}},
		{"delegate git version check", true, func(f *worktreeFaults, _ string) { f.versionErr = errors.New("scripted version failure") }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, faults := newWorktreeFaultSession(t)
			const name = "preflight"
			tc.inject(faults, name)

			var err error
			if tc.delegate {
				_, _, _, _, _, err = h.s.createDelegateWorktree(context.Background(), name, name)
			} else {
				_, err = h.exec(map[string]any{"operation": "create", "name": name})
			}
			if err == nil {
				t.Fatal("create succeeded past a failed preflight")
			}
			h.requireNoSidecar(t, name)
			if h.git.entry(h.managedPath(name)) != nil {
				t.Fatal("failed preflight registered a lane")
			}
			if _, ok := h.git.branches[name]; ok {
				t.Fatal("failed preflight created a branch")
			}
			h.requireAtRoot(t)
		})
	}
}

// A directory sitting where the sidecar file would go makes the exclusive
// sidecar write fail; the create stops before git adds a lane.
func TestWorktreeCreate_SidecarLeafCollisionLeavesNoLane(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	const name = "sidecar-leaf"
	metaDir := h.metaDir()
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatalf("mkdir metadata: %v", err)
	}
	leaf := filepath.Join(metaDir, worktree.EncodeSidecarName(name)+".json")
	if err := os.Mkdir(leaf, 0o755); err != nil {
		t.Fatalf("mkdir sidecar collision: %v", err)
	}

	if _, err := h.exec(map[string]any{"operation": "create", "name": name}); err == nil {
		t.Fatal("create accepted a sidecar leaf collision")
	}
	if h.git.entry(h.managedPath(name)) != nil {
		t.Fatal("sidecar leaf collision registered a lane")
	}
	if _, ok := h.git.branches[name]; ok {
		t.Fatal("sidecar leaf collision created a branch")
	}
	if _, err := os.Stat(leaf); err != nil {
		t.Fatalf("create removed the colliding entry: %v", err)
	}
}

// Creating from a checkout whose HEAD is detached records no merge target, so
// later disposal cannot judge the lane merged against a branch that never existed.
func TestWorktreeCreate_DetachedRootRecordsNoMergeTarget(t *testing.T) {
	t.Parallel()
	h, faults := newWorktreeFaultSession(t)
	faults.symbolicRefErr[h.root] = errors.New("scripted detached HEAD")

	scriptedCreate(t, h, "detached")

	sc, err := worktree.ReadSidecar(h.metaDir(), "detached")
	if err != nil {
		t.Fatalf("read sidecar: %v", err)
	}
	if sc.MergeTarget != "" {
		t.Fatalf("detached creation merge target = %q, want empty", sc.MergeTarget)
	}
}

// worktreeCreateCore only knows how to create-and-lock; any other lock event
// is refused and the sidecar it reserved is taken back.
func TestWorktreeCreateCore_UnexpectedLockEventLeavesNoLane(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	const name = "unexpected-event"
	active := h.s.currentEnv().(*execenv.LocalExecutionEnvironment)

	_, err := h.s.worktreeRuntime().CreateCore(
		context.Background(),
		active,
		name,
		name,
		"",
		worktree.EvLeave,
		worktree.FormatSessionMarker(h.s.id),
		"scripted defensive create",
		nil,
	)
	if err == nil {
		t.Fatal("unexpected lock event reached atomic worktree creation")
	}
	if h.git.entry(h.managedPath(name)) != nil {
		t.Fatal("refused lock event registered a worktree")
	}
	h.requireNoSidecar(t, name)
	if h.git.sawCommand("worktree", "add") {
		t.Fatal("refused lock event reached git worktree add")
	}
}

// A create from inside a lane whose lock cannot be released leaves the session
// in the old lane with its lock, and takes the fresh lane back whole.
func TestWorktreeCreate_FailedDepartureUnlockRollsBackFreshLane(t *testing.T) {
	t.Parallel()
	h, faults := newWorktreeFaultSession(t)
	alpha := scriptedCreate(t, h, "create-old")
	const betaName = "create-new"
	beta := h.managedPath(betaName)
	faults.unlockErr[alpha] = errors.New("scripted create-away unlock failure")

	if _, err := h.exec(map[string]any{"operation": "create", "name": betaName}); err == nil {
		t.Fatal("create accepted a failed previous-lane unlock")
	}

	h.requireCurrent(t, alpha, true)
	h.requireOwnLock(t, alpha)
	if h.git.entry(beta) != nil {
		t.Fatal("failed departure left the fresh lane registered")
	}
	if _, exists := h.git.branches[betaName]; exists {
		t.Fatal("failed departure left the fresh lane's branch behind")
	}
	h.requireNoSidecar(t, betaName)
}

// Rolling back a delegate lane that was just created removes the lane, its
// branch and its sidecar together.
func TestWorktreeCreateDelegateLane_RollbackTakesBackEverything(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	const delegateID = "dlg-rollback"
	before := h.s.currentEnv().WorkingDirectory()

	path, branch, base, mainRoot, project, err := h.s.createDelegateWorktree(context.Background(), delegateID, delegateID)
	if err != nil {
		t.Fatalf("createDelegateWorktree: %v", err)
	}
	if branch != delegateID || base != "base-sha" || mainRoot != h.root {
		t.Fatalf("delegate creation result = (%q, %q, %q), want (%q, base-sha, %q)", branch, base, mainRoot, delegateID, h.root)
	}
	if got := h.s.currentEnv().WorkingDirectory(); got != before {
		t.Fatalf("delegate creation moved parent cwd to %q, want %q", got, before)
	}
	entry := h.git.entry(path)
	if entry == nil || entry.lockReason != worktree.FormatDelegateMarker(delegateID, h.s.id) {
		t.Fatalf("delegate entry lock = %#v", entry)
	}
	sc, err := worktree.ReadSidecar(h.metaDir(), delegateID)
	if err != nil {
		t.Fatalf("read delegate sidecar: %v", err)
	}
	if sc.DelegateID != delegateID || sc.CreatorSession != h.s.id || sc.BaseSHA != "base-sha" {
		t.Fatalf("delegate sidecar = %+v", sc)
	}

	h.s.rollbackFreshDelegateWorktree(delegateID, delegateID, path, project)

	if h.git.entry(path) != nil {
		t.Fatalf("rollback left delegate entry %q", path)
	}
	if _, ok := h.git.branches[delegateID]; ok {
		t.Fatalf("rollback left delegate branch %q", delegateID)
	}
	h.requireNoSidecar(t, delegateID)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("rollback left delegate path %q: %v", path, err)
	}
}

// A create whose sidecar cannot be written adds no lane.
func TestWorktreeCreate_SidecarWriteFailureLeavesNoLane(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	installWorktreeSeams(t, h.s, worktreeTestSeams{writeSidecar: func(string, string, worktree.Sidecar) error {
		return errors.New("scripted sidecar write failure")
	}})

	if _, err := h.exec(map[string]any{"operation": "create", "name": "write-failure"}); err == nil {
		t.Fatal("create accepted a sidecar write failure")
	}
	if h.git.entry(h.managedPath("write-failure")) != nil {
		t.Fatal("sidecar write failure registered a lane")
	}
	if _, ok := h.git.branches["write-failure"]; ok {
		t.Fatal("sidecar write failure created a branch")
	}
	h.requireAtRoot(t)
}

// A delegate lane is only created from a local execution environment.
func TestWorktreeCreateDelegateLane_NonLocalEnvironmentIsRefused(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	h.s.mu.Lock()
	h.s.env = &timeoutEnv{wd: h.root}
	h.s.mu.Unlock()

	if _, _, _, _, _, err := h.s.createDelegateWorktree(context.Background(), "delegate", "delegate"); err == nil {
		t.Fatal("delegate lane creation accepted a non-local environment")
	}
	if len(h.git.calls) != 0 {
		t.Fatalf("refused delegate lane creation ran git: %v", h.git.calls)
	}
}

// armCloseDuringSwap begins the session's close between the next environment
// swap's scratch move and its install, so the swap is refused and its caller
// has to undo the git changes it already made. before, when non-nil, runs in
// that window first (a test cancels the request context there, as the close's
// own cancel does). The returned channel closes when that close has finished,
// which every caller waits for before asserting.
//
// The window ends once the close has set `closing` and passed its dispose and
// sweep joins — not once the close has finished. Close waits for an admitted
// swap before it cleans the environment (swapEnvAndRefresh), so a hook holding
// the swap until the close returned would hold it for the whole close budget
// and then trip that join's give-up warning.
func armCloseDuringSwap(r *wtRepo, before func()) <-chan struct{} {
	closeBegun := make(chan struct{})
	closeDone := make(chan struct{})
	r.s.cfg.testOnly.closeAfterDisposeSweepJoin = func() { close(closeBegun) }
	r.s.cfg.testOnly.swapEnvAfterAdopt = func(context.Context) {
		if before != nil {
			before()
		}
		go func() {
			defer close(closeDone)
			r.s.Close()
		}()
		<-closeBegun
	}
	return closeDone
}

// contextBoundScriptedGit makes r's scripted git honor the context each runner
// is built with, the way the real runner does: a runner bound to a cancelled
// request context fails every command.
func contextBoundScriptedGit(sr *scriptedLaneRepo) {
	sr.s.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, _ execenv.ExecutionEnvironment) worktree.GitRunner {
		return func(args ...string) (string, error) {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			return sr.git.run(args...)
		}
	}
}

// createLaneExpectations resolves where a create of name puts its lane and its
// sidecar, so a refusal test can assert both are gone.
func createLaneExpectations(t *testing.T, r *wtRepo, name string) (path, sidecar string) {
	t.Helper()
	st := r.s.worktreeRuntime().ResolveState(false)
	if err := st.ResolutionError("create"); err != nil {
		t.Fatalf("worktree state: %v", err)
	}
	projectDir := filepath.Join(st.RecordsRoot, st.Project.ID)
	return filepath.Join(projectDir, filepath.FromSlash(name)), filepath.Join(worktree.MetaDir(projectDir), worktree.EncodeSidecarName(name)+".json")
}

// assertLaneRolledBack checks that nothing of a create of name remains: no
// registry entry, no branch, no sidecar, no recorded occupancy.
func assertLaneRolledBack(t *testing.T, sr *scriptedLaneRepo, r *wtRepo, name, path, sidecar string) {
	t.Helper()
	if sr.lanePresent(path) {
		_, locked, reason := sr.laneLocked(t, path)
		t.Errorf("lane %s is still registered (locked=%v %q), want it removed", path, locked, reason)
	}
	if sr.branchExists(t, name) {
		t.Errorf("branch %q was left behind", name)
	}
	if _, statErr := os.Stat(sidecar); statErr == nil {
		t.Errorf("sidecar %s was left behind", sidecar)
	}
	if got := r.s.Meta().WorktreePath; got != "" {
		t.Errorf("occupancy %q was recorded, want none", got)
	}
}

// A create refused mid-swap has already added and locked the new lane and
// written its sidecar; it has to take all of that back, or the session leaves
// an orphaned, permanently locked worktree behind. A nested name puts the lane
// under a subdirectory while its sidecar stays in the project's own metadata
// dir, so the rollback must use the dir the create wrote to, not one derived
// from the lane path.
func TestWorktreeCreate_RefusedMidSwapLeavesNoLaneBehind(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"lane", "sub/lane"} {
		t.Run(name, func(t *testing.T) {
			sr := newScriptedLaneRepo(t)
			r := sr.wt()
			path, sidecar := createLaneExpectations(t, r, name)
			closeDone := armCloseDuringSwap(r, nil)

			_, err := r.create(t, map[string]any{"name": name})
			<-closeDone

			if err == nil {
				t.Fatal("create succeeded while the session closed under its swap, want a refusal")
			}
			assertLaneRolledBack(t, sr, r, name, path, sidecar)
		})
	}
}

// The close that refuses the swap also cancels the request context the op's
// git runner is bound to, so a rollback through that runner fails silently.
// The rollback has to run on an independent, bounded control context.
func TestWorktreeCreate_RefusedMidSwapRollsBackOnACancelledRequestContext(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	contextBoundScriptedGit(sr)
	path, sidecar := createLaneExpectations(t, r, "lane")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	closeDone := armCloseDuringSwap(r, cancel)

	_, err := r.s.worktreeRuntime().Create(ctx, "lane", "")
	<-closeDone

	if err == nil {
		t.Fatal("create succeeded while the session closed under its swap, want a refusal")
	}
	assertLaneRolledBack(t, sr, r, "lane", path, sidecar)
}

// Any failure after the create core succeeded leaves the same lane, branch,
// and sidecar behind as the refusal does, so every one of them rolls back.
func TestWorktreeCreate_FailureAfterTheCoreRollsBack(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	path, sidecar := createLaneExpectations(t, r, "lane")
	boom := errors.New("injected enter failure")
	installWorktreeSeams(t, r.s, worktreeTestSeams{enterWorktree: func(string, bool) error { return boom }})

	_, err := r.s.worktreeRuntime().Create(context.Background(), "lane", "")

	if !errors.Is(err, boom) {
		t.Fatalf("create error = %v, want the injected %v", err, boom)
	}
	assertLaneRolledBack(t, sr, r, "lane", path, sidecar)
}

// The refused create's rollback runs AFTER the swap has left the close fence,
// on a control runner of its own. Its git forks on the same process table the
// session's close reaps, so the close has to wait for the rollback too, not
// just for the swap: walk past it and the environment is torn down mid-rollback,
// leaving behind the very lane the rollback was removing.
func TestWorktreeCreate_CloseWaitsForTheRefusedCreateRollback(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	path, sidecar := createLaneExpectations(t, r, "lane")

	cleanupObserved := make(chan struct{})
	var cleanupDuringRollback, holding atomic.Bool
	r.s.cfg.testOnly.envCleanupObserved = func(execenv.ExecutionEnvironment) { close(cleanupObserved) }
	closeAwaiting := observeCloseAwaitingEnvWork(r.s)
	rollbackHeld := make(chan struct{})

	// Hold the rollback at its first command — the lane unlock — and watch for
	// the close reaching environment cleanup while it is held. The wait happens
	// BEFORE the scripted double is entered, so it never blocks the close's own
	// git behind it.
	base := r.s.cfg.testOnly.worktreeGitRunner
	r.s.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
		inner := base(ctx, env)
		return func(args ...string) (string, error) {
			if len(args) == 3 && args[0] == "worktree" && args[1] == "unlock" && args[2] == path &&
				holding.CompareAndSwap(false, true) {
				close(rollbackHeld)
				if closeWalkedPastHeldWork(t, closeAwaiting, cleanupObserved) {
					cleanupDuringRollback.Store(true)
				}
			}
			return inner(args...)
		}
	}

	closeDone := armCloseDuringSwap(r, nil)
	// The swap is refused as soon as the close begins, and the rollback only
	// starts after it. Hold the close short of its environment-work join until
	// the rollback's git is held, so the join it then arrives at can only be
	// blocked by an admission that covers the rollback.
	armedCloseBegun := r.s.cfg.testOnly.closeAfterDisposeSweepJoin
	r.s.cfg.testOnly.closeAfterDisposeSweepJoin = func() {
		armedCloseBegun()
		awaitCloseFenceSignal(t, rollbackHeld, "the refused create holding its rollback")
	}

	_, err := r.create(t, map[string]any{"name": "lane"})
	<-closeDone

	if err == nil {
		t.Fatal("create succeeded while the session closed under its swap, want a refusal")
	}
	if !holding.Load() {
		t.Fatal("the rollback never ran its lane unlock; the test observed nothing")
	}
	if cleanupDuringRollback.Load() {
		t.Error("the close cleaned the session's environment while the refused create's rollback was still running")
	}
	assertLaneRolledBack(t, sr, r, "lane", path, sidecar)
}

// A create's admission spans the whole operation, so it is named for the
// operation; once the rollback starts, the name has to follow. Without that
// rename a close whose budget expires mid-rollback names the create rather
// than the cleanup that is actually running on the environment it is about to
// reap — pointing whoever reads the warning at the wrong thing.
func TestWorktreeCreate_FenceWarningNamesTheRollbackOnceItHasStarted(t *testing.T) {
	budget := shortenCloseCascadeBudget(t, 200*time.Millisecond)
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	path, _ := createLaneExpectations(t, r, "lane")
	warnings := collectWarningsUntilClosed(r.s)

	closeBegun := make(chan struct{})
	closeDone := make(chan struct{})
	rollbackStarted := make(chan struct{})
	var holding atomic.Bool

	// The rollback's lane unlock runs after the admission has been relabelled.
	// Signal from there, then hold past the whole budget so the fence gives up
	// while the rollback is the thing in flight.
	base := r.s.cfg.testOnly.worktreeGitRunner
	r.s.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
		inner := base(ctx, env)
		return func(args ...string) (string, error) {
			if len(args) == 3 && args[0] == "worktree" && args[1] == "unlock" && args[2] == path &&
				holding.CompareAndSwap(false, true) {
				close(rollbackStarted)
				time.Sleep(2 * budget)
			}
			return inner(args...)
		}
	}
	// Not armCloseDuringSwap: the close is held at its dispose/sweep join until
	// the rollback is under way, so it cannot reach the fence before the rename
	// it is meant to observe.
	r.s.cfg.testOnly.closeAfterDisposeSweepJoin = func() {
		close(closeBegun)
		<-rollbackStarted
	}
	r.s.cfg.testOnly.swapEnvAfterAdopt = func(context.Context) {
		go func() {
			defer close(closeDone)
			r.s.Close()
		}()
		<-closeBegun
	}

	_, err := r.create(t, map[string]any{"name": "lane"})
	<-closeDone

	if err == nil {
		t.Fatal("create succeeded while the session closed under its swap, want a refusal")
	}
	if !holding.Load() {
		t.Fatal("the rollback never ran its lane unlock; the test observed nothing")
	}
	found := fenceWarnings(<-warnings)
	if len(found) != 1 {
		t.Fatalf("fence warnings = %q, want exactly one naming the rollback the close walked past", found)
	}
	if want := "create rollback for " + path; !strings.Contains(found[0], want) {
		t.Errorf("fence warning %q does not say %q: the admission kept its operation label through the rollback", found[0], want)
	}
}

// REAL git: a create whose `git worktree add` fails takes back only what that add
// registered. A worktree that was at the path already stays, with its lock, its
// branch and its uncommitted work.
func TestFailedCreateKeepsAWorktreeItDidNotAdd(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	inCheckout := filepath.Join(".evener", "worktrees")
	occupy := func(t *testing.T, r *wtRepo) string {
		res, err := r.s.worktreeRuntime().Create(ctx, "same", "")
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		r.writeUntracked(t, res.Path)
		return res.Path
	}
	for name, setUp := range map[string]func(t *testing.T, r *wtRepo) (lane func() string, owner *wtRepo){
		// Sessions with separate state directories do not see each other's records.
		"another session's, added in the meantime": func(t *testing.T, r *wtRepo) (func() string, *wtRepo) {
			other := r.launchIn(t, r.mainRoot)
			other.stateDir = packageFixtureTempDir(t, "worktree-other-state-*")
			other.s.stateDir, other.s.cfg.StateDir, other.s.cfg.WorktreeDir = other.stateDir, other.stateDir, inCheckout
			var lane string
			r.s.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
				git := worktree.NewGitRunner(ctx, env)
				return func(args ...string) (string, error) {
					if lane == "" && len(args) > 1 && args[0] == "worktree" && args[1] == "add" {
						lane = occupy(t, other)
					}
					return git(args...)
				}
			}
			return func() string { return lane }, other
		},
		"its own, that lost its record": func(t *testing.T, r *wtRepo) (func() string, *wtRepo) {
			lane := occupy(t, r)
			wtGit(t, lane, "branch", "-m", "renamed")
			if err := worktree.DeleteSidecar(r.metaDir(t, r.mainRoot), "same"); err != nil {
				t.Fatalf("delete the record: %v", err)
			}
			return func() string { return lane }, r
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newWorktreeRepo(t)
			r.s.cfg.WorktreeDir = inCheckout
			lane, owner := setUp(t, r)

			if res, err := r.s.worktreeRuntime().Create(ctx, "same", ""); err == nil {
				t.Fatalf("created %s over a worktree", res.Path)
			}

			if entry := r.porcelainEntry(t, lane()); entry.LockReason != worktree.FormatSessionMarker(owner.s.id) {
				t.Errorf("entry = %+v, want it locked by its owner", entry)
			}
			if out := wtGit(t, lane(), "status", "--porcelain"); out == "" {
				t.Error("the uncommitted work is gone")
			}
			if _, err := worktree.ReadSidecar(r.metaDir(t, r.mainRoot), "same"); !os.IsNotExist(err) {
				t.Errorf("the failed create left a record (err %v)", err)
			}
		})
	}
}

func resolvedProjectID(t *testing.T, env execenv.ExecutionEnvironment, path string) string {
	t.Helper()
	project, err := identifier.ResolveProjectWith(path, execenv.NewProjectResolver(env))
	if err != nil {
		t.Fatalf("resolve project %q: %v", path, err)
	}
	return project.ID
}

// TestWorktreeRootResolutionErrorDoesNotSelectFallbackIdentity ensures a
// RuntimeDir failure is returned to the worktree caller rather than silently
// switching storage to <mainRepoRoot>/.evener/worktrees.
func TestWorktreeRootResolutionErrorDoesNotSelectFallbackIdentity(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	missingRoot := filepath.Join(t.TempDir(), "missing-main-checkout")

	project, err := worktree.ResolveProject(s.currentEnv(), missingRoot)
	if err == nil {
		t.Fatal("worktree.ResolveProject returned nil error for an unresolvable project")
	}
	if got, err := s.worktreeRecordsRootForProject("", project); err == nil {
		t.Fatalf("worktreeRecordsRootForProject selected %q for the identity a failed resolution returned", got)
	}
}

// installWorktreeSeams registers test seams for s for the rest of the test.
func installWorktreeSeams(t *testing.T, s *Session, seams worktreeTestSeams) {
	t.Helper()
	s.cfg.testOnly.worktree = seams
}

func TestRollbackFreshDelegateWorktreeUsesCarriedProjectMetadataDir(t *testing.T) {
	t.Parallel()
	root := realTempDirForTest(t)
	stateDir := realTempDirForTest(t)
	s := newSession(t, withDir(root), withConfig(SessionConfig{StateDir: stateDir}))
	project := identifier.Project{ID: "carried-project", CanonicalPath: root}
	lanePath := filepath.Join(realTempDirForTest(t), "alternate-project", "delegate")

	var gotMetaDir string
	installWorktreeSeams(t, s, worktreeTestSeams{
		useControlPolicy: func(*execenv.LocalExecutionEnvironment, string) error { return nil },
		deleteSidecar: func(dir, _ string) error {
			gotMetaDir = dir
			return nil
		},
	})
	s.cfg.testOnly.worktreeGitRunner = func(context.Context, execenv.ExecutionEnvironment) worktree.GitRunner {
		return func(...string) (string, error) { return "", nil }
	}

	s.rollbackFreshDelegateWorktree("delegate", "delegate", lanePath, project)

	want := filepath.Join(stateDir, "worktrees", project.ID, ".meta")
	if gotMetaDir != want {
		t.Fatalf("rollback metadata dir = %q, want carried Project dir %q", gotMetaDir, want)
	}
}

// TestManageWorktreeToolRegisteredRegistryOnlyNonReadOnly asserts spec §2's
// registration shape (mirroring session_init_registry_test.go's registry-tool
// checks): manage_worktree is registered directly on the registry (not part
// of the provider profile's own tool definitions, like update_goal/task_list),
// it is non-read-only (so execToolBatch serializes it, per spec), and it is
// advertised to the model via ToolDefinitions().
func TestManageWorktreeToolRegisteredRegistryOnlyNonReadOnly(t *testing.T) {
	t.Parallel()
	s := newSession(t)

	rt := s.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("registry is missing manage_worktree")
	}
	if rt.ReadOnly {
		t.Error("manage_worktree.ReadOnly = true, want false (list is part of a stateful lifecycle tool)")
	}

	for _, td := range s.profile.ToolDefinitions() {
		if td.Name == "manage_worktree" {
			t.Error("manage_worktree must not be part of the provider profile's tool definitions (registry-only per spec §2)")
		}
	}

	found := false
	for _, td := range s.ToolDefinitions() {
		if td.Name == "manage_worktree" {
			found = true
			break
		}
	}
	if !found {
		t.Error("manage_worktree not advertised in ToolDefinitions()")
	}
}

// TestManageWorktreeToolUnknownOperationErrors asserts the dispatch switch's
// default arm returns a clear error rather than panicking or silently
// no-opping for an operation string outside the enum. All six real
// operations (create/list/switch/exit/remove/prune) landed across Tasks
// 13-16; this now exercises the fallback arm, not a stub.
func TestManageWorktreeToolUnknownOperationErrors(t *testing.T) {
	t.Parallel()
	s := newSession(t)

	rt := s.reg.Get("manage_worktree")
	if rt == nil {
		t.Fatal("registry is missing manage_worktree")
	}
	_, err := rt.Exec(t.Context(), s.currentEnv(), map[string]any{"operation": "bogus"})
	if err == nil {
		t.Fatal("expected an error for an unknown operation, got nil")
	}
}

// TestWorktreeControlEnv_NonLocalEnvErrors is a direct white-box test of
// worktreeControlEnv's own local-execution-environment guard. Every current
// call site (worktreeCreateCore, worktreeControlRun's callers) only reaches
// this function after its OWN worktreeStateSnapshot/currentEnv check already
// confirmed a local env, so the guard here is otherwise unreachable through
// the tool surface — it exists as this function's own contract
// (worktreeControlEnv is usable standalone), verified directly.
func TestWorktreeControlEnv_NonLocalEnvErrors(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	s.mu.Lock()
	s.env = &timeoutEnv{wd: "/tmp"}
	s.mu.Unlock()

	_, err := s.worktreeRuntime().ControlEnv("/tmp")
	if err == nil || err.Error() != "manage_worktree requires a local execution environment" {
		t.Fatalf("worktreeControlEnv with a non-local env: err = %v, want the local-execution-environment error", err)
	}
}

// TestEnterWorktree_NonLocalEnvNoOps is a direct white-box test of
// enterWorktree's own local-execution-environment guard. Every current call
// site (worktreeCreate, worktreeEnterManaged, worktreeSwitchByPath) already
// confirmed a local env before reaching it, so this guard is otherwise
// unreachable through the tool surface — verified directly as this
// function's own standalone contract, mirroring
// TestWorktreeControlEnv_NonLocalEnvErrors above.
func TestEnterWorktree_NonLocalEnvNoOps(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	s.mu.Lock()
	s.env = &timeoutEnv{wd: "/tmp"}
	before := s.worktree.CurrentPath()
	s.mu.Unlock()

	s.enterWorktree("/tmp/somewhere", true)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.worktree.CurrentPath() != before {
		t.Errorf("enterWorktree with a non-local env mutated worktreeCurrentPath: got %q, want unchanged %q", s.worktree.CurrentPath(), before)
	}
}

// TestExitWorktree_NoSavedRestoreEnvReturnsFalse is a direct white-box test
// of exitWorktree's own "nothing to restore" guard. worktreeExit's own
// worktreeStateSnapshot check already filters this case out before ever
// calling exitWorktree, so this guard is otherwise unreachable through the
// tool surface — verified directly as this function's own standalone
// contract: a fresh session that never entered a worktree has no saved
// restore env.
func TestExitWorktree_NoSavedRestoreEnvReturnsFalse(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	root, ok, err := s.exitWorktree()
	if err != nil || ok || root != "" {
		t.Fatalf("exitWorktree with no saved restore env = (%q, %v), want (\"\", false)", root, ok)
	}
}

// TestWorktreeListSummaryLine covers the F4 ergonomics fix: the list result's
// human-readable message must carry a one-line-per-lane summary (name · ahead ·
// dirty · merged), not just a bare count — a live scenario showed a strong
// model ignore the rich entries array and shell out to git log because the
// message alone read as uninformative.
func TestWorktreeListSummaryLine(t *testing.T) {
	t.Parallel()
	entries := []WorktreeListEntry{
		{Name: "untouched-lane", AheadCommits: 0, Dirty: false, Merged: true},
		{Name: "work-lane", AheadCommits: 1, Dirty: false, Merged: false},
	}
	got := worktree.ListSummary(entries, nil)
	for _, want := range []string{"2 managed worktree", "untouched-lane", "work-lane", "0 ahead", "1 ahead"} {
		if !strings.Contains(got, want) {
			t.Fatalf("list summary missing %q\ngot: %s", want, got)
		}
	}
	if worktree.ListSummary(nil, nil) != "0 managed worktree(s)." {
		t.Fatalf("empty summary = %q", worktree.ListSummary(nil, nil))
	}
}

// TestWorktreeListSummaryUnknownState: the summary is the one line a model may
// read instead of the entries array, so an unreadable lane must not be rendered
// with the zero values that read as "empty and clean".
func TestWorktreeListSummaryUnknownState(t *testing.T) {
	t.Parallel()
	got := worktree.ListSummary([]WorktreeListEntry{
		{Name: "unreadable", DirtyUnknown: true, AheadUnknown: true},
	}, nil)
	for _, want := range []string{"ahead unknown", "dirty unknown"} {
		if !strings.Contains(got, want) {
			t.Errorf("summary missing %q\ngot: %s", want, got)
		}
	}
	for _, unwanted := range []string{"0 ahead", "clean"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("summary asserted %q for a lane it could not read\ngot: %s", unwanted, got)
		}
	}
}

// TestSweepDescriptionConveysBulkCleanup covers the F2 ergonomics fix: prune's
// description must convey that it removes lanes with no unmerged work
// (including from finished sessions), not read as a narrow "stale
// registrations" chore — no live run reached for prune under the old wording.
func TestSweepDescriptionConveysBulkCleanup(t *testing.T) {
	t.Parallel()
	desc := tool.DefManageWorktree().Description
	if strings.Contains(desc, "stale worktree registrations") {
		t.Fatal("sweep still described as 'stale worktree registrations' — undersells it")
	}
	if !strings.Contains(desc, "unmerged") {
		t.Fatalf("sweep description should mention it removes lanes with no unmerged work; got: %s", desc)
	}
}
