package apptranscript

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// kata qm9y: a persisted HOOK_COMPLETED entry projects to the same
// systemMessage item the live projector emits, so Settings -> Transcript's
// hook-exit toggles have something to act on after a reload.
func TestProjectTurnRendersHookCompleted(t *testing.T) {
	out, _ := ProjectTurnParts("turn_7", 7, schema.Turn{
		Kind:    schema.TurnHookCompleted,
		Message: llm.System("PreToolUse hook my-plugin Bash command exit 0"),
		Hook:    &schema.HookInfo{Event: "PreToolUse", HookType: "command", Matcher: "Bash", PluginName: "my-plugin"},
	}, NewToolCallRegistry(), nil, nil)

	if len(out) != 1 {
		t.Fatalf("items = %+v, want exactly one", out)
	}
	item := out[0]
	if item.Type != "systemMessage" {
		t.Errorf("Type = %q, want systemMessage", item.Type)
	}
	if item.TurnID != "turn_7" || item.TranscriptEntryIndex != 7 {
		t.Errorf("TurnID/TranscriptEntryIndex = %q/%d, want turn_7/7", item.TurnID, item.TranscriptEntryIndex)
	}
	if item.EventKind != appwire.ThreadItemEventKindHookCompleted {
		t.Errorf("EventKind = %q, want %q", item.EventKind, appwire.ThreadItemEventKindHookCompleted)
	}
	if item.Text != "PreToolUse hook my-plugin Bash command exit 0" {
		t.Errorf("Text = %q, want the hook announcement", item.Text)
	}
	// The typed exit code is what the toggles split on. A clean exit must be
	// a present zero, never an absent one: absent means "this daemon did not
	// record a code", which the normal-only toggle deliberately hides.
	if item.ExitCode == nil {
		t.Fatal("ExitCode is nil for a hook that exited 0; the normal-only toggle would hide a clean hook")
	}
	if *item.ExitCode != 0 {
		t.Errorf("ExitCode = %d, want 0", *item.ExitCode)
	}
}

// A non-zero exit must survive the round trip verbatim, or a reloaded broken
// hook renders as a clean one.
func TestProjectTurnCarriesNonZeroHookExit(t *testing.T) {
	out, _ := ProjectTurnParts("turn_1", 1, schema.Turn{
		Kind:    schema.TurnHookCompleted,
		Message: llm.System("Stop hook exit 3"),
		Hook:    &schema.HookInfo{Event: "Stop", ExitCode: 3},
	}, NewToolCallRegistry(), nil, nil)

	if len(out) != 1 {
		t.Fatalf("items = %+v, want exactly one", out)
	}
	if out[0].ExitCode == nil || *out[0].ExitCode != 3 {
		t.Fatalf("ExitCode = %v, want 3", out[0].ExitCode)
	}
}

// An entry written by a daemon that recorded no hook detail still renders its
// line rather than vanishing, and reports no exit code rather than a
// fabricated zero.
func TestProjectTurnRendersHookCompletedWithoutDetail(t *testing.T) {
	out, _ := ProjectTurnParts("turn_2", 2, schema.Turn{
		Kind:    schema.TurnHookCompleted,
		Message: llm.System("SessionStart hook"),
	}, NewToolCallRegistry(), nil, nil)

	if len(out) != 1 {
		t.Fatalf("items = %+v, want exactly one", out)
	}
	if out[0].Text != "SessionStart hook" {
		t.Errorf("Text = %q, want the announcement", out[0].Text)
	}
	if out[0].ExitCode != nil {
		t.Errorf("ExitCode = %d, want nil (never fabricate a zero)", *out[0].ExitCode)
	}
}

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
