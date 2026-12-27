package task

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// newTestStore returns a TaskStore on a temp path with a deterministic,
// monotonically-advancing clock so timestamp progression is observable.
func newTestStore(t *testing.T) *TaskStore {
	t.Helper()
	return newSessionStore(t.TempDir(), "s")
}

// newSessionStore returns a store for one session under stateDir with the
// same advancing clock as newTestStore.
func newSessionStore(stateDir, sessionID string) *TaskStore {
	var n int64
	return NewTaskStore(stateDir, sessionID).SetClock(func() time.Time {
		n++
		return time.Unix(1000+n, 0).UTC()
	})
}

// reloadStore opens a new store over the file an earlier store saved, so
// assertions on it read what reached disk rather than what memory holds.
func reloadStore(t *testing.T, stateDir, sessionID string) *TaskStore {
	t.Helper()
	s := NewTaskStore(stateDir, sessionID)
	if err := s.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	return s
}

func eligibleIDs(s *TaskStore) []int {
	ids := []int{}
	for _, tk := range s.NextEligible() {
		ids = append(ids, tk.ID)
	}
	return ids
}

func TestAppend_AssignsIDsStatusTypeAndStamps(t *testing.T) {
	s := newTestStore(t)
	added, err := s.Append([]TaskInput{
		{Description: "a", Prompt: "pa"}, // Type empty -> implement
		{Type: TaskTypeResearch, Description: "b", Prompt: "pb"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(added) != 2 || added[0].ID != 1 || added[1].ID != 2 {
		t.Fatalf("added = %+v, want 2 tasks with IDs 1,2", added)
	}
	if added[0].Type != TaskTypeImplement {
		t.Errorf("default Type = %q, want implement", added[0].Type)
	}
	if added[1].Type != TaskTypeResearch {
		t.Errorf("Type = %q, want research", added[1].Type)
	}
	if added[0].Status != TaskOpen {
		t.Errorf("Status = %q, want open", added[0].Status)
	}
	if added[0].CreatedAt == nil || added[0].UpdatedAt == nil {
		t.Error("CreatedAt/UpdatedAt not stamped")
	}
}

func TestLoad_NormalizesPersistedTaskEffortsWithoutChangingTaskState(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tasks", "s.json")
	legacy := []Task{
		{ID: 7, Description: "invalid", Prompt: "recover", Status: TaskInProgress, DependsOn: []int{3}, ReasoningEffort: " ultra "},
		{ID: 3, Description: "valid", Prompt: "keep", Status: TaskDone, ReasoningEffort: " HIGH "},
		{ID: 9, Description: "empty", Prompt: "inherit", Status: TaskOpen},
	}
	data, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}

	store := NewTaskStore(dir, "s")
	if err := store.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	got := store.View()
	if len(got) != len(legacy) {
		t.Fatalf("loaded %d tasks, want %d", len(got), len(legacy))
	}
	if got[0].ID != 7 || got[0].Status != TaskInProgress || got[0].ReasoningEffort != "" || len(got[0].DependsOn) != 1 || got[0].DependsOn[0] != 3 {
		t.Fatalf("invalid task was not migrated without losing identity/state: %+v", got[0])
	}
	if got[1].ID != 3 || got[1].Status != TaskDone || got[1].ReasoningEffort != "high" {
		t.Fatalf("valid task = %+v, want canonical high override", got[1])
	}
	if got[2].ReasoningEffort != "" {
		t.Fatalf("empty effort = %q, want inherit representation", got[2].ReasoningEffort)
	}

	// The migrated store remains usable, and a subsequent atomic save must not
	// reintroduce the stale value.
	if _, err := store.Append([]TaskInput{{Description: "after restore", Prompt: "continue"}}); err != nil {
		t.Fatalf("Append after migration: %v", err)
	}
	persisted, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(persisted, data) || len(persisted) == 0 {
		t.Fatalf("save did not rewrite migrated task state: %s", persisted)
	}
	var saved []Task
	if err := json.Unmarshal(persisted, &saved); err != nil {
		t.Fatal(err)
	}
	if saved[0].ReasoningEffort != "" || saved[1].ReasoningEffort != "high" {
		t.Fatalf("saved migrated efforts = [%q, %q], want [empty, high]", saved[0].ReasoningEffort, saved[1].ReasoningEffort)
	}
}

func TestLoad_MalformedJSONDoesNotPartiallyReplaceStore(t *testing.T) {
	dir := t.TempDir()
	store := NewTaskStore(dir, "s")
	added, err := store.Append([]TaskInput{{Description: "existing", Prompt: "keep"}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "tasks", "s.json")
	if err := os.WriteFile(path, []byte(`[{"id":99,"description":"partial"`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.Load(); err == nil {
		t.Fatal("Load malformed JSON succeeded")
	}
	got := store.View()
	if len(got) != 1 || got[0].ID != added[0].ID || got[0].Description != "existing" {
		t.Fatalf("malformed Load partially replaced store: %+v", got)
	}
}

func TestAppend_UnknownDependencyRollsBackNextID(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.Append([]TaskInput{{Description: "x", DependsOn: []int{99}}}); err == nil {
		t.Fatal("unknown dependency: want error")
	}
	// The failed batch must not consume the ID.
	added, err := s.Append([]TaskInput{{Description: "ok"}})
	if err != nil {
		t.Fatal(err)
	}
	if added[0].ID != 1 {
		t.Errorf("ID = %d after rollback, want 1", added[0].ID)
	}
}

func TestAppend_SelfDependencyAndCycleRejected(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.Append([]TaskInput{{Description: "a", DependsOn: []int{1}}}); err == nil {
		t.Error("self-dependency: want error")
	}
	// Two tasks in one batch depending on each other (IDs 1 and 2) form a cycle.
	if _, err := s.Append([]TaskInput{
		{Description: "a", DependsOn: []int{2}},
		{Description: "b", DependsOn: []int{1}},
	}); err == nil {
		t.Error("dependency cycle: want error")
	}
}

func TestUpdate_StatusNotesTimestampsAndCompletion(t *testing.T) {
	s := newTestStore(t)
	added, _ := s.Append([]TaskInput{{Description: "a"}})
	id := added[0].ID

	if _, err := s.Update([]TaskUpdate{{ID: id, Status: TaskDone, Notes: "finished"}}); err != nil {
		t.Fatal(err)
	}
	got := s.View()[0]
	if got.Status != TaskDone {
		t.Errorf("Status = %q, want done", got.Status)
	}
	if got.CompletedAt == nil {
		t.Error("CompletedAt not stamped on done")
	}
	if !got.UpdatedAt.After(*got.CreatedAt) {
		t.Errorf("UpdatedAt %v not after CreatedAt %v", got.UpdatedAt, got.CreatedAt)
	}
	if len(got.Notes) != 1 || got.Notes[0] != "finished" {
		t.Errorf("Notes = %v, want [finished]", got.Notes)
	}

	// Reopening a done task clears CompletedAt.
	if _, err := s.Update([]TaskUpdate{{ID: id, Status: TaskOpen}}); err != nil {
		t.Fatal(err)
	}
	if s.View()[0].CompletedAt != nil {
		t.Error("CompletedAt not cleared on reopen")
	}
}

func TestUpdate_StampsCompletedAtOnTerminalSettle(t *testing.T) {
	s := newTestStore(t)
	added, _ := s.Append([]TaskInput{{Description: "a"}})
	id := added[0].ID

	// Reaching cancelled is a terminal settle like done: the stamp is the
	// transition moment, so the transcript card's window can order the
	// cancellation as most-recently-settled.
	if _, err := s.Update([]TaskUpdate{{ID: id, Status: TaskCancelled}}); err != nil {
		t.Fatal(err)
	}
	cancelled := s.View()[0]
	if cancelled.CompletedAt == nil {
		t.Fatal("CompletedAt not stamped on cancel")
	}
	settle := *cancelled.CompletedAt

	// A later notes-only edit advances UpdatedAt but must not move the
	// settle moment forward with it - an old cancellation must not read as
	// the plan's most recent settle just because someone annotated it.
	if _, err := s.Update([]TaskUpdate{{ID: id, Notes: "not really dropping it"}}); err != nil {
		t.Fatal(err)
	}
	annotated := s.View()[0]
	if annotated.CompletedAt == nil || !annotated.CompletedAt.Equal(settle) {
		t.Errorf("CompletedAt moved to %v after a notes-only edit, want %v", annotated.CompletedAt, settle)
	}
	if !annotated.UpdatedAt.After(settle) {
		t.Errorf("UpdatedAt %v not after the settle %v", annotated.UpdatedAt, settle)
	}

	// Re-asserting the same terminal status alongside a note is still just
	// an annotation of an already-settled task: the settle moment is the
	// first transition, not every repeat of the word.
	if _, err := s.Update([]TaskUpdate{{ID: id, Status: TaskCancelled, Notes: "and here is why"}}); err != nil {
		t.Fatal(err)
	}
	reasserted := s.View()[0]
	if reasserted.CompletedAt == nil || !reasserted.CompletedAt.Equal(settle) {
		t.Errorf("CompletedAt moved to %v after re-asserting the terminal status, want %v", reasserted.CompletedAt, settle)
	}
	if !reasserted.UpdatedAt.After(*annotated.UpdatedAt) {
		t.Errorf("UpdatedAt %v not after the annotation's %v", reasserted.UpdatedAt, annotated.UpdatedAt)
	}
	if len(reasserted.Notes) != 2 || reasserted.Notes[1] != "and here is why" {
		t.Errorf("Notes = %v, want the annotation appended", reasserted.Notes)
	}

	// Reopening clears the stamp exactly like a reopened done task.
	if _, err := s.Update([]TaskUpdate{{ID: id, Status: TaskOpen}}); err != nil {
		t.Fatal(err)
	}
	if s.View()[0].CompletedAt != nil {
		t.Error("CompletedAt not cleared on reopen")
	}
}

func TestUpdate_SnapshotReportsSettledTransitions(t *testing.T) {
	s := newTestStore(t)
	added, _ := s.Append([]TaskInput{{Description: "a"}})
	id := added[0].ID

	// A fresh transition into terminal is a settle.
	snap, err := s.Update([]TaskUpdate{{ID: id, Status: TaskDone}})
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Settled[id] {
		t.Errorf("fresh done: Settled = %v, want task %d reported", snap.Settled, id)
	}

	// Re-asserting the status the task already holds is an annotation, not
	// a settle: the store keeps the original stamp, so the marker must too.
	snap, err = s.Update([]TaskUpdate{{ID: id, Status: TaskDone, Notes: "annotating"}})
	if err != nil {
		t.Fatal(err)
	}
	if snap.Settled[id] {
		t.Errorf("reassertion: Settled = %v, want task %d absent", snap.Settled, id)
	}

	// A batch that touches the task away from terminal and back re-settles
	// it: the store stamps a fresh CompletedAt, and the marker must agree
	// with the stamp or the frontend suppresses a genuine settle.
	snap, err = s.Update([]TaskUpdate{
		{ID: id, Status: TaskOpen},
		{ID: id, Status: TaskDone},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Settled[id] {
		t.Errorf("round trip: Settled = %v, want task %d re-settled", snap.Settled, id)
	}
	if !snap.After[0].CompletedAt.After(*snap.Before[0].CompletedAt) {
		t.Errorf("round trip: CompletedAt not restamped: before %v after %v", snap.Before[0].CompletedAt, snap.After[0].CompletedAt)
	}

	// The combined add+update path reports settles too.
	added2, _ := s.Append([]TaskInput{{Description: "b"}})
	snap, err = s.ApplyBatch(nil, []TaskUpdate{{ID: added2[0].ID, Status: TaskCancelled}})
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Settled[added2[0].ID] {
		t.Errorf("apply-batch cancel: Settled = %v, want task %d reported", snap.Settled, added2[0].ID)
	}
}

func TestUpdate_SettleThenReopenInOneBatchIsNotASettle(t *testing.T) {
	s := newTestStore(t)
	added, _ := s.Append([]TaskInput{{Description: "a"}})
	id := added[0].ID

	// The batch's net effect is no change: the task ends open with no
	// stamp, so the settled map must not claim a settle the batch undid -
	// the tool gates auto-advance on this map.
	snap, err := s.Update([]TaskUpdate{
		{ID: id, Status: TaskDone},
		{ID: id, Status: TaskOpen},
	})
	if err != nil {
		t.Fatal(err)
	}
	if snap.Settled[id] {
		t.Errorf("settle-then-reopen: Settled = %v, want task %d absent", snap.Settled, id)
	}
	if snap.After[0].CompletedAt != nil {
		t.Errorf("settle-then-reopen: CompletedAt = %v, want cleared", snap.After[0].CompletedAt)
	}
}

func TestUpdate_ReturnsAtomicPreAndPostStates(t *testing.T) {
	s := newTestStore(t)
	added, err := s.Append([]TaskInput{{Description: "a"}, {Description: "b"}})
	if err != nil {
		t.Fatal(err)
	}

	snapshot, err := s.Update([]TaskUpdate{
		{ID: added[0].ID, Status: TaskInProgress},
		{ID: added[0].ID, Status: TaskDone},
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if got := snapshot.Before[0].Status; got != TaskOpen {
		t.Fatalf("before task 1 status = %q, want open", got)
	}
	if got := snapshot.After[0].Status; got != TaskDone {
		t.Fatalf("after task 1 status = %q, want done", got)
	}
	if got := s.View()[0].Status; got != TaskDone {
		t.Fatalf("store task 1 status = %q, want done", got)
	}
}

func TestUpdate_ClonesTimestampPointers(t *testing.T) {
	s := newTestStore(t)
	added, err := s.Append([]TaskInput{{Description: "a"}, {Description: "b"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update([]TaskUpdate{{ID: added[0].ID, Status: TaskDone}}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	type timestampValues struct {
		createdAt   *time.Time
		updatedAt   *time.Time
		completedAt *time.Time
	}
	copyTime := func(value *time.Time) *time.Time {
		if value == nil {
			return nil
		}
		clonedValue := *value
		return &clonedValue
	}
	snapshot, err := s.Update([]TaskUpdate{{ID: added[1].ID, Status: TaskOpen}})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if snapshot.Before[0].CompletedAt == nil {
		// The completed task proves a non-nil CompletedAt pointer is covered;
		// task 2's nil CompletedAt values prove nil timestamps remain nil.
		t.Fatal("snapshot.Before[0].CompletedAt = nil, want a completed timestamp")
	}
	storeView := s.View()
	want := make([]timestampValues, len(storeView))
	for i, task := range storeView {
		want[i] = timestampValues{
			createdAt:   copyTime(task.CreatedAt),
			updatedAt:   copyTime(task.UpdatedAt),
			completedAt: copyTime(task.CompletedAt),
		}
	}

	mutated := 0
	for _, tasks := range [2][]Task{snapshot.Before, snapshot.After} {
		for i := range tasks {
			for _, timestamp := range []*time.Time{
				tasks[i].CreatedAt,
				tasks[i].UpdatedAt,
				tasks[i].CompletedAt,
			} {
				if timestamp == nil {
					continue
				}
				mutated++
				*timestamp = time.Unix(int64(9000+mutated), 0).UTC()
			}
		}
	}
	if mutated != 10 {
		t.Fatalf("mutated %d timestamp pointers, want 10", mutated)
	}

	got := s.View()
	for i, task := range got {
		for name, timestamps := range map[string][2]*time.Time{
			"CreatedAt":   {task.CreatedAt, want[i].createdAt},
			"UpdatedAt":   {task.UpdatedAt, want[i].updatedAt},
			"CompletedAt": {task.CompletedAt, want[i].completedAt},
		} {
			actual, expected := timestamps[0], timestamps[1]
			if (actual == nil) != (expected == nil) {
				t.Errorf("task %d %s nil = %t, want %t", task.ID, name, actual == nil, expected == nil)
				continue
			}
			if actual != nil && !actual.Equal(*expected) {
				t.Errorf("task %d %s = %v, want %v", task.ID, name, *actual, *expected)
			}
		}
	}
}

func TestUpdate_DependsOnChangeAndClear(t *testing.T) {
	s := newTestStore(t)
	added, _ := s.Append([]TaskInput{{Description: "a"}, {Description: "b"}})
	a, b := added[0].ID, added[1].ID

	// Set b to depend on a.
	if _, err := s.Update([]TaskUpdate{{ID: b, Status: TaskOpen, DependsOn: &[]int{a}}}); err != nil {
		t.Fatal(err)
	}
	if deps := s.View()[1].DependsOn; len(deps) != 1 || deps[0] != a {
		t.Fatalf("DependsOn = %v, want [%d]", deps, a)
	}
	// Clear with &[]int{}; nil would mean "no change".
	if _, err := s.Update([]TaskUpdate{{ID: b, Status: TaskOpen, DependsOn: &[]int{}}}); err != nil {
		t.Fatal(err)
	}
	if deps := s.View()[1].DependsOn; len(deps) != 0 {
		t.Errorf("DependsOn = %v, want cleared", deps)
	}
}

func TestUpdate_RejectsInvalidStatusUnknownIDAndDoubleInProgress(t *testing.T) {
	s := newTestStore(t)
	added, _ := s.Append([]TaskInput{{Description: "a"}, {Description: "b"}})
	a, b := added[0].ID, added[1].ID

	if _, err := s.Update([]TaskUpdate{{ID: a, Status: "bogus"}}); err == nil {
		t.Error("invalid status: want error")
	}
	if _, err := s.Update([]TaskUpdate{{ID: 999, Status: TaskOpen}}); err == nil {
		t.Error("unknown ID: want error")
	}
	// Two tasks in_progress in one batch violates the single-in_progress invariant.
	if _, err := s.Update([]TaskUpdate{
		{ID: a, Status: TaskInProgress},
		{ID: b, Status: TaskInProgress},
	}); err == nil {
		t.Error("two in_progress: want error")
	}
	// Neither half-applied: both still open.
	for _, tk := range s.View() {
		if tk.Status != TaskOpen {
			t.Fatalf("task %d = %q after rejected batch, want open", tk.ID, tk.Status)
		}
	}
}

func TestUpdate_DoubleInProgress_NamesTheBlockingTask(t *testing.T) {
	s := newTestStore(t)
	added, _ := s.Append([]TaskInput{{Description: "first task"}, {Description: "second task"}})
	first, second := added[0].ID, added[1].ID

	if _, err := s.Update([]TaskUpdate{{ID: first, Status: TaskInProgress}}); err != nil {
		t.Fatalf("starting first task: %v", err)
	}
	_, err := s.Update([]TaskUpdate{{ID: second, Status: TaskInProgress}})
	if err == nil {
		t.Fatal("second task in_progress while first still in_progress: want error")
	}
	want := fmt.Sprintf("only one task may be in_progress; %d %q is currently in_progress — complete or defer it in the same updates array", first, "first task")
	if err.Error() != want {
		t.Errorf("err = %q, want %q", err.Error(), want)
	}
}

func TestUpdate_DoubleInProgress_DoesNotBlameATaskTheBatchResolves(t *testing.T) {
	s := newTestStore(t)
	added, _ := s.Append([]TaskInput{{Description: "first"}, {Description: "second"}, {Description: "third"}})
	first, second, third := added[0].ID, added[1].ID, added[2].ID

	if _, err := s.Update([]TaskUpdate{{ID: first, Status: TaskInProgress}}); err != nil {
		t.Fatalf("starting first task: %v", err)
	}

	// This batch resolves the old blocker (first -> done) but creates a NEW
	// conflict between second and third. The error must not blame first,
	// since first won't be in_progress once this batch applies.
	_, err := s.Update([]TaskUpdate{
		{ID: first, Status: TaskDone},
		{ID: second, Status: TaskInProgress},
		{ID: third, Status: TaskInProgress},
	})
	if err == nil {
		t.Fatal("second and third both in_progress in same batch: want error")
	}
	want := "only one task may be in_progress at a time; update would result in 2"
	if err.Error() != want {
		t.Errorf("err = %q, want %q", err.Error(), want)
	}
}

func TestSummarizeCountsOutcomesAndSelectsFirstInProgress(t *testing.T) {
	tasks := []Task{
		{ID: 1, Status: TaskDone, Description: "done"},
		{ID: 2, Status: TaskInProgress, Description: "first current"},
		{ID: 3, Status: TaskInProgress, Description: "later current"},
		{ID: 4, Status: TaskCancelled, Description: "cancelled"},
		{ID: 5, Status: TaskOpen, Description: "open"},
	}

	summary := Summarize(tasks)
	if summary.Total != 5 || summary.Done != 1 || summary.Cancelled != 1 || summary.Remaining != 3 {
		t.Fatalf("Summarize = %+v, want Total=5 Done=1 Cancelled=1 Remaining=3", summary)
	}
	if summary.Current == nil || summary.Current.ID != 2 || summary.Current.Description != "first current" {
		t.Fatalf("Summarize Current = %+v, want task 2 first current", summary.Current)
	}
}

func TestListSummaryProgressText(t *testing.T) {
	tests := []struct {
		name  string
		tasks []Task
		want  string
	}{
		{name: "empty", want: "0 done, 0 cancelled, 0 remaining (0 total)"},
		{name: "open", tasks: []Task{{Status: TaskOpen}}, want: "0 done, 0 cancelled, 1 remaining (1 total)"},
		{name: "in progress", tasks: []Task{{Status: TaskInProgress}}, want: "0 done, 0 cancelled, 1 remaining (1 total)"},
		{name: "done", tasks: []Task{{Status: TaskDone}}, want: "1 done, 0 cancelled, 0 remaining (1 total)"},
		{name: "cancelled", tasks: []Task{{Status: TaskCancelled}}, want: "0 done, 1 cancelled, 0 remaining (1 total)"},
		{name: "mixed", tasks: []Task{{Status: TaskDone}, {Status: TaskCancelled}, {Status: TaskOpen}, {Status: TaskInProgress}}, want: "1 done, 1 cancelled, 2 remaining (4 total)"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := Summarize(tc.tasks).ProgressText(); got != tc.want {
				t.Fatalf("ProgressText() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSummarizeReturnsOwnedCurrentTask(t *testing.T) {
	tasks := []Task{{
		ID:          7,
		Description: "original",
		Status:      TaskInProgress,
		DependsOn:   []int{1, 2},
		Notes:       []string{"original note"},
	}}

	summary := Summarize(tasks)
	tasks[0].Description = "mutated"
	tasks[0].DependsOn[0] = 99
	tasks[0].Notes[0] = "mutated note"

	want := &Task{
		ID:          7,
		Description: "original",
		Status:      TaskInProgress,
		DependsOn:   []int{1, 2},
		Notes:       []string{"original note"},
	}
	if !reflect.DeepEqual(summary.Current, want) {
		t.Fatalf("Summarize Current = %+v after input mutation, want owned copy %+v", summary.Current, want)
	}
}

func TestTaskStore_ProgressPreservesLegacyCountsAndSummaryAddsOutcomes(t *testing.T) {
	s := newTestStore(t)
	added, _ := s.Append([]TaskInput{{Description: "a"}, {Description: "b"}, {Description: "c"}})
	_, _ = s.Update([]TaskUpdate{{ID: added[0].ID, Status: TaskDone}})
	_, _ = s.Update([]TaskUpdate{{ID: added[1].ID, Status: TaskCancelled}})
	total, done := s.Progress()
	if total != 3 || done != 1 {
		t.Errorf("Progress = (%d,%d), want (3,1)", total, done)
	}
	summary := s.Summary()
	if total != summary.Total || done != summary.Done || summary.Cancelled != 1 || summary.Remaining != 1 {
		t.Errorf("Progress = (%d,%d), Summary = (%d,%d,%d,%d)", total, done, summary.Total, summary.Done, summary.Cancelled, summary.Remaining)
	}
}

func TestNextEligible_GatedByDependencies(t *testing.T) {
	s := newTestStore(t)
	added, _ := s.Append([]TaskInput{{Description: "a"}})
	a := added[0].ID
	added2, _ := s.Append([]TaskInput{{Description: "b", DependsOn: []int{a}}})
	b := added2[0].ID

	// b depends on open a -> only a is eligible.
	elig := s.NextEligible()
	if len(elig) != 1 || elig[0].ID != a {
		t.Fatalf("eligible = %+v, want only task %d", elig, a)
	}
	// Complete a -> b becomes eligible.
	_, _ = s.Update([]TaskUpdate{{ID: a, Status: TaskDone}})
	elig = s.NextEligible()
	if len(elig) != 1 || elig[0].ID != b {
		t.Fatalf("eligible = %+v, want only task %d after a done", elig, b)
	}
}

func TestTaskStore_CurrentInProgress(t *testing.T) {
	s := newTestStore(t)
	added, _ := s.Append([]TaskInput{{Description: "a"}, {Description: "b"}})
	if _, ok := s.CurrentInProgress(); ok {
		t.Error("no task in progress yet, want ok=false")
	}
	_, _ = s.Update([]TaskUpdate{{ID: added[1].ID, Status: TaskInProgress}})
	cur, ok := s.CurrentInProgress()
	if !ok || cur.ID != added[1].ID {
		t.Errorf("CurrentInProgress = (%+v,%v), want task %d", cur, ok, added[1].ID)
	}
	summary := Summarize(s.View())
	if summary.Current == nil || !reflect.DeepEqual(cur, *summary.Current) {
		t.Errorf("CurrentInProgress = %+v, Summarize Current = %+v", cur, summary.Current)
	}
}

func TestPopulateFromTemplates(t *testing.T) {
	s := newTestStore(t)
	err := s.PopulateFromTemplates([]TaskTemplate{
		{Title: "first", Prompt: "p1"},
		{Title: "second", Prompt: "p2", Type: "verify"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	tasks := s.View()
	if len(tasks) != 2 {
		t.Fatalf("tasks = %d, want 2", len(tasks))
	}
	if tasks[0].Status != TaskInProgress {
		t.Errorf("first task = %q, want auto-started in_progress", tasks[0].Status)
	}
	if tasks[1].Type != TaskTypeVerify {
		t.Errorf("second Type = %q, want verify", tasks[1].Type)
	}

	// Idempotent: a second populate on a non-empty store is a no-op.
	if err := s.PopulateFromTemplates([]TaskTemplate{{Title: "ignored"}}, nil); err != nil {
		t.Fatal(err)
	}
	if len(s.View()) != 2 {
		t.Errorf("tasks = %d after re-populate, want unchanged 2", len(s.View()))
	}
}

func TestPopulateFromTemplates_ParentTasksInsertExpands(t *testing.T) {
	s := newTestStore(t)
	err := s.PopulateFromTemplates(
		[]TaskTemplate{
			{Title: "lead", Prompt: "p"},
			{Insert: "parent_tasks"}, // replaced by the parent tasks
		},
		[]TaskTemplate{{Title: "from-parent-1"}, {Title: "from-parent-2"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	got := s.View()
	if len(got) != 3 {
		t.Fatalf("tasks = %d, want 3 (lead + 2 parent)", len(got))
	}
	if got[1].Description != "from-parent-1" || got[2].Description != "from-parent-2" {
		t.Errorf("parent_tasks not expanded: %q,%q", got[1].Description, got[2].Description)
	}
}

func TestView_ReturnsCopy(t *testing.T) {
	s := newTestStore(t)
	_, _ = s.Append([]TaskInput{{Description: "a"}})
	v := s.View()
	v[0].Description = "mutated"
	if s.View()[0].Description != "a" {
		t.Error("View did not return a copy; mutation leaked into the store")
	}
}

// seedDependentStore appends task "a" and task "b" that depends on it, and
// returns the store plus a's ID. It is the common setup for the copy-boundary
// tests below.
func seedDependentStore(t *testing.T) (*TaskStore, int) {
	t.Helper()
	s := newTestStore(t)
	added, err := s.Append([]TaskInput{{Description: "a"}})
	if err != nil {
		t.Fatalf("append a: %v", err)
	}
	if _, err := s.Append([]TaskInput{{Description: "b", DependsOn: []int{added[0].ID}}}); err != nil {
		t.Fatalf("append b: %v", err)
	}
	return s, added[0].ID
}

// TestView_EmptyStoreReturnsNonNilSlice pins the documented read shape: an
// empty store's snapshot is an empty non-nil slice, so the hub's absent-task-
// file path still marshals `[]` rather than `null`
// (TestHubTasksList_AbsentTaskFileIsEmptySuccess).
func TestView_EmptyStoreReturnsNonNilSlice(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	if v := s.View(); v == nil || len(v) != 0 {
		t.Fatalf("View() on empty store = %#v, want non-nil empty slice", v)
	}
	if v, err := s.ViewWithError(); err != nil || v == nil || len(v) != 0 {
		t.Fatalf("ViewWithError() on empty store = %#v, %v, want non-nil empty slice", v, err)
	}
}

// TestView_DeepCopiesNestedState pins the copy boundary for the mutable
// references a Task carries: DependsOn, Notes, and the timestamp pointers.
// TestView_ReturnsCopy only mutates a scalar, so an implementation that copied
// the outer slice but aliased the nested state would still pass it.
func TestView_DeepCopiesNestedState(t *testing.T) {
	t.Parallel()
	s, aID := seedDependentStore(t)
	if _, err := s.Update([]TaskUpdate{{ID: aID, Notes: "note"}}); err != nil {
		t.Fatalf("update notes: %v", err)
	}

	v := s.View()
	v[1].DependsOn[0] = 999
	v[0].Notes[0] = "mutated"
	*v[0].CreatedAt = time.Unix(9999, 0)

	got := s.View()
	if got[1].DependsOn[0] != aID {
		t.Errorf("View leaked a DependsOn alias: store now has %v", got[1].DependsOn)
	}
	if got[0].Notes[0] != "note" {
		t.Errorf("View leaked a Notes alias: store now has %v", got[0].Notes)
	}
	if got[0].CreatedAt.Equal(time.Unix(9999, 0)) {
		t.Errorf("View leaked a timestamp pointer alias: store now has %v", got[0].CreatedAt)
	}
}

// TestViewWithError_DeepCopiesNestedState applies the same nested-alias
// boundary to the locked ViewWithError snapshot.
func TestViewWithError_DeepCopiesNestedState(t *testing.T) {
	t.Parallel()
	s, aID := seedDependentStore(t)
	if _, err := s.Update([]TaskUpdate{{ID: aID, Notes: "note"}}); err != nil {
		t.Fatalf("update notes: %v", err)
	}

	v, err := s.ViewWithError()
	if err != nil {
		t.Fatalf("view with error: %v", err)
	}
	v[1].DependsOn[0] = 999
	v[0].Notes[0] = "mutated"
	*v[0].UpdatedAt = time.Unix(9999, 0)

	got, err := s.ViewWithError()
	if err != nil {
		t.Fatalf("view with error: %v", err)
	}
	if got[1].DependsOn[0] != aID {
		t.Errorf("ViewWithError leaked a DependsOn alias: store now has %v", got[1].DependsOn)
	}
	if got[0].Notes[0] != "note" {
		t.Errorf("ViewWithError leaked a Notes alias: store now has %v", got[0].Notes)
	}
	if got[0].UpdatedAt.Equal(time.Unix(9999, 0)) {
		t.Errorf("ViewWithError leaked a timestamp pointer alias: store now has %v", got[0].UpdatedAt)
	}
}

// TestNextEligible_DeepCopiesNestedState pins that an eligible-task snapshot
// owns its nested state rather than aliasing the store's task values.
func TestNextEligible_DeepCopiesNestedState(t *testing.T) {
	t.Parallel()
	s, aID := seedDependentStore(t)
	if _, err := s.Update([]TaskUpdate{{ID: aID, Status: TaskDone}}); err != nil {
		t.Fatalf("complete a: %v", err)
	}

	eligible := s.NextEligible()
	if len(eligible) != 1 {
		t.Fatalf("NextEligible returned %d tasks, want 1", len(eligible))
	}
	eligible[0].DependsOn[0] = 999
	*eligible[0].UpdatedAt = time.Unix(9999, 0)

	got := s.View()
	if got[1].DependsOn[0] != aID {
		t.Errorf("NextEligible leaked a DependsOn alias: store now has %v", got[1].DependsOn)
	}
	if got[1].UpdatedAt.Equal(time.Unix(9999, 0)) {
		t.Errorf("NextEligible leaked a timestamp pointer alias: store now has %v", got[1].UpdatedAt)
	}
}

// TestCurrentInProgress_DeepCopiesNestedState pins that the current-task
// snapshot is deep-copied. currentInProgressLocked returns *Summarize(...).Current,
// and Summarize clones the task with cloneTasks, so mutating nested fields of
// the returned task must not reach store-owned state.
func TestCurrentInProgress_DeepCopiesNestedState(t *testing.T) {
	t.Parallel()
	s, aID := seedDependentStore(t)
	bID := s.View()[1].ID
	if _, err := s.Update([]TaskUpdate{{ID: bID, Status: TaskInProgress, Notes: "note"}}); err != nil {
		t.Fatalf("start b: %v", err)
	}

	current, ok := s.CurrentInProgress()
	if !ok {
		t.Fatal("CurrentInProgress found no task, want b")
	}
	current.DependsOn[0] = 999
	current.Notes[0] = "mutated"
	*current.CreatedAt = time.Unix(9999, 0)

	got := s.View()[1]
	if got.DependsOn[0] != aID {
		t.Errorf("CurrentInProgress leaked a DependsOn alias: store now has %v", got.DependsOn)
	}
	if got.Notes[0] != "note" {
		t.Errorf("CurrentInProgress leaked a Notes alias: store now has %v", got.Notes)
	}
	if got.CreatedAt.Equal(time.Unix(9999, 0)) {
		t.Errorf("CurrentInProgress leaked a timestamp pointer alias: store now has %v", got.CreatedAt)
	}
}

// TestTaskStore_AccessorsDeepCopyState pins the copy boundary for every
// accessor that returns tasks: the returned outer slice, nested slices, and
// timestamp pointers belong to the caller, so mutating them leaves stored state
// unchanged.
func TestTaskStore_AccessorsDeepCopyState(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		prepare    func(*testing.T, *TaskStore, int)
		read       func(*testing.T, *TaskStore) []Task
		wantLen    int
		wantANotes []string
		wantBNotes []string
	}{
		{
			name: "view",
			prepare: func(t *testing.T, s *TaskStore, aID int) {
				t.Helper()
				if _, err := s.Update([]TaskUpdate{{ID: aID, Notes: "note"}}); err != nil {
					t.Fatalf("update notes: %v", err)
				}
			},
			read:       func(t *testing.T, s *TaskStore) []Task { return s.View() },
			wantLen:    2,
			wantANotes: []string{"note"},
		},
		{
			name: "view_with_error",
			prepare: func(t *testing.T, s *TaskStore, aID int) {
				t.Helper()
				if _, err := s.Update([]TaskUpdate{{ID: aID, Notes: "note"}}); err != nil {
					t.Fatalf("update notes: %v", err)
				}
			},
			read: func(t *testing.T, s *TaskStore) []Task {
				t.Helper()
				v, err := s.ViewWithError()
				if err != nil {
					t.Fatalf("view with error: %v", err)
				}
				return v
			},
			wantLen:    2,
			wantANotes: []string{"note"},
		},
		{
			name: "next_eligible",
			prepare: func(t *testing.T, s *TaskStore, aID int) {
				t.Helper()
				if _, err := s.Update([]TaskUpdate{{ID: aID, Status: TaskDone}}); err != nil {
					t.Fatalf("complete a: %v", err)
				}
			},
			read:    func(t *testing.T, s *TaskStore) []Task { return s.NextEligible() },
			wantLen: 1,
		},
		{
			name: "current_in_progress",
			prepare: func(t *testing.T, s *TaskStore, _ int) {
				t.Helper()
				bID := s.View()[1].ID
				if _, err := s.Update([]TaskUpdate{{ID: bID, Status: TaskInProgress, Notes: "note"}}); err != nil {
					t.Fatalf("start b: %v", err)
				}
			},
			read: func(t *testing.T, s *TaskStore) []Task {
				t.Helper()
				current, ok := s.CurrentInProgress()
				if !ok {
					t.Fatal("CurrentInProgress found no task, want b")
				}
				return []Task{current}
			},
			wantLen:    1,
			wantBNotes: []string{"note"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, aID := seedDependentStore(t)
			tc.prepare(t, s, aID)

			exposed := tc.read(t, s)
			if len(exposed) != tc.wantLen {
				t.Fatalf("%s returned %d tasks, want %d", tc.name, len(exposed), tc.wantLen)
			}
			sentinel := time.Unix(9999, 0)
			for i := range exposed {
				exposed[i].Description = "mutated"
				for j := range exposed[i].Notes {
					exposed[i].Notes[j] = "mutated"
				}
				*exposed[i].CreatedAt = sentinel
				*exposed[i].UpdatedAt = sentinel
			}
			target := exposed[len(exposed)-1]
			target.DependsOn[0] = 999

			// Repeat the read so ViewWithError's second error check and
			// CurrentInProgress's lookup after mutation stay exercised.
			_ = tc.read(t, s)
			stored := s.View()
			if stored[0].Description != "a" || stored[1].Description != "b" {
				t.Errorf("%s leaked a scalar mutation into stored tasks: %#v", tc.name, stored)
			}
			if stored[1].DependsOn[0] != 1 {
				t.Errorf("%s leaked a DependsOn alias: store now has %v", tc.name, stored[1].DependsOn)
			}
			if !reflect.DeepEqual(stored[0].Notes, tc.wantANotes) {
				t.Errorf("%s stored task a Notes = %v, want %v", tc.name, stored[0].Notes, tc.wantANotes)
			}
			if !reflect.DeepEqual(stored[1].Notes, tc.wantBNotes) {
				t.Errorf("%s stored task b Notes = %v, want %v", tc.name, stored[1].Notes, tc.wantBNotes)
			}
			for i := range stored {
				if stored[i].CreatedAt.Equal(sentinel) || stored[i].UpdatedAt.Equal(sentinel) {
					t.Errorf("%s leaked a timestamp pointer alias into stored task %d", tc.name, stored[i].ID)
				}
			}
		})
	}
}

// TestAppend_ClonesInputDependencies pins the input side of the copy boundary:
// once Append retains a dependency list, mutating the caller's slice must not
// change the store or its persisted state.
func TestAppend_ClonesInputDependencies(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := NewTaskStore(dir, "s")
	added, err := s.Append([]TaskInput{{Description: "a"}})
	if err != nil {
		t.Fatalf("append a: %v", err)
	}
	deps := []int{added[0].ID}
	if _, err := s.Append([]TaskInput{{Description: "b", DependsOn: deps}}); err != nil {
		t.Fatalf("append b: %v", err)
	}
	deps[0] = 999

	if got := s.View()[1].DependsOn[0]; got != added[0].ID {
		t.Errorf("Append retained the caller's DependsOn slice: store now has %v", got)
	}

	reloaded := NewTaskStore(dir, "s")
	if err := reloaded.Load(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got := reloaded.View()[1].DependsOn[0]; got != added[0].ID {
		t.Errorf("Append persisted a dependency that changed with the caller's slice: reloaded store has %v", got)
	}
}

// TestUpdate_ClonesInputDependencies pins that an update stores its own copy of
// the caller's dependency slice rather than aliasing it.
func TestUpdate_ClonesInputDependencies(t *testing.T) {
	t.Parallel()
	s := newTestStore(t)
	added, err := s.Append([]TaskInput{{Description: "a"}, {Description: "b"}})
	if err != nil {
		t.Fatalf("append: %v", err)
	}
	deps := []int{added[0].ID}
	if _, err := s.Update([]TaskUpdate{{ID: added[1].ID, DependsOn: &deps}}); err != nil {
		t.Fatalf("update deps: %v", err)
	}
	deps[0] = 999
	if got := s.View()[1].DependsOn[0]; got != added[0].ID {
		t.Errorf("Update retained the caller's DependsOn slice: store now has %v", got)
	}
}

// TestTaskUpdate_EmptyStatusMeansNoChange pins the combined-tool contract:
// an update entry with an empty status leaves the task's status unchanged
// while still applying notes, deps, and effort — the tool schema has always
// documented status as optional, so the store must honor that.
func TestTaskUpdate_EmptyStatusMeansNoChange(t *testing.T) {
	s := newTestStore(t)
	added, err := s.Append([]TaskInput{{Description: "d", Prompt: "p"}})
	if err != nil {
		t.Fatalf("append: %v", err)
	}
	if _, err := s.Update([]TaskUpdate{{ID: added[0].ID, Notes: "note one"}}); err != nil {
		t.Fatalf("notes-only update: %v", err)
	}
	got := s.View()
	if got[0].Status != TaskOpen {
		t.Fatalf("status changed by notes-only update: %v", got[0].Status)
	}
	if len(got[0].Notes) != 1 || got[0].Notes[0] != "note one" {
		t.Fatalf("notes not applied: %v", got[0].Notes)
	}

	if _, err := s.Update([]TaskUpdate{{ID: added[0].ID, Status: TaskInProgress}}); err != nil {
		t.Fatalf("start: %v", err)
	}
	if _, err := s.Update([]TaskUpdate{{ID: added[0].ID, Notes: "note two"}}); err != nil {
		t.Fatalf("notes-only during progress: %v", err)
	}
	got = s.View()
	if got[0].Status != TaskInProgress {
		t.Fatalf("notes-only update clobbered in_progress: %v", got[0].Status)
	}
	if len(got[0].Notes) != 2 {
		t.Fatalf("second note not appended: %v", got[0].Notes)
	}
}

// TestTaskUpdate_EmptyStatusStillValidates pins that empty status does not
// weaken the other validations: unknown IDs, unknown deps, and invalid
// non-empty statuses still fail.
func TestTaskUpdate_EmptyStatusStillValidates(t *testing.T) {
	s := newTestStore(t)
	added, err := s.Append([]TaskInput{{Description: "d", Prompt: "p"}})
	if err != nil {
		t.Fatalf("append: %v", err)
	}
	if _, err := s.Update([]TaskUpdate{{ID: 999, Notes: "x"}}); err == nil {
		t.Fatal("unknown ID with empty status must still be rejected")
	}
	if _, err := s.Update([]TaskUpdate{{ID: added[0].ID, DependsOn: &[]int{999}}}); err == nil {
		t.Fatal("unknown dep must still be rejected")
	}
	if _, err := s.Update([]TaskUpdate{{ID: added[0].ID, Status: "bogus"}}); err == nil {
		t.Fatal("bogus status must still be rejected")
	}
}

func TestExpandParentTasks_ReplacesPlaceholder(t *testing.T) {
	got := ExpandParentTasks(
		[]TaskTemplate{{Title: "lead", Prompt: "p"}, {Insert: "parent_tasks", Title: "placeholder"}, {Title: "tail"}},
		[]TaskTemplate{{Title: "from-parent-1", Prompt: "a"}, {Title: "from-parent-2", Prompt: "b"}},
	)
	want := []string{"lead", "from-parent-1", "from-parent-2", "tail"}
	if len(got) != len(want) {
		t.Fatalf("templates = %d, want %d", len(got), len(want))
	}
	for i, w := range want {
		if got[i].Title != w {
			t.Errorf("template[%d] = %q, want %q", i, got[i].Title, w)
		}
	}
}

func TestExpandParentTasks_AppendsWithoutPlaceholder(t *testing.T) {
	got := ExpandParentTasks(
		[]TaskTemplate{{Title: "role-default", Prompt: "p"}},
		[]TaskTemplate{{Title: "from-parent", Prompt: "a"}},
	)
	if len(got) != 2 || got[0].Title != "role-default" || got[1].Title != "from-parent" {
		t.Fatalf("templates = %+v, want role default followed by the parent task", got)
	}
	if only := ExpandParentTasks(nil, []TaskTemplate{{Title: "from-parent", Prompt: "a"}}); len(only) != 1 || only[0].Title != "from-parent" {
		t.Fatalf("templates with no role defaults = %+v, want just the parent task", only)
	}
}

func TestExpandParentTasks_KeepsPlaceholderTaskWithoutParentTasks(t *testing.T) {
	got := ExpandParentTasks([]TaskTemplate{{Insert: "parent_tasks", Title: "Scan workspace", Prompt: "p"}}, nil)
	if len(got) != 1 || got[0].Title != "Scan workspace" {
		t.Fatalf("templates = %+v, want the placeholder kept as a task", got)
	}
}

func TestPopulateFromTemplates_ParentTasksAppendWithoutPlaceholder(t *testing.T) {
	s := newTestStore(t)
	err := s.PopulateFromTemplates(
		[]TaskTemplate{{Title: "role-default", Prompt: "p"}},
		[]TaskTemplate{{Title: "from-parent", Prompt: "a", Type: "verify"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	got := s.View()
	if len(got) != 2 {
		t.Fatalf("tasks = %d, want 2 (role default + parent)", len(got))
	}
	if got[1].Description != "from-parent" || got[1].Type != TaskTypeVerify {
		t.Errorf("parent task not appended: %+v", got[1])
	}
}

func TestReload_RestoresEveryPersistedTaskField(t *testing.T) {
	dir := t.TempDir()
	s := newSessionStore(dir, "s")
	if _, err := s.Append([]TaskInput{
		{Type: TaskTypeResearch, Description: "read", Prompt: "read the code", ReasoningEffort: "high"},
		{Type: TaskTypeVerify, Description: "check", Prompt: "run the checks", DependsOn: []int{1}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update([]TaskUpdate{
		{ID: 1, Status: TaskDone, Notes: "first note"},
		{ID: 2, Status: TaskInProgress, Notes: "started"},
	}); err != nil {
		t.Fatal(err)
	}

	want := s.View()
	if len(want[0].Notes) != 1 || len(want[1].DependsOn) != 1 || want[0].ReasoningEffort == "" ||
		want[0].CreatedAt == nil || want[0].UpdatedAt == nil || want[0].CompletedAt == nil {
		t.Fatalf("setup did not populate every persisted field: %+v", want)
	}
	if got := reloadStore(t, dir, "s").View(); !reflect.DeepEqual(got, want) {
		t.Fatalf("reloaded tasks differ from saved tasks\n got: %+v\nwant: %+v", got, want)
	}
}

func TestReload_KeepsTimestampStateAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	s := newSessionStore(dir, "s")
	if _, err := s.Append([]TaskInput{{Description: "a"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update([]TaskUpdate{{ID: 1, Status: TaskDone}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update([]TaskUpdate{{ID: 1, Status: TaskInProgress}}); err != nil {
		t.Fatal(err)
	}

	got := reloadStore(t, dir, "s").View()[0]
	if got.CreatedAt == nil || got.UpdatedAt == nil || !got.UpdatedAt.After(*got.CreatedAt) {
		t.Fatalf("timestamps after reload = created %v updated %v, want updated after created", got.CreatedAt, got.UpdatedAt)
	}
	if got.CompletedAt != nil {
		t.Fatalf("CompletedAt = %v after a reopened task was reloaded, want nil", got.CompletedAt)
	}
}

func TestReload_ContinuesIDsAfterLoadedTasks(t *testing.T) {
	dir := t.TempDir()
	s := newSessionStore(dir, "s")
	if _, err := s.Append([]TaskInput{{Description: "a"}, {Description: "b"}}); err != nil {
		t.Fatal(err)
	}

	reloaded := reloadStore(t, dir, "s")
	if _, err := reloaded.Append([]TaskInput{{Description: "bad", DependsOn: []int{99}}}); err == nil {
		t.Fatal("unknown dependency after reload: want error")
	}
	added, err := reloaded.Append([]TaskInput{{Description: "c"}})
	if err != nil {
		t.Fatal(err)
	}
	if added[0].ID != 3 {
		t.Fatalf("ID after reload and a refused append = %d, want 3", added[0].ID)
	}
}

func TestStores_InOneDirectoryAreScopedBySession(t *testing.T) {
	dir := t.TempDir()
	a := newSessionStore(dir, "session-a")
	b := newSessionStore(dir, "session-b")
	if _, err := a.Append([]TaskInput{{Description: "for a"}}); err != nil {
		t.Fatal(err)
	}
	if got := reloadStore(t, dir, "session-b").View(); len(got) != 0 {
		t.Fatalf("session-b sees %d tasks written by session-a, want 0", len(got))
	}
	if _, err := b.Append([]TaskInput{{Description: "for b"}, {Description: "also b"}}); err != nil {
		t.Fatal(err)
	}

	for session, want := range map[string]int{"session-a": 1, "session-b": 2} {
		if got := reloadStore(t, dir, session).View(); len(got) != want {
			t.Errorf("%s reloaded %d tasks, want %d", session, len(got), want)
		}
	}
	if got := reloadStore(t, dir, "session-a").View()[0].Description; got != "for a" {
		t.Errorf("session-a task = %q, want its own", got)
	}
}

func TestUpdate_FinishingOneTaskAndStartingAnotherInOneBatch(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.Append([]TaskInput{{Description: "a"}, {Description: "b"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update([]TaskUpdate{{ID: 1, Status: TaskInProgress}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update([]TaskUpdate{{ID: 1, Status: TaskDone}, {ID: 2, Status: TaskInProgress}}); err != nil {
		t.Fatalf("finish 1 and start 2 in one batch: %v", err)
	}
	got := s.View()
	if got[0].Status != TaskDone || got[1].Status != TaskInProgress {
		t.Fatalf("statuses = %q, %q, want done, in_progress", got[0].Status, got[1].Status)
	}
	if cur, ok := s.CurrentInProgress(); !ok || cur.ID != 2 {
		t.Fatalf("CurrentInProgress = (%+v, %v), want task 2", cur, ok)
	}
}

func TestUpdate_RefusedSecondInProgressLeavesTasksAndFileUnchanged(t *testing.T) {
	cases := []struct {
		name    string
		prior   []TaskUpdate
		refused []TaskUpdate
	}{
		{
			name:    "second started while one runs",
			prior:   []TaskUpdate{{ID: 1, Status: TaskInProgress}},
			refused: []TaskUpdate{{ID: 2, Status: TaskInProgress, Notes: "must not land"}},
		},
		{
			name:    "two started in one batch",
			refused: []TaskUpdate{{ID: 1, Status: TaskInProgress, Notes: "must not land"}, {ID: 2, Status: TaskInProgress}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			s := newSessionStore(dir, "s")
			if _, err := s.Append([]TaskInput{{Description: "a"}, {Description: "b"}}); err != nil {
				t.Fatal(err)
			}
			if len(tc.prior) > 0 {
				if _, err := s.Update(tc.prior); err != nil {
					t.Fatal(err)
				}
			}
			before := s.View()

			if _, err := s.Update(tc.refused); err == nil {
				t.Fatal("second in_progress task: want error")
			}
			if got := s.View(); !reflect.DeepEqual(got, before) {
				t.Fatalf("tasks changed by a refused update\n got: %+v\nwant: %+v", got, before)
			}
			if got := reloadStore(t, dir, "s").View(); !reflect.DeepEqual(got, before) {
				t.Fatalf("file changed by a refused update\n got: %+v\nwant: %+v", got, before)
			}
		})
	}
}

func TestNextEligible_RespectsDependenciesAndStatus(t *testing.T) {
	cases := []struct {
		name    string
		updates []TaskUpdate
		want    []int
	}{
		{"nothing started", nil, []int{1, 2}},
		{"task with two dependencies waits for both", []TaskUpdate{{ID: 1, Status: TaskDone}}, []int{2}},
		{"task with two dependencies is eligible once both are done", []TaskUpdate{{ID: 1, Status: TaskDone}, {ID: 2, Status: TaskDone}}, []int{3}},
		{"in progress task is skipped", []TaskUpdate{{ID: 1, Status: TaskInProgress}}, []int{2}},
		{"cancelled dependency is satisfied", []TaskUpdate{{ID: 1, Status: TaskCancelled}, {ID: 2, Status: TaskDone}}, []int{3}},
		{"cancelled dependency satisfies only its own edge", []TaskUpdate{{ID: 1, Status: TaskCancelled}}, []int{2}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			if _, err := s.Append([]TaskInput{
				{Description: "a"},
				{Description: "b"},
				{Description: "c", DependsOn: []int{1, 2}},
			}); err != nil {
				t.Fatal(err)
			}
			if len(tc.updates) > 0 {
				if _, err := s.Update(tc.updates); err != nil {
					t.Fatal(err)
				}
			}
			if got := eligibleIDs(s); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("eligible = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestUpdate_OmittedDependsOnKeepsDependencies(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.Append([]TaskInput{{Description: "a"}, {Description: "b", DependsOn: []int{1}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update([]TaskUpdate{{ID: 2, Status: TaskInProgress}}); err != nil {
		t.Fatal(err)
	}
	if deps := s.View()[1].DependsOn; !reflect.DeepEqual(deps, []int{1}) {
		t.Fatalf("DependsOn = %v after an update that omitted it, want [1]", deps)
	}
}

func TestUpdate_RejectsDependencyCycleAndKeepsDependencies(t *testing.T) {
	cases := []struct {
		name   string
		inputs []TaskInput
		update TaskUpdate
	}{
		{
			name:   "direct cycle",
			inputs: []TaskInput{{Description: "a"}, {Description: "b", DependsOn: []int{1}}},
			update: TaskUpdate{ID: 1, Status: TaskOpen, DependsOn: &[]int{2}},
		},
		{
			name:   "transitive cycle",
			inputs: []TaskInput{{Description: "a"}, {Description: "b", DependsOn: []int{1}}, {Description: "c", DependsOn: []int{2}}},
			update: TaskUpdate{ID: 1, Status: TaskOpen, DependsOn: &[]int{3}},
		},
		{
			name:   "self dependency",
			inputs: []TaskInput{{Description: "a"}},
			update: TaskUpdate{ID: 1, Status: TaskOpen, DependsOn: &[]int{1}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestStore(t)
			if _, err := s.Append(tc.inputs); err != nil {
				t.Fatal(err)
			}
			before := s.View()
			if _, err := s.Update([]TaskUpdate{tc.update}); err == nil {
				t.Fatal("cycle-forming update: want error")
			}
			if got := s.View(); !reflect.DeepEqual(got, before) {
				t.Fatalf("tasks changed by a refused update\n got: %+v\nwant: %+v", got, before)
			}
		})
	}
}

func TestUpdate_NotesAccumulateAndEmptyNotesAddNothing(t *testing.T) {
	dir := t.TempDir()
	s := newSessionStore(dir, "s")
	if _, err := s.Append([]TaskInput{{Description: "a", Prompt: "do a"}}); err != nil {
		t.Fatal(err)
	}
	for _, u := range []TaskUpdate{
		{ID: 1, Status: TaskInProgress, Notes: "first"},
		{ID: 1, Status: TaskInProgress, Notes: "second"},
		{ID: 1, Status: TaskDone},
	} {
		if _, err := s.Update([]TaskUpdate{u}); err != nil {
			t.Fatal(err)
		}
	}
	got := s.View()[0]
	if !reflect.DeepEqual(got.Notes, []string{"first", "second"}) {
		t.Fatalf("Notes = %v, want [first second]", got.Notes)
	}
	if got.Description != "a" || got.Prompt != "do a" {
		t.Fatalf("status updates changed description or prompt: %+v", got)
	}
}

func TestUpdate_ReasoningEffortReplacesAndOmissionKeepsIt(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.Append([]TaskInput{{Type: TaskTypeImplement, Description: "a", ReasoningEffort: "medium"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update([]TaskUpdate{{ID: 1, Status: TaskInProgress}}); err != nil {
		t.Fatal(err)
	}
	if cur, ok := s.CurrentInProgress(); !ok || cur.ReasoningEffort != "medium" {
		t.Fatalf("effort before escalation = %q, want medium", cur.ReasoningEffort)
	}

	steps := []struct {
		name   string
		update TaskUpdate
		want   string
	}{
		{"escalate", TaskUpdate{ID: 1, Status: TaskInProgress, ReasoningEffort: "high"}, "high"},
		{"omitted keeps it", TaskUpdate{ID: 1, Status: TaskInProgress, Notes: "still working"}, "high"},
		{"store passes unvalidated values through", TaskUpdate{ID: 1, Status: TaskInProgress, ReasoningEffort: "xhigh"}, "xhigh"},
	}
	for _, step := range steps {
		if _, err := s.Update([]TaskUpdate{step.update}); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if got := s.View()[0].ReasoningEffort; got != step.want {
			t.Fatalf("%s: View effort = %q, want %q", step.name, got, step.want)
		}
		if cur, ok := s.CurrentInProgress(); !ok || cur.ReasoningEffort != step.want {
			t.Fatalf("%s: CurrentInProgress effort = %q, want %q", step.name, cur.ReasoningEffort, step.want)
		}
	}
}

func TestPopulateFromTemplates_PersistsEffortAndInsert(t *testing.T) {
	dir := t.TempDir()
	s := newSessionStore(dir, "s")
	err := s.PopulateFromTemplates([]TaskTemplate{
		{Title: "inventory", Prompt: "list files", ReasoningEffort: "low"},
		{Title: "work", Prompt: "implement", Insert: "parent_tasks", ReasoningEffort: "xhigh"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := s.View()
	if got[0].ReasoningEffort != "low" || got[1].ReasoningEffort != "xhigh" || got[1].Insert != "parent_tasks" {
		t.Fatalf("populated tasks lost template fields: %+v", got)
	}
	if reloaded := reloadStore(t, dir, "s").View(); !reflect.DeepEqual(reloaded, got) {
		t.Fatalf("reloaded tasks differ from populated tasks\n got: %+v\nwant: %+v", reloaded, got)
	}
}

func TestHasCycle(t *testing.T) {
	for name, tc := range map[string]struct {
		graph map[int][]int
		want  bool
	}{
		"empty":                    {map[int][]int{}, false},
		"chain":                    {map[int][]int{1: {2}, 2: {3}, 3: nil}, false},
		"diamond shares a target":  {map[int][]int{1: {2, 3}, 2: {3}, 3: {}}, false},
		"self loop":                {map[int][]int{1: {1}}, true},
		"two tasks":                {map[int][]int{1: {2}, 2: {1}}, true},
		"three tasks":              {map[int][]int{1: {2}, 2: {3}, 3: {1}}, true},
		"cycle beside a clean one": {map[int][]int{1: {2}, 2: nil, 3: {4}, 4: {3}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			if got := hasCycle(tc.graph); got != tc.want {
				t.Fatalf("hasCycle(%v) = %v, want %v", tc.graph, got, tc.want)
			}
		})
	}
}

// validateDependencies judges deps against the committed tasks plus the
// pending batch, with the validated task's own entry replaced by deps.
func TestValidateDependencies(t *testing.T) {
	for name, tc := range map[string]struct {
		committed []Task
		pending   []Task
		taskID    int
		deps      []int
		wantErr   bool
	}{
		"no dependencies":                    {taskID: 1},
		"depends on a committed task":        {committed: []Task{{ID: 1}}, taskID: 2, deps: []int{1}},
		"depends on a pending task":          {pending: []Task{{ID: 1}}, taskID: 2, deps: []int{1}},
		"depends on itself":                  {committed: []Task{{ID: 1}}, taskID: 1, deps: []int{1}, wantErr: true},
		"depends on an unknown task":         {committed: []Task{{ID: 1}}, taskID: 2, deps: []int{9}, wantErr: true},
		"closes a cycle through committed":   {committed: []Task{{ID: 1, DependsOn: []int{2}}, {ID: 2}}, taskID: 2, deps: []int{1}, wantErr: true},
		"closes a cycle through pending":     {pending: []Task{{ID: 1, DependsOn: []int{2}}}, taskID: 2, deps: []int{1}, wantErr: true},
		"replaces a committed entry":         {committed: []Task{{ID: 1, DependsOn: []int{2}}, {ID: 2, DependsOn: []int{1}}}, taskID: 1},
		"replaces a pending entry":           {pending: []Task{{ID: 1, DependsOn: []int{2}}, {ID: 2, DependsOn: []int{1}}}, taskID: 1},
		"committed and pending share a task": {committed: []Task{{ID: 1}}, pending: []Task{{ID: 2, DependsOn: []int{1}}}, taskID: 3, deps: []int{1, 2}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestStore(t)
			s.tasks = tc.committed
			err := s.validateDependencies(tc.taskID, tc.deps, tc.pending)
			if (err != nil) != tc.wantErr {
				t.Fatalf("validateDependencies(%d, %v) = %v, want error: %v", tc.taskID, tc.deps, err, tc.wantErr)
			}
		})
	}
}

// A task whose timestamp JSON cannot represent fails the save: the mutation
// reports it and neither memory nor the saved file changes.
func TestTaskStore_UnmarshalableTimestampFailsTheSave(t *testing.T) {
	unrepresentable := time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	s := newSessionStore(dir, "s")
	added, err := s.Append([]TaskInput{{Description: "kept"}})
	if err != nil {
		t.Fatal(err)
	}
	before := s.View()
	saved, err := os.ReadFile(s.path)
	if err != nil {
		t.Fatal(err)
	}

	s.SetClock(func() time.Time { return unrepresentable })
	if _, err := s.Append([]TaskInput{{Description: "lost"}}); err == nil {
		t.Fatal("Append saved a timestamp JSON cannot represent")
	}
	if _, err := s.Update([]TaskUpdate{{ID: added[0].ID, Status: TaskDone}}); err == nil {
		t.Fatal("Update saved a timestamp JSON cannot represent")
	}
	if got := s.View(); !reflect.DeepEqual(got, before) {
		t.Fatalf("tasks after failed saves = %+v, want %+v", got, before)
	}
	if got, err := os.ReadFile(s.path); err != nil || !bytes.Equal(got, saved) {
		t.Fatalf("saved file after failed saves = %q, %v, want it unchanged", got, err)
	}
}

// The apply loop re-checks each update's task even though validation proved it
// present, so a task that vanishes between two updates in one batch is an
// error rather than a silently dropped update. The clock runs once per applied
// update, which lets the test remove the second task after the first applies.
func TestUpdateLocked_TaskVanishingMidBatchIsAnError(t *testing.T) {
	s := newTestStore(t)
	s.tasks = []Task{{ID: 1, Status: TaskOpen}, {ID: 2, Status: TaskOpen}}
	s.nextID = 3
	s.SetClock(func() time.Time {
		s.tasks = s.tasks[:1]
		return time.Unix(1_700_000_100, 0).UTC()
	})

	s.mu.Lock()
	_, err := s.updateLocked([]TaskUpdate{{ID: 1, Status: TaskDone}, {ID: 2, Status: TaskCancelled}})
	s.mu.Unlock()
	if err == nil {
		t.Fatal("updateLocked accepted a task that disappeared during application")
	}
}
