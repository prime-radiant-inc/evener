package agent

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/agent/schema"
)

// TestSkillCompaction_AcceptanceSurvivesMetadataRoundTrip proves a skill-only
// empty selection accepted by requestSkillCompaction is persisted through the
// REAL StateDir incremental persistence: the operation must be readable from
// disk (LoadSessionMeta) immediately after the call, before any compaction
// runs, with its minted generation, forced origin, pending phase and valid
// empty selection intact.
func TestSkillCompaction_AcceptanceSurvivesMetadataRoundTrip(t *testing.T) {
	t.Parallel()
	s, stateDir := newStateDirSkillSession(t)
	generation, err := s.requestSkillCompaction(context.Background(), "", "",
		schema.SkillReloadSelection{State: "valid", Names: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := schema.LoadSessionMeta(stateDir, s.Meta().ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Skills == nil || loaded.Skills.PendingCompaction == nil {
		t.Fatal("operation not saved")
	}
	pending := loaded.Skills.PendingCompaction
	if pending.Generation != generation || pending.Origin != "forced" || pending.Phase != "pending" || pending.Selection.State != "valid" {
		t.Fatalf("pending=%+v", pending)
	}
}

// TestSkillCompaction_AcceptanceAutomaticSelectionOnlyBeforePublication: an
// automatic (elicited) selection-only acceptance with an explicit empty list
// must be persisted as a pending automatic operation before any publication —
// no fold runs as part of acceptance.
func TestSkillCompaction_AcceptanceAutomaticSelectionOnlyBeforePublication(t *testing.T) {
	t.Parallel()
	s, stateDir := newStateDirSkillSession(t)
	_, capturedNoteGen := s.pinnedNoteSnapshot()
	accepted, err := s.acceptAutomaticSkillCompaction(context.Background(), capturedNoteGen, "",
		schema.SkillReloadSelection{State: "valid", Names: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	if !accepted {
		t.Fatal("selection-only automatic acceptance must be accepted")
	}
	loaded, err := schema.LoadSessionMeta(stateDir, s.Meta().ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Skills == nil || loaded.Skills.PendingCompaction == nil {
		t.Fatal("automatic acceptance not saved")
	}
	pending := loaded.Skills.PendingCompaction
	if pending.Origin != "automatic" || pending.Phase != "pending" {
		t.Fatalf("pending=%+v, want an unpublished automatic operation", pending)
	}
	if pending.Selection.State != "valid" || len(pending.Selection.Names) != 0 {
		t.Fatalf("pending selection = %+v, want a valid empty list", pending.Selection)
	}
	_, liveNoteGen := s.pinnedNoteSnapshot()
	if pending.NoteGeneration != liveNoteGen {
		t.Fatalf("operation note generation = %d, want the live pinned note generation %d", pending.NoteGeneration, liveNoteGen)
	}
	if len(currentHistory(t, s)) != 0 {
		t.Fatal("acceptance must not run a compaction")
	}
}

// TestSkillCompaction_AcceptanceSecondRequestRejected: a second request while
// a forced operation is pending is rejected without minting a generation, and
// the first request's note, selection and operation stand unchanged.
func TestSkillCompaction_AcceptanceSecondRequestRejected(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	first, err := s.requestSkillCompaction(context.Background(), "first", "",
		schema.SkillReloadSelection{State: "valid", Names: []string{"scope:probe"}})
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.requestSkillCompaction(context.Background(), "second", "",
		schema.SkillReloadSelection{State: "valid", Names: []string{}})
	if err == nil {
		t.Fatal("a second request while an operation is pending must be rejected")
	}
	if second != 0 {
		t.Fatalf("rejected request must not mint a generation, got %d", second)
	}
	if got := s.pinnedNote(); got != "first" {
		t.Fatalf("rejected request mutated the note: %q", got)
	}
	sel := cycleSkillReloadSelection(s)
	if sel.State != "valid" || !reflect.DeepEqual(sel.Names, []string{"scope:probe"}) {
		t.Fatalf("rejected request mutated the selection: %+v", sel)
	}
	op := s.pendingSkillCompactionSnapshot()
	if op == nil || op.Generation != first || op.Origin != "forced" {
		t.Fatalf("pending operation = %+v, want the first forced operation unchanged", op)
	}
	if _, ok := s.takeForceRequest(); !ok {
		t.Fatal("the accepted first request's round trigger must stand")
	}
}

// TestSkillCompaction_AcceptanceForcedRequestSupersedesAutomaticOperation:
// replacing the note with an explicit request retires the pending automatic
// acceptance (superseded_note) — its selection is discarded, never leaked into
// the new cycle — and installs the forced operation.
func TestSkillCompaction_AcceptanceForcedRequestSupersedesAutomaticOperation(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	_, capturedNoteGen := s.pinnedNoteSnapshot()
	accepted, err := s.acceptAutomaticSkillCompaction(context.Background(), capturedNoteGen, "automatic-note",
		schema.SkillReloadSelection{State: "valid", Names: []string{"scope:probe"}})
	if err != nil || !accepted {
		t.Fatalf("automatic acceptance: accepted=%v err=%v", accepted, err)
	}
	gen, err := s.requestSkillCompaction(context.Background(), "replacing-note", "opaque-instructions",
		schema.SkillReloadSelection{State: "absent"})
	if err != nil {
		t.Fatalf("a forced request must supersede a pending automatic operation: %v", err)
	}
	op := s.pendingSkillCompactionSnapshot()
	if op == nil || op.Generation != gen || op.Origin != "forced" || op.Instructions != "opaque-instructions" {
		t.Fatalf("pending operation = %+v, want the superseding forced operation", op)
	}
	if got := s.pinnedNote(); got != "replacing-note" {
		t.Fatalf("replacing note = %q", got)
	}
	if sel := cycleSkillReloadSelection(s); sel.State != "absent" {
		t.Fatalf("the superseded automatic operation's selection must be discarded, got %+v", sel)
	}
}

// TestSkillCompaction_StaleCapturedGenerationRejected: an automatic
// acceptance carrying a note generation captured before the note changed is
// rejected, storing nothing.
func TestSkillCompaction_StaleCapturedGenerationRejected(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	_, capturedNoteGen := s.pinnedNoteSnapshot()
	s.setPinnedNote("changed mid-elicitation")
	accepted, err := s.acceptAutomaticSkillCompaction(context.Background(), capturedNoteGen, "elicited",
		schema.SkillReloadSelection{State: "valid", Names: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	if accepted {
		t.Fatal("a stale captured note generation must be rejected")
	}
	if got := s.pinnedNote(); got != "changed mid-elicitation" {
		t.Fatalf("rejected acceptance mutated the note: %q", got)
	}
	if s.pendingSkillCompactionSnapshot() != nil {
		t.Fatal("rejected acceptance must not create an operation")
	}
	if sel := cycleSkillReloadSelection(s); sel.State != "absent" {
		t.Fatalf("rejected acceptance must not store a selection: %+v", sel)
	}
}

// TestSkillCompaction_StaleAcceptanceRejectedWhileOperationPending: the
// acceptance guard's second arm — an automatic response is superseded when an
// operation (here a forced one) already owns the cycle.
func TestSkillCompaction_StaleAcceptanceRejectedWhileOperationPending(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	if _, err := s.requestSkillCompaction(context.Background(), "forced-note", "",
		schema.SkillReloadSelection{State: "absent"}); err != nil {
		t.Fatal(err)
	}
	_, capturedNoteGen := s.pinnedNoteSnapshot()
	accepted, err := s.acceptAutomaticSkillCompaction(context.Background(), capturedNoteGen, "automatic",
		schema.SkillReloadSelection{State: "valid", Names: []string{}})
	if err != nil {
		t.Fatal(err)
	}
	if accepted {
		t.Fatal("an acceptance while an operation is already pending must be rejected")
	}
	op := s.pendingSkillCompactionSnapshot()
	if op == nil || op.Origin != "forced" || op.NoteGeneration != capturedNoteGen {
		t.Fatalf("pending operation = %+v, want the original forced operation untouched", op)
	}
}

// TestSkillCompaction_ClearNoteCancelsAutomaticOperation: an explicit clear
// (empty note, no instructions, absent selection) cancels the associated
// pending automatic operation — and its selection — durably, without
// requesting a compaction or minting an operation generation.
func TestSkillCompaction_ClearNoteCancelsAutomaticOperation(t *testing.T) {
	t.Parallel()
	s, stateDir := newStateDirSkillSession(t)
	id := s.Meta().ID
	_, capturedNoteGen := s.pinnedNoteSnapshot()
	accepted, err := s.acceptAutomaticSkillCompaction(context.Background(), capturedNoteGen, "automatic-note",
		schema.SkillReloadSelection{State: "valid", Names: []string{"scope:probe"}})
	if err != nil || !accepted {
		t.Fatalf("automatic acceptance: accepted=%v err=%v", accepted, err)
	}
	loaded, err := schema.LoadSessionMeta(stateDir, id)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Skills == nil || loaded.Skills.PendingCompaction == nil {
		t.Fatal("test setup: automatic operation not saved")
	}

	generation, err := s.requestSkillCompaction(context.Background(), "", "",
		schema.SkillReloadSelection{State: "absent"})
	if err != nil {
		t.Fatal(err)
	}
	if generation != 0 {
		t.Fatalf("clear must not mint an operation generation, got %d", generation)
	}
	if got := s.pinnedNote(); got != "" {
		t.Fatalf("clear must empty the note, got %q", got)
	}
	if s.pendingSkillCompactionSnapshot() != nil {
		t.Fatal("clear must cancel the associated automatic operation")
	}
	if sel := cycleSkillReloadSelection(s); sel.State != "absent" {
		t.Fatalf("the cancelled operation's selection must be discarded, got %+v", sel)
	}
	if _, ok := s.takeForceRequest(); ok {
		t.Fatal("clear must not request a compaction")
	}
	loaded, err = schema.LoadSessionMeta(stateDir, id)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Skills == nil || loaded.Skills.PendingCompaction != nil {
		t.Fatal("the cancellation must be persisted: operation still on disk")
	}
	if loaded.PinnedNote != "" {
		t.Fatalf("the cleared note must be persisted empty, got %q", loaded.PinnedNote)
	}
}

// TestSkillCompaction_ClearNoteLeavesForcedOperation: a clear cancels only its
// associated automatic operation — a pending forced operation (and its
// round-tail trigger) survives the note clear.
func TestSkillCompaction_ClearNoteLeavesForcedOperation(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	gen, err := s.requestSkillCompaction(context.Background(), "keep", "opaque-instructions",
		schema.SkillReloadSelection{State: "absent"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.requestSkillCompaction(context.Background(), "", "",
		schema.SkillReloadSelection{State: "absent"}); err != nil {
		t.Fatal(err)
	}
	if got := s.pinnedNote(); got != "" {
		t.Fatalf("note must be cleared, got %q", got)
	}
	op := s.pendingSkillCompactionSnapshot()
	if op == nil || op.Generation != gen || op.Origin != "forced" || op.Instructions != "opaque-instructions" {
		t.Fatalf("clear must not cancel a forced operation, got %+v", op)
	}
	if _, ok := s.takeForceRequest(); !ok {
		t.Fatal("the forced operation's round trigger must survive the note clear")
	}
}

// TestSkillCompaction_ClearNotePersistsWithoutPendingOperation: a clear-only
// request that cancels NO operation (the note's operation already retired,
// e.g. delivered but not yet fold-consumed) mutates the durable pinned note —
// it must be persisted, or the stale note reappears after a restart.
func TestSkillCompaction_ClearNotePersistsWithoutPendingOperation(t *testing.T) {
	t.Parallel()
	s, stateDir := newStateDirSkillSession(t)
	gen, err := s.requestSkillCompaction(context.Background(), "keep", "opaque-instructions",
		schema.SkillReloadSelection{State: "absent"})
	if err != nil {
		t.Fatal(err)
	}
	// Retire the pending operation while the note stays pinned (a delivered
	// operation leaves the note pinned until a fold consumes it).
	if err := s.cancelSkillCompaction(context.Background(), gen, "test"); err != nil {
		t.Fatal(err)
	}
	if got := s.pinnedNote(); got != "keep" {
		t.Fatalf("note must still be pinned before the clear, got %q", got)
	}
	if _, err := s.requestSkillCompaction(context.Background(), "", "",
		schema.SkillReloadSelection{State: "absent"}); err != nil {
		t.Fatal(err)
	}
	if got := s.pinnedNote(); got != "" {
		t.Fatalf("note must be cleared, got %q", got)
	}
	loaded, err := schema.LoadSessionMeta(stateDir, s.Meta().ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.PinnedNote != "" {
		t.Fatalf("the cleared note must be persisted empty even when no operation was cancelled, got %q", loaded.PinnedNote)
	}
}

// TestSkillCompaction_CancellationReceiptsAreRetired pins that a terminal
// cancellation receipt does not accumulate. A cancellation authorizes nothing —
// the same save already cleared the operation slot — and identity-less receipts
// never coalesce, so leaving every retirement record in PendingHandoffs grows
// the persisted snapshot (cloned on every autosave) and the per-request scan by
// one per cancel for the session's lifetime. The request scan must retire them.
func TestSkillCompaction_CancellationReceiptsAreRetired(t *testing.T) {
	t.Parallel()
	s, stateDir := newStateDirSkillSession(t)
	for i := range 3 {
		generation, err := s.requestSkillCompaction(context.Background(), "keep", "opaque-instructions",
			schema.SkillReloadSelection{State: "valid", Names: []string{}})
		if err != nil {
			t.Fatalf("requestSkillCompaction %d: %v", i, err)
		}
		if err := s.cancelSkillCompaction(context.Background(), generation, "test"); err != nil {
			t.Fatalf("cancelSkillCompaction %d: %v", i, err)
		}
	}
	if handoffs := pendingHandoffsSnapshot(s); len(handoffs) != 3 {
		t.Fatalf("test setup: pending cancellation receipts = %d, want 3 recorded before the scan", len(handoffs))
	}
	batch, outcomes, _, err := s.prepareCompactedSkillReloads(context.Background())
	if err != nil {
		t.Fatalf("prepareCompactedSkillReloads: %v", err)
	}
	if (batch != nil && len(batch.Items) != 0) || len(outcomes) != 0 {
		t.Fatalf("a cancelled receipt authorized delivery: batch=%+v outcomes=%+v", batch, outcomes)
	}
	if handoffs := pendingHandoffsSnapshot(s); len(handoffs) != 0 {
		t.Fatalf("cancellation receipts after the request scan = %+v, want none: terminal records authorize nothing and must not accumulate", handoffs)
	}
	if loaded := loadSkillsSnapshot(t, stateDir, s.Meta().ID); loaded == nil || len(loaded.PendingHandoffs) != 0 {
		t.Fatalf("persisted cancellation receipts = %+v, want none", loaded)
	}
}

// TestSkillCompaction_SaveFailedRequestIsTypedAndRetryable: a real-filesystem
// save failure must surface a typed outcome (never an unsaved success), retire
// the operation in memory so dispatch cannot treat it as durable, and leave
// the request retryable.
func TestSkillCompaction_SaveFailedRequestIsTypedAndRetryable(t *testing.T) {
	t.Run("forced", func(t *testing.T) {
		s, _ := newStateDirSkillSession(t)
		repair := breakSessionMetaPath(t, s)

		generation, err := s.requestSkillCompaction(context.Background(), "keep", "opaque-instructions",
			schema.SkillReloadSelection{State: "valid", Names: []string{}})
		if err == nil {
			t.Fatal("a failed metadata save must not report success")
		}
		saveErr, ok := errors.AsType[*skillCompactionSaveError](err)
		if !ok {
			t.Fatalf("save failure must carry a typed outcome, got %T: %v", err, err)
		}
		if saveErr.Generation != generation {
			t.Fatalf("typed outcome generation = %d, want %d", saveErr.Generation, generation)
		}
		if saveErr.Reason != skillstate.CancelSaveFailed {
			t.Fatalf("typed outcome reason = %q, want %q", saveErr.Reason, skillstate.CancelSaveFailed)
		}
		if s.pendingSkillCompactionSnapshot() != nil {
			t.Fatal("an unsaved operation must not stay pending in memory")
		}
		if _, ok := s.takeForceRequest(); ok {
			t.Fatal("an unsaved operation must not arm the round-tail dispatch")
		}

		repair()
		if _, err := s.requestSkillCompaction(context.Background(), "keep", "opaque-instructions",
			schema.SkillReloadSelection{State: "valid", Names: []string{}}); err != nil {
			t.Fatalf("retry after the failure must succeed: %v", err)
		}
		if s.pendingSkillCompactionSnapshot() == nil {
			t.Fatal("the retried request must leave a pending operation")
		}
	})
	t.Run("automatic", func(t *testing.T) {
		s, _ := newStateDirSkillSession(t)
		repair := breakSessionMetaPath(t, s)
		_, capturedNoteGen := s.pinnedNoteSnapshot()

		accepted, err := s.acceptAutomaticSkillCompaction(context.Background(), capturedNoteGen, "auto-note",
			schema.SkillReloadSelection{State: "valid", Names: []string{}})
		if err == nil || accepted {
			t.Fatalf("a failed metadata save must not report an accepted elicitation: accepted=%v err=%v", accepted, err)
		}
		if _, ok := errors.AsType[*skillCompactionSaveError](err); !ok {
			t.Fatalf("save failure must carry a typed outcome, got %T: %v", err, err)
		}
		if s.pendingSkillCompactionSnapshot() != nil {
			t.Fatal("an unsaved automatic operation must not stay pending in memory")
		}
		// The elicited note itself survives in memory — the same best-effort
		// pinning a successful elicitation always had before persistence
		// existed; only the durable operation record is retired.
		if got := s.pinnedNote(); got != "auto-note" {
			t.Fatalf("elicited note must survive as the best-effort pin, got %q", got)
		}

		repair()
		_, capturedNoteGen = s.pinnedNoteSnapshot()
		if accepted, err := s.acceptAutomaticSkillCompaction(context.Background(), capturedNoteGen, "auto-note",
			schema.SkillReloadSelection{State: "valid", Names: []string{}}); err != nil || !accepted {
			t.Fatalf("retry after the failure must accept: accepted=%v err=%v", accepted, err)
		}
	})
}

func newReloadSelectionSession(t *testing.T) *Session {
	t.Helper()
	s := newTestSession(t)
	s.skills.Lifecycle().Inventory["scope:probe"] = schema.SkillInventoryEntry{Ordinary: &schema.OrdinarySkillActivation{Description: "opaque-probe"}}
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
	withTool := contextmgr.SelfCompactNudge(true, loaded)
	if !strings.Contains(withTool, "scope:probe") {
		t.Fatal("compact-tool nudge must list the loaded skill")
	}
	if !strings.Contains(withTool, "reload_skills") {
		t.Fatal("compact-tool nudge must name the reload_skills selection parameter")
	}

	withoutTool := contextmgr.SelfCompactNudge(false, loaded)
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
	s.skills.Lifecycle().Inventory["scope:probe"] = schema.SkillInventoryEntry{
		Ordinary: &schema.OrdinarySkillActivation{Description: "live-ordinary"},
		Preload:  &schema.FrozenSkillPreload{Description: "live-preload"},
	}
	s.mu.Unlock()

	snapshot := s.skillInventorySnapshot()
	mutated := snapshot["scope:probe"]
	mutated.Ordinary.Description = "mutated-ordinary"
	mutated.Preload.Description = "mutated-preload"

	s.mu.Lock()
	live := s.skills.Lifecycle().Inventory["scope:probe"]
	s.mu.Unlock()
	if live.Ordinary.Description != "live-ordinary" || live.Preload.Description != "live-preload" {
		t.Fatalf("snapshot aliases the live lifecycle inventory: %+v", live)
	}
}
