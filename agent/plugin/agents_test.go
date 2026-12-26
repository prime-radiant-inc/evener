package plugin

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/task"
)

func TestParseAgent_ValidFull(t *testing.T) {
	data := []byte(`---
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
`)
	agent, err := ParseAgent(data, "test-plugin")
	if err != nil {
		t.Fatalf("ParseAgent error: %v", err)
	}
	if agent.Name != "code-reviewer" {
		t.Errorf("Name = %q, want %q", agent.Name, "code-reviewer")
	}
	if agent.Description != "Reviews code for quality and correctness" {
		t.Errorf("Description = %q", agent.Description)
	}
	if agent.Model != "sonnet" {
		t.Errorf("Model = %q, want sonnet", agent.Model)
	}
	if agent.Color != "green" {
		t.Errorf("Color = %q, want green", agent.Color)
	}
	if agent.AllTools {
		t.Error("AllTools should be false")
	}
	if len(agent.Tools) != 2 || agent.Tools[0] != "read_file" || agent.Tools[1] != "shell" {
		t.Errorf("Tools = %v, want [read_file shell]", agent.Tools)
	}
	if len(agent.Skills) != 1 || agent.Skills[0] != "brainstorming" {
		t.Errorf("Skills = %v", agent.Skills)
	}
	if len(agent.Tasks) != 1 {
		t.Fatalf("Tasks = %v, want 1 task", agent.Tasks)
	}
	if agent.Tasks[0].Title != "Review" || agent.Tasks[0].Prompt != "Review this code" {
		t.Errorf("Task[0] = %+v", agent.Tasks[0])
	}
	if agent.Tasks[0].ReasoningEffort != "high" {
		t.Errorf("ReasoningEffort = %q", agent.Tasks[0].ReasoningEffort)
	}
	if agent.Tasks[0].Type != "verify" {
		t.Errorf("Type = %q", agent.Tasks[0].Type)
	}
	if agent.Tasks[0].Insert != "parent_tasks" {
		t.Errorf("Insert = %q", agent.Tasks[0].Insert)
	}
	if agent.SystemPrompt != "# System Prompt\nYou are a code reviewer.\n" {
		t.Errorf("SystemPrompt = %q", agent.SystemPrompt)
	}
	if agent.PluginName != "test-plugin" {
		t.Errorf("PluginName = %q", agent.PluginName)
	}
}

func TestParseAgent_Minimal(t *testing.T) {
	data := []byte(`---
name: minimal-agent
description: Does the minimum
---
Body here.
`)
	agent, err := ParseAgent(data, "p")
	if err != nil {
		t.Fatalf("ParseAgent error: %v", err)
	}
	if agent.Name != "minimal-agent" {
		t.Errorf("Name = %q", agent.Name)
	}
	if agent.Description != "Does the minimum" {
		t.Errorf("Description = %q", agent.Description)
	}
	if agent.Model != "inherit" {
		t.Errorf("Model = %q, want inherit", agent.Model)
	}
	if agent.Color != "blue" {
		t.Errorf("Color = %q, want blue", agent.Color)
	}
	if agent.SystemPrompt != "Body here.\n" {
		t.Errorf("SystemPrompt = %q", agent.SystemPrompt)
	}
	if len(agent.Tools) != 0 {
		t.Errorf("Tools = %v, want empty", agent.Tools)
	}
	if len(agent.Skills) != 0 {
		t.Errorf("Skills = %v, want empty", agent.Skills)
	}
	if len(agent.Tasks) != 0 {
		t.Errorf("Tasks = %v, want empty", agent.Tasks)
	}
}

// An agent file saved with CRLF line endings keeps its frontmatter.
func TestParseAgent_CRLF(t *testing.T) {
	agent, err := ParseAgent([]byte("---\r\nname: crlf-agent\r\ndescription: Saved with CRLF\r\n---\r\nBody here.\r\n"), "p")
	if err != nil {
		t.Fatalf("ParseAgent error: %v", err)
	}
	if agent.Name != "crlf-agent" || agent.Description != "Saved with CRLF" || agent.SystemPrompt != "Body here.\n" {
		t.Fatalf("agent = %+v", agent)
	}
}

func TestParseAgent_MissingName(t *testing.T) {
	data := []byte(`---
description: No name here
---
Body.
`)
	_, err := ParseAgent(data, "p")
	if err == nil {
		t.Fatal("expected error for missing name")
	}
	if !strings.Contains(err.Error(), "name") {
		t.Errorf("error %q should mention 'name'", err.Error())
	}
}

func TestParseAgent_MissingDescription(t *testing.T) {
	data := []byte(`---
name: no-desc
---
Body.
`)
	_, err := ParseAgent(data, "p")
	if err == nil {
		t.Fatal("expected error for missing description")
	}
	if !strings.Contains(err.Error(), "description") {
		t.Errorf("error %q should mention 'description'", err.Error())
	}
}

func TestParseAgent_EmptyName(t *testing.T) {
	data := []byte(`---
name: ""
description: desc
---
Body.
`)
	_, err := ParseAgent(data, "p")
	if err == nil {
		t.Fatal("expected error for empty name")
	}
	if !strings.Contains(err.Error(), "name") {
		t.Errorf("error %q should mention 'name'", err.Error())
	}
}

func TestParseAgent_EmptyDescription(t *testing.T) {
	data := []byte(`---
name: name
description: ""
---
Body.
`)
	_, err := ParseAgent(data, "p")
	if err == nil {
		t.Fatal("expected error for empty description")
	}
	if !strings.Contains(err.Error(), "description") {
		t.Errorf("error %q should mention 'description'", err.Error())
	}
}

func TestParseAgent_ToolsAll(t *testing.T) {
	data := []byte(`---
name: all-tools
description: all
tools: all
---
Body.
`)
	agent, err := ParseAgent(data, "p")
	if err != nil {
		t.Fatalf("ParseAgent error: %v", err)
	}
	if !agent.AllTools {
		t.Error("AllTools should be true")
	}
	if len(agent.Tools) != 0 {
		t.Errorf("Tools should be empty when AllTools is true, got %v", agent.Tools)
	}
}

func TestParseAgent_ToolsList(t *testing.T) {
	data := []byte(`---
name: list-tools
description: list
tools:
  - read_file
  - shell
---
Body.
`)
	agent, err := ParseAgent(data, "p")
	if err != nil {
		t.Fatalf("ParseAgent error: %v", err)
	}
	if agent.AllTools {
		t.Error("AllTools should be false")
	}
	if len(agent.Tools) != 2 || agent.Tools[0] != "read_file" || agent.Tools[1] != "shell" {
		t.Errorf("Tools = %v, want [read_file shell]", agent.Tools)
	}
}

func TestParseAgent_ToolsClaudeNames(t *testing.T) {
	data := []byte(`---
name: claude-tools
description: claude
tools:
  - Read
  - Bash
  - " Skill "
  - " mcp__my-srv__my-tool "
---
Body.
`)
	agent, err := ParseAgent(data, "p")
	if err != nil {
		t.Fatalf("ParseAgent error: %v", err)
	}
	if agent.AllTools {
		t.Error("AllTools should be false")
	}
	want := []string{"read_file", "shell", "use_skill", "my_srv__my_tool"}
	if len(agent.Tools) != len(want) {
		t.Fatalf("Tools = %v, want %v", agent.Tools, want)
	}
	for i, w := range want {
		if agent.Tools[i] != w {
			t.Errorf("Tools[%d] = %q, want %q", i, agent.Tools[i], w)
		}
	}
}

func TestParseAgent_ToolsCommaString(t *testing.T) {
	// Claude Code agent frontmatter commonly writes tools as a
	// comma-separated plain string (e.g. superpowers-chrome browser-user).
	data := []byte(`---
name: comma-tools
description: comma
tools: Read, Grep, Glob, Skill, mcp__plugin_superpowers-chrome_chrome__use_browser
---
Body.
`)
	agent, err := ParseAgent(data, "p")
	if err != nil {
		t.Fatalf("ParseAgent error: %v", err)
	}
	if agent.AllTools {
		t.Error("AllTools should be false")
	}
	want := []string{"read_file", "grep", "glob", "use_skill", "plugin_superpowers_chrome_chrome__use_browser"}
	if len(agent.Tools) != len(want) {
		t.Fatalf("Tools = %v, want %v", agent.Tools, want)
	}
	for i, w := range want {
		if agent.Tools[i] != w {
			t.Errorf("Tools[%d] = %q, want %q", i, agent.Tools[i], w)
		}
	}
}

func TestParseAgent_BlockScalarDescription(t *testing.T) {
	// Real plugins write a long description as a YAML block scalar with blank
	// lines and markup inside; the agent keeps the whole text.
	data := []byte(`---
name: block-description
description: |
  Use this agent when reviewing.

  <example>
  Context: a change just landed
  </example>
tools: Read, Grep
---
Body.
`)
	agent, err := ParseAgent(data, "p")
	if err != nil {
		t.Fatalf("ParseAgent error: %v", err)
	}
	const want = "Use this agent when reviewing.\n\n<example>\nContext: a change just landed\n</example>\n"
	if agent.Description != want {
		t.Errorf("Description = %q, want %q", agent.Description, want)
	}
	if len(agent.Tools) != 2 || agent.Tools[0] != "read_file" || agent.Tools[1] != "grep" {
		t.Errorf("Tools = %v, want [read_file grep]", agent.Tools)
	}
}

func TestParseAgent_ToolsSingleString(t *testing.T) {
	data := []byte(`---
name: single-tool
description: single
tools: Read
---
Body.
`)
	agent, err := ParseAgent(data, "p")
	if err != nil {
		t.Fatalf("ParseAgent error: %v", err)
	}
	if agent.AllTools {
		t.Error("AllTools should be false")
	}
	if len(agent.Tools) != 1 || agent.Tools[0] != "read_file" {
		t.Errorf("Tools = %v, want [read_file]", agent.Tools)
	}
}

func TestParseAgent_ToolsCommaStringMessy(t *testing.T) {
	// Extra whitespace, trailing comma, empty elements are tolerated.
	data := []byte(`---
name: messy-tools
description: messy
tools: "Read ,  Bash,, shell , "
---
Body.
`)
	agent, err := ParseAgent(data, "p")
	if err != nil {
		t.Fatalf("ParseAgent error: %v", err)
	}
	if len(agent.Tools) != 3 || agent.Tools[0] != "read_file" || agent.Tools[1] != "shell" || agent.Tools[2] != "shell" {
		t.Errorf("Tools = %v, want [read_file shell shell]", agent.Tools)
	}
}

func TestParseAgent_ToolsCommaStringAllElement(t *testing.T) {
	// "all"/"*" mixed into a comma list is rejected the same way as in a
	// YAML list: unrestricted access must use the scalar `tools: all`.
	for _, val := range []string{"Read, all", "Read, *"} {
		data := []byte("---\nname: comma-all\ndescription: bad\ntools: \"" + val + "\"\n---\nBody.\n")
		if _, err := ParseAgent(data, "p"); err == nil {
			t.Errorf("expected error for tools = %q", val)
		}
	}
}

func TestParseAgent_SkillsString(t *testing.T) {
	// Claude Code writes skills as a plain (possibly comma-separated) string.
	data := []byte(`---
name: string-skills
description: skills
skills: superpowers-chrome:browsing
---
Body.
`)
	agent, err := ParseAgent(data, "p")
	if err != nil {
		t.Fatalf("ParseAgent error: %v", err)
	}
	if len(agent.Skills) != 1 || agent.Skills[0] != "superpowers-chrome:browsing" {
		t.Errorf("Skills = %v, want [superpowers-chrome:browsing]", agent.Skills)
	}
}

func TestParseAgent_SkillsCommaString(t *testing.T) {
	data := []byte(`---
name: comma-skills
description: skills
skills: "a:one, b:two, "
---
Body.
`)
	agent, err := ParseAgent(data, "p")
	if err != nil {
		t.Fatalf("ParseAgent error: %v", err)
	}
	if len(agent.Skills) != 2 || agent.Skills[0] != "a:one" || agent.Skills[1] != "b:two" {
		t.Errorf("Skills = %v, want [a:one b:two]", agent.Skills)
	}
}

func TestParseAgent_ToolsStarScalar(t *testing.T) {
	data := []byte(`---
name: star
description: star
tools: "*"
---
Body.
`)
	_, err := ParseAgent(data, "p")
	if err == nil {
		t.Fatal("expected error for tools = *")
	}
}

func TestParseAgent_ToolsListAll(t *testing.T) {
	data := []byte(`---
name: list-all
description: bad
tools:
  - all
---
Body.
`)
	_, err := ParseAgent(data, "p")
	if err == nil {
		t.Fatal("expected error for tools list containing all")
	}
}

func TestParseAgent_ToolsListStar(t *testing.T) {
	data := []byte(`---
name: list-star
description: bad
tools:
  - "*"
---
Body.
`)
	_, err := ParseAgent(data, "p")
	if err == nil {
		t.Fatal("expected error for tools list containing *")
	}
}

func TestParseAgent_ToolsInvalidType(t *testing.T) {
	data := []byte(`---
name: bad-tools
description: bad
tools: 123
---
Body.
`)
	_, err := ParseAgent(data, "p")
	if err == nil {
		t.Fatal("expected error for tools = 123")
	}
}

func TestParseAgent_SkillsList(t *testing.T) {
	data := []byte(`---
name: skills
description: skills
skills:
  - brainstorming
  - research
---
Body.
`)
	agent, err := ParseAgent(data, "p")
	if err != nil {
		t.Fatalf("ParseAgent error: %v", err)
	}
	if len(agent.Skills) != 2 || agent.Skills[0] != "brainstorming" || agent.Skills[1] != "research" {
		t.Errorf("Skills = %v", agent.Skills)
	}
}

func TestParseAgent_SkillsInvalidType(t *testing.T) {
	data := []byte(`---
name: bad-skills
description: bad
skills: 123
---
Body.
`)
	_, err := ParseAgent(data, "p")
	if err == nil {
		t.Fatal("expected error for skills of non-string, non-list type")
	}
}

func TestParseAgent_TasksList(t *testing.T) {
	data := []byte(`---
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
`)
	agent, err := ParseAgent(data, "p")
	if err != nil {
		t.Fatalf("ParseAgent error: %v", err)
	}
	if len(agent.Tasks) != 3 {
		t.Fatalf("Tasks = %v, want 3", agent.Tasks)
	}
	for i, want := range []struct{ title, prompt, insert string }{{"T", "P", ""}, {"U", "Q", "parent_tasks"}, {"V", "R", ""}} {
		got := agent.Tasks[i]
		if got.Title != want.title || got.Prompt != want.prompt || got.Insert != want.insert {
			t.Errorf("Task[%d] = %+v, want %+v", i, got, want)
		}
	}
}

func TestParseAgent_TasksInvalidType(t *testing.T) {
	data := []byte(`---
name: bad-tasks
description: bad
tasks: not-a-list
---
Body.
`)
	_, err := ParseAgent(data, "p")
	if err == nil {
		t.Fatal("expected error for tasks not a list")
	}
}

// TestParseAgent_TaskInvalidReasoningEffort pins the reasoning_effort
// vocabulary guard at plugin-agent config load: a task with an unknown
// reasoning_effort level fails the whole agent parse loudly, naming the
// task title and the bad value, instead of silently baking it into every
// session that uses the agent.
func TestParseAgent_TaskInvalidReasoningEffort(t *testing.T) {
	data := []byte(`---
name: bad-effort
description: bad effort
tasks:
  - title: Review
    prompt: Review this code
    reasoning_effort: ultra
---
Body.
`)
	_, err := ParseAgent(data, "p")
	if err == nil {
		t.Fatal("expected error for invalid reasoning_effort")
	}
	if !strings.Contains(err.Error(), "Review") {
		t.Errorf("error %q does not name task title %q", err.Error(), "Review")
	}
	if !strings.Contains(err.Error(), "ultra") {
		t.Errorf("error %q does not name invalid value %q", err.Error(), "ultra")
	}
}

func TestParseAgent_ModelOverride(t *testing.T) {
	data := []byte(`---
name: model-test
description: model
model: opus
---
Body.
`)
	agent, err := ParseAgent(data, "p")
	if err != nil {
		t.Fatalf("ParseAgent error: %v", err)
	}
	if agent.Model != "opus" {
		t.Errorf("Model = %q, want opus", agent.Model)
	}
}

func TestParseAgent_ColorOverride(t *testing.T) {
	data := []byte(`---
name: color-test
description: color
color: red
---
Body.
`)
	agent, err := ParseAgent(data, "p")
	if err != nil {
		t.Fatalf("ParseAgent error: %v", err)
	}
	if agent.Color != "red" {
		t.Errorf("Color = %q, want red", agent.Color)
	}
}

func TestParseAgent_SystemPromptFromBody(t *testing.T) {
	data := []byte(`---
name: sys
description: sys
---
# Heading
Some text.
More text.
`)
	agent, err := ParseAgent(data, "p")
	if err != nil {
		t.Fatalf("ParseAgent error: %v", err)
	}
	want := "# Heading\nSome text.\nMore text.\n"
	if agent.SystemPrompt != want {
		t.Errorf("SystemPrompt = %q, want %q", agent.SystemPrompt, want)
	}
}

func TestParseAgent_InvalidFrontmatter(t *testing.T) {
	data := []byte(`---
not yaml: [}
---
Body.
`)
	_, err := ParseAgent(data, "p")
	if err == nil {
		t.Fatal("expected error for invalid frontmatter")
	}
}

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

func TestDiscoverPluginAgents_NoDir(t *testing.T) {
	dir := t.TempDir()
	agents, _, err := discoverPluginAgents(dir, nil, "p", nil)
	if err != nil {
		t.Fatalf("discoverPluginAgents error: %v", err)
	}
	if len(agents) != 0 {
		t.Errorf("expected 0 agents, got %d", len(agents))
	}
}

// Only .md files in agents/ are agents. The .txt file carries a valid agent
// definition so it is skipped by its suffix, not because it fails to parse.
func TestDiscoverPluginAgents_IgnoresNonMarkdownFiles(t *testing.T) {
	dir := t.TempDir()
	agentsDir := filepath.Join(dir, "agents")
	if err := os.MkdirAll(agentsDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	const definition = "---\nname: %s\ndescription: Agent\n---\nBody.\n"
	for file, name := range map[string]string{"reviewer.md": "reviewer", "notes.txt": "from-text"} {
		if err := os.WriteFile(filepath.Join(agentsDir, file), []byte(fmt.Sprintf(definition, name)), 0644); err != nil {
			t.Fatalf("write %s: %v", file, err)
		}
	}
	agents, skipped, err := discoverPluginAgents(dir, nil, "p", nil)
	if err != nil {
		t.Fatalf("discoverPluginAgents error: %v", err)
	}
	if _, ok := agents["p:reviewer"]; !ok || len(agents) != 1 {
		t.Fatalf("agents = %v, want only p:reviewer", agents)
	}
	if len(skipped) != 0 {
		t.Fatalf("skipped = %v, want none", skipped)
	}
}

func TestDiscoverPluginAgents_BadAgentFile(t *testing.T) {
	dir := t.TempDir()
	agentsDir := filepath.Join(dir, "agents")
	os.MkdirAll(agentsDir, 0755)
	os.WriteFile(filepath.Join(agentsDir, "bad.md"), []byte(`---
not yaml: [}
---
`), 0644)
	agents, skipped, err := discoverPluginAgents(dir, nil, "p", nil)
	if err != nil {
		t.Fatalf("a bad agent file must be skipped, not fail discovery: %v", err)
	}
	if len(agents) != 0 || len(skipped) != 1 || skipped[0].Kind != "agent" {
		t.Fatalf("agents = %v, skipped = %v, want the bad file skipped", agents, skipped)
	}
}

// A rejected agent file yields the zero Agent, never the fields parsed before
// the bad one.
func TestParseAgent_RejectedShapesReturnNoAgent(t *testing.T) {
	for name, frontmatter := range map[string]string{
		"empty name":            "name: \ndescription: d\n",
		"tools star string":     "name: a\ndescription: d\ntools: \"*\"\n",
		"non-string tool":       "name: a\ndescription: d\ntools:\n  - Read\n  - 7\n",
		"non-list tools":        "name: a\ndescription: d\ntools: 7\n",
		"non-string skill":      "name: a\ndescription: d\nskills:\n  - 7\n",
		"non-list skills":       "name: a\ndescription: d\nskills: 7\n",
		"scalar tasks":          "name: a\ndescription: d\ntasks: one\n",
		"non-object task entry": "name: a\ndescription: d\ntasks:\n  - one\n",
	} {
		t.Run(name, func(t *testing.T) {
			agent, err := ParseAgent([]byte("---\n"+frontmatter+"---\nbody\n"), "p")
			if err == nil || !reflect.DeepEqual(agent, Agent{}) {
				t.Fatalf("ParseAgent = %+v, %v, want an error and the zero Agent", agent, err)
			}
		})
	}
}

// Tool names the runtime resolves later are kept as written, and blank skill
// entries are dropped like empty comma segments.
func TestParseAgent_KeepsUnknownToolsAndDropsBlankSkills(t *testing.T) {
	agent, err := ParseAgent([]byte("---\nname: a\ndescription: d\ntools: unknown\nskills:\n  - '  '\n  - real\n---\n"), "p")
	if err != nil {
		t.Fatalf("ParseAgent: %v", err)
	}
	if !reflect.DeepEqual(agent.Tools, []string{"unknown"}) || !reflect.DeepEqual(agent.Skills, []string{"real"}) {
		t.Fatalf("Tools = %v, Skills = %v, want [unknown] and [real]", agent.Tools, agent.Skills)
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
		errContains []string
	}{
		{
			name:        "missing_name",
			data:        "---\ndescription: No name here\n---\nBody.\n",
			errContains: []string{"name"},
		},
		{
			name:        "missing_description",
			data:        "---\nname: no-desc\n---\nBody.\n",
			errContains: []string{"description"},
		},
		{
			name:        "empty_name",
			data:        "---\nname: \"\"\ndescription: desc\n---\nBody.\n",
			errContains: []string{"name"},
		},
		{
			name:        "empty_description",
			data:        "---\nname: name\ndescription: \"\"\n---\nBody.\n",
			errContains: []string{"description"},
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
