package hub

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostprovision"
	"primeradiant.com/evener/cmd/evener-hub/internal/launchconfig"
	"primeradiant.com/evener/llm/registry"
)

// legacyInventory synthesizes the host inventory a plan needs from the read
// RPCs an evener-appwire-v7 hub serves; the five independent reads run
// concurrently. Each piece fails soft: an unread category's items become skips,
// its reason travels in the plan's warnings, and it is never reported as an add
// or as "no instance on the host".
func (p *hubHostProvisioner) legacyInventory(ctx context.Context, remote *appsource.RemoteHubSource) (planInventory, []string) {
	var (
		listing      appwire.InstanceListResponse
		marketplaces appwire.MarketplaceListResponse
		plugins      appwire.PluginListResponse
		doc          appwire.AgentsDocResponse
		layer        appwire.LaunchConfigLayer

		listErr, marketplacesErr, pluginsErr, docErr, layerErr error
	)
	var wg sync.WaitGroup
	wg.Go(func() {
		listErr = p.remoteRead(ctx, remote, appwire.MethodEvenerInstanceList, appwire.EmptyParams{}, &listing)
	})
	wg.Go(func() {
		marketplacesErr = p.remoteRead(ctx, remote, appwire.MethodEvenerMarketplaceList, appwire.EmptyParams{}, &marketplaces)
	})
	wg.Go(func() {
		pluginsErr = p.remoteRead(ctx, remote, appwire.MethodEvenerPluginList, appwire.EmptyParams{}, &plugins)
	})
	wg.Go(func() {
		docErr = p.remoteRead(ctx, remote, appwire.MethodEvenerSettingsAgentsDocGet, appwire.EmptyParams{}, &doc)
	})
	wg.Go(func() {
		layerErr = p.remoteRead(ctx, remote, appwire.MethodEvenerLaunchGetLayer, appwire.LaunchConfigGetLayerParams{CWD: "/", Layer: "global"}, &layer)
	})
	wg.Wait()

	inventory := planInventory{readErrors: make(map[appwire.ProvisionCategory]string, 4)}
	// The warnings are assembled in a fixed order after the reads join, so the
	// concurrent fan-out cannot reorder the plan's reasons.
	var warnings []string
	if listErr != nil {
		warnings = append(warnings, fmt.Sprintf("instance list: %v", listErr))
		inventory.readErrors[appwire.ProvisionCategoryCredentials] = fmt.Sprintf("the host's instance list could not be read: %v", listErr)
	} else {
		inventory.ProvidersWritesRefused = listing.WritesRefused
		inventory.ProvidersDiagnostics = listing.Diagnostics
		inventory.Auth = provisionAuthSummaries(listing)
	}
	if marketplacesErr != nil {
		warnings = append(warnings, fmt.Sprintf("marketplaces: %v", marketplacesErr))
		inventory.marketplacesErr = fmt.Sprintf("the host's marketplace list could not be read: %v", marketplacesErr)
	} else {
		inventory.Marketplaces = scrubMarketplaceRows(marketplaces.Marketplaces)
	}
	if pluginsErr != nil {
		warnings = append(warnings, fmt.Sprintf("plugins: %v", pluginsErr))
		inventory.readErrors[appwire.ProvisionCategoryPlugins] = fmt.Sprintf("the host's plugin list could not be read: %v", pluginsErr)
	} else {
		inventory.Plugins = plugins.Plugins
	}
	if docErr != nil {
		warnings = append(warnings, fmt.Sprintf("AGENTS.md: %v", docErr))
		inventory.readErrors[appwire.ProvisionCategoryAgentsDoc] = fmt.Sprintf("the host's AGENTS.md could not be read: %v", docErr)
	} else {
		// Only the digest is kept: the plan never carries the document.
		inventory.AgentsDocExists = doc.Exists
		if doc.Exists {
			inventory.AgentsDocSHA256 = hostprovision.SHA256Hex([]byte(doc.Content))
		}
	}
	if layerErr != nil {
		warnings = append(warnings, fmt.Sprintf("launch.toml: %v", layerErr))
		inventory.readErrors[appwire.ProvisionCategoryLaunchDefaults] = fmt.Sprintf("the host's launch.toml could not be read: %v", layerErr)
	} else {
		// Only the portable subset crosses back: the host's own paths, proxy
		// routes, and secret-bearing env values describe that machine.
		portable := launchconfig.ToWire(hostprovision.PortableLayerSubset(launchconfig.FromWire(layer)))
		inventory.LaunchGlobal = &portable
	}
	return inventory, warnings
}

// provisionAuthSummaries converts an instance listing into the credential
// summaries a plan and the bundle inventory compare against. Every listed
// instance is one, and so is every implicit provider the listing advertises:
// the host resolves that provider id without an authored entry, which is the
// same fallback the credential push matches on
// (ProviderDescriptor.Implicit). An explicit instance row wins over the
// provider descriptor for the same id.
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
