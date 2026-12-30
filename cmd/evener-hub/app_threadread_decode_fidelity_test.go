package hub

import (
	"encoding/json"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

// hubDecodedTurn writes a turn as the daemon persists it and reads it back the
// way the hub's reload path does, so a test asserting on the result is
// asserting on what a returning reader actually gets.
func hubDecodedTurn(t *testing.T, persisted schema.Turn) schema.Turn {
	t.Helper()
	raw, err := json.Marshal(transcript.Entry{Kind: "entry", Seq: 1, Turn: persisted})
	if err != nil {
		t.Fatalf("marshal entry: %v", err)
	}
	turn, ok := decodeTranscriptTurn(raw)
	if !ok {
		t.Fatalf("hub decode rejected the entry:\n%s", raw)
	}
	return turn
}

func replayedTurnItem(t *testing.T, persisted schema.Turn) appwire.ThreadItem {
	t.Helper()
	items := appItemsFromReplayTurn("turn_1", 1, hubDecodedTurn(t, persisted), apptranscript.NewToolCallRegistry())
	if len(items) != 1 {
		t.Fatalf("items = %+v, want exactly one", items)
	}
	return items[0]
}

// Reload must retain a failure's structured diagnostic alongside its text.
func TestReplayTurnCarriesFailureDiagnostic(t *testing.T) {
	persisted := schema.NewTurn(schema.TurnFailure, llm.System("provider error: access denied"))
	persisted.Error = &schema.TurnFailureInfo{
		Message: "provider error: access denied",
		Source:  "provider",
		Title:   "Access denied",
		Hint:    "check the API key",
		Cause:   &schema.TurnFailureCause{Kind: "provider", Provider: "openai", Model: "gpt-5.2", Status: 403},
	}
	got := hubDecodedTurn(t, persisted)

	if got.Kind != schema.TurnFailure {
		t.Fatalf("Kind = %q, want %q", got.Kind, schema.TurnFailure)
	}
	if got.Error == nil {
		t.Fatal("Error is nil: the failure diagnostic did not survive the transcript round trip")
	}
	if got.Error.Message != persisted.Error.Message {
		t.Errorf("Error.Message = %q, want %q", got.Error.Message, persisted.Error.Message)
	}
	if got.Error.Source != persisted.Error.Source || got.Error.Title != persisted.Error.Title || got.Error.Hint != persisted.Error.Hint {
		t.Errorf("Error source/title/hint = %q/%q/%q, want the persisted diagnostic", got.Error.Source, got.Error.Title, got.Error.Hint)
	}
	if got.Error.Cause == nil {
		t.Fatal("Error.Cause is nil: the structured cause did not survive the transcript round trip")
	}
	if got.Error.Cause.Kind != "provider" || got.Error.Cause.Provider != "openai" || got.Error.Cause.Model != "gpt-5.2" || got.Error.Cause.Status != 403 {
		t.Errorf("Error.Cause = %+v", got.Error.Cause)
	}
}

func TestReplayedFailureProjectsFailedItem(t *testing.T) {
	const message = "provider error: access denied"
	persisted := schema.NewTurn(schema.TurnFailure, llm.System(message))
	persisted.Error = &schema.TurnFailureInfo{Message: message}

	item := replayedTurnItem(t, persisted)
	if item.Status != appwire.TurnStatusFailed {
		t.Errorf("Status = %q, want %q", item.Status, appwire.TurnStatusFailed)
	}
	if item.EventKind != appwire.ThreadItemEventKindError {
		t.Errorf("EventKind = %q, want %q", item.EventKind, appwire.ThreadItemEventKindError)
	}
	if item.Error != persisted.Error.Message {
		t.Errorf("Error = %q, want %q", item.Error, persisted.Error.Message)
	}
}

// Hook visibility on reload depends on the typed exit code.
func TestReplayTurnCarriesHookExitCode(t *testing.T) {
	persisted := schema.NewTurn(schema.TurnHookCompleted, llm.System("Stop hook my-plugin exit 3"))
	persisted.Hook = &schema.HookInfo{
		Event:      "Stop",
		HookType:   "command",
		Matcher:    "*",
		PluginName: "my-plugin",
		ExitCode:   3,
		DurationMS: 12,
	}
	got := hubDecodedTurn(t, persisted)

	if got.Kind != schema.TurnHookCompleted {
		t.Fatalf("Kind = %q, want %q", got.Kind, schema.TurnHookCompleted)
	}
	if got.Hook == nil {
		t.Fatal("Hook is nil: the hook detail did not survive the transcript round trip")
	}
	if got.Hook.ExitCode != 3 {
		t.Errorf("Hook.ExitCode = %d, want 3", got.Hook.ExitCode)
	}
	if got.Hook.Event != "Stop" || got.Hook.PluginName != "my-plugin" {
		t.Errorf("Hook = %+v, want the persisted detail", got.Hook)
	}
}

// A hook that exited 0 must arrive as a present zero. Serialised away, the
// reloaded item would carry no code and "Hook exits (normal only)" would hide
// the clean hook it exists to show.
func TestReplayedCleanHookKeepsItsZeroExit(t *testing.T) {
	persisted := schema.NewTurn(schema.TurnHookCompleted, llm.System("SessionStart hook exit 0"))
	persisted.Hook = &schema.HookInfo{Event: "SessionStart", ExitCode: 0}

	item := replayedTurnItem(t, persisted)
	if item.EventKind != appwire.ThreadItemEventKindHookCompleted {
		t.Errorf("EventKind = %q, want %q", item.EventKind, appwire.ThreadItemEventKindHookCompleted)
	}
	if item.ExitCode == nil {
		t.Fatal("ExitCode is nil after reload; the normal-only toggle would hide this clean hook")
	}
	if *item.ExitCode != 0 {
		t.Errorf("ExitCode = %d, want 0", *item.ExitCode)
	}
}
