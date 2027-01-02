package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// w3sub_readFileEnv is a minimal execenv whose ReadFile returns a caller-supplied
// payload, so the read_file handler's image/document side-channel branches can be
// driven without a real filesystem-backed environment.
type w3sub_readFileEnv struct {
	output string
}

func (e *w3sub_readFileEnv) Initialize() error        { return nil }
func (e *w3sub_readFileEnv) Cleanup()                 {}
func (e *w3sub_readFileEnv) WorkingDirectory() string { return "/work" }
func (e *w3sub_readFileEnv) Platform() string         { return "linux" }
func (e *w3sub_readFileEnv) OSVersion() string        { return "test" }
func (e *w3sub_readFileEnv) ReadFile(string, *int, *int) (string, error) {
	return e.output, nil
}
func (e *w3sub_readFileEnv) WriteFile(string, string) (string, error) {
	return "", errors.New("not implemented")
}
func (e *w3sub_readFileEnv) EditFile(string, string, string, bool) (string, error) {
	return "", errors.New("not implemented")
}
func (e *w3sub_readFileEnv) FileExists(string) bool { return false }
func (e *w3sub_readFileEnv) Glob(context.Context, string, string, ...bool) ([]string, error) {
	return nil, errors.New("not implemented")
}
func (e *w3sub_readFileEnv) Grep(_ context.Context, _ string, _ string, _ string, _ bool, _ int, _ string, _ ...int) (string, error) {
	return "", errors.New("not implemented")
}
func (e *w3sub_readFileEnv) ListDirectory(string, int) ([]execenv.DirEntry, error) {
	return nil, errors.New("not implemented")
}
func (e *w3sub_readFileEnv) ExecCommand(context.Context, string, int, string, map[string]string) (execenv.ExecResult, error) {
	return execenv.ExecResult{}, errors.New("not implemented")
}

// Provider-native web search (the server-side web egress the provider runs for
// the model) is part of the tool plane net=off governs. Under net=off the model
// request must NOT carry WebSearch=true even when the profile supports it, else
// egress leaks through a path the user cannot inspect.
func TestBuildModelRequest_NetOffDisablesProviderWebSearch(t *testing.T) {
	t.Parallel()
	profile := provider.NewOpenAIProfile("gpt-5") // SupportsWebSearch() == true
	if !profile.SupportsWebSearch() {
		t.Fatal("fixture profile must support web search")
	}
	msgs := []llm.Message{llm.User("hi")}

	off := &Session{env: agenttest.NetworkEnv(t, false)}
	if off.buildModelRequest(profile, "sys", msgs, nil, "", 0).WebSearch {
		t.Errorf("net=off must disable provider-native web search even when the profile supports it")
	}

	on := &Session{env: agenttest.NetworkEnv(t, true)}
	if !on.buildModelRequest(profile, "sys", msgs, nil, "", 0).WebSearch {
		t.Errorf("net=on must keep provider-native web search available")
	}

	// Unsandboxed: the profile capability passes through unchanged (byte-identical).
	plain := &Session{env: execenv.NewLocalExecutionEnvironment(t.TempDir())}
	if !plain.buildModelRequest(profile, "sys", msgs, nil, "", 0).WebSearch {
		t.Errorf("an unsandboxed session must pass the profile web-search capability through unchanged")
	}

	google := withWebSearch(newGeminiProfile("gemini-3-pro"), true)
	if on.buildModelRequest(google, "sys", msgs, nil, "", 0).WebSearch {
		t.Errorf("ProtocolGoogle must never set req.WebSearch=true even when net=on and profile supports web search")
	}
	if plain.buildModelRequest(google, "sys", msgs, nil, "", 0).WebSearch {
		t.Errorf("ProtocolGoogle must never set req.WebSearch=true even when unsandboxed and profile supports web search")
	}
}

// sharedHostProber reports the real host's sandbox facts to test sessions that
// inject no prober of their own. The real probe forks the bwrap, uname and
// xcode-select subprocesses, and the facts it derives are the same for every
// session built under the package's test environment, so it runs once and the
// result is replayed.
//
// The probe also reads the process environment (HOME, the XDG and toolchain
// cache variables, EVENER_*). Only a session built under the environment
// TestMain pinned shares the cached facts; any other environment gets a fresh
// real probe, so a test that moves those inputs with t.Setenv still sees facts
// derived from them. A probe the environment moved under while it ran is
// returned to its caller and never cached.
type sharedHostProber struct{}

var sharedHostProbe struct {
	// environ is the sorted process environment TestMain pinned before the
	// tests ran. Nil means no environment is pinned and every probe is fresh.
	environ []string

	mu    sync.Mutex
	facts *sandbox.HostFacts
}

// sharingHostProbe returns tc with the shared host prober when tc injects no
// prober of its own; a prober a test chose is kept.
func sharingHostProbe(tc testConfig) testConfig {
	if tc.sandboxProber == nil {
		tc.sandboxProber = sharedHostProber{}
	}
	return tc
}

// pinSharedHostProbeEnvironment records the environment whose probe result is
// shared. TestMain calls it after it has finished setting up that environment.
func pinSharedHostProbeEnvironment() {
	sharedHostProbe.environ = sortedEnviron()
}

func (sharedHostProber) Probe() sandbox.HostFacts {
	if !underPinnedEnvironment() {
		return sandbox.RealProber{}.Probe()
	}
	sharedHostProbe.mu.Lock()
	defer sharedHostProbe.mu.Unlock()
	if sharedHostProbe.facts != nil {
		return *sharedHostProbe.facts
	}
	facts := sandbox.RealProber{}.Probe()
	if underPinnedEnvironment() {
		sharedHostProbe.facts = &facts
	}
	return facts
}

func underPinnedEnvironment() bool {
	return sharedHostProbe.environ != nil && slices.Equal(sortedEnviron(), sharedHostProbe.environ)
}

func sortedEnviron() []string {
	environ := os.Environ()
	slices.Sort(environ)
	return environ
}

// TestSharedHostProberFollowsTheProcessEnvironment pins the boundary of the
// shared probe: under TestMain's environment a session sees the real facts for
// that environment, and once a test moves a probe input the next session sees
// facts derived from the moved value, not the cached ones.
//
// Not parallel: it changes HOME with t.Setenv.
func TestSharedHostProberFollowsTheProcessEnvironment(t *testing.T) {
	pinnedHome := os.Getenv("HOME")
	if got := (sharedHostProber{}).Probe().Home; got != pinnedHome {
		t.Fatalf("probe under the pinned environment: Home = %q, want %q", got, pinnedHome)
	}

	movedHome := t.TempDir()
	t.Setenv("HOME", movedHome)
	if got := (sharedHostProber{}).Probe().Home; got != movedHome {
		t.Fatalf("probe after HOME moved: Home = %q, want the moved %q", got, movedHome)
	}
}

// restoreWithSandbox restores a session whose persisted ConfigSnapshot carries the
// given sandbox mode, re-resolving it against the injected prober's host facts so
// the resume path stays hermetic (it never shells out to bwrap). It returns the env
// it restored onto — to assert the enforced state — and the restore error. It
// exercises the SAME entry point a real resume uses.
func restoreWithSandbox(t *testing.T, mode string, prober sandbox.Prober) (*execenv.LocalExecutionEnvironment, error) {
	t.Helper()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	meta := schema.SessionMeta{
		// Unpersisted sessions in one process share a state root, and each
		// removes its work dir there on close, so parallel tests need their own ID.
		ID:        identifier.MustNewSessionID(),
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    (SessionConfig{Sandbox: mode}).toSnapshot(),
	}
	env := execenv.NewLocalExecutionEnvironment(dir)
	sess, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), env, meta, RestoreSessionConfig{
		testOnly: testConfig{sandboxProber: prober},
	})
	if sess != nil {
		t.Cleanup(func() { sess.Close() })
	}
	return env, err
}

// bwrapCapableProber returns a sandboxtest.FakeProber reporting a bwrap-capable Linux host
// anchored at home, so the resume path resolves + builds a real wrapper hermetically
// (NewWrapper validates the path is absolute but never stats or spawns bwrap).
func bwrapCapableProber(home string) sandbox.Prober {
	return sandboxtest.FakeProber{Facts: sandbox.HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true}}
}

// TestRestoreProvisionsPersistedSandbox: with the M5 flip, restore re-resolves a
// persisted non-off mode against freshly-probed host facts and builds an ENFORCED
// env (the immutable-across-restart guarantee), instead of the pre-M5 feature-gate
// refusal. A persisted "sandbox":"restricted" now resumes genuinely sandboxed, not
// claiming a mode with nothing enforced.
func TestRestoreProvisionsPersistedSandbox(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"read-only", "workspace-write", "restricted"} {
		t.Run(mode, func(t *testing.T) {
			env, err := restoreWithSandbox(t, mode, bwrapCapableProber(t.TempDir()))
			if err != nil {
				t.Fatalf("restore with persisted sandbox=%q must now provision, not refuse: %v", mode, err)
			}
			if env.Sandbox == nil || !env.Sandbox.Enforced() {
				t.Fatalf("restore sandbox=%q must build an enforced env", mode)
			}
			if env.Sandbox.Mode.String() != mode {
				t.Errorf("restored policy mode = %q, want %q", env.Sandbox.Mode, mode)
			}
			if env.Wrapper == nil {
				t.Errorf("restore sandbox=%q on a bwrap host must attach a kernel wrapper", mode)
			}
		})
	}
}

// TestRestoreFailsClosedWhenHostCannotEnforce: the fail-closed floor is now
// user-reachable on resume — a persisted non-off mode on a host that cannot enforce
// it refuses the restore with the resolver's typed *sandbox.RefusalError, rather
// than resuming unconfined.
func TestRestoreFailsClosedWhenHostCannotEnforce(t *testing.T) {
	t.Parallel()
	bare := sandboxtest.FakeProber{Facts: sandbox.HostFacts{OS: "linux", Home: t.TempDir()}} // no bwrap
	_, err := restoreWithSandbox(t, "restricted", bare)
	if err == nil {
		t.Fatal("restore on a host that cannot enforce restricted must fail closed")
	}
	if _, ok := errors.AsType[*sandbox.RefusalError](err); !ok {
		t.Errorf("want a *sandbox.RefusalError, got %T: %v", err, err)
	}
}

// TestRestoreOffSandboxUnchanged proves the flip does not disturb the common path:
// an off or empty persisted mode restores byte-identically — no host probe, no
// enforced env.
func TestRestoreOffSandboxUnchanged(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"", "off"} {
		env, err := restoreWithSandbox(t, mode, nil)
		if err != nil {
			t.Errorf("restore with sandbox=%q must succeed, got %v", mode, err)
		}
		if env.Sandbox != nil {
			t.Errorf("off restore must leave the env unsandboxed, got %v", env.Sandbox)
		}
	}
}

func TestProvisionRestoredSandbox_Off(t *testing.T) {
	t.Parallel()
	cfg := SessionConfig{Sandbox: "off"}
	if _, err := provisionRestoredSandbox(cfg, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestProvisionRestoredSandbox_NonLocalWithMode(t *testing.T) {
	t.Parallel()
	cfg := SessionConfig{Sandbox: "read-only"}
	_, err := provisionRestoredSandbox(cfg, nil)
	if err == nil {
		t.Fatal("expected error for non-local env with non-off mode")
	}
	if _, ok := errors.AsType[*sandbox.RefusalError](err); ok {
		t.Fatalf("non-local environment reached sandbox resolution: %v", err)
	}
}

// TestRestoreOnAnUnconfirmedHostResumesWithTheSandboxPending: a session
// persisted sandboxed resumes on a host whose bwrap check has not answered,
// with its box enforced but unconfirmed, instead of failing the resume.
func TestRestoreOnAnUnconfirmedHostResumesWithTheSandboxPending(t *testing.T) {
	t.Parallel()
	env, err := restoreWithSandbox(t, "workspace-write", sandboxtest.FakeProber{Facts: sbxUnconfirmedBwrapFacts(t.TempDir())})
	if err != nil {
		t.Fatalf("an unanswered host check must not fail the resume: %v", err)
	}
	if env.Sandbox == nil || !env.Sandbox.Enforced() || !env.Sandbox.Unconfirmed() {
		t.Fatalf("the resumed sandbox must be enforced and unconfirmed, got %+v", env.Sandbox)
	}
}

// testSwapEnv is a test-only stand-in for the locked swap helper Task 5
// introduces (swapEnvAndRefreshLocked). It assigns s.env under s.mu so this
// race test can exercise a mutating s.env against concurrent currentEnv()
// reads before that production helper exists. Not for use outside tests.
func (s *Session) testSwapEnv(env execenv.ExecutionEnvironment) {
	s.mu.Lock()
	s.env = env
	s.mu.Unlock()
}

// TestSession_CurrentEnv_NoRaceWithConcurrentSwap hammers currentEnv()'s known
// read sites — tool dispatch (execTool -> reg.ExecuteCall, hookInput), and
// delegate env inheritance (the stable create path) — against a goroutine
// concurrently swapping s.env via testSwapEnv. Before the currentEnv()
// conversion, every one of these was an unguarded `s.env` field read racing
// the swap under `-race`.
func TestSession_CurrentEnv_NoRaceWithConcurrentSwap(t *testing.T) {
	if !raceDetectorEnabled {
		t.Skip("race-detector stress test; run with -race")
	}
	t.Parallel()
	// Both swapped environments share the session's working directory: stable
	// construction freezes the directory in describe and re-reads the
	// environment in prepareIsolation, so a swap to a different directory
	// between those reads is a legitimate refusal, not a race.
	dir := t.TempDir()
	sess := newSession(t, withDir(dir))

	envA := execenv.NewLocalExecutionEnvironment(dir)
	envB := execenv.NewLocalExecutionEnvironment(dir)
	if err := envA.Initialize(); err != nil {
		t.Fatalf("envA.Initialize: %v", err)
	}
	if err := envB.Initialize(); err != nil {
		t.Fatalf("envB.Initialize: %v", err)
	}

	const swapIterations = 2000
	const toolIterations = 30
	const spawnIterations = 30

	var wg sync.WaitGroup

	// Swapper: repeatedly reassigns s.env, the mutation this whole accessor
	// exists to make safe.
	wg.Go(func() {
		for i := range swapIterations {
			if i%2 == 0 {
				sess.testSwapEnv(envA)
			} else {
				sess.testSwapEnv(envB)
			}
		}
	})

	// Status/hook events: exercises hookInput's CWD read directly, in a tight
	// loop (no subprocess or filesystem I/O) to maximize overlap with the
	// swapper above.
	wg.Go(func() {
		for range swapIterations {
			_ = sess.hookInput(plugin.HookNotification)
		}
	})

	// Tool dispatch: exercises execTool's reg.ExecuteCall(ctx, currentEnv(), call).
	wg.Go(func() {
		for i := range toolIterations {
			sess.execTool(context.Background(), llm.ToolCallData{
				ID:        fmt.Sprintf("c%d", i),
				Name:      "shell",
				Arguments: json.RawMessage(`{"command":"true"}`),
			}, "")
		}
	})

	// Child creation: exercises the delegate create path's env resolution. Each
	// prepared run is discarded immediately rather than launched, since we only
	// care about the env read here.
	var prepareErr error
	wg.Go(func() {
		for range spawnIterations {
			_, started, _, prepared, err := buildCommittedDelegate(sess, delegateArgs{Task: "noop"}, committedDelegateLane{})
			if err != nil {
				prepareErr = err
				return
			}
			prepared.disposeUnadopted()
			endUnlaunchedDelegate(sess, started)
		}
	})

	wg.Wait()
	if prepareErr != nil {
		t.Fatalf("delegate create path: %v", prepareErr)
	}
}

// TestSwapEnvAndRefresh_UpdatesEnvInfoAndPromptCache proves swapEnvAndRefresh
// (a) installs the new env, (b) recomputes envInfo (working dir, git branch,
// etc.) against the NEW root rather than leaving it frozen at the old one,
// and (c) the launch prompt stays byte-identical, the move arriving as an appended diff.
func TestSwapEnvAndRefresh_UpdatesEnvInfoAndPromptCache(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withEnvironmentSnapshot())
	launchPrompt := sess.cachedSystemPrompt
	if !sess.systemPromptFrozen || launchPrompt == "" {
		t.Fatal("launch prompt is not frozen after construction")
	}

	oldWD := sess.currentEnv().WorkingDirectory()

	repoDir := t.TempDir()
	gittest.Run(t, repoDir, "init")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	gittest.Run(t, repoDir, "add", "README.md")
	gittest.Run(t, repoDir, "commit", "-m", "initial commit")
	gittest.Run(t, repoDir, "checkout", "-b", "feature-branch")

	base, ok := sess.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("session env is not *execenv.LocalExecutionEnvironment: %T", sess.currentEnv())
	}
	next := base.WithWorkingDirectory(repoDir)

	sess.swapEnvAndRefresh(next, nil)

	if got := sess.currentEnv().WorkingDirectory(); got != repoDir {
		t.Fatalf("currentEnv().WorkingDirectory() = %q, want %q", got, repoDir)
	}
	if sess.currentEnv().WorkingDirectory() == oldWD {
		t.Fatalf("currentEnv().WorkingDirectory() still equals the pre-swap root %q", oldWD)
	}

	sess.mu.Lock()
	ei := sess.envInfo
	prompt := sess.cachedSystemPrompt
	sess.mu.Unlock()

	if ei.WorkingDir != repoDir {
		t.Errorf("envInfo.WorkingDir = %q, want %q", ei.WorkingDir, repoDir)
	}
	if !ei.IsGitRepo {
		t.Errorf("envInfo.IsGitRepo = false, want true (swapped into a git repo)")
	}
	if ei.GitBranch != "feature-branch" {
		t.Errorf("envInfo.GitBranch = %q, want %q", ei.GitBranch, "feature-branch")
	}
	if prompt != launchPrompt {
		t.Errorf("cachedSystemPrompt does not stay byte-identical across the swap:\n%s", prompt)
	}
	// The next round of this same turn is where the move has to reach the model.
	var loops turn.ToolLoops
	if _, err := sess.injectPostToolSteering(t.Context(), nil, nil, &loops); err != nil {
		t.Fatalf("injectPostToolSteering: %v", err)
	}
	environment := lastTurnOfKind(t, sess, schema.TurnEnvironment)
	if block := environment.Message.Text(); !strings.Contains(block, repoDir) || !strings.Contains(block, "feature-branch") {
		t.Fatalf("this turn's environment context does not name the swapped cwd and branch:\n%s", block)
	}
	if len(environment.Message.Content) != 1 || !environment.Message.Content[0].Machinery {
		t.Fatal("environment context must be marked as session machinery, not user-authored input")
	}
}

// TestFoldedRequestRestatesSwappedEnvironment pins the post-fold delivery. A
// fold drops the <environment_context> block that named the root the session
// launched in, and the swap that moved the session has already been acked, so
// nothing else would ever restate it: the next request would point the model at
// the checkout the session left. The restatement must reach the projected
// history, not just the durable one, or the round still dispatches stale context.
func TestFoldedRequestRestatesSwappedEnvironment(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t, withProfile(millionWindowProfile()))
	sendOneUserInput(t, s, "hello")
	if countEnvironmentTurns(s) != 1 {
		t.Fatalf("setup: want one ENVIRONMENT turn before the fold, got %d", countEnvironmentTurns(s))
	}
	swapTo := t.TempDir()
	next := s.currentEnv().(*execenv.LocalExecutionEnvironment).WithWorkingDirectory(swapTo)
	if err := s.swapEnvAndRefresh(next, nil); err != nil {
		t.Fatalf("swapEnvAndRefresh: %v", err)
	}
	// Fold the tail-preserving share away so the pre-swap ENVIRONMENT turn goes
	// with the rest of the history it sits in.
	muteNoteElicitation(s)
	s.contextMgr.CheckpointThreshold, s.contextMgr.SummarizeThreshold = 0.5, 2.0
	s.contextMgr.PreserveRecentTurns = 0
	forcePressureAbove(t, s, 0.85)
	var rt events.RoundTimings
	prepared, err := s.prepareModelRequestWithError(t.Context(), 1, &rt)
	projected := prepared.history
	if err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
	if !hasCheckpoint(currentHistory(t, s)) {
		t.Fatal("the request did not fold: the post-fold delivery is what is under test")
	}
	if got := countEnvironmentTurns(s); got != 1 {
		t.Fatalf("folded request left %d ENVIRONMENT turns, want exactly the restated one", got)
	}
	if !slices.ContainsFunc(projected, func(msg llm.Message) bool { return strings.Contains(msg.Text(), swapTo) }) {
		t.Fatalf("the request to the model does not name the swapped root %q", swapTo)
	}
	// Deduplication survives the fold: a request that owes nothing restates nothing.
	var rt2 events.RoundTimings
	if _, err := s.prepareModelRequestWithError(t.Context(), 2, &rt2); err != nil {
		t.Fatalf("second prepareModelRequestWithError: %v", err)
	}
	if got := countEnvironmentTurns(s); got != 1 {
		t.Fatalf("unchanged environment re-emitted: %d ENVIRONMENT turns, want 1", got)
	}
}

func TestFoldedGoalContinuationRestatesEnvironmentBeforeGoalPrompt(t *testing.T) {
	t.Parallel()
	const goalMarker = "GOAL_CONTINUATION_PROMPT_MARKER_8e41"
	for _, tc := range []struct {
		name                string
		activeGoal          string
		preserveRecentTurns int
		wantEnvTurnsBefore  int
	}{
		{name: "continuation-turn-only", preserveRecentTurns: 1, wantEnvTurnsBefore: 1},
		{name: "active-goal-with-precompact-steering", activeGoal: goalMarker, preserveRecentTurns: 0, wantEnvTurnsBefore: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newTestSessionForEnvctx(t, withProfile(millionWindowProfile()))
			swapTo := t.TempDir()
			next := s.currentEnv().(*execenv.LocalExecutionEnvironment).WithWorkingDirectory(swapTo)
			if err := s.swapEnvAndRefresh(next, nil); err != nil {
				t.Fatalf("swapEnvAndRefresh: %v", err)
			}
			sendOneUserInput(t, s, "hello")
			if tc.activeGoal != "" {
				if _, err := s.SetGoal(t.Context(), tc.activeGoal); err != nil {
					t.Fatalf("SetGoal: %v", err)
				}
			}
			s.acceptContinuationInput(t.Context(), goalMarker, "turn_goal_cont_1")
			if countEnvironmentTurns(s) != tc.wantEnvTurnsBefore {
				t.Fatalf("setup: want %d ENVIRONMENT turn(s) before the fold, got %d", tc.wantEnvTurnsBefore, countEnvironmentTurns(s))
			}

			muteNoteElicitation(s)
			s.contextMgr.CheckpointThreshold, s.contextMgr.SummarizeThreshold = 0.5, 2.0
			s.contextMgr.PreserveRecentTurns = tc.preserveRecentTurns
			forcePressureAbove(t, s, 0.85)

			var rt events.RoundTimings
			prepared, err := s.prepareModelRequestWithError(t.Context(), 0, &rt)
			projected := prepared.history
			if err != nil {
				t.Fatalf("prepareModelRequestWithError: %v", err)
			}
			if !hasCheckpoint(currentHistory(t, s)) {
				t.Fatal("the request did not fold: the post-fold delivery is what is under test")
			}
			if got := countEnvironmentTurns(s); got != 1 {
				t.Fatalf("folded request left %d ENVIRONMENT turns, want exactly the restated one", got)
			}
			if !slices.ContainsFunc(projected, func(msg llm.Message) bool {
				txt := msg.Text()
				return strings.Contains(txt, "<environment_context>") && strings.Contains(txt, swapTo)
			}) {
				t.Fatalf("the request to the model does not restate the swapped root %q", swapTo)
			}
			last := projected[len(projected)-1].Text()
			if strings.Contains(last, "<environment_context>") || !strings.Contains(last, goalMarker) {
				t.Fatalf("Messages[len-1] displaced the driving goal continuation prompt:\n%s", last)
			}
			hist := currentHistory(t, s)
			if hist[len(hist)-1].Kind != schema.TurnSteering {
				t.Fatalf("trailing session history turn = %s (GoalContinuation=%v SteeringKind=%q), want trailing goal steering",
					hist[len(hist)-1].Kind, hist[len(hist)-1].GoalContinuation, hist[len(hist)-1].SteeringKind)
			}
		})
	}
}

func TestInjectPostToolSteeringPlacesEnvironmentBeforeDrainedSteering(t *testing.T) {
	t.Parallel()
	swapTo := t.TempDir()
	var s *Session
	var round2Req llm.Request
	s = newTestSessionForEnvctx(t, withSteps(
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "t1", Name: "swap_and_steer", Arguments: []byte(`{}`)})
		},
		func(req llm.Request) llm.Response {
			round2Req = req
			return agenttest.FinalResponse("done")
		},
	))
	s.registerTool("swap_and_steer", "test-only", map[string]any{"type": "object"}, func(context.Context, any) (any, error) {
		next := s.currentEnv().(*execenv.LocalExecutionEnvironment).WithWorkingDirectory(swapTo)
		if err := s.swapEnvAndRefresh(next, nil); err != nil {
			return nil, err
		}
		if err := s.Steer("POST_TOOL_USER_STEER_5d1a"); err != nil {
			return nil, err
		}
		return "swapped", nil
	})
	sendOneUserInput(t, s, "hello")
	hist := currentHistory(t, s)
	envIdx, steerIdx := -1, -1
	for i, tn := range hist {
		if tn.Kind == schema.TurnEnvironment && strings.Contains(tn.Message.Text(), swapTo) {
			envIdx = i
		}
		if tn.Kind == schema.TurnSteering && strings.Contains(tn.Message.Text(), "POST_TOOL_USER_STEER_5d1a") {
			steerIdx = i
		}
	}
	if envIdx < 0 || steerIdx < 0 || envIdx >= steerIdx || len(round2Req.Messages) < 2 ||
		!strings.Contains(round2Req.Messages[len(round2Req.Messages)-1].Text(), "POST_TOOL_USER_STEER_5d1a") {
		t.Fatalf("expected TurnEnvironment(%s) before TurnSteering in history (%d vs %d) and round 2 messages", swapTo, envIdx, steerIdx)
	}
}

func TestFoldedRequestPlacesEnvironmentBeforeTrailingSteering(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t, withProfile(millionWindowProfile()))
	swapTo := t.TempDir()
	next := s.currentEnv().(*execenv.LocalExecutionEnvironment).WithWorkingDirectory(swapTo)
	if err := s.swapEnvAndRefresh(next, nil); err != nil {
		t.Fatalf("swapEnvAndRefresh: %v", err)
	}
	sendOneUserInput(t, s, "hello")
	s.appendSteeringTurn("TRAILING_REMINDER_STEER_6b2c", events.SteeringKindNotification)

	muteNoteElicitation(s)
	s.contextMgr.CheckpointThreshold, s.contextMgr.SummarizeThreshold = 0.5, 2.0
	s.contextMgr.PreserveRecentTurns = 1
	forcePressureAbove(t, s, 0.85)

	var rt events.RoundTimings
	prepared, err := s.prepareModelRequestWithError(t.Context(), 0, &rt)
	projected := prepared.history
	if err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
	if last := projected[len(projected)-1].Text(); strings.Contains(last, "<environment_context>") || !strings.Contains(last, "TRAILING_REMINDER_STEER_6b2c") {
		t.Fatalf("Messages[len-1] displaced trailing steering:\n%s", last)
	}
}

const gitCountingShimScript = `#!/bin/sh
printf '%s\n' "$*" >> "$SWAP_TEST_LOG"
"$SWAP_TEST_REAL_GIT" "$@"
`

func TestSwapEnvAndRefresh_TestConfigSkipsGitDiscovery(t *testing.T) {
	sess := newSession(t,
		withConfig(SessionConfig{MaxSubagentDepth: 1}),
	)

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skipf("git not found on PATH: %v", err)
	}

	repoDir := t.TempDir()
	gittest.Run(t, repoDir, "init")

	shimDir := t.TempDir()
	shimPath := filepath.Join(shimDir, "git")
	if err := os.WriteFile(shimPath, []byte(gitCountingShimScript), 0o755); err != nil {
		t.Fatalf("write git shim: %v", err)
	}
	logPath := filepath.Join(t.TempDir(), "git.log")

	origPath := os.Getenv("PATH")
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+origPath)
	t.Setenv("SWAP_TEST_REAL_GIT", realGit)
	t.Setenv("SWAP_TEST_LOG", logPath)

	base, ok := sess.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("session env is not *execenv.LocalExecutionEnvironment: %T", sess.currentEnv())
	}
	next := base.WithWorkingDirectory(repoDir)

	sess.swapEnvAndRefresh(next, nil)

	sess.mu.Lock()
	ei := sess.envInfo
	sess.mu.Unlock()

	if ei.WorkingDir != repoDir {
		t.Errorf("envInfo.WorkingDir = %q, want %q", ei.WorkingDir, repoDir)
	}
	if ei.IsGitRepo {
		t.Error("envInfo.IsGitRepo = true, want false when git snapshot is skipped")
	}
	if data, err := os.ReadFile(logPath); err == nil && strings.TrimSpace(string(data)) != "" {
		t.Fatalf("swapEnvAndRefresh called git despite skipGitSnapshot; commands:\n%s", data)
	} else if err != nil && !os.IsNotExist(err) {
		t.Fatalf("read git log: %v", err)
	}
}

// gitShimScript is a PATH-shim `git` that, for every invocation, touches a
// marker file and then blocks until the test harness creates a companion
// ack file (bounded so a harness bug can't hang the test forever), before
// delegating to the real git binary. The block turns "the subprocess is
// running" into a rendezvous: the harness knows the subprocess is paused
// right there, so it can sample s.mu's state at that exact instant instead
// of racing a background poller against a fixed-duration sleep.
const gitShimScript = `#!/bin/sh
touch "$SWAP_TEST_MARKER"
i=0
while [ ! -e "$SWAP_TEST_MARKER.ack" ] && [ "$i" -lt 2000 ]; do
    sleep 0.005
    i=$((i + 1))
done
rm -f "$SWAP_TEST_MARKER.ack"
"$SWAP_TEST_REAL_GIT" "$@"
rc=$?
rm -f "$SWAP_TEST_MARKER"
exit $rc
`

// TestSwapEnvAndRefresh_NoGitForkWhileLocked proves the normative two-step
// split from spec §7: the git snapshot (several `git` forks, `status` can
// take seconds on a big repo) must run OUTSIDE s.mu, never inside it —
// holding s.mu across a subprocess would stall every event emit, Meta()
// autosave, and hub poll.
//
// Mechanism: a PATH-shim `git` touches a marker file on every invocation and
// then blocks, mid-fork, until the watcher goroutine acks it. That rendezvous
// lets the watcher TryLock s.mu at the exact instant each subprocess is
// running — a deterministic sample, not a poll racing a fixed-duration sleep
// (a fixed sleep plus a background poller is inherently flaky: under
// scheduler contention, such as -race or a loaded CI runner, the poller can
// go unscheduled long enough to miss the entire window). For each
// marker-present invocation it records whether s.mu was unlocked at that
// instant. Any invocation where it wasn't means s.mu was held while a git
// subprocess forked — exactly the bug this test exists to catch.
func TestSwapEnvAndRefresh_NoGitForkWhileLocked(t *testing.T) {
	// This test asserts s.mu's lock state at fork time, not latency, so its
	// correctness must not depend on machine load. The rendezvous below holds
	// each shimmed git invocation open until the watcher acks it; under heavy
	// scheduler contention (e.g. the -race gate on a loaded CI runner) that
	// ack can occasionally take longer than the production 2s git-exec
	// deadline, which would starve the shim for a reason unrelated to the
	// locking behavior under test. Widen both packages' deadlines for this
	// test only — mirrors execenv's TestResolveMainRepoRoot_SeparateCacheSlots.
	origAgentTimeout := gitExecTimeout
	gitExecTimeout = 30 * time.Second
	t.Cleanup(func() { gitExecTimeout = origAgentTimeout })
	t.Cleanup(execenv.SetGitExecTimeoutForTesting(30 * time.Second))

	sess := newSession(t, withEnvironmentSnapshot())

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skipf("git not found on PATH: %v", err)
	}

	repoDir := t.TempDir()
	gittest.Run(t, repoDir, "init")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	gittest.Run(t, repoDir, "add", "README.md")
	gittest.Run(t, repoDir, "commit", "-m", "initial commit")
	gittest.Run(t, repoDir, "remote", "add", "origin", "https://example.invalid/repo.git")

	shimDir := t.TempDir()
	shimPath := filepath.Join(shimDir, "git")
	if err := os.WriteFile(shimPath, []byte(gitShimScript), 0o755); err != nil {
		t.Fatalf("write git shim: %v", err)
	}

	scratchDir := t.TempDir()
	markerPath := filepath.Join(scratchDir, "git-marker")

	origPath := os.Getenv("PATH")
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+origPath)
	t.Setenv("SWAP_TEST_REAL_GIT", realGit)
	t.Setenv("SWAP_TEST_MARKER", markerPath)

	base, ok := sess.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("session env is not *execenv.LocalExecutionEnvironment: %T", sess.currentEnv())
	}
	next := base.WithWorkingDirectory(repoDir)

	ackPath := markerPath + ".ack"
	stop := make(chan struct{})
	done := make(chan struct{})
	var totalWindows, badWindows, freeSamples int
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, err := os.Stat(markerPath); err == nil {
				// Rendezvous: the shim is blocked waiting for ackPath right
				// now, so this TryLock reflects s.mu's state at the exact
				// moment the git subprocess is running, not a racy sample.
				totalWindows++
				if sess.mu.TryLock() {
					sess.mu.Unlock()
					freeSamples++
				} else {
					badWindows++
				}
				if f, err := os.Create(ackPath); err == nil {
					f.Close()
				}
				// Wait for the shim to consume the ack and clear the marker
				// before looking for the next invocation, so the same
				// window is never counted twice.
				for {
					if _, err := os.Stat(markerPath); os.IsNotExist(err) {
						break
					}
					select {
					case <-stop:
						return
					default:
					}
					time.Sleep(time.Millisecond)
				}
				continue
			}
			time.Sleep(time.Millisecond)
		}
	}()

	// The watcher window spans the whole call, including step 2's locked
	// section and its first post-swap prompt render.
	sess.swapEnvAndRefresh(next, nil)
	close(stop)
	<-done

	if totalWindows == 0 {
		t.Fatal("shim observed no git-invocation window (PATH shim likely not intercepting — sanity check failed)")
	}
	if freeSamples == 0 {
		t.Fatalf("watcher never observed s.mu unlocked at all; watcher is not functioning")
	}
	if badWindows > 0 {
		t.Fatalf("s.mu was locked at the moment %d/%d git subprocess invocation(s) ran — the git snapshot (or a git-forking render) ran while s.mu was locked, violating spec §7's outside-s.mu requirement", badWindows, totalWindows)
	}
}

// TestSession_RegisterTool_NoRaceWithConcurrentEnvSwap is the carry-over
// finding from Task 4: registerTool's cache rebuild (rebuildToolDefsCache +
// refreshSystemPromptCache) used to run unlocked, racing swapEnvAndRefresh's
// locked cache rebuild on the same s.toolAdvert/s.cachedSystemPrompt
// fields. Run under -race, this hammers both concurrently.
func TestSession_RegisterTool_NoRaceWithConcurrentEnvSwap(t *testing.T) {
	if !raceDetectorEnabled {
		t.Skip("race-detector stress test; run with -race")
	}
	t.Parallel()
	sess := newSession(t)

	base, ok := sess.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("session env is not *execenv.LocalExecutionEnvironment: %T", sess.currentEnv())
	}
	dirA := t.TempDir()
	dirB := t.TempDir()
	envA := base.WithWorkingDirectory(dirA)
	envB := base.WithWorkingDirectory(dirB)

	const swapIterations = 20
	const registerIterations = 20

	var wg sync.WaitGroup

	wg.Go(func() {
		for i := range swapIterations {
			if i%2 == 0 {
				sess.swapEnvAndRefresh(envA, nil)
			} else {
				sess.swapEnvAndRefresh(envB, nil)
			}
		}
	})

	wg.Go(func() {
		for i := range registerIterations {
			name := fmt.Sprintf("race_tool_%d", i)
			sess.registerTool(name, "a race-test tool", map[string]any{"type": "object"},
				func(ctx context.Context, args any) (any, error) { return "ok", nil })
		}
	})

	wg.Wait()
}

// closeFenceTripwire bounds each wait a fence test makes on a close-fence
// signal. It is a tripwire only: the mechanism is the signal itself, which a
// scripted close delivers in well under a second either way, so this fires
// only on a genuine hang.
const closeFenceTripwire = 30 * time.Second

// observeCloseAwaitingEnvWork arms s to report the moment its close arrives at
// the environment-work join with admitted work outstanding, and returns the
// channel that closes then. See testConfig.closeAwaitingEnvWork.
func observeCloseAwaitingEnvWork(s *Session) <-chan struct{} {
	awaiting := make(chan struct{})
	var once sync.Once
	s.cfg.testOnly.closeAwaitingEnvWork = func() { once.Do(func() { close(awaiting) }) }
	return awaiting
}

// closeWalkedPastHeldWork is called from inside admitted environment work a
// test is holding while the session closes. It waits until the close either
// blocks at its environment-work join (fenced: the join is what keeps the
// close out of everything after it) or reaches violation, a step the close
// must not take while the work is held, and reports whether it took that step.
//
// A close whose join sits after violation signals both, but violation first
// and on the closing goroutine, so it is already visible by the time fenced
// is: the second check catches that order however the first select resolved.
func closeWalkedPastHeldWork(t *testing.T, fenced, violation <-chan struct{}) bool {
	t.Helper()
	select {
	case <-fenced:
	case <-violation:
	case <-time.After(closeFenceTripwire):
		t.Error("the close neither waited at its environment-work join nor reached the step it must not take while work is held")
		return false
	}
	select {
	case <-violation:
		return true
	default:
		return false
	}
}

// awaitCloseFenceSignal blocks until signal closes, reporting what failed to
// happen if the tripwire fires first. Tests use it to hold a close short of
// its environment-work join until the work they mean to fence is held.
func awaitCloseFenceSignal(t *testing.T, signal <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(closeFenceTripwire):
		t.Errorf("%s never happened", what)
	}
}

// A swap that passed its closing check is admitted: the session promised to
// finish it. Its refresh then runs git on the environment it is installing —
// forks on the process table the session's own close reaps — so a close that
// walks past an admitted swap tears the environment down while those commands
// are still starting, on contexts it never gets to cancel.
//
// Close therefore waits for every admitted swap before it cleans the
// environment, and the refresh runs under the session's own context so the
// close's cancel makes that wait short rather than a full close budget.
//
// The hook below holds the swap in exactly the window step 1's git occupies:
// admitted, past the scratch move, with the install still to come.
func TestWorktreeSwap_CloseWaitsForAnAdmittedSwapBeforeEnvironmentCleanup(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	r := sr.wt()

	closeBegun := make(chan struct{})
	closeDone := make(chan struct{})
	cleanupObserved := make(chan struct{})
	var refreshLiveAfterClose, cleanupDuringRefresh atomic.Bool

	r.s.cfg.testOnly.closeAfterDisposeSweepJoin = func() { close(closeBegun) }
	r.s.cfg.testOnly.envCleanupObserved = func(execenv.ExecutionEnvironment) { close(cleanupObserved) }
	closeAwaiting := observeCloseAwaitingEnvWork(r.s)
	r.s.cfg.testOnly.swapEnvAfterAdopt = func(refreshCtx context.Context) {
		go func() {
			defer close(closeDone)
			r.s.Close()
		}()
		<-closeBegun
		// The close cancels the session context before any teardown, so by here
		// the refresh is already cancelled: its git stops instead of forking
		// onto a process table the close is about to reap.
		if refreshCtx.Err() == nil {
			refreshLiveAfterClose.Store(true)
		}
		if closeWalkedPastHeldWork(t, closeAwaiting, cleanupObserved) {
			cleanupDuringRefresh.Store(true)
		}
	}

	_, err := r.create(t, map[string]any{"name": "lane"})
	<-closeDone

	if err == nil {
		t.Error("the enter succeeded while the session closed under it, want a refusal")
	}
	if refreshLiveAfterClose.Load() {
		t.Error("the refresh context was still live after the session began closing: the close cannot stop the git the refresh forks")
	}
	if cleanupDuringRefresh.Load() {
		t.Error("the close cleaned the session's environment while an admitted swap was still in flight")
	}
}

// The fence on admitted environment work is BOUNDED by the close budget on
// purpose. The refresh runs under the session's own context, which the close
// cancels before it reaches the join, so the bound only bites when a process is
// already ignoring cancellation — and an unbounded fence there would turn one
// hung git into a daemon that never shuts down. Giving up is the lesser
// failure, but it must not be a silent one: the close is about to reap the
// process table under whatever is still running, so it says what it walked
// past, by name.
func TestWorktreeSwap_CloseBudgetExpiringOnTheEnvWorkFenceNamesWhatItWalkedPast(t *testing.T) {
	budget := shortenCloseCascadeBudget(t, 200*time.Millisecond)

	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	lanePath, _ := createLaneExpectations(t, r, "lane")

	warnings := collectWarningsUntilClosed(r.s)

	closeBegun := make(chan struct{})
	closeDone := make(chan struct{})
	r.s.cfg.testOnly.closeAfterDisposeSweepJoin = func() { close(closeBegun) }
	r.s.cfg.testOnly.swapEnvAfterAdopt = func(context.Context) {
		go func() {
			defer close(closeDone)
			r.s.Close()
		}()
		<-closeBegun
		// Stand in for a refresh whose git ignores the cancellation the close
		// already delivered: outlast the whole budget.
		time.Sleep(2 * budget)
	}

	_, err := r.create(t, map[string]any{"name": "lane"})
	<-closeDone

	if err == nil {
		t.Error("the enter succeeded while the session closed under it, want a refusal")
	}
	// Close completed rather than hanging behind the held swap: <-closeDone
	// returned above, and the events channel it closes ends the collector.
	msgs := <-warnings
	found := fenceWarnings(msgs)
	if len(found) != 1 {
		t.Fatalf("fence warnings = %q, want exactly one naming the work the close walked past; all warnings were %q", found, msgs)
	}
	fence := found[0]
	if !strings.Contains(fence, lanePath) {
		t.Errorf("fence warning %q does not name the swap still in flight (%s)", fence, lanePath)
	}
	// The create is held mid-enter: its admission covers the whole operation,
	// but no rollback has started and one may never start. Naming it a rollback
	// here would send a reader looking for cleanup that is not running.
	if strings.Contains(fence, "rollback") {
		t.Errorf("fence warning %q calls the create a rollback while its swap is still in flight and nothing has been rolled back", fence)
	}
}

// shortenCloseCascadeBudget cuts the shared close-cascade budget for one test
// and restores it afterwards, so a fence test can watch the join give up
// without waiting out the shipped budget. The close-budget accessor is what
// both ensureCloseBudget and worktree.Runtime.CleanupRun read.
//
// The budget is one value for the whole process: a test that ran beside this
// one would close and dispose on the short budget too. Setenv refuses a parallel
// test, which is all it is here for; nothing reads the variable.
func shortenCloseCascadeBudget(t *testing.T, d time.Duration) time.Duration {
	t.Helper()
	t.Setenv("EVENER_TEST_SHORT_CLOSE_BUDGET", d.String())
	restore := SetLaneClosePassBudget(d)
	t.Cleanup(restore)
	return d
}

// collectWarningsUntilClosed drains every EventWarning off sess until its close
// shuts the events channel, and hands the messages back on the returned
// channel. A fence test reads it AFTER the close it is watching has returned:
// ranging over the channel is what makes "closed" the terminator, so unlike
// warningMessages it is safe across a close.
func collectWarningsUntilClosed(sess *Session) <-chan []string {
	out := make(chan []string, 1)
	go func() {
		var msgs []string
		for ev := range sess.Events() {
			if ev.Kind != events.EventWarning {
				continue
			}
			if data, ok := ev.Data.(events.WarningData); ok {
				msgs = append(msgs, data.Message)
			}
		}
		out <- msgs
	}()
	return out
}

// fenceWarnings returns the environment-work fence warnings among msgs.
func fenceWarnings(msgs []string) []string {
	var found []string
	for _, msg := range msgs {
		if strings.Contains(msg, "environment work still in flight") {
			found = append(found, msg)
		}
	}
	return found
}

// A close whose budget is already spent still reaches the environment-work
// fence: the delegate-tree stop cancels the cascade budget outright when its
// own stop timed out, and the close carries on to cleanup. With nothing
// admitted there is nothing the cleanup can run under, so there is nothing to
// say — and a warning naming an empty list is noise on every such close.
func TestWorktreeSwap_ExpiredBudgetWithNothingAdmittedSaysNothing(t *testing.T) {
	t.Parallel()
	sr := newScriptedLaneRepo(t)
	r := sr.wt()
	warnings := collectWarningsUntilClosed(r.s)

	// A deadline already in the past: ensureCloseBudget reuses an incoming one
	// rather than minting a fresh deadline, so the fence join meets a budget
	// that expired before the close began.
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	r.s.close(ctx, closeOptions{cleanupEnv: true})

	if got := fenceWarnings(<-warnings); len(got) != 0 {
		t.Errorf("a close with nothing admitted warned about the fence anyway: %q", got)
	}
}
