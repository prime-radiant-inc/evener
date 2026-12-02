package hostprovision

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"primeradiant.com/evener/cmd/evener-hub/internal/fspaths"
	"primeradiant.com/evener/execsupport/fsatomic"
)

// UserFileOutcome records what an apply call did with one user-file item.
// Action matches the wire's ProvisionResultAction vocabulary.
type UserFileOutcome struct {
	Name   string
	Action string
	Reason string
}

// MCPServerUpdate is one incoming global mcp.json server entry.
type MCPServerUpdate struct {
	Name      string
	RawJSON   json.RawMessage
	Overwrite bool
}

// LocalCommand is one discovered user command file.
type LocalCommand struct {
	Name   string
	SHA256 string
}

// CommandWrite is one incoming user command file.
type CommandWrite struct {
	Name      string
	Content   string
	Overwrite bool
}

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

var errFileTooLarge = errors.New("file exceeds its size bound")

// ReadGlobalMCPServers returns the top-level mcpServers entries of
// <configRoot>/mcp.json. An absent file is an empty map.
func ReadGlobalMCPServers(configRoot string) (map[string]json.RawMessage, error) {
	doc, exists, err := readMCPDocument(filepath.Join(configRoot, "mcp.json"))
	if err != nil {
		return nil, err
	}
	if !exists {
		return map[string]json.RawMessage{}, nil
	}
	servers, err := mcpServersFromDocument(doc)
	if err != nil {
		return nil, err
	}
	return servers, nil
}

// CanonicalJSONDigest hashes a JSON value after canonicalizing whitespace and
// object key order. Invalid JSON is an error.
func CanonicalJSONDigest(raw json.RawMessage) (string, error) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", fmt.Errorf("canonicalize JSON: %w", err)
	}
	canonical, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("canonicalize JSON: %w", err)
	}
	return sha256hex(canonical), nil
}

// MergeGlobalMCPServers merges selected server entries into
// <configRoot>/mcp.json, preserving unknown top-level keys and remote-only
// servers. The write is atomic, follows a dotfiles symlink, and keeps the
// existing mode; a newly created file is 0o600.
// Callers serialize concurrent remote applies.
func MergeGlobalMCPServers(configRoot string, incoming []MCPServerUpdate) ([]UserFileOutcome, error) {
	if len(incoming) == 0 {
		return nil, nil
	}
	mcpPath := filepath.Join(configRoot, "mcp.json")
	doc, exists, err := readMCPDocument(mcpPath)
	if err != nil {
		return nil, err
	}
	if !exists {
		doc = map[string]json.RawMessage{}
	}
	servers, err := mcpServersFromDocument(doc)
	if err != nil {
		return nil, err
	}

	outcomes := make([]UserFileOutcome, 0, len(incoming))
	changed := false
	for _, update := range incoming {
		outcome := UserFileOutcome{Name: update.Name}
		switch {
		case update.Name == "":
			outcome.Action = actionFailed
			outcome.Reason = "server name is empty"
		case !json.Valid(update.RawJSON):
			outcome.Action = actionFailed
			outcome.Reason = "server entry is not valid JSON"
		default:
			existing, ok := servers[update.Name]
			if !ok {
				servers[update.Name] = update.RawJSON
				outcome.Action = actionAdded
				changed = true
				break
			}
			same, err := sameJSON(existing, update.RawJSON)
			if err != nil {
				outcome.Action = actionFailed
				outcome.Reason = err.Error()
				break
			}
			switch {
			case same:
				outcome.Action = actionUnchanged
			case !update.Overwrite:
				outcome.Action = actionSkipped
				outcome.Reason = "host already defines a different entry; overwrite was not requested"
			default:
				servers[update.Name] = update.RawJSON
				outcome.Action = actionUpdated
				changed = true
			}
		}
		outcomes = append(outcomes, outcome)
	}
	if !changed {
		return outcomes, nil
	}

	marshaledServers, err := json.Marshal(servers)
	if err != nil {
		return outcomes, fmt.Errorf("marshal mcpServers: %w", err)
	}
	doc["mcpServers"] = marshaledServers
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return outcomes, fmt.Errorf("marshal mcp.json: %w", err)
	}
	data = append(data, '\n')

	perm := os.FileMode(0o600)
	if info, statErr := os.Stat(mcpPath); statErr == nil {
		perm = info.Mode().Perm()
	}
	target, err := resolveWriteTarget(mcpPath)
	if err != nil {
		return outcomes, fmt.Errorf("resolve mcp.json: %w", err)
	}
	if err := fsatomic.Write(target, data, perm); err != nil {
		return outcomes, fmt.Errorf("write mcp.json: %w", err)
	}
	return outcomes, nil
}

func readMCPDocument(mcpPath string) (map[string]json.RawMessage, bool, error) {
	data, err := os.ReadFile(mcpPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read mcp.json: %w", err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, true, fmt.Errorf("parse mcp.json: %w", err)
	}
	return doc, true, nil
}

func mcpServersFromDocument(doc map[string]json.RawMessage) (map[string]json.RawMessage, error) {
	raw, ok := doc["mcpServers"]
	if !ok || string(raw) == "null" {
		return map[string]json.RawMessage{}, nil
	}
	var servers map[string]json.RawMessage
	if err := json.Unmarshal(raw, &servers); err != nil {
		return nil, fmt.Errorf("parse mcp.json mcpServers: %w", err)
	}
	if servers == nil {
		servers = map[string]json.RawMessage{}
	}
	return servers, nil
}

func sameJSON(a, b json.RawMessage) (bool, error) {
	ah, err := CanonicalJSONDigest(a)
	if err != nil {
		return false, err
	}
	bh, err := CanonicalJSONDigest(b)
	if err != nil {
		return false, err
	}
	return ah == bh, nil
}

// ReadUserSkills lists the immediate child directories of <configRoot>/skills
// that contain a SKILL.md. An immediate-child directory symlink is followed,
// matching agent/skill/candidate.go; symlinks inside a skill, special files,
// oversized files, too many files, and paths deeper than MaxSkillDepth are
// rejected for that skill only, with a warning, so one broken skill never
// hides healthy siblings. Each digest covers the sorted (relPath, executable,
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
		files, treeErr := readSkillTree(walkRoot)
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

func readSkillTree(root string) ([]SkillFile, error) {
	var files []SkillFile
	var total int64
	err := filepath.WalkDir(root, func(current string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if current == root {
			return nil
		}
		rel, err := filepath.Rel(root, current)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if entry.IsDir() {
			return nil
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("skill contains symlink %q", rel)
		}
		info, err := entry.Info()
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
		files = append(files, SkillFile{
			RelPath:    rel,
			Executable: info.Mode().Perm()&0o111 != 0,
			SHA256:     sha256hex(data),
		})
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
		outcome.Action = actionFailed
		outcome.Reason = err.Error()
		return outcome
	}
	dest := filepath.Join(root, skill.Name)
	_, statErr := os.Lstat(dest)
	exists := statErr == nil
	if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		outcome.Action = actionFailed
		outcome.Reason = statErr.Error()
		return outcome
	}
	if exists && !skill.Overwrite {
		outcome.Action = actionSkipped
		outcome.Reason = "host already has this skill; overwrite was not requested"
		return outcome
	}

	stage, err := os.MkdirTemp(root, ".provision-*.tmp")
	if err != nil {
		outcome.Action = actionFailed
		outcome.Reason = err.Error()
		return outcome
	}
	fail := func(err error) UserFileOutcome {
		_ = os.RemoveAll(stage)
		outcome.Action = actionFailed
		outcome.Reason = err.Error()
		return outcome
	}
	for _, file := range skill.Files {
		destPath := filepath.Join(stage, filepath.FromSlash(file.RelPath))
		if err := os.MkdirAll(filepath.Dir(destPath), 0o700); err != nil {
			return fail(err)
		}
		mode := os.FileMode(0o644)
		if file.Executable {
			mode = 0o755
		}
		if err := fsatomic.Write(destPath, file.Content, mode); err != nil {
			return fail(err)
		}
	}
	for _, file := range skill.Files {
		if _, err := fspaths.ResolveInRoot(stage, filepath.FromSlash(file.RelPath)); err != nil {
			return fail(err)
		}
	}

	backup := ""
	if exists {
		backup, err = os.MkdirTemp(root, ".provision-backup-*.tmp")
		if err != nil {
			return fail(err)
		}
		if err := os.Remove(backup); err != nil {
			return fail(err)
		}
		if err := os.Rename(dest, backup); err != nil {
			return fail(err)
		}
	}
	if err := os.Rename(stage, dest); err != nil {
		if exists {
			_ = os.Rename(backup, dest)
		}
		return fail(err)
	}
	if exists {
		_ = os.RemoveAll(backup)
	}
	if exists {
		outcome.Action = actionUpdated
	} else {
		outcome.Action = actionAdded
	}
	return outcome
}

// ReadUserCommands lists immediate *.md command files matching
// agent/plugin/evenerwide.go's name rules. Unreadable or oversized command
// files are skipped with a warning, so one broken command never hides healthy
// siblings.
func ReadUserCommands(configRoot string) ([]LocalCommand, []string, error) {
	dir := filepath.Join(configRoot, "commands")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read commands directory: %w", err)
	}
	var commands []LocalCommand
	var warnings []string
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		name := strings.TrimSuffix(entry.Name(), ".md")
		if !validCommandName(name) {
			warnings = append(warnings, fmt.Sprintf("command %q: name is empty, contains a colon or whitespace, or escapes the commands directory", name))
			continue
		}
		if !entry.Type().IsRegular() {
			warnings = append(warnings, fmt.Sprintf("command %q: not a regular file", entry.Name()))
			continue
		}
		data, err := readFileLimit(filepath.Join(dir, entry.Name()), MaxCommandFileBytes)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("command %q: %v", entry.Name(), err))
			continue
		}
		commands = append(commands, LocalCommand{Name: name, SHA256: sha256hex(data)})
	}
	slices.SortFunc(commands, func(a, b LocalCommand) int { return strings.Compare(a.Name, b.Name) })
	return commands, warnings, nil
}

// ApplyUserCommands writes selected command files atomically with mode 0o644,
// skipping a differing existing file unless overwrite is requested. A
// dotfiles symlink is followed so its target keeps the managed copy.
// Callers serialize concurrent remote applies.
func ApplyUserCommands(configRoot string, incoming []CommandWrite) ([]UserFileOutcome, error) {
	if len(incoming) == 0 {
		return nil, nil
	}
	dir := filepath.Join(configRoot, "commands")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create commands directory: %w", err)
	}
	outcomes := make([]UserFileOutcome, 0, len(incoming))
	for _, command := range incoming {
		outcomes = append(outcomes, applyCommand(dir, command))
	}
	return outcomes, nil
}

func applyCommand(dir string, command CommandWrite) UserFileOutcome {
	outcome := UserFileOutcome{Name: command.Name}
	switch {
	case !validCommandName(command.Name):
		outcome.Action = actionFailed
		outcome.Reason = "command name is empty, contains a colon or whitespace, or escapes the commands directory"
		return outcome
	case len(command.Content) > MaxCommandFileBytes:
		outcome.Action = actionFailed
		outcome.Reason = "command file exceeds its size bound"
		return outcome
	}

	commandPath := filepath.Join(dir, command.Name+".md")
	existing, readErr := os.ReadFile(commandPath)
	exists := readErr == nil
	if readErr != nil && !errors.Is(readErr, fs.ErrNotExist) {
		outcome.Action = actionFailed
		outcome.Reason = readErr.Error()
		return outcome
	}
	if exists {
		if sha256hex(existing) == sha256hex([]byte(command.Content)) {
			outcome.Action = actionUnchanged
			return outcome
		}
		if !command.Overwrite {
			outcome.Action = actionSkipped
			outcome.Reason = "host already has a different command file; overwrite was not requested"
			return outcome
		}
	}
	target, err := resolveWriteTarget(commandPath)
	if err != nil {
		outcome.Action = actionFailed
		outcome.Reason = err.Error()
		return outcome
	}
	if err := fsatomic.Write(target, []byte(command.Content), 0o644); err != nil {
		outcome.Action = actionFailed
		outcome.Reason = err.Error()
		return outcome
	}
	if exists {
		outcome.Action = actionUpdated
	} else {
		outcome.Action = actionAdded
	}
	return outcome
}

// resolveWriteTarget follows a dotfiles symlink to the file it owns, creates
// the target's parent, and leaves a path whose target does not exist at the
// path itself so a first save lands where the config root expects it.
func resolveWriteTarget(path string) (string, error) {
	target := path
	resolved, err := filepath.EvalSymlinks(path)
	switch {
	case err == nil:
		target = resolved
	case errors.Is(err, fs.ErrNotExist):
	default:
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return "", err
	}
	return target, nil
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

func validCommandName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	if strings.ContainsRune(name, ':') || strings.ContainsRune(name, 0) {
		return false
	}
	if strings.ContainsAny(name, "/\\") {
		return false
	}
	return strings.IndexFunc(name, unicode.IsSpace) < 0
}

func readFileLimit(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errFileTooLarge
	}
	return data, nil
}
