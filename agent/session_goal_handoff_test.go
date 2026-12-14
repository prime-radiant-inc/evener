package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// sessionTranscriptPath is the durable transcript a session with a StateDir
// owns, so record assertions read committed deliveries. The session must be
// closed (its writer flushed) before reading.
func sessionTranscriptPath(sess *Session) string {
	return transcriptPath(sess.stateDir, sess.ID())
}

// consumeEventsLossless attaches the daemon's authoritative event consumer, so
// the session mints durable turn ids the way a served session does, and returns
// the collected events once the session has closed and drained.
func consumeEventsLossless(t *testing.T, sess *Session) func() []events.SessionEvent {
	t.Helper()
	var mu sync.Mutex
	var evs []events.SessionEvent
	drained := make(chan struct{})
	sess.ConsumeEventsLossless(func(ev events.SessionEvent) {
		mu.Lock()
		evs = append(evs, ev)
		mu.Unlock()
	}, func() { close(drained) })
	return func() []events.SessionEvent {
		<-drained
		mu.Lock()
		defer mu.Unlock()
		return evs
	}
}

// countObjectiveUserMessages counts newly appended user-role messages carrying
// the objective text — provider replay of history included, so callers compare
// across requests rather than against an absolute per-request expectation.
func countObjectiveUserMessages(req llm.Request, objective string) int {
	copies := 0
	for _, m := range req.Messages {
		if m.Role == llm.RoleUser && strings.Contains(m.Text(), objective) {
			copies++
		}
	}
	return copies
}

// requestTextContains reports whether any message in the request carries the
// needle, so wrapped steering formats (tags, prefixes) still match.
func requestTextContains(req llm.Request, needle string) bool {
	for _, m := range req.Messages {
		if strings.Contains(m.Text(), needle) {
			return true
		}
	}
	return false
}

// requireTailKeepsToolResult asserts that the request ends with the named
// tool call and its result, in order, with no synthetic user input behind
// them: a scheduling cut must resume the worker on its own last exchange.
func requireTailKeepsToolResult(t *testing.T, req llm.Request, callID string) {
	t.Helper()
	at := -1
	for i, m := range req.Messages {
		for _, part := range m.Content {
			if part.Kind == llm.ContentToolCall && part.ToolCall != nil && part.ToolCall.ID == callID {
				at = i
			}
		}
	}
	if at < 0 {
		t.Fatalf("request does not carry tool call %q", callID)
	}
	if at+1 >= len(req.Messages) || req.Messages[at+1].Role != llm.RoleTool {
		t.Fatalf("tool call %q is not followed by its result: roles after it: %v", callID, req.Messages[at+1:])
	}
	for _, m := range req.Messages[at+1:] {
		if m.Role == llm.RoleUser {
			t.Fatalf("synthetic user input after tool call %q: %+v", callID, m)
		}
	}
}

func TestGoalRemindersFollowStops(t *testing.T) {
	t.Parallel()
	const objective = "956ef840-42f9-457f-b57a-a6f933af5ef2"
	calls := 0
	sess, adapter, _ := newBudgetSession(t, SessionConfig{StateDir: t.TempDir()}, func(llm.Request) llm.Response {
		calls++
		switch {
		case calls <= 65:
			id := fmt.Sprintf("step-%d", calls)
			return nonterminalBudgetResponse(id, id)
		case calls == 66:
			return agenttest.FinalResponse("checkpoint")
		case calls == 67:
			return agenttest.ToolCallResponse(updateGoalCall("finish", "complete"))
		default:
			return agenttest.FinalResponse("done")
		}
	})
	evaluator := wireGoalClassifier(sess, goal.ProgressVerdict{Status: goal.ProgressProgressing, Evidence: "step-65"})
	if err := sess.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	stop := consumeEventsLossless(t, sess)
	ctx := tripwireCtx(t)
	if _, err := sess.SetGoal(ctx, objective); err != nil {
		t.Fatal(err)
	}
	if _, err := sess.ProcessInputKind(ctx, goal.Render(objective), nil, EntryContinuation); err != nil {
		t.Fatal(err)
	}
	requests := adapter.Requests()
	sess.Close()
	evs := stop()
	if len(requests) != 68 || countGoalEnded(evs) != 1 || lastGoalEnded(t, evs).Status != "complete" {
		t.Fatalf("worker requests = %d, ends = %d", len(requests), countGoalEnded(evs))
	}
	for _, check := range []struct{ request, want int }{{1, 1}, {31, 1}, {61, 1}, {66, 1}, {67, 2}} {
		if copies := countObjectiveUserMessages(requests[check.request-1], objective); copies != check.want {
			t.Errorf("worker request %d: %d goal messages, want %d", check.request, copies, check.want)
		}
	}
	if got := countGoalContinuations(evs); got != 2 {
		t.Errorf("goal admissions with reminders = %d, want 2", got)
	}
	// A silent resumption announces the execution instead: count those, and
	// collect one execution id per worker turn from both announce shapes.
	silentStarts := 0
	turnIDs := map[string]bool{}
	for _, ev := range evs {
		switch data := ev.Data.(type) {
		case events.TurnStartedData:
			if data.GoalResume {
				silentStarts++
				turnIDs[data.TurnID] = true
			}
		case events.GoalContinuationData:
			turnIDs[data.StableTurnID] = true
		}
	}
	if silentStarts != 2 {
		t.Errorf("silent goal resumes = %d, want 2", silentStarts)
	}
	if len(turnIDs) != 4 {
		t.Errorf("distinct execution ids = %d, want 4 (one per worker turn): %v", len(turnIDs), turnIDs)
	}
	// Only the two full admissions typed the rendered prompt, and only they
	// left a durable continuation record: read the persisted transcript the
	// writer committed, not the resident history, and require each record's
	// payload and turn id to match a full admission's event.
	rendered := goal.Render(objective)
	_, entries, _, err := readTranscript(context.Background(), sessionTranscriptPath(sess), sess.stateDir)
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	typedIDs := map[string]bool{}
	for _, entry := range entries {
		turn := entry.Turn
		if turn.Kind != schema.TurnSteering || turn.GoalContinuation == nil {
			continue
		}
		if turn.Message.Text() != rendered || turn.GoalContinuation.Text == "" {
			t.Errorf("persisted continuation payload = %q marker = %q, want the rendered prompt and a marker", turn.Message.Text(), turn.GoalContinuation.Text)
		}
		if !turnIDs[turn.StableTurnID] {
			t.Errorf("persisted continuation id %q matches no admission event", turn.StableTurnID)
		}
		typedIDs[turn.StableTurnID] = true
	}
	if len(typedIDs) != 2 {
		t.Errorf("persisted typed goal deliveries = %d, want 2", len(typedIDs))
	}
	for _, ev := range evs {
		if data, ok := ev.Data.(events.GoalContinuationData); ok && !typedIDs[data.StableTurnID] {
			t.Errorf("full admission %q left no persisted continuation record", data.StableTurnID)
		}
	}
	// Three continuation folds happened before the completion fold was
	// refused by the terminal status.
	if snap, ok := sess.getOrCreateGoalStore().Snapshot(); !ok || snap.Iterations != 3 {
		t.Errorf("goal folds before completion = %+v ok=%t, want 3 iterations", snap, ok)
	}
	// The classifier cadence still ran exactly once, at the due turn.
	if got := len(evaluator.Requests()); got != 1 {
		t.Errorf("progress evaluation requests = %d, want 1", got)
	}
	requireTailKeepsToolResult(t, requests[30], "step-30")
	requireTailKeepsToolResult(t, requests[60], "step-60")
}

// enqueueFilteredWatchTick queues a watch tick whose timer does not exist, so
// the drain picks a notification wake that filters to nothing at delivery: the
// wake admits no turn and makes no boundary decision.
func enqueueFilteredWatchTick(sess *Session) {
	sess.enqueueJobNotification(jobNotification{
		Kind:    jobNotificationKindWatch,
		WatchID: "handoff-dead-watch",
		JobID:   "handoff-dead-watch-job",
	})
}

// newHandoffSession builds a fresh session on a scripted adapter, mirroring
// TestNotification_InterleavesWithActiveGoal's setup, with the goal seeded
// directly in the store.
func newHandoffSession(t *testing.T, steps ...func(req llm.Request) llm.Response) (*Session, *fakeAdapter, func() []events.SessionEvent) {
	t.Helper()
	c := llm.NewClient()
	adapter := newFakeAdapter("openai", steps...)
	c.Register(adapter)
	sess := newSession(t, withClient(c), withDir(t.TempDir()), withConfig(SessionConfig{}))
	return sess, adapter, drainEvents(sess)
}

func setObjective(t *testing.T, sess *Session, objective string) {
	t.Helper()
	sess.getOrCreateGoalStore().Set(objective, sess.sclock().Now())
}

// TestGoalHandoffInterleaving pins which in-drain events let the next inline
// continuation run silently and which force the full typed reminder back in.
func TestGoalHandoffInterleaving(t *testing.T) {
	t.Parallel()

	t.Run("filtered wake after cap adds no prompt", func(t *testing.T) {
		t.Parallel()
		const objective = "handoff-cap-filtered-objective"
		steps := make([]func(req llm.Request) llm.Response, 33)
		for i := range steps {
			id := fmt.Sprintf("cf-%d", i)
			steps[i] = func(req llm.Request) llm.Response { return nonterminalBudgetResponse(id, id) }
		}
		steps[30] = func(req llm.Request) llm.Response {
			return agenttest.ToolCallResponse(updateGoalCall("cf-done", "complete"))
		}
		steps[31] = func(req llm.Request) llm.Response { return agenttest.FinalResponse("complete") }
		steps[32] = func(req llm.Request) llm.Response { return agenttest.FinalResponse("spare") }
		sess, adapter, stop := newHandoffSession(t, steps...)
		setObjective(t, sess, objective)
		base := adapter.stepAt(29)
		adapter.setStepAt(29, func(req llm.Request) llm.Response {
			enqueueFilteredWatchTick(sess)
			return base(req)
		})

		if _, err := sess.ProcessInputKind(tripwireCtx(t), goal.Render(objective), nil, EntryContinuation); err != nil {
			t.Fatal(err)
		}
		requests := adapter.Requests()
		sess.Close()
		evs := stop()
		if len(requests) != 32 {
			t.Fatalf("worker requests = %d, want 32", len(requests))
		}
		if copies := countObjectiveUserMessages(requests[30], objective); copies != 1 {
			t.Errorf("first silent resume carries %d goal messages, want 1 (no new prompt)", copies)
		}
		if got := countGoalContinuations(evs); got != 1 {
			t.Errorf("goal admissions with reminders = %d, want 1", got)
		}
		if got := countGoalEnded(evs); got != 1 || lastGoalEnded(t, evs).Status != "complete" {
			t.Errorf("goal ends = %d, want 1 complete", got)
		}
	})

	t.Run("filtered wake after stop still re-prompts", func(t *testing.T) {
		t.Parallel()
		const objective = "handoff-stop-filtered-objective"
		sess, adapter, stop := newHandoffSession(t,
			func(req llm.Request) llm.Response {
				return nonterminalBudgetResponse("sf-1", "sf-1")
			},
			func(req llm.Request) llm.Response { return agenttest.FinalResponse("stopped") },
			func(req llm.Request) llm.Response {
				return agenttest.ToolCallResponse(updateGoalCall("sf-done", "complete"))
			},
			func(req llm.Request) llm.Response { return agenttest.FinalResponse("complete") },
		)
		setObjective(t, sess, objective)
		base := adapter.stepAt(1)
		adapter.setStepAt(1, func(req llm.Request) llm.Response {
			enqueueFilteredWatchTick(sess)
			return base(req)
		})

		if _, err := sess.ProcessInputKind(tripwireCtx(t), goal.Render(objective), nil, EntryContinuation); err != nil {
			t.Fatal(err)
		}
		requests := adapter.Requests()
		sess.Close()
		evs := stop()
		if len(requests) != 4 {
			t.Fatalf("worker requests = %d, want 4", len(requests))
		}
		if copies := countObjectiveUserMessages(requests[2], objective); copies != 2 {
			t.Errorf("resume after a stop carries %d goal messages, want 2 (full reminder re-delivered)", copies)
		}
		if got := countGoalContinuations(evs); got != 2 {
			t.Errorf("goal admissions with reminders = %d, want 2", got)
		}
	})

	t.Run("delivered wake ending in a final reply re-prompts", func(t *testing.T) {
		t.Parallel()
		const objective = "handoff-delivered-wake-objective"
		sess, adapter, stop := newHandoffSession(t,
			func(req llm.Request) llm.Response {
				return nonterminalBudgetResponse("dw-1", "dw-1")
			},
			func(req llm.Request) llm.Response {
				return nonterminalBudgetResponse("dw-2", "dw-2")
			},
			func(req llm.Request) llm.Response { return agenttest.FinalResponse("ack reminder") },
			func(req llm.Request) llm.Response {
				return agenttest.ToolCallResponse(updateGoalCall("dw-done", "complete"))
			},
			func(req llm.Request) llm.Response { return agenttest.FinalResponse("complete") },
		)
		setObjective(t, sess, objective)
		base := adapter.stepAt(1)
		adapter.setStepAt(1, func(req llm.Request) llm.Response {
			enqueueCompletedJobNotification(t, sess, "job_handoff_delivered")
			return base(req)
		})

		if _, err := sess.ProcessInputKind(tripwireCtx(t), goal.Render(objective), nil, EntryContinuation); err != nil {
			t.Fatal(err)
		}
		requests := adapter.Requests()
		sess.Close()
		evs := stop()
		if len(requests) != 5 {
			t.Fatalf("worker requests = %d, want 5", len(requests))
		}
		if !requestsContain(requests, "<job-notification") {
			t.Fatal("the delivered wake never reached the model")
		}
		if copies := countObjectiveUserMessages(requests[3], objective); copies != 2 {
			t.Errorf("resume after a delivered wake carries %d goal messages, want 2 (full reminder re-delivered)", copies)
		}
		if got := countGoalContinuations(evs); got != 2 {
			t.Errorf("goal admissions with reminders = %d, want 2", got)
		}
	})

	t.Run("observer yield before more work adds no prompt", func(t *testing.T) {
		t.Parallel()
		const objective = "handoff-observer-yield-objective"
		faults := map[string]error{"yield_observer": errors.New("observer yield")}
		sess, adapter, stop := newHandoffSession(t,
			func(req llm.Request) llm.Response {
				return nonterminalBudgetResponse("oy-1", "oy-1")
			},
			func(req llm.Request) llm.Response {
				delete(faults, "yield_observer")
				return agenttest.ToolCallResponse(updateGoalCall("oy-done", "complete"))
			},
			func(req llm.Request) llm.Response { return agenttest.FinalResponse("complete") },
		)
		setObjective(t, sess, objective)
		faultCtx := context.WithValue(
			tripwireCtx(t),
			sessionLifecycleFaultsKey{},
			faults,
		)

		if _, err := sess.ProcessInputKind(faultCtx, goal.Render(objective), nil, EntryContinuation); err != nil {
			t.Fatal(err)
		}
		requests := adapter.Requests()
		sess.Close()
		evs := stop()
		if len(requests) != 3 {
			t.Fatalf("worker requests = %d, want 3", len(requests))
		}
		if copies := countObjectiveUserMessages(requests[1], objective); copies != 1 {
			t.Errorf("resume after an observer yield carries %d goal messages, want 1 (no new prompt)", copies)
		}
		if got := countGoalContinuations(evs); got != 1 {
			t.Errorf("goal admissions with reminders = %d, want 1", got)
		}
		if got := countGoalEnded(evs); got != 1 || lastGoalEnded(t, evs).Status != "complete" {
			t.Errorf("goal ends = %d, want 1 complete", got)
		}
	})

	t.Run("pending ask runs no autonomous request", func(t *testing.T) {
		t.Parallel()
		const objective = "handoff-pending-ask-objective"
		sess, adapter, stop := newHandoffSession(t,
			func(req llm.Request) llm.Response {
				return agenttest.ToolCallResponse(askUserCall("handoff-ask", askUserArgsValid()))
			},
		)
		setObjective(t, sess, objective)

		if _, err := sess.ProcessInputKind(tripwireCtx(t), goal.Render(objective), nil, EntryContinuation); err != nil {
			t.Fatal(err)
		}
		requests := adapter.Requests()
		sess.Close()
		stop()
		if len(requests) != 1 {
			t.Fatalf("autonomous requests behind a pending ask = %d, want 1 (the asking turn only)", len(requests))
		}
		if got := sess.askPendingCount(); got != 1 {
			t.Fatalf("pending questions = %d, want 1", got)
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusActive {
			t.Fatalf("goal behind a pending ask = %q, want active", snap.Status)
		}
	})

	t.Run("parked steering runs no autonomous request", func(t *testing.T) {
		t.Parallel()
		const objective = "handoff-parked-steering-objective"
		sess, adapter, stop := newHandoffSession(t)
		setObjective(t, sess, objective)
		if _, err := sess.trySteerEnqueue("parked handoff steer", nil, nil, events.SteeringSourceUser, ""); err != nil {
			t.Fatal(err)
		}
		sess.parkSteering()

		if _, err := sess.ProcessInputKind(tripwireCtx(t), goal.Render(objective), nil, EntryContinuation); err != nil {
			t.Fatal(err)
		}
		requests := adapter.Requests()
		sess.Close()
		stop()
		if len(requests) != 0 {
			t.Fatalf("autonomous requests behind parked steering = %d, want 0", len(requests))
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusActive {
			t.Fatalf("goal behind parked steering = %q, want active", snap.Status)
		}
	})
}

// TestGoalHandoffDuringAssessment pins live generation ownership while the
// cheap-model progress evaluation is in flight: a clear or replacement made
// during the assessment invalidates the old verdict and fold, even when the
// replacement carries the same objective text at the same clock value.
func TestGoalHandoffDuringAssessment(t *testing.T) {
	t.Parallel()

	// wireBlockingClassifier registers a scripted evaluator whose one step
	// blocks until the test releases it, so the goal can be replaced while the
	// assessment holds its pre-replacement snapshot.
	wireBlockingClassifier := func(sess *Session) (entered, release chan struct{}) {
		entered = make(chan struct{}, 1)
		release = make(chan struct{})
		adapter := &goalEvalDispatchAdapter{name: "goal-eval", steps: []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				entered <- struct{}{}
				<-release
				return goalEvalResponse(goal.ProgressStalled, "stale-verdict-evidence-956ef840", "stale next step", "stale-key")
			},
		}}
		sess.client.Register(adapter)
		sess.mu.Lock()
		sess.profile = WithCheapModel(sess.profile, "goal-eval/model")
		sess.mu.Unlock()
		return entered, release
	}

	// seedDueGoal sets the objective and pre-loads three non-mutating folds so
	// the next admitted continuation runs a due progress evaluation.
	seedDueGoal := func(sess *Session, objective string) {
		store := sess.getOrCreateGoalStore()
		store.Set(objective, sess.sclock().Now())
		for range goal.ProgressCheckNonMutatingTurns {
			store.RecordContinuation(false, sess.sclock().Now())
		}
	}

	t.Run("clear while held runs no worker request", func(t *testing.T) {
		const objective = "assessment-clear-objective"
		sess, adapter, _ := newBudgetSession(t, SessionConfig{}, func(llm.Request) llm.Response {
			return agenttest.FinalResponse("worker must not run")
		})
		entered, release := wireBlockingClassifier(sess)
		seedDueGoal(sess, objective)
		stop := drainEvents(sess)
		done := make(chan error, 1)
		go func() {
			_, err := sess.ProcessInputKind(tripwireCtx(t), goal.Render(objective), nil, EntryContinuation)
			done <- err
		}()
		<-entered
		if err := sess.ClearGoal(); err != nil {
			t.Fatal(err)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}
		requests := adapter.Requests()
		sess.Close()
		evs := stop()
		if len(requests) != 0 {
			t.Fatalf("worker requests after a clear during assessment = %d, want 0", len(requests))
		}
		if _, ok := sess.getOrCreateGoalStore().Snapshot(); ok {
			t.Fatal("goal still present after ClearGoal")
		}
		if got := countGoalEnded(evs); got != 0 {
			t.Fatalf("goal ended events after a clear during assessment = %d, want 0", got)
		}
	})

	t.Run("retarget while held prompts the new goal once", func(t *testing.T) {
		const objective = "assessment-retarget-objective"
		const replacement = "assessment-replacement-objective"
		calls := 0
		sess, adapter, _ := newBudgetSession(t, SessionConfig{}, func(llm.Request) llm.Response {
			calls++
			if calls == 1 {
				return agenttest.ToolCallResponse(updateGoalCall("retarget-done", "complete"))
			}
			return agenttest.FinalResponse("done")
		})
		entered, release := wireBlockingClassifier(sess)
		seedDueGoal(sess, objective)
		stop := drainEvents(sess)
		done := make(chan error, 1)
		go func() {
			_, err := sess.ProcessInputKind(tripwireCtx(t), goal.Render(objective), nil, EntryContinuation)
			done <- err
		}()
		<-entered
		if _, err := sess.SetGoal(tripwireCtx(t), replacement); err != nil {
			t.Fatal(err)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}
		requests := adapter.Requests()
		sess.Close()
		evs := stop()
		typed := 0
		for _, turn := range budgetHistory(sess) {
			if turn.Kind == schema.TurnSteering && turn.Message.Text() == goal.Render(replacement) {
				typed++
			}
		}
		if typed != 1 {
			t.Fatalf("typed deliveries of the replacement prompt = %d, want 1", typed)
		}
		for _, req := range requests {
			if requestTextContains(req, "stale-verdict-evidence-956ef840") {
				t.Fatal("the stale verdict's intervention reached the model")
			}
		}
		if lastGoalEnded(t, evs).Status != "complete" {
			t.Fatalf("goal ended status = %q, want complete", lastGoalEnded(t, evs).Status)
		}
	})

	t.Run("same text at the same clock while held still prompts anew", func(t *testing.T) {
		const objective = "assessment-same-text-objective"
		calls := 0
		sess, adapter, _ := newBudgetSession(t, SessionConfig{}, func(llm.Request) llm.Response {
			calls++
			if calls == 1 {
				return agenttest.ToolCallResponse(updateGoalCall("same-text-done", "complete"))
			}
			return agenttest.FinalResponse("done")
		})
		entered, release := wireBlockingClassifier(sess)
		seedDueGoal(sess, objective)
		stop := drainEvents(sess)
		done := make(chan error, 1)
		go func() {
			_, err := sess.ProcessInputKind(tripwireCtx(t), goal.Render(objective), nil, EntryContinuation)
			done <- err
		}()
		<-entered
		// Same objective text, same frozen clock value: only the live
		// generation distinguishes the replacement from the assessed goal.
		if err := sess.ClearGoal(); err != nil {
			t.Fatal(err)
		}
		if _, err := sess.SetGoal(tripwireCtx(t), objective); err != nil {
			t.Fatal(err)
		}
		close(release)
		if err := <-done; err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}
		requests := adapter.Requests()
		sess.Close()
		evs := stop()
		typed := 0
		for _, turn := range budgetHistory(sess) {
			if turn.Kind == schema.TurnSteering && turn.Message.Text() == goal.Render(objective) {
				typed++
			}
		}
		if typed != 1 {
			t.Fatalf("typed deliveries of the replacement prompt = %d, want 1 (the drive had not been admitted when the goal was replaced)", typed)
		}
		for _, req := range requests {
			if requestTextContains(req, "stale-verdict-evidence-956ef840") {
				t.Fatal("the stale verdict's intervention reached the model")
			}
		}
		if lastGoalEnded(t, evs).Status != "complete" {
			t.Fatalf("goal ended status = %q, want complete", lastGoalEnded(t, evs).Status)
		}
	})
}

// TestGoalHandoffSuppliedInputIsRetained pins the collision the supervision
// path risks: an externally driven EntryContinuation whose input is NOT a goal
// render must keep its supplied text verbatim — recorded once, never re-rendered
// from the active goal's objective, never suppressed — while the goal stays
// armed for its own next continuation.
func TestGoalHandoffSuppliedInputIsRetained(t *testing.T) {
	t.Parallel()
	const objective = "supplied-input-retention-objective"
	// Opaque test-controlled data standing in for the supervision path's
	// supplied EntryContinuation input: the assertions must not match product
	// copy, and any non-render text exercises the same admission contract.
	const supplied = "5b3b0f0e-supplied-continuation-8d21"
	sess, adapter, stop := newHandoffSession(t,
		func(req llm.Request) llm.Response { return agenttest.FinalResponse("nudge acknowledged") },
		func(req llm.Request) llm.Response {
			return agenttest.ToolCallResponse(updateGoalCall("supplied-done", "complete"))
		},
		func(req llm.Request) llm.Response { return agenttest.FinalResponse("complete") },
	)
	setObjective(t, sess, objective)

	if _, err := sess.ProcessInputKind(tripwireCtx(t), supplied, nil, EntryContinuation); err != nil {
		t.Fatal(err)
	}
	requests := adapter.Requests()
	sess.Close()
	evs := stop()
	if len(requests) != 3 {
		t.Fatalf("worker requests = %d, want 3 (the supplied turn plus the goal's own resumption)", len(requests))
	}
	if got := countMessageText(requests[0].Messages, supplied); got != 1 {
		t.Fatalf("supplied input deliveries in the request = %d, want 1", got)
	}
	suppliedRecords := 0
	renderRecords := 0
	for _, turn := range budgetHistory(sess) {
		if turn.Kind != schema.TurnSteering {
			continue
		}
		switch turn.Message.Text() {
		case supplied:
			suppliedRecords++
		case goal.Render(objective):
			renderRecords++
		}
	}
	if suppliedRecords != 1 {
		t.Fatalf("supplied input records = %d, want 1", suppliedRecords)
	}
	if renderRecords != 1 {
		t.Fatalf("goal render records after the supplied turn = %d, want 1 (the goal resumed on its own full prompt)", renderRecords)
	}
	if got := countGoalContinuations(evs); got != 2 {
		t.Fatalf("goal admissions = %d, want 2 (the supplied input's own plus the goal's resumption)", got)
	}
	if lastGoalEnded(t, evs).Status != "complete" {
		t.Fatalf("goal ended status = %q, want complete", lastGoalEnded(t, evs).Status)
	}
}

// TestGoalHandoffSuppliedInputSurvivesDueAssessment pins that a due progress
// assessment at a supplied continuation's admission applies its verdict without
// replacing the caller's input: the supervision path's nudge is the turn the
// model must see, and only the goal's own resumption re-renders.
func TestGoalHandoffSuppliedInputSurvivesDueAssessment(t *testing.T) {
	t.Parallel()
	const objective = "supplied-input-due-assessment-objective"
	const supplied = "f19d3c84-supplied-during-due-assessment-6a55"
	sess, adapter, stop := newHandoffSession(t,
		func(req llm.Request) llm.Response { return agenttest.FinalResponse("nudge acknowledged") },
		func(req llm.Request) llm.Response {
			return agenttest.ToolCallResponse(updateGoalCall("due-supplied-done", "complete"))
		},
		func(req llm.Request) llm.Response { return agenttest.FinalResponse("complete") },
	)
	evaluator := wireGoalClassifier(sess, goal.ProgressVerdict{Status: goal.ProgressProgressing, Evidence: "due-supplied-progress"})
	setObjective(t, sess, objective)
	store := sess.getOrCreateGoalStore()
	for range goal.ProgressCheckNonMutatingTurns {
		store.RecordContinuation(false, sess.sclock().Now())
	}

	if _, err := sess.ProcessInputKind(tripwireCtx(t), supplied, nil, EntryContinuation); err != nil {
		t.Fatal(err)
	}
	requests := adapter.Requests()
	sess.Close()
	evs := stop()
	if got := len(evaluator.Requests()); got != 1 {
		t.Fatalf("progress evaluations = %d, want 1 (the supplied admission ran the due assessment)", got)
	}
	if len(requests) != 3 {
		t.Fatalf("worker requests = %d, want 3 (the supplied turn plus the goal's own resumption)", len(requests))
	}
	if got := countMessageText(requests[0].Messages, supplied); got != 1 {
		t.Fatalf("supplied input deliveries in the request = %d, want 1", got)
	}
	suppliedRecords, renderRecords := 0, 0
	for _, turn := range budgetHistory(sess) {
		if turn.Kind != schema.TurnSteering {
			continue
		}
		switch turn.Message.Text() {
		case supplied:
			suppliedRecords++
		case goal.Render(objective):
			renderRecords++
		}
	}
	if suppliedRecords != 1 {
		t.Fatalf("supplied input records = %d, want 1", suppliedRecords)
	}
	if renderRecords != 1 {
		t.Fatalf("goal render records after the supplied turn = %d, want 1", renderRecords)
	}
	if got := countGoalContinuations(evs); got != 2 {
		t.Fatalf("goal admissions = %d, want 2", got)
	}
	if lastGoalEnded(t, evs).Status != "complete" {
		t.Fatalf("goal ended status = %q, want complete", lastGoalEnded(t, evs).Status)
	}
}

// TestGoalHandoffRetargetBeforeInterventionPublish pins the intervention's
// publication ordering: a replacement goal that wins the goal serializer after
// the verdict was applied must not receive the old verdict's stall steering.
func TestGoalHandoffRetargetBeforeInterventionPublish(t *testing.T) {
	t.Parallel()
	const objective = "intervention-publish-objective"
	const replacement = "intervention-replacement-objective"
	const evidence = "intervention-publish-evidence-1f4c"
	sess, adapter, stop := newHandoffSession(t,
		func(req llm.Request) llm.Response {
			return agenttest.ToolCallResponse(updateGoalCall("publish-retarget-done", "complete"))
		},
		func(req llm.Request) llm.Response { return agenttest.FinalResponse("done") },
	)
	evaluator := wireGoalClassifier(sess, goal.ProgressVerdict{
		Status:   goal.ProgressStalled,
		Evidence: evidence,
		NextStep: "intervention-publish-next-step",
	})
	sess.cfg.testOnly.beforeGoalInterventionPublish = func() {
		if _, err := sess.SetGoal(context.Background(), replacement); err != nil {
			t.Errorf("SetGoal in the publication window: %v", err)
		}
	}
	setObjective(t, sess, objective)
	store := sess.getOrCreateGoalStore()
	for range goal.ProgressCheckNonMutatingTurns {
		store.RecordContinuation(false, sess.sclock().Now())
	}

	if _, err := sess.ProcessInputKind(tripwireCtx(t), goal.Render(objective), nil, EntryContinuation); err != nil {
		t.Fatal(err)
	}
	requests := adapter.Requests()
	sess.Close()
	evs := stop()
	if got := len(evaluator.Requests()); got != 1 {
		t.Fatalf("progress evaluations = %d, want 1", got)
	}
	if len(requests) == 0 {
		t.Fatal("no worker requests captured")
	}
	if !requestTextContains(requests[0], goal.Render(replacement)) {
		t.Fatal("the first request did not carry the replacement goal's prompt after the retarget won the serializer")
	}
	for _, req := range requests {
		if requestTextContains(req, evidence) {
			t.Fatal("the stale verdict's intervention reached the model after the retarget won the serializer")
		}
		if requestTextContains(req, goal.Render(objective)) {
			t.Fatal("the old objective's prompt reached the model after the retarget won the serializer")
		}
	}
	snap := goalSnapshot(t, sess)
	if snap.Objective != replacement || snap.Status != goal.StatusComplete {
		t.Fatalf("goal after the publication-window retarget = %+v, want the completed replacement", snap)
	}
	if lastGoalEnded(t, evs).Status != "complete" {
		t.Fatalf("goal ended status = %q, want complete", lastGoalEnded(t, evs).Status)
	}
}

// TestGoalHandoffUncommittedDeliveryDoesNotArmSilentResume pins that a typed
// delivery whose transcript write recorded nothing must not arm the silent
// resume: a persisted session re-delivers the full prompt after the cut, while
// a live-only session (nothing to commit) still resumes silently.
func TestGoalHandoffUncommittedDeliveryDoesNotArmSilentResume(t *testing.T) {
	t.Parallel()
	const objective = "uncommitted-delivery-objective"

	drive := func(t *testing.T, cfg SessionConfig, arm func(t *testing.T, sess *Session)) ([]llm.Request, []events.SessionEvent) {
		t.Helper()
		calls := 0
		sess, adapter, _ := newBudgetSession(t, cfg, func(llm.Request) llm.Response {
			calls++
			switch {
			case calls <= 30:
				id := fmt.Sprintf("step-%d", calls)
				return nonterminalBudgetResponse(id, id)
			case calls == 31:
				return agenttest.ToolCallResponse(updateGoalCall("uncommitted-done", "complete"))
			default:
				return agenttest.FinalResponse("done")
			}
		})
		ctx := tripwireCtx(t)
		if err := sess.ensureClientMutationStore(); err != nil {
			t.Fatalf("ensureClientMutationStore: %v", err)
		}
		if _, err := sess.SetGoal(ctx, objective); err != nil {
			t.Fatal(err)
		}
		if arm != nil {
			arm(t, sess)
		}
		// drainEvents rather than the lossless consumer: the legs assert on
		// requests and events only, and ConsumeEventsLossless on a live-only
		// session wedges the worker drive (reported, out of scope here).
		stop := drainEvents(sess)
		if _, err := sess.ProcessInputKind(ctx, goal.Render(objective), nil, EntryContinuation); err != nil {
			t.Fatal(err)
		}
		requests := adapter.Requests()
		sess.Close()
		return requests, stop()
	}

	t.Run("persisted session re-delivers after an uncommitted typed delivery", func(t *testing.T) {
		t.Parallel()
		requests, evs := drive(t, SessionConfig{StateDir: t.TempDir()}, func(t *testing.T, sess *Session) {
			// A clean one-shot failure: the delivery's write lands nothing and
			// errors without leaving a partial line, so the writer stays
			// usable for every later append.
			fs := attachEnvironmentFailureFS(t, sess)
			fs.mu.Lock()
			fs.writeFailure = errors.New("injected goal-delivery write failure")
			// The admission appends the environment context before the typed
			// delivery, so aim the fault at the delivery's own line.
			fs.writesBeforeFailure = 1
			fs.transferBeforeWriteFailure = 0
			fs.mu.Unlock()
		})
		if len(requests) != 32 {
			t.Fatalf("worker requests = %d, want 32", len(requests))
		}
		warnings := 0
		for _, ev := range evs {
			if _, ok := ev.Data.(events.WarningData); ok {
				warnings++
			}
		}
		if warnings == 0 {
			t.Fatal("the poisoned transcript produced no write-failure warnings, so no delivery was left uncommitted")
		}
		if copies := countObjectiveUserMessages(requests[30], objective); copies != 2 {
			t.Fatalf("worker request 31: %d goal messages, want 2 (the uncommitted delivery re-delivered in full)", copies)
		}
		if got := countGoalContinuations(evs); got != 2 {
			t.Fatalf("goal admissions = %d, want 2 (the resume after the cut was a full admission)", got)
		}
		silentStarts := 0
		for _, ev := range evs {
			if data, ok := ev.Data.(events.TurnStartedData); ok && data.GoalResume {
				silentStarts++
			}
		}
		if silentStarts != 0 {
			t.Fatalf("silent goal resumes after an uncommitted typed delivery = %d, want 0", silentStarts)
		}
		if lastGoalEnded(t, evs).Status != "complete" {
			t.Fatalf("goal ended status = %q, want complete", lastGoalEnded(t, evs).Status)
		}
	})

	t.Run("live-only session still resumes silently", func(t *testing.T) {
		t.Parallel()
		requests, evs := drive(t, SessionConfig{}, nil)
		if len(requests) != 32 {
			t.Fatalf("worker requests = %d, want 32", len(requests))
		}
		if copies := countObjectiveUserMessages(requests[30], objective); copies != 1 {
			t.Fatalf("worker request 31: %d goal messages, want 1 (the live-only resume was silent)", copies)
		}
		if got := countGoalContinuations(evs); got != 1 {
			t.Fatalf("goal admissions = %d, want 1 (the live-only resume skipped the record)", got)
		}
		silentStarts := 0
		for _, ev := range evs {
			if data, ok := ev.Data.(events.TurnStartedData); ok && data.GoalResume {
				silentStarts++
			}
		}
		if silentStarts != 1 {
			t.Fatalf("silent goal resumes on the live-only session = %d, want 1", silentStarts)
		}
	})
}

// TestGoalHandoffSupervisionHookVetoResumes pins that a Stop hook's continue:false
// veto owns the input — no autonomous continuation runs behind it, the goal
// survives for the user — and the next drive resumes the work with the full
// reminder.
func TestGoalHandoffSupervisionHookVetoResumes(t *testing.T) {
	t.Parallel()
	const objective = "hook-veto-resume-objective"
	workDir := t.TempDir()
	blockFlag := filepath.Join(workDir, "keep_stopping.flag")
	if err := os.WriteFile(blockFlag, []byte("1"), 0o600); err != nil {
		t.Fatalf("write block flag: %v", err)
	}
	hookCmd := fmt.Sprintf(`if [ -f %q ]; then printf '%%s' '{"continue":false,"stopReason":"handoff_veto_956ef840"}'; fi`, blockFlag)
	hooksJSON, err := json.Marshal(map[string]any{
		"hooks": map[string]any{
			"Stop": []any{
				map[string]any{"hooks": []any{map[string]any{"type": "command", "command": hookCmd}}},
			},
		},
	})
	if err != nil {
		t.Fatalf("encode hooks.json: %v", err)
	}
	pluginDir := writePluginHooks(t, "handoff-hook-veto-plugin", string(hooksJSON))
	calls := 0
	steps := []func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			calls++
			return agenttest.ToolCallResponse(communicateCall("veto-1", "vetoed reply"))
		},
		func(req llm.Request) llm.Response {
			calls++
			return agenttest.ToolCallResponse(updateGoalCall("veto-2", "complete"))
		},
		func(req llm.Request) llm.Response {
			calls++
			return agenttest.FinalResponse("resumed and complete")
		},
	}
	c := llm.NewClient()
	adapter := newFakeAdapter("openai", steps...)
	c.Register(adapter)
	sess := newSession(t, withClient(c), withDir(workDir), withConfig(SessionConfig{
		StateDir:   t.TempDir(),
		PluginDirs: []string{pluginDir},
		testOnly:   testConfig{skipGitSnapshot: true},
	}))
	setObjective(t, sess, objective)
	collect := drainEvents(sess)

	if _, err := sess.ProcessInputKind(tripwireCtx(t), goal.Render(objective), nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind(vetoed): %v", err)
	}
	if calls != 1 {
		t.Fatalf("model calls behind the hook veto = %d, want 1", calls)
	}
	if snap := goalSnapshot(t, sess); snap.Status != goal.StatusActive {
		t.Fatalf("goal behind the hook veto = %q, want active", snap.Status)
	}

	if err := os.Remove(blockFlag); err != nil {
		t.Fatalf("remove block flag: %v", err)
	}
	if _, err := sess.ProcessInputKind(tripwireCtx(t), goal.Render(objective), nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind(resumed): %v", err)
	}
	sess.Close()
	evs := collect()
	if calls != 3 {
		t.Fatalf("model calls after resume = %d, want 3", calls)
	}
	if lastGoalEnded(t, evs).Status != "complete" {
		t.Fatalf("goal ended status = %q, want complete", lastGoalEnded(t, evs).Status)
	}
}

// TestGoalHandoffSupervision drives the real agent/subagents.go supervision
// recovery: a steer that lands while the child works is recovered by the
// handoff nudge turn, which rides EntryContinuation exactly like a goal
// continuation. The supplied nudge input must reach the model exactly once,
// carry the recovered steering, and end with a terminal communication.
func TestGoalHandoffSupervision(t *testing.T) {
	const steerText = "steer while the child works"
	fixture := newColdDelegateFixture(t, "")
	var root *Session
	fixture.adapter.setSteps([]func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response { return agenttest.FinalResponse("warm result") },
		func(req llm.Request) llm.Response {
			if _, err := root.delegateController.Steer(
				context.Background(),
				rootDelegateActor(root.delegateRootSessionID),
				fixture.delegateID,
				steerText,
			); err != nil {
				t.Errorf("steer the working child: %v", err)
			}
			return agenttest.FinalResponse("work in progress")
		},
		func(req llm.Request) llm.Response { return agenttest.FinalResponse("nudge acknowledged") },
	})
	root = restoreSupervisionRoot(t, fixture, nil)
	sub := warmStableSupervisionDelegate(t, root, fixture)
	waitForStableSupervisionRun(t, root, fixture.childID)

	sendAndAcknowledge(t, root, fixture.delegateID, "work")
	waitForStableSupervisionRun(t, root, fixture.childID, fixture.adapter)

	requests := fixture.adapter.Requests()
	if len(requests) != 3 {
		t.Fatalf("child requests = %d, want 3 (warm, work, nudge)", len(requests))
	}
	// The supervision recovery types exactly one continuation record: a
	// nonempty steering turn carrying the GoalContinuation marker. Identify it
	// structurally and require its own payload — whatever the run supplied —
	// to reach the model exactly once, so the assertion never matches copy.
	var suppliedPayload string
	typedContinuations := 0
	for _, turn := range budgetHistory(sub.sess) {
		if turn.Kind == schema.TurnSteering && turn.GoalContinuation != nil && turn.Message.Text() != "" {
			typedContinuations++
			suppliedPayload = turn.Message.Text()
		}
	}
	if typedContinuations != 1 {
		t.Fatalf("typed continuation records in the child history = %d, want 1", typedContinuations)
	}
	if suppliedPayload == "" {
		t.Fatal("the typed continuation record carries no model input")
	}
	if got := countMessageText(requests[2].Messages, suppliedPayload); got != 1 {
		t.Fatalf("supplied continuation deliveries in the recovery request = %d, want 1", got)
	}
	if !requestTextContains(requests[2], steerText) {
		t.Fatal("the recovered steering never reached the model")
	}
}
