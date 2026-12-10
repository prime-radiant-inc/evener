//go:build unix

package main

import (
	"context"
	"encoding/json"
	"testing"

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
	input := []appwire.InputItem{{Type: "text", Text: "replay me"}}
	payload, err := json.Marshal(input)
	if err != nil {
		t.Fatalf("encode the input items: %v", err)
	}
	receipt, fresh, err := store.Begin("replay-id", "replay me", payload)
	if err != nil || !fresh {
		t.Fatalf("admit the recorded turn: fresh=%v err=%v", fresh, err)
	}
	if err := store.Finish(receipt.TurnID, acpbridge.StatusCompleted, ""); err != nil {
		t.Fatalf("settle the recorded turn: %v", err)
	}

	w := &acpWorker{ctx: context.Background(), id: sessionID, stateDir: stateDir, store: store, profile: "fixture"}
	w.shuttingDown.Store(true)
	got, err := w.start(appwire.TurnStartParams{ClientMutationID: "replay-id", Input: input})
	if err != nil {
		t.Fatalf("replay a turn admitted before the shutdown: %v", err)
	}
	if got.Turn.ID != receipt.TurnID {
		t.Fatalf("replayed turn = %q, want the recorded %q", got.Turn.ID, receipt.TurnID)
	}

	if _, err := w.start(appwire.TurnStartParams{ClientMutationID: "unseen-id", Input: input}); delegationRefusalInfo(err) != string(acpDelegationShuttingDown) {
		t.Fatalf("unseen turn during shutdown refused with %q (%v), want %q", delegationRefusalInfo(err), err, acpDelegationShuttingDown)
	}
}
