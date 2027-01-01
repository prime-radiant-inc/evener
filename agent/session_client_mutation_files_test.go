package agent

import (
	"bytes"
	"context"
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
	record := s.clientMutations.Snapshot().Journal["cm-file-start-gone"]
	if err := os.Remove(record.Files[0].Path); err != nil {
		t.Fatalf("remove scratch file: %v", err)
	}
	if err := s.acceptUserInput(withQueuedClientMutation(context.Background(), claimed), claimed.Text, claimed.Images, nil, false); err == nil {
		t.Fatal("acceptUserInput ran a turn whose scratch file is gone")
	}
	record = s.clientMutations.Snapshot().Journal["cm-file-start-gone"]
	if record.OperationState != mutationstore.OperationTerminal || record.ExecutionState != "failed" {
		t.Fatalf("missing-file start left operation=%q execution=%q, want terminal/failed", record.OperationState, record.ExecutionState)
	}
	if _, pending := s.clientMutations.Snapshot().PendingExecutions["cm-file-start-gone"]; pending {
		t.Fatal("missing-file start is still pending and would be requeued")
	}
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
	record := s.clientMutations.Snapshot().Journal["cm-file-queue-gone"]
	if err := os.Remove(record.Files[0].Path); err != nil {
		t.Fatalf("remove scratch file: %v", err)
	}
	if err := s.acceptUserInput(withQueuedClientMutation(context.Background(), claimed), claimed.Text, claimed.Images, nil, false); err == nil {
		t.Fatal("acceptUserInput ran a queued turn whose scratch file is gone")
	}
	record = s.clientMutations.Snapshot().Journal["cm-file-queue-gone"]
	if record.OperationState != mutationstore.OperationTerminal || record.ExecutionState != "failed" {
		t.Fatalf("missing-file queue left operation=%q execution=%q, want terminal/failed", record.OperationState, record.ExecutionState)
	}
	if _, pending := s.clientMutations.Snapshot().PendingExecutions["cm-file-queue-gone"]; pending {
		t.Fatal("missing-file queue mutation is still pending and would be requeued")
	}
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
	record := s.clientMutations.Snapshot().Journal["cm-file-steer-gone"]
	if err := os.Remove(record.Files[0].Path); err != nil {
		t.Fatalf("remove scratch file: %v", err)
	}
	s.mu.Lock()
	msg := s.inbox.SteeringSnapshot()[0]
	s.mu.Unlock()
	if got := s.consumeSteeringMessage(msg); got != steeringRetired {
		t.Fatalf("consumeSteeringMessage = %v, want steeringRetired", got)
	}
	record = s.clientMutations.Snapshot().Journal["cm-file-steer-gone"]
	if record.OperationState != mutationstore.OperationTerminal || record.ExecutionState != "failed" {
		t.Fatalf("missing-file steer left operation=%q execution=%q, want terminal/failed", record.OperationState, record.ExecutionState)
	}
	snapshot := s.clientMutations.Snapshot()
	if _, pending := snapshot.PendingExecutions["cm-file-steer-gone"]; pending {
		t.Fatal("missing-file steer is still pending and would be requeued")
	}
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
