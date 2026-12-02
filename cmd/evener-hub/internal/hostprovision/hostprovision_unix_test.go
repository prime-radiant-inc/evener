//go:build unix

package hostprovision

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestUserSkills_RejectsFIFO(t *testing.T) {
	root := t.TempDir()
	skillsRoot := filepath.Join(root, "skills")
	writeSkill(t, skillsRoot, "fifo", map[string]string{"SKILL.md": "# fifo"})
	fifo := filepath.Join(skillsRoot, "fifo", "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	if _, err := ReadUserSkills(root); err == nil {
		t.Fatalf("ReadUserSkills accepted a FIFO inside a skill tree")
	}

	applyRoot := t.TempDir()
	if _, err := os.Stat(filepath.Join(applyRoot, "skills")); err == nil {
		t.Fatalf("test root unexpectedly already holds a skills directory")
	}
}
