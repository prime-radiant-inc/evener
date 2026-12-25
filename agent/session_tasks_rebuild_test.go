package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

const (
	listOwnerID       = "02wMz5Txv1C3Hut0M8GCeB"
	listOwnerParentID = "02wMz5Txv2enqVTitaig6F"
)

func taskListPath(stateDir, id string) string {
	return filepath.Join(stateDir, "tasks", id+".json")
}

// damageTaskList empties a session's saved task list, as a power cut can.
func damageTaskList(t *testing.T, stateDir, id string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(taskListPath(stateDir, id)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(taskListPath(stateDir, id), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func newTask(description string) map[string]any {
	return map[string]any{"type": "implement", "description": description, "prompt": "do it"}
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func toolCallStep(name string, args any) func(context.Context) (llm.Response, error) {
	return func(context.Context) (llm.Response, error) {
		raw, err := json.Marshal(args)
		if err != nil {
			return llm.Response{}, err
		}
		resp := agenttest.ToolCallResponse(llm.ToolCallData{ID: "call-" + name, Name: name, Arguments: raw})
		resp.Usage = llm.Usage{InputTokens: 100, OutputTokens: 7, TotalTokens: 107}
		return resp, nil
	}
}

// startColdDelegate restores the fixture's root and commits a run of its
// delegate, whose session is not restored yet.
func startColdDelegate(t *testing.T, fixture coldDelegateFixture) (*Session, delegateStartCommit) {
	t.Helper()
	root, err := restoreDelegateResourceBootstrapSessionWithTestConfig(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir, testConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(root.Close)
	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatal(err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatal(err)
	}
	return root, started
}

func writeRecordedSession(t *testing.T, stateDir string, header transcript.Header, turns ...schema.Turn) {
	t.Helper()
	path := schema.SessionTranscriptPath(stateDir, header.SessionID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	w, err := transcript.NewWriterNoSync(path, header)
	if err != nil {
		t.Fatal(err)
	}
	for _, turn := range turns {
		if _, err := w.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered, Place: transcript.PlaceSession}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}

// A session whose saved task list is lost comes back with every task the model
// was told about, and goes on numbering where the list stopped.
func TestASessionOutlivesTheLossOfItsTaskList(t *testing.T) {
	s, adapter := newExecutionSession(t)
	stateDir, id := s.stateDir, s.ID()
	adapter.script(
		toolCallStep("task_list", map[string]any{"add": []any{newTask("look"), newTask("repair"), newTask("report")}}),
		toolCallStep("task_list", map[string]any{"update": []any{map[string]any{"id": 1, "status": "done", "notes": "found it"}}}),
	)
	if _, err := s.ProcessInput(context.Background(), "repair it", nil); err != nil {
		t.Fatal(err)
	}
	s.Close()
	saved := taskpkg.NewTaskStore(stateDir, id)
	if err := saved.Load(); err != nil {
		t.Fatal(err)
	}
	want := saved.View()
	if len(want) != 3 || want[0].Status != taskpkg.TaskDone || want[1].Status != taskpkg.TaskInProgress {
		t.Fatalf("setup: the session saved %s", jsonOf(t, want))
	}
	damageTaskList(t, stateDir, id)

	resumed := &executionAdapter{}
	resumed.script(
		toolCallStep("task_list", map[string]any{"add": []any{newTask("celebrate")}}),
		func(context.Context) (llm.Response, error) { return agenttest.CommunicateResponse(true, "added"), nil },
	)
	restored := restoreExecutionSessionWith(t, stateDir, id, resumed)
	if got, err := restored.TasksWithError(); err != nil || jsonOf(t, got) != jsonOf(t, want) {
		t.Fatalf("resumed list = %s, %v\nwant %s", jsonOf(t, got), err, jsonOf(t, want))
	}
	if _, err := restored.ProcessInput(context.Background(), "one more", nil); err != nil {
		t.Fatal(err)
	}
	if got := restored.Tasks(); len(got) != 4 || got[3].ID != 4 {
		t.Fatalf("list after one more task = %s", jsonOf(t, got))
	}
}

func TestADamagedTaskListIsTheNewestOneRecorded(t *testing.T) {
	const helperID = "02wMz5Txv1C3Hut0M8GCeH"
	at := func(minute int) *time.Time {
		stamp := time.Date(2026, 1, 1, 0, minute, 0, 0, time.UTC)
		return &stamp
	}
	list := func(changed int, notes string) []taskpkg.Task {
		return []taskpkg.Task{
			{ID: 1, Type: taskpkg.TaskTypeFix, Description: "repair", Prompt: "do it", Status: taskpkg.TaskInProgress, Notes: []string{notes}, CreatedAt: at(0), UpdatedAt: at(changed)},
			{ID: 2, Type: taskpkg.TaskTypeVerify, Description: "check", Prompt: "do it", Status: taskpkg.TaskOpen, DependsOn: []int{1}, CreatedAt: at(0), UpdatedAt: at(0)},
		}
	}
	shown := func(name string, tasks []taskpkg.Task, failed bool) schema.Turn {
		turn := schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("call", name, "tasks", failed))
		state, err := json.Marshal(TaskToolStateSnapshot(tasks, nil, nil))
		if err != nil {
			t.Fatal(err)
		}
		turn.Message.Content[0].ToolResult.ToolState = state
		return turn
	}
	copied := func(turn schema.Turn) schema.Turn {
		turn.Authorship = &schema.TranscriptAuthorship{Inherited: true}
		return turn
	}

	for name, tc := range map[string]struct {
		header transcript.Header
		turns  []schema.Turn
		// helper holds what a delegate of the session recorded; shares says
		// that it worked on the session's list.
		helper []schema.Turn
		shares bool
		want   []taskpkg.Task
	}{
		"its own last result": {
			turns: []schema.Turn{shown("task_list", list(1, "old"), false), shown("task_list", list(3, "new"), false)},
			want:  list(3, "new"),
		},
		"no failed or foreign result": {
			turns: []schema.Turn{shown("task_list", list(1, "mine"), false), shown("task_list", list(3, "failed"), true), shown("other", list(4, "foreign"), false)},
			want:  list(1, "mine"),
		},
		"the last result of a helper that shares it": {
			turns:  []schema.Turn{shown("task_list", list(1, "mine"), false)},
			helper: []schema.Turn{shown("task_list", list(2, "helper"), false)},
			shares: true,
			want:   list(2, "helper"),
		},
		"its own result after the helper's": {
			turns:  []schema.Turn{shown("task_list", list(5, "mine"), false)},
			helper: []schema.Turn{shown("task_list", list(2, "helper"), false)},
			shares: true,
			want:   list(5, "mine"),
		},
		"not the list of a helper with its own": {
			turns:  []schema.Turn{shown("task_list", list(1, "mine"), false)},
			helper: []schema.Turn{shown("task_list", list(2, "helper"), false)},
			want:   list(1, "mine"),
		},
		"the list it started with": {
			header: transcript.Header{AgentTasks: list(0, "given")},
			want:   list(0, "given"),
		},
		"a fork's own": {
			header: transcript.Header{ParentSessionID: listOwnerParentID, AgentTasks: list(0, "given")},
			turns:  []schema.Turn{copied(shown("task_list", list(4, "parent"), false)), shown("task_list", list(1, "mine"), false)},
			want:   list(1, "mine"),
		},
		"unknown for a fork that never had one": {
			header: transcript.Header{ParentSessionID: listOwnerParentID, AgentTasks: list(0, "given")},
			turns:  []schema.Turn{copied(shown("task_list", list(4, "parent"), false))},
		},
		"unknown when nothing recorded one": {},
	} {
		t.Run(name, func(t *testing.T) {
			stateDir := t.TempDir()
			tc.header.SessionID = listOwnerID
			writeRecordedSession(t, stateDir, tc.header, tc.turns...)
			if tc.helper != nil {
				writeRecordedSession(t, stateDir, transcript.Header{SessionID: helperID, ParentSessionID: listOwnerID, Depth: 1}, tc.helper...)
				created := delegateControllerCreatedEvent("dlg_helper", "")
				descriptor := &created.Created.Descriptor
				descriptor.ChildSessionID, descriptor.TranscriptRef = helperID, encodeRef("", helperID)
				descriptor.OwnerSessionID = listOwnerID
				if tc.shares {
					descriptor.Config.ShareTasksWithChildren = true
					descriptor.SharedTaskStoreOwnerSessionID = listOwnerID
				}
				appendDelegateJournal(t, stateDir, listOwnerID, created)
			}
			damageTaskList(t, stateDir, listOwnerID)

			store := taskpkg.NewTaskStore(stateDir, listOwnerID)
			err := LoadOrRebuildTasks(store, stateDir, listOwnerID)
			if tc.want == nil {
				if !errors.Is(err, taskpkg.ErrTaskListDamaged) || store.LoadError() == nil {
					t.Fatalf("list = %s, %v; want it unknown", jsonOf(t, store.View()), err)
				}
				if data, err := os.ReadFile(taskListPath(stateDir, listOwnerID)); err != nil || len(data) != 0 {
					t.Fatalf("task file = %q, %v; want it untouched", data, err)
				}
				return
			}
			if err != nil || jsonOf(t, store.View()) != jsonOf(t, tc.want) {
				t.Fatalf("list = %s, %v\nwant %s", jsonOf(t, store.View()), err, jsonOf(t, tc.want))
			}
			again := taskpkg.NewTaskStore(stateDir, listOwnerID)
			if err := again.Load(); err != nil || jsonOf(t, again.View()) != jsonOf(t, tc.want) {
				t.Fatalf("saved list = %s, %v; want the rebuilt one", jsonOf(t, again.View()), err)
			}
		})
	}
}

func appendDelegateJournal(t *testing.T, stateDir, rootID string, events ...delegatestore.Event) {
	t.Helper()
	path := delegateResourceStorePath(stateDir, rootID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := delegatestore.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	state, err := delegatestore.Fold(nil)
	if err == nil {
		_, _, err = store.AppendBatch(state, events)
	}
	if err := errors.Join(err, store.Close()); err != nil {
		t.Fatal(err)
	}
}

// A delegate that never looked at its plan has it from its root's journal.
func TestADelegateOutlivesTheLossOfAPlanItNeverLookedAt(t *testing.T) {
	fixture := newColdDelegateFixtureConfigured(t, "", nil)
	root, started := startColdDelegate(t, fixture)
	damageTaskList(t, fixture.stateDir, started.descriptor.ChildSessionID)

	sub, _, err := (delegateRuntime{owner: root}).restoreIdle(started)
	if err != nil {
		t.Fatalf("restore a delegate whose task list is lost: %v", err)
	}
	t.Cleanup(func() { sub.sess.discardRestoredCandidate() })
	tasks, err := sub.sess.TasksWithError()
	if err != nil || len(tasks) != len(started.descriptor.TaskTemplates) || tasks[0].Description != started.descriptor.TaskTemplates[0].Title {
		t.Fatalf("plan = %s, %v; want the committed one", jsonOf(t, tasks), err)
	}
}
