package agent

import (
	"context"
	"errors"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// recoveredTurnSession builds the reported flow's durable state: a turn/start
// accepted into a session whose process then died before the turn was ever
// claimed. It returns the restored session (closed by t.Cleanup), the stable id
// of the turn this process inherited, and the client mutation id the dead
// prompt was accepted under.
func recoveredTurnSession(t *testing.T) (restored *Session, inheritedTurnID, deadMutationID string) {
	t.Helper()
	dir := t.TempDir()
	crashed := newQueuePersistTestSession(t, dir)
	id := crashed.ID()
	deadMutationID = "cm-dead-turn"
	started, err := crashed.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: deadMutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: "the prompt that died mid-turn"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart (dead turn): %v", err)
	}
	// The process dies here: the turn/start is durably accepted and names the
	// active turn, but nothing ever ran it.
	crashed.Close()

	restored = restoreQueuePersistTestSession(t, dir, id)
	t.Cleanup(restored.Close)
	if got := restored.admission.RecoveredTurnID(); got != started.Turn.ID {
		t.Fatalf("recoveredTurnID = %q, want the inherited turn %q", got, started.Turn.ID)
	}
	if got := restored.clientMutations.Snapshot().ActiveTurnID; got != started.Turn.ID {
		t.Fatalf("restored ActiveTurnID = %q, want the inherited turn %q", got, started.Turn.ID)
	}
	return restored, started.Turn.ID, deadMutationID
}

// recoveredIncorporatedTurnSession builds the durable state the live mid-turn
// e2e leaves behind: the dead process had CLAIMED the start and INCORPORATED
// its user transcript entry before it was killed with the model round in
// flight. Unlike recoveredTurnSession, the inherited pending execution reads
// "incorporated" after restore and never becomes "claimed" again -- restore
// only resets a CLAIMED start to accepted for the runner to reclaim, and the
// runner's reclaim of an incorporated start leaves the incorporation mark as it
// found it.
func recoveredIncorporatedTurnSession(t *testing.T) (restored *Session, inheritedTurnID, deadMutationID string) {
	t.Helper()
	dir := t.TempDir()
	crashed := newQueuePersistTestSession(t, dir)
	id := crashed.ID()
	deadMutationID = "cm-dead-turn"
	started, err := crashed.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: deadMutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: "the prompt that died mid-turn"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart (dead turn): %v", err)
	}
	claimed, ok, err := crashed.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim the dead turn: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	if claimed.StableTurnID != started.Turn.ID {
		t.Fatalf("claim = %q, want the dead turn %q", claimed.StableTurnID, started.Turn.ID)
	}
	// The user input turn is written to the transcript and its store mark set
	// before the model round, so a kill during the round leaves the execution
	// incorporated.
	if err := crashed.markClaimedUserTranscriptIncorporated(deadMutationID); err != nil {
		t.Fatalf("mark the dead turn incorporated: %v", err)
	}
	crashed.Close()

	restored = restoreQueuePersistTestSession(t, dir, id)
	t.Cleanup(restored.Close)
	if got := restored.admission.RecoveredTurnID(); got != started.Turn.ID {
		t.Fatalf("recoveredTurnID = %q, want the inherited turn %q", got, started.Turn.ID)
	}
	return restored, started.Turn.ID, deadMutationID
}

func isClientMutationConflict(err error) bool {
	var wire appwire.WireError
	return errors.As(err, &wire) && wire.Code == appwire.CodeConflict
}

func acceptFollowUp(t *testing.T, s *Session, id, text string) appwire.TurnStartResponse {
	t.Helper()
	response, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: id,
		Input:            []appwire.InputItem{{Type: "text", Text: text}},
	})
	if err != nil {
		t.Fatalf("turn/start behind the recovered turn was refused: %v", err)
	}
	return response
}

// TestClaimOrdersALegacyInheritedTurnBeforeTheFollowUp keeps the rule the
// inherited priority exists for: an inherited turn whose id is a legacy
// "turn_11" spelling carries no reserved sequence to compare, so only the
// explicit priority orders it ahead of a follow-up admitted behind it.
func TestClaimOrdersALegacyInheritedTurnBeforeTheFollowUp(t *testing.T) {
	t.Parallel()
	restored, _, deadMutationID := recoveredTurnSession(t)

	const legacy = "turn_11"
	if err := restored.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		pending := snapshot.PendingExecutions[deadMutationID]
		pending.TurnID = legacy
		snapshot.PendingExecutions[deadMutationID] = pending
		record := snapshot.Journal[deadMutationID]
		record.StableTurnID = legacy
		snapshot.Journal[deadMutationID] = record
		snapshot.ActiveTurnID = legacy
		return nil
	}); err != nil {
		t.Fatalf("rewrite the inherited turn id: %v", err)
	}
	restored.admission.SetRecoveredTurnID(legacy)

	// The follow-up is admitted while the inherited turn is claimed, and the
	// inherited claim is then handed back -- the state the recovered give-back
	// leaves -- so both starts are claimable together.
	if _, ok, err := restored.claimClientMutationStart(); err != nil || !ok {
		t.Fatalf("claim the legacy inherited turn: ok=%v err=%v", ok, err)
	}
	acceptFollowUp(t, restored, "cm-follow-up", "the follow-up")
	if err := restored.returnClaimedClientMutationStart(deadMutationID); err != nil {
		t.Fatalf("hand the legacy inherited claim back: %v", err)
	}

	claimed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	if claimed.StableTurnID != legacy {
		t.Fatalf("claim = %q, want the legacy inherited turn %q first", claimed.StableTurnID, legacy)
	}
}

// TestClaimOrdersTheOlderFollowUpWhenANewerOneIsCapturedAsInherited pins the
// crash the unconditional inherited priority caused. Once the recovered turn
// completes, the accept side names the slot only when it is FREE, so a NEWER
// follow-up can hold the freed slot while an OLDER follow-up is still pending
// accepted. If the process dies before the claim re-names the slot, restore
// captures that NEWER turn as the inherited one. Prioritising the inherited turn
// unconditionally then runs the newer prompt before the older one -- the very
// out-of-order replay this ordering exists to prevent. Sequence order already
// puts a genuinely inherited turn first (it was reserved earlier), so the
// priority must apply only when the inherited id has no sequence to compare.
func TestClaimOrdersTheOlderFollowUpWhenANewerOneIsCapturedAsInherited(t *testing.T) {
	t.Parallel()
	restored, _, deadMutationID := recoveredTurnSession(t)

	if _, ok, err := restored.claimClientMutationStart(); err != nil || !ok {
		t.Fatalf("claim the inherited turn: ok=%v err=%v", ok, err)
	}
	older := acceptFollowUp(t, restored, "cm-follow-up-older", "the older follow-up")
	newer := acceptFollowUp(t, restored, "cm-follow-up-newer", "the newer follow-up")
	if older.Turn.ID == newer.Turn.ID {
		t.Fatalf("fixture: both follow-ups have turn id %q", older.Turn.ID)
	}

	// The recovered turn finished and released the slot; a crash before the claim
	// re-named it left the NEWER follow-up holding the slot, so restore captures
	// it as the inherited turn.
	if err := restored.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		delete(snapshot.PendingExecutions, deadMutationID)
		delete(snapshot.Journal, deadMutationID)
		snapshot.ActiveTurnID = newer.Turn.ID
		return nil
	}); err != nil {
		t.Fatalf("model the crash capture: %v", err)
	}
	restored.admission.SetRecoveredTurnID(newer.Turn.ID)

	claimed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	if claimed.StableTurnID != older.Turn.ID {
		t.Fatalf("claim = %q, want the OLDER follow-up %q before the newer %q captured as inherited",
			claimed.StableTurnID, older.Turn.ID, newer.Turn.ID)
	}
}

// TestRunnableNamesTheIncorporatedQueueTurnTheClaimTakesWhenAStartIsAlsoClaimable
// pins the runnable predicate to the claim path's precedence. With a claimable
// start AND an incorporated queue turn that owns the active slot, the claim
// path resumes the queue turn first; a predicate that answered from the map's
// iteration order could name a different turn, arming cancellation for a turn
// the claim does not take.
func TestRunnableNamesTheIncorporatedQueueTurnTheClaimTakesWhenAStartIsAlsoClaimable(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	t.Cleanup(sess.Close)

	// A queue entry the transcript already holds: queued, claimed through the
	// queue path, then marked incorporated -- the queue branch's qualifying shape.
	queueOneMutation(t, sess, "cm-incorporated-queue", "a queued message")
	// A claimable start.
	started, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-pending-start",
		Input:            []appwire.InputItem{{Type: "text", Text: "the pending start"}},
	})
	if err != nil {
		t.Fatalf("accept the start: %v", err)
	}
	queued, refusal := sess.popQueueHeadRefusingPoison()
	if refusal != nil || queued.ClientMutationID != "cm-incorporated-queue" {
		t.Fatalf("claim the queued message: queued=%#v refusal=%v", queued, refusal)
	}
	queueTurnID := queued.StableTurnID
	if queueTurnID == "" {
		t.Fatal("fixture: the claimed queued message has no stable turn id")
	}
	if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		pending := snapshot.PendingExecutions["cm-incorporated-queue"]
		pending.ExecutionState = "incorporated"
		snapshot.PendingExecutions["cm-incorporated-queue"] = pending
		record := snapshot.Journal["cm-incorporated-queue"]
		record.ExecutionState = "incorporated"
		snapshot.Journal["cm-incorporated-queue"] = record
		snapshot.ActiveTurnID = queueTurnID
		return nil
	}); err != nil {
		t.Fatalf("mark the queued mutation incorporated: %v", err)
	}
	startTurnID := started.Turn.ID

	named, runnable := sess.runnableClientMutationStartTurnID()
	if !runnable {
		t.Fatal("the incorporated queue turn was not reported runnable")
	}
	if named != queueTurnID {
		t.Fatalf("runnable named %q, want the incorporated queue turn %q that owns the active slot, not the start %q", named, queueTurnID, startTurnID)
	}

	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	if claimed.StableTurnID != named {
		t.Fatalf("the claim took %q but the runnable predicate named %q", claimed.StableTurnID, named)
	}
	if claimed.StableTurnID != queueTurnID {
		t.Fatalf("claim = %q, want the incorporated queue turn %q the predicate named", claimed.StableTurnID, queueTurnID)
	}
}

// TestAcceptBehindRecoveredTurnBeforeItIsClaimed covers the window in which the
// inherited turn is only accepted: restore resets a claimed start so that the
// runner can reclaim it. A follow-up is admitted there like any other, takes
// neither the slot nor the place of the inherited turn, and runs after it.
func TestAcceptBehindRecoveredTurnBeforeItIsClaimed(t *testing.T) {
	t.Parallel()
	restored, inheritedTurnID, deadMutationID := recoveredTurnSession(t)

	pending := restored.clientMutations.Snapshot().PendingExecutions[deadMutationID]
	if pending.ExecutionState != "accepted" {
		t.Fatalf("inherited pending state = %q, want it merely accepted before any claim", pending.ExecutionState)
	}
	response := acceptFollowUp(t, restored, "cm-follow-up", "the follow-up")
	if response.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("receipt disposition = %q, want applied", response.Receipt.Disposition)
	}
	if got := restored.clientMutations.Snapshot().ActiveTurnID; got != inheritedTurnID {
		t.Fatalf("ActiveTurnID after the follow-up = %q, want the inherited turn %q untouched", got, inheritedTurnID)
	}

	for _, want := range []string{inheritedTurnID, response.Turn.ID} {
		claimed, ok, err := restored.claimClientMutationStart()
		if err != nil || !ok || claimed.StableTurnID != want {
			t.Fatalf("claim = %q ok=%v err=%v, want %q", claimed.StableTurnID, ok, err, want)
		}
	}
}

// TestAcceptBehindRecoveredTurnAdmittedOnceItRuns covers the durable state the
// live mid-turn e2e leaves: an INCORPORATED inherited start is already running,
// and the follow-up is admitted behind it.
func TestAcceptBehindRecoveredTurnAdmittedOnceItRuns(t *testing.T) {
	t.Parallel()
	restored, inheritedTurnID, deadMutationID := recoveredIncorporatedTurnSession(t)

	pending := restored.clientMutations.Snapshot().PendingExecutions[deadMutationID]
	if pending.ExecutionState != "incorporated" {
		t.Fatalf("inherited pending state = %q, want incorporated", pending.ExecutionState)
	}
	response := acceptFollowUp(t, restored, "cm-new-prompt", "the prompt sent after the crash")
	if response.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("receipt disposition = %q, want applied", response.Receipt.Disposition)
	}
	if got := restored.clientMutations.Snapshot().ActiveTurnID; got != inheritedTurnID {
		t.Fatalf("ActiveTurnID after the follow-up was admitted = %q, want the inherited running turn %q", got, inheritedTurnID)
	}
}

// TestAcceptBehindRecoveredTurnKeepsTheRunningName pins the ownership rule: an
// accepted follow-up does NOT rename the active slot. The slot names the turn
// that is RUNNING, so repointing it at an accepted-but-unrun follow-up would
// aim a Stop at the wrong turn. The follow-up names the slot when it is CLAIMED
// instead.
func TestAcceptBehindRecoveredTurnKeepsTheRunningName(t *testing.T) {
	t.Parallel()
	restored, inheritedTurnID, _ := recoveredTurnSession(t)
	if _, ok, err := restored.claimClientMutationStart(); err != nil || !ok {
		t.Fatalf("claim the inherited turn: ok=%v err=%v", ok, err)
	}
	response := acceptFollowUp(t, restored, "cm-follow-up", "the follow-up")
	if response.Turn.ID == inheritedTurnID {
		t.Fatalf("the follow-up reused the inherited turn id %q", inheritedTurnID)
	}
	if got := restored.clientMutations.Snapshot().ActiveTurnID; got != inheritedTurnID {
		t.Fatalf("ActiveTurnID after accepting the follow-up = %q, want the inherited running turn %q", got, inheritedTurnID)
	}
}

// TestClaimBehindRecoveredTurnTakesTheInheritedTurnFirstThenTheFollowUp pins
// FIFO claim order. Ranging over a Go map has no ordering guarantee, so the
// inherited turn and the follow-up admitted behind it were claimable in
// arbitrary order and the serve loop runs whatever it claims. The reserved turn
// sequence is the order the user spoke: the inherited turn was reserved before
// the crash, so it is claimed first and the follow-up runs after it.
func TestClaimBehindRecoveredTurnTakesTheInheritedTurnFirstThenTheFollowUp(t *testing.T) {
	t.Parallel()
	restored, inheritedTurnID, _ := recoveredTurnSession(t)

	first, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("first claim: claimed=%#v ok=%v err=%v", first, ok, err)
	}
	if first.StableTurnID != inheritedTurnID {
		t.Fatalf("first claim = %q, want the inherited turn %q claimed first", first.StableTurnID, inheritedTurnID)
	}

	response := acceptFollowUp(t, restored, "cm-follow-up", "the follow-up")
	followUpTurnID := response.Turn.ID

	second, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("second claim: claimed=%#v ok=%v err=%v", second, ok, err)
	}
	if second.StableTurnID != followUpTurnID {
		t.Fatalf("second claim = %q, want the follow-up %q claimed next", second.StableTurnID, followUpTurnID)
	}
}

// TestClaimAfterRecoveredTurnReleasedNamesTheClaimedTurnActive pins the claim's
// authority over the slot when a free-slot grab races it.
//
// Accept names the slot only when it is free, so once the recovered turn
// settles and clears the slot, a NEW follow-up can be accepted into it and name
// the slot before the serve loop claims the OLDEST pending start. The claim
// must re-name the slot for the turn it is about to run, or a Stop fences the
// free-slot grab -- dropping its prompt -- while the turn actually running is
// never stopped.
func TestClaimAfterRecoveredTurnReleasedNamesTheClaimedTurnActive(t *testing.T) {
	t.Parallel()
	restored, _, deadMutationID := recoveredTurnSession(t)

	// The inherited turn runs and the older follow-up is admitted behind it, so
	// it does NOT take the slot.
	if _, ok, err := restored.claimClientMutationStart(); err != nil || !ok {
		t.Fatalf("claim the inherited turn: ok=%v err=%v", ok, err)
	}
	olderResponse := acceptFollowUp(t, restored, "cm-older-follow-up", "the older follow-up")
	olderTurnID := olderResponse.Turn.ID

	// The inherited turn settles through the ordinary path, releasing the slot.
	if err := restored.markClaimedUserTranscriptIncorporated(deadMutationID); err != nil {
		t.Fatalf("mark inherited turn incorporated: %v", err)
	}
	if err := restored.completeClientMutationTurn(deadMutationID); err != nil {
		t.Fatalf("complete inherited turn: %v", err)
	}
	if got := restored.clientMutations.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("ActiveTurnID after the inherited turn settled = %q, want the slot released", got)
	}

	// The newer follow-up is accepted into the now-free slot and the accept-side
	// rule names it.
	newerResponse := acceptFollowUp(t, restored, "cm-newer-follow-up", "the newer follow-up")
	newerTurnID := newerResponse.Turn.ID
	if got := restored.clientMutations.Snapshot().ActiveTurnID; got != newerTurnID {
		t.Fatalf("ActiveTurnID after the free-slot grab = %q, want %q", got, newerTurnID)
	}

	// The claim takes the OLDEST pending start and is authoritative about the
	// slot: it re-names it for the turn about to run.
	claimed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim the older follow-up: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	if claimed.StableTurnID != olderTurnID {
		t.Fatalf("claim = %q, want the OLDEST pending start %q", claimed.StableTurnID, olderTurnID)
	}
	if got := restored.clientMutations.Snapshot().ActiveTurnID; got != olderTurnID {
		t.Fatalf("ActiveTurnID after the claim = %q, want the claimed turn %q (the free-slot grab named %q)",
			got, olderTurnID, newerTurnID)
	}

	// A Stop now fences the turn that is actually running.
	interrupt, err := restored.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "cm-stop",
	}, func() {})
	if err != nil {
		t.Fatalf("interrupt after the claim: %v", err)
	}
	if interrupt.Receipt.TurnID != olderTurnID {
		t.Fatalf("Stop fenced %q, want the claimed running turn %q", interrupt.Receipt.TurnID, olderTurnID)
	}
	snapshot := restored.clientMutations.Snapshot()
	if record := snapshot.Journal["cm-older-follow-up"]; record.ExecutionState != "interrupted" {
		t.Fatalf("older follow-up after the Stop = %#v, want it interrupted", record)
	}
	if newer, ok := snapshot.PendingExecutions["cm-newer-follow-up"]; !ok || newer.ExecutionState != "accepted" {
		t.Fatalf("newer follow-up after the Stop = %#v ok=%v, want it still accepted", newer, ok)
	}
}

// TestInterruptWhileRecoveredTurnRunsFencesTheInheritedTurn pins the Stop
// target: the accepted follow-up must not steal the Stop from the running
// inherited turn. The interrupt names no turn; it fences whatever the durable
// slot names. If accepting the follow-up renamed the slot, a Stop would fence
// the follow-up -- cancelling the running turn while marking the user's
// brand-new pending start interrupted and clearing the slot, silently dropping
// the prompt they just sent.
func TestInterruptWhileRecoveredTurnRunsFencesTheInheritedTurn(t *testing.T) {
	t.Parallel()
	restored, inheritedTurnID, _ := recoveredTurnSession(t)

	if _, ok, err := restored.claimClientMutationStart(); err != nil || !ok {
		t.Fatalf("claim the inherited turn: ok=%v err=%v", ok, err)
	}
	followUpResponse := acceptFollowUp(t, restored, "cm-follow-up", "the follow-up")
	followUpTurnID := followUpResponse.Turn.ID

	cancels := 0
	interrupt, err := restored.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "cm-stop",
	}, func() { cancels++ })
	if err != nil {
		t.Fatalf("interrupt while the inherited turn runs: %v", err)
	}
	if cancels != 1 {
		t.Fatalf("interrupt cancelled %d times, want 1", cancels)
	}
	if interrupt.Receipt.TurnID != inheritedTurnID {
		t.Fatalf("Stop fenced %q, want the inherited running turn %q (the follow-up is %q)",
			interrupt.Receipt.TurnID, inheritedTurnID, followUpTurnID)
	}
	snapshot := restored.clientMutations.Snapshot()
	if record := snapshot.Journal["cm-dead-turn"]; record.ExecutionState != "interrupted" {
		t.Fatalf("inherited turn record after the Stop = %#v, want it interrupted", record)
	}
	if _, still := snapshot.PendingExecutions["cm-dead-turn"]; still {
		t.Fatal("the interrupted inherited turn remained a pending execution")
	}
	followUp, ok := snapshot.PendingExecutions["cm-follow-up"]
	if !ok || followUp.ExecutionState != "accepted" {
		t.Fatalf("follow-up pending after the Stop = %#v ok=%v, want it still accepted", followUp, ok)
	}
	if record := snapshot.Journal["cm-follow-up"]; record.ExecutionState == "interrupted" ||
		record.OperationState == mutationstore.OperationTerminal {
		t.Fatalf("the Stop retired the follow-up's pending start: %#v", record)
	}
}

// TestClaimDuringInterruptFenceLeavesTheFollowUpPending is the race the review
// found: a Stop that lands between the claim's armed callback and the claim
// itself.
//
// An interrupt fence names the turn a Stop is ending and is finalized against
// that turn alone. A start claim that slips in behind the fence would take the
// follow-up admitted behind the fenced turn: the Stop's cancellation unwinds
// the fenced turn, finalization never reaches the follow-up, and the claimed
// start is left with no runner to run it and no interrupt to release it. The
// claim refuses while the fence exists, and the follow-up stays pending until
// the fence is finalized -- and is claimable the moment it clears.
func TestClaimDuringInterruptFenceLeavesTheFollowUpPending(t *testing.T) {
	t.Parallel()
	restored, inheritedTurnID, _ := recoveredTurnSession(t)

	if _, ok, err := restored.claimClientMutationStart(); err != nil || !ok {
		t.Fatalf("claim the inherited turn: ok=%v err=%v", ok, err)
	}
	followUpResponse := acceptFollowUp(t, restored, "cm-follow-up", "the follow-up")
	followUpTurnID := followUpResponse.Turn.ID

	// The Stop races this claim. Its fence is durable -- set by the accept below
	// -- while the claim is already in flight, and it finalizes only after the
	// claim has run. cancelAndWait is what holds it open, and the hook is the
	// claim's OWN armed callback, so the fence is provably set in the window
	// between that callback and the claim's serializer.
	fenceSet := make(chan struct{})
	releaseCancel := make(chan struct{})
	stopDone := make(chan error, 1)
	var claimOnce sync.Once
	restored.cfg.testOnly.clientMutationStartClaiming = func() {
		claimOnce.Do(func() {
			go func() {
				_, stopErr := restored.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
					ClientMutationID: "cm-stop",
				}, func() {
					close(fenceSet)
					<-releaseCancel
				})
				stopDone <- stopErr
			}()
			<-fenceSet
		})
	}

	claimed, ok, err := restored.claimClientMutationStart()
	if err != nil {
		t.Fatalf("claim during the interrupt fence: %v", err)
	}
	if ok {
		t.Fatalf("claim during the interrupt fence claimed %q, want nothing claimed", claimed.StableTurnID)
	}

	snapshot := restored.clientMutations.Snapshot()
	if snapshot.InterruptFence == nil {
		t.Fatal("the fence was not set when the claim ran; the race was not reached")
	}
	followUp, ok := snapshot.PendingExecutions["cm-follow-up"]
	if !ok || followUp.ExecutionState != "accepted" {
		t.Fatalf("follow-up during the fence = %#v ok=%v, want it still accepted and unclaimed", followUp, ok)
	}
	if got := snapshot.ActiveTurnID; got != inheritedTurnID {
		t.Fatalf("ActiveTurnID during the fence = %q, want the fenced turn %q still running", got, inheritedTurnID)
	}

	// The Stop finalizes. It retires the fenced turn alone, so the follow-up is
	// still there, still accepted, and claimable the moment the fence is gone.
	close(releaseCancel)
	if err := <-stopDone; err != nil {
		t.Fatalf("interrupt: %v", err)
	}
	snapshot = restored.clientMutations.Snapshot()
	if snapshot.InterruptFence != nil {
		t.Fatalf("fence after the Stop finalized = %#v, want nil", snapshot.InterruptFence)
	}
	followUp, ok = snapshot.PendingExecutions["cm-follow-up"]
	if !ok || followUp.ExecutionState != "accepted" {
		t.Fatalf("follow-up after the fence finalized = %#v ok=%v, want it still accepted", followUp, ok)
	}

	claimed, ok, err = restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim after the fence finalized: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	if claimed.StableTurnID != followUpTurnID {
		t.Fatalf("claim after the fence finalized = %q, want the follow-up %q", claimed.StableTurnID, followUpTurnID)
	}
	if got := restored.clientMutations.Snapshot().ActiveTurnID; got != followUpTurnID {
		t.Fatalf("ActiveTurnID after the follow-up is claimed = %q, want %q", got, followUpTurnID)
	}
}

// TestClearedInterruptFenceWakesThePendingFollowUp pins the fix for the
// stranding the fence guard trades for. The claim path refuses every start
// while a fence exists, so a follow-up admitted behind the recovered turn waits
// for the fence to clear -- and nothing else wakes the start path: the Stop
// parked the queue and the steering wake only serves steering. Without an
// explicit start wake the follow-up is accepted and never runs.
func TestClearedInterruptFenceWakesThePendingFollowUp(t *testing.T) {
	t.Parallel()
	restored, _, _ := recoveredTurnSession(t)

	if _, ok, err := restored.claimClientMutationStart(); err != nil || !ok {
		t.Fatalf("claim the inherited turn: ok=%v err=%v", ok, err)
	}
	followUpResponse := acceptFollowUp(t, restored, "cm-follow-up", "the follow-up")
	followUpTurnID := followUpResponse.Turn.ID

	woke := make(chan struct{}, 8)
	restored.SetClientMutationStartWakeFunc(func() {
		select {
		case woke <- struct{}{}:
		default:
		}
	})
	// Installing the wake fires it once if a start is already runnable; drain
	// that so the signal below can only be the fence clearing.
drain:
	for {
		select {
		case <-woke:
		default:
			break drain
		}
	}

	if _, err := restored.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "cm-stop",
	}, func() {}); err != nil {
		t.Fatalf("interrupt while the follow-up waits: %v", err)
	}

	select {
	case <-woke:
	default:
		t.Fatal("clearing the interrupt fence did not wake the pending follow-up start")
	}

	claimed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim after the fence cleared: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	if claimed.StableTurnID != followUpTurnID {
		t.Fatalf("claim after the fence cleared = %q, want the follow-up %q", claimed.StableTurnID, followUpTurnID)
	}
}

// TestInterruptFenceHoldsTheFollowUpOutOfTheRunnableCheck pins the runnable
// predicate to the claim guard it feeds. The claim path refuses EVERY start
// while an interrupt fence exists, so the runnable check must report the same
// thing. The old check skipped only a pending start whose turn id equalled the
// fence's ExpectedTurnID -- the fenced turn -- so a follow-up admitted behind
// the running recovered turn still read as runnable: ProcessClientMutationStart
// armed cancellation for it, the claim then refused it, and the runner was
// cleared, a spurious arm/clear on every wake. hasRunnableClientMutationStart
// also feeds sessionWorkPending and WireState, so the session read as processing
// while the fence blocked its only pending work.
//
// The fence here names the RUNNING inherited turn, which is exactly the case the
// equality-only check let through: the follow-up's id differs from
// ExpectedTurnID, so it was reported runnable under the fence.
func TestInterruptFenceHoldsTheFollowUpOutOfTheRunnableCheck(t *testing.T) {
	t.Parallel()
	restored, inheritedTurnID, _ := recoveredTurnSession(t)

	if _, ok, err := restored.claimClientMutationStart(); err != nil || !ok {
		t.Fatalf("claim the inherited turn: ok=%v err=%v", ok, err)
	}
	followUpResponse := acceptFollowUp(t, restored, "cm-follow-up", "the follow-up")
	followUpTurnID := followUpResponse.Turn.ID

	if id, runnable := restored.runnableClientMutationStartTurnID(); !runnable || id != followUpTurnID {
		t.Fatalf("before the fence: runnable=(%q,%v), want the follow-up %q runnable", id, runnable, followUpTurnID)
	}

	// A Stop fences the inherited turn, which is still running. The follow-up is
	// a different turn, so the fence does not name it.
	if err := restored.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.InterruptFence = &mutationstore.InterruptFence{
			ClientMutationID: "cm-stop",
			ExpectedTurnID:   inheritedTurnID,
		}
		return nil
	}); err != nil {
		t.Fatalf("arm interrupt fence: %v", err)
	}

	if id, runnable := restored.runnableClientMutationStartTurnID(); runnable {
		t.Fatalf("under the fence: runnable=(%q,%v), want no start runnable while the fence exists", id, runnable)
	}
	if restored.hasRunnableClientMutationStart() {
		t.Fatal("hasRunnableClientMutationStart reported work while the fence blocks the only pending start")
	}

	disarmTestInterruptFence(t, restored)

	if id, runnable := restored.runnableClientMutationStartTurnID(); !runnable || id != followUpTurnID {
		t.Fatalf("after the fence cleared: runnable=(%q,%v), want the follow-up %q runnable", id, runnable, followUpTurnID)
	}
	if !restored.hasRunnableClientMutationStart() {
		t.Fatal("hasRunnableClientMutationStart did not report the follow-up runnable after the fence cleared")
	}
}

// TestRunnableStartNamesTheOldestReservedFollowUpLikeTheClaim pins the runnable
// predicate to the claim path's order. Two follow-ups are admitted behind the
// recovered turn, so PendingExecutions holds two claimable starts; ranging that
// map gives no order, so a predicate that returned whichever start it reached
// first could name a different turn than the claim path -- which deliberately
// claims the oldest reserved turn -- and cancellation would be armed for the
// wrong turn. The predicate must name exactly the turn the claim takes.
func TestRunnableStartNamesTheOldestReservedFollowUpLikeTheClaim(t *testing.T) {
	t.Parallel()
	restored, _, _ := recoveredTurnSession(t)

	if _, ok, err := restored.claimClientMutationStart(); err != nil || !ok {
		t.Fatalf("claim the inherited turn: ok=%v err=%v", ok, err)
	}
	// The two follow-ups are admitted in this order, and each reserve is minted
	// monotonically from snapshot.NextTurnSequence, so the first is the OLDER of
	// the two -- the one the claim path must take.
	oldest := acceptFollowUp(t, restored, "cm-follow-up-oldest", "the older follow-up")
	newer := acceptFollowUp(t, restored, "cm-follow-up-newer", "the newer follow-up")
	if oldest.Turn.ID == newer.Turn.ID {
		t.Fatalf("the two follow-ups share a turn id %q", oldest.Turn.ID)
	}

	runnableID, runnable := restored.runnableClientMutationStartTurnID()
	if !runnable {
		t.Fatal("the admitted follow-ups are not runnable")
	}
	if runnableID != oldest.Turn.ID {
		t.Fatalf("runnable start = %q, want the oldest reserved follow-up %q (the newer is %q)",
			runnableID, oldest.Turn.ID, newer.Turn.ID)
	}

	claimed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim the follow-up: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	if claimed.StableTurnID != runnableID {
		t.Fatalf("claim took %q but the runnable check named %q", claimed.StableTurnID, runnableID)
	}
	if claimed.StableTurnID != oldest.Turn.ID {
		t.Fatalf("claim took %q, want the oldest reserved follow-up %q", claimed.StableTurnID, oldest.Turn.ID)
	}
}

// TestFailedRecoveredTurnGivesItsClaimBackSoTheFollowUpCannotJumpAhead pins the
// fix for the failure path the review found. A follow-up can be admitted while
// the recovered turn is claimed, but if that turn's run then
// fails BEFORE its prompt is recorded -- a failure that is not a transcript
// refusal -- ProcessClientMutationStart would leave it claimed. The claim
// selection offers only accepted/incorporated starts, so the recovered turn
// would be skipped, the follow-up would be claimed next, and ActiveTurnID would
// move off the recovered turn; restart recovery would then replay the recovered
// turn after the newer prompt. The recovered turn's claim is handed back
// instead, so it is claimed again before the follow-up.
func TestFailedRecoveredTurnGivesItsClaimBackSoTheFollowUpCannotJumpAhead(t *testing.T) {
	t.Parallel()
	restored, inheritedTurnID, deadMutationID := recoveredTurnSession(t)

	// The follow-up arrives once the recovered turn is claimed. The announce seam
	// is that instant -- the claim has committed and the turn is about to run.
	var followUp appwire.TurnStartResponse
	var announceOnce sync.Once
	restored.cfg.testOnly.clientMutationStartAnnounced = func() {
		announceOnce.Do(func() {
			followUp = acceptFollowUp(t, restored, "cm-follow-up", "the follow-up")
		})
	}
	restored.cfg.testOnly.failTurnBeforeRecording = func() error { return errors.New("pre-turn failure") }
	_, processed, runErr := restored.ProcessClientMutationStart(t.Context(), func(string, ClientMutationStartPhase) {})
	if runErr == nil {
		t.Fatal("the recovered turn's run did not fail")
	}
	if !processed {
		t.Fatalf("the recovered turn was never claimed: processed=%v err=%v", processed, runErr)
	}
	if followUp.Turn.ID == "" {
		t.Fatal("the follow-up was not admitted behind the claimed recovered turn; the scenario was not reached")
	}

	// The claim is back as accepted: left claimed instead, the follow-up
	// admitted behind it is claimed next and ActiveTurnID moves off the
	// recovered turn, which restart recovery then replays out of order.
	if got := restored.clientMutations.Snapshot().PendingExecutions[deadMutationID].ExecutionState; got != "accepted" {
		t.Fatalf("recovered pending after its prompt failed to record = %q, want it handed back as accepted; left claimed, the follow-up %q is claimed first", got, followUp.Turn.ID)
	}
	// The slot still names the recovered turn, and a later prompt waits behind
	// it too.
	if got := restored.clientMutations.Snapshot().ActiveTurnID; got != inheritedTurnID {
		t.Fatalf("ActiveTurnID after the failed recovered turn = %q, want the recovered turn %q", got, inheritedTurnID)
	}
	acceptFollowUp(t, restored, "cm-later", "another prompt")

	// The recovered-first ordering re-claims the recovered turn, not the
	// follow-up admitted behind it.
	claimed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim after the failed recovered turn: ok=%v err=%v", ok, err)
	}
	if claimed.StableTurnID != inheritedTurnID {
		t.Fatalf("claim after the failed recovered turn = %q, want the recovered turn %q before the follow-up %q",
			claimed.StableTurnID, inheritedTurnID, followUp.Turn.ID)
	}
}

// TestTranscriptRefusalDoesNotSpendTheRecoveredOneShotRetry pins the case the
// pre-existing give-back owns. When the recovered turn's run fails as a
// transcript refusal, that give-back returns the claim; the recovered-turn
// branch must not then spend its one retry on the same, already-returned claim.
// Spending it would leave the recovered turn with no in-process retry left for a
// later genuine pre-incorporation failure, which is the retry the bound allows.
//
// The transcript refusal is delivered through the run seam (the writer is not
// actually broken), so the session can still run the turn again afterwards.
func TestTranscriptRefusalDoesNotSpendTheRecoveredOneShotRetry(t *testing.T) {
	t.Parallel()
	restored, _, deadMutationID := recoveredTurnSession(t)

	var refusal error
	refusal = transcript.ErrWriterClosed
	restored.cfg.testOnly.failTurnBeforeRecording = func() error { return refusal }

	// First failure: a transcript refusal. The pre-existing give-back returns the
	// claim; the recovered branch must leave the one-shot unspent.
	if _, processed, runErr := restored.ProcessClientMutationStart(t.Context(), func(string, ClientMutationStartPhase) {}); runErr == nil || !processed {
		t.Fatalf("the transcript refusal run: processed=%v err=%v", processed, runErr)
	}
	if restored.admission.RecoveredTurnClaimReturned() {
		t.Fatal("a transcript refusal spent the recovered turn's one-shot retry on an already-returned claim")
	}
	if got := restored.clientMutations.Snapshot().PendingExecutions[deadMutationID].ExecutionState; got != "accepted" {
		t.Fatalf("recovered pending after the transcript refusal = %q, want the pre-existing give-back to have returned it", got)
	}

	// The retry is still available: a later genuine pre-incorporation failure of
	// the same turn hands the claim back and only then spends the one-shot.
	refusal = errors.New("pre-turn failure")
	if _, processed, runErr := restored.ProcessClientMutationStart(t.Context(), func(string, ClientMutationStartPhase) {}); runErr == nil || !processed {
		t.Fatalf("the genuine failure run: processed=%v err=%v", processed, runErr)
	}
	if !restored.admission.RecoveredTurnClaimReturned() {
		t.Fatal("the genuine pre-incorporation failure did not use the retry the transcript refusal left unspent")
	}
	if got := restored.clientMutations.Snapshot().PendingExecutions[deadMutationID].ExecutionState; got != "accepted" {
		t.Fatalf("recovered pending after the genuine failure = %q, want it handed back as accepted", got)
	}
}

// TestAGiveBackTheDiskRefusesStillHolds pins that the store write returning the
// claim need not succeed: the recovered turn is accepted again in memory, so it
// still runs ahead of a follow-up admitted behind it, and the one retry is
// spent like any other.
//
// The store fault is armed at the announce seam -- after the claim committed and
// before the run -- so the give-back's own write is the next store mutation.
func TestAGiveBackTheDiskRefusesStillHolds(t *testing.T) {
	t.Parallel()
	restored, inheritedTurnID, deadMutationID := recoveredTurnSession(t)

	var announceOnce sync.Once
	restored.cfg.testOnly.clientMutationStartAnnounced = func() {
		announceOnce.Do(func() {
			acceptFollowUp(t, restored, "cm-follow-up", "the follow-up")
			restored.clientMutations.Faults.BeforeEffectSnapshotRename = func() error {
				restored.clientMutations.Faults.BeforeEffectSnapshotRename = nil
				return errors.New("store write failed")
			}
		})
	}
	restored.cfg.testOnly.failTurnBeforeRecording = func() error { return errors.New("pre-turn failure") }

	_, processed, runErr := restored.ProcessClientMutationStart(t.Context(), func(string, ClientMutationStartPhase) {})
	if runErr == nil || !processed {
		t.Fatalf("the recovered turn's run: processed=%v err=%v, want the claim committed and the run failed", processed, runErr)
	}
	if !restored.admission.RecoveredTurnClaimReturned() {
		t.Fatal("the give-back did not spend the one-shot retry")
	}
	if got := restored.clientMutations.Snapshot().PendingExecutions[deadMutationID].ExecutionState; got != "accepted" {
		t.Fatalf("recovered pending after the give-back = %q, want it handed back as accepted", got)
	}
	claimed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim after the give-back: ok=%v err=%v", ok, err)
	}
	if claimed.StableTurnID != inheritedTurnID {
		t.Fatalf("claim after the give-back = %q, want the recovered turn %q ahead of the follow-up", claimed.StableTurnID, inheritedTurnID)
	}
}

// TestRecordedRecoveredTurnIsNotHandedBackEvenWhenTheMarkWriteFailed pins the
// duplicate the give-back must not cause. The user-input turn is durably appended
// BEFORE the store's incorporation mark is written, so a mark write that fails
// leaves a pending the store still calls "claimed" whose turn is already on disk.
// Gated on the mark alone, the give-back would return that claim, the runner
// would re-claim it, and the recovered prompt's user turn would be appended --
// and its model round run -- a second time.
//
// The mark failure itself has no seam, so the test builds the exact state it
// leaves: the recovered turn's user entry is in the transcript, the pending is
// still claimed, and the run then fails.
func TestRecordedRecoveredTurnIsNotHandedBackEvenWhenTheMarkWriteFailed(t *testing.T) {
	t.Parallel()
	restored, inheritedTurnID, deadMutationID := recoveredTurnSession(t)

	var announceOnce sync.Once
	restored.cfg.testOnly.clientMutationStartAnnounced = func() {
		announceOnce.Do(func() {
			// The entry lands; the mark write is the step that failed.
			turn := schema.NewTurn(schema.TurnUserInput, llm.User("the prompt that died mid-turn"))
			turn.ClientMutationID = deadMutationID
			turn.StableTurnID = inheritedTurnID
			if err := restored.appendUserInputTurnRefusingPoison(turn); err != nil {
				t.Errorf("append the recovered turn's user entry: %v", err)
			}
		})
	}
	restored.cfg.testOnly.failTurnBeforeRecording = func() error { return errors.New("run failed after the entry landed") }

	if _, processed, runErr := restored.ProcessClientMutationStart(t.Context(), func(string, ClientMutationStartPhase) {}); runErr == nil || !processed {
		t.Fatalf("the recovered turn's run: processed=%v err=%v, want the claim committed and the run failed", processed, runErr)
	}
	if got := restored.clientMutations.Snapshot().PendingExecutions[deadMutationID].ExecutionState; got != "claimed" {
		t.Fatalf("recovered pending after a failure whose user entry already landed = %q, want it left claimed: handing it back would append the prompt twice", got)
	}
	if restored.admission.RecoveredTurnClaimReturned() {
		t.Fatal("the give-back fired for a turn whose user entry is already in the transcript")
	}

	// Nothing may run again: the recorded turn is not re-claimable, so no second
	// append and no second model round.
	_, again, againErr := restored.ProcessClientMutationStart(t.Context(), func(string, ClientMutationStartPhase) {})
	if again {
		t.Fatalf("the recovered turn ran again after its prompt was already recorded (err=%v)", againErr)
	}
	count := 0
	for _, entry := range restored.history {
		if entry.ClientMutationID == deadMutationID {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("the transcript holds %d user turns for the recovered prompt %q, want exactly 1", count, deadMutationID)
	}
}

// TestFailedRecoveredTurnGivesItsClaimBackOnlyOnce pins the BOUND on the
// give-back: one in-process retry for a failure that may be transient, then the
// claim is left claimed so restart recovery owns it rather than the process
// spinning on a persistent failure. The cost is pinned honestly, not smoothed
// over: once the one-shot is spent and the recovered turn is stuck claimed, the
// claim selection skips it and the follow-up admitted behind it IS claimed next,
// moving ActiveTurnID onto the follow-up. Restart recovery still replays the
// recovered turn, so its prompt is not lost -- it just runs after the follow-up
// in that case.
func TestFailedRecoveredTurnGivesItsClaimBackOnlyOnce(t *testing.T) {
	t.Parallel()
	restored, inheritedTurnID, deadMutationID := recoveredTurnSession(t)

	var followUp appwire.TurnStartResponse
	var announceOnce sync.Once
	restored.cfg.testOnly.clientMutationStartAnnounced = func() {
		announceOnce.Do(func() {
			followUp = acceptFollowUp(t, restored, "cm-follow-up", "the follow-up")
		})
	}
	restored.cfg.testOnly.failTurnBeforeRecording = func() error { return errors.New("pre-turn failure") }

	// First failure: the claim is handed back, so the recovered turn is
	// claimable again and runs ahead of the follow-up.
	if _, processed, runErr := restored.ProcessClientMutationStart(t.Context(), func(string, ClientMutationStartPhase) {}); runErr == nil || !processed {
		t.Fatalf("first run of the recovered turn: processed=%v err=%v", processed, runErr)
	}
	if got := restored.clientMutations.Snapshot().PendingExecutions[deadMutationID].ExecutionState; got != "accepted" {
		t.Fatalf("recovered pending after the first failure = %q, want it handed back as accepted", got)
	}
	if !restored.admission.RecoveredTurnClaimReturned() {
		t.Fatal("the give-back did not spend its one-shot for the recovered turn")
	}

	// Second consecutive failure of the same turn: the bound is spent, so the
	// claim stays claimed -- today's behaviour -- and restart recovery owns it.
	if _, processed, runErr := restored.ProcessClientMutationStart(t.Context(), func(string, ClientMutationStartPhase) {}); runErr == nil || !processed {
		t.Fatalf("second run of the recovered turn: processed=%v err=%v", processed, runErr)
	}
	if got := restored.clientMutations.Snapshot().PendingExecutions[deadMutationID].ExecutionState; got != "claimed" {
		t.Fatalf("recovered pending after the SECOND failure = %q, want it left claimed: the give-back is bounded to one retry", got)
	}
	if got := restored.clientMutations.Snapshot().ActiveTurnID; got != inheritedTurnID {
		t.Fatalf("ActiveTurnID after the second failure = %q, want the recovered turn %q still claimed", got, inheritedTurnID)
	}

	// The known cost of the bound, pinned: stuck claimed, the recovered turn is
	// skipped by the selection, so the follow-up IS claimed next and takes the
	// slot -- it runs before the recovered turn, which restart recovery replays.
	claimed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim after the bounded second failure: ok=%v err=%v", ok, err)
	}
	if claimed.StableTurnID != followUp.Turn.ID {
		t.Fatalf("claim after the bounded second failure = %q, want the follow-up %q claimed ahead of the stuck recovered turn %q (the known cost of the bound)",
			claimed.StableTurnID, followUp.Turn.ID, inheritedTurnID)
	}
	if got := restored.clientMutations.Snapshot().ActiveTurnID; got != followUp.Turn.ID {
		t.Fatalf("ActiveTurnID once the follow-up is claimed = %q, want %q", got, followUp.Turn.ID)
	}
}

// TestFailedOrdinaryTurnKeepsItsClaim pins what must NOT change: a turn this
// process started, failing the same way before its prompt is recorded, keeps its
// claim exactly as it does today. Only the inherited recovered turn's claim is
// handed back.
func TestFailedOrdinaryTurnKeepsItsClaim(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	t.Cleanup(sess.Close)
	if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-ordinary-turn",
		Input:            []appwire.InputItem{{Type: "text", Text: "an ordinary prompt"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	if got := sess.admission.RecoveredTurnID(); got != "" {
		t.Fatalf("fixture: recoveredTurnID = %q, want an ordinary session", got)
	}

	sess.cfg.testOnly.failTurnBeforeRecording = func() error { return errors.New("pre-turn failure") }
	_, processed, runErr := sess.ProcessClientMutationStart(t.Context(), func(string, ClientMutationStartPhase) {})
	if runErr == nil || !processed {
		t.Fatalf("ordinary turn: processed=%v err=%v, want the claim committed and the run failed", processed, runErr)
	}
	if got := sess.clientMutations.Snapshot().PendingExecutions["cm-ordinary-turn"].ExecutionState; got != "claimed" {
		t.Fatalf("ordinary turn pending after the failure = %q, want it still claimed as today", got)
	}
}

// TestQueueOriginInheritedTurnLeavesNoRecoveredTurn pins the queue-origin
// exception. A queued message that was mid-run at the crash also leaves
// ActiveTurnID set, but no turn/start owns it, so it leaves recoveredTurnID
// empty. A follow-up start waits behind it all the same.
func TestQueueOriginInheritedTurnLeavesNoRecoveredTurn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	crashed := newQueuePersistTestSession(t, dir)
	id := crashed.ID()
	const queueMutationID = "cm-queued-turn"

	if _, err := crashed.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: queueMutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: "a queued message that died mid-run"}},
	}); err != nil {
		t.Fatalf("turn/queue: %v", err)
	}
	queued := crashed.popQueueHead()
	if queued.ClientMutationID != queueMutationID {
		t.Fatalf("popQueueHead = %#v, want the queued message %q", queued, queueMutationID)
	}
	queueTurnID := queued.StableTurnID
	if queueTurnID == "" {
		t.Fatal("the claimed queued message has no stable turn id")
	}
	// Its user turn was incorporated before the process died.
	if err := crashed.markClaimedUserTranscriptIncorporated(queueMutationID); err != nil {
		t.Fatalf("mark the queued turn incorporated: %v", err)
	}
	crashed.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	t.Cleanup(restored.Close)
	if got := restored.admission.RecoveredTurnID(); got != "" {
		t.Fatalf("recoveredTurnID = %q, want empty for a queue-origin inherited turn", got)
	}
	if got := restored.clientMutations.Snapshot().ActiveTurnID; got != queueTurnID {
		t.Fatalf("restored ActiveTurnID = %q, want the inherited queue turn %q", got, queueTurnID)
	}
	acceptFollowUp(t, restored, "cm-follow-up", "the follow-up")
	for _, want := range []string{queueMutationID, "cm-follow-up"} {
		claimed, ok, err := restored.claimClientMutationStart()
		if err != nil || !ok || claimed.ClientMutationID != want {
			t.Fatalf("claim = %q ok=%v err=%v, want %q", claimed.ClientMutationID, ok, err, want)
		}
		if _, err := restored.completeClientMutationTurnWithState(want, "terminal"); err != nil {
			t.Fatalf("settle %q: %v", want, err)
		}
	}
}
