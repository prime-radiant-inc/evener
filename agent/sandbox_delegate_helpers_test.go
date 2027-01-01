package agent

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/llm"
)

func sbxGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@e",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@e",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func sbxLane(t *testing.T) (lane, home string) {
	t.Helper()
	base := testfs.CanonicalTempDir(t)
	main := filepath.Join(base, "main")
	if err := os.MkdirAll(main, 0o755); err != nil {
		t.Fatal(err)
	}
	sbxGit(t, main, "init", "-q")
	sbxGit(t, main, "commit", "-q", "--allow-empty", "-m", "init")
	lane = filepath.Join(base, "lane")
	sbxGit(t, main, "worktree", "add", "-q", lane, "-b", "feat")
	return lane, t.TempDir()
}

func sbxBwrapFacts(home string) sandbox.HostFacts {
	return sandbox.HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true}
}

// sbxBwrapDelegateLane creates a real git lane and the bubblewrap-capable host
// facts a delegate test runs under.
func sbxBwrapDelegateLane(t *testing.T) (lane string, facts sandbox.HostFacts) {
	t.Helper()
	lane, home := sbxLane(t)
	return lane, sbxBwrapFacts(home)
}

// sbxNoBackendFacts describes the host the read-only delegate regression was
// measured on: an ordinary unprivileged Linux container where bubblewrap cannot
// namespace, so no backend can enforce any sandboxed mode.
func sbxNoBackendFacts(home string) sandbox.HostFacts {
	return sandbox.HostFacts{OS: "linux", Home: home}
}

// sbxOverlayBwrapFacts is the Linux bubblewrap host with overlay support used
// by prompt tests that EnableSandbox a real wrapper and scratch directory.
func sbxOverlayBwrapFacts(home string) sandbox.HostFacts {
	return sandbox.HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true}
}

func sbxResolve(t *testing.T, facts sandbox.HostFacts, cwd string, mode sandbox.Mode, add ...string) *sandbox.ResolvedPolicy {
	t.Helper()
	net := true
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: mode, Network: &net, DenylistAdd: add}, facts, cwd)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	return &rp
}

// sbxUnconfirmedBwrapFacts is a Linux host whose bwrap user-namespace check has
// not answered and does not answer on recheck.
func sbxUnconfirmedBwrapFacts(home string) sandbox.HostFacts {
	return sandbox.HostFacts{
		OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap",
		BwrapRecheck: sandbox.NewBackendRecheck(func() sandbox.CheckOutcome { return sandbox.CheckInconclusive }),
	}
}

// realTempDirForTest returns a fresh temp dir through its canonical path, so a
// host symlink (macOS /var → /private/var) does not sit in a path the file-tool
// layer must resolve without following symlinks.
func realTempDirForTest(t testing.TB) string {
	t.Helper()
	return testfs.CanonicalTempDir(t)
}

// sbxSetParentEnv points the session's current env at dir with no sandbox policy,
// the ordinary unsandboxed parent a delegate is spawned from.
func sbxSetParentEnv(t *testing.T, s *Session, dir string) {
	t.Helper()
	env := execenv.NewLocalExecutionEnvironment(dir)
	s.mu.Lock()
	s.env = env
	s.mu.Unlock()
}

// sbxSetParentMode sets the session's currentEnv() to a resolved sandbox policy of
// the given mode (no kernel wrapper — the floor path only reads mode/network), so a
// createDelegate floor test can run under a concrete parent box.
func sbxSetParentMode(t *testing.T, s *Session, facts sandbox.HostFacts, cwd string, mode sandbox.Mode) {
	t.Helper()
	env := execenv.NewLocalExecutionEnvironment(cwd)
	env.Sandbox = sbxResolve(t, facts, cwd, mode)
	s.mu.Lock()
	s.env = env
	s.mu.Unlock()
}

// prepareWithDelegateSandbox prepares a stable delegate child with a
// per-delegate sandbox policy on a lane working dir, returning the prepared
// run. Disposal is registered with t.Cleanup.
func prepareWithDelegateSandbox(t *testing.T, s *Session, lane string, pol *sandbox.SandboxPolicy) *preparedSubagentRun {
	t.Helper()
	return prepareStableChildOnLane(t, s, delegateArgs{Task: "child task", DelegationAllowance: new(0)}, committedDelegateLane{dir: lane, sandbox: pol})
}

func sbxSandboxedParent(t *testing.T, s *Session, facts sandbox.HostFacts, cwd string) string {
	t.Helper()
	extra := filepath.Join(facts.Home, "parent-extra")
	if err := os.MkdirAll(extra, 0o755); err != nil {
		t.Fatal(err)
	}
	net := true
	rp, err := sandbox.Resolve(sandbox.SandboxPolicy{
		Mode:               sandbox.ModeWorkspaceWrite,
		Network:            &net,
		ExtraWritableRoots: []string{extra},
	}, facts, cwd)
	if err != nil {
		t.Fatalf("resolve parent: %v", err)
	}
	wrapper, err := sandbox.NewWrapper(rp, facts.BwrapPath, sandbox.SessionDirs{Scratch: t.TempDir()})
	if err != nil {
		t.Fatalf("parent wrapper: %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(cwd)
	env.Sandbox = &rp
	env.Wrapper = wrapper
	s.mu.Lock()
	s.env = env
	s.mu.Unlock()
	return extra
}

// rootGrantsAny reports whether any root equals or is an ancestor of target.
func rootGrantsAny(roots []string, target string) bool {
	for _, r := range roots {
		if r == target {
			return true
		}
		if rel, err := filepath.Rel(r, target); err == nil && rel != ".." && !hasDotDotPrefix(rel) {
			return true
		}
	}
	return false
}

func hasDotDotPrefix(rel string) bool {
	return rel == ".." || (len(rel) >= 3 && rel[0] == '.' && rel[1] == '.' && rel[2] == filepath.Separator)
}

func sbxDelegateSession(t *testing.T, facts sandbox.HostFacts) *Session {
	t.Helper()
	return sbxDelegateSessionAt(t, facts, nil, "", "sbx-delegate-*", nil)
}

// sbxDelegateSessionAt builds the standard sandbox-delegate test session rooted
// at dir, scripted by client (a bare scripted openai adapter when nil), with
// the given state-dir prefix and optional child client factory. Close is
// registered by newSession.
func sbxDelegateSessionAt(t *testing.T, facts sandbox.HostFacts, client *llm.Client, dir, statePrefix string, childClientFactory func() *llm.Client) *Session {
	t.Helper()
	if client == nil {
		client = llm.NewClient()
		client.Register(&fakeAdapter{name: "openai"})
	}
	return newSession(t, withClient(client), withConfig(SessionConfig{
		StateDir:         packageFixtureTempDir(t, statePrefix),
		MaxSubagentDepth: 1,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
			sandboxProber:       sandboxtest.FakeProber{Facts: facts},
			childClientFactory:  childClientFactory,
		},
	}), withDir(dir))
}

// sbxIsolatedTmpDir points TMPDIR at a fresh temp dir so tests that observe
// the sandbox scratch base see only their own scratch, returning that base.
// The test must not run in parallel.
func sbxIsolatedTmpDir(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	t.Setenv(envvars.TmpDir.Name, base)
	return base
}

// saveColdRestorableChild writes a committed child's session meta and an
// empty transcript — the durable state a real committed spawn leaves — so a
// cold restore can reconstruct the child from disk.
func saveColdRestorableChild(t *testing.T, stateDir string, base schema.SessionMeta, childID, parentID, task, workdir string, depth int) {
	t.Helper()
	childMeta := base
	childMeta.ID = childID
	childMeta.ParentSessionID = parentID
	childMeta.IsSubagent = true
	if err := schema.SaveSessionMeta(stateDir, childMeta); err != nil {
		t.Fatal(err)
	}
	writeColdRestorableTranscript(t, stateDir, childID, parentID, task, workdir, depth)
}

// writeColdRestorableTranscript writes the empty transcript a committed
// delegate child leaves, without touching its metadata.
func writeColdRestorableTranscript(t *testing.T, stateDir, childID, parentID, task, workdir string, depth int) {
	t.Helper()
	writer, err := transcript.NewWriter(transcriptPath(stateDir, childID), transcript.Header{
		SessionID:       childID,
		ParentSessionID: parentID,
		Task:            task,
		ProfileID:       "openai",
		Model:           "gpt-5.2",
		WorkingDir:      workdir,
		Depth:           depth,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
}

func delegateTestClient(step func(llm.Request) llm.Response) *llm.Client {
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", step))
	return client
}

// sandboxScratchDirs lists the session scratch dirs under base, relative to the
// per-user directory: disposable ones (disposable/<random>) and named ones
// (scratch/<root>/<id>). It is the leak surface for a per-delegate sandbox whose
// spawn fails after EnableSandbox provisioned one.
func sandboxScratchDirs(t *testing.T, base string) []string {
	t.Helper()
	user := sandbox.UserTempDir(base)
	var out []string
	for _, pattern := range []string{filepath.Join("disposable", "*"), filepath.Join("scratch", "*", "*")} {
		found, err := filepath.Glob(filepath.Join(user, pattern))
		if err != nil {
			t.Fatalf("glob scratch dirs: %v", err)
		}
		for _, dir := range found {
			info, err := os.Lstat(dir)
			if err != nil {
				t.Fatalf("stat scratch dir: %v", err)
			}
			if !info.IsDir() {
				continue
			}
			rel, err := filepath.Rel(user, dir)
			if err != nil {
				t.Fatalf("relativize scratch dir: %v", err)
			}
			out = append(out, rel)
		}
	}
	return out
}

// hermeticInfraEnv points the global MCP config layer at an empty temp dir so
// SessionInfraRoots never picks up the developer's real ~/.config/evener/mcp.json.
func hermeticInfraEnv(t *testing.T) {
	t.Helper()
	t.Setenv(envvars.XDGConfigHome.Name, t.TempDir())
}

func infraSandboxHost(t *testing.T) sandbox.HostFacts {
	t.Helper()
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("resolve test home: %v", err)
	}
	return (sandboxtest.FakeProber{Facts: sandbox.HostFacts{
		OS: "linux", Home: home, BwrapPath: "/fixture/bwrap", BwrapCapable: true,
	}}).Probe()
}

func writeInfraFile(t *testing.T, path, content string, mode os.FileMode) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func runInfraGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}
