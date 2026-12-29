//go:build unix

package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	acp "github.com/coder/acp-go-sdk"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/acpclient"
)

func TestACPWorkerReplaysLegacyACPStartAndStopReceipts(t *testing.T) {
	stateDir, sessionID, cwd := t.TempDir(), "s-legacy-replay", t.TempDir()
	store, err := acpbridge.Open(stateDir, sessionID, "fixture", cwd)
	if err != nil {
		t.Fatalf("open archive: %v", err)
	}
	defer func() { _ = store.Close() }()
	input, err := agent.NewHeadlessClientMutationStore(stateDir, sessionID, agent.HeadlessClientMutationConfig{UpdateMeta: store.UpdateMeta})
	if err != nil {
		t.Fatalf("open input journal: %v", err)
	}
	items := []appwire.InputItem{{Type: "text", Text: "legacy text"}}
	receipt, _, err := store.Begin("legacy-start", "legacy text", []byte(`[{"type":"text","text":"legacy text"}]`))
	if err != nil {
		t.Fatalf("record legacy start: %v", err)
	}
	stopReceipt, _, err := store.Interrupt("legacy-stop", receipt.TurnID)
	if err != nil {
		t.Fatalf("record legacy stop: %v", err)
	}
	w := &acpWorker{ctx: context.Background(), id: sessionID, stateDir: stateDir, store: store, input: input, profile: "fixture"}
	w.shuttingDown.Store(true)
	replayed, err := w.start(appwire.TurnStartParams{ClientMutationID: "legacy-start", Input: items})
	if err != nil {
		t.Fatalf("replay legacy start: %v", err)
	}
	if replayed.Turn.ID != receipt.TurnID || replayed.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("legacy start replay = %+v, want turn %s replayed", replayed, receipt.TurnID)
	}
	if _, err := w.start(appwire.TurnStartParams{ClientMutationID: "legacy-start", Input: []appwire.InputItem{{Type: "text", Text: "different"}}}); err == nil {
		t.Fatal("legacy start replay accepted a different payload")
	}
	interrupted, err := w.interrupt(context.Background(), appwire.TurnInterruptParams{ClientMutationID: "legacy-stop"})
	if err != nil {
		t.Fatalf("replay legacy stop: %v", err)
	}
	if interrupted.Receipt.Disposition != appwire.MutationDispositionReplayed || interrupted.Receipt.TurnID != stopReceipt.TurnID {
		t.Fatalf("legacy stop replay = %+v, want turn %s replayed", interrupted, stopReceipt.TurnID)
	}
	if receipts := input.MutationStatus([]string{"legacy-start", "legacy-stop"}); len(receipts) != 0 {
		t.Fatalf("legacy retries entered the shared journal: %+v", receipts)
	}
}

// TestACPWorkerCancelQueuedKeepsShutdownFence pins the shutdown fence over
// queue-only mutation: an admitted removal replays while the owner shuts down,
// while an unseen one is refused without touching the queue.
func TestACPWorkerCancelQueuedKeepsShutdownFence(t *testing.T) {
	w := newTestACPWorker(t)
	w.child = new(acpclient.Session)
	w.active = &acpRun{id: "busy"}
	for _, id := range []string{"queue-1", "queue-2"} {
		if _, err := w.queue(appwire.TurnQueueParams{
			ClientMutationID: id,
			Input:            []appwire.InputItem{{Type: "text", Text: id}},
		}); err != nil {
			t.Fatalf("queue %s: %v", id, err)
		}
	}
	queue, _ := w.input.QueueProjection()
	if len(queue.IDs) != 2 {
		t.Fatalf("seeded queue ids = %v, want 2 entries", queue.IDs)
	}
	params := appwire.TurnCancelQueuedParams{ClientMutationID: "cancel-known", Index: 0, ExpectedEntryID: queue.IDs[0]}
	applied, err := w.cancelQueued(params)
	if err != nil || applied.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("cancel before shutdown: %+v %v", applied, err)
	}
	w.shuttingDown.Store(true)
	replayed, err := w.cancelQueued(params)
	if err != nil || replayed.Receipt.Disposition != appwire.MutationDispositionReplayed || replayed.RemovedText != applied.RemovedText {
		t.Fatalf("cancel replay during shutdown: %+v %v", replayed, err)
	}
	if _, err := w.cancelQueued(appwire.TurnCancelQueuedParams{
		ClientMutationID: "cancel-unseen", Index: 0, ExpectedEntryID: queue.IDs[1],
	}); delegationRefusalInfo(err) != string(acpDelegationShuttingDown) {
		t.Fatalf("unseen cancel during shutdown refused with %q (%v), want %q", delegationRefusalInfo(err), err, acpDelegationShuttingDown)
	}
	if remaining, _ := w.input.QueueProjection(); len(remaining.IDs) != 1 || remaining.IDs[0] != queue.IDs[1] {
		t.Fatalf("queue after shutdown refusals = %v, want only %s", remaining.IDs, queue.IDs[1])
	}
}

func TestACPWorkerJournalOpenErrorKeepsHarnessRetryable(t *testing.T) {
	stateDir, sessionID, cwd := t.TempDir(), "s-open-retry", t.TempDir()
	store, err := acpbridge.Open(stateDir, sessionID, "fixture", cwd)
	if err != nil {
		t.Fatalf("open archive: %v", err)
	}
	defer func() { _ = store.Close() }()
	journal := filepath.Join(stateDir, "mutations", sessionID+".json")
	if err := os.MkdirAll(filepath.Dir(journal), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(journal, []byte("not json"), 0600); err != nil {
		t.Fatal(err)
	}
	w := &acpWorker{ctx: context.Background(), id: sessionID, stateDir: stateDir, store: store, profile: "fixture", child: new(acpclient.Session), active: &acpRun{}}
	params := appwire.TurnStartParams{
		ClientMutationID: "retry-start", Input: []appwire.InputItem{{Type: "text", Text: "retry me"}},
	}
	if _, err := w.start(params); err == nil {
		t.Fatal("start succeeded against an unreadable input journal")
	}
	if w.dead || w.store.Fault() != nil || w.input != nil {
		t.Fatalf("journal open error retired healthy harness: dead=%t fault=%v input=%v", w.dead, w.store.Fault(), w.input)
	}
	if err := os.Remove(journal); err != nil {
		t.Fatal(err)
	}
	if _, err := w.start(params); err != nil {
		t.Fatalf("start after journal repair: %v", err)
	}
	if w.input == nil {
		t.Fatal("journal did not open on retry after repair")
	}
}

func TestACPWorkerKeepsTurnRecoverableWhenTranscriptCompletionFails(t *testing.T) {
	stateDir, sessionID, cwd := t.TempDir(), "s-completion-fail", t.TempDir()
	store, err := acpbridge.Open(stateDir, sessionID, "fixture", cwd)
	if err != nil {
		t.Fatalf("open archive: %v", err)
	}
	input, err := agent.NewHeadlessClientMutationStore(stateDir, sessionID, agent.HeadlessClientMutationConfig{UpdateMeta: store.UpdateMeta})
	if err != nil {
		t.Fatalf("open input journal: %v", err)
	}
	if _, err := input.AcceptTurnStart(appwire.TurnStartParams{
		ClientMutationID: "start-fail", Input: []appwire.InputItem{{Type: "text", Text: "finish"}},
	}, acpHumanActor(), false); err != nil {
		t.Fatal(err)
	}
	claim, ok, err := input.ClaimNextTurn(false)
	if err != nil || !ok {
		t.Fatalf("claim = %+v ok=%t err=%v", claim, ok, err)
	}
	if err := input.IncorporateClaim(claim); err != nil {
		t.Fatal(err)
	}
	if err := store.BeginPromptTurn(claim.TurnID); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordPromptTurn(agent.HeadlessUserInputTurn("start-fail", claim.TurnID, "finish", acpHumanActor())); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	w := &acpWorker{ctx: context.Background(), id: sessionID, stateDir: stateDir, store: store, input: input, profile: "fixture"}
	run := &acpRun{
		id: claim.TurnID, claim: claim,
		updates: newACPUpdates(claim.TurnID, func(events.SessionEvent) {}, store.Append),
		done:    make(chan struct{}),
	}
	w.mu.Lock()
	w.settleLocked(run, acpclient.PromptResult{Reason: acp.StopReasonEndTurn})
	w.mu.Unlock()
	if w.input == nil || len(w.input.MutationStatus([]string{"start-fail"})) == 0 {
		// The execution may be terminal only if CompleteTurn ran; check the
		// pending record survived for recovery.
		if _, pending := lookupInputPendingForTest(t, stateDir, sessionID, "start-fail"); !pending {
			t.Fatal("settlement removed the input execution after a transcript completion failure")
		}
	}
	reopenedInput, err := agent.NewHeadlessClientMutationStore(stateDir, sessionID, agent.HeadlessClientMutationConfig{UpdateMeta: store.UpdateMeta})
	if err != nil {
		t.Fatalf("reopen input journal: %v", err)
	}
	recovery, err := reopenedInput.RecoverTranscribed(agent.HeadlessTranscriptIndex{
		Turns: map[string]agent.HeadlessTranscriptTurn{
			"start-fail": {TurnID: claim.TurnID, User: true},
		},
		Completions: map[string]agent.HeadlessCompletion{},
	})
	if err != nil {
		t.Fatalf("RecoverTranscribed: %v", err)
	}
	if len(recovery.Outcomes) != 1 || recovery.Outcomes[0].TurnID != claim.TurnID || recovery.Outcomes[0].Status != "uncertain" {
		t.Fatalf("recovery outcomes = %+v, want the unclosed turn recovered", recovery.Outcomes)
	}
}

// lookupInputPendingForTest checks the durable journal for a pending record by
// replaying the snapshot through the recovery index (which reports pending
// turns as outcomes or leaves them absent).
func lookupInputPendingForTest(t *testing.T, stateDir, sessionID, clientMutationID string) (agent.HeadlessRecoveredOutcome, bool) {
	t.Helper()
	store, err := agent.NewHeadlessClientMutationStore(stateDir, sessionID, agent.HeadlessClientMutationConfig{})
	if err != nil {
		t.Fatalf("open input journal oracle: %v", err)
	}
	recovery, err := store.RecoverTranscribed(agent.HeadlessTranscriptIndex{
		Turns:       map[string]agent.HeadlessTranscriptTurn{},
		Completions: map[string]agent.HeadlessCompletion{},
	})
	if err != nil {
		t.Fatalf("oracle recover: %v", err)
	}
	for _, outcome := range recovery.Outcomes {
		if outcome.ClientMutationID == clientMutationID {
			return outcome, true
		}
	}
	return agent.HeadlessRecoveredOutcome{}, false
}
