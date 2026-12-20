//go:build unix

package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent/events"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
)

type capturedSteer struct {
	text string
	kind string
}

func newSteeringTaskService(t *testing.T, updates func(*[]capturedSteer) func(string, string) error) (*acpMCPService, *taskpkg.TaskStore, *[]capturedSteer) {
	t.Helper()
	stateDir := t.TempDir()
	sessionID := "task-steer-session"
	store := taskpkg.NewTaskStore(stateDir, sessionID)
	if err := store.Load(); err != nil {
		t.Fatalf("load task store: %v", err)
	}
	if _, err := store.Append([]taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeImplement, Description: "first steering task", Prompt: "do it"},
		{Type: taskpkg.TaskTypeFix, Description: "second steering task", Prompt: "fix it"},
	}); err != nil {
		t.Fatalf("seed tasks: %v", err)
	}
	captured := new([]capturedSteer)
	svc := &acpMCPService{
		stateDir: stateDir, sessionID: sessionID, tasks: store,
		emit:  func(events.SessionEvent) {},
		steer: updates(captured),
	}
	return svc, store, captured
}

func taskListAnswer(t *testing.T, svc *acpMCPService, arguments map[string]any) (bool, []string) {
	t.Helper()
	raw, err := json.Marshal(arguments)
	if err != nil {
		t.Fatalf("marshal task_list args: %v", err)
	}
	answer := svc.taskList(raw)
	if answer.Result == nil {
		t.Fatalf("task_list returned protocol answer %+v", answer)
	}
	texts := make([]string, 0, len(answer.Result.Content))
	for _, content := range answer.Result.Content {
		if text, ok := content.(*mcp.TextContent); ok {
			texts = append(texts, text.Text)
		}
	}
	return answer.Result.IsError, texts
}

func TestACPMCPServiceTaskListSteersCurrentTask(t *testing.T) {
	var got []capturedSteer
	svc, _, _ := newSteeringTaskService(t, func(_ *[]capturedSteer) func(string, string) error {
		return func(text, kind string) error {
			got = append(got, capturedSteer{text: text, kind: kind})
			return nil
		}
	})
	isError, _ := taskListAnswer(t, svc, map[string]any{
		"update": []any{map[string]any{"id": 1, "status": "in_progress"}},
	})
	if isError {
		t.Fatal("task_list start returned IsError")
	}
	if len(got) != 1 || got[0].kind != events.SteeringKindCurrentTask {
		t.Fatalf("current-task steering = %+v", got)
	}
	if !strings.Contains(got[0].text, "first steering task") {
		t.Fatalf("current-task steering text = %q, want task title", got[0].text)
	}
	got = nil
	svc.steer = func(text, kind string) error {
		got = append(got, capturedSteer{text: text, kind: kind})
		return nil
	}
	isError, _ = taskListAnswer(t, svc, map[string]any{
		"update": []any{map[string]any{"id": 1, "status": "done"}},
	})
	if isError {
		t.Fatal("task_list completion returned IsError")
	}
	if len(got) != 1 || got[0].kind != events.SteeringKindCurrentTask {
		t.Fatalf("auto-advance steering = %+v", got)
	}
	if !strings.Contains(got[0].text, "second steering task") {
		t.Fatalf("auto-advance steering text = %q, want next task title", got[0].text)
	}
}

func TestACPMCPServiceTaskListSteersCompletionWhenExhausted(t *testing.T) {
	stateDir := t.TempDir()
	const sessionID = "task-done-session"
	store := taskpkg.NewTaskStore(stateDir, sessionID)
	if err := store.Load(); err != nil {
		t.Fatalf("load task store: %v", err)
	}
	if _, err := store.Append([]taskpkg.TaskInput{{Type: taskpkg.TaskTypeImplement, Description: "only steering task", Prompt: "do it"}}); err != nil {
		t.Fatalf("seed task: %v", err)
	}
	if _, err := store.Update([]taskpkg.TaskUpdate{{ID: 1, Status: taskpkg.TaskInProgress}}); err != nil {
		t.Fatalf("start task: %v", err)
	}
	var got []capturedSteer
	svc := &acpMCPService{
		stateDir: stateDir, sessionID: sessionID, tasks: store,
		emit: func(events.SessionEvent) {},
		steer: func(text, kind string) error {
			got = append(got, capturedSteer{text: text, kind: kind})
			return nil
		},
	}
	isError, _ := taskListAnswer(t, svc, map[string]any{
		"update": []any{map[string]any{"id": 1, "status": "done"}},
	})
	if isError {
		t.Fatal("task_list completion returned IsError")
	}
	if len(got) != 1 || got[0].kind != events.SteeringKindTasksDone || strings.TrimSpace(got[0].text) == "" {
		t.Fatalf("completion steering = %+v", got)
	}
}

func TestACPMCPServiceTaskListReportsSteeringFailureAsWarning(t *testing.T) {
	var got []capturedSteer
	svc, _, _ := newSteeringTaskService(t, func(out *[]capturedSteer) func(string, string) error {
		return func(text, kind string) error {
			got = append(got, capturedSteer{text: text, kind: kind})
			*out = append(*out, capturedSteer{text: text, kind: kind})
			return errors.New("steering-queue-unavailable")
		}
	})
	isError, texts := taskListAnswer(t, svc, map[string]any{
		"update": []any{map[string]any{"id": 1, "status": "in_progress"}},
	})
	if isError {
		t.Fatal("task_list returned IsError after post-commit steering failure")
	}
	if len(got) != 1 {
		t.Fatalf("steering attempts = %+v", got)
	}
	found := false
	for _, text := range texts {
		if strings.Contains(text, "steering-queue-unavailable") {
			found = true
		}
	}
	if !found {
		t.Fatalf("task_list content omitted steering failure warning: %q", texts)
	}
}

func TestServeACPMCPTaskSteeringReachesHarness(t *testing.T) {
	f, client, entry, session := bootMCPSurface(t, "mcp-task-steer-seed")
	seedTaskStore(t, f.state, entry.SessionID, []taskpkg.TaskInput{
		{Type: taskpkg.TaskTypeImplement, Description: "wire task steering", Prompt: "do it"},
	}, 1)
	if _, err := client.TurnStart(f.ctx, appwire.TurnStartParams{
		Ref: entry.WorkspaceRef, ExpectedInstanceID: entry.SessionID,
		ClientMutationID: "task-hold", Input: []appwire.InputItem{{Type: "text", Text: "hold:task"}},
	}); err != nil {
		t.Fatal(err)
	}
	testwait.Until(t, "peer read held task prompt", func() bool {
		texts := readPromptTextsAt(t, f.wd)
		return len(texts) > 0 && texts[len(texts)-1] == "hold:task"
	})
	result, class, code := taskCall(t, session, 40, map[string]any{
		"update": []any{map[string]any{"id": 1, "status": "done"}},
	})
	if class != mcpReplyResult || result.IsError {
		t.Fatalf("task_list completion = %+v class=%q code=%d", result, class, code)
	}
	before := len(readPromptTextsAt(t, f.wd))
	if err := os.WriteFile(filepath.Join(f.wd, "release-task"), []byte("1"), 0600); err != nil {
		t.Fatal(err)
	}
	testwait.Until(t, "harness received task completion steering", func() bool {
		texts := readPromptTextsAt(t, f.wd)
		if len(texts) <= before {
			return false
		}
		for _, text := range texts[before:] {
			if text != "" && text != "hold:task" {
				return true
			}
		}
		return false
	})
	testwait.Until(t, "task completion steering transcript row", func() bool {
		page, err := client.ThreadRead(f.ctx, appwire.ThreadReadParams{
			Ref: entry.WorkspaceRef, IncludeTurns: true, ItemsView: string(appwire.TurnItemsViewFull),
		})
		if err != nil {
			return false
		}
		for _, turn := range page.Thread.Turns {
			for _, item := range turn.Items {
				if item.Type == "steering" && item.Source == "" &&
					item.SteeringKind == events.SteeringKindTasksDone {
					return true
				}
			}
		}
		return false
	})
}
