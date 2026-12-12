package requestutil

import (
	"encoding/json"
	"testing"

	"primeradiant.com/evener/llm/registry"
)

// decodeModelList decodes one /models row into the union entry.
func decodeModelList(t *testing.T, row string) ModelListEntry {
	t.Helper()
	var m ModelListEntry
	if err := json.Unmarshal([]byte(row), &m); err != nil {
		t.Fatalf("decode row: %v", err)
	}
	return m
}

// checkLimitCap asserts one limit cap: nil when want is zero, the exact value
// otherwise.
func checkLimitCap(t *testing.T, name string, got *int, want int) {
	t.Helper()
	if want == 0 {
		if got != nil {
			t.Fatalf("%s = %d, want unadvertised", name, *got)
		}
		return
	}
	if got == nil || *got != want {
		t.Fatalf("%s = %v, want %d", name, got, want)
	}
}

// TestModelListEntryLimitChains pins the precedence chains ApplyLimitCaps
// folds the limit caps from: every spelling the two /models routes have met,
// first positive wins, so a route never drops a cap for having received it
// in the other route's spelling.
func TestModelListEntryLimitChains(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		row  string
		// context window, max input, max output
		want [3]int
	}{
		{
			name: "context_length outranks context_window and max_context_window",
			row:  `{"context_length":10,"context_window":20,"max_context_window":30}`,
			want: [3]int{10, 0, 0},
		},
		{
			name: "context_window outranks max_context_window",
			row:  `{"context_window":20,"max_context_window":30}`,
			want: [3]int{20, 0, 0},
		},
		{
			name: "the account prompt limit fills the window and the input cap",
			row:  `{"capabilities":{"limits":{"max_prompt_tokens":7}},"max_input_tokens":5,"input_token_limit":6}`,
			want: [3]int{7, 7, 0},
		},
		{
			name: "input spellings fall through in row order",
			row:  `{"max_input_tokens":5,"input_token_limit":6}`,
			want: [3]int{0, 5, 0},
		},
		{
			name: "top_provider outranks every output spelling",
			row:  `{"top_provider":{"max_completion_tokens":1},"max_completion_tokens":2,"max_output_tokens":3,"output_token_limit":4,"capabilities":{"limits":{"max_output_tokens":5}},"limits":{"max_output_tokens":6}}`,
			want: [3]int{0, 0, 1},
		},
		{
			name: "max_completion_tokens outranks the row and object output spellings",
			row:  `{"max_completion_tokens":2,"max_output_tokens":3,"output_token_limit":4,"capabilities":{"limits":{"max_output_tokens":5}},"limits":{"max_output_tokens":6}}`,
			want: [3]int{0, 0, 2},
		},
		{
			name: "output_token_limit outranks the account and listing objects",
			row:  `{"output_token_limit":4,"capabilities":{"limits":{"max_output_tokens":5}},"limits":{"max_output_tokens":6}}`,
			want: [3]int{0, 0, 4},
		},
		{
			name: "the account output limit outranks the listing object",
			row:  `{"capabilities":{"limits":{"max_output_tokens":5}},"limits":{"max_output_tokens":6}}`,
			want: [3]int{0, 0, 5},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			caps := registry.Caps{}
			decodeModelList(t, tt.row).ApplyLimitCaps(&caps)
			checkLimitCap(t, "ContextWindow", caps.ContextWindow, tt.want[0])
			checkLimitCap(t, "MaxInputTokens", caps.MaxInputTokens, tt.want[1])
			checkLimitCap(t, "MaxOutputTokens", caps.MaxOutputTokens, tt.want[2])
		})
	}
}
