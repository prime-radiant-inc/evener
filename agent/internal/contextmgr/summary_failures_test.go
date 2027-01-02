package contextmgr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/apilog"
)

func TestSummaryFailureWarningsNeverExposeProviderContent(t *testing.T) {
	t.Parallel()
	canaries := []string{"private-message-9b3a", "private-code-2f6c", "private-body-8d1e", "private-prompt-7a4b", "private-summary-6c5d"}
	client := llm.NewClient()
	client.Register(&stubSummarizeAdapter{name: "openai", respFn: func(llm.Request) (llm.Response, error) {
		return llm.Response{}, llm.ErrorFromHTTPStatus("private-provider-0e1f", 429, canaries[0], map[string]any{"error": map[string]any{"code": canaries[1], "message": canaries[2]}, "prompt": canaries[3], "summary": canaries[4]}, nil)
	}})
	profile := WithCheapModel(testProfile("openai", "active-fixture", 1000), "cheap-fixture")
	cm := NewManager(profile, client, newAuxCaller(client))
	_, err := cm.completeSummarization(context.Background(), profile, canaries[3], nil)
	if err == nil {
		t.Fatal("summary unexpectedly succeeded")
	}
	warning := summarizerFailureWarning(err)
	encoded, err := json.Marshal(warning)
	if err != nil {
		t.Fatal(err)
	}
	// Check the serialized contract independently of the Go payload type.
	var wire struct {
		Code    string `json:"code"`
		Failure *struct {
			Terminal struct {
				Model, Provider, Route, Kind string
				Status                       int
				Retryable                    *bool
			} `json:"terminal"`
		} `json:"summary_failure"`
	}
	if err := json.Unmarshal(encoded, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.Code != "summary_failure" || wire.Failure == nil {
		t.Fatalf("missing diagnostic: %s", encoded)
	}
	got := wire.Failure.Terminal
	if got.Model != "cheap-fixture" || got.Provider != "openai" || got.Route != "cheap" || got.Kind != "rate_limit" || got.Status != 429 || got.Retryable == nil || !*got.Retryable {
		t.Fatalf("wrong failure details: %+v", got)
	}
	for _, canary := range append(canaries, "private-provider-0e1f") {
		if bytes.Contains(encoded, []byte(canary)) {
			t.Fatal("private content escaped")
		}
	}
}

func TestSummaryFailureRoutingAndRecovery(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		cheap            string
		refused, succeed bool
		wantCalls        []string
		priorKind        string
	}{
		{"validation then failure", "cheap-fixture", false, false, []string{"cheap-fixture", "cheap-fixture", "cheap-fixture", "active-fixture"}, "rejected_output"},
		{"validation then success", "cheap-fixture", false, true, []string{"cheap-fixture", "cheap-fixture", "cheap-fixture", "active-fixture"}, ""},
		{"refusal then failure", "cheap-fixture", true, false, []string{"cheap-fixture", "active-fixture"}, "invalid_request"},
		{"no cheap route", "", false, false, []string{"active-fixture"}, ""},
		{"unservable cheap route", "missing-instance/cheap-fixture", false, false, []string{"active-fixture"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			activeErr := llm.ErrorFromHTTPStatus("openai", 503, "private-active-e4f1", nil, nil)
			client, calls := summarizerScript(func(_ int, req llm.Request) (llm.Response, error) {
				if req.Model == "cheap-fixture" {
					if tc.refused {
						return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 400, "model unavailable", nil, nil)
					}
					return llm.Response{Message: llm.Assistant("private-summary-b6d4")}, nil
				}
				if tc.succeed {
					return llm.Response{Message: llm.Assistant("## Progress\nrecovered-summary-8c2f")}, nil
				}
				return llm.Response{}, activeErr
			})
			profile := WithCheapModel(testProfile("openai", "active-fixture", 1000), tc.cheap)
			cm := NewManager(profile, client, newAuxCaller(client))
			resp, err := cm.completeSummarization(context.Background(), profile, "private-prompt-1f2e", func(resp llm.Response) error { return checkSummaryReply(resp.Text(), "") })
			if !reflect.DeepEqual(calls(), tc.wantCalls) {
				t.Fatalf("routes = %v, want %v", calls(), tc.wantCalls)
			}
			if tc.succeed {
				if err != nil || !strings.Contains(resp.Text(), "recovered-summary-8c2f") {
					t.Fatalf("fallback failed: %v", err)
				}
				return
			}
			if !errors.Is(err, activeErr) {
				t.Fatalf("lost terminal cause: %v", err)
			}
			warning := summarizerFailureWarning(err)
			if warning.SummaryFailure == nil {
				t.Fatal("missing route evidence")
			}
			failure := warning.SummaryFailure
			if failure.Terminal.Model != "active-fixture" || failure.Terminal.Route != "session" || failure.Terminal.Kind != "server" || failure.Terminal.Status != 503 {
				t.Fatalf("wrong terminal: %+v", failure)
			}
			if tc.priorKind == "" {
				if len(failure.Previous) != 0 {
					t.Fatalf("invented skipped attempt: %+v", failure)
				}
			} else if len(failure.Previous) != 1 || failure.Previous[0].Model != "cheap-fixture" || failure.Previous[0].Route != "cheap" || failure.Previous[0].Kind != tc.priorKind {
				t.Fatalf("lost prior attempt: %+v", failure)
			}
			encoded, marshalErr := json.Marshal(warning)
			if marshalErr != nil {
				t.Fatal(marshalErr)
			}
			for _, canary := range []string{"private-active-e4f1", "private-summary-b6d4", "private-prompt-1f2e"} {
				if bytes.Contains(encoded, []byte(canary)) {
					t.Fatal("private fallback content escaped")
				}
			}
		})
	}
}

// TestSummaryFailureKeepsCheapRefusalBehindRejectedSessionFallback pins #4662:
// a recognized cheap-model refusal followed by a session-model fallback that
// succeeds at the API level must keep the refusal in the failure's previous
// evidence when that fallback reply fails local validation. The cheap caller
// resolves the refusal internally, so only returned resolution provenance can
// carry it to the diagnostic.
func TestSummaryFailureKeepsCheapRefusalBehindRejectedSessionFallback(t *testing.T) {
	t.Parallel()
	client, calls := summarizerScript(func(_ int, req llm.Request) (llm.Response, error) {
		if req.Model == "cheap-fixture" {
			return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 400, "provided model identifier is invalid", nil, nil)
		}
		return rejectedSummaryReply, nil
	})
	profile := WithCheapModel(testProfile("openai", "active-fixture", 1000), "cheap-fixture")
	cm := retryTestManager(client, profile)
	_, err := cm.completeSummarization(context.Background(), profile, "prompt", summaryAccept(""))
	if err == nil {
		t.Fatal("every session sample was rejected, want a failure")
	}
	assertCallSequence(t, calls(), "cheap-fixture", "active-fixture", "active-fixture", "active-fixture")
	failure := summarizerFailureWarning(err).SummaryFailure
	if failure == nil {
		t.Fatal("missing summary failure diagnostic")
	}
	if failure.Terminal.Route != "session" || failure.Terminal.Model != "active-fixture" ||
		failure.Terminal.Kind != "rejected_output" || failure.Terminal.Reason != "empty_reply" {
		t.Fatalf("wrong terminal attempt: %+v", failure.Terminal)
	}
	if len(failure.Previous) == 0 || failure.Previous[0].Route != "cheap" ||
		failure.Previous[0].Model != "cheap-fixture" || failure.Previous[0].Kind != "invalid_request" {
		t.Fatalf("cheap refusal lost from previous: %+v", failure.Previous)
	}
}

func TestSummaryFailureValidationReasons(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, reason string
		run          func(*Manager) error
	}{
		{"empty", "empty_reply", func(_ *Manager) error { return checkSummaryReply("", "") }},
		{"malformed", "missing_summary_section", func(_ *Manager) error { return checkSummaryReply("private-summary-5e6d", "") }},
		{"length", "output_limit", func(_ *Manager) error {
			return checkNotCutOff(llm.Response{Finish: llm.FinishReason{Reason: llm.FinishReasonLength, Raw: "private-finish-2e4c"}})
		}},
		{"missing model", "missing_model", func(cm *Manager) error {
			_, err := cm.completeSummarization(context.Background(), nil, "private-prompt-9f1a", nil)
			return err
		}},
		{"empty batch", "empty_batch", func(cm *Manager) error {
			_, err := cm.condensePartnerMessages(context.Background(), cm.currentProfile(), []string{strings.Repeat("x", 100)}, 30)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := llm.NewClient()
			client.Register(&stubSummarizeAdapter{name: "openai", respFn: func(llm.Request) (llm.Response, error) { return llm.Response{}, nil }})
			cm := NewManager(testOpenAIProfileWithContextWindow(minSummarizingWindow), client, newAuxCaller(client))
			warning := summarizerFailureWarning(tc.run(cm))
			if warning.SummaryFailure == nil {
				t.Fatal("missing local diagnostic")
			}
			got := warning.SummaryFailure.Terminal
			kind, stage := "rejected_output", "validation"
			if tc.name == "missing model" {
				kind, stage = "configuration", "pre_dispatch"
			}
			if got.Kind != kind || got.Stage != stage || got.Reason != tc.reason || got.Status != 0 || got.Retryable != nil {
				t.Fatalf("wrong validation detail: %+v", got)
			}
			if tc.name != "empty batch" && (got.Route != "none" || got.Model != "" || got.Provider != "") {
				t.Fatalf("invented route: %+v", got)
			}
			encoded, err := json.Marshal(warning)
			if err != nil {
				t.Fatal(err)
			}
			for _, canary := range []string{"private-summary-5e6d", "private-finish-2e4c", "private-prompt-9f1a"} {
				if bytes.Contains(encoded, []byte(canary)) {
					t.Fatal("private validation content escaped")
				}
			}
		})
	}
}

// A rejected reply is still a successful API call, and every resample of both
// routes stays one logical group that settles on the API outcome alone.
func TestSummaryFailureValidationPreservesAPISuccess(t *testing.T) {
	t.Parallel()
	client, logger, path := contextManagerAttemptClient(t,
		&contextManagerAttemptAdapter{name: "anthropic"},
		&contextManagerAttemptAdapter{name: "openai"},
	)
	profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "anthropic/claude-haiku-4-5-20251001")
	cm := NewManager(profile, client, newAuxCaller(client))
	_, err := cm.completeSummarization(context.Background(), profile, "prompt", func(resp llm.Response) error { return checkSummaryReply(resp.Text(), "") })
	if err == nil {
		t.Fatal("empty replies accepted")
	}
	warning := summarizerFailureWarning(err)
	if warning.SummaryFailure == nil || warning.SummaryFailure.Terminal.Reason != "empty_reply" {
		t.Fatal("missing validation diagnostic")
	}
	if err := logger.Close(); err != nil {
		t.Fatal(err)
	}
	assertContextManagerLogicalGroup(t, readContextManagerAttemptRecords(t, path), 6, apilog.AttemptSuccess)
}

func TestSummaryFailureUncondensablePartnerMessages(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, cheap, model, route string
		refused                   bool
		wantCalls                 int
	}{
		{"session", "", "active-fixture", "session", false, 11},
		{"cheap", "cheap-fixture", "cheap-fixture", "cheap", false, 11},
		{"refused cheap", "cheap-fixture", "active-fixture", "session", true, 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, calls := summarizerScript(func(_ int, req llm.Request) (llm.Response, error) {
				if tc.refused && req.Model == "cheap-fixture" {
					return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 400, "provided model identifier is invalid", nil, nil)
				}
				return llm.Response{Message: llm.Assistant(strings.Repeat("x", 6001))}, nil
			})
			profile := WithCheapModel(testProfile("openai", "active-fixture", 100000), tc.cheap)
			cm := NewManager(profile, client, newAuxCaller(client))
			lines := []string{strings.Repeat("x", 6001)}
			original := append([]string(nil), lines...)
			_, err := cm.condensePartnerMessages(context.Background(), cm.currentProfile(), lines, 6000)
			if !errors.Is(err, errSummaryUncondensable) || len(calls()) != tc.wantCalls {
				t.Fatalf("condensation err = %v, calls = %d (%v), want exactly %d calls and the uncondensable rejection", err, len(calls()), calls(), tc.wantCalls)
			}
			if !reflect.DeepEqual(lines, original) {
				t.Fatal("condensation changed the original messages")
			}
			for i, model := range calls() {
				want := tc.model
				if tc.refused && i == 0 {
					want = "cheap-fixture"
				}
				if model != want {
					t.Fatalf("call %d selected %q, want %q", i, model, want)
				}
			}
			warning := summarizerFailureWarning(err)
			if warning.SummaryFailure == nil {
				t.Fatal("missing condensation diagnostic")
			}
			got := warning.SummaryFailure.Terminal
			if got.Kind != "rejected_output" || got.Stage != "validation" || got.Reason != "uncondensable_partner_messages" || got.Route != tc.route || got.Model != tc.model || got.Provider != "openai" {
				t.Fatalf("wrong condensation diagnostic: %+v", got)
			}
		})
	}
}

func TestSummaryFailureLaterCompactionRecovers(t *testing.T) {
	t.Parallel()
	failing := true
	client := llm.NewClient()
	client.Register(&stubSummarizeAdapter{name: "openai", respFn: func(llm.Request) (llm.Response, error) {
		if failing {
			return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 429, "private-error-3e4d", nil, nil)
		}
		return llm.Response{Message: llm.Assistant("## Progress\nrecovery-marker-9a2c")}, nil
	}})
	cm := NewManager(testOpenAIProfileWithContextWindow(minSummarizingWindow), client, newAuxCaller(client))
	cm.PreserveRecentTurns = 2
	history := canaryHistory()
	emit, warnings := warningsFrom()
	cm.ForceCompact(context.Background(), &history, "", emit)
	if len(*warnings) != 1 || (*warnings)[0].Code != events.WarningCodeSummaryFailure || history[0].Kind != schema.TurnCheckpoint {
		t.Fatalf("failure lost retained state: %+v", *warnings)
	}
	failing = false
	cm.ForceCompact(context.Background(), &history, "", emit)
	if len(*warnings) != 1 || history[0].Kind != schema.TurnSummary || !strings.Contains(history[0].Message.Text(), "recovery-marker-9a2c") {
		t.Fatal("later summary did not recover")
	}
	for _, original := range canaryHistory() {
		if original.Kind == schema.TurnUserInput && !strings.Contains(history[0].Message.Text(), original.Message.Text()) {
			found := false
			for _, retained := range history {
				found = found || retained.Message.Text() == original.Message.Text()
			}
			if !found {
				t.Fatal("human message lost during recovery")
			}
		}
	}
}

// Only a provider's refusal of the model or endpoint moves the summarizer on to
// the next route. Transient and unrelated failures, the caller's own
// cancellation and a cancelled run do not.
func TestSummarizationFallbackDecision(t *testing.T) {
	t.Parallel()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, tc := range []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{"no error", context.Background(), nil, false},
		{"invalid request", context.Background(), llm.ErrorFromHTTPStatus("openai", 400, "bad request", nil, nil), true},
		{"access denied", context.Background(), llm.ErrorFromHTTPStatus("openai", 403, "denied", nil, nil), true},
		{"not found", context.Background(), llm.ErrorFromHTTPStatus("openai", 404, "gone", nil, nil), true},
		{"endpoint not found", context.Background(), llm.ErrorFromHTTPStatus("openai", 404, "/v1/responses unavailable", nil, nil), true},
		{"unauthorized", context.Background(), llm.ErrorFromHTTPStatus("openai", 401, "unauthorized", nil, nil), false},
		{"server error", context.Background(), llm.ErrorFromHTTPStatus("openai", 503, "busy", nil, nil), false},
		{"ordinary error", context.Background(), errors.New("ordinary"), false},
		{"canceled error", context.Background(), context.Canceled, false},
		{"deadline error", context.Background(), context.DeadlineExceeded, false},
		{"refusal on a cancelled run", cancelled, llm.ErrorFromHTTPStatus("openai", 400, "bad request", nil, nil), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := shouldFallbackSummarizationModel(tc.ctx, tc.err); got != tc.want {
				t.Fatalf("shouldFallbackSummarizationModel = %v, want %v", got, tc.want)
			}
		})
	}
}

// A summarizer's model call can fail with a provider body that echoes the
// conversation it was asked to summarize, and a context strategy's warnings
// reach Notification hooks (#3386). Every warning a failed summarization
// emits names what failed and leaves the body out.
const summarizerCanary = "user-private-prompt"

func canaryManager(t *testing.T) *Manager {
	t.Helper()
	client := llm.NewClient()
	client.Register(&stubSummarizeAdapter{name: "openai", respFn: func(llm.Request) (llm.Response, error) {
		return llm.Response{}, llm.ErrorFromHTTPStatus("openai", http.StatusBadRequest, "invalid messages[1].content: "+summarizerCanary, nil, nil)
	}})
	cm := NewManager(testOpenAIProfileWithContextWindow(minSummarizingWindow), client, newAuxCaller(client))
	cm.CheckpointThreshold = 0.0001
	cm.SummarizeThreshold = 0.0001
	cm.PreserveRecentTurns = 2
	return cm
}

func canaryHistory() []schema.Turn {
	return []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("fix the bug in auth.go")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("I'll fix it")),
		schema.NewTurn(schema.TurnUserInput, llm.User("also fix tests")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("fixing tests")),
		schema.NewTurn(schema.TurnUserInput, llm.User("what's the status")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("almost done")),
	}
}

// warningsFrom returns the emit function a strategy calls and the warnings
// it collected.
func warningsFrom() (func(events.EventKind, events.EventData), *[]events.WarningData) {
	var warnings []events.WarningData
	return func(kind events.EventKind, data events.EventData) {
		if warning, ok := data.(events.WarningData); ok && kind == events.EventWarning {
			warnings = append(warnings, warning)
		}
	}, &warnings
}

func requireSafeSummarizerWarning(t *testing.T, warnings []events.WarningData, code string) {
	t.Helper()
	found := false
	for _, warning := range warnings {
		encoded, err := json.Marshal(warning)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(encoded, []byte(summarizerCanary)) {
			t.Fatal("warning carries the provider's body")
		}
		if warning.Code == code {
			found = true
			if code == "summary_failure" {
				if warning.SummaryFailure == nil || warning.SummaryFailure.Terminal.Kind != "invalid_request" || warning.SummaryFailure.Terminal.Status != 400 {
					t.Fatalf("lost typed summary failure: %+v", warning)
				}
			} else if warning.SummaryFailure != nil {
				t.Fatal("successful deterministic fallback became a summary failure")
			}
		}
	}
	if !found {
		t.Fatalf("no %q warning in %+v", code, warnings)
	}
}

func TestSummarizerFailureWarningsLeaveTheProviderBodyOut(t *testing.T) {
	t.Parallel()
	t.Run("MaybeCompact", func(t *testing.T) {
		cm := canaryManager(t)
		cm.CheckpointThreshold = 2.0
		history := canaryHistory()
		emit, warnings := warningsFrom()
		cm.MaybeCompact(context.Background(), &history, 0, emit)
		requireSafeSummarizerWarning(t, *warnings, "summary_failure")
	})
	t.Run("ForceCompact", func(t *testing.T) {
		cm := canaryManager(t)
		history := canaryHistory()
		emit, warnings := warningsFrom()
		cm.ForceCompact(context.Background(), &history, "", emit)
		requireSafeSummarizerWarning(t, *warnings, "summary_failure")
	})
	t.Run("session log", func(t *testing.T) {
		cm := canaryManager(t)
		cm.CheckpointThreshold = 2.0
		strategy, err := NewSessionLogStrategy(cm, &fakeStrategyHost{stateDir: t.TempDir(), id: "canary", profile: testOpenAIProfileWithContextWindow(minSummarizingWindow)})
		if err != nil {
			t.Fatalf("NewSessionLogStrategy: %v", err)
		}
		history := canaryHistory()
		emit, warnings := warningsFrom()
		if err := strategy.ManageContext(context.Background(), &history, 0, emit); err != nil {
			t.Fatalf("ManageContext: %v", err)
		}
		requireSafeSummarizerWarning(t, *warnings, "summary_failure")
	})
	t.Run("partner condensation", func(t *testing.T) {
		base := canaryManager(t)
		cm := NewManager(testOpenAIProfileWithContextWindow(100_000), base.client, base.aux)
		cm.Meta = *persistentMeta
		cm.PreserveRecentTurns = 2
		history := partnerFloodHistory(200, 1500, 80)
		emit, warnings := warningsFrom()
		cm.ForceCompact(context.Background(), &history, "", emit)
		requireSafeSummarizerWarning(t, *warnings, "summary_failure")
		if history[0].Kind != schema.TurnCheckpoint {
			t.Fatal("failed condensation discarded the checkpoint")
		}
	})
}

func TestShouldFallbackSummarizationModel(t *testing.T) {
	if shouldFallbackSummarizationModel(context.Background(), nil) {
		t.Error("nil error should not fall back")
	}
	// A cancelled context never triggers a model fallback.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if shouldFallbackSummarizationModel(cctx, errors.New("boom")) {
		t.Error("cancelled ctx should not fall back")
	}
	if shouldFallbackSummarizationModel(context.Background(), context.Canceled) {
		t.Error("context.Canceled error should not fall back")
	}
	// A permanent 404 (model not found) is a fallback-worthy permanent error.
	notFound := llm.ErrorFromHTTPStatus("openai", 404, "model not found", nil, nil)
	if !shouldFallbackSummarizationModel(context.Background(), notFound) {
		t.Error("404 not-found should trigger a model fallback")
	}
	// A retryable 503 is neither fallback nor permanent → no model fallback.
	retryable := llm.ErrorFromHTTPStatus("openai", 503, "overloaded", nil, nil)
	if shouldFallbackSummarizationModel(context.Background(), retryable) {
		t.Error("retryable 503 should not trigger a model fallback")
	}
}

// summaryRepeatManager builds a manager whose only live compaction layer is
// summarize, driven by the scripted reply function.
func summaryRepeatManager(respFn func(llm.Request) (llm.Response, error)) *Manager {
	client := llm.NewClient()
	client.Register(&stubSummarizeAdapter{name: "openai", respFn: respFn})
	return newCompactionManager(client, minSummarizingWindow, 2, 0.0001)
}

// emptyThenValidReply scripts a model that answers empty while empty is set
// and a valid summary reply once it clears.
func emptyThenValidReply(empty *atomic.Bool) func(llm.Request) (llm.Response, error) {
	return func(llm.Request) (llm.Response, error) {
		if empty.Load() {
			return llm.Response{Message: llm.Assistant("")}, nil
		}
		return llm.Response{Message: llm.Assistant("## Progress\nrecovered-summary-9c1b")}, nil
	}
}

func countSummaryFailureWarnings(warnings []events.WarningData) int {
	count := 0
	for _, warning := range warnings {
		if warning.Code == events.WarningCodeSummaryFailure && warning.SummaryFailure != nil {
			count++
		}
	}
	return count
}

// An automatic pass that fails the same way as the one before it stays quiet:
// the warning is news once per streak, not once per compaction. A summarize
// layer that runs to completion re-arms it, so the next failure warns again.
func TestMaybeCompactSuppressesRepeatedIdenticalSummaryFailure(t *testing.T) {
	t.Parallel()
	empty := &atomic.Bool{}
	empty.Store(true)
	cm := summaryRepeatManager(emptyThenValidReply(empty))
	history := canaryHistory()
	emit, warnings := warningsFrom()

	cm.MaybeCompact(context.Background(), &history, 0, emit)
	cm.MaybeCompact(context.Background(), &history, 0, emit)
	if got := countSummaryFailureWarnings(*warnings); got != 1 {
		t.Fatalf("summary failure warnings = %d, want the first only (warnings %v)", got, *warnings)
	}

	// A completing summarize layer — installed or not — re-arms publication.
	empty.Store(false)
	cm.MaybeCompact(context.Background(), &history, 0, emit)
	if got := countSummaryFailureWarnings(*warnings); got != 1 {
		t.Fatalf("success pass added warnings: %d", got)
	}

	empty.Store(true)
	cm.MaybeCompact(context.Background(), &history, 0, emit)
	if got := countSummaryFailureWarnings(*warnings); got != 2 {
		t.Fatalf("summary failure warnings after re-arm = %d, want 2", got)
	}
}

// A summarize layer that completes without installing anything re-arms
// publication too: on a window too small to summarize, the layer runs as a
// successful no-op, and the next identical automatic failure must warn again.
func TestNoOpSummarizeLayerStillReArmsRepeatPublication(t *testing.T) {
	t.Parallel()
	empty := &atomic.Bool{}
	empty.Store(true)
	cm := summaryRepeatManager(emptyThenValidReply(empty))
	history := canaryHistory()
	emit, warnings := warningsFrom()

	cm.MaybeCompact(context.Background(), &history, 0, emit)
	if got := countSummaryFailureWarnings(*warnings); got != 1 {
		t.Fatalf("summary failure warnings = %d, want the first only (warnings %v)", got, *warnings)
	}

	// A window whose input limit falls below the summarizing minimum makes the
	// summarize layer a successful no-op: it runs to completion, installs
	// nothing, and that completion re-arms publication.
	cm.SetProfile(testOpenAIProfileWithContextWindow(minSummarizingWindow / 2))
	cm.MaybeCompact(context.Background(), &history, 0, emit)
	if got := countSummaryFailureWarnings(*warnings); got != 1 {
		t.Fatalf("no-op pass added warnings: %d", got)
	}

	cm.SetProfile(testOpenAIProfileWithContextWindow(minSummarizingWindow))
	cm.MaybeCompact(context.Background(), &history, 0, emit)
	if got := countSummaryFailureWarnings(*warnings); got != 2 {
		t.Fatalf("summary failure warnings after a no-op completion = %d, want the re-armed failure to warn", got)
	}
}

// The session-log strategy's automatic summarize layer suppresses repeated
// identical failures the same way as the default strategy's pass, so the
// guarantee does not depend on which strategy a session runs.
func TestSessionLogStrategySuppressesRepeatedIdenticalSummaryFailure(t *testing.T) {
	t.Parallel()
	empty := &atomic.Bool{}
	empty.Store(true)
	cm := summaryRepeatManager(emptyThenValidReply(empty))
	strategy, _ := newTestSessionLogStrategy(t, cm)
	history := canaryHistory()
	emit, warnings := warningsFrom()

	for range 2 {
		if err := strategy.ManageContext(context.Background(), &history, 0, emit); err != nil {
			t.Fatalf("ManageContext: %v", err)
		}
	}
	if got := countSummaryFailureWarnings(*warnings); got != 1 {
		t.Fatalf("summary failure warnings = %d, want the first only (warnings %v)", got, *warnings)
	}
}

// Explicit compaction always reports its outcome, and its publication refreshes
// the repeat latch: a later identical automatic failure stays quiet because the
// user just heard this one.
func TestForceCompactAlwaysPublishesSummaryFailure(t *testing.T) {
	t.Parallel()
	empty := &atomic.Bool{}
	empty.Store(true)
	cm := summaryRepeatManager(emptyThenValidReply(empty))
	history := canaryHistory()
	emit, warnings := warningsFrom()

	cm.MaybeCompact(context.Background(), &history, 0, emit)
	if got := countSummaryFailureWarnings(*warnings); got != 1 {
		t.Fatalf("automatic pass = %d warnings, want 1", got)
	}
	cm.ForceCompact(context.Background(), &history, "", emit)
	if got := countSummaryFailureWarnings(*warnings); got != 2 {
		t.Fatalf("explicit compact = %d warnings total, want the explicit one published too", got)
	}
	cm.MaybeCompact(context.Background(), &history, 0, emit)
	if got := countSummaryFailureWarnings(*warnings); got != 2 {
		t.Fatalf("identical automatic failure after explicit publication = %d warnings, want it suppressed", got)
	}
}

// A failure with a different signature than the previous one is news again,
// whatever the previous one was: a different validation reason, or a provider
// failure carrying a different HTTP status on the same route.
func TestDifferentSummaryFailureSignatureWarnsAgain(t *testing.T) {
	t.Parallel()
	t.Run("validation reason", func(t *testing.T) {
		t.Parallel()
		empty := &atomic.Bool{}
		empty.Store(true)
		cm := summaryRepeatManager(func(llm.Request) (llm.Response, error) {
			if empty.Load() {
				return llm.Response{Message: llm.Assistant("")}, nil
			}
			return llm.Response{Message: llm.Assistant("cut off"), Finish: llm.FinishReason{Reason: llm.FinishReasonLength}}, nil
		})
		history := canaryHistory()
		emit, warnings := warningsFrom()

		cm.MaybeCompact(context.Background(), &history, 0, emit)
		empty.Store(false)
		cm.MaybeCompact(context.Background(), &history, 0, emit)
		if got := countSummaryFailureWarnings(*warnings); got != 2 {
			t.Fatalf("summary failure warnings = %d, want both signatures published", got)
		}
		reasons := []string{}
		for _, warning := range *warnings {
			if warning.SummaryFailure != nil {
				reasons = append(reasons, warning.SummaryFailure.Terminal.Reason)
			}
		}
		if len(reasons) == 2 && reasons[0] == reasons[1] {
			t.Fatalf("warnings carry the same signature: %v", reasons)
		}
	})
	t.Run("provider status", func(t *testing.T) {
		t.Parallel()
		var status atomic.Int32
		status.Store(503)
		cm := summaryRepeatManager(func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("openai", int(status.Load()), "unavailable", nil, nil)
		})
		history := canaryHistory()
		emit, warnings := warningsFrom()

		cm.MaybeCompact(context.Background(), &history, 0, emit)
		status.Store(500)
		cm.MaybeCompact(context.Background(), &history, 0, emit)
		if got := countSummaryFailureWarnings(*warnings); got != 2 {
			t.Fatalf("summary failure warnings = %d, want both statuses published", got)
		}
		published := []int{}
		for _, warning := range *warnings {
			if warning.SummaryFailure != nil {
				published = append(published, warning.SummaryFailure.Terminal.Status)
			}
		}
		if len(published) == 2 && published[0] == published[1] {
			t.Fatalf("warnings carry the same status: %v", published)
		}
	})
}

// The latch helpers tolerate concurrent compaction publishers (the explicit
// /compact racing the round loop's pass is documented behavior), so they
// serialize on the manager's mutex and always leave a valid stored signature.
func TestSummaryFailureRepeatLatchConcurrentAccess(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	cm := NewManager(testOpenAIProfileWithContextWindow(minSummarizingWindow), client, newAuxCaller(client))
	emptyReply := &diagnostic.SummaryFailure{Terminal: diagnostic.SummaryAttempt{Route: "session", Kind: "rejected_output", Reason: "empty_reply", Status: 429, Attempts: 3}}
	outputLimit := &diagnostic.SummaryFailure{Terminal: diagnostic.SummaryAttempt{Route: "session", Kind: "rejected_output", Reason: "output_limit", Status: 500, Attempts: 1}}

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				cm.claimSummaryFailureRepeat(emptyReply)
				cm.publishSummaryFailureRepeat(outputLimit)
				cm.clearSummaryFailureRepeat()
			}
		})
	}
	wg.Wait()

	// Whatever the interleaving stored, a cleared latch claims any signature.
	cm.clearSummaryFailureRepeat()
	if !cm.claimSummaryFailureRepeat(emptyReply) {
		t.Fatal("claim after clear refused")
	}
	if cm.claimSummaryFailureRepeat(emptyReply) {
		t.Fatal("identical repeat claimed twice")
	}
	// Status and attempts are part of the identity: they say what the
	// warning would say.
	if !cm.claimSummaryFailureRepeat(&diagnostic.SummaryFailure{Terminal: diagnostic.SummaryAttempt{Route: "session", Kind: "rejected_output", Reason: "empty_reply", Status: 500, Attempts: 3}}) {
		t.Fatal("a failure differing only in status was suppressed as a repeat")
	}
}

// The route role is part of the signature: a reconfigured profile can move the
// same provider/model from the cheap route to the session route, and the two
// failures publish different hints. The second one is news even though every
// other field is identical.
func TestSummaryFailureRepeatLatchDistinguishesRouteRole(t *testing.T) {
	t.Parallel()
	client := llm.NewClient()
	cm := NewManager(testOpenAIProfileWithContextWindow(minSummarizingWindow), client, newAuxCaller(client))
	cheapFailure := &diagnostic.SummaryFailure{Terminal: diagnostic.SummaryAttempt{
		Provider: "openai", Model: "shared-summary-model", Route: "cheap",
		Kind: "rejected_output", Reason: "empty_reply", Status: 429, Attempts: 1,
	}}
	if !cm.claimSummaryFailureRepeat(cheapFailure) {
		t.Fatal("first failure was suppressed")
	}
	sessionFailure := *cheapFailure
	sessionFailure.Terminal.Route = "session"
	if !cm.claimSummaryFailureRepeat(&sessionFailure) {
		t.Fatal("a failure differing only in route role was suppressed as a repeat; its cheap-model hint differs")
	}
}

// The latch keys on the whole record the warning publishes, not a hand-listed
// subset: Stage selects the warning's info source and Retryable ships in the
// daemon-log record, so a difference in either is news.
func TestSummaryFailureRepeatLatchKeysOnThePublishedRecord(t *testing.T) {
	t.Parallel()
	base := &diagnostic.SummaryFailure{Terminal: diagnostic.SummaryAttempt{
		Provider: "openai", Model: "shared-summary-model", Route: "session",
		Kind: "provider", Stage: "provider", Reason: "unavailable", Status: 503, Attempts: 1,
	}}
	newManager := func() *Manager {
		client := llm.NewClient()
		return NewManager(testOpenAIProfileWithContextWindow(minSummarizingWindow), client, newAuxCaller(client))
	}
	t.Run("stage", func(t *testing.T) {
		t.Parallel()
		cm := newManager()
		if !cm.claimSummaryFailureRepeat(base) {
			t.Fatal("first failure was suppressed")
		}
		otherStage := *base
		otherStage.Terminal.Stage = "unknown"
		if !cm.claimSummaryFailureRepeat(&otherStage) {
			t.Fatal("a failure differing only in stage was suppressed as a repeat")
		}
	})
	t.Run("retryable", func(t *testing.T) {
		t.Parallel()
		cm := newManager()
		if !cm.claimSummaryFailureRepeat(base) {
			t.Fatal("first failure was suppressed")
		}
		retryable := true
		otherRetry := *base
		otherRetry.Terminal.Retryable = &retryable
		if !cm.claimSummaryFailureRepeat(&otherRetry) {
			t.Fatal("a failure differing only in retryability was suppressed as a repeat")
		}
	})
}

// summarizerScript builds the scripted LLM boundary for retry tests: every
// request goes through next with its 1-based call number, and the returned
// snapshot reports the model each call targeted, in order.
func summarizerScript(next func(call int, req llm.Request) (llm.Response, error)) (*llm.Client, func() []string) {
	client := llm.NewClient()
	var calls []string
	client.Register(&stubSummarizeAdapter{name: "openai", respFn: func(req llm.Request) (llm.Response, error) {
		calls = append(calls, req.Model)
		return next(len(calls), req)
	}})
	return client, func() []string { return append([]string(nil), calls...) }
}

// assertCallSequence pins the models the summarizer called, in order.
func assertCallSequence(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("summarizer calls = %v, want %v", got, want)
	}
}

var (
	rejectedSummaryReply = llm.Response{Message: llm.Assistant("")}
	acceptedSummaryReply = llm.Response{Message: llm.Assistant("## Progress\nRecovered.")}
)

func retryTestManager(client *llm.Client, profile *provider.Profile) *Manager {
	return NewManager(profile, client, newAuxCaller(client))
}

// A summarizer reply that fails local validation is one bad sample, not a
// route verdict: the route that produced it answers up to three attempts, and
// a sample that passes on a later attempt recovers the summary without a
// session-model call.
func TestSummarizationRecoversOnALaterSampleWithoutFallingBack(t *testing.T) {
	t.Parallel()
	client, calls := summarizerScript(func(call int, _ llm.Request) (llm.Response, error) {
		if call <= 2 {
			return rejectedSummaryReply, nil
		}
		return acceptedSummaryReply, nil
	})
	profile := WithCheapModel(testProfile("openai", "active-fixture", 1000), "cheap-fixture")
	cm := retryTestManager(client, profile)
	resp, err := cm.completeSummarization(context.Background(), profile, "prompt", summaryAccept(""))
	if err != nil {
		t.Fatalf("completeSummarization: %v", err)
	}
	if !strings.Contains(resp.Text(), "Recovered.") {
		t.Fatalf("summary = %q, want the third sample's reply", resp.Text())
	}
	assertCallSequence(t, calls(), "cheap-fixture", "cheap-fixture", "cheap-fixture")
}

// A route whose every sample is rejected hands the summary to the next route
// with its attempt budget intact: the session model answers the fold after the
// cheap route spent its three samples.
func TestSummarizationFallsBackToSessionModelAfterCheapRouteRetries(t *testing.T) {
	t.Parallel()
	client, calls := summarizerScript(func(call int, req llm.Request) (llm.Response, error) {
		if !req.DisablePromptCache {
			t.Errorf("call %d (%s) DisablePromptCache = false, want true", call, req.Model)
		}
		if req.Model == "cheap-fixture" {
			return rejectedSummaryReply, nil
		}
		return acceptedSummaryReply, nil
	})
	profile := WithCheapModel(testProfile("openai", "active-fixture", 1000), "cheap-fixture")
	cm := retryTestManager(client, profile)
	resp, err := cm.completeSummarization(context.Background(), profile, "prompt", summaryAccept(""))
	if err != nil {
		t.Fatalf("completeSummarization: %v", err)
	}
	if !strings.Contains(resp.Text(), "Recovered.") {
		t.Fatalf("summary = %q, want the session model's reply", resp.Text())
	}
	assertCallSequence(t, calls(), "cheap-fixture", "cheap-fixture", "cheap-fixture", "active-fixture")
}

// When every route exhausts its samples, the failure still shows one attempt
// per route: the operator sees the cheap route was tried, not only the
// terminal session attempt the two-entry cap would otherwise keep.
func TestSummarizationRecordsOneAttemptPerRouteWhenEverySampleFails(t *testing.T) {
	t.Parallel()
	client, calls := summarizerScript(func(int, llm.Request) (llm.Response, error) {
		return rejectedSummaryReply, nil
	})
	profile := WithCheapModel(testProfile("openai", "active-fixture", 1000), "cheap-fixture")
	cm := retryTestManager(client, profile)
	_, err := cm.completeSummarization(context.Background(), profile, "prompt", summaryAccept(""))
	if err == nil {
		t.Fatal("every sample rejected, want a failure")
	}
	assertCallSequence(t, calls(), "cheap-fixture", "cheap-fixture", "cheap-fixture", "active-fixture", "active-fixture", "active-fixture")
	failure := summarizerFailureWarning(err).SummaryFailure
	if failure == nil {
		t.Fatal("missing summary failure diagnostic")
	}
	if failure.Terminal.Kind != "rejected_output" || failure.Terminal.Reason != "empty_reply" ||
		failure.Terminal.Route != "session" || failure.Terminal.Model != "active-fixture" {
		t.Fatalf("wrong terminal attempt: %+v", failure.Terminal)
	}
	if len(failure.Previous) != 2 {
		t.Fatalf("previous attempts = %+v, want one per route", failure.Previous)
	}
	if failure.Previous[0].Route != "cheap" || failure.Previous[0].Model != "cheap-fixture" ||
		failure.Previous[0].Reason != "empty_reply" {
		t.Fatalf("cheap route evidence lost: %+v", failure.Previous[0])
	}
	if failure.Previous[1].Route != "session" || failure.Previous[1].Model != "active-fixture" {
		t.Fatalf("session route retry evidence lost: %+v", failure.Previous[1])
	}
}

// With a single summarization route, the failure's previous evidence is that
// route's own earlier sample: the operator sees the retry happened.
func TestSummarizationSingleRouteRecordsItsOwnRetries(t *testing.T) {
	t.Parallel()
	client, calls := summarizerScript(func(int, llm.Request) (llm.Response, error) {
		return rejectedSummaryReply, nil
	})
	profile := testProfile("openai", "active-fixture", 1000)
	cm := retryTestManager(client, profile)
	_, err := cm.completeSummarization(context.Background(), profile, "prompt", summaryAccept(""))
	if err == nil {
		t.Fatal("every sample rejected, want a failure")
	}
	assertCallSequence(t, calls(), "active-fixture", "active-fixture", "active-fixture")
	failure := summarizerFailureWarning(err).SummaryFailure
	if failure == nil || len(failure.Previous) != 1 ||
		failure.Previous[0].Route != "session" || failure.Previous[0].Model != "active-fixture" {
		t.Fatalf("want the session route's own earlier sample in previous, got %+v", failure)
	}
}

// A reply cut off at the model's output limit is a route capability, not a bad
// sample: the route gets one attempt and the session rung takes over as before.
func TestSummarizationDoesNotRetryAnOutputLimitCut(t *testing.T) {
	t.Parallel()
	cutOffReply := llm.Response{
		Message: llm.Assistant("## Progress\npartial"),
		Finish:  llm.FinishReason{Reason: llm.FinishReasonLength},
	}
	client, calls := summarizerScript(func(int, llm.Request) (llm.Response, error) {
		return cutOffReply, nil
	})
	profile := WithCheapModel(testProfile("openai", "active-fixture", 1000), "cheap-fixture")
	cm := retryTestManager(client, profile)
	_, err := cm.completeSummarization(context.Background(), profile, "prompt", summaryAccept(""))
	if err == nil {
		t.Fatal("cut-off replies accepted, want a failure")
	}
	assertCallSequence(t, calls(), "cheap-fixture", "active-fixture")
	failure := summarizerFailureWarning(err).SummaryFailure
	if failure == nil || failure.Terminal.Reason != "output_limit" {
		t.Fatalf("want the output-limit rejection as terminal, got %+v", failure)
	}
}

// A valid first reply costs exactly one call: retries only answer a rejected
// sample.
func TestSummarizationMakesNoExtraCallWhenTheFirstReplyIsValid(t *testing.T) {
	t.Parallel()
	client, calls := summarizerScript(func(int, llm.Request) (llm.Response, error) {
		return acceptedSummaryReply, nil
	})
	profile := WithCheapModel(testProfile("openai", "active-fixture", 1000), "cheap-fixture")
	cm := retryTestManager(client, profile)
	if _, err := cm.completeSummarization(context.Background(), profile, "prompt", summaryAccept("")); err != nil {
		t.Fatalf("completeSummarization: %v", err)
	}
	assertCallSequence(t, calls(), "cheap-fixture")
}

// A cancelled run unwinds on the attempt in flight: no retry and no session
// rung on a dead context.
func TestSummarizationStopsRetryingWhenTheRunIsCancelled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	client, calls := summarizerScript(func(int, llm.Request) (llm.Response, error) {
		cancel()
		return rejectedSummaryReply, nil
	})
	profile := WithCheapModel(testProfile("openai", "active-fixture", 1000), "cheap-fixture")
	cm := retryTestManager(client, profile)
	_, err := cm.completeSummarization(ctx, profile, "prompt", summaryAccept(""))
	if err == nil {
		t.Fatal("rejected reply on a cancelled run, want a failure")
	}
	assertCallSequence(t, calls(), "cheap-fixture")
	if rejection, ok := errors.AsType[summaryRejectionError](err); !ok || rejection != errSummaryEmptyReply {
		t.Fatalf("terminal = %v, want the rejected sample as the failure", err)
	}
}

// A refusal landing between resamples moves the remaining budget onto the
// session route through the cheap caller's own fallback, exactly as a refusal
// on the first sample would; the session rung stays suppressed because the
// cheap caller already ran the session model.
func TestSummarizationSampleBudgetFollowsAMidLoopRefusal(t *testing.T) {
	t.Parallel()
	client, calls := summarizerScript(func(call int, req llm.Request) (llm.Response, error) {
		if req.Model == "cheap-fixture" {
			if call == 1 {
				return rejectedSummaryReply, nil
			}
			return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 400, "provided model identifier is invalid", nil, nil)
		}
		return rejectedSummaryReply, nil
	})
	profile := WithCheapModel(testProfile("openai", "active-fixture", 1000), "cheap-fixture")
	cm := retryTestManager(client, profile)
	_, err := cm.completeSummarization(context.Background(), profile, "prompt", summaryAccept(""))
	if err == nil {
		t.Fatal("every sample rejected, want a failure")
	}
	assertCallSequence(t, calls(), "cheap-fixture", "cheap-fixture", "active-fixture", "active-fixture", "active-fixture")
	failure := summarizerFailureWarning(err).SummaryFailure
	if failure == nil {
		t.Fatal("missing summary failure diagnostic")
	}
	if failure.Terminal.Route != "session" || failure.Terminal.Reason != "empty_reply" {
		t.Fatalf("wrong terminal: %+v", failure.Terminal)
	}
	if len(failure.Previous) != 2 ||
		failure.Previous[0].Route != "cheap" || failure.Previous[0].Model != "cheap-fixture" ||
		failure.Previous[1].Route != "session" || failure.Previous[1].Model != "active-fixture" {
		t.Fatalf("want one entry per route in previous, got %+v", failure.Previous)
	}
}

// A reply the model truncated that came back empty is an output-limit cut, not
// a bad sample: it gets no resample whatever its text says, and reports the
// output limit, because the cut-off check decides the reason.
func TestSummarizationDoesNotResampleAnEmptyCutOffReply(t *testing.T) {
	t.Parallel()
	cutOffEmpty := llm.Response{Finish: llm.FinishReason{Reason: llm.FinishReasonLength}}
	client, calls := summarizerScript(func(int, llm.Request) (llm.Response, error) {
		return cutOffEmpty, nil
	})
	profile := WithCheapModel(testProfile("openai", "active-fixture", 1000), "cheap-fixture")
	cm := retryTestManager(client, profile)
	_, err := cm.completeSummarization(context.Background(), profile, "prompt", summaryAccept(""))
	if err == nil {
		t.Fatal("cut-off replies accepted, want a failure")
	}
	assertCallSequence(t, calls(), "cheap-fixture", "active-fixture")
	failure := summarizerFailureWarning(err).SummaryFailure
	if failure == nil || failure.Terminal.Reason != "output_limit" {
		t.Fatalf("want the output-limit rejection as terminal, got %+v", failure)
	}
}

// A fork reply the model truncated is an output-limit cut, not a bad sample:
// it costs exactly one call, like the conversation summary's cut-off replies.
func TestForkSummarizeDoesNotResampleACutOffReply(t *testing.T) {
	t.Parallel()
	cutOffReply := llm.Response{
		Message: llm.Assistant(`{"action":"sh`),
		Finish:  llm.FinishReason{Reason: llm.FinishReasonLength},
	}
	client, calls := summarizerScript(func(int, llm.Request) (llm.Response, error) {
		return cutOffReply, nil
	})
	profile := testProfile("openai", "active-fixture", 1000)
	_, err := forkSummarize(context.Background(), newAuxCaller(client), profile, canaryHistory(), 7)
	if err == nil {
		t.Fatal("cut-off fork reply accepted, want a failure")
	}
	// The fork resolves the cheap-model ref, whose default comes from the
	// refreshable catalog, so the pin is the sample count, not the model.
	if got := calls(); len(got) != 1 {
		t.Fatalf("fork calls = %v, want a single call", got)
	}
}

// A condensation batch reply that comes back empty at the model's output limit
// is an output-limit cut, not an empty batch, so it is not resampled either.
func TestCondensePartnerMessagesDoesNotResampleAnEmptyCutOffReply(t *testing.T) {
	t.Parallel()
	cutOffEmpty := llm.Response{Finish: llm.FinishReason{Reason: llm.FinishReasonLength}}
	client, calls := summarizerScript(func(int, llm.Request) (llm.Response, error) {
		return cutOffEmpty, nil
	})
	profile := testProfile("openai", "active-fixture", 1000)
	cm := retryTestManager(client, profile)
	_, err := cm.condensePartnerMessages(context.Background(), profile, []string{strings.Repeat("x", 101)}, 100)
	if err == nil {
		t.Fatal("cut-off batch replies accepted, want a failure")
	}
	assertCallSequence(t, calls(), "active-fixture")
	failure := summarizerFailureWarning(err).SummaryFailure
	if failure == nil || failure.Terminal.Reason != "output_limit" {
		t.Fatalf("want the output-limit rejection as terminal, got %+v", failure)
	}
}

// A transient failure on a cheap-rung resample does not strand an earlier
// rejected sample: the session rung stays eligible and recovers the fold.
func TestSummarizationFallsBackToSessionModelAfterALaterCheapRouteError(t *testing.T) {
	t.Parallel()
	cheapErr := llm.ErrorFromHTTPStatus("openai", 503, "cheap overloaded", nil, nil)
	client, calls := summarizerScript(func(call int, req llm.Request) (llm.Response, error) {
		if req.Model == "cheap-fixture" {
			if call == 1 {
				return rejectedSummaryReply, nil
			}
			return llm.Response{}, cheapErr
		}
		return acceptedSummaryReply, nil
	})
	profile := WithCheapModel(testProfile("openai", "active-fixture", 1000), "cheap-fixture")
	cm := retryTestManager(client, profile)
	resp, err := cm.completeSummarization(context.Background(), profile, "prompt", summaryAccept(""))
	if err != nil {
		t.Fatalf("completeSummarization: %v", err)
	}
	if !strings.Contains(resp.Text(), "Recovered.") {
		t.Fatalf("summary = %q, want the session model's reply", resp.Text())
	}
	assertCallSequence(t, calls(), "cheap-fixture", "cheap-fixture", "active-fixture")
}

// The whole-journey contract: a fold whose first samples are rejected installs
// the later sample's summary and warns nobody.
func TestSummarizeFoldRecoversFromRejectedRepliesWithoutAWarning(t *testing.T) {
	t.Parallel()
	client, _ := summarizerScript(func(call int, _ llm.Request) (llm.Response, error) {
		if call <= 2 {
			return rejectedSummaryReply, nil
		}
		return acceptedSummaryReply, nil
	})
	profile := testOpenAIProfileWithContextWindow(minSummarizingWindow)
	cm := retryTestManager(client, profile)
	cm.PreserveRecentTurns = 2
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("Fix the auth bug")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("I'll fix it")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent")),
	}
	emit, warnings := warningsFrom()
	if summarized := cm.ForceCompact(context.Background(), &history, "", emit); !summarized {
		t.Fatal("fold did not install a summary")
	}
	if len(*warnings) != 0 {
		t.Fatalf("a recovered fold warned: %+v", *warnings)
	}
	if history[0].Kind != schema.TurnSummary || !strings.Contains(history[0].Message.Text(), "Recovered.") {
		t.Fatalf("history head = %s, want the recovered summary", history[0].Kind)
	}
}

// A condensation batch that answers empty twice is resampled within the
// batch's own budget: the third sample completes the condensation.
func TestCondensePartnerMessagesRetriesAnEmptyBatchReply(t *testing.T) {
	t.Parallel()
	client, calls := summarizerScript(func(call int, _ llm.Request) (llm.Response, error) {
		if call <= 2 {
			return rejectedSummaryReply, nil
		}
		return llm.Response{Message: llm.Assistant("condensed-3f9a")}, nil
	})
	profile := testProfile("openai", "active-fixture", 1000)
	cm := retryTestManager(client, profile)
	condensed, err := cm.condensePartnerMessages(context.Background(), profile, []string{strings.Repeat("x", 101)}, 100)
	if err != nil {
		t.Fatalf("condensePartnerMessages: %v", err)
	}
	if !strings.Contains(condensed, "condensed-3f9a") {
		t.Fatalf("condensation = %q, want the third sample's reply", condensed)
	}
	assertCallSequence(t, calls(), "active-fixture", "active-fixture", "active-fixture")
}

// The session-log fork summary shares the conversation summary's failure
// class: an unparseable reply is one bad sample and is resampled before the
// failure surfaces.
func TestForkSummarizeRetriesAnUnparseableReply(t *testing.T) {
	t.Parallel()
	client, calls := summarizerScript(func(call int, _ llm.Request) (llm.Response, error) {
		if call <= 2 {
			return llm.Response{Message: llm.Assistant("not JSON")}, nil
		}
		return llm.Response{Message: llm.Assistant(`{"action":"shell","summary":"ran","outcome":"success"}`)}, nil
	})
	profile := testProfile("openai", "active-fixture", 1000)
	entry, err := forkSummarize(context.Background(), newAuxCaller(client), profile, canaryHistory(), 7)
	if err != nil {
		t.Fatalf("forkSummarize: %v", err)
	}
	if entry.Action != "shell" || entry.Turn != 7 {
		t.Fatalf("entry = %+v, want the third sample's parsed entry", entry)
	}
	// The fork resolves the cheap-model ref, whose default comes from the
	// refreshable catalog, so the pin is the sample count, not the model.
	if got := calls(); len(got) != 3 {
		t.Fatalf("fork calls = %v, want three samples", got)
	}
}

// A fork reply that never parses fails after the sample budget without
// embedding the raw reply: this error surfaces as a warning, and warnings
// never carry conversation-adjacent text.
func TestForkSummarizeErrorCarriesNoReplyText(t *testing.T) {
	t.Parallel()
	const canary = "junk-fork-reply-6b1c"
	client, calls := summarizerScript(func(int, llm.Request) (llm.Response, error) {
		return llm.Response{Message: llm.Assistant(canary)}, nil
	})
	profile := testProfile("openai", "active-fixture", 1000)
	_, err := forkSummarize(context.Background(), newAuxCaller(client), profile, canaryHistory(), 7)
	if err == nil {
		t.Fatal("unparseable replies accepted, want a failure")
	}
	if strings.Contains(err.Error(), canary) {
		t.Fatalf("fork error embeds the raw reply: %v", err)
	}
	if got := calls(); len(got) != 3 {
		t.Fatalf("fork calls = %v, want three samples", got)
	}
}

// When a cheap summary is rejected (for example, truncated at max_tokens) and
// compaction falls back directly to the session model via cm.client.Complete,
// both the cheap rung and the direct session fallback must enforce
// RequireNoTools.
func TestSummarizationSessionFallbackEnforcesRequireNoTools(t *testing.T) {
	t.Parallel()
	var seen []llm.Request
	client, calls := summarizerScript(func(_ int, req llm.Request) (llm.Response, error) {
		seen = append(seen, req)
		if req.Model == "cheap-fixture" {
			return llm.Response{
				Message: llm.Assistant("partial"),
				Finish:  llm.FinishReason{Reason: llm.FinishReasonLength},
			}, nil
		}
		return acceptedSummaryReply, nil
	})
	profile := WithCheapModel(testProfile("openai", "active-fixture", 1000), "cheap-fixture")
	cm := retryTestManager(client, profile)
	if _, err := cm.completeSummarization(context.Background(), profile, "prompt", summaryAccept("")); err != nil {
		t.Fatalf("completeSummarization: %v", err)
	}
	assertCallSequence(t, calls(), "cheap-fixture", "active-fixture")
	for i, req := range seen {
		if !req.RequireNoTools {
			t.Fatalf("attempt %d (%s) RequireNoTools = false, want true", i, req.Model)
		}
	}
}

// When a configured cheap route fails the zero-tool wire guard (for example,
// because its provider body pins generation_config.tool_choice), compaction
// must fall back to the healthy session model while keeping RequireNoTools on
// the fallback request.
func TestSummarizationFallsBackWhenCheapRouteTriggersToolsForbidden(t *testing.T) {
	t.Parallel()
	var seen []llm.Request
	client, calls := summarizerScript(func(_ int, req llm.Request) (llm.Response, error) {
		seen = append(seen, req)
		if req.Model == "cheap-fixture" {
			return llm.Response{}, &llm.ConfigurationError{
				ProviderInstance: "google-cheap",
				Message:          `request forbids tools, but wire body carries "generation_config.tool_choice"`,
				Cause:            llm.ErrToolsForbidden,
			}
		}
		return acceptedSummaryReply, nil
	})
	profile := WithCheapModel(testProfile("openai", "active-fixture", 1000), "cheap-fixture")
	cm := retryTestManager(client, profile)
	if _, err := cm.completeSummarization(context.Background(), profile, "prompt", summaryAccept("")); err != nil {
		t.Fatalf("completeSummarization: %v", err)
	}
	assertCallSequence(t, calls(), "cheap-fixture", "active-fixture")
	for i, req := range seen {
		if !req.RequireNoTools {
			t.Fatalf("attempt %d (%s) RequireNoTools = false, want true", i, req.Model)
		}
	}
}

// When forkSummarize's fast route triggers the zero-tool wire guard, singlecall
// falls back to the session model with RequireNoTools preserved so session-log
// summaries keep recording.
func TestForkSummarizeFallsBackWhenCheapRouteTriggersToolsForbidden(t *testing.T) {
	t.Parallel()
	var seen []llm.Request
	client, calls := summarizerScript(func(_ int, req llm.Request) (llm.Response, error) {
		seen = append(seen, req)
		if req.Model == "cheap-fixture" {
			return llm.Response{}, &llm.ConfigurationError{
				ProviderInstance: "google-cheap",
				Message:          `request forbids tools, but wire body carries "google_search"`,
				Cause:            llm.ErrToolsForbidden,
			}
		}
		return llm.Response{Message: llm.Assistant(`{"action":"shell","summary":"ran","outcome":"success"}`)}, nil
	})
	profile := WithCheapModel(testProfile("openai", "active-fixture", 1000), "cheap-fixture")
	entry, err := forkSummarize(context.Background(), newAuxCaller(client), profile, canaryHistory(), 7)
	if err != nil {
		t.Fatalf("forkSummarize: %v", err)
	}
	if entry.Action != "shell" || entry.Turn != 7 {
		t.Fatalf("entry = %+v, want fallback parsed entry", entry)
	}
	assertCallSequence(t, calls(), "cheap-fixture", "active-fixture")
	for i, req := range seen {
		if !req.RequireNoTools {
			t.Fatalf("attempt %d (%s) RequireNoTools = false, want true", i, req.Model)
		}
	}
}

// A cheap-route failure that is not a refusal of the model is the summary's
// failure: the session model is not tried, and the error is returned.
func TestSummarizationDoesNotTryTheSessionModelAfterAnOrdinaryCheapRouteError(t *testing.T) {
	t.Parallel()
	cheapErr := errors.New("cheap route unavailable")
	client, calls := summarizerScript(func(int, llm.Request) (llm.Response, error) {
		return llm.Response{}, cheapErr
	})
	profile := WithCheapModel(testProfile("openai", "active-fixture", 1000), "cheap-fixture")
	cm := retryTestManager(client, profile)
	_, err := cm.completeSummarization(context.Background(), profile, "prompt", summaryAccept(""))
	if !errors.Is(err, cheapErr) {
		t.Fatalf("completeSummarization error = %v, want the cheap route's error", err)
	}
	assertCallSequence(t, calls(), "cheap-fixture")
}
