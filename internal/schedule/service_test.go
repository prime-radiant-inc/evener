package schedule

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
)

func newService(t *testing.T, def *Definition, js *JobState) (*Service, *harness) {
	t.Helper()
	if def == nil {
		def = &Definition{ID: "job"}
	}
	h := newHarness(t, *def, js)
	return NewService(h.dir, h.store, h.loop), h
}

func validInput() JobInput {
	return JobInput{
		Name: "morning", Cron: "0 9 * * *", Timezone: "UTC", Session: SessionSticky,
		Model: "model", CWD: "/tmp", Prompt: "run",
	}
}

var (
	projectA = appwire.SessionCallerScope{Repository: "example.org/a"}
	projectB = appwire.SessionCallerScope{Directory: "checkout", Host: appwire.LocalSourceID}
)

func TestProjectOperationsUseTargetsAndPersistScope(t *testing.T) {
	def := testDef("operator")
	svc, h := newService(t, &def, &JobState{LastSlot: baseNow.Add(-time.Hour)})
	h.ad.projects = map[string]appwire.SessionCallerScope{"/tmp": projectA, "/other": projectB, "remote:s2": projectB, "local:s1": projectA}
	a, b := WithProject(h.ctx, projectA), WithProject(h.ctx, projectB)
	in := validInput()
	in.Session, in.CWD = "remote:s2", "/tmp"
	if _, err := svc.Create(a, in); err == nil {
		t.Fatal("cwd overrode the explicit target")
	}
	foreign, err := svc.Create(b, in)
	if err != nil {
		t.Fatal(err)
	}
	id := foreign.Definition.ID
	views, _, err := svc.ListWithWarnings(a)
	if err != nil || len(views) != 1 || views[0].Definition.ID != h.id {
		t.Fatalf("views = %+v, err = %v", views, err)
	}
	if _, err := svc.Get(a, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign get = %v", err)
	}
	if _, err := svc.Runs(a, id, 1, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign runs = %v", err)
	}
	if err := svc.Update(a, id, validInput()); err == nil {
		t.Fatal("imported foreign job")
	}
	in.Session, in.CWD = SessionFresh, "/other"
	if err := svc.Update(a, h.id, in); err == nil {
		t.Fatal("exported local job")
	}
	h.ad.targets["remote:s2"] = Target{Exists: true}
	if _, err := svc.RunNow(a, id); err == nil || len(h.ad.starts) != 0 {
		t.Fatalf("foreign run = %v, starts = %+v", err, h.ad.starts)
	}
	if err := svc.Delete(a, id); err == nil {
		t.Fatal("deleted foreign job")
	}
	if err := svc.Update(a, h.id, validInput()); err != nil {
		t.Fatal(err)
	}
	view, err := svc.Get(a, h.id)
	if err != nil || view.Definition.CreatedBy != def.CreatedBy || view.Definition.Session != SessionSticky {
		t.Fatalf("replacement = %+v, err = %v", view, err)
	}
	if _, err := svc.RunNow(a, h.id); err != nil || len(h.ad.creates) != 1 || !h.state(t).LastSlot.Equal(baseNow.Add(-time.Hour)) {
		t.Fatalf("manual launch = %+v, err = %v", h.ad.creates, err)
	}
	if err := h.store.Save(emptyState()); err != nil {
		t.Fatal(err)
	}
	svc = NewService(h.dir, h.store, NewLoop(h.dir, h.store, h.ad))
	h.ad.projects["/tmp"], h.ad.projects["remote:s2"] = projectB, projectA
	if _, err := svc.Get(b, h.id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("replacement lost original scope: %v", err)
	}
	if _, err := svc.Get(a, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("created job lost original scope: %v", err)
	}
	if _, err := svc.Get(h.ctx, id); err != nil {
		t.Fatal(err)
	}
	h.ad.projects["remote:s2"] = projectB
	if err := svc.Delete(b, id); err != nil {
		t.Fatal(err)
	}
}

func TestProjectViewsFilterBeforePagingAndRejectForeignWork(t *testing.T) {
	def := testDef("retargeted")
	def.Session = SessionFresh
	for _, live := range []string{"pending", "active"} {
		t.Run(live, func(t *testing.T) {
			js := &JobState{TargetSession: "remote:old", FailStreak: 2,
				Runs:    []Run{{Ref: "remote:old"}, {Ref: "local:manager"}, {Ref: "local:mine", RunID: "r2"}, {}, {Ref: "local:mine", RunID: "r1"}},
				Notices: []Notice{{Ref: "remote:old"}, {Ref: "local:mine"}}}
			if live == "pending" {
				js.Pending = &PendingAttempt{Ref: "remote:old"}
			} else {
				js.ActiveRun = runningRun(baseNow, baseNow)
				js.ActiveRun.Ref = "remote:old"
			}
			svc, h := newService(t, &def, js)
			h.ad.projects = map[string]appwire.SessionCallerScope{"/tmp": projectA, "remote:old": projectB, "local:mine": projectA, "local:manager": projectA}
			h.ad.manager = "local:manager"
			ctx := WithProject(h.ctx, projectA)
			view, err := svc.Get(ctx, h.id)
			if err != nil || view.Pending != nil || view.ActiveRun != nil || view.TargetSession != "" || view.FailStreak != 0 || view.LastRun == nil || view.LastRun.RunID != "r2" || view.LastNotice == nil || view.LastNotice.Ref != "local:mine" {
				t.Fatalf("scoped view = %+v, err = %v", view, err)
			}
			page, err := svc.Runs(ctx, h.id, 1, 1)
			if err != nil || len(page) != 1 || page[0].RunID != "r1" {
				t.Fatalf("scoped page = %+v, err = %v", page, err)
			}
			if err := svc.Update(ctx, h.id, validInput()); err == nil {
				t.Fatal("changed job affecting foreign work")
			}
			if _, err := svc.RunNow(ctx, h.id); err == nil {
				t.Fatal("ran job over foreign work")
			}
			if err := svc.Delete(ctx, h.id); err == nil {
				t.Fatal("removed job affecting foreign work")
			}
			view, err = svc.Get(h.ctx, h.id)
			if err != nil || view.Definition.Session != SessionFresh || view.LastRun.Ref != "remote:old" || len(h.ad.interrupts)+len(h.ad.creates) != 0 {
				t.Fatalf("unexpected changes: %+v, %v", view, err)
			}
		})
	}
}

func TestProjectSeesAutoPauseAfterHistoryPruning(t *testing.T) {
	def := testDef("operator")
	def.KeepRuns = 1
	svc, h := newService(t, &def, &JobState{LastSlot: baseNow.Add(-time.Hour)})
	h.ad.projects = map[string]appwire.SessionCallerScope{def.CWD: projectA}
	h.ad.createFn = func(LaunchInput) (LaunchResult, error) { return LaunchResult{}, ErrLaunchRejected }
	ctx := WithProject(h.ctx, projectA)
	for i := 0; i <= failStreakLimit; i++ {
		h.ad.setNow(baseNow.Add(time.Duration(i) * time.Hour))
		mustTick(t, h)
	}
	if js := h.state(t); len(h.ad.creates) != failStreakLimit || len(js.Runs) != 1 || js.PausedBy != PausedByFailStreak {
		t.Fatalf("launches=%d state=%+v", len(h.ad.creates), js)
	}
	view, err := svc.Get(ctx, h.id)
	if err != nil || view.PausedBy != PausedByFailStreak || view.LastRun == nil || view.LastRun.Status != StatusFailed {
		t.Fatalf("project view=%+v err=%v", view, err)
	}
	if err := svc.SetEnabled(ctx, h.id, true); err != nil {
		t.Fatal(err)
	}
	views, _, err := svc.ListWithWarnings(ctx)
	if err != nil || len(views) != 1 || views[0].PausedBy != "" || views[0].FailStreak != 0 {
		t.Fatalf("enabled views=%+v err=%v", views, err)
	}
}

func TestProjectReadsRequireVerifiableStickyState(t *testing.T) {
	def := testDef("sticky")
	svc, h := newService(t, &def, &JobState{TargetSession: "remote:old"})
	h.ad.projects = map[string]appwire.SessionCallerScope{"/tmp": projectA, "local:s1": projectA, "remote:old": projectB}
	ctx := WithProject(h.ctx, projectA)
	explicit := testDef("explicit")
	explicit.Session = "local:s1"
	h.rewriteDefinition(t, explicit, baseNow)
	if err := os.WriteFile(filepath.Join(h.dir, "state.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	views, _, err := svc.ListWithWarnings(ctx)
	if err != nil || len(views) != 1 || views[0].Definition.ID != explicit.ID {
		t.Fatalf("visible jobs = %+v, err = %v", views, err)
	}
	if _, err := svc.Get(ctx, h.id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unverified binding: %v", err)
	}
}

func TestCreateMintsIDAndWritesDefinition(t *testing.T) {
	svc, h := newService(t, &Definition{ID: "seed"}, nil)
	view, err := svc.Create(context.Background(), validInput())
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if !jobIDPattern.MatchString(view.Definition.ID) {
		t.Fatalf("id = %q", view.Definition.ID)
	}
	if !view.Definition.Enabled || view.Definition.Name != "morning" {
		t.Fatalf("definition = %+v", view.Definition)
	}
	if len(view.NextOccurrences) != nextOccurrencesCount {
		t.Fatalf("next occurrences = %d", len(view.NextOccurrences))
	}
	if _, err := os.Stat(filepath.Join(h.dir, view.Definition.ID+".toml")); err != nil {
		t.Fatalf("definition file missing: %v", err)
	}
	js := h.stateFor(t, view.Definition.ID)
	if js == nil || js.PausedBy != "" || !js.LastSlot.Equal(baseNow) {
		t.Fatalf("state = %+v", js)
	}
}

func TestProjectRecoversStickyRunAtCreationTime(t *testing.T) {
	for _, edit := range []string{"unchanged", "changed launch", "disabled"} {
		t.Run(edit, func(t *testing.T) {
			seed := testDef("seed")
			seed.Enabled = false
			svc, h := newService(t, &seed, nil)
			h.ad.projects = map[string]appwire.SessionCallerScope{"/tmp": projectA, "local:s1": projectA}
			ctx := WithProject(h.ctx, projectA)
			in := validInput()
			view, err := svc.Create(ctx, in)
			if err != nil {
				t.Fatal(err)
			}
			id := view.Definition.ID
			h.ad.createFn = func(LaunchInput) (LaunchResult, error) { return LaunchResult{}, context.DeadlineExceeded }
			if _, err := svc.RunNow(ctx, id); !errors.Is(err, context.DeadlineExceeded) || len(h.ad.creates) != 1 {
				t.Fatalf("RunNow: err=%v launches=%+v", err, h.ad.creates)
			}
			switch edit {
			case "changed launch":
				in.Model = "another-model"
				err = svc.Update(ctx, id, in)
			case "disabled":
				err = svc.SetEnabled(ctx, id, false)
			}
			if err != nil {
				t.Fatal(err)
			}
			h.ad.launchFn = func(key string) (LaunchResult, string, error) {
				if key != h.ad.creates[0].ClientMutationID {
					t.Fatalf("unexpected creation key %q", key)
				}
				return LaunchResult{Ref: "local:s1", TurnID: "accepted"}, "initial", nil
			}
			h.loop = NewLoop(h.dir, h.store, h.ad)
			h.ad.setNow(baseNow.Add(time.Minute))
			mustTick(t, h)
			js := h.stateFor(t, id)
			if js.ActiveRun == nil || js.ActiveRun.TurnID != "accepted" || js.Pending != nil {
				t.Fatalf("recovered state=%+v", js)
			}
			if edit != "unchanged" {
				if js.TargetSession != "" {
					t.Fatalf("edited job inherited %q", js.TargetSession)
				}
				return
			}
			h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1"}
			mustTick(t, h)
			if _, err := h.loop.RunNow(ctx, id); err != nil || len(h.ad.creates) != 1 || len(h.ad.starts) != 1 || h.ad.starts[0].Ref != "local:s1" {
				t.Fatalf("next run: err=%v launches=%+v starts=%+v binding=%q", err, h.ad.creates, h.ad.starts, js.TargetSession)
			}
		})
	}
}

func TestCreateDisabledWritesDisabledDefinition(t *testing.T) {
	svc, h := newService(t, &Definition{ID: "seed"}, nil)
	in := validInput()
	disabled := false
	in.Enabled = &disabled
	view, err := svc.Create(context.Background(), in)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	js := h.stateFor(t, view.Definition.ID)
	if js == nil || js.PausedBy != "" {
		t.Fatalf("state = %+v", js)
	}
	if view.Definition.Enabled {
		t.Fatalf("definition should be disabled")
	}
}

func TestCreateRejectsInvalidInput(t *testing.T) {
	svc, _ := newService(t, &Definition{ID: "seed"}, nil)
	in := validInput()
	in.CWD = "relative"
	if _, err := svc.Create(context.Background(), in); !errors.Is(err, ErrValidation) {
		t.Fatalf("err = %v, want ErrValidation", err)
	}
}

func TestUpdatePreservesProvenance(t *testing.T) {
	def := testDef("job")
	def.CreatedBy = "user"
	def.CreatedAt = baseNow.Add(-72 * time.Hour)
	svc, h := newService(t, &def, &JobState{LastSlot: baseNow.Add(-time.Hour)})
	in := validInput()
	in.Name = "renamed"
	if err := svc.Update(context.Background(), "job", in); err != nil {
		t.Fatalf("update: %v", err)
	}
	got, err := LoadDefinition(filepath.Join(h.dir, "job.toml"))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got.Name != "renamed" || got.CreatedBy != "user" || !got.CreatedAt.Equal(def.CreatedAt) {
		t.Fatalf("definition = %+v", got)
	}
	js := h.state(t)
	if !js.LastSlot.Equal(baseNow.Add(-time.Hour)) {
		t.Fatalf("last slot = %v, want unchanged", js.LastSlot)
	}
}

func TestUpdateEnablingClearsStreakAndRebases(t *testing.T) {
	def := testDef("job")
	def.Enabled = false
	js := &JobState{LastSlot: baseNow.Add(-8 * time.Hour), FailStreak: 5, PausedBy: PausedByFailStreak}
	svc, h := newService(t, &def, js)
	// Omitting Enabled preserves existing disabled state without clearing streak.
	if err := svc.Update(context.Background(), "job", validInput()); err != nil {
		t.Fatalf("update (omit enabled): %v", err)
	}
	if loaded, _ := LoadDefinition(filepath.Join(h.dir, "job.toml")); loaded.Enabled {
		t.Fatal("omitting Enabled unexpectedly re-enabled a disabled job")
	}
	in := validInput()
	en := true
	in.Enabled = &en
	if err := svc.Update(context.Background(), "job", in); err != nil {
		t.Fatalf("update (enabled=true): %v", err)
	}
	got := h.state(t)
	if got.FailStreak != 0 || got.PausedBy != "" || !got.LastSlot.Equal(baseNow) {
		t.Fatalf("state = %+v", got)
	}
	loaded, _ := LoadDefinition(filepath.Join(h.dir, "job.toml"))
	if !loaded.Enabled {
		t.Fatal("definition not enabled")
	}
}

func TestSetEnabledTogglesPauseAndRebases(t *testing.T) {
	def := testDef("job")
	def.Enabled = false
	js := &JobState{LastSlot: baseNow.Add(-8 * time.Hour), FailStreak: 3, PausedBy: PausedByFailStreak}
	svc, h := newService(t, &def, js)
	if err := svc.SetEnabled(context.Background(), "job", true); err != nil {
		t.Fatalf("enable: %v", err)
	}
	got := h.state(t)
	if got.FailStreak != 0 || got.PausedBy != "" || !got.LastSlot.Equal(baseNow) {
		t.Fatalf("after enable = %+v", got)
	}
	if err := svc.SetEnabled(context.Background(), "job", false); err != nil {
		t.Fatalf("disable: %v", err)
	}
	got = h.state(t)
	if got.PausedBy != "" {
		t.Fatalf("after disable paused_by = %q", got.PausedBy)
	}
	loaded, _ := LoadDefinition(filepath.Join(h.dir, "job.toml"))
	if loaded.Enabled {
		t.Fatal("definition still enabled")
	}
}

func TestSetEnabledDisableCancelsPendingAttemptWithBlockedNotice(t *testing.T) {
	def := testDef("job")
	js := &JobState{
		LastSlot: baseNow.Add(-time.Hour),
		Pending:  &PendingAttempt{RunID: "run_pending", Slot: baseNow, Reason: ReasonQueuedBehindAsk, StartedAt: baseNow.Add(-time.Minute)},
		Notices:  []Notice{{Kind: NoticeKindQueuedBehindAsk, Slot: baseNow, At: baseNow.Add(-time.Minute), Reason: ReasonQueuedBehindAsk, RunID: "run_pending"}},
	}
	svc, h := newService(t, &def, js)
	if err := svc.SetEnabled(context.Background(), "job", false); err != nil {
		t.Fatalf("disable: %v", err)
	}
	got := h.state(t)
	if got.Pending != nil {
		t.Fatalf("pending after disable = %+v, want nil", got.Pending)
	}
	if len(got.Runs) != 1 || got.Runs[0].RunID != "run_pending" || got.Runs[0].Status != StatusCancelled ||
		got.Runs[0].Reason != ReasonDisabled || !got.Runs[0].Slot.Equal(baseNow) || !got.Runs[0].EndedAt.Equal(baseNow) {
		t.Fatalf("runs = %+v, want cancelled pending outcome", got.Runs)
	}
	if len(got.Notices) != 2 || got.Notices[0].Kind != NoticeKindBlocked || got.Notices[0].Reason != ReasonDisabled ||
		got.Notices[0].RunID != "run_pending" || !got.Notices[0].Slot.Equal(baseNow) {
		t.Fatalf("notices = %+v, want newest blocked disabled notice", got.Notices)
	}
	if !got.LastSlot.Equal(baseNow) {
		t.Fatalf("last slot = %v, want pending slot %v", got.LastSlot, baseNow)
	}
	if got.ActiveRun != nil {
		t.Fatalf("active run changed on disable: %+v", got.ActiveRun)
	}
	loaded, err := LoadDefinition(filepath.Join(h.dir, "job.toml"))
	if err != nil {
		t.Fatalf("load definition: %v", err)
	}
	if loaded.Enabled {
		t.Fatal("definition still enabled")
	}
}

func TestSetEnabledRejectsBrokenTOML(t *testing.T) {
	svc, h := newService(t, &Definition{ID: "job"}, nil)
	if err := os.WriteFile(filepath.Join(h.dir, "job.toml"), []byte("not = ["), 0o600); err != nil {
		t.Fatal(err)
	}
	err := svc.SetEnabled(context.Background(), "job", true)
	if !errors.Is(err, ErrValidation) {
		t.Fatalf("err = %v, want ErrValidation", err)
	}
	data, _ := os.ReadFile(filepath.Join(h.dir, "job.toml"))
	if string(data) != "not = [" {
		t.Fatalf("broken file was rewritten: %q", data)
	}
}

func TestSetEnabledMissingJob(t *testing.T) {
	svc, _ := newService(t, &Definition{ID: "seed"}, nil)
	if err := svc.SetEnabled(context.Background(), "missing", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestDeleteRemovesFileAndCancelsRun(t *testing.T) {
	js := &JobState{ActiveRun: runningRun(baseNow.Add(-time.Hour), baseNow.Add(-time.Minute))}
	svc, h := newService(t, new(testDef("job")), js)
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", ActiveTurnID: "t1"}
	if err := svc.Delete(context.Background(), "job"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := os.Stat(filepath.Join(h.dir, "job.toml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("file still present: %v", err)
	}
	if len(h.ad.interrupts) != 1 {
		t.Fatalf("interrupts = %v, want 1 interrupt on active turn", h.ad.interrupts)
	}
	st, err := h.store.Load()
	if err != nil {
		t.Fatalf("store.Load: %v", err)
	}
	if _, exists := st.Jobs["job"]; exists {
		t.Fatalf("state.json still holds deleted job: %+v", st.Jobs["job"])
	}
}

func TestDeleteMissingFileReturnsNotFound(t *testing.T) {
	js := &JobState{ActiveRun: runningRun(baseNow.Add(-time.Hour), baseNow.Add(-time.Minute))}
	svc, h := newService(t, new(testDef("job")), js)
	if err := os.Remove(filepath.Join(h.dir, "job.toml")); err != nil {
		t.Fatal(err)
	}
	if err := svc.Delete(context.Background(), "job"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete err = %v, want ErrNotFound", err)
	}
	got := h.state(t)
	if got.ActiveRun == nil {
		t.Fatalf("active run cleared without a delete")
	}
}

func TestDeleteErrors(t *testing.T) {
	svc, _ := newService(t, &Definition{ID: "job"}, nil)
	if err := svc.Delete(context.Background(), "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing err = %v", err)
	}
	if err := svc.Delete(context.Background(), "BAD ID"); !errors.Is(err, ErrValidation) {
		t.Fatalf("bad id err = %v", err)
	}
}

func TestListWithWarningsReportsBrokenFiles(t *testing.T) {
	svc, h := newService(t, new(testDef("job")), nil)
	broken := filepath.Join(h.dir, "broken.toml")
	if err := os.WriteFile(broken, []byte("not = ["), 0o600); err != nil {
		t.Fatal(err)
	}
	views, warnings, err := svc.ListWithWarnings(context.Background())
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(views) != 1 || views[0].Definition.ID != "job" {
		t.Fatalf("views = %+v", views)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], broken) {
		t.Fatalf("warnings = %v", warnings)
	}
}

func TestGetAndRuns(t *testing.T) {
	runs := make([]Run, 5)
	for i := range runs {
		runs[i] = Run{RunID: NewRunID(), Slot: baseNow.Add(time.Duration(-i) * time.Hour), Status: StatusSucceeded}
	}
	svc, _ := newService(t, new(testDef("job")), &JobState{Runs: runs})
	view, err := svc.Get(context.Background(), "job")
	if err != nil || view.Definition.ID != "job" {
		t.Fatalf("get = %+v err = %v", view, err)
	}
	page, err := svc.Runs(context.Background(), "job", 2, 1)
	if err != nil || len(page) != 2 || page[0].RunID != runs[1].RunID || page[1].RunID != runs[2].RunID {
		t.Fatalf("page = %+v err = %v", page, err)
	}
	if _, err := svc.Runs(context.Background(), "job", -1, 0); !errors.Is(err, ErrValidation) {
		t.Fatalf("negative limit err = %v", err)
	}
	all, err := svc.Runs(context.Background(), "job", 0, 0)
	if err != nil || len(all) != 5 {
		t.Fatalf("default limit = %+v err = %v", all, err)
	}
	if _, err := svc.Runs(context.Background(), "missing", 10, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing runs err = %v", err)
	}
}

func TestGetExposesPendingAttemptAndLatestNotice(t *testing.T) {
	js := &JobState{
		Pending: &PendingAttempt{RunID: "run_p", Slot: baseNow, Reason: ReasonQueuedBehindAsk, StartedAt: baseNow.Add(-time.Minute)},
		Notices: []Notice{
			{Kind: NoticeKindQueuedBehindAsk, Slot: baseNow, At: baseNow, Reason: ReasonQueuedBehindAsk, RunID: "run_p"},
			{Kind: NoticeKindDelivered, Slot: baseNow.Add(-time.Hour), At: baseNow.Add(-time.Hour)},
		},
	}
	svc, _ := newService(t, new(testDef("job")), js)
	view, err := svc.Get(context.Background(), "job")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if view.Pending == nil || view.Pending.RunID != "run_p" || view.Pending.Reason != ReasonQueuedBehindAsk {
		t.Fatalf("pending = %+v, want queued pending attempt", view.Pending)
	}
	if view.LastNotice == nil || view.LastNotice.Kind != NoticeKindQueuedBehindAsk || view.LastNotice.Reason != ReasonQueuedBehindAsk {
		t.Fatalf("last notice = %+v, want queued notice", view.LastNotice)
	}
	view.Pending.Reason = "mutated"
	view.LastNotice.Kind = "mutated"
	if js.Pending.Reason != ReasonQueuedBehindAsk || js.Notices[0].Kind != NoticeKindQueuedBehindAsk {
		t.Fatal("view shares pending/notice storage with state")
	}
}

func TestRunNowThroughService(t *testing.T) {
	h := newHarness(t, testDef("job"), &JobState{LastSlot: baseNow.Add(-time.Hour), TargetSession: "local:s1"})
	h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1"}
	svc := NewService(h.dir, h.store, h.loop)
	run, err := svc.RunNow(context.Background(), "job")
	if err != nil || run.Status != StatusRunning {
		t.Fatalf("run = %+v err = %v", run, err)
	}
	if _, err := svc.RunNow(context.Background(), "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing err = %v", err)
	}
}

func TestWrittenDefinitionRoundTrips(t *testing.T) {
	def := testDef("job")
	def.Grace = 90 * time.Minute
	def.MaxRun = 2 * time.Hour
	def.KeepRuns = 7
	_, h := newService(t, &def, nil)
	got, err := LoadDefinition(filepath.Join(h.dir, "job.toml"))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got.Grace != def.Grace || got.MaxRun != def.MaxRun || got.KeepRuns != def.KeepRuns {
		t.Fatalf("round trip = %+v", got)
	}
}

func TestDeleteRemovesStateEntryAndCancelPreservesKeepRunsAndOutcome(t *testing.T) {
	t.Run("Cancel_preserves_KeepRuns_and_already_completed_outcome", func(t *testing.T) {
		def := testDef("job")
		def.KeepRuns = 2
		js := &JobState{
			LastSlot:      baseNow.Add(-time.Hour),
			TargetSession: "local:s1",
			ActiveRun: &Run{
				RunID: "run_live", Slot: baseNow.Add(-time.Minute), Ref: "local:s1",
				SessionID: "s1", InstanceID: "i1", TurnID: "t1", Status: StatusRunning, StartedAt: baseNow.Add(-time.Minute),
			},
			Runs: []Run{
				{RunID: "r2", Status: StatusSucceeded, EndedAt: baseNow.Add(-2 * time.Hour)},
				{RunID: "r1", Status: StatusSucceeded, EndedAt: baseNow.Add(-3 * time.Hour)},
			},
		}
		_, h := newService(t, &def, js)
		h.ad.targets["local:s1"] = Target{Exists: true, InstanceID: "i1", ActiveTurnID: ""}
		h.ad.pollFn = func(_, _, _ string) (RunStatus, error) { return RunStatus{Status: StatusSucceeded}, nil }

		if err := h.loop.Cancel(context.Background(), "job"); err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		got := h.state(t)
		if got.ActiveRun != nil {
			t.Fatalf("ActiveRun = %+v, want nil", got.ActiveRun)
		}
		if len(got.Runs) != 2 {
			t.Fatalf("len(Runs) = %d, want 2 (KeepRuns must prune on Cancel)", len(got.Runs))
		}
		if got.Runs[0].RunID != "run_live" || got.Runs[0].Status != StatusSucceeded {
			t.Fatalf("Runs[0] = %+v, want run_live preserved as StatusSucceeded", got.Runs[0])
		}
	})

	t.Run("Delete_removes_state_entry_so_recreated_id_starts_clean", func(t *testing.T) {
		def := testDef("morning")
		js := &JobState{
			LastSlot:      baseNow.Add(-time.Hour),
			TargetSession: "local:s-old",
			Runs:          []Run{{RunID: "r1", Status: StatusSucceeded, EndedAt: baseNow.Add(-time.Hour)}},
		}
		svc, h := newService(t, &def, js)
		if err := svc.Delete(context.Background(), "morning"); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		st, err := h.store.Load()
		if err != nil {
			t.Fatalf("store.Load: %v", err)
		}
		if _, exists := st.Jobs["morning"]; exists {
			t.Fatalf("state.json still contains deleted job entry: %+v", st.Jobs["morning"])
		}
	})
}

func TestCreateSerializesWithTickPass(t *testing.T) {
	def := testDef("running-job")
	js := &JobState{
		LastSlot: baseNow,
		ActiveRun: &Run{
			RunID: "run_1", Slot: baseNow.Add(-2 * time.Minute), Ref: "local:s1",
			SessionID: "s1", InstanceID: "i1", TurnID: "t1", Status: StatusRunning, StartedAt: baseNow.Add(-2 * time.Minute),
		},
	}
	svc, h := newService(t, &def, js)

	inPoll := make(chan struct{})
	releasePoll := make(chan struct{})
	h.ad.pollFn = func(_, _, _ string) (RunStatus, error) {
		close(inPoll)
		<-releasePoll
		return RunStatus{Status: StatusSucceeded}, nil
	}

	tickDone := make(chan error, 1)
	go func() { tickDone <- h.loop.Tick(context.Background()) }()
	<-inPoll

	createDone := make(chan error, 1)
	var created JobView
	go func() {
		var err error
		created, err = svc.Create(context.Background(), JobInput{
			Name: "New Job", Cron: "0 9 * * *", Timezone: "UTC",
			Model: "openai/gpt-5.2", CWD: "/tmp", Prompt: "hello",
		})
		createDone <- err
	}()

	select {
	case err := <-createDone:
		close(releasePoll)
		<-tickDone
		t.Fatalf("Service.Create completed while Tick held passSem (err=%v); state transaction raced Tick", err)
	case <-time.After(75 * time.Millisecond):
	}

	close(releasePoll)
	if err := <-tickDone; err != nil {
		t.Fatalf("Tick: %v", err)
	}
	if err := <-createDone; err != nil {
		t.Fatalf("Create: %v", err)
	}
	st, err := h.store.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if st.Jobs["running-job"] == nil || st.Jobs["running-job"].ActiveRun != nil || len(st.Jobs["running-job"].Runs) != 1 {
		t.Fatalf("running-job state = %+v, want completed run preserved", st.Jobs["running-job"])
	}
	if st.Jobs[created.Definition.ID] == nil {
		t.Fatalf("new job %q missing from state.json", created.Definition.ID)
	}
}

func TestUpdateLoweringKeepRunsTrimsHistoryWithoutEnableTransition(t *testing.T) {
	def := testDef("trim-job")
	def.KeepRuns = 5
	lastSlot := baseNow.Add(-time.Hour)
	js := &JobState{
		LastSlot: lastSlot,
		PausedBy: PausedByFailStreak,
		Runs: []Run{
			{RunID: "r5", Status: StatusSucceeded, EndedAt: baseNow.Add(-1 * time.Minute)},
			{RunID: "r4", Status: StatusSucceeded, EndedAt: baseNow.Add(-2 * time.Minute)},
			{RunID: "r3", Status: StatusSucceeded, EndedAt: baseNow.Add(-3 * time.Minute)},
			{RunID: "r2", Status: StatusSucceeded, EndedAt: baseNow.Add(-4 * time.Minute)},
			{RunID: "r1", Status: StatusSucceeded, EndedAt: baseNow.Add(-5 * time.Minute)},
		},
	}
	svc, h := newService(t, &def, js)

	keep := 2
	if err := svc.Update(context.Background(), "trim-job", JobInput{
		Name: def.Name, Cron: def.Cron, Timezone: def.Timezone, Session: def.Session,
		Model: def.Model, CWD: def.CWD, Prompt: def.Prompt, KeepRuns: &keep,
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}
	runs, err := svc.Runs(context.Background(), "trim-job", 20, 0)
	if err != nil {
		t.Fatalf("Runs: %v", err)
	}
	if len(runs) != 2 || runs[0].RunID != "r5" || runs[1].RunID != "r4" {
		t.Fatalf("Runs after lowering keep_runs = %+v, want [r5 r4]", runs)
	}
	got := h.state(t)
	if got.PausedBy != PausedByFailStreak || !got.LastSlot.Equal(lastSlot) {
		t.Fatalf("state after trim = %+v, want PausedBy and LastSlot preserved", got)
	}
}

func TestDeletePreservesDefinitionWhenStateIsReadOnly(t *testing.T) {
	def := testDef("keep-me")
	svc, h := newService(t, &def, &JobState{LastSlot: baseNow.Add(-time.Hour)})
	if err := os.WriteFile(filepath.Join(h.dir, "state.json"), []byte(`{"version":99,"jobs":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := svc.Delete(context.Background(), "keep-me"); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("Delete on unsupported state = %v, want ErrReadOnly", err)
	}
	if _, err := os.Stat(filepath.Join(h.dir, "keep-me.toml")); err != nil {
		t.Fatalf("definition file removed before state check failed: %v", err)
	}
}

func TestRunsClampsMaxIntLimitWithoutOverflow(t *testing.T) {
	def := testDef("paged")
	js := &JobState{
		LastSlot: baseNow,
		Runs: []Run{
			{RunID: "r3", Status: StatusSucceeded, EndedAt: baseNow.Add(-1 * time.Minute)},
			{RunID: "r2", Status: StatusSucceeded, EndedAt: baseNow.Add(-2 * time.Minute)},
			{RunID: "r1", Status: StatusSucceeded, EndedAt: baseNow.Add(-3 * time.Minute)},
		},
	}
	svc, _ := newService(t, &def, js)

	runs, err := svc.Runs(context.Background(), "paged", math.MaxInt, 1)
	if err != nil {
		t.Fatalf("Runs(MaxInt, 1): %v", err)
	}
	if len(runs) != 2 || runs[0].RunID != "r2" || runs[1].RunID != "r1" {
		t.Fatalf("Runs(MaxInt, 1) = %+v, want [r2 r1]", runs)
	}
}
