package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// compactWireCall builds a compact_context call from the model's raw argument
// bytes, so an explicit null reaches schema validation and Exec.
func compactWireCall(id, wireArgs string) llm.ToolCallData {
	return llm.ToolCallData{ID: id, Name: "compact_context", Arguments: json.RawMessage(wireArgs)}
}

// TestCompactContext_AcceptsDocumentedNullArguments drives compact_context
// through the registry: the descriptions promise that an omitted or null note
// and instructions are the empty string, and that an omitted or null
// reload_skills is no selection. Each documented shape must reach Exec and act
// as its description says, instead of being rejected as invalid arguments.
func TestCompactContext_AcceptsDocumentedNullArguments(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		wireArgs   string
		wantNote   string
		wantForced bool
	}{
		{"null note clears the pending note", `{"note_to_self":null}`, "", false},
		{"no arguments at all clear the pending note", `{}`, "", false},
		{"null instructions keep the note and ask for a compaction", `{"note_to_self":"keep me","compaction_instructions":null}`, "keep me", true},
		{"null reload_skills is no selection", `{"note_to_self":"","reload_skills":null}`, "", false},
		{"empty reload_skills still compacts without a note", `{"reload_skills":[]}`, "", true},
		{"every null together is the same clear", `{"note_to_self":null,"compaction_instructions":null,"reload_skills":null}`, "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newTestSession(t)
			s.setPinnedNote("stale note")

			res := s.reg.ExecuteCall(context.Background(), nil, compactWireCall("call_compact_context", tc.wireArgs))
			if res.IsError {
				t.Fatalf("compact_context rejected documented arguments %s: %s", tc.wireArgs, res.Output)
			}
			if got := s.pinnedNote(); got != tc.wantNote {
				t.Fatalf("pinned note after %s = %q, want %q", tc.wireArgs, got, tc.wantNote)
			}
			_, forced := s.takeForceRequest()
			if forced != tc.wantForced {
				t.Fatalf("compaction requested after %s = %v, want %v", tc.wireArgs, forced, tc.wantForced)
			}
		})
	}
}

// TestCompactContext_RejectsWrongArgumentTypes keeps validation strict where a
// value cannot be read as the zero value the descriptions name: a wrong note or
// instructions type is still a rejected call that mutates nothing. An invalid
// reload_skills shape is pinned in TestSkillReloadSelection_CompactToolSchemaInvalidSchedulesNothing.
func TestCompactContext_RejectsWrongArgumentTypes(t *testing.T) {
	t.Parallel()

	s := newTestSession(t)
	s.setPinnedNote("stale note")
	for _, wireArgs := range []string{
		`{"note_to_self":7}`,
		`{"note_to_self":true}`,
		`{"note_to_self":{}}`,
		`{"note_to_self":"","compaction_instructions":7}`,
		`{"note_to_self":"","compaction_instructions":[]}`,
	} {
		t.Run(wireArgs, func(t *testing.T) {
			res := s.reg.ExecuteCall(context.Background(), nil, compactWireCall("call_compact_context", wireArgs))
			if !res.IsError {
				t.Fatalf("compact_context accepted wrong-typed arguments %s: %s", wireArgs, res.Output)
			}
			if got := s.pinnedNote(); got != "stale note" {
				t.Fatalf("rejected call %s mutated the note: got %q", wireArgs, got)
			}
			if _, forced := s.takeForceRequest(); forced {
				t.Fatalf("rejected call %s requested a compaction", wireArgs)
			}
		})
	}
}

// TestCompactContext_SchemaAcceptsNullArguments pins the two documented
// nullable arguments at the schema level. reload_skills' shape and the absence
// of a required note_to_self are pinned in
// TestSkillReloadSelection_CompactToolSchemaShape.
func TestCompactContext_SchemaAcceptsNullArguments(t *testing.T) {
	t.Parallel()

	props, ok := defCompact().Parameters["properties"].(map[string]any)
	if !ok {
		t.Fatalf("compact_context properties = %T, want map[string]any", defCompact().Parameters["properties"])
	}
	for _, key := range []string{"note_to_self", "compaction_instructions"} {
		prop, ok := props[key].(map[string]any)
		if !ok {
			t.Fatalf("compact_context missing %q; got properties %v", key, props)
		}
		types, ok := prop["type"].([]string)
		if !ok {
			t.Fatalf("%s type = %#v (%T), want a []string type list", key, prop["type"], prop["type"])
		}
		if !slices.Contains(types, "string") || !slices.Contains(types, "null") {
			t.Errorf("%s schema type %v, want string-or-null", key, types)
		}
	}
}

func TestCompactTool_PinsAndRequests(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	rt := s.reg.Get("compact_context")
	if rt == nil {
		t.Fatal("compact tool not registered")
	}
	_, err := rt.Exec(context.Background(), nil, map[string]any{
		"note_to_self":            "keep the migration plan",
		"compaction_instructions": "drop the build logs",
	})
	if err != nil {
		t.Fatalf("compact exec: %v", err)
	}
	if s.pinnedNote() != "keep the migration plan" {
		t.Fatalf("note not pinned: got %q", s.pinnedNote())
	}
	instr, ok := s.takeForceRequest()
	if !ok || instr != "drop the build logs" {
		t.Fatalf("force not requested: %q %v", instr, ok)
	}
}

func TestCompactTool_ClearNote_NoForce(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.setPinnedNote("old")
	rt := s.reg.Get("compact_context")
	if rt == nil {
		t.Fatal("compact tool not registered")
	}
	if _, err := rt.Exec(context.Background(), nil, map[string]any{"note_to_self": ""}); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if s.pinnedNote() != "" {
		t.Fatalf("empty note should clear, got %q", s.pinnedNote())
	}
	if _, ok := s.takeForceRequest(); ok {
		t.Fatal("clearing a note must not force a compaction")
	}
}

func TestCompactTool_DoubleCompact_Errors(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	rt := s.reg.Get("compact_context")
	if _, err := rt.Exec(context.Background(), nil, map[string]any{"note_to_self": "a"}); err != nil {
		t.Fatalf("first compact: %v", err)
	}
	if _, err := rt.Exec(context.Background(), nil, map[string]any{"note_to_self": "b"}); err == nil {
		t.Fatal("second compact in the same round must error")
	}
	// The rejected second call must not have clobbered the accepted first note.
	if got := s.pinnedNote(); got != "a" {
		t.Fatalf("rejected double-call mutated the note: got %q, want %q", got, "a")
	}
}

func TestPredictionMessage(t *testing.T) {
	t.Parallel()
	pinnedLight := predictionMessage(false, lowPressurePredict-0.1, false)
	clearedLight := predictionMessage(true, lowPressurePredict-0.1, false)
	if pinnedLight == "" || pinnedLight == clearedLight {
		t.Fatalf("pinned-light: %q, cleared-light: %q", pinnedLight, clearedLight)
	}
	pinnedLightFoldable := predictionMessage(false, lowPressurePredict-0.1, true)
	wantSeam := predictionMessage(false, lowPressurePredict+0.1, true)
	if pinnedLightFoldable != wantSeam || pinnedLightFoldable == pinnedLight {
		t.Fatalf("pinned-light-foldable: %q, want %q (diff from %q)", pinnedLightFoldable, wantSeam, pinnedLight)
	}
	clearedHeavy := predictionMessage(true, lowPressurePredict+0.1, true)
	if clearedHeavy == "" || clearedHeavy == wantSeam || clearedHeavy == clearedLight {
		t.Fatalf("cleared-heavy: %q", clearedHeavy)
	}
}

func TestCompactTool_LowPressurePredictionReflectsFoldableHistory(t *testing.T) {
	t.Parallel()
	// 1. With empty history (no foldable turns) and light pressure, it matches predictionMessage for non-foldable light context.
	sLight := newTestSession(t)
	if sLight.hasFoldableHistory() {
		t.Fatal("expected empty history to report no foldable turns")
	}
	rtLight := sLight.reg.Get("compact_context")
	if rtLight == nil {
		t.Fatal("compact tool not registered")
	}
	resLight, err := rtLight.Exec(context.Background(), nil, map[string]any{"note_to_self": "pinned note"})
	if err != nil {
		t.Fatalf("compact exec: %v", err)
	}
	srLight, ok := resLight.(tool.StateResult)
	if !ok {
		t.Fatalf("expected StateResult, got %T", resLight)
	}
	wantLight := predictionMessage(false, sLight.contextPressure(), false)
	if srLight.Output != wantLight {
		t.Fatalf("srLight.Output = %q, want %q", srLight.Output, wantLight)
	}

	// 2. With history larger than PreserveRecentTurns (e.g. 10 turns > 6), even at low pressure (< 0.30),
	// it must match predictionMessage for seam compaction and differ from the light non-foldable prediction.
	sHeavy := newTestSession(t)
	sHeavy.mu.Lock()
	for i := range 10 {
		sHeavy.history = append(sHeavy.history, schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("turn %d", i))))
	}
	sHeavy.mu.Unlock()
	if !sHeavy.hasFoldableHistory() {
		t.Fatal("expected 10-turn history to report foldable turns")
	}

	rtHeavy := sHeavy.reg.Get("compact_context")
	if rtHeavy == nil {
		t.Fatal("compact tool not registered")
	}
	resHeavy, err := rtHeavy.Exec(context.Background(), nil, map[string]any{"note_to_self": "pinned note 2"})
	if err != nil {
		t.Fatalf("compact exec: %v", err)
	}
	srHeavy, ok := resHeavy.(tool.StateResult)
	if !ok {
		t.Fatalf("expected StateResult, got %T", resHeavy)
	}
	if srHeavy.Output == srLight.Output {
		t.Fatalf("foldable history output must differ from non-foldable output: %q", srHeavy.Output)
	}
	wantHeavy := predictionMessage(false, 0.50, true)
	if srHeavy.Output != wantHeavy {
		t.Fatalf("srHeavy.Output = %q, want seam compaction prediction %q", srHeavy.Output, wantHeavy)
	}
}

func TestCompactTool_LowPressurePredictionAtPreserveRecentBoundary(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	// Exactly 6 turns (equal to PreserveRecentTurns):
	// During tool execution, TurnAssistant is turn 6, and TurnToolResults will be turn 7
	// before compaction runs at the seam. hasFoldableHistory must account for it.
	s.mu.Lock()
	for i := range 6 {
		s.history = append(s.history, schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("turn %d", i))))
	}
	s.mu.Unlock()

	if !s.hasFoldableHistory() {
		t.Fatal("expected 6-turn history to report foldable turns accounting for in-flight tool result")
	}

	rt := s.reg.Get("compact_context")
	if rt == nil {
		t.Fatal("compact tool not registered")
	}
	res, err := rt.Exec(context.Background(), nil, map[string]any{"note_to_self": "boundary note"})
	if err != nil {
		t.Fatalf("compact exec: %v", err)
	}
	sr, ok := res.(tool.StateResult)
	if !ok {
		t.Fatalf("expected StateResult, got %T", res)
	}
	want := predictionMessage(false, 0.50, true)
	if sr.Output != want {
		t.Fatalf("at boundary len==6, sr.Output = %q, want seam compaction prediction %q", sr.Output, want)
	}
}
