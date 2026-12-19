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
	"slices"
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
	MCPConfigFiles []string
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
	// TargetServer names the server a tolerant logout is resolving. When the
	// named server is already declared by a layer above plugins, plugin decode
	// failures are not fatal unless the failing plugin was explicitly selected.
	// Otherwise a plugin decode failure is fatal only when the failing plugin
	// could supply that server's namespaced name.
	TargetServer string
}

// Result is the resolved server set and every non-fatal warning raised by its
// layers.
type Result struct {
	Configs  []mcpconfig.ServerConfig
	Warnings []string
	// LaunchEnv is the launch environment overlay used to expand layers.
	LaunchEnv map[string]string
}

type pluginLoadFailure struct {
	name string
	err  error
}

// logoutPluginFailureFatal reports whether a tolerant logout must refuse
// deletion because this plugin candidate's MCP config could not be decoded.
func logoutPluginFailureFatal(in Inputs, pluginName string, targetInHigherLayer bool) bool {
	if pluginName == "" {
		// The candidate's manifest name could not be established, so it cannot
		// be ruled out as the supplier of the target declaration.
		return true
	}
	if in.EnabledPlugins != nil && slices.Contains(*in.EnabledPlugins, pluginName) {
		// A required selection that failed to decode is still an invalid
		// selection, even when a higher-precedence layer supplies the server.
		return true
	}
	if targetInHigherLayer {
		return false
	}
	if in.TargetServer == "" {
		return true
	}
	return strings.HasPrefix(in.TargetServer, "plugin_"+pluginName+"_")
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
	baseConfigs, baseWarnings, err := mcpconfig.DiscoverWithLaunchEnvMode(env, in.MCPConfigFiles, in.MCPInline, in.LaunchEnv, mode)
	if err != nil {
		return Result{}, err
	}
	overrideConfigs, err := mcpconfig.DiscoverExplicitWithLaunchEnvMode(in.OverrideConfigFiles, in.OverrideInline, in.LaunchEnv, mode)
	if err != nil {
		return Result{}, err
	}
	result := Result{Warnings: append([]string(nil), baseWarnings...), LaunchEnv: in.LaunchEnv}
	targetInHigherLayer := false
	if in.TolerantOAuth && in.TargetServer != "" {
		_, inBase := Find(baseConfigs, in.TargetServer)
		_, inOverride := Find(overrideConfigs, in.TargetServer)
		targetInHigherLayer = inBase || inOverride
	}
	if targetInHigherLayer && (in.EnabledPlugins == nil || len(*in.EnabledPlugins) == 0) {
		// A declaration above every plugin layer already identifies the named
		// server, and there is no required plugin selection to validate.
		result.Configs = mcpconfig.Merge(nil, baseConfigs, overrideConfigs)
		resolveLogoutTargetURL(in, mode, result.Configs)
		return result, nil
	}

	var pluginConfigs []mcpconfig.ServerConfig
	loadPlugin := func(dir string) (plugin.Instance, error) {
		return plugin.LoadWithLaunchEnvMode(dir, in.LaunchEnv, mode)
	}
	if in.TolerantOAuth && in.TargetServer != "" {
		loadPlugin = func(dir string) (plugin.Instance, error) {
			return plugin.LoadWithLaunchEnvModeForTarget(dir, in.LaunchEnv, mode, in.TargetServer)
		}
	}
	if in.PluginManager != nil {
		var logoutFailures []pluginLoadFailure
		resolution, err := in.PluginManager.PreviewForLaunchWithLoader(ctx, in.PluginDirs, in.EnabledPlugins, func(dir string) (plugin.Instance, error) {
			instance, loadErr := loadPlugin(dir)
			if in.TolerantOAuth && loadErr != nil && errors.Is(loadErr, plugin.ErrLogoutMCPConfig) {
				name, _ := plugin.ManifestName(dir)
				logoutFailures = append(logoutFailures, pluginLoadFailure{name: name, err: loadErr})
			}
			return instance, loadErr
		})
		for _, failure := range logoutFailures {
			if logoutPluginFailureFatal(in, failure.name, targetInHigherLayer) {
				return Result{}, fmt.Errorf("resolving plugins: %w", failure.err)
			}
		}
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
		var (
			instances []plugin.Instance
			skipped   []plugin.SkippedPlugin
		)
		if in.TolerantOAuth && in.TargetServer != "" {
			instances, skipped = plugin.LoadAllFailSoftWithLaunchEnvModeForTarget(in.PluginDirs, in.LaunchEnv, mode, in.TargetServer)
		} else {
			instances, skipped = plugin.LoadAllFailSoftWithLaunchEnvMode(in.PluginDirs, in.LaunchEnv, mode)
		}
		for _, skip := range skipped {
			if in.TolerantOAuth && errors.Is(skip.Cause, plugin.ErrLogoutMCPConfig) {
				name, _ := plugin.ManifestName(skip.Dir)
				if logoutPluginFailureFatal(in, name, targetInHigherLayer) {
					return Result{}, fmt.Errorf("resolving plugins: %w", skip.Cause)
				}
			}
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
