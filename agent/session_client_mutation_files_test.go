package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/doctor"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/naming"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// uploadsEntries returns the uploads directory's entries, creating nothing.
func uploadsEntries(t *testing.T, sess *Session) []os.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(expectedUploadsDir(t, sess))
	if err != nil {
		t.Fatalf("read uploads dir: %v", err)
	}
	return entries
}

// TestClientMutationFileJournalKeepsCanonicalPayloadOnly pins the durability
// contract for file attachments: the journal describes the bytes by hash and
// never stores them, an identical retry replays, a retry with different bytes
// is a conflict, and evener-doctor reads the same document.
func TestClientMutationFileJournalKeepsCanonicalPayloadOnly(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)
	defer s.Close()

	data := bytes.Repeat([]byte("a"), 1<<20)
	params := appwire.TurnStartParams{
		ClientMutationID: "cm-file-journal",
		Input:            fileInputMutation("summarize this", "report.csv", data, "1"),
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

// TestClientMutationFileRejectionLeavesNoUploads pins that a mutation refused by
// its preconditions publishes nothing: the staged temp must be gone, and no
// final attachment may exist either.
func TestClientMutationFileRejectionLeavesNoUploads(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)
	defer s.Close()

	if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-running",
		Input:            []appwire.InputItem{{Type: "text", Text: "hold the slot"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationStart(cm-running): %v", err)
	}
	_, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-rejected-file",
		Input:            fileInputMutation("[answers]\n1. never runs", "rejected.csv", []byte("rejected"), "1"),
	})
	if err == nil {
		t.Fatal("a reply behind a waiting start was accepted")
	}
	if entries := uploadsEntries(t, s); len(entries) != 0 {
		t.Fatalf("rejected mutation left %d entries in uploads (want 0): %v", len(entries), entries)
	}
	if record := s.clientMutations.Snapshot().Journal["cm-rejected-file"]; len(record.Files) != 0 {
		t.Fatalf("rejected mutation recorded %d files", len(record.Files))
	}
}

// TestClientMutationFileInFlightTakeoverPromotesIdempotently pins the crash
// window between reservation and effect: the retry takes over the in-flight
// record, stages again, and promotes the same bytes onto the same path.
func TestClientMutationFileInFlightTakeoverPromotesIdempotently(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)
	defer s.Close()

	data := []byte("idempotent bytes")
	params := appwire.TurnStartParams{
		ClientMutationID: "cm-file-takeover",
		Input:            fileInputMutation("keep going", "takeover.csv", data, "2"),
	}
	crash := errors.New("crash after reservation")
	s.clientMutations.Faults.AfterReservation = func() error { return crash }
	if _, err := s.AcceptClientMutationStart(params); !errors.Is(err, crash) {
		t.Fatalf("accept with injected crash: err = %v, want %v", err, crash)
	}
	if record := s.clientMutations.Snapshot().Journal["cm-file-takeover"]; record.OperationState != mutationstore.OperationInFlight {
		t.Fatalf("reserved record operation state = %q, want inFlight", record.OperationState)
	}
	s.clientMutations.Faults.AfterReservation = nil

	response, err := s.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("takeover retry: %v", err)
	}
	record := s.clientMutations.Snapshot().Journal["cm-file-takeover"]
	if len(record.Files) != 1 || record.Files[0].SHA != sha256Hex(data) {
		t.Fatalf("takeover recorded files = %+v, want one sha %q", record.Files, sha256Hex(data))
	}
	if response.Turn.ID == "" {
		t.Fatalf("takeover produced no turn id")
	}
	entries := uploadsEntries(t, s)
	var staged, finals int
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".staging-") {
			staged++
			continue
		}
		finals++
	}
	if staged != 0 || finals != 1 {
		t.Fatalf("uploads after takeover: %d staging, %d final entries; want 0 and 1", staged, finals)
	}
	if _, err := os.Stat(record.Files[0].Path); err != nil {
		t.Fatalf("promoted path %q: %v", record.Files[0].Path, err)
	}
}

// TestClientMutationFilePromotionFailureRejectsAndReleasesReservations pins
// that a known promotion failure after phase-1 reservation durably rejects the
// mutation and releases its queue and budget reservations, leaving previously
// queued entries available for execution, cancellation, promotion, or a fresh
// drain (even across reload).
func TestClientMutationFilePromotionFailureRejectsAndReleasesReservations(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)
	defer s.Close()

	queued, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "cm-queued-survivor",
		Input:            []appwire.InputItem{{Type: "text", Text: "wait for me"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	entryID := queued.Receipt.QueueEntryIDs[0]

	// Occupy both the sanitized name and its SHA fallback with distinct bytes
	// so staging succeeds and promotion fails deterministically.
	data := []byte("cannot link me")
	uploads, _, err := s.ensureUploadsDir()
	if err != nil {
		t.Fatalf("ensureUploadsDir: %v", err)
	}
	fallbackName := filepath.Base(collisionPathFor(t, uploads, "blocked.csv", data))
	for _, blocker := range []string{"blocked.csv", fallbackName} {
		if err := os.WriteFile(filepath.Join(uploads, blocker), []byte("occupied-"+blocker), 0o600); err != nil {
			t.Fatalf("write collision blocker %q: %v", blocker, err)
		}
	}

	drainRev := s.clientMutations.Snapshot().QueueRevision
	_, drainErr := s.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
		ClientMutationID:      "cm-drain-promote-fail",
		ExpectedQueueRevision: drainRev,
		Input:                 fileInputMutation("drain with file", "blocked.csv", data, "1"),
	})
	if drainErr == nil {
		t.Fatal("AcceptClientMutationDrainAsSteer succeeded despite blocked promotion targets, want error")
	}
	var wireErr appwire.WireError
	if !errors.As(drainErr, &wireErr) {
		t.Fatalf("drain promotion failure = %T (%v), want typed WireError", drainErr, drainErr)
	}
	errData, ok := appwire.ErrorDataOf(wireErr.Data)
	if !ok || errData.Cause != appwire.JournaledRejectionCause {
		t.Fatalf("drain promotion failure error data = %+v, want cause %q", errData, appwire.JournaledRejectionCause)
	}

	snap := s.clientMutations.Snapshot()
	failedRec := snap.Journal["cm-drain-promote-fail"]
	if failedRec.OperationState != mutationstore.OperationRejected {
		t.Fatalf("failed drain operation state = %q, want %q", failedRec.OperationState, mutationstore.OperationRejected)
	}
	if mutationstore.QueueEntryReserved(&snap, entryID) {
		t.Fatalf("queued entry %q stayed reserved after promotion failure", entryID)
	}

	// Also verify a failed turn/start releases its BudgetReservations slot.
	_, startErr := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-start-promote-fail",
		Input:            fileInputMutation("start with file", "blocked.csv", data, "1"),
	})
	if startErr == nil {
		t.Fatal("AcceptClientMutationStart succeeded despite blocked promotion targets, want error")
	}
	snap = s.clientMutations.Snapshot()
	if _, reserved := snap.BudgetReservations["cm-start-promote-fail"]; reserved {
		t.Fatal("failed turn/start left a budget reservation behind")
	}

	// Simulate daemon restart by reloading persisted snapshot and confirming the
	// queued entry can still be promoted or cancelled freely.
	reloaded, err := mutationstore.Load(afero.NewOsFs(), s.stateDir, s.ID())
	if err != nil {
		t.Fatalf("reload mutation snapshot: %v", err)
	}
	if mutationstore.QueueEntryReserved(&reloaded, entryID) {
		t.Fatalf("queued entry %q stayed reserved after reload", entryID)
	}
	if _, err := s.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{
		ClientMutationID: "cm-cancel-after-fail",
		Index:            0,
		ExpectedEntryID:  entryID,
	}); err != nil {
		t.Fatalf("cancel queued entry after failed drain promotion: %v", err)
	}
}

// TestClientMutationFileStagingFailureReturnsNotAcceptedAndAllowsSameIDRetry
// pins that when staging fails before journal admission, the error normalizes
// to pre-admission notAccepted (not unknown outcome and not journaled
// rejection), leaves the journal untouched, and allows retrying the same ID
// once the scratch filesystem recovers.
func TestClientMutationFileStagingFailureReturnsNotAcceptedAndAllowsSameIDRetry(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)
	defer s.Close()

	scratch := sessionScratchDir(t, s)
	uploadsBlocker := filepath.Join(scratch, "uploads")
	if err := os.WriteFile(uploadsBlocker, []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("plant uploads blocker: %v", err)
	}

	params := appwire.TurnStartParams{
		ClientMutationID: "cm-stage-fail-retry",
		Input:            fileInputMutation("retry after scratch recovers", "data.csv", []byte("x,y\n1,2\n"), "1"),
	}
	_, err := s.AcceptClientMutationStart(params)
	if err == nil {
		t.Fatal("AcceptClientMutationStart succeeded despite uploads blocker, want staging error")
	}
	normalized := NormalizeClientMutationError(params.ClientMutationID, err)
	var wireErr appwire.WireError
	if !errors.As(normalized, &wireErr) {
		t.Fatalf("normalized staging error = %T (%v), want WireError", normalized, normalized)
	}
	errData, ok := appwire.ErrorDataOf(wireErr.Data)
	if !ok {
		t.Fatalf("normalized staging error data = %#v, want ErrorData", wireErr.Data)
	}
	if errData.MutationOutcome != appwire.MutationOutcomeNotAccepted {
		t.Fatalf("staging failure outcome = %q, want %q", errData.MutationOutcome, appwire.MutationOutcomeNotAccepted)
	}
	if errData.ClientMutationID != params.ClientMutationID {
		t.Fatalf("staging failure clientMutationId = %q, want %q", errData.ClientMutationID, params.ClientMutationID)
	}
	if errData.Cause == appwire.JournaledRejectionCause {
		t.Fatalf("pre-admission staging failure should not carry %q", appwire.JournaledRejectionCause)
	}
	if _, exists := s.clientMutations.Snapshot().Journal[params.ClientMutationID]; exists {
		t.Fatalf("pre-admission staging failure wrote a journal record for %q", params.ClientMutationID)
	}

	// Recover the scratch uploads path and retry with the exact same ID.
	if err := os.Remove(uploadsBlocker); err != nil {
		t.Fatalf("remove uploads blocker: %v", err)
	}
	resp, err := s.AcceptClientMutationStart(params)
	if err != nil {
		t.Fatalf("retry same ID after scratch recovered: %v", err)
	}
	if resp.Turn.ID == "" {
		t.Fatal("retry produced empty turn id")
	}
}

// TestClientMutationFileDrainAndPromoteCarryFiles pins that attachments follow
// queued input into steering, and that both status readers report the same
// durable receipt for an ID-only reconnect.
func TestClientMutationFileDrainAndPromoteCarryFiles(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)
	defer s.Close()

	promotedData := []byte("promoted bytes")
	queued, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "cm-file-queued-promote",
		Input:            fileInputMutation("promote me", "promote.csv", promotedData, "1"),
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	promoted, err := s.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{
		ClientMutationID: "cm-file-promote",
		Index:            0,
		ExpectedEntryID:  queued.Receipt.QueueEntryIDs[0],
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationPromoteQueuedAsSteer: %v", err)
	}
	promoteRecord := s.clientMutations.Snapshot().Journal["cm-file-promote"]
	if len(promoteRecord.Files) != 1 || promoteRecord.Files[0].SHA != sha256Hex(promotedData) {
		t.Fatalf("promoted steering files = %+v", promoteRecord.Files)
	}
	if _, err := os.Stat(promoteRecord.Files[0].Path); err != nil {
		t.Fatalf("promoted steering path %q: %v", promoteRecord.Files[0].Path, err)
	}

	drainedData := []byte("drained bytes")
	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "cm-file-queued-drain",
		Input:            fileInputMutation("drain me", "drain.csv", drainedData, "2"),
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue(drain): %v", err)
	}
	revision := s.clientMutations.Snapshot().QueueRevision
	if _, err := s.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
		ClientMutationID:      "cm-file-drain",
		ExpectedQueueRevision: revision,
		Input:                 []appwire.InputItem{{Type: "text", Text: "and this"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationDrainAsSteer: %v", err)
	}
	drainRecord := s.clientMutations.Snapshot().Journal["cm-file-drain"]
	if len(drainRecord.Files) != 1 || drainRecord.Files[0].SHA != sha256Hex(drainedData) {
		t.Fatalf("drained steering files = %+v", drainRecord.Files)
	}
	if promoteRecord.StableTurnID == "" || promoted.Receipt.TurnID != promoteRecord.StableTurnID {
		t.Fatalf("promote receipt turn = %q, record turn = %q", promoted.Receipt.TurnID, promoteRecord.StableTurnID)
	}

	queuedCancel, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "cm-file-queued-cancel",
		Input:            fileInputMutation("cancel me", "cancel.csv", []byte("cancel bytes"), "3"),
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationQueue(cancel): %v", err)
	}
	if _, err := s.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{
		ClientMutationID: "cm-file-cancel",
		Index:            0,
		ExpectedEntryID:  queuedCancel.Receipt.QueueEntryIDs[0],
	}); err != nil {
		t.Fatalf("AcceptClientMutationCancelQueued: %v", err)
	}

	live := s.ClientMutationStatus([]string{"cm-file-promote", "cm-file-drain", "cm-file-cancel", "cm-not-journaled"})
	if len(live) != 3 {
		t.Fatalf("ClientMutationStatus = %+v, want 3 receipts (promote, drain, cancel)", live)
	}
	if live[0].ClientMutationID != "cm-file-promote" || live[0].TurnID != promoteRecord.StableTurnID || live[0].ProjectionState != promoteRecord.ProjectionState {
		t.Fatalf("promote status receipt = %+v, want turn %q projection %q", live[0], promoteRecord.StableTurnID, promoteRecord.ProjectionState)
	}
	if !reflect.DeepEqual(live[0].ConsumedClientMutationIDs, []string{"cm-file-queued-promote"}) {
		t.Fatalf("promote status ConsumedClientMutationIDs = %+v, want [cm-file-queued-promote]", live[0].ConsumedClientMutationIDs)
	}
	if live[1].ClientMutationID != "cm-file-drain" || !reflect.DeepEqual(live[1].ConsumedClientMutationIDs, []string{"cm-file-queued-drain"}) {
		t.Fatalf("drain status receipt = %+v, want ConsumedClientMutationIDs [cm-file-queued-drain]", live[1])
	}
	if live[2].ClientMutationID != "cm-file-cancel" || !reflect.DeepEqual(live[2].ConsumedClientMutationIDs, []string{"cm-file-queued-cancel"}) {
		t.Fatalf("cancel status receipt = %+v, want ConsumedClientMutationIDs [cm-file-queued-cancel]", live[2])
	}
	durable, err := ReadPersistedClientMutationStatus(s.stateDir, s.ID(), []string{"cm-file-promote", "cm-file-drain", "cm-file-cancel", "cm-not-journaled"})
	if err != nil {
		t.Fatalf("ReadPersistedClientMutationStatus: %v", err)
	}
	if !reflect.DeepEqual(live, durable) {
		t.Fatalf("live receipts %+v differ from durable %+v", live, durable)
	}
}

// removeStagedMutationFile removes the staged upload a recorded file mutation
// names, standing in for a scratch file that vanished before execution.
func removeStagedMutationFile(t *testing.T, s *Session, clientMutationID string) {
	t.Helper()
	record := s.clientMutations.Snapshot().Journal[clientMutationID]
	if err := os.Remove(record.Files[0].Path); err != nil {
		t.Fatalf("remove scratch file: %v", err)
	}
}

// assertMissingScratchFileTerminal pins that a vanished staged file retires
// the mutation as failed rather than requeueing it.
func assertMissingScratchFileTerminal(t *testing.T, s *Session, clientMutationID string) {
	t.Helper()
	snapshot := s.clientMutations.Snapshot()
	record := snapshot.Journal[clientMutationID]
	if record.OperationState != mutationstore.OperationTerminal || record.ExecutionState != "failed" {
		t.Fatalf("missing-file %s left operation=%q execution=%q, want terminal/failed", clientMutationID, record.OperationState, record.ExecutionState)
	}
	if _, pending := snapshot.PendingExecutions[clientMutationID]; pending {
		t.Fatalf("missing-file %s is still pending and would be requeued", clientMutationID)
	}
}

// TestMissingScratchFileFailsStartTerminally pins that a start whose staged file
// disappeared before execution records a terminal failure instead of running a
// turn that names an unreadable path.
func TestMissingScratchFileFailsStartTerminally(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)
	defer s.Close()

	if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-file-start-gone",
		Input:            fileInputMutation("read this", "start-gone.csv", []byte("gone"), "1"),
	}); err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	claimed, ok, err := s.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claimClientMutationStart: ok=%v err=%v", ok, err)
	}
	removeStagedMutationFile(t, s, "cm-file-start-gone")
	if err := s.acceptUserInput(withQueuedClientMutation(context.Background(), claimed), claimed.Text, claimed.Images, nil, false); err == nil {
		t.Fatal("acceptUserInput ran a turn whose scratch file is gone")
	}
	assertMissingScratchFileTerminal(t, s, "cm-file-start-gone")
}

// TestMissingScratchFileFailsQueuedTurnTerminally pins the same contract for a
// queued turn: the mutation is retired, not returned to the queue.
func TestMissingScratchFileFailsQueuedTurnTerminally(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)
	defer s.Close()

	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "cm-file-queue-gone",
		Input:            fileInputMutation("read this", "queue-gone.csv", []byte("gone"), "1"),
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	claimed := s.popQueueHead()
	if claimed.ClientMutationID != "cm-file-queue-gone" {
		t.Fatalf("claimed %q, want cm-file-queue-gone", claimed.ClientMutationID)
	}
	removeStagedMutationFile(t, s, "cm-file-queue-gone")
	if err := s.acceptUserInput(withQueuedClientMutation(context.Background(), claimed), claimed.Text, claimed.Images, nil, false); err == nil {
		t.Fatal("acceptUserInput ran a queued turn whose scratch file is gone")
	}
	assertMissingScratchFileTerminal(t, s, "cm-file-queue-gone")
	s.mu.Lock()
	failures := 0
	for _, turn := range s.history {
		if turn.Kind == schema.TurnFailure && turn.ClientMutationID == "cm-file-queue-gone" {
			failures++
		}
	}
	s.mu.Unlock()
	if failures != 1 {
		t.Fatalf("queued missing-file turn recorded %d failure turns, want 1", failures)
	}
}

// TestMissingScratchFileFailsSteeringTerminally pins that a steer whose file
// vanished records a failure and leaves the steering queue, rather than being
// requeued forever.
func TestMissingScratchFileFailsSteeringTerminally(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)
	defer s.Close()

	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "cm-file-steer-gone",
		Input:            fileInputMutation("read this", "steer-gone.csv", []byte("gone"), "1"),
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	removeStagedMutationFile(t, s, "cm-file-steer-gone")
	s.mu.Lock()
	msg := s.inbox.SteeringSnapshot()[0]
	s.mu.Unlock()
	if got := s.consumeSteeringMessage(msg); got != steeringRetired {
		t.Fatalf("consumeSteeringMessage = %v, want steeringRetired", got)
	}
	assertMissingScratchFileTerminal(t, s, "cm-file-steer-gone")
	snapshot := s.clientMutations.Snapshot()
	if slices.Contains(snapshot.SteeringOrder, "cm-file-steer-gone") {
		t.Fatal("missing-file steer is still in the steering order")
	}
}

// TestClientMutationFileOnlyQueuedInputRunsThroughProcessPendingUserInput pins
// that a queued message carrying only an uploaded file is real content: it is
// claimed and run, not popped, treated as empty, and abandoned.
func TestClientMutationFileOnlyQueuedInputRunsThroughProcessPendingUserInput(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)
	defer s.Close()

	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "cm-file-only-run",
		Input: []appwire.InputItem{
			{Type: "file", Name: "only.csv", MediaType: "text/csv", Data: []byte("only bytes"), Metadata: map[string]string{"marker": "1"}},
		},
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	turnID, ran, err := s.ProcessPendingUserInput(context.Background(), nil)
	if err != nil {
		t.Fatalf("ProcessPendingUserInput: %v", err)
	}
	if !ran || turnID == "" {
		t.Fatalf("file-only queued input: ran=%v turn=%q, want a run turn", ran, turnID)
	}
	if depth := s.queueDepth(); depth != 0 {
		t.Fatalf("queue depth = %d after the file-only input ran, want 0", depth)
	}
	record := s.clientMutations.Snapshot().Journal["cm-file-only-run"]
	if record.OperationState != mutationstore.OperationTerminal || record.ExecutionState != "terminal" {
		t.Fatalf("file-only mutation operation=%q execution=%q, want terminal/terminal", record.OperationState, record.ExecutionState)
	}
	if _, pending := s.clientMutations.Snapshot().PendingExecutions["cm-file-only-run"]; pending {
		t.Fatal("file-only mutation is still pending after running")
	}
	s.mu.Lock()
	var inputs int
	var files int
	for _, turn := range s.history {
		if turn.Kind == schema.TurnUserInput && turn.ClientMutationID == "cm-file-only-run" {
			inputs++
			files = len(turn.Files)
		}
	}
	s.mu.Unlock()
	if inputs != 1 || files != 1 {
		t.Fatalf("recorded user turns = %d files = %d, want 1 and 1", inputs, files)
	}
}

// TestTrySteerMessageUnlessSupersededAcceptsFileOnlySteering pins the steering
// enqueue gate: a steer whose content is an attachment is not empty.
func TestTrySteerMessageUnlessSupersededAcceptsFileOnlySteering(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)
	defer s.Close()

	ok, err := s.trySteerMessageUnlessSuperseded(steeringMessage{
		Files: []schema.AttachedFile{{Name: "steer.csv", MediaType: "text/csv", Size: 1, Path: "/tmp/steer.csv", Marker: 1}},
	}, naming.UngatedFoldRevision)
	if err != nil {
		t.Fatalf("trySteerMessageUnlessSuperseded: %v", err)
	}
	if !ok {
		t.Fatal("file-only steering was refused as empty")
	}
}

// TestClientMutationDrainKeepsFileItemsInPendingInput pins that draining queued
// file attachments into steering keeps a {type:"file"} placeholder for each
// attachment in the pending input, drained entries first, naming its staged
// upload path and content hash without inline bytes. Without it the reconnect
// projection loses the attachment items.
func TestClientMutationDrainKeepsFileItemsInPendingInput(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)
	defer s.Close()

	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "cm-file-drain-input-queued",
		Input:            fileInputMutation("drain me", "drain.csv", []byte("drained bytes"), "2"),
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	if _, err := s.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
		ClientMutationID:      "cm-file-drain-input",
		ExpectedQueueRevision: s.clientMutations.Snapshot().QueueRevision,
		Input:                 fileInputMutation("and this", "extra.csv", []byte("extra bytes"), "3"),
	}); err != nil {
		t.Fatalf("AcceptClientMutationDrainAsSteer: %v", err)
	}

	_, pending := s.ClientMutationProjection()
	var found *appwire.PendingMutation
	for i := range pending {
		if pending[i].ClientMutationID == "cm-file-drain-input" {
			found = &pending[i]
		}
	}
	if found == nil {
		t.Fatal("the drained steering is missing from ClientMutationProjection")
	}
	var fileItems []appwire.InputItem
	for _, item := range found.Input {
		if item.Type == "file" {
			fileItems = append(fileItems, item)
		}
	}
	want := []struct {
		name, marker string
		data         []byte
	}{
		{"drain.csv", "2", []byte("drained bytes")},
		{"extra.csv", "3", []byte("extra bytes")},
	}
	if len(fileItems) != len(want) {
		t.Fatalf("pending file items = %+v, want %d (drained first, then the drain's own)", fileItems, len(want))
	}
	drainedFiles := s.clientMutations.Snapshot().Journal["cm-file-drain-input"].Files
	for i, w := range want {
		item := fileItems[i]
		if item.Name != w.name || item.MediaType != "text/csv" || item.Metadata["marker"] != w.marker {
			t.Errorf("file item %d = %+v, want %s with marker %s", i, item, w.name, w.marker)
		}
		if got, want := item.Metadata["size"], strconv.Itoa(len(w.data)); got != want {
			t.Errorf("file item %d size = %q, want %q (%+v)", i, got, want, item)
		}
		if got, want := item.Metadata["sha"], sha256Hex(w.data); got != want {
			t.Errorf("file item %d sha = %q, want %q (%+v)", i, got, want, item)
		}
		if i < len(drainedFiles) && item.Path != drainedFiles[i].Path {
			t.Errorf("file item %d path = %q, want %q (%+v)", i, item.Path, drainedFiles[i].Path, item)
		}
		if len(item.Data) != 0 {
			t.Errorf("file item %d carries inline bytes: %+v", i, item)
		}
	}

	// Colliding markers across a queued entry and the draining draft must be
	// renumbered distinctly across repeated prose references, file items, and
	// durable record.Files while preserving FIFO order and UTF-16 mention
	// offsets (including when a marker grows from 1 digit to 2 digits: 9 -> 10).
	t.Run("colliding markers renumber distinctly and preserve mention offsets", func(t *testing.T) {
		t.Parallel()
		s2 := newServedMutationSession(t)
		defer s2.Close()

		firstText := "Check (attached file 9: report.csv)"
		if _, err := s2.AcceptClientMutationQueue(appwire.TurnQueueParams{
			ClientMutationID: "cm-collide-queued",
			Input:            fileInputMutation(firstText, "report.csv", []byte("first report"), "9"),
		}); err != nil {
			t.Fatalf("AcceptClientMutationQueue: %v", err)
		}
		secondText := "Compare (attached file 9: report.csv) and (attached file 9) via /deploy"
		deployOffset := len(utf16.Encode([]rune("Compare (attached file 9: report.csv) and (attached file 9) via ")))
		if _, err := s2.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
			ClientMutationID:      "cm-collide-drain",
			ExpectedQueueRevision: s2.clientMutations.Snapshot().QueueRevision,
			Input: []appwire.InputItem{
				{
					Type:     "text",
					Text:     secondText,
					Mentions: []appwire.InputMention{{Kind: "command", Name: "deploy", Offset: deployOffset}},
				},
				{Type: "command", Name: "deploy"},
				{Type: "file", Name: "report.csv", MediaType: "text/csv", Data: []byte("second report"), Metadata: map[string]string{"marker": "9"}},
			},
		}); err != nil {
			t.Fatalf("AcceptClientMutationDrainAsSteer: %v", err)
		}

		snap := s2.clientMutations.Snapshot()
		rec := snap.Journal["cm-collide-drain"]
		if len(rec.Files) != 2 {
			t.Fatalf("drain record.Files = %+v, want 2 files", rec.Files)
		}
		if rec.Files[0].Marker != 9 || rec.Files[1].Marker == 9 || rec.Files[1].Marker <= 0 {
			t.Fatalf("drain record.Files markers = [%d, %d], want [9, distinct > 0]", rec.Files[0].Marker, rec.Files[1].Marker)
		}
		if rec.Files[0].SHA != sha256Hex([]byte("first report")) || rec.Files[1].SHA != sha256Hex([]byte("second report")) {
			t.Fatalf("drain record.Files order/SHA mismatch: %+v", rec.Files)
		}
		secondMarker := rec.Files[1].Marker
		wantCombinedText := fmt.Sprintf("Check (attached file 9: report.csv)\n\nCompare (attached file %d: report.csv) and (attached file %d) via /deploy", secondMarker, secondMarker)
		_, pending2 := s2.ClientMutationProjection()
		var drainPending *appwire.PendingMutation
		for i := range pending2 {
			if pending2[i].ClientMutationID == "cm-collide-drain" {
				drainPending = &pending2[i]
			}
		}
		if drainPending == nil {
			t.Fatal("missing cm-collide-drain in projection")
		}
		var gotText string
		var gotMentions []appwire.InputMention
		var gotFileMarkers []string
		for _, item := range drainPending.Input {
			switch item.Type {
			case "text":
				gotText = item.Text
				gotMentions = item.Mentions
			case "file":
				gotFileMarkers = append(gotFileMarkers, item.Metadata["marker"])
			}
		}
		if gotText != wantCombinedText {
			t.Fatalf("combined text =\n  %q\nwant:\n  %q", gotText, wantCombinedText)
		}
		wantFileMarkers := []string{"9", strconv.Itoa(secondMarker)}
		if !reflect.DeepEqual(gotFileMarkers, wantFileMarkers) {
			t.Fatalf("pending file markers = %v, want %v", gotFileMarkers, wantFileMarkers)
		}
		if len(gotMentions) != 1 {
			t.Fatalf("mentions = %+v, want 1", gotMentions)
		}
		u16 := utf16.Encode([]rune(gotText))
		m := gotMentions[0]
		deployLen := len(utf16.Encode([]rune("/deploy")))
		if m.Offset < 0 || m.Offset+deployLen > len(u16) {
			t.Fatalf("mention %+v out of bounds for utf16 len %d", m, len(u16))
		}
		if slice := string(utf16.Decode(u16[m.Offset : m.Offset+deployLen])); slice != "/deploy" {
			t.Fatalf("mention slice = %q (offset %d), want %q", slice, m.Offset, "/deploy")
		}
	})
}

// TestClientMutationPushQueueHeadKeepsFileItems pins the requeue half: a
// claimed queue head returned to the queue keeps a {type:"file"} placeholder
// for each attachment it materialized, naming its staged byte size, with
// neither bytes nor a path.
func TestClientMutationPushQueueHeadKeepsFileItems(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)
	defer s.Close()

	data := []byte("requeue bytes")
	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "cm-file-requeue",
		Input:            fileInputMutation("requeue me", "requeue.csv", data, "4"),
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	claimed := s.popQueueHead()
	if claimed.ClientMutationID != "cm-file-requeue" {
		t.Fatalf("popQueueHead claimed = %#v", claimed)
	}
	if err := s.pushQueueHead(claimed); err != nil {
		t.Fatalf("pushQueueHead: %v", err)
	}
	queue := s.clientMutations.Snapshot().InputQueue
	if len(queue) != 1 {
		t.Fatalf("requeued queue = %#v, want the returned claim at the head", queue)
	}
	var fileItems []appwire.InputItem
	for _, item := range queue[0].Input {
		if item.Type == "file" {
			fileItems = append(fileItems, item)
		}
	}
	if len(fileItems) != 1 {
		t.Fatalf("requeued file items = %+v, want the one attachment", fileItems)
	}
	item := fileItems[0]
	if item.Name != "requeue.csv" || item.MediaType != "text/csv" || item.Metadata["marker"] != "4" {
		t.Errorf("requeued file item = %+v, want requeue.csv with marker 4", item)
	}
	if len(item.Data) != 0 || item.Path != "" {
		t.Errorf("requeued file item carries bytes or a path: %+v", item)
	}
	// The requeued entry's stored input names no size; the projection states it
	// from the durable record, as it does for every other pending state.
	projected := projectedPendingFiles(t, s, "cm-file-requeue", "requeue.csv")["requeue.csv"]
	if got, want := projected.Metadata["size"], strconv.Itoa(len(data)); got != want {
		t.Errorf("requeued pending file size = %q, want %q (%+v)", got, want, projected)
	}
}

func newActivePayloadSession(t *testing.T) *Session {
	t.Helper()
	sess := newQueuePersistTestSession(t, t.TempDir())
	t.Cleanup(sess.Close)
	setTestClientMutationActiveTurn(t, sess, "turn_1")
	return sess
}

func TestClientMutation_InputShapesMatchDaemonBoundary(t *testing.T) {
	t.Parallel()
	invalidInputs := []struct {
		name  string
		input []appwire.InputItem
	}{
		{"empty type", []appwire.InputItem{{Text: "legacy"}}},
		{"legacy text", []appwire.InputItem{{Type: "input_text", Text: "legacy"}}},
		{"legacy image", []appwire.InputItem{{Type: "input_image", Data: []byte("legacy")}}},
		{"unsupported", []appwire.InputItem{{Type: "audio", Data: []byte("unsupported")}}},
	}
	for _, invalid := range invalidInputs {
		t.Run(invalid.name, func(t *testing.T) {
			sess := newActivePayloadSession(t)
			calls := []struct {
				name string
				call func() error
			}{
				{"start", func() error {
					_, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "start", Input: invalid.input})
					return err
				}},
				{"steer", func() error {
					_, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "steer", Input: invalid.input})
					return err
				}},
				{"queue", func() error {
					_, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "queue", Input: invalid.input})
					return err
				}},
				{"drain", func() error {
					_, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{ClientMutationID: "drain", Input: invalid.input})
					return err
				}},
			}
			for _, call := range calls {
				t.Run(call.name, func(t *testing.T) {
					requireWireCode(t, call.call(), appwire.CodeInvalidParams)
				})
			}
			if snapshot := sess.clientMutations.Snapshot(); len(snapshot.Journal) != 0 {
				t.Fatalf("invalid inputs reached durable journal: %#v", snapshot.Journal)
			}
		})
	}
	// Selection-only and mixed text/image/skill input are canonical shapes the
	// daemon boundary accepts: the selections ride the durable payload, queue,
	// and pending execution unchanged, with the journal's normalized JSON
	// payload hash covering them.
	validInputs := []struct {
		name  string
		input []appwire.InputItem
	}{
		{"selection-only", []appwire.InputItem{{Type: "skill", Name: "pkg:probe"}}},
		{"mixed text image skill", []appwire.InputItem{
			{Type: "text", Text: "REQUEST_612"},
			{Type: "image", MediaType: "image/png", Data: []byte("png-bytes"), Name: "proof.png"},
			{Type: "skill", Name: "pkg:probe"},
		}},
	}
	for _, valid := range validInputs {
		t.Run(valid.name, func(t *testing.T) {
			assertAccepted := func(t *testing.T, sess *Session, mutationID string, got []appwire.InputItem) {
				t.Helper()
				if !reflect.DeepEqual(got, valid.input) {
					t.Fatalf("accepted input = %#v, want %#v", got, valid.input)
				}
				record := sess.clientMutations.Snapshot().Journal[mutationID]
				if len(record.Payload) == 0 {
					t.Fatal("accepted mutation has no journal payload")
				}
				if record.PayloadHash != sha256Hex(record.Payload) {
					t.Fatalf("journal payload hash = %q, want sha256 of the stored payload", record.PayloadHash)
				}
				var decoded struct {
					Input []appwire.InputItem `json:"input"`
				}
				if err := json.Unmarshal(record.Payload, &decoded); err != nil {
					t.Fatalf("decode journal payload: %v", err)
				}
				if !reflect.DeepEqual(decoded.Input, valid.input) {
					t.Fatalf("journal payload input = %#v, want %#v", decoded.Input, valid.input)
				}
			}
			t.Run("start", func(t *testing.T) {
				sess := newQueuePersistTestSession(t, t.TempDir())
				defer sess.Close()
				if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "start", Input: valid.input}); err != nil {
					t.Fatalf("AcceptClientMutationStart: %v", err)
				}
				assertAccepted(t, sess, "start", sess.clientMutations.Snapshot().PendingExecutions["start"].Input)
			})
			t.Run("steer", func(t *testing.T) {
				sess := newActivePayloadSession(t)
				if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "steer", Input: valid.input}); err != nil {
					t.Fatalf("AcceptClientMutationSteer: %v", err)
				}
				assertAccepted(t, sess, "steer", sess.clientMutations.Snapshot().PendingExecutions["steer"].Input)
			})
			t.Run("queue", func(t *testing.T) {
				sess := newActivePayloadSession(t)
				if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "queue", Input: valid.input}); err != nil {
					t.Fatalf("AcceptClientMutationQueue: %v", err)
				}
				snapshot := sess.clientMutations.Snapshot()
				if len(snapshot.InputQueue) != 1 {
					t.Fatalf("durable queue length = %d, want 1", len(snapshot.InputQueue))
				}
				assertAccepted(t, sess, "queue", snapshot.InputQueue[0].Input)
			})
			t.Run("drain", func(t *testing.T) {
				sess := newActivePayloadSession(t)
				if _, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
					ClientMutationID:      "drain",
					ExpectedQueueRevision: 0,
					Input:                 valid.input,
				}); err != nil {
					t.Fatalf("AcceptClientMutationDrainAsSteer: %v", err)
				}
				assertAccepted(t, sess, "drain", sess.clientMutations.Snapshot().PendingExecutions["drain"].Input)
			})
		})
	}
}

func TestClientMutation_SkillInputRoundTrip(t *testing.T) {
	t.Parallel()
	items := []appwire.InputItem{{Type: "text", Text: "REQUEST_612"}, {Type: "skill", Name: "pkg:probe"}}
	normalized, err := appwire.NormalizeMutationInput(items)
	if err != nil {
		t.Fatal(err)
	}
	input := queuedInputFromClientMutation(mutationstore.QueueEntry{Input: normalized.Items})
	got := clientMutationInput(input.Text, input.Images, input.SkillNames)
	if !reflect.DeepEqual(got, items) {
		t.Fatalf("round-trip=%#v", got)
	}
}

func TestClientMutation_DrainRejectsSemanticallyEmptyExtraInputWithEmptyQueue(t *testing.T) {
	t.Parallel()
	sess := newActivePayloadSession(t)

	_, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
		ClientMutationID:      "empty-drain",
		ExpectedQueueRevision: 0,
		Input:                 []appwire.InputItem{{Type: "text", Text: " \t\n "}},
	})
	assertClientMutationConflict(t, err)
	if steering := sess.SteeringQueueSnapshot(); len(steering) != 0 {
		t.Fatalf("empty drain produced steering: %#v", steering)
	}
}

func TestClientMutation_CanonicalTextAndImagePayloadsArePreserved(t *testing.T) {
	t.Parallel()
	input := []appwire.InputItem{
		{Type: "text", Text: "canonical text"},
		{Type: "image", MediaType: "image/png", Data: []byte{1, 2, 3}, Name: "proof.png", Metadata: map[string]string{"source": "test"}},
	}
	assertInput := func(t *testing.T, got []appwire.InputItem) {
		t.Helper()
		if len(got) != 2 || got[0].Type != "text" || got[0].Text != "canonical text" ||
			got[1].Type != "image" || got[1].MediaType != "image/png" || got[1].Name != "proof.png" ||
			!slices.Equal(got[1].Data, []byte{1, 2, 3}) || got[1].Metadata["source"] != "test" {
			t.Fatalf("canonical payload = %#v", got)
		}
	}

	t.Run("start", func(t *testing.T) {
		sess := newQueuePersistTestSession(t, t.TempDir())
		defer sess.Close()
		if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "canonical-start", Input: input}); err != nil {
			t.Fatalf("AcceptClientMutationStart: %v", err)
		}
		assertInput(t, sess.clientMutations.Snapshot().PendingExecutions["canonical-start"].Input)
	})
	t.Run("steer", func(t *testing.T) {
		sess := newActivePayloadSession(t)
		if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "canonical-steer", Input: input}); err != nil {
			t.Fatalf("AcceptClientMutationSteer: %v", err)
		}
		assertInput(t, sess.clientMutations.Snapshot().PendingExecutions["canonical-steer"].Input)
	})
	t.Run("queue", func(t *testing.T) {
		sess := newActivePayloadSession(t)
		if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "canonical-queue", Input: input}); err != nil {
			t.Fatalf("AcceptClientMutationQueue: %v", err)
		}
		assertInput(t, sess.clientMutations.Snapshot().InputQueue[0].Input)
	})
}

func TestQueuedInputFromClientMutation(t *testing.T) {
	t.Parallel()
	t.Run("text only", func(t *testing.T) {
		entry := mutationstore.QueueEntry{
			ID:    "q_1",
			Input: []appwire.InputItem{{Type: "text", Text: "hello"}},
		}
		queued := queuedInputFromClientMutation(entry)
		if queued.ID != "q_1" {
			t.Fatalf("id = %q", queued.ID)
		}
		if queued.Text != "hello" {
			t.Fatalf("text = %q", queued.Text)
		}
		if len(queued.Images) != 0 {
			t.Fatalf("expected no images")
		}
	})
	t.Run("image only", func(t *testing.T) {
		entry := mutationstore.QueueEntry{
			Input: []appwire.InputItem{
				{Type: "image", MediaType: "image/png", Data: []byte("imgdata"), Name: "test.png"},
			},
		}
		queued := queuedInputFromClientMutation(entry)
		if len(queued.Images) != 1 {
			t.Fatalf("expected 1 image, got %d", len(queued.Images))
		}
		if queued.Images[0].MediaType != "image/png" {
			t.Fatalf("mediaType = %q", queued.Images[0].MediaType)
		}
		if string(queued.Images[0].Data) != "imgdata" {
			t.Fatalf("data = %q", string(queued.Images[0].Data))
		}
		if queued.Images[0].Name != "test.png" {
			t.Fatalf("name = %q", queued.Images[0].Name)
		}
	})
	t.Run("text and image", func(t *testing.T) {
		entry := mutationstore.QueueEntry{
			Input: []appwire.InputItem{
				{Type: "text", Text: "desc"},
				{Type: "image", MediaType: "image/jpeg", Data: []byte("jpg"), Name: "photo.jpg"},
			},
		}
		queued := queuedInputFromClientMutation(entry)
		if queued.Text != "desc" {
			t.Fatalf("text = %q", queued.Text)
		}
		if len(queued.Images) != 1 {
			t.Fatalf("expected 1 image")
		}
	})
	t.Run("empty input", func(t *testing.T) {
		queued := queuedInputFromClientMutation(mutationstore.QueueEntry{})
		if queued.Text != "" || len(queued.Images) != 0 {
			t.Fatalf("expected empty queued input")
		}
	})
	t.Run("unknown type ignored", func(t *testing.T) {
		entry := mutationstore.QueueEntry{
			Input: []appwire.InputItem{{Type: "unknown", Text: "ignored"}},
		}
		queued := queuedInputFromClientMutation(entry)
		if queued.Text != "" {
			t.Fatalf("expected empty text for unknown type")
		}
	})
	t.Run("multiple text items concatenated", func(t *testing.T) {
		entry := mutationstore.QueueEntry{
			Input: []appwire.InputItem{
				{Type: "text", Text: "hello "},
				{Type: "text", Text: "world"},
			},
		}
		queued := queuedInputFromClientMutation(entry)
		if queued.Text != "hello world" {
			t.Fatalf("text = %q, want 'hello world'", queued.Text)
		}
	})
}

func TestClientMutationInput(t *testing.T) {
	t.Parallel()
	t.Run("text only", func(t *testing.T) {
		input := clientMutationInput("hello", nil, nil)
		if len(input) != 1 {
			t.Fatalf("expected 1 item, got %d", len(input))
		}
		if input[0].Type != "text" || input[0].Text != "hello" {
			t.Fatalf("input[0] = %+v", input[0])
		}
	})
	t.Run("images only", func(t *testing.T) {
		images := []ImageAttachment{
			{MediaType: "image/png", Data: []byte("data1"), Name: "a.png"},
			{MediaType: "image/jpeg", Data: []byte("data2"), Name: "b.jpg"},
		}
		input := clientMutationInput("", images, nil)
		if len(input) != 2 {
			t.Fatalf("expected 2 items, got %d", len(input))
		}
		if input[0].Type != "image" || input[0].MediaType != "image/png" {
			t.Fatalf("input[0] = %+v", input[0])
		}
		// Verify data is copied (not shared)
		input[0].Data[0] = 'X'
		if images[0].Data[0] == 'X' {
			t.Fatalf("expected data to be copied")
		}
	})
	t.Run("empty", func(t *testing.T) {
		input := clientMutationInput("", nil, nil)
		if len(input) != 0 {
			t.Fatalf("expected 0 items, got %d", len(input))
		}
	})
	t.Run("text and images", func(t *testing.T) {
		images := []ImageAttachment{{MediaType: "image/png", Data: []byte("img"), Name: "x.png"}}
		input := clientMutationInput("hello", images, nil)
		if len(input) != 2 {
			t.Fatalf("expected 2 items, got %d", len(input))
		}
		if input[0].Type != "text" || input[1].Type != "image" {
			t.Fatalf("expected text then image")
		}
	})
}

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
	object := func(scope string, raw any) map[string]any {
		t.Helper()
		value, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("%s = %#v, want object", scope, raw)
		}
		return value
	}
	assertSnakeCaseStorageKeys(t, "snapshot", snapshot)
	pendingExecutions := object("pending_executions", snapshot["pending_executions"])
	pending := object("pending execution "+mutationID, pendingExecutions[mutationID])
	assertSnakeCaseStorageKeys(t, "pending execution", pending)
	journal := object("journal", snapshot["journal"])
	for mutationID, raw := range journal {
		record := object("journal record "+mutationID, raw)
		assertSnakeCaseStorageKeys(t, "journal record", record)
		if preconditions, present := record["preconditions"]; present {
			assertSnakeCaseStorageKeys(t, "journal preconditions", object("preconditions "+mutationID, preconditions))
		}
	}
	rejected := object("journal rejection "+rejectedMutationID, journal[rejectedMutationID])
	rejection := object("rejection", rejected["rejection"])
	assertSnakeCaseStorageKeys(t, "rejection", rejection)
	rejectionData := object("rejection data", rejection["data"])
	assertSnakeCaseStorageKeys(t, "rejection data", rejectionData)
	inputQueue, ok := snapshot["input_queue"].([]any)
	if !ok || len(inputQueue) != 1 {
		t.Fatalf("input_queue = %#v, want one entry", snapshot["input_queue"])
	}
	queueEntry := object("input_queue entry", inputQueue[0])
	assertSnakeCaseStorageKeys(t, "input queue entry", queueEntry)
	budgetReservations := object("budget_reservations", snapshot["budget_reservations"])
	for mutationID, raw := range budgetReservations {
		reservation := object("budget reservation "+mutationID, raw)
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

// TestClientMutationStatusEmptyIsNonNil pins the wire shape a reconnecting
// client settles against: a target that knows none of the named mutations
// answers with an empty receipts array, which serializes as [] and never null.
func TestClientMutationStatusEmptyIsNonNil(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)
	defer s.Close()

	for _, tc := range []struct {
		name string
		ids  []string
	}{
		{"unknown ids", []string{"cm-never-journaled"}},
		{"no ids", nil},
	} {
		live := s.ClientMutationStatus(tc.ids)
		if live == nil {
			t.Fatalf("%s: ClientMutationStatus returned nil receipts", tc.name)
		}
		if len(live) != 0 {
			t.Fatalf("%s: ClientMutationStatus = %+v, want no receipts", tc.name, live)
		}
		encoded, err := json.Marshal(appwire.MutationStatusResponse{Receipts: live})
		if err != nil {
			t.Fatalf("%s: marshal status response: %v", tc.name, err)
		}
		if got, want := string(encoded), `{"receipts":[]}`; got != want {
			t.Fatalf("%s: status response = %s, want %s", tc.name, got, want)
		}
	}

	// An absent journal store answers the same way as one that never saw the id.
	durable, err := ReadPersistedClientMutationStatus(t.TempDir(), s.ID(), []string{"cm-never-journaled"})
	if err != nil {
		t.Fatalf("ReadPersistedClientMutationStatus: %v", err)
	}
	if durable == nil {
		t.Fatal("ReadPersistedClientMutationStatus returned nil receipts for an absent journal")
	}
	if len(durable) != 0 {
		t.Fatalf("ReadPersistedClientMutationStatus = %+v, want no receipts", durable)
	}
	encoded, err := json.Marshal(appwire.MutationStatusResponse{Receipts: durable})
	if err != nil {
		t.Fatalf("marshal persisted status response: %v", err)
	}
	if got, want := string(encoded), `{"receipts":[]}`; got != want {
		t.Fatalf("persisted status response = %s, want %s", got, want)
	}
}

// TestClientMutationProjectionCarriesFileCounts pins the read projection a
// reconnecting client uses: FileCounts is nil while every entry has none, and
// FIFO-aligned with Preview once one entry carries a file.
func TestClientMutationProjectionCarriesFileCounts(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)
	defer s.Close()

	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "cm-projection-text",
		Input:            []appwire.InputItem{{Type: "text", Text: "no files here"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue(text): %v", err)
	}
	queue, _ := s.ClientMutationProjection()
	if queue.FileCounts != nil {
		t.Fatalf("FileCounts = %v for an all-text queue, want nil", queue.FileCounts)
	}
	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "cm-projection-file",
		Input:            fileInputMutation("with a file", "projection.csv", []byte("projected"), "2"),
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue(file): %v", err)
	}
	queue, _ = s.ClientMutationProjection()
	if !reflect.DeepEqual(queue.FileCounts, []int{0, 1}) {
		t.Fatalf("FileCounts = %v, want [0 1] aligned with Preview %v", queue.FileCounts, queue.Preview)
	}
}

// TestClientMutationQueuedFileProjectionCarriesStagedSize pins the pending
// projection a second client reads: the queued file item states the size the
// daemon staged, because the client's own wire input drops size as local
// outbox identity.
func TestClientMutationQueuedFileProjectionCarriesStagedSize(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)
	defer s.Close()

	data := []byte("a,b\n1,2\n")
	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "cm-file-size",
		Input:            fileInputMutation("size me", "sized.csv", data, "2"),
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	item := projectedPendingFiles(t, s, "cm-file-size", "sized.csv")["sized.csv"]
	if got, want := item.Metadata["size"], strconv.Itoa(len(data)); got != want {
		t.Fatalf("pending file item size = %q, want %q (%+v)", got, want, item)
	}
}

// TestClientMutationFileProjectionCarriesAttachmentReferenceAndHash pins the
// queued and promoted projections a second client reads: each projected
// {type:"file"} item carries the staged upload's path and content hash beside
// its marker and size, so that client can fetch the bytes on demand.
func TestClientMutationFileProjectionCarriesAttachmentReferenceAndHash(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)
	defer s.Close()

	data := []byte("a,b\n1,2\n")
	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "cm-file-identity",
		Input:            fileInputMutation("review (attached file 2: review.csv)", "review.csv", data, "2"),
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	wantPath := s.clientMutations.Snapshot().Journal["cm-file-identity"].Files[0].Path
	if wantPath == "" {
		t.Fatal("staged file has no materialized path")
	}
	assertProjected := func(t *testing.T, item appwire.InputItem) {
		t.Helper()
		if item.Path != wantPath {
			t.Errorf("projected file path = %q, want %q (%+v)", item.Path, wantPath, item)
		}
		if got, want := item.Metadata["sha"], sha256Hex(data); got != want {
			t.Errorf("projected file sha = %q, want %q (%+v)", got, want, item)
		}
		if got, want := item.Metadata["size"], strconv.Itoa(len(data)); got != want {
			t.Errorf("projected file size = %q, want %q (%+v)", got, want, item)
		}
		if len(item.Data) != 0 {
			t.Errorf("projected file carries inline bytes: %+v", item)
		}
	}

	queued := projectedPendingFiles(t, s, "cm-file-identity", "review.csv")["review.csv"]
	assertProjected(t, queued)

	entryID := s.clientMutations.Snapshot().InputQueue[0].ID
	if _, err := s.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{
		ClientMutationID: "cm-file-identity-promoted",
		Index:            0,
		ExpectedEntryID:  entryID,
	}); err != nil {
		t.Fatalf("AcceptClientMutationPromoteQueuedAsSteer: %v", err)
	}
	promoted := projectedPendingFiles(t, s, "cm-file-identity-promoted", "review.csv")["review.csv"]
	assertProjected(t, promoted)
}

// TestClientMutationClaimedFileProjectionCarriesStagedSize covers the
// in-flight arm: a claimed queued turn keeps the client's own sizeless input
// echo, so its size comes from the durable descriptor rather than the queue
// entry's input.
func TestClientMutationClaimedFileProjectionCarriesStagedSize(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)
	defer s.Close()

	data := []byte("claimed bytes")
	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "cm-file-claimed",
		Input:            fileInputMutation("claim me", "claimed.csv", data, "5"),
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	if claimed := s.popQueueHead(); claimed.ClientMutationID != "cm-file-claimed" {
		t.Fatalf("popQueueHead claimed = %#v", claimed)
	}
	item := projectedPendingFiles(t, s, "cm-file-claimed", "claimed.csv")["claimed.csv"]
	if got, want := item.Metadata["size"], strconv.Itoa(len(data)); got != want {
		t.Fatalf("claimed pending file item size = %q, want %q (%+v)", got, want, item)
	}
}

// TestClientMutationProjectionPairsFileSizesWithTheirItems pins that a
// projection with several files attributes each size to its own attachment.
func TestClientMutationProjectionPairsFileSizesWithTheirItems(t *testing.T) {
	t.Parallel()
	s := newServedMutationSession(t)
	defer s.Close()

	first := []byte("first,1\nsecond,2\n")
	second := []byte("x,y\n")
	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "cm-file-pairing",
		Input: []appwire.InputItem{
			{Type: "text", Text: "compare (attached file 1: first.csv) and (attached file 2: second.csv)"},
			{Type: "file", Name: "first.csv", MediaType: "text/csv", Data: first, Metadata: map[string]string{"marker": "1"}},
			{Type: "file", Name: "second.csv", MediaType: "text/csv", Data: second, Metadata: map[string]string{"marker": "2"}},
		},
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	files := projectedPendingFiles(t, s, "cm-file-pairing", "first.csv", "second.csv")
	for name, data := range map[string][]byte{"first.csv": first, "second.csv": second} {
		item := files[name]
		if got, want := item.Metadata["size"], strconv.Itoa(len(data)); got != want {
			t.Errorf("%s pending file size = %q, want %q (%+v)", name, got, want, item)
		}
	}
}

// TestClientMutationReceiptsSkipsInFlightAndRejected pins which journal states
// settle a reconnecting client. An in-flight mutation may still be settled by
// its retry, and a rejected one was never accepted; a client that never saw its
// acceptance receipt must retry rather than believe it landed. Applied and
// terminal records are settled and reported.
func TestClientMutationReceiptsSkipsInFlightAndRejected(t *testing.T) {
	t.Parallel()
	snapshot := mutationstore.Snapshot{Journal: map[string]mutationstore.Record{
		"cm-in-flight": {
			ClientMutationID: "cm-in-flight",
			OperationState:   mutationstore.OperationInFlight,
		},
		"cm-rejected": {
			ClientMutationID: "cm-rejected",
			OperationState:   mutationstore.OperationRejected,
			Rejection:        &mutationstore.Rejection{Code: 400},
		},
		"cm-applied": {
			ClientMutationID: "cm-applied",
			OperationState:   mutationstore.OperationApplied,
			StableTurnID:     "turn-applied",
			ProjectionState:  appwire.MutationProjectionPending,
		},
		"cm-terminal": {
			ClientMutationID: "cm-terminal",
			OperationState:   mutationstore.OperationTerminal,
			StableTurnID:     "turn-terminal",
			ProjectionState:  appwire.MutationProjectionRemoved,
		},
	}}
	receipts := clientMutationReceipts("sess", snapshot, []string{
		"cm-in-flight", "cm-rejected", "cm-applied", "cm-terminal",
	})
	if len(receipts) != 2 {
		t.Fatalf("clientMutationReceipts = %+v, want only the applied and terminal records", receipts)
	}
	if receipts[0].ClientMutationID != "cm-applied" || receipts[0].TurnID != "turn-applied" {
		t.Fatalf("first receipt = %+v, want the applied record", receipts[0])
	}
	if receipts[1].ClientMutationID != "cm-terminal" || receipts[1].TurnID != "turn-terminal" {
		t.Fatalf("second receipt = %+v, want the terminal record", receipts[1])
	}
}

func TestClientMutationProjectionNilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	queue, pending := s.ClientMutationProjection()
	if queue.Depth != 0 {
		t.Fatalf("expected depth 0, got %d", queue.Depth)
	}
	if pending != nil {
		t.Fatalf("expected nil pending")
	}
}

func TestClientMutationProjectionNilStore(t *testing.T) {
	t.Parallel()
	s := &Session{}
	queue, pending := s.ClientMutationProjection()
	if queue.Depth != 0 {
		t.Fatalf("expected depth 0, got %d", queue.Depth)
	}
	if pending != nil {
		t.Fatalf("expected nil pending")
	}
}

// clientMutationProjectionCase drives one mutation method to acceptance and
// reports the receipt it produced.
type clientMutationProjectionCase struct {
	method string
	want   appwire.MutationProjectionState
	accept func(t *testing.T, sess *Session) appwire.MutationReceipt
	// projected is false for the two terminal methods. Interrupt and cancel
	// describe an effect that is already complete, so neither leaves a pending
	// entry for ClientMutationProjection to report.
	projected bool
}

func clientMutationProjectionCases() []clientMutationProjectionCase {
	const activeTurn = "turn_1"
	text := []appwire.InputItem{{Type: "text", Text: "projection state under test"}}

	// queueOne parks one entry so promote and cancel have something to act on,
	// under an ID distinct from the mutation whose receipt is asserted.
	queueOne := func(t *testing.T, sess *Session, id string) {
		t.Helper()
		if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
			ClientMutationID: id,
			Input:            text,
		}); err != nil {
			t.Fatalf("seed queue entry: %v", err)
		}
	}

	return []clientMutationProjectionCase{
		{
			method: "start", want: appwire.MutationProjectionPending, projected: true,
			accept: func(t *testing.T, sess *Session) appwire.MutationReceipt {
				t.Helper()
				resp, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
					ClientMutationID: "subject", Input: text,
				})
				if err != nil {
					t.Fatalf("AcceptClientMutationStart: %v", err)
				}
				return resp.Receipt
			},
		},
		{
			method: "steer", want: appwire.MutationProjectionPending, projected: true,
			accept: func(t *testing.T, sess *Session) appwire.MutationReceipt {
				t.Helper()
				setTestClientMutationActiveTurn(t, sess, activeTurn)
				resp, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
					ClientMutationID: "subject", Input: text,
				})
				if err != nil {
					t.Fatalf("AcceptClientMutationSteer: %v", err)
				}
				return resp.Receipt
			},
		},
		{
			method: "queue", want: appwire.MutationProjectionPending, projected: true,
			accept: func(t *testing.T, sess *Session) appwire.MutationReceipt {
				t.Helper()
				setTestClientMutationActiveTurn(t, sess, activeTurn)
				resp, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
					ClientMutationID: "subject", Input: text,
				})
				if err != nil {
					t.Fatalf("AcceptClientMutationQueue: %v", err)
				}
				return resp.Receipt
			},
		},
		{
			method: "drain", want: appwire.MutationProjectionPending, projected: true,
			accept: func(t *testing.T, sess *Session) appwire.MutationReceipt {
				t.Helper()
				setTestClientMutationActiveTurn(t, sess, activeTurn)
				resp, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
					ClientMutationID:      "subject",
					ExpectedQueueRevision: 0,
					Input:                 text,
				})
				if err != nil {
					t.Fatalf("AcceptClientMutationDrainAsSteer: %v", err)
				}
				return resp.Receipt
			},
		},
		{
			method: "promote", want: appwire.MutationProjectionPending, projected: true,
			accept: func(t *testing.T, sess *Session) appwire.MutationReceipt {
				t.Helper()
				setTestClientMutationActiveTurn(t, sess, activeTurn)
				queueOne(t, sess, "queued-for-promote")
				resp, err := sess.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{
					ClientMutationID: "subject", Index: 0,
				})
				if err != nil {
					t.Fatalf("AcceptClientMutationPromoteQueuedAsSteer: %v", err)
				}
				return resp.Receipt
			},
		},
		{
			method: "interrupt", want: appwire.MutationProjectionReflected, projected: false,
			accept: func(t *testing.T, sess *Session) appwire.MutationReceipt {
				t.Helper()
				// Started for its side effect: an interrupt needs a turn running.
				_, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
					ClientMutationID: "start-before-interrupt", Input: text,
				})
				if err != nil {
					t.Fatalf("AcceptClientMutationStart: %v", err)
				}
				resp, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
					ClientMutationID: "subject",
				}, func() {})
				if err != nil {
					t.Fatalf("InterruptClientMutation: %v", err)
				}
				return resp.Receipt
			},
		},
		{
			method: "cancel", want: appwire.MutationProjectionRemoved, projected: false,
			accept: func(t *testing.T, sess *Session) appwire.MutationReceipt {
				t.Helper()
				setTestClientMutationActiveTurn(t, sess, activeTurn)
				queueOne(t, sess, "queued-for-cancel")
				resp, err := sess.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{
					ClientMutationID: "subject", Index: 0,
				})
				if err != nil {
					t.Fatalf("AcceptClientMutationCancelQueued: %v", err)
				}
				return resp.Receipt
			},
		},
	}
}

// TestClientMutation_InitialReceiptProjectionState pins the projection state a
// mutation reports at acceptance, before any transcript incorporation. Accepted
// input is durable but not yet visible in authoritative state, so it must read
// `pending`; a client that saw `reflected` here would drop its optimistic copy
// while nothing had replaced it. Only interrupt and cancel describe an effect
// the authoritative state already carries.
func TestClientMutation_InitialReceiptProjectionState(t *testing.T) {
	t.Parallel()
	for _, tc := range clientMutationProjectionCases() {
		t.Run(tc.method, func(t *testing.T) {
			sess := newQueuePersistTestSession(t, t.TempDir())
			defer sess.Close()

			receipt := tc.accept(t, sess)
			if receipt.ProjectionState != tc.want {
				t.Fatalf("%s receipt projection state = %q, want %q", tc.method, receipt.ProjectionState, tc.want)
			}
			mutation, found := projectedClientMutation(sess, "subject")
			if !tc.projected {
				// Assert the absence rather than skipping: a terminal method
				// that started leaving a pending entry would otherwise go
				// unnoticed here.
				if found {
					t.Fatalf("%s is terminal at acceptance but left a pending projection entry: %+v", tc.method, mutation)
				}
				return
			}
			if !found {
				t.Fatalf("%s left no pending projection entry for the accepted mutation", tc.method)
			}
			if mutation.ProjectionState != tc.want {
				t.Fatalf("%s projected state = %q, want %q", tc.method, mutation.ProjectionState, tc.want)
			}
		})
	}
}

// TestClientMutation_PendingReceiptReplaysAfterRestart proves the pending state
// is durable rather than a property of the live acceptance path: a client that
// retries the same mutation ID after a daemon restart, still before
// incorporation, must be told the same thing it was told the first time.
func TestClientMutation_PendingReceiptReplaysAfterRestart(t *testing.T) {
	t.Parallel()
	for _, tc := range clientMutationProjectionCases() {
		if !tc.projected {
			continue
		}
		t.Run(tc.method, func(t *testing.T) {
			dir := t.TempDir()
			sess := newQueuePersistTestSession(t, dir)
			id := sess.ID()

			first := tc.accept(t, sess)
			if first.ProjectionState != tc.want {
				t.Fatalf("%s first receipt projection state = %q, want %q", tc.method, first.ProjectionState, tc.want)
			}
			sess.Close()

			restored := restoreQueuePersistTestSession(t, dir, id)
			defer restored.Close()

			replayed := tc.accept(t, restored)
			if replayed.Disposition != appwire.MutationDispositionReplayed {
				t.Fatalf("%s restart disposition = %q, want %q", tc.method, replayed.Disposition, appwire.MutationDispositionReplayed)
			}
			if replayed.ProjectionState != tc.want {
				t.Fatalf("%s replayed projection state = %q, want %q", tc.method, replayed.ProjectionState, tc.want)
			}
		})
	}
}

// TestPersistedClientMutationProjectionMatchesRestore kills a session at each
// point accepted input can be left unfinished and reads what its files still
// owe. The answer is the one the restored session gives, so a client that shows
// the waiting input before the resume sees nothing appear, vanish or double
// when the session comes back.
func TestPersistedClientMutationProjectionMatchesRestore(t *testing.T) {
	t.Parallel()
	const start, queue, steer = "cold-start", "cold-queue", "cold-steer"
	text := []appwire.InputItem{{Type: "text", Text: "unfinished"}}
	acceptStart := func(t *testing.T, sess *Session) {
		t.Helper()
		if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: start, Input: text}); err != nil {
			t.Fatalf("AcceptClientMutationStart: %v", err)
		}
	}
	acceptQueue := func(t *testing.T, sess *Session) {
		t.Helper()
		if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: queue, Input: text}); err != nil {
			t.Fatalf("AcceptClientMutationQueue: %v", err)
		}
	}
	claim := func(t *testing.T, sess *Session) queuedInput {
		t.Helper()
		claimed, ok, err := sess.claimClientMutationStart()
		if err != nil || !ok {
			t.Fatalf("claimClientMutationStart: ok=%v err=%v", ok, err)
		}
		return claimed
	}
	record := func(sess *Session, claimed queuedInput) error {
		return sess.acceptUserInput(withQueuedClientMutation(context.Background(), claimed), claimed.Text, claimed.Images, nil, false)
	}
	// failStart lets an accepted start fail and the process die at boundary of
	// recording that failure.
	failStart := func(t *testing.T, sess *Session, boundary string) {
		t.Helper()
		acceptStart(t, sess)
		claimed := claim(t, sess)
		sess.clientMutationPreAppendFailure = func(schema.Turn) error { return errors.New("append failed") }
		sess.clientMutationFailureRecoveryFault = func(reached string) error {
			if reached == boundary {
				return errors.New("crash")
			}
			return nil
		}
		if err := record(sess, claimed); err == nil {
			t.Fatal("acceptUserInput succeeded, want the crash")
		}
	}
	// setState puts one execution back to a state an earlier write left, for a
	// crash between the transcript append and the store's own mark.
	setState := func(t *testing.T, sess *Session, id, state string) {
		t.Helper()
		if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
			pending := snapshot.PendingExecutions[id]
			pending.ExecutionState = state
			pending.ProjectionState = appwire.MutationProjectionPending
			snapshot.PendingExecutions[id] = pending
			entry := snapshot.Journal[id]
			entry.ExecutionState = state
			entry.ProjectionState = appwire.MutationProjectionPending
			snapshot.Journal[id] = entry
			return nil
		}); err != nil {
			t.Fatalf("set %s to %s: %v", id, state, err)
		}
	}

	for _, tc := range []struct {
		name  string
		crash func(t *testing.T, sess *Session)
		want  []string
		// cutOff is the message of a turn the crash cut off: it is recorded, so
		// it does not wait, and its turn is still to be finished.
		cutOff []string
	}{
		{"nothing accepted", func(*testing.T, *Session) {}, nil, nil},
		{"accepted", func(t *testing.T, sess *Session) {
			acceptStart(t, sess)
			acceptQueue(t, sess)
		}, []string{queue, start}, nil},
		{"start claimed, not recorded", func(t *testing.T, sess *Session) {
			acceptStart(t, sess)
			claim(t, sess)
		}, []string{start}, nil},
		{"queued message claimed, not recorded", func(t *testing.T, sess *Session) {
			acceptQueue(t, sess)
			if claimed, err := sess.popQueueHeadRefusingPoison(); err != nil || claimed.ClientMutationID != queue {
				t.Fatalf("claimed %q, err %v; want the queued message", claimed.ClientMutationID, err)
			}
		}, []string{queue}, nil},
		{"start recorded, not marked", func(t *testing.T, sess *Session) {
			acceptStart(t, sess)
			acceptQueue(t, sess)
			if err := record(sess, claim(t, sess)); err != nil {
				t.Fatalf("acceptUserInput: %v", err)
			}
			setState(t, sess, start, "claimed")
		}, []string{queue}, []string{start}},
		{"start recorded and marked", func(t *testing.T, sess *Session) {
			acceptStart(t, sess)
			if err := record(sess, claim(t, sess)); err != nil {
				t.Fatalf("acceptUserInput: %v", err)
			}
		}, nil, []string{start}},
		{"start failed, failure not recorded", func(t *testing.T, sess *Session) {
			failStart(t, sess, "after_user")
		}, nil, []string{start}},
		{"start failed, nothing recorded", func(t *testing.T, sess *Session) {
			failStart(t, sess, "before_user")
		}, nil, []string{start}},
		{"steer not recorded", func(t *testing.T, sess *Session) {
			setTestClientMutationActiveTurn(t, sess, "turn_running")
			if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: steer, Input: text}); err != nil {
				t.Fatalf("AcceptClientMutationSteer: %v", err)
			}
		}, []string{steer}, nil},
		{"Stop accepted, not finished", func(t *testing.T, sess *Session) {
			acceptStart(t, sess)
			acceptQueue(t, sess)
			turnID := claim(t, sess).StableTurnID
			if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
				payload := json.RawMessage(`{"clientMutationId":"cold-stop"}`)
				hash := sha256.Sum256(payload)
				snapshot.Journal["cold-stop"] = mutationstore.Record{
					ClientMutationID:  "cold-stop",
					Method:            mutationstore.MethodInterrupt,
					OperationState:    mutationstore.OperationInFlight,
					ExecutionState:    "interruptRequested",
					ProjectionState:   appwire.MutationProjectionReflected,
					Payload:           payload,
					PayloadHash:       hex.EncodeToString(hash[:]),
					AttemptGeneration: 1,
				}
				snapshot.InterruptFence = &mutationstore.InterruptFence{ClientMutationID: "cold-stop", ExpectedTurnID: turnID}
				return nil
			}); err != nil {
				t.Fatalf("arm the interrupt fence: %v", err)
			}
		}, []string{queue}, nil},
		{"steer parked by a Stop", func(t *testing.T, sess *Session) {
			setTestClientMutationActiveTurn(t, sess, "turn_running")
			if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: steer, Input: text}); err != nil {
				t.Fatalf("AcceptClientMutationSteer: %v", err)
			}
			if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
				snapshot.SteeringHeld = true
				return nil
			}); err != nil {
				t.Fatalf("hold the steering: %v", err)
			}
		}, []string{steer}, nil},
		{"start behind a message parked by a Stop", func(t *testing.T, sess *Session) {
			acceptQueue(t, sess)
			acceptStart(t, sess)
			if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
				snapshot.QueueHeld = true
				return nil
			}); err != nil {
				t.Fatalf("hold the queue: %v", err)
			}
		}, []string{queue, start}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			sess := newQueuePersistTestSession(t, dir)
			defer sess.Close()
			if err := sess.ensureClientMutationStore(); err != nil {
				t.Fatalf("ensureClientMutationStore: %v", err)
			}
			tc.crash(t, sess)
			image := filepath.Join(t.TempDir(), "crashed")
			if err := os.CopyFS(image, os.DirFS(dir)); err != nil {
				t.Fatalf("copy the crash image: %v", err)
			}

			coldQueue, coldPending, err := ReadPersistedClientMutationProjection(t.Context(), image, sess.ID())
			if err != nil {
				t.Fatalf("ReadPersistedClientMutationProjection: %v", err)
			}
			var got []string
			for _, pending := range coldPending {
				got = append(got, pending.ClientMutationID)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("waiting input = %q, want %q", got, tc.want)
			}

			unfinished, runs, err := ReadPersistedUnfinishedInput(t.Context(), image, sess.ID())
			if err != nil {
				t.Fatalf("ReadPersistedUnfinishedInput: %v", err)
			}
			if want := slices.Sorted(slices.Values(slices.Concat(tc.want, tc.cutOff))); !slices.Equal(unfinished, want) {
				t.Errorf("unfinished input = %q, want %q", unfinished, want)
			}

			restored := restoreQueuePersistTestSession(t, image, sess.ID())
			defer restored.Close()
			if want := restored.hasRunnableClientMutationStart() || restored.hasPendingUserInputToRun(); runs != want {
				t.Errorf("unfinished input runs = %v before the resume, %v after it", runs, want)
			}
			restoredQueue, restoredPending := restored.ClientMutationProjection()
			if !reflect.DeepEqual(coldQueue, restoredQueue) {
				t.Errorf("queue before the resume = %+v\nafter it = %+v", coldQueue, restoredQueue)
			}
			if len(coldPending)+len(restoredPending) > 0 && !reflect.DeepEqual(coldPending, restoredPending) {
				t.Errorf("pending before the resume = %+v\nafter it = %+v", coldPending, restoredPending)
			}
		})
	}
}
