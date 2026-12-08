package schedule

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/execsupport/fsatomic"
)

func TestLoadState_MissingFileReturnsFreshState(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state.json")
	state, readOnlyReason := LoadState(path)
	if readOnlyReason != nil {
		t.Fatalf("LoadState(missing) readOnlyReason = %v, want nil", readOnlyReason)
	}
	if state.Version != StateVersion {
		t.Errorf("Version = %d, want %d", state.Version, StateVersion)
	}
	if state.Jobs == nil {
		t.Fatal("Jobs = nil, want initialized empty map")
	}
	if len(state.Jobs) != 0 {
		t.Errorf("len(Jobs) = %d, want 0", len(state.Jobs))
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("LoadState(missing) created file, stat err = %v", err)
	}
}

func TestLoadState_UnknownVersionReadOnly(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		payload     string
		wantVersion int
	}{
		{
			name:        "version_2_compatible_jobs",
			payload:     `{"version":2,"jobs":{"morning":{"last_slot":"2026-12-07T16:30:00Z","fail_streak":1,"paused_by":"","paused_file_hash":"","repair_sent_at":"","repairs_total":0,"repair_error":"","target_session":"local:01J8Z4K7Q2","active_run":null,"runs":[]}}}`,
			wantVersion: 2,
		},
		{
			name:        "version_2_future_schema",
			payload:     `{"version":2,"jobs":"future-incompatible-shape"}`,
			wantVersion: 2,
		},
		{
			name:        "version_0",
			payload:     `{"version":0,"jobs":{}}`,
			wantVersion: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "state.json")
			if err := os.WriteFile(path, []byte(tc.payload), 0o600); err != nil {
				t.Fatalf("write fixture: %v", err)
			}

			state, readOnlyReason := LoadState(path)
			if readOnlyReason == nil {
				t.Fatal("LoadState readOnlyReason = nil, want non-nil")
			}
			if !errors.Is(readOnlyReason, ErrReadOnly) {
				t.Errorf("readOnlyReason = %v, want ErrReadOnly", readOnlyReason)
			}
			if !errors.Is(readOnlyReason, ErrUnsupportedVersion) {
				t.Errorf("readOnlyReason = %v, want ErrUnsupportedVersion", readOnlyReason)
			}
			if state.Version != tc.wantVersion {
				t.Errorf("state.Version = %d, want %d", state.Version, tc.wantVersion)
			}
			if state.Jobs == nil {
				t.Fatal("state.Jobs = nil, want usable non-nil map")
			}

			// Store loaded from unknown version must refuse Save (both loaded and fresh v1 states).
			store := NewStore(path)
			if _, loadErr := store.Load(); !errors.Is(loadErr, ErrUnsupportedVersion) {
				t.Fatalf("store.Load err = %v, want ErrUnsupportedVersion", loadErr)
			}
			if !errors.Is(store.ReadOnlyReason(), ErrUnsupportedVersion) {
				t.Errorf("store.ReadOnlyReason() = %v, want ErrUnsupportedVersion", store.ReadOnlyReason())
			}
			if err := store.Save(state); !errors.Is(err, ErrReadOnly) {
				t.Errorf("store.Save(loaded v%d) = %v, want ErrReadOnly", tc.wantVersion, err)
			}
			v1State := State{Version: StateVersion, Jobs: map[string]*JobState{}}
			if err := store.Save(v1State); !errors.Is(err, ErrReadOnly) {
				t.Errorf("store.Save(v1) = %v, want ErrReadOnly", err)
			}

			// A fresh Store that never called Load must also refuse to overwrite an unknown version.
			freshStore := NewStore(path)
			if err := freshStore.Save(v1State); !errors.Is(err, ErrReadOnly) {
				t.Errorf("freshStore.Save(v1) = %v, want ErrReadOnly", err)
			}

			gotBytes, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read file after refused saves: %v", err)
			}
			if string(gotBytes) != tc.payload {
				t.Fatalf("file was modified on refused save:\ngot:  %s\nwant: %s", gotBytes, tc.payload)
			}
		})
	}
}

func TestLoadState_CorruptJSONReadOnly(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		payload string
	}{
		{name: "truncated_json", payload: `{"version":1,"jobs":`},
		{name: "garbage", payload: `not valid json`},
		{name: "empty_file", payload: ``},
		{name: "json_null", payload: `null`},
		{name: "json_array", payload: `[]`},
		{name: "missing_version", payload: `{"jobs":{}}`},
		{name: "trailing_tokens", payload: `{"version":1,"jobs":{}} {"extra":true}`},
		{name: "null_job_entry", payload: `{"version":1,"jobs":{"morning":null}}`},
		{name: "invalid_last_slot", payload: `{"version":1,"jobs":{"morning":{"last_slot":"not-rfc3339"}}}`},
		{name: "invalid_run_slot", payload: `{"version":1,"jobs":{"morning":{"runs":[{"run_id":"run_a","slot":"yesterday"}]}}}`},
		{name: "null_run_entry", payload: `{"version":1,"jobs":{"morning":{"runs":[null]}}}`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "state.json")
			if err := os.WriteFile(path, []byte(tc.payload), 0o600); err != nil {
				t.Fatalf("write fixture: %v", err)
			}

			state, readOnlyReason := LoadState(path)
			if readOnlyReason == nil {
				t.Fatal("LoadState readOnlyReason = nil, want non-nil")
			}
			if !errors.Is(readOnlyReason, ErrReadOnly) {
				t.Errorf("readOnlyReason = %v, want ErrReadOnly", readOnlyReason)
			}
			if !errors.Is(readOnlyReason, ErrCorruptState) {
				t.Errorf("readOnlyReason = %v, want ErrCorruptState", readOnlyReason)
			}
			if state.Jobs == nil {
				t.Fatal("state.Jobs = nil, want usable non-nil map")
			}

			store := NewStore(path)
			if err := store.Save(State{Version: StateVersion, Jobs: map[string]*JobState{}}); !errors.Is(err, ErrReadOnly) {
				t.Errorf("store.Save on corrupt file = %v, want ErrReadOnly", err)
			}

			gotBytes, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read file after refused save: %v", err)
			}
			if string(gotBytes) != tc.payload {
				t.Fatalf("corrupt file was modified on refused save:\ngot:  %s\nwant: %s", gotBytes, tc.payload)
			}
		})
	}
}

func TestSave_RoundTripAndJSONShape(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "nested", "state.json")
	store := NewStore(path)

	la, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Fatalf("LoadLocation: %v", err)
	}
	slot := time.Date(2026, 12, 7, 8, 30, 0, 0, la) // 16:30:00Z
	started := time.Date(2026, 12, 7, 16, 30, 1, 0, time.UTC)
	ended := time.Date(2026, 12, 7, 16, 31, 12, 0, time.UTC)

	in := State{
		Version: StateVersion,
		Jobs: map[string]*JobState{
			"morning": {
				LastSlot:       slot,
				FailStreak:     0,
				PausedBy:       "",
				PausedFileHash: "",
				RepairSentAt:   time.Time{},
				RepairsTotal:   0,
				RepairError:    "",
				TargetSession:  "local:01J8Z4K7Q2",
				ActiveRun:      nil,
				Runs: []Run{
					{
						RunID:           "run_5q2n7c",
						Slot:            slot,
						Manual:          false,
						CollapsedCount:  0,
						Status:          "succeeded",
						Reason:          "",
						SessionID:       "01J8Z4K7Q2",
						InstanceID:      "01J8Z4K7Q2-i3",
						TurnID:          "01J8Z4K7Q2-t9",
						Attempt:         1,
						TargetRecreated: false,
						StartedAt:       started,
						EndedAt:         ended,
						Error:           "",
					},
				},
			},
		},
	}

	if err := store.Save(in); err != nil {
		t.Fatalf("Save: %v", err)
	}

	rawBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}

	// Verify exact JSON keys and RFC3339 UTC formatting.
	var doc map[string]any
	if err := json.Unmarshal(rawBytes, &doc); err != nil {
		t.Fatalf("Unmarshal raw JSON: %v", err)
	}
	if len(doc) != 2 {
		t.Fatalf("top-level keys = %v, want only version and jobs", doc)
	}
	if doc["version"] != float64(1) {
		t.Errorf("json version = %v, want 1", doc["version"])
	}

	jobsObj, ok := doc["jobs"].(map[string]any)
	if !ok {
		t.Fatalf("json jobs = %T, want object", doc["jobs"])
	}
	jobObj, ok := jobsObj["morning"].(map[string]any)
	if !ok {
		t.Fatalf("json jobs.morning = %T, want object", jobsObj["morning"])
	}
	wantJobKeys := []string{
		"last_slot", "fail_streak", "paused_by", "paused_file_hash",
		"repair_sent_at", "repairs_total", "repair_error", "target_session",
		"active_run", "runs",
	}
	if len(jobObj) != len(wantJobKeys) {
		t.Errorf("job key count = %d (%v), want %d", len(jobObj), jobObj, len(wantJobKeys))
	}
	for _, k := range wantJobKeys {
		if _, exists := jobObj[k]; !exists {
			t.Errorf("job missing JSON key %q", k)
		}
	}
	if jobObj["last_slot"] != "2026-12-07T16:30:00Z" {
		t.Errorf("json last_slot = %v, want 2026-12-07T16:30:00Z", jobObj["last_slot"])
	}
	if jobObj["repair_sent_at"] != "" {
		t.Errorf("json repair_sent_at = %v, want empty string", jobObj["repair_sent_at"])
	}
	if jobObj["active_run"] != nil {
		t.Errorf("json active_run = %v, want null", jobObj["active_run"])
	}

	runsArr, ok := jobObj["runs"].([]any)
	if !ok || len(runsArr) != 1 {
		t.Fatalf("json runs = %v, want 1-element array", jobObj["runs"])
	}
	runObj, ok := runsArr[0].(map[string]any)
	if !ok {
		t.Fatalf("json runs[0] = %T, want object", runsArr[0])
	}
	wantRunKeys := []string{
		"run_id", "slot", "manual", "collapsed_count", "status", "reason",
		"session_id", "instance_id", "turn_id", "attempt", "target_recreated",
		"started_at", "ended_at", "error",
	}
	if len(runObj) != len(wantRunKeys) {
		t.Errorf("run key count = %d (%v), want %d", len(runObj), runObj, len(wantRunKeys))
	}
	for _, k := range wantRunKeys {
		if _, exists := runObj[k]; !exists {
			t.Errorf("run missing JSON key %q", k)
		}
	}
	if runObj["slot"] != "2026-12-07T16:30:00Z" {
		t.Errorf("json run.slot = %v, want 2026-12-07T16:30:00Z", runObj["slot"])
	}
	if runObj["started_at"] != "2026-12-07T16:30:01Z" {
		t.Errorf("json run.started_at = %v, want 2026-12-07T16:30:01Z", runObj["started_at"])
	}
	if runObj["ended_at"] != "2026-12-07T16:31:12Z" {
		t.Errorf("json run.ended_at = %v, want 2026-12-07T16:31:12Z", runObj["ended_at"])
	}

	// Reload and assert values round-trip cleanly in UTC.
	got, reason := LoadState(path)
	if reason != nil {
		t.Fatalf("LoadState: %v", reason)
	}
	gotJob := got.Jobs["morning"]
	if gotJob == nil {
		t.Fatal("reloaded job morning is nil")
	}
	if !gotJob.LastSlot.Equal(slot.UTC()) || gotJob.LastSlot.Location() != time.UTC {
		t.Errorf("reloaded LastSlot = %v, want %v UTC", gotJob.LastSlot, slot.UTC())
	}
	if !gotJob.RepairSentAt.IsZero() {
		t.Errorf("reloaded RepairSentAt = %v, want zero", gotJob.RepairSentAt)
	}
	if gotJob.ActiveRun != nil {
		t.Errorf("reloaded ActiveRun = %+v, want nil", gotJob.ActiveRun)
	}
	if len(gotJob.Runs) != 1 {
		t.Fatalf("reloaded len(Runs) = %d, want 1", len(gotJob.Runs))
	}
	r := gotJob.Runs[0]
	if r.RunID != "run_5q2n7c" || !r.Slot.Equal(slot.UTC()) || r.Status != "succeeded" ||
		r.SessionID != "01J8Z4K7Q2" || r.InstanceID != "01J8Z4K7Q2-i3" || r.TurnID != "01J8Z4K7Q2-t9" ||
		r.Attempt != 1 || !r.StartedAt.Equal(started) || !r.EndedAt.Equal(ended) {
		t.Errorf("reloaded run = %+v, unexpected field value", r)
	}
}

func TestSave_TrimKeepsActiveRun(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state.json")
	store := NewStore(path)

	base := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	// Build 25 terminal records newest-first: run-25 (newest) down to run-01 (oldest).
	runs := make([]Run, 25)
	for i := range 25 {
		num := 25 - i
		slot := base.Add(time.Duration(num) * time.Hour)
		runs[i] = Run{
			RunID:     fmt.Sprintf("run_%02d", num),
			Slot:      slot,
			Status:    "succeeded",
			StartedAt: slot.Add(time.Second),
			EndedAt:   slot.Add(time.Minute),
		}
	}
	active := &Run{
		RunID:     "run_active",
		Slot:      base.Add(26 * time.Hour),
		Status:    "running",
		SessionID: "01J8Z4K7Q2",
		TurnID:    "01J8Z4K7Q2-t99",
		Attempt:   1,
		StartedAt: base.Add(26*time.Hour + time.Second),
	}

	st := State{
		Version: StateVersion,
		Jobs: map[string]*JobState{
			"morning": {
				LastSlot:  active.Slot,
				ActiveRun: active,
				Runs:      runs,
			},
		},
	}

	// Default keep_runs = 20 keeps the 20 newest terminal runs (run_25..run_06) and preserves active_run.
	store.SetKeepRuns("morning", DefaultKeepRuns)
	if err := store.Save(st); err != nil {
		t.Fatalf("Save default keep_runs: %v", err)
	}

	got, reason := LoadState(path)
	if reason != nil {
		t.Fatalf("LoadState: %v", reason)
	}
	gotJob := got.Jobs["morning"]
	if gotJob == nil {
		t.Fatal("reloaded job morning is nil")
	}
	if len(gotJob.Runs) != 20 {
		t.Fatalf("len(Runs) = %d, want 20", len(gotJob.Runs))
	}
	for i := range 20 {
		wantID := fmt.Sprintf("run_%02d", 25-i)
		if gotJob.Runs[i].RunID != wantID {
			t.Errorf("Runs[%d].RunID = %q, want %q", i, gotJob.Runs[i].RunID, wantID)
		}
	}
	if gotJob.ActiveRun == nil {
		t.Fatal("ActiveRun = nil after trim, want preserved")
	}
	if gotJob.ActiveRun.RunID != active.RunID || gotJob.ActiveRun.Status != "running" ||
		!gotJob.ActiveRun.Slot.Equal(active.Slot) || !gotJob.ActiveRun.EndedAt.IsZero() {
		t.Errorf("ActiveRun = %+v, want %+v", gotJob.ActiveRun, active)
	}

	// Per-job keep_runs = 1 trims terminal history to 1 and still preserves active_run.
	store.SetKeepRuns("morning", 1)
	if err := store.Save(got); err != nil {
		t.Fatalf("Save keep_runs=1: %v", err)
	}
	got2, reason := LoadState(path)
	if reason != nil {
		t.Fatalf("LoadState after keep_runs=1: %v", reason)
	}
	if len(got2.Jobs["morning"].Runs) != 1 || got2.Jobs["morning"].Runs[0].RunID != "run_25" {
		t.Fatalf("Runs after keep_runs=1 = %+v, want only run_25", got2.Jobs["morning"].Runs)
	}
	if got2.Jobs["morning"].ActiveRun == nil || got2.Jobs["morning"].ActiveRun.RunID != active.RunID {
		t.Fatalf("ActiveRun after keep_runs=1 = %+v, want %q", got2.Jobs["morning"].ActiveRun, active.RunID)
	}
}

func TestSave_ErrPublishedIsSuccess(t *testing.T) {
	t.Parallel()

	sub := filepath.Join(t.TempDir(), "sched")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	if err := os.Chmod(sub, 0o300); err != nil {
		t.Fatalf("Chmod 0300: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(sub, 0o700) })

	// Probe whether this host's filesystem enforces mode 0300 so fsatomic.Write
	// actually returns ErrPublished (write+rename succeed, dir open for fsync fails).
	probeErr := fsatomic.Write(filepath.Join(sub, "probe.json"), []byte("x"), 0o600)
	if !errors.Is(probeErr, fsatomic.ErrPublished) {
		t.Skipf("host did not trigger fsatomic.ErrPublished on 0300 directory (euid=%d, err=%v)", os.Geteuid(), probeErr)
	}

	path := filepath.Join(sub, "state.json")
	store := NewStore(path)
	slot := time.Date(2026, 12, 7, 16, 30, 0, 0, time.UTC)
	st := State{
		Version: StateVersion,
		Jobs: map[string]*JobState{
			"morning": {
				LastSlot:      slot,
				TargetSession: "local:01J8Z4K7Q2",
			},
		},
	}

	if err := store.Save(st); err != nil {
		t.Fatalf("Save returned error on ErrPublished path: %v, want nil", err)
	}

	if err := os.Chmod(sub, 0o700); err != nil {
		t.Fatalf("restore dir mode: %v", err)
	}
	got, reason := LoadState(path)
	if reason != nil {
		t.Fatalf("LoadState after ErrPublished save: %v", reason)
	}
	if got.Jobs["morning"] == nil || !got.Jobs["morning"].LastSlot.Equal(slot) {
		t.Fatalf("reloaded state = %+v, want morning LastSlot=%v", got.Jobs["morning"], slot)
	}
}

func TestSave_AtomicOwnerOnly(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	store := NewStore(path)

	firstSlot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	if err := store.Save(State{
		Version: StateVersion,
		Jobs: map[string]*JobState{
			"morning": {LastSlot: firstSlot},
		},
	}); err != nil {
		t.Fatalf("first Save: %v", err)
	}

	assertOwnerOnlyAndClean := func(label string) {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("%s: Stat: %v", label, err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("%s: mode = %04o, want 0600", label, perm)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("%s: ReadDir: %v", label, err)
		}
		if len(entries) != 1 || entries[0].Name() != "state.json" {
			names := make([]string, len(entries))
			for i, e := range entries {
				names[i] = e.Name()
			}
			t.Errorf("%s: directory entries = %v, want only [state.json]", label, names)
		}
	}

	assertOwnerOnlyAndClean("first save")

	secondSlot := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	if err := store.Save(State{
		Version: StateVersion,
		Jobs: map[string]*JobState{
			"morning": {LastSlot: secondSlot, FailStreak: 2},
		},
	}); err != nil {
		t.Fatalf("second Save: %v", err)
	}

	assertOwnerOnlyAndClean("second save")

	got, reason := LoadState(path)
	if reason != nil {
		t.Fatalf("LoadState: %v", reason)
	}
	if got.Jobs["morning"] == nil || !got.Jobs["morning"].LastSlot.Equal(secondSlot) || got.Jobs["morning"].FailStreak != 2 {
		t.Fatalf("reloaded state = %+v, want LastSlot=%v FailStreak=2", got.Jobs["morning"], secondSlot)
	}

	// Ensure written file is valid JSON with no trailing partial bytes.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !json.Valid(bytes.TrimSpace(raw)) {
		t.Fatalf("state.json is not valid JSON: %s", raw)
	}
}

func TestIDs(t *testing.T) {
	t.Parallel()

	// Lowercase Crockford base32: unambiguous (excludes i, l, o, u), 5 bits per char.
	const unambiguousBase32 = "0123456789abcdefghjkmnpqrstvwxyz"
	validJobID := regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

	checkBatch := func(t *testing.T, prefix string, gen func() string, checkJobID bool) {
		t.Helper()
		seen := make(map[string]struct{}, 64)
		for range 64 {
			id := gen()
			if !strings.HasPrefix(id, prefix) {
				t.Fatalf("id %q missing prefix %q", id, prefix)
			}
			suffix := strings.TrimPrefix(id, prefix)
			if len(suffix)*5 < 100 {
				t.Fatalf("id %q suffix len %d encodes %d bits, want at least 100 bits", id, len(suffix), len(suffix)*5)
			}
			for i := range len(suffix) {
				if !strings.ContainsRune(unambiguousBase32, rune(suffix[i])) {
					t.Fatalf("id %q contains char %q outside lowercase unambiguous base32 charset", id, suffix[i])
				}
			}
			if checkJobID {
				if !validJobID.MatchString(id) || strings.Contains(id, "..") {
					t.Fatalf("job id %q does not satisfy spec job-id grammar", id)
				}
			}
			if _, dup := seen[id]; dup {
				t.Fatalf("duplicate id generated: %q", id)
			}
			seen[id] = struct{}{}
		}
	}

	t.Run("run_ids", func(t *testing.T) {
		t.Parallel()
		checkBatch(t, "run_", NewRunID, false)
	})
	t.Run("job_ids", func(t *testing.T) {
		t.Parallel()
		checkBatch(t, "sch_", NewJobID, true)
	})
}

func TestSave_RunRefAdditiveJSON(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state.json")
	store := NewStore(path)
	slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)

	st := State{
		Version: StateVersion,
		Jobs: map[string]*JobState{
			"remote": {
				LastSlot: slot,
				ActiveRun: &Run{
					RunID:     "run_claimed",
					Slot:      slot,
					Status:    "claimed",
					Attempt:   1,
					SessionID: "",
					Ref:       "",
				},
				Runs: []Run{
					{
						RunID:     "run_dispatched",
						Slot:      slot.Add(-time.Hour),
						Status:    "succeeded",
						Ref:       "mac-studio:01J8Z4K7Q2",
						SessionID: "01J8Z4K7Q2",
						TurnID:    "turn-1",
						StartedAt: slot.Add(-time.Hour),
						EndedAt:   slot.Add(-59 * time.Minute),
					},
				},
			},
		},
	}

	if err := store.Save(st); err != nil {
		t.Fatalf("Save: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	jobObj := doc["jobs"].(map[string]any)["remote"].(map[string]any)
	activeObj := jobObj["active_run"].(map[string]any)
	if _, exists := activeObj["ref"]; exists {
		t.Errorf("claimed run with empty Ref emitted json ref key: %v", activeObj)
	}
	runObj := jobObj["runs"].([]any)[0].(map[string]any)
	if runObj["ref"] != "mac-studio:01J8Z4K7Q2" {
		t.Errorf("dispatched run json ref = %v, want mac-studio:01J8Z4K7Q2", runObj["ref"])
	}

	got, reason := LoadState(path)
	if reason != nil {
		t.Fatalf("LoadState: %v", reason)
	}
	if got.Jobs["remote"].Runs[0].Ref != "mac-studio:01J8Z4K7Q2" {
		t.Errorf("reloaded Ref = %q, want mac-studio:01J8Z4K7Q2", got.Jobs["remote"].Runs[0].Ref)
	}
	if got.Jobs["remote"].ActiveRun.Ref != "" {
		t.Errorf("reloaded claimed ActiveRun.Ref = %q, want empty", got.Jobs["remote"].ActiveRun.Ref)
	}
}

func TestState_RunStartUncertainOmitEmptyAndRoundTrip(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state.json")
	store := NewStore(path)
	slot := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	if err := store.Save(State{
		Version: StateVersion,
		Jobs: map[string]*JobState{
			"uncertain": {
				LastSlot:  slot,
				ActiveRun: &Run{RunID: "run_u", Slot: slot, Status: StatusClaimed, Attempt: 1, StartUncertain: true},
				Runs:      []Run{{RunID: "run_done", Slot: slot.Add(-time.Hour), Status: StatusSucceeded, EndedAt: slot}},
			},
		},
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	jobObj := doc["jobs"].(map[string]any)["uncertain"].(map[string]any)
	if jobObj["active_run"].(map[string]any)["start_uncertain"] != true {
		t.Fatalf("active_run json start_uncertain = %v, want true", jobObj["active_run"])
	}
	if _, exists := jobObj["runs"].([]any)[0].(map[string]any)["start_uncertain"]; exists {
		t.Fatalf("terminal run with false StartUncertain emitted start_uncertain key")
	}

	got, reason := LoadState(path)
	if reason != nil {
		t.Fatalf("LoadState: %v", reason)
	}
	if !got.Jobs["uncertain"].ActiveRun.StartUncertain {
		t.Fatalf("reloaded ActiveRun.StartUncertain = false, want true")
	}
	if got.Jobs["uncertain"].Runs[0].StartUncertain {
		t.Fatalf("reloaded terminal Run.StartUncertain = true, want false")
	}
}

func TestState_SaveDoesNotTrimUnregisteredJobs(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "state.json")
	store := NewStore(path)
	base := time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC)

	makeRuns := func(n int) []Run {
		out := make([]Run, n)
		for i := range n {
			out[i] = Run{
				RunID:   fmt.Sprintf("run_%02d", n-i),
				Slot:    base.Add(time.Duration(n-i) * time.Minute),
				Status:  StatusSucceeded,
				EndedAt: base.Add(time.Duration(n-i) * time.Minute),
			}
		}
		return out
	}

	store.SetKeepRuns("registered", 5)
	st := State{
		Version: StateVersion,
		Jobs: map[string]*JobState{
			"unregistered": {LastSlot: base, Runs: makeRuns(35)},
			"registered":   {LastSlot: base, Runs: makeRuns(12)},
		},
	}
	if err := store.Save(st); err != nil {
		t.Fatalf("Save: %v", err)
	}

	got, reason := LoadState(path)
	if reason != nil {
		t.Fatalf("LoadState: %v", reason)
	}
	if len(got.Jobs["unregistered"].Runs) != 35 {
		t.Fatalf("unregistered Runs len = %d, want 35 (must not truncate unregistered jobs to DefaultKeepRuns)", len(got.Jobs["unregistered"].Runs))
	}
	if len(got.Jobs["registered"].Runs) != 5 {
		t.Fatalf("registered Runs len = %d, want 5", len(got.Jobs["registered"].Runs))
	}
}
