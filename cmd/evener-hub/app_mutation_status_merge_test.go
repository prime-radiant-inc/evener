package hub

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/rendezvous"
)

// writeReflectedHumanNoteSnapshot lays down the native client-mutation snapshot
// a headless ACP human-note mutation leaves behind: one applied journal record
// whose projection is reflected, and no pending steering (the ACP worker has no
// native steering loop to consume it). It uses the engine's persisted shape;
// the direct ReadPersistedClientMutationStatus assertion in the merge test
// proves the runtime decodes these bytes.
func writeReflectedHumanNoteSnapshot(t *testing.T, stateDir, sessionID, clientMutationID, note string) {
	t.Helper()
	payload := fmt.Sprintf(`{"Note":%q}`, note)
	sum := sha256.Sum256([]byte(payload))
	snapshot := map[string]any{
		"version":        1,
		"session_id":     sessionID,
		"human_note":     note,
		"accepted_turns": 0,
		"journal": map[string]any{
			clientMutationID: map[string]any{
				"client_mutation_id": clientMutationID,
				"method":             "notes/human/set",
				"payload":            json.RawMessage(payload),
				"payload_hash":       hex.EncodeToString(sum[:]),
				"operation_state":    "applied",
				"execution_state":    "accepted",
				"projection_state":   "reflected",
				"attempt_generation": 1,
			},
		},
		"input_queue":               []any{},
		"queue_revision":            0,
		"next_turn_sequence":        0,
		"next_queue_entry_sequence": 0,
		"budget_reservations":       map[string]any{},
		"pending_executions":        map[string]any{},
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(stateDir, "mutations")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, sessionID+".json"), encoded, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A closed opted-in ACP root keeps two stores: acp.json for the vendor turns
// it dispatched and mutations/<sessionID>.json for the human surfaces the
// headless wrapper commits. evener/mutation/status must answer both in one
// merged view; answering from acp.json alone loses the native note receipt.
func TestMutationStatusArchivedACPMergesNativeJournal(t *testing.T) {
	t.Parallel()
	cfg, id, _ := savedACPThread(t)
	entry, ok := cfg.Past.Find(id)
	if !ok {
		t.Fatalf("saved ACP thread %s is not in the past index", id)
	}
	// The surfaces exist only for an opted-in root. The merge itself does not
	// read the marker, but the fixture must be the thread this task describes.
	meta, err := schema.LoadSessionMeta(entry.StateDir, id)
	if err != nil {
		t.Fatal(err)
	}
	meta.MCPToolsEnabled = true
	if err := schema.SaveSessionMeta(entry.StateDir, meta); err != nil {
		t.Fatal(err)
	}
	cfg.Past = newRebuiltPastIndex(t, filepath.Join(cfg.StateDir, "projects", "*"))
	entry, ok = cfg.Past.Find(id)
	if !ok {
		t.Fatalf("opted-in ACP thread %s is not in the rebuilt past index", id)
	}

	const nativeID = "cm_note_merged"
	writeReflectedHumanNoteSnapshot(t, entry.StateDir, id, nativeID, "merged note")

	// The fixture is in the engine's own journal format: the existing persisted
	// reader must answer it before the hub's merged view is meaningful.
	native, err := agent.ReadPersistedClientMutationStatus(entry.StateDir, id, []string{nativeID})
	if err != nil || len(native) != 1 || native[0].ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("fixture is not a native snapshot the engine reads: receipts=%+v err=%v", native, err)
	}

	registry := appsource.NewRegistry()
	registry.Add(appsource.NewLocalDaemonSource("local", func() []rendezvous.Entry { return nil }, nil))

	resp, err := hubMutationStatus(t.Context(), cfg, registry, appwire.MutationStatusParams{
		Ref:               "local:" + id,
		ClientMutationIDs: []string{"first", nativeID},
	})
	if err != nil {
		t.Fatalf("hubMutationStatus: %v", err)
	}
	if len(resp.Receipts) != 2 {
		t.Fatalf("archived ACP mutation status = %+v, want the acp.json send and the native note", resp.Receipts)
	}
	byID := make(map[string]appwire.MutationReceipt, len(resp.Receipts))
	for _, receipt := range resp.Receipts {
		if _, duplicate := byID[receipt.ClientMutationID]; duplicate {
			t.Fatalf("merged receipts repeat %q: %+v", receipt.ClientMutationID, resp.Receipts)
		}
		byID[receipt.ClientMutationID] = receipt
	}
	if _, ok := byID["first"]; !ok {
		t.Fatalf("merged receipts dropped the acp.json send: %+v", resp.Receipts)
	}
	note, ok := byID[nativeID]
	if !ok {
		t.Fatalf("merged receipts dropped the native note: %+v", resp.Receipts)
	}
	if note.ProjectionState != appwire.MutationProjectionReflected || note.ThreadID != id {
		t.Fatalf("native note receipt = %+v, want a reflected receipt for %s", note, id)
	}

	// A client that only asks about the native id gets it back without the
	// acp.json send: merging must not require both stores to hold a match.
	onlyNative, err := hubMutationStatus(t.Context(), cfg, registry, appwire.MutationStatusParams{
		Ref:               "local:" + id,
		ClientMutationIDs: []string{nativeID},
	})
	if err != nil || len(onlyNative.Receipts) != 1 || onlyNative.Receipts[0].ClientMutationID != nativeID {
		t.Fatalf("native-only mutation status = %+v, err=%v", onlyNative.Receipts, err)
	}
}

// When both stores journal the same client mutation id, the native snapshot's
// receipt wins: it is the strict-validated authority for human surfaces, so a
// shared id reports the projection the surface actually reflects.
func TestMutationStatusArchivedACPSharedIDPrefersNativeJournal(t *testing.T) {
	t.Parallel()
	cfg, id, _ := savedACPThread(t)
	entry, ok := cfg.Past.Find(id)
	if !ok {
		t.Fatalf("saved ACP thread %s is not in the past index", id)
	}
	// "first" is the acp.json send receipt created by the fixture.
	writeReflectedHumanNoteSnapshot(t, entry.StateDir, id, "first", "shared id note")

	registry := appsource.NewRegistry()
	registry.Add(appsource.NewLocalDaemonSource("local", func() []rendezvous.Entry { return nil }, nil))
	resp, err := hubMutationStatus(t.Context(), cfg, registry, appwire.MutationStatusParams{
		Ref:               "local:" + id,
		ClientMutationIDs: []string{"first"},
	})
	if err != nil {
		t.Fatalf("hubMutationStatus: %v", err)
	}
	if len(resp.Receipts) != 1 {
		t.Fatalf("shared-id receipts = %+v, want one merged receipt", resp.Receipts)
	}
	got := resp.Receipts[0]
	// The acp.json receipt is replayed with the turn id; the native journal
	// receipt is applied with no turn and a reflected projection.
	if got.Disposition != appwire.MutationDispositionApplied || got.TurnID != "" || got.ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("shared-id receipt = %+v, want the native journal's applied reflected receipt", got)
	}
}

// TestMutationStatusArchivedACPPartialJournalFailureResolvesCoveredIDs pins
// that when one of the two persisted journals (acp.json or mutations/<id>.json)
// is unreadable, hubMutationStatus still returns verified receipts when the
// readable journal resolves every requested ID, and preserves the read error
// whenever any requested ID remains unresolved.
func TestMutationStatusArchivedACPPartialJournalFailureResolvesCoveredIDs(t *testing.T) {
	t.Parallel()
	t.Run("unreadable native journal still answers covered acp receipt", func(t *testing.T) {
		t.Parallel()
		cfg, id, _ := savedACPThread(t)
		entry, ok := cfg.Past.Find(id)
		if !ok {
			t.Fatalf("saved ACP thread %s is not in the past index", id)
		}
		mutDir := filepath.Join(entry.StateDir, "mutations")
		if err := os.MkdirAll(mutDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(mutDir, id+".json"), []byte("{corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}
		registry := appsource.NewRegistry()
		registry.Add(appsource.NewLocalDaemonSource("local", func() []rendezvous.Entry { return nil }, nil))

		resp, err := hubMutationStatus(t.Context(), cfg, registry, appwire.MutationStatusParams{
			Ref:               "local:" + id,
			ClientMutationIDs: []string{"first"},
		})
		if err != nil {
			t.Fatalf("covered acp receipt with unreadable native journal failed: %v", err)
		}
		if len(resp.Receipts) != 1 || resp.Receipts[0].ClientMutationID != "first" {
			t.Fatalf("receipts = %+v, want [first]", resp.Receipts)
		}
		if _, err := hubMutationStatus(t.Context(), cfg, registry, appwire.MutationStatusParams{
			Ref:               "local:" + id,
			ClientMutationIDs: []string{"first", "unresolved"},
		}); err == nil {
			t.Fatal("unresolved id with unreadable native journal succeeded, want read error")
		}
	})

	t.Run("unreadable acp journal still answers covered native receipt", func(t *testing.T) {
		t.Parallel()
		cfg, id, _ := savedACPThread(t)
		entry, ok := cfg.Past.Find(id)
		if !ok {
			t.Fatalf("saved ACP thread %s is not in the past index", id)
		}
		const nativeID = "cm_note_only"
		writeReflectedHumanNoteSnapshot(t, entry.StateDir, id, nativeID, "kept note")
		if err := os.WriteFile(filepath.Join(entry.StateDir, "sessions", id, "acp.json"), []byte("{corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}
		registry := appsource.NewRegistry()
		registry.Add(appsource.NewLocalDaemonSource("local", func() []rendezvous.Entry { return nil }, nil))

		resp, err := hubMutationStatus(t.Context(), cfg, registry, appwire.MutationStatusParams{
			Ref:               "local:" + id,
			ClientMutationIDs: []string{nativeID},
		})
		if err != nil {
			t.Fatalf("covered native receipt with unreadable acp journal failed: %v", err)
		}
		if len(resp.Receipts) != 1 || resp.Receipts[0].ClientMutationID != nativeID {
			t.Fatalf("receipts = %+v, want [%s]", resp.Receipts, nativeID)
		}
		if _, err := hubMutationStatus(t.Context(), cfg, registry, appwire.MutationStatusParams{
			Ref:               "local:" + id,
			ClientMutationIDs: []string{nativeID, "unresolved"},
		}); err == nil {
			t.Fatal("unresolved id with unreadable acp journal succeeded, want read error")
		}
	})
}
