package hostprovision

import (
	"maps"
	"slices"
	"strings"

	"primeradiant.com/evener/cmd/evener-hub/internal/launchconfig"
)

// LaunchMergeOutcome records what one portable launch field's merge did.
// Action uses the wire's ProvisionResultAction vocabulary.
type LaunchMergeOutcome struct {
	Field  string
	Action string
	Reason string
}

const launchFieldConflictReason = "the host already sets a different value for this field"

// MergePortableLaunchLayer overlays the selected portable launch defaults onto
// the host's layer. Only fields the caller selected are considered, and a
// field the host already sets differently is written only when its own
// overwrite flag is set. Host-local path lists and file-backed prompt paths in
// remote are never touched: a different machine's paths cannot be resolved
// here, and the only way a prompt path is cleared is the deliberate
// file-backed -> inline switch, whose inline text replaces the file the host
// would otherwise read.
func MergePortableLaunchLayer(
	remote, local launchconfig.Layer,
	selectedFields, overwriteFields map[string]bool,
) (launchconfig.Layer, []LaunchMergeOutcome) {
	portable := PortableLayerSubset(local)
	merged := remote
	var outcomes []LaunchMergeOutcome
	appendOutcome := func(outcome LaunchMergeOutcome, apply bool, set func()) {
		if apply {
			set()
		}
		outcomes = append(outcomes, outcome)
	}

	for _, field := range []struct {
		name   string
		local  string
		remote string
		set    func(string)
	}{
		{"model", portable.Model, merged.Model, func(v string) { merged.Model = v }},
		{"fast_cheap_model", portable.FastCheapModel, merged.FastCheapModel, func(v string) { merged.FastCheapModel = v }},
		{"agent", portable.Agent, merged.Agent, func(v string) { merged.Agent = v }},
		{"reasoning_effort", portable.ReasoningEffort, merged.ReasoningEffort, func(v string) { merged.ReasoningEffort = v }},
		{"context_strategy", portable.ContextStrategy, merged.ContextStrategy, func(v string) { merged.ContextStrategy = v }},
		{"openai_responses_continuation", portable.OpenAIResponsesContinuation, merged.OpenAIResponsesContinuation, func(v string) { merged.OpenAIResponsesContinuation = v }},
		{"provider_idle_timeout", portable.ProviderIdleTimeout, merged.ProviderIdleTimeout, func(v string) { merged.ProviderIdleTimeout = v }},
		{"sandbox", portable.Sandbox, merged.Sandbox, func(v string) { merged.Sandbox = v }},
		{"commit_provenance", portable.CommitProvenance, merged.CommitProvenance, func(v string) { merged.CommitProvenance = v }},
		{"export_atif_provider_handles", portable.ExportATIFProviderHandles, merged.ExportATIFProviderHandles, func(v string) { merged.ExportATIFProviderHandles = v }},
		{"system_prompt_mode", portable.SystemPromptMode, merged.SystemPromptMode, func(v string) { merged.SystemPromptMode = v }},
		{"system_prompt_append_mode", portable.SystemPromptAppendMode, merged.SystemPromptAppendMode, func(v string) { merged.SystemPromptAppendMode = v }},
	} {
		if !selectedFields[field.name] || strings.TrimSpace(field.local) == "" {
			continue
		}
		outcome, apply := planLaunchMerge(field.name, field.local, field.remote, field.remote != "", selectedFields, overwriteFields)
		appendOutcome(outcome, apply, func() { field.set(field.local) })
	}

	for _, field := range []struct {
		name   string
		local  *int
		remote *int
		set    func(*int)
	}{
		{"compact_at_percent", portable.CompactAtPercent, merged.CompactAtPercent, func(v *int) { merged.CompactAtPercent = v }},
		{"max_rounds", portable.MaxRounds, merged.MaxRounds, func(v *int) { merged.MaxRounds = v }},
		{"max_subagent_depth", portable.MaxSubagentDepth, merged.MaxSubagentDepth, func(v *int) { merged.MaxSubagentDepth = v }},
		{"max_concurrent_delegate_turns", portable.MaxConcurrentDelegateTurns, merged.MaxConcurrentDelegateTurns, func(v *int) { merged.MaxConcurrentDelegateTurns = v }},
		{"max_retained_terminal", portable.MaxRetainedTerminal, merged.MaxRetainedTerminal, func(v *int) { merged.MaxRetainedTerminal = v }},
		{"app_replay_size", portable.AppReplaySize, merged.AppReplaySize, func(v *int) { merged.AppReplaySize = v }},
	} {
		if !selectedFields[field.name] || field.local == nil {
			continue
		}
		outcome, apply := planLaunchMerge(field.name, *field.local, derefInt(field.remote), field.remote != nil, selectedFields, overwriteFields)
		appendOutcome(outcome, apply, func() { field.set(cloneInt(field.local)) })
	}

	for _, field := range []struct {
		name   string
		local  *bool
		remote *bool
		set    func(*bool)
	}{
		{"sandbox_net", portable.SandboxNet, merged.SandboxNet, func(v *bool) { merged.SandboxNet = v }},
		{"non_interactive", portable.NonInteractive, merged.NonInteractive, func(v *bool) { merged.NonInteractive = v }},
		{"memory_enabled", portable.MemoryEnabled, merged.MemoryEnabled, func(v *bool) { merged.MemoryEnabled = v }},
		{"verbose", portable.Verbose, merged.Verbose, func(v *bool) { merged.Verbose = v }},
		{"api_log", portable.APILog, merged.APILog, func(v *bool) { merged.APILog = v }},
	} {
		if !selectedFields[field.name] || field.local == nil {
			continue
		}
		outcome, apply := planLaunchMerge(field.name, *field.local, derefBool(field.remote), field.remote != nil, selectedFields, overwriteFields)
		appendOutcome(outcome, apply, func() { field.set(cloneBool(field.local)) })
	}

	if selectedFields["model_fallbacks"] && portable.ModelFallbacks != nil {
		switch {
		case merged.ModelFallbacks != nil && slices.Equal(*merged.ModelFallbacks, *portable.ModelFallbacks):
			outcomes = append(outcomes, LaunchMergeOutcome{Field: "model_fallbacks", Action: actionUnchanged})
		case merged.ModelFallbacks == nil:
			merged.ModelFallbacks = cloneStringSlice(portable.ModelFallbacks)
			outcomes = append(outcomes, LaunchMergeOutcome{Field: "model_fallbacks", Action: actionAdded})
		case overwriteFields["model_fallbacks"]:
			merged.ModelFallbacks = cloneStringSlice(portable.ModelFallbacks)
			outcomes = append(outcomes, LaunchMergeOutcome{Field: "model_fallbacks", Action: actionUpdated})
		default:
			outcomes = append(outcomes, LaunchMergeOutcome{Field: "model_fallbacks", Action: actionSkipped, Reason: launchFieldConflictReason})
		}
	}

	if selectedFields["system_prompt_text"] && strings.TrimSpace(portable.SystemPromptText) != "" {
		// Inline text replaces a file-backed prompt only under an explicit
		// overwrite. The path and the legacy append list name files on the
		// host, so they are cleared together with the switch to inline.
		switch {
		case merged.SystemPromptMode == "inline" && merged.SystemPromptText == portable.SystemPromptText:
			outcomes = append(outcomes, LaunchMergeOutcome{Field: "system_prompt_text", Action: actionUnchanged})
		case merged.SystemPromptText == "" && merged.SystemPromptMode != "file":
			merged.SystemPromptText = portable.SystemPromptText
			merged.SystemPromptMode = "inline"
			outcomes = append(outcomes, LaunchMergeOutcome{Field: "system_prompt_text", Action: actionAdded})
		case overwriteFields["system_prompt_text"]:
			merged.SystemPromptText = portable.SystemPromptText
			merged.SystemPromptMode = "inline"
			merged.SystemPromptFile = ""
			outcomes = append(outcomes, LaunchMergeOutcome{Field: "system_prompt_text", Action: actionUpdated})
		default:
			outcomes = append(outcomes, LaunchMergeOutcome{Field: "system_prompt_text", Action: actionSkipped, Reason: launchFieldConflictReason})
		}
	}

	if selectedFields["system_prompt_append_text"] && strings.TrimSpace(portable.SystemPromptAppendText) != "" {
		switch {
		case merged.SystemPromptAppendMode == "inline" && merged.SystemPromptAppendText == portable.SystemPromptAppendText:
			outcomes = append(outcomes, LaunchMergeOutcome{Field: "system_prompt_append_text", Action: actionUnchanged})
		case merged.SystemPromptAppendText == "" && merged.SystemPromptAppendFile == "" && len(merged.SystemPromptAppend) == 0:
			merged.SystemPromptAppendText = portable.SystemPromptAppendText
			merged.SystemPromptAppendMode = "inline"
			outcomes = append(outcomes, LaunchMergeOutcome{Field: "system_prompt_append_text", Action: actionAdded})
		case overwriteFields["system_prompt_append_text"]:
			merged.SystemPromptAppendText = portable.SystemPromptAppendText
			merged.SystemPromptAppendMode = "inline"
			merged.SystemPromptAppendFile = ""
			merged.SystemPromptAppend = nil
			outcomes = append(outcomes, LaunchMergeOutcome{Field: "system_prompt_append_text", Action: actionUpdated})
		default:
			outcomes = append(outcomes, LaunchMergeOutcome{Field: "system_prompt_append_text", Action: actionSkipped, Reason: launchFieldConflictReason})
		}
	}

	if selectedFields["env"] && len(portable.Env) > 0 {
		if merged.Env == nil {
			merged.Env = make(map[string]string, len(portable.Env))
		} else {
			merged.Env = maps.Clone(merged.Env)
		}
		keys := make([]string, 0, len(portable.Env))
		for key := range portable.Env {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		added, updated, unchanged, skipped := 0, 0, 0, 0
		for _, key := range keys {
			remoteValue, ok := merged.Env[key]
			switch {
			case !ok:
				merged.Env[key] = portable.Env[key]
				added++
			case remoteValue == portable.Env[key]:
				unchanged++
			case overwriteFields["env"]:
				merged.Env[key] = portable.Env[key]
				updated++
			default:
				skipped++
			}
		}
		action := actionUnchanged
		reason := ""
		switch {
		case updated > 0:
			action = actionUpdated
		case added > 0:
			action = actionAdded
		case skipped > 0:
			action = actionSkipped
			reason = "the host already sets a different value for an environment key"
		}
		outcomes = append(outcomes, LaunchMergeOutcome{Field: "env", Action: action, Reason: reason})
	}

	return merged, outcomes
}

// planLaunchMerge decides one scalar field's outcome. apply reports whether
// the local value should be written.
func planLaunchMerge[T comparable](
	field string, local, remote T, remoteSet bool,
	selectedFields, overwriteFields map[string]bool,
) (LaunchMergeOutcome, bool) {
	if !selectedFields[field] {
		return LaunchMergeOutcome{}, false
	}
	switch {
	case remoteSet && remote == local:
		return LaunchMergeOutcome{Field: field, Action: actionUnchanged}, false
	case !remoteSet:
		return LaunchMergeOutcome{Field: field, Action: actionAdded}, true
	case overwriteFields[field]:
		return LaunchMergeOutcome{Field: field, Action: actionUpdated}, true
	default:
		return LaunchMergeOutcome{Field: field, Action: actionSkipped, Reason: launchFieldConflictReason}, false
	}
}

func derefInt(value *int) int {
	if value == nil {
		return 0
	}
	return *value
}

func derefBool(value *bool) bool {
	if value == nil {
		return false
	}
	return *value
}

func cloneInt(value *int) *int {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

func cloneBool(value *bool) *bool {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

func cloneStringSlice(value *[]string) *[]string {
	if value == nil {
		return nil
	}
	copied := append([]string(nil), (*value)...)
	return &copied
}

// PortableLayerSubset copies the launch defaults that describe agent
// behavior onto a layer a host can safely accept. Host-local paths and
// credential-bearing env keys are stripped; inline prompt text travels only
// when its mode is "inline". Inline MCP command lines are excluded: their
// arguments can carry credentials, and global mcp.json servers are
// inventoried separately by digest. The input layer is not modified.
func PortableLayerSubset(l launchconfig.Layer) launchconfig.Layer {
	var portable launchconfig.Layer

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

	// The modes are closed enums, never paths or secrets, and the planner
	// needs a "file" mode to know the host's prompt is file-backed.
	portable.SystemPromptMode = l.SystemPromptMode
	portable.SystemPromptAppendMode = l.SystemPromptAppendMode
	if portable.SystemPromptAppendMode == "" && len(l.SystemPromptAppend) > 0 {
		portable.SystemPromptAppendMode = "file"
	}
	if l.SystemPromptMode == "inline" {
		portable.SystemPromptText = l.SystemPromptText
	}
	if l.SystemPromptAppendMode == "inline" {
		portable.SystemPromptAppendText = l.SystemPromptAppendText
	}

	if len(l.Env) > 0 {
		keys := make([]string, 0, len(l.Env))
		for key := range l.Env {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		for _, key := range keys {
			if launchconfig.IsCredentialEnvKey(key) || isHostSpecificEnvKey(key) || isUnsafePortableEnvValue(l.Env[key]) {
				continue
			}
			if portable.Env == nil {
				portable.Env = map[string]string{}
			}
			portable.Env[key] = l.Env[key]
		}
	}

	return portable
}

// isHostSpecificEnvKey reports whether key names a host-specific directory,
// path, process-location selector, or proxy route. Its value describes the
// hub's own filesystem or network path, so it is not a portable default a
// remote host can accept.
func isHostSpecificEnvKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if strings.HasSuffix(upper, "_PROXY") {
		return true
	}
	switch upper {
	case "HOME", "USERPROFILE", "HOMEPATH", "HOMEDRIVE",
		"XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR",
		"TMPDIR", "TEMP", "TMP",
		"EVENER_PROVIDERS_CONFIG", "EVENER_CREDENTIALS_CONFIG", "EVENER_STATE_DIR", "EVENER_CONFIG_DIR", "EVENER_SCRATCH_DIR",
		"CARGO_HOME", "RUSTUP_HOME", "GOPATH", "GOMODCACHE", "GOCACHE",
		"PATH", "PWD", "OLDPWD", "SSH_AUTH_SOCK":
		return true
	}
	return false
}

// isUnsafePortableEnvValue reports whether value carries embedded secret
// material regardless of its key name: a URL with userinfo, query, or fragment,
// an authorization scheme prefix, or PEM key/certificate material.
func isUnsafePortableEnvValue(value string) bool {
	trimmed := strings.TrimSpace(value)
	if strings.Contains(trimmed, "://") && ScrubURL(trimmed) != trimmed {
		return true
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "bearer ") || strings.HasPrefix(lower, "basic ") {
		return true
	}
	return strings.Contains(trimmed, "-----BEGIN ")
}
