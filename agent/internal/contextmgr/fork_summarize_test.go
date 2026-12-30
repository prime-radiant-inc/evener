package contextmgr

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/sessionlog"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// stubSummarizeAdapter (the minimal llm provider stub) lives in
// testhelpers_test.go, shared with the strategy tests.

func TestForkSummarize_RoutesToCheapProvider(t *testing.T) {
	// A configured cross-provider cheap model must route the summarize side call
	// to the cheap provider, not the active provider.
	entry := sessionlog.SessionLogEntry{Action: "shell", Summary: "ok", Outcome: "success"}
	entryJSON, _ := json.Marshal(entry)

	mainAdapter := &stubSummarizeAdapter{
		name: "openai",
		respFn: func(req llm.Request) (llm.Response, error) {
			t.Errorf("summarize routed to active provider %q, want cheap provider anthropic", req.Provider)
			return llm.Response{Message: llm.Assistant(string(entryJSON))}, nil
		},
	}
	cheapAdapter := &stubSummarizeAdapter{
		name: "anthropic",
		respFn: func(req llm.Request) (llm.Response, error) {
			if req.Model != "claude-haiku-4-5-20251001" {
				t.Errorf("model = %q, want claude-haiku-4-5-20251001", req.Model)
			}
			return llm.Response{Message: llm.Assistant(string(entryJSON))}, nil
		},
	}
	client := llm.NewClient()
	client.Register(mainAdapter)
	client.Register(cheapAdapter)

	profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "anthropic/claude-haiku-4-5-20251001")
	turns := []schema.Turn{
		{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed("c1", "shell", "PASS", false)},
	}

	if _, err := forkSummarize(context.Background(), newAuxCaller(client), profile, turns, 1); err != nil {
		t.Fatalf("forkSummarize: %v", err)
	}
	if cheapAdapter.lastReq.Provider != "anthropic" {
		t.Fatalf("cheap adapter saw provider %q, want anthropic", cheapAdapter.lastReq.Provider)
	}
}

func TestForkSummarize_Success(t *testing.T) {
	entry := sessionlog.SessionLogEntry{
		Action:       "shell",
		Summary:      "Ran go test ./... and all tests passed.",
		Outcome:      "success",
		FilesTouched: []string{"main.go"},
	}
	entryJSON, _ := json.Marshal(entry)

	adapter := &stubSummarizeAdapter{
		name: "openai",
		respFn: func(req llm.Request) (llm.Response, error) {
			return llm.Response{Message: llm.Assistant(string(entryJSON))}, nil
		},
	}
	client := llm.NewClient()
	client.Register(adapter)

	profile := NewOpenAIProfile("gpt-5.2")
	turns := []schema.Turn{
		{Kind: schema.TurnAssistant, Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
					ID:        "c1",
					Name:      "shell",
					Arguments: json.RawMessage(`{"command":"go test ./..."}`),
				}},
			},
		}},
		{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed("c1", "shell", "PASS", false)},
	}

	got, err := forkSummarize(context.Background(), newAuxCaller(client), profile, turns, 7)
	if err != nil {
		t.Fatalf("forkSummarize: %v", err)
	}

	if got.Turn != 7 {
		t.Errorf("Turn = %d, want 7", got.Turn)
	}
	if got.Action != "shell" {
		t.Errorf("Action = %q, want %q", got.Action, "shell")
	}
	if got.Outcome != "success" {
		t.Errorf("Outcome = %q, want %q", got.Outcome, "success")
	}
	if got.Summary != entry.Summary {
		t.Errorf("Summary = %q, want %q", got.Summary, entry.Summary)
	}
	if len(got.FilesTouched) != 1 || got.FilesTouched[0] != "main.go" {
		t.Errorf("FilesTouched = %v, want [main.go]", got.FilesTouched)
	}
}

func TestForkSummarize_Failure(t *testing.T) {
	entry := sessionlog.SessionLogEntry{
		Action:       "shell",
		Summary:      "Ran tests but compilation failed.",
		Outcome:      "failure",
		FilesTouched: []string{"main.go"},
		Failures:     []string{"./main.go:42:5: undefined: foo"},
	}
	entryJSON, _ := json.Marshal(entry)

	adapter := &stubSummarizeAdapter{
		name: "openai",
		respFn: func(req llm.Request) (llm.Response, error) {
			return llm.Response{Message: llm.Assistant(string(entryJSON))}, nil
		},
	}
	client := llm.NewClient()
	client.Register(adapter)

	profile := NewOpenAIProfile("gpt-5.2")
	turns := []schema.Turn{
		{Kind: schema.TurnAssistant, Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
					ID:        "c1",
					Name:      "shell",
					Arguments: json.RawMessage(`{"command":"go build ./..."}`),
				}},
			},
		}},
		{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed("c1", "shell", "./main.go:42:5: undefined: foo", true)},
	}

	got, err := forkSummarize(context.Background(), newAuxCaller(client), profile, turns, 12)
	if err != nil {
		t.Fatalf("forkSummarize: %v", err)
	}

	if got.Outcome != "failure" {
		t.Errorf("Outcome = %q, want %q", got.Outcome, "failure")
	}
	if len(got.Failures) != 1 {
		t.Fatalf("Failures len = %d, want 1", len(got.Failures))
	}
	if got.Failures[0] != "./main.go:42:5: undefined: foo" {
		t.Errorf("Failures[0] = %q, want exact error text", got.Failures[0])
	}
	if got.Turn != 12 {
		t.Errorf("Turn = %d, want 12", got.Turn)
	}
}

func TestForkSummarize_MalformedJSON(t *testing.T) {
	adapter := &stubSummarizeAdapter{
		name: "openai",
		respFn: func(req llm.Request) (llm.Response, error) {
			return llm.Response{Message: llm.Assistant("this is not JSON at all")}, nil
		},
	}
	client := llm.NewClient()
	client.Register(adapter)

	profile := NewOpenAIProfile("gpt-5.2")
	turns := []schema.Turn{
		{Kind: schema.TurnAssistant, Message: llm.Assistant("I'll read the file")},
	}

	_, err := forkSummarize(context.Background(), newAuxCaller(client), profile, turns, 1)
	if err == nil {
		t.Fatal("expected error for malformed JSON response, got nil")
	}
}

func TestForkSummarize_ExtractsAction(t *testing.T) {
	// The LLM returns JSON where action matches the tool call name.
	adapter := &stubSummarizeAdapter{
		name: "openai",
		respFn: func(req llm.Request) (llm.Response, error) {
			entry := sessionlog.SessionLogEntry{
				Action:  "edit_file",
				Summary: "Edited main.go to fix typo.",
				Outcome: "success",
			}
			b, _ := json.Marshal(entry)
			return llm.Response{Message: llm.Assistant(string(b))}, nil
		},
	}
	client := llm.NewClient()
	client.Register(adapter)

	profile := NewOpenAIProfile("gpt-5.2")
	turns := []schema.Turn{
		{Kind: schema.TurnAssistant, Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
					ID:        "c1",
					Name:      "edit_file",
					Arguments: json.RawMessage(`{"file_path":"main.go","old_string":"tpyo","new_string":"typo"}`),
				}},
			},
		}},
		{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed("c1", "edit_file", "OK", false)},
	}

	got, err := forkSummarize(context.Background(), newAuxCaller(client), profile, turns, 3)
	if err != nil {
		t.Fatalf("forkSummarize: %v", err)
	}

	if got.Action != "edit_file" {
		t.Errorf("Action = %q, want %q", got.Action, "edit_file")
	}
}

func TestForkSummarize_UsesCheapModel(t *testing.T) {
	// Configure an explicit cheap model so the test is independent of provider
	// defaults. If forkSummarize routes to the main model ("gpt-5.2") instead
	// of the configured cheap model, the assertion will catch it.
	const cheapModel = "gpt-test-cheap"
	adapter := &stubSummarizeAdapter{
		name: "openai",
		respFn: func(req llm.Request) (llm.Response, error) {
			if req.Model != cheapModel {
				t.Errorf("expected cheap model %q, got %q", cheapModel, req.Model)
			}
			entry := sessionlog.SessionLogEntry{
				Action:  "shell",
				Summary: "test",
				Outcome: "success",
			}
			b, _ := json.Marshal(entry)
			return llm.Response{Message: llm.Assistant(string(b))}, nil
		},
	}
	client := llm.NewClient()
	client.Register(adapter)

	profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), cheapModel)
	turns := []schema.Turn{
		{Kind: schema.TurnAssistant, Message: llm.Assistant("done")},
	}

	_, err := forkSummarize(context.Background(), newAuxCaller(client), profile, turns, 1)
	if err != nil {
		t.Fatalf("forkSummarize: %v", err)
	}
}

func TestForkSummarize_LLMError(t *testing.T) {
	adapter := &stubSummarizeAdapter{
		name: "openai",
		respFn: func(req llm.Request) (llm.Response, error) {
			return llm.Response{}, errors.New("rate limited")
		},
	}
	client := llm.NewClient()
	client.Register(adapter)

	profile := NewOpenAIProfile("gpt-5.2")
	turns := []schema.Turn{
		{Kind: schema.TurnAssistant, Message: llm.Assistant("hello")},
	}

	_, err := forkSummarize(context.Background(), newAuxCaller(client), profile, turns, 1)
	if err == nil {
		t.Fatal("expected error when LLM returns error, got nil")
	}
}

// Models often wrap the JSON entry in a markdown code fence despite being told
// not to: the fence is stripped and the entry still reaches the log.
func TestForkSummarize_AcceptsAFencedReply(t *testing.T) {
	entryJSON, _ := json.Marshal(sessionlog.SessionLogEntry{Action: "shell", Summary: "FENCED_ENTRY_SENTINEL", Outcome: "success"})
	client := llm.NewClient()
	client.Register(&stubSummarizeAdapter{
		name: "openai",
		respFn: func(llm.Request) (llm.Response, error) {
			return llm.Response{Message: llm.Assistant("```json\n" + string(entryJSON) + "\n```")}, nil
		},
	})

	got, err := forkSummarize(context.Background(), newAuxCaller(client), NewOpenAIProfile("gpt-5.2"), []schema.Turn{
		{Kind: schema.TurnAssistant, Message: llm.Assistant("worked")},
	}, 4)
	if err != nil {
		t.Fatalf("forkSummarize: %v", err)
	}
	if got.Summary != "FENCED_ENTRY_SENTINEL" || got.Turn != 4 {
		t.Fatalf("entry = %+v, want the fenced entry stamped with turn 4", got)
	}
}

// The fork summarizer sees what the action ran and how it ended: the tool
// call's arguments and the result's content reach its prompt, and a failed
// result reads differently from a successful one with the same content.
func TestBuildSummarizePrompt_CarriesToolCallsAndFlagsFailedResults(t *testing.T) {
	call := schema.Turn{Kind: schema.TurnAssistant, Message: llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
			ID:        "c1",
			Name:      "shell",
			Arguments: json.RawMessage(`{"command":"echo ARGUMENT_SENTINEL"}`),
		}}},
	}}
	promptFor := func(isError bool) string {
		return buildSummarizePrompt([]schema.Turn{
			call,
			{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed("c1", "shell", "RESULT_SENTINEL", isError)},
		})
	}

	succeeded, failed := promptFor(false), promptFor(true)
	for name, prompt := range map[string]string{"success": succeeded, "failure": failed} {
		for _, want := range []string{"ARGUMENT_SENTINEL", "RESULT_SENTINEL"} {
			if !strings.Contains(prompt, want) {
				t.Errorf("%s prompt lacks %s:\n%s", name, want, prompt)
			}
		}
	}
	if succeeded == failed {
		t.Fatal("a failed tool result renders the same as a successful one")
	}
}

// TestBuildSummarizePrompt_RendersUserAndSteering pins the user-input and
// steering branches plus truncation in buildSummarizePrompt.
func TestBuildSummarizePrompt_RendersUserAndSteering(t *testing.T) {
	longText := strings.Repeat("x", 600)
	turns := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User(longText)},
		{Kind: schema.TurnSteering, Message: llm.User("be careful with deletes")},
	}
	out := buildSummarizePrompt(turns)
	if readHelperPromptLayout(out).count("User") != 1 {
		t.Error("prompt missing the User entry")
	}
	if !strings.Contains(out, helperEntry("System", "be careful with deletes")) {
		t.Error("prompt missing the steering System entry")
	}
	if !strings.Contains(out, "...") {
		t.Error("long user text was not truncated")
	}
	// The 600-char body must be truncated to the 500-char limit + ellipsis.
	if strings.Contains(out, longText) {
		t.Error("untruncated 600-char body leaked into the prompt")
	}
}

// TestStripCodeFence covers stripCodeFence including the fenced branch.
func TestStripCodeFence(t *testing.T) {
	if got := StripCodeFence("{\"a\":1}"); got != `{"a":1}` {
		t.Errorf("unfenced input = %q, want unchanged", got)
	}
	fenced := "```json\n{\"a\":1}\n```"
	if got := StripCodeFence(fenced); got != `{"a":1}` {
		t.Errorf("fenced input = %q, want the inner JSON", got)
	}
}
