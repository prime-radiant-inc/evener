package contextmgr

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestParseCommunicateArgsMessagePrecedence(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args string
		want string
	}{
		{"content", `{"content":"explicit","end_turn":true}`, "explicit"},
		{"contents alias", `{"contents":"alias","end_turn":true}`, "alias"},
		{"content beats contents", `{"content":"explicit","contents":"alias","output":{"message":"summary"}}`, "explicit"},
		{"contents beats output.message", `{"contents":"alias","output":{"message":"summary"}}`, "alias"},
		{"contents beats legacy message", `{"contents":"alias","message":"legacy"}`, "alias"},
		{"legacy message", `{"message":"legacy","end_turn":true}`, "legacy"},
		{"output.message fallback", `{"output":{"message":" summary "},"end_turn":true}`, "summary"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, got := parseCommunicateArgs([]byte(tc.args))
			if got != tc.want {
				t.Fatalf("parseCommunicateArgs(%s) message = %q, want %q", tc.args, got, tc.want)
			}
		})
	}
}

// findToolCallArgs answers with the arguments of the tool call a result
// belongs to, and with nothing when no assistant turn made that call.
func TestFindToolCallArgs(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		{Kind: schema.TurnAssistant, Message: assistantWithToolCall("c1", "shell", `{"command":"first"}`)},
		{Kind: schema.TurnToolResults, Message: llm.ToolResultNamed("c1", "shell", "ok", false)},
		{Kind: schema.TurnAssistant, Message: assistantWithToolCall("c2", "shell", `{"command":"second"}`)},
	}
	for _, tc := range []struct {
		name    string
		history []schema.Turn
		id      string
		want    string
	}{
		{"first call", history, "c1", `{"command":"first"}`},
		{"second call", history, "c2", `{"command":"second"}`},
		{"unknown id", history, "c3", ""},
		{"empty history", nil, "c1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := findToolCallArgs(tc.history, tc.id)
			if string(got) != tc.want || (tc.want == "") != (got == nil) {
				t.Fatalf("findToolCallArgs(%q) = %q (nil=%v), want %q", tc.id, got, got == nil, tc.want)
			}
		})
	}
}
