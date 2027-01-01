package contextmgr

import (
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestConsumingHistoryTurnSelection(t *testing.T) {
	t.Parallel()
	toolCall := llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentPart{
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "tc1", Name: "grep", Arguments: []byte(`{}`)}},
		},
	}
	cases := []struct {
		name string
		turn schema.Turn
		want bool
	}{
		{"communicate", schema.Turn{Kind: schema.TurnCommunicate}, true},
		{"accepted reply", schema.Turn{Kind: schema.TurnAssistant, AcceptedReply: true}, true},
		{"quiet yield", schema.Turn{Kind: schema.TurnAssistant, QuietYield: true}, true},
		{"tool call", schema.Turn{Kind: schema.TurnAssistant, Message: toolCall}, true},
		{"unaccepted prose", schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant("partial")}, false},
		{"tool results", schema.Turn{Kind: schema.TurnToolResults, Message: llm.ToolResult("tc1", "ok", false)}, false},
		{"user input", schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("run")}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := isConsumingHistoryTurn(tc.turn); got != tc.want {
				t.Fatalf("isConsumingHistoryTurn = %v, want %v", got, tc.want)
			}
		})
	}

	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("run")},
		{Kind: schema.TurnAssistant, Message: toolCall},
		{Kind: schema.TurnToolResults, Message: llm.ToolResult("tc1", "ok", false)},
		{Kind: schema.TurnAssistant, AcceptedReply: true, Message: llm.Assistant("done")},
		{Kind: schema.TurnToolResults, Message: llm.ToolResult("tc2", "ok", false)},
	}
	if got := LastConsumingTurnIndex(history); got != 3 {
		t.Fatalf("LastConsumingTurnIndex = %d, want 3", got)
	}
	if got := LastConsumingTurnIndex(history[:2]); got != 1 {
		t.Fatalf("LastConsumingTurnIndex(tool call) = %d, want 1", got)
	}
	if got := LastConsumingTurnIndex([]schema.Turn{{Kind: schema.TurnUserInput, Message: llm.User("run")}}); got != -1 {
		t.Fatalf("LastConsumingTurnIndex(no consumer) = %d, want -1", got)
	}
}

func TestFoldTranscriptGrepResultsFoldsConsumedGrepWithoutMutatingInputs(t *testing.T) {
	t.Parallel()
	bigGrep := strings.Repeat("g", OneTurnGrepFoldMinBytes+1)
	stored := &schema.TurnStored{Offset: 10, Length: 20}
	turns := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("run")},
		{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "gr1", Name: "grep", Arguments: []byte(`{}`)}},
		}}},
		{Kind: schema.TurnToolResults, Stored: stored, Message: llm.ToolResultNamed("gr1", "grep", bigGrep, false)},
		{Kind: schema.TurnAssistant, AcceptedReply: true, Message: llm.Assistant("inspected")},
		{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed("gr2", "grep", bigGrep, false)},
	}
	originalResult := turns[2].Message.Content[0].ToolResult
	ordinals := []int{0, 1, 2, 3, 4}
	type call struct {
		raw string
		ord int
	}
	var calls []call
	got := FoldTranscriptGrepResults(turns, ordinals, LastConsumingTurnIndex(turns), func(raw string, publicOrdinal int) (string, bool) {
		calls = append(calls, call{raw: raw, ord: publicOrdinal})
		return "COMPACT_GREP_BODY", false
	})

	if len(calls) != 1 || calls[0] != (call{raw: bigGrep, ord: 2}) {
		t.Fatalf("digest calls = %+v, want one call for the consumed grep result at ordinal 2", calls)
	}
	if got[2].Message.Content[0].ToolResult.Content != "COMPACT_GREP_BODY" {
		t.Fatalf("consumed grep content = %v, want folded digest", got[2].Message.Content[0].ToolResult.Content)
	}
	if got[2].Stored != nil {
		t.Fatal("folded turn kept its stored transcript range")
	}
	if got[4].Message.Content[0].ToolResult.Content != bigGrep || got[4].Stored != nil {
		t.Fatal("unconsumed trailing grep result was folded")
	}

	if turns[2].Message.Content[0].ToolResult != originalResult {
		t.Fatal("fold replaced the input tool result pointer")
	}
	if originalResult.Content != bigGrep {
		t.Fatalf("input tool result content changed to %v", originalResult.Content)
	}
	if turns[2].Stored != stored {
		t.Fatal("fold cleared the input turn's stored range")
	}
}

func TestFoldTranscriptGrepResultsColdDigestInvalidatesLaterResponseAnchors(t *testing.T) {
	t.Parallel()
	bigGrep := strings.Repeat("g", OneTurnGrepFoldMinBytes+1)
	makeTurns := func() []schema.Turn {
		return []schema.Turn{
			{Kind: schema.TurnUserInput, Message: llm.User("run")},
			{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "gr1", Name: "grep", Arguments: []byte(`{}`)}},
			}}},
			{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed("gr1", "grep", bigGrep, false)},
			{Kind: schema.TurnAssistant, AcceptedReply: true, Message: llm.Assistant("done"), ResponseID: "resp_anchor", ResponseIDHash: "hash_anchor"},
		}
	}
	ordinals := []int{0, 1, 2, 3}

	coldTurns := makeTurns()
	cold := FoldTranscriptGrepResults(coldTurns, ordinals, len(coldTurns), func(string, int) (string, bool) {
		return "EXPAND_TURN_DIGEST", true
	})
	if cold[3].ResponseID != "" || cold[3].ResponseIDHash != "" {
		t.Fatalf("cold digest kept response anchor %q/%q", cold[3].ResponseID, cold[3].ResponseIDHash)
	}
	if coldTurns[3].ResponseID != "resp_anchor" || coldTurns[3].ResponseIDHash != "hash_anchor" {
		t.Fatal("cold digest cleared response anchors on the input turn")
	}

	liveTurns := makeTurns()
	live := FoldTranscriptGrepResults(liveTurns, ordinals, len(liveTurns), func(string, int) (string, bool) {
		return "LIVE_ARTIFACT_DIGEST", false
	})
	if live[3].ResponseID != "resp_anchor" || live[3].ResponseIDHash != "hash_anchor" {
		t.Fatalf("live artifact digest dropped response anchor %q/%q", live[3].ResponseID, live[3].ResponseIDHash)
	}
}

func TestFoldTranscriptGrepResultsSkipsIneligibleResultsAndUnconsumedHistory(t *testing.T) {
	t.Parallel()
	bigGrep := strings.Repeat("g", OneTurnGrepFoldMinBytes+1)
	toolResultTurn := func(msg llm.Message) schema.Turn {
		return schema.Turn{Kind: schema.TurnToolResults, Message: msg}
	}
	withImage := llm.ToolResultNamed("gr", "grep", bigGrep, false)
	withImage.Content[0].ToolResult.ImageData = []byte{1}
	smallGrep := strings.Repeat("g", OneTurnGrepFoldMinBytes)
	cases := []struct {
		name      string
		turns     []schema.Turn
		ordinals  []int
		foldAll   bool
		wantCalls int
	}{
		{
			name: "unconsumed grep",
			turns: []schema.Turn{
				{Kind: schema.TurnUserInput, Message: llm.User("run")},
				{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "gr", Name: "grep", Arguments: []byte(`{}`)}},
				}}},
				toolResultTurn(llm.ToolResultNamed("gr", "grep", bigGrep, false)),
			},
			ordinals: []int{0, 1, 2},
		},
		{
			name: "explicit unfolder with no consuming turn",
			turns: []schema.Turn{
				{Kind: schema.TurnUserInput, Message: llm.User("run")},
				toolResultTurn(llm.ToolResultNamed("gr", "grep", bigGrep, false)),
			},
			ordinals: []int{0, 1},
		},
		{
			name: "hidden public ordinal",
			turns: []schema.Turn{
				{Kind: schema.TurnUserInput, Message: llm.User("run")},
				{Kind: schema.TurnAssistant, AcceptedReply: true, Message: llm.Assistant("done")},
				toolResultTurn(llm.ToolResultNamed("gr", "grep", bigGrep, false)),
			},
			ordinals: []int{0, 1, -1},
			foldAll:  true,
		},
		{
			name: "ordinal length mismatch",
			turns: []schema.Turn{
				{Kind: schema.TurnUserInput, Message: llm.User("run")},
				toolResultTurn(llm.ToolResultNamed("gr", "grep", bigGrep, false)),
			},
			ordinals: []int{0},
			foldAll:  true,
		},
		{
			name: "non-grep tool",
			turns: []schema.Turn{
				{Kind: schema.TurnUserInput, Message: llm.User("run")},
				toolResultTurn(llm.ToolResultNamed("sh", "shell", bigGrep, false)),
			},
			ordinals: []int{0, 1},
			foldAll:  true,
		},
		{
			name: "grep error",
			turns: []schema.Turn{
				{Kind: schema.TurnUserInput, Message: llm.User("run")},
				toolResultTurn(llm.ToolResultNamed("gr", "grep", bigGrep, true)),
			},
			ordinals: []int{0, 1},
			foldAll:  true,
		},
		{
			name: "grep with image",
			turns: []schema.Turn{
				{Kind: schema.TurnUserInput, Message: llm.User("run")},
				toolResultTurn(withImage),
			},
			ordinals: []int{0, 1},
			foldAll:  true,
		},
		{
			name: "grep at threshold",
			turns: []schema.Turn{
				{Kind: schema.TurnUserInput, Message: llm.User("run")},
				toolResultTurn(llm.ToolResultNamed("gr", "grep", smallGrep, false)),
			},
			ordinals: []int{0, 1},
			foldAll:  true,
		},
		{
			name: "grep non-string content",
			turns: []schema.Turn{
				{Kind: schema.TurnUserInput, Message: llm.User("run")},
				toolResultTurn(llm.ToolResultNamed("gr", "grep", []byte(bigGrep), false)),
			},
			ordinals: []int{0, 1},
			foldAll:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			lastConsuming := len(tc.turns)
			if !tc.foldAll {
				lastConsuming = LastConsumingTurnIndex(tc.turns)
			}
			got := FoldTranscriptGrepResults(tc.turns, tc.ordinals, lastConsuming, func(string, int) (string, bool) {
				calls++
				return "SHOULD_NOT_FOLD", false
			})
			if calls != tc.wantCalls {
				t.Fatalf("digest calls = %d, want %d", calls, tc.wantCalls)
			}
			if len(got) != len(tc.turns) {
				t.Fatalf("returned %d turns, want %d", len(got), len(tc.turns))
			}
			for i := range got {
				for _, p := range got[i].Message.Content {
					if p.Kind == llm.ContentToolResult && p.ToolResult != nil && p.ToolResult.Content == "SHOULD_NOT_FOLD" {
						t.Fatalf("turn %d folded an ineligible result", i)
					}
				}
			}
		})
	}
}
