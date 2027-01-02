package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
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

// These tests drive a real *Session and exercise the context manager through the
// session wiring (the manager itself is unit-tested in agent/internal/contextmgr).

func TestSession_ContextManager_Created(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return wrapCommunicateResponse(llm.Response{Message: llm.Assistant("ok")})
	}))

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	if sess.contextMgr == nil {
		t.Fatal("expected contextMgr to be created")
	}
}

func TestSession_ContextManager_CompactsWhenNeeded(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// The window is sized from this session fixture's standing request and the
	// first round reports that request as its usage, below the 90% checkpoint
	// trigger. The big read alone must lift pressure over the trigger; a
	// one-line read must not, so the tool result is what this test proves
	// drives the compaction.
	profile, standing, bigContent := contextWindowForRead(t, dir, "read the file")
	for _, tc := range []struct {
		name           string
		content        string
		wantCompaction bool
	}{
		{name: "read crosses the trigger", content: bigContent, wantCompaction: true},
		{name: "short read stays below", content: "one line\n", wantCompaction: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := llm.NewClient()
			readArgs, err := json.Marshal(map[string]any{"file_path": "big.txt", "limit": strings.Count(tc.content, "\n")})
			if err != nil {
				t.Fatalf("encode read_file arguments: %v", err)
			}

			// Create an adapter that returns a tool call first, then "ok".
			callCount := 0
			c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
				callCount++
				return llm.Response{
					Usage: llm.Usage{InputTokens: standing},
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentPart{
							{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
								ID:        "c1",
								Name:      "read_file",
								Arguments: readArgs,
							}},
						},
					},
				}
			}, func(req llm.Request) llm.Response {
				callCount++
				return agenttest.FinalResponse("done")
			}))

			env := execenv.NewLocalExecutionEnvironment(dir)
			if _, err := env.WriteFile("big.txt", tc.content); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}

			sess := newSession(t, withClient(c), withProfile(profile), withEnv(env), withConfig(SessionConfig{}))

			// Collect events to verify compaction actually ran (not just that the adapter
			// was called twice). Without this, commenting out MaybeCompact still passes.
			eventsDone := captureSessionEvents(sess)

			// Verify the session is configured with the computed window.
			if sess.Profile().ContextWindowSize() != profile.ContextWindowSize() {
				t.Fatalf("expected context window %d, got %d", profile.ContextWindowSize(), sess.Profile().ContextWindowSize())
			}

			ctx := context.Background()
			_, err = sess.ProcessInput(ctx, "read the file", nil)
			if err != nil {
				t.Fatalf("ProcessInput: %v", err)
			}

			if callCount != 2 {
				t.Fatalf("expected 2 LLM calls, got %d", callCount)
			}

			sess.Close()
			evs := <-eventsDone

			foundCompaction := false
			for _, e := range evs {
				if e.Kind == events.EventContextCompaction {
					foundCompaction = true
				}
			}
			if foundCompaction != tc.wantCompaction {
				t.Fatalf("CONTEXT_COMPACTION emitted = %t, want %t: the read is what crosses the 90%% trigger", foundCompaction, tc.wantCompaction)
			}
		})
	}
}

func TestSession_ContextManager_EmitsEvents(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	profile, standing, bigContent := contextWindowForRead(t, dir, "read the file")
	c := llm.NewClient()
	readArgs, err := json.Marshal(map[string]any{"file_path": "big.txt", "limit": strings.Count(bigContent, "\n")})
	if err != nil {
		t.Fatalf("encode read_file arguments: %v", err)
	}

	// Return a tool call that produces big output, then "done".
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{
			Usage: llm.Usage{InputTokens: standing},
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
						ID:        "c1",
						Name:      "read_file",
						Arguments: readArgs,
					}},
				},
			},
		}
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	}))

	env := execenv.NewLocalExecutionEnvironment(dir)
	if _, err := env.WriteFile("big.txt", bigContent); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	sess := newSession(t, withClient(c), withProfile(profile), withEnv(env), withConfig(SessionConfig{}))

	eventsDone := captureSessionEvents(sess)

	ctx := context.Background()
	_, err = sess.ProcessInput(ctx, "read the file", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()
	evs := <-eventsDone

	var compaction *events.ContextCompactionData
	for _, e := range evs {
		if e.Kind == events.EventContextCompaction {
			data, ok := e.Data.(events.ContextCompactionData)
			if !ok {
				t.Fatalf("compaction event data = %T, want events.ContextCompactionData", e.Data)
			}
			compaction = &data
		}
	}
	if compaction == nil {
		t.Fatal("expected CONTEXT_COMPACTION event when using small context window")
	}
	if compaction.Layer != "checkpoint" {
		t.Fatalf("compaction layer = %q, want checkpoint", compaction.Layer)
	}
	if compaction.EstTokensAfter > compaction.EstTokensBefore {
		t.Fatalf("compaction raised estimated tokens: before %d, after %d", compaction.EstTokensBefore, compaction.EstTokensAfter)
	}
}

// contextWindowForRead returns the fixture's profile, its measured standing
// request, and a big.txt body whose read_file result lifts pressure from that
// standing request to about 92% of the profile's window. The first round
// reports the standing request as usage, so the read is the only thing that can
// cross the 90% checkpoint trigger (without tripping the 95% summarize layer),
// while keeping headroom above llm.SafetyReserveTokens(window) so
// ApplyTokenBudget admits the post-read request regardless of prompt size.
// The body is capped under read_file's 48,000-byte limit so truncation does
// not shrink the tool result. Sizing from the measured request keeps it from
// moving with host-dependent prompt size (#6090).
func contextWindowForRead(t *testing.T, dir, input string) (profile *provider.Profile, standing int, bigContent string) {
	t.Helper()
	profile = NewOpenAIProfile("gpt-5.2")
	standing = standingRequestTokens(t, dir, profile, SessionConfig{testOnly: testConfig{skipGitSnapshot: true}}, input)
	if standing <= 0 {
		t.Fatalf("standingRequestTokens = %d, want a positive measurement", standing)
	}
	// Leave at least SafetyReserveTokens + 500 tokens in the remaining ~8%
	// headroom so ApplyTokenBudget admits round 2 even when leaner prompts
	// shrink standing below 10 * SafetyReserveTokens, and keep standing well
	// below 90% so a short read never triggers compaction.
	minHeadroom := llm.SafetyReserveTokens(standing) + 500
	minWindow := max(minHeadroom*100/8, standing*100/78)
	desiredToolTokens := max(1, minWindow*92/100-standing)
	lines := max(1, desiredToolTokens*4/20)
	if maxLines := 2_200; lines > maxLines {
		lines = maxLines
	}
	bigContent = strings.Repeat("line of content\n", lines)
	toolTokens := len(execenv.NumberLines(bigContent, nil, &lines)) / 4
	profile = withContextWindow(profile, (standing+toolTokens)*100/92)
	return profile, standing, bigContent
}

// TestBuildCompactionMeta_ExcludesTaskState is the agent-side half of the
// formerly-combined "checkpoint does not freeze stale task state" test: it pins
// buildCompactionMeta's contract that live task descriptions are NOT pulled into
// the CompactionMeta. The companion contextmgr test
// (TestCheckpoint_RendersOnlyFromMetaAndHistory) covers the rendering side.
func TestBuildCompactionMeta_ExcludesTaskState(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}), withStateDir(dir))
	defer sess.Close()

	store := sess.getOrCreateTaskStore()
	if _, err := store.Append([]task.TaskInput{{Description: "Frobnicate the gizmo"}}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if _, err := store.Update([]task.TaskUpdate{{ID: 1, Status: task.TaskInProgress}}); err != nil {
		t.Fatalf("Update in_progress: %v", err)
	}

	meta := sess.buildCompactionMeta()
	// SessionID should be exactly sess.id — task descriptions must not appear in it.
	if meta.SessionID != sess.id {
		t.Fatalf("expected SessionID %q, got %q", sess.id, meta.SessionID)
	}
}

// TestBuildCompactionMeta_SessionID verifies that buildCompactionMeta sets
// SessionID when the session has a stateDir, and leaves it empty otherwise.
func TestBuildCompactionMeta_SessionID(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	t.Run("with stateDir", func(t *testing.T) {
		dir := t.TempDir()
		sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}), withStateDir(dir))
		defer sess.Close()

		meta := sess.buildCompactionMeta()
		if meta.SessionID == "" {
			t.Fatal("expected SessionID to be set when stateDir is configured")
		}
		if meta.SessionID != sess.id {
			t.Fatalf("expected SessionID %q, got %q", sess.id, meta.SessionID)
		}
	})

	t.Run("without stateDir", func(t *testing.T) {
		dir := t.TempDir()
		sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
		defer sess.Close()

		meta := sess.buildCompactionMeta()
		if meta.SessionID != "" {
			t.Fatalf("expected SessionID to be empty without stateDir, got %q", meta.SessionID)
		}
	})
}

// Compaction may point at the transcript, and trim a long partner message
// because the transcript keeps it in full, only when the transcript really is
// being written: a persistent session whose transcript could not be created
// keeps none.
func TestBuildCompactionMeta_KeptTranscriptFollowsTheWriter(t *testing.T) {
	t.Parallel()
	failed, _ := newFailClosedSession(t, func(point string) error {
		if point == "new_transcript" {
			return errors.New("disk full")
		}
		return nil
	})
	if meta := failed.buildCompactionMeta(); meta.TranscriptKept {
		t.Fatal("a session whose transcript could not be created reports a kept transcript")
	}
	kept, _ := newFailClosedSession(t, func(string) error { return nil })
	if meta := kept.buildCompactionMeta(); !meta.TranscriptKept {
		t.Fatal("a persistent session writing its transcript reports none kept")
	}
}

// The recorded input count is the provider's whole input, cached parts
// included, and never less than the full history the request stood for. A
// server-side web search inflates the provider's count, so it records nothing.
func TestS2Cov_RecordResponseUsage(t *testing.T) {
	t.Parallel()
	cacheRead, cacheWrite := 10, 5
	usage := llm.Usage{InputTokens: 100, CacheReadTokens: &cacheRead, CacheWriteTokens: &cacheWrite}
	for _, tc := range []struct {
		name    string
		content llm.ContentPart
		req     llm.Request
		want    int
	}{
		{name: "server web search", content: llm.ContentPart{Kind: llm.ContentWebSearch}},
		{name: "cached input", content: llm.ContentPart{Kind: llm.ContentText, Text: "done"}, want: 115},
		{name: "full history estimate is larger", content: llm.ContentPart{Kind: llm.ContentText, Text: "done"}, req: llm.Request{FullHistoryInputTokensEstimate: 9000}, want: 9000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess := newSession(t)
			sess.mu.Lock()
			sess.history = pricedTurns(3, 40)
			sess.mu.Unlock()
			prepareRoundRequest(t, sess)
			sess.recordResponseUsage(llm.Response{
				Usage:   usage,
				Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{tc.content}},
			}, tc.req, sess.currentProfile())
			if got := sess.contextMgr.LastInputTokens(); got != tc.want {
				t.Fatalf("recorded input tokens = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestS2Cov_PrepareModelRequest_RepairsOrphan seeds history with an assistant
// tool call that has no following tool result, then drives prepareModelRequestWithError
// and asserts the orphan is repaired (a synthetic tool-result turn is spliced in)
// and the recovery warning is emitted.
func TestS2Cov_PrepareModelRequest_RepairsOrphan(t *testing.T) {
	t.Parallel()
	sess := newSession(t)

	var mu sync.Mutex
	var warnings []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range sess.Events() {
			if ev.Kind == events.EventWarning {
				if w, ok := ev.Data.(events.WarningData); ok {
					mu.Lock()
					warnings = append(warnings, w.Message)
					mu.Unlock()
				}
			}
		}
	}()

	orphanAsst := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentText, Text: "running a tool"},
		{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "shell", Arguments: []byte(`{}`)}},
	}}
	sess.mu.Lock()
	sess.history = []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("do it")),
		schema.NewTurn(schema.TurnAssistant, orphanAsst),
		schema.NewTurn(schema.TurnUserInput, llm.User("actually never mind")),
	}
	sess.mu.Unlock()

	var rt events.RoundTimings
	if _, err := sess.prepareModelRequestWithError(context.Background(), 0, &rt); err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}

	sess.mu.Lock()
	var foundSynthetic bool
	for _, turn := range sess.history {
		if turn.Kind == schema.TurnToolResults {
			for _, part := range turn.Message.Content {
				if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID == "c1" {
					foundSynthetic = true
				}
			}
		}
	}
	sess.mu.Unlock()
	if !foundSynthetic {
		t.Fatal("no synthetic tool-result turn spliced in for orphaned call c1")
	}

	sess.Close()
	<-done
	mu.Lock()
	defer mu.Unlock()
	var sawRecovery bool
	for _, w := range warnings {
		if strings.Contains(w, "Recovered") && strings.Contains(w, "interrupted tool call") {
			sawRecovery = true
		}
	}
	if !sawRecovery {
		t.Fatalf("no recovery warning emitted; warnings = %v", warnings)
	}
}

// Context management runs response side effects only for a response that is
// still wanted: a cancelled context reports its error and the effect never runs.
func TestCtxHostWithResponseSideEffectsSkipsTheEffectWhenCancelled(t *testing.T) {
	t.Parallel()
	h := &ctxHost{s: newSession(t)}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	ran := false
	err := h.WithResponseSideEffects(ctx, func() { ran = true })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("WithResponseSideEffects error = %v, want context.Canceled", err)
	}
	if ran {
		t.Fatal("the side effect ran for a cancelled response")
	}
}

// Context management reports its warnings through the session's event stream.
func TestCtxHostEmitReachesTheSessionEventStream(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	stop := recordEvents(s)
	(&ctxHost{s: s}).Emit(events.EventWarning, events.WarningData{Message: "host-emitted"})

	var found bool
	for _, ev := range stop() {
		if w, ok := ev.Data.(events.WarningData); ok && w.Message == "host-emitted" {
			found = true
		}
	}
	if !found {
		t.Fatal("the warning emitted through the context host never reached the session event stream")
	}
}

// contextStatusMessageChars is the size of every fixture message text. The
// local estimator charges text-only messages at len(text)/4 tokens, so these
// values make the expected token counts exact char/4 arithmetic.
const contextStatusMessageChars = 1024

func contextStatusText() string { return strings.Repeat("x", contextStatusMessageChars) }

// contextStatusHistory builds turns alternating user input and assistant text,
// each carrying text. The large fixture and the append/tail-copy cases share
// this shape.
func contextStatusHistory(turns int, text string) []schema.Turn {
	history := make([]schema.Turn, 0, turns)
	for i := range turns {
		if i%2 == 0 {
			history = append(history, schema.NewTurn(schema.TurnUserInput, llm.User(text)))
		} else {
			history = append(history, schema.NewTurn(schema.TurnAssistant, llm.Assistant(text)))
		}
	}
	return history
}

// snapshotContextStatusHistory copies the session history and captures the
// revision that identifies it for the manager's full-walk reference.
func snapshotContextStatusHistory(s *Session) ([]schema.Turn, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]schema.Turn{}, s.history...), s.historyRevision
}

// foldContextStatusToSummary replaces the session history with a one-turn
// summary carrying text, under the snapshot lock the synchronous fold cases
// use.
func foldContextStatusToSummary(s *Session, text string) ([]schema.Turn, bool) {
	folded := []schema.Turn{schema.NewTurn(schema.TurnSummary, llm.Assistant(text))}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.publishFoldedHistory(len(s.history), s.historyRevision, folded)
}

// newContextStatusLargeFixture builds a Session directly, without a recorded
// measurement, so the estimator covers the whole history. That pinned state is
// what makes the sample allocate one []llm.Message; a measurement at the final
// history length would leave an empty tail and hide that allocation.
func newContextStatusLargeFixture(turns int) (*Session, *provider.Profile) {
	profile := NewOpenAIProfile("gpt-5.2")
	return &Session{
		profile:    profile,
		contextMgr: contextmgr.NewManager(profile, nil, nil),
		history:    contextStatusHistory(turns, contextStatusText()),
	}, profile
}

// prepareContextStatusAppends grows history to reserve room for extra appended
// turns and warms the memo with one sample of the unchanged history. The
// growth's own reallocation and the previous round's walk stay outside the
// measured region, so each measured append owes only the appended tail.
func prepareContextStatusAppends(s *Session, extra int) {
	s.mu.Lock()
	grown := make([]schema.Turn, len(s.history), len(s.history)+extra)
	copy(grown, s.history)
	s.history = grown
	s.mu.Unlock()
	_, _ = s.ContextStatus()
}

func appendContextStatusTurn(s *Session, turn schema.Turn) {
	s.mu.Lock()
	s.history = append(s.history, turn)
	s.mu.Unlock()
}

// measureContextStatusBytesPerSample runs sample iters times and returns the
// average total bytes allocated per sample. runtime.GC and the baseline read
// stay outside the measured window, and the iteration count is fixed.
func measureContextStatusBytesPerSample(iters int, sample func()) float64 {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range iters {
		sample()
	}
	runtime.ReadMemStats(&after)
	return float64(after.TotalAlloc-before.TotalAlloc) / float64(iters)
}

// assertContextStatus checks one fixture-authored expected state plus the
// invariants every sample must satisfy. The expected metrics are authored in
// the test, not derived by calling the estimator.
func assertContextStatus(t *testing.T, s *Session, wantUsed, wantWindow int, wantAssumed bool) {
	t.Helper()
	metrics, pressure := s.ContextStatus()
	if metrics.Used != wantUsed || metrics.Window != wantWindow || metrics.Assumed != wantAssumed {
		t.Fatalf("ContextStatus metrics = %+v pressure %v, want Used %d Window %d Assumed %v",
			metrics, pressure, wantUsed, wantWindow, wantAssumed)
	}
	checkContextStatusInvariants(t, metrics, pressure)
	// Preservation check only: each wrapper takes a fresh sample of the
	// unchanged session state, so it must report the same metrics and pressure
	// the combined call just returned.
	if got := s.contextMetrics(); got != metrics {
		t.Fatalf("ContextMetrics = %+v, want %+v", got, metrics)
	}
	if got := s.contextPressure(); got != pressure {
		t.Fatalf("ContextPressure = %v, want %v", got, pressure)
	}
}

// checkContextStatusInvariants applies the identities every sample must hold,
// independent of which mutation has landed.
func checkContextStatusInvariants(t *testing.T, metrics ContextMetrics, pressure float64) {
	t.Helper()
	wantRemaining := max(metrics.Window-metrics.Used, 0)
	if metrics.Remaining != wantRemaining {
		t.Errorf("Remaining = %d, want %d for %+v", metrics.Remaining, wantRemaining, metrics)
	}
	wantPressure := 0.0
	if metrics.Window > 0 {
		wantPressure = float64(metrics.Used) / float64(metrics.Window)
	}
	if pressure != wantPressure {
		t.Errorf("pressure = %v, want %v for %+v", pressure, wantPressure, metrics)
	}
}

// assertContextStatusMatchesReference compares a session sample against the
// manager's full walk of the same history. WindowSource is the session's own
// addition to the manager's answer, so it is compared through the fields the
// two share.
func assertContextStatusMatchesReference(t *testing.T, gotMetrics ContextMetrics, gotPressure float64, wantMetrics ContextMetrics, wantPressure float64, label string) {
	t.Helper()
	if gotMetrics.Used != wantMetrics.Used || gotMetrics.Window != wantMetrics.Window ||
		gotMetrics.Remaining != wantMetrics.Remaining || gotMetrics.Assumed != wantMetrics.Assumed ||
		gotMetrics.CompactionThreshold != wantMetrics.CompactionThreshold {
		t.Fatalf("%s: sample = %+v, full walk = %+v", label, gotMetrics, wantMetrics)
	}
	if gotPressure != wantPressure {
		t.Fatalf("%s: pressure = %v, full walk = %v", label, gotPressure, wantPressure)
	}
}

// assertMemoIsExact is the exactness proof for the incremental estimate: whatever
// the memo answers must equal what the full walk answers for the same history.
// ContextStatus is the memoized path the server uses; EstimateStatusFor is the
// unmemoized one, given a fresh copy of the same history.
func assertMemoIsExact(t *testing.T, s *Session, label string) {
	t.Helper()
	hist, _ := snapshotContextStatusHistory(s)
	wantMetrics, wantPressure, _ := s.contextMgr.EstimateStatusFor(hist, 0)
	gotMetrics, gotPressure := s.ContextStatus()
	assertContextStatusMatchesReference(t, gotMetrics, gotPressure, wantMetrics, wantPressure, label)
}

// recordContextStatusMemoSteps records count assistant turns carrying the
// fixture text and asserts exact memo agreement after each one.
func recordContextStatusMemoSteps(t *testing.T, s *Session, count int, label string) {
	t.Helper()
	text := contextStatusText()
	for range count {
		turn := schema.NewTurn(schema.TurnAssistant, llm.Assistant(text))
		s.recordTurn(turn, turn)
		assertMemoIsExact(t, s, label)
	}
}

// TestContextStatusParityAcrossMutations drives the production append, fold,
// measurement and profile-switch mutators and asserts the very next sample
// reflects each one. The expected Used/Window/Assumed values are computed by
// hand from the fixture's 1024-char messages (tokens = chars/4), except the
// window, which is the fixture profile's own known window.
func TestContextStatusParityAcrossMutations(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	text := contextStatusText()
	userTurn := schema.NewTurn(schema.TurnUserInput, llm.User(text))
	assistantTurn := schema.NewTurn(schema.TurnAssistant, llm.Assistant(text))
	for i := range 4 {
		if i%2 == 0 {
			s.recordTurn(userTurn, userTurn)
		} else {
			s.recordTurn(assistantTurn, assistantTurn)
		}
	}
	wantWindow := s.profile.ContextWindowSize()

	// initial: four 1024-char turns -> 4096/4 = 1024 tokens.
	assertContextStatus(t, s, 1024, wantWindow, false)

	// append one 1024-char turn: 5120/4 = 1280 tokens.
	s.recordTurn(userTurn, userTurn)
	assertContextStatus(t, s, 1280, wantWindow, false)

	// fold to one 1024-char summary: 1024/4 = 256 tokens.
	published, ok := foldContextStatusToSummary(s, text)
	if !ok || len(published) != 1 {
		t.Fatalf("publishFoldedHistory published %d turns, ok=%v; want 1, true", len(published), ok)
	}
	assertContextStatus(t, s, 256, wantWindow, false)

	// A recorded measurement for the current length replaces the char/4
	// estimate.
	if accepted := s.contextMgr.RecordInputTokensFor(s.profile, 300, 1, ""); !accepted {
		t.Fatal("RecordInputTokensFor refused the fixture's own profile")
	}
	assertContextStatus(t, s, 300, wantWindow, false)

	// An unknown-window profile is assumed at 128000 tokens and clears the
	// measurement, so the single summary turn is estimated at 256.
	unknown := &provider.Profile{}
	s.mu.Lock()
	s.profile = unknown
	s.mu.Unlock()
	s.contextMgr.SetProfile(unknown)
	assertContextStatus(t, s, 256, 128000, true)

	// nil context manager reports zero metrics and pressure.
	savedMgr := s.contextMgr
	s.contextMgr = nil
	assertContextStatus(t, s, 0, 0, false)
	s.contextMgr = savedMgr

	// A manager with no profile has no window to report.
	s.mu.Lock()
	s.profile = nil
	s.mu.Unlock()
	s.contextMgr.SetProfile(nil)
	assertContextStatus(t, s, 0, 0, false)
}

// TestContextStatusAllocationBudget pins the fixture at 10,000 turns with no
// recorded measurement. The budget is the component count of one sample: one
// history-slice copy and one []llm.Message estimate. This test must stay
// serial (no t.Parallel): AllocsPerRun reads the process-wide allocator
// counters, so a concurrent test in this package would perturb the count.
func TestContextStatusAllocationBudget(t *testing.T) {
	const turns = 10_000
	s, _ := newContextStatusLargeFixture(turns)
	if len(s.history) != turns {
		t.Fatalf("fixture history = %d, want %d", len(s.history), turns)
	}
	if got := s.contextMgr.LastInputTokens(); got != 0 {
		t.Fatalf("fixture LastInputTokens = %d, want 0 (no recorded measurement)", got)
	}
	allocs := testing.AllocsPerRun(20, func() { _, _ = s.ContextStatus() })
	t.Logf("ContextStatus at %d turns allocates %v allocations per sample", turns, allocs)
	if allocs > 2 {
		t.Fatalf("ContextStatus allocates %v, budget 2", allocs)
	}
}

// TestContextStatusAllocationCeiling10000Turns is the byte guard the allocation
// count cannot provide: two allocations can also be two history copies and no
// estimate. Fixture construction, warmup, runtime.GC and the read of "before"
// are outside the measured window, and the iteration count is fixed. This test
// must stay serial (no t.Parallel) because runtime.MemStats describes the
// whole process.
func TestContextStatusAllocationCeiling10000Turns(t *testing.T) {
	const turns = 10_000
	s, profile := newContextStatusLargeFixture(turns)
	if got := s.contextMgr.LastInputTokens(); got != 0 {
		t.Fatalf("fixture LastInputTokens = %d, want 0 (no recorded measurement)", got)
	}

	_, _ = s.ContextStatus() // warm the call once
	const iters = 20
	var metrics ContextMetrics
	var pressure float64
	bytesPerOp := measureContextStatusBytesPerSample(iters, func() {
		metrics, pressure = s.ContextStatus()
	})
	t.Logf("ContextStatus at %d turns allocates %.0f bytes per sample", turns, bytesPerOp)
	if bytesPerOp > 10*1024*1024 {
		t.Fatalf("ContextStatus allocates %.0f bytes per sample, ceiling %d", bytesPerOp, 10*1024*1024)
	}

	// Fixture-authored output for the same sample.
	const wantUsed = turns * contextStatusMessageChars / 4
	wantWindow := profile.ContextWindowSize()
	if metrics.Used != wantUsed {
		t.Fatalf("Used = %d, want %d", metrics.Used, wantUsed)
	}
	if metrics.Window != wantWindow || metrics.Assumed {
		t.Fatalf("Window/Assumed = %d/%v, want %d/false", metrics.Window, metrics.Assumed, wantWindow)
	}
	checkContextStatusInvariants(t, metrics, pressure)
}

// TestContextStatusPostAppendAllocationCeiling10000Turns is the budget for the
// shape the daemon actually samples: a round appends a turn, and the bridge
// samples on the event that announces it. By then the memo has walked every turn
// before the append, and an append rewrites none of them, so the sample owes a
// copy of the appended tail only — never of the whole transcript.
//
// The appends here are direct writes to s.history, which is what the production
// append does to the value the sample reads: a turn at the end, no revision
// bump. The slice is grown to its final capacity before the measured window, so
// an append's own reallocation is not charged to the sample.
//
// This test must stay serial (no t.Parallel) because runtime.MemStats describes
// the whole process.
func TestContextStatusPostAppendAllocationCeiling10000Turns(t *testing.T) {
	const (
		turns  = 10_000
		rounds = 20
	)
	s, profile := newContextStatusLargeFixture(turns)
	if got := s.contextMgr.LastInputTokens(); got != 0 {
		t.Fatalf("fixture LastInputTokens = %d, want 0 (no recorded measurement)", got)
	}
	turn := schema.NewTurn(schema.TurnAssistant, llm.Assistant(contextStatusText()))
	// Grow to the final capacity and take the previous round's sample outside
	// the measured window.
	prepareContextStatusAppends(s, rounds)

	var metrics ContextMetrics
	var pressure float64
	bytesPerSample := measureContextStatusBytesPerSample(rounds, func() {
		appendContextStatusTurn(s, turn)
		metrics, pressure = s.ContextStatus()
	})
	t.Logf("a post-append ContextStatus sample at %d turns allocates %.0f bytes", turns, bytesPerSample)
	if bytesPerSample > 256*1024 {
		t.Fatalf("a post-append sample allocates %.0f bytes, ceiling %d: the copy grows with history, not with the appended tail",
			bytesPerSample, 256*1024)
	}

	// Fixture-authored output for the last sample, which must still be exact.
	const wantUsed = (turns + rounds) * contextStatusMessageChars / 4
	wantWindow := profile.ContextWindowSize()
	if metrics.Used != wantUsed {
		t.Fatalf("Used = %d, want %d", metrics.Used, wantUsed)
	}
	if metrics.Window != wantWindow || metrics.Assumed {
		t.Fatalf("Window/Assumed = %d/%v, want %d/false", metrics.Window, metrics.Assumed, wantWindow)
	}
	checkContextStatusInvariants(t, metrics, pressure)
	assertMemoIsExact(t, s, "after the measured appends")
}

// TestContextStatusConcurrentMutations runs the production append and fold
// writers alongside a measurement writer and a reader. Each result is one
// shared history snapshot plus one profile/measurement snapshot; it is not a
// globally atomic session instant, and this test asserts invariants, not that
// a particular interleaving happened.
//
// The fold writer holds attentionMu and s.mu across its snapshot and publish,
// so its revision check always succeeds at the moment it publishes. That
// exercises replacement under concurrent readers, not the production fold's
// snapshot/fold-unlocked/reacquire conflict path; producer parity is not
// claimed for it.
func TestContextStatusConcurrentMutations(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	wantWindow := s.profile.ContextWindowSize()
	text := contextStatusText()
	turn := schema.NewTurn(schema.TurnUserInput, llm.User(text))

	const iterations = 100
	var wg sync.WaitGroup
	var refused atomic.Int64

	wg.Add(4)

	// writer 1: the production append path takes attentionMu then s.mu.
	go func() {
		defer wg.Done()
		for range iterations {
			s.recordTurn(turn, turn)
		}
	}()

	// writer 2: replacement under concurrent readers; both locks held across
	// the snapshot and publish so the revision check succeeds.
	go func() {
		defer wg.Done()
		for range iterations {
			folded := []schema.Turn{schema.NewTurn(schema.TurnSummary, llm.Assistant(text))}
			s.attentionMu.Lock()
			s.mu.Lock()
			snapLen := len(s.history)
			snapRev := s.historyRevision
			_, ok := s.publishFoldedHistory(snapLen, snapRev, folded)
			s.mu.Unlock()
			s.attentionMu.Unlock()
			if !ok {
				t.Errorf("publishFoldedHistory refused a snapshot taken under s.mu")
			}
		}
	}()

	// writer 3: record a measurement at a history length read under s.mu.
	// Every call must be accepted; no SetProfile runs during this test.
	go func() {
		defer wg.Done()
		for range iterations {
			s.mu.Lock()
			historyLen := len(s.history)
			s.mu.Unlock()
			if accepted := s.contextMgr.RecordInputTokensFor(s.profile, 1000, historyLen, ""); !accepted {
				refused.Add(1)
			}
		}
	}()

	// reader: every sample must hold the ratio and remaining identities and
	// report the fixture's only known window state.
	go func() {
		defer wg.Done()
		for range iterations {
			metrics, pressure := s.ContextStatus()
			if metrics.Window != wantWindow || metrics.Assumed {
				t.Errorf("Window/Assumed = %d/%v, want %d/false", metrics.Window, metrics.Assumed, wantWindow)
			}
			checkContextStatusInvariants(t, metrics, pressure)
		}
	}()

	wg.Wait()
	if n := refused.Load(); n != 0 {
		t.Fatalf("RecordInputTokensFor refused %d of %d calls", n, iterations)
	}

	// Freshness after the writers quiesce. This measurement is fixture-authored
	// by length, not estimator-derived.
	s.mu.Lock()
	finalLen := len(s.history)
	s.mu.Unlock()
	if accepted := s.contextMgr.RecordInputTokensFor(s.profile, 300, finalLen, ""); !accepted {
		t.Fatal("RecordInputTokensFor refused the fixture's own profile after the writers stopped")
	}
	metrics, pressure := s.ContextStatus()
	if metrics.Used != 300 {
		t.Fatalf("Used after final measurement = %d, want 300", metrics.Used)
	}
	if metrics.Window != wantWindow || metrics.Assumed {
		t.Fatalf("Window/Assumed after final measurement = %d/%v, want %d/false", metrics.Window, metrics.Assumed, wantWindow)
	}
	checkContextStatusInvariants(t, metrics, pressure)
}

// TestContextStatusMemoMatchesFullRecomputeAcrossAppends proves the incremental
// path agrees with a full recompute after every append. Rounding is the risk: the
// estimator divides summed chars by four once over the whole list, so a memo that
// added per-prefix token totals would drift as soon as a prefix's chars were not a
// multiple of four. The fixture's messages are 10 chars for that reason.
func TestContextStatusMemoMatchesFullRecomputeAcrossAppends(t *testing.T) {
	s := newSession(t)
	for _, turn := range contextStatusHistory(12, "0123456789") {
		s.recordTurn(turn, turn)
		assertMemoIsExact(t, s, "after append")
	}
}

// TestContextStatusMemoMatchesFullRecomputeAcrossFold proves a fold publish takes
// the exact path. A fold replaces history wholesale and bumps historyRevision,
// which is what tells the memo the prefix it walked no longer describes history.
func TestContextStatusMemoMatchesFullRecomputeAcrossFold(t *testing.T) {
	s := newSession(t)
	recordContextStatusMemoSteps(t, s, 6, "before fold")
	if _, ok := foldContextStatusToSummary(s, contextStatusText()); !ok {
		t.Fatal("publishFoldedHistory refused the fixture's own snapshot")
	}
	assertMemoIsExact(t, s, "after fold publish")
}

// TestContextStatusMemoMatchesFullRecomputeAcrossOrphanRepair proves the repair
// path takes the exact path. Repair splices a synthetic turn into the MIDDLE of
// history (not the end), so a memo that only tracked length would keep a prefix
// that no longer matches. The synthetic fixture is the shape
// session_orphaned_tool_repair_test.go uses: a tool call with no result.
func TestContextStatusMemoMatchesFullRecomputeAcrossOrphanRepair(t *testing.T) {
	s := newSession(t)
	const callID = "orphan_call"
	call := llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentPart{{
			Kind: llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{
				ID:        callID,
				Name:      "probe",
				Type:      "function",
				Arguments: json.RawMessage(`{}`),
			},
		}},
	}
	orphan := schema.NewTurn(schema.TurnAssistant, call)
	s.recordTurn(orphan, orphan)
	assertMemoIsExact(t, s, "before repair")

	s.mu.Lock()
	beforeRevision := s.historyRevision
	beforeLen := len(s.history)
	s.mu.Unlock()
	if repaired := s.repairOrphanedToolResults(t.Context(), "test"); repaired == 0 {
		t.Fatal("fixture produced no orphan to repair, so this test would prove nothing")
	}
	s.mu.Lock()
	afterRevision, afterLen := s.historyRevision, len(s.history)
	s.mu.Unlock()
	if afterRevision == beforeRevision {
		t.Fatalf("repair changed history (%d -> %d turns) without bumping historyRevision (%d), so a stale prefix would be reused",
			beforeLen, afterLen, beforeRevision)
	}
	assertMemoIsExact(t, s, "after orphan repair")
}

// TestContextStatusMemoInvalidatesOnProfileAndMeasurementChange proves the other
// two inputs are in the key. A profile swap changes the window and the replay
// rule; an API measurement changes the baseline the walk starts from. Either one
// alone must force a full recompute.
func TestContextStatusMemoInvalidatesOnProfileAndMeasurementChange(t *testing.T) {
	t.Run("API measurement", func(t *testing.T) {
		s := newSession(t)
		recordContextStatusMemoSteps(t, s, 4, "before measurement")
		if accepted := s.contextMgr.RecordInputTokensFor(s.profile, 300, 1, ""); !accepted {
			t.Fatal("RecordInputTokensFor refused the fixture's own profile")
		}
		assertMemoIsExact(t, s, "after measurement")
		// The measured baseline is 300 tokens at a history length of 1, so the
		// estimate is 300 plus the three turns appended since: 3*1024/4 = 768.
		// A memo that reused a whole-history char/4 prefix could not produce this,
		// and neither could one that ignored the measurement.
		const want = 300 + 3*contextStatusMessageChars/4
		if used, _ := s.ContextStatus(); used.Used != want {
			t.Fatalf("Used = %d after a 300-token measurement at length 1, want %d", used.Used, want)
		}
	})

	t.Run("profile swap", func(t *testing.T) {
		s := newSession(t)
		recordContextStatusMemoSteps(t, s, 4, "before profile swap")
		s.mu.Lock()
		previous := s.profile
		s.mu.Unlock()
		// A clone with a different context window: the swap changes the reported
		// Window, which must be visible immediately and must not reuse the memo.
		swapped := *previous
		s.contextMgr.SetProfile(&swapped)
		assertMemoIsExact(t, s, "after profile swap")
		s.contextMgr.SetProfile(previous)
		assertMemoIsExact(t, s, "after swap back")
	})
}

// TestContextStatusTailCopyIsExact proves the copy a sample takes after an
// append answers exactly what a copy of the whole transcript answers. The
// session copies only the turns the memo has not walked, so a skipped prefix
// that disagrees with the memo's own prefix would show up here as a different
// total, not as a tolerance.
func TestContextStatusTailCopyIsExact(t *testing.T) {
	s := newSession(t)
	for i, turn := range contextStatusHistory(8, "0123456789") {
		s.recordTurn(turn, turn)

		s.mu.Lock()
		covered, ok := s.contextMgr.ObserveHistory(s.historyRevision, len(s.history))
		full := append([]schema.Turn{}, s.history...)
		revision := s.historyRevision
		s.mu.Unlock()
		if !ok {
			// Only the first append has nothing to reuse; every later one starts
			// from a prefix a previous sample walked.
			if i > 0 {
				t.Fatalf("append %d: the manager holds no covered prefix after a warm sample", i)
			}
			covered = 0
		}
		if covered > len(full) {
			t.Fatalf("append %d: covered prefix %d exceeds history %d", i, covered, len(full))
		}

		// Warm the memo from the whole transcript, then ask again through the
		// tail slice the session would copy. The two answers must be identical.
		wantMetrics, wantPressure, _, ok := s.contextMgr.EstimateStatusForHistory(full, len(full), 0, revision)
		if !ok {
			t.Fatalf("append %d: the manager could not answer from the whole transcript", i)
		}
		gotMetrics, gotPressure, _, ok := s.contextMgr.EstimateStatusForHistory(full[covered:], len(full), 0, revision)
		if !ok {
			t.Fatalf("append %d: the manager could not answer from the tail copy after a covered prefix of %d", i, covered)
		}
		if gotMetrics != wantMetrics || gotPressure != wantPressure {
			t.Fatalf("append %d: tail copy (covered %d) answered %+v/%v, whole transcript answered %+v/%v",
				i, covered, gotMetrics, gotPressure, wantMetrics, wantPressure)
		}
	}
}

// TestContextStatusTailCopyRefusesAnUncoveredPrefix proves the tail path cannot
// silently report a prefix. A slice that starts after the memo's own baseline
// leaves turns in neither the memo nor the copy, so the manager must refuse and
// let the caller copy the whole transcript.
func TestContextStatusTailCopyRefusesAnUncoveredPrefix(t *testing.T) {
	s := newSession(t)
	text := contextStatusText()
	for range 4 {
		turn := schema.NewTurn(schema.TurnAssistant, llm.Assistant(text))
		s.recordTurn(turn, turn)
	}
	full, revision := snapshotContextStatusHistory(s)

	// Nothing has been walked yet, so a tail starting past the beginning skips
	// turns no memo covers.
	if _, _, _, ok := s.contextMgr.EstimateStatusForHistory(full[2:], len(full), 0, revision); ok {
		t.Fatal("the manager answered from a tail whose skipped prefix it never walked")
	}
	// The whole transcript is still answerable, and the session's own sample
	// recovers through that path.
	wantMetrics, wantPressure, _, ok := s.contextMgr.EstimateStatusForHistory(full, len(full), 0, revision)
	if !ok {
		t.Fatal("the manager could not answer from the whole transcript")
	}
	gotMetrics, gotPressure := s.ContextStatus()
	assertContextStatusMatchesReference(t, gotMetrics, gotPressure, wantMetrics, wantPressure, "ContextStatus vs whole transcript")
}

// sampleContextStatus is the only part of this benchmark that differs between
// the pinned baseline and the candidate.
func sampleContextStatus(s *Session) {
	_, _ = s.ContextStatus()
}

func BenchmarkContextStatusSampling(b *testing.B) {
	benchmarkContextStatusSampling(b, sampleContextStatus)
}

// benchmarkContextStatusSampling is the shared benchmark body for the paired
// baseline/candidate trees. sample is each tree's only differing adapter: the
// pinned baseline has no paired call, so its adapter samples metrics then
// pressure; the candidate adapter samples ContextStatus once.
func benchmarkContextStatusSampling(b *testing.B, sample func(*Session)) {
	b.Helper()
	cases := []struct {
		name     string
		turns    int
		measured bool
	}{
		{name: "10turns", turns: 10},
		{name: "1000turns", turns: 1000},
		{name: "10000turns", turns: 10000},
		{name: "10000turnsMeasured", turns: 10000, measured: true},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			s, _ := newContextStatusLargeFixture(tc.turns)
			if tc.measured {
				s.contextMgr.RecordInputTokens(40000, 5000, "")
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				sample(s)
			}
		})
	}
}

// BenchmarkContextStatusSamplingAfterAppend measures the sample the daemon
// actually takes: one per event that announces a finished round, by which time
// the round has appended its turn. The shipped benchmark samples an unchanged
// history, where the memo answers with no copy at all, so it cannot see the
// copy an append forces; this one appends between samples and reports the
// copy that costs.
func BenchmarkContextStatusSamplingAfterAppend(b *testing.B) {
	for _, turns := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("%dturns", turns), func(b *testing.B) {
			s, _ := newContextStatusLargeFixture(turns)
			turn := schema.NewTurn(schema.TurnAssistant, llm.Assistant(contextStatusText()))
			// Grow to the final length outside the timed region and warm the
			// previous round's sample, so the append's own reallocation is not
			// charged to the sample.
			prepareContextStatusAppends(s, b.N)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				appendContextStatusTurn(s, turn)
				sampleContextStatus(s)
			}
		})
	}
}

func TestS2Cov_WarningHookMessage(t *testing.T) {
	t.Parallel()
	wd := events.WarningData{Message: "boom"}
	if got := warningHookMessage(wd); got != "boom" {
		t.Fatalf("value = %q, want boom", got)
	}
	if got := warningHookMessage(events.CompactionTurnData{Kind: "SUMMARY"}); got == "" {
		t.Fatalf("default branch returned empty for non-warning data")
	}
}

// spyStrategy records calls to ManageContext and AfterAction for test assertions.
type spyStrategy struct {
	mu                 sync.Mutex
	manageContextCalls int
	afterActionCalls   int
	toolsDefs          []tool.RegisteredTool
}

func (s *spyStrategy) Name() string { return "spy" }

func (s *spyStrategy) Tools() []tool.RegisteredTool { return s.toolsDefs }

func (s *spyStrategy) ManageContext(ctx context.Context, history *[]schema.Turn, sysPromptChars int, emitFn func(events.EventKind, events.EventData)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.manageContextCalls++
	return nil
}

func (s *spyStrategy) AfterAction(ctx context.Context, history []schema.Turn, client *llm.Client) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.afterActionCalls++
	return nil
}

func (s *spyStrategy) ManageContextCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.manageContextCalls
}

func (s *spyStrategy) AfterActionCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.afterActionCalls
}

func TestSession_ContextStrategy_SpyHooks(t *testing.T) {
	t.Parallel()
	// Verify that ManageContext is called before LLM requests and
	// AfterAction is called after tool execution rounds.
	dir := t.TempDir()

	spy := &spyStrategy{}

	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
					ID:        "call_1",
					Name:      "read_file",
					Arguments: []byte(`{"file_path": "` + dir + `/test.txt"}`),
				}},
			},
		}}
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	})
	c.Register(f)

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		testOnly: testConfig{contextStrategyOverride: spy},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	ctx := tripwireCtx(t)

	out, err := sess.ProcessInput(ctx, "hi", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if out != "done" {
		t.Fatalf("expected output %q, got %q", "done", out)
	}

	// ManageContext is called once per LLM round (2 rounds = 2 calls).
	if got := spy.ManageContextCount(); got != 2 {
		t.Errorf("ManageContext call count: got %d, want 2", got)
	}

	// AfterAction is called once per completed tool round. The explicit
	// communicate final response is also a tool round under the new contract.
	if got := spy.AfterActionCount(); got != 2 {
		t.Errorf("AfterAction call count: got %d, want 2", got)
	}
}

func TestSession_ContextStrategy_UnknownStrategyError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	_, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		ContextStrategy: "nonexistent",
	})
	if err == nil {
		t.Fatal("expected error for unknown context strategy, got nil")
	}
}

func TestCompactionThresholdScale(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	check := func(name string, got, want float64) {
		t.Helper()
		if diff := got - want; diff > 0.001 || diff < -0.001 {
			t.Errorf("%s: got %.4f, want %.4f", name, got, want)
		}
	}

	// Scale=0.5 applies normally (all results ≥ 0.20 floor).
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		testOnly: testConfig{compactionThresholdScale: 0.5},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	cm := sess.contextMgr
	check("CheckpointThreshold", cm.CheckpointThreshold, 0.45) // 0.90 * 0.5
	check("SummarizeThreshold", cm.SummarizeThreshold, 0.475)  // 0.95 * 0.5
	check("WarnThreshold", cm.WarnThreshold, 0.375)            // 0.75 * 0.5
	sess.Close()

	// Scale=0.1 clamps to 0.20 floor.
	sess2, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		testOnly: testConfig{compactionThresholdScale: 0.1},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	cm2 := sess2.contextMgr
	check("CheckpointThreshold clamped", cm2.CheckpointThreshold, 0.20)
	check("SummarizeThreshold clamped", cm2.SummarizeThreshold, 0.20)
	check("WarnThreshold clamped", cm2.WarnThreshold, 0.20)
	sess2.Close()
}

func TestSession_ContextStrategy_DefaultIsCompact(t *testing.T) {
	t.Parallel()
	// When no strategy is specified, default to compactStrategy.
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if sess.strategy == nil {
		t.Fatal("expected strategy to be set")
	}
	if sess.strategy.Name() != "compact" {
		t.Errorf("expected default strategy name %q, got %q", "compact", sess.strategy.Name())
	}
}

func TestSession_ContextStrategy_RecallAliasesCompact(t *testing.T) {
	t.Parallel()
	// "recall" is a legacy alias for "compact"; verify it selects the compact
	// strategy so that existing configs naming "recall" keep working after the
	// recall tool was removed.
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		ContextStrategy: "recall",
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if sess.strategy == nil {
		t.Fatal("expected strategy to be set")
	}
	if sess.strategy.Name() != "compact" {
		t.Errorf("recall alias: expected strategy name %q, got %q", "compact", sess.strategy.Name())
	}
}

// s2cov_afterActionErrStrategy is a context strategy whose AfterAction always
// errors, so notifyStrategyAfterAction's warning branch runs.
type s2cov_afterActionErrStrategy struct{}

func (s2cov_afterActionErrStrategy) Name() string { return "s2cov-afteraction-err" }

func (s2cov_afterActionErrStrategy) Tools() []tool.RegisteredTool { return nil }

func (s2cov_afterActionErrStrategy) ManageContext(_ context.Context, _ *[]schema.Turn, _ int, _ func(events.EventKind, events.EventData)) error {
	return nil
}

func (s2cov_afterActionErrStrategy) AfterAction(_ context.Context, _ []schema.Turn, _ *llm.Client) error {
	return errors.New("afteraction boom")
}

// TestS2Cov_NotifyStrategyAfterAction_WarnsOnError proves a strategy AfterAction
// error surfaces as a warning, not a turn failure.
func TestS2Cov_NotifyStrategyAfterAction_WarnsOnError(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		testOnly:         testConfig{contextStrategyOverride: s2cov_afterActionErrStrategy{}},
	}))
	col := newChanCollector()
	go col.drain(sess)

	if err := sess.notifyStrategyAfterAction(context.Background()); err != nil {
		t.Fatalf("notifyStrategyAfterAction returned err = %v, want nil (warning only)", err)
	}

	sess.Close()
	<-col.done // wait for the drain goroutine to consume every event before asserting
	if !col.contains("strategy AfterAction error") {
		t.Fatalf("no AfterAction warning; got %v", col.messages())
	}
}

// TestS2Cov_SelectStrategy_AllNamedStrategies drives NewSession through every
// recognized ContextStrategy so selectStrategy's switch arms are all built, plus
// the unknown-strategy error path.
func TestS2Cov_SelectStrategy_AllNamedStrategies(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"", "compact", "recall", "session-log", "ooda"} {
		t.Run("strategy="+name, func(t *testing.T) {
			t.Parallel()
			sess := newSession(t, withConfig(SessionConfig{
				MaxSubagentDepth: 1,
				ContextStrategy:  name,
				testOnly:         testConfig{skipGitSnapshot: true},
			}))
			if sess == nil {
				t.Fatalf("nil session for strategy %q", name)
			}
		})
	}
}

// windowListingProtocol serves a per-instance live listing: the rows an
// instance lists, or the error its listing fails with.
type windowListingProtocol struct {
	id   string
	rows map[string][]registry.Model
	errs map[string]error
}

func (p windowListingProtocol) ID() string            { return p.id }
func (windowListingProtocol) PrunablePaths() []string { return nil }
func (windowListingProtocol) BuildBody(llm.Request, registry.Resolved) (map[string]any, error) {
	return map[string]any{}, nil
}
func (windowListingProtocol) Complete(context.Context, llm.Request, registry.Resolved) (llm.Response, error) {
	return llm.Response{}, nil
}
func (windowListingProtocol) Stream(context.Context, llm.Request, registry.Resolved) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}
func (windowListingProtocol) CountTokens(context.Context, llm.Request, registry.Resolved) (int, error) {
	return 0, llm.ErrInputTokenCountUnsupported
}
func (p windowListingProtocol) ListModels(_ context.Context, res registry.Resolved) ([]registry.Model, error) {
	if err := p.errs[res.Instance]; err != nil {
		return nil, err
	}
	return p.rows[res.Instance], nil
}

var registerWindowListingProtocol sync.Once

// windowRecordClient is a client whose registry holds a gateway listing a 500K
// window for "wide" and none for "narrow", and a gateway whose listing fails.
// No listing has been applied yet, so a profile resolved from it knows no live
// window.
func windowRecordClient(t *testing.T) (*llm.Client, *registry.Registry) {
	t.Helper()
	const protocolID = "test-proto-window-record"
	registerWindowListingProtocol.Do(func() {
		llm.RegisterProtocol(windowListingProtocol{
			id: protocolID,
			rows: map[string][]registry.Model{
				"gw-listed": {
					{ID: "wide", Caps: registry.Caps{ContextWindow: new(500_000)}},
					{ID: "narrow"},
				},
			},
			errs: map[string]error{"gw-down": errors.New("listing unavailable")},
		})
	})
	gateway := func() registry.Provider {
		return registry.Provider{Base: "openai-compatible", Protocol: protocolID, Transport: registry.Transport{BaseURL: "http://gw.invalid/v1"}}
	}
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{"gw-listed": gateway(), "gw-down": gateway()}),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	for _, inst := range r.Instances() {
		if inst.Name != "gw-listed" && inst.Name != "gw-down" {
			client.Register(&fakeAdapter{name: inst.Name})
		}
	}
	return client, r
}

func windowRecordSession(t *testing.T) *Session {
	t.Helper()
	client, r := windowRecordClient(t)
	home, err := provider.Resolve(r, "gw-listed/wide")
	if err != nil {
		t.Fatalf("home profile: %v", err)
	}
	return newSession(t,
		withClient(client),
		withProfile(home),
		withConfig(SessionConfig{
			StateDir:       t.TempDir(),
			ResolveProfile: func(ref string) (*provider.Profile, error) { return provider.Resolve(r, ref) },
			testOnly:       testConfig{skipGitSnapshot: true},
		}),
	)
}

func lastModelSwitchRecord(t *testing.T, sess *Session) schema.ModelSwitchInfo {
	t.Helper()
	data, err := transcriptview.ReadTranscriptFull(context.Background(), sess.TranscriptPath(), "")
	if err != nil {
		t.Fatal(err)
	}
	var last *schema.ModelSwitchInfo
	for _, entry := range data.Entries {
		if entry.Turn.Kind == schema.TurnModelSwitch {
			last = entry.Turn.ModelSwitch
		}
	}
	if last == nil {
		t.Fatal("no MODEL_SWITCH entry in the transcript")
	}
	return *last
}

// The window a switch budgets against, and where it came from, is part of the
// durable switch record, the session metadata, and the context metrics.
func TestSetModel_RecordsBudgetingWindowAndSource(t *testing.T) {
	sess := windowRecordSession(t)
	for _, tc := range []struct {
		model      string
		wantWindow int
		wantSource string
	}{
		{"gw-listed/wide", 500_000, registry.LayerLive},
		{"gw-listed/narrow", contextmgr.AssumedContextWindow, provider.ContextWindowSourceAssumed},
		{"gw-down/unlisted", contextmgr.AssumedContextWindow, provider.ContextWindowSourceAssumed},
	} {
		if err := sess.SetModel("", tc.model); err != nil {
			t.Fatalf("SetModel(%s): %v", tc.model, err)
		}
		rec := lastModelSwitchRecord(t, sess)
		if rec.ContextWindow != tc.wantWindow || rec.ContextWindowSource != tc.wantSource {
			t.Errorf("%s: MODEL_SWITCH window = %d from %q, want %d from %q", tc.model, rec.ContextWindow, rec.ContextWindowSource, tc.wantWindow, tc.wantSource)
		}
		meta := sess.Meta()
		if meta.ContextWindow != tc.wantWindow || meta.ContextWindowSource != tc.wantSource {
			t.Errorf("%s: meta window = %d from %q, want %d from %q", tc.model, meta.ContextWindow, meta.ContextWindowSource, tc.wantWindow, tc.wantSource)
		}
		metrics, _ := sess.ContextStatus()
		if metrics.WindowSource != tc.wantSource {
			t.Errorf("%s: metrics source = %q, want %q", tc.model, metrics.WindowSource, tc.wantSource)
		}
	}
}

// A restored session re-resolves its window from the instance's live listing
// and records it in the metadata it saves next.
func TestRestore_RecordsBudgetingWindowAndSource(t *testing.T) {
	sess := windowRecordSession(t)
	meta := sess.Meta()
	sess.Close()

	client, r := windowRecordClient(t)
	profile, err := provider.Resolve(r, "gw-listed/wide")
	if err != nil {
		t.Fatal(err)
	}
	if profile.ContextWindowSource() != provider.ContextWindowSourceAssumed {
		t.Fatalf("fixture must start without a live window, got %q", profile.ContextWindowSource())
	}
	dir := t.TempDir()
	resumed, err := RestoreSessionFromMetaWithConfig(client, profile, execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	defer resumed.Close()
	got := resumed.Meta()
	if got.ContextWindow != 500_000 || got.ContextWindowSource != registry.LayerLive {
		t.Fatalf("restored meta window = %d from %q, want 500000 from live", got.ContextWindow, got.ContextWindowSource)
	}
}

// After a fallback served the round, the context manager measures against the
// fallback, so the status pairs the fallback's usage with the fallback's window
// and source, not the primary's.
func TestContextStatus_DescribesTheFallbackThatServedTheRound(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&agenttest.ModelTrackingAdapter{
		Provider: "anthropic",
		Respond: func(req llm.Request) (llm.Response, error) {
			if req.Model == "claude-opus-4-6" {
				return llm.Response{}, llm.ErrorFromHTTPStatus("anthropic", 403, "primary denied", nil, nil)
			}
			resp := agenttest.FinalResponse("fallback answered")
			resp.Usage = llm.Usage{InputTokens: 50_000}
			return resp, nil
		},
	})
	primary := newAnthropicProfile("claude-opus-4-6")
	fallback := newAnthropicProfile("claude-opus-4-5")
	if primary.ContextWindowSize() == fallback.ContextWindowSize() {
		t.Fatalf("fixture needs different windows, both %d", primary.ContextWindowSize())
	}
	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(c, withTestSessionNamer(c, primary), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:       dir,
		LLMRetryPolicy: &policy,
		ModelFallbacks: []string{"claude-opus-4-5"},
		testOnly:       testConfig{metaFS: afero.NewMemMapFs()},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	go func() {
		for range sess.Events() {
		}
	}()
	if _, err := sess.ProcessInput(context.Background(), "hello", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	metrics, pressure := sess.ContextStatus()
	if metrics.Window != fallback.ContextWindowSize() || metrics.WindowSource != fallback.ContextWindowSource() {
		t.Fatalf("window = %d from %q, want the fallback's %d from %q", metrics.Window, metrics.WindowSource, fallback.ContextWindowSize(), fallback.ContextWindowSource())
	}
	if metrics.Used < 50_000 || pressure != float64(metrics.Used)/float64(metrics.Window) {
		t.Fatalf("used %d and pressure %v must both be measured against the fallback window %d", metrics.Used, pressure, metrics.Window)
	}
}
