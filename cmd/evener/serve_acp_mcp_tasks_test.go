//go:build unix

package main

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	taskpkg "primeradiant.com/evener/agent/task"
)

// The task_list surface keeps the native tool contract from
// agent/session_tools_task.go: a bare call lists the session task list, and an
// add/update call steers the same file-backed store the native session uses.
// The store lives at <stateDir>/tasks/<sessionID>.json, so a test seeds it
// there and loads a fresh store back as the oracle.
//
// The structuredContent mirrors the native tool's State: the bare view is the
// task list itself, and a mutation is the same snapshot with the native
// started/settled markers. Completion and next-task information arrives inline
// in that snapshot: the completed task is done with settled=true, and the task
// the native handler would announce through a current-task steering message is
// the in_progress task with started=true.
//
// No assertion here reads human-readable copy; only ids, types, descriptions,
// statuses, dependency links, notes, markers, and reply classes/codes.

// observedTask is one structuredContent task entry. started and settled are
// present only on a mutation snapshot and only for the statuses they describe,
// matching agent.taskToolState.
type observedTask struct {
	ID          int      `json:"id"`
	Type        string   `json:"type"`
	Description string   `json:"description"`
	Status      string   `json:"status"`
	DependsOn   []int    `json:"depends_on"`
	Notes       []string `json:"notes"`
	Started     *bool    `json:"started"`
	Settled     *bool    `json:"settled"`
}

// seedTaskStore adds the given tasks through the native store API, so the seed
// is the same durable file the worker reads. When inProgressID is non-zero the
// named task is started after the append.
func seedTaskStore(t *testing.T, stateDir, sessionID string, items []taskpkg.TaskInput, inProgressID int) []taskpkg.Task {
	t.Helper()
	store := taskpkg.NewTaskStore(stateDir, sessionID)
	if err := store.Load(); err != nil {
		t.Fatalf("load the seed task store: %v", err)
	}
	if _, err := store.Append(items); err != nil {
		t.Fatalf("seed tasks: %v", err)
	}
	if inProgressID != 0 {
		if _, err := store.Update([]taskpkg.TaskUpdate{{ID: inProgressID, Status: taskpkg.TaskInProgress}}); err != nil {
			t.Fatalf("start seed task %d: %v", inProgressID, err)
		}
	}
	return store.View()
}

// loadTaskStore is the direct store load used as the oracle: a fresh store
// reads the durable file, independent of the seeding store's memory.
func loadTaskStore(t *testing.T, stateDir, sessionID string) []taskpkg.Task {
	t.Helper()
	store := taskpkg.NewTaskStore(stateDir, sessionID)
	if err := store.Load(); err != nil {
		t.Fatalf("load the durable task store: %v", err)
	}
	return store.View()
}

// decodeTaskState decodes a task_list result's structuredContent as the MCP
// object {"tasks": [...]} wrapping the task list or mutation snapshot.
func decodeTaskState(t *testing.T, result mcpNotesToolResult) []observedTask {
	t.Helper()
	if len(result.StructuredContent) == 0 || string(result.StructuredContent) == "null" {
		t.Fatalf("task_list result carries no structuredContent")
	}
	var envelope struct {
		Tasks []observedTask `json:"tasks"`
	}
	if err := json.Unmarshal(result.StructuredContent, &envelope); err != nil {
		t.Fatalf("task_list structuredContent is not a {\"tasks\": [...]} object: %v (raw=%s)", err, result.StructuredContent)
	}
	if envelope.Tasks == nil {
		t.Fatalf("task_list structuredContent has nil tasks array (raw=%s)", result.StructuredContent)
	}
	return envelope.Tasks
}

// retriedTasks returns the observed tasks carrying the retry tests' shared
// description, in list order.
func retriedTasks(tasks []observedTask) []observedTask {
	var matched []observedTask
	for _, task := range tasks {
		if task.Description == "retried add" {
			matched = append(matched, task)
		}
	}
	return matched
}

// taskNotesByID returns one observed task's notes, or nil when the id is absent.
func taskNotesByID(tasks []observedTask, id int) []string {
	for _, task := range tasks {
		if task.ID == id {
			return task.Notes
		}
	}
	return nil
}

// assertTaskEntriesMatchStore compares the observed entries to a store view on
// the fields the contract names: ids, types, descriptions, statuses, dependency
// links, notes, and ordering.
func assertTaskEntriesMatchStore(t *testing.T, got []observedTask, want []taskpkg.Task, label string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s lists %d task(s), want the store's %d", label, len(got), len(want))
	}
	for i := range want {
		w := want[i]
		g := got[i]
		if g.ID != w.ID {
			t.Fatalf("%s entry %d id = %d, want %d", label, i, g.ID, w.ID)
		}
		if g.Type != string(w.Type) {
			t.Fatalf("%s task %d type = %q, want %q", label, w.ID, g.Type, w.Type)
		}
		if g.Description != w.Description {
			t.Fatalf("%s task %d description = %q, want %q", label, w.ID, g.Description, w.Description)
		}
		if g.Status != string(w.Status) {
			t.Fatalf("%s task %d status = %q, want %q", label, w.ID, g.Status, w.Status)
		}
		if !slices.Equal(g.DependsOn, w.DependsOn) {
			t.Fatalf("%s task %d depends_on = %v, want %v", label, w.ID, g.DependsOn, w.DependsOn)
		}
		if !slices.Equal(g.Notes, w.Notes) {
			t.Fatalf("%s task %d notes = %v, want %v", label, w.ID, g.Notes, w.Notes)
		}
	}
}

// TestServeACPMCPTaskListGateMatchesHandlerDecode pins that the live-prompt
// gate reads a task_list payload with the same keys the handler decodes: a
// call whose mutation fields the handler ignores is a bare view, so it stays
// answerable at an idle parent instead of taking the mutating tools'
// needs-a-live-prompt refusal.
func TestServeACPMCPTaskListGateMatchesHandlerDecode(t *testing.T) {
	_, _, _, session := bootMCPSurface(t, "mcp-task-gate-decode")

	_, class, code := taskCall(t, session, 10, map[string]any{"ADD": []any{map[string]any{"id": 1}}})
	if class != mcpReplyResult {
		t.Fatalf("task_list with a handler-ignored ADD key at an idle parent outcome = %q with code %d, want the bare view's tool result",
			class, code)
	}
}

// taskCall relays one task_list call and returns the tool result when the
// surface answered one.
func taskCall(t *testing.T, session *mcpSession, id int, arguments map[string]any) (mcpNotesToolResult, mcpReplyClass, int) {
	t.Helper()
	return callNotesTool(t, session, id, "task_list", arguments)
}

// TestServeACPMCPTaskBareViewAtIdleParent pins that a bare task_list at an idle
// parent answers the session task list the durable store holds, in store order.
// The read carries no live-prompt gate.
func TestServeACPMCPTaskBareViewAtIdleParent(t *testing.T) {
	f, _, entry, session := bootMCPSurface(t, "mcp-task-surface")

	seedTaskStore(t, f.state, entry.SessionID, []taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeImplement, Description: "scaffold the surface", Prompt: "scaffold it"},
		{Type: taskpkg.TaskTypeVerify, Description: "check the scaffold", Prompt: "check it", DependsOn: []int{1}},
	}, 0)

	result, class, code := taskCall(t, session, 10, map[string]any{})
	if class != mcpReplyResult {
		t.Fatalf("idle bare task_list outcome = %q with code %d, want a task result", class, code)
	}
	if result.IsError {
		t.Fatalf("idle bare task_list isError = true, want the task list")
	}
	oracle := loadTaskStore(t, f.state, entry.SessionID)
	assertTaskEntriesMatchStore(t, decodeTaskState(t, result), oracle, "idle bare task_list")
}

// TestServeACPMCPTaskBareViewAtLiveParent pins that a bare task_list answers the
// same list while a prompt is live: the read has no live-prompt gate.
func TestServeACPMCPTaskBareViewAtLiveParent(t *testing.T) {
	f, client, entry, session := bootMCPSurface(t, "mcp-task-surface")

	seedTaskStore(t, f.state, entry.SessionID, []taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeImplement, Description: "work the surface", Prompt: "work it"},
		{Type: taskpkg.TaskTypeFix, Description: "repair the surface", Prompt: "repair it"},
	}, 1)

	hold := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, hold.Turn)

	result, class, code := taskCall(t, session, 10, map[string]any{})
	if class != mcpReplyResult {
		t.Fatalf("live bare task_list outcome = %q with code %d, want a task result", class, code)
	}
	if result.IsError {
		t.Fatalf("live bare task_list isError = true, want the task list")
	}
	oracle := loadTaskStore(t, f.state, entry.SessionID)
	assertTaskEntriesMatchStore(t, decodeTaskState(t, result), oracle, "live bare task_list")
}

// TestServeACPMCPTaskAddSteersStore pins that an add at a live parent appends a
// task with a store-assigned id and returns the native mutation snapshot: the
// completed task carries settled=true, and the auto-advanced next task carries
// started=true and is the current in_progress task.
func TestServeACPMCPTaskAddSteersStore(t *testing.T) {
	f, client, entry, session := bootMCPSurface(t, "mcp-task-surface")

	seedTaskStore(t, f.state, entry.SessionID, []taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeImplement, Description: "finish the seed task", Prompt: "finish it"},
	}, 1)

	hold := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, hold.Turn)

	result, class, code := taskCall(t, session, 10, map[string]any{
		"add": []any{
			map[string]any{
				"type":        "verify",
				"description": "verify the surface",
				"prompt":      "verify it",
			},
		},
		"update": []any{
			map[string]any{"id": 1, "status": "done"},
		},
	})
	if class != mcpReplyResult {
		t.Fatalf("add task_list outcome = %q with code %d, want a task result", class, code)
	}
	if result.IsError {
		t.Fatalf("add task_list isError = true, want a successful mutation")
	}
	lines := decodeTaskState(t, result)
	if len(lines) != 2 {
		t.Fatalf("add task_list lists %d task(s), want the completed seed task and the added task", len(lines))
	}
	if lines[0].ID != 1 || lines[0].Status != string(taskpkg.TaskDone) {
		t.Fatalf("add task_list task 1 = id %d status %q, want id 1 status %q",
			lines[0].ID, lines[0].Status, taskpkg.TaskDone)
	}
	if lines[0].Settled == nil || !*lines[0].Settled {
		t.Fatalf("add task_list task 1 settled = %v, want the settled marker", lines[0].Settled)
	}
	if lines[1].ID != 2 {
		t.Fatalf("added task id = %d, want the store-assigned id 2", lines[1].ID)
	}
	if lines[1].Type != string(taskpkg.TaskTypeVerify) || lines[1].Description != "verify the surface" {
		t.Fatalf("added task = type %q description %q, want the submitted verify task",
			lines[1].Type, lines[1].Description)
	}
	if lines[1].Status != string(taskpkg.TaskInProgress) {
		t.Fatalf("added task status = %q, want the auto-advanced %q", lines[1].Status, taskpkg.TaskInProgress)
	}
	if lines[1].Started == nil || !*lines[1].Started {
		t.Fatalf("added task started = %v, want the current-task marker", lines[1].Started)
	}

	oracle := loadTaskStore(t, f.state, entry.SessionID)
	if len(oracle) != 2 {
		t.Fatalf("durable task store holds %d task(s), want the added task appended", len(oracle))
	}
	if oracle[0].ID != 1 || oracle[0].Status != taskpkg.TaskDone {
		t.Fatalf("durable task 1 = id %d status %q, want id 1 status %q",
			oracle[0].ID, oracle[0].Status, taskpkg.TaskDone)
	}
	if oracle[1].ID != 2 || oracle[1].Status != taskpkg.TaskInProgress || oracle[1].Description != "verify the surface" {
		t.Fatalf("durable added task = id %d status %q description %q, want id 2 status %q description %q",
			oracle[1].ID, oracle[1].Status, oracle[1].Description, taskpkg.TaskInProgress, "verify the surface")
	}
}

// TestServeACPMCPTaskUpdateSteersStore pins that an update at a live parent
// applies the status change and appended notes to the durable store and returns
// the updated snapshot with the started marker for the newly current task.
func TestServeACPMCPTaskUpdateSteersStore(t *testing.T) {
	f, client, entry, session := bootMCPSurface(t, "mcp-task-surface")

	seedTaskStore(t, f.state, entry.SessionID, []taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeImplement, Description: "surface task one", Prompt: "do one"},
		{Type: taskpkg.TaskTypeResearch, Description: "surface task two", Prompt: "do two"},
	}, 0)

	hold := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, hold.Turn)

	result, class, code := taskCall(t, session, 10, map[string]any{
		"update": []any{
			map[string]any{"id": 1, "status": "in_progress", "notes": "surface note"},
		},
	})
	if class != mcpReplyResult {
		t.Fatalf("update task_list outcome = %q with code %d, want a task result", class, code)
	}
	if result.IsError {
		t.Fatalf("update task_list isError = true, want a successful mutation")
	}
	lines := decodeTaskState(t, result)
	if len(lines) != 2 {
		t.Fatalf("update task_list lists %d task(s), want both seeded tasks", len(lines))
	}
	if lines[0].ID != 1 || lines[0].Status != string(taskpkg.TaskInProgress) {
		t.Fatalf("update task_list task 1 = id %d status %q, want id 1 status %q",
			lines[0].ID, lines[0].Status, taskpkg.TaskInProgress)
	}
	if lines[0].Started == nil || !*lines[0].Started {
		t.Fatalf("update task_list task 1 started = %v, want the current-task marker", lines[0].Started)
	}
	if !slices.Equal(lines[0].Notes, []string{"surface note"}) {
		t.Fatalf("update task_list task 1 notes = %v, want the appended note", lines[0].Notes)
	}
	if lines[1].Status != string(taskpkg.TaskOpen) || lines[1].Started != nil {
		t.Fatalf("update task_list task 2 = status %q started %v, want the untouched open task",
			lines[1].Status, lines[1].Started)
	}

	oracle := loadTaskStore(t, f.state, entry.SessionID)
	if oracle[0].Status != taskpkg.TaskInProgress || !slices.Equal(oracle[0].Notes, []string{"surface note"}) {
		t.Fatalf("durable task 1 = status %q notes %v, want status %q notes %v",
			oracle[0].Status, oracle[0].Notes, taskpkg.TaskInProgress, []string{"surface note"})
	}
	if oracle[1].Status != taskpkg.TaskOpen {
		t.Fatalf("durable task 2 status = %q, want the untouched %q", oracle[1].Status, taskpkg.TaskOpen)
	}
}

// TestServeACPMCPTaskRefusals pins the native refusals as tool-level errors at a
// live parent: an unknown task id on update, a second in_progress, and an empty
// update. Each is an isError result, never a JSON-RPC error, and none changes
// the store.
func TestServeACPMCPTaskRefusals(t *testing.T) {
	f, client, entry, session := bootMCPSurface(t, "mcp-task-surface")

	seedTaskStore(t, f.state, entry.SessionID, []taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeImplement, Description: "current task", Prompt: "work it"},
		{Type: taskpkg.TaskTypeVerify, Description: "waiting task", Prompt: "verify it"},
	}, 1)

	hold := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, hold.Turn)

	cases := []struct {
		name      string
		arguments map[string]any
	}{
		{"unknown task id", map[string]any{
			"update": []any{map[string]any{"id": 99, "status": "done"}},
		}},
		{"second in_progress", map[string]any{
			"update": []any{map[string]any{"id": 2, "status": "in_progress"}},
		}},
		{"empty update", map[string]any{
			"update": []any{map[string]any{"id": 1}},
		}},
		// reasoning_effort is not part of the surface decode (it comes from
		// Evener's provider profiles), so an update carrying only that field
		// changes nothing and takes the same empty-update refusal.
		{"reasoning_effort-only update", map[string]any{
			"update": []any{map[string]any{"id": 1, "reasoning_effort": "low"}},
		}},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, class, code := taskCall(t, session, 20+i, tc.arguments)
			if class != mcpReplyResult {
				t.Fatalf("task_list %s outcome = %q with code %d, want a tool error result", tc.name, class, code)
			}
			if !result.IsError {
				t.Fatalf("task_list %s isError = false, want the native tool-level refusal", tc.name)
			}
			if len(result.StructuredContent) != 0 && string(result.StructuredContent) != "null" {
				t.Fatalf("task_list %s carried a mutation payload, want the refusal only", tc.name)
			}
		})
	}

	oracle := loadTaskStore(t, f.state, entry.SessionID)
	if oracle[0].Status != taskpkg.TaskInProgress || oracle[1].Status != taskpkg.TaskOpen {
		t.Fatalf("refused updates changed the store: statuses = %q, %q, want %q, %q",
			oracle[0].Status, oracle[1].Status, taskpkg.TaskInProgress, taskpkg.TaskOpen)
	}
}

// TestServeACPMCPTaskRetriedAddDuplicates pins the documented non-idempotence
// of add: a lost reply retried with the same logical add appends a second task
// with a new store-assigned id. The surface does not deduplicate retries; a
// client reconciles them from the returned snapshot.
func TestServeACPMCPTaskRetriedAddDuplicates(t *testing.T) {
	f, client, entry, session := bootMCPSurface(t, "mcp-task-surface")

	seedTaskStore(t, f.state, entry.SessionID, []taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeImplement, Description: "current task", Prompt: "work it"},
	}, 1)

	hold := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, hold.Turn)

	arguments := map[string]any{
		"add": []any{map[string]any{
			"type":        "verify",
			"description": "retried add",
			"prompt":      "verify the retry",
		}},
	}
	first, class, code := taskCall(t, session, 10, arguments)
	if class != mcpReplyResult {
		t.Fatalf("first add outcome = %q with code %d, want a task result", class, code)
	}
	if first.IsError {
		t.Fatalf("first add isError = true, want a successful mutation")
	}

	// The recovery contract: a caller that lost the reply reads the surface
	// before deciding to re-apply, and sees the task it appended.
	recovered, class, code := taskCall(t, session, 11, map[string]any{})
	if class != mcpReplyResult || recovered.IsError {
		t.Fatalf("task_list after the lost reply outcome = %q with code %d, isError = %t, want a successful read",
			class, code, recovered.IsError)
	}
	if got := retriedTasks(decodeTaskState(t, recovered)); len(got) != 1 {
		t.Fatalf("read-first task_list lists %d retried add task(s), want the one already appended", len(got))
	}

	// Re-applying without reading duplicates the task, the documented behavior.
	second, class, code := taskCall(t, session, 12, arguments)
	if class != mcpReplyResult || second.IsError {
		t.Fatalf("retried add outcome = %q with code %d, isError = %t, want a successful mutation",
			class, code, second.IsError)
	}
	afterRetry, class, code := taskCall(t, session, 13, map[string]any{})
	if class != mcpReplyResult || afterRetry.IsError {
		t.Fatalf("task_list after the retry outcome = %q with code %d, isError = %t, want a successful read",
			class, code, afterRetry.IsError)
	}
	readBack := retriedTasks(decodeTaskState(t, afterRetry))
	if len(readBack) != 2 {
		t.Fatalf("post-retry task_list lists %d retried add task(s), want the documented duplicate", len(readBack))
	}
	if readBack[0].ID == readBack[1].ID {
		t.Fatalf("retried add tasks share id %d, want a new store-assigned id each time", readBack[0].ID)
	}

	oracle := loadTaskStore(t, f.state, entry.SessionID)
	var retried []taskpkg.Task
	for _, task := range oracle {
		if task.Description == "retried add" {
			retried = append(retried, task)
		}
	}
	if len(retried) != 2 {
		t.Fatalf("durable store holds %d retried add task(s), want the documented duplicate", len(retried))
	}
	if retried[0].ID == retried[1].ID {
		t.Fatalf("retried add tasks share id %d, want a new store-assigned id each time", retried[0].ID)
	}
}

// TestServeACPMCPTaskRetriedUpdateDuplicatesNote pins the documented
// non-idempotence of notes: a retried update carrying the same note line
// appends that line twice, because notes accumulate rather than replace.
func TestServeACPMCPTaskRetriedUpdateDuplicatesNote(t *testing.T) {
	f, client, entry, session := bootMCPSurface(t, "mcp-task-surface")

	seedTaskStore(t, f.state, entry.SessionID, []taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeImplement, Description: "current task", Prompt: "work it"},
	}, 1)

	hold := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, hold.Turn)

	arguments := map[string]any{
		"update": []any{map[string]any{"id": 1, "notes": "retried note"}},
	}
	first, class, code := taskCall(t, session, 10, arguments)
	if class != mcpReplyResult || first.IsError {
		t.Fatalf("first update outcome = %q with code %d, isError = %t, want a successful mutation",
			class, code, first.IsError)
	}

	// The recovery contract: a caller that lost the reply reads the surface and
	// sees the note it appended before choosing to re-apply.
	recovered, class, code := taskCall(t, session, 11, map[string]any{})
	if class != mcpReplyResult || recovered.IsError {
		t.Fatalf("task_list after the lost reply outcome = %q with code %d, isError = %t, want a successful read",
			class, code, recovered.IsError)
	}
	if got := taskNotesByID(decodeTaskState(t, recovered), 1); !slices.Equal(got, []string{"retried note"}) {
		t.Fatalf("read-first task_list notes for task 1 = %v, want the appended note", got)
	}

	// Re-applying without reading appends the note line again.
	second, class, code := taskCall(t, session, 12, arguments)
	if class != mcpReplyResult || second.IsError {
		t.Fatalf("retried update outcome = %q with code %d, isError = %t, want a successful mutation",
			class, code, second.IsError)
	}
	afterRetry, class, code := taskCall(t, session, 13, map[string]any{})
	if class != mcpReplyResult || afterRetry.IsError {
		t.Fatalf("task_list after the retry outcome = %q with code %d, isError = %t, want a successful read",
			class, code, afterRetry.IsError)
	}
	if got := taskNotesByID(decodeTaskState(t, afterRetry), 1); !slices.Equal(got, []string{"retried note", "retried note"}) {
		t.Fatalf("post-retry task_list notes for task 1 = %v, want the retried note appended twice", got)
	}

	oracle := loadTaskStore(t, f.state, entry.SessionID)
	if !slices.Equal(oracle[0].Notes, []string{"retried note", "retried note"}) {
		t.Fatalf("durable task 1 notes = %v, want the retried note appended twice", oracle[0].Notes)
	}
}

// TestServeACPMCPTaskSchemaOmitsReasoningEffort pins that the advertised
// task_list input schema carries no reasoning_effort property: the ACP worker
// has no provider profiles, so the surface decode never takes that override.
// The pin holds on today's minimal schema and stays load-bearing once typed
// schemas land.
func TestServeACPMCPTaskSchemaOmitsReasoningEffort(t *testing.T) {
	_, _, _, session := bootMCPSurface(t, "mcp-task-surface")

	raw, class, code := session.call(5, "tools/list", map[string]any{}, mcpHelperCallWait)
	if class != mcpReplyResult {
		t.Fatalf("tools/list outcome = %q with code %d, want a result", class, code)
	}
	var listed struct {
		Tools []struct {
			Name        string          `json:"name"`
			InputSchema json.RawMessage `json:"inputSchema"` //nolint:tagliatelle // tools/list wire shape is camelCase
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		t.Fatalf("tools/list is not a tool list: %v", err)
	}
	var schema json.RawMessage
	for _, tool := range listed.Tools {
		if tool.Name == "task_list" {
			schema = tool.InputSchema
			break
		}
	}
	if len(schema) == 0 {
		t.Fatalf("tools/list advertises no task_list input schema")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(schema, &fields); err != nil {
		t.Fatalf("task_list input schema is not an object: %v", err)
	}
	if _, ok := fields["reasoning_effort"]; ok {
		t.Fatalf("task_list input schema carries a reasoning_effort property, want it omitted")
	}
	if rawProperties, ok := fields["properties"]; ok {
		var properties map[string]json.RawMessage
		if err := json.Unmarshal(rawProperties, &properties); err != nil {
			t.Fatalf("task_list input schema properties is not an object: %v", err)
		}
		if _, ok := properties["reasoning_effort"]; ok {
			t.Fatalf("task_list input schema properties contain reasoning_effort, want it omitted")
		}
	}
}

// TestServeACPMCPTaskMutatorGate pins that add and update arguments at an idle
// parent draw the live-prompt refusal (-32012), while a bare call never does.
// A bare call is a read; only a mutating call belongs to a live prompt.
func TestServeACPMCPTaskMutatorGate(t *testing.T) {
	f, _, entry, session := bootMCPSurface(t, "mcp-task-surface")

	seedTaskStore(t, f.state, entry.SessionID, []taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeImplement, Description: "idle task", Prompt: "work it"},
	}, 0)

	// The bare call does not carry the live-prompt refusal.
	_, class, code := taskCall(t, session, 10, map[string]any{})
	if class == mcpReplyError && code == wantLivePromptRefusalCode {
		t.Fatalf("idle bare task_list code = %d, want anything but the live-prompt refusal %d",
			code, wantLivePromptRefusalCode)
	}

	mutators := []struct {
		name      string
		arguments map[string]any
	}{
		{"add", map[string]any{
			"add": []any{map[string]any{"type": "implement", "description": "idle add", "prompt": "add it"}},
		}},
		{"update", map[string]any{
			"update": []any{map[string]any{"id": 1, "status": "done"}},
		}},
	}
	for i, tc := range mutators {
		_, class, code := taskCall(t, session, 20+i, tc.arguments)
		if class != mcpReplyError {
			t.Fatalf("idle task_list %s outcome = %q with code %d, want the live-prompt refusal %d",
				tc.name, class, code, wantLivePromptRefusalCode)
		}
		if code != wantLivePromptRefusalCode {
			t.Fatalf("idle task_list %s code = %d, want the live-prompt refusal %d",
				tc.name, code, wantLivePromptRefusalCode)
		}
	}
}

type failOnNthRenameFS struct {
	afero.Fs
	failAt  int
	renames int
	err     error
}

func (f *failOnNthRenameFS) Rename(oldname, newname string) error {
	f.renames++
	if f.renames == f.failAt {
		return f.err
	}
	return f.Fs.Rename(oldname, newname)
}

// TestServeACPMCPTaskListAutoAdvanceFailureWarnsPostCommit pins that when
// completing a task commits cleanly and the follow-up auto-advance save fails,
// the MCP handler still returns the committed snapshot as a non-error result
// AND carries a post-commit text warning containing the underlying failure so
// the harness knows auto-advance did not land without repeating the update.
func TestServeACPMCPTaskListAutoAdvanceFailureWarnsPostCommit(t *testing.T) {
	t.Parallel()
	mem := afero.NewMemMapFs()
	seed := taskpkg.NewTaskStore("/state", "s-auto").SetFs(mem)
	if _, err := seed.Append([]taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeImplement, Description: "first", Prompt: "finish first"},
		{Type: taskpkg.TaskTypeImplement, Description: "second", Prompt: "start second"},
	}); err != nil {
		t.Fatalf("seed tasks: %v", err)
	}
	if _, err := seed.Update([]taskpkg.TaskUpdate{{ID: 1, Status: taskpkg.TaskInProgress}}); err != nil {
		t.Fatalf("start task 1: %v", err)
	}

	const causeToken = "auto-advance-save-injected-fault"
	faultFS := &failOnNthRenameFS{Fs: mem, failAt: 2, err: errors.New(causeToken)}
	store := taskpkg.NewTaskStore("/state", "s-auto").SetFs(faultFS)
	if err := store.Load(); err != nil {
		t.Fatalf("load task store: %v", err)
	}
	svc := &acpMCPService{
		tasks: store,
		emit:  func(events.SessionEvent) {},
	}
	raw := json.RawMessage(`{"update":[{"id":1,"status":"done"}]}`)
	answer := svc.taskList(raw)
	if answer.Code != 0 || answer.Result == nil {
		t.Fatalf("task_list answer = %+v, want a committed tool result", answer)
	}
	if answer.Result.IsError {
		t.Fatalf("task_list returned IsError=true after committed completion, want post-commit warning on non-error result")
	}
	encoded, err := json.Marshal(answer.Result.StructuredContent)
	if err != nil {
		t.Fatalf("marshal structuredContent: %v", err)
	}
	tasks := decodeTaskState(t, mcpNotesToolResult{StructuredContent: encoded})
	if len(tasks) != 2 || tasks[0].Status != string(taskpkg.TaskDone) || tasks[1].Status != string(taskpkg.TaskOpen) {
		t.Fatalf("committed snapshot = %+v, want task 1 done and task 2 still open", tasks)
	}
	if tasks[0].Settled == nil || !*tasks[0].Settled {
		t.Fatalf("task 1 settled = %v, want true", tasks[0].Settled)
	}
	foundCause := false
	for _, content := range answer.Result.Content {
		if text, ok := content.(*mcp.TextContent); ok && strings.Contains(text.Text, causeToken) {
			foundCause = true
			break
		}
	}
	if !foundCause {
		t.Fatalf("task_list content (%d item(s)) omitted the post-commit auto-advance failure cause %q", len(answer.Result.Content), causeToken)
	}
}
