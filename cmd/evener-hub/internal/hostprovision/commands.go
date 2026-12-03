package hostprovision

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"primeradiant.com/evener/execsupport/fsatomic"
)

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
		path := filepath.Join(dir, entry.Name())
		// Stat follows a dotfiles symlink, matching the session loader and
		// ApplyUserCommands: a linked command is a real command file.
		info, statErr := os.Stat(path)
		if statErr != nil {
			warnings = append(warnings, fmt.Sprintf("command %q: %v", entry.Name(), statErr))
			continue
		}
		if !info.Mode().IsRegular() {
			warnings = append(warnings, fmt.Sprintf("command %q: not a regular file", entry.Name()))
			continue
		}
		data, err := readFileLimit(path, MaxCommandFileBytes)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("command %q: %v", entry.Name(), err))
			continue
		}
		commands = append(commands, LocalCommand{Name: name, SHA256: SHA256Hex(data)})
	}
	slices.SortFunc(commands, func(a, b LocalCommand) int { return strings.Compare(a.Name, b.Name) })
	return commands, warnings, nil
}

// ReadUserCommandFile reads one command file within its byte bound. The
// selection names the command the way the plan and the host's apply both do:
// by its name, without the .md extension the file on disk carries. A dotfiles
// symlink is followed, so a linked command is a real command file.
func ReadUserCommandFile(configRoot, name string) (string, error) {
	if !validCommandName(name) {
		return "", fmt.Errorf("command %q: name is empty, contains a colon or whitespace, or escapes the commands directory", name)
	}
	path := filepath.Join(configRoot, "commands", name+".md")
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("command %q: %w", name, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("command %q: not a regular file", name)
	}
	data, err := readFileLimit(path, MaxCommandFileBytes)
	if err != nil {
		return "", fmt.Errorf("command %q: %w", name, err)
	}
	return string(data), nil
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
		outcome.Action = ActionFailed
		outcome.Reason = "command name is empty, contains a colon or whitespace, or escapes the commands directory"
		return outcome
	case len(command.Content) > MaxCommandFileBytes:
		outcome.Action = ActionFailed
		outcome.Reason = "command file exceeds its size bound"
		return outcome
	}

	commandPath := filepath.Join(dir, command.Name+".md")
	existing, readErr := os.ReadFile(commandPath)
	exists := readErr == nil
	if readErr != nil && !errors.Is(readErr, fs.ErrNotExist) {
		outcome.Action = ActionFailed
		outcome.Reason = readErr.Error()
		return outcome
	}
	if exists {
		if bytes.Equal(existing, []byte(command.Content)) {
			outcome.Action = ActionUnchanged
			return outcome
		}
		if !command.Overwrite {
			outcome.Action = ActionSkipped
			outcome.Reason = "host already has a different command file; overwrite was not requested"
			return outcome
		}
	}
	target, err := resolveWriteTarget(commandPath)
	if err != nil {
		outcome.Action = ActionFailed
		outcome.Reason = err.Error()
		return outcome
	}
	if err := fsatomic.Write(target, []byte(command.Content), 0o644); err != nil {
		outcome.Action = ActionFailed
		outcome.Reason = err.Error()
		return outcome
	}
	if exists {
		outcome.Action = ActionUpdated
	} else {
		outcome.Action = ActionAdded
	}
	return outcome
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
