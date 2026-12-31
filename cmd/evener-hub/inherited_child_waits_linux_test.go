//go:build linux

package hub

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/internal/testwait"
)

func inheritedChildState(pid int) (exists, zombie bool, detail string) {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, false, fmt.Sprintf("pid %d gone", pid)
		}
		return true, false, fmt.Sprintf("pid %d stat: %v", pid, err)
	}
	text := string(data)
	end := strings.LastIndexByte(text, ')')
	if end < 0 || end+2 >= len(text) {
		return true, false, fmt.Sprintf("pid %d malformed stat", pid)
	}
	state := text[end+2]
	return true, state == 'Z', fmt.Sprintf("pid %d state %c", pid, state)
}

func TestScanProcDirectChildPIDsFindsExitedDirectChild(t *testing.T) {
	// The symlink basename becomes the process comm, so /proc/<pid>/stat
	// carries a space and ')' before its closing delimiter.
	link := filepath.Join(t.TempDir(), "child ) name")
	if err := os.Symlink("/bin/sh", link); err != nil {
		t.Fatalf("symlink child: %v", err)
	}
	child := exec.Command(link, "-c", "exit 0")
	if err := child.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	t.Cleanup(func() { _ = child.Wait() })
	testwait.UntilSeen(t, "child to exit as a zombie", func() (bool, string) {
		exists, zombie, detail := inheritedChildState(child.Process.Pid)
		return exists && zombie, detail
	})
	if pids := scanProcDirectChildPIDs(os.Getpid()); !slices.Contains(pids, child.Process.Pid) {
		t.Fatalf("scanProcDirectChildPIDs(%d) = %v, missing exited direct child %d", os.Getpid(), pids, child.Process.Pid)
	}
}
