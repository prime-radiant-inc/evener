package agent

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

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
	_, decision := model.SelectContinuationAnchor(false, history)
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

	_, decision := model.SelectContinuationAnchor(sess.cfg.SystemPromptAsUser, sess.history)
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
				sess.cfg.testOnly.responsesContinuationHistoryCurrentFunc = func(model.ContinuationReservation, []schema.Turn) bool { return false }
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
