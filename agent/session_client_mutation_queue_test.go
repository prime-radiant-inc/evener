package agent

import (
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
	"sync"
	"testing"
	"unicode/utf16"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appprojector"
	"primeradiant.com/evener/llm"
)

func TestClientMutation_QueuePublicPathUsesDurableAuthority(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)

	if err := sess.Enqueue(context.Background(), "durable follow-up"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 {
		t.Fatalf("durable queue length = %d, want 1", len(snapshot.InputQueue))
	}
	if snapshot.QueueRevision != 1 {
		t.Fatalf("durable queue revision = %d, want 1", snapshot.QueueRevision)
	}
	entry := snapshot.InputQueue[0]
	if entry.ID == "" {
		t.Fatal("durable queue entry has no stable ID")
	}
	if entry.ClientMutationID == "" {
		t.Fatal("durable queue entry has no client mutation ID")
	}
	if len(entry.Input) != 1 || entry.Input[0].Type != "text" || entry.Input[0].Text != "durable follow-up" {
		t.Fatalf("durable queue input = %#v, want text input", entry.Input)
	}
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
			sess := newQueuePersistTestSession(t, t.TempDir())
			defer sess.Close()
			setTestClientMutationActiveTurn(t, sess, "turn_1")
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
					err := call.call()
					var wire appwire.WireError
					if !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidParams {
						t.Fatalf("error = %T %v, want InvalidParams", err, err)
					}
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
				sum := sha256.Sum256(record.Payload)
				if record.PayloadHash != hex.EncodeToString(sum[:]) {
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
				sess := newQueuePersistTestSession(t, t.TempDir())
				defer sess.Close()
				setTestClientMutationActiveTurn(t, sess, "turn_1")
				if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "steer", Input: valid.input}); err != nil {
					t.Fatalf("AcceptClientMutationSteer: %v", err)
				}
				assertAccepted(t, sess, "steer", sess.clientMutations.Snapshot().PendingExecutions["steer"].Input)
			})
			t.Run("queue", func(t *testing.T) {
				sess := newQueuePersistTestSession(t, t.TempDir())
				defer sess.Close()
				setTestClientMutationActiveTurn(t, sess, "turn_1")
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
				sess := newQueuePersistTestSession(t, t.TempDir())
				defer sess.Close()
				setTestClientMutationActiveTurn(t, sess, "turn_1")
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
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	setTestClientMutationActiveTurn(t, sess, "turn_1")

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
		sess := newQueuePersistTestSession(t, t.TempDir())
		defer sess.Close()
		setTestClientMutationActiveTurn(t, sess, "turn_1")
		if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{ClientMutationID: "canonical-steer", Input: input}); err != nil {
			t.Fatalf("AcceptClientMutationSteer: %v", err)
		}
		assertInput(t, sess.clientMutations.Snapshot().PendingExecutions["canonical-steer"].Input)
	})
	t.Run("queue", func(t *testing.T) {
		sess := newQueuePersistTestSession(t, t.TempDir())
		defer sess.Close()
		setTestClientMutationActiveTurn(t, sess, "turn_1")
		if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: "canonical-queue", Input: input}); err != nil {
			t.Fatalf("AcceptClientMutationQueue: %v", err)
		}
		assertInput(t, sess.clientMutations.Snapshot().InputQueue[0].Input)
	})
}

func TestClientMutation_QueuePublicationRejectsOlderRevision(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	if err := sess.Enqueue(context.Background(), "durable"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	sess.queueEventsMu.Lock()
	sess.publishedQueueRevision = 2
	sess.mu.Lock()
	sess.inbox.ReflectClientInput([]queuedInput{{ID: "newer", Text: "newer projection"}})
	sess.mu.Unlock()
	sess.queueEventsMu.Unlock()

	sess.reflectDurableInputQueue()
	if got := sess.QueueTexts(); len(got) != 1 || got[0] != "newer projection" {
		t.Fatalf("older revision clobbered newer projection: %#v", got)
	}
}

// armTestInterruptFence puts the session in the state a Stop leaves behind
// between acceptance and cancellation. It is the queue's surviving rejection
// now that control mutations name no turn, and it is reachable: the user
// presses Stop and sends the next message before the cancel lands.
func armTestInterruptFence(t *testing.T, sess *Session, clientMutationID string) {
	t.Helper()
	if err := sess.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.InterruptFence = &mutationstore.InterruptFence{ClientMutationID: clientMutationID}
		return nil
	}); err != nil {
		t.Fatalf("arm interrupt fence: %v", err)
	}
}

// disarmTestInterruptFence clears the fence armed by armTestInterruptFence, so a
// replay assertion can tell a stored rejection from a live one: with the fence
// still armed the precondition would refuse the retry too, and the test would
// pass whether the record replayed or was re-evaluated.
func disarmTestInterruptFence(t *testing.T, sess *Session) {
	t.Helper()
	if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.InterruptFence = nil
		return nil
	}); err != nil {
		t.Fatalf("disarm interrupt fence: %v", err)
	}
}

// TestClientMutation_QueueRejectionIsRecordedDurably pins what a refused queue
// must do regardless of WHICH precondition refused it: record the rejection in
// the journal, leave the queue untouched, and replay the same rejection rather
// than applying on the second attempt.
func TestClientMutation_QueueRejectionIsRecordedDurably(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	armTestInterruptFence(t, sess, "interrupt-in-flight")
	params := appwire.TurnQueueParams{
		ClientMutationID: "mutation-stale",
		Input:            []appwire.InputItem{{Type: "text", Text: "must not queue"}},
	}

	_, firstErr := sess.AcceptClientMutationQueue(params)
	assertClientMutationConflict(t, firstErr)

	snapshot := sess.clientMutations.Snapshot()
	record, ok := snapshot.Journal[params.ClientMutationID]
	if !ok {
		t.Fatal("rejection was not recorded durably")
	}
	if record.OperationState != mutationstore.OperationRejected {
		t.Fatalf("operation state = %q, want rejected", record.OperationState)
	}
	if len(snapshot.InputQueue) != 0 || snapshot.QueueRevision != 0 {
		t.Fatalf("stale rejection changed queue: depth=%d revision=%d", len(snapshot.InputQueue), snapshot.QueueRevision)
	}

	// Clear the fence first: the retry must return the STORED rejection, and
	// with the precondition still live it would be refused again either way.
	disarmTestInterruptFence(t, sess)
	_, replayErr := sess.AcceptClientMutationQueue(params)
	assertClientMutationConflict(t, replayErr)
	if got := sess.clientMutations.Snapshot(); len(got.InputQueue) != 0 || got.QueueRevision != 0 {
		t.Fatalf("replayed rejection changed queue: depth=%d revision=%d", len(got.InputQueue), got.QueueRevision)
	}
}

// TestClientMutation_RejectionCarriesJournaledRejectionCause pins the
// round-14 positive stamp: a journaled rejection is the ONLY refusal a client
// may treat as certain for the wire, so the choke point that creates it -
// mutationstore.Reject, inside the same snapshot save that journals the
// record - stamps Cause journaledRejection into the rejection's data. Both
// the in-band response and a journal replay of the record carry the stamp,
// because both rebuild from record.Rejection.
func TestClientMutation_RejectionCarriesJournaledRejectionCause(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	armTestInterruptFence(t, sess, "interrupt-in-flight")
	params := appwire.TurnQueueParams{
		ClientMutationID: "mutation-stamped",
		Input:            []appwire.InputItem{{Type: "text", Text: "must not queue"}},
	}

	_, firstErr := sess.AcceptClientMutationQueue(params)
	assertClientMutationConflict(t, firstErr)
	var wireErr appwire.WireError
	if !errors.As(firstErr, &wireErr) {
		t.Fatalf("first error is not a wire error: %v", firstErr)
	}
	data, ok := appwire.ErrorDataOf(wireErr.Data)
	if !ok {
		t.Fatal("in-band rejection carries no readable error data")
	}
	if data.Cause != "journaledRejection" {
		t.Fatalf("in-band cause = %q, want journaledRejection", data.Cause)
	}

	snapshot := sess.clientMutations.Snapshot()
	record, ok := snapshot.Journal[params.ClientMutationID]
	if !ok {
		t.Fatal("rejection was not recorded durably")
	}
	if record.OperationState != mutationstore.OperationRejected {
		t.Fatalf("operation state = %q, want rejected", record.OperationState)
	}
	journalData, ok := appwire.ErrorDataOf(record.Rejection.Data)
	if !ok {
		t.Fatal("journaled rejection carries no readable error data")
	}
	if journalData.Cause != "journaledRejection" {
		t.Fatalf("journal cause = %q, want journaledRejection", journalData.Cause)
	}

	// The replay returns the STORED rejection - stamp included.
	disarmTestInterruptFence(t, sess)
	_, replayErr := sess.AcceptClientMutationQueue(params)
	assertClientMutationConflict(t, replayErr)
	var replayWire appwire.WireError
	if !errors.As(replayErr, &replayWire) {
		t.Fatalf("replay error is not a wire error: %v", replayErr)
	}
	replayData, ok := appwire.ErrorDataOf(replayWire.Data)
	if !ok {
		t.Fatal("replayed rejection carries no readable error data")
	}
	if replayData.Cause != "journaledRejection" {
		t.Fatalf("replay cause = %q, want journaledRejection", replayData.Cause)
	}
}

// TestClientMutation_PreUpgradeRejectionReplayCarriesTheStamp pins the
// round-15 migration corner: a rejection PERSISTED by pre-upgrade code
// carries Rejection.Data without the cause, executeAtomic's replay switch
// returns the recorded record without calling mutationstore.Reject, and the
// render path must not trust the persisted bytes - it KNOWS it renders a
// journal-held rejection, so the stamp is set at render, covering pre-upgrade
// and restored records by construction. RED pre-fix: the replay rendered
// verbatim with no cause, and the flipped dispatcher would classify the wire
// delivery-uncertain - an unchanged resend inheriting the rejected id would
// replay the same recorded rejection forever, wedged even after the original
// conflict cleared.
func TestClientMutation_PreUpgradeRejectionReplayCarriesTheStamp(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	armTestInterruptFence(t, sess, "interrupt-in-flight")
	params := appwire.TurnQueueParams{
		ClientMutationID: "mutation-preupgrade",
		Input:            []appwire.InputItem{{Type: "text", Text: "must not queue"}},
	}

	// Create the journaled rejection through the real pipeline, then strip
	// the persisted record's cause: the pre-upgrade on-disk shape.
	_, firstErr := sess.AcceptClientMutationQueue(params)
	assertClientMutationConflict(t, firstErr)
	if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		record, ok := snapshot.Journal[params.ClientMutationID]
		if !ok {
			return errors.New("rejection was not recorded durably")
		}
		data, ok := appwire.ErrorDataOf(record.Rejection.Data)
		if !ok {
			return errors.New("persisted rejection carries unreadable data")
		}
		data.Cause = ""
		record.Rejection.Data = data
		snapshot.Journal[params.ClientMutationID] = record
		return nil
	}); err != nil {
		t.Fatalf("stripping the persisted cause: %v", err)
	}

	// The replay must render the stamp regardless of the persisted bytes.
	disarmTestInterruptFence(t, sess)
	_, replayErr := sess.AcceptClientMutationQueue(params)
	assertClientMutationConflict(t, replayErr)
	var replayWire appwire.WireError
	if !errors.As(replayErr, &replayWire) {
		t.Fatalf("replay error is not a wire error: %v", replayErr)
	}
	replayData, ok := appwire.ErrorDataOf(replayWire.Data)
	if !ok {
		t.Fatal("replayed rejection carries no readable error data")
	}
	if replayData.Cause != appwire.JournaledRejectionCause {
		t.Fatalf("replay cause = %q, want journaledRejection (the render path must stamp pre-upgrade records)", replayData.Cause)
	}
}

// The stamp must not ride on absence: an error that already carries a cause
// (the producer set of refusal arms grows with main) is overwritten, or a
// stale cause would reclassify a journaled rejection on the client.
func TestClientMutation_RejectionCauseOverwritesInheritedCause(t *testing.T) {
	t.Parallel()
	record := &mutationstore.Record{ClientMutationID: "mutation-overwrite"}
	mutationstore.Reject(record, appwire.WireError{
		Code:    appwire.CodeConflict,
		Message: "refused",
		Data:    appwire.ErrorData{Cause: "someInheritedCause"},
	})
	data, ok := appwire.ErrorDataOf(record.Rejection.Data)
	if !ok {
		t.Fatal("rejection carries no readable error data")
	}
	if data.Cause != "journaledRejection" {
		t.Fatalf("cause = %q, want journaledRejection (the inherited cause must be overwritten)", data.Cause)
	}
}

func TestClientMutation_QueueRejectedImagePayloadIsCompactedAndReplayable(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	armTestInterruptFence(t, sess, "interrupt-in-flight")
	params := appwire.TurnQueueParams{
		ClientMutationID: "rejected-image",
		Input: []appwire.InputItem{{
			Type:      "image",
			MediaType: "image/png",
			Data:      []byte("large-rejected-image-payload"),
		}},
	}
	if _, err := sess.AcceptClientMutationQueue(params); err == nil {
		t.Fatal("refused image queue unexpectedly succeeded")
	}
	record := sess.clientMutations.Snapshot().Journal[params.ClientMutationID]
	if len(record.Payload) != 0 || record.PayloadHash == "" || record.Rejection == nil {
		t.Fatalf("rejected compacted record payload=%d hash=%q rejection=%#v", len(record.Payload), record.PayloadHash, record.Rejection)
	}
	disarmTestInterruptFence(t, sess)
	if _, err := sess.AcceptClientMutationQueue(params); err == nil {
		t.Fatal("identical rejected replay unexpectedly succeeded")
	}
	mismatch := params
	mismatch.Input[0].Data = []byte("different")
	if _, err := sess.AcceptClientMutationQueue(mismatch); !errors.Is(err, mutationstore.ErrMismatch) {
		t.Fatalf("rejected mismatch error = %v, want %v", err, mutationstore.ErrMismatch)
	}
}

func TestClientMutation_QueueReplayDoesNotDuplicateEffect(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	params := appwire.TurnQueueParams{
		ClientMutationID: "mutation-replay",
		Input:            []appwire.InputItem{{Type: "text", Text: "once"}},
	}

	first, err := sess.AcceptClientMutationQueue(params)
	if err != nil {
		t.Fatalf("first queue: %v", err)
	}
	replayed, err := sess.AcceptClientMutationQueue(params)
	if err != nil {
		t.Fatalf("replayed queue: %v", err)
	}
	if first.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("first disposition = %q, want applied", first.Receipt.Disposition)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("replay disposition = %q, want replayed", replayed.Receipt.Disposition)
	}
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 || snapshot.QueueRevision != 1 {
		t.Fatalf("replay duplicated effect: depth=%d revision=%d", len(snapshot.InputQueue), snapshot.QueueRevision)
	}
}

func TestClientMutation_BudgetSerializesConcurrentFinalSlot(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withConfig(SessionConfig{
		MaxTurns:         1,
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	setTestClientMutationActiveTurn(t, sess, "turn-1")

	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for _, id := range []string{"mutation-a", "mutation-b"} {
		wg.Go(func() {
			<-start
			_, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
				ClientMutationID: id,
				Input:            []appwire.InputItem{{Type: "text", Text: id}},
			})
			errs <- err
		})
	}
	close(start)
	wg.Wait()
	close(errs)

	var accepted, rejected int
	for err := range errs {
		if err == nil {
			accepted++
			continue
		}
		var wireErr appwire.WireError
		if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeConflict {
			t.Fatalf("queue error = %v, want stored conflict", err)
		}
		rejected++
	}
	if accepted != 1 || rejected != 1 {
		t.Fatalf("accepted=%d rejected=%d, want 1 and 1", accepted, rejected)
	}
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 || admission.ReservedTurns(&snapshot) != 1 {
		t.Fatalf("durable final-slot state: depth=%d reserved=%d", len(snapshot.InputQueue), admission.ReservedTurns(&snapshot))
	}
	for id, record := range snapshot.Journal {
		if record.OperationState != mutationstore.OperationRejected {
			continue
		}
		_, replayErr := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
			ClientMutationID: id,
			Input:            []appwire.InputItem{{Type: "text", Text: id}},
		})
		var firstShape appwire.WireError
		if !errors.As(replayErr, &firstShape) || firstShape.Code != appwire.CodeConflict {
			t.Fatalf("replayed budget rejection = %v, want stored conflict", replayErr)
		}
	}
}

func TestClientMutation_BudgetSerializesDirectTurnAgainstQueuedFinalSlot(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withConfig(SessionConfig{
		MaxTurns:         1,
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	start := make(chan struct{})
	results := make(chan error, 2)

	go func() {
		<-start
		results <- sess.claimDirectClientMutationTurn(0, true)
	}()
	go func() {
		<-start
		_, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
			ClientMutationID: "queue-final-slot",
			Input:            []appwire.InputItem{{Type: "text", Text: "queued"}},
		})
		results <- err
	}()
	close(start)

	var accepted, rejected int
	for range 2 {
		err := <-results
		if err == nil {
			accepted++
		} else {
			rejected++
		}
	}
	if accepted != 1 || rejected != 1 {
		t.Fatalf("accepted=%d rejected=%d, want exactly one final-slot winner", accepted, rejected)
	}
	snapshot := sess.clientMutations.Snapshot()
	if got := snapshot.AcceptedTurns + admission.ReservedTurns(&snapshot); got != 1 {
		t.Fatalf("durable turn allocation = %d, want 1", got)
	}
}

func TestClientMutation_CancelPublicPathReleasesDurableReservation(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	if err := sess.Enqueue(context.Background(), "cancel me"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	id := sess.QueueIDs()[0]

	removed, images, err := sess.CancelQueued(context.Background(), 0, id)
	if err != nil {
		t.Fatalf("CancelQueued: %v", err)
	}
	if removed != "cancel me" || images != 0 {
		t.Fatalf("removed=(%q,%d), want (cancel me,0)", removed, images)
	}
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 0 || snapshot.QueueRevision != 2 {
		t.Fatalf("durable cancel state: depth=%d revision=%d, want 0 and 2", len(snapshot.InputQueue), snapshot.QueueRevision)
	}
	if got := admission.ReservedTurns(&snapshot); got != 0 {
		t.Fatalf("reserved turns after cancel = %d, want 0", got)
	}
}

func TestClientMutation_DrainPublicPathReleasesDurableReservations(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	if err := sess.Enqueue(context.Background(), "alpha"); err != nil {
		t.Fatalf("Enqueue alpha: %v", err)
	}
	if err := sess.Enqueue(context.Background(), "bravo"); err != nil {
		t.Fatalf("Enqueue bravo: %v", err)
	}
	markProcessing(sess)

	if err := sess.DrainAsSteer(context.Background()); err != nil {
		t.Fatalf("DrainAsSteer: %v", err)
	}
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 0 || snapshot.QueueRevision != 3 {
		t.Fatalf("durable drain state: depth=%d revision=%d, want 0 and 3", len(snapshot.InputQueue), snapshot.QueueRevision)
	}
	if got := admission.ReservedTurns(&snapshot); got != 0 {
		t.Fatalf("reserved turns after drain = %d, want 0", got)
	}
	if len(snapshot.PendingExecutions) != 1 {
		t.Fatalf("durable steering executions = %d, want 1", len(snapshot.PendingExecutions))
	}
}

func TestClientMutation_PromotePublicPathReleasesDurableReservation(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	if err := sess.Enqueue(context.Background(), "promote me"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	id := sess.QueueIDs()[0]
	markProcessing(sess)

	if err := sess.PromoteQueuedAsSteer(context.Background(), 0, id); err != nil {
		t.Fatalf("PromoteQueuedAsSteer: %v", err)
	}
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 0 || snapshot.QueueRevision != 2 {
		t.Fatalf("durable promote state: depth=%d revision=%d, want 0 and 2", len(snapshot.InputQueue), snapshot.QueueRevision)
	}
	if got := admission.ReservedTurns(&snapshot); got != 0 {
		t.Fatalf("reserved turns after promote = %d, want 0", got)
	}
	if len(snapshot.PendingExecutions) != 1 {
		t.Fatalf("durable steering executions = %d, want 1", len(snapshot.PendingExecutions))
	}
}

func TestClientMutation_SteerPublicPathUsesDurableAuthority(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	markProcessing(sess)

	sess.SteerFromUser("durable steer")

	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.PendingExecutions) != 1 {
		t.Fatalf("durable steering executions = %d, want 1", len(snapshot.PendingExecutions))
	}
	for _, pending := range snapshot.PendingExecutions {
		if pending.Method != "turn/steer" || len(pending.Input) != 1 || pending.Input[0].Text != "durable steer" {
			t.Fatalf("pending steering = %#v", pending)
		}
	}
}

func TestClientMutation_DrainRejectsStaleQueueRevisionDurably(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	if err := sess.Enqueue(context.Background(), "queued"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	_, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
		ClientMutationID:      "drain-stale",
		ExpectedQueueRevision: 0,
	})
	assertClientMutationConflict(t, err)
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 || snapshot.QueueRevision != 1 {
		t.Fatalf("stale drain changed queue: depth=%d revision=%d", len(snapshot.InputQueue), snapshot.QueueRevision)
	}
	if snapshot.Journal["drain-stale"].OperationState != mutationstore.OperationRejected {
		t.Fatalf("stale drain state = %q, want rejected", snapshot.Journal["drain-stale"].OperationState)
	}
}

func TestClientMutation_DrainPreservesMessageBoundaries(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	if err := sess.Enqueue(context.Background(), "alpha"); err != nil {
		t.Fatalf("Enqueue alpha: %v", err)
	}
	if err := sess.Enqueue(context.Background(), "bravo"); err != nil {
		t.Fatalf("Enqueue bravo: %v", err)
	}
	revision := sess.clientMutations.Snapshot().QueueRevision

	_, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
		ClientMutationID:      "drain-boundaries",
		ExpectedQueueRevision: revision,
		Input:                 []appwire.InputItem{{Type: "text", Text: "charlie"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationDrainAsSteer: %v", err)
	}
	pending := sess.clientMutations.Snapshot().PendingExecutions["drain-boundaries"]
	queued := queuedInputFromClientMutation(mutationstore.QueueEntry{Input: pending.Input})
	if queued.Text != "alpha\n\nbravo\n\ncharlie" {
		t.Fatalf("drained text = %q, want blank-line message boundaries", queued.Text)
	}
}

// TestClientMutation_DrainEmitsConsumedClientMutationIDs (issue #1704) verifies
// the drain's own QueueChanged push names the client mutation ids it consumed,
// so a client can settle those optimistic records by positive evidence instead
// of inferring consumption from sequence order.
func TestClientMutation_DrainEmitsConsumedClientMutationIDs(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	if err := sess.Enqueue(context.Background(), "alpha"); err != nil {
		t.Fatalf("Enqueue alpha: %v", err)
	}
	if err := sess.Enqueue(context.Background(), "bravo"); err != nil {
		t.Fatalf("Enqueue bravo: %v", err)
	}
	snapshot := sess.clientMutations.Snapshot()
	wantConsumed := make([]string, len(snapshot.InputQueue))
	for i, entry := range snapshot.InputQueue {
		wantConsumed[i] = entry.ClientMutationID
	}

	evs, stop := captureEvents(sess)
	_, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
		ClientMutationID:      "drain-consumed",
		ExpectedQueueRevision: snapshot.QueueRevision,
	})
	stop()
	if err != nil {
		t.Fatalf("AcceptClientMutationDrainAsSteer: %v", err)
	}

	var latest *events.QueueChangedData
	for _, ev := range *evs {
		if ev.Kind != events.EventQueueChanged {
			continue
		}
		data := ev.Data.(events.QueueChangedData)
		latest = &data
	}
	if latest == nil {
		t.Fatal("no QueueChanged event observed for the drain")
	}
	if !slices.Equal(latest.ConsumedClientMutationIDs, wantConsumed) {
		t.Fatalf("ConsumedClientMutationIDs = %v, want %v", latest.ConsumedClientMutationIDs, wantConsumed)
	}
}

// TestClientMutation_DrainReplayCarriesConsumedClientMutationIDs (issue #1704)
// verifies the consumed ids ride the durable mutation result: a replayed
// drain (no fresh push, since reflectDurableInputQueue never runs on replay)
// still reports them, so a client whose first receipt was lost can settle
// those optimistic records from the retry's own response.
func TestClientMutation_DrainReplayCarriesConsumedClientMutationIDs(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	if err := sess.Enqueue(context.Background(), "alpha"); err != nil {
		t.Fatalf("Enqueue alpha: %v", err)
	}
	if err := sess.Enqueue(context.Background(), "bravo"); err != nil {
		t.Fatalf("Enqueue bravo: %v", err)
	}
	snapshot := sess.clientMutations.Snapshot()
	wantConsumed := make([]string, len(snapshot.InputQueue))
	for i, entry := range snapshot.InputQueue {
		wantConsumed[i] = entry.ClientMutationID
	}
	params := appwire.TurnDrainAsSteerParams{
		ClientMutationID:      "drain-replay-consumed",
		ExpectedQueueRevision: snapshot.QueueRevision,
	}

	first, err := sess.AcceptClientMutationDrainAsSteer(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationDrainAsSteer: %v", err)
	}
	if !slices.Equal(first.Receipt.ConsumedClientMutationIDs, wantConsumed) {
		t.Fatalf("first receipt ConsumedClientMutationIDs = %v, want %v", first.Receipt.ConsumedClientMutationIDs, wantConsumed)
	}

	replayed, err := sess.AcceptClientMutationDrainAsSteer(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationDrainAsSteer (replay): %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("replay disposition = %q, want replayed", replayed.Receipt.Disposition)
	}
	if !slices.Equal(replayed.Receipt.ConsumedClientMutationIDs, wantConsumed) {
		t.Fatalf("replayed receipt ConsumedClientMutationIDs = %v, want %v", replayed.Receipt.ConsumedClientMutationIDs, wantConsumed)
	}
}

func TestClientMutation_CancelEmitsConsumedClientMutationID(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	if err := sess.Enqueue(context.Background(), "alpha"); err != nil {
		t.Fatalf("Enqueue alpha: %v", err)
	}
	entry := sess.clientMutations.Snapshot().InputQueue[0]
	params := appwire.TurnCancelQueuedParams{
		ClientMutationID: "cancel-consumed",
		Index:            0,
		ExpectedEntryID:  entry.ID,
	}

	evs, stop := captureEvents(sess)
	first, err := sess.AcceptClientMutationCancelQueued(params)
	stop()
	if err != nil {
		t.Fatalf("AcceptClientMutationCancelQueued: %v", err)
	}
	if want := []string{entry.ClientMutationID}; !slices.Equal(first.Receipt.ConsumedClientMutationIDs, want) {
		t.Fatalf("receipt ConsumedClientMutationIDs = %v, want %v", first.Receipt.ConsumedClientMutationIDs, want)
	}
	var latest *events.QueueChangedData
	for _, ev := range *evs {
		if ev.Kind != events.EventQueueChanged {
			continue
		}
		data := ev.Data.(events.QueueChangedData)
		latest = &data
	}
	if latest == nil {
		t.Fatal("no QueueChanged event observed for the cancellation")
	}
	if want := []string{entry.ClientMutationID}; !slices.Equal(latest.ConsumedClientMutationIDs, want) {
		t.Fatalf("push ConsumedClientMutationIDs = %v, want %v", latest.ConsumedClientMutationIDs, want)
	}

	replayed, err := sess.AcceptClientMutationCancelQueued(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationCancelQueued (replay): %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("replay disposition = %q, want replayed", replayed.Receipt.Disposition)
	}
	if want := []string{entry.ClientMutationID}; !slices.Equal(replayed.Receipt.ConsumedClientMutationIDs, want) {
		t.Fatalf("replayed ConsumedClientMutationIDs = %v, want %v", replayed.Receipt.ConsumedClientMutationIDs, want)
	}
}

func TestClientMutation_PromoteEmitsConsumedClientMutationID(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	if err := sess.Enqueue(context.Background(), "alpha"); err != nil {
		t.Fatalf("Enqueue alpha: %v", err)
	}
	entry := sess.clientMutations.Snapshot().InputQueue[0]
	params := appwire.TurnPromoteQueuedAsSteerParams{
		ClientMutationID: "promote-consumed",
		Index:            0,
		ExpectedEntryID:  entry.ID,
	}

	evs, stop := captureEvents(sess)
	first, err := sess.AcceptClientMutationPromoteQueuedAsSteer(params)
	stop()
	if err != nil {
		t.Fatalf("AcceptClientMutationPromoteQueuedAsSteer: %v", err)
	}
	if want := []string{entry.ClientMutationID}; !slices.Equal(first.Receipt.ConsumedClientMutationIDs, want) {
		t.Fatalf("receipt ConsumedClientMutationIDs = %v, want %v", first.Receipt.ConsumedClientMutationIDs, want)
	}
	var latest *events.QueueChangedData
	for _, ev := range *evs {
		if ev.Kind != events.EventQueueChanged {
			continue
		}
		data := ev.Data.(events.QueueChangedData)
		latest = &data
	}
	if latest == nil {
		t.Fatal("no QueueChanged event observed for the promotion")
	}
	if want := []string{entry.ClientMutationID}; !slices.Equal(latest.ConsumedClientMutationIDs, want) {
		t.Fatalf("push ConsumedClientMutationIDs = %v, want %v", latest.ConsumedClientMutationIDs, want)
	}
}

func TestClientMutation_PromoteRejectsShiftedEntryDurably(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	if err := sess.Enqueue(context.Background(), "alpha"); err != nil {
		t.Fatalf("Enqueue alpha: %v", err)
	}
	if err := sess.Enqueue(context.Background(), "bravo"); err != nil {
		t.Fatalf("Enqueue bravo: %v", err)
	}
	staleID := sess.QueueIDs()[0]
	if _, _, err := sess.CancelQueued(context.Background(), 0, staleID); err != nil {
		t.Fatalf("CancelQueued: %v", err)
	}

	promoted, err := sess.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{
		Index:            0,
		ClientMutationID: "promote-stale",
		ExpectedEntryID:  staleID,
	})
	if err != nil || promoted.Receipt.TurnID != "" {
		t.Fatalf("promote of a message that is gone = %+v %v, want nothing to do", promoted.Receipt, err)
	}
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.SteeringOrder) != 0 {
		t.Fatalf("steering = %v, want none", snapshot.SteeringOrder)
	}
	if len(snapshot.InputQueue) != 1 || queuedInputFromClientMutation(snapshot.InputQueue[0]).Text != "bravo" {
		t.Fatalf("shifted promote changed queue: %#v", snapshot.InputQueue)
	}
}

func TestClientMutation_PromoteSteeringUsesQueuedAuthor(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	queuedBy := schema.SessionActor{Kind: "human"}
	promotedBy := schema.SessionActor{Kind: "manager", ManagerRef: "local:manager"}
	queued, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "queue-authored",
		Input:            []appwire.InputItem{{Type: "text", Text: "authored input"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationQueueAs: %v", err)
	}
	if _, err := sess.AcceptClientMutationPromoteQueuedAsSteerAs(appwire.TurnPromoteQueuedAsSteerParams{
		Index:            0,
		ClientMutationID: "promote-authored",
		ExpectedEntryID:  queued.Receipt.QueueEntryIDs[0],
	}, promotedBy); err != nil {
		t.Fatalf("AcceptClientMutationPromoteQueuedAsSteerAs: %v", err)
	}
	pending := sess.clientMutations.Snapshot().PendingExecutions["promote-authored"]
	want := admission.WireActor(queuedBy)
	if pending.Actor != want {
		t.Fatalf("pending steering actor = %#v, want queued author %#v", pending.Actor, want)
	}
}

func TestClientMutation_QueueReplayReportsRemovedAfterTransform(t *testing.T) {
	for _, transform := range []string{"cancel", "promote", "drain"} {
		t.Run(transform, func(t *testing.T) {
			sess := newTestSession(t)
			setTestClientMutationActiveTurn(t, sess, "turn-1")
			queueParams := appwire.TurnQueueParams{
				ClientMutationID: "queue-source-" + transform,
				Input:            []appwire.InputItem{{Type: "text", Text: "source payload"}},
			}
			queued, err := sess.AcceptClientMutationQueue(queueParams)
			if err != nil {
				t.Fatalf("AcceptClientMutationQueue: %v", err)
			}
			entryID := queued.Receipt.QueueEntryIDs[0]

			switch transform {
			case "cancel":
				_, err = sess.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{
					Index:            0,
					ClientMutationID: "cancel-transform",
					ExpectedEntryID:  entryID,
				})
			case "promote":
				_, err = sess.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{
					Index:            0,
					ClientMutationID: "promote-transform",
					ExpectedEntryID:  entryID,
				})
			case "drain":
				_, err = sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
					ClientMutationID:      "drain-transform",
					ExpectedQueueRevision: 1,
				})
			}
			if err != nil {
				t.Fatalf("%s transform: %v", transform, err)
			}

			replayed, err := sess.AcceptClientMutationQueue(queueParams)
			if err != nil {
				t.Fatalf("replay source queue: %v", err)
			}
			if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
				replayed.Receipt.ProjectionState != appwire.MutationProjectionRemoved {
				t.Fatalf("source replay receipt = %#v, want replayed/removed", replayed.Receipt)
			}
			snapshot := sess.clientMutations.Snapshot()
			if len(snapshot.InputQueue) != 0 || snapshot.QueueRevision != 2 {
				t.Fatalf("source replay changed queue: depth=%d revision=%d", len(snapshot.InputQueue), snapshot.QueueRevision)
			}
			if transform != "cancel" {
				pending, ok := snapshot.PendingExecutions[transform+"-transform"]
				if !ok || len(pending.Input) == 0 || pending.Input[0].Text != "source payload" {
					t.Fatalf("resulting steering does not own source input: %#v, ok=%v", pending, ok)
				}
			}
		})
	}
}

func TestClientMutation_PromoteSerializerSpansValidationAndEffect(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	if err := sess.Enqueue(context.Background(), "alpha"); err != nil {
		t.Fatalf("Enqueue alpha: %v", err)
	}
	if err := sess.Enqueue(context.Background(), "bravo"); err != nil {
		t.Fatalf("Enqueue bravo: %v", err)
	}
	firstID := sess.QueueIDs()[0]

	checkedSerializer := false
	sess.clientMutations.Faults.BeforeEffectSnapshotRename = func() error {
		checkedSerializer = true
		if sess.clientMutations.SerializerFreeForTest() {
			return errors.New("mutation serializer was released before effect commit")
		}
		return nil
	}

	if _, err := sess.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{
		Index:            0,
		ClientMutationID: "promote-first",
		ExpectedEntryID:  firstID,
	}); err != nil {
		t.Fatalf("first promote: %v", err)
	}
	if !checkedSerializer {
		t.Fatal("effect-commit serializer seam was not reached")
	}
	if _, err := sess.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{
		Index:            0,
		ClientMutationID: "promote-second",
		ExpectedEntryID:  firstID,
	}); err != nil {
		t.Fatalf("second promote: %v", err)
	}
	snapshot := sess.clientMutations.Snapshot()
	if !slices.Equal(snapshot.SteeringOrder, []string{"promote-first"}) {
		t.Fatalf("steering = %v, want the message steered once", snapshot.SteeringOrder)
	}
	if len(snapshot.InputQueue) != 1 || queuedInputFromClientMutation(snapshot.InputQueue[0]).Text != "bravo" {
		t.Fatalf("serialized promotes changed shifted entry: %#v", snapshot.InputQueue)
	}
}

func TestClientMutation_QueueCrashBoundariesDoNotDuplicateEffect(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		setFault   func(*mutationstore.Faults, func() error)
		firstDepth int
	}{
		{
			name: "after reservation",
			setFault: func(faults *mutationstore.Faults, fail func() error) {
				faults.AfterReservation = fail
			},
		},
		{
			name: "before effect rename",
			setFault: func(faults *mutationstore.Faults, fail func() error) {
				faults.BeforeEffectSnapshotRename = fail
			},
		},
		{
			name:       "after effect rename",
			firstDepth: 1,
			setFault: func(faults *mutationstore.Faults, fail func() error) {
				faults.AfterEffectSnapshotRename = fail
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sess := newQueuePersistTestSession(t, t.TempDir())
			defer sess.Close()
			setTestClientMutationActiveTurn(t, sess, "turn-1")
			var once sync.Once
			tt.setFault(&sess.clientMutations.Faults, func() error {
				var err error
				once.Do(func() { err = fmt.Errorf("injected %s crash", tt.name) })
				return err
			})
			params := appwire.TurnQueueParams{
				ClientMutationID: "queue-crash",
				Input:            []appwire.InputItem{{Type: "text", Text: "once"}},
			}

			if _, err := sess.AcceptClientMutationQueue(params); err == nil {
				t.Fatal("first queue unexpectedly succeeded")
			}
			if depth := len(sess.clientMutations.Snapshot().InputQueue); depth != tt.firstDepth {
				t.Fatalf("depth after injected crash = %d, want %d", depth, tt.firstDepth)
			}
			if _, err := sess.AcceptClientMutationQueue(params); err != nil {
				t.Fatalf("retry queue: %v", err)
			}
			snapshot := sess.clientMutations.Snapshot()
			if len(snapshot.InputQueue) != 1 || snapshot.QueueRevision != 1 {
				t.Fatalf("retry duplicated effect: depth=%d revision=%d", len(snapshot.InputQueue), snapshot.QueueRevision)
			}
		})
	}
}

func TestClientMutation_QueueRecoveryRunsAfterReservationSeamOnTakeover(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	setTestClientMutationActiveTurn(t, sess, "turn-1")
	calls := 0
	sess.clientMutations.Faults.AfterReservation = func() error {
		calls++
		if calls <= 2 {
			return fmt.Errorf("injected reservation crash %d", calls)
		}
		return nil
	}
	params := appwire.TurnQueueParams{
		ClientMutationID: "queue-takeover-seam",
		Input:            []appwire.InputItem{{Type: "text", Text: "once"}},
	}

	for attempt := 1; attempt <= 2; attempt++ {
		if _, err := sess.AcceptClientMutationQueue(params); err == nil {
			t.Fatalf("attempt %d unexpectedly succeeded", attempt)
		}
	}
	if _, err := sess.AcceptClientMutationQueue(params); err != nil {
		t.Fatalf("third attempt: %v", err)
	}
	if calls != 3 {
		t.Fatalf("AfterReservation calls = %d, want first attempt plus both takeovers", calls)
	}
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 || snapshot.QueueRevision != 1 {
		t.Fatalf("takeover duplicated effect: depth=%d revision=%d", len(snapshot.InputQueue), snapshot.QueueRevision)
	}
}

func TestClientMutation_TransformTakeoverTargetsReservedEntryIDs(t *testing.T) {
	t.Parallel()
	for _, transform := range []string{"drain", "promote", "cancel"} {
		t.Run(transform, func(t *testing.T) {
			sess := newQueuePersistTestSession(t, t.TempDir())
			defer sess.Close()
			setTestClientMutationActiveTurn(t, sess, "turn-1")
			alpha := appwire.TurnQueueParams{
				ClientMutationID: "alpha-" + transform,
				Input:            []appwire.InputItem{{Type: "text", Text: "alpha"}},
			}
			bravo := appwire.TurnQueueParams{
				ClientMutationID: "bravo-" + transform,
				Input:            []appwire.InputItem{{Type: "text", Text: "bravo"}},
			}
			alphaResponse, err := sess.AcceptClientMutationQueue(alpha)
			if err != nil {
				t.Fatalf("queue alpha: %v", err)
			}
			bravoResponse, err := sess.AcceptClientMutationQueue(bravo)
			if err != nil {
				t.Fatalf("queue bravo: %v", err)
			}

			failed := false
			sess.clientMutations.Faults.AfterReservation = func() error {
				if !failed {
					failed = true
					return errors.New("crash after transform reservation")
				}
				return nil
			}
			var retry func() error
			switch transform {
			case "drain":
				params := appwire.TurnDrainAsSteerParams{
					ClientMutationID:      "drain-reserved",
					ExpectedQueueRevision: 2,
				}
				retry = func() error {
					_, err := sess.AcceptClientMutationDrainAsSteer(params)
					return err
				}
			case "promote":
				params := appwire.TurnPromoteQueuedAsSteerParams{
					Index:            1,
					ClientMutationID: "promote-reserved",
					ExpectedEntryID:  bravoResponse.Receipt.QueueEntryIDs[0],
				}
				retry = func() error {
					_, err := sess.AcceptClientMutationPromoteQueuedAsSteer(params)
					return err
				}
			case "cancel":
				params := appwire.TurnCancelQueuedParams{
					Index:            1,
					ClientMutationID: "cancel-reserved",
					ExpectedEntryID:  bravoResponse.Receipt.QueueEntryIDs[0],
				}
				retry = func() error {
					_, err := sess.AcceptClientMutationCancelQueued(params)
					return err
				}
			}
			if err := retry(); err == nil {
				t.Fatal("first transform unexpectedly succeeded")
			}

			if transform == "drain" {
				if _, err := sess.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{
					Index:            0,
					ClientMutationID: "overlap-cancel-drain",
					ExpectedEntryID:  alphaResponse.Receipt.QueueEntryIDs[0],
				}); err == nil {
					t.Fatal("overlapping cancel took drain-reserved entry")
				}
				if popped := sess.popQueueHead(); popped.ClientMutationID != "" {
					t.Fatalf("pop claimed drain-reserved head: %#v", popped)
				}
				if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
					ClientMutationID: "charlie-drain",
					Input:            []appwire.InputItem{{Type: "text", Text: "charlie"}},
				}); err != nil {
					t.Fatalf("intervening queue: %v", err)
				}
			} else {
				if _, err := sess.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{
					Index:            1,
					ClientMutationID: "overlap-cancel-" + transform,
					ExpectedEntryID:  bravoResponse.Receipt.QueueEntryIDs[0],
				}); err == nil {
					t.Fatal("overlapping cancel took reserved target")
				}
				if _, err := sess.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{
					Index:            0,
					ClientMutationID: "intervening-cancel-" + transform,
					ExpectedEntryID:  alphaResponse.Receipt.QueueEntryIDs[0],
				}); err != nil {
					t.Fatalf("intervening cancel: %v", err)
				}
				if popped := sess.popQueueHead(); popped.ClientMutationID != "" {
					t.Fatalf("pop claimed reserved shifted head: %#v", popped)
				}
				if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
					ClientMutationID: "charlie-" + transform,
					Input:            []appwire.InputItem{{Type: "text", Text: "charlie"}},
				}); err != nil {
					t.Fatalf("intervening queue: %v", err)
				}
			}
			if err := retry(); err != nil {
				t.Fatalf("transform takeover: %v", err)
			}

			snapshot := sess.clientMutations.Snapshot()
			if len(snapshot.InputQueue) != 1 || queuedInputFromClientMutation(snapshot.InputQueue[0]).Text != "charlie" {
				t.Fatalf("takeover targeted shifted/new entry: %#v", snapshot.InputQueue)
			}
			if transform != "cancel" {
				pending := snapshot.PendingExecutions[transform+"-reserved"]
				steered := queuedInputFromClientMutation(mutationstore.QueueEntry{Input: pending.Input})
				want := "bravo"
				if transform == "drain" {
					want = "alpha\n\nbravo"
				}
				if steered.Text != want {
					t.Fatalf("takeover steering text = %q, want %q", steered.Text, want)
				}
			}
		})
	}
}

func TestClientMutation_QueueClaimAndTranscriptIncorporationRetainsRunnableIdentity(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params := appwire.TurnQueueParams{
		ClientMutationID: "queue-claim",
		Input:            []appwire.InputItem{{Type: "text", Text: "run me"}},
	}
	response, err := sess.AcceptClientMutationQueue(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}

	queued := sess.popQueueHead()
	if queued.ClientMutationID != params.ClientMutationID || queued.StableTurnID == "" {
		t.Fatalf("claimed identity = (%q,%q)", queued.ClientMutationID, queued.StableTurnID)
	}
	claimed := sess.clientMutations.Snapshot()
	if claimed.QueueRevision != 2 || claimed.PendingExecutions[params.ClientMutationID].ExecutionState != "claimed" {
		t.Fatalf("claimed snapshot: revision=%d pending=%#v", claimed.QueueRevision, claimed.PendingExecutions[params.ClientMutationID])
	}
	if response.Receipt.QueueEntryIDs[0] != queued.ID {
		t.Fatalf("claimed queue ID = %q, receipt = %#v", queued.ID, response.Receipt.QueueEntryIDs)
	}

	ctx := withQueuedClientMutation(context.Background(), queued)
	if err := sess.acceptUserInput(ctx, queued.Text, queued.Images, nil, false); err != nil {
		t.Fatalf("acceptUserInput: %v", err)
	}
	incorporated := sess.clientMutations.Snapshot()
	pending, ok := incorporated.PendingExecutions[params.ClientMutationID]
	if !ok || pending.ExecutionState != "incorporated" || pending.TurnID != queued.StableTurnID {
		t.Fatalf("incorporated pending execution = %#v, ok=%v", pending, ok)
	}
	record := incorporated.Journal[params.ClientMutationID]
	if record.OperationState != mutationstore.OperationApplied || record.ExecutionState != "incorporated" {
		t.Fatalf("incorporated record = (%q,%q), want applied/incorporated", record.OperationState, record.ExecutionState)
	}
	last := sess.history[len(sess.history)-1]
	if last.ClientMutationID != params.ClientMutationID || last.StableTurnID != queued.StableTurnID {
		t.Fatalf("transcript identity = (%q,%q)", last.ClientMutationID, last.StableTurnID)
	}
	assertUserInputEventIdentity(t, sess, params.ClientMutationID, queued.StableTurnID)
}

func TestClientMutation_QueuePushAndReadNameEachSender(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	if err := sess.Enqueue(context.Background(), "human input"); err != nil {
		t.Fatal(err)
	}
	manager := schema.SessionActor{Kind: "manager", ManagerRef: "local:manager"}
	evs, stop := captureEvents(sess)
	_, err := sess.AcceptClientMutationQueueAs(appwire.TurnQueueParams{
		ClientMutationID: "manager-input",
		Input:            []appwire.InputItem{{Type: "text", Text: "manager input"}},
	}, manager)
	stop()
	if err != nil {
		t.Fatal(err)
	}
	want := []appwire.SessionActor{{Kind: "human"}, admission.WireActor(manager)}
	projector := appprojector.NewAppEventProjector(sess.ID(), "local:"+sess.ID())
	var pushed appwire.QueueState
	for _, ev := range *evs {
		if ev.Kind == events.EventQueueChanged {
			pushed = projector.Project(ev)[0].Params.(appwire.ThreadQueueChangedParams).Queue
		}
	}
	queue, _ := sess.ClientMutationProjection()
	if !slices.Equal(pushed.Actors, want) || !slices.Equal(queue.Actors, want) {
		t.Fatalf("queue actors: push=%v read=%v, want %v", pushed.Actors, queue.Actors, want)
	}
}

// TestClientMutation_QueueReplayStaysPendingWhileClaimed pins the contract for
// the window between claim and transcript incorporation: popQueueHead makes
// the input durable and claimed, but no transcript item exists for it yet, so
// nothing a client can read may describe it as visible. A retry of the same
// client mutation ID inside that window must still see `pending` -- only
// markClaimedUserTranscriptIncorporated (which runs after the durable
// transcript append) may advance it to `reflected`. Reporting `reflected` here
// would tell the browser its optimistic copy is safe to drop
// (mutationOutboxIndexedDB.ts:172 retains only on "pending") while nothing had
// replaced it.
func TestClientMutation_QueueReplayStaysPendingWhileClaimed(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params := appwire.TurnQueueParams{
		ClientMutationID: "queue-claimed-reflection",
		Input:            []appwire.InputItem{{Type: "text", Text: "run me"}},
	}
	author := schema.SessionActor{Kind: "manager", ManagerRef: "local:manager"}
	if _, err := sess.AcceptClientMutationQueueAs(params, author); err != nil {
		t.Fatalf("AcceptClientMutationQueueAs: %v", err)
	}
	claimed := sess.popQueueHead()
	if claimed.ClientMutationID != params.ClientMutationID {
		t.Fatalf("claimed mutation ID = %q, want %q", claimed.ClientMutationID, params.ClientMutationID)
	}
	_, pending := sess.ClientMutationProjection()
	if len(pending) != 1 || pending[0].Actor != admission.WireActor(author) {
		t.Fatalf("claimed pending input = %+v, want author %+v", pending, author)
	}

	replayed, err := sess.AcceptClientMutationQueue(params)
	if err != nil {
		t.Fatalf("replay claimed queue mutation: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Receipt.ProjectionState != appwire.MutationProjectionPending {
		t.Fatalf("claimed replay receipt = %#v, want replayed/pending", replayed.Receipt)
	}
	snapshot := sess.clientMutations.Snapshot()
	if got := snapshot.PendingExecutions[params.ClientMutationID].ProjectionState; got != appwire.MutationProjectionPending {
		t.Fatalf("claimed pending projection = %q, want pending", got)
	}
}

func TestClientMutation_CompletedQueueReplayStaysReflectedByTranscript(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params := appwire.TurnQueueParams{
		ClientMutationID: "queue-terminal-reflection",
		Input:            []appwire.InputItem{{Type: "text", Text: "complete me"}},
	}
	if _, err := sess.AcceptClientMutationQueue(params); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	queued := sess.popQueueHead()
	if err := sess.acceptUserInput(withQueuedClientMutation(context.Background(), queued), queued.Text, nil, nil, false); err != nil {
		t.Fatalf("acceptUserInput: %v", err)
	}
	if err := sess.completeClientMutationTurn(params.ClientMutationID); err != nil {
		t.Fatalf("completeClientMutationTurn: %v", err)
	}

	snapshot := sess.clientMutations.Snapshot()
	record := snapshot.Journal[params.ClientMutationID]
	if record.OperationState != mutationstore.OperationTerminal ||
		record.ExecutionState != "terminal" ||
		record.ProjectionState != appwire.MutationProjectionReflected ||
		len(record.Payload) != 0 {
		t.Fatalf("completed queue record = %#v, want compact terminal reflected tombstone", record)
	}
	if _, ok := snapshot.PendingExecutions[params.ClientMutationID]; ok {
		t.Fatal("completed queue mutation remained pending")
	}
	replayed, err := sess.AcceptClientMutationQueue(params)
	if err != nil {
		t.Fatalf("replay completed queue mutation: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Receipt.ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("completed queue replay = %#v, want replayed/reflected", replayed.Receipt)
	}
}

func TestClientMutation_QueueAppendFailureReturnsSameIdentityRunnable(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params := appwire.TurnQueueParams{
		ClientMutationID: "queue-append-failure",
		Input:            []appwire.InputItem{{Type: "text", Text: "retry me"}},
	}
	if _, err := sess.AcceptClientMutationQueue(params); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	queued := sess.popQueueHead()
	sess.clientMutationTranscriptAppend = func(schema.Turn) error {
		return errors.New("injected transcript append failure")
	}

	ctx := withQueuedClientMutation(context.Background(), queued)
	if err := sess.acceptUserInput(ctx, queued.Text, queued.Images, nil, false); err == nil {
		t.Fatal("acceptUserInput unexpectedly succeeded")
	}
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 || snapshot.InputQueue[0].ClientMutationID != queued.ClientMutationID ||
		snapshot.InputQueue[0].ID != queued.ID {
		t.Fatalf("runnable queue identity = %#v, want original", snapshot.InputQueue)
	}
	if snapshot.Journal[queued.ClientMutationID].StableTurnID != queued.StableTurnID {
		t.Fatalf("stable turn changed after append failure: %q -> %q", queued.StableTurnID, snapshot.Journal[queued.ClientMutationID].StableTurnID)
	}
	if snapshot.QueueRevision != 3 {
		t.Fatalf("queue revision = %d, want enqueue+claim+return = 3", snapshot.QueueRevision)
	}
	// pushQueueHead moves this mutation BACKWARD to queued state -- no
	// transcript item describes it, so a retry inside this window must still
	// see pending, the same contract as a fresh claim.
	if got := snapshot.Journal[queued.ClientMutationID].ProjectionState; got != appwire.MutationProjectionPending {
		t.Fatalf("returned-to-queue projection state = %q, want pending", got)
	}
}

// TestClientMutation_SteerStaysAcceptedUntilDurableAppend: popping a steer
// writes nothing durable; the store keeps it accepted (and the projection
// shows it pending) until its transcript append lands, and in between it is
// out of the in-memory queue.
func TestClientMutation_SteerStaysAcceptedUntilDurableAppend(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params := appwire.TurnSteerParams{
		ClientMutationID: "steer-claim",
		Input:            []appwire.InputItem{{Type: "text", Text: "look here"}},
	}
	response, err := sess.AcceptClientMutationSteer(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	if pending, ok := projectedClientMutation(sess, params.ClientMutationID); !ok || pending.ExecutionState != "accepted" {
		t.Fatalf("accepted steering projection = %#v, ok=%v", pending, ok)
	}
	msg, ok := sess.popSteeringHead()
	if !ok {
		t.Fatal("popSteeringHead returned empty")
	}
	popped := sess.clientMutations.Snapshot()
	if popped.PendingExecutions[params.ClientMutationID].ExecutionState != "accepted" {
		t.Fatalf("a popped steer is not accepted in the store: %#v", popped.PendingExecutions[params.ClientMutationID])
	}
	if pending, ok := projectedClientMutation(sess, params.ClientMutationID); !ok || pending.ExecutionState != "accepted" {
		t.Fatalf("popped steering projection = %#v, ok=%v", pending, ok)
	}
	if sess.hasPendingUserSteering() {
		t.Fatal("a popped steer is still in the in-memory queue")
	}
	if msg.StableTurnID != response.Receipt.TurnID {
		t.Fatalf("steering stable turn = %q, receipt = %q", msg.StableTurnID, response.Receipt.TurnID)
	}

	sess.consumeSteeringMessage(msg)
	incorporated := sess.clientMutations.Snapshot()
	if _, ok := incorporated.PendingExecutions[params.ClientMutationID]; ok {
		t.Fatal("incorporated steering remained pending")
	}
	record := incorporated.Journal[params.ClientMutationID]
	if record.OperationState != mutationstore.OperationTerminal || record.ExecutionState != "incorporated" {
		t.Fatalf("steering terminal record = (%q,%q)", record.OperationState, record.ExecutionState)
	}
	last := sess.history[len(sess.history)-1]
	if last.ClientMutationID != params.ClientMutationID || last.StableTurnID != response.Receipt.TurnID {
		t.Fatalf("steering transcript identity = (%q,%q)", last.ClientMutationID, last.StableTurnID)
	}
}

func projectedClientMutation(sess *Session, clientMutationID string) (appwire.PendingMutation, bool) {
	_, pending := sess.ClientMutationProjection()
	for _, mutation := range pending {
		if mutation.ClientMutationID == clientMutationID {
			return mutation, true
		}
	}
	return appwire.PendingMutation{}, false
}

func TestClientMutation_SteerAppendFailureReturnsSameIdentityRunnable(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params := appwire.TurnSteerParams{
		ClientMutationID: "steer-append-failure",
		Input:            []appwire.InputItem{{Type: "text", Text: "retry steer"}},
	}
	response, err := sess.AcceptClientMutationSteer(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	msg, ok := sess.popSteeringHead()
	if !ok {
		t.Fatal("popSteeringHead returned empty")
	}
	sess.reflectDurableClientSteering()
	if got := sess.SteeringQueueSnapshot(); len(got) != 0 {
		t.Fatalf("claimed steering was reprojected before append outcome: %#v", got)
	}
	sess.clientMutationTranscriptAppend = func(schema.Turn) error {
		return errors.New("injected transcript append failure")
	}
	sess.consumeSteeringMessage(msg)

	snapshot := sess.clientMutations.Snapshot()
	pending, ok := snapshot.PendingExecutions[params.ClientMutationID]
	if !ok || pending.ExecutionState != "accepted" || pending.TurnID != response.Receipt.TurnID {
		t.Fatalf("runnable steering = %#v, ok=%v", pending, ok)
	}
	steering := sess.SteeringQueueSnapshot()
	if len(steering) != 1 || steering[0].Text != "retry steer" {
		t.Fatalf("runtime steering after append failure = %#v", steering)
	}
}

func TestClientMutation_SteeringClaimRestoreDoesNotConsumeTurnBudget(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params := appwire.TurnSteerParams{
		ClientMutationID: "steer-claimed-budget-restore",
		Input:            []appwire.InputItem{{Type: "text", Text: "restore steering"}},
	}
	if _, err := sess.AcceptClientMutationSteer(params); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	if _, ok := sess.popSteeringHead(); !ok {
		t.Fatal("popSteeringHead returned empty")
	}
	if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.AcceptedTurns = 3
		return nil
	}); err != nil {
		t.Fatalf("seed accepted turns: %v", err)
	}

	sess.restoreDurableClientMutationQueues()
	snapshot := sess.clientMutations.Snapshot()
	pending := snapshot.PendingExecutions[params.ClientMutationID]
	if pending.ExecutionState != "accepted" {
		t.Fatalf("restored steering = %#v", pending)
	}
	if snapshot.AcceptedTurns != 3 {
		t.Fatalf("accepted turns after steering restore = %d, want 3", snapshot.AcceptedTurns)
	}
	if _, reserved := snapshot.BudgetReservations[params.ClientMutationID]; reserved {
		t.Fatal("restored steering acquired a user-turn budget reservation")
	}
}

func TestClientMutation_CommunicateEndTurnDefersClientSteering(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	clientImage := appwire.InputItem{
		Type:      "image",
		MediaType: "image/png",
		Data:      []byte("client-image"),
		Name:      "client.png",
	}
	params := appwire.TurnSteerParams{
		ClientMutationID: "communicate-steer",
		Input: []appwire.InputItem{
			{Type: "text", Text: "client update"},
			clientImage,
		},
	}
	_, err := sess.AcceptClientMutationSteer(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	daemonImage := ImageAttachment{MediaType: "image/png", Data: []byte("daemon-image"), Name: "daemon.png"}
	if ok, err := sess.trySteerWithImages("daemon reminder", []ImageAttachment{daemonImage}); err != nil || !ok {
		t.Fatal("queue daemon steering")
	}

	communicate := sess.reg.Get(sess.resultToolName())
	if communicate == nil {
		t.Fatal("production communicate tool is not registered")
	}
	raw, err := communicate.Exec(context.Background(), nil, map[string]any{
		"content": "done",
		"next":    "send_and_end_turn",
	})
	if err != nil {
		t.Fatalf("communicate(end_turn): %v", err)
	}
	var result struct {
		Inbox []string `json:"inbox"`
	}
	if err := json.Unmarshal([]byte(raw.(tool.StateResult).Output), &result); err != nil {
		t.Fatalf("decode communicate result: %v", err)
	}
	// The client entry is first, so preserving queue order means the terminal
	// communicate drain cannot skip it to expose the daemon entry behind it.
	// Both entries remain pending for the next carrier/ordinary steering turn.
	if got, want := result.Inbox, []string{}; !slices.Equal(got, want) {
		t.Fatalf("communicate inbox = %#v, want %#v", got, want)
	}

	snapshot := sess.clientMutations.Snapshot()
	record := snapshot.Journal[params.ClientMutationID]
	if record.OperationState != mutationstore.OperationApplied ||
		record.ExecutionState != "accepted" {
		t.Fatalf("deferred steering record = (%q,%q), want applied/accepted",
			record.OperationState, record.ExecutionState)
	}
	if pending, ok := snapshot.PendingExecutions[params.ClientMutationID]; !ok || pending.ExecutionState != "accepted" {
		t.Fatalf("deferred steering pending execution = %#v, want accepted", pending)
	}
	if len(snapshot.SteeringOrder) != 1 {
		t.Fatalf("deferred steering order = %#v, want one client entry", snapshot.SteeringOrder)
	}

	steering := sess.SteeringQueueSnapshot()
	if len(steering) != 2 ||
		steering[0].Text != "client update" || len(steering[0].Images) != 1 ||
		steering[1].Text != "daemon reminder" || len(steering[1].Images) != 1 {
		t.Fatalf("post-communicate steering = %#v, want client then daemon entries with images", steering)
	}
	for _, turn := range sess.history {
		if turn.ClientMutationID == params.ClientMutationID {
			t.Fatalf("deferred client steering was incorporated into history: %#v", turn)
		}
	}
}

func TestClientMutation_SteeringProducerReplayStaysReflectedAfterTranscriptIncorporation(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"steer", "drain", "promote"} {
		t.Run(operation, func(t *testing.T) {
			sess := newTestSession(t)
			mutationID := operation + "-incorporated-reflection"
			var replay func() (appwire.MutationReceipt, error)

			switch operation {
			case "steer":
				params := appwire.TurnSteerParams{
					ClientMutationID: mutationID,
					Input:            []appwire.InputItem{{Type: "text", Text: "steer text"}},
				}
				if _, err := sess.AcceptClientMutationSteer(params); err != nil {
					t.Fatalf("AcceptClientMutationSteer: %v", err)
				}
				replay = func() (appwire.MutationReceipt, error) {
					response, err := sess.AcceptClientMutationSteer(params)
					return response.Receipt, err
				}
			case "drain":
				if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
					ClientMutationID: "drain-source",
					Input:            []appwire.InputItem{{Type: "text", Text: "drain text"}},
				}); err != nil {
					t.Fatalf("queue drain source: %v", err)
				}
				params := appwire.TurnDrainAsSteerParams{
					ClientMutationID:      mutationID,
					ExpectedQueueRevision: sess.clientMutations.Snapshot().QueueRevision,
				}
				if _, err := sess.AcceptClientMutationDrainAsSteer(params); err != nil {
					t.Fatalf("AcceptClientMutationDrainAsSteer: %v", err)
				}
				replay = func() (appwire.MutationReceipt, error) {
					response, err := sess.AcceptClientMutationDrainAsSteer(params)
					return response.Receipt, err
				}
			case "promote":
				queued, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
					ClientMutationID: "promote-source",
					Input:            []appwire.InputItem{{Type: "text", Text: "promote text"}},
				})
				if err != nil {
					t.Fatalf("queue promote source: %v", err)
				}
				params := appwire.TurnPromoteQueuedAsSteerParams{
					Index:            0,
					ClientMutationID: mutationID,
					ExpectedEntryID:  queued.Receipt.QueueEntryIDs[0],
				}
				if _, err := sess.AcceptClientMutationPromoteQueuedAsSteer(params); err != nil {
					t.Fatalf("AcceptClientMutationPromoteQueuedAsSteer: %v", err)
				}
				replay = func() (appwire.MutationReceipt, error) {
					response, err := sess.AcceptClientMutationPromoteQueuedAsSteer(params)
					return response.Receipt, err
				}
			}

			msg, ok := sess.popSteeringHead()
			if !ok || msg.ClientMutationID != mutationID {
				t.Fatalf("claimed steering = %#v, ok=%v", msg, ok)
			}
			if sess.consumeSteeringMessage(msg) == steeringAppendFailed {
				t.Fatal("consumeSteeringMessage did not durably incorporate steering")
			}

			receipt, err := replay()
			if err != nil {
				t.Fatalf("replay incorporated %s mutation: %v", operation, err)
			}
			if receipt.Disposition != appwire.MutationDispositionReplayed ||
				receipt.ProjectionState != appwire.MutationProjectionReflected {
				t.Fatalf("incorporated %s replay receipt = %#v, want replayed/reflected", operation, receipt)
			}
			record := sess.clientMutations.Snapshot().Journal[mutationID]
			if record.OperationState != mutationstore.OperationTerminal ||
				record.ExecutionState != "incorporated" ||
				record.ProjectionState != appwire.MutationProjectionReflected ||
				len(record.Payload) != 0 {
				t.Fatalf("incorporated %s record = %#v, want compact terminal reflected tombstone", operation, record)
			}
		})
	}
}

func TestClientMutation_QueueRecoveryUsesFullTranscriptIdentityAfterCompaction(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params := appwire.TurnQueueParams{
		ClientMutationID: "queue-compacted-identity",
		Input:            []appwire.InputItem{{Type: "text", Text: "already appended"}},
	}
	if _, err := sess.AcceptClientMutationQueue(params); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	queued := sess.popQueueHead()
	sess.history = []schema.Turn{schema.NewTurn(schema.TurnSummary, llm.Assistant("compacted context"))}
	sess.restoredClientMutationTurns = map[string]string{
		queued.ClientMutationID: queued.StableTurnID,
	}

	sess.restoreDurableClientMutationQueues()
	snapshot := sess.clientMutations.Snapshot()
	pending := snapshot.PendingExecutions[queued.ClientMutationID]
	if pending.ExecutionState != "incorporated" || pending.TurnID != queued.StableTurnID {
		t.Fatalf("full-transcript recovery identity = %#v", pending)
	}
	if len(snapshot.InputQueue) != 0 {
		t.Fatalf("compacted history caused duplicate requeue: %#v", snapshot.InputQueue)
	}
}

func TestClientMutation_QueueRestoreFencesPreRestartRevision(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	if err := sess.Enqueue(context.Background(), "accepted"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	preRestartRevision := sess.clientMutations.Snapshot().QueueRevision
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	snapshot := restored.clientMutations.Snapshot()
	if snapshot.QueueRevision != preRestartRevision+1 {
		t.Fatalf("restored queue revision = %d, want %d", snapshot.QueueRevision, preRestartRevision+1)
	}
	setTestClientMutationActiveTurn(t, restored, "turn-1")
	_, err := restored.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
		ClientMutationID:      "stale-pre-restart-drain",
		ExpectedQueueRevision: preRestartRevision,
	})
	assertClientMutationConflict(t, err)
	if got := restored.QueueTexts(); len(got) != 1 || got[0] != "accepted" {
		t.Fatalf("stale pre-restart drain changed queue: %#v", got)
	}
}

func TestClientMutation_EmptyQueueRestoreStillFencesRevision(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	before := sess.clientMutations.Snapshot().QueueRevision
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	if got := restored.clientMutations.Snapshot().QueueRevision; got != before+1 {
		t.Fatalf("empty restore revision = %d, want %d", got, before+1)
	}
}

func TestClientMutation_CancelCompactsImagePayloadButKeepsHashReplay(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	params := appwire.TurnQueueParams{
		ClientMutationID: "queue-image-payload",
		Input: []appwire.InputItem{{
			Type:      "image",
			MediaType: "image/png",
			Data:      []byte("large-sensitive-image-bytes"),
			Name:      "capture.png",
		}},
	}
	response, err := sess.AcceptClientMutationQueue(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	if _, err := sess.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{
		Index:            0,
		ClientMutationID: "cancel-image-payload",
		ExpectedEntryID:  response.Receipt.QueueEntryIDs[0],
	}); err != nil {
		t.Fatalf("AcceptClientMutationCancelQueued: %v", err)
	}
	record := sess.clientMutations.Snapshot().Journal[params.ClientMutationID]
	if len(record.Payload) != 0 || record.PayloadHash == "" || len(record.Result) == 0 {
		t.Fatalf("compacted record payload=%d hash=%q result=%d", len(record.Payload), record.PayloadHash, len(record.Result))
	}
	replayed, err := sess.AcceptClientMutationQueue(params)
	if err != nil {
		t.Fatalf("identical replay: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Receipt.ProjectionState != appwire.MutationProjectionRemoved {
		t.Fatalf("compacted replay receipt = %#v", replayed.Receipt)
	}
	mismatch := params
	mismatch.Input[0].Data = []byte("different-image")
	if _, err := sess.AcceptClientMutationQueue(mismatch); !errors.Is(err, mutationstore.ErrMismatch) {
		t.Fatalf("mismatched compacted replay error = %v, want %v", err, mutationstore.ErrMismatch)
	}
}

func TestClientMutation_CancelOperationIsCompactRemovedTombstone(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	queued, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "cancel-operation-source",
		Input: []appwire.InputItem{{
			Type:      "image",
			MediaType: "image/png",
			Data:      []byte("image-to-cancel"),
			Name:      "cancel.png",
		}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	params := appwire.TurnCancelQueuedParams{
		Index:            0,
		ClientMutationID: "cancel-operation",
		ExpectedEntryID:  queued.Receipt.QueueEntryIDs[0],
	}
	initial, err := sess.AcceptClientMutationCancelQueued(params)
	if err != nil {
		t.Fatalf("AcceptClientMutationCancelQueued: %v", err)
	}
	if initial.Receipt.Disposition != appwire.MutationDispositionApplied ||
		initial.Receipt.ProjectionState != appwire.MutationProjectionRemoved ||
		initial.RemovedImages != 1 {
		t.Fatalf("initial cancel response = %#v, want applied/removed with one image", initial)
	}

	record := sess.clientMutations.Snapshot().Journal[params.ClientMutationID]
	if record.OperationState != mutationstore.OperationTerminal ||
		record.ExecutionState != "canceled" ||
		record.ProjectionState != appwire.MutationProjectionRemoved ||
		len(record.Payload) != 0 ||
		record.PayloadHash == "" ||
		len(record.Result) == 0 {
		t.Fatalf("cancel operation record = %#v, want compact terminal removed tombstone", record)
	}

	replayed, err := sess.AcceptClientMutationCancelQueued(params)
	if err != nil {
		t.Fatalf("replay cancel operation: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Receipt.ProjectionState != appwire.MutationProjectionRemoved ||
		replayed.RemovedImages != 1 {
		t.Fatalf("replayed cancel response = %#v, want replayed/removed original result", replayed)
	}

	mismatch := params
	mismatch.ExpectedEntryID = "different-entry"
	if _, err := sess.AcceptClientMutationCancelQueued(mismatch); !errors.Is(err, mutationstore.ErrMismatch) {
		t.Fatalf("mismatched compacted cancel error = %v, want %v", err, mutationstore.ErrMismatch)
	}
}

func TestClientMutation_QueueRestoreKeepsIncorporatedTurnWithoutDuplicateInput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	params := appwire.TurnQueueParams{
		ClientMutationID: "queue-incorporated-restore",
		Input:            []appwire.InputItem{{Type: "text", Text: "resume work"}},
	}
	if _, err := sess.AcceptClientMutationQueue(params); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	queued := sess.popQueueHead()
	if err := sess.acceptUserInput(withQueuedClientMutation(context.Background(), queued), queued.Text, nil, nil, false); err != nil {
		t.Fatalf("acceptUserInput: %v", err)
	}
	stableTurnID := queued.StableTurnID
	beforeRestart := sess.clientMutations.Snapshot()
	if got := beforeRestart.PendingExecutions[params.ClientMutationID].ProjectionState; got != appwire.MutationProjectionReflected {
		t.Fatalf("incorporated projection before restart = %q, want reflected", got)
	}
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	snapshot := restored.clientMutations.Snapshot()
	pending, ok := snapshot.PendingExecutions[params.ClientMutationID]
	if !ok || pending.ExecutionState != "incorporated" || pending.TurnID != stableTurnID {
		t.Fatalf("restored runnable turn = %#v, ok=%v", pending, ok)
	}
	if pending.ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("restored incorporated projection = %q, want reflected", pending.ProjectionState)
	}
	replayed, err := restored.AcceptClientMutationQueue(params)
	if err != nil {
		t.Fatalf("replay incorporated queue mutation: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed ||
		replayed.Receipt.ProjectionState != appwire.MutationProjectionReflected {
		t.Fatalf("incorporated replay receipt = %#v, want replayed/reflected", replayed.Receipt)
	}
	if len(snapshot.InputQueue) != 0 {
		t.Fatalf("already-incorporated input was requeued: %#v", snapshot.InputQueue)
	}
	var matches int
	for _, turn := range restored.history {
		if turn.ClientMutationID == params.ClientMutationID {
			matches++
			if turn.StableTurnID != stableTurnID {
				t.Fatalf("restored stable turn = %q, want %q", turn.StableTurnID, stableTurnID)
			}
		}
	}
	if matches != 1 {
		t.Fatalf("restored transcript identity count = %d, want 1", matches)
	}
	resumed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim restored incorporated queue turn: resumed=%#v ok=%v err=%v", resumed, ok, err)
	}
	if resumed.ClientMutationID != params.ClientMutationID ||
		resumed.StableTurnID != stableTurnID ||
		resumed.Text != "resume work" {
		t.Fatalf("restored queue lifecycle claim = %#v", resumed)
	}
	if err := restored.acceptUserInput(
		withQueuedClientMutation(context.Background(), resumed),
		resumed.Text,
		resumed.Images,
		nil,
		false,
	); err != nil {
		t.Fatalf("resume incorporated queue turn: %v", err)
	}
	var afterResume int
	for _, turn := range restored.history {
		if turn.ClientMutationID == params.ClientMutationID {
			afterResume++
		}
	}
	if afterResume != 1 {
		t.Fatalf("resumed incorporated queue duplicated transcript: count=%d", afterResume)
	}
}

// TestClientMutation_QueueClaimedWithoutTranscriptRestoresPendingOnRequeue is
// the crash-recovery counterpart to the test above: a queue entry claimed but
// never incorporated before the crash has no transcript item describing it,
// so restoreDurableClientMutationQueues must requeue it as pending -- the
// same not-yet-visible state a fresh queue entry starts in -- not reassert
// the reflected state that only a genuine transcript append earns.
func TestClientMutation_QueueClaimedWithoutTranscriptRestoresPendingOnRequeue(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	params := appwire.TurnQueueParams{
		ClientMutationID: "queue-claimed-recovery",
		Input:            []appwire.InputItem{{Type: "text", Text: "resume claimed queue"}},
	}
	if _, err := sess.AcceptClientMutationQueue(params); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	claimed := sess.popQueueHead()
	if claimed.ClientMutationID != params.ClientMutationID {
		t.Fatalf("popQueueHead claimed = %#v, want %q", claimed, params.ClientMutationID)
	}
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	snapshot := restored.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 ||
		snapshot.InputQueue[0].ClientMutationID != params.ClientMutationID ||
		snapshot.InputQueue[0].ID != claimed.ID {
		t.Fatalf("restored requeued entry = %#v, want original claimed entry", snapshot.InputQueue)
	}
	if _, ok := snapshot.PendingExecutions[params.ClientMutationID]; ok {
		t.Fatal("restored requeued mutation remained runnable in PendingExecutions")
	}
	if got := snapshot.Journal[params.ClientMutationID].ProjectionState; got != appwire.MutationProjectionPending {
		t.Fatalf("restored requeued projection = %q, want pending", got)
	}
}

func assertUserInputEventIdentity(t *testing.T, sess *Session, mutationID, stableTurnID string) {
	t.Helper()
	for {
		select {
		case event := <-sess.Events():
			if event.Kind != events.EventUserInput {
				continue
			}
			data, ok := event.Data.(events.UserInputData)
			if !ok {
				t.Fatalf("user input event data = %T", event.Data)
			}
			if data.ClientMutationID != mutationID || data.StableTurnID != stableTurnID {
				t.Fatalf("user input event identity = (%q,%q)", data.ClientMutationID, data.StableTurnID)
			}
			return
		default:
			t.Fatal("user input event was not emitted")
		}
	}
}

func setTestClientMutationActiveTurn(t *testing.T, sess *Session, turnID string) {
	t.Helper()
	if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.ActiveTurnID = turnID
		return nil
	}); err != nil {
		t.Fatalf("set active turn: %v", err)
	}
}

func assertClientMutationConflict(t *testing.T, err error) {
	t.Helper()
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) {
		t.Fatalf("error = %v, want appwire conflict", err)
	}
	if wireErr.Code != appwire.CodeConflict {
		t.Fatalf("error code = %d, want %d", wireErr.Code, appwire.CodeConflict)
	}
}

// --- Task 11: durable skill selections through input consumption -----------

// skillSelectionFixtureBody returns a sentinel body too large to confuse with
// any prompt prose, so envelope assertions prove delivery of the complete
// fixture bytes and never match incidental text.
func skillSelectionFixtureBody(marker string) string {
	return strings.Repeat(marker+"\n", 64)
}

// newSkillSelectionSession builds a session rooted at a real working directory
// with the scripted provider adapter at the external LLM boundary and real
func newSkillSelectionSession(t *testing.T, root string, adapter llm.ProviderAdapter) *Session {
	t.Helper()
	markGitRoot(t, root)
	s := newSession(t, withAdapter(adapter), withDir(root),
		withProfile(newAnthropicProfile("claude-test")))
	return s
}

// newSkillSelectionDiskSession is newQueuePersistTestSession with a scripted
// adapter, for tests that restart the session from the real on-disk state.
func newSkillSelectionDiskSession(t *testing.T, dir string, adapter llm.ProviderAdapter) *Session {
	t.Helper()
	c := llm.NewClient()
	c.Register(adapter)
	sess, err := NewSession(c, newAnthropicProfile("claude-test"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return sess
}

// restoreSkillSelectionDiskSession reconstructs the session the way a real
// daemon resume does, keeping the same adapter so captured requests survive.
func restoreSkillSelectionDiskSession(t *testing.T, dir, id string, adapter llm.ProviderAdapter) *Session {
	t.Helper()
	meta, err := schema.LoadSessionMeta(dir, id)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	c := llm.NewClient()
	c.Register(adapter)
	restored, err := RestoreSessionFromMetaWithConfig(c, newAnthropicProfile("claude-test"), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	return restored
}

// findClientMutationTurn copies the first history turn carrying the mutation
// identity and kind, or nil.
func findClientMutationTurn(s *Session, mutationID string, kind schema.TurnKind) *schema.Turn {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.history {
		if s.history[i].ClientMutationID == mutationID && s.history[i].Kind == kind {
			found := s.history[i]
			return &found
		}
	}
	return nil
}

// findSkillObligation returns the delivery obligation with the exact
// invocation identity, from the typed turn state any admission recorded.
func findSkillObligation(s *Session, invocationID string) (schema.SkillDeliveryObligation, bool) {
	for _, state := range skillTurnStates(s) {
		for _, obligation := range state.Obligations {
			if obligation.InvocationID == invocationID {
				return obligation, true
			}
		}
	}
	return schema.SkillDeliveryObligation{}, false
}

// assertSelectionObligation pins the invocation-group construction: one group
// per durable input, tied to the input's durable identity and the causal
// client mutation.
func assertSelectionObligation(t *testing.T, s *Session, invocationID, inputID, mutationID string) schema.SkillDeliveryObligation {
	t.Helper()
	obligation, ok := findSkillObligation(s, invocationID)
	if !ok {
		t.Fatalf("no delivery obligation with invocation ID %q: %+v", invocationID, skillTurnStates(s))
	}
	if obligation.ClientMutationID != mutationID {
		t.Fatalf("obligation %q mutation = %q, want %q", invocationID, obligation.ClientMutationID, mutationID)
	}
	if obligation.AtomicGroupID != inputID {
		t.Fatalf("obligation %q atomic group = %q, want the input identity %q", invocationID, obligation.AtomicGroupID, inputID)
	}
	if obligation.Route != "user_selection" {
		t.Fatalf("obligation %q route = %q, want user_selection", invocationID, obligation.Route)
	}
	return obligation
}

// requireEnvelopeRequest returns the unique request carrying the selected
// skill's complete envelope. Disk-backed sessions also run the session namer
// through the same adapter, so these tests locate the delivery request rather
// than pinning total request counts.
func requireEnvelopeRequest(t *testing.T, requests []llm.Request, name, body, source string) llm.Request {
	t.Helper()
	var found []llm.Request
	for _, req := range requests {
		for _, env := range requestSkillEnvelopes(t, req) {
			if env.Doc.Name == name {
				found = append(found, req)
			}
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d requests carry the %q envelope, want exactly 1", len(found), name)
	}
	requireSingleEnvelope(t, found[0], name, body, source)
	return found[0]
}

func TestClientMutation_SkillSelectionStartConsumesAtTurnBoundary(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	body := skillSelectionFixtureBody("BODY_612")
	source := writeSkillMDAndReturn(t, root, "probe", body)
	mutationID := "skill-selection-start"
	adapter := &agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("done-1", "ok"))
	}}
	s := newSkillSelectionSession(t, root, adapter)
	evs, stop := captureEvents(s)

	response, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: mutationID,
		Input: []appwire.InputItem{
			{Type: "text", Text: "REQUEST_612"},
			{Type: "skill", Name: "probe"},
		},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	if _, ran, err := s.ProcessClientMutationStart(context.Background(), nil); err != nil || !ran {
		t.Fatalf("ProcessClientMutationStart: ran=%v err=%v", ran, err)
	}

	requests := adapter.Requests()
	if len(requests) != 1 {
		t.Fatalf("provider requests = %d, want 1", len(requests))
	}
	delivered := requireSingleEnvelope(t, requests[0], "probe", body, source)
	var originals []string
	for _, text := range userMessageTexts(requests[0]) {
		if text == "REQUEST_612" {
			originals = append(originals, text)
		}
	}
	if len(originals) != 1 {
		t.Fatalf("request user messages = %q, want the original prose exactly once", userMessageTexts(requests[0]))
	}
	requireOrdinaryActivation(t, s, "probe", source, "user_selection", true, delivered)
	turnID := response.Turn.ID
	assertSelectionObligation(t, s, turnID+":probe", turnID, mutationID)
	stop()

	input := findClientMutationTurn(s, mutationID, schema.TurnUserInput)
	if input == nil || input.SkillState == nil || input.SkillState.Input == nil {
		t.Fatalf("no typed skill input recorded on the input turn: %+v", input)
	}
	if input.SkillState.Input.OriginalText != "REQUEST_612" ||
		!slices.Equal(input.SkillState.Input.Names, []string{"probe"}) ||
		input.SkillState.Input.AtomicGroupID != turnID {
		t.Fatalf("typed input = %+v, want original prose, [probe], group %q", input.SkillState.Input, turnID)
	}
	if names := skillActivatedEventNames(*evs); len(names) != 1 || names[0] != "probe" {
		t.Fatalf("activation events = %v, want [probe]", names)
	}
}

func TestClientMutation_InlineSkillReferencesReachProviderAndTranscript(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	names := []string{"skill-1", "skill-2"}
	body := skillSelectionFixtureBody("INLINE_BODY")
	sources := make(map[string]string)
	for _, name := range names {
		sources[name] = writeSkillMDAndReturn(t, root, name, body)
	}
	const original = "Run /skill-1 and then /skill-2"
	const mutationID = "inline-skill-references"
	adapter := &agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("done-inline", "ok"))
	}}
	s := newSkillSelectionSession(t, root, adapter)
	evs, stop := captureEvents(s)

	response, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: mutationID,
		Input: []appwire.InputItem{
			{Type: "text", Text: original},
			{Type: "skill", Name: names[0]},
			{Type: "skill", Name: names[1]},
		},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	if _, ran, err := s.ProcessClientMutationStart(context.Background(), nil); err != nil || !ran {
		t.Fatalf("ProcessClientMutationStart: ran=%v err=%v", ran, err)
	}
	requests := adapter.Requests()
	if len(requests) != 1 {
		t.Fatalf("provider requests = %d, want 1", len(requests))
	}
	var originalCount int
	for _, text := range userMessageTexts(requests[0]) {
		if text == original {
			originalCount++
		}
	}
	if originalCount != 1 {
		t.Fatalf("provider input = %q, want complete inline sentence exactly once", userMessageTexts(requests[0]))
	}
	envelopes := requestSkillEnvelopes(t, requests[0])
	if len(envelopes) != len(names) {
		t.Fatalf("skill envelopes = %d, want %d", len(envelopes), len(names))
	}
	for i, envelope := range envelopes {
		if envelope.Doc.Name != names[i] || envelope.Doc.Source != sources[names[i]] || envelope.Doc.Instructions != body {
			t.Fatalf("envelope %d = %+v, want complete selected skill %q", i, envelope.Doc, names[i])
		}
		assertSelectionObligation(t, s, response.Turn.ID+":"+names[i], response.Turn.ID, mutationID)
	}
	stop()
	input := findClientMutationTurn(s, mutationID, schema.TurnUserInput)
	if input == nil || input.SkillState == nil || input.SkillState.Input == nil {
		t.Fatalf("no typed skill input recorded: %+v", input)
	}
	if input.SkillState.Input.OriginalText != original || !slices.Equal(input.SkillState.Input.Names, names) {
		t.Fatalf("typed input = %+v, want original sentence and both names", input.SkillState.Input)
	}
	if strings.Count(input.Message.Text(), original) != 1 {
		t.Fatalf("transcript user message = %q, want complete inline sentence exactly once", input.Message.Text())
	}
	if got := skillActivatedEventNames(*evs); !slices.Equal(got, names) {
		t.Fatalf("activation events = %v, want %v", got, names)
	}
}

func TestClientMutation_SkillSelectionOnlyStartIsContent(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	body := skillSelectionFixtureBody("BODY_613")
	source := writeSkillMDAndReturn(t, root, "probe", body)
	mutationID := "skill-selection-only-start"
	adapter := &agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("done-1", "ok"))
	}}
	s := newSkillSelectionSession(t, root, adapter)

	if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: mutationID,
		Input:            []appwire.InputItem{{Type: "skill", Name: "probe"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	if _, ran, err := s.ProcessClientMutationStart(context.Background(), nil); err != nil || !ran {
		t.Fatalf("ProcessClientMutationStart: ran=%v err=%v", ran, err)
	}
	requests := adapter.Requests()
	if len(requests) != 1 {
		t.Fatalf("provider requests = %d, want 1", len(requests))
	}
	requireSingleEnvelope(t, requests[0], "probe", body, source)
	input := findClientMutationTurn(s, mutationID, schema.TurnUserInput)
	if input == nil || input.SkillState == nil || input.SkillState.Input == nil ||
		!slices.Equal(input.SkillState.Input.Names, []string{"probe"}) {
		t.Fatalf("selection-only input turn = %+v, want typed [probe] selection", input)
	}
}

func TestClientMutation_SkillSelectionQueueConsumesCurrentDiskBytes(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	firstBody := skillSelectionFixtureBody("BODY_ORIG")
	source := writeSkillMDAndReturn(t, root, "probe", firstBody)
	mutationID := "skill-selection-queue"
	adapter := &agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("done-1", "ok"))
	}}
	s := newSkillSelectionSession(t, root, adapter)

	response, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: mutationID,
		Input: []appwire.InputItem{
			{Type: "text", Text: "REQUEST_612"},
			{Type: "skill", Name: "probe"},
		},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	entryID := response.Receipt.QueueEntryIDs[0]
	// The queued selection is consumed at claim time, so bytes changed on disk
	// after queueing must be what the activation delivers.
	secondBody := skillSelectionFixtureBody("BODY_NEW")
	if err := os.WriteFile(source, []byte("---\nname: probe\ndescription: fixture\n---\n"+secondBody), 0o644); err != nil {
		t.Fatalf("rewrite skill source: %v", err)
	}
	if _, ran, err := s.ProcessPendingUserInput(context.Background(), nil); err != nil || !ran {
		t.Fatalf("ProcessPendingUserInput: ran=%v err=%v", ran, err)
	}
	requests := adapter.Requests()
	if len(requests) != 1 {
		t.Fatalf("provider requests = %d, want 1", len(requests))
	}
	delivered := requireSingleEnvelope(t, requests[0], "probe", secondBody, source)
	if strings.Contains(delivered.Raw, "BODY_ORIG") {
		t.Fatal("delivered the pre-queue disk bytes, want the rewritten body")
	}
	requireOrdinaryActivation(t, s, "probe", source, "user_selection", true, delivered)
	assertSelectionObligation(t, s, entryID+":probe", entryID, mutationID)
}

func TestClientMutation_SkillSelectionMissingSecondNameFailsVisible(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	body := skillSelectionFixtureBody("BODY_612")
	writeSkillMDAndReturn(t, root, "probe", body)
	mutationID := "skill-selection-missing-second"
	adapter := &agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("done-1", "ok"))
	}}
	s := newSkillSelectionSession(t, root, adapter)
	evs, stop := captureEvents(s)

	if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: mutationID,
		Input: []appwire.InputItem{
			{Type: "text", Text: "REQUEST_612"},
			{Type: "skill", Name: "probe"},
			{Type: "skill", Name: "ghost"},
		},
	}); err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	if _, ran, err := s.ProcessClientMutationStart(context.Background(), nil); err != nil || !ran {
		t.Fatalf("ProcessClientMutationStart: ran=%v err=%v", ran, err)
	}
	// All-or-nothing: zero dependent provider requests and zero activation
	// successes for the group that named a missing skill.
	if requests := adapter.Requests(); len(requests) != 0 {
		t.Fatalf("provider requests = %d, want 0", len(requests))
	}
	if inventory := lifecycleInventory(s); len(inventory) != 0 {
		t.Fatalf("failed preparation published inventory: %+v", inventory)
	}
	// The retained failed input keeps both names and the original prose.
	input := findClientMutationTurn(s, mutationID, schema.TurnUserInput)
	if input == nil || input.SkillState == nil || input.SkillState.Input == nil {
		t.Fatalf("failed input turn lost its typed selection: %+v", input)
	}
	if !slices.Equal(input.SkillState.Input.Names, []string{"probe", "ghost"}) ||
		input.SkillState.Input.OriginalText != "REQUEST_612" {
		t.Fatalf("retained failed input = %+v, want both names and the prose", input.SkillState.Input)
	}
	if !strings.Contains(input.Message.Text(), "REQUEST_612") {
		t.Fatalf("retained failed input lost its prose: %+v", input.Message)
	}
	var recordedFailure bool
	for _, turn := range budgetHistory(s) {
		if turn.Kind == schema.TurnFailure {
			recordedFailure = true
		}
	}
	if !recordedFailure {
		t.Fatal("failed selection recorded no turn failure")
	}
	if _, stillPending := s.clientMutations.Snapshot().PendingExecutions[mutationID]; stillPending {
		t.Fatal("failed selection mutation is still pending execution")
	}
	stop()
	if names := skillActivatedEventNames(*evs); len(names) != 0 {
		t.Fatalf("activation events = %v, want none", names)
	}
	if !hasEventKind(*evs, events.EventError) {
		t.Fatal("failed selection produced no visible error event")
	}
}

// skillSteerMidTurnSession builds a running durable turn that pauses for one
// tool round, so a steer accepted from inside the first model call lands
// before the post-tool steering drain.
func skillSteerMidTurnSession(t *testing.T, steer func() error) (*Session, *agenttest.ScriptedAdapter, string) {
	t.Helper()
	root := skillFixtureRoot(t)
	body := skillSelectionFixtureBody("BODY_612")
	source := writeSkillMDAndReturn(t, root, "probe", body)
	var steerOnce sync.Once
	calls := 0
	adapter := &agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(llm.Request) llm.Response {
		calls++
		if calls == 1 {
			steerOnce.Do(func() { _ = steer() })
			return agenttest.ToolCallResponse(communicateCallArgs("hold-1", map[string]any{"content": "hold", "next": "send_and_continue"}))
		}
		return agenttest.ToolCallResponse(communicateCall("done-1", "ok"))
	}}
	s := newSkillSelectionSession(t, root, adapter)
	if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "skill-steer-host-start",
		Input:            []appwire.InputItem{{Type: "text", Text: "REQUEST_612"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	return s, adapter, source
}

func TestClientMutation_SkillSelectionSteerDeliveredIntoRunningTurn(t *testing.T) {
	const mutationID = "skill-steer-delivered"
	var steerErr error
	var steerTurnID string
	var s *Session
	s, adapter, source := skillSteerMidTurnSession(t, func() error {
		response, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
			ClientMutationID: mutationID,
			Input: []appwire.InputItem{
				{Type: "text", Text: "STEER_612"},
				{Type: "skill", Name: "probe"},
			},
		})
		steerErr = err
		steerTurnID = response.Receipt.TurnID
		return err
	})
	evs, stop := captureEvents(s)
	if _, ran, err := s.ProcessClientMutationStart(context.Background(), nil); err != nil || !ran {
		t.Fatalf("ProcessClientMutationStart: ran=%v err=%v", ran, err)
	}
	if steerErr != nil {
		t.Fatalf("AcceptClientMutationSteer (mid-turn): %v", steerErr)
	}
	requests := adapter.Requests()
	if len(requests) != 2 {
		t.Fatalf("provider requests = %d, want 2", len(requests))
	}
	second := requests[1]
	requireSingleEnvelope(t, second, "probe", skillSelectionFixtureBody("BODY_612"), source)
	if !slices.Contains(userMessageTexts(second), "STEER_612") {
		t.Fatalf("round 2 user messages = %q, want the steering prose delivered", userMessageTexts(second))
	}
	steering := findClientMutationTurn(s, mutationID, schema.TurnSteering)
	if steering == nil || steering.SkillState == nil || steering.SkillState.Input == nil ||
		!slices.Equal(steering.SkillState.Input.Names, []string{"probe"}) ||
		steering.SkillState.Input.OriginalText != "STEER_612" {
		t.Fatalf("steering turn = %+v, want the typed selection with original prose", steering)
	}
	assertSelectionObligation(t, s, steerTurnID+":probe", steerTurnID, mutationID)
	snapshot := s.clientMutations.Snapshot()
	record := snapshot.Journal[mutationID]
	if record.OperationState != mutationstore.OperationTerminal || record.ExecutionState != "incorporated" {
		t.Fatalf("delivered steer record = (%q,%q), want terminal/incorporated", record.OperationState, record.ExecutionState)
	}
	if _, stillPending := snapshot.PendingExecutions[mutationID]; stillPending {
		t.Fatal("delivered steer is still pending execution")
	}
	if len(snapshot.SteeringOrder) != 0 {
		t.Fatalf("delivered steer left steering order = %#v", snapshot.SteeringOrder)
	}
	stop()
	if names := skillActivatedEventNames(*evs); len(names) != 1 || names[0] != "probe" {
		t.Fatalf("activation events = %v, want [probe]", names)
	}
}

func TestClientMutation_SkillSelectionSteerFailedPreparationKeepsTurnRunning(t *testing.T) {
	const mutationID = "skill-steer-failed"
	var steerErr error
	var steerTurnID string
	var s *Session
	s, adapter, _ := skillSteerMidTurnSession(t, func() error {
		response, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
			ClientMutationID: mutationID,
			Input: []appwire.InputItem{
				{Type: "text", Text: "STEER_612"},
				{Type: "skill", Name: "ghost"},
			},
		})
		steerErr = err
		steerTurnID = response.Receipt.TurnID
		return err
	})
	evs, stop := captureEvents(s)
	// The unrelated in-flight turn keeps running: the host turn itself ends
	// normally even though the steering selection failed.
	if _, ran, err := s.ProcessClientMutationStart(context.Background(), nil); err != nil || !ran {
		t.Fatalf("ProcessClientMutationStart: ran=%v err=%v", ran, err)
	}
	if steerErr != nil {
		t.Fatalf("AcceptClientMutationSteer (mid-turn): %v", steerErr)
	}
	requests := adapter.Requests()
	if len(requests) != 2 {
		t.Fatalf("provider requests = %d, want the in-flight turn to keep running (2)", len(requests))
	}
	second := requests[1]
	if envs := requestSkillEnvelopes(t, second); len(envs) != 0 {
		t.Fatalf("failed steering delivered %d skill envelopes, want 0", len(envs))
	}
	for _, text := range userMessageTexts(second) {
		if strings.Contains(text, "STEER_612") {
			t.Fatalf("failed steering prose reached the in-flight turn: %q", text)
		}
	}
	// A prominent failed-steering record persists before the pending execution
	// clears, keeping both names and the prose for correction and retry.
	failure := findClientMutationTurn(s, mutationID, schema.TurnFailure)
	if failure == nil {
		t.Fatal("failed steering recorded no turn failure")
	}
	if failure.StableTurnID != steerTurnID || failure.SkillState == nil || failure.SkillState.Input == nil ||
		!slices.Equal(failure.SkillState.Input.Names, []string{"ghost"}) ||
		failure.SkillState.Input.OriginalText != "STEER_612" {
		t.Fatalf("failed steering record = %+v, want identity, [ghost] names and the prose", failure)
	}
	if steering := findClientMutationTurn(s, mutationID, schema.TurnSteering); steering != nil {
		t.Fatalf("failed steering was downgraded to a text steering turn: %+v", steering)
	}
	snapshot := s.clientMutations.Snapshot()
	if _, stillPending := snapshot.PendingExecutions[mutationID]; stillPending {
		t.Fatal("failed steering is still pending execution")
	}
	if len(snapshot.SteeringOrder) != 0 {
		t.Fatalf("failed steering left steering order = %#v", snapshot.SteeringOrder)
	}
	record := snapshot.Journal[mutationID]
	if record.OperationState != mutationstore.OperationTerminal {
		t.Fatalf("failed steering record operation state = %q, want terminal", record.OperationState)
	}
	if inventory := lifecycleInventory(s); len(inventory) != 0 {
		t.Fatalf("failed steering published inventory: %+v", inventory)
	}
	stop()
	if names := skillActivatedEventNames(*evs); len(names) != 0 {
		t.Fatalf("activation events = %v, want none", names)
	}
}

func TestClientMutation_SkillSelectionDrainCombinesQueueAndExtraSelections(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	probeBody := skillSelectionFixtureBody("BODY_PROBE")
	probe2Body := skillSelectionFixtureBody("BODY_PROBE2")
	probeSource := writeSkillMDAndReturn(t, root, "probe", probeBody)
	probe2Source := writeSkillMDAndReturn(t, root, "probe2", probe2Body)
	adapter := &agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("done-1", "ok"))
	}}
	s := newSkillSelectionSession(t, root, adapter)

	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: "drain-source-selection",
		Input: []appwire.InputItem{
			{Type: "text", Text: "queued prose"},
			{Type: "skill", Name: "probe"},
		},
	}); err != nil {
		t.Fatalf("queue drain source: %v", err)
	}
	const mutationID = "skill-drain-combined"
	if _, err := s.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
		ClientMutationID:      mutationID,
		ExpectedQueueRevision: s.clientMutations.Snapshot().QueueRevision,
		Input:                 []appwire.InputItem{{Type: "skill", Name: "probe2"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationDrainAsSteer: %v", err)
	}
	pending, ok := s.clientMutations.Snapshot().PendingExecutions[mutationID]
	if !ok {
		t.Fatal("drain produced no pending execution")
	}
	want := []appwire.InputItem{
		{Type: "text", Text: "queued prose"},
		{Type: "skill", Name: "probe"},
		{Type: "skill", Name: "probe2"},
	}
	if !reflect.DeepEqual(pending.Input, want) {
		t.Fatalf("drained pending input = %#v, want %#v", pending.Input, want)
	}
	if _, ran, err := s.ProcessPendingUserInput(context.Background(), nil); err != nil || !ran {
		t.Fatalf("ProcessPendingUserInput: ran=%v err=%v", ran, err)
	}
	requests := adapter.Requests()
	if len(requests) != 1 {
		t.Fatalf("provider requests = %d, want 1", len(requests))
	}
	envs := requestSkillEnvelopes(t, requests[0])
	if len(envs) != 2 {
		t.Fatalf("carrier request envelopes = %d, want 2", len(envs))
	}
	byName := map[string]skillEnvelope{}
	for _, env := range envs {
		byName[env.Doc.Name] = env
	}
	if byName["probe"].Doc.Instructions != probeBody || byName["probe"].Doc.Source != probeSource {
		t.Fatalf("probe envelope = %+v", byName["probe"].Doc)
	}
	if byName["probe2"].Doc.Instructions != probe2Body || byName["probe2"].Doc.Source != probe2Source {
		t.Fatalf("probe2 envelope = %+v", byName["probe2"].Doc)
	}
	if !slices.Contains(userMessageTexts(requests[0]), "queued prose") {
		t.Fatalf("carrier user messages = %q, want the queued prose", userMessageTexts(requests[0]))
	}
}

func TestClientMutation_SkillSelectionCancelThenDrainUsesRemainingSelection(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	probeBody := skillSelectionFixtureBody("BODY_PROBE")
	probe2Body := skillSelectionFixtureBody("BODY_PROBE2")
	writeSkillMDAndReturn(t, root, "probe", probeBody)
	writeSkillMDAndReturn(t, root, "probe2", probe2Body)
	adapter := &agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("done-1", "ok"))
	}}
	s := newSkillSelectionSession(t, root, adapter)

	queueSelection := func(mutationID, text, skill string) {
		t.Helper()
		if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{
			ClientMutationID: mutationID,
			Input: []appwire.InputItem{
				{Type: "text", Text: text},
				{Type: "skill", Name: skill},
			},
		}); err != nil {
			t.Fatalf("queue %s: %v", mutationID, err)
		}
	}
	queueSelection("edit-canceled-source", "first prose", "probe")
	queueSelection("edit-kept-source", "second prose", "probe2")
	// The edit affordance is cancel-then-recompose: removing the first entry
	// must leave the second entry's selection to be drained.
	cancelled, err := s.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{
		ClientMutationID: "edit-cancel",
		Index:            0,
		ExpectedEntryID:  s.QueueIDs()[0],
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationCancelQueued: %v", err)
	}
	if cancelled.RemovedText != "first prose" {
		t.Fatalf("cancelled entry text = %q", cancelled.RemovedText)
	}
	const mutationID = "skill-drain-after-edit"
	if _, err := s.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
		ClientMutationID:      mutationID,
		ExpectedQueueRevision: s.clientMutations.Snapshot().QueueRevision,
	}); err != nil {
		t.Fatalf("AcceptClientMutationDrainAsSteer: %v", err)
	}
	pending, ok := s.clientMutations.Snapshot().PendingExecutions[mutationID]
	if !ok {
		t.Fatal("drain produced no pending execution")
	}
	want := []appwire.InputItem{
		{Type: "text", Text: "second prose"},
		{Type: "skill", Name: "probe2"},
	}
	if !reflect.DeepEqual(pending.Input, want) {
		t.Fatalf("drained pending input = %#v, want %#v", pending.Input, want)
	}
	if _, ran, err := s.ProcessPendingUserInput(context.Background(), nil); err != nil || !ran {
		t.Fatalf("ProcessPendingUserInput: ran=%v err=%v", ran, err)
	}
	envs := requestSkillEnvelopes(t, adapter.Requests()[0])
	if len(envs) != 1 || envs[0].Doc.Name != "probe2" || envs[0].Doc.Instructions != probe2Body {
		t.Fatalf("delivered envelopes = %+v, want only probe2", envs)
	}
}

func TestClientMutation_SkillSelectionQueueReturnKeepsSelectionRunnable(t *testing.T) {
	t.Parallel()
	root := skillFixtureRoot(t)
	body := skillSelectionFixtureBody("BODY_612")
	writeSkillMDAndReturn(t, root, "probe", body)
	mutationID := "skill-selection-queue-return"
	adapter := &agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("done-1", "ok"))
	}}
	s := newSkillSelectionSession(t, root, adapter)

	input := []appwire.InputItem{
		{Type: "text", Text: "REQUEST_612"},
		{Type: "skill", Name: "probe"},
	}
	if _, err := s.AcceptClientMutationQueue(appwire.TurnQueueParams{ClientMutationID: mutationID, Input: input}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	claimed := s.popQueueHead()
	if claimed.ClientMutationID != mutationID {
		t.Fatalf("popQueueHead claimed = %#v", claimed)
	}
	s.pushQueueHead(claimed)
	snapshot := s.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 {
		t.Fatalf("returned queue length = %d, want 1", len(snapshot.InputQueue))
	}
	if !reflect.DeepEqual(snapshot.InputQueue[0].Input, input) {
		t.Fatalf("returned queue input = %#v, want %#v", snapshot.InputQueue[0].Input, input)
	}
	if _, ran, err := s.ProcessPendingUserInput(context.Background(), nil); err != nil || !ran {
		t.Fatalf("ProcessPendingUserInput: ran=%v err=%v", ran, err)
	}
	requests := adapter.Requests()
	if len(requests) != 1 {
		t.Fatalf("provider requests = %d, want 1", len(requests))
	}
	requireSingleEnvelope(t, requests[0], "probe", body, filepath.Join(root, "skills", "probe", "SKILL.md"))
}

func TestClientMutation_SkillSelectionSameIDAlteredSelectionConflicts(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	setTestClientMutationActiveTurn(t, sess, "turn_1")
	params := appwire.TurnQueueParams{
		ClientMutationID: "conflicting-skill-selection",
		Input: []appwire.InputItem{
			{Type: "text", Text: "same prose"},
			{Type: "skill", Name: "probe"},
		},
	}
	if _, err := sess.AcceptClientMutationQueue(params); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	params.Input[1].Name = "other"
	_, err := sess.AcceptClientMutationQueue(params)
	if !errors.Is(err, mutationstore.ErrMismatch) {
		t.Fatalf("altered selection error = %v, want mutationstore.ErrMismatch", err)
	}
	snapshot := sess.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 || snapshot.InputQueue[0].Input[1].Name != "probe" {
		t.Fatalf("queue after conflict = %#v, want the original selection only", snapshot.InputQueue)
	}
}

func TestClientMutation_SkillSelectionSurvivesRestartBeforeClaim(t *testing.T) {
	t.Parallel()
	dir := skillFixtureRoot(t)
	markGitRoot(t, dir)
	body := skillSelectionFixtureBody("BODY_612")
	writeSkillMDAndReturn(t, dir, "probe", body)
	mutationID := "skill-selection-restart-before-claim"
	adapter := &agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("done-1", "ok"))
	}}
	sess := newSkillSelectionDiskSession(t, dir, adapter)
	response, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: mutationID,
		Input: []appwire.InputItem{
			{Type: "text", Text: "REQUEST_612"},
			{Type: "skill", Name: "probe"},
		},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	entryID := response.Receipt.QueueEntryIDs[0]
	sess.Close()

	restored := restoreSkillSelectionDiskSession(t, dir, sess.ID(), adapter)
	defer restored.Close()
	if _, ran, err := restored.ProcessPendingUserInput(context.Background(), nil); err != nil || !ran {
		t.Fatalf("ProcessPendingUserInput: ran=%v err=%v", ran, err)
	}
	requireEnvelopeRequest(t, adapter.Requests(), "probe", body, filepath.Join(dir, "skills", "probe", "SKILL.md"))
	assertSelectionObligation(t, restored, entryID+":probe", entryID, mutationID)
	// The user-facing original-input projection survives transcript replay.
	input := findClientMutationTurn(restored, mutationID, schema.TurnUserInput)
	if input == nil || input.SkillState == nil || input.SkillState.Input == nil ||
		!slices.Equal(input.SkillState.Input.Names, []string{"probe"}) ||
		input.SkillState.Input.OriginalText != "REQUEST_612" {
		t.Fatalf("restored input turn = %+v, want the typed selection with original prose", input)
	}
}

func TestClientMutation_SkillSelectionRestartAfterClaimRequeuesSelection(t *testing.T) {
	t.Parallel()
	dir := skillFixtureRoot(t)
	markGitRoot(t, dir)
	body := skillSelectionFixtureBody("BODY_612")
	writeSkillMDAndReturn(t, dir, "probe", body)
	mutationID := "skill-selection-restart-after-claim"
	adapter := &agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("done-1", "ok"))
	}}
	sess := newSkillSelectionDiskSession(t, dir, adapter)
	if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: mutationID,
		Input: []appwire.InputItem{
			{Type: "text", Text: "REQUEST_612"},
			{Type: "skill", Name: "probe"},
		},
	}); err != nil {
		t.Fatalf("AcceptClientMutationQueue: %v", err)
	}
	claimed := sess.popQueueHead()
	if claimed.ClientMutationID != mutationID {
		t.Fatalf("popQueueHead claimed = %#v", claimed)
	}
	sess.Close()

	restored := restoreSkillSelectionDiskSession(t, dir, sess.ID(), adapter)
	defer restored.Close()
	snapshot := restored.clientMutations.Snapshot()
	if len(snapshot.InputQueue) != 1 {
		t.Fatalf("restored queue length = %d, want the requeued claim", len(snapshot.InputQueue))
	}
	want := []appwire.InputItem{
		{Type: "text", Text: "REQUEST_612"},
		{Type: "skill", Name: "probe"},
	}
	if !reflect.DeepEqual(snapshot.InputQueue[0].Input, want) {
		t.Fatalf("requeued input = %#v, want %#v", snapshot.InputQueue[0].Input, want)
	}
	if _, ran, err := restored.ProcessPendingUserInput(context.Background(), nil); err != nil || !ran {
		t.Fatalf("ProcessPendingUserInput: ran=%v err=%v", ran, err)
	}
	requireEnvelopeRequest(t, adapter.Requests(), "probe", body, filepath.Join(dir, "skills", "probe", "SKILL.md"))
}

// writeSkillMDAndReturn writes a selection fixture and returns its source path.
func writeSkillMDAndReturn(t *testing.T, root, name, body string) string {
	t.Helper()
	writeSkillMD(t, root, name, "---\nname: "+name+"\ndescription: fixture\n---\n"+body)
	return filepath.Join(root, "skills", name, "SKILL.md")
}

// fileInputMutation builds the input of one text+file mutation.
func fileInputMutation(text, name string, data []byte, marker string) []appwire.InputItem {
	return []appwire.InputItem{
		{Type: "text", Text: text},
		{Type: "file", Name: name, MediaType: "text/csv", Data: data, Metadata: map[string]string{"marker": marker}},
	}
}

// uploadsEntries returns the uploads directory's entries, creating nothing.
func uploadsEntries(t *testing.T, sess *Session) []os.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(expectedUploadsDir(t, sess))
	if err != nil {
		t.Fatalf("read uploads dir: %v", err)
	}
	return entries
}

// TestClientMutationFileRejectionLeavesNoUploads pins that a mutation refused by
// its preconditions publishes nothing: the staged temp must be gone, and no
// final attachment may exist either.
func TestClientMutationFileRejectionLeavesNoUploads(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	defer s.Close()
	serveSessionWithMutationStore(t, s)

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
	s := newTestSessionForEnvctx(t)
	defer s.Close()
	serveSessionWithMutationStore(t, s)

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
		if strings.HasPrefix(entry.Name(), stagedAttachmentPrefix) {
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
	s := newTestSessionForEnvctx(t)
	defer s.Close()
	serveSessionWithMutationStore(t, s)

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
	fallbackName := attachmentCollisionName("blocked.csv", sha256Hex(data))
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
	s := newTestSessionForEnvctx(t)
	defer s.Close()
	serveSessionWithMutationStore(t, s)

	scratch := sessionScratchDir(t, s)
	uploadsBlocker := filepath.Join(scratch, uploadsSubdir)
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
	s := newTestSessionForEnvctx(t)
	defer s.Close()
	serveSessionWithMutationStore(t, s)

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
	s := newTestSessionForEnvctx(t)
	defer s.Close()
	serveSessionWithMutationStore(t, s)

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
	s := newTestSessionForEnvctx(t)
	defer s.Close()
	serveSessionWithMutationStore(t, s)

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
	s := newTestSessionForEnvctx(t)
	defer s.Close()
	serveSessionWithMutationStore(t, s)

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
	s := newTestSessionForEnvctx(t)
	defer s.Close()
	serveSessionWithMutationStore(t, s)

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

// TestSelectDrainNextActionTreatsFileOnlyQueuedInputAsQueued pins the completed-
// turn drain ladder: a popped entry whose only content is an attachment still
// outranks a pending notification.
func TestSelectDrainNextActionTreatsFileOnlyQueuedInputAsQueued(t *testing.T) {
	t.Parallel()
	action, _ := selectDrainNextAction(drainInputs{
		RanKind:              EntryUserInput,
		QueuedFiles:          1,
		NotificationsPending: true,
	})
	if action != runQueued {
		t.Fatalf("file-only queued input: action = %v, want runQueued", action)
	}
	action, _ = selectDrainNextAction(drainInputs{
		RanKind:              EntryUserInput,
		NotificationsPending: true,
	})
	if action != runNotification {
		t.Fatalf("empty queued input: action = %v, want runNotification", action)
	}
}

// TestTrySteerMessageUnlessSupersededAcceptsFileOnlySteering pins the steering
// enqueue gate: a steer whose content is an attachment is not empty.
func TestTrySteerMessageUnlessSupersededAcceptsFileOnlySteering(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	defer s.Close()
	serveSessionWithMutationStore(t, s)

	ok, err := s.trySteerMessageUnlessSuperseded(steeringMessage{
		Files: []schema.AttachedFile{{Name: "steer.csv", MediaType: "text/csv", Size: 1, Path: "/tmp/steer.csv", Marker: 1}},
	}, ungatedFoldRevision)
	if err != nil {
		t.Fatalf("trySteerMessageUnlessSuperseded: %v", err)
	}
	if !ok {
		t.Fatal("file-only steering was refused as empty")
	}
}

// TestClientMutationProjectionCarriesFileCounts pins the read projection a
// reconnecting client uses: FileCounts is nil while every entry has none, and
// FIFO-aligned with Preview once one entry carries a file.
func TestClientMutationProjectionCarriesFileCounts(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	defer s.Close()
	serveSessionWithMutationStore(t, s)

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

// TestClientMutationStatusEmptyIsNonNil pins the wire shape a reconnecting
// client settles against: a target that knows none of the named mutations
// answers with an empty receipts array, which serializes as [] and never null.
func TestClientMutationStatusEmptyIsNonNil(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	defer s.Close()
	serveSessionWithMutationStore(t, s)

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

// TestClientMutationDrainKeepsFileItemsInPendingInput pins that draining queued
// file attachments into steering keeps a {type:"file"} placeholder for each
// attachment in the pending input, drained entries first, naming its staged
// upload path and content hash without inline bytes. Without it the reconnect
// projection loses the attachment items.
func TestClientMutationDrainKeepsFileItemsInPendingInput(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	defer s.Close()
	serveSessionWithMutationStore(t, s)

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
	// renumbered distinctly across prose references, file items, and durable
	// record.Files while preserving FIFO order and UTF-16 mention offsets
	// (including when a marker grows from 1 digit to 2 digits: 9 -> 10).
	t.Run("colliding markers renumber distinctly and preserve mention offsets", func(t *testing.T) {
		t.Parallel()
		s2 := newTestSessionForEnvctx(t)
		defer s2.Close()
		serveSessionWithMutationStore(t, s2)

		firstText := "Check (attached file 9: report.csv)"
		if _, err := s2.AcceptClientMutationQueue(appwire.TurnQueueParams{
			ClientMutationID: "cm-collide-queued",
			Input: []appwire.InputItem{
				{Type: "text", Text: firstText},
				{Type: "file", Name: "report.csv", MediaType: "text/csv", Data: []byte("first report"), Metadata: map[string]string{"marker": "9"}},
			},
		}); err != nil {
			t.Fatalf("AcceptClientMutationQueue: %v", err)
		}
		secondText := "Compare (attached file 9: report.csv) via /deploy"
		deployOffset := len(utf16.Encode([]rune("Compare (attached file 9: report.csv) via ")))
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
		wantCombinedText := fmt.Sprintf("Check (attached file 9: report.csv)\n\nCompare (attached file %d: report.csv) via /deploy", secondMarker)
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
	s := newTestSessionForEnvctx(t)
	defer s.Close()
	serveSessionWithMutationStore(t, s)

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

// projectedPendingFiles returns the pending projection's {type:"file"} items
// for one mutation, keyed by name, failing when an expected name is absent.
func projectedPendingFiles(t *testing.T, s *Session, clientMutationID string, want ...string) map[string]appwire.InputItem {
	t.Helper()
	_, pending := s.ClientMutationProjection()
	for _, mutation := range pending {
		if mutation.ClientMutationID != clientMutationID {
			continue
		}
		files := make(map[string]appwire.InputItem)
		for _, item := range mutation.Input {
			if item.Type == "file" {
				files[item.Name] = item
			}
		}
		for _, name := range want {
			if _, ok := files[name]; !ok {
				t.Fatalf("pending input carries no %s item: %+v", name, files)
			}
		}
		return files
	}
	t.Fatalf("pending projection = %+v, want %q", pending, clientMutationID)
	return nil
}

// TestClientMutationQueuedFileProjectionCarriesStagedSize pins the pending
// projection a second client reads: the queued file item states the size the
// daemon staged, because the client's own wire input drops size as local
// outbox identity.
func TestClientMutationQueuedFileProjectionCarriesStagedSize(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	defer s.Close()
	serveSessionWithMutationStore(t, s)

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
	s := newTestSessionForEnvctx(t)
	defer s.Close()
	serveSessionWithMutationStore(t, s)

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
	s := newTestSessionForEnvctx(t)
	defer s.Close()
	serveSessionWithMutationStore(t, s)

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
	s := newTestSessionForEnvctx(t)
	defer s.Close()
	serveSessionWithMutationStore(t, s)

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
