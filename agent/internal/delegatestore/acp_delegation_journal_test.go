package delegatestore

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// An ACP-owned delegate's journal carries three shapes a native delegate's
// journal never does: the admission receipt record, the descriptor's harness
// owner, and the run's parent turn. The native ceiling is absent on it.
const acpDelegationJournal = `{"version":1}
{"events":[` +
	`{"kind":"delegate_created","seq":1,"delegate_id":"dlg-acp","created":{"descriptor":{"child_session_id":"child-1","transcript_ref":"turns/child-1","owner_session_id":"owner-1","task":"delegated work","agent_type":"acp","acp_harness":"codex","resumable":true,"config":{}}}},` +
	`{"kind":"delegate_run_started","seq":2,"delegate_id":"dlg-acp","run_started":{"generation":1,"trigger":"initial","started_at":"2026-12-09T00:00:00Z","parent_turn_id":"turn-parent"}},` +
	`{"kind":"delegate_admission_recorded","seq":3,"delegate_id":"dlg-acp","admission_recorded":{"operation":"launch","key":"key-1","digest":"sha256:abc","receipt":"cmVjZWlwdC1ieXRlcw=="}}` +
	`]}
`

// A journal written before ACP delegation carries only the native shapes: a
// descriptor with its tool ceiling and a run start with no parent turn.
const nativeDelegationJournal = `{"version":1}
{"events":[` +
	`{"kind":"delegate_created","seq":1,"delegate_id":"dlg-native","created":{"descriptor":{"child_session_id":"child-2","transcript_ref":"turns/child-2","owner_session_id":"owner-2","task":"native work","agent_type":"general","tool_name_ceiling":["communicate"],"resumable":true,"config":{}}}},` +
	`{"kind":"delegate_run_started","seq":2,"delegate_id":"dlg-native","run_started":{"generation":1,"trigger":"initial","started_at":"2026-12-09T00:00:00Z"}}` +
	`]}
`

func writeJournal(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "delegates.jsonl")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write journal: %v", err)
	}
	return path
}

// loadJournal opens and loads a journal through the Store boundary and returns
// the loaded events as their JSON wire shape.
func loadJournal(t *testing.T, path string) []map[string]any {
	t.Helper()
	store, err := Open(path)
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	events, err := store.Load()
	if err != nil {
		t.Fatalf("load journal: %v", err)
	}
	raw, err := json.Marshal(events)
	if err != nil {
		t.Fatalf("marshal loaded events: %v", err)
	}
	var decoded []map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode loaded events: %v", err)
	}
	return decoded
}

func objectField(t *testing.T, obj map[string]any, field string) map[string]any {
	t.Helper()
	value, ok := obj[field].(map[string]any)
	if !ok {
		t.Fatalf("field %q is not an object: %v", field, obj[field])
	}
	return value
}

func stringField(t *testing.T, obj map[string]any, field string) string {
	t.Helper()
	value, ok := obj[field].(string)
	if !ok {
		t.Fatalf("field %q is not a string: %v", field, obj[field])
	}
	return value
}

// TestACPDelegationJournalFieldsLoad pins that a journal carrying the ACP
// delegation shapes loads through the strict decoder and keeps every field:
// the admission record with its operation, key, digest and receipt; the
// descriptor's acp_harness with no synthesized tool ceiling; and the run
// start's parent turn.
func TestACPDelegationJournalFieldsLoad(t *testing.T) {
	events := loadJournal(t, writeJournal(t, acpDelegationJournal))
	if len(events) != 3 {
		t.Fatalf("loaded %d events, want 3", len(events))
	}

	descriptor := objectField(t, objectField(t, events[0], "created"), "descriptor")
	if got := stringField(t, descriptor, "acp_harness"); got != "codex" {
		t.Fatalf("descriptor acp_harness = %q, want %q", got, "codex")
	}
	if ceiling, ok := descriptor["tool_name_ceiling"]; ok {
		t.Fatalf("descriptor synthesized tool_name_ceiling %v", ceiling)
	}

	runStarted := objectField(t, events[1], "run_started")
	if got := stringField(t, runStarted, "parent_turn_id"); got != "turn-parent" {
		t.Fatalf("run_started parent_turn_id = %q, want %q", got, "turn-parent")
	}

	if got := stringField(t, events[2], "kind"); got != "delegate_admission_recorded" {
		t.Fatalf("event kind = %q, want %q", got, "delegate_admission_recorded")
	}
	admission := objectField(t, events[2], "admission_recorded")
	for field, want := range map[string]string{
		"operation": "launch",
		"key":       "key-1",
		"digest":    "sha256:abc",
		"receipt":   "cmVjZWlwdC1ieXRlcw==",
	} {
		if got := stringField(t, admission, field); got != want {
			t.Fatalf("admission_recorded %s = %q, want %q", field, got, want)
		}
	}
}

// TestNativeDelegationJournalStillLoads pins that a journal written with only
// the shapes production already persists keeps loading and folding cleanly.
func TestNativeDelegationJournalStillLoads(t *testing.T) {
	events := loadJournal(t, writeJournal(t, nativeDelegationJournal))
	if len(events) != 2 {
		t.Fatalf("loaded %d events, want 2", len(events))
	}
	descriptor := objectField(t, objectField(t, events[0], "created"), "descriptor")
	ceiling, ok := descriptor["tool_name_ceiling"].([]any)
	if !ok || len(ceiling) != 1 || ceiling[0] != "communicate" {
		t.Fatalf("descriptor tool_name_ceiling = %v, want [communicate]", descriptor["tool_name_ceiling"])
	}
	if harness, ok := descriptor["acp_harness"]; ok {
		t.Fatalf("native descriptor carries acp_harness %v", harness)
	}
	if parent, ok := objectField(t, events[1], "run_started")["parent_turn_id"]; ok {
		t.Fatalf("native run_started carries parent_turn_id %v", parent)
	}
}
