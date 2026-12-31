package agent

import (
	"context"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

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
