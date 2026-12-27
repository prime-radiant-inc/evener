//go:build linux || darwin

package memorypages

import (
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
)

// A FIFO named like a page is not a page: reading it would block.
func TestListMemoryPagesSkipsFIFO(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	env, err := execenv.NewConfinedFileEnvironment(root, "scope")
	if err != nil {
		t.Fatal(err)
	}
	defer env.Cleanup()
	agenttest.MkfifoAt(t, filepath.Join(root, "scope", "x.md"))
	type listResult struct {
		pages []Page
		err   error
	}
	// TRIPWIRE: page listing refuses a FIFO page in milliseconds; without a bound a regressed FIFO read would hang the whole test binary.
	got := agenttest.WithinFIFODeadline(t, 10*time.Second, "listMemoryPages(FIFO page)", func() listResult {
		pages, err := listMemoryPages(env)
		return listResult{pages: pages, err: err}
	})
	pages, err := got.pages, got.err
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) != 0 {
		t.Fatalf("pages=%+v want none", pages)
	}
}
