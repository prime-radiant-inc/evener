package task

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// FuzzTaskStore drives the TaskStore CRUD + dependency state machine —
// Append, Update, PopulateFromTemplates, and the read projections (Progress,
// NextEligible, CurrentInProgress) — over an arbitrary program of operations.
// These are the store's real logic seams (auto-ID assignment, dependency
// validation with cycle detection, the single-in_progress invariant, status
// transitions) yet only unit tests touched them; FuzzTaskStoreLoad covers only
// the on-disk decode. The program bytes are interpreted as a sequence of ops
// whose parameters (task counts, dependency IDs, target IDs, statuses) are drawn
// from the same stream, so the fuzzer explores interleavings no fixture covers.
//
// A deterministic, monotonically advancing clock removes wall-clock from every
// oracle.
//
// Oracles checked after every operation (never bare no-panic):
//   - unique IDs and the nextID frontier: every task ID is distinct and strictly
//     below nextID.
//   - single in_progress: at most one task is ever in_progress.
//   - dependencies are closed and acyclic: every DependsOn target exists and the
//     committed graph has no cycle (Append/Update reject otherwise).
//   - Progress agrees with View: total == len(View) and done == #done tasks.
//   - NextEligible is sound: each returned task is open with all deps
//     done/cancelled, and the slice is strictly ID-sorted.
//   - CurrentInProgress agrees with the scan: it reports a task iff one is
//     in_progress, and the reported task is in_progress.
//   - atomicity: a rejected Append or Update changes neither the list in memory
//     nor the bytes on disk.
//   - successful Append count: a successful Append of K items grows the list by
//     exactly K.
//   - persistence: the file reloaded into a fresh store equals the live tasks,
//     and the tasks directory holds the task file and nothing else (no
//     temporary file survives a save).
//
// SAFETY: pure in-memory + a t.TempDir-sandboxed JSON file. No network, no
// subprocess, no writes outside the sandbox.
func FuzzTaskStore(f *testing.F) {
	f.Add([]byte{opAppend, 2, 0, opAppend, 1, 1, 1, opUpdate, 1, 1, 2, opAppend, 1, 0})
	f.Add([]byte{opAppend, 3, 0, opUpdate, 1, 2, 0, opUpdate, 2, 1, 0, opPopulate, 2})
	f.Add([]byte{opPopulate, 3, opUpdate, 1, 2, 0, opAppend, 1, 1, 1})
	f.Add([]byte{opAppend, 1, 0, opAppend, 1, 1, 1, opUpdateDep, 2, 1, 1, opUpdateDep, 1, 1, 2})
	// One batch starts task 1 and then gives task 2 a dependency that does not
	// exist, so the whole batch is rejected.
	f.Add([]byte{opAppend, 1, 0, 0, opUpdateDep, 1, 0, 1, 0, 1, 0, 1, 3})
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, program []byte) {
		dir := t.TempDir()
		s := NewTaskStore(dir, "fuzz")
		var tick int64
		s.SetClock(func() time.Time {
			tick++
			return time.Unix(tick, 0).UTC()
		})

		r := &opReader{b: program}
		const maxOps = 96
		created := 0 // number of tasks ever created → upper bound on assigned IDs

		for ops := 0; ops < maxOps && r.more(); ops++ {
			op := r.next() % opCount
			switch op {
			case opAppend:
				inputs := r.taskInputs(created)
				listBefore, diskBefore := s.View(), readFileBytes(s.path)
				added, err := s.Append(inputs)
				if err != nil {
					assertUnchanged(t, s, listBefore, diskBefore, "Append")
					break
				}
				if len(added) != len(inputs) {
					t.Fatalf("Append returned %d tasks for %d inputs", len(added), len(inputs))
				}
				created += len(added)
			case opUpdate, opUpdateDep:
				if created == 0 {
					break
				}
				updates := r.taskUpdates(created, op == opUpdateDep)
				listBefore, diskBefore := s.View(), readFileBytes(s.path)
				if _, err := s.Update(updates); err != nil {
					assertUnchanged(t, s, listBefore, diskBefore, "Update")
				}
			case opPopulate:
				n := int(r.next()%4) + 1
				tmpls := make([]TaskTemplate, n)
				for i := range tmpls {
					tmpls[i] = TaskTemplate{Title: "t", Prompt: "p"}
				}
				if err := s.PopulateFromTemplates(tmpls, nil); err != nil {
					t.Fatalf("PopulateFromTemplates: %v", err)
				}
				if v := s.View(); len(v) > created {
					created = len(v)
				}
			}

			checkTaskInvariants(t, s)
		}

		// The persisted state must itself satisfy the structural invariants when
		// reloaded into a fresh store (Load round-trip soundness), and must equal
		// the live state the store holds.
		reloaded := NewTaskStore(dir, "fuzz")
		reloaded.path = s.path
		if err := reloaded.Load(); err != nil {
			t.Fatalf("reload of persisted tasks failed: %v", err)
		}
		checkTaskInvariants(t, reloaded)
		if live, got := normalizeTaskTimes(s.View()), normalizeTaskTimes(reloaded.View()); !reflect.DeepEqual(live, got) {
			t.Fatalf("reloaded tasks differ from the live tasks:\n live %+v\n got  %+v", live, got)
		}
		requireOnlyTaskFile(t, s.path)
	})
}

// Operation selectors. opUpdateDep is a variant of opUpdate that also rewrites
// the target task's dependency list, exercising validateDependencies via Update.
const (
	opAppend uint8 = iota
	opUpdate
	opUpdateDep
	opPopulate
	opCount
)

// opReader consumes the fuzz program byte by byte, mapping bytes to operations
// and their parameters. Past the end of the buffer it yields zeros so a short
// program still terminates cleanly.
type opReader struct {
	b []byte
	i int
}

func (r *opReader) more() bool { return r.i < len(r.b) }

func (r *opReader) next() uint8 {
	if r.i < len(r.b) {
		v := r.b[r.i]
		r.i++
		return v
	}
	return 0
}

// taskInputs builds 1..4 TaskInputs. Dependency targets are drawn from the IDs
// that already exist (1..created) plus, for some entries, IDs within the same
// batch — exercising both the known-target and the cycle/unknown rejection paths.
func (r *opReader) taskInputs(created int) []TaskInput {
	n := int(r.next()%4) + 1
	inputs := make([]TaskInput, n)
	for i := range inputs {
		ti := TaskInput{Description: "d", Prompt: "p"}
		ndeps := int(r.next() % 3)
		hi := created + n // allow same-batch and out-of-range references
		for d := 0; d < ndeps && hi > 0; d++ {
			ti.DependsOn = append(ti.DependsOn, int(r.next())%(hi+1))
		}
		inputs[i] = ti
	}
	return inputs
}

// taskUpdates builds 1..3 TaskUpdates targeting existing IDs (and occasionally
// out-of-range IDs to reach the unknown-ID rejection). When withDeps is set,
// updates carry a fresh DependsOn list to drive validateDependencies.
func (r *opReader) taskUpdates(created int, withDeps bool) []TaskUpdate {
	n := int(r.next()%3) + 1
	updates := make([]TaskUpdate, n)
	statuses := []TaskStatus{TaskOpen, TaskInProgress, TaskDone, TaskCancelled, "bogus"}
	for i := range updates {
		u := TaskUpdate{
			ID:     int(r.next())%(created+1) + 1,
			Status: statuses[int(r.next())%len(statuses)],
		}
		if withDeps {
			ndeps := int(r.next() % 3)
			deps := []int{}
			for range ndeps {
				deps = append(deps, int(r.next())%(created+2))
			}
			u.DependsOn = &deps
		}
		updates[i] = u
	}
	return updates
}

// checkTaskInvariants asserts every structural guarantee the store promises over
// its committed (in-memory) state.
func checkTaskInvariants(t *testing.T, s *TaskStore) {
	t.Helper()
	view := s.View()

	ids := make(map[int]bool, len(view))
	status := make(map[int]TaskStatus, len(view))
	inProgress := 0
	doneCount := 0
	cancelledCount := 0
	for _, tk := range view {
		if ids[tk.ID] {
			t.Fatalf("duplicate task ID %d", tk.ID)
		}
		ids[tk.ID] = true
		status[tk.ID] = tk.Status
		if s.nextID <= tk.ID {
			t.Fatalf("nextID %d not greater than task ID %d", s.nextID, tk.ID)
		}
		switch tk.Status {
		case TaskInProgress:
			inProgress++
		case TaskDone:
			doneCount++
		case TaskCancelled:
			cancelledCount++
		}
	}
	if inProgress > 1 {
		t.Fatalf("single-in_progress invariant violated: %d tasks in_progress", inProgress)
	}

	// Dependencies are closed (every target exists) and the graph is acyclic.
	adj := make(map[int][]int, len(view))
	for _, tk := range view {
		for _, dep := range tk.DependsOn {
			if !ids[dep] {
				t.Fatalf("task %d depends on unknown task %d in committed state", tk.ID, dep)
			}
		}
		adj[tk.ID] = tk.DependsOn
	}
	if hasCycle(adj) {
		t.Fatalf("committed dependency graph contains a cycle")
	}

	// Progress preserves its legacy fields; Summary mirrors all outcomes.
	total, done := s.Progress()
	if total != len(view) {
		t.Fatalf("Progress total=%d, want %d", total, len(view))
	}
	if done != doneCount {
		t.Fatalf("Progress done=%d, want %d", done, doneCount)
	}
	summary := s.Summary()
	if summary.Cancelled != cancelledCount {
		t.Fatalf("Summary cancelled=%d, want %d", summary.Cancelled, cancelledCount)
	}
	if summary.Remaining != len(view)-doneCount-cancelledCount {
		t.Fatalf("Summary remaining=%d, want %d", summary.Remaining, len(view)-doneCount-cancelledCount)
	}

	// NextEligible: open tasks with satisfied deps, strictly ID-sorted.
	prev := 0
	for _, tk := range s.NextEligible() {
		if tk.Status != TaskOpen {
			t.Fatalf("NextEligible returned non-open task %d (%s)", tk.ID, tk.Status)
		}
		for _, dep := range tk.DependsOn {
			if st := status[dep]; st != TaskDone && st != TaskCancelled {
				t.Fatalf("NextEligible task %d has unsatisfied dep %d (%s)", tk.ID, dep, st)
			}
		}
		if tk.ID <= prev {
			t.Fatalf("NextEligible not strictly ID-sorted: %d after %d", tk.ID, prev)
		}
		prev = tk.ID
	}

	// CurrentInProgress agrees with the scan.
	cur, ok := s.CurrentInProgress()
	if ok != (inProgress > 0) {
		t.Fatalf("CurrentInProgress ok=%v but %d tasks in_progress", ok, inProgress)
	}
	if ok && cur.Status != TaskInProgress {
		t.Fatalf("CurrentInProgress returned %s task", cur.Status)
	}
}

// requireOnlyTaskFile fails if the task file's directory holds anything but the
// task file itself, such as a temporary file a save left behind. A store that
// never saved has no directory.
func requireOnlyTaskFile(t *testing.T, path string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(path))
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		t.Fatalf("read the tasks directory: %v", err)
	}
	for _, entry := range entries {
		if entry.Name() != filepath.Base(path) {
			t.Fatalf("tasks directory holds %q beside the task file", entry.Name())
		}
	}
}

func readFileBytes(path string) []byte {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return data
}

func assertUnchanged(t *testing.T, s *TaskStore, list []Task, disk []byte, op string) {
	t.Helper()
	if after := s.View(); !reflect.DeepEqual(after, list) {
		t.Fatalf("%s returned an error but changed the task list:\n got %+v\nwant %+v", op, after, list)
	}
	if !bytes.Equal(readFileBytes(s.path), disk) {
		t.Fatalf("%s returned an error but mutated the on-disk task file", op)
	}
}
