package apptranscript

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// A HOOK_COMPLETED entry is presentational; it must not claim the wrapping
// turn failed, whatever the hook's exit code was. A non-zero hook exit is not
// a turn failure.
func TestHookCompletedDoesNotStampTurnFailure(t *testing.T) {
	turn := appwire.Turn{Status: appwire.TurnStatusCompleted}
	StampTurnFailure(&turn, schema.Turn{
		Kind: schema.TurnHookCompleted,
		Hook: &schema.HookInfo{Event: "Stop", ExitCode: 9},
	})
	if turn.Status != appwire.TurnStatusCompleted {
		t.Errorf("Status = %q, want it left as %q", turn.Status, appwire.TurnStatusCompleted)
	}
}

func TestProjectTurnHookCompleted(t *testing.T) {
	zero := int64(0)
	three := int64(3)
	for _, tc := range []struct {
		name          string
		turn          schema.Turn
		turnID        string
		entryIndex    int
		checkIdentity bool
		wantText      string
		wantExitCode  *int64
	}{
		{
			name: "detailed",
			turn: schema.Turn{
				Kind:    schema.TurnHookCompleted,
				Message: llm.System("PreToolUse hook my-plugin Bash command exit 0"),
				Hook:    &schema.HookInfo{Event: "PreToolUse", HookType: "command", Matcher: "Bash", PluginName: "my-plugin"},
			},
			turnID:        "turn_7",
			entryIndex:    7,
			checkIdentity: true,
			wantText:      "PreToolUse hook my-plugin Bash command exit 0",
			wantExitCode:  &zero,
		},
		{
			name: "nonzero_exit",
			turn: schema.Turn{
				Kind:    schema.TurnHookCompleted,
				Message: llm.System("Stop hook exit 3"),
				Hook:    &schema.HookInfo{Event: "Stop", ExitCode: 3},
			},
			turnID:       "turn_1",
			entryIndex:   1,
			wantExitCode: &three,
		},
		{
			name: "without_detail",
			turn: schema.Turn{
				Kind:    schema.TurnHookCompleted,
				Message: llm.System("SessionStart hook"),
			},
			turnID:       "turn_2",
			entryIndex:   2,
			wantText:     "SessionStart hook",
			wantExitCode: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, _ := ProjectTurnParts(tc.turnID, tc.entryIndex, tc.turn, NewToolCallRegistry(), nil, nil)
			if len(out) != 1 {
				t.Fatalf("items = %+v, want exactly one", out)
			}
			item := out[0]
			if tc.checkIdentity {
				if item.Type != "systemMessage" || item.TurnID != tc.turnID || item.TranscriptEntryIndex != tc.entryIndex {
					t.Errorf("item = %+v, want systemMessage at %s/%d", item, tc.turnID, tc.entryIndex)
				}
				if item.EventKind != appwire.ThreadItemEventKindHookCompleted {
					t.Errorf("EventKind = %q, want %q", item.EventKind, appwire.ThreadItemEventKindHookCompleted)
				}
			}
			if tc.wantText != "" && item.Text != tc.wantText {
				t.Errorf("Text = %q, want %q", item.Text, tc.wantText)
			}
			if tc.wantExitCode == nil {
				if item.ExitCode != nil {
					t.Errorf("ExitCode = %d, want nil (never fabricate a zero)", *item.ExitCode)
				}
			} else if item.ExitCode == nil || *item.ExitCode != *tc.wantExitCode {
				t.Errorf("ExitCode = %v, want %d", item.ExitCode, *tc.wantExitCode)
			}
		})
	}
}
