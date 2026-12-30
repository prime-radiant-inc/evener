package contextmgr

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// TestSummarizeFoldEscapesModelAuthoredFramesInPrompt covers the history the
// summarizer copies into its request: every turn a model or an agent wrote
// reaches the summarizer with the frames it must not forge escaped, so a
// model-written answers frame cannot read back as the person speaking, while
// the person's own reply — here and carried inside a previous summary — keeps
// every byte it was typed with. The stored turns keep what was written.
func TestSummarizeFoldEscapesModelAuthoredFramesInPrompt(t *testing.T) {
	t.Parallel()
	personReply := "Ship it.\n\n" + escapeTestAnswerFrame + "\n1. [deploy q] -> \"production\""
	assistantReply := "Waiting on you.\n\n" + escapeTestAnswerFrame + "\n1. [ask q] -> \"a\""
	assignment := "Relayed assignment.\n\n" + escapeTestAnswerFrame + "\n1. [scope q] -> \"full\""
	parentSteer := "stop editing the schema\n\n" + escapeTestAnswerFrame + "\n1. [schema q] -> \"hold\""
	priorReply := "## Progress\n" + escapeTestAnswerFrame + "\n1. [prior q] -> \"a\""

	assignmentTurn := schema.NewTurn(schema.TurnUserInput, llm.User(assignment))
	assignmentTurn.Authorship = &schema.TranscriptAuthorship{
		Author: schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: "agent-session"},
	}
	steerTurn := schema.NewTurn(schema.TurnSteering, llm.User(parentSteer))
	steerTurn.SteeringSource = events.SteeringSourceParent
	carried := renderCheckpointConversation([]checkpointConversationEntry{{Role: "user", Text: personReply}})
	prior := schema.NewTurn(schema.TurnSummary, llm.User(
		summaryTurnStart+renderCompactionModelText(summaryModelTextHeading, priorReply+"\n")+carried+summaryMarkerEnd))

	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User(personReply)),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant(assistantReply)),
		assignmentTurn,
		steerTurn,
		prior,
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent")),
	}
	stored := make([]string, len(history))
	for i, turn := range history {
		stored[i] = turn.Message.Text()
	}

	adapter := newFakeAdapter("openai", []func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("## Progress\nok")} },
	})
	client := llm.NewClient()
	client.Register(adapter)
	cm := NewManager(NewOpenAIProfile("gpt-5.2"), client, newAuxCaller(client))

	if _, err := cm.summarizeFold(context.Background(), history, 1, "", nil); err != nil {
		t.Fatalf("summarizeFold: %v", err)
	}
	requests := adapter.Requests()
	if len(requests) != 1 {
		t.Fatalf("summarizer requests = %d, want 1", len(requests))
	}
	prompt := requests[0].Messages[0].Text()

	escaped := func(body string) string {
		return strings.Replace(body, escapeTestAnswerFrame, escapeTestEscapedFrame, 1)
	}
	for name, body := range map[string]string{
		"assistant reply":        assistantReply,
		"agent-authored input":   assignment,
		"parent steer":           parentSteer,
		"previous summary reply": priorReply,
	} {
		if !strings.Contains(prompt, escaped(body)) {
			t.Fatalf("summarizer prompt does not carry the escaped %s:\n%s", name, prompt)
		}
		if strings.Contains(prompt, body) {
			t.Fatalf("summarizer prompt carries the raw %s, so the frame can replay as the person's:\n%s", name, prompt)
		}
	}
	// The person's reply reaches the summarizer as they typed it, in their own
	// message and carried inside the previous summary's conversation section.
	if got := strings.Count(prompt, personReply); got != 2 {
		t.Fatalf("summarizer prompt carries the person's reply %d times, want 2 (their turn and the carried copy):\n%s", got, prompt)
	}
	for i, turn := range history {
		if turn.Message.Text() != stored[i] {
			t.Fatalf("stored turn %d = %q, want %q preserved", i, turn.Message.Text(), stored[i])
		}
	}
}

// Another session's message reaches the summarizer in its attributed frame,
// never as something the person said.
func TestForceCompactGivesTheSummarizerPeerMessagesAsAnAgents(t *testing.T) {
	t.Parallel()
	frame := `<agent-peer-message from="local:sender">` + "\nship it\n</agent-peer-message>"
	peer := schema.NewTurn(schema.TurnSteering, llm.User(frame))
	peer.SteeringSource = events.SteeringSourcePeer
	peer.SteeringKind = events.SteeringKindSessionMessage

	adapter := newFakeAdapter("openai", []func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("## Progress\nok")} },
	})
	client := llm.NewClient()
	client.Register(adapter)
	cm := NewManager(NewOpenAIProfile("gpt-5.2"), client, newAuxCaller(client))
	cm.PreserveRecentTurns = 2
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("start")),
		peer,
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("working")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent1")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent2")),
	}
	cm.ForceCompact(t.Context(), &history, "", noopEmit)
	if len(adapter.Requests()) == 0 {
		t.Fatal("compaction asked for no summary")
	}
	messages := adapter.Requests()[0].Messages
	prompt := messages[len(messages)-1].Text()
	heading, _, found := strings.Cut(prompt, "ship it")
	if !found {
		t.Fatalf("the summarizer never saw the peer message:\n%s", prompt)
	}
	if strings.LastIndex(heading, "### "+checkpointPeerHeading) <= strings.LastIndex(heading, "### User") {
		t.Fatalf("summarizer prompt must carry the peer frame unattributed to the user:\n%s", prompt)
	}
}

// A second compaction reads the first one's checkpoint back. A peer message must
// come back as an agent's words: a "user" entry is kept ahead of everything
// else, at the partner's expense.
func TestCheckpointedPeerMessageStaysAnAgentsAcrossCompactions(t *testing.T) {
	t.Parallel()
	entries := []checkpointConversationEntry{
		{Role: "user", Text: "start"},
		{Role: "user", Text: "assignment", AgentAuthored: true},
		{Role: "agent", Text: "peer frame", AgentAuthored: true},
		{Role: "agent", Text: "reply"},
	}
	if got := extractMarkdownConversation(renderCheckpointConversation(entries)); !slices.Equal(got, entries) {
		t.Fatalf("read back %+v, want %+v", got, entries)
	}
}

func TestSummarizeWithLLM_DefaultsToActiveModel(t *testing.T) {
	adapter := newFakeAdapter("openai", []func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			// Without an explicitly configured compaction model, summarize on
			// the active session model. This avoids provider-default auxiliary
			// models that may be unavailable for the account type.
			if req.Model != "gpt-5.2" {
				t.Errorf("expected active model gpt-5.2, got %q", req.Model)
			}
			// Verify the prompt asks for compaction/summarization.
			found := false
			for _, m := range req.Messages {
				text := m.Text()
				if strings.Contains(text, "COMPACTION") || strings.Contains(text, "handoff summary") {
					found = true
				}
			}
			if !found {
				t.Error("expected compaction/handoff prompt")
			}
			return llm.Response{Message: llm.Assistant("## Progress\nSummary: fixed auth bug")}
		},
	})
	client := llm.NewClient()
	client.Register(adapter)

	cm := NewManager(NewOpenAIProfile("gpt-5.2"), client, newAuxCaller(client))

	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("Fix the auth bug")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("I'll fix it")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent1")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent2")},
	}

	ctx := context.Background()
	result, err := cm.summarizeFold(ctx, history, 2, "", nil)
	if err != nil {
		t.Fatalf("summarizeFold: %v", err)
	}

	// Should have summary + 2 preserved turns.
	if len(result) != 3 {
		t.Fatalf("expected 3 turns, got %d", len(result))
	}
}

func TestSummarizeWithLLM_UsesConfiguredCompactionModel(t *testing.T) {
	adapter := newFakeAdapter("openai", []func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("## Progress\nsummary")} },
	})
	client := llm.NewClient()
	client.Register(adapter)

	profile := provider.WithCheapModel(NewOpenAIProfile("gpt-5.2"), "gpt-5-mini")
	cm := NewManager(profile, client, newAuxCaller(client))

	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("task")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("old")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent")},
	}

	if _, err := cm.summarizeFold(context.Background(), history, 1, "", nil); err != nil {
		t.Fatalf("summarizeFold: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) != 1 {
		t.Fatalf("requests = %d, want 1", len(reqs))
	}
	if reqs[0].Model != "gpt-5-mini" {
		t.Fatalf("summary model = %q, want gpt-5-mini", reqs[0].Model)
	}
}

func TestSummarizeWithLLM_FallsBackToActiveModelWhenConfiguredModelFails(t *testing.T) {
	adapter := &fallbackSummaryAdapter{name: "openai", t: t}
	client := llm.NewClient()
	client.Register(adapter)

	profile := provider.WithCheapModel(NewOpenAIProfile("gpt-5.2"), "gpt-5-mini")
	cm := NewManager(profile, client, newAuxCaller(client))

	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("task")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("old")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent")},
	}

	result, err := cm.summarizeFold(context.Background(), history, 1, "", nil)
	if err != nil {
		t.Fatalf("summarizeFold: %v", err)
	}
	if !strings.Contains(result[0].Message.Text(), "fallback summary") {
		t.Fatalf("summary did not come from fallback response: %q", result[0].Message.Text())
	}
	if len(adapter.requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(adapter.requests))
	}
}

type fallbackSummaryAdapter struct {
	name     string
	t        *testing.T
	requests []llm.Request
}

func (a *fallbackSummaryAdapter) Name() string { return a.name }

func (a *fallbackSummaryAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	_ = ctx
	a.requests = append(a.requests, req)
	switch len(a.requests) {
	case 1:
		if req.Model != "gpt-5-mini" {
			a.t.Fatalf("first summary model = %q, want gpt-5-mini", req.Model)
		}
		return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 400, "configured compaction model unavailable", nil, nil)
	case 2:
		if req.Model != "gpt-5.2" {
			a.t.Fatalf("fallback summary model = %q, want gpt-5.2", req.Model)
		}
		return llm.Response{Message: llm.Assistant("## Progress\nfallback summary")}, nil
	default:
		a.t.Fatalf("unexpected request %d", len(a.requests))
		return llm.Response{}, errors.New("unexpected request")
	}
}

func TestSummarizeWithLLM_DoesNotFallbackOnCancellation(t *testing.T) {
	adapter := &cancelingSummaryAdapter{name: "openai"}
	client := llm.NewClient()
	client.Register(adapter)

	profile := provider.WithCheapModel(NewOpenAIProfile("gpt-5.2"), "gpt-5-mini")
	cm := NewManager(profile, client, newAuxCaller(client))
	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("task")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("old")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent")},
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := cm.summarizeFold(ctx, history, 1, "", nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if len(adapter.requests) != 1 {
		t.Fatalf("requests = %d, want 1 (no active-model fallback after cancellation)", len(adapter.requests))
	}
}

type cancelingSummaryAdapter struct {
	name     string
	requests []llm.Request
}

func (a *cancelingSummaryAdapter) Name() string { return a.name }

func (a *cancelingSummaryAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	a.requests = append(a.requests, req)
	return llm.Response{}, ctx.Err()
}

func (a *cancelingSummaryAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	_ = ctx
	_ = req
	return nil, llm.ErrStreamUnsupported
}

func (a *fallbackSummaryAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	_ = ctx
	_ = req
	return nil, llm.ErrStreamUnsupported
}

func TestSummarizeWithLLM_ReplacesOldHistory(t *testing.T) {
	adapter := newFakeAdapter("openai", []func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			return llm.Response{Message: llm.Assistant("## Progress\nSummary of work done")}
		},
	})
	client := llm.NewClient()
	client.Register(adapter)

	cm := NewManager(NewOpenAIProfile("gpt-5.2"), client, newAuxCaller(client))

	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("task")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("step 1")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("step 2")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent")},
	}

	ctx := context.Background()
	result, err := cm.summarizeFold(ctx, history, 1, "", nil)
	if err != nil {
		t.Fatalf("summarizeFold: %v", err)
	}

	// First turn should contain the LLM summary.
	text := result[0].Message.Text()
	if !strings.Contains(text, "Summary of work done") {
		t.Fatalf("expected summary in first turn, got: %q", text)
	}
	// First turn should be a user message (context for the model).
	if result[0].Message.Role != llm.RoleUser {
		t.Fatalf("summary should be user role, got %s", result[0].Message.Role)
	}
}

func TestSummarizeWithLLM_PreservesRecentTurns(t *testing.T) {
	adapter := newFakeAdapter("openai", []func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			return llm.Response{Message: llm.Assistant("## Progress\nsummary")}
		},
	})
	client := llm.NewClient()
	client.Register(adapter)

	cm := NewManager(NewOpenAIProfile("gpt-5.2"), client, newAuxCaller(client))

	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("task")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("old")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent1")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent2")},
	}

	ctx := context.Background()
	result, err := cm.summarizeFold(ctx, history, 2, "", nil)
	if err != nil {
		t.Fatalf("summarizeFold: %v", err)
	}

	if result[1].Message.Text() != "recent1" {
		t.Fatalf("expected recent1, got %q", result[1].Message.Text())
	}
	if result[2].Message.Text() != "recent2" {
		t.Fatalf("expected recent2, got %q", result[2].Message.Text())
	}
}

func TestSummarizeWithLLM_ErrorFallsBackGracefully(t *testing.T) {
	// Use errorAdapter for a reliable error path test.
	adapter := &errorAdapter{name: "openai"}
	client := llm.NewClient()
	client.Register(adapter)

	cm := NewManager(NewOpenAIProfile("gpt-5.2"), client, newAuxCaller(client))

	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("task")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("step 1")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent")},
	}

	result, err := cm.summarizeFold(context.Background(), history, 1, "", nil)
	if err == nil {
		t.Fatal("expected error from summarizeFold when adapter fails")
	}
	if result != nil {
		t.Fatalf("expected nil result on error, got %d turns", len(result))
	}
}

func TestSummarizeWithLLM_AdjustsCutoffToAvoidOrphanedToolTurn(t *testing.T) {
	adapter := newFakeAdapter("openai", []func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			return llm.Response{Message: llm.Assistant("## Progress\nsummary")}
		},
	})
	client := llm.NewClient()
	client.Register(adapter)
	cm := NewManager(NewOpenAIProfile("gpt-5.2"), client, newAuxCaller(client))

	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("task")},
		{Kind: schema.TurnAssistant, Message: assistantWithToolCall("c1", "read_file", `{"file_path":"a.go"}`)},
		{Kind: schema.TurnTool, Message: llm.ToolResultNamed("c1", "read_file", "content", false)},
		{Kind: schema.TurnAssistant, Message: assistantWithToolCall("c2", "shell", `{"command":"go test"}`)},
		{Kind: schema.TurnTool, Message: llm.ToolResultNamed("c2", "shell", "ok\nexit_code=0\n", false)},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("done")},
	}

	// preserveRecent=2 → cutoff=4, preserved starts at TurnTool — BAD.
	result, err := cm.summarizeFold(context.Background(), history, 2, "", nil)
	if err != nil {
		t.Fatalf("summarizeFold: %v", err)
	}

	if len(result) < 2 {
		t.Fatalf("expected at least 2 turns, got %d", len(result))
	}
	if result[1].Kind == schema.TurnTool {
		t.Fatalf("second turn must not be TurnTool — invalid message ordering for LLM APIs")
	}
}

// H4: summarizeFold should truncate the prompt to avoid exceeding the cheap model's context.
func TestSummarizeWithLLM_TruncatesPromptForCheapModel(t *testing.T) {
	var receivedPromptLen int
	adapter := newFakeAdapter("openai", []func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			for _, m := range req.Messages {
				receivedPromptLen += len(m.Text())
			}
			return llm.Response{Message: llm.Assistant("## Progress\nsummary")}
		},
	})
	client := llm.NewClient()
	client.Register(adapter)
	cm := NewManager(NewOpenAIProfile("gpt-5.2"), client, newAuxCaller(client))

	// Build history with enormous user messages — many times larger than any cheap model can handle.
	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User(strings.Repeat("x", 100_000))},
		{Kind: schema.TurnAssistant, Message: llm.Assistant(strings.Repeat("y", 100_000))},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent")},
	}

	_, err := cm.summarizeFold(context.Background(), history, 1, "", nil)
	if err != nil {
		t.Fatalf("summarizeFold: %v", err)
	}

	// The prompt sent to the cheap model should be bounded, not 200k+ chars.
	// The history serializer caps at ~80k chars, plus the instruction prefix.
	if receivedPromptLen > 95_000 {
		t.Fatalf("prompt sent to cheap model is too large: %d chars (should be truncated)", receivedPromptLen)
	}
}

func TestSummarizeWithLLM_RequestsInterleavedConversationTimeline(t *testing.T) {
	var prompt string
	adapter := newFakeAdapter("openai", []func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			var promptSb1365 strings.Builder
			for _, m := range req.Messages {
				promptSb1365.WriteString(m.Text())
			}
			prompt += promptSb1365.String()
			return llm.Response{Message: llm.Assistant("## Progress\nsummary")}
		},
	})
	client := llm.NewClient()
	client.Register(adapter)
	cm := NewManager(NewOpenAIProfile("gpt-5.2"), client, newAuxCaller(client))

	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("first request")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("first reply")},
		{Kind: schema.TurnUserInput, Message: llm.User("second request")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent")},
	}

	if _, err := cm.summarizeFold(context.Background(), history, 1, "", nil); err != nil {
		t.Fatalf("summarizeFold: %v", err)
	}
	if !strings.Contains(prompt, "## Conversation Timeline") || !strings.Contains(prompt, "interleaved") {
		t.Fatalf("summary prompt should request an interleaved conversation timeline:\n%s", prompt)
	}
	if strings.Contains(prompt, "## User Messages") || strings.Contains(prompt, "## Agent Responses") {
		t.Fatalf("summary prompt should not request bundled user/agent sections:\n%s", prompt)
	}
}

// H5: summarizeFold error path must be reliably testable.
func TestSummarizeWithLLM_AdapterError_ReturnsError(t *testing.T) {
	adapter := &errorAdapter{name: "openai"}
	client := llm.NewClient()
	client.Register(adapter)
	cm := NewManager(NewOpenAIProfile("gpt-5.2"), client, newAuxCaller(client))

	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("task")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("step 1")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent")},
	}

	result, err := cm.summarizeFold(context.Background(), history, 1, "", nil)
	if err == nil {
		t.Fatal("expected error from summarizeFold when adapter fails")
	}
	if result != nil {
		t.Fatalf("expected nil result on error, got %d turns", len(result))
	}
}

func TestSafeCutoff_NoAdjustmentNeeded(t *testing.T) {
	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("task")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("answer")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent")},
	}
	got := safeCutoff(history, 2)
	if got != 2 {
		t.Fatalf("safeCutoff = %d, want 2 (no adjustment needed)", got)
	}
}

func TestSafeCutoff_WalksToZero_ReturnsNegative(t *testing.T) {
	// All turns after index 0 are TurnTool — walking back from any cutoff
	// should reach 0, which is not a safe position.
	history := []schema.Turn{
		{Kind: schema.TurnTool, Message: llm.ToolResultNamed("c1", "read_file", "content", false)},
		{Kind: schema.TurnTool, Message: llm.ToolResultNamed("c2", "read_file", "content", false)},
		{Kind: schema.TurnTool, Message: llm.ToolResultNamed("c3", "read_file", "content", false)},
	}
	got := safeCutoff(history, 2)
	if got != -1 {
		t.Fatalf("safeCutoff = %d, want -1 (no safe position)", got)
	}
}

func TestSafeCutoff_SkipsSteering(t *testing.T) {
	// TurnSteering at the cutoff position should be walked back, just like TurnTool.
	// Otherwise, preserved turns would start with a steering message that becomes
	// a consecutive user-role message after the checkpoint's user-role message.
	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("task")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("answer")},
		{Kind: schema.TurnSteering, Message: llm.User("you should do X")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent")},
	}
	// preserveRecent=1 → cutoff = len(history)-1 = 3.
	// history[3] is TurnAssistant (OK), so normally no adjustment.
	// But if cutoff = len(history)-2 = 2, history[2] is TurnSteering → walk to 1.
	got := safeCutoff(history, 2)
	// cutoff=2 → TurnSteering → walk back to 1 → TurnAssistant → stop.
	if got != 1 {
		t.Fatalf("safeCutoff = %d, want 1 (should skip TurnSteering)", got)
	}
}

func TestSafeCutoff_DoesNotSkipStandaloneHookCompleted(t *testing.T) {
	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("task")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("earlier answer")},
		schema.NewTurn(schema.TurnHookCompleted, llm.System("SessionStart hook exit 0")),
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent")},
	}

	if got := safeCutoff(history, 2); got != 2 {
		t.Fatalf("safeCutoff = %d, want 2 (standalone hook must not move cutoff)", got)
	}
}

func TestSafeCutoff_SkipsHookBeforeStandaloneSteering(t *testing.T) {
	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("task")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("earlier answer")},
		schema.NewTurn(schema.TurnHookCompleted, llm.System("SessionStart hook exit 0")),
		{Kind: schema.TurnSteering, Message: llm.User("continue with the next step")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent")},
	}

	if got := safeCutoff(history, 2); got != 1 {
		t.Fatalf("safeCutoff = %d, want 1 (hook before steering must move cutoff)", got)
	}
}

func TestAttentionResolutionDoesNotConsumeContextBudgetOrRecentSlots(t *testing.T) {
	visible := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("must stay")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent answer")),
		schema.NewTurn(schema.TurnUserInput, llm.User("latest")),
	}
	withMarkers := append([]schema.Turn(nil), visible[:2]...)
	for i := range 6 {
		marker := schema.NewTurn(schema.TurnAttentionResolution, llm.System(fmt.Sprintf("private marker %d", i)))
		marker.AttentionResolution = &schema.AttentionResolutionInfo{
			AttentionID: fmt.Sprintf("attention-%d", i),
			Disposition: "consumed",
		}
		withMarkers = append(withMarkers, marker)
	}
	withMarkers = append(withMarkers, visible[2])

	if got, want := testEstimateUsedTokens(t, 0, 0, withMarkers, 0), testEstimateUsedTokens(t, 0, 0, visible, 0); got != want {
		t.Fatalf("resolution markers changed estimated provider tokens: got %d want %d", got, want)
	}
	compacted := checkpoint(withMarkers, 6, nil, "communicate")
	if !reflect.DeepEqual(compacted, withMarkers) {
		t.Fatalf("resolution markers consumed recent slots and triggered compaction:\n got %#v\nwant %#v", compacted, withMarkers)
	}
}

func TestSummarizeWithLLM_SafeCutoffNegative_ReturnsUnchanged(t *testing.T) {
	adapter := newFakeAdapter("openai", []func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			t.Fatal("LLM should not be called when safeCutoff returns -1")
			return llm.Response{}
		},
	})
	client := llm.NewClient()
	client.Register(adapter)
	cm := NewManager(NewOpenAIProfile("gpt-5.2"), client, newAuxCaller(client))

	// Same scenario as checkpoint test: cutoff walks to 0 → return -1.
	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("task")},
		{Kind: schema.TurnTool, Message: llm.ToolResultNamed("c1", "read_file", "content", false)},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("answer")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("recent")},
	}
	result, err := cm.summarizeFold(context.Background(), history, 3, "", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(result) != len(history) {
		t.Fatalf("expected unchanged history (len %d), got len %d", len(history), len(result))
	}
}

// errorAdapter always returns an error from Complete.
type errorAdapter struct {
	name string
}

func (a *errorAdapter) Name() string { return a.name }

func (a *errorAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	return llm.Response{}, errors.New("simulated LLM error")
}

func (a *errorAdapter) Stream(ctx context.Context, req llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func TestPendingAskTailCutoff(t *testing.T) {
	history := []schema.Turn{{Kind: schema.TurnUserInput, TurnID: "old"}, {Kind: schema.TurnUserInput, TurnID: "a"}, {Kind: schema.TurnAssistant, Message: llm.Message{Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call-a", Name: "ask_user"}}}}}, {Kind: schema.TurnToolResults, TurnID: "a"}, {Kind: schema.TurnUserInput, TurnID: "b"}, {Kind: schema.TurnAssistant, TurnID: "b"}}
	for _, tc := range []struct {
		name           string
		ids, callIDs   []string
		ordinary, want int
	}{
		{name: "no pending", ordinary: 0, want: 0},
		{name: "multiple unordered", ids: []string{"b", "a", "a"}, ordinary: 0, want: 5},
		{name: "live unstamped call", ids: []string{"not-stamped"}, callIDs: []string{"call-a"}, ordinary: 0, want: 4},
		{name: "ordinary keeps more", ids: []string{"b"}, ordinary: 4, want: 4},
		{name: "missing source cannot invent tail", ids: []string{"missing"}, ordinary: 2, want: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := preservePendingAskTail(history, tc.ordinary, &CompactionMeta{PendingAskTurnIDs: tc.ids, PendingAskCallIDs: tc.callIDs}); got != tc.want {
				t.Fatalf("preserve=%d want=%d", got, tc.want)
			}
		})
	}
}

// On a provider failure, the session persists a salvage pair: a TurnAssistant
// carrying the recovered partial output, immediately followed by a
// TurnSteering explaining what happened. The two turns are meaningless apart
// — a compaction cutoff landing between them would leave either a salvaged
// draft with no explanation or a steering note about content that's gone.
// These tests pin that safeCutoff never splits the pair.

func TestSalvagePair_CutoffWalksBackToKeepPairTogether(t *testing.T) {
	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("start the task")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("first attempt")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("[salvaged partial output from failed turn]")},
		{Kind: schema.TurnSteering, Message: llm.User("Provider request failed after streaming the output above; retrying.")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("continuing after recovery")},
	}
	// preserveRecent=2 -> naive cutoff = len(history)-2 = 3, which lands
	// exactly on the steering turn: the salvaged assistant turn (index 2)
	// would be summarized away while its steering explanation (index 3)
	// survives. safeCutoff must walk back to 2 so the pair stays together.
	const preserveRecent = 2
	got := safeCutoff(history, len(history)-preserveRecent)
	if got != 2 {
		t.Fatalf("safeCutoff = %d, want 2 (salvage pair must stay together)", got)
	}
	if history[got].Kind != schema.TurnAssistant {
		t.Fatalf("preserved tail starts with %s, want TurnAssistant (the salvaged turn)", history[got].Kind)
	}
	if history[got+1].Kind != schema.TurnSteering {
		t.Fatalf("turn after the salvaged assistant is %s, want TurnSteering", history[got+1].Kind)
	}
}

func TestSalvagePair_WithinPreserveTail_Untouched(t *testing.T) {
	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("start the task")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("first attempt")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("[salvaged partial output from failed turn]")},
		{Kind: schema.TurnSteering, Message: llm.User("Provider request failed after streaming the output above; retrying.")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("continuing after recovery")},
	}
	// preserveRecent=4 -> naive cutoff = len(history)-4 = 1, which already
	// lands before the salvage pair (indices 2-3) and on a TurnAssistant, so
	// no walk-back is needed. The pair sits entirely inside the preserved
	// tail on its own and safeCutoff must leave the cutoff unchanged.
	const preserveRecent = 4
	naiveCutoff := len(history) - preserveRecent
	got := safeCutoff(history, naiveCutoff)
	if got != naiveCutoff {
		t.Fatalf("safeCutoff = %d, want %d (pair already inside preserved tail; cutoff must be untouched)", got, naiveCutoff)
	}
}
