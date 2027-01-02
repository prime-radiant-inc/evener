package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/doctor"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	modelinput "primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
	apilog "primeradiant.com/evener/llm/apilog"
	_ "primeradiant.com/evener/llm/providers/all"
	"primeradiant.com/evener/llm/registry"
)

// ── OpenAI Responses continuation ────────────────────────────────────────────

func TestSession_OpenAIResponsesContinuationPhase4DIProducesStoredFullHistoryAnchor(t *testing.T) {
	t.Parallel()
	cfg := responsesContinuationConfig(t.TempDir())
	cfg.testOnly.metaFS = afero.NewMemMapFs()
	sess, adapter := newScriptedContinuation(t, cfg, func(req llm.Request) llm.Response {
		resp := agenttest.FinalResponse("phase 4d anchor stored")
		resp.ID = "resp_phase4d_anchor"
		resp.Raw = map[string]any{
			"endpoint_url": "https://api.openai.com/v1/responses",
			"id_hash":      "cont-handle-v1:response_id:phase4d",
		}
		return resp
	})
	defer sess.Close()
	drainEvents(sess)

	ctx := tripwireCtx(t)
	out, err := sess.ProcessInput(ctx, "store a phase 4d anchor", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !strings.Contains(out, "phase 4d anchor stored") {
		t.Fatalf("ProcessInput output = %q, want phase 4d response", out)
	}

	requests := adapter.Requests()
	if len(requests) != 1 {
		t.Fatalf("request count = %d, want 1", len(requests))
	}
	req := requests[0]
	if req.HistoryMode != llm.HistoryModeFullHistory {
		t.Fatalf("HistoryMode = %q, want %q", req.HistoryMode, llm.HistoryModeFullHistory)
	}
	if req.PreviousResponseID != "" {
		t.Fatalf("PreviousResponseID = %q, want empty", req.PreviousResponseID)
	}
	if req.Store == nil || !*req.Store {
		t.Fatalf("Store = %v, want continuation-owned true", req.Store)
	}
	if req.Continuation == nil {
		t.Fatal("Continuation metadata is nil")
	}
	if req.Continuation.EndpointFamily != string(llm.ResponsesEndpointFamilyOpenAIPublic) ||
		req.Continuation.RequestFingerprint != "cont-req-v1:phase4d" ||
		req.Continuation.StorageScopeFingerprint != "cont-scope-v1:phase4d" ||
		req.Continuation.ContextMarker != "cont-ctx-v2" ||
		req.Continuation.StoragePolicyLabel != llm.ResponsesStoragePolicyPublicOpenAIStore {
		t.Fatalf("Continuation metadata = %+v", req.Continuation)
	}

	assistant := latestAssistantTurn(t, sess)
	if assistant.ResponseID != "resp_phase4d_anchor" ||
		assistant.ResponseIDHash != "cont-handle-v1:response_id:phase4d" ||
		assistant.ResponseEndpoint != "https://api.openai.com/v1/responses" ||
		assistant.ResponseRequestFingerprint != "cont-req-v1:phase4d" ||
		assistant.ResponseStorageScopeFingerprint != "cont-scope-v1:phase4d" ||
		assistant.ResponseContextMarker != "cont-ctx-v2" ||
		assistant.ResponseRequestModel != "gpt-5.4" {
		t.Fatalf("assistant continuation fields = %+v", assistant)
	}
}

func TestSession_OpenAIResponsesContinuationPhase4DIIConsumesStoredAnchorAsDelta(t *testing.T) {
	t.Parallel()
	cfg := responsesContinuationConfig(t.TempDir())
	cfg.testOnly.metaFS = afero.NewMemMapFs()
	sess, adapter := newScriptedContinuation(t, cfg, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("phase 4d delta consumed")
	})
	defer sess.Close()
	drainEvents(sess)
	anchor := responsesContinuationEligibleAssistantTurn("resp_phase4d_anchor")
	anchor.ResponseIDHash = "cont-handle-v1:response_id:phase4d"
	anchor.ResponseRequestFingerprint = "cont-req-v1:phase4d"
	anchor.ResponseStorageScopeFingerprint = "cont-scope-v1:phase4d"
	sess.history = append(sess.history,
		schema.NewTurn(schema.TurnUserInput, llm.User("prior user marker")),
		anchor,
	)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "new delta user marker", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	requests := adapter.Requests()
	if len(requests) != 1 {
		t.Fatalf("request count = %d, want 1", len(requests))
	}
	req := requests[0]
	if req.HistoryMode != llm.HistoryModeResponsesDelta {
		t.Fatalf("HistoryMode = %q, want %q", req.HistoryMode, llm.HistoryModeResponsesDelta)
	}
	if req.PreviousResponseID != "resp_phase4d_anchor" {
		t.Fatalf("PreviousResponseID = %q, want resp_phase4d_anchor", req.PreviousResponseID)
	}
	if req.Store == nil || !*req.Store {
		t.Fatalf("Store = %v, want continuation-owned true", req.Store)
	}
	if req.Continuation == nil {
		t.Fatal("Continuation metadata is nil")
	}
	// The session has never reported its environment before this turn, so
	// maybeAppendEnvironmentContext's ENVIRONMENT turn joins the delta ahead
	// of the new USER_INPUT turn.
	if req.Continuation.PreviousResponseIDHash != "cont-handle-v1:response_id:phase4d" ||
		req.Continuation.AnchorTurnIndex != 1 ||
		req.Continuation.DeltaTurnCount != 2 ||
		len(req.Continuation.DeltaTurnKinds) != 2 ||
		req.Continuation.DeltaTurnKinds[0] != string(schema.TurnEnvironment) ||
		req.Continuation.DeltaTurnKinds[1] != string(schema.TurnUserInput) ||
		req.Continuation.EndpointFamily != string(llm.ResponsesEndpointFamilyOpenAIPublic) ||
		req.Continuation.RequestFingerprint != "cont-req-v1:phase4d" ||
		req.Continuation.StorageScopeFingerprint != "cont-scope-v1:phase4d" ||
		req.Continuation.ContextMarker != "cont-ctx-v2" ||
		req.Continuation.StoragePolicyLabel != llm.ResponsesStoragePolicyPublicOpenAIStore {
		t.Fatalf("Continuation metadata = %+v", req.Continuation)
	}
	if !requestMessagesContainText(req.Messages, "new delta user marker") {
		t.Fatalf("delta request missing new user marker: %+v", req.Messages)
	}
	for _, forbidden := range []string{"prior user marker", "phase 4d anchor stored"} {
		if requestMessagesContainText(req.Messages, forbidden) {
			t.Fatalf("delta request included pre-anchor text %q: %+v", forbidden, req.Messages)
		}
	}
}

func TestSession_OpenAIResponsesContinuationPhase9OrphanedToolResultGateUsesFullHistory(t *testing.T) {
	t.Parallel()
	anchor := phase9MatchingAnchor("resp_phase9_orphan")
	anchor.Message = llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
		Kind: llm.ContentToolCall,
		ToolCall: &llm.ToolCallData{
			ID:   "call_anchor",
			Name: "shell",
			Type: "function",
		},
	}}}
	req := runPhase9GateSession(t, []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("phase9 prior user marker")),
		anchor,
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("call_other", "shell", "ok", false)),
	})
	assertPhase9GateUsedFullHistory(t, req)
}

func TestSession_OpenAIResponsesContinuationPhase9MediaGateUsesFullHistory(t *testing.T) {
	t.Parallel()
	req := runPhase9GateSession(t, []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("phase9 prior user marker")),
		phase9MatchingAnchor("resp_phase9_media"),
		schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "see image"},
			{Kind: llm.ContentImage, Image: &llm.ImageData{URL: "https://example.test/image.png"}},
		}}),
	})
	assertPhase9GateUsedFullHistory(t, req)
}

func TestSession_OpenAIResponsesContinuationPhase9InterveningAssistantGateUsesFullHistory(t *testing.T) {
	t.Parallel()
	req := runPhase9GateSession(t, []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("phase9 prior user marker")),
		phase9MatchingAnchor("resp_phase9_intervening"),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("non anchor assistant")),
	})
	assertPhase9GateUsedFullHistory(t, req)
}

func runPhase9GateSession(t *testing.T, history []schema.Turn) llm.Request {
	t.Helper()
	sess, adapter := newScriptedContinuation(t, responsesContinuationConfig(t.TempDir()), func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("phase 9 full history gate")
	})
	defer sess.Close()
	drainSessionEvents(sess)
	sess.history = append(sess.history, history...)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "phase9 current user marker", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	requests := adapter.Requests()
	if len(requests) != 1 {
		t.Fatalf("request count = %d, want 1", len(requests))
	}
	return requests[0]
}

func assertPhase9GateUsedFullHistory(t *testing.T, req llm.Request) {
	t.Helper()
	if req.HistoryMode != llm.HistoryModeFullHistory {
		t.Fatalf("HistoryMode = %q, want %q", req.HistoryMode, llm.HistoryModeFullHistory)
	}
	if req.PreviousResponseID != "" {
		t.Fatalf("PreviousResponseID = %q, want empty", req.PreviousResponseID)
	}
	if req.Continuation != nil && req.Continuation.PreviousResponseIDHash != "" {
		t.Fatalf("Continuation = %+v, want no previous response hash", req.Continuation)
	}
}

func TestSession_OpenAIResponsesContinuationPhase10DeltaCarriesFullHistoryShadowEstimate(t *testing.T) {
	t.Parallel()
	cfg := responsesContinuationConfig(t.TempDir())
	cfg.testOnly.responsesContinuationShadowEstimateFunc = func(req llm.Request) (int, bool) {
		if requestMessagesContainText(req.Messages, "phase10 prior user marker") &&
			requestMessagesContainText(req.Messages, "phase10 current user marker") {
			return 777, true
		}
		return 0, false
	}
	sess, _ := newScriptedContinuation(t, cfg, func(req llm.Request) llm.Response {
		if req.HistoryMode != llm.HistoryModeResponsesDelta {
			t.Fatalf("HistoryMode = %q, want responses_delta", req.HistoryMode)
		}
		if req.FullHistoryInputTokensEstimate != 777 {
			t.Fatalf("FullHistoryInputTokensEstimate = %d, want 777", req.FullHistoryInputTokensEstimate)
		}
		if req.InputTokensEstimate <= 0 {
			t.Fatalf("InputTokensEstimate = %d, want positive dispatched estimate", req.InputTokensEstimate)
		}
		if requestMessagesContainText(req.Messages, "phase10 prior user marker") {
			t.Fatalf("delta request included prior marker: %+v", req.Messages)
		}
		return agenttest.FinalResponse("phase 10 delta")
	})
	defer sess.Close()
	drainSessionEvents(sess)
	anchor := phase9MatchingAnchor("resp_phase10_shadow")
	sess.history = append(sess.history,
		schema.NewTurn(schema.TurnUserInput, llm.User("phase10 prior user marker")),
		anchor,
	)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "phase10 current user marker", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
}

func TestSession_OpenAIResponsesContinuationPhase10ShadowUnavailableUsesFullHistory(t *testing.T) {
	t.Parallel()
	cfg := responsesContinuationConfig(t.TempDir())
	cfg.testOnly.responsesContinuationShadowEstimateFunc = func(llm.Request) (int, bool) {
		return 0, false
	}
	sess, _ := newScriptedContinuation(t, cfg, func(req llm.Request) llm.Response {
		if req.HistoryMode != llm.HistoryModeFullHistory {
			t.Fatalf("HistoryMode = %q, want full_history", req.HistoryMode)
		}
		if req.PreviousResponseID != "" {
			t.Fatalf("PreviousResponseID = %q, want empty", req.PreviousResponseID)
		}
		if req.ContinuationDiagnostic != "continuation_shadow_estimate_unavailable" {
			t.Fatalf("ContinuationDiagnostic = %q", req.ContinuationDiagnostic)
		}
		if !requestMessagesContainText(req.Messages, "phase10 prior user marker") ||
			!requestMessagesContainText(req.Messages, "phase10 current user marker") {
			t.Fatalf("full-history request missing markers: %+v", req.Messages)
		}
		return agenttest.FinalResponse("phase 10 full history")
	})
	defer sess.Close()
	drainSessionEvents(sess)
	sess.history = append(sess.history,
		schema.NewTurn(schema.TurnUserInput, llm.User("phase10 prior user marker")),
		phase9MatchingAnchor("resp_phase10_unavailable"),
	)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "phase10 current user marker", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
}

func TestSession_OpenAIResponsesContinuationPhase10PressureUsesFullHistoryShadowWhenLarger(t *testing.T) {
	t.Parallel()
	cfg := responsesContinuationConfig(t.TempDir())
	cfg.testOnly.responsesContinuationShadowEstimateFunc = func(llm.Request) (int, bool) {
		return 900, true
	}
	sess, _ := newScriptedContinuation(t, cfg, func(req llm.Request) llm.Response {
		resp := agenttest.FinalResponse("phase 10 pressure")
		resp.Usage = llm.Usage{InputTokens: 10, OutputTokens: 1, TotalTokens: 11}
		return resp
	})
	defer sess.Close()
	drainSessionEvents(sess)
	sess.history = append(sess.history,
		schema.NewTurn(schema.TurnUserInput, llm.User("phase10 prior user marker")),
		phase9MatchingAnchor("resp_phase10_pressure"),
	)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "phase10 current user marker", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := sess.contextMgr.LastInputTokens(); got != 900 {
		t.Fatalf("LastInputTokens = %d, want shadow estimate 900", got)
	}
}

func newScriptedContinuation(t *testing.T, cfg SessionConfig, step func(llm.Request) llm.Response) (*Session, *agenttest.FakeAdapter) {
	t.Helper()
	adapter := &agenttest.FakeAdapter{
		Provider: "openai",
		PlanResponsesContinuationFunc: func(req llm.Request) (llm.ResponsesContinuationPlan, error) {
			return phase4DIContinuationPlan(req), nil
		},
	}
	adapter.SetSteps([]func(llm.Request) llm.Response{step})
	client := llm.NewClient()
	client.Register(adapter)
	return newResponsesSession(t, client, NewOpenAIProfile("gpt-5.4"), cfg), adapter
}

func responsesContinuationConfig(dir string) SessionConfig {
	return SessionConfig{
		StateDir:                    dir,
		OpenAIResponsesContinuation: "auto",
		testOnly: testConfig{
			responsesContinuationSupportRegistry: map[llm.ResponsesEndpointFamily]llm.ResponsesContinuationSupport{
				llm.ResponsesEndpointFamilyOpenAIPublic: phase4DIEnabledSupport(),
			},
		},
	}
}

func newResponsesSession(t *testing.T, client *llm.Client, profile *provider.Profile, cfg SessionConfig) *Session {
	t.Helper()
	sess, err := NewSession(client, withTestSessionNamer(client, profile), execenv.NewLocalExecutionEnvironment(cfg.StateDir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return sess
}

func phase4DIContinuationPlan(_ llm.Request) llm.ResponsesContinuationPlan {
	return llm.ResponsesContinuationPlan{
		EndpointFamily:             llm.ResponsesEndpointFamilyOpenAIPublic,
		RequestFingerprint:         "cont-req-v1:phase4d",
		StorageScopeFingerprint:    "cont-scope-v1:phase4d",
		StoragePolicyLabel:         llm.ResponsesStoragePolicyPublicOpenAIStore,
		ContinuationStorageAllowed: true,
	}
}

func phase4DIEnabledSupport() llm.ResponsesContinuationSupport {
	return llm.ResponsesContinuationSupport{
		EndpointFamily:       llm.ResponsesEndpointFamilyOpenAIPublic,
		StorageShapeProven:   true,
		ProductionPathProven: true,
		Enabled:              true,
		MaxAnchorAgeSeconds:  3600,
	}
}

func latestAssistantTurn(t *testing.T, sess *Session) schema.Turn {
	t.Helper()
	sess.mu.Lock()
	defer sess.mu.Unlock()
	for i := range slices.Backward(sess.history) {
		if sess.history[i].Kind == schema.TurnAssistant {
			return sess.history[i]
		}
	}
	t.Fatal("no assistant turn recorded")
	return schema.Turn{}
}

func requestMessagesContainText(messages []llm.Message, want string) bool {
	for _, msg := range messages {
		if strings.Contains(msg.Text(), want) {
			return true
		}
	}
	return false
}

func phase9MatchingAnchor(responseID string) schema.Turn {
	anchor := responsesContinuationEligibleAssistantTurn(responseID)
	anchor.ResponseIDHash = "cont-handle-v1:response_id:phase9"
	anchor.ResponseRequestFingerprint = "cont-req-v1:phase4d"
	anchor.ResponseStorageScopeFingerprint = "cont-scope-v1:phase4d"
	return anchor
}

func TestSession_OpenAIResponsesContinuationPhase9RetryThroughRealAnchorSelection(t *testing.T) {
	t.Parallel()
	sess, adapter := newRejectedContinuation(t, t.TempDir(), "phase 9 retry recovered")
	defer sess.Close()
	drainSessionEvents(sess)
	sess.history = append(sess.history,
		schema.NewTurn(schema.TurnUserInput, llm.User("phase9 prior user marker")),
		phase9MatchingAnchor("resp_phase9_retry"),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "phase9 current user marker", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	requests := adapter.Requests()
	if len(requests) != 2 {
		t.Fatalf("request count = %d, want 2", len(requests))
	}
	if requests[0].HistoryMode != llm.HistoryModeResponsesDelta ||
		requests[0].PreviousResponseID != "resp_phase9_retry" {
		t.Fatalf("delta request = %+v", requests[0])
	}
	if requests[1].HistoryMode != llm.HistoryModeFullHistoryFallback ||
		requests[1].PreviousResponseID != "" ||
		requests[1].Continuation != nil ||
		requestMessagesContainText(requests[1].Messages, "PHASE9_DELTA_ONLY_MARKER") ||
		!requestMessagesContainText(requests[1].Messages, "phase9 prior user marker") ||
		!requestMessagesContainText(requests[1].Messages, "phase9 current user marker") {
		t.Fatalf("full-history retry request = %+v", requests[1])
	}
}

func TestSession_OpenAIResponsesContinuationPhase9DisabledStateUsesFullHistoryAfterRejection(t *testing.T) {
	t.Parallel()
	sess, adapter := newRejectedContinuation(t, t.TempDir(), "phase 9 disabled state recovered")
	defer sess.Close()
	drainSessionEvents(sess)
	setPhase9ContinuationHistory(sess, phase9MatchingAnchor("resp_phase9_disabled_first"))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "phase9 first current user marker", nil); err != nil {
		t.Fatalf("first ProcessInput: %v", err)
	}

	requests := adapter.Requests()
	if len(requests) != 2 {
		t.Fatalf("first request count = %d, want 2", len(requests))
	}
	if requests[0].HistoryMode != llm.HistoryModeResponsesDelta ||
		requests[1].HistoryMode != llm.HistoryModeFullHistoryFallback {
		t.Fatalf("first requests = %+v", requests)
	}

	setPhase9ContinuationHistory(sess, phase9MatchingAnchor("resp_phase9_disabled_second"))
	if _, err := sess.ProcessInput(ctx, "phase9 second current user marker", nil); err != nil {
		t.Fatalf("second ProcessInput: %v", err)
	}
	requests = adapter.Requests()
	if len(requests) != 3 {
		t.Fatalf("second request count = %d, want 3", len(requests))
	}
	if requests[2].HistoryMode != llm.HistoryModeFullHistory ||
		requests[2].PreviousResponseID != "" {
		t.Fatalf("disabled same-scope request = %+v, want full history without previous response", requests[2])
	}

	adapter.storageScopeFingerprint = "cont-scope-v1:phase9-other"
	otherScopeAnchor := phase9MatchingAnchor("resp_phase9_disabled_other_scope")
	otherScopeAnchor.ResponseStorageScopeFingerprint = adapter.storageScopeFingerprint
	setPhase9ContinuationHistory(sess, otherScopeAnchor)
	if _, err := sess.ProcessInput(ctx, "phase9 other scope current user marker", nil); err != nil {
		t.Fatalf("other-scope ProcessInput: %v", err)
	}
	requests = adapter.Requests()
	if len(requests) != 4 {
		t.Fatalf("other-scope request count = %d, want 4", len(requests))
	}
	if requests[3].HistoryMode != llm.HistoryModeResponsesDelta ||
		requests[3].PreviousResponseID != "resp_phase9_disabled_other_scope" {
		t.Fatalf("other-scope request = %+v, want fresh delta", requests[3])
	}

	adapter.storageScopeFingerprint = "cont-scope-v1:phase4d"
	adapter.storagePolicyLabel = llm.ResponsesStoragePolicyPublicOpenAINoStore
	setPhase9ContinuationHistory(sess, phase9MatchingAnchor("resp_phase9_disabled_other_policy"))
	if _, err := sess.ProcessInput(ctx, "phase9 other policy current user marker", nil); err != nil {
		t.Fatalf("other-policy ProcessInput: %v", err)
	}
	requests = adapter.Requests()
	if len(requests) != 5 {
		t.Fatalf("other-policy request count = %d, want 5", len(requests))
	}
	if requests[4].HistoryMode != llm.HistoryModeResponsesDelta ||
		requests[4].PreviousResponseID != "resp_phase9_disabled_other_policy" {
		t.Fatalf("other-policy request = %+v, want fresh delta", requests[4])
	}
}

func TestSession_OpenAIResponsesContinuationPhase9DisabledStateDoesNotLeakToNewSession(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	firstSess, _ := newRejectedContinuation(t, dir, "phase 9 disabled state recovered")
	defer firstSess.Close()
	drainSessionEvents(firstSess)
	setPhase9ContinuationHistory(firstSess, phase9MatchingAnchor("resp_phase9_disabled_original"))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := firstSess.ProcessInput(ctx, "phase9 original current user marker", nil); err != nil {
		t.Fatalf("first ProcessInput: %v", err)
	}

	nextAdapter := &phase9RetryAdapter{provider: "openai"}
	nextAdapter.setSteps([]func(req llm.Request) (llm.Response, error){
		func(req llm.Request) (llm.Response, error) {
			return agenttest.FinalResponse("phase 9 new session delta"), nil
		},
	})
	nextClient := llm.NewClient()
	nextClient.Register(nextAdapter)
	nextSess := newPhase9ContinuationSession(t, dir, nextClient)
	defer nextSess.Close()
	drainSessionEvents(nextSess)
	setPhase9ContinuationHistory(nextSess, phase9MatchingAnchor("resp_phase9_disabled_new_session"))
	if _, err := nextSess.ProcessInput(ctx, "phase9 new session current user marker", nil); err != nil {
		t.Fatalf("new-session ProcessInput: %v", err)
	}

	requests := nextAdapter.Requests()
	if len(requests) != 1 {
		t.Fatalf("new-session request count = %d, want 1", len(requests))
	}
	if requests[0].HistoryMode != llm.HistoryModeResponsesDelta ||
		requests[0].PreviousResponseID != "resp_phase9_disabled_new_session" {
		t.Fatalf("new-session request = %+v, want fresh delta", requests[0])
	}
}

func newPhase9ContinuationSession(t *testing.T, dir string, client *llm.Client) *Session {
	t.Helper()
	return newResponsesSession(t, client, NewOpenAIProfile("gpt-5.4"), responsesContinuationConfig(dir))
}

func newRejectedContinuation(t *testing.T, dir, recovery string) (*Session, *phase9RetryAdapter) {
	t.Helper()
	continuationErr := llm.ErrorFromHTTPStatus("openai", 404, "Previous response not found", map[string]any{
		"error": map[string]any{
			"code":    "previous_response_not_found",
			"message": "Previous response not found",
			"type":    "invalid_request_error",
		},
	}, nil)
	adapter := &phase9RetryAdapter{provider: "openai"}
	adapter.setSteps([]func(req llm.Request) (llm.Response, error){
		func(req llm.Request) (llm.Response, error) {
			return llm.Response{}, continuationErr
		},
		func(req llm.Request) (llm.Response, error) {
			return agenttest.FinalResponse(recovery), nil
		},
	})
	client := llm.NewClient()
	client.Register(adapter)
	return newPhase9ContinuationSession(t, dir, client), adapter
}

type phase9RetryAdapter struct {
	provider                string
	storageScopeFingerprint string
	storagePolicyLabel      string

	// The scripted steps live in the shared engine: the step is read under
	// its mutex and run outside it, so a blocked step never holds the script
	// and no fixture can assign the slice beside a drive.
	script agenttest.Script[func(req llm.Request) (llm.Response, error)]

	mu       sync.Mutex
	requests []llm.Request
}

func (a *phase9RetryAdapter) Name() string { return a.provider }

// setSteps scripts the adapter's response sequence; a concurrent drive reads
// the script through the engine's mutex, so scripting the next turn beside a
// running one cannot race.
func (a *phase9RetryAdapter) setSteps(steps []func(req llm.Request) (llm.Response, error)) {
	a.script.Replace(steps)
}

func (a *phase9RetryAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	_ = ctx
	a.mu.Lock()
	a.requests = append(a.requests, req)
	a.mu.Unlock()
	step, ok := a.script.Next()
	if !ok {
		return agenttest.FinalResponse("done"), nil
	}
	resp, err := step(req)
	if err != nil {
		return resp, err
	}
	resp.Provider = a.provider
	if resp.Model == "" {
		resp.Model = req.Model
	}
	return resp, nil
}

func (a *phase9RetryAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	_ = ctx
	_ = req
	return nil, llm.ErrStreamUnsupported
}

func (a *phase9RetryAdapter) PlanResponsesContinuation(req llm.Request) (llm.ResponsesContinuationPlan, error) {
	plan := phase4DIContinuationPlan(req)
	if a.storageScopeFingerprint != "" {
		plan.StorageScopeFingerprint = a.storageScopeFingerprint
	}
	if a.storagePolicyLabel != "" {
		plan.StoragePolicyLabel = a.storagePolicyLabel
	}
	return plan, nil
}

func (a *phase9RetryAdapter) Requests() []llm.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]llm.Request(nil), a.requests...)
}

func setPhase9ContinuationHistory(sess *Session, anchor schema.Turn) {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	sess.history = []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("phase9 prior user marker")),
		anchor,
	}
}

// TestSession_OpenAIResponsesContinuationPhase9FallbackReplaySanitizesMalformedToolCall
// is the anchor-rejection pin on a real dispatch: the session plans a delta
// against a registry client, the endpoint answers previous_response_not_found,
// and the session retries exactly once with the full history it kept in the
// call frame — no sidecar on the request — sanitizing the malformed tool call
// it replays.
func TestSession_OpenAIResponsesContinuationPhase9FallbackReplaySanitizesMalformedToolCall(t *testing.T) {
	dir := t.TempDir()
	const malformedArgs = `{"value": broken`

	url, recorded := recordContinuationRequests(t, func(w http.ResponseWriter, requestIndex int, body []byte) {
		switch requestIndex {
		case 1:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"Previous response not found","code":"previous_response_not_found","type":"invalid_request_error"}}`))
		case 2:
			writeContinuationAnswer(t, w, "resp_phase9_done", "call_phase9_done", "phase 9 sanitizer recovered")
		default:
			t.Errorf("unexpected request %d body: %s", requestIndex, string(body))
			w.WriteHeader(http.StatusInternalServerError)
		}
	})

	instances := map[string]registry.Provider{"openai": openaiInstance(url)}
	dispatch := registryClientAt(t, dir, instances, []string{"openai"})
	client := registryClientAt(t, dir, instances, nil, &phase9PlanningOpenAIAdapter{inner: dispatch})

	sess := newResponsesSession(t, client, resolveClientProfile(t, client, "openai/gpt-5.4"), responsesContinuationConfig(dir))
	defer sess.Close()
	drainSessionEvents(sess)

	anchor := phase9MatchingAnchor("resp_phase9_sanitizer")
	anchor.Message = llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
		Kind: llm.ContentToolCall,
		ToolCall: &llm.ToolCallData{
			ID:        "call_phase9_bad",
			Name:      "my_strict_tool",
			Type:      "function",
			Arguments: []byte(malformedArgs),
		},
	}}}
	sess.history = append(sess.history,
		schema.NewTurn(schema.TurnUserInput, llm.User("phase9 prior user marker")),
		anchor,
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("call_phase9_bad", "my_strict_tool", map[string]any{
			"is_error": true,
			"message":  "invalid tool arguments JSON",
		}, true)),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	got, err := sess.ProcessInput(ctx, "phase9 current user marker", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got != "phase 9 sanitizer recovered" {
		t.Fatalf("ProcessInput output = %q, want recovered message", got)
	}

	bodies := recorded()
	if len(bodies) != 2 {
		t.Fatalf("OpenAI Responses request count = %d, want 2", len(bodies))
	}

	first := decodeResponsesRequest(t, bodies[0])
	if first["previous_response_id"] != "resp_phase9_sanitizer" {
		t.Fatalf("first request previous_response_id = %#v, want resp_phase9_sanitizer", first["previous_response_id"])
	}
	if call := findResponsesItem(t, responsesInputItems(t, first), "function_call", "call_id", "call_phase9_bad"); call != nil {
		t.Fatalf("delta request replayed pre-anchor malformed function_call: %#v", call)
	}

	second := decodeResponsesRequest(t, bodies[1])
	if _, ok := second["previous_response_id"]; ok {
		t.Fatalf("full-history fallback request must not carry previous_response_id: %s", string(bodies[1]))
	}
	input := responsesInputItems(t, second)
	replayedCall := findResponsesItem(t, input, "function_call", "call_id", "call_phase9_bad")
	if replayedCall == nil {
		t.Fatalf("fallback request missing replayed function_call for call_phase9_bad: %#v", input)
	}
	if gotArgs, _ := replayedCall["arguments"].(string); gotArgs != "{}" {
		t.Fatalf("fallback malformed function_call arguments = %q, want {}", gotArgs)
	}
	if output := findResponsesItem(t, input, "function_call_output", "call_id", "call_phase9_bad"); output == nil {
		t.Fatalf("fallback request missing linked function_call_output for call_phase9_bad: %#v", input)
	}
}

// TestSession_TranscriptAPILogSeparationAndAttemptGroupJoin drives two attempts
// into one group — a continuation delta the endpoint rejects, then the
// full-history retry that answers — and pins that the semantic transcript keeps
// none of the wire evidence or the credential, while the canonical API log
// keeps both attempts joined to the assistant turn's group.
func TestSession_TranscriptAPILogSeparationAndAttemptGroupJoin(t *testing.T) {
	const credentialSentinel = "credential_phase5b_must_not_persist"
	dir := t.TempDir()
	var mu sync.Mutex
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/responses" {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		requests++
		index := requests
		mu.Unlock()
		switch index {
		case 1:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"message":"wire_response_sentinel: Previous response not found","code":"previous_response_not_found","type":"invalid_request_error"}}`))
		default:
			writeContinuationAnswer(t, w, "resp_phase5b", "call_phase5b", "full-history retry answered")
		}
	}))
	t.Cleanup(srv.Close)

	instances := map[string]registry.Provider{"openai": {
		Base: "openai", APIKey: credentialSentinel,
		Transport: registry.Transport{BaseURL: srv.URL},
	}}
	dispatch := registryClientAt(t, dir, instances, []string{"openai"})
	client := registryClientAt(t, dir, instances, nil, &phase9PlanningOpenAIAdapter{inner: dispatch})
	apiLogger, err := llm.NewSessionAPILogger(dir)
	if err != nil {
		t.Fatalf("NewSessionAPILogger: %v", err)
	}
	client.Use(apiLogger)

	sess := newResponsesSession(t, client, resolveClientProfile(t, client, "openai/gpt-5.4"), responsesContinuationConfig(dir))
	drainSessionEvents(sess)
	sess.history = append(sess.history,
		schema.NewTurn(schema.TurnUserInput, llm.User("phase5b prior user marker")),
		phase9MatchingAnchor("resp_phase5b_anchor"),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "trigger the anchor-rejection retry", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	tpath := sess.TranscriptPath()
	sess.Close()
	if err := apiLogger.Close(); err != nil {
		t.Fatalf("close API logger: %v", err)
	}

	data, err := transcriptview.ReadTranscriptFull(context.Background(), tpath, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	var assistant schema.Turn
	for _, entry := range data.Entries {
		if entry.Turn.Kind == schema.TurnAssistant {
			if assistant.Kind != "" {
				t.Fatal("transcript contains more than one assistant turn")
			}
			assistant = entry.Turn
		}
	}
	groupID := assistant.AttemptGroupID
	if !strings.HasPrefix(groupID, "ag_") {
		t.Fatalf("assistant attempt group id = %q", groupID)
	}
	transcriptBytes, err := os.ReadFile(tpath)
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	if strings.Contains(string(transcriptBytes), "wire_response_sentinel") || strings.Contains(string(transcriptBytes), `"stream":true`) {
		t.Fatalf("transcript contains wire-only evidence: %s", transcriptBytes)
	}
	if strings.Contains(string(transcriptBytes), credentialSentinel) {
		t.Fatalf("transcript contains credential sentinel: %s", transcriptBytes)
	}

	apiPath := filepath.Join(dir, "sessions", sess.id+".api.jsonl")
	info, err := os.Stat(apiPath)
	if err != nil {
		t.Fatalf("stat canonical API log: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("canonical API log mode = %04o, want 0600", got)
	}
	apiBytes, err := os.ReadFile(apiPath)
	if err != nil {
		t.Fatalf("read canonical API log: %v", err)
	}
	if strings.Contains(string(apiBytes), credentialSentinel) {
		t.Fatalf("canonical API log contains credential sentinel: %s", apiBytes)
	}

	f, err := os.Open(apiPath)
	if err != nil {
		t.Fatalf("open canonical API log: %v", err)
	}
	defer f.Close()
	decoder := apilog.NewDecoder(f, 1<<20)
	var attempts []apilog.APIAttemptRecord
	var settlement apilog.APIAttemptGroupSettlement
	for {
		record, err := decoder.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("decode canonical API log: %v", err)
		}
		switch record := record.(type) {
		case apilog.APIAttemptRecord:
			attempts = append(attempts, record)
		case apilog.APIAttemptGroupSettlement:
			settlement = record
		}
	}
	if len(attempts) != 2 {
		t.Fatalf("attempts = %d, want 2: %+v", len(attempts), attempts)
	}
	if attempts[0].AttemptGroupID != groupID || attempts[1].AttemptGroupID != groupID ||
		attempts[0].AttemptIndex != 1 || attempts[1].AttemptIndex != 2 ||
		attempts[0].Request.HistoryMode != string(llm.HistoryModeResponsesDelta) ||
		attempts[1].Request.HistoryMode != string(llm.HistoryModeFullHistoryFallback) ||
		attempts[0].Outcome != apilog.AttemptProviderReject || attempts[1].Outcome != apilog.AttemptSuccess {
		t.Fatalf("canonical attempts = %+v", attempts)
	}
	if attempts[0].Response == nil || !strings.Contains(attempts[0].Response.Body.Data, "wire_response_sentinel") ||
		!strings.Contains(attempts[0].Request.Body.Data, `"stream":true`) {
		t.Fatalf("canonical wire evidence missing: %+v", attempts[0])
	}
	if settlement.AttemptGroupID != groupID || settlement.FinalAttemptID != attempts[1].AttemptID || settlement.FinalAttemptCount != 2 {
		t.Fatalf("settlement = %+v", settlement)
	}
	// The turn records the wire protocol of the dispatch that answered it,
	// read back from the attempt group the retry settled.
	if assistant.ResponseProtocol != registry.ProtocolOpenAIResponses {
		t.Fatalf("assistant ResponseProtocol = %q, want %q", assistant.ResponseProtocol, registry.ProtocolOpenAIResponses)
	}
}

// phase9PlanningOpenAIAdapter dispatches through a second registry client —
// the transport is the real Responses protocol — while restating the plan's
// fingerprints as the phase-4d fixture anchors carry them, so the anchor the
// test plants is the one the session selects.
type phase9PlanningOpenAIAdapter struct {
	inner *llm.Client
}

func (a *phase9PlanningOpenAIAdapter) Name() string { return "openai" }

func (a *phase9PlanningOpenAIAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	return a.inner.Complete(ctx, req)
}

func (a *phase9PlanningOpenAIAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	return a.inner.Stream(ctx, req)
}

func (a *phase9PlanningOpenAIAdapter) PlanResponsesContinuation(req llm.Request) (llm.ResponsesContinuationPlan, error) {
	plan, err := a.inner.PlanResponsesContinuation(context.Background(), req)
	if err != nil {
		return plan, err
	}
	fixture := phase4DIContinuationPlan(req)
	plan.RequestFingerprint = fixture.RequestFingerprint
	plan.StorageScopeFingerprint = fixture.StorageScopeFingerprint
	plan.StoragePolicyLabel = fixture.StoragePolicyLabel
	plan.ContinuationStorageAllowed = fixture.ContinuationStorageAllowed
	return plan, nil
}

func TestSession_OpenAIResponsesContinuationOffUsesFullHistory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	decision := llm.DecideResponsesContinuation(
		llm.ResponsesContinuationOff,
		llm.ResponsesContinuationSupportFor(
			llm.DefaultResponsesContinuationSupportRegistry(),
			llm.ResponsesEndpointFamilyOpenAIPublic,
		),
	)
	if decision.HistoryMode != llm.HistoryModeFullHistory {
		t.Fatalf("default registry decision = %+v, want full_history", decision)
	}

	url, recorded := recordContinuationRequests(t, func(w http.ResponseWriter, _ int, _ []byte) {
		writeContinuationAnswer(t, w, "resp_new", "call_done", "continued with full history")
	})
	client := registryClientAt(t, dir, map[string]registry.Provider{"openai": openaiInstance(url)}, []string{"openai"})
	sess := newResponsesSession(t, client, resolveClientProfile(t, client, "openai/gpt-5.4"), SessionConfig{
		StateDir:                    dir,
		OpenAIResponsesContinuation: "off",
		testOnly:                    testConfig{metaFS: afero.NewMemMapFs()},
	})
	defer sess.Close()

	sess.history = append(sess.history,
		schema.Turn{
			Kind:       schema.TurnUserInput,
			Message:    llm.User("earlier user marker"),
			Timestamp:  time.Now().UTC().Add(-time.Minute),
			ResponseID: "resp_existing_user_field_ignored",
		},
		schema.Turn{
			Kind:       schema.TurnAssistant,
			Message:    llm.Assistant("earlier assistant marker"),
			Timestamp:  time.Now().UTC().Add(-time.Minute),
			ResponseID: "resp_existing_anchor",
		},
	)

	eventsDone := make(chan struct{})
	go func() {
		defer close(eventsDone)
		for range sess.Events() {
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	got, err := sess.ProcessInput(ctx, "new user marker", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !strings.Contains(got, "continued with full history") {
		t.Fatalf("ProcessInput output = %q, want server text", got)
	}

	sess.Close()
	<-eventsDone

	bodies := recorded()
	if len(bodies) != 1 {
		t.Fatalf("OpenAI Responses request count = %d, want 1", len(bodies))
	}

	req := decodeResponsesRequest(t, bodies[0])
	if _, ok := req["previous_response_id"]; ok {
		t.Fatalf("off mode must not send previous_response_id: %s", string(bodies[0]))
	}
	if gotStore, ok := req["store"].(bool); !ok || gotStore {
		t.Fatalf("off mode request store = %#v, want explicit false", req["store"])
	}

	input := responsesInputItems(t, req)
	for _, marker := range []string{"earlier user marker", "earlier assistant marker", "new user marker"} {
		if !responsesInputContainsText(input, marker) {
			t.Fatalf("full-history request missing %q in input: %#v", marker, input)
		}
	}
}

// TestSession_OpenAIResponsesContinuationRegistryClientV2AnchorCutover drives
// the real registry client and planner over loopback SSE: the first turn
// creates a genuine v3 anchor, and a stored anchor whose only change is the v2
// request-fingerprint prefix then cannot continue the session. The next turn
// resends full history and re-anchors on the new v3 response, and the following
// turn continues from that fresh anchor. The v3 control keeps the created
// anchor and continues immediately, so the prefix alone is what the cut-over
// rejects.
func TestSession_OpenAIResponsesContinuationRegistryClientV2AnchorCutover(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		storedPrefixIsV2 bool
	}{
		{"v2 stored prefix resends full history then re-anchors", true},
		{"v3 control continues from the created anchor", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			url, recorded := recordContinuationRequests(t, func(w http.ResponseWriter, n int, _ []byte) {
				writeContinuationAnswer(t, w, fmt.Sprintf("resp_v3_%d", n), fmt.Sprintf("call_done_%d", n), "real openai turn done")
			})
			client := registryClientAt(t, dir, map[string]registry.Provider{"openai": openaiInstance(url)}, []string{"openai"})
			cfg := responsesContinuationConfig(dir)
			cfg.testOnly.metaFS = afero.NewMemMapFs()
			sess := newResponsesSession(t, client, resolveClientProfile(t, client, "openai/gpt-5.4"), cfg)
			defer sess.Close()
			drainEvents(sess)

			ctx := tripwireCtx(t)
			if _, err := sess.ProcessInput(ctx, "real openai first user marker", nil); err != nil {
				t.Fatalf("first ProcessInput: %v", err)
			}

			anchor := latestAssistantTurn(t, sess)
			if !strings.HasPrefix(anchor.ResponseRequestFingerprint, "cont-req-v3:") || anchor.ResponseID != "resp_v3_1" {
				t.Fatalf("created anchor = %+v, want the real v3 fingerprint and resp_v3_1", anchor)
			}
			if tc.storedPrefixIsV2 {
				sess.mu.Lock()
				for i := range slices.Backward(sess.history) {
					if sess.history[i].Kind == schema.TurnAssistant {
						sess.history[i].ResponseRequestFingerprint = "cont-req-v2:" + strings.TrimPrefix(sess.history[i].ResponseRequestFingerprint, "cont-req-v3:")
						break
					}
				}
				sess.mu.Unlock()
			}

			if _, err := sess.ProcessInput(ctx, "real openai second user marker", nil); err != nil {
				t.Fatalf("second ProcessInput: %v", err)
			}
			if tc.storedPrefixIsV2 {
				if _, err := sess.ProcessInput(ctx, "real openai third user marker", nil); err != nil {
					t.Fatalf("third ProcessInput: %v", err)
				}
			}

			bodies := recorded()
			wantRequests := 2
			if tc.storedPrefixIsV2 {
				wantRequests = 3
			}
			if len(bodies) != wantRequests {
				t.Fatalf("OpenAI Responses request count = %d, want %d", len(bodies), wantRequests)
			}

			second := decodeResponsesRequest(t, bodies[1])
			secondInput := responsesInputItems(t, second)
			if tc.storedPrefixIsV2 {
				if _, ok := second["previous_response_id"]; ok {
					t.Fatalf("v2-prefixed anchor must not send previous_response_id: %s", string(bodies[1]))
				}
				if gotStore, ok := second["store"].(bool); !ok || !gotStore {
					t.Fatalf("fallback-capable full-history request store = %#v, want continuation-owned true: %s", second["store"], string(bodies[1]))
				}
				for _, marker := range []string{"real openai first user marker", "real openai second user marker"} {
					if !responsesInputContainsText(secondInput, marker) {
						t.Fatalf("full-history request missing %q in input: %#v", marker, secondInput)
					}
				}
				third := decodeResponsesRequest(t, bodies[2])
				if third["previous_response_id"] != "resp_v3_2" {
					t.Fatalf("third request previous_response_id = %#v, want resp_v3_2 re-anchored on the fresh response: %s", third["previous_response_id"], string(bodies[2]))
				}
				return
			}
			if second["previous_response_id"] != "resp_v3_1" {
				t.Fatalf("v3 control previous_response_id = %#v, want resp_v3_1: %s", second["previous_response_id"], string(bodies[1]))
			}
			if responsesInputContainsText(secondInput, "real openai first user marker") {
				t.Fatalf("v3 control delta replayed pre-anchor text: %#v", secondInput)
			}
		})
	}
}

func recordContinuationRequests(t *testing.T, respond func(http.ResponseWriter, int, []byte)) (string, func() [][]byte) {
	t.Helper()
	var mu sync.Mutex
	var requestBodies [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/responses" {
			http.NotFound(w, r)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		mu.Lock()
		requestBodies = append(requestBodies, append([]byte(nil), body...))
		n := len(requestBodies)
		mu.Unlock()
		respond(w, n, body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() [][]byte {
		mu.Lock()
		defer mu.Unlock()
		return append([][]byte(nil), requestBodies...)
	}
}

func writeContinuationAnswer(t *testing.T, w http.ResponseWriter, responseID, callID, content string) {
	t.Helper()
	w.Header().Set("Content-Type", "text/event-stream")
	flusher, _ := w.(http.Flusher)
	args := mustJSON(t, map[string]any{
		"content": content,
		"next":    "send_and_end_turn",
		"output": map[string]any{
			"message":   "",
			"data":      map[string]any{},
			"artifacts": []string{},
		},
	})
	writeResponsesFunctionCall(t, w, flusher, responseID, callID, "communicate", args)
}

func responsesInputContainsText(items []any, want string) bool {
	for _, itemAny := range items {
		item, ok := itemAny.(map[string]any)
		if !ok {
			continue
		}
		content, ok := item["content"].([]any)
		if !ok {
			continue
		}
		for _, partAny := range content {
			part, ok := partAny.(map[string]any)
			if !ok {
				continue
			}
			if text, ok := part["text"].(string); ok && strings.Contains(text, want) {
				return true
			}
		}
	}
	return false
}

func TestSession_OpenAIResponsesContinuationPhase12PublicLiveProof(t *testing.T) {
	if os.Getenv("EVENER_OPENAI_RESPONSES_PHASE12_E2E") != "1" {
		t.Skip("set EVENER_OPENAI_RESPONSES_PHASE12_E2E=1 to run live public OpenAI Responses continuation proof")
	}
	if strings.TrimSpace(os.Getenv("OPENAI_API_KEY")) == "" {
		t.Skip("OPENAI_API_KEY is required for public OpenAI phase 12 proof")
	}

	model := strings.TrimSpace(os.Getenv("EVENER_OPENAI_RESPONSES_PHASE12_MODEL"))
	if model == "" {
		model = "gpt-5.2"
	}

	stateDir := t.TempDir()
	apiLogger, err := llm.NewSessionAPILogger(stateDir)
	if err != nil {
		t.Fatalf("NewSessionAPILogger: %v", err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = apiLogger.Close()
		}
	})

	r, err := registry.Load(registry.WithStateRoot(stateDir))
	if err != nil {
		t.Fatalf("registry.Load: %v", err)
	}
	capture := &phase12RequestRecorder{}
	client := llm.NewClient(llm.WithRegistry(r), llm.WithClientStateDir(stateDir))
	client.Use(apiLogger, capture)

	runID := strings.ToLower(ulid.Make().String())
	priorMarker := "phase12-prior-" + runID
	currentMarker := "phase12-current-" + runID

	sess, err := NewSession(client, NewOpenAIProfile(model), execenv.NewLocalExecutionEnvironment(stateDir), SessionConfig{
		StateDir:                    stateDir,
		OpenAIResponsesContinuation: "auto",
		testOnly: testConfig{
			responsesContinuationSupportRegistry: map[llm.ResponsesEndpointFamily]llm.ResponsesContinuationSupport{
				llm.ResponsesEndpointFamilyOpenAIPublic: {
					EndpointFamily:        llm.ResponsesEndpointFamilyOpenAIPublic,
					StorageShapeProven:    true,
					ProductionPathProven:  true,
					Enabled:               true,
					MaxAnchorAgeSeconds:   3600,
					StorageShapeProofID:   "2026-06-24-responses-continuation-phase-0b",
					ProductionPathProofID: "2026-06-24-responses-continuation-phase-12a-public-live-harness",
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainSessionEvents(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "Reply exactly: anchor ok. Marker: "+priorMarker, nil); err != nil {
		t.Fatalf("anchor ProcessInput: %v", err)
	}
	if _, err := sess.ProcessInput(ctx, "Reply exactly: delta ok. Marker: "+currentMarker, nil); err != nil {
		t.Fatalf("delta ProcessInput: %v", err)
	}

	deltaReq, ok := capture.firstRequestWithHistoryMode(llm.HistoryModeResponsesDelta)
	if !ok {
		t.Fatalf("captured requests did not include responses_delta: requests=%+v assistant_metadata=%+v", capture.requestSummaries(), phase12AssistantMetadataSummaries(sess.history))
	}
	if strings.TrimSpace(deltaReq.PreviousResponseID) == "" {
		t.Fatal("delta request missing PreviousResponseID")
	}
	if deltaReq.Continuation == nil || strings.TrimSpace(deltaReq.Continuation.PreviousResponseIDHash) == "" {
		t.Fatalf("delta request missing PreviousResponseIDHash: %+v", deltaReq.Continuation)
	}
	if deltaReq.FullHistoryInputTokensEstimate <= 0 {
		t.Fatalf("FullHistoryInputTokensEstimate = %d, want positive", deltaReq.FullHistoryInputTokensEstimate)
	}
	if requestMessagesContainText(deltaReq.Messages, priorMarker) {
		t.Fatalf("delta request messages include prior marker: %+v", deltaReq.Messages)
	}

	// The full-history twin the delta was cut from: the session keeps it in
	// its own call frame, never on the request, so rebuild it here from the
	// history as it stood when the delta round was planned — the delta's own
	// system prefix plus every turn up to the last user input.
	fullHistory := modelinput.ContinuationDeltaMessages(deltaReq.Messages, phase12HistoryThroughLastUserInput(sess.history))
	if !requestMessagesContainText(fullHistory, priorMarker) ||
		!requestMessagesContainText(fullHistory, currentMarker) {
		t.Fatalf("rebuilt full history missing proof markers: %+v", fullHistory)
	}

	store := true
	shadowReq := deltaReq
	shadowReq.Messages = fullHistory
	shadowReq.PreviousResponseID = ""
	shadowReq.HistoryMode = llm.HistoryModeFullHistory
	shadowReq.Continuation = nil
	shadowReq.Store = &store
	shadowReq.ContinuationDiagnostic = "phase12_full_history_shadow"
	shadowSessionID := "phase12-shadow-" + runID
	if _, err := client.Complete(llm.WithAPILogContext(ctx, shadowSessionID), shadowReq); err != nil {
		t.Fatalf("full-history shadow request: %v", err)
	}

	invalidReq := llm.Request{
		Provider:           "openai",
		Model:              model,
		Messages:           []llm.Message{llm.User("This invalid anchor request should fail clearly.")},
		PreviousResponseID: "resp_evener_invalid_" + runID,
		Store:              &store,
	}
	if _, err := client.Complete(ctx, invalidReq); err == nil {
		t.Fatal("invalid previous_response_id was accepted")
	}

	transcriptPath := sess.TranscriptPath()
	sess.Close()
	if err := apiLogger.Close(); err != nil {
		t.Fatalf("API logger Close: %v", err)
	}
	closed = true

	transcriptData, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath, "")
	if err != nil {
		t.Fatalf("read semantic transcript: %v", err)
	}
	var deltaAssistant schema.Turn
	for _, entry := range transcriptData.Entries {
		if entry.Turn.Kind == schema.TurnAssistant {
			deltaAssistant = entry.Turn
		}
	}
	if deltaAssistant.AttemptGroupID == "" {
		t.Fatalf("persisted delta assistant missing attempt group: assistant_metadata=%+v", phase12AssistantMetadataSummaries(sess.history))
	}

	transcriptBytes, err := os.ReadFile(transcriptPath)
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	if strings.Contains(string(transcriptBytes), `"kind":"api_call"`) || strings.Contains(string(transcriptBytes), `"previous_response_id"`) {
		t.Fatalf("semantic transcript contains provider wire evidence: %s", transcriptBytes)
	}

	sessionAPIPath := filepath.Join(stateDir, schema.SessionsSubdir, sess.id+".api.jsonl")
	sessionAttempts, sessionSettlements := phase12ReadCanonicalAPILog(t, sessionAPIPath)
	deltaAttempt := phase12FindCanonicalAttempt(t, sessionAttempts, llm.HistoryModeResponsesDelta)
	if deltaAttempt.AttemptGroupID != deltaAssistant.AttemptGroupID {
		t.Fatalf("delta API attempt group = %q, assistant group = %q", deltaAttempt.AttemptGroupID, deltaAssistant.AttemptGroupID)
	}
	deltaSettlement := phase12FindCanonicalSettlement(t, sessionSettlements, deltaAttempt.AttemptGroupID)
	if deltaSettlement.FinalAttemptID != deltaAttempt.AttemptID ||
		deltaSettlement.Outcome != apilog.AttemptSuccess {
		t.Fatalf("delta settlement = %+v, attempt = %+v", deltaSettlement, deltaAttempt)
	}

	shadowAPIPath := filepath.Join(stateDir, schema.SessionsSubdir, shadowSessionID+".api.jsonl")
	shadowAttempts, _ := phase12ReadCanonicalAPILog(t, shadowAPIPath)
	shadowAttempt := phase12FindCanonicalAttempt(t, shadowAttempts, llm.HistoryModeFullHistory)

	deltaBody := phase12CanonicalRequestBody(t, deltaAttempt)
	shadowBody := phase12CanonicalRequestBody(t, shadowAttempt)
	if !strings.Contains(string(deltaBody), `"previous_response_id"`) {
		t.Fatalf("delta canonical request missing previous_response_id: %s", deltaBody)
	}
	if strings.Contains(string(deltaBody), priorMarker) {
		t.Fatalf("delta canonical request included prior marker: %s", deltaBody)
	}
	if !strings.Contains(string(deltaBody), currentMarker) {
		t.Fatalf("delta canonical request missing current marker: %s", deltaBody)
	}
	if !strings.Contains(string(shadowBody), priorMarker) || !strings.Contains(string(shadowBody), currentMarker) {
		t.Fatalf("full-history shadow canonical request missing proof markers: %s", shadowBody)
	}
	if len(deltaBody) >= len(shadowBody) {
		t.Fatalf("delta canonical request bytes = %d, want smaller than full-history shadow bytes %d", len(deltaBody), len(shadowBody))
	}
	if deltaAttempt.Response == nil {
		t.Fatalf("delta canonical attempt has no response: %+v", deltaAttempt)
	}
	deltaResponseBody, err := apilog.DecodeBody(deltaAttempt.Response.Body)
	if err != nil {
		t.Fatalf("decode delta canonical response body: %v", err)
	}
	if len(deltaResponseBody) == 0 {
		t.Fatal("delta canonical response body is empty")
	}
	providerInputTokens := "unknown"
	if tokens := deltaAttempt.Response.Usage.InputTokens; tokens != nil {
		providerInputTokens = strconv.Itoa(*tokens)
	}

	omittedInputItemBytes := phase12OmittedInputItemBytes(t, shadowBody, deltaBody)
	continuationOverheadBytes := phase12ContinuationOverheadBytes(t, deltaBody)
	netBodyByteSaving := len(shadowBody) - len(deltaBody)
	if omittedInputItemBytes <= continuationOverheadBytes {
		t.Fatalf("omitted input item bytes = %d, want greater than continuation overhead bytes %d", omittedInputItemBytes, continuationOverheadBytes)
	}
	t.Logf("phase12_public_live model=%s delta_bytes=%d full_history_shadow_bytes=%d omitted_input_item_bytes=%d continuation_overhead_bytes=%d net_body_byte_saving=%d provider_input_tokens=%s full_history_shadow_tokens=%d",
		model,
		len(deltaBody),
		len(shadowBody),
		omittedInputItemBytes,
		continuationOverheadBytes,
		netBodyByteSaving,
		providerInputTokens,
		deltaReq.FullHistoryInputTokensEstimate,
	)
}

// phase12RequestRecorder is middleware that records every shaped request the
// client dispatches, which is where the continuation evidence rides.
type phase12RequestRecorder struct {
	mu   sync.Mutex
	reqs []llm.Request
}

func (a *phase12RequestRecorder) WrapComplete(next llm.CompleteFunc) llm.CompleteFunc {
	return func(ctx context.Context, req llm.Request) (llm.Response, error) {
		a.record(req)
		return next(ctx, req)
	}
}

func (a *phase12RequestRecorder) WrapStream(next llm.StreamFunc) llm.StreamFunc {
	return func(ctx context.Context, req llm.Request) (llm.Stream, error) {
		a.record(req)
		return next(ctx, req)
	}
}

func (a *phase12RequestRecorder) record(req llm.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reqs = append(a.reqs, phase12CloneRequest(req))
}

func (a *phase12RequestRecorder) firstRequestWithHistoryMode(mode llm.HistoryMode) (llm.Request, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, req := range a.reqs {
		if req.HistoryMode == mode {
			return phase12CloneRequest(req), true
		}
	}
	return llm.Request{}, false
}

func (a *phase12RequestRecorder) requestSummaries() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	summaries := make([]string, 0, len(a.reqs))
	for _, req := range a.reqs {
		diag := req.ContinuationDiagnostic
		if diag == "" && req.Continuation != nil {
			diag = req.Continuation.EndpointFamily + "/" + req.Continuation.StoragePolicyLabel
		}
		summaries = append(summaries, string(req.HistoryMode)+":"+diag)
	}
	return summaries
}

// phase12HistoryThroughLastUserInput is the session history as it stood when
// the delta round was planned: everything up to and including the newest user
// input, without the assistant turn that round produced.
func phase12HistoryThroughLastUserInput(history []schema.Turn) []schema.Turn {
	for i := range slices.Backward(history) {
		if history[i].Kind == schema.TurnUserInput {
			return history[:i+1]
		}
	}
	return history
}

func phase12CloneRequest(req llm.Request) llm.Request {
	out := req
	out.Messages = append([]llm.Message(nil), req.Messages...)
	if req.Store != nil {
		store := *req.Store
		out.Store = &store
	}
	return out
}

func phase12AssistantMetadataSummaries(history []schema.Turn) []string {
	summaries := []string{}
	for _, turn := range history {
		if turn.Kind != schema.TurnAssistant {
			continue
		}
		summaries = append(summaries,
			"attempt_group="+phase12EmptyMarker(turn.AttemptGroupID)+
				" response_hash="+phase12EmptyMarker(turn.ResponseIDHash)+
				" endpoint="+phase12EmptyMarker(turn.ResponseEndpoint)+
				" request_fp="+phase12EmptyMarker(turn.ResponseRequestFingerprint)+
				" storage_fp="+phase12EmptyMarker(turn.ResponseStorageScopeFingerprint)+
				" context="+phase12EmptyMarker(turn.ResponseContextMarker)+
				" request_model="+phase12EmptyMarker(turn.ResponseRequestModel),
		)
	}
	return summaries
}

func phase12EmptyMarker(value string) string {
	if strings.TrimSpace(value) == "" {
		return "<empty>"
	}
	return value
}

func phase12ReadCanonicalAPILog(t *testing.T, path string) ([]apilog.APIAttemptRecord, []apilog.APIAttemptGroupSettlement) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open canonical API log %q: %v", path, err)
	}
	defer f.Close() //nolint:errcheck

	var attempts []apilog.APIAttemptRecord
	var settlements []apilog.APIAttemptGroupSettlement
	decoder := apilog.NewDecoder(f, 64<<20)
	for {
		record, err := decoder.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("decode canonical API log %q: %v", path, err)
		}
		switch record := record.(type) {
		case apilog.APIAttemptRecord:
			attempts = append(attempts, record)
		case apilog.APIAttemptGroupSettlement:
			settlements = append(settlements, record)
		}
	}
	return attempts, settlements
}

func phase12FindCanonicalAttempt(t *testing.T, attempts []apilog.APIAttemptRecord, mode llm.HistoryMode) apilog.APIAttemptRecord {
	t.Helper()
	for _, a := range slices.Backward(attempts) {
		if a.Request.HistoryMode == string(mode) && a.Outcome == apilog.AttemptSuccess {
			return a
		}
	}
	t.Fatalf("canonical API log has no successful request for history mode %q; attempts=%+v", mode, attempts)
	return apilog.APIAttemptRecord{}
}

func phase12FindCanonicalSettlement(t *testing.T, settlements []apilog.APIAttemptGroupSettlement, groupID string) apilog.APIAttemptGroupSettlement {
	t.Helper()
	for _, settlement := range settlements {
		if settlement.AttemptGroupID == groupID {
			return settlement
		}
	}
	t.Fatalf("canonical API log has no settlement for group %q; settlements=%+v", groupID, settlements)
	return apilog.APIAttemptGroupSettlement{}
}

func phase12CanonicalRequestBody(t *testing.T, attempt apilog.APIAttemptRecord) []byte {
	t.Helper()
	body, err := apilog.DecodeBody(attempt.Request.Body)
	if err != nil {
		t.Fatalf("decode canonical request body for attempt %q: %v", attempt.AttemptID, err)
	}
	return body
}

func phase12OmittedInputItemBytes(t *testing.T, fullHistoryBody, deltaBody []byte) int {
	t.Helper()
	deltaItems := map[string]int{}
	for _, item := range phase12InputItemJSON(t, deltaBody) {
		deltaItems[item]++
	}
	total := 0
	for _, item := range phase12InputItemJSON(t, fullHistoryBody) {
		if deltaItems[item] > 0 {
			deltaItems[item]--
			continue
		}
		total += len(item)
	}
	return total
}

func phase12InputItemJSON(t *testing.T, body []byte) []string {
	t.Helper()
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatalf("parse request body: %v", err)
	}
	items, ok := raw["input"].([]any)
	if !ok {
		t.Fatalf("request body input is not an array: %#v", raw["input"])
	}
	encoded := make([]string, 0, len(items))
	for _, item := range items {
		b, err := json.Marshal(item)
		if err != nil {
			t.Fatalf("marshal input item: %v", err)
		}
		encoded = append(encoded, string(b))
	}
	return encoded
}

func phase12ContinuationOverheadBytes(t *testing.T, body []byte) int {
	t.Helper()
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		t.Fatalf("parse request body: %v", err)
	}
	if _, ok := raw["previous_response_id"]; !ok {
		t.Fatalf("request body missing previous_response_id")
	}
	withContinuation, err := json.Marshal(raw)
	if err != nil {
		t.Fatalf("marshal request body with continuation: %v", err)
	}
	delete(raw, "previous_response_id")
	withoutContinuation, err := json.Marshal(raw)
	if err != nil {
		t.Fatalf("marshal request body without continuation: %v", err)
	}
	return len(withContinuation) - len(withoutContinuation)
}

// ── OpenAI prompt cache defaults ─────────────────────────────────────────────

func TestOpenAIPromptCacheDefaults_RequestCapture(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	c.Register(f)

	sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("gpt-5.5")), withDir(dir), withConfig(SessionConfig{}))
	_, err := sess.ProcessInput(context.Background(), "run", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	reqs := f.Requests()
	if len(reqs) == 0 {
		t.Fatal("requests: got 0 want at least 1")
	}
	req := reqs[0]
	if got, want := req.PromptCacheKey, "evener-session-"+sess.ID(); got != want {
		t.Fatalf("PromptCacheKey = %q, want %q", got, want)
	}
	if got, want := req.PromptCacheRetention, "24h"; got != want {
		t.Fatalf("PromptCacheRetention = %q, want %q", got, want)
	}
}

// TestOpenAIPromptCacheDefaults_FallbackRowDropsRetentionKeepsKey pins the two
// independent Fields gates (spec §7.5): the session puts both prompt-cache
// fields on every request and llm.ShapeRequest keeps whichever the resolved
// row sends. gpt-4o-mini's row carries prompt_cache_key but not
// prompt_cache_retention, so the fallback attempt keeps the session's cache
// key and loses the 24h retention.
func TestOpenAIPromptCacheDefaults_FallbackRowDropsRetentionKeepsKey(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	permErr := llm.ErrorFromHTTPStatus("openai", 403, "denied", nil, nil)
	f := &agenttest.ModelTrackingAdapter{
		Provider: "openai",
		Respond: func(req llm.Request) (llm.Response, error) {
			switch req.Model {
			case "gpt-5.5":
				return llm.Response{}, permErr
			case "gpt-4o-mini":
				return agenttest.FinalResponse("fallback answered"), nil
			default:
				t.Fatalf("unexpected model %q", req.Model)
				return llm.Response{}, nil
			}
		},
	}
	c.Register(f)

	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.5"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		LLMRetryPolicy: &policy,
		ModelFallbacks: []string{"gpt-4o-mini"},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()
	drainSessionEvents(sess)

	if _, err := sess.ProcessInput(context.Background(), "run", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	reqs := f.Requests()
	if len(reqs) != 2 {
		t.Fatalf("requests: got %d want 2", len(reqs))
	}
	if got, want := reqs[0].PromptCacheRetention, "24h"; got != want {
		t.Fatalf("primary PromptCacheRetention = %q, want %q", got, want)
	}
	if got := reqs[1].PromptCacheRetention; got != "" {
		t.Fatalf("fallback PromptCacheRetention = %q, want empty", got)
	}
	if got, want := reqs[1].PromptCacheKey, "evener-session-"+sess.ID(); got != want {
		t.Fatalf("fallback PromptCacheKey = %q, want %q", got, want)
	}
}

func TestOpenAIPromptCacheDefaults_PreserveExplicitRequestValues(t *testing.T) {
	t.Parallel()
	sess := &Session{id: "session-123", profile: NewOpenAIProfile("gpt-5.5")}
	req := llm.Request{
		Model:                "gpt-5.5",
		Provider:             "openai",
		PromptCacheKey:       "explicit-key",
		PromptCacheRetention: "1h",
	}

	sess.applyModelRequestMetadata(&req)

	if got, want := req.PromptCacheKey, "explicit-key"; got != want {
		t.Fatalf("PromptCacheKey = %q, want %q", got, want)
	}
	if got, want := req.PromptCacheRetention, "1h"; got != want {
		t.Fatalf("PromptCacheRetention = %q, want %q", got, want)
	}
}

// TestPromptCacheDefaults_StampedForRenamedInstance pins that the session
// stamps the prompt-cache fields from its session id alone: a renamed OpenAI
// instance (id "work") is no more or less eligible than any other, because
// eligibility is the resolved row's decision at dispatch.
func TestPromptCacheDefaults_StampedForRenamedInstance(t *testing.T) {
	t.Parallel()
	renamedProfile := namedOpenAIInstanceProfile("work", "gpt-5.5")
	sess := &Session{id: "sess-abc", profile: renamedProfile}
	req := llm.Request{Model: "gpt-5.5", Provider: renamedProfile.ID()}

	sess.applyModelRequestMetadata(&req)

	if got, want := req.PromptCacheKey, "evener-session-sess-abc"; got != want {
		t.Fatalf("PromptCacheKey = %q, want %q", got, want)
	}
	if got, want := req.PromptCacheRetention, "24h"; got != want {
		t.Fatalf("PromptCacheRetention = %q, want %q", got, want)
	}
}

// TestPromptCacheDefaults_AnthropicRowDropsBothFields is the absence half of
// the two Fields gates: the anthropic row sends neither prompt_cache_key nor
// prompt_cache_retention, so llm.ShapeRequest strips both before the request
// reaches the endpoint — even though the session stamped them.
func TestPromptCacheDefaults_AnthropicRowDropsBothFields(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	f := newFakeAdapter("anthropic", func(req llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	c.Register(f)

	sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-opus-4-6")), withDir(dir), withConfig(SessionConfig{}))
	if _, err := sess.ProcessInput(context.Background(), "run", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	reqs := f.Requests()
	if len(reqs) == 0 {
		t.Fatal("requests: got 0 want at least 1")
	}
	if got := reqs[0].PromptCacheKey; got != "" {
		t.Fatalf("PromptCacheKey = %q, want empty — the anthropic row does not send it", got)
	}
	if got := reqs[0].PromptCacheRetention; got != "" {
		t.Fatalf("PromptCacheRetention = %q, want empty — the anthropic row does not send it", got)
	}
}

// ── Responses continuation eligibility ───────────────────────────────────────

// Path 4 of #6734: a Responses full-history request planned before /compact
// publishes a new boundary lands with the boundary it was planned against. It
// must not anchor a delta that would omit the newly installed checkpoint.
func TestResponsesContinuationRejectsAPreFoldInFlightResponse(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	client.Register(&agenttest.FakeAdapter{
		Provider: "openai",
		PlanResponsesContinuationFunc: func(req llm.Request) (llm.ResponsesContinuationPlan, error) {
			return phase4DIContinuationPlan(req), nil
		},
	})
	sess := newPhase9ContinuationSession(t, t.TempDir(), client)
	t.Cleanup(sess.Close)
	preFold := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("before the fold")),
		phase9MatchingAnchor("resp_in_flight"),
	}
	req := llm.Request{
		Provider: "openai",
		Model:    "gpt-5.4",
		Messages: []llm.Message{llm.System("system"), llm.User("in flight")},
	}
	planned, _, _ := sess.planResponsesContinuation(context.Background(), sess.currentProfile(), sess.priceRoundRoute(sess.currentProfile(), req), req, preFold, false, false)
	if planned.Continuation == nil {
		t.Fatalf("planned request carries no continuation metadata: %+v", planned)
	}
	if got := planned.Continuation.ContextBoundary; got != "none" {
		t.Fatalf("planned against a history with no boundary; recorded %q", got)
	}

	// The folded response lands after /compact installed a summary.
	landed := phase9MatchingAnchor("resp_in_flight")
	landed.ResponseContextBoundary = planned.Continuation.ContextBoundary
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("before the fold")),
		phase9MatchingAnchor("resp_older"),
		schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]\nfresh checkpoint")),
		schema.NewTurn(schema.TurnUserInput, llm.User("after the fold")),
		landed,
		schema.NewTurn(schema.TurnUserInput, llm.User("next")),
	}
	_, decision := modelinput.SelectContinuationAnchor(false, history)
	if decision.HistoryMode != llm.HistoryModeFullHistory || decision.Reason != "continuation_anchor_boundary_stale" {
		t.Fatalf("decision = %+v, want full history from a stale boundary", decision)
	}
}

func TestResponsesContinuationAnchorCandidateUsesRestoredActiveBoundary(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stateDir := t.TempDir()
	client := llm.NewClient()
	meta := schema.SessionMeta{
		ID:        "01JRESPONSES4B",
		ProfileID: "openai",
		Model:     "gpt-5.4",
		Config:    schema.ConfigSnapshot{MaxToolRoundsPerInput: 200},
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: dir},
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}

	restoredHistory := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("pre-restore user")),
		responsesContinuationEligibleAssistantTurn("resp_before_restore_boundary"),
		schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]\nrestored state")),
		schema.NewTurn(schema.TurnUserInput, llm.User("post-restore user")),
	}
	transcripttest.SeedTranscript(t, stateDir, meta, restoredHistory...)

	sess, err := RestoreSessionFromMetaWithConfig(
		client,
		NewOpenAIProfile("gpt-5.4"),
		execenv.NewLocalExecutionEnvironment(dir),
		meta,
		RestoreSessionConfig{
			StateDir: stateDir,
		},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer sess.Close()

	_, decision := modelinput.SelectContinuationAnchor(sess.cfg.SystemPromptAsUser, sess.history)
	if decision.HistoryMode != llm.HistoryModeFullHistory ||
		decision.Reason != "continuation_no_active_anchor" {
		t.Fatalf("decision = %+v", decision)
	}
}

func responsesContinuationEligibleAssistantTurn(responseID string) schema.Turn {
	turn := schema.NewTurn(schema.TurnAssistant, llm.Assistant("assistant"))
	turn.Timestamp = time.Date(2026, 6, 24, 12, 0, 0, 0, time.UTC)
	turn.ResponseID = responseID
	turn.ResponseIDHash = "cont-handle-v1:response_id:" + responseID
	turn.ResponseProvider = "openai"
	turn.ResponseModel = "gpt-5.4"
	turn.ResponseRequestModel = "gpt-5.4"
	turn.ResponseEndpoint = "https://api.openai.com/v1/responses"
	turn.ResponseStorageScopeFingerprint = "cont-scope-v1:storage_scope:" + responseID
	turn.ResponseRequestFingerprint = "cont-req-v1:" + responseID
	turn.ResponseContextMarker = "cont-ctx-v2"
	return turn
}

// planContinuationWithAnchor plans one Responses request over a history that
// holds a matching anchor followed by a new user turn, on a session whose
// scripted adapter plans every request as eligible for continuation.
func planContinuationWithAnchor(t *testing.T, sess *Session, stream bool) (llm.Request, llm.Request) {
	t.Helper()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("before")),
		phase9MatchingAnchor("resp_anchor"),
		schema.NewTurn(schema.TurnUserInput, llm.User("next")),
	}
	req := llm.Request{
		Provider: "openai",
		Model:    "gpt-5.4",
		Messages: []llm.Message{llm.System("system"), llm.User("before"), llm.Assistant("assistant"), llm.User("next")},
	}
	planned, _, _ := sess.planResponsesContinuation(context.Background(), sess.currentProfile(), sess.priceRoundRoute(sess.currentProfile(), req), req, history, stream, false)
	return req, planned
}

func newContinuationPlanningSession(t *testing.T) *Session {
	t.Helper()
	client := llm.NewClient()
	client.Register(&agenttest.FakeAdapter{
		Provider: "openai",
		PlanResponsesContinuationFunc: func(req llm.Request) (llm.ResponsesContinuationPlan, error) {
			return phase4DIContinuationPlan(req), nil
		},
	})
	sess := newPhase9ContinuationSession(t, t.TempDir(), client)
	t.Cleanup(sess.Close)
	return sess
}

// A disabled continuation key sends the whole conversation: the full-history
// request keeps every message the round built and names no anchor, while the
// same plan on the other stream mode still continues from the anchor.
func TestResponsesContinuationDisabledKeyKeepsEveryMessageInFullHistory(t *testing.T) {
	t.Parallel()
	sess := newContinuationPlanningSession(t)
	req, delta := planContinuationWithAnchor(t, sess, false)
	if delta.HistoryMode != llm.HistoryModeResponsesDelta || delta.PreviousResponseID != "resp_anchor" {
		t.Fatalf("fresh plan = mode %q previous %q, want a delta from the anchor", delta.HistoryMode, delta.PreviousResponseID)
	}
	if len(delta.Messages) >= len(req.Messages) {
		t.Fatalf("delta carries %d messages of %d, want only the turns after the anchor", len(delta.Messages), len(req.Messages))
	}

	sess.disableResponsesContinuationForRequest(delta, false)
	_, full := planContinuationWithAnchor(t, sess, false)
	if full.HistoryMode != llm.HistoryModeFullHistory || full.PreviousResponseID != "" {
		t.Fatalf("disabled plan = mode %q previous %q, want full history without an anchor", full.HistoryMode, full.PreviousResponseID)
	}
	if len(full.Messages) != len(req.Messages) {
		t.Fatalf("disabled plan carries %d messages, want all %d", len(full.Messages), len(req.Messages))
	}
	if full.Continuation == nil || full.Continuation.PreviousResponseIDHash != "" || full.Continuation.ContextMarker != "cont-ctx-v2" {
		t.Fatalf("disabled plan continuation = %+v, want current-marker metadata with no previous response", full.Continuation)
	}

	_, streamed := planContinuationWithAnchor(t, sess, true)
	if streamed.HistoryMode != llm.HistoryModeResponsesDelta {
		t.Fatalf("streaming plan mode = %q, want the disabled key to apply only to the non-streaming mode", streamed.HistoryMode)
	}
}

// A request that lacks any part of the continuation identity cannot be keyed,
// so disabling it records nothing and the next plan still continues.
func TestResponsesContinuationDisableIgnoresRequestsWithIncompleteIdentity(t *testing.T) {
	t.Parallel()
	sess := newContinuationPlanningSession(t)
	_, delta := planContinuationWithAnchor(t, sess, false)
	for name, req := range map[string]llm.Request{
		"no continuation metadata": {Provider: "openai", Model: "gpt-5.4"},
		"no storage scope": func() llm.Request {
			r := delta
			meta := *delta.Continuation
			meta.StorageScopeFingerprint = ""
			r.Continuation = &meta
			return r
		}(),
		"no model": func() llm.Request {
			r := delta
			r.Model = ""
			return r
		}(),
	} {
		sess.disableResponsesContinuationForRequest(req, false)
		if _, planned := planContinuationWithAnchor(t, sess, false); planned.HistoryMode != llm.HistoryModeResponsesDelta {
			t.Fatalf("%s: plan mode = %q after disabling an unkeyable request, want the delta untouched", name, planned.HistoryMode)
		}
		if got := len(sess.responsesContinuation); got != 0 {
			t.Fatalf("%s: %d disabled entries recorded for an unkeyable request, want none", name, got)
		}
	}
	sess.disableResponsesContinuationForRequest(delta, false)
	if got := len(sess.responsesContinuation); got != 1 {
		t.Fatalf("disabled entries = %d after disabling a keyable request, want 1", got)
	}
}

// Without an enabled support entry the plan skips the provider call and sends
// the request unchanged as full history.
func TestResponsesContinuationWithoutEnabledSupportUsesFullHistory(t *testing.T) {
	t.Parallel()
	var planCalls atomic.Int32
	client := llm.NewClient()
	client.Register(&agenttest.FakeAdapter{
		Provider: "openai",
		PlanResponsesContinuationFunc: func(req llm.Request) (llm.ResponsesContinuationPlan, error) {
			planCalls.Add(1)
			return phase4DIContinuationPlan(req), nil
		},
	})
	sess := newPhase9ContinuationSession(t, t.TempDir(), client)
	t.Cleanup(sess.Close)
	sess.cfg.testOnly.responsesContinuationSupportRegistry = map[llm.ResponsesEndpointFamily]llm.ResponsesContinuationSupport{}
	req, planned := planContinuationWithAnchor(t, sess, false)
	if planned.HistoryMode != llm.HistoryModeFullHistory || planned.PreviousResponseID != "" || planned.Continuation != nil {
		t.Fatalf("plan = mode %q previous %q continuation %+v, want plain full history", planned.HistoryMode, planned.PreviousResponseID, planned.Continuation)
	}
	if len(planned.Messages) != len(req.Messages) {
		t.Fatalf("plan carries %d messages, want all %d", len(planned.Messages), len(req.Messages))
	}
	if got := planCalls.Load(); got != 0 {
		t.Fatalf("provider was asked to plan %d times, want none without enabled support", got)
	}
}

// Each reason the provider cannot continue falls back to full history with the
// whole conversation and no anchor: a planning failure, an endpoint family the
// registry does not enable, a plan that forbids storage, and a history that
// changed while the plan was being made.
func TestResponsesContinuationPlanFallsBackToFullHistory(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		plan  func(llm.Request) (llm.ResponsesContinuationPlan, error)
		stale bool
	}{
		{name: "plan failure", plan: func(llm.Request) (llm.ResponsesContinuationPlan, error) {
			return llm.ResponsesContinuationPlan{}, errors.New("plan failure")
		}},
		{name: "endpoint family not enabled", plan: func(req llm.Request) (llm.ResponsesContinuationPlan, error) {
			plan := phase4DIContinuationPlan(req)
			plan.EndpointFamily = llm.ResponsesEndpointFamilyOpenAICodex
			return plan, nil
		}},
		{name: "storage not allowed", plan: func(req llm.Request) (llm.ResponsesContinuationPlan, error) {
			plan := phase4DIContinuationPlan(req)
			plan.ContinuationStorageAllowed = false
			plan.StoragePolicyLabel = llm.ResponsesStoragePolicyPublicOpenAIStore
			return plan, nil
		}},
		{name: "history changed during planning", plan: func(req llm.Request) (llm.ResponsesContinuationPlan, error) {
			return phase4DIContinuationPlan(req), nil
		}, stale: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := llm.NewClient()
			client.Register(&agenttest.FakeAdapter{Provider: "openai", PlanResponsesContinuationFunc: tc.plan})
			sess := newPhase9ContinuationSession(t, t.TempDir(), client)
			t.Cleanup(sess.Close)
			if tc.stale {
				sess.cfg.testOnly.responsesContinuationHistoryCurrentFunc = func(modelinput.ContinuationReservation, []schema.Turn) bool { return false }
			}
			req, planned := planContinuationWithAnchor(t, sess, false)
			if planned.HistoryMode != llm.HistoryModeFullHistory || planned.PreviousResponseID != "" {
				t.Fatalf("plan = mode %q previous %q, want full history without an anchor", planned.HistoryMode, planned.PreviousResponseID)
			}
			if len(planned.Messages) != len(req.Messages) {
				t.Fatalf("plan carries %d messages, want all %d", len(planned.Messages), len(req.Messages))
			}
		})
	}
}

// ── Responses continuation fingerprint ───────────────────────────────────────

func TestOpenAIResponsesContinuationFingerprint_ProductionPromptStableWithFixedEnvironment(t *testing.T) {
	client := openAIResponsesContinuationClientForTest(t)
	first := openAIResponsesContinuationFingerprintForPromptTest(t, client, openAIContinuationPromptDataForTest("2026-06-24"))
	second := openAIResponsesContinuationFingerprintForPromptTest(t, client, openAIContinuationPromptDataForTest("2026-06-24"))

	if first == "" || !strings.HasPrefix(first, "cont-req-v3:") {
		t.Fatalf("RequestFingerprint = %q, want cont-req-v3 prefix", first)
	}
	if first != second {
		t.Fatalf("fingerprint changed for fixed production prompt environment:\nfirst:  %s\nsecond: %s", first, second)
	}
}

func TestOpenAIResponsesContinuationFingerprint_ProductionPromptChangesWithToday(t *testing.T) {
	client := openAIResponsesContinuationClientForTest(t)
	first := openAIResponsesContinuationFingerprintForPromptTest(t, client, openAIContinuationPromptDataForTest("2026-06-24"))
	second := openAIResponsesContinuationFingerprintForPromptTest(t, client, openAIContinuationPromptDataForTest("2026-06-25"))

	if first == second {
		t.Fatalf("fingerprint did not change after Today changed: %s", first)
	}
}

func openAIContinuationPromptDataForTest(today string) promptData {
	return promptData{
		WorkingDir:      "/tmp/evener-continuation",
		Platform:        "darwin",
		OSVersion:       "15.5",
		Today:           today,
		Model:           "gpt-5.4",
		KnowledgeCutoff: "2025-06-01",
	}
}

func openAIResponsesContinuationClientForTest(t *testing.T) *llm.Client {
	t.Helper()
	r := mustTestRegistry(map[string]registry.Provider{
		"openai": {Base: "openai", APIKey: "sk-test"},
	})
	// The state dir keys the continuation hasher; a fresh one per test keeps
	// the fingerprints comparable within a test and unrelated across them.
	return llm.NewClient(llm.WithRegistry(r), llm.WithClientStateDir(t.TempDir()))
}

func openAIResponsesContinuationFingerprintForPromptTest(t *testing.T, client *llm.Client, data promptData) string {
	t.Helper()
	profile := NewOpenAIProfile(data.Model)
	systemPrompt := renderPromptForTest(t, profile, data)
	plan, err := client.PlanResponsesContinuation(context.Background(), llm.Request{
		Provider: "openai",
		Model:    data.Model,
		Messages: []llm.Message{
			llm.System(systemPrompt),
			llm.User("hi"),
		},
	})
	if err != nil {
		t.Fatalf("PlanResponsesContinuation: %v", err)
	}
	return plan.RequestFingerprint
}

// ── Provider errors and prepared model calls ─────────────────────────────────

// This file replays the incident the provider-failure-feedback spec was written
// from, end to end against a scripted provider: a user input whose round grinds
// through failing attempts, the early stop, what settlement leaves behind, what
// an operator reading the transcript afterwards sees, and what the model is
// shown when the user types "continue". The unit-level tests around it each pin
// one component; these pin that the components add up to the spec's walkthrough.

// steppedContentClock returns a clock that advances by step on every read, so a
// scripted stream presents a content-event window measured in minutes while the
// test runs in milliseconds. An attempt with n content events reports a window
// of (n-1)*step, which is what the cap early-stop rule (≥60s) keys on. Guarded
// so the sequence stays monotonic no matter which goroutine reads it.
func steppedContentClock(step time.Duration) func() time.Time {
	var mu sync.Mutex
	at := time.Unix(0, 0).UTC()
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		at = at.Add(step)
		return at
	}
}

// recoveringProvider scripts a provider that keeps failing a given way until
// the test declares it healed, after which it answers through the result tool.
// Recovery is keyed on the turn boundary rather than an attempt count on
// purpose: an early-stop rule that failed to trip then shows up as a group
// grinding through its whole retry budget, instead of being masked by an
// attempt that happens to succeed.
type recoveringProvider struct {
	// fail scripts the failing attempt; attempt is 1-based within the session.
	fail   func(attempt int) func(*llm.ChanStream)
	answer string

	mu       sync.Mutex
	attempts int
	healed   bool
}

func (p *recoveringProvider) stream(st *llm.ChanStream) {
	p.mu.Lock()
	healed := p.healed
	p.attempts++
	attempt := p.attempts
	p.mu.Unlock()
	if healed {
		streamCommunicate(p.answer)(st)
		return
	}
	p.fail(attempt)(st)
}

func (p *recoveringProvider) heal() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.healed = true
}

// streamCommunicate scripts a healthy round: the model answers through the
// result tool, which is what ends a turn cleanly.
func streamCommunicate(message string) func(*llm.ChanStream) {
	return func(st *llm.ChanStream) {
		call := communicateCall("c1", message)
		st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallStart, ToolCall: &llm.ToolCallData{ID: call.ID, Name: call.Name, Type: "function"}})
		st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallDelta, ToolCall: &llm.ToolCallData{ID: call.ID, Arguments: call.Arguments}})
		st.Send(llm.StreamEvent{Type: llm.StreamEventToolCallEnd, ToolCall: &call})
		finish := llm.FinishReason{Reason: llm.FinishReasonToolCalls}
		st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &finish})
	}
}

// streamLongThenFail scripts a cap-shaped attempt: several content events, then
// a mid-stream death. Each delta advances the injected content clock, so the
// attempt reports the long content window the cap rule looks for.
func streamLongThenFail(chunk string, deltas int, err error) func(*llm.ChanStream) {
	return func(st *llm.ChanStream) {
		st.Send(llm.StreamEvent{Type: llm.StreamEventTextStart, TextID: "t0"})
		for range deltas {
			st.Send(llm.StreamEvent{Type: llm.StreamEventTextDelta, TextID: "t0", Delta: chunk})
		}
		st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: err})
	}
}

func midStreamDeath() error {
	return llm.NewStreamError("openai", "stream ended without completion", nil)
}

// transcriptOutline renders the session's transcript the way
// `evener-doctor transcript --format outline` does — through the doctor package
// itself, so what these tests assert is what an operator actually reads.
func transcriptOutline(t *testing.T, s *Session) string {
	t.Helper()
	res, err := doctor.Transcript(t.Context(), s.stateDir, s.ID(), doctor.TranscriptOpts{Format: "outline"})
	if err != nil {
		t.Fatalf("doctor.Transcript: %v", err)
	}
	return doctor.RenderTranscript(res, "outline")
}

// modelVisibleText is every message the request carried, joined — what the
// model was actually shown for this turn.
func modelVisibleText(req llm.Request) string {
	var b strings.Builder
	for _, m := range req.Messages {
		b.WriteString(m.Text())
		b.WriteString("\n")
	}
	return b.String()
}

// lastRequest is the request the most recent stream attempt sent.
func lastRequest(t *testing.T, a *scriptedStreamAdapter) llm.Request {
	t.Helper()
	reqs := a.Requests()
	if len(reqs) == 0 {
		t.Fatal("adapter recorded no requests")
	}
	return reqs[len(reqs)-1]
}

func unhealthyVerdict(t *testing.T, err error) *llm.ProviderUnhealthyError {
	t.Helper()
	var unhealthy *llm.ProviderUnhealthyError
	if !errors.As(err, &unhealthy) {
		t.Fatalf("ProcessInput error = %v (%T), want *llm.ProviderUnhealthyError", err, err)
	}
	return unhealthy
}

// assertOrdered checks that each fragment appears in text after the previous
// one, so an outline assertion pins order and not just presence.
func assertOrdered(t *testing.T, label, text string, fragments ...string) {
	t.Helper()
	at := 0
	for _, fragment := range fragments {
		i := strings.Index(text[at:], fragment)
		if i < 0 {
			t.Fatalf("%s = \n%s\nwant %q after position %d", label, text, fragment, at)
		}
		at += i + len(fragment)
	}
}

// steeringAsOtherShape recomposes a round's steering as if every failure in
// the group it describes had reported the given phase and content window,
// keeping the round's salvage and terminal error. A persisted steering equal
// to it describes a shape the round never produced.
func steeringAsOtherShape(rec *modelinput.Round, terminalErr error, salvagedBytes int, phase llm.AttemptPhase, window time.Duration) string {
	described := *rec.SteeringGroup()
	described.Attempts = slices.Clone(described.Attempts)
	for i := range described.Attempts {
		if described.Attempts[i].Err != nil {
			described.Attempts[i].Phase = phase
			described.Attempts[i].ContentWindow = window
		}
	}
	other := &modelinput.Round{}
	other.Append(described)
	return modelinput.ComposeFailureSteering(other, terminalErr, salvagedBytes, "communicate")
}

// TestProviderFailureE2E_StallStreakSteersTheResumedTurn is the incident's first
// failing turn: every attempt opens a stream, reasons briefly, and dies with
// nothing salvageable. The streak rule stops the group at four attempts rather
// than burning the eleven-attempt budget, the round settles steering only, and
// the turn the user's "continue" runs carries that steering into the model's
// history.
func TestProviderFailureE2E_StallStreakSteersTheResumedTurn(t *testing.T) {
	t.Parallel()
	p := &recoveringProvider{
		answer: "here is the plan, in pieces",
		fail: func(int) func(*llm.ChanStream) {
			return streamReasoningThenFail(midStreamDeath())
		},
	}
	a := &scriptedStreamAdapter{
		provider: "openai",
		script:   map[string]func(*llm.ChanStream){"primary": p.stream},
	}
	sess := settlementSession(t, a)
	drainSessionEvents(sess)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, err := sess.ProcessInput(ctx, "write the plan", nil)

	verdict := unhealthyVerdict(t, err)
	if verdict.Shape != "stall" || verdict.Attempts != modelRetryFailFastAfter {
		t.Errorf("verdict = shape %q after %d attempts, want shape \"stall\" after %d",
			verdict.Shape, verdict.Attempts, modelRetryFailFastAfter)
	}
	// The budget allows eleven attempts; the streak rule is what stopped this.
	if got := a.Models(); len(got) != modelRetryFailFastAfter {
		t.Errorf("streamed %d attempts (%v), want %d: the streak rule must stop the group early",
			len(got), got, modelRetryFailFastAfter)
	}

	want := []schema.TurnKind{schema.TurnSteering, schema.TurnFailure}
	hist := sessionHistory(sess)
	assertKinds(t, "history", settledKinds(hist), want)
	assertKinds(t, "transcript", settledKinds(transcriptTurns(t, sess.TranscriptPath())), want)

	// The steering describes the evidence the round recorded. Nothing was
	// salvaged, so the persisted text is the composition of that evidence with
	// no salvage — and neither the silent-stall nor the transport-cap wording,
	// each of which would describe attempts this round never made: every
	// recorded failure opened its stream and died within a sub-cap window.
	rec := sess.roundSalvageRecorder()
	if partial, from := rec.BestSalvage(); partial != nil || from != nil {
		t.Errorf("round salvaged %+v from %q, want nothing: reasoning alone is never salvage", partial, from.Model)
	}
	steeringText := hist[len(hist)-2].Message.Text()
	if got := modelinput.ComposeFailureSteering(rec, verdict, 0, sess.resultToolName()); got != steeringText {
		t.Errorf("persisted steering = %q, want the composition of the round's recorded evidence: %q", steeringText, got)
	}
	for _, other := range []string{
		steeringAsOtherShape(rec, verdict, 0, llm.PhaseSilentStall, 0),
		steeringAsOtherShape(rec, verdict, 0, llm.PhaseConsume, 90*time.Second),
	} {
		if steeringText == other {
			t.Errorf("persisted steering describes a shape this round did not produce: %q", steeringText)
		}
	}

	// What an operator reading the incident sees: a steering turn explaining the
	// failure and the failure marker, with no assistant turn — this group
	// produced nothing to salvage, so claiming otherwise would be a lie.
	outline := transcriptOutline(t, sess)
	assertOrdered(t, "outline", outline, "USER_INPUT", "STEERING", steeringText, "TURN_FAILURE")
	if strings.Contains(outline, "] ASSISTANT") {
		t.Errorf("outline = \n%s\nwant no ASSISTANT turn: the stall group salvaged nothing", outline)
	}

	// The user types "continue". The steering must reach the model, or the round
	// that failed is invisible to it and it starts over blind.
	p.heal()
	out, err := sess.ProcessInput(ctx, "continue", nil)
	if err != nil {
		t.Fatalf("resumed turn: %v, want it to succeed", err)
	}
	if out != "here is the plan, in pieces" {
		t.Errorf("resumed turn output = %q, want the provider's answer", out)
	}
	if got := len(a.Models()); got != modelRetryFailFastAfter+1 {
		t.Errorf("streamed %d attempts total, want %d: the resumed turn must take one healthy attempt",
			got, modelRetryFailFastAfter+1)
	}
	if sent := modelVisibleText(lastRequest(t, a)); !strings.Contains(sent, steeringText) {
		t.Errorf("resumed turn sent %d bytes of history without the failure steering; the model cannot see why its last turn produced nothing", len(sent))
	}
}

// TestProviderFailureE2E_CapShapePersistsDraftForTheResumedTurn is the
// incident's second failing turn: two attempts stream minutes of plan text and
// are cut mid-flight. Cap detection stops the group after the second instead of
// grinding the budget, settlement persists the larger partial as the model's
// own draft plus cap-shape steering, and the resumed turn shows the model both.
//
// The content clock is injected (settlementSessionWithContentClock): the cap
// rule keys on a ≥60s content-event window, which is the one thing about this
// shape a test cannot reproduce in real time. Everything else — the retry loop,
// the early stop, salvage selection, persistence, the resumed history — is the
// production path.
func TestProviderFailureE2E_CapShapePersistsDraftForTheResumedTurn(t *testing.T) {
	t.Parallel()
	const contentStep = 45 * time.Second
	const deltasPerAttempt = 3 // window = 2 * contentStep = 90s, over the cap bound
	draft := strings.Repeat("plan step. ", 400)
	trickle := strings.Repeat("plan step. ", 40)
	p := &recoveringProvider{
		answer: "splitting the plan into smaller writes",
		fail: func(attempt int) func(*llm.ChanStream) {
			// Every failing attempt is cap-shaped; only the first carries the big
			// draft, so keeping the LATEST partial rather than the LARGEST would
			// be visible in what settlement persists.
			chunk := trickle
			if attempt == 1 {
				chunk = draft
			}
			return streamLongThenFail(chunk, deltasPerAttempt, midStreamDeath())
		},
	}
	a := &scriptedStreamAdapter{
		provider: "openai",
		script:   map[string]func(*llm.ChanStream){"primary": p.stream},
	}
	sess := settlementSessionWithContentClock(t, a, steppedContentClock(contentStep))
	drainSessionEvents(sess)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, err := sess.ProcessInput(ctx, "write the plan", nil)

	verdict := unhealthyVerdict(t, err)
	if verdict.Shape != "cap" || verdict.Attempts != 2 {
		t.Errorf("verdict = shape %q after %d attempts, want shape \"cap\" after 2",
			verdict.Shape, verdict.Attempts)
	}
	if got := a.Models(); len(got) != 2 {
		t.Errorf("streamed %d attempts (%v), want 2: cap detection must stop the group after the second long cutoff",
			len(got), got)
	}

	want := []schema.TurnKind{schema.TurnAssistant, schema.TurnSteering, schema.TurnFailure}
	hist := sessionHistory(sess)
	assertKinds(t, "history", settledKinds(hist), want)
	assertKinds(t, "transcript", settledKinds(transcriptTurns(t, sess.TranscriptPath())), want)

	wantDraft := strings.Repeat(draft, deltasPerAttempt)
	salvaged := hist[len(hist)-3].Message.Text()
	if salvaged != wantDraft {
		t.Errorf("salvaged turn carried %d bytes, want the first attempt's %d-byte draft", len(salvaged), len(wantDraft))
	}
	steeringText := hist[len(hist)-2].Message.Text()
	if !strings.Contains(steeringText, "~90s of streaming, twice") {
		t.Errorf("steering = %q, want the cap template naming both long attempts", steeringText)
	}
	// The cap wording and its size advice come from the recorded evidence: the
	// composition of this round's groups, its verdict and the persisted draft's
	// own byte count is what was persisted, and the same attempts read as a
	// stall (a short content window) would have carried neither.
	rec := sess.roundSalvageRecorder()
	for _, a := range rec.SteeringGroup().Attempts {
		if a.Err != nil && a.ContentWindow < time.Minute {
			t.Errorf("recorded a %s content window, want the injected 90s window that makes the cutoff cap-shaped", a.ContentWindow)
		}
	}
	if got := modelinput.ComposeFailureSteering(rec, verdict, len(salvaged), sess.resultToolName()); got != steeringText {
		t.Errorf("persisted steering = %q, want the composition of the recorded cap evidence and the draft's %d bytes: %q", steeringText, len(salvaged), got)
	}
	if steeringText == steeringAsOtherShape(rec, verdict, len(salvaged), llm.PhaseConsume, 0) {
		t.Errorf("cap-shaped steering = %q, equals the stall wording for the same salvage", steeringText)
	}
	if !strings.Contains(steeringText, "Do not start over.") {
		t.Errorf("steering = %q, want the draft-reuse wording for a substantial partial", steeringText)
	}

	// What an operator reading the incident sees: the salvaged draft standing as
	// an assistant turn, its steering, and the failure marker after it — an
	// ASSISTANT turn in a transcript no longer means the user was answered.
	assertOrdered(t, "outline", transcriptOutline(t, sess),
		"USER_INPUT", "ASSISTANT", "plan step.", "STEERING", "TURN_FAILURE")

	// The user types "continue". The model must see its own draft AND the
	// instruction to reuse it in smaller pieces; that pairing is the whole point
	// of settlement.
	p.heal()
	out, err := sess.ProcessInput(ctx, "continue", nil)
	if err != nil {
		t.Fatalf("resumed turn: %v, want it to succeed", err)
	}
	if out != "splitting the plan into smaller writes" {
		t.Errorf("resumed turn output = %q, want the provider's answer", out)
	}
	if got := len(a.Models()); got != 3 {
		t.Errorf("streamed %d attempts total, want 3: the resumed turn must take one healthy attempt", got)
	}
	sent := lastRequest(t, a)
	seenDraft := false
	for _, m := range sent.Messages {
		if m.Role == llm.RoleAssistant && m.Text() == wantDraft {
			seenDraft = true
		}
	}
	if !seenDraft {
		t.Error("resumed turn did not show the model its own salvaged draft")
	}
	if !strings.Contains(modelVisibleText(sent), steeringText) {
		t.Error("resumed turn did not show the model the steering that explains the draft")
	}
}

// TestProviderFailureE2E_TrickleStallSalvagesFragmentWithoutDraftClaim is the
// incident's third failing shape: unlike the first two tests, every attempt
// streams a short trickle of content deltas — never enough to cross the
// draft-reuse threshold — before dying mid-stream. Per the spec's resolution at
// b411e7f69, "nothing salvageable" means literally zero bytes: a small nonzero
// salvage is still salvage and must be persisted, but worded as a fragment
// rather than promised to the model as a reusable draft.
//
// Reuses streamLongThenFail (deltas, then a mid-stream death) with a small
// chunk count and no injected content clock, so the content window stays near
// zero and the shape reads as a stall rather than a cap.
func TestProviderFailureE2E_TrickleStallSalvagesFragmentWithoutDraftClaim(t *testing.T) {
	t.Parallel()
	const chunk = "plan step. "
	const deltasPerAttempt = 3
	trickle := strings.Repeat(chunk, deltasPerAttempt)
	if len(trickle) == 0 {
		t.Fatalf("fixture trickle is %d bytes, want a nonzero salvage", len(trickle))
	}
	p := &recoveringProvider{
		answer: "here is the plan, in pieces",
		fail: func(int) func(*llm.ChanStream) {
			return streamLongThenFail(chunk, deltasPerAttempt, midStreamDeath())
		},
	}
	a := &scriptedStreamAdapter{
		provider: "openai",
		script:   map[string]func(*llm.ChanStream){"primary": p.stream},
	}
	sess := settlementSession(t, a)
	drainSessionEvents(sess)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	_, err := sess.ProcessInput(ctx, "write the plan", nil)

	verdict := unhealthyVerdict(t, err)
	if verdict.Shape != "stall" || verdict.Attempts != modelRetryFailFastAfter {
		t.Errorf("verdict = shape %q after %d attempts, want shape \"stall\" after %d",
			verdict.Shape, verdict.Attempts, modelRetryFailFastAfter)
	}

	// A salvaged assistant turn IS persisted: nonzero salvage is salvage, never
	// "too small to bother".
	want := []schema.TurnKind{schema.TurnAssistant, schema.TurnSteering, schema.TurnFailure}
	hist := sessionHistory(sess)
	assertKinds(t, "history", settledKinds(hist), want)
	assertKinds(t, "transcript", settledKinds(transcriptTurns(t, sess.TranscriptPath())), want)

	salvaged := hist[len(hist)-3].Message.Text()
	if salvaged != trickle {
		t.Errorf("salvaged turn = %q, want the %d-byte trickle verbatim", salvaged, len(trickle))
	}

	// Settlement billed the fragment its actual size: the persisted steering
	// is the composition for a salvage of exactly the salvaged turn's bytes,
	// while a draft-sized salvage composes different wording.
	steeringText := hist[len(hist)-2].Message.Text()
	rec := sess.roundSalvageRecorder()
	if got := modelinput.ComposeFailureSteering(rec, verdict, len(salvaged), sess.resultToolName()); got != steeringText {
		t.Errorf("persisted steering = %q, want the composition for the %d-byte fragment: %q", steeringText, len(salvaged), got)
	}
	if steeringText == modelinput.ComposeFailureSteering(rec, verdict, len(salvaged)*100, sess.resultToolName()) {
		t.Errorf("fragment steering = %q, equals the wording for a draft-sized salvage", steeringText)
	}
	// No draft-reuse claim: a fragment this small is not a reusable draft, and
	// the zero-salvage and fragment shapes must not promise the model one.
	if strings.Contains(steeringText, "Treat it as your draft") || strings.Contains(steeringText, "Do not start over.") {
		t.Errorf("steering = %q makes a draft-reuse claim for a %d-byte fragment", steeringText, len(trickle))
	}

	// What an operator reading the incident sees: the salvaged fragment standing
	// as an assistant turn, the fragment steering, then the failure marker. The
	// outline trims trailing whitespace when it renders a turn, so this checks
	// for the trimmed fragment rather than the trickle's trailing space.
	assertOrdered(t, "outline", transcriptOutline(t, sess),
		"USER_INPUT", "ASSISTANT", strings.TrimSpace(trickle), "STEERING", steeringText, "TURN_FAILURE")

	// The user types "continue". The model must see its own fragment AND the
	// steering that explains it, exactly as the other settled shapes do.
	p.heal()
	out, err := sess.ProcessInput(ctx, "continue", nil)
	if err != nil {
		t.Fatalf("resumed turn: %v, want it to succeed", err)
	}
	if out != "here is the plan, in pieces" {
		t.Errorf("resumed turn output = %q, want the provider's answer", out)
	}
	if got := len(a.Models()); got != modelRetryFailFastAfter+1 {
		t.Errorf("streamed %d attempts total, want %d: the resumed turn must take one healthy attempt",
			got, modelRetryFailFastAfter+1)
	}
	sent := lastRequest(t, a)
	seenFragment := false
	for _, m := range sent.Messages {
		if m.Role == llm.RoleAssistant && m.Text() == trickle {
			seenFragment = true
		}
	}
	if !seenFragment {
		t.Error("resumed turn did not show the model its own salvaged fragment")
	}
	if !strings.Contains(modelVisibleText(sent), steeringText) {
		t.Error("resumed turn did not show the model the steering that explains the fragment")
	}
}

func refusalWarnings(captured []events.SessionEvent) []events.WarningData {
	var out []events.WarningData
	for _, w := range warningEvents(captured) {
		if w.Code == llm.WarningCodeRefusal {
			out = append(out, w)
		}
	}
	return out
}

func TestSession_ProviderRefusalWarning_NonStreaming(t *testing.T) {
	t.Parallel()
	fa := newFakeAdapter("anthropic",
		func(req llm.Request) llm.Response {
			return llm.Response{
				ID:       "msg_refusal_1",
				Provider: "anthropic",
				Model:    req.Model,
				Message:  llm.Assistant("declined-output"),
				Finish:   llm.FinishReason{Reason: llm.FinishReasonContentFilter, Raw: "refusal"},
				Warnings: []llm.Warning{{
					Code:    llm.WarningCodeRefusal,
					Message: "model refused to continue (category: cyber-sentinel): explanation-sentinel\r\n\x1b[2Kmore-detail",
				}},
			}
		},
		func(req llm.Request) llm.Response {
			return agenttest.CommunicateResponse(true, "recovered-after-refusal")
		},
	)
	client := llm.NewClient()
	client.Register(fa)
	sess, err := NewSession(client, withTestSessionNamer(client, newAnthropicProfile("claude-sonnet-5")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		StateDir: t.TempDir(),
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	eventsDone := captureSessionEvents(sess)
	out, err := sess.ProcessInput(context.Background(), "trigger refusal", nil)
	sess.Close()
	captured := <-eventsDone
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if out != "recovered-after-refusal" {
		t.Fatalf("output = %q, want recovered-after-refusal", out)
	}
	got := refusalWarnings(captured)
	if len(got) != 1 {
		t.Fatalf("refusal warnings = %d, want 1 (all warnings: %+v)", len(got), warningEvents(captured))
	}
	w := got[0]
	if w.Code != llm.WarningCodeRefusal {
		t.Errorf("Code = %q, want %q", w.Code, llm.WarningCodeRefusal)
	}
	if w.Source != string(diagnostic.SourceProvider) {
		t.Errorf("Source = %q, want %q", w.Source, diagnostic.SourceProvider)
	}
	if strings.TrimSpace(w.Title) == "" || strings.TrimSpace(w.Hint) == "" {
		t.Errorf("Title/Hint must be populated, got Title=%q Hint=%q", w.Title, w.Hint)
	}
	if !strings.Contains(w.Message, "cyber-sentinel") || !strings.Contains(w.Message, "explanation-sentinel") {
		t.Errorf("Message missing category/explanation: %q", w.Message)
	}
	if strings.ContainsAny(w.Message, "\x1b\r\n") {
		t.Errorf("Message retained control characters: %q", w.Message)
	}
}

func TestSession_ProviderRefusalWarning_EmptyMessageFallback(t *testing.T) {
	t.Parallel()
	fa := newFakeAdapter("anthropic",
		func(req llm.Request) llm.Response {
			return llm.Response{
				ID:       "msg_refusal_blank",
				Provider: "anthropic",
				Model:    req.Model,
				Message:  llm.Assistant("declined"),
				Finish:   llm.FinishReason{Reason: llm.FinishReasonContentFilter, Raw: "refusal"},
				Warnings: []llm.Warning{{Code: llm.WarningCodeRefusal, Message: " \r\n\t "}},
			}
		},
		func(req llm.Request) llm.Response {
			return agenttest.CommunicateResponse(true, "done")
		},
	)
	client := llm.NewClient()
	client.Register(fa)
	sess, err := NewSession(client, withTestSessionNamer(client, newAnthropicProfile("claude-sonnet-5")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		StateDir: t.TempDir(),
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	eventsDone := captureSessionEvents(sess)
	if _, err := sess.ProcessInput(context.Background(), "trigger blank refusal", nil); err != nil {
		sess.Close()
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()
	got := refusalWarnings(<-eventsDone)
	if len(got) != 1 {
		t.Fatalf("refusal warnings = %d, want 1", len(got))
	}
	if got[0].Source != string(diagnostic.SourceProvider) || strings.TrimSpace(got[0].Message) == "" {
		t.Fatalf("refusal warning = %+v, want provider source and non-empty message", got[0])
	}
}

func TestSession_ProviderRefusalWarning_StreamingAnthropicWire(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/messages") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		n := calls.Add(1)
		if n == 1 {
			fmt.Fprint(w, strings.Join([]string{
				`event: message_start`,
				`data: {"type":"message_start","message":{"id":"msg_stream_refusal","model":"claude-fable-5","usage":{"input_tokens":12}}}`,
				``,
				`event: content_block_start`,
				`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
				``,
				`event: content_block_delta`,
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"cannot assist"}}`,
				``,
				`event: content_block_stop`,
				`data: {"type":"content_block_stop","index":0}`,
				``,
				`event: message_delta`,
				`data: {"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":{"type":"refusal","category":"bio-sentinel","explanation":"bio-detail-sentinel"}},"usage":{"output_tokens":4}}`,
				``,
				`event: message_stop`,
				`data: {"type":"message_stop"}`,
				``,
				``,
			}, "\n"))
			return
		}
		fmt.Fprint(w, strings.Join([]string{
			`event: message_start`,
			`data: {"type":"message_start","message":{"id":"msg_stream_done","model":"claude-fable-5","usage":{"input_tokens":20}}}`,
			``,
			`event: content_block_start`,
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_comm_1","name":"communicate","input":{}}}`,
			``,
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"content\":\"stream-recovered\",\"next\":\"send_and_end_turn\"}"}}`,
			``,
			`event: content_block_stop`,
			`data: {"type":"content_block_stop","index":0}`,
			``,
			`event: message_delta`,
			`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":10}}`,
			``,
			`event: message_stop`,
			`data: {"type":"message_stop"}`,
			``,
			``,
		}, "\n"))
	}))
	t.Cleanup(srv.Close)

	client := registryClientAt(t, dir, map[string]registry.Provider{
		"anthropic-test": {
			Base:      "anthropic",
			APIKey:    "test-key",
			Transport: registry.Transport{BaseURL: srv.URL},
			Models: map[string]registry.Model{
				"claude-fable-5": {},
			},
		},
	}, []string{"anthropic-test"})
	profile := resolveClientProfile(t, client, "anthropic-test/claude-fable-5")
	sess, err := NewSession(client, withTestSessionNamer(client, profile), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: dir,
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	eventsDone := captureSessionEvents(sess)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := sess.ProcessInput(ctx, "trigger streaming refusal", nil)
	sess.Close()
	captured := <-eventsDone
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if out != "stream-recovered" {
		t.Fatalf("output = %q, want stream-recovered", out)
	}
	got := refusalWarnings(captured)
	if len(got) != 1 {
		t.Fatalf("refusal warnings = %d, want 1 (all warnings: %+v)", len(got), warningEvents(captured))
	}
	w := got[0]
	if w.Code != llm.WarningCodeRefusal {
		t.Errorf("Code = %q, want %q", w.Code, llm.WarningCodeRefusal)
	}
	if w.Source != string(diagnostic.SourceProvider) {
		t.Errorf("Source = %q, want %q", w.Source, diagnostic.SourceProvider)
	}
	if strings.TrimSpace(w.Title) == "" || strings.TrimSpace(w.Hint) == "" {
		t.Errorf("Title/Hint must be populated, got Title=%q Hint=%q", w.Title, w.Hint)
	}
	if !strings.Contains(w.Message, "bio-sentinel") || !strings.Contains(w.Message, "bio-detail-sentinel") {
		t.Errorf("Message missing category/explanation: %q", w.Message)
	}
}

func TestSession_ProviderRefusalWarning_DoesNotLeakToNotificationHook(t *testing.T) {
	t.Parallel()
	hookLog := filepath.Join(t.TempDir(), "notifications.log")
	pluginDir := writePluginHooks(t, "refusal-notif-plugin", fmt.Sprintf(`{
		"hooks": {
			"Notification": [
				{"matcher": "*", "hooks": [{"type": "command", "command": "cat >> '%s'; printf '\\n' >> '%s'"}]}
			]
		}
	}`, hookLog, hookLog))

	const (
		categorySentinel    = "cyber-hook-sentinel"
		explanationSentinel = "refusal-explanation-hook-canary"
	)
	fa := newFakeAdapter("anthropic",
		func(req llm.Request) llm.Response {
			return llm.Response{
				ID:       "msg_refusal_hook",
				Provider: "anthropic",
				Model:    req.Model,
				Message:  llm.Assistant("declined"),
				Finish:   llm.FinishReason{Reason: llm.FinishReasonContentFilter, Raw: "refusal"},
				Warnings: []llm.Warning{{
					Code:    llm.WarningCodeRefusal,
					Message: "model refused to continue (category: " + categorySentinel + "): " + explanationSentinel,
				}},
			}
		},
		func(req llm.Request) llm.Response {
			return agenttest.CommunicateResponse(true, "recovered")
		},
	)
	client := llm.NewClient()
	client.Register(fa)
	sess, err := NewSession(client, withTestSessionNamer(client, newAnthropicProfile("claude-sonnet-5")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
		StateDir:   t.TempDir(),
		PluginDirs: []string{pluginDir},
		testOnly:   testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	eventsDone := captureSessionEvents(sess)
	if _, err := sess.ProcessInput(context.Background(), "trigger refusal with hook", nil); err != nil {
		sess.Close()
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()
	got := refusalWarnings(<-eventsDone)
	if len(got) != 1 || got[0].Code != llm.WarningCodeRefusal || got[0].Source != string(diagnostic.SourceProvider) ||
		!strings.Contains(got[0].Message, categorySentinel) || !strings.Contains(got[0].Message, explanationSentinel) {
		t.Fatalf("subscriber refusal warnings = %+v, want 1 warning carrying category and explanation", got)
	}
	logged, err := os.ReadFile(hookLog)
	if err != nil || strings.TrimSpace(string(logged)) == "" {
		t.Fatalf("expected Notification hook to run for ordinary turn warning (proving hook wiring); err=%v body=%q", err, logged)
	}
	if strings.Contains(string(logged), explanationSentinel) || strings.Contains(string(logged), categorySentinel) {
		t.Fatalf("Notification hook received provider refusal details:\n%s", logged)
	}
}

func TestModelFallbackWarning_AnthropicEndToEnd(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		requestedModel string
		servedModel    string
		fallbackBlock  string
		wantWarnings   int
		wantModels     []string
	}{
		{
			name:           "explicit fallback block with unchanged header model",
			requestedModel: "claude-fable-5",
			servedModel:    "claude-fable-5",
			fallbackBlock:  `{"type":"fallback","from":{"model":"claude-fable-5"},"to":{"model":"claude-sonnet-5"}}`,
			wantWarnings:   1,
			wantModels:     []string{"claude-fable-5", "claude-sonnet-5"},
		},
		{
			name:           "fallback block plus shifted header model deduplicates to one warning",
			requestedModel: "claude-opus-5-5",
			servedModel:    "claude-opus-5",
			fallbackBlock:  `{"type":"fallback","from":{"model":"claude-opus-5-5"},"to":{"model":"claude-opus-5"}}`,
			wantWarnings:   1,
			wantModels:     []string{"claude-opus-5-5", "claude-opus-5"},
		},
		{
			name:           "silent served-vs-requested family shift without fallback block",
			requestedModel: "claude-opus-5-5",
			servedModel:    "claude-opus-5-20260801",
			wantWarnings:   1,
			wantModels:     []string{"claude-opus-5-5", "claude-opus-5-20260801"},
		},
		{
			name:           "dated snapshot of same model emits zero warnings",
			requestedModel: "claude-opus-5-5",
			servedModel:    "claude-opus-5-5-20260901",
			wantWarnings:   0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/messages" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				flusher, _ := w.(http.Flusher)
				writeEvent := func(ev, data string) {
					fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev, data)
					if flusher != nil {
						flusher.Flush()
					}
				}
				writeEvent("message_start", fmt.Sprintf(`{"type":"message_start","message":{"id":"msg_1","model":%q,"usage":{"input_tokens":10}}}`, tc.servedModel))
				idx := 0
				if tc.fallbackBlock != "" {
					writeEvent("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":%s}`, idx, tc.fallbackBlock))
					writeEvent("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, idx))
					idx++
				}
				argsJSON, _ := json.Marshal(`{"content":"done","next":"send_and_end_turn","output":{"message":"","data":{},"artifacts":[]}}`)
				writeEvent("content_block_start", fmt.Sprintf(`{"type":"content_block_start","index":%d,"content_block":{"type":"tool_use","id":"tu_done","name":"communicate"}}`, idx))
				writeEvent("content_block_delta", fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":%s}}`, idx, argsJSON))
				writeEvent("content_block_stop", fmt.Sprintf(`{"type":"content_block_stop","index":%d}`, idx))
				writeEvent("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}`)
				writeEvent("message_stop", `{"type":"message_stop"}`)
			}))
			t.Cleanup(srv.Close)

			client := registryClientAt(t, dir, map[string]registry.Provider{"anthropic-fb": {
				Base: "anthropic", APIKey: "test",
				Transport: registry.Transport{BaseURL: srv.URL},
			}}, []string{"anthropic-fb"})
			profile := resolveClientProfile(t, client, "anthropic-fb/"+tc.requestedModel)
			sess := newSession(t,
				withClient(client),
				withProfile(withTestSessionNamer(client, profile)),
				withDir(dir),
				withConfig(SessionConfig{
					StateDir: dir,
					testOnly: testConfig{minimalSystemPrompt: true, noSyncJobStore: true},
				}),
			)

			collect := drainEvents(sess)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
				t.Fatal(err)
			}
			sess.Close()

			var warnings []events.WarningData
			for _, ev := range collect() {
				if w, ok := ev.Data.(events.WarningData); ok && w.Code == llm.WarningCodeModelFallback {
					warnings = append(warnings, w)
				}
			}
			if len(warnings) != tc.wantWarnings {
				t.Fatalf("model_fallback warnings = %d (%+v), want %d", len(warnings), warnings, tc.wantWarnings)
			}
			for _, w := range warnings {
				if w.Source != string(diagnostic.SourceProvider) {
					t.Errorf("Source = %q, want %q", w.Source, diagnostic.SourceProvider)
				}
				if strings.TrimSpace(w.Title) == "" || strings.TrimSpace(w.Hint) == "" {
					t.Errorf("Title/Hint must be non-empty: %+v", w)
				}
				for _, model := range tc.wantModels {
					if !strings.Contains(w.Message, model) {
						t.Errorf("Message %q missing model %q", w.Message, model)
					}
				}
			}
		})
	}
}

func TestSessionResponseModelShifted_CuratedAliasesAndSnapshots(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	cases := []struct {
		name        string
		ref         string
		servedModel string
		want        bool
	}{
		{"anthropic 1m alias to dated snapshot", "anthropic/claude-sonnet-4-5[1m]", "claude-sonnet-4-5-20250929", false},
		{"anthropic opus 5.5 dated snapshot", "anthropic/claude-opus-5-5", "claude-opus-5-5-20260901", false},
		{"openai dated snapshot", "openai/gpt-5", "gpt-5-2026-08-01", false},
		{"openai-codex wire_id alias", "openai-codex/gpt-5.6", "gpt-5.6-sol-2026-08-01", false},
		{"openrouter prefixed to bare snapshot", "openrouter/anthropic/claude-opus-5-5", "claude-opus-5-5-20260901", false},
		{"anthropic opus 5.5 shifted to opus 5", "anthropic/claude-opus-5-5", "claude-opus-5", true},
		{"anthropic fable 5 shifted to sonnet 5", "anthropic/claude-fable-5", "claude-sonnet-5", true},
		{"openai-codex gpt-5.6 shifted to luna", "openai-codex/gpt-5.6", "gpt-5.6-luna", true},
		{"deepseek hf weights snapshot", "deepseek/deepseek-v4-flash", "deepseek-ai/DeepSeek-V4-Flash-0731", false},
		{"deepseek hf weights tier shift", "deepseek/deepseek-v4-flash", "deepseek-ai/DeepSeek-V4-Pro-0813", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			res, err := client.Registry().ResolveListing(tc.ref)
			if err != nil {
				t.Fatalf("ResolveListing(%q): %v", tc.ref, err)
			}
			profile := provider.FromResolved(res, client.Registry())
			if got := responseModelShifted(profile, res.ModelID, tc.servedModel); got != tc.want {
				t.Errorf("responseModelShifted(%q -> %q) = %v, want %v", tc.ref, tc.servedModel, got, tc.want)
			}
		})
	}
}

// Fallback journeys for a prepared model call: the source identity each round
// carries, the pending source left after a completed round, continuation retry
// and the fallback chain walk.
//
// Each fallback lays out its own messages from the prepared round's turns.
// Preparing another round must leave those turns, the priced route and the
// primary request untouched.

// directPreparedModelCall builds the explicit value a direct callModelWithFallback
// test supplies when no round was prepared: the request, optional full-history
// shadow, requested effort, and the route priced for that profile and request.
func directPreparedModelCall(sess *Session, profile *provider.Profile, req llm.Request, fullHistory []llm.Message, effort string) preparedModelCall {
	return preparedModelCall{
		profile:         profile,
		request:         req,
		fullHistory:     fullHistory,
		reasoningEffort: effort,
		fallbackSource:  roundFallbackSource{route: sess.priceRoundRoute(profile, req)},
	}
}

// scriptedStreamAdapter answers Stream per model: either a rejection at open or
// a scripted event sequence. It records every request it was asked for, in
// order, so a fallback-chain test can assert which groups ran and how many
// attempts each burned, and an integration test can assert what history a later
// turn actually sent.
type scriptedStreamAdapter struct {
	provider string
	openErr  map[string]error
	script   map[string]func(*llm.ChanStream)

	mu       sync.Mutex
	requests []llm.Request
}

func (a *scriptedStreamAdapter) Name() string { return a.provider }

func (a *scriptedStreamAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	_, _ = ctx, req
	return llm.Response{}, fmt.Errorf("scriptedStreamAdapter: Complete called for %q, want the streaming path", req.Model)
}

func (a *scriptedStreamAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	a.mu.Lock()
	a.requests = append(a.requests, req)
	openErr := a.openErr[req.Model]
	script := a.script[req.Model]
	a.mu.Unlock()
	if openErr != nil {
		return nil, openErr
	}
	if script == nil {
		return nil, fmt.Errorf("scriptedStreamAdapter: no script for model %q", req.Model)
	}
	streamCtx, cancel := context.WithCancel(ctx)
	_ = streamCtx
	st := llm.NewChanStream(cancel)
	go func() {
		defer st.CloseSend()
		script(st)
	}()
	return st, nil
}

// Models returns the models streamed, in call order.
func (a *scriptedStreamAdapter) Models() []string {
	reqs := a.Requests()
	models := make([]string, 0, len(reqs))
	for _, req := range reqs {
		models = append(models, req.Model)
	}
	return models
}

// Requests returns the requests streamed, in call order.
func (a *scriptedStreamAdapter) Requests() []llm.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]llm.Request(nil), a.requests...)
}

// streamThenFail scripts one attempt that emits text and then dies mid-stream —
// the consume-phase shape the early-stop rules count.
func streamThenFail(text string, err error) func(*llm.ChanStream) {
	return func(st *llm.ChanStream) {
		st.Send(llm.StreamEvent{Type: llm.StreamEventTextStart, TextID: "t0"})
		st.Send(llm.StreamEvent{Type: llm.StreamEventTextDelta, TextID: "t0", Delta: text})
		st.Send(llm.StreamEvent{Type: llm.StreamEventError, Err: err})
	}
}

// unhealthyPrimarySession builds a session whose profile is "primary" and
// whose configured fallback chain is fallbacks, against the given scripted
// adapter, with a retry budget large enough that the early-stop rules, not the
// budget, decide when a group gives up. The caller decides whether to drain
// events or collect them for assertion.
func unhealthyPrimarySession(t *testing.T, a *scriptedStreamAdapter, fallbacks ...string) *Session {
	t.Helper()
	policy := llm.RetryPolicy{MaxRetries: 10, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond}
	return newProviderStreamSession(t, a, "primary", policy, fallbacks)
}

// unhealthyChainSession builds a session whose fallback chain is
// primary → fallback-b → fallback-c against the given scripted adapter, with a
// retry budget large enough that the early-stop rules, not the budget, decide
// when a group gives up.
func unhealthyChainSession(t *testing.T, a *scriptedStreamAdapter) *Session {
	t.Helper()
	sess := unhealthyPrimarySession(t, a, "fallback-b", "fallback-c")
	drainSessionEvents(sess)
	return sess
}

// openPrimaryFallbackSession builds the session over the test's workspace
// directory, with primary as the profile, no retries and a single fallback-b
// model. Callers keep their own workspace, client, event drain and deferred
// Close.
func openPrimaryFallbackSession(t *testing.T, dir string, client *llm.Client) *Session {
	t.Helper()
	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(client, NewOpenAIProfile("primary"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		LLMRetryPolicy: &policy,
		ModelFallbacks: []string{"fallback-b"},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return sess
}

func unhealthyChainRequest() llm.Request {
	return llm.Request{
		Provider: "openai",
		Model:    "primary",
		Messages: []llm.Message{llm.User("hi")},
	}
}

// continuationRecoveryRequest supplies an anchored delta, leaving only the
// terminal error to decide whether the full-history retry fires.
func continuationRecoveryRequest() llm.Request {
	return llm.Request{
		Provider:           "openai",
		Model:              "primary",
		Messages:           []llm.Message{llm.User("delta")},
		HistoryMode:        llm.HistoryModeResponsesDelta,
		PreviousResponseID: "resp_anchor",
	}
}

// TestRequestMessagesLaysOutTheSystemPromptAndHistory pins the layout a request
// dispatches and the fallback lays out: the system prompt leads as its own
// message, or, when the session folds it into the first user message, as that
// message's leading text. A history starting with another role takes the
// separate-message form either way.
func TestRequestMessagesLaysOutTheSystemPromptAndHistory(t *testing.T) {
	t.Parallel()
	const system = " \t\r\n "
	histories := map[string][]llm.Message{
		"empty":            nil,
		"leading-user":     {llm.User("first"), llm.Assistant("answer"), llm.User("second")},
		"leading-non-user": {llm.Assistant("earlier answer"), llm.User("now")},
		"single-user":      {llm.User("only")},
	}
	for _, tc := range []struct {
		name         string
		promptAsUser bool
	}{
		{name: "system-message"},
		{name: "prompt-as-user", promptAsUser: true},
	} {
		s := newSession(t, withConfig(SessionConfig{SystemPromptAsUser: tc.promptAsUser, testOnly: testConfig{skipGitSnapshot: true}}))
		for name, history := range histories {
			laid := s.requestMessages(system, history)
			// A prompt-as-user session folds the prompt into a leading user
			// message; any other shape keeps it as its own message.
			folds := tc.promptAsUser && len(history) > 0 && history[0].Role == llm.RoleUser
			if folds {
				if got := len(laid); got != len(history) {
					t.Errorf("%s/%s: laid out %d messages, want %d: the folded prompt rides the first user message", tc.name, name, got, len(history))
					continue
				}
				if got := laid[0].Text(); got != system+"\n\n"+history[0].Text() {
					t.Errorf("%s/%s: first message does not lead with the system prompt", tc.name, name)
				}
				if laid[0].Role != llm.RoleUser {
					t.Errorf("%s/%s: folded prompt landed on role %q, want user", tc.name, name, laid[0].Role)
				}
				continue
			}
			if got := len(laid); got != len(history)+1 {
				t.Errorf("%s/%s: laid out %d messages, want %d", tc.name, name, got, len(history)+1)
				continue
			}
			wantRole := llm.RoleSystem
			if tc.promptAsUser {
				wantRole = llm.RoleUser
			}
			if laid[0].Role != wantRole || laid[0].Text() != system {
				t.Errorf("%s/%s: leading message role %q text %q, want role %q carrying the system prompt", tc.name, name, laid[0].Role, laid[0].Text(), wantRole)
			}
			rest := laid[1:]
			if len(history) == 0 {
				rest = nil
			}
			if eq, _, _ := jsonEqual(t, rest, history); !eq {
				t.Errorf("%s/%s: the history does not follow the leading message unchanged", tc.name, name)
			}
		}
	}
}

// A fallback after a successful round must see the new input as well as the
// first one. Reusing the completed round's source would lose the new input.
func TestCompletedRoundLeavesNoFallbackSource(t *testing.T) {
	t.Parallel()
	const first, second = "first input", "second input"
	adapter := &agenttest.ScriptedAdapter{
		Provider: "openai",
		FaultResponder: func(req llm.Request) error {
			if req.Model == "primary" && countMessageText(req.Messages, second) > 0 {
				return llm.ErrorFromHTTPStatus("openai", 404, "model not found", nil, nil)
			}
			return nil
		},
		Responder: func(llm.Request) llm.Response { return agenttest.FinalResponse("done") },
	}
	sess := newSession(t, withAdapter(adapter), withProfile(NewOpenAIProfile("primary")),
		withConfig(SessionConfig{ModelFallbacks: []string{"fallback"}}))
	ctx := tripwireCtx(t)
	for _, input := range []string{first, second} {
		if _, err := sess.ProcessInput(ctx, input, nil); err != nil {
			t.Fatalf("ProcessInput(%q): %v", input, err)
		}
	}
	reqs := adapter.Requests()
	if len(reqs) != 3 {
		t.Fatalf("got %d requests, want two primaries and one fallback", len(reqs))
	}
	if reqs[0].Model != "primary" || reqs[1].Model != "primary" || reqs[2].Model != "fallback" {
		t.Fatalf("unexpected model order: %q, %q, %q", reqs[0].Model, reqs[1].Model, reqs[2].Model)
	}
	if countMessageText(reqs[2].Messages, first) != 1 || countMessageText(reqs[2].Messages, second) != 1 {
		t.Fatal("fallback did not receive both inputs exactly once")
	}
}

// TestRoundWithoutFallbackRecordsNoSource pins independent preparations: two
// real preparations with different histories and models each keep their own
// source, priced route and projected request even after the second runs.
func TestRoundWithoutFallbackRecordsNoSource(t *testing.T) {
	t.Parallel()
	firstProfile := NewOpenAIProfile("first-model")
	secondProfile := NewOpenAIProfile("second-model")
	s := newSession(t,
		withProfile(firstProfile),
		withConfig(SessionConfig{testOnly: testConfig{skipGitSnapshot: true}}),
	)
	ctx := context.Background()
	s.mu.Lock()
	s.history = []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("first preparation history"))}
	s.mu.Unlock()
	var firstTimings events.RoundTimings
	first, err := s.prepareModelRequestWithError(ctx, 0, &firstTimings)
	if err != nil {
		t.Fatalf("first prepareModelRequestWithError: %v", err)
	}
	if first.fallbackSource.route.Resolved().ModelID != firstProfile.Model() {
		t.Fatalf("first prepared route model = %q, want %q", first.fallbackSource.route.Resolved().ModelID, firstProfile.Model())
	}
	if first.request.Model != firstProfile.Model() {
		t.Fatalf("first prepared request model = %q, want %q", first.request.Model, firstProfile.Model())
	}

	s.mu.Lock()
	s.profile = secondProfile
	s.history = append(s.history, schema.NewTurn(schema.TurnUserInput, llm.User("second preparation history")))
	s.mu.Unlock()
	var secondTimings events.RoundTimings
	second, err := s.prepareModelRequestWithError(ctx, 1, &secondTimings)
	if err != nil {
		t.Fatalf("second prepareModelRequestWithError: %v", err)
	}
	if second.fallbackSource.route.Resolved().ModelID != secondProfile.Model() {
		t.Fatalf("second prepared route model = %q, want %q", second.fallbackSource.route.Resolved().ModelID, secondProfile.Model())
	}
	if second.request.Model != secondProfile.Model() {
		t.Fatalf("second prepared request model = %q, want %q", second.request.Model, secondProfile.Model())
	}

	firstHistory := replay.Expand(first.fallbackSource.turns, first.fallbackSource.scope)
	if got := countMessageText(firstHistory, "first preparation history"); got != 1 {
		t.Fatalf("first fallback source lost its own history: got %d matching messages, want 1", got)
	}
	if got := countMessageText(firstHistory, "second preparation history"); got != 0 {
		t.Fatalf("second preparation replaced the first fallback source: got %d second-history messages, want 0", got)
	}
	if got := countMessageText(first.request.Messages, "first preparation history"); got != 1 {
		t.Fatalf("first projected request lost its own history: got %d matching messages, want 1", got)
	}
	if got := countMessageText(first.request.Messages, "second preparation history"); got != 0 {
		t.Fatalf("second preparation replaced the first projected request: got %d second-history messages, want 0", got)
	}
	secondHistory := replay.Expand(second.fallbackSource.turns, second.fallbackSource.scope)
	if got := countMessageText(secondHistory, "second preparation history"); got != 1 {
		t.Fatalf("second fallback source carried its own history %d times, want 1", got)
	}
	if got := countMessageText(second.request.Messages, "second preparation history"); got != 1 {
		t.Fatalf("second projected request carried its own history %d times, want 1", got)
	}
}
