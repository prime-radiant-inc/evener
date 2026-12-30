package contextmgr

import (
	"context"
	"errors"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

func newElicitManager(adapter *stubSummarizeAdapter) *Manager {
	client := llm.NewClient()
	client.Register(adapter)
	return NewManager(NewOpenAIProfile("gpt-5.2"), client, newAuxCaller(client))
}

// TestElicitNote_ListsLoadedSkills proves the typed loaded-skill metadata from
// successful session inventory crosses the real provider wire: the elicitation
// request carries each skill's canonical name and description, plus the
// selection-block protocol token, so the model can answer with one
// <skill-reload-selection> block.
func TestElicitNote_ListsLoadedSkills(t *testing.T) {
	adapter := &stubSummarizeAdapter{
		name: "openai",
		respFn: func(req llm.Request) (llm.Response, error) {
			prompt := req.Messages[0].Text()
			if !strings.Contains(prompt, "scope:probe") || !strings.Contains(prompt, "opaque-probe-description") {
				t.Errorf("elicitation prompt missing the loaded skill metadata")
			}
			if !strings.Contains(prompt, "skill-reload-selection") {
				t.Errorf("elicitation prompt missing the selection-block protocol token")
			}
			if !req.DisablePromptCache {
				t.Errorf("ElicitNote DisablePromptCache = false, want true")
			}
			return llm.Response{Message: llm.Assistant("- keep it")}, nil
		},
	}
	cm := newElicitManager(adapter)

	got, err := cm.ElicitNote(context.Background(),
		[]schema.Turn{{Kind: schema.TurnUserInput, Message: llm.User("work in progress")}},
		[]schema.SkillInventorySummary{{Name: "scope:probe", Description: "opaque-probe-description", Availability: "ordinary", HasOrdinary: true}},
	)
	if err != nil {
		t.Fatalf("ElicitNote: %v", err)
	}
	if got != "- keep it" {
		t.Fatalf("note = %q, want the trimmed bullet list", got)
	}
}

// TestElicitNote_NoLoadedSkillsOmitsSelectionProtocol: with no successfully
// loaded skills the prompt must not request a structured selection — there is
// nothing to select and no reload any block could authorize.
func TestElicitNote_NoLoadedSkillsOmitsSelectionProtocol(t *testing.T) {
	adapter := &stubSummarizeAdapter{
		name: "openai",
		respFn: func(req llm.Request) (llm.Response, error) {
			if strings.Contains(req.Messages[0].Text(), "skill-reload-selection") {
				t.Errorf("elicitation prompt requested a selection with no loaded skills")
			}
			return llm.Response{Message: llm.Assistant("- keep it")}, nil
		},
	}
	cm := newElicitManager(adapter)

	if _, err := cm.ElicitNote(context.Background(), nil, nil); err != nil {
		t.Fatalf("ElicitNote: %v", err)
	}
}

// With no model to ask, ElicitNote reports it without calling a provider.
func TestElicitNote_NoModelFailsWithoutACall(t *testing.T) {
	calls := 0
	client := llm.NewClient()
	client.Register(&stubSummarizeAdapter{
		name: "openai",
		respFn: func(llm.Request) (llm.Response, error) {
			calls++
			return llm.Response{Message: llm.Assistant("- note")}, nil
		},
	})
	// A record with no model id: the degenerate profile that routes nowhere.
	profile := provider.FromResolved(registry.Resolved{Instance: "openai"}, nil)
	cm := NewManager(profile, client, newAuxCaller(client))

	if _, err := cm.ElicitNote(context.Background(), []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("remember"))}, nil); err == nil {
		t.Fatal("ElicitNote succeeded with no model")
	}
	if calls != 0 {
		t.Fatalf("provider calls = %d, want 0", calls)
	}
}

// A provider failure on the only route is the elicitation's failure, not an
// empty note.
func TestElicitNote_ProviderFailureIsReturned(t *testing.T) {
	providerErr := errors.New("provider unavailable")
	client := llm.NewClient()
	client.Register(&stubSummarizeAdapter{
		name: "openai",
		respFn: func(llm.Request) (llm.Response, error) {
			return llm.Response{}, providerErr
		},
	})
	cm := NewManager(testProfile("openai", "gpt-5.2", 1_000), client, newAuxCaller(client))

	note, err := cm.ElicitNote(context.Background(), []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("remember"))}, nil)
	if !errors.Is(err, providerErr) || note != "" {
		t.Fatalf("ElicitNote = %q, %v, want the provider's error and no note", note, err)
	}
}

// TestElicitNote_RequiresClient covers the no-client guard in ElicitNote.
func TestElicitNote_RequiresClient(t *testing.T) {
	cm := NewManager(testProfile("openai", "gpt-5.2", 1_000), nil, newAuxCaller(nil))
	if _, err := cm.ElicitNote(context.Background(), nil, nil); err == nil {
		t.Fatal("ElicitNote with no client: want an error")
	}
}

// TestElicitNote_Success covers the happy path of ElicitNote: the model's bullet
// list is returned trimmed, and the rendered history reaches the prompt.
func TestElicitNote_Success(t *testing.T) {
	adapter := &stubSummarizeAdapter{
		name: "openai",
		respFn: func(req llm.Request) (llm.Response, error) {
			if !strings.Contains(req.Messages[0].Text(), "secret-token-XYZ") {
				t.Errorf("prompt missing the history detail; got %q", req.Messages[0].Text())
			}
			return llm.Response{Message: llm.Assistant("  - keep secret-token-XYZ\n")}, nil
		},
	}
	cm := newElicitManager(adapter)

	history := []schema.Turn{
		{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed("c1", "shell", "API key is secret-token-XYZ", false)},
	}
	got, err := cm.ElicitNote(context.Background(), history, nil)
	if err != nil {
		t.Fatalf("ElicitNote: %v", err)
	}
	if got != "- keep secret-token-XYZ" {
		t.Errorf("note = %q, want the trimmed bullet list", got)
	}
}

// TestElicitNote_FallsBackAcrossModels covers the model-fallback loop: a configured cheap route that returns a
// fallback-eligible error (HTTP 400) is retried on the active route.
func TestElicitNote_FallsBackAcrossModels(t *testing.T) {
	cheapCalled, activeCalled := false, false
	cheap := &stubSummarizeAdapter{
		name: "anthropic",
		respFn: func(req llm.Request) (llm.Response, error) {
			cheapCalled = true
			if !req.DisablePromptCache {
				t.Errorf("cheap ElicitNote DisablePromptCache = false, want true")
			}
			return llm.Response{}, llm.ErrorFromHTTPStatus("anthropic", 400, "bad request", nil, nil)
		},
	}
	active := &stubSummarizeAdapter{
		name: "openai",
		respFn: func(req llm.Request) (llm.Response, error) {
			activeCalled = true
			if !req.DisablePromptCache {
				t.Errorf("fallback ElicitNote DisablePromptCache = false, want true")
			}
			return llm.Response{Message: llm.Assistant("- survived")}, nil
		},
	}
	client := llm.NewClient()
	client.Register(cheap)
	client.Register(active)

	profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "anthropic/claude-haiku-4-5-20251001")
	cm := NewManager(profile, client, newAuxCaller(client))

	got, err := cm.ElicitNote(context.Background(), []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("do the thing")},
	}, nil)
	if err != nil {
		t.Fatalf("ElicitNote: %v", err)
	}
	if !cheapCalled || !activeCalled {
		t.Errorf("fallback not exercised: cheapCalled=%v activeCalled=%v", cheapCalled, activeCalled)
	}
	if got != "- survived" {
		t.Errorf("note = %q, want the active-route result", got)
	}
}

func TestElicitNoteRemembersARefusedCheapModel(t *testing.T) {
	cheapCalls, activeCalls := 0, 0
	cheap := &stubSummarizeAdapter{name: "anthropic", respFn: func(llm.Request) (llm.Response, error) {
		cheapCalls++
		return llm.Response{}, llm.ErrorFromHTTPStatus("anthropic", 400, "The provided model identifier is invalid.", nil, nil)
	}}
	active := &stubSummarizeAdapter{name: "openai", respFn: func(llm.Request) (llm.Response, error) {
		activeCalls++
		return llm.Response{Message: llm.Assistant("- survived")}, nil
	}}
	client := llm.NewClient()
	client.Register(cheap)
	client.Register(active)
	cm := NewManager(WithCheapModel(NewOpenAIProfile("gpt-5.2"), "anthropic/haiku"), client, newAuxCaller(client))

	for range 2 {
		if _, err := cm.ElicitNote(context.Background(), nil, nil); err != nil {
			t.Fatalf("ElicitNote: %v", err)
		}
	}
	if cheapCalls != 1 || activeCalls != 2 {
		t.Fatalf("calls = cheap:%d active:%d, want cheap:1 active:2", cheapCalls, activeCalls)
	}
}

// TestElicitNoteDoesNotRepeatARouteTheCheapCallerAlreadyRan pins the seam
// between the two fallback ladders: once the cheap model is latched as refused,
// the cheap caller runs the session model itself, so a fallback-eligible failure
// there is terminal. Re-running the summarizer's own session-model route on top
// would bill the same doomed request twice.
func TestElicitNoteDoesNotRepeatARouteTheCheapCallerAlreadyRan(t *testing.T) {
	activeCalls := 0
	cheap := &stubSummarizeAdapter{name: "anthropic", respFn: func(llm.Request) (llm.Response, error) {
		return llm.Response{}, llm.ErrorFromHTTPStatus("anthropic", 400, "The provided model identifier is invalid.", nil, nil)
	}}
	active := &stubSummarizeAdapter{name: "openai", respFn: func(llm.Request) (llm.Response, error) {
		activeCalls++
		if activeCalls == 1 {
			return llm.Response{Message: llm.Assistant("- survived")}, nil
		}
		return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 400, "active unavailable", nil, nil)
	}}
	client := llm.NewClient()
	client.Register(cheap)
	client.Register(active)
	cm := NewManager(WithCheapModel(NewOpenAIProfile("gpt-5.2"), "anthropic/haiku"), client, newAuxCaller(client))

	// First call latches the cheap refusal by succeeding on the session model.
	if _, err := cm.ElicitNote(context.Background(), nil, nil); err != nil {
		t.Fatalf("first ElicitNote: %v", err)
	}
	if _, err := cm.ElicitNote(context.Background(), nil, nil); err == nil {
		t.Fatal("second ElicitNote succeeded, want the session-model failure")
	}
	if activeCalls != 2 {
		t.Fatalf("session-model calls = %d, want 2 (one per elicitation)", activeCalls)
	}
}
