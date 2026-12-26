package agent

import (
	"encoding/json"
	"testing"
)

// The start event's description is the call's own "intent" string. The args
// are decoded the way execTool decodes them, so a non-string intent arrives as
// the JSON type the model sent, and another key such as a shell call's
// "description" is never promoted in its place.
func TestToolStartDescriptionPromotesOnlyAStringIntent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		args string
		want string
	}{
		{"whitespace-only intent is kept as sent", `{"intent":"  "}`, "  "},
		{"numeric intent is ignored", `{"intent":42}`, ""},
		{"description is not an intent", `{"description":"run the build"}`, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var args map[string]any
			if err := json.Unmarshal([]byte(tt.args), &args); err != nil {
				t.Fatal(err)
			}
			if got := toolStartDescription(args); got != tt.want {
				t.Fatalf("toolStartDescription(%s) = %q, want %q", tt.args, got, tt.want)
			}
		})
	}
}
