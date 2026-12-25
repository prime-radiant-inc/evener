//go:build linux || darwin

package execenv

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// projectDisk stands between confined writes and the disk, and knows what a
// power cut would leave of a file: the bytes its last sync covered.
type projectDisk struct {
	dir   string
	syncs int
	// survives holds, for each file renamed into place, what a cut right after
	// the rename leaves of it.
	survives map[string]string
	refuse   error
}

func watchProjectDisk(t *testing.T, dir string) *projectDisk {
	t.Helper()
	disk := &projectDisk{dir: dir, survives: map[string]string{}}
	syncOrig, renameOrig := secureSync, secureRenameat
	t.Cleanup(func() { secureSync, secureRenameat = syncOrig, renameOrig })
	synced := ""
	secureSync = func(fd int) error {
		disk.syncs++
		if disk.refuse != nil {
			return disk.refuse
		}
		for _, temp := range disk.temporary(t) {
			data, err := os.ReadFile(temp)
			if err != nil {
				return err
			}
			synced = string(data)
		}
		return syncOrig(fd)
	}
	secureRenameat = func(fromFd int, from string, toFd int, to string) error {
		disk.survives[to], synced = synced, ""
		return renameOrig(fromFd, from, toFd, to)
	}
	return disk
}

func (d *projectDisk) temporary(t *testing.T) []string {
	t.Helper()
	temps, err := filepath.Glob(filepath.Join(d.dir, ".evener-sbtmp-*"))
	if err != nil {
		t.Fatal(err)
	}
	return temps
}

func newProjectOnDisk(t *testing.T) (*LocalExecutionEnvironment, *projectDisk) {
	t.Helper()
	env, err := NewConfinedFileEnvironment(t.TempDir(), "project")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(env.Cleanup)
	return env, watchProjectDisk(t, env.WorkingDirectory())
}

func TestAReplacedProjectFileOutlivesAPowerCut(t *testing.T) {
	env, disk := newProjectOnDisk(t)
	if _, err := env.WriteFile("work.txt", "first draft"); err != nil {
		t.Fatal(err)
	}
	if disk.syncs != 0 {
		t.Fatalf("a new file cost %d syncs, want none", disk.syncs)
	}
	if _, err := env.WriteFile("work.txt", "second draft"); err != nil {
		t.Fatal(err)
	}
	if got := disk.survives["work.txt"]; got != "second draft" {
		t.Fatalf("a cut after the write leaves %q", got)
	}
	if _, err := env.EditFile("work.txt", "second", "third", false); err != nil {
		t.Fatal(err)
	}
	if got := disk.survives["work.txt"]; got != "third draft" {
		t.Fatalf("a cut after the edit leaves %q", got)
	}
}

func TestAProjectFileTheDiskRefusesToReplaceKeepsItsContents(t *testing.T) {
	env, disk := newProjectOnDisk(t)
	if _, err := env.WriteFile("work.txt", "first draft"); err != nil {
		t.Fatal(err)
	}
	disk.refuse = errors.New("disk refuses the sync")
	if _, err := env.WriteFile("work.txt", "second draft"); !errors.Is(err, disk.refuse) {
		t.Fatalf("write error = %v, want the disk's", err)
	}
	data, err := os.ReadFile(filepath.Join(disk.dir, "work.txt"))
	if err != nil || string(data) != "first draft" {
		t.Fatalf("file holds %q, %v; want its earlier contents", data, err)
	}
	if left := disk.temporary(t); len(left) != 0 {
		t.Fatalf("the refused write left %q", left)
	}
}
