package schedule

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
)

var baseNow = time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)

type fakeAdapter struct {
	mu          sync.Mutex
	now         time.Time
	targets     map[string]Target
	projects    map[string]appwire.SessionCallerScope
	projectErr  map[string]error
	manager     string
	readErr     error
	readFn      func(ref string) (Target, error)
	lookupFn    func(ref string, mutationIDs []string) (TurnResult, bool, error)
	launchFn    func(key string) (LaunchResult, string, error)
	createFn    func(LaunchInput) (LaunchResult, error)
	startFn     func(TurnInput) (TurnResult, error)
	interruptFn func(ref, instanceID, mutationID string) error
	pollFn      func(ref, sessionID, turnID string) (RunStatus, error)
	pollCtxFn   func(ctx context.Context, ref, sessionID, turnID string) (RunStatus, error)
	creates     []LaunchInput
	starts      []TurnInput
	interrupts  []string
	polls       int
}

func (a *fakeAdapter) TargetProject(_ context.Context, ref, cwd string) (appwire.SessionCallerScope, bool, error) {
	if ref == "" {
		ref = cwd
	}
	return a.projects[ref], ref == a.manager, a.projectErr[ref]
}

func (a *fakeAdapter) Now() time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.now
}

func (a *fakeAdapter) ReadTarget(_ context.Context, ref string, _ bool) (Target, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.readErr != nil {
		return Target{}, a.readErr
	}
	if a.readFn != nil {
		return a.readFn(ref)
	}
	target, ok := a.targets[ref]
	if !ok {
		return Target{}, ErrTargetMissing
	}
	return target, nil
}

func (a *fakeAdapter) LookupLaunch(key string) (LaunchResult, string, error) {
	if a.launchFn != nil {
		return a.launchFn(key)
	}
	return LaunchResult{}, "", nil
}

func (a *fakeAdapter) LookupAcceptedStart(_ context.Context, ref string, mutationIDs []string) (TurnResult, bool, error) {
	a.mu.Lock()
	fn := a.lookupFn
	a.mu.Unlock()
	if fn != nil {
		return fn(ref, mutationIDs)
	}
	return TurnResult{}, false, nil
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

func (a *fakeAdapter) PollTurn(ctx context.Context, ref, sessionID, turnID string) (RunStatus, error) {
	a.mu.Lock()
	a.polls++
	ctxFn := a.pollCtxFn
	fn := a.pollFn
	a.mu.Unlock()
	if ctxFn != nil {
		return ctxFn(ctx, ref, sessionID, turnID)
	}
	if fn != nil {
		return fn(ref, sessionID, turnID)
	}
	return RunStatus{Status: appwire.TurnStatusCompleted}, nil
}

func (a *fakeAdapter) Interrupt(_ context.Context, ref, instanceID, mutationID string) error {
	a.mu.Lock()
	a.interrupts = append(a.interrupts, mutationID)
	fn := a.interruptFn
	a.mu.Unlock()
	if fn != nil {
		return fn(ref, instanceID, mutationID)
	}
	return nil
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
		RunID: "run_running", Slot: slot, Status: StatusRunning,
		Ref: "local:s1", SessionID: "s1", InstanceID: "i1", TurnID: "t1",
		StartedAt: startedAt,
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
	defPath := filepath.Join(dir, def.ID+".toml")
	if err := writeDefinitionFile(defPath, def); err != nil {
		t.Fatalf("write definition: %v", err)
	}
	mtime := def.CreatedAt
	if mtime.IsZero() {
		mtime = baseNow.Add(-48 * time.Hour)
	}
	_ = os.Chtimes(defPath, mtime, mtime)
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

func (h *harness) rewriteDefinition(t *testing.T, def Definition, editTime time.Time) {
	t.Helper()
	defPath := filepath.Join(h.dir, def.ID+".toml")
	if err := writeDefinitionFile(defPath, def); err != nil {
		t.Fatalf("rewrite definition: %v", err)
	}
	if err := os.Chtimes(defPath, editTime, editTime); err != nil {
		t.Fatalf("set definition mtime: %v", err)
	}
}

func hasNoticeForTest(notices []Notice, kind, reason string) bool {
	for _, notice := range notices {
		if notice.Kind == kind && (reason == "" || notice.Reason == reason) {
			return true
		}
	}
	return false
}

func hasNoticeForSlot(notices []Notice, kind string, slot time.Time) bool {
	for _, notice := range notices {
		if notice.Kind == kind && notice.Slot.Equal(slot) {
			return true
		}
	}
	return false
}

func countNotices(notices []Notice, kind string) int {
	count := 0
	for _, notice := range notices {
		if notice.Kind == kind {
			count++
		}
	}
	return count
}

func mustTick(t *testing.T, h *harness) {
	t.Helper()
	if err := h.loop.Tick(h.ctx); err != nil {
		t.Fatalf("tick: %v", err)
	}
}

func projectJob(t *testing.T, session string, state *JobState) (*Service, *harness) {
	t.Helper()
	def := testDef("scoped")
	svc, h := newService(t, &def, state)
	h.ad.projects = map[string]appwire.SessionCallerScope{"/tmp": projectA, "local:s1": projectA, "remote:old": projectA}
	h.ad.setNow(baseNow.Add(-time.Hour))
	in := validInput()
	in.Session, in.Cron = session, def.Cron
	if err := svc.Update(WithProject(h.ctx, projectA), h.id, in); err != nil {
		t.Fatal(err)
	}
	h.ad.setNow(baseNow)
	h.loop = NewLoop(h.dir, h.store, h.ad)
	return NewService(h.dir, h.store, h.loop), h
}

func TestProjectLaunchRequiresCurrentDirectoryAfterReset(t *testing.T) {
	for _, mode := range []string{SessionFresh, SessionSticky} {
		t.Run(mode, func(t *testing.T) {
			svc, h := projectJob(t, mode, &JobState{TargetSession: "remote:old"})
			if err := h.store.Save(emptyState()); err != nil {
				t.Fatal(err)
			}
			h.ad.projects["/tmp"] = projectB
			if _, err := svc.RunNow(h.ctx, h.id); err == nil {
				t.Fatal("manual run widened definition")
			}
			mustTick(t, h)
			if js := h.state(t); len(h.ad.creates) != 0 || js == nil || js.Pending != nil || !hasNoticeForTest(js.Notices, NoticeKindBlocked, "") {
				t.Fatalf("foreign launch = %+v, state = %+v", h.ad.creates, js)
			}
			h.ad.projects["/tmp"] = projectA
			h.ad.setNow(baseNow.Add(time.Hour))
			mustTick(t, h)
			if len(h.ad.creates) != 1 || h.state(t).ActiveRun == nil {
				t.Fatalf("recovered launch = %+v", h.ad.creates)
			}
		})
	}
}

func TestProjectStickyWaitsForEvidenceAndOnlyReplacesDeletedTarget(t *testing.T) {
	for _, outcome := range []string{"missing", "restored", "foreign", "manager"} {
		t.Run(outcome, func(t *testing.T) {
			svc, h := projectJob(t, SessionSticky, &JobState{TargetSession: "remote:old"})
			h.ad.projectErr = map[string]error{"remote:old": context.DeadlineExceeded}
			if _, err := svc.RunNow(h.ctx, h.id); err == nil || h.state(t).Pending != nil {
				t.Fatalf("manual uncertain target: %v", err)
			}
			mustTick(t, h)
			if js := h.state(t); js.Pending == nil || js.Pending.Ref != "remote:old" || len(h.ad.starts)+len(h.ad.creates) != 0 {
				t.Fatalf("uncertain target: %+v", js)
			}
			delete(h.ad.projectErr, "remote:old")
			h.ad.targets["remote:old"] = Target{Exists: true}
			switch outcome {
			case "missing":
				h.ad.projectErr["remote:old"] = ErrTargetMissing
				delete(h.ad.targets, "remote:old")
			case "foreign":
				h.ad.projects["remote:old"] = projectB
			case "manager":
				h.ad.manager = "remote:old"
			}
			h.ad.setNow(baseNow.Add(time.Minute))
			mustTick(t, h)
			js := h.state(t)
			if js.Pending != nil || (len(h.ad.creates) == 1) != (outcome == "missing") || (len(h.ad.starts) == 1) != (outcome == "restored") || js.ActiveRun == nil && !hasNoticeForTest(js.Notices, NoticeKindBlocked, "") {
				t.Fatalf("retry: starts=%+v creates=%+v state=%+v", h.ad.starts, h.ad.creates, js)
			}
		})
	}
}

func TestProjectChangeBeforeInputOrInterrupt(t *testing.T) {
	for _, active := range []bool{false, true} {
		_, h := projectJob(t, "remote:old", nil)
		h.ad.readFn = func(ref string) (Target, error) {
			h.ad.projects[ref] = projectB
			return Target{Exists: true, ActiveTurn: active, ActiveTurnID: "other"}, nil
		}
		mustTick(t, h)
		if js := h.state(t); len(h.ad.starts)+len(h.ad.interrupts) != 0 || js.Pending != nil || !hasNoticeForTest(js.Notices, NoticeKindBlocked, "") {
			t.Fatalf("active=%t starts=%+v interrupts=%+v state=%+v", active, h.ad.starts, h.ad.interrupts, js)
		}
	}
}

func TestProjectManualRunKeepsRestrictionAfterOperatorRetarget(t *testing.T) {
	def := testDef("operator")
	svc, h := newService(t, &def, nil)
	h.ad.projects = map[string]appwire.SessionCallerScope{"/tmp": projectA, "local:s1": projectA}
	if _, err := svc.RunNow(WithProject(h.ctx, projectA), h.id); err != nil {
		t.Fatal(err)
	}
	h.ad.projects["/tmp"], h.ad.projects["local:s1"] = projectB, projectB
	if _, err := svc.Get(WithProject(h.ctx, projectB), h.id); err != nil {
		t.Fatalf("manual run rewrote operator definition: %v", err)
	}
	in := validInput()
	in.Session = SessionFresh
	if err := svc.Update(h.ctx, h.id, in); err != nil {
		t.Fatal(err)
	}
	h.ad.targets["local:s1"] = Target{Exists: true, ActiveTurnID: "t1", InstanceID: "i1"}
	if err := svc.Delete(h.ctx, h.id); err != nil {
		t.Fatal(err)
	}
	if len(h.ad.interrupts) != 0 {
		t.Fatalf("interrupted retargeted manual run: %+v", h.ad.interrupts)
	}
}

func projectPendingStart(t *testing.T) (*Service, *harness) {
	t.Helper()
	svc, h := projectJob(t, "remote:old", nil)
	h.ad.targets["remote:old"] = Target{Exists: true, InstanceID: "i1"}
	h.ad.startFn = func(TurnInput) (TurnResult, error) { return TurnResult{}, context.DeadlineExceeded }
	mustTick(t, h)
	first := h.state(t).Pending
	if first == nil || len(h.ad.starts) != 1 || first.StartMutationID != h.ad.starts[0].ClientMutationID || first.StartMutationID == "" {
		t.Fatalf("lost response: %+v", first)
	}
	return svc, h
}

func TestProjectPendingStartDoesNotFollowClear(t *testing.T) {
	for _, active := range []bool{false, true} {
		t.Run(fmt.Sprintf("replacement_active=%t", active), func(t *testing.T) {
			_, h := projectPendingStart(t)
			h.loop = NewLoop(h.dir, h.store, h.ad)
			target := Target{Exists: true, InstanceID: "replacement", ActiveTurn: active}
			if active {
				target.ActiveTurnID = "unrelated"
			}
			h.ad.targets["remote:old"] = target
			h.ad.startFn = nil
			mustTick(t, h)
			js := h.state(t)
			if len(h.ad.starts) != 1 || len(h.ad.interrupts) != 0 || js.Pending != nil || js.ActiveRun != nil || len(js.Runs) != 1 || js.Runs[0].Status != StatusInterrupted {
				t.Fatalf("after Clear: starts=%+v interrupts=%v state=%+v", h.ad.starts, h.ad.interrupts, js)
			}
		})
	}
}

func TestProjectManualLostReplyTracksOriginalTurn(t *testing.T) {
	def := testDef("operator")
	def.Session, def.Enabled = "remote:old", false
	last := baseNow.Add(-time.Hour)
	svc, h := newService(t, &def, &JobState{LastSlot: last})
	ctx := WithProject(h.ctx, projectA)
	h.ad.projects = map[string]appwire.SessionCallerScope{def.Session: projectA}
	h.ad.targets[def.Session] = Target{Exists: true, InstanceID: "i1"}
	h.ad.startFn = func(in TurnInput) (TurnResult, error) {
		if p := h.state(t).Pending; p == nil || p.StartMutationID != in.ClientMutationID || p.Ref != in.Ref || p.Project == nil || *p.Project != projectA {
			t.Errorf("start not recoverable before dispatch: %+v", p)
		}
		return TurnResult{}, context.DeadlineExceeded
	}
	if _, err := svc.RunNow(ctx, h.id); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RunNow: %v", err)
	}
	h.loop = NewLoop(h.dir, h.store, h.ad)
	if _, err := h.loop.RunNow(ctx, h.id); !errors.Is(err, ErrTargetBusy) || len(h.ad.starts) != 1 {
		t.Fatalf("repeat: err=%v starts=%+v", err, h.ad.starts)
	}
	h.ad.lookupFn = func(ref string, ids []string) (TurnResult, bool, error) {
		return TurnResult{TurnID: "accepted", InstanceID: "i1"}, ref == def.Session && slices.Equal(ids, []string{h.ad.starts[0].ClientMutationID}), nil
	}
	h.ad.targets[def.Session] = Target{Exists: true, InstanceID: "i1", ActiveTurnID: "accepted"}
	h.ad.pollFn = func(_, _, _ string) (RunStatus, error) { return RunStatus{Status: StatusRunning}, nil }
	h.ad.setNow(baseNow.Add(time.Minute))
	mustTick(t, h)
	if r := h.state(t).ActiveRun; r == nil || !r.Manual || r.TurnID != "accepted" || !r.StartedAt.Equal(baseNow) || r.Project == nil || *r.Project != projectA {
		t.Fatalf("manual recovery: %+v", r)
	}
	h.ad.setNow(baseNow.Add(def.MaxRun))
	mustTick(t, h)
	js := h.state(t)
	if len(h.ad.interrupts) != 1 || len(h.ad.starts) != 1 || js.Pending != nil || js.ActiveRun != nil || !js.LastSlot.Equal(last) || len(js.Notices) != 0 || len(js.Runs) != 1 || !js.Runs[0].Manual || js.Runs[0].Status != StatusInterrupted {
		t.Fatalf("manual timeout: interrupts=%v state=%+v", h.ad.interrupts, js)
	}
}

func TestRunNowUnconfirmedReceiptBlocksOverlappingSlot(t *testing.T) {
	def := testDef("operator")
	def.Session, def.Cron, def.Grace = "remote:old", "* * * * *", time.Minute
	svc, h := newService(t, &def, &JobState{LastSlot: baseNow})
	h.ad.targets[def.Session] = Target{Exists: true, InstanceID: "i1"}
	h.ad.startFn = func(TurnInput) (TurnResult, error) { return TurnResult{}, context.DeadlineExceeded }
	if _, err := svc.RunNow(h.ctx, h.id); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RunNow: %v", err)
	}
	h.ad.lookupFn = func(string, []string) (TurnResult, bool, error) { return TurnResult{}, false, context.DeadlineExceeded }
	slot := baseNow.Add(2 * time.Minute)
	h.ad.setNow(slot)
	mustTick(t, h)
	js := h.state(t)
	if js.Pending == nil || !js.Pending.Manual || !js.LastSlot.Equal(slot) || len(js.Runs) != 1 || js.Runs[0].Reason != ReasonOverlapSkip || len(js.Notices) != 1 || !hasNoticeForSlot(js.Notices, NoticeKindBlocked, slot) {
		t.Fatalf("during lookup outage: %+v", js)
	}
	h.ad.lookupFn = nil
	mustTick(t, h)
	if js := h.state(t); js.Pending != nil || js.ActiveRun != nil || len(h.ad.starts) != 1 || len(js.Runs) != 1 || len(js.Notices) != 1 {
		t.Fatalf("after confirmed absence: starts=%+v state=%+v", h.ad.starts, js)
	}
}

func TestRunNowRecoveredLaunchDoesNotBindEditedDisabledJob(t *testing.T) {
	def := testDef("operator")
	def.Session = SessionFresh
	svc, h := newService(t, &def, nil)
	h.ad.createFn = func(LaunchInput) (LaunchResult, error) { return LaunchResult{}, context.DeadlineExceeded }
	if _, err := svc.RunNow(h.ctx, h.id); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RunNow: %v", err)
	}
	def.Session, def.Enabled, def.CWD = SessionSticky, false, "/tmp/new"
	h.rewriteDefinition(t, def, baseNow.Add(time.Second))
	h.ad.launchFn = func(string) (LaunchResult, string, error) {
		return LaunchResult{Ref: "local:old", TurnID: "accepted"}, "initial", nil
	}
	h.ad.setNow(baseNow.Add(2 * time.Second))
	mustTick(t, h)
	if js := h.state(t); js.ActiveRun == nil || js.ActiveRun.Ref != "local:old" || js.TargetSession != "" || js.Pending != nil {
		t.Fatalf("after disabled edit: %+v", js)
	}
}

func TestProjectManualStickyLaunchRecoversInitialMutation(t *testing.T) {
	def := testDef("sticky")
	def.Enabled = false
	svc, h := newService(t, &def, &JobState{TargetSession: "local:old"})
	ctx := WithProject(h.ctx, projectA)
	h.ad.projects = map[string]appwire.SessionCallerScope{def.CWD: projectA, "local:old": projectA, "local:new": projectB}
	h.ad.targets["local:old"] = Target{Exists: true, InstanceID: "old"}
	h.ad.startFn = func(TurnInput) (TurnResult, error) { return TurnResult{}, ErrTargetMissing }
	h.ad.createFn = func(in LaunchInput) (LaunchResult, error) {
		p := h.state(t).Pending
		if p == nil || p.Ref != "" || p.CWD != def.CWD || p.StartMutationID != in.ClientMutationID || !p.Manual {
			t.Errorf("before replacement launch: %+v", p)
		}
		return LaunchResult{}, context.DeadlineExceeded
	}
	if _, err := svc.RunNow(ctx, h.id); !errors.Is(err, context.DeadlineExceeded) || len(h.ad.creates) != 1 {
		t.Fatalf("RunNow: err=%v creates=%v", err, h.ad.creates)
	}
	launch := func(key string) (LaunchResult, string, error) {
		if key != h.ad.creates[0].ClientMutationID {
			t.Fatalf("unexpected creation key %q", key)
		}
		return LaunchResult{Ref: "local:new", SessionID: "new", InstanceID: "i2"}, "initial", nil
	}
	h.ad.launchFn = launch
	if view, err := svc.Get(ctx, h.id); err != nil || view.Pending != nil {
		t.Errorf("scoped get exposed foreign pending launch: %+v, %v", view, err)
	}
	if views, _, err := svc.ListWithWarnings(ctx); err != nil || len(views) != 1 || views[0].Pending != nil {
		t.Errorf("scoped list exposed foreign pending launch: %+v, %v", views, err)
	}
	if view, err := svc.Get(h.ctx, h.id); err != nil || view.Pending == nil {
		t.Errorf("operator lost pending launch: %+v, %v", view, err)
	}
	if err := svc.Update(ctx, h.id, validInput()); !errors.Is(err, ErrNotFound) {
		t.Errorf("scoped update over foreign pending launch: %v", err)
	}
	if err := svc.SetEnabled(ctx, h.id, true); !errors.Is(err, ErrNotFound) {
		t.Errorf("scoped set enabled over foreign pending launch: %v", err)
	}
	if _, err := svc.RunNow(ctx, h.id); !errors.Is(err, ErrNotFound) {
		t.Errorf("scoped run now over foreign pending launch: %v", err)
	}
	h.ad.launchFn = func(string) (LaunchResult, string, error) {
		return LaunchResult{}, "", errors.New("creation unavailable")
	}
	if view, err := svc.Get(ctx, h.id); err != nil || view.Pending != nil {
		t.Errorf("scoped get exposed unconfirmed pending launch: %+v, %v", view, err)
	}
	if err := svc.Update(ctx, h.id, validInput()); !errors.Is(err, ErrNotFound) {
		t.Errorf("scoped update over unconfirmed pending launch: %v", err)
	}
	h.ad.launchFn = launch
	h.ad.lookupFn = func(ref string, ids []string) (TurnResult, bool, error) {
		if h.ad.projects[ref] != projectA || ref != "local:new" || !slices.Equal(ids, []string{"initial"}) {
			t.Fatalf("unauthorized or misdirected lookup: ref=%s ids=%v", ref, ids)
		}
		return TurnResult{TurnID: "accepted"}, true, nil
	}
	if err := svc.Delete(ctx, h.id); !errors.Is(err, ErrNotFound) || h.state(t) == nil || h.state(t).Pending == nil {
		t.Fatalf("unconfirmed delete: err=%v state=%+v", err, h.state(t))
	}
	h.ad.projects["local:new"] = projectA
	h.loop = NewLoop(h.dir, h.store, h.ad)
	mustTick(t, h)
	js := h.state(t)
	if js.ActiveRun == nil || js.ActiveRun.TurnID != "accepted" || !js.ActiveRun.Manual || js.ActiveRun.InstanceID != "i2" || js.TargetSession != "local:new" || js.Pending != nil || len(h.ad.creates) != 1 || len(h.ad.starts) != 1 {
		t.Fatalf("recovered launch: %+v", js)
	}
}

func TestProjectDeleteAfterLostStart(t *testing.T) {
	for _, path := range []string{"operator", "disable", "hand_disabled"} {
		t.Run(path, func(t *testing.T) {
			def := testDef("operator")
			def.Session = "remote:old"
			if path != "operator" {
				def.Project = &projectA
			}
			svc, h := newService(t, &def, nil)
			h.ad.projects = map[string]appwire.SessionCallerScope{def.Session: projectA}
			h.ad.targets[def.Session] = Target{Exists: true, InstanceID: "i1"}
			h.ad.startFn = func(TurnInput) (TurnResult, error) { return TurnResult{}, context.DeadlineExceeded }
			mustTick(t, h)
			if len(h.ad.starts) != 1 {
				t.Fatalf("starts=%+v", h.ad.starts)
			}
			ctx := WithProject(h.ctx, projectA)
			h.ad.lookupFn = func(string, []string) (TurnResult, bool, error) { return TurnResult{}, false, context.DeadlineExceeded }
			switch path {
			case "disable":
				if err := svc.SetEnabled(ctx, h.id, false); err != nil {
					t.Fatal(err)
				}
			case "hand_disabled":
				def.Enabled = false
				h.rewriteDefinition(t, def, baseNow)
			}
			if path != "operator" {
				mustTick(t, h)
				if js := h.state(t); js.Pending == nil || len(js.Runs) != 0 || len(h.ad.interrupts) != 0 {
					t.Fatalf("disabled before receipt: %+v", js)
				}
			}
			h.ad.lookupFn = func(ref string, ids []string) (TurnResult, bool, error) {
				return TurnResult{TurnID: "accepted", InstanceID: "i1"}, ref == def.Session && slices.Contains(ids, h.ad.starts[0].ClientMutationID), nil
			}
			h.ad.targets[def.Session] = Target{Exists: true, InstanceID: "i1", ActiveTurnID: "accepted"}
			if path != "operator" {
				mustTick(t, h)
				if js := h.state(t); js.ActiveRun == nil || js.ActiveRun.TurnID != "accepted" || len(h.ad.interrupts) != 0 {
					t.Fatalf("disabled after receipt: %+v", js)
				}
			}
			if err := svc.Delete(ctx, h.id); err != nil || len(h.ad.interrupts) != 1 || len(h.ad.starts) != 1 || h.state(t) != nil {
				t.Fatalf("delete: err=%v interrupts=%v starts=%v state=%+v", err, h.ad.interrupts, h.ad.starts, h.state(t))
			}
		})
	}
}

func TestProjectPendingReceiptSurvivesRetargetAndEvidenceLoss(t *testing.T) {
	svc, h := projectPendingStart(t)
	first := h.state(t).Pending
	in := validInput()
	in.Session, in.Prompt = SessionFresh, "another prompt"
	if err := svc.Update(h.ctx, h.id, in); err != nil {
		t.Fatal(err)
	}
	delete(h.ad.projects, "remote:old")
	lookups := 0
	h.ad.lookupFn = func(ref string, ids []string) (TurnResult, bool, error) {
		lookups++
		if ref != first.Ref || !slices.Contains(ids, first.StartMutationID) {
			t.Fatalf("lookup = %q %v", ref, ids)
		}
		if lookups == 1 {
			return TurnResult{}, false, context.DeadlineExceeded
		}
		return TurnResult{TurnID: "accepted", InstanceID: "i1"}, true, nil
	}
	mustTick(t, h)
	if lookups != 0 || h.state(t).Pending == nil {
		t.Fatalf("unverified lookup: %d", lookups)
	}
	h.ad.projects["remote:old"] = projectA
	mustTick(t, h)
	mustTick(t, h)
	if run := h.state(t).ActiveRun; run == nil || run.Ref != first.Ref || run.TurnID != "accepted" || len(h.ad.starts) != 1 || len(h.ad.creates) != 0 {
		t.Fatalf("adoption=%+v, starts=%+v", run, h.ad.starts)
	}
	h.ad.projects["remote:old"] = projectB
	h.ad.targets["remote:old"] = Target{Exists: true, ActiveTurnID: "accepted", InstanceID: "i1"}
	h.ad.pollFn = func(_, _, _ string) (RunStatus, error) { return RunStatus{Status: StatusRunning}, nil }
	h.ad.setNow(baseNow.Add(time.Hour))
	mustTick(t, h)
	if js := h.state(t); len(h.ad.interrupts) != 0 || js.ActiveRun != nil || !hasNoticeForTest(js.Notices, NoticeKindBlocked, "") {
		t.Fatalf("retargeted active run: %+v, interrupts=%v", js, h.ad.interrupts)
	}
}

func TestProjectRetryAdoptsAnAlreadyIdleTurn(t *testing.T) {
	_, h := projectPendingStart(t)
	h.ad.lookupFn = func(ref string, ids []string) (TurnResult, bool, error) {
		first := h.ad.starts[0]
		return TurnResult{TurnID: "accepted"}, ref == first.Ref && slices.Contains(ids, first.ClientMutationID), nil
	}
	mustTick(t, h)
	if js := h.state(t); len(h.ad.starts) != 1 || js.ActiveRun == nil || js.ActiveRun.TurnID != "accepted" {
		t.Fatalf("starts = %+v, state = %+v", h.ad.starts, js)
	}
}

func TestProjectDeleteReconcilesPendingStart(t *testing.T) {
	for _, scoped := range []bool{true, false} {
		t.Run(fmt.Sprintf("project_caller=%t", scoped), func(t *testing.T) {
			svc, h := projectPendingStart(t)
			first := h.ad.starts[0]
			in := validInput()
			in.Session = SessionFresh
			if err := svc.Update(h.ctx, h.id, in); err != nil {
				t.Fatal(err)
			}
			ctx := h.ctx
			if scoped {
				ctx = WithProject(ctx, projectA)
			}
			h.ad.lookupFn = func(string, []string) (TurnResult, bool, error) {
				return TurnResult{}, false, context.DeadlineExceeded
			}
			err := svc.Delete(ctx, h.id)
			if js := h.state(t); err == nil || js == nil || js.Pending == nil || js.Pending.StartMutationID != first.ClientMutationID {
				t.Fatalf("unresolved delete: err=%v, state=%+v", err, js)
			}
			if _, err := svc.Get(h.ctx, h.id); (err == nil) != scoped {
				t.Fatalf("definition after refusal: %v", err)
			}
			h.ad.lookupFn = func(ref string, ids []string) (TurnResult, bool, error) {
				return TurnResult{TurnID: "accepted", InstanceID: "i1"}, ref == first.Ref && slices.Contains(ids, first.ClientMutationID), nil
			}
			h.ad.targets[first.Ref] = Target{Exists: true, InstanceID: "i1", ActiveTurnID: "accepted"}
			if scoped {
				if err := svc.Delete(ctx, h.id); err != nil || h.state(t) != nil {
					t.Fatalf("delete after receipt recovery: %v", err)
				}
			} else {
				mustTick(t, h)
				if js := h.state(t); js.Pending != nil || js.ActiveRun != nil || len(js.Runs) != 1 || js.Runs[0].Status != StatusCancelled {
					t.Fatalf("orphan cancellation: %+v", js)
				}
			}
			if len(h.ad.starts) != 1 || len(h.ad.interrupts) != 1 || len(h.ad.creates) != 0 {
				t.Fatalf("starts=%v interrupts=%v creates=%v", h.ad.starts, h.ad.interrupts, h.ad.creates)
			}
		})
	}
}

func TestProjectOrphanChecksPendingTargetBeforeReceipt(t *testing.T) {
	_, h := projectPendingStart(t)
	if err := os.Remove(filepath.Join(h.dir, h.id+".toml")); err != nil {
		t.Fatal(err)
	}
	ref := h.ad.starts[0].Ref
	delete(h.ad.projects, ref)
	h.ad.lookupFn = func(string, []string) (TurnResult, bool, error) {
		t.Fatal("queried a receipt without confirming the target project")
		return TurnResult{}, false, nil
	}
	if err := h.loop.Tick(h.ctx); !errors.Is(err, errProjectUnknown) || h.state(t).Pending == nil {
		t.Fatalf("unverified orphan: err=%v, state=%+v", err, h.state(t))
	}
	h.ad.projects[ref] = projectB
	mustTick(t, h)
	if js := h.state(t); js.Pending != nil || !hasNoticeForTest(js.Notices, NoticeKindBlocked, ReasonProjectMismatch) || len(h.ad.interrupts) != 0 {
		t.Fatalf("orphan after project change: state=%+v, interrupts=%v", js, h.ad.interrupts)
	}
}

func TestProjectQueuedAskSurvivesUncertainPreStartCheck(t *testing.T) {
	_, h := projectJob(t, "remote:old", nil)
	h.ad.targets["remote:old"] = Target{Exists: true, AwaitingHuman: true}
	mustTick(t, h)
	h.ad.readFn = func(ref string) (Target, error) {
		delete(h.ad.projects, ref)
		return Target{Exists: true}, nil
	}
	mustTick(t, h)
	if pending := h.state(t).Pending; pending == nil || pending.Reason != ReasonQueuedBehindAsk {
		t.Errorf("pending after lost evidence = %+v", pending)
	}
	h.ad.readFn = nil
	h.ad.projects["remote:old"] = projectA
	h.ad.targets["remote:old"] = Target{Exists: true, ActiveTurn: true, ActiveTurnID: "answer"}
	mustTick(t, h)
	if len(h.ad.interrupts)+len(h.ad.starts) != 0 {
		t.Fatalf("answer turn: interrupts=%v starts=%v", h.ad.interrupts, h.ad.starts)
	}
	h.ad.targets["remote:old"] = Target{Exists: true}
	mustTick(t, h)
	if js := h.state(t); len(h.ad.starts) != 1 || !hasNoticeForTest(js.Notices, NoticeKindDelivered, ReasonQueuedBehindAsk) {
		t.Fatalf("starts=%v notices=%+v", h.ad.starts, js.Notices)
	}
}

func TestProjectDeleteRechecksImmediatelyBeforeInterrupt(t *testing.T) {
	svc, h := projectJob(t, "remote:old", nil)
	h.ad.targets["remote:old"] = Target{Exists: true}
	mustTick(t, h)
	h.ad.readFn = func(ref string) (Target, error) {
		h.ad.projects[ref] = projectB
		return Target{Exists: true, ActiveTurnID: "t1", InstanceID: "i1"}, nil
	}
	if err := svc.Delete(WithProject(h.ctx, projectA), h.id); err == nil {
		t.Fatal("deleted despite membership loss")
	}
	view, err := svc.Get(h.ctx, h.id)
	if err != nil || view.ActiveRun == nil || len(h.ad.interrupts) != 0 {
		t.Fatalf("work after refusal = %+v, %v, interrupts = %v", view, err, h.ad.interrupts)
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

func TestTickBusyTargetQueuesPendingAndRetries(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{LastSlot: baseNow.Add(-time.Hour), TargetSession: "local:s1"})
	h.ad.targets["local:s1"] = Target{Exists: true, Busy: true}
	mustTick(t, h)
	js := h.state(t)
	if js.ActiveRun != nil {
		t.Fatalf("active run = %+v, want nil", js.ActiveRun)
	}
	if js.Pending == nil || js.Pending.Reason != ReasonTargetBusy {
		t.Fatalf("pending = %+v, want %s", js.Pending, ReasonTargetBusy)
	}
	if len(js.Runs) != 0 {
		t.Fatalf("runs = %+v, want none while pending", js.Runs)
	}
	if !js.LastSlot.Equal(baseNow.Add(-time.Hour)) {
		t.Fatalf("last slot = %v, want unchanged while pending", js.LastSlot)
	}
	if len(h.ad.starts)+len(h.ad.creates) != 0 {
		t.Fatalf("busy target must not be started")
	}

	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1"}
	mustTick(t, h)
	js = h.state(t)
	if js.Pending != nil || js.ActiveRun == nil || len(h.ad.starts) != 1 {
		t.Fatalf("state after target freed = %+v starts=%d, want delivered active run", js, len(h.ad.starts))
	}
	if !js.LastSlot.Equal(baseNow) || !hasNoticeForTest(js.Notices, NoticeKindDelivered, "") {
		t.Fatalf("last slot/notices = %v %+v, want advanced slot and delivered notice", js.LastSlot, js.Notices)
	}
}

func TestTickTargetBusyRefusalQueuesPendingAndRetries(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{LastSlot: baseNow.Add(-time.Hour), TargetSession: "local:s1"})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1"}
	h.ad.startFn = func(TurnInput) (TurnResult, error) { return TurnResult{}, ErrTargetBusy }
	mustTick(t, h)
	js := h.state(t)
	if js.ActiveRun != nil || js.Pending == nil || js.Pending.Reason != ReasonTargetBusy || len(js.Runs) != 0 {
		t.Fatalf("state = %+v, want pending %s and no terminal run", js, ReasonTargetBusy)
	}
	if !js.LastSlot.Equal(baseNow.Add(-time.Hour)) {
		t.Fatalf("last slot = %v, want unchanged while pending", js.LastSlot)
	}

	h.ad.startFn = nil
	mustTick(t, h)
	js = h.state(t)
	if js.Pending != nil || js.ActiveRun == nil || len(js.Runs) != 0 {
		t.Fatalf("state after retry accepted = %+v, want active run", js)
	}
	if !hasNoticeForTest(js.Notices, NoticeKindDelivered, "") {
		t.Fatalf("notices = %+v, want delivered", js.Notices)
	}
}

func TestTickPendingAskQueuesWithoutClearingOrInterrupting(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{LastSlot: baseNow.Add(-time.Hour), TargetSession: "local:s1"})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", Busy: true, AwaitingHuman: true}
	mustTick(t, h)
	js := h.state(t)
	if js.Pending == nil || js.Pending.Reason != ReasonQueuedBehindAsk {
		t.Fatalf("pending = %+v, want %s", js.Pending, ReasonQueuedBehindAsk)
	}
	if len(h.ad.starts) != 0 || len(h.ad.interrupts) != 0 || len(h.ad.creates) != 0 {
		t.Fatalf("awaiting-human target must not be started or interrupted: starts=%d interrupts=%d creates=%d", len(h.ad.starts), len(h.ad.interrupts), len(h.ad.creates))
	}
	if !hasNoticeForTest(js.Notices, NoticeKindQueuedBehindAsk, "") {
		t.Fatalf("notices = %+v, want queued_behind_ask", js.Notices)
	}

	mustTick(t, h)
	js = h.state(t)
	if countNotices(js.Notices, NoticeKindQueuedBehindAsk) != 1 || len(h.ad.starts) != 0 {
		t.Fatalf("second tick notices = %+v starts=%d, want single queued notice and no start", js.Notices, len(h.ad.starts))
	}

	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1"}
	mustTick(t, h)
	js = h.state(t)
	if js.Pending != nil || js.ActiveRun == nil || len(h.ad.starts) != 1 {
		t.Fatalf("state after ask cleared = %+v starts=%d, want delivered run", js, len(h.ad.starts))
	}
	if !hasNoticeForTest(js.Notices, NoticeKindDelivered, ReasonQueuedBehindAsk) ||
		!hasNoticeForTest(js.Notices, NoticeKindQueuedBehindAsk, "") {
		t.Fatalf("notices = %+v, want queued and delivered-after-ask", js.Notices)
	}
}

func TestTickQueuedBehindAskWaitsThroughAnswerProcessingAndTransientBlocks(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{LastSlot: baseNow.Add(-time.Hour), TargetSession: "local:s1"})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", Busy: true, AwaitingHuman: true}
	mustTick(t, h)

	// The human answered; the daemon is still running the answer turn.
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", Busy: true, ActiveTurn: true, ActiveTurnID: "turn-answer"}
	h.ad.setNow(baseNow.Add(5 * time.Second))
	mustTick(t, h)
	js := h.state(t)
	if js.Pending == nil || js.Pending.Reason != ReasonQueuedBehindAsk {
		t.Fatalf("pending = %+v, want %s while answer turn runs", js.Pending, ReasonQueuedBehindAsk)
	}
	if len(h.ad.interrupts) != 0 || len(h.ad.starts) != 0 {
		t.Fatalf("queued attempt interrupted answer turn: interrupts=%d starts=%d", len(h.ad.interrupts), len(h.ad.starts))
	}
	if countNotices(js.Notices, NoticeKindQueuedBehindAsk) != 1 {
		t.Fatalf("notices = %+v, want one queued notice", js.Notices)
	}

	// A transient read error keeps the original queued reason.
	h.ad.readErr = errors.New("remote host temporarily unavailable")
	h.ad.setNow(baseNow.Add(10 * time.Second))
	mustTick(t, h)
	js = h.state(t)
	if js.Pending == nil || js.Pending.Reason != ReasonQueuedBehindAsk {
		t.Fatalf("pending after read error = %+v, want %s preserved", js.Pending, ReasonQueuedBehindAsk)
	}
	h.ad.readErr = nil

	// Even an accepted idle read can race a busy RequireIdle refusal; keep the
	// queued reason for the following delivery.
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1"}
	busyStart := true
	h.ad.startFn = func(TurnInput) (TurnResult, error) {
		if busyStart {
			busyStart = false
			return TurnResult{}, ErrTargetBusy
		}
		return TurnResult{SessionID: "s1", InstanceID: "i1", TurnID: "t2"}, nil
	}
	h.ad.setNow(baseNow.Add(15 * time.Second))
	mustTick(t, h)
	js = h.state(t)
	if js.Pending == nil || js.Pending.Reason != ReasonQueuedBehindAsk {
		t.Fatalf("pending after busy start refusal = %+v, want %s preserved", js.Pending, ReasonQueuedBehindAsk)
	}

	h.ad.setNow(baseNow.Add(20 * time.Second))
	mustTick(t, h)
	js = h.state(t)
	if js.Pending != nil || js.ActiveRun == nil || len(h.ad.starts) != 2 || len(h.ad.interrupts) != 0 {
		t.Fatalf("state after delivery = %+v starts=%d interrupts=%d", js, len(h.ad.starts), len(h.ad.interrupts))
	}
	if !hasNoticeForTest(js.Notices, NoticeKindDelivered, ReasonQueuedBehindAsk) {
		t.Fatalf("notices = %+v, want delivered reason %s", js.Notices, ReasonQueuedBehindAsk)
	}
}

func TestTickNonInterruptibleBusyTargetWaitsAheadOfRawActiveTurnID(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{LastSlot: baseNow.Add(-time.Hour), TargetSession: "local:s1"})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", Busy: true, ActiveTurnID: "t1"}
	mustTick(t, h)
	js := h.state(t)
	if js.Pending == nil || js.Pending.Reason != ReasonTargetBusy {
		t.Fatalf("pending = %+v, want transient busy wait", js.Pending)
	}
	if len(h.ad.interrupts) != 0 || len(h.ad.starts) != 0 {
		t.Fatalf("noninterruptible target interrupted: interrupts=%d starts=%d", len(h.ad.interrupts), len(h.ad.starts))
	}
	if countNotices(js.Notices, NoticeKindBlocked) != 0 {
		t.Fatalf("notices = %+v, want no blocked outcome while waiting", js.Notices)
	}

	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", Busy: true, ActiveTurn: true, ActiveTurnID: "t1"}
	h.ad.setNow(baseNow.Add(5 * time.Second))
	mustTick(t, h)
	js = h.state(t)
	if js.Pending != nil || js.ActiveRun == nil || len(h.ad.interrupts) != 1 || len(h.ad.starts) != 1 {
		t.Fatalf("state after target becomes interruptible = %+v interrupts=%d starts=%d", js, len(h.ad.interrupts), len(h.ad.starts))
	}
	if !hasNoticeForTest(js.Notices, NoticeKindDelivered, NoticeKindInterruptedActiveTurn) {
		t.Fatalf("notices = %+v, want delivered after interrupt", js.Notices)
	}
}

func TestTickPendingMinutelyRecordsLaterOverlapSlotsAndKeepsWatermark(t *testing.T) {
	def := testDef("job")
	def.Cron = "* * * * *"
	h := newHarness(t, def, &JobState{LastSlot: baseNow.Add(-time.Minute), TargetSession: "local:s1"})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", Busy: true, AwaitingHuman: true}
	mustTick(t, h)

	for minute := 1; minute <= 2; minute++ {
		h.ad.setNow(baseNow.Add(time.Duration(minute) * time.Minute))
		mustTick(t, h)
		js := h.state(t)
		later := baseNow.Add(time.Duration(minute) * time.Minute)
		if js.Pending == nil || !js.Pending.Slot.Equal(baseNow) || js.Pending.Reason != ReasonQueuedBehindAsk {
			t.Fatalf("minute %d pending = %+v, want queued attempt for %v", minute, js.Pending, baseNow)
		}
		if !js.LastSlot.Equal(later) {
			t.Fatalf("minute %d last slot = %v, want %v", minute, js.LastSlot, later)
		}
		if !hasNoticeForSlot(js.Notices, NoticeKindBlocked, later) {
			t.Fatalf("minute %d notices = %+v, want blocked overlap for %v", minute, js.Notices, later)
		}
		if len(js.Runs) != minute || js.Runs[0].Status != StatusSkipped || js.Runs[0].Reason != ReasonOverlapSkip ||
			!js.Runs[0].Slot.Equal(later) {
			t.Fatalf("minute %d runs = %+v, want newest skipped overlap for %v", minute, js.Runs, later)
		}
	}

	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1"}
	h.ad.setNow(baseNow.Add(3 * time.Minute))
	mustTick(t, h)
	js := h.state(t)
	if js.Pending != nil || js.ActiveRun == nil || !js.ActiveRun.Slot.Equal(baseNow) {
		t.Fatalf("state after pending delivery = %+v, want active pending slot %v", js, baseNow)
	}
	wantLast := baseNow.Add(3 * time.Minute)
	if !js.LastSlot.Equal(wantLast) {
		t.Fatalf("last slot after older pending settled = %v, want watermark %v", js.LastSlot, wantLast)
	}
	if !hasNoticeForTest(js.Notices, NoticeKindDelivered, ReasonQueuedBehindAsk) {
		t.Fatalf("notices = %+v, want delivered after ask", js.Notices)
	}
}

func TestPendingKeepRunsOneKeepsNewestOverlapNoticeNotQueued(t *testing.T) {
	def := testDef("job")
	def.Cron = "* * * * *"
	def.KeepRuns = 1
	h := newHarness(t, def, &JobState{LastSlot: baseNow.Add(-time.Minute), TargetSession: "local:s1"})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", Busy: true, AwaitingHuman: true}
	mustTick(t, h)
	js := h.state(t)
	if len(js.Notices) != 1 || js.Notices[0].Kind != NoticeKindQueuedBehindAsk {
		t.Fatalf("initial notices = %+v, want queued_behind_ask", js.Notices)
	}
	for minute := 1; minute <= 2; minute++ {
		h.ad.setNow(baseNow.Add(time.Duration(minute) * time.Minute))
		mustTick(t, h)
		js = h.state(t)
		wantSlot := baseNow.Add(time.Duration(minute) * time.Minute)
		if len(js.Notices) != 1 || js.Notices[0].Kind != NoticeKindBlocked ||
			js.Notices[0].Reason != ReasonOverlapSkip || !js.Notices[0].Slot.Equal(wantSlot) {
			t.Fatalf("minute %d notices = %+v, want single newest blocked overlap for %v", minute, js.Notices, wantSlot)
		}
		if js.Pending == nil || js.Pending.Reason != ReasonQueuedBehindAsk {
			t.Fatalf("minute %d pending = %+v, want queued-behind-ask attempt preserved", minute, js.Pending)
		}
	}
}

func TestTickPendingMinutelyGraceExpiryKeepsWatermarkWithoutBackwardJump(t *testing.T) {
	def := testDef("job")
	def.Cron = "* * * * *"
	def.Grace = DefaultGrace
	h := newHarness(t, def, &JobState{LastSlot: baseNow.Add(-time.Minute), TargetSession: "local:s1"})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", Busy: true, AwaitingHuman: true}
	mustTick(t, h)
	js := h.state(t)
	if js.Pending == nil {
		t.Fatal("pending missing after queued-behind-ask tick")
	}
	pendingRunID := js.Pending.RunID
	h.ad.setNow(baseNow.Add(time.Minute))
	mustTick(t, h)
	watermark := baseNow.Add(time.Minute)
	if js = h.state(t); !js.LastSlot.Equal(watermark) {
		t.Fatalf("last slot after eligible overlap = %v, want %v", js.LastSlot, watermark)
	}

	h.ad.setNow(baseNow.Add(DefaultGrace + time.Minute))
	mustTick(t, h)
	js = h.state(t)
	wantLast := baseNow.Add(DefaultGrace + time.Minute)
	if !js.LastSlot.Equal(watermark) {
		t.Fatalf("last slot after grace expiry = %v, want preserved watermark %v", js.LastSlot, watermark)
	}
	if js.Pending == nil || !js.Pending.Slot.Equal(wantLast) || js.Pending.Reason != ReasonQueuedBehindAsk {
		t.Fatalf("pending after grace expiry = %+v, want new queued attempt for %v", js.Pending, wantLast)
	}
	if len(js.Runs) != 2 || js.Runs[0].RunID != pendingRunID || js.Runs[0].Status != StatusMissed ||
		js.Runs[0].Reason != ReasonGraceExpired || !js.Runs[0].Slot.Equal(baseNow) {
		t.Fatalf("runs = %+v, want newest missed grace_expired for pending run %s", js.Runs, pendingRunID)
	}
	if !hasNoticeForSlot(js.Notices, NoticeKindBlocked, watermark) ||
		!hasNoticeForSlot(js.Notices, NoticeKindQueuedBehindAsk, wantLast) ||
		!hasNoticeForTest(js.Notices, NoticeKindBlocked, ReasonQueuedBehindAsk) {
		t.Fatalf("notices = %+v, want overlap, grace block, and new queued attempt", js.Notices)
	}
}

func TestTickExpiredPendingEvaluatesNewDueSlotThroughDispatch(t *testing.T) {
	def := testDef("job")
	def.Cron = "* * * * *"
	def.Grace = 5 * time.Minute
	h := newHarness(t, def, &JobState{
		LastSlot: baseNow.Add(-time.Minute), TargetSession: "local:s1",
		Pending: &PendingAttempt{RunID: "run_pending", Slot: baseNow, Reason: ReasonQueuedBehindAsk, StartedAt: baseNow},
	})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1"}
	h.ad.setNow(baseNow.Add(6 * time.Minute))
	mustTick(t, h)

	js := h.state(t)
	wantSlot := baseNow.Add(6 * time.Minute)
	if js.Pending != nil || js.ActiveRun == nil || !js.ActiveRun.Slot.Equal(wantSlot) {
		t.Fatalf("state after expiry = %+v, want new due slot %v dispatched", js, wantSlot)
	}
	if !js.LastSlot.Equal(wantSlot) {
		t.Fatalf("last slot = %v, want new due slot %v", js.LastSlot, wantSlot)
	}
	if len(js.Runs) != 1 || js.Runs[0].RunID != "run_pending" || js.Runs[0].Status != StatusMissed ||
		js.Runs[0].Reason != ReasonGraceExpired || !js.Runs[0].Slot.Equal(baseNow) {
		t.Fatalf("runs = %+v, want old pending expired without overlap skip", js.Runs)
	}
	if len(h.ad.starts) != 1 || len(h.ad.creates) != 0 {
		t.Fatalf("dispatch calls starts=%d creates=%d, want one start for new slot", len(h.ad.starts), len(h.ad.creates))
	}
	if !hasNoticeForSlot(js.Notices, NoticeKindDelivered, wantSlot) {
		t.Fatalf("notices = %+v, want delivered notice for new slot %v", js.Notices, wantSlot)
	}
}

func TestTickPendingAttemptCancelledByDefinitionEdit(t *testing.T) {
	tests := []struct {
		name                string
		edit                func(Definition) Definition
		countLookups        bool
		idleTargetAfterEdit bool
		reason              string
	}{
		{
			name: "definition edit supersedes pending attempt",
			edit: func(def Definition) Definition {
				def.Session = SessionFresh
				def.Prompt = "updated prompt"
				return def
			},
			countLookups:        true,
			idleTargetAfterEdit: true,
			reason:              ReasonSuperseded,
		},
		{
			name: "disabling definition cancels pending attempt",
			edit: func(def Definition) Definition {
				def.Enabled = false
				return def
			},
			reason: ReasonDisabled,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			def := testDef("job")
			h := newHarness(t, def, &JobState{LastSlot: baseNow.Add(-time.Hour), TargetSession: "local:s1"})
			h.ad.targets["local:s1"] = Target{Exists: true, Busy: true}
			lookups := 0
			if test.countLookups {
				h.ad.lookupFn = func(string, []string) (TurnResult, bool, error) {
					lookups++
					return TurnResult{}, false, nil
				}
			}
			mustTick(t, h)
			if js := h.state(t); js.Pending == nil || !js.Pending.Slot.Equal(baseNow) {
				t.Fatalf("pending = %+v, want slot %v", js.Pending, baseNow)
			}

			h.rewriteDefinition(t, test.edit(def), baseNow.Add(5*time.Minute))
			h.ad.setNow(baseNow.Add(10 * time.Minute))
			if test.idleTargetAfterEdit {
				h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1"}
			}
			mustTick(t, h)

			js := h.state(t)
			if js.Pending != nil {
				t.Fatalf("pending after %s = %+v, want nil", test.name, js.Pending)
			}
			if len(js.Runs) != 1 || js.Runs[0].Status != StatusCancelled || js.Runs[0].Reason != test.reason {
				t.Fatalf("runs = %+v, want one cancelled %s outcome", js.Runs, test.reason)
			}
			if !js.LastSlot.Equal(baseNow) {
				t.Fatalf("last slot = %v, want pending slot %v", js.LastSlot, baseNow)
			}
			if !hasNoticeForTest(js.Notices, NoticeKindBlocked, test.reason) {
				t.Fatalf("notices = %+v, want blocked %s", js.Notices, test.reason)
			}
			if len(h.ad.creates) != 0 || len(h.ad.starts) != 0 {
				t.Fatalf("pending slot dispatched: creates=%d starts=%d", len(h.ad.creates), len(h.ad.starts))
			}
			if test.countLookups && lookups != 0 {
				t.Fatalf("superseded never-dispatched pending looked up a start receipt %d times", lookups)
			}
		})
	}
}

func TestTickActiveTurnInterruptsAndDelivers(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{LastSlot: baseNow.Add(-time.Hour), TargetSession: "local:s1"})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", Busy: true, ActiveTurn: true, ActiveTurnID: "t1"}
	mustTick(t, h)
	js := h.state(t)
	if js.ActiveRun == nil || js.Pending != nil || len(h.ad.interrupts) != 1 || len(h.ad.starts) != 1 {
		t.Fatalf("state after interrupt-start = %+v interrupts=%d starts=%d", js, len(h.ad.interrupts), len(h.ad.starts))
	}
	if !hasNoticeForTest(js.Notices, NoticeKindInterruptedActiveTurn, "") ||
		!hasNoticeForTest(js.Notices, NoticeKindDelivered, NoticeKindInterruptedActiveTurn) {
		t.Fatalf("notices = %+v, want interrupted and delivered-after-interrupt", js.Notices)
	}
}

func TestTickInterruptSkipsWhenTargetChangesAfterDispatchRead(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{LastSlot: baseNow.Add(-time.Hour), TargetSession: "local:s1"})
	reads := 0
	h.ad.readFn = func(string) (Target, error) {
		reads++
		if reads == 1 {
			return Target{Exists: true, InstanceID: "i1", Busy: true, ActiveTurn: true, ActiveTurnID: "t1"}, nil
		}
		return Target{Exists: true, InstanceID: "i1", Busy: true, ActiveTurn: true, ActiveTurnID: "t2"}, nil
	}
	mustTick(t, h)
	js := h.state(t)
	if len(h.ad.interrupts) != 0 || len(h.ad.starts) != 0 {
		t.Fatalf("changed target interrupted or started: interrupts=%d starts=%d", len(h.ad.interrupts), len(h.ad.starts))
	}
	if js.Pending == nil || js.Pending.Reason != ReasonTargetBusy || js.ActiveRun != nil {
		t.Fatalf("state = %+v, want pending busy wait without interrupt", js)
	}
}

func TestTickInterruptFencePendingRetriesUntilDelivered(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{LastSlot: baseNow.Add(-time.Hour), TargetSession: "local:s1"})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", Busy: true, ActiveTurn: true, ActiveTurnID: "t1"}
	busy := true
	h.ad.startFn = func(TurnInput) (TurnResult, error) {
		if busy {
			return TurnResult{}, ErrTargetBusy
		}
		return TurnResult{SessionID: "s1", InstanceID: "i1", TurnID: "t2"}, nil
	}
	mustTick(t, h)
	js := h.state(t)
	if js.Pending == nil || js.Pending.Reason != ReasonInterruptPending || js.Pending.InterruptedTurnID != "t1" {
		t.Fatalf("pending = %+v, want interrupt_pending for t1", js.Pending)
	}
	if js.ActiveRun != nil || len(h.ad.interrupts) != 1 || len(js.Runs) != 0 {
		t.Fatalf("state = %+v interrupts=%d runs=%+v, want pending wait", js, len(h.ad.interrupts), js.Runs)
	}
	if !hasNoticeForTest(js.Notices, NoticeKindInterruptedActiveTurn, "") {
		t.Fatalf("notices = %+v, want interrupted_active_turn", js.Notices)
	}

	busy = false
	h.ad.setNow(baseNow.Add(5 * time.Second))
	mustTick(t, h)
	js = h.state(t)
	if js.Pending != nil || js.ActiveRun == nil || len(h.ad.interrupts) != 1 || len(h.ad.starts) != 2 {
		t.Fatalf("state after fence clears = %+v interrupts=%d starts=%d", js, len(h.ad.interrupts), len(h.ad.starts))
	}
	if !hasNoticeForTest(js.Notices, NoticeKindDelivered, NoticeKindInterruptedActiveTurn) {
		t.Fatalf("notices = %+v, want delivered-after-interrupt", js.Notices)
	}
}

func TestTickPendingAskGraceExpiryBlocksAndNotifies(t *testing.T) {
	def := testDef("job")
	def.Grace = 30 * time.Minute
	h := newHarness(t, def, &JobState{LastSlot: baseNow.Add(-time.Hour), TargetSession: "local:s1"})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", Busy: true, AwaitingHuman: true}
	mustTick(t, h)
	h.ad.setNow(baseNow.Add(31 * time.Minute))
	mustTick(t, h)
	js := h.state(t)
	if js.Pending != nil || len(js.Runs) != 1 || js.Runs[0].Status != StatusMissed || js.Runs[0].Reason != ReasonGraceExpired {
		t.Fatalf("state = %+v, want missed grace_expired and no pending", js)
	}
	if !hasNoticeForTest(js.Notices, NoticeKindBlocked, ReasonQueuedBehindAsk) {
		t.Fatalf("notices = %+v, want blocked reason %s", js.Notices, ReasonQueuedBehindAsk)
	}
	if !js.LastSlot.Equal(baseNow) {
		t.Fatalf("last slot = %v, want pending slot advanced", js.LastSlot)
	}
}

func TestTickPendingQueuedBehindAskExplicitTargetMissingUsesTerminalReason(t *testing.T) {
	def := testDef("explicit")
	def.Session = "local:s1"
	h := newHarness(t, def, &JobState{LastSlot: baseNow.Add(-time.Hour)})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", Busy: true, AwaitingHuman: true}
	mustTick(t, h)
	js := h.state(t)
	if js.Pending == nil || js.Pending.Reason != ReasonQueuedBehindAsk {
		t.Fatalf("pending = %+v, want queued_behind_ask", js.Pending)
	}
	pendingRunID := js.Pending.RunID

	delete(h.ad.targets, "local:s1")
	h.ad.setNow(baseNow.Add(5 * time.Second))
	mustTick(t, h)
	js = h.state(t)
	if js.Pending != nil {
		t.Fatalf("pending after explicit target missing = %+v, want nil", js.Pending)
	}
	if len(js.Runs) != 1 || js.Runs[0].RunID != pendingRunID || js.Runs[0].Status != StatusInterrupted ||
		js.Runs[0].Reason != ReasonTargetMissing {
		t.Fatalf("runs = %+v, want interrupted target_missing preserving pending run ID", js.Runs)
	}
	if !hasNoticeForTest(js.Notices, NoticeKindBlocked, ReasonTargetMissing) ||
		hasNoticeForTest(js.Notices, NoticeKindBlocked, ReasonQueuedBehindAsk) {
		t.Fatalf("notices = %+v, want terminal target_missing blocked notice", js.Notices)
	}
}

func TestTerminalOutcomePreservesPendingRunIDAndRetainsBoundedNotices(t *testing.T) {
	def := testDef("job")
	def.Grace = 30 * time.Minute
	def.KeepRuns = 1
	oldNotice := Notice{Kind: NoticeKindDelivered, Slot: baseNow.Add(-2 * time.Hour), At: baseNow.Add(-2 * time.Hour), RunID: "run_old"}
	h := newHarness(t, def, &JobState{
		LastSlot: baseNow.Add(-time.Hour), TargetSession: "local:s1",
		Pending: &PendingAttempt{RunID: "run_pending", Slot: baseNow, Reason: ReasonTargetBusy, StartedAt: baseNow.Add(-time.Minute)},
		Notices: []Notice{oldNotice},
	})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", Busy: true}
	mustTick(t, h)
	h.ad.setNow(baseNow.Add(31 * time.Minute))
	mustTick(t, h)

	js := h.state(t)
	if js.Pending != nil {
		t.Fatalf("pending after grace expiry = %+v, want nil", js.Pending)
	}
	if len(js.Runs) != 1 || js.Runs[0].RunID != "run_pending" || js.Runs[0].Status != StatusMissed {
		t.Fatalf("runs = %+v, want missed run preserving pending ID", js.Runs)
	}
	if len(js.Notices) != 1 || js.Notices[0].Kind != NoticeKindBlocked || js.Notices[0].RunID != "run_pending" ||
		js.Notices[0].Reason != ReasonTargetBusy {
		t.Fatalf("notices = %+v, want single newest blocked notice for pending run", js.Notices)
	}
}

func TestTickRetryAdoptsAcceptedStartBeforeInterrupt(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{LastSlot: baseNow.Add(-time.Hour), TargetSession: "local:s1"})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1"}
	var mutationIDs []string
	h.ad.startFn = func(in TurnInput) (TurnResult, error) {
		mutationIDs = append(mutationIDs, in.ClientMutationID)
		return TurnResult{}, errors.New("connection reset after accept")
	}
	mustTick(t, h)
	js := h.state(t)
	if js.Pending == nil {
		t.Fatalf("pending = nil, want pending after transient start error")
	}
	pendingRunID := js.Pending.RunID
	h.ad.lookupFn = func(_ string, ids []string) (TurnResult, bool, error) {
		if slices.Contains(ids, mutationIDs[0]) {
			return TurnResult{SessionID: "s1", InstanceID: "i1", TurnID: "t-accepted"}, true, nil
		}
		return TurnResult{}, false, nil
	}

	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", Busy: true, ActiveTurn: true, ActiveTurnID: "t-accepted"}
	h.ad.setNow(baseNow.Add(5 * time.Second))
	mustTick(t, h)
	js = h.state(t)
	if js.Pending != nil || js.ActiveRun == nil || js.ActiveRun.RunID != pendingRunID || js.ActiveRun.TurnID != "t-accepted" {
		t.Fatalf("state after replay = %+v, want adopted journaled turn", js)
	}
	if len(h.ad.interrupts) != 0 {
		t.Fatalf("replayed own turn was interrupted: %v", h.ad.interrupts)
	}
	if len(mutationIDs) != 1 {
		t.Fatalf("mutation IDs = %v, want accepted start adopted from status lookup", mutationIDs)
	}
	if !hasNoticeForTest(js.Notices, NoticeKindDelivered, "") {
		t.Fatalf("notices = %+v, want delivered", js.Notices)
	}
}

func TestTickRetryInterruptsUnrelatedTurnWhenReplayStillBusy(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{LastSlot: baseNow.Add(-time.Hour), TargetSession: "local:s1"})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1"}
	attempts := 0
	h.ad.startFn = func(TurnInput) (TurnResult, error) {
		attempts++
		if attempts == 1 {
			return TurnResult{}, errors.New("connection reset after accept")
		}
		return TurnResult{}, ErrTargetBusy
	}
	mustTick(t, h)
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", Busy: true, ActiveTurn: true, ActiveTurnID: "t-other"}
	h.ad.setNow(baseNow.Add(5 * time.Second))
	mustTick(t, h)

	js := h.state(t)
	if len(h.ad.interrupts) != 1 {
		t.Fatalf("interrupts = %v, want unrelated active turn interrupted", h.ad.interrupts)
	}
	if js.Pending == nil || js.Pending.Reason != ReasonInterruptPending || js.Pending.InterruptedTurnID != "t-other" {
		t.Fatalf("pending = %+v, want interrupt_pending for t-other", js.Pending)
	}
}

func TestTickRetryAdoptsStartOnOriginalTargetAfterStickyTargetEdit(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{LastSlot: baseNow.Add(-time.Hour), TargetSession: "local:s1"})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1"}
	var startMutationID string
	h.ad.startFn = func(in TurnInput) (TurnResult, error) {
		startMutationID = in.ClientMutationID
		return TurnResult{}, errors.New("connection reset after accept")
	}
	mustTick(t, h)
	js := h.state(t)
	if js.Pending == nil {
		t.Fatalf("pending = nil, want pending after transient start error")
	}
	if js.Pending.Ref != "local:s1" || js.Pending.SessionID != "s1" {
		t.Fatalf("pending dispatch target = ref %q session %q, want persisted local:s1/s1", js.Pending.Ref, js.Pending.SessionID)
	}
	pendingRunID := js.Pending.RunID
	js.TargetSession = "local:s2"
	if err := h.store.Save(State{Version: StateVersion, Jobs: map[string]*JobState{"job": js}}); err != nil {
		t.Fatal(err)
	}
	h.ad.targets["local:s2"] = Target{Exists: true, InstanceID: "i2"}
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", Busy: true, ActiveTurn: true, ActiveTurnID: "t-accepted"}
	var lookedUp []string
	h.ad.lookupFn = func(ref string, ids []string) (TurnResult, bool, error) {
		lookedUp = append(lookedUp, ref)
		if ref == "local:s1" && slices.Contains(ids, startMutationID) {
			return TurnResult{SessionID: "s1", InstanceID: "i1", TurnID: "t-accepted"}, true, nil
		}
		return TurnResult{}, false, nil
	}
	startsBefore := len(h.ad.starts)
	h.ad.setNow(baseNow.Add(5 * time.Second))
	mustTick(t, h)
	js = h.state(t)
	if !slices.Equal(lookedUp, []string{"local:s1"}) {
		t.Fatalf("accepted-start lookups = %v, want only the dispatched target", lookedUp)
	}
	if js.Pending != nil || js.ActiveRun == nil || js.ActiveRun.RunID != pendingRunID ||
		js.ActiveRun.Ref != "local:s1" || js.ActiveRun.SessionID != "s1" || js.ActiveRun.TurnID != "t-accepted" {
		t.Fatalf("state after retry = %+v, want adoption on original target", js)
	}
	if len(h.ad.starts) != startsBefore {
		t.Fatalf("retry dispatched a new start after target edit: starts=%d want %d", len(h.ad.starts), startsBefore)
	}
}

func TestTickSupersededPendingAdoptsAcceptedStartAfterDefinitionEdit(t *testing.T) {
	def := testDef("job")
	def.Session = "local:s1"
	h := newHarness(t, def, &JobState{LastSlot: baseNow.Add(-time.Hour)})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1"}
	var dispatchedID string
	h.ad.startFn = func(in TurnInput) (TurnResult, error) {
		dispatchedID = in.ClientMutationID
		return TurnResult{}, errors.New("connection reset after accept")
	}
	mustTick(t, h)
	js := h.state(t)
	if js.Pending == nil || js.Pending.Ref != "local:s1" || js.Pending.StartMutationID != dispatchedID {
		t.Fatalf("pending = %+v, want persisted dispatch target and mutation ID %q", js.Pending, dispatchedID)
	}
	edited := def
	edited.Session = "local:s2"
	edited.Prompt = "updated prompt"
	h.rewriteDefinition(t, edited, baseNow.Add(5*time.Second))
	h.ad.targets["local:s2"] = Target{Exists: true, InstanceID: "i2"}
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", Busy: true, ActiveTurn: true, ActiveTurnID: "t-accepted"}
	var lookedUpRefs []string
	var lookedUpIDs [][]string
	h.ad.lookupFn = func(ref string, ids []string) (TurnResult, bool, error) {
		lookedUpRefs = append(lookedUpRefs, ref)
		lookedUpIDs = append(lookedUpIDs, append([]string(nil), ids...))
		if ref == "local:s1" && slices.Contains(ids, dispatchedID) {
			return TurnResult{SessionID: "s1", InstanceID: "i1", TurnID: "t-accepted"}, true, nil
		}
		return TurnResult{}, false, nil
	}
	startsBefore := len(h.ad.starts)
	h.ad.setNow(baseNow.Add(10 * time.Second))
	mustTick(t, h)
	js = h.state(t)
	if !slices.Equal(lookedUpRefs, []string{"local:s1"}) || len(lookedUpIDs) != 1 || !slices.Equal(lookedUpIDs[0], []string{dispatchedID}) {
		t.Fatalf("accepted-start lookups = refs %v ids %v, want original target with persisted ID %q", lookedUpRefs, lookedUpIDs, dispatchedID)
	}
	if js.Pending != nil || js.ActiveRun == nil || js.ActiveRun.Ref != "local:s1" || js.ActiveRun.TurnID != "t-accepted" {
		t.Fatalf("state after superseded edit = %+v, want adoption on original target", js)
	}
	if len(h.ad.starts) != startsBefore {
		t.Fatalf("superseded edit dispatched a new start: starts=%d want %d", len(h.ad.starts), startsBefore)
	}
}

func TestTickSupersededPendingReceiptUnavailableExpiresIntoEditedSlot(t *testing.T) {
	def := testDef("job")
	def.Session = "remote:s1"
	def.Cron = "* * * * *"
	def.Grace = 30 * time.Minute
	h := newHarness(t, def, &JobState{LastSlot: baseNow.Add(-time.Hour)})
	h.ad.targets["remote:s1"] = Target{Exists: true, InstanceID: "i1"}
	var dispatchedID string
	startCalls := 0
	h.ad.startFn = func(in TurnInput) (TurnResult, error) {
		startCalls++
		if startCalls == 1 {
			dispatchedID = in.ClientMutationID
			return TurnResult{}, errors.New("connection reset after accept")
		}
		return TurnResult{SessionID: "s2", InstanceID: "i2", TurnID: "t-new"}, nil
	}
	mustTick(t, h)
	js := h.state(t)
	if js.Pending == nil || js.Pending.Ref != "remote:s1" || js.Pending.StartMutationID != dispatchedID {
		t.Fatalf("pending = %+v, want persisted remote target and mutation ID %q", js.Pending, dispatchedID)
	}

	edited := def
	edited.Session = "local:healthy"
	h.rewriteDefinition(t, edited, baseNow.Add(5*time.Second))
	h.ad.targets["remote:s1"] = Target{Exists: true, InstanceID: "i1", Busy: true}
	h.ad.targets["local:healthy"] = Target{Exists: true, InstanceID: "i2"}
	var lookedUpRefs []string
	h.ad.lookupFn = func(ref string, ids []string) (TurnResult, bool, error) {
		lookedUpRefs = append(lookedUpRefs, ref)
		if ref == "remote:s1" && slices.Contains(ids, dispatchedID) {
			return TurnResult{}, false, errors.New("remote host unavailable")
		}
		return TurnResult{}, false, nil
	}

	h.ad.setNow(baseNow.Add(10 * time.Second))
	mustTick(t, h)
	js = h.state(t)
	if js.Pending == nil || !js.Pending.Slot.Equal(baseNow) || js.ActiveRun != nil {
		t.Fatalf("state inside grace = %+v, want unresolved pending attempt for original slot", js)
	}
	if len(lookedUpRefs) == 0 || lookedUpRefs[0] != "remote:s1" {
		t.Fatalf("accepted-start lookups = %v, want original target", lookedUpRefs)
	}
	if startCalls != 1 {
		t.Fatalf("start calls inside grace = %d, want 1", startCalls)
	}

	h.ad.setNow(baseNow.Add(31 * time.Minute))
	mustTick(t, h)
	js = h.state(t)
	if js.Pending != nil {
		t.Fatalf("pending after grace expiry = %+v, want nil", js.Pending)
	}
	if len(lookedUpRefs) < 2 || !slices.Equal(lookedUpRefs[:2], []string{"remote:s1", "remote:s1"}) {
		t.Fatalf("accepted-start lookups = %v, want retries against original target", lookedUpRefs)
	}
	var oldRun *Run
	for i := range js.Runs {
		if js.Runs[i].Slot.Equal(baseNow) {
			oldRun = &js.Runs[i]
			break
		}
	}
	if oldRun == nil || oldRun.Status != StatusMissed || oldRun.Reason != ReasonGraceExpired || oldRun.Error == "" {
		t.Fatalf("runs = %+v, want unresolved missed outcome for original slot", js.Runs)
	}
	if !hasNoticeForTest(js.Notices, NoticeKindBlocked, ReasonTargetUnavailable) {
		t.Fatalf("notices = %+v, want blocked target_unavailable outcome", js.Notices)
	}
	if startCalls != 2 || h.ad.starts[1].Ref != "local:healthy" {
		t.Fatalf("starts = %+v, want edited target start after grace expiry", h.ad.starts)
	}
	if js.ActiveRun == nil || js.ActiveRun.Ref != "local:healthy" || js.ActiveRun.TurnID != "t-new" {
		t.Fatalf("active run after grace expiry = %+v, want edited target run", js.ActiveRun)
	}
}

func TestTickSupersededPendingStickyEditPreservesBinding(t *testing.T) {
	def := testDef("job")
	def.Session = "local:s1"
	def.Cron = "* * * * *"
	def.Grace = time.Hour
	h := newHarness(t, def, &JobState{LastSlot: baseNow.Add(-time.Hour)})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1"}
	var dispatchedID string
	h.ad.startFn = func(in TurnInput) (TurnResult, error) {
		dispatchedID = in.ClientMutationID
		return TurnResult{}, errors.New("connection reset after accept")
	}
	mustTick(t, h)
	js := h.state(t)
	if js.Pending == nil || js.Pending.Ref != "local:s1" || js.Pending.StartMutationID != dispatchedID || js.TargetSession != "" {
		t.Fatalf("state after lost explicit start = %+v, want pending local:s1 without sticky binding", js)
	}

	edited := def
	edited.Session = SessionSticky
	edited.Model = "new-model"
	edited.Prompt = "new prompt"
	h.rewriteDefinition(t, edited, baseNow.Add(5*time.Second))
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", Busy: true, ActiveTurn: true, ActiveTurnID: "t-accepted"}
	h.ad.lookupFn = func(ref string, ids []string) (TurnResult, bool, error) {
		if ref == "local:s1" && slices.Contains(ids, dispatchedID) {
			return TurnResult{SessionID: "s1", InstanceID: "i1", TurnID: "t-accepted"}, true, nil
		}
		return TurnResult{}, false, nil
	}
	h.ad.setNow(baseNow.Add(10 * time.Second))
	mustTick(t, h)
	js = h.state(t)
	if js.Pending != nil || js.ActiveRun == nil || js.ActiveRun.Ref != "local:s1" || js.ActiveRun.TurnID != "t-accepted" {
		t.Fatalf("state after superseded adoption = %+v, want accepted run on original explicit session", js)
	}
	if js.TargetSession != "" {
		t.Fatalf("sticky binding after superseded adoption = %q, want previous empty binding", js.TargetSession)
	}

	h.ad.setNow(baseNow.Add(70 * time.Second))
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1"}
	h.ad.createFn = func(LaunchInput) (LaunchResult, error) {
		return LaunchResult{Ref: "local:s2", SessionID: "s2", InstanceID: "i2", TurnID: "t2"}, nil
	}
	mustTick(t, h)
	js = h.state(t)
	if len(h.ad.creates) != 1 {
		t.Fatalf("create calls = %d, want one fresh sticky session for the edited definition", len(h.ad.creates))
	}
	created := h.ad.creates[0]
	if created.Model != "new-model" || created.Input != "new prompt" {
		t.Fatalf("launch input = %+v, want edited sticky launch settings", created)
	}
	if js.ActiveRun == nil || js.ActiveRun.Ref != "local:s2" || js.ActiveRun.TurnID != "t2" || js.TargetSession != "local:s2" {
		t.Fatalf("state after edited sticky fire = %+v, want new sticky session binding", js)
	}
	if len(h.ad.starts) != 1 {
		t.Fatalf("starts = %d, want only the original explicit dispatch", len(h.ad.starts))
	}
}

func TestTickPendingActiveUsesUnusedStartIDAfterInterrupt(t *testing.T) {
	def := testDef("job")
	h := newHarness(t, def, &JobState{LastSlot: baseNow.Add(-time.Hour), TargetSession: "local:s1"})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", Busy: true}
	mustTick(t, h)
	js := h.state(t)
	if js.Pending == nil || js.Pending.Reason != ReasonTargetBusy {
		t.Fatalf("pending = %+v, want target_busy attempt", js.Pending)
	}

	// Simulate an attached pre-upgrade daemon that journals a durable busy
	// rejection against a start ID it refused, then replays it forever.
	originalID := ClientMutationID(def.ID, baseNow, def.Prompt)
	durableRejected := map[string]bool{}
	h.ad.startFn = func(in TurnInput) (TurnResult, error) {
		if in.ClientMutationID == originalID {
			durableRejected[in.ClientMutationID] = true
			return TurnResult{}, ErrTargetBusy
		}
		if durableRejected[in.ClientMutationID] {
			return TurnResult{}, ErrTargetBusy
		}
		return TurnResult{SessionID: "s1", InstanceID: "i1", TurnID: "t2"}, nil
	}
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", Busy: true, ActiveTurn: true, ActiveTurnID: "t1"}
	h.ad.setNow(baseNow.Add(5 * time.Second))
	mustTick(t, h)

	js = h.state(t)
	if len(h.ad.interrupts) != 1 || len(h.ad.starts) != 1 {
		t.Fatalf("interrupts=%d starts=%d, want one interrupt and one post-interrupt start", len(h.ad.interrupts), len(h.ad.starts))
	}
	wantRetryID := RetryClientMutationID(def.ID, baseNow, def.Prompt, "t1")
	if got := h.ad.starts[0].ClientMutationID; got != wantRetryID || got == originalID {
		t.Fatalf("post-interrupt start ID = %q, want unused retry ID %q", got, wantRetryID)
	}
	if durableRejected[originalID] {
		t.Fatalf("original start ID %q was submitted before interrupt", originalID)
	}
	if js.Pending != nil || js.ActiveRun == nil || js.ActiveRun.TurnID != "t2" {
		t.Fatalf("state = %+v, want delivered active run after interrupt", js)
	}
}

func TestTickTransientReadErrorRetriesInsideGrace(t *testing.T) {
	def := testDef("job")
	def.Grace = 30 * time.Minute
	h := newHarness(t, def, &JobState{LastSlot: baseNow.Add(-time.Hour), TargetSession: "local:s1"})
	h.ad.readErr = errors.New("remote target temporarily unavailable")
	mustTick(t, h)
	js := h.state(t)
	if js.Pending == nil || js.Pending.Reason != ReasonTargetUnavailable || len(js.Runs) != 0 {
		t.Fatalf("state = %+v, want pending %s and no terminal run", js, ReasonTargetUnavailable)
	}
	h.ad.readErr = nil
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1"}
	h.ad.setNow(baseNow.Add(5 * time.Second))
	mustTick(t, h)
	js = h.state(t)
	if js.Pending != nil || js.ActiveRun == nil ||
		!hasNoticeForTest(js.Notices, NoticeKindDelivered, "") {
		t.Fatalf("state after read recovers = %+v, want delivered run", js)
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
	if !hasNoticeForTest(js.Notices, NoticeKindBlocked, ReasonOverlapSkip) {
		t.Fatalf("notices = %+v, want blocked overlap notice", js.Notices)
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
	if !hasNoticeForTest(js.Notices, NoticeKindBlocked, ReasonGraceExpired) {
		t.Fatalf("notices = %+v, want blocked grace notice", js.Notices)
	}
}

func TestTickSettlesCompletedRun(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{LastSlot: baseNow, ActiveRun: runningRun(baseNow.Add(-time.Hour), baseNow.Add(-5*time.Minute))})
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
	h := newHarness(t, testDef("job"), &JobState{LastSlot: baseNow, ActiveRun: runningRun(baseNow.Add(-time.Hour), baseNow.Add(-46*time.Minute))})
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
	h := newHarness(t, testDef("job"), &JobState{LastSlot: baseNow, ActiveRun: runningRun(baseNow.Add(-time.Hour), baseNow.Add(-5*time.Minute))})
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
	h := newHarness(t, testDef("job"), &JobState{LastSlot: baseNow.Add(-time.Hour), TargetSession: "local:gone"})
	mustTick(t, h)
	if len(h.ad.creates) != 1 {
		t.Fatalf("create calls = %d, want 1", len(h.ad.creates))
	}
	js := h.state(t)
	if js.ActiveRun == nil || js.ActiveRun.Status != StatusRunning {
		t.Fatalf("active run = %+v", js.ActiveRun)
	}
}

func TestTickInterruptTargetMissingFinalizesExplicitTargetOnce(t *testing.T) {
	def := testDef("explicit")
	def.Session = "local:s1"
	h := newHarness(t, def, &JobState{LastSlot: baseNow.Add(-time.Hour)})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", Busy: true, ActiveTurn: true, ActiveTurnID: "t1"}
	h.ad.interruptFn = func(string, string, string) error { return ErrTargetMissing }
	h.ad.startFn = func(TurnInput) (TurnResult, error) { return TurnResult{}, ErrTargetMissing }
	mustTick(t, h)
	js := h.state(t)
	if len(js.Runs) != 1 || js.Runs[0].Status != StatusInterrupted || js.Runs[0].Reason != ReasonTargetMissing {
		t.Fatalf("runs = %+v, want one interrupted target_missing", js.Runs)
	}
	if js.FailStreak != 1 || js.ActiveRun != nil || len(h.ad.starts) != 0 {
		t.Fatalf("state = %+v starts=%d, want one outcome and no start", js, len(h.ad.starts))
	}
	if countNotices(js.Notices, NoticeKindBlocked) != 1 || !hasNoticeForTest(js.Notices, NoticeKindBlocked, ReasonTargetMissing) {
		t.Fatalf("notices = %+v, want one blocked target_missing", js.Notices)
	}
}

func TestTickInterruptTargetMissingStickyCreatesReplacement(t *testing.T) {
	def := testDef("sticky")
	def.Session = SessionSticky
	h := newHarness(t, def, &JobState{LastSlot: baseNow.Add(-time.Hour), TargetSession: "local:s1"})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", Busy: true, ActiveTurn: true, ActiveTurnID: "t1"}
	h.ad.interruptFn = func(string, string, string) error { return ErrTargetMissing }
	mustTick(t, h)
	js := h.state(t)
	if js.ActiveRun == nil || len(h.ad.creates) != 1 || len(h.ad.starts) != 0 || len(js.Runs) != 0 {
		t.Fatalf("state = %+v creates=%d starts=%d runs=%+v, want sticky replacement", js, len(h.ad.creates), len(h.ad.starts), js.Runs)
	}
}

func TestTickExplicitTargetMissingInterrupts(t *testing.T) {
	def := testDef("job")
	def.Session = "local:gone"
	h := newHarness(t, def, &JobState{LastSlot: baseNow.Add(-time.Hour)})
	mustTick(t, h)
	js := h.state(t)
	if js.ActiveRun != nil || js.Runs[0].Status != StatusInterrupted || js.Runs[0].Reason != ReasonTargetMissing {
		t.Fatalf("runs = %+v", js.Runs)
	}
	if !hasNoticeForTest(js.Notices, NoticeKindBlocked, ReasonTargetMissing) {
		t.Fatalf("notices = %+v, want blocked target_missing", js.Notices)
	}
}

func TestTickResumeRequiredFails(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{LastSlot: baseNow.Add(-time.Hour), TargetSession: "local:s1"})
	h.ad.targets["local:s1"] = Target{Exists: true, ResumeRequired: true}
	mustTick(t, h)
	js := h.state(t)
	if js.Runs[0].Status != StatusFailed {
		t.Fatalf("runs = %+v, want failed", js.Runs)
	}
	if js.Pending != nil || !hasNoticeForTest(js.Notices, NoticeKindBlocked, ReasonResumeRequired) {
		t.Fatalf("state = %+v, want permanent failed with blocked resume notice", js)
	}
}

func TestRunNowDispatchesWithoutMovingLastSlot(t *testing.T) {
	def := testDef("job")
	h := newHarness(t, def, &JobState{LastSlot: baseNow.Add(-time.Hour), TargetSession: "local:s1"})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1"}
	run, err := h.loop.RunNow(h.ctx, def.ID)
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
	if _, err := h.loop.RunNow(h.ctx, def.ID); !errors.Is(err, ErrTargetBusy) {
		t.Fatalf("busy err = %v", err)
	}
	h.ad.targets["local:s1"] = Target{Exists: true, ResumeRequired: true}
	if _, err := h.loop.RunNow(h.ctx, def.ID); !errors.Is(err, ErrLaunchRejected) {
		t.Fatalf("resume err = %v", err)
	}
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1"}
	h.ad.startFn = func(TurnInput) (TurnResult, error) { return TurnResult{}, ErrTargetBusy }
	if _, err := h.loop.RunNow(h.ctx, def.ID); !errors.Is(err, ErrTargetBusy) || h.state(t).Pending != nil {
		t.Fatalf("busy refusal: err=%v state=%+v", err, h.state(t))
	}
	pending := &PendingAttempt{RunID: "run_pending", Slot: baseNow, Reason: ReasonTargetBusy, StartedAt: baseNow}
	waiting := emptyState()
	waiting.Jobs["job"] = &JobState{TargetSession: "local:s1", Pending: pending}
	if err := h.store.Save(waiting); err != nil {
		t.Fatal(err)
	}
	startsBefore := len(h.ad.starts)
	if _, err := h.loop.RunNow(h.ctx, def.ID); !errors.Is(err, ErrTargetBusy) {
		t.Fatalf("pending err = %v, want ErrTargetBusy", err)
	}
	if len(h.ad.starts) != startsBefore {
		t.Fatalf("RunNow started a turn while pending: starts=%d want %d", len(h.ad.starts), startsBefore)
	}
	preserved := h.state(t)
	if preserved.Pending == nil || preserved.Pending.RunID != pending.RunID || !preserved.Pending.Slot.Equal(pending.Slot) {
		t.Fatalf("pending after RunNow refusal = %+v, want %+v preserved", preserved.Pending, pending)
	}
	live := emptyState()
	live.Jobs["job"] = &JobState{ActiveRun: runningRun(baseNow.Add(-time.Hour), baseNow)}
	if err := h.store.Save(live); err != nil {
		t.Fatal(err)
	}
	if _, err := h.loop.RunNow(h.ctx, def.ID); !errors.Is(err, ErrActiveRun) {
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

func TestTickPendingBrokenDefinitionDoesNotCrashAndHealthyJobTicks(t *testing.T) {
	brokenDef := testDef("broken-pending")
	h := newHarness(t, brokenDef, &JobState{
		LastSlot: baseNow.Add(-time.Hour),
		Pending:  &PendingAttempt{RunID: "run_pending", Slot: baseNow, Reason: ReasonQueuedBehindAsk, StartedAt: baseNow.Add(-time.Minute)},
	})
	if err := os.WriteFile(filepath.Join(h.dir, "broken-pending.toml"), []byte("not = [valid"), 0o600); err != nil {
		t.Fatal(err)
	}
	healthyDef := testDef("healthy")
	healthyPath := filepath.Join(h.dir, "healthy.toml")
	if err := writeDefinitionFile(healthyPath, healthyDef); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(healthyPath, healthyDef.CreatedAt, healthyDef.CreatedAt)
	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.Jobs["healthy"] = &JobState{LastSlot: baseNow.Add(-time.Hour)}
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}

	mustTick(t, h)
	broken := h.stateFor(t, "broken-pending")
	if broken == nil || broken.Pending == nil || broken.Pending.RunID != "run_pending" {
		t.Fatalf("broken pending state = %+v, want pending preserved", broken)
	}
	if len(h.ad.creates) != 1 || h.ad.creates[0].JobID != "healthy" {
		t.Fatalf("creates = %+v, want healthy job dispatched", h.ad.creates)
	}
	if _, err := os.Stat(filepath.Join(h.dir, "broken-pending.toml")); err != nil {
		t.Fatalf("broken definition removed: %v", err)
	}

	if err := os.Remove(filepath.Join(h.dir, "broken-pending.toml")); err != nil {
		t.Fatal(err)
	}
	mustTick(t, h)
	broken = h.stateFor(t, "broken-pending")
	if broken == nil || broken.Pending != nil {
		t.Fatalf("state after removing broken definition = %+v, want pending cleaned up", broken)
	}
}

func TestTickCancelsRunWhenFileRemoved(t *testing.T) {
	def := testDef("job")
	def.KeepRuns = 50
	existingRuns := make([]Run, 25)
	for i := range existingRuns {
		existingRuns[i] = Run{RunID: fmt.Sprintf("r%02d", i), Status: StatusSucceeded, EndedAt: baseNow.Add(-time.Duration(i+2) * time.Minute)}
	}
	h := newHarness(t, def, &JobState{
		ActiveRun: runningRun(baseNow.Add(-time.Hour), baseNow.Add(-time.Minute)),
		Runs:      existingRuns,
	})
	if err := os.Remove(filepath.Join(h.dir, "job.toml")); err != nil {
		t.Fatal(err)
	}
	mustTick(t, h)
	js := h.state(t)
	if js.ActiveRun != nil || len(js.Runs) != 26 || js.Runs[0].Status != StatusCancelled {
		t.Fatalf("after missing-file cancel: ActiveRun=%v len(Runs)=%d first=%+v, want nil ActiveRun and 26 runs preserved", js.ActiveRun, len(js.Runs), js.Runs[0])
	}
}

func TestOnChangeFiresForStateTransitions(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{LastSlot: baseNow.Add(-time.Hour)})
	var mu sync.Mutex
	count := 0
	h.loop.SetOnChange(func() {
		mu.Lock()
		count++
		mu.Unlock()
	})
	mustTick(t, h)
	mu.Lock()
	defer mu.Unlock()
	if count == 0 {
		t.Fatal("onChange never fired")
	}
}

func TestStartTicksImmediately(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{LastSlot: baseNow.Add(-time.Hour)})
	dispatched := make(chan struct{}, 1)
	h.ad.createFn = func(LaunchInput) (LaunchResult, error) {
		select {
		case dispatched <- struct{}{}:
		default:
		}
		return LaunchResult{Ref: "local:s1", SessionID: "s1", InstanceID: "i1", TurnID: "t1"}, nil
	}
	h.loop.Start(h.ctx)
	defer h.loop.Stop()
	select {
	case <-dispatched:
	case <-time.After(2 * time.Second):
		t.Fatal("loop did not tick on start")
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

func TestPreDispatchTargetMissingCountsTowardFailStreakAndAutoPauses(t *testing.T) {
	def := testDef("missing-explicit")
	def.Session = "local:01J00000000000000000000000"
	def.Cron = "* * * * *"
	h := newHarness(t, def, &JobState{LastSlot: baseNow.Add(-time.Minute), FailStreak: failStreakLimit - 1})

	if err := h.loop.Tick(h.ctx); err != nil {
		t.Fatalf("Tick: %v", err)
	}
	js := h.stateFor(t, "missing-explicit")
	if js.FailStreak != failStreakLimit || js.PausedBy != PausedByFailStreak {
		t.Fatalf("state after 5th pre-dispatch target_missing = %+v, want FailStreak=%d PausedBy=%q", js, failStreakLimit, PausedByFailStreak)
	}
}

func TestStartedAtUsesPostDispatchClock(t *testing.T) {
	def := testDef("fresh-slow-launch")
	def.Session = SessionFresh
	def.MaxRun = time.Minute
	h := newHarness(t, def, &JobState{LastSlot: baseNow.Add(-time.Hour)})
	h.ad.createFn = func(LaunchInput) (LaunchResult, error) {
		// Simulate 25s daemon startup before the turn is admitted.
		h.ad.now = h.ad.now.Add(25 * time.Second)
		return LaunchResult{Ref: "local:s1", SessionID: "s1", InstanceID: "i1", TurnID: "t1"}, nil
	}

	run, err := h.loop.RunNow(h.ctx, def.ID)
	if err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	wantStart := baseNow.Add(25 * time.Second)
	if !run.StartedAt.Equal(wantStart) {
		t.Fatalf("StartedAt = %v, want post-dispatch %v", run.StartedAt, wantStart)
	}

	// At pre-dispatch + 1m (only 35s after admission), max_run must not interrupt.
	h.ad.now = baseNow.Add(time.Minute)
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", ActiveTurnID: "t1"}
	h.ad.pollFn = func(_, _, _ string) (RunStatus, error) { return RunStatus{Status: StatusRunning}, nil }
	mustTick(t, h)
	if len(h.ad.interrupts) != 0 {
		t.Fatalf("interrupted early before full max_run elapsed: %+v", h.ad.interrupts)
	}

	// At post-dispatch + 1m, max_run must interrupt.
	h.ad.now = wantStart.Add(time.Minute)
	mustTick(t, h)
	if len(h.ad.interrupts) != 1 {
		t.Fatalf("interrupts at post-dispatch+max_run = %d, want 1", len(h.ad.interrupts))
	}
}

func TestCancelPreservesActiveRunOnTransientReadError(t *testing.T) {
	def := testDef("remote-job")
	js := &JobState{
		LastSlot: baseNow.Add(-time.Hour),
		ActiveRun: &Run{
			RunID: "run_remote", Slot: baseNow.Add(-time.Minute), Ref: "box-a:s1",
			SessionID: "s1", InstanceID: "i1", TurnID: "t1", Status: StatusRunning, StartedAt: baseNow.Add(-time.Minute),
		},
	}
	h := newHarness(t, def, js)
	svc := NewService(h.dir, h.store, h.loop)

	h.ad.targets["box-a:s1"] = Target{Exists: true, InstanceID: "i1", ActiveTurnID: "t1"}
	h.ad.readErr = errors.New("remote host box-a disconnected")

	// Delete while remote host is unreachable must return the error and keep ActiveRun for orphan cleanup.
	if err := svc.Delete(h.ctx, "remote-job"); err == nil {
		t.Fatal("Delete succeeded while remote ReadTarget failed transiently, want error")
	}
	cur := h.stateFor(t, "remote-job")
	if cur == nil || cur.ActiveRun == nil || cur.ActiveRun.RunID != "run_remote" {
		t.Fatalf("state after transient Delete failure = %+v, want ActiveRun preserved", cur)
	}
	if len(h.ad.interrupts) != 0 {
		t.Fatalf("interrupts while offline = %d, want 0", len(h.ad.interrupts))
	}

	// Once remote host reconnects, Tick's orphan cleanup retries and interrupts the active run.
	h.ad.readErr = nil
	mustTick(t, h)
	if len(h.ad.interrupts) != 1 {
		t.Fatalf("interrupts after reconnect = %d, want 1", len(h.ad.interrupts))
	}
	cur = h.stateFor(t, "remote-job")
	if cur == nil || cur.ActiveRun != nil || len(cur.Runs) != 1 || cur.Runs[0].Status != StatusCancelled {
		t.Fatalf("state after orphan cleanup = %+v, want settled cancelled run", cur)
	}
}

type capturingLogHandler struct {
	mu      sync.Mutex
	records []slog.Record
}

func (*capturingLogHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *capturingLogHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.records = append(h.records, r.Clone())
	h.mu.Unlock()
	return nil
}
func (h *capturingLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *capturingLogHandler) WithGroup(string) slog.Handler      { return h }

func (h *capturingLogHandler) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.records)
}

func TestLoopRunLogsTickErrorsAndSuppressesShutdownCancel(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{LastSlot: baseNow.Add(-time.Hour)})
	handler := &capturingLogHandler{}
	h.loop.SetLogger(slog.New(handler))

	// Corrupt state.json so the initial background tick returns a non-cancel error.
	if err := os.WriteFile(filepath.Join(h.dir, "state.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.loop.Start(context.Background())
	t.Cleanup(h.loop.Stop)

	deadline := time.Now().Add(2 * time.Second)
	for handler.count() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if handler.count() == 0 {
		h.loop.Stop()
		t.Fatal("expected background tick error to be logged")
	}

	// Stopping the loop cancels its context; shutdown cancellation must not emit another warning.
	beforeStop := handler.count()
	h.loop.Stop()
	if got := handler.count(); got != beforeStop {
		t.Fatalf("log records after Stop = %d, want %d (shutdown cancellation should be suppressed)", got, beforeStop)
	}
}

func TestTickSettlesActiveRunWhenDefinitionIsBroken(t *testing.T) {
	t.Run("records_completion_without_pruning_history", func(t *testing.T) {
		def := testDef("broken-active")
		def.KeepRuns = 50
		existingRuns := make([]Run, 25)
		for i := range existingRuns {
			existingRuns[i] = Run{RunID: fmt.Sprintf("r%02d", i), Status: StatusSucceeded, EndedAt: baseNow.Add(-time.Duration(i+2) * time.Minute)}
		}
		js := &JobState{
			LastSlot: baseNow,
			Runs:     existingRuns,
			ActiveRun: &Run{
				RunID: "run_1", Slot: baseNow.Add(-time.Minute), Ref: "local:s1",
				SessionID: "s1", InstanceID: "i1", TurnID: "t1", Status: StatusRunning, StartedAt: baseNow.Add(-time.Minute),
			},
		}
		h := newHarness(t, def, js)
		if err := os.WriteFile(filepath.Join(h.dir, "broken-active.toml"), []byte("not = [valid"), 0o600); err != nil {
			t.Fatal(err)
		}
		h.ad.pollFn = func(_, _, _ string) (RunStatus, error) { return RunStatus{Status: appwire.TurnStatusCompleted}, nil }

		mustTick(t, h)
		got := h.stateFor(t, "broken-active")
		if got == nil || got.ActiveRun != nil || len(got.Runs) != 26 || got.Runs[0].RunID != "run_1" || got.Runs[0].Status != StatusSucceeded {
			t.Fatalf("state after tick with broken TOML = len(Runs)=%d ActiveRun=%v, want 26 runs preserved and run_1 succeeded", len(got.Runs), got.ActiveRun)
		}
	})

	t.Run("interrupts_after_default_max_run", func(t *testing.T) {
		def := testDef("broken-timeout")
		js := &JobState{
			LastSlot: baseNow,
			ActiveRun: &Run{
				RunID: "run_2", Slot: baseNow.Add(-DefaultMaxRun - time.Minute), Ref: "local:s2",
				SessionID: "s2", InstanceID: "i2", TurnID: "t2", Status: StatusRunning, StartedAt: baseNow.Add(-DefaultMaxRun - time.Minute),
			},
		}
		h := newHarness(t, def, js)
		if err := os.WriteFile(filepath.Join(h.dir, "broken-timeout.toml"), []byte("not = [valid"), 0o600); err != nil {
			t.Fatal(err)
		}
		h.ad.targets["local:s2"] = Target{Exists: true, InstanceID: "i2", ActiveTurnID: "t2"}
		h.ad.pollFn = func(_, _, _ string) (RunStatus, error) { return RunStatus{Status: StatusRunning}, nil }

		mustTick(t, h)
		if len(h.ad.interrupts) != 1 {
			t.Fatalf("interrupts for broken-TOML timed-out run = %d, want 1", len(h.ad.interrupts))
		}
		got := h.stateFor(t, "broken-timeout")
		if got == nil || got.ActiveRun != nil || len(got.Runs) != 1 || got.Runs[0].Status != StatusInterrupted {
			t.Fatalf("state after broken-TOML timeout = %+v, want interrupted", got)
		}
	})
}

func TestHandEditedReenableDoesNotBackfillDisabledSlot(t *testing.T) {
	def := testDef("reenabled")
	def.Cron = "0 9 * * *"
	def.Grace = 6 * time.Hour
	// Previous run was yesterday; 09:00 today elapsed while disabled.
	h := newHarness(t, def, &JobState{LastSlot: baseNow.Add(-24 * time.Hour)})
	// Operator hand-edited the TOML to enabled = true at 09:30 (30m before baseNow=10:00).
	editTime := baseNow.Add(-30 * time.Minute)
	if err := os.Chtimes(filepath.Join(h.dir, "reenabled.toml"), editTime, editTime); err != nil {
		t.Fatal(err)
	}

	mustTick(t, h)
	if len(h.ad.creates) != 0 || len(h.ad.starts) != 0 {
		t.Fatalf("hand-edited re-enable backfilled disabled 09:00 slot: creates=%d starts=%d", len(h.ad.creates), len(h.ad.starts))
	}
}

func TestTickBoundsAdapterCallDeadlineAndContinuesToOtherJobs(t *testing.T) {
	stuckDef := testDef("a-stuck")
	stuckDef.Session = SessionFresh
	h := newHarness(t, stuckDef, &JobState{
		LastSlot: baseNow,
		ActiveRun: &Run{
			RunID: "run_stuck", Slot: baseNow.Add(-time.Minute), Ref: "box-a:s1",
			SessionID: "s1", InstanceID: "i1", TurnID: "t1", Status: StatusRunning, StartedAt: baseNow.Add(-time.Minute),
		},
	})
	healthyDef := testDef("b-healthy")
	healthyDef.Session = SessionFresh
	healthyPath := filepath.Join(h.dir, "b-healthy.toml")
	if err := writeDefinitionFile(healthyPath, healthyDef); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(healthyPath, healthyDef.CreatedAt, healthyDef.CreatedAt)

	st, err := h.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.Jobs["b-healthy"] = &JobState{LastSlot: baseNow.Add(-time.Hour)}
	if err := h.store.Save(st); err != nil {
		t.Fatal(err)
	}

	h.loop.callTimeout = 30 * time.Millisecond
	var sawDeadline bool
	h.ad.pollCtxFn = func(ctx context.Context, _, _, _ string) (RunStatus, error) {
		_, sawDeadline = ctx.Deadline()
		if !sawDeadline {
			return RunStatus{}, errors.New("missing per-call adapter deadline")
		}
		<-ctx.Done()
		return RunStatus{}, ctx.Err()
	}

	mustTick(t, h)
	if !sawDeadline {
		t.Fatal("PollTurn called with unbounded context (no deadline)")
	}
	if stuck := h.stateFor(t, "a-stuck"); stuck == nil || stuck.ActiveRun == nil || stuck.ActiveRun.RunID != "run_stuck" {
		t.Fatalf("a-stuck state after poll timeout = %+v, want ActiveRun retained", stuck)
	}
	if len(h.ad.creates) != 1 || h.ad.creates[0].JobID != "b-healthy" {
		t.Fatalf("healthy job creates = %+v, want b-healthy dispatched in same pass", h.ad.creates)
	}
}

func TestCancelPreservesLiveRunWhenPollReportsRunning(t *testing.T) {
	def := testDef("pending-start")
	js := &JobState{
		LastSlot: baseNow,
		ActiveRun: &Run{
			RunID: "run_pending", Slot: baseNow.Add(-time.Minute), Ref: "local:s1",
			SessionID: "s1", InstanceID: "i1", TurnID: "t1", Status: StatusRunning, StartedAt: baseNow.Add(-time.Minute),
		},
	}
	h := newHarness(t, def, js)
	svc := NewService(h.dir, h.store, h.loop)

	// Target has not yet published ActiveTurnID (e.g. pending start or conflict),
	// while PollTurn confirms the turn is still live.
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", Busy: true, ActiveTurnID: ""}
	h.ad.pollFn = func(_, _, _ string) (RunStatus, error) { return RunStatus{Status: StatusRunning}, nil }

	if err := svc.Delete(h.ctx, "pending-start"); !errors.Is(err, ErrActiveRun) {
		t.Fatalf("Delete while PollTurn still reports live run = %v, want ErrActiveRun", err)
	}
	if cur := h.stateFor(t, "pending-start"); cur == nil || cur.ActiveRun == nil || cur.ActiveRun.RunID != "run_pending" {
		t.Fatalf("state after unconfirmed cancel = %+v, want ActiveRun retained", cur)
	}

	// Once the target projects the pending start turn ID (with no other active turn),
	// orphan cleanup interrupts and settles the run cleanly.
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", Busy: true, PendingTurnIDs: []string{"t1"}}
	mustTick(t, h)
	if len(h.ad.interrupts) != 1 {
		t.Fatalf("interrupts for pending-start turn = %d, want 1", len(h.ad.interrupts))
	}
	if cur := h.stateFor(t, "pending-start"); cur == nil || cur.ActiveRun != nil || len(cur.Runs) != 1 || cur.Runs[0].Status != StatusCancelled {
		t.Fatalf("state after pending-start cancel = %+v, want settled cancelled run", cur)
	}
}
