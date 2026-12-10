package schedule

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
)

var baseNow = time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)

type fakeAdapter struct {
	mu              sync.Mutex
	now             time.Time
	targets         map[string]Target
	readErr         error
	createFn        func(LaunchInput) (LaunchResult, error)
	startFn         func(TurnInput) (TurnResult, error)
	pollFn          func(ref, sessionID, turnID string) (RunStatus, error)
	lookupTurnFn    func(ref, mutationID string) (TurnResult, bool, error)
	lookupCreatedFn func(mutationID string) (Created, bool, error)
	creates         []LaunchInput
	starts          []TurnInput
	interrupts      []string
	polls           int
}

func (a *fakeAdapter) Now() time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.now
}

func (a *fakeAdapter) ReadTarget(_ context.Context, ref string) (Target, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.readErr != nil {
		return Target{}, a.readErr
	}
	target, ok := a.targets[ref]
	if !ok {
		return Target{}, ErrTargetMissing
	}
	return target, nil
}

func (a *fakeAdapter) CreateSession(_ context.Context, in LaunchInput) (LaunchResult, error) {
	a.mu.Lock()
	a.creates = append(a.creates, in)
	fn := a.createFn
	a.mu.Unlock()
	if fn != nil {
		return fn(in)
	}
	return LaunchResult{Ref: "local:s1", SessionID: "s1", InstanceID: "i1", TurnID: "t1"}, nil
}

func (a *fakeAdapter) StartTurn(_ context.Context, in TurnInput) (TurnResult, error) {
	a.mu.Lock()
	a.starts = append(a.starts, in)
	fn := a.startFn
	a.mu.Unlock()
	if fn != nil {
		return fn(in)
	}
	return TurnResult{SessionID: "s1", InstanceID: "i1", TurnID: "t1"}, nil
}

func (a *fakeAdapter) PollTurn(_ context.Context, ref, sessionID, turnID string) (RunStatus, error) {
	a.mu.Lock()
	a.polls++
	fn := a.pollFn
	a.mu.Unlock()
	if fn != nil {
		return fn(ref, sessionID, turnID)
	}
	return RunStatus{Status: appwire.TurnStatusCompleted}, nil
}

func (a *fakeAdapter) Interrupt(_ context.Context, ref, instanceID, mutationID string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.interrupts = append(a.interrupts, mutationID)
	return nil
}

func (a *fakeAdapter) LookupTurn(_ context.Context, ref, mutationID string) (TurnResult, bool, error) {
	a.mu.Lock()
	fn := a.lookupTurnFn
	a.mu.Unlock()
	if fn != nil {
		return fn(ref, mutationID)
	}
	return TurnResult{}, false, nil
}

func (a *fakeAdapter) LookupCreated(_ context.Context, mutationID string) (Created, bool, error) {
	a.mu.Lock()
	fn := a.lookupCreatedFn
	a.mu.Unlock()
	if fn != nil {
		return fn(mutationID)
	}
	return Created{}, false, nil
}

func (a *fakeAdapter) setNow(now time.Time) {
	a.mu.Lock()
	a.now = now
	a.mu.Unlock()
}

func testDef(id string) Definition {
	return Definition{
		ID: id, Name: id, Enabled: true, Cron: "0 * * * *", Timezone: "UTC",
		Session: SessionSticky, Model: "model", CWD: "/tmp", Prompt: "run",
		Grace: time.Hour, MaxRun: 45 * time.Minute, KeepRuns: 20,
		CreatedBy: "user", CreatedAt: baseNow.Add(-48 * time.Hour),
	}
}

func runningRun(slot, startedAt time.Time) *Run {
	return &Run{
		RunID: "run_running", Slot: slot, Status: StatusRunning, Attempt: 1,
		Ref: "local:s1", SessionID: "s1", InstanceID: "i1", TurnID: "t1",
		StartedAt: startedAt, MaxRun: 45 * time.Minute, Grace: time.Hour,
	}
}

func pendingRun(slot time.Time) *Run {
	return &Run{
		RunID: "run_pending", Slot: slot, Status: StatusPending, Attempt: 1,
		Ref: "local:s1", SessionID: "s1", MaxRun: 45 * time.Minute, Grace: time.Hour,
	}
}

type harness struct {
	loop  *Loop
	ad    *fakeAdapter
	store *Store
	dir   string
	id    string
	ctx   context.Context
}

func newHarness(t *testing.T, def Definition, js *JobState) *harness {
	t.Helper()
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "state.json"))
	ad := &fakeAdapter{now: baseNow, targets: map[string]Target{}}
	if err := writeDefinitionFile(filepath.Join(dir, def.ID+".toml"), def); err != nil {
		t.Fatalf("write definition: %v", err)
	}
	if js != nil {
		st := emptyState()
		st.Jobs[def.ID] = js
		if err := store.Save(st); err != nil {
			t.Fatalf("seed state: %v", err)
		}
	}
	return &harness{loop: NewLoop(dir, store, ad), ad: ad, store: store, dir: dir, id: def.ID, ctx: context.Background()}
}

func (h *harness) state(t *testing.T) *JobState {
	t.Helper()
	st, err := h.store.Load()
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	return st.Jobs[h.id]
}

func mustTick(t *testing.T, h *harness) {
	t.Helper()
	if err := h.loop.Tick(h.ctx); err != nil {
		t.Fatalf("tick: %v", err)
	}
}

func TestTickFirstFireCreatesSessionAndRuns(t *testing.T) {
	slot := baseNow
	h := newHarness(t, testDef("job"), &JobState{LastSlot: slot.Add(-time.Hour)})
	mustTick(t, h)
	if len(h.ad.creates) != 1 {
		t.Fatalf("create calls = %d, want 1", len(h.ad.creates))
	}
	if got := h.ad.creates[0].Input; got != "run" {
		t.Fatalf("launch input = %q", got)
	}
	js := h.state(t)
	if js.ActiveRun == nil || js.ActiveRun.Status != StatusRunning {
		t.Fatalf("active run = %+v, want running", js.ActiveRun)
	}
	if js.ActiveRun.Ref != "local:s1" || js.ActiveRun.TurnID != "t1" {
		t.Fatalf("adopted run = %+v", js.ActiveRun)
	}
	if !js.LastSlot.Equal(slot) {
		t.Fatalf("last slot = %v, want %v", js.LastSlot, slot)
	}
	if js.TargetSession != "local:s1" {
		t.Fatalf("target session = %q", js.TargetSession)
	}
	if len(js.Runs) != 0 {
		t.Fatalf("runs = %d, want none before settlement", len(js.Runs))
	}
}

func TestTickOverlapSkipsNewSlot(t *testing.T) {
	def := testDef("job")
	def.MaxRun = 10 * time.Hour
	h := newHarness(t, def, &JobState{LastSlot: baseNow.Add(-time.Hour)})
	mustTick(t, h)
	h.ad.pollFn = func(string, string, string) (RunStatus, error) {
		return RunStatus{Status: appwire.TurnStatusInProgress}, nil
	}
	h.ad.setNow(baseNow.Add(time.Hour))
	mustTick(t, h)
	js := h.state(t)
	if js.ActiveRun == nil || js.ActiveRun.Status != StatusRunning {
		t.Fatalf("active run = %+v, want still running", js.ActiveRun)
	}
	if len(js.Runs) != 1 || js.Runs[0].Status != StatusSkipped || js.Runs[0].Reason != ReasonOverlapSkip {
		t.Fatalf("runs = %+v, want one overlap_skip", js.Runs)
	}
	if !js.LastSlot.Equal(baseNow.Add(time.Hour)) {
		t.Fatalf("last slot = %v", js.LastSlot)
	}
}

func TestTickMissesPastGrace(t *testing.T) {
	def := testDef("job")
	def.Cron = "0 9 * * *"
	def.Grace = 30 * time.Minute
	h := newHarness(t, def, &JobState{LastSlot: baseNow.Add(-25 * time.Hour)})
	mustTick(t, h)
	js := h.state(t)
	if len(js.Runs) != 1 || js.Runs[0].Status != StatusMissed || js.Runs[0].Reason != ReasonGraceExpired {
		t.Fatalf("runs = %+v, want one grace_expired miss", js.Runs)
	}
	if len(h.ad.creates)+len(h.ad.starts) != 0 {
		t.Fatalf("dispatch should not happen outside grace")
	}
	if !js.LastSlot.Equal(baseNow.Add(-time.Hour)) {
		t.Fatalf("last slot = %v, want last due slot", js.LastSlot)
	}
}

func TestTickStartsPendingWhenTargetIdle(t *testing.T) {
	slot := baseNow.Add(-10 * time.Minute)
	h := newHarness(t, testDef("job"), &JobState{ActiveRun: pendingRun(slot), TargetSession: "local:s1"})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1"}
	mustTick(t, h)
	if len(h.ad.starts) != 1 {
		t.Fatalf("start calls = %d, want 1", len(h.ad.starts))
	}
	js := h.state(t)
	if js.ActiveRun == nil || js.ActiveRun.Status != StatusRunning {
		t.Fatalf("active run = %+v", js.ActiveRun)
	}
	if js.ActiveRun.Attempt != 1 {
		t.Fatalf("attempt = %d, want unchanged", js.ActiveRun.Attempt)
	}
}

func TestTickBusyTargetStaysPending(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{ActiveRun: pendingRun(baseNow.Add(-10 * time.Minute)), TargetSession: "local:s1"})
	h.ad.targets["local:s1"] = Target{Exists: true, Busy: true}
	mustTick(t, h)
	js := h.state(t)
	if js.ActiveRun == nil || js.ActiveRun.Status != StatusPending {
		t.Fatalf("active run = %+v, want pending", js.ActiveRun)
	}
	if len(h.ad.starts) != 0 {
		t.Fatalf("starts = %d, want none", len(h.ad.starts))
	}
}

func TestTickMutationRejectedBumpsAttempt(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{ActiveRun: pendingRun(baseNow.Add(-10 * time.Minute)), TargetSession: "local:s1"})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1"}
	h.ad.startFn = func(TurnInput) (TurnResult, error) { return TurnResult{}, ErrMutationRejected }
	mustTick(t, h)
	js := h.state(t)
	if js.ActiveRun == nil || js.ActiveRun.Attempt != 2 || js.ActiveRun.Status != StatusPending {
		t.Fatalf("active run = %+v, want pending attempt 2", js.ActiveRun)
	}
}

func TestTickTargetBusyRefusalStaysPending(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{ActiveRun: pendingRun(baseNow.Add(-10 * time.Minute)), TargetSession: "local:s1"})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1"}
	h.ad.startFn = func(TurnInput) (TurnResult, error) { return TurnResult{}, ErrTargetBusy }
	mustTick(t, h)
	js := h.state(t)
	if js.ActiveRun == nil || js.ActiveRun.Attempt != 1 {
		t.Fatalf("active run = %+v, want pending attempt 1", js.ActiveRun)
	}
}

func TestTickSettlesCompletedRun(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{ActiveRun: runningRun(baseNow.Add(-time.Hour), baseNow.Add(-5*time.Minute))})
	mustTick(t, h)
	js := h.state(t)
	if js.ActiveRun != nil {
		t.Fatalf("active run = %+v, want nil", js.ActiveRun)
	}
	if len(js.Runs) != 1 || js.Runs[0].Status != StatusSucceeded {
		t.Fatalf("runs = %+v", js.Runs)
	}
	if js.FailStreak != 0 {
		t.Fatalf("fail streak = %d", js.FailStreak)
	}
}

func TestTickInterruptsPastMaxRun(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{ActiveRun: runningRun(baseNow.Add(-time.Hour), baseNow.Add(-46*time.Minute))})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", ActiveTurnID: "t1"}
	h.ad.pollFn = func(string, string, string) (RunStatus, error) {
		return RunStatus{Status: appwire.TurnStatusInProgress}, nil
	}
	mustTick(t, h)
	if len(h.ad.interrupts) != 1 {
		t.Fatalf("interrupts = %v, want 1", h.ad.interrupts)
	}
	js := h.state(t)
	if js.ActiveRun != nil || len(js.Runs) != 1 || js.Runs[0].Status != StatusInterrupted {
		t.Fatalf("runs = %+v", js.Runs)
	}
}

func TestTickInterruptsWhenDaemonDead(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{ActiveRun: runningRun(baseNow.Add(-time.Hour), baseNow.Add(-5*time.Minute))})
	h.ad.pollFn = func(string, string, string) (RunStatus, error) {
		return RunStatus{Status: appwire.TurnStatusInProgress, DaemonDead: true, Error: "gone"}, nil
	}
	mustTick(t, h)
	js := h.state(t)
	if js.ActiveRun != nil || js.Runs[0].Status != StatusInterrupted {
		t.Fatalf("runs = %+v", js.Runs)
	}
}

func TestTickPollTargetMissingInterrupts(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{ActiveRun: runningRun(baseNow.Add(-time.Hour), baseNow.Add(-5*time.Minute))})
	h.ad.pollFn = func(string, string, string) (RunStatus, error) { return RunStatus{}, ErrTargetMissing }
	mustTick(t, h)
	js := h.state(t)
	if js.Runs[0].Status != StatusInterrupted || js.Runs[0].Reason != ReasonTargetMissing {
		t.Fatalf("runs = %+v", js.Runs)
	}
}

func TestTickStickyTargetGoneCreatesSession(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{
		ActiveRun: pendingRun(baseNow.Add(-10 * time.Minute)), TargetSession: "local:gone",
	})
	mustTick(t, h)
	if len(h.ad.creates) != 1 {
		t.Fatalf("create calls = %d, want 1", len(h.ad.creates))
	}
	js := h.state(t)
	if js.ActiveRun == nil || js.ActiveRun.Status != StatusRunning {
		t.Fatalf("active run = %+v", js.ActiveRun)
	}
}

func TestTickExplicitTargetMissingInterrupts(t *testing.T) {
	def := testDef("job")
	def.Session = "local:gone"
	run := pendingRun(baseNow.Add(-10 * time.Minute))
	run.Ref = ""
	run.SessionID = ""
	h := newHarness(t, def, &JobState{ActiveRun: run})
	mustTick(t, h)
	js := h.state(t)
	if js.ActiveRun != nil || js.Runs[0].Status != StatusInterrupted || js.Runs[0].Reason != ReasonTargetMissing {
		t.Fatalf("runs = %+v", js.Runs)
	}
}

func TestTickResumeRequiredFails(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{ActiveRun: pendingRun(baseNow.Add(-10 * time.Minute)), TargetSession: "local:s1"})
	h.ad.targets["local:s1"] = Target{Exists: true, ResumeRequired: true}
	mustTick(t, h)
	js := h.state(t)
	if js.Runs[0].Status != StatusFailed {
		t.Fatalf("runs = %+v, want failed", js.Runs)
	}
}

func TestTickAdoptsLandedTurn(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{ActiveRun: pendingRun(baseNow.Add(-10 * time.Minute)), TargetSession: "local:s1"})
	h.ad.lookupTurnFn = func(ref, _ string) (TurnResult, bool, error) {
		return TurnResult{SessionID: "s1", InstanceID: "i1", TurnID: "t9"}, true, nil
	}
	mustTick(t, h)
	js := h.state(t)
	if js.ActiveRun == nil || js.ActiveRun.Status != StatusRunning || js.ActiveRun.TurnID != "t9" {
		t.Fatalf("active run = %+v", js.ActiveRun)
	}
	if len(h.ad.starts) != 0 {
		t.Fatalf("starts = %d, want none", len(h.ad.starts))
	}
}

func TestTickAdoptsLandedCreation(t *testing.T) {
	def := testDef("job")
	def.Session = SessionFresh
	run := pendingRun(baseNow.Add(-10 * time.Minute))
	run.Ref, run.SessionID = "", ""
	h := newHarness(t, def, &JobState{ActiveRun: run})
	h.ad.lookupCreatedFn = func(string) (Created, bool, error) {
		return Created{Ref: "local:s2", SessionID: "s2", InstanceID: "i2", TurnID: "t2"}, true, nil
	}
	mustTick(t, h)
	js := h.state(t)
	if js.ActiveRun == nil || js.ActiveRun.Status != StatusRunning || js.ActiveRun.Ref != "local:s2" {
		t.Fatalf("active run = %+v", js.ActiveRun)
	}
}

func TestReconcileSettlesLiveRuns(t *testing.T) {
	h := newHarness(t, testDef("job"), nil)
	for _, id := range []string{"manual", "lost"} {
		if err := writeDefinitionFile(filepath.Join(h.dir, id+".toml"), testDef(id)); err != nil {
			t.Fatal(err)
		}
	}
	st := emptyState()
	st.Jobs["job"] = &JobState{
		ActiveRun: runningRun(baseNow.Add(-time.Hour), baseNow.Add(-5*time.Minute)),
	}
	st.Jobs["manual"] = &JobState{ActiveRun: &Run{RunID: "r2", Status: StatusPending, Manual: true, Slot: baseNow}}
	st.Jobs["lost"] = &JobState{ActiveRun: &Run{RunID: "r3", Status: StatusPending, Slot: baseNow}}
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}
	if err := h.loop.Reconcile(h.ctx); err != nil {
		t.Fatal(err)
	}
	got, _ := h.store.Load()
	if run := got.Jobs["job"].ActiveRun; run != nil {
		t.Fatalf("completed run still active: %+v", run)
	}
	if run := got.Jobs["manual"].ActiveRun; run != nil {
		t.Fatalf("manual pending run = %+v, want cleared", run)
	}
	if runs := got.Jobs["lost"].Runs; len(runs) != 1 || runs[0].Status != StatusInterrupted {
		t.Fatalf("lost runs = %+v", runs)
	}
}

func TestRunNowDispatchesWithoutMovingLastSlot(t *testing.T) {
	def := testDef("job")
	h := newHarness(t, def, &JobState{LastSlot: baseNow.Add(-time.Hour), TargetSession: "local:s1"})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1"}
	run, err := h.loop.RunNow(h.ctx, def)
	if err != nil {
		t.Fatalf("run now: %v", err)
	}
	if run.Status != StatusRunning || !run.Manual {
		t.Fatalf("run = %+v", run)
	}
	js := h.state(t)
	if !js.LastSlot.Equal(baseNow.Add(-time.Hour)) {
		t.Fatalf("last slot moved to %v", js.LastSlot)
	}
}

func TestRunNowRefusals(t *testing.T) {
	def := testDef("job")
	h := newHarness(t, def, &JobState{TargetSession: "local:s1"})
	h.ad.targets["local:s1"] = Target{Exists: true, Busy: true}
	if _, err := h.loop.RunNow(h.ctx, def); !errors.Is(err, ErrTargetBusy) {
		t.Fatalf("busy err = %v", err)
	}
	h.ad.targets["local:s1"] = Target{Exists: true, ResumeRequired: true}
	if _, err := h.loop.RunNow(h.ctx, def); !errors.Is(err, ErrLaunchRejected) {
		t.Fatalf("resume err = %v", err)
	}
	live := emptyState()
	live.Jobs["job"] = &JobState{ActiveRun: runningRun(baseNow.Add(-time.Hour), baseNow)}
	if err := h.store.Save(live); err != nil {
		t.Fatal(err)
	}
	if _, err := h.loop.RunNow(h.ctx, def); !errors.Is(err, ErrActiveRun) {
		t.Fatalf("active run err = %v", err)
	}
}

func TestCancelInterruptsSameActiveTurn(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{ActiveRun: runningRun(baseNow.Add(-time.Hour), baseNow.Add(-time.Minute))})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", ActiveTurnID: "t1"}
	if err := h.loop.Cancel(h.ctx, "job"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if len(h.ad.interrupts) != 1 {
		t.Fatalf("interrupts = %v", h.ad.interrupts)
	}
	js := h.state(t)
	if js.ActiveRun != nil || js.Runs[0].Status != StatusCancelled {
		t.Fatalf("runs = %+v", js.Runs)
	}
}

func TestFailStreakAutoPauses(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{
		FailStreak: 4, ActiveRun: runningRun(baseNow.Add(-time.Hour), baseNow.Add(-time.Minute)),
	})
	h.ad.pollFn = func(string, string, string) (RunStatus, error) { return RunStatus{}, ErrTargetMissing }
	mustTick(t, h)
	js := h.state(t)
	if js.FailStreak != 5 || js.PausedBy != PausedByFailStreak {
		t.Fatalf("fail streak = %d paused_by = %q", js.FailStreak, js.PausedBy)
	}
}

func TestTickSkipsBrokenDefinition(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{LastSlot: baseNow.Add(-time.Hour)})
	if err := os.WriteFile(filepath.Join(h.dir, "broken.toml"), []byte("not = [valid"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustTick(t, h)
	if len(h.ad.creates) != 1 {
		t.Fatalf("valid job not dispatched")
	}
	if _, err := os.Stat(filepath.Join(h.dir, "broken.toml")); err != nil {
		t.Fatalf("broken file removed: %v", err)
	}
}

func TestTickCancelsRunWhenFileRemoved(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{ActiveRun: pendingRun(baseNow.Add(-time.Minute))})
	if err := os.Remove(filepath.Join(h.dir, "job.toml")); err != nil {
		t.Fatal(err)
	}
	mustTick(t, h)
	js := h.state(t)
	if js.ActiveRun != nil || js.Runs[0].Status != StatusCancelled {
		t.Fatalf("runs = %+v", js.Runs)
	}
}

func TestOnChangeFiresForStateTransitions(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{LastSlot: baseNow.Add(-time.Hour)})
	var mu sync.Mutex
	var reasons []string
	h.loop.SetOnChange(func(_ string, reason string) {
		mu.Lock()
		reasons = append(reasons, reason)
		mu.Unlock()
	})
	mustTick(t, h)
	mu.Lock()
	defer mu.Unlock()
	if len(reasons) == 0 {
		t.Fatal("onChange never fired")
	}
}

func (h *harness) stateFor(t *testing.T, id string) *JobState {
	t.Helper()
	st, err := h.store.Load()
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	return st.Jobs[id]
}
