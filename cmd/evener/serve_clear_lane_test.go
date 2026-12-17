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

type clearLaneFixture struct {
	repo, stateDir, lane, sessionID string
}

func seedClearLaneSession(t *testing.T) clearLaneFixture {
	t.Helper()
	repo, err := filepath.EvalSymlinks(newClearLaneRepo(t))
	if err != nil {
		t.Fatalf("canonicalize repo: %v", err)
	}
	stateDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("canonicalize state dir: %v", err)
	}
	project, err := identifier.ResolveProject(repo)
	if err != nil {
		t.Fatalf("resolve project: %v", err)
	}
	lane := filepath.Join(stateDir, "worktrees", project.ID, "lane")
	if err := os.MkdirAll(filepath.Dir(lane), 0o755); err != nil {
		t.Fatalf("create lane parent: %v", err)
	}
	cmd := exec.Command("git", "worktree", "add", "-q", "-b", "lane", "--", lane, "HEAD")
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v\n%s", err, out)
	}
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	seedResumableSession(t, stateDir, sessionID, sessionID)
	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatalf("load seeded meta: %v", err)
	}
	meta.ProjectDir, meta.EnvInfo = repo, schema.EnvironmentInfo{WorkingDir: repo}
	meta.WorktreePath, meta.WorktreeManaged, meta.WorktreeRestoreRoot = lane, true, repo
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("save session meta: %v", err)
	}
	return clearLaneFixture{repo: repo, stateDir: stateDir, lane: lane, sessionID: sessionID}
}

func captureClearDirs(deps *serveDeps) *[]string {
	var dirs []string
	inner := deps.newClearSession
	deps.newClearSession = func(client *llm.Client, profile *agentprovider.Profile, env execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
		dirs = append(dirs, env.WorkingDirectory())
		return inner(client, profile, env, cfg)
	}
	return &dirs
}

func captureResumedSession(deps *serveDeps) **agent.Session {
	var oldSess *agent.Session
	inner := deps.restoreSession
	deps.restoreSession = func(client *llm.Client, profile *agentprovider.Profile, env execenv.ExecutionEnvironment, meta schema.SessionMeta, cfg agent.RestoreSessionConfig) (*agent.Session, error) {
		sess, err := inner(client, profile, env, meta, cfg)
		oldSess = sess
		return sess, err
	}
	return &oldSess
}

func clearParams(id, mutation string) appwire.ThreadClearParams {
	return appwire.ThreadClearParams{Ref: "local:" + id, ClientMutationID: mutation, ExpectedInstanceID: id}
}

func clearServeArgs(fixture clearLaneFixture, chosenDir, runDir string) []string {
	args := []string{"--model", "openai/gpt-test", "--addr", "127.0.0.1:0", "--resume", fixture.sessionID, "--state-dir", fixture.stateDir, "--run-dir", runDir}
	if chosenDir != "" {
		args = append(args, "--dir", chosenDir)
	}
	return args
}

type resumedClearObservation struct {
	clearDirs           *[]string
	liveLane            agent.WorktreeLane
	liveLock, afterLock string
	newMeta             schema.SessionMeta
}

func runResumedClear(t *testing.T, f clearLaneFixture, chosen, mutation string) resumedClearObservation {
	t.Helper()
	deps, state, _ := newClearServeDeps(t)
	obs := resumedClearObservation{clearDirs: captureClearDirs(&deps)}
	oldSess := captureResumedSession(&deps)
	var clearErr error
	deps.serveHTTP = func(*http.Server, net.Listener) error {
		if *oldSess == nil {
			t.Error("resumed session was not restored")
		} else {
			obs.liveLane = (*oldSess).WorktreeLane()
			obs.liveLock = clearLaneLockReason(t, f.lane)
			clearErr = state.srv.clear(context.Background(), clearParams(f.sessionID, mutation))
			if replacement := state.session(0); replacement != nil {
				obs.newMeta = replacement.Meta()
			}
			obs.afterLock = clearLaneLockReason(t, f.lane)
		}
		state.srv.shutdown()
		return http.ErrServerClosed
	}
	if err := runServeWithDeps(clearServeArgs(f, chosen, t.TempDir()), deps); err != nil {
		t.Fatalf("serve resumed session: %v", err)
	}
	if clearErr != nil {
		t.Fatalf("thread/clear: %v", clearErr)
	}
	return obs
}

func TestRunServeClearAfterExplicitDirResumeStaysInRuntimeDir(t *testing.T) {
	f := seedClearLaneSession(t)
	chosenDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("canonicalize chosen dir: %v", err)
	}
	obs := runResumedClear(t, f, chosenDir, "clear-resumed-dir")
	if obs.liveLock == "" {
		t.Fatal("retained lane was not locked while the resumed session was live")
	}
	if len(*obs.clearDirs) != 1 || (*obs.clearDirs)[0] != chosenDir {
		t.Errorf("replacement environments = %v, want [%q]", *obs.clearDirs, chosenDir)
	}
	if obs.newMeta.ProjectDir != f.repo || obs.newMeta.HomeDir() != f.repo || obs.newMeta.EnvInfo.WorkingDir != chosenDir {
		t.Errorf("replacement project=%q dir=%q, want project %q at %q", obs.newMeta.ProjectDir, obs.newMeta.EnvInfo.WorkingDir, f.repo, chosenDir)
	}
	if obs.newMeta.WorktreePath != "" || obs.newMeta.WorktreeManaged {
		t.Errorf("replacement worktree = (%q,%v), want no active lane", obs.newMeta.WorktreePath, obs.newMeta.WorktreeManaged)
	}
	if obs.afterLock != "" {
		t.Errorf("retained lane lock after clear = %q, want released", obs.afterLock)
	}
}

func TestRunServeClearResumedSubdirInsideManagedLaneTransfersRootLock(t *testing.T) {
	f := seedClearLaneSession(t)
	chosenDir := filepath.Join(f.lane, "subdir")
	if err := os.MkdirAll(chosenDir, 0o755); err != nil {
		t.Fatalf("create chosen subdir: %v", err)
	}
	chosenDir, err := filepath.EvalSymlinks(chosenDir)
	if err != nil {
		t.Fatalf("canonicalize chosen subdir: %v", err)
	}
	obs := runResumedClear(t, f, chosenDir, "clear-resumed-subdir")
	if obs.liveLane.Path != f.lane || !obs.liveLane.Managed || !strings.Contains(obs.liveLock, f.sessionID) {
		t.Errorf("live lane = %+v lock %q, want active managed lane %q with session marker", obs.liveLane, obs.liveLock, f.lane)
	}
	if len(*obs.clearDirs) != 1 || (*obs.clearDirs)[0] != f.lane {
		t.Errorf("replacement environments = %v, want lane root [%q]", *obs.clearDirs, f.lane)
	}
	if obs.newMeta.WorktreePath != f.lane || !obs.newMeta.WorktreeManaged || obs.newMeta.WorktreeRestoreRoot != f.repo || obs.newMeta.HomeDir() != f.repo {
		t.Errorf("replacement worktree = (%q,%v) restore %q home %q, want managed lane %q", obs.newMeta.WorktreePath, obs.newMeta.WorktreeManaged, obs.newMeta.WorktreeRestoreRoot, obs.newMeta.HomeDir(), f.lane)
	}
	if !strings.Contains(obs.afterLock, obs.newMeta.ID) || obs.afterLock == obs.liveLock {
		t.Errorf("lane lock after clear = %q, want transferred marker for %q (was %q)", obs.afterLock, obs.newMeta.ID, obs.liveLock)
	}
}

func TestRunServeClearAfterExitingAdoptedLaneStaysAtRestoreRoot(t *testing.T) {
	f := seedClearLaneSession(t)
	installServeScriptedProvider(t, &scriptedProvider{
		name: "openai",
		steps: []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return scriptedToolCalls(manageWorktreeExitCall(t)) },
			func(llm.Request) llm.Response { return scriptedCommunicate("left the lane") },
		},
	})
	deps, state, _ := newClearServeDeps(t)
	deps.newClient = func(string, io.Writer) (*llm.Client, func() error, error) {
		client, err := serveLoadClient("")
		return client, func() error { return nil }, err
	}
	clearDirs := captureClearDirs(&deps)
	oldSess := captureResumedSession(&deps)
	var clearErr, exitErr error
	var exited, second schema.SessionMeta
	deps.serveHTTP = func(*http.Server, net.Listener) error {
		if *oldSess == nil {
			t.Error("resumed session was not restored")
		} else if clearErr = state.srv.clear(context.Background(), clearParams(f.sessionID, "clear-in-lane")); clearErr == nil {
			if replacement := state.session(0); replacement != nil {
				_, exitErr = replacement.ProcessInput(context.Background(), "leave the lane", nil)
				exited = replacement.Meta()
				if exitErr == nil {
					clearErr = state.srv.clear(context.Background(), clearParams(replacement.ID(), "clear-after-exit"))
					if next := state.session(1); next != nil {
						second = next.Meta()
					}
				}
			}
		}
		state.srv.shutdown()
		return http.ErrServerClosed
	}
	if err := runServeWithDeps(clearServeArgs(f, "", t.TempDir()), deps); err != nil {
		t.Fatalf("serve resumed session and clears: %v", err)
	}
	if clearErr != nil || exitErr != nil {
		t.Fatalf("clear=%v exit=%v", clearErr, exitErr)
	}
	if exited.WorktreePath != "" || exited.EnvInfo.WorkingDir != f.repo {
		t.Fatalf("meta after leaving lane = worktree %q dir %q, want no lane at %q", exited.WorktreePath, exited.EnvInfo.WorkingDir, f.repo)
	}
	if len(*clearDirs) != 2 || (*clearDirs)[0] != f.lane || (*clearDirs)[1] != f.repo {
		t.Fatalf("clear replacement dirs = %v, want [%q %q]", *clearDirs, f.lane, f.repo)
	}
	if second.ID == "" || second.EnvInfo.WorkingDir != f.repo || second.WorktreePath != "" || second.WorktreeManaged {
		t.Fatalf("second clear meta = id %q dir %q worktree (%q,%v), want no lane at %q", second.ID, second.EnvInfo.WorkingDir, second.WorktreePath, second.WorktreeManaged, f.repo)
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

func manageWorktreeExitCall(t *testing.T) llm.ToolCallData {
	t.Helper()
	args, err := json.Marshal(map[string]any{"operation": "exit"})
	if err != nil {
		t.Fatalf("marshal manage_worktree exit call: %v", err)
	}
	return llm.ToolCallData{ID: "manage_worktree_exit", Name: "manage_worktree", Arguments: args, Type: "function"}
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
