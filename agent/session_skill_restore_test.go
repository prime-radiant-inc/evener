package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/identifier"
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
	if err := json.Unmarshal([]byte(skillActivationSnapshotFixture), &s.skillLifecycle); err != nil {
		t.Fatal(err)
	}
	s.pinnedNoteText = "opaque-note"
	s.pinnedNoteGen = 31 // Existing note generation, not stale lifecycle gen 19, wins.
	snapshot := s.Meta()
	snapshot.Skills.Inventory["scope:alpha"].Ordinary.Identity.Source = "mutated-ordinary"
	snapshot.Skills.Inventory["scope:alpha"].Preload.Source = "mutated-preload"
	snapshot.Skills.Obligations[0].Identity.Source = "mutated-obligation"
	delete(snapshot.Skills.Inventory, "scope:alpha")
	if s.skillLifecycle.Inventory["scope:alpha"].Ordinary.Identity.Source != "/fixture/alpha/SKILL.md" || s.skillLifecycle.Inventory["scope:alpha"].Preload.Source != "/fixture/frozen/SKILL.md" || s.skillLifecycle.Obligations[0].Identity.Source != "/fixture/alpha/SKILL.md" {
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
	if restored.skillLifecycle.Inventory["scope:alpha"].Ordinary.Controls.UserInvocable || restored.skillLifecycle.Inventory["scope:alpha"].Preload.Source != "/fixture/frozen/SKILL.md" || restored.skillLifecycle.Obligations[0].InvocationID != "inv-1" {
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
	if s.skillLifecycle.Inventory == nil || len(s.skillLifecycle.Inventory) != 0 || len(s.skillLifecycle.Obligations) != 0 || s.pinnedNoteGen != 0 {
		t.Fatalf("legacy state inferred: %+v gen=%d", s.skillLifecycle, s.pinnedNoteGen)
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
	stateDir := t.TempDir()
	s := newSession(t, withConfig(SessionConfig{StateDir: stateDir}))
	id := s.Meta().ID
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
	stateDir := t.TempDir()
	s := newSession(t, withConfig(SessionConfig{StateDir: stateDir}))
	id := s.Meta().ID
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
	restored := restoreSkillSession(t, t.TempDir(), t.TempDir(), meta)
	t.Cleanup(func() { restored.Close() })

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
	lifecycle := restored.skillLifecycle.Clone()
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
	restored := restoreSkillSession(t, t.TempDir(), t.TempDir(), meta)
	t.Cleanup(func() { restored.Close() })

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
	stateDir := t.TempDir()
	s := newSession(t, withConfig(SessionConfig{StateDir: stateDir}))
	id := s.Meta().ID
	s.skillLifecycle.Inventory["scope:probe"] = schema.SkillInventoryEntry{Ordinary: &schema.OrdinarySkillActivation{Description: "opaque-probe"}}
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
	root := t.TempDir()
	stateDir := t.TempDir()
	writeSkillMD(t, root, "opaque", "---\nname: opaque\ndescription: fixture\n---\nBODY_window_retry")
	s := newSession(t, withDir(root), withConfig(SessionConfig{StateDir: stateDir}))
	seedNumberedSessionHistory(t, s, 12)
	plantOrdinaryRecord(t, s, root, "opaque", true)

	// The window artifact exactly as the live claim plus a routine metadata save
	// would persist it: the claimed slot and its coalesced handoff, and no
	// receipt anywhere in the transcript.
	s.mu.Lock()
	revision := s.skillLifecycle.Revision
	s.skillLifecycle.PendingCompaction = &schema.SkillCompactionOperation{
		Generation:    1,
		Origin:        skillstate.OriginForced,
		Phase:         "published",
		PublicationID: "pub-window-no-receipt",
		Selection:     opaqueReloadSelection(),
	}
	s.skillLifecycle.PendingHandoffs = []schema.SkillCompactionReceipt{{
		Revision:  revision + 1,
		SessionID: s.id,
		Phase:     "published",
		Operation: *s.skillLifecycle.PendingCompaction,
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
	restored := restoreSkillSession(t, t.TempDir(), t.TempDir(), meta)
	t.Cleanup(func() { restored.Close() })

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
