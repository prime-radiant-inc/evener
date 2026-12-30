package tasktool

import (
	"fmt"
	"strconv"
	"strings"

	taskpkg "primeradiant.com/evener/agent/task"
)

// FormatList renders the task list as plain text, like a to-do list: one task
// per line as "<id>. [<status>] <type> — <description>" with dependencies and any
// accumulated notes, then a progress footer. The structured snapshot rides along
// separately as the StateResult.State for the hub UI.
func FormatList(tasks []taskpkg.Task) string {
	if len(tasks) == 0 {
		return "No tasks."
	}
	var b strings.Builder
	for _, t := range tasks {
		fmt.Fprintf(&b, "%d. [%s] %s — %s", t.ID, t.Status, t.Type, t.Description)
		if len(t.DependsOn) > 0 {
			parts := make([]string, len(t.DependsOn))
			for i, d := range t.DependsOn {
				parts[i] = strconv.Itoa(d)
			}
			fmt.Fprintf(&b, " (depends on: %s)", strings.Join(parts, ", "))
		}
		b.WriteByte('\n')
		if t.ReasoningEffort != "" {
			fmt.Fprintf(&b, "   effort: %s\n", t.ReasoningEffort)
		}
		for _, n := range t.Notes {
			fmt.Fprintf(&b, "   note: %s\n", n)
		}
	}
	summary := taskpkg.Summarize(tasks)
	fmt.Fprintf(&b, "\nProgress: %s.", summary.ProgressText())
	return b.String()
}

// formatTaskUpdates summarizes the explicit changes in an update batch as
// "id→status" (or just "id" when only notes/deps/effort changed), so the update
// acknowledgement reports what the agent changed without a separate view. It
// deliberately covers only the caller's own updates, never an auto-advanced next
// task (that is announced via separate current-task steering).
func formatTaskUpdates(updates []taskpkg.TaskUpdate) string {
	parts := make([]string, len(updates))
	for i, u := range updates {
		if u.Status != "" {
			parts[i] = fmt.Sprintf("%d→%s", u.ID, u.Status)
		} else {
			parts[i] = strconv.Itoa(u.ID)
		}
	}
	return strings.Join(parts, ", ")
}

// FormatMutationAck renders the terse acknowledgement prefix for a call that
// applied adds and/or updates: "Added N task(s); updated 1→done" (or either
// half alone). formatTaskUpdates carries the id→status detail.
func FormatMutationAck(added []taskpkg.Task, updates []taskpkg.TaskUpdate) string {
	detail := formatTaskUpdates(updates)
	if len(added) > 0 {
		return fmt.Sprintf("Added %d task(s)%s; updated %s.", len(added), FormatAddedTaskIDs(added), detail)
	}
	return "Updated " + detail + "."
}

func FormatAddedTaskIDs(added []taskpkg.Task) string {
	if len(added) == 0 {
		return ""
	}
	parts := make([]string, len(added))
	for i, t := range added {
		parts[i] = fmt.Sprintf("#%d", t.ID)
	}
	return " (" + strings.Join(parts, ", ") + ")"
}
