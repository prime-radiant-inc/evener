package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/plugins"
	"primeradiant.com/evener/llm"
)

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
