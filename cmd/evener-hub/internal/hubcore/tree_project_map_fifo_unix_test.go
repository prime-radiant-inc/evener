//go:build unix

package hubcore

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// TestProjectMapCacheFifoPointerDoesNotHangCapture proves a named pipe
// swapped in where a worktree's pointer file was cannot hang the capture:
// the guarded pointer reader refuses it, the cached answer misses, and the
// fresh resolution fails exactly as an uncached capture's would.
func TestProjectMapCacheFifoPointerDoesNotHangCapture(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	if err := makeRepoRootAt(root); err != nil {
		t.Fatal(err)
	}
	lane := filepath.Join(base, "lane")
	if err := makeLinkedWorktreeAt(lane, root, "w1"); err != nil {
		t.Fatal(err)
	}
	metas := projectMapCacheMetas(lane)
	cache := NewProjectMapCache()
	if _, ok := cache.ResolveProjectMap(metas, nil)[lane]; !ok {
		t.Fatal("first capture omitted the linked worktree")
	}
	pointerPath := filepath.Join(lane, ".git")
	if err := os.Remove(pointerPath); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(pointerPath, 0o644); err != nil {
		t.Fatal(err)
	}
	second := cache.ResolveProjectMap(metas, nil)
	if _, ok := second[lane]; ok {
		t.Fatalf("FIFO pointer replayed a cached entry: %#v", second[lane])
	}
}
