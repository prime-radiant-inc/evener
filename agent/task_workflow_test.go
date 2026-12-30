package agent

import (
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/plugin"
	taskpkg "primeradiant.com/evener/agent/task"
)

func TestTaskWorkflow_AgentDefinitionWithTasks(t *testing.T) {
	t.Parallel()
	// Parse a coordinator-like agent definition.
	input := []byte("---\nname: test-coord\ndescription: \"Test coordinator\"\nmodel: inherit\ntools: [read_file, delegate]\ntasks:\n  - title: Inventory\n    prompt: \"List files\"\n    reasoning_effort: low\n  - title: Plan\n    prompt: \"Analyze task\"\n    reasoning_effort: xhigh\n  - title: Delegate\n    prompt: \"Delegate work\"\n    reasoning_effort: low\n---\n\nYou coordinate.\n")

	agent, err := plugin.ParseAgent(input, "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(agent.Tasks) != 3 {
		t.Fatalf("expected 3 tasks, got %d", len(agent.Tasks))
	}

	// Populate a store from the parsed tasks.
	dir := t.TempDir()
	store := taskpkg.NewTaskStore(dir, "agent-def-test")
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}

	if err := store.PopulateFromTemplates(agent.Tasks, nil); err != nil {
		t.Fatal(err)
	}
	current, ok := store.CurrentInProgress()
	if !ok {
		t.Fatal("expected in_progress task")
	}
	if current.Description != "Inventory" || current.ReasoningEffort != "low" {
		t.Errorf("unexpected current: %+v", current)
	}
}

func TestTaskWorkflow_ImplementerGetsOwnTasks(t *testing.T) {
	t.Parallel()
	// When a coordinator spawns an implementer, the implementer must get
	// its own task list, not the coordinator's.
	agents := coordinatorWorkflowPublicAgentsForTest(t)

	implAgent := agents["implementer"]
	coordAgent := agents["coordinator"]

	// Both agents should have tasks defined
	if len(implAgent.Tasks) == 0 {
		t.Fatal("implementer agent has no default tasks")
	}
	if len(coordAgent.Tasks) == 0 {
		t.Fatal("coordinator agent has no default tasks")
	}

	// Implementer should have "insert: parent_tasks" placeholder
	hasInsert := false
	for _, tt := range implAgent.Tasks {
		if tt.Insert == "parent_tasks" {
			hasInsert = true
			break
		}
	}
	if !hasInsert {
		t.Fatal("implementer tasks should have an 'insert: parent_tasks' placeholder")
	}

	// Populate a store with implementer tasks
	dir := t.TempDir()
	store := taskpkg.NewTaskStore(dir, "impl-tasks-test")
	if err := store.Load(); err != nil {
		t.Fatal(err)
	}
	if err := store.PopulateFromTemplates(implAgent.Tasks, nil); err != nil {
		t.Fatal(err)
	}
	checkTasksMatchTemplates(t, store.View(), implAgent.Tasks)
}

// checkTasksMatchTemplates fails unless tasks are exactly the role's own task
// templates, in order.
func checkTasksMatchTemplates(t *testing.T, tasks []taskpkg.Task, templates []taskpkg.TaskTemplate) {
	t.Helper()
	if len(tasks) != len(templates) {
		t.Fatalf("got %d tasks, want the role's %d", len(tasks), len(templates))
	}
	for i, tt := range templates {
		if tasks[i].Description != tt.Title || tasks[i].Prompt != tt.Prompt {
			t.Errorf("task %d = %q, want the role's own %q", i, tasks[i].Description, tt.Title)
		}
	}
}

// Every role that takes a caller's task list keeps at least one step of its own
// after the caller's tasks replace the placeholder, so a detailed brief never
// removes the role's closing check.
func TestTaskWorkflow_CallerTasksKeepRoleClosingStep(t *testing.T) {
	t.Parallel()
	caller := []taskpkg.TaskTemplate{{Title: "caller-task", Prompt: "caller-prompt"}}
	for name, agent := range coordinatorWorkflowPublicAgentsForTest(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			takesCallerTasks := slices.ContainsFunc(agent.Tasks, func(tt taskpkg.TaskTemplate) bool { return tt.Insert == "parent_tasks" })
			got := taskpkg.ExpandParentTasks(agent.Tasks, caller)
			if takesCallerTasks && got[len(got)-1] == caller[0] {
				t.Error("caller's task list replaced the role's closing step")
			}
		})
	}
}

func TestTaskWorkflow_ParentTasksNotClobberedByNewSession(t *testing.T) {
	t.Parallel()
	// The child must wait for spawn to supply parent tasks before expanding its role.
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(coordinatorWorkflowSessionConfig(t, SessionConfig{
		AgentName:      "implementer",
		NonInteractive: true,
		StateDir:       dir,
		spawn:          spawnConfig{parentSessionID: "parent-coord-123"}, // marks this as a subagent
	})))

	store := sess.getOrCreateTaskStore()
	tasks := store.View()

	// Subagent session should NOT have tasks pre-populated.
	// spawnAgent will populate them with parentTasks.
	if len(tasks) > 0 {
		var names []string
		for _, task := range tasks {
			names = append(names, task.Description)
		}
		t.Errorf("subagent session should not have pre-populated tasks (spawnAgent does this), got: %v", names)
	}
}

func TestTaskWorkflow_RootSessionPopulatesTasks(t *testing.T) {
	t.Parallel()
	// Root sessions (no parent) should still get tasks from NewSession.
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(coordinatorWorkflowSessionConfig(t, SessionConfig{
		AgentName:      "coordinator",
		NonInteractive: true,
		StateDir:       dir,
	})))

	store := sess.getOrCreateTaskStore()
	tasks := store.View()

	if len(tasks) == 0 {
		t.Fatal("root session should have tasks populated")
	}
	checkTasksMatchTemplates(t, tasks, coordinatorWorkflowAgentForTest(t, "coordinator").Tasks)
}

func TestTaskWorkflow_OneShotRunWithAskResponderPopulatesTasks(t *testing.T) {
	t.Parallel()
	// `evener run --ask-responder` attaches a responder (ask_user is
	// registered) but is still a one-shot, non-interactive session, so the
	// agent's default tasks must be populated exactly as they are for the
	// same run without a responder.
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(coordinatorWorkflowSessionConfig(t, SessionConfig{
		AgentName:            "coordinator",
		NonInteractive:       true,
		AskResponderAttached: true,
		TurnEndsProcess:      true,
		StateDir:             dir,
	})))

	tasks := sess.getOrCreateTaskStore().View()
	if len(tasks) == 0 {
		t.Fatal("one-shot run with an ask responder should have tasks populated")
	}
	checkTasksMatchTemplates(t, tasks, coordinatorWorkflowAgentForTest(t, "coordinator").Tasks)
}

func TestTaskWorkflow_DefaultRootSessionDoesNotPopulateTasks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(SessionConfig{
		AgentName:      "default",
		NonInteractive: true,
		StateDir:       dir,
	}))

	if tasks := sess.getOrCreateTaskStore().View(); len(tasks) != 0 {
		t.Fatalf("default root session should not auto-populate tasks, got %#v", tasks)
	}
}

func TestTaskWorkflow_NewSessionPopulatesCorrectTasks(t *testing.T) {
	t.Parallel()
	// Simulates what happens when spawnAgent creates a subagent with
	// AgentName="implementer" and NonInteractive=true. The task store
	// should get implementer tasks, not coordinator tasks.
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(coordinatorWorkflowSessionConfig(t, SessionConfig{
		AgentName:      "implementer",
		NonInteractive: true,
		StateDir:       dir,
	})))

	store := sess.getOrCreateTaskStore()
	tasks := store.View()

	if len(tasks) == 0 {
		t.Fatal("no tasks populated for implementer session")
	}

	checkTasksMatchTemplates(t, tasks, coordinatorWorkflowAgentForTest(t, "implementer").Tasks)
}

func TestSharedTaskStore_ChildUsesParentStore(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c, _ := agenttest.OpenAIClient()

	// Create parent session and populate its task store.
	parentSess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test")), withDir(dir), withConfig(SessionConfig{}))

	parentStore := parentSess.getOrCreateTaskStore()
	if _, err := parentStore.Append([]taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeResearch, Description: "Shared task", Prompt: "Do shared work"},
	}); err != nil {
		t.Fatal(err)
	}

	// Create child session with a shared task store pointing to parent's store.
	childSess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test")), withDir(dir), withConfig(SessionConfig{
		spawn: spawnConfig{sharedTaskStore: parentStore},
	}))

	childStore := childSess.getOrCreateTaskStore()

	// Child should see parent's tasks.
	childTasks := childStore.View()
	if len(childTasks) != 1 {
		t.Fatalf("child expected 1 task from parent, got %d", len(childTasks))
	}
	if childTasks[0].Description != "Shared task" {
		t.Fatalf("child task description: got %q, want %q", childTasks[0].Description, "Shared task")
	}

	// Child adds a task — parent should see it too.
	if _, err := childStore.Append([]taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeResearch, Description: "Child task", Prompt: "Child work"},
	}); err != nil {
		t.Fatal(err)
	}

	parentTasks := parentStore.View()
	if len(parentTasks) != 2 {
		t.Fatalf("parent expected 2 tasks after child append, got %d", len(parentTasks))
	}
}

func TestSharedTaskStore_ShareTasksWithChildrenConfig(t *testing.T) {
	t.Parallel()
	parentSess := newSession(t, withProfile(NewOpenAIProfile("test")), withDir(t.TempDir()), withConfig(SessionConfig{
		ShareTasksWithChildren: true,
	}))

	// Populate parent task store.
	parentStore := parentSess.getOrCreateTaskStore()
	if _, err := parentStore.Append([]taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeResearch, Description: "Shared via config", Prompt: "Work"},
	}); err != nil {
		t.Fatal(err)
	}

	// Exercise the actual propagation path of the stable create. A
	// re-implementation of the if-statement here would not catch a condition
	// inversion in the SUT.
	prepared := prepareStableChild(t, parentSess, delegateArgs{Task: "child task"})

	// The child's spawn config must carry the parent's store — not a copy, not nil.
	// This assertion fails if the sharing condition is ever inverted.
	if got := prepared.sub.sess.cfg.spawn.sharedTaskStore; got != parentStore {
		t.Fatalf("child cfg.spawn.sharedTaskStore = %v, want parent's store (%v)", got, parentStore)
	}

	// Cross-check via behaviour: the child's task-store view must contain the shared task.
	childTasks := prepared.sub.sess.getOrCreateTaskStore().View()
	if len(childTasks) != 1 || childTasks[0].Description != "Shared via config" {
		t.Fatalf("child should see parent task via ShareTasksWithChildren, got: %v", childTasks)
	}
}

func TestSharedTaskStore_IsolatedByDefault(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c, _ := agenttest.OpenAIClient()

	// Parent with tasks.
	parentSess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test")), withDir(dir), withConfig(SessionConfig{}))

	parentStore := parentSess.getOrCreateTaskStore()
	if _, err := parentStore.Append([]taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeResearch, Description: "Parent task", Prompt: "Parent work"},
	}); err != nil {
		t.Fatal(err)
	}

	// Child WITHOUT SharedTaskStore — should have its own empty store.
	childSess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("test")), withDir(dir), withConfig(SessionConfig{}))

	childStore := childSess.getOrCreateTaskStore()
	childTasks := childStore.View()
	if len(childTasks) != 0 {
		t.Fatalf("child expected 0 tasks (isolated), got %d", len(childTasks))
	}
}
