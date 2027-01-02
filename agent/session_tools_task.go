package agent

import (
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/tasktool"
	taskpkg "primeradiant.com/evener/agent/task"
)

// TaskToolState is the task-list mutation snapshot carried to human clients.
type TaskToolState = tasktool.State

// TaskToolStateSnapshot renders the native task_list State: each task plus the
// started/settled markers for the statuses those markers describe.
func TaskToolStateSnapshot(tasks []taskpkg.Task, started map[int]bool, settled map[int]bool) []TaskToolState {
	return tasktool.StateSnapshot(tasks, started, settled)
}

// TaskToolMutation is the headless outcome of applying one task_list mutation.
type TaskToolMutation = tasktool.Mutation

// ApplyTaskToolMutation applies one decoded task_list mutation headlessly.
func ApplyTaskToolMutation(store *taskpkg.TaskStore, adds []taskpkg.TaskInput, updates []taskpkg.TaskUpdate, beforeAutoAdvance func()) (TaskToolMutation, error) {
	return tasktool.ApplyMutation(store, adds, updates, beforeAutoAdvance)
}

// DecodeTaskListArgs is the public typed decode of one task_list call: the
// same decoding the native handler runs, shared with the ACP surface.
func DecodeTaskListArgs(args map[string]any, withReasoningEffort bool) (adds []taskpkg.TaskInput, updates []taskpkg.TaskUpdate, err error) {
	return tasktool.Decode(args, withReasoningEffort)
}

func (s *Session) getOrCreateTaskStore() *taskpkg.TaskStore {
	s.taskStoreOnce.Do(func() {
		if s.cfg.ExternalTaskStore != nil {
			s.taskStore = s.cfg.ExternalTaskStore
			return
		}
		if s.cfg.spawn.sharedTaskStore != nil {
			s.taskStore = s.cfg.spawn.sharedTaskStore
			return
		}
		dir := s.stateDir
		if dir == "" {
			dir = s.currentEnv().WorkingDirectory()
		}
		s.taskStore = taskpkg.NewTaskStore(dir, s.id)
		// The store reports a list that does not load to whoever asks for it.
		_ = s.taskStore.Load()
	})
	return s.taskStore
}

// taskStoreOwnerSessionID names the session whose durable task store backs this
// session's task view. Shared descendants retain the original owner's identity.
func (s *Session) taskStoreOwnerSessionID() string {
	if owner := s.cfg.spawn.sharedTaskStoreOwnerSessionID; owner != "" {
		return owner
	}
	return s.id
}

// maybeInjectTaskReminder checks whether a task-related steering message
// should be injected before the next LLM call. Returns the message and its
// events.SteeringKind*, or ("", "") when no reminder fires.
func (s *Session) maybeInjectTaskReminder() (string, string) {
	s.mu.Lock()
	totalRounds := s.totalRounds
	lastRound := s.taskToolLastRound
	everUsed := s.taskToolEverUsed
	s.mu.Unlock()

	roundsSinceUse := totalRounds - lastRound

	// Tasks exist, not used in 25+ rounds.
	if everUsed && roundsSinceUse >= 25 {
		store := s.getOrCreateTaskStore()
		if len(store.View()) > 0 {
			s.mu.Lock()
			s.taskToolLastRound = totalRounds
			s.mu.Unlock()
			return taskReminderForInactivity(store, s.canInstructTool("task_list")), events.SteeringKindTaskInactive
		}
	}

	return "", ""
}

// TasksWithError returns one coherent snapshot of the session's task list and
// its availability error.
func (s *Session) TasksWithError() ([]taskpkg.Task, error) {
	return s.getOrCreateTaskStore().ViewWithError()
}

// Tasks returns a snapshot of the session's task list.
func (s *Session) Tasks() []taskpkg.Task {
	tasks, _ := s.TasksWithError()
	return tasks
}
