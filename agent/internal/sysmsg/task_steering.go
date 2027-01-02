package sysmsg

import (
	"fmt"
	"strings"

	taskpkg "primeradiant.com/evener/agent/task"
)

// FormatCurrentTaskSteering wraps a Task into a SYSTEM-REMINDER block that
// becomes the agent's next steering message. Variant: v09
//
// canUseTaskList is the caller's answer to "does this session serve task_list".
// A session with task_list gets no closing instruction: agents close their tasks
// unprompted, and a per-step "mark it done" line pulled them into extra
// bookkeeping. A session without it is told to say when the step is complete.
func FormatCurrentTaskSteering(task taskpkg.Task, canUseTaskList bool) string {
	var b strings.Builder
	writeCurrentTaskBlock(&b, task)
	if !canUseTaskList {
		fmt.Fprintf(&b, "Work task %d now, and say so when this step is complete.\n", task.ID)
	}
	return ReminderBlock(b.String())
}

// writeCurrentTaskBlock renders one task as the CURRENT-TASK element that both
// the standalone reminder and the combined startup plan carry.
func writeCurrentTaskBlock(b *strings.Builder, task taskpkg.Task) {
	fmt.Fprintf(b, "<CURRENT-TASK id=\"%d\">\n", task.ID)
	fmt.Fprintf(b, "<TITLE>%s</TITLE>\n", task.Description)
	if task.Prompt != "" {
		b.WriteString("<INSTRUCTIONS>\n")
		b.WriteString(strings.TrimSpace(task.Prompt))
		b.WriteString("\n</INSTRUCTIONS>\n")
	}
	b.WriteString("</CURRENT-TASK>\n")
}

// RenderTaskListReminder renders a task list for post-compaction injection or
// a delegate's startup plan, wrapped as a SYSTEM-REMINDER so the model treats
// it as steering rather than conversational content.
//
// The startup plan includes each prompt once. The current prompt goes in
// CURRENT-TASK instead of under its list entry. Compaction omits all prompts.
func RenderTaskListReminder(tasks []taskpkg.Task, withPrompts bool) string {
	if len(tasks) == 0 {
		return ""
	}
	var current *taskpkg.Task
	var skipPromptID int
	if withPrompts {
		for i := range tasks {
			if tasks[i].Status == taskpkg.TaskInProgress {
				current = &tasks[i]
				skipPromptID = current.ID
				break
			}
		}
	}

	var b strings.Builder
	b.WriteString("Task list:\n")
	for _, t := range tasks {
		fmt.Fprintf(&b, "  [%s] #%d: %s", t.Status, t.ID, t.Description)
		if t.ReasoningEffort != "" {
			fmt.Fprintf(&b, " [%s]", t.ReasoningEffort)
		}
		if len(t.DependsOn) > 0 {
			fmt.Fprintf(&b, " (depends_on: %v)", t.DependsOn)
		}
		b.WriteString("\n")
		if withPrompts && t.ID != skipPromptID {
			if prompt := strings.TrimSpace(t.Prompt); prompt != "" {
				for line := range strings.SplitSeq(prompt, "\n") {
					fmt.Fprintf(&b, "    prompt: %s\n", line)
				}
			}
		}
		for _, n := range t.Notes {
			fmt.Fprintf(&b, "    note: %s\n", n)
		}
	}
	if current != nil {
		b.WriteString("\n")
		writeCurrentTaskBlock(&b, *current)
	}
	return ReminderBlock(b.String())
}
