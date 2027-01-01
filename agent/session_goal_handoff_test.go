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
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// wantEq fails the test unless got equals want, naming the measured quantity.
func wantEq[T comparable](t *testing.T, what string, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

// scriptedSteps turns fixed responses into adapter steps.
func scriptedSteps(responses ...llm.Response) []func(llm.Request) llm.Response {
	steps := make([]func(llm.Request) llm.Response, len(responses))
	for i, resp := range responses {
		steps[i] = func(llm.Request) llm.Response { return resp }
	}
	return steps
}

// processHandoff drives one EntryContinuation and fails the test on error.
func processHandoff(ctx context.Context, t *testing.T, sess *Session, input string) {
	t.Helper()
	if _, err := sess.ProcessInputKind(ctx, input, nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind: %v", err)
	}
}

// countGoalResumes counts silent goal resumptions announced on the execution
// start event rather than by a typed continuation.
func countGoalResumes(evs []events.SessionEvent) int {
	n := 0
	for _, ev := range evs {
		if data, ok := ev.Data.(events.TurnStartedData); ok && data.GoalResume {
			n++
		}
	}
	return n
}

// requireGoalEnded asserts exactly one goal ended event with the given status.
func requireGoalEnded(t *testing.T, evs []events.SessionEvent, status string) {
	t.Helper()
	wantEq(t, "goal ends", countGoalEnded(evs), 1)
	wantEq(t, "goal ended status", lastGoalEnded(t, evs).Status, status)
}

// sessionTranscriptPath is the durable transcript a session with a StateDir
// owns, so record assertions read committed deliveries. The session must be
// closed (its writer flushed) before reading.
func sessionTranscriptPath(sess *Session) string {
	return transcriptPath(sess.stateDir, sess.ID())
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

// TestGoalRemindersFollowStops pins the long-run reminder cadence: silent
// resumptions after each scheduling cut never re-append the goal prompt, while
// the two full admissions type it and leave durable continuation records.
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
	// drainEventsLossless attaches the daemon's authoritative event consumer, so
	// the session mints durable turn ids the way a served session does, and returns
	// the collected events once the session has closed and drained.
	stop := drainEventsLossless(sess)
	ctx := tripwireCtx(t)
	if _, err := sess.SetGoal(ctx, objective); err != nil {
		t.Fatal(err)
	}
	processHandoff(ctx, t, sess, goal.Render(objective))
	requests := adapter.Requests()
	sess.Close()
	evs := stop()
	wantEq(t, "worker requests", len(requests), 68)
	requireGoalEnded(t, evs, "complete")
	for _, check := range []struct{ request, want int }{{1, 1}, {31, 1}, {61, 1}, {66, 1}, {67, 2}} {
		if copies := countObjectiveUserMessages(requests[check.request-1], objective); copies != check.want {
			t.Errorf("worker request %d: %d goal messages, want %d", check.request, copies, check.want)
		}
	}
	wantEq(t, "goal admissions with reminders", countGoalContinuations(evs), 2)
	// A silent resumption announces the execution instead: collect one
	// execution id per worker turn from both announce shapes.
	turnIDs := map[string]bool{}
	for _, ev := range evs {
		switch data := ev.Data.(type) {
		case events.TurnStartedData:
			if data.GoalResume {
				turnIDs[data.TurnID] = true
			}
		case events.GoalContinuationData:
			turnIDs[data.StableTurnID] = true
		}
	}
	wantEq(t, "silent goal resumes", countGoalResumes(evs), 2)
	wantEq(t, "distinct execution ids (one per worker turn)", len(turnIDs), 4)
	// Only the two full admissions typed the rendered prompt, and only they
	// left a durable continuation record: read the persisted transcript the
	// writer committed, not the resident history, and require each record's
	// payload and turn id to match a full admission's event.
	rendered := goal.Render(objective)
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), sessionTranscriptPath(sess), sess.stateDir)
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
	wantEq(t, "persisted typed goal deliveries", len(typedIDs), 2)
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
	wantEq(t, "progress evaluation requests", len(evaluator.Requests()), 1)
	requireTailKeepsToolResult(t, requests[30], "step-30")
	requireTailKeepsToolResult(t, requests[60], "step-60")
}

// enqueueFilteredWatchTick queues a watch tick whose timer does not exist, so
// the drain picks a notification wake that filters to nothing at delivery: the
// wake admits no turn and makes no boundary decision.
func enqueueFilteredWatchTick(sess *Session) {
	sess.enqueueJobNotification(delivery.JobNotification{
		Kind:    delivery.JobNotificationKindWatch,
		WatchID: "handoff-dead-watch",
		JobID:   "handoff-dead-watch-job",
	})
}

// Capture long handoffs synchronously. The best-effort channel can drop
// events, and an authoritative reader requires a durable turn journal.
func newHandoffSession(t *testing.T, steps ...func(req llm.Request) llm.Response) (*Session, *fakeAdapter, func() []events.SessionEvent) {
	t.Helper()
	adapter := newFakeAdapter("openai", steps...)
	var recorder sessionEventRecorder
	cfg := SessionConfig{spawn: spawnConfig{descendantEvent: recorder.record}}
	sess := newSession(t, withClient(llm.NewClient()), withAdapter(adapter), withDir(t.TempDir()), withConfig(cfg))
	return sess, adapter, recorder.snapshot
}

func setObjective(t *testing.T, sess *Session, objective string) {
	t.Helper()
	sess.getOrCreateGoalStore().Set(objective, sess.sclock().Now())
}

// --- Reminder cadence and continuation handoff ---

// After a user turn makes progress, the drain hands off to a steering turn.
// Completing the goal on that turn stops the loop and reports completion once.
func TestGoalLoopRunsContinuationToComplete(t *testing.T) {
	t.Parallel()
	sess, _, stop := newHandoffSession(t, scriptedSteps(
		agenttest.ToolCallResponse(writeFileCall("w1", "progress.txt", "work")),
		agenttest.FinalResponse("did some work"),
		agenttest.ToolCallResponse(updateGoalCall("g1", "complete")),
		agenttest.FinalResponse("goal achieved"),
	)...)

	sess.getOrCreateGoalStore().Set("demo objective", time.Now())

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "begin", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	// The continuation turn(s) must have entered history as steering, not as user
	// input. Capture this before Close so the assertion reflects the loop's turns.
	sess.mu.Lock()
	var sawSteeringContinuation bool
	for _, turn := range sess.history {
		if turn.Kind == schema.TurnSteering {
			sawSteeringContinuation = true
			break
		}
	}
	historyKinds := turnKinds(sess.history)
	sess.mu.Unlock()

	sess.Close()
	evs := stop()

	gotContinuations := countGoalContinuations(evs)
	if gotContinuations < 1 {
		t.Fatalf("count(EventGoalContinuation) = %d, want >= 1 (the gate must have run a continuation); history kinds=%s", gotContinuations, historyKinds)
	}
	if got := countGoalEnded(evs); got != 1 {
		t.Fatalf("count(EventGoalEnded) = %d, want exactly 1", got)
	}
	ended := lastGoalEnded(t, evs)
	if ended.Status != "complete" {
		t.Fatalf("EventGoalEnded.Status = %q, want %q", ended.Status, "complete")
	}
	t.Logf("PROOF: count(EventGoalContinuation)=%d (>=1); EventGoalEnded{Status:%q Iterations:%d}; history kinds=%s",
		gotContinuations, ended.Status, ended.Iterations, historyKinds)
	if !sawSteeringContinuation {
		t.Fatalf("continuation turn should be schema.TurnSteering, not a user turn; history kinds=%s", historyKinds)
	}
}

// handoffCase is one in-drain wake scenario: steps drive the adapter, inject
// fires inside the adapter at injectAt, and setup arms the session before the
// drive.
type handoffCase struct {
	name             string
	objective        string
	steps            []func(llm.Request) llm.Response
	injectAt         int
	inject           func(t *testing.T, sess *Session)
	inputCtx         func(t *testing.T) context.Context
	setup            func(t *testing.T, sess *Session)
	wantRequests     int
	copiesAt         int
	wantCopies       int
	checkAdmissions  bool
	wantAdmissions   int
	wantNotification bool
	wantComplete     bool
	wantPendingAsk   int
	wantActive       bool
}

func runHandoffCase(t *testing.T, tc handoffCase) {
	t.Run(tc.name, func(t *testing.T) {
		t.Parallel()
		sess, adapter, stop := newHandoffSession(t, tc.steps...)
		setObjective(t, sess, tc.objective)
		if tc.injectAt >= 0 {
			base := adapter.stepAt(tc.injectAt)
			adapter.setStepAt(tc.injectAt, func(req llm.Request) llm.Response {
				tc.inject(t, sess)
				return base(req)
			})
		}
		if tc.setup != nil {
			tc.setup(t, sess)
		}
		ctx := tripwireCtx(t)
		if tc.inputCtx != nil {
			ctx = tc.inputCtx(t)
		}
		processHandoff(ctx, t, sess, goal.Render(tc.objective))
		requests := adapter.Requests()
		sess.Close()
		evs := stop()
		wantEq(t, "worker requests", len(requests), tc.wantRequests)
		if tc.copiesAt > 0 {
			wantEq(t, fmt.Sprintf("worker request %d goal messages", tc.copiesAt),
				countObjectiveUserMessages(requests[tc.copiesAt-1], tc.objective), tc.wantCopies)
		}
		if tc.wantNotification && !requestsContain(requests, "<job-notification") {
			t.Fatal("the delivered wake never reached the model")
		}
		if tc.checkAdmissions {
			wantEq(t, "goal admissions with reminders", countGoalContinuations(evs), tc.wantAdmissions)
		}
		if tc.wantComplete {
			requireGoalEnded(t, evs, "complete")
		}
		if tc.wantPendingAsk > 0 {
			wantEq(t, "pending questions", sess.askPendingCount(), tc.wantPendingAsk)
		}
		if tc.wantActive {
			if snap := goalSnapshot(t, sess); snap.Status != goal.StatusActive {
				t.Fatalf("goal status = %q, want active", snap.Status)
			}
		}
	})
}

// TestGoalHandoffInterleaving pins which in-drain events let the next inline
// continuation run silently and which force the full typed reminder back in.
func TestGoalHandoffInterleaving(t *testing.T) {
	t.Parallel()

	capSteps := make([]func(llm.Request) llm.Response, 33)
	for i := range capSteps {
		id := fmt.Sprintf("cf-%d", i)
		capSteps[i] = func(llm.Request) llm.Response { return nonterminalBudgetResponse(id, id) }
	}
	capSteps[30] = func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(updateGoalCall("cf-done", "complete"))
	}
	capSteps[31] = func(llm.Request) llm.Response { return agenttest.FinalResponse("complete") }
	capSteps[32] = func(llm.Request) llm.Response { return agenttest.FinalResponse("spare") }
	faults := map[string]error{"yield_observer": errors.New("observer yield")}

	cases := []handoffCase{
		{
			name:            "filtered wake after cap adds no prompt",
			objective:       "handoff-cap-filtered-objective",
			steps:           capSteps,
			injectAt:        29,
			inject:          func(_ *testing.T, sess *Session) { enqueueFilteredWatchTick(sess) },
			wantRequests:    32,
			copiesAt:        31,
			wantCopies:      1,
			checkAdmissions: true,
			wantAdmissions:  1,
			wantComplete:    true,
		},
		{
			name:      "filtered wake after stop still re-prompts",
			objective: "handoff-stop-filtered-objective",
			steps: scriptedSteps(
				nonterminalBudgetResponse("sf-1", "sf-1"),
				agenttest.FinalResponse("stopped"),
				agenttest.ToolCallResponse(updateGoalCall("sf-done", "complete")),
				agenttest.FinalResponse("complete"),
			),
			injectAt:        1,
			inject:          func(_ *testing.T, sess *Session) { enqueueFilteredWatchTick(sess) },
			wantRequests:    4,
			copiesAt:        3,
			wantCopies:      2,
			checkAdmissions: true,
			wantAdmissions:  2,
		},
		{
			name:      "delivered wake ending in a final reply re-prompts",
			objective: "handoff-delivered-wake-objective",
			steps: scriptedSteps(
				nonterminalBudgetResponse("dw-1", "dw-1"),
				nonterminalBudgetResponse("dw-2", "dw-2"),
				agenttest.FinalResponse("ack reminder"),
				agenttest.ToolCallResponse(updateGoalCall("dw-done", "complete")),
				agenttest.FinalResponse("complete"),
			),
			injectAt: 1,
			inject: func(t *testing.T, sess *Session) {
				enqueueCompletedJobNotification(t, sess, "job_handoff_delivered")
			},
			wantRequests:     5,
			wantNotification: true,
			copiesAt:         4,
			wantCopies:       2,
			checkAdmissions:  true,
			wantAdmissions:   2,
		},
		{
			name:      "observer yield before more work adds no prompt",
			objective: "handoff-observer-yield-objective",
			steps: []func(llm.Request) llm.Response{
				func(llm.Request) llm.Response { return nonterminalBudgetResponse("oy-1", "oy-1") },
				func(llm.Request) llm.Response {
					delete(faults, "yield_observer")
					return agenttest.ToolCallResponse(updateGoalCall("oy-done", "complete"))
				},
				func(llm.Request) llm.Response { return agenttest.FinalResponse("complete") },
			},
			injectAt: -1,
			inputCtx: func(t *testing.T) context.Context {
				return context.WithValue(tripwireCtx(t), sessionLifecycleFaultsKey{}, faults)
			},
			wantRequests:    3,
			copiesAt:        2,
			wantCopies:      1,
			checkAdmissions: true,
			wantAdmissions:  1,
			wantComplete:    true,
		},
		{
			name:           "pending ask runs no autonomous request",
			objective:      "handoff-pending-ask-objective",
			steps:          scriptedSteps(agenttest.ToolCallResponse(agenttest.AskUserCall("handoff-ask", agenttest.AskUserArgsValid()))),
			injectAt:       -1,
			wantRequests:   1,
			wantPendingAsk: 1,
			wantActive:     true,
		},
		{
			name:      "parked steering runs no autonomous request",
			objective: "handoff-parked-steering-objective",
			injectAt:  -1,
			setup: func(t *testing.T, sess *Session) {
				if _, err := sess.trySteerEnqueue("parked handoff steer", nil, nil, events.SteeringSourceUser, ""); err != nil {
					t.Fatal(err)
				}
				sess.parkSteering()
			},
			wantRequests: 0,
			wantActive:   true,
		},
	}
	for _, tc := range cases {
		runHandoffCase(t, tc)
	}
}

// --- Live assessment, supplied input and retargeting ---

// wireBlockingClassifier registers a scripted evaluator whose one step blocks
// until the test releases it, so the goal can be replaced while the assessment
// holds its pre-replacement snapshot.
func wireBlockingClassifier(sess *Session) (entered, release chan struct{}) {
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

// seedDueFolds pre-loads the non-mutating folds so the next admitted
// continuation runs a due progress evaluation.
func seedDueFolds(sess *Session) {
	store := sess.getOrCreateGoalStore()
	for range goal.ProgressCheckNonMutatingTurns {
		store.RecordContinuation(false, sess.sclock().Now())
	}
}

// TestGoalHandoffDuringAssessment pins live generation ownership while the
// cheap-model progress evaluation is in flight: a clear or replacement made
// during the assessment invalidates the old verdict and fold, even when the
// replacement carries the same objective text at the same clock value.
func TestGoalHandoffDuringAssessment(t *testing.T) {
	t.Parallel()
	const objective = "assessment-objective"
	const replacement = "assessment-replacement-objective"
	cases := []struct {
		name         string
		mutate       func(t *testing.T, sess *Session)
		wantRequests int
		typed        string
		wantClear    bool
		wantGoal     string
		wantEnded    bool
	}{
		{
			name: "clear while held runs no worker request",
			mutate: func(t *testing.T, sess *Session) {
				if err := sess.ClearGoal(); err != nil {
					t.Fatal(err)
				}
			},
			wantClear: true,
		},
		{
			name: "retarget while held prompts the new goal once",
			mutate: func(t *testing.T, sess *Session) {
				if _, err := sess.SetGoal(tripwireCtx(t), replacement); err != nil {
					t.Fatal(err)
				}
			},
			wantRequests: -1,
			typed:        goal.Render(replacement),
			wantGoal:     replacement,
			wantEnded:    true,
		},
		{
			name: "same text at the same clock while held still prompts anew",
			mutate: func(t *testing.T, sess *Session) {
				// Same objective text, same frozen clock value: only the live
				// generation distinguishes the replacement from the assessed goal.
				if err := sess.ClearGoal(); err != nil {
					t.Fatal(err)
				}
				if _, err := sess.SetGoal(tripwireCtx(t), objective); err != nil {
					t.Fatal(err)
				}
			},
			wantRequests: -1,
			typed:        goal.Render(objective),
			wantEnded:    true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			calls := 0
			sess, adapter, _ := newBudgetSession(t, SessionConfig{}, func(llm.Request) llm.Response {
				calls++
				if calls == 1 {
					return agenttest.ToolCallResponse(updateGoalCall("assessment-done", "complete"))
				}
				return agenttest.FinalResponse("done")
			})
			entered, release := wireBlockingClassifier(sess)
			setObjective(t, sess, objective)
			seedDueFolds(sess)
			stop := drainEvents(sess)
			done := make(chan error, 1)
			go func() {
				_, err := sess.ProcessInputKind(tripwireCtx(t), goal.Render(objective), nil, EntryContinuation)
				done <- err
			}()
			<-entered
			tc.mutate(t, sess)
			close(release)
			if err := <-done; err != nil {
				t.Fatalf("ProcessInputKind: %v", err)
			}
			requests := adapter.Requests()
			sess.Close()
			evs := stop()
			if tc.wantRequests >= 0 {
				wantEq(t, "worker requests after the intervention", len(requests), tc.wantRequests)
			}
			if tc.wantClear {
				if _, ok := sess.getOrCreateGoalStore().Snapshot(); ok {
					t.Fatal("goal still present after ClearGoal")
				}
				wantEq(t, "goal ended events after a clear during assessment", countGoalEnded(evs), 0)
			}
			if tc.typed != "" {
				wantEq(t, "typed deliveries of the replacement prompt", countBudgetSteering(budgetHistory(sess), tc.typed), 1)
				for _, req := range requests {
					if requestContainsText(req, "stale-verdict-evidence-956ef840") {
						t.Fatal("the stale verdict's intervention reached the model")
					}
				}
			}
			if tc.wantGoal != "" {
				snap := goalSnapshot(t, sess)
				if snap.Objective != tc.wantGoal || snap.Status != goal.StatusComplete {
					t.Fatalf("goal after the publication-window retarget = %+v, want the completed replacement", snap)
				}
			}
			if tc.wantEnded {
				requireGoalEnded(t, evs, "complete")
			}
		})
	}
}

// runSuppliedHandoff drives an externally supplied EntryContinuation against
// an armed goal and pins that the supplied text survives verbatim, recorded
// once, while the goal resumes on its own rendered prompt.
func runSuppliedHandoff(t *testing.T, objective, supplied string, dueAssessment bool) {
	t.Helper()
	sess, adapter, stop := newHandoffSession(t, scriptedSteps(
		agenttest.FinalResponse("nudge acknowledged"),
		agenttest.ToolCallResponse(updateGoalCall("supplied-done", "complete")),
		agenttest.FinalResponse("complete"),
	)...)
	var evaluator *goalEvalDispatchAdapter
	if dueAssessment {
		evaluator = wireGoalClassifier(sess, goal.ProgressVerdict{Status: goal.ProgressProgressing, Evidence: "due-supplied-progress"})
	}
	setObjective(t, sess, objective)
	if dueAssessment {
		seedDueFolds(sess)
	}
	processHandoff(tripwireCtx(t), t, sess, supplied)
	requests := adapter.Requests()
	sess.Close()
	evs := stop()
	if evaluator != nil {
		wantEq(t, "progress evaluations", len(evaluator.Requests()), 1)
	}
	wantEq(t, "worker requests (the supplied turn plus the goal's own resumption)", len(requests), 3)
	wantEq(t, "supplied input deliveries in the request", countMessageText(requests[0].Messages, supplied), 1)
	history := budgetHistory(sess)
	wantEq(t, "supplied input records", countBudgetSteering(history, supplied), 1)
	wantEq(t, "goal render records after the supplied turn", countBudgetSteering(history, goal.Render(objective)), 1)
	wantEq(t, "goal admissions (the supplied input's own plus the goal's resumption)", countGoalContinuations(evs), 2)
	requireGoalEnded(t, evs, "complete")
}

// TestGoalHandoffSuppliedInputIsRetained pins that an externally driven
// EntryContinuation whose input is NOT a goal render keeps its supplied text
// verbatim — recorded once, never re-rendered from the objective — while the
// goal stays armed for its own next continuation.
func TestGoalHandoffSuppliedInputIsRetained(t *testing.T) {
	t.Parallel()
	runSuppliedHandoff(t, "supplied-input-retention-objective", "5b3b0f0e-supplied-continuation-8d21", false)
}

// TestGoalHandoffSuppliedInputSurvivesDueAssessment pins that a due progress
// assessment at a supplied continuation's admission applies its verdict without
// replacing the caller's input: the supervision nudge is the turn the model
// must see, and only the goal's own resumption re-renders.
func TestGoalHandoffSuppliedInputSurvivesDueAssessment(t *testing.T) {
	t.Parallel()
	runSuppliedHandoff(t, "supplied-input-due-assessment-objective", "f19d3c84-supplied-during-due-assessment-6a55", true)
}

// TestGoalHandoffRetargetBeforeInterventionPublish pins the intervention's
// publication ordering: a replacement goal that wins the goal serializer after
// the verdict was applied must not receive the old verdict's stall steering.
func TestGoalHandoffRetargetBeforeInterventionPublish(t *testing.T) {
	t.Parallel()
	const objective = "intervention-publish-objective"
	const replacement = "intervention-replacement-objective"
	const evidence = "intervention-publish-evidence-1f4c"
	sess, adapter, stop := newHandoffSession(t, scriptedSteps(
		agenttest.ToolCallResponse(updateGoalCall("publish-retarget-done", "complete")),
		agenttest.FinalResponse("done"),
	)...)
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
	seedDueFolds(sess)
	processHandoff(tripwireCtx(t), t, sess, goal.Render(objective))
	requests := adapter.Requests()
	sess.Close()
	evs := stop()
	wantEq(t, "progress evaluations", len(evaluator.Requests()), 1)
	if len(requests) == 0 {
		t.Fatal("no worker requests captured")
	}
	if !requestContainsText(requests[0], goal.Render(replacement)) {
		t.Fatal("the first request did not carry the replacement goal's prompt after the retarget won the serializer")
	}
	for _, req := range requests {
		if requestContainsText(req, evidence) {
			t.Fatal("the stale verdict's intervention reached the model after the retarget won the serializer")
		}
		if requestContainsText(req, goal.Render(objective)) {
			t.Fatal("the old objective's prompt reached the model after the retarget won the serializer")
		}
	}
	snap := goalSnapshot(t, sess)
	if snap.Objective != replacement || snap.Status != goal.StatusComplete {
		t.Fatalf("goal after the publication-window retarget = %+v, want the completed replacement", snap)
	}
	requireGoalEnded(t, evs, "complete")
}

// --- Durable delivery and supervision handoff ---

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
		// Observe events synchronously: a drain goroutine over the event channel
		// is best-effort when nothing authoritative reads it, so a lagging reader
		// loses later events such as the silent resume once the 256-event buffer
		// fills. The lossless consumer wedges a live-only session (reported, out
		// of scope here), so collect through the synchronous descendant hook.
		var (
			evMu sync.Mutex
			evs  []events.SessionEvent
		)
		sess.descendantEvent = func(ev events.SessionEvent) {
			evMu.Lock()
			evs = append(evs, ev)
			evMu.Unlock()
		}
		processHandoff(ctx, t, sess, goal.Render(objective))
		requests := adapter.Requests()
		sess.Close()
		evMu.Lock()
		defer evMu.Unlock()
		return requests, append([]events.SessionEvent(nil), evs...)
	}

	cases := []struct {
		name           string
		persisted      bool
		arm            func(t *testing.T, sess *Session)
		wantCopies     int
		wantAdmissions int
		wantResumes    int
		wantWarnings   bool
		wantEnded      bool
	}{
		{
			name:      "persisted session re-delivers after an uncommitted typed delivery",
			persisted: true,
			arm: func(t *testing.T, sess *Session) {
				// A clean one-shot failure: the delivery's write lands nothing and
				// errors without leaving a partial line, so the writer stays usable
				// for every later append. The admission appends the environment
				// context before the typed delivery, so aim the fault at the
				// delivery's own line.
				fs := attachEnvironmentFailureFS(t, sess)
				fs.mu.Lock()
				fs.writeFailure = errors.New("injected goal-delivery write failure")
				fs.writesBeforeFailure = 1
				fs.transferBeforeWriteFailure = 0
				fs.mu.Unlock()
			},
			wantCopies:     2,
			wantAdmissions: 2,
			wantWarnings:   true,
			wantEnded:      true,
		},
		{
			name:           "live-only session still resumes silently",
			wantCopies:     1,
			wantAdmissions: 1,
			wantResumes:    1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := SessionConfig{}
			if tc.persisted {
				cfg.StateDir = t.TempDir()
			}
			requests, evs := drive(t, cfg, tc.arm)
			wantEq(t, "worker requests", len(requests), 32)
			if tc.wantWarnings {
				warnings := 0
				for _, ev := range evs {
					if _, ok := ev.Data.(events.WarningData); ok {
						warnings++
					}
				}
				if warnings == 0 {
					t.Fatal("the poisoned transcript produced no write-failure warnings, so no delivery was left uncommitted")
				}
			}
			wantEq(t, "worker request 31 goal messages", countObjectiveUserMessages(requests[30], objective), tc.wantCopies)
			wantEq(t, "goal admissions", countGoalContinuations(evs), tc.wantAdmissions)
			wantEq(t, "silent goal resumes", countGoalResumes(evs), tc.wantResumes)
			if tc.wantEnded {
				requireGoalEnded(t, evs, "complete")
			}
		})
	}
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
	c := llm.NewClient()
	adapter := newFakeAdapter("openai", scriptedSteps(
		agenttest.ToolCallResponse(communicateCall("veto-1", "vetoed reply")),
		agenttest.ToolCallResponse(updateGoalCall("veto-2", "complete")),
		agenttest.FinalResponse("resumed and complete"),
	)...)
	c.Register(adapter)
	sess := newSession(t, withClient(c), withDir(workDir), withConfig(SessionConfig{
		StateDir:   t.TempDir(),
		PluginDirs: []string{pluginDir},
		testOnly:   testConfig{skipGitSnapshot: true},
	}))
	setObjective(t, sess, objective)
	stop := drainEvents(sess)

	processHandoff(tripwireCtx(t), t, sess, goal.Render(objective))
	wantEq(t, "model calls behind the hook veto", len(adapter.Requests()), 1)
	if snap := goalSnapshot(t, sess); snap.Status != goal.StatusActive {
		t.Fatalf("goal behind the hook veto = %q, want active", snap.Status)
	}

	if err := os.Remove(blockFlag); err != nil {
		t.Fatalf("remove block flag: %v", err)
	}
	processHandoff(tripwireCtx(t), t, sess, goal.Render(objective))
	requests := adapter.Requests()
	sess.Close()
	evs := stop()
	wantEq(t, "model calls after resume", len(requests), 3)
	requireGoalEnded(t, evs, "complete")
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
	waitForStableSupervisionRun(t, root, fixture.childID)

	requests := fixture.adapter.Requests()
	wantEq(t, "child requests (warm, work, nudge)", len(requests), 3)
	// The supervision recovery types exactly one continuation record: a
	// nonempty steering turn carrying the GoalContinuation marker. Identify it
	// structurally and require its own payload — whatever the run supplied —
	// to reach the model exactly once, so the assertion never matches copy.
	deliveries := typedGoalDeliveries(sub.sess)
	wantEq(t, "typed continuation records in the child history", len(deliveries), 1)
	suppliedPayload := deliveries[0]
	if suppliedPayload == "" {
		t.Fatal("the typed continuation record carries no model input")
	}
	wantEq(t, "supplied continuation deliveries in the recovery request", countMessageText(requests[2].Messages, suppliedPayload), 1)
	if !requestContainsText(requests[2], steerText) {
		t.Fatal("the recovered steering never reached the model")
	}
}
