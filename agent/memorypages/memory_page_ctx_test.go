package memorypages

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
)

func TestListMemoryPagesCtxPropagatesCancellation(t *testing.T) {
	t.Parallel()
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	defer env.Cleanup()
	if err := os.WriteFile(filepath.Join(env.RootDir, "page.md"), []byte("# page\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Allowing both the initial and per-entry checks cancels inside the last
	// page read. No later iteration can catch a swallowed cancellation.
	for _, allow := range []int32{0, 2} {
		ctx := &agenttest.CountdownContext{Context: t.Context(), Allow: allow}
		pages, err := ListPagesCtx(ctx, env)
		if !errors.Is(err, context.Canceled) || len(pages) != 0 {
			t.Fatalf("after %d checks: ListPagesCtx = %v, %v", allow, pages, err)
		}
	}
}

// TestMemoryPageFromReadDoesNotFabricateAPageForCancellation pins the fallback
// itself: a context error is not an unreadable page, so no filename-only entry
// is fabricated from it.
func TestMemoryPageFromReadDoesNotFabricateAPageForCancellation(t *testing.T) {
	t.Parallel()
	if _, ok := PageFromRead("page.md", nil, context.Canceled, time.Time{}); ok {
		t.Fatal("PageFromRead fabricated a page entry for a context error")
	}
	if _, ok := PageFromRead("page.md", nil, context.DeadlineExceeded, time.Time{}); ok {
		t.Fatal("PageFromRead fabricated a page entry for a deadline error")
	}
}
