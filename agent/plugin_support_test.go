package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/internal/testfs"
)

// makePluginDir creates a temp dir holding a minimal .claude-plugin/plugin.json
// for the named plugin and returns its resolved absolute path.
func makePluginDir(t *testing.T, name string) string {
	t.Helper()
	dir := testfs.CanonicalTempDir(t)
	metaDir := filepath.Join(dir, ".claude-plugin")
	if err := os.MkdirAll(metaDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	manifest := `{"name": "` + name + `"}`
	if err := os.WriteFile(filepath.Join(metaDir, "plugin.json"), []byte(manifest), 0644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	return dir
}

// keys returns the keys of m in unspecified order.
func keys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	return ks
}

// buildFullTestPlugin creates a plugin with every component kind in a temp
// directory: manifest, skills, agents (with and without a tools restriction),
// command hooks for SessionStart, PreToolUse and Stop, a stdio MCP server, and
// a command.
func buildFullTestPlugin(t *testing.T) string {
	t.Helper()
	dir := testfs.CanonicalTempDir(t)

	mcpServerPath := intg_buildMCPServer(t)

	// .claude-plugin/plugin.json
	mkdir(t, dir, ".claude-plugin")
	writeFile(t, dir, ".claude-plugin/plugin.json", `{
		"name": "fixture-plugin",
		"version": "2.0.0",
		"description": "Full-featured fixture plugin",
		"license": "MIT",
		"keywords": ["test", "integration"]
	}`)

	// skills/math-helper/SKILL.md
	mkdir(t, dir, "skills/math-helper")
	writeFile(t, dir, "skills/math-helper/SKILL.md", `---
name: math-helper
description: Helps with math problems
---
# Math Helper
Provide step-by-step solutions to math problems.`)

	// skills/code-review/SKILL.md
	mkdir(t, dir, "skills/code-review")
	writeFile(t, dir, "skills/code-review/SKILL.md", `---
name: code-review
description: Reviews code for quality
---
# Code Review
Check code for bugs and style issues.`)

	// agents/analyzer.md (has tools restriction + explicit model)
	mkdir(t, dir, "agents")
	writeFile(t, dir, "agents/analyzer.md", `---
name: analyzer
description: Analyzes code structure
model: inherit
color: green
tools:
  - Read
  - Grep
  - Glob
---
You are a code analyzer. Read files and report findings.`)

	// agents/writer.md (no tools restriction, no color — tests defaults)
	writeFile(t, dir, "agents/writer.md", `---
name: writer
description: Writes documentation
---
You are a documentation writer.`)

	// Hook scripts — written as files to avoid nested bash quoting issues.
	mkdir(t, dir, "hooks/scripts")

	writeFile(t, dir, "hooks/scripts/session-start.sh", `#!/bin/bash
touch "$(dirname "$0")/session-started"
echo '{"hookSpecificOutput":{"additionalContext":"Fixture plugin loaded."}}'
`)
	writeFile(t, dir, "hooks/scripts/pre-tool-use.sh", `#!/bin/bash
input=$(cat)
if echo "$input" | grep -q dangerous; then
  echo "Blocked: dangerous path" >&2
  exit 2
fi
exit 0
`)
	writeFile(t, dir, "hooks/scripts/stop.sh", `#!/bin/bash
echo '{"decision":"approve"}'
`)

	// Make scripts executable
	for _, script := range []string{"session-start.sh", "pre-tool-use.sh", "stop.sh"} {
		if err := os.Chmod(filepath.Join(dir, "hooks", "scripts", script), 0755); err != nil {
			t.Fatal(err)
		}
	}

	// hooks/hooks.json references scripts via $CLAUDE_PLUGIN_ROOT
	writeFile(t, dir, "hooks/hooks.json", `{
		"hooks": {
			"SessionStart": [{
				"matcher": "startup|resume",
				"hooks": [{
					"type": "command",
					"command": "${CLAUDE_PLUGIN_ROOT}/hooks/scripts/session-start.sh"
				}]
			}],
			"PreToolUse": [{
				"matcher": "Write|Edit",
				"hooks": [{
					"type": "command",
					"command": "${CLAUDE_PLUGIN_ROOT}/hooks/scripts/pre-tool-use.sh"
				}]
			}],
			"Stop": [{
				"matcher": "*",
				"hooks": [{
					"type": "command",
					"command": "${CLAUDE_PLUGIN_ROOT}/hooks/scripts/stop.sh"
				}]
			}]
		}
	}`)

	// .mcp.json — stdio MCP server
	mcpJSON := fmt.Sprintf(`{
		"mcpServers": {
			"test-echo": {
				"command": %q
			}
		}
	}`, mcpServerPath)
	writeFile(t, dir, ".mcp.json", mcpJSON)

	// commands/greet.md — a Claude Code-shaped command file with no "name"
	// field (the filename is authoritative; see agent/plugin/commands.go).
	// It must load without error.
	mkdir(t, dir, "commands")
	writeFile(t, dir, "commands/greet.md", `---
description: Greets the user
---
Say hello to the user.`)

	return dir
}

func mkdir(t *testing.T, base string, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(base, path), 0755); err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, base, path, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(base, path), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

// newHookRunnerFromPlugin returns a hooks.Runner holding the plugin's hooks.
func newHookRunnerFromPlugin(p plugin.Instance) *hooks.Runner {
	runner := hooks.NewRunner(nil, "")
	for event, eventHooks := range p.Hooks {
		runner.Add(event, eventHooks...)
	}
	return runner
}

func skillNames(m map[string]skill.SkillMeta) []string {
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	return names
}
