package hub

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostops"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubedge"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/internal/mcpresolve"
)

// hubSettingsOverview answers evener/settings/overview: the field bag behind
// Settings → General/Hub/Storage/Agents/MCP servers (probed half). See
// appwire.SettingsOverviewResponse's doc comment for the exact web_settings.go
// field citations this mirrors — it is the JSON-RPC replacement for that file's
// settingsData construction, for exactly those five sections.
func hubSettingsOverview(ctx context.Context, cfg hubcore.WebConfig, mcpAuth *hubMCPAuthController) (appwire.SettingsOverviewResponse, error) {
	return appwire.SettingsOverviewResponse{
		Hub:           settingsHubOverview(cfg),
		Storage:       &appwire.SettingsStorageOverview{StateDir: cfg.StateDir},
		Agents:        settingsAgentRoster(),
		McpDiscovered: settingsMCPOverview(ctx, mcpAuth),
	}, nil
}

// settingsHubOverview builds the hub/runtime section. Mirrors web_settings.go
// renderSettingsPartial's settingsData.{HubVersion,HubCommit,HubAddr,RunDir,
// SpawnTimeout,BearerTokenAge} plus the past-index fields.
func settingsHubOverview(cfg hubcore.WebConfig) *appwire.SettingsHubOverview {
	bearerTokenAge := ""
	if cfg.HubStateRoot != "" {
		bearerTokenAge = fileAgeHuman(filepath.Join(cfg.HubStateRoot, hubedge.TokenFileName))
	}

	var pastIndex *appwire.SettingsPastIndexOverview
	if cfg.Past != nil {
		pastIndex = &appwire.SettingsPastIndexOverview{
			Path:    tildeHome(cfg.PastIndexPath),
			Size:    fileSizeHuman(cfg.PastIndexPath),
			PerPage: cfg.PastPerPage,
			Count:   cfg.Past.Len(),
		}
	}

	return &appwire.SettingsHubOverview{
		Version:        Version,
		Commit:         buildinfo.GitSHA,
		BuildChannel:   buildinfo.BuildChannel(),
		BuildTime:      buildinfo.BuildTime,
		ReleaseTag:     buildinfo.ReleaseTag,
		ListenAddr:     cfg.HubAddr,
		RunDir:         cfg.RunDir,
		SpawnTimeout:   cfg.SpawnTimeout.String(),
		BearerTokenAge: bearerTokenAge,
		PastIndex:      pastIndex,
		// The quarantine signal is the same one startup logs: a completed
		// custody-first quarantine leaves it on the store for as long as the
		// custody file exists beside the store. A hub with no store configured,
		// or a store with no custody file, reports none.
		OperationStoreQuarantine: operationStoreQuarantine(cfg.RemoteHostOpsStore),
		// Milliseconds, zero included: "disabled" and "not yet reported" must
		// never decode as the same value.
		DaemonIdleTimeoutMillis: appwire.DurationMillis(cfg.DaemonIdleTimeout),
	}
}

// operationStoreQuarantine reports the store's health signal, or nil when there
// is no store or no completed quarantine to describe. The signal's aside path
// is captured at store open, so it is re-checked here: an operator who archived
// the set-aside file gets the custody path and epoch without a path to a file
// that no longer exists. A stat failure other than not-exist keeps the path.
func operationStoreQuarantine(store *hostops.Store) *appwire.SettingsOperationStoreQuarantine {
	signal := store.Quarantine()
	if signal == nil {
		return nil
	}
	asideFile := signal.AsideFile
	if asideFile != "" {
		if _, err := os.Stat(asideFile); errors.Is(err, fs.ErrNotExist) {
			asideFile = ""
		}
	}
	return &appwire.SettingsOperationStoreQuarantine{
		QuarantinedFile: signal.QuarantinedFile,
		AsideFile:       asideFile,
		CustodyFile:     signal.CustodyFile,
		QuarantineEpoch: signal.QuarantineEpoch,
	}
}

// settingsAgentRoster returns the built-in agent roster for Settings →
// Agents. Mirrors renderSettingsPartial's agents construction over
// builtinAgentNames — EditPath is always empty (see that var's doc comment).
func settingsAgentRoster() []appwire.SettingsAgentEntry {
	agents := make([]appwire.SettingsAgentEntry, 0, len(builtinAgentNames))
	for _, name := range builtinAgentNames {
		agents = append(agents, appwire.SettingsAgentEntry{Name: name})
	}
	return agents
}

// settingsMCPOverview shares the MCP OAuth controller's overview so the
// mobile/iOS read-only settings field and evener/mcp/overview agree exactly.
func settingsMCPOverview(ctx context.Context, mcpAuth *hubMCPAuthController) *appwire.SettingsMCPOverview {
	if mcpAuth == nil {
		return &appwire.SettingsMCPOverview{Error: "MCP OAuth is unavailable on this host"}
	}
	overview, err := mcpAuth.Overview(ctx, appwire.MCPOverviewParams{})
	if err != nil {
		return &appwire.SettingsMCPOverview{Error: err.Error()}
	}
	return &overview
}

// mcpOverviewResolveInputs builds the shared MCP resolver inputs for dir:
// trusted launch-layer MCP files, inline servers, launch env, plugin dirs and
// selection, plus an existing explicit cfg.MCPConfigPath. tolerantOAuth selects
// logout discovery for targetServer.
func mcpOverviewResolveInputs(cfg hubcore.WebConfig, dir string, tolerantOAuth bool, targetServer string) (mcpresolve.Inputs, []string) {
	configFiles, inlineSpecs, launchEnv, pluginDirs, enabledPlugins, diagnostics := mcpOverviewLaunchSources(cfg, dir)
	if cfg.MCPConfigPath != "" {
		if _, err := os.Stat(cfg.MCPConfigPath); err == nil {
			configFiles = append(configFiles, cfg.MCPConfigPath)
		}
	}
	return mcpresolve.Inputs{
		CWD:            dir,
		Env:            mcpOverviewDiscoveryEnv(dir),
		LaunchEnv:      launchEnv,
		MCPConfigFiles: configFiles,
		MCPInline:      inlineSpecs,
		PluginManager:  cfg.PluginManager,
		PluginDirs:     pluginDirs,
		EnabledPlugins: enabledPlugins,
		TolerantOAuth:  tolerantOAuth,
		TargetServer:   targetServer,
	}, diagnostics
}

// mcpOverviewDiscoveryDir is the working directory whose project and launch
// layers the overview resolves. A zero WebConfig uses the hub process working
// directory, the only directory a hub-global settings read has.
func mcpOverviewDiscoveryDir(cfg hubcore.WebConfig) string {
	dir := cfg.MCPDiscoveryDir
	if dir == "" {
		dir, _ = os.Getwd()
	}
	return dir
}

// mcpOverviewDiscoveryEnv is the environment whose working directory supplies
// Discover's project layer. A nil environment suppresses that layer, which is
// Discover's own contract.
func mcpOverviewDiscoveryEnv(dir string) execenv.ExecutionEnvironment {
	if dir == "" {
		return nil
	}
	return execenv.NewLocalExecutionEnvironment(dir)
}

// mcpOverviewLaunchSources resolves the launch configuration for dir and
// returns the MCP file list, inline servers, effective env, plugin dirs and
// selection, and diagnostics a session spawned there receives
// (launchconfig.ToArgs and ToEnv render the same values). A resolution failure
// is a diagnostic, not a failed overview: the user-global and project layers
// are still discovered and reported.
func mcpOverviewLaunchSources(cfg hubcore.WebConfig, dir string) (configFiles, inlineSpecs []string, launchEnv map[string]string, pluginDirs []string, enabledPlugins *[]string, diagnostics []string) {
	root := hubLaunchConfigRoot(cfg)
	if root == "" {
		return nil, nil, nil, nil, nil, nil
	}

	resolved, err := mcpOverviewResolveLaunch(root, dir)
	if err != nil {
		return nil, nil, nil, nil, nil, []string{fmt.Sprintf("launch config: %v", err)}
	}

	configFiles = slices.Clone(resolved.Effective.MCPConfigs)
	for _, server := range resolved.Effective.MCPs {
		inlineSpecs = append(inlineSpecs, launchconfig.MCPSpecArg(server))
	}
	return configFiles, inlineSpecs, resolved.Effective.Env, slices.Clone(resolved.Effective.PluginDirs), resolved.Effective.EnabledPlugins, launchMCPDiagnostics(resolved.Diagnostics)
}

// launchMCPDiagnostics renders the launch-resolution diagnostics that concern
// the fields this probe consumes: the MCP fields themselves (mcp_configs,
// mcps), the plugin dirs and selection, the env map — including a key the
// credential blocklist dropped, whose Field carries the key (env.NAME) — the
// repo layer's own file, whose read, hash or decode failure means it
// contributes nothing to the merged set, and the local launch.local.toml the
// probe deliberately never applies, whose exclusion note says why the probed
// list may differ from a launched session's. A resolution can succeed while
// dropping, blocking or excluding any of these, and that must surface beside
// the servers that did load rather than silently shrinking the list;
// diagnostics about other fields belong to the sections that read them.
func launchMCPDiagnostics(diags []launchconfig.Diagnostic) []string {
	var out []string
	for _, d := range diags {
		switch {
		case d.Field == launchconfig.MCPConfigsField,
			d.Field == launchconfig.MCPsField,
			d.Field == launchconfig.EnvField,
			strings.HasPrefix(d.Field, launchconfig.EnvField+"."),
			d.Field == "plugin_dirs",
			d.Field == "enabled_plugins",
			d.Field == launchconfig.RepoLaunchConfigFile,
			d.Field == launchconfig.ProjectLaunchConfigFile:
			out = append(out, fmt.Sprintf("launch config %s %s: %s", d.Layer, d.Field, d.Message))
		}
	}
	return out
}

// mcpOverviewResolveLaunch resolves every launch layer for dir that the
// probe may treat as user authorization: ResolveTrustedOnly keeps the
// global and trust-approved repo layers and excludes the
// checkout-controlled launch.local.toml, which must never reach the probe
// as trusted input (see its doc). A non-empty directory that does not exist
// or is not a directory is refused so a stale path cannot silently narrow the
// launch layers to the user-global ones; only a genuinely empty directory
// uses ResolveUserOnly.
func mcpOverviewResolveLaunch(root, dir string) (launchconfig.Resolved, error) {
	overrides := mcpOverviewLaunchOverrides()
	if dir == "" {
		return launchconfig.ResolveUserOnly(root, overrides)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return launchconfig.Resolved{}, errors.New("MCP working directory could not be opened")
	}
	if !info.IsDir() {
		return launchconfig.Resolved{}, errors.New("MCP working directory is not a directory")
	}
	return launchconfig.ResolveTrustedOnly(root, dir, overrides)
}

// mcpOverviewLaunchOverrides supplies the per-launch layer overrides the
// host/directory resolver applies. Hub overview has no per-launch request, so
// production resolves the trusted layers alone. Tests replace it to exercise
// enabled_plugins selection, which no persisted launch file can carry because
// enabled_plugins is per-launch only.
var mcpOverviewLaunchOverrides = func() launchconfig.Layer { return launchconfig.Layer{} }
