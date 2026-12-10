package hub

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/mcpprobe"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostops"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubedge"
	"primeradiant.com/evener/cmd/evener-hub/internal/launchconfig"
)

// hubSettingsOverview answers evener/settings/overview: the field bag behind
// Settings → General/Hub/Storage/Agents/MCP servers (probed half). See
// appwire.SettingsOverviewResponse's doc comment for the exact web_settings.go
// field citations this mirrors — it is the JSON-RPC replacement for that file's
// settingsData construction, for exactly those five sections.
func hubSettingsOverview(ctx context.Context, cfg hubcore.WebConfig) (appwire.SettingsOverviewResponse, error) {
	return appwire.SettingsOverviewResponse{
		Hub:           settingsHubOverview(cfg),
		Storage:       &appwire.SettingsStorageOverview{StateDir: cfg.StateDir},
		Agents:        settingsAgentRoster(),
		McpDiscovered: settingsMCPOverview(ctx, cfg),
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

// settingsMCPOverview probes the merged MCP configuration a session would use,
// through the same mcpconfig.Discover path as Session.initMCP: the user-global
// config, the project config at the discovery directory's git root, and the
// launch configuration's MCP files and inline servers (the argv sources a
// spawned session receives), with later layers shadowing earlier ones by
// server name — with one deliberate difference from a session: the
// checkout-controlled launch.local.toml is never applied (mcpOverviewResolveLaunch
// resolves trusted layers only), because the probe runs with no launch or
// trust decision behind it. An explicitly supplied cfg.MCPConfigPath, when it
// exists, is appended as the highest-precedence file.
//
// A missing file is the empty state, not an error. A malformed explicit
// session-local file surfaces as Error, as it does for a session (Discover
// treats CLI-supplied files as fatal). A malformed user-global or project
// layer is skipped by Discover with a warning, exactly as a session skips it;
// those warnings stay in Error alongside the successfully discovered Servers
// so a shrinking server list has a visible cause. Each probe
// (agent/mcpprobe.Probe) runs under its own bounded timeout in parallel with
// the others, so this never blocks the response beyond that per-probe bound
// regardless of how many servers are configured.
func settingsMCPOverview(ctx context.Context, cfg hubcore.WebConfig) *appwire.SettingsMCPOverview {
	dir := mcpOverviewDiscoveryDir(cfg)
	extraFiles, inlineSpecs, launchEnv, diagnostics := mcpOverviewLaunchSources(cfg, dir)
	if cfg.MCPConfigPath != "" {
		if _, err := os.Stat(cfg.MCPConfigPath); err == nil {
			extraFiles = append(extraFiles, cfg.MCPConfigPath)
		}
	}
	configs, warnings, err := mcpconfig.DiscoverWithLaunchEnv(mcpOverviewDiscoveryEnv(dir), extraFiles, inlineSpecs, launchEnv)
	if err != nil {
		return &appwire.SettingsMCPOverview{Error: err.Error()}
	}
	diagnostics = append(diagnostics, warnings...)
	results := mcpprobe.Probe(ctx, configs)
	servers := make([]appwire.SettingsMCPServerEntry, 0, len(configs))
	for i, c := range configs {
		servers = append(servers, appwire.SettingsMCPServerEntry{
			Name:      c.Name,
			Transport: results[i].Transport,
			Status:    results[i].Status,
			Error:     results[i].Error,
		})
	}
	slices.SortFunc(servers, func(a, b appwire.SettingsMCPServerEntry) int { return cmp.Compare(a.Name, b.Name) })
	return &appwire.SettingsMCPOverview{Servers: servers, Error: strings.Join(diagnostics, "\n")}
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
// returns the MCP file list, inline servers, effective env, and diagnostics a
// session spawned there receives (launchconfig.ToArgs and ToEnv render the
// same values). A resolution failure is a diagnostic, not a failed overview:
// the user-global and project layers are still discovered and reported.
func mcpOverviewLaunchSources(cfg hubcore.WebConfig, dir string) (extraFiles, inlineSpecs []string, launchEnv map[string]string, diagnostics []string) {
	root := hubLaunchConfigRoot(cfg)
	if root == "" {
		return nil, nil, nil, nil
	}

	resolved, err := mcpOverviewResolveLaunch(root, dir)
	if err != nil {
		return nil, nil, nil, []string{fmt.Sprintf("launch config: %v", err)}
	}

	extraFiles = append(extraFiles, resolved.Effective.MCPConfigs...)
	for _, server := range resolved.Effective.MCPs {
		inlineSpecs = append(inlineSpecs, launchconfig.MCPSpecArg(server))
	}
	return extraFiles, inlineSpecs, resolved.Effective.Env, launchMCPDiagnostics(resolved.Diagnostics)
}

// launchMCPDiagnostics renders the launch-resolution diagnostics that concern
// the fields this probe consumes: the MCP fields themselves (mcp_configs,
// mcps), the env map — including a key the credential blocklist dropped, whose
// Field carries the key (env.NAME) — the repo layer's own file, whose read,
// hash or decode failure means it contributes nothing to the merged set, and
// the local launch.local.toml the probe deliberately never applies, whose
// exclusion note says why the probed list may differ from a launched
// session's. A resolution can succeed while dropping, blocking or excluding
// any of these, and that must surface beside the servers that did load rather
// than silently shrinking the list; diagnostics about other fields belong to
// the sections that read them.
func launchMCPDiagnostics(diags []launchconfig.Diagnostic) []string {
	var out []string
	for _, d := range diags {
		switch {
		case d.Field == launchconfig.MCPConfigsField,
			d.Field == launchconfig.MCPsField,
			d.Field == launchconfig.EnvField,
			strings.HasPrefix(d.Field, launchconfig.EnvField+"."),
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
// as trusted input (see its doc). Without a usable directory only the user
// layers exist, which ResolveUserOnly answers.
func mcpOverviewResolveLaunch(root, dir string) (launchconfig.Resolved, error) {
	if dir != "" {
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return launchconfig.ResolveTrustedOnly(root, dir, launchconfig.Layer{})
		}
	}
	return launchconfig.ResolveUserOnly(root, launchconfig.Layer{})
}
