package hostprovision

import (
	"slices"
	"testing"

	"primeradiant.com/evener/cmd/evener-hub/internal/launchconfig"
)

// TestMergePortableLaunchLayer_PreservesRemotePaths pins the merge boundary:
// only selected portable fields change, and the host's own path lists and
// file-backed prompt paths survive untouched. Switching a file-backed prompt
// to inline text is the one deliberate exception: it takes the mode and the
// text together, and only under overwrite.
func TestMergePortableLaunchLayer_PreservesRemotePaths(t *testing.T) {
	remote := launchconfig.Layer{
		Model:                  "old-model",
		Sandbox:                "none",
		SkillsDirs:             []string{"/host/skills"},
		PluginDirs:             []string{"/host/plugins"},
		MCPConfigs:             []string{"/host/mcp.json"},
		SystemPromptMode:       "file",
		SystemPromptFile:       "/host/prompt.md",
		SystemPromptAppendMode: "file",
		SystemPromptAppendFile: "/host/append.md",
		SystemPromptAppend:     []string{"/host/legacy-append.md"},
		TraceFile:              "/host/trace.jsonl",
		CPUProfile:             "/host/cpu.prof",
		ExportATIFPath:         "/host/atif.json",
		Env:                    map[string]string{"KEEP": "host", "SHARED": "host"},
	}
	local := launchconfig.Layer{
		Model:                  "new-model",
		Sandbox:                "none",
		SkillsDirs:             []string{"/controller/skills"},
		PluginDirs:             []string{"/controller/plugins"},
		MCPConfigs:             []string{"/controller/mcp.json"},
		SystemPromptMode:       "inline",
		SystemPromptText:       "inline system prompt",
		SystemPromptAppendMode: "inline",
		SystemPromptAppendText: "inline append",
		TraceFile:              "/controller/trace.jsonl",
		CPUProfile:             "/controller/cpu.prof",
		ExportATIFPath:         "/controller/atif.json",
		ModelFallbacks:         &[]string{},
		Env:                    map[string]string{"ADD": "local", "SHARED": "local"},
	}
	selected := map[string]bool{
		"model": true, "env": true, "model_fallbacks": true,
		"system_prompt_mode": true, "system_prompt_text": true,
		"system_prompt_append_mode": true, "system_prompt_append_text": true,
	}
	overwrite := map[string]bool{
		"model": true, "env": true,
		"system_prompt_mode": true, "system_prompt_text": true,
		"system_prompt_append_mode": true, "system_prompt_append_text": true,
	}

	merged, outcomes := MergePortableLaunchLayer(remote, local, selected, overwrite)
	if merged.Model != "new-model" {
		t.Fatalf("model = %q, want the selected local value", merged.Model)
	}
	if !slices.Equal(merged.SkillsDirs, remote.SkillsDirs) ||
		!slices.Equal(merged.PluginDirs, remote.PluginDirs) ||
		!slices.Equal(merged.MCPConfigs, remote.MCPConfigs) {
		t.Fatalf("host path lists changed: skills %v plugins %v mcp %v",
			merged.SkillsDirs, merged.PluginDirs, merged.MCPConfigs)
	}
	if merged.TraceFile != remote.TraceFile || merged.CPUProfile != remote.CPUProfile || merged.ExportATIFPath != remote.ExportATIFPath {
		t.Fatalf("host-local file fields changed: trace %q cpu %q atif %q",
			merged.TraceFile, merged.CPUProfile, merged.ExportATIFPath)
	}
	if merged.Env["KEEP"] != "host" || merged.Env["ADD"] != "local" || merged.Env["SHARED"] != "local" {
		t.Fatalf("env merge = %v, want KEEP host, ADD local, SHARED overwritten", merged.Env)
	}
	if remote.Env["SHARED"] != "host" {
		t.Fatal("the merge mutated the caller's remote env map")
	}
	if merged.ModelFallbacks == nil || len(*merged.ModelFallbacks) != 0 {
		t.Fatalf("explicit empty model_fallbacks = %v, want a non-nil empty list", merged.ModelFallbacks)
	}
	if merged.SystemPromptMode != "inline" || merged.SystemPromptText != "inline system prompt" || merged.SystemPromptFile != "" {
		t.Fatalf("inline prompt switch = mode %q text %q file %q, want inline text with the file path cleared",
			merged.SystemPromptMode, merged.SystemPromptText, merged.SystemPromptFile)
	}
	if merged.SystemPromptAppendMode != "inline" || merged.SystemPromptAppendText != "inline append" ||
		merged.SystemPromptAppendFile != "" || len(merged.SystemPromptAppend) != 0 {
		t.Fatalf("inline append switch = mode %q text %q file %q legacy %v, want inline text with file and legacy list cleared",
			merged.SystemPromptAppendMode, merged.SystemPromptAppendText, merged.SystemPromptAppendFile, merged.SystemPromptAppend)
	}
	if !hasLaunchOutcome(outcomes, "model", ActionUpdated) || !hasLaunchOutcome(outcomes, "env", ActionUpdated) {
		t.Fatalf("outcomes = %+v, want model and env updated", outcomes)
	}
}

// TestMergePortableLaunchLayer_LeavesConflictsWithoutOverwrite pins that a
// selected field the host already sets differently stays the host's value when
// overwrite was not requested, and a file-backed prompt is never displaced.
func TestMergePortableLaunchLayer_LeavesConflictsWithoutOverwrite(t *testing.T) {
	remote := launchconfig.Layer{
		Model:            "host-model",
		SystemPromptMode: "file",
		SystemPromptFile: "/host/prompt.md",
		Env:              map[string]string{"SHARED": "host"},
	}
	local := launchconfig.Layer{
		Model:            "local-model",
		SystemPromptMode: "inline",
		SystemPromptText: "local text",
		Env:              map[string]string{"SHARED": "local", "ADD": "local"},
	}
	selected := map[string]bool{"model": true, "env": true, "system_prompt_text": true}

	merged, outcomes := MergePortableLaunchLayer(remote, local, selected, nil)
	if merged.Model != "host-model" {
		t.Fatalf("model = %q, want the host value without overwrite", merged.Model)
	}
	if merged.SystemPromptFile != "/host/prompt.md" || merged.SystemPromptMode != "file" || merged.SystemPromptText != "" {
		t.Fatalf("file-backed prompt changed without overwrite: mode %q file %q text %q",
			merged.SystemPromptMode, merged.SystemPromptFile, merged.SystemPromptText)
	}
	if merged.Env["SHARED"] != "host" || merged.Env["ADD"] != "local" {
		t.Fatalf("env = %v, want SHARED kept and ADD merged", merged.Env)
	}
	if !hasLaunchOutcome(outcomes, "model", ActionSkipped) ||
		!hasLaunchOutcome(outcomes, "system_prompt_text", ActionSkipped) {
		t.Fatalf("outcomes = %+v, want model and prompt text skipped", outcomes)
	}
	if !hasLaunchOutcome(outcomes, "env", ActionAdded) {
		t.Fatalf("outcomes = %+v, want env reported as added", outcomes)
	}
}

func hasLaunchOutcome(outcomes []LaunchMergeOutcome, field, action string) bool {
	for _, outcome := range outcomes {
		if outcome.Field == field && outcome.Action == action {
			return true
		}
	}
	return false
}

// TestMergePortableLaunchLayer_MergesEachPromptFamilyAsAUnit pins the prompt
// contract: a prompt's mode and text travel together, because the mode alone
// names nothing the host can read and switching to inline text clears the
// file-backed prompt it replaces. The legacy file list is file-backed state
// even without a mode.
func TestMergePortableLaunchLayer_MergesEachPromptFamilyAsAUnit(t *testing.T) {
	localAppend := launchconfig.Layer{SystemPromptAppendMode: "inline", SystemPromptAppendText: "local append"}
	localPrompt := launchconfig.Layer{SystemPromptMode: "inline", SystemPromptText: "local prompt"}

	t.Run("legacy append mode alone is skipped", func(t *testing.T) {
		remote := launchconfig.Layer{SystemPromptAppend: []string{"/host/append.md"}}
		merged, outcomes := MergePortableLaunchLayer(remote, localAppend,
			map[string]bool{"system_prompt_append_mode": true}, nil)
		if !hasLaunchOutcome(outcomes, "system_prompt_append_mode", ActionSkipped) {
			t.Fatalf("outcomes = %+v, want the append mode skipped", outcomes)
		}
		if merged.SystemPromptAppendMode != "" || !slices.Equal(merged.SystemPromptAppend, []string{"/host/append.md"}) {
			t.Fatalf("append = mode %q legacy %v, want the host's legacy list untouched",
				merged.SystemPromptAppendMode, merged.SystemPromptAppend)
		}
	})

	t.Run("legacy append mode alone stays skipped under overwrite", func(t *testing.T) {
		remote := launchconfig.Layer{SystemPromptAppend: []string{"/host/append.md"}}
		merged, outcomes := MergePortableLaunchLayer(remote, localAppend,
			map[string]bool{"system_prompt_append_mode": true},
			map[string]bool{"system_prompt_append_mode": true})
		if !hasLaunchOutcome(outcomes, "system_prompt_append_mode", ActionSkipped) {
			t.Fatalf("outcomes = %+v, want the append mode skipped without its text", outcomes)
		}
		if !slices.Equal(merged.SystemPromptAppend, []string{"/host/append.md"}) {
			t.Fatalf("legacy append = %v, want the host's list preserved", merged.SystemPromptAppend)
		}
	})

	t.Run("legacy append mode and text switch to inline under overwrite", func(t *testing.T) {
		remote := launchconfig.Layer{SystemPromptAppend: []string{"/host/append.md"}}
		merged, outcomes := MergePortableLaunchLayer(remote, localAppend,
			map[string]bool{"system_prompt_append_mode": true, "system_prompt_append_text": true},
			map[string]bool{"system_prompt_append_mode": true, "system_prompt_append_text": true})
		for _, field := range []string{"system_prompt_append_mode", "system_prompt_append_text"} {
			if !hasLaunchOutcome(outcomes, field, ActionUpdated) {
				t.Fatalf("outcomes = %+v, want %s updated", outcomes, field)
			}
		}
		if merged.SystemPromptAppendMode != "inline" || merged.SystemPromptAppendText != "local append" ||
			merged.SystemPromptAppend != nil {
			t.Fatalf("append = mode %q text %q legacy %v, want inline text with the legacy list cleared",
				merged.SystemPromptAppendMode, merged.SystemPromptAppendText, merged.SystemPromptAppend)
		}
	})

	t.Run("prompt text alone does not displace a file-backed prompt", func(t *testing.T) {
		remote := launchconfig.Layer{SystemPromptMode: "file", SystemPromptFile: "/host/prompt.md"}
		merged, outcomes := MergePortableLaunchLayer(remote, localPrompt,
			map[string]bool{"system_prompt_text": true},
			map[string]bool{"system_prompt_text": true})
		if !hasLaunchOutcome(outcomes, "system_prompt_text", ActionSkipped) {
			t.Fatalf("outcomes = %+v, want the prompt text skipped without its mode", outcomes)
		}
		if merged.SystemPromptMode != "file" || merged.SystemPromptFile != "/host/prompt.md" || merged.SystemPromptText != "" {
			t.Fatalf("prompt = mode %q file %q text %q, want the host's file-backed prompt untouched",
				merged.SystemPromptMode, merged.SystemPromptFile, merged.SystemPromptText)
		}
	})

	t.Run("file-backed prompt switches to inline with both fields under overwrite", func(t *testing.T) {
		remote := launchconfig.Layer{SystemPromptMode: "file", SystemPromptFile: "/host/prompt.md"}
		merged, outcomes := MergePortableLaunchLayer(remote, localPrompt,
			map[string]bool{"system_prompt_mode": true, "system_prompt_text": true},
			map[string]bool{"system_prompt_mode": true, "system_prompt_text": true})
		for _, field := range []string{"system_prompt_mode", "system_prompt_text"} {
			if !hasLaunchOutcome(outcomes, field, ActionUpdated) {
				t.Fatalf("outcomes = %+v, want %s updated", outcomes, field)
			}
		}
		if merged.SystemPromptMode != "inline" || merged.SystemPromptText != "local prompt" || merged.SystemPromptFile != "" {
			t.Fatalf("prompt = mode %q text %q file %q, want inline text with the file path cleared",
				merged.SystemPromptMode, merged.SystemPromptText, merged.SystemPromptFile)
		}
	})

	t.Run("file-backed prompt survives a mode and text pair without overwrite", func(t *testing.T) {
		remote := launchconfig.Layer{SystemPromptMode: "file", SystemPromptFile: "/host/prompt.md"}
		merged, outcomes := MergePortableLaunchLayer(remote, localPrompt,
			map[string]bool{"system_prompt_mode": true, "system_prompt_text": true}, nil)
		for _, field := range []string{"system_prompt_mode", "system_prompt_text"} {
			if !hasLaunchOutcome(outcomes, field, ActionSkipped) {
				t.Fatalf("outcomes = %+v, want %s skipped without overwrite", outcomes, field)
			}
		}
		if merged.SystemPromptMode != "file" || merged.SystemPromptFile != "/host/prompt.md" || merged.SystemPromptText != "" {
			t.Fatalf("prompt = mode %q file %q text %q, want the host's file-backed prompt untouched",
				merged.SystemPromptMode, merged.SystemPromptFile, merged.SystemPromptText)
		}
	})

	t.Run("prompt text alone updates an inline prompt", func(t *testing.T) {
		remote := launchconfig.Layer{SystemPromptMode: "inline", SystemPromptText: "host prompt"}
		merged, outcomes := MergePortableLaunchLayer(remote, localPrompt,
			map[string]bool{"system_prompt_text": true},
			map[string]bool{"system_prompt_text": true})
		if !hasLaunchOutcome(outcomes, "system_prompt_text", ActionUpdated) {
			t.Fatalf("outcomes = %+v, want the prompt text updated", outcomes)
		}
		if merged.SystemPromptMode != "inline" || merged.SystemPromptText != "local prompt" {
			t.Fatalf("prompt = mode %q text %q, want the inline prompt updated", merged.SystemPromptMode, merged.SystemPromptText)
		}
	})

	t.Run("empty host prompt takes both fields without overwrite", func(t *testing.T) {
		merged, outcomes := MergePortableLaunchLayer(launchconfig.Layer{}, localPrompt,
			map[string]bool{"system_prompt_mode": true, "system_prompt_text": true}, nil)
		for _, field := range []string{"system_prompt_mode", "system_prompt_text"} {
			if !hasLaunchOutcome(outcomes, field, ActionAdded) {
				t.Fatalf("outcomes = %+v, want %s added", outcomes, field)
			}
		}
		if merged.SystemPromptMode != "inline" || merged.SystemPromptText != "local prompt" {
			t.Fatalf("prompt = mode %q text %q, want the controller's inline prompt",
				merged.SystemPromptMode, merged.SystemPromptText)
		}
	})

	t.Run("blank inline host prompt text is added without overwrite", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			remote    launchconfig.Layer
			textField string
			wantText  string
			readMode  func(launchconfig.Layer) string
			readText  func(launchconfig.Layer) string
		}{
			{
				name:      "system prompt",
				remote:    launchconfig.Layer{SystemPromptMode: "inline", SystemPromptText: "  \n"},
				textField: "system_prompt_text",
				wantText:  "local prompt",
				readMode:  func(l launchconfig.Layer) string { return l.SystemPromptMode },
				readText:  func(l launchconfig.Layer) string { return l.SystemPromptText },
			},
			{
				name:      "system prompt append",
				remote:    launchconfig.Layer{SystemPromptAppendMode: "inline"},
				textField: "system_prompt_append_text",
				wantText:  "local append",
				readMode:  func(l launchconfig.Layer) string { return l.SystemPromptAppendMode },
				readText:  func(l launchconfig.Layer) string { return l.SystemPromptAppendText },
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				local := localPrompt
				if tc.textField == "system_prompt_append_text" {
					local = localAppend
				}
				merged, outcomes := MergePortableLaunchLayer(tc.remote, local,
					map[string]bool{tc.textField: true}, nil)
				if !hasLaunchOutcome(outcomes, tc.textField, ActionAdded) {
					t.Fatalf("outcomes = %+v, want %s added for a host holding no inline text", outcomes, tc.textField)
				}
				if got := tc.readMode(merged); got != "inline" {
					t.Fatalf("mode = %q, want the host's inline mode", got)
				}
				if got := tc.readText(merged); got != tc.wantText {
					t.Fatalf("text = %q, want %q", got, tc.wantText)
				}
			})
		}
	})

	t.Run("different nonempty inline prompt text is skipped without overwrite", func(t *testing.T) {
		remote := launchconfig.Layer{SystemPromptMode: "inline", SystemPromptText: "host prompt"}
		merged, outcomes := MergePortableLaunchLayer(remote, localPrompt,
			map[string]bool{"system_prompt_text": true}, nil)
		if !hasLaunchOutcome(outcomes, "system_prompt_text", ActionSkipped) {
			t.Fatalf("outcomes = %+v, want the prompt text skipped without overwrite", outcomes)
		}
		if merged.SystemPromptMode != "inline" || merged.SystemPromptText != "host prompt" {
			t.Fatalf("prompt = mode %q text %q, want the host's inline prompt untouched",
				merged.SystemPromptMode, merged.SystemPromptText)
		}
	})
}
