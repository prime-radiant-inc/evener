package agent

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	apilog "primeradiant.com/evener/llm/apilog"
	"primeradiant.com/evener/llm/registry"
)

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
