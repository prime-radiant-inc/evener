// Package mcpresolve resolves the MCP server set shared by the hub and CLI:
// explicit config files and inline specs, global/project discovery, and
// plugin MCP configs from the effective plugin selection. Plugin resolution
// previews a launch without mutating the plugin store, and plugin MCP configs
// expand only under the launch environment overlay.
package mcpresolve

import (
	"context"
	"fmt"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/internal/plugins"
)

// Inputs are the inputs to Resolve.
type Inputs struct {
	CWD            string
	Env            execenv.ExecutionEnvironment
	LaunchEnv      map[string]string
	MCPConfigFiles []string
	MCPInline      []string
	// OverrideConfigFiles and OverrideInline are explicit layers applied after
	// the inherited ConfigFiles and Inline entries, with files before inline.
	OverrideConfigFiles []string
	OverrideInline      []string
	PluginManager       *plugins.Manager
	PluginDirs          []string
	EnabledPlugins      *[]string
	// TolerantOAuth omits OAuth sign-in fields whose expansion references an
	// unavailable environment variable instead of failing the server entry.
	TolerantOAuth bool
}

// Result is the resolved server set and every non-fatal warning raised by its
// layers.
type Result struct {
	Configs  []mcpconfig.ServerConfig
	Warnings []string
}

// Resolve resolves the explicit config layers, global/project discovery, and
// plugin MCP configs under LaunchEnv's overlay. Plugin selection is previewed
// through PreviewForLaunch, never published. User-authored global and explicit
// config files expand against the launch overlay plus the process environment,
// while project and plugin configs expand only under LaunchEnv. Explicit config
// layers override plugin configs by server name.
func Resolve(ctx context.Context, in Inputs) (Result, error) {
	env := in.Env
	if env == nil && in.CWD != "" {
		env = execenv.NewLocalExecutionEnvironment(in.CWD)
	}

	mode := mcpconfig.StrictDiscovery
	if in.TolerantOAuth {
		mode = mcpconfig.TolerantOAuthDiscovery
	}
	baseConfigs, baseWarnings, err := mcpconfig.DiscoverWithLaunchEnvMode(env, in.MCPConfigFiles, in.MCPInline, in.LaunchEnv, mode)
	if err != nil {
		return Result{}, err
	}
	overrideConfigs, err := mcpconfig.DiscoverExplicitWithLaunchEnvMode(in.OverrideConfigFiles, in.OverrideInline, in.LaunchEnv, mode)
	if err != nil {
		return Result{}, err
	}
	result := Result{Warnings: append([]string(nil), baseWarnings...)}

	var pluginConfigs []mcpconfig.ServerConfig
	if in.PluginManager != nil {
		resolution, err := in.PluginManager.PreviewForLaunchWithLoader(ctx, in.PluginDirs, in.EnabledPlugins, func(dir string) (plugin.Instance, error) {
			return plugin.LoadWithLaunchEnv(dir, in.LaunchEnv)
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
		instances, skipped := plugin.LoadAllFailSoftWithLaunchEnv(in.PluginDirs, in.LaunchEnv)
		for _, skip := range skipped {
			result.Warnings = append(result.Warnings, skip.Reason)
		}
		for _, instance := range instances {
			pluginConfigs = append(pluginConfigs, instance.MCPConfigs...)
			result.Warnings = append(result.Warnings, instance.MCPConfigWarnings...)
		}
	}

	result.Configs = mcpconfig.Merge(pluginConfigs, baseConfigs, overrideConfigs)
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
