package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// requestFullText concatenates every request message's text, tool-call
// arguments, and tool-result content so a scripted step can route on any of
// them (delegate task text lives in the assistant tool-call arguments).
//
// It includes the system prompt, so it answers "does this text appear anywhere
// in the request", never "was this delivered to me". Route the session's own
// task text on it; ask about arriving notification frames with
// requestDeliveredText instead.
func requestFullText(req llm.Request) string {
	return messagesText(req.Messages)
}

// requestDeliveredText concatenates everything the session delivered to the
// model after the opening message — the view a scripted step needs to ask
// whether a notification frame has arrived.
//
// The system prompt is text in the request like any other, so matching a wire
// frame over the whole request cannot tell a delivered frame from a prompt
// section that merely names one; that is kata zzpw, which cost two mystifying
// end-to-end failures. The prompt cannot be excluded by role: under
// SystemPromptAsUser buildModelRequest fuses it into the opening user turn,
// where it looks like any other user message. What is true in every layout is
// that buildModelRequest (agent/session_model_call.go) puts the prompt in
// message 0 and nowhere else, and a notification is never the opening message.
// So the boundary is positional, and because it is an invariant of the assembly
// rather than a property of the request,
// TestSystemPromptOccupiesOnlyTheOpeningMessage pins it: if it ever stops
// holding, that test fails loudly instead of this helper quietly skipping a real
// delivered frame.
func requestDeliveredText(req llm.Request) string {
	if len(req.Messages) == 0 {
		return ""
	}
	return messagesText(req.Messages[1:])
}

func messagesText(messages []llm.Message) string {
	var b strings.Builder
	for _, m := range messages {
		b.WriteString(m.Text())
		b.WriteByte('\n')
		for _, p := range m.Content {
			if p.ToolCall != nil {
				b.Write(p.ToolCall.Arguments)
				b.WriteByte('\n')
			}
			if p.ToolResult != nil {
				fmt.Fprint(&b, p.ToolResult.Content)
				b.WriteByte('\n')
			}
		}
	}
	return b.String()
}

func scriptedDelegateCall(id, task string) llm.Response {
	args, _ := json.Marshal(map[string]any{"prompt": task})
	return scriptedToolCalls(llm.ToolCallData{ID: id, Name: "delegate", Arguments: args, Type: "function"})
}

// repeatedSteps supplies n copies of step so one scripted step function can
// serve every round of a multi-session run without running out of steps.
func repeatedSteps(n int, step func(llm.Request) llm.Response) []func(llm.Request) llm.Response {
	steps := make([]func(llm.Request) llm.Response, n)
	for i := range steps {
		steps[i] = step
	}
	return steps
}

type heldShellExecutor struct {
	command          string
	output           string
	exit             int
	release          chan struct{}
	waitReturned     chan struct{}
	releaseOnce      sync.Once
	waitReturnedOnce sync.Once
}

func newHeldShellExecutor(command, output string, exit int) *heldShellExecutor {
	return &heldShellExecutor{
		command:      command,
		output:       output,
		exit:         exit,
		release:      make(chan struct{}),
		waitReturned: make(chan struct{}),
	}
}

func (e *heldShellExecutor) StreamCommand(_ context.Context, command, _ string, _ map[string]string, out io.Writer) (*execenv.StreamHandle, error) {
	if command != e.command {
		return nil, fmt.Errorf("shell command = %q, want %q", command, e.command)
	}
	return &execenv.StreamHandle{
		Wait: func() (int, error) {
			<-e.release
			_, _ = io.WriteString(out, e.output)
			return e.exit, nil
		},
		Signal: e.releaseShell,
		// runShell invokes SignalName only after Wait returns, so this is a
		// completion barrier for the executor rather than a timing assumption.
		SignalName: func() string {
			e.waitReturnedOnce.Do(func() { close(e.waitReturned) })
			return ""
		},
	}, nil
}

func (e *heldShellExecutor) releaseShell() {
	e.releaseOnce.Do(func() { close(e.release) })
}

type shellExecutorEnvironment struct {
	execenv.ExecutionEnvironment
	executor execenv.StreamingExecutor
}

func (e *shellExecutorEnvironment) StreamCommand(ctx context.Context, command, workingDir string, envVars map[string]string, out io.Writer) (*execenv.StreamHandle, error) {
	return e.executor.StreamCommand(ctx, command, workingDir, envVars, out)
}

// DetachSupported forwards the wrapped environment's answer. Optional
// capabilities are type-asserted, and an embedded INTERFACE promotes only that
// interface's own methods, so without this the wrapper silently answers
// "cannot detach" for a plain local environment — and a scenario would assert
// against a message production never renders.
func (e *shellExecutorEnvironment) DetachSupported() bool {
	reporter, ok := e.ExecutionEnvironment.(execenv.DetachSupportReporter)
	return ok && reporter.DetachSupported()
}

// installShellExecutorEnvironment routes the session's shell tool at executor,
// leaving the rest of the execution environment real.
func installShellExecutorEnvironment(t *testing.T, executor execenv.StreamingExecutor) {
	t.Helper()
	oldNewSession := runNewSession
	runNewSession = func(client *llm.Client, profile *provider.Profile, env execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
		return oldNewSession(client, profile, &shellExecutorEnvironment{ExecutionEnvironment: env, executor: executor}, cfg)
	}
	t.Cleanup(func() { runNewSession = oldNewSession })
}

// releaseOnDrainStart holds a background shell's completion until the one-shot
// drain begins: a managed job that finishes while its own tool batch is still
// running makes the session yield so the completion is delivered as a
// notification turn (session_lifecycle.go post-tool seam), which would fold the
// notification into the tool-result request and race these scripted steps
// against a fast local process. waitForCompletion, when supplied, blocks until
// the job manager has finalized the shell (its terminal record is durable and
// it has left the running map), not merely until the executor reported
// completion, so the drain never starts mid-finalization.
func releaseOnDrainStart(t *testing.T, release func(), waitForCompletion func(*agent.Session)) {
	t.Helper()
	oldDrainJobTree := runDrainJobTree
	runDrainJobTree = func(sess *agent.Session, ctx context.Context) (string, error) {
		release()
		if waitForCompletion != nil {
			waitForCompletion(sess)
		}
		return oldDrainJobTree(sess, ctx)
	}
	t.Cleanup(func() {
		release()
		runDrainJobTree = oldDrainJobTree
	})
}

func installHeldRunShell(t *testing.T, executor *heldShellExecutor) {
	t.Helper()
	installShellExecutorEnvironment(t, executor)
	releaseOnDrainStart(t, executor.releaseShell, func(sess *agent.Session) {
		<-executor.waitReturned
		awaitDurableJobCompletion(t, sess)
	})
}

// awaitDurableJobCompletion waits until every managed job the session started
// has committed a terminal record AND been released by the job manager. That is
// the state the drain has to start from, and the executor's own completion event
// does not establish it: runShell calls SignalName from the wait goroutine
// BEFORE it hands the result to finalizeShellWhenDone (agent/job_shell.go), so
// waitReturned closes while the terminal record is still uncommitted and no
// owner notification exists yet.
//
// A drain that starts inside that window sees a job that is merely running. It
// parks, arms the undisposed-background-job ladder on the pass that found it,
// and on the next recheck tick announces to the model instead of delivering the
// completion — a different turn from the one these scripts answer.
//
// The terminal record alone would keep the drain from announcing — a job with
// its terminal record written is no longer a background candidate even while
// it remains in the running map — but the barrier still waits for the running
// entry to go, so the drain starts with the completion on its way to the queue
// rather than mid-finalization. ManagedJobsFinalizedForTest is that half: the
// running entry is deleted only after the durable owner notification has been
// appended.
func awaitDurableJobCompletion(t *testing.T, sess *agent.Session) {
	t.Helper()
	// TRIPWIRE: finalization is one goroutine hop and one store append past a
	// process that has already exited, so this bound only fires when the
	// terminal record is never going to be committed at all.
	testwait.UntilSeen(t, "the managed job to finish finalizing before the drain starts", func() (bool, string) {
		done, err := managedJobsTerminal(sess)
		if err != nil {
			t.Fatalf("read job activity tree: %v", err)
		}
		finalized := sess.ManagedJobsFinalizedForTest()
		return done && finalized, fmt.Sprintf("terminal=%v finalized=%v", done, finalized)
	})
}

// managedJobsTerminal reports whether the session has at least one managed job
// and every one of them is terminal.
func managedJobsTerminal(sess *agent.Session) (bool, error) {
	tree, err := sess.JobActivityTree(context.Background(), appwire.JobsListParams{})
	if err != nil {
		return false, err
	}
	seen := false
	for _, entry := range tree.Root.Entries {
		if entry.Job == nil {
			continue
		}
		seen = true
		if !entry.Job.Terminal {
			return false, nil
		}
	}
	return seen, nil
}
