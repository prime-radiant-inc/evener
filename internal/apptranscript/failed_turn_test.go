package apptranscript

import (
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// kata mcgh: a persisted TurnFailure projects to a systemMessage item that
// says the turn failed and carries the diagnostic — the reload counterpart of
// the live projector's failed NotifyTurnCompleted.
func TestProjectTurnRendersFailedTurn(t *testing.T) {
	out, _ := ProjectTurnParts("turn_4", 4, schema.Turn{
		Kind:    schema.TurnFailure,
		Message: llm.System("provider error: access denied"),
		Error: &schema.TurnFailureInfo{
			Message: "provider error: access denied",
			Source:  "provider",
			Title:   "Access denied",
			Hint:    "check the API key",
			Cause:   &schema.TurnFailureCause{Kind: "provider", Provider: "openai", Model: "gpt-5.2", Status: 403},
		},
	}, NewToolCallRegistry(), nil, nil)

	if len(out) != 1 {
		t.Fatalf("items = %+v, want exactly one", out)
	}
	item := out[0]
	if item.Type != "systemMessage" {
		t.Errorf("Type = %q, want systemMessage", item.Type)
	}
	if item.TurnID != "turn_4" || item.TranscriptEntryIndex != 4 {
		t.Errorf("TurnID/TranscriptEntryIndex = %q/%d, want turn_4/4", item.TurnID, item.TranscriptEntryIndex)
	}
	if item.Status != appwire.TurnStatusFailed {
		t.Errorf("Status = %q, want %q", item.Status, appwire.TurnStatusFailed)
	}
	if item.EventKind != appwire.ThreadItemEventKindError {
		t.Errorf("EventKind = %q, want %q", item.EventKind, appwire.ThreadItemEventKindError)
	}
	if item.Error != "provider error: access denied" {
		t.Errorf("Error = %q, want the diagnostic message", item.Error)
	}
	if item.Text != "provider error: access denied" {
		t.Errorf("Text = %q, want the diagnostic message", item.Text)
	}
}

// A TurnFailure with no diagnostic at all still renders: a failure the reader
// cannot see is the bug this fix exists to close.
func TestProjectTurnRendersFailedTurnWithoutDiagnostic(t *testing.T) {
	out, _ := ProjectTurnParts("turn_1", 1, schema.Turn{
		Kind:    schema.TurnFailure,
		Message: llm.System("something broke"),
	}, NewToolCallRegistry(), nil, nil)

	if len(out) != 1 {
		t.Fatalf("items = %+v, want exactly one", out)
	}
	if out[0].Status != appwire.TurnStatusFailed {
		t.Errorf("Status = %q, want %q", out[0].Status, appwire.TurnStatusFailed)
	}
	if out[0].Error != "something broke" {
		t.Errorf("Error = %q, want the turn text as the fallback diagnostic", out[0].Error)
	}
}

// A failure carrying no text anywhere still produces a visible item rather
// than vanishing the way a blank model-switch marker does.
func TestProjectTurnRendersFailedTurnWithNoText(t *testing.T) {
	out, _ := ProjectTurnParts("turn_1", 1, schema.Turn{Kind: schema.TurnFailure}, NewToolCallRegistry(), nil, nil)
	if len(out) != 1 {
		t.Fatalf("items = %+v, want exactly one", out)
	}
	if out[0].Status != appwire.TurnStatusFailed {
		t.Errorf("Status = %q, want %q", out[0].Status, appwire.TurnStatusFailed)
	}
	if out[0].Text == "" {
		t.Error("Text is empty; a textless failure must still say the turn failed")
	}
}

func writeFailureTranscript(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "s.transcript.jsonl")
	w, err := transcript.NewWriter(path, transcript.Header{
		Kind:          "header",
		FormatVersion: transcript.FormatVersion,
		SessionID:     "s",
		ProfileID:     "openai",
		Model:         "gpt-5.2",
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnUserInput, llm.User("hi")), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatalf("append user input: %v", err)
	}
	failure := schema.NewTurn(schema.TurnFailure, llm.System("provider error: access denied"))
	failure.Error = &schema.TurnFailureInfo{
		Message: "provider error: access denied",
		Source:  "provider",
		Title:   "Access denied",
		Hint:    "check the API key",
		Cause:   &schema.TurnFailureCause{Kind: "provider", Provider: "openai", Model: "gpt-5.2", Status: 403},
	}
	if _, err := w.Record(failure, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatalf("append failure: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return path
}

func failureProjector(turn schema.Turn, turnID string, entryIndex int) []appwire.ThreadItem {
	items, _ := ProjectTurnParts(turnID, entryIndex, turn, NewToolCallRegistry(), nil, nil)
	return items
}

// The reloaded turn wrapping a persisted failure reports the same
// status/error the live NotifyTurnCompleted did, instead of the blanket
// "completed" every reloaded turn used to claim.
func TestItemTurnsFromFileStampsFailedTurnStatus(t *testing.T) {
	proj, err := ItemTurnProjectionFromFile(writeFailureTranscript(t), 1<<20, failureProjector)
	if err != nil {
		t.Fatalf("ItemTurnProjectionFromFile: %v", err)
	}
	turns := proj.Turns
	// By value with a found flag, not a pointer: staticcheck cannot see that
	// t.Fatalf terminates, so a nil-check-then-dereference here reads to it as
	// a possible nil deref (SA5011). A zero Turn fails the assertions below
	// loudly rather than panicking, so nothing is lost.
	var failed appwire.Turn
	var found bool
	for _, turn := range turns {
		if turn.Status == appwire.TurnStatusFailed {
			failed, found = turn, true
		}
	}
	if !found {
		t.Fatalf("no failed turn in %d reloaded turns; a failed turn must not read as completed", len(turns))
	}
	if failed.Error == nil {
		t.Fatal("failed turn carries no Error; the live wire shape carries one")
	}
	if failed.Error.Message != "provider error: access denied" {
		t.Errorf("Error.Message = %q", failed.Error.Message)
	}
	if failed.Error.Title != "Access denied" || failed.Error.Hint != "check the API key" || failed.Error.Source != "provider" {
		t.Errorf("Error source/title/hint = %q/%q/%q, want the persisted diagnostic", failed.Error.Source, failed.Error.Title, failed.Error.Hint)
	}
	if failed.Error.Cause == nil {
		t.Fatal("Error.Cause is nil; the persisted structured cause was dropped")
	}
	if failed.Error.Cause.Kind != "provider" || failed.Error.Cause.Provider != "openai" || failed.Error.Cause.Status != 403 {
		t.Errorf("Error.Cause = %+v", failed.Error.Cause)
	}
}

func TestProjectTurnFailureMarker(t *testing.T) {
	for _, tc := range []struct {
		name             string
		turn             schema.Turn
		turnID           string
		entryIndex       int
		checkIdentity    bool
		wantError        string
		wantText         string
		wantTextNonEmpty bool
	}{
		{
			name: "with_diagnostic",
			turn: schema.Turn{
				Kind:    schema.TurnFailure,
				Message: llm.System("provider error: access denied"),
				Error: &schema.TurnFailureInfo{
					Message: "provider error: access denied",
					Source:  "provider",
					Title:   "Access denied",
					Hint:    "check the API key",
					Cause:   &schema.TurnFailureCause{Kind: "provider", Provider: "openai", Model: "gpt-5.2", Status: 403},
				},
			},
			turnID:        "turn_4",
			entryIndex:    4,
			checkIdentity: true,
			wantError:     "provider error: access denied",
			wantText:      "provider error: access denied",
		},
		{
			name:       "without_diagnostic",
			turn:       schema.Turn{Kind: schema.TurnFailure, Message: llm.System("something broke")},
			turnID:     "turn_1",
			entryIndex: 1,
			wantError:  "something broke",
		},
		{
			name:             "no_text",
			turn:             schema.Turn{Kind: schema.TurnFailure},
			turnID:           "turn_1",
			entryIndex:       1,
			wantTextNonEmpty: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, _ := ProjectTurnParts(tc.turnID, tc.entryIndex, tc.turn, NewToolCallRegistry(), nil, nil)
			if len(out) != 1 {
				t.Fatalf("items = %+v, want exactly one", out)
			}
			item := out[0]
			if item.Status != appwire.TurnStatusFailed {
				t.Errorf("Status = %q, want %q", item.Status, appwire.TurnStatusFailed)
			}
			if tc.checkIdentity {
				if item.Type != "systemMessage" || item.TurnID != tc.turnID || item.TranscriptEntryIndex != tc.entryIndex {
					t.Errorf("item = %+v, want systemMessage at %s/%d", item, tc.turnID, tc.entryIndex)
				}
				if item.EventKind != appwire.ThreadItemEventKindError {
					t.Errorf("EventKind = %q, want %q", item.EventKind, appwire.ThreadItemEventKindError)
				}
			}
			if tc.wantError != "" && item.Error != tc.wantError {
				t.Errorf("Error = %q, want %q", item.Error, tc.wantError)
			}
			if tc.wantText != "" && item.Text != tc.wantText {
				t.Errorf("Text = %q, want %q", item.Text, tc.wantText)
			}
			if tc.wantTextNonEmpty && item.Text == "" {
				t.Error("Text is empty; a textless failure must still say the turn failed")
			}
		})
	}
}
