package hostprovision

import (
	"slices"
	"testing"

	"primeradiant.com/evener/cmd/evener-hub/internal/launchconfig"
)

// TestMergePortableLaunchLayer_PreservesRemotePaths pins the merge boundary:
// only selected portable fields change, and the host's own path lists and
// file-backed prompt paths survive untouched. Switching a file-backed prompt
// to inline text is the one deliberate exception, and only under overwrite.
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
		"system_prompt_text": true, "system_prompt_append_text": true,
	}
	overwrite := map[string]bool{
		"model": true, "env": true,
		"system_prompt_text": true, "system_prompt_append_text": true,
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
