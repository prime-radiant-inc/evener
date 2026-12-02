package hostprovision

import (
	"slices"

	"primeradiant.com/evener/cmd/evener-hub/internal/launchconfig"
)

// PortableLaunchField reports a launch.toml field that cannot travel to
// another host and why. Portable is false for every field this version
// reports, because the helper returns only fields it withheld.
type PortableLaunchField struct {
	Field      string
	Portable   bool
	SkipReason string
}

// PortableLayerSubset copies the launch defaults that describe agent
// behavior onto a layer a host can safely accept. Host-local paths and
// credential-bearing env keys are reported in skipped instead; inline prompt
// text travels only when its mode is "inline". The input layer is not
// modified.
func PortableLayerSubset(l launchconfig.Layer) (launchconfig.Layer, []PortableLaunchField) {
	var portable launchconfig.Layer
	var skipped []PortableLaunchField

	portable.Model = l.Model
	portable.FastCheapModel = l.FastCheapModel
	portable.Agent = l.Agent
	portable.ReasoningEffort = l.ReasoningEffort
	portable.ContextStrategy = l.ContextStrategy
	portable.CompactAtPercent = l.CompactAtPercent
	portable.OpenAIResponsesContinuation = l.OpenAIResponsesContinuation
	portable.ProviderIdleTimeout = l.ProviderIdleTimeout
	portable.Sandbox = l.Sandbox
	portable.CommitProvenance = l.CommitProvenance
	portable.SandboxNet = l.SandboxNet
	portable.MaxRounds = l.MaxRounds
	portable.MaxSubagentDepth = l.MaxSubagentDepth
	portable.MaxConcurrentDelegateTurns = l.MaxConcurrentDelegateTurns
	portable.MaxRetainedTerminal = l.MaxRetainedTerminal
	portable.NonInteractive = l.NonInteractive
	portable.MemoryEnabled = l.MemoryEnabled
	portable.AppReplaySize = l.AppReplaySize
	portable.ModelFallbacks = l.ModelFallbacks
	portable.Verbose = l.Verbose
	portable.APILog = l.APILog
	portable.ExportATIFProviderHandles = l.ExportATIFProviderHandles
	portable.MCPs = slices.Clone(l.MCPs)

	portable.SystemPromptMode, skipped = portablePrompt(l.SystemPromptMode, l.SystemPromptText, "system_prompt", skipped)
	portable.SystemPromptText = portablePromptText(l.SystemPromptMode, l.SystemPromptText)
	portable.SystemPromptAppendMode, skipped = portablePrompt(l.SystemPromptAppendMode, l.SystemPromptAppendText, "system_prompt_append", skipped)
	portable.SystemPromptAppendText = portablePromptText(l.SystemPromptAppendMode, l.SystemPromptAppendText)

	if len(l.Env) > 0 {
		keys := make([]string, 0, len(l.Env))
		for key := range l.Env {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		for _, key := range keys {
			if launchconfig.IsCredentialEnvKey(key) {
				skipped = append(skipped, PortableLaunchField{
					Field:      "env:" + key,
					SkipReason: "credential-bearing environment keys are never copied to another host",
				})
				continue
			}
			if portable.Env == nil {
				portable.Env = map[string]string{}
			}
			portable.Env[key] = l.Env[key]
		}
	}

	skipped = append(skipped, skipIfSet("skills_dirs", len(l.SkillsDirs) > 0, "skill directories are host-local paths")...)
	skipped = append(skipped, skipIfSet("plugin_dirs", len(l.PluginDirs) > 0, "plugin directories are host-local paths")...)
	skipped = append(skipped, skipIfSet("mcp_configs", len(l.MCPConfigs) > 0, "MCP config paths are host-local paths")...)
	skipped = append(skipped, skipIfSet("system_prompt_file", l.SystemPromptFile != "", "prompt files are host-local paths")...)
	skipped = append(skipped, skipIfSet("system_prompt_append_file", l.SystemPromptAppendFile != "", "prompt files are host-local paths")...)
	skipped = append(skipped, skipIfSet("system_prompt_append", len(l.SystemPromptAppend) > 0, "prompt fragments are host-local paths")...)
	skipped = append(skipped, skipIfSet("trace_file", l.TraceFile != "", "trace files are host-local paths")...)
	skipped = append(skipped, skipIfSet("cpu_profile", l.CPUProfile != "", "profile files are host-local paths")...)
	skipped = append(skipped, skipIfSet("export_atif_path", l.ExportATIFPath != "", "export paths are host-local paths")...)

	return portable, skipped
}

func skipIfSet(field string, set bool, reason string) []PortableLaunchField {
	if !set {
		return nil
	}
	return []PortableLaunchField{{Field: field, Portable: false, SkipReason: reason}}
}

// portablePrompt carries a prompt mode only when the mode and the text it
// governs are both inline. A file mode describes a path this host owns.
func portablePrompt(mode, text, fieldPrefix string, skipped []PortableLaunchField) (string, []PortableLaunchField) {
	if mode == "inline" {
		return mode, skipped
	}
	if mode != "" {
		skipped = append(skipped, PortableLaunchField{
			Field:      fieldPrefix + "_mode",
			SkipReason: "only inline prompt content is portable",
		})
	}
	if text != "" {
		skipped = append(skipped, PortableLaunchField{
			Field:      fieldPrefix + "_text",
			SkipReason: "inline prompt text needs its matching inline mode",
		})
	}
	return "", skipped
}

func portablePromptText(mode, text string) string {
	if mode != "inline" || text == "" {
		return ""
	}
	return text
}
