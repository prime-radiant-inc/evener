package main

import (
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpbridge"
)

// TestACPFaultFallbackKeepsNativeReceipts pins the worker's post-fault
// receipt answer. A journal fault installs receiptsExcept, which drops only the
// turn that crossed the failed boundary; the native human-surface receipts in
// mutations/<id>.json are a different store and must still be answered.
func TestACPFaultFallbackKeepsNativeReceipts(t *testing.T) {
	stateDir, cwd := t.TempDir(), t.TempDir()
	id := identifier.MustNewSessionID()
	store, err := acpbridge.Open(stateDir, id, "fixture", cwd)
	if err != nil {
		t.Fatalf("open ACP journal: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	done, _, err := store.Begin("turn-done", "done", []byte(`{"text":"done"}`))
	if err != nil {
		t.Fatalf("journal a confirmed turn: %v", err)
	}
	if err := store.Finish(done.TurnID, acpbridge.StatusCompleted, ""); err != nil {
		t.Fatalf("settle the confirmed turn: %v", err)
	}
	failed, _, err := store.Begin("turn-failed", "failed", []byte(`{"text":"failed"}`))
	if err != nil {
		t.Fatalf("journal the failing turn: %v", err)
	}
	if err := store.Finish(failed.TurnID, acpbridge.StatusFailed, "fixture failure"); err != nil {
		t.Fatalf("settle the failing turn: %v", err)
	}

	headless, err := agent.NewHeadlessClientMutationStore(stateDir, id, agent.HeadlessClientMutationConfig{
		NoSteering: true,
		UpdateMeta: func(mutate func(*schema.SessionMeta)) error {
			// The headless store journals the human receipt in
			// mutations/<id>.json; no metadata projection is needed here.
			return nil
		},
	})
	if err != nil {
		t.Fatalf("open the native mutation snapshot: %v", err)
	}
	if _, err := headless.SetHumanNote("note-receipt", "saved"); err != nil {
		t.Fatalf("journal the native human receipt: %v", err)
	}

	w := &acpWorker{id: id, stateDir: stateDir, profile: "fixture"}
	keys := []string{"turn-done", "turn-failed", "note-receipt"}
	receipts := w.receiptsExcept(failed.TurnID, "")(keys)
	byID := make(map[string]appwire.MutationReceipt, len(receipts))
	for _, receipt := range receipts {
		byID[receipt.ClientMutationID] = receipt
	}
	if _, ok := byID["turn-failed"]; ok {
		t.Fatalf("fault fallback receipts %+v kept the failed turn %q", receipts, failed.TurnID)
	}
	if got, ok := byID["turn-done"]; !ok || got.ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("fault fallback receipts %+v dropped the confirmed turn", receipts)
	}
	if got, ok := byID["note-receipt"]; !ok || got.ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("fault fallback receipts %+v dropped the native human receipt", receipts)
	}
}
