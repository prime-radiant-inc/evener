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
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	modelinput "primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	apilog "primeradiant.com/evener/llm/apilog"
	_ "primeradiant.com/evener/llm/providers/all"
	"primeradiant.com/evener/llm/registry"
)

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
