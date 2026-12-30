package agent

import (
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/internal/turn"
)

// stuckEscalation returns the steering message for the nth loop detection.
// Later detections get increasingly direct about abandoning the current
// approach. It changes no session setting: steering the model is the whole
// intervention.
func (s *Session) stuckEscalation(count int) string {
	switch count {
	case 1:
		return "You are stuck in a loop. " +
			"Stop and think about why your current approach is not working. " +
			"What assumption are you making that might be wrong?"
	case 2:
		return "You are still stuck. Your current approach is fundamentally not working. " +
			"Abandon it completely and try a different strategy. " +
			"What is the simplest possible way to achieve the goal?"
	default:
		return "You have been stuck for a long time. " +
			"If you cannot make progress, report what you tried and what failed."
	}
}

// looksLikeQuestion returns true when the assistant text appears to be asking
// the user a question or requesting input (ends with "?" or ":").
func looksLikeQuestion(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	return strings.HasSuffix(trimmed, "?") || strings.HasSuffix(trimmed, ":")
}

// failureLoopIntervention is the steering for a detected loop whose whole window
// failed. Thinking harder cannot help when nothing in the window succeeded, so
// this names the structural problem — a repeated failing call — and shows the
// most recent failure instead of escalating reasoning effort.
func failureLoopIntervention(failure turn.FailureLoop) string {
	return fmt.Sprintf(
		"Every one of the last %d tool calls failed, and they repeat the same pattern: %s. "+
			"Repeating a failing call cannot make it succeed. The most recent failure was:\n\n%s\n\n"+
			"Stop. Either change the arguments, or take a different approach to the goal.",
		failure.Window,
		strings.Join(failure.Tools, ", "),
		failure.Excerpt,
	)
}
