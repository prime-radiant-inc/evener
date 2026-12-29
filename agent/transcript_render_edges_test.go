package agent

import (
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/transcriptview"
)

func TestJobTranscriptHelpersAcceptMissingRecords(t *testing.T) {
	t.Parallel()
	empty, err := transcriptview.JobMarkdownEnvelope("", nil, "", 0, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	if empty.Content == "" {
		t.Fatal("a missing job rendered nothing")
	}
	partial, err := transcriptview.JobMarkdownEnvelope("", nil, "partial", 10, 3, false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(partial.Content, "partial") || !strings.Contains(partial.Content, "3") {
		t.Fatalf("dropped shell job render = %q", partial.Content)
	}
	if tools := transcriptTools(nil); len(tools) != 1 {
		t.Fatalf("transcriptTools(nil) = %d tools, want 1", len(tools))
	}
}
