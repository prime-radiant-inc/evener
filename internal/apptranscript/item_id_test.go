package apptranscript

import (
	"fmt"
	"testing"
)

// TestTurnItemIDsMatchSprintf pins the byte-identical IDs the projection has
// always minted: item IDs are wire contract tokens the client uses for stable
// identity across projections.
func TestTurnItemIDsMatchSprintf(t *testing.T) {
	t.Parallel()
	for _, n := range []int{0, 1, 7, 12, 99, 100, 999, 123456} {
		if got, want := turnItemID("item_user_", n), fmt.Sprintf("item_user_%d", n); got != want {
			t.Fatalf("turnItemID(%d) = %q, want %q", n, got, want)
		}
		if got, want := turnItemID("turn_", n), fmt.Sprintf("turn_%d", n); got != want {
			t.Fatalf("turnItemID turn(%d) = %q, want %q", n, got, want)
		}
		for _, m := range []int{0, 3, 42, 1000} {
			if got, want := turnPartItemID("item_assistant_", n, m), fmt.Sprintf("item_assistant_%d_%d", n, m); got != want {
				t.Fatalf("turnPartItemID(%d, %d) = %q, want %q", n, m, got, want)
			}
		}
	}
	if got, want := turnPartItemID(quietYieldItemIDPrefix, 5, 2), fmt.Sprintf("item_%s_%d_%d", "quiet_yield", 5, 2); got != want {
		t.Fatalf("quiet-yield item ID = %q, want %q", got, want)
	}
}
