// Package mcpresolve resolves the MCP server set shared by the hub and CLI:
// explicit config files and inline specs, global/project discovery, and
// plugin MCP configs from the effective plugin selection. Plugin resolution
// previews a launch without mutating the plugin store, and plugin MCP configs
// expand only under the launch environment overlay.
package mcpresolve

import (
	"context"
	"errors"
	"fmt"
	"strings"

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
	MCPConfigFiles []mcpconfig.ConfigFile
	MCPInline      []string
	// OverrideConfigFiles and OverrideInline are explicit layers applied after
	// the inherited ConfigFiles and Inline entries, with files before inline.
	OverrideConfigFiles []string
	OverrideInline      []string
	PluginManager       *plugins.Manager
	PluginDirs          []string
	EnabledPlugins      *[]string
	// TolerantOAuth selects logout discovery: only the endpoint plus any
	// available client ID and secret are resolved, unrelated fields and
	// servers' command expressions stay unevaluated, and an unresolved endpoint
	// stays in its layer to shadow lower-priority declarations instead of
	// failing the server entry.
	TolerantOAuth bool
	// TargetServer names the server a tolerant logout is resolving. Server
	// layers and selected plugin candidates resolve that named target in
	// precedence order.
	TargetServer string
	// ApproveProject reports whether the user approved the project's
	// .evener/mcp.json, or a file its launch settings name. Nil leaves them out.
	ApproveProject mcpconfig.ProjectApproval
}

// Result is the resolved server set and every non-fatal warning raised by its
// layers.
type Result struct {
	Configs  []mcpconfig.ServerConfig
	Warnings []string
	// LaunchEnv is the launch environment overlay used to expand layers.
	LaunchEnv map[string]string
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
		mode = mcpconfig.LogoutDiscovery
	}
	if in.TolerantOAuth && in.TargetServer != "" {
		return resolveLogoutTarget(ctx, env, in, mode)
	}
	baseConfigs, baseWarnings, err := mcpconfig.DiscoverWithLaunchEnvMode(env, in.MCPConfigFiles, in.MCPInline, in.LaunchEnv, mode, in.ApproveProject)
	if err != nil {
		return Result{}, err
	}
	overrideConfigs, err := mcpconfig.DiscoverExplicitWithLaunchEnvMode(in.OverrideConfigFiles, in.OverrideInline, in.LaunchEnv, mode)
	if err != nil {
		return Result{}, err
	}
	result := Result{Warnings: append([]string(nil), baseWarnings...), LaunchEnv: in.LaunchEnv}

	var pluginConfigs []mcpconfig.ServerConfig
	if in.PluginManager != nil {
		resolution, err := in.PluginManager.PreviewForLaunchWithLoader(ctx, in.PluginDirs, in.EnabledPlugins, func(dir string) (plugin.Instance, error) {
			return plugin.LoadWithLaunchEnvMode(dir, in.LaunchEnv, mode)
		})
		if err != nil {
			// A registry failure is fail-soft when nothing was explicitly
			// selected: the resolved MCP configs and explicit plugin
			// candidates are still usable, and the incomplete inventory is a
			// warning. A required selection or caller cancellation still has
			// to be honored.
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || (in.EnabledPlugins != nil && len(*in.EnabledPlugins) > 0) {
				return Result{}, fmt.Errorf("resolving plugins: %w", err)
			}
			result.Warnings = append(result.Warnings, fmt.Sprintf("listing installed plugins: %v", err))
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
		instances, skipped := plugin.LoadAllFailSoftWithLaunchEnvMode(in.PluginDirs, in.LaunchEnv, mode)
		for _, skip := range skipped {
			result.Warnings = append(result.Warnings, skip.Reason)
		}
		for _, instance := range instances {
			pluginConfigs = append(pluginConfigs, instance.MCPConfigs...)
			result.Warnings = append(result.Warnings, instance.MCPConfigWarnings...)
		}
	}

	result.Configs = mcpconfig.Merge(pluginConfigs, baseConfigs, overrideConfigs)
	resolveLogoutTargetURL(in, mode, result.Configs)
	return result, nil
}

// resolveLogoutTarget resolves one named logout server from declarations in
// precedence order: explicit overrides, base CLI layers, project, global,
// then selected plugin candidates. Lower layers are not read once a higher
// declaration wins, and plugin MCP layers are decoded only for the selected
// candidate whose namespace can own the target.
func resolveLogoutTarget(ctx context.Context, env execenv.ExecutionEnvironment, in Inputs, mode mcpconfig.DiscoveryMode) (Result, error) {
	cfg, found, inUse, err := mcpconfig.FindLogoutServer(env, in.MCPConfigFiles, in.MCPInline, in.OverrideConfigFiles, in.OverrideInline, in.LaunchEnv, in.TargetServer, in.ApproveProject)
	if err != nil {
		return Result{}, err
	}
	result := Result{LaunchEnv: in.LaunchEnv}
	if found && inUse {
		result.Configs = []mcpconfig.ServerConfig{cfg}
		resolveLogoutTargetURL(in, mode, result.Configs)
		// An explicitly selected plugin list still has to be valid, matching
		// strict selection. Plugin MCP layers stay undecoded, so a malformed
		// unrelated plugin cannot veto a higher-layer server.
		if in.EnabledPlugins != nil && len(*in.EnabledPlugins) > 0 {
			_, warnings, err := selectLogoutPlugins(ctx, in)
			if err != nil {
				return Result{}, err
			}
			result.Warnings = append(result.Warnings, warnings...)
		}
		return result, nil
	}
	instances, warnings, err := selectLogoutPlugins(ctx, in)
	if err != nil {
		return Result{}, err
	}
	result.Warnings = append(result.Warnings, warnings...)
	for _, instance := range instances {
		prefix := "plugin_" + instance.Manifest.Name + "_"
		if !strings.HasPrefix(in.TargetServer, prefix) {
			continue
		}
		localName := strings.TrimPrefix(in.TargetServer, prefix)
		pluginCfg, ok, err := plugin.ResolveLogoutServer(instance, in.LaunchEnv, localName)
		if err != nil {
			return Result{}, fmt.Errorf("resolving plugins: %w", err)
		}
		if ok {
			result.Configs = []mcpconfig.ServerConfig{pluginCfg}
			resolveLogoutTargetURL(in, mode, result.Configs)
			return result, nil
		}
	}
	if found {
		result.Configs = []mcpconfig.ServerConfig{cfg}
		resolveLogoutTargetURL(in, mode, result.Configs)
	}
	return result, nil
}

// selectLogoutPlugins applies the effective plugin selection and returns only
// selected candidates, with their MCP layers left undecoded.
func selectLogoutPlugins(ctx context.Context, in Inputs) ([]plugin.Instance, []string, error) {
	var instances []plugin.Instance
	var warnings []string
	load := plugin.LoadForSelection
	if in.PluginManager != nil {
		resolution, err := in.PluginManager.PreviewForLaunchWithLoader(ctx, in.PluginDirs, in.EnabledPlugins, load)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || (in.EnabledPlugins != nil && len(*in.EnabledPlugins) > 0) {
				return nil, nil, fmt.Errorf("resolving plugins: %w", err)
			}
			warnings = append(warnings, fmt.Sprintf("listing installed plugins: %v", err))
		}
		for _, diagnostic := range resolution.Diagnostics {
			warnings = append(warnings, diagnostic.Message)
		}
		for _, selectionErr := range resolution.SelectionErrors {
			warnings = append(warnings, fmt.Sprintf("plugin %q: %s", selectionErr.Name, selectionErr.Reason))
		}
		instances = append(instances, resolution.SelectedInstances...)
		return instances, warnings, nil
	}
	instances, skipped := plugin.LoadAllFailSoftWithLoader(in.PluginDirs, load)
	for _, skip := range skipped {
		warnings = append(warnings, skip.Reason)
	}
	return instances, warnings, nil
}

// resolveLogoutTargetURL evaluates a deferred endpoint command expression only
// for the requested logout server, using the trusted launch expansion
// environment its layer was parsed with.
func resolveLogoutTargetURL(in Inputs, mode mcpconfig.DiscoveryMode, configs []mcpconfig.ServerConfig) {
	if mode != mcpconfig.LogoutDiscovery || in.TargetServer == "" {
		return
	}
	for i := range configs {
		if configs[i].Name == in.TargetServer {
			mcpconfig.ResolveDeferredLogoutURL(&configs[i], in.LaunchEnv)
		}
	}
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
