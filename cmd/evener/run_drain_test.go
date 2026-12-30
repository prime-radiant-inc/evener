package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/llm"
)

// TestRunDrainsDelegatedJobTreeBeforeExit is the PRI-2441 B1 regression: a
// one-shot `evener run` whose coordinator fires a fire-and-return delegate must
// keep re-driving until the delegated work completes, instead of SIGKILLing the
// child at Close(). The coordinator's real final answer (BUILD-COMPLETE) is only
// produced on the post-completion <delegate-notification> turn, so its presence on
// stdout proves the drain ran.
func TestRunDrainsDelegatedJobTreeBeforeExit(t *testing.T) {
	delegateDrainScenario(t, nil)
}

// delegateDrainScenario drives the delegate-drain scenario and asserts the
// delegate ran to completion and its notification produced the coordinator's
// real final answer. tweak, when non-nil, adjusts the run config before the run
// so a variant can change how the request is assembled without restating the
// choreography. It returns the scripted provider so a variant can inspect the
// requests the session actually built.
func delegateDrainScenario(t *testing.T, tweak func(*runConfig)) *scriptedProvider {
	tmp := t.TempDir()
	childArtifact := filepath.Join(tmp, "child-artifact.txt")

	const (
		rootPrompt = "ROOT-BUILD-PROMPT"
		childTask  = "CHILD-TASK-WRITE the artifact"
		finalMsg   = "BUILD-COMPLETE"
	)

	step := func(req llm.Request) llm.Response {
		text := requestFullText(req)
		delivered := requestDeliveredText(req)
		isRoot := strings.Contains(text, rootPrompt)
		if isRoot {
			switch {
			case strings.Contains(delivered, "<delegate-notification"):
				// The delegate finished and its completion was drained back to the
				// coordinator: emit the real final answer.
				return scriptedCommunicate(finalMsg)
			case strings.Contains(text, "CHILD-TASK-WRITE"):
				// Delegate already dispatched; end the coordinator's turn while the
				// child runs (this is where ProcessInput returns and Close() would
				// otherwise kill the child).
				return scriptedCommunicate("waiting on delegate")
			default:
				return scriptedDelegateCall("del_1", childTask)
			}
		}
		// Child session: write the artifact, then report done.
		if _, err := os.Stat(childArtifact); err != nil {
			return scriptedToolCalls(scriptedWriteFileCall("cw_1", childArtifact, "artifact"))
		}
		return scriptedCommunicate("child wrote artifact")
	}

	// One shared step function serves both root and child turns; supply plenty of
	// slots so neither session is starved.
	adapter := &scriptedProvider{name: "openai", steps: repeatedSteps(16, step)}
	installRunScriptedProvider(t, adapter)

	var stdout, stderr bytes.Buffer
	cfg := runConfig{
		prompt:           rootPrompt + ": delegate the build to a subagent and report BUILD-COMPLETE when it finishes.",
		model:            "openai/gpt-test",
		workDir:          tmp,
		verbose:          true,
		maxSubagentDepth: -1,
		stdout:           &stdout,
		stderr:           &stderr,
	}
	if tweak != nil {
		tweak(&cfg)
	}
	err := run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("run: %v\nstderr: %s", err, stderr.String())
	}

	if !strings.Contains(stdout.String(), finalMsg) {
		t.Fatalf("expected stdout to contain %q (proves the delegate completion was drained); got stdout=%q", finalMsg, stdout.String())
	}
	if _, statErr := os.Stat(childArtifact); statErr != nil {
		t.Fatalf("expected child artifact %s to exist (child ran to completion, was not killed); stat err: %v", childArtifact, statErr)
	}
	if strings.Contains(stderr.String(), "stopped_by_parent") {
		t.Fatalf("child was SIGKILLed by Close() (stopped_by_parent) instead of draining to completion; stderr=%s", stderr.String())
	}
	return adapter
}

func TestRunDrainsManagedShellBeforeExit(t *testing.T) {
	tests := []struct {
		name       string
		command    string
		wantStatus string
	}{
		{name: "completed", command: "printf shell-ok", wantStatus: "completed"},
		{name: "command exited nonzero", command: "printf shell-failed >&2; exit 7", wantStatus: "command_exited_nonzero"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			managedShellDrainScenario(t, tt.command, tt.wantStatus, nil)
		})
	}
}

// managedShellDrainScenario drives the managed-shell drain and asserts the
// terminal job notification reached the model on its own third round. tweak,
// when non-nil, adjusts the run config before the run so a variant can change
// how the request is assembled without restating the choreography. It returns
// the scripted provider so a variant can inspect the requests the session
// actually built.
func managedShellDrainScenario(t *testing.T, command, wantStatus string, tweak func(*runConfig)) *scriptedProvider {
	output := "shell-ok"
	exit := 0
	if wantStatus == "command_exited_nonzero" {
		output = "shell-failed"
		exit = 7
	}
	installHeldRunShell(t, newHeldShellExecutor(command, output, exit))
	adapter := &scriptedProvider{name: "openai", steps: []func(llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			if strings.Contains(requestDeliveredText(req), "<job-notification") {
				t.Fatal("initial request unexpectedly contained a job notification")
			}
			return scriptedToolCalls(scriptedShellCall("shell_1", command, "background"))
		},
		func(req llm.Request) llm.Response {
			if strings.Contains(requestDeliveredText(req), "<job-notification") {
				t.Fatal("tool-result request unexpectedly contained a job notification")
			}
			return scriptedCommunicate("waiting for shell")
		},
		func(req llm.Request) llm.Response {
			text := requestDeliveredText(req)
			if !strings.Contains(text, "<job-notification") || !strings.Contains(text, `job_type="shell"`) || !strings.Contains(text, `status="`+wantStatus+`"`) {
				t.Fatalf("notification request missing terminal shell status %q:\n%s", wantStatus, text)
			}
			return scriptedCommunicate("shell notification handled")
		},
	}}
	installRunScriptedProvider(t, adapter)

	var stdout, stderr bytes.Buffer
	cfg := runConfig{
		prompt:  "run the managed shell and handle its completion",
		model:   "openai/gpt-test",
		workDir: t.TempDir(),
		stdout:  &stdout,
		stderr:  &stderr,
	}
	if tweak != nil {
		tweak(&cfg)
	}
	if err := run(context.Background(), cfg); err != nil {
		t.Fatalf("run: %v\nstderr: %s", err, stderr.String())
	}
	if got := stdout.String(); !strings.Contains(got, "shell notification handled") {
		t.Fatalf("stdout = %q, want final notification-turn result", got)
	}
	if got := len(adapter.Requests()); got != 3 {
		t.Fatalf("model requests = %d, want exactly three", got)
	}
	return adapter
}

func TestRunDrainContinuesWhenNotificationTurnStartsAnotherShell(t *testing.T) {
	chainedShellDrainScenario(t, nil)
}

// chainedShellDrainScenario drives two chained managed shells and asserts the
// running count of delivered job notifications at every round. tweak, when
// non-nil, adjusts the run config before the run so a variant can change how the
// request is assembled without restating the choreography. It returns the
// scripted provider so a variant can inspect the requests the session actually
// built.
func chainedShellDrainScenario(t *testing.T, tweak func(*runConfig)) *scriptedProvider {
	// Shell A is gated so it cannot reach terminal completion until the drain
	// starts; otherwise its notification can beat the tool-result model round
	// and be folded into that request. Shell B needs no gate: it is launched
	// from A's notification turn, and a notification turn delivers a completion
	// that arrives during it at its next request. B is gated until that next
	// request (the one carrying B's tool result) has been built, so B can
	// never be folded into it. The model then answers that request only once B
	// has finalized: its answer ends A's turn, so B is already queued when the
	// drain looks again and the drain delivers it. Answering sooner would let
	// the drain find B still running on a slow runner, arm the undisposed-job
	// announcement, and announce B instead of delivering it when the recheck
	// tick beats B's completion (the same seam as A's barrier below).
	//
	// Releasing A is not enough: the drain must also not START until A has
	// finalized. A drain that begins while A is still running finds a sole
	// undisposed background job, arms the announcement ladder on its first
	// pass and parks; if the 250ms recheck tick then beats A's completion
	// wake, the second pass announces the undisposed job instead of
	// delivering the completion, and the third request carries no frame at
	// all (#1310: "shell A notification request count = 0, want 1", on a
	// loaded runner). awaitDurableJobCompletion is the barrier the held-shell
	// scenario already uses for the same seam. The half-second A spends
	// after the gate opens is deliberate and longer than the recheck
	// interval: without the barrier it makes the tick win every time, so the
	// scenario fails outright rather than once in a thousand runs.
	gate := filepath.Join(t.TempDir(), "release-shell-a")
	shellACommand := "while [ ! -f " + gate + " ]; do sleep 0.02; done; sleep 0.5; printf shell-a"
	var drainSession atomic.Pointer[agent.Session]
	releaseOnDrainStart(t, func() {
		if err := os.WriteFile(gate, []byte("go\n"), 0o600); err != nil {
			t.Errorf("release shell A: %v", err)
		}
	}, func(sess *agent.Session) {
		drainSession.Store(sess)
		awaitDurableJobCompletion(t, sess)
	})
	shellBGate := filepath.Join(t.TempDir(), "release-shell-b")
	shellBCommand := "while [ ! -f " + shellBGate + " ]; do sleep 0.02; done; printf shell-b"
	jobIDPattern := regexp.MustCompile(`job_id="([^"]+)"`)
	adapter := &scriptedProvider{name: "openai", steps: []func(llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			if got := strings.Count(requestDeliveredText(req), "<job-notification"); got != 0 {
				t.Fatalf("initial request notification count = %d, want 0", got)
			}
			return scriptedToolCalls(scriptedShellCall("shell_a", shellACommand, "background"))
		},
		func(req llm.Request) llm.Response {
			if got := strings.Count(requestDeliveredText(req), "<job-notification"); got != 0 {
				t.Fatalf("shell A tool-result request notification count = %d, want 0", got)
			}
			return scriptedCommunicate("waiting for A")
		},
		func(req llm.Request) llm.Response {
			if got := strings.Count(requestDeliveredText(req), "<job-notification"); got != 1 {
				t.Fatalf("shell A notification request count = %d, want 1", got)
			}
			return scriptedToolCalls(scriptedShellCall("shell_b", shellBCommand, "background"))
		},
		func(req llm.Request) llm.Response {
			if got := strings.Count(requestDeliveredText(req), "<job-notification"); got != 1 {
				t.Fatalf("shell B tool-result request notification count = %d, want only A's notification", got)
			}
			if err := os.WriteFile(shellBGate, []byte("go\n"), 0o600); err != nil {
				t.Errorf("release shell B: %v", err)
			}
			awaitDurableJobCompletion(t, drainSession.Load())
			return scriptedCommunicate("waiting for B")
		},
		func(req llm.Request) llm.Response {
			text := requestDeliveredText(req)
			if got := strings.Count(text, "<job-notification"); got != 2 {
				t.Fatalf("shell B notification request count = %d, want A and B", got)
			}
			matches := jobIDPattern.FindAllStringSubmatch(text, -1)
			if len(matches) != 2 || matches[0][1] == matches[1][1] {
				t.Fatalf("notification job ids = %v, want two distinct ids", matches)
			}
			return scriptedCommunicate("all shell work complete")
		},
	}}
	installRunScriptedProvider(t, adapter)

	var stdout, stderr bytes.Buffer
	cfg := runConfig{
		prompt:  "run chained managed shells and handle both completions",
		model:   "openai/gpt-test",
		workDir: t.TempDir(),
		stdout:  &stdout,
		stderr:  &stderr,
	}
	if tweak != nil {
		tweak(&cfg)
	}
	if err := run(context.Background(), cfg); err != nil {
		t.Fatalf("run: %v\nstderr: %s", err, stderr.String())
	}
	if got := stdout.String(); got != "all shell work complete\n" {
		t.Fatalf("stdout = %q, want only the post-B completion result", got)
	}
	if got := len(adapter.Requests()); got != 5 {
		t.Fatalf("model requests = %d, want exactly five", got)
	}
	return adapter
}

func scriptedDelegateCallWithAllowance(id, task string, allowance int) llm.Response {
	args, _ := json.Marshal(map[string]any{"prompt": task, "delegation_allowance": allowance})
	return scriptedToolCalls(llm.ToolCallData{ID: id, Name: "delegate", Arguments: args, Type: "function"})
}

// TestRunDrainsNestedDelegateSubtree is the roborev nested regression: a
// one-shot run whose root delegate (a coordinator) itself fire-and-returns a
// worker delegate must drain the WHOLE subtree before Close(). If the drain
// only watched the root's own jobs it could quiesce once the coordinator went
// idle and let Close() cancel the still-running worker.
//
// root --delegate(allowance=1)--> coordinator --delegate--> worker (writes file)
func TestRunDrainsNestedDelegateSubtree(t *testing.T) {
	tmp := t.TempDir()
	workerArtifact := filepath.Join(tmp, "worker-artifact.txt")

	const (
		rootPrompt = "ROOT-BUILD-PROMPT"
		coordTask  = "COORD-TASK coordinate the worker"
		workerTask = "WORKER-TASK write the artifact"
		finalMsg   = "BUILD-COMPLETE"
	)

	step := func(req llm.Request) llm.Response {
		text := requestFullText(req)
		delivered := requestDeliveredText(req)
		switch {
		case strings.Contains(text, rootPrompt):
			// Root coordinator.
			switch {
			case strings.Contains(delivered, "<delegate-notification"):
				return scriptedCommunicate(finalMsg)
			case strings.Contains(text, "COORD-TASK"):
				return scriptedCommunicate("root waiting on coordinator")
			default:
				return scriptedDelegateCallWithAllowance("del_coord", coordTask, 1)
			}
		case strings.Contains(text, "COORD-TASK"):
			// Mid-tree coordinator: delegate the worker, then wait for it.
			switch {
			case strings.Contains(delivered, "<delegate-notification"):
				return scriptedCommunicate("coordinator done")
			case strings.Contains(text, "WORKER-TASK"):
				return scriptedCommunicate("coordinator waiting on worker")
			default:
				return scriptedDelegateCall("del_worker", workerTask)
			}
		default:
			// Worker: write the artifact, then report done.
			if _, err := os.Stat(workerArtifact); err != nil {
				return scriptedToolCalls(scriptedWriteFileCall("ww_1", workerArtifact, "artifact"))
			}
			return scriptedCommunicate("worker wrote artifact")
		}
	}

	installRunScriptedProvider(t, &scriptedProvider{name: "openai", steps: repeatedSteps(40, step)})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var stdout, stderr bytes.Buffer
	err := run(ctx, runConfig{
		prompt:           rootPrompt + ": delegate a coordinator that delegates a worker; report BUILD-COMPLETE when the whole tree finishes.",
		model:            "openai/gpt-test",
		workDir:          tmp,
		verbose:          true,
		maxSubagentDepth: -1,
		stdout:           &stdout,
		stderr:           &stderr,
	})
	if err != nil {
		t.Fatalf("run: %v\nstderr tail: %s", err, tailString(stderr.String(), 2000))
	}

	if _, statErr := os.Stat(workerArtifact); statErr != nil {
		t.Fatalf("expected nested worker artifact %s to exist (subtree drained, worker not killed); stat err: %v", workerArtifact, statErr)
	}
	if !strings.Contains(stdout.String(), finalMsg) {
		t.Fatalf("expected stdout to contain %q (whole subtree drained back to root); got stdout=%q", finalMsg, stdout.String())
	}
	if strings.Contains(stderr.String(), "stopped_by_parent") {
		t.Fatalf("a subtree job was SIGKILLed by Close() (stopped_by_parent) instead of draining; stderr tail: %s", tailString(stderr.String(), 2000))
	}
}

func tailString(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}

// The root's answer in `evener run` is its latest accepted report. A drain
// turn driven by a finished delegate either reports again, and the new report
// wins, or ends without a report, and the earlier report stands and the run
// still succeeds.
func TestRunAnswerIsTheRootsLatestReport(t *testing.T) {
	tests := []struct {
		name          string
		afterDelegate llm.Response
		want          string
	}{
		{"drain turn reports again", scriptedCommunicate("REPORT_B"), "REPORT_B"},
		{"drain turn ends in bare text", llm.Response{Message: llm.Assistant("housekeeping")}, "REPORT_A"},
		{"drain turn gets empty responses", llm.Response{Message: llm.Assistant("")}, "REPORT_A"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmp := t.TempDir()
			childArtifact := filepath.Join(tmp, "child-artifact.txt")
			const rootPrompt = "ROOT-REPORT-PROMPT"
			// The delegate waits at a gate that opens when the drain starts,
			// so the root has reported A before any completion can reach it.
			gate := filepath.Join(tmp, "drain-started")
			releaseOnDrainStart(t, func() {
				if err := os.WriteFile(gate, []byte("go\n"), 0o600); err != nil {
					t.Errorf("open gate: %v", err)
				}
			}, nil)
			gateWait := ": GATE-WAIT; while [ ! -f " + shellquote.Literal(gate) + " ]; do sleep 0.02; done"
			notified := false
			step := func(req llm.Request) llm.Response {
				text := requestFullText(req)
				if strings.Contains(text, rootPrompt) {
					switch {
					case strings.Contains(requestDeliveredText(req), "<delegate-notification"):
						notified = true
						return tt.afterDelegate
					case strings.Contains(text, "CHILD-TASK"):
						return scriptedCommunicate("REPORT_A")
					default:
						return scriptedDelegateCall("del_1", "CHILD-TASK write the artifact")
					}
				}
				if !strings.Contains(text, "GATE-WAIT") {
					return scriptedToolCalls(scriptedForegroundShellCall("gate_1", gateWait))
				}
				if _, err := os.Stat(childArtifact); err != nil {
					return scriptedToolCalls(scriptedWriteFileCall("cw_1", childArtifact, "artifact"))
				}
				return scriptedCommunicate("child wrote artifact")
			}
			installRunScriptedProvider(t, &scriptedProvider{name: "openai", steps: repeatedSteps(24, step)})

			var stdout, stderr bytes.Buffer
			err := run(context.Background(), runConfig{
				prompt:           rootPrompt + ": delegate, report, then handle its completion.",
				model:            "openai/gpt-test",
				workDir:          tmp,
				maxSubagentDepth: -1,
				stdout:           &stdout,
				stderr:           &stderr,
			})
			if err != nil {
				t.Fatalf("run: %v\nstderr: %s", err, stderr.String())
			}
			if !notified {
				t.Fatalf("the delegate's completion never reached the root as a drain turn\nstderr: %s", stderr.String())
			}
			if got := strings.TrimSpace(stdout.String()); got != tt.want {
				t.Fatalf("stdout = %q, want %q", got, tt.want)
			}
		})
	}
}
