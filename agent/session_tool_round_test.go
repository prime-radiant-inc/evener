package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/hubtool"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/tool/repair"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"

	"github.com/spf13/afero"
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

func registerRepairTool(t *testing.T, def llm.ToolDefinition) *tool.RegisteredTool {
	t.Helper()
	reg := tool.NewRegistry()
	if err := reg.Register(regTool(def)); err != nil {
		t.Fatal(err)
	}
	return reg.Get(def.Name)
}

func prepareToolArgs(registered *tool.RegisteredTool, callID, args string) toolexec.PrepareResult {
	return prepareNamedCall(llm.ToolCallData{ID: callID, Name: registered.Definition.Name, Arguments: json.RawMessage(args)}, registered)
}

func prepareRepairCall(t *testing.T, def llm.ToolDefinition, callID, args string) toolexec.PrepareResult {
	t.Helper()
	return prepareToolArgs(registerRepairTool(t, def), callID, args)
}

func jobWatchDefinition() llm.ToolDefinition {
	return tool.DefJobWatchNamed([]string{"job.notification"}, "communicate")
}

// Models sometimes send the intuitive argument name in place of the
// schema's spelling, with a plain string value. Each case below must fail
// raw validation (unknown property) and pass after the alias rename, so
// toolexec.PrepareToolCall heals the call instead of refusing it.
func TestPrepareToolCall_RenamesIntuitiveArgNames(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		def        llm.ToolDefinition
		args       string
		canonical  string
		wantDetail string
	}{
		{
			name:       "memory_search query to pattern",
			def:        tool.MemoryDefinition(tool.DefGrep(), "memory_search"),
			args:       `{"scope":"personal","query":"^x$"}`,
			canonical:  "pattern",
			wantDetail: "query→pattern",
		},
		{
			name:       "job_watch job_id to source",
			def:        jobWatchDefinition(),
			args:       `{"operation":"create","job_id":"job_1","note":"n"}`,
			canonical:  "source",
			wantDetail: "job_id→source",
		},
		{
			name:       "job_watch target to source",
			def:        jobWatchDefinition(),
			args:       `{"operation":"create","target":"job_1"}`,
			canonical:  "source",
			wantDetail: "target→source",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := prepareRepairCall(t, tc.def, "alias-"+tc.name, tc.args)
			if res.PrevalErr != "" {
				t.Fatalf("alias call still refused: %s", res.PrevalErr)
			}
			var got map[string]any
			if err := json.Unmarshal(res.Call.Arguments, &got); err != nil {
				t.Fatalf("unmarshal healed args: %v", err)
			}
			if _, ok := got[tc.canonical]; !ok {
				t.Fatalf("healed args missing %q: %v", tc.canonical, got)
			}
			found := false
			for _, c := range res.Changes {
				if c.Kind == repair.ChangeAlias && c.Field == tc.canonical && c.Detail == tc.wantDetail {
					found = true
				}
			}
			if !found {
				t.Fatalf("no ChangeAlias %q (%q) in %+v", tc.canonical, tc.wantDetail, res.Changes)
			}
		})
	}
}

// job_watch declares `source`, and the job_id/target aliases must heal to it
// without overwriting a canonical value the caller already sent: the safe-apply
// rule skips the rename when source is present, and the unknown job_id key
// drops with an unknown-property change instead.
func TestPrepareToolCall_JobWatchCanonicalSourceWins(t *testing.T) {
	t.Parallel()
	def := jobWatchDefinition()
	res := prepareRepairCall(t, def, "alias-jw-canonical", `{"operation":"create","source":"job_1","job_id":"job_2"}`)
	if res.PrevalErr != "" {
		t.Fatalf("call refused: %s", res.PrevalErr)
	}
	var got map[string]any
	if err := json.Unmarshal(res.Call.Arguments, &got); err != nil {
		t.Fatalf("unmarshal healed args: %v", err)
	}
	if got["source"] != "job_1" {
		t.Fatalf("canonical source overwritten: %v", got)
	}
	if _, ok := got["job_id"]; ok {
		t.Fatalf("unknown job_id key survived: %v", got)
	}
	for _, c := range res.Changes {
		if c.Kind == repair.ChangeAlias && c.Field == "source" {
			t.Fatalf("canonical source renamed anyway: %+v", res.Changes)
		}
	}
}

// job_watch refuses send and the receiver_* keys loudly at the handler —
// they name a receiver the watch derives itself. That refusal must fire
// BEFORE generic repair drops the keys: healing target→source would otherwise
// turn the refused call into a watch that silently delivers to the caller
// instead of the intended observer (the documented sidecar shape).
func TestPrepareToolCall_JobWatchRefusedKeysSurviveHealing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args string
		want string
	}{
		{
			name: "target plus send",
			args: `{"operation":"create","target":"job_1","send":{"to":"dlg_obs"}}`,
			want: "send is not a public argument",
		},
		{
			name: "job_id plus receiver_session_id",
			args: `{"operation":"create","job_id":"job_1","receiver_session_id":"s_1"}`,
			want: "derives its receiver from the watcher session",
		},
		{
			name: "source plus receiver_delegate_id",
			args: `{"operation":"create","source":"job_1","receiver_delegate_id":"dlg_obs"}`,
			want: "derives its receiver from the watcher session",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def := jobWatchDefinition()
			res := prepareRepairCall(t, def, "refused-"+tc.name, tc.args)
			if res.PrevalErr == "" {
				t.Fatalf("call healed into a watch instead of being refused: %+v", res.Changes)
			}
			if !strings.Contains(res.PrevalErr, tc.want) {
				t.Fatalf("refusal does not teach %q: %s", tc.want, res.PrevalErr)
			}
		})
	}
}

// A neutral receiver value is treated as omitted, matching the hub handler's
// reading of send:null and blank receiver_* — the pre-repair refusal must not
// turn those into failures a manager watch create used to accept.
func TestPrepareToolCall_JobWatchNeutralReceiverValuesPass(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args string
	}{
		{name: "null send", args: `{"operation":"create","hub":{"ref":"local:worker","events":["communicate"]},"send":null}`},
		{name: "blank receiver session", args: `{"operation":"create","hub":{"ref":"local:worker","events":["communicate"]},"receiver_session_id":""}`},
		{name: "null receiver delegate", args: `{"operation":"create","hub":{"ref":"local:worker","events":["communicate"]},"receiver_delegate_id":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def := hubtool.WatchDefinition(jobWatchDefinition())
			res := prepareRepairCall(t, def, "neutral-"+tc.name, tc.args)
			if res.PrevalErr != "" {
				t.Fatalf("neutral receiver value refused: %s", res.PrevalErr)
			}
		})
	}
}

// The job tools name their identifier job_id — the spelling the rest of the
// harness already uses for the concept (transcript refs, watch frames,
// jobstore wire JSON). The old target spelling is a clean break: refused as
// an unknown property with no reverse alias, per the unification ruling.
func TestPrepareToolCall_JobToolsJobIdIsCanonical(t *testing.T) {
	t.Parallel()
	for _, def := range []llm.ToolDefinition{tool.DefJobStatus(), tool.DefJobStop()} {
		registered := registerRepairTool(t, def)
		res := prepareToolArgs(registered, "jid-"+def.Name, `{"job_id":"job_1"}`)
		if res.PrevalErr != "" {
			t.Fatalf("%s: canonical job_id refused: %s", def.Name, res.PrevalErr)
		}
		for _, c := range res.Changes {
			if c.Kind == repair.ChangeAlias {
				t.Fatalf("%s: canonical job_id renamed: %+v", def.Name, res.Changes)
			}
		}
		res2 := prepareToolArgs(registered, "old-"+def.Name, `{"target":"job_1"}`)
		if res2.PrevalErr == "" {
			t.Fatalf("%s: old target spelling must be a clean break, not healed: %+v", def.Name, res2.Changes)
		}
	}
}

// The retired target spelling is refused during preparation for both job
// tools, before generic repair can drop it: a call carrying both target and
// job_id would otherwise run the job_id while the transcript still names the
// old target — a mismatch between what was asked and what ran.
func TestPrepareToolCall_JobToolsRefuseRetiredTarget(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		def  llm.ToolDefinition
		args string
	}{
		{name: "job_status target beside job_id", def: tool.DefJobStatus(), args: `{"target":"job_a","job_id":"job_b"}`},
		{name: "job_stop target alone", def: tool.DefJobStop(), args: `{"target":"job_a"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := prepareRepairCall(t, tc.def, "retired-"+tc.name, tc.args)
			if res.PrevalErr == "" {
				t.Fatalf("retired target ran instead of refusing: %+v", res.Changes)
			}
			if !strings.Contains(res.PrevalErr, "uses job_id, not target") {
				t.Fatalf("refusal does not teach the new name: %s", res.PrevalErr)
			}
		})
	}
}

// The content family names its text payload content across tools —
// memory_write's body, notes_agent_set's note, delegate_send's and
// communicate's message all become content. The old spellings are a clean
// break: refused as unknown properties, with no reverse alias.
func TestPrepareToolCall_ContentFamilyCanonical(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		def   llm.ToolDefinition
		valid string
		old   string
	}{
		{
			name:  "memory_write",
			def:   tool.DefMemoryWrite(),
			valid: `{"scope":"personal","file_path":"go.md","when":"w","content":"# Fact"}`,
			old:   `{"scope":"personal","file_path":"go.md","when":"w","body":"# Fact"}`,
		},
		{
			name:  "notes_agent_set",
			def:   tool.DefNotesAgentSet(),
			valid: `{"content":"the note"}`,
			old:   `{"note":"the note"}`,
		},
		{
			name:  "delegate_send",
			def:   tool.DefDelegateSend(),
			valid: `{"to":"dlg_x","content":"hello"}`,
			old:   `{"to":"dlg_x","message":"hello"}`,
		},
		{
			name:  "communicate",
			def:   tool.DefCommunicate(),
			valid: `{"content":"hello"}`,
			old:   `{"message":"hello"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registered := registerRepairTool(t, tc.def)
			res := prepareToolArgs(registered, "cf-"+tc.name, tc.valid)
			if res.PrevalErr != "" {
				t.Fatalf("%s: canonical content refused: %s", tc.name, res.PrevalErr)
			}
			for _, c := range res.Changes {
				if c.Kind == repair.ChangeAlias {
					t.Fatalf("%s: canonical content renamed: %+v", tc.name, res.Changes)
				}
			}
			res2 := prepareToolArgs(registered, "old-"+tc.name, tc.old)
			if res2.PrevalErr == "" {
				t.Fatalf("%s: old spelling must be a clean break, not healed: %+v", tc.name, res2.Changes)
			}
		})
	}
}

// Array-valued arguments can never be healed by a key rename — the renamed
// value still fails the string schema — so the alias table deliberately has
// no entries for the plural names below. Those calls must stay refused with
// the plain missing-required error that names the real field; pin that so
// the entries cannot silently come back as an unhealing "repair" that emits a
// rename notice on a call that still fails.
func TestPrepareToolCall_ArrayValuedPluralArgsAreNotRenamed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		def           llm.ToolDefinition
		args          string
		requiredInErr string
	}{
		{
			name:          "urls_remove ids stays unknown",
			def:           tool.DefUrlsRemove(),
			args:          `{"ids":["u_1","u_2"]}`,
			requiredInErr: "Required arguments: id (string)",
		},
		{
			name:          "grep patterns stays unknown",
			def:           tool.DefGrep(),
			args:          `{"patterns":["^a$","^b$"]}`,
			requiredInErr: "pattern (string)",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := prepareRepairCall(t, tc.def, "noalias-"+tc.name, tc.args)
			if res.PrevalErr == "" {
				t.Fatalf("array-valued call unexpectedly healed: %+v", res.Changes)
			}
			if !strings.Contains(res.PrevalErr, tc.requiredInErr) {
				t.Fatalf("refusal does not name the required field, alias may have fired: %s", res.PrevalErr)
			}
			for _, c := range res.Changes {
				if c.Kind == repair.ChangeAlias {
					t.Fatalf("array-valued arg renamed: %+v", res.Changes)
				}
			}
		})
	}
}

// tool_search declares `query` as a real parameter, so the query→pattern
// alias must never fire there even though the same key gets renamed on
// memory_search. The trailing `path` forces a repair pass (unknown
// property) so this exercises the skip inside applyAliases, not just the
// happy path where repair never runs.
func TestPrepareToolCall_KeepsRealQueryParamOnToolSearch(t *testing.T) {
	t.Parallel()
	res := prepareRepairCall(t, tool.DefToolSearch(), "ts", `{"intent":"Finding job tools","query":"job","path":"x"}`)
	if res.PrevalErr != "" {
		t.Fatalf("tool_search call refused: %s", res.PrevalErr)
	}
	var got map[string]any
	if err := json.Unmarshal(res.Call.Arguments, &got); err != nil {
		t.Fatal(err)
	}
	if got["query"] != "job" {
		t.Fatalf("real query param mangled: %v", got)
	}
	for _, c := range res.Changes {
		if c.Kind == repair.ChangeAlias && c.Field == "pattern" {
			t.Fatalf("query wrongly renamed on tool_search: %+v", res.Changes)
		}
	}
}

func delegateSandboxDefinition() llm.ToolDefinition {
	return tool.DefDelegateWithSandbox([]string{"subagent"}, tool.DelegateSandboxSchema{
		Available:   true,
		Modes:       []string{"off", "read-only", "workspace-write", "restricted"},
		SandboxEnum: []string{"off", "read-only", "read-only+nonet", "workspace-write", "workspace-write+nonet", "restricted", "restricted+nonet", "nonet"},
	})
}

// The delegate sandbox schema now uses a single `sandbox` enum encoding both
// mode and network (e.g. "read-only+nonet") instead of separate `sandbox` +
// `sandbox_net` fields with a oneOf constraint. These tests verify that a
// legacy `sandbox_net` field is refused before validation (it is no longer in
// the schema), and the handler rejects invalid combos like
// "off+nonet" (off applies no network confinement) with a clear error naming
// the `sandbox` field.

// Test: a delegate call with a legacy `sandbox_net` field must NOT be silently
// repaired away — the field no longer exists on the schema, and dropping it
// would launch the delegate with the caller's network request ignored. The
// prevalidation layer refuses it with guidance to use the sandbox enum.
func TestPrepareToolCall_DelegateLegacySandboxNetRefused(t *testing.T) {
	t.Parallel()
	const args = `{"prompt":"ping","agent_type":"subagent","isolation":"worktree",` +
		`"sandbox":"off","sandbox_net":true,"reasoning_effort":"low","delegation_allowance":0}`
	res := prepareRepairCall(t, delegateSandboxDefinition(), "legacy-net", args)
	// sandbox_net is not a parameter on this surface: it must be refused with
	// enum guidance, not silently dropped by repair.
	if res.PrevalErr == "" {
		t.Fatal("expected sandbox_net to be refused at prevalidation, got none")
	}
	for _, want := range []string{"sandbox_net is not a parameter", "sandbox=\"read-only+nonet\""} {
		if !strings.Contains(res.PrevalErr, want) {
			t.Fatalf("refusal must mention %q, got: %q", want, res.PrevalErr)
		}
	}
}

// Test: the schema has no oneOf constraint — sandbox_net is not a property.
func TestDelegateSandboxSchemaNoOneOfOrSandboxNet(t *testing.T) {
	t.Parallel()
	def := delegateSandboxDefinition()
	params := def.Parameters
	if _, hasOneOf := params["oneOf"]; hasOneOf {
		t.Fatal("schema still has a oneOf constraint")
	}
	props := params["properties"].(map[string]any)
	if _, hasNet := props["sandbox_net"]; hasNet {
		t.Fatal("schema still has sandbox_net property")
	}
	sandboxProp, ok := props["sandbox"].(map[string]any)
	if !ok {
		t.Fatal("schema missing sandbox property")
	}
	enum, ok := sandboxProp["enum"].([]string)
	if !ok {
		t.Fatal("sandbox property missing enum")
	}
	// Verify combined enum values are present.
	for _, want := range []string{"off", "read-only", "read-only+nonet", "nonet"} {
		if !slices.Contains(enum, want) {
			t.Fatalf("sandbox enum missing %q: %v", want, enum)
		}
	}
}

func TestExecTool_DelegateRejectsUnsupportedWaitWithoutStarting(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	s.stateDir = t.TempDir()

	for _, tc := range []struct {
		name string
		args string
	}{
		{name: "max_wait_ms", args: `{"prompt":"must not start","max_wait_ms":1000}`},
		{name: "block", args: `{"prompt":"must not start","block":true}`},
		{name: "block_timeout_ms", args: `{"prompt":"must not start","block_timeout_ms":1000}`},
		{name: "background", args: `{"prompt":"must not start","background":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(s.delegateController.Snapshot().rows)
			res := s.execTool(context.Background(), llm.ToolCallData{
				ID:        "delegate-unsupported-" + tc.name,
				Name:      "delegate",
				Arguments: json.RawMessage(tc.args),
			}, "")
			if !res.IsError {
				t.Fatalf("delegate with unsupported %s succeeded: %s", tc.name, res.FullOutput)
			}
			if !strings.Contains(res.FullOutput, tc.name) {
				t.Fatalf("delegate error omitted unsupported parameter %s: %s", tc.name, res.FullOutput)
			}
			if got := len(s.delegateController.Snapshot().rows); got != before {
				t.Fatalf("invalid delegate call started %d delegate(s), want none", got-before)
			}
		})
	}
}

// Test: the handler rejects sandbox="off+nonet" (off has no network
// confinement) with a clear error naming the sandbox field.
func TestExecTool_DelegateOffPlusNonetRejectedByHandler(t *testing.T) {
	t.Parallel()
	s := sbxDelegateSession(t, sandbox.HostFacts{OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true})
	if err := registerDelegateTool(s.reg, s); err != nil {
		t.Fatalf("register delegate tool: %v", err)
	}
	res := s.execTool(context.Background(), llm.ToolCallData{
		ID:        "off-nonet",
		Name:      "delegate",
		Arguments: json.RawMessage(`{"prompt":"ping","sandbox":"off+nonet"}`),
	}, "")
	if !res.IsError {
		t.Fatalf("expected error for off+nonet (off has no network confinement), got: %s", res.FullOutput)
	}
	if strings.Contains(res.FullOutput, "Required arguments: task") {
		t.Fatalf("error misattributes failure to missing 'task': %s", res.FullOutput)
	}
	if !strings.Contains(res.FullOutput, "sandbox") {
		t.Fatalf("error does not name the sandbox field: %s", res.FullOutput)
	}
}

func prepareTaskListCall(t *testing.T, call llm.ToolCallData) toolexec.PrepareResult {
	t.Helper()
	return prepareNamedCall(call, registerRepairTool(t, tool.DefTaskList(nil)))
}

func newTaskListSession(t *testing.T, storeName string) *Session {
	t.Helper()
	s := newSession(t)
	s.stateDir = t.TempDir()
	registerTaskTools(s.reg, &toolDeps{
		emit:           func(events.EventData) {},
		steer:          func(string, string) error { return nil },
		resultToolName: func() string { return "communicate" },
		taskGuard: taskGuard{
			getOrCreateTaskStore: func() *taskpkg.TaskStore {
				return taskpkg.NewTaskStore(t.TempDir(), storeName)
			},
			markUsed: func() {},
		},
	})
	return s
}

// The issue #626 failure family (update entries sent under the append
// branch's "tasks" array, observed 17 times in a live session) is now
// structurally unrepresentable: task_list has no action enum and no
// tasks/updates arrays, so the old malformed shape cannot be formed. These
// tests replace the #626 regression tests: they pin that the REMAINING
// wrong-shape failure modes — old action-shaped calls and update entries in
// the add array — fail with errors the repair layer can explain against the
// new schema, through the real prevalidation seam.
func TestPrepareToolCall_OldTaskListActionShapeRejected(t *testing.T) {
	t.Parallel()
	call := llm.ToolCallData{
		ID:   "old-shape",
		Name: "task_list",
		// The retired action key, exactly as an old session (or a model that
		// learned the pre-rework contract) would send it.
		Arguments: json.RawMessage(`{"action":"update","updates":[{"id":1,"status":"done"}]}`),
	}
	res := prepareTaskListCall(t, call)
	if res.PrevalErr == "" {
		t.Fatalf("expected prevalidation failure for action-shaped call, got none (changes: %v)", res.Changes)
	}
	if !strings.Contains(res.PrevalErr, "action") {
		t.Fatalf("error must name the retired action argument: %q", res.PrevalErr)
	}
}

// An update entry misfiled into the add array must fail validation with an
// error that names the add item's requirements — the same explainability the
// #626 fix established, carried to the new schema.
func TestPrepareToolCall_UpdateEntryInAddArrayExplains(t *testing.T) {
	t.Parallel()
	call := llm.ToolCallData{
		ID:   "misfiled",
		Name: "task_list",
		// An update-shaped entry (id + status) inside add, where the schema
		// demands type/description/prompt.
		Arguments: json.RawMessage(`{"add":[{"id":1,"status":"in_progress"}]}`),
	}
	res := prepareTaskListCall(t, call)
	if res.PrevalErr == "" {
		t.Fatalf("expected prevalidation failure for update entry in add, got none (changes: %v)", res.Changes)
	}
	if !strings.Contains(res.PrevalErr, "add") || !strings.Contains(res.PrevalErr, "description") {
		t.Fatalf("error must name the add item requirements: %q", res.PrevalErr)
	}
}

// The same misfiled-entry call through execTool must surface the targeted
// task-list diagnostic before generic schema repair can discard its fields.
func TestExecTool_TaskListMisfiledEntrySurfacesTargetedPrevalidation(t *testing.T) {
	t.Parallel()
	s := newTaskListSession(t, "misfiled")
	res := s.execTool(context.Background(), llm.ToolCallData{
		ID:        "misfiled-exec",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"add":[{"id":1,"status":"in_progress"}]}`),
	}, "")
	if !res.IsError {
		t.Fatalf("expected error for update-shaped entry in add, got: %s", res.FullOutput)
	}
	if !strings.Contains(res.FullOutput, "add entry 0") || !strings.Contains(res.FullOutput, "id") || !strings.Contains(res.FullOutput, "status") {
		t.Fatalf("model-visible error must name the misfiled add fields: %s", res.FullOutput)
	}
}

func TestExecTool_TaskListBriefSurfacesTargetedPrevalidation(t *testing.T) {
	t.Parallel()
	s := newTaskListSession(t, "brief-prevalidation")
	res := s.execTool(context.Background(), llm.ToolCallData{
		ID:        "brief-exec",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"add":[{"type":"implement","description":"write test","prompt":"write test","brief":"wrong field"}]}`),
	}, "")
	if !res.IsError {
		t.Fatalf("expected targeted brief validation error, got: %s", res.FullOutput)
	}
	if !strings.Contains(res.FullOutput, "brief") || !strings.Contains(res.FullOutput, "required field named") || !strings.Contains(res.FullOutput, "description") {
		t.Fatalf("model-visible error = %q, want targeted brief guidance", res.FullOutput)
	}
}

// widgetSchema is a custom tool schema with additionalProperties:false so a
// model call using the "path" alias (instead of the declared "file_path")
// fails schema validation and must go through repair before it can execute.
func widgetSchema() map[string]any {
	return widgetCallSchema(map[string]any{
		"file_path": map[string]any{"type": "string"},
	}, "file_path")
}

func widgetCallSchema(properties map[string]any, required ...string) map[string]any {
	req := make([]any, len(required))
	for i, field := range required {
		req[i] = field
	}
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           properties,
		"required":             req,
	}
}

func widgetCall(id, args string) llm.ToolCallData {
	return llm.ToolCallData{ID: id, Name: "widget", Arguments: json.RawMessage(args)}
}

// drainRepairedEvents collects EventToolCallRepaired payloads from a session's
// event stream until it closes (i.e. after sess.Close()).
func drainRepairedEvents(sess *Session) <-chan []events.ToolCallRepairedData {
	out := make(chan []events.ToolCallRepairedData, 1)
	go func() {
		var repaired []events.ToolCallRepairedData
		for ev := range sess.Events() {
			if d, ok := ev.Data.(events.ToolCallRepairedData); ok {
				repaired = append(repaired, d)
			}
		}
		out <- repaired
	}()
	return out
}

// execWidgetCallForEvents registers a widget tool with params, runs call while
// draining the session's event stream, and returns the result and ToolCallStart
// payloads emitted before Close.
func execWidgetCallForEvents(t *testing.T, params map[string]any, call llm.ToolCallData) (tool.ExecResult, []events.ToolCallStartData) {
	t.Helper()
	s := newSession(t)
	s.stateDir = t.TempDir()
	s.registerTool("widget", "does a thing", params, func(ctx context.Context, args any) (any, error) {
		return "ok", nil
	})
	collect := drainEvents(s)
	res := s.execTool(context.Background(), call, "")
	s.Close()
	var starts []events.ToolCallStartData
	for _, ev := range collect() {
		if d, ok := ev.Data.(events.ToolCallStartData); ok {
			starts = append(starts, d)
		}
	}
	return res, starts
}

// TestExecTool_RepairableMalformedArgsPreserveOriginalInEvents proves that when
// toolexec.PrepareToolCall repairs malformed (but repairable) tool arguments, the live
// tool-call events carry the model's ORIGINAL argument bytes, not the repaired
// form -- so live display matches reload (SentArguments). The Description (intent)
// must also be empty for invalid-JSON originals, matching reload which skips
// intent extraction when RawArguments is set.
func TestExecTool_RepairableMalformedArgsPreserveOriginalInEvents(t *testing.T) {
	t.Parallel()
	const originalArgs = `{file_path: "/x", intent: "editing"}` // bare keys -- repairable
	res, starts := execWidgetCallForEvents(t, widgetCallSchema(map[string]any{
		"file_path": map[string]any{"type": "string"},
		"intent":    map[string]any{"type": "string"},
	}, "file_path"), widgetCall("call_repairable", originalArgs))
	if res.IsError {
		t.Fatalf("execTool failed: %s", res.FullOutput)
	}
	if len(starts) != 1 {
		t.Fatalf("got %d ToolCallStart events, want 1", len(starts))
	}
	if starts[0].ArgumentsJSON != originalArgs {
		t.Fatalf("ArgumentsJSON = %q, want original %q (live must match reload SentArguments)", starts[0].ArgumentsJSON, originalArgs)
	}
	if starts[0].Description != "" {
		t.Fatalf("Description = %q, want empty for invalid-JSON-original call (reload skips intent when RawArguments is set)", starts[0].Description)
	}
}

// TestExecTool_InvalidJSONWithValidLeadingMemberHidesIntent is a regression
// guard for finding A direction 1: invalid JSON with a valid leading member (a
// missing comma after "intent"). Go's json.Unmarshal discards the map on any
// syntax error (no partial population), so live does NOT show intent today --
// which already agrees with reload (RawArguments is set, intent skipped). The
// json.Valid gate the fix adds preserves this: it skips the unmarshal of
// known-invalid bytes entirely, keeping the two paths semantically identical.
func TestExecTool_InvalidJSONWithValidLeadingMemberHidesIntent(t *testing.T) {
	// Missing comma between members: {"intent":"foo" "bar":"baz"}.
	// json.Unmarshal stores "intent" then errors at the missing separator.
	const originalArgs = `{"intent":"foo" "bar":"baz"}`
	_, starts := execWidgetCallForEvents(t, widgetCallSchema(map[string]any{
		"intent": map[string]any{"type": "string"},
		"bar":    map[string]any{"type": "string"},
	}, "intent"), widgetCall("call_invalid_leading", originalArgs))
	// The call is correctly rejected (invalid JSON is not repairable), but
	// execTool still emits a ToolCallStart event before the PrevalErr dispatch.
	if len(starts) != 1 {
		t.Fatalf("got %d ToolCallStart events, want 1", len(starts))
	}
	// Reload keys intent off RawArguments != "" (set only when !json.Valid).
	// These bytes are not valid JSON, so RawArguments is set on the durable
	// record and reload shows NO intent. The live path must agree: a partial
	// unmarshal that happens to populate "intent" before the syntax error
	// must NOT surface it.
	if starts[0].Description != "" {
		t.Fatalf("Description = %q, want empty: invalid-JSON original must not show intent (reload shows none when RawArguments is set)", starts[0].Description)
	}
}

// TestExecTool_OversizedValidJSONSuppressesIntent proves finding 4: oversized
// VALID JSON is rejected by ValidateRawArguments (byte length), so the live path
// suppresses intent (Description=""). The reload side now applies the same
// size gate via tool.ValidateRawArguments in the projection (see
// TestProjectTurn_OversizedValidJSONSuppressesIntent) and in the markdown
// rendering (see TestRenderMarkdown_OversizedValidJSONSuppressesIntent), so
// both paths suppress intent consistently. This test pins the live safety
// suppression (no intent) that the fix preserves.
func TestExecTool_OversizedValidJSONSuppressesIntent(t *testing.T) {
	t.Parallel()
	// Valid JSON object but over the 2 MiB MaxToolArgumentBytes limit.
	large := strings.Repeat("x", 2*1024*1024+10)
	originalArgs := `{"intent":"a","bar":"` + large + `"}`
	res, starts := execWidgetCallForEvents(t, widgetCallSchema(map[string]any{
		"intent": map[string]any{"type": "string"},
		"bar":    map[string]any{"type": "string"},
	}, "intent"), widgetCall("call_oversized", originalArgs))
	// Oversized bytes are rejected pre-validation; execTool returns an error result.
	if !res.IsError {
		t.Fatalf("expected oversized args to be rejected, got success: %s", res.FullOutput)
	}
	if len(starts) != 1 {
		t.Fatalf("got %d ToolCallStart events, want 1", len(starts))
	}
	// Live suppresses intent for rejected bytes (RawArgumentsRejected). The
	// finding notes reload diverges (RawArguments == "" for oversized valid
	// JSON, so reload shows intent). This assertion pins the live suppression
	// the fix must preserve.
	if starts[0].Description != "" {
		t.Fatalf("Description = %q, want empty: RawArgumentsRejected must suppress intent", starts[0].Description)
	}
}

// TestExecTool_ValidNoncanonicalArgsCanonicalizeLikeTranscript proves finding B:
// VALID but noncanonical arguments (extra whitespace, HTML-sensitive chars in a
// string value) must render the same live as reload. The transcript persistence
// path compacts and HTML-escapes valid JSON (json.Marshal of json.RawMessage),
// so the live ArgumentsJSON must too -- emitting raw original bytes diverges.
func TestExecTool_ValidNoncanonicalArgsCanonicalizeLikeTranscript(t *testing.T) {
	t.Parallel()
	// Valid JSON with extra whitespace and HTML-sensitive chars: < > &.
	const originalArgs = `{  "intent" : "b<c & d" , "x" : 1  }`
	// The canonical form is compact + HTML-escaped. Hard-coded (not computed
	// via json.Marshal) so the test is independent of the same function the
	// production code uses — a no-op json.Marshal would not hide behind the
	// expected value matching itself.
	const wantCanonical = `{"intent":"b\u003cc \u0026 d","x":1}`
	if wantCanonical == originalArgs {
		t.Fatalf("fixture is already canonical; test cannot prove non-trivial canonicalization")
	}
	res, starts := execWidgetCallForEvents(t, widgetCallSchema(map[string]any{
		"intent": map[string]any{"type": "string"},
		"x":      map[string]any{"type": "number"},
	}, "intent"), widgetCall("call_noncanonical", originalArgs))
	if res.IsError {
		t.Fatalf("execTool failed: %s", res.FullOutput)
	}
	if len(starts) != 1 {
		t.Fatalf("got %d ToolCallStart events, want 1", len(starts))
	}
	if starts[0].ArgumentsJSON != wantCanonical {
		t.Fatalf("ArgumentsJSON = %q\nwant canonical (matches reload transcript): %q", starts[0].ArgumentsJSON, wantCanonical)
	}
}

// aliasedWidgetRepairTurn runs one ProcessInput round whose fake model calls a
// custom widget with the aliased "path" argument and then communicates; it
// returns the repaired-event payloads emitted before Close.
func aliasedWidgetRepairTurn(t *testing.T, configure func(*Session), onCall func(any)) []events.ToolCallRepairedData {
	t.Helper()
	aliasedCall := widgetCall("call1", `{"path":"/x"}`)
	comm := communicateCall("c1", "done")
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(aliasedCall) }, func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(comm) })
	sess := newSession(t, withAdapter(f))

	sess.registerTool("widget", "does a thing", widgetSchema(), func(ctx context.Context, args any) (any, error) {
		if onCall != nil {
			onCall(args)
		}
		return "done", nil
	})
	if configure != nil {
		configure(sess)
	}

	repairedCh := drainRepairedEvents(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "call widget", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()
	return <-repairedCh
}

// TestSession_RepairsAliasedArgAndEmitsEvent drives a full ProcessInput round
// where the fake model calls a custom tool using an off-distribution alias
// ("path" instead of the declared "file_path"). execTool must heal the args
// before dispatch (so the executor sees "file_path", not "path") and must
// emit EventToolCallRepaired recording the change.
func TestSession_RepairsAliasedArgAndEmitsEvent(t *testing.T) {
	var gotArgs map[string]any
	repaired := aliasedWidgetRepairTurn(t, nil, func(args any) {
		gotArgs, _ = args.(map[string]any)
	})

	if gotArgs == nil {
		t.Fatal("tool executor never ran")
	}
	if gotArgs["file_path"] != "/x" {
		t.Fatalf("tool did not receive healed file_path: %v", gotArgs)
	}
	if _, ok := gotArgs["path"]; ok {
		t.Fatalf("unhealed 'path' key reached the tool: %v", gotArgs)
	}
	if len(repaired) == 0 || repaired[0].ToolName != "widget" {
		t.Fatalf("EventToolCallRepaired not emitted: %+v", repaired)
	}
	if len(repaired[0].Changes) == 0 {
		t.Fatalf("expected repair changes recorded: %+v", repaired[0])
	}
}

// TestSession_RepairedThenDeniedCallStillEmitsRepairedEvent covers the
// telemetry guard: EventToolCallRepaired must fire even when a PreToolUse hook
// denies the (already-healed) call, since repair happens before the hook
// block runs.
func TestSession_RepairedThenDeniedCallStillEmitsRepairedEvent(t *testing.T) {
	t.Parallel()
	var toolRan bool
	repaired := aliasedWidgetRepairTurn(t, func(sess *Session) {
		runner := hooks.NewRunner(nil, "")
		runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
			Matcher: "widget",
			Type:    "command",
			Command: `printf '%s' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"denied for test"}}'`,
			Timeout: 5,
		})
		sess.hookRunner = runner
	}, func(any) {
		toolRan = true
	})

	if toolRan {
		t.Fatal("denied tool call must not execute")
	}
	if len(repaired) == 0 || repaired[0].ToolName != "widget" {
		t.Fatalf("EventToolCallRepaired not emitted for repaired-then-denied call: %+v", repaired)
	}
}

// TestExecTool_RejectedCommunicateLiveVsReload drives a REAL ProcessInput session
// through a REJECTED communicate call (malformed args that RepairJSON cannot heal →
// PrevalOnly rejection) and pins BOTH sides of the contract:
//
//	(a) LIVE: execTool rejects the call before dispatch (PrevalErr), so the
//	    communicate Exec function never runs and the session emits NO
//	    EventCommunicate for the rejected call (live suppression). A second,
//	    valid communicate call in the same turn DOES emit EventCommunicate,
//	    proving the suppression is call-specific, not a blanket block.
//
//	(b) RELOAD: the persisted transcript, projected through ProjectTurn (the
//	    hub's reload/projection path), renders the rejected communicate as a
//	    commandExecution tool/error item — NOT an agentMessage — with the raw
//	    bytes surfaced in ArgumentsJSON per the IsError && PrevalOnly gate at
//	    apptranscript.go:670. This fails if the projection regresses to the old
//	    agentMessage behavior or the gate widens back to IsError alone.
//
// No fabricated live side, no mocks beyond the scripted in-process adapter, no
// synthetic ProjectTurn construction: the transcript is written by the real
// session and read back from disk.
func TestExecTool_RejectedCommunicateLiveVsReload(t *testing.T) {
	t.Parallel()
	// Trailing comma is unrepairable by RepairJSON (it deliberately does not fix
	// trailing commas), so toolexec.PrepareToolCall sets PrevalErr → execTool returns a
	// PrevalOnly error result without calling the communicate Exec function.
	const malformedArgs = `{"content":"hi","next":"send_and_end_turn",}`
	rejectedCall := llm.ToolCallData{
		ID:        "call_rej_comm",
		Name:      "communicate",
		Arguments: json.RawMessage(malformedArgs),
		Type:      "function",
	}
	// Sanity: confirm RepairJSON cannot heal these bytes, so the test exercises
	// a genuine PrevalOnly rejection (not a healed call).
	if repaired, changes := repair.RepairJSON([]byte(malformedArgs)); len(changes) != 0 || json.Valid(repaired) {
		t.Fatalf("test seed %q must be unrepairable (RepairJSON changes=%d valid=%v)", malformedArgs, len(changes), json.Valid(repaired))
	}

	// Step 0: the model emits the malformed communicate call (rejected).
	// Step 1: the model emits a valid communicate (end_turn=true) so the turn
	// ends cleanly and the live side emits exactly one EventCommunicate — for
	// the recovered call, NOT the rejected one.
	recoveredCall := communicateCall("call_ok_comm", "recovered")
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(rejectedCall) }, func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(recoveredCall) })
	sess := newSession(t, withAdapter(f), withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		StateDir:         t.TempDir(), // enables transcript persistence for reload
	}))

	collect := drainEvents(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "call communicate", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	var commEvents []events.CommunicateData
	for _, ev := range collect() {
		if ev.Kind == events.EventCommunicate {
			if d, ok := ev.Data.(events.CommunicateData); ok {
				commEvents = append(commEvents, d)
			}
		}
	}

	// (a) LIVE: no EventCommunicate for the rejected call. The recovered call
	// (end_turn=true) DID deliver, so exactly one EventCommunicate is expected.
	for _, d := range commEvents {
		if d.CallID == "call_rej_comm" {
			t.Fatalf("live emitted EventCommunicate for rejected call (must be suppressed): %+v", d)
		}
	}
	if len(commEvents) != 1 {
		t.Fatalf("want exactly 1 EventCommunicate (for the recovered call), got %d: %+v", len(commEvents), commEvents)
	}
	if commEvents[0].CallID != "call_ok_comm" {
		t.Fatalf("EventCommunicate CallID = %q, want call_ok_comm (the recovered call)", commEvents[0].CallID)
	}

	// (b) RELOAD: read the persisted transcript from disk and project it through
	// ProjectTurn — the hub's reload/projection path. The rejected communicate
	// must render as a commandExecution tool/error item, NOT an agentMessage.
	transcriptPath := sess.TranscriptPath()
	if transcriptPath == "" {
		t.Fatal("session has no transcript path; StateDir was not set")
	}
	// The registry must be shared across all turns: the assistant turn seeds
	// CommRawArgs (the raw malformed bytes) and the tool-results turn reads
	// them to render the rejected communicate. A per-turn registry would lose
	// that cross-turn linkage.
	reg := apptranscript.NewToolCallRegistry()
	proj, err := apptranscript.ItemTurnProjectionFromFile(transcriptPath, 128<<20, func(turn schema.Turn, turnID string, turnIndex int) []appwire.ThreadItem {
		items, _ := apptranscript.ProjectTurnParts(turnID, turnIndex, turn, reg, nil, apptranscript.ToolResultOutputImages)
		return items
	})
	if err != nil {
		t.Fatalf("ItemTurnProjectionFromFile: %v", err)
	}
	turns := proj.Turns

	// Find the rejected communicate item across all projected turns. It must
	// be a commandExecution (tool/error), not an agentMessage.
	var rejItem *appwire.ThreadItem
	for i := range turns {
		for j := range turns[i].Items {
			item := &turns[i].Items[j]
			if item.CallID == "call_rej_comm" {
				rejItem = item
			}
		}
	}
	if rejItem == nil {
		t.Fatalf("rejected communicate (call_rej_comm) not found in projected turns; turns=%+v", turns)
	}
	if rejItem.Type != "commandExecution" {
		t.Fatalf("rejected communicate Type = %q, want commandExecution (not agentMessage) — the IsError && PrevalOnly gate must render it as a tool/error item", rejItem.Type)
	}
	if rejItem.Status != appwire.TurnStatusFailed {
		t.Errorf("rejected communicate Status = %q, want %q", rejItem.Status, appwire.TurnStatusFailed)
	}
	if !rejItem.PrevalOnly {
		t.Error("rejected communicate PrevalOnly = false, want true (the gate is IsError && PrevalOnly)")
	}
	// The raw malformed bytes must surface in ArgumentsJSON — that is the
	// "raw bytes surfaced per the IsError && PrevalOnly gate" contract.
	if rejItem.ArgumentsJSON != malformedArgs {
		t.Errorf("rejected communicate ArgumentsJSON = %q, want raw malformed bytes %q", rejItem.ArgumentsJSON, malformedArgs)
	}
	if rejItem.ToolName != "communicate" {
		t.Errorf("rejected communicate ToolName = %q, want communicate", rejItem.ToolName)
	}
	// F5 (Low): rejected communicate items must carry a rejection diagnostic
	// in Error and a CompletedAt stamp, matching ordinary tool-result items.
	if rejItem.Error == "" {
		t.Error("rejected communicate Error = empty, want a non-empty rejection diagnostic")
	}
	if rejItem.CompletedAt == nil {
		t.Error("rejected communicate CompletedAt = nil, want a non-nil timestamp stamp")
	}

	// The recovered (healed) communicate must render as an agentMessage — the
	// same message live delivered — proving the gate distinguishes rejected
	// from healed, not a blanket tool-error render. A healed communicate
	// renders as agentMessage (not commandExecution), so it carries Text, not
	// CallID — match on the delivered message text instead.
	var recoveredAgentMsg bool
	for i := range turns {
		for j := range turns[i].Items {
			item := &turns[i].Items[j]
			if item.Type == "agentMessage" && item.Text == "recovered" {
				recoveredAgentMsg = true
			}
		}
	}
	if !recoveredAgentMsg {
		t.Errorf("recovered communicate did not render as agentMessage{Text: %q}; the healed call should deliver the same message live delivered", "recovered")
	}
}

// A Chat Completions tool call may execute a repaired form of its arguments
// while the model's original argument bytes must still be what the next
// request replays. Here the model sends valid, non-canonical JSON whose offset
// is a string, so the schema rejects it and toolexec.PrepareToolCall coerces the offset
// for local execution. The replay must not adopt that execution
// representation.

// argumentReplayDial is pxDial without the discarded event stream: a session
// event channel has exactly one consumer, so this test hands it to the
// repaired-call collector instead.
func argumentReplayDial(t *testing.T, instance, ref string, instances map[string]registry.Provider, opts ...sessionOpt) (*Session, <-chan []events.ToolCallRepairedData) {
	t.Helper()
	stateDir := t.TempDir()
	client := registryClientAt(t, stateDir, instances, []string{instance})
	profile := withTestSessionNamer(client, resolveClientProfile(t, client, ref))
	sess := newSession(t, append([]sessionOpt{withClient(client), withProfile(profile), withStateDir(stateDir)}, opts...)...)
	return sess, drainRepairedEvents(sess)
}

func TestChatWarmToolLoopReplaysOriginalArgumentsAfterRepair(t *testing.T) {
	t.Parallel()

	const firstLine = "replay guard first line"
	const secondLine = "replay guard second line"
	work := t.TempDir()
	file := filepath.Join(work, "argument_replay.txt")
	pxMust(t, os.WriteFile(file, []byte(firstLine+"\n"+secondLine+"\n"), 0o644))

	// The model's own argument bytes: valid JSON, spaced so canonical encoding
	// differs, with the path JSON-escaped and offset sent as a string.
	quotedPath, err := json.Marshal(file)
	pxMust(t, err)
	originalArgs := fmt.Sprintf(`{ "file_path" : %s, "offset" : "0" }`, quotedPath)

	readCall, err := json.Marshal(map[string]any{
		"role": "assistant",
		"tool_calls": []any{map[string]any{
			"index": 0,
			"id":    "call_1",
			"type":  "function",
			"function": map[string]any{
				"name":      "read_file",
				"arguments": originalArgs,
			},
		}},
	})
	pxMust(t, err)

	w := pxServe(t, func(n int, rw http.ResponseWriter) {
		if n == 1 {
			pxSSE(rw, pxChatFrame, "resp_1", readCall)
			return
		}
		pxSSE(rw, pxChatFrame, fmt.Sprintf("resp_%d", n), pxDone(n, true))
	})
	instances := map[string]registry.Provider{"tooldial": {
		Base: "openai-compatible", APIKey: "test", DefaultModel: "dial-model", InheritModels: new(false),
		Transport: registry.Transport{BaseURL: w.url},
		Models:    map[string]registry.Model{"dial-model": {}},
	}}
	sess, repairedCh := argumentReplayDial(t, "tooldial", "tooldial/dial-model", instances, withDir(work))

	pxTurn(t, sess, "read the guard file")

	bodies := w.reqs(t, 2) // a retry must not be able to mask a rejected call
	repaired := closeAndDrainRepairedEvents(sess, repairedCh)
	replay := pxDecode(t, bodies[1])

	// One pass over the warm request recovers the executed result and the
	// replayed call.
	var toolOutput, replayedArgs string
	var sawToolResult, sawReplayedCall bool
	for _, raw := range replay.Messages {
		var msg struct {
			Role       string `json:"role"`
			ToolCallID string `json:"tool_call_id"`
			Content    string `json:"content"`
			ToolCalls  []struct {
				ID       string `json:"id"`
				Function struct {
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		}
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		if msg.Role == "tool" && msg.ToolCallID == "call_1" {
			toolOutput, sawToolResult = msg.Content, true
		}
		for _, call := range msg.ToolCalls {
			if call.ID == "call_1" {
				replayedArgs, sawReplayedCall = call.Function.Arguments, true
			}
		}
	}

	// (a) The repaired call really executed: the tool result carries the file.
	if !sawToolResult {
		t.Fatalf("request 2 has no tool result for call_1:\n%s", bodies[1])
	}
	if !strings.Contains(toolOutput, firstLine) || !strings.Contains(toolOutput, secondLine) {
		t.Fatalf("tool result for call_1 = %q, want the file contents", toolOutput)
	}

	// (b) The invalid input is diagnosed: a coerce_type repair on offset.
	wantChange := string(repair.ChangeCoerceType) + ":offset:"
	var sawRepair bool
	for _, event := range repaired {
		if event.ToolName != "read_file" || event.CallID != "call_1" {
			continue
		}
		for _, change := range event.Changes {
			if strings.HasPrefix(change, wantChange) {
				sawRepair = true
			}
		}
	}
	if !sawRepair {
		t.Fatalf("no %q repair for call_1, got %+v", wantChange, repaired)
	}

	// (c) The exact model bytes replay on the assistant tool call.
	if !sawReplayedCall {
		t.Fatalf("request 2 has no assistant tool call with id call_1:\n%s", bodies[1])
	}
	if replayedArgs != originalArgs {
		t.Fatalf("replayed arguments = %q, want the model's original bytes %q", replayedArgs, originalArgs)
	}
}

func TestSession_ProcessInputRepairsOrphanedAssistantToolCallsBeforeModelRequest(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	var validationErr error
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		validationErr = validateRecoveredToolCallHistory(req.Messages)
		return agenttest.FinalResponse("recovered")
	})
	c := llm.NewClient()
	c.Register(f)

	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}

	var dangerousRuns atomic.Int32
	if err := sess.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        "dangerous",
			Description: "side-effecting test tool that must not be replayed during history repair",
			Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
		},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			dangerousRuns.Add(1)
			return "ran", nil
		},
	}); err != nil {
		t.Fatalf("register dangerous tool: %v", err)
	}

	sess.history = []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("start")),
		schema.NewTurn(schema.TurnAssistant, llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_ok", Name: "shell", Arguments: json.RawMessage(`{"command":"true"}`), Type: "function"}},
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_missing", Name: "dangerous", Arguments: json.RawMessage(`{}`), Type: "function"}},
			},
		}),
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("call_ok", "shell", "already done", false)),
	}

	out, err := sess.ProcessInput(context.Background(), "please continue", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if strings.TrimSpace(out) != "recovered" {
		t.Fatalf("ProcessInput output = %q, want recovered", out)
	}
	if validationErr != nil {
		t.Fatal(validationErr)
	}
	if got := dangerousRuns.Load(); got != 0 {
		t.Fatalf("orphan repair re-ran dangerous tool %d time(s); missing tool calls must be repaired, not replayed", got)
	}

	missing, ok := findToolResultInHistory(sess.history, "call_missing")
	if !ok {
		t.Fatalf("session history did not persist synthetic result for call_missing: %s", turnKinds(sess.history))
	}
	if missing.Name != "dangerous" {
		t.Fatalf("synthetic result name = %q, want dangerous", missing.Name)
	}
	if !missing.IsError {
		t.Fatalf("synthetic result IsError = false, want true")
	}
	text := fmt.Sprint(missing.Content)
	for _, want := range []string{"unavailable", "interrupted", "not rerun"} {
		if !strings.Contains(strings.ToLower(text), want) {
			t.Fatalf("synthetic result content %q does not explain %q", text, want)
		}
	}

	userIdx := lastTurnIndex(sess.history, schema.TurnUserInput)
	repairIdx := turnIndexWithToolResult(sess.history, "call_missing")
	if repairIdx < 0 || userIdx < 0 || repairIdx >= userIdx {
		t.Fatalf("repair turn must be persisted before the new user input; repairIdx=%d userIdx=%d history=%s", repairIdx, userIdx, turnKinds(sess.history))
	}
}

func TestResumeHistoryRepairsOrphanedAssistantToolCallsBeforeLaterUserInput(t *testing.T) {
	t.Parallel()
	entries := []transcript.Entry{
		{Kind: "entry", Seq: 0, Turn: schema.NewTurn(schema.TurnUserInput, llm.User("start"))},
		{Kind: "entry", Seq: 1, Turn: schema.NewTurn(schema.TurnAssistant, llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_done", Name: "shell", Arguments: json.RawMessage(`{"command":"true"}`), Type: "function"}},
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call_lost", Name: "apply_patch", Arguments: json.RawMessage(`{"patch":"*** Begin Patch\n*** End Patch"}`), Type: "function"}},
			},
		})},
		{Kind: "entry", Seq: 2, Turn: schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("call_done", "shell", "ok", false))},
		{Kind: "entry", Seq: 3, Turn: schema.NewTurn(schema.TurnUserInput, llm.User("commit it"))},
	}

	history := ResumeHistory(entries)
	if got, want := len(history), 5; got != want {
		t.Fatalf("len(history) = %d, want %d; history=%s", got, want, turnKinds(history))
	}
	if history[3].Kind != schema.TurnToolResults {
		t.Fatalf("history[3].Kind = %s, want TOOL_RESULTS before later user input; history=%s", history[3].Kind, turnKinds(history))
	}
	if history[4].Kind != schema.TurnUserInput || history[4].Message.Text() != "commit it" {
		t.Fatalf("history[4] = %+v, want original later user input preserved after repair", history[4])
	}
	lost, ok := findToolResultInHistory(history, "call_lost")
	if !ok {
		t.Fatalf("missing synthetic result for call_lost; history=%s", turnKinds(history))
	}
	if lost.Name != "apply_patch" || !lost.IsError {
		t.Fatalf("synthetic lost result = %+v, want apply_patch error result", lost)
	}
	if doneCount := countToolResultsInHistory(history, "call_done"); doneCount != 1 {
		t.Fatalf("call_done result count = %d, want existing result preserved exactly once", doneCount)
	}
}

func TestExpandHistoryProjectsToolResultBeforeInterleavedSteering(t *testing.T) {
	t.Parallel()
	const callID = "call_with_steering"
	history := []schema.Turn{
		schema.NewTurn(schema.TurnAssistant, llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{{
				Kind: llm.ContentToolCall,
				ToolCall: &llm.ToolCallData{
					ID:        callID,
					Name:      "communicate",
					Type:      "function",
					Arguments: json.RawMessage(`{"content":"done","end_turn":true}`),
				},
			}},
		}),
		schema.NewTurn(schema.TurnSteering, llm.User("commit them")),
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed(callID, "communicate", `{"accepted":true,"end_turn":true}`, false)),
	}

	messages := replay.Expand(history, replay.Scope{})
	if len(messages) != 3 {
		t.Fatalf("projected messages = %d, want 3: %+v", len(messages), messages)
	}
	if messages[0].Role != llm.RoleAssistant || messages[1].Role != llm.RoleTool || messages[2].Role != llm.RoleUser {
		t.Fatalf("projected roles = %s,%s,%s, want assistant,tool,user", messages[0].Role, messages[1].Role, messages[2].Role)
	}
	if messages[1].ToolCallID != callID {
		t.Fatalf("projected tool result call ID = %q, want %q", messages[1].ToolCallID, callID)
	}
	if messages[2].Text() != "commit them" {
		t.Fatalf("projected steering = %q, want commit them", messages[2].Text())
	}
}

// Repairing an orphaned tool call retries a pending caller watch send: the
// restored frame reaches its receiver once, and repairing again later does not
// deliver it again.
func TestRepairOrphanedToolResultsRetriesPendingCallerWatchSend(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	jm := s.jobManager
	const watchedJobID = "job_caller_watch"
	appendForwardedChildCallerWatchSend(t, jm, s.ID(), watchedJobID)
	if err := jm.restoreWatchSendPending(); err != nil {
		t.Fatalf("restore pending watch send: %v", err)
	}
	seedOrphanedToolCallHistory(t, s)

	if repaired := s.repairOrphanedToolResults(context.Background(), "test"); repaired != 1 {
		t.Fatalf("repairs = %d, want 1 for the seeded orphaned tool call", repaired)
	}
	var delivered []ExternalNotification
	drainDelivered := func() {
		t.Helper()
		s.DrainExternalNotifications(func(n ExternalNotification) error {
			delivered = append(delivered, n)
			return nil
		})
	}
	drainDelivered()
	if len(delivered) != 1 {
		t.Fatalf("delivered notifications = %d, want the one pending caller watch send", len(delivered))
	}
	if delivered[0].Kind != events.SteeringKindNotification || delivered[0].JobID != watchedJobID || !strings.Contains(delivered[0].Text, "delivery_restore_pending") {
		t.Fatalf("delivered = %+v, want the restored caller watch frame for %q", delivered[0], watchedJobID)
	}
	if pending := loadWatchSendRecord(t, jm).Pending; len(pending) != 0 {
		t.Fatalf("pending watch sends after delivery = %+v, want none", pending)
	}

	seedOrphanedToolCallHistory(t, s)
	if repaired := s.repairOrphanedToolResults(context.Background(), "test"); repaired != 1 {
		t.Fatalf("repeated repairs = %d, want 1", repaired)
	}
	drainDelivered()
	if len(delivered) != 1 {
		t.Fatalf("delivered notifications after repeated repair = %d, want no duplicate", len(delivered))
	}
}

func validateRecoveredToolCallHistory(messages []llm.Message) error {
	pending := map[string]string{}
	results := map[string]int{}

	for i, msg := range messages {
		if len(pending) > 0 && msg.Role != llm.RoleTool {
			return fmt.Errorf("message %d role %s arrived while assistant tool calls were unanswered: %v", i, msg.Role, pending)
		}
		switch msg.Role {
		case llm.RoleAssistant:
			for _, part := range msg.Content {
				if part.Kind == llm.ContentToolCall && part.ToolCall != nil {
					pending[part.ToolCall.ID] = part.ToolCall.Name
				}
			}
		case llm.RoleTool:
			for _, part := range msg.Content {
				if part.Kind != llm.ContentToolResult || part.ToolResult == nil {
					continue
				}
				id := part.ToolResult.ToolCallID
				results[id]++
				delete(pending, id)
			}
		}
	}
	if len(pending) > 0 {
		return fmt.Errorf("request ended with unanswered assistant tool calls: %v", pending)
	}
	if results["call_ok"] != 1 {
		return fmt.Errorf("call_ok result count = %d, want 1", results["call_ok"])
	}
	if results["call_missing"] != 1 {
		return fmt.Errorf("call_missing synthetic result count = %d, want 1", results["call_missing"])
	}
	return nil
}

func countToolResultsInHistory(history []schema.Turn, callID string) int {
	var count int
	for _, turn := range history {
		for _, part := range turn.Message.Content {
			if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID == callID {
				count++
			}
		}
	}
	return count
}

func findToolResultInHistory(history []schema.Turn, callID string) (*llm.ToolResultData, bool) {
	for i := range history {
		for j := range history[i].Message.Content {
			part := history[i].Message.Content[j]
			if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID == callID {
				return part.ToolResult, true
			}
		}
	}
	return nil, false
}

func turnIndexWithToolResult(history []schema.Turn, callID string) int {
	for i := range history {
		for _, part := range history[i].Message.Content {
			if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID == callID {
				return i
			}
		}
	}
	return -1
}

func lastTurnIndex(history []schema.Turn, kind schema.TurnKind) int {
	for i := range slices.Backward(history) {
		if history[i].Kind == kind {
			return i
		}
	}
	return -1
}

func turnKinds(history []schema.Turn) string {
	kinds := make([]string, len(history))
	for i, turn := range history {
		kinds[i] = string(turn.Kind)
	}
	return strings.Join(kinds, ",")
}

// executeAskUserCall runs one ask_user call through the session's real registry.
func executeAskUserCall(t *testing.T, sess *Session, args map[string]any) tool.ExecResult {
	t.Helper()
	return sess.reg.ExecuteCall(context.Background(), sess.env, agenttest.AskUserCall("c1", args))
}

// TestPendingAskArguments_AvailableWithNoEventConsumer proves an external
// ask-responder (evener run --ask-responder) can read the full pending
// ask_user questions from durable session state, with NOBODY ever reading
// Session.Events() — the event channel is best-effort (session_events.go:
// "a full buffer drops"), so a caller for whom missing one would leave state
// permanently wrong (a real pending question the responder never sees) must
// not depend on it. registerAskTool's Exec records each call's own
// arguments into this state the moment it runs, independent of whether
// anything ever drains the event stream.
func TestPendingAskArguments_AvailableWithNoEventConsumer(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	sess := newSession(t, withSteps(func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) }))
	// No goroutine, no select, nothing: sess.Events() is never called.

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "pick a db", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	pending := sess.PendingAskArguments()
	if len(pending) != 1 {
		t.Fatalf("PendingAskArguments = %d entries, want 1", len(pending))
	}
	questions, err := ParseAskUserCallArguments(pending[0])
	if err != nil {
		t.Fatalf("ParseAskUserCallArguments(PendingAskArguments()[0]): %v", err)
	}
	if len(questions) != 1 || questions[0].Question != "Which datastore for the ingest path?" {
		t.Fatalf("questions = %+v", questions)
	}
	if len(questions[0].Options) != 2 || questions[0].Options[0].Description == "" {
		t.Fatalf("option detail lost: %+v", questions[0].Options)
	}
}

// TestPendingAskArguments_OneEntryPerCallInOrder: two ask_user calls in one
// round record two entries, in call order, each parseable to its own
// question — a responder answering the whole round needs every call's
// questions, not just the first.
func TestPendingAskArguments_OneEntryPerCallInOrder(t *testing.T) {
	t.Parallel()
	ask1 := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	ask2 := agenttest.AskUserCall("ask2", agenttest.AskUserArgsTwoQuestions())
	sess := newSession(t, withSteps(func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask1, ask2) }))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "pick a db and a name", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	pending := sess.PendingAskArguments()
	if len(pending) != 2 {
		t.Fatalf("PendingAskArguments = %d entries, want 2", len(pending))
	}
	q1, err := ParseAskUserCallArguments(pending[0])
	if err != nil || len(q1) != 1 {
		t.Fatalf("first entry = %+v, %v", q1, err)
	}
	q2, err := ParseAskUserCallArguments(pending[1])
	if err != nil || len(q2) != 2 {
		t.Fatalf("second entry = %+v, %v", q2, err)
	}
}

// TestPendingAskArguments_ClearedByAnsweringSteeringCarrierNotStale:
// processOneInput's steering-carrier entry clear (session_lifecycle.go)
// used to assign s.askPending = nil directly, bypassing the shared
// setAskPendingLocked/clearAskPending path — leaving askPendingCallArgs
// holding the PREVIOUS call's arguments after the clear. Driven through
// the real steering-carrier entry point (AcceptClientMutationSteer,
// claimSteeringCarrierTurn, acceptSteeringCarrierInput — the same
// production path TestAskUser_RestoreResolvesAcrossUserSteer drives, minus
// its restore/assert tail), a new ask_user call the carrier's own turn
// posts must not sit alongside that stale entry.
func TestPendingAskArguments_ClearedByAnsweringSteeringCarrierNotStale(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ask1 := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	ask2 := agenttest.AskUserCall("ask2", agenttest.AskUserArgsTwoQuestions())
	c := llm.NewClient()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask1) }, func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask2) })
	c.Register(adapter)
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{StateDir: dir}))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := len(sess.PendingAskArguments()); got != 1 {
		t.Fatalf("pre-carrier PendingAskArguments = %d, want 1 (test setup broken)", got)
	}

	if err := sess.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-1",
		Input:            clientMutationInput("please hold", nil, nil),
	}); err != nil {
		t.Fatalf("AcceptClientMutationSteer: %v", err)
	}
	// Drive processOneInput's own steering-carrier entry clear directly: a
	// context carrying "steer-1"'s identity (now a real journal record, so
	// steeringCarrierClaimAnswersAsk resolves it as answering, not failing
	// closed on an unknown id) through ProcessInputKind, the same context
	// shape ProcessPendingUserInput/acceptUserInputWithSkillSelection build
	// for a claimed carrier (session_client_mutation_queue.go's
	// withQueuedClientMutation), without those callers' own additional
	// clearing paths in between.
	carrierCtx := withQueuedClientMutation(ctx, queuedInput{ClientMutationID: "steer-1", SteeringCarrier: true})
	if _, err := sess.ProcessInputKind(carrierCtx, "", nil, EntryUserInput); err != nil {
		t.Fatalf("ProcessInputKind (carrier turn): %v", err)
	}
	if got := len(adapter.Requests()); got != 2 {
		t.Fatalf("provider saw %d requests, want 2 (test setup broken)", got)
	}
	pending := sess.PendingAskArguments()
	if len(pending) != 1 {
		t.Fatalf("PendingAskArguments after the new ask_user call = %d entries, want 1 (only the new call, no stale leftover)", len(pending))
	}
	questions, err := ParseAskUserCallArguments(pending[0])
	if err != nil || len(questions) != 2 {
		t.Fatalf("new call's questions = %+v, %v, want the two-question call (agenttest.AskUserArgsTwoQuestions)", questions, err)
	}
}

// TestPendingAskArguments_ClearedWithAskPending: answering the question
// clears PendingAskArguments the same moment it clears askPending, so a
// caller reading it after the reply never sees stale questions.
func TestPendingAskArguments_ClearedWithAskPending(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	comm := communicateCall("c1", "Using Postgres.")
	sess := newSession(t, withSteps(
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) },
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(comm) },
	))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "pick a db", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if len(sess.PendingAskArguments()) != 1 {
		t.Fatal("want the pending call recorded before the reply")
	}
	if _, err := sess.ProcessInput(ctx, "Postgres", nil); err != nil {
		t.Fatalf("ProcessInput (reply): %v", err)
	}
	if got := sess.PendingAskArguments(); len(got) != 0 {
		t.Fatalf("PendingAskArguments after the reply = %+v, want empty", got)
	}
}

// TestSetAskPendingLockedAlwaysClearsCallArgs pins setAskPendingLocked's own
// invariant directly, isolated from any masking a later admission clear in
// a full round might otherwise apply: every REPLACEMENT of the pending-ask
// set — a clear (nil), or a restore re-derivation's rebuilt []askQuestion —
// must also clear askPendingCallArgs. A rebuilt slice carries parsed
// questions, never the calls' original JSON, so a live-only cache that no
// longer matches what is pending is worse than an absent one. This is the
// exact property session_lifecycle.go's steering-carrier entry clear and
// session_state.go's restored-failure boundary used to violate by assigning
// s.askPending directly.
func TestSetAskPendingLockedAlwaysClearsCallArgs(t *testing.T) {
	t.Parallel()
	sess := newAskTestSession(t, SessionConfig{})
	res := executeAskUserCall(t, sess, agenttest.AskUserArgsValid())
	if res.IsError {
		t.Fatalf("ask_user call errored: %s", res.Output)
	}
	if got := len(sess.PendingAskArguments()); got != 1 {
		t.Fatalf("PendingAskArguments = %d, want 1 (test setup broken)", got)
	}

	sess.mu.Lock()
	sess.questions.Replace([]admission.AskQuestion{{Question: "rebuilt from history, no raw args"}})
	sess.syncIdleBlockedLocked()
	sess.mu.Unlock()

	if got := len(sess.PendingAskArguments()); got != 0 {
		t.Fatalf("PendingAskArguments after setAskPendingLocked = %d entries, want 0 (stale call args from the previous call)", got)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("askPendingCount after setAskPendingLocked = %d, want 1 (the rebuilt question)", got)
	}
}

// The completed-turn drain must not claim a command-only entry and then treat
// it as empty. The queue, command shell expansion and transcript are real;
// only the provider response is scripted.
func TestProcessInputCompletedTurnDrainsCommandOnlyQueuedInput(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	pluginDir := writePluginCommand(t, "pkg", "probe", "BODY_DRAIN_3660[$ARGUMENTS]|[$1] !`printf x >> invoked; printf OUTPUT_DRAIN_3660`")
	const mutationID = "command-only-drain-3660"
	const body = "BODY_DRAIN_3660[]|[] OUTPUT_DRAIN_3660"
	started := make(chan struct{})
	release := make(chan struct{})
	finishProvider := sync.OnceFunc(func() { close(release) })
	calls := 0
	adapter := &agenttest.ScriptedAdapter{Provider: "anthropic", Responder: func(llm.Request) llm.Response {
		calls++
		if calls == 1 {
			close(started)
			<-release
			return agenttest.ToolCallResponse(communicateCall("first-3660", "FIRST_OUTPUT_3660"))
		}
		return agenttest.ToolCallResponse(communicateCall("queued-3660", "QUEUED_OUTPUT_3660"))
	}}
	s := newSession(t, withAdapter(adapter), withDir(root), withProfile(newAnthropicProfile("claude-test")),
		withConfig(SessionConfig{StateDir: root, PluginDirs: []string{pluginDir}}))
	if _, ok := s.plugins.commands["pkg:probe"]; !ok {
		t.Fatal("fixture canonical command pkg:probe was not discovered")
	}
	_, stop := captureEvents(s)
	defer stop()
	finished := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		defer close(finished)
		_, err := s.ProcessInput(context.Background(), "FIRST_INPUT_3660", nil)
		result <- err
	}()
	t.Cleanup(func() {
		finishProvider()
		<-finished
	})
	select {
	case <-started:
	case <-finished:
		t.Fatalf("initial ProcessInput ended before the provider request: %v", <-result)
	}
	params := appwire.TurnQueueParams{ClientMutationID: mutationID, Input: []appwire.InputItem{{Type: "command", Name: "pkg:probe"}}}
	if _, err := s.AcceptClientMutationQueue(params); err != nil {
		t.Fatalf("queue during active provider request: %v", err)
	}
	readSnapshot := func() mutationstore.Snapshot {
		t.Helper()
		data, err := os.ReadFile(mutationstore.FilePath(root, s.ID()))
		if err != nil {
			t.Fatal(err)
		}
		snapshot, err := mutationstore.Decode(data, s.ID())
		if err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	accepted := readSnapshot()
	if len(accepted.InputQueue) != 1 || accepted.InputQueue[0].ClientMutationID != mutationID || !reflect.DeepEqual(accepted.InputQueue[0].Input, params.Input) {
		t.Fatalf("durable queue did not retain exactly the command-only input: %+v", accepted.InputQueue)
	}
	finishProvider()
	<-finished
	if err := <-result; err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	snapshot := readSnapshot()
	if pending, ok := snapshot.PendingExecutions[mutationID]; ok {
		t.Errorf("completed-turn drain left mutation pending: state=%q input=%+v activeTurnID=%q", pending.ExecutionState, pending.Input, snapshot.ActiveTurnID)
	}
	if len(snapshot.InputQueue) != 0 || snapshot.ActiveTurnID != "" || snapshot.Journal[mutationID].ExecutionState != "terminal" {
		t.Errorf("durable drain not settled: queue=%+v activeTurnID=%q journalState=%q", snapshot.InputQueue, snapshot.ActiveTurnID, snapshot.Journal[mutationID].ExecutionState)
	}
	if invoked, err := os.ReadFile(filepath.Join(root, "invoked")); err != nil || string(invoked) != "x" {
		t.Errorf("real command must execute exactly once: invoked=%q err=%v", invoked, err)
	}
	requests := adapter.Requests()
	if len(requests) != 2 {
		t.Errorf("completed-turn drain dispatched %d provider requests, want initial and command turns", len(requests))
	} else if data := strings.Join(userMessageTexts(requests[1]), "\n"); strings.Count(data, body) != 1 {
		t.Errorf("next real turn lost or duplicated opaque command expansion: %q", data)
	}
	transcript, err := transcriptview.ReadTranscriptFull(context.Background(), s.TranscriptPath(), "")
	if err != nil {
		t.Fatal(err)
	}
	var inputs []schema.Turn
	for _, entry := range transcript.Entries {
		if entry.Turn.Kind == schema.TurnUserInput {
			inputs = append(inputs, entry.Turn)
		}
	}
	if len(inputs) != 2 {
		t.Fatalf("real transcript has %d user turns, want initial then queued command", len(inputs))
	}
	turn := inputs[1]
	if turn.ClientMutationID != mutationID || turn.TurnID == "" || turn.StableTurnID != turn.TurnID || turn.TurnID != snapshot.Journal[mutationID].StableTurnID || turn.TurnID == inputs[0].TurnID {
		t.Errorf("queued command was not the next distinct durable turn: first=%q queued=%+v journal=%+v", inputs[0].TurnID, turn, snapshot.Journal[mutationID])
	}
	if turn.CommandInput == nil || turn.CommandInput.OriginalText != "" || !slices.Equal(turn.CommandInput.Names, []string{"pkg:probe"}) || turn.SkillState != nil {
		t.Errorf("disk transcript lost command-only intent: %+v", turn)
	}
	if strings.Count(turn.Message.Text(), body) != 1 {
		t.Errorf("disk transcript lost or duplicated opaque command expansion: %+v", turn.Message)
	}
}
