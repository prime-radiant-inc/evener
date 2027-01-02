package goal

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

type fakeHost struct {
	mu sync.Mutex

	now                time.Time
	wakePending        bool
	runnableUserInput  bool
	terminalCompletion bool
	evalReadyErr       error
	evalResponse       string
	evalErr            error
	evalBlock          func(context.Context)
	beforeIntervene    func()
	onEmit             func(events.EventData)
	emitted            []events.EventData
	steerings          []string
	evalCalls          int
}

func newFakeHost() *fakeHost {
	return &fakeHost{
		now: time.Unix(1_700_000_000, 0).UTC(),
	}
}

func (h *fakeHost) deps() Deps {
	return Deps{
		Now:                       func() time.Time { return h.now },
		BeforeInterventionPublish: h.beforeIntervene,
	}
}

func (h *fakeHost) Emit(data events.EventData) {
	if h.onEmit != nil {
		h.onEmit(data)
	}
	h.emitted = append(h.emitted, data)
}
func (h *fakeHost) AppendSteering(text string)     { h.steerings = append(h.steerings, text) }
func (h *fakeHost) HasWakePendingDependents() bool { return h.wakePending }
func (h *fakeHost) HasRunnableUserInput() bool     { return h.runnableUserInput }
func (h *fakeHost) HasInlineDrainableTerminalCompletion() bool {
	return h.terminalCompletion
}
func (h *fakeHost) PrepareProgressEval() (ProgressEvalInput, error) {
	if h.evalReadyErr != nil {
		return ProgressEvalInput{}, h.evalReadyErr
	}
	return ProgressEvalInput{}, nil
}
func (h *fakeHost) CompleteProgressEval(ctx context.Context, _ llm.Request) (string, error) {
	h.evalCalls++
	if h.evalBlock != nil {
		h.evalBlock(ctx)
	}
	return h.evalResponse, h.evalErr
}

func TestRuntimeSetAndClearLocked(t *testing.T) {
	t.Parallel()
	t.Run("rejects empty objectives", func(t *testing.T) {
		t.Parallel()
		for _, obj := range []string{"", "   ", "\t\n"} {
			if _, err := ValidateObjective(obj); err == nil {
				t.Fatalf("ValidateObjective(%q) = nil, want error", obj)
			}
		}
		if got, err := ValidateObjective("  ship it  "); err != nil || got != "ship it" {
			t.Fatalf("ValidateObjective trimmed = (%q, %v)", got, err)
		}
	})

	t.Run("set clears prior hold and emits, clear emits nil goal", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		rt.SetDependentsHeldLocked(true)
		rt.SetParkedOnDependentsLocked(true)

		rt.Lock()
		inTurn, hold := rt.SetLocked("ship it", host.now)
		rt.EmitCurrentState(host)
		rt.Unlock()
		if inTurn {
			t.Fatal("expected inTurn=false")
		}
		if rt.DependentsHeldLocked() {
			t.Fatal("SetLocked must clear dependentsHeld")
		}
		if hold.Epoch == 0 || hold.Active {
			t.Fatalf("hold = %+v, want unpark update", hold)
		}
		status, iters, ok := rt.Status()
		if !ok || status != string(StatusActive) || iters != 0 {
			t.Fatalf("Status() = (%q, %d, %v)", status, iters, ok)
		}

		rt.Lock()
		clearHold := rt.ClearLocked()
		rt.EmitCurrentState(host)
		rt.Unlock()
		if clearHold.Epoch != 0 {
			t.Fatalf("clearHold = %+v, want unchanged epoch", clearHold)
		}
		if rt.HasConfigured() {
			t.Fatal("ClearLocked must clear the store")
		}
		last, ok := host.emitted[len(host.emitted)-1].(events.GoalUpdatedData)
		if !ok || last.Goal != nil {
			t.Fatalf("ClearLocked event = %#v, want GoalUpdatedData{Goal: nil}", host.emitted[len(host.emitted)-1])
		}
	})
}

func TestRuntimeConcurrentMutationsEmitInOrder(t *testing.T) {
	t.Parallel()
	var rt Runtime
	host := newFakeHost()
	type obs struct {
		obj      string
		hostFree bool
		rtHeld   bool
	}
	seen := make(chan obs, 2)
	releaseFirst := make(chan struct{})
	var first sync.Once
	host.onEmit = func(ev events.EventData) {
		data, ok := ev.(events.GoalUpdatedData)
		if !ok || data.Goal == nil {
			return
		}
		hostFree := host.mu.TryLock()
		if hostFree {
			host.mu.Unlock()
		}
		rtHeld := !rt.TryLock()
		if !rtHeld {
			rt.Unlock()
		}
		block := false
		first.Do(func() { block = true })
		seen <- obs{obj: data.Goal.Objective, hostFree: hostFree, rtHeld: rtHeld}
		if block {
			<-releaseFirst
		}
	}

	setGoal := func(obj string) {
		rt.Lock()
		host.mu.Lock()
		rt.SetLocked(obj, host.now)
		host.mu.Unlock()
		rt.EmitCurrentState(host)
		rt.Unlock()
	}

	firstDone := make(chan struct{})
	go func() {
		setGoal("first")
		close(firstDone)
	}()
	firstObs := <-seen
	firstSnap, _ := rt.Store().Snapshot()

	secondDone := make(chan struct{})
	go func() {
		setGoal("second")
		close(secondDone)
	}()
	close(releaseFirst)
	<-firstDone
	<-secondDone
	secondObs := <-seen
	secondSnap, _ := rt.Store().Snapshot()

	if got, want := []string{firstObs.obj, secondObs.obj}, []string{firstSnap.Objective, secondSnap.Objective}; !slices.Equal(got, want) {
		t.Fatalf("emit order = %v, want %v", got, want)
	}
	for i, o := range []obs{firstObs, secondObs} {
		if !o.hostFree || !o.rtHeld {
			t.Fatalf("emit %d lock state = %+v, want hostFree=true rtHeld=true", i, o)
		}
	}
}

func TestRuntimeSettleOnIdleLocked(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		setup          func(*Runtime, *fakeHost, *IdleSettleInput)
		wantKicked     bool
		wantStayParked bool
	}{
		{
			name: "kicks window goal and clears inTurn",
			setup: func(rt *Runtime, h *fakeHost, _ *IdleSettleInput) {
				rt.SetInTurnLocked(true)
				rt.Store().Set("window goal", h.now)
			},
			wantKicked: true,
		},
		{
			name: "terminal goal does not kick",
			setup: func(rt *Runtime, h *fakeHost, _ *IdleSettleInput) {
				rt.Store().Set("done goal", h.now)
				rt.Store().SetTerminal(StatusComplete, "done", h.now)
			},
		},
		{
			name: "waiting on human suppresses kick",
			setup: func(rt *Runtime, h *fakeHost, in *IdleSettleInput) {
				in.WaitingOnHuman = true
				rt.Store().Set("paused goal", h.now)
			},
		},
		{
			name: "steering parked suppresses kick",
			setup: func(rt *Runtime, h *fakeHost, in *IdleSettleInput) {
				in.SteeringParked = true
				rt.Store().Set("parked steer", h.now)
			},
		},
		{
			name: "held with wake pending stays parked",
			setup: func(rt *Runtime, h *fakeHost, in *IdleSettleInput) {
				in.WakePending = true
				rt.SetDependentsHeldLocked(true)
				rt.Store().Set("held goal", h.now)
			},
			wantStayParked: true,
		},
		{
			name: "held with drained dependents kicks",
			setup: func(rt *Runtime, h *fakeHost, _ *IdleSettleInput) {
				rt.SetDependentsHeldLocked(true)
				rt.Store().Set("drained goal", h.now)
			},
			wantKicked: true,
		},
		{
			name: "not held kicks despite dependents",
			setup: func(rt *Runtime, h *fakeHost, in *IdleSettleInput) {
				in.WakePending = true
				rt.Store().Set("batch goal", h.now)
			},
			wantKicked: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var rt Runtime
			host := newFakeHost()
			in := IdleSettleInput{KickAvailable: true}
			tc.setup(&rt, host, &in)

			eff := rt.SettleOnIdleLocked(in)
			if (eff.Prompt != "") != tc.wantKicked {
				t.Fatalf("SettleOnIdleLocked() = %+v, want kicked=%v", eff, tc.wantKicked)
			}
			if rt.InTurnLocked() {
				t.Fatal("SettleOnIdleLocked must clear inTurn")
			}
			if rt.DependentsHeldLocked() {
				t.Fatal("SettleOnIdleLocked must consume dependentsHeld")
			}
			if eff.Hold.Active != tc.wantStayParked {
				t.Fatalf("stayParked = %v, want %v (hold=%+v)", eff.Hold.Active, tc.wantStayParked, eff.Hold)
			}
		})
	}
}

func TestRuntimeArmContinuationAndHold(t *testing.T) {
	t.Parallel()
	arm := func(rt *Runtime, host *fakeHost, in ArmContinuationInput) ArmContinuationEffect {
		in.Now = host.now
		rt.Lock()
		defer rt.Unlock()
		return rt.ArmContinuationLocked(host, in)
	}

	t.Run("no goal returns false", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		if eff := arm(&rt, newFakeHost(), ArmContinuationInput{WasContinuation: true}); eff.Continue {
			t.Fatal("ArmContinuationLocked with no goal should return Continue=false")
		}
	})

	t.Run("terminal goal reports ended once", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		rt.Store().Set("done", host.now)
		rt.Store().SetTerminal(StatusComplete, "ok", host.now)
		eff1 := arm(&rt, host, ArmContinuationInput{WasContinuation: true})
		if eff1.Continue || eff1.Ended == nil || eff1.Ended.Status != StatusComplete {
			t.Fatalf("first terminal arm = %+v, want Ended complete", eff1)
		}
		eff2 := arm(&rt, host, ArmContinuationInput{WasContinuation: true})
		if eff2.Continue || eff2.Ended != nil {
			t.Fatalf("second terminal arm = %+v, want no duplicate Ended", eff2)
		}
	})

	t.Run("stood down respects hold flag", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		rt.Store().Set("resume me", host.now)
		if eff := arm(&rt, host, ArmContinuationInput{WasContinuation: true, StoodDown: true}); !eff.Continue || eff.Prompt != Render("resume me") {
			t.Fatalf("unheld stoodDown = %+v, want rendered prompt", eff)
		}
		if eff := arm(&rt, host, ArmContinuationInput{WasContinuation: true, StoodDown: true, DependentsHeld: true}); eff.Continue {
			t.Fatal("held stoodDown must stay paused")
		}
	})

	t.Run("non-continuation resumes without folding", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		rt.Store().Set("keep going", host.now)
		eff := arm(&rt, host, ArmContinuationInput{WasContinuation: false})
		if !eff.Continue || eff.Prompt != Render("keep going") {
			t.Fatalf("ArmContinuationLocked = %+v", eff)
		}
		if snap, _ := rt.Store().Snapshot(); snap.Iterations != 0 || snap.NoProgressStreak != 0 {
			t.Fatalf("non-continuation must not fold: %+v", snap)
		}
	})

	t.Run("replaced identity skips folding into new goal", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		rt.Store().Set("old", host.now)
		oldEval, _ := rt.Store().EvaluationSnapshot()
		rt.Store().Set("new", host.now)
		eff := arm(&rt, host, ArmContinuationInput{WasContinuation: true, AdmittedID: oldEval.Identity()})
		if !eff.Continue || eff.Prompt != Render("new") {
			t.Fatalf("ArmContinuationLocked = %+v, want new objective", eff)
		}
		if snap, _ := rt.Store().Snapshot(); snap.Iterations != 0 || snap.NoProgressStreak != 0 {
			t.Fatalf("stale continuation folded into new goal: %+v", snap)
		}
	})

	t.Run("hold before fold vs hold after fold", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		rt.Store().Set("wait", host.now)
		eff1 := arm(&rt, host, ArmContinuationInput{WasContinuation: true, Hold: HoldBeforeFold})
		if eff1.Continue || !eff1.MarkHeld {
			t.Fatalf("HoldBeforeFold = %+v, want MarkHeld=true Continue=false", eff1)
		}
		if snap, _ := rt.Store().Snapshot(); snap.Iterations != 0 {
			t.Fatalf("HoldBeforeFold folded unexpectedly: %+v", snap)
		}
		eff2 := arm(&rt, host, ArmContinuationInput{Progressed: true, WasContinuation: true, Hold: HoldAfterFold})
		if eff2.Continue || !eff2.MarkHeld || !eff2.AutoSave {
			t.Fatalf("HoldAfterFold = %+v, want MarkHeld=true AutoSave=true Continue=false", eff2)
		}
		if snap, _ := rt.Store().Snapshot(); snap.Iterations != 1 {
			t.Fatalf("HoldAfterFold did not fold progress: %+v", snap)
		}
	})

	t.Run("ClearDependentsHoldLocked resets both flags", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		rt.SetDependentsHeldLocked(true)
		rt.SetParkedOnDependentsLocked(true)
		hold := rt.ClearDependentsHoldLocked()
		if rt.DependentsHeldLocked() || rt.DependentsHoldActiveLocked() || hold.Epoch == 0 || hold.Active {
			t.Fatalf("ClearDependentsHoldLocked = %+v active=%v", hold, rt.DependentsHoldActiveLocked())
		}
	})
}

func TestRuntimeTerminateOnError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		setup     func(*Runtime, *fakeHost, *TerminateInput)
		wantBlock bool
	}{
		{"inactive no-op", func(*Runtime, *fakeHost, *TerminateInput) {}, false},
		{"user interrupt leaves active", func(rt *Runtime, h *fakeHost, in *TerminateInput) {
			in.UserInterrupt = true
			rt.Store().Set("keep", h.now)
		}, false},
		{"root shutdown leaves active", func(rt *Runtime, h *fakeHost, in *TerminateInput) {
			in.RootShutdown = true
			rt.Store().Set("keep", h.now)
		}, false},
		{"awaiting answer leaves active", func(rt *Runtime, h *fakeHost, in *TerminateInput) {
			in.AwaitingAnswer = true
			rt.Store().Set("keep", h.now)
		}, false},
		{"error blocks and reports once", func(rt *Runtime, h *fakeHost, _ *TerminateInput) {
			rt.Store().Set("fail me", h.now)
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var rt Runtime
			host := newFakeHost()
			in := TerminateInput{Err: errors.New("boom"), Now: host.now}
			tc.setup(&rt, host, &in)
			eff := rt.TerminateOnError(host, in)
			snap, ok := rt.Store().Snapshot()
			if tc.wantBlock {
				if !ok || snap.Status != StatusBlocked || snap.StopReason != "boom" {
					t.Fatalf("snapshot = %+v ok=%v, want blocked(boom)", snap, ok)
				}
				if eff.SteeringText == "" || eff.Ended == nil || !eff.AutoSave {
					t.Fatalf("TerminateOnError effect = %+v, want steering+ended+autosave", eff)
				}
				return
			}
			if ok && snap.Status == StatusBlocked {
				t.Fatalf("unexpected block: %+v", snap)
			}
			if eff.Ended != nil || eff.AutoSave || eff.SteeringText != "" {
				t.Fatalf("unexpected effect: %+v", eff)
			}
		})
	}
}

func TestRuntimeEvaluateDueProgress(t *testing.T) {
	t.Parallel()
	seedDue := func(rt *Runtime, h *fakeHost) EvalState {
		rt.Store().Set("obj", h.now)
		for range ProgressCheckNonMutatingTurns {
			rt.Store().FoldContinuation(false, false, h.now)
		}
		eval, due := rt.Store().DueEvaluation()
		if !due {
			t.Fatal("expected EvalDue=true")
		}
		return eval
	}

	t.Run("not due passes through", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		rt.Store().Set("obj", host.now)
		eval, due := rt.Store().DueEvaluation()
		eff, err := rt.EvaluateDueProgressAtContinuationStart(context.Background(), host.deps(), host, DueProgressInput{
			EvalState:     eval,
			Due:           due,
			FallbackInput: "fallback",
		})
		if err != nil || !eff.Proceed || eff.Input != "fallback" || host.evalCalls != 0 {
			t.Fatalf("got eff=%+v err=%v evalCalls=%d", eff, err, host.evalCalls)
		}
	})

	t.Run("canceled context returns error without applying verdict", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		eval := seedDue(&rt, host)
		ctx, cancel := context.WithCancel(context.Background())
		host.evalBlock = func(context.Context) { cancel() }
		eff, err := rt.EvaluateDueProgressAtContinuationStart(ctx, host.deps(), host, DueProgressInput{
			EvalState:     eval,
			Due:           true,
			FallbackInput: "fallback",
		})
		if !errors.Is(err, context.Canceled) || eff.Proceed {
			t.Fatalf("got eff=%+v err=%v, want false, context.Canceled", eff, err)
		}
	})

	t.Run("stalled with terminal completion stands down", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		eval := seedDue(&rt, host)
		host.terminalCompletion = true
		host.evalResponse = `{"status":"stalled","evidence":"stuck","next_step":"retry","impediment_key":"k"}`
		eff, err := rt.EvaluateDueProgressAtContinuationStart(context.Background(), host.deps(), host, DueProgressInput{
			EvalState:     eval,
			Due:           true,
			FallbackInput: "fallback",
		})
		if err != nil || eff.Proceed {
			t.Fatalf("got eff=%+v err=%v, want stand down", eff, err)
		}
		if _, due := rt.Store().DueEvaluation(); !due {
			t.Fatal("EvalDue must remain set when standing down for terminal completion")
		}
	})

	t.Run("waiting verdict requests hold check when wake pending", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		host.wakePending = true
		eval := seedDue(&rt, host)
		host.evalResponse = `{"status":"waiting","evidence":"delegate running"}`
		eff, err := rt.EvaluateDueProgressAtContinuationStart(context.Background(), host.deps(), host, DueProgressInput{
			EvalState:     eval,
			Due:           true,
			FallbackInput: "fallback",
			Wired:         true,
		})
		if err != nil || eff.Proceed || eff.WaitCheckGeneration != eval.Generation {
			t.Fatalf("got eff=%+v err=%v, want WaitCheckGeneration=%d", eff, err, eval.Generation)
		}
	})

	t.Run("intervention dropped if retargeted in publish window", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		eval := seedDue(&rt, host)
		host.evalResponse = `{"status":"stalled","evidence":"old stall","next_step":"pivot","impediment_key":"k"}`
		host.beforeIntervene = func() {
			rt.Store().Set("replacement", host.now)
		}
		eff, err := rt.EvaluateDueProgressAtContinuationStart(context.Background(), host.deps(), host, DueProgressInput{
			EvalState:     eval,
			Due:           true,
			FallbackInput: "fallback",
		})
		if err != nil || !eff.Proceed || eff.Input != "fallback" {
			t.Fatalf("got eff=%+v err=%v", eff, err)
		}
		if len(host.steerings) != 0 {
			t.Fatalf("stale intervention published after retarget: %v", host.steerings)
		}
	})

	t.Run("second stall blocks and reports ended", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		eval := seedDue(&rt, host)
		host.evalResponse = `{"status":"stalled","evidence":"first","next_step":"pivot","impediment_key":"k"}`
		if eff, err := rt.EvaluateDueProgressAtContinuationStart(context.Background(), host.deps(), host, DueProgressInput{
			EvalState:     eval,
			Due:           true,
			FallbackInput: "fallback",
		}); err != nil || !eff.Proceed {
			t.Fatalf("first stall = (%+v, %v)", eff, err)
		}
		if len(host.steerings) != 1 {
			t.Fatalf("want 1 intervention steering, got %d", len(host.steerings))
		}
		for range ProgressCheckNonMutatingTurns {
			rt.Store().FoldContinuation(false, false, host.now)
		}
		eval2, _ := rt.Store().DueEvaluation()
		host.evalResponse = `{"status":"stalled","evidence":"second","impediment_key":"k"}`
		eff2, err := rt.EvaluateDueProgressAtContinuationStart(context.Background(), host.deps(), host, DueProgressInput{
			EvalState:     eval2,
			Due:           true,
			FallbackInput: "fallback",
		})
		if err != nil || eff2.Proceed || eff2.Ended == nil || eff2.Ended.Status != StatusBlocked {
			t.Fatalf("second stall = (%+v, %v), want block + Ended", eff2, err)
		}
	})

	t.Run("eval error fails open as uncertain", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		eval := seedDue(&rt, host)
		host.evalErr = errors.New("eval down")
		eff, err := rt.EvaluateDueProgressAtContinuationStart(context.Background(), host.deps(), host, DueProgressInput{
			EvalState:     eval,
			Due:           true,
			FallbackInput: "fallback",
		})
		if err != nil || !eff.Proceed || eff.Input != "fallback" {
			t.Fatalf("eval error should fail open, got eff=%+v err=%v", eff, err)
		}
	})
}

func TestRegisterToolsUpdateGoal(t *testing.T) {
	t.Parallel()
	newReg := func(t *testing.T, rt *Runtime, host *fakeHost) *tool.Registry {
		t.Helper()
		reg := tool.NewRegistry()
		register := func(r *tool.Registry, td tool.RegisteredTool) error { return r.Register(td) }
		transition := func(st Status, reason string) (Snapshot, SetTerminalResult) {
			return rt.TransitionTerminal(host, st, reason, host.now)
		}
		if err := RegisterTools(reg, register, transition); err != nil {
			t.Fatalf("RegisterTools: %v", err)
		}
		return reg
	}
	exec := func(reg *tool.Registry, id, args string) tool.ExecResult {
		return reg.ExecuteCall(context.Background(), nil, llm.ToolCallData{
			ID:        id,
			Name:      "update_goal",
			Arguments: json.RawMessage(args),
		})
	}

	cases := []struct {
		name          string
		seed          func(*Runtime, *fakeHost)
		args          string
		wantErr       bool
		wantStatus    Status
		wantPresent   bool
		wantState     bool
		wantStateStat string
		wantEmit      bool
	}{
		{
			name:        "complete",
			seed:        func(rt *Runtime, h *fakeHost) { rt.Store().Set("write a test", h.now) },
			args:        `{"status":"complete"}`,
			wantStatus:  StatusComplete,
			wantPresent: true,
			wantState:   true,
			wantEmit:    true,
		},
		{
			name:        "blocked",
			seed:        func(rt *Runtime, h *fakeHost) { rt.Store().Set("impossible", h.now) },
			args:        `{"status":"blocked"}`,
			wantStatus:  StatusBlocked,
			wantPresent: true,
			wantState:   true,
			wantEmit:    true,
		},
		{
			name:        "invalid status",
			seed:        func(rt *Runtime, h *fakeHost) { rt.Store().Set("obj", h.now) },
			args:        `{"status":"frobnicate"}`,
			wantErr:     true,
			wantStatus:  StatusActive,
			wantPresent: true,
		},
		{
			name:        "missing status",
			seed:        func(rt *Runtime, h *fakeHost) { rt.Store().Set("obj", h.now) },
			args:        `{}`,
			wantErr:     true,
			wantStatus:  StatusActive,
			wantPresent: true,
		},
		{
			name:        "no active goal",
			seed:        func(rt *Runtime, _ *fakeHost) { rt.Store().Clear() },
			args:        `{"status":"complete"}`,
			wantPresent: false,
		},
		{
			name: "already complete",
			seed: func(rt *Runtime, h *fakeHost) {
				rt.Store().Set("seeded", h.now)
				rt.Store().SetTerminal(StatusComplete, "seed-reason", h.now)
			},
			args:          `{"status":"blocked"}`,
			wantStatus:    StatusComplete,
			wantPresent:   true,
			wantState:     true,
			wantStateStat: "complete",
		},
		{
			name: "already blocked",
			seed: func(rt *Runtime, h *fakeHost) {
				rt.Store().Set("seeded", h.now)
				rt.Store().SetTerminal(StatusBlocked, "seed-reason", h.now)
			},
			args:          `{"status":"complete"}`,
			wantStatus:    StatusBlocked,
			wantPresent:   true,
			wantState:     true,
			wantStateStat: "blocked",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var rt Runtime
			host := newFakeHost()
			tc.seed(&rt, host)
			reg := newReg(t, &rt, host)
			res := exec(reg, "g1", tc.args)
			if res.IsError != tc.wantErr {
				t.Fatalf("IsError = %v, want %v (output=%q)", res.IsError, tc.wantErr, res.Output)
			}
			snap, ok := rt.Store().Snapshot()
			if ok != tc.wantPresent {
				t.Fatalf("present = %v, want %v", ok, tc.wantPresent)
			}
			if ok && snap.Status != tc.wantStatus {
				t.Fatalf("status = %v, want %v", snap.Status, tc.wantStatus)
			}
			if tc.wantState {
				var state map[string]any
				if err := json.Unmarshal(res.ToolState, &state); err != nil {
					t.Fatalf("unmarshal ToolState: %v", err)
				}
				wantStat := tc.wantStateStat
				if wantStat == "" {
					wantStat = string(tc.wantStatus)
				}
				if state["status"] != wantStat {
					t.Fatalf("ToolState status = %v, want %q", state["status"], wantStat)
				}
			} else if len(res.ToolState) != 0 {
				t.Fatalf("unexpected ToolState: %s", res.ToolState)
			}
			if gotEmit := len(host.emitted) == 1; gotEmit != tc.wantEmit {
				t.Fatalf("emitted count = %d, want emit=%v", len(host.emitted), tc.wantEmit)
			}
		})
	}
}
