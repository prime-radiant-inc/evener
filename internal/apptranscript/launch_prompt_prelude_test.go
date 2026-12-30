package apptranscript

import (
	"fmt"
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// writeLaunchPromptSession writes a canonical session transcript under a fresh
// state directory, with headerPrompt recorded in its header and metaPrompt
// saved to its meta. Either prompt may be empty.
func writeLaunchPromptSession(t *testing.T, headerPrompt, metaPrompt string) string {
	t.Helper()
	stateDir := t.TempDir()
	const id = "sess_launch_prompt"
	path := schema.SessionTranscriptPath(stateDir, id)
	tw, err := transcript.NewWriter(path, transcript.Header{SessionID: id, SystemPrompt: headerPrompt})
	if err != nil {
		t.Fatalf("transcript.NewWriter: %v", err)
	}
	if _, err := tw.Record(schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("hello")}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	meta := schema.SessionMeta{ID: id}
	if metaPrompt != "" {
		meta.LaunchSystemPrompt = metaPrompt
	}
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}
	return path
}

func preludeSystemPromptItem(t *testing.T, turns []appwire.Turn) appwire.ThreadItem {
	t.Helper()
	for _, turn := range turns {
		if turn.ID != appwire.SystemPreludeTurnID {
			continue
		}
		for _, item := range turn.Items {
			if item.EventKind == appwire.ThreadItemEventKindSystemPrompt {
				return item
			}
		}
	}
	t.Fatalf("no system prelude item in %d turns: %+v", len(turns), turns)
	return appwire.ThreadItem{}
}

func TestItemTurnsFromFileLaunchPrompt(t *testing.T) {
	for _, tc := range []struct {
		name          string
		headerPrompt  string
		metaPrompt    string
		renderFailure bool
		wantText      string
	}{
		{
			name:       "meta_prompt",
			metaPrompt: "You are the child agent.",
			wantText:   "You are the child agent.",
		},
		{
			name:         "header_prompt_preferred",
			headerPrompt: "You are the header prompt.",
			metaPrompt:   "You are the meta fallback.",
			wantText:     "You are the header prompt.",
		},
		{
			name:          "render_failure_ignored",
			metaPrompt:    "Template rendering failed: forced. Please report this bug.",
			renderFailure: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeLaunchPromptSession(t, tc.headerPrompt, tc.metaPrompt)
			var project EntryProjector
			if tc.renderFailure {
				project = func(schema.Turn, string, int) []appwire.ThreadItem {
					return []appwire.ThreadItem{{Type: "userMessage", Text: "hello"}}
				}
			}
			proj, err := ItemTurnProjectionFromFile(path, 1<<20, project)
			if err != nil {
				t.Fatalf("ItemTurnProjectionFromFile: %v", err)
			}
			if tc.renderFailure {
				if len(proj.Turns) == 0 {
					t.Fatal("no turns projected: the assertion below would pass vacuously")
				}
				for _, turn := range proj.Turns {
					if turn.ID == appwire.SystemPreludeTurnID {
						t.Fatalf("render-failure prose projected as the system prelude: %+v", turn.Items)
					}
				}
				return
			}
			item := preludeSystemPromptItem(t, proj.Turns)
			if item.Text != tc.wantText {
				t.Fatalf("prelude system prompt = %q, want %q", item.Text, tc.wantText)
			}
			if item.EventKind != appwire.ThreadItemEventKindSystemPrompt {
				t.Fatalf("prelude item event kind = %q", item.EventKind)
			}
		})
	}
}

// A header emitted on its own is a fragment of the prelude turn when the file
// later records a prelude run: the prompt and that run are one turn, so each
// says it has the other. A run whose items all settled elsewhere is not a
// boundary, so only visible runs move the flags.
func TestPreludeHeaderAndRunAreFragmentsOfOneTurn(t *testing.T) {
	header := transcript.Header{SessionID: "prelude_fragment", SystemPrompt: "You are Evener."}
	entries := []transcript.Entry{
		identityEntry(1, schema.Turn{Kind: schema.TurnUserInput, TurnID: "turn_e1", TurnKind: schema.TurnSpanExecution, Message: llm.User("run")}),
		identityEntry(2, schema.Turn{Kind: schema.TurnUserInput, TurnID: appwire.SystemPreludeTurnID, TurnKind: schema.TurnSpanPrelude, Message: llm.User("first prompt")}),
	}
	reg := NewToolCallRegistry()
	turns, err := itemTurnsFromEntries(header, entries, func(turn schema.Turn, turnID string, entryIndex int) []appwire.ThreadItem {
		items, _ := ProjectEntryParts(turnID, entryIndex, turn, reg, nil, nil)
		return items
	})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, turn := range turns {
		got = append(got, fmt.Sprintf("%s|%s|earlier=%v|later=%v", turn.ID, turn.ItemsView, turn.HasEarlierItems, turn.HasLaterItems))
	}
	want := []string{
		appwire.SystemPreludeTurnID + "|fragment|earlier=false|later=true",
		"turn_e1|full|earlier=false|later=false",
		appwire.SystemPreludeTurnID + "|fragment|earlier=true|later=false",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("turns = %v, want the header, the execution and the prelude run as %v", got, want)
	}
}
