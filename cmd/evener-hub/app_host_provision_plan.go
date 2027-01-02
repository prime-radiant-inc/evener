package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostprovision"
	"primeradiant.com/evener/cmd/evener-hub/internal/hosts"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/internal/launchconfig"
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
	admin     *hosts.AdminController
	instances *hubInstancesController
	plugins   *hubPluginsController
	agentsDoc *agentsDocStore
	creds     *credentials.Store
	credsErr  error
	// configRoot is where the controller's launch.toml, AGENTS.md, mcp.json,
	// skills, and commands live.
	configRoot string
	userRoot   string
}

// registerHostProvisionHandlers installs the controller-local provisioning
// verbs. They act on this controller's own config and channels, so they are
// registered through the same origin guard the rest of the host surface uses
// (hostManageHandler) and are refused to a remote origin.
func registerHostProvisionHandlers(server *appserver.Server, provisioner *hubHostProvisioner) {
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerHostProvisionPlan, hostManageHandler(provisioner.Plan))
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerHostProvisionRun, hostManageHandler(provisioner.Run))
}

// Plan computes the selectable dry run for one host. An unknown name is a
// params refusal; a configured host that is not attached answers with its live
// identity and no items, without dialing. An attached host that serves the
// provisioning bundle is inventoried through evener/host/provision/inspect; a
// host that predates it (the handshake omits HostProvisionV1, or the method
// answers CodeMethodNotFound) returns RemoteSupportsBundle=false, an upgrade
// warning, and an empty item list without running legacy reads.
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
	remote, err := p.admin.RemoteSourceFor(entry.Name)
	if err != nil {
		return appwire.HostProvisionPlanResponse{}, err
	}
	resp.Attached = true
	upgradeWarning := fmt.Sprintf(
		"host %q runs an older hub build that does not serve %s; deploy the latest build to upgrade it before provisioning",
		entry.Name, appwire.MethodEvenerHostProvisionInspect)
	// The handshake seam is the same optional one the attach handler reads.
	// When it is wired it answers for the attached generation, so a host that
	// does not serve the provisioning bundle is never sent a method it would
	// refuse.
	if p.hosts.cfg.handshake != nil {
		if handshake, ok := p.hosts.cfg.handshake(entry.Name, client); ok {
			resp.RemoteHubVersion = handshake.ServerInfo.Version
			if !handshake.Features.HostProvisionV1 {
				resp.RemoteSupportsBundle = false
				resp.Warnings = append(resp.Warnings, upgradeWarning)
				return resp, nil
			}
		}
	}
	// The local half reads concurrently with the remote inspection.
	var (
		local         planLocalState
		localWarnings []string
		localRead     sync.WaitGroup
	)
	localRead.Go(func() {
		local, localWarnings = p.collectLocal(ctx)
	})
	defer localRead.Wait()
	inventory, inspectErr := p.inspectRemote(ctx, remote)
	switch {
	case inspectErr == nil:
		resp.Warnings = append(resp.Warnings, inventory.Warnings...)
	case isMethodNotFound(inspectErr):
		resp.RemoteSupportsBundle = false
		resp.Warnings = append(resp.Warnings, upgradeWarning)
		return resp, nil
	default:
		return appwire.HostProvisionPlanResponse{}, inspectErr
	}

	localRead.Wait()
	resp.Warnings = append(resp.Warnings, localWarnings...)
	p.supplementBundleInventory(ctx, remote, local, &inventory, &resp.Warnings)
	resp.Items = planItems(local, inventory)
	sortPlanItems(resp.Items)
	return resp, nil
}

// planInventory is the host bundle inventory plus supplementary read failures.
type planInventory struct {
	appwire.HostProvisionInspectResponse
	// systemPromptErr and appendPromptModeErr are supplementary prompt-mode read
	// failures, each scoped to the prompt rows its ambiguous mode left
	// unmatchable.
	systemPromptErr, appendPromptModeErr string
	// unmatchedCredErr is why the supplementary instance listing failed, so a
	// credential the bundle inventory never matched cannot claim the host lacks
	// the instance that would resolve it.
	unmatchedCredErr string
}

// categoryWarning returns the bundle inspector's warning for prefix (such as
// "marketplaces:" or "mcp.json:"), or "" when that category was read cleanly.
func (inv planInventory) categoryWarning(prefix string) string {
	for _, warning := range inv.Warnings {
		if strings.HasPrefix(warning, prefix) {
			return warning
		}
	}
	return ""
}

// inspectRemote reads the host's secret-free inventory over the attach bridge.
func (p *hubHostProvisioner) inspectRemote(ctx context.Context, remote *appsource.RemoteHubSource) (planInventory, error) {
	var inspected appwire.HostProvisionInspectResponse
	if err := p.remoteRead(ctx, remote, appwire.MethodEvenerHostProvisionInspect, appwire.EmptyParams{}, &inspected); err != nil {
		return planInventory{}, err
	}
	return planInventory{HostProvisionInspectResponse: inspected}, nil
}

// supplementBundleInventory fills what an older HostProvisionV1 inspect omits:
// prompt modes and addressable implicit providers. Each read fails soft, and
// neither is sent when its gap is absent.
func (p *hubHostProvisioner) supplementBundleInventory(
	ctx context.Context,
	remote *appsource.RemoteHubSource,
	local planLocalState,
	inventory *planInventory,
	warnings *[]string,
) {
	launch := inventory.LaunchGlobal != nil &&
		inventory.categoryWarning("launch.toml:") == "" &&
		((local.launch.SystemPromptMode == "inline" && inventory.LaunchGlobal.SystemPromptMode == "") ||
			(local.launch.SystemPromptAppendMode == "inline" && inventory.LaunchGlobal.SystemPromptAppendMode == ""))
	auth := supplementaryAuthNeeded(local, inventory)
	if !launch && !auth {
		return
	}
	var wg sync.WaitGroup
	var launchErr, authErr error
	if launch {
		wg.Go(func() { launchErr = p.supplementLaunchModes(ctx, remote, local, inventory) })
	}
	if auth {
		wg.Go(func() { authErr = p.supplementAuthSummaries(ctx, remote, inventory) })
	}
	wg.Wait()
	// The warnings are assembled in a fixed order after the reads join, so the
	// concurrent fan-out cannot reorder the plan's reasons.
	if launchErr != nil {
		*warnings = append(*warnings, fmt.Sprintf("launch prompt mode: %v", launchErr))
	}
	if authErr != nil {
		*warnings = append(*warnings, fmt.Sprintf("instance list: %v", authErr))
	}
}

// supplementaryAuthNeeded reports whether the controller holds a credential or
// signed-in Codex instance the bundle inventory never matched: an older
// inspector could have omitted the implicit provider that resolves it.
func supplementaryAuthNeeded(local planLocalState, inventory *planInventory) bool {
	known := make(map[string]bool, len(inventory.Auth))
	for _, entry := range inventory.Auth {
		known[strings.ToLower(strings.TrimSpace(entry.Instance))] = true
	}
	// An authored provider only resolves a credential once the plan can add
	// it. A host that refuses providers.toml writes can add none of them, so
	// its inventory's own answer is the only one that can satisfy the
	// credential; the supplementary list is what discovers the implicit
	// instance the older inspector omitted.
	if local.layer != nil && !inventory.ProvidersWritesRefused {
		for name := range local.layer.Providers {
			known[strings.ToLower(name)] = true
		}
	}
	if local.creds != nil {
		for _, name := range local.creds.Names() {
			if known[strings.ToLower(strings.TrimSpace(name))] {
				continue
			}
			if value, ok := local.creds.Get(name); ok && hosts.ClassifyStoredCredential(value) != hosts.CredKindUnrecognized {
				return true
			}
		}
	}
	for _, instance := range local.listing.Instances {
		if instance.Auth == registry.AuthOAuthOpenAICodex && instance.HasStoredOAuth &&
			!known[strings.ToLower(strings.TrimSpace(instance.Name))] {
			return true
		}
	}
	return false
}

// supplementLaunchModes copies only the closed prompt mode enums an older
// inspector omitted; the host's paths and prompt text never leave it.
func (p *hubHostProvisioner) supplementLaunchModes(
	ctx context.Context,
	remote *appsource.RemoteHubSource,
	local planLocalState,
	inventory *planInventory,
) error {
	var layer appwire.LaunchConfigLayer
	if err := p.remoteRead(ctx, remote, appwire.MethodEvenerLaunchGetLayer,
		appwire.LaunchConfigGetLayerParams{CWD: "/", Layer: "global"}, &layer); err != nil {
		reason := fmt.Sprintf("the host's prompt mode could not be read: %v", err)
		if local.launch.SystemPromptMode == "inline" && inventory.LaunchGlobal.SystemPromptMode == "" {
			inventory.systemPromptErr = reason
		}
		if local.launch.SystemPromptAppendMode == "inline" && inventory.LaunchGlobal.SystemPromptAppendMode == "" {
			inventory.appendPromptModeErr = reason
		}
		return err
	}
	if inventory.LaunchGlobal.SystemPromptMode == "" {
		inventory.LaunchGlobal.SystemPromptMode = layer.SystemPromptMode
	}
	appendMode := layer.SystemPromptAppendMode
	if appendMode == "" && len(layer.SystemPromptAppend) > 0 {
		// A legacy append list resolves to the file mode the launch merge
		// applies; its paths stay on the host.
		appendMode = "file"
	}
	if inventory.LaunchGlobal.SystemPromptAppendMode == "" {
		inventory.LaunchGlobal.SystemPromptAppendMode = appendMode
	}
	return nil
}

// supplementAuthSummaries appends the instance summaries an older inspector
// omitted, keeping every entry it already reported.
func (p *hubHostProvisioner) supplementAuthSummaries(
	ctx context.Context,
	remote *appsource.RemoteHubSource,
	inventory *planInventory,
) error {
	var listing appwire.InstanceListResponse
	if err := p.remoteRead(ctx, remote, appwire.MethodEvenerInstanceList, appwire.EmptyParams{}, &listing); err != nil {
		inventory.unmatchedCredErr = fmt.Sprintf("the host's instance list could not be read: %v", err)
		return err
	}
	known := make(map[string]bool, len(inventory.Auth))
	for _, entry := range inventory.Auth {
		known[strings.ToLower(strings.TrimSpace(entry.Instance))] = true
	}
	for _, summary := range provisionAuthSummaries(listing) {
		if key := strings.ToLower(strings.TrimSpace(summary.Instance)); !known[key] {
			known[key] = true
			inventory.Auth = append(inventory.Auth, summary)
		}
	}
	return nil
}

// remoteRead sends one read RPC through the shared per-host dispatch seam and
// decodes its result into out.
func (p *hubHostProvisioner) remoteRead(ctx context.Context, remote *appsource.RemoteHubSource, method string, params any, out any) error {
	return p.remoteRPC(ctx, remote, method, params, out, false)
}

// remoteMutation sends one host-changing RPC. It uses AdminMutationCall so a
// response lost after dispatch is reported as an unknown outcome rather than a
// safe retry that would apply the change twice.
func (p *hubHostProvisioner) remoteMutation(ctx context.Context, remote *appsource.RemoteHubSource, method string, params any, out any) error {
	return p.remoteRPC(ctx, remote, method, params, out, true)
}

// remoteRPC sends one RPC through the shared per-host dispatch seam and decodes
// its result into out.
func (p *hubHostProvisioner) remoteRPC(ctx context.Context, remote *appsource.RemoteHubSource, method string, params any, out any, mutate bool) error {
	rawParams, err := json.Marshal(params)
	if err != nil {
		return appwire.InternalError(fmt.Sprintf("encode %s params: %v", method, err))
	}
	var raw json.RawMessage
	call := remote.AdminCall
	if mutate {
		call = remote.AdminMutationCall
	}
	if err := call(ctx, method, rawParams, &raw); err != nil {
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

// scrubMarketplaceRows copies marketplace rows with clone-URL credentials
// stripped, so a registration's secret-bearing URL never reaches a comparison
// or a response.
func scrubMarketplaceRows(entries []appwire.MarketplaceEntry) []appwire.MarketplaceEntry {
	if entries == nil {
		return nil
	}
	out := make([]appwire.MarketplaceEntry, 0, len(entries))
	for _, entry := range entries {
		entry.Source.URL = scrubMarketplacePart(entry.Source.URL)
		entry.Source.Repo = scrubMarketplacePart(entry.Source.Repo)
		out = append(out, entry)
	}
	return out
}

func scrubMarketplacePart(raw string) string {
	if strings.Contains(raw, "://") {
		return hostprovision.ScrubURL(raw)
	}
	return raw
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

	creds *credentials.Store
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
	} else if p.credsErr != nil {
		warnings = append(warnings, fmt.Sprintf("credentials.toml: %v", p.credsErr))
	}
	state.userRoot, state.userRootErr = resolveUserFilesRootFor(p.userRoot, p.configRoot)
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
// order.
func planItems(local planLocalState, inspect planInventory) []appwire.ProvisionPlanItem {
	providerItems, providerAdds, providerConflicts := planProviders(local, inspect)
	userFileItems := planUserFiles(local, inspect)
	// An attached plan always carries an items array, even when it holds
	// nothing: the wire shape is not allowed to encode "no items" as null.
	items := make([]appwire.ProvisionPlanItem, 0, len(providerItems)+len(userFileItems))
	items = append(items, providerItems...)
	items = append(items, planCredentials(local, inspect, providerAdds, providerConflicts)...)
	items = append(items, planPlugins(local, inspect)...)
	items = append(items, planAgentsDoc(local, inspect)...)
	items = append(items, planLaunchDefaults(local, inspect)...)
	items = append(items, userFileItems...)
	return items
}
