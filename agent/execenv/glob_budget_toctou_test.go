package execenv

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// growDirWithFiles adds n more files to dir, named apart from any fixture's
// own files so growth never collides with them. It exists so the TOCTOU
// probes below can turn a directory that was under the entry budget when
// ignore discovery listed it into one that is over budget by the time the
// grep walk under test lists it a second time — the concurrent-growth shape
// the per-directory guard exists for, which no fixture built up front can
// produce (ignore discovery's skip set is always a subset of the walk's, so
// it always reaches an oversized directory first on a static tree).
func growDirWithFiles(t *testing.T, dir string, n int) {
	t.Helper()
	for i := range n {
		p := filepath.Join(dir, fmt.Sprintf("grown%04d.txt", i))
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestGrepWalkCarriesTheEntriesRefusalWhenADirectoryGrowsPastTheEntryBound
// forces the concurrent-growth case that no static fixture can produce. Rule
// discovery rides grepNative's one walk, so a directory that was in budget
// when the environment was built but grows past maxGlobDirEntries before the
// walk lists it raises the entries refusal from inside the walk itself. This
// stubs grepWalk to grow the walk root just before the real fs.WalkDir runs,
// so the now-oversized root's ReadDir raises the refusal from within
// grepNative's own callback — a pass here can only mean the callback carried
// it out instead of swallowing it as an unreadable entry.
func TestGrepWalkCarriesTheEntriesRefusalWhenADirectoryGrowsPastTheEntryBound(t *testing.T) {
	const fileCount = 3
	root := flatEntriesFixture(t, fileCount)

	const budget = 8
	stubMaxGlobDirEntries(t, budget)

	walk := grepWalk
	grepWalk = func(fsys fs.FS, name string, fn fs.WalkDirFunc) error {
		growDirWithFiles(t, root, 20)
		return walk(fsys, name, fn)
	}
	t.Cleanup(func() { grepWalk = walk })

	_, err := NewLocalExecutionEnvironment(root).grepNative(t.Context(), "needle", root, "", false, 100, "")
	budgetErr, refused := errors.AsType[*globBudgetError](err)
	if !refused {
		t.Fatalf("grepNative over a directory that grows past the entry budget of %d before the walk lists it = %v, want a *globBudgetError carried by grepNative's own callback guard", budget, err)
	}
	if budgetErr.kind != budgetEntries {
		t.Fatalf("globBudgetError.kind = %v, want budgetEntries", budgetErr.kind)
	}
	if budgetErr.op != "grep" {
		t.Fatalf("globBudgetError.op = %q, want %q", budgetErr.op, "grep")
	}
}
