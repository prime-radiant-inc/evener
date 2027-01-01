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

// newRealDelegateRoot starts a root session against a real state directory and
// workspace, with its provider answering every request with a final response.
func newRealDelegateRoot(t *testing.T, clock *agenttest.FakeClock, configure func(*SessionConfig)) *Session {
	t.Helper()
	client := llm.NewClient()
	client.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	}})
	workspace := realTempDirForTest(t)
	cfg := SessionConfig{
		StateDir:         realTempDirForTest(t),
		MaxSubagentDepth: 2,
		ForceRealIO:      true,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			sandboxProber:       bwrapCapableProber(workspace),
		},
	}
	if clock != nil {
		cfg.clock = clock
	}
	if configure != nil {
		configure(&cfg)
	}
	s, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(workspace), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(s.Close)
	return s
}

// createRealDelegate starts the first delegate through the root's tool and
// returns its create receipt.
func createRealDelegate(t *testing.T, s *Session, prompt, name string) delegateCreateResult {
	t.Helper()
	create := executeDelegateTool(context.Background(), s, "call_create", "delegate", map[string]any{"prompt": prompt, "name": name})
	var receipt delegateCreateResult
	if err := json.Unmarshal([]byte(create.Output), &receipt); err != nil || receipt.DelegateID == "" {
		t.Fatalf("delegate receipt %q names no delegate: %v", create.Output, err)
	}
	return receipt
}

// finalizingDelegate is a stable delegate whose first generation is held
// part-way through its finalize tail: its result is being handed to its
// parent and the controller has not yet released the delegate for a start.
// release lets it finish.
type finalizingDelegate struct {
	s          *Session
	delegateID string
	child      *subagent
	release    func()
}

// holdDelegateFinalizing starts a delegate and holds its first generation in
// that window: the parent's delivery hook runs while the tail announces the
// generation, before it releases the finalization, so holding it there pins
// the window with no timing.
func holdDelegateFinalizing(t *testing.T) finalizingDelegate {
	t.Helper()
	return holdDelegateTail(t, holdAtResultDelivery)
}

// tailHoldPoint is where holdDelegateTail pins a delegate's finalize tail.
type tailHoldPoint int

const (
	// holdAtResultDelivery pins the tail while it hands the result to the
	// parent.
	holdAtResultDelivery tailHoldPoint = iota
	// holdBeforeAnnouncement pins the tail after the child stopped
	// finalizing locally, before it announces anything.
	holdBeforeAnnouncement
)

// holdDelegateTail starts a delegate and holds its first generation's
// finalize tail at the given point, with no timing.
func holdDelegateTail(t *testing.T, at tailHoldPoint) finalizingDelegate {
	t.Helper()
	held, hold := make(chan struct{}), make(chan struct{})
	var holdOnce, releaseOnce sync.Once
	var childMu sync.Mutex
	var child *subagent
	pin := func() {
		holdOnce.Do(func() {
			close(held)
			<-hold
		})
	}
	s := newRealDelegateRoot(t, nil, func(cfg *SessionConfig) {
		cfg.testOnly.subagentAfterFinalStatePublish = func(a *subagent) {
			childMu.Lock()
			child = a
			childMu.Unlock()
		}
		switch at {
		case holdAtResultDelivery:
			cfg.testOnly.delegateDeliveryClassified = func(*Session, bool) { pin() }
		case holdBeforeAnnouncement:
			cfg.testOnly.subagentBeforeGenerationAnnounced = func(*subagent) { pin() }
		}
	})
	release := func() { releaseOnce.Do(func() { close(hold) }) }
	// Cleanups run last-registered first: the held finalize path is let go
	// before the session closes.
	t.Cleanup(release)
	receipt := createRealDelegate(t, s, "Find the race.", "settle-race")
	select {
	case <-held:
	case <-time.After(30 * time.Second):
		t.Fatal("the delegate never reached its finalize path")
	}
	childMu.Lock()
	defer childMu.Unlock()
	return finalizingDelegate{s: s, delegateID: receipt.DelegateID, child: child, release: release}
}

// holdDelegateReleasedByTheController holds a delegate finalizing, with its
// child published, and reports the tail done to the controller: the
// controller admits a start while the child's own finalize tail is still
// held. The caller defers release.
func holdDelegateReleasedByTheController(t *testing.T) finalizingDelegate {
	t.Helper()
	held := holdDelegateFinalizing(t)
	ready := false
	defer func() {
		if !ready {
			held.release()
		}
	}()
	if held.child == nil {
		t.Fatal("the held delegate's child was never published")
	}
	lease := delegateLease{delegateID: held.delegateID, generation: delegateAggregateSnapshot(t, held.s.delegateController, held.delegateID).Generation}
	reportFinalizeTailDone(t, held.s.delegateController, lease, held.child.sess)
	ready = true
	return held
}
