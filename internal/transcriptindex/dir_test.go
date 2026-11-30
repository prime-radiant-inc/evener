package transcriptindex

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestPruneSupersededSidecarsHoldsTheLockAcrossDeletion pins the reclaim
// race: the final age/idleness recheck and the deletion must run under the same
// nonblocking lock, or a projection waking between them can have its freshly
// written sidecar deleted underneath it.
func TestPruneSupersededSidecarsHoldsTheLockAcrossDeletion(t *testing.T) {
	parent := t.TempDir()
	path := filepath.Join(parent, "session.transcript.jsonl")
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(parent, "session.transcript.jsonl.index-deadbeef")
	if err := os.MkdirAll(filepath.Join(dir, "build"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		lockFileName:      "",
		currentFileName:   "build\n",
		"build/meta.json": "{}",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	old := time.Now().Add(-2 * supersededGrace)
	if err := filepath.WalkDir(dir, func(filePath string, _ os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Chtimes(filePath, old, old)
	}); err != nil {
		t.Fatal(err)
	}

	lockedDuringPrune := false
	testWhilePruningSuperseded = func(candidate string) {
		if candidate != dir {
			return
		}
		f, err := os.OpenFile(filepath.Join(candidate, lockFileName), os.O_RDWR, 0o600)
		if err != nil {
			t.Errorf("open sidecar lock: %v", err)
			return
		}
		defer func() { _ = f.Close() }()
		if err := lockFileTry(f, true); err == nil {
			_ = unlockFile(f)
			t.Error("concurrent lock attempt succeeded during pruning; the lock was not held across deletion")
			return
		}
		lockedDuringPrune = true
	}
	t.Cleanup(func() { testWhilePruningSuperseded = nil })

	x := &Index{path: path}
	x.pruneSupersededSidecars([]string{dir})

	if !lockedDuringPrune {
		t.Fatal("prune never reached the held-lock probe")
	}
	if _, err := os.Stat(filepath.Join(dir, currentFileName)); !os.IsNotExist(err) {
		t.Fatalf("CURRENT still exists after pruning: err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, lockFileName)); err != nil {
		t.Fatalf("lock file disappeared after pruning: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "build")); !os.IsNotExist(err) {
		t.Fatalf("build directory survived pruning: err = %v", err)
	}
}
