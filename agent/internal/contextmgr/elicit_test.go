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
	client := llm.NewClient()
	client.Register(adapter)
	cm := NewManager(NewOpenAIProfile("gpt-5.2"), client, newAuxCaller(client))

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
	client := llm.NewClient()
	client.Register(adapter)
	cm := NewManager(NewOpenAIProfile("gpt-5.2"), client, newAuxCaller(client))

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
