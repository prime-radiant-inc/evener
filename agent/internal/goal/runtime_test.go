package goal

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

type fakeHost struct {
	mu sync.Mutex

	now                 time.Time
	admissionErr        error
	kick                func(string)
	wired               bool
	pendingAsk          bool
	waitingOnHuman      bool
	steeringParked      bool
	quietBoundary       bool
	awaitingAnswer      bool
	wakePending         bool
	runnableUserInput   bool
	terminalCompletion  bool
	stoodDown           bool
	loopDetected        bool
	isUserInterrupt     bool
	isRootShutdown      bool
	evalReadyErr        error
	evalResponse        string
	evalErr             error
	evalBlock           func(context.Context)
	beforeIntervene     func()
	onEmit              func(events.EventData)
	onAutoSave          func()
	onClearAwaiting     func()
	refreshPromptWarn   string
	emitted             []events.EventData
	notices             []Snapshot
	steerings           []string
	holdSyncs           []holdSync
	autoSaves           atomic.Int64
	promptWarnings      []string
	admissionReleases   atomic.Int64
	evalCalls           int
	refreshPromptCalls  int
	clearAwaitingCalls  int
	wakePendingProbeCnt int
}

type holdSync struct {
	active bool
	epoch  uint64
}

func newFakeHost() *fakeHost {
	return &fakeHost{
		now: time.Unix(1_700_000_000, 0).UTC(),
	}
}

func (h *fakeHost) Lock()          { h.mu.Lock() }
func (h *fakeHost) Unlock()        { h.mu.Unlock() }
func (h *fakeHost) Now() time.Time { return h.now }
func (h *fakeHost) BeginRetirementMutation() (func(), error) {
	if h.admissionErr != nil {
		return nil, h.admissionErr
	}
	return func() { h.admissionReleases.Add(1) }, nil
}
func (h *fakeHost) KickFuncLocked() func(string) { return h.kick }
func (h *fakeHost) WiredLocked() bool            { return h.wired || h.kick != nil }
func (h *fakeHost) PendingAskLocked() bool       { return h.pendingAsk }
func (h *fakeHost) WaitingOnHumanLocked() bool   { return h.waitingOnHuman }
func (h *fakeHost) SteeringParkedLocked() bool   { return h.steeringParked }
func (h *fakeHost) QuietBoundaryLocked() bool    { return h.quietBoundary }
func (h *fakeHost) ClearAwaitingAnswerLocked() {
	h.clearAwaitingCalls++
	if h.onClearAwaiting != nil {
		h.onClearAwaiting()
	}
}
func (h *fakeHost) RefreshPromptCachesLocked() string {
	h.refreshPromptCalls++
	return h.refreshPromptWarn
}
func (h *fakeHost) ReportPromptWarning(warning string) {
	if warning != "" {
		h.promptWarnings = append(h.promptWarnings, warning)
	}
}
func (h *fakeHost) Emit(data events.EventData) {
	if h.onEmit != nil {
		h.onEmit(data)
	}
	h.emitted = append(h.emitted, data)
}
func (h *fakeHost) RecordGoalEndedNotice(snap Snapshot) {
	h.notices = append(h.notices, snap)
}
func (h *fakeHost) SyncHoldTimer(active bool, epoch uint64) {
	if epoch != 0 {
		h.holdSyncs = append(h.holdSyncs, holdSync{active: active, epoch: epoch})
	}
}
func (h *fakeHost) AutoSave() {
	h.autoSaves.Add(1)
	if h.onAutoSave != nil {
		h.onAutoSave()
	}
}
func (h *fakeHost) HasWakePendingDependents() bool {
	h.wakePendingProbeCnt++
	return h.wakePending
}
func (h *fakeHost) HasRunnableUserInput() bool                 { return h.runnableUserInput }
func (h *fakeHost) HasInlineDrainableTerminalCompletion() bool { return h.terminalCompletion }
func (h *fakeHost) TakeContinuationRunSignals() (bool, bool) {
	s, l := h.stoodDown, h.loopDetected
	h.stoodDown, h.loopDetected = false, false
	return s, l
}
func (h *fakeHost) AppendSteering(text string) { h.steerings = append(h.steerings, text) }
func (h *fakeHost) AwaitingAnswer() bool       { return h.awaitingAnswer }
func (h *fakeHost) IsUserInterrupt(context.Context, error) bool {
	return h.isUserInterrupt
}
func (h *fakeHost) IsRootShutdown(context.Context, error) bool {
	return h.isRootShutdown
}
func (h *fakeHost) BeforeInterventionPublish() {
	if h.beforeIntervene != nil {
		h.beforeIntervene()
	}
}
func (h *fakeHost) ProgressEvalReady() error { return h.evalReadyErr }
func (h *fakeHost) ProgressHistoryTail() []schema.Turn {
	return nil
}
func (h *fakeHost) ProgressRuntimeSnapshot() ProgressRuntime { return ProgressRuntime{} }
func (h *fakeHost) CompleteProgressEval(ctx context.Context, _ llm.Request) (string, error) {
	h.evalCalls++
	if h.evalBlock != nil {
		h.evalBlock(ctx)
	}
	return h.evalResponse, h.evalErr
}

func TestRuntimeSetGoalAndClearGoal(t *testing.T) {
	t.Parallel()
	t.Run("rejects empty objectives", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		for _, obj := range []string{"", "   ", "\t\n"} {
			started, err := rt.SetGoal(host, obj)
			if err == nil || started {
				t.Fatalf("SetGoal(%q) = (%v, %v), want (false, err)", obj, started, err)
			}
		}
		if rt.HasConfigured() {
			t.Fatal("empty objective must not configure a goal")
		}
	})

	t.Run("admission error fails without storing", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		host.admissionErr = errors.New("retiring")
		if started, err := rt.SetGoal(host, "ship it"); err == nil || started {
			t.Fatalf("SetGoal with admission error = (%v, %v)", started, err)
		}
		if err := rt.ClearGoal(host); err == nil {
			t.Fatal("ClearGoal with admission error should fail")
		}
		if rt.HasConfigured() {
			t.Fatal("admission failure must not store a goal")
		}
	})

	t.Run("idle kick runs after autosave and clears prior hold", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		var order []string
		host.onAutoSave = func() { order = append(order, "save") }
		host.kick = func(p string) {
			order = append(order, "kick")
			if p != Render("ship it") {
				t.Errorf("kick prompt = %q, want %q", p, Render("ship it"))
			}
		}
		host.Lock()
		rt.SetDependentsHeldLocked(true)
		rt.SetParkedOnDependentsLocked(true)
		host.Unlock()

		started, err := rt.SetGoal(host, "  ship it  ")
		if err != nil || !started {
			t.Fatalf("SetGoal = (%v, %v), want (true, nil)", started, err)
		}
		if !slices.Equal(order, []string{"save", "kick"}) {
			t.Fatalf("order = %v, want [save kick]", order)
		}
		if rt.DependentsHeldLocked() {
			t.Fatal("SetGoal must clear dependentsHeld")
		}
		if len(host.holdSyncs) != 1 || host.holdSyncs[0].active {
			t.Fatalf("holdSyncs = %+v, want unpark sync", host.holdSyncs)
		}
		status, iters, ok := rt.Status()
		if !ok || status != string(StatusActive) || iters != 0 {
			t.Fatalf("Status() = (%q, %d, %v)", status, iters, ok)
		}
		if err := rt.ClearGoal(host); err != nil {
			t.Fatalf("ClearGoal: %v", err)
		}
		if rt.HasConfigured() {
			t.Fatal("ClearGoal must clear the store")
		}
		last, ok := host.emitted[len(host.emitted)-1].(events.GoalUpdatedData)
		if !ok || last.Goal != nil {
			t.Fatalf("ClearGoal event = %#v, want GoalUpdatedData{Goal: nil}", host.emitted[len(host.emitted)-1])
		}
	})

	for _, tc := range []struct {
		name       string
		inTurn     bool
		withKick   bool
		pendingAsk bool
	}{
		{"in turn", true, true, false},
		{"no kick callback", false, false, false},
		{"pending ask", false, true, true},
	} {
		t.Run("arms without kick/"+tc.name, func(t *testing.T) {
			t.Parallel()
			var rt Runtime
			host := newFakeHost()
			kicked := false
			if tc.withKick {
				host.kick = func(string) { kicked = true }
			}
			host.pendingAsk = tc.pendingAsk
			rt.SetInTurnLocked(tc.inTurn)
			started, err := rt.SetGoal(host, "later goal")
			if err != nil || started || kicked {
				t.Fatalf("SetGoal = (%v, %v) kicked=%v, want (false, nil) kicked=false", started, err, kicked)
			}
			if !rt.HasConfigured() {
				t.Fatal("goal must still be stored when deferred")
			}
		})
	}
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

	firstDone := make(chan error, 1)
	go func() {
		_, err := rt.SetGoal(host, "first")
		firstDone <- err
	}()
	firstObs := <-seen
	firstSnap, _ := rt.Store().Snapshot()

	secondStarted := make(chan struct{})
	secondDone := make(chan error, 1)
	go func() {
		close(secondStarted)
		_, err := rt.SetGoal(host, "second")
		secondDone <- err
	}()
	<-secondStarted
	close(releaseFirst)
	if err := <-firstDone; err != nil {
		t.Fatalf("first SetGoal: %v", err)
	}
	if err := <-secondDone; err != nil {
		t.Fatalf("second SetGoal: %v", err)
	}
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

func TestRuntimeSettleOnIdle(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		setup          func(*Runtime, *fakeHost)
		wantKicked     bool
		wantStayParked bool
	}{
		{
			name: "kicks window goal and clears inTurn",
			setup: func(rt *Runtime, h *fakeHost) {
				rt.SetInTurnLocked(true)
				rt.Store().Set("window goal", h.now)
			},
			wantKicked: true,
		},
		{
			name: "terminal goal does not kick",
			setup: func(rt *Runtime, h *fakeHost) {
				rt.Store().Set("done goal", h.now)
				rt.Store().SetTerminal(StatusComplete, "done", h.now)
			},
		},
		{
			name: "waiting on human suppresses kick",
			setup: func(rt *Runtime, h *fakeHost) {
				h.waitingOnHuman = true
				rt.Store().Set("paused goal", h.now)
			},
		},
		{
			name: "steering parked suppresses kick",
			setup: func(rt *Runtime, h *fakeHost) {
				h.steeringParked = true
				rt.Store().Set("parked steer", h.now)
			},
		},
		{
			name: "held with wake pending stays parked",
			setup: func(rt *Runtime, h *fakeHost) {
				h.wakePending = true
				rt.SetDependentsHeldLocked(true)
				rt.Store().Set("held goal", h.now)
			},
			wantStayParked: true,
		},
		{
			name: "held with drained dependents kicks",
			setup: func(rt *Runtime, h *fakeHost) {
				rt.SetDependentsHeldLocked(true)
				rt.Store().Set("drained goal", h.now)
			},
			wantKicked: true,
		},
		{
			name: "not held kicks despite dependents",
			setup: func(rt *Runtime, h *fakeHost) {
				h.wakePending = true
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
			kicks := 0
			host.kick = func(string) { kicks++ }
			tc.setup(&rt, host)

			got := rt.SettleOnIdle(host)
			if got != tc.wantKicked || (kicks == 1) != tc.wantKicked {
				t.Fatalf("SettleOnIdle() = %v kicks=%d, want %v", got, kicks, tc.wantKicked)
			}
			if rt.InTurnLocked() {
				t.Fatal("SettleOnIdle must clear inTurn")
			}
			if rt.DependentsHeldLocked() {
				t.Fatal("SettleOnIdle must consume dependentsHeld")
			}
			parked := len(host.holdSyncs) > 0 && host.holdSyncs[len(host.holdSyncs)-1].active
			if parked != tc.wantStayParked {
				t.Fatalf("stayParked = %v, want %v (syncs=%+v)", parked, tc.wantStayParked, host.holdSyncs)
			}
		})
	}
}

func TestRuntimeArmContinuationAndHold(t *testing.T) {
	t.Parallel()
	t.Run("no goal returns false", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		if _, ok := rt.ArmContinuation(newFakeHost(), false, true); ok {
			t.Fatal("ArmContinuation with no goal should return false")
		}
	})

	t.Run("terminal goal reports ended once", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		rt.Store().Set("done", host.now)
		rt.Store().SetTerminal(StatusComplete, "ok", host.now)
		if _, ok := rt.ArmContinuation(host, false, true); ok {
			t.Fatal("terminal goal must not continue")
		}
		if _, ok := rt.ArmContinuation(host, false, true); ok {
			t.Fatal("terminal goal must not continue on repeat call")
		}
		if len(host.notices) != 1 || host.notices[0].Status != StatusComplete {
			t.Fatalf("notices = %+v, want 1 complete notice", host.notices)
		}
	})

	t.Run("stood down respects hold flag", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		rt.Store().Set("resume me", host.now)
		host.stoodDown = true
		if prompt, ok := rt.ArmContinuation(host, false, true); !ok || prompt != Render("resume me") {
			t.Fatalf("unheld stoodDown = (%q, %v), want rendered prompt", prompt, ok)
		}
		host.stoodDown = true
		rt.SetDependentsHeldLocked(true)
		if _, ok := rt.ArmContinuation(host, false, true); ok {
			t.Fatal("held stoodDown must stay paused")
		}
	})

	t.Run("non-continuation resumes without folding", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		rt.Store().Set("keep going", host.now)
		prompt, ok := rt.ArmContinuation(host, false, false)
		if !ok || prompt != Render("keep going") {
			t.Fatalf("ArmContinuation = (%q, %v)", prompt, ok)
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
		rt.SetContIdentityLocked(oldEval.Identity())
		rt.Store().Set("new", host.now)
		prompt, ok := rt.ArmContinuation(host, false, true)
		if !ok || prompt != Render("new") {
			t.Fatalf("ArmContinuation = (%q, %v), want new objective", prompt, ok)
		}
		if snap, _ := rt.Store().Snapshot(); snap.Iterations != 0 || snap.NoProgressStreak != 0 {
			t.Fatalf("stale continuation folded into new goal: %+v", snap)
		}
	})

	t.Run("hold before fold vs hold after fold", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		host.wired = true
		host.wakePending = true
		rt.Store().Set("wait", host.now)
		if _, ok := rt.ArmContinuation(host, false, true); ok {
			t.Fatal("HoldBeforeFold must pause continuation")
		}
		if snap, _ := rt.Store().Snapshot(); snap.Iterations != 0 || !rt.DependentsHeldLocked() {
			t.Fatalf("HoldBeforeFold state = %+v held=%v", snap, rt.DependentsHeldLocked())
		}
		rt.SetDependentsHeldLocked(false)
		host.quietBoundary = true
		if _, ok := rt.ArmContinuation(host, true, true); ok {
			t.Fatal("HoldAfterFold must pause continuation")
		}
		if snap, _ := rt.Store().Snapshot(); snap.Iterations != 1 || !rt.DependentsHeldLocked() || host.autoSaves.Load() != 1 {
			t.Fatalf("HoldAfterFold state = %+v held=%v saves=%d", snap, rt.DependentsHeldLocked(), host.autoSaves.Load())
		}
	})

	t.Run("HoldForQuietYield and ClearDependentsHold", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		host.wired = true
		host.quietBoundary = true
		host.wakePending = true
		if rt.HoldForQuietYield(host) {
			t.Fatal("empty store must not hold")
		}
		rt.Store().Set("active", host.now)
		if !rt.HoldForQuietYield(host) || !rt.DependentsHeldLocked() {
			t.Fatal("HoldForQuietYield should arm hold for active wired session")
		}
		rt.SetParkedOnDependentsLocked(true)
		rt.ClearDependentsHold(host)
		if rt.DependentsHeldLocked() || len(host.holdSyncs) == 0 || host.holdSyncs[len(host.holdSyncs)-1].active {
			t.Fatalf("ClearDependentsHold did not release hold/park: syncs=%+v", host.holdSyncs)
		}
	})
}

func TestRuntimeTerminateOnError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		setup     func(*Runtime, *fakeHost)
		wantBlock bool
	}{
		{"inactive no-op", func(*Runtime, *fakeHost) {}, false},
		{"user interrupt leaves active", func(rt *Runtime, h *fakeHost) {
			h.isUserInterrupt = true
			rt.Store().Set("keep", h.now)
		}, false},
		{"root shutdown leaves active", func(rt *Runtime, h *fakeHost) {
			h.isRootShutdown = true
			rt.Store().Set("keep", h.now)
		}, false},
		{"awaiting answer leaves active", func(rt *Runtime, h *fakeHost) {
			h.awaitingAnswer = true
			rt.Store().Set("keep", h.now)
		}, false},
		{"error blocks and reports once", func(rt *Runtime, h *fakeHost) {
			rt.Store().Set("fail me", h.now)
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var rt Runtime
			host := newFakeHost()
			tc.setup(&rt, host)
			rt.TerminateOnError(context.Background(), host, errors.New("boom"))
			snap, ok := rt.Store().Snapshot()
			if tc.wantBlock {
				if !ok || snap.Status != StatusBlocked || snap.StopReason != "boom" {
					t.Fatalf("snapshot = %+v ok=%v, want blocked(boom)", snap, ok)
				}
				if len(host.steerings) != 1 || len(host.notices) != 1 || host.autoSaves.Load() != 1 {
					t.Fatalf("steerings=%d notices=%d saves=%d, want 1/1/1", len(host.steerings), len(host.notices), host.autoSaves.Load())
				}
				return
			}
			if ok && snap.Status == StatusBlocked {
				t.Fatalf("unexpected block: %+v", snap)
			}
		})
	}
}

func TestRuntimeEvaluateDueProgress(t *testing.T) {
	t.Parallel()
	seedDue := func(rt *Runtime, h *fakeHost) {
		rt.Store().Set("obj", h.now)
		for range ProgressCheckNonMutatingTurns {
			rt.Store().FoldContinuation(false, false, h.now)
		}
	}

	t.Run("not due passes through", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		rt.Store().Set("obj", host.now)
		got, proceed, err := rt.EvaluateDueProgressAtContinuationStart(context.Background(), host, "fallback", false)
		if err != nil || !proceed || got != "fallback" || host.evalCalls != 0 {
			t.Fatalf("got (%q, %v, %v) evalCalls=%d", got, proceed, err, host.evalCalls)
		}
	})

	t.Run("canceled context returns error without applying verdict", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		seedDue(&rt, host)
		ctx, cancel := context.WithCancel(context.Background())
		host.evalBlock = func(context.Context) { cancel() }
		_, proceed, err := rt.EvaluateDueProgressAtContinuationStart(ctx, host, "fallback", true)
		if !errors.Is(err, context.Canceled) || proceed {
			t.Fatalf("got proceed=%v err=%v, want false, context.Canceled", proceed, err)
		}
	})

	t.Run("stalled with terminal completion stands down", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		seedDue(&rt, host)
		host.terminalCompletion = true
		host.evalResponse = `{"status":"stalled","evidence":"stuck","next_step":"retry","impediment_key":"k"}`
		_, proceed, err := rt.EvaluateDueProgressAtContinuationStart(context.Background(), host, "fallback", true)
		if err != nil || proceed {
			t.Fatalf("got proceed=%v err=%v, want stand down", proceed, err)
		}
		if _, due := rt.Store().DueEvaluation(); !due {
			t.Fatal("EvalDue must remain set when standing down for terminal completion")
		}
	})

	t.Run("waiting verdict parks when wake pending", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		host.wired = true
		host.wakePending = true
		seedDue(&rt, host)
		host.evalResponse = `{"status":"waiting","evidence":"delegate running"}`
		_, proceed, err := rt.EvaluateDueProgressAtContinuationStart(context.Background(), host, "fallback", true)
		if err != nil || proceed || !rt.DependentsHeldLocked() {
			t.Fatalf("got proceed=%v err=%v held=%v, want stand down + held", proceed, err, rt.DependentsHeldLocked())
		}
	})

	t.Run("intervention dropped if retargeted in publish window", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		seedDue(&rt, host)
		host.evalResponse = `{"status":"stalled","evidence":"old stall","next_step":"pivot","impediment_key":"k"}`
		host.beforeIntervene = func() {
			rt.Store().Set("replacement", host.now)
		}
		got, proceed, err := rt.EvaluateDueProgressAtContinuationStart(context.Background(), host, "fallback", true)
		if err != nil || !proceed || got != "fallback" {
			t.Fatalf("got (%q, %v, %v)", got, proceed, err)
		}
		if len(host.steerings) != 0 {
			t.Fatalf("stale intervention published after retarget: %v", host.steerings)
		}
	})

	t.Run("second stall blocks and reports ended", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		seedDue(&rt, host)
		host.evalResponse = `{"status":"stalled","evidence":"first","next_step":"pivot","impediment_key":"k"}`
		if _, proceed, err := rt.EvaluateDueProgressAtContinuationStart(context.Background(), host, "fallback", true); err != nil || !proceed {
			t.Fatalf("first stall = (%v, %v)", proceed, err)
		}
		if len(host.steerings) != 1 {
			t.Fatalf("want 1 intervention steering, got %d", len(host.steerings))
		}
		for range ProgressCheckNonMutatingTurns {
			rt.Store().FoldContinuation(false, false, host.now)
		}
		host.evalResponse = `{"status":"stalled","evidence":"second","impediment_key":"k"}`
		if _, proceed, err := rt.EvaluateDueProgressAtContinuationStart(context.Background(), host, "fallback", true); err != nil || proceed {
			t.Fatalf("second stall = (%v, %v), want block", proceed, err)
		}
		if len(host.notices) != 1 || host.notices[0].Status != StatusBlocked {
			t.Fatalf("notices = %+v, want 1 blocked notice", host.notices)
		}
	})

	t.Run("eval error fails open as uncertain", func(t *testing.T) {
		t.Parallel()
		var rt Runtime
		host := newFakeHost()
		seedDue(&rt, host)
		host.evalErr = errors.New("eval down")
		got, proceed, err := rt.EvaluateDueProgressAtContinuationStart(context.Background(), host, "fallback", true)
		if err != nil || !proceed || got != "fallback" {
			t.Fatalf("eval error should fail open, got (%q, %v, %v)", got, proceed, err)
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
			return rt.TransitionTerminal(host, st, reason)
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
