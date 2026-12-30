package agent

// Each fallback lays out its own messages from the prepared round's turns.
// Preparing another round must leave those turns, the priced route and the
// primary request untouched.

import (
	"context"
	"testing"

	"primeradiant.com/evener/agent/internal/model/replay"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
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
