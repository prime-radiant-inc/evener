package schedule

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
)

func newTestService(t *testing.T, now time.Time) (string, *Store, *fakeAdapter, *Loop, *Service) {
	t.Helper()
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "state.json"))
	fake := newFakeAdapter(now)
	loop := NewLoop(dir, store, fake)
	svc := NewService(dir, store, loop)
	return dir, store, fake, loop, svc
}

func TestCreate_MintsJobIDAndWritesFile(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	dir, _, _, _, svc := newTestService(t, now)
	idRe := regexp.MustCompile(`^sch_[0-9a-hjkmnpqrstvwxyz]+$`)

	res, err := svc.Create(context.Background(), JobInput{
		Name:      "Morning review",
		Cron:      "30 8 * * *",
		Timezone:  "UTC",
		Model:     "anthropic/claude-sonnet-4.5",
		CWD:       "/srv/repo",
		Prompt:    "check open PRs",
		CreatedBy: "user",
	})
	if err != nil {
		t.Fatalf("Create(user): %v", err)
	}
	if res.Outcome != CreateOutcomeCreated {
		t.Fatalf("Outcome = %q, want %q", res.Outcome, CreateOutcomeCreated)
	}
	id := res.Job.Definition.ID
	if !idRe.MatchString(id) {
		t.Fatalf("minted id %q does not match %s", id, idRe)
	}
	if res.Job.Definition.CreatedBy != "user" {
		t.Errorf("CreatedBy = %q, want user", res.Job.Definition.CreatedBy)
	}
	if !res.Job.Definition.Enabled {
		t.Errorf("Enabled = false, want default true")
	}
	if res.Job.Definition.Session != SessionSticky {
		t.Errorf("Session = %q, want %q", res.Job.Definition.Session, SessionSticky)
	}
	if len(res.Job.NextOccurrences) != 3 {
		t.Fatalf("NextOccurrences len = %d, want 3", len(res.Job.NextOccurrences))
	}

	path := filepath.Join(dir, id+".toml")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Errorf("file mode = %04o, want 0600", got)
	}
	if res.Job.ContentHash != fileSHA256(t, path) {
		t.Errorf("ContentHash = %q, want %q", res.Job.ContentHash, fileSHA256(t, path))
	}

	loaded, err := LoadDefinition(path)
	if err != nil {
		t.Fatalf("LoadDefinition(%s): %v", path, err)
	}
	if loaded.ID != id || loaded.CreatedBy != "user" || loaded.Name != "Morning review" || !loaded.CreatedAt.Equal(now) {
		t.Fatalf("reloaded definition = %+v", loaded)
	}

	// Verify caller identity passed by the Manager tool transport is preserved.
	creator := "model:local:01J8Z4K7Q2"
	resModel, err := svc.Create(context.Background(), JobInput{
		Cron:      "0 10 * * *",
		Timezone:  "UTC",
		Model:     "anthropic/claude-sonnet-4.5",
		CWD:       "/srv/repo",
		Prompt:    "model created",
		CreatedBy: creator,
	})
	if err != nil {
		t.Fatalf("Create(model): %v", err)
	}
	if resModel.Job.Definition.CreatedBy != creator {
		t.Errorf("CreatedBy = %q, want %q", resModel.Job.Definition.CreatedBy, creator)
	}
	reloadedModel, err := LoadDefinition(filepath.Join(dir, resModel.Job.Definition.ID+".toml"))
	if err != nil {
		t.Fatalf("reload model job: %v", err)
	}
	if reloadedModel.CreatedBy != creator {
		t.Errorf("reloaded CreatedBy = %q, want %q", reloadedModel.CreatedBy, creator)
	}
}

func TestCreate_DeclarationKeyUpserts(t *testing.T) {
	t.Parallel()

	t.Run("preserves_disabled_and_fail_streak_when_omitted", func(t *testing.T) {
		t.Parallel()

		now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
		dir, store, _, _, svc := newTestService(t, now)

		first, err := svc.Create(context.Background(), JobInput{
			Name:           "PR review v1",
			DeclarationKey: "pr-review",
			Cron:           "0 8 * * *",
			Timezone:       "UTC",
			Model:          "anthropic/claude-sonnet-4.5",
			CWD:            "/srv/repo",
			Prompt:         "v1",
			Enabled:        new(false),
			CreatedBy:      "model:local:01J8Z4K7Q2",
		})
		if err != nil {
			t.Fatalf("first Create: %v", err)
		}
		if first.Outcome != CreateOutcomeCreated {
			t.Fatalf("first Outcome = %q, want %q", first.Outcome, CreateOutcomeCreated)
		}
		jobID := first.Job.Definition.ID

		// Seed a non-zero fail_streak in state.
		if err := store.Save(State{
			Version: StateVersion,
			Jobs: map[string]*JobState{
				jobID: {
					LastSlot:       now,
					FailStreak:     3,
					PausedBy:       PausedByUser,
					PausedFileHash: first.Job.ContentHash,
				},
			},
		}); err != nil {
			t.Fatalf("seed state: %v", err)
		}

		// Second create with same declaration_key and Enabled omitted must update
		// the same job and preserve enabled=false and fail_streak=3.
		second, err := svc.Create(context.Background(), JobInput{
			Name:           "PR review v2",
			DeclarationKey: "pr-review",
			Cron:           "30 8 * * *",
			Timezone:       "UTC",
			Model:          "anthropic/claude-sonnet-4.5",
			CWD:            "/srv/repo",
			Prompt:         "v2",
			CreatedBy:      "user",
		})
		if err != nil {
			t.Fatalf("second Create: %v", err)
		}
		if second.Outcome != CreateOutcomeUpdated {
			t.Fatalf("second Outcome = %q, want %q", second.Outcome, CreateOutcomeUpdated)
		}
		if second.Job.Definition.ID != jobID {
			t.Fatalf("upserted ID = %q, want %q", second.Job.Definition.ID, jobID)
		}
		if second.Job.Definition.Enabled {
			t.Errorf("upserted Enabled = true, want preserved false")
		}
		if second.Job.Definition.Prompt != "v2" || second.Job.Definition.Cron != "30 8 * * *" {
			t.Errorf("upserted fields not updated: %+v", second.Job.Definition)
		}
		if second.Job.FailStreak != 3 {
			t.Errorf("upserted FailStreak = %d, want preserved 3", second.Job.FailStreak)
		}

		defs, errs := LoadDir(dir)
		if len(errs) != 0 || len(defs) != 1 {
			t.Fatalf("LoadDir after upsert: defs=%d errs=%v, want 1 def and 0 errs", len(defs), errs)
		}
	})

	t.Run("preserves_fail_streak_pause_and_rewrites_paused_file_hash", func(t *testing.T) {
		t.Parallel()

		now := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
		dir, store, fake, loop, svc := newTestService(t, now)

		created, err := svc.Create(context.Background(), JobInput{
			DeclarationKey: "nightly-sync",
			Cron:           "0 * * * *",
			Timezone:       "UTC",
			Model:          "anthropic/claude-sonnet-4.5",
			CWD:            "/srv/repo",
			Prompt:         "sync v1",
			CreatedBy:      "user",
		})
		if err != nil {
			t.Fatalf("initial Create: %v", err)
		}
		jobID := created.Job.Definition.ID
		oldHash := created.Job.ContentHash

		if err := store.Save(State{
			Version: StateVersion,
			Jobs: map[string]*JobState{
				jobID: {
					LastSlot:       now,
					FailStreak:     5,
					PausedBy:       PausedByFailStreak,
					PausedFileHash: oldHash,
					RepairSentAt:   now.Add(time.Minute),
					RepairsTotal:   1,
				},
			},
		}); err != nil {
			t.Fatalf("seed paused state: %v", err)
		}

		// Upsert without setting Enabled: file bytes change, so paused_file_hash
		// must be rewritten to the newly committed hash so Loop.Tick does NOT
		// treat the upsert itself as a hand edit that un-pauses the job.
		upserted, err := svc.Create(context.Background(), JobInput{
			DeclarationKey: "nightly-sync",
			Cron:           "0 * * * *",
			Timezone:       "UTC",
			Model:          "anthropic/claude-sonnet-4.5",
			CWD:            "/srv/repo",
			Prompt:         "sync v2",
			CreatedBy:      "user",
		})
		if err != nil {
			t.Fatalf("upsert Create: %v", err)
		}
		if upserted.Outcome != CreateOutcomeUpdated {
			t.Fatalf("Outcome = %q, want %q", upserted.Outcome, CreateOutcomeUpdated)
		}
		newHash := fileSHA256(t, filepath.Join(dir, jobID+".toml"))
		if newHash == oldHash {
			t.Fatalf("test setup: file hash did not change across upsert")
		}

		js := loadJobState(t, store, jobID)
		if js.PausedBy != PausedByFailStreak || js.FailStreak != 5 {
			t.Fatalf("upsert cleared pause: paused_by=%q streak=%d, want fail_streak / 5", js.PausedBy, js.FailStreak)
		}
		if js.PausedFileHash != newHash {
			t.Fatalf("paused_file_hash = %q, want committed hash %q", js.PausedFileHash, newHash)
		}

		// Next tick past 08:00 must NOT silently resume or fire the job.
		fake.setNow(time.Date(2026, 12, 7, 8, 5, 0, 0, time.UTC))
		if err := loop.Tick(context.Background()); err != nil {
			t.Fatalf("Tick after upsert: %v", err)
		}
		if len(fake.createCalls) != 0 {
			t.Fatalf("Tick silently resumed paused job after upsert: createCalls=%d", len(fake.createCalls))
		}
		js = loadJobState(t, store, jobID)
		if js.PausedBy != PausedByFailStreak || js.FailStreak != 5 {
			t.Fatalf("state after Tick = (paused_by=%q streak=%d), want preserved fail_streak / 5", js.PausedBy, js.FailStreak)
		}

		// Explicit enabled=true on upsert DOES resume and rebase last_slot to now.
		resumeAt := time.Date(2026, 12, 7, 8, 30, 0, 0, time.UTC)
		fake.setNow(resumeAt)
		resumed, err := svc.Create(context.Background(), JobInput{
			DeclarationKey: "nightly-sync",
			Cron:           "0 * * * *",
			Timezone:       "UTC",
			Model:          "anthropic/claude-sonnet-4.5",
			CWD:            "/srv/repo",
			Prompt:         "sync v3",
			Enabled:        new(true),
			CreatedBy:      "user",
		})
		if err != nil {
			t.Fatalf("explicit-enable upsert: %v", err)
		}
		if resumed.Outcome != CreateOutcomeUpdated {
			t.Fatalf("Outcome = %q, want %q", resumed.Outcome, CreateOutcomeUpdated)
		}
		js = loadJobState(t, store, jobID)
		if js.PausedBy != "" || js.FailStreak != 0 || !js.RepairSentAt.IsZero() || !js.LastSlot.Equal(resumeAt) {
			t.Fatalf("explicit-enable upsert did not clear pause/rebase: %+v", js)
		}
	})
}

func TestServiceDelete_RetriesCancellationWhenFileRemovedButActiveRunRemains(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	store := NewStore(filepath.Join(dir, "state.json"))
	const ref = "peer:sess-delete-retry"
	slot := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	writeJobFile(t, dir, "del-retry", `
name = "del-retry"
cron = "0 9 * * *"
timezone = "UTC"
session = "peer:sess-delete-retry"
prompt = "ping"
created_at = "2026-12-08T08:00:00Z"
`, slot.Add(-time.Hour))
	run := Run{
		RunID:      "run_del_retry",
		Slot:       slot,
		StartedAt:  slot,
		Status:     StatusRunning,
		SessionID:  "sess-delete-retry",
		InstanceID: "sess-delete-retry",
		TurnID:     "turn-delete-retry",
	}
	if err := store.Save(State{
		Version: StateVersion,
		Jobs: map[string]*JobState{
			"del-retry": {LastSlot: slot, ActiveRun: &run},
		},
	}); err != nil {
		t.Fatal(err)
	}

	fake := newFakeAdapter(slot.Add(time.Minute))
	fake.addTarget(ref, "sess-delete-retry", true)
	fake.setActiveTurn(ref, "turn-delete-retry")
	transientErr := errors.New("temporary peer hiccup")
	fake.onRead = func(string) (Target, error, bool) {
		return Target{}, transientErr, true
	}
	loop := NewLoop(dir, store, fake)
	svc := NewService(dir, store, loop)

	// Attempt 1: file is removed, cancel fails transiently -> returns error, ActiveRun remains.
	if err := svc.Delete(context.Background(), "del-retry"); !errors.Is(err, transientErr) {
		t.Fatalf("first Delete = %v, want transientErr", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "del-retry.toml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected del-retry.toml to be removed after first Delete, stat err = %v", err)
	}

	// Attempt 2: transient fault clears -> retry cancels the live run using persisted ActiveRun.Ref.
	fake.onRead = nil
	if err := svc.Delete(context.Background(), "del-retry"); err != nil {
		t.Fatalf("retry Delete = %v, want nil (cancellation retried)", err)
	}
	if len(fake.interruptCalls) != 1 || fake.interruptCalls[0].ref != ref {
		t.Fatalf("interruptCalls = %+v, want 1 interrupt on %q", fake.interruptCalls, ref)
	}
	if js := loadJobState(t, store, "del-retry"); js.ActiveRun != nil {
		t.Fatalf("ActiveRun after retry Delete = %+v, want nil", js.ActiveRun)
	}

	// Attempt 3: file AND ActiveRun are both gone -> ErrNotFound.
	if err := svc.Delete(context.Background(), "del-retry"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("third Delete = %v, want ErrNotFound", err)
	}
	// Never-existed job still returns ErrNotFound.
	if err := svc.Delete(context.Background(), "never-existed"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Delete(never-existed) = %v, want ErrNotFound", err)
	}
}

func TestUpdate_ReplacesWholeJob_ValidationShared(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	dir, store, fake, _, svc := newTestService(t, now)

	created, err := svc.Create(context.Background(), JobInput{
		Name:           "Initial",
		DeclarationKey: "key-a",
		Cron:           "0 8 * * *",
		Timezone:       "UTC",
		Session:        SessionSticky,
		Model:          "anthropic/claude-sonnet-4.5",
		Effort:         "high",
		CWD:            "/srv/repo",
		Prompt:         "initial prompt",
		Sandbox:        SandboxReadOnly,
		Grace:          "2h",
		MaxRun:         "15m",
		KeepRuns:       new(10),
		CreatedBy:      "model:local:01J8Z4K7Q2",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	id := created.Job.Definition.ID
	beforeBytes, err := os.ReadFile(filepath.Join(dir, id+".toml"))
	if err != nil {
		t.Fatalf("read initial file: %v", err)
	}

	// Second job claiming key-b so Update can be tested against duplicate declaration_key.
	if _, err := svc.Create(context.Background(), JobInput{
		DeclarationKey: "key-b",
		Cron:           "0 9 * * *",
		Timezone:       "UTC",
		Model:          "anthropic/claude-sonnet-4.5",
		CWD:            "/srv/repo",
		Prompt:         "other",
		CreatedBy:      "user",
	}); err != nil {
		t.Fatalf("Create second job: %v", err)
	}

	// Invalid updates rejected by shared validate without touching disk.
	invalidCases := []struct {
		name string
		in   JobInput
	}{
		{
			name: "invalid_cron",
			in: JobInput{
				Cron:     "0 0 8 * * *", // 6-field seconds rejected
				Timezone: "UTC",
				Model:    "anthropic/claude-sonnet-4.5",
				CWD:      "/srv/repo",
				Prompt:   "bad cron",
			},
		},
		{
			name: "local_timezone",
			in: JobInput{
				Cron:     "0 8 * * *",
				Timezone: "Local",
				Model:    "anthropic/claude-sonnet-4.5",
				CWD:      "/srv/repo",
				Prompt:   "bad tz",
			},
		},
		{
			name: "sandbox_with_explicit_ref",
			in: JobInput{
				Cron:     "0 8 * * *",
				Timezone: "UTC",
				Session:  "local:01J8Z4K7Q2",
				Sandbox:  SandboxReadOnly,
				Prompt:   "bad sandbox",
			},
		},
		{
			name: "duplicate_declaration_key",
			in: JobInput{
				DeclarationKey: "key-b",
				Cron:           "0 8 * * *",
				Timezone:       "UTC",
				Model:          "anthropic/claude-sonnet-4.5",
				CWD:            "/srv/repo",
				Prompt:         "dup key",
			},
		},
	}
	for _, tc := range invalidCases {
		if err := svc.Update(context.Background(), id, tc.in); !errors.Is(err, ErrValidation) {
			t.Errorf("%s: Update err = %v, want ErrValidation", tc.name, err)
		}
	}

	afterBadBytes, err := os.ReadFile(filepath.Join(dir, id+".toml"))
	if err != nil {
		t.Fatalf("read after invalid updates: %v", err)
	}
	if !bytes.Equal(afterBadBytes, beforeBytes) {
		t.Fatalf("invalid Update modified on-disk file")
	}

	// Whole-job replacement: omitted optional fields (Effort, Sandbox, Grace,
	// MaxRun, KeepRuns, DeclarationKey) are replaced/defaulted, not patched.
	// Also verify Update with enabled=true clears a streak pause.
	if err := store.Save(State{
		Version: StateVersion,
		Jobs: map[string]*JobState{
			id: {
				LastSlot:       now,
				FailStreak:     5,
				PausedBy:       PausedByFailStreak,
				PausedFileHash: created.Job.ContentHash,
				RepairSentAt:   now.Add(time.Minute),
			},
		},
	}); err != nil {
		t.Fatalf("seed paused state: %v", err)
	}
	updateAt := now.Add(30 * time.Minute)
	fake.setNow(updateAt)

	if err := svc.Update(context.Background(), id, JobInput{
		Name:     "Replaced",
		Cron:     "15 10 * * *",
		Timezone: "America/New_York",
		Session:  SessionFresh,
		Model:    "anthropic/claude-sonnet-4.5",
		CWD:      "/srv/other",
		Prompt:   "replaced prompt",
		Enabled:  new(true),
	}); err != nil {
		t.Fatalf("valid Update: %v", err)
	}

	got, err := svc.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("Get after Update: %v", err)
	}
	d := got.Definition
	if d.Name != "Replaced" || d.Cron != "15 10 * * *" || d.Timezone != "America/New_York" ||
		d.Session != SessionFresh || d.CWD != "/srv/other" || d.Prompt != "replaced prompt" {
		t.Fatalf("updated fields mismatch: %+v", d)
	}
	if d.Effort != "" || d.Sandbox != "" || d.DeclarationKey != "" {
		t.Errorf("omitted fields survived whole-job Update: effort=%q sandbox=%q key=%q", d.Effort, d.Sandbox, d.DeclarationKey)
	}
	if d.Grace != DefaultGrace || d.MaxRun != DefaultMaxRun || d.KeepRuns != DefaultKeepRuns {
		t.Errorf("defaults not reapplied on whole-job Update: grace=%v max_run=%v keep_runs=%d", d.Grace, d.MaxRun, d.KeepRuns)
	}
	if d.CreatedBy != "model:local:01J8Z4K7Q2" || !d.CreatedAt.Equal(now) {
		t.Errorf("creation metadata altered by Update: created_by=%q created_at=%v", d.CreatedBy, d.CreatedAt)
	}

	js := loadJobState(t, store, id)
	if js.PausedBy != "" || js.FailStreak != 0 || !js.RepairSentAt.IsZero() || !js.LastSlot.Equal(updateAt) {
		t.Fatalf("Update with enabled=true did not clear pause/rebase: %+v", js)
	}

	if err := svc.Update(context.Background(), "missing-job", JobInput{
		Cron:     "0 8 * * *",
		Timezone: "UTC",
		Model:    "anthropic/claude-sonnet-4.5",
		CWD:      "/srv/repo",
		Prompt:   "x",
	}); !errors.Is(err, ErrNotFound) {
		t.Errorf("Update(missing-job) = %v, want ErrNotFound", err)
	}
}

func TestDelete_InterruptsRunningOnly(t *testing.T) {
	t.Parallel()

	t.Run("pending_and_claimed_cancel_without_interrupt", func(t *testing.T) {
		t.Parallel()

		slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		dir, store, fake, _, svc := newTestService(t, slot.Add(time.Minute))

		baseTOML := `
cron = "0 8 * * *"
timezone = "UTC"
session = "sticky"
model = "anthropic/claude-sonnet-4.5"
cwd = "/srv/repo"
prompt = "work"
created_at = "2026-12-07T07:00:00Z"
`
		writeJobFile(t, dir, "pend-job", baseTOML, slot)
		writeJobFile(t, dir, "claim-job", baseTOML, slot)

		if err := store.Save(State{
			Version: StateVersion,
			Jobs: map[string]*JobState{
				"pend-job": {
					LastSlot:      slot,
					TargetSession: "local:sess-pend",
					ActiveRun:     &Run{RunID: "run_p1", Slot: slot, Status: StatusPending, Attempt: 1},
				},
				"claim-job": {
					LastSlot:  slot,
					ActiveRun: &Run{RunID: "run_c1", Slot: slot, Status: StatusClaimed, Attempt: 1},
				},
			},
		}); err != nil {
			t.Fatalf("seed state: %v", err)
		}

		if err := svc.Delete(context.Background(), "pend-job"); err != nil {
			t.Fatalf("Delete(pend-job): %v", err)
		}
		if err := svc.Delete(context.Background(), "claim-job"); err != nil {
			t.Fatalf("Delete(claim-job): %v", err)
		}

		if len(fake.interruptCalls) != 0 {
			t.Fatalf("Interrupt calls = %d, want 0 for pending/claimed runs", len(fake.interruptCalls))
		}
		for _, id := range []string{"pend-job", "claim-job"} {
			if _, err := os.Stat(filepath.Join(dir, id+".toml")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s.toml still exists after Delete: err=%v", id, err)
			}
			js := loadJobState(t, store, id)
			if js.ActiveRun != nil || len(js.Runs) != 1 || js.Runs[0].Status != StatusCancelled {
				t.Errorf("%s state after Delete = %+v, want nil active and 1 cancelled record", id, js)
			}
		}
	})

	t.Run("running_interrupts_adapter_and_keeps_record", func(t *testing.T) {
		t.Parallel()

		anchor := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
		slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		dir, store, fake, loop, svc := newTestService(t, slot.Add(time.Second))

		writeJobFile(t, dir, "run-job", `
cron = "0 8 * * *"
timezone = "UTC"
session = "sticky"
model = "anthropic/claude-sonnet-4.5"
cwd = "/srv/repo"
prompt = "work"
created_at = "2026-12-07T07:00:00Z"
`, anchor)

		if err := loop.Tick(context.Background()); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		js := loadJobState(t, store, "run-job")
		wantRef := js.TargetSession
		wantInst := js.ActiveRun.InstanceID

		if err := svc.Delete(context.Background(), "run-job"); err != nil {
			t.Fatalf("Delete(run-job): %v", err)
		}

		if _, err := os.Stat(filepath.Join(dir, "run-job.toml")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("run-job.toml still exists after Delete: err=%v", err)
		}
		if len(fake.interruptCalls) != 1 {
			t.Fatalf("Interrupt calls = %d, want 1", len(fake.interruptCalls))
		}
		if fake.interruptCalls[0].ref != wantRef || fake.interruptCalls[0].instanceID != wantInst {
			t.Fatalf("Interrupt call = %+v, want ref=%q instanceID=%q", fake.interruptCalls[0], wantRef, wantInst)
		}
		js = loadJobState(t, store, "run-job")
		if js.ActiveRun != nil || len(js.Runs) != 1 || js.Runs[0].Status != StatusCancelled {
			t.Fatalf("after Delete: active=%+v runs=%+v, want nil active and 1 cancelled", js.ActiveRun, js.Runs)
		}

		// Deleting a nonexistent job returns ErrNotFound.
		if err := svc.Delete(context.Background(), "run-job"); !errors.Is(err, ErrNotFound) {
			t.Errorf("second Delete(run-job) = %v, want ErrNotFound", err)
		}
	})

	t.Run("waits_for_in_flight_dispatch_to_settle", func(t *testing.T) {
		t.Parallel()

		anchor := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
		slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		dir, store, fake, loop, svc := newTestService(t, slot.Add(time.Second))

		writeJobFile(t, dir, "inflight-del", `
cron = "0 8 * * *"
timezone = "UTC"
session = "sticky"
model = "anthropic/claude-sonnet-4.5"
cwd = "/srv/repo"
prompt = "slow-create"
created_at = "2026-12-07T07:00:00Z"
`, anchor)

		enteredCreate := make(chan struct{})
		releaseCreate := make(chan struct{})
		fake.onCreate = func(in LaunchInput) (LaunchResult, error, bool) {
			close(enteredCreate)
			<-releaseCreate
			return LaunchResult{}, nil, false
		}

		tickDone := make(chan error, 1)
		go func() {
			tickDone <- loop.Tick(context.Background())
		}()
		<-enteredCreate

		delDone := make(chan error, 1)
		go func() {
			delDone <- svc.Delete(context.Background(), "inflight-del")
		}()

		// Prove Delete removes the file first and then blocks until the
		// in-flight dispatch settles.
		testwait.Until(t, "inflight-del.toml removed before settle", func() bool {
			if _, err := os.Stat(filepath.Join(dir, "inflight-del.toml")); errors.Is(err, os.ErrNotExist) {
				return true
			}
			select {
			case err := <-delDone:
				t.Fatalf("Delete returned before CreateSession settled: %v", err)
			default:
			}
			return false
		})

		// Delete must still be waiting while CreateSession is blocked.
		select {
		case err := <-delDone:
			t.Fatalf("Delete returned while CreateSession was still in flight: %v", err)
		default:
		}

		close(releaseCreate)
		if err := <-tickDone; err != nil {
			t.Fatalf("Tick: %v", err)
		}
		if err := <-delDone; err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if len(fake.interruptCalls) != 1 {
			t.Fatalf("Interrupt calls = %d, want 1 after in-flight dispatch settled", len(fake.interruptCalls))
		}
		js := loadJobState(t, store, "inflight-del")
		if js.ActiveRun != nil || len(js.Runs) != 1 || js.Runs[0].Status != StatusCancelled {
			t.Fatalf("after in-flight Delete: active=%+v runs=%+v, want cancelled", js.ActiveRun, js.Runs)
		}
	})
}

func TestSetEnabled_OnlyTouchesEnabledLine(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	dir, _, _, _, svc := newTestService(t, now)

	original := strings.Join([]string{
		"# Hand-written schedule with comments and custom alignment",
		`name       = "Morning PR review"   # display name`,
		`# enabled = false (commented out decoy)`,
		`prompt     = """`,
		`enabled = true`,
		`Check open PRs.`,
		`"""`,
		`enabled    = true   # toggled by page`,
		`cron       = "30 8 * * MON-FRI"`,
		`timezone   = "America/Los_Angeles"`,
		`model      = "anthropic/claude-sonnet-4.5"`,
		`cwd        = "/srv/repo"`,
		"# trailing comment",
	}, "\n") + "\n"

	path := writeJobFile(t, dir, "handcrafted", original, now)

	if err := svc.SetEnabled(context.Background(), "handcrafted", false); err != nil {
		t.Fatalf("SetEnabled(false): %v", err)
	}
	gotBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read patched file: %v", err)
	}
	wantDisabled := strings.Replace(original, "enabled    = true   # toggled by page", "enabled    = false   # toggled by page", 1)
	if string(gotBytes) != wantDisabled {
		t.Fatalf("patched bytes differ outside enabled value:\ngot:\n%s\nwant:\n%s", gotBytes, wantDisabled)
	}
	def, err := LoadDefinition(path)
	if err != nil {
		t.Fatalf("LoadDefinition after disable: %v", err)
	}
	if def.Enabled {
		t.Fatalf("reloaded Enabled = true, want false")
	}

	// Flipping back to true restores the exact original bytes.
	if err := svc.SetEnabled(context.Background(), "handcrafted", true); err != nil {
		t.Fatalf("SetEnabled(true): %v", err)
	}
	restoredBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read restored file: %v", err)
	}
	if string(restoredBytes) != original {
		t.Fatalf("restored bytes differ from original:\ngot:\n%s\nwant:\n%s", restoredBytes, original)
	}
}

func TestSetEnabled_InsertsKeyWhenAbsent(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	dir, _, _, _, svc := newTestService(t, now)

	// Valid file omitting `enabled`, including a multiline prompt decoy and no trailing newline.
	original := strings.Join([]string{
		"# Omitted enabled key defaults to true",
		`cron = "0 8 * * *"`,
		`timezone = "UTC"`,
		`model = "anthropic/claude-sonnet-4.5"`,
		`cwd = "/srv/repo"`,
		`prompt = """`,
		`enabled = true`,
		`Review queue`,
		`"""`,
	}, "\n")

	path := writeJobFile(t, dir, "no-enabled", original, now)

	// Disabling inserts root `enabled = false` while preserving every original byte.
	if err := svc.SetEnabled(context.Background(), "no-enabled", false); err != nil {
		t.Fatalf("SetEnabled(false): %v", err)
	}
	gotBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read patched file: %v", err)
	}
	if !strings.HasPrefix(string(gotBytes), original) {
		t.Fatalf("original bytes were altered:\ngot:\n%s\nwant prefix:\n%s", gotBytes, original)
	}
	def, err := LoadDefinition(path)
	if err != nil {
		t.Fatalf("LoadDefinition after insert: %v", err)
	}
	if def.Enabled {
		t.Fatalf("reloaded Enabled = true after disabling omitted-key file, want false")
	}
	if !strings.Contains(def.Prompt, "enabled = true") {
		t.Fatalf("multiline prompt decoy was altered: %q", def.Prompt)
	}

	// Re-enabling rewrites the inserted key back to true.
	if err := svc.SetEnabled(context.Background(), "no-enabled", true); err != nil {
		t.Fatalf("SetEnabled(true): %v", err)
	}
	def, err = LoadDefinition(path)
	if err != nil {
		t.Fatalf("LoadDefinition after re-enable: %v", err)
	}
	if !def.Enabled {
		t.Fatalf("reloaded Enabled = false after re-enabling, want true")
	}

	// Direct SetEnabledFile(path, true) on a file omitting enabled leaves bytes untouched.
	untouchedPath := writeJobFile(t, dir, "still-omitted", original, now)
	if err := SetEnabledFile(untouchedPath, true); err != nil {
		t.Fatalf("SetEnabledFile(true) on omitted-key file: %v", err)
	}
	afterTrue, err := os.ReadFile(untouchedPath)
	if err != nil {
		t.Fatalf("read untouched file: %v", err)
	}
	if string(afterTrue) != original {
		t.Fatalf("SetEnabledFile(true) modified file that already defaults to enabled")
	}

	// File with a table section inserts root `enabled = false` before the table header.
	withTable := "cron = \"0 8 * * *\"\n[extra]\nenabled = true\n"
	tablePath := writeJobFile(t, dir, "with-table", withTable, now)
	if err := SetEnabledFile(tablePath, false); err != nil {
		t.Fatalf("SetEnabledFile(false) with table: %v", err)
	}
	patchedTable, err := os.ReadFile(tablePath)
	if err != nil {
		t.Fatalf("read patched table file: %v", err)
	}
	wantTable := "cron = \"0 8 * * *\"\nenabled = false\n[extra]\nenabled = true\n"
	if string(patchedTable) != wantTable {
		t.Fatalf("table patch mismatch:\ngot:\n%s\nwant:\n%s", patchedTable, wantTable)
	}
}

func TestSetEnabled_ClearsStreakPauseWhenEnabling(t *testing.T) {
	t.Parallel()

	anchor := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	resumeAt := time.Date(2026, 12, 7, 9, 30, 0, 0, time.UTC)
	dir, store, fake, loop, svc := newTestService(t, resumeAt)

	path := writeJobFile(t, dir, "paused-job", `
enabled = true
cron = "0 * * * *"
timezone = "UTC"
session = "sticky"
model = "anthropic/claude-sonnet-4.5"
cwd = "/srv/repo"
prompt = "hourly"
created_at = "2026-12-07T00:00:00Z"
`, anchor)
	origHash := fileSHA256(t, path)

	if err := store.Save(State{
		Version: StateVersion,
		Jobs: map[string]*JobState{
			"paused-job": {
				LastSlot:       time.Date(2026, 12, 7, 5, 0, 0, 0, time.UTC),
				FailStreak:     5,
				PausedBy:       PausedByFailStreak,
				PausedFileHash: origHash,
				RepairSentAt:   time.Date(2026, 12, 7, 5, 1, 0, 0, time.UTC),
				RepairsTotal:   2,
				RepairError:    "creator busy",
			},
		},
	}); err != nil {
		t.Fatalf("seed paused state: %v", err)
	}

	if err := svc.SetEnabled(context.Background(), "paused-job", true); err != nil {
		t.Fatalf("SetEnabled(true): %v", err)
	}

	js := loadJobState(t, store, "paused-job")
	if js.PausedBy != "" || js.PausedFileHash != "" || js.FailStreak != 0 || !js.RepairSentAt.IsZero() || js.RepairError != "" {
		t.Fatalf("pause fields not cleared: %+v", js)
	}
	if !js.LastSlot.Equal(resumeAt) {
		t.Fatalf("last_slot = %v, want rebased to %v", js.LastSlot, resumeAt)
	}
	if js.RepairsTotal != 2 {
		t.Errorf("repairs_total = %d, want 2 preserved until a run succeeds", js.RepairsTotal)
	}

	// Tick right after resume must not backfill missed pause slots (06:00..09:00).
	fake.setNow(resumeAt.Add(time.Second))
	if err := loop.Tick(context.Background()); err != nil {
		t.Fatalf("Tick after resume: %v", err)
	}
	if len(fake.createCalls) != 0 {
		t.Fatalf("resume backfilled missed slots: createCalls=%d", len(fake.createCalls))
	}

	// Next slot at 10:00 fires normally.
	slot10 := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	fake.setNow(slot10.Add(time.Second))
	if err := loop.Tick(context.Background()); err != nil {
		t.Fatalf("10:00 Tick: %v", err)
	}
	js = loadJobState(t, store, "paused-job")
	if js.ActiveRun == nil || js.ActiveRun.Status != StatusRunning || !js.ActiveRun.Slot.Equal(slot10) {
		t.Fatalf("10:00 active_run = %+v, want running at %v", js.ActiveRun, slot10)
	}
}

func TestSetEnabled_DisableConfirmsNoFurtherDispatch(t *testing.T) {
	t.Parallel()

	t.Run("valid_file_disabled_during_inflight_pass_never_dispatches", func(t *testing.T) {
		t.Parallel()

		anchor := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
		slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		dir, store, fake, loop, svc := newTestService(t, slot.Add(time.Second))

		jobTOML := `
enabled = true
cron = "0 8 * * *"
timezone = "UTC"
session = "sticky"
model = "anthropic/claude-sonnet-4.5"
cwd = "/srv/repo"
prompt = "work"
created_at = "2026-12-07T07:00:00Z"
`
		writeJobFile(t, dir, "00-slow-a", jobTOML, anchor)
		writeJobFile(t, dir, "01-target-b", jobTOML, anchor)

		enteredA := make(chan struct{})
		releaseA := make(chan struct{})
		fake.onCreate = func(in LaunchInput) (LaunchResult, error, bool) {
			if in.JobID == "00-slow-a" {
				close(enteredA)
				<-releaseA
			}
			return LaunchResult{}, nil, false
		}

		tickDone := make(chan error, 1)
		go func() {
			tickDone <- loop.Tick(context.Background())
		}()

		<-enteredA
		// Disable 01-target-b while 00-slow-a is blocked in CreateSession:
		// SetEnabled(false) must return without blocking on 00-slow-a's spawn,
		// and once confirmed, 01-target-b must NOT dispatch when the pass resumes.
		if err := svc.SetEnabled(context.Background(), "01-target-b", false); err != nil {
			close(releaseA)
			t.Fatalf("SetEnabled(false) during in-flight pass: %v", err)
		}

		close(releaseA)
		if err := <-tickDone; err != nil {
			t.Fatalf("Tick: %v", err)
		}

		for _, c := range fake.createCalls {
			if c.JobID == "01-target-b" {
				t.Fatalf("01-target-b dispatched after SetEnabled(false) confirmed")
			}
		}
		jsB := loadJobState(t, store, "01-target-b")
		if jsB.PausedBy != PausedByUser || jsB.ActiveRun != nil {
			t.Fatalf("01-target-b state = %+v, want paused_by=%q and nil active_run", jsB, PausedByUser)
		}
	})

	t.Run("broken_file_can_be_disabled_without_masking_parse_error", func(t *testing.T) {
		t.Parallel()

		anchor := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
		slot1 := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		slot2 := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
		dir, store, fake, loop, svc := newTestService(t, slot1.Add(time.Second))

		validTOML := `
enabled = true
cron = "0 * * * *"
timezone = "UTC"
session = "sticky"
model = "anthropic/claude-sonnet-4.5"
cwd = "/srv/repo"
prompt = "hourly"
created_at = "2026-12-07T07:00:00Z"
`
		writeJobFile(t, dir, "broken-disable", validTOML, anchor)
		if err := loop.Tick(context.Background()); err != nil {
			t.Fatalf("initial tick: %v", err)
		}
		js := loadJobState(t, store, "broken-disable")
		fake.setTurn(js.TargetSession, js.ActiveRun.TurnID, RunStatus{Status: appwire.TurnStatusCompleted})
		fake.setNow(slot1.Add(30 * time.Second))
		if err := loop.Tick(context.Background()); err != nil {
			t.Fatalf("settle tick: %v", err)
		}

		// Hand-break the cron line (leaving enabled = true), then disable via Service.
		brokenTOML := strings.Replace(validTOML, `cron = "0 * * * *"`, `cron = "99 * * * *"`, 1)
		writeJobFile(t, dir, "broken-disable", brokenTOML, anchor)

		if err := svc.SetEnabled(context.Background(), "broken-disable", false); err != nil {
			t.Fatalf("SetEnabled(false) on broken file: %v", err)
		}

		// LoadDir still surfaces the cron validation error AND reports RootEnabled=false.
		_, errs := LoadDir(dir)
		if len(errs) != 1 || errs[0].Err == nil || errs[0].RootEnabled == nil || *errs[0].RootEnabled {
			t.Fatalf("LoadDir errs = %+v, want 1 error with RootEnabled=*false", errs)
		}

		// Next slot must not dispatch.
		fake.setNow(slot2.Add(time.Second))
		if err := loop.Tick(context.Background()); err != nil {
			t.Fatalf("post-disable tick: %v", err)
		}
		if len(fake.startCalls) != 0 {
			t.Fatalf("StartTurn calls after disabling broken file = %+v, want 0", fake.startCalls)
		}
	})

	t.Run("same_job_inflight_dispatch_blocks_disable_until_settled", func(t *testing.T) {
		t.Parallel()

		anchor := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
		slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		dir, store, fake, loop, svc := newTestService(t, slot.Add(time.Second))

		writeJobFile(t, dir, "same-job", `
enabled = true
cron = "0 * * * *"
timezone = "UTC"
session = "sticky"
model = "anthropic/claude-sonnet-4.5"
cwd = "/srv/repo"
prompt = "slow-create"
created_at = "2026-12-07T07:00:00Z"
`, anchor)

		enteredCreate := make(chan struct{})
		releaseCreate := make(chan struct{})
		fake.onCreate = func(in LaunchInput) (LaunchResult, error, bool) {
			close(enteredCreate)
			<-releaseCreate
			return LaunchResult{}, nil, false
		}

		tickDone := make(chan error, 1)
		go func() {
			tickDone <- loop.Tick(context.Background())
		}()
		<-enteredCreate

		// Deterministically prove SetEnabled(false) on the SAME dispatching job
		// waits on the per-job dispatch barrier instead of returning early while
		// CreateSession is still in flight: pass a live ctx, wait until
		// confirmDisabled has fenced the job and is waiting on the barrier,
		// verify it has not returned yet, then cancel that ctx.
		waitCtx, cancelWait := context.WithCancel(context.Background())
		canceledDone := make(chan error, 1)
		go func() {
			canceledDone <- svc.SetEnabled(waitCtx, "same-job", false)
		}()
		testwait.Until(t, "confirmDisabled fenced same-job before cancel", func() bool {
			return loop.isDisabledOverride("same-job")
		})
		select {
		case err := <-canceledDone:
			close(releaseCreate)
			<-tickDone
			t.Fatalf("SetEnabled(false) returned before same-job dispatch settled: %v", err)
		default:
		}
		cancelWait()
		if err := <-canceledDone; !errors.Is(err, context.Canceled) {
			close(releaseCreate)
			<-tickDone
			t.Fatalf("SetEnabled(waitCtx, false) after cancel = %v, want context.Canceled", err)
		}

		disableDone := make(chan error, 1)
		go func() {
			disableDone <- svc.SetEnabled(context.Background(), "same-job", false)
		}()

		close(releaseCreate)
		if err := <-tickDone; err != nil {
			t.Fatalf("Tick: %v", err)
		}
		if err := <-disableDone; err != nil {
			t.Fatalf("SetEnabled(false): %v", err)
		}

		js := loadJobState(t, store, "same-job")
		if js.PausedBy != PausedByUser {
			t.Fatalf("paused_by = %q, want %q", js.PausedBy, PausedByUser)
		}
		if js.ActiveRun == nil || js.ActiveRun.Status != StatusRunning {
			t.Fatalf("active_run = %+v, want settled running turn before Disable returned", js.ActiveRun)
		}
	})

	t.Run("same_job_disable_during_ReadTarget_stops_StartTurn", func(t *testing.T) {
		t.Parallel()

		anchor := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
		slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		dir, store, fake, loop, svc := newTestService(t, slot.Add(time.Second))

		writeJobFile(t, dir, "read-race", `
enabled = true
cron = "0 8 * * *"
timezone = "UTC"
session = "local:target-race"
prompt = "work"
created_at = "2026-12-07T07:00:00Z"
`, anchor)
		fake.addTarget("local:target-race", "inst-1", false)

		enteredRead := make(chan struct{})
		releaseRead := make(chan struct{})
		fake.onRead = func(ref string) (Target, error, bool) {
			close(enteredRead)
			<-releaseRead
			return Target{}, nil, false
		}

		tickDone := make(chan error, 1)
		go func() {
			tickDone <- loop.Tick(context.Background())
		}()
		<-enteredRead

		// Disable while Tick is inside ReadTarget (before StartTurn): Disable
		// succeeds immediately and StartTurn must never be called.
		if err := svc.SetEnabled(context.Background(), "read-race", false); err != nil {
			close(releaseRead)
			<-tickDone
			t.Fatalf("SetEnabled(false) during ReadTarget: %v", err)
		}
		close(releaseRead)
		if err := <-tickDone; err != nil {
			t.Fatalf("Tick: %v", err)
		}
		if len(fake.startCalls) != 0 {
			t.Fatalf("StartTurn called %d times after SetEnabled(false) during ReadTarget, want 0", len(fake.startCalls))
		}
		js := loadJobState(t, store, "read-race")
		if js.PausedBy != PausedByUser {
			t.Fatalf("paused_by = %q, want %q", js.PausedBy, PausedByUser)
		}
	})

	t.Run("broken_unterminated_multiline_can_be_disabled", func(t *testing.T) {
		t.Parallel()

		anchor := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
		dir, _, _, _, svc := newTestService(t, anchor)
		path := writeJobFile(t, dir, "unterm", "cron = \"0 8 * * *\"\nprompt = \"\"\"\nline inside broken string\n", anchor)

		if err := svc.SetEnabled(context.Background(), "unterm", false); err != nil {
			t.Fatalf("SetEnabled(false) on unterminated multiline file: %v", err)
		}
		got := ReadRootEnabled(path)
		if got == nil || *got {
			t.Fatalf("ReadRootEnabled after SetEnabled(false) = %v, want *false", got)
		}
	})
}

func TestUpdate_SyncsLoopCacheAcrossConcurrentRefreshAndSiblingSpawns(t *testing.T) {
	t.Parallel()

	t.Run("update_replaces_cached_definition_against_stale_refresh", func(t *testing.T) {
		t.Parallel()

		anchor := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
		dir, _, fake, loop, svc := newTestService(t, anchor.Add(time.Minute))

		v1TOML := `
enabled = true
cron = "0 * * * *"
timezone = "UTC"
session = "sticky"
model = "anthropic/claude-sonnet-4.5"
cwd = "/srv/repo"
prompt = "prompt-v1"
created_at = "2026-12-07T07:00:00Z"
`
		path := writeJobFile(t, dir, "upd-job", v1TOML, anchor)
		origHash := fileSHA256(t, path)
		origDef, err := LoadDefinition(path)
		if err != nil {
			t.Fatalf("LoadDefinition: %v", err)
		}
		origCron, err := ParseCron(origDef.Cron)
		if err != nil {
			t.Fatalf("ParseCron: %v", err)
		}

		// Seed loop.jobs with v1.
		if err := loop.Tick(context.Background()); err != nil {
			t.Fatalf("initial tick: %v", err)
		}

		// Simulate refreshDefinitions reading v1 before Service.Update commits v2.
		genBefore := loop.snapshotJobGenerations()
		staleLoaded := map[string]loadedJob{
			"upd-job": {
				def:       origDef,
				cron:      origCron,
				loc:       time.UTC,
				fileHash:  origHash,
				fileMtime: anchor,
			},
		}

		if err := svc.Update(context.Background(), "upd-job", JobInput{
			Cron:     "*/15 * * * *",
			Timezone: "UTC",
			Session:  SessionSticky,
			Model:    "anthropic/claude-sonnet-4.5",
			CWD:      "/srv/repo",
			Prompt:   "prompt-v2",
			Enabled:  new(true),
		}); err != nil {
			t.Fatalf("Update: %v", err)
		}

		// Stale refresh merges after Update bumped jobGen: must keep v2, not v1.
		merged, _ := loop.applyDefinitions(genBefore, staleLoaded, nil)
		if merged["upd-job"].def.Prompt != "prompt-v2" || merged["upd-job"].def.Cron != "*/15 * * * *" {
			t.Fatalf("stale refresh restored old definition: %+v", merged["upd-job"].def)
		}

		// Tick at 07:15:01 (matches v2's */15, not v1's 0 * * * *) fires prompt-v2.
		fake.setNow(time.Date(2026, 12, 7, 7, 15, 1, 0, time.UTC))
		if err := loop.Tick(context.Background()); err != nil {
			t.Fatalf("tick after update: %v", err)
		}
		if len(fake.createCalls) != 1 || fake.createCalls[0].Input != "prompt-v2" {
			t.Fatalf("createCalls = %+v, want 1 call with prompt-v2", fake.createCalls)
		}
	})

	t.Run("enable_during_sibling_spawn_not_overwritten_by_stale_snapshot", func(t *testing.T) {
		t.Parallel()

		anchor := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
		slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		dir, store, fake, loop, svc := newTestService(t, slot.Add(time.Second))

		writeJobFile(t, dir, "00-slow-a", `
enabled = true
cron = "0 8 * * *"
timezone = "UTC"
session = "sticky"
model = "anthropic/claude-sonnet-4.5"
cwd = "/srv/repo"
prompt = "slow-a"
created_at = "2026-12-07T07:00:00Z"
`, anchor)
		writeJobFile(t, dir, "01-target-b", `
enabled = false
cron = "0 8 * * *"
timezone = "UTC"
session = "sticky"
model = "anthropic/claude-sonnet-4.5"
cwd = "/srv/repo"
prompt = "target-b"
created_at = "2026-12-07T07:00:00Z"
`, anchor)

		enteredA := make(chan struct{})
		releaseA := make(chan struct{})
		fake.onCreate = func(in LaunchInput) (LaunchResult, error, bool) {
			if in.JobID == "00-slow-a" {
				close(enteredA)
				<-releaseA
			}
			return LaunchResult{}, nil, false
		}

		tickDone := make(chan error, 1)
		go func() {
			tickDone <- loop.Tick(context.Background())
		}()
		<-enteredA

		// Re-enable 01-target-b while 00-slow-a is blocked in CreateSession.
		if err := svc.SetEnabled(context.Background(), "01-target-b", true); err != nil {
			close(releaseA)
			t.Fatalf("SetEnabled(true) during sibling spawn: %v", err)
		}

		close(releaseA)
		if err := <-tickDone; err != nil {
			t.Fatalf("Tick: %v", err)
		}

		jsB := loadJobState(t, store, "01-target-b")
		if jsB.PausedBy != "" {
			t.Fatalf("01-target-b PausedBy = %q after concurrent SetEnabled(true), want empty (stale snapshot overwrote pause)", jsB.PausedBy)
		}
	})

	t.Run("upsert_preserving_pause_updates_loop_cache_and_hash_atomically", func(t *testing.T) {
		t.Parallel()

		anchor := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
		_, store, fake, loop, svc := newTestService(t, anchor)

		created, err := svc.Create(context.Background(), JobInput{
			DeclarationKey: "atomic-pause-key",
			Cron:           "0 * * * *",
			Timezone:       "UTC",
			Session:        SessionSticky,
			Model:          "anthropic/claude-sonnet-4.5",
			CWD:            "/srv/repo",
			Prompt:         "v1",
			CreatedBy:      "user",
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		id := created.Job.Definition.ID
		if err := loop.Tick(context.Background()); err != nil {
			t.Fatalf("initial tick: %v", err)
		}
		if err := store.Save(State{
			Version: StateVersion,
			Jobs: map[string]*JobState{
				id: {
					LastSlot:       anchor,
					FailStreak:     5,
					PausedBy:       PausedByFailStreak,
					PausedFileHash: created.Job.ContentHash,
				},
			},
		}); err != nil {
			t.Fatalf("seed paused state: %v", err)
		}

		genBefore := loop.snapshotJobGenerations()
		staleJob, _ := loop.getJob(id)

		// Upsert with Enabled=nil preserves pause and updates cached definition + hash atomically.
		updated, err := svc.Create(context.Background(), JobInput{
			DeclarationKey: "atomic-pause-key",
			Cron:           "*/10 * * * *",
			Timezone:       "UTC",
			Session:        SessionSticky,
			Model:          "anthropic/claude-sonnet-4.5",
			CWD:            "/srv/repo",
			Prompt:         "v2",
			CreatedBy:      "user",
		})
		if err != nil {
			t.Fatalf("upsert Create: %v", err)
		}

		// Even if a stale refresh races, Loop.jobs holds v2 and its new hash.
		merged, _ := loop.applyDefinitions(genBefore, map[string]loadedJob{id: staleJob}, nil)
		if merged[id].def.Prompt != "v2" || merged[id].fileHash != updated.Job.ContentHash {
			t.Fatalf("loop cache after upsert = (prompt=%q hash=%q), want (v2, %q)", merged[id].def.Prompt, merged[id].fileHash, updated.Job.ContentHash)
		}
		fake.setNow(anchor.Add(time.Hour + time.Second))
		if err := loop.Tick(context.Background()); err != nil {
			t.Fatalf("tick after upsert: %v", err)
		}
		js := loadJobState(t, store, id)
		if js.PausedBy != PausedByFailStreak || js.FailStreak != 5 || len(fake.createCalls) != 0 {
			t.Fatalf("upsert resumed paused job: js=%+v createCalls=%d", js, len(fake.createCalls))
		}
	})
}

func TestList_IncludesNextThreeOccurrences(t *testing.T) {
	t.Parallel()

	// 2026-12-07 09:00 UTC = 04:00 EST (UTC-5) in America/New_York.
	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	dir, store, _, _, svc := newTestService(t, now)

	nyPath := writeJobFile(t, dir, "ny-morning", `
cron = "0 8 * * *"
timezone = "America/New_York"
model = "anthropic/claude-sonnet-4.5"
cwd = "/srv/repo"
prompt = "ny"
created_at = "2026-12-07T00:00:00Z"
`, now)

	run1 := Run{RunID: "run_1", Slot: now.Add(-time.Hour), Status: StatusSucceeded, EndedAt: now.Add(-59 * time.Minute)}
	run2 := Run{RunID: "run_2", Slot: now.Add(-2 * time.Hour), Status: StatusFailed, EndedAt: now.Add(-119 * time.Minute)}
	run3 := Run{RunID: "run_3", Slot: now.Add(-3 * time.Hour), Status: StatusSucceeded, EndedAt: now.Add(-179 * time.Minute)}
	if err := store.Save(State{
		Version: StateVersion,
		Jobs: map[string]*JobState{
			"ny-morning": {
				LastSlot:      now.Add(-time.Hour),
				TargetSession: "local:sess-ny",
				FailStreak:    1,
				Runs:          []Run{run1, run2, run3},
			},
		},
	}); err != nil {
		t.Fatalf("seed state: %v", err)
	}

	views, err := svc.List(context.Background())
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(views) != 1 {
		t.Fatalf("List len = %d, want 1", len(views))
	}
	v := views[0]
	if v.Definition.ID != "ny-morning" {
		t.Errorf("ID = %q, want ny-morning", v.Definition.ID)
	}
	if v.ContentHash != fileSHA256(t, nyPath) {
		t.Errorf("ContentHash = %q, want %q", v.ContentHash, fileSHA256(t, nyPath))
	}
	wantOcc := []time.Time{
		time.Date(2026, 12, 7, 13, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 8, 13, 0, 0, 0, time.UTC),
		time.Date(2026, 12, 9, 13, 0, 0, 0, time.UTC),
	}
	if len(v.NextOccurrences) != 3 {
		t.Fatalf("NextOccurrences len = %d, want 3 (%v)", len(v.NextOccurrences), v.NextOccurrences)
	}
	for i, want := range wantOcc {
		if !v.NextOccurrences[i].Equal(want) {
			t.Errorf("NextOccurrences[%d] = %v, want %v", i, v.NextOccurrences[i], want)
		}
	}
	if v.LastRun == nil || v.LastRun.RunID != "run_1" || v.LastRun.Status != StatusSucceeded {
		t.Fatalf("LastRun = %+v, want run_1 succeeded", v.LastRun)
	}
	if v.TargetSession != "local:sess-ny" || v.FailStreak != 1 {
		t.Errorf("state projection mismatch: target=%q streak=%d", v.TargetSession, v.FailStreak)
	}

	// Get returns the same projection, and Runs paginates newest-first.
	got, err := svc.Get(context.Background(), "ny-morning")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.ContentHash != v.ContentHash || len(got.NextOccurrences) != 3 {
		t.Fatalf("Get projection mismatch: %+v", got)
	}
	page, err := svc.Runs(context.Background(), "ny-morning", 2, 1)
	if err != nil {
		t.Fatalf("Runs(2, 1): %v", err)
	}
	if len(page) != 2 || page[0].RunID != "run_2" || page[1].RunID != "run_3" {
		t.Fatalf("Runs(2, 1) = %+v, want [run_2, run_3]", page)
	}
}

func TestCreate_CreatesAtNineNeverBackfills(t *testing.T) {
	t.Parallel()

	nine := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	_, store, fake, loop, svc := newTestService(t, nine)

	res, err := svc.Create(context.Background(), JobInput{
		Cron:      "0 8 * * *",
		Timezone:  "UTC",
		Model:     "anthropic/claude-sonnet-4.5",
		CWD:       "/srv/repo",
		Prompt:    "morning-only",
		Grace:     "6h", // 08:00 is inside 6h grace if not anchored at 09:00!
		CreatedBy: "user",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	id := res.Job.Definition.ID

	js := loadJobState(t, store, id)
	if !js.LastSlot.Equal(nine) {
		t.Fatalf("initial last_slot = %v, want %v", js.LastSlot, nine)
	}

	// Tick at 09:01 must NOT claim or backfill the 08:00 slot.
	fake.setNow(nine.Add(time.Minute))
	if err := loop.Tick(context.Background()); err != nil {
		t.Fatalf("09:01 Tick: %v", err)
	}
	if len(fake.createCalls) != 0 {
		t.Fatalf("job created at 09:00 backfilled 08:00 slot: createCalls=%d", len(fake.createCalls))
	}
	js = loadJobState(t, store, id)
	if js.ActiveRun != nil || len(js.Runs) != 0 {
		t.Fatalf("unexpected run state at 09:01: active=%+v runs=%+v", js.ActiveRun, js.Runs)
	}

	// Next day at 08:00:05 fires normally for 2026-12-08T08:00:00Z.
	nextDaySlot := time.Date(2026, 12, 8, 8, 0, 0, 0, time.UTC)
	fake.setNow(nextDaySlot.Add(5 * time.Second))
	if err := loop.Tick(context.Background()); err != nil {
		t.Fatalf("next day Tick: %v", err)
	}
	js = loadJobState(t, store, id)
	if js.ActiveRun == nil || !js.ActiveRun.Slot.Equal(nextDaySlot) || js.ActiveRun.Status != StatusRunning {
		t.Fatalf("next day active_run = %+v, want running at %v", js.ActiveRun, nextDaySlot)
	}
}

func TestService_RunNow_DelegatesAndSurfacesTypedErrors(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	_, store, fake, _, svc := newTestService(t, now)

	res, err := svc.Create(context.Background(), JobInput{
		Cron:      "0 8 * * *",
		Timezone:  "UTC",
		Model:     "anthropic/claude-sonnet-4.5",
		CWD:       "/srv/repo",
		Prompt:    "manual-work",
		CreatedBy: "user",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	id := res.Job.Definition.ID

	run, err := svc.RunNow(context.Background(), id)
	if err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	if !run.Manual || run.Status != StatusRunning || run.TurnID == "" {
		t.Fatalf("RunNow result = %+v, want manual running with turn_id", run)
	}

	// Second RunNow while active_run is set must fail with ErrActiveRun (and ErrTargetBusy)
	// and must not clobber the existing active_run.
	if _, err := svc.RunNow(context.Background(), id); !errors.Is(err, ErrActiveRun) || !errors.Is(err, ErrTargetBusy) {
		t.Fatalf("RunNow while active_run set = %v, want ErrActiveRun + ErrTargetBusy", err)
	}
	js := loadJobState(t, store, id)
	if js.ActiveRun == nil || js.ActiveRun.RunID != run.RunID {
		t.Fatalf("active_run clobbered: got %+v, want %q", js.ActiveRun, run.RunID)
	}

	// Explicit busy target with no active_run returns ErrTargetBusy (not ErrActiveRun).
	fake.addTarget("local:busy-target", "inst-b", true)
	busyRes, err := svc.Create(context.Background(), JobInput{
		Cron:      "0 8 * * *",
		Timezone:  "UTC",
		Session:   "local:busy-target",
		Prompt:    "check",
		CreatedBy: "user",
	})
	if err != nil {
		t.Fatalf("Create busy-target job: %v", err)
	}
	_, err = svc.RunNow(context.Background(), busyRes.Job.Definition.ID)
	if !errors.Is(err, ErrTargetBusy) || errors.Is(err, ErrActiveRun) {
		t.Fatalf("RunNow on busy target = %v, want ErrTargetBusy and not ErrActiveRun", err)
	}

	// Missing job returns ErrNotFound.
	if _, err := svc.RunNow(context.Background(), "nonexistent-job"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RunNow(nonexistent-job) = %v, want ErrNotFound", err)
	}
}

func TestCreate_MintJobIDStatErrorFailsFast(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	// Place a regular file where the schedules directory is expected so os.Stat
	// on "<dir>/<id>.toml" fails with ENOTDIR (not os.ErrNotExist) on all Unix
	// hosts regardless of uid/CAP_DAC_OVERRIDE.
	notADir := filepath.Join(root, "schedules-file")
	if err := os.WriteFile(notADir, []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("write decoy file: %v", err)
	}

	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	store := NewStore(filepath.Join(root, "state.json"))
	fake := newFakeAdapter(now)
	loop := NewLoop(notADir, store, fake)
	svc := NewService(notADir, store, loop)

	errCh := make(chan error, 1)
	go func() {
		_, err := svc.Create(context.Background(), JobInput{
			Cron:      "0 8 * * *",
			Timezone:  "UTC",
			Model:     "anthropic/claude-sonnet-4.5",
			CWD:       "/srv/repo",
			Prompt:    "fail-fast",
			CreatedBy: "user",
		})
		errCh <- err
	}()

	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("Create against non-directory schedules path succeeded, want error")
		}
	case <-timer.C:
		t.Fatal("Create hung when os.Stat failed with non-ErrNotExist error")
	}

	// Confirm writeMu was released and subsequent service calls do not deadlock.
	if err := svc.Delete(context.Background(), "any-job"); err == nil {
		t.Fatal("Delete against non-directory schedules path succeeded, want error")
	}
}

func TestBrokenTOML_ServiceServesCachedDefinitionAndWrapsValidation(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	dir, _, _, loop, svc := newTestService(t, now)

	created, err := svc.Create(context.Background(), JobInput{
		Name:           "Cached Job",
		DeclarationKey: "key-cached-job",
		Cron:           "0 8 * * *",
		Timezone:       "UTC",
		Model:          "anthropic/claude-sonnet-4.5",
		CWD:            "/srv/repo",
		Prompt:         "run check",
		CreatedBy:      "user",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	id := created.Job.Definition.ID
	path := filepath.Join(dir, id+".toml")

	// Break the file on disk while loop still holds the last-good definition.
	if err := os.WriteFile(path, []byte("cron = \"not a valid cron\"\nprompt = \"broken\"\n"), 0o600); err != nil {
		t.Fatalf("corrupt file: %v", err)
	}

	// ListWithWarnings merges cached definition and preserves the warning.
	views, warnings, err := svc.ListWithWarnings(context.Background())
	if err != nil {
		t.Fatalf("ListWithWarnings: %v", err)
	}
	if len(views) != 1 || views[0].Definition.ID != id {
		t.Fatalf("ListWithWarnings views = %+v, want cached view for %q", views, id)
	}
	if len(warnings) != 1 {
		t.Fatalf("ListWithWarnings warnings = %v, want 1 file error warning", warnings)
	}

	// Get falls back to the loop's cached definition.
	got, err := svc.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("Get(broken cached job): %v", err)
	}
	if got.Definition.ID != id || got.Definition.Name != "Cached Job" {
		t.Fatalf("Get = %+v, want cached definition", got.Definition)
	}

	// SetEnabled(true) on broken file returns ErrValidation (never raw error).
	if err := svc.SetEnabled(context.Background(), id, true); !errors.Is(err, ErrValidation) {
		t.Fatalf("SetEnabled(true) on broken file = %v, want ErrValidation", err)
	}

	// Create with the same declaration_key finds the cached definition and
	// upserts the existing job rather than minting a duplicate file.
	upserted, err := svc.Create(context.Background(), JobInput{
		Name:           "Repaired Job",
		DeclarationKey: "key-cached-job",
		Cron:           "0 9 * * *",
		Timezone:       "UTC",
		Model:          "anthropic/claude-sonnet-4.5",
		CWD:            "/srv/repo",
		Prompt:         "repaired",
		CreatedBy:      "user",
	})
	if err != nil {
		t.Fatalf("Create(upsert broken cached job): %v", err)
	}
	if upserted.Outcome != CreateOutcomeUpdated || upserted.Job.Definition.ID != id {
		t.Fatalf("Create upsert = (%q, %q), want (updated, %q)", upserted.Outcome, upserted.Job.Definition.ID, id)
	}
	if cachedDef, ok := loop.CachedDefinition(id); !ok || cachedDef.Name != "Repaired Job" {
		t.Fatalf("CachedDefinition(%q) = (%+v, %v), want updated definition", id, cachedDef, ok)
	}

	// An uncached broken file maps Get and RunNow to ErrValidation.
	uncachedPath := filepath.Join(dir, "never-cached.toml")
	if err := os.WriteFile(uncachedPath, []byte("cron = \"bad\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Get(context.Background(), "never-cached"); !errors.Is(err, ErrValidation) {
		t.Fatalf("Get(uncached broken) = %v, want ErrValidation", err)
	}
	if _, err := svc.RunNow(context.Background(), "never-cached"); !errors.Is(err, ErrValidation) {
		t.Fatalf("RunNow(uncached broken) = %v, want ErrValidation", err)
	}
}

func TestDelete_BarrierPreventsInFlightTickDispatch(t *testing.T) {
	t.Parallel()

	t.Run("deleted_sibling_in_inflight_tick_never_dispatches", func(t *testing.T) {
		t.Parallel()
		anchor := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
		slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		dir, store, fake, loop, svc := newTestService(t, slot.Add(time.Second))
		fake.addTarget("local:sess-del", "inst-del", false)

		writeJobFile(t, dir, "aaa-blocker", `
cron = "0 * * * *"
timezone = "UTC"
session = "fresh"
model = "anthropic/claude-sonnet-4.5"
cwd = "/srv/repo"
prompt = "block"
created_at = "2026-12-07T07:00:00Z"
`, anchor)
		writeJobFile(t, dir, "zzz-deleted", `
cron = "0 * * * *"
timezone = "UTC"
session = "local:sess-del"
prompt = "must-not-fire"
created_at = "2026-12-07T07:00:00Z"
`, anchor)

		entered := make(chan struct{})
		release := make(chan struct{})
		fake.onCreate = func(in LaunchInput) (LaunchResult, error, bool) {
			if in.JobID == "aaa-blocker" {
				close(entered)
				<-release
			}
			return LaunchResult{}, nil, false
		}

		tickDone := make(chan error, 1)
		go func() { tickDone <- loop.Tick(context.Background()) }()
		<-entered

		delDone := make(chan error, 1)
		go func() { delDone <- svc.Delete(context.Background(), "zzz-deleted") }()

		testwait.Until(t, "zzz-deleted file removed by Delete", func() bool {
			_, err := os.Stat(filepath.Join(dir, "zzz-deleted.toml"))
			return errors.Is(err, os.ErrNotExist)
		})
		close(release)

		if err := <-tickDone; err != nil {
			t.Fatalf("Tick: %v", err)
		}
		if err := <-delDone; err != nil {
			t.Fatalf("Delete: %v", err)
		}

		fake.mu.Lock()
		starts := len(fake.startCalls)
		fake.mu.Unlock()
		if starts != 0 {
			t.Fatalf("StartTurn calls for deleted job = %d, want 0", starts)
		}
		st, _ := store.Load()
		if js := st.Jobs["zzz-deleted"]; js != nil && (js.ActiveRun != nil || len(js.Runs) != 0) {
			t.Fatalf("zzz-deleted state = %+v, want no run dispatched or recorded", js)
		}
	})

	t.Run("same_job_deleted_during_ReadTarget_never_calls_StartTurn", func(t *testing.T) {
		t.Parallel()
		anchor := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
		slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		dir, _, fake, loop, svc := newTestService(t, slot.Add(time.Second))
		fake.addTarget("local:sess-same", "inst-same", false)

		writeJobFile(t, dir, "target-job", `
cron = "0 * * * *"
timezone = "UTC"
session = "local:sess-same"
prompt = "must-not-start"
created_at = "2026-12-07T07:00:00Z"
`, anchor)

		readEntered := make(chan struct{})
		readRelease := make(chan struct{})
		var once sync.Once
		fake.onRead = func(ref string) (Target, error, bool) {
			if ref == "local:sess-same" {
				once.Do(func() {
					close(readEntered)
					<-readRelease
				})
			}
			return Target{}, nil, false
		}

		tickDone := make(chan error, 1)
		go func() { tickDone <- loop.Tick(context.Background()) }()
		<-readEntered

		delDone := make(chan error, 1)
		go func() { delDone <- svc.Delete(context.Background(), "target-job") }()

		testwait.Until(t, "target-job file removed by Delete", func() bool {
			_, err := os.Stat(filepath.Join(dir, "target-job.toml"))
			return errors.Is(err, os.ErrNotExist)
		})
		close(readRelease)

		if err := <-tickDone; err != nil {
			t.Fatalf("Tick: %v", err)
		}
		if err := <-delDone; err != nil {
			t.Fatalf("Delete: %v", err)
		}

		fake.mu.Lock()
		starts := len(fake.startCalls)
		fake.mu.Unlock()
		if starts != 0 {
			t.Fatalf("StartTurn calls after Delete during ReadTarget = %d, want 0", starts)
		}
	})

	t.Run("tick_between_beginDelete_and_remove_keeps_barrier_and_never_dispatches", func(t *testing.T) {
		t.Parallel()
		anchor := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
		slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		dir, _, fake, loop, svc := newTestService(t, slot.Add(time.Second))
		fake.addTarget("local:sess-inter", "inst-inter", false)

		writeJobFile(t, dir, "interleaved-del", `
cron = "0 * * * *"
timezone = "UTC"
session = "local:sess-inter"
prompt = "must-not-resurrect"
created_at = "2026-12-07T07:00:00Z"
`, anchor)

		// Simulate the window between beginDelete and os.Remove: the file is
		// still on disk when a Tick runs refreshDefinitions + applyDefinitions.
		prev, hadPrev := loop.beginDelete("interleaved-del")
		if err := loop.Tick(context.Background()); err != nil {
			t.Fatalf("Tick between beginDelete and remove: %v", err)
		}
		if !loop.isDeleting("interleaved-del") {
			t.Fatal("applyDefinitions cleared deleting barrier while file still existed on disk")
		}
		if len(fake.startCalls) != 0 {
			t.Fatalf("StartTurn calls while deleting barrier held = %d, want 0", len(fake.startCalls))
		}
		if _, ok := loop.CachedDefinition("interleaved-del"); ok {
			t.Fatal("applyDefinitions resurrected deleting job into Loop.jobs")
		}

		// Rollback clears the barrier cleanly.
		loop.rollbackDelete("interleaved-del", prev, hadPrev)
		if loop.isDeleting("interleaved-del") {
			t.Fatal("rollbackDelete left deleting barrier set")
		}

		// cancelDeleted clears the barrier immediately when acquirePass fails on
		// ctx.Err() with no pass active, and defers clear until releasePass when a
		// pass is active.
		prev, hadPrev = loop.beginDelete("interleaved-del")
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := loop.cancelDeleted(canceledCtx, "interleaved-del", prev, hadPrev); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelDeleted(canceled, no active pass) = %v, want context.Canceled", err)
		}
		if loop.isDeleting("interleaved-del") {
			t.Fatal("cancelDeleted(canceled, no active pass) leaked deleting barrier")
		}

		prev, hadPrev = loop.beginDelete("interleaved-del")
		if err := loop.acquirePass(context.Background()); err != nil {
			t.Fatalf("acquirePass: %v", err)
		}
		if err := loop.cancelDeleted(canceledCtx, "interleaved-del", prev, hadPrev); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelDeleted(canceled) = %v, want context.Canceled", err)
		}
		if !loop.isDeleting("interleaved-del") {
			t.Fatal("cancelDeleted(canceled) cleared deleting barrier while pass was still active")
		}
		loop.releasePass()
		if loop.isDeleting("interleaved-del") {
			t.Fatal("releasePass did not clear deferred deleting barrier on pass exit")
		}

		// Normal Service.Delete completion removes the file and clears the barrier.
		if err := svc.Delete(context.Background(), "interleaved-del"); err != nil {
			t.Fatalf("Service.Delete: %v", err)
		}
		if loop.isDeleting("interleaved-del") {
			t.Fatal("completed Service.Delete left deleting barrier set")
		}
	})

	t.Run("cancelDeleted_ctx_cancel_mid_pass_prevents_dispatch_and_clears_on_pass_exit", func(t *testing.T) {
		t.Parallel()
		anchor := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
		slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		dir, store, fake, loop, svc := newTestService(t, slot.Add(time.Second))
		fake.addTarget("local:sess-midcancel", "inst-mc", false)

		writeJobFile(t, dir, "aaa-blocker", `
cron = "0 * * * *"
timezone = "UTC"
session = "fresh"
model = "anthropic/claude-sonnet-4.5"
cwd = "/srv/repo"
prompt = "block"
created_at = "2026-12-07T07:00:00Z"
`, anchor)
		writeJobFile(t, dir, "zzz-cancel-del", `
cron = "0 * * * *"
timezone = "UTC"
session = "local:sess-midcancel"
prompt = "must-not-fire-after-canceled-delete"
created_at = "2026-12-07T07:00:00Z"
`, anchor)

		entered := make(chan struct{})
		release := make(chan struct{})
		fake.onCreate = func(in LaunchInput) (LaunchResult, error, bool) {
			if in.JobID == "aaa-blocker" {
				close(entered)
				<-release
			}
			return LaunchResult{}, nil, false
		}

		tickDone := make(chan error, 1)
		go func() { tickDone <- loop.Tick(context.Background()) }()
		<-entered

		delCtx, cancelDel := context.WithCancel(context.Background())
		delDone := make(chan error, 1)
		go func() { delDone <- svc.Delete(delCtx, "zzz-cancel-del") }()

		testwait.Until(t, "zzz-cancel-del file removed by Delete", func() bool {
			_, err := os.Stat(filepath.Join(dir, "zzz-cancel-del.toml"))
			return errors.Is(err, os.ErrNotExist)
		})
		// Cancel Delete caller ctx while Tick still holds the pre-delete pass.
		cancelDel()
		if err := <-delDone; !errors.Is(err, context.Canceled) {
			t.Fatalf("Delete(canceled mid-pass) = %v, want context.Canceled", err)
		}
		if !loop.isDeleting("zzz-cancel-del") {
			t.Fatal("deleting barrier cleared before active pre-delete Tick exited")
		}

		close(release)
		if err := <-tickDone; err != nil {
			t.Fatalf("Tick: %v", err)
		}
		if loop.isDeleting("zzz-cancel-del") {
			t.Fatal("deleting barrier leaked after active pre-delete Tick exited")
		}
		fake.mu.Lock()
		starts := len(fake.startCalls)
		fake.mu.Unlock()
		if starts != 0 {
			t.Fatalf("StartTurn calls for deleted job after canceled Delete = %d, want 0", starts)
		}
		st, _ := store.Load()
		if js := st.Jobs["zzz-cancel-del"]; js != nil && (js.ActiveRun != nil || len(js.Runs) != 0) {
			t.Fatalf("zzz-cancel-del state = %+v, want no run dispatched or recorded", js)
		}
	})
}

func TestService_BuildViewReportsDueOccurrenceWithinGraceFirst(t *testing.T) {
	t.Parallel()

	anchor := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
	dueSlot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	slot9 := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	slot10 := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	slot11 := time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC)

	dir, store, fake, _, svc := newTestService(t, dueSlot.Add(10*time.Minute))

	writeJobFile(t, dir, "due-job", `
cron = "0 * * * *"
timezone = "UTC"
session = "fresh"
model = "anthropic/claude-sonnet-4.5"
cwd = "/srv/repo"
prompt = "hourly"
grace = "30m"
created_at = "2026-12-07T07:00:00Z"
`, anchor)
	writeJobFile(t, dir, "no-state-job", `
cron = "0 * * * *"
timezone = "UTC"
session = "fresh"
model = "anthropic/claude-sonnet-4.5"
cwd = "/srv/repo"
prompt = "hourly"
grace = "30m"
created_at = "2026-12-07T07:00:00Z"
`, anchor)
	writeJobFile(t, dir, "disabled-job", `
enabled = false
cron = "0 * * * *"
timezone = "UTC"
session = "fresh"
model = "anthropic/claude-sonnet-4.5"
cwd = "/srv/repo"
prompt = "hourly"
grace = "30m"
created_at = "2026-12-07T07:00:00Z"
`, anchor)
	writeJobFile(t, dir, "paused-job", `
cron = "0 * * * *"
timezone = "UTC"
session = "fresh"
model = "anthropic/claude-sonnet-4.5"
cwd = "/srv/repo"
prompt = "hourly"
grace = "30m"
created_at = "2026-12-07T07:00:00Z"
`, anchor)

	if err := store.Save(State{
		Version: StateVersion,
		Jobs: map[string]*JobState{
			"due-job":      {LastSlot: anchor},
			"disabled-job": {LastSlot: anchor, PausedBy: PausedByUser},
			"paused-job":   {LastSlot: anchor, PausedBy: PausedByFailStreak},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Within grace (now = 08:10, due = 08:00, grace = 30m): due slot is [0], followed by 09:00 and 10:00.
	gotDue, err := svc.Get(context.Background(), "due-job")
	if err != nil {
		t.Fatalf("Get(due-job): %v", err)
	}
	wantDue := []time.Time{dueSlot, slot9, slot10}
	if len(gotDue.NextOccurrences) != 3 || !gotDue.NextOccurrences[0].Equal(wantDue[0]) || !gotDue.NextOccurrences[1].Equal(wantDue[1]) || !gotDue.NextOccurrences[2].Equal(wantDue[2]) {
		t.Fatalf("due-job NextOccurrences = %v, want %v", gotDue.NextOccurrences, wantDue)
	}

	// Enabled job without LastSlot falls back to max(created_at, mtime).
	gotNoState, err := svc.Get(context.Background(), "no-state-job")
	if err != nil {
		t.Fatalf("Get(no-state-job): %v", err)
	}
	if len(gotNoState.NextOccurrences) != 3 || !gotNoState.NextOccurrences[0].Equal(dueSlot) {
		t.Fatalf("no-state-job NextOccurrences = %v, want [08:00, 09:00, 10:00]", gotNoState.NextOccurrences)
	}

	// Disabled and paused jobs keep strictly-future occurrences.
	for _, id := range []string{"disabled-job", "paused-job"} {
		v, err := svc.Get(context.Background(), id)
		if err != nil {
			t.Fatalf("Get(%s): %v", id, err)
		}
		if len(v.NextOccurrences) != 3 || !v.NextOccurrences[0].Equal(slot9) || !v.NextOccurrences[2].Equal(slot11) {
			t.Fatalf("%s NextOccurrences = %v, want strictly future [%v, %v, %v]", id, v.NextOccurrences, slot9, slot10, slot11)
		}
	}

	// Past grace (now = 08:45, due = 08:00, grace = 30m): due slot is excluded.
	fake.setNow(dueSlot.Add(45 * time.Minute))
	gotPastGrace, err := svc.Get(context.Background(), "due-job")
	if err != nil {
		t.Fatalf("Get(due-job past grace): %v", err)
	}
	if len(gotPastGrace.NextOccurrences) != 3 || !gotPastGrace.NextOccurrences[0].Equal(slot9) || !gotPastGrace.NextOccurrences[2].Equal(slot11) {
		t.Fatalf("due-job past grace NextOccurrences = %v, want strictly future [%v, %v, %v]", gotPastGrace.NextOccurrences, slot9, slot10, slot11)
	}
}

func TestService_RunsReturnsErrorOnCorruptStateAndServesDegradedBestEffort(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	dir, _, _, _, svc := newTestService(t, now)

	writeJobFile(t, dir, "runs-job", `
cron = "0 * * * *"
timezone = "UTC"
session = "fresh"
model = "anthropic/claude-sonnet-4.5"
cwd = "/srv/repo"
prompt = "hourly"
created_at = "2026-12-07T07:00:00Z"
`, now.Add(-time.Hour))

	// Healthy empty state: existing job returns empty slice; missing job returns ErrNotFound.
	if got, err := svc.Runs(context.Background(), "runs-job", 20, 0); err != nil || len(got) != 0 {
		t.Fatalf("Runs(healthy empty) = (%v, %v), want ([], nil)", got, err)
	}
	if _, err := svc.Runs(context.Background(), "missing-job", 20, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Runs(missing) = %v, want ErrNotFound", err)
	}

	// Corrupt state.json with existing job file must surface ErrReadOnly, not [].
	statePath := filepath.Join(dir, "state.json")
	if err := os.WriteFile(statePath, []byte("{corrupt json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := svc.Runs(context.Background(), "runs-job", 20, 0); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("Runs(corrupt state) = (%v, %v), want ErrReadOnly", got, err)
	}

	// Decodable-but-degraded state (unsupported version with readable job runs) still serves best-effort.
	degraded := `{"version": 99, "jobs": {"runs-job": {"runs": [{"run_id": "run_v99_1", "slot": "2026-12-07T08:00:00Z", "status": "succeeded"}]}}}`
	if err := os.WriteFile(statePath, []byte(degraded), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := svc.Runs(context.Background(), "runs-job", 20, 0)
	if err != nil || len(got) != 1 || got[0].RunID != "run_v99_1" {
		t.Fatalf("Runs(degraded decodable state) = (%+v, %v), want [run_v99_1], nil", got, err)
	}
}

func TestRunNow_RefusesDeletingOrDeletedJob(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	dir, store, fake, loop, svc := newTestService(t, now)
	fake.addTarget("local:sess-rn", "inst-rn", false)

	// (c) Plain RunNow on an existing file still works.
	res, err := svc.Create(context.Background(), JobInput{
		Name:      "Alive Job",
		Cron:      "0 8 * * *",
		Timezone:  "UTC",
		Session:   "local:sess-rn",
		Prompt:    "run-now-ok",
		CreatedBy: "user",
	})
	if err != nil {
		t.Fatalf("Create(alive): %v", err)
	}
	aliveID := res.Job.Definition.ID
	run, err := svc.RunNow(context.Background(), aliveID)
	if err != nil || run.Status != StatusRunning {
		t.Fatalf("RunNow(existing) = (%+v, %v), want running", run, err)
	}
	fake.setTurn("local:sess-rn", run.TurnID, RunStatus{Status: appwire.TurnStatusCompleted})
	if err := loop.Tick(context.Background()); err != nil {
		t.Fatalf("Tick settle alive: %v", err)
	}

	// (b) Armed delete barrier while file still exists: RunNow refuses with ErrNotFound.
	def, err := LoadDefinition(filepath.Join(dir, aliveID+".toml"))
	if err != nil {
		t.Fatalf("LoadDefinition: %v", err)
	}
	startsBefore := len(fake.startCalls)
	prev, hadPrev := loop.beginDelete(aliveID)
	if _, err := loop.RunNow(context.Background(), def); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RunNow(barrier armed) = %v, want ErrNotFound", err)
	}
	if len(fake.startCalls) != startsBefore {
		t.Fatalf("RunNow(barrier armed) called StartTurn (%d -> %d)", startsBefore, len(fake.startCalls))
	}
	loop.rollbackDelete(aliveID, prev, hadPrev)

	// (b2) Delete races RunNow while RunNow is inside ReadTarget (before claim):
	// claim mutateJob closure under l.mu refuses with ErrNotFound and dispatches nothing.
	readEntered := make(chan struct{})
	readRelease := make(chan struct{})
	var once sync.Once
	fake.onRead = func(ref string) (Target, error, bool) {
		if ref == "local:sess-rn" {
			once.Do(func() {
				close(readEntered)
				<-readRelease
			})
		}
		return Target{}, nil, false
	}
	rnErrCh := make(chan error, 1)
	go func() {
		_, rErr := loop.RunNow(context.Background(), def)
		rnErrCh <- rErr
	}()
	<-readEntered
	delDone := make(chan error, 1)
	go func() { delDone <- svc.Delete(context.Background(), aliveID) }()
	testwait.Until(t, "file removed while RunNow in ReadTarget", func() bool {
		_, statErr := os.Stat(filepath.Join(dir, aliveID+".toml"))
		return errors.Is(statErr, os.ErrNotExist)
	})
	close(readRelease)
	if rErr := <-rnErrCh; !errors.Is(rErr, ErrNotFound) {
		t.Fatalf("RunNow(deleted mid-ReadTarget) = %v, want ErrNotFound", rErr)
	}
	if dErr := <-delDone; dErr != nil {
		t.Fatalf("Delete: %v", dErr)
	}
	fake.onRead = nil
	if len(fake.startCalls) != startsBefore {
		t.Fatalf("RunNow(deleted mid-ReadTarget) called StartTurn (%d -> %d)", startsBefore, len(fake.startCalls))
	}

	// (a) Delete completed: RunNow with stale Definition refuses with ErrNotFound,
	// leaves ActiveRun nil, and dispatches nothing.
	if _, err := loop.RunNow(context.Background(), def); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RunNow(after Delete completed) = %v, want ErrNotFound", err)
	}
	if len(fake.startCalls) != startsBefore {
		t.Fatalf("RunNow(after Delete completed) called StartTurn (%d -> %d)", startsBefore, len(fake.startCalls))
	}
	if js := loadJobState(t, store, aliveID); js != nil && js.ActiveRun != nil {
		t.Fatalf("ActiveRun after refused RunNow = %+v, want nil", js.ActiveRun)
	}
}

func TestFailStreak_ConcurrentDeleteSkipsPauseAndRepair(t *testing.T) {
	t.Parallel()

	setup := func(t *testing.T) (string, *Store, *fakeAdapter, *Loop, *Service, time.Time) {
		t.Helper()
		anchor := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
		slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		dir, store, fake, loop, svc := newTestService(t, slot.Add(10*time.Second))

		writeJobFile(t, dir, "del-streak", `
cron = "0 * * * *"
timezone = "UTC"
session = "local:sess-work"
prompt = "run"
created_by = "model:local:sess-creator"
created_at = "2026-12-07T07:00:00Z"
`, anchor)
		if err := store.Save(State{
			Version: StateVersion,
			Jobs: map[string]*JobState{
				"del-streak": {
					LastSlot:   slot,
					FailStreak: 4,
					ActiveRun: &Run{
						RunID:      "run_ds_5",
						Slot:       slot,
						Status:     StatusRunning,
						Ref:        "local:sess-work",
						SessionID:  "sess-work",
						InstanceID: "inst-work",
						TurnID:     "turn-ds-5",
						Attempt:    1,
						StartedAt:  slot,
					},
				},
			},
		}); err != nil {
			t.Fatal(err)
		}
		fake.addTarget("local:sess-work", "inst-work", false)
		fake.addTarget("local:sess-creator", "inst-creator", false)
		return dir, store, fake, loop, svc, slot
	}

	t.Run("fifth_failure_with_concurrent_delete_skips_pause_and_repair", func(t *testing.T) {
		t.Parallel()
		dir, store, fake, loop, svc, _ := setup(t)

		pollEntered := make(chan struct{})
		pollRelease := make(chan struct{})
		var once sync.Once
		fake.onPoll = func(_, _, turnID string) (RunStatus, error, bool) {
			if turnID == "turn-ds-5" {
				once.Do(func() {
					close(pollEntered)
					<-pollRelease
				})
				return RunStatus{Status: appwire.TurnStatusFailed, Error: "boom"}, nil, true
			}
			return RunStatus{}, nil, false
		}

		tickDone := make(chan error, 1)
		go func() { tickDone <- loop.Tick(context.Background()) }()
		<-pollEntered

		delDone := make(chan error, 1)
		go func() { delDone <- svc.Delete(context.Background(), "del-streak") }()
		testwait.Until(t, "del-streak file removed during PollTurn", func() bool {
			_, err := os.Stat(filepath.Join(dir, "del-streak.toml"))
			return errors.Is(err, os.ErrNotExist)
		})
		close(pollRelease)

		if err := <-tickDone; err != nil {
			t.Fatalf("Tick: %v", err)
		}
		if err := <-delDone; err != nil {
			t.Fatalf("Delete: %v", err)
		}

		fake.mu.Lock()
		starts := append([]TurnInput(nil), fake.startCalls...)
		fake.mu.Unlock()
		for _, sc := range starts {
			if sc.Ref == "local:sess-creator" || sc.Repair {
				t.Fatalf("unexpected repair StartTurn for deleting job: %+v", sc)
			}
		}
		js := loadJobState(t, store, "del-streak")
		if js.PausedBy != "" {
			t.Fatalf("PausedBy = %q, want empty while job is deleting", js.PausedBy)
		}
		if !js.RepairSentAt.IsZero() || js.RepairsTotal != 0 {
			t.Fatalf("repair metadata = (sent=%v, total=%d), want none", js.RepairSentAt, js.RepairsTotal)
		}
		if js.FailStreak != 5 {
			t.Fatalf("FailStreak = %d, want 5", js.FailStreak)
		}
	})

	t.Run("fifth_failure_without_delete_pauses_and_sends_repair", func(t *testing.T) {
		t.Parallel()
		_, store, fake, loop, _, _ := setup(t)
		fake.setTurn("local:sess-work", "turn-ds-5", RunStatus{Status: appwire.TurnStatusFailed, Error: "boom"})

		if err := loop.Tick(context.Background()); err != nil {
			t.Fatalf("Tick: %v", err)
		}
		js := loadJobState(t, store, "del-streak")
		if js.PausedBy != PausedByFailStreak {
			t.Fatalf("PausedBy = %q, want %q", js.PausedBy, PausedByFailStreak)
		}
		if js.RepairSentAt.IsZero() || js.RepairsTotal != 1 {
			t.Fatalf("repair metadata = (sent=%v, total=%d), want sent with total=1", js.RepairSentAt, js.RepairsTotal)
		}
		var repairStarts int
		for _, sc := range fake.startCalls {
			if sc.Ref == "local:sess-creator" && sc.Repair {
				repairStarts++
			}
		}
		if repairStarts != 1 {
			t.Fatalf("repair StartTurn count = %d, want 1", repairStarts)
		}
	})
}

func TestRunNow_BrokenFileFallsBackToCachedDefinition(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 7, 8, 30, 0, 0, time.UTC)
	dir, store, fake, loop, svc := newTestService(t, now)
	fake.addTarget("local:sess-cached", "inst-cached", false)

	created, err := svc.Create(context.Background(), JobInput{
		Name:      "Cached Manual Job",
		Cron:      "0 * * * *",
		Timezone:  "UTC",
		Session:   "local:sess-cached",
		Prompt:    "cached prompt",
		CreatedBy: "user",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	id := created.Job.Definition.ID
	path := filepath.Join(dir, id+".toml")

	// Break the file on disk while loop still holds the last-good definition.
	if err := os.WriteFile(path, []byte("cron = \"not a valid cron\"\nprompt = \"broken\"\n"), 0o600); err != nil {
		t.Fatalf("corrupt file: %v", err)
	}

	run, err := svc.RunNow(context.Background(), id)
	if err != nil {
		t.Fatalf("RunNow(broken cached file): %v", err)
	}
	if run.Status != StatusRunning || !run.Manual {
		t.Fatalf("RunNow run = %+v, want manual StatusRunning", run)
	}
	if len(fake.startCalls) != 1 || fake.startCalls[0].Input != "cached prompt" || fake.startCalls[0].Ref != "local:sess-cached" {
		t.Fatalf("StartTurn calls = %+v, want cached prompt on local:sess-cached", fake.startCalls)
	}

	// Settle the first manual run, then add root enabled = false to the broken file.
	fake.setTurn("local:sess-cached", run.TurnID, RunStatus{Status: appwire.TurnStatusCompleted})
	if err := loop.Tick(context.Background()); err != nil {
		t.Fatalf("Tick(settle first manual): %v", err)
	}
	if err := os.WriteFile(path, []byte("enabled = false\ncron = \"not a valid cron\"\nprompt = \"broken\"\n"), 0o600); err != nil {
		t.Fatalf("corrupt disabled file: %v", err)
	}

	view, err := svc.Get(context.Background(), id)
	if err != nil {
		t.Fatalf("Get(broken disabled): %v", err)
	}
	if view.Definition.Enabled {
		t.Fatalf("Get(broken disabled).Enabled = true, want false from root enabled = false")
	}

	// Manual RunNow still runs on the disabled broken cached job without re-enabling it.
	run2, err := svc.RunNow(context.Background(), id)
	if err != nil {
		t.Fatalf("RunNow(broken cached disabled file): %v", err)
	}
	if run2.Status != StatusRunning || !run2.Manual {
		t.Fatalf("RunNow disabled run = %+v, want manual StatusRunning", run2)
	}
	fake.setTurn("local:sess-cached", run2.TurnID, RunStatus{Status: appwire.TurnStatusCompleted})
	fake.advance(time.Hour) // past 09:00 scheduled slot
	if err := loop.Tick(context.Background()); err != nil {
		t.Fatalf("Tick(after disabled manual run): %v", err)
	}
	js := loadJobState(t, store, id)
	if js.PausedBy != PausedByUser {
		t.Fatalf("PausedBy = %q, want %q", js.PausedBy, PausedByUser)
	}
	if len(fake.startCalls) != 2 {
		t.Fatalf("StartTurn count = %d, want 2 (no scheduled fire while root enabled = false)", len(fake.startCalls))
	}

	// Missing file (removed on disk or never existed) still returns ErrNotFound.
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove file: %v", err)
	}
	if _, err := svc.RunNow(context.Background(), id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RunNow(removed file) = %v, want ErrNotFound", err)
	}
	if _, err := svc.RunNow(context.Background(), "does-not-exist"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("RunNow(missing id) = %v, want ErrNotFound", err)
	}
}

func TestFailStreak_LivePausedFileHashAndSendRepairRaces(t *testing.T) {
	t.Parallel()

	t.Run("concurrent_upsert_during_poll_preserves_fail_streak_pause_on_next_tick", func(t *testing.T) {
		t.Parallel()
		slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		dir, store, fake, loop, svc := newTestService(t, slot.Add(10*time.Second))
		fake.addTarget("local:sess-upsert-streak", "inst-upsert-streak", false)

		created, err := svc.Create(context.Background(), JobInput{
			Name:           "Upsert Streak",
			DeclarationKey: "upsert-streak-key",
			Cron:           "0 * * * *",
			Timezone:       "UTC",
			Session:        "local:sess-upsert-streak",
			Prompt:         "v1",
			CreatedBy:      "user",
		})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		id := created.Job.Definition.ID
		if err := store.Save(State{
			Version: StateVersion,
			Jobs: map[string]*JobState{
				id: {
					LastSlot:   slot,
					FailStreak: 4,
					ActiveRun: &Run{
						RunID:      "run_upsert_streak_5",
						Slot:       slot,
						Status:     StatusRunning,
						Ref:        "local:sess-upsert-streak",
						SessionID:  "sess-upsert-streak",
						InstanceID: "inst-upsert-streak",
						TurnID:     "turn-upsert-streak-5",
						Attempt:    1,
						StartedAt:  slot,
					},
				},
			},
		}); err != nil {
			t.Fatal(err)
		}

		pollEntered := make(chan struct{})
		pollRelease := make(chan struct{})
		var once sync.Once
		fake.onPoll = func(_, _, turnID string) (RunStatus, error, bool) {
			if turnID == "turn-upsert-streak-5" {
				once.Do(func() {
					close(pollEntered)
					<-pollRelease
				})
				return RunStatus{Status: appwire.TurnStatusFailed, Error: "boom"}, nil, true
			}
			return RunStatus{}, nil, false
		}

		tickDone := make(chan error, 1)
		go func() { tickDone <- loop.Tick(context.Background()) }()
		<-pollEntered

		// Concurrent upsert (Enabled omitted) rewrites the TOML file while PollTurn is in flight.
		if _, err := svc.Create(context.Background(), JobInput{
			Name:           "Upsert Streak",
			DeclarationKey: "upsert-streak-key",
			Cron:           "0 * * * *",
			Timezone:       "UTC",
			Session:        "local:sess-upsert-streak",
			Prompt:         "v2-concurrent-upsert",
			CreatedBy:      "user",
		}); err != nil {
			t.Fatalf("concurrent upsert: %v", err)
		}
		close(pollRelease)
		if err := <-tickDone; err != nil {
			t.Fatalf("Tick 1: %v", err)
		}

		wantHash := fileSHA256(t, filepath.Join(dir, id+".toml"))
		js := loadJobState(t, store, id)
		if js.PausedBy != PausedByFailStreak || js.PausedFileHash != wantHash {
			t.Fatalf("after Tick 1: PausedBy=%q PausedFileHash=%q, want (%q, %q)", js.PausedBy, js.PausedFileHash, PausedByFailStreak, wantHash)
		}

		// Next tick must keep the fail_streak pause instead of clearing it as a hand edit.
		fake.onPoll = nil
		fake.advance(time.Hour)
		if err := loop.Tick(context.Background()); err != nil {
			t.Fatalf("Tick 2: %v", err)
		}
		js = loadJobState(t, store, id)
		if js.PausedBy != PausedByFailStreak || js.FailStreak != 5 {
			t.Fatalf("after Tick 2: PausedBy=%q FailStreak=%d, want fail_streak pause preserved with streak=5", js.PausedBy, js.FailStreak)
		}
	})

	t.Run("concurrent_enable_during_sendRepair_skips_turn_and_metadata_writes", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name       string
			blockOn    string // "read" or "start_ok" or "start_err"
			wantStarts int
		}{
			{name: "enable_during_ReadTarget_skips_StartTurn", blockOn: "read", wantStarts: 0},
			{name: "enable_during_StartTurn_success_skips_RepairSentAt", blockOn: "start_ok", wantStarts: 1},
			{name: "enable_during_StartTurn_error_skips_RepairError", blockOn: "start_err", wantStarts: 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				anchor := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
				slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
				dir, store, fake, loop, svc := newTestService(t, slot.Add(10*time.Second))
				writeJobFile(t, dir, "repair-resume", `
cron = "0 * * * *"
timezone = "UTC"
session = "local:sess-work"
prompt = "run"
created_by = "model:local:sess-creator"
created_at = "2026-12-07T07:00:00Z"
`, anchor)
				if err := store.Save(State{
					Version: StateVersion,
					Jobs: map[string]*JobState{
						"repair-resume": {
							LastSlot:   slot,
							FailStreak: 4,
							ActiveRun: &Run{
								RunID:      "run_repair_resume_5",
								Slot:       slot,
								Status:     StatusRunning,
								Ref:        "local:sess-work",
								SessionID:  "sess-work",
								InstanceID: "inst-work",
								TurnID:     "turn-repair-resume-5",
								Attempt:    1,
								StartedAt:  slot,
							},
						},
					},
				}); err != nil {
					t.Fatal(err)
				}
				fake.addTarget("local:sess-work", "inst-work", false)
				fake.addTarget("local:sess-creator", "inst-creator", false)
				fake.setTurn("local:sess-work", "turn-repair-resume-5", RunStatus{Status: appwire.TurnStatusFailed, Error: "boom"})

				entered := make(chan struct{})
				release := make(chan struct{})
				var once sync.Once
				if tc.blockOn == "read" {
					fake.onRead = func(ref string) (Target, error, bool) {
						if ref == "local:sess-creator" {
							once.Do(func() {
								close(entered)
								<-release
							})
						}
						return Target{}, nil, false
					}
				} else {
					fake.onStart = func(in TurnInput) (TurnResult, error, bool) {
						if in.Repair {
							once.Do(func() {
								close(entered)
								<-release
							})
							if tc.blockOn == "start_err" {
								return TurnResult{}, errors.New("creator spawn timeout"), true
							}
						}
						return TurnResult{}, nil, false
					}
				}

				tickDone := make(chan error, 1)
				go func() { tickDone <- loop.Tick(context.Background()) }()
				<-entered

				// User clicks Enable while sendRepair is in flight.
				if err := svc.SetEnabled(context.Background(), "repair-resume", true); err != nil {
					t.Fatalf("SetEnabled(true): %v", err)
				}
				close(release)
				if err := <-tickDone; err != nil {
					t.Fatalf("Tick: %v", err)
				}

				var repairStarts int
				fake.mu.Lock()
				for _, sc := range fake.startCalls {
					if sc.Repair {
						repairStarts++
					}
				}
				fake.mu.Unlock()
				if repairStarts != tc.wantStarts {
					t.Fatalf("repair StartTurn calls = %d, want %d", repairStarts, tc.wantStarts)
				}
				js := loadJobState(t, store, "repair-resume")
				if js.PausedBy != "" || js.FailStreak != 0 {
					t.Fatalf("resumed job state = (PausedBy=%q, FailStreak=%d), want active with streak=0", js.PausedBy, js.FailStreak)
				}
				if !js.RepairSentAt.IsZero() || js.RepairsTotal != 0 || js.RepairError != "" {
					t.Fatalf("resumed job repair metadata = (sent=%v, total=%d, err=%q), want all cleared", js.RepairSentAt, js.RepairsTotal, js.RepairError)
				}
			})
		}
	})
}

func TestBuildView_LargeClockGapAnchorClamped(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 7, 15, 42, 37, 0, time.UTC)
	_, store, _, _, svc := newTestService(t, now)
	created, err := svc.Create(context.Background(), JobInput{
		Name:      "RTC Jump",
		Cron:      "* * * * *",
		Timezone:  "UTC",
		Model:     "anthropic/claude-sonnet-4.5",
		CWD:       "/srv/repo",
		Prompt:    "go",
		Grace:     "10m",
		CreatedBy: "user",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	id := created.Job.Definition.ID
	if err := store.Save(State{
		Version: StateVersion,
		Jobs: map[string]*JobState{
			id: {LastSlot: time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC)},
		},
	}); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	view, err := svc.Get(context.Background(), id)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	wantDue := time.Date(2026, 12, 7, 15, 42, 0, 0, time.UTC)
	if len(view.NextOccurrences) == 0 || !view.NextOccurrences[0].Equal(wantDue) {
		t.Fatalf("NextOccurrences = %v, want NextOccurrences[0]=%s", view.NextOccurrences, wantDue)
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("Get with 56-year LastSlot took %v, want bounded (<200ms)", elapsed)
	}
}

func TestRuns_MaxIntLimitWithPositiveOffsetDoesNotOverflow(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	_, store, _, _, svc := newTestService(t, now)
	created, err := svc.Create(context.Background(), JobInput{
		Name:      "Runs Overflow",
		Cron:      "0 * * * *",
		Timezone:  "UTC",
		Model:     "anthropic/claude-sonnet-4.5",
		CWD:       "/srv/repo",
		Prompt:    "go",
		CreatedBy: "user",
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	id := created.Job.Definition.ID
	if err := store.Save(State{
		Version: StateVersion,
		Jobs: map[string]*JobState{
			id: {
				LastSlot: now,
				Runs: []Run{
					{RunID: "run_3", Slot: now, Status: StatusSucceeded, EndedAt: now},
					{RunID: "run_2", Slot: now.Add(-time.Hour), Status: StatusSucceeded, EndedAt: now.Add(-time.Hour)},
					{RunID: "run_1", Slot: now.Add(-2 * time.Hour), Status: StatusSucceeded, EndedAt: now.Add(-2 * time.Hour)},
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	got, err := svc.Runs(context.Background(), id, math.MaxInt, 1)
	if err != nil {
		t.Fatalf("Runs(limit=MaxInt, offset=1): %v", err)
	}
	if len(got) != 2 || got[0].RunID != "run_2" || got[1].RunID != "run_1" {
		t.Fatalf("Runs(limit=MaxInt, offset=1) = %+v, want [run_2, run_1]", got)
	}
}

func TestDelete_ExplicitRefUncertainRunPreservesTargetAcrossRetryAndUncachedDelete(t *testing.T) {
	t.Parallel()

	t.Run("cached_explicit_ref_delete_lookup_error_then_tick_cleanup_still_interrupts", func(t *testing.T) {
		t.Parallel()
		anchor := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
		slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		ref := "peer-delete-ref:sess-cached"
		dir, store, fake, loop, svc := newTestService(t, slot.Add(time.Minute))
		fake.addTarget(ref, "inst-del-cached", false)

		writeJobFile(t, dir, "delete-cached-ref", `
cron = "0 8 * * *"
timezone = "UTC"
session = "`+ref+`"
prompt = "go"
created_at = "2026-12-07T07:00:00Z"
`, anchor)

		// Tick 1 caches the definition in l.jobs, claims slot, and simulates StartTurn
		// landing on the peer while its response is lost (ActiveRun.Ref persisted before StartTurn, StartUncertain=true).
		var mutID string
		fake.onStart = func(in TurnInput) (TurnResult, error, bool) {
			mutID = in.ClientMutationID
			fake.setTurnReceipt(ref, in.ClientMutationID, TurnResult{
				SessionID:  "sess-cached",
				InstanceID: "inst-del-cached",
				TurnID:     "turn-del-cached-landed",
			})
			fake.setActiveTurn(ref, "turn-del-cached-landed")
			return TurnResult{}, errors.New("connection reset"), true
		}
		if err := loop.Tick(context.Background()); err != nil {
			t.Fatalf("Tick 1: %v", err)
		}
		fake.onStart = nil
		if mutID == "" {
			t.Fatal("StartTurn did not run")
		}
		if js := loadJobState(t, store, "delete-cached-ref"); js.ActiveRun == nil || !js.ActiveRun.StartUncertain || js.ActiveRun.Ref != ref {
			t.Fatalf("ActiveRun after uncertain StartTurn = %+v, want StartUncertain=true Ref=%q", js.ActiveRun, ref)
		}

		// First Delete removes the .toml file and hits a transient LookupTurn error.
		lookupErr := errors.New("peer-delete-ref transiently unreachable")
		fake.onLookupTurn = func(string, string) (TurnResult, bool, error, bool) {
			return TurnResult{}, false, lookupErr, true
		}
		if err := svc.Delete(context.Background(), "delete-cached-ref"); !errors.Is(err, lookupErr) {
			t.Fatalf("Delete(transient lookup err) = %v, want lookupErr", err)
		}

		// Peer recovers: next Tick runs deleted-job cleanup with NO definition file
		// and NO l.jobs entry; it must STILL resolve via persisted ActiveRun.Ref and interrupt.
		fake.onLookupTurn = nil
		fake.advance(time.Minute)
		if err := loop.Tick(context.Background()); err != nil {
			t.Fatalf("Tick(deleted-job cleanup): %v", err)
		}
		if len(fake.interruptCalls) != 1 || fake.interruptCalls[0].ref != ref {
			t.Fatalf("interruptCalls after cleanup = %+v, want 1 interrupt on %q", fake.interruptCalls, ref)
		}
		js := loadJobState(t, store, "delete-cached-ref")
		if js.ActiveRun != nil || len(js.Runs) != 1 || js.Runs[0].TurnID != "turn-del-cached-landed" || js.Runs[0].Ref != ref {
			t.Fatalf("state after cleanup = %+v, want cleared ActiveRun + run with TurnID=turn-del-cached-landed Ref=%q", js, ref)
		}
	})

	t.Run("never_cached_explicit_ref_RunNow_then_Delete_interrupts_on_first_attempt", func(t *testing.T) {
		t.Parallel()
		anchor := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
		now := time.Date(2026, 12, 7, 8, 5, 0, 0, time.UTC)
		ref := "peer-delete-ref:sess-uncached"
		dir, store, fake, _, svc := newTestService(t, now)
		fake.addTarget(ref, "inst-del-uncached", false)

		// Place explicit-ref TOML on disk without ever ticking the loop (not in l.jobs).
		writeJobFile(t, dir, "delete-uncached-ref", `
cron = "0 9 * * *"
timezone = "UTC"
session = "`+ref+`"
prompt = "manual"
created_at = "2026-12-07T07:00:00Z"
`, anchor)

		// RunNow lands the turn on the peer, then both StartTurn and its post-error
		// LookupTurn fail transiently, leaving a manual StatusClaimed ActiveRun with Ref == "".
		fake.onStart = func(in TurnInput) (TurnResult, error, bool) {
			fake.setTurnReceipt(ref, in.ClientMutationID, TurnResult{
				SessionID:  "sess-uncached",
				InstanceID: "inst-del-uncached",
				TurnID:     "turn-del-uncached-landed",
			})
			fake.setActiveTurn(ref, "turn-del-uncached-landed")
			return TurnResult{}, errors.New("broken pipe"), true
		}
		fake.onLookupTurn = func(string, string) (TurnResult, bool, error, bool) {
			return TurnResult{}, false, errors.New("transient lookup err"), true
		}
		if _, err := svc.RunNow(context.Background(), "delete-uncached-ref"); err == nil {
			t.Fatal("RunNow succeeded, want transport error")
		}
		fake.onStart = nil
		fake.onLookupTurn = nil

		// Peer is healthy when Delete runs (job was never cached in l.jobs):
		// Service.Delete must load the definition before os.Remove so cancelDeleted
		// resolves and interrupts turn-del-uncached-landed on the very first attempt.
		if err := svc.Delete(context.Background(), "delete-uncached-ref"); err != nil {
			t.Fatalf("Delete(never-cached explicit-ref): %v", err)
		}
		if len(fake.interruptCalls) != 1 || fake.interruptCalls[0].ref != ref {
			t.Fatalf("interruptCalls = %+v, want 1 interrupt on %q", fake.interruptCalls, ref)
		}
		js := loadJobState(t, store, "delete-uncached-ref")
		if js.ActiveRun != nil || len(js.Runs) != 1 || js.Runs[0].TurnID != "turn-del-uncached-landed" || js.Runs[0].Ref != ref {
			t.Fatalf("state after Delete = %+v, want cleared ActiveRun + run with TurnID=turn-del-uncached-landed Ref=%q", js, ref)
		}
	})

	t.Run("queued_tick_ahead_of_cancelDeleted_still_interrupts_landed_turn", func(t *testing.T) {
		t.Parallel()
		anchor := time.Date(2026, 12, 7, 7, 0, 0, 0, time.UTC)
		slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
		ref := "peer-delete-ref:sess-queued"
		dir, store, fake, loop, svc := newTestService(t, slot.Add(time.Minute))
		fake.addTarget(ref, "inst-del-queued", false)

		writeJobFile(t, dir, "delete-queued-ref", `
cron = "0 8 * * *"
timezone = "UTC"
session = "`+ref+`"
prompt = "go"
created_at = "2026-12-07T07:00:00Z"
`, anchor)

		// Tick 1 caches definition in l.jobs and leaves an uncertain claimed run
		// (ActiveRun.Ref == "", StartUncertain == true) whose turn landed on peer.
		fake.onStart = func(in TurnInput) (TurnResult, error, bool) {
			fake.setTurnReceipt(ref, in.ClientMutationID, TurnResult{
				SessionID:  "sess-queued",
				InstanceID: "inst-del-queued",
				TurnID:     "turn-del-queued-landed",
			})
			fake.setActiveTurn(ref, "turn-del-queued-landed")
			return TurnResult{}, errors.New("connection reset"), true
		}
		if err := loop.Tick(context.Background()); err != nil {
			t.Fatalf("Tick 1: %v", err)
		}
		fake.onStart = nil

		// Hold the pass semaphore (simulating an in-flight pass while a queued Tick
		// runs ahead of cancelDeleted after Service.Delete finishes beginDelete + os.Remove).
		if err := loop.acquirePass(context.Background()); err != nil {
			t.Fatalf("acquirePass: %v", err)
		}
		delDone := make(chan error, 1)
		go func() { delDone <- svc.Delete(context.Background(), "delete-queued-ref") }()
		testwait.Until(t, "delete-queued-ref.toml removed while pass held", func() bool {
			_, err := os.Stat(filepath.Join(dir, "delete-queued-ref.toml"))
			return errors.Is(err, os.ErrNotExist)
		})

		// Simulate the queued Tick winning passSem ahead of cancelDeleted:
		// refreshDefinitions finds delete-queued-ref in neither jobs nor removed, so
		// deleted-job cleanup invokes cancelLockedPass with nil fallback.
		jobs, removed := loop.refreshDefinitions()
		if _, inJobs := jobs["delete-queued-ref"]; inJobs {
			t.Fatal("delete-queued-ref still in jobs after Delete")
		}
		if _, inRemoved := removed["delete-queued-ref"]; inRemoved {
			t.Fatal("delete-queued-ref unexpectedly in removed after beginDelete evicted l.jobs")
		}
		if err := loop.cancelLockedPass(context.Background(), "delete-queued-ref", nil); err != nil {
			loop.releasePass()
			t.Fatalf("queued tick cancelLockedPass(nil fallback): %v", err)
		}
		loop.releasePass()
		if err := <-delDone; err != nil {
			t.Fatalf("Delete: %v", err)
		}

		if len(fake.interruptCalls) != 1 || fake.interruptCalls[0].ref != ref {
			t.Fatalf("interruptCalls = %+v, want 1 interrupt on %q (queued tick must not drop landed turn as plain cancelled)", fake.interruptCalls, ref)
		}
		js := loadJobState(t, store, "delete-queued-ref")
		if js.ActiveRun != nil || len(js.Runs) != 1 || js.Runs[0].TurnID != "turn-del-queued-landed" || js.Runs[0].Ref != ref {
			t.Fatalf("state after queued-tick delete race = %+v, want cleared ActiveRun + run with TurnID=turn-del-queued-landed Ref=%q", js, ref)
		}
	})
}

func TestServiceListWithWarnings_SurfacesOrphanedActiveRunAfterFailedDelete(t *testing.T) {
	t.Parallel()

	const jobID = "orphan-active-del"
	const ref = "peer:sess-orphan-del"
	slot := time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)
	dir, store, fake, _, svc := newTestService(t, slot.Add(time.Minute))
	writeJobFile(t, dir, jobID, `
cron = "0 9 * * *"
timezone = "UTC"
session = "`+ref+`"
prompt = "ping"
created_at = "2026-12-08T08:00:00Z"
`, slot.Add(-time.Hour))
	run := Run{
		RunID: "run_orphan_del", Slot: slot, StartedAt: slot,
		Status: StatusRunning, Ref: ref, SessionID: "sess-orphan-del", InstanceID: "inst-od", TurnID: "turn-od",
	}
	if err := store.Save(State{
		Version: StateVersion,
		Jobs:    map[string]*JobState{jobID: {LastSlot: slot, ActiveRun: &run}},
	}); err != nil {
		t.Fatal(err)
	}

	fake.addTarget(ref, "inst-od", true)
	fake.setActiveTurn(ref, "turn-od")
	transientErr := errors.New("peer unreachable")
	fake.onRead = func(string) (Target, error, bool) {
		return Target{}, transientErr, true
	}

	if err := svc.Delete(context.Background(), jobID); !errors.Is(err, transientErr) {
		t.Fatalf("Delete = %v, want transientErr", err)
	}

	_, warnings, err := svc.ListWithWarnings(context.Background())
	if err != nil {
		t.Fatalf("ListWithWarnings: %v", err)
	}
	if !slices.ContainsFunc(warnings, func(w string) bool { return strings.Contains(w, jobID) }) {
		t.Fatalf("warnings = %v, want warning naming %q for uncancelled active run", warnings, jobID)
	}

	// After Delete retry succeeds and clears ActiveRun, the warning clears.
	fake.onRead = nil
	if err := svc.Delete(context.Background(), jobID); err != nil {
		t.Fatalf("retry Delete: %v", err)
	}
	_, warnings, err = svc.ListWithWarnings(context.Background())
	if err != nil || len(warnings) != 0 {
		t.Fatalf("ListWithWarnings after retry Delete = (warnings=%v, err=%v), want empty", warnings, err)
	}
}

func TestService_BrokenTOMLDeclarationKeyEnabledRebaseAndMetadataPreservation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("Create_and_Update_refuse_declaration_key_held_by_uncached_broken_TOML", func(t *testing.T) {
		t.Parallel()
		now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
		dir, _, _, _, svc := newTestService(t, now)

		// Uncached broken file on disk (bad cron, never parsed in loop.jobs) claiming declaration_key.
		brokenTOML := `id = "alpha"
name = "Broken Alpha"
cron = "not a cron"
timezone = "UTC"
session = "sticky"
model = "anthropic/claude-sonnet-4-5"
cwd = "/srv/repo"
prompt = "broken"
declaration_key = "daily-pr"
`
		if err := os.WriteFile(filepath.Join(dir, "alpha.toml"), []byte(brokenTOML), 0o600); err != nil {
			t.Fatal(err)
		}

		_, err := svc.Create(ctx, JobInput{
			Name:           "Manager Duplicate",
			Cron:           "0 8 * * *",
			Timezone:       "UTC",
			Session:        SessionSticky,
			Model:          "anthropic/claude-sonnet-4-5",
			CWD:            "/srv/repo",
			Prompt:         "dup",
			DeclarationKey: "daily-pr",
		})
		if !errors.Is(err, ErrDuplicateDeclarationKey) {
			t.Fatalf("Create(dup key on broken TOML) = %v, want ErrDuplicateDeclarationKey", err)
		}
	})

	t.Run("Update_on_broken_disabled_TOML_rebases_last_slot_and_preserves_created_metadata", func(t *testing.T) {
		t.Parallel()
		origCreated := time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)
		lastSlot := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
		now := time.Date(2026, 12, 10, 10, 30, 0, 0, time.UTC)
		dir, store, _, _, svc := newTestService(t, now)

		// Seed state with LastSlot at 08:00 and empty PausedBy, and a broken TOML with enabled = false.
		if err := store.Save(State{
			Version: StateVersion,
			Jobs:    map[string]*JobState{"morning": {LastSlot: lastSlot}},
		}); err != nil {
			t.Fatal(err)
		}
		brokenTOML := `id = "morning"
name = "Morning"
enabled = false
cron = "bad cron"
timezone = "UTC"
session = "sticky"
model = "anthropic/claude-sonnet-4-5"
cwd = "/srv/repo"
prompt = "broken"
created_by = "file"
created_at = "2026-12-01T07:00:00Z"
`
		if err := os.WriteFile(filepath.Join(dir, "morning.toml"), []byte(brokenTOML), 0o600); err != nil {
			t.Fatal(err)
		}

		enabled := true
		if err := svc.Update(ctx, "morning", JobInput{
			Name:      "Morning Fixed",
			Enabled:   &enabled,
			Cron:      "0 * * * *",
			Timezone:  "UTC",
			Session:   SessionSticky,
			Model:     "anthropic/claude-sonnet-4-5",
			CWD:       "/srv/repo",
			Prompt:    "fixed",
			CreatedBy: "model:local:mgr-editor",
		}); err != nil {
			t.Fatalf("Update: %v", err)
		}

		def, err := LoadDefinition(filepath.Join(dir, "morning.toml"))
		if err != nil {
			t.Fatalf("LoadDefinition after Update: %v", err)
		}
		if def.CreatedBy != "file" {
			t.Fatalf("CreatedBy = %q, want %q (must preserve original created_by)", def.CreatedBy, "file")
		}
		if !def.CreatedAt.Equal(origCreated) {
			t.Fatalf("CreatedAt = %v, want %v (must preserve original created_at)", def.CreatedAt, origCreated)
		}
		st, err := store.Load()
		if err != nil {
			t.Fatal(err)
		}
		if !st.Jobs["morning"].LastSlot.Equal(now) {
			t.Fatalf("LastSlot = %v, want rebased %v (must rebase on enabled=false -> true)", st.Jobs["morning"].LastSlot, now)
		}
	})
}
