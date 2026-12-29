package agent

import (
	"context"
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
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/llm"
)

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
	var toolSigs []string
	var toolSigFailed []bool
	if _, err := sess.injectPostToolSteering(t.Context(), nil, nil, &toolSigs, &toolSigFailed); err != nil {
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
			if hist[len(hist)-1].Kind != schema.TurnSteering || !isTrailingSteeringTurn(hist[len(hist)-1]) {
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
// locked cache rebuild on the same s.cachedToolDefs/s.cachedSystemPrompt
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
	case <-time.After(closeFenceTripwire): // TRIPWIRE: a scripted close signals in well under a second; this only catches a hang.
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
	case <-time.After(closeFenceTripwire): // TRIPWIRE: a scripted operation reaches its held point in well under a second; this only catches a hang.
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
// both ensureCloseBudget and worktreeCleanupRun read.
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
