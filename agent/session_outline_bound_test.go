package agent

import (
	"strings"
	"testing"
)

// A single outline line wider than the whole budget leaves no room for any
// line: the output keeps none of them, reports the one it dropped, and still
// fits the budget.
func TestBoundOutlineElidesASingleLineWiderThanTheBudget(t *testing.T) {
	t.Parallel()
	content, truncated, elided := boundOutline([]string{strings.Repeat("x", convBudgetChars+1)})
	if !truncated || elided != 1 {
		t.Fatalf("boundOutline = truncated:%v elided:%d, want truncated with 1 elided", truncated, elided)
	}
	if strings.Contains(content, "x") {
		t.Fatalf("an oversized line was kept: %d runes", len([]rune(content)))
	}
	if got := len([]rune(content)); got > convBudgetChars {
		t.Fatalf("content is %d runes, over the %d budget", got, convBudgetChars)
	}
}
