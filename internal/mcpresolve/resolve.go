// Package mcpresolve resolves the MCP server set shared by the hub and CLI:
// explicit config files and inline specs, global/project discovery, and
// plugin MCP configs from the effective plugin selection. Plugin resolution
// previews a launch without mutating the plugin store, and plugin MCP configs
// expand only under the launch environment overlay.
package mcpresolve

import (
	"context"
	"fmt"
	"maps"
	"os"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/internal/plugins"
)

// Inputs are the inputs to Resolve.
type Inputs struct {
	CWD       string
	Env       execenv.ExecutionEnvironment
	LaunchEnv map[string]string
	// IncludeProcessEnv merges the current process environment underneath
	// LaunchEnv so CLI commands expand project and plugin ${VAR} references
	// like a launched session (with LaunchEnv winning on conflicts). Leave
	// false for hub-side resolution so hub ambient secrets stay inaccessible.
	IncludeProcessEnv bool
	MCPConfigFiles    []string
	MCPInline         []string
	PluginManager     *plugins.Manager
	PluginDirs        []string
	EnabledPlugins    *[]string
}

// Result is the resolved server set and every non-fatal warning raised by its
// layers.
type Result struct {
	Configs  []mcpconfig.ServerConfig
	Warnings []string
}

func mergeProcessAndLaunchEnv(launchEnv map[string]string) map[string]string {
	environ := os.Environ()
	merged := make(map[string]string, len(environ)+len(launchEnv))
	for _, entry := range environ {
		key, value, ok := strings.Cut(entry, "=")
		if !ok || key == "" {
			continue
		}
		if _, exists := merged[key]; !exists {
			merged[key] = value
		}
	}
	maps.Copy(merged, launchEnv)
	return merged
}

// Resolve resolves the explicit config layers, global/project discovery, and
// plugin MCP configs under LaunchEnv's overlay. Plugin selection is previewed
// through PreviewForLaunch, never published, and plugin configs are loaded
// with launch-env-only expansion unless IncludeProcessEnv is explicitly set
// for a CLI invocation. Explicit config layers override plugin configs by
// server name.
func Resolve(ctx context.Context, in Inputs) (Result, error) {
	env := in.Env
	if env == nil && in.CWD != "" {
		env = execenv.NewLocalExecutionEnvironment(in.CWD)
	}
	effectiveLaunchEnv := in.LaunchEnv
	if in.IncludeProcessEnv {
		effectiveLaunchEnv = mergeProcessAndLaunchEnv(in.LaunchEnv)
	}

	baseConfigs, baseWarnings, err := mcpconfig.DiscoverWithLaunchEnv(env, in.MCPConfigFiles, in.MCPInline, effectiveLaunchEnv)
	if err != nil {
		return Result{}, err
	}
	result := Result{Warnings: append([]string(nil), baseWarnings...)}

	var pluginConfigs []mcpconfig.ServerConfig
	if in.PluginManager != nil {
		resolution, err := in.PluginManager.PreviewForLaunchWithLoader(ctx, in.PluginDirs, in.EnabledPlugins, func(dir string) (plugin.Instance, error) {
			return plugin.LoadWithLaunchEnv(dir, effectiveLaunchEnv)
		})
		if err != nil {
			return Result{}, fmt.Errorf("resolving plugins: %w", err)
		}
		for _, diagnostic := range resolution.Diagnostics {
			result.Warnings = append(result.Warnings, diagnostic.Message)
		}
		for _, selectionErr := range resolution.SelectionErrors {
			result.Warnings = append(result.Warnings, fmt.Sprintf("plugin %q: %s", selectionErr.Name, selectionErr.Reason))
		}
		for _, instance := range resolution.SelectedInstances {
			pluginConfigs = append(pluginConfigs, instance.MCPConfigs...)
			result.Warnings = append(result.Warnings, instance.MCPConfigWarnings...)
		}
	} else {
		instances, skipped := plugin.LoadAllFailSoftWithLaunchEnv(in.PluginDirs, effectiveLaunchEnv)
		for _, skip := range skipped {
			result.Warnings = append(result.Warnings, skip.Reason)
		}
		for _, instance := range instances {
			pluginConfigs = append(pluginConfigs, instance.MCPConfigs...)
			result.Warnings = append(result.Warnings, instance.MCPConfigWarnings...)
		}
	}

	result.Configs = mcpconfig.Merge(pluginConfigs, baseConfigs)
	return result, nil
}

// Find returns the named server config from configs.
func Find(configs []mcpconfig.ServerConfig, name string) (mcpconfig.ServerConfig, bool) {
	for _, cfg := range configs {
		if cfg.Name == name {
			return cfg, true
		}
	}
	return mcpconfig.ServerConfig{}, false
}
