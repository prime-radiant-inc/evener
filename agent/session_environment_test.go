package agent

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/envctx"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/filetool"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/internal/workspace"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// ── Environment rollback ─────────────────────────────────────────────────────

type environmentSyncFailureFS struct {
	afero.Fs
	mu                         sync.Mutex
	failure                    error
	syncsBeforeFailure         int
	rollbackFailure            error
	seekFailure                error
	writeFailure               error
	writesBeforeFailure        int
	transferBeforeWriteFailure int
	onFailure                  func()
	onWriteFailure             func()
}

type environmentSyncFailureFile struct {
	afero.File
	fs *environmentSyncFailureFS
}

func (fs *environmentSyncFailureFS) OpenFile(name string, flag int, mode os.FileMode) (afero.File, error) {
	file, err := fs.Fs.OpenFile(name, flag, mode)
	if err != nil {
		return nil, err
	}
	return &environmentSyncFailureFile{File: file, fs: fs}, nil
}

func (file *environmentSyncFailureFile) Sync() error {
	file.fs.mu.Lock()
	if file.fs.syncsBeforeFailure > 0 {
		file.fs.syncsBeforeFailure--
		file.fs.mu.Unlock()
		return file.File.Sync()
	}
	failure := file.fs.failure
	file.fs.failure = nil
	onFailure := file.fs.onFailure
	file.fs.mu.Unlock()
	if failure != nil {
		if onFailure != nil {
			onFailure()
		}
		return failure
	}
	return file.File.Sync()
}

// Truncate is the writer's rollback of a failed durable append. Failing it
// leaves the entry's line in the file with nothing to say whether it landed.
func (file *environmentSyncFailureFile) Truncate(size int64) error {
	file.fs.mu.Lock()
	failure := file.fs.rollbackFailure
	file.fs.rollbackFailure = nil
	file.fs.mu.Unlock()
	if failure != nil {
		return failure
	}
	return file.File.Truncate(size)
}

// Write stops partway through the line it is given and then fails, which is the
// shape no rollback can undo.
func (file *environmentSyncFailureFile) Write(p []byte) (int, error) {
	file.fs.mu.Lock()
	failure := file.fs.writeFailure
	if failure != nil && file.fs.writesBeforeFailure > 0 {
		// Let this one through: the caller is aiming the fault at a later door
		// than the next one.
		file.fs.writesBeforeFailure--
		failure = nil
	} else {
		file.fs.writeFailure = nil
	}
	transfer := min(file.fs.transferBeforeWriteFailure, len(p))
	hook := file.fs.onWriteFailure
	file.fs.mu.Unlock()
	if failure == nil {
		return file.File.Write(p)
	}
	n, err := file.File.Write(p[:transfer])
	if err != nil {
		return n, err
	}
	if hook != nil {
		hook()
	}
	return n, failure
}

// Seek closes the writer's rollback after the truncate. Failing it reports the
// same indeterminate append over a transcript the truncate already emptied, so
// it drives the other half of the contract: an entry confirmed absent.
func (file *environmentSyncFailureFile) Seek(offset int64, whence int) (int64, error) {
	file.fs.mu.Lock()
	failure := file.fs.seekFailure
	file.fs.seekFailure = nil
	file.fs.mu.Unlock()
	if failure != nil {
		return 0, failure
	}
	return file.File.Seek(offset, whence)
}

func attachEnvironmentSyncFailure(t *testing.T, sess *Session, failure error, onFailure func()) {
	t.Helper()
	fs := attachEnvironmentFailureFS(t, sess)
	fs.mu.Lock()
	fs.failure = failure
	fs.onFailure = onFailure
	fs.mu.Unlock()
}

// attachEnvironmentAmbiguousWrite makes the next durable transcript write fail
// its sync and then fail the rollback that would take the entry back out.
func attachEnvironmentAmbiguousWrite(t *testing.T, sess *Session, syncFailure, rollbackFailure error) {
	t.Helper()
	fs := attachEnvironmentFailureFS(t, sess)
	fs.mu.Lock()
	fs.failure = syncFailure
	fs.rollbackFailure = rollbackFailure
	fs.mu.Unlock()
}

// attachEnvironmentRolledBackWrite makes the next durable transcript write fail
// its sync, lets the rollback truncate the entry back out, and then fails the
// seek that ends that rollback. The append reports an indeterminate outcome
// over a transcript the entry is genuinely gone from. The writer takes its own
// seek to EOF before each durable append, so arming this only once the sync has
// failed puts the fault on the rollback's seek rather than that one.
func attachEnvironmentRolledBackWrite(t *testing.T, sess *Session, syncFailure, seekFailure error) {
	t.Helper()
	fs := attachEnvironmentFailureFS(t, sess)
	fs.mu.Lock()
	fs.failure = syncFailure
	fs.onFailure = func() {
		fs.mu.Lock()
		fs.seekFailure = seekFailure
		fs.onFailure = nil
		fs.mu.Unlock()
	}
	fs.mu.Unlock()
}

// attachEnvironmentUnverifiableWrite makes the next durable transcript write
// fail its sync, fail the rollback that would take the entry back out, and then
// fail again on the durability barrier the reconciliation raises before reading
// the transcript back, leaving the entry's fate unknowable.
func attachEnvironmentUnverifiableWrite(t *testing.T, sess *Session, syncFailure, rollbackFailure, durabilityFailure error) {
	t.Helper()
	fs := attachEnvironmentFailureFS(t, sess)
	fs.mu.Lock()
	fs.failure = syncFailure
	fs.rollbackFailure = rollbackFailure
	fs.onFailure = func() {
		fs.mu.Lock()
		fs.failure = durabilityFailure
		fs.onFailure = nil
		fs.mu.Unlock()
	}
	fs.mu.Unlock()
}

// attachEnvironmentPoisoningWrite makes the next durable transcript write stop
// partway through its line and fails the rollback that would take those bytes
// back out, which is what leaves the writer refusing every later append.
func attachEnvironmentPoisoningWrite(t *testing.T, sess *Session, writeFailure, rollbackFailure error) {
	t.Helper()
	fs := attachEnvironmentFailureFS(t, sess)
	fs.mu.Lock()
	fs.writeFailure = writeFailure
	fs.transferBeforeWriteFailure = 12
	fs.rollbackFailure = rollbackFailure
	fs.mu.Unlock()
}

// attachEnvironmentFailureFS swaps in a writer over a faultable filesystem and
// returns it unarmed: attaching flushes held turns through the same file, so
// callers arm their faults only once the swap has settled.
func attachEnvironmentFailureFS(t *testing.T, sess *Session) *environmentSyncFailureFS {
	t.Helper()
	if err := sess.closeAttachedTranscript(); err != nil {
		t.Fatal(err)
	}
	fs := &environmentSyncFailureFS{Fs: afero.NewOsFs()}
	writer, _, err := transcript.OpenWriterForSessionWithFS(fs, sess.TranscriptPath(), sess.ID())
	if err != nil {
		t.Fatal(err)
	}
	sess.attachTranscript(writer, nil)
	return fs
}

// assertEnvironmentNotReemitted drives the turn after an append whose entry the
// session could not confirm gone, and requires the transcript to still carry
// only the entry the failed rollback left behind.
func assertEnvironmentNotReemitted(t *testing.T, sess *Session, retained []string) {
	t.Helper()
	assertEnvironmentTrackerMatchesModelHistory(t, sess)
	if err := sess.maybeAppendEnvironmentContext(); err != nil {
		t.Fatal(err)
	}
	if got := durableEnvironmentTurnIDs(t, sess); !reflect.DeepEqual(got, retained) {
		t.Fatalf("durable environment entries after the next turn = %v, want only the entry already in the transcript %v", got, retained)
	}
	assertEnvironmentTrackerMatchesModelHistory(t, sess)
}

// environmentEventTurnIDs lists the turn IDs the live ENVIRONMENT events in
// these carried, which is what a watching client projects.
func environmentEventTurnIDs(t *testing.T, drained []events.SessionEvent) []string {
	t.Helper()
	var ids []string
	for _, event := range drained {
		if event.Kind != events.EventEnvironment {
			continue
		}
		data, ok := event.Data.(events.EnvironmentData)
		if !ok {
			t.Fatalf("environment event data = %#v, want EnvironmentData", event.Data)
		}
		ids = append(ids, data.TurnID)
	}
	return ids
}

// historyEnvironmentTurnIDs lists the stable IDs of the ENVIRONMENT turns in
// the session's live model history.
func historyEnvironmentTurnIDs(sess *Session) []string {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	var ids []string
	for _, turn := range sess.history {
		if turn.Kind == schema.TurnEnvironment {
			ids = append(ids, turn.StableTurnID)
		}
	}
	return ids
}

// pairLogEnvironmentTurnIDs lists the ENVIRONMENT turns recorded in the
// append/write pair log, the forms a fold publication re-appends after its
// compaction markers. The pair log holds only refs, so the forms themselves
// are re-read from the transcript by ordinal — the same re-read the fold
// publication performs. The tail from position zero is every pair the log
// still holds.
func pairLogEnvironmentTurnIDs(t *testing.T, sess *Session) []string {
	t.Helper()
	sess.mu.Lock()
	refs := slices.Clone(sess.recorder.Tail(0))
	sess.mu.Unlock()
	var ids []string
	if len(refs) == 0 {
		return ids
	}
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), transcriptPath(sess.stateDir, sess.id), sess.stateDir)
	if err != nil {
		t.Fatalf("read transcript for pair log forms: %v", err)
	}
	for _, ref := range refs {
		if !ref.Recorded() {
			t.Fatalf("unrecorded pair ref in a stateful session's log: %+v", ref)
		}
		if ref.Ordinal() >= uint64(len(entries)) {
			t.Fatalf("pair ref ordinal %d beyond the transcript's %d entries", ref.Ordinal(), len(entries))
		}
		if turn := entries[ref.Ordinal()].Turn; turn.Kind == schema.TurnEnvironment {
			ids = append(ids, turn.StableTurnID)
		}
	}
	return ids
}

// assertEnvironmentTrackerMatchesModelHistory requires the environment tracker
// to describe exactly what the model has been shown: replaying the ENVIRONMENT
// blocks in history has to land on the tracker's own state. A tracker advanced
// past history renders every later observation as a diff against a baseline the
// model never received, which reads as a complete environment and is not one.
func assertEnvironmentTrackerMatchesModelHistory(t *testing.T, sess *Session) {
	t.Helper()
	sess.mu.Lock()
	defer sess.mu.Unlock()
	replayed := envctx.NewTracker(envctx.State{})
	for _, turn := range sess.history {
		if turn.Kind == schema.TurnEnvironment {
			replayed.ReplayBlock(turn.Message.Text())
		}
	}
	if got, want := sess.envTracker.State(), replayed.State(); !reflect.DeepEqual(got, want) {
		t.Fatalf("environment tracker state = %+v, want the %+v the model's history accounts for", got, want)
	}
}

// assertDurableSequenceStrictlyIncreases requires every entry a reader of the
// session's transcript sees to carry its own sequence number. A retained entry
// from a rollback that could not remove it still spends its seq, so the turns
// the session goes on to write must not land on top of it.
func assertDurableSequenceStrictlyIncreases(t *testing.T, sess *Session) {
	t.Helper()
	data, err := transcriptview.ReadTranscriptFull(context.Background(), sess.TranscriptPath(), "")
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i < len(data.Entries); i++ {
		if data.Entries[i].Seq <= data.Entries[i-1].Seq {
			t.Fatalf("transcript entry %d carries seq %d after seq %d, want a strictly greater sequence", i, data.Entries[i].Seq, data.Entries[i-1].Seq)
		}
	}
}

// durableEnvironmentTurnIDs lists the stable IDs of every ENVIRONMENT entry a
// reader of the session's transcript would see, in file order.
func durableEnvironmentTurnIDs(t *testing.T, sess *Session) []string {
	t.Helper()
	data, err := transcriptview.ReadTranscriptFull(context.Background(), sess.TranscriptPath(), "")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, entry := range data.Entries {
		if entry.Turn.Kind == schema.TurnEnvironment {
			ids = append(ids, entry.Turn.StableTurnID)
		}
	}
	return ids
}

func TestRestoreDeferredHookWaitsForEnvironmentDurability(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("ok") })
	sess := restoredSessionWithResumeHook(t, adapter)
	failure := errors.New("environment transcript durability failure")
	attachEnvironmentSyncFailure(t, sess, failure, nil)
	before := sessionHistoryText(sess)
	if _, err := sess.ProcessInput(t.Context(), "first", nil); !errors.Is(err, failure) {
		t.Fatalf("first input error = %v, want environment durability failure", err)
	}
	if after := sessionHistoryText(sess); after != before {
		t.Fatal("failed environment append changed model history before input acceptance")
	}
	sess.mu.Lock()
	pending := sess.pendingSessionStartKind != nil || sess.pendingSessionStartResult != nil
	sess.mu.Unlock()
	if !pending {
		t.Fatal("environment failure consumed the deferred resume hook")
	}
	if _, err := sess.ProcessInput(t.Context(), "retry", nil); err != nil {
		t.Fatal(err)
	}
	// These are opaque fixture payloads from the external hook, not prompt copy.
	if count := strings.Count(sessionHistoryText(sess), "RESUME_HOOK_CONTEXT"); count != 1 {
		t.Fatalf("resume hook payload deliveries = %d, want one", count)
	}
	if len(adapter.Requests()) != 1 {
		t.Fatalf("provider requests = %d, want one accepted retry", len(adapter.Requests()))
	}
	retained, err := transcriptview.ReadTranscriptFull(context.Background(), sess.TranscriptPath(), "")
	if err != nil {
		t.Fatal(err)
	}
	payloads := 0
	for _, entry := range retained.Entries {
		payloads += strings.Count(entry.Turn.Message.Text(), "RESUME_HOOK_CONTEXT")
	}
	if payloads != 1 {
		t.Fatalf("durable hook payload deliveries = %d, want one", payloads)
	}
}

func TestQueuedEnvironmentFailureReportsRollbackFailure(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	mutationID := "rollback-error"
	if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: mutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: "retry-input"}},
	}); err != nil {
		t.Fatal(err)
	}
	environmentFailure := errors.New("environment transcript durability failure")
	rollbackFailure := errors.New("queue rollback durability failure")
	var failRollback atomic.Bool
	sess.clientMutations.Faults.BeforeEffectSnapshotRename = func() error {
		if failRollback.Swap(false) {
			return rollbackFailure
		}
		return nil
	}
	attachEnvironmentSyncFailure(t, sess, environmentFailure, func() { failRollback.Store(true) })
	_, ran, err := sess.ProcessPendingUserInput(t.Context(), nil)
	if !ran || !errors.Is(err, environmentFailure) || !errors.Is(err, rollbackFailure) {
		t.Fatalf("queued attempt ran=%v error=%v; want both environment and rollback failures", ran, err)
	}
	snapshot := sess.clientMutations.Snapshot()
	if state := snapshot.Journal[mutationID].ExecutionState; state != "accepted" {
		t.Fatalf("unincorporated queued attempt execution state = %q, want accepted", state)
	}
	if _, pending := snapshot.PendingExecutions[mutationID]; pending {
		t.Fatal("failed queued attempt left a stranded pending execution")
	}
	// Turn completion returns an unincorporated claim even when the first
	// rollback failed. The original input remains available for a later retry.
	if sess.queueDepth() != 1 || len(snapshot.InputQueue) != 1 {
		t.Fatal("turn completion did not restore the claimed queue entry")
	}
	entry := snapshot.InputQueue[0]
	if entry.ClientMutationID != mutationID || len(entry.Input) != 1 || entry.Input[0].Text != "retry-input" {
		t.Fatalf("restored queue entry = %+v, want original mutation and input", entry)
	}
	if snapshot.ActiveTurnID != "" {
		t.Fatal("returned queue claim still owns the active turn")
	}
}

func TestQueuedEnvironmentFailureReturnsRunnableClaimAndWakesRetry(t *testing.T) {
	t.Parallel()
	sess := newTestSessionForEnvctx(t)
	var wakes atomic.Int32
	sess.SetPendingUserInputWakeFunc(func() { wakes.Add(1) })
	mutationID := "environment-queue-retry"
	if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: mutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: "queued retry payload"}},
	}); err != nil {
		t.Fatal(err)
	}
	wakes.Store(0)
	failure := errors.New("environment transcript durability failure")
	attachEnvironmentSyncFailure(t, sess, failure, nil)
	_, ran, err := sess.ProcessPendingUserInput(t.Context(), nil)
	if !ran || !errors.Is(err, failure) {
		t.Fatalf("queued attempt ran=%v error=%v, want environment durability failure", ran, err)
	}
	snapshot := sess.clientMutations.Snapshot()
	if snapshot.ActiveTurnID != "" {
		t.Fatalf("returned claim still owns active turn %q", snapshot.ActiveTurnID)
	}
	if _, pending := snapshot.PendingExecutions[mutationID]; pending {
		t.Fatal("returned claim still has a pending execution")
	}
	if sess.queueDepth() != 1 || len(snapshot.InputQueue) != 1 || snapshot.InputQueue[0].ClientMutationID != mutationID {
		t.Fatalf("returned queue=%+v, want original runnable mutation", snapshot.InputQueue)
	}
	if wakes.Load() == 0 {
		t.Fatal("restored queue did not wake its runner")
	}
	stableTurnID := snapshot.Journal[mutationID].StableTurnID
	_, ran, err = sess.ProcessPendingUserInput(t.Context(), nil)
	if !ran || err != nil {
		t.Fatalf("queued retry ran=%v error=%v, want accepted retry", ran, err)
	}
	snapshot = sess.clientMutations.Snapshot()
	if sess.queueDepth() != 0 || snapshot.ActiveTurnID != "" || snapshot.Journal[mutationID].StableTurnID != stableTurnID {
		t.Fatal("retry did not settle the original queued identity")
	}
	if count := countEnvironmentTurns(sess); count != 1 {
		t.Fatalf("environment turns=%d, want one durable retry", count)
	}
}

// TestEnvironmentAmbiguousWriteDoesNotDuplicateEntry: an environment append
// whose own fsync fails leaves the entry's line in the transcript, and
// AppendSynced's barrier (a second fsync, past the one-shot injected failure)
// then makes it durable — so the write succeeds and commits once. Rewinding the
// tracker there would make the next turn render the same observation again
// under a fresh identity, so the transcript would carry the environment twice
// and every reader projecting it show duplicate context; the barrier confirming
// the entry is what keeps it to one.
func TestEnvironmentAmbiguousWriteDoesNotDuplicateEntry(t *testing.T) {
	t.Parallel()
	sess := newTestSessionForEnvctx(t)
	syncFailure := errors.New("environment transcript durability failure")
	rollbackFailure := errors.New("environment transcript rollback failure")
	attachEnvironmentAmbiguousWrite(t, sess, syncFailure, rollbackFailure)

	// AppendSynced records the entry, then its barrier (a second fsync, past the
	// one-shot injected failure) makes it durable — so the write succeeds and
	// commits, no error. TestEnvironmentAmbiguousWriteCommitsConfirmedEntry owns
	// the commit contract in full; here it only has to stay at one entry.
	if err := sess.maybeAppendEnvironmentContext(); err != nil {
		t.Fatalf("ambiguous append error = %v, want nil: the barrier made the retained entry durable", err)
	}
	ambiguous := durableEnvironmentTurnIDs(t, sess)
	if len(ambiguous) != 1 || ambiguous[0] == "" {
		t.Fatalf("durable environment entries after the barrier = %v, want the one confirmed entry", ambiguous)
	}
	if got := countEnvironmentTurns(sess); got != 1 {
		t.Fatalf("model history environment turns after the confirmed append = %d, want the committed entry", got)
	}

	assertEnvironmentNotReemitted(t, sess, ambiguous)
	if got := countEnvironmentTurns(sess); got != 1 {
		t.Fatalf("model history environment turns after the next turn = %d, want no duplicate of the committed entry", got)
	}
}

// TestEnvironmentRolledBackWriteReemitsEntry is the NOT-RECORDED half of the
// contract. A rollback that truncates the entry away and then fails its closing
// seek records nothing — the line is gone — so AppendSynced returns a plain
// error (not ErrRetainedUnsynced), the pair appends nothing, and the tracker
// rewinds so the next turn re-emits the environment the session still owes the
// model. This is the case that DOES reject and re-emit, in contrast to a
// retained record (whole line in the file), which is adopted; an implementation
// that treated this absent entry as retained would keep the environment silent
// forever and fail here.
func TestEnvironmentRolledBackWriteReemitsEntry(t *testing.T) {
	t.Parallel()
	sess := newTestSessionForEnvctx(t)
	syncFailure := errors.New("environment transcript durability failure")
	seekFailure := errors.New("environment transcript rollback seek failure")
	attachEnvironmentRolledBackWrite(t, sess, syncFailure, seekFailure)

	err := sess.maybeAppendEnvironmentContext()
	if !errors.Is(err, syncFailure) || !errors.Is(err, seekFailure) {
		t.Fatalf("rolled-back append error = %v, want both the sync and the rollback failure", err)
	}
	// The entry was taken back out, so this is a plain not-recorded error, not
	// the retained-record signal the owner would adopt.
	if errors.Is(err, transcript.ErrRetainedUnsynced) {
		t.Fatalf("rolled-back append error = %v, want a not-recorded error, not ErrRetainedUnsynced", err)
	}
	if got := durableEnvironmentTurnIDs(t, sess); len(got) != 0 {
		t.Fatalf("durable environment entries after the rollback truncated the entry = %v, want none", got)
	}

	if err := sess.maybeAppendEnvironmentContext(); err != nil {
		t.Fatal(err)
	}
	reemitted := durableEnvironmentTurnIDs(t, sess)
	if len(reemitted) != 1 || reemitted[0] == "" {
		t.Fatalf("durable environment entries after the next turn = %v, want the re-emitted entry the transcript was confirmed to be missing", reemitted)
	}
	if got := countEnvironmentTurns(sess); got != 1 {
		t.Fatalf("model-visible environment turns after the retry = %d, want the re-emitted block", got)
	}
	assertEnvironmentTrackerMatchesModelHistory(t, sess)
}

// When the environment append's fsync AND the recovery barrier both fail, the
// whole record is still in the file — a retained record. AppendSynced reports
// that (ErrRetainedUnsynced), and the owner ADOPTS it: it commits the tracker
// and does NOT re-emit next turn, because re-emitting would append the same
// environment a restart already holds (the round-3 duplicate-free contract).
// The next durable write settles the record's durability; the sync failure is
// surfaced as a warning.
func TestEnvironmentUnestablishedDurabilityAdoptsTheRetainedRecord(t *testing.T) {
	t.Parallel()
	sess := newTestSessionForEnvctx(t)
	syncFailure := errors.New("environment transcript durability failure")
	rollbackFailure := errors.New("environment transcript rollback failure")
	durabilityFailure := errors.New("environment transcript barrier failure")
	attachEnvironmentUnverifiableWrite(t, sess, syncFailure, rollbackFailure, durabilityFailure)
	collect := drainEvents(sess)

	if err := sess.maybeAppendEnvironmentContext(); err != nil {
		t.Fatalf("append error = %v, want nil: a retained record is adopted, not rejected", err)
	}
	adopted := durableEnvironmentTurnIDs(t, sess)
	if len(adopted) != 1 || adopted[0] == "" {
		t.Fatalf("durable environment entries = %v, want the one retained record", adopted)
	}
	// Adopted, not rewound: the next turn does not re-render, so the transcript
	// carries the environment exactly once.
	assertEnvironmentNotReemitted(t, sess, adopted)
	if got := countEnvironmentTurns(sess); got != 1 {
		t.Fatalf("model history environment turns after the next turn = %d, want the one adopted entry", got)
	}

	sess.Close()
	seen := collect()
	surfaced := false
	for _, ev := range seen {
		if w, ok := ev.Data.(events.WarningData); ev.Kind == events.EventWarning && ok && strings.Contains(w.Message, durabilityFailure.Error()) {
			surfaced = true
		}
	}
	if !surfaced {
		t.Fatal("the retained environment record's durability failure was never surfaced as a warning")
	}
}

// TestEnvironmentAmbiguousWriteCommitsConfirmedEntry: AppendSynced records an
// entry whose own fsync failed, then its barrier (a second fsync, past the
// one-shot injected failure) makes it durable — so the write succeeds and
// commits with no error. Everything the clean path does with a committed
// environment entry has to happen too — model history, the pair log a fold
// publication replays after its markers, the persisted tracker state, and the
// live ENVIRONMENT event — or the model and every watching client omit a block
// that cold restore reads straight out of the transcript.
func TestEnvironmentAmbiguousWriteCommitsConfirmedEntry(t *testing.T) {
	t.Parallel()
	sess := newTestSessionForEnvctx(t)
	syncFailure := errors.New("environment transcript durability failure")
	rollbackFailure := errors.New("environment transcript rollback failure")
	attachEnvironmentAmbiguousWrite(t, sess, syncFailure, rollbackFailure)
	drainPendingEvents(sess)

	if err := sess.maybeAppendEnvironmentContext(); err != nil {
		t.Fatalf("ambiguous append error = %v, want nil: the barrier made the retained entry durable", err)
	}
	confirmed := durableEnvironmentTurnIDs(t, sess)
	if len(confirmed) != 1 || confirmed[0] == "" {
		t.Fatalf("durable environment entries after the failed rollback = %v, want the one entry rollback could not remove", confirmed)
	}

	if got := historyEnvironmentTurnIDs(sess); !reflect.DeepEqual(got, confirmed) {
		t.Fatalf("model history environment turns = %v, want the confirmed durable entry %v", got, confirmed)
	}
	if got := pairLogEnvironmentTurnIDs(t, sess); !reflect.DeepEqual(got, confirmed) {
		t.Fatalf("pair-log environment turns = %v, want the confirmed durable entry %v", got, confirmed)
	}
	if got := environmentEventTurnIDs(t, drainPendingEvents(sess)); !reflect.DeepEqual(got, confirmed) {
		t.Fatalf("live environment events = %v, want the confirmed durable entry %v", got, confirmed)
	}
	sess.mu.Lock()
	state := sess.envContextState
	sess.mu.Unlock()
	if state == nil || !state.HasSent {
		t.Fatalf("persisted environment tracker state = %+v, want the confirmed entry recorded", state)
	}

	assertEnvironmentNotReemitted(t, sess, confirmed)
	if got := historyEnvironmentTurnIDs(sess); !reflect.DeepEqual(got, confirmed) {
		t.Fatalf("model history environment turns after the next turn = %v, want only the committed entry %v", got, confirmed)
	}

	// The committed entry spent its sequence number, so the turns that follow
	// it have to take later ones.
	sendOneUserInput(t, sess, "hello")
	assertDurableSequenceStrictlyIncreases(t, sess)
}

// TestEnvironmentPoisonedWriterFailsEveryTurnLoudly: a transcript nothing
// further can safely be added to must say so on every turn. The session's
// answer to a poisoned writer is its ordinary transcript-failure path — the
// error its caller aborts on and the warning a client sees — never a turn that
// quietly proceeds without the environment it owes the model.
func TestEnvironmentPoisonedWriterFailsEveryTurnLoudly(t *testing.T) {
	t.Parallel()
	sess := newTestSessionForEnvctx(t)
	writeFailure := errors.New("environment transcript write failure")
	rollbackFailure := errors.New("environment transcript rollback failure")
	attachEnvironmentPoisoningWrite(t, sess, writeFailure, rollbackFailure)
	drainPendingEvents(sess)

	if err := sess.maybeAppendEnvironmentContext(); !errors.Is(err, writeFailure) || !errors.Is(err, rollbackFailure) {
		t.Fatalf("partial-write append error = %v, want both the write and the rollback failure", err)
	}
	if err := sess.maybeAppendEnvironmentContext(); !errors.Is(err, transcript.ErrWriterPoisoned) {
		t.Fatalf("turn after the poisoning = %v, want transcript.ErrWriterPoisoned", err)
	}
	if got := durableEnvironmentTurnIDs(t, sess); len(got) != 0 {
		t.Fatalf("durable environment entries = %v, want none: neither append produced a record", got)
	}
	if got := countEnvironmentTurns(sess); got != 0 {
		t.Fatalf("failed and refused environment appends entered model history %d times", got)
	}
	assertEnvironmentTrackerMatchesModelHistory(t, sess)

	warnings := 0
	for _, event := range drainPendingEvents(sess) {
		if event.Kind == events.EventWarning {
			warnings++
		}
	}
	if warnings != 2 {
		t.Fatalf("transcript-failure warnings = %d, want one for the write that poisoned the writer and one for the turn it then refused", warnings)
	}
}

// countingFinalResponses scripts n turn-ending responses that count the model
// requests they answer, so a test can say how many turns actually ran.
func countingFinalResponses(requests *atomic.Int32, n int) []func(llm.Request) llm.Response {
	steps := make([]func(llm.Request) llm.Response, n)
	for i := range steps {
		steps[i] = func(llm.Request) llm.Response {
			requests.Add(1)
			return agenttest.FinalResponse("ok")
		}
	}
	return steps
}

// armEnvironmentPartialWrite makes the next transcript write stop partway
// through its line, which is what poisons the writer through the buffered door
// recordTurn uses.
func armEnvironmentPartialWrite(fs *environmentSyncFailureFS) {
	armEnvironmentPartialWriteAfter(fs, 0)
}

// armEnvironmentPartialWriteAfter aims the partial write at a door further down
// the turn: skip lets that many writes through first.
func armEnvironmentPartialWriteAfter(fs *environmentSyncFailureFS, skip int) {
	fs.mu.Lock()
	fs.writeFailure = errors.New("injected transcript write failure")
	fs.writesBeforeFailure = skip
	fs.transferBeforeWriteFailure = 12
	fs.mu.Unlock()
}

// assertRefusalEndedTheInput requires the refused input to have ended the way a
// failed turn ends one: the session settled idle, and one SESSION_END said so.
// Without the emission the session looks perpetually mid-input to every client
// on the event stream, because admission cleared the emit-once gate on its way
// in; without the settle the emission claims an idle the session is not in.
func assertRefusalEndedTheInput(t *testing.T, sess *Session, drained []events.SessionEvent) events.SessionEndData {
	t.Helper()
	var ends []events.SessionEndData
	for _, event := range drained {
		if event.Kind != events.EventSessionEnd {
			continue
		}
		data, ok := event.Data.(events.SessionEndData)
		if !ok {
			t.Fatalf("session-end event data = %#v, want SessionEndData", event.Data)
		}
		ends = append(ends, data)
	}
	if len(ends) != 1 || ends[0].Reason != "turn_failed" {
		t.Fatalf("session-end events after the refusal = %+v, want exactly one turn_failed", ends)
	}
	// The state a client reads off this event has to be the state it would read
	// off the thread. A refusal ends the input from wherever the session
	// actually is, which is not always idle.
	if got := sess.WireState(); ends[0].State != got {
		t.Fatalf("session-end state = %q, want the %q the session is in", ends[0].State, got)
	}
	return ends[0]
}

// TestPoisonedWriterRefusesTheNextInput: a poisoned writer has stopped
// accepting records for the rest of the session, so a turn that runs against it
// cannot be persisted at all — every record it makes is lost on the next
// restart, while the session reports only warnings and carries on. The
// environment path already fails loudly under this condition, but only when an
// environment block is due; with an unchanged environment there is nothing to
// append and the turn used to proceed. Admission has to refuse instead: the
// session stops accepting input until it is restarted against the records the
// file still holds, which is the failure that can be seen.
func TestPoisonedWriterRefusesTheNextInput(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	// Two scripted responses: the turn that emits the environment, and the one
	// the refused input must never make. The first posts a pending ask, so
	// the session rests awaiting rather than the idle a refusal would report
	// by default.
	steps := countingFinalResponses(&requests, 2)
	steps[0] = func(llm.Request) llm.Response {
		requests.Add(1)
		return askAwaitingResponse(llm.Request{})
	}
	sess := newTestSessionForEnvctx(t, withSteps(steps...))
	sendOneUserInput(t, sess, "first")
	if requests.Load() != 1 {
		t.Fatalf("model requests after the first turn = %d, want 1", requests.Load())
	}

	// Poison the writer through the buffered door recordTurn itself uses: a
	// write that stops partway with no rollback behind it.
	fs := attachEnvironmentFailureFS(t, sess)
	armEnvironmentPartialWrite(fs)
	if err := sess.writeTranscript(schema.NewTurn(schema.TurnAssistant, llm.Assistant("stops partway"))); err == nil {
		t.Fatal("partial transcript write reported success")
	}

	before := len(sessionHistoryText(sess))
	drainPendingEvents(sess)
	_, err := sess.ProcessInput(t.Context(), "second", nil)
	if !errors.Is(err, transcript.ErrWriterPoisoned) {
		t.Fatalf("input against a poisoned transcript = %v, want an error wrapping transcript.ErrWriterPoisoned", err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("model requests after the refused input = %d, want the turn never to have run", got)
	}
	if after := len(sessionHistoryText(sess)); after != before {
		t.Fatal("the refused input changed model history")
	}
	// No turn ran in this call, so the session is still in whatever the previous
	// one left it — awaiting, for this fixture — and the emission has to say so
	// rather than report idle.
	if end := assertRefusalEndedTheInput(t, sess, drainPendingEvents(sess)); end.State != string(SessionAwaiting) {
		t.Fatalf("session-end state = %q, want the %q ask_user left", end.State, SessionAwaiting)
	}
}

// TestPoisonedWriterRefusesTheTurnBehindAPoisoningTurn: admission is not the
// only door a turn comes through. A turn's own records can poison the writer
// while it runs — the buffered door warns and lets the turn finish — and the
// drain loop then runs whatever stands behind it as a full turn, model request
// and all, with every record it makes already lost. The refusal has to stand in
// front of every turn, not only the first.
//
// A pending job notification is the shape that reaches the model: its turn is
// recorded through the buffered door (session_lifecycle.go's appendTurn), which
// warns and continues. A drained queue message is claimed durably first
// ("append claimed user input"), so that path already refuses ahead of the model
// on its own.
func TestPoisonedWriterRefusesTheTurnBehindAPoisoningTurn(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	// Three: the turn that emits the environment, the turn whose own record
	// poisons the writer, and the notification turn that must never run.
	steps := countingFinalResponses(&requests, 3)
	// The poisoning body needs the environment failure fs the session attaches,
	// so its slot holds a dispatcher the test fills in once fs exists: the
	// script owns its slots, and a write to steps[1] after construction would
	// never reach it.
	var poison func(llm.Request) llm.Response
	steps[1] = func(req llm.Request) llm.Response { return poison(req) }
	sess := newTestSessionForEnvctx(t, withSteps(steps...))
	sendOneUserInput(t, sess, "first")

	fs := attachEnvironmentFailureFS(t, sess)
	poison = func(llm.Request) llm.Response {
		requests.Add(1)
		// The assistant record this response produces is durable and would abort
		// the turn, and the COMMUNICATE record goes through the synced door,
		// which rolls a torn line back; aim past both at the buffered
		// tool-results record, whose failure warns and lets the turn finish —
		// which is how a writer ends up poisoned with the drain loop still
		// running.
		armEnvironmentPartialWriteAfter(fs, 2)
		return agenttest.FinalResponse("ok")
	}
	sess.enqueueJobNotification(delivery.WatchNotification("job_behind_poisoning", "output_match: done"))
	drainPendingEvents(sess)

	_, err := sess.ProcessInput(t.Context(), "poisons mid-turn", nil)
	if !errors.Is(err, transcript.ErrWriterPoisoned) {
		t.Fatalf("turn behind the poisoning = %v, want an error wrapping transcript.ErrWriterPoisoned", err)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("model requests = %d, want the notification turn never to have run", got)
	}
	if got := sess.peekNotifications(); got != 1 {
		t.Fatalf("pending notifications after the refusal = %d, want the one still waiting", got)
	}
	// The notification the refusal kept is work still pending, so the session is
	// not idle and the emission must not claim it is.
	if end := assertRefusalEndedTheInput(t, sess, drainPendingEvents(sess)); end.State != string(SessionProcessing) {
		t.Fatalf("session-end state = %q, want the %q a still-pending notification leaves", end.State, SessionProcessing)
	}
}

// TestPoisonedWriterLeavesAQueuedMessageQueued: the drain pops the queue head
// durably at the bottom of an iteration and the gate refuses at the top of the
// next one, so a message taken off the queue for a turn that never runs is a
// message nobody has any more — it is not in the transcript, not in the queue,
// and not in the session. A turn the gate will refuse must not consume one:
// the message stays queued for the restart that recovers the transcript.
func TestPoisonedWriterLeavesAQueuedMessageQueued(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	steps := countingFinalResponses(&requests, 3)
	// The poisoning body needs the fs attached below, which exists only after
	// the session is built — so the slot holds a dispatcher and the body
	// arrives through this variable. With the script owning its slots, an
	// assignment to steps[1] after construction would not reach the adapter.
	var poison func(llm.Request) llm.Response
	steps[1] = func(req llm.Request) llm.Response { return poison(req) }
	sess := newTestSessionForEnvctx(t, withSteps(steps...))
	sendOneUserInput(t, sess, "first")

	fs := attachEnvironmentFailureFS(t, sess)
	poison = func(llm.Request) llm.Response {
		requests.Add(1)
		// Past the durable assistant record and the synced COMMUNICATE one,
		// onto the buffered tool-results one, so this turn finishes with the
		// writer already poisoned.
		armEnvironmentPartialWriteAfter(fs, 2)
		return agenttest.FinalResponse("ok")
	}
	if err := sess.Enqueue(t.Context(), "waits for the restart"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	drainPendingEvents(sess)

	_, err := sess.ProcessInput(t.Context(), "poisons mid-turn", nil)
	if !errors.Is(err, transcript.ErrWriterPoisoned) {
		t.Fatalf("turn behind the poisoning = %v, want an error wrapping transcript.ErrWriterPoisoned", err)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("model requests = %d, want the queued message never to have run", got)
	}
	if got := sess.queueDepth(); got != 1 {
		t.Fatalf("durable queue depth after the refusal = %d, want the message still waiting", got)
	}
	// The message this refusal kept is work still pending, so the session is not
	// idle and the emission must not claim it is: a client told idle with a
	// message still queued would show the thread as finished with it.
	if end := assertRefusalEndedTheInput(t, sess, drainPendingEvents(sess)); end.State != string(SessionProcessing) {
		t.Fatalf("session-end state = %q, want the %q a still-queued message leaves", end.State, SessionProcessing)
	}
}

// TestReturnedDirectTurnClaimReleasesItsOwnUnit: a claim raises the accepted-turn
// count by one, and returning it has to give back that one whoever else claimed
// in between. Releasing against the returning caller's own floor instead makes
// the outcome depend on the order two failed inputs unwind in: the first release
// takes the count below the second's floor, the second then sees nothing to
// return, and the session carries a turn nobody is using toward its max-turn
// limit for the rest of its life.
func TestReturnedDirectTurnClaimReleasesItsOwnUnit(t *testing.T) {
	t.Parallel()
	orders := []struct {
		name    string
		release []int
	}{
		{"first claim returns first", []int{0, 1}},
		{"second claim returns first", []int{1, 0}},
	}
	for _, order := range orders {
		t.Run(order.name, func(t *testing.T) {
			sess := newQueuePersistTestSession(t, t.TempDir())
			defer sess.Close()
			start := sess.clientMutations.Snapshot().AcceptedTurns

			// Two direct inputs whose claims interleave: each read the turn
			// counter before the other's turn was counted, so their floors
			// differ by one while both claims stand.
			floors := []uint64{start, start + 1}
			for _, floor := range floors {
				if err := sess.claimDirectClientMutationTurn(floor, true); err != nil {
					t.Fatalf("claim at floor %d: %v", floor, err)
				}
			}
			if got := sess.clientMutations.Snapshot().AcceptedTurns; got != start+2 {
				t.Fatalf("accepted turns while both claims stand = %d, want %d", got, start+2)
			}

			// Post-fix these two calls are indistinguishable, which is the
			// whole of the fix: a release belongs to no particular claim. The
			// table stays because pre-fix they were not, and one order lost.
			for _, claim := range order.release {
				if err := sess.returnClaimedDirectClientMutationTurn(); err != nil {
					t.Fatalf("return the claim taken at floor %d: %v", floors[claim], err)
				}
			}
			if got := sess.clientMutations.Snapshot().AcceptedTurns; got != start {
				t.Fatalf("accepted turns after both claims were returned = %d, want the %d they started from", got, start)
			}
		})
	}
}

// TestFailedDirectInputReturnsItsTurnClaim covers the call site the release has:
// a direct input claims a turn, its durable environment append fails, and the
// claim goes back. One failed input, one claim, one return.
func TestFailedDirectInputReturnsItsTurnClaim(t *testing.T) {
	t.Parallel()
	sess := newTestSessionForEnvctx(t)
	start := sess.clientMutations.Snapshot().AcceptedTurns
	failure := errors.New("environment transcript durability failure")
	attachEnvironmentSyncFailure(t, sess, failure, nil)

	if _, err := sess.ProcessInput(t.Context(), "fails its environment append", nil); !errors.Is(err, failure) {
		t.Fatalf("direct input error = %v, want the environment durability failure", err)
	}
	if got := sess.clientMutations.Snapshot().AcceptedTurns; got != start {
		t.Fatalf("accepted turns after the failed input = %d, want the %d it started from", got, start)
	}
}

// poisonSessionTranscript poisons the session's writer through the buffered door
// recordTurn uses, leaving it refusing every later append.
func poisonSessionTranscript(t *testing.T, sess *Session) {
	t.Helper()
	fs := attachEnvironmentFailureFS(t, sess)
	armEnvironmentPartialWrite(fs)
	if err := sess.writeTranscript(schema.NewTurn(schema.TurnAssistant, llm.Assistant("stops partway"))); err == nil {
		t.Fatal("partial transcript write reported success")
	}
	if !sess.attachedTranscript().Poisoned() {
		t.Fatal("the partial write did not poison the writer")
	}
}

// TestPoisonedWriterDoesNotClaimAStartMutation: the turn gate refuses inside the
// drain loop, but ProcessClientMutationStart claims its mutation — and spends a
// turn of the budget — before it gets there. A refusal after that leaves the
// start claimed and the budget gone, with nothing to run it and nothing to give
// it back until a restart recovers the session.
func TestPoisonedWriterDoesNotClaimAStartMutation(t *testing.T) {
	t.Parallel()
	sess := newTestSessionForEnvctx(t)
	if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "start-behind-a-dead-transcript",
		Input:            []appwire.InputItem{{Type: "text", Text: "waits for the restart"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	poisonSessionTranscript(t, sess)
	start := sess.clientMutations.Snapshot().AcceptedTurns

	_, _, err := sess.ProcessClientMutationStart(t.Context(), nil)
	if !errors.Is(err, transcript.ErrWriterPoisoned) {
		t.Fatalf("start against a poisoned transcript = %v, want an error wrapping transcript.ErrWriterPoisoned", err)
	}
	if got := sess.clientMutations.Snapshot().AcceptedTurns; got != start {
		t.Fatalf("accepted turns after the refusal = %d, want the %d the refused start never spent", got, start)
	}
	if _, runnable := sess.runnableClientMutationStartTurnID(); !runnable {
		t.Fatal("the refused start is no longer runnable: its claim was consumed by a turn that never ran")
	}
}

// TestPoisonedWriterDoesNotPopAQueuedMessage: same door, the other caller.
// ProcessPendingUserInput takes the queue head durably before the gate can
// refuse, so a refusal leaves the message in no queue and no transcript.
func TestPoisonedWriterDoesNotPopAQueuedMessage(t *testing.T) {
	t.Parallel()
	sess := newTestSessionForEnvctx(t)
	if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "queued-behind-a-dead-transcript",
		Input:            []appwire.InputItem{{Type: "text", Text: "waits for the restart"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	poisonSessionTranscript(t, sess)

	_, _, err := sess.ProcessPendingUserInput(t.Context(), nil)
	if !errors.Is(err, transcript.ErrWriterPoisoned) {
		t.Fatalf("queued message against a poisoned transcript = %v, want an error wrapping transcript.ErrWriterPoisoned", err)
	}
	if got := sess.queueDepth(); got != 1 {
		t.Fatalf("durable queue depth after the refusal = %d, want the message still waiting", got)
	}
}

// TestEnvironmentEventPublishesInsideTheTranscriptOrderingBoundary: the entry
// and the live event that announces it are one publication. The entry is in
// history before the event exists, so no reader observes the event ahead of
// the entry that explains it, and no fold commits its markers between
// those two steps. The bridge samples the thread envelope's context when it
// handles the event, so that refresh is a trigger rather than a snapshot the
// door ordered.
func TestEnvironmentEventPublishesInsideTheTranscriptOrderingBoundary(t *testing.T) {
	t.Parallel()
	sess := newTestSessionForEnvctx(t)
	publications := 0
	updateSessionTestConfig(sess, func(cfg *testConfig) {
		cfg.beforeEnvironmentEventPublish = func() {
			publications++
			if sess.attentionMu.TryLock() {
				sess.attentionMu.Unlock()
				t.Error("environment event published with the transcript door open: a fold can commit and flush its own events between the entry and this event")
			}
		}
	})

	if err := sess.maybeAppendEnvironmentContext(); err != nil {
		t.Fatal(err)
	}
	if publications != 1 {
		t.Fatalf("environment event publications = %d, want the one the appended entry owes", publications)
	}
	ids := environmentEventTurnIDs(t, drainPendingEvents(sess))
	if durable := durableEnvironmentTurnIDs(t, sess); !reflect.DeepEqual(ids, durable) {
		t.Fatalf("live environment events = %v, want the durable entries %v they announce", ids, durable)
	}
}

// TestPoisonedWriterStandsDownOnAnIdleWake: the refusal is for work the session
// would otherwise claim and lose. An idle wake has nothing to claim, so a dead
// transcript is not its business — answering it with an error turns every poll
// into a logged failure while the session waits for its restart.
func TestPoisonedWriterStandsDownOnAnIdleWake(t *testing.T) {
	t.Parallel()
	sess := newTestSessionForEnvctx(t)
	poisonSessionTranscript(t, sess)
	if got := sess.queueDepth(); got != 0 {
		t.Fatalf("setup: queue depth = %d, want nothing queued", got)
	}

	result, ran, err := sess.ProcessPendingUserInput(t.Context(), nil)
	if result != "" || ran || err != nil {
		t.Fatalf("idle wake against a poisoned transcript = (%q, %v, %v), want a quiet stand-down", result, ran, err)
	}
}

// TestPoisonedWriterRefusesAWakeCarryingSteering: pending user steering is work
// the wake would carry into a turn, so a dead transcript has to refuse it the
// way it refuses a queued message — and leave the steering where it is, for the
// turn that runs after the restart.
func TestPoisonedWriterRefusesAWakeCarryingSteering(t *testing.T) {
	t.Parallel()
	sess := newTestSessionForEnvctx(t)
	poisonSessionTranscript(t, sess)
	sess.SteerFromUser("waits for the restart")
	if got := sess.queueDepth(); got != 0 {
		t.Fatalf("setup: queue depth = %d, want the steering to be the only work", got)
	}

	var announced []string
	result, ran, err := sess.ProcessPendingUserInput(t.Context(), func(turnID string) {
		announced = append(announced, turnID)
	})
	if !errors.Is(err, transcript.ErrWriterPoisoned) {
		t.Fatalf("wake carrying steering = (%q, %v, %v), want an error wrapping transcript.ErrWriterPoisoned", result, ran, err)
	}
	if !sess.hasPendingUserSteering() {
		t.Fatal("the refused wake consumed the steering it never delivered")
	}
	// Refusing before the steering carrier is claimed is the point: a wake that
	// claims first tells the daemon a turn is running and then fails it, so a
	// client sees a turn begin and die for every poll until the restart.
	if len(announced) != 0 {
		t.Fatalf("the refused wake announced turns %v, want a refusal ahead of any claim", announced)
	}
}

// TestPoisonedWriterStandsDownOnParkedQueuedWork: a Stop parks the queue, and
// parked work is not work this wake can take — popQueueHead refuses it at the
// same flag. A refusal here would answer every wake with an error for a message
// the session was never going to claim, which is the idle case in a different
// coat.
func TestPoisonedWriterStandsDownOnParkedQueuedWork(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()

	queueOneMutation(t, sess, "parked-behind-a-stop", "parked")
	if _, err := sess.InterruptClientMutation(t.Context(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-over-the-parked-queue",
	}, func() {}); err != nil {
		t.Fatalf("stop over the queue: %v", err)
	}
	if !sess.clientMutations.Committed().QueueHeld {
		t.Fatal("setup: the Stop did not park the queue")
	}
	poisonSessionTranscript(t, sess)

	result, ran, err := sess.ProcessPendingUserInput(t.Context(), nil)
	if result != "" || ran || err != nil {
		t.Fatalf("wake over parked queued work = (%q, %v, %v), want a quiet stand-down", result, ran, err)
	}
	if got := sess.queueDepth(); got != 1 {
		t.Fatalf("queue depth after the stand-down = %d, want the parked message untouched", got)
	}
	if !sess.clientMutations.Committed().QueueHeld {
		t.Fatal("the stand-down released the Stop's hold on the queue")
	}
}

// TestPoisonedWriterStandsDownOnParkedSteering: the same, through the steering
// rail. A parked steer stays pending — it never moves — so the raw count says
// work while the claim gate says none.
func TestPoisonedWriterStandsDownOnParkedSteering(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	serveSession(t, sess)

	runningStartTurn(t, sess, "running-turn", "do the thing")
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-parked-by-the-stop",
		Input:            []appwire.InputItem{{Type: "text", Text: "actually do it this way"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	if _, err := sess.InterruptClientMutation(t.Context(), appwire.TurnInterruptParams{
		ClientMutationID: "stop-over-the-pending-steer",
	}, func() {}); err != nil {
		t.Fatalf("stop over the steer: %v", err)
	}
	if !sess.clientMutations.Committed().SteeringHeld {
		t.Fatal("setup: the Stop did not park the steering rail")
	}
	poisonSessionTranscript(t, sess)

	result, ran, err := sess.ProcessPendingUserInput(t.Context(), nil)
	if result != "" || ran || err != nil {
		t.Fatalf("wake over parked steering = (%q, %v, %v), want a quiet stand-down", result, ran, err)
	}
	if !sess.hasPendingUserSteering() {
		t.Fatal("the stand-down consumed the parked steer")
	}
	if !sess.clientMutations.Committed().SteeringHeld {
		t.Fatal("the stand-down released the Stop's hold on the steering rail")
	}
}

// interruptDrainTurnContext returns the context a turn runs under when the host
// has wired the interrupt drain (cmd/evener serve's shape), together with the
// cancel that interrupts that turn while the root stays live -- the state in
// which interruptDrainConfig agrees the interrupted turn may take the queue
// head.
func interruptDrainTurnContext(t *testing.T) (context.Context, context.CancelFunc) {
	t.Helper()
	root, cancelRoot := context.WithCancel(context.Background())
	t.Cleanup(cancelRoot)
	turnCtx, cancelTurn := context.WithCancel(root)
	t.Cleanup(cancelTurn)
	var nextCtx func(context.Context) (context.Context, context.CancelFunc)
	nextCtx = func(parent context.Context) (context.Context, context.CancelFunc) {
		next, cancel := context.WithCancel(parent)
		t.Cleanup(cancel)
		return WithQueuedInputDrainOnInterruptHandler(next, root, nextCtx), cancel
	}
	return WithQueuedInputDrainOnInterruptHandler(turnCtx, root, nextCtx), cancelTurn
}

// TestPoisonedWriterLeavesTheInterruptDrainedMessageQueued: the interrupt
// recovery is the drain loop's other claim site. A turn whose own record
// poisoned the writer and that then ends by interrupt hands the queue head to
// the next iteration, which the gate at the top of the loop refuses -- so the
// message is in no transcript, no queue and no session, recoverable only by
// restarting. The claim has to be refused ahead of the pop, the same way the
// completed-turn drain below it refuses.
func TestPoisonedWriterLeavesTheInterruptDrainedMessageQueued(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	steps := countingFinalResponses(&requests, 3)
	// The poisoning body closes over the interrupt the test creates below,
	// after the session exists, so the slot dispatches through this variable
	// instead. The script owns its slots: writing steps[1] after construction
	// would not reach the adapter.
	var poison func(llm.Request) llm.Response
	steps[1] = func(req llm.Request) llm.Response { return poison(req) }
	sess := newTestSessionForEnvctx(t, withSteps(steps...))
	sendOneUserInput(t, sess, "first")

	turnCtx, interrupt := interruptDrainTurnContext(t)
	// The input must be admitted before the model turn poisons the writer; the
	// interrupt then ends that reachable turn with the bare cancellation the
	// drain keys on.
	poison = func(llm.Request) llm.Response {
		requests.Add(1)
		// Poison the transcript during the scripted response, before the
		// interrupt lets the drain claim its queued message.
		poisonSessionTranscript(t, sess)
		interrupt()
		return agenttest.FinalResponse("ok")
	}
	if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "queued-behind-an-interrupt",
		Input:            []appwire.InputItem{{Type: "text", Text: "waits for the restart"}},
	}); err != nil {
		t.Fatal(err)
	}
	drainPendingEvents(sess)

	_, err := sess.ProcessInput(turnCtx, "poisons mid-turn", nil)
	if got := requests.Load(); got != 2 {
		t.Fatalf("model requests = %d, want the initial turn and the interrupted poisoning turn", got)
	}
	if !errors.Is(err, transcript.ErrWriterPoisoned) {
		t.Fatalf("interrupted turn behind the poisoning = %v, want an error wrapping transcript.ErrWriterPoisoned", err)
	}
	if got := sess.queueDepth(); got != 1 {
		t.Fatalf("durable queue depth after the refusal = %d, want the message still waiting", got)
	}
}

// TestRejectedInputDoesNotPersistItsProvisionalTurn: acceptUserInput counts the
// turn before it appends the environment context, and takes the count back when
// that append fails. An append whose entry reconciliation proves durable
// checkpoints metadata on its way out, while that provisional count is still
// standing, and then reports the failure that rejects the input -- so the
// rollback behind it owes a checkpoint of its own. processOneInput's deferred
// save is that checkpoint, and this pins it: without one, the restart loads a
// turn no user ever spent and charges it against MaxTurns for the life of the
// session.
func TestRejectedInputDoesNotPersistItsProvisionalTurn(t *testing.T) {
	sess := newTestSessionForEnvctx(t)
	syncFailure := errors.New("environment transcript durability failure")
	seekFailure := errors.New("environment transcript rollback seek failure")
	// The rollback truncate SUCCEEDS (the entry is taken back out) and only the
	// closing seek fails: nothing is recorded, so AppendSynced returns a plain
	// error — the NOT-RECORDED case that rejects the input. (A retained record,
	// where the line stays in the file, is adopted, not rejected; round 3's
	// TestEnvironmentUnestablishedDurabilityAdoptsTheRetainedRecord owns that.)
	attachEnvironmentRolledBackWrite(t, sess, syncFailure, seekFailure)

	if _, err := sess.ProcessInput(t.Context(), "rejected by its environment append", nil); !errors.Is(err, syncFailure) {
		t.Fatalf("rejected input error = %v, want the environment durability failure", err)
	}
	if got := loadMetaForTest(t, sess).AcceptedInputTurns; got != 0 {
		t.Fatalf("persisted accepted input turns after the rejected input = %d, want the none it accepted", got)
	}
	restored := restoreQueuePersistTestSession(t, sess.stateDir, sess.ID())
	defer restored.Close()
	if got := restored.turns; got != 0 {
		t.Fatalf("restarted session accepted input turns = %d, want the none the rejected input accepted", got)
	}
}

// TestPoisonedWriterRefusesToPublishAFold: a fold is the other durable write
// the session makes, and it is one the session reports as done. The publication
// transaction swaps model history, resets the environment tracker and tells
// every client the context was compacted, and only then writes the checkpoint
// and summary entries that make the fold survive a restart. A poisoned writer
// refuses every one of those entries, so a published fold there is a compaction
// the session announces and acts on and the transcript never holds -- the
// restart brings back the pre-compaction history. The turn loop already fails
// closed on this writer before admitting a turn; the fold has to fail closed
// before publishing, for the same reason and at the same door.
func TestPoisonedWriterRefusesToPublishAFold(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newScriptedSummaryCompactSession(t, "poisoned-fold-cheap", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
	}, withDir(dir), withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: dir}))
	if err := sess.maybeAppendEnvironmentContext(); err != nil {
		t.Fatal(err)
	}
	if !sess.envTracker.State().HasSent {
		t.Fatal("the environment tracker has nothing to lose; this test is not in the state it means to be")
	}
	seedNumberedSessionHistory(t, sess, 12) // > PreserveRecentTurns(6): forces a real fold
	poisonSessionTranscript(t, sess)

	sess.mu.Lock()
	before := append([]schema.Turn(nil), sess.history...)
	beforeRevision := sess.historyRevision
	sess.mu.Unlock()
	drainPendingEvents(sess)

	if err := sess.Compact(t.Context()); err == nil {
		t.Fatal("compaction against a poisoned transcript reported success")
	}

	sess.mu.Lock()
	after := append([]schema.Turn(nil), sess.history...)
	afterRevision := sess.historyRevision
	sess.mu.Unlock()
	if afterRevision != beforeRevision || !reflect.DeepEqual(after, before) {
		t.Fatalf("history was folded on a poisoned transcript: %d turns at revision %d became %d turns at revision %d, and no transcript entry records it",
			len(before), beforeRevision, len(after), afterRevision)
	}
	if !sess.envTracker.State().HasSent {
		t.Fatal("environment tracking was reset for a fold the transcript never took: the next turn renders a full block for a compaction that did not durably happen")
	}
	for _, event := range drainPendingEvents(sess) {
		if event.Kind == events.EventContextCompaction {
			t.Fatal("a compaction the transcript refused was announced to clients")
		}
	}
}

// TestClosingSessionRefusesEnvironmentPublication: shutdown claims the session
// before it publishes the terminal boundary, and an environment append landing
// in that window would put a live EventEnvironment and a durable environment
// entry behind SESSION_END -- context for a session that is over, in a
// transcript whose writer is about to close. The append has to observe the
// shutdown state, and it has to observe it under the same lock that orders the
// publication: attentionMu is the transcript door the environment event is
// already published under for exactly that ordering reason.
//
// The observation point is Close's own dispose/sweep seam, which runs with
// `closing` already set and SESSION_END still ahead of it, and with no session
// lock held -- so the append runs there the way a racing turn's would, without
// a second goroutine or a sleep to make the interleaving happen.
func TestClosingSessionRefusesEnvironmentPublication(t *testing.T) {
	t.Parallel()
	sess := newTestSessionForEnvctx(t)
	var appendErr error
	var appended bool
	updateSessionTestConfig(sess, func(cfg *testConfig) {
		cfg.closeAfterDisposeSweepJoin = func() {
			appended = true
			appendErr = sess.maybeAppendEnvironmentContext()
		}
	})
	collect := drainEvents(sess)

	sess.Close()
	collected := collect()

	if !appended {
		t.Fatal("the close seam never ran; this test is not in the state it means to be")
	}
	if appendErr != nil {
		t.Fatalf("environment append during shutdown = %v, want a silent no-op", appendErr)
	}
	if got := countEnvironmentTurns(sess); got != 0 {
		t.Fatalf("model history environment turns after the shutdown append = %d, want none: the session is closed and nothing will read them", got)
	}
	if got := durableEnvironmentTurnIDs(t, sess); len(got) != 0 {
		t.Fatalf("durable environment entries written during shutdown = %v, want none behind the terminal boundary", got)
	}
	end := -1
	for i, event := range collected {
		switch event.Kind {
		case events.EventSessionEnd:
			end = i
		case events.EventEnvironment:
			if end >= 0 {
				t.Fatalf("EventEnvironment published at index %d, after the SESSION_END at %d", i, end)
			}
			t.Fatalf("EventEnvironment published at index %d by a session already shutting down", i)
		}
	}
	if end < 0 {
		t.Fatal("no SESSION_END was published; this test is not in the state it means to be")
	}
}

// TestPoisonedCompactionReportsDurabilityNotARace: publishFoldTransaction
// refuses two very different ways -- a competing fold won the publication race,
// and the transcript has stopped accepting records -- and the fold loop
// collapses both into "try again". A race is worth retrying and a poisoned
// writer never will be, so the operator retyping /compact against a dead
// transcript has to be told what actually stopped it.
func TestPoisonedCompactionReportsDurabilityNotARace(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newScriptedSummaryCompactSession(t, "poisoned-compaction-message", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
	}, withDir(dir), withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: dir}))
	seedNumberedSessionHistory(t, sess, 12) // > PreserveRecentTurns(6): forces a real fold
	poisonSessionTranscript(t, sess)

	err := sess.Compact(t.Context())
	if err == nil {
		t.Fatal("compaction against a poisoned transcript reported success")
	}
	if !errors.Is(err, transcript.ErrWriterPoisoned) {
		t.Fatalf("compaction error = %v, want one wrapping transcript.ErrWriterPoisoned", err)
	}
	if strings.Contains(err.Error(), "publication race") {
		t.Fatalf("compaction error = %v, want a durability failure rather than a race the operator can never win", err)
	}
}

// TestTurnWhoseOwnInputPoisonedTheTranscriptNeverRuns: the drain loop refuses a
// turn on a poisoned writer at the TOP of each iteration, which is one turn too
// late for the turn that did the poisoning. When the USER_INPUT record is
// itself the write that lands partially and stops the writer, this turn's every
// later record -- the assistant answer, its tool calls, their results -- is
// already lost, and the input it would run is in no transcript either. The turn
// has to be refused where the poisoning happened: before the input is announced
// and before the model is asked.
func TestTurnWhoseOwnInputPoisonedTheTranscriptNeverRuns(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	steps := countingFinalResponses(&requests, 3)
	sess := newTestSessionForEnvctx(t, withSteps(steps...))
	sendOneUserInput(t, sess, "first") // settles the environment block
	before := sess.clientMutations.Snapshot().AcceptedTurns
	sess.mu.Lock()
	turnsBefore, historyBefore := sess.turns, len(sess.history)
	sess.mu.Unlock()

	// The USER_INPUT record is the next write, and it stops partway without a
	// successful rollback, so the synced admission door poisons the writer.
	attachEnvironmentPoisoningWrite(t, sess, errors.New("injected transcript write failure"), errors.New("injected transcript rollback failure"))
	drainPendingEvents(sess)

	_, err := sess.ProcessInput(t.Context(), "poisons its own input record", nil)
	if !errors.Is(err, transcript.ErrWriterPoisoned) {
		t.Fatalf("turn whose input poisoned the writer = %v, want an error wrapping transcript.ErrWriterPoisoned", err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("model requests = %d, want only the first turn's: the poisoned turn must not reach the model", got)
	}
	for _, event := range drainPendingEvents(sess) {
		if event.Kind == events.EventUserInput {
			t.Fatal("the refused input was announced to clients")
		}
	}
	sess.mu.Lock()
	turnsAfter, historyAfter := sess.turns, len(sess.history)
	sess.mu.Unlock()
	if historyAfter != historyBefore {
		t.Fatalf("model history grew from %d to %d turns for an input no transcript holds", historyBefore, historyAfter)
	}
	if turnsAfter != turnsBefore {
		t.Fatalf("accepted input turns = %d, want the %d the refused input never spent", turnsAfter, turnsBefore)
	}
	if got := sess.clientMutations.Snapshot().AcceptedTurns; got != before {
		t.Fatalf("durable accepted turns = %d, want the %d the returned claim restores", got, before)
	}
}

// TestPoisonedToolResultStopsTheInputBeforeTheNextRound: the poisoned-writer
// rule refuses a turn at admission, but an input does not stop being admitted
// after its first round. A tool-result record that lands partially stops the
// writer mid-input, and every round behind it -- another model request, another
// batch of tool executions, their results -- is then work whose every record is
// lost, run against a transcript that already refuses them. The rule has to
// hold before each subsequent round of the same input, not only before the
// first.
func TestPoisonedToolResultStopsTheInputBeforeTheNextRound(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	steps := make([]func(llm.Request) llm.Response, 3)
	steps[0] = func(llm.Request) llm.Response { requests.Add(1); return agenttest.FinalResponse("ok") }
	steps[2] = func(llm.Request) llm.Response { requests.Add(1); return agenttest.FinalResponse("must never run") }
	// The middle step arms the failure on the fs attached below, which exists
	// only once the session is built: the slot dispatches through this
	// variable, because the script owns its slots and a later write to steps[1]
	// would not reach it.
	var poisoningToolCall func(llm.Request) llm.Response
	steps[1] = func(req llm.Request) llm.Response { return poisoningToolCall(req) }
	sess := newTestSessionForEnvctx(t, withSteps(steps...))
	sendOneUserInput(t, sess, "first") // settles the environment block

	fs := attachEnvironmentFailureFS(t, sess)
	poisoningToolCall = func(llm.Request) llm.Response {
		requests.Add(1)
		// Past the durable assistant record, onto the buffered tool-results
		// one: that write stops partway and poisons the writer.
		armEnvironmentPartialWriteAfter(fs, 1)
		return llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "running a tool"},
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
				ID:        "call_1",
				Name:      "glob",
				Arguments: json.RawMessage(`{"pattern":"*.go","path":"."}`),
				Type:      "function",
			}},
		}}}
	}
	drainPendingEvents(sess)

	_, err := sess.ProcessInput(t.Context(), "its tool result poisons the writer", nil)
	if !errors.Is(err, transcript.ErrWriterPoisoned) {
		t.Fatalf("input whose tool result poisoned the writer = %v, want an error wrapping transcript.ErrWriterPoisoned", err)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("model requests = %d, want 2 (the first turn and the poisoning round): no round may run behind a transcript that refuses its records", got)
	}
}

// A buffered write whose whole line landed but whose fsync failed is a retained
// record: the append returns nil (recorded) and queues the sync failure for the
// session to surface. This pins that the diagnostic reaches the event sink —
// the buffered path owns draining it after the write, outside the lock — rather
// than sitting on the writer's queue unsurfaced.
func TestBufferedRetainedWriteDiagnosticReachesTheSink(t *testing.T) {
	t.Parallel()
	sess := newTestSessionForEnvctx(t)
	fs := attachEnvironmentFailureFS(t, sess)
	syncFailure := errors.New("buffered sync failure diagnostic")
	collect := drainEvents(sess)

	fs.mu.Lock()
	fs.failure = syncFailure // one buffered fsync fails; the whole line still lands
	fs.mu.Unlock()

	turn := schema.NewTurn(schema.TurnUserInput, llm.User("buffered input whose sync fails"))
	if err := sess.writeTranscript(turn); err != nil {
		t.Fatalf("buffered transcript write error = %v, want nil: the whole line is a record", err)
	}
	sess.surfaceTranscriptWarnings()

	sess.Close()
	seen := collect()
	surfaced := false
	for _, ev := range seen {
		if ev.Kind != events.EventWarning {
			continue
		}
		if w, ok := ev.Data.(events.WarningData); ok && strings.Contains(w.Message, syncFailure.Error()) {
			surfaced = true
		}
	}
	if !surfaced {
		t.Fatal("the buffered retained write's sync-failure diagnostic never reached the event sink")
	}
}

// A synced write must not report a held pre-attach turn as durable: holding
// buffers the turn for a later buffered flush, which is neither recorded nor
// synced, so an owner that read nil as "committed" would advance state a crash
// before attach would lose. writeTranscriptSyncedLocked returns an error there
// instead (M3).
func TestSyncedWriteRefusesAHeldPreAttachTurn(t *testing.T) {
	t.Parallel()
	s := &Session{id: "sess-not-ready", stateDir: t.TempDir()}
	// recorder.ready is false: attachTranscript has not run.
	if err := s.writeTranscriptSyncedLocked(schema.NewTurn(schema.TurnUserInput, llm.User("held"))); err == nil {
		t.Fatal("writeTranscriptSyncedLocked returned nil for a held pre-attach turn; an owner would read that as durable")
	}
}

// ── Environment restore ──────────────────────────────────────────────────────

func envRestoreConfig(probes *envctx.Probes) testConfig {
	return testConfig{
		skipGitSnapshot:     true,
		minimalSystemPrompt: true,
		noSyncJobStore:      true,
		envProbes:           probes,
	}
}

func envRestoreClient(reply string) *llm.Client {
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", repeatFinalResponse(1, reply)...))
	return client
}

func restorePromptState(t *testing.T, stateDir string, meta schema.SessionMeta, restoreDir string) *Session {
	t.Helper()
	return restoreSession(t, stateDir, meta,
		withRestoreClient(w3init_restoreClient()),
		withRestoreProfile(NewOpenAIProfile("gpt-5.2")),
		withRestoreEnv(execenv.NewLocalExecutionEnvironment(restoreDir)),
		withRestoreConfig(RestoreSessionConfig{
			testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true},
		}),
	)
}

func TestRestoreEnvironmentReconcilesCompactionWithStaleMetadata(t *testing.T) {
	for _, retained := range []string{"none", "full", "diff"} {
		t.Run(retained, func(t *testing.T) {
			now := envctxFixedTime
			branch, pressure := "work", "memory pressure: warn level"
			probes := &envctx.Probes{
				Now:       func() time.Time { return now },
				GitBranch: func(string) string { return branch },
				Memory:    func() string { return pressure },
			}
			dir := t.TempDir()
			compactStarted, releaseCompact := make(chan struct{}), make(chan struct{})
			var releaseOnce, startedOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseCompact) }) }
			t.Cleanup(release)
			s := newScriptedSummaryCompactSession(t, "env-restore-fold", func(llm.Request) llm.Response {
				if retained == "diff" {
					startedOnce.Do(func() { close(compactStarted) })
					<-releaseCompact
				}
				return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nSaved work summary\n[END SUMMARY]")}
			}, withDir(dir), withConfig(SessionConfig{
				StateDir: dir,
				testOnly: envRestoreConfig(probes),
			}))
			if err := s.maybeAppendEnvironmentContext(); err != nil {
				t.Fatal(err)
			}
			stale := *loadMetaForTest(t, s).EnvContext
			seedNumberedSessionHistory(t, s, 8)
			s.contextMgr.PreserveRecentTurns = 1
			if retained == "diff" {
				// The old full context is in the folded prefix. A changed block
				// appended while summarization runs survives in the merged tail.
				done := make(chan error, 1)
				go func() { done <- s.Compact(context.Background()) }()
				select {
				case <-compactStarted:
				case err := <-done:
					t.Fatalf("compaction ended before summary boundary: %v", err)
				}
				now = now.Add(time.Hour)
				if err := s.maybeAppendEnvironmentContext(); err != nil {
					release()
					<-done
					t.Fatal(err)
				}
				release()
				if err := <-done; err != nil {
					t.Fatal(err)
				}
			} else {
				if err := s.Compact(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			if retained == "full" {
				// The new full snapshot omits the now nominal optional fields.
				// Stale metadata still contains their old warning and branch.
				now = now.Add(time.Hour)
				branch, pressure = "", ""
				if err := s.maybeAppendEnvironmentContext(); err != nil {
					t.Fatal(err)
				}
			}
			before := countEnvironmentTurns(s)
			wantBefore := 1
			if retained == "none" {
				wantBefore = 0
			}
			if before != wantBefore {
				t.Fatalf("compaction retained %d environment turns, want %d", before, wantBefore)
			}
			stateDir, cwd := s.stateDir, s.currentEnv().WorkingDirectory()
			s.Close()
			meta := loadMetaForTest(t, s)
			meta.EnvContext = &stale
			if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
				t.Fatal(err)
			}
			restored := restoreSession(t, stateDir, meta,
				withRestoreClient(envRestoreClient("resumed")),
				withRestoreProfile(NewOpenAIProfile("gpt-5.2")),
				withRestoreEnv(execenv.NewLocalExecutionEnvironment(cwd)),
				withRestoreConfig(RestoreSessionConfig{testOnly: envRestoreConfig(probes)}),
			)
			if got, want := restored.envTracker.State().HasSent, retained == "full"; got != want {
				t.Fatalf("restored complete environment = %v, want %v for retained %s", got, want, retained)
			}
			sendOneUserInput(t, restored, "resume")
			wantCount := before
			if retained != "full" {
				wantCount++
			}
			if got := countEnvironmentTurns(restored); got != wantCount {
				t.Fatalf("resumed environment turns = %d, want %d", got, wantCount)
			}
			want := envctx.NewCollector(*probes).Collect(envctx.Inputs{Cwd: cwd, Sandbox: restored.cfg.Sandbox})
			if got := restored.envTracker.State(); !got.HasSent || got.Last != want {
				t.Fatalf("restored environment state = %+v, want complete %+v", got, want)
			}
		})
	}
}

func TestRestoreEnvironmentWithNoRetainedEntriesReemitsFullBlock(t *testing.T) {
	for _, transcriptState := range []string{"missing", "header-only"} {
		t.Run(transcriptState, func(t *testing.T) {
			dir := t.TempDir()
			testCfg := envRestoreConfig(fixedEnvProbes())
			client := envRestoreClient("ok")
			sess := newSession(t,
				withClient(client),
				withDir(dir),
				withStateDir(dir),
				withConfig(SessionConfig{testOnly: testCfg}),
			)
			sendOneUserInput(t, sess, "hello")
			if got := countEnvironmentTurns(sess); got != 1 {
				t.Fatalf("setup environment turns = %d, want 1", got)
			}
			sess.Close()

			meta := loadMetaForTest(t, sess)
			if err := schema.SaveSessionMeta(dir, meta); err != nil {
				t.Fatalf("save stale metadata: %v", err)
			}
			transcriptPath := schema.SessionTranscriptPath(dir, sess.ID())
			writer, entries, err := transcript.OpenWriterForSession(transcriptPath, sess.ID())
			if err != nil {
				t.Fatalf("open setup transcript: %v", err)
			}
			header := writer.Header()
			if err := writer.Close(); err != nil {
				t.Fatalf("close setup transcript: %v", err)
			}
			if len(entries) == 0 {
				t.Fatal("setup transcript unexpectedly has no durable entries")
			}
			switch transcriptState {
			case "missing":
				if err := os.Remove(transcriptPath); err != nil {
					t.Fatalf("remove transcript fixture: %v", err)
				}
			case "header-only":
				body, err := json.Marshal(header)
				if err != nil {
					t.Fatalf("marshal transcript header: %v", err)
				}
				body = append(body, '\n')
				if err := os.WriteFile(transcriptPath, body, 0o644); err != nil {
					t.Fatalf("write header-only transcript fixture: %v", err)
				}
			}

			restored := restoreSession(t, dir, meta,
				withRestoreClient(envRestoreClient("restored")),
				withRestoreProfile(NewOpenAIProfile("gpt-5.2")),
				withRestoreEnv(execenv.NewLocalExecutionEnvironment(dir)),
				withRestoreConfig(RestoreSessionConfig{testOnly: testCfg}),
			)
			sendOneUserInput(t, restored, "again")
			if got := countEnvironmentTurns(restored); got != 1 {
				t.Fatalf("%s restore environment turns = %d, want one newly emitted full block", transcriptState, got)
			}
			state := restored.envTracker.State()
			if !state.HasSent {
				t.Fatalf("%s restore did not persist an environment report", transcriptState)
			}
			restoredMeta := loadMetaForTest(t, restored)
			if restoredMeta.EnvContext == nil || !restoredMeta.EnvContext.HasSent {
				t.Fatalf("%s restore did not checkpoint the emitted environment report: %+v", transcriptState, restoredMeta.EnvContext)
			}
		})
	}
}

func TestRestoreFailureEnvironmentIsSeededWithoutLiveReplay(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	start, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "restore-environment",
		Input:            []appwire.InputItem{{Type: "text", Text: "restore-input"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, claimed, err := sess.claimClientMutationStart(); err != nil || !claimed {
		t.Fatalf("claim start: claimed=%v err=%v", claimed, err)
	}
	// Persist the failure intent, then stop before recovery has appended any
	// model context or input. Resume owns the remaining durable transaction.
	if err := sess.beginClientMutationFailure("restore-environment", errors.New("fixture failure")); err != nil {
		t.Fatal(err)
	}
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	onDisk, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(restored.stateDir, restored.id), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	entries := onDisk.Entries
	environments, inputs := 0, 0
	for _, entry := range entries {
		switch entry.Turn.Kind {
		case schema.TurnEnvironment:
			environments++
			if entry.Turn.StableTurnID == "" || entry.Turn.StableTurnID == start.Turn.ID {
				t.Fatalf("environment identity = %q, runnable identity = %q", entry.Turn.StableTurnID, start.Turn.ID)
			}
		case schema.TurnUserInput:
			if entry.Turn.StableTurnID == start.Turn.ID {
				inputs++
			}
		}
	}
	if environments != 1 || inputs != 1 {
		t.Fatalf("seeded recovery entries: environment=%d input=%d", environments, inputs)
	}
	var observed []events.EventKind
	drained := make(chan struct{})
	restored.ConsumeEventsLossless(func(event events.SessionEvent) {
		observed = append(observed, event.Kind)
	}, func() { close(drained) })
	restored.Close()
	<-drained
	if len(observed) == 0 || observed[0] != events.EventSessionStart {
		t.Fatalf("first restored event must introduce the session; observed %v", observed)
	}
	for _, kind := range observed {
		if kind == events.EventEnvironment {
			t.Fatal("restore replayed environment already present in the seed transcript")
		}
	}
}

func TestColdRestoreReusesSavedSystemPromptVerbatim(t *testing.T) {
	t.Parallel()
	stateDir, promptPath := t.TempDir(), filepath.Join(t.TempDir(), "launch-prompt.md")
	// The prompt opens with the render-failure diagnostic's words, so the
	// restore path proves it keeps a custom prompt that merely starts like the
	// diagnostic instead of discarding it as prose.
	writeTestFile(t, promptPath, "Template rendering failed: a custom launch prompt. LAUNCH_PROMPT_SENTINEL_4f2a")
	fresh := newSession(t, withStateDir(stateDir), withConfig(SessionConfig{SystemPromptFile: promptPath, testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true}}))
	launch := fresh.cachedSystemPrompt
	fresh.Close()
	meta := loadMetaForTest(t, fresh)
	reuse := func() { // the recorded prompt answers regardless of the old path
		r := restorePromptState(t, stateDir, meta, t.TempDir())
		if !r.systemPromptFrozen || r.cachedSystemPrompt != launch || !strings.Contains(launch, "LAUNCH_PROMPT_SENTINEL_4f2a") ||
			len(r.promptSourceLog) != 1 || r.promptSourceLog[0].Label != restoredSystemPromptLabel {
			t.Fatalf("restore (frozen=%t) sources=%+v did not reuse the recorded prompt:\n%s", r.systemPromptFrozen, r.promptSourceLog, r.cachedSystemPrompt)
		}
	}
	_ = os.Remove(promptPath)
	reuse()
	if _, err := NewSession(w3init_restoreClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{SystemPromptFile: promptPath}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fresh session with a damaged prompt path err = %v, want a read error", err)
	}
	_ = os.Mkdir(promptPath, 0o755)
	reuse()
}

func TestLaunchRenderFailureRecordsNoPromptHeader(t *testing.T) {
	// Not parallel: forceSystemPromptRenderFailure swaps the package-global
	// template renderer.
	stateDir, promptPath := t.TempDir(), filepath.Join(t.TempDir(), "launch-prompt.md")
	writeTestFile(t, promptPath, "OVERRIDE_AFTER_FAILURE_SENTINEL_2d64")
	tpl := executeSystemPromptTemplate
	forceSystemPromptRenderFailure(t)
	sess := newSession(t, withStateDir(stateDir), withConfig(SessionConfig{MaxSubagentDepth: 1,
		SystemPromptFile: promptPath, testOnly: testConfig{skipGitSnapshot: true, noSyncJobStore: true}}))
	id := sess.ID()
	if hdr := sessionHeader(t, stateDir, id); hdr.SystemPrompt != "" {
		t.Fatalf("transcript header recorded %q after a failed render, want no prompt", hdr.SystemPrompt)
	}
	executeSystemPromptTemplate = tpl
	if warning, failed := sess.refreshSystemPromptCache(sess.env); failed || warning != "" {
		t.Fatalf("recovery render: failed=%v warning=%q", failed, warning)
	}
	if !sess.systemPromptFrozen || !strings.Contains(sess.cachedSystemPrompt, "OVERRIDE_AFTER_FAILURE_SENTINEL_2d64") {
		t.Fatalf("recovery render did not freeze the override:\n%s", sess.cachedSystemPrompt)
	}
	sess.Close()
	meta := loadMetaForTest(t, sess) // pre-freeze shape: prose in meta only
	meta.LaunchSystemPrompt = "Template rendering failed: forced. Please report this bug."
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}
	legacyDir := t.TempDir()
	if r := restorePromptState(t, stateDir, meta, legacyDir); !r.systemPromptFrozen ||
		!strings.Contains(r.cachedSystemPrompt, "OVERRIDE_AFTER_FAILURE_SENTINEL_2d64") || !strings.Contains(r.cachedSystemPrompt, legacyDir) {
		t.Fatalf("recorded failure prose swallowed the override:\n%s", r.cachedSystemPrompt)
	}
}

// The personal AGENTS.md a resumed session reads belongs to whoever restores
// it: a hub passes its own concrete config root on resume exactly as it does
// on spawn, while the snapshot carries whatever was true when the session was
// created — nothing at all for a pre-feature session, a stale root for one
// whose hub moved. An empty override is the restorer's own answer too, not a
// request to keep the snapshot's: a hub with no resolvable config root reads no
// personal doc on resume, matching what Settings reports and what its fresh
// sessions do, and never a path a departed hub left behind.
func TestRestoreSessionAppliesTheAgentsDocOverride(t *testing.T) {
	t.Parallel()
	oldDoc := filepath.Join(t.TempDir(), "old-AGENTS.md")
	for _, tc := range []struct{ override, want string }{
		{override: "", want: ""},
		{override: "/new/AGENTS.md", want: "/new/AGENTS.md"},
	} {
		stateDir := t.TempDir()
		seed := newSession(t,
			withStateDir(stateDir),
			withConfig(SessionConfig{
				AgentsDocPath: oldDoc,
				testOnly:      testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			}),
		)
		seed.Close()
		meta := loadMetaForTest(t, seed)
		restored := restoreSession(t, stateDir, meta,
			withRestoreClient(w3init_restoreClient()),
			withRestoreProfile(NewOpenAIProfile("gpt-5.2")),
			withRestoreEnv(execenv.NewLocalExecutionEnvironment(t.TempDir())),
			withRestoreConfig(RestoreSessionConfig{
				AgentsDocPath: tc.override,
				testOnly:      testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			}),
		)
		if got := restored.cfg.AgentsDocPath; got != tc.want {
			t.Errorf("restored AgentsDocPath for override %q = %q, want %q", tc.override, got, tc.want)
		}
	}
}

// A stable delegate restarted from its frozen descriptor reads the personal
// doc of whoever is running the tree now, not the one named when it was
// frozen: after a resume through a hub whose config root moved, a root session
// and its delegates would otherwise load different personal instructions.
func TestFrozenDescriptorTakesTheAgentsDocPathFromTheLiveParent(t *testing.T) {
	t.Parallel()
	frozen := SessionConfig{AgentsDocPath: "/old/AGENTS.md"}.toSnapshot()
	got := subagentConfigFromFrozenDescriptor(frozen, SessionConfig{AgentsDocPath: "/hub/AGENTS.md"})
	if got.AgentsDocPath != "/hub/AGENTS.md" {
		t.Fatalf("frozen-descriptor AgentsDocPath = %q, want the live parent's %q (frozen was %q)", got.AgentsDocPath, "/hub/AGENTS.md", "/old/AGENTS.md")
	}
}

// A frozen-descriptor delegate shares the host-local MCP OAuth credential
// store of the process hosting the tree now, just like StateDir: the snapshot
// cannot carry a runtime root, and a direct CLI delegate must not fall back to
// a different store than its parent.
func TestFrozenDescriptorTakesMCPOAuthStoreRootFromTheLiveParent(t *testing.T) {
	t.Parallel()
	frozen := SessionConfig{MCPOAuthStoreRoot: "/old/mcp-oauth"}.toSnapshot()
	got := subagentConfigFromFrozenDescriptor(frozen, SessionConfig{MCPOAuthStoreRoot: "/live/mcp-oauth"})
	if got.MCPOAuthStoreRoot != "/live/mcp-oauth" {
		t.Fatalf("frozen-descriptor MCPOAuthStoreRoot = %q, want the live parent's %q", got.MCPOAuthStoreRoot, "/live/mcp-oauth")
	}
}

// The third path into a child's config, and the one the two rules above do not
// cover: a stable delegate restarted from its committed descriptor, whose
// snapshot names the path that was true when the delegate was frozen. A hub
// whose config root moved between runs would otherwise leave a resumed root
// session and the delegates it restores on different personal instructions.
func TestRestoredDelegateTakesTheAgentsDocPathFromTheLiveParent(t *testing.T) {
	fixture := newColdDelegateFixtureConfigured(t, "", func(descriptor *delegatestore.Descriptor) {
		descriptor.Config.AgentsDocPath = "/old/AGENTS.md"
	})
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	root.cfg.AgentsDocPath = "/hub/AGENTS.md"

	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	defer func() {
		_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(errors.New("test complete"), "construction_failed"))
	}()

	sub, _, err := (delegateRuntime{owner: root}).restoreIdle(started)
	if err != nil {
		t.Fatalf("restoreIdle: %v", err)
	}
	defer sub.sess.discardRestoredCandidate()
	if got := sub.sess.cfg.AgentsDocPath; got != "/hub/AGENTS.md" {
		t.Fatalf("restored delegate AgentsDocPath = %q, want the live parent's %q (the descriptor froze %q)", got, "/hub/AGENTS.md", "/old/AGENTS.md")
	}
}

// --export-atif is json:"-" on SessionConfig, so the saved meta cannot carry it
// into a resumed session. A restoring invocation that asks for a trajectory
// must still get one at Close (#4672).
func TestRestoreSessionExportsATIFWhenTheInvocationAsks(t *testing.T) {
	stateDir := t.TempDir()
	sessionID := "02wMz5Txv5aIxgf9yVdd0N"
	now := time.Unix(1700000000, 0).UTC()
	meta := schema.SessionMeta{
		ID:        sessionID,
		ProfileID: "openai",
		Model:     "gpt-5.2",
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatal(err)
	}
	transcripttest.SeedTranscript(t, stateDir, meta, schema.NewTurn(schema.TurnUserInput, llm.User("resume me")))

	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai", liveModels: attemptRecordingLiveModels("openai", "gpt-5.2")})
	exportPath := filepath.Join(t.TempDir(), "trajectory.json")
	restored := restoreSession(t, stateDir, meta,
		withRestoreClient(client),
		withRestoreProfile(NewOpenAIProfile("gpt-5.2")),
		withRestoreEnv(execenv.NewLocalExecutionEnvironment(t.TempDir())),
		withRestoreConfig(RestoreSessionConfig{
			ExportATIFPath: exportPath,
			testOnly:       testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
		}),
	)
	restored.Close()
	if _, err := os.Stat(exportPath); err != nil {
		t.Fatalf("restored session wrote no ATIF trajectory: %v", err)
	}
}

// ── Local environment image results ──────────────────────────────────────────

func TestParseImageResult_ExtractsImageData(t *testing.T) {
	t.Parallel()
	// Simulate what ReadFile returns for an image.
	pngHeader := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x01}
	encoded := base64.StdEncoding.EncodeToString(pngHeader)
	readOutput := fmt.Sprintf("[image: png, %d bytes, base64 data follows]\n%s", len(pngHeader), encoded)

	got := tool.ParseImageResult("photo.png", readOutput)
	if got == nil {
		t.Fatal("expected non-nil tool.ImageResult")
	}
	if !bytes.Equal(got.Data, pngHeader) {
		t.Fatalf("Data mismatch: got %v, want %v", got.Data, pngHeader)
	}
	if got.MediaType != "image/png" {
		t.Fatalf("MediaType = %q, want image/png", got.MediaType)
	}
	wantText := fmt.Sprintf("[image: png, %d bytes, base64 data follows]", len(pngHeader))
	if got.Text != wantText {
		t.Fatalf("Text = %q, want %q", got.Text, wantText)
	}
}

func TestParseImageResult_ReturnsNilForNonImage(t *testing.T) {
	t.Parallel()
	got := tool.ParseImageResult("code.go", "1 | package main\n2 | func main() {}\n")
	if got != nil {
		t.Fatal("expected nil for non-image content")
	}
}

func TestReadFile_Image_EndToEnd_ToolExecResult(t *testing.T) {
	t.Parallel()
	// End-to-end: read_file on a real PNG → env returns base64 → tool.ParseImageResult
	// extracts bytes → tool.ExecResult has ImageData set. This is the path that
	// sends images to the model for visual inspection.
	dir := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(dir)

	// Write a minimal valid PNG (just the magic bytes + enough to detect).
	pngData := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x01}
	if err := os.WriteFile(filepath.Join(dir, "board.png"), pngData, 0644); err != nil {
		t.Fatal(err)
	}

	// Step 1: ReadFile returns base64 image output.
	output, err := env.ReadFile("board.png", nil, nil)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !strings.HasPrefix(output, "[image:") {
		t.Fatalf("expected [image: prefix, got: %q", output[:min(len(output), 50)])
	}

	// Step 2: tool.ParseImageResult extracts the image data.
	img := tool.ParseImageResult("board.png", output)
	if img == nil {
		t.Fatal("tool.ParseImageResult returned nil — image not detected")
	}
	if !bytes.Equal(img.Data, pngData) {
		t.Fatalf("image data mismatch: got %d bytes, want %d", len(img.Data), len(pngData))
	}
	if img.MediaType != "image/png" {
		t.Fatalf("MediaType = %q, want image/png", img.MediaType)
	}
}

func TestParseDocumentResult_ExtractsPDFData(t *testing.T) {
	t.Parallel()
	pdfContent := []byte("%PDF-1.4 content\x00\x01")
	encoded := base64.StdEncoding.EncodeToString(pdfContent)
	readOutput := fmt.Sprintf("[document: pdf, %d bytes, base64 data follows]\n%s", len(pdfContent), encoded)

	got := tool.ParseDocumentResult("invoice.pdf", readOutput)
	if got == nil {
		t.Fatal("expected non-nil result for document")
	}
	if !bytes.Equal(got.Data, pdfContent) {
		t.Fatalf("Data mismatch: got %v, want %v", got.Data, pdfContent)
	}
	if got.MediaType != "application/pdf" {
		t.Fatalf("MediaType = %q, want application/pdf", got.MediaType)
	}
	wantText := fmt.Sprintf("[document: pdf, %d bytes, base64 data follows]", len(pdfContent))
	if got.Text != wantText {
		t.Fatalf("Text = %q, want %q", got.Text, wantText)
	}
}

func TestParseDocumentResult_ReturnsNilForNonDocument(t *testing.T) {
	t.Parallel()
	got := tool.ParseDocumentResult("code.go", "1 | package main\n2 | func main() {}\n")
	if got != nil {
		t.Fatal("expected nil for non-document content")
	}
}

func TestReadFile_PDF_EndToEnd_ToolExecResult(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(dir)

	pdfData := []byte("%PDF-1.4 invoice content\x00\x01\x02")
	if err := os.WriteFile(filepath.Join(dir, "report.pdf"), pdfData, 0644); err != nil {
		t.Fatal(err)
	}

	// Step 1: ReadFile returns base64 document output.
	output, err := env.ReadFile("report.pdf", nil, nil)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !strings.HasPrefix(output, "[document:") {
		t.Fatalf("expected [document: prefix, got: %q", output[:min(len(output), 50)])
	}

	// Step 2: tool.ParseDocumentResult extracts the document data.
	doc := tool.ParseDocumentResult("report.pdf", output)
	if doc == nil {
		t.Fatal("tool.ParseDocumentResult returned nil")
	}
	if !bytes.Equal(doc.Data, pdfData) {
		t.Fatalf("data mismatch: got %d bytes, want %d", len(doc.Data), len(pdfData))
	}
	if doc.MediaType != "application/pdf" {
		t.Fatalf("MediaType = %q, want application/pdf", doc.MediaType)
	}
}

// TestReadFile_RealPDF_DetectedByItsBytes checks that a file's content can make
// it a document.
//
// The extension decides first (execenv.detectDocumentFormat), so a fixture named
// `.pdf` shows nothing about detection by content. After detection, read_file
// parses the document to count its pages, and tool.dispatchedResult exempts it
// from raster decoding.
//
// Content decides detection only in the magic-byte branch, reached when the
// extension does not claim a PDF. Reading the same path with the same tool,
// twice, differing only in the bytes on disk, is therefore the whole oracle: a
// real PDF must come back as a document carrying application/pdf, and a
// non-PDF must not. It runs through the production read_file tool -- the
// registered executor, not ReadFile directly -- so the environment, the
// document parse and the exemption are all in the path.
func TestReadFile_RealPDF_DetectedByItsBytes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	tracked := ""
	reg := tool.NewRegistry()
	if err := registerFileTools(reg, &toolDeps{readGuard: filetool.Tracker{
		TrackRead:              func(path string) { tracked = path },
		ReadBeforeWriteWarning: func(string) string { return "" },
	}}); err != nil {
		t.Fatalf("registerFileTools: %v", err)
	}
	env := execenv.NewLocalExecutionEnvironment(dir)
	readFile := func(name string, content []byte) tool.ExecResult {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		args, err := json.Marshal(map[string]any{"file_path": name, "intent": "inspect"})
		if err != nil {
			t.Fatalf("marshal args: %v", err)
		}
		return reg.ExecuteCall(context.Background(), env, llm.ToolCallData{ID: "read", Name: "read_file", Arguments: args})
	}

	pdf := agenttest.PDF(t)
	res := readFile("mystery.dat", pdf)
	if res.IsError {
		t.Fatalf("read_file rejected a real PDF: %#v", res)
	}
	if !strings.HasPrefix(res.Output, "[document: pdf,") {
		t.Fatalf("read_file did not classify a real PDF as a document: output = %q", res.Output[:min(len(res.Output), 60)])
	}
	if res.ImageMediaType != "application/pdf" {
		t.Fatalf("media type = %q, want application/pdf", res.ImageMediaType)
	}
	if !bytes.Equal(res.ImageData, pdf) {
		t.Fatalf("the model would receive %d bytes, want the file's %d", len(res.ImageData), len(pdf))
	}
	if tracked != "mystery.dat" {
		t.Fatalf("read guard tracked %q", tracked)
	}

	// The control: same tool, same path, bytes that are not a PDF. Without
	// this, "is a document" is satisfied by any file at all and the assertion
	// above measures nothing about the bytes.
	if res := readFile("mystery.dat", []byte("plain text, no header\n")); res.IsError ||
		strings.HasPrefix(res.Output, "[document:") || len(res.ImageData) != 0 {
		t.Fatalf("a non-PDF read through the same path came back as a document: %#v", res)
	}

	// A truncated header is the near miss: it shares a prefix with the real
	// thing and must still be read as text.
	if res := readFile("mystery.dat", []byte("%PDF")); res.IsError ||
		strings.HasPrefix(res.Output, "[document:") || len(res.ImageData) != 0 {
		t.Fatalf("an incomplete PDF signature was accepted as a document: %#v", res)
	}
}

// ── Resource caps boundary ───────────────────────────────────────────────────

type renderedResourceCaps struct {
	CPUs     float64 `json:"cpus"`
	MemoryMB int64   `json:"memory_mb"`
}

// promptResourceCaps decodes the resource caps the session hands the
// environment template, from the typed prompt input; ok is false when it
// hands none.
func promptResourceCaps(t *testing.T, s *Session) (renderedResourceCaps, bool) {
	t.Helper()
	data, _ := s.buildPromptData(s.env)
	if data.ResourceCapsJSON == "" {
		return renderedResourceCaps{}, false
	}
	var caps renderedResourceCaps
	decoder := json.NewDecoder(strings.NewReader(data.ResourceCapsJSON))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&caps); err != nil {
		t.Fatalf("decode resource caps %q: %v", data.ResourceCapsJSON, err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		t.Fatalf("resource caps %q have trailing data: %v", data.ResourceCapsJSON, err)
	}
	return caps, true
}

// cgroupV2HostEnv serves a one-CPU, 2 GiB cgroup v2 layout through the
// optional host-file seam while its model-facing shell is masked: ExecCommand
// succeeds with no output, as the enforced wrapper does when it hides /sys.
type cgroupV2HostEnv struct {
	*execenv.LocalExecutionEnvironment
}

func (e *cgroupV2HostEnv) Platform() string  { return "linux" }
func (e *cgroupV2HostEnv) OSVersion() string { return "Linux fixture" }

func (e *cgroupV2HostEnv) ExecCommand(context.Context, string, int, string, map[string]string) (execenv.ExecResult, error) {
	return execenv.ExecResult{ExitCode: 0}, nil
}

func (e *cgroupV2HostEnv) ReadHostFile(path string) ([]byte, error) {
	files := map[string]string{
		"/proc/self/cgroup":                        "0::/docker/fixture\n",
		"/proc/self/mountinfo":                     "29 23 0:26 / /sys/fs/cgroup rw,nosuid,nodev,noexec,relatime - cgroup2 cgroup rw\n",
		"/sys/fs/cgroup/docker/fixture/cpu.max":    "100000 100000\n",
		"/sys/fs/cgroup/docker/fixture/memory.max": "2147483648\n",
		"/sys/fs/cgroup/docker/cpu.max":            "max 100000\n",
		"/sys/fs/cgroup/docker/memory.max":         "max\n",
		"/proc/meminfo":                            "MemTotal: 65536000 kB\nMemAvailable: 32768000 kB\n",
	}
	content, ok := files[path]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return []byte(content), nil
}

func TestRenderedEnvironmentUsesTrustedStructuredResourcesWhenModelShellMasked(t *testing.T) {
	t.Parallel()
	env := &cgroupV2HostEnv{LocalExecutionEnvironment: execenv.NewLocalExecutionEnvironment(t.TempDir())}
	info := workspace.SnapshotEnvironment(env, clock.Real())
	if info.Resources == nil || info.Resources.CPUs != 1 || info.Resources.MemoryMB != 2048 {
		t.Fatalf("trusted resource snapshot = %+v, want finite fixture caps", info.Resources)
	}

	sess := newSession(t, withConfig(SessionConfig{
		testOnly: testConfig{
			skipGitSnapshot: true,
			environmentInfo: func(execenv.ExecutionEnvironment, clock.Clock) schema.EnvironmentInfo {
				return info
			},
		},
	}))
	prompt, warning, _ := sess.renderSystemPrompt(sess.env)
	if warning != "" {
		t.Fatalf("render system prompt: %s", warning)
	}
	caps, ok := promptResourceCaps(t, sess)
	if !ok {
		t.Fatal("prompt data carries no finite resource payload")
	}
	if caps.CPUs != info.Resources.CPUs || caps.MemoryMB != info.Resources.MemoryMB {
		t.Fatalf("prompt resource payload = %+v, want cpus=%v memory_mb=%d",
			caps, info.Resources.CPUs, info.Resources.MemoryMB)
	}
	// The payload is Go-generated JSON, so the rendered prompt must carry it
	// verbatim, once.
	data, _ := sess.buildPromptData(sess.env)
	if payload := data.ResourceCapsJSON; strings.Count(prompt, payload) != 1 {
		t.Fatalf("rendered prompt carries resource payload %s %d times, want once", payload, strings.Count(prompt, payload))
	}
}

func TestRenderedEnvironmentOmitsUnknownOrUnlimitedResources(t *testing.T) {
	t.Parallel()
	for name, resources := range map[string]*schema.ResourceCaps{
		"unknown":   nil,
		"unlimited": {},
	} {
		t.Run(name, func(t *testing.T) {
			info := schema.EnvironmentInfo{WorkingDir: t.TempDir(), Platform: "linux", Resources: resources}
			sess := newSession(t, withConfig(SessionConfig{
				testOnly: testConfig{
					skipGitSnapshot: true,
					environmentInfo: func(execenv.ExecutionEnvironment, clock.Clock) schema.EnvironmentInfo {
						return info
					},
				},
			}))
			_, warning, _ := sess.renderSystemPrompt(sess.env)
			if warning != "" {
				t.Fatalf("render system prompt: %s", warning)
			}
			if caps, ok := promptResourceCaps(t, sess); ok {
				t.Fatalf("prompt data carries a resource payload for %s resources: %+v", name, caps)
			}
		})
	}
}

// TestRenderedEnvironmentDisclosesResourceCapsAreShared guards the prompt's
// honesty about memory: the caps env_info advertises are the whole
// environment's, shared by every session and delegate in it, not a per-session
// allowance. Issue #496. The disclosure is tied to the caps: when there are none
// to advertise, there is nothing to say they are shared.
func TestRenderedEnvironmentDisclosesResourceCapsAreShared(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		resources        *schema.ResourceCaps
		disableSubagents bool
		leafDelegate     bool
		want             bool
	}{
		"finite caps are disclosed as shared":                          {resources: &schema.ResourceCaps{CPUs: 2, MemoryMB: 4096}, want: true},
		"finite caps are disclosed as shared when delegation disabled": {resources: &schema.ResourceCaps{CPUs: 2, MemoryMB: 4096}, disableSubagents: true, want: true},
		"finite caps are disclosed as shared for leaf delegate":        {resources: &schema.ResourceCaps{CPUs: 2, MemoryMB: 4096}, leafDelegate: true, want: true},
		"no caps means no disclosure":                                  {resources: nil, want: false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			info := schema.EnvironmentInfo{WorkingDir: t.TempDir(), Platform: "linux", Resources: tc.resources}
			cfg := SessionConfig{
				DisableSubagents: tc.disableSubagents,
				testOnly: testConfig{
					skipGitSnapshot: true,
					environmentInfo: func(execenv.ExecutionEnvironment, clock.Clock) schema.EnvironmentInfo {
						return info
					},
				},
			}
			if tc.leafDelegate {
				cfg.spawn = spawnConfig{
					parentSessionID:     "resource-caps-parent",
					depth:               1,
					delegationAllowance: 0,
				}
			}
			sess := newSession(t, withConfig(cfg))
			prompt := renderPromptChecked(t, sess)
			if got := strings.Contains(prompt, "shared by every session and delegate"); got != tc.want {
				t.Fatalf("prompt discloses shared caps = %v, want %v\nprompt:\n%s", got, tc.want, prompt)
			}
		})
	}
}

// ── Environment escalation ───────────────────────────────────────────────────

// deniedResult builds a tool.ExecResult carrying a typed file-tool sandbox denial,
// exactly as ExecuteCall would return one after a securepath refusal.
func deniedResult(path string) (tool.ExecResult, *sandbox.DeniedError) {
	d := &sandbox.DeniedError{
		Mode:        sandbox.ModeReadOnly,
		Tool:        "write_file",
		Path:        path,
		Reason:      "outside the sandbox's writable roots",
		ReasonKind:  sandbox.DenialOutsideWriteRoots, // a CURABLE containment denial
		GrantTarget: path,                            // whose grant could complete it
	}
	return tool.ExecResult{
		ToolName:   "write_file",
		CallID:     "call_1",
		Output:     d.Error(),
		FullOutput: d.Error(),
		IsError:    true,
		Err:        d,
	}, d
}

// succeededResult is what a re-run under a grant returns.
func succeededResult() tool.ExecResult {
	return tool.ExecResult{ToolName: "write_file", CallID: "call_1", Output: "wrote /etc/hosts", FullOutput: "wrote /etc/hosts"}
}

// escalatableSession returns a root, interactive session with one live subscriber
// — the only configuration that escalates.
func escalatableSession(t *testing.T, opts ...sessionOpt) *Session {
	t.Helper()
	s := newSession(t, opts...)
	s.SetSubscriberCountFunc(func() int { return 1 })
	return s
}

// pendingIDs snapshots the ids of currently-blocked escalations.
func pendingIDs(s *Session) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.pendingEscalations))
	for id := range s.pendingEscalations {
		ids = append(ids, id)
	}
	return ids
}

// awaitPending blocks until exactly want escalations are pending (or fails).
func awaitPending(t *testing.T, s *Session, want int) []string {
	t.Helper()
	var ids []string
	testwait.UntilSeen(t, fmt.Sprintf("%d pending escalations", want), func() (bool, string) {
		ids = pendingIDs(s)
		return len(ids) == want, strconv.Itoa(len(ids))
	})
	return ids
}

// noRerun fails the test if the re-run path is ever taken.
func noRerun(t *testing.T) func(context.Context) tool.ExecResult {
	t.Helper()
	return func(context.Context) tool.ExecResult {
		t.Fatal("rerun must not be called for a non-escalating denial")
		return tool.ExecResult{}
	}
}

// startEscalation launches escalateOnSandboxDenial on s in its own goroutine
// and returns the buffered channel its final result lands in.
func startEscalation(ctx context.Context, s *Session, callName string, res tool.ExecResult, rerun func(context.Context) tool.ExecResult) <-chan tool.ExecResult {
	done := make(chan tool.ExecResult, 1)
	go func() { done <- s.escalateOnSandboxDenial(ctx, callName, res, rerun) }()
	return done
}

// rerunSucceeds is the re-run closure for an approval whose call succeeds.
func rerunSucceeds(context.Context) tool.ExecResult { return succeededResult() }

func TestEscalation_GateMatrix(t *testing.T) {
	t.Parallel()
	res, _ := deniedResult("/etc/hosts")

	// Each case configures the session fully: only "with a live subscriber, root,
	// interactive, non-sensitive" escalates. The base leaves subscriberCountFn nil.
	cases := []struct {
		name   string
		mutate func(*Session)
	}{
		{"non_interactive", func(s *Session) {
			s.SetSubscriberCountFunc(func() int { return 1 })
			s.cfg.NonInteractive = true
		}},
		{"subagent", func(s *Session) {
			s.SetSubscriberCountFunc(func() int { return 1 })
			s.restoredMetaIsSubagent = true
		}},
		{"zero_subscribers", func(s *Session) { s.SetSubscriberCountFunc(func() int { return 0 }) }},
		{"nil_subscriber_probe", func(s *Session) { /* leave subscriberCountFn nil */ }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newSession(t)
			tc.mutate(s)
			got := s.escalateOnSandboxDenial(context.Background(), "write_file", res, noRerun(t))
			if !got.IsError || got.Err == nil {
				t.Fatalf("non-escalating denial must return the original typed error, got %+v", got)
			}
			if len(pendingIDs(s)) != 0 {
				t.Fatalf("no escalation should be pending, saw %v", pendingIDs(s))
			}
		})
	}
}

func TestEscalation_SensitiveDenialNeverEscalates(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	d := &sandbox.DeniedError{Mode: sandbox.ModeReadOnly, Tool: "read_file", Path: "/home/u/.ssh/id_rsa", Reason: "credential path masked", Sensitive: true, ReasonKind: sandbox.DenialMasked}
	res := tool.ExecResult{ToolName: "read_file", CallID: "c", IsError: true, Err: d, FullOutput: d.Error()}
	got := s.escalateOnSandboxDenial(context.Background(), "write_file", res, noRerun(t))
	if !errors.Is(got.Err, d) {
		t.Fatal("a sensitive (masked-secret) denial must stay final, never escalate")
	}
}

func TestEscalation_OnlySingleFileToolsEscalate(t *testing.T) {
	t.Parallel()
	// Only the single-file tools escalate; multi-file (apply_patch) and the browse
	// tools (which walk a directory subtree) stay final, so one grant can never
	// widen more than one leaf. Their underlying denials carry Tool=="write_file"
	// or a read tool, but the allowlist keys on the invoking call name.
	d := &sandbox.DeniedError{Mode: sandbox.ModeReadOnly, Tool: "write_file", Path: "/wt/f", Reason: "writes are denied in this sandbox mode", ReasonKind: sandbox.DenialWritesDisabled, GrantTarget: "/wt/f"}
	res := tool.ExecResult{ToolName: "x", CallID: "c", IsError: true, Err: d, FullOutput: d.Error()}
	for _, callName := range []string{"apply_patch", "glob", "grep", "list_dir", "shell", "read_file_all"} {
		s := escalatableSession(t)
		got := s.escalateOnSandboxDenial(context.Background(), callName, res, noRerun(t))
		if !errors.Is(got.Err, d) {
			t.Fatalf("%s denial must stay final (not a single-file tool)", callName)
		}
		if len(pendingIDs(s)) != 0 {
			t.Fatalf("%s must not register a pending escalation", callName)
		}
	}
}

func TestEscalation_OnlyCurableContainmentDenialsEscalate(t *testing.T) {
	t.Parallel()
	// Uncurable reasons re-deny deterministically on re-run, so they must NOT raise
	// a futile approval card — they stay final like today. Includes the unspecified
	// zero value (fail-closed).
	final := []sandbox.DenialReason{
		sandbox.DenialGitProtected, sandbox.DenialSymlink, sandbox.DenialEscape,
		sandbox.DenialMasked, sandbox.DenialRootTarget, sandbox.DenialUnspecified,
	}
	for _, rk := range final {
		s := escalatableSession(t)
		d := &sandbox.DeniedError{Tool: "write_file", Path: "/wt/f", ReasonKind: rk, GrantTarget: "/wt/f"}
		res := tool.ExecResult{ToolName: "write_file", CallID: "c", IsError: true, Err: d, FullOutput: d.Error()}
		got := s.escalateOnSandboxDenial(context.Background(), "write_file", res, noRerun(t))
		if !errors.Is(got.Err, d) {
			t.Fatalf("reason %v is uncurable and must stay final", rk)
		}
		if len(pendingIDs(s)) != 0 {
			t.Fatalf("reason %v must not raise an escalation", rk)
		}
	}

	// Curable containment reasons DO escalate (for a single-file tool).
	curable := []sandbox.DenialReason{
		sandbox.DenialOutsideReadRoots, sandbox.DenialOutsideWriteRoots, sandbox.DenialWritesDisabled,
	}
	for _, rk := range curable {
		s := escalatableSession(t)
		d := &sandbox.DeniedError{Tool: "read_file", Path: "/etc/x", ReasonKind: rk, GrantTarget: "/etc/x"}
		res := tool.ExecResult{ToolName: "read_file", CallID: "c", IsError: true, Err: d, FullOutput: d.Error()}
		done := startEscalation(context.Background(), s, "read_file", res, rerunSucceeds)
		ids := awaitPending(t, s, 1)
		if err := s.ResolveSandboxEscalation(ids[0], false); err != nil {
			t.Fatalf("resolve: %v", err)
		}
		<-done
	}

	// A containment denial with no GrantTarget is one the grant would refuse at
	// the resolved location (a missing parent, a symlinked leaf, a masked or
	// protected spelling), so it stays final too.
	for _, rk := range curable {
		s := escalatableSession(t)
		d := &sandbox.DeniedError{Tool: "read_file", Path: "/etc/x", ReasonKind: rk}
		res := tool.ExecResult{ToolName: "read_file", CallID: "c", IsError: true, Err: d, FullOutput: d.Error()}
		got := s.escalateOnSandboxDenial(context.Background(), "read_file", res, noRerun(t))
		if !errors.Is(got.Err, d) || len(pendingIDs(s)) != 0 {
			t.Fatalf("reason %v without a grant target must stay final", rk)
		}
	}
}

func TestEscalation_HasAndListPending(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	if s.hasPendingEscalations() {
		t.Fatal("no escalation should be pending initially")
	}
	res, _ := deniedResult("/etc/hosts")
	done := startEscalation(context.Background(), s, "read_file", res, rerunSucceeds)
	ids := awaitPending(t, s, 1)
	if !s.hasPendingEscalations() {
		t.Fatal("HasPendingEscalations must be true while blocked (drives the cross-session attention flag)")
	}
	list := s.PendingEscalations()
	if len(list) != 1 || list[0].EscalationID != ids[0] || list[0].DeniedPath != "/etc/hosts" {
		t.Fatalf("PendingEscalations must expose the redacted card payload for the snapshot: %+v", list)
	}
	if err := s.ResolveSandboxEscalation(ids[0], false); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	<-done
	if s.hasPendingEscalations() || len(s.PendingEscalations()) != 0 {
		t.Fatal("pending escalation state must clear after resolve")
	}
}

func TestEscalation_SnapshotIsInStableRaiseOrder(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	// Raise three escalations in a known order; the snapshot must come back in that
	// raise order every time (not Go's random map order), so a fresh-entry client
	// answers them in the same FIFO as a client that saw them live.
	paths := []string{"/a/first", "/b/second", "/c/third"}
	dones := make([]<-chan tool.ExecResult, len(paths))
	for i, p := range paths {
		res, _ := deniedResult(p)
		dones[i] = startEscalation(context.Background(), s, "read_file", res, rerunSucceeds)
		awaitPending(t, s, i+1) // ensure this one registered before raising the next
	}

	for range 5 {
		snap := s.PendingEscalations()
		if len(snap) != len(paths) {
			t.Fatalf("expected %d pending, got %d", len(paths), len(snap))
		}
		for i, p := range paths {
			if snap[i].DeniedPath != p {
				t.Fatalf("snapshot must be in raise order; index %d = %q, want %q (%+v)", i, snap[i].DeniedPath, p, snap)
			}
		}
	}

	for _, id := range pendingIDs(s) {
		_ = s.ResolveSandboxEscalation(id, false)
	}
	for _, d := range dones {
		<-d
	}
}

func TestEscalation_NonSandboxErrorUntouched(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	res := tool.ExecResult{ToolName: "shell", CallID: "c", IsError: true, FullOutput: "boom", Err: context.DeadlineExceeded}
	got := s.escalateOnSandboxDenial(context.Background(), "write_file", res, noRerun(t))
	if got.FullOutput != "boom" {
		t.Fatal("a non-sandbox error must pass through untouched")
	}
}

func TestEscalation_ApproveThreadsInvocationGrant(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	res, denied := deniedResult("/etc/hosts")

	var gotGrant escalationGrant
	var grantOK bool
	rerun := func(ctx context.Context) tool.ExecResult {
		gotGrant, grantOK = invocationGrant(ctx)
		return succeededResult()
	}

	done := startEscalation(context.Background(), s, "write_file", res, rerun)

	ids := awaitPending(t, s, 1)
	if err := s.ResolveSandboxEscalation(ids[0], true); err != nil {
		t.Fatalf("resolve approve: %v", err)
	}
	got := <-done

	if want := (escalationGrant{path: denied.Path, target: denied.Path}); !grantOK || gotGrant != want {
		t.Fatalf("re-run ctx must carry the granted path %+v, got %+v (ok=%v)", want, gotGrant, grantOK)
	}
	if got.IsError || got.FullOutput != "wrote /etc/hosts" {
		t.Fatalf("approve must return the successful re-run output, got %+v", got)
	}
	// The grant must not have leaked onto the session or its policy.
	if len(pendingIDs(s)) != 0 {
		t.Fatalf("escalation should be removed after resolve, saw %v", pendingIDs(s))
	}
}

// A denial whose path crosses a symlink shows the resolved target on the card,
// notes the path as requested, and grants exactly that target.
func TestEscalation_ApprovalTargetsResolvedLocation(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	res, denied := deniedResult("/tmp/link/out.txt")
	denied.GrantTarget = "/private/tmp/real/out.txt"

	grants := make(chan escalationGrant, 1)
	rerun := func(ctx context.Context) tool.ExecResult {
		grant, _ := invocationGrant(ctx)
		grants <- grant
		return succeededResult()
	}
	done := startEscalation(context.Background(), s, "write_file", res, rerun)

	ids := awaitPending(t, s, 1)
	card := s.PendingEscalations()[0]
	if card.DeniedPath != denied.GrantTarget || card.RequestedPath != denied.Path {
		t.Fatalf("card shows target %q requested as %q; want target %q requested as %q", card.DeniedPath, card.RequestedPath, denied.GrantTarget, denied.Path)
	}
	if err := s.ResolveSandboxEscalation(ids[0], true); err != nil {
		t.Fatalf("resolve approve: %v", err)
	}
	<-done
	if got, want := <-grants, (escalationGrant{path: denied.Path, target: denied.GrantTarget}); got != want {
		t.Fatalf("re-run grant = %+v, want %+v", got, want)
	}
}

func TestEscalation_DenyReturnsTypedError(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	res, denied := deniedResult("/etc/hosts")

	done := startEscalation(context.Background(), s, "write_file", res, noRerun(t))

	ids := awaitPending(t, s, 1)
	if err := s.ResolveSandboxEscalation(ids[0], false); err != nil {
		t.Fatalf("resolve deny: %v", err)
	}
	got := <-done
	if !errors.Is(got.Err, denied) || !got.IsError || got.FullOutput != res.FullOutput {
		t.Fatalf("deny must return the original typed denial byte-for-byte, got %+v", got)
	}
}

func TestEscalation_ContextCancelDenies(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	res, _ := deniedResult("/etc/hosts")
	ctx, cancel := context.WithCancel(context.Background())

	done := startEscalation(ctx, s, "write_file", res, noRerun(t))

	awaitPending(t, s, 1)
	cancel() // turn interrupt
	got := <-done
	if !got.IsError {
		t.Fatal("a context cancel (turn interrupt) must resolve to the typed denial")
	}
	if len(pendingIDs(s)) != 0 {
		t.Fatalf("cancel must clear the pending escalation, saw %v", pendingIDs(s))
	}
}

func TestEscalation_CloseCancels(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	res, _ := deniedResult("/etc/hosts")

	done := startEscalation(context.Background(), s, "write_file", res, noRerun(t))

	awaitPending(t, s, 1)
	s.Close()
	select {
	case got := <-done:
		if !got.IsError {
			t.Fatal("Close must resolve a blocked escalation to the typed denial")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Close did not unblock the escalation (goroutine leak)")
	}
}

func TestEscalation_UnknownResolveIsError(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	if err := s.ResolveSandboxEscalation("no_such_id", true); err == nil {
		t.Fatal("resolving an unknown id must return an error, not panic or block")
	}
}

func TestEscalation_DoubleResolveSecondIsError(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	res, _ := deniedResult("/etc/hosts")
	done := startEscalation(context.Background(), s, "write_file", res, rerunSucceeds)
	ids := awaitPending(t, s, 1)
	if err := s.ResolveSandboxEscalation(ids[0], true); err != nil {
		t.Fatalf("first resolve: %v", err)
	}
	<-done
	if err := s.ResolveSandboxEscalation(ids[0], true); err == nil {
		t.Fatal("a second resolve of the same id must error (no double-approve)")
	}
}

func TestEscalation_ConcurrentDenialsDistinctWaiters(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	resA, _ := deniedResult("/etc/hosts")
	resB, _ := deniedResult("/etc/passwd")

	outA := startEscalation(context.Background(), s, "write_file", resA, func(context.Context) tool.ExecResult {
		return tool.ExecResult{FullOutput: "approved"}
	})
	outB := startEscalation(context.Background(), s, "write_file", resB, func(context.Context) tool.ExecResult {
		return tool.ExecResult{FullOutput: "approved"}
	})

	ids := awaitPending(t, s, 2)
	// Approve one, deny the other. Map order is nondeterministic, so both reruns
	// return "approved"; we assert exactly one waiter approved and one denied —
	// proving each id routes to its own distinct waiter, never cross-wiring.
	if err := s.ResolveSandboxEscalation(ids[0], true); err != nil {
		t.Fatalf("resolve[0]: %v", err)
	}
	if err := s.ResolveSandboxEscalation(ids[1], false); err != nil {
		t.Fatalf("resolve[1]: %v", err)
	}
	approved := 0
	denied := 0
	for _, r := range []tool.ExecResult{<-outA, <-outB} {
		if r.FullOutput == "approved" && !r.IsError {
			approved++
		} else if r.IsError {
			denied++
		}
	}
	if approved != 1 || denied != 1 {
		t.Fatalf("two distinct waiters must each get their own decision; approved=%d denied=%d", approved, denied)
	}
}

func TestEscalation_EmitsRedactedRequestedEvent(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	var mu sync.Mutex
	var evs []events.SessionEvent
	drained := startEventDrain(s, &mu, &evs)

	// A non-sensitive denial carries the full literal path for informed consent.
	res, _ := deniedResult("/etc/hosts")
	done := startEscalation(context.Background(), s, "write_file", res, rerunSucceeds)
	ids := awaitPending(t, s, 1)
	_ = s.ResolveSandboxEscalation(ids[0], true)
	<-done

	s.Close()
	<-drained
	var found *events.SandboxEscalationRequestedData
	for i := range evs {
		if d, ok := evs[i].Data.(events.SandboxEscalationRequestedData); ok {
			found = &d
		}
	}
	if found == nil {
		t.Fatal("escalateOnSandboxDenial must emit EventSandboxEscalationRequested before blocking")
	}
	if found.DeniedPath != "/etc/hosts" {
		t.Fatalf("event must carry the full path for informed consent, got %q", found.DeniedPath)
	}
	if found.Kind != string(sandbox.EscalationFileTool) {
		t.Fatalf("a file-tool denial must project the file_tool kind, got %q", found.Kind)
	}
}

func TestEscalation_NeverAppendsHistory(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	before := len(s.history)
	res, _ := deniedResult("/etc/hosts")
	done := startEscalation(context.Background(), s, "write_file", res, rerunSucceeds)
	ids := awaitPending(t, s, 1)
	_ = s.ResolveSandboxEscalation(ids[0], true)
	<-done
	if len(s.history) != before {
		t.Fatalf("escalation must never append a turn to history: before=%d after=%d", before, len(s.history))
	}
}

// startEventDrain starts a goroutine appending every event on s.Events() to
// *evs (guarded by mu), for tests that need to inspect the raw event stream.
// The returned channel closes when the drain loop ends — i.e. after Close()
// has closed the event stream AND every delivered event has been appended —
// so a test that has closed the session can await it and then read *evs as
// final, with no sleep or deadline.
func startEventDrain(s *Session, mu *sync.Mutex, evs *[]events.SessionEvent) chan struct{} {
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for ev := range s.Events() {
			mu.Lock()
			*evs = append(*evs, ev)
			mu.Unlock()
		}
	}()
	return drained
}

// resolvedEventsAfterClose closes the session, waits for the drain to deliver
// every event, and counts the resolved events for the escalation id.
func resolvedEventsAfterClose(s *Session, drained <-chan struct{}, evs *[]events.SessionEvent, id string) int {
	s.Close()
	<-drained
	n := 0
	for _, ev := range *evs {
		if d, ok := ev.Data.(events.SandboxEscalationResolvedData); ok && d.EscalationID == id {
			n++
		}
	}
	return n
}

// TestEscalation_EmitsResolvedEventOnExplicitResolve (wire-honesty spec Part
// B, clearing path 1 of 3: explicit resolve) proves escalateOnSandboxDenial's
// convergence-point exit emits EventSandboxEscalationResolved exactly once
// when ResolveSandboxEscalation delivers the human's decision.
func TestEscalation_EmitsResolvedEventOnExplicitResolve(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	var mu sync.Mutex
	var evs []events.SessionEvent
	drained := startEventDrain(s, &mu, &evs)

	res, _ := deniedResult("/etc/hosts")
	done := startEscalation(context.Background(), s, "write_file", res, noRerun(t))
	ids := awaitPending(t, s, 1)
	if err := s.ResolveSandboxEscalation(ids[0], false); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	<-done
	if n := resolvedEventsAfterClose(s, drained, &evs, ids[0]); n != 1 {
		t.Fatalf("escalation %q emitted %d resolved events, want exactly 1", ids[0], n)
	}
}

// TestEscalation_EmitsResolvedEventOnTurnInterrupt (wire-honesty spec Part B,
// clearing path 2 of 3: turn-interrupt) proves the same convergence-point exit
// emits EventSandboxEscalationResolved exactly once when the tool-exec ctx is
// cancelled (the select's ctx.Done() arm), independent of any explicit
// resolve.
func TestEscalation_EmitsResolvedEventOnTurnInterrupt(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	var mu sync.Mutex
	var evs []events.SessionEvent
	drained := startEventDrain(s, &mu, &evs)

	res, _ := deniedResult("/etc/hosts")
	ctx, cancel := context.WithCancel(context.Background())
	done := startEscalation(ctx, s, "write_file", res, noRerun(t))
	ids := awaitPending(t, s, 1)
	cancel() // turn interrupt
	<-done
	if n := resolvedEventsAfterClose(s, drained, &evs, ids[0]); n != 1 {
		t.Fatalf("escalation %q emitted %d resolved events, want exactly 1", ids[0], n)
	}
}

// TestEscalation_CloseEmitsAtMostOneResolvedEvent (wire-honesty spec Part B,
// clearing path 3 of 3: session close) pins what the close path actually
// guarantees. Unlike resolve/interrupt (paths 1-2 above, where the session
// outlives the emit and exactly-once delivery is deterministic), close races
// the convergence defer against its own teardown: cancelAllEscalations
// unblocks the waiter and Close then proceeds to
// close the event stream, so the defer's emit lands only if it reaches
// sendEvent before stream.closed flips — sendEvent drops post-close sends by
// design (best-effort, accepted at review). This test's escalation goroutine
// is caller-owned and unjoined by Close (the production tool-execution path
// is ordered by toolEventsWG; a bare test goroutine is not), so
// delivery here is genuinely unordered. The close-path contract is therefore:
// the escalation returns, the waiter is pruned, and the resolved event
// appears AT MOST once — never twice, regardless of which select arm won.
func TestEscalation_CloseEmitsAtMostOneResolvedEvent(t *testing.T) {
	t.Parallel()
	s := escalatableSession(t)
	var mu sync.Mutex
	var evs []events.SessionEvent
	drained := startEventDrain(s, &mu, &evs)

	res, _ := deniedResult("/etc/hosts")
	done := startEscalation(context.Background(), s, "write_file", res, noRerun(t))
	ids := awaitPending(t, s, 1)
	s.Close()
	// done receives only after escalateOnSandboxDenial has fully returned —
	// deferred waiter-prune and emit attempt included — and drained closes
	// only after Close's close(s.stream.queue) ended the drain loop with every
	// delivered event appended. After both, evs is final: no sleep, no
	// deadline, and a dropped emit is indistinguishable from none ever sent,
	// which is exactly the contract under test.
	<-done
	n := resolvedEventsAfterClose(s, drained, &evs, ids[0])
	awaitPending(t, s, 0)
	if n > 1 {
		t.Fatalf("escalation %q emitted %d resolved events on close, want at most 1", ids[0], n)
	}
}

// recordingEscalationSession is escalatableSession with a transcript, so the
// approval history NOTICE has somewhere to land.
func recordingEscalationSession(t *testing.T) *Session {
	t.Helper()
	return escalatableSession(t, withConfig(SessionConfig{
		StateDir: t.TempDir(),
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
}

// approvalDecisions lists the approval NOTICE entries the transcript holds.
func approvalDecisions(t *testing.T, s *Session) []schema.ApprovalDecisionNotice {
	t.Helper()
	var decisions []schema.ApprovalDecisionNotice
	for _, turn := range entriesOfKind(transcriptTurnsOf(t, s), schema.TurnNotice) {
		if notice := turn.Notice; notice != nil && notice.Kind == schema.NoticeApprovalDecision {
			if notice.ApprovalDecision == nil {
				t.Fatalf("approval NOTICE without its payload: %+v", notice)
			}
			decisions = append(decisions, *notice.ApprovalDecision)
		}
	}
	return decisions
}

// A human's Allow or Deny is history (S16): the transcript records the
// decision, naming the tool, the card's kind and the path, so approval
// history reads the same after a reload as it did live.
func TestEscalation_RecordsTheHumansDecision(t *testing.T) {
	for _, approve := range []bool{true, false} {
		t.Run(fmt.Sprintf("approve=%v", approve), func(t *testing.T) {
			s := recordingEscalationSession(t)
			res, denied := deniedResult("/etc/hosts")
			done := startEscalation(context.Background(), s, "write_file", res, rerunSucceeds)
			ids := awaitPending(t, s, 1)
			if err := s.ResolveSandboxEscalation(ids[0], approve); err != nil {
				t.Fatalf("resolve: %v", err)
			}
			<-done
			want := schema.ApprovalDecisionNotice{EscalationID: ids[0], Approved: approve, Tool: denied.Tool, Kind: "file_tool", DeniedPath: denied.Path}
			if got := approvalDecisions(t, s); len(got) != 1 || got[0] != want {
				t.Fatalf("recorded %+v, want exactly %+v", got, want)
			}
		})
	}
}

// A decision the session accepted is history even when the waiting call
// never reads it: a stop that lands with the human's Allow can win the
// call's select, and the Allow must still be recorded. The waiter here has no
// call reading its channel at all, which is that race decided for the stop.
func TestEscalation_RecordsAnAcceptedDecisionTheStoppedCallNeverRead(t *testing.T) {
	s := recordingEscalationSession(t)
	_, denied := deniedResult("/etc/hosts")
	req := sandbox.NewEscalationRequest("esc_raced", denied)
	s.mu.Lock()
	s.pendingEscalations = map[string]*escalationWaiter{
		req.ID: {ch: make(chan sandbox.EscalationDecision, 1), data: escalationRequestedData(req)},
	}
	s.mu.Unlock()
	if err := s.ResolveSandboxEscalation(req.ID, true); err != nil {
		t.Fatalf("resolve: %v", err)
	}
	want := schema.ApprovalDecisionNotice{EscalationID: req.ID, Approved: true, Tool: denied.Tool, Kind: "file_tool", DeniedPath: denied.Path}
	if got := approvalDecisions(t, s); len(got) != 1 || got[0] != want {
		t.Fatalf("recorded %+v, want exactly %+v", got, want)
	}
}

// Stopping the turn or closing the session ends the wait without a human
// decision, so nothing is recorded as allowed or denied.
func TestEscalation_RecordsNoDecisionWithoutAHuman(t *testing.T) {
	t.Run("turn interrupted", func(t *testing.T) {
		s := recordingEscalationSession(t)
		res, _ := deniedResult("/etc/hosts")
		ctx, cancel := context.WithCancel(context.Background())
		done := startEscalation(ctx, s, "write_file", res, noRerun(t))
		awaitPending(t, s, 1)
		cancel()
		<-done
		if got := approvalDecisions(t, s); len(got) != 0 {
			t.Fatalf("an interrupted escalation recorded %+v", got)
		}
	})
	t.Run("session closed", func(t *testing.T) {
		s := recordingEscalationSession(t)
		res, _ := deniedResult("/etc/hosts")
		done := startEscalation(context.Background(), s, "write_file", res, noRerun(t))
		awaitPending(t, s, 1)
		s.Close()
		select {
		case got := <-done:
			if !got.IsError {
				t.Fatal("Close must still resolve a blocked escalation to the typed denial")
			}
		case <-time.After(30 * time.Second):
			t.Fatal("Close did not unblock the escalation")
		}
		if got := approvalDecisions(t, s); len(got) != 0 {
			t.Fatalf("a closed session recorded %+v as a decision", got)
		}
	})
}
