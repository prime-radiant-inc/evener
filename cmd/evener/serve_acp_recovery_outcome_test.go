//go:build unix

package main

import (
	"context"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/acpbridge"
)

// A recovery outcome persisted before a crash mid-write replays on the next
// open; an already-written user row is not duplicated, and the outcome is
// acknowledged only after the completion row lands.
func TestACPWorkerRecoveryReplaysOutcomeWithoutDuplicatingRecordedUserRow(t *testing.T) {
	stateDir, sessionID, cwd := t.TempDir(), "s-recovery-outcome", t.TempDir()
	store, err := acpbridge.Open(stateDir, sessionID, "fixture", cwd)
	if err != nil {
		t.Fatalf("open archive: %v", err)
	}
	defer func() { _ = store.Close() }()
	input, err := agent.NewHeadlessClientMutationStore(stateDir, sessionID, agent.HeadlessClientMutationConfig{UpdateMeta: store.UpdateMeta})
	if err != nil {
		t.Fatalf("open input journal: %v", err)
	}
	if _, err := input.AcceptTurnStart(appwire.TurnStartParams{
		ClientMutationID: "recover-start", Input: []appwire.InputItem{{Type: "text", Text: "recovered text"}},
	}, schema.SessionActor{Kind: "human"}, false); err != nil {
		t.Fatalf("accept start: %v", err)
	}
	claim, ok, err := input.ClaimNextTurn(false)
	if err != nil || !ok {
		t.Fatalf("claim: %+v ok=%t err=%v", claim, ok, err)
	}
	first, err := input.RecoverTranscribed(agent.HeadlessTranscriptIndex{
		Turns: map[string]agent.HeadlessTranscriptTurn{}, Completions: map[string]agent.HeadlessCompletion{},
	})
	if err != nil || len(first.Outcomes) != 1 {
		t.Fatalf("persist recovery outcome: %+v err=%v", first, err)
	}
	// Simulate a crash after the user row write and before the completion row
	// and acknowledgement.
	if err := store.BeginPromptTurn(claim.TurnID); err != nil {
		t.Fatalf("begin prompt turn: %v", err)
	}
	row := agent.HeadlessUserInputTurn("recover-start", claim.TurnID, "recovered text", acpHumanActor())
	if err := store.RecordPromptTurn(row); err != nil {
		t.Fatalf("record user row: %v", err)
	}

	if err := store.Close(); err != nil {
		t.Fatalf("close archive before recovery: %v", err)
	}
	reopened, err := acpbridge.Open(stateDir, sessionID, "fixture", cwd)
	if err != nil {
		t.Fatalf("reopen archive: %v", err)
	}
	var recoveryRecords []transcript.Record
	reopened.SetHistoryHooks(func(r transcript.Record) {
		recoveryRecords = append(recoveryRecords, r)
	}, func(int64, *appwire.ConversationProvenanceState) {})
	reopenedInput, err := agent.NewHeadlessClientMutationStore(stateDir, sessionID, agent.HeadlessClientMutationConfig{UpdateMeta: reopened.UpdateMeta})
	if err != nil {
		t.Fatalf("reopen input journal: %v", err)
	}
	w := &acpWorker{ctx: context.Background(), id: sessionID, stateDir: stateDir, store: reopened, input: reopenedInput, profile: "fixture"}
	if err := w.recoverInputs(); err != nil {
		t.Fatalf("recoverInputs: %v", err)
	}
	userRows, completions := 0, 0
	for _, record := range recoveryRecords {
		switch record.Turn.Kind {
		case schema.TurnUserInput:
			userRows++
		case schema.TurnCompletion:
			completions++
		}
	}
	if userRows != 0 || completions != 1 {
		t.Fatalf("recovery records = %d user, %d completion; want 0 user and 1 completion", userRows, completions)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("close reopened archive: %v", err)
	}
	freshStore, err := acpbridge.Open(stateDir, sessionID, "fixture", cwd)
	if err != nil {
		t.Fatalf("open fresh archive: %v", err)
	}
	defer func() { _ = freshStore.Close() }()
	fresh := freshStore.TranscriptMutationIndex()
	if _, completed := fresh.Completions[claim.TurnID]; !completed {
		t.Fatal("recovery did not close the interrupted turn")
	}
	if mark, ok := fresh.Turns["recover-start"]; !ok || !mark.User {
		t.Fatalf("recovered user turn mark = %+v ok=%t", mark, ok)
	}
	second, err := reopenedInput.RecoverTranscribed(agent.HeadlessTranscriptIndex{
		Turns: map[string]agent.HeadlessTranscriptTurn{}, Completions: map[string]agent.HeadlessCompletion{},
	})
	if err != nil {
		t.Fatalf("second recovery: %v", err)
	}
	if len(second.Outcomes) != 0 {
		t.Fatalf("acknowledged recovery outcome replayed: %+v", second.Outcomes)
	}
}
