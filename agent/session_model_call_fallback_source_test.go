package agent

// The fallback chain used to receive a message slice built eagerly on every
// round, whether or not a fallback ever ran (#6442). It now receives the
// round's unprojected source (system prompt plus expanded history) and lays its
// messages out when a fallback actually runs. These tests pin the two halves of
// that equivalence: the layout it produces is the slice the eager build
// produced, and preparing one round leaves another's source, priced route and
// projected request untouched.

import (
	"context"
	"testing"
	"time"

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

// TestCompletedRoundLeavesNoFallbackSource pins that a completed round hands
// its source to its model call and leaves no source on the session for a later
// preparation to inherit.
func TestCompletedRoundLeavesNoFallbackSource(t *testing.T) {
	t.Parallel()
	sess := newSession(t,
		withAdapter(&agenttest.ScriptedAdapter{
			Provider:  "openai",
			Responder: func(llm.Request) llm.Response { return agenttest.FinalResponse("done") },
		}),
		withConfig(SessionConfig{testOnly: testConfig{skipGitSnapshot: true}}),
	)
	// TRIPWIRE: scripted in-process adapter; 30s only catches a genuine hang.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "task", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.mu.Lock()
	sess.history = nil
	sess.mu.Unlock()
	sess.appendTurn(schema.TurnUserInput, llm.User("next round history"))
	var timings events.RoundTimings
	prepared, err := sess.prepareModelRequestWithError(ctx, 0, &timings)
	if err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
	if got := countMessageText(prepared.fallbackSource.history, "task"); got != 0 {
		t.Fatalf("a completed round left its source behind: later preparation's fallback source carried %d prior task message(s)", got)
	}
	if got := countMessageText(prepared.fallbackSource.history, "next round history"); got != 1 {
		t.Fatalf("later preparation's fallback source carried its own turn %d times, want 1", got)
	}
	if got := countMessageText(prepared.request.Messages, "next round history"); got != 1 {
		t.Fatalf("later preparation's request carried its own turn %d times, want 1", got)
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
	if first.fallbackSource.route.resolved.ModelID != firstProfile.Model() {
		t.Fatalf("first prepared route model = %q, want %q", first.fallbackSource.route.resolved.ModelID, firstProfile.Model())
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
	if second.fallbackSource.route.resolved.ModelID != secondProfile.Model() {
		t.Fatalf("second prepared route model = %q, want %q", second.fallbackSource.route.resolved.ModelID, secondProfile.Model())
	}
	if second.request.Model != secondProfile.Model() {
		t.Fatalf("second prepared request model = %q, want %q", second.request.Model, secondProfile.Model())
	}

	if got := countMessageText(first.fallbackSource.history, "first preparation history"); got != 1 {
		t.Fatalf("first fallback source lost its own history: got %d matching messages, want 1", got)
	}
	if got := countMessageText(first.fallbackSource.history, "second preparation history"); got != 0 {
		t.Fatalf("second preparation replaced the first fallback source: got %d second-history messages, want 0", got)
	}
	if got := countMessageText(first.request.Messages, "first preparation history"); got != 1 {
		t.Fatalf("first projected request lost its own history: got %d matching messages, want 1", got)
	}
	if got := countMessageText(first.request.Messages, "second preparation history"); got != 0 {
		t.Fatalf("second preparation replaced the first projected request: got %d second-history messages, want 0", got)
	}
	if got := countMessageText(second.fallbackSource.history, "second preparation history"); got != 1 {
		t.Fatalf("second fallback source carried its own history %d times, want 1", got)
	}
	if got := countMessageText(second.request.Messages, "second preparation history"); got != 1 {
		t.Fatalf("second projected request carried its own history %d times, want 1", got)
	}
}
