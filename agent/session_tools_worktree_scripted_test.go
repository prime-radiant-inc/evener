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
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/worktree"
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

	run, _, done, err := s.worktreeControlRun(context.Background(), t.TempDir())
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
	current, gotManaged := h.s.worktreeCurrentPath, h.s.worktreeCurrentManaged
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
	current, restore := h.s.worktreeCurrentPath, h.s.worktreeRestoreEnv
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
	return metaDirForProject(filepath.Dir(h.managedPath("placeholder")))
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
	return h.s.worktreeRestoreEnv != nil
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
			return "", &gitCmdError{code: 1, args: append([]string(nil), args...), stderr: "not an ancestor"}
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

// worktreeFaultExecEnv is a fully offline ExecutionEnvironment for directly
// exercising gitRunner's generic shell-command path. DenyEnv supplies every
// unrelated interface method; this override records and scripts ExecCommand.
type worktreeFaultExecEnv struct {
	*agenttest.DenyEnv

	result  execenv.ExecResult
	err     error
	command string
}

func (e *worktreeFaultExecEnv) ExecCommand(_ context.Context, command string, _ int, _ string, _ map[string]string) (execenv.ExecResult, error) {
	e.command = command
	return e.result, e.err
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
