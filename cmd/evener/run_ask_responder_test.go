package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
)

// Only the LLM is scripted. The responder runs as a real subprocess.
func writeFakeResponder(t *testing.T, dir, body string) string {
	t.Helper()
	path := filepath.Join(dir, "responder.sh")
	writeExecutable(t, path, "#!/bin/sh\n"+body)
	return path
}

func runWithAskResponder(t *testing.T, prompt, responder string) (string, string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	err := run(context.Background(), runConfig{
		prompt: prompt, model: "openai/gpt-test", workDir: t.TempDir(), stateDir: t.TempDir(),
		noDefaultMarketplaces: true, askResponder: responder, stdout: &stdout, stderr: &stderr,
	})
	return stdout.String(), stderr.String(), err
}

func askResponderSessionFlags(t *testing.T, responder string) (nonInteractive, attached bool) {
	t.Helper()
	installRunScriptedProvider(t, &scriptedProvider{name: "openai"})
	oldProvision := runProvisionSandbox
	t.Cleanup(func() { runProvisionSandbox = oldProvision })
	seen := false
	runProvisionSandbox = func(_ *execenv.LocalExecutionEnvironment, cfg *agent.SessionConfig, _ string) error {
		nonInteractive = cfg.NonInteractive
		attached = cfg.AskResponderAttached
		seen = true
		return errStopAfterConfig
	}
	_, _, err := runWithAskResponder(t, "hi", responder)
	if !errors.Is(err, errStopAfterConfig) {
		t.Fatalf("run error = %v", err)
	}
	if !seen {
		t.Fatal("runProvisionSandbox was never called")
	}
	return nonInteractive, attached
}

// --ask-responder attaches to this process only. A later resume restores
// the same NonInteractive flag as a plain one-shot run.
func TestRunAskResponderFlagSetsInteractiveSession(t *testing.T) {
	gotNonInteractive, gotAttached := askResponderSessionFlags(t, "/bin/true")
	if !gotNonInteractive || !gotAttached {
		t.Fatalf("NonInteractive = %v, AskResponderAttached = %v; want true, true when --ask-responder is set", gotNonInteractive, gotAttached)
	}
}

func TestRunNoAskResponderKeepsNonInteractive(t *testing.T) {
	gotNonInteractive, _ := askResponderSessionFlags(t, "")
	if !gotNonInteractive {
		t.Fatal("NonInteractive = false, want true when --ask-responder is unset")
	}
}

// TestRunAskResponderAnswersQuestionAndContinues: the model asks a
// question, the fake responder answers it from real stdin JSON, the answer
// reaches the session as the next user input, and the turn continues to a
// final communicate.
func TestRunAskResponderAnswersQuestionAndContinues(t *testing.T) {
	adapter := &scriptedProvider{name: "openai", steps: []func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			return scriptedToolCalls(scriptedAskUserCall("ask1", "", "Which database?", serveAskOption{Label: "Postgres", Description: "Postgres"}, serveAskOption{Label: "SQLite", Description: "SQLite"}))
		},
		func(llm.Request) llm.Response { return scriptedCommunicate("used the answer") },
	}}
	installRunScriptedProvider(t, adapter)

	dir := t.TempDir()
	capturePath := filepath.Join(dir, "captured-stdin.json")
	responder := writeFakeResponder(t, dir,
		"cat > "+capturePath+"\necho 'Go with SQLite, it is simpler.'\n")

	stdout, stderr, err := runWithAskResponder(t, "help me pick a db", responder)
	if err != nil {
		t.Fatalf("run error = %v (stderr: %s)", err, stderr)
	}
	if !strings.Contains(stdout, "used the answer") {
		t.Fatalf("stdout = %q, want the final communicate message", stdout)
	}

	captured, err := os.ReadFile(capturePath)
	if err != nil {
		t.Fatalf("responder never received stdin: %v", err)
	}
	if !strings.Contains(string(captured), "Which database?") {
		t.Fatalf("captured stdin = %q, want the full question text", captured)
	}
	if !strings.Contains(string(captured), "Postgres") || !strings.Contains(string(captured), "SQLite") {
		t.Fatalf("captured stdin = %q, want both option labels", captured)
	}

	reqs := adapter.Requests()
	if len(reqs) != 2 {
		t.Fatalf("provider saw %d requests, want 2 (ask round + answer round)", len(reqs))
	}
	last := reqs[1].Messages
	found := false
	for _, m := range last {
		if strings.Contains(m.Text(), "Go with SQLite") {
			found = true
		}
	}
	if !found {
		t.Fatalf("second request never carried the responder's answer: %+v", last)
	}
}

// TestRunAskResponderStopsAfterRoundCap: the model keeps asking forever; the
// responder loop stops after 3 rounds rather than looping indefinitely.
func TestRunAskResponderStopsAfterRoundCap(t *testing.T) {
	askStep := func(llm.Request) llm.Response {
		return scriptedToolCalls(scriptedAskUserCall("ask", "", "Continue?", serveAskOption{Label: "Yes", Description: "Yes"}, serveAskOption{Label: "No", Description: "No"}))
	}
	adapter := &scriptedProvider{name: "openai", steps: []func(llm.Request) llm.Response{
		askStep, askStep, askStep, askStep, askStep, askStep,
	}}
	installRunScriptedProvider(t, adapter)

	dir := t.TempDir()
	counterPath := filepath.Join(dir, "count")
	responder := writeFakeResponder(t, dir,
		"n=$(cat "+counterPath+" 2>/dev/null || echo 0)\n"+
			"n=$((n+1))\n"+
			"echo \"$n\" > "+counterPath+"\n"+
			"cat >/dev/null\n"+
			"echo \"answer $n\"\n")

	_, stderr, err := runWithAskResponder(t, "loop", responder)
	if err != nil {
		t.Fatalf("run error = %v (stderr: %s)", err, stderr)
	}
	data, err := os.ReadFile(counterPath)
	if err != nil {
		t.Fatalf("responder counter file missing: %v", err)
	}
	got, convErr := strconv.Atoi(strings.TrimSpace(string(data)))
	if convErr != nil {
		t.Fatalf("counter file %q is not a number: %v", data, convErr)
	}
	if got != 3 {
		t.Fatalf("responder ran %d times, want exactly 3 (the round cap)", got)
	}
	// 1 initial round + 3 capped rounds = 4 provider requests.
	if reqs := adapter.Requests(); len(reqs) != 4 {
		t.Fatalf("provider saw %d requests, want 4", len(reqs))
	}
	if !strings.Contains(stderr, "[ask-responder]") {
		t.Fatalf("stderr = %q, want a logged [ask-responder] message when the round cap is reached with a question still pending", stderr)
	}
}

func scriptedShippingQuestion() *scriptedProvider {
	return &scriptedProvider{name: "openai", steps: []func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			return scriptedToolCalls(scriptedAskUserCall("ask1", "", "Ship today?", serveAskOption{Label: "Yes", Description: "Yes"}, serveAskOption{Label: "No", Description: "No"}))
		},
	}}
}

// TestRunAskResponderStopsOnNonZeroExit: a responder that exits non-zero
// stops the asking loop; the run ends as it would without a responder,
// with the question unanswered, and the responder's stderr is logged.
func TestRunAskResponderStopsOnNonZeroExit(t *testing.T) {
	adapter := scriptedShippingQuestion()
	installRunScriptedProvider(t, adapter)

	responder := writeFakeResponder(t, t.TempDir(), "cat >/dev/null\necho 'boom' >&2\nexit 3\n")
	_, stderr, err := runWithAskResponder(t, "ship it", responder)
	if err != nil {
		t.Fatalf("run error = %v, want the run to end cleanly with the question unanswered", err)
	}
	if !strings.Contains(stderr, "boom") {
		t.Fatalf("stderr = %q, want the responder's stderr logged", stderr)
	}
	if len(adapter.Requests()) != 1 {
		t.Fatalf("provider saw %d requests, want 1 (no answer round after the failure)", len(adapter.Requests()))
	}
}

// TestRunAskResponderStopsOnEmptyOutput: a responder that exits 0 but
// prints nothing also stops the loop.
func TestRunAskResponderStopsOnEmptyOutput(t *testing.T) {
	adapter := scriptedShippingQuestion()
	installRunScriptedProvider(t, adapter)

	responder := writeFakeResponder(t, t.TempDir(), "cat >/dev/null\n")
	_, _, err := runWithAskResponder(t, "ship it", responder)
	if err != nil {
		t.Fatalf("run error = %v, want the run to end cleanly with the question unanswered", err)
	}
	if len(adapter.Requests()) != 1 {
		t.Fatalf("provider saw %d requests, want 1 (no answer round after empty output)", len(adapter.Requests()))
	}
}

// TestRunAskResponderLoopReturnsCancellationInsteadOfSwallowingIt: when the
// responder command fails because the caller's context was cancelled
// (--timeout expiry, an interrupt), the loop must return that cancellation
// as the run's error, not silently succeed the way an ordinary responder
// failure (non-zero exit, empty output) does.
func TestRunAskResponderLoopReturnsCancellationInsteadOfSwallowingIt(t *testing.T) {
	client := scriptedRegistryClient(t, scriptedShippingQuestion())
	sess, err := agent.NewSession(client, provider.NewOpenAIProfile("gpt-test"), execenv.NewLocalExecutionEnvironment(t.TempDir()), agent.SessionConfig{StateDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	// TRIPWIRE: scripted in-process adapter, no real I/O; only fires on a genuine hang.
	setupCtx, setupCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer setupCancel()
	if _, err := sess.ProcessInput(setupCtx, "ship it", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !sess.HasPendingAsk() {
		t.Fatal("want a pending ask_user question before exercising the responder loop")
	}

	// A responder that blocks past the caller's own deadline.
	responder := writeFakeResponder(t, t.TempDir(), "cat >/dev/null\nsleep 5\necho too-late\n")

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, loopErr := runAskResponderLoop(ctx, sess, runConfig{askResponder: responder, stderr: &bytes.Buffer{}}, "")
	<-ctx.Done() // the deadline has definitely passed by the time we assert below

	if loopErr == nil {
		t.Fatal("want the run's cancellation returned as an error, not swallowed as success")
	}
	if !errors.Is(loopErr, context.DeadlineExceeded) {
		t.Fatalf("loop error = %v, want context.DeadlineExceeded (or wrapping it)", loopErr)
	}
}

// TestRejectAskResponderWithResume mirrors
// TestPluginSelectionResumeConflicts's table: --ask-responder combined with
// --resume, --resume-with, or --resume-last is rejected up front, because a
// restored session keeps NonInteractive from its persisted snapshot
// (RestoreSessionConfig carries no override) and its pending ask_user calls
// (if any) carry no askPendingCallArgs — the flag would silently do
// nothing rather than ever ask.
func TestRejectAskResponderWithResume(t *testing.T) {
	for _, test := range []struct {
		name       string
		resume     string
		resumeWith string
		resumeLast bool
		wantErr    bool
	}{
		{name: "resume", resume: "session", wantErr: true},
		{name: "resume-with", resumeWith: "session", wantErr: true},
		{name: "resume-last", resumeLast: true, wantErr: true},
		{name: "none", wantErr: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := rejectAskResponderWithResume("./responder.sh", test.resume, test.resumeWith, test.resumeLast)
			if (err != nil) != test.wantErr {
				t.Fatalf("error = %v, wantErr=%v", err, test.wantErr)
			}
		})
	}
	if err := rejectAskResponderWithResume("", "session", "session", true); err != nil {
		t.Fatalf("omitted --ask-responder rejected: %v", err)
	}
}

// TestRunRejectsAskResponderWithResume: run() itself refuses the
// combination before doing anything else (no provider load, no session),
// the same place it already refuses --enabled-plugins with --resume.
func TestRunRejectsAskResponderWithResume(t *testing.T) {
	err := run(context.Background(), runConfig{
		askResponder: "./responder.sh", resume: "some-session-id",
		workDir: t.TempDir(), stateDir: t.TempDir(), stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{},
	})
	if err == nil || !strings.Contains(err.Error(), "--ask-responder") {
		t.Fatalf("run error = %v, want a clear --ask-responder/--resume rejection", err)
	}
}

// TestAskResponderPayloadNamesUnrecordedArguments: the loop builds a payload
// only while a question is pending, so an empty argument list means the
// pending asks were rebuilt from the transcript (after a failed turn) and
// their call arguments were never recorded. The diagnostic must say that,
// not that nothing is pending.
func TestAskResponderPayloadNamesUnrecordedArguments(t *testing.T) {
	t.Parallel()
	_, err := askResponderPayload(nil)
	if err == nil {
		t.Fatal("want an error for a pending ask with no recorded arguments")
	}
	if !errors.Is(err, errPendingAskArgumentsUnrecorded) {
		t.Fatalf("error = %v, want errPendingAskArgumentsUnrecorded", err)
	}
}

// TestRunAskResponderCommandBoundsBackgroundedChild: a responder that
// backgrounds a long-running child (or a pipeline stage that outlives it)
// must not hold runAskResponderCommand past its timeout plus WaitDelay.
// exec.CommandContext's default single-process kill reaches only the direct
// `sh`; a grandchild it left behind can keep the captured stdout pipe open
// indefinitely, wedging the whole `evener run` on a real question long after
// the deadline passed (agent/internal/hooks/command_runtime.go faces and
// fixes the exact same shell-command problem via procgroup + WaitDelay).
//
// The call itself runs in a goroutine with its own bound, so a regression
// here fails this test in ~5s rather than hanging the suite for the
// backgrounded sleep's full duration.
func TestRunAskResponderCommandBoundsBackgroundedChild(t *testing.T) {
	responder := "sleep 5 & echo done"

	const timeout = 200 * time.Millisecond
	const bound = 5 * time.Second // timeout + askResponderWaitDelay + generous slack

	done := make(chan time.Duration, 1)
	go func() {
		start := time.Now()
		_, _ = runAskResponderCommand(context.Background(), responder, nil, timeout)
		done <- time.Since(start)
	}()

	select {
	case elapsed := <-done:
		if elapsed > bound {
			t.Fatalf("runAskResponderCommand took %s, want it bounded by the timeout (%s) plus WaitDelay, not the backgrounded sleep", elapsed, timeout)
		}
	case <-time.After(bound):
		t.Fatalf("runAskResponderCommand did not return within %s; a backgrounded child outlived the timeout", bound)
	}
}
