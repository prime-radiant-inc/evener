package model_test

import (
	"slices"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm/registry"
)

// The setter publishes before returning. Drain past the initial session
// event so a rejected pick cannot hide a later announcement behind it.
func pendingEvents(s *agent.Session) []events.SessionEvent {
	var pending []events.SessionEvent
	for len(s.Events()) > 0 {
		pending = append(pending, <-s.Events())
	}
	return pending
}

func lastChange[T any](t *testing.T, s *agent.Session) T {
	t.Helper()
	for _, ev := range slices.Backward(pendingEvents(s)) {
		if data, ok := ev.Data.(T); ok {
			return data
		}
	}
	var zero T
	t.Fatalf("no event carrying %T", zero)
	return zero
}

func TestSetModel_EmitsModelChangedEvent(t *testing.T) {
	t.Parallel()
	client, _ := agenttest.OpenAIClient()
	s := newSession(t, client, provider.NewOpenAIProfile("gpt-5.4"), agent.SessionConfig{})
	switchModel(t, s, "", "gpt-4.1-mini", "openai", "gpt-4.1-mini")

	found := lastChange[events.ModelChangedData](t, s)
	if found.OldProvider != "openai" || found.OldModel != "gpt-5.4" {
		t.Fatalf("old provider/model = %s/%s, want openai/gpt-5.4", found.OldProvider, found.OldModel)
	}
	if found.NewProvider != "openai" || found.NewModel != "gpt-4.1-mini" {
		t.Fatalf("new provider/model = %s/%s, want openai/gpt-4.1-mini", found.NewProvider, found.NewModel)
	}
	profile := s.Profile()
	if found.SupportsReasoning != profile.SupportsReasoning() {
		t.Fatalf("SupportsReasoning = %v, want %v", found.SupportsReasoning, profile.SupportsReasoning())
	}
	if want := profile.ReasoningEffortLevels(); !slices.Equal(found.ReasoningEffortLevels, want) {
		t.Fatalf("ReasoningEffortLevels = %v, want %v", found.ReasoningEffortLevels, want)
	}
}

// With no explicit effort, the event should report the new model's default.
func TestSetModel_ModelChangedEventCarriesNewDefaultEffort(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		model string
		want  string
	}{
		{model: "stated-model", want: "max"},
		{model: "thinker-model", want: "high"},
	} {
		t.Run(tc.model, func(t *testing.T) {
			t.Parallel()
			client := modelClient(t, map[string]registry.Provider{"lunaroute": {
				Base: "openai-compatible", APIKey: "test",
				Transport: registry.Transport{BaseURL: "https://lunaroute.example.com/v1"},
				Models: map[string]registry.Model{
					"plain-model":   {Caps: registry.Caps{Reasoning: new(true), EffortValues: []string{"low", "medium", "high"}}},
					"stated-model":  {Caps: registry.Caps{Reasoning: new(true), EffortValues: []string{"low", "medium", "high", "max"}, DefaultEffort: new("max")}},
					"thinker-model": {Caps: registry.Caps{Reasoning: new(true), EffortValues: []string{"high", "max"}}},
				},
			}})
			s := selectionSession(t, client, "lunaroute/plain-model")
			switchModel(t, s, "", tc.model, "lunaroute", tc.model)
			found := lastChange[events.ModelChangedData](t, s)
			if found.NewModel != tc.model || found.DefaultReasoningEffort != tc.want {
				t.Fatalf("model %q default effort %q, want %q %q", found.NewModel, found.DefaultReasoningEffort, tc.model, tc.want)
			}
		})
	}
}

func TestSetModel_FailedSwitch_DoesNotEmitModelChangedEvent(t *testing.T) {
	t.Parallel()
	s := selectionSession(t, modelClient(t, nil), "openai/gpt-5.4")
	if err := s.SetModel("", "bogus/some-model"); err == nil {
		t.Fatal("expected error from unknown instance ref")
	}
	for _, ev := range pendingEvents(s) {
		switch ev.Data.(type) {
		case events.ModelChangedData, events.NextModelChangedData:
			t.Fatalf("event %T emitted for a failed SetModel", ev.Data)
		}
	}
}

func TestSetReasoningEffort_EmitsReasoningEffortChangedEvent(t *testing.T) {
	t.Parallel()
	client, _ := agenttest.OpenAIClient()
	s := newSession(t, client, provider.NewOpenAIProfile("gpt-5.4"), agent.SessionConfig{})
	s.SetReasoningEffort("high")

	found := lastChange[events.ReasoningEffortChangedData](t, s)
	if found.ReasoningEffort != "high" {
		t.Fatalf("ReasoningEffort = %q, want %q", found.ReasoningEffort, "high")
	}
}
