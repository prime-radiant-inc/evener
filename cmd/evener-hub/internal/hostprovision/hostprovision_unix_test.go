//go:build unix

package hostprovision

import (
	"path/filepath"
	"syscall"
	"testing"
)

func TestUserSkills_RejectsFIFO(t *testing.T) {
	root := t.TempDir()
	skillsRoot := filepath.Join(root, "skills")
	writeSkill(t, skillsRoot, "healthy", map[string]string{"SKILL.md": "# healthy"})
	writeSkill(t, skillsRoot, "fifo", map[string]string{"SKILL.md": "# fifo"})
	fifo := filepath.Join(skillsRoot, "fifo", "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	loaded, warnings, err := ReadUserSkills(root)
	if err != nil {
		t.Fatalf("ReadUserSkills: %v", err)
	}
	if len(loaded) != 1 || loaded[0].Name != "healthy" {
		t.Fatalf("healthy sibling was hidden by a FIFO skill: %+v", loaded)
	}
	if len(warnings) == 0 {
		t.Fatalf("FIFO skill produced no warning")
	}
}
