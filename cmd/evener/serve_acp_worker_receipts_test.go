package main

import (
	"os"
	"path/filepath"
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

// TestACPUnreadableMetaRefusesHeadlessMutation pins the seam's honesty: when
// the session meta cannot be read, the headless verbs refuse with a typed
// failure and leave the mutation retryable, instead of journaling a success
// the metadata does not hold.
func TestACPUnreadableMetaRefusesHeadlessMutation(t *testing.T) {
	stateDir, cwd := t.TempDir(), t.TempDir()
	id := identifier.MustNewSessionID()
	store, err := acpbridge.Open(stateDir, id, "fixture", cwd)
	if err != nil {
		t.Fatalf("open ACP journal: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	metaPath := schema.SessionMetaPath(stateDir, id)
	if err := os.MkdirAll(filepath.Dir(metaPath), 0o755); err != nil {
		t.Fatalf("create the meta directory: %v", err)
	}
	if err := os.WriteFile(metaPath, []byte("{undecodable"), 0o644); err != nil {
		t.Fatalf("corrupt the session meta: %v", err)
	}

	headless, err := agent.NewHeadlessClientMutationStore(stateDir, id, agent.HeadlessClientMutationConfig{
		NoSteering: true,
		UpdateMeta: store.UpdateMeta,
	})
	if err != nil {
		t.Fatalf("open the headless store: %v", err)
	}
	if _, err := headless.SetHumanNote("unreadable-meta", "note"); err == nil {
		t.Fatalf("notes/human/set against unreadable meta = success, want a typed failure")
	}
	receipts, err := agent.ReadPersistedClientMutationStatus(stateDir, id, []string{"unreadable-meta"})
	if err != nil || len(receipts) != 0 {
		t.Fatalf("receipts after the refusal = %v err=%v, want none applied so the retry still owns it", receipts, err)
	}
}

// TestACPFaultFallbackDegradesWhenNativeSnapshotUnreadable pins the fallback's
// degraded answer: a native mutation snapshot that cannot be decoded must not
// discard the acp.json turn receipts the caller can still rely on.
func TestACPFaultFallbackDegradesWhenNativeSnapshotUnreadable(t *testing.T) {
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
	headless, err := agent.NewHeadlessClientMutationStore(stateDir, id, agent.HeadlessClientMutationConfig{
		NoSteering: true,
		UpdateMeta: func(mutate func(*schema.SessionMeta)) error {
			return nil
		},
	})
	if err != nil {
		t.Fatalf("open the native mutation snapshot: %v", err)
	}
	if _, err := headless.SetHumanNote("note-receipt", "saved"); err != nil {
		t.Fatalf("journal the native human receipt: %v", err)
	}
	// Corrupt the native snapshot the receipt reader decodes.
	nativePath := filepath.Join(stateDir, "mutations", id+".json")
	if err := os.MkdirAll(filepath.Dir(nativePath), 0o755); err != nil {
		t.Fatalf("create the mutations directory: %v", err)
	}
	if err := os.WriteFile(nativePath, []byte("{undecodable"), 0o644); err != nil {
		t.Fatalf("corrupt the native mutation snapshot: %v", err)
	}

	w := &acpWorker{id: id, stateDir: stateDir, profile: "fixture"}
	receipts := w.receiptsExcept("", "")([]string{"turn-done", "note-receipt"})
	var answered bool
	for _, receipt := range receipts {
		if receipt.ClientMutationID == "turn-done" {
			answered = true
		}
		if receipt.ClientMutationID == "note-receipt" {
			t.Fatalf("degraded receipts %+v answered the unreadable native store's receipt", receipts)
		}
	}
	if !answered {
		t.Fatalf("degraded receipts %+v dropped the acp.json turn receipt along with the unreadable native snapshot", receipts)
	}
}
