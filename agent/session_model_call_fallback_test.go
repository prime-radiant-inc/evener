package agent

// Fallback journeys for a prepared model call: the source identity each round
// carries, the pending source left after a completed round, continuation retry
// and the fallback chain walk.
//
// Each fallback lays out its own messages from the prepared round's turns.
// Preparing another round must leave those turns, the priced route and the
// primary request untouched.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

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
	return newSession(t,
		withAdapter(a),
		withProfile(NewOpenAIProfile("primary")),
		withConfig(SessionConfig{
			LLMRetryPolicy: &policy,
			LLMSleep:       func(context.Context, time.Duration) error { return nil },
			ModelFallbacks: fallbacks,
		}),
	)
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

// TestFallbackChain_MidChainProviderUnhealthyAbortsWalk: the primary rejects
// permanently so the chain walks, the first fallback burns its consume-phase
// streak and returns llm.ProviderUnhealthyError, and that verdict ends the
// round — the second fallback is never tried and last-error-wins does not
// replace the verdict with a later group's failure. An unhealthy verdict
// indicts the provider's transport, which every same-provider fallback shares.
func TestFallbackChain_MidChainProviderUnhealthyAbortsWalk(t *testing.T) {
	t.Parallel()
	permErr := llm.ErrorFromHTTPStatus("openai", 403, "primary denied", nil, nil)
	midStreamErr := llm.ErrorFromHTTPStatus("openai", 503, "upstream stream died", nil, nil)
	a := &scriptedStreamAdapter{
		provider: "openai",
		openErr: map[string]error{
			"primary":    permErr,
			"fallback-c": llm.ErrorFromHTTPStatus("openai", 403, "fallback-c denied", nil, nil),
		},
		script: map[string]func(*llm.ChanStream){
			"fallback-b": streamThenFail("partial draft", midStreamErr),
		},
	}
	sess := unhealthyChainSession(t, a)

	_, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), unhealthyChainRequest(), nil, ""))

	if _, ok := errors.AsType[*llm.ProviderUnhealthyError](err); !ok {
		t.Fatalf("terminal error = %v (%T), want *llm.ProviderUnhealthyError from the fallback-b group", err, err)
	}
	got := a.Models()
	// The primary's permanent rejection is not retried; fallback-b burns the
	// four-attempt consume-phase streak; fallback-c is never reached.
	want := []string{"primary", "fallback-b", "fallback-b", "fallback-b", "fallback-b"}
	if len(got) != len(want) {
		t.Fatalf("streamed models = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("streamed models = %v, want %v", got, want)
		}
	}
}

// TestFallbackChain_ResetsAssistantTextBetweenGroups: spec's "Group-transition
// reset" — OnReset only fires between attempts WITHIN one group, so a chain
// walk from a group that already delivered partial output leaves that
// partial rendered above the next group's output. Before the fallback's
// callModel runs, the session must emit EventAssistantTextReset exactly once
// so the fallback's text replaces rather than appends to the primary's
// dangling partial.
func TestFallbackChain_ResetsAssistantTextBetweenGroups(t *testing.T) {
	t.Parallel()
	permErr := llm.ErrorFromHTTPStatus("openai", 403, "primary denied", nil, nil)
	stop := llm.FinishReason{Reason: llm.FinishReasonStop, Raw: "stop"}
	a := &scriptedStreamAdapter{
		provider: "openai",
		script: map[string]func(*llm.ChanStream){
			"primary": streamThenFail("partial answer", permErr),
			"fallback-b": func(st *llm.ChanStream) {
				st.Send(llm.StreamEvent{Type: llm.StreamEventTextStart, TextID: "t0"})
				st.Send(llm.StreamEvent{Type: llm.StreamEventTextDelta, TextID: "t0", Delta: "fallback answered"})
				st.Send(llm.StreamEvent{Type: llm.StreamEventTextEnd, TextID: "t0"})
				st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &stop})
			},
		},
	}
	sess := unhealthyPrimarySession(t, a, "fallback-b")
	evs, mu, done := collectEvents(sess)

	_, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), unhealthyChainRequest(), nil, ""))
	if err != nil {
		t.Fatalf("callModelWithFallback: %v, want nil (fallback should succeed)", err)
	}

	sess.Close()
	<-done

	mu.Lock()
	var resets int
	for _, ev := range *evs {
		if ev.Kind == events.EventAssistantTextReset {
			resets++
		}
	}
	mu.Unlock()
	if resets != 1 {
		t.Fatalf("EventAssistantTextReset count = %d, want exactly 1 (once, before the fallback group runs)", resets)
	}
}

// TestFallbackChain_NoResetWhenNoGroupProducedOutput is the negative control
// for TestFallbackChain_ResetsAssistantTextBetweenGroups: the primary is
// rejected at stream open (nothing ever rendered), so the fallback's
// callModel must run with NO reset — there is nothing on screen to clear.
// Without the BestSalvage() guard, an unconditional reset would still pass
// the "exactly 1" assertion above (that test's primary always has output);
// this is the case that actually discriminates a guarded reset from an
// unconditional one.
func TestFallbackChain_NoResetWhenNoGroupProducedOutput(t *testing.T) {
	t.Parallel()
	permErr := llm.ErrorFromHTTPStatus("openai", 403, "primary denied", nil, nil)
	stop := llm.FinishReason{Reason: llm.FinishReasonStop, Raw: "stop"}
	a := &scriptedStreamAdapter{
		provider: "openai",
		openErr: map[string]error{
			"primary": permErr,
		},
		script: map[string]func(*llm.ChanStream){
			"fallback-b": func(st *llm.ChanStream) {
				st.Send(llm.StreamEvent{Type: llm.StreamEventTextStart, TextID: "t0"})
				st.Send(llm.StreamEvent{Type: llm.StreamEventTextDelta, TextID: "t0", Delta: "fallback answered"})
				st.Send(llm.StreamEvent{Type: llm.StreamEventTextEnd, TextID: "t0"})
				st.Send(llm.StreamEvent{Type: llm.StreamEventFinish, FinishReason: &stop})
			},
		},
	}
	sess := unhealthyPrimarySession(t, a, "fallback-b")
	evs, mu, done := collectEvents(sess)

	_, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), unhealthyChainRequest(), nil, ""))
	if err != nil {
		t.Fatalf("callModelWithFallback: %v, want nil (fallback should succeed)", err)
	}

	sess.Close()
	<-done

	mu.Lock()
	var resets int
	for _, ev := range *evs {
		if ev.Kind == events.EventAssistantTextReset {
			resets++
		}
	}
	mu.Unlock()
	if resets != 0 {
		t.Fatalf("EventAssistantTextReset count = %d, want 0 (the primary never rendered anything)", resets)
	}
}

// TestContinuationRecovery_SkippedOnProviderUnhealthyVerdict: the primary group
// burns its consume-phase streak and settles with llm.ProviderUnhealthyError.
// The verdict wraps its last attempt error, and that attempt error names a
// missing previous_response — so without a guard the verdict matches the
// continuation-recovery predicate *through* the wrapped error and the round
// spends a second full retry group against a provider RetryStream just declared
// unhealthy. Exactly one group must run.
func TestContinuationRecovery_SkippedOnProviderUnhealthyVerdict(t *testing.T) {
	t.Parallel()
	// A mid-stream in-band failure whose text names the anchor as missing: the
	// only error shape that reaches the recovery predicate through the verdict.
	midStreamErr := llm.ErrorFromHTTPStatus("openai", 503, "previous_response resp_anchor not found", nil, nil)
	a := &scriptedStreamAdapter{
		provider: "openai",
		script: map[string]func(*llm.ChanStream){
			"primary": streamThenFail("partial draft", midStreamErr),
		},
	}
	sess := unhealthyPrimarySession(t, a)
	drainSessionEvents(sess)

	_, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), continuationRecoveryRequest(), []llm.Message{llm.User("full history")}, ""))

	if _, ok := errors.AsType[*llm.ProviderUnhealthyError](err); !ok {
		t.Fatalf("terminal error = %v (%T), want *llm.ProviderUnhealthyError", err, err)
	}
	reqs := a.Requests()
	for _, req := range reqs {
		if req.HistoryMode == llm.HistoryModeFullHistoryFallback {
			t.Fatalf("continuation-recovery re-call issued after an unhealthy verdict (requests: %d)", len(reqs))
		}
	}
	if len(reqs) != modelRetryFailFastAfter {
		t.Fatalf("stream attempts = %d, want %d (the primary group alone)", len(reqs), modelRetryFailFastAfter)
	}
}

// TestContinuationRecovery_SkippedWithoutRetainedHistory pins the retry's own
// precondition: the rebuilt request sends the history the round retained, so a
// delta paired with none must decline rather than dispatch a message-less
// round.
func TestContinuationRecovery_SkippedWithoutRetainedHistory(t *testing.T) {
	t.Parallel()
	anchorMissing := llm.ErrorFromHTTPStatus("openai", 404, "previous_response resp_anchor not found", nil, nil)
	a := &scriptedStreamAdapter{
		provider: "openai",
		openErr:  map[string]error{"primary": anchorMissing},
	}
	policy := llm.RetryPolicy{MaxRetries: 0}
	sess := newSession(t,
		withAdapter(a),
		withProfile(NewOpenAIProfile("primary")),
		withConfig(SessionConfig{LLMRetryPolicy: &policy}),
	)
	drainSessionEvents(sess)

	_, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), continuationRecoveryRequest(), nil, ""))

	if !errors.Is(err, anchorMissing) {
		t.Fatalf("terminal error = %v, want the anchor rejection itself — a message-less recovery round would replace it", err)
	}
	for _, req := range a.Requests() {
		if req.HistoryMode == llm.HistoryModeFullHistoryFallback {
			t.Fatalf("recovery re-call issued with no retained history: %+v", req)
		}
	}
}

func TestFallbackChain_ContinuationRejectionRetriesFullHistoryBeforeModelFallback(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	continuationErr := llm.ErrorFromHTTPStatus("openai", 404, "Previous response not found", map[string]any{
		"error": map[string]any{
			"code":    "previous_response_not_found",
			"message": "Previous response not found",
			"type":    "invalid_request_error",
		},
	}, nil)

	f := &agenttest.ModelTrackingAdapter{
		Provider: "openai",
		Respond: func(req llm.Request) (llm.Response, error) {
			switch len(req.Messages) {
			case 1:
				return llm.Response{}, continuationErr
			case 2:
				if req.Model != "primary" {
					t.Fatalf("same-endpoint recovery model = %q, want primary", req.Model)
				}
				return agenttest.FinalResponse("full-history recovery answered"), nil
			default:
				t.Fatalf("unexpected request messages: %+v", req.Messages)
				return llm.Response{}, nil
			}
		},
	}
	c.Register(f)

	sess := openPrimaryFallbackSession(t, dir, c)
	defer sess.Close()
	drainSessionEvents(sess)

	req := phase8DeltaRequest()
	_, usedReq, attempt, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), req, phase8FullHistory(), ""))
	if err != nil {
		t.Fatalf("callModelWithFallback: %v", err)
	}
	if usedReq.HistoryMode != llm.HistoryModeFullHistoryFallback {
		t.Fatalf("used history mode = %q, want %q", usedReq.HistoryMode, llm.HistoryModeFullHistoryFallback)
	}
	if attempt.HistoryMode != llm.HistoryModeFullHistoryFallback {
		t.Fatalf("attempt history mode = %q, want %q", attempt.HistoryMode, llm.HistoryModeFullHistoryFallback)
	}
	requests := f.Requests()
	if len(requests) != 2 {
		t.Fatalf("request count = %d, want 2", len(requests))
	}
	if requests[0].HistoryMode != llm.HistoryModeResponsesDelta || requests[0].PreviousResponseID != "resp_phase8_anchor" {
		t.Fatalf("first request = %+v", requests[0])
	}
	if requests[1].HistoryMode != llm.HistoryModeFullHistoryFallback ||
		requests[1].PreviousResponseID != "" ||
		requests[1].Continuation != nil ||
		requestMessagesContainText(requests[1].Messages, "PHASE8_DELTA_ONLY_MARKER") ||
		!requestMessagesContainText(requests[1].Messages, "PHASE8_FULL_HISTORY_MARKER") {
		t.Fatalf("full-history retry request = %+v", requests[1])
	}
}

func TestFallbackChain_ContinuationRecoveryFailureThenModelFallback(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	continuationErr := llm.ErrorFromHTTPStatus("openai", 404, "Previous response not found", map[string]any{
		"error": map[string]any{"code": "previous_response_not_found", "message": "Previous response not found"},
	}, nil)
	recoveryErr := llm.ErrorFromHTTPStatus("openai", 403, "recovery denied", nil, nil)

	f := &agenttest.ModelTrackingAdapter{
		Provider: "openai",
		Respond: func(req llm.Request) (llm.Response, error) {
			switch req.Model {
			case "primary":
				if req.HistoryMode == llm.HistoryModeResponsesDelta {
					return llm.Response{}, continuationErr
				}
				if req.HistoryMode == llm.HistoryModeFullHistoryFallback {
					return llm.Response{}, recoveryErr
				}
			case "fallback-b":
				return agenttest.FinalResponse("fallback model answered"), nil
			}
			t.Fatalf("unexpected request: model=%q history_mode=%q", req.Model, req.HistoryMode)
			return llm.Response{}, nil
		},
	}
	c.Register(f)

	sess := openPrimaryFallbackSession(t, dir, c)
	defer sess.Close()
	drainSessionEvents(sess)

	_, usedReq, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), phase8DeltaRequest(), phase8FullHistory(), ""))
	if err != nil {
		t.Fatalf("callModelWithFallback: %v", err)
	}
	if usedReq.Model != "fallback-b" || usedReq.HistoryMode != llm.HistoryModeFullHistory {
		t.Fatalf("used request = %+v", usedReq)
	}
	got := f.Models()
	want := []string{"primary", "primary", "fallback-b"}
	if len(got) != len(want) {
		t.Fatalf("models = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("models = %v, want %v", got, want)
		}
	}
	requests := f.Requests()
	if len(requests) != 3 {
		t.Fatalf("request count = %d, want 3", len(requests))
	}
	if requests[2].HistoryMode != llm.HistoryModeFullHistory ||
		requests[2].PreviousResponseID != "" ||
		requests[2].Continuation != nil ||
		requestMessagesContainText(requests[2].Messages, "PHASE8_DELTA_ONLY_MARKER") ||
		!requestMessagesContainText(requests[2].Messages, "PHASE8_FULL_HISTORY_MARKER") {
		t.Fatalf("model fallback request = %+v", requests[2])
	}
}

func TestFallbackChain_NonContinuationErrorSkipsFullHistoryRetry(t *testing.T) {
	dir := t.TempDir()
	c := llm.NewClient()

	invalidErr := llm.ErrorFromHTTPStatus("openai", 422, "input item is invalid", map[string]any{
		"error": map[string]any{"code": "invalid_request_error", "message": "input item is invalid"},
	}, nil)

	f := &agenttest.ModelTrackingAdapter{
		Provider: "openai",
		Respond: func(req llm.Request) (llm.Response, error) {
			switch req.Model {
			case "primary":
				return llm.Response{}, invalidErr
			case "fallback-b":
				return agenttest.FinalResponse("fallback model answered"), nil
			}
			t.Fatalf("unexpected model %q", req.Model)
			return llm.Response{}, nil
		},
	}
	c.Register(f)

	sess := openPrimaryFallbackSession(t, dir, c)
	defer sess.Close()
	drainSessionEvents(sess)

	_, _, _, _, err := sess.callModelWithFallback(context.Background(), directPreparedModelCall(sess, NewOpenAIProfile("primary"), phase8DeltaRequest(), phase8FullHistory(), ""))
	if err != nil {
		t.Fatalf("callModelWithFallback: %v", err)
	}
	got := f.Models()
	want := []string{"primary", "fallback-b"}
	if len(got) != len(want) {
		t.Fatalf("models = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("models = %v, want %v", got, want)
		}
	}
	requests := f.Requests()
	if len(requests) != 2 {
		t.Fatalf("request count = %d, want 2", len(requests))
	}
	if requests[1].HistoryMode != llm.HistoryModeFullHistory ||
		requests[1].PreviousResponseID != "" ||
		requests[1].Continuation != nil ||
		requestMessagesContainText(requests[1].Messages, "PHASE8_DELTA_ONLY_MARKER") ||
		!requestMessagesContainText(requests[1].Messages, "PHASE8_FULL_HISTORY_MARKER") {
		t.Fatalf("model fallback request = %+v", requests[1])
	}
}

func phase8DeltaRequest() llm.Request {
	return llm.Request{
		Provider:           "openai",
		Model:              "primary",
		HistoryMode:        llm.HistoryModeResponsesDelta,
		PreviousResponseID: "resp_phase8_anchor",
		Continuation: &llm.ContinuationMetadata{
			PreviousResponseIDHash: "cont-handle-v1:response_id:phase8",
		},
		Messages: []llm.Message{
			llm.User("PHASE8_DELTA_ONLY_MARKER"),
		},
	}
}

// phase8FullHistory is the message list the round kept when it cut the delta:
// callModelWithFallback's own parameter now, never a request field.
func phase8FullHistory() []llm.Message {
	return []llm.Message{
		llm.User("PHASE8_FULL_HISTORY_MARKER"),
		llm.Assistant("prior assistant"),
	}
}
