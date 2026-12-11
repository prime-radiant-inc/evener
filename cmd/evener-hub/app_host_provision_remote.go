package hub

import (
	"context"
	"encoding/base64"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostprovision"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/llm/registry"
)

// hostProvisionRemoteDeps is the host's own state the remote provisioning RPCs
// read and mutate. Every controller here owns its store's locks, so the remote
// handlers never write a config file behind a running hub's back.
type hostProvisionRemoteDeps struct {
	configRoot string
	instances  *hubInstancesController
	plugins    *hubPluginsController
	agentsDoc  *agentsDocStore
	userRoot   string
}

// hostProvisionRemote serves evener/host/provision/inspect and
// evener/host/provision/applyConfig: the bridge-only half of host provisioning.
// applyMu serializes the user-file writes against each other; providers.toml
// takes the instances controller's own mutation lock instead.
type hostProvisionRemote struct {
	hostProvisionRemoteDeps
	applyMu sync.Mutex
}

// registerHostProvisionRemoteHandlers registers the two remote-side
// provisioning methods. Both admit only the attached controller bridge; a
// browser or local caller is refused typed by guardAttachedProvisionSession.
func registerHostProvisionRemoteHandlers(server *appserver.Server, deps hostProvisionRemoteDeps) {
	remote := &hostProvisionRemote{hostProvisionRemoteDeps: deps}
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerHostProvisionInspect, remote.Inspect)
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerHostProvisionApplyConfig, remote.ApplyConfig)
}

// Inspect returns the host's secret-free provisioning inventory: provider,
// MCP, skill, and command digests, credential-source summaries, plugin and
// marketplace rows, the personal AGENTS.md digest, and the portable global
// launch defaults. It never returns a credential value, raw provider TOML, or
// an MCP server body.
func (h *hostProvisionRemote) Inspect(ctx context.Context, _ appwire.EmptyParams) (appwire.HostProvisionInspectResponse, error) {
	if err := guardAttachedProvisionSession(ctx, appwire.MethodEvenerHostProvisionInspect); err != nil {
		return appwire.HostProvisionInspectResponse{}, err
	}
	resp := appwire.HostProvisionInspectResponse{
		ConfigRootAvailable: h.userRoot != "",
		Providers:           []appwire.ProvisionProviderDigest{},
		Auth:                []appwire.ProvisionAuthSummary{},
		Marketplaces:        []appwire.MarketplaceEntry{},
		Plugins:             []appwire.PluginEntry{},
		MCPServers:          []appwire.ProvisionDigestEntry{},
		Skills:              []appwire.ProvisionDigestEntry{},
		Commands:            []appwire.ProvisionDigestEntry{},
	}

	// The listing and the authored layer come from one locked generation, so
	// provider membership and the digests below describe the same
	// providers.toml bytes.
	listed, layer, userLayer, readErr := h.instances.inspectProvisionSnapshot()
	resp.ProvidersWritesRefused = listed.WritesRefused
	resp.ProvidersDiagnostics = listed.Diagnostics
	if !userLayer {
		// A hub started with EVENER_PROVIDERS_CONFIG present and empty has no
		// providers.toml to edit, so the inventory reports the same refusal
		// every provider mutation gives while still listing the live implicit
		// instances below.
		resp.ProvidersWritesRefused = true
		const disabled = "providers.toml user layer is disabled"
		if !slices.Contains(resp.ProvidersDiagnostics, disabled) {
			resp.ProvidersDiagnostics = append(resp.ProvidersDiagnostics, disabled)
		}
	}
	// Materialized instances and the addressable implicit providers the host
	// resolves without an authored entry: the credential push accepts both.
	resp.Auth = provisionAuthSummaries(listed)

	if readErr != nil {
		// A file the registry cannot read is a file it refuses to rewrite.
		resp.ProvidersWritesRefused = true
		resp.Warnings = append(resp.Warnings, fmt.Sprintf("providers.toml: %v", readErr))
	} else if layer != nil {
		resp.ProvidersDefault = layer.Default
		for _, name := range slices.Sorted(maps.Keys(layer.Providers)) {
			provider := layer.Providers[name]
			digest, err := hostprovision.ProviderDigest(name, provider)
			if err != nil {
				resp.Warnings = append(resp.Warnings, fmt.Sprintf("provider %q: %v", name, err))
				continue
			}
			resp.Providers = append(resp.Providers, appwire.ProvisionProviderDigest{
				Name:                  name,
				SHA256:                digest,
				HasAuthoredCredential: hostprovision.HasAuthoredCredential(provider),
			})
		}
		// The canonical empty-layer digest is not an answer for a host with
		// no globs; only an authored glob row gets an identity.
		if len(layer.TopGlobs) > 0 {
			digest, err := hostprovision.TopGlobsDigest(layer.TopGlobs)
			if err != nil {
				resp.Warnings = append(resp.Warnings, fmt.Sprintf("model globs: %v", err))
			} else {
				resp.ProviderGlobsSHA256 = digest
			}
		}
	}

	if marketplaces, err := h.plugins.ListMarketplaces(ctx); err != nil {
		resp.Warnings = append(resp.Warnings, fmt.Sprintf("marketplaces: %v", err))
	} else if marketplaces.Marketplaces != nil {
		// Advertised rows are copies with clone-URL credentials stripped.
		resp.Marketplaces = scrubMarketplaceRows(marketplaces.Marketplaces)
	}
	if plugins, err := h.plugins.ListPlugins(ctx); err != nil {
		resp.Warnings = append(resp.Warnings, fmt.Sprintf("plugins: %v", err))
	} else if plugins.Plugins != nil {
		resp.Plugins = plugins.Plugins
	}

	if doc, err := h.agentsDoc.Get(); err != nil {
		resp.Warnings = append(resp.Warnings, fmt.Sprintf("AGENTS.md: %v", err))
	} else {
		resp.AgentsDocExists = doc.Exists
		if doc.Exists {
			resp.AgentsDocSHA256 = hostprovision.SHA256Hex([]byte(doc.Content))
		}
	}

	launchLayer, launchErr := loadLaunchLayer(h.configRoot)
	if launchErr != nil {
		resp.Warnings = append(resp.Warnings, fmt.Sprintf("launch.toml: %v", launchErr))
		// An unparsed launch layer hides the env overlay, so no honest root exists.
		resp.ConfigRootAvailable = false
		return resp, nil
	}
	portable := launchconfig.ToWire(hostprovision.PortableLayerSubset(launchLayer))
	if h.configRoot != "" {
		resp.LaunchGlobal = &portable
	}
	userRoot := h.userFilesRoot(launchLayer)
	resp.ConfigRootAvailable = userRoot != ""
	if userRoot == "" {
		return resp, nil
	}

	if servers, err := hostprovision.ReadGlobalMCPServers(userRoot); err != nil {
		resp.Warnings = append(resp.Warnings, fmt.Sprintf("mcp.json: %v", err))
	} else {
		for _, name := range slices.Sorted(maps.Keys(servers)) {
			digest, err := hostprovision.MCPServerWireDigest(servers[name])
			if err != nil {
				resp.Warnings = append(resp.Warnings, fmt.Sprintf("mcp server %q: %v", name, err))
				continue
			}
			resp.MCPServers = append(resp.MCPServers, appwire.ProvisionDigestEntry{Name: name, SHA256: digest})
		}
	}

	skills, skillWarnings, err := hostprovision.ReadUserSkills(userRoot)
	if err != nil {
		resp.Warnings = append(resp.Warnings, fmt.Sprintf("skills: %v", err))
	} else {
		resp.Warnings = append(resp.Warnings, skillWarnings...)
		for _, skill := range skills {
			resp.Skills = append(resp.Skills, appwire.ProvisionDigestEntry{Name: skill.Name, SHA256: skill.SHA256})
		}
	}

	commands, commandWarnings, err := hostprovision.ReadUserCommands(userRoot)
	if err != nil {
		resp.Warnings = append(resp.Warnings, fmt.Sprintf("commands: %v", err))
	} else {
		resp.Warnings = append(resp.Warnings, commandWarnings...)
		for _, command := range commands {
			resp.Commands = append(resp.Commands, appwire.ProvisionDigestEntry{Name: command.Name, SHA256: command.SHA256})
		}
	}
	return resp, nil
}

// ApplyConfig merges the selected providers.toml entries and user files into
// the host's own configuration. The payload is bounded before anything is
// written, providers.toml is applied under the instances controller's mutation
// lock (which reloads and broadcasts), and the user-file writes serialize on
// applyMu. A failure in one category records failed rows there and never stops
// an independent category from applying.
func (h *hostProvisionRemote) ApplyConfig(ctx context.Context, params appwire.HostProvisionApplyConfigParams) (appwire.HostProvisionApplyConfigResponse, error) {
	if err := guardAttachedProvisionSession(ctx, appwire.MethodEvenerHostProvisionApplyConfig); err != nil {
		return appwire.HostProvisionApplyConfigResponse{}, err
	}
	if estimateApplyConfigBytes(params) > hostprovision.MaxApplyConfigBytes {
		return appwire.HostProvisionApplyConfigResponse{}, appwire.InvalidParams(fmt.Sprintf(
			"%s: request payload exceeds the %d-byte limit", appwire.MethodEvenerHostProvisionApplyConfig, hostprovision.MaxApplyConfigBytes))
	}

	var results []appwire.ProvisionItemResult
	if params.ProvidersTOML != "" {
		providerResults, err := h.applyProviders(params)
		if err != nil {
			return appwire.HostProvisionApplyConfigResponse{}, err
		}
		results = append(results, providerResults...)
	}

	h.applyMu.Lock()
	defer h.applyMu.Unlock()
	// The user-file categories share one root: where a launched session reads.
	userRoot, userRootFailure := "", ""
	if len(params.MCPServers) > 0 || len(params.Skills) > 0 || len(params.Commands) > 0 {
		userRoot, userRootFailure = h.resolveUserFilesRoot()
	}
	results = append(results, h.applyMCPServers(userRoot, userRootFailure, params.MCPServers)...)
	results = append(results, h.applySkills(userRoot, userRootFailure, params.Skills)...)
	results = append(results, h.applyCommands(userRoot, userRootFailure, params.Commands)...)
	return appwire.HostProvisionApplyConfigResponse{Results: results}, nil
}

// userFilesRoot resolves where a launched session reads its user files: a
// launch.toml env overlay moves them with XDG_CONFIG_HOME or the OS home
// directory. A root that is not absolute is no root, so nothing leaves the CWD.
func (h *hostProvisionRemote) userFilesRoot(layer launchconfig.Layer) string {
	return userFilesRootFor(h.userRoot, layer)
}

// userFilesRootFor is userFilesRoot for any config root, so the controller's
// plan and this host's apply/inspect read the same user files.
func userFilesRootFor(configRoot string, layer launchconfig.Layer) string {
	if configRoot != "" && !filepath.IsAbs(configRoot) {
		return ""
	}
	if !userFilesEnvMovesRoot(layer.Env) {
		// No override means the hub root already is that root; an embedder's
		// isolated root must not fall back to the ambient environment.
		return configRoot
	}
	values := make(map[string]string, len(layer.Env))
	for _, entry := range envvars.ApplyOverlay(os.Environ(), layer.Env) {
		if key, value, ok := strings.Cut(entry, "="); ok {
			values[key] = value
		}
	}
	lookup := func(name string) (string, bool) {
		value, ok := values[name]
		return value, ok
	}
	home := userdirs.HomeFromLookup(runtime.GOOS, lookup)
	root := userdirs.ConfigRoot(values[envvars.XDGConfigHome.Name], func() (string, error) {
		return home, nil
	})
	if root == "" || !filepath.IsAbs(root) {
		return ""
	}
	return root
}

// resolveUserFilesRoot names why a user-file root is unusable, if it is.
func (h *hostProvisionRemote) resolveUserFilesRoot() (root, failure string) {
	return resolveUserFilesRootFor(h.userRoot, h.configRoot)
}

// resolveUserFilesRootFor is resolveUserFilesRoot for any config root.
func resolveUserFilesRootFor(configRoot, launchRoot string) (root, failure string) {
	layer, err := loadLaunchLayer(launchRoot)
	if err != nil {
		return "", err.Error()
	}
	root = userFilesRootFor(configRoot, layer)
	if root == "" {
		return "", "config root unavailable"
	}
	return root, ""
}

func loadLaunchLayer(root string) (launchconfig.Layer, error) {
	if root == "" {
		return launchconfig.Layer{}, nil
	}
	return launchconfig.LoadLayer(filepath.Join(root, "launch.toml"))
}

// userFilesEnvMovesRoot follows userdirs.HomeFromLookup's GOOS home rules.
func userFilesEnvMovesRoot(env map[string]string) bool {
	if _, ok := env[envvars.XDGConfigHome.Name]; ok {
		return true
	}
	_, ok := env[userdirs.HomeVarName(runtime.GOOS)]
	return ok
}

// applyProviders parses the selected canonical TOML, merges it under the
// instances controller's mutation lock, writes atomically (following a
// dotfiles symlink), reloads the registry, and lets the controller's commit
// hook broadcast evener/auth/updated. A remote file that cannot be read
// produces failed rows for the requested items and no write.
func (h *hostProvisionRemote) applyProviders(params appwire.HostProvisionApplyConfigParams) ([]appwire.ProvisionItemResult, error) {
	incoming, err := registry.ParseConfig([]byte(params.ProvidersTOML))
	if err != nil {
		return nil, appwire.InvalidParams(fmt.Sprintf("providersToml: %v", err))
	}

	var applyErr error
	release := h.instances.lockMutation("", &applyErr)
	defer release()

	if err := h.instances.refuseWhenBroken(); err != nil {
		return failedProviderResults(incoming, err.Error()), nil
	}
	if !h.instances.userLayerEnabled() {
		return failedProviderResults(incoming, "providers.toml user layer is disabled"), nil
	}
	remote, _, err := h.instances.read()
	if err != nil {
		return failedProviderResults(incoming, err.Error()), nil
	}
	merged, outcomes, err := hostprovision.MergeProvidersLayer(remote, incoming,
		params.ProvidersOverwrite, params.OverwriteDefault, params.OverwriteGlobs,
		h.instances.activeImplicitSourcesLocked(remote))
	if err != nil {
		return failedProviderResults(incoming, err.Error()), nil
	}
	if slices.ContainsFunc(outcomes, hostprovision.ProviderMergeOutcome.Changed) {
		validate := func(reg *registry.Registry) error {
			for _, outcome := range outcomes {
				if outcome.Kind == "provider" && outcome.Changed() {
					if err := reg.ProviderError(outcome.Name); err != nil {
						return err
					}
				}
			}
			return nil
		}
		if err := h.instances.writeAndReloadPreservingRaw(merged, validate); err != nil {
			applyErr = err
			return failedProviderResults(incoming, err.Error()), nil
		}
	}
	return providerOutcomeResults(outcomes), nil
}

// applyMCPServers merges the incoming global mcp.json servers, preserving
// unknown top-level keys and remote-only servers.
func (h *hostProvisionRemote) applyMCPServers(root, rootFailure string, incoming []appwire.ProvisionMCPServerPayload) []appwire.ProvisionItemResult {
	if len(incoming) == 0 {
		return nil
	}
	names := make([]string, 0, len(incoming))
	for _, server := range incoming {
		names = append(names, server.Name)
	}
	if rootFailure != "" {
		return failedUserFileResults("mcp", names, rootFailure)
	}
	updates := make([]hostprovision.MCPServerUpdate, 0, len(incoming))
	for _, server := range incoming {
		updates = append(updates, hostprovision.MCPServerUpdate{
			Name:      server.Name,
			RawJSON:   server.RawJSON,
			Overwrite: server.Overwrite,
		})
	}
	outcomes, err := hostprovision.MergeGlobalMCPServers(root, updates)
	if err != nil {
		return failedUserFileResults("mcp", names, err.Error())
	}
	return userFileResults("mcp", outcomes)
}

// applySkills decodes each incoming skill and applies the valid ones as one
// batch. A file whose base64 content cannot be decoded fails that skill alone.
func (h *hostProvisionRemote) applySkills(root, rootFailure string, incoming []appwire.ProvisionSkillPayload) []appwire.ProvisionItemResult {
	if len(incoming) == 0 {
		return nil
	}
	if rootFailure != "" {
		names := make([]string, 0, len(incoming))
		for _, skill := range incoming {
			names = append(names, skill.Name)
		}
		return failedUserFileResults("skill", names, rootFailure)
	}
	writes := make([]hostprovision.SkillWrite, 0, len(incoming))
	var failed []appwire.ProvisionItemResult
	for _, skill := range incoming {
		files := make([]hostprovision.SkillFile, 0, len(skill.Files))
		var decodeErr error
		for _, file := range skill.Files {
			content, err := base64.StdEncoding.DecodeString(file.ContentBase64)
			if err != nil {
				decodeErr = fmt.Errorf("file %q: %w", file.RelPath, err)
				break
			}
			files = append(files, hostprovision.SkillFile{
				RelPath:    file.RelPath,
				Executable: file.Executable,
				Content:    content,
			})
		}
		if decodeErr != nil {
			failed = append(failed, failedUserFileResult("skill", skill.Name, decodeErr.Error()))
			continue
		}
		writes = append(writes, hostprovision.SkillWrite{Name: skill.Name, Files: files, Overwrite: skill.Overwrite})
	}
	var results []appwire.ProvisionItemResult
	if len(writes) > 0 {
		outcomes, err := hostprovision.ApplyUserSkills(root, writes)
		if err != nil {
			names := make([]string, 0, len(writes))
			for _, write := range writes {
				names = append(names, write.Name)
			}
			results = append(results, failedUserFileResults("skill", names, err.Error())...)
		} else {
			results = append(results, userFileResults("skill", outcomes)...)
		}
	}
	return append(results, failed...)
}

// applyCommands writes the incoming user command files atomically.
func (h *hostProvisionRemote) applyCommands(root, rootFailure string, incoming []appwire.ProvisionCommandPayload) []appwire.ProvisionItemResult {
	if len(incoming) == 0 {
		return nil
	}
	names := make([]string, 0, len(incoming))
	for _, command := range incoming {
		names = append(names, command.Name)
	}
	if rootFailure != "" {
		return failedUserFileResults("command", names, rootFailure)
	}
	writes := make([]hostprovision.CommandWrite, 0, len(incoming))
	for _, command := range incoming {
		writes = append(writes, hostprovision.CommandWrite{
			Name:      command.Name,
			Content:   command.Content,
			Overwrite: command.Overwrite,
		})
	}
	outcomes, err := hostprovision.ApplyUserCommands(root, writes)
	if err != nil {
		return failedUserFileResults("command", names, err.Error())
	}
	return userFileResults("command", outcomes)
}

// userFileResults maps hostprovision's per-item outcomes onto the wire report.
// The helper's Action values are the wire vocabulary itself.
func userFileResults(prefix string, outcomes []hostprovision.UserFileOutcome) []appwire.ProvisionItemResult {
	results := make([]appwire.ProvisionItemResult, 0, len(outcomes))
	for _, outcome := range outcomes {
		results = append(results, appwire.ProvisionItemResult{
			ID:       prefix + ":" + outcome.Name,
			Category: appwire.ProvisionCategoryUserFiles,
			Label:    outcome.Name,
			Action:   appwire.ProvisionResultAction(outcome.Action),
			Reason:   outcome.Reason,
		})
	}
	return results
}

// failedUserFileResults reports one category-wide failure against every item
// the caller asked that category to apply.
func failedUserFileResults(prefix string, names []string, reason string) []appwire.ProvisionItemResult {
	results := make([]appwire.ProvisionItemResult, 0, len(names))
	for _, name := range names {
		results = append(results, failedUserFileResult(prefix, name, reason))
	}
	return results
}

func failedUserFileResult(prefix, name, reason string) appwire.ProvisionItemResult {
	return appwire.ProvisionItemResult{
		ID:       prefix + ":" + name,
		Category: appwire.ProvisionCategoryUserFiles,
		Label:    name,
		Action:   appwire.ProvisionResultFailed,
		Reason:   reason,
	}
}

// providerOutcomeResults maps one merge outcome per authored item: each
// provider, the default pointer, and the top-level model globs.
func providerOutcomeResults(outcomes []hostprovision.ProviderMergeOutcome) []appwire.ProvisionItemResult {
	results := make([]appwire.ProvisionItemResult, 0, len(outcomes))
	for _, outcome := range outcomes {
		item := appwire.ProvisionItemResult{
			Category: appwire.ProvisionCategoryProviders,
			Label:    outcome.Name,
			Action:   appwire.ProvisionResultAction(outcome.Action),
			Reason:   outcome.Reason,
		}
		switch outcome.Kind {
		case "default":
			item.ID = "provider-default"
			item.Label = "default"
		case "globs":
			item.ID = "provider-globs"
			item.Label = "model globs"
		default:
			item.ID = "provider:" + outcome.Name
		}
		results = append(results, item)
	}
	return results
}

// failedProviderResults marks every item the incoming layer would have applied
// with one reason, so the caller sees exactly which rows did not land.
func failedProviderResults(incoming *registry.Layer, reason string) []appwire.ProvisionItemResult {
	row := func(id, label string) appwire.ProvisionItemResult {
		return appwire.ProvisionItemResult{
			ID:       id,
			Category: appwire.ProvisionCategoryProviders,
			Label:    label,
			Action:   appwire.ProvisionResultFailed,
			Reason:   reason,
		}
	}
	var results []appwire.ProvisionItemResult
	for _, name := range slices.Sorted(maps.Keys(incoming.Providers)) {
		results = append(results, row("provider:"+name, name))
	}
	if incoming.Default != "" {
		results = append(results, row("provider-default", "default"))
	}
	if len(incoming.TopGlobs) > 0 {
		results = append(results, row("provider-globs", "model globs"))
	}
	return results
}

// estimateApplyConfigBytes bounds one applyConfig request without marshalling
// it: every string and raw JSON body the request carries, plus a fixed
// per-item overhead covering names, booleans, and JSON syntax.
func estimateApplyConfigBytes(params appwire.HostProvisionApplyConfigParams) int {
	total := len(params.ProvidersTOML)
	for key := range params.ProvidersOverwrite {
		total += len(key) + 16
	}
	for _, server := range params.MCPServers {
		total += len(server.Name) + len(server.RawJSON) + 64
	}
	for _, skill := range params.Skills {
		total += len(skill.Name) + 64
		for _, file := range skill.Files {
			total += len(file.RelPath) + len(file.ContentBase64) + 64
		}
	}
	for _, command := range params.Commands {
		total += len(command.Name) + len(command.Content) + 64
	}
	return total
}

// provisionAuthSummaries converts an instance listing into the credential
// summaries the bundle inventory compares against. Every listed instance is
// one, and so is every implicit provider the listing advertises: the host
// resolves that provider id without an authored entry, which is the same
// fallback the credential push matches on (ProviderDescriptor.Implicit). An
// explicit instance row wins over the provider descriptor for the same id.
func provisionAuthSummaries(listing appwire.InstanceListResponse) []appwire.ProvisionAuthSummary {
	summaries := make([]appwire.ProvisionAuthSummary, 0, len(listing.Instances)+len(listing.AvailableProviders))
	seen := make(map[string]bool, len(listing.Instances))
	for _, entry := range listing.Instances {
		seen[strings.ToLower(strings.TrimSpace(entry.Name))] = true
		activeSource := entry.ActiveSource
		if entry.Implicit && activeSource == "none" && strings.TrimSpace(entry.BaseURL) == "" &&
			(entry.Auth == registry.AuthNone || entry.Auth == registry.AuthOptionalBearer) {
			// A keyless instance without a destination is not live: the
			// merge only protects an instance whose BaseURL resolves.
			activeSource = ""
		}
		summaries = append(summaries, appwire.ProvisionAuthSummary{
			Instance:       entry.Name,
			Implicit:       entry.Implicit,
			AuthScheme:     entry.Auth,
			ActiveSource:   activeSource,
			HasStoredFile:  entry.HasStoredFile,
			HasStoredOAuth: entry.HasStoredOAuth,
			ConfigRevision: entry.ConfigRevision,
		})
	}
	for _, provider := range listing.AvailableProviders {
		if !provider.Implicit {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(provider.ID))
		if seen[key] {
			continue
		}
		seen[key] = true
		summary := appwire.ProvisionAuthSummary{
			Instance:   provider.ID,
			Implicit:   true,
			AuthScheme: provider.Auth,
		}
		if setup := provider.Setup; setup != nil {
			summary.AuthScheme = setup.Auth
			summary.ActiveSource = setup.ActiveSource
			if summary.ActiveSource == "none" {
				// Setup-only entries describe a provider the host advertises
				// without an instance; that is not a live keyless resolution.
				summary.ActiveSource = ""
			}
			summary.HasStoredFile = setup.HasStoredFile
			summary.HasStoredOAuth = setup.HasStoredOAuth
			summary.ConfigRevision = setup.ConfigRevision
		}
		summaries = append(summaries, summary)
	}
	return summaries
}
