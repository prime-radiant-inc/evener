//go:build unix

package hostprovision

import (
	"encoding/json"
	"errors"
	"io/fs"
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

func assertSymlinkTarget(t *testing.T, path, want string) {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat %s: %v", path, err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("%s was replaced by mode %v", path, info.Mode())
	}
	if got, err := os.Readlink(path); err != nil || got != want {
		t.Fatalf("%s target = %q err=%v, want %q", path, got, err, want)
	}
}

// A dangling dotfiles symlink is the user's managed link whose target is
// unavailable. Publishing at the link would replace the link itself and sever
// the dotfiles wiring, so both writers refuse and leave the link intact.
func TestResolveWriteTarget_RefusesDanglingMCPAndCommandSymlinks(t *testing.T) {
	root := t.TempDir()
	dotfiles := t.TempDir()

	mcpPath := filepath.Join(root, "mcp.json")
	mcpTarget := filepath.Join(dotfiles, "mcp.json")
	if err := os.Symlink(mcpTarget, mcpPath); err != nil {
		t.Fatal(err)
	}
	if _, err := MergeGlobalMCPServers(root, []MCPServerUpdate{{
		Name:    "linked",
		RawJSON: json.RawMessage(`{"command":"linked"}`),
	}}); err == nil {
		t.Fatalf("MergeGlobalMCPServers over a dangling symlink reported success")
	}
	assertSymlinkTarget(t, mcpPath, mcpTarget)
	if _, err := os.Lstat(mcpTarget); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("mcp.json symlink target was created: err=%v", err)
	}

	commandsRoot := filepath.Join(root, "commands")
	if err := os.MkdirAll(commandsRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	commandPath := filepath.Join(commandsRoot, "hello.md")
	commandTarget := filepath.Join(dotfiles, "hello.md")
	if err := os.Symlink(commandTarget, commandPath); err != nil {
		t.Fatal(err)
	}
	outcomes, err := ApplyUserCommands(root, []CommandWrite{{
		Name:    "hello",
		Content: "linked command body\n",
	}})
	if err != nil {
		t.Fatalf("ApplyUserCommands: %v", err)
	}
	if got := outcomes[0].Action; got != ActionFailed {
		t.Fatalf("command action = %q, want failed", got)
	}
	assertSymlinkTarget(t, commandPath, commandTarget)
	if _, err := os.Lstat(commandTarget); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("command symlink target was created: err=%v", err)
	}
}

// Runtime discovery reads a skill's root SKILL.md through a symlink to a
// regular file. Provisioning accepts exactly that one link and keeps rejecting
// every other link inside the tree.
func TestUserSkills_LinkedRootManifestReadAndOtherSymlinksRejected(t *testing.T) {
	newSkillDir := func(t *testing.T, root, name string) string {
		t.Helper()
		dir := filepath.Join(root, "skills", name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	requireSkipped := func(t *testing.T, loaded []LocalSkill, warnings []string, name string) {
		t.Helper()
		for _, skill := range loaded {
			if skill.Name == name {
				t.Errorf("skill %q was loaded with an invalid manifest", name)
			}
		}
		if len(warnings) == 0 {
			t.Errorf("skill %q was skipped without a warning", name)
		}
	}

	t.Run("linked root manifest is read", func(t *testing.T) {
		root := t.TempDir()
		dir := newSkillDir(t, root, "linked-manifest")
		manifestBody := "# linked manifest\n"
		notesBody := "# notes\n"
		manifestTarget := filepath.Join(t.TempDir(), "SKILL.md")
		if err := os.WriteFile(manifestTarget, []byte(manifestBody), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "notes.md"), []byte(notesBody), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(manifestTarget, filepath.Join(dir, "SKILL.md")); err != nil {
			t.Fatal(err)
		}

		loaded, warnings, err := ReadUserSkills(root)
		if err != nil {
			t.Fatalf("ReadUserSkills: %v", err)
		}
		if len(warnings) != 0 {
			t.Fatalf("warnings = %v, want none", warnings)
		}
		wantDigest := skillDigest([]SkillFile{
			{RelPath: "SKILL.md", SHA256: SHA256Hex([]byte(manifestBody))},
			{RelPath: "notes.md", SHA256: SHA256Hex([]byte(notesBody))},
		})
		if len(loaded) != 1 || loaded[0].Name != "linked-manifest" {
			t.Fatalf("loaded = %+v, want the linked-manifest skill", loaded)
		}
		if loaded[0].SHA256 != wantDigest {
			t.Errorf("skill digest = %q, want %q", loaded[0].SHA256, wantDigest)
		}
	})

	t.Run("broken manifest symlink is rejected", func(t *testing.T) {
		root := t.TempDir()
		dir := newSkillDir(t, root, "broken-manifest")
		if err := os.Symlink(filepath.Join(t.TempDir(), "missing.md"), filepath.Join(dir, "SKILL.md")); err != nil {
			t.Fatal(err)
		}
		loaded, warnings, err := ReadUserSkills(root)
		if err != nil {
			t.Fatalf("ReadUserSkills: %v", err)
		}
		requireSkipped(t, loaded, warnings, "broken-manifest")
	})

	t.Run("manifest symlink to a directory is rejected", func(t *testing.T) {
		root := t.TempDir()
		dir := newSkillDir(t, root, "directory-manifest")
		if err := os.Symlink(t.TempDir(), filepath.Join(dir, "SKILL.md")); err != nil {
			t.Fatal(err)
		}
		loaded, warnings, err := ReadUserSkills(root)
		if err != nil {
			t.Fatalf("ReadUserSkills: %v", err)
		}
		requireSkipped(t, loaded, warnings, "directory-manifest")
	})

	t.Run("oversized manifest symlink is rejected", func(t *testing.T) {
		root := t.TempDir()
		dir := newSkillDir(t, root, "oversize-manifest")
		big := filepath.Join(t.TempDir(), "SKILL.md")
		if err := os.WriteFile(big, make([]byte, MaxSkillFileBytes+1), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(big, filepath.Join(dir, "SKILL.md")); err != nil {
			t.Fatal(err)
		}
		loaded, warnings, err := ReadUserSkills(root)
		if err != nil {
			t.Fatalf("ReadUserSkills: %v", err)
		}
		requireSkipped(t, loaded, warnings, "oversize-manifest")
	})

	t.Run("nested manifest symlink is rejected", func(t *testing.T) {
		root := t.TempDir()
		dir := newSkillDir(t, root, "nested-symlink")
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("# nested"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "SKILL.md")
		if err := os.WriteFile(target, []byte("# linked"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, "sub", "SKILL.md")); err != nil {
			t.Fatal(err)
		}
		loaded, warnings, err := ReadUserSkills(root)
		if err != nil {
			t.Fatalf("ReadUserSkills: %v", err)
		}
		requireSkipped(t, loaded, warnings, "nested-symlink")
	})

	t.Run("non-manifest symlink is rejected", func(t *testing.T) {
		root := t.TempDir()
		dir := newSkillDir(t, root, "extra-symlink")
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("# extra"), 0o644); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(t.TempDir(), "extra.md")
		if err := os.WriteFile(target, []byte("# extra"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, "extra.md")); err != nil {
			t.Fatal(err)
		}
		loaded, warnings, err := ReadUserSkills(root)
		if err != nil {
			t.Fatalf("ReadUserSkills: %v", err)
		}
		requireSkipped(t, loaded, warnings, "extra-symlink")
	})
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

// A dotfiles-managed root SKILL.md is the user's link. An overwrite that only
// changes a sibling file keeps the link when the manifest bytes are unchanged,
// and refuses the whole skill when the incoming manifest would replace it,
// while the other skills in the batch still apply.
func TestUserSkills_OverwritePreservesUnchangedLinkedManifestAndRefusesChanged(t *testing.T) {
	t.Run("unchanged linked manifest is preserved", func(t *testing.T) {
		root := t.TempDir()
		skillsRoot := filepath.Join(root, "skills")
		dotfiles := t.TempDir()
		manifestTarget := filepath.Join(dotfiles, "SKILL.md")
		if err := os.WriteFile(manifestTarget, []byte("# same"), 0o644); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(skillsRoot, "linked-manifest")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "notes.md"), []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(manifestTarget, filepath.Join(dir, "SKILL.md")); err != nil {
			t.Fatal(err)
		}

		outcomes, err := ApplyUserSkills(root, []SkillWrite{{
			Name: "linked-manifest",
			Files: []SkillFile{
				{RelPath: "SKILL.md", Content: []byte("# same")},
				{RelPath: "notes.md", Content: []byte("new")},
			},
			Overwrite: true,
		}})
		if err != nil {
			t.Fatalf("ApplyUserSkills: %v", err)
		}
		if got := outcomes[0].Action; got != "updated" {
			t.Fatalf("action = %q, want updated", got)
		}
		assertSymlinkTarget(t, filepath.Join(dir, "SKILL.md"), manifestTarget)
		if got, err := os.ReadFile(manifestTarget); err != nil || string(got) != "# same" {
			t.Fatalf("linked manifest target = %q err=%v, want the unchanged bytes", got, err)
		}
		if got, err := os.ReadFile(filepath.Join(dir, "notes.md")); err != nil || string(got) != "new" {
			t.Fatalf("notes.md = %q err=%v, want the overwritten bytes", got, err)
		}
		entries, err := os.ReadDir(dotfiles)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if entry.Name() != "SKILL.md" {
				t.Errorf("staging or backup entry %q left beside the linked manifest", entry.Name())
			}
		}
	})

	t.Run("changed linked manifest refuses and leaves siblings", func(t *testing.T) {
		root := t.TempDir()
		skillsRoot := filepath.Join(root, "skills")
		dotfiles := t.TempDir()
		manifestTarget := filepath.Join(dotfiles, "SKILL.md")
		if err := os.WriteFile(manifestTarget, []byte("# old"), 0o644); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(skillsRoot, "linked-manifest-changed")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "notes.md"), []byte("keep"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(manifestTarget, filepath.Join(dir, "SKILL.md")); err != nil {
			t.Fatal(err)
		}

		outcomes, err := ApplyUserSkills(root, []SkillWrite{
			{Name: "linked-manifest-changed", Files: []SkillFile{{RelPath: "SKILL.md", Content: []byte("# different")}}, Overwrite: true},
			{Name: "other-skill", Files: []SkillFile{{RelPath: "SKILL.md", Content: []byte("# other")}}},
		})
		if err != nil {
			t.Fatalf("ApplyUserSkills: %v", err)
		}
		byName := outcomesByName(t, outcomes)
		if got := byName["linked-manifest-changed"].Action; got != "failed" {
			t.Fatalf("changed linked manifest action = %q, want failed", got)
		}
		assertSymlinkTarget(t, filepath.Join(dir, "SKILL.md"), manifestTarget)
		if got, err := os.ReadFile(manifestTarget); err != nil || string(got) != "# old" {
			t.Fatalf("refused overwrite changed the linked manifest: %q err=%v", got, err)
		}
		if got, err := os.ReadFile(filepath.Join(dir, "notes.md")); err != nil || string(got) != "keep" {
			t.Fatalf("refused overwrite changed the skill directory: %q err=%v", got, err)
		}
		if got := byName["other-skill"].Action; got != "added" {
			t.Fatalf("sibling skill action = %q, want added", got)
		}
		if got, err := os.ReadFile(filepath.Join(skillsRoot, "other-skill", "SKILL.md")); err != nil || string(got) != "# other" {
			t.Fatalf("sibling skill = %q err=%v, want it applied", got, err)
		}
	})
}
