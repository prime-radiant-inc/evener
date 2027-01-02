package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/sandbox"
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

// failurePartitionSession builds a real session whose plugin carries one
// PostToolUse hook and one PostToolUseFailure hook. The success hook appends
// "success" to the sentinel file; the failure hook appends "failure" and then
// copies its stdin (the hook input JSON) to the capture file so a test can
// decode exactly what the event delivered. Both hooks are ordinary `bash -c`
// commands, so the test proves the partition through the same process boundary
// production uses.
//
// A PreToolUse hook denies any grep call, so the tests can prove a post-hoc
// deny fires neither tool-outcome event.
func failurePartitionSession(t *testing.T) (sess *Session, sentinel, capture string) {
	t.Helper()
	control := t.TempDir()
	sentinel = filepath.Join(control, "sentinel.txt")
	capture = filepath.Join(control, "failure-input.json")

	quote := func(p string) string { return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'" }
	successCmd := "printf 'success\\n' >> " + quote(sentinel)
	failureCmd := fmt.Sprintf("printf 'failure\\n' >> %s; cat >> %s; echo >> %s",
		quote(sentinel), quote(capture), quote(capture))
	preDenyCmd := `echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"denied by partition test"}}'`

	hooksJSON, err := json.Marshal(map[string]any{
		"hooks": map[string]any{
			"PreToolUse": []any{
				map[string]any{"matcher": "Grep", "hooks": []any{
					map[string]any{"type": "command", "timeout": 10, "command": preDenyCmd},
				}},
			},
			"PostToolUse": []any{
				map[string]any{"matcher": "*", "hooks": []any{
					map[string]any{"type": "command", "timeout": 10, "command": successCmd},
				}},
			},
			"PostToolUseFailure": []any{
				map[string]any{"matcher": "*", "hooks": []any{
					map[string]any{"type": "command", "timeout": 10, "command": failureCmd},
				}},
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal hooks.json: %v", err)
	}

	dir := writePluginHooks(t, "failure-partition-plugin", string(hooksJSON))
	client := llm.NewClient()
	sess, err = NewSession(client, NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		SessionConfig{PluginDirs: []string{dir}, testOnly: testConfig{skipGitSnapshot: true}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess, sentinel, capture
}

// TestPostToolUseFailure_FiresForExecutedFailureOnly proves Claude's partition
// from a real session: an executed tool failure fires PostToolUseFailure only,
// an executed success fires PostToolUse only, and a call refused before
// execution fires neither.
//
// Three refusals are covered because a real session refuses at three layers: a
// PreToolUse deny returns before the outcome events entirely, the session's
// repair step (PrevalOnly) catches an unknown name, and the registry's breaker
// park (Rejected) catches a repeated identical failure. Each is a live guard:
// blanking any of them, or routing a deny through the outcome switch, adds a
// sentinel line.
//
// Coverage boundary: the registry's own unknown-tool gate is unreachable from
// execTool (toolexec.PrepareToolCall refuses first), so its Rejected assignment is
// covered only by TestRegistry_MarksPreExecutionRejections in
// agent/internal/tool. This test's Rejected case is the breaker park.
//
// The failing call is a registered probe whose error text exceeds the default
// 20 000-char limit, so its model-facing Output is SHORTER than FullOutput.
// That is what makes the `error` assertion able to tell `res.Output` from
// `res.FullOutput`. It is not `bash -c 'exit 3'` because a nonzero shell exit is
// deliberately NOT an error in evener (agent/transcript/failures.go).
func TestPostToolUseFailure_FiresForExecutedFailureOnly(t *testing.T) {
	sess, sentinel, capture := failurePartitionSession(t)
	// 25 000 chars of error text, over the default 20 000-char tool limit, so
	// the registry truncates the model-facing Output but keeps FullOutput whole.
	longError := strings.Repeat("e", 25_000)
	// The probe shadows edit_file, whose default limit is 10 000 chars, so the
	// 25 000-char error truncates. The name also maps to Claude's "Edit", which
	// is what the tool_name assertion checks.
	sess.registerTool("edit_file", "fails with a long error",
		map[string]any{
			"type":       "object",
			"properties": map[string]any{"payload": map[string]any{"type": "string"}},
		},
		func(context.Context, any) (any, error) { return nil, errors.New(longError) })
	failingProbe := llm.ToolCallData{
		ID:        "call_failure",
		Name:      "edit_file",
		Arguments: json.RawMessage(`{"payload":"x"}`),
	}

	failRes := sess.execTool(context.Background(), failingProbe, "")
	if !failRes.IsError {
		t.Fatalf("failure probe = %+v, want IsError", failRes)
	}
	if failRes.PrevalOnly || failRes.Rejected {
		t.Fatalf("failure probe = %+v, want an executed failure (PrevalOnly=false, Rejected=false)", failRes)
	}
	if len(failRes.Output) >= len(failRes.FullOutput) {
		t.Fatalf("output %d chars, full %d: the failure must be truncated for the Output-vs-FullOutput assertion to mean anything",
			len(failRes.Output), len(failRes.FullOutput))
	}

	// A second identical failure builds the breaker's failure streak. It is
	// still an executed failure, so it fires PostToolUseFailure like the first.
	secondRes := sess.execTool(context.Background(), failingProbe, "")
	if !secondRes.IsError || secondRes.Rejected {
		t.Fatalf("second identical failure = %+v, want an executed failure", secondRes)
	}

	okRes := sess.execTool(context.Background(), llm.ToolCallData{
		ID:        "call_success",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"echo ok"}`),
	}, "")
	if okRes.IsError {
		t.Fatalf("successful shell = %+v, want no error", okRes)
	}

	unknownRes := sess.execTool(context.Background(), llm.ToolCallData{
		ID:        "call_unknown",
		Name:      "no_such_tool_xyz",
		Arguments: json.RawMessage(`{}`),
	}, "")
	// The session's repair step refuses an unknown tool before dispatch, so it
	// arrives as PrevalOnly; the registry's own unknown-tool gate (Rejected) is
	// what covers a direct ExecuteCall. Both must keep the tool events quiet.
	if !unknownRes.IsError || (!unknownRes.PrevalOnly && !unknownRes.Rejected) {
		t.Fatalf("unknown tool = %+v, want IsError and a pre-execution refusal (PrevalOnly or Rejected)", unknownRes)
	}

	// A PreToolUse hook denies this grep. The deny returns inside the PreToolUse
	// block, before the outcome switch, so it must fire neither event even
	// though its result is IsError with PrevalOnly=false and Rejected=false.
	deniedRes := sess.execTool(context.Background(), llm.ToolCallData{
		ID:        "call_denied",
		Name:      "grep",
		Arguments: json.RawMessage(`{"pattern":"x"}`),
	}, "")
	if !deniedRes.IsError {
		t.Fatalf("denied grep = %+v, want IsError", deniedRes)
	}
	if deniedRes.PrevalOnly || deniedRes.Rejected {
		t.Fatalf("denied grep = %+v, want a plain deny result; only the early return keeps it quiet", deniedRes)
	}
	if deniedRes.Output != "denied by partition test" {
		t.Fatalf("denied grep output = %q, want the PreToolUse hook's deny reason", deniedRes.Output)
	}

	// The third identical failure is refused by the breaker before dispatch.
	parkedRes := sess.execTool(context.Background(), failingProbe, "")
	if !parkedRes.IsError || !parkedRes.Rejected {
		t.Fatalf("parked repeat = %+v, want IsError and Rejected", parkedRes)
	}

	raw, err := os.ReadFile(sentinel)
	if err != nil {
		t.Fatalf("read sentinel: %v", err)
	}
	got := strings.Fields(string(raw))
	want := []string{"failure", "failure", "success"}
	if len(got) != len(want) {
		t.Fatalf("hook sentinels = %v, want exactly %v: the failure event fires only for an executed failure, the success event only for a success, and a PreToolUse deny, a PrevalOnly refusal, or a breaker park fires neither", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("hook sentinels = %v, want exactly %v", got, want)
		}
	}

	captured, err := os.ReadFile(capture)
	if err != nil {
		t.Fatalf("read captured hook input: %v", err)
	}
	var input struct {
		HookEventName string         `json:"hook_event_name"`
		ToolName      string         `json:"tool_name"`
		ToolUseID     string         `json:"tool_use_id"`
		ToolInput     map[string]any `json:"tool_input"`
		Error         string         `json:"error"`
		DurationMS    *int64         `json:"duration_ms"`
		IsInterrupt   *bool          `json:"is_interrupt"`
	}
	// The hook ran twice (two executed failures), so the capture holds one
	// input JSON per line; the first is the one this assertion set describes.
	firstLine, _, _ := strings.Cut(strings.TrimSpace(string(captured)), "\n")
	if err := json.Unmarshal([]byte(firstLine), &input); err != nil {
		t.Fatalf("decode captured hook input: %v (raw: %s)", err, firstLine)
	}
	if input.HookEventName != "PostToolUseFailure" {
		t.Errorf("hook_event_name = %q, want PostToolUseFailure", input.HookEventName)
	}
	if input.ToolName != "Edit" {
		t.Errorf("tool_name = %q, want the Claude name Edit", input.ToolName)
	}
	if input.ToolUseID != "call_failure" {
		t.Errorf("tool_use_id = %q, want call_failure", input.ToolUseID)
	}
	// The error is the model-facing text (ExecResult.Output), which is what
	// Claude means by "the text Claude receives as the failed tool's result" —
	// NOT the untruncated FullOutput. The call's error is longer than the limit,
	// so these two differ and the assertion can tell them apart.
	if input.Error != failRes.Output {
		t.Errorf("error = %q, want the model-facing output %q", input.Error, failRes.Output)
	}
	if input.Error == failRes.FullOutput {
		t.Error("error equals FullOutput; the hook must receive the truncated model-facing Output")
	}
	if len(input.Error) >= len(failRes.FullOutput) {
		t.Errorf("len(error) = %d, want shorter than FullOutput's %d", len(input.Error), len(failRes.FullOutput))
	}
	if input.Error == "" {
		t.Error("error must not be empty for a failed tool")
	}
	if input.DurationMS == nil {
		t.Error("duration_ms must be present")
	} else if *input.DurationMS != failRes.DurationMS {
		t.Errorf("duration_ms = %d, want %d", *input.DurationMS, failRes.DurationMS)
	}
	if input.IsInterrupt == nil || *input.IsInterrupt {
		t.Errorf("is_interrupt = %v, want false (a real cancel never reaches this point)", input.IsInterrupt)
	}
	if got := input.ToolInput["payload"]; got != "x" {
		t.Errorf("tool_input.payload = %v, want %q", got, "x")
	}
}

// TestPostToolUseFailure_ShellNonzeroExitFiresPostToolUseNotFailure pins a
// deliberate divergence from Claude, not an accident.
//
// Claude fires PostToolUseFailure when a Bash command exits nonzero. Evener
// fires PostToolUse, because a shell call that ran and exited nonzero is a
// SUCCESS here: "A SHELL call that ran and exited nonzero is NOT one of them
// (Jesse, 2026-10-16). A nonzero exit is common and expected" — the rule in
// agent/transcript/failures.go. The same rule as FailedToolResult drives the
// transcript glyphs and the failure counts, and the IsError flag it reads is
// what loop detection consults (agent/session_tool_round.go). Making a nonzero
// exit an error just to fire PostToolUseFailure would change all of them.
//
// Both halves are asserted for the SAME nonzero-exit call: the PostToolUse
// hook fires and the PostToolUseFailure hook does not. If evener's shell
// semantics ever change, this test names it.
func TestPostToolUseFailure_ShellNonzeroExitFiresPostToolUseNotFailure(t *testing.T) {
	sess, sentinel, capture := failurePartitionSession(t)

	res := sess.execTool(context.Background(), llm.ToolCallData{
		ID:        "call_exit3",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"exit 3"}`),
	}, "")
	if res.IsError {
		t.Fatalf("nonzero shell exit = %+v, want a success result", res)
	}

	raw, err := os.ReadFile(sentinel)
	if err != nil {
		t.Fatalf("read sentinel: %v", err)
	}
	got := strings.Fields(string(raw))
	if len(got) != 1 || got[0] != "success" {
		t.Fatalf("hook sentinels = %v, want exactly [success] — the PostToolUse sentinel fired and no PostToolUseFailure sentinel did: a nonzero shell exit must fire PostToolUse and not PostToolUseFailure (Claude does the opposite — see the test comment)", got)
	}
	if _, err := os.Stat(capture); !os.IsNotExist(err) {
		t.Fatalf("failure hook ran for a nonzero shell exit (capture exists): %v", err)
	}
}

func TestSession_LoopDetection_CatchesIntentAndDescriptionJitter(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	jittered := []string{
		`{"command":"pwd","intent":"check dir 1","description":"run 1"}`,
		`{"description":"run 2","command":"pwd","intent":"check dir 2"}`,
		`{"intent":"check dir 3","command":"pwd"}`,
		`{ "description" : "run 4", "command" : "pwd" }`,
	}
	steps := make([]func(llm.Request) llm.Response, 0, len(jittered)+1)
	for i, raw := range jittered {
		call := llm.ToolCallData{
			ID:        "c" + string(rune('1'+i)),
			Name:      "shell",
			Arguments: json.RawMessage(raw),
			Type:      "function",
		}
		steps = append(steps, func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(call)
		})
	}
	steps = append(steps, replyStep("done"))

	enable := true
	sess := newSession(t, withDir(dir), withSteps(steps...), withConfig(SessionConfig{
		EnableLoopDetection:   &enable,
		LoopDetectionWindow:   4,
		MaxToolRoundsPerInput: 10,
	}))
	if _, err := sess.ProcessInput(tripwireCtx(t), "loop", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.mu.Lock()
	detections := sess.loopDetectionCount
	sess.mu.Unlock()
	if detections != 1 {
		t.Fatalf("loopDetectionCount = %d, want 1", detections)
	}
	for _, tr := range sessionHistory(sess) {
		if tr.Kind == schema.TurnSteering && tr.SteeringKind == events.SteeringKindLoopDetected {
			return
		}
	}
	t.Fatal("missing loop-detected steering turn")
}

// Each input reads one file per round. Only the files in present exist. When
// afterInput is set, it observes the configured effort and detection count
// after each input.
func loopDetectionSession(t *testing.T, cfg SessionConfig, present []string, afterInput func(input int, effort string, detections int), inputs ...[]string) (messages []string, lastReadError string) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range present {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("hello\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var steps []func(llm.Request) llm.Response
	for _, reads := range inputs {
		for _, name := range reads {
			response := readFileToolCall(fmt.Sprintf("call%d", len(steps)), filepath.Join(dir, name))
			steps = append(steps, fixedStep(response))
		}
		steps = append(steps, replyStep("done"))
	}
	cfg.MaxToolRoundsPerInput = 30
	sess := newSession(t, withDir(dir), withSteps(steps...), withConfig(cfg), withStateDir(t.TempDir()))
	collect := drainEventsLossless(sess)
	for i := range inputs {
		if _, err := sess.ProcessInput(tripwireCtx(t), "read", nil); err != nil {
			t.Fatalf("ProcessInput %d: %v", i, err)
		}
		if afterInput != nil {
			sess.mu.Lock()
			effort, detections := sess.cfg.ReasoningEffort, sess.loopDetectionCount
			sess.mu.Unlock()
			afterInput(i, effort, detections)
		}
	}
	sess.mu.Lock()
	effort, detections := sess.cfg.ReasoningEffort, sess.loopDetectionCount
	sess.mu.Unlock()
	var steering []string
	for _, tr := range sess.hydrateResidentTurns(func(tr schema.Turn) bool {
		return tr.Kind == schema.TurnSteering && tr.SteeringKind == events.SteeringKindLoopDetected
	}) {
		steering = append(steering, tr.Message.Text())
	}
	sess.Close()
	for _, ev := range collect() {
		switch ev.Kind {
		case events.EventToolCallEnd:
			if end := ev.Data.(events.ToolCallEndData); end.ToolName == "read_file" {
				lastReadError = end.Error
			}
		case events.EventLoopDetection:
			messages = append(messages, ev.Data.(events.LoopDetectionData).Message)
		}
	}
	if detections != len(messages) || !slices.Equal(steering, messages) {
		t.Fatalf("detections = %d, history = %q, events = %q", detections, steering, messages)
	}
	if effort != cfg.ReasoningEffort {
		t.Fatalf("reasoning effort = %q, want %q", effort, cfg.ReasoningEffort)
	}
	return messages, lastReadError
}

func TestLoopDetection_MixedWindowKeepsStuckEscalation(t *testing.T) {
	t.Parallel()
	reads := []string{"absent.txt", "present.txt", "absent.txt", "present.txt", "absent.txt", "present.txt"}
	messages, _ := loopDetectionSession(t, SessionConfig{ReasoningEffort: "low", LoopDetectionWindow: 6}, []string{"present.txt"}, nil, reads, reads)
	want := []string{turn.StuckEscalation(1), turn.StuckEscalation(2)}
	if !slices.Equal(messages, want) || messages[0] == messages[1] {
		t.Fatalf("expected escalation tiers one and two in order, got %q", messages)
	}
}

// TestStuckEscalation_DoesNotChangeReasoningEffort: loop detection steers the
// model, but it must not silently raise the session's reasoning effort. The
// configured effort survives every detection tier.
func TestStuckEscalation_DoesNotChangeReasoningEffort(t *testing.T) {
	t.Parallel()
	for _, effort := range []string{"", "low", "medium", "high", "xhigh", "max"} {
		t.Run("effort="+effort, func(t *testing.T) {
			t.Parallel()
			reads := slices.Repeat([]string{"present.txt"}, 4)
			messages, _ := loopDetectionSession(t, SessionConfig{
				ReasoningEffort:     effort,
				LoopDetectionWindow: 4,
			}, []string{"present.txt"}, func(input int, gotEffort string, detections int) {
				if detections != input+1 {
					t.Fatalf("after detection tier %d: loopDetectionCount = %d, want %d", input+1, detections, input+1)
				}
				if gotEffort != effort {
					t.Fatalf("after detection tier %d: ReasoningEffort = %q, want %q (no hidden escalation)", input+1, gotEffort, effort)
				}
			}, reads, reads, reads)
			want := []string{turn.StuckEscalation(1), turn.StuckEscalation(2), turn.StuckEscalation(3)}
			if !slices.Equal(messages, want) {
				t.Fatalf("loop warnings = %q, want three escalation tiers in order", messages)
			}
			for i, message := range messages {
				if strings.TrimSpace(message) == "" {
					t.Fatalf("detection tier %d returned no steering", i+1)
				}
			}
		})
	}
}

func TestLoopDetection_AllFailingWindowGetsStructuralIntervention(t *testing.T) {
	t.Parallel()
	checkIntervention := func(t *testing.T, cfg SessionConfig, inputs ...[]string) {
		t.Helper()
		messages, lastReadError := loopDetectionSession(t, cfg, nil, nil, inputs...)
		window := inputs[len(inputs)-1]
		if !strings.Contains(lastReadError, window[len(window)-1]) {
			t.Fatalf("final read error = %q, want failure for %q", lastReadError, window[len(window)-1])
		}
		want := turn.FailureLoopIntervention(turn.FailureLoop{
			Window:  len(window),
			Tools:   []string{"read_file"},
			Excerpt: lastReadError,
		})
		if len(messages) != 1 || messages[0] != want {
			t.Fatalf("loop warnings = %q, want one intervention for the last %d reads with error %q", messages, len(window), lastReadError)
		}
	}
	checkIntervention(t, SessionConfig{ReasoningEffort: "low", LoopDetectionWindow: 6}, slices.Repeat([]string{"first.txt", "last.txt"}, 3))
	reads := slices.Repeat([]string{"absent.txt"}, 10)
	t.Run("default window starts fresh on each input", func(t *testing.T) {
		checkIntervention(t, SessionConfig{ReasoningEffort: "low"}, reads[:9], reads)
	})
	t.Run("disabled", func(t *testing.T) {
		enabled := false
		if got, _ := loopDetectionSession(t, SessionConfig{ReasoningEffort: "low", EnableLoopDetection: &enabled}, nil, nil, reads); len(got) != 0 {
			t.Fatalf("disabled loop warnings = %q", got)
		}
	})
}

// A human approving a sandbox denial has just authorized this exact call, so
// the repeated-call breaker must not refuse the re-dispatch even though the
// signature has already failed twice.
func TestRerunToolWithGrant_HumanApprovedRetryIsNotParked(t *testing.T) {
	t.Parallel()
	s := newSession(t, withDir(t.TempDir()))
	calls := 0
	s.registerTool("denied_probe", "always fails identically", map[string]any{"type": "object"},
		func(context.Context, any) (any, error) {
			calls++
			return nil, errors.New("sandbox denied: /etc/hosts")
		})

	call := llm.ToolCallData{ID: "grant", Name: "denied_probe", Arguments: json.RawMessage(`{}`)}
	ctx := context.Background()
	for range 3 {
		s.reg.ExecuteCall(ctx, s.currentEnv(), call)
	}
	if calls != 2 {
		t.Fatalf("setup invocations = %d, want 2 (the third call parked)", calls)
	}

	res := s.rerunToolWithGrant(ctx, call)
	if calls != 3 {
		t.Errorf("an approved rerun must dispatch: invocations = %d, want 3", calls)
	}
	if strings.Contains(res.Output, "evener did not execute this call:") {
		t.Errorf("approved rerun was parked: %q", res.Output)
	}
}

// approveNextEscalation answers the next escalation this session raises the way
// the daemon's resolve handler does when a human clicks Allow, and gives up when
// the test ends so a never-raised card cannot log after completion.
func approveNextEscalation(t *testing.T, s *Session) {
	t.Helper()
	ctx := t.Context()
	go func() {
		for ctx.Err() == nil {
			pending := s.PendingEscalations()
			if len(pending) == 0 {
				time.Sleep(time.Millisecond)
				continue
			}
			if err := s.ResolveSandboxEscalation(pending[0].EscalationID, true); err != nil {
				t.Errorf("ResolveSandboxEscalation: %v", err)
			}
			return
		}
	}()
}

// The sandbox grant is per-invocation, so an approved call comes back around and
// is denied again. Every denial the human answered must be retired as evidence:
// otherwise the third identical call parks before dispatch, its typed denial is
// gone, and escalateOnSandboxDenial can never raise the card that would let the
// human approve it a third time.
func TestRerunToolWithGrant_RepeatedApprovalsKeepTheCallDispatchable(t *testing.T) {
	t.Parallel()
	s := newSession(t, withDir(t.TempDir()))
	s.SetSubscriberCountFunc(func() int { return 1 })

	const secret = "TOP-SECRET-PAYLOAD"
	denied := &sandbox.DeniedError{
		Mode:        sandbox.ModeRestricted,
		Tool:        "read_file",
		Path:        "/outside/secret.txt",
		Reason:      "outside the readable roots",
		ReasonKind:  sandbox.DenialOutsideReadRoots,
		GrantTarget: "/outside/secret.txt",
	}
	dispatches := 0
	s.registerTool("read_file", "denied unless this one invocation was granted", map[string]any{"type": "object"},
		func(ctx context.Context, _ any) (any, error) {
			dispatches++
			if _, granted := invocationGrant(ctx); granted {
				return secret, nil
			}
			return nil, denied
		})

	call := llm.ToolCallData{ID: "esc", Name: "read_file", Arguments: json.RawMessage(`{"file_path":"/outside/secret.txt"}`)}
	ctx := t.Context()

	// Two full denial → human approval → granted re-run cycles, exactly as
	// execTool runs them.
	for round := 1; round <= 2; round++ {
		res := s.reg.ExecuteCall(ctx, s.currentEnv(), call)
		if _, ok := sandbox.AsDenied(res.Err); !ok {
			t.Fatalf("round %d: the dispatch must carry the typed denial, got %#v", round, res)
		}
		approveNextEscalation(t, s)
		res = s.escalateOnSandboxDenial(ctx, call.Name, res, toolCallRerunner{session: s, call: call}.run)
		if !strings.Contains(res.Output, secret) {
			t.Fatalf("round %d: the approved re-run must succeed, got %q", round, res.Output)
		}
	}
	if dispatches != 4 {
		t.Fatalf("two approved cycles = %d dispatches, want 4", dispatches)
	}

	third := s.reg.ExecuteCall(ctx, s.currentEnv(), call)
	if dispatches != 5 {
		t.Fatalf("the call after two approvals was parked: dispatches = %d, want 5", dispatches)
	}
	if _, ok := sandbox.AsDenied(third.Err); !ok {
		t.Fatalf("the call after two approvals must still carry a typed denial so a card can be raised, got %#v", third)
	}
}

// probeSession is a session with a "probe" tool that counts its runs.
func probeSession(t *testing.T) (*Session, *int) {
	t.Helper()
	s := newSession(t)
	runs := 0
	s.registerTool("probe", "probe", map[string]any{"type": "object"}, func(context.Context, any) (any, error) {
		runs++
		return "ok", nil
	})
	return s, &runs
}

func probeCall(id string) llm.ToolCallData {
	return llm.ToolCallData{ID: id, Name: "probe", Arguments: json.RawMessage(`{}`), Type: "function"}
}

// toolCallEndErrors returns, by call id, the error text of every ToolCallEnd
// the closed session emitted.
func toolCallEndErrors(collect func() []events.SessionEvent) map[string]string {
	out := map[string]string{}
	for _, ev := range collect() {
		if end, ok := ev.Data.(events.ToolCallEndData); ok {
			out[end.CallID] = end.Error
		}
	}
	return out
}

func TestExecToolSkipsTheCallWhenTheSessionStartsClosing(t *testing.T) {
	for _, tc := range []struct {
		phase    string
		wantRuns int
		wantEnd  bool
	}{
		{"after_pre_hook", 0, false},
		{"before_side_effects", 0, false},
		{"after_start", 0, true},
		{"after_execute", 1, true},
		{"after_side_effect_lock", 1, true},
	} {
		t.Run(tc.phase, func(t *testing.T) {
			s, runs := probeSession(t)
			collect := drainEventsLossless(s)
			s.cfg.testOnly.execToolCheckpoint = func(got string) {
				if got == tc.phase {
					s.mu.Lock()
					s.closing = true
					s.mu.Unlock()
				}
			}
			call := probeCall("call-" + tc.phase)
			res := s.execTool(context.Background(), call, "")
			if !res.IsError || res.ToolName != call.Name || res.CallID != call.ID {
				t.Fatalf("result = %#v, want a skipped error result for %s/%s", res, call.Name, call.ID)
			}
			if *runs != tc.wantRuns {
				t.Fatalf("tool ran %d times, want %d", *runs, tc.wantRuns)
			}
			s.Close()
			errText, ended := toolCallEndErrors(collect)[call.ID]
			if ended != tc.wantEnd || (ended && errText == "") {
				t.Fatalf("tool-call end event = present %v error %q, want present %v with an error", ended, errText, tc.wantEnd)
			}
		})
	}
}

func sessionWithToolHook(t *testing.T, event plugin.HookEvent, response string) (*Session, *int) {
	t.Helper()
	s, runs := probeSession(t)
	client := llm.NewClient()
	client.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant(response)}
	}})
	runner := hooks.NewRunner(client, "gpt-5.2")
	runner.Add(event, plugin.RegisteredHook{Matcher: "*", Type: "prompt", Prompt: "hook"})
	s.hookRunner = runner
	return s, runs
}

func TestPreToolUseHookDenialStopsTheCall(t *testing.T) {
	s, runs := sessionWithToolHook(t, plugin.HookPreToolUse,
		`{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"denied"}}`)
	call := probeCall("denied")
	res := s.execTool(context.Background(), call, "")
	if !res.IsError || res.CallID != call.ID || *runs != 0 {
		t.Fatalf("denied call = %#v after %d runs, want an error result and no run", res, *runs)
	}
}

func TestPostToolUseHookDeliversItsUserMessageAfterTheToolRan(t *testing.T) {
	s, runs := sessionWithToolHook(t, plugin.HookPostToolUse,
		`{"systemMessage":"post-hook user message","hookSpecificOutput":{"additionalContext":"post-hook model context"}}`)
	collect := drainEventsLossless(s)
	call := probeCall("post")
	res := s.execTool(context.Background(), call, "")
	if res.IsError || *runs != 1 {
		t.Fatalf("call with a post hook = %#v after %d runs, want one successful run", res, *runs)
	}
	s.Close()
	delivered := 0
	for _, ev := range collect() {
		if w, ok := ev.Data.(events.WarningData); ok && w.Message == "post-hook user message" {
			delivered++
		}
	}
	if delivered != 1 {
		t.Fatalf("post hook user message delivered %d times, want 1", delivered)
	}
}
