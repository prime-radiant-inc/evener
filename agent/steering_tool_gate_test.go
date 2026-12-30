package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delivery"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/llm"
)

// TestSelfCompactNudgeFallsBackWhenToolMissing pins the rule ruled 2026-08-06:
// canned steering never instructs a tool the session does not have. A session
// whose registry lost compact_context still needs the pressure warning, so the
// nudge keeps its warning and drops the call instruction.
func TestSelfCompactNudgeFallsBackWhenToolMissing(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.reg.Remove("compact_context")
	s.contextMgr.WarnThreshold = 0

	if !s.maybeNudgeSelfCompact(0) {
		t.Fatal("nudge did not fire")
	}
	got := s.SteeringQueueSnapshot()
	if len(got) != 1 {
		t.Fatalf("steering queue = %+v, want one nudge", got)
	}
	if strings.Contains(got[0].Text, "compact_context") {
		t.Fatalf("nudge names a tool this session cannot call: %q", got[0].Text)
	}
	for _, want := range []string{"low on context-window headroom", "Summarize and drop stale context in your next messages"} {
		if !strings.Contains(got[0].Text, want) {
			t.Fatalf("tool-free nudge = %q, want it to contain %q", got[0].Text, want)
		}
	}
}

// TestSelfCompactNudgeNamesToolWhenPresent is the other half: the wording that
// names the tool is what a session that HAS the tool must still get.
func TestSelfCompactNudgeNamesToolWhenPresent(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.contextMgr.WarnThreshold = 0

	if !s.maybeNudgeSelfCompact(0) {
		t.Fatal("nudge did not fire")
	}
	got := s.SteeringQueueSnapshot()
	if len(got) != 1 || !strings.Contains(got[0].Text, "compact_context") {
		t.Fatalf("steering queue = %+v, want a nudge naming compact_context", got)
	}
}

// TestCurrentTaskSteeringFallsBackWhenToolMissing covers the task-step reminder:
// it never tells a session to call task_list, and a session without the tool
// gets its own closing line instead.
func TestCurrentTaskSteeringFallsBackWhenToolMissing(t *testing.T) {
	t.Parallel()
	task := taskpkg.Task{ID: 3, Description: "ship it"}

	withTool := formatCurrentTaskSteering(task, true)
	if strings.Contains(withTool, "task_list") || !strings.Contains(withTool, "ship it") {
		t.Fatalf("steering with the tool present = %q, want the task without a task_list instruction", withTool)
	}
	withoutTool := formatCurrentTaskSteering(task, false)
	if strings.Contains(withoutTool, "task_list") {
		t.Fatalf("steering names a tool this session cannot call: %q", withoutTool)
	}
	if !strings.Contains(withoutTool, "ship it") {
		t.Fatalf("tool-free steering lost the task itself: %q", withoutTool)
	}
}

// TestTasksDoneReminderUsesTheSessionResultToolName: the reminder that closes a
// finished task list points at the result tool, whose name a session may
// rename. Hardcoding "communicate" names a tool the session does not have.
func TestTasksDoneReminderUsesTheSessionResultToolName(t *testing.T) {
	t.Parallel()
	if got := taskReminderAllDone("report_result"); !strings.Contains(got, "report_result") {
		t.Fatalf("all-done reminder = %q, want it to name the session's result tool", got)
	}
	if got := taskReminderAllDone("report_result"); strings.Contains(got, "communicate") {
		t.Fatalf("all-done reminder still hardcodes communicate: %q", got)
	}
}

// TestTranscriptPointerSteeringSuppressedWithoutTheTool covers the
// pre-compaction pointer, which is a read_transcript usage recipe end to end.
func TestTranscriptPointerSteeringSuppressedWithoutTheTool(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.stateDir = t.TempDir()
	s.reg.Remove("read_transcript")
	s.steerCompactionTranscriptReminder()
	if got := s.SteeringQueueSnapshot(); len(got) != 0 {
		t.Fatalf("transcript pointer steering = %+v, want none without read_transcript", got)
	}

	s2 := newTestSession(t)
	s2.stateDir = t.TempDir()
	s2.steerCompactionTranscriptReminder()
	got := s2.SteeringQueueSnapshot()
	if len(got) != 1 || !strings.Contains(got[0].Text, "read_transcript") {
		t.Fatalf("transcript pointer steering = %+v, want the read_transcript recipe", got)
	}
}

// TestTranscriptPointerSteeringRoutesCodeModeThroughRunCode covers the
// pre-compaction pointer on the code_mode_only surface: a plain
// read_transcript call is rejected there, so the recipe words the call as
// the tools.read_transcript bridge inside run_code.
func TestTranscriptPointerSteeringRoutesCodeModeThroughRunCode(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeCodeModeOnly,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))
	s.stateDir = t.TempDir()
	s.steerCompactionTranscriptReminder()
	got := s.SteeringQueueSnapshot()
	if len(got) != 1 {
		t.Fatalf("transcript pointer steering = %+v, want the nested recipe", got)
	}
	if !strings.Contains(got[0].Text, "tools.read_transcript") {
		t.Fatalf("pointer must route through run_code's tools.read_transcript: %q", got[0].Text)
	}
	if strings.Contains(got[0].Text, "Default read: read_transcript(") {
		t.Fatalf("pointer must not teach a direct call a code-mode-only session rejects: %q", got[0].Text)
	}
}

// TestCompactionMetaReportsTheSessionsTranscriptTools pins the wiring the
// contextmgr gate depends on: the checkpoint's recovery instruction is worded
// from this list, so a session that never reports its tools would silently go
// back to naming tools it may not have.
func TestCompactionMetaReportsTheSessionsTranscriptTools(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.stateDir = t.TempDir()
	if got := s.buildCompactionMeta().AvailableTranscriptTools; !hasString(got, "read_transcript") {
		t.Fatalf("AvailableTranscriptTools = %v, want read_transcript for a session that serves it", got)
	}

	s.reg.Remove("read_transcript")
	if got := s.buildCompactionMeta().AvailableTranscriptTools; hasString(got, "read_transcript") {
		t.Fatalf("AvailableTranscriptTools = %v, want read_transcript gone once the registry drops it", got)
	}
}

// TestJobNotificationOutputPointerGatesOnTranscriptTool: a job notification
// tells the agent where the job's output is. Without read_transcript that
// pointer is unfollowable, so the notification says nothing about it.
func TestJobNotificationOutputPointerGatesOnTranscriptTool(t *testing.T) {
	t.Parallel()
	n := delivery.JobNotification{JobID: "job_1", Status: "completed", TranscriptRef: "local:abc"}

	withTool := formatJobNotificationBlock(n, notificationExcerpt{}, transcriptReaderDirect)
	if !strings.Contains(withTool, "read_transcript") {
		t.Fatalf("notification with the tool present = %q, want the read_transcript pointer", withTool)
	}
	withoutTool := formatJobNotificationBlock(n, notificationExcerpt{}, transcriptReaderAbsent)
	if strings.Contains(withoutTool, "read_transcript") {
		t.Fatalf("notification names a tool this session cannot call: %q", withoutTool)
	}
	if !strings.Contains(withoutTool, "job_1") {
		t.Fatalf("tool-free notification lost the job itself: %q", withoutTool)
	}
}

// --- call-site coverage -------------------------------------------------
//
// The three builders below take availability as a parameter, so a pure-function
// test proves only that the parameter works. These drive the real call sites, so
// a site regressing to an unconditional literal fails something.

// TestJobNotificationReminderGatesAtTheCallSite drives the production caller,
// which must read the flag off its own session's registry.
func TestJobNotificationReminderGatesAtTheCallSite(t *testing.T) {
	t.Parallel()
	notifs := []deliverableJobNotification{
		{Notification: delivery.JobNotification{JobID: "job_1", JobType: "shell", Status: "completed", TranscriptRef: "local:abc"}},
	}

	s := newTestSession(t)
	if got := s.formatJobNotificationReminder(notifs); !strings.Contains(got, "read_transcript") {
		t.Fatalf("reminder = %q, want the read_transcript pointer for a session that has it", got)
	}

	s.reg.Remove("read_transcript")
	got := s.formatJobNotificationReminder(notifs)
	if strings.Contains(got, "read_transcript") {
		t.Fatalf("reminder names a tool this session cannot call: %q", got)
	}
	if !strings.Contains(got, "job_1") {
		t.Fatalf("tool-free reminder lost the job itself: %q", got)
	}
}

// TestTaskInactivityReminderGatesAtTheCallSite drives maybeInjectTaskReminder's
// inactivity trigger, the production caller of formatCurrentTaskSteering that
// does not sit inside the task_list handler.
func TestTaskInactivityReminderGatesAtTheCallSite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		removeTool bool
		// Only a session without task_list gets a closing line ("say so when this step is complete");
		// neither is told to call task_list.
		wantClosing bool
	}{
		{name: "with task_list"},
		{name: "without task_list", removeTool: true, wantClosing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSession(t, withDir(t.TempDir()), withConfig(SessionConfig{
				MaxSubagentDepth: 1,
				testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			}))
			store := s.getOrCreateTaskStore()
			if _, err := store.Append([]taskpkg.TaskInput{{Type: taskpkg.TaskTypeImplement, Description: "ship it", Prompt: "do the thing"}}); err != nil {
				t.Fatalf("append: %v", err)
			}
			if _, err := store.Update([]taskpkg.TaskUpdate{{ID: 1, Status: taskpkg.TaskInProgress}}); err != nil {
				t.Fatalf("start task: %v", err)
			}
			if tc.removeTool {
				s.reg.Remove("task_list")
			}
			s.mu.Lock()
			s.taskToolEverUsed = true
			s.totalRounds = 30
			s.taskToolLastRound = 0
			s.mu.Unlock()

			msg, kind := s.maybeInjectTaskReminder()
			if kind != events.SteeringKindTaskInactive {
				t.Fatalf("kind = %q, want the inactivity reminder", kind)
			}
			if strings.Contains(msg, "task_list") {
				t.Fatalf("reminder tells the session to call task_list: %q", msg)
			}
			if closing := strings.Contains(msg, "say so when this step is complete"); closing != tc.wantClosing {
				t.Fatalf("reminder closing line = %v, want %v: %q", closing, tc.wantClosing, msg)
			}
			if !strings.Contains(msg, "ship it") {
				t.Fatalf("reminder lost the task itself: %q", msg)
			}
		})
	}
}

// TestTasksDoneReminderUsesTheRenamedResultToolAtTheCallSite drives the task
// tool itself on a session that renamed its result tool.
func TestTasksDoneReminderUsesTheRenamedResultToolAtTheCallSite(t *testing.T) {
	t.Parallel()
	s := newSession(t, withDir(t.TempDir()), withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		ResultToolName:   "report_result",
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	ctx := context.Background()
	env := s.currentEnv()

	appendArgs, _ := json.Marshal(map[string]any{
		"add": []map[string]any{{"type": "implement", "description": "only task", "prompt": "p"}},
	})
	if res := s.reg.ExecuteCall(ctx, env, llm.ToolCallData{ID: "t1", Name: "task_list", Arguments: appendArgs}); res.IsError {
		t.Fatalf("append: %s", res.Output)
	}
	done, _ := json.Marshal(map[string]any{
		"update": []map[string]any{{"id": 1, "status": "done"}},
	})
	if res := s.reg.ExecuteCall(ctx, env, llm.ToolCallData{ID: "t2", Name: "task_list", Arguments: done}); res.IsError {
		t.Fatalf("update: %s", res.Output)
	}

	var allDone string
	for _, m := range s.SteeringQueueSnapshot() {
		if strings.Contains(m.Text, "completed all tasks") {
			allDone = m.Text
		}
	}
	if allDone == "" {
		t.Fatalf("no all-tasks-done steering queued: %+v", s.SteeringQueueSnapshot())
	}
	if !strings.Contains(allDone, "report_result") || strings.Contains(allDone, "communicate") {
		t.Fatalf("all-done reminder = %q, want it to name this session's result tool", allDone)
	}
}
