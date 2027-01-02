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
	"primeradiant.com/evener/appwire"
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

// armRetargetDuringAssessment seeds an active goal whose in-flight classifier
// call retargets the goal, then returns a stale stalled verdict for the old
// objective, with an intervention pre-armed so the stale verdict would block if
// not dropped.
func armRetargetDuringAssessment(t *testing.T, objective, replacement string) *Session {
	t.Helper()
	var sess *Session
	var once sync.Once
	evalSteps := []func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			once.Do(func() {
				_, _ = sess.SetGoal(context.Background(), replacement)
			})
			return goalEvalResponse(goal.ProgressStalled, "stale stall for old goal", "", "old_stall")
		},
	}
	sess, _ = newGoalClassifierSession(t, nil, evalSteps)
	sess.getOrCreateGoalStore().Set(objective, time.Now())
	store := sess.getOrCreateGoalStore()
	store.RecordContinuation(false, time.Now())
	store.ApplyProgressAssessment(goal.ProgressVerdict{Status: goal.ProgressStalled, Evidence: "prior"}, time.Now())
	store.RecordContinuation(false, time.Now())
	return sess
}

func goalReadFileCall(id, path string) llm.ToolCallData {
	args, _ := json.Marshal(map[string]any{"file_path": path})
	return llm.ToolCallData{ID: id, Name: "read_file", Arguments: args, Type: "function"}
}

func TestEvaluateGoalProgressWireContractAndLockFreedom(t *testing.T) {
	t.Parallel()
	var sess *Session
	var gotReq llm.Request
	evalStep := func(req llm.Request) llm.Response {
		gotReq = req
		// Must not deadlock: evaluateGoalProgress runs outside s.mu and goalUpdateMu.
		_ = sess.Meta()
		_, _, _ = sess.GoalStatus()
		return goalEvalResponse(goal.ProgressProgressing, "new evidence", "", "")
	}
	var evalAdapter *goalEvalDispatchAdapter
	sess, evalAdapter = newGoalClassifierSession(t, nil, []func(llm.Request) llm.Response{evalStep})
	sess.getOrCreateGoalStore().Set("audit codebase", time.Now())

	eval, ok := sess.getOrCreateGoalStore().EvaluationSnapshot()
	if !ok {
		t.Fatal("precondition: active goal")
	}
	verdict, err := sess.evaluateGoalProgress(context.Background(), eval, false)
	if err != nil {
		t.Fatalf("evaluateGoalProgress: %v", err)
	}
	if verdict.Status != goal.ProgressProgressing {
		t.Fatalf("verdict = %+v, want progressing", verdict)
	}
	if len(evalAdapter.Requests()) != 1 {
		t.Fatalf("eval requests = %d, want 1", len(evalAdapter.Requests()))
	}
	if len(gotReq.Tools) != 0 || !gotReq.RequireNoTools {
		t.Fatalf("classifier must be tool-free: tools=%d requireNoTools=%v", len(gotReq.Tools), gotReq.RequireNoTools)
	}
	if gotReq.ResponseFormat == nil || gotReq.ResponseFormat.Type != "json_schema" || !gotReq.ResponseFormat.Strict {
		t.Fatalf("ResponseFormat = %+v, want strict json_schema", gotReq.ResponseFormat)
	}
	if gotReq.ReasoningEffort == nil || *gotReq.ReasoningEffort != llm.ReasoningEffortNone {
		t.Fatalf("ReasoningEffort = %v, want none", gotReq.ReasoningEffort)
	}
	if len(gotReq.Messages) != 2 || gotReq.Messages[0].Role != llm.RoleSystem || gotReq.Messages[1].Role != llm.RoleUser {
		t.Fatalf("messages = %d roles=[...], want System + single flattened User", len(gotReq.Messages))
	}

	// An objective exceeding the classifier budget must fail open as
	// uncertain without calling the classifier on a clipped objective.
	oversizedEval := eval
	oversizedEval.Objective = strings.Repeat("oversized plan ", 2000) + "TAIL_REQ"
	oversizedVerdict, err := sess.evaluateGoalProgress(context.Background(), oversizedEval, false)
	if err != nil {
		t.Fatalf("evaluateGoalProgress(oversized): %v", err)
	}
	if oversizedVerdict.Status != goal.ProgressUncertain {
		t.Fatalf("oversized objective verdict = %q, want %q", oversizedVerdict.Status, goal.ProgressUncertain)
	}
	if len(evalAdapter.Requests()) != 1 {
		t.Fatalf("oversized objective must not invoke classifier; requests = %d, want 1", len(evalAdapter.Requests()))
	}
}

func TestGoalProgressClassifier_ReadOnlyResearchCompletesWithoutBlocking(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	for i := range 7 {
		name := fmt.Sprintf("module_%d.txt", i)
		if err := os.WriteFile(filepath.Join(workDir, name), []byte(fmt.Sprintf("facts_%d", i)), 0o644); err != nil {
			t.Fatalf("write fixture %s: %v", name, err)
		}
	}

	// 7 read-only continuation turns reading distinct files, then complete.
	var mainSteps []func(llm.Request) llm.Response
	for i := range 7 {
		file := filepath.Join(workDir, fmt.Sprintf("module_%d.txt", i))
		callID := fmt.Sprintf("r%d", i)
		commID := fmt.Sprintf("c%d", i)
		mainSteps = append(mainSteps,
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(goalReadFileCall(callID, file)) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall(commID, "noted")) },
		)
	}
	mainSteps = append(mainSteps,
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(updateGoalCall("ug1", "complete")) },
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c_done", "research complete"))
		},
	)

	// Classifier fires at turn 3 and turn 6 (every ProgressCheckNonMutatingTurns=3),
	// sees distinct file paths in tool arguments, and judges progressing.
	evalSteps := []func(llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			body := req.Messages[1].Text()
			if !strings.Contains(body, "module_0.txt") || !strings.Contains(body, "module_2.txt") {
				t.Errorf("turn 3 eval missing distinct file arguments")
			}
			return goalEvalResponse(goal.ProgressProgressing, "read distinct files 0..2", "", "")
		},
		func(req llm.Request) llm.Response {
			return goalEvalResponse(goal.ProgressProgressing, "read distinct files 3..5", "", "")
		},
	}

	sess, evalAdapter := newGoalClassifierSession(t, mainSteps, evalSteps, withDir(workDir))
	sess.getOrCreateGoalStore().Set("research all modules", time.Now())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInputKind(ctx, "continue", nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind: %v", err)
	}

	snap := goalSnapshot(t, sess)
	if snap.Status != goal.StatusComplete {
		t.Fatalf("read-only research goal status = %q (reason=%q), want complete", snap.Status, snap.StopReason)
	}
	if got := len(evalAdapter.Requests()); got != 2 {
		t.Fatalf("classifier calls = %d, want 2 (turns 3 and 6)", got)
	}
}

func TestGoalProgressClassifier_TwoStepInterventionRecoveryAndBlock(t *testing.T) {
	t.Parallel()

	t.Run("first stall steers and persists; recovery clears intervention and completes", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		mainSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c1", "attempt 1")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c2", "attempt 2")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c3", "attempt 3")) },
			// Turn 4 (after intervention): agent changes approach and edits a file.
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(writeFileCall("w1", "fixed.txt", "ok"))
			},
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c4", "pivoted")) },
			// Turn 5: completes goal.
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(updateGoalCall("ug1", "complete")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c5", "done")) },
		}
		evalSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressStalled, "sentinel_ev_first", "sentinel_next_pivot", "stall_key_1")
			},
			func(req llm.Request) llm.Response {
				body := req.Messages[1].Text()
				if !strings.Contains(body, "sentinel_ev_first") || !strings.Contains(body, "sentinel_next_pivot") || !strings.Contains(body, "fixed.txt") {
					t.Errorf("post-intervention eval missing hydrated history or prior intervention context")
				}
				return goalEvalResponse(goal.ProgressProgressing, "pivoted and wrote fixed.txt", "", "")
			},
		}

		sess, evalAdapter := newGoalClassifierSession(t, mainSteps, evalSteps, withStateDir(stateDir))
		sess.getOrCreateGoalStore().Set("fix the defect", time.Now())

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := sess.ProcessInputKind(ctx, "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}

		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusComplete {
			t.Fatalf("goal status = %q, want complete after recovery", snap.Status)
		}
		if got := len(evalAdapter.Requests()); got != 2 {
			t.Fatalf("classifier calls = %d, want 2 (turn 3 stall + turn 4 post-intervention)", got)
		}

		// Verify the intervention steering entered durable history with evidence
		// and next step (hydrate stubbed turns the same way readers do).
		sawIntervention := false
		var steering []string
		for _, turn := range sess.hydrateResidentTurns(func(t schema.Turn) bool { return t.Kind == schema.TurnSteering }) {
			txt := turn.Message.Text()
			steering = append(steering, txt)
			if strings.Contains(txt, "sentinel_ev_first") && strings.Contains(txt, "sentinel_next_pivot") {
				sawIntervention = true
				break
			}
		}
		if !sawIntervention {
			t.Fatalf("stall intervention steering turn missing evidence/next_step sentinels; steering turns=%q", steering)
		}
	})

	t.Run("persistent stall after intervention blocks with concrete impediment and persists", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		mainSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c1", "try 1")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c2", "try 2")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c3", "try 3")) },
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c4", "still stuck"))
			},
			func(llm.Request) llm.Response {
				t.Errorf("loop continued after persistent stall block")
				return llm.Response{}
			},
		}
		evalSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressStalled, "sentinel_initial_stall", "try alternate path", "blocked_key")
			},
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressStalled, "sentinel_persistent_impediment", "", "blocked_key")
			},
		}

		sess, _ := newGoalClassifierSession(t, mainSteps, evalSteps, withStateDir(stateDir))
		collect := drainEvents(sess)
		sess.getOrCreateGoalStore().Set("deploy staging", time.Now())

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := sess.ProcessInputKind(ctx, "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}

		snap := goalSnapshot(t, sess)
		if snap.Status != goal.StatusBlocked || snap.StopReason != "sentinel_persistent_impediment" {
			t.Fatalf("snapshot = %+v, want blocked with sentinel_persistent_impediment", snap)
		}
		meta, err := schema.LoadSessionMeta(stateDir, sess.ID())
		if err != nil {
			t.Fatalf("LoadSessionMeta: %v", err)
		}
		if meta.Goal == nil || meta.Goal.Status != string(goal.StatusBlocked) || meta.Goal.StopReason != "sentinel_persistent_impediment" {
			t.Fatalf("persisted goal = %+v, want blocked with concrete impediment", meta.Goal)
		}
		sess.Close()
		evs := collect()
		if got := countGoalEnded(evs); got != 1 {
			t.Fatalf("EventGoalEnded count = %d, want 1", got)
		}
		if d := lastGoalEnded(t, evs); d.Status != string(goal.StatusBlocked) || d.Reason != "sentinel_persistent_impediment" {
			t.Fatalf("EventGoalEnded = %+v, want blocked/sentinel_persistent_impediment", d)
		}
	})
}

func TestGoalProgressClassifier_PeriodicMutatingCheckAndFailOpen(t *testing.T) {
	t.Parallel()

	t.Run("periodic check fires at turn 8 during sustained mutating churn", func(t *testing.T) {
		t.Parallel()
		var mainSteps []func(llm.Request) llm.Response
		for i := range goal.ProgressCheckPeriodicTurns + 1 {
			wID := fmt.Sprintf("w%d", i)
			cID := fmt.Sprintf("c%d", i)
			body := fmt.Sprintf("churn-%d", i)
			mainSteps = append(mainSteps,
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(writeFileCall(wID, "churn.txt", body))
				},
				func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall(cID, "edited")) },
			)
		}
		evalSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressStalled, "churning same file without progress", "run tests and check failure", "edit_churn")
			},
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressStalled, "continued churning same file after intervention", "", "edit_churn")
			},
		}

		sess, evalAdapter := newGoalClassifierSession(t, mainSteps, evalSteps)
		sess.getOrCreateGoalStore().Set("make tests pass", time.Now())

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := sess.ProcessInputKind(ctx, "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}

		snap := goalSnapshot(t, sess)
		if snap.Status != goal.StatusBlocked {
			t.Fatalf("mutating churn goal status = %q, want blocked after periodic check + intervention", snap.Status)
		}
		if snap.Iterations != goal.ProgressCheckPeriodicTurns+1 {
			t.Fatalf("Iterations = %d, want %d (turn 8 intervene + turn 9 block)", snap.Iterations, goal.ProgressCheckPeriodicTurns+1)
		}
		if got := len(evalAdapter.Requests()); got != 2 {
			t.Fatalf("classifier calls = %d, want 2", got)
		}
	})

	t.Run("provider error or uncertain verdict fails open", func(t *testing.T) {
		t.Parallel()
		mainSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c1", "step 1")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c2", "step 2")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c3", "step 3")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(updateGoalCall("ug1", "complete")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c4", "finished")) },
		}

		client := llm.NewClient()
		client.Register(newFakeAdapter("openai", mainSteps...))
		client.Register(&failingAdapter{name: "goal-eval", err: errors.New("provider unavailable")})
		profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "goal-eval/model")
		sess := newSession(t, withClient(client), withProfile(profile), withDir(t.TempDir()))
		sess.getOrCreateGoalStore().Set("continue despite eval outage", time.Now())

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := sess.ProcessInputKind(ctx, "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}

		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusComplete {
			t.Fatalf("goal status after evaluator error = %q, want complete (fail open)", snap.Status)
		}
	})
}

func TestGoalProgressClassifier_WaitingAndConcurrentRetarget(t *testing.T) {
	t.Parallel()

	t.Run("waiting verdict without wake-pending dependents still runs classifier and completes", func(t *testing.T) {
		t.Parallel()
		mainSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(writeFileCall("w1", "a.txt", "1")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c1", "step")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(updateGoalCall("ug1", "complete")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c2", "done")) },
		}
		evalSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressWaiting, "model says waiting but no dependent runs", "", "")
			},
		}

		sess, evalAdapter := newGoalClassifierSession(t, mainSteps, evalSteps)
		wireKickAndNotify(sess)
		sess.getOrCreateGoalStore().Set("do not strand on empty wait", time.Now())
		// Pre-load TurnsSinceEval so turn 1 triggers evaluation.
		ps, _ := sess.getOrCreateGoalStore().PersistState()
		ps.TurnsSinceEval = goal.ProgressCheckPeriodicTurns - 1
		sess.getOrCreateGoalStore().RestoreState(ps)

		if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}
		if got := len(evalAdapter.Requests()); got != 1 {
			t.Fatalf("classifier calls = %d, want 1", got)
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusComplete {
			t.Fatalf("goal status = %q, want complete (waiting without wake-pending dependents must not strand)", snap.Status)
		}
	})

	t.Run("waiting verdict on mutating continuation parks on owned job and resumes on notification", func(t *testing.T) {
		t.Parallel()
		mainSteps := []func(llm.Request) llm.Response{
			// Turn 1: mutating continuation ending loudly (so neither !progressed
			// nor quietYield triggers a pre-existing hold; only the classifier's
			// waiting verdict parks the goal).
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(writeFileCall("w1", "a.txt", "1")) },
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c1", "started job"))
			},
			// Turn 2 (notification turn after job wakes session): loud reply resumes goal.
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c2", "handled job completion"))
			},
		}
		evalSteps := []func(llm.Request) llm.Response{
			func(req llm.Request) llm.Response {
				if !strings.Contains(req.Messages[1].Text(), "job_wait_classifier") {
					t.Errorf("classifier runtime_state missing live owned background shell")
				}
				return goalEvalResponse(goal.ProgressWaiting, "owned background job still running", "", "")
			},
		}

		sess, evalAdapter := newGoalClassifierSession(t, mainSteps, evalSteps)
		kicks := wireKickAndNotify(sess)
		seedRunningBackgroundJob(t, sess, "job_wait_classifier")
		sess.getOrCreateGoalStore().Set("wait for job via classifier", time.Now())
		// Pre-load TurnsSinceEval so turn 1 triggers the periodic classifier check.
		ps, _ := sess.getOrCreateGoalStore().PersistState()
		ps.TurnsSinceEval = goal.ProgressCheckPeriodicTurns - 1
		sess.getOrCreateGoalStore().RestoreState(ps)

		if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind continuation: %v", err)
		}
		if got := len(evalAdapter.Requests()); got != 1 {
			t.Fatalf("classifier calls = %d, want 1", got)
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusActive || snap.Iterations != 1 {
			t.Fatalf("goal after waiting verdict = %+v, want active Iterations=1", snap)
		}
		if *kicks != 0 {
			t.Fatalf("kicks while parked on classifier waiting verdict = %d, want 0", *kicks)
		}

		// Deliver job notification: goal resumes via kick.
		sess.enqueueJobNotification(delivery.WatchNotification("job_wait_classifier", "output_match: done"))
		if _, err := sess.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
			t.Fatalf("ProcessInputKind notification: %v", err)
		}
		if *kicks != 1 {
			t.Fatalf("kicks after notification woke parked goal = %d, want 1", *kicks)
		}
	})

	t.Run("retarget during in-flight classifier call drops stale stalled verdict", func(t *testing.T) {
		t.Parallel()
		sess := armRetargetDuringAssessment(t, "old objective", "brand new objective")
		prompt, proceed, err := sess.evaluateDueGoalProgressAtContinuationStart(context.Background(), goal.Render("old objective"), false)
		if err != nil {
			t.Fatalf("evaluateDueGoalProgressAtContinuationStart: %v", err)
		}
		if !proceed {
			t.Fatalf("evaluateDueGoalProgressAtContinuationStart after concurrent retarget = (%q, %v), want to proceed", prompt, proceed)
		}
		if !sess.acceptContinuationInput(context.Background(), prompt, "retarget-drive") {
			t.Fatal("acceptContinuationInput after concurrent retarget = false, want the goal drive admitted")
		}
		if typed := typedGoalDeliveries(sess); len(typed) != 1 || typed[0] != goal.Render("brand new objective") {
			t.Fatalf("typed goal delivery after concurrent retarget = %q, want exactly the replacement objective's render", typed)
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusActive || snap.Objective != "brand new objective" {
			t.Fatalf("goal after concurrent retarget = %+v, want active brand new objective", snap)
		}
	})

	t.Run("retarget during in-flight classifier call keeps a supplied nudge", func(t *testing.T) {
		t.Parallel()
		const nudge = "checkpoint-43-notes-attached-9c31f2"
		sess := armRetargetDuringAssessment(t, "old objective", "brand new objective")
		prompt, proceed, err := sess.evaluateDueGoalProgressAtContinuationStart(context.Background(), nudge, false)
		if err != nil {
			t.Fatalf("evaluateDueGoalProgressAtContinuationStart: %v", err)
		}
		if !proceed || prompt != nudge {
			t.Fatalf("supplied nudge after concurrent retarget = (%q, %v), want the nudge verbatim", prompt, proceed)
		}
		if !sess.acceptContinuationInput(context.Background(), prompt, "retarget-nudge") {
			t.Fatal("acceptContinuationInput after concurrent retarget = false, want the nudge admitted")
		}
		if typed := typedGoalDeliveries(sess); len(typed) != 1 || typed[0] != nudge {
			t.Fatalf("typed goal delivery after concurrent retarget = %q, want exactly the supplied nudge", typed)
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusActive || snap.Objective != "brand new objective" {
			t.Fatalf("goal after concurrent retarget = %+v, want active brand new objective", snap)
		}
	})

	t.Run("drain gate does not call classifier when no prefetched verdict exists", func(t *testing.T) {
		t.Parallel()
		evalCalls := 0
		evalSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				evalCalls++
				return goalEvalResponse(goal.ProgressStalled, "should not be called from drain gate", "", "oob")
			},
		}
		sess, _ := newGoalClassifierSession(t, nil, evalSteps)
		store := sess.getOrCreateGoalStore()
		store.Set("stay non-blocking at gate", time.Now())
		for range goal.ProgressCheckNonMutatingTurns {
			store.RecordContinuation(false, time.Now())
		}
		if _, ok := sess.armGoalContinuation(false, true); !ok {
			t.Fatal("drain gate without prefetched verdict must keep goal active and leave check due")
		}
		if evalCalls != 0 {
			t.Fatalf("drain gate invoked classifier %d times out of band, want 0", evalCalls)
		}
		if _, due := store.DueEvaluation(); !due {
			t.Fatal("drain gate must mark EvalDue for the next admitted continuation")
		}
	})

	t.Run("mid-continuation goal retarget skips evaluation and folding for old continuation", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		target := filepath.Join(workDir, "retarget_loop.txt")
		if err := os.WriteFile(target, []byte("same"), 0o644); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		var sess *Session
		var retargetOnce sync.Once
		// Turn 1 (admitted for Goal A): triggers intra-turn loop detection (4x
		// identical read_file), then replaces the goal with Goal B mid-turn
		// before calling communicate. Turn 2 runs Goal B cleanly to completion.
		mainSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(goalReadFileCall("r1", target)) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(goalReadFileCall("r2", target)) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(goalReadFileCall("r3", target)) },
			func(llm.Request) llm.Response {
				retargetOnce.Do(func() {
					_, _ = sess.SetGoal(context.Background(), "replacement objective B")
				})
				return agenttest.ToolCallResponse(goalReadFileCall("r4", target))
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c1", "finished old turn"))
			},
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(updateGoalCall("ug1", "complete")) },
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c2", "finished new goal"))
			},
		}
		evalSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				t.Errorf("classifier must not evaluate Goal A's loop against replacement Goal B")
				return goalEvalResponse(goal.ProgressStalled, "wrongly stalled Goal B", "fix", "wrong_stall")
			},
		}
		enableLoop := true
		var evalAdapter *goalEvalDispatchAdapter
		sess, evalAdapter = newGoalClassifierSession(t, mainSteps, evalSteps, withDir(workDir), withConfig(SessionConfig{
			EnableLoopDetection: &enableLoop,
			LoopDetectionWindow: 4,
		}))
		sess.getOrCreateGoalStore().Set("original objective A", time.Now())

		if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}
		if got := len(evalAdapter.Requests()); got != 0 {
			t.Fatalf("classifier calls after mid-continuation retarget = %d, want 0", got)
		}
		snap := goalSnapshot(t, sess)
		if snap.Status != goal.StatusComplete || snap.Objective != "replacement objective B" || snap.Iterations != 0 {
			t.Fatalf("replacement goal = %+v, want complete replacement objective B with fresh Iterations=0", snap)
		}
	})
}

func TestGoalProgressClassifier_IntraTurnLoopDetectionTriggersImmediately(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	target := filepath.Join(workDir, "loop_target.txt")
	if err := os.WriteFile(target, []byte("same contents"), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	// Repeat the exact same read_file call 4 times inside ONE continuation turn
	// with LoopDetectionWindow=4 so real runtime loop detection bumps
	// loopDetectionCount and triggers evaluation on Turn 1 (before the 3-turn
	// non-mutating or 8-turn periodic thresholds).
	mainSteps := []func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(goalReadFileCall("r1", target)) },
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(goalReadFileCall("r2", target)) },
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(goalReadFileCall("r3", target)) },
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(goalReadFileCall("r4", target)) },
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c1", "finished turn 1"))
		},
		// Turn 2: complete the goal so the loop ends cleanly after verifying Turn 1.
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(updateGoalCall("ug1", "complete")) },
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c2", "done")) },
	}
	evalSteps := []func(llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			if !strings.Contains(req.Messages[1].Text(), "loop_detected_this_turn: true") {
				t.Errorf("expected loop_detected_this_turn: true in runtime_state")
			}
			return goalEvalResponse(goal.ProgressStalled, "loop detected in tool batch", "change tool arguments", "tool_loop")
		},
		func(llm.Request) llm.Response {
			return goalEvalResponse(goal.ProgressProgressing, "pivoted", "", "")
		},
	}
	enableLoop := true
	sess, evalAdapter := newGoalClassifierSession(t, mainSteps, evalSteps, withDir(workDir), withConfig(SessionConfig{
		EnableLoopDetection: &enableLoop,
		LoopDetectionWindow: 4,
	}))
	sess.getOrCreateGoalStore().Set("stop looping", time.Now())

	if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind: %v", err)
	}
	if got := len(evalAdapter.Requests()); got < 1 {
		t.Fatalf("classifier calls after real intra-turn loop = %d, want >= 1 on turn 1", got)
	}
	if !strings.Contains(evalAdapter.Requests()[0].Messages[1].Text(), "goal_iterations: 1") {
		t.Fatalf("expected classifier to fire on iteration 1, got:\n%s", evalAdapter.Requests()[0].Messages[1].Text())
	}
	if snap := goalSnapshot(t, sess); snap.Status != goal.StatusComplete {
		t.Fatalf("goal status = %q, want complete", snap.Status)
	}
}

func TestGoalProgressClassifier_InterruptibleAndRespectsQueuedFollowUp(t *testing.T) {
	t.Parallel()

	t.Run("InterruptClientMutation accepted during in-flight classifier call", func(t *testing.T) {
		t.Parallel()
		evalStarted := make(chan struct{})
		evalAdapter := &blockingEvalAdapter{
			name: "goal-eval",
			onComplete: func(ctx context.Context, _ llm.Request) (llm.Response, error) {
				close(evalStarted)
				<-ctx.Done()
				return llm.Response{}, ctx.Err()
			},
		}
		mainSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c1", "step 1")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c2", "step 2")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c3", "step 3")) },
		}
		client := llm.NewClient()
		client.Register(newFakeAdapter("openai", mainSteps...))
		client.Register(evalAdapter)
		profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "goal-eval/model")
		sess := newSession(t, withClient(client), withProfile(profile), withDir(t.TempDir()), withStateDir(t.TempDir()))
		if err := sess.ensureClientMutationStore(); err != nil {
			t.Fatalf("ensureClientMutationStore: %v", err)
		}
		sess.getOrCreateGoalStore().Set("interruptible goal", time.Now())

		rootCtx := context.Background()
		turnCtx, cancelTurn := context.WithCancel(rootCtx)
		defer cancelTurn()
		markedCtx := WithQueuedInputDrainOnInterrupt(turnCtx, rootCtx)

		type runResult struct {
			out string
			err error
		}
		done := make(chan runResult, 1)
		go func() {
			out, err := sess.ProcessInputKind(markedCtx, "continue", nil, EntryContinuation)
			done <- runResult{out: out, err: err}
		}()

		trip := tripwireCtx(t).Done()
		select {
		case <-evalStarted:
		case <-trip:
			t.Fatal("classifier call never started")
		}

		if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
			ClientMutationID: "stop-during-classifier",
		}, func() {
			cancelTurn()
		}); err != nil {
			t.Fatalf("InterruptClientMutation during classifier call failed: %v", err)
		}

		select {
		case res := <-done:
			if !errors.Is(res.err, context.Canceled) {
				t.Fatalf("ProcessInputKind err = %v, want context.Canceled", res.err)
			}
			if !strings.Contains(res.out, "step 3") {
				t.Fatalf("ProcessInputKind dropped prior turn's accepted reply on classifier cancel: out=%q", res.out)
			}
		case <-trip:
			t.Fatal("ProcessInputKind did not stop promptly when canceled during classifier call")
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusActive {
			t.Fatalf("goal status after user Stop during classifier = %q, want active", snap.Status)
		}
		if eval, ok := sess.getOrCreateGoalStore().EvaluationSnapshot(); ok && eval.StallIntervention != nil {
			t.Fatalf("canceled classifier call must not apply StallIntervention, got %+v", eval.StallIntervention)
		}
	})

	t.Run("queued follow-up during in-flight classifier runs before next continuation and prevents stale block", func(t *testing.T) {
		t.Parallel()
		evalStarted := make(chan struct{})
		releaseEval := make(chan struct{})
		var evalCall int
		var secondEvalSawFollowUp bool
		evalAdapter := &blockingEvalAdapter{
			name: "goal-eval",
			onComplete: func(_ context.Context, req llm.Request) (llm.Response, error) {
				evalCall++
				if evalCall == 1 {
					close(evalStarted)
					<-releaseEval
					// Pre-arrival history looked stalled after an earlier intervention;
					// if applied despite the queued follow-up, this would terminate the goal.
					return goalEvalResponse(goal.ProgressStalled, "missing build prereq", "", "missing_prereq"), nil
				}
				if strings.Contains(req.Messages[1].Text(), "urgent_user_followup_99") {
					secondEvalSawFollowUp = true
				}
				return goalEvalResponse(goal.ProgressProgressing, "user supplied build prereq", "", ""), nil
			},
		}
		var followUpRanBeforeContinuation bool
		mainSteps := []func(llm.Request) llm.Response{
			// Turn 1: queued user follow-up arrives while classifier call 1 is in flight
			// and must run before any continuation, with the goal still active.
			func(req llm.Request) llm.Response {
				for _, m := range req.Messages {
					if strings.Contains(m.Text(), "urgent_user_followup_99") {
						followUpRanBeforeContinuation = true
					}
				}
				return agenttest.ToolCallResponse(communicateCall("c_fu", "received prereq"))
			},
			// Turn 2: resumed continuation runs after classifier call 2 sees the follow-up.
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(updateGoalCall("ug1", "complete"))
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c_done", "completed with prereq"))
			},
		}
		client := llm.NewClient()
		client.Register(newFakeAdapter("openai", mainSteps...))
		client.Register(evalAdapter)
		profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "goal-eval/model")
		sess := newSession(t, withClient(client), withProfile(profile), withDir(t.TempDir()))
		store := sess.getOrCreateGoalStore()
		store.Set("respect queued input", time.Now())
		// Pre-load an existing intervention + EvalDue so applying a stalled verdict
		// would immediately block the goal.
		store.RecordContinuation(false, time.Now())
		store.ApplyProgressAssessment(goal.ProgressVerdict{
			Status:        goal.ProgressStalled,
			Evidence:      "missing build prereq",
			NextStep:      "ask user for prereq",
			ImpedimentKey: "missing_prereq",
		}, time.Now())
		store.RecordContinuation(false, time.Now())

		tripCtx := tripwireCtx(t)
		done := make(chan error, 1)
		go func() {
			_, err := sess.ProcessInputKind(tripCtx, "continue", nil, EntryContinuation)
			done <- err
		}()

		select {
		case <-evalStarted:
		case <-tripCtx.Done():
			t.Fatal("classifier call never started")
		}

		if err := sess.Enqueue(context.Background(), "urgent_user_followup_99"); err != nil {
			t.Fatalf("Enqueue during classifier: %v", err)
		}
		close(releaseEval)

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("ProcessInputKind: %v", err)
			}
		case <-tripCtx.Done():
			t.Fatal("ProcessInputKind timed out")
		}
		if !followUpRanBeforeContinuation {
			t.Fatal("queued user follow-up arriving during classifier call did not run first")
		}
		if !secondEvalSawFollowUp {
			t.Fatal("follow-up evaluation after queued user input did not see urgent_user_followup_99")
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusComplete {
			t.Fatalf("goal status = %q, want complete (stale stalled verdict during queued follow-up must not block)", snap.Status)
		}
	})

	t.Run("observer handoff yield evaluates while interruptible and drain gate never calls classifier", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		target := filepath.Join(workDir, "obs.txt")
		if err := os.WriteFile(target, []byte("obs"), 0o644); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		evalStarted := make(chan struct{})
		evalAdapter := &blockingEvalAdapter{
			name: "goal-eval",
			onComplete: func(ctx context.Context, _ llm.Request) (llm.Response, error) {
				close(evalStarted)
				<-ctx.Done()
				return llm.Response{}, ctx.Err()
			},
		}
		mainSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(goalReadFileCall("r1", target)) },
		}
		client := llm.NewClient()
		client.Register(newFakeAdapter("openai", mainSteps...))
		client.Register(evalAdapter)
		profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "goal-eval/model")
		sess := newSession(t, withClient(client), withProfile(profile), withDir(workDir), withStateDir(t.TempDir()))
		if err := sess.ensureClientMutationStore(); err != nil {
			t.Fatalf("ensureClientMutationStore: %v", err)
		}
		store := sess.getOrCreateGoalStore()
		store.Set("observer handoff goal", time.Now())
		// Pre-load 2 non-mutating turns so the next continuation (turn 3, exiting
		// via observer handoff) triggers progress evaluation.
		store.RecordContinuation(false, time.Now())
		store.RecordContinuation(false, time.Now())

		rootCtx := context.Background()
		turnCtx, cancelTurn := context.WithCancel(rootCtx)
		defer cancelTurn()
		faultCtx := context.WithValue(
			WithQueuedInputDrainOnInterrupt(turnCtx, rootCtx),
			sessionLifecycleFaultsKey{},
			map[string]error{"yield_observer": errors.New("observer yield")},
		)

		done := make(chan error, 1)
		go func() {
			_, err := sess.ProcessInputKind(faultCtx, "continue", nil, EntryContinuation)
			done <- err
		}()

		trip := tripwireCtx(t).Done()
		select {
		case <-evalStarted:
		case <-trip:
			t.Fatal("classifier call never started on observer handoff exit")
		}

		if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
			ClientMutationID: "stop-during-observer-eval",
		}, func() {
			cancelTurn()
		}); err != nil {
			t.Fatalf("InterruptClientMutation during observer-handoff classifier call failed: %v", err)
		}

		select {
		case runErr := <-done:
			if !errors.Is(runErr, context.Canceled) {
				t.Fatalf("ProcessInputKind err = %v, want context.Canceled", runErr)
			}
		case <-trip:
			t.Fatal("ProcessInputKind did not stop promptly when canceled during observer-handoff classifier call")
		}
	})

	t.Run("PostToolBatch exit 2 skips classifier and stops automatic goal re-arming", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		probe := filepath.Join(workDir, "probe.txt")
		if err := os.WriteFile(probe, []byte("probe data\n"), 0o600); err != nil {
			t.Fatalf("write probe: %v", err)
		}
		blockFlag := filepath.Join(workDir, "keep_blocking.flag")
		if err := os.WriteFile(blockFlag, []byte("1"), 0o600); err != nil {
			t.Fatalf("write block flag: %v", err)
		}
		hookCmd := fmt.Sprintf(`if [ -f %q ]; then echo "batch blocked for review" >&2; exit 2; fi`, blockFlag)
		hooksJSON, err := json.Marshal(map[string]any{
			"hooks": map[string]any{
				"PostToolBatch": []any{
					map[string]any{"hooks": []any{map[string]any{"type": "command", "command": hookCmd}}},
				},
			},
		})
		if err != nil {
			t.Fatalf("encode hooks.json: %v", err)
		}
		pluginDir := writePluginHooks(t, "post-tool-batch-goal-plugin", string(hooksJSON))

		var mainCalls int
		mainSteps := []func(llm.Request) llm.Response{
			// Continuation 3: calls read_file; PostToolBatch exits 2 and stops the
			// input without calling the classifier or re-arming an infinite loop.
			func(llm.Request) llm.Response {
				mainCalls++
				return agenttest.ToolCallResponse(goalReadFileCall("pb1", probe))
			},
			// User later clears the review gate and resumes: the still-due check runs.
			func(llm.Request) llm.Response {
				mainCalls++
				return agenttest.ToolCallResponse(goalReadFileCall("pb2", probe))
			},
			func(llm.Request) llm.Response {
				mainCalls++
				return agenttest.ToolCallResponse(communicateCall("c_pb2", "checked after resume"))
			},
			func(llm.Request) llm.Response {
				mainCalls++
				return agenttest.ToolCallResponse(updateGoalCall("pb_done", "complete"))
			},
			func(llm.Request) llm.Response {
				mainCalls++
				return agenttest.ToolCallResponse(communicateCall("c_pb3", "all done"))
			},
		}
		evalSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressProgressing, "continuing after hook stop", "", "")
			},
		}
		sess, evalAdapter := newGoalClassifierSession(t, mainSteps, evalSteps, withDir(workDir), withConfig(SessionConfig{
			StateDir:   t.TempDir(),
			PluginDirs: []string{pluginDir},
			testOnly:   testConfig{skipGitSnapshot: true},
		}))
		if sess.hookRunner == nil {
			t.Fatal("test setup: PostToolBatch hook did not reach hook runner")
		}
		store := sess.getOrCreateGoalStore()
		store.Set("post-tool-batch goal", time.Now())
		// Pre-load 2 non-mutating continuations so continuation 3 is due for evaluation.
		store.RecordContinuation(false, time.Now())
		store.RecordContinuation(false, time.Now())

		if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind(blocked): %v", err)
		}
		if mainCalls != 1 {
			t.Fatalf("main model calls after persistent PostToolBatch exit 2 = %d, want 1 (must stop re-arming)", mainCalls)
		}
		if got := len(evalAdapter.Requests()); got != 0 {
			t.Fatalf("classifier ran %d time(s) on PostToolBatch exit-2 stopped turn, want 0", got)
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusActive {
			t.Fatalf("goal status after hook stop = %q, want active so user can resume", snap.Status)
		}

		// Clear the hook gate and resume the active goal: the due check runs now.
		if err := os.Remove(blockFlag); err != nil {
			t.Fatalf("remove block flag: %v", err)
		}
		if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind(resumed): %v", err)
		}
		if got := len(evalAdapter.Requests()); got != 1 {
			t.Fatalf("total classifier calls after resume = %d, want 1", got)
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusComplete {
			t.Fatalf("goal status after resume = %q, want complete", snap.Status)
		}
	})

	t.Run("PostToolBatch exit 2 with communicate skips classifier, preserves reply, and stops re-arming", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		probe := filepath.Join(workDir, "probe.txt")
		if err := os.WriteFile(probe, []byte("probe data\n"), 0o600); err != nil {
			t.Fatalf("write probe: %v", err)
		}
		blockFlag := filepath.Join(workDir, "keep_blocking_comm.flag")
		if err := os.WriteFile(blockFlag, []byte("1"), 0o600); err != nil {
			t.Fatalf("write block flag: %v", err)
		}
		hookCmd := fmt.Sprintf(`if [ -f %q ]; then echo "batch blocked with communicate" >&2; exit 2; fi`, blockFlag)
		hooksJSON, err := json.Marshal(map[string]any{
			"hooks": map[string]any{
				"PostToolBatch": []any{
					map[string]any{"hooks": []any{map[string]any{"type": "command", "command": hookCmd}}},
				},
			},
		})
		if err != nil {
			t.Fatalf("encode hooks.json: %v", err)
		}
		pluginDir := writePluginHooks(t, "post-tool-batch-comm-goal-plugin", string(hooksJSON))

		var mainCalls int
		mainSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				mainCalls++
				return agenttest.ToolCallResponse(goalReadFileCall("pbc1", probe), communicateCall("c_pbc1", "preserved_batch_reply_99"))
			},
			func(llm.Request) llm.Response {
				mainCalls++
				return agenttest.ToolCallResponse(communicateCall("c_pbc2", "after resume"))
			},
			func(llm.Request) llm.Response {
				mainCalls++
				return agenttest.ToolCallResponse(updateGoalCall("pbc_done", "complete"))
			},
			func(llm.Request) llm.Response {
				mainCalls++
				return agenttest.ToolCallResponse(communicateCall("c_pbc3", "done"))
			},
		}
		evalSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressProgressing, "continuing after batch+comm hook stop", "", "")
			},
		}
		sess, evalAdapter := newGoalClassifierSession(t, mainSteps, evalSteps, withDir(workDir), withConfig(SessionConfig{
			StateDir:   t.TempDir(),
			PluginDirs: []string{pluginDir},
			testOnly:   testConfig{skipGitSnapshot: true},
		}))
		store := sess.getOrCreateGoalStore()
		store.Set("post-tool-batch communicate goal", time.Now())
		store.RecordContinuation(false, time.Now())
		store.RecordContinuation(false, time.Now())

		out, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation)
		if err != nil {
			t.Fatalf("ProcessInputKind(blocked): %v", err)
		}
		if !strings.Contains(out, "preserved_batch_reply_99") {
			t.Fatalf("accepted reply lost when PostToolBatch exited 2, output=%q", out)
		}
		if mainCalls != 1 {
			t.Fatalf("main model calls after PostToolBatch+communicate exit 2 = %d, want 1 (must stop re-arming)", mainCalls)
		}
		if got := len(evalAdapter.Requests()); got != 0 {
			t.Fatalf("classifier ran %d time(s) on PostToolBatch+communicate stopped turn, want 0", got)
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusActive {
			t.Fatalf("goal status = %q, want active so user can resume", snap.Status)
		}

		if err := os.Remove(blockFlag); err != nil {
			t.Fatalf("remove block flag: %v", err)
		}
		if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind(resumed): %v", err)
		}
		if got := len(evalAdapter.Requests()); got != 1 {
			t.Fatalf("total classifier calls after resume = %d, want 1", got)
		}
	})

	t.Run("Stop hook continue false skips classifier, preserves replacement reply, and stops re-arming", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		blockFlag := filepath.Join(workDir, "keep_stopping.flag")
		if err := os.WriteFile(blockFlag, []byte("1"), 0o600); err != nil {
			t.Fatalf("write block flag: %v", err)
		}
		hookCmd := fmt.Sprintf(`if [ -f %q ]; then printf '%%s' '{"continue":false,"stopReason":"stop_hook_replacement_77"}'; fi`, blockFlag)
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
		pluginDir := writePluginHooks(t, "stop-continue-false-goal-plugin", string(hooksJSON))

		var mainCalls int
		mainSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				mainCalls++
				return agenttest.ToolCallResponse(communicateCall("c_st1", "vetoed_reply"))
			},
			func(llm.Request) llm.Response {
				mainCalls++
				return agenttest.ToolCallResponse(communicateCall("c_st2", "after resume"))
			},
			func(llm.Request) llm.Response {
				mainCalls++
				return agenttest.ToolCallResponse(updateGoalCall("st_done", "complete"))
			},
			func(llm.Request) llm.Response {
				mainCalls++
				return agenttest.ToolCallResponse(communicateCall("c_st3", "done"))
			},
		}
		evalSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressProgressing, "continuing after stop hook", "", "")
			},
		}
		sess, evalAdapter := newGoalClassifierSession(t, mainSteps, evalSteps, withDir(workDir), withConfig(SessionConfig{
			StateDir:   t.TempDir(),
			PluginDirs: []string{pluginDir},
			testOnly:   testConfig{skipGitSnapshot: true},
		}))
		store := sess.getOrCreateGoalStore()
		store.Set("stop hook goal", time.Now())
		store.RecordContinuation(false, time.Now())
		store.RecordContinuation(false, time.Now())

		out, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation)
		if err != nil {
			t.Fatalf("ProcessInputKind(stopped): %v", err)
		}
		if !strings.Contains(out, "stop_hook_replacement_77") {
			t.Fatalf("Stop hook replacement reply lost, output=%q", out)
		}
		if mainCalls != 1 {
			t.Fatalf("main model calls after persistent Stop continue:false = %d, want 1 (must stop re-arming)", mainCalls)
		}
		if got := len(evalAdapter.Requests()); got != 0 {
			t.Fatalf("classifier ran %d time(s) on Stop continue:false turn, want 0", got)
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusActive {
			t.Fatalf("goal status = %q, want active so user can resume", snap.Status)
		}

		if err := os.Remove(blockFlag); err != nil {
			t.Fatalf("remove block flag: %v", err)
		}
		if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind(resumed): %v", err)
		}
		if got := len(evalAdapter.Requests()); got != 1 {
			t.Fatalf("total classifier calls after resume = %d, want 1", got)
		}
	})

	t.Run("mid-batch completed job notification yields without running classifier first", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		probe := filepath.Join(workDir, "probe.txt")
		if err := os.WriteFile(probe, []byte("probe data\n"), 0o600); err != nil {
			t.Fatalf("write probe: %v", err)
		}
		var sess *Session
		var evalAdapter *goalEvalDispatchAdapter
		var evalCountAtNotification int
		mainSteps := []func(llm.Request) llm.Response{
			// Continuation 3 (due for eval): queues a job completion while the tool batch
			// runs so the tool boundary yields early to deliver the notification.
			func(llm.Request) llm.Response {
				enqueueCompletedJobNotification(t, sess, "bg-build-77")
				return agenttest.ToolCallResponse(goalReadFileCall("nb1", probe))
			},
			// EntryNotification turn: must run immediately with 0 classifier calls so far.
			func(llm.Request) llm.Response {
				evalCountAtNotification = len(evalAdapter.Requests())
				return agenttest.ToolCallResponse(communicateCall("c_nb1", "saw bg-build-77"))
			},
			// Deferred continuation: finishes cleanly so the still-due check runs with the
			// delivered build notification visible in history.
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c_nb2", "continuing with build result"))
			},
			// Complete goal.
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(updateGoalCall("nb_done", "complete"))
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c_nb3", "done"))
			},
		}
		evalSteps := []func(llm.Request) llm.Response{
			func(req llm.Request) llm.Response {
				if !strings.Contains(req.Messages[1].Text(), "bg-build-77") {
					t.Errorf("classifier prompt after notification delivery missing bg-build-77")
				}
				return goalEvalResponse(goal.ProgressProgressing, "acted on bg-build-77 result", "", "")
			},
		}
		sess, evalAdapter = newGoalClassifierSession(t, mainSteps, evalSteps, withDir(workDir))
		store := sess.getOrCreateGoalStore()
		store.Set("background build goal", time.Now())
		store.RecordContinuation(false, time.Now())
		store.RecordContinuation(false, time.Now())

		if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}
		if evalCountAtNotification != 0 {
			t.Fatalf("classifier ran %d time(s) before yielding to pending job notification, want 0", evalCountAtNotification)
		}
		if got := len(evalAdapter.Requests()); got != 1 {
			t.Fatalf("total classifier calls = %d, want 1 (evaluated after notification delivery)", got)
		}
	})

	t.Run("recurring mid-batch timer notifications still evaluate and block stalled goal", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		probe := filepath.Join(workDir, "probe.txt")
		if err := os.WriteFile(probe, []byte("probe data\n"), 0o600); err != nil {
			t.Fatalf("write probe: %v", err)
		}
		var sess *Session
		var contAttempt int
		var mainSteps []func(llm.Request) llm.Response
		// Each continuation attempt runs a read_file while a recurring timer
		// notification lands during the batch (yielding early via peekNotifications).
		// Notifications must deliver first on every handoff, yet EvalDue must fire
		// before the next admitted continuation starts more work and block after
		// persistent stall.
		for i := range 6 {
			idx := i
			mainSteps = append(mainSteps,
				func(llm.Request) llm.Response {
					contAttempt++
					enqueueCompletedJobNotification(t, sess, fmt.Sprintf("watch-timer-%d", idx))
					return agenttest.ToolCallResponse(goalReadFileCall(fmt.Sprintf("rt_%d", idx), probe))
				},
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(communicateCall(fmt.Sprintf("rt_n_%d", idx), "timer noted"))
				},
			)
		}
		evalSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressStalled, "repeating stalled build across timer ticks", "change build flags", "timer_build_loop")
			},
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressStalled, "build still stalled after intervention", "", "timer_build_loop")
			},
		}
		sess, evalAdapter := newGoalClassifierSession(t, mainSteps, evalSteps, withDir(workDir))
		sess.getOrCreateGoalStore().Set("troubleshoot build under recurring timer", time.Now())

		if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusBlocked {
			t.Fatalf("goal status = %q (attempts=%d), want blocked under recurring mid-batch notifications", snap.Status, contAttempt)
		}
		if got := len(evalAdapter.Requests()); got != 2 {
			t.Fatalf("classifier calls = %d, want 2 (intervene then block)", got)
		}
		if contAttempt != goal.ProgressCheckNonMutatingTurns+1 {
			t.Fatalf("continuation attempts = %d, want %d (must block before starting attempt 5)", contAttempt, goal.ProgressCheckNonMutatingTurns+1)
		}
	})

	t.Run("one-shot post-reply notification does not livelock due progress check", func(t *testing.T) {
		t.Parallel()
		mainSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(updateGoalCall("os_done", "complete"))
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c_os", "completed"))
			},
		}
		evalSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressProgressing, "progressing in one-shot run", "", "")
			},
		}
		sess, evalAdapter := newGoalClassifierSession(t, mainSteps, evalSteps, withConfig(SessionConfig{
			TurnEndsProcess: true,
			testOnly:        testConfig{skipGitSnapshot: true},
		}))
		store := sess.getOrCreateGoalStore()
		store.Set("one-shot resumed goal", time.Now())
		for range goal.ProgressCheckNonMutatingTurns {
			store.RecordContinuation(false, time.Now())
		}
		// Simulate one-shot post-reply state: terminal communicate accepted and a
		// background job completion queued for the outer DrainJobTree (not inline drain).
		sess.acceptTerminalCommunicate()
		enqueueCompletedJobNotification(t, sess, "oneshot-bg-1")

		if _, proceed, err := sess.evaluateDueGoalProgressAtContinuationStart(tripwireCtx(t), "continue", false); err != nil || !proceed {
			t.Fatalf("evaluateDueGoalProgressAtContinuationStart = (proceed=%v, err=%v), want proceed=true (inline drain does not consume post-reply one-shot notifications)", proceed, err)
		}
		// Re-arm EvalDue and drive full ProcessInputKind to prove no inline livelock
		// and that the post-reply notification remains owned by the outer job drain.
		for range goal.ProgressCheckNonMutatingTurns {
			store.RecordContinuation(false, time.Now())
		}
		evalAdapter.mu.Lock()
		evalAdapter.steps = append(evalAdapter.steps, func(llm.Request) llm.Response {
			return goalEvalResponse(goal.ProgressProgressing, "progressing in ProcessInputKind", "", "")
		})
		evalAdapter.mu.Unlock()
		if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusComplete {
			t.Fatalf("goal status = %q, want complete", snap.Status)
		}
		if sess.peekNotifications() == 0 {
			t.Fatal("post-reply one-shot notification was unexpectedly consumed by inline drain")
		}
	})

	t.Run("routine job_watch progress ticks do not starve due goal progress check", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		evalSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				// Another routine watch progress tick arrives while the classifier is in flight.
				sess.enqueueJobNotification(delivery.WatchNotification("bg-verbose-build", "progress: compiling 43/100"))
				return goalEvalResponse(goal.ProgressProgressing, "making edits while build runs", "", "")
			},
		}
		var evalAdapter *goalEvalDispatchAdapter
		sess, evalAdapter = newGoalClassifierSession(t, nil, evalSteps)
		store := sess.getOrCreateGoalStore()
		store.Set("edit while watching verbose build", time.Now())
		for range goal.ProgressCheckNonMutatingTurns {
			store.RecordContinuation(false, time.Now())
		}
		// A routine watch progress tick is already queued when the continuation starts.
		sess.enqueueJobNotification(delivery.WatchNotification("bg-verbose-build", "progress: compiling 42/100"))

		_, proceed, err := sess.evaluateDueGoalProgressAtContinuationStart(tripwireCtx(t), "continue", false)
		if err != nil {
			t.Fatalf("evaluateDueGoalProgressAtContinuationStart: %v", err)
		}
		if !proceed {
			t.Fatal("routine job_watch progress ticks starved continuation progress check (proceed=false, want true)")
		}
		if got := len(evalAdapter.Requests()); got != 1 {
			t.Fatalf("classifier calls = %d, want 1", got)
		}
		if _, due := store.DueEvaluation(); due {
			t.Fatal("EvalDue remained true after settling assessment under routine watch ticks")
		}
	})

	t.Run("terminal job completion during in-flight classifier defers stale stalled verdict", func(t *testing.T) {
		t.Parallel()
		evalStarted := make(chan struct{})
		releaseEval := make(chan struct{})
		var evalCall int
		var secondEvalSawCompletion bool
		evalAdapter := &blockingEvalAdapter{
			name: "goal-eval",
			onComplete: func(_ context.Context, req llm.Request) (llm.Response, error) {
				evalCall++
				if evalCall == 1 {
					close(evalStarted)
					<-releaseEval
					return goalEvalResponse(goal.ProgressStalled, "build still missing output", "", "waiting_build"), nil
				}
				if strings.Contains(req.Messages[1].Text(), "bg-build-finished-88") {
					secondEvalSawCompletion = true
				}
				return goalEvalResponse(goal.ProgressProgressing, "build completed and delivered", "", ""), nil
			},
		}
		mainSteps := []func(llm.Request) llm.Response{
			// EntryNotification turn delivers the completed job before the resumed continuation.
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c_tc1", "saw bg-build-finished-88"))
			},
			// Resumed continuation completes the goal after classifier #2 sees the completion.
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(updateGoalCall("tc_done", "complete"))
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c_tc2", "done"))
			},
		}
		client := llm.NewClient()
		client.Register(newFakeAdapter("openai", mainSteps...))
		client.Register(evalAdapter)
		profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "goal-eval/model")
		sess := newSession(t, withClient(client), withProfile(profile), withDir(t.TempDir()))
		store := sess.getOrCreateGoalStore()
		store.Set("wait for build completion", time.Now())
		store.RecordContinuation(false, time.Now())
		store.ApplyProgressAssessment(goal.ProgressVerdict{
			Status:        goal.ProgressStalled,
			Evidence:      "build still missing output",
			NextStep:      "check build",
			ImpedimentKey: "waiting_build",
		}, time.Now())
		store.RecordContinuation(false, time.Now())

		tripCtx := tripwireCtx(t)
		done := make(chan error, 1)
		go func() {
			_, err := sess.ProcessInputKind(tripCtx, "continue", nil, EntryContinuation)
			done <- err
		}()

		select {
		case <-evalStarted:
		case <-tripCtx.Done():
			t.Fatal("classifier call never started")
		}
		enqueueCompletedJobNotification(t, sess, "bg-build-finished-88")
		close(releaseEval)

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("ProcessInputKind: %v", err)
			}
		case <-tripCtx.Done():
			t.Fatal("ProcessInputKind timed out")
		}
		if !secondEvalSawCompletion {
			t.Fatal("second evaluation after terminal job delivery did not see bg-build-finished-88")
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusComplete {
			t.Fatalf("goal status = %q, want complete (terminal completion during classifier must defer stale block)", snap.Status)
		}
	})

	t.Run("direct delegate attention report during in-flight classifier defers stale stalled verdict", func(t *testing.T) {
		t.Parallel()
		evalStarted := make(chan struct{})
		releaseEval := make(chan struct{})
		var evalCall int
		var secondEvalSawDelegate bool
		evalAdapter := &blockingEvalAdapter{
			name: "goal-eval",
			onComplete: func(_ context.Context, req llm.Request) (llm.Response, error) {
				evalCall++
				if evalCall == 1 {
					close(evalStarted)
					<-releaseEval
					return goalEvalResponse(goal.ProgressStalled, "missing root cause diagnosis", "", "missing_diagnosis"), nil
				}
				if strings.Contains(req.Messages[1].Text(), "DELEGATE_DIAGNOSIS_SENTINEL_42") {
					secondEvalSawDelegate = true
				}
				return goalEvalResponse(goal.ProgressProgressing, "delegate supplied diagnosis", "", ""), nil
			},
		}
		mainSteps := []func(llm.Request) llm.Response{
			// EntryNotification turn presents the direct-delegate report before resumption.
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c_da1", "reviewed delegate diagnosis"))
			},
			// Resumed continuation completes the goal after classifier #2 sees the report.
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(updateGoalCall("da_done", "complete"))
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c_da2", "done"))
			},
		}
		client := llm.NewClient()
		client.Register(newFakeAdapter("openai", mainSteps...))
		client.Register(evalAdapter)
		profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "goal-eval/model")
		sess := newSession(t, withClient(client), withProfile(profile), withDir(t.TempDir()), withStateDir(t.TempDir()))
		store := sess.getOrCreateGoalStore()
		store.Set("fix bug with delegate investigation", time.Now())
		store.RecordContinuation(false, time.Now())
		store.ApplyProgressAssessment(goal.ProgressVerdict{
			Status:        goal.ProgressStalled,
			Evidence:      "missing root cause diagnosis",
			NextStep:      "wait for delegate diagnosis",
			ImpedimentKey: "missing_diagnosis",
		}, time.Now())
		store.RecordContinuation(false, time.Now())

		tripCtx := tripwireCtx(t)
		done := make(chan error, 1)
		go func() {
			_, err := sess.ProcessInputKind(tripCtx, "continue", nil, EntryContinuation)
			done <- err
		}()

		select {
		case <-evalStarted:
		case <-tripCtx.Done():
			t.Fatal("classifier call never started")
		}
		const attentionID = "delegate:dlg_investigator/delivery/1"
		if _, err := sess.appendDelegateNotificationDurably(attentionID, `<delegate-notification delegate_id="dlg_investigator" kind="report">DELEGATE_DIAGNOSIS_SENTINEL_42</delegate-notification>`); err != nil {
			t.Fatalf("appendDelegateNotificationDurably: %v", err)
		}
		if err := sess.armDelegateAttention(attentionID); err != nil {
			t.Fatalf("armDelegateAttention: %v", err)
		}
		close(releaseEval)

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("ProcessInputKind: %v", err)
			}
		case <-tripCtx.Done():
			t.Fatal("ProcessInputKind timed out")
		}
		if !secondEvalSawDelegate {
			t.Fatal("second evaluation after delegate attention delivery did not see DELEGATE_DIAGNOSIS_SENTINEL_42")
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusComplete {
			t.Fatalf("goal status = %q, want complete (delegate report arriving during classifier must defer stale block)", snap.Status)
		}
	})

	t.Run("queued follow-up already pending at continuation boundary skips classifier", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		var evalAdapter *goalEvalDispatchAdapter
		var evalCountAtFollowUp int
		mainSteps := []func(llm.Request) llm.Response{
			// Continuation 3 (due for eval): user queues a follow-up before the turn ends.
			func(llm.Request) llm.Response {
				if err := sess.Enqueue(context.Background(), "user_followup_before_boundary"); err != nil {
					t.Errorf("Enqueue: %v", err)
				}
				return agenttest.ToolCallResponse(communicateCall("c_q1", "finishing cont 3"))
			},
			// Queued user follow-up runs immediately without waiting on a discarded classifier call.
			func(llm.Request) llm.Response {
				evalCountAtFollowUp = len(evalAdapter.Requests())
				return agenttest.ToolCallResponse(communicateCall("c_q2", "answered follow-up"))
			},
			// Continuation 4: runs after follow-up and triggers the still-due progress check.
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c_q3", "cont 4"))
			},
			// Continuation 5: completes the goal.
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(updateGoalCall("q_done", "complete"))
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c_q4", "done"))
			},
		}
		evalSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressProgressing, "progressing after follow-up", "", "")
			},
		}
		sess, evalAdapter = newGoalClassifierSession(t, mainSteps, evalSteps)
		store := sess.getOrCreateGoalStore()
		store.Set("queued followup skip goal", time.Now())
		store.RecordContinuation(false, time.Now())
		store.RecordContinuation(false, time.Now())

		if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}
		if evalCountAtFollowUp != 0 {
			t.Fatalf("classifier ran %d time(s) despite queued user follow-up at boundary, want 0", evalCountAtFollowUp)
		}
		if got := len(evalAdapter.Requests()); got != 1 {
			t.Fatalf("total classifier calls = %d, want 1 (deferred to continuation after follow-up)", got)
		}
	})
}

type blockingEvalAdapter struct {
	name       string
	onComplete func(context.Context, llm.Request) (llm.Response, error)
}

func (a *blockingEvalAdapter) Name() string { return a.name }
func (a *blockingEvalAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	if isSessionNamerRequest(req) {
		return llm.Response{
			Model:   "eval-model",
			Message: llm.Assistant(`{"name":"Test Goal Session"}`),
			Finish:  llm.FinishReason{Reason: llm.FinishReasonStop},
		}, nil
	}
	return a.onComplete(ctx, req)
}
func (a *blockingEvalAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, errors.New("streaming not implemented")
}

type failingAdapter struct {
	name string
	err  error
}

func (a *failingAdapter) Name() string { return a.name }
func (a *failingAdapter) Complete(context.Context, llm.Request) (llm.Response, error) {
	return llm.Response{}, a.err
}
func (a *failingAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, a.err
}
