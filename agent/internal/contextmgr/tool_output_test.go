package contextmgr

import "testing"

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
