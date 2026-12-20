package diagnostic

import (
	"strings"
	"testing"
)

func TestCloseBudgetInfoIsNeutral(t *testing.T) {
	info := CloseBudgetInfo()
	if !strings.Contains(info.Hint, "close time budget expired") || !strings.Contains(info.Hint, "late events may be dropped") {
		t.Fatalf("Hint = %q, want the budget-expired / may-be-dropped fact", info.Hint)
	}
	lower := strings.ToLower(info.Hint)
	if strings.Contains(lower, "session log") || strings.Contains(lower, "written") {
		t.Fatalf("Hint = %q claims a log outcome the classifier cannot know", info.Hint)
	}
}

// Existing close-budget warnings from env work and worktree cleanup are not
// this join diagnostic: they did not drop event-stream joins and carry no
// session-log record, so they must keep their prior classification.
func TestOtherCloseBudgetWarningsKeepGenericDiagnostic(t *testing.T) {
	for _, message := range []string{
		"close budget exhausted; 1 isolation worktree lane(s) touched+unlocked without disposal (evaluation skipped, left resumable for prune): delegate",
		"close budget exhausted; delegate-lane residue sweep left remaining foreign lanes for the next open-pass sweep",
		"close budget expired with environment work still in flight (delegate); the environment is cleaned under it",
	} {
		info := FromFields("", "", "", message)
		if info.Title != "Evener error" || info.Hint != "Check the Evener session log and daemon state." {
			t.Errorf("FromFields(%q) = title %q hint %q, want the prior generic diagnostic", message, info.Title, info.Hint)
		}
	}
}
