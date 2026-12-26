package plugin

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestMergeCommands(t *testing.T) {
	t.Parallel()
	instances := []Instance{
		{Commands: map[string]Command{
			"p:review": {Name: "review", PluginName: "p", Source: "plugin"},
		}},
	}
	evenerwide := map[string]Command{
		"review": {Name: "review", Source: "user"},
	}
	got := MergeCommands(instances, evenerwide)
	if len(got) != 2 {
		t.Fatalf("got %d entries, want 2: %v", len(got), maps.Keys(got))
	}
	if got["review"].Source != "user" || got["p:review"].Source != "plugin" {
		t.Errorf("got %+v, want bare key = user command, namespaced key = plugin command", got)
	}
	// Nil inputs are safe.
	if merged := MergeCommands(nil, nil); len(merged) != 0 {
		t.Errorf("MergeCommands(nil, nil) = %v, want empty", merged)
	}
}

func TestDiscoverPluginCommands_RelativePluginDirSetsAbsoluteFile(t *testing.T) {
	t.Parallel()
	dir, err := os.MkdirTemp(".", "commands-relative-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	commandsDir := filepath.Join(dir, "commands")
	if err := os.MkdirAll(commandsDir, 0755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(commandsDir, "hello.md")
	if err := os.WriteFile(file, []byte("body"), 0644); err != nil {
		t.Fatal(err)
	}
	commands, _, err := discoverPluginCommands(dir, nil, "p", nil)
	if err != nil {
		t.Fatalf("discoverPluginCommands: %v", err)
	}
	cmd := commands["p:hello"]
	if !filepath.IsAbs(cmd.File) {
		t.Errorf("File = %q, want absolute path", cmd.File)
	}
	absFile, err := filepath.Abs(file)
	if err != nil {
		t.Fatal(err)
	}
	if cmd.File != absFile {
		t.Errorf("File = %q, want %q", cmd.File, absFile)
	}
}

// TestDiscoverPluginCommands_Override covers discoverPluginCommands's override
// branch: a manifest-declared custom commands path supplements the default
// commands/ dir (mirrors TestDiscoverPluginAgents_Override).
func TestDiscoverPluginCommands_Override(t *testing.T) {
	dir := t.TempDir()
	customDir := filepath.Join(dir, "extra-commands")
	if err := os.MkdirAll(customDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(customDir, "extra.md"), []byte(`---
description: Extra command
---
Body.
`), 0644); err != nil {
		t.Fatal(err)
	}

	override, err := json.Marshal("extra-commands")
	if err != nil {
		t.Fatal(err)
	}
	commands, _, err := discoverPluginCommands(dir, override, "p", nil)
	if err != nil {
		t.Fatalf("discoverPluginCommands error: %v", err)
	}
	if _, ok := commands["p:extra"]; !ok {
		t.Fatalf("expected override dir command to be discovered, got %v", commands)
	}
}

func TestParseCommand(t *testing.T) {
	for _, tc := range []struct {
		name       string
		data       string
		cmdName    string
		pluginName string
		want       Command
	}{
		{
			name:       "full_frontmatter",
			cmdName:    "commit",
			pluginName: "test-plugin",
			data: `---
description: Create a git commit
argument-hint: "[message]"
allowed-tools:
  - Bash(git add:*)
  - Bash(git commit:*)
model: sonnet
---
# Commit
Create a commit with message: $ARGUMENTS
`,
			want: Command{
				Name: "commit", Description: "Create a git commit", ArgumentHint: "[message]", Model: "sonnet",
				AllowedTools: []string{"Bash(git add:*)", "Bash(git commit:*)"},
				Body:         "# Commit\nCreate a commit with message: $ARGUMENTS\n", PluginName: "test-plugin",
			},
		},
		{
			name:       "minimal_frontmatter",
			cmdName:    "minimal-cmd",
			pluginName: "p",
			data: `---
description: Does the minimum
---
Body here.
`,
			want: Command{Name: "minimal-cmd", Description: "Does the minimum", Body: "Body here.\n", PluginName: "p"},
		},
		{
			name:       "no_frontmatter",
			cmdName:    "bare",
			pluginName: "p",
			data:       "Just do the thing, no frontmatter at all.\n",
			want:       Command{Name: "bare", Body: "Just do the thing, no frontmatter at all.\n", PluginName: "p"},
		},
		{
			name:       "frontmatter_name_ignored",
			cmdName:    "real-name",
			pluginName: "p",
			data: `---
name: something-else-entirely
description: d
---
Body.
`,
			want: Command{Name: "real-name", Description: "d", Body: "Body.\n", PluginName: "p"},
		},
		{
			name:       "allowed_tools_not_a_list",
			cmdName:    "bad-tools",
			pluginName: "p",
			data: `---
description: bad
allowed-tools: "not-a-list"
---
Body.
`,
			want: Command{Name: "bad-tools", Description: "bad", Body: "Body.\n", PluginName: "p"},
		},
		{
			name:       "allowed_tools_non_string_skipped",
			cmdName:    "mixed-tools",
			pluginName: "p",
			data: `---
description: bad
allowed-tools:
  - Bash
  - 123
  - Read
---
Body.
`,
			want: Command{Name: "mixed-tools", Description: "bad", AllowedTools: []string{"Bash", "Read"},
				Body: "Body.\n", PluginName: "p"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseCommand([]byte(tc.data), tc.cmdName, tc.pluginName)
			if err != nil {
				t.Fatalf("ParseCommand error: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ParseCommand = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestParseCommandRejects(t *testing.T) {
	got, err := ParseCommand([]byte("---\nnot yaml: [}\n---\nBody.\n"), "bad", "p")
	if err == nil {
		t.Fatal("expected ParseCommand to fail")
	}
	if !reflect.DeepEqual(got, Command{}) {
		t.Errorf("ParseCommand = %+v, want the zero Command", got)
	}
}

func TestDiscoverPluginCommands_Cases(t *testing.T) {
	for _, tc := range []struct {
		name            string
		pluginName      string
		files           map[string]string
		dirs            []string
		want            map[string]Command
		wantSkippedKind string
	}{
		{
			name:       "sets_source_and_file",
			pluginName: "p",
			files:      map[string]string{"hello.md": "body"},
			want: map[string]Command{
				"p:hello": {Name: "hello", Body: "body", PluginName: "p", Source: "plugin", File: "hello.md"},
			},
		},
		{
			name:       "discovers_commands_with_metadata",
			pluginName: "my-plugin",
			files: map[string]string{
				"cmd-a.md": "---\ndescription: Command A\n---\n# A\n",
				"cmd-b.md": "---\ndescription: Command B\nmodel: opus\n---\n# B\n",
			},
			want: map[string]Command{
				"my-plugin:cmd-a": {Name: "cmd-a", Description: "Command A", Body: "# A\n", PluginName: "my-plugin", Source: "plugin", File: "cmd-a.md"},
				"my-plugin:cmd-b": {Name: "cmd-b", Description: "Command B", Model: "opus", Body: "# B\n", PluginName: "my-plugin", Source: "plugin", File: "cmd-b.md"},
			},
		},
		{
			name:       "frontmatter_less_file",
			pluginName: "p",
			files:      map[string]string{"par.md": "Assign two subagents to review adversarially.\n"},
			want: map[string]Command{
				"p:par": {Name: "par", Body: "Assign two subagents to review adversarially.\n", PluginName: "p", Source: "plugin", File: "par.md"},
			},
		},
		{
			name:       "no_commands_directory",
			pluginName: "p",
		},
		{
			name:            "malformed_command_file_skipped",
			pluginName:      "p",
			files:           map[string]string{"bad.md": "---\nnot yaml: [}\n---\n"},
			wantSkippedKind: "command",
		},
		{
			name:       "ignores_non_markdown_files_and_subdirectories",
			pluginName: "p",
			dirs:       []string{"subdir"},
			files:      map[string]string{"notes.txt": "not a command"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			commandsDir := filepath.Join(dir, "commands")
			for _, sub := range tc.dirs {
				if err := os.MkdirAll(filepath.Join(commandsDir, sub), 0755); err != nil {
					t.Fatal(err)
				}
			}
			for name, content := range tc.files {
				writeAgentFile(t, dir, "commands", name, content)
			}
			commands, skipped, err := discoverPluginCommands(dir, nil, tc.pluginName, nil)
			if err != nil {
				t.Fatalf("discoverPluginCommands error: %v", err)
			}
			want := make(map[string]Command, len(tc.want))
			for key, cmd := range tc.want {
				if cmd.File != "" {
					cmd.File = filepath.Join(commandsDir, cmd.File)
				}
				want[key] = cmd
			}
			if !reflect.DeepEqual(commands, want) {
				t.Errorf("commands = %+v, want %+v", commands, want)
			}
			if tc.wantSkippedKind == "" {
				if len(skipped) != 0 {
					t.Errorf("skipped = %v, want none", skipped)
				}
				return
			}
			if len(skipped) != 1 || skipped[0].Kind != tc.wantSkippedKind {
				t.Errorf("skipped = %v, want one %s file", skipped, tc.wantSkippedKind)
			}
		})
	}
}

func TestResolveCommand(t *testing.T) {
	fooA := Command{Name: "foo", PluginName: "plugin-a"}
	fooB := Command{Name: "foo", PluginName: "plugin-b"}
	for _, tc := range []struct {
		name     string
		commands map[string]Command
		lookup   string
		want     Command
		wantErr  error
		repeat   int
	}{
		{
			name:     "exact_match",
			commands: map[string]Command{"plugin-a:foo": fooA},
			lookup:   "plugin-a:foo",
			want:     fooA,
		},
		{
			name:     "unqualified_match",
			commands: map[string]Command{"plugin-a:foo": fooA},
			lookup:   "foo",
			want:     fooA,
		},
		{
			name:     "not_found",
			commands: map[string]Command{"plugin-a:foo": fooA},
			lookup:   "bar",
			wantErr:  ErrCommandNotFound,
		},
		{
			name:     "ambiguous_unqualified_name",
			commands: map[string]Command{"plugin-a:foo": fooA, "plugin-b:foo": fooB},
			lookup:   "foo",
			wantErr:  ErrAmbiguousCommand,
			repeat:   50,
		},
		{
			name:     "qualified_name_disambiguates",
			commands: map[string]Command{"plugin-a:foo": fooA, "plugin-b:foo": fooB},
			lookup:   "plugin-b:foo",
			want:     fooB,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repeat := tc.repeat
			if repeat == 0 {
				repeat = 1
			}
			for range repeat {
				got, err := ResolveCommand(tc.commands, tc.lookup)
				if tc.wantErr != nil {
					if !errors.Is(err, tc.wantErr) {
						t.Fatalf("ResolveCommand(%q) error = %v, want %v", tc.lookup, err, tc.wantErr)
					}
					if !reflect.DeepEqual(got, Command{}) {
						t.Errorf("ResolveCommand(%q) = %+v, want the zero Command", tc.lookup, got)
					}
					continue
				}
				if err != nil {
					t.Fatalf("ResolveCommand(%q) error = %v", tc.lookup, err)
				}
				if !reflect.DeepEqual(got, tc.want) {
					t.Errorf("ResolveCommand(%q) = %+v, want %+v", tc.lookup, got, tc.want)
				}
			}
		})
	}
}
