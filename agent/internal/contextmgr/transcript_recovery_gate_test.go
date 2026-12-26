package contextmgr

import (
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestCheckpointTranscriptPointer(t *testing.T) {
	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("do the work")},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("done")},
	}

	for _, tc := range []struct {
		name      string
		sessionID string
		tools     []string
		want      []string
		notWant   []string
	}{
		{
			name:      "session id with both transcript tools",
			sessionID: "01ABC",
			tools:     []string{"read_transcript", "find_session_transcripts"},
			want:      []string{"01ABC", "read_transcript", "find_session_transcripts"},
			notWant:   []string{"read_file"},
		},
		{
			name:      "session id without transcript tools",
			sessionID: "01ABC",
			tools:     nil,
			want:      []string{"01ABC"},
			notWant:   []string{"read_transcript", "find_session_transcripts"},
		},
		{
			name:      "session id with read tool only",
			sessionID: "01ABC",
			tools:     []string{"read_transcript"},
			want:      []string{"read_transcript"},
			notWant:   []string{"find_session_transcripts"},
		},
		{
			name:      "empty session id",
			sessionID: "",
			tools:     nil,
			want:      nil,
			notWant:   []string{"read_transcript", "read_file", "Full transcript:"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			meta := &CompactionMeta{SessionID: tc.sessionID, AvailableTranscriptTools: tc.tools}
			text := checkpoint(history, 1, meta, "communicate")[0].Message.Text()
			for _, want := range tc.want {
				if !strings.Contains(text, want) {
					t.Errorf("checkpoint = %q, want it to contain %q", text, want)
				}
			}
			for _, notWant := range tc.notWant {
				if strings.Contains(text, notWant) {
					t.Errorf("checkpoint = %q, want it not to contain %q", text, notWant)
				}
			}
		})
	}
}
