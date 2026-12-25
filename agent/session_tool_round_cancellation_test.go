package agent

import (
	"context"
	"errors"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/shorthash"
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
		Tool: llm.Tool{Definition: llm.ToolDefinition{
			Name: name, Description: "scripted round tool",
			Parameters: map[string]any{"type": "object", "additionalProperties": false},
		}, ReadOnly: readOnly},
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

func TestApplyNoToolCallsDecisionWithoutOutcomeChangesNothing(t *testing.T) {
	s := newToolRoundSession(t)
	before := len(sessionHistory(s))
	if retry, err := s.applyNoToolCallsDecision(noToolCallsDecision{}); retry || err != nil {
		t.Fatalf("empty decision = retry %v err %v", retry, err)
	}
	if after := len(sessionHistory(s)); after != before {
		t.Fatalf("an empty decision changed history length from %d to %d", before, after)
	}
}

func TestApplyNoToolCallsDecisionExhaustedBudgetReturnsTheTypedErrorAndRecordsTheFailure(t *testing.T) {
	for _, tc := range []struct {
		name     string
		terminal noToolTerminal
		want     error
	}{
		{"empty responses", noToolTerminalEmptyExhausted, errEmptyResponseExhausted},
		{"bare text", noToolTerminalBareTextExhausted, errBareTextWithoutResultTool},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newToolRoundSession(t)
			collect := drainEventsLossless(s)
			retry, err := s.applyNoToolCallsDecision(noToolCallsDecision{TerminalKind: tc.terminal})
			if retry || !errors.Is(err, tc.want) {
				t.Fatalf("exhausted decision = retry %v err %v, want %v", retry, err, tc.want)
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

func TestToolBatchPanicErrorReturnsErrorsAndRepanicsOtherValues(t *testing.T) {
	want := errors.New("scripted panic error")
	if got := toolBatchPanicError(want); !errors.Is(got, want) {
		t.Fatalf("error panic value returned %v, want %v", got, want)
	}
	defer func() {
		if recovered := recover(); recovered != "scripted non-error panic" {
			t.Fatalf("recovered panic = %#v", recovered)
		}
	}()
	_ = toolBatchPanicError("scripted non-error panic")
	t.Fatal("a non-error panic value was swallowed")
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
	if err := (&Session{}).notifyStrategyAfterAction(context.Background()); err != nil {
		t.Fatalf("session without a strategy = %v", err)
	}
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
	loopSignature := "tail_read:" + shorthash.Sum([]byte(`{}`))
	newLoopSession := func(t *testing.T) *Session {
		s := newToolRoundSession(t)
		enabled := true
		s.cfg.EnableLoopDetection = &enabled
		s.cfg.LoopDetectionWindow = 2
		return s
	}

	t.Run("loop warning is steered into history", func(t *testing.T) {
		s := newLoopSession(t)
		sigs, failed := []string{loopSignature}, []bool{false}
		if _, err := s.injectPostToolSteering(context.Background(), loopCall, nil, &sigs, &failed); err != nil {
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
		s := newLoopSession(t)
		before := len(sessionHistory(s))
		// Both accumulators move together: injectPostToolSteering reads them as
		// one window.
		sigs, failed := []string{loopSignature}, []bool{false}
		if _, err := s.injectPostToolSteering(canceledContext(), loopCall, nil, &sigs, &failed); !errors.Is(err, context.Canceled) {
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
			var sigs []string
			var failed []bool
			if _, err := s.injectPostToolSteering(ctx, nil, nil, &sigs, &failed); !errors.Is(err, context.Canceled) {
				t.Fatalf("injectPostToolSteering = %v, want cancellation", err)
			}
		})
	}

	t.Run("watch drain failure is returned", func(t *testing.T) {
		s := newToolRoundSession(t)
		watchErr := errors.New("scripted watch drain failure")
		ctx := context.WithValue(context.Background(), sessionToolRoundHooksKey{}, sessionToolRoundHooks{drainErr: watchErr})
		var sigs []string
		var failed []bool
		if _, err := s.injectPostToolSteering(ctx, nil, nil, &sigs, &failed); !errors.Is(err, watchErr) {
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
