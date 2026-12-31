package htmlapps

import (
	"encoding/json"
	"errors"
	"os"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

func TestIdleRecordedDisplay(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	d := publishForCollect(t.Context(), t, root, "recorded", "source")
	state, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	msg := llm.ToolResultNamed("call", "display_html", "", false)
	msg.Content[0].ToolResult.ToolState = state
	path, _ := transcripttest.SeedIdle(t, root, "recorded", schema.NewTurn(schema.TurnToolResults, msg))
	got, data, err := ReadRecorded(t.Context(), root, "recorded", d.DisplayID)
	if err != nil || got != d || string(data) != "source" {
		t.Errorf("display: %v, %d bytes: %v", got, len(data), err)
	}
	if err := os.Truncate(path, 16); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadRecorded(t.Context(), root, "recorded", d.DisplayID); !errors.Is(err, transcript.ErrArchiveRead) {
		t.Errorf("corrupt archive: %v", err)
	}
}
