package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostprovision"
	"primeradiant.com/evener/cmd/evener-hub/internal/launchconfig"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/llm/registry"
)

// hubHostProvisioner plans provisioning work for one remote host: it reads the
// controller's own editable state and compares it with the host's secret-free
// inventory. It never dials — the attached-only client seam decides whether a
// host can answer at all — and every item it emits carries only identifiers,
// actions, and digests, never a credential value or raw document.
//
// The same struct is the planner the durable runner grows from: the plan's
// item vocabulary and the remote dispatch seam are the contract between them.
type hubHostProvisioner struct {
	hosts     *hubHostManager
	admin     *hubHostAdminController
	instances *hubInstancesController
	plugins   *hubPluginsController
	agentsDoc *agentsDocStore
	creds     *credentials.Store
	credsErr  error
	// configRoot is where the controller's launch.toml, AGENTS.md, mcp.json,
	// skills, and commands live.
	configRoot string
}

// registerHostProvisionHandlers installs the controller-local provisioning
// verbs. They act on this controller's own config and channels, so they are
// registered through the same origin guard the rest of the host surface uses
// (hostManageHandler) and are refused to a remote origin.
func registerHostProvisionHandlers(server *appserver.Server, provisioner *hubHostProvisioner) {
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerHostProvisionPlan, hostManageHandler(provisioner.Plan))
}

// Plan computes the selectable dry run for one host. An unknown name is a
// params refusal; a configured host that is not attached answers with its live
// identity and no items, without dialing. An attached host that serves the
// provisioning bundle is inventoried through evener/host/provision/inspect; a
// host that predates it (the handshake omits HostProvisionV1, or the method
// answers CodeMethodNotFound) is inventoried from the v7 read methods instead,
// and its provider and user-file items are reported as requiring an upgrade.
func (p *hubHostProvisioner) Plan(ctx context.Context, params appwire.HostProvisionPlanParams) (appwire.HostProvisionPlanResponse, error) {
	if err := guardControllerLocalHosts(ctx); err != nil {
		return appwire.HostProvisionPlanResponse{}, err
	}
	name := strings.TrimSpace(params.Name)
	entry, ok := p.hosts.cfg.hosts.Get(name)
	if !ok {
		return appwire.HostProvisionPlanResponse{}, appwire.InvalidParams(fmt.Sprintf("unknown host %q", name))
	}
	resp := appwire.HostProvisionPlanResponse{
		Host:                 entry.Name,
		Generation:           entry.Generation,
		IncarnationID:        entry.IncarnationID,
		RemoteSupportsBundle: true,
		Items:                []appwire.ProvisionPlanItem{},
	}
	// The attached-only seam answers without dialing; a host with no live
	// channel is simply offline here.
	client, attached := p.hosts.attachedClient(entry)
	if !attached || client == nil {
		return resp, nil
	}
	remote, err := p.admin.remoteSourceFor(entry.Name)
	if err != nil {
		return appwire.HostProvisionPlanResponse{}, err
	}
	resp.Attached = true
	// The handshake seam is the same optional one the attach handler reads.
	// When it is wired it answers for the attached generation, so a host that
	// does not serve the provisioning bundle is never sent a method it would
	// refuse.
	supportsBundle := true
	if p.hosts.cfg.handshake != nil {
		if handshake, ok := p.hosts.cfg.handshake(entry.Name, client); ok {
			resp.RemoteHubVersion = handshake.ServerInfo.Version
			supportsBundle = handshake.Features.HostProvisionV1
		}
	}
	var inspect appwire.HostProvisionInspectResponse
	if supportsBundle {
		inspect, err = p.inspectRemote(ctx, remote)
		switch {
		case err == nil:
			resp.Warnings = append(resp.Warnings, inspect.Warnings...)
		case isMethodNotFound(err):
			// A handshake that omits the feature can belong to a host that
			// serves the method, and one that advertises it to a host that
			// does not: both are the same older host, answered below.
			supportsBundle = false
		default:
			return appwire.HostProvisionPlanResponse{}, err
		}
	}
	if !supportsBundle {
		var legacyWarnings []string
		inspect, legacyWarnings = p.legacyInventory(ctx, remote)
		resp.Warnings = append(resp.Warnings, legacyWarnings...)
		resp.Warnings = append(resp.Warnings, fmt.Sprintf(
			"host %q does not serve %s, so provider and user-file items require a host upgrade",
			entry.Name, appwire.MethodEvenerHostProvisionInspect))
	}
	resp.RemoteSupportsBundle = supportsBundle

	local, localWarnings := p.collectLocal(ctx)
	resp.Warnings = append(resp.Warnings, localWarnings...)
	resp.Items = planItems(local, inspect, supportsBundle)
	sortPlanItems(resp.Items)
	return resp, nil
}

// inspectRemote reads the host's secret-free inventory over the attach bridge.
func (p *hubHostProvisioner) inspectRemote(ctx context.Context, remote *appsource.RemoteHubSource) (appwire.HostProvisionInspectResponse, error) {
	var inspect appwire.HostProvisionInspectResponse
	if err := p.remoteRead(ctx, remote, appwire.MethodEvenerHostProvisionInspect, appwire.EmptyParams{}, &inspect); err != nil {
		return appwire.HostProvisionInspectResponse{}, err
	}
	return inspect, nil
}

// remoteRead sends one read RPC through the shared per-host dispatch seam and
// decodes its result into out.
func (p *hubHostProvisioner) remoteRead(ctx context.Context, remote *appsource.RemoteHubSource, method string, params any, out any) error {
	rawParams, err := json.Marshal(params)
	if err != nil {
		return appwire.InternalError(fmt.Sprintf("encode %s params: %v", method, err))
	}
	var raw json.RawMessage
	if err := remote.AdminCall(ctx, method, rawParams, &raw); err != nil {
		return err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return appwire.InternalError(fmt.Sprintf("decode %s result: %v", method, err))
	}
	return nil
}

// isMethodNotFound reports whether err is a remote's typed "this hub does not
// serve that method" answer, as a hub released before the method replies.
func isMethodNotFound(err error) bool {
	var wire appwire.WireError
	return errors.As(err, &wire) && wire.Code == appwire.CodeMethodNotFound
}

// legacyInventory synthesizes the host inventory a plan needs from the read
// RPCs an evener-appwire-v7 hub serves. The bundle's own inspect answers all of
// it in one call; an older host answers the pieces separately, and each piece
// fails soft: a category the host cannot answer is left empty and the reason
// travels in the plan's warnings, so one missing method never hides the
// categories the host does serve.
func (p *hubHostProvisioner) legacyInventory(ctx context.Context, remote *appsource.RemoteHubSource) (appwire.HostProvisionInspectResponse, []string) {
	inspect := appwire.HostProvisionInspectResponse{
		Providers:    []appwire.ProvisionProviderDigest{},
		Auth:         []appwire.ProvisionAuthSummary{},
		Marketplaces: []appwire.MarketplaceEntry{},
		Plugins:      []appwire.PluginEntry{},
		MCPServers:   []appwire.ProvisionDigestEntry{},
		Skills:       []appwire.ProvisionDigestEntry{},
		Commands:     []appwire.ProvisionDigestEntry{},
	}
	var warnings []string

	var listing appwire.InstanceListResponse
	if err := p.remoteRead(ctx, remote, appwire.MethodEvenerInstanceList, appwire.EmptyParams{}, &listing); err != nil {
		warnings = append(warnings, fmt.Sprintf("instance list: %v", err))
	} else {
		inspect.ProvidersWritesRefused = listing.WritesRefused
		inspect.ProvidersDiagnostics = listing.Diagnostics
		inspect.Auth = legacyAuthSummaries(listing)
	}

	var marketplaces appwire.MarketplaceListResponse
	if err := p.remoteRead(ctx, remote, appwire.MethodEvenerMarketplaceList, appwire.EmptyParams{}, &marketplaces); err != nil {
		warnings = append(warnings, fmt.Sprintf("marketplaces: %v", err))
	} else {
		inspect.Marketplaces = scrubMarketplaceRows(marketplaces.Marketplaces)
	}

	var plugins appwire.PluginListResponse
	if err := p.remoteRead(ctx, remote, appwire.MethodEvenerPluginList, appwire.EmptyParams{}, &plugins); err != nil {
		warnings = append(warnings, fmt.Sprintf("plugins: %v", err))
	} else {
		inspect.Plugins = plugins.Plugins
	}

	var doc appwire.AgentsDocResponse
	if err := p.remoteRead(ctx, remote, appwire.MethodEvenerSettingsAgentsDocGet, appwire.EmptyParams{}, &doc); err != nil {
		warnings = append(warnings, fmt.Sprintf("AGENTS.md: %v", err))
	} else {
		// Only the digest is kept: the plan never carries the document.
		inspect.AgentsDocExists = doc.Exists
		if doc.Exists {
			inspect.AgentsDocSHA256 = hostprovision.SHA256Hex([]byte(doc.Content))
		}
	}

	var layer appwire.LaunchConfigLayer
	if err := p.remoteRead(ctx, remote, appwire.MethodEvenerLaunchGetLayer, appwire.LaunchConfigGetLayerParams{CWD: "/", Layer: "global"}, &layer); err != nil {
		warnings = append(warnings, fmt.Sprintf("launch.toml: %v", err))
	} else {
		// Only the portable subset crosses back: the host's own paths, proxy
		// routes, and secret-bearing env values describe that machine.
		portable := launchconfig.ToWire(hostprovision.PortableLayerSubset(launchconfig.FromWire(layer)))
		inspect.LaunchGlobal = &portable
	}
	return inspect, warnings
}

// legacyAuthSummaries converts a v7 instance listing into the credential
// summaries a plan compares against. Every listed instance is one, and so is
// every implicit provider the listing advertises: the host resolves that
// provider id without an authored entry, which is the same fallback the
// credential push matches on (ProviderDescriptor.Implicit). An explicit
// instance row wins over the provider descriptor for the same id.
func legacyAuthSummaries(listing appwire.InstanceListResponse) []appwire.ProvisionAuthSummary {
	summaries := make([]appwire.ProvisionAuthSummary, 0, len(listing.Instances)+len(listing.AvailableProviders))
	seen := make(map[string]bool, len(listing.Instances))
	for _, entry := range listing.Instances {
		seen[strings.ToLower(strings.TrimSpace(entry.Name))] = true
		summaries = append(summaries, appwire.ProvisionAuthSummary{
			Instance:       entry.Name,
			Implicit:       entry.Implicit,
			AuthScheme:     entry.Auth,
			ActiveSource:   entry.ActiveSource,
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
			summary.HasStoredFile = setup.HasStoredFile
			summary.HasStoredOAuth = setup.HasStoredOAuth
			summary.ConfigRevision = setup.ConfigRevision
		}
		summaries = append(summaries, summary)
	}
	return summaries
}

// scrubMarketplaceRows copies marketplace rows with clone-URL credentials
// stripped, so a registration's secret-bearing URL never reaches a comparison
// or a response.
func scrubMarketplaceRows(entries []appwire.MarketplaceEntry) []appwire.MarketplaceEntry {
	if entries == nil {
		return nil
	}
	out := make([]appwire.MarketplaceEntry, 0, len(entries))
	for _, entry := range entries {
		entry.Source.URL = hostprovision.ScrubURL(entry.Source.URL)
		if strings.Contains(entry.Source.Repo, "://") {
			entry.Source.Repo = hostprovision.ScrubURL(entry.Source.Repo)
		}
		out = append(out, entry)
	}
	return out
}

// planLocalState is the controller state one plan compares against the host.
// A field's own error means that category could not be read; its items are
// then omitted and the reason travels in the plan's warnings.
type planLocalState struct {
	listing   appwire.InstanceListResponse
	layer     *registry.Layer
	userLayer bool
	readErr   error

	marketplaces []appwire.MarketplaceEntry
	plugins      []appwire.PluginEntry
	pluginsErr   error

	agentsDoc appwire.AgentsDocResponse
	agentsErr error

	launch    launchconfig.Layer
	launchErr error

	userRoot    string
	userRootErr string

	mcpServers map[string]json.RawMessage
	skills     []hostprovision.LocalSkill
	commands   []hostprovision.LocalCommand

	creds     *credentials.Store
	credNames []string
}

// collectLocal reads every local category once. Category failures degrade to
// warnings so one unreadable file never hides the rest of the plan.
func (p *hubHostProvisioner) collectLocal(ctx context.Context) (planLocalState, []string) {
	var state planLocalState
	var warnings []string
	if p.instances != nil {
		state.listing, state.layer, state.userLayer, state.readErr = p.instances.inspectProvisionSnapshot()
		if state.readErr != nil {
			warnings = append(warnings, fmt.Sprintf("providers.toml: %v", state.readErr))
		}
	}
	if p.plugins != nil {
		if marketplaces, err := p.plugins.ListMarketplaces(ctx); err != nil {
			state.pluginsErr = err
			warnings = append(warnings, fmt.Sprintf("marketplaces: %v", err))
		} else {
			state.marketplaces = marketplaces.Marketplaces
		}
		if plugins, err := p.plugins.ListPlugins(ctx); err != nil {
			state.pluginsErr = err
			warnings = append(warnings, fmt.Sprintf("plugins: %v", err))
		} else {
			state.plugins = plugins.Plugins
		}
	}
	if p.agentsDoc != nil {
		state.agentsDoc, state.agentsErr = p.agentsDoc.Get()
		if state.agentsErr != nil && !errors.Is(state.agentsErr, errNoAgentsDocPath) {
			warnings = append(warnings, fmt.Sprintf("AGENTS.md: %v", state.agentsErr))
		}
	}
	if p.configRoot != "" {
		state.launch, state.launchErr = launchconfig.LoadLayer(filepath.Join(p.configRoot, "launch.toml"))
		if state.launchErr != nil {
			warnings = append(warnings, fmt.Sprintf("launch.toml: %v", state.launchErr))
		}
	}
	if p.creds != nil {
		state.creds = p.creds
		state.credNames = p.creds.Names()
	} else if p.credsErr != nil {
		warnings = append(warnings, fmt.Sprintf("credentials.toml: %v", p.credsErr))
	}
	state.userRoot, state.userRootErr = resolveUserFilesRootFor(p.configRoot)
	if state.userRootErr == "" {
		servers, err := hostprovision.ReadGlobalMCPServers(state.userRoot)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("mcp.json: %v", err))
		} else {
			state.mcpServers = servers
		}
		skills, skillWarnings, err := hostprovision.ReadUserSkills(state.userRoot)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("skills: %v", err))
		} else {
			warnings = append(warnings, skillWarnings...)
			state.skills = skills
		}
		commands, commandWarnings, err := hostprovision.ReadUserCommands(state.userRoot)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("commands: %v", err))
		} else {
			warnings = append(warnings, commandWarnings...)
			state.commands = commands
		}
	}
	return state, warnings
}

// planItems builds every category's items in the bundle's fixed dependency
// order. When the host does not serve the provisioning bundle, the provider
// and user-file categories cannot be provisioned on it at all: every item
// there requires an upgrade, and no provider is planned as an add for a
// credential to depend on.
func planItems(local planLocalState, inspect appwire.HostProvisionInspectResponse, supportsBundle bool) []appwire.ProvisionPlanItem {
	providerItems, providerAdds := planProviders(local, inspect)
	userFileItems := planUserFiles(local, inspect)
	if !supportsBundle {
		providerItems = markAllRequiresUpgrade(providerItems)
		userFileItems = markAllRequiresUpgrade(userFileItems)
		providerAdds = nil
	}
	items := providerItems
	items = append(items, planCredentials(local, inspect, providerAdds)...)
	items = append(items, planPlugins(local, inspect)...)
	items = append(items, planAgentsDoc(local, inspect)...)
	items = append(items, planLaunchDefaults(local, inspect)...)
	items = append(items, userFileItems...)
	return items
}

// planItem seeds an item with the flags its action implies. Every caller may
// then refine the flags the action does not fix (a conflict is selectable and
// overwritable; a skip never is).
func planItem(id string, category appwire.ProvisionCategory, label, kind string, action appwire.ProvisionPlanAction) appwire.ProvisionPlanItem {
	item := appwire.ProvisionPlanItem{ID: id, Category: category, Label: label, Kind: kind, Action: action}
	switch action {
	case appwire.ProvisionPlanAdd:
		item.DefaultSelected = true
		item.CanSelect = true
	case appwire.ProvisionPlanConflict:
		item.CanSelect = true
		item.CanOverwrite = true
	}
	return item
}

// markAllRequiresUpgrade turns every item into a requires-upgrade row.
func markAllRequiresUpgrade(items []appwire.ProvisionPlanItem) []appwire.ProvisionPlanItem {
	for i := range items {
		items[i] = markPlanRequiresUpgrade(items[i])
	}
	return items
}

// markPlanRequiresUpgrade turns an item into an unselectable requires-upgrade
// row: the attached host predates the provisioning bundle, so the category
// this item belongs to cannot be provisioned on it.
func markPlanRequiresUpgrade(item appwire.ProvisionPlanItem) appwire.ProvisionPlanItem {
	item.Action = appwire.ProvisionPlanRequiresUpgrade
	item.DefaultSelected = false
	item.CanSelect = false
	item.CanOverwrite = false
	item.DefaultOverwrite = false
	item.Reason = "the remote hub does not serve the host provisioning bundle; upgrade it to provision this item"
	return item
}

// markPlanSkip turns an item into an unselectable skip carrying reason.
func markPlanSkip(item appwire.ProvisionPlanItem, reason string) appwire.ProvisionPlanItem {
	item.Action = appwire.ProvisionPlanSkip
	item.DefaultSelected = false
	item.CanSelect = false
	item.Reason = reason
	return item
}

// markPlanConflict turns an item into a conflict: unselected by default,
// selectable, and overwritable only on request.
func markPlanConflict(item appwire.ProvisionPlanItem, reason string) appwire.ProvisionPlanItem {
	item.Action = appwire.ProvisionPlanConflict
	item.DefaultSelected = false
	item.CanSelect = true
	item.CanOverwrite = true
	item.DefaultOverwrite = false
	item.Reason = reason
	return item
}

// planProviders compares the controller's authored providers.toml entries with
// the host's digests. The returned map names, case-folded, every authored
// provider the plan would add, so a credential can depend on it.
func planProviders(local planLocalState, inspect appwire.HostProvisionInspectResponse) ([]appwire.ProvisionPlanItem, map[string]string) {
	if local.readErr != nil || !local.userLayer || local.layer == nil {
		return nil, nil
	}
	remote := make(map[string]appwire.ProvisionProviderDigest, len(inspect.Providers))
	for _, digest := range inspect.Providers {
		// The registry resolves provider ids case-insensitively, so an entry
		// the host spells differently from the author is the same instance.
		remote[strings.ToLower(digest.Name)] = digest
	}
	refusal := ""
	if inspect.ProvidersWritesRefused {
		refusal = "the host refuses providers.toml writes"
		if diagnostics := strings.Join(inspect.ProvidersDiagnostics, "; "); diagnostics != "" {
			refusal += ": " + diagnostics
		}
	}
	var items []appwire.ProvisionPlanItem
	adds := make(map[string]string, len(local.layer.Providers))
	for _, name := range sortedPlanKeys(local.layer.Providers) {
		provider := local.layer.Providers[name]
		hostDigest := remote[strings.ToLower(name)]
		item := planItem("provider:"+name, appwire.ProvisionCategoryProviders, name, "", appwire.ProvisionPlanAdd)
		item.Advisory = providerAdvisory(provider)
		switch {
		case refusal != "":
			item = markPlanSkip(item, refusal)
		case hostDigest.SHA256 != "":
			digest, err := hostprovision.ProviderDigest(name, provider)
			switch {
			case err != nil:
				item = markPlanSkip(item, err.Error())
			case digest == hostDigest.SHA256:
				item.Action = appwire.ProvisionPlanUnchanged
				item.DefaultSelected = false
				item.CanSelect = false
			default:
				item = markPlanConflict(item, "the host already defines a different entry for this provider")
			}
		case activeImplicitRemoteProvider(inspect.Auth, name):
			item = markPlanConflict(item, "the host already resolves this instance from an active implicit source")
		default:
			adds[strings.ToLower(name)] = name
		}
		items = append(items, item)
	}

	if local.layer.Default != "" {
		item := planItem("provider-default", appwire.ProvisionCategoryProviders, "default", "", appwire.ProvisionPlanAdd)
		switch {
		case refusal != "":
			item = markPlanSkip(item, refusal)
		case inspect.ProvidersDefault == local.layer.Default:
			item.Action = appwire.ProvisionPlanUnchanged
			item.DefaultSelected = false
			item.CanSelect = false
		case inspect.ProvidersDefault != "":
			item = markPlanConflict(item, "the host already sets a different default provider")
		}
		items = append(items, item)
	}

	if len(local.layer.TopGlobs) > 0 {
		item := planItem("provider-globs", appwire.ProvisionCategoryProviders, "model globs", "", appwire.ProvisionPlanAdd)
		switch {
		case refusal != "":
			item = markPlanSkip(item, refusal)
		default:
			digest, err := hostprovision.TopGlobsDigest(local.layer.TopGlobs)
			switch {
			case err != nil:
				item = markPlanSkip(item, err.Error())
			case inspect.ProviderGlobsSHA256 == digest:
				item.Action = appwire.ProvisionPlanUnchanged
				item.DefaultSelected = false
				item.CanSelect = false
			case inspect.ProviderGlobsSHA256 != "":
				item = markPlanConflict(item, "the host already defines different top-level model globs")
			}
		}
		items = append(items, item)
	}
	return items, adds
}

// activeImplicitRemoteProvider reports whether the host already resolves name
// without an authored entry. A live credential source counts, and so does the
// keyless none/optional-bearer scheme: an authored entry can silently shift
// both.
func activeImplicitRemoteProvider(auth []appwire.ProvisionAuthSummary, name string) bool {
	for _, entry := range auth {
		if !entry.Implicit || !strings.EqualFold(strings.TrimSpace(entry.Instance), name) {
			continue
		}
		if entry.ActiveSource != "" && entry.ActiveSource != "none" {
			return true
		}
		switch entry.AuthScheme {
		case registry.AuthNone, registry.AuthOptionalBearer:
			return true
		}
	}
	return false
}

// providerAdvisory warns about an authored credential expression only the
// remote host can satisfy, without carrying the expression itself.
func providerAdvisory(provider registry.Provider) string {
	if providerCredentialExpression(provider) {
		return "Uses an environment variable or command expression; verify it exists on the remote host."
	}
	return ""
}

func providerCredentialExpression(provider registry.Provider) bool {
	if isEnvOrCommandExpression(provider.APIKey) {
		return true
	}
	for _, name := range provider.APIKeyEnv {
		if strings.TrimSpace(name) != "" {
			return true
		}
	}
	for _, value := range provider.CredentialHeaders {
		if isEnvOrCommandExpression(value) {
			return true
		}
	}
	return false
}

func isEnvOrCommandExpression(value string) bool {
	trimmed := strings.TrimSpace(value)
	return strings.HasPrefix(trimmed, "$") || strings.HasPrefix(trimmed, "cmd:")
}

// planCredentials joins the controller's credential store to the host's
// instance summaries. The store holds three shapes: API keys, Google
// credential documents, and values shaped like a JSON document the registry
// will not accept as either. Only the first two can be pushed; the third is
// unselectable. A Codex instance the controller signed in locally is
// action-needed, because an OAuth login cannot be copied.
func planCredentials(local planLocalState, inspect appwire.HostProvisionInspectResponse, providerAdds map[string]string) []appwire.ProvisionPlanItem {
	remote := make(map[string]appwire.ProvisionAuthSummary, len(inspect.Auth))
	for _, entry := range inspect.Auth {
		remote[strings.ToLower(strings.TrimSpace(entry.Instance))] = entry
	}
	seen := make(map[string]bool, len(local.credNames))
	var items []appwire.ProvisionPlanItem
	names := append([]string(nil), local.credNames...)
	slices.Sort(names)
	for _, name := range names {
		key := strings.ToLower(name)
		seen[key] = true
		value, ok := localCredential(local, name)
		if !ok {
			item := planItem("cred:"+name, appwire.ProvisionCategoryCredentials, name, "", appwire.ProvisionPlanSkip)
			items = append(items, markPlanSkip(item, "the local key was cleared before it could be planned"))
			continue
		}
		kind, action := classifyCredentialValue(value)
		item := planItem("cred:"+name, appwire.ProvisionCategoryCredentials, name, kind, action)
		if action == appwire.ProvisionPlanSkip {
			item.DefaultSelected = false
			item.CanSelect = false
			item.Reason = "the stored value begins with a brace or bracket, so it cannot be told apart from a credential document and is never copied"
			items = append(items, item)
			continue
		}
		if provider, dependent := providerAdds[key]; dependent {
			item.DependsOn = append(item.DependsOn, "provider:"+provider)
		}
		remoteEntry, matched := remote[key]
		if matched {
			switch {
			case remoteEntry.ActiveSource == "providers.toml":
				item = markPlanSkip(item, "the host resolves this instance from its own providers.toml")
			case strings.HasPrefix(remoteEntry.ActiveSource, "env:"):
				item = markPlanSkip(item, "the host resolves this instance from an environment variable")
			case remoteEntry.ActiveSource == "oauth" || remoteEntry.AuthScheme == registry.AuthOAuthOpenAICodex:
				item = markPlanSkip(item, "the host signs this instance in through its own OAuth flow")
			case remoteEntry.ActiveSource == "store" || remoteEntry.HasStoredFile:
				item = markPlanConflict(item, "the host already stores a credential for this instance")
			case remoteEntry.ActiveSource == "adc":
				item = markPlanConflict(item, "the host already resolves ambient ADC; storing this value needs overwrite")
			}
		} else if providerAdds[key] == "" {
			item = markPlanSkip(item, "the host has no instance for this credential and this plan does not provision one")
		}
		if kind == "credential-json" {
			// A credential document needs explicit opt-in whatever the host
			// holds: it carries long-lived private material.
			item.DefaultSelected = false
		}
		items = append(items, item)
	}

	for _, instance := range local.listing.Instances {
		if instance.Auth != registry.AuthOAuthOpenAICodex || !instance.HasStoredOAuth {
			continue
		}
		key := strings.ToLower(instance.Name)
		if seen[key] {
			continue
		}
		seen[key] = true
		item := planItem("cred:"+instance.Name, appwire.ProvisionCategoryCredentials, instance.Name, "oauth-codex", appwire.ProvisionPlanActionNeeded)
		item.InstanceName = instance.Name
		item.Reason = "Sign in on the host to provision this Codex instance"
		if provider, dependent := providerAdds[key]; dependent {
			item.DependsOn = append(item.DependsOn, "provider:"+provider)
		}
		items = append(items, item)
	}
	return items
}

// localCredential reads one store entry. A plan on a hub without a store has
// no entries at all, so the zero store answers nothing.
func localCredential(local planLocalState, name string) (string, bool) {
	if local.creds == nil {
		return "", false
	}
	return local.creds.Get(name)
}

// classifyCredentialValue names the store entry's shape and the plan action it
// starts from. The registry's own credential-JSON gate decides the document
// case, byte for byte the predicate the host's resolution runs; a trimmed
// brace/bracket prefix that fails the gate is still document-shaped and is
// never sent as a key.
func classifyCredentialValue(value string) (kind string, action appwire.ProvisionPlanAction) {
	trimmed := strings.TrimSpace(value)
	if registry.CheckCredentialJSON([]byte(trimmed)) == nil {
		return "credential-json", appwire.ProvisionPlanAdd
	}
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		return "unrecognized-json", appwire.ProvisionPlanSkip
	}
	return "api-key", appwire.ProvisionPlanAdd
}

// planPlugins compares the controller's marketplaces and installed plugins
// with the host's rows. A directory marketplace is referenced in place and
// cannot be provisioned remotely; its plugins inherit the skip.
func planPlugins(local planLocalState, inspect appwire.HostProvisionInspectResponse) []appwire.ProvisionPlanItem {
	if local.pluginsErr != nil {
		return nil
	}
	remoteMarketplaces := make(map[string]appwire.MarketplaceEntry, len(inspect.Marketplaces))
	for _, entry := range inspect.Marketplaces {
		remoteMarketplaces[entry.Name] = entry
	}
	remotePlugins := make(map[string]appwire.PluginEntry, len(inspect.Plugins))
	for _, entry := range inspect.Plugins {
		remotePlugins[strings.ToLower(entry.Plugin+"@"+entry.Marketplace)] = entry
	}

	var items []appwire.ProvisionPlanItem
	marketplaceAction := make(map[string]appwire.ProvisionPlanAction, len(local.marketplaces))
	for _, marketplace := range local.marketplaces {
		item := planItem("marketplace:"+marketplace.Name, appwire.ProvisionCategoryPlugins, marketplace.Name, "marketplace", appwire.ProvisionPlanAdd)
		if !portableMarketplaceKind(marketplace.Source.Kind) {
			item = markPlanSkip(item, "a locally referenced marketplace cannot be provisioned remotely")
		} else if existing, ok := remoteMarketplaces[marketplace.Name]; ok {
			if sameMarketplaceSource(marketplace.Source, existing.Source) {
				item.Action = appwire.ProvisionPlanUnchanged
				item.DefaultSelected = false
				item.CanSelect = false
			} else {
				item = markPlanConflict(item, "the host registers a different source under this marketplace name")
			}
		}
		marketplaceAction[marketplace.Name] = item.Action
		items = append(items, item)
	}

	for _, plugin := range local.plugins {
		id := "plugin:" + plugin.Plugin + "@" + plugin.Marketplace
		item := planItem(id, appwire.ProvisionCategoryPlugins, plugin.Plugin+"@"+plugin.Marketplace, "plugin", appwire.ProvisionPlanAdd)
		if action, known := marketplaceAction[plugin.Marketplace]; !known || action == appwire.ProvisionPlanSkip {
			item = markPlanSkip(item, "its marketplace is a local directory that cannot be provisioned remotely")
		} else if existing, ok := remotePlugins[strings.ToLower(plugin.Plugin+"@"+plugin.Marketplace)]; ok {
			if existing.Enabled == plugin.Enabled && existing.AutoUpgrade == plugin.AutoUpgrade {
				item.Action = appwire.ProvisionPlanUnchanged
				item.DefaultSelected = false
				item.CanSelect = false
			} else {
				item = markPlanConflict(item, "the host has this plugin installed with different settings")
			}
		} else if action == appwire.ProvisionPlanAdd {
			item.DependsOn = append(item.DependsOn, "marketplace:"+plugin.Marketplace)
		}
		items = append(items, item)
	}
	return items
}

// portableMarketplaceKind reports whether a marketplace source kind can be
// reconstructed on another host.
func portableMarketplaceKind(kind string) bool {
	switch kind {
	case "github", "url", "git-subdir":
		return true
	}
	return false
}

// sameMarketplaceSource compares two registrations with secret URL parts
// stripped, so a clone URL carrying credentials does not read as a difference
// while its credential-free identity does.
func sameMarketplaceSource(a, b appwire.MarketplaceSourceInput) bool {
	return a.Kind == b.Kind &&
		scrubMarketplacePart(a.Repo) == scrubMarketplacePart(b.Repo) &&
		scrubMarketplacePart(a.URL) == scrubMarketplacePart(b.URL) &&
		a.Path == b.Path && a.Ref == b.Ref && a.Sha == b.Sha
}

func scrubMarketplacePart(raw string) string {
	if strings.Contains(raw, "://") {
		return hostprovision.ScrubURL(raw)
	}
	return raw
}

// planAgentsDoc compares the controller's personal AGENTS.md with the host's
// digest. A host holding different instructions is a conflict, not an add.
func planAgentsDoc(local planLocalState, inspect appwire.HostProvisionInspectResponse) []appwire.ProvisionPlanItem {
	if local.agentsErr != nil || !local.agentsDoc.Exists || local.agentsDoc.Content == "" {
		return nil
	}
	localDigest := hostprovision.SHA256Hex([]byte(local.agentsDoc.Content))
	item := planItem("agents-doc", appwire.ProvisionCategoryAgentsDoc, "AGENTS.md", "", appwire.ProvisionPlanAdd)
	switch {
	case !inspect.AgentsDocExists:
	case inspect.AgentsDocSHA256 == localDigest:
		item.Action = appwire.ProvisionPlanUnchanged
		item.DefaultSelected = false
		item.CanSelect = false
	default:
		item = markPlanConflict(item, "the host holds a different AGENTS.md")
	}
	return []appwire.ProvisionPlanItem{item}
}

// planLaunchField is one portable launch.toml field. name is the TOML
// spelling the item ID uses; field is its name on appwire.LaunchConfigLayer.
type planLaunchField struct {
	name  string
	field string
}

// planLaunchFields is the portable allow-list: exactly the fields
// hostprovision.PortableLayerSubset carries.
var planLaunchFields = []planLaunchField{
	{"model", "Model"},
	{"fast_cheap_model", "FastCheapModel"},
	{"agent", "Agent"},
	{"reasoning_effort", "ReasoningEffort"},
	{"context_strategy", "ContextStrategy"},
	{"compact_at_percent", "CompactAtPercent"},
	{"openai_responses_continuation", "OpenAIResponsesContinuation"},
	{"provider_idle_timeout", "ProviderIdleTimeout"},
	{"sandbox", "Sandbox"},
	{"commit_provenance", "CommitProvenance"},
	{"sandbox_net", "SandboxNet"},
	{"max_rounds", "MaxRounds"},
	{"max_subagent_depth", "MaxSubagentDepth"},
	{"max_concurrent_delegate_turns", "MaxConcurrentDelegateTurns"},
	{"max_retained_terminal", "MaxRetainedTerminal"},
	{"non_interactive", "NonInteractive"},
	{"memory_enabled", "MemoryEnabled"},
	{"app_replay_size", "AppReplaySize"},
	{"model_fallbacks", "ModelFallbacks"},
	{"env", "Env"},
	{"verbose", "Verbose"},
	{"api_log", "APILog"},
	{"export_atif_provider_handles", "ExportATIFProviderHandles"},
	{"system_prompt_mode", "SystemPromptMode"},
	{"system_prompt_text", "SystemPromptText"},
	{"system_prompt_append_mode", "SystemPromptAppendMode"},
	{"system_prompt_append_text", "SystemPromptAppendText"},
}

// planLaunchNonPortable names the host-local launch.toml fields the plan
// reports as skips whenever they are set locally.
var planLaunchNonPortable = []struct {
	name string
	set  func(launchconfig.Layer) bool
}{
	{"skills_dirs", func(l launchconfig.Layer) bool { return len(l.SkillsDirs) > 0 }},
	{"plugin_dirs", func(l launchconfig.Layer) bool { return len(l.PluginDirs) > 0 }},
	{"mcp_configs", func(l launchconfig.Layer) bool { return len(l.MCPConfigs) > 0 }},
	{"system_prompt_file", func(l launchconfig.Layer) bool {
		return l.SystemPromptFile != "" || l.SystemPromptMode == "file"
	}},
	{"system_prompt_append_file", func(l launchconfig.Layer) bool {
		return l.SystemPromptAppendFile != "" || l.SystemPromptAppendMode == "file"
	}},
	{"system_prompt_append", func(l launchconfig.Layer) bool { return len(l.SystemPromptAppend) > 0 }},
	{"trace_file", func(l launchconfig.Layer) bool { return l.TraceFile != "" }},
	{"cpu_profile", func(l launchconfig.Layer) bool { return l.CPUProfile != "" }},
	{"export_atif_path", func(l launchconfig.Layer) bool { return l.ExportATIFPath != "" }},
}

// planLaunchDefaults compares the controller's portable global launch fields
// with the host's layer, one item per field. Path lists and file-valued prompt
// fields are reported as skips: they describe this machine.
func planLaunchDefaults(local planLocalState, inspect appwire.HostProvisionInspectResponse) []appwire.ProvisionPlanItem {
	if local.launchErr != nil {
		return nil
	}
	portable := launchconfig.ToWire(hostprovision.PortableLayerSubset(local.launch))
	var remote appwire.LaunchConfigLayer
	if inspect.LaunchGlobal != nil {
		remote = *inspect.LaunchGlobal
	}
	var items []appwire.ProvisionPlanItem
	for _, field := range planLaunchFields {
		localValue := launchFieldValue(portable, field.field)
		if !launchValueSet(localValue) {
			continue
		}
		item := planItem("launch:"+field.name, appwire.ProvisionCategoryLaunchDefaults, field.name, "", appwire.ProvisionPlanAdd)
		remoteValue := launchFieldValue(remote, field.field)
		if field.name == "env" {
			item = planLaunchEnv(item, localValue.(map[string]string), remoteValue.(map[string]string))
		} else if launchValueSet(remoteValue) {
			if reflect.DeepEqual(localValue, remoteValue) {
				item.Action = appwire.ProvisionPlanUnchanged
				item.DefaultSelected = false
				item.CanSelect = false
			} else {
				item = markPlanConflict(item, "the host already sets a different value for this field")
			}
		}
		items = append(items, item)
	}
	for _, field := range planLaunchNonPortable {
		if !field.set(local.launch) {
			continue
		}
		item := planItem("launch:"+field.name, appwire.ProvisionCategoryLaunchDefaults, field.name, "", appwire.ProvisionPlanSkip)
		items = append(items, markPlanSkip(item, "host-local path fields stay on this controller"))
	}
	return items
}

// planLaunchEnv merges the portable env overlay key by key: keys the host does
// not set are additions, an equal map is unchanged, and a differing value for
// a key both set is a conflict.
func planLaunchEnv(item appwire.ProvisionPlanItem, local, remote map[string]string) appwire.ProvisionPlanItem {
	allEqual, mergeable := true, true
	for key, value := range local {
		remoteValue, ok := remote[key]
		if !ok {
			allEqual = false
			continue
		}
		if remoteValue != value {
			allEqual, mergeable = false, false
		}
	}
	switch {
	case allEqual:
		item.Action = appwire.ProvisionPlanUnchanged
		item.DefaultSelected = false
		item.CanSelect = false
	case mergeable:
	default:
		item = markPlanConflict(item, "the host already sets a different value for this environment key")
	}
	return item
}

// launchFieldValue reads one appwire.LaunchConfigLayer field by its Go name.
// The lookup is reflective, so a renamed or removed field is a runtime panic
// rather than a compile error: TestProvisionPlan_LaunchFieldsMatchPortableLayerSubset
// pins every name in planLaunchFields against the struct and against
// hostprovision.PortableLayerSubset.
func launchFieldValue(layer appwire.LaunchConfigLayer, field string) any {
	return reflect.ValueOf(layer).FieldByName(field).Interface()
}

// launchValueSet reports whether a launch field carries a value. Pointer
// scalars are set when non-nil, strings when non-empty, and collections when
// non-empty.
func launchValueSet(value any) bool {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed) != ""
	case *int:
		return typed != nil
	case *bool:
		return typed != nil
	case *[]string:
		return typed != nil && len(*typed) > 0
	case []string:
		return len(typed) > 0
	case map[string]string:
		return len(typed) > 0
	}
	return false
}

// planUserFiles compares the controller's global mcp.json servers, user
// skills, and user commands with the host's digests. The host's answer says
// whether its user config root is usable at all; when it is not, every item is
// an unselectable skip naming that.
func planUserFiles(local planLocalState, inspect appwire.HostProvisionInspectResponse) []appwire.ProvisionPlanItem {
	remoteMCP := make(map[string]string, len(inspect.MCPServers))
	for _, entry := range inspect.MCPServers {
		remoteMCP[entry.Name] = entry.SHA256
	}
	remoteSkills := make(map[string]string, len(inspect.Skills))
	for _, entry := range inspect.Skills {
		remoteSkills[entry.Name] = entry.SHA256
	}
	remoteCommands := make(map[string]string, len(inspect.Commands))
	for _, entry := range inspect.Commands {
		remoteCommands[entry.Name] = entry.SHA256
	}
	unavailable := ""
	if !inspect.ConfigRootAvailable {
		unavailable = "the host's user config root is unavailable"
	}

	var items []appwire.ProvisionPlanItem
	for _, name := range sortedPlanKeys(local.mcpServers) {
		item := planItem("mcp:"+name, appwire.ProvisionCategoryUserFiles, name, "mcp", appwire.ProvisionPlanAdd)
		item.Advisory = mcpServerAdvisory(local.mcpServers[name])
		switch {
		case unavailable != "":
			item = markPlanSkip(item, unavailable)
		default:
			digest, err := hostprovision.MCPServerWireDigest(local.mcpServers[name])
			switch {
			case err != nil:
				item = markPlanSkip(item, err.Error())
			case remoteMCP[name] == digest:
				item.Action = appwire.ProvisionPlanUnchanged
				item.DefaultSelected = false
				item.CanSelect = false
			case remoteMCP[name] != "":
				item = markPlanConflict(item, "the host defines a different server under this name")
			}
		}
		items = append(items, item)
	}
	for _, skill := range local.skills {
		item := planItem("skill:"+skill.Name, appwire.ProvisionCategoryUserFiles, skill.Name, "skill", appwire.ProvisionPlanAdd)
		switch {
		case unavailable != "":
			item = markPlanSkip(item, unavailable)
		case remoteSkills[skill.Name] == skill.SHA256:
			item.Action = appwire.ProvisionPlanUnchanged
			item.DefaultSelected = false
			item.CanSelect = false
		case remoteSkills[skill.Name] != "":
			item = markPlanConflict(item, "the host defines a different skill under this name")
		}
		items = append(items, item)
	}
	for _, command := range local.commands {
		item := planItem("command:"+command.Name, appwire.ProvisionCategoryUserFiles, command.Name, "command", appwire.ProvisionPlanAdd)
		switch {
		case unavailable != "":
			item = markPlanSkip(item, unavailable)
		case remoteCommands[command.Name] == command.SHA256:
			item.Action = appwire.ProvisionPlanUnchanged
			item.DefaultSelected = false
			item.CanSelect = false
		case remoteCommands[command.Name] != "":
			item = markPlanConflict(item, "the host defines a different command under this name")
		}
		items = append(items, item)
	}
	return items
}

// mcpServerAdvisory warns about a stdio server entry without echoing its
// command line, whose arguments can carry credentials.
func mcpServerAdvisory(raw json.RawMessage) string {
	var entry struct {
		Command string `json:"command"`
	}
	if json.Unmarshal(raw, &entry) == nil && strings.TrimSpace(entry.Command) != "" {
		return "Runs a local command on the remote host; ensure it is installed there."
	}
	return ""
}

// planCategoryOrder fixes the bundle's dependency order, so the items sort the
// same way the run executes them.
var planCategoryOrder = map[appwire.ProvisionCategory]int{
	appwire.ProvisionCategoryProviders:      0,
	appwire.ProvisionCategoryCredentials:    1,
	appwire.ProvisionCategoryPlugins:        2,
	appwire.ProvisionCategoryAgentsDoc:      3,
	appwire.ProvisionCategoryLaunchDefaults: 4,
	appwire.ProvisionCategoryUserFiles:      5,
}

// sortPlanItems orders the plan deterministically: by the bundle's category
// order, then by item ID.
func sortPlanItems(items []appwire.ProvisionPlanItem) {
	slices.SortFunc(items, func(a, b appwire.ProvisionPlanItem) int {
		if order := planCategoryOrder[a.Category] - planCategoryOrder[b.Category]; order != 0 {
			return order
		}
		return strings.Compare(a.ID, b.ID)
	})
}

// sortedPlanKeys returns a map's string keys in sorted order.
func sortedPlanKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
