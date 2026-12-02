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

func TestUserCommands_SymlinkIsReadAndBrokenLinksWarn(t *testing.T) {
	root := t.TempDir()
	commandsRoot := filepath.Join(root, "commands")
	if err := os.MkdirAll(commandsRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	dotfiles := t.TempDir()
	linkedBody := "symlinked command body\n"
	linkedTarget := filepath.Join(dotfiles, "linked.md")
	if err := os.WriteFile(linkedTarget, []byte(linkedBody), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(linkedTarget, filepath.Join(commandsRoot, "linked.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dotfiles, "missing.md"), filepath.Join(commandsRoot, "broken.md")); err != nil {
		t.Fatal(err)
	}
	targetDir := t.TempDir()
	if err := os.Symlink(targetDir, filepath.Join(commandsRoot, "directory.md")); err != nil {
		t.Fatal(err)
	}

	commands, warnings, err := ReadUserCommands(root)
	if err != nil {
		t.Fatalf("ReadUserCommands: %v", err)
	}
	if len(commands) != 1 || commands[0].Name != "linked" {
		t.Fatalf("ReadUserCommands = %+v, want the symlinked command", commands)
	}
	if commands[0].SHA256 != SHA256Hex([]byte(linkedBody)) {
		t.Errorf("symlinked command digest = %q, want the target's digest", commands[0].SHA256)
	}
	if len(warnings) < 2 {
		t.Fatalf("broken and directory symlinks produced %d warnings, want at least 2", len(warnings))
	}
}

func TestUserSkills_OverwritePreservesSkillSymlink(t *testing.T) {
	root := t.TempDir()
	skillsRoot := filepath.Join(root, "skills")
	if err := os.MkdirAll(skillsRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	dotfiles := t.TempDir()
	writeSkill(t, dotfiles, "review", map[string]string{"SKILL.md": "# old"})
	target := filepath.Join(dotfiles, "review")
	dest := filepath.Join(skillsRoot, "review")
	if err := os.Symlink(target, dest); err != nil {
		t.Fatal(err)
	}

	outcomes, err := ApplyUserSkills(root, []SkillWrite{{
		Name:  "review",
		Files: []SkillFile{{RelPath: "SKILL.md", Content: []byte("# skipped")}},
	}})
	if err != nil {
		t.Fatalf("ApplyUserSkills without overwrite: %v", err)
	}
	if outcomes[0].Action != "skipped" {
		t.Fatalf("non-overwrite action = %q, want skipped", outcomes[0].Action)
	}
	if got, err := os.ReadFile(filepath.Join(target, "SKILL.md")); err != nil || string(got) != "# old" {
		t.Fatalf("skipped overwrite changed the target: %q err=%v", got, err)
	}

	outcomes, err = ApplyUserSkills(root, []SkillWrite{{
		Name:      "review",
		Files:     []SkillFile{{RelPath: "SKILL.md", Content: []byte("# new")}},
		Overwrite: true,
	}})
	if err != nil {
		t.Fatalf("ApplyUserSkills overwrite: %v", err)
	}
	if outcomes[0].Action != "updated" {
		t.Fatalf("overwrite action = %q, want updated", outcomes[0].Action)
	}
	linkInfo, err := os.Lstat(dest)
	if err != nil {
		t.Fatalf("lstat skill link: %v", err)
	}
	if linkInfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("skill symlink was replaced by mode %v", linkInfo.Mode())
	}
	if resolved, err := os.Readlink(dest); err != nil || resolved != target {
		t.Fatalf("skill symlink target = %q err=%v, want %q", resolved, err, target)
	}
	if got, err := os.ReadFile(filepath.Join(target, "SKILL.md")); err != nil || string(got) != "# new" {
		t.Fatalf("overwrite did not land in the symlink target: %q err=%v", got, err)
	}
	entries, err := os.ReadDir(dotfiles)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != "review" {
			t.Errorf("staging or backup entry %q left beside the symlink target", entry.Name())
		}
	}

	brokenDest := filepath.Join(skillsRoot, "broken")
	brokenTarget := filepath.Join(dotfiles, "missing")
	if err := os.Symlink(brokenTarget, brokenDest); err != nil {
		t.Fatal(err)
	}
	outcomes, err = ApplyUserSkills(root, []SkillWrite{{
		Name:      "broken",
		Files:     []SkillFile{{RelPath: "SKILL.md", Content: []byte("# broken")}},
		Overwrite: true,
	}})
	if err != nil {
		t.Fatalf("ApplyUserSkills broken symlink: %v", err)
	}
	if outcomes[0].Action != "failed" {
		t.Fatalf("broken symlink action = %q, want failed", outcomes[0].Action)
	}
	brokenInfo, err := os.Lstat(brokenDest)
	if err != nil {
		t.Fatalf("broken skill symlink was removed: %v", err)
	}
	if brokenInfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("broken skill symlink was replaced by mode %v", brokenInfo.Mode())
	}
	if resolved, err := os.Readlink(brokenDest); err != nil || resolved != brokenTarget {
		t.Fatalf("broken skill symlink target = %q err=%v, want %q", resolved, err, brokenTarget)
	}
}

// A user skill that is a Git checkout is the user's own work: overwriting it
// would swap it out and delete .git with its local commits. The refusal leaves
// the checkout and its symlink intact while a sibling skill in the same batch
// still applies.
func TestUserSkills_OverwriteRefusesSymlinkedGitCheckout(t *testing.T) {
	root := t.TempDir()
	skillsRoot := filepath.Join(root, "skills")
	if err := os.MkdirAll(skillsRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(t.TempDir(), "checkout")
	writeSkill(t, filepath.Dir(repo), "checkout", map[string]string{"SKILL.md": "# old"})
	writeSkill(t, repo, ".git", map[string]string{"HEAD": "ref: refs/heads/main\n"})
	dest := filepath.Join(skillsRoot, "linked-git")
	if err := os.Symlink(repo, dest); err != nil {
		t.Fatal(err)
	}

	outcomes, err := ApplyUserSkills(root, []SkillWrite{
		{Name: "linked-git", Files: []SkillFile{{RelPath: "SKILL.md", Content: []byte("# new")}}, Overwrite: true},
		{Name: "other-skill", Files: []SkillFile{{RelPath: "SKILL.md", Content: []byte("# other")}}},
	})
	if err != nil {
		t.Fatalf("ApplyUserSkills: %v", err)
	}
	byName := outcomesByName(t, outcomes)
	if got := byName["linked-git"].Action; got != "failed" {
		t.Fatalf("git checkout skill action = %q, want failed", got)
	}
	if _, err := os.Stat(filepath.Join(repo, ".git", "HEAD")); err != nil {
		t.Fatalf("git metadata was removed by the overwrite: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(repo, "SKILL.md")); err != nil || string(got) != "# old" {
		t.Fatalf("the checkout was modified: %q err=%v", got, err)
	}
	linkInfo, err := os.Lstat(dest)
	if err != nil {
		t.Fatalf("lstat skill link: %v", err)
	}
	if linkInfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("skill symlink was replaced by mode %v", linkInfo.Mode())
	}
	if resolved, err := os.Readlink(dest); err != nil || resolved != repo {
		t.Fatalf("skill symlink target = %q err=%v, want %q", resolved, err, repo)
	}
	if got := byName["other-skill"].Action; got != "added" {
		t.Fatalf("sibling skill action = %q, want added", got)
	}
}

// A worktree or submodule records .git as a file rather than a directory. That
// checkout is refused the same way, and its files stay untouched.
func TestUserSkills_OverwriteRefusesDirectGitWorktree(t *testing.T) {
	root := t.TempDir()
	skillsRoot := filepath.Join(root, "skills")
	writeSkill(t, skillsRoot, "direct-git", map[string]string{"SKILL.md": "# old"})
	gitFile := filepath.Join(skillsRoot, "direct-git", ".git")
	if err := os.WriteFile(gitFile, []byte("gitdir: /elsewhere/.git/worktrees/direct-git\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	outcomes, err := ApplyUserSkills(root, []SkillWrite{{
		Name:      "direct-git",
		Files:     []SkillFile{{RelPath: "SKILL.md", Content: []byte("# new")}},
		Overwrite: true,
	}})
	if err != nil {
		t.Fatalf("ApplyUserSkills: %v", err)
	}
	if got := outcomes[0].Action; got != "failed" {
		t.Fatalf("git worktree skill action = %q, want failed", got)
	}
	if _, err := os.Stat(gitFile); err != nil {
		t.Fatalf("git metadata was removed by the overwrite: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(skillsRoot, "direct-git", "SKILL.md")); err != nil || string(got) != "# old" {
		t.Fatalf("the worktree was modified: %q err=%v", got, err)
	}
}
