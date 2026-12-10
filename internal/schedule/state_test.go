package schedule

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadStateMissingFile(t *testing.T) {
	st, err := LoadState(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if st.Version != StateVersion || st.Jobs == nil || len(st.Jobs) != 0 {
		t.Fatalf("state = %+v", st)
	}
}

func TestLoadStateCorrupt(t *testing.T) {
	cases := map[string]string{
		"not object":    `[]`,
		"bad json":      `{`,
		"no version":    `{"jobs":{}}`,
		"bad job value": `{"version":1,"jobs":{"job":42}}`,
	}
	dir := t.TempDir()
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(dir, "state.json")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := LoadState(path)
			if !errors.Is(err, ErrReadOnly) || !errors.Is(err, ErrCorruptState) {
				t.Fatalf("err = %v", err)
			}
			if errors.Is(err, ErrUnsupportedVersion) {
				t.Fatalf("err = %v, want corrupt only", err)
			}
		})
	}
}

func TestLoadStateUnsupportedVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	body := `{"version":99,"jobs":{"job":{"last_slot":"2026-01-01T00:00:00Z"}}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := LoadState(path)
	if !errors.Is(err, ErrReadOnly) || !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("err = %v", err)
	}
	if st.Version != 99 || st.Jobs["job"] == nil {
		t.Fatalf("best effort state = %+v", st)
	}
}

func TestLoadStateDropsNullJobs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte(`{"version":1,"jobs":{"job":null}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := LoadState(path)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if _, ok := st.Jobs["job"]; ok {
		t.Fatalf("null job retained: %+v", st.Jobs)
	}
}

func TestStoreRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	store := NewStore(path)
	started := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	active := &Run{
		RunID: "run_active", Slot: started, Status: StatusRunning, Attempt: 2,
		Ref: "local:s1", TurnID: "t1", MaxRun: 45 * time.Minute, Grace: time.Hour,
		StartedAt: started,
	}
	state := emptyState()
	state.Jobs["job"] = &JobState{
		LastSlot: started, FailStreak: 2, PausedBy: PausedByUser, TargetSession: "local:s1",
		ActiveRun: active,
		Runs:      []Run{{RunID: "run_done", Slot: started, Status: StatusSucceeded, EndedAt: started}},
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store.Save(state); err != nil {
		t.Fatalf("save: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != stateFileMode {
		t.Fatalf("mode = %v", info.Mode().Perm())
	}
	got, err := LoadState(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	js := got.Jobs["job"]
	if js == nil || !js.LastSlot.Equal(started) || js.FailStreak != 2 || js.PausedBy != PausedByUser {
		t.Fatalf("job state = %+v", js)
	}
	if js.ActiveRun == nil || js.ActiveRun.RunID != active.RunID || js.ActiveRun.MaxRun != 45*time.Minute {
		t.Fatalf("active run = %+v", js.ActiveRun)
	}
	if len(js.Runs) != 1 || js.Runs[0].Status != StatusSucceeded {
		t.Fatalf("runs = %+v", js.Runs)
	}
}

func TestJobStateMarshalEmitsRunsArray(t *testing.T) {
	data, err := json.Marshal(JobState{})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(data), `"runs":[]`) {
		t.Fatalf("json = %s", data)
	}
}

func TestRunUnmarshalRejectsBadFields(t *testing.T) {
	cases := []string{
		`{"slot":"nope"}`,
		`{"started_at":"nope"}`,
		`{"ended_at":"nope"}`,
		`{"max_run":"soon"}`,
		`{"grace":"soon"}`,
		`[]`,
	}
	for _, body := range cases {
		var run Run
		if err := json.Unmarshal([]byte(body), &run); err == nil {
			t.Fatalf("body %s decoded without error", body)
		}
	}
}

func TestStoreSaveTrimsRunsButNotActiveRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	store := NewStore(path)
	store.SetKeepRuns("job", 2)
	state := emptyState()
	state.Jobs["job"] = &JobState{
		ActiveRun: &Run{RunID: "run_active", Status: StatusPending},
		Runs: []Run{
			{RunID: "r1"}, {RunID: "r2"}, {RunID: "r3"},
		},
	}
	if err := store.Save(state); err != nil {
		t.Fatalf("save: %v", err)
	}
	got, err := LoadState(path)
	if err != nil {
		t.Fatal(err)
	}
	js := got.Jobs["job"]
	if len(js.Runs) != 2 || js.Runs[0].RunID != "r1" || js.Runs[1].RunID != "r2" {
		t.Fatalf("runs = %+v", js.Runs)
	}
	if js.ActiveRun == nil || js.ActiveRun.RunID != "run_active" {
		t.Fatalf("active run = %+v", js.ActiveRun)
	}
	if len(state.Jobs["job"].Runs) != 2 {
		t.Fatalf("caller runs not trimmed: %d", len(state.Jobs["job"].Runs))
	}
}

func TestStoreRefusesToOverwriteCorruptState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(path, []byte(`{`), 0o600); err != nil {
		t.Fatal(err)
	}
	store := NewStore(path)
	err := store.Save(emptyState())
	if !errors.Is(err, ErrReadOnly) || !errors.Is(err, ErrCorruptState) {
		t.Fatalf("err = %v", err)
	}
	if data, _ := os.ReadFile(path); string(data) != `{` {
		t.Fatalf("corrupt file overwritten: %q", data)
	}
}

func TestStoreRejectsUnsupportedVersion(t *testing.T) {
	store := NewStore(filepath.Join(t.TempDir(), "state.json"))
	state := emptyState()
	state.Version = 3
	if err := store.Save(state); !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("err = %v", err)
	}
}

func TestIDsAreDistinctAndPrefixed(t *testing.T) {
	jobID, runID := NewJobID(), NewRunID()
	if !strings.HasPrefix(jobID, "sch_") || !strings.HasPrefix(runID, "run_") {
		t.Fatalf("ids = %q %q", jobID, runID)
	}
	if NewJobID() == jobID {
		t.Fatal("ids collide")
	}
	if !jobIDPattern.MatchString(jobID) {
		t.Fatalf("job id %q does not match pattern", jobID)
	}
}

func TestFormatUTCTime(t *testing.T) {
	if got := FormatUTCTime(time.Time{}); got != "" {
		t.Fatalf("zero = %q", got)
	}
	ts := time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("x", 3600))
	if got := FormatUTCTime(ts); got != "2026-01-02T02:04:05Z" {
		t.Fatalf("formatted = %q", got)
	}
}
