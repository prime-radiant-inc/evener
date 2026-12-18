//go:build unix

package sandbox

import (
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"
)

// gitPointerStallTripwire bounds sandbox classification of a FIFO .git entry.
// A regular pointer classifies in microseconds; anything near this is the
// blocked open the finding names.
const gitPointerStallTripwire = 10 * time.Second

// gitMetadataStallTripwire bounds a git metadata read that must answer without
// blocking on a special file. A regular file answers in microseconds.
const gitMetadataStallTripwire = 2 * time.Second

// TestGitMetadataReadsDoNotBlockOnSpecialFiles covers the config reads that a
// workspace-controlled repository can redirect at a FIFO. Each must answer
// (with an error) instead of blocking classification.
func TestGitMetadataReadsDoNotBlockOnSpecialFiles(t *testing.T) {
	cases := []struct {
		name    string
		fixture func(t *testing.T) (dir, fifo string)
	}{
		{
			name: "registration config",
			fixture: func(t *testing.T) (string, string) {
				dir := clean(t.TempDir())
				if err := os.MkdirAll(filepath.Join(dir, ".git", "modules"), 0o755); err != nil {
					t.Fatal(err)
				}
				return dir, filepath.Join(dir, ".git", "config")
			},
		},
		{
			name: "submodule config",
			fixture: func(t *testing.T) (string, string) {
				dir := clean(t.TempDir())
				moduleDir := filepath.Join(dir, ".git", "modules", "sub")
				if err := os.MkdirAll(moduleDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, ".git", "config"), nil, 0o644); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(moduleDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				return dir, filepath.Join(moduleDir, "config")
			},
		},
		{
			name: "include target",
			fixture: func(t *testing.T) (string, string) {
				dir := clean(t.TempDir())
				if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o755); err != nil {
					t.Fatal(err)
				}
				fifo := filepath.Join(dir, "include.fifo")
				if err := os.WriteFile(filepath.Join(dir, ".git", "config"), []byte("[include]\n\tpath = "+fifo+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				return dir, fifo
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir, fifo := tc.fixture(t)
			if err := os.MkdirAll(filepath.Dir(fifo), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := syscall.Mkfifo(fifo, 0o600); err != nil {
				t.Skipf("named pipes unavailable here: %v", err)
			}
			var releaseOnce sync.Once
			release := func() {
				releaseOnce.Do(func() {
					if f, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
						_ = f.Close()
					}
				})
			}
			done := make(chan error, 1)
			go func() {
				_, err := ClassifyWorkspace(dir, nil)
				done <- err
			}()
			select {
			case <-done:
				release()
			case <-time.After(gitMetadataStallTripwire):
				release()
				t.Fatal("git metadata read blocked on a special file")
			}
		})
	}
}

// TestClassifyWorkspaceDoesNotBlockOnAFIFOPointer pins that sandbox policy
// classification answers instead of blocking when a workspace-controlled .git
// entry is not a regular file.
func TestClassifyWorkspaceDoesNotBlockOnAFIFOPointer(t *testing.T) {
	dir := clean(t.TempDir())
	fifoPath := filepath.Join(dir, ".git")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Skipf("named pipes unavailable here: %v", err)
	}
	// A readerless FIFO is the stall: a blocking open of the read end waits
	// for a writer that never comes. The tripwire attaches a writer on failure
	// so the parked goroutine is released and the package can exit cleanly.
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			if f, err := os.OpenFile(fifoPath, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
				_ = f.Close()
			}
		})
	}

	done := make(chan error, 1)
	go func() {
		_, err := ClassifyWorkspace(dir, nil)
		done <- err
	}()
	select {
	case err := <-done:
		release()
		if err == nil {
			t.Fatal("classified a FIFO .git entry; it must be refused")
		}
	case <-time.After(gitPointerStallTripwire): // TRIPWIRE: the pointer read blocked
		release()
		t.Fatal("sandbox classification blocked on a FIFO .git entry")
	}
}
