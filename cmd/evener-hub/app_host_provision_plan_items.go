package hub

import (
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostprovision"
	"primeradiant.com/evener/cmd/evener-hub/internal/launchconfig"
	"primeradiant.com/evener/llm/registry"
)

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
		items[i] = markPlanRequiresUpgrade(items[i], provisionUpgradeReason)
	}
	return items
}

// provisionUpgradeReason is the default requires-upgrade reason: the attached
// host predates the provisioning bundle.
const provisionUpgradeReason = "the remote hub does not serve the host provisioning bundle; upgrade it to provision this item"

// markPlanRequiresUpgrade turns an item into an unselectable requires-upgrade
// row: the attached host predates the provisioning bundle, so the category
// this item belongs to cannot be provisioned on it.
func markPlanRequiresUpgrade(item appwire.ProvisionPlanItem, reason string) appwire.ProvisionPlanItem {
	item.Action = appwire.ProvisionPlanRequiresUpgrade
	item.DefaultSelected = false
	item.CanSelect = false
	item.CanOverwrite = false
	item.DefaultOverwrite = false
	item.Reason = reason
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

// markPlanUnchanged turns an item into an already-satisfied row.
func markPlanUnchanged(item appwire.ProvisionPlanItem) appwire.ProvisionPlanItem {
	item.Action = appwire.ProvisionPlanUnchanged
	item.DefaultSelected, item.CanSelect = false, false
	return item
}

// localProviderLoadErrors maps case-folded provider names whose controller
// providers.toml entry failed to load to their LoadError.
func localProviderLoadErrors(listing appwire.InstanceListResponse) map[string]string {
	broken := map[string]string{}
	for _, entry := range listing.Instances {
		if reason := strings.TrimSpace(entry.LoadError); reason != "" {
			broken[strings.ToLower(strings.TrimSpace(entry.Name))] = reason
		}
	}
	return broken
}

// planRedactedWireConflict explains why a matching wire digest is not proof
// the entries are equal: the digest omits credential and secret URL values.
const planRedactedWireConflict = "non-secret fields match, but omitted credential or URL values could differ; enable overwrite to replace"

// planProviders compares the controller's authored providers.toml entries with
// the host's digests, returning the items plus case-folded maps of authored
// providers the plan would add and those it sees as a conflict.
func planProviders(local planLocalState, inspect planInventory) ([]appwire.ProvisionPlanItem, map[string]string, map[string]string) {
	if local.readErr != nil || !local.userLayer || local.layer == nil {
		return nil, nil, nil
	}
	loadErrors := localProviderLoadErrors(local.listing)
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
	conflicts := make(map[string]string, len(local.layer.Providers))
	for _, name := range slices.Sorted(maps.Keys(local.layer.Providers)) {
		provider := local.layer.Providers[name]
		hostDigest := remote[strings.ToLower(name)]
		loadErr := loadErrors[strings.ToLower(strings.TrimSpace(name))]
		item := planItem("provider:"+name, appwire.ProvisionCategoryProviders, name, "", appwire.ProvisionPlanAdd)
		item.Advisory = providerAdvisory(provider)
		switch {
		case loadErr != "":
			item = markPlanSkip(item, loadErr)
		case refusal != "":
			item = markPlanSkip(item, refusal)
		case hostDigest.SHA256 != "":
			digest, err := hostprovision.ProviderDigest(name, provider)
			switch {
			case err != nil:
				item = markPlanSkip(item, err.Error())
			case digest == hostDigest.SHA256:
				redacted, redactedErr := hostprovision.ProviderDigestRedacted(name, provider)
				switch {
				case redactedErr != nil:
					item = markPlanSkip(item, redactedErr.Error())
				case redacted || hostDigest.HasAuthoredCredential:
					item = markPlanConflict(item, planRedactedWireConflict)
				default:
					item = markPlanUnchanged(item)
				}
			default:
				item = markPlanConflict(item, "the host already defines a different entry for this provider")
			}
		case activeImplicitRemoteProvider(inspect.Auth, name):
			item = markPlanConflict(item, "the host already resolves this instance from an active implicit source")
		default:
			adds[strings.ToLower(name)] = name
		}
		if item.Action == appwire.ProvisionPlanConflict {
			conflicts[strings.ToLower(name)] = name
		}
		items = append(items, item)
	}

	if local.layer.Default != "" {
		item := planItem("provider-default", appwire.ProvisionCategoryProviders, "default", "", appwire.ProvisionPlanAdd)
		switch {
		case refusal != "":
			item = markPlanSkip(item, refusal)
		case inspect.ProvidersDefault == local.layer.Default:
			item = markPlanUnchanged(item)
		case inspect.ProvidersDefault != "":
			item = markPlanConflict(item, "the host already sets a different default provider")
		}
		// A default naming a provider this plan adds cannot be applied
		// without that provider: the target's reload would reject a default
		// it cannot resolve and roll back the selected adds.
		if refusal == "" && item.Action != appwire.ProvisionPlanUnchanged {
			if providerName, willAdd := adds[strings.ToLower(strings.TrimSpace(local.layer.Default))]; willAdd {
				item.DependsOn = append(item.DependsOn, "provider:"+providerName)
			}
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
				redacted, redactedErr := hostprovision.TopGlobsDigestRedacted(local.layer.TopGlobs)
				switch {
				case redactedErr != nil:
					item = markPlanSkip(item, redactedErr.Error())
				case redacted:
					item = markPlanConflict(item, planRedactedWireConflict)
				default:
					item = markPlanUnchanged(item)
				}
			case inspect.ProviderGlobsSHA256 != "":
				item = markPlanConflict(item, "the host already defines different top-level model globs")
			}
		}
		items = append(items, item)
	}
	return items, adds, conflicts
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
		// "none" is a materialized keyless instance, which the authored entry
		// would shadow. An empty source is a provider the listing advertises
		// without resolving it (Setup == nil): nothing is live there yet.
		if entry.ActiveSource == "none" {
			switch entry.AuthScheme {
			case registry.AuthNone, registry.AuthOptionalBearer:
				return true
			}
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
	if configValueIsExpression(provider.APIKey) {
		return true
	}
	for _, name := range provider.APIKeyEnv {
		if strings.TrimSpace(name) != "" {
			return true
		}
	}
	for _, value := range provider.CredentialHeaders {
		if configValueIsExpression(value) {
			return true
		}
	}
	return false
}

// configValueIsExpression reports whether value carries a $VAR reference or a
// $(command) expression: ScanConfigValue strips both from the literal half and
// rewrites only the $$ escape.
func configValueIsExpression(value string) bool {
	_, literal, err := registry.ScanConfigValue(value)
	return err == nil && literal != strings.ReplaceAll(value, "$$", "$")
}

// planCredentials joins the controller's credential store to the host's
// instance summaries. The store holds three shapes: API keys, Google
// credential documents, and values shaped like a JSON document the registry
// will not accept as either. Only the first two can be pushed; the third is
// unselectable. A Codex instance the controller signed in locally is
// action-needed, because an OAuth login cannot be copied; an unread instance
// list leaves every credential row an unselectable skip.
//
// A credential never travels to a destination the host resolved itself.
func planCredentials(local planLocalState, inspect planInventory, providerAdds, providerConflicts map[string]string) []appwire.ProvisionPlanItem {
	remote := make(map[string]appwire.ProvisionAuthSummary, len(inspect.Auth))
	for _, entry := range inspect.Auth {
		remote[strings.ToLower(strings.TrimSpace(entry.Instance))] = entry
	}
	remoteAuthored := make(map[string]bool, len(inspect.Providers))
	for _, digest := range inspect.Providers {
		remoteAuthored[strings.ToLower(strings.TrimSpace(digest.Name))] = true
	}
	var localAuthored map[string]bool
	if local.layer != nil {
		localAuthored = make(map[string]bool, len(local.layer.Providers))
		for name := range local.layer.Providers {
			localAuthored[strings.ToLower(strings.TrimSpace(name))] = true
		}
	}
	var names []string
	if local.creds != nil {
		names = local.creds.Names()
	}
	seen := make(map[string]bool, len(names))
	var items []appwire.ProvisionPlanItem
	readFailure := inspect.readErrors[appwire.ProvisionCategoryCredentials]
	unmatchedFailure := inspect.unmatchedCredErr
	for _, name := range names {
		key := strings.ToLower(name)
		seen[key] = true
		value, ok := localCredential(local, name)
		if !ok {
			item := planItem("cred:"+name, appwire.ProvisionCategoryCredentials, name, "", appwire.ProvisionPlanSkip)
			items = append(items, markPlanSkip(item, "the local key was cleared before it could be planned"))
			continue
		}
		kind := classifyStoredCredential(value)
		action := appwire.ProvisionPlanAdd
		if kind == credKindUnrecognized {
			action = appwire.ProvisionPlanSkip
		}
		item := planItem("cred:"+name, appwire.ProvisionCategoryCredentials, name, string(kind), action)
		if action == appwire.ProvisionPlanSkip {
			item = markPlanSkip(item, "the stored value begins with a brace or bracket, so it cannot be told apart from a credential document and is never copied")
			items = append(items, item)
			continue
		}
		if readFailure != "" {
			item = markPlanSkip(item, readFailure)
			items = append(items, item)
			continue
		}
		if kind == credKindAPIKey {
			if providerName := providerAdds[key]; providerName != "" && incomingProviderShadowsStore(local, providerName) {
				item = markPlanSkip(item, "the incoming provider definition sets its own api_key or credential_headers, which shadows a stored key")
				items = append(items, item)
				continue
			}
		}
		if provider, dependent := providerAdds[key]; dependent {
			item.DependsOn = append(item.DependsOn, "provider:"+provider)
		}
		if provider, conflicted := providerConflicts[key]; conflicted {
			// The host already resolved this instance with its own provider
			// definition, so the key only travels after an explicit overwrite.
			item.DependsOn = append(item.DependsOn, "provider:"+provider)
			item.DefaultSelected = false
			if item.Reason == "" {
				item.Reason = "the host defines this provider differently; overwrite the provider before pushing its credential"
			}
		}
		if !localAuthored[key] && remoteAuthored[key] {
			item = markPlanSkip(item, "the host overrides this provider in its own providers.toml, so destinations may differ")
			items = append(items, item)
			continue
		}
		remoteEntry, matched := remote[key]
		if !matched && unmatchedFailure != "" && providerAdds[key] == "" {
			item = markPlanSkip(item, unmatchedFailure)
			items = append(items, item)
			continue
		}
		scheme := targetAuthScheme(local, remoteEntry, matched, key, providerAdds)
		ineligible := credentialSchemeIneligible(kind, scheme)
		switch {
		case ineligible != "":
			item = markPlanSkip(item, ineligible)
		case matched:
			switch {
			case remoteEntry.ActiveSource == "api_key" || remoteEntry.ActiveSource == "credential_headers":
				item = markPlanSkip(item, "the host resolves this instance from its own providers.toml")
			case strings.HasPrefix(remoteEntry.ActiveSource, "env:"):
				item = markPlanSkip(item, "the host resolves this instance from an environment variable")
			case remoteEntry.ActiveSource == "oauth":
				item = markPlanSkip(item, "the host signs this instance in through its own OAuth flow")
			case remoteEntry.ActiveSource == "store" || remoteEntry.HasStoredFile:
				item = markPlanConflict(item, "the host already stores a credential for this instance")
			case remoteEntry.ActiveSource == "adc" && kind == credKindGoogleJSON:
				item = markPlanConflict(item, "the host already resolves ambient ADC; storing this value needs overwrite")
			}
		case providerAdds[key] == "":
			item = markPlanSkip(item, "the host has no instance for this credential and this plan does not provision one")
		}
		if kind == credKindGoogleJSON {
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
		remoteEntry, matched := remote[key]
		switch {
		case readFailure != "":
			item = markPlanSkip(item, readFailure)
		case !matched && unmatchedFailure != "" && providerAdds[key] == "":
			item = markPlanSkip(item, unmatchedFailure)
		case matched && remoteEntry.AuthScheme == registry.AuthOAuthOpenAICodex:
			// The target already resolves a Codex instance under this name.
			if remoteEntry.HasStoredOAuth || remoteEntry.ActiveSource == "oauth" {
				item = markPlanUnchanged(item)
			}
		case matched:
			// A same-named instance with another scheme: the device flow would
			// target an instance evener/auth/device/start refuses.
			if providerAdds[key] == "" {
				item = markPlanSkip(item, "the host resolves this name with a different auth scheme")
			}
		case providerAdds[key] != "":
			// This plan provisions the controller's Codex provider first.
		case !inspect.supportsBundle:
			item = markPlanRequiresUpgrade(item, "upgrade the remote hub to provision this custom Codex instance before signing in")
		default:
			item = markPlanSkip(item, "the host has no Codex instance for this name and this plan does not provision one")
		}
		items = append(items, item)
	}
	return items
}

// incomingProviderShadowsStore reports whether the provider this plan adds
// fills the target's auth slot itself. On the target that authored value
// outranks the credential store, so a pushed key would be one nothing reads.
// Only an api_key or the credential header the transport writes its credential
// to owns the slot: a supplemental credential header and an api_key_env
// expression leave it to the store.
func incomingProviderShadowsStore(local planLocalState, providerName string) bool {
	provider, ok := local.layer.Providers[providerName]
	if !ok {
		return false
	}
	// The controller's own listing already resolved the registry's credential
	// precedence, including inherited transports, so it answers first.
	for _, instance := range local.listing.Instances {
		if !strings.EqualFold(strings.TrimSpace(instance.Name), strings.TrimSpace(providerName)) {
			continue
		}
		switch instance.ActiveSource {
		case "api_key", "credential_headers":
			return true
		case "store":
			return false
		}
	}
	if strings.TrimSpace(provider.APIKey) != "" {
		return true
	}
	authHeader := authHeaderNameFor(provider)
	for name, value := range provider.CredentialHeaders {
		if strings.TrimSpace(value) != "" && strings.EqualFold(strings.TrimSpace(name), authHeader) {
			return true
		}
	}
	return false
}

// authHeaderNameFor names the header a provider's transport writes its
// credential to: the author's auth_header when set, else Authorization for
// every other scheme, matching llm/registry's own choice.
func authHeaderNameFor(provider registry.Provider) string {
	if strings.TrimSpace(provider.Transport.AuthHeader) != "" {
		return provider.Transport.AuthHeader
	}
	return "Authorization"
}

// targetAuthScheme resolves the auth scheme the target would use for key: the
// host's own summary when it holds the instance, else the scheme the
// controller's authored instance resolves to.
func targetAuthScheme(local planLocalState, remoteEntry appwire.ProvisionAuthSummary, matched bool, key string, providerAdds map[string]string) string {
	if matched {
		return remoteEntry.AuthScheme
	}
	if providerAdds[key] == "" {
		return ""
	}
	for _, instance := range local.listing.Instances {
		if strings.EqualFold(strings.TrimSpace(instance.Name), key) {
			return instance.Auth
		}
	}
	return ""
}

// credentialSchemeIneligible names why the target's auth scheme refuses a
// stored credential kind, or "" when the target's credential writer takes it:
// apikey/conditionalSet skips the OAuth, ADC, and keyless schemes, and
// credentialJson/set needs gcp-adc.
func credentialSchemeIneligible(kind storedCredentialKind, scheme string) string {
	switch kind {
	case credKindAPIKey:
		switch scheme {
		case registry.AuthOAuthOpenAICodex:
			return "the host signs this instance in through its own OAuth flow"
		case registry.AuthOAuthGitHubCopilot:
			return "the host authenticates this instance with a GitHub Copilot OAuth record"
		case registry.AuthGCPADC:
			return "the host authenticates this instance with Google application-default credentials"
		case registry.AuthNone:
			return "the host authenticates this instance without a credential"
		}
	case credKindGoogleJSON:
		if scheme != "" && scheme != registry.AuthGCPADC {
			return "the host's instance for this credential does not authenticate with Google application-default credentials"
		}
	}
	return ""
}

// localCredential reads one store entry. A plan on a hub without a store has
// no entries at all, so the zero store answers nothing.
func localCredential(local planLocalState, name string) (string, bool) {
	if local.creds == nil {
		return "", false
	}
	return local.creds.Get(name)
}

// planPlugins compares the controller's marketplaces and installed plugins
// with the host's rows. A directory marketplace is referenced in place and
// cannot be provisioned remotely; its plugins inherit the skip. An unread
// marketplace listing skips every plugin whose marketplace was never seen.
func planPlugins(local planLocalState, inspect planInventory) []appwire.ProvisionPlanItem {
	if local.pluginsErr != nil {
		return nil
	}
	remoteMarketplaces := make(map[string]appwire.MarketplaceEntry, len(inspect.Marketplaces))
	for _, entry := range inspect.Marketplaces {
		remoteMarketplaces[entry.Name] = entry
	}
	remotePlugins := make(map[string]appwire.PluginEntry, len(inspect.Plugins))
	for _, entry := range inspect.Plugins {
		remotePlugins[entry.Plugin+"@"+entry.Marketplace] = entry
	}
	marketplacesErr := inspect.marketplacesErr
	pluginsErr := inspect.readErrors[appwire.ProvisionCategoryPlugins]

	var items []appwire.ProvisionPlanItem
	marketplaceAction := make(map[string]appwire.ProvisionPlanAction, len(local.marketplaces))
	for _, marketplace := range local.marketplaces {
		nameKey := marketplace.Name
		item := planItem("marketplace:"+marketplace.Name, appwire.ProvisionCategoryPlugins, marketplace.Name, "marketplace", appwire.ProvisionPlanAdd)
		switch {
		case marketplacesErr != "":
			item = markPlanSkip(item, marketplacesErr)
		case !portableMarketplaceKind(marketplace.Source.Kind):
			item = markPlanSkip(item, "a locally referenced marketplace cannot be provisioned remotely")
		default:
			if existing, ok := remoteMarketplaces[nameKey]; ok {
				if sameMarketplaceSource(marketplace.Source, existing.Source) {
					item = markPlanUnchanged(item)
				} else {
					item = markPlanConflict(item, "the host registers a different source under this marketplace name")
				}
			}
		}
		marketplaceAction[nameKey] = item.Action
		items = append(items, item)
	}

	for _, plugin := range local.plugins {
		id := "plugin:" + plugin.Plugin + "@" + plugin.Marketplace
		item := planItem(id, appwire.ProvisionCategoryPlugins, plugin.Plugin+"@"+plugin.Marketplace, "plugin", appwire.ProvisionPlanAdd)
		switch {
		case pluginsErr != "":
			item = markPlanSkip(item, pluginsErr)
		case marketplacesErr != "":
			item = markPlanSkip(item, marketplacesErr)
		default:
			action, known := marketplaceAction[plugin.Marketplace]
			if !known || action == appwire.ProvisionPlanSkip {
				item = markPlanSkip(item, "its marketplace is a local directory that cannot be provisioned remotely")
			} else if existing, ok := remotePlugins[plugin.Plugin+"@"+plugin.Marketplace]; ok {
				if existing.Enabled == plugin.Enabled && existing.AutoUpgrade == plugin.AutoUpgrade {
					item = markPlanUnchanged(item)
				} else {
					item = markPlanConflict(item, "the host has this plugin installed with different settings")
				}
			} else {
				// Installing from a marketplace this plan does not create under
				// the host's name would use the wrong source, so a conflicting
				// marketplace stays unselected until the operator opts in.
				switch action {
				case appwire.ProvisionPlanAdd:
					item.DependsOn = append(item.DependsOn, "marketplace:"+plugin.Marketplace)
				case appwire.ProvisionPlanConflict:
					item.DependsOn = append(item.DependsOn, "marketplace:"+plugin.Marketplace)
					item.DefaultSelected = false
				}
			}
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

// planAgentsDoc compares the controller's personal AGENTS.md with the host's
// digest. Different instructions are a conflict, not an add; an unread document
// is an unselectable skip.
func planAgentsDoc(local planLocalState, inspect planInventory) []appwire.ProvisionPlanItem {
	if local.agentsErr != nil || !local.agentsDoc.Exists || local.agentsDoc.Content == "" {
		return nil
	}
	localDigest := hostprovision.SHA256Hex([]byte(local.agentsDoc.Content))
	item := planItem("agents-doc", appwire.ProvisionCategoryAgentsDoc, "AGENTS.md", "", appwire.ProvisionPlanAdd)
	if readFailure := inspect.readErrors[appwire.ProvisionCategoryAgentsDoc]; readFailure != "" {
		return []appwire.ProvisionPlanItem{markPlanSkip(item, readFailure)}
	}
	switch {
	case !inspect.AgentsDocExists:
	case inspect.AgentsDocSHA256 == localDigest:
		item = markPlanUnchanged(item)
	default:
		item = markPlanConflict(item, "the host holds a different AGENTS.md")
	}
	return []appwire.ProvisionPlanItem{item}
}

// planLaunchField is one portable launch.toml field. name is the TOML
// spelling the item ID uses; get reads it from the wire layer.
type planLaunchField struct {
	name string
	get  func(appwire.LaunchConfigLayer) any
}

// planLaunchFields is the portable allow-list: exactly the fields
// hostprovision.PortableLayerSubset carries.
var planLaunchFields = []planLaunchField{
	{"model", func(l appwire.LaunchConfigLayer) any { return l.Model }},
	{"fast_cheap_model", func(l appwire.LaunchConfigLayer) any { return l.FastCheapModel }},
	{"agent", func(l appwire.LaunchConfigLayer) any { return l.Agent }},
	{"reasoning_effort", func(l appwire.LaunchConfigLayer) any { return l.ReasoningEffort }},
	{"context_strategy", func(l appwire.LaunchConfigLayer) any { return l.ContextStrategy }},
	{"compact_at_percent", func(l appwire.LaunchConfigLayer) any { return l.CompactAtPercent }},
	{"openai_responses_continuation", func(l appwire.LaunchConfigLayer) any { return l.OpenAIResponsesContinuation }},
	{"provider_idle_timeout", func(l appwire.LaunchConfigLayer) any { return l.ProviderIdleTimeout }},
	{"sandbox", func(l appwire.LaunchConfigLayer) any { return l.Sandbox }},
	{"commit_provenance", func(l appwire.LaunchConfigLayer) any { return l.CommitProvenance }},
	{"sandbox_net", func(l appwire.LaunchConfigLayer) any { return l.SandboxNet }},
	{"max_rounds", func(l appwire.LaunchConfigLayer) any { return l.MaxRounds }},
	{"max_subagent_depth", func(l appwire.LaunchConfigLayer) any { return l.MaxSubagentDepth }},
	{"max_concurrent_delegate_turns", func(l appwire.LaunchConfigLayer) any { return l.MaxConcurrentDelegateTurns }},
	{"max_retained_terminal", func(l appwire.LaunchConfigLayer) any { return l.MaxRetainedTerminal }},
	{"non_interactive", func(l appwire.LaunchConfigLayer) any { return l.NonInteractive }},
	{"memory_enabled", func(l appwire.LaunchConfigLayer) any { return l.MemoryEnabled }},
	{"app_replay_size", func(l appwire.LaunchConfigLayer) any { return l.AppReplaySize }},
	{"model_fallbacks", func(l appwire.LaunchConfigLayer) any { return l.ModelFallbacks }},
	{"env", func(l appwire.LaunchConfigLayer) any { return l.Env }},
	{"verbose", func(l appwire.LaunchConfigLayer) any { return l.Verbose }},
	{"api_log", func(l appwire.LaunchConfigLayer) any { return l.APILog }},
	{"export_atif_provider_handles", func(l appwire.LaunchConfigLayer) any { return l.ExportATIFProviderHandles }},
	{"system_prompt_mode", func(l appwire.LaunchConfigLayer) any { return l.SystemPromptMode }},
	{"system_prompt_text", func(l appwire.LaunchConfigLayer) any { return l.SystemPromptText }},
	{"system_prompt_append_mode", func(l appwire.LaunchConfigLayer) any { return l.SystemPromptAppendMode }},
	{"system_prompt_append_text", func(l appwire.LaunchConfigLayer) any { return l.SystemPromptAppendText }},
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
	{"mcps", func(l launchconfig.Layer) bool { return len(l.MCPs) > 0 }},
	{"enabled_plugins", func(l launchconfig.Layer) bool {
		return l.EnabledPlugins != nil && len(*l.EnabledPlugins) > 0
	}},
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
// fields are skips: they describe this machine. An unread host launch layer
// leaves every portable item an unselectable skip.
func planLaunchDefaults(local planLocalState, inspect planInventory) []appwire.ProvisionPlanItem {
	if local.launchErr != nil {
		return nil
	}
	portable := launchconfig.ToWire(hostprovision.PortableLayerSubset(local.launch))
	remote := appwire.LaunchConfigLayer{}
	readFailure := inspect.readErrors[appwire.ProvisionCategoryLaunchDefaults]
	if inspect.LaunchGlobal != nil {
		remote = *inspect.LaunchGlobal
	} else if readFailure == "" {
		// A bundle inspector leaves LaunchGlobal unset when launch.toml does
		// not parse; that is an unread layer, not an empty one.
		readFailure = unreadLaunchReason(inspect.Warnings)
	}
	var items []appwire.ProvisionPlanItem
	for _, field := range planLaunchFields {
		localValue := field.get(portable)
		if !launchValueSet(localValue) {
			continue
		}
		if (field.name == "system_prompt_mode" || field.name == "system_prompt_append_mode") && localValue.(string) != "inline" {
			// A file-backed prompt names a path that stays on this machine,
			// so its mode alone is not portable.
			continue
		}
		item := planItem("launch:"+field.name, appwire.ProvisionCategoryLaunchDefaults, field.name, "", appwire.ProvisionPlanAdd)
		if readFailure != "" {
			item = markPlanSkip(item, readFailure)
			items = append(items, item)
			continue
		}
		if reason := inspect.promptModeErr(field.name); reason != "" {
			item = markPlanSkip(item, reason)
			items = append(items, item)
			continue
		}
		remoteValue := field.get(remote)
		switch {
		case field.name == "env":
			item = planLaunchEnv(item, localValue.(map[string]string), remoteValue.(map[string]string))
		case field.name == "system_prompt_text":
			item = planLaunchPromptText(item, remote.SystemPromptMode, localValue, remoteValue)
		case field.name == "system_prompt_append_text":
			item = planLaunchPromptText(item, remote.SystemPromptAppendMode, localValue, remoteValue)
		case launchValueSet(remoteValue):
			if reflect.DeepEqual(localValue, remoteValue) {
				item = markPlanUnchanged(item)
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

// promptModeErr names why one portable prompt field cannot be planned: the
// supplementary read that would have reported the host's mode failed.
func (inv planInventory) promptModeErr(field string) string {
	switch field {
	case "system_prompt_mode", "system_prompt_text":
		return inv.systemPromptErr
	case "system_prompt_append_mode", "system_prompt_append_text":
		return inv.appendPromptModeErr
	}
	return ""
}

// planLaunchPromptText compares one inline prompt text with the host's prompt
// mode: a file-backed host prompt is a conflict, because applying inline text
// would replace the file it reads.
func planLaunchPromptText(item appwire.ProvisionPlanItem, remoteMode string, local, remote any) appwire.ProvisionPlanItem {
	if remoteMode != "" && remoteMode != "inline" {
		return markPlanConflict(item, "the host uses a file-backed prompt; replacing it needs overwrite")
	}
	if !launchValueSet(remote) {
		return item
	}
	if reflect.DeepEqual(local, remote) {
		return markPlanUnchanged(item)
	}
	return markPlanConflict(item, "the host already sets a different value for this field")
}

// unreadLaunchReason names why the inventory carries no launch layer: the
// inspector's own warning when it recorded one, else the general fact.
func unreadLaunchReason(warnings []string) string {
	for _, warning := range warnings {
		if reason, ok := strings.CutPrefix(warning, "launch.toml:"); ok && strings.TrimSpace(reason) != "" {
			return warning
		}
	}
	return "the host's launch.toml could not be read"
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
		item = markPlanUnchanged(item)
	case mergeable:
	default:
		item = markPlanConflict(item, "the host already sets a different value for this environment key")
	}
	return item
}

// launchValueSet reports whether a launch field carries a value. Pointer
// scalars are set when non-nil, strings when non-empty, maps when non-empty,
// and string lists when non-nil: an explicit empty list is the clear state.
func launchValueSet(value any) bool {
	switch typed := value.(type) {
	case string:
		return strings.TrimSpace(typed) != ""
	case *int:
		return typed != nil
	case *bool:
		return typed != nil
	case []string:
		return typed != nil
	case map[string]string:
		return len(typed) > 0
	}
	return false
}

type planDigestEntry struct {
	label     string
	kind      string
	digest    string
	digestErr error
	advisory  func() string
	// redacted marks a digest whose scrub omitted a credential or secret URL
	// value, so a wire digest match cannot prove the entry is unchanged.
	redacted bool
}

// planDigestItems compares one user-file family's entries with host digests.
func planDigestItems(entries []planDigestEntry, remote map[string]string, unavailable, conflict string) []appwire.ProvisionPlanItem {
	var items []appwire.ProvisionPlanItem
	for _, entry := range entries {
		item := planItem(entry.kind+":"+entry.label, appwire.ProvisionCategoryUserFiles, entry.label, entry.kind, appwire.ProvisionPlanAdd)
		if entry.advisory != nil {
			item.Advisory = entry.advisory()
		}
		switch {
		case unavailable != "":
			item = markPlanSkip(item, unavailable)
		case entry.digestErr != nil:
			item = markPlanSkip(item, entry.digestErr.Error())
		case remote[entry.label] == entry.digest && entry.redacted:
			item = markPlanConflict(item, planRedactedWireConflict)
		case remote[entry.label] == entry.digest:
			item = markPlanUnchanged(item)
		case remote[entry.label] != "":
			item = markPlanConflict(item, conflict)
		}
		items = append(items, item)
	}
	return items
}

// errLocalMCPServerSchema is the static reason an mcp.json entry the runtime's
// own validator refuses gets a skip: it never echoes the entry's values.
var errLocalMCPServerSchema = errors.New("local MCP server configuration does not match the runtime schema")

// planUserFiles compares the controller's global mcp.json servers, user
// skills, and user commands with the host's digests. When the host's user
// config root is unavailable, every item is an unselectable skip.
//
// An mcp.json entry the runtime's own validator refuses is a skip too: the
// host's merge would reject it, and its reason never echoes the entry.
func planUserFiles(local planLocalState, inspect planInventory) []appwire.ProvisionPlanItem {
	digests := func(entries []appwire.ProvisionDigestEntry) map[string]string {
		out := make(map[string]string, len(entries))
		for _, entry := range entries {
			out[entry.Name] = entry.SHA256
		}
		return out
	}
	unavailable := ""
	if !inspect.ConfigRootAvailable {
		unavailable = "the host's user config root is unavailable"
	}
	unread := func(err string) string {
		if unavailable != "" {
			return unavailable
		}
		return err
	}

	mcpEntries := make([]planDigestEntry, 0, len(local.mcpServers))
	for _, name := range slices.Sorted(maps.Keys(local.mcpServers)) {
		raw := local.mcpServers[name]
		digest, err := hostprovision.MCPServerWireDigest(raw)
		redacted, redactedErr := hostprovision.MCPServerDigestRedacted(raw)
		if err == nil {
			err = redactedErr
		}
		if err == nil && mcpconfig.ValidateServerJSON(name, raw) != nil {
			err = errLocalMCPServerSchema
		}
		mcpEntries = append(mcpEntries, planDigestEntry{label: name, kind: "mcp", digest: digest, digestErr: err, redacted: redacted,
			advisory: func() string { return mcpServerAdvisory(local.mcpServers[name]) }})
	}
	skillEntries := make([]planDigestEntry, 0, len(local.skills))
	for _, skill := range local.skills {
		skillEntries = append(skillEntries, planDigestEntry{label: skill.Name, kind: "skill", digest: skill.SHA256})
	}
	commandEntries := make([]planDigestEntry, 0, len(local.commands))
	for _, command := range local.commands {
		commandEntries = append(commandEntries, planDigestEntry{label: command.Name, kind: "command", digest: command.SHA256})
	}

	items := planDigestItems(mcpEntries, digests(inspect.MCPServers), unread(inspect.mcpErr), "the host defines a different server under this name")
	items = append(items, planDigestItems(skillEntries, digests(inspect.Skills), unread(inspect.skillsErr), "the host defines a different skill under this name")...)
	items = append(items, planDigestItems(commandEntries, digests(inspect.Commands), unread(inspect.commandsErr), "the host defines a different command under this name")...)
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
