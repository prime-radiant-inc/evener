package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/internal/tasktool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	taskpkg "primeradiant.com/evener/agent/task"
)

const (
	taskCompletionMachineBlockStart = "<evener-task-completion>"
	taskCompletionMachineBlockEnd   = "</evener-task-completion>"
)

// TaskCurrentSteering is the public entry to sysmsg.FormatCurrentTaskSteering
// for callers outside this package (the ACP worker's MCP task surface).
func TaskCurrentSteering(task taskpkg.Task, canUseTaskList bool) string {
	return sysmsg.FormatCurrentTaskSteering(task, canUseTaskList)
}

// taskReminderFull generates the full task list for post-compaction injection,
// wrapped as a SYSTEM-REMINDER so the model treats it as steering rather than
// conversational content.
func taskReminderFull(store *taskpkg.TaskStore) string {
	return sysmsg.RenderTaskListReminder(store.View(), false)
}

// taskReminderFullWithPrompts is the plan a delegate receives at spawn: every
// step's description, status, effort, and prompt. A delegate works a multi-step
// job, and a later step's instructions often decide what the first step must
// build, so a step that sees only its own prompt cannot plan for the rest.
//
// Why the plan is announced: on a fixture whose later step needed a function
// only its own prompt named, delegates given the whole plan finished 30 of 30
// runs and delegates given only their first step finished 22 of 30 (Fisher
// exact, two-sided p=0.005), using 12% fewer tokens. One model, one fixture —
// enough to choose this default, not a general claim about task planning.
func taskReminderFullWithPrompts(tasks []taskpkg.Task) string {
	return sysmsg.RenderTaskListReminder(tasks, true)
}

// taskReminderForInactivity re-emits the current task's steering message when
// the agent has gone quiet but still has work in progress. Returns empty when
// nothing is in_progress — there is no "current step" to re-state.
func taskReminderForInactivity(store *taskpkg.TaskStore, canUseTaskList bool) string {
	current, ok := store.CurrentInProgress()
	if !ok {
		return ""
	}
	return sysmsg.FormatCurrentTaskSteering(current, canUseTaskList)
}

// steerDelegatePlan announces a delegate's seeded plan, and the step it should
// work first. A delegate works the list in order, and a later step's prompt
// often decides what the first one must build; announcing only the first step
// makes the rest discoverable solely by asking for them.
//
// The step to work first is the first in-progress task, which is not always the
// first task: a role's workflow can put its own steps before the parent_tasks
// slot. One message carries both, so a crash cannot leave the plan announced
// with no step to work.
func steerDelegatePlan(sess *Session, store *taskpkg.TaskStore) error {
	// One snapshot serves the plan and the current-step lookup; each store read
	// clones every task.
	plan := taskReminderFullWithPrompts(store.View())
	if plan == "" {
		return nil
	}
	if sess.cfg.ToolsOnly {
		sess.mu.Lock()
		sess.externalStartupContext = append(sess.externalStartupContext, plan)
		sess.mu.Unlock()
		return nil
	}
	return sess.steerKind(plan, events.SteeringKindTaskList)
}

// hasTaskListAnnouncement reports whether this session has already been given a
// task-list announcement, from either durable record: a delivery recorded in
// its transcript, or steering still waiting in its queue. A crash can land
// between the task store write and the steering write, so a non-empty store
// alone does not prove the delegate was ever told its plan.
func (s *Session) hasTaskListAnnouncement() bool {
	s.mu.Lock()
	if s.inbox.HasSteeringKind(events.SteeringKindTaskList) {
		s.mu.Unlock()
		return true
	}
	s.mu.Unlock()

	if s.stateDir == "" || s.id == "" {
		return false
	}
	data, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(s.stateDir, s.id), s.stateDir)
	if err != nil {
		// An unreadable transcript cannot prove delivery. Announcing again is
		// the safer error: a repeated plan wastes context, a lost one costs the
		// delegate its plan.
		return false
	}
	for _, entry := range data.Entries {
		if entry.Turn.SteeringKind == events.SteeringKindTaskList {
			return true
		}
	}
	return false
}

// taskReminderAllDone signals that the agent has completed all tasks on its
// list and should either add new work or finish up. resultTool is the session's
// own name for the result tool, which a session may rename — "communicate" is
// a tool some sessions do not have; an empty name ends the instruction without
// naming a tool.
func taskReminderAllDone(resultTool string) string {
	return sysmsg.ReminderBlock("You have completed all tasks on your task list. " +
		"If you have other work to do, add it to the task list now. " +
		finalOutputInstruction(resultTool) + "\n")
}

func finalOutputInstruction(resultTool string) string {
	if resultTool == "" {
		return "Otherwise, deliver your final output."
	}
	return "Otherwise, deliver your final output with the " + resultTool + " tool."
}

func finalOutputInstructionAfterDelegates(resultTool string) string {
	if resultTool == "" {
		return "Otherwise, deliver your final output after that result."
	}
	return "Otherwise, deliver your final output with the " + resultTool + " tool after that result."
}

// taskReminderAllDoneWhileDelegatesRun keeps the completion signal from
// becoming a premature close instruction when this session is synchronously
// waiting for one or more delegates. The IDs come from the delegate
// controller's live inline waiters; background and terminal delegates are not
// included.
func taskReminderAllDoneWhileDelegatesRun(resultTool string, delegateIDs []string) string {
	var reminder string
	if len(delegateIDs) == 0 {
		reminder = taskReminderAllDone(resultTool)
	} else {
		reminder = sysmsg.ReminderBlock("You have completed all tasks on your task list, but delegate(s) " + strings.Join(delegateIDs, ", ") +
			" are still running. Wait for their result before deciding whether to finish. " +
			"If you have other work to do, add it to the task list after the delegate result arrives. " +
			finalOutputInstructionAfterDelegates(resultTool) + "\n")
	}
	return reminder + "\n" + formatTaskCompletionMachineBlock(taskCompletionSteeringData(delegateIDs))
}

// taskReminderTerminalWhileDelegatesRun preserves the completed-all-tasks
// reminder for a fully done list, while accurately describing a list whose
// terminal state includes cancelled tasks.
func taskReminderTerminalWhileDelegatesRun(resultTool string, delegateIDs []string, allDone bool) string {
	if allDone {
		return taskReminderAllDoneWhileDelegatesRun(resultTool, delegateIDs)
	}
	var reminder string
	if len(delegateIDs) == 0 {
		reminder = sysmsg.ReminderBlock("No actionable tasks remain on your task list. " +
			"If you have other work to do, add it to the task list now. " +
			finalOutputInstruction(resultTool) + "\n")
	} else {
		reminder = sysmsg.ReminderBlock("No actionable tasks remain on your task list, but delegate(s) " + strings.Join(delegateIDs, ", ") +
			" are still running. Wait for their result before deciding whether to finish. " +
			"If you have other work to do, add it to the task list after the delegate result arrives. " +
			finalOutputInstructionAfterDelegates(resultTool) + "\n")
	}
	return reminder + "\n" + formatTaskCompletionMachineBlock(taskCompletionSteeringData(delegateIDs))
}

// TaskCompletionSteering is taskReminderTerminalWhileDelegatesRun for callers
// outside this package (the ACP worker's MCP task surface).
func TaskCompletionSteering(resultTool string, delegateIDs []string, allDone bool) string {
	return taskReminderTerminalWhileDelegatesRun(resultTool, delegateIDs, allDone)
}

func taskCompletionSteeringData(delegateIDs []string) events.TaskCompletionSteeringData {
	state := events.TaskCompletionReadyForFinalOutput
	if len(delegateIDs) != 0 {
		state = events.TaskCompletionWaitingForBlockingDelegates
	}
	return events.TaskCompletionSteeringData{
		CompletionState:     state,
		BlockingDelegateIDs: append([]string{}, delegateIDs...),
	}
}

func formatTaskCompletionMachineBlock(completion events.TaskCompletionSteeringData) string {
	payload, err := json.Marshal(completion)
	if err != nil {
		panic(fmt.Sprintf("marshal task completion steering: %v", err))
	}
	return taskCompletionMachineBlockStart + string(payload) + taskCompletionMachineBlockEnd
}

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
