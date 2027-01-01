package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	tool "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// messagingAdapter scripts a root session and the delegates under it, each
// from its own step list, so sessions running at the same time never race
// for one script. The root is recognized by its session id. A delegate is
// recognized by the first marker one of its user messages carries (its brief
// names it) and keeps that script for the rest of its life. A step may block
// on a channel the test controls: steps run outside the adapter's lock. An
// unscripted request is answered with a plain final report.
type messagingAdapter struct {
	mu       sync.Mutex
	rootID   string
	markers  []string
	scripts  map[string]*agenttest.Script[func(llm.Request) llm.Response]
	sessions map[string]string
	requests map[string][]llm.Request
	arrived  chan struct{}
}

func newMessagingAdapter(markers ...string) *messagingAdapter {
	return &messagingAdapter{
		markers:  markers,
		scripts:  make(map[string]*agenttest.Script[func(llm.Request) llm.Response]),
		sessions: make(map[string]string),
		requests: make(map[string][]llm.Request),
		arrived:  make(chan struct{}, 1),
	}
}

func (*messagingAdapter) Name() string { return "openai" }

func (*messagingAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

// script appends steps to a script: "root", or one of the markers.
func (a *messagingAdapter) script(key string, steps ...func(llm.Request) llm.Response) {
	a.mu.Lock()
	defer a.mu.Unlock()
	script := a.scripts[key]
	if script == nil {
		script = &agenttest.Script[func(llm.Request) llm.Response]{}
		a.scripts[key] = script
	}
	script.Append(steps...)
}

func (a *messagingAdapter) requestsFor(key string) []llm.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.requests[key])
}

// waitForRequests waits until key's script has answered at least n requests.
func (a *messagingAdapter) waitForRequests(t *testing.T, key string, n int) []llm.Request {
	t.Helper()
	deadline := time.After(30 * time.Second)
	for {
		if requests := a.requestsFor(key); len(requests) >= n {
			return requests
		}
		select {
		case <-a.arrived:
		case <-deadline:
			t.Fatalf("%s made %d requests, want %d", key, len(a.requestsFor(key)), n)
		}
	}
}

func (a *messagingAdapter) keyLocked(req llm.Request) string {
	if req.SessionID == a.rootID {
		return "root"
	}
	if key, ok := a.sessions[req.SessionID]; ok {
		return key
	}
	for _, msg := range req.Messages {
		if msg.Role != llm.RoleUser {
			continue
		}
		for _, marker := range a.markers {
			if strings.Contains(msg.Text(), marker) {
				a.sessions[req.SessionID] = marker
				return marker
			}
		}
	}
	return ""
}

func (a *messagingAdapter) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	a.mu.Lock()
	key := a.keyLocked(req)
	a.requests[key] = append(a.requests[key], req)
	script := a.scripts[key]
	a.mu.Unlock()
	// Wake the request pollers before the step runs: a step may block on a
	// gate the poller's assertion opens, so the signal must not wait for it.
	select {
	case a.arrived <- struct{}{}:
	default:
	}
	response := agenttest.FinalResponse("done")
	if script != nil {
		if step, ok := script.Shift(); ok {
			response = step(req)
		}
	}
	response.Provider = a.Name()
	response.Model = req.Model
	return response, nil
}

// newMessagingRoot starts a root session answered by adapter. configure, when
// set, adjusts the root's config first, for test-only hooks.
func newMessagingRoot(t *testing.T, adapter *messagingAdapter, configure func(*SessionConfig)) *Session {
	t.Helper()
	return newMessagingRootIn(t, adapter, execenv.NewLocalExecutionEnvironment(t.TempDir()), configure)
}

// newMessagingRootIn is newMessagingRoot running in env, for a test that
// stands in for the process launcher.
func newMessagingRootIn(t *testing.T, adapter *messagingAdapter, env execenv.ExecutionEnvironment, configure func(*SessionConfig)) *Session {
	t.Helper()
	client := llm.NewClient()
	client.Register(adapter)
	cfg := SessionConfig{StateDir: t.TempDir()}
	if configure != nil {
		configure(&cfg)
	}
	cfg.testOnly = sharingHostProbe(cfg.testOnly)
	sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), env, cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	adapter.mu.Lock()
	adapter.rootID = sess.ID()
	adapter.mu.Unlock()
	return sess
}

// delegateToolResponse is a model turn that starts one delegate with prompt.
func delegateToolResponse(id, prompt string) llm.Response {
	return delegateToolCall(id, map[string]any{"prompt": prompt})
}

// delegateToolResponseWithResultSchema starts one delegate whose final
// report must match resultSchema.
func delegateToolResponseWithResultSchema(id, prompt string, resultSchema map[string]any) llm.Response {
	return delegateToolCall(id, map[string]any{"prompt": prompt, "result_schema": resultSchema})
}

func delegateToolCall(id string, arguments map[string]any) llm.Response {
	args, _ := json.Marshal(arguments)
	return agenttest.ToolCallResponse(llm.ToolCallData{ID: id, Name: "delegate", Arguments: args, Type: "function"})
}

// rootPendingAttention lists root's unresolved attention in transcript order,
// read from its transcript the way restore reads it, or nil when the read
// fails.
func rootPendingAttention(root *Session) []string {
	fold, err := attentionfold.Read(transcriptPath(root.stateDir, root.ID()), root.ID())
	if err != nil {
		return nil
	}
	return fold.PendingIDs()
}

// rootAttentionFold is root's attention fold, read from its transcript.
func rootAttentionFold(t *testing.T, root *Session) attentionfold.Fold {
	t.Helper()
	fold, err := attentionfold.Read(transcriptPath(root.stateDir, root.ID()), root.ID())
	if err != nil {
		t.Fatalf("fold root attention: %v", err)
	}
	return fold
}

// updateResponse is a delegate's model turn that sends message to its parent
// as an update: communicate(next="send_and_continue").
func updateResponse(id, message string) llm.Response {
	return agenttest.ToolCallResponse(communicateCallArgs(id, map[string]any{"content": message, "next": "send_and_continue"}))
}

// delegateSendResponse is a model turn that sends message to delegateID and
// waits up to maxWaitMS for the generation it starts.
func delegateSendResponse(id, delegateID, message string, maxWaitMS int) llm.Response {
	args, _ := json.Marshal(map[string]any{"to": delegateID, "content": message, "max_wait_ms": maxWaitMS})
	return agenttest.ToolCallResponse(llm.ToolCallData{ID: id, Name: "delegate_send", Arguments: args, Type: "function"})
}

// jobListResponse is a model turn that calls job_list: a tool round that
// changes nothing, so the request after it is the turn's next model boundary.
func jobListResponse(id string) llm.Response {
	return agenttest.ToolCallResponse(llm.ToolCallData{ID: id, Name: "job_list", Arguments: json.RawMessage(`{}`), Type: "function"})
}

// requireSoleChildIdle waits until every other goroutine in the test's
// synctest bubble is blocked, then asserts root has exactly one child session
// and it is idle, and returns it.
func requireSoleChildIdle(t *testing.T, root *Session) *Session {
	t.Helper()
	synctest.Wait()
	children := root.subagents.sessions()
	if len(children) != 1 {
		t.Fatalf("root has %d child sessions once quiet, want 1", len(children))
	}
	if state := children[0].State(); state != SessionIdle {
		t.Fatalf("the quiet child is %v, want idle", state)
	}
	return children[0]
}

// awaitSignal waits for ch to close. Scripted steps call it on provider
// goroutines, so a hang is reported with Errorf, never Fatalf; waitForTestSignal
// is the Fatalf form for the test goroutine.
func awaitSignal(t *testing.T, ch <-chan struct{}, what string) {
	select {
	case <-ch:
	case <-time.After(testwait.BudgetOrCeiling(t)):
		t.Errorf("timed out waiting for %s", what)
	}
}

// waitForRootAttention waits until root holds at least n unresolved
// attention items and returns them in transcript order.
func waitForRootAttention(t *testing.T, root *Session, n int) []string {
	t.Helper()
	var pending []string
	testwait.Until(t, fmt.Sprintf("root to hold %d unresolved attention items", n), func() bool {
		pending = rootPendingAttention(root)
		return len(pending) >= n
	})
	return pending
}

// settleSendDelivery acknowledges the result a send's inline wait returned,
// as the tool round that records the send's reply does, so the result is not
// left admitted for the root's Close to wait out. A send that returned no
// result has nothing to acknowledge.
func settleSendDelivery(t *testing.T, root *Session, outcome delegateSendOutcome) {
	t.Helper()
	if outcome.commit == nil {
		return
	}
	completed, err := completeDelegateDeliveryCommits(append(slices.Clone(outcome.earlierCommits), outcome.commit))
	if err != nil {
		t.Fatalf("acknowledge the send's result: %v", err)
	}
	for _, plans := range completed {
		if err := root.executeDelegateMutationPlans(plans); err != nil {
			t.Fatalf("execute the send's acknowledgement: %v", err)
		}
	}
}

var deferredHeadDelegateID = regexp.MustCompile(`dlg_[A-Za-z0-9_-]+`)

func deferredHeadToolResults(messages []llm.Message) string {
	var b strings.Builder
	for _, m := range messages {
		for _, p := range m.Content {
			if p.ToolResult != nil {
				fmt.Fprintln(&b, p.ToolResult.Content)
			}
		}
	}
	return b.String()
}

func lastToolResultText(messages []llm.Message) string {
	for _, message := range slices.Backward(messages) {
		for _, p := range message.Content {
			if p.ToolResult != nil {
				return fmt.Sprint(p.ToolResult.Content)
			}
		}
	}
	return ""
}

// executeDelegateTool runs one tool call as a session's tool round does, with
// the call's id added to ctx. It never fails the test itself, so a test may
// call it off its own goroutine.
func executeDelegateTool(ctx context.Context, s *Session, id, name string, args map[string]any) tool.ExecResult {
	// The arguments are plain maps of strings and numbers, which always
	// marshal.
	raw, _ := json.Marshal(args)
	ctx = context.WithValue(ctx, ctxToolCallID, id)
	return s.reg.ExecuteCall(ctx, s.currentEnv(), llm.ToolCallData{ID: id, Name: name, Arguments: raw})
}
