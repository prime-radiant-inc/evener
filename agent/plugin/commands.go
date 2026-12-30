package plugin

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/internal/frontmatter"
)

// Command represents a slash command. Plugin commands come from a plugin's
// commands/ directory; evener-wide commands come from .evener/commands/ project
// directories or the user-global config dir (see evenerwide.go). Invoking a
// plugin command expands Body with command.Expand (shell execution);
// evener-wide commands expand inert with command.ExpandArgs.
type Command struct {
	Name         string   // command name, derived from the command's .md filename (not frontmatter — see ParseCommand)
	Description  string   // shown in command catalogs/autocomplete
	ArgumentHint string   // display hint for the arguments the command expects
	Model        string   // parsed model request, not enforced
	AllowedTools []string // parsed tool names, not enforced
	Body         string   // markdown template body
	PluginName   string   // owning plugin; empty for evener-wide commands
	Source       string   // "plugin", "project", or "user"
	File         string   // absolute path of the defining .md
}

// ParseCommand uses the filename stem as the command name. The body may
// be bare Markdown. Optional YAML supplies description, argument-hint,
// model, and allowed-tools. Keep string items from an allowed-tools list.
// The session warns about parsed model and tool requests.
func ParseCommand(data []byte, name string, pluginName string) (Command, error) {
	doc, err := frontmatter.Parse(string(data))
	if err != nil {
		return Command{}, fmt.Errorf("parsing command frontmatter: %w", err)
	}

	description := ""
	if v, ok := doc.Meta["description"].(string); ok {
		description = v
	}
	argumentHint := ""
	if v, ok := doc.Meta["argument-hint"].(string); ok {
		argumentHint = v
	}
	model := ""
	if v, ok := doc.Meta["model"].(string); ok {
		model = v
	}

	var allowedTools []string
	if raw, ok := doc.Meta["allowed-tools"]; ok {
		if items, ok := raw.([]any); ok {
			for _, item := range items {
				if s, ok := item.(string); ok {
					allowedTools = append(allowedTools, s)
				}
			}
		}
	}

	return Command{
		Name:         name,
		Description:  description,
		ArgumentHint: argumentHint,
		Model:        model,
		AllowedTools: allowedTools,
		Body:         doc.Body,
		PluginName:   pluginName,
	}, nil
}

// discoverPluginCommands scans a plugin's commands directories for .md files
// and returns commands namespaced as "pluginName:commandName", where
// commandName is each file's basename with the .md extension stripped (a
// frontmatter "name" field, if a plugin author includes one, is not read —
// see ParseCommand).
//
// A file that cannot be read or parsed is skipped and reported, so one bad file
// leaves the plugin's other commands usable.
func discoverPluginCommands(pluginDir string, commandsOverride json.RawMessage, pluginName string, rec *readRecorder) (map[string]Command, []SkippedComponent, error) {
	var override any
	if len(commandsOverride) > 0 {
		if err := json.Unmarshal(commandsOverride, &override); err != nil {
			return nil, nil, fmt.Errorf("parsing commands override: %w", err)
		}
	}

	files, err := componentMarkdownFilesWithReadSet(resolveComponentDirs(pluginDir, "commands", override, rec), rec)
	if err != nil {
		return nil, nil, err
	}

	commands := map[string]Command{}
	var skipped []SkippedComponent
	for _, file := range files {
		data, err := rec.readFile(file)
		if err != nil {
			skipped = append(skipped, SkippedComponent{Kind: "command", File: file, Reason: err.Error()})
			continue
		}
		name := strings.TrimSuffix(filepath.Base(file), ".md")
		command, err := ParseCommand(data, name, pluginName)
		if err != nil {
			skipped = append(skipped, SkippedComponent{Kind: "command", File: file, Reason: err.Error()})
			continue
		}
		command.Source = "plugin"
		command.File = file
		key := pluginName + ":" + command.Name
		commands[key] = command
	}

	return commands, skipped, nil
}

// ErrCommandNotFound reports that no command matches the requested name.
var ErrCommandNotFound = errors.New("command not found")

// ErrAmbiguousCommand reports a tie after an exact lookup misses.
// Supply an existing "plugin:command" key to disambiguate.
var ErrAmbiguousCommand = errors.New("ambiguous command")

// ResolveCommand checks exact bare and qualified keys first. A single
// matching plugin suffix also works. Return ErrAmbiguousCommand with sorted
// candidates on a tie, or ErrCommandNotFound when no command matches.
func ResolveCommand(commands map[string]Command, name string) (Command, error) {
	if cmd, ok := commands[name]; ok {
		return cmd, nil
	}
	var candidates []string
	for key := range commands {
		if _, unqualified, found := strings.Cut(key, ":"); found && unqualified == name {
			candidates = append(candidates, key)
		}
	}
	switch len(candidates) {
	case 0:
		return Command{}, ErrCommandNotFound
	case 1:
		return commands[candidates[0]], nil
	}
	slices.Sort(candidates)
	return Command{}, fmt.Errorf("%w %q: %s", ErrAmbiguousCommand, name, strings.Join(candidates, ", "))
}
