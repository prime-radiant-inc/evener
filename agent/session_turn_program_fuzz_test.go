//go:build evenerfuzz

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/naming"
	"primeradiant.com/evener/agent/internal/sessionlog"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

// This program drives two adjacent session boundaries that ordinary tool and
// stream fuzzers intentionally do not own:
//
//   - a complete turn through non-streaming completion, continuation recovery,
//     same-provider model fallback, and terminal model errors; and
//   - the human-only sandbox escalation waiter lifecycle, including approval,
//     denial, cancellation, close, and stable pending-card ordering.
//
// Every model call is answered by tfpAdapter and every execution-environment
// operation is handled by agenttest.DenyEnv. The only filesystem writes are
// transcript and state files below t.TempDir.

// -----------------------------------------------------------------------------
// Turn completion, continuation recovery, and model fallbacks.

type tfpScenario uint8

const (
	tfpDirect tfpScenario = iota
	tfpModelFallback
	tfpFallbackExhausted
	tfpContinuationRecovery
	tfpContinuationThenModelFallback
	tfpRetryableFailure
	tfpContextLengthFailure
	tfpContentFilterRecovery
)

type tfpProgram struct {
	scenario           tfpScenario
	systemPromptAsUser bool
	effort             string
	text               string
	seed               uint64
}

type tfpReader struct {
	data []byte
	pos  int
}

func (r *tfpReader) next() byte {
	if r.pos >= len(r.data) {
		return 0
	}
	b := r.data[r.pos]
	r.pos++
	return b
}

func (r *tfpReader) intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(r.next()) % n
}

func (r *tfpReader) bool() bool { return r.next()&1 != 0 }

func decodeTFPProgram(data []byte) tfpProgram {
	r := &tfpReader{data: data}
	p := tfpProgram{
		scenario:           tfpScenario(r.intn(int(tfpContentFilterRecovery) + 1)),
		systemPromptAsUser: r.bool(),
		effort:             []string{"", "low", "high", "xhigh"}[r.intn(4)],
		text:               []string{"done", "completed", "reviewed", "finished"}[r.intn(4)],
	}
	for shift := uint(0); shift < 64; shift += 8 {
		p.seed |= uint64(r.next()) << shift
	}
	// A responses-delta request requires a system message, so keep that branch
	// eligible while separately exercising SystemPromptAsUser in the other paths.
	if p.usesContinuation() {
		p.systemPromptAsUser = false
	}
	return p
}

func (p tfpProgram) usesContinuation() bool {
	return p.scenario == tfpContinuationRecovery || p.scenario == tfpContinuationThenModelFallback
}

func (p tfpProgram) expectsSuccess() bool {
	switch p.scenario {
	case tfpDirect, tfpModelFallback, tfpContinuationRecovery, tfpContinuationThenModelFallback, tfpContentFilterRecovery:
		return true
	default:
		return false
	}
}

// tfpAdapter implements the provider boundary with a bounded local state
// machine. It deliberately advertises streaming as unsupported, exercising the
// Session's stream-to-complete fallback without any transport or network.
type tfpAdapter struct {
	program tfpProgram

	mu       sync.Mutex
	requests []llm.Request
}

func (a *tfpAdapter) Name() string { return "openai" }

func (a *tfpAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func (a *tfpAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	a.mu.Lock()
	a.requests = append(a.requests, req)
	call := len(a.requests)
	a.mu.Unlock()

	resp, err := a.outcome(req, call)
	if err != nil {
		return llm.Response{}, err
	}
	resp.Provider = "openai"
	if resp.Model == "" {
		resp.Model = req.Model
	}
	resp.ID = fmt.Sprintf("resp_tfp_%d", call)
	resp.Raw = map[string]any{
		"endpoint_url": "https://offline.invalid/v1/responses",
		"id_hash":      fmt.Sprintf("tfp-id-hash-%d", call),
	}
	return resp, nil
}

func (a *tfpAdapter) PlanResponsesContinuation(llm.Request) (llm.ResponsesContinuationPlan, error) {
	return llm.ResponsesContinuationPlan{
		EndpointFamily:             llm.ResponsesEndpointFamilyOpenAIPublic,
		RequestFingerprint:         "tfp-request-fingerprint",
		StorageScopeFingerprint:    "tfp-storage-scope",
		StoragePolicyLabel:         llm.ResponsesStoragePolicyPublicOpenAIStore,
		ContinuationStorageAllowed: true,
	}, nil
}

func (a *tfpAdapter) Requests() []llm.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]llm.Request(nil), a.requests...)
}

func (a *tfpAdapter) outcome(req llm.Request, call int) (llm.Response, error) {
	final := func() llm.Response { return agenttest.FinalResponse(a.program.text) }
	switch a.program.scenario {
	case tfpDirect:
		return final(), nil
	case tfpModelFallback:
		if req.Model == "primary" {
			return llm.Response{}, tfpPermanentError("primary rejected the request")
		}
		return final(), nil
	case tfpFallbackExhausted:
		return llm.Response{}, tfpPermanentError("all models rejected the request")
	case tfpContinuationRecovery:
		if req.HistoryMode == llm.HistoryModeResponsesDelta {
			return llm.Response{}, tfpContinuationError()
		}
		return final(), nil
	case tfpContinuationThenModelFallback:
		if req.HistoryMode == llm.HistoryModeResponsesDelta {
			return llm.Response{}, tfpContinuationError()
		}
		if req.Model == "primary" {
			return llm.Response{}, tfpPermanentError("full-history primary rejected the request")
		}
		return final(), nil
	case tfpRetryableFailure:
		return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 503, "offline transient failure", nil, nil)
	case tfpContextLengthFailure:
		return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 413, "offline context length exceeded", nil, nil)
	case tfpContentFilterRecovery:
		if call == 1 {
			return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 400, "offline content filter", nil, nil)
		}
		return final(), nil
	default:
		return final(), nil
	}
}

func tfpPermanentError(message string) error {
	return llm.ErrorFromHTTPStatus("openai", 403, message, nil, nil)
}

func tfpContinuationError() error {
	return llm.ErrorFromHTTPStatus("openai", 404, "previous response not found", map[string]any{
		"error": map[string]any{
			"code":    "previous_response_not_found",
			"message": "previous response not found",
		},
	}, nil)
}

func tfpNewSession(t *testing.T, program tfpProgram, adapter *tfpAdapter) *Session {
	t.Helper()
	stateDir := t.TempDir()
	workspace := t.TempDir()
	client := llm.NewClient()
	client.Register(adapter)
	policy := llm.RetryPolicy{MaxRetries: 0}
	cfg := SessionConfig{
		StateDir:           stateDir,
		MaxSubagentDepth:   1,
		ModelFallbacks:     []string{"fallback-a", "fallback-b"},
		LLMRetryPolicy:     &policy,
		ReasoningEffort:    program.effort,
		SystemPromptAsUser: program.systemPromptAsUser,
		clock:              agenttest.NewFakeClock(),
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
		},
	}
	if program.usesContinuation() {
		cfg.OpenAIResponsesContinuation = "auto"
		cfg.testOnly.responsesContinuationSupportRegistry = map[llm.ResponsesEndpointFamily]llm.ResponsesContinuationSupport{
			llm.ResponsesEndpointFamilyOpenAIPublic: {
				EndpointFamily:       llm.ResponsesEndpointFamilyOpenAIPublic,
				StorageShapeProven:   true,
				ProductionPathProven: true,
				Enabled:              true,
				MaxAnchorAgeSeconds:  3600,
			},
		}
	}
	sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("primary")), &agenttest.DenyEnv{WorkDir: workspace, Seed: program.seed}, cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	tfpDrainSessionEvents(sess)
	if program.usesContinuation() {
		tfpSeedContinuationHistory(sess)
	}
	return sess
}

func tfpDrainSessionEvents(sess *Session) {
	go func() {
		for range sess.Events() {
		}
	}()
}

func tfpSeedContinuationHistory(sess *Session) {
	stamp := sess.sclock().Now()
	anchor := schema.Turn{
		Kind:                            schema.TurnAssistant,
		Message:                         llm.Assistant("prior assistant"),
		Timestamp:                       stamp,
		ResponseID:                      "resp_tfp_anchor",
		ResponseIDHash:                  "tfp-anchor-hash",
		ResponseEndpoint:                "https://offline.invalid/v1/responses",
		ResponseStorageScopeFingerprint: "tfp-storage-scope",
		ResponseRequestFingerprint:      "tfp-request-fingerprint",
		ResponseContextMarker:           "cont-ctx-v2",
	}
	sess.mu.Lock()
	sess.history = []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("tfp prior user input"), Timestamp: stamp},
		anchor,
	}
	sess.mu.Unlock()
}

// FuzzTurnFallbackLifecycleProgram covers a full accepted user turn across the
// response-continuation recovery and fallback paths. Requests remain
// provider/model complete, and each scenario reaches the documented terminal
// state without a live provider or subprocess.
func FuzzTurnFallbackLifecycleProgram(f *testing.F) {
	for _, seed := range [][]byte{
		{byte(tfpDirect), 0, 0, 0, 1},
		{byte(tfpModelFallback), 1, 1, 1, 2},
		{byte(tfpFallbackExhausted), 0, 2, 2, 3},
		{byte(tfpContinuationRecovery), 0, 3, 3, 4},
		{byte(tfpContinuationThenModelFallback), 0, 0, 1, 5},
		{byte(tfpRetryableFailure), 1, 1, 2, 6},
		{byte(tfpContextLengthFailure), 0, 2, 3, 7},
		{byte(tfpContentFilterRecovery), 1, 3, 0, 8},
		{},
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		program := decodeTFPProgram(data)
		adapter := &tfpAdapter{program: program}
		sess := tfpNewSession(t, program, adapter)

		out, err := sess.ProcessInput(context.Background(), "tfp current user input", nil)
		requests := adapter.Requests()
		if len(requests) == 0 {
			t.Fatal("turn made no scripted provider completion request")
		}
		for i, req := range requests {
			if req.Provider != "openai" || strings.TrimSpace(req.Model) == "" {
				t.Fatalf("request %d lost provider/model identity: %+v", i, req)
			}
			if len(req.Messages) == 0 {
				t.Fatalf("request %d has no messages", i)
			}
		}

		if program.expectsSuccess() {
			if err != nil {
				t.Fatalf("successful scenario %d returned error: %v", program.scenario, err)
			}
			if !strings.Contains(out, program.text) {
				t.Fatalf("successful scenario %d output %q does not contain %q", program.scenario, out, program.text)
			}
			if got := sess.State(); got != SessionIdle {
				t.Fatalf("successful scenario %d ended in state %q, want idle", program.scenario, got)
			}
		} else {
			if err == nil {
				t.Fatalf("failure scenario %d returned nil error", program.scenario)
			}
			if got := sess.State(); got != SessionIdle {
				t.Fatalf("failure scenario %d ended in state %q, want %q (err=%v)", program.scenario, got, SessionIdle, err)
			}
		}

		tfpAssertScenarioRequests(t, program, requests)
	})
}

func tfpAssertScenarioRequests(t *testing.T, program tfpProgram, requests []llm.Request) {
	t.Helper()
	switch program.scenario {
	case tfpModelFallback:
		if len(requests) < 2 || requests[0].Model != "primary" || requests[len(requests)-1].Model == "primary" {
			t.Fatalf("model fallback requests do not leave primary: %+v", requests)
		}
	case tfpFallbackExhausted:
		if len(requests) < 3 || requests[0].Model != "primary" {
			t.Fatalf("exhausted fallback chain did not attempt primary and both fallbacks: %+v", requests)
		}
	case tfpContinuationRecovery, tfpContinuationThenModelFallback:
		if len(requests) < 2 {
			t.Fatalf("continuation scenario made %d requests, want delta plus full-history recovery", len(requests))
		}
		if requests[0].HistoryMode != llm.HistoryModeResponsesDelta || requests[0].PreviousResponseID == "" {
			t.Fatalf("first continuation request is not a delta request: %+v", requests[0])
		}
		if requests[1].HistoryMode != llm.HistoryModeFullHistoryFallback || requests[1].PreviousResponseID != "" || requests[1].Continuation != nil {
			t.Fatalf("continuation recovery request is malformed: %+v", requests[1])
		}
		if program.scenario == tfpContinuationThenModelFallback {
			if len(requests) < 3 || requests[len(requests)-1].Model == "primary" || requests[len(requests)-1].HistoryMode != llm.HistoryModeFullHistory {
				t.Fatalf("continuation fallback request did not use full history on fallback model: %+v", requests)
			}
		}
	case tfpContentFilterRecovery:
		if len(requests) < 2 {
			t.Fatalf("content-filter recovery made %d requests, want retry", len(requests))
		}
	}
}

// -----------------------------------------------------------------------------
// Sandbox escalation lifecycle.

type sefProgram struct {
	callName          string
	reason            sandbox.DenialReason
	nonSandbox        bool
	nonInteractive    bool
	subagent          bool
	noSubscriberProbe bool
	subscribers       int
	count             int
	action            int // approve, deny, cancel, close
	closeBefore       bool
}

type sefReader struct {
	data []byte
	pos  int
}

func (r *sefReader) next() byte {
	if r.pos >= len(r.data) {
		return 0
	}
	b := r.data[r.pos]
	r.pos++
	return b
}

func (r *sefReader) intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(r.next()) % n
}

func (r *sefReader) bool() bool { return r.next()&1 != 0 }

var sefCallNames = []string{"read_file", "write_file", "edit_file", "apply_patch", "shell", "glob"}

var sefReasons = []sandbox.DenialReason{
	sandbox.DenialOutsideReadRoots,
	sandbox.DenialOutsideWriteRoots,
	sandbox.DenialWritesDisabled,
	sandbox.DenialGitProtected,
	sandbox.DenialSymlink,
	sandbox.DenialMasked,
	sandbox.DenialUnspecified,
}

func decodeSEFProgram(data []byte) sefProgram {
	r := &sefReader{data: data}
	return sefProgram{
		callName:          sefCallNames[r.intn(len(sefCallNames))],
		reason:            sefReasons[r.intn(len(sefReasons))],
		nonSandbox:        r.bool(),
		nonInteractive:    r.bool(),
		subagent:          r.bool(),
		noSubscriberProbe: r.bool(),
		subscribers:       r.intn(2),
		count:             r.intn(3) + 1,
		action:            r.intn(4),
		closeBefore:       r.bool(),
	}
}

func (p sefProgram) mayEscalate() bool {
	return !p.nonSandbox && !p.nonInteractive && !p.subagent && !p.noSubscriberProbe && p.subscribers > 0 && escalatableTools[p.callName] && p.reason.Curable()
}

func sefNewSession(t *testing.T) *Session {
	t.Helper()
	client := llm.NewClient()
	client.Register(&tfpAdapter{program: tfpProgram{scenario: tfpDirect, text: "unused"}})
	sess, err := NewSession(client, NewOpenAIProfile("primary"), &agenttest.DenyEnv{WorkDir: t.TempDir()}, SessionConfig{
		MaxSubagentDepth: 1,
		clock:            agenttest.NewFakeClock(),
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	for {
		select {
		case <-sess.Events():
		default:
			return sess
		}
	}
}

type sefRun struct {
	path string
	res  tool.ExecResult
	done chan tool.ExecResult
}

// FuzzSandboxEscalationLifecycleProgram drives the human-only escalation
// waiter without a shell, sandbox wrapper, or live UI. The event channel is the
// deterministic rendezvous: it proves registration happened before a resolver,
// cancellation, or Close is allowed to act on the waiter.
func FuzzSandboxEscalationLifecycleProgram(f *testing.F) {
	for _, seed := range [][]byte{
		{0, 0, 0, 0, 0, 0, 1, 0, 0, 0}, // approved read-file containment denial
		{1, 1, 0, 0, 0, 0, 1, 1, 1, 0}, // denied write-file containment denial
		{2, 2, 0, 0, 0, 0, 1, 2, 2, 0}, // cancelled edit-file containment denial
		{0, 1, 0, 0, 0, 0, 1, 2, 3, 0}, // close with multiple waiters
		{3, 0, 0, 0, 0, 0, 1, 0, 0, 0}, // non-allowlisted tool stays final
		{0, 3, 0, 0, 0, 0, 1, 0, 0, 0}, // uncurable denial stays final
		{0, 0, 1, 0, 0, 0, 1, 0, 0, 0}, // non-sandbox error stays final
		{0, 0, 0, 1, 0, 0, 1, 0, 0, 0}, // non-interactive stays final
		{0, 0, 0, 0, 0, 1, 1, 0, 0, 0}, // nil subscriber probe stays final
		{0, 0, 0, 0, 0, 0, 1, 0, 0, 1}, // close before waiter registration
		{},
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		program := decodeSEFProgram(data)
		sess := sefNewSession(t)
		sess.cfg.NonInteractive = program.nonInteractive
		sess.restoredMetaIsSubagent = program.subagent
		if !program.noSubscriberProbe {
			sess.SetSubscriberCountFunc(func() int { return program.subscribers })
		}
		if program.closeBefore {
			res := sefDeniedResult(program, "/tfp/closed")
			sess.Close()
			got := sess.escalateOnSandboxDenial(context.Background(), program.callName, res, func(context.Context) tool.ExecResult {
				t.Fatal("closed session unexpectedly reran an escalation")
				return tool.ExecResult{}
			})
			if !errors.Is(got.Err, res.Err) || !got.IsError || sess.hasPendingEscalations() {
				t.Fatalf("closed session changed escalation result: %+v", got)
			}
			return
		}

		if !program.mayEscalate() {
			res := sefDeniedResult(program, "/tfp/final")
			rerun := false
			got := sess.escalateOnSandboxDenial(context.Background(), program.callName, res, func(context.Context) tool.ExecResult {
				rerun = true
				return tool.ExecResult{}
			})
			if rerun {
				t.Fatalf("non-escalating program unexpectedly reran %q", program.callName)
			}
			if !errors.Is(got.Err, res.Err) || !got.IsError {
				t.Fatalf("non-escalating result changed: got=%+v want error=%v", got, res.Err)
			}
			if sess.hasPendingEscalations() || len(sess.PendingEscalations()) != 0 {
				t.Fatal("non-escalating result registered a pending escalation")
			}
			return
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		runs := make([]sefRun, 0, program.count)
		requested := make([]events.SandboxEscalationRequestedData, 0, program.count)
		for i := 0; i < program.count; i++ {
			path := fmt.Sprintf("/tfp/outside/%d", i)
			run := sefRun{path: path, res: sefDeniedResult(program, path), done: make(chan tool.ExecResult, 1)}
			go func(run sefRun) {
				run.done <- sess.escalateOnSandboxDenial(ctx, program.callName, run.res, func(rerunCtx context.Context) tool.ExecResult {
					grant, ok := invocationGrant(rerunCtx)
					if !ok {
						return tool.ExecResult{ToolName: program.callName, IsError: true, Err: errors.New("missing invocation grant")}
					}
					return tool.ExecResult{ToolName: program.callName, Output: grant.path, FullOutput: grant.path}
				})
			}(run)
			runs = append(runs, run)
			requested = append(requested, sefAwaitRequestedEvent(t, sess))
		}

		pending := sess.PendingEscalations()
		if len(pending) != len(runs) {
			t.Fatalf("pending snapshot has %d entries, want %d", len(pending), len(runs))
		}
		for i := range pending {
			if pending[i].EscalationID != requested[i].EscalationID || pending[i].DeniedPath != runs[i].path {
				t.Fatalf("pending snapshot is not stable raise order at %d: got=%+v want id=%q path=%q", i, pending[i], requested[i].EscalationID, runs[i].path)
			}
		}

		switch program.action {
		case 0: // approve, deliberately resolve reverse order
			for i := len(requested) - 1; i >= 0; i-- {
				if err := sess.ResolveSandboxEscalation(requested[i].EscalationID, true); err != nil {
					t.Fatalf("approve %q: %v", requested[i].EscalationID, err)
				}
			}
		case 1: // deny
			for _, req := range requested {
				if err := sess.ResolveSandboxEscalation(req.EscalationID, false); err != nil {
					t.Fatalf("deny %q: %v", req.EscalationID, err)
				}
			}
		case 2: // turn interruption
			cancel()
		case 3: // session teardown
			sess.Close()
		}

		for _, run := range runs {
			got := <-run.done
			if program.action == 0 {
				if got.IsError || got.FullOutput != run.path {
					t.Fatalf("approved escalation result = %+v, want invocation grant %q", got, run.path)
				}
			} else if !errors.Is(got.Err, run.res.Err) || !got.IsError {
				t.Fatalf("non-approved escalation changed typed denial: got=%+v want=%v", got, run.res.Err)
			}
		}
		if sess.hasPendingEscalations() || len(sess.PendingEscalations()) != 0 {
			t.Fatal("resolved, cancelled, or closed escalations remained pending")
		}
		if err := sess.ResolveSandboxEscalation(requested[0].EscalationID, true); err == nil {
			t.Fatal("resolving an already-settled escalation unexpectedly succeeded")
		}
	})
}

func sefDeniedResult(program sefProgram, path string) tool.ExecResult {
	var err error
	if program.nonSandbox {
		err = errors.New("offline non-sandbox failure")
	} else {
		err = &sandbox.DeniedError{
			Mode:        sandbox.ModeReadOnly,
			Tool:        program.callName,
			Path:        path,
			Reason:      "offline sandbox denial",
			ReasonKind:  program.reason,
			GrantTarget: path,
		}
	}
	return tool.ExecResult{
		ToolName:   program.callName,
		CallID:     "tfp_call",
		Output:     err.Error(),
		FullOutput: err.Error(),
		IsError:    true,
		Err:        err,
	}
}

func sefAwaitRequestedEvent(t *testing.T, sess *Session) events.SandboxEscalationRequestedData {
	t.Helper()
	for event := range sess.Events() {
		if event.Kind != events.EventSandboxEscalationRequested {
			continue
		}
		data, ok := event.Data.(events.SandboxEscalationRequestedData)
		if !ok {
			t.Fatalf("escalation event data type = %T", event.Data)
		}
		if data.EscalationID == "" || data.DeniedPath == "" {
			t.Fatalf("escalation event omitted id/path: %+v", data)
		}
		return data
	}
	t.Fatal("session event stream closed before escalation request")
	return events.SandboxEscalationRequestedData{}
}

// -----------------------------------------------------------------------------
// Loop-detection completion decisions.

// FuzzSessionLoopRecoveryProgram keeps the loop-warning portion of the turn
// boundary deterministic and independent of providers. It verifies repeated
// signature detection, short-window rejection, and that every escalation tier
// produces a recovery message.
func FuzzSessionLoopRecoveryProgram(f *testing.F) {
	for _, seed := range [][]byte{{0, 0, 0, 0}, {1, 1, 1, 1}, {2, 2, 2, 2}, {3, 0, 3, 3}, {3, 3, 3, 3}, {4, 0, 4, 4}, {4, 4, 4, 4}, {255, 255, 255, 255}, {}} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		r := &tfpReader{data: data}
		efforts := []string{"", "low", "medium", "high", "xhigh", "max"}
		// The corpus reserves its first stepped byte for the effort selector;
		// consume it so later fields keep their original byte positions.
		_ = efforts[r.intn(len(efforts))]
		count := r.intn(5) + 1
		message := turn.StuckEscalation(count)
		if strings.TrimSpace(message) == "" {
			t.Fatal("stuck escalation returned an empty recovery message")
		}

		detectLoop := func(names []string, window int) bool {
			calls := make([]llm.ToolCallData, len(names))
			for i, name := range names {
				calls[i].Name = name
			}
			var loops turn.ToolLoops
			return loops.Observe(calls, nil, true, window).Detected
		}
		patLen := r.intn(3) + 1
		repeats := r.intn(4) + 1
		pattern := make([]string, patLen)
		for i := range pattern {
			pattern[i] = fmt.Sprintf("tool-%d", r.intn(4))
		}
		signatures := make([]string, 0, patLen*repeats)
		for i := 0; i < patLen*repeats; i++ {
			signatures = append(signatures, pattern[i%patLen])
		}
		if !detectLoop(signatures, len(signatures)) {
			t.Fatalf("repeating signature pattern %v was not detected", signatures)
		}
		if detectLoop(signatures[:len(signatures)-1], len(signatures)) {
			t.Fatalf("short signature window unexpectedly detected a loop: %v", signatures)
		}
		first := detectLoop(signatures, len(signatures))
		second := detectLoop(signatures, len(signatures))
		if first != second {
			t.Fatalf("loop detection was not deterministic for %v", signatures)
		}
		if detectLoop([]string{"read", "write", "read", "shell"}, 4) {
			t.Fatal("non-repeating signatures unexpectedly detected as a loop")
		}
	})
}

// FuzzResumeTurnQueueProgram drives a persisted session through the first
// user-turn boundary that follows restore. The fixture deliberately puts the
// provider at the only model boundary: prompt hooks and regular turns are
// answered by one scripted adapter, while the real Session owns persistence,
// hook deferral/delivery, history ordering, event emission, cancellation, and
// queued-input recovery. It never uses a network, shell, Git, MCP server, or
// ambient configuration.
//
// The program has three semantic paths:
//   - an ordinary first user turn, followed by a MaxTurns acceptance/rejection;
//   - a canceled turn whose queued input is deliberately continued under root;
//   - a canceled turn whose queued input must be put back before recovery.
//
// Across all paths, a deferred resume hook must run exactly once on the first
// accepted user input, inject its model context before that input, surface its
// user message as a diagnostic event, and never resurrect the interrupted
// input as a model-visible user turn.
func FuzzResumeTurnQueueProgram(f *testing.F) {
	for _, seed := range [][]byte{
		{0, 0, 0, 0}, // direct first turn, unlimited
		{0, 1, 1, 2}, // direct first turn, MaxTurns rejection, image
		{1, 0, 1, 3}, // canceled turn drains queued input under root
		{2, 2, 0, 4}, // canceled turn requeues input before recovery
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		program := rttDecodeProgram(data)
		sess, adapter := rttRestoredSession(t, program)
		defer sess.Close()

		// Restore itself only records the pending resume hook; it must not make a
		// provider request or mutate history before an accepted user input exists.
		if got := len(adapter.Requests()); got != 0 {
			t.Fatalf("restore invoked scripted provider %d times before a user turn", got)
		}
		if got := rttHistoryText(sess); strings.Contains(got, rttHookContext) {
			t.Fatalf("restore injected resume context before user input: %q", got)
		}
		drainPendingEvents(sess)

		// A pre-existing steering entry proves that the hook context is persisted
		// directly before the user turn while ordinary steering still drains through
		// the normal first-turn path.
		sess.Steer(rttManualSteering)

		switch program.mode {
		case rttDirect:
			rttRunDirect(t, sess, adapter, program)
		case rttDrainInterrupted:
			rttRunInterruptedDrain(t, sess, adapter, program)
		case rttRequeueInterrupted:
			rttRunInterruptedRequeue(t, sess, adapter, program)
		default:
			t.Fatalf("unknown program mode %d", program.mode)
		}

		rttAssertResumeHookLifecycle(t, sess, adapter)
	})
}

type rttMode int

const (
	rttDirect rttMode = iota
	rttDrainInterrupted
	rttRequeueInterrupted
)

const (
	rttHookPrompt     = "RTH_HOOK"
	rttHookContext    = "RTH_HOOK_CONTEXT"
	rttHookUser       = "RTH_HOOK_USER"
	rttManualSteering = "RTH_MANUAL_STEERING"
	rttPriorUser      = "RTH_PRIOR_USER"
	rttPriorAssistant = "RTH_PRIOR_ASSISTANT"
	rttQueuedInput    = "RTH_QUEUED_INPUT"
	rttInterrupted    = "RTH_INTERRUPTED_INPUT"
	rttRecoveryInput  = "RTH_RECOVERY_INPUT"
	rttDone           = "RTH_DONE"
)

var rttUserInputs = []string{
	"RTH_USER_ALPHA",
	"RTH_USER_BRAVO",
	"RTH_USER_CHARLIE",
}

type rttProgram struct {
	mode      rttMode
	maxTurns  int
	withImage bool
	userInput string
}

func rttDecodeProgram(data []byte) rttProgram {
	byteAt := func(i int) byte {
		if i >= len(data) {
			return 0
		}
		return data[i]
	}
	maxTurns := []int{0, 1, 2}[int(byteAt(1))%3]
	mode := rttMode(int(byteAt(0)) % 3)
	// The requeue path intentionally completes two recovery turns. Keeping it
	// unlimited lets the oracle distinguish a requeued input from a dropped one.
	if mode == rttRequeueInterrupted {
		maxTurns = 0
	}
	return rttProgram{
		mode:      mode,
		maxTurns:  maxTurns,
		withImage: byteAt(2)&1 == 1,
		userInput: rttUserInputs[int(byteAt(3))%len(rttUserInputs)],
	}
}

func rttRestoredSession(t *testing.T, program rttProgram) (*Session, *agenttest.ScriptedAdapter) {
	t.Helper()
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	workspace := filepath.Join(root, "workspace")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	pluginDir := rttWriteResumeHookPlugin(t, root)
	clk := agenttest.NewFakeClock()
	cfg := SessionConfig{
		StateDir:   stateDir,
		MaxTurns:   program.maxTurns,
		PluginDirs: []string{pluginDir},
		clock:      clk,
		testOnly:   rttTestConfig(),
	}

	// The initial session creates the real metadata/transcript pair. Its plugin
	// matches only resume, so construction cannot consume a hook response.
	freshClient, _ := rttClient()
	fresh, err := NewSession(freshClient, withTestSessionNamer(freshClient, NewOpenAIProfile("gpt-5.2")), &agenttest.DenyEnv{WorkDir: workspace}, cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	meta := fresh.Meta()
	fresh.Close()
	tw, _, err := transcript.OpenWriterForSession(schema.SessionTranscriptPath(stateDir, meta.ID), meta.ID)
	if err != nil {
		t.Fatalf("transcript.OpenWriterForSession: %v", err)
	}
	transcripttest.RecordTurns(t, tw, []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User(rttPriorUser)),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant(rttPriorAssistant)),
	})

	restoreClient, adapter := rttClient()
	restored, err := RestoreSessionFromMetaWithConfig(
		restoreClient,
		withTestSessionNamer(restoreClient, NewOpenAIProfile("gpt-5.2")),
		&agenttest.DenyEnv{WorkDir: workspace},
		meta,
		RestoreSessionConfig{
			StateDir:                stateDir,
			deferRestoreSideEffects: true,
			clock:                   clk,
			testOnly:                rttTestConfig(),
		},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	return restored, adapter
}

func rttClient() (*llm.Client, *agenttest.ScriptedAdapter) {
	adapter := &agenttest.ScriptedAdapter{
		Provider: "openai",
		Responder: func(req llm.Request) llm.Response {
			if rttIsHookRequest(req) {
				return llm.Response{Message: llm.Assistant(`{"systemMessage":"RTH_HOOK_USER","hookSpecificOutput":{"additionalContext":"RTH_HOOK_CONTEXT"}}`)}
			}
			return agenttest.FinalResponse(rttDone)
		},
	}
	client := llm.NewClient()
	client.Register(adapter)
	return client, adapter
}

func rttTestConfig() testConfig {
	return testConfig{
		skipGitSnapshot: true,
		noSyncJobStore:  true,
		environmentInfo: func(env execenv.ExecutionEnvironment, clk clock.Clock) schema.EnvironmentInfo {
			return schema.EnvironmentInfo{
				WorkingDir: env.WorkingDirectory(),
				Platform:   "rtt",
				OSVersion:  "deny-env",
				Today:      clk.Now().UTC().Format("2006-01-02"),
			}
		},
	}
}

func rttWriteResumeHookPlugin(t *testing.T, root string) string {
	t.Helper()
	dir := filepath.Join(root, "plugin")
	for _, path := range []string{
		filepath.Join(dir, ".claude-plugin"),
		filepath.Join(dir, "hooks"),
	} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, ".claude-plugin", "plugin.json"), []byte(`{"name":"rtt-resume-plugin","version":"1.0.0"}`), 0o600); err != nil {
		t.Fatalf("write plugin manifest: %v", err)
	}
	hooks := `{"SessionStart":[{"matcher":"resume","hooks":[{"type":"prompt","prompt":"RTH_HOOK $MESSAGE"}]}]}`
	if err := os.WriteFile(filepath.Join(dir, "hooks", "hooks.json"), []byte(hooks), 0o600); err != nil {
		t.Fatalf("write hook config: %v", err)
	}
	return dir
}

func rttRunDirect(t *testing.T, sess *Session, adapter *agenttest.ScriptedAdapter, program rttProgram) {
	t.Helper()
	images := rttImages(program.withImage)
	out, err := sess.ProcessInput(context.Background(), program.userInput, images)
	if err != nil {
		t.Fatalf("first ProcessInput: %v", err)
	}
	if !strings.Contains(out, rttDone) {
		t.Fatalf("first ProcessInput output = %q, want %q", out, rttDone)
	}
	requests := rttModelRequests(adapter.Requests())
	if len(requests) != 1 {
		t.Fatalf("first direct turn model requests = %d, want 1", len(requests))
	}
	requireRequestContainsInOrder(t, requests[0], rttPriorUser, rttPriorAssistant, rttHookContext, program.userInput, rttManualSteering)
	if program.withImage && !rttRequestHasImage(requests[0]) {
		t.Fatal("first direct request lost its user image")
	}

	// The second input proves both sides of the MaxTurns gate and that a drained
	// resume hook cannot run a second time after its first accepted delivery.
	out, err = sess.ProcessInput(context.Background(), "RTH_SECOND_INPUT", nil)
	requests = rttModelRequests(adapter.Requests())
	if program.maxTurns == 1 {
		requireBudgetExhaustion(t, err, exhaustedBudgetTurns, 1, false)
		if out != "" || len(requests) != 1 {
			t.Fatalf("MaxTurns=1 accepted a second model turn: output=%q requests=%d", out, len(requests))
		}
		return
	}
	if err != nil {
		t.Fatalf("second ProcessInput: %v", err)
	}
	if !strings.Contains(out, rttDone) || len(requests) != 2 {
		t.Fatalf("unlimited/2-turn session second output=%q requests=%d, want another model turn", out, len(requests))
	}
	if got := strings.Count(requestText(requests[1]), rttHookContext); got != 1 {
		t.Fatalf("second direct request resume context count = %d, want 1", got)
	}
}

func rttRunInterruptedDrain(t *testing.T, sess *Session, adapter *agenttest.ScriptedAdapter, program rttProgram) {
	t.Helper()
	if err := sess.EnqueueWithImages(context.Background(), rttQueuedInput, rttImages(program.withImage)); err != nil {
		t.Fatalf("EnqueueWithImages: %v", err)
	}
	if got := sess.queueDepth(); got != 1 {
		t.Fatalf("queue depth after enqueue = %d, want 1", got)
	}
	turnCtx, cancelTurn := context.WithCancel(context.Background())
	marked := WithQueuedInputDrainOnInterruptHandler(turnCtx, context.Background(), func(root context.Context) (context.Context, context.CancelFunc) {
		return root, func() {}
	})
	cancelTurn()
	out, err := sess.ProcessInput(marked, rttInterrupted, nil)
	if err != nil {
		t.Fatalf("interrupted queued drain: %v", err)
	}
	if !strings.Contains(out, rttDone) || sess.queueDepth() != 0 {
		t.Fatalf("interrupted queued drain output=%q queue=%d, want completed queued turn", out, sess.queueDepth())
	}
	requests := rttModelRequests(adapter.Requests())
	if len(requests) != 1 {
		t.Fatalf("queued drain model requests = %d, want 1", len(requests))
	}
	requireRequestContainsInOrder(t, requests[0], rttPriorUser, rttHookContext, rttQueuedInput, rttManualSteering)
	if strings.Contains(requestText(requests[0]), rttInterrupted) {
		t.Fatalf("canceled input leaked into drained model request: %q", requestText(requests[0]))
	}
}

func rttRunInterruptedRequeue(t *testing.T, sess *Session, adapter *agenttest.ScriptedAdapter, program rttProgram) {
	t.Helper()
	if err := sess.EnqueueWithImages(context.Background(), rttQueuedInput, rttImages(program.withImage)); err != nil {
		t.Fatalf("EnqueueWithImages: %v", err)
	}
	rootCtx, cancelRoot := context.WithCancel(context.Background())
	cancelRoot()
	turnCtx, cancelTurn := context.WithCancel(context.Background())
	marked := WithQueuedInputDrainOnInterrupt(turnCtx, rootCtx)
	cancelTurn()
	if _, err := sess.ProcessInput(marked, rttInterrupted, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("non-drain interrupt error = %v, want context canceled", err)
	}
	if got := sess.queueDepth(); got != 1 {
		t.Fatalf("non-drain interrupt queue depth = %d, want requeued entry", got)
	}
	if got := sess.QueuePreview(); len(got) != 1 || got[0] != rttQueuedInput {
		t.Fatalf("requeued preview = %v, want [%q]", got, rttQueuedInput)
	}
	if got := len(rttModelRequests(adapter.Requests())); got != 0 {
		t.Fatalf("canceled input unexpectedly reached model %d times", got)
	}

	out, err := sess.ProcessInput(context.Background(), rttRecoveryInput, nil)
	if err != nil {
		t.Fatalf("recovery ProcessInput: %v", err)
	}
	if strings.Count(out, rttDone) != 2 || sess.queueDepth() != 0 {
		t.Fatalf("recovery output=%q queue=%d, want recovery plus requeued completion", out, sess.queueDepth())
	}
	requests := rttModelRequests(adapter.Requests())
	if len(requests) != 2 {
		t.Fatalf("recovery model requests = %d, want 2", len(requests))
	}
	requireRequestContainsInOrder(t, requests[0], rttPriorUser, rttHookContext, rttRecoveryInput, rttManualSteering)
	if !strings.Contains(requestText(requests[1]), rttQueuedInput) {
		t.Fatalf("requeued input missing from second recovery request: %q", requestText(requests[1]))
	}
}

func rttAssertResumeHookLifecycle(t *testing.T, sess *Session, adapter *agenttest.ScriptedAdapter) {
	t.Helper()
	requests := adapter.Requests()
	hookCount := 0
	for _, req := range requests {
		if rttIsHookRequest(req) {
			hookCount++
		}
	}
	if hookCount != 1 {
		t.Fatalf("resume hook requests = %d, want exactly 1 (requests=%d)", hookCount, len(requests))
	}
	sess.mu.Lock()
	pending := sess.pendingSessionStartKind
	sess.mu.Unlock()
	if pending != nil {
		t.Fatalf("resume hook remained pending after accepted user input: %q", *pending)
	}
	if got := strings.Count(rttHistoryText(sess), rttHookContext); got != 1 {
		t.Fatalf("persisted resume context count = %d, want 1", got)
	}

	seenContext := false
	seenUser := false
	for _, ev := range drainPendingEvents(sess) {
		switch data := ev.Data.(type) {
		case events.SteeringInjectedData:
			seenContext = seenContext || data.Text == "<SYSTEM-REMINDER>"+rttHookContext+"</SYSTEM-REMINDER>"
		case events.WarningData:
			seenUser = seenUser || data.Message == rttHookUser
		}
	}
	if !seenContext || !seenUser {
		t.Fatalf("resume hook events: context=%v user=%v", seenContext, seenUser)
	}
}

func rttImages(include bool) []ImageAttachment {
	if !include {
		return nil
	}
	return []ImageAttachment{{MediaType: "image/png", Data: []byte{0x89, 0x50, 0x4e, 0x47}, Name: "rtt.png"}}
}

func rttIsHookRequest(req llm.Request) bool {
	return len(req.Messages) == 1 && strings.Contains(requestText(req), rttHookPrompt)
}

func rttModelRequests(requests []llm.Request) []llm.Request {
	out := make([]llm.Request, 0, len(requests))
	for _, req := range requests {
		if !rttIsHookRequest(req) {
			out = append(out, req)
		}
	}
	return out
}

func rttRequestHasImage(req llm.Request) bool {
	for _, msg := range req.Messages {
		for _, part := range msg.Content {
			if part.Kind == llm.ContentImage && part.Image != nil && part.Image.MediaType == "image/png" && len(part.Image.Data) > 0 {
				return true
			}
		}
	}
	return false
}

func rttHistoryText(sess *Session) string {
	sess.mu.Lock()
	turns := append([]schema.Turn{}, sess.history...)
	sess.mu.Unlock()
	// A turn past the preserve-recent tail carries a stub between turns, so the
	// text this helper reports is the hydrated history every reader sees.
	turns = sess.hydration.HydrateTurnsBestEffort(sess.TranscriptPath(), sess.stateDir, turns)
	parts := make([]string, 0, len(turns))
	for _, turn := range turns {
		parts = append(parts, turn.Message.Text())
	}
	return strings.Join(parts, "\n---\n")
}

// FuzzSessionNamerProgram drives the session naming pipeline with an offline
// scripted provider. It deliberately covers both the direct naming contract and
// the session-owned prompt/compaction lifecycle without issuing a provider call.
//
// Oracles:
//   - a scripted model's JSON name is applied exactly once with the expected
//     source/model selection; and
//   - prompt and compaction launchers preserve their precedence rules.
func FuzzSessionNamerProgram(f *testing.F) {
	for _, seed := range []struct {
		program   []byte
		text      string
		candidate string
	}{
		{[]byte{0}, "repair the session name fuzzer", "Repair Session Name Fuzzer"},
		{[]byte{1}, "[CONTEXT SUMMARY] parser work complete", `  "Parser Work Complete!!!"  `},
		{[]byte{2}, strings.Repeat("long source ", 700), strings.Repeat("Long Name ", 20)},
		{[]byte{3}, "non-ascii input", "\u66f4\u65b0\u4f1a\u8bdd\u6807\u9898"},
		{[]byte{4}, "punctuation", "...!!!"},
		{[]byte{5}, "", "Empty Source"},
	} {
		f.Add(seed.program, seed.text, seed.candidate)
	}

	f.Fuzz(func(t *testing.T, program []byte, text, candidate string) {
		mode := byte(0)
		if len(program) > 0 {
			mode = program[0]
		}
		text = namerFuzzText(text)
		candidate = namerFuzzText(candidate)

		source := "unexpected"
		if mode&1 != 0 {
			source = naming.SourceCompaction
		}
		profile := NewOpenAIProfile("gpt-main")
		if mode&2 != 0 {
			profile = WithCheapModel(profile, "gpt-cheap")
		}
		responseName := candidate
		wantNameError := mode%5 == 4
		if wantNameError {
			responseName = "!!!"
		}
		body, err := json.Marshal(map[string]string{"name": responseName})
		if err != nil {
			t.Fatalf("marshal scripted name: %v", err)
		}
		adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
			return llm.Response{Message: llm.Assistant(string(body)), Usage: llm.Usage{TotalTokens: 7}}
		})
		client := llm.NewClient()
		client.Register(adapter)
		result, err := naming.Infer(context.Background(), client, profile, source, text, "", noNamerSleep)
		if wantNameError {
			if _, providerFailure := errors.AsType[llm.Error](err); err == nil || providerFailure || result.Name != "" {
				t.Fatalf("empty scripted name error = %v", err)
			}
			return
		}
		if err != nil {
			t.Fatalf("naming.Infer: %v", err)
		}
		if result.Name == "" || result.Source != naming.NormalizeSource(source) || result.Usage.TotalTokens != 7 {
			t.Fatalf("name result = %#v, want a nonempty name, source=%q usage=7", result, naming.NormalizeSource(source))
		}
		requests := adapter.Requests()
		if len(requests) != 1 {
			t.Fatalf("scripted provider calls = %d, want 1", len(requests))
		}
		wantModel := "gpt-main"
		if mode&2 != 0 {
			wantModel = "gpt-cheap"
		}
		if requests[0].Provider != "openai" || requests[0].Model != wantModel {
			t.Fatalf("namer request = provider=%q model=%q, want openai/%q", requests[0].Provider, requests[0].Model, wantModel)
		}

		namerFuzzSessionLifecycle(t, mode, text, result.Name)
	})
}

func namerFuzzText(text string) string {
	if len(text) > 6000 {
		text = text[:6000]
	}
	text = strings.ToValidUTF8(text, "?")
	if strings.TrimSpace(text) == "" {
		return "repair fuzz coverage"
	}
	return text
}

func namerFuzzSessionLifecycle(t *testing.T, mode byte, text, name string) {
	t.Helper()
	dir := t.TempDir()
	profile := WithCheapModel(NewOpenAIProfile("gpt-main"), "gpt-cheap")
	body, err := json.Marshal(map[string]string{"name": name})
	if err != nil {
		t.Fatalf("marshal lifecycle name: %v", err)
	}
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return llm.Response{Message: llm.Assistant(string(body))} })
	client := llm.NewClient()
	client.Register(adapter)
	sess, err := NewSession(client, profile, &agenttest.DenyEnv{WorkDir: dir}, SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	if err := sess.nameSessionFromText(context.Background(), naming.SourcePrompt, text); err != nil {
		t.Fatalf("nameSessionFromText: %v", err)
	}
	meta := sess.Meta()
	if meta.Name != name || meta.NameSource != naming.SourcePrompt || meta.NameUpdatedAt.IsZero() {
		t.Fatalf("applied session name meta = %#v", meta)
	}

	compactionCalls := 0
	sess.nameSessionFromTextFunc = func(_ context.Context, source, gotText string) error {
		compactionCalls++
		if source != naming.SourceCompaction || strings.TrimSpace(gotText) == "" {
			t.Fatalf("compaction naming input = source=%q text=%q", source, gotText)
		}
		return nil
	}
	turn := schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY] "+text))
	if mode&8 != 0 {
		sess.mu.Lock()
		sess.naming.ApplyUser("Manual Name", sess.sclock().Now().UTC())
		sess.mu.Unlock()
	}
	if err := sess.nameSessionFromCompactionTurn(context.Background(), turn); err != nil {
		t.Fatalf("nameSessionFromCompactionTurn: %v", err)
	}
	if mode&8 != 0 {
		if compactionCalls != 0 || sess.shouldNameFromCompaction() {
			t.Fatalf("manual name was not protected from compaction")
		}
	} else if compactionCalls != 1 || !sess.shouldNameFromCompaction() {
		t.Fatalf("compaction naming calls=%d, want one permitted call", compactionCalls)
	}
	if err := sess.nameSessionFromCompactionTurn(context.Background(), schema.NewTurn(schema.TurnAssistant, llm.Assistant(text))); err != nil {
		t.Fatalf("non-compaction turn: %v", err)
	}
	if mode&8 == 0 && compactionCalls != 1 {
		t.Fatalf("non-compaction turn started a namer")
	}

	// Reset the precedence state so the asynchronous launchers run through their
	// real goroutine paths. WaitGroup joins make this deterministic without sleep
	// or polling.
	sess.mu.Lock()
	sess.naming = naming.State{}
	sess.mu.Unlock()
	launcherCalls := 0
	launcherProblem := ""
	sess.nameSessionFromTextFunc = func(_ context.Context, source, gotText string) error {
		launcherCalls++
		if strings.TrimSpace(gotText) == "" {
			launcherProblem = "launcher passed empty naming text"
			return nil
		}
		switch launcherCalls {
		case 1:
			if source != naming.SourcePrompt {
				launcherProblem = "initial launcher source = " + source
			}
		case 2, 3:
			if source != naming.SourceCompaction {
				launcherProblem = "compaction launcher source = " + source
			}
		default:
			launcherProblem = "unexpected namer launcher call"
		}
		return nil
	}
	sess.launchInitialPromptNamer(context.Background(), text)
	sess.sendersWG.Wait()
	if launcherCalls != 1 {
		t.Fatalf("initial launcher calls = %d, want 1", launcherCalls)
	}
	if launcherProblem != "" {
		t.Fatal(launcherProblem)
	}
	if sess.naming.Status().PromptPending {
		t.Fatal("completed initial launcher left promptPending set")
	}
	sess.launchInitialPromptNamer(context.Background(), " ")
	sess.sendersWG.Wait()
	if launcherCalls != 1 {
		t.Fatal("empty initial prompt started a namer")
	}
	sess.launchCompactionNamer(context.Background(), turn)
	sess.sendersWG.Wait()
	if launcherCalls != 2 {
		t.Fatalf("compaction launcher calls = %d, want 2", launcherCalls)
	}
	if launcherProblem != "" {
		t.Fatal(launcherProblem)
	}
	sess.handleCompactionTurn(turn)
	sess.sendersWG.Wait()
	if launcherCalls != 3 {
		t.Fatalf("compaction handler launcher calls = %d, want 3", launcherCalls)
	}
	if launcherProblem != "" {
		t.Fatal(launcherProblem)
	}
	(&Session{}).appendSessionNamerLog(sessionlog.SessionLogEntry{})
}
