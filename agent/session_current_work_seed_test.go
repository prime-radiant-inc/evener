package agent

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/plugin"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/llm"
)

// sessionEventRecorder keeps the events a root's descendant sessions emit, as
// the daemon's AppWire bridge sees them.
type sessionEventRecorder struct {
	mu     sync.Mutex
	events []events.SessionEvent
}

func (r *sessionEventRecorder) record(event events.SessionEvent) {
	r.mu.Lock()
	r.events = append(r.events, event)
	r.mu.Unlock()
}

func (r *sessionEventRecorder) snapshot() []events.SessionEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]events.SessionEvent(nil), r.events...)
}

func childCurrentWorkEvents(all []events.SessionEvent, childID string) []events.SessionEvent {
	var relevant []events.SessionEvent
	for _, event := range all {
		if event.SessionID == childID && (event.Kind == events.EventSessionStart || event.Kind == events.EventTaskUpdated) {
			relevant = append(relevant, event)
		}
	}
	return relevant
}

func TestFreshChildStartThenTemplatePopulationEmitsTaskCorrection(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root := newSession(t, withDir(dir), withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		StateDir:         dir,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
			sandboxProber:       bwrapCapableProber(dir),
		},
	}))
	const agentType = "current-work-fresh-child"
	root.plugins.agents[agentType] = plugin.Agent{
		Name:       agentType,
		AllTools:   true,
		PluginName: "test",
		Tasks: []taskpkg.TaskTemplate{{
			Title:  "Inspect child current work",
			Prompt: "Inspect it.",
		}},
	}
	var recorder sessionEventRecorder
	root.SetDescendantEventFunc(recorder.record)

	prepared := prepareStableChild(t, root, delegateArgs{Task: "inspect", AgentType: agentType})
	defer prepared.sub.sess.Close()

	relevant := childCurrentWorkEvents(recorder.snapshot(), prepared.sub.id)
	if len(relevant) < 2 {
		t.Fatalf("child current-work events = %#v, want SessionStart then TaskUpdated", relevant)
	}
	if relevant[0].Kind != events.EventSessionStart || relevant[1].Kind != events.EventTaskUpdated {
		t.Fatalf("child current-work order = [%s, %s], want start then update", relevant[0].Kind, relevant[1].Kind)
	}
	start := relevant[0].Data.(events.SessionStartData)
	if start.CurrentWork == nil || start.CurrentWork.Tasks == nil || start.CurrentWork.Tasks.Total != 0 {
		t.Fatalf("pre-population child start = %+v, want authoritative empty task state", start.CurrentWork)
	}
	update := relevant[1].Data.(events.TaskUpdatedData)
	if update.Current == nil || update.Current.Description != "Inspect child current work" {
		t.Fatalf("post-population TaskUpdated = %+v", update)
	}
	if update.TaskStoreOwnerSessionID != prepared.sub.id {
		t.Fatalf("post-population owner = %q, want child %q", update.TaskStoreOwnerSessionID, prepared.sub.id)
	}
	if start.TaskPublicationRevision == 0 || update.TaskPublicationRevision <= start.TaskPublicationRevision {
		t.Fatalf("child start/update publication revisions = %d/%d, want increasing nonzero", start.TaskPublicationRevision, update.TaskPublicationRevision)
	}
	if update.TaskPublicationEpoch != start.TaskPublicationEpoch {
		t.Fatalf("child start/update publication epochs = %d/%d, want same store incarnation", start.TaskPublicationEpoch, update.TaskPublicationEpoch)
	}
}

func TestSharedChildStartAndTaskUpdateNameRootOwner(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root := newSession(t, withDir(dir), withConfig(SessionConfig{
		MaxSubagentDepth:       1,
		ShareTasksWithChildren: true,
		StateDir:               dir,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
			sandboxProber:       bwrapCapableProber(dir),
		},
	}))
	if err := root.getOrCreateTaskStore().PopulateFromTemplates([]taskpkg.TaskTemplate{{
		Title: "Shared root task", Prompt: "Coordinate it.",
	}}, nil); err != nil {
		t.Fatal(err)
	}
	var recorder sessionEventRecorder
	root.SetDescendantEventFunc(recorder.record)

	prepared := prepareStableChild(t, root, delegateArgs{Task: "inspect shared work"})
	defer prepared.sub.sess.Close()
	child := prepared.sub.sess

	relevant := childCurrentWorkEvents(recorder.snapshot(), child.id)
	if len(relevant) == 0 || relevant[0].Kind != events.EventSessionStart {
		t.Fatalf("shared child events = %#v, want SessionStart", relevant)
	}
	start := relevant[0].Data.(events.SessionStartData)
	if start.TaskStoreOwnerSessionID != root.id {
		t.Fatalf("shared child start owner = %q, want root %q", start.TaskStoreOwnerSessionID, root.id)
	}
	if start.TaskPublicationRevision == 0 {
		t.Fatal("shared child start publication revision = 0")
	}
	if start.TaskPublicationEpoch == 0 {
		t.Fatal("shared child start publication epoch = 0")
	}
	if start.CurrentWork == nil || start.CurrentWork.Tasks == nil || start.CurrentWork.Tasks.Current == nil || start.CurrentWork.Tasks.Current.Description != "Shared root task" {
		t.Fatalf("shared child start task state = %+v", start.CurrentWork)
	}

	beforeMutation := len(recorder.snapshot())
	arguments, _ := json.Marshal(map[string]any{
		"add": []map[string]any{{
			"type": "implement", "description": "Shared follow-up", "prompt": "Do it.",
		}},
	})
	result := child.reg.ExecuteCall(context.Background(), child.env, llm.ToolCallData{
		ID: "shared-task-mutation", Name: "task_list", Arguments: arguments,
	})
	if result.IsError {
		t.Fatalf("shared child task append: %s", result.Output)
	}
	var update *events.TaskUpdatedData
	for _, event := range recorder.snapshot()[beforeMutation:] {
		if event.SessionID != child.id || event.Kind != events.EventTaskUpdated {
			continue
		}
		data := event.Data.(events.TaskUpdatedData)
		update = &data
		break
	}
	if update == nil {
		t.Fatal("shared child mutation emitted no TaskUpdated")
	}
	if update.TaskStoreOwnerSessionID != root.id || update.Total != 2 || update.Current == nil || update.Current.Description != "Shared root task" {
		t.Fatalf("shared child TaskUpdated = %+v, want owner root and shared summary", *update)
	}
	if update.TaskPublicationRevision <= start.TaskPublicationRevision {
		t.Fatalf("shared child start/update publication revisions = %d/%d, want increasing", start.TaskPublicationRevision, update.TaskPublicationRevision)
	}
	if update.TaskPublicationEpoch != start.TaskPublicationEpoch {
		t.Fatalf("shared child start/update publication epochs = %d/%d, want shared store incarnation", start.TaskPublicationEpoch, update.TaskPublicationEpoch)
	}
}
