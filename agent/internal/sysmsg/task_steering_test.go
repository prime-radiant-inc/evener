package sysmsg

import (
	"strings"
	"testing"

	taskpkg "primeradiant.com/evener/agent/task"
)

func TestFormatCurrentTaskSteering(t *testing.T) {
	t.Parallel()
	task := taskpkg.Task{
		ID:              3,
		Description:     "Note what must be preserved",
		Prompt:          "Before you do anything else, identify what determines\nwhether the work is correct.",
		ReasoningEffort: "low",
	}
	msg := FormatCurrentTaskSteering(task, true)

	wants := []string{
		"<SYSTEM-REMINDER>",
		`<CURRENT-TASK id="3">`,
		"<TITLE>Note what must be preserved</TITLE>",
		"<INSTRUCTIONS>",
		"Before you do anything else",
		"whether the work is correct.",
		"</INSTRUCTIONS>",
		"</CURRENT-TASK>",
		"</SYSTEM-REMINDER>",
	}
	for _, w := range wants {
		if !strings.Contains(msg, w) {
			t.Errorf("steering message missing %q. Got:\n%s", w, msg)
		}
	}

	// Effort level MUST NOT appear in the message — it is applied to the
	// session internally via SetReasoningEffort, not rendered for the model.
	// Nor does a per-step instruction to update the task list: agents close their tasks without it, and
	// it pulled them into extra bookkeeping.
	unwants := []string{"REASONING-EFFORT", task.ReasoningEffort, "reasoning_effort", "task_list"}
	for _, u := range unwants {
		if strings.Contains(msg, u) {
			t.Errorf("steering message should not contain %q. Got:\n%s", u, msg)
		}
	}
}

func TestFormatCurrentTaskSteering_NoPrompt(t *testing.T) {
	t.Parallel()
	task := taskpkg.Task{
		ID:          1,
		Description: "Bare task",
	}
	msg := FormatCurrentTaskSteering(task, true)

	if strings.Contains(msg, "<INSTRUCTIONS>") {
		t.Errorf("no-prompt task should omit INSTRUCTIONS block: %s", msg)
	}
	if !strings.Contains(msg, "<TITLE>Bare task</TITLE>") {
		t.Errorf("expected TITLE to be present: %s", msg)
	}
	if strings.Contains(msg, "task_list") {
		t.Errorf("steering should not instruct a task_list update: %s", msg)
	}
}
