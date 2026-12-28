package plugin

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/task"
)

func TestDiscoverPluginAgents(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_PLUGIN_ROOT", "/other-plugin")
	t.Setenv("PLUGIN_ROOT", "/other-plugin")
	t.Setenv("OTHER_VAR", "private")

	agentsDir := filepath.Join(dir, "agents")
	if err := os.MkdirAll(agentsDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	writeAgent := func(name, content string) {
		if err := os.WriteFile(filepath.Join(agentsDir, name+".md"), []byte(content), 0644); err != nil {
			t.Fatalf("write agent %s: %v", name, err)
		}
	}

	writeAgent("agent-a", `---
name: agent-a
description: Agent A
---
${CLAUDE_PLUGIN_ROOT}/references/a.md
${PLUGIN_ROOT}/references/b.md
${OTHER_VAR}
`)
	writeAgent("agent-b", `---
name: agent-b
description: Agent B
model: sonnet
color: green
---
# B
`)

	agents, _, err := discoverPluginAgents(dir, nil, "my-plugin", nil)
	if err != nil {
		t.Fatalf("discoverPluginAgents error: %v", err)
	}
	if len(agents) != 2 {
		t.Fatalf("expected 2 agents, got %d: %v", len(agents), agents)
	}

	a, ok := agents["my-plugin:agent-a"]
	if !ok {
		t.Fatalf("missing my-plugin:agent-a")
	}
	if a.Name != "agent-a" || a.Description != "Agent A" {
		t.Errorf("agent-a = %+v", a)
	}
	want := dir + "/references/a.md\n" + dir + "/references/b.md\n${OTHER_VAR}\n"
	if a.SystemPrompt != want {
		t.Errorf("agent-a SystemPrompt = %q, want %q", a.SystemPrompt, want)
	}

	b, ok := agents["my-plugin:agent-b"]
	if !ok {
		t.Fatalf("missing my-plugin:agent-b")
	}
	if b.Name != "agent-b" || b.Model != "sonnet" || b.Color != "green" {
		t.Errorf("agent-b = %+v", b)
	}
}

func TestParseAgent(t *testing.T) {
	for _, tc := range []struct {
		name       string
		data       string
		pluginName string
		want       Agent
	}{
		{
			name:       "full_frontmatter",
			pluginName: "test-plugin",
			data: `---
name: code-reviewer
description: Reviews code for quality and correctness
model: sonnet
color: green
tools:
  - read_file
  - shell
skills:
  - brainstorming
tasks:
  - title: Review
    prompt: Review this code
    reasoning_effort: high
    type: verify
    insert: parent_tasks
---
# System Prompt
You are a code reviewer.
`,
			want: Agent{
				Name: "code-reviewer", Description: "Reviews code for quality and correctness", Model: "sonnet", Color: "green",
				Tools: []string{"read_file", "shell"}, Skills: []string{"brainstorming"},
				Tasks:        []task.TaskTemplate{{Title: "Review", Prompt: "Review this code", ReasoningEffort: "high", Type: "verify", Insert: "parent_tasks"}},
				SystemPrompt: "# System Prompt\nYou are a code reviewer.\n", PluginName: "test-plugin",
			},
		},
		{
			name:       "minimal_defaults",
			pluginName: "p",
			data: `---
name: minimal-agent
description: Does the minimum
---
Body here.
`,
			want: Agent{Name: "minimal-agent", Description: "Does the minimum", Model: "inherit", Color: "blue",
				SystemPrompt: "Body here.\n", PluginName: "p"},
		},
		{
			name:       "crlf_line_endings",
			pluginName: "p",
			data:       "---\r\nname: crlf-agent\r\ndescription: Saved with CRLF\r\n---\r\nBody here.\r\n",
			want: Agent{Name: "crlf-agent", Description: "Saved with CRLF", Model: "inherit", Color: "blue",
				SystemPrompt: "Body here.\n", PluginName: "p"},
		},
		{
			name:       "tools_all",
			pluginName: "p",
			data: `---
name: all-tools
description: all
tools: all
---
Body.
`,
			want: Agent{Name: "all-tools", Description: "all", Model: "inherit", Color: "blue", AllTools: true,
				SystemPrompt: "Body.\n", PluginName: "p"},
		},
		{
			name:       "tools_list",
			pluginName: "p",
			data: `---
name: list-tools
description: list
tools:
  - read_file
  - shell
---
Body.
`,
			want: Agent{Name: "list-tools", Description: "list", Model: "inherit", Color: "blue", Tools: []string{"read_file", "shell"},
				SystemPrompt: "Body.\n", PluginName: "p"},
		},
		{
			name:       "tools_claude_names",
			pluginName: "p",
			data: `---
name: claude-tools
description: claude
tools:
  - Read
  - Bash
  - " Skill "
  - " mcp__my-srv__my-tool "
---
Body.
`,
			want: Agent{Name: "claude-tools", Description: "claude", Model: "inherit", Color: "blue",
				Tools: []string{"read_file", "shell", "use_skill", "my_srv__my_tool"}, SystemPrompt: "Body.\n", PluginName: "p"},
		},
		{
			name:       "tools_comma_string",
			pluginName: "p",
			data: `---
name: comma-tools
description: comma
tools: Read, Grep, Glob, Skill, mcp__plugin_superpowers-chrome_chrome__use_browser
---
Body.
`,
			want: Agent{Name: "comma-tools", Description: "comma", Model: "inherit", Color: "blue",
				Tools:        []string{"read_file", "grep", "glob", "use_skill", "plugin_superpowers_chrome_chrome__use_browser"},
				SystemPrompt: "Body.\n", PluginName: "p"},
		},
		{
			name:       "block_scalar_description",
			pluginName: "p",
			data: `---
name: block-description
description: |
  Use this agent when reviewing.

  <example>
  Context: a change just landed
  </example>
tools: Read, Grep
---
Body.
`,
			want: Agent{Name: "block-description", Description: "Use this agent when reviewing.\n\n<example>\nContext: a change just landed\n</example>\n",
				Model: "inherit", Color: "blue", Tools: []string{"read_file", "grep"}, SystemPrompt: "Body.\n", PluginName: "p"},
		},
		{
			name:       "tools_single_string",
			pluginName: "p",
			data: `---
name: single-tool
description: single
tools: Read
---
Body.
`,
			want: Agent{Name: "single-tool", Description: "single", Model: "inherit", Color: "blue",
				Tools: []string{"read_file"}, SystemPrompt: "Body.\n", PluginName: "p"},
		},
		{
			name:       "tools_comma_string_messy",
			pluginName: "p",
			data: `---
name: messy-tools
description: messy
tools: "Read ,  Bash,, shell , "
---
Body.
`,
			want: Agent{Name: "messy-tools", Description: "messy", Model: "inherit", Color: "blue",
				Tools: []string{"read_file", "shell", "shell"}, SystemPrompt: "Body.\n", PluginName: "p"},
		},
		{
			name:       "skills_string",
			pluginName: "p",
			data: `---
name: string-skills
description: skills
skills: superpowers-chrome:browsing
---
Body.
`,
			want: Agent{Name: "string-skills", Description: "skills", Model: "inherit", Color: "blue",
				Skills: []string{"superpowers-chrome:browsing"}, SystemPrompt: "Body.\n", PluginName: "p"},
		},
		{
			name:       "skills_comma_string",
			pluginName: "p",
			data: `---
name: comma-skills
description: skills
skills: "a:one, b:two, "
---
Body.
`,
			want: Agent{Name: "comma-skills", Description: "skills", Model: "inherit", Color: "blue",
				Skills: []string{"a:one", "b:two"}, SystemPrompt: "Body.\n", PluginName: "p"},
		},
		{
			name:       "skills_list",
			pluginName: "p",
			data: `---
name: skills
description: skills
skills:
  - brainstorming
  - research
---
Body.
`,
			want: Agent{Name: "skills", Description: "skills", Model: "inherit", Color: "blue",
				Skills: []string{"brainstorming", "research"}, SystemPrompt: "Body.\n", PluginName: "p"},
		},
		{
			name:       "tasks_list",
			pluginName: "p",
			data: `---
name: tasks
description: tasks
tasks:
  - title: T
    prompt: P
  - title: U
    prompt: Q
    insert: parent_tasks
  - title: V
    prompt: R
---
Body.
`,
			want: Agent{Name: "tasks", Description: "tasks", Model: "inherit", Color: "blue",
				Tasks: []task.TaskTemplate{
					{Title: "T", Prompt: "P"},
					{Title: "U", Prompt: "Q", Insert: "parent_tasks"},
					{Title: "V", Prompt: "R"},
				}, SystemPrompt: "Body.\n", PluginName: "p"},
		},
		{
			name:       "model_override",
			pluginName: "p",
			data: `---
name: model-test
description: model
model: opus
---
Body.
`,
			want: Agent{Name: "model-test", Description: "model", Model: "opus", Color: "blue",
				SystemPrompt: "Body.\n", PluginName: "p"},
		},
		{
			name:       "color_override",
			pluginName: "p",
			data: `---
name: color-test
description: color
color: red
---
Body.
`,
			want: Agent{Name: "color-test", Description: "color", Model: "inherit", Color: "red",
				SystemPrompt: "Body.\n", PluginName: "p"},
		},
		{
			name:       "system_prompt_from_body",
			pluginName: "p",
			data: `---
name: sys
description: sys
---
# Heading
Some text.
More text.
`,
			want: Agent{Name: "sys", Description: "sys", Model: "inherit", Color: "blue",
				SystemPrompt: "# Heading\nSome text.\nMore text.\n", PluginName: "p"},
		},
		{
			name:       "unknown_tool_and_blank_skill",
			pluginName: "p",
			data:       "---\nname: a\ndescription: d\ntools: unknown\nskills:\n  - '  '\n  - real\n---\n",
			want: Agent{Name: "a", Description: "d", Model: "inherit", Color: "blue",
				Tools: []string{"unknown"}, Skills: []string{"real"}, PluginName: "p"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseAgent([]byte(tc.data), tc.pluginName)
			if err != nil {
				t.Fatalf("ParseAgent error: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ParseAgent = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestParseAgentRejects(t *testing.T) {
	for _, tc := range []struct {
		name        string
		data        string
		wantField   string
		wantMissing bool
		errContains []string
	}{
		{
			name:        "missing_name",
			data:        "---\ndescription: No name here\n---\nBody.\n",
			wantField:   "name",
			wantMissing: true,
		},
		{
			name:        "missing_description",
			data:        "---\nname: no-desc\n---\nBody.\n",
			wantField:   "description",
			wantMissing: true,
		},
		{
			name:      "empty_name",
			data:      "---\nname: \"\"\ndescription: desc\n---\nBody.\n",
			wantField: "name",
		},
		{
			name:      "empty_description",
			data:      "---\nname: name\ndescription: \"\"\n---\nBody.\n",
			wantField: "description",
		},
		{
			name: "comma_tools_all_element",
			data: "---\nname: comma-all\ndescription: bad\ntools: \"Read, all\"\n---\nBody.\n",
		},
		{
			name: "comma_tools_star_element",
			data: "---\nname: comma-all\ndescription: bad\ntools: \"Read, *\"\n---\nBody.\n",
		},
		{
			name: "tools_star_scalar",
			data: "---\nname: star\ndescription: star\ntools: \"*\"\n---\nBody.\n",
		},
		{
			name: "tools_list_all",
			data: "---\nname: list-all\ndescription: bad\ntools:\n  - all\n---\nBody.\n",
		},
		{
			name: "tools_list_star",
			data: "---\nname: list-star\ndescription: bad\ntools:\n  - \"*\"\n---\nBody.\n",
		},
		{
			name: "tools_invalid_type",
			data: "---\nname: bad-tools\ndescription: bad\ntools: 123\n---\nBody.\n",
		},
		{
			name: "skills_invalid_type",
			data: "---\nname: bad-skills\ndescription: bad\nskills: 123\n---\nBody.\n",
		},
		{
			name: "tasks_invalid_type",
			data: "---\nname: bad-tasks\ndescription: bad\ntasks: not-a-list\n---\nBody.\n",
		},
		{
			name: "task_invalid_reasoning_effort",
			data: `---
name: bad-effort
description: bad effort
tasks:
  - title: Review
    prompt: Review this code
    reasoning_effort: ultra
---
Body.
`,
			errContains: []string{"Review", "ultra"},
		},
		{
			name: "invalid_frontmatter",
			data: "---\nnot yaml: [}\n---\nBody.\n",
		},
		{
			name: "blank_name_rejected_shape",
			data: "---\nname: \ndescription: d\n---\nbody\n",
		},
		{
			name: "tools_star_string_rejected_shape",
			data: "---\nname: a\ndescription: d\ntools: \"*\"\n---\nbody\n",
		},
		{
			name: "non_string_tool_entry",
			data: "---\nname: a\ndescription: d\ntools:\n  - Read\n  - 7\n---\nbody\n",
		},
		{
			name: "non_list_tools",
			data: "---\nname: a\ndescription: d\ntools: 7\n---\nbody\n",
		},
		{
			name: "non_string_skill_entry",
			data: "---\nname: a\ndescription: d\nskills:\n  - 7\n---\nbody\n",
		},
		{
			name: "non_list_skills",
			data: "---\nname: a\ndescription: d\nskills: 7\n---\nbody\n",
		},
		{
			name: "scalar_tasks",
			data: "---\nname: a\ndescription: d\ntasks: one\n---\nbody\n",
		},
		{
			name: "non_object_task_entry",
			data: "---\nname: a\ndescription: d\ntasks:\n  - one\n---\nbody\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseAgent([]byte(tc.data), "p")
			if err == nil {
				t.Fatal("expected ParseAgent to fail")
			}
			if !reflect.DeepEqual(got, Agent{}) {
				t.Errorf("ParseAgent = %+v, want the zero Agent", got)
			}
			if tc.wantField != "" {
				if fieldErr, ok := errors.AsType[*AgentFieldError](err); !ok {
					t.Errorf("error %v is not *AgentFieldError, want field %q", err, tc.wantField)
				} else if fieldErr.Field != tc.wantField || fieldErr.Missing != tc.wantMissing {
					t.Errorf("field error = %+v, want field %q missing=%v", fieldErr, tc.wantField, tc.wantMissing)
				}
			}
			for _, want := range tc.errContains {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not mention %q", err.Error(), want)
				}
			}
		})
	}
}

func TestDiscoverPluginAgents_Cases(t *testing.T) {
	for _, tc := range []struct {
		name            string
		files           map[string]string
		want            []string
		wantSkippedKind string
	}{
		{
			name: "no_agents_directory",
		},
		{
			name: "ignores_non_markdown_files",
			files: map[string]string{
				"reviewer.md": "---\nname: reviewer\ndescription: Agent\n---\nBody.\n",
				"notes.txt":   "---\nname: from-text\ndescription: Agent\n---\nBody.\n",
			},
			want: []string{"p:reviewer"},
		},
		{
			name:            "malformed_agent_file_skipped",
			files:           map[string]string{"bad.md": "---\nnot yaml: [}\n---\n"},
			wantSkippedKind: "agent",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range tc.files {
				writeAgentFile(t, dir, "agents", name, content)
			}
			agents, skipped, err := discoverPluginAgents(dir, nil, "p", nil)
			if err != nil {
				t.Fatalf("discoverPluginAgents error: %v", err)
			}
			if len(agents) != len(tc.want) {
				t.Fatalf("expected %d agents, got %d: %v", len(tc.want), len(agents), agents)
			}
			for _, key := range tc.want {
				if _, ok := agents[key]; !ok {
					t.Fatalf("missing %s", key)
				}
			}
			if tc.wantSkippedKind == "" {
				if len(skipped) != 0 {
					t.Fatalf("skipped = %v, want none", skipped)
				}
				return
			}
			if len(skipped) != 1 || skipped[0].Kind != tc.wantSkippedKind {
				t.Fatalf("skipped = %v, want one %s file", skipped, tc.wantSkippedKind)
			}
		})
	}
}
