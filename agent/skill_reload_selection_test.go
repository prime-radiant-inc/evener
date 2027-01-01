package agent

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
)

func newReloadSelectionSession(t *testing.T) *Session {
	t.Helper()
	s := newTestSession(t)
	s.skillLifecycle.Inventory["scope:probe"] = schema.SkillInventoryEntry{Ordinary: &schema.OrdinarySkillActivation{Description: "opaque-probe"}}
	return s
}

// TestSkillReloadSelection_CompactToolStoresValidSelection drives the real
// compact_context handler: a schema-valid call with a selection pins the note,
// schedules the compaction, and records the parsed (ordered, deduplicated)
// selection as pending operation metadata.
func TestSkillReloadSelection_CompactToolStoresValidSelection(t *testing.T) {
	t.Parallel()
	s := newReloadSelectionSession(t)
	rt := s.reg.Get("compact_context")
	if rt == nil {
		t.Fatal("compact tool not registered")
	}
	_, err := rt.Exec(context.Background(), nil, map[string]any{
		"note_to_self":  "keep the plan",
		"reload_skills": []any{"scope:probe", "scope:probe"},
	})
	if err != nil {
		t.Fatalf("compact exec: %v", err)
	}
	if s.pinnedNote() != "keep the plan" {
		t.Fatalf("note not pinned: %q", s.pinnedNote())
	}
	if _, ok := s.takeForceRequest(); !ok {
		t.Fatal("compaction not scheduled")
	}
	sel := cycleSkillReloadSelection(s)
	if sel.State != "valid" || !reflect.DeepEqual(sel.Names, []string{"scope:probe"}) {
		t.Fatalf("pending selection = %+v, want valid [scope:probe]", sel)
	}
}

// TestSkillReloadSelection_CompactToolUnknownNameKeepsNote proves an accepted
// call whose selection names an unknown skill still pins the valid note and
// schedules the compaction; only the selection comes out invalid.
func TestSkillReloadSelection_CompactToolUnknownNameKeepsNote(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	rt := s.reg.Get("compact_context")
	_, err := rt.Exec(context.Background(), nil, map[string]any{
		"note_to_self":  "keep the plan",
		"reload_skills": []any{"scope:missing"},
	})
	if err != nil {
		t.Fatalf("compact exec: %v", err)
	}
	if s.pinnedNote() != "keep the plan" {
		t.Fatalf("invalid selection must not discard the valid note, got %q", s.pinnedNote())
	}
	if _, ok := s.takeForceRequest(); !ok {
		t.Fatal("compaction not scheduled")
	}
	sel := cycleSkillReloadSelection(s)
	if sel.State != "invalid" || sel.ErrorCode != "unknown_skill" {
		t.Fatalf("pending selection = %+v, want invalid/unknown_skill", sel)
	}
}

// TestSkillReloadSelection_CompactToolSelectionOnlyRequestsCompaction: an
// explicit empty selection with an empty note still requests the compaction
// (selection presence is independent of note presence), while an absent or
// null selection keeps today's clear-note-without-compaction behavior.
func TestSkillReloadSelection_CompactToolSelectionOnlyRequestsCompaction(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	rt := s.reg.Get("compact_context")
	s.setPinnedNote("old")
	if _, err := rt.Exec(context.Background(), nil, map[string]any{
		"note_to_self":  "",
		"reload_skills": []any{},
	}); err != nil {
		t.Fatalf("selection-only exec: %v", err)
	}
	if s.pinnedNote() != "" {
		t.Fatalf("empty note must clear, got %q", s.pinnedNote())
	}
	if _, ok := s.takeForceRequest(); !ok {
		t.Fatal("an explicit empty selection must still request the compaction")
	}
	if sel := cycleSkillReloadSelection(s); sel.State != "valid" || len(sel.Names) != 0 {
		t.Fatalf("pending selection = %+v, want valid empty", sel)
	}

	if _, err := rt.Exec(context.Background(), nil, map[string]any{
		"note_to_self":  "",
		"reload_skills": nil,
	}); err != nil {
		t.Fatalf("null-selection exec: %v", err)
	}
	if _, ok := s.takeForceRequest(); ok {
		t.Fatal("a null selection is absent: clear-note must not request a compaction")
	}
}

// TestSkillReloadSelection_CompactToolDoubleCallKeepsFirstSelection: a rejected
// second pending request overwrites neither the first note nor its selection.
func TestSkillReloadSelection_CompactToolDoubleCallKeepsFirstSelection(t *testing.T) {
	t.Parallel()
	s := newReloadSelectionSession(t)
	rt := s.reg.Get("compact_context")
	if _, err := rt.Exec(context.Background(), nil, map[string]any{
		"note_to_self":  "first",
		"reload_skills": []any{"scope:probe"},
	}); err != nil {
		t.Fatalf("first compact: %v", err)
	}
	if _, err := rt.Exec(context.Background(), nil, map[string]any{
		"note_to_self":  "second",
		"reload_skills": []any{},
	}); err == nil {
		t.Fatal("second compact in the same round must error")
	}
	if got := s.pinnedNote(); got != "first" {
		t.Fatalf("rejected double-call mutated the note: %q", got)
	}
	if sel := cycleSkillReloadSelection(s); sel.State != "valid" || !reflect.DeepEqual(sel.Names, []string{"scope:probe"}) {
		t.Fatalf("rejected double-call mutated the selection: %+v", sel)
	}
}

// TestSkillReloadSelection_CompactToolSchemaShape pins the wire contract of
// the compact_context parameters: note_to_self is optional because an omitted
// or null one is the empty note the tool reads, and reload_skills is an
// optional array-or-null whose elements validate as strings.
func TestSkillReloadSelection_CompactToolSchemaShape(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	rt := s.reg.Get("compact_context")
	if rt == nil {
		t.Fatal("compact tool not registered")
	}
	props, _ := rt.Definition.Parameters["properties"].(map[string]any)
	sel, _ := props["reload_skills"].(map[string]any)
	types, _ := sel["type"].([]string)
	if !slices.Contains(types, "array") || !slices.Contains(types, "null") {
		t.Fatalf("reload_skills schema type = %v, want an array-or-null property", sel["type"])
	}
	items, _ := sel["items"].(map[string]any)
	if items["type"] != "string" {
		t.Fatalf("reload_skills items schema = %v, want string elements", items)
	}
	required, _ := rt.Definition.Parameters["required"].([]string)
	if slices.Contains(required, "note_to_self") {
		t.Fatalf("required = %v, want note_to_self optional", required)
	}
}

// TestSkillReloadSelection_CompactToolSchemaInvalidSchedulesNothing drives the
// real registry dispatch: reload_skills with a non-string element, or a value
// that is not an array (or null), fails schema validation, so the handler never
// runs and no compaction is scheduled.
func TestSkillReloadSelection_CompactToolSchemaInvalidSchedulesNothing(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	for _, tc := range []struct{ name, args string }{
		{"non-string element", `{"note_to_self":"keep","reload_skills":[42]}`},
		{"selection not an array", `{"note_to_self":"keep","reload_skills":"scope:probe"}`},
		{"selection an object", `{"note_to_self":"keep","reload_skills":{}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := s.reg.ExecuteCall(context.Background(), nil, compactWireCall("call-"+tc.name, tc.args))
			if !res.IsError {
				t.Fatalf("schema-invalid call was not rejected: %q", res.Output)
			}
			if s.pinnedNote() != "" {
				t.Fatalf("schema-invalid call pinned a note: %q", s.pinnedNote())
			}
			if _, ok := s.takeForceRequest(); ok {
				t.Fatal("schema-invalid call scheduled a compaction")
			}
		})
	}
}

func seedSkillElicitationPressure(t *testing.T, s *Session) {
	t.Helper()
	seedSessionHistory(t, s, 10)
	forcePressureAbove(t, s, s.contextMgr.CheckpointThreshold)
}

// TestSkillReloadElicitation_SessionParsesBlockAndStoresSelection runs the real
// maybeElicitNoteBeforeCompaction path: the elicited free-text note is pinned
// without the valid selection block, and the parsed selection is recorded.
func TestSkillReloadElicitation_SessionParsesBlockAndStoresSelection(t *testing.T) {
	t.Parallel()
	s := newReloadSelectionSession(t)
	s.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) {
		return "keep the token OPAQUE-77\n<skill-reload-selection>{\"reload_skills\":[\"scope:probe\"]}</skill-reload-selection>", nil
	}
	seedSkillElicitationPressure(t, s)

	s.maybeElicitNoteBeforeCompaction(context.Background(), currentHistory(t, s), 0)
	if got := s.pinnedNote(); got != "keep the token OPAQUE-77" {
		t.Fatalf("pinned note = %q, want the free text without the selection block", got)
	}
	if sel := cycleSkillReloadSelection(s); sel.State != "valid" || !reflect.DeepEqual(sel.Names, []string{"scope:probe"}) {
		t.Fatalf("pending selection = %+v, want valid [scope:probe]", sel)
	}
}

// TestSkillReloadElicitation_SessionInvalidSelectionPreservesNote: an
// elicitation whose block is invalid pins the note verbatim (block included)
// and records the invalid selection — it never authorizes a body load.
func TestSkillReloadElicitation_SessionInvalidSelectionPreservesNote(t *testing.T) {
	t.Parallel()
	s := newReloadSelectionSession(t)
	const raw = "keep the token OPAQUE-77\n<skill-reload-selection>{\"reload_skills\":[\"scope:missing\"]}</skill-reload-selection>"
	s.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) { return raw, nil }
	seedSkillElicitationPressure(t, s)

	s.maybeElicitNoteBeforeCompaction(context.Background(), currentHistory(t, s), 0)
	if got := s.pinnedNote(); got != raw {
		t.Fatalf("invalid parsing must preserve the note verbatim, got %q", got)
	}
	if sel := cycleSkillReloadSelection(s); sel.State != "invalid" || sel.ErrorCode != "unknown_skill" {
		t.Fatalf("pending selection = %+v, want invalid/unknown_skill", sel)
	}
}

// TestSkillCompaction_LatchNonemptyNoteSkipsElicitation pins the nonempty-note
// latch: high pressure must not re-elicit over an already-pinned note.
func TestSkillCompaction_LatchNonemptyNoteSkipsElicitation(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	called := false
	s.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) {
		called = true
		return "ELICITED — MUST NOT REPLACE", nil
	}
	s.setPinnedNote("AGENT'S OWN NOTE")
	seedSkillElicitationPressure(t, s)

	s.maybeElicitNoteBeforeCompaction(context.Background(), currentHistory(t, s), 0)
	if called {
		t.Fatal("elicitor must not be called when a note is already set")
	}
	if got := s.pinnedNote(); got != "AGENT'S OWN NOTE" {
		t.Fatalf("agent note must be preserved, got %q", got)
	}
}

// TestSkillCompaction_LatchPendingOperationSkipsElicitation pins the
// pending-operation latch: with an empty note but a pending compaction
// operation, high pressure must not fire the elicitor at all.
func TestSkillCompaction_LatchPendingOperationSkipsElicitation(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	called := false
	s.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) {
		called = true
		return "ELICITED — MUST NOT FIRE", nil
	}
	if _, err := s.requestSkillCompaction(context.Background(), "", "",
		schema.SkillReloadSelection{State: "valid", Names: []string{}}); err != nil {
		t.Fatal(err)
	}
	seedSkillElicitationPressure(t, s)

	s.maybeElicitNoteBeforeCompaction(context.Background(), currentHistory(t, s), 0)
	if called {
		t.Fatal("a pending compaction operation must latch elicitation")
	}
	if got := s.pinnedNote(); got != "" {
		t.Fatalf("empty note must stay empty, got %q", got)
	}
}

// A selection-only first elicitation leaves no pinned note. The pending
// operation must prevent a later invalid selection from replacing it.
func TestSkillCompaction_LatchFirstSelectionWins(t *testing.T) {
	t.Parallel()
	s := newReloadSelectionSession(t)
	calls := 0
	s.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) {
		calls++
		if calls == 1 {
			return `<skill-reload-selection>{"reload_skills":["scope:probe"]}</skill-reload-selection>`, nil
		}
		return "later note\n<skill-reload-selection>{\"reload_skills\":[\"scope:missing\"]}</skill-reload-selection>", nil
	}
	seedSkillElicitationPressure(t, s)

	s.maybeElicitNoteBeforeCompaction(context.Background(), currentHistory(t, s), 0)
	s.maybeElicitNoteBeforeCompaction(context.Background(), currentHistory(t, s), 0)

	if calls != 1 {
		t.Fatalf("second elicitation in the same cycle must be latched, elicitor called %d times", calls)
	}
	sel := cycleSkillReloadSelection(s)
	if sel.State != "valid" || !reflect.DeepEqual(sel.Names, []string{"scope:probe"}) {
		t.Fatalf("pending selection = %+v, want the first valid selection preserved", sel)
	}
}

// TestSkillReloadSelection_NudgeListsLoadedSkills pins the structural contract
// of the pressure nudge: loaded skills are listed either way, the compact-tool
// remedy references the reload_skills machine parameter, and the no-tool remedy
// never requests a structured selection the model cannot submit.
func TestSkillReloadSelection_NudgeListsLoadedSkills(t *testing.T) {
	t.Parallel()
	loaded := []string{"scope:probe"}
	withTool := selfCompactNudge(true, loaded)
	if !strings.Contains(withTool, "scope:probe") {
		t.Fatal("compact-tool nudge must list the loaded skill")
	}
	if !strings.Contains(withTool, "reload_skills") {
		t.Fatal("compact-tool nudge must name the reload_skills selection parameter")
	}

	withoutTool := selfCompactNudge(false, loaded)
	if !strings.Contains(withoutTool, "scope:probe") {
		t.Fatal("no-tool nudge must still list the loaded skill for awareness")
	}
	if strings.Contains(withoutTool, "reload_skills") || strings.Contains(withoutTool, "skill-reload-selection") {
		t.Fatal("no-tool nudge must not request a structured selection the model cannot submit")
	}
}

// TestSkillInventorySnapshotDeepCopiesEntries pins that the detached inventory
// handed to non-lifecycle callers owns its entries: mutating a returned
// Ordinary/Preload record must never reach the live lifecycle snapshot.
func TestSkillInventorySnapshotDeepCopiesEntries(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.mu.Lock()
	s.skillLifecycle.Inventory["scope:probe"] = schema.SkillInventoryEntry{
		Ordinary: &schema.OrdinarySkillActivation{Description: "live-ordinary"},
		Preload:  &schema.FrozenSkillPreload{Description: "live-preload"},
	}
	s.mu.Unlock()

	snapshot := s.skillInventorySnapshot()
	mutated := snapshot["scope:probe"]
	mutated.Ordinary.Description = "mutated-ordinary"
	mutated.Preload.Description = "mutated-preload"

	s.mu.Lock()
	live := s.skillLifecycle.Inventory["scope:probe"]
	s.mu.Unlock()
	if live.Ordinary.Description != "live-ordinary" || live.Preload.Description != "live-preload" {
		t.Fatalf("snapshot aliases the live lifecycle inventory: %+v", live)
	}
}
