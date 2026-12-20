//go:build unix

package main

import (
	"context"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/acpbridge"
)

// TestACPWorkerStartReplaysAKnownMutationDuringShutdown pins the worker's
// shutdown fence against replays: a mutation admitted before the shutdown
// answers its recorded receipt, while an unseen one is refused with the typed
// shutting_down code instead of racing the drain.
func TestACPWorkerStartReplaysAKnownMutationDuringShutdown(t *testing.T) {
	stateDir, sessionID := t.TempDir(), "s-replay-fence"
	store, err := acpbridge.Open(stateDir, sessionID, "fixture", t.TempDir())
	if err != nil {
		t.Fatalf("open the session archive: %v", err)
	}
	defer func() { _ = store.Close() }()
	input, err := agent.NewHeadlessClientMutationStore(stateDir, sessionID, agent.HeadlessClientMutationConfig{NoSteering: true, UpdateMeta: store.UpdateMeta})
	if err != nil {
		t.Fatalf("open the input journal: %v", err)
	}
	items := []appwire.InputItem{{Type: "text", Text: "replay me"}}
	accepted, err := input.AcceptTurnStart(appwire.TurnStartParams{ClientMutationID: "replay-id", Input: items}, schema.SessionActor{Kind: "human"}, false)
	if err != nil {
		t.Fatalf("admit the recorded turn: %v", err)
	}
	claim, ok, err := input.ClaimNextTurn()
	if err != nil || !ok {
		t.Fatalf("claim the recorded turn: ok=%t err=%v", ok, err)
	}
	if err := input.IncorporateClaim(claim); err != nil {
		t.Fatalf("incorporate the recorded turn: %v", err)
	}
	if err := input.CompleteTurn(claim, "terminal"); err != nil {
		t.Fatalf("settle the recorded turn: %v", err)
	}

	w := &acpWorker{ctx: context.Background(), id: sessionID, stateDir: stateDir, store: store, input: input, profile: "fixture"}
	w.shuttingDown.Store(true)
	got, err := w.start(appwire.TurnStartParams{ClientMutationID: "replay-id", Input: items})
	if err != nil {
		t.Fatalf("replay a turn admitted before the shutdown: %v", err)
	}
	if got.Turn.ID != accepted.Turn.ID {
		t.Fatalf("replayed turn = %q, want the recorded %q", got.Turn.ID, accepted.Turn.ID)
	}

	if _, err := w.start(appwire.TurnStartParams{ClientMutationID: "unseen-id", Input: items}); delegationRefusalInfo(err) != string(acpDelegationShuttingDown) {
		t.Fatalf("unseen turn during shutdown refused with %q (%v), want %q", delegationRefusalInfo(err), err, acpDelegationShuttingDown)
	}
}
