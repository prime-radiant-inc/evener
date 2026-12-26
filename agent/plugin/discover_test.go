package plugin

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestDiscoverPluginHooks covers discoverPluginHooksDiag's manifest-shape branches
// (gremlins flagged hooks.go:392-408 as not covered): hooks given as a STRING
// path to a hooks file vs an inline OBJECT, and a missing file. The existing
// hooks_test only drives parsePluginHooksDiag directly, never the discover/file path.
func TestDiscoverPluginHooks(t *testing.T) {
	hooksJSON := `{"hooks":{"PreToolUse":[{"matcher":"Write","hooks":[{"type":"command","command":"echo hi","timeout":10}]}]}}`

	t.Run("string path to a hooks file", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "hooks.json"), []byte(hooksJSON), 0o644); err != nil {
			t.Fatal(err)
		}
		manifestHooks, _ := json.Marshal("hooks.json") // a JSON string value = path
		hooks, _, _, err := discoverPluginHooksDiag(dir, manifestHooks, "p", nil)
		if err != nil {
			t.Fatalf("discoverPluginHooksDiag: %v", err)
		}
		got := hooks[HookPreToolUse]
		if len(got) != 1 {
			t.Fatalf("PreToolUse = %d, want 1", len(got))
		}
		if got[0].SourcePath == "" {
			t.Error("SourcePath empty, want the resolved hooks file path")
		}
	})

	t.Run("inline object", func(t *testing.T) {
		hooks, _, _, err := discoverPluginHooksDiag(t.TempDir(), json.RawMessage(hooksJSON), "p", nil)
		if err != nil {
			t.Fatalf("discoverPluginHooksDiag: %v", err)
		}
		if len(hooks[HookPreToolUse]) != 1 {
			t.Fatalf("PreToolUse = %d, want 1", len(hooks[HookPreToolUse]))
		}
	})

	t.Run("missing hooks file errors", func(t *testing.T) {
		manifestHooks, _ := json.Marshal("nonexistent.json")
		if _, _, _, err := discoverPluginHooksDiag(t.TempDir(), manifestHooks, "p", nil); err == nil {
			t.Fatal("err = nil, want a read error for a missing hooks file")
		}
	})

	t.Run("unterminated hooks path errors", func(t *testing.T) {
		if _, _, _, err := discoverPluginHooksDiag(t.TempDir(), json.RawMessage(`"unterminated`), "p", nil); err == nil {
			t.Fatal("err = nil, want a parse error for a malformed hooks path")
		}
	})

	t.Run("default hooks path that is a directory errors", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "hooks", "hooks.json"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := discoverPluginHooksDiag(dir, nil, "p", nil); err == nil {
			t.Fatal("err = nil, want a read error for a hooks.json directory")
		}
	})
}

func TestDiscoverPluginHooks_Cases(t *testing.T) {
	const hooksJSON = `{"hooks":{"PreToolUse":[{"matcher":"Write","hooks":[{"type":"command","command":"echo hi","timeout":10}]}]}}`
	for _, tc := range []struct {
		name          string
		files         map[string]string
		dirs          []string
		manifestHooks json.RawMessage
		wantErr       bool
		wantHooks     int
		wantSource    bool
	}{
		{
			name:          "string_path_to_hooks_file",
			files:         map[string]string{"hooks.json": hooksJSON},
			manifestHooks: json.RawMessage(`"hooks.json"`),
			wantHooks:     1,
			wantSource:    true,
		},
		{
			name:          "inline_object",
			manifestHooks: json.RawMessage(hooksJSON),
			wantHooks:     1,
		},
		{
			name:          "missing_hooks_file_errors",
			manifestHooks: json.RawMessage(`"nonexistent.json"`),
			wantErr:       true,
		},
		{
			name:          "unterminated_hooks_path_errors",
			manifestHooks: json.RawMessage(`"unterminated`),
			wantErr:       true,
		},
		{
			name:    "default_hooks_path_is_directory_errors",
			dirs:    []string{"hooks/hooks.json"},
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			loadFixtureFiles(t, dir, tc.files)
			for _, rel := range tc.dirs {
				mustMkdirAll(t, filepath.Join(dir, rel))
			}
			hooks, _, _, err := discoverPluginHooksDiag(dir, tc.manifestHooks, "p", nil)
			if tc.wantErr {
				if err == nil {
					t.Fatal("err = nil, want an error")
				}
				return
			}
			if err != nil {
				t.Fatalf("discoverPluginHooksDiag: %v", err)
			}
			got := hooks[HookPreToolUse]
			if len(got) != tc.wantHooks {
				t.Fatalf("PreToolUse = %d, want %d", len(got), tc.wantHooks)
			}
			if tc.wantSource && got[0].SourcePath == "" {
				t.Error("SourcePath empty, want the resolved hooks file path")
			}
		})
	}
}

// TestDiscoverPluginAgents_Override covers discoverPluginAgents's override branch
// (gremlins flagged agents.go:168 as not covered): the agents override is parsed
// and folded into the scanned dirs. The existing TestDiscoverPluginAgents only
// passes a nil override (the false branch).
func TestDiscoverPluginAgents_Override(t *testing.T) {
	t.Run("override adds a custom dir", func(t *testing.T) {
		dir := t.TempDir()
		writeAgentFile(t, dir, "extra", "other.md", "---\nname: other\ndescription: d\n---\nx\n")
		override, _ := json.Marshal([]string{"extra"})
		agents, _, err := discoverPluginAgents(dir, override, "p", nil)
		if err != nil {
			t.Fatalf("discoverPluginAgents: %v", err)
		}
		if _, ok := agents["p:other"]; !ok {
			t.Fatalf("agents = %v, want p:other from the override dir", agents)
		}
	})

	t.Run("override entry may be a single .md file", func(t *testing.T) {
		// Claude Code manifests list individual agent files, e.g.
		// superpowers-chrome's "agents": ["./agents/browser-user.md"].
		dir := t.TempDir()
		writeAgentFile(t, dir, "agents", "browser-user.md", "---\nname: browser-user\ndescription: d\ntools: Read, Grep\n---\nx\n")
		override, _ := json.Marshal([]string{"./agents/browser-user.md"})
		agents, _, err := discoverPluginAgents(dir, override, "p", nil)
		if err != nil {
			t.Fatalf("discoverPluginAgents: %v", err)
		}
		if _, ok := agents["p:browser-user"]; !ok {
			t.Fatalf("agents = %v, want p:browser-user from the file override", agents)
		}
	})

	t.Run("malformed override errors", func(t *testing.T) {
		if _, _, err := discoverPluginAgents(t.TempDir(), json.RawMessage(`{bad`), "p", nil); err == nil {
			t.Fatal("err = nil, want an agents-override parse error")
		}
	})
}

// TestDiscoverPluginCommands_FileOverride: Claude Code manifests may list
// individual command files in the commands override, not just directories.
func TestDiscoverPluginCommands_FileOverride(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "extra")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "solo.md"), []byte("---\ndescription: Solo\n---\n# S\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	override, _ := json.Marshal([]string{"./extra/solo.md"})
	commands, _, err := discoverPluginCommands(dir, override, "p", nil)
	if err != nil {
		t.Fatalf("discoverPluginCommands: %v", err)
	}
	if _, ok := commands["p:solo"]; !ok {
		t.Fatalf("commands = %v, want p:solo from the file override", commands)
	}
}

// A commands override that is not JSON fails discovery, like the agents one.
func TestDiscoverPluginCommands_MalformedOverrideErrors(t *testing.T) {
	if _, _, err := discoverPluginCommands(t.TempDir(), json.RawMessage(`{bad`), "p", nil); err == nil {
		t.Fatal("err = nil, want a commands-override parse error")
	}
}

func TestDiscoverPluginOverrides(t *testing.T) {
	for _, tc := range []struct {
		name     string
		kind     string
		files    map[string]string
		override string
		wantKeys []string
		wantErr  bool
	}{
		{
			name:     "agents_dir_override",
			kind:     "agents",
			files:    map[string]string{"extra/other.md": "---\nname: other\ndescription: d\n---\nx\n"},
			override: `["extra"]`,
			wantKeys: []string{"p:other"},
		},
		{
			name:     "agents_single_file_override",
			kind:     "agents",
			files:    map[string]string{"agents/browser-user.md": "---\nname: browser-user\ndescription: d\ntools: Read, Grep\n---\nx\n"},
			override: `["./agents/browser-user.md"]`,
			wantKeys: []string{"p:browser-user"},
		},
		{
			name:     "agents_malformed_override_errors",
			kind:     "agents",
			override: `{bad`,
			wantErr:  true,
		},
		{
			name:     "commands_single_file_override",
			kind:     "commands",
			files:    map[string]string{"extra/solo.md": "---\ndescription: Solo\n---\n# S\n"},
			override: `["./extra/solo.md"]`,
			wantKeys: []string{"p:solo"},
		},
		{
			name:     "commands_malformed_override_errors",
			kind:     "commands",
			override: `{bad`,
			wantErr:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			loadFixtureFiles(t, dir, tc.files)
			override := json.RawMessage(tc.override)
			var keysFound map[string]bool
			var err error
			switch tc.kind {
			case "agents":
				agents, _, discoverErr := discoverPluginAgents(dir, override, "p", nil)
				err = discoverErr
				keysFound = make(map[string]bool, len(agents))
				for key := range agents {
					keysFound[key] = true
				}
			case "commands":
				commands, _, discoverErr := discoverPluginCommands(dir, override, "p", nil)
				err = discoverErr
				keysFound = make(map[string]bool, len(commands))
				for key := range commands {
					keysFound[key] = true
				}
			default:
				t.Fatalf("unknown component kind %q", tc.kind)
			}
			if tc.wantErr {
				if err == nil {
					t.Fatalf("err = nil, want a %s-override parse error", tc.kind)
				}
				return
			}
			if err != nil {
				t.Fatalf("discoverPlugin%s: %v", tc.kind, err)
			}
			for _, key := range tc.wantKeys {
				if !keysFound[key] {
					t.Fatalf("%s = %v, want %s", tc.kind, keysFound, key)
				}
			}
		})
	}
}

// An override that names a missing directory, or is not a path at all, adds
// nothing and leaves the default directory's components in place.
func TestDiscoverPluginComponents_UnusableOverrideKeepsDefaults(t *testing.T) {
	dir := t.TempDir()
	writeAgentFile(t, dir, "agents", "helper.md", "---\nname: helper\ndescription: d\n---\nx\n")
	writeAgentFile(t, dir, "commands", "hello.md", "hello\n")
	for _, override := range []string{`"missing-dir"`, `["missing-dir"]`, `7`, `{"dir": "x"}`, `[7]`} {
		t.Run(override, func(t *testing.T) {
			agents, skipped, err := discoverPluginAgents(dir, json.RawMessage(override), "p", nil)
			if err != nil || len(agents) != 1 || len(skipped) != 0 {
				t.Fatalf("agents = %v, skipped = %v, err = %v, want only the default dir's agent", agents, skipped, err)
			}
			commands, skipped, err := discoverPluginCommands(dir, json.RawMessage(override), "p", nil)
			if err != nil || len(commands) != 1 || len(skipped) != 0 {
				t.Fatalf("commands = %v, skipped = %v, err = %v, want only the default dir's command", commands, skipped, err)
			}
		})
	}
}

// Only Markdown files directly inside a component directory are components.
func TestDiscoverPluginComponents_IgnoresSubdirectoriesAndOtherFiles(t *testing.T) {
	dir := t.TempDir()
	for _, kind := range []string{"agents", "commands"} {
		writeAgentFile(t, dir, filepath.Join(kind, "nested"), "inner.md", "---\nname: inner\ndescription: d\n---\nx\n")
		writeAgentFile(t, dir, filepath.Join(kind, "directory.md"), "inner.md", "---\nname: inner\ndescription: d\n---\nx\n")
		writeAgentFile(t, dir, kind, "notes.txt", "---\nname: notes\ndescription: d\n---\nx\n")
	}
	if agents, skipped, err := discoverPluginAgents(dir, nil, "p", nil); err != nil || len(agents) != 0 || len(skipped) != 0 {
		t.Fatalf("agents = %v, skipped = %v, err = %v, want nothing", agents, skipped, err)
	}
	if commands, skipped, err := discoverPluginCommands(dir, nil, "p", nil); err != nil || len(commands) != 0 || len(skipped) != 0 {
		t.Fatalf("commands = %v, skipped = %v, err = %v, want nothing", commands, skipped, err)
	}
}

// A stat or directory-read failure other than "not found" is an error, not an
// empty component set.
func TestDiscoverPluginComponents_FilesystemFaultsPropagate(t *testing.T) {
	fault := errors.New("scripted filesystem fault")
	dir := t.TempDir()
	writeAgentFile(t, dir, "agents", "helper.md", "---\nname: helper\ndescription: d\n---\nx\n")
	writeAgentFile(t, dir, "commands", "hello.md", "hello\n")

	t.Run("stat fault", func(t *testing.T) {
		stubForTest(t, &pluginStat, func(string) (os.FileInfo, error) { return nil, fault })
		if files, err := componentMarkdownFilesWithReadSet([]string{"component"}, nil); err == nil {
			t.Fatalf("componentMarkdownFilesWithReadSet = %v, want the stat fault", files)
		}
		if _, _, err := discoverPluginAgents(dir, json.RawMessage(`"component"`), "p", nil); err == nil {
			t.Fatal("agent discovery swallowed the stat fault")
		}
		if _, _, err := discoverPluginCommands(dir, json.RawMessage(`"component"`), "p", nil); err == nil {
			t.Fatal("command discovery swallowed the stat fault")
		}
	})
	t.Run("directory read fault", func(t *testing.T) {
		stubForTest(t, &pluginReadDir, func(string) ([]os.DirEntry, error) { return nil, fault })
		if files, err := componentMarkdownFilesWithReadSet([]string{dir}, nil); err == nil {
			t.Fatalf("componentMarkdownFilesWithReadSet = %v, want the directory read fault", files)
		}
		if _, _, err := discoverPluginAgents(dir, nil, "p", nil); err == nil {
			t.Fatal("agent discovery swallowed the directory read fault")
		}
		if _, _, err := discoverPluginCommands(dir, nil, "p", nil); err == nil {
			t.Fatal("command discovery swallowed the directory read fault")
		}
	})
}

func writeAgentFile(t *testing.T, pluginDir, sub, name, content string) {
	t.Helper()
	dir := filepath.Join(pluginDir, sub)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
