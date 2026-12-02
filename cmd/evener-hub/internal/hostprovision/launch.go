package hostprovision

import (
	"slices"
	"strings"

	"primeradiant.com/evener/cmd/evener-hub/internal/launchconfig"
)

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
