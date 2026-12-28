package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/doctor"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func TestNewSessionMutationSnapshotUsesSnakeCaseStorageKeys(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sess := newQueuePersistTestSession(t, stateDir)
	defer sess.Close()

	const mutationID = "fresh-session-mutation"
	_, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: mutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: "persist me"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	const queuedMutationID = "fresh-session-queue"
	if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		Ref:              sess.ID(),
		ClientMutationID: queuedMutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: "queue me"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	const rejectedMutationID = "fresh-session-rejection"
	if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: rejectedMutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: "[answers]\n1. reject me"}},
	}); err == nil {
		t.Fatal("a reply behind a waiting start was accepted")
	}
	if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		pending := snapshot.PendingExecutions[mutationID]
		pending.QueueEntryIDs = []string{"queue-1"}
		snapshot.PendingExecutions[mutationID] = pending
		return nil
	}); err != nil {
		t.Fatalf("add pending queue identity: %v", err)
	}

	data, err := os.ReadFile(mutationstore.FilePath(stateDir, sess.ID()))
	if err != nil {
		t.Fatalf("read fresh session mutation snapshot: %v", err)
	}
	var snapshot map[string]any
	if err := json.Unmarshal(data, &snapshot); err != nil {
		t.Fatalf("decode fresh session mutation snapshot: %v", err)
	}
	assertSnakeCaseStorageKeys(t, "snapshot", snapshot)
	pendingExecutions, ok := snapshot["pending_executions"].(map[string]any)
	if !ok {
		t.Fatalf("pending_executions = %#v, want object", snapshot["pending_executions"])
	}
	pending, ok := pendingExecutions[mutationID].(map[string]any)
	if !ok {
		t.Fatalf("pending execution %q = %#v, want object", mutationID, pendingExecutions[mutationID])
	}
	assertSnakeCaseStorageKeys(t, "pending execution", pending)
	journal, ok := snapshot["journal"].(map[string]any)
	if !ok {
		t.Fatalf("journal = %#v, want object", snapshot["journal"])
	}
	for mutationID, raw := range journal {
		record, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("journal record %q = %#v, want object", mutationID, raw)
		}
		assertSnakeCaseStorageKeys(t, "journal record", record)
		if preconditions, present := record["preconditions"]; present {
			object, ok := preconditions.(map[string]any)
			if !ok {
				t.Fatalf("journal preconditions %q = %#v, want object", mutationID, preconditions)
			}
			assertSnakeCaseStorageKeys(t, "journal preconditions", object)
		}
	}
	rejected, ok := journal[rejectedMutationID].(map[string]any)
	if !ok {
		t.Fatalf("journal rejection %q = %#v, want object", rejectedMutationID, journal[rejectedMutationID])
	}
	rejection, ok := rejected["rejection"].(map[string]any)
	if !ok {
		t.Fatalf("rejection = %#v, want object", rejected["rejection"])
	}
	assertSnakeCaseStorageKeys(t, "rejection", rejection)
	rejectionData, ok := rejection["data"].(map[string]any)
	if !ok {
		t.Fatalf("rejection data = %#v, want object", rejection["data"])
	}
	assertSnakeCaseStorageKeys(t, "rejection data", rejectionData)
	inputQueue, ok := snapshot["input_queue"].([]any)
	if !ok || len(inputQueue) != 1 {
		t.Fatalf("input_queue = %#v, want one entry", snapshot["input_queue"])
	}
	queueEntry, ok := inputQueue[0].(map[string]any)
	if !ok {
		t.Fatalf("input_queue entry = %#v, want object", inputQueue[0])
	}
	assertSnakeCaseStorageKeys(t, "input queue entry", queueEntry)
	budgetReservations, ok := snapshot["budget_reservations"].(map[string]any)
	if !ok {
		t.Fatalf("budget_reservations = %#v, want object", snapshot["budget_reservations"])
	}
	for mutationID, raw := range budgetReservations {
		reservation, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("budget reservation %q = %#v, want object", mutationID, raw)
		}
		assertSnakeCaseStorageKeys(t, "budget reservation", reservation)
	}
}

func assertSnakeCaseStorageKeys(t *testing.T, scope string, object map[string]any) {
	t.Helper()
	for key := range object {
		for _, char := range key {
			if char != '_' && (char < 'a' || char > 'z') && (char < '0' || char > '9') {
				t.Errorf("%s emitted non-snake-case key %q", scope, key)
				break
			}
		}
	}
}

func TestClientMutationPersist_RestoreRejectsMalformedSnapshot(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(
		client,
		NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(stateDir),
		SessionConfig{StateDir: stateDir},
	)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sessionID := sess.ID()
	sess.Close()

	path := filepath.Join(stateDir, "mutations", sessionID+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(path, []byte(`{"journal":`), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	meta, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	restored, err := RestoreSessionFromMetaWithConfig(
		client,
		NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(stateDir),
		meta,
		RestoreSessionConfig{StateDir: stateDir},
	)
	if restored != nil {
		restored.Close()
		t.Fatal("RestoreSessionFromMetaWithConfig returned a session for a malformed mutation snapshot")
	}
	if err == nil {
		t.Fatal("RestoreSessionFromMetaWithConfig accepted a malformed mutation snapshot")
	}
}

//go:fix inline
func uint64Pointer(value uint64) *uint64 {
	return new(value)
}

func requestInput(t *testing.T, raw json.RawMessage) []appwire.InputItem {
	t.Helper()
	var params appwire.TurnQueueParams
	if err := json.Unmarshal(raw, &params); err != nil {
		t.Fatalf("decode request input: %v", err)
	}
	return params.Input
}

// TestClientMutationFileJournalKeepsCanonicalPayloadOnly pins the durability
// contract for file attachments: the journal describes the bytes by hash and
// never stores them, an identical retry replays, a retry with different bytes
// is a conflict, and evener-doctor reads the same document.
func TestClientMutationFileJournalKeepsCanonicalPayloadOnly(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	defer s.Close()
	serveSessionWithMutationStore(t, s)

	data := bytes.Repeat([]byte("a"), 1<<20)
	params := appwire.TurnStartParams{
		ClientMutationID: "cm-file-journal",
		Input: []appwire.InputItem{
			{Type: "text", Text: "summarize this"},
			{Type: "file", Name: "report.csv", MediaType: "text/csv", Data: data, Metadata: map[string]string{"marker": "1"}},
		},
	}
	if _, err := s.AcceptClientMutationStart(params); err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}

	raw, err := os.ReadFile(mutationstore.FilePath(s.stateDir, s.ID()))
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	if len(raw) > 10*1024 {
		t.Fatalf("journal is %d bytes for a 1 MiB upload; file bytes leaked into the durable record", len(raw))
	}
	snapshot, err := mutationstore.Decode(raw, s.ID())
	if err != nil {
		t.Fatalf("journal does not decode/hash-verify: %v", err)
	}
	record := snapshot.Journal["cm-file-journal"]
	if len(record.Files) != 1 {
		t.Fatalf("journal record carries %d files, want 1", len(record.Files))
	}
	if record.Files[0].SHA != sha256Hex(data) || record.Files[0].Size != int64(len(data)) {
		t.Fatalf("recorded file = sha %q size %d, want sha %q size %d", record.Files[0].SHA, record.Files[0].Size, sha256Hex(data), len(data))
	}
	if info, err := os.Stat(record.Files[0].Path); err != nil || info.Size() != int64(len(data)) {
		t.Fatalf("recorded path %q: info=%v err=%v", record.Files[0].Path, info, err)
	}
	var payload struct {
		CanonicalFiles []mutationstore.CanonicalFile `json:"canonical_files"`
		Input          []appwire.InputItem           `json:"input"`
	}
	if err := json.Unmarshal(record.Payload, &payload); err != nil {
		t.Fatalf("decode canonical payload: %v", err)
	}
	if len(payload.CanonicalFiles) != 1 || payload.CanonicalFiles[0].SHA != sha256Hex(data) {
		t.Fatalf("payload canonical_files = %+v", payload.CanonicalFiles)
	}
	if len(payload.Input) != 2 || payload.Input[1].Type != "file" || len(payload.Input[1].Data) != 0 {
		t.Fatalf("payload file item still carries bytes: %+v", payload.Input)
	}

	replayed, err := s.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("identical retry: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("identical retry disposition = %q, want replayed", replayed.Receipt.Disposition)
	}

	conflict := params
	conflict.Input = slices.Clone(params.Input)
	conflict.Input[1].Data = bytes.Repeat([]byte("b"), 1<<20)
	if _, err := s.AcceptClientMutationStart(conflict); !errors.Is(err, mutationstore.ErrMismatch) {
		t.Fatalf("different bytes under the same clientMutationId: err = %v, want mutationstore.ErrMismatch", err)
	}

	if _, err := doctor.Mutations(s.stateDir, s.ID()); err != nil {
		t.Fatalf("evener-doctor cannot read the journal with files: %v", err)
	}
}
