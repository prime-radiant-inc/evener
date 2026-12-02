package hub

import (
	"context"
	"encoding/base64"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sync"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostprovision"
	"primeradiant.com/evener/cmd/evener-hub/internal/launchconfig"
	"primeradiant.com/evener/internal/appserver"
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
		ConfigRootAvailable: h.configRoot != "",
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
	for _, entry := range listed.Instances {
		resp.Auth = append(resp.Auth, appwire.ProvisionAuthSummary{
			Instance:       entry.Name,
			Implicit:       entry.Implicit,
			AuthScheme:     entry.Auth,
			ActiveSource:   entry.ActiveSource,
			HasStoredFile:  entry.HasStoredFile,
			HasStoredOAuth: entry.HasStoredOAuth,
			ConfigRevision: entry.ConfigRevision,
		})
	}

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
		resp.Marketplaces = marketplaces.Marketplaces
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

	if h.configRoot == "" {
		return resp, nil
	}
	if layer, err := launchconfig.LoadLayer(filepath.Join(h.configRoot, "launch.toml")); err != nil {
		resp.Warnings = append(resp.Warnings, fmt.Sprintf("launch.toml: %v", err))
	} else {
		portable := launchconfig.ToWire(hostprovision.PortableLayerSubset(layer))
		resp.LaunchGlobal = &portable
	}

	if servers, err := hostprovision.ReadGlobalMCPServers(h.configRoot); err != nil {
		resp.Warnings = append(resp.Warnings, fmt.Sprintf("mcp.json: %v", err))
	} else {
		for _, name := range slices.Sorted(maps.Keys(servers)) {
			digest, err := hostprovision.CanonicalJSONDigest(servers[name])
			if err != nil {
				resp.Warnings = append(resp.Warnings, fmt.Sprintf("mcp server %q: %v", name, err))
				continue
			}
			resp.MCPServers = append(resp.MCPServers, appwire.ProvisionDigestEntry{Name: name, SHA256: digest})
		}
	}

	skills, skillWarnings, err := hostprovision.ReadUserSkills(h.configRoot)
	if err != nil {
		resp.Warnings = append(resp.Warnings, fmt.Sprintf("skills: %v", err))
	} else {
		resp.Warnings = append(resp.Warnings, skillWarnings...)
		for _, skill := range skills {
			resp.Skills = append(resp.Skills, appwire.ProvisionDigestEntry{Name: skill.Name, SHA256: skill.SHA256})
		}
	}

	commands, commandWarnings, err := hostprovision.ReadUserCommands(h.configRoot)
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
	results = append(results, h.applyMCPServers(params.MCPServers)...)
	results = append(results, h.applySkills(params.Skills)...)
	results = append(results, h.applyCommands(params.Commands)...)
	return appwire.HostProvisionApplyConfigResponse{Results: results}, nil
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
		if err := h.instances.writeAndReload(remote, merged, "", "provision", validate); err != nil {
			applyErr = err
			return failedProviderResults(incoming, err.Error()), nil
		}
	}
	return providerOutcomeResults(outcomes), nil
}

// applyMCPServers merges the incoming global mcp.json servers, preserving
// unknown top-level keys and remote-only servers.
func (h *hostProvisionRemote) applyMCPServers(incoming []appwire.ProvisionMCPServerPayload) []appwire.ProvisionItemResult {
	if len(incoming) == 0 {
		return nil
	}
	names := make([]string, 0, len(incoming))
	for _, server := range incoming {
		names = append(names, server.Name)
	}
	if h.configRoot == "" {
		return failedUserFileResults("mcp", names, "config root unavailable")
	}
	updates := make([]hostprovision.MCPServerUpdate, 0, len(incoming))
	for _, server := range incoming {
		updates = append(updates, hostprovision.MCPServerUpdate{
			Name:      server.Name,
			RawJSON:   server.RawJSON,
			Overwrite: server.Overwrite,
		})
	}
	outcomes, err := hostprovision.MergeGlobalMCPServers(h.configRoot, updates)
	if err != nil {
		return failedUserFileResults("mcp", names, err.Error())
	}
	return userFileResults("mcp", outcomes)
}

// applySkills decodes each incoming skill and applies the valid ones as one
// batch. A file whose base64 content cannot be decoded fails that skill alone.
func (h *hostProvisionRemote) applySkills(incoming []appwire.ProvisionSkillPayload) []appwire.ProvisionItemResult {
	if len(incoming) == 0 {
		return nil
	}
	if h.configRoot == "" {
		names := make([]string, 0, len(incoming))
		for _, skill := range incoming {
			names = append(names, skill.Name)
		}
		return failedUserFileResults("skill", names, "config root unavailable")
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
		outcomes, err := hostprovision.ApplyUserSkills(h.configRoot, writes)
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
func (h *hostProvisionRemote) applyCommands(incoming []appwire.ProvisionCommandPayload) []appwire.ProvisionItemResult {
	if len(incoming) == 0 {
		return nil
	}
	names := make([]string, 0, len(incoming))
	for _, command := range incoming {
		names = append(names, command.Name)
	}
	if h.configRoot == "" {
		return failedUserFileResults("command", names, "config root unavailable")
	}
	writes := make([]hostprovision.CommandWrite, 0, len(incoming))
	for _, command := range incoming {
		writes = append(writes, hostprovision.CommandWrite{
			Name:      command.Name,
			Content:   command.Content,
			Overwrite: command.Overwrite,
		})
	}
	outcomes, err := hostprovision.ApplyUserCommands(h.configRoot, writes)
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
