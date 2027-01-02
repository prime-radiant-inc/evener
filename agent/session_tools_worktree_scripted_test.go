package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
)

func scriptedEnvironmentInfo(env execenv.ExecutionEnvironment, clk clock.Clock) schema.EnvironmentInfo {
	return schema.EnvironmentInfo{
		WorkingDir: env.WorkingDirectory(),
		Platform:   "scripted",
		OSVersion:  "scripted",
		Today:      clk.Now().UTC().Format("2006-01-02"),
	}
}

func TestWorktreeControlRunUsesConfiguredGitRunner(t *testing.T) {
	t.Parallel()

	called := false
	s := newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		testOnly: testConfig{
			skipGitSnapshot: true,
			environmentInfo: scriptedEnvironmentInfo,
			worktreeGitRunner: func(context.Context, execenv.ExecutionEnvironment) worktree.GitRunner {
				called = true
				return func(args ...string) (string, error) {
					if len(args) != 1 || args[0] != "sentinel" {
						t.Fatalf("args = %q, want sentinel", args)
					}
					return "scripted", nil
				}
			},
		},
	}))

	run, _, done, err := s.worktreeRuntime().ControlRun(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("worktreeControlRun: %v", err)
	}
	defer done()
	got, err := run("sentinel")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !called {
		t.Fatal("configured Git runner was not used")
	}
	if got != "scripted" {
		t.Fatalf("output = %q, want scripted", got)
	}
}

func TestSessionUsesConfiguredEnvironmentSnapshot(t *testing.T) {
	t.Parallel()

	called := false
	s := newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		testOnly: testConfig{
			skipGitSnapshot: true,
			environmentInfo: func(env execenv.ExecutionEnvironment, _ clock.Clock) schema.EnvironmentInfo {
				called = true
				return schema.EnvironmentInfo{WorkingDir: env.WorkingDirectory(), Platform: "scripted", OSVersion: "scripted"}
			},
		},
	}))
	if !called {
		t.Fatal("configured environment snapshot was not used")
	}
	if got := s.envInfo.Platform; got != "scripted" {
		t.Fatalf("environment platform = %q, want scripted", got)
	}
}

// scriptedLaneForModel adds one locked managed lane straight through the model,
// bypassing the session, for tests whose subject is the model's own answers.
func scriptedLaneForModel(t *testing.T, g *scriptedWorktreeGit, name, path string) {
	t.Helper()
	if _, err := g.run("worktree", "add", "--lock", "--reason", "scripted", "-b", name, "--", path, "base-sha"); err != nil {
		t.Fatalf("worktree add %q: %v", name, err)
	}
}

// TestScriptedWorktreeGitDerivesDirtinessFromDisk pins the status arm to the
// lane's real contents. It is the assertion a constant clean answer cannot
// satisfy, which is what keeps the arm honest: a model that always reports
// clean lets every dirty-detection assertion on this harness pass regardless of
// what the production predicate does.
func TestScriptedWorktreeGitDerivesDirtinessFromDisk(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	git := newScriptedWorktreeGit(root)
	lane := filepath.Join(root, "lane")
	scriptedLaneForModel(t, git, "feature", lane)

	clean, offending, err := worktree.CleanTree(git.run, lane)
	if err != nil {
		t.Fatalf("CleanTree on fresh lane: %v", err)
	}
	if !clean || len(offending) != 0 {
		t.Fatalf("fresh lane: clean=%v offending=%v, want clean with nothing offending", clean, offending)
	}

	if err := os.MkdirAll(filepath.Join(lane, "sub"), 0o755); err != nil {
		t.Fatalf("mkdir lane subdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(lane, "sub", "work.txt"), []byte("uncommitted"), 0o644); err != nil {
		t.Fatalf("write uncommitted file: %v", err)
	}

	clean, offending, err = worktree.CleanTree(git.run, lane)
	if err != nil {
		t.Fatalf("CleanTree on dirty lane: %v", err)
	}
	if clean {
		t.Fatal("lane holding an uncommitted file reported clean")
	}
	if len(offending) != 1 || offending[0] != "?? sub/work.txt" {
		t.Fatalf("offending = %q, want [\"?? sub/work.txt\"]", offending)
	}
}

// TestScriptedWorktreeGitRefusesUnmodeledMergeVerdicts pins the merged
// predicate's arms to a loud failure. The model has no commit graph, so any
// answer it gave would be a stub of the very verdict the caller is asking
// about, and a merged-outcome assertion would pass without the predicate being
// exercised at all.
func TestScriptedWorktreeGitRefusesUnmodeledMergeVerdicts(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	git := newScriptedWorktreeGit(root)
	lane := filepath.Join(root, "lane")
	scriptedLaneForModel(t, git, "feature", lane)

	if _, err := git.run("merge-base", "--is-ancestor", "base-sha", "base-sha"); err == nil {
		t.Fatal("merge-base --is-ancestor answered a verdict the model does not derive")
	}
	if _, err := git.run("cherry", "base-sha", "base-sha", "base-sha"); err == nil {
		t.Fatal("cherry answered a verdict the model does not derive")
	}

	if _, err := worktree.Merged(git.run, "base-sha", "main", "base-sha"); err == nil {
		t.Fatal("Merged reported an outcome; the model must make the caller fail loudly instead")
	}
}

func TestScriptedWorktreeSessionPreservesLockAndRestoreInvariants(t *testing.T) {
	t.Parallel()
	h := newScriptedWorktreeSession(t)

	first, err := h.exec(map[string]any{"operation": "create", "name": "alpha"})
	if err != nil {
		t.Fatalf("create alpha: %v", err)
	}
	alpha, _ := first["path"].(string)
	h.requireCurrent(t, alpha, true)
	h.requireOwnLock(t, alpha)

	second, err := h.exec(map[string]any{"operation": "create", "name": "beta"})
	if err != nil {
		t.Fatalf("create beta: %v", err)
	}
	beta, _ := second["path"].(string)
	h.requireCurrent(t, beta, true)
	h.requireUnlocked(t, alpha)
	h.requireOwnLock(t, beta)

	if _, err := h.exec(map[string]any{"operation": "switch", "name": "alpha"}); err != nil {
		t.Fatalf("switch alpha: %v", err)
	}
	h.requireCurrent(t, alpha, true)
	h.requireOwnLock(t, alpha)
	h.requireUnlocked(t, beta)

	if _, err := h.exec(map[string]any{"operation": "exit"}); err != nil {
		t.Fatalf("exit: %v", err)
	}
	h.requireAtRoot(t)
	h.requireUnlocked(t, alpha)

	h.setLock(beta, "evener:foreign-session")
	before := h.s.currentEnv().WorkingDirectory()
	if _, err := h.exec(map[string]any{"operation": "switch", "name": "beta"}); err == nil {
		t.Fatal("switch to a foreign-locked worktree succeeded")
	}
	if got := h.s.currentEnv().WorkingDirectory(); got != before {
		t.Fatalf("foreign-lock refusal moved the session to %q, want %q", got, before)
	}
	h.requireForeignLock(t, beta, "evener:foreign-session")
}

// scriptedWorktreeSession drives a real Session through its registered
// manage_worktree tool while scriptedWorktreeGit replaces only Git's external
// command boundary. Files under t.TempDir are deliberate: the production
// worktree orchestration owns sidecars and .git pointer files through os.*, so
// keeping that layer real exercises the same persistence and structural-root
// paths without a host Git process.
type scriptedWorktreeSession struct {
	t    *testing.T
	s    *Session
	git  *scriptedWorktreeGit
	root string
}

func newScriptedWorktreeSession(t *testing.T) *scriptedWorktreeSession {
	t.Helper()
	root := scriptedCanonicalDir(t, t.TempDir())
	stateDir := scriptedCanonicalDir(t, t.TempDir())
	if err := os.MkdirAll(filepath.Join(root, ".git", "worktrees"), 0o755); err != nil {
		t.Fatalf("create scripted main git dir: %v", err)
	}

	git := newScriptedWorktreeGit(root)
	cfg := SessionConfig{
		MaxSubagentDepth: 1,
		StateDir:         stateDir,
		clock:            agenttest.NewFakeClock(),
		testOnly: testConfig{
			skipGitSnapshot:             true,
			minimalSystemPrompt:         true,
			minimalWorktreeToolRegistry: true,
			noSyncJobStore:              true,
			worktreeGitRunner: func(context.Context, execenv.ExecutionEnvironment) worktree.GitRunner {
				return git.run
			},
			environmentInfo: scriptedEnvironmentInfo,
		},
	}
	s := newSession(t, withDir(root), withConfig(cfg))
	return &scriptedWorktreeSession{t: t, s: s, git: git, root: root}
}

func scriptedCanonicalDir(t *testing.T, path string) string {
	t.Helper()
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", path, err)
	}
	return filepath.Clean(canonical)
}

func (h *scriptedWorktreeSession) exec(args map[string]any) (map[string]any, error) {
	h.t.Helper()
	rt := h.s.reg.Get("manage_worktree")
	if rt == nil || rt.Exec == nil {
		h.t.Fatal("manage_worktree is not registered with an executor")
	}
	out, err := rt.Exec(context.Background(), h.s.currentEnv(), args)
	if err != nil {
		return nil, err
	}
	result, ok := out.(map[string]any)
	if !ok {
		h.t.Fatalf("manage_worktree result is %T, want map[string]any", out)
	}
	return result, nil
}

func (h *scriptedWorktreeSession) requireCurrent(t *testing.T, path string, managed bool) {
	t.Helper()
	if got := h.s.currentEnv().WorkingDirectory(); got != path {
		t.Fatalf("current working directory = %q, want %q", got, path)
	}
	h.s.mu.Lock()
	current, gotManaged := h.s.worktree.CurrentPath(), h.s.worktree.CurrentManaged()
	h.s.mu.Unlock()
	if current != path || gotManaged != managed {
		t.Fatalf("session worktree state = (%q, %v), want (%q, %v)", current, gotManaged, path, managed)
	}
}

func (h *scriptedWorktreeSession) requireAtRoot(t *testing.T) {
	t.Helper()
	if got := h.s.currentEnv().WorkingDirectory(); got != h.root {
		t.Fatalf("current working directory = %q, want root %q", got, h.root)
	}
	h.s.mu.Lock()
	current, restore := h.s.worktree.CurrentPath(), h.s.worktree.RestoreEnv()
	h.s.mu.Unlock()
	if current != "" || restore != nil {
		t.Fatalf("session did not clear worktree restore state: current=%q restore=%v", current, restore)
	}
}

func (h *scriptedWorktreeSession) requireOwnLock(t *testing.T, path string) {
	t.Helper()
	entry := h.git.entry(path)
	if entry == nil {
		t.Fatalf("no scripted Git entry for %q", path)
	}
	want := worktree.FormatSessionMarker(h.s.id)
	if entry.lockReason != want {
		t.Fatalf("lock for %q = %q, want own marker %q", path, entry.lockReason, want)
	}
}

func (h *scriptedWorktreeSession) requireUnlocked(t *testing.T, path string) {
	t.Helper()
	entry := h.git.entry(path)
	if entry == nil {
		t.Fatalf("no scripted Git entry for %q", path)
	}
	if entry.lockReason != "" {
		t.Fatalf("lock for %q = %q, want unlocked", path, entry.lockReason)
	}
}

func (h *scriptedWorktreeSession) requireForeignLock(t *testing.T, path, reason string) {
	t.Helper()
	entry := h.git.entry(path)
	if entry == nil || entry.lockReason != reason {
		got := ""
		if entry != nil {
			got = entry.lockReason
		}
		t.Fatalf("lock for %q = %q, want foreign reason %q", path, got, reason)
	}
}

func (h *scriptedWorktreeSession) setLock(path, reason string) {
	h.t.Helper()
	entry := h.git.entry(path)
	if entry == nil {
		h.t.Fatalf("no scripted Git entry for %q", path)
	}
	entry.lockReason = reason
}

type scriptedWorktreeEntry struct {
	path       string
	branch     string
	head       string
	lockReason string
	managed    bool
}

// scriptedWorktreeGit is a deliberately small semantic model of the Git
// commands reached by the create/switch/exit/list lifecycle. Unsupported
// argv fail loudly so adding a new production command cannot silently turn the
// harness into a permissive mock.
type scriptedWorktreeGit struct {
	// mu serializes run so concurrent callers see a consistent model: a
	// session's close can sweep lane residue while an op it refused is still
	// rolling its own git changes back. Real git does not queue the loser of
	// such an overlap — it fails it with a lock-exists error — so this is a
	// stand-in for that exclusion, not a model of it.
	mu          sync.Mutex
	root        string
	branches    map[string]string
	entries     map[string]*scriptedWorktreeEntry
	calls       [][]string
	failNextAdd bool
}

func newScriptedWorktreeGit(root string) *scriptedWorktreeGit {
	return &scriptedWorktreeGit{
		root:     root,
		branches: map[string]string{"main": "base-sha"},
		entries:  make(map[string]*scriptedWorktreeEntry),
	}
}

func (g *scriptedWorktreeGit) entry(path string) *scriptedWorktreeEntry {
	return g.entries[filepath.Clean(path)]
}

func (g *scriptedWorktreeGit) run(args ...string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = append(g.calls, append([]string(nil), args...))

	switch {
	case scriptedArgs(args, "version"):
		return "git version 2.45.0\n", nil
	case len(args) == 3 && args[0] == "check-ref-format" && args[1] == "--branch":
		// Only evener's own ValidateName is modeled here. Git's additional
		// reserved-name rules (HEAD, "@", ".lock" suffixes, …) are NOT modeled:
		// a test that exists to prove real git rejects such a name must use the
		// real-git harness, or it would be asserting against this fake's
		// hardcoding rather than against git.
		if worktree.ValidateName(args[2]) != nil {
			return "", fmt.Errorf("scripted git: invalid branch %q", args[2])
		}
		return "", nil
	case len(args) == 4 && args[0] == "show-ref" && args[1] == "--verify" && args[2] == "--quiet":
		name := strings.TrimPrefix(args[3], "refs/heads/")
		if _, ok := g.branches[name]; !ok {
			return "", fmt.Errorf("scripted git: branch %q does not exist", name)
		}
		return "", nil
	case len(args) >= 2 && args[0] == "worktree":
		return g.runWorktree(args)
	case len(args) >= 3 && args[0] == "-C":
		return g.runAtPath(args)
	case len(args) == 3 && args[0] == "rev-parse" && args[1] == "--verify":
		return g.resolveRef(args[2])
	case len(args) == 2 && args[0] == "rev-parse":
		// Bare `rev-parse <ref>`: the form used to read a branch tip whose
		// worktree is already gone. Resolution is the same as --verify.
		return g.resolveRef(args[1])
	case len(args) == 3 && args[0] == "for-each-ref":
		return g.forEachRef(args[2]), nil
	case len(args) == 4 && args[0] == "merge-base" && args[1] == "--is-ancestor",
		len(args) == 4 && args[0] == "cherry":
		// Ancestry and patch-equivalence are verdicts over a commit graph the
		// model does not have. An unconditional success here reads as "merged"
		// for every lane, which satisfies a merged-outcome assertion without
		// the production predicate being exercised.
		return "", scriptedUnmodeledVerdict(args)
	case len(args) == 3 && args[0] == "branch" && args[1] == "-D":
		if args[2] == "main" {
			return "", errors.New("scripted git: refusing to delete main")
		}
		if _, ok := g.branches[args[2]]; !ok {
			return "", fmt.Errorf("scripted git: branch %q does not exist", args[2])
		}
		delete(g.branches, args[2])
		return "", nil
	default:
		return "", fmt.Errorf("scripted git: unsupported argv %q", args)
	}
}

// scriptedUnmodeledVerdict reports a command whose answer is a git verdict the
// model has no state to derive — merge state or working-tree dirtiness. It
// errors instead of answering so an assertion that depends on the verdict
// fails loudly, per docs/developing-evener/testing.md's rule that the model never stubs the
// specific answer an assertion is looking for.
// sawCommand reports whether any recorded argv starts with prefix.
func (g *scriptedWorktreeGit) sawCommand(prefix ...string) bool {
	for _, call := range g.calls {
		if len(call) < len(prefix) {
			continue
		}
		if scriptedArgs(call[:len(prefix)], prefix...) {
			return true
		}
	}
	return false
}

func scriptedUnmodeledVerdict(args []string) error {
	return fmt.Errorf("scripted git: %q is a verdict the model does not derive; assert it on the real-git harness", args)
}

func scriptedArgs(got []string, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range want {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func (g *scriptedWorktreeGit) runWorktree(args []string) (string, error) {
	if scriptedArgs(args, "worktree", "list", "--porcelain") {
		return g.porcelain(), nil
	}
	if len(args) == 10 && args[1] == "add" && args[2] == "--lock" && args[3] == "--reason" && args[5] == "-b" && args[7] == "--" {
		return g.add(args[4], args[6], args[8], args[9])
	}
	if len(args) == 5 && args[1] == "lock" && args[2] == "--reason" {
		entry := g.entry(args[4])
		if entry == nil {
			return "", fmt.Errorf("scripted git: lock target %q does not exist", args[4])
		}
		// Not modeled: real git refuses to lock an already-locked worktree
		// ("already locked"); this overwrites the reason. No test relies on
		// the refusal, and one that needs it must use the real-git harness.
		entry.lockReason = args[3]
		return "", nil
	}
	if len(args) == 3 && args[1] == "unlock" {
		entry := g.entry(args[2])
		if entry == nil {
			return "", fmt.Errorf("scripted git: unlock target %q does not exist", args[2])
		}
		entry.lockReason = ""
		return "", nil
	}
	if len(args) >= 4 && args[1] == "remove" {
		path := filepath.Clean(args[len(args)-1])
		if _, ok := g.entries[path]; !ok {
			return "", fmt.Errorf("scripted git: remove target %q does not exist", path)
		}
		if err := os.RemoveAll(path); err != nil {
			return "", err
		}
		delete(g.entries, path)
		return "", nil
	}
	if scriptedArgs(args, "worktree", "prune") {
		return "", nil
	}
	return "", fmt.Errorf("scripted git: unsupported worktree argv %q", args)
}

func (g *scriptedWorktreeGit) add(lockReason, name, path, baseSHA string) (string, error) {
	if g.failNextAdd {
		g.failNextAdd = false
		return "", errors.New("scripted git: injected worktree add failure")
	}
	path = filepath.Clean(path)
	if _, exists := g.branches[name]; exists {
		return "", fmt.Errorf("scripted git: branch %q already exists", name)
	}
	if _, exists := g.entries[path]; exists {
		return "", fmt.Errorf("scripted git: worktree %q already exists", path)
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		return "", err
	}
	id := strings.NewReplacer("/", "-", "\\", "-").Replace(name)
	gitDir := filepath.Join(g.root, ".git", "worktrees", id)
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(path, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o644); err != nil {
		return "", err
	}
	// The entry points back at its worktree, as git writes it.
	if err := os.WriteFile(filepath.Join(gitDir, "gitdir"), []byte(filepath.Join(path, ".git")+"\n"), 0o644); err != nil {
		return "", err
	}
	g.branches[name] = baseSHA
	g.entries[path] = &scriptedWorktreeEntry{path: path, branch: name, head: baseSHA, lockReason: lockReason, managed: true}
	return "", nil
}

func (g *scriptedWorktreeGit) runAtPath(args []string) (string, error) {
	path := filepath.Clean(args[1])
	branch, head, ok := g.pathState(path)
	if !ok {
		return "", fmt.Errorf("scripted git: path %q is not a worktree", path)
	}

	switch {
	case len(args) == 6 && args[2] == "rev-parse" && args[3] == "--verify" && args[4] == "--quiet":
		return g.resolveAtPath(path, strings.TrimSuffix(args[5], "^{commit}"))
	case len(args) == 4 && args[2] == "rev-parse" && args[3] == "HEAD":
		return head + "\n", nil
	case len(args) == 6 && args[2] == "symbolic-ref" && args[3] == "--quiet" && args[4] == "--short" && args[5] == "HEAD":
		return branch + "\n", nil
	case len(args) == 5 && args[2] == "status" && args[3] == "--porcelain=v1" && args[4] == "--untracked-files=all":
		return g.porcelainStatus(path)
	case len(args) == 5 && args[2] == "rev-list" && args[3] == "--count":
		return "", scriptedUnmodeledVerdict(args)
	default:
		return "", fmt.Errorf("scripted git: unsupported -C argv %q", args)
	}
}

// porcelainStatus derives the porcelain status of a worktree from its real
// directory: the model never commits, so every file present other than git's
// own `.git` pointer is untracked. Dirtiness is read from state the model
// actually has instead of being answered with a constant clean, so a test that
// writes a file into a lane now gets a genuinely dirty verdict.
//
// Only untracked files are derived. Modified and staged tracked files remain
// unmodeled — an assertion that needs either belongs on the real-git harness.
func (g *scriptedWorktreeGit) porcelainStatus(path string) (string, error) {
	var lines []string
	err := filepath.WalkDir(path, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != path && d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == ".git" && filepath.Dir(p) == path {
			return nil
		}
		rel, relErr := filepath.Rel(path, p)
		if relErr != nil {
			return relErr
		}
		lines = append(lines, "?? "+filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("scripted git: status %s: %w", path, err)
	}
	if len(lines) == 0 {
		return "", nil
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n") + "\n", nil
}

func (g *scriptedWorktreeGit) pathState(path string) (branch, head string, ok bool) {
	if path == g.root {
		return "main", g.branches["main"], true
	}
	entry := g.entry(path)
	if entry == nil {
		return "", "", false
	}
	return entry.branch, entry.head, true
}

func (g *scriptedWorktreeGit) resolveAtPath(path, ref string) (string, error) {
	_, head, ok := g.pathState(path)
	if !ok {
		return "", fmt.Errorf("scripted git: unknown path %q", path)
	}
	if ref == "HEAD" {
		return head + "\n", nil
	}
	return g.resolveRef(ref)
}

func (g *scriptedWorktreeGit) resolveRef(ref string) (string, error) {
	ref = strings.TrimPrefix(ref, "refs/heads/")
	if sha, ok := g.branches[ref]; ok {
		return sha + "\n", nil
	}
	if ref == "base-sha" {
		return ref + "\n", nil
	}
	return "", fmt.Errorf("scripted git: ref %q does not exist", ref)
}

// forEachRef answers the pattern forms evener reaches: an exact refs/heads/<name>
// (the branch-existence probe) from the model's own ref set. Remote-tracking
// patterns are not modeled and match nothing.
func (g *scriptedWorktreeGit) forEachRef(pattern string) string {
	name, ok := strings.CutPrefix(pattern, "refs/heads/")
	if !ok {
		return ""
	}
	if _, exists := g.branches[name]; exists {
		return "refs/heads/" + name + "\n"
	}
	return ""
}

func (g *scriptedWorktreeGit) porcelain() string {
	paths := make([]string, 0, len(g.entries))
	for path := range g.entries {
		paths = append(paths, path)
	}
	slices.Sort(paths)

	var b strings.Builder
	b.WriteString("worktree ")
	b.WriteString(g.root)
	b.WriteString("\nHEAD ")
	b.WriteString(g.branches["main"])
	b.WriteString("\nbranch refs/heads/main\n\n")
	for _, path := range paths {
		entry := g.entries[path]
		b.WriteString("worktree ")
		b.WriteString(entry.path)
		b.WriteString("\nHEAD ")
		b.WriteString(entry.head)
		b.WriteString("\nbranch refs/heads/")
		b.WriteString(entry.branch)
		b.WriteByte('\n')
		if entry.lockReason != "" {
			b.WriteString("locked ")
			b.WriteString(entry.lockReason)
			b.WriteByte('\n')
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func (h *scriptedWorktreeSession) managedPath(name string) string {
	return filepath.Join(h.s.currentStateDir(), "worktrees", resolvedProjectID(h.t, h.s.currentEnv(), h.root), filepath.FromSlash(name))
}

func (h *scriptedWorktreeSession) metaDir() string {
	return worktree.MetaDir(filepath.Dir(h.managedPath("placeholder")))
}

func (h *scriptedWorktreeSession) addExternal(name string) string {
	h.t.Helper()
	path := filepath.Join(h.root, "external-"+name)
	if h.git.entry(path) != nil {
		return path
	}
	if _, exists := h.git.branches[name]; exists {
		h.t.Fatalf("scripted external branch %q already exists", name)
	}
	if err := os.MkdirAll(path, 0o755); err != nil {
		h.t.Fatalf("create external worktree %q: %v", path, err)
	}
	gitDir := filepath.Join(h.root, ".git", "worktrees", "external-"+name)
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		h.t.Fatalf("create external git dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(path, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o644); err != nil {
		h.t.Fatalf("write external .git pointer: %v", err)
	}
	h.git.branches[name] = "base-sha"
	h.git.entries[filepath.Clean(path)] = &scriptedWorktreeEntry{
		path: filepath.Clean(path), branch: name, head: "base-sha", managed: false,
	}
	return filepath.Clean(path)
}

func (h *scriptedWorktreeSession) hasRestoreEnv() bool {
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	return h.s.worktree.RestoreEnv() != nil
}

func (h *scriptedWorktreeSession) exitToRoot(t *testing.T) {
	t.Helper()
	if !h.hasRestoreEnv() {
		h.requireAtRoot(t)
		return
	}
	if _, err := h.exec(map[string]any{"operation": "exit"}); err != nil {
		t.Fatalf("exit to root: %v", err)
	}
	h.requireAtRoot(t)
}

func (h *scriptedWorktreeSession) requireNoSidecar(t *testing.T, name string) {
	t.Helper()
	if _, err := worktree.ReadSidecar(h.metaDir(), name); !os.IsNotExist(err) {
		t.Fatalf("sidecar %q survived an aborted create: %v", name, err)
	}
}

func scriptedCreate(t *testing.T, h *scriptedWorktreeSession, name string) string {
	t.Helper()
	out, err := h.exec(map[string]any{"operation": "create", "name": name})
	if err != nil {
		t.Fatalf("create %q: %v", name, err)
	}
	path, ok := out["path"].(string)
	if !ok || path == "" {
		t.Fatalf("create %q path = %#v", name, out["path"])
	}
	if out["branch"] != name {
		t.Fatalf("create %q branch = %#v", name, out["branch"])
	}
	return path
}

type worktreeFaultMergeMode uint8

const (
	worktreeFaultMerged worktreeFaultMergeMode = iota
	worktreeFaultUnmerged
	worktreeFaultCherry
	worktreeFaultMergeError
)

type worktreeFaults struct {
	git *scriptedWorktreeGit

	dirty       map[string]string
	statusErr   map[string]error
	headErr     map[string]error
	ahead       map[string]string
	deleteErr   map[string]error
	lockErr     map[string]error
	unlockErr   map[string]error
	removeErr   map[string]error
	refErr      map[string]error
	checkRefErr map[string]error
	versionErr  error

	symbolicRefErr map[string]error
	pruneErr       error

	listErr    error
	listAppend string
	mergeMode  worktreeFaultMergeMode
}

func newWorktreeFaultSession(t *testing.T) (*scriptedWorktreeSession, *worktreeFaults) {
	t.Helper()
	h := newScriptedWorktreeSession(t)
	faults := &worktreeFaults{
		git:         h.git,
		dirty:       make(map[string]string),
		statusErr:   make(map[string]error),
		headErr:     make(map[string]error),
		ahead:       make(map[string]string),
		deleteErr:   make(map[string]error),
		lockErr:     make(map[string]error),
		unlockErr:   make(map[string]error),
		removeErr:   make(map[string]error),
		refErr:      make(map[string]error),
		checkRefErr: make(map[string]error),

		symbolicRefErr: make(map[string]error),
	}
	h.s.cfg.testOnly.worktreeGitRunner = func(context.Context, execenv.ExecutionEnvironment) worktree.GitRunner {
		return faults.run
	}
	return h, faults
}

func (f *worktreeFaults) run(args ...string) (string, error) {
	if scriptedArgs(args, "version") && f.versionErr != nil {
		f.record(args)
		return "", f.versionErr
	}
	if len(args) == 3 && args[0] == "check-ref-format" && args[1] == "--branch" {
		if err := f.checkRefErr[args[2]]; err != nil {
			f.record(args)
			return "", err
		}
	}
	if scriptedArgs(args, "worktree", "list", "--porcelain") {
		f.record(args)
		if f.listErr != nil {
			return "", f.listErr
		}
		return f.git.porcelain() + f.listAppend, nil
	}
	if len(args) >= 4 && args[0] == "worktree" && args[1] == "remove" {
		path := filepath.Clean(args[len(args)-1])
		if err := f.removeErr[path]; err != nil {
			f.record(args)
			return "", err
		}
	}
	if scriptedArgs(args, "worktree", "prune") && f.pruneErr != nil {
		f.record(args)
		return "", f.pruneErr
	}
	if len(args) == 5 && args[0] == "worktree" && args[1] == "lock" && args[2] == "--reason" {
		path := filepath.Clean(args[4])
		if err := f.lockErr[path]; err != nil {
			f.record(args)
			return "", err
		}
	}
	if len(args) == 3 && args[0] == "worktree" && args[1] == "unlock" {
		path := filepath.Clean(args[2])
		if err := f.unlockErr[path]; err != nil {
			f.record(args)
			return "", err
		}
	}
	if len(args) == 3 && args[0] == "branch" && args[1] == "-D" {
		if err := f.deleteErr[args[2]]; err != nil {
			f.record(args)
			return "", err
		}
	}
	if len(args) == 3 && args[0] == "rev-parse" && args[1] == "--verify" {
		name := strings.TrimPrefix(args[2], "refs/heads/")
		if err := f.refErr[name]; err != nil {
			f.record(args)
			return "", err
		}
	}
	if len(args) >= 4 && args[0] == "-C" {
		path := filepath.Clean(args[1])
		if len(args) == 6 && args[2] == "symbolic-ref" && args[3] == "--quiet" && args[4] == "--short" && args[5] == "HEAD" {
			if err := f.symbolicRefErr[path]; err != nil {
				f.record(args)
				return "", err
			}
		}
		if len(args) == 5 && args[2] == "status" && args[3] == "--porcelain=v1" && args[4] == "--untracked-files=all" {
			if err := f.statusErr[path]; err != nil {
				f.record(args)
				return "", err
			}
			if out, ok := f.dirty[path]; ok {
				f.record(args)
				return out, nil
			}
		}
		if len(args) == 4 && args[2] == "rev-parse" && args[3] == "HEAD" {
			if err := f.headErr[path]; err != nil {
				f.record(args)
				return "", err
			}
		}
		if len(args) == 5 && args[2] == "rev-list" && args[3] == "--count" {
			if out, ok := f.ahead[path]; ok {
				f.record(args)
				return out, nil
			}
		}
	}
	if len(args) == 4 && args[0] == "merge-base" && args[1] == "--is-ancestor" {
		switch f.mergeMode {
		case worktreeFaultUnmerged, worktreeFaultCherry:
			f.record(args)
			return "", scriptedGitExitError("not an ancestor")
		case worktreeFaultMergeError:
			f.record(args)
			return "", errors.New("scripted merge-base failure")
		default: // worktreeFaultMerged: an ancestor, the pre-bc1e4a064 unconditional
			// answer this zero-value mode's name promises. bc1e4a064 hardened the
			// raw scripted model to refuse this verdict outright ("no test reaches
			// them today"), so a caller that falls through to it now gets an
			// unmodeled-verdict error instead of the merged result this mode
			// exists to script.
			f.record(args)
			return "", nil
		}
	}
	if len(args) == 4 && args[0] == "cherry" {
		switch f.mergeMode {
		case worktreeFaultUnmerged:
			f.record(args)
			return "+ unmatched\n", nil
		case worktreeFaultCherry:
			f.record(args)
			return "- equivalent\n", nil
		case worktreeFaultMergeError:
			f.record(args)
			return "", errors.New("scripted cherry failure")
		default: // worktreeFaultMerged: same pre-bc1e4a064 unconditional answer.
			f.record(args)
			return "", nil
		}
	}
	return f.git.run(args...)
}

func (f *worktreeFaults) record(args []string) {
	f.git.calls = append(f.git.calls, append([]string(nil), args...))
}

func worktreeFaultWriteSidecar(t *testing.T, h *scriptedWorktreeSession, name, base string, removed bool, tipAtRemoval string, old bool) {
	t.Helper()
	metaDir := h.metaDir()
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatalf("mkdir sidecar metadata: %v", err)
	}
	sc := worktree.Sidecar{
		Name:            name,
		Branch:          name,
		BaseSHA:         base,
		MergeTarget:     "main",
		OriginalRoot:    h.root,
		CreatorSession:  h.s.id,
		WorktreeRemoved: removed,
		TipSHAAtRemoval: tipAtRemoval,
		CreatedAt:       "2026-01-01T00:00:00Z",
	}
	if err := worktree.WriteSidecarExcl(metaDir, name, sc); err != nil {
		t.Fatalf("write sidecar %q: %v", name, err)
	}
	if old {
		path := filepath.Join(metaDir, worktree.EncodeSidecarName(name)+".json")
		then := time.Now().Add(-worktree.ReconcileGrace - time.Second)
		if err := os.Chtimes(path, then, then); err != nil {
			t.Fatalf("age sidecar %q: %v", name, err)
		}
	}
}

func worktreeFaultEntries(t *testing.T, out map[string]any, key string) []map[string]any {
	t.Helper()
	entries, ok := out[key].([]map[string]any)
	if !ok {
		t.Fatalf("%s entries = %T, want []map[string]any", key, out[key])
	}
	return entries
}

func worktreeFaultEntryHas(entries []map[string]any, name, reasonPart string) bool {
	for _, entry := range entries {
		if entry["name"] != name {
			continue
		}
		return reasonPart == "" || strings.Contains(fmt.Sprint(entry["reason"]), reasonPart)
	}
	return false
}

// scriptedLaneRepo is the delegate-lane counterpart to wtRepo: the same session
// orchestration and the same on-disk sidecars and .git pointer files, with
// scriptedWorktreeGit standing in for the git binary.
//
// WHEN TO USE THIS instead of newWorktreeRepo: only for a test whose subject is
// evener's own decision-making — which refusal rung fires, what event is emitted,
// what evener wrote to its own metadata, control flow. A test whose subject is
// git's observable behavior (real registry effects, real ancestry or dirty
// detection, real porcelain output, real ref rules) MUST use the real-git
// wtRepo harness, or it would be asserting against the model in
// session_tools_worktree_scripted_test.go rather than against git. See
// docs/developing-evener/testing.md.
//
// The saving is large enough to matter: a real-git lane test averages ~1.2s and
// spawns ~14 git subprocesses; a scripted one runs in ~0.04s.
type scriptedLaneRepo struct {
	t        *testing.T
	s        *Session
	git      *scriptedWorktreeGit
	mainRoot string
	stateDir string
	clock    *agenttest.FakeClock
}

// newScriptedLaneRepo builds a session whose worktree git boundary is scripted,
// rooted at a real temp directory so sidecar and .git-pointer persistence stays
// real. cfgFns may adjust the SessionConfig before the session is built.
func newScriptedLaneRepo(t *testing.T) *scriptedLaneRepo {
	t.Helper()
	return newScriptedLaneRepoWithClock(t, agenttest.NewFakeClock())
}

// newScriptedLaneRepoWithClock is newScriptedLaneRepo with a caller-owned fake
// clock, for tests that advance time to fire a lane timer.
func newScriptedLaneRepoWithClock(t *testing.T, clk *agenttest.FakeClock) *scriptedLaneRepo {
	t.Helper()
	cfg := worktreeTestSessionConfig()
	cfg.clock = clk
	return newScriptedLaneRepoWithConfig(t, cfg)
}

// newScriptedLaneRepoWithConfig builds the session from a caller-supplied config,
// overlaying only what the scripted boundary requires. A caller that needs a
// specific spawn parentage or clock sets it on cfg.
func newScriptedLaneRepoWithConfig(t *testing.T, cfg SessionConfig) *scriptedLaneRepo {
	t.Helper()
	root := scriptedCanonicalDir(t, t.TempDir())
	stateDir := scriptedCanonicalDir(t, t.TempDir())
	for _, dir := range []string{"worktrees", "objects", "refs"} {
		if err := os.MkdirAll(filepath.Join(root, ".git", dir), 0o755); err != nil {
			t.Fatalf("create scripted main git dir: %v", err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatalf("create scripted main git dir: %v", err)
	}

	git := newScriptedWorktreeGit(root)
	cfg.StateDir = stateDir
	if cfg.MaxSubagentDepth == 0 {
		cfg.MaxSubagentDepth = 1
	}
	cfg.testOnly.skipGitSnapshot = true
	cfg.testOnly.minimalSystemPrompt = true
	cfg.testOnly.noSyncJobStore = true
	cfg.testOnly.environmentInfo = scriptedEnvironmentInfo
	cfg.testOnly.worktreeGitRunner = func(context.Context, execenv.ExecutionEnvironment) worktree.GitRunner {
		return git.run
	}

	s := newSession(t, withDir(root), withConfig(cfg))
	s.stateDir = stateDir
	s.mu.Lock()
	s.worktree.SetGitVersionOK(true)
	s.mu.Unlock()

	clock, _ := cfg.clock.(*agenttest.FakeClock)
	return &scriptedLaneRepo{t: t, s: s, git: git, mainRoot: root, stateDir: stateDir, clock: clock}
}

// laneLocked reports the scripted registry's lock state for path, matching
// wtRepo.laneLocked's signature so a converted test body needs no edit.
func (r *scriptedLaneRepo) laneLocked(t *testing.T, path string) (present, locked bool, reason string) {
	t.Helper()
	entry := r.git.entry(path)
	if entry == nil {
		return false, false, ""
	}
	return true, entry.lockReason != "", entry.lockReason
}

// lanePresent reports whether the scripted registry still has an entry.
func (r *scriptedLaneRepo) lanePresent(path string) bool {
	return r.git.entry(path) != nil
}

// branchExists reports whether the scripted branch set still carries name.
func (r *scriptedLaneRepo) branchExists(t *testing.T, name string) bool {
	t.Helper()
	_, ok := r.git.branches[name]
	return ok
}

// unlockLane releases a lane's lock directly, standing in for the foreign
// session's close-time unlock that leaves the lane as residue.
func (r *scriptedLaneRepo) unlockLane(t *testing.T, path string) {
	t.Helper()
	entry := r.git.entry(path)
	if entry == nil {
		t.Fatalf("no scripted entry for %q", path)
	}
	entry.lockReason = ""
}

// setLaneLock forces a lane's lock reason, for seeding a foreign or bare lock.
func (r *scriptedLaneRepo) setLaneLock(t *testing.T, path, reason string) {
	t.Helper()
	entry := r.git.entry(path)
	if entry == nil {
		t.Fatalf("no scripted entry for %q", path)
	}
	entry.lockReason = reason
}

// removeLane deregisters a lane and deletes its directory, standing in for
// `git worktree remove --force`.
func (r *scriptedLaneRepo) removeLane(t *testing.T, path string) {
	t.Helper()
	if _, err := r.git.run("worktree", "remove", "--force", "--", path); err != nil {
		t.Fatalf("scripted worktree remove %q: %v", path, err)
	}
}

// failLockRunner makes `worktree lock` fail while the returned flag is set,
// wrapping the scripted runner rather than real git. The returned observer reads
// lane state under the same mutex the boundary holds, which a test driving a
// retry TIMER must use instead of reading the model directly — see
// serializeGitAccess for why.
func (r *scriptedLaneRepo) failLockRunner() (*atomic.Bool, *scriptedLaneObserver) {
	var fail atomic.Bool
	obs := &scriptedLaneObserver{r: r}
	r.s.cfg.testOnly.worktreeGitRunner = func(context.Context, execenv.ExecutionEnvironment) worktree.GitRunner {
		return func(args ...string) (string, error) {
			obs.mu.Lock()
			defer obs.mu.Unlock()
			if fail.Load() && len(args) >= 2 && args[0] == "worktree" && args[1] == "lock" {
				return "", errors.New("injected worktree lock failure")
			}
			return r.git.run(args...)
		}
	}
	return &fail, obs
}

// laneMetaDir is the records directory holding the record of a lane that has one.
func laneMetaDir(t *testing.T, s *Session, name, lanePath string) string {
	t.Helper()
	metaDir, _, err := worktree.LaneRecord(s.currentStateDir(), name, lanePath)
	if err != nil {
		t.Fatalf("laneRecord(%s, %s): %v", name, lanePath, err)
	}
	return metaDir
}

// ageBeyondGrace backdates a lane's sidecar mtime past laneGrace, so a residue
// sweep considers it collectible. The sidecar is evener's own metadata and stays a
// real file under the scripted boundary; lanePath locates it the same way
// production does.
func (r *scriptedLaneRepo) ageBeyondGrace(t *testing.T, delegateID, lanePath string) {
	t.Helper()
	ageSidecar(t, laneMetaDir(t, r.s, delegateID, lanePath), delegateID, laneGrace+time.Minute)
}

// stableDisposalClosurePresent reads the stable resumability closure for
// delegateID under the scripted boundary.
func (r *scriptedLaneRepo) stableDisposalClosurePresent(t *testing.T, delegateID string) bool {
	t.Helper()
	return r.wt().stableDisposalClosurePresent(t, delegateID)
}

// wrapRunner interposes mw in front of the session's worktree git runner, so a
// test can inject a git-level failure the scripted model does not itself model
// (git refusing to remove a dirty worktree, or to lock an already-locked one).
// mw receives the next runner in the chain, so wraps compose.
func (r *scriptedLaneRepo) wrapRunner(mw func(next worktree.GitRunner, args []string) (string, error)) {
	inner := r.s.cfg.testOnly.worktreeGitRunner
	r.s.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
		next := inner(ctx, env)
		return func(args ...string) (string, error) { return mw(next, args) }
	}
}

// seedIsolationLane creates a stable-controller lane descriptor and lifecycle
// through the real production path under the scripted git boundary.
func (r *scriptedLaneRepo) seedIsolationLane(t *testing.T) (delegateID, lanePath string) {
	t.Helper()
	delegateID, lanePath, _ = r.wt().seedStableIsolationLane(t)
	return delegateID, lanePath
}

// wt exposes the scripted session through wtRepo, so the shared manage_worktree
// operation drivers (create, switchOp, exitOp, removeOp, sweepOp, listOp) and
// path helpers (managedPath, canonicalMain, metaDir) drive it unchanged. head is
// the scripted model's main tip, the SHA every lane is based on.
func (r *scriptedLaneRepo) wt() *wtRepo {
	return &wtRepo{s: r.s, mainRoot: r.mainRoot, stateDir: r.stateDir, head: r.git.branches["main"]}
}

// sessionAt builds an additional session over the SAME scripted git boundary,
// main repo and state dir, rooted at dir: a second session for a cross-session
// guard, or a session launched directly inside a lane (which therefore has no
// saved restore env).
func (r *scriptedLaneRepo) sessionAt(t *testing.T, dir string) *scriptedLaneRepo {
	t.Helper()
	cfg := worktreeTestSessionConfig()
	cfg.StateDir = r.stateDir
	cfg.clock = r.s.cfg.clock
	cfg.testOnly.environmentInfo = scriptedEnvironmentInfo
	cfg.testOnly.worktreeGitRunner = func(context.Context, execenv.ExecutionEnvironment) worktree.GitRunner {
		return r.git.run
	}

	s := newSession(t, withDir(dir), withConfig(cfg))
	s.stateDir = r.stateDir
	s.mu.Lock()
	s.worktree.SetGitVersionOK(true)
	s.mu.Unlock()
	return &scriptedLaneRepo{t: t, s: s, git: r.git, mainRoot: r.mainRoot, stateDir: r.stateDir, clock: r.clock}
}

// seedBranch adds a branch to the scripted branch set at the main tip, standing
// in for `git branch <name>` in the main checkout.
func (r *scriptedLaneRepo) seedBranch(t *testing.T, name string) {
	t.Helper()
	if _, exists := r.git.branches[name]; exists {
		t.Fatalf("scripted branch %q already exists", name)
	}
	r.git.branches[name] = r.git.branches["main"]
}

// addLane registers an unlocked worktree at path on a new branch, standing in
// for a `git worktree add` that manage_worktree did not perform — the fixture
// for a session that was launched inside a lane rather than entering one.
func (r *scriptedLaneRepo) addLane(t *testing.T, name, path string) {
	t.Helper()
	if _, err := r.git.run("worktree", "add", "--lock", "--reason", "", "-b", name, "--", path, r.git.branches["main"]); err != nil {
		t.Fatalf("scripted worktree add %q: %v", name, err)
	}
}

// reportGitVersion makes the boundary answer `git version` with version,
// leaving every other command to the scripted model — the fixture for the
// once-per-session version preflight.
func (r *scriptedLaneRepo) reportGitVersion(version string) {
	r.s.cfg.testOnly.worktreeGitRunner = func(context.Context, execenv.ExecutionEnvironment) worktree.GitRunner {
		return func(args ...string) (string, error) {
			if len(args) == 1 && args[0] == "version" {
				return "git version " + version + "\n", nil
			}
			return r.git.run(args...)
		}
	}
}

// gitCalls returns the argv of every command the session has sent to the
// scripted boundary, for a test whose subject is that evener refused BEFORE
// reaching git.
func (r *scriptedLaneRepo) gitCalls() [][]string { return r.git.calls }

// sawGitCommand reports whether any recorded argv starts with prefix.
func (r *scriptedLaneRepo) sawGitCommand(prefix ...string) bool {
	return r.git.sawCommand(prefix...)
}

// seedForeignUnlockedLane creates a delegate lane whose job record this session
// does NOT own (createDelegateWorktree records no job), then unlocks it — the
// shape a foreign session leaves behind at its clean close, and the input to a
// P3 residue sweep.
func (r *scriptedLaneRepo) seedForeignUnlockedLane(t *testing.T) (delegateID, lanePath string) {
	t.Helper()
	delegateID = r.s.delegateController.newDelegateID()
	path, _, _, _, _, err := r.s.createDelegateWorktree(context.Background(), delegateID, delegateID)
	if err != nil {
		t.Fatalf("createDelegateWorktree: %v", err)
	}
	r.unlockLane(t, path)
	return delegateID, path
}

// addManagedLane registers an unlocked MANAGED (non-delegate) worktree named
// name under the project's lane directory and writes its sidecar, the
// counterpart to wtRepo.addManagedWorktreeFixture: the shape a kept
// manage_worktree lane has after a clean close, carrying no DelegateID.
func (r *scriptedLaneRepo) addManagedLane(t *testing.T, name string) string {
	t.Helper()
	wt := r.wt()
	canonicalMain := wt.canonicalMain(t)
	path := wt.managedPath(t, canonicalMain, name)
	metaDir := wt.metaDir(t, canonicalMain)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatalf("mkdir metaDir: %v", err)
	}
	sc := worktree.Sidecar{
		Name:           name,
		Branch:         name,
		BaseSHA:        r.git.branches["main"],
		MergeTarget:    "main",
		OriginalRoot:   canonicalMain,
		CreatorSession: r.s.id,
		CreatedAt:      time.Now().UTC().Format(time.RFC3339),
	}
	if err := worktree.WriteSidecarExcl(metaDir, name, sc); err != nil {
		t.Fatalf("write sidecar: %v", err)
	}
	r.addLane(t, name, path)
	return path
}

// addSiblingLane registers an unlocked worktree OUTSIDE the managed lane
// directory, at a symlink-resolved temp path — the scripted counterpart to
// wtRepo.addSiblingWorktree: a worktree registered to this repository that
// manage_worktree never created and therefore never locks.
func (r *scriptedLaneRepo) addSiblingLane(t *testing.T, dirName, branch string) string {
	t.Helper()
	path := filepath.Join(scriptedCanonicalDir(t, t.TempDir()), dirName)
	r.addLane(t, branch, path)
	return path
}

// scriptedGitRepoEnvironmentInfo reports the launch cwd as a git checkout on top
// of the plain scripted snapshot. The §5 init-inside occupancy rule no longer
// depends on it (it decides repo-ness structurally since #4132), but these
// sessions do launch inside a git worktree, so the snapshot should say so.
func scriptedGitRepoEnvironmentInfo(env execenv.ExecutionEnvironment, clk clock.Clock) schema.EnvironmentInfo {
	info := scriptedEnvironmentInfo(env, clk)
	info.IsGitRepo = true
	return info
}

// launchInside is sessionAt for a session that must run the §5 init-inside
// occupancy rule during its own construction: the environment snapshot reports
// the launch cwd as a git checkout.
func (r *scriptedLaneRepo) launchInside(t *testing.T, dir string) *scriptedLaneRepo {
	t.Helper()
	cfg := worktreeTestSessionConfig()
	cfg.StateDir = r.stateDir
	cfg.clock = r.s.cfg.clock
	cfg.testOnly.environmentInfo = scriptedGitRepoEnvironmentInfo
	cfg.testOnly.worktreeGitRunner = func(context.Context, execenv.ExecutionEnvironment) worktree.GitRunner {
		return r.git.run
	}

	s := newSession(t, withDir(dir), withConfig(cfg))
	s.stateDir = r.stateDir
	s.mu.Lock()
	s.worktree.SetGitVersionOK(true)
	s.mu.Unlock()
	return &scriptedLaneRepo{t: t, s: s, git: r.git, mainRoot: r.mainRoot, stateDir: r.stateDir, clock: r.clock}
}

// restoreSession restores a session from meta over the SAME scripted git
// boundary, main repo and state dir, rooted at launchDir — the resume-path
// counterpart to sessionAt, so the pre-init worktree re-entry step runs against
// the scripted registry.
func (r *scriptedLaneRepo) restoreSession(t *testing.T, meta schema.SessionMeta, launchDir string) *Session {
	t.Helper()
	sess, err := r.restoreSessionOn(execenv.NewLocalExecutionEnvironment(launchDir), meta, r.restoreConfig())
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	return sess
}

// restoreSessionOn restores meta onto a caller-built environment with cfg (the
// scripted boundary from restoreConfig plus whatever the caller adds), filling
// the profile defaults the harness's sessions use. The caller owns the error
// and the close.
func (r *scriptedLaneRepo) restoreSessionOn(env execenv.ExecutionEnvironment, meta schema.SessionMeta, cfg RestoreSessionConfig) (*Session, error) {
	if meta.ProfileID == "" {
		meta.ProfileID = "openai"
	}
	if meta.Model == "" {
		meta.Model = "gpt-5.2"
	}
	return RestoreSessionFromMetaWithConfig(w3init_restoreClient(), NewOpenAIProfile("gpt-5.2"), env, meta, cfg)
}

// restoreConfig is the restore-side counterpart of the session config
// newScriptedLaneRepoWithConfig overlays: the same scripted git boundary,
// against r's isolated state dir.
func (r *scriptedLaneRepo) restoreConfig() RestoreSessionConfig {
	return RestoreSessionConfig{StateDir: r.stateDir, testOnly: testConfig{
		skipGitSnapshot:     true,
		minimalSystemPrompt: true,
		noSyncJobStore:      true,
		environmentInfo:     scriptedEnvironmentInfo,
		worktreeGitRunner: func(context.Context, execenv.ExecutionEnvironment) worktree.GitRunner {
			return r.git.run
		},
	}}
}

// launchSession is the scripted counterpart of wtLaunchSession: a managed
// "launch" lane registered as if a prior create had made it, a second session
// rooted INSIDE it (so it has no saved restore env of its own), and a "work"
// lane created from there — which saves the launch lane as that session's
// restore target. It returns the launch session plus both lane paths, so a test
// of exit's or remove's restore-land relock rule has a managed landing spot.
func (r *scriptedLaneRepo) launchSession(t *testing.T) (launch *scriptedLaneRepo, launchPath, workPath string) {
	t.Helper()
	launchPath = r.addManagedLane(t, "launch")

	launch = r.sessionAt(t, launchPath)
	res, err := launch.wt().create(t, map[string]any{"name": "work"})
	if err != nil {
		t.Fatalf("create work from the launch lane: %v", err)
	}
	return launch, launchPath, res["path"].(string)
}

// laneLockReason returns a lane's scripted lock reason, or "" when the lane is
// registered and unlocked. It fails the test when the lane is absent, matching
// the shape of wtRepo.porcelainEntry's Locked/LockReason pair for a test that
// only cares about the reason.
func (r *scriptedLaneRepo) laneLockReason(t *testing.T, path string) string {
	t.Helper()
	entry := r.git.entry(path)
	if entry == nil {
		t.Fatalf("no scripted entry for %q", path)
	}
	return entry.lockReason
}

// serializeGitAccess puts every boundary call and every lane read the returned
// observer performs behind one mutex. A test that polls the scripted registry
// while a TIMER goroutine is driving it needs this: the model is a plain in-memory
// struct with no locking of its own (real git's serialization lives in the child
// process), so an unsynchronized poll is a data race under -race even when the
// production code is correct.
func (r *scriptedLaneRepo) serializeGitAccess() *scriptedLaneObserver {
	obs := &scriptedLaneObserver{r: r}
	r.wrapRunner(func(next worktree.GitRunner, args []string) (string, error) {
		obs.mu.Lock()
		defer obs.mu.Unlock()
		return next(args...)
	})
	return obs
}

// scriptedLaneObserver reads the scripted registry under the same mutex the
// boundary calls hold, for a test racing a timer-driven pass.
type scriptedLaneObserver struct {
	mu sync.Mutex
	r  *scriptedLaneRepo
}

// lanePresent is scriptedLaneRepo.lanePresent, synchronized.
func (o *scriptedLaneObserver) lanePresent(path string) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.r.lanePresent(path)
}

// laneLocked is scriptedLaneRepo.laneLocked, synchronized — for a test that polls
// a lane's lock state while a re-lock retry timer drives the boundary.
func (o *scriptedLaneObserver) laneLocked(t *testing.T, path string) (present, locked bool, reason string) {
	t.Helper()
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.r.laneLocked(t, path)
}

// failGitArgs makes the boundary fail one exact argv and pass everything else
// through, the scripted counterpart of gitFailOnArgsRepoShim: the fixture for a
// test whose subject is how evener REACTS to a single git command failing, not to
// what makes it fail.
func (r *scriptedLaneRepo) failGitArgs(failArgs ...string) {
	r.wrapRunner(func(next worktree.GitRunner, args []string) (string, error) {
		if scriptedArgs(args, failArgs...) {
			return "", errors.New("injected failure of git " + strings.Join(failArgs, " "))
		}
		return next(args...)
	})
}

// An exit of one is a negative answer to merge-base, unlike an execution error.
type scriptedGitExitError string

func (e scriptedGitExitError) Error() string { return string(e) }
func (scriptedGitExitError) ExitCode() int   { return 1 }

// These tests cover porcelain-listing failure branches that are reached only
// after an earlier listing succeeded. A `git` shim cannot express that: the
// runner memoizes `worktree list --porcelain` (worktree.CachePorcelain), so
// "fail the Nth call" no longer maps onto "fail this particular read". They
// drive the branch through the scripted GitRunner seam instead, which names the
// read being failed rather than counting subprocesses.

// scriptedGitRunner installs a runner for s that delegates to real git except
// where script says otherwise. script receives the argv and returns
// (stdout, err, handled); handled=false falls through to real git.
//
// Delegating rather than faking everything keeps these tests honest: only the
// single command under test is synthetic, and the surrounding operation runs
// against the real repository exactly as before.
func scriptedGitRunner(s *Session, script func(args []string) (string, error, bool)) {
	s.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
		delegate := worktree.NewGitRunner(ctx, env)
		return func(args ...string) (string, error) {
			if out, err, handled := script(args); handled {
				return out, err
			}
			return delegate(args...)
		}
	}
}

// withWorktreeGitRunner installs a runner seam for s that chains any seam
// already installed and falls back to the production runner otherwise. It
// restores the prior seam when the test ends. intercept may observe or perturb
// a command; when it reports handled true its result is used and the command is
// not run again, otherwise the command runs normally.
func withWorktreeGitRunner(t *testing.T, s *Session, intercept func(ctx context.Context, inner worktree.GitRunner, args []string) (out string, err error, handled bool)) {
	t.Helper()
	base := s.cfg.testOnly.worktreeGitRunner
	t.Cleanup(func() { s.cfg.testOnly.worktreeGitRunner = base })
	s.cfg.testOnly.worktreeGitRunner = func(ctx context.Context, env execenv.ExecutionEnvironment) worktree.GitRunner {
		inner := worktree.NewGitRunner(ctx, env)
		if base != nil {
			inner = base(ctx, env)
		}
		return func(args ...string) (string, error) {
			if out, err, handled := intercept(ctx, inner, args); handled {
				return out, err
			}
			return inner(args...)
		}
	}
}

// withScriptedGitRunner installs script behind withWorktreeGitRunner.
func withScriptedGitRunner(t *testing.T, s *Session, script func(args []string) (string, error, bool)) {
	t.Helper()
	withWorktreeGitRunner(t, s, func(_ context.Context, _ worktree.GitRunner, args []string) (string, error, bool) {
		return script(args)
	})
}

// failNthPorcelainRead returns a script that fails the nth (1-based)
// `worktree list --porcelain` it sees and passes everything else through.
// Counting happens at the seam BELOW the cache, so n counts real reads — the
// reads the production code actually issues — not memo hits.
func failNthPorcelainRead(n int, stderr string) func(args []string) (string, error, bool) {
	seen := 0
	return func(args []string) (string, error, bool) {
		if len(args) != 3 || args[0] != "worktree" || args[1] != "list" || args[2] != "--porcelain" {
			return "", nil, false
		}
		seen++
		if seen == n {
			return "", scriptedGitExitError(stderr), true
		}
		return "", nil, false
	}
}

// pruneGitRegistry's own registry-hygiene listing failing.
//
// Sweep 3 only issues a fresh read when an earlier sweep changed the registry —
// the runner memoizes the listing otherwise — so this seeds a collectible lane
// for sweep 1 to remove. That removal invalidates the memo, sweep 3 re-reads,
// and this fails that read.
func TestWorktreeSweep_Sweep3_ListingFails(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	r.addManagedWorktreeFixture(t, "collectible-lane")
	scriptedGitRunner(r.s, failNthPorcelainRead(2, "forced sweep-3 listing failure"))

	_, err := r.sweepOp(t)
	if err == nil || !strings.Contains(err.Error(), "registry pass: listing worktrees") {
		t.Fatalf("prune with sweep 3's listing failing: err = %v, want the sweep-3 listing error", err)
	}
}

// The paired case, so the two prune listings stay distinguishable: sweep 1's
// initial scan failing reports the plain listing error, not sweep 3's.
func TestWorktreeSweep_InitialListingFails(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	scriptedGitRunner(r.s, failNthPorcelainRead(1, "forced initial listing failure"))

	_, err := r.sweepOp(t)
	if err == nil || !strings.Contains(err.Error(), "listing worktrees") {
		t.Fatalf("prune with the initial listing failing: err = %v, want the listing error", err)
	}
	if strings.Contains(err.Error(), "sweep 3") {
		t.Fatalf("initial-listing failure reported as sweep 3: %v", err)
	}
}

// The lock rule still applies on the happy path: a managed lane left unlocked by
// a clean close is re-locked with this session's marker on re-entry. This is the
// behavior the deleted branch sat next to, and it stays covered.
func TestResumeWorktreeReentry_ManagedUnlockedRelocksFromSharedListing(t *testing.T) {
	t.Parallel()
	r := newWorktreeRepo(t)
	res, err := r.create(t, map[string]any{"name": "lane"})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	path := res["path"].(string)
	wtGit(t, r.mainRoot, "worktree", "unlock", path)

	meta := schema.SessionMeta{WorktreePath: path, WorktreeManaged: true, WorktreeRestoreRoot: r.mainRoot}
	r.s.resumeWorktreeReentry(meta)

	if got := r.s.currentEnv().WorkingDirectory(); got != path {
		t.Fatalf("currentEnv WorkingDirectory = %q, want the re-entered lane %q", got, path)
	}
	entry := r.porcelainEntry(t, path)
	want := worktree.FormatSessionMarker(r.s.id)
	if !entry.Locked || entry.LockReason != want {
		t.Fatalf("lock = (%v,%q), want locked with %q", entry.Locked, entry.LockReason, want)
	}
}

// failGitArgsFrom returns a scriptedGitRunner script that fails every
// invocation whose argv matches argv exactly, starting with the nth (1-based)
// such match, and passes everything else through to real git. Failing "from
// the nth" rather than "the nth only" is what a spent deadline looks like from
// the caller's side: once the budget is gone, every later read fails too.
func failGitArgsFrom(n int, argv ...string) func([]string) (string, error, bool) {
	seen := 0
	return func(args []string) (string, error, bool) {
		if !scriptedArgs(args, argv...) {
			return "", nil, false
		}
		seen++
		if seen < n {
			return "", nil, false
		}
		return "", scriptedGitExitError("forced read failure"), true
	}
}

func statusArgv(lanePath string) []string {
	return []string{"-C", lanePath, "status", "--porcelain=v1", "--untracked-files=all"}
}

func revListArgv(lanePath, baseSHA string) []string {
	return []string{"-C", lanePath, "rev-list", "--count", baseSHA + "..HEAD"}
}

// unrootableSandbox gives the session's environment an enforced sandbox policy
// that retained no resolve inputs, so re-rooting it anywhere fails closed.
func unrootableSandbox(h *scriptedWorktreeSession) *execenv.LocalExecutionEnvironment {
	local := h.s.currentEnv().(*execenv.LocalExecutionEnvironment)
	local.Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeWorkspaceWrite}
	return local
}

// When the control environment cannot be confined, whether because its sandbox
// cannot be re-rooted or because its control policy cannot be applied, every
// lifecycle operation is refused before any git command runs and nothing about
// the session changes.
func TestWorktreeControlEnv_UnconfinableControlRefusesEveryOperation(t *testing.T) {
	t.Parallel()
	causes := []struct {
		name         string
		breakControl func(h *scriptedWorktreeSession)
	}{
		{"sandbox cannot be re-rooted", func(h *scriptedWorktreeSession) { unrootableSandbox(h) }},
		{"control policy cannot be applied", func(h *scriptedWorktreeSession) {
			installWorktreeSeams(h.t, h.s, worktreeTestSeams{useControlPolicy: func(*execenv.LocalExecutionEnvironment, string) error {
				return errors.New("scripted control policy failure")
			}})
		}},
	}
	ctx := context.Background()
	operations := []struct {
		name string
		run  func(h *scriptedWorktreeSession) error
	}{
		{"control environment", func(h *scriptedWorktreeSession) error { _, err := h.s.worktreeRuntime().ControlEnv(h.root); return err }},
		{"create", func(h *scriptedWorktreeSession) error {
			active := h.s.currentEnv().(*execenv.LocalExecutionEnvironment)
			_, err := h.s.worktreeRuntime().CreateCore(ctx, active, "refused-create", "refused-create", "", worktree.EvCreate, "marker", "create", nil)
			return err
		}},
		{"switch by name", func(h *scriptedWorktreeSession) error {
			_, err := h.s.worktreeRuntime().SwitchByName(ctx, "lane")
			return err
		}},
		{"switch by path", func(h *scriptedWorktreeSession) error {
			_, err := h.s.worktreeRuntime().SwitchByPath(ctx, h.root)
			return err
		}},
		{"remove", func(h *scriptedWorktreeSession) error {
			_, err := h.s.worktreeRemove(ctx, "lane", false, false, false)
			return err
		}},
		{"list", func(h *scriptedWorktreeSession) error { _, err := h.s.worktreeRuntime().List(ctx); return err }},
		{"sweep", func(h *scriptedWorktreeSession) error {
			_, err := h.s.worktreeRuntime().Sweep(ctx, 0, h.s.worktree.Seams.BeforeStrandedMarkerRelease)
			return err
		}},
		{"exit", func(h *scriptedWorktreeSession) error {
			active := h.s.currentEnv().(*execenv.LocalExecutionEnvironment)
			lane := h.managedPath("lane")
			h.s.mu.Lock()
			h.s.worktree.Reset(h.s.worktree.CurrentPath(), h.s.worktree.CurrentManaged(), active)
			h.s.worktree.SetCurrent(lane, h.s.worktree.CurrentManaged())
			h.s.mu.Unlock()
			_, err := h.s.worktreeRuntime().ExitOp(ctx, h.s.recordLandedWorktree)
			return err
		}},
	}
	for _, cause := range causes {
		for _, op := range operations {
			t.Run(cause.name+"/"+op.name, func(t *testing.T) {
				t.Parallel()
				h, _ := newWorktreeFaultSession(t)
				cause.breakControl(h)

				if err := op.run(h); err == nil {
					t.Fatal("operation ran with an unconfinable control environment")
				}
				if len(h.git.calls) != 0 {
					t.Fatalf("refused operation ran git: %v", h.git.calls)
				}
			})
		}
	}
}

// A control environment that cannot be confined also keeps a failed delegate
// create from running its rollback unscoped: the lane is left for an operator.
func TestWorktreeCreateDelegateLane_RollbackSkippedWhenControlCannotBeConfined(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	path, _, _, _, project, err := h.s.createDelegateWorktree(context.Background(), "delegate", "delegate")
	if err != nil {
		t.Fatalf("createDelegateWorktree: %v", err)
	}
	unrootableSandbox(h)
	callsBefore := len(h.git.calls)

	h.s.rollbackFreshDelegateWorktree("delegate", "delegate", path, project)

	if len(h.git.calls) != callsBefore {
		t.Fatalf("unconfined rollback ran git: %v", h.git.calls[callsBefore:])
	}
	if h.git.entry(path) == nil {
		t.Fatal("unconfined rollback removed the lane")
	}
}

// An enter that fails closed on its sandbox keeps the session at its root and
// the sidecar intact; the target is never left locked by another owner.
func TestWorktreeSwitch_UnrootableSandboxRefusesEnter(t *testing.T) {
	t.Parallel()
	h, faults := newWorktreeFaultSession(t)
	const name = "sandbox-switch"
	path := scriptedCreate(t, h, name)
	h.exitToRoot(t)
	st := h.s.worktreeRuntime().ResolveState(false)
	porcelain := worktree.ParsePorcelain(h.git.porcelain())
	unrootableSandbox(h)

	if _, err := h.s.worktreeRuntime().EnterManagedWithPorcelain(st, faults.run, path, porcelain); err == nil {
		t.Fatal("managed switch accepted an unrootable sandbox")
	}
	h.requireAtRoot(t)
	if entry := h.git.entry(path); entry == nil || (entry.lockReason != "" && entry.lockReason != worktree.FormatSessionMarker(h.s.id)) {
		t.Fatalf("refused enter left the lane in state %#v, want unlocked or the session's own marker", entry)
	}
	if _, err := worktree.ReadSidecar(h.metaDir(), name); err != nil {
		t.Fatalf("refused enter lost the sidecar: %v", err)
	}
}

// enterWorktree refuses an unrootable sandbox and leaves the session at its root.
func TestWorktreeEnter_UnrootableSandboxIsRefused(t *testing.T) {
	t.Parallel()
	h, _ := newWorktreeFaultSession(t)
	unrootableSandbox(h)

	if err := h.s.enterWorktree(h.managedPath("sandbox-target"), true); err == nil {
		t.Fatal("enterWorktree accepted an unrootable sandbox")
	}
	h.requireAtRoot(t)
}
