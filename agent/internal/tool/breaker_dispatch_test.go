package tool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// The decided intervention texts, repeated verbatim here so a reworded
// constant in the implementation fails the test rather than silently
// changing what the model reads.
const wantFailureNudge = "You just ran the same tool twice with the same arguments and got the same failure. Consider an alternate approach"

// repetitionNudgeMarker is present in the repetition nudge at any count, for
// tests that only need to assert the nudge is absent.
const repetitionNudgeMarker = "and received the identical result"

func wantFailurePark(toolName string) string {
	return "evener did not execute this call: " + toolName + " with equivalent arguments has now failed 3 times with the same error; it will not be executed again until you change the arguments or the approach."
}

// breakerFake is a registered tool whose executor is supplied by the test and
// which counts how many times it actually ran, so a parked dispatch is proven
// by the counter standing still rather than by inspecting the ledger.
type breakerFake struct {
	calls int
	fn    func(calls int) (any, error)
}

func registerBreakerFake(t *testing.T, r *Registry, name string, fn func(calls int) (any, error)) *breakerFake {
	t.Helper()
	return registerBreakerFakeTool(t, r, name, false, fn)
}

// registerReadOnlyBreakerFake is registerBreakerFake for a tool registered as
// ReadOnly, the class of call whose repeat must re-check mutable external
// state instead of being parked on a stale failure (#4330).
func registerReadOnlyBreakerFake(t *testing.T, r *Registry, name string, fn func(calls int) (any, error)) *breakerFake {
	t.Helper()
	return registerBreakerFakeTool(t, r, name, true, fn)
}

func registerBreakerFakeTool(t *testing.T, r *Registry, name string, readOnly bool, fn func(calls int) (any, error)) *breakerFake {
	t.Helper()
	fake := &breakerFake{fn: fn}
	err := r.Register(RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        name,
			Description: "breaker test fake",
			Parameters:  map[string]any{"type": "object"},
		},
		ReadOnly: readOnly,
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			fake.calls++
			return fake.fn(fake.calls)
		},
	})
	if err != nil {
		t.Fatalf("Register(%s): %v", name, err)
	}
	return fake
}

func breakerCall(id, name, args string) llm.ToolCallData {
	return llm.ToolCallData{ID: id, Name: name, Arguments: json.RawMessage(args)}
}

func breakerEnv(t *testing.T) execenv.ExecutionEnvironment {
	t.Helper()
	return execenv.NewLocalExecutionEnvironment(t.TempDir())
}

func TestBreakerDispatch_IdenticalFailureNudgesThenParks(t *testing.T) {
	r := NewRegistry()
	fake := registerBreakerFake(t, r, "flaky", func(int) (any, error) {
		return nil, errors.New("boom: connection refused")
	})
	env := breakerEnv(t)
	ctx := context.Background()
	call := breakerCall("c1", "flaky", `{"target":"a"}`)

	first := r.ExecuteCall(ctx, env, call)
	if !first.IsError {
		t.Fatalf("first call should be an error result: %#v", first)
	}
	if strings.Contains(first.Output, wantFailureNudge) {
		t.Errorf("first call must not be nudged: %q", first.Output)
	}

	second := r.ExecuteCall(ctx, env, call)
	if !strings.HasSuffix(second.Output, wantFailureNudge) {
		t.Errorf("second call output must end with the failure nudge, got %q", second.Output)
	}
	if !strings.HasSuffix(second.FullOutput, wantFailureNudge) {
		t.Errorf("second call FullOutput must end with the failure nudge, got %q", second.FullOutput)
	}
	if fake.calls != 2 {
		t.Fatalf("executor invocations after two calls = %d, want 2", fake.calls)
	}

	third := r.ExecuteCall(ctx, env, call)
	if fake.calls != 2 {
		t.Errorf("third call executed the tool: invocations = %d, want 2", fake.calls)
	}
	if !third.IsError {
		t.Errorf("parked result must be an error result: %#v", third)
	}
	if third.PrevalOnly {
		t.Errorf("parked result must not claim pre-validation refused it: %#v", third)
	}
	if !strings.HasPrefix(third.Output, wantFailurePark("flaky")) {
		t.Errorf("parked output missing the decided failure park sentence, got %q", third.Output)
	}
	if !strings.Contains(third.Output, "The failures so far:\n1. boom: connection refused\n2. boom: connection refused") {
		t.Errorf("parked output missing both failure snippets, got %q", third.Output)
	}

	fourth := r.ExecuteCall(ctx, env, call)
	if fake.calls != 2 {
		t.Errorf("fourth identical call executed the tool: invocations = %d, want 2", fake.calls)
	}
	if !strings.HasPrefix(fourth.Output, wantFailurePark("flaky")) {
		t.Errorf("fourth call should stay parked, got %q", fourth.Output)
	}

	fifth := r.ExecuteCall(ctx, env, breakerCall("c5", "flaky", `{"target":"b"}`))
	if fake.calls != 3 {
		t.Errorf("different arguments must dispatch: invocations = %d, want 3", fake.calls)
	}
	if strings.Contains(fifth.Output, "evener did not execute this call:") {
		t.Errorf("different arguments must not be parked, got %q", fifth.Output)
	}
}

// TestBreakerDispatch_ReadOnlyFailureRechecksInsteadOfParking reproduces
// #4330: a memory_read failed twice because the page did not exist, then the
// page appeared. The third identical call must re-check storage rather than be
// refused on the stale failures, because a read-only call's world can change
// between attempts.
func TestBreakerDispatch_ReadOnlyFailureRechecksInsteadOfParking(t *testing.T) {
	r := NewRegistry()
	fake := registerReadOnlyBreakerFake(t, r, "memory_read", func(calls int) (any, error) {
		if calls < 3 {
			return nil, errors.New("open /memory/MEMORY.md: no such file or directory")
		}
		return "page body", nil
	})
	env := breakerEnv(t)
	ctx := context.Background()
	call := breakerCall("r1", "memory_read", `{"path":"MEMORY.md"}`)

	first := r.ExecuteCall(ctx, env, call)
	if !first.IsError {
		t.Fatalf("first call should be the stale failure: %#v", first)
	}
	if first.Err == nil {
		t.Fatalf("first call must surface the executor's failure, got %#v", first)
	}
	second := r.ExecuteCall(ctx, env, call)
	if fake.calls != 2 || second.Err == nil {
		t.Fatalf("second call must still execute the failing tool: invocations = %d, result = %#v", fake.calls, second)
	}

	third := r.ExecuteCall(ctx, env, call)
	if fake.calls != 3 {
		t.Fatalf("third read-only call was refused by the breaker: invocations = %d, want 3", fake.calls)
	}
	if third.IsError || third.Err != nil {
		t.Errorf("third call must return the now-present page: %#v", third)
	}
	if !strings.HasPrefix(third.Output, "page body") {
		t.Errorf("third call lost its result body: %q", third.Output)
	}
}

// A read-only call that keeps failing is still never parked: every repeat
// re-checks the state it reads, and the fixed failure nudge applies pressure
// instead of a refusal that would read as fresh evidence the state is absent.
func TestBreakerDispatch_PersistentReadOnlyFailureIsNeverParked(t *testing.T) {
	r := NewRegistry()
	fake := registerReadOnlyBreakerFake(t, r, "memory_read", func(int) (any, error) {
		return nil, errors.New("open /memory/MEMORY.md: no such file or directory")
	})
	env := breakerEnv(t)
	ctx := context.Background()
	call := breakerCall("r1", "memory_read", `{"path":"MEMORY.md"}`)

	for i := range 5 {
		res := r.ExecuteCall(ctx, env, call)
		if fake.calls != i+1 {
			t.Fatalf("call %d was refused: invocations = %d", i+1, fake.calls)
		}
		if res.Err == nil {
			t.Errorf("call %d must surface the executor's failure, got %#v", i+1, res)
		}
	}
}

func TestBreakerDispatch_IdenticalSuccessBodyNudgesEveryRepeat(t *testing.T) {
	// The set_viewport shape: a failing call the tool reports as a success,
	// with a byte-identical body every time. Repetition nudges but never
	// parks, so every call still reaches the tool.
	const body = "Error: set_viewport requires payload with width and height"
	r := NewRegistry()
	fake := registerBreakerFake(t, r, "viewport", func(int) (any, error) { return body, nil })
	env := breakerEnv(t)
	ctx := context.Background()
	call := breakerCall("v1", "viewport", `{"width":800}`)

	first := r.ExecuteCall(ctx, env, call)
	if first.IsError {
		t.Fatalf("fake reports success: %#v", first)
	}
	if first.Output != body {
		t.Errorf("first call output = %q, want %q", first.Output, body)
	}

	// The nudge repeats from the second identical result onward: with parking
	// off the table, nothing else applies pressure to break the loop. It also
	// states the real consecutive count each time, not a fixed "twice", so a
	// long loop reads as escalating.
	for i := range 8 {
		count := i + 2
		res := r.ExecuteCall(ctx, env, call)
		if fake.calls != count {
			t.Fatalf("call %d must dispatch: invocations = %d, want %d", count, fake.calls, count)
		}
		if res.IsError {
			t.Errorf("call %d must not be an error result: %#v", count, res)
		}
		outputNudge, outputOK := strings.CutPrefix(res.Output, body+"\n\n")
		if !outputOK || !IsBreakerNudge(outputNudge) || !strings.Contains(outputNudge, fmt.Sprintf("identical result %d times", count)) {
			t.Errorf("call %d output must end with the repetition nudge for count %d, got %q", count, count, res.Output)
		}
		fullNudge, fullOK := strings.CutPrefix(res.FullOutput, body+"\n\n")
		if !fullOK || !IsBreakerNudge(fullNudge) || !strings.Contains(fullNudge, fmt.Sprintf("identical result %d times", count)) {
			t.Errorf("call %d FullOutput must end with the repetition nudge for count %d, got %q", count, count, res.FullOutput)
		}
	}
}

// An identical-body success loop is the shape of a session repeating
// communicate, or of read_file on a path whose contents change underneath.
// Parking it would strand the session or refuse the read that would finally
// differ, so the breaker only ever nudges here.
func TestBreakerDispatch_IdenticalSuccessLoopIsNeverParked(t *testing.T) {
	r := NewRegistry()
	fake := registerBreakerFake(t, r, "communicate", func(int) (any, error) {
		return `{"accepted":true,"next":"send_and_end_turn"}`, nil
	})
	env := breakerEnv(t)
	ctx := context.Background()
	call := breakerCall("m1", "communicate", `{"content":"done","next":"send_and_end_turn"}`)

	for i := range 6 {
		res := r.ExecuteCall(ctx, env, call)
		if fake.calls != i+1 {
			t.Fatalf("call %d was refused: invocations = %d", i+1, fake.calls)
		}
		if strings.Contains(res.Output, "evener did not execute this call:") {
			t.Fatalf("call %d parked: %q", i+1, res.Output)
		}
		if !strings.HasPrefix(res.Output, `{"accepted":true,"next":"send_and_end_turn"}`) {
			t.Fatalf("call %d lost its result body: %q", i+1, res.Output)
		}
	}
}

func TestBreakerDispatch_ParkedResultDoesNotUnparkTheNextCall(t *testing.T) {
	r := NewRegistry()
	fake := registerBreakerFake(t, r, "stuck", func(int) (any, error) {
		return nil, errors.New("same failure every time")
	})
	env := breakerEnv(t)
	ctx := context.Background()
	call := breakerCall("s1", "stuck", `{}`)

	for range 2 {
		r.ExecuteCall(ctx, env, call)
	}
	if fake.calls != 2 {
		t.Fatalf("setup invocations = %d, want 2", fake.calls)
	}
	// The park's own output must never be recorded: recording it would
	// replace the stored body hash and release the very next identical call.
	for i := range 3 {
		res := r.ExecuteCall(ctx, env, call)
		if fake.calls != 2 {
			t.Fatalf("call %d after the park executed the tool: invocations = %d, want 2", i+3, fake.calls)
		}
		if !strings.HasPrefix(res.Output, wantFailurePark("stuck")) {
			t.Fatalf("call %d after the park was released: %q", i+3, res.Output)
		}
	}
}

func TestBreakerDispatch_RepeatedCallsWithoutJudgement(t *testing.T) {
	tests := []struct {
		name      string
		toolName  string
		callID    string
		args      string
		calls     int
		wantCalls int
		fn        func(calls int) (any, error)
	}{
		{
			name:      "changing_body_is_never_nudged_or_parked",
			toolName:  "ticker",
			callID:    "t1",
			args:      `{"job":"j1"}`,
			calls:     10,
			wantCalls: 10,
			fn: func(calls int) (any, error) {
				return fmt.Sprintf("running for %d ms", calls), nil
			},
		},
		{
			name:      "different_failures_then_success_do_not_park",
			toolName:  "recovering",
			callID:    "r1",
			args:      `{}`,
			calls:     3,
			wantCalls: 3,
			fn: func(calls int) (any, error) {
				switch calls {
				case 1:
					return nil, errors.New("alpha: no such host")
				case 2:
					return nil, errors.New("beta: permission denied")
				default:
					return "finally worked", nil
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRegistry()
			fake := registerBreakerFake(t, r, tc.toolName, tc.fn)
			env := breakerEnv(t)
			ctx := context.Background()
			call := breakerCall(tc.callID, tc.toolName, tc.args)

			for i := range tc.calls {
				res := r.ExecuteCall(ctx, env, call)
				if fake.calls != i+1 {
					t.Fatalf("call %d was not dispatched: invocations = %d", i+1, fake.calls)
				}
				if strings.Contains(res.Output, "evener did not execute this call:") {
					t.Fatalf("call %d parked: %q", i+1, res.Output)
				}
				if strings.Contains(res.Output, wantFailureNudge) || strings.Contains(res.Output, repetitionNudgeMarker) {
					t.Fatalf("call %d nudged: %q", i+1, res.Output)
				}
			}
			if fake.calls != tc.wantCalls {
				t.Fatalf("invocations = %d, want %d", fake.calls, tc.wantCalls)
			}
		})
	}
}

func TestBreakerDispatch_ChangingBodyIsNeverNudgedOrParked(t *testing.T) {
	r := NewRegistry()
	fake := registerBreakerFake(t, r, "ticker", func(calls int) (any, error) {
		return fmt.Sprintf("running for %d ms", calls), nil
	})
	env := breakerEnv(t)
	ctx := context.Background()
	call := breakerCall("t1", "ticker", `{"job":"j1"}`)

	for i := range 10 {
		res := r.ExecuteCall(ctx, env, call)
		if fake.calls != i+1 {
			t.Fatalf("call %d was not dispatched: invocations = %d", i+1, fake.calls)
		}
		if strings.Contains(res.Output, "evener did not execute this call:") ||
			strings.Contains(res.Output, repetitionNudgeMarker) ||
			strings.Contains(res.Output, wantFailureNudge) {
			t.Fatalf("call %d with a changing body was judged: %q", i+1, res.Output)
		}
	}
}

func TestBreakerDispatch_DifferentFailuresThenSuccessDoesNotPark(t *testing.T) {
	// The two failures carry different error classes, so neither streak
	// reaches the park threshold and the third call still reaches the tool.
	r := NewRegistry()
	fake := registerBreakerFake(t, r, "recovering", func(calls int) (any, error) {
		switch calls {
		case 1:
			return nil, errors.New("alpha: no such host")
		case 2:
			return nil, errors.New("beta: permission denied")
		default:
			return "finally worked", nil
		}
	})
	env := breakerEnv(t)
	ctx := context.Background()
	call := breakerCall("r1", "recovering", `{}`)

	for i := range 3 {
		res := r.ExecuteCall(ctx, env, call)
		if fake.calls != i+1 {
			t.Fatalf("call %d was not dispatched: invocations = %d", i+1, fake.calls)
		}
		if strings.Contains(res.Output, "evener did not execute this call:") {
			t.Fatalf("call %d parked: %q", i+1, res.Output)
		}
		if strings.Contains(res.Output, wantFailureNudge) || strings.Contains(res.Output, repetitionNudgeMarker) {
			t.Fatalf("call %d nudged: %q", i+1, res.Output)
		}
	}
	if fake.calls != 3 {
		t.Fatalf("invocations = %d, want 3", fake.calls)
	}
}

func TestBreakerDispatch_CloneStartsWithAFreshLedger(t *testing.T) {
	r := NewRegistry()
	fake := registerBreakerFake(t, r, "flaky", func(int) (any, error) {
		return nil, errors.New("boom: connection refused")
	})
	env := breakerEnv(t)
	ctx := context.Background()
	call := breakerCall("c1", "flaky", `{}`)

	for range 3 {
		r.ExecuteCall(ctx, env, call)
	}
	if fake.calls != 2 {
		t.Fatalf("prototype invocations = %d, want 2 (third parked)", fake.calls)
	}

	clone := r.Clone()
	res := clone.ExecuteCall(ctx, env, call)
	if fake.calls != 3 {
		t.Errorf("a clone is a new dispatch scope and must execute: invocations = %d, want 3", fake.calls)
	}
	if strings.Contains(res.Output, "evener did not execute this call:") {
		t.Errorf("clone inherited a tripped signature: %q", res.Output)
	}
	if clone.breaker == r.breaker {
		t.Errorf("clone shares the prototype's ledger")
	}
}

func TestBreakerDispatch_BypassExecutesAParkedCall(t *testing.T) {
	r := NewRegistry()
	fake := registerBreakerFake(t, r, "flaky", func(int) (any, error) {
		return nil, errors.New("boom: connection refused")
	})
	env := breakerEnv(t)
	ctx := context.Background()
	call := breakerCall("c1", "flaky", `{}`)

	for range 3 {
		r.ExecuteCall(ctx, env, call)
	}
	if fake.calls != 2 {
		t.Fatalf("setup invocations = %d, want 2 (third parked)", fake.calls)
	}

	res := r.ExecuteCall(WithBreakerBypass(ctx), env, call)
	if fake.calls != 3 {
		t.Errorf("a bypassed call must execute: invocations = %d, want 3", fake.calls)
	}
	if strings.Contains(res.Output, "evener did not execute this call:") {
		t.Errorf("bypassed call was parked: %q", res.Output)
	}
}

// A human authorizing a dispatch retires the refusals that preceded it: the
// bypass must clear the signature's failure streak, not merely skip judgement.
// Otherwise the next ordinary identical call parks on failures a human already
// answered, and no further approval is possible.
func TestBreakerDispatch_BypassClearsTheFailureStreak(t *testing.T) {
	r := NewRegistry()
	fake := registerBreakerFake(t, r, "flaky", func(int) (any, error) {
		return nil, errors.New("boom: connection refused")
	})
	env := breakerEnv(t)
	ctx := context.Background()
	call := breakerCall("c1", "flaky", `{}`)

	for range 2 {
		r.ExecuteCall(ctx, env, call)
	}
	if fake.calls != 2 {
		t.Fatalf("setup invocations = %d, want 2", fake.calls)
	}

	r.ExecuteCall(WithBreakerBypass(ctx), env, call)
	if fake.calls != 3 {
		t.Fatalf("a bypassed call must execute: invocations = %d, want 3", fake.calls)
	}

	// The streak starts over from the authorized dispatch: the next two
	// ordinary calls fail afresh (the second nudged), and only the one after
	// that parks.
	first := r.ExecuteCall(ctx, env, call)
	if fake.calls != 4 {
		t.Fatalf("the call after an authorized dispatch was parked: invocations = %d, want 4", fake.calls)
	}
	if strings.Contains(first.Output, wantFailureNudge) {
		t.Errorf("a fresh streak must not nudge on its first failure: %q", first.Output)
	}

	second := r.ExecuteCall(ctx, env, call)
	if fake.calls != 5 {
		t.Fatalf("the second call after an authorized dispatch was parked: invocations = %d, want 5", fake.calls)
	}
	if !strings.HasSuffix(second.Output, wantFailureNudge) {
		t.Errorf("the second failure of a fresh streak must nudge, got %q", second.Output)
	}

	third := r.ExecuteCall(ctx, env, call)
	if fake.calls != 5 {
		t.Errorf("the rebuilt streak must park again: invocations = %d, want 5", fake.calls)
	}
	if !strings.HasPrefix(third.Output, wantFailurePark("flaky")) {
		t.Errorf("parked output missing the failure park sentence, got %q", third.Output)
	}
}

// A TruncTail tool whose error bodies both overflow the limit renders each one
// behind the same truncation banner. Classing on the truncated body would read
// that banner as the whole error, collapse two genuinely different failures
// into one class, and park a call that never failed the same way twice.
func TestBreakerDispatch_DifferentLargeErrorsUnderTruncationDoNotPark(t *testing.T) {
	r := NewRegistry()
	calls := 0
	err := r.Register(RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        "verbose",
			Description: "breaker test fake",
			Parameters:  map[string]any{"type": "object"},
		},
		Limit: schema.ToolOutputLimit{MaxChars: 80, Strategy: schema.TruncTail},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			calls++
			// Distinct failures, each far larger than the limit. Only the
			// shared truncation banner survives truncation.
			return nil, fmt.Errorf("failure kind %s: %s", []string{"alpha", "beta", "gamma"}[calls-1], strings.Repeat("z", 400))
		},
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	env := breakerEnv(t)
	ctx := context.Background()
	call := breakerCall("c1", "verbose", `{"target":"a"}`)

	for i := 1; i <= 3; i++ {
		res := r.ExecuteCall(ctx, env, call)
		if strings.HasPrefix(res.Output, "evener did not execute this call:") {
			t.Fatalf("call %d was parked on a truncation-banner class: %q", i, res.Output)
		}
	}
}

func TestBreakerDispatch_QuietYieldsNeverDrawRepetitionNudge(t *testing.T) {
	r := NewRegistry()
	fail := false
	accepted := true
	if err := r.Register(RegisteredTool{
		Definition: DefCommunicate(),
		OmitIntent: true,
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			if fail {
				return nil, errors.New("nothing can wake this turn")
			}
			return StateResult{
				Output: `{"accepted":true,"next":"log_quietly_and_end_turn","inbox":[],"quiet":true}`,
				State:  schema.CommunicateToolState{Accepted: &accepted, EndTurn: &accepted, Quiet: &accepted, QuietNote: "waiting on job"},
			}, nil
		},
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	env := breakerEnv(t)
	ctx := context.Background()
	call := breakerCall("q1", "communicate", `{"content":"waiting on job","next":"log_quietly_and_end_turn"}`)

	for i := 1; i <= 4; i++ {
		res := r.ExecuteCall(ctx, env, call)
		if res.IsError {
			t.Fatalf("quiet yield %d failed: %q", i, res.Output)
		}
		if strings.Contains(res.Output, repetitionNudgeMarker) {
			t.Fatalf("quiet yield %d received repetition nudge: %q", i, res.Output)
		}
	}

	fail = true
	r.ExecuteCall(ctx, env, call)
	secondFail := r.ExecuteCall(ctx, env, call)
	if !strings.HasSuffix(secondFail.Output, wantFailureNudge) {
		t.Fatalf("second dead-wait failure missing failure nudge: %q", secondFail.Output)
	}
	thirdFail := r.ExecuteCall(ctx, env, call)
	if !thirdFail.Rejected || !strings.HasPrefix(thirdFail.Output, wantFailurePark("communicate")) {
		t.Fatalf("third dead-wait failure was not parked: %+v", thirdFail)
	}
}

func TestBreakerDispatch_RepetitionNudgeUsesConfiguredResultToolNameAndSurvivesClone(t *testing.T) {
	const body = "identical body"
	r := NewRegistry()
	r.SetResultToolName("report_done")
	registerBreakerFake(t, r, "probe", func(int) (any, error) { return body, nil })
	env := breakerEnv(t)
	ctx := context.Background()
	call := breakerCall("p1", "probe", `{}`)

	r.ExecuteCall(ctx, env, call)
	second := r.ExecuteCall(ctx, env, call)
	if !strings.Contains(second.Output, "report_done") {
		t.Fatalf("configured registry nudge = %q, want report_done", second.Output)
	}

	clone := r.Clone()
	clone.ExecuteCall(ctx, env, call)
	cloneSecond := clone.ExecuteCall(ctx, env, call)
	if !strings.Contains(cloneSecond.Output, "report_done") {
		t.Fatalf("cloned registry nudge = %q, want preserved report_done", cloneSecond.Output)
	}
}
