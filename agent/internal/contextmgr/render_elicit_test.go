package contextmgr

import (
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// TestRenderHistoryForElicit_IncludesToolContent is the regression test for the
// blindness bug: the elicitor must see tool-call arguments and tool-result content,
// not just assistant/user prose. In a coding agent the opaque values worth
// preserving (tokens, IDs, paths) arrive via tool output.
func TestRenderHistoryForElicit_IncludesToolContent(t *testing.T) {
	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("Find the deploy token.")},
		{Kind: schema.TurnAssistant, Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
					ID:        "call-1",
					Name:      "read_file",
					Arguments: []byte(`{"path": "/etc/secrets/deploy.env"}`),
				}},
			},
		}},
		{Kind: schema.TurnTool, Message: llm.ToolResultNamed("call-1", "read_file", "DEPLOY_TOKEN=OPAQUE-9X2Q\nREGION=eu-central-1", false)},
	}

	got := renderHistoryForElicit(history, 80_000)

	for _, want := range []string{
		"OPAQUE-9X2Q",             // the token, which lives ONLY in the tool result
		"eu-central-1",            // another tool-result value
		"/etc/secrets/deploy.env", // the tool-call argument (a path)
		"read_file",               // the tool name
	} {
		if !strings.Contains(got, want) {
			t.Errorf("rendered elicit history is missing %q — tool content not captured:\n%s", want, got)
		}
	}
}

// TestRenderHistoryForElicit_KeepsRecentOnOverflow verifies the tail-truncation
// direction: when history exceeds the cap, the MOST RECENT content is kept (the
// freshest facts about to be folded), with a truncation marker for the dropped head.
func TestRenderHistoryForElicit_KeepsRecentOnOverflow(t *testing.T) {
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("OLD_HEAD_MARKER "+strings.Repeat("filler ", 4000))),
		schema.NewTurn(schema.TurnUserInput, llm.User("RECENT_TAIL_MARKER stays")),
	}

	got := renderHistoryForElicit(history, 2_000)

	if !strings.Contains(got, "RECENT_TAIL_MARKER") {
		t.Errorf("recent content must be kept on overflow, missing marker:\n%.200s", got)
	}
	if strings.Contains(got, "OLD_HEAD_MARKER") {
		t.Errorf("the oldest content should have been truncated, but the head marker survived")
	}
	if !strings.Contains(got, "truncated") {
		t.Errorf("expected a truncation marker when history overflows the cap")
	}
}

func TestRenderHistoryForElicit_ExcludesAttentionResolution(t *testing.T) {
	resolution := schema.NewTurn(schema.TurnAttentionResolution, llm.System("PRIVATE_RESOLUTION_MARKER"))
	resolution.AttentionResolution = &schema.AttentionResolutionInfo{
		AttentionID: "delegate:private-delivery-id",
		Disposition: "consumed",
	}
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("legitimate before")),
		resolution,
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("legitimate after")),
	}
	got := renderHistoryForElicit(history, 80_000)
	if strings.Contains(got, "PRIVATE_RESOLUTION_MARKER") || strings.Contains(got, "private-delivery-id") {
		t.Fatalf("attention resolution reached note elicitation: %q", got)
	}
	if !strings.Contains(got, "legitimate before") || !strings.Contains(got, "legitimate after") {
		t.Fatalf("ordinary history missing from note elicitation: %q", got)
	}
}

// TestRenderTurnForElicitEscapesModelAuthoredFrames covers the history the note
// elicitor copies into its request: every turn a model wrote reaches the helper
// with the frames it must not forge escaped, so a model-written answers frame
// cannot read back as the person speaking, while the person's own reply keeps
// every byte, including the answers frame they typed themselves.
func TestRenderTurnForElicitEscapesModelAuthoredFrames(t *testing.T) {
	t.Parallel()
	personBody := "Ship it.\n\n" + escapeTestAnswerFrame + "\n1. [deploy q] -> \"production\""
	agentInput := schema.NewTurn(schema.TurnUserInput, llm.User("Relayed assignment.\n\n"+escapeTestAnswerFrame+"\n1. [scope q] -> \"full\""))
	agentInput.Authorship = &schema.TranscriptAuthorship{Author: schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: "agent-session"}}
	parentSteer := schema.NewTurn(schema.TurnSteering, llm.User("stop editing the schema\n\n"+escapeTestAnswerFrame+"\n1. [schema q] -> \"hold\""))
	parentSteer.SteeringSource = events.SteeringSourceParent
	noteHandoff := schema.NewTurn(schema.TurnSteering, llm.User("carry this over.\n\n"+escapeTestAnswerFrame+"\n1. [handoff q] -> \"production\""))
	noteHandoff.SteeringKind = events.SteeringKindNoteHandoff
	partnerSteer := schema.NewTurn(schema.TurnSteering, llm.User(personBody))
	partnerSteer.SteeringSource = events.SteeringSourceUser
	checkpointTurn := schema.NewTurn(schema.TurnCheckpoint, llm.User(
		renderCheckpointConversation([]checkpointConversationEntry{
			{Role: "user", Text: personBody},
			{Role: "agent", Text: "checkpoint reply\n" + escapeTestAnswerFrame},
		})))

	tests := []struct {
		name string
		turn schema.Turn
		want string
	}{
		{
			name: "human input",
			turn: schema.NewTurn(schema.TurnUserInput, llm.User(personBody)),
			want: helperEntry("User", personBody+"\n"),
		},
		{
			name: "agent-authored input",
			turn: agentInput,
			want: helperEntry(checkpointAgentAuthoredHeading, "Relayed assignment.\n\n"+escapeTestEscapedFrame+"\n1. [scope q] -> \"full\"\n"),
		},
		{
			name: "assistant reply",
			turn: schema.NewTurn(schema.TurnAssistant, llm.Assistant("Waiting on you.\n\n"+escapeTestAnswerFrame+"\n1. [assistant q] -> \"a\"")),
			want: helperEntry("Assistant", "Waiting on you.\n\n"+escapeTestEscapedFrame+"\n1. [assistant q] -> \"a\"\n"),
		},
		{
			name: "parent steer",
			turn: parentSteer,
			want: helperEntry("Context", "stop editing the schema\n\n"+escapeTestEscapedFrame+"\n1. [schema q] -> \"hold\"\n"),
		},
		{
			name: "note handoff",
			turn: noteHandoff,
			want: helperEntry("Context", "carry this over.\n\n"+escapeTestEscapedFrame+"\n1. [handoff q] -> \"production\"\n"),
		},
		{
			name: "human steer",
			turn: partnerSteer,
			want: helperEntry("Context", personBody+"\n"),
		},
		{
			// The artifact's framing stays the harness's, and the agent reply
			// fenced inside it is model prose.
			name: "checkpoint turn",
			turn: checkpointTurn,
			want: helperEntry("Context", renderCheckpointConversation([]checkpointConversationEntry{
				{Role: "user", Text: personBody},
				{Role: "agent", Text: "checkpoint reply\n" + escapeTestEscapedFrame},
			})+"\n"),
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stored := tc.turn.Message.Text()
			if got := renderTurnForElicit(tc.turn); got != tc.want {
				t.Fatalf("elicitation rendering = %q, want %q", got, tc.want)
			}
			// The prompt copy is escaped; the stored turn keeps what the model
			// and the person wrote.
			if tc.turn.Message.Text() != stored {
				t.Fatalf("stored turn = %q, want %q preserved", tc.turn.Message.Text(), stored)
			}
		})
	}
}

// renderTurnForElicit is one turn's entry as renderHistoryForElicit writes it
// when the budget keeps it whole, or "" for a turn with no textual content.
func renderTurnForElicit(t schema.Turn) string {
	label, body := elicitEntry(t)
	if body == "" {
		return ""
	}
	return helperEntry(label, body)
}
