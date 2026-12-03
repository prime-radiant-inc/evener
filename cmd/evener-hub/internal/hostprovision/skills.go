package hostprovision

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"primeradiant.com/evener/execsupport/fsatomic"
)

// SkillFile is one file in a skill. Read results carry RelPath, Executable,
// and SHA256; write payloads also carry Content.
type SkillFile struct {
	RelPath    string
	Executable bool
	SHA256     string
	Content    []byte
}

// LocalSkill is one discovered skill directory and its deterministic digest.
type LocalSkill struct {
	Name   string
	SHA256 string
}

// SkillWrite is one incoming skill directory.
type SkillWrite struct {
	Name      string
	Files     []SkillFile
	Overwrite bool
}

// ReadUserSkills lists the immediate child directories of <configRoot>/skills
// that contain a SKILL.md. An immediate-child directory symlink is followed,
// matching agent/skill/candidate.go; symlinks inside a skill, special files,
// oversized files, too many files, and paths deeper than MaxSkillDepth are
// rejected for that skill only, with a warning, so one broken skill never
// hides healthy siblings. .git directories and files are skipped so git-backed
// local skills transfer without VCS metadata. Each digest covers the sorted (relPath, executable,
// fileSHA256) tuples and is computed without returning file bodies.
func ReadUserSkills(configRoot string) ([]LocalSkill, []string, error) {
	root := filepath.Join(configRoot, "skills")
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read skills directory: %w", err)
	}

	var skills []LocalSkill
	var warnings []string
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".provision-") {
			continue
		}
		isDir, dirErr := immediateChildDirectory(root, entry)
		if dirErr != nil {
			warnings = append(warnings, fmt.Sprintf("skill %q: %v", name, dirErr))
			continue
		}
		if !isDir {
			continue
		}
		if !validSkillName(name) {
			warnings = append(warnings, fmt.Sprintf("skill %q: name must be a single path component using [A-Za-z0-9._-]", name))
			continue
		}
		walkRoot := filepath.Join(root, name)
		if entry.Type()&os.ModeSymlink != 0 {
			walkRoot, dirErr = filepath.EvalSymlinks(walkRoot)
			if dirErr != nil {
				warnings = append(warnings, fmt.Sprintf("skill %q: %v", name, dirErr))
				continue
			}
		}
		files, treeErr := readSkillTree(walkRoot, false)
		if treeErr != nil {
			warnings = append(warnings, fmt.Sprintf("skill %q: %v", name, treeErr))
			continue
		}
		hasManifest := false
		for _, file := range files {
			if file.RelPath == "SKILL.md" {
				hasManifest = true
				break
			}
		}
		if !hasManifest {
			continue
		}
		skills = append(skills, LocalSkill{Name: name, SHA256: skillDigest(files)})
	}
	slices.SortFunc(skills, func(a, b LocalSkill) int { return strings.Compare(a.Name, b.Name) })
	return skills, warnings, nil
}

// immediateChildDirectory accepts a real directory and a readable
// immediate-child directory symlink, resolving only to classify the child.
func immediateChildDirectory(root string, entry os.DirEntry) (bool, error) {
	if entry.IsDir() {
		return true, nil
	}
	if entry.Type()&os.ModeSymlink == 0 {
		return false, nil
	}
	info, err := os.Stat(filepath.Join(root, entry.Name()))
	if err != nil {
		return false, err
	}
	return info.IsDir(), nil
}

// ReadUserSkillFiles returns one user skill's files with their contents, for
// the provisioning payload. It applies the same admission rules as
// ReadUserSkills: an immediate-child directory symlink is followed, a root
// SKILL.md symlink is admitted, and any other symlink, special file, oversize
// file, oversize total, too many files, or too-deep path is an error rather
// than a silently partial skill.
func ReadUserSkillFiles(configRoot, name string) ([]SkillFile, error) {
	if !validSkillName(name) {
		return nil, fmt.Errorf("skill %q: name must be a single path component using [A-Za-z0-9._-]", name)
	}
	walkRoot := filepath.Join(configRoot, "skills", name)
	info, err := os.Lstat(walkRoot)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("skill %q does not exist", name)
	}
	if err != nil {
		return nil, fmt.Errorf("read skill %q: %w", name, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		walkRoot, err = filepath.EvalSymlinks(walkRoot)
		if err != nil {
			return nil, fmt.Errorf("read skill %q: %w", name, err)
		}
	}
	files, err := readSkillTree(walkRoot, true)
	if err != nil {
		return nil, fmt.Errorf("read skill %q: %w", name, err)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("skill %q has no files", name)
	}
	return files, nil
}

func readSkillTree(root string, withContent bool) ([]SkillFile, error) {
	var files []SkillFile
	var total int64
	err := filepath.WalkDir(root, func(current string, entry fs.DirEntry, walkErr error) error {
		if current == root {
			return walkErr
		}
		// Skip .git directories and worktree/submodule .git files so git-backed
		// local skills transfer cleanly without copying VCS metadata that would
		// later trip containsGitMetadata on overwrite.
		if filepath.Base(current) == ".git" {
			if entry != nil && entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, current)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if entry.IsDir() {
			return nil
		}
		var info fs.FileInfo
		if entry.Type()&os.ModeSymlink != 0 {
			if rel != "SKILL.md" {
				return fmt.Errorf("skill contains symlink %q", rel)
			}
			info, err = os.Stat(current)
		} else {
			info, err = entry.Info()
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("skill contains non-regular file %q", rel)
		}
		if err := validateSkillRelPath(rel); err != nil {
			return err
		}
		if info.Size() > MaxSkillFileBytes {
			return fmt.Errorf("skill file %q exceeds %d bytes", rel, MaxSkillFileBytes)
		}
		if len(files) >= MaxSkillFiles {
			return fmt.Errorf("skill exceeds %d files", MaxSkillFiles)
		}
		data, err := readFileLimit(current, MaxSkillFileBytes)
		if err != nil {
			return err
		}
		total += int64(len(data))
		if total > MaxSkillTotalBytes {
			return fmt.Errorf("skill exceeds %d total bytes", MaxSkillTotalBytes)
		}
		file := SkillFile{
			RelPath:    rel,
			Executable: info.Mode().Perm()&0o111 != 0,
			SHA256:     SHA256Hex(data),
		}
		if withContent {
			file.Content = data
		}
		files = append(files, file)
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(files, func(a, b SkillFile) int { return strings.Compare(a.RelPath, b.RelPath) })
	return files, nil
}

func skillDigest(files []SkillFile) string {
	h := sha256.New()
	for _, file := range files {
		h.Write([]byte(file.RelPath))
		h.Write([]byte{0})
		if file.Executable {
			h.Write([]byte{'1'})
		} else {
			h.Write([]byte{'0'})
		}
		h.Write([]byte{0})
		h.Write([]byte(file.SHA256))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ApplyUserSkills stages each incoming skill in a sibling temp directory,
// then swaps it into <configRoot>/skills/<name>. An existing destination is
// skipped unless the payload asks to overwrite; an overwrite moves the old
// directory aside first and restores it if the swap fails.
// Callers serialize concurrent remote applies.
func ApplyUserSkills(configRoot string, incoming []SkillWrite) ([]UserFileOutcome, error) {
	if len(incoming) == 0 {
		return nil, nil
	}
	root := filepath.Join(configRoot, "skills")
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("create skills directory: %w", err)
	}
	outcomes := make([]UserFileOutcome, 0, len(incoming))
	for _, skill := range incoming {
		outcomes = append(outcomes, applySkill(root, skill))
	}
	return outcomes, nil
}

func applySkill(root string, skill SkillWrite) UserFileOutcome {
	outcome := UserFileOutcome{Name: skill.Name}
	if err := validateSkillWrite(skill); err != nil {
		outcome.Action = ActionFailed
		outcome.Reason = err.Error()
		return outcome
	}
	dest := filepath.Join(root, skill.Name)
	linfo, statErr := os.Lstat(dest)
	exists := statErr == nil
	if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		outcome.Action = ActionFailed
		outcome.Reason = statErr.Error()
		return outcome
	}
	if exists && !skill.Overwrite {
		outcome.Action = ActionSkipped
		outcome.Reason = "host already has this skill; overwrite was not requested"
		return outcome
	}

	// A dotfiles skill is a symlink to the managed directory. Replace the
	// resolved target beside itself so the link stays intact and the swap is
	// atomic on the target's filesystem.
	swapDest := dest
	swapRoot := root
	if exists && skill.Overwrite && linfo.Mode()&os.ModeSymlink != 0 {
		resolved, err := filepath.EvalSymlinks(dest)
		if err != nil {
			outcome.Action = ActionFailed
			outcome.Reason = err.Error()
			return outcome
		}
		sinfo, err := os.Stat(resolved)
		if err != nil {
			outcome.Action = ActionFailed
			outcome.Reason = err.Error()
			return outcome
		}
		if !sinfo.IsDir() {
			outcome.Action = ActionFailed
			outcome.Reason = fmt.Sprintf("skill destination %q is not a directory", dest)
			return outcome
		}
		swapDest = resolved
		swapRoot = filepath.Dir(resolved)
	}

	// A Git checkout is the user's own work: refuse before .git and its commits go.
	if exists && skill.Overwrite {
		if hasGit, err := containsGitMetadata(swapDest); err != nil {
			outcome.Action = ActionFailed
			outcome.Reason = err.Error()
			return outcome
		} else if hasGit {
			outcome.Action = ActionFailed
			outcome.Reason = "skill directory contains git metadata; refusing to overwrite"
			return outcome
		}
	}

	stage, err := os.MkdirTemp(swapRoot, ".provision-*.tmp")
	if err != nil {
		outcome.Action = ActionFailed
		outcome.Reason = err.Error()
		return outcome
	}
	fail := func(err error) UserFileOutcome {
		_ = os.RemoveAll(stage)
		outcome.Action = ActionFailed
		outcome.Reason = err.Error()
		return outcome
	}
	// A root SKILL.md that is a dotfiles symlink is the user's: recreate an
	// unchanged link in the staged copy, and refuse one the payload would replace.
	preserveManifestLink := ""
	if exists && skill.Overwrite {
		manifestPath := filepath.Join(swapDest, "SKILL.md")
		minfo, lerr := os.Lstat(manifestPath)
		switch {
		case lerr == nil && minfo.Mode()&os.ModeSymlink != 0:
			linkTarget, err := os.Readlink(manifestPath)
			if err != nil {
				return fail(err)
			}
			existingManifest, err := readFileLimit(manifestPath, MaxSkillFileBytes)
			if err != nil {
				return fail(err)
			}
			sinfo, err := os.Stat(manifestPath)
			if err != nil {
				return fail(err)
			}
			if !sinfo.Mode().IsRegular() {
				return fail(errors.New("skill manifest SKILL.md is not a regular file"))
			}
			idx := slices.IndexFunc(skill.Files, func(file SkillFile) bool { return file.RelPath == "SKILL.md" })
			if idx < 0 || !bytes.Equal(skill.Files[idx].Content, existingManifest) {
				return fail(errors.New("skill manifest SKILL.md is a symlink; refusing to replace link"))
			}
			preserveManifestLink = linkTarget
		case lerr != nil && !errors.Is(lerr, fs.ErrNotExist):
			return fail(lerr)
		}
	}
	if err := stageSkillFiles(stage, skill.Files, preserveManifestLink); err != nil {
		return fail(err)
	}
	backup := ""
	if exists {
		backup, err = os.MkdirTemp(swapRoot, ".provision-backup-*.tmp")
		if err != nil {
			return fail(err)
		}
		if err := os.Remove(backup); err != nil {
			return fail(err)
		}
		if err := os.Rename(swapDest, backup); err != nil {
			return fail(err)
		}
	}
	if err := os.Rename(stage, swapDest); err != nil {
		if exists {
			_ = os.Rename(backup, swapDest)
		}
		return fail(err)
	}
	if exists {
		_ = os.RemoveAll(backup)
	}
	if exists {
		outcome.Action = ActionUpdated
	} else {
		outcome.Action = ActionAdded
	}
	return outcome
}

// containsGitMetadata reports whether dir holds a .git entry anywhere: a
// directory in a checkout or a file in a worktree or submodule.
func containsGitMetadata(dir string) (bool, error) {
	found := false
	err := filepath.WalkDir(dir, func(current string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if current != dir && entry.Name() == ".git" {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found, err
}

// stageSkillFiles writes one skill's payload into stage, which the caller
// created empty. A path that already resolves to an entry on the target
// filesystem is refused: an earlier file in the same skill whose name collides
// case-insensitively on that volume would otherwise be silently overwritten.
// When preserveManifestLink is set, the skill's root SKILL.md is staged as that
// symlink instead of a regular copy of its bytes.
func stageSkillFiles(stage string, files []SkillFile, preserveManifestLink string) error {
	for _, file := range files {
		destPath := filepath.Join(stage, filepath.FromSlash(file.RelPath))
		if err := os.MkdirAll(filepath.Dir(destPath), 0o700); err != nil {
			return err
		}
		if _, err := os.Lstat(destPath); err == nil {
			return fmt.Errorf("skill file %q collides with an existing staged path on this filesystem", file.RelPath)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if file.RelPath == "SKILL.md" && preserveManifestLink != "" {
			if err := os.Symlink(preserveManifestLink, destPath); err != nil {
				return err
			}
			continue
		}
		mode := os.FileMode(0o644)
		if file.Executable {
			mode = 0o755
		}
		if err := fsatomic.Write(destPath, file.Content, mode); err != nil {
			return err
		}
	}
	return nil
}

func validateSkillWrite(skill SkillWrite) error {
	if !validSkillName(skill.Name) {
		return errors.New("skill name must be a single path component using [A-Za-z0-9._-]")
	}
	if len(skill.Files) == 0 {
		return errors.New("skill has no files")
	}
	if len(skill.Files) > MaxSkillFiles {
		return fmt.Errorf("skill exceeds %d files", MaxSkillFiles)
	}
	seen := make(map[string]bool, len(skill.Files))
	var total int64
	for _, file := range skill.Files {
		if err := validateSkillRelPath(file.RelPath); err != nil {
			return err
		}
		if seen[file.RelPath] {
			return fmt.Errorf("skill repeats file path %q", file.RelPath)
		}
		seen[file.RelPath] = true
		if len(file.Content) > MaxSkillFileBytes {
			return fmt.Errorf("skill file %q exceeds %d bytes", file.RelPath, MaxSkillFileBytes)
		}
		total += int64(len(file.Content))
	}
	if total > MaxSkillTotalBytes {
		return fmt.Errorf("skill exceeds %d total bytes", MaxSkillTotalBytes)
	}
	for relPath := range seen {
		parts := strings.Split(relPath, "/")
		for i := 1; i < len(parts); i++ {
			if seen[strings.Join(parts[:i], "/")] {
				return fmt.Errorf("skill file path %q is both a file and a directory", relPath)
			}
		}
	}
	return nil
}

func validateSkillRelPath(rel string) error {
	if rel == "" {
		return errors.New("skill file path is empty")
	}
	if strings.Contains(rel, "\\") {
		return errors.New("skill file path must use forward slashes")
	}
	if path.IsAbs(rel) {
		return errors.New("skill file path must be relative")
	}
	if path.Clean(rel) != rel {
		return fmt.Errorf("skill file path %q is not clean", rel)
	}
	parts := strings.Split(rel, "/")
	if len(parts) > MaxSkillDepth {
		return fmt.Errorf("skill file path %q exceeds depth %d", rel, MaxSkillDepth)
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("skill file path %q has an invalid component", rel)
		}
	}
	return nil
}

func validSkillName(name string) bool {
	if name == "" || name == "." || name == ".." || strings.HasPrefix(name, ".provision-") {
		return false
	}
	for _, r := range name {
		if r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			continue
		}
		switch r {
		case '.', '_', '-':
			continue
		default:
			return false
		}
	}
	return true
}
