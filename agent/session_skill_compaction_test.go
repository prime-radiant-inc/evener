package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/plugins"
	"primeradiant.com/evener/llm"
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

// publicationWarningsContaining counts captured warnings whose message contains
// substr. The substrings asserted in this file are machine tokens (reason
// codes), never natural-language prose.
func publicationWarningsContaining(evs *[]events.SessionEvent, mu *sync.Mutex, substr string) int {
	mu.Lock()
	defer mu.Unlock()
	n := 0
	for _, ev := range *evs {
		if d, ok := ev.Data.(events.WarningData); ok && strings.Contains(d.Message, substr) {
			n++
		}
	}
	return n
}

// disableSessionNaming uses the established nameSessionFromTextFunc test seam
// to silence the session-namer's cheap-model calls, so provider counts in
// these tests measure the summarizer (the fold's own LLM boundary) only.
func disableSessionNaming(s *Session) {
	s.nameSessionFromTextFunc = func(context.Context, string, string) error { return nil }
}

// summaryFoldResponder returns a scripted summarizer that ends its fold with summary.
func summaryFoldResponder(summary string) func(llm.Request) llm.Response {
	return func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\n" + summary + "\n[END SUMMARY]")}
	}
}

// requestProbeForcedCompaction requests a forced compaction with the probe
// reload selection and returns its generation.
func requestProbeForcedCompaction(t *testing.T, s *Session, note, instructions string) uint64 {
	t.Helper()
	forced, err := s.requestSkillCompaction(context.Background(), note, instructions,
		schema.SkillReloadSelection{State: "valid", Names: []string{"scope:probe"}})
	if err != nil {
		t.Fatalf("requestSkillCompaction: %v", err)
	}
	return forced
}

// historyContainsSubstring reports whether any turn's text contains substr.
// The summarize layer wraps the model's reply in its own [CONTEXT SUMMARY]
// envelope, so fold results are matched by content substring, never exact
// full-text equality.
func historyContainsSubstring(history []schema.Turn, substr string) bool {
	for _, turn := range history {
		if strings.Contains(turn.Message.Text(), substr) {
			return true
		}
	}
	return false
}

// loadSkillsSnapshot loads the persisted lifecycle snapshot from the real
// StateDir, the same way a restart reads it.
func loadSkillsSnapshot(t *testing.T, stateDir, id string) *schema.SkillLifecycleSnapshot {
	t.Helper()
	loaded, err := schema.LoadSessionMeta(stateDir, id)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	return loaded.Skills
}

// pendingHandoffsSnapshot returns a detached copy of the session's live
// pending handoff receipts.
func pendingHandoffsSnapshot(s *Session) []schema.SkillCompactionReceipt {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.skills.Lifecycle().Clone().PendingHandoffs
}

// cycleSkillReloadSelection reports the current compaction cycle's reload
// selection from the operation that owns it — the single authority — or the
// absent selection when no operation is pending. Test-only: the snapshot keeps
// no second copy of a cycle's selection, so nothing else can disagree with the
// operation about what the cycle selected.
func cycleSkillReloadSelection(s *Session) schema.SkillReloadSelection {
	s.mu.Lock()
	defer s.mu.Unlock()
	if op := s.skills.Lifecycle().PendingCompaction; op != nil {
		sel := op.Selection
		sel.Names = slices.Clone(sel.Names)
		return sel
	}
	return schema.SkillReloadSelection{State: "absent"}
}

// publicationReceiptsFromTranscript reads the durable transcript and returns
// every typed compaction handoff receipt attached to a turn — the record a
// restart reconciles from, including pre-marker entries.
func publicationReceiptsFromTranscript(t *testing.T, stateDir, id string) []schema.SkillCompactionReceipt {
	t.Helper()
	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(stateDir, id), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	var receipts []schema.SkillCompactionReceipt
	for _, entry := range data.Entries {
		if state := entry.Turn.SkillState; state != nil && state.Compaction != nil {
			receipt := *state.Compaction
			receipt.Operation.Selection.Names = slices.Clone(receipt.Operation.Selection.Names)
			receipts = append(receipts, receipt)
		}
	}
	return receipts
}

// restoreForPublication resumes the session persisted under stateDir through
// the real restore path with the named scripted cheap-model provider, so the
// restored session can drive real folds too.
func restoreForPublication(t *testing.T, stateDir, id, provider string, responder func(llm.Request) llm.Response) *Session {
	t.Helper()
	meta, err := schema.LoadSessionMeta(stateDir, id)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	c.Register(&agenttest.ScriptedAdapter{Provider: provider, Responder: responder})
	restored, err := RestoreSessionFromMeta(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, stateDir)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	t.Cleanup(func() { restored.Close() })
	return restored
}

// restoreForPublicationWithoutFold resumes the persisted session expecting no
// fold; any provider call during recovery fails the test with failureMessage.
func restoreForPublicationWithoutFold(t *testing.T, stateDir, id, provider, failureMessage string) *Session {
	t.Helper()
	return restoreForPublication(t, stateDir, id, provider, func(llm.Request) llm.Response {
		t.Error(failureMessage)
		return llm.Response{}
	})
}

// TestSkillCompaction_CheckpointOnly pins that a checkpoint-only actual
// compaction counts as a real claim: an automatic operation accepted by this
// round's elicitation is claimed by the round's own fold even when only the
// deterministic checkpoint layer runs (no LLM summarization), the claim
// consumes the operation and its reload selection durably, and the cycle
// reopens — a second forced request is accepted with a fresh generation and
// elicitation is no longer latched.
func TestSkillCompaction_CheckpointOnly(t *testing.T) {
	t.Parallel()
	var summarizeCalls atomic.Int32
	s, stateDir := newSkillPublicationSession(t, "ckpt-only-cheap", func(llm.Request) llm.Response {
		summarizeCalls.Add(1)
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
	})
	id := s.Meta().ID
	s.skills.Lifecycle().Inventory["scope:probe"] = schema.SkillInventoryEntry{Ordinary: &schema.OrdinarySkillActivation{Description: "opaque-probe"}}
	s.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) {
		return "keep the token OPAQUE-77\n<skill-reload-selection>{\"reload_skills\":[\"scope:probe\"]}</skill-reload-selection>", nil
	}
	forcePressureAbove(t, s, 0.92) // > CheckpointThreshold(0.90), < SummarizeThreshold(0.95): Layer 1 only

	var rt events.RoundTimings
	if _, err := s.prepareModelRequestWithError(context.Background(), 0, &rt); err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}

	if n := summarizeCalls.Load(); n != 0 {
		t.Fatalf("checkpoint-only fold must not call the summarizer, got %d call(s)", n)
	}
	// The elicited automatic operation must be claimed and consumed by the
	// winning checkpoint-only publication — not left pending.
	if op := s.pendingSkillCompactionSnapshot(); op != nil {
		t.Fatalf("checkpoint-only actual compaction must claim and consume the elicited operation; still holding %+v", op)
	}
	if skills := loadSkillsSnapshot(t, stateDir, id); skills != nil && skills.PendingCompaction != nil {
		t.Fatalf("claimed operation must not stay in the persisted slot, disk says %+v", skills.PendingCompaction)
	}
	// The reload selection belonged to this cycle and was consumed by the
	// publication that claimed it.
	if sel := cycleSkillReloadSelection(s); sel.State != "absent" {
		t.Fatalf("a published compaction consumes its cycle's reload selection, still holding %+v", sel)
	}
	// The winning publication recorded exactly one typed handoff receipt —
	// coalesced by publication identity — and this request's reload preparation
	// then CONSUMED it. This selection names only a legacy activation carrying no
	// recorded identity, which is now reported as a typed invalid_metadata
	// failure instead of being skipped silently: a silent skip left the receipt
	// pending forever and re-processed it on every later request, re-announcing
	// its reloadable names and collecting another obligation each time. The
	// transcript's publication receipt is what ties that report to this cycle.
	if handoffs := pendingHandoffsSnapshot(s); len(handoffs) != 0 {
		t.Fatalf("a reported selection must consume its handoff, still holding %+v", handoffs)
	}
	receipts := publicationReceiptsFromTranscript(t, stateDir, id)
	if len(receipts) != 1 || receipts[0].Phase != "published" ||
		receipts[0].Operation.Generation == 0 || receipts[0].Operation.PublicationID == "" {
		t.Fatalf("transcript receipts = %+v, want the checkpoint marker carrying the claim's published receipt", receipts)
	}
	publicationID := receipts[0].Operation.PublicationID
	reported := false
	for _, state := range skillTurnStates(s) {
		for _, outcome := range state.Outcomes {
			if outcome.ErrorCode == "invalid_metadata" && strings.HasPrefix(outcome.InvocationID, publicationID+":") {
				reported = true
			}
		}
	}
	if !reported {
		t.Fatalf("the legacy reload selection was not reported against publication %q", publicationID)
	}
	if skills := loadSkillsSnapshot(t, stateDir, id); skills == nil || skills.PendingCompaction != nil ||
		len(skills.PendingHandoffs) != 0 {
		t.Fatalf("persisted lifecycle after delivery = %+v", skills)
	}
	// The cycle reopens: a fresh forced request mints a NEW generation.
	second, err := s.requestSkillCompaction(context.Background(), "second-cycle", "",
		schema.SkillReloadSelection{State: "absent"})
	if err != nil {
		t.Fatalf("the cycle must reopen after a delivered claim, second request rejected: %v", err)
	}
	if second == 0 {
		t.Fatal("the reopened cycle's request must mint a fresh generation")
	}
	if _, ok := s.takeForceRequest(); !ok {
		t.Fatal("the reopened cycle's second request must arm its own round trigger")
	}
}

// TestSkillCompaction_DeferredAutomatic pins the deferral semantics of an
// automatic operation: an unchanged publication leaves it pending for a later
// fold, the next ACTUAL compaction claims it, and an intent superseded while
// its fold is parked in flight is never resurrected by that fold's publication.
func TestSkillCompaction_DeferredAutomatic(t *testing.T) {
	t.Run("deferred operation claimed by the next actual fold", func(t *testing.T) {
		t.Parallel()
		s, stateDir := newSkillPublicationSession(t, "defer-auto-cheap", func(llm.Request) llm.Response {
			return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
		})
		id := s.Meta().ID
		_, capturedNoteGen := s.pinnedNoteSnapshot()
		accepted, err := s.acceptAutomaticSkillCompaction(context.Background(), capturedNoteGen, "deferred-note",
			schema.SkillReloadSelection{State: "valid", Names: []string{"scope:probe"}})
		if err != nil || !accepted {
			t.Fatalf("automatic acceptance: accepted=%v err=%v", accepted, err)
		}
		first := s.pendingSkillCompactionSnapshot()
		if first == nil {
			t.Fatal("test setup: automatic operation not accepted")
		}

		// A low-pressure model request publishes the history unchanged: no
		// compaction layer runs, so the deferred intent must survive it.
		var rt events.RoundTimings
		if _, err := s.prepareModelRequestWithError(context.Background(), 0, &rt); err != nil {
			t.Fatalf("prepareModelRequestWithError (unchanged): %v", err)
		}
		for _, turn := range currentHistory(t, s) {
			if turn.Kind == schema.TurnCheckpoint || turn.Kind == schema.TurnSummary {
				t.Fatal("test setup: the low-pressure round must not compact")
			}
		}
		if op := s.pendingSkillCompactionSnapshot(); op == nil || op.Generation != first.Generation || op.Phase != "pending" {
			t.Fatalf("an unchanged publication must leave the deferred intent pending, got %+v", op)
		}
		if got := s.pinnedNote(); got != "deferred-note" {
			t.Fatalf("an unchanged publication must not consume the pinned note, got %q", got)
		}

		// The next actual (checkpoint-only) compaction claims the deferred
		// operation and consumes it.
		forcePressureAbove(t, s, 0.92)
		if _, err := s.prepareModelRequestWithError(context.Background(), 0, &rt); err != nil {
			t.Fatalf("prepareModelRequestWithError (actual): %v", err)
		}
		if op := s.pendingSkillCompactionSnapshot(); op != nil {
			t.Fatalf("the deferred operation must be claimed and consumed by the next actual compaction, still holding %+v", op)
		}
		if skills := loadSkillsSnapshot(t, stateDir, id); skills != nil && skills.PendingCompaction != nil {
			t.Fatalf("the claimed deferred operation must not stay in the persisted slot, disk says %+v", skills.PendingCompaction)
		}
		if sel := cycleSkillReloadSelection(s); sel.State != "absent" {
			t.Fatalf("the claiming publication must consume the deferred cycle's selection, still holding %+v", sel)
		}
		if n := countSteering(currentHistory(t, s), "deferred-note"); n != 1 {
			t.Fatalf("deferred note handed off %d time(s), want exactly 1", n)
		}
		if got := s.pinnedNote(); got != "" {
			t.Fatalf("the claiming fold hands the note forward and consumes it, got %q", got)
		}
		// The cycle reopens for a fresh acceptance with a fresh generation.
		_, capturedNoteGen = s.pinnedNoteSnapshot()
		accepted, err = s.acceptAutomaticSkillCompaction(context.Background(), capturedNoteGen, "next-cycle-note",
			schema.SkillReloadSelection{State: "valid", Names: []string{}})
		if err != nil || !accepted {
			t.Fatalf("the cycle must reopen after the delivered claim: accepted=%v err=%v", accepted, err)
		}
		if op := s.pendingSkillCompactionSnapshot(); op == nil || op.Generation <= first.Generation {
			t.Fatalf("reopened acceptance must mint a fresh generation, got %+v after %d", op, first.Generation)
		}
	})

	t.Run("superseded mid-flight intent is not resurrected", func(t *testing.T) {
		t.Parallel()
		// The actual fold is driven by Compact (whose ForceCompact runs the
		// summarize layer unconditionally), parked inside the provider call, and
		// released only after the pending intent was cleared mid-flight.
		entered, release := make(chan struct{}), make(chan struct{})
		var summarizeCalls atomic.Int32
		s, stateDir := newSkillPublicationSession(t, "anthropic", func(llm.Request) llm.Response {
			if summarizeCalls.Add(1) == 1 {
				close(entered)
				<-release
			}
			return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nSUMMARY_f1e9\n[END SUMMARY]")}
		})
		id := s.Meta().ID
		// Plant the pending automatic operation this fold runs against.
		_, capturedNoteGen := s.pinnedNoteSnapshot()
		accepted, err := s.acceptAutomaticSkillCompaction(context.Background(), capturedNoteGen, "parked-note",
			schema.SkillReloadSelection{State: "valid", Names: []string{"scope:probe"}})
		if err != nil || !accepted {
			t.Fatalf("automatic acceptance: accepted=%v err=%v", accepted, err)
		}
		pending := s.pendingSkillCompactionSnapshot()
		if pending == nil || pending.Origin != "automatic" {
			t.Fatalf("test setup: no pending automatic operation, got %+v", pending)
		}

		compactErr := make(chan error, 1)
		go func() {
			compactErr <- s.Compact(context.Background())
		}()
		<-entered // the actual fold is parked mid-summarize

		// Clearing the note retires the pending automatic operation
		// (superseded_note) while the fold is still in flight.
		clearGen, err := s.requestSkillCompaction(context.Background(), "", "",
			schema.SkillReloadSelection{State: "absent"})
		if err != nil {
			t.Fatalf("clear during parked fold: %v", err)
		}
		if clearGen != 0 {
			t.Fatalf("clear must not mint an operation generation, got %d", clearGen)
		}
		if op := s.pendingSkillCompactionSnapshot(); op != nil {
			t.Fatalf("clear must retire the parked fold's automatic operation, still holding %+v", op)
		}
		if skills := loadSkillsSnapshot(t, stateDir, id); skills == nil || skills.PendingCompaction != nil {
			t.Fatal("the mid-flight supersession must be durably retired before the fold publishes")
		}

		close(release)
		if err := <-compactErr; err != nil {
			t.Fatalf("Compact (parked): %v", err)
		}
		if n := summarizeCalls.Load(); n != 1 {
			t.Fatalf("provider called %d time(s), want exactly 1", n)
		}
		// The parked fold's publication is real (the history folded), but it
		// must NOT resurrect the superseded intent.
		if op := s.pendingSkillCompactionSnapshot(); op != nil {
			t.Fatalf("a publication must not resurrect a mid-flight superseded operation, got %+v", op)
		}
		if skills := loadSkillsSnapshot(t, stateDir, id); skills != nil && skills.PendingCompaction != nil {
			t.Fatalf("the superseded operation must stay retired on disk, got %+v", skills.PendingCompaction)
		}
		if n := countSteering(currentHistory(t, s), "parked-note"); n != 1 {
			t.Fatalf("the captured note's handoff steering must survive the publication, found %d", n)
		}
		if got := s.pinnedNote(); got != "" {
			t.Fatalf("the cleared note must stay cleared after the parked fold published, got %q", got)
		}
		// The supersession and the winner's reminder are both recorded as
		// typed receipts: the cancelled operation's retirement (with its own
		// generation and reason) and the publication's no-operation handoff —
		// neither overwrites the other.
		handoffs := pendingHandoffsSnapshot(s)
		var cancelled, reminder int
		for _, h := range handoffs {
			switch {
			case h.Phase == skillstate.ReceiptCancelled && h.Operation.Generation == pending.Generation && h.Reason == skillstate.CancelSupersededNote:
				cancelled++
			case h.Phase == "published" && h.Operation.Generation == 0 && h.Reason == "no_captured_operation":
				reminder++
			}
		}
		if cancelled != 1 || reminder != 1 {
			t.Fatalf("handoffs = %+v, want one superseded_note cancellation for generation %d and one no-operation reminder (cancelled=%d reminder=%d)", handoffs, pending.Generation, cancelled, reminder)
		}
		// The cycle reopens: a fresh acceptance mints a generation beyond the
		// superseded one.
		_, capturedNoteGen = s.pinnedNoteSnapshot()
		reaccepted, err := s.acceptAutomaticSkillCompaction(context.Background(), capturedNoteGen, "after-park",
			schema.SkillReloadSelection{State: "valid", Names: []string{}})
		if err != nil || !reaccepted {
			t.Fatalf("the cycle must reopen after the superseded publication: accepted=%v err=%v", reaccepted, err)
		}
		if op := s.pendingSkillCompactionSnapshot(); op == nil || op.Generation <= pending.Generation {
			t.Fatalf("reopened acceptance must mint a fresh generation beyond %d, got %+v", pending.Generation, op)
		}
	})
}

// TestSkillCompaction_UnchangedPublication pins the no-op rule: a model
// request that publishes the history unchanged (no compaction layer ran — a
// pressure drop or short history) claims nothing, consumes nothing, cancels
// nothing, and writes no new intent state.
func TestSkillCompaction_UnchangedPublication(t *testing.T) {
	t.Parallel()
	var summarizeCalls atomic.Int32
	s, stateDir := newSkillPublicationSession(t, "unchanged-cheap", func(llm.Request) llm.Response {
		summarizeCalls.Add(1)
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
	})
	id := s.Meta().ID
	_, capturedNoteGen := s.pinnedNoteSnapshot()
	accepted, err := s.acceptAutomaticSkillCompaction(context.Background(), capturedNoteGen, "unchanged-note",
		schema.SkillReloadSelection{State: "valid", Names: []string{"scope:probe"}})
	if err != nil || !accepted {
		t.Fatalf("automatic acceptance: accepted=%v err=%v", accepted, err)
	}
	before := s.pendingSkillCompactionSnapshot()
	if before == nil {
		t.Fatal("test setup: no pending operation")
	}

	var rt events.RoundTimings
	if _, err := s.prepareModelRequestWithError(context.Background(), 0, &rt); err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}

	if n := summarizeCalls.Load(); n != 0 {
		t.Fatalf("an unchanged publication must not call the provider, got %d call(s)", n)
	}
	op := s.pendingSkillCompactionSnapshot()
	if op == nil || op.Generation != before.Generation || op.Phase != "pending" {
		t.Fatalf("an unchanged publication must leave the intent untouched, got %+v (was %+v)", op, before)
	}
	if got := s.pinnedNote(); got != "unchanged-note" {
		t.Fatalf("an unchanged publication must not consume the note, got %q", got)
	}
	if sel := cycleSkillReloadSelection(s); sel.State != "valid" || len(sel.Names) != 1 || sel.Names[0] != "scope:probe" {
		t.Fatalf("an unchanged publication must retain the pending selection, got %+v", sel)
	}
	skills := loadSkillsSnapshot(t, stateDir, id)
	if skills == nil || skills.PendingCompaction == nil || skills.PendingCompaction.Phase != "pending" {
		t.Fatalf("an unchanged publication must not rewrite the persisted intent, disk says %+v", skills)
	}
	if len(skills.PendingHandoffs) != 0 {
		t.Fatalf("an unchanged publication persists no handoff, got %+v", skills.PendingHandoffs)
	}
	if handoffs := pendingHandoffsSnapshot(s); len(handoffs) != 0 {
		t.Fatalf("an unchanged publication records no handoff, got %+v", handoffs)
	}
	if _, ok := s.takeForceRequest(); ok {
		t.Fatal("an unchanged publication must not arm any compaction trigger")
	}
}

// TestSkillCompaction_LosingAttempt pins that a fold attempt losing the
// publication race claims nothing, and the retry's winning publication claims
// the forced operation exactly once: the losing attempt leaves the operation
// pending, the winning retry consumes it, and no cancellation fires.
func TestSkillCompaction_LosingAttempt(t *testing.T) {
	t.Parallel()
	competingResult := func(n int32) []schema.Turn {
		turns := []schema.Turn{schema.NewTurn(schema.TurnSummary, llm.User(fmt.Sprintf("[CONTEXT SUMMARY]\ncompeting %d\n[END SUMMARY]", n)))}
		for i := range 7 {
			turns = append(turns, schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("competing filler %d-%d", n, i))))
		}
		return turns
	}
	var summarizeCalls atomic.Int32
	var s *Session
	var stateDir string
	s, stateDir = newSkillPublicationSession(t, "losing-attempt-cheap", func(llm.Request) llm.Response {
		n := summarizeCalls.Add(1)
		if n == 1 {
			// The first attempt's summarize call races a competing publish in
			// the unlocked fold window, so that attempt must lose.
			s.mu.Lock()
			if _, ok := s.publishFoldedHistory(len(s.history), s.historyRevision, competingResult(n)); !ok {
				t.Error("test setup: the simulated competing publish itself unexpectedly conflicted")
			}
			s.mu.Unlock()
			return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nlosing summary\n[END SUMMARY]")}
		}
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nwinning summary\n[END SUMMARY]")}
	})
	id := s.Meta().ID
	evs, evMu, done := collectEvents(s)

	forced := requestProbeForcedCompaction(t, s, "keep", "opaque-instructions")
	s.applyPendingForceCompact(context.Background())

	if n := summarizeCalls.Load(); n != 2 {
		t.Fatalf("provider called %d time(s), want exactly 2 (one per attempt)", n)
	}
	if !historyContainsSubstring(currentHistory(t, s), "winning summary") {
		t.Fatalf("test setup: the retry attempt must win the publication race (calls=%d)", summarizeCalls.Load())
	}
	// The losing attempt claimed nothing; the winning retry claimed and
	// consumed the forced operation exactly once.
	if op := s.pendingSkillCompactionSnapshot(); op != nil {
		t.Fatalf("the winning retry must claim and consume generation %d, still holding %+v", forced, op)
	}
	if skills := loadSkillsSnapshot(t, stateDir, id); skills != nil && skills.PendingCompaction != nil {
		t.Fatalf("the claimed forced operation must not stay in the persisted slot, disk says %+v", skills.PendingCompaction)
	}
	if sel := cycleSkillReloadSelection(s); sel.State != "absent" {
		t.Fatalf("the winning publication must consume the forced cycle's selection, still holding %+v", sel)
	}
	// The losing attempt recorded nothing; the winning retry recorded
	// exactly one delivered handoff, and every marker receipt attached to
	// its publication's turns (checkpoint and summary alike) names that
	// same publication.
	handoffs := pendingHandoffsSnapshot(s)
	if len(handoffs) != 1 || handoffs[0].Phase != "delivered" ||
		handoffs[0].Operation.Generation != forced || handoffs[0].Operation.PublicationID == "" {
		t.Fatalf("the winning retry records exactly one delivered handoff for generation %d, got %+v", forced, handoffs)
	}
	receipts := publicationReceiptsFromTranscript(t, stateDir, id)
	if len(receipts) == 0 {
		t.Fatalf("transcript receipts = none, want the winning attempt's markers for generation %d", forced)
	}
	for _, r := range receipts {
		if r.Operation.Generation != forced || r.Operation.PublicationID != handoffs[0].Operation.PublicationID {
			t.Fatalf("transcript receipts = %+v, want every marker on the winning publication for generation %d", receipts, forced)
		}
	}
	if _, ok := s.takeForceRequest(); ok {
		t.Fatal("a delivered claim must not leave a round trigger armed")
	}
	second, err := s.requestSkillCompaction(context.Background(), "next", "",
		schema.SkillReloadSelection{State: "absent"})
	if err != nil {
		t.Fatalf("the cycle must reopen after the delivered claim: %v", err)
	}
	if second <= forced {
		t.Fatalf("the reopened cycle must mint a generation beyond %d, got %d", forced, second)
	}

	s.Close()
	<-done
	if n := publicationWarningsContaining(evs, evMu, skillstate.CancelForcedNotPublished); n != 0 {
		t.Fatalf("a winning retry must not cancel the forced operation, got %d forced_not_published notice(s)", n)
	}
}

// TestSkillCompaction_CompetingForced pins the competing-winner rule: an
// unrelated manual fold publishes its own actual compaction without adopting
// the pending forced operation (whose selection it must never touch), and the
// forced operation is then claimed only by its own requesting dispatch.
func TestSkillCompaction_CompetingForced(t *testing.T) {
	t.Parallel()
	var summarizeCalls atomic.Int32
	s, stateDir := newSkillPublicationSession(t, "competing-forced-cheap", func(llm.Request) llm.Response {
		n := summarizeCalls.Add(1)
		return llm.Response{Message: llm.Assistant(fmt.Sprintf("[CONTEXT SUMMARY]\n## Progress\nfold %d summary\n[END SUMMARY]", n))}
	})
	id := s.Meta().ID
	evs, evMu, done := collectEvents(s)

	forced := requestProbeForcedCompaction(t, s, "", "opaque-instructions")

	// An unrelated manual fold publishes a real compaction in the window
	// before the forced operation's own dispatch. It must not adopt the
	// forced intent: the operation stays exactly as it was.
	if err := s.Compact(context.Background()); err != nil {
		t.Fatalf("Compact (unrelated winner): %v", err)
	}
	op := s.pendingSkillCompactionSnapshot()
	if op == nil || op.Generation != forced || op.Origin != "forced" || op.Phase != "pending" {
		t.Fatalf("an unrelated manual fold must not adopt or consume the pending forced operation, got %+v", op)
	}
	if sel := cycleSkillReloadSelection(s); sel.State != "valid" || len(sel.Names) != 1 || sel.Names[0] != "scope:probe" {
		t.Fatalf("an unrelated manual fold must not consume the forced operation's selection, got %+v", sel)
	}
	// The forced operation's round trigger must survive the unrelated winner
	// (read without consuming it — the tail dispatch below needs it).
	s.mu.Lock()
	triggerArmed := s.forceRequested
	s.mu.Unlock()
	if !triggerArmed {
		t.Fatal("the forced operation's own round trigger must survive the unrelated winner")
	}

	// Seed fresh post-winner history past PreserveRecentTurns so the forced
	// operation's own fold is genuine, then dispatch it at the round tail.
	s.mu.Lock()
	for i := range 8 {
		s.history = append(s.history, schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("post-winner turn %d", i))))
	}
	s.mu.Unlock()
	s.applyPendingForceCompact(context.Background())

	if n := summarizeCalls.Load(); n != 2 {
		t.Fatalf("provider called %d time(s), want exactly 2 (one per fold)", n)
	}
	// The forced operation's own requesting dispatch claims and consumes it.
	if op := s.pendingSkillCompactionSnapshot(); op != nil {
		t.Fatalf("the forced operation's own dispatch must claim and consume generation %d, still holding %+v", forced, op)
	}
	if skills := loadSkillsSnapshot(t, stateDir, id); skills != nil && skills.PendingCompaction != nil {
		t.Fatalf("the claimed forced operation must not stay in the persisted slot, disk says %+v", skills.PendingCompaction)
	}
	if sel := cycleSkillReloadSelection(s); sel.State != "absent" {
		t.Fatalf("the forced operation's claiming publication must consume its selection, still holding %+v", sel)
	}
	// The competing winner's handoff and the forced claim coexist as two
	// distinct typed receipts — the reminder did not overwrite the losing
	// forced operation while it was still pending, and the claim did not
	// overwrite the reminder.
	handoffs := pendingHandoffsSnapshot(s)
	if len(handoffs) != 2 {
		t.Fatalf("the unrelated winner's reminder and the forced claim must coexist as two handoffs, got %+v", handoffs)
	}
	if handoffs[0].Operation.Generation != 0 || handoffs[0].Reason != "no_captured_operation" ||
		handoffs[0].Phase != "published" || handoffs[0].Operation.PublicationID == "" {
		t.Fatalf("the unrelated winner's handoff must be the no-operation reminder, got %+v", handoffs[0])
	}
	if handoffs[1].Operation.Generation != forced || handoffs[1].Phase != "delivered" ||
		handoffs[1].Operation.PublicationID == "" || handoffs[1].Operation.PublicationID == handoffs[0].Operation.PublicationID {
		t.Fatalf("the forced claim's delivered handoff = %+v (after reminder %+v)", handoffs[1], handoffs[0])
	}
	second, err := s.requestSkillCompaction(context.Background(), "next", "",
		schema.SkillReloadSelection{State: "absent"})
	if err != nil {
		t.Fatalf("the cycle must reopen after the forced claim: %v", err)
	}
	if second <= forced {
		t.Fatalf("the reopened cycle must mint a generation beyond %d, got %d", forced, second)
	}

	s.Close()
	<-done
	if n := publicationWarningsContaining(evs, evMu, skillstate.CancelForcedNotPublished); n != 0 {
		t.Fatalf("a claimed forced operation must not be cancelled, got %d forced_not_published notice(s)", n)
	}
}

// TestSkillCompaction_ConcurrentSteering pins that a steering turn recorded
// while the claiming fold is parked in flight survives the publication
// (merged into live history, durably re-represented after the marker for
// restart) alongside the fold's own typed receipt — the claim machinery
// disturbs neither the merged-back tail nor the append-tail rewriting.
func TestSkillCompaction_ConcurrentSteering(t *testing.T) {
	t.Parallel()
	entered, release := make(chan struct{}), make(chan struct{})
	var summarizeCalls atomic.Int32
	s, stateDir := newSkillPublicationSession(t, "concurrent-steer-cheap", func(llm.Request) llm.Response {
		if summarizeCalls.Add(1) == 1 {
			close(entered)
			<-release
		}
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nSUMMARY_f1e9\n[END SUMMARY]")}
	})
	id := s.Meta().ID
	forced := requestProbeForcedCompaction(t, s, "steer-note", "opaque-instructions")

	dispatch := make(chan struct{})
	go func() {
		defer close(dispatch)
		s.applyPendingForceCompact(context.Background())
	}()
	<-entered // the forced fold is parked inside the summarize call

	// A steering turn recorded while the fold is in flight (the provider
	// call holds no locks) must survive the fold's publication.
	const steerText = "steering recorded while the forced fold was parked"
	turn := schema.NewTurn(schema.TurnSteering, llm.User(steerText))
	s.recordTurn(turn, turn)

	close(release)
	<-dispatch

	if n := summarizeCalls.Load(); n != 1 {
		t.Fatalf("provider called %d time(s), want exactly 1", n)
	}
	if op := s.pendingSkillCompactionSnapshot(); op != nil {
		t.Fatalf("the parked fold's publication must claim and consume generation %d, still holding %+v", forced, op)
	}
	if n := countSteering(currentHistory(t, s), steerText); n != 1 {
		t.Fatalf("concurrently recorded steering appears %d time(s) in live history, want exactly 1", n)
	}
	handoffs := pendingHandoffsSnapshot(s)
	if len(handoffs) != 1 || handoffs[0].Phase != "delivered" || handoffs[0].Operation.Generation != forced {
		t.Fatalf("handoffs = %+v, want one delivered receipt for generation %d", handoffs, forced)
	}
	receipts := publicationReceiptsFromTranscript(t, stateDir, id)
	if len(receipts) == 0 {
		t.Fatalf("transcript receipts = none, want the publication markers for generation %d", forced)
	}
	for _, r := range receipts {
		if r.Operation.Generation != forced || r.Operation.PublicationID != handoffs[0].Operation.PublicationID {
			t.Fatalf("transcript receipts = %+v, want every marker on the publication for generation %d", receipts, forced)
		}
	}
	// The merged-back steering turn must be durably represented after the
	// marker, so a restart keeps it.
	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(stateDir, id), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	if n := countSteering(ResumeHistory(data.Entries), steerText); n != 1 {
		t.Fatalf("concurrently recorded steering appears %d time(s) in the resumed history, want exactly 1", n)
	}
}

// TestSkillCompaction_FinalSummary pins the coalescing rule: a fold that
// publishes BOTH a checkpoint and a summary phase records ONE handoff for
// that winning publication — the final (summary) phase's receipt — attached
// by publication identity, never per-marker list position, and restart
// reconciliation preserves that final handoff.
func TestSkillCompaction_FinalSummary(t *testing.T) {
	t.Parallel()
	var summarizeCalls atomic.Int32
	s, stateDir := newSkillPublicationSession(t, "final-summary-cheap", func(llm.Request) llm.Response {
		summarizeCalls.Add(1)
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nSUMMARY_f1e9\n[END SUMMARY]")}
	})
	id := s.Meta().ID
	forced := requestProbeForcedCompaction(t, s, "final-note", "opaque-instructions")
	s.applyPendingForceCompact(context.Background())

	if n := summarizeCalls.Load(); n != 1 {
		t.Fatalf("provider called %d time(s), want exactly 1", n)
	}
	if op := s.pendingSkillCompactionSnapshot(); op != nil {
		t.Fatalf("the fold must claim and consume generation %d, still holding %+v", forced, op)
	}
	// Both the checkpoint and the summary phase of this single publication
	// carry the SAME receipt (one publication identity), and the handoff list
	// coalesces them into exactly one final handoff.
	receipts := publicationReceiptsFromTranscript(t, stateDir, id)
	if len(receipts) != 2 {
		t.Fatalf("transcript receipts = %+v, want the checkpoint and summary phases' receipts", receipts)
	}
	if receipts[0].Operation.PublicationID == "" || receipts[0].Operation.PublicationID != receipts[1].Operation.PublicationID ||
		receipts[0].Operation.Generation != forced || receipts[1].Operation.Generation != forced {
		t.Fatalf("both phases must carry the same publication identity for generation %d, got %+v", forced, receipts)
	}
	handoffs := pendingHandoffsSnapshot(s)
	if len(handoffs) != 1 || handoffs[0].Phase != "delivered" || handoffs[0].Operation.Generation != forced ||
		handoffs[0].Operation.PublicationID != receipts[0].Operation.PublicationID {
		t.Fatalf("handoffs = %+v, want the publication's one coalesced delivered handoff for generation %d", handoffs, forced)
	}
	if skills := loadSkillsSnapshot(t, stateDir, id); skills == nil || len(skills.PendingHandoffs) != 1 ||
		skills.PendingHandoffs[0].Phase != "delivered" || skills.PendingHandoffs[0].Operation.Generation != forced {
		t.Fatalf("persisted handoffs = %+v, want the one coalesced delivered handoff for generation %d", skills.PendingHandoffs, forced)
	}

	// Restart preserves the final handoff after the final checkpoint/summary:
	// the (already current) metadata is not duplicated by reconciliation.
	s.Close()
	restored := restoreForPublicationWithoutFold(t, stateDir, id, "final-summary-cheap", "restored session must not fold")
	if op := restored.pendingSkillCompactionSnapshot(); op != nil {
		t.Fatalf("delivered generation %d must stay consumed across restart, got %+v", forced, op)
	}
	restoredHandoffs := pendingHandoffsSnapshot(restored)
	if len(restoredHandoffs) != 1 || restoredHandoffs[0].Operation.Generation != forced ||
		restoredHandoffs[0].Operation.PublicationID != receipts[0].Operation.PublicationID {
		t.Fatalf("restored handoffs = %+v, want the final handoff preserved exactly once for generation %d", restoredHandoffs, forced)
	}
}

// TestSkillCompaction_RestartBeforePublish pins the pre-publication restart:
// an operation persisted before any fold published restores still pending and
// re-armed (no receipts anywhere), and the RESTORED session's own dispatch
// then claims and delivers it — the reopened flow proven across a restart.
func TestSkillCompaction_RestartBeforePublish(t *testing.T) {
	t.Parallel()
	s, stateDir := newSkillPublicationSession(t, "restart-before-cheap", summaryFoldResponder("SUMMARY_f1e9"))
	id := s.Meta().ID
	forced := requestProbeForcedCompaction(t, s, "restart-note", "restart-instructions")
	if receipts := publicationReceiptsFromTranscript(t, stateDir, id); len(receipts) != 0 {
		t.Fatalf("before any publication there must be no receipts, got %+v", receipts)
	}
	// Crash before the round tail ever dispatched the fold.
	s.Close()

	restored := restoreForPublication(t, stateDir, id, "restart-before-cheap", summaryFoldResponder("SUMMARY_f1e9"))
	disableSessionNaming(restored)
	op := restored.pendingSkillCompactionSnapshot()
	if op == nil || op.Generation != forced || op.Phase != "pending" {
		t.Fatalf("restart before publish must restore the operation pending, got %+v", op)
	}
	if handoffs := pendingHandoffsSnapshot(restored); len(handoffs) != 0 {
		t.Fatalf("restart before publish must carry no handoffs, got %+v", handoffs)
	}
	restored.mu.Lock()
	armed := restored.forceRequested
	restored.mu.Unlock()
	if !armed {
		t.Fatal("restart before publish must re-arm the forced operation's round trigger")
	}

	// The restored session's own dispatch publishes the fold and claims the
	// restored generation — the reopened flow, proven across the restart.
	restored.applyPendingForceCompact(context.Background())
	if op := restored.pendingSkillCompactionSnapshot(); op != nil {
		t.Fatalf("the restored dispatch must claim and consume generation %d, still holding %+v", forced, op)
	}
	handoffs := pendingHandoffsSnapshot(restored)
	if len(handoffs) != 1 || handoffs[0].Phase != "delivered" || handoffs[0].Operation.Generation != forced {
		t.Fatalf("restored handoffs = %+v, want one delivered receipt for generation %d", handoffs, forced)
	}
	if skills := loadSkillsSnapshot(t, stateDir, id); skills == nil || skills.PendingCompaction != nil ||
		len(skills.PendingHandoffs) != 1 || skills.PendingHandoffs[0].Phase != "delivered" {
		t.Fatalf("persisted lifecycle after the restored claim = %+v", skills)
	}
	second, err := restored.requestSkillCompaction(context.Background(), "after-restart", "",
		schema.SkillReloadSelection{State: "absent"})
	if err != nil {
		t.Fatalf("the cycle must reopen across restart after the delivered claim: %v", err)
	}
	if second <= forced {
		t.Fatalf("the reopened cycle must mint a generation beyond %d, got %d", forced, second)
	}
}

// TestSkillCompaction_RestartAfterPublish pins the post-publication restart:
// when the metadata save never landed (a crash between the winning publication
// and its save), the durable transcript receipts reconcile the stale snapshot
// BEFORE ResumeHistory — the claimed operation resumes delivery-only with its
// publication identity, never re-armed, and the final handoff is preserved.
func TestSkillCompaction_RestartAfterPublish(t *testing.T) {
	t.Parallel()
	s, stateDir := newSkillPublicationSession(t, "restart-after-cheap", summaryFoldResponder("SUMMARY_f1e9"))
	id := s.Meta().ID
	forced := requestProbeForcedCompaction(t, s, "crash-note", "crash-instructions")
	// Snapshot the pre-publication metadata bytes — the stale state a crash
	// between the winning publication and its metadata save would leave.
	metaPath := schema.SessionMetaPath(stateDir, id)
	stale, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatalf("read stale metadata: %v", err)
	}

	s.applyPendingForceCompact(context.Background()) // the winning publication claims and delivers
	s.Close()
	if err := os.WriteFile(metaPath, stale, 0o600); err != nil {
		t.Fatalf("rewind metadata to the stale snapshot: %v", err)
	}

	restored := restoreForPublicationWithoutFold(t, stateDir, id, "restart-after-cheap", "a recovered publication must not fold again")
	// The transcript receipts reconciled the stale snapshot and COMPLETED the
	// interrupted delivery: the live transaction defines
	// delivery-complete as the slot cleared, the selection consumed, and the
	// publication's coalesced handoff advanced to delivered — a crash before
	// the delivery save must not change the post-recovery state.
	op := restored.pendingSkillCompactionSnapshot()
	if op != nil {
		t.Fatalf("reconciliation must complete generation %d's delivery, still holding %+v", forced, op)
	}
	restored.mu.Lock()
	armed := restored.forceRequested
	noteGen := restored.pinnedNoteGen
	restored.mu.Unlock()
	if armed {
		t.Fatal("a completed delivery is never re-armed: restart must not arm a fold")
	}
	// The claiming publication consumed the cycle's selection; the stale
	// snapshot's copy must not survive to attach to another fold.
	if sel := cycleSkillReloadSelection(restored); sel.State != "absent" {
		t.Fatalf("the completed delivery must have consumed the stale selection, got %+v", sel)
	}
	// The final handoff is preserved from the transcript receipts — delivered.
	handoffs := pendingHandoffsSnapshot(restored)
	if len(handoffs) != 1 || handoffs[0].Operation.Generation != forced ||
		handoffs[0].Operation.PublicationID == "" || handoffs[0].SessionID != id {
		t.Fatalf("restored handoffs = %+v, want the completed handoff for generation %d", handoffs, forced)
	}
	if handoffs[0].Phase != "delivered" {
		t.Fatalf("reconciliation must advance the interrupted handoff to delivered, got %+v", handoffs[0])
	}
	// The resumed history anchors on the publication's summary marker.
	if !historyContainsSubstring(currentHistory(t, restored), "SUMMARY_f1e9") {
		t.Fatal("the restored history must anchor on the publication's summary marker")
	}
	// The cycle reopened: the note-elicitation latch is gone — a fresh
	// automatic acceptance is taken — and a fresh forced request mints a
	// generation beyond the recovered one.
	accepted, err := restored.acceptAutomaticSkillCompaction(context.Background(), noteGen, "recovery-note",
		schema.SkillReloadSelection{State: "absent"})
	if err != nil {
		t.Fatalf("acceptAutomaticSkillCompaction: %v", err)
	}
	if !accepted {
		t.Fatal("a completed delivery must unlatch note elicitation for a fresh automatic acceptance")
	}
	if _, err := restored.requestSkillCompaction(context.Background(), "", "",
		schema.SkillReloadSelection{State: "absent"}); err != nil {
		t.Fatalf("clearing the recovery note: %v", err)
	}
	second, err := restored.requestSkillCompaction(context.Background(), "after-recovery", "",
		schema.SkillReloadSelection{State: "absent"})
	if err != nil {
		t.Fatalf("the cycle must reopen after reconciliation completes the delivery: %v", err)
	}
	if second <= forced {
		t.Fatalf("the reopened cycle must mint a generation beyond %d, got %d", forced, second)
	}
}

// TestSkillCompaction_StaleSnapshot pins the reconciliation's staleness
// contract against real two-cycle flows and typed receipt fixtures: a stale
// snapshot cannot repeat a delivered operation (a delivered generation is
// never resurrected into the slot), never advances a receipt onto another
// generation's intent, and preserves each publication's final handoff in
// order.
func TestSkillCompaction_StaleSnapshot(t *testing.T) {
	t.Run("real two-cycle rewind", func(t *testing.T) {
		t.Parallel()
		s, stateDir := newSkillPublicationSession(t, "stale-snap-cheap", summaryFoldResponder("SUMMARY_f1e9"))
		id := s.Meta().ID

		// Cycle 1: its forced operation is claimed and delivered by its own
		// fold — the delivered generation must never be repeated.
		first, err := s.requestSkillCompaction(context.Background(), "first-note", "first-instructions",
			schema.SkillReloadSelection{State: "valid", Names: []string{"scope:probe"}})
		if err != nil {
			t.Fatalf("requestSkillCompaction (first): %v", err)
		}
		s.applyPendingForceCompact(context.Background())
		if op := s.pendingSkillCompactionSnapshot(); op != nil {
			t.Fatalf("test setup: first cycle not consumed, got %+v", op)
		}
		// Cycle 2: requested (pending) — snapshot its metadata bytes, then
		// let its own fold publish and deliver.
		second, err := s.requestSkillCompaction(context.Background(), "second-note", "second-instructions",
			schema.SkillReloadSelection{State: "valid", Names: []string{"scope:probe"}})
		if err != nil {
			t.Fatalf("requestSkillCompaction (second): %v", err)
		}
		metaPath := schema.SessionMetaPath(stateDir, id)
		stale, err := os.ReadFile(metaPath)
		if err != nil {
			t.Fatalf("read stale metadata: %v", err)
		}
		s.applyPendingForceCompact(context.Background())
		s.Close()
		// Rewind the metadata: the snapshot now claims the second operation
		// is still pending, while the transcript holds both publications'
		// receipts.
		if err := os.WriteFile(metaPath, stale, 0o600); err != nil {
			t.Fatalf("rewind metadata to the stale snapshot: %v", err)
		}

		restored := restoreForPublicationWithoutFold(t, stateDir, id, "stale-snap-cheap", "the restored session must not fold")
		// The FIRST (delivered) generation is not resurrected into the slot,
		// and the SECOND's interrupted delivery is COMPLETED by
		// reconciliation: a crash before its delivery save must not
		// change the post-recovery state.
		op := restored.pendingSkillCompactionSnapshot()
		if op != nil {
			t.Fatalf("reconciliation must complete generation %d's delivery without resurrecting generation %d, still holding %+v", second, first, op)
		}
		if sel := cycleSkillReloadSelection(restored); sel.State != "absent" {
			t.Fatalf("the completed delivery must have consumed the stale selection, got %+v", sel)
		}
		// Both publications' final handoffs are preserved, coalesced by
		// publication identity, the final publication's handoff last.
		handoffs := pendingHandoffsSnapshot(restored)
		if len(handoffs) != 2 {
			t.Fatalf("restored handoffs = %+v, want one final handoff per publication", handoffs)
		}
		if handoffs[0].Operation.Generation != first || handoffs[1].Operation.Generation != second {
			t.Fatalf("restored handoffs = %+v, want generation %d then %d in publication order", handoffs, first, second)
		}
		if handoffs[0].Operation.PublicationID == "" || handoffs[0].Operation.PublicationID == handoffs[1].Operation.PublicationID {
			t.Fatalf("each publication keeps its own identity, got %+v", handoffs)
		}
		if handoffs[0].Phase != "delivered" || handoffs[1].Phase != "delivered" {
			t.Fatalf("both recovered handoffs must be delivered, got %+v", handoffs)
		}
	})

	t.Run("cancelled receipt never attaches to another fold's intent", func(t *testing.T) {
		t.Parallel()
		// Typed receipt fixtures for the reconciler's declared input domain:
		// a cancelled receipt for one generation must not retire — or leak
		// the selection of — a DIFFERENT generation's pending intent.
		stateDir := t.TempDir()
		id := identifier.MustNewSessionID()
		cancelledTurn := schema.NewTurn(schema.TurnUserInput, llm.User("fixture entry carrying a cancelled receipt"))
		cancelledTurn.SkillState = &schema.SkillTurnState{Compaction: &schema.SkillCompactionReceipt{
			Revision:  50,
			SessionID: id,
			Operation: schema.SkillCompactionOperation{Generation: 7, Origin: "forced", Phase: "pending", PublicationID: ""},
			Phase:     skillstate.ReceiptCancelled,
			Reason:    skillstate.CancelForcedNotPublished,
		}}
		transcripttest.SeedTranscript(t, stateDir, schema.SessionMeta{ID: id, ProfileID: "openai", Model: "gpt-5.2"}, cancelledTurn)
		meta := schema.SessionMeta{
			ID:        id,
			ProfileID: "openai",
			Model:     "gpt-5.2",
			Skills: &schema.SkillLifecycleSnapshot{
				Inventory:        map[string]schema.SkillInventoryEntry{},
				Revision:         10,
				NextOperationGen: 8,
				PendingCompaction: &schema.SkillCompactionOperation{
					Generation:     8,
					Origin:         "forced",
					NoteGeneration: 4,
					Selection:      schema.SkillReloadSelection{State: "valid", Names: []string{"scope:probe"}},
					Phase:          "pending",
				},
			},
		}
		if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
			t.Fatalf("save stale metadata: %v", err)
		}
		restored := restoreForPublicationWithoutFold(t, stateDir, id, "stale-cancelled-cheap", "the restored session must not fold")
		// Generation 8's pending intent and its selection are untouched by
		// generation 7's cancellation: a retired selection never attaches to
		// another fold.
		op := restored.pendingSkillCompactionSnapshot()
		if op == nil || op.Generation != 8 || op.Phase != "pending" {
			t.Fatalf("a cancelled receipt for generation 7 must not retire generation 8's intent, got %+v", op)
		}
		if sel := cycleSkillReloadSelection(restored); sel.State != "valid" || len(sel.Names) != 1 || sel.Names[0] != "scope:probe" {
			t.Fatalf("generation 8's selection must survive generation 7's cancellation, got %+v", sel)
		}
		handoffs := pendingHandoffsSnapshot(restored)
		if len(handoffs) != 1 || handoffs[0].Operation.Generation != 7 || handoffs[0].Phase != skillstate.ReceiptCancelled ||
			handoffs[0].Reason != skillstate.CancelForcedNotPublished {
			t.Fatalf("restored handoffs = %+v, want the cancelled receipt for generation 7 recorded alone", handoffs)
		}
	})

	t.Run("delivered receipt cannot be repeated", func(t *testing.T) {
		t.Parallel()
		// A delivered receipt for the snapshot's own pending generation must
		// clear it — the stale snapshot cannot repeat an operation the
		// receipts show was already delivered — and consume its selection.
		stateDir := t.TempDir()
		id := identifier.MustNewSessionID()
		deliveredTurn := schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]\nfixture delivered receipt\n[END SUMMARY]"))
		deliveredTurn.SkillState = &schema.SkillTurnState{Compaction: &schema.SkillCompactionReceipt{
			Revision:  60,
			SessionID: id,
			Operation: schema.SkillCompactionOperation{Generation: 8, Origin: "forced", Phase: "published", PublicationID: "fold-9"},
			Phase:     "delivered",
		}}
		transcripttest.SeedTranscript(t, stateDir, schema.SessionMeta{ID: id, ProfileID: "openai", Model: "gpt-5.2"}, deliveredTurn)
		meta := schema.SessionMeta{
			ID:        id,
			ProfileID: "openai",
			Model:     "gpt-5.2",
			Skills: &schema.SkillLifecycleSnapshot{
				Inventory:        map[string]schema.SkillInventoryEntry{},
				Revision:         10,
				NextOperationGen: 8,
				PendingCompaction: &schema.SkillCompactionOperation{
					Generation:     8,
					Origin:         "forced",
					NoteGeneration: 4,
					Selection:      schema.SkillReloadSelection{State: "valid", Names: []string{"scope:probe"}},
					Phase:          "pending",
				},
			},
		}
		if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
			t.Fatalf("save stale metadata: %v", err)
		}
		restored := restoreForPublicationWithoutFold(t, stateDir, id, "stale-delivered-cheap", "the restored session must not fold")
		if op := restored.pendingSkillCompactionSnapshot(); op != nil {
			t.Fatalf("a delivered operation cannot be repeated into the slot, got %+v", op)
		}
		if sel := cycleSkillReloadSelection(restored); sel.State != "absent" {
			t.Fatalf("the delivered operation's selection must be consumed, got %+v", sel)
		}
		handoffs := pendingHandoffsSnapshot(restored)
		if len(handoffs) != 1 || handoffs[0].Operation.Generation != 8 || handoffs[0].Phase != "delivered" {
			t.Fatalf("restored handoffs = %+v, want the delivered receipt for generation 8 alone", handoffs)
		}
	})
}

// TestSkillCompaction_RestartHandoffIdentity pins the publication identity's
// restart stability: a restored session's own next publication must never
// reuse a prior publication's identity, so the coalesced handoff list keeps
// both final handoffs instead of silently overwriting the restored one.
func TestSkillCompaction_RestartHandoffIdentity(t *testing.T) {
	t.Parallel()
	summary := summaryFoldResponder("SUMMARY_9d2f")
	s, stateDir := newSkillPublicationSession(t, "handoff-id-cheap", summary)
	id := s.Meta().ID
	first, err := s.requestSkillCompaction(context.Background(), "first-note", "first-instructions",
		schema.SkillReloadSelection{State: "valid", Names: []string{"scope:probe"}})
	if err != nil {
		t.Fatalf("requestSkillCompaction (first): %v", err)
	}
	s.applyPendingForceCompact(context.Background())
	if op := s.pendingSkillCompactionSnapshot(); op != nil {
		t.Fatalf("test setup: the first cycle must be delivered, still holding %+v", op)
	}
	s.Close()

	restored := restoreForPublication(t, stateDir, id, "handoff-id-cheap", summary)
	disableSessionNaming(restored)
	before := pendingHandoffsSnapshot(restored)
	if len(before) != 1 || before[0].Operation.Generation != first || before[0].Operation.PublicationID == "" {
		t.Fatalf("restored handoffs = %+v, want the first publication's delivered handoff", before)
	}
	// The restored session runs its own next cycle: the new publication must
	// carry a DIFFERENT identity, so its handoff appends beside the restored
	// one instead of coalescing over it.
	seedNumberedSessionHistory(t, restored, 20)
	second, err := restored.requestSkillCompaction(context.Background(), "second-note", "second-instructions",
		schema.SkillReloadSelection{State: "valid", Names: []string{"scope:probe"}})
	if err != nil {
		t.Fatalf("requestSkillCompaction (second): %v", err)
	}
	restored.applyPendingForceCompact(context.Background())
	if second <= first {
		t.Fatalf("test setup: the second cycle must mint generation %d beyond %d", second, first)
	}

	handoffs := pendingHandoffsSnapshot(restored)
	if len(handoffs) != 2 {
		t.Fatalf("both publications' final handoffs must survive, got %+v", handoffs)
	}
	if handoffs[0].Operation.Generation != first || handoffs[1].Operation.Generation != second {
		t.Fatalf("handoffs = %+v, want generation %d then %d in publication order", handoffs, first, second)
	}
	if handoffs[0].Operation.PublicationID == "" || handoffs[0].Operation.PublicationID == handoffs[1].Operation.PublicationID {
		t.Fatalf("a post-restart publication must not reuse a restored publication's identity, got %+v", handoffs)
	}
	if handoffs[0].Phase != "delivered" || handoffs[1].Phase != "delivered" {
		t.Fatalf("both handoffs must be delivered, got %+v", handoffs)
	}
}

// TestSkillCompaction_IntermediateSaveWindowRestore pins recovery from a
// routine metadata save landing inside the winning claim's delivery window
// (between the publish transaction and its delivery flip) persists the
// published slot at the receipt's OWN revision — a state the revision-gated
// receipt pass can never repair — and a crash there must still restore the
// COMPLETED delivery.
func TestSkillCompaction_IntermediateSaveWindowRestore(t *testing.T) {
	t.Parallel()
	s, stateDir := newSkillPublicationSession(t, "intermediate-save-cheap", summaryFoldResponder("SUMMARY_4b7c"))
	id := s.Meta().ID
	metaPath := schema.SessionMetaPath(stateDir, id)
	var windowBytes []byte
	var windowSaves atomic.Int32
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.beforeFoldSideEffectsFlush = func() {
			if windowSaves.Add(1) != 1 {
				return
			}
			// A concurrent metadata save (job bookkeeping, goal, namer — any
			// of the routine paths) lands inside the delivery window and
			// persists the just-claimed published slot at revision N.
			if err := s.saveMeta(); err != nil {
				t.Errorf("window saveMeta: %v", err)
			}
			b, err := os.ReadFile(metaPath)
			if err != nil {
				t.Errorf("read window metadata: %v", err)
			}
			windowBytes = b
		}
	})
	forced := requestProbeForcedCompaction(t, s, "window-note", "window-instructions")
	s.applyPendingForceCompact(context.Background())
	if n := windowSaves.Load(); n != 1 {
		t.Fatalf("test setup: the window save must have fired exactly once, got %d", n)
	}
	s.Close()
	// Crash exactly between the window save and the delivery flip: the
	// persisted metadata is the window save's bytes.
	if err := os.WriteFile(metaPath, windowBytes, 0o600); err != nil {
		t.Fatalf("rewind metadata to the window save: %v", err)
	}

	restored := restoreForPublicationWithoutFold(t, stateDir, id, "intermediate-save-cheap", "a recovered publication must not fold again")
	// The completed delivery: the window artifact's published slot is
	// completed at restore, not resumed delivery-only.
	op := restored.pendingSkillCompactionSnapshot()
	if op != nil {
		t.Fatalf("restore must complete the interrupted delivery from the window save, still holding %+v", op)
	}
	restored.mu.Lock()
	armed := restored.forceRequested
	noteGen := restored.pinnedNoteGen
	restored.mu.Unlock()
	if armed {
		t.Fatal("a completed delivery is never re-armed: restart must not arm a fold")
	}
	if sel := cycleSkillReloadSelection(restored); sel.State != "absent" {
		t.Fatalf("the completed delivery must have consumed the window selection, got %+v", sel)
	}
	handoffs := pendingHandoffsSnapshot(restored)
	if len(handoffs) != 1 || handoffs[0].Operation.Generation != forced ||
		handoffs[0].Operation.PublicationID == "" || handoffs[0].SessionID != id {
		t.Fatalf("restored handoffs = %+v, want the recovered handoff for generation %d", handoffs, forced)
	}
	if handoffs[0].Phase != "delivered" {
		t.Fatalf("restore must advance the window artifact's handoff to delivered, got %+v", handoffs[0])
	}
	// The cycle reopened: the elicitation latch is gone and a fresh forced
	// request mints a generation beyond the recovered one.
	accepted, err := restored.acceptAutomaticSkillCompaction(context.Background(), noteGen, "recovery-note",
		schema.SkillReloadSelection{State: "absent"})
	if err != nil {
		t.Fatalf("acceptAutomaticSkillCompaction: %v", err)
	}
	if !accepted {
		t.Fatal("a completed delivery must unlatch note elicitation for a fresh automatic acceptance")
	}
	if _, err := restored.requestSkillCompaction(context.Background(), "", "",
		schema.SkillReloadSelection{State: "absent"}); err != nil {
		t.Fatalf("clearing the recovery note: %v", err)
	}
	next, err := restored.requestSkillCompaction(context.Background(), "after-window-recovery", "",
		schema.SkillReloadSelection{State: "absent"})
	if err != nil {
		t.Fatalf("the cycle must reopen after the window recovery: %v", err)
	}
	if next <= forced {
		t.Fatalf("the reopened cycle must mint a generation beyond %d, got %d", forced, next)
	}
}

// This literal is independent of runtime snapshot/restore construction.
const skillActivationSnapshotFixture = `{"revision":7,"inventory":{"scope:alpha":{"ordinary":{"identity":{"name":"scope:alpha","declared_name":"alpha","source":"/fixture/alpha/SKILL.md","file_digest":"file-1","rendered_digest":"render-1"},"description":"fixture-description","controls":{"disable_model_invocation":false,"user_invocable":false},"route":"user_slash","invocation_id":"inv-1","user_authorized":true},"preload":{"name":"scope:alpha","description":"frozen-description","source":"/fixture/frozen/SKILL.md","file_digest":"frozen-file","rendered_digest":"frozen-render"}}},"obligations":[{"invocation_id":"inv-1","tool_call_id":"tool-1","client_mutation_id":"mutation-1","atomic_group_id":"group-1","identity":{"name":"scope:alpha","declared_name":"alpha","source":"/fixture/alpha/SKILL.md","file_digest":"file-1","rendered_digest":"render-1"},"route":"user_slash"}],"pinned_note_gen":19,"next_operation_gen":23}`

func TestSkillActivation_RestoreSessionFromMeta(t *testing.T) {
	t.Parallel()
	var meta schema.SessionMeta
	if err := json.Unmarshal([]byte(`{"id":"resume-skills","profile_id":"openai","model":"gpt-5.2","pinned_note":"opaque-note","skills":`+skillActivationSnapshotFixture+`}`), &meta); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := schema.SaveSessionMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	saved, err := schema.LoadSessionMeta(dir, meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	s := restoreSkillSession(t, t.TempDir(), dir, saved)
	defer s.Close()
	actual, err := json.Marshal(s.Meta())
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]json.RawMessage
	if err := json.Unmarshal(actual, &wire); err != nil {
		t.Fatal(err)
	}
	var want, got any
	if err := json.Unmarshal([]byte(skillActivationSnapshotFixture), &want); err != nil {
		t.Fatal(err)
	}
	if raw, ok := wire["skills"]; ok {
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("RestoreSessionFromMeta lifecycle mismatch: got=%s want=%s", wire["skills"], skillActivationSnapshotFixture)
	}
	if s.pinnedNote() != "opaque-note" || s.pinnedNoteGen != 19 {
		t.Fatalf("note=%q gen=%d", s.pinnedNote(), s.pinnedNoteGen)
	}
}

func TestSkillActivation_SaveMetaAndSnapshotIsolation(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	if err := json.Unmarshal([]byte(skillActivationSnapshotFixture), s.skills.Lifecycle()); err != nil {
		t.Fatal(err)
	}
	s.pinnedNoteText = "opaque-note"
	s.pinnedNoteGen = 31 // Existing note generation, not stale lifecycle gen 19, wins.
	snapshot := s.Meta()
	snapshot.Skills.Inventory["scope:alpha"].Ordinary.Identity.Source = "mutated-ordinary"
	snapshot.Skills.Inventory["scope:alpha"].Preload.Source = "mutated-preload"
	snapshot.Skills.Obligations[0].Identity.Source = "mutated-obligation"
	delete(snapshot.Skills.Inventory, "scope:alpha")
	if s.skills.Lifecycle().Inventory["scope:alpha"].Ordinary.Identity.Source != "/fixture/alpha/SKILL.md" || s.skills.Lifecycle().Inventory["scope:alpha"].Preload.Source != "/fixture/frozen/SKILL.md" || s.skills.Lifecycle().Obligations[0].Identity.Source != "/fixture/alpha/SKILL.md" {
		t.Fatal("Meta aliased runtime state")
	}
	s.stateDir = t.TempDir()
	if err := s.saveMeta(); err != nil {
		t.Fatal(err)
	}
	saved, err := schema.LoadSessionMeta(s.stateDir, s.id)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Skills.PinnedNoteGen != 31 || saved.PinnedNote != "opaque-note" {
		t.Fatalf("note/gen not authoritative: %+v", saved)
	}
	// Restore copies the caller-owned snapshot, including pointed-to records.
	restored := restoreSkillSession(t, t.TempDir(), s.stateDir, saved)
	defer restored.Close()
	saved.Skills.Inventory["scope:alpha"].Ordinary.Controls.UserInvocable = true
	saved.Skills.Inventory["scope:alpha"].Preload.Source = "mutated-preload"
	saved.Skills.Obligations[0].InvocationID = "mutated-invocation"
	if restored.skills.Lifecycle().Inventory["scope:alpha"].Ordinary.Controls.UserInvocable || restored.skills.Lifecycle().Inventory["scope:alpha"].Preload.Source != "/fixture/frozen/SKILL.md" || restored.skills.Lifecycle().Obligations[0].InvocationID != "inv-1" {
		t.Fatal("restore aliased caller metadata")
	}
	if restored.pinnedNoteGen != 31 {
		t.Fatalf("restored note generation=%d", restored.pinnedNoteGen)
	}
}

func TestSkillActivation_SaveMetaReturnsFilesystemFailure(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	blocker := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(blocker, []byte("opaque-blocker"), 0600); err != nil {
		t.Fatal(err)
	}
	s.stateDir = blocker
	err := s.saveMeta()
	if _, ok := errors.AsType[*os.PathError](err); !ok {
		t.Fatalf("save must return real filesystem error: %v", err)
	}
	// Avoid a warning from Close retrying the intentional failure fixture.
	s.stateDir = ""
	if err := s.saveMeta(); err != nil {
		t.Fatalf("unpersisted session save=%v", err)
	}
}

func TestSkillActivation_LegacyRestoreHasEmptyOrdinaryState(t *testing.T) {
	t.Parallel()
	meta := schema.SessionMeta{ID: "legacy-skill-session", ProfileID: "openai", Model: "gpt-5.2", PinnedNote: "opaque-legacy-note"}
	dir := t.TempDir()
	if err := schema.SaveSessionMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	saved, err := schema.LoadSessionMeta(dir, meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	s := restoreSkillSession(t, t.TempDir(), dir, saved)
	defer s.Close()
	if s.skills.Lifecycle().Inventory == nil || len(s.skills.Lifecycle().Inventory) != 0 || len(s.skills.Lifecycle().Obligations) != 0 || s.pinnedNoteGen != 0 {
		t.Fatalf("legacy state inferred: %+v gen=%d", s.skills.Lifecycle(), s.pinnedNoteGen)
	}
	if s.pinnedNote() != "opaque-legacy-note" {
		t.Fatal("legacy note lost")
	}
}

// TestSkillCompactionRestore_ForcedOperationReArmedBeforeDispatch: an
// unpublished forced operation persisted before the round tail ever dispatched
// must resume with its transient round trigger re-armed from the operation's
// own instructions, so the next round tail dispatches the fold. Restart is not
// cancellation: the operation itself stays pending.
func TestSkillCompactionRestore_ForcedOperationReArmedBeforeDispatch(t *testing.T) {
	t.Parallel()
	s, stateDir, id := newRestorableStateDirSession(t)
	if _, err := s.requestSkillCompaction(context.Background(), "opaque-note", "opaque-instructions",
		schema.SkillReloadSelection{State: "valid", Names: []string{}}); err != nil {
		t.Fatal(err)
	}
	// Crash before the round tail ran: no fold, no publication, no consumption.
	s.Close()

	restored := restartSkillSession(t, t.TempDir(), stateDir, id)
	instructions, armed := restored.takeForceRequest()
	if !armed || instructions != "opaque-instructions" {
		t.Fatalf("restored forced operation must re-arm the round trigger from its instructions, got %q, %v", instructions, armed)
	}
	op := restored.pendingSkillCompactionSnapshot()
	if op == nil || op.Origin != "forced" || op.Phase != "pending" || op.Instructions != "opaque-instructions" {
		t.Fatalf("restored operation = %+v, want the pending forced operation", op)
	}
}

// TestSkillCompactionRestore_AutomaticLatchRestoredWithoutForceFold: a
// persisted pending automatic operation restores its elicitation latch through
// the restored operation itself — no transient trigger is armed, no fold is
// forced, and pressure alone must not re-elicit over it.
func TestSkillCompactionRestore_AutomaticLatchRestoredWithoutForceFold(t *testing.T) {
	t.Parallel()
	s, stateDir, id := newRestorableStateDirSession(t)
	_, capturedNoteGen := s.pinnedNoteSnapshot()
	// Selection-only acceptance keeps the note empty, so only the restored
	// operation can latch a later elicitation.
	accepted, err := s.acceptAutomaticSkillCompaction(context.Background(), capturedNoteGen, "",
		schema.SkillReloadSelection{State: "valid", Names: []string{}})
	if err != nil || !accepted {
		t.Fatalf("automatic acceptance: accepted=%v err=%v", accepted, err)
	}
	s.Close()

	restored := restartSkillSession(t, t.TempDir(), stateDir, id)
	if _, armed := restored.takeForceRequest(); armed {
		t.Fatal("an automatic operation must restore without forcing a fold")
	}
	op := restored.pendingSkillCompactionSnapshot()
	if op == nil || op.Origin != "automatic" || op.Phase != "pending" {
		t.Fatalf("restored automatic operation = %+v", op)
	}

	called := false
	restored.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) {
		called = true
		return "ELICITED — MUST NOT FIRE", nil
	}
	seedSessionHistory(t, restored, 10)
	forcePressureAbove(t, restored, restored.contextMgr.CheckpointThreshold)
	before := len(currentHistory(t, restored))
	restored.maybeElicitNoteBeforeCompaction(context.Background(), currentHistory(t, restored), 0)
	if called {
		t.Fatal("the restored automatic operation must latch elicitation")
	}
	restored.applyPendingForceCompact(context.Background())
	if len(currentHistory(t, restored)) != before {
		t.Fatal("restoring an automatic operation must not force a fold")
	}
}

// TestSkillCompactionRestore_PublishedOperationCompletesAtRestore: a slot
// persisted in the published phase can only be the live claim→delivery-flip
// window artifact (R19) — the live transaction clears the slot before its
// own save; only a concurrent save inside that window can persist it. So
// restore COMPLETES the delivery instead of resuming it: the slot and its
// selection clear, the publication's handoff advances to delivered, the
// fold is never re-armed, the elicitation latch is gone, and the cycle
// reopens for a fresh generation.
func TestSkillCompactionRestore_PublishedOperationCompletesAtRestore(t *testing.T) {
	t.Parallel()
	meta := schema.SessionMeta{
		ID:        "resume-published-compaction",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Skills: &schema.SkillLifecycleSnapshot{
			Inventory:        map[string]schema.SkillInventoryEntry{},
			NextOperationGen: 7,
			PinnedNoteGen:    3,
			PendingCompaction: &schema.SkillCompactionOperation{
				Generation:     7,
				Origin:         "forced",
				Instructions:   "opaque-instructions",
				NoteGeneration: 3,
				Selection:      schema.SkillReloadSelection{State: "valid", Names: []string{}},
				Phase:          "published",
				PublicationID:  "pub-opaque-1",
			},
			PendingHandoffs: []schema.SkillCompactionReceipt{{
				Revision:  9,
				SessionID: "resume-published-compaction",
				Operation: schema.SkillCompactionOperation{Generation: 7, Origin: "forced", Phase: "published", PublicationID: "pub-opaque-1"},
				Phase:     "published",
			}},
		},
	}
	restored := restoreSkillMetaSession(t, meta)

	if _, armed := restored.takeForceRequest(); armed {
		t.Fatal("a completed delivery is never re-armed: restart must not arm a fold")
	}
	if op := restored.pendingSkillCompactionSnapshot(); op != nil {
		t.Fatalf("restore must complete the window artifact's delivery, still holding %+v", op)
	}
	if sel := cycleSkillReloadSelection(restored); sel.State != "absent" {
		t.Fatalf("the completed delivery must have consumed the selection, got %+v", sel)
	}
	handoffs := pendingHandoffsSnapshot(restored)
	if len(handoffs) != 1 || handoffs[0].Operation.Generation != 7 ||
		handoffs[0].Operation.PublicationID != "pub-opaque-1" {
		t.Fatalf("restored handoffs = %+v, want the window artifact's handoff preserved", handoffs)
	}
	if handoffs[0].Phase != "delivered" {
		t.Fatalf("restore must advance the window artifact's handoff to delivered, got %+v", handoffs[0])
	}
	restored.mu.Lock()
	noteGen := restored.pinnedNoteGen
	restored.mu.Unlock()
	accepted, err := restored.acceptAutomaticSkillCompaction(context.Background(), noteGen, "post-restore note",
		schema.SkillReloadSelection{State: "absent"})
	if err != nil {
		t.Fatalf("acceptAutomaticSkillCompaction: %v", err)
	}
	if !accepted {
		t.Fatal("the completed delivery must unlatch note elicitation")
	}
	if _, err := restored.requestSkillCompaction(context.Background(), "", "",
		schema.SkillReloadSelection{State: "absent"}); err != nil {
		t.Fatalf("clearing the post-restore note: %v", err)
	}
	next, err := restored.requestSkillCompaction(context.Background(), "reopened", "",
		schema.SkillReloadSelection{State: "absent"})
	if err != nil {
		t.Fatalf("the cycle must reopen after restore completes the delivery: %v", err)
	}
	if next <= 7 {
		t.Fatalf("the reopened cycle must mint a generation beyond 7, got %d", next)
	}
}

// A crash can leave metadata behind both a published receipt and a failed
// delivery. Restore must replay both even when they precede the last anchor.
func TestRestoreReconcilesSkillStateRecordedBeforeTheCompactionAnchor(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sessionID := identifier.MustNewSessionID()

	// The stale snapshot's pending handoff, matched by publication identity.
	published := schema.SkillCompactionOperation{
		Generation:    3,
		Origin:        "automatic",
		Phase:         "published",
		PublicationID: "pub-prefix-1",
	}
	const invocationID = "inv-prefix-1"

	// Prefix entry 0: the compaction handoff receipt. Phase "published" is the
	// live claim→delivery-flip window artifact skillstate.Reconcile
	// completes; a skipped prefix leaves it outstanding.
	receiptTurn := schema.NewTurn(schema.TurnCheckpoint, llm.User("checkpoint carrying the handoff"))
	receiptTurn.SkillState = &schema.SkillTurnState{Compaction: &schema.SkillCompactionReceipt{
		Revision:  9,
		SessionID: sessionID,
		Phase:     "published",
		Operation: published,
	}}
	turns := []schema.Turn{receiptTurn}

	// Prefix entry 1: the delivery notification. prepareSkillDelivery writes
	// this turn before it mutates the obligation, so a stale snapshot still
	// holds an obligation the transcript has already finalized.
	deliveryTurn := schema.NewTurn(schema.TurnToolResults, llm.User("skill delivery failed"))
	deliveryTurn.SkillState = &schema.SkillTurnState{Outcomes: []schema.SkillActivationOutcome{{
		Revision:     10,
		SessionID:    sessionID,
		InvocationID: invocationID,
		Status:       "failed",
		ErrorCode:    "source_missing",
		Identity:     schema.SkillContentIdentity{Name: "opaque"},
	}}}
	turns = append(turns, deliveryTurn)

	// The anchor: everything above is prefix the resume would discard if it
	// started decoding here.
	anchor := schema.NewTurn(schema.TurnCheckpoint, llm.User("compaction anchor"))
	// A post-anchor turn, so the retained window is not empty.
	turns = append(turns, anchor, schema.NewTurn(schema.TurnUserInput, llm.User("after the anchor")))
	transcripttest.SeedTranscript(t, stateDir, schema.SessionMeta{ID: sessionID, ProfileID: "openai", Model: "gpt-5.2"}, turns...)

	// The persisted snapshot is staler than the transcript: it still holds the
	// published operation and the obligation the transcript already settled.
	meta := schema.SessionMeta{
		ID: sessionID, ProfileID: "openai", Model: "gpt-5.2",
		Skills: &schema.SkillLifecycleSnapshot{
			Revision:          8,
			Inventory:         map[string]schema.SkillInventoryEntry{},
			PendingCompaction: &published,
			PendingHandoffs: []schema.SkillCompactionReceipt{{
				Revision:  8,
				SessionID: sessionID,
				Phase:     "published",
				Operation: published,
			}},
			Obligations: []schema.SkillDeliveryObligation{{
				InvocationID: invocationID,
				ToolCallID:   "call-prefix-1",
				Identity:     schema.SkillContentIdentity{Name: "opaque", FileDigest: "digest-before"},
				Route:        "model_tool",
			}},
		},
	}
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("save session metadata: %v", err)
	}

	restored, err := RestoreSessionFromMetaWithConfig(
		llm.NewClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(stateDir), meta,
		RestoreSessionConfig{StateDir: stateDir})
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	defer restored.Close()

	// The published receipt must have advanced the snapshot's revision and
	// completed the operation: a prefix-skipping resume leaves it pending.
	restored.mu.Lock()
	lifecycle := restored.skills.Lifecycle().Clone()
	restored.mu.Unlock()

	if lifecycle.Revision < 9 {
		t.Fatalf("restored lifecycle revision = %d, want at least the pre-anchor receipt's 9; the prefix receipt was not reconciled", lifecycle.Revision)
	}
	if lifecycle.PendingCompaction != nil {
		t.Fatalf("restored PendingCompaction = %+v, want it completed by the pre-anchor published receipt", lifecycle.PendingCompaction)
	}
	if len(lifecycle.PendingHandoffs) != 1 {
		t.Fatalf("restored PendingHandoffs = %+v, want the one coalesced handoff", lifecycle.PendingHandoffs)
	}
	if got := lifecycle.PendingHandoffs[0].Phase; got != "delivered" {
		t.Fatalf("restored handoff phase = %q, want %q: the pre-anchor published receipt completes delivery", got, "delivered")
	}

	// The failed delivery outcome must have finalized the obligation.
	if len(lifecycle.Obligations) != 0 {
		t.Fatalf("restored Obligations = %+v, want none: the pre-anchor failed outcome finalizes it", lifecycle.Obligations)
	}
}

// TestSkillCompactionRestore_MissingLegacyMetadataResumesWithoutBackfill: a
// session persisted before lifecycle metadata existed resumes with fresh
// compaction state — no operation is reconstructed from history, no trigger is
// armed, and elicitation behaves as in a brand-new session.
func TestSkillCompactionRestore_MissingLegacyMetadataResumesWithoutBackfill(t *testing.T) {
	t.Parallel()
	meta := schema.SessionMeta{
		ID:        "resume-legacy-compaction",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		// Skills nil: legacy sessions predate lifecycle metadata.
	}
	restored := restoreSkillMetaSession(t, meta)

	if restored.pendingSkillCompactionSnapshot() != nil {
		t.Fatal("no compaction operation may be backfilled for a legacy session")
	}
	if _, armed := restored.takeForceRequest(); armed {
		t.Fatal("a legacy session must not arm a compaction")
	}

	called := false
	restored.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) {
		called = true
		return "STUB legacy note", nil
	}
	seedSessionHistory(t, restored, 10)
	forcePressureAbove(t, restored, restored.contextMgr.CheckpointThreshold)
	restored.maybeElicitNoteBeforeCompaction(context.Background(), currentHistory(t, restored), 0)
	if !called {
		t.Fatal("a legacy session must elicit as a fresh session does — no phantom latch")
	}
	if got := restored.pinnedNote(); got != "STUB legacy note" {
		t.Fatalf("legacy session note = %q", got)
	}
}

// TestSkillCompactionRestore_ReloadSelectionRoundTrip pins that a compaction
// cycle's reload selection survives save and the real restart path. The
// selection lives on the operation that owns it — the single authority, with no
// second persisted copy to drift — so this asserts the operation the restart
// rebuilt.
func TestSkillCompactionRestore_ReloadSelectionRoundTrip(t *testing.T) {
	t.Parallel()
	s, stateDir, id := newRestorableStateDirSession(t)
	s.skills.Lifecycle().Inventory["scope:probe"] = schema.SkillInventoryEntry{Ordinary: &schema.OrdinarySkillActivation{Description: "opaque-probe"}}
	if _, err := s.requestSkillCompaction(context.Background(), "opaque-note", "",
		schema.SkillReloadSelection{State: "valid", Names: []string{"scope:probe"}}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	restored := restartSkillSession(t, t.TempDir(), stateDir, id)
	sel := cycleSkillReloadSelection(restored)
	if sel.State != "valid" || !reflect.DeepEqual(sel.Names, []string{"scope:probe"}) {
		t.Fatalf("pending selection = %+v, want valid [scope:probe] across restart", sel)
	}
}

// TestSkillCompactionRestore_PublishedSlotWithoutReceiptStillDelivers pins the
// crash window between a winning fold's claim and its transcript receipt write:
// the claim mutates the in-memory slot and handoff under one s.mu critical
// section, a routine metadata save inside that window persists BOTH, and a
// crash before the compaction is recorded means no receipt ever reached the
// transcript.
//
// The claim is atomic with its handoff, so this state is not a selection with
// no surviving record: the coalesced handoff still carries the operation and
// its selected names, and the delivery path processes a handoff by selection
// state, not by phase. This pins that the selection survives and is actually
// delivered (its complete body admitted), and that the cycle reopens rather
// than wedging — a naive "retain the published slot" rule would leave the slot
// occupied, and requestSkillCompaction refuses every new intent while a
// published operation owns it.
func TestSkillCompactionRestore_PublishedSlotWithoutReceiptStillDelivers(t *testing.T) {
	t.Parallel()
	s, root, stateDir := newOpaqueSkillRestoreSession(t, "BODY_window_retry")
	seedNumberedSessionHistory(t, s, 12)
	plantOrdinaryRecord(t, s, root, "opaque", true)

	// The window artifact exactly as the live claim plus a routine metadata save
	// would persist it: the claimed slot and its coalesced handoff, and no
	// receipt anywhere in the transcript.
	s.mu.Lock()
	revision := s.skills.Lifecycle().Revision
	s.skills.Lifecycle().PendingCompaction = &schema.SkillCompactionOperation{
		Generation:    1,
		Origin:        skillstate.OriginForced,
		Phase:         "published",
		PublicationID: "pub-window-no-receipt",
		Selection:     opaqueReloadSelection(),
	}
	s.skills.Lifecycle().PendingHandoffs = []schema.SkillCompactionReceipt{{
		Revision:  revision + 1,
		SessionID: s.id,
		Phase:     "published",
		Operation: *s.skills.Lifecycle().PendingCompaction,
	}}
	s.mu.Unlock()
	if err := s.saveMeta(); err != nil {
		t.Fatalf("save the window artifact: %v", err)
	}
	id := s.Meta().ID
	s.Close()

	restored := restartSkillSession(t, t.TempDir(), stateDir, id)
	op := restored.pendingSkillCompactionSnapshot()
	handoffs := pendingHandoffsSnapshot(restored)
	defer restored.Close()
	if len(handoffs) != 1 || !reflect.DeepEqual(handoffs[0].Operation.Selection.Names, []string{"opaque"}) {
		t.Fatalf("the window artifact's handoff must survive restore with its selection, got slot=%+v handoffs=%+v", op, handoffs)
	}
	batch, outcomes, staged, err := restored.prepareCompactedSkillReloads(context.Background())
	if err != nil {
		t.Fatalf("prepareCompactedSkillReloads: %v", err)
	}
	deliverable := batch != nil && len(batch.Items) == 1 && skillstate.Identity(batch.Items[0]).Name == "opaque"
	if !deliverable {
		t.Fatalf("restore silently discarded the window artifact's selected reload: slot=%+v handoffs=%+v batch=%+v outcomes=%+v", op, handoffs, batch, outcomes)
	}
	// The reload is not merely preparable: admitting it publishes the complete
	// body's carrier, so the model actually receives the selection.
	if err := restored.admitCompactedSkillReloads(context.Background(), restored.profile, &llm.TokenBudget{}, staged, batch, outcomes); err != nil {
		t.Fatalf("admitCompactedSkillReloads: %v", err)
	}
	carriers := 0
	for _, state := range skillTurnStates(restored) {
		for _, obligation := range state.Obligations {
			if obligation.Identity.Name == "opaque" {
				carriers++
			}
		}
	}
	if carriers != 1 {
		t.Fatalf("admitted %d carriers for the window artifact's reload, want exactly one", carriers)
	}
	// The cycle must reopen: the slot is free for a fresh intent, so recovery
	// never wedges compaction the way retaining a published slot would.
	if _, err := restored.requestSkillCompaction(context.Background(), "after-window", "",
		schema.SkillReloadSelection{State: "absent"}); err != nil {
		t.Fatalf("the cycle must reopen after the window recovery: %v", err)
	}
}

// Neither imported nor exported metadata may alias the session's pending
// receipts or their selection names.
func TestSkillReloadReceiptLedger_RestoreAndSnapshotMutationsStayIsolated(t *testing.T) {
	t.Parallel()
	const publicationID = "pub-receipt-isolation"
	const skillName = "opaque"
	restoredSkills := &schema.SkillLifecycleSnapshot{
		Inventory: map[string]schema.SkillInventoryEntry{},
		PendingHandoffs: []schema.SkillCompactionReceipt{{
			Revision:  3,
			SessionID: "resume-receipt-isolation",
			Phase:     "delivered",
			Operation: schema.SkillCompactionOperation{
				Generation:    1,
				Selection:     schema.SkillReloadSelection{State: "valid", Names: []string{skillName}},
				PublicationID: publicationID,
			},
		}},
	}
	meta := schema.SessionMeta{
		ID:        "resume-receipt-isolation",
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Skills:    restoredSkills,
	}
	restored := restoreSkillMetaSession(t, meta)

	assertRestoredReceipt := func(when string) {
		t.Helper()
		handoffs := pendingHandoffsSnapshot(restored)
		if len(handoffs) != 1 {
			t.Fatalf("%s: pending handoffs = %+v, want the one restored receipt", when, handoffs)
		}
		got := handoffs[0]
		if got.Phase != "delivered" ||
			got.Operation.PublicationID != publicationID ||
			!reflect.DeepEqual(got.Operation.Selection.Names, []string{skillName}) {
			t.Fatalf("%s: receipt = %+v, want the restored receipt unchanged", when, got)
		}
	}
	assertRestoredReceipt("after restore")

	// Restore clones the caller's metadata.
	restoredSkills.PendingHandoffs[0].Phase = skillstate.ReceiptCancelled
	restoredSkills.PendingHandoffs[0].Operation.PublicationID = "pub-mutated"
	restoredSkills.PendingHandoffs[0].Operation.Selection.Names[0] = "mutated-caller"
	restoredSkills.PendingHandoffs = append(restoredSkills.PendingHandoffs, schema.SkillCompactionReceipt{
		Operation: schema.SkillCompactionOperation{PublicationID: "pub-caller-extra"},
	})
	assertRestoredReceipt("after caller metadata mutation")

	// Snapshot reads copy the receipts and their selection names.
	snapshot := restored.Meta().Skills
	if snapshot == nil || len(snapshot.PendingHandoffs) != 1 {
		t.Fatalf("Meta().Skills.PendingHandoffs = %+v, want the one restored receipt", snapshot)
	}
	snapshot.PendingHandoffs[0].Phase = skillstate.ReceiptCancelled
	snapshot.PendingHandoffs[0].Operation.PublicationID = "pub-snapshot-mutated"
	snapshot.PendingHandoffs[0].Operation.Selection.Names[0] = "mutated-snapshot"
	assertRestoredReceipt("after snapshot read mutation")

	// SyncExternalSkills also clones the caller's metadata.
	external := &schema.SkillLifecycleSnapshot{
		PendingHandoffs: []schema.SkillCompactionReceipt{{
			Phase: "delivered",
			Operation: schema.SkillCompactionOperation{
				Generation:    2,
				Selection:     schema.SkillReloadSelection{State: "valid", Names: []string{"external"}},
				PublicationID: "pub-external-isolation",
			},
		}},
	}
	toolsOnly := newSession(t, withConfig(SessionConfig{ToolsOnly: true, StateDir: t.TempDir()}))
	toolsOnly.SyncExternalSkills(external)
	external.PendingHandoffs[0].Phase = skillstate.ReceiptCancelled
	external.PendingHandoffs[0].Operation.PublicationID = "pub-external-mutated"
	external.PendingHandoffs[0].Operation.Selection.Names[0] = "mutated-external"
	external.PendingHandoffs = append(external.PendingHandoffs, schema.SkillCompactionReceipt{
		Operation: schema.SkillCompactionOperation{PublicationID: "pub-external-extra"},
	})
	handoffs := pendingHandoffsSnapshot(toolsOnly)
	if len(handoffs) != 1 ||
		handoffs[0].Phase != "delivered" ||
		handoffs[0].Operation.PublicationID != "pub-external-isolation" ||
		!reflect.DeepEqual(handoffs[0].Operation.Selection.Names, []string{"external"}) {
		t.Fatalf("tools-only pending handoffs after caller mutation = %+v, want the single untouched external receipt", handoffs)
	}
}

// newRestorableStateDirSession builds a session with an isolated workspace and
// durable state directory, returning the session, its state directory and ID
// for restart round trips.
func newRestorableStateDirSession(t *testing.T) (*Session, string, string) {
	t.Helper()
	s, stateDir := newStateDirSkillSession(t)
	return s, stateDir, s.Meta().ID
}

// newOpaqueSkillRestoreSession builds a session over a fresh workspace and
// state directory holding one opaque skill, ready for save-failure and restore
// cycles.
func newOpaqueSkillRestoreSession(t *testing.T, body string) (*Session, string, string) {
	t.Helper()
	root := t.TempDir()
	stateDir := t.TempDir()
	writeSkillMD(t, root, "opaque", "---\nname: opaque\ndescription: fixture\n---\n"+body)
	s := newSession(t, withDir(root), withConfig(SessionConfig{StateDir: stateDir}))
	return s, root, stateDir
}

// restoreSkillMetaSession restores a session from an in-memory metadata
// snapshot over fresh workspace and state roots, registering Close with
// t.Cleanup.
func restoreSkillMetaSession(t *testing.T, meta schema.SessionMeta) *Session {
	t.Helper()
	restored := restoreSkillSession(t, t.TempDir(), t.TempDir(), meta)
	t.Cleanup(restored.Close)
	return restored
}

// A failed admission may be retried from a durable typed input record. Without
// that record, neither an obligation nor its carrier may survive a restart.

// TestSkillActivation_AdmissionSaveFailureAdmitsNothing forces the metadata
// save inside admission to fail (the same breakSessionMetaPath injection the
// compaction save-failure tests use): the batch must admit NOTHING — no live
// obligation, no live or durable carrier — so a restart can never restore a
// durable carrier whose obligation was lost in the crash window between the
// transcript write and the metadata save. After the repair, a retry admits
// cleanly and the restored session sees the obligation.
func TestSkillActivation_AdmissionSaveFailureAdmitsNothing(t *testing.T) {
	s, _, stateDir := newOpaqueSkillRestoreSession(t, "BODY_admit_save")
	batch, err := s.prepareSelectedInput(context.Background(), queuedInput{
		ID:         "q-admit-save",
		SkillNames: []string{"opaque"},
	}, "user_selection")
	if err != nil || batch == nil || len(batch.Items) != 1 {
		t.Fatalf("prepare: batch=%+v err=%v", batch, err)
	}

	repair := breakSessionMetaPath(t, s)
	if err := s.admitSkillActivationBatch(batch); err == nil {
		t.Fatal("a failed metadata save must not report admission success")
	}
	// Nothing half-admits: the obligation rolls back out of memory and no
	// carrier joined the live history.
	if got := lifecycleObligations(s); len(got) != 0 {
		t.Fatalf("failed admission left live obligations: %+v", got)
	}
	for _, state := range skillTurnStates(s) {
		if len(state.Outcomes) != 0 || len(state.Obligations) != 0 {
			t.Fatalf("failed admission recorded skill turn state: %+v", state)
		}
	}
	repair()

	// The next successful save persists the clean (obligation-free) state.
	if err := s.saveMeta(); err != nil {
		t.Fatalf("save after repair: %v", err)
	}

	// Crash-equivalent restore: the durable state carries neither the
	// obligation nor the carrier — the window cannot strand one without the
	// other.
	restored := restartSkillSession(t, t.TempDir(), stateDir, s.id)
	if got := lifecycleObligations(restored); len(got) != 0 {
		t.Fatalf("restore recovered an obligation whose admission failed: %+v", got)
	}
	for _, state := range skillTurnStates(restored) {
		if len(state.Outcomes) != 0 || len(state.Obligations) != 0 {
			t.Fatalf("restore recovered a carrier whose obligation was lost: %+v", state)
		}
	}

	// A retry after the repair admits cleanly, and the restored session sees
	// the obligation with its carrier.
	if err := s.admitSkillActivationBatch(batch); err != nil {
		t.Fatalf("retry after repair: %v", err)
	}
	for _, turn := range currentHistory(t, s) {
		if turn.SkillState != nil && len(turn.Message.Content) > 0 && !turn.Message.Content[0].Machinery {
			t.Fatal("skill carrier must be marked as session machinery, not user-authored input")
		}
	}
	if got := lifecycleObligations(s); len(got) != 1 {
		t.Fatalf("retry admission obligations = %+v, want exactly one", got)
	}
	restored = restartSkillSession(t, t.TempDir(), stateDir, s.id)
	if got := lifecycleObligations(restored); len(got) != 1 {
		t.Fatalf("restored obligations = %+v, want exactly one", got)
	}
	carrierSeen := false
	for _, state := range skillTurnStates(restored) {
		if len(state.Obligations) == 1 {
			carrierSeen = true
		}
	}
	if !carrierSeen {
		t.Fatal("restored history lost the admitted carrier turn")
	}
}

// The steering input reaches the transcript, but its admission rolls back.
// Repair the store without admitting the selection or saving the session.
func failSteeringSkillAdmission(t *testing.T, s *Session) {
	t.Helper()
	repair := breakSessionMetaPath(t, s)
	if s.consumeSteeringMessage(steeringMessage{Text: "steer with a skill", SkillNames: []string{"opaque"}}) == steeringAppendFailed {
		t.Fatal("steering message was not durably consumed")
	}
	if got := lifecycleObligations(s); len(got) != 0 {
		t.Fatalf("failed admission left live obligations: %+v", got)
	}
	repair()
}

// TestSkillActivation_SteeringSelectionReconciledAfterAdmissionSaveFailure
// drives the exact production steering path (consumeSteeringMessage) with a
// skill selection while the metadata path is broken: the steering turn —
// carrying the typed input record with the prepared invocations — is durable,
// but admitSkillActivationBatch's save fails and rolls the obligation back.
// After the repair and a restart, restore must reconstruct the pending
// selection from the durable input record: exactly one obligation for the
// steering-route invocation, its carrier, and no duplication on a second
// restore.
func TestSkillActivation_SteeringSelectionReconciledAfterAdmissionSaveFailure(t *testing.T) {
	s, root, stateDir := newOpaqueSkillRestoreSession(t, "BODY_steering_reconcile")

	failSteeringSkillAdmission(t, s)
	// Persist the clean (obligation-free) snapshot a crash would have left.
	if err := s.saveMeta(); err != nil {
		t.Fatalf("save after repair: %v", err)
	}
	s.Close()

	restored := restartSkillSession(t, root, stateDir, s.Meta().ID)
	obligations := lifecycleObligations(restored)
	if len(obligations) != 1 {
		t.Fatalf("restored obligations = %+v, want exactly one reconciled from the durable steering input record", obligations)
	}
	obligation := obligations[0]
	if obligation.Identity.Name != "opaque" {
		t.Fatalf("reconciled obligation skill = %q, want opaque", obligation.Identity.Name)
	}
	if obligation.Route != "user_selection" {
		t.Fatalf("reconciled obligation route = %q, want user_selection", obligation.Route)
	}

	// The steering path is pinned explicitly: the restored history keeps the
	// steering turn whose typed input record carried the prepared invocation
	// the reconcile re-drove, under the same invocation identity.
	var steeringInput *schema.SkillInputRecord
	for _, state := range skillTurnStates(restored) {
		if state.Input != nil && len(state.Input.Names) == 1 && state.Input.Names[0] == "opaque" {
			steeringInput = state.Input
		}
	}
	if steeringInput == nil {
		t.Fatal("restored history lost the steering turn's typed skill input record")
	}
	if len(steeringInput.Prepared) != 1 || steeringInput.Prepared[0].InvocationID != obligation.InvocationID {
		t.Fatalf("prepared invocations = %+v, want the reconciled obligation %q", steeringInput.Prepared, obligation.InvocationID)
	}
	steeringTurnSeen := false
	for _, turn := range restored.history {
		if turn.Kind == schema.TurnSteering && turn.SkillState != nil && turn.SkillState.Input != nil &&
			len(turn.SkillState.Input.Prepared) == 1 && turn.SkillState.Input.Prepared[0].InvocationID == obligation.InvocationID {
			steeringTurnSeen = true
		}
	}
	if !steeringTurnSeen {
		t.Fatal("the prepared input record did not arrive on a steering turn")
	}

	// The reconciled admission published its carrier: the obligation is
	// deliverable at the next dispatch seam, not a phantom.
	carrierSeen := false
	for _, state := range skillTurnStates(restored) {
		for _, carried := range state.Obligations {
			if carried.InvocationID == obligation.InvocationID {
				carrierSeen = true
			}
		}
	}
	if !carrierSeen {
		t.Fatal("reconciled admission did not publish its carrier turn")
	}

	// Idempotency: a second restore sees the obligation and carrier already
	// durable and must not re-drive the admission.
	again := restartSkillSession(t, root, stateDir, s.Meta().ID)
	if got := lifecycleObligations(again); len(got) != 1 {
		t.Fatalf("second restore obligations = %+v, want exactly one (no duplicate reconciliation)", got)
	}
}

// TestSkillActivation_AdmittedSelectionIsNotReReconciled pins the coverage
// predicate: a selection whose admission succeeded leaves durable evidence
// (obligation, carrier), and a restore must not drive a second admission for
// the same invocation.
func TestSkillActivation_AdmittedSelectionIsNotReReconciled(t *testing.T) {
	t.Parallel()
	s, root, stateDir := newOpaqueSkillRestoreSession(t, "BODY_no_re_reconcile")

	if s.consumeSteeringMessage(steeringMessage{Text: "steer with a skill", SkillNames: []string{"opaque"}}) == steeringAppendFailed {
		t.Fatal("steering message was not durably consumed")
	}
	if got := lifecycleObligations(s); len(got) != 1 {
		t.Fatalf("admission obligations = %+v, want exactly one", got)
	}
	s.Close()

	meta, err := schema.LoadSessionMeta(stateDir, s.Meta().ID)
	if err != nil {
		t.Fatal(err)
	}
	restored := restoreSkillSession(t, root, stateDir, meta)
	defer restored.Close()
	if got := lifecycleObligations(restored); len(got) != 1 {
		t.Fatalf("restored obligations = %+v, want exactly one (the admission must not be re-driven)", got)
	}
	carriers := 0
	for _, state := range skillTurnStates(restored) {
		carriers += len(state.Obligations)
	}
	if carriers != 1 {
		t.Fatalf("restored carrier obligations = %d, want exactly one", carriers)
	}
}

// TestSkillActivation_FailedPreparationIsNotReDeliveredAtRestore pins the
// negative side of the reconcile contract: an input record whose preparation
// FAILED carries no Prepared invocations, which means "kept for correction,
// never re-delivered". Recovery must therefore re-drive nothing for it — a
// restore that reconciled it would deliver a selection the operator was told
// had failed and may have already corrected.
func TestSkillActivation_FailedPreparationIsNotReDeliveredAtRestore(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	stateDir := t.TempDir()
	s := newSession(t, withDir(root), withConfig(SessionConfig{StateDir: stateDir}))

	// No skill.md is written for this name, so preparation cannot resolve it.
	if s.consumeSteeringMessage(steeringMessage{Text: "steer with an unresolvable skill", SkillNames: []string{"no-such-skill"}}) == steeringAppendFailed {
		t.Fatal("steering message was not durably consumed")
	}
	states := skillTurnStates(s)
	if len(states) != 1 || states[0].Input == nil {
		t.Fatalf("steering turn skill states = %+v, want exactly one typed input record", states)
	}
	if len(states[0].Input.Prepared) != 0 {
		t.Fatalf("a failed preparation recorded %d prepared invocation(s), want none", len(states[0].Input.Prepared))
	}
	if got := lifecycleObligations(s); len(got) != 0 {
		t.Fatalf("obligations after a failed preparation = %+v, want none", got)
	}
	s.Close()

	// The source becomes available before the restart. A reconcile that
	// re-drove the failed preparation would therefore SUCCEED and deliver the
	// skill -- so this is what makes the assertion below discriminating rather
	// than a restatement of "the name is still missing".
	writeSkillMD(t, root, "no-such-skill", "---\nname: no-such-skill\ndescription: fixture\n---\nBODY_failed_preparation")

	meta, err := schema.LoadSessionMeta(stateDir, s.Meta().ID)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Skills == nil {
		t.Fatal("session metadata has no skill lifecycle snapshot")
	}
	if len(meta.Skills.Obligations) != 0 {
		t.Fatalf("persisted obligations %+v for a failed preparation, want none", meta.Skills.Obligations)
	}

	restored := restoreSkillSession(t, root, stateDir, meta)
	defer restored.Close()

	if got := lifecycleObligations(restored); len(got) != 0 {
		t.Fatalf("restored obligations = %+v, want none (a failed preparation must never be re-delivered)", got)
	}
	carriers := 0
	for _, state := range skillTurnStates(restored) {
		carriers += len(state.Obligations)
	}
	if carriers != 0 {
		t.Fatalf("restored carrier obligations = %d, want none", carriers)
	}
}

// TestSkillActivation_PreparedSelectionPinsRecordedSource pins the
// no-retargeting contract on the reconcile path: a durable prepared selection
// records the exact source its preparation resolved, and the restore-time
// re-drive adopts THAT source. When it is gone and a same-name replacement
// exists elsewhere, the re-drive fails visibly and the replacement is never
// activated.
func TestSkillActivation_PreparedSelectionPinsRecordedSource(t *testing.T) {
	root := t.TempDir()
	markGitRoot(t, root)
	source := writeSkillMD(t, root, "opaque", "---\nname: opaque\ndescription: fixture\n---\nBODY_pinned_source")
	stateDir := t.TempDir()
	s := newSession(t, withDir(root), withConfig(SessionConfig{StateDir: stateDir}))

	failSteeringSkillAdmission(t, s)
	// The recorded source is gone while a same-name replacement appears at a
	// different location: reconciliation must fail on the recorded source and
	// never adopt the replacement.
	writeSkillMD(t, filepath.Join(root, ".agents"), "opaque",
		"---\nname: opaque\ndescription: replacement\n---\nBODY_replacement_retarget")
	if err := os.Remove(source); err != nil {
		t.Fatalf("remove source: %v", err)
	}
	if err := s.saveMeta(); err != nil {
		t.Fatalf("save after repair: %v", err)
	}
	s.Close()

	meta, err := schema.LoadSessionMeta(stateDir, s.Meta().ID)
	if err != nil {
		t.Fatal(err)
	}
	restored := restoreSkillSession(t, root, stateDir, meta)
	defer restored.Close()

	if got := lifecycleObligations(restored); len(got) != 0 {
		t.Fatalf("reconciled obligations = %+v, want none: the recorded source is gone and a same-name replacement must never be adopted", got)
	}
	for _, state := range skillTurnStates(restored) {
		for _, carried := range state.Obligations {
			t.Fatalf("reconciled carrier obligation %+v, want none", carried)
		}
	}
	for _, state := range skillTurnStates(restored) {
		for _, outcome := range state.Outcomes {
			if outcome.Identity.Name == "opaque" && outcome.Status != "failed" {
				t.Fatalf("reconciled outcome = %+v, want no successful activation of the replacement", outcome)
			}
		}
	}
	if entry := lifecycleInventory(restored)["opaque"]; entry.Ordinary != nil {
		t.Fatalf("inventory recorded a retargeted activation: %+v", entry.Ordinary)
	}
}

// TestSkillActivation_LostSteeringAdmissionGatesNextDispatch pins the
// steering-admission gate: when a skill-bearing steering message's admission
// never reaches durable obligations, the selection is retained and the NEXT
// model request either carries its complete instructions or fails visibly. It
// is never dispatched without them.
func TestSkillActivation_LostSteeringAdmissionGatesNextDispatch(t *testing.T) {
	t.Run("a repaired metadata path admits the selection before the next request", func(t *testing.T) {
		body := "BODY_staged_gate"
		s, _, _ := newOpaqueSkillRestoreSession(t, body)

		failSteeringSkillAdmission(t, s)

		var rt events.RoundTimings
		prepared, err := s.prepareModelRequestWithError(context.Background(), 0, &rt)
		req := prepared.request
		if err != nil {
			t.Fatalf("prepareModelRequestWithError after repair: %v", err)
		}
		if got := lifecycleObligations(s); len(got) != 1 {
			t.Fatalf("obligations after the next request prepared = %+v, want the retained steering selection admitted", got)
		}
		found := false
		for _, env := range requestSkillEnvelopes(t, req) {
			if env.Doc.Name == "opaque" && strings.Contains(env.Doc.Instructions, body) {
				found = true
			}
		}
		if !found {
			t.Fatal("the dispatching request does not carry the steering selection's complete instructions")
		}
	})

	t.Run("a still-broken metadata path fails the request instead of omitting the selection", func(t *testing.T) {
		s, _, _ := newOpaqueSkillRestoreSession(t, "BODY_retryable_gate")

		repair := breakSessionMetaPath(t, s)
		if s.consumeSteeringMessage(steeringMessage{Text: "steer with a skill", SkillNames: []string{"opaque"}}) == steeringAppendFailed {
			t.Fatal("steering message was not durably consumed")
		}
		// The selection is still unadmitted. Preparing the next request must
		// either fail (the gate) or carry the instructions — dispatching
		// without them is exactly the silent omission this pins out.
		var rt events.RoundTimings
		prepared, err := s.prepareModelRequestWithError(context.Background(), 0, &rt)
		req := prepared.request
		if err == nil && len(requestSkillEnvelopes(t, req)) == 0 {
			t.Fatal("the request was prepared without the steering selection's instructions and without an error")
		}
		// The selection stays retryable: with the metadata path repaired, the
		// next request admits it and carries the complete instructions.
		repair()
		var rt2 events.RoundTimings
		prepared2, err2 := s.prepareModelRequestWithError(context.Background(), 0, &rt2)
		req2 := prepared2.request
		if err2 != nil {
			t.Fatalf("prepareModelRequestWithError after repair: %v", err2)
		}
		found := false
		for _, env := range requestSkillEnvelopes(t, req2) {
			if env.Doc.Name == "opaque" && strings.Contains(env.Doc.Instructions, "BODY_retryable_gate") {
				found = true
			}
		}
		if !found {
			t.Fatal("the retried selection was not admitted into the next request")
		}
		if got := lifecycleObligations(s); len(got) != 1 {
			t.Fatalf("obligations after the retried admission = %+v, want exactly one (no duplicate)", got)
		}
	})
}

// TestSkillActivation_RestoredSelectionAdmissionGatesNextDispatch pins the same
// gate on the restore path: when the restore-time reconciliation of a durable
// prepared selection cannot write its obligations, the restored session must
// retain the selection and gate the next request on it, exactly like a live
// steering admission. Discarding that error would leave the restored session
// building requests with the steering prose in history, no skill instructions
// and no error — the silent omission this contract exists to prevent.
func TestSkillActivation_RestoredSelectionAdmissionGatesNextDispatch(t *testing.T) {
	body := "BODY_restored_gate"
	s, root, stateDir := newOpaqueSkillRestoreSession(t, body)

	failSteeringSkillAdmission(t, s)
	if err := s.saveMeta(); err != nil {
		t.Fatalf("save after repair: %v", err)
	}
	s.Close()

	meta, err := schema.LoadSessionMeta(stateDir, s.Meta().ID)
	if err != nil {
		t.Fatal(err)
	}
	// The metadata store is read-only for the restore: the reconciliation can
	// read the durable prepared record but cannot persist an admission.
	restoreMeta := breakSessionMetaPath(t, s)
	defer restoreMeta()

	restored := restoreSkillSession(t, root, stateDir, meta)
	defer restored.Close()

	// Preparing a request while the store is still unwritable must not dispatch
	// the steering without its instructions: the retained selection makes it
	// fail visibly instead.
	var rt events.RoundTimings
	prepared, err := restored.prepareModelRequestWithError(context.Background(), 0, &rt)
	req := prepared.request
	if err == nil && len(requestSkillEnvelopes(t, req)) == 0 {
		t.Fatal("the restored session prepared a request without the selection's instructions and without an error")
	}
	if len(restored.skills.PendingAdmissions()) != 1 {
		t.Fatalf("pending admissions after the failed retry = %d, want the unadmitted restored selection retained for retry", len(restored.skills.PendingAdmissions()))
	}
	// With the store writable again the retry admits the selection and the next
	// request carries the complete instructions.
	restoreMeta()
	var rt2 events.RoundTimings
	prepared2, err2 := restored.prepareModelRequestWithError(context.Background(), 0, &rt2)
	req2 := prepared2.request
	if err2 != nil {
		t.Fatalf("prepareModelRequestWithError after repair: %v", err2)
	}
	found := false
	for _, env := range requestSkillEnvelopes(t, req2) {
		if env.Doc.Name == "opaque" && strings.Contains(env.Doc.Instructions, body) {
			found = true
		}
	}
	if !found {
		t.Fatal("the retried restored selection was not admitted into the next request")
	}
	if got := lifecycleObligations(restored); len(got) != 1 {
		t.Fatalf("obligations after the retried admission = %+v, want exactly one", got)
	}
}

// installedSkillRevision creates a real manifest and skill in a fixture-owned
// plugin store. The skill's directory may change independently of its name.
func installedSkillRevision(t *testing.T, store, revision, directory, controls, body string) (string, string) {
	t.Helper()
	root := filepath.Join(store, "cache", "market", "scope", revision)
	manifest := filepath.Join(root, ".claude-plugin")
	if err := os.MkdirAll(manifest, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(manifest, "plugin.json"), []byte(`{"name":"scope","version":"1.0.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "skills", directory)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(dir, "SKILL.md")
	if err := os.WriteFile(source, []byte("---\nname: alpha\ndescription: fixture-description\n"+controls+"---\n"+body), 0o644); err != nil {
		t.Fatal(err)
	}
	source, err := filepath.EvalSymlinks(source)
	if err != nil {
		t.Fatal(err)
	}
	return root, source
}

// installOldSkillPlugin installs the updated-plugin fixture's old alpha
// revision into store.
func installOldSkillPlugin(t *testing.T, store string) (string, string) {
	t.Helper()
	return installedSkillRevision(t, store, "old-revision", "alpha", "", "opaque-old")
}

func installedSkillCatalog(t *testing.T, root string) skill.Catalog {
	t.Helper()
	sources, diagnostics := plugin.SkillSources([]string{root})
	if len(diagnostics) != 0 {
		t.Fatalf("fixture discovery: %+v", diagnostics)
	}
	return skill.Discover(nil, skill.DiscoverOptions{Plugins: sources})
}

func pointInstalledSkill(t *testing.T, store, root string) {
	t.Helper()
	if err := plugins.SaveRegistry(filepath.Join(store, "installed_plugins.json"), plugins.Registry{
		Plugins: map[string][]plugins.InstallEntry{"scope@market": {{InstallPath: root, Enabled: true, Source: plugins.Source{Kind: plugins.SourceDirectory, Path: root}}}},
	}); err != nil {
		t.Fatal(err)
	}
}

// replaceInstalledSkillRevision installs a new revision of the fixture skill,
// points the registry at it, and removes the old revision unless keepOld is set.
func replaceInstalledSkillRevision(t *testing.T, store, oldRoot, directory, controls, body string, keepOld bool) (string, string) {
	t.Helper()
	root, source := installedSkillRevision(t, store, "new-revision", directory, controls, body)
	pointInstalledSkill(t, store, root)
	if !keepOld {
		if err := os.RemoveAll(oldRoot); err != nil {
			t.Fatal(err)
		}
	}
	return root, source
}

func TestSkillActivation_UpdatedPluginRevision(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, route string
		alias       bool
	}{
		{name: "user_slash", route: "user_slash"},
		{name: "model_tool", route: "model_tool"},
		{name: "symlink store", route: "user_slash", alias: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := t.TempDir()
			if tc.alias {
				alias := filepath.Join(t.TempDir(), "store-alias")
				if err := os.Symlink(store, alias); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
				store = alias
			}
			oldRoot, _ := installOldSkillPlugin(t, store)
			pointInstalledSkill(t, store, oldRoot)
			adapter := &fakeAdapter{name: "openai"}
			if tc.route == "model_tool" {
				adapter.appendSteps(func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(useSkillCall("skill-1", "scope:alpha"))
				})
			}
			adapter.appendSteps(func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("done-1", "done"))
			})
			client := llm.NewClient()
			client.Register(adapter)
			s, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{PluginDirs: []string{oldRoot}})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()

			_, newSource := replaceInstalledSkillRevision(t, store, oldRoot, "renamed-directory", "", "opaque-new", false)
			input := "opaque-input"
			if tc.route == "user_slash" {
				input = "/scope:alpha " + input
			}
			if _, err := s.ProcessInput(context.Background(), input, nil); err != nil {
				t.Fatal(err)
			}
			reqs := adapter.Requests()
			if len(reqs) == 0 {
				t.Fatal("no provider request")
			}
			requireSingleEnvelope(t, reqs[len(reqs)-1], "scope:alpha", "opaque-new", newSource)
			entry := s.Meta().Skills.Inventory["scope:alpha"].Ordinary
			if entry == nil || entry.Identity.Source != newSource || entry.Route != tc.route {
				t.Fatalf("activation = %+v", entry)
			}
		})
	}
}

func TestSkillActivation_UpdatedPluginGuards(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, route, controls, code string
		keepSource, continuation    bool
	}{
		{name: "current user restriction", route: "user_slash", controls: "user-invocable: false\n", code: "policy_denied"},
		{name: "authorization stays with source", route: "model_tool", controls: "disable-model-invocation: true\n", code: "policy_denied"},
		{name: "invalid current metadata", route: "user_selection", controls: "user-invocable: invalid\n", code: "invalid_metadata"},
		{name: "pinned continuation", route: "compaction_reload", continuation: true, code: "source_missing"},
		{name: "readable source stays pinned", route: "user_slash", keepSource: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := t.TempDir()
			oldRoot, _ := installOldSkillPlugin(t, store)
			s := newTestSession(t)
			s.skills.SetDiscovery(installedSkillCatalog(t, oldRoot), nil)
			descriptor, err := s.skills.Catalog().ResolveExact("scope:alpha")
			if err != nil {
				t.Fatal(err)
			}
			prior := activationRecord(descriptor, true)
			s.skills.Lifecycle().Inventory["scope:alpha"] = schema.SkillInventoryEntry{Ordinary: &prior}
			replaceInstalledSkillRevision(t, store, oldRoot, "renamed-directory", tc.controls, "opaque-new", tc.keepSource)
			invocation := skillstate.Invocation{Name: "scope:alpha", Route: tc.route}
			if tc.continuation {
				invocation.Source = &prior.Identity
			}
			batch, err := s.prepareSkillActivations(context.Background(), []skillstate.Invocation{invocation})
			if tc.code != "" {
				requireActivationError(t, err, tc.code)
			} else if err != nil || len(batch.Items) != 1 || batch.Items[0].Loaded.Body != "opaque-old" {
				t.Fatalf("readable original source: batch=%+v err=%v", batch, err)
			}
			if got := s.Meta().Skills.Inventory["scope:alpha"].Ordinary; !reflect.DeepEqual(got, &prior) {
				t.Fatalf("preparation changed prior authorization: %+v", got)
			}
		})
	}
}

func TestSkillActivation_UpdatedPluginUnavailable(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"removed skill", "renamed skill", "renamed plugin", "removed install", "unreadable original", "unrelated broken hooks"} {
		t.Run(change, func(t *testing.T) {
			store := t.TempDir()
			oldRoot, oldSource := installOldSkillPlugin(t, store)
			s := newTestSession(t)
			s.skills.SetDiscovery(installedSkillCatalog(t, oldRoot), nil)
			newRoot, newSource := replaceInstalledSkillRevision(t, store, oldRoot, "alpha", "", "opaque-new", false)
			var err error
			switch change {
			case "removed skill":
				err = os.Remove(newSource)
			case "renamed skill":
				err = os.WriteFile(newSource, []byte("---\nname: beta\ndescription: fixture\n---\nopaque-other"), 0o644)
			case "renamed plugin":
				err = os.WriteFile(filepath.Join(newRoot, ".claude-plugin", "plugin.json"), []byte(`{"name":"other"}`), 0o644)
			case "removed install":
				err = os.Remove(filepath.Join(store, "installed_plugins.json"))
			case "unreadable original":
				// A directory in place of the original file is an I/O error,
				// not a collected revision eligible for recovery.
				err = os.MkdirAll(oldSource, 0o755)
			case "unrelated broken hooks":
				if err := os.MkdirAll(filepath.Join(newRoot, "hooks"), 0o755); err != nil {
					t.Fatal(err)
				}
				err = os.WriteFile(filepath.Join(newRoot, "hooks", "hooks.json"), []byte("{"), 0o644)
			}
			if err != nil {
				t.Fatal(err)
			}
			batch, err := s.prepareSkillActivations(context.Background(), []skillstate.Invocation{{Name: "alpha", Route: "user_selection"}})
			if change == "unrelated broken hooks" {
				if err != nil || len(batch.Items) != 1 || batch.Items[0].Loaded.Descriptor.Meta.SkillFile != newSource {
					t.Fatalf("skill-only recovery: batch=%+v err=%v", batch, err)
				}
			} else {
				requireActivationError(t, err, "source_missing")
			}
		})
	}
}
