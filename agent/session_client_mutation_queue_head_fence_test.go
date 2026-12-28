package agent

import (
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/mutationstore"
)

func TestQueueHeadTurnIDRespectsInterruptFenceAndQueueHold(t *testing.T) {
	t.Parallel()

	t.Run("fenced queue head is neither runnable nor claimable", func(t *testing.T) {
		t.Parallel()
		sess := newQueuePersistTestSession(t, t.TempDir())
		defer sess.Close()

		queueOneMutation(t, sess, "queued-head-fenced", "waits behind stop fence")
		claimed, refusal := sess.popQueueHeadRefusingPoison()
		if refusal != nil || claimed.ClientMutationID != "queued-head-fenced" {
			t.Fatalf("setup: claimed = %#v refusal = %v", claimed, refusal)
		}
		if err := sess.pushQueueHead(claimed); err != nil {
			t.Fatalf("pushQueueHead: %v", err)
		}
		if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
			snapshot.InterruptFence = &mutationstore.InterruptFence{
				ClientMutationID: "stop-1",
				ExpectedTurnID:   claimed.StableTurnID,
			}
			return nil
		}); err != nil {
			t.Fatalf("set interrupt fence: %v", err)
		}

		if turnID, runnable := sess.runnableClientMutationStartTurnID(); runnable {
			t.Fatalf("runnableClientMutationStartTurnID = (%q, true), want false while InterruptFence is active", turnID)
		}
		snapshot := sess.clientMutations.Snapshot()
		if unfinishedInputRuns(&snapshot) {
			t.Fatal("unfinishedInputRuns = true, want false while InterruptFence is active")
		}
		got, ok, err := sess.claimClientMutationStart()
		if err != nil {
			t.Fatalf("claimClientMutationStart: %v", err)
		}
		if ok {
			t.Fatalf("claimClientMutationStart claimed %#v while InterruptFence is active", got)
		}
		after := sess.clientMutations.Snapshot()
		if len(after.InputQueue) != 1 || after.InputQueue[0].ClientMutationID != "queued-head-fenced" {
			t.Fatalf("InputQueue = %+v, want queued head preserved", after.InputQueue)
		}
		if after.ActiveTurnID != claimed.StableTurnID {
			t.Fatalf("ActiveTurnID = %q, want %q", after.ActiveTurnID, claimed.StableTurnID)
		}
	})

	t.Run("held queue head is neither runnable nor claimable nor persisted runnable", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		sess := newQueuePersistTestSession(t, dir)
		sessionID := sess.ID()

		queueOneMutation(t, sess, "queued-head-held", "parked by stop")
		claimed, refusal := sess.popQueueHeadRefusingPoison()
		if refusal != nil || claimed.ClientMutationID != "queued-head-held" {
			t.Fatalf("setup: claimed = %#v refusal = %v", claimed, refusal)
		}
		if err := sess.pushQueueHead(claimed); err != nil {
			t.Fatalf("pushQueueHead: %v", err)
		}
		if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
			snapshot.QueueHeld = true
			return nil
		}); err != nil {
			t.Fatalf("set QueueHeld: %v", err)
		}

		if turnID, runnable := sess.runnableClientMutationStartTurnID(); runnable {
			t.Fatalf("runnableClientMutationStartTurnID = (%q, true), want false while QueueHeld is true", turnID)
		}
		snapshot := sess.clientMutations.Snapshot()
		if unfinishedInputRuns(&snapshot) {
			t.Fatal("unfinishedInputRuns = true, want false while QueueHeld is true")
		}
		got, ok, err := sess.claimClientMutationStart()
		if err != nil {
			t.Fatalf("claimClientMutationStart: %v", err)
		}
		if ok {
			t.Fatalf("claimClientMutationStart claimed %#v while QueueHeld is true", got)
		}
		after := sess.clientMutations.Snapshot()
		if !after.QueueHeld {
			t.Fatal("QueueHeld cleared by refused claim")
		}
		if len(after.InputQueue) != 1 || after.InputQueue[0].ClientMutationID != "queued-head-held" {
			t.Fatalf("InputQueue = %+v, want queued head preserved", after.InputQueue)
		}
		sess.Close()

		unfinished, runs, err := ReadPersistedUnfinishedInput(t.Context(), dir, sessionID)
		if err != nil {
			t.Fatalf("ReadPersistedUnfinishedInput: %v", err)
		}
		if !slices.Equal(unfinished, []string{"queued-head-held"}) {
			t.Fatalf("ReadPersistedUnfinishedInput ids = %q, want [queued-head-held]", unfinished)
		}
		if runs {
			t.Fatal("ReadPersistedUnfinishedInput runs = true, want false while QueueHeld is true")
		}
	})

	t.Run("unfenced unheld queue head remains reclaimable", func(t *testing.T) {
		t.Parallel()
		sess := newQueuePersistTestSession(t, t.TempDir())
		defer sess.Close()

		queueOneMutation(t, sess, "queued-head-reclaimable", "resumes after crash")
		claimed, refusal := sess.popQueueHeadRefusingPoison()
		if refusal != nil || claimed.ClientMutationID != "queued-head-reclaimable" {
			t.Fatalf("setup: claimed = %#v refusal = %v", claimed, refusal)
		}
		if err := sess.pushQueueHead(claimed); err != nil {
			t.Fatalf("pushQueueHead: %v", err)
		}

		turnID, runnable := sess.runnableClientMutationStartTurnID()
		if !runnable || turnID != claimed.StableTurnID {
			t.Fatalf("runnableClientMutationStartTurnID = (%q, %v), want (%q, true)", turnID, runnable, claimed.StableTurnID)
		}
		snapshot := sess.clientMutations.Snapshot()
		if !unfinishedInputRuns(&snapshot) {
			t.Fatal("unfinishedInputRuns = false, want true for unfenced unheld queue head")
		}
		got, ok, err := sess.claimClientMutationStart()
		if err != nil || !ok {
			t.Fatalf("claimClientMutationStart: ok=%v err=%v", ok, err)
		}
		if got.ClientMutationID != "queued-head-reclaimable" || got.StableTurnID != claimed.StableTurnID {
			t.Fatalf("claimed = %#v, want (queued-head-reclaimable, %q)", got, claimed.StableTurnID)
		}
	})
}
