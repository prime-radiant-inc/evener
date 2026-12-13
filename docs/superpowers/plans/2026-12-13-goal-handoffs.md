# Live Goal Handoffs Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Continue unfinished work across internal turn boundaries without adding another goal, then send the full reminder when the worker would actually stop.

**Architecture:** Leave scheduling, holds and progress assessment in the drain. Carry the last worker decision to admission and omit the typed input only for an inline resumption of the same delivered goal. Announce that execution with its real turn ID.

**Tech Stack:** Go, Evener sessions, the goal store, typed events, the server thread envelope and the scripted provider in `agent/internal/agenttest`.

**Spec:** [Goals: remind at a stop, show only changes](../specs/2026-12-13-goal-transcript-design.md), live admission and the first two proof cases.

## Global Constraints

- Keep `goal.Render` byte-for-byte unchanged. Count newly appended prompts, not provider replay of existing history. No text matching to decide why work ended.
- Keep the 30-round accounting boundary, real configured limits, one fold per eligible continuation, classifier cadence, hooks, holds and priority of runnable input.
- Limit this patch to about 200 production lines. No wire or disk format changes. The suppression decision expires with the drain. A fresh drive takes the existing full-prompt path.
- Keep existing compaction recovery. Separately plan durable generation and post-fold recovery, stale tool and quota-retry ownership, then change-only history and clients. Strict readers must ship before new persisted fields. Terminal judging is separate.

## Review Focus

1. A filtered wake after round 30 must preserve the reason to resume. A delivered wake that finishes must replace it.
2. A clear or same-text reset during evaluation must invalidate the old decision even with a frozen clock.
3. A smaller configured limit must still stop execution and report exhaustion.
4. A delegate supervision nudge must survive even though it also uses `EntryContinuation`.
5. A silent execution must still accept steering and refresh the live goal and queue for the right turn.

---

### Task 1: Separate a worker stop from a scheduling cut

**Files:** Create `agent/session_goal_handoff_test.go`. Modify `agent/session.go` (drain state), `agent/session_goal.go` (identity and decision), `agent/session_lifecycle.go` (exits and admission), `agent/internal/goal/goal.go` (live generation) and `agent/events/payloads.go` (local resume flag). Test in the new file and `agent/session_budget_test.go`, `agent/session_goal_transcript_test.go`, `agent/notification_test.go`, `agent/session_goal_progress_classifier_test.go` and `agent/internal/goal/goal_test.go`.

**Interfaces:** Consume `(*goal.Store).EvaluationSnapshot() (goal.EvalState, bool)` after `evaluateDueGoalProgressAtContinuationStart`. Produce `events.TurnStartedData{TurnID: stableTurnID, GoalResume: true}` only on a silent admission. Full admissions keep `events.GoalContinuationData`.

- [ ] **1. Save this reproduction as `agent/session_goal_handoff_test.go`.**

```go
package agent

import (
	"fmt"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/llm"
)

func TestGoalRemindersFollowStops(t *testing.T) {
	t.Parallel()
	const objective = "956ef840-42f9-457f-b57a-a6f933af5ef2"
	calls := 0
	sess, adapter, _ := newBudgetSession(t, SessionConfig{}, func(llm.Request) llm.Response {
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
	wireGoalClassifier(sess, goal.ProgressVerdict{Status: goal.ProgressProgressing, Evidence: "step-65"})
	stop := drainEvents(sess)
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
		copies := 0
		for _, m := range requests[check.request-1].Messages {
			if m.Role == llm.RoleUser && strings.Contains(m.Text(), objective) {
				copies++
			}
		}
		if copies != check.want {
			t.Errorf("worker request %d: %d goal messages, want %d", check.request, copies, check.want)
		}
	}
	if got := countGoalContinuations(evs); got != 2 {
		t.Errorf("goal admissions with reminders = %d, want 2", got)
	}
}
```

- [ ] **2. Run the regression.** `go test ./agent -run '^TestGoalRemindersFollowStops$' -count=1 -v`. On `e396f7921a` both runs failed with `1,2,3,3,4` copies and four reminder events. Require `1,1,1,1,2` and two events.
- [ ] **3. Pin record and budget behavior.** In `TestGoalRemindersFollowStops`, reuse the writer setup from `TestGoalContinuationPersistsDisplayAndModelInput`. Require `typedDeliveries == 2`, both payloads equal to `goal.Render(objective)`, `silentStarts == 2`, four distinct execution IDs and three folds before completion. Return the registered `*goalEvalDispatchAdapter` from `wireGoalClassifier` and require `len(evaluator.Requests()) == 1`. Requests 31 and 61 must retain the prior tool call and result in order, with no synthetic user input. Extend `TestSession_GoalRoundCapExitIsNotToolBudgetExhaustion` for `-1, 30, 200` to require zero limit notices and events. Add `TestGoalRoundCapHonorsSmallerLimit` for `29`: require exhaustion, one notice and one event.
- [ ] **4. Pin priority and ownership.** Add `TestGoalHandoffInterleaving` with these rows: filtered wake after cap → zero added prompts, filtered wake after stop → one, delivered wake ending in a final reply → one, observer yield before more work → zero, pending ask or parked steering → zero autonomous requests. Add `TestGoalHandoffSupervision` to exercise the `agent/subagents.go` steering recovery path and require the supplied input exactly once. Include a hook veto that resumes work and a terminal communication that ends it.
- [ ] **5. Pin live identity.** Add `TestGoalHandoffDuringAssessment` with a blocked scripted evaluator. While held, clear → zero worker requests; retarget → one prompt for the new goal; set the same text at the same clock value → one new prompt. No old verdict or fold applies to the replacement. In `TestStoreSetGetClear` require distinct, nonzero generations across sets and restore, and no active snapshot after clear.
- [ ] **6. Verify red.** Run `go test ./agent/internal/goal ./agent -run 'StoreSetGetClear|GoalHandoff|GoalReminders|GoalRoundCap' -count=1` before referencing new fields. Confirm excess records and cap diagnostics. Add the field assertions with their declarations and confirm the unchanged producer fails them.
- [ ] **7. Bind delivery to the live goal.** In `agent/internal/goal/goal.go`, increment a store-local `generation uint64` under the store lock on `Set` and `RestoreState`. Expose `Generation uint64` in both `EvalState` constructors. In `agent/session_goal.go` use this generation for `goalIdentity.matches(eval goal.EvalState) bool` and due-verdict ownership. Preserve the existing unbound case. Clear leaves no eligible identity.
- [ ] **8. Carry the worker decision.** In `agent/session_goal.go` define `goalBoundary` with `noDecision`, `moreWork`, `wouldStop` and `goalHandoff{boundary goalBoundary; delivered uint64; inline bool}`. Store one on `Session` beside `contGoalIdentity` under `s.mu`; reset at drain entry and exit. In `agent/session_lifecycle.go`, set `inline` only when scheduling `currentGoalContinuation` at the deferred gate. Consume that flag on the next admission attempt. Initial inputs, including supervision, always retain their supplied input.
- [ ] **9. Label successful exits.** Record `wouldStop` for an accepted `deliverBareReply`, a completed `deliverIfCommunicated` or `finishIdle`. Record `moreWork` for observer and notification yields and the goal-controlled cut. Move limit diagnostics below that cut. A filtered wake, evaluator stand-down, inner retry or veto makes no decision and preserves the prior one. Leave error, cancellation and hold paths authoritative.
- [ ] **10. Admit once.** Change `(*Session).acceptContinuationInput(ctx context.Context, input, stableTurnID string) bool` to return false when an inline drive lost eligibility. Use the existing stand-down path then. After any due evaluation, serialize the final active snapshot and admission against `goalUpdateMu`, nesting `s.mu` inside it only for state access. No model call under either lock. Re-render inline input from that snapshot and bind `contGoalIdentity`. Only a committed typed delivery matching `goal.Render(eval.Objective)` establishes `delivered` for that generation. Skip the record and marker only when `inline && boundary == moreWork && delivered == eval.Generation`. Consume the decision on admission. Keep provenance reset, repair, environment, notes and steering for both paths.
- [ ] **11. Announce the execution.** On the silent path emit the Task 1 turn-start payload instead of a goal event. Declare `GoalResume bool` with the `json:"-"` tag on `TurnStartedData`. No placeholder, empty message or new persistent field.
- [ ] **12. Verify green.** `go test ./agent/internal/goal ./agent -run 'StoreSetGetClear|Goal|Notification|ToolBudget|QuotaWait|QuietYield' -count=1` must pass. Inspect worker requests independently of the assessor. Check `git diff --stat` against the production budget and `git diff --exit-code -- agent/internal/goal/prompt.go` for unchanged instructions.
- [ ] **13. Commit** the reviewed Task 1 files as `Resume ongoing goal work without appending another reminder`.

### Task 2: Keep silent executions steerable and current

**Files:** Modify `server/thread_envelope.go`, `server/thread_envelope_test.go`, `server/root_frontier_integration_test.go`, `docs/product/lifecycles.md` and the S09 row in `docs/product/subsystems.md`.

**Interfaces:** Consume Task 1's `events.TurnStartedData.GoalResume` in `(*Server).refreshThreadEnvelopeForEvent(ev events.SessionEvent)`. Keep the ordinary notification path and wire contract unchanged.

- [ ] **1. Pin the envelope.** Extend `TestThreadEnvelopeFacetsRefreshOnTheEventsThatMoveThem`: an ordinary turn start samples `facetWork`; a silent goal start samples `facetWork | facetGoal | facetQueue | facetAsk | facetFrontier`. Require the updated source values in the stored envelope.
- [ ] **2. Pin the active turn.** Add `TestRootFrontierCleanGoalResumeWhileProviderHeld` beside the existing initial-continuation case. Drive 30 nonterminal tool rounds in a goal continuation. Hold its next provider request, require a fresh active ID, submit steering against that ID and verify delivery once. Require zero additional goal records before the next stop.
- [ ] **3. Verify red.** `go test ./server -run 'ThreadEnvelopeFacetsRefresh|RootFrontierCleanGoal' -count=1` must expose the missing goal refresh before the server change.
- [ ] **4. Restore refresh coverage.** In `server/thread_envelope.go`, for `EventTurnStarted` carrying `GoalResume`, OR `facetsByEvent[events.EventGoalContinuation]` into the existing mask before calling `refreshFacets`. Do not broaden every notification wake.
- [ ] **5. Document the live contract.** Explain the difference between continuing work and preventing a stop in the lifecycle guide and subsystem map. Keep the existing compaction and restore contract accurate.
- [ ] **6. Verify green.** Repeat Step 3. Run `go test -race ./agent/internal/goal ./agent ./server -run 'StoreSetGetClear|GoalHandoff|GoalReminders|GoalRoundCap|GoalProgressClassifier|ThreadEnvelopeFacetsRefresh|RootFrontierCleanGoal' -count=1` and `git diff --check`. Require all checks to pass.
- [ ] **7. Commit** the reviewed Task 2 files as `Refresh goal state on silent turn starts`. Inspect the combined branch diff and production line count before reporting.
