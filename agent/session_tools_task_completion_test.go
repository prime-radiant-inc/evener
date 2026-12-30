package agent

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/llm"
)

func TestTaskListTool_UpdateShowsAllComplete(t *testing.T) {
	t.Parallel()
	sess := newReminderSession(t)
	executeTaskList(t, sess, "c1", `{"add":[{"type":"research","description":"Only task","prompt":"Do it"}]}`)
	executeTaskList(t, sess, "c2", `{"update":[{"id":1,"status":"done"}]}`)
	assertTaskListDone(t, sess)
	completion := singleTaskCompletionLLMPayload(t, sess)
	if completion.CompletionState != "ready_for_final_output" {
		t.Fatalf("completion state = %q, want ready_for_final_output", completion.CompletionState)
	}
	if len(completion.BlockingDelegateIDs) != 0 {
		t.Fatalf("blocking delegate IDs = %v, want none", completion.BlockingDelegateIDs)
	}
}

func TestTaskListTool_UpdateNamesBlockingDelegateDependency(t *testing.T) {
	root, fixture, entered, release := newBlockingColdDelegateRuntime(t)

	outcomes := make(chan delegateSendOutcome, 1)
	go func() {
		outcomes <- (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "resolve the open question", 60_000)
	}()
	<-entered

	finishDelegateOwnerTask(t, root)
	if got := root.delegateController.blockingDelegateIDs(root.delegateRootSessionID, root.owningDelegateID); !reflect.DeepEqual(got, []string{fixture.delegateID}) {
		t.Fatalf("live blocking delegate IDs = %v, want [%s]", got, fixture.delegateID)
	}
	completion := singleTaskCompletionLLMPayload(t, root)
	if completion.CompletionState != "waiting_for_blocking_delegates" {
		t.Fatalf("completion state = %q, want waiting_for_blocking_delegates", completion.CompletionState)
	}
	if !reflect.DeepEqual(completion.BlockingDelegateIDs, []string{fixture.delegateID}) {
		t.Fatalf("model completion payload = %+v, want blocking delegate %s", completion, fixture.delegateID)
	}

	close(release)
	outcome := <-outcomes
	if outcome.result.Err != nil || outcome.result.Status != "completed" || outcome.commit == nil {
		t.Fatalf("blocking delegate outcome = %#v", outcome.result)
	}
	abortUnpersistedDelegateOutcome(t, outcome)
}

func TestTaskListTool_UpdateLeavesBackgroundDelegateOutOfDependencyReminder(t *testing.T) {
	root, fixture, entered, release := newBlockingColdDelegateRuntime(t)

	outcomes := make(chan delegateSendOutcome, 1)
	go func() {
		outcomes <- (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "resolve in background", 0)
	}()
	<-entered

	finishDelegateOwnerTask(t, root)
	if got := root.delegateController.blockingDelegateIDs(root.delegateRootSessionID, root.owningDelegateID); len(got) != 0 {
		t.Fatalf("live blocking delegate IDs = %v, want none", got)
	}
	completion := singleTaskCompletionLLMPayload(t, root)
	if completion.CompletionState != "ready_for_final_output" || len(completion.BlockingDelegateIDs) != 0 {
		t.Fatalf("model completion payload = %+v, want ready with no blocking delegates", completion)
	}

	close(release)
	outcome := <-outcomes
	if outcome.result.Err != nil || outcome.result.Action != "started" {
		t.Fatalf("background delegate outcome = %#v", outcome.result)
	}
}

func TestTaskListTool_UpdateIgnoresTerminalDelegates(t *testing.T) {
	for _, tc := range []struct {
		name   string
		failed bool
	}{
		{name: "completed"},
		{name: "failed", failed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newColdDelegateFixture(t, "")
			if tc.failed {
				fixture.client.Register(newFakeErrAdapter("openai", []func(llm.Request) (llm.Response, error){
					func(llm.Request) (llm.Response, error) {
						return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 403, "scripted delegate failure", nil, nil)
					},
				}))
			} else {
				fixture.adapter.setSteps([]func(llm.Request) llm.Response{
					func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "done") },
				})
			}
			root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
			if err != nil {
				t.Fatalf("restore root: %v", err)
			}
			defer root.Close()

			outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "resolve terminally", 60_000)
			if outcome.result.Err != nil {
				t.Fatalf("terminal delegate error: %v", outcome.result.Err)
			}
			wantStatus := "completed"
			if tc.failed {
				wantStatus = "failed"
			}
			if got := string(outcome.result.Status); got != wantStatus {
				t.Fatalf("terminal delegate status = %q, want %q", got, wantStatus)
			}
			abortUnpersistedDelegateOutcome(t, outcome)

			finishDelegateOwnerTask(t, root)
			if got := root.delegateController.blockingDelegateIDs(root.delegateRootSessionID, root.owningDelegateID); len(got) != 0 {
				t.Fatalf("live blocking delegate IDs = %v, want none", got)
			}
			completion := singleTaskCompletionLLMPayload(t, root)
			if completion.CompletionState != "ready_for_final_output" || len(completion.BlockingDelegateIDs) != 0 {
				t.Fatalf("model completion payload = %+v, want ready with no blocking delegates", completion)
			}
		})
	}
}

func finishDelegateOwnerTask(t *testing.T, root *Session) {
	t.Helper()
	executeTaskList(t, root, "task-append", `{"add":[{"type":"research","description":"Finish the answer","prompt":"Finish it"}]}`)
	executeTaskList(t, root, "task-done", `{"update":[{"id":1,"status":"done"}]}`)
	assertTaskListDone(t, root)
}

func assertTaskListDone(t *testing.T, sess *Session) {
	t.Helper()
	tasks := sess.getOrCreateTaskStore().View()
	if len(tasks) != 1 || tasks[0].Status != taskpkg.TaskDone {
		t.Fatalf("task list = %v, want one done task", tasks)
	}
}

type taskCompletionLLMPayload struct {
	CompletionState     string   `json:"completion_state"`
	BlockingDelegateIDs []string `json:"blocking_delegate_ids"`
}

func singleTaskCompletionLLMPayload(t *testing.T, sess *Session) taskCompletionLLMPayload {
	t.Helper()
	sess.mu.Lock()
	var matches []steeringMessage
	for _, message := range sess.inbox.SteeringSnapshot() {
		if message.Kind == events.SteeringKindTasksDone {
			matches = append(matches, message)
		}
	}
	sess.mu.Unlock()
	if len(matches) != 1 {
		t.Fatalf("tasks-done steering count = %d, want 1", len(matches))
	}
	return parseTaskCompletionLLMPayload(t, sess.steeringMessageToLLM(matches[0]))
}

func parseTaskCompletionLLMPayload(t *testing.T, message llm.Message) taskCompletionLLMPayload {
	t.Helper()
	const (
		start = "<evener-task-completion>"
		end   = "</evener-task-completion>"
	)
	text := message.Text()
	if strings.Count(text, start) != 1 || strings.Count(text, end) != 1 {
		t.Fatalf("model-consumed tasks-done message has no unique machine payload")
	}
	jsonStart := strings.Index(text, start) + len(start)
	jsonEnd := strings.Index(text[jsonStart:], end)
	if jsonEnd < 0 {
		t.Fatal("model-consumed tasks-done message has an unterminated machine payload")
	}
	raw := text[jsonStart : jsonStart+jsonEnd]
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		t.Fatalf("decode model-consumed task completion payload: %v", err)
	}
	for _, field := range []string{"completion_state", "blocking_delegate_ids"} {
		if _, ok := fields[field]; !ok {
			t.Fatalf("model-consumed task completion payload missing machine field %q", field)
		}
	}
	var payload taskCompletionLLMPayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("decode typed model-consumed task completion payload: %v", err)
	}
	return payload
}

func TestTaskTool_UpdateCompletionUsesLegacySteerFallback(t *testing.T) {
	t.Parallel()
	h := newTaskToolHarness(t, []taskpkg.TaskInput{{Description: "finish", Prompt: "finish"}})
	if _, err := h.store.Update([]taskpkg.TaskUpdate{{ID: 1, Status: taskpkg.TaskInProgress}}); err != nil {
		t.Fatalf("start task: %v", err)
	}

	result := h.update(t, map[string]any{"id": 1, "status": "done"})
	if result.IsError {
		t.Fatalf("done update failed: %s", result.Output)
	}
	if len(h.steers) != 1 {
		t.Fatalf("legacy completion steering count = %d, want 1", len(h.steers))
	}
	payload := parseTaskCompletionLLMPayload(t, llm.User(h.steers[0]))
	if payload.CompletionState != "ready_for_final_output" || len(payload.BlockingDelegateIDs) != 0 {
		t.Fatalf("legacy completion payload = %+v, want ready with no blocking delegates", payload)
	}
}
