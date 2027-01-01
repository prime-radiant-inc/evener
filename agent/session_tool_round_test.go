package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/model/replay"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// afterActionStrategy is a context strategy whose AfterAction is scripted.
type afterActionStrategy struct {
	calls *int
	after func(context.Context) error
}

func (afterActionStrategy) Name() string                 { return "after-action-script" }
func (afterActionStrategy) Tools() []tool.RegisteredTool { return nil }
func (afterActionStrategy) ManageContext(context.Context, *[]schema.Turn, int, func(events.EventKind, events.EventData)) error {
	return nil
}
func (s afterActionStrategy) AfterAction(ctx context.Context, _ []schema.Turn, _ *llm.Client) error {
	*s.calls++
	return s.after(ctx)
}

var _ contextmgr.Strategy = afterActionStrategy{}

// newToolRoundSession is a session on a text-only model: a model that sees
// tool-result images natively skips image descriptions, and these tests are
// about the round's behavior around the describing call.
func newToolRoundSession(t *testing.T, steps ...func(llm.Request) llm.Response) *Session {
	t.Helper()
	return newSession(t, withProfile(NewOpenAIProfile("o3-mini")), withSteps(steps...))
}

func registerRoundTool(t *testing.T, s *Session, name string, readOnly bool, exec func(context.Context) (any, error)) {
	t.Helper()
	err := s.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{
			Name: name, Description: "scripted round tool",
			Parameters: map[string]any{"type": "object", "additionalProperties": false},
		},
		ReadOnly:   readOnly,
		OmitIntent: true,
		Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, _ map[string]any) (any, error) {
			return exec(ctx)
		},
	})
	if err != nil {
		t.Fatalf("register %s: %v", name, err)
	}
}

func canceledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// lastToolResults returns the results of the history's final tool-results turn
// keyed by call id.
func lastToolResults(t *testing.T, s *Session) map[string]*llm.ToolResultData {
	t.Helper()
	history := sessionHistory(s)
	if len(history) == 0 || history[len(history)-1].Kind != schema.TurnToolResults {
		t.Fatalf("history does not end in a tool-results turn: %#v", history)
	}
	out := map[string]*llm.ToolResultData{}
	for _, part := range history[len(history)-1].Message.Content {
		out[part.ToolResult.ToolCallID] = part.ToolResult
	}
	return out
}

func TestApplyNoToolCallsDecisionExhaustedBudgetReturnsTheTypedErrorAndRecordsTheFailure(t *testing.T) {
	for _, tc := range []struct {
		name         string
		terminal     turn.NoToolCallsTerminal
		finishReason string
		want         error
	}{
		{"empty responses", turn.NoToolCallsEmptyExhausted, llm.FinishReasonLength, errEmptyResponseExhausted},
		{"bare text", turn.NoToolCallsBareTextExhausted, "", errBareTextWithoutResultTool},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newToolRoundSession(t)
			collect := drainEventsLossless(s)
			retry, err := s.applyNoToolCallsDecision(turn.NoToolCallsDecision{Terminal: tc.terminal}, tc.finishReason)
			if retry || !errors.Is(err, tc.want) {
				t.Fatalf("exhausted decision = retry %v err %v, want %v", retry, err, tc.want)
			}
			s.mu.Lock()
			last := s.history[len(s.history)-1]
			s.mu.Unlock()
			if last.Kind != schema.TurnFailure {
				t.Fatalf("last turn kind = %v, want TurnFailure", last.Kind)
			}
			if last.ResponseFinishReason != tc.finishReason {
				t.Fatalf("failure finish reason = %q, want %q", last.ResponseFinishReason, tc.finishReason)
			}
			s.Close()
			failures := 0
			for _, ev := range collect() {
				if _, ok := ev.Data.(events.ErrorData); ok {
					failures++
				}
			}
			if failures != 1 {
				t.Fatalf("turn failures emitted = %d, want 1", failures)
			}
		})
	}
}

func TestToolBatchCancellationRecordsCanceledResultsForEveryCall(t *testing.T) {
	t.Run("parallel read-only calls", func(t *testing.T) {
		s := newToolRoundSession(t)
		registerRoundTool(t, s, "tail_read", true, func(context.Context) (any, error) { return "ok", nil })
		calls := []llm.ToolCallData{{ID: "r1", Name: "tail_read", Arguments: []byte(`{}`)}, {ID: "r2", Name: "tail_read", Arguments: []byte(`{}`)}}
		if _, err := s.execToolBatch(canceledContext(), calls, NewOpenAIProfile("gpt-5"), ""); !errors.Is(err, context.Canceled) {
			t.Fatalf("parallel cancellation = %v", err)
		}
		results := lastToolResults(t, s)
		for _, id := range []string{"r1", "r2"} {
			if r := results[id]; r == nil || !r.IsError {
				t.Fatalf("call %s result after cancellation = %#v, want a recorded error", id, r)
			}
		}
	})

	t.Run("cancellation between serial calls", func(t *testing.T) {
		s := newToolRoundSession(t)
		ctx, cancel := context.WithCancel(context.Background())
		secondRan := false
		registerRoundTool(t, s, "tail_first", false, func(context.Context) (any, error) {
			cancel()
			return "done", nil
		})
		registerRoundTool(t, s, "tail_second", false, func(context.Context) (any, error) {
			secondRan = true
			return "done", nil
		})
		calls := []llm.ToolCallData{{ID: "s1", Name: "tail_first", Arguments: []byte(`{}`)}, {ID: "s2", Name: "tail_second", Arguments: []byte(`{}`)}}
		if _, err := s.execToolBatch(ctx, calls, NewOpenAIProfile("gpt-5"), ""); !errors.Is(err, context.Canceled) {
			t.Fatalf("serial cancellation = %v", err)
		}
		if secondRan {
			t.Fatal("a call ran after the round was canceled")
		}
		if r := lastToolResults(t, s)["s2"]; r == nil || !r.IsError {
			t.Fatalf("the unrun call's result = %#v, want a recorded cancellation error", r)
		}
	})

	t.Run("cancellation during the last serial call", func(t *testing.T) {
		s := newToolRoundSession(t)
		ctx, cancel := context.WithCancel(context.Background())
		registerRoundTool(t, s, "tail_cancel", false, func(context.Context) (any, error) {
			cancel()
			return "done", nil
		})
		calls := []llm.ToolCallData{{ID: "w1", Name: "tail_cancel", Arguments: []byte(`{}`)}}
		if _, err := s.execToolBatch(ctx, calls, NewOpenAIProfile("gpt-5"), ""); !errors.Is(err, context.Canceled) {
			t.Fatalf("serial tail cancellation = %v", err)
		}
		if r := lastToolResults(t, s)["w1"]; r == nil || r.IsError {
			t.Fatalf("the completed call's own result = %#v, want it kept as recorded", r)
		}
	})
}

func TestPersistToolResultsReportsCancellation(t *testing.T) {
	t.Run("canceled before recording", func(t *testing.T) {
		s := newToolRoundSession(t)
		calls := []llm.ToolCallData{{ID: "p1", Name: "tail_read"}}
		results := []tool.ExecResult{{CallID: "p1", ToolName: "tail_read"}}
		if err := s.persistToolResults(canceledContext(), calls, results); !errors.Is(err, context.Canceled) {
			t.Fatalf("persist cancellation = %v", err)
		}
		if r := lastToolResults(t, s)["p1"]; r == nil {
			t.Fatal("the canceled persist left the call without a recorded result")
		}
	})

	t.Run("cancellation during the image description", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		s := newToolRoundSession(t, func(llm.Request) llm.Response {
			cancel()
			return llm.Response{Message: llm.Assistant("scripted description")}
		})
		calls := []llm.ToolCallData{{ID: "image", Name: "read_image", Arguments: []byte(`{"file_path":"fixture.png"}`)}}
		results := []tool.ExecResult{{CallID: "image", ToolName: "read_image", ImageData: []byte("fixture"), ImageMediaType: "image/png"}}
		if err := s.persistToolResults(ctx, calls, results); !errors.Is(err, context.Canceled) {
			t.Fatalf("post-description cancellation = %v", err)
		}
		if r := lastToolResults(t, s)["image"]; r == nil {
			t.Fatal("the image result was not recorded before its description was requested")
		}
	})
}

func TestNotifyStrategyAfterActionStopsOnCancellation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		ctx       func() (context.Context, context.CancelFunc)
		after     func(cancel context.CancelFunc) error
		wantCalls int
	}{
		{"canceled before the strategy runs", func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx, cancel
		}, func(context.CancelFunc) error { return nil }, 0},
		{"canceled by the strategy", func() (context.Context, context.CancelFunc) {
			return context.WithCancel(context.Background())
		}, func(cancel context.CancelFunc) error { cancel(); return nil }, 1},
		{"canceled by a failing strategy", func() (context.Context, context.CancelFunc) {
			return context.WithCancel(context.Background())
		}, func(cancel context.CancelFunc) error { cancel(); return errors.New("scripted strategy failure") }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newToolRoundSession(t)
			ctx, cancel := tc.ctx()
			defer cancel()
			calls := 0
			s.strategy = afterActionStrategy{calls: &calls, after: func(context.Context) error { return tc.after(cancel) }}
			if err := s.notifyStrategyAfterAction(ctx); !errors.Is(err, context.Canceled) {
				t.Fatalf("notifyStrategyAfterAction = %v, want cancellation", err)
			}
			if calls != tc.wantCalls {
				t.Fatalf("strategy AfterAction ran %d times, want %d", calls, tc.wantCalls)
			}
		})
	}
}

func TestPostToolSteeringStopsAtEachCancellationPoint(t *testing.T) {
	loopCall := []llm.ToolCallData{{ID: "loop", Name: "tail_read", Arguments: []byte(`{}`)}}
	newLoopSession := func(t *testing.T) (*Session, turn.ToolLoops) {
		s := newToolRoundSession(t)
		enabled := true
		s.cfg.EnableLoopDetection = &enabled
		s.cfg.LoopDetectionWindow = 2
		var loops turn.ToolLoops
		loops.Observe(loopCall, nil, enabled, s.cfg.LoopDetectionWindow)
		return s, loops
	}

	t.Run("loop warning is steered into history", func(t *testing.T) {
		s, loops := newLoopSession(t)
		if _, err := s.injectPostToolSteering(context.Background(), loopCall, nil, &loops); err != nil {
			t.Fatal(err)
		}
		if s.loopDetectionCount == 0 {
			t.Fatal("loop detection did not fire")
		}
		history := sessionHistory(s)
		if last := history[len(history)-1]; last.Kind != schema.TurnSteering || last.SteeringKind != events.SteeringKindLoopDetected {
			t.Fatalf("history tail = %#v, want a loop-detected steering turn", last)
		}
	})

	t.Run("canceled loop warning is not steered", func(t *testing.T) {
		s, loops := newLoopSession(t)
		before := len(sessionHistory(s))
		if _, err := s.injectPostToolSteering(canceledContext(), loopCall, nil, &loops); !errors.Is(err, context.Canceled) {
			t.Fatalf("loop warning cancellation = %v", err)
		}
		if after := len(sessionHistory(s)); after != before {
			t.Fatalf("a canceled loop warning added %d turns", after-before)
		}
	})

	for _, tc := range []struct {
		name  string
		hooks func(cancel context.CancelFunc) sessionToolRoundHooks
	}{
		{"before the steering drain", func(cancel context.CancelFunc) sessionToolRoundHooks {
			return sessionToolRoundHooks{beforeSteering: cancel}
		}},
		{"before the task reminder", func(cancel context.CancelFunc) sessionToolRoundHooks {
			return sessionToolRoundHooks{beforeTaskReminder: cancel}
		}},
	} {
		t.Run("cancellation "+tc.name, func(t *testing.T) {
			s := newToolRoundSession(t)
			ctx, cancel := context.WithCancel(context.Background())
			ctx = context.WithValue(ctx, sessionToolRoundHooksKey{}, tc.hooks(cancel))
			var loops turn.ToolLoops
			if _, err := s.injectPostToolSteering(ctx, nil, nil, &loops); !errors.Is(err, context.Canceled) {
				t.Fatalf("injectPostToolSteering = %v, want cancellation", err)
			}
		})
	}

	t.Run("watch drain failure is returned", func(t *testing.T) {
		s := newToolRoundSession(t)
		watchErr := errors.New("scripted watch drain failure")
		ctx := context.WithValue(context.Background(), sessionToolRoundHooksKey{}, sessionToolRoundHooks{drainErr: watchErr})
		var loops turn.ToolLoops
		if _, err := s.injectPostToolSteering(ctx, nil, nil, &loops); !errors.Is(err, watchErr) {
			t.Fatalf("watch drain error = %v", err)
		}
	})
}

func TestDeliverIfCommunicatedAtAskAndBlockedStopBoundaries(t *testing.T) {
	t.Run("ask boundary awaits the answer", func(t *testing.T) {
		s := newToolRoundSession(t)
		s.mu.Lock()
		s.state = SessionProcessing
		s.comm = communicateResult{}
		s.mu.Unlock()
		done, _, err := s.deliverIfCommunicated(context.Background(), true)
		if err != nil || !done || s.State() != SessionAwaiting {
			t.Fatalf("ask boundary = done %v err %v state %v", done, err, s.State())
		}
	})

	t.Run("a Stop hook block keeps the turn going", func(t *testing.T) {
		hookAdapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
			return llm.Response{Message: llm.Assistant(`{"decision":"block","reason":"keep working","hookSpecificOutput":{"additionalContext":"model note"},"systemMessage":"user note"}`)}
		})
		hookClient := llm.NewClient()
		hookClient.Register(hookAdapter)
		runner := hooks.NewRunner(hookClient, "gpt-5")
		runner.Add(plugin.HookStop, plugin.RegisteredHook{Matcher: "*", Type: "prompt", Prompt: "decide"})
		s := newToolRoundSession(t)
		s.hookRunner = runner
		s.mu.Lock()
		s.state = SessionProcessing
		s.comm = communicateResult{phase: commBoundarySettled, reply: "reply"}
		s.mu.Unlock()
		done, _, err := s.deliverIfCommunicated(context.Background(), false)
		if err != nil {
			t.Fatal(err)
		}
		if done || len(hookAdapter.Requests()) != 1 {
			t.Fatalf("blocked stop hook = done %v hook requests %d", done, len(hookAdapter.Requests()))
		}
		if s.State() != SessionProcessing {
			t.Fatalf("session state after a blocked stop = %v, want it still processing", s.State())
		}
	})
}

// These two tests cover the direct-append steering sites in
// session_tool_round.go (no-tool-calls retry, task reminder): those sites
// labeled the live SteeringInjectedData event correctly but left
// schema.Turn.SteeringKind empty, so a reload showed no kind at all. Each
// asserts the kind lands on the appended turn, read off s.history. The third
// direct-append site in this file, loop detection, is covered by extending
// the existing TestSession_LoopDetection_EmitsEventAndInjectsSteering
// (session_lifecycle_test.go) instead of a new test here, since that test
// already drives the real multi-round trigger path end to end.

// TestApplyNoToolCallsDecision_PersistsNoToolCallsKind drives the dec.Retry
// branch directly rather than through a full model round.
func TestApplyNoToolCallsDecision_PersistsNoToolCallsKind(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	retry, err := s.applyNoToolCallsDecision(turn.NoToolCallsDecision{Retry: true, SteeringText: "go on"}, "")
	if !retry || err != nil {
		t.Fatalf("applyNoToolCallsDecision = retry %v err %v, want retry=true err=nil", retry, err)
	}
	s.mu.Lock()
	last := s.history[len(s.history)-1]
	s.mu.Unlock()
	if last.Kind != schema.TurnSteering {
		t.Fatalf("last turn kind = %v, want TurnSteering", last.Kind)
	}
	if last.SteeringKind != events.SteeringKindNoToolCalls {
		t.Errorf("SteeringKind = %q, want %q", last.SteeringKind, events.SteeringKindNoToolCalls)
	}
}

// TestInjectPostToolSteering_PersistsTaskReminderKind drives the task-reminder
// tail of injectPostToolSteering (an in-progress task, task_list idle for 25+
// rounds) directly. The site's fix (appendSteeringTurn) is generic over
// whichever kind maybeInjectTaskReminder returns, and the
// TestMaybeInjectTaskReminder_* tests already cover the kind it returns.
func TestInjectPostToolSteering_PersistsTaskReminderKind(t *testing.T) {
	t.Parallel()
	s := newTestSessionForState(t) // a temp-dir workspace, so the task store can save
	defer s.Close()
	store := s.getOrCreateTaskStore()
	if _, err := store.Append([]taskpkg.TaskInput{{Type: taskpkg.TaskTypeResearch, Description: "A", Prompt: "a"}}); err != nil {
		t.Fatalf("add task 1: %v", err)
	}
	if _, err := store.Update([]taskpkg.TaskUpdate{{ID: 1, Status: taskpkg.TaskInProgress}}); err != nil {
		t.Fatalf("mark task 1 in_progress: %v", err)
	}
	s.mu.Lock()
	s.taskToolEverUsed = true
	s.taskToolLastRound = 0
	s.totalRounds = 25
	s.mu.Unlock()

	var loops turn.ToolLoops
	if _, err := s.injectPostToolSteering(context.Background(), nil, nil, &loops); err != nil {
		t.Fatalf("injectPostToolSteering: %v", err)
	}

	s.mu.Lock()
	last := s.history[len(s.history)-1]
	s.mu.Unlock()
	if last.Kind != schema.TurnSteering {
		t.Fatalf("last turn kind = %v, want TurnSteering", last.Kind)
	}
	if last.SteeringKind != events.SteeringKindTaskInactive {
		t.Errorf("SteeringKind = %q, want %q", last.SteeringKind, events.SteeringKindTaskInactive)
	}
}

func TestInjectPostToolSteering_LoopDetectionKeepsVisionCleanupOwnedUntilDrainCompletes(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	enableLoopDetection := true
	s.cfg.EnableLoopDetection = &enableLoopDetection
	s.cfg.LoopDetectionWindow = 2
	s.Steer("unrelated")
	owner := admission.NewTurnOwner()
	if !s.trySteerTurnOwnedMessage(steeringMessage{Text: "vision unavailable"}, owner) {
		t.Fatal("failed to queue turn-owned steering")
	}

	calls := []llm.ToolCallData{
		{Name: "read_file", Arguments: json.RawMessage(`{"file_path":"same"}`)},
		{Name: "read_file", Arguments: json.RawMessage(`{"file_path":"same"}`)},
	}
	results := []tool.ExecResult{{}, {}}
	var loops turn.ToolLoops
	drainErr := errors.New("watch drain failed")
	ctx := context.WithValue(context.Background(), sessionToolRoundHooksKey{}, sessionToolRoundHooks{drainErr: drainErr})
	if _, err := s.injectPostToolSteering(ctx, calls, results, &loops); !errors.Is(err, drainErr) {
		t.Fatalf("injectPostToolSteering error = %v, want %v", err, drainErr)
	}

	remaining := s.drainSteering()
	if len(remaining) != 1 || remaining[0].Text != "unrelated" {
		t.Fatalf("steering after aborted drain = %#v, want only unrelated entry", remaining)
	}
}

func TestDelegateAttention_DeliveryCommitUsesCallerToolResultFsync(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	lease, firstWaiter := startDelegateDeliveryGeneration(t, c, "dlg_target", true)
	firstPlan := finishDelegateDeliveryGeneration(t, c, lease, "first").deliveries[0]
	if _, err := deliverDelegatePacket(firstPlan, nil); err != nil {
		t.Fatalf("handoff inline delivery: %v", err)
	}
	resolution := <-firstWaiter.resolution
	fs := newDelegateToolResultBarrierFS()
	sess := newDelegateToolResultPersistenceSession(t, c, fs)
	fs.blockSync = true
	sess.queueDelegateDeliveryCommit("delegate-send", resolution.commit)

	done := make(chan error, 1)
	go func() { done <- appendDelegateToolResultFixture(sess, "delegate-send") }()
	select {
	case <-fs.syncEntered:
	case err := <-done:
		t.Fatalf("caller tool-result append returned before fsync: %v", err)
	}
	if got := len(c.durable["dlg_target"].PendingDeliveries); got != 1 {
		t.Fatalf("pending deliveries at blocked fsync = %d, want 1", got)
	}
	close(fs.allowSync)
	if err := <-done; err != nil {
		t.Fatalf("append caller tool results: %v", err)
	}
	entries := decodeTranscriptEntries(t, fs.Fs, "/caller.jsonl")
	last := entries[len(entries)-1].Turn
	if len(last.DelegateDeliveryCommits) != 1 || last.DelegateDeliveryCommits[0].ToolCallID != "delegate-send" || last.DelegateDeliveryCommits[0].DeliveryID != firstPlan.deliveryID {
		t.Fatalf("persisted delivery commits = %#v", last.DelegateDeliveryCommits)
	}
}

func TestDelegateAttention_DeliveryCommitAppendFailureLeavesNAndNPlusOnePending(t *testing.T) {
	c, firstPlan, firstWaiter, _, secondWaiter := controllerWithTwoDelegateDeliveries(t, true, true)
	if _, err := deliverDelegatePacket(firstPlan, nil); err != nil {
		t.Fatalf("handoff inline delivery: %v", err)
	}
	resolution := <-firstWaiter.resolution
	fs := &transcriptWriteFailFS{Fs: afero.NewMemMapFs()}
	sess := newDelegateToolResultPersistenceSession(t, c, fs)
	sess.queueDelegateDeliveryCommit("delegate-send", resolution.commit)
	fs.fail = true

	if err := appendDelegateToolResultFixture(sess, "delegate-send"); !errors.Is(err, errInjectedTranscriptWrite) {
		t.Fatalf("append caller tool results = %v, want injected failure", err)
	}
	if got := len(c.durable["dlg_target"].PendingDeliveries); got != 2 {
		t.Fatalf("pending deliveries after append failure = %d, want 2", got)
	}
	c.mu.Lock()
	secondStillWaiting := c.live["dlg_target"].waiters[2] == secondWaiter
	c.mu.Unlock()
	if !secondStillWaiting {
		t.Fatal("N+1 waiter was released after N caller append failure")
	}
}

func TestDelegateAttention_DeliveryCommitReleasesNPlusOneOnlyAfterNFsync(t *testing.T) {
	c, firstPlan, firstWaiter, _, secondWaiter := controllerWithTwoDelegateDeliveries(t, true, true)
	if _, err := deliverDelegatePacket(firstPlan, nil); err != nil {
		t.Fatalf("handoff inline delivery: %v", err)
	}
	resolution := <-firstWaiter.resolution
	fs := newDelegateToolResultBarrierFS()
	sess := newDelegateToolResultPersistenceSession(t, c, fs)
	fs.blockSync = true
	sess.queueDelegateDeliveryCommit("delegate-send", resolution.commit)

	done := make(chan error, 1)
	go func() { done <- appendDelegateToolResultFixture(sess, "delegate-send") }()
	select {
	case <-fs.syncEntered:
	case err := <-done:
		t.Fatalf("caller tool-result append returned before fsync: %v", err)
	}
	select {
	case got := <-secondWaiter.resolution:
		t.Fatalf("N+1 released before N fsync: %#v", got)
	default:
	}
	close(fs.allowSync)
	if err := <-done; err != nil {
		t.Fatalf("append caller tool results: %v", err)
	}
	select {
	case got := <-secondWaiter.resolution:
		if got.packet == nil || got.commit == nil || got.fallback {
			t.Fatalf("N+1 resolution = %#v", got)
		}
	default:
		t.Fatal("N+1 was not released after N caller fsync")
	}
}

func TestDelegateAttention_DeliveryCommitsPreserveExactToolCallPairsAndStayProviderPrivate(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 2, 2)
	seedDelegateControllerIdle(t, c, "dlg_first", "")
	seedDelegateControllerIdle(t, c, "dlg_second", "")
	firstLease, firstWaiter := startDelegateDeliveryGeneration(t, c, "dlg_first", true)
	firstPlan := finishDelegateDeliveryGeneration(t, c, firstLease, "first result").deliveries[0]
	secondLease, secondWaiter := startDelegateDeliveryGeneration(t, c, "dlg_second", true)
	secondPlan := finishDelegateDeliveryGeneration(t, c, secondLease, "second result").deliveries[0]
	if _, err := deliverDelegatePacket(firstPlan, nil); err != nil {
		t.Fatalf("deliver first packet: %v", err)
	}
	if _, err := deliverDelegatePacket(secondPlan, nil); err != nil {
		t.Fatalf("deliver second packet: %v", err)
	}
	firstResolution := <-firstWaiter.resolution
	secondResolution := <-secondWaiter.resolution

	fs := afero.NewMemMapFs()
	sess := newDelegateToolResultPersistenceSession(t, c, fs)
	sess.queueDelegateDeliveryCommit("call-first", firstResolution.commit)
	sess.queueDelegateDeliveryCommit("call-second", secondResolution.commit)
	calls := []llm.ToolCallData{
		{ID: "call-second", Name: "delegate_send"},
		{ID: "call-first", Name: "delegate_send"},
	}
	results := []tool.ExecResult{
		{CallID: "call-second", ToolName: "delegate_send", Output: `{"status":"completed"}`},
		{CallID: "call-first", ToolName: "delegate_send", Output: `{"status":"completed"}`},
	}
	parts := []llm.ContentPart{
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call-second", Name: "delegate_send", Content: results[0].Output}},
		{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call-first", Name: "delegate_send", Content: results[1].Output}},
	}
	if err := sess.appendToolResults(context.Background(), calls, results, parts); err != nil {
		t.Fatalf("append paired delegate results: %v", err)
	}

	entries := decodeTranscriptEntries(t, fs, "/caller.jsonl")
	persisted := entries[len(entries)-1].Turn
	want := map[string]string{
		"call-first":  firstPlan.deliveryID,
		"call-second": secondPlan.deliveryID,
	}
	if len(persisted.DelegateDeliveryCommits) != len(want) {
		t.Fatalf("persisted delivery pairs = %#v", persisted.DelegateDeliveryCommits)
	}
	for _, commit := range persisted.DelegateDeliveryCommits {
		if want[commit.ToolCallID] != commit.DeliveryID {
			t.Fatalf("persisted delivery pair = %#v, want %q", commit, want[commit.ToolCallID])
		}
		delete(want, commit.ToolCallID)
	}
	if len(want) != 0 {
		t.Fatalf("missing persisted delivery pairs = %#v", want)
	}
	sess.mu.Lock()
	live := sess.history[len(sess.history)-1]
	sess.mu.Unlock()
	// The live history turn carries the same pairs as the persisted one: inline
	// cause adoption reads them off the history a later request presents, and
	// s.history is that history (#6068 finding 2). Privacy is the next check:
	// replay.Expand projects Message alone, so the IDs never reach the wire.
	if len(live.DelegateDeliveryCommits) != len(persisted.DelegateDeliveryCommits) {
		t.Fatalf("live turn delivery pairs = %#v, want the persisted %#v", live.DelegateDeliveryCommits, persisted.DelegateDeliveryCommits)
	}
	for i, commit := range live.DelegateDeliveryCommits {
		if commit != persisted.DelegateDeliveryCommits[i] {
			t.Fatalf("live delivery pair %d = %#v, want %#v", i, commit, persisted.DelegateDeliveryCommits[i])
		}
	}
	providerJSON, err := json.Marshal(replay.Expand([]schema.Turn{live}, replay.Scope{}))
	if err != nil {
		t.Fatalf("marshal provider history: %v", err)
	}
	if bytes.Contains(providerJSON, []byte(firstPlan.deliveryID)) || bytes.Contains(providerJSON, []byte(secondPlan.deliveryID)) {
		t.Fatalf("provider history exposed private delivery IDs: %s", providerJSON)
	}
}

func newDelegateToolResultPersistenceSession(t *testing.T, c *delegateTreeController, fs afero.Fs) *Session {
	t.Helper()
	writer, err := transcript.NewWriterWithFS(fs, "/caller.jsonl", transcript.Header{SessionID: "caller"})
	if err != nil {
		t.Fatalf("NewWriterWithFS: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	sess := &Session{id: "caller", delegateController: c}
	sess.attachTranscript(writer, nil)
	c.rootRuntime = sess
	return sess
}

func appendDelegateToolResultFixture(sess *Session, callID string) error {
	calls := []llm.ToolCallData{{ID: callID, Name: "delegate_send"}}
	results := []tool.ExecResult{{CallID: callID, ToolName: "delegate_send", Output: `{"status":"completed"}`}}
	parts := []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: callID, Name: "delegate_send", Content: results[0].Output}}}
	return sess.appendToolResults(context.Background(), calls, results, parts)
}

func decodeTranscriptEntries(t *testing.T, fs afero.Fs, path string) []transcript.Entry {
	t.Helper()
	data, err := afero.ReadFile(fs, path)
	if err != nil {
		t.Fatalf("read transcript: %v", err)
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	if !scanner.Scan() {
		t.Fatal("transcript header missing")
	}
	var entries []transcript.Entry
	for scanner.Scan() {
		entry, err := transcript.DecodeEntry(scanner.Bytes())
		if err != nil {
			t.Fatalf("decode transcript entry: %v", err)
		}
		entries = append(entries, entry)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan transcript: %v", err)
	}
	return entries
}

type delegateToolResultBarrierFS struct {
	afero.Fs
	syncEntered chan struct{}
	allowSync   chan struct{}
	blockSync   bool
	once        sync.Once
}

func newDelegateToolResultBarrierFS() *delegateToolResultBarrierFS {
	return &delegateToolResultBarrierFS{
		Fs:          afero.NewMemMapFs(),
		syncEntered: make(chan struct{}),
		allowSync:   make(chan struct{}),
	}
}

func (fs *delegateToolResultBarrierFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	file, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &delegateToolResultBarrierFile{File: file, fs: fs}, nil
}

type delegateToolResultBarrierFile struct {
	afero.File
	fs *delegateToolResultBarrierFS
}

func (file *delegateToolResultBarrierFile) Sync() error {
	if !file.fs.blockSync {
		return file.File.Sync()
	}
	file.fs.once.Do(func() { close(file.fs.syncEntered) })
	<-file.fs.allowSync
	return file.File.Sync()
}

// A steer that arrives while the session's tool-result append is still
// fsyncing waits in the durable steering queue; it never lands in history
// inside the unfinished tool round. It drains only after the round completes.
func TestSteeringArrivingDuringToolResultAppendWaitsForTheRoundToFinish(t *testing.T) {
	t.Parallel()
	fs := newDelegateToolResultBarrierFS()
	writer, err := transcript.NewWriterWithFS(fs, "/root.jsonl", transcript.Header{SessionID: "root-session"})
	if err != nil {
		t.Fatalf("create root transcript: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	root := &Session{id: "root-session", stateDir: t.TempDir()}
	root.attachTranscript(writer, nil)

	fs.blockSync = true
	// A fatal assertion below must not leave the append blocked in Sync while
	// it holds the writer mutex, or writer.Close in the cleanup above hangs.
	// Cleanups run last-in first-out, so this release runs before that Close.
	var releaseSync sync.Once
	release := func() { releaseSync.Do(func() { close(fs.allowSync) }) }
	t.Cleanup(release)
	done := make(chan error, 1)
	go func() {
		msg := llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "root-call", Name: "delegate", Content: `{"status":"running"}`}}}}
		done <- root.appendTurnWithDurableTranscriptMessage(schema.TurnToolResults, msg, msg)
	}()
	select {
	case <-fs.syncEntered:
	case err := <-done:
		t.Fatalf("tool-result append returned before fsync barrier: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("tool-result append never reached the fsync barrier")
	}

	if err := root.steerKind("arrived during tool round", events.SteeringKindNoteHandoff); err != nil {
		t.Fatalf("steer: %v", err)
	}
	queue := root.SteeringQueueSnapshot()
	if len(queue) != 1 || queue[0].Text != "arrived during tool round" {
		t.Fatalf("steering queue during blocked tool result = %#v", queue)
	}
	persisted, err := loadQueues(root.stateDir, root.id)
	if err != nil || len(persisted) != 1 || persisted[0].Text != "arrived during tool round" {
		t.Fatalf("durable steering queue during blocked tool result = %#v err=%v", persisted, err)
	}
	root.mu.Lock()
	for _, turn := range root.history {
		if turn.Kind == schema.TurnSteering {
			root.mu.Unlock()
			t.Fatalf("steering appended into unfinished tool round: %#v", turn)
		}
	}
	root.mu.Unlock()

	release()
	if err := <-done; err != nil {
		t.Fatalf("finish tool-result append: %v", err)
	}
	entries := decodeTranscriptEntries(t, fs.Fs, "/root.jsonl")
	if len(entries) != 1 || entries[0].Turn.Kind != schema.TurnToolResults {
		t.Fatalf("transcript before steering drain = %#v, want only the completed tool result", entries)
	}
}

// TestSession_RepetitionNudgeNamesConfiguredResultTool verifies that a session
// configured with ResultToolName threads that name into the registry's
// tool-repetition nudge.
func TestSession_RepetitionNudgeNamesConfiguredResultTool(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	target := filepath.Join(dir, "same.txt")
	if err := os.WriteFile(target, []byte("same content\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newSession(t, withDir(dir), withConfig(SessionConfig{
		ResultToolName: "report_done",
		AgentsDocPath:  filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	}))
	args, _ := json.Marshal(map[string]any{"file_path": target})
	env := execenv.NewLocalExecutionEnvironment(dir)
	first := s.reg.ExecuteCall(context.Background(), env, llm.ToolCallData{ID: "r1", Name: "read_file", Arguments: args})
	if first.IsError {
		t.Fatalf("first read_file failed: %s", first.Output)
	}
	second := s.reg.ExecuteCall(context.Background(), env, llm.ToolCallData{ID: "r2", Name: "read_file", Arguments: args})
	if second.IsError {
		t.Fatalf("second read_file failed: %s", second.Output)
	}
	_, nudge, ok := bytes.Cut([]byte(second.Output), []byte("\n\n"))
	if !ok || !tool.IsBreakerNudge(string(nudge)) {
		t.Fatalf("second read_file output missing breaker repetition nudge: %q", second.Output)
	}
	if !bytes.Contains(nudge, []byte("report_done")) ||
		bytes.Contains(nudge, []byte(tool.DefaultResultToolName)) ||
		bytes.Contains(nudge, []byte("your result tool")) {
		t.Fatalf("second read_file nudge = %q, want configured tool name report_done without default/placeholder", nudge)
	}
}

// A tool round whose results cannot be written to the transcript ends the turn
// with the write error: the model is not asked again over results the session
// failed to record.
func TestToolRoundStopsWhenToolResultsCannotBePersisted(t *testing.T) {
	t.Parallel()
	fs := &transcriptWriteFailFS{Fs: afero.NewMemMapFs()}
	writer, err := transcript.NewWriterWithFS(fs, "/session.jsonl", transcript.Header{SessionID: "persist-tools-failure"})
	if err != nil {
		t.Fatalf("NewWriterWithFS: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })

	adapter := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "call_1", Name: "display_html", Arguments: json.RawMessage(`{}`), Type: "function"})
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("asked again") },
	)
	sess := newSession(t, withAdapter(adapter))
	sess.transcript = writer
	// A display_html result that carries tool state is written durably, so its
	// write failure ends the round instead of being tolerated.
	sess.registerTool("display_html", "fails the transcript while running", map[string]any{
		"type":                 "object",
		"additionalProperties": false,
	}, func(context.Context, any) (any, error) {
		fs.fail = true
		return tool.StateResult{Output: "ran", State: map[string]any{"displayed": true}}, nil
	})

	_, err = sess.ProcessInput(tripwireCtx(t), "run the tool", nil)
	if !errors.Is(err, errInjectedTranscriptWrite) {
		t.Fatalf("ProcessInput error = %v, want the injected transcript write failure", err)
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("model requests = %d, want 1: the round must end when its results are not recorded", got)
	}
}

// A watch message that cannot be drained after a tool round ends the turn with
// that error: the model is not asked again as if the message had been handled.
func TestToolRoundStopsWhenWatchMessagesCannotBeDrained(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{ID: "call_1", Name: "task_list", Arguments: json.RawMessage(`{}`), Type: "function"})
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("asked again") },
	)
	sess := newSession(t, withAdapter(adapter))
	drainErr := errors.New("watch drain failed")
	ctx := context.WithValue(tripwireCtx(t), sessionToolRoundHooksKey{}, sessionToolRoundHooks{drainErr: drainErr})

	if _, err := sess.ProcessInput(ctx, "go", nil); !errors.Is(err, drainErr) {
		t.Fatalf("ProcessInput error = %v, want the drain failure", err)
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("model requests = %d, want 1", got)
	}
}
