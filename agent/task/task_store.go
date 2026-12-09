package task

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

var nextPublicationEpoch atomic.Uint64

// ErrTaskStoreUnavailable identifies a store whose last Load failed. A failed
// load is not an empty authoritative list: callers must repair the file
// externally and successfully Load it before mutating the store again.
var ErrTaskStoreUnavailable = errors.New("task store unavailable after load failure")

// TaskTemplate defines a default task in an agent's workflow. When a session
// starts from such an agent, its templates seed the initial task list.
type TaskTemplate struct {
	Title           string `json:"title"`                      // becomes the Task description
	Prompt          string `json:"prompt"`                     // instruction for the task
	ReasoningEffort string `json:"reasoning_effort,omitempty"` // per-task reasoning effort override
	Type            string `json:"type,omitempty"`             // TaskType string; empty defaults to "implement"
	Insert          string `json:"insert,omitempty"`           // expansion marker, e.g. "parent_tasks"
}

// Task and its enums share the persisted and AppWire representation. Aliases
// preserve the task-store API without maintaining a second serialization shape.
type Task = appwire.Task

// TaskStatus is the shared lifecycle state of a task.
type TaskStatus = appwire.TaskStatus

// TaskType is the shared classification of task work.
type TaskType = appwire.TaskType

// Task status and type constants retain the task-store API names.
const (
	TaskOpen          = appwire.TaskOpen
	TaskInProgress    = appwire.TaskInProgress
	TaskDone          = appwire.TaskDone
	TaskCancelled     = appwire.TaskCancelled
	TaskTypeResearch  = appwire.TaskTypeResearch
	TaskTypeImplement = appwire.TaskTypeImplement
	TaskTypeVerify    = appwire.TaskTypeVerify
	TaskTypeFix       = appwire.TaskTypeFix
)

// TaskInput is the data needed to create a new task.
type TaskInput struct {
	Type            TaskType `json:"type"`                       // classification of the work
	Description     string   `json:"description"`                // short human-readable summary
	Prompt          string   `json:"prompt"`                     // full instruction for the task
	DependsOn       []int    `json:"depends_on,omitempty"`       // IDs of prerequisite tasks
	ReasoningEffort string   `json:"reasoning_effort,omitempty"` // per-task reasoning effort override
}

// TaskUpdate is a change for an existing task.
// Status empty means no status change; a non-empty value must be one of the
// four statuses. The tool schema has always documented status as optional,
// so notes/deps/effort-only updates are legal.
// DependsOn nil means no change; &[]int{} clears the dependency list. The
// task_list tool decodes [] and null as nil and [0] as &[]int{}.
// ReasoningEffort empty means no change; a non-empty value replaces it.
type TaskUpdate struct {
	ID              int        `json:"id"`                         // identifies the task to update
	Status          TaskStatus `json:"status"`                     // the new status to apply
	Notes           string     `json:"notes,omitempty"`            // a progress note to append (not replace)
	DependsOn       *[]int     `json:"depends_on,omitempty"`       // nil: no change; &[]int{}: clear
	ReasoningEffort string     `json:"reasoning_effort,omitempty"` // empty: no change; non-empty: replace
}

// TaskUpdateSnapshot is the atomic before-and-after view of one validated
// update batch. Both slices are copies captured while the store lock is held;
// callers can classify the mutation without a race between View and Update.
type TaskUpdateSnapshot struct {
	Before []Task
	After  []Task
	// Settled reports which task IDs this batch transitioned into a
	// terminal status. It is recorded where the store mints CompletedAt -
	// the same per-update prev != u.Status rule - so the marker and the
	// stamp cannot disagree: a round-trip batch that re-settles a task
	// restamps AND reports it, a reassertion does neither, and a batch that
	// settles a task and then reopens it nets to neither.
	Settled map[int]bool
}

// ListSummary is the transport-neutral outcome and current-work view of a task
// list. Done and Cancelled are distinct terminal outcomes; Remaining includes
// open and in-progress tasks. Current is an owned copy and may be mutated
// independently of the input.
type ListSummary struct {
	Total     int
	Done      int
	Cancelled int
	Remaining int
	Current   *Task
}

// ProgressText is the shared human-readable outcome contract for task clients.
func (s ListSummary) ProgressText() string {
	return fmt.Sprintf("%d done, %d cancelled, %d remaining (%d total)", s.Done, s.Cancelled, s.Remaining, s.Total)
}

// AllDone reports whether every non-empty task list member finished normally.
func (s ListSummary) AllDone() bool {
	return s.Total > 0 && s.Done == s.Total
}

// NoActionableTasks reports whether every task has a terminal outcome.
func (s ListSummary) NoActionableTasks() bool {
	return s.Remaining == 0
}

// Summarize derives distinct task outcomes and the first in-progress task from
// one list snapshot.
func Summarize(tasks []Task) ListSummary {
	summary := ListSummary{Total: len(tasks)}
	for i := range tasks {
		switch tasks[i].Status {
		case TaskDone:
			summary.Done++
		case TaskCancelled:
			summary.Cancelled++
		}
		if summary.Current == nil && tasks[i].Status == TaskInProgress {
			current := cloneTasks(tasks[i : i+1])[0]
			summary.Current = &current
		}
	}
	summary.Remaining = summary.Total - summary.Done - summary.Cancelled
	return summary
}

func cloneTime(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

// cloneInts copies an int slice. Both a nil input and an empty input yield
// nil, so an empty non-nil caller slice is normalized to nil (which the
// omitempty JSON tag and len-based checks treat identically to empty). It is
// the shared clone the task store uses for DependsOn, both when copying
// store-owned state out and when retaining a caller's input.
func cloneInts(values []int) []int {
	return append([]int(nil), values...)
}

func cloneTasks(tasks []Task) []Task {
	if tasks == nil {
		return nil
	}
	cloned := make([]Task, len(tasks))
	copy(cloned, tasks)
	for i := range cloned {
		if tasks[i].DependsOn != nil {
			cloned[i].DependsOn = cloneInts(tasks[i].DependsOn)
		}
		if tasks[i].Notes != nil {
			cloned[i].Notes = append([]string(nil), tasks[i].Notes...)
		}
		cloned[i].CreatedAt = cloneTime(tasks[i].CreatedAt)
		cloned[i].UpdatedAt = cloneTime(tasks[i].UpdatedAt)
		cloned[i].CompletedAt = cloneTime(tasks[i].CompletedAt)
	}
	return cloned
}

// taskFileWriter is one task file's writer serialization point. Every
// TaskStore that mutates that file joins it, so the whole load-modify-save
// cycle is one critical section across store instances. generation advances on
// each successful save; a store whose last load or save saw an older value
// refreshes from disk before staging its next mutation.
//
// This mutex covers one process. lock, the outer layer, also takes the file's
// cross-process advisory lock; see lockTaskStoreCrossProcess for the lock file
// convention, its stale-lock recovery, and the joiner contract every other
// writer of the file is bound by.
type taskFileWriter struct {
	mu         sync.Mutex
	generation uint64
	// releaseOS releases the cross-process lock taken by lock. It is set only
	// while mu is held and cleared by unlock.
	releaseOS func()
}

// taskFileWriters is the process-wide registry of task-file writer seams. The
// key is the cleaned store path, so every store instance in this process over
// the same file (the native session, an ACP surface call, a hub handler that
// runs here) joins the same seam. A writer in another process joins the same
// file through the cross-process lock lock takes, not through this registry.
var taskFileWriters sync.Map // map[string]*taskFileWriter

func taskFileWriterFor(path string) *taskFileWriter {
	writer, _ := taskFileWriters.LoadOrStore(filepath.Clean(path), &taskFileWriter{})
	return writer.(*taskFileWriter)
}

// lock joins the file's writer seam for one whole load-modify-save cycle: it
// takes the cross-process advisory lock for path first, then the in-process
// mutex, so the flock is the outer layer over the same-process serialization.
// Callers must release it with unlock.
func (w *taskFileWriter) lock(fs afero.Fs, path string) error {
	release, err := lockTaskStoreCrossProcess(fs, path)
	if err != nil {
		return err
	}
	w.mu.Lock()
	w.releaseOS = release
	return nil
}

// unlock releases both layers taken by lock.
func (w *taskFileWriter) unlock() {
	w.releaseOS()
	w.releaseOS = nil
	w.mu.Unlock()
}

// TaskStore manages a persistent list of tasks stored as JSON.
type TaskStore struct {
	mu                    sync.Mutex
	mutationPublicationMu sync.Mutex
	publicationEpoch      uint64
	publicationRevision   uint64
	tasks                 []Task
	nextID                int
	path                  string
	now                   func() time.Time
	fs                    afero.Fs
	loadErr               error
	// fileGeneration is the writer generation this store's loaded state came
	// from. A different value means another writer in this process saved since,
	// so the store must refresh before it stages a mutation. known is false
	// until the store has loaded or saved at all; an unloaded store keeps its
	// historical stage-from-memory behavior.
	fileGeneration      uint64
	fileGenerationKnown bool
	// fileStamp is the task file's own identity this store's loaded or saved
	// state came from. The writer generation only sees saves this process
	// made: a writer in another process saves through its own instance, so the
	// file can change without the generation moving. The stamp is what
	// notices. It is compared only while the cross-process file lock is held,
	// so the stat is stable.
	fileStamp      taskFileStamp
	fileStampKnown bool
}

// taskFileStamp identifies one saved generation of the task file by the
// filesystem's own view of it. The inode dimension is what makes the identity
// complete: an atomic replace installs a new inode, so every save through the
// temp-and-rename path is a new identity even when a rewrite leaves the size
// and modification time unchanged.
type taskFileStamp struct {
	modTime time.Time
	size    int64
	exists  bool
	inode   string
}

// fileInodeIdentity names the file's inode across every dimension a
// same-size, same-clock-tick rewrite can leave unchanged: the device, the
// inode number, and the inode's change time. A FileInfo whose system data is
// not a struct (in-memory test filesystems) reports "", and the stamp falls
// back to modtime and size.
func fileInodeIdentity(info os.FileInfo) string {
	if info == nil || info.Sys() == nil {
		return ""
	}
	value := reflect.Indirect(reflect.ValueOf(info.Sys()))
	if !value.IsValid() || value.Kind() != reflect.Struct {
		return ""
	}
	var parts []string
	for _, name := range []string{"Dev", "Ino"} {
		if field := value.FieldByName(name); field.IsValid() && field.CanInterface() {
			parts = append(parts, fmt.Sprintf("%s=%v", name, field.Interface()))
		}
	}
	for _, name := range []string{"Ctim", "Ctimespec", "Ctime"} {
		if field := value.FieldByName(name); field.IsValid() && field.CanInterface() {
			parts = append(parts, fmt.Sprintf("%s=%v", name, field.Interface()))
			break
		}
	}
	return strings.Join(parts, " ")
}

// beforeMutationPublicationWaitHook, when non-nil, runs when MutateAndPublish
// finds the publication serializer contended, before blocking on it. It is a
// deterministic contention seam for the shared-producer ordering test;
// production never assigns it. It is one unsynchronized package variable, so
// a test that installs it must not run in parallel and must join its
// goroutines before its cleanup resets the hook.
var beforeMutationPublicationWaitHook func()

// NewTaskStore creates a TaskStore that persists to <stateDir>/tasks/<sessionID>.json.
// Each session (parent or subagent) gets its own task file, ensuring isolation.
func NewTaskStore(stateDir, sessionID string) *TaskStore {
	return &TaskStore{
		publicationEpoch: nextPublicationEpoch.Add(1),
		nextID:           1,
		path:             filepath.Join(stateDir, "tasks", sessionID+".json"),
		now:              time.Now,
		fs:               afero.NewOsFs(),
	}
}

// MutateAndPublish serializes one logical mutation through publication of the
// resulting state. The serializer belongs to the store so sessions sharing one
// TaskStore also share publication order. epoch identifies this process-local
// TaskStore incarnation; revision is monotonic within it. Both are internal
// routing metadata, and failed publications may leave safe revision gaps. The
// store's data mutex remains scoped to individual data operations inside fn and
// is never held by this method.
func (s *TaskStore) MutateAndPublish(fn func(epoch, revision uint64) error) error {
	if !s.mutationPublicationMu.TryLock() {
		if beforeMutationPublicationWaitHook != nil {
			beforeMutationPublicationWaitHook()
		}
		s.mutationPublicationMu.Lock()
	}
	defer s.mutationPublicationMu.Unlock()
	s.publicationRevision++
	return fn(s.publicationEpoch, s.publicationRevision)
}

// PublicationCursor returns this store incarnation's publication epoch and the
// newest revision it has published. A producer outside the session (a resumed
// root seeding its event-routing cursor) reads it so later MutateAndPublish
// events from this same shared store carry a cursor the consumer accepts. The
// values are process-local routing metadata, not durable state.
func (s *TaskStore) PublicationCursor() (epoch, revision uint64) {
	s.mutationPublicationMu.Lock()
	defer s.mutationPublicationMu.Unlock()
	return s.publicationEpoch, s.publicationRevision
}

// SetClock overrides the store's time source. Used by tests for deterministic
// timestamps; returns the store for call chaining.
func (s *TaskStore) SetClock(now func() time.Time) *TaskStore {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = now
	return s
}

// SetFs overrides the store's filesystem. Production defaults to afero.NewOsFs()
// (identical to direct os calls); tests and fuzzers inject an in-memory or
// sandboxed filesystem. Returns the store for call chaining.
func (s *TaskStore) SetFs(fs afero.Fs) *TaskStore {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fs = fs
	return s
}

// stamp returns a pointer to the current store time.
func (s *TaskStore) stamp() *time.Time {
	t := s.now()
	return &t
}

// Load reads the task list from disk. If the file does not exist, the store starts empty.
func (s *TaskStore) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	writer := taskFileWriterFor(s.path)
	writer.mu.Lock()
	defer writer.mu.Unlock()
	return s.loadLocked(writer)
}

// loadLocked reads the task file and adopts its writer generation. Callers
// must hold s.mu and the file writer seam, so the bytes and generation describe
// the same save.
func (s *TaskStore) loadLocked(writer *taskFileWriter) error {
	// Adopt the file's identity before reading it, so the stamp names the
	// bytes this load produced. A save that lands between the stat and the
	// read leaves a stamp that no longer names the file, which the next
	// mutation treats as changed and reloads again — the safe direction.
	stamp, statOK := s.statFileStamp()
	s.fileStamp, s.fileStampKnown = stamp, statOK
	data, err := afero.ReadFile(s.fs, s.path)
	if os.IsNotExist(err) {
		s.tasks = nil
		s.nextID = 1
		s.loadErr = nil
		s.fileGeneration = writer.generation
		s.fileGenerationKnown = true
		return nil
	}
	if err != nil {
		s.loadErr = fmt.Errorf("read tasks: %w", err)
		return s.loadErr
	}

	var tasks []Task
	if err := json.Unmarshal(data, &tasks); err != nil {
		s.loadErr = fmt.Errorf("unmarshal tasks: %w", err)
		return s.loadErr
	}
	// Persisted task files predate task-list effort validation and may contain
	// an unsupported override. Normalize each task before publishing the loaded
	// slice so a stale value cannot become a provider request after restore. The
	// empty value is the existing inherit representation; keep all other task
	// fields untouched. Load still assigns only after unmarshalling and
	// normalization, so malformed input cannot partially replace the store.
	for i := range tasks {
		effort := llm.NormalizeReasoningEffort(tasks[i].ReasoningEffort)
		if err := llm.ValidateReasoningEffort(effort); err != nil {
			effort = ""
		}
		tasks[i].ReasoningEffort = effort
	}
	s.tasks = tasks
	s.loadErr = nil
	s.fileGeneration = writer.generation
	s.fileGenerationKnown = true
	// Set nextID to max existing ID + 1.
	maxID := 0
	for _, t := range tasks {
		if t.ID > maxID {
			maxID = t.ID
		}
	}
	s.nextID = maxID + 1
	return nil
}

// LoadError reports the unavailable fence left by a failed Load, if any.
func (s *TaskStore) LoadError() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadErrorLocked()
}

func (s *TaskStore) loadErrorLocked() error {
	if s.loadErr == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrTaskStoreUnavailable, s.loadErr)
}

func (s *TaskStore) ensureAvailableLocked() error {
	return s.loadErrorLocked()
}

// statFileStamp reads the task file's current identity. A file that does not
// exist reports a known-absent stamp; any other unreadable stat reports
// not-ok, which callers treat as carrying no freshness evidence.
func (s *TaskStore) statFileStamp() (taskFileStamp, bool) {
	info, err := s.fs.Stat(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return taskFileStamp{}, true
		}
		return taskFileStamp{}, false
	}
	return taskFileStamp{modTime: info.ModTime(), size: info.Size(), exists: true, inode: fileInodeIdentity(info)}, true
}

// beginMutationLocked joins the file-level writer seam and refreshes the store
// from disk when the file changed since this store last loaded or saved. The
// seam stays held until the caller saves, so load-modify-save is one
// critical section across every store instance over the file, and the
// cross-process lock inside writer.lock extends that section to writers in
// other processes. Callers must hold s.mu and must release the returned writer
// with writer.unlock.
func (s *TaskStore) beginMutationLocked() (*taskFileWriter, error) {
	writer := taskFileWriterFor(s.path)
	if err := writer.lock(s.fs, s.path); err != nil {
		return nil, fmt.Errorf("lock task store: %w", err)
	}
	if !s.fileGenerationKnown && !s.fileStampKnown {
		// An unloaded store keeps its historical stage-from-memory behavior;
		// adopt the writer's generation without a read.
		s.fileGeneration = writer.generation
		s.fileGenerationKnown = true
		return writer, nil
	}
	// Both freshness signals are read under the file lock: the in-process
	// writer generation for saves this process made, and the file's own
	// identity for saves a writer in another process made through its own
	// instance. Any change reloads before the mutation stages.
	stamp, statOK := s.statFileStamp()
	if statOK {
		if s.fileStampKnown && stamp == s.fileStamp && s.fileGeneration == writer.generation {
			return writer, nil
		}
	} else if s.fileGeneration == writer.generation {
		// The stat itself could not be read (an absent file reports a
		// known-absent stamp, not this), so it carries no freshness evidence
		// either way and the in-process generation is the only signal left.
		return writer, nil
	}
	if err := s.loadLocked(writer); err != nil {
		writer.unlock()
		return nil, err
	}
	return writer, nil
}

// commitSavedLocked advances the shared writer generation after a successful
// save, so other store instances refresh before their next mutation. The
// saved file's identity is adopted with it, so this store's own save is not
// mistaken for a cross-process change on the next mutation. Callers must
// hold s.mu and the returned writer.
func (s *TaskStore) commitSavedLocked(writer *taskFileWriter) {
	writer.generation++
	s.fileGeneration = writer.generation
	s.fileGenerationKnown = true
	stamp, statOK := s.statFileStamp()
	s.fileStamp, s.fileStampKnown = stamp, statOK
}

// save writes the task list to disk atomically.
func (s *TaskStore) save() error {
	return s.saveTasks(s.tasks)
}

// saveTasks writes a supplied task snapshot atomically without changing the
// in-memory store. It lets a combined mutation persist its fully validated
// staged state before committing that state under the data lock.
func (s *TaskStore) saveTasks(tasks []Task) error {
	dir := filepath.Dir(s.path)
	if err := s.fs.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create tasks dir: %w", err)
	}

	data, err := json.MarshalIndent(tasks, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal tasks: %w", err)
	}

	tmp := s.path + ".tmp"
	if err := afero.WriteFile(s.fs, tmp, data, 0o644); err != nil {
		return fmt.Errorf("write temp: %w", err)
	}
	if err := s.fs.Rename(tmp, s.path); err != nil {
		_ = s.fs.Remove(tmp)
		return fmt.Errorf("rename: %w", err)
	}
	return nil
}

// cloneTasksForReturn returns a deep, non-nil copy of a store-owned task list.
// View and ViewWithError have always returned an empty (never nil) slice for an
// empty store — the hub's absent-task-file path depends on it marshaling `[]`
// rather than `null` — while cloneTasks returns nil for a nil slice, so
// normalize the two read paths here.
func cloneTasksForReturn(tasks []Task) []Task {
	if cloned := cloneTasks(tasks); cloned != nil {
		return cloned
	}
	return []Task{}
}

// View returns a copy of all tasks.
func (s *TaskStore) View() []Task {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneTasksForReturn(s.tasks)
}

// ViewWithError returns one coherent copy of the tasks and their availability
// status. The same store lock covers both values so a concurrent Load cannot
// make the snapshot and error describe different states.
func (s *TaskStore) ViewWithError() ([]Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneTasksForReturn(s.tasks), s.loadErrorLocked()
}

// validateDependencies checks that all IDs in deps exist (in s.tasks or pending)
// and that adding them does not create a cycle in the dependency graph.
// taskID is the task being created or modified.
// pending holds tasks being appended in the same batch (not yet in s.tasks).
func (s *TaskStore) validateDependencies(taskID int, deps []int, pending []Task) error {
	// Build known ID set from existing tasks + pending.
	known := make(map[int]bool, len(s.tasks)+len(pending))
	for _, t := range s.tasks {
		known[t.ID] = true
	}
	for _, t := range pending {
		known[t.ID] = true
	}

	for _, dep := range deps {
		if dep == taskID {
			return fmt.Errorf("task %d cannot depend on itself", taskID)
		}
		if !known[dep] {
			return fmt.Errorf("task %d depends on unknown task %d", taskID, dep)
		}
	}

	// Build adjacency map for cycle detection.
	// Include all existing tasks, all pending tasks, and the task being validated.
	adj := make(map[int][]int)
	for _, t := range s.tasks {
		if t.ID == taskID {
			// Will be replaced by the new deps below.
			continue
		}
		adj[t.ID] = t.DependsOn
	}
	for _, t := range pending {
		if t.ID == taskID {
			continue
		}
		adj[t.ID] = t.DependsOn
	}
	adj[taskID] = deps

	if hasCycle(adj) {
		return fmt.Errorf("task %d would create a dependency cycle", taskID)
	}
	return nil
}

// hasCycle returns true if the directed graph contains a cycle (DFS with white/gray/black coloring).
func hasCycle(adj map[int][]int) bool {
	// 0 = white (unvisited), 1 = gray (in stack), 2 = black (done)
	color := make(map[int]int, len(adj))

	var dfs func(node int) bool
	dfs = func(node int) bool {
		color[node] = 1 // gray
		for _, neighbor := range adj[node] {
			if color[neighbor] == 1 {
				return true // back edge → cycle
			}
			if color[neighbor] == 0 {
				if dfs(neighbor) {
					return true
				}
			}
		}
		color[node] = 2 // black
		return false
	}

	for node := range adj {
		if color[node] == 0 {
			if dfs(node) {
				return true
			}
		}
	}
	return false
}

// stagedLocked returns a mutation-local copy of s. Callers must hold s.mu.
func (s *TaskStore) stagedLocked() *TaskStore {
	return &TaskStore{
		tasks:  cloneTasks(s.tasks),
		nextID: s.nextID,
		now:    s.now,
		fs:     s.fs,
		path:   s.path,
	}
}

// Append adds new tasks with auto-assigned IDs and status=open. Returns the created tasks.
func (s *TaskStore) Append(items []TaskInput) ([]Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	writer, err := s.beginMutationLocked()
	if err != nil {
		return nil, err
	}
	defer writer.unlock()
	if err := s.ensureAvailableLocked(); err != nil {
		return nil, err
	}
	staged := s.stagedLocked()
	added, err := staged.appendLocked(items)
	if err != nil {
		return nil, err
	}
	if err := s.saveTasks(staged.tasks); err != nil {
		return added, fmt.Errorf("save: %w", err)
	}
	s.tasks = staged.tasks
	s.nextID = staged.nextID
	s.commitSavedLocked(writer)
	return cloneTasks(added), nil
}

// appendLocked adds tasks to s.tasks but does not save. Callers must hold s.mu.
func (s *TaskStore) appendLocked(items []TaskInput) ([]Task, error) {
	savedNextID := s.nextID

	// Build all tasks first without committing to s.tasks.
	var added []Task
	for _, item := range items {
		taskType := item.Type
		if taskType == "" {
			taskType = TaskTypeImplement // default to implement
		}
		ts := s.stamp()
		t := Task{
			ID:              s.nextID,
			Type:            taskType,
			Description:     item.Description,
			Prompt:          item.Prompt,
			Status:          TaskOpen,
			DependsOn:       cloneInts(item.DependsOn),
			ReasoningEffort: item.ReasoningEffort,
			CreatedAt:       ts,
			UpdatedAt:       ts,
		}
		s.nextID++
		added = append(added, t)
	}

	// Validate all dependency constraints before committing.
	for _, t := range added {
		if len(t.DependsOn) == 0 {
			continue
		}
		// pending = the other tasks in this batch (not the task itself).
		var pending []Task
		for _, p := range added {
			if p.ID != t.ID {
				pending = append(pending, p)
			}
		}
		if err := s.validateDependencies(t.ID, t.DependsOn, pending); err != nil {
			s.nextID = savedNextID
			return nil, err
		}
	}

	s.tasks = append(s.tasks, added...)
	return added, nil
}

// Summary returns a rich outcome snapshot from one locked task-store view.
func (s *TaskStore) Summary() ListSummary {
	s.mu.Lock()
	defer s.mu.Unlock()
	return Summarize(s.tasks)
}

// Progress returns (total tasks, completed tasks) for compatibility with its
// original public contract. Call Summary for distinct cancelled and remaining
// counts.
func (s *TaskStore) Progress() (total, done int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	summary := Summarize(s.tasks)
	return summary.Total, summary.Done
}

// NextEligible returns open tasks whose dependencies are all satisfied
// (done or cancelled), sorted by ID (insertion order).
func (s *TaskStore) NextEligible() []Task {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Build status lookup.
	status := make(map[int]TaskStatus, len(s.tasks))
	for _, t := range s.tasks {
		status[t.ID] = t.Status
	}

	var result []Task
	for _, t := range s.tasks {
		if t.Status != TaskOpen {
			continue
		}
		satisfied := true
		for _, dep := range t.DependsOn {
			st := status[dep]
			if st != TaskDone && st != TaskCancelled {
				satisfied = false
				break
			}
		}
		if satisfied {
			result = append(result, t)
		}
	}
	return cloneTasks(result)
}

// CurrentInProgress returns the first task with status in_progress, if any.
func (s *TaskStore) CurrentInProgress() (Task, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.currentInProgressLocked()
}

// currentInProgressLocked returns the first task with status in_progress, if
// any. Callers must hold s.mu.
func (s *TaskStore) currentInProgressLocked() (Task, bool) {
	summary := Summarize(s.tasks)
	if summary.Current != nil {
		return *summary.Current, true
	}
	return Task{}, false
}

// ExpandParentTasks merges a parent's task list into a role's task templates:
// the items replace the role's parent_tasks placeholder when it has one and
// follow the role's own tasks otherwise. With no parent tasks the templates
// come back unchanged, so a placeholder that carries its own prompt stays a
// task.
func ExpandParentTasks(templates, parentTasks []TaskTemplate) []TaskTemplate {
	if len(parentTasks) == 0 {
		return append([]TaskTemplate(nil), templates...)
	}
	var out []TaskTemplate
	replaced := false
	for _, tt := range templates {
		if tt.Insert == "parent_tasks" {
			out = append(out, parentTasks...)
			replaced = true
		} else {
			out = append(out, tt)
		}
	}
	if !replaced {
		out = append(out, parentTasks...)
	}
	return out
}

// PopulateFromTemplates initializes the task store from agent definition templates.
// Parent tasks are merged in by ExpandParentTasks.
// The first task is auto-started (set to in_progress).
// No-op if the store already has tasks.
func (s *TaskStore) PopulateFromTemplates(templates []TaskTemplate, parentTasks []TaskTemplate) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	writer, err := s.beginMutationLocked()
	if err != nil {
		return err
	}
	defer writer.unlock()

	if err := s.ensureAvailableLocked(); err != nil {
		return err
	}
	if len(s.tasks) > 0 {
		return nil // already populated
	}
	staged := s.stagedLocked()

	effective := ExpandParentTasks(templates, parentTasks)

	// Convert templates to tasks.
	for _, tt := range effective {
		taskType := TaskType(tt.Type)
		if taskType == "" {
			taskType = TaskTypeImplement
		}
		ts := staged.stamp()
		t := Task{
			ID:              staged.nextID,
			Type:            taskType,
			Description:     tt.Title,
			Prompt:          tt.Prompt,
			Status:          TaskOpen,
			ReasoningEffort: tt.ReasoningEffort,
			Insert:          tt.Insert,
			CreatedAt:       ts,
			UpdatedAt:       ts,
		}
		staged.nextID++
		staged.tasks = append(staged.tasks, t)
	}

	// Auto-start the first task.
	if len(staged.tasks) > 0 {
		staged.tasks[0].Status = TaskInProgress
		staged.tasks[0].UpdatedAt = staged.stamp()
	}

	if err := s.saveTasks(staged.tasks); err != nil {
		return err
	}
	s.tasks = staged.tasks
	s.nextID = staged.nextID
	s.commitSavedLocked(writer)
	return nil
}

// Update applies one validated update batch and returns the exact task state
// immediately before and after that mutation. Validation, mutation, and both
// snapshots share one store lock so consumers can classify a batch against the
// same state that the store validated.
func (s *TaskStore) Update(updates []TaskUpdate) (TaskUpdateSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	writer, err := s.beginMutationLocked()
	if err != nil {
		return TaskUpdateSnapshot{}, err
	}
	defer writer.unlock()

	if err := s.ensureAvailableLocked(); err != nil {
		return TaskUpdateSnapshot{}, err
	}
	before := cloneTasks(s.tasks)
	staged := s.stagedLocked()
	settled, err := staged.updateLocked(updates)
	if err != nil {
		return TaskUpdateSnapshot{}, err
	}
	if err := s.saveTasks(staged.tasks); err != nil {
		return TaskUpdateSnapshot{}, fmt.Errorf("save: %w", err)
	}
	s.tasks = staged.tasks
	s.commitSavedLocked(writer)
	return TaskUpdateSnapshot{
		Before:  before,
		After:   cloneTasks(staged.tasks),
		Settled: settled,
	}, nil
}

func (s *TaskStore) updateLocked(updates []TaskUpdate) (map[int]bool, error) {
	// Which task IDs this batch transitioned into a terminal status,
	// recorded at the CompletedAt mint below.
	settled := make(map[int]bool)
	// Validate status values up front so a bad status doesn't half-apply;
	// empty status means "no change" (see TaskUpdate).
	for _, u := range updates {
		if u.Status == "" {
			continue
		}
		if !u.Status.Valid() {
			return nil, fmt.Errorf("invalid status %q for task %d: must be open, in_progress, done, or cancelled", u.Status, u.ID)
		}
	}

	// Enforce the single-in_progress invariant: simulate the resulting state
	// and reject the whole batch if more than one task would be in_progress.
	projected := make(map[int]TaskStatus, len(s.tasks))
	for _, t := range s.tasks {
		projected[t.ID] = t.Status
	}
	for _, u := range updates {
		if _, exists := projected[u.ID]; !exists {
			return nil, fmt.Errorf("unknown task ID %d", u.ID)
		}
		if u.Status != "" {
			projected[u.ID] = u.Status
		}
	}
	inProgressCount := 0
	for _, status := range projected {
		if status == TaskInProgress {
			inProgressCount++
		}
	}
	if inProgressCount > 1 {
		// Name the blocker only if it's a task that's in_progress now AND
		// stays in_progress after this batch — i.e. a task this batch didn't
		// touch (or explicitly kept in_progress). A task the batch itself
		// moves out of in_progress can't be "the reason" for the conflict,
		// so it must never be named. If there's no unambiguous single such
		// task, fall back to the generic message rather than blame the
		// wrong one.
		var blocker Task
		blockers := 0
		for _, t := range s.tasks {
			if t.Status == TaskInProgress && projected[t.ID] == TaskInProgress {
				blocker = t
				blockers++
			}
		}
		if blockers == 1 {
			return nil, fmt.Errorf("only one task may be in_progress; %d %q is currently in_progress — complete or defer it in the same updates array", blocker.ID, blocker.Description)
		}
		return nil, fmt.Errorf("only one task may be in_progress at a time; update would result in %d", inProgressCount)
	}

	// Validate dependency changes against the PROJECTED graph up front — like the
	// status and single-in_progress checks above — so a bad or cycle-forming
	// dependency in any update can't leave earlier updates half-applied. Validating
	// inside the apply loop (the previous behavior) both mutated before validating
	// AND could miss a cycle formed jointly by several updates in one batch, because
	// it saw only the dep changes applied so far.
	known := make(map[int]bool, len(s.tasks))
	projDeps := make(map[int][]int, len(s.tasks))
	for _, t := range s.tasks {
		known[t.ID] = true
		projDeps[t.ID] = t.DependsOn
	}
	for _, u := range updates {
		if u.DependsOn != nil {
			projDeps[u.ID] = *u.DependsOn
		}
	}
	for _, u := range updates {
		if u.DependsOn == nil {
			continue
		}
		for _, dep := range *u.DependsOn {
			if dep == u.ID {
				return nil, fmt.Errorf("task %d cannot depend on itself", u.ID)
			}
			if !known[dep] {
				return nil, fmt.Errorf("task %d depends on unknown task %d", u.ID, dep)
			}
		}
	}
	if hasCycle(projDeps) {
		return nil, errors.New("update would create a dependency cycle")
	}

	for _, u := range updates {
		found := false
		for i := range s.tasks {
			if s.tasks[i].ID == u.ID {
				prev := s.tasks[i].Status
				if u.Status != "" {
					s.tasks[i].Status = u.Status
				}
				if u.Notes != "" {
					s.tasks[i].Notes = append(s.tasks[i].Notes, u.Notes)
				}
				if u.DependsOn != nil {
					s.tasks[i].DependsOn = cloneInts(*u.DependsOn)
				}
				if u.ReasoningEffort != "" {
					s.tasks[i].ReasoningEffort = u.ReasoningEffort
				}
				// Mint timestamps: every update advances UpdatedAt; a
				// transition into a terminal status (done or cancelled)
				// stamps CompletedAt as the settle moment, re-asserting the
				// status the task already holds keeps the original stamp, and
				// leaving the terminal state clears it.
				ts := s.stamp()
				s.tasks[i].UpdatedAt = ts
				if u.Status == TaskDone || u.Status == TaskCancelled {
					if prev != u.Status {
						s.tasks[i].CompletedAt = ts
						settled[u.ID] = true
					}
				} else if u.Status != "" {
					s.tasks[i].CompletedAt = nil
					delete(settled, u.ID)
				}
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("unknown task ID %d", u.ID)
		}
	}

	return settled, nil
}

// ApplyBatch atomically applies additions and updates as one task-list
// mutation. Updates are validated against the pre-add task set, so callers
// cannot target or depend on a same-call addition they could not have known.
// All validation and timestamped work happens on a staged store; exactly one
// durable save succeeds before the staged state replaces the in-memory state.
func (s *TaskStore) ApplyBatch(adds []TaskInput, updates []TaskUpdate) (TaskUpdateSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	writer, err := s.beginMutationLocked()
	if err != nil {
		return TaskUpdateSnapshot{}, err
	}
	defer writer.unlock()

	if err := s.ensureAvailableLocked(); err != nil {
		return TaskUpdateSnapshot{}, err
	}
	if err := s.validateUpdateIDsLocked(updates); err != nil {
		return TaskUpdateSnapshot{}, err
	}
	before := cloneTasks(s.tasks)
	staged := s.stagedLocked()
	if _, err := staged.appendLocked(adds); err != nil {
		return TaskUpdateSnapshot{}, err
	}
	settled, err := staged.updateLocked(updates)
	if err != nil {
		return TaskUpdateSnapshot{}, err
	}
	if err := s.saveTasks(staged.tasks); err != nil {
		return TaskUpdateSnapshot{}, fmt.Errorf("save: %w", err)
	}
	s.tasks = staged.tasks
	s.nextID = staged.nextID
	s.commitSavedLocked(writer)
	return TaskUpdateSnapshot{Before: before, After: cloneTasks(s.tasks), Settled: settled}, nil
}

// validateUpdateIDsLocked enforces the task_list contract that updates in a
// combined add+update call may only refer to tasks present before the call.
// Callers must hold s.mu.
func (s *TaskStore) validateUpdateIDsLocked(updates []TaskUpdate) error {
	known := make(map[int]struct{}, len(s.tasks))
	for _, task := range s.tasks {
		known[task.ID] = struct{}{}
	}
	for _, update := range updates {
		if _, ok := known[update.ID]; !ok {
			return fmt.Errorf("unknown task ID %d", update.ID)
		}
		if update.DependsOn == nil {
			continue
		}
		for _, depID := range *update.DependsOn {
			if _, ok := known[depID]; !ok {
				return fmt.Errorf("task %d depends on unknown task %d", update.ID, depID)
			}
		}
	}
	return nil
}
