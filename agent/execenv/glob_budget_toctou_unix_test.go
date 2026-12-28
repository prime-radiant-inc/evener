//go:build linux || darwin

package execenv

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
)

// TestSandboxedGrepWalkCarriesTheEntriesRefusalFromAnOversizedDirectory is
// the sandboxed counterpart: the sandboxed grep shares the single-walk shape
// — rule discovery rides the same secureBrowseWalkDir traversal — so a
// directory holding more entries than maxGlobDirEntries raises the entries
// refusal from inside the walk itself, and the refusal must be carried out,
// not swallowed as an unreadable entry. The fixture is oversized from the
// start: the entries bound is a static property of the directory listing, so
// no growth stub is needed to reach it.
// Not parallel: it lowers maxGlobDirEntries.
func TestSandboxedGrepWalkCarriesTheEntriesRefusalFromAnOversizedDirectory(t *testing.T) {
	env, _, worktree := sandboxedEnv(t, sandbox.ModeReadOnly)

	const fileCount = 28
	for i := range fileCount {
		p := filepath.Join(worktree, fmt.Sprintf("leaf%03d.txt", i))
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	const budget = 8
	stubMaxGlobDirEntries(t, budget)

	_, err := env.Grep(t.Context(), "needle", worktree, "", false, 100, "")
	budgetErr, refused := errors.AsType[*globBudgetError](err)
	if !refused {
		t.Fatalf("sandboxed Grep over a directory that grows past the entry budget of %d before the walk lists it = %v, want a *globBudgetError from grepNative's own callback guard", budget, err)
	}
	if budgetErr.kind != budgetEntries {
		t.Fatalf("globBudgetError.kind = %v, want budgetEntries", budgetErr.kind)
	}
	if budgetErr.op != "grep" {
		t.Fatalf("globBudgetError.op = %q, want %q", budgetErr.op, "grep")
	}
}
