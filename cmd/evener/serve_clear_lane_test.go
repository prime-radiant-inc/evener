//go:build unix

package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	agentprovider "primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener/internal/rvreg"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/rendezvous"
	"primeradiant.com/evener/server"
)

// TestRunServeClearKeepsTheWorktreeLane drives the exact #2957 path on a real
// daemon: the live session enters a managed worktree through manage_worktree,
// then thread/clear replaces it. The replacement must be built in the lane,
// adopt its path/restore root, take over its occupancy lock, and publish the
// lane as the working directory on the server and in the rendezvous entry.
func TestRunServeClearKeepsTheWorktreeLane(t *testing.T) {
	repo := newClearLaneRepo(t)
	stateDir := t.TempDir()
	runDir := t.TempDir()

	scripted := &scriptedProvider{
		name: "openai",
		steps: []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return scriptedToolCalls(manageWorktreeCreateCall(t, "lane")) },
			func(llm.Request) llm.Response { return scriptedCommunicate("entered the lane") },
		},
	}
	installServeScriptedProvider(t, scripted)

	deps, state, _ := newClearServeDeps(t)
	deps.newClient = func(string, io.Writer) (*llm.Client, func() error, error) {
		client, err := serveLoadClient("")
		return client, func() error { return nil }, err
	}
	innerClearSession := deps.newClearSession
	var clearEnvDir string
	deps.newClearSession = func(client *llm.Client, profile *agentprovider.Profile, env execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
		clearEnvDir = env.WorkingDirectory()
		return innerClearSession(client, profile, env, cfg)
	}
	innerUpdateIdentity := deps.updateIdentity
	var updatedEntry rendezvous.Entry
	var updatedEntries int
	var lane string
	deps.updateIdentity = func(reg *rvreg.Registration, id, workingDir string) error {
		err := innerUpdateIdentity(reg, id, workingDir)
		if err == nil {
			if entries, listErr := rendezvous.List(runDir); listErr == nil {
				updatedEntries = len(entries)
				if len(entries) == 1 {
					updatedEntry = entries[0]
				}
			}
		}
		return err
	}

	args := []string{
		"--model", "openai/gpt-test",
		"--addr", "127.0.0.1:0",
		"--dir", repo,
		"--state-dir", stateDir,
		"--run-dir", runDir,
	}

	state.beforeClear = func(sess *agent.Session) {
		if _, err := sess.ProcessInput(context.Background(), "enter the managed lane", nil); err != nil {
			t.Fatalf("enter the managed lane: %v", err)
		}
		meta := sess.Meta()
		lane = strings.TrimSpace(meta.WorktreePath)
		if lane == "" || !meta.WorktreeManaged {
			t.Fatalf("old session lane = %+v, want a managed WorktreePath", meta)
		}
		if meta.WorktreeRestoreRoot != repo {
			t.Fatalf("old session restore root = %q, want %q", meta.WorktreeRestoreRoot, repo)
		}
	}

	var newMeta schema.SessionMeta
	obs := runClearAttempt(t, deps, state, args, func(obs *clearObservation) {
		newSess := state.session(1)
		if newSess == nil {
			t.Fatal("clear installed no replacement session")
		}
		newMeta = newSess.Meta()
	})
	if obs.clearErr != nil {
		t.Fatalf("thread/clear: %v", obs.clearErr)
	}
	if clearEnvDir != lane {
		t.Errorf("replacement environment = %q, want the lane %q", clearEnvDir, lane)
	}
	if newMeta.WorktreePath != lane || !newMeta.WorktreeManaged {
		t.Errorf("replacement worktree = %q managed=%v, want %q managed=true", newMeta.WorktreePath, newMeta.WorktreeManaged, lane)
	}
	if newMeta.WorktreeRestoreRoot != repo {
		t.Errorf("replacement restore root = %q, want the main checkout %q", newMeta.WorktreeRestoreRoot, repo)
	}
	if got := strings.TrimSpace(newMeta.EnvInfo.WorkingDir); got != lane {
		t.Errorf("replacement environment info working dir = %q, want %q", got, lane)
	}

	if updatedEntries != 1 {
		t.Fatalf("rendezvous entries after update = %d, want 1", updatedEntries)
	}
	if updatedEntry.SessionID != newMeta.ID || updatedEntry.WorkingDir != lane {
		t.Errorf("rendezvous = session %q dir %q, want session %q dir %q", updatedEntry.SessionID, updatedEntry.WorkingDir, newMeta.ID, lane)
	}

}

// TestRunServeClearAfterExplicitDirResumeStaysInRuntimeDir keeps thread/clear
// on the resumed session's chosen runtime working directory and recorded
// project home. The retained managed lane is not active occupancy, so clear
// must not build the replacement inside it; the predecessor's clean close
// releases its own lane lock.
func TestRunServeClearAfterExplicitDirResumeStaysInRuntimeDir(t *testing.T) {
	repo := newClearLaneRepo(t)
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatalf("canonicalize repo: %v", err)
	}
	stateDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("canonicalize state dir: %v", err)
	}
	chosenDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("canonicalize chosen dir: %v", err)
	}
	runDir := t.TempDir()
	project, err := identifier.ResolveProject(repo)
	if err != nil {
		t.Fatalf("resolve project: %v", err)
	}
	lane := filepath.Join(stateDir, "worktrees", project.ID, "lane")
	if err := os.MkdirAll(filepath.Dir(lane), 0o755); err != nil {
		t.Fatalf("create lane parent: %v", err)
	}
	gitRun := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	gitRun("worktree", "add", "-q", "-b", "lane", "--", lane, "HEAD")

	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	seedResumableSession(t, stateDir, sessionID, sessionID)
	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatalf("load seeded meta: %v", err)
	}
	meta.ProjectDir = repo
	meta.EnvInfo = schema.EnvironmentInfo{WorkingDir: repo}
	meta.WorktreePath = lane
	meta.WorktreeManaged = true
	meta.WorktreeRestoreRoot = repo
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("save session meta: %v", err)
	}

	deps, state, _ := newClearServeDeps(t)
	innerClearSession := deps.newClearSession
	var clearEnvDir string
	deps.newClearSession = func(client *llm.Client, profile *agentprovider.Profile, env execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
		clearEnvDir = env.WorkingDirectory()
		return innerClearSession(client, profile, env, cfg)
	}
	innerRestore := deps.restoreSession
	var oldSess *agent.Session
	deps.restoreSession = func(client *llm.Client, profile *agentprovider.Profile, env execenv.ExecutionEnvironment, meta schema.SessionMeta, cfg agent.RestoreSessionConfig) (*agent.Session, error) {
		sess, err := innerRestore(client, profile, env, meta, cfg)
		oldSess = sess
		return sess, err
	}

	var clearErr error
	var newMeta schema.SessionMeta
	var liveLockReason string
	deps.serveHTTP = func(*http.Server, net.Listener) error {
		if oldSess == nil {
			t.Error("resumed session was not restored")
		} else {
			liveLockReason = clearLaneLockReason(t, lane)
			if err := state.srv.clear(context.Background(), appwire.ThreadClearParams{
				Ref:                "local:" + sessionID,
				ClientMutationID:   "clear-resumed-dir",
				ExpectedInstanceID: sessionID,
			}); err != nil {
				clearErr = err
			}
			if replacement := state.session(0); replacement != nil {
				newMeta = replacement.Meta()
			}
		}
		state.srv.shutdown()
		return http.ErrServerClosed
	}
	args := []string{
		"--model", "openai/gpt-test",
		"--addr", "127.0.0.1:0",
		"--resume", sessionID,
		"--dir", chosenDir,
		"--state-dir", stateDir,
		"--run-dir", runDir,
	}
	if err := runServeWithDeps(args, deps); err != nil {
		t.Fatalf("serve resumed session and clear: %v", err)
	}
	if clearErr != nil {
		t.Fatalf("thread/clear: %v", clearErr)
	}
	if liveLockReason == "" {
		t.Fatal("retained lane was not locked while the resumed session was live")
	}
	if clearEnvDir != chosenDir {
		t.Errorf("replacement environment = %q, want chosen runtime dir %q", clearEnvDir, chosenDir)
	}
	if newMeta.ProjectDir != repo || newMeta.HomeDir() != repo {
		t.Errorf("replacement project dir = %q (HomeDir %q), want recorded project home %q", newMeta.ProjectDir, newMeta.HomeDir(), repo)
	}
	if newMeta.EnvInfo.WorkingDir != chosenDir {
		t.Errorf("replacement working dir = %q, want chosen runtime dir %q", newMeta.EnvInfo.WorkingDir, chosenDir)
	}
	if newMeta.WorktreePath != "" || newMeta.WorktreeManaged {
		t.Errorf("replacement worktree = (%q,%v), want no adopted active lane", newMeta.WorktreePath, newMeta.WorktreeManaged)
	}
	if reason := clearLaneLockReason(t, lane); reason != "" {
		t.Errorf("retained lane lock after clear = %q, want released by predecessor close", reason)
	}
}

// TestRunServeClearResumedSubdirInsideManagedLaneTransfersRootLock pins that a
// resumed session whose --dir is a subdirectory inside its saved managed
// worktree re-enters the lane root, so thread/clear transfers the root's
// occupancy marker to the replacement instead of leaving it in an unlocked
// managed worktree.
func TestRunServeClearResumedSubdirInsideManagedLaneTransfersRootLock(t *testing.T) {
	repo := newClearLaneRepo(t)
	repo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatalf("canonicalize repo: %v", err)
	}
	stateDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("canonicalize state dir: %v", err)
	}
	runDir := t.TempDir()
	project, err := identifier.ResolveProject(repo)
	if err != nil {
		t.Fatalf("resolve project: %v", err)
	}
	lane := filepath.Join(stateDir, "worktrees", project.ID, "lane")
	if err := os.MkdirAll(filepath.Dir(lane), 0o755); err != nil {
		t.Fatalf("create lane parent: %v", err)
	}
	gitRun := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	gitRun("worktree", "add", "-q", "-b", "lane", "--", lane, "HEAD")
	chosenDir := filepath.Join(lane, "subdir")
	if err := os.MkdirAll(chosenDir, 0o755); err != nil {
		t.Fatalf("create chosen subdir: %v", err)
	}
	chosenDir, err = filepath.EvalSymlinks(chosenDir)
	if err != nil {
		t.Fatalf("canonicalize chosen subdir: %v", err)
	}

	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	seedResumableSession(t, stateDir, sessionID, sessionID)
	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatalf("load seeded meta: %v", err)
	}
	meta.ProjectDir = repo
	meta.EnvInfo = schema.EnvironmentInfo{WorkingDir: repo}
	meta.WorktreePath = lane
	meta.WorktreeManaged = true
	meta.WorktreeRestoreRoot = repo
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("save session meta: %v", err)
	}

	deps, state, _ := newClearServeDeps(t)
	innerClearSession := deps.newClearSession
	var clearEnvDir string
	deps.newClearSession = func(client *llm.Client, profile *agentprovider.Profile, env execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
		clearEnvDir = env.WorkingDirectory()
		return innerClearSession(client, profile, env, cfg)
	}
	innerRestore := deps.restoreSession
	var oldSess *agent.Session
	deps.restoreSession = func(client *llm.Client, profile *agentprovider.Profile, env execenv.ExecutionEnvironment, meta schema.SessionMeta, cfg agent.RestoreSessionConfig) (*agent.Session, error) {
		sess, err := innerRestore(client, profile, env, meta, cfg)
		oldSess = sess
		return sess, err
	}

	var clearErr error
	var liveLane agent.WorktreeLane
	var liveLockReason, afterClearLockReason string
	var newMeta schema.SessionMeta
	deps.serveHTTP = func(*http.Server, net.Listener) error {
		if oldSess == nil {
			t.Error("resumed session was not restored")
		} else {
			liveLane = oldSess.WorktreeLane()
			liveLockReason = clearLaneLockReason(t, lane)
			if err := state.srv.clear(context.Background(), appwire.ThreadClearParams{
				Ref:                "local:" + sessionID,
				ClientMutationID:   "clear-resumed-subdir",
				ExpectedInstanceID: sessionID,
			}); err != nil {
				clearErr = err
			}
			if replacement := state.session(0); replacement != nil {
				newMeta = replacement.Meta()
			}
			afterClearLockReason = clearLaneLockReason(t, lane)
		}
		state.srv.shutdown()
		return http.ErrServerClosed
	}
	args := []string{
		"--model", "openai/gpt-test",
		"--addr", "127.0.0.1:0",
		"--resume", sessionID,
		"--dir", chosenDir,
		"--state-dir", stateDir,
		"--run-dir", runDir,
	}
	if err := runServeWithDeps(args, deps); err != nil {
		t.Fatalf("serve resumed session and clear: %v", err)
	}
	if clearErr != nil {
		t.Fatalf("thread/clear: %v", clearErr)
	}
	if liveLane.Path != lane || !liveLane.Managed {
		t.Errorf("live WorktreeLane = %+v, want active managed lane root %q", liveLane, lane)
	}
	if !strings.Contains(liveLockReason, sessionID) {
		t.Errorf("live lane lock = %q, want this session's marker", liveLockReason)
	}
	if clearEnvDir != lane {
		t.Errorf("replacement environment = %q, want lane root %q", clearEnvDir, lane)
	}
	if newMeta.ID == "" {
		t.Fatal("clear installed no replacement metadata")
	}
	if newMeta.WorktreePath != lane || !newMeta.WorktreeManaged {
		t.Errorf("replacement worktree = (%q,%v), want managed lane %q", newMeta.WorktreePath, newMeta.WorktreeManaged, lane)
	}
	if newMeta.WorktreeRestoreRoot != repo || newMeta.HomeDir() != repo {
		t.Errorf("replacement restore root = %q home = %q, want %q", newMeta.WorktreeRestoreRoot, newMeta.HomeDir(), repo)
	}
	if !strings.Contains(afterClearLockReason, newMeta.ID) || afterClearLockReason == liveLockReason {
		t.Errorf("lane lock after clear = %q, want transferred marker for replacement %q (was %q)", afterClearLockReason, newMeta.ID, liveLockReason)
	}
}

func clearLaneLockReason(t *testing.T, lane string) string {
	t.Helper()
	pointer, err := os.ReadFile(filepath.Join(lane, ".git"))
	if err != nil {
		t.Fatalf("read lane git pointer: %v", err)
	}
	gitdir, ok := identifier.ParseGitdirPointer(string(pointer))
	if !ok {
		t.Fatalf("lane git pointer = %q, want a gitdir pointer", string(pointer))
	}
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(lane, gitdir)
	}
	reason, err := os.ReadFile(filepath.Join(gitdir, "locked"))
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatalf("read lane lock: %v", err)
	}
	return strings.TrimSpace(string(reason))
}

// TestRunServeClearHoldsAutomaticInputAdmission pins the clear/input ordering:
// while clear prepares a replacement, an automatic input turn must not be
// admitted. It must wait for the whole preparation and publication, then run
// against the replacement.
func TestRunServeClearHoldsAutomaticInputAdmission(t *testing.T) {
	deps, state, args := newClearServeDeps(t)
	state.clearDispatch = true
	innerClearSession := deps.newClearSession
	started := make(chan struct{})
	deps.newClearSession = func(client *llm.Client, profile *agentprovider.Profile, env execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
		go func() {
			processWithMutationRead(state.srv, func() bool {
				close(started)
				return true
			})
		}()
		select {
		case <-started:
			t.Error("automatic input was admitted while clear was preparing the replacement")
		case <-time.After(50 * time.Millisecond):
		}
		return innerClearSession(client, profile, env, cfg)
	}

	obs := runClearAttempt(t, deps, state, args, nil)
	if obs.clearErr != nil {
		t.Fatalf("thread/clear: %v", obs.clearErr)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("automatic input did not run after clear published the replacement")
	}
}

func TestInputBelongsToSession_DiscardsPredecessorContinuation(t *testing.T) {
	oldContinuation := server.InputMessage{Kind: agent.EntryContinuation, SessionID: "old-session"}
	if inputBelongsToSession(oldContinuation, "new-session") {
		t.Fatal("a continuation queued for the predecessor was allowed in the replacement")
	}
	if !inputBelongsToSession(oldContinuation, "old-session") {
		t.Fatal("a continuation was refused by its own session")
	}
	if !inputBelongsToSession(server.InputMessage{Kind: agent.EntryNotification}, "new-session") {
		t.Fatal("an untagged notification wake was refused")
	}
}

func manageWorktreeCreateCall(t *testing.T, name string) llm.ToolCallData {
	t.Helper()
	args, err := json.Marshal(map[string]any{"operation": "create", "name": name})
	if err != nil {
		t.Fatalf("marshal manage_worktree call: %v", err)
	}
	return llm.ToolCallData{ID: "manage_worktree_create", Name: "manage_worktree", Arguments: args, Type: "function"}
}

func newClearLaneRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	run("init", "-q", "-b", "main")
	run("config", "user.email", "clear-lane@example.com")
	run("config", "user.name", "Clear Lane Test")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("clear lane\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	run("add", "README.md")
	run("commit", "-q", "-m", "init")
	return dir
}
