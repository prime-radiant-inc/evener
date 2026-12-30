package agent

import (
	"context"
	"errors"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func drainMutation(t *testing.T, sess *Session, revision uint64, text string) appwire.MutationReceipt {
	t.Helper()
	params := appwire.TurnDrainAsSteerParams{ClientMutationID: "cm-drain", ExpectedQueueRevision: revision}
	if text != "" {
		params.Input = []appwire.InputItem{{Type: "text", Text: text}}
	}
	drained, err := sess.AcceptClientMutationDrainAsSteer(params)
	if err != nil {
		t.Errorf("drain the queue: %v", err)
	}
	return drained.Receipt
}

func promoteMutation(t *testing.T, sess *Session, id string, index int, entryID string) appwire.MutationReceipt {
	t.Helper()
	promoted, err := sess.AcceptClientMutationPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{
		ClientMutationID: id, Index: index, ExpectedEntryID: entryID,
	})
	if err != nil {
		t.Errorf("promote %s: %v", entryID, err)
	}
	return promoted.Receipt
}

// A start can meet a turn that began as the person sent it. The message waits
// for that turn and runs once, in the place it was accepted in.
func TestAStartThatMeetsATurnRunsBehindIt(t *testing.T) {
	t.Parallel()

	t.Run("a turn another client started", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
			queueOneMutation(t, sess, "cm-before", "before")
			startMutation(t, sess, "start")
			// Its answer was lost, so the client sends it again.
			startMutation(t, sess, "start")
			queueOneMutation(t, sess, "cm-after", "after")
			return agenttest.FinalResponse("done")
		})
		startMutation(t, sess, "running")

		runServeProbes(t, sess)
		assertRanInOrder(t, sess, "running", "before", "start", "after")
	})

	t.Run("a turn the daemon began on its own", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
			startMutation(t, sess, "start")
			return agenttest.FinalResponse("done")
		})
		enqueueCompletedJobNotification(t, sess, "finished-job")

		if _, err := sess.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
			t.Fatalf("run the notification: %v", err)
		}
		runServeProbes(t, sess)
		assertRanInOrder(t, sess, "start")
	})

	t.Run("a turn whose message is accepted and not yet taken", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		startMutation(t, sess, "first")
		first := sess.clientMutations.Snapshot().ActiveTurnID
		startMutation(t, sess, "second")
		if got := sess.clientMutations.Snapshot().ActiveTurnID; got == "" || got != first {
			t.Fatalf("ActiveTurnID = %q, want the first message's turn %q", got, first)
		}

		runServeProbes(t, sess)
		assertRanInOrder(t, sess, "first", "second")
	})

	t.Run("a turn of the same person's that a Stop ends", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		running := runningStartTurn(t, sess, "cm-running", "running")
		startMutation(t, sess, "start")
		stopped, err := sess.InterruptClientMutation(tripwireCtx(t), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {
			if _, err := sess.completeClientMutationTurnWithState("cm-running", "interrupted"); err != nil {
				t.Errorf("end the stopped turn: %v", err)
			}
		})
		if err != nil || stopped.Receipt.TurnID != running {
			t.Fatalf("stop ended turn %q: %v, want the running turn %q", stopped.Receipt.TurnID, err, running)
		}

		runServeProbes(t, sess)
		assertRanInOrder(t, sess, "running", "start")
	})

	t.Run("after a crash", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		crashed := newOrderTestSession(t, dir, nil)
		startMutation(t, crashed, "running")
		if _, err := crashed.SimulateCrashMidExecutionForTest(); err != nil {
			t.Fatalf("leave the turn running: %v", err)
		}
		startMutation(t, crashed, "start")
		queueOneMutation(t, crashed, "cm-after", "after")
		crashed.Close()

		restored := resumeForMessage(t, dir, crashed.ID(), func(*Session) {})
		startMutation(t, restored, "start")
		runServeProbes(t, restored)
		assertRanInOrder(t, restored, "running", "start", "after")
	})
}

// What only a turn of its own at that moment can give is still refused.
func TestAStartThatCannotWaitIsRefused(t *testing.T) {
	t.Parallel()
	composed := func(choice string) []appwire.InputItem {
		return []appwire.InputItem{{Type: "text", Text: "[answers]\n1. [Deploy] → \"" + choice + "\""}}
	}
	notAccepted := func(t *testing.T, sess *Session, params appwire.TurnStartParams) appwire.WireError {
		t.Helper()
		before := sess.clientMutations.Snapshot()
		_, err := sess.AcceptClientMutationStart(params)
		wire, ok := errors.AsType[appwire.WireError](err)
		if data, _ := wire.Data.(appwire.ErrorData); !ok || data.MutationOutcome != appwire.MutationOutcomeNotAccepted {
			t.Fatalf("turn/start = %v, want a refusal that says it was not accepted", err)
		}
		after := sess.clientMutations.Snapshot()
		if after.ActiveTurnID != before.ActiveTurnID || len(after.PendingExecutions) != len(before.PendingExecutions) {
			t.Fatalf("the refused start left work behind: %+v", after.PendingExecutions)
		}
		return wire
	}

	t.Run("a run that needs a session at rest", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		runningStartTurn(t, sess, "cm-running", "running")
		wire := notAccepted(t, sess, appwire.TurnStartParams{
			ClientMutationID: "cm-scheduled",
			RequireIdle:      true,
			Input:            []appwire.InputItem{{Type: "text", Text: "scheduled"}},
		})
		if data := wire.Data.(appwire.ErrorData); data.EvenerErrorInfo != appwire.ErrorTargetBusy {
			t.Fatalf("refusal = %+v, want a busy target", data)
		}
	})

	t.Run("a reply to a question whose answer already runs", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		asked := false
		steps := answers(func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid()))
		})
		steps[1] = func(llm.Request) llm.Response {
			notAccepted(t, sess, appwire.TurnStartParams{ClientMutationID: "cm-late", Input: composed("wait")})
			// A message about something else is no reply.
			startMutation(t, sess, "follow-up")
			return agenttest.FinalResponse("done")
		}
		sess = newSession(t, withDir(t.TempDir()), withConfig(SessionConfig{}), withSteps(steps...))
		sess.cfg.testOnly.afterCommunicateBoundary = func(s *Session) {
			if asked {
				return
			}
			asked = true
			if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "cm-first", Input: composed("now")}); err != nil {
				t.Errorf("answer the question: %v", err)
			}
			notAccepted(t, s, appwire.TurnStartParams{ClientMutationID: "cm-second", Input: composed("wait")})
		}
		startMutation(t, sess, "asks")

		runServeProbes(t, sess)
		assertRanInOrder(t, sess, "asks", composed("now")[0].Text, "follow-up")
	})

	t.Run("a reply that names the question another message is about to answer", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		sess.mu.Lock()
		sess.questions.Replace([]admission.AskQuestion{{TurnID: "turn_old", CallID: "ask-old", Question: "Old question?"}})
		sess.syncIdleBlockedLocked()
		sess.mu.Unlock()
		_, state := sess.PendingAskSnapshot()
		startMutation(t, sess, "answer")
		notAccepted(t, sess, appwire.TurnStartParams{
			ClientMutationID:          "cm-second",
			ExpectedAskRevision:       &state.Revision,
			ExpectedAskBootGeneration: state.BootGeneration,
			Input:                     []appwire.InputItem{{Type: "text", Text: "no"}},
		})
	})
}

// A question still open while the daemon runs a turn of its own takes the reply.
func TestAReplyWaitsForATurnThatDoesNotAnswerIt(t *testing.T) {
	t.Parallel()
	sess := newOrderTestSession(t, t.TempDir(), nil)
	serveSession(t, sess)
	name, refusal := sess.mintRunningTurnID()
	if refusal != turnNameMinted {
		t.Fatalf("name the daemon's own turn: %v", refusal)
	}
	sess.mu.Lock()
	sess.questions.Replace([]admission.AskQuestion{{TurnID: "turn_old", CallID: "ask-old", Question: "Old question?"}})
	sess.syncIdleBlockedLocked()
	sess.mu.Unlock()
	if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-reply",
		Input:            []appwire.InputItem{{Type: "text", Text: "[answers]\n1. [Old] → \"yes\""}},
	}); err != nil {
		t.Fatalf("answer the open question: %v", err)
	}
	if got := sess.clientMutations.Snapshot().ActiveTurnID; got != name {
		t.Fatalf("ActiveTurnID = %q, want the daemon's turn %q", got, name)
	}
}

// A drain requires the queue revision the client saw so a stale client never
// steers messages queued since its snapshot. Once refreshed to the current
// revision, the drain takes what waits.
func TestADrainRejectsAStaleQueueRevisionAndAcceptsTheCurrentOne(t *testing.T) {
	t.Parallel()

	t.Run("after a turn took the head and another message arrived", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		seen := uint64(0)
		sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
			queueOneMutation(t, sess, "cm-unseen", "unseen")
			if _, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
				ClientMutationID:      "cm-stale-drain",
				ExpectedQueueRevision: seen,
				Input:                 []appwire.InputItem{{Type: "text", Text: "draft"}},
			}); !isClientMutationConflict(err) {
				t.Errorf("stale drain = %v, want conflict", err)
			}
			current := sess.clientMutations.Snapshot().QueueRevision
			receipt := drainMutation(t, sess, current, "draft")
			if !slices.Equal(receipt.ConsumedClientMutationIDs, []string{"cm-waits", "cm-unseen"}) {
				t.Errorf("the drain took %q, want the messages that still waited", receipt.ConsumedClientMutationIDs)
			}
			return agenttest.FinalResponse("done")
		})
		queueOneMutation(t, sess, "cm-runs", "runs")
		queueOneMutation(t, sess, "cm-waits", "waits")
		seen = sess.clientMutations.Snapshot().QueueRevision

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"runs"}, []string{"waits\n\nunseen\n\ndraft"})
	})

	t.Run("when nothing is left", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		seen := uint64(0)
		sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
			if _, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
				ClientMutationID:      "cm-stale-empty",
				ExpectedQueueRevision: seen,
			}); !isClientMutationConflict(err) {
				t.Errorf("stale drain = %v, want conflict", err)
			}
			return agenttest.FinalResponse("done")
		})
		queueOneMutation(t, sess, "cm-runs", "runs")
		seen = sess.clientMutations.Snapshot().QueueRevision

		runServeProbes(t, sess)
		assertTurnsSaid(t, sess, []string{"runs"})
	})

	t.Run("when nothing is left of what a Stop held", func(t *testing.T) {
		t.Parallel()
		sess := newOrderTestSession(t, t.TempDir(), nil)
		steerMutation(t, sess, "steer")
		queueOneMutation(t, sess, "cm-cancelled", "cancelled")
		seen := sess.clientMutations.Snapshot().QueueRevision
		if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {}); err != nil {
			t.Fatalf("stop: %v", err)
		}
		if _, err := sess.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{ClientMutationID: "cancel"}); err != nil {
			t.Fatalf("cancel: %v", err)
		}
		if _, err := sess.AcceptClientMutationDrainAsSteer(appwire.TurnDrainAsSteerParams{
			ClientMutationID:      "cm-stale-held",
			ExpectedQueueRevision: seen,
		}); !isClientMutationConflict(err) {
			t.Fatalf("stale drain = %v, want conflict", err)
		}
		if !sess.clientMutations.Committed().SteeringHeld {
			t.Fatal("a refused stale drain released the steer the Stop parked")
		}
	})
}

// A promote names one message, wherever it stands now.
func TestAPromoteFollowsItsMessage(t *testing.T) {
	t.Parallel()
	var sess *Session
	var entries []string
	sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
		if receipt := promoteMutation(t, sess, "cm-taken", 0, entries[0]); receipt.ProjectionState != appwire.MutationProjectionRemoved || receipt.TurnID != "" || len(receipt.ConsumedClientMutationIDs) != 0 {
			t.Errorf("receipt = %+v, want one that promises no turn", receipt)
		}
		if got := sess.QueueIDs(); !slices.Equal(got, entries[1:]) {
			t.Errorf("queue = %q, want %q: another message went in place of the one that runs", got, entries[1:])
		}
		if receipt := promoteMutation(t, sess, "cm-moved", 2, entries[2]); !slices.Equal(receipt.ConsumedClientMutationIDs, []string{"cm-moved-up"}) {
			t.Errorf("the promote took %q, want the message it names", receipt.ConsumedClientMutationIDs)
		}
		return agenttest.FinalResponse("done")
	})
	queueOneMutation(t, sess, "cm-runs", "runs")
	queueOneMutation(t, sess, "cm-waits", "waits")
	queueOneMutation(t, sess, "cm-moved-up", "moved up")
	entries = sess.QueueIDs()

	runServeProbes(t, sess)
	assertTurnsSaid(t, sess, []string{"runs"}, []string{"waits", "moved up"})
}

// A cancel names one message, wherever it stands now, and takes no other one
// in the place of a message that has started.
func TestACancelFollowsItsMessage(t *testing.T) {
	t.Parallel()
	var sess *Session
	var entries []string
	cancelAt := func(id string, index int, entryID string) (appwire.TurnCancelQueuedResponse, error) {
		return sess.AcceptClientMutationCancelQueued(appwire.TurnCancelQueuedParams{ClientMutationID: id, Index: index, ExpectedEntryID: entryID})
	}
	sess = newOrderTestSession(t, t.TempDir(), func(llm.Request) llm.Response {
		if _, err := cancelAt("cm-started", 0, entries[0]); !isClientMutationConflict(err) {
			t.Errorf("cancel of the message that runs = %v, want a conflict", err)
		}
		if got := sess.QueueIDs(); !slices.Equal(got, entries[1:]) {
			t.Errorf("queue = %q, want %q: another message went in place of the one that runs", got, entries[1:])
		}
		if response, err := cancelAt("cm-moved", 2, entries[2]); err != nil || response.RemovedText != "moved up" {
			t.Errorf("the cancel took %q (%v), want the message it names", response.RemovedText, err)
		}
		if _, err := cancelAt("cm-again", 1, entries[2]); !isClientMutationConflict(err) {
			t.Errorf("cancel of a removed message = %v, want a conflict", err)
		}
		if response, err := cancelAt("cm-moved", 0, entries[2]); err != nil || response.RemovedText != "moved up" {
			t.Errorf("the repeated cancel got %q (%v), want its first answer", response.RemovedText, err)
		}
		if response, err := cancelAt("cm-moved", 0, entries[1]); err == nil {
			t.Errorf("a cancel of another message got %q, the answer of the first", response.RemovedText)
		}
		return agenttest.FinalResponse("done")
	})
	queueOneMutation(t, sess, "cm-runs", "runs")
	queueOneMutation(t, sess, "cm-waits", "waits")
	queueOneMutation(t, sess, "cm-moved-up", "moved up")
	entries = sess.QueueIDs()

	runServeProbes(t, sess)
	assertTurnsSaid(t, sess, []string{"runs"}, []string{"waits"})
}

func TestHeadlessInputThatMeetsATurnIsAccepted(t *testing.T) {
	t.Parallel()
	actor := schema.SessionActor{Kind: "human"}
	store, _ := newHeadlessStoreForTest(t, HeadlessClientMutationConfig{})
	queue := func(text string) {
		t.Helper()
		if _, err := store.AcceptTurnQueue(appwire.TurnQueueParams{ClientMutationID: text, Input: headlessTextInput(text)}, actor); err != nil {
			t.Fatalf("queue %q: %v", text, err)
		}
	}
	claim := func(want string) HeadlessInputClaim {
		t.Helper()
		claimed, ok, err := store.ClaimNextTurn(false)
		if err != nil || !ok || claimed.ClientMutationID != want {
			t.Fatalf("claim = %+v ok=%t err=%v, want %q", claimed, ok, err, want)
		}
		if err := store.IncorporateClaim(claimed); err != nil {
			t.Fatal(err)
		}
		return claimed
	}
	complete := func(claimed HeadlessInputClaim) {
		t.Helper()
		if err := store.CompleteTurn(claimed, "terminal"); err != nil {
			t.Fatal(err)
		}
	}

	acceptHeadlessStart(t, store, "running", "running", false)
	running := claim("running")
	queue("before")
	acceptHeadlessStart(t, store, "start", "start", false)
	if _, err := store.AcceptTurnStart(appwire.TurnStartParams{ClientMutationID: "reply", Input: headlessTextInput("[answers]\n1. [Old] → \"yes\"")}, actor, false); !isClientMutationConflict(err) {
		t.Fatalf("a reply beside a running turn = %v, want a conflict", err)
	}
	queue("after")
	queue("last")
	seen, _ := store.QueueProjection()
	if claimed, ok, err := store.ClaimNextTurn(false); ok || err != nil {
		t.Fatalf("claim beside the running turn = %+v %v, want none", claimed, err)
	}
	complete(running)
	// The slot is free for a moment, and this start names it.
	acceptHeadlessStart(t, store, "newest", "newest", false)
	complete(claim("before"))
	complete(claim("start"))

	promoted, err := store.AcceptTurnPromoteQueuedAsSteer(appwire.TurnPromoteQueuedAsSteerParams{ClientMutationID: "gone", ExpectedEntryID: seen.IDs[0]}, actor)
	if err != nil || promoted.Receipt.ProjectionState != appwire.MutationProjectionRemoved {
		t.Fatalf("promote of the message that ran = %+v %v, want nothing to do", promoted.Receipt, err)
	}
	if _, err := store.AcceptTurnDrainAsSteer(appwire.TurnDrainAsSteerParams{ClientMutationID: "stale-drain", ExpectedQueueRevision: seen.Revision}, actor); !isClientMutationConflict(err) {
		t.Fatalf("stale drain = %v, want a conflict", err)
	}
	current, _ := store.QueueProjection()
	drained, err := store.AcceptTurnDrainAsSteer(appwire.TurnDrainAsSteerParams{ClientMutationID: "drain", ExpectedQueueRevision: current.Revision}, actor)
	if err != nil || !slices.Equal(drained.Receipt.ConsumedClientMutationIDs, []string{"after", "last", "newest"}) {
		t.Fatalf("drain = %+v %v, want the three messages that still waited", drained.Receipt, err)
	}
	steered := claim("drain")
	if steered.Kind != HeadlessInputSteering || steered.Text != "after\n\nlast\n\nnewest" {
		t.Fatalf("claim = %+v, want the drained messages in the order they were accepted", steered)
	}
	complete(steered)
	if claimed, ok, err := store.ClaimNextTurn(false); ok || err != nil {
		t.Fatalf("claim after the drained messages = %+v %v, want none", claimed, err)
	}
}
