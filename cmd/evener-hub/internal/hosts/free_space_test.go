//go:build darwin || linux

package hosts

import (
	"os"
	"path/filepath"
	"testing"
)

func TestHostStateRootFreeSpaceAnswersRealDirectories(t *testing.T) {
	dir := t.TempDir()
	free, err := StateRootFreeSpace(dir)
	if err != nil {
		t.Fatalf("StateRootFreeSpace(%s): %v", dir, err)
	}
	if free == 0 {
		t.Fatalf("StateRootFreeSpace(%s) = 0, want the directory's available bytes", dir)
	}
	if _, err := StateRootFreeSpace(filepath.Join(dir, "missing")); err == nil {
		t.Fatal("StateRootFreeSpace answered for a missing path")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatalf("the probe mutated its input: %v", err)
	}
}
