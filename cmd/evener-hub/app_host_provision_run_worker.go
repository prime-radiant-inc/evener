package hub

// evener/host/provision/run's worker (spec §8): the ordered six-step execution
// behind the durable record. Every step reads its local input at the moment it
// runs — credentials are fetched just-in-time and never copied into the
// record — and writes only secret-free results. Steps run in dependency order
// (providers, credentials, marketplaces and plugins, AGENTS.md, portable launch
// defaults, user files), a failed provider or marketplace skips its dependents
// without dialing them, and the bounded report and its progress lines are
// flushed after every category and every skill batch so an interrupted or
// dropped run still shows what happened.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostops"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostprovision"
	"primeradiant.com/evener/cmd/evener-hub/internal/hosts"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/llm/registry"
)

// executeProvisionWork runs the six ordered steps for one persisted record and
// settles it. The host gate is released by the caller on every path.
func (p *hubHostProvisioner) executeProvisionWork(ctx context.Context, work provisionWork) {
	ops := p.hosts.opsStore()
	if ops == nil {
		p.hosts.logf("provision operation %s: the host operation store is not configured, so the run cannot settle", work.record.ID)
		return
	}
	entry, ok := p.hosts.liveHost(work.record.Host)
	if !ok || p.admin == nil {
		p.finishProvisionRun(ctx, ops, work, appwire.ProvisionReport{},
			"provision "+work.record.Host+" failed: the host is no longer registered")
		return
	}
	remote, err := p.admin.RemoteSourceFor(entry.Name)
	if err != nil {
		p.finishProvisionRun(ctx, ops, work, appwire.ProvisionReport{},
			scrubTextURLs(err.Error()))
		return
	}

	local, warnings := p.collectLocal(ctx)
	state := &provisionRunState{
		provisioner: p,
		ctx:         ctx,
		ops:         ops,
		id:          work.record.ID,
		remote:      remote,
		host:        entry.Name,
		work:        work,
		local:       local,
		done:        make(map[string]bool, len(work.selections)),
	}
	state.rememberLocalSecrets(local)
	for _, warning := range warnings {
		state.progress = append(state.progress, state.sanitize(warning))
	}
	state.recordUnknownSelections()
	state.flush()

	state.runProviders()
	state.runCredentials()
	state.runPlugins()
	state.runAgentsDoc()
	state.runLaunchDefaults()
	state.runUserFiles()

	state.finish()
}

const (
	// provisionRPCTimeout bounds one ordinary read or write to a host.
	provisionRPCTimeout = 60 * time.Second
	// provisionPluginFetchTimeout bounds a marketplace or plugin fetch: the
	// host may clone a repository before it answers.
	provisionPluginFetchTimeout = 3 * time.Minute
	// provisionConfigBatchTargetBytes keeps one applyConfig batch under the frame limit.
	provisionConfigBatchTargetBytes = hostprovision.SkillBatchTargetBytes
)

// provisionCallTimeout is the bound for one remote method.
func provisionCallTimeout(method string) time.Duration {
	switch method {
	case appwire.MethodEvenerMarketplaceAdd, appwire.MethodEvenerMarketplaceEdit,
		appwire.MethodEvenerMarketplaceRefresh, appwire.MethodEvenerMarketplaceBrowse,
		appwire.MethodEvenerPluginInstall:
		return provisionPluginFetchTimeout
	}
	return provisionRPCTimeout
}

// provisionMutatesHost reports whether method changes host state. A timed-out
// mutation may have applied before its answer was lost, so anything that is not
// a known read is reported as an unknown outcome rather than a plain refusal.
func provisionMutatesHost(method string) bool {
	switch method {
	case appwire.MethodEvenerMarketplaceList, appwire.MethodEvenerPluginList,
		appwire.MethodEvenerMarketplaceBrowse,
		appwire.MethodEvenerAuthStatus, appwire.MethodEvenerInstanceList,
		appwire.MethodEvenerSettingsAgentsDocGet, appwire.MethodEvenerLaunchGetLayer,
		appwire.MethodEvenerHostProvisionInspect, appwire.MethodEvenerMarketplaceRefresh:
		return false
	}
	return true
}

// provisionRunState is one run's in-memory working set. Nothing here is
// persisted except through flush's sanitized report and progress lines.
type provisionRunState struct {
	provisioner *hubHostProvisioner
	ctx         context.Context
	ops         *hostops.Store
	id          string
	remote      *appsource.RemoteHubSource
	host        string
	work        provisionWork
	local       planLocalState

	report        appwire.ProvisionReport
	progress      []string
	done          map[string]bool
	secrets       []string
	sortedSecrets []string
	disconnected  bool

	remoteInstances     map[string]appwire.InstanceEntry
	remoteInstancesRead bool
	remoteInstancesErr  error
}

// finish settles the record. Interruption wins over failure, which wins over
// completion, and a dropped channel marks every unattempted selection skipped.
func (s *provisionRunState) finish() {
	if s.ctx.Err() == nil {
		if s.disconnected {
			s.remainingSkipped("the host channel dropped before this item ran")
		} else {
			// A settled run must account for every selection even when the
			// worker stopped early; an interrupted snapshot stays as flushed.
			s.remainingSkipped("the provisioning worker stopped before this item ran")
		}
	}
	s.flush()
	// The gate is released before the terminal write (see provisionWork): a
	// terminal record must never be observable while its operation still
	// holds the gate.
	s.work.release()
	switch {
	case s.ctx.Err() != nil:
		s.provisioner.hosts.recordTerminal(s.id, hostops.StateInterrupted, false, operationsShutdownNote)
	case s.disconnected || s.report.Failed > 0:
		s.provisioner.hosts.recordTerminal(s.id, hostops.StateFailed, false, s.summary())
	default:
		s.provisioner.hosts.recordTerminal(s.id, hostops.StateComplete, true, s.summary())
	}
}

func (s *provisionRunState) summary() string {
	return fmt.Sprintf("provisioned %s: %d added, %d updated, %d unchanged, %d skipped, %d failed, %d action needed",
		s.host, s.report.Added, s.report.Updated, s.report.Unchanged, s.report.Skipped, s.report.Failed, s.report.ActionNeeded)
}

// finishProvisionRun settles a run that could not even resolve its host.
func (p *hubHostProvisioner) finishProvisionRun(
	ctx context.Context, ops *hostops.Store, work provisionWork,
	report appwire.ProvisionReport, message string,
) {
	bound := hostops.BoundProvisionReport(report)
	if _, err := ops.Transition(work.record.ID, hostops.StateRunning, func(record *hostops.Record) {
		record.Provision = &bound
	}); err != nil {
		p.hosts.logf("provision operation %s: could not flush its report: %v", work.record.ID, err)
	}
	// The gate is released before the terminal write (see provisionWork).
	work.release()
	if ctx.Err() != nil {
		p.hosts.recordTerminal(work.record.ID, hostops.StateInterrupted, false, operationsShutdownNote)
		return
	}
	p.hosts.recordTerminal(work.record.ID, hostops.StateFailed, false, scrubTextURLs(message))
}

// recordUnknownSelections counts selections that name no known item before any
// step runs, so the report never silently loses one.
func (s *provisionRunState) recordUnknownSelections() {
	for _, selection := range s.work.selections {
		if s.done[selection.ID] {
			continue
		}
		if _, ok := provisionCategoryForSelection(selection.ID); ok {
			continue
		}
		s.record(appwire.ProvisionItemResult{
			ID:       selection.ID,
			Category: appwire.ProvisionCategoryUserFiles,
			Label:    selection.ID,
			Action:   appwire.ProvisionResultFailed,
			Reason:   "the selection names no provisioning item",
		})
	}
}

func provisionCategoryForSelection(id string) (appwire.ProvisionCategory, bool) {
	switch {
	case strings.HasPrefix(id, "provider:") || id == "provider-default" || id == "provider-globs":
		return appwire.ProvisionCategoryProviders, true
	case strings.HasPrefix(id, "cred:"):
		return appwire.ProvisionCategoryCredentials, true
	case strings.HasPrefix(id, "marketplace:") || strings.HasPrefix(id, "plugin:"):
		return appwire.ProvisionCategoryPlugins, true
	case id == "agents-doc":
		return appwire.ProvisionCategoryAgentsDoc, true
	case strings.HasPrefix(id, "launch:"):
		return appwire.ProvisionCategoryLaunchDefaults, true
	case strings.HasPrefix(id, "mcp:") || strings.HasPrefix(id, "skill:") || strings.HasPrefix(id, "command:"):
		return appwire.ProvisionCategoryUserFiles, true
	}
	return "", false
}

// record adds one item and its aggregate count. A second result for the same
// ID is ignored: one selection has one outcome. Only the reason can carry a
// host's echoed text, so only the reason is redacted; every other field is a
// validated identifier.
func (s *provisionRunState) record(item appwire.ProvisionItemResult) {
	rawID := item.ID
	if s.done[rawID] {
		return
	}
	item.Reason = s.sanitize(item.Reason)
	s.done[rawID] = true
	s.report.Items = append(s.report.Items, item)
	switch item.Action {
	case appwire.ProvisionResultAdded:
		s.report.Added++
	case appwire.ProvisionResultUpdated:
		s.report.Updated++
	case appwire.ProvisionResultUnchanged:
		s.report.Unchanged++
	case appwire.ProvisionResultSkipped:
		s.report.Skipped++
	case appwire.ProvisionResultFailed:
		s.report.Failed++
	case appwire.ProvisionResultActionNeeded:
		s.report.ActionNeeded++
	}
}

// flush writes the bounded report and the pending progress lines in one
// transition. The store keeps the newest MaxProgressEntries lines.
func (s *provisionRunState) flush() {
	if len(s.report.Items) == 0 && len(s.progress) == 0 {
		return
	}
	bound := hostops.BoundProvisionReport(s.report)
	lines := s.progress
	s.progress = nil
	if _, err := s.ops.Transition(s.id, hostops.StateRunning, func(record *hostops.Record) {
		record.Provision = &bound
		now := time.Now().UTC()
		for _, line := range lines {
			record.Progress = append(record.Progress, hostops.ProgressEntry{TS: now, Message: s.sanitize(line)})
		}
	}); err != nil {
		s.provisioner.hosts.logf("provision operation %s: could not flush progress: %v", s.id, err)
	}
}

// remainingSkipped marks every selection without an outcome skipped.
func (s *provisionRunState) remainingSkipped(reason string) {
	for _, selection := range s.work.selections {
		if s.done[selection.ID] {
			continue
		}
		category, ok := provisionCategoryForSelection(selection.ID)
		if !ok {
			category = appwire.ProvisionCategoryUserFiles
		}
		label := selection.ID
		if _, rest, found := strings.Cut(selection.ID, ":"); found {
			label = rest
		}
		s.record(appwire.ProvisionItemResult{
			ID:       selection.ID,
			Category: category,
			Label:    label,
			Action:   appwire.ProvisionResultSkipped,
			Reason:   reason,
		})
	}
}

// failed reports whether err ended the channel, and remembers that the
// remaining work must settle failed.
func (s *provisionRunState) failed(err error) bool {
	if err == nil {
		return false
	}
	if isSessionUnavailableError(err) {
		s.disconnected = true
		return true
	}
	var wire appwire.WireError
	if errors.As(err, &wire) && wire.Code == appwire.CodeUnavailable {
		s.disconnected = true
		return true
	}
	return s.disconnected
}

// interruption reports whether the controller is shutting down; every step
// checks it between items.
func (s *provisionRunState) interrupted() bool { return s.ctx.Err() != nil }

// stop reports whether the worker must not start more remote work: either the
// controller is shutting down or the host channel already dropped.
func (s *provisionRunState) stop() bool { return s.interrupted() || s.disconnected }

func (s *provisionRunState) call(params any, method string, out any) error {
	callCtx, replyTimedOut := appwire.WithResponseTimeout(s.ctx, provisionCallTimeout(method))
	var err error
	if provisionMutatesHost(method) {
		err = s.provisioner.remoteMutation(callCtx, s.remote, method, params, out)
	} else {
		err = s.provisioner.remoteRead(callCtx, s.remote, method, params, out)
	}
	if err == nil {
		return nil
	}
	// AdminMutationCall converts both a dropped channel and an expired post-send
	// reply timer into ErrorMutationOutcomeUnknown. Only the dropped channel
	// disconnects the run; a reply timeout on a live bridge lets later
	// independent items and batches continue.
	if s.ctx.Err() == nil && !replyTimedOut() && isMutationOutcomeUnknownError(err) {
		s.disconnected = true
	}
	return err
}

// isMutationOutcomeUnknownError reports whether err is a forwarded mutation's
// lost-response classification.
func isMutationOutcomeUnknownError(err error) bool {
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		return false
	}
	return evenerErrorInfoFromData(wire.Data) == string(appwire.ErrorMutationOutcomeUnknown)
}

// applyConfig sends one bundle write and indexes the per-item results.
func (s *provisionRunState) applyConfig(params appwire.HostProvisionApplyConfigParams) (map[string]appwire.ProvisionItemResult, error) {
	var resp appwire.HostProvisionApplyConfigResponse
	if err := s.call(params, appwire.MethodEvenerHostProvisionApplyConfig, &resp); err != nil {
		return nil, err
	}
	results := make(map[string]appwire.ProvisionItemResult, len(resp.Results))
	for _, result := range resp.Results {
		results[result.ID] = result
	}
	return results, nil
}

// applyResults records one outcome per expected item, failing the ones the
// host did not answer for.
func (s *provisionRunState) applyResults(expected []appwire.ProvisionItemResult, results map[string]appwire.ProvisionItemResult) {
	for _, want := range expected {
		result, ok := results[want.ID]
		if !ok {
			s.record(appwire.ProvisionItemResult{
				ID: want.ID, Category: want.Category, Label: want.Label,
				Action: appwire.ProvisionResultFailed,
				Reason: "the host returned no result for this item",
			})
			continue
		}
		s.record(result)
	}
}

// selectionsWithPrefix returns the selections whose IDs start with prefix.
func (s *provisionRunState) selectionsWithPrefix(prefix string) []appwire.ProvisionSelection {
	var out []appwire.ProvisionSelection
	for _, selection := range s.work.selections {
		if strings.HasPrefix(selection.ID, prefix) {
			out = append(out, selection)
		}
	}
	return out
}

func (s *provisionRunState) overwrite(id string) bool {
	for _, selection := range s.work.selections {
		if selection.ID == id {
			return selection.Overwrite
		}
	}
	return false
}

// rememberLocalSecrets collects every local value that must never appear in a
// stored reason. Credential values are added just-in-time by runCredentials.
func (s *provisionRunState) rememberLocalSecrets(local planLocalState) {
	if local.layer != nil {
		names := make([]string, 0, len(local.layer.Providers))
		for name := range local.layer.Providers {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			s.rememberProviderSecrets(local.layer.Providers[name])
		}
	}
	names := make([]string, 0, len(local.mcpServers))
	for name := range local.mcpServers {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		s.rememberMCPSecrets(local.mcpServers[name])
	}
}

func (s *provisionRunState) rememberProviderSecrets(provider registry.Provider) {
	s.rememberSecret(provider.APIKey)
	for _, value := range provider.CredentialHeaders {
		s.rememberSecret(value)
	}
	for key, value := range provider.Headers {
		if launchconfig.IsCredentialEnvKey(key) {
			s.rememberSecret(value)
		}
	}
	for key, value := range provider.Transport.Vars {
		if launchconfig.IsCredentialEnvKey(key) {
			s.rememberSecret(value)
		}
	}
	for _, model := range provider.Models {
		if model.Transport != nil {
			for key, value := range model.Transport.Vars {
				if launchconfig.IsCredentialEnvKey(key) {
					s.rememberSecret(value)
				}
			}
		}
	}
}

// rememberCredentialSecrets adds one credential's value, and the string values
// of a Google credential JSON, to the redaction set.
func (s *provisionRunState) rememberCredentialSecrets(value string) {
	s.rememberSecret(value)
	s.rememberJSONSecrets([]byte(value))
}

// googleCredentialSecretFields name the members of a Google credential JSON
// document that carry credentials. Its type, client email, project, and token
// URI identify the credential without being part of it.
var googleCredentialSecretFields = []string{"private_key", "private_key_id", "client_secret", "refresh_token", "access_token"}

func (s *provisionRunState) rememberJSONSecrets(raw []byte) {
	var document map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		return
	}
	for _, field := range googleCredentialSecretFields {
		if value, ok := document[field].(string); ok {
			s.rememberSecret(value)
		}
	}
}

// rememberMCPSecrets remembers the credentials one mcp.json server entry
// carries: its env and header values, its URL, and the arguments the digest's
// own scrubber treats as credentials. Its command and type name the program
// rather than a secret, so they are never redacted.
func (s *provisionRunState) rememberMCPSecrets(raw json.RawMessage) {
	var server map[string]any
	if err := json.Unmarshal(raw, &server); err != nil {
		return
	}
	for _, field := range []string{"headers", "env"} {
		values, _ := server[field].(map[string]any)
		for _, value := range values {
			if text, ok := value.(string); ok {
				s.rememberSecret(text)
			}
		}
	}
	if rawURL, ok := server["url"].(string); ok {
		s.rememberSecret(rawURL)
	}
	args, _ := server["args"].([]any)
	scrubbed := append([]any(nil), args...)
	hostprovision.ScrubMCPArgs(scrubbed)
	for i, entry := range args {
		text, ok := entry.(string)
		if !ok || (i < len(scrubbed) && scrubbed[i] == entry) {
			continue
		}
		s.rememberSecret(text)
	}
}

// rememberSecret adds one value, and the JSON-escaped spelling of it, to the
// redaction set. A host that echoes a value inside JSON text escapes it — a
// PEM's newlines become \n — so replacing only the raw spelling would leave
// that copy behind.
func (s *provisionRunState) rememberSecret(value string) {
	trimmed := strings.TrimSpace(value)
	if len(trimmed) < 4 {
		return
	}
	for _, secret := range []string{trimmed, jsonEscaped(trimmed)} {
		if secret == "" || slices.Contains(s.secrets, secret) {
			continue
		}
		s.secrets = append(s.secrets, secret)
		s.sortedSecrets = nil
	}
}

// jsonEscaped returns value as it appears inside JSON text, or "" when that
// spelling is the value itself.
func jsonEscaped(value string) string {
	quoted, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	inner := strings.TrimSuffix(strings.TrimPrefix(string(quoted), `"`), `"`)
	if inner == value {
		return ""
	}
	return inner
}

// sanitize replaces known secret values, then strips credentials out of any
// URL the text carries.
func (s *provisionRunState) sanitize(text string) string {
	out := text
	if len(s.secrets) > 0 {
		for _, secret := range s.orderedSecrets() {
			out = strings.ReplaceAll(out, secret, "[redacted]")
		}
	}
	return scrubTextURLs(out)
}

// orderedSecrets returns the redaction set longest-first, so a substring of
// another secret cannot leave part of it behind. The order is cached and
// rebuilt only when rememberSecret adds a value.
func (s *provisionRunState) orderedSecrets() []string {
	if s.sortedSecrets == nil {
		s.sortedSecrets = slices.Clone(s.secrets)
		slices.SortFunc(s.sortedSecrets, func(a, b string) int { return len(b) - len(a) })
	}
	return s.sortedSecrets
}

// scrubTextURLs removes userinfo, query, and fragment from URL-shaped tokens
// in prose, leaving the surrounding text intact.
func scrubTextURLs(text string) string {
	if !strings.Contains(text, "://") {
		return text
	}
	fields := strings.Fields(text)
	for i, field := range fields {
		if strings.Contains(field, "://") {
			fields[i] = hostprovision.ScrubURL(field)
		}
	}
	return strings.Join(fields, " ")
}

// --- step 1: providers -------------------------------------------------------

// runProviders subsets the local providers.toml to the selected rows and merges
// it into the host's file. A failed provider is remembered so its credential is
// skipped rather than dialed.
func (s *provisionRunState) runProviders() {
	if s.stop() {
		return
	}
	var names []string
	var defaultSelection, globsSelection *appwire.ProvisionSelection
	loadErrors := localProviderLoadErrors(s.local.listing)
	expected := make([]appwire.ProvisionItemResult, 0, len(s.work.selections))
	overwrite := make(map[string]bool, len(s.work.selections))
	for i := range s.work.selections {
		selection := s.work.selections[i]
		switch {
		case selection.ID == "provider-default":
			defaultSelection = &s.work.selections[i]
		case selection.ID == "provider-globs":
			globsSelection = &s.work.selections[i]
		case strings.HasPrefix(selection.ID, "provider:"):
			name := strings.TrimPrefix(selection.ID, "provider:")
			if reason := loadErrors[strings.ToLower(strings.TrimSpace(name))]; reason != "" {
				s.recordFailed(appwire.ProvisionCategoryProviders, selection.ID, name, reason)
				continue
			}
			names = append(names, name)
			expected = append(expected, appwire.ProvisionItemResult{
				ID: selection.ID, Category: appwire.ProvisionCategoryProviders, Label: name,
			})
			overwrite[name] = selection.Overwrite
		}
	}
	if defaultSelection != nil && s.local.layer != nil {
		if reason := loadErrors[strings.ToLower(strings.TrimSpace(s.local.layer.Default))]; reason != "" {
			s.recordFailed(appwire.ProvisionCategoryProviders, "provider-default", "default", reason)
			defaultSelection = nil
		}
	}
	if len(names) == 0 && defaultSelection == nil && globsSelection == nil {
		s.flush()
		return
	}
	if defaultSelection != nil {
		expected = append(expected, appwire.ProvisionItemResult{
			ID: "provider-default", Category: appwire.ProvisionCategoryProviders, Label: "default",
		})
	}
	if globsSelection != nil {
		expected = append(expected, appwire.ProvisionItemResult{
			ID: "provider-globs", Category: appwire.ProvisionCategoryProviders, Label: "globs",
		})
	}
	failAll := func(reason string) {
		for _, want := range expected {
			s.record(appwire.ProvisionItemResult{
				ID: want.ID, Category: want.Category, Label: want.Label,
				Action: appwire.ProvisionResultFailed, Reason: reason,
			})
		}
		s.progress = append(s.progress, "providers: "+s.sanitize(reason))
		s.flush()
	}
	if s.local.layer == nil {
		reason := "the controller's providers.toml is not readable"
		if s.local.readErr != nil {
			reason = s.local.readErr.Error()
		}
		failAll(reason)
		return
	}
	toml, err := hostprovision.SubsetProvidersTOML(s.local.layer, names, defaultSelection != nil, globsSelection != nil)
	if err != nil {
		failAll(err.Error())
		return
	}
	params := appwire.HostProvisionApplyConfigParams{
		ProvidersTOML:      toml,
		ProvidersOverwrite: overwrite,
	}
	if defaultSelection != nil {
		params.OverwriteDefault = defaultSelection.Overwrite
	}
	if globsSelection != nil {
		params.OverwriteGlobs = globsSelection.Overwrite
	}
	results, err := s.applyConfig(params)
	if err != nil {
		s.failed(err)
		failAll(err.Error())
		return
	}
	s.applyResults(expected, results)
	s.progress = append(s.progress, fmt.Sprintf("providers: %d selected", len(expected)))
	s.flush()
}

// failedProviders names the providers whose step-1 outcome failed, keyed
// case-insensitively for credential dependency matching.
func (s *provisionRunState) failedProviders() map[string]bool {
	failed := map[string]bool{}
	for _, item := range s.report.Items {
		if item.Category == appwire.ProvisionCategoryProviders && item.Action == appwire.ProvisionResultFailed {
			name, ok := strings.CutPrefix(item.ID, "provider:")
			if ok {
				failed[strings.ToLower(strings.TrimSpace(name))] = true
			}
		}
	}
	return failed
}

// --- step 2: credentials -----------------------------------------------------

// runCredentials pushes selected credentials. The store value is read here and
// never copied out of this function; the host's own source classification wins
// for api_key, credential_headers, and env sources, and a host that already
// holds a store credential is left alone unless overwrite was requested.
func (s *provisionRunState) runCredentials() {
	if s.stop() {
		return
	}
	selections := s.selectionsWithPrefix("cred:")
	if len(selections) == 0 {
		return
	}
	failedProviders := s.failedProviders()
	for _, selection := range selections {
		if s.stop() {
			return
		}
		name := strings.TrimPrefix(selection.ID, "cred:")
		label := name
		base := appwire.ProvisionItemResult{
			ID: selection.ID, Category: appwire.ProvisionCategoryCredentials, Label: label,
		}
		if failedProviders[strings.ToLower(strings.TrimSpace(name))] {
			base.Action = appwire.ProvisionResultSkipped
			base.Reason = "the provider entry this credential belongs to failed to apply"
			s.record(base)
			continue
		}
		if s.codexInstance(name) {
			base.Action = appwire.ProvisionResultActionNeeded
			base.InstanceName = name
			base.Reason = "sign in to this instance on the host; OAuth tokens are never copied"
			s.record(base)
			continue
		}
		store := s.local.creds
		if store == nil {
			base.Action = appwire.ProvisionResultSkipped
			base.Reason = "the controller's credential store is not readable"
			s.record(base)
			continue
		}
		value, ok := store.Get(name)
		if !ok || strings.TrimSpace(value) == "" {
			base.Action = appwire.ProvisionResultSkipped
			base.Reason = "the controller has no stored credential for this instance"
			s.record(base)
			continue
		}
		s.rememberCredentialSecrets(value)
		if s.pushCredential(selection, name, value, base) {
			return
		}
	}
	s.progress = append(s.progress, fmt.Sprintf("credentials: %d selected", len(selections)))
	s.flush()
}

// pushCredential pushes one credential and records its outcome. It returns
// true when the run must stop because the channel dropped.
func (s *provisionRunState) pushCredential(selection appwire.ProvisionSelection, name, value string, base appwire.ProvisionItemResult) bool {
	kind := hosts.ClassifyStoredCredential(value)
	if kind == hosts.CredKindUnrecognized {
		base.Action = appwire.ProvisionResultSkipped
		base.Reason = "the stored value begins with a brace or bracket, so it cannot be told apart from a credential document and is never copied"
		s.record(base)
		return false
	}
	var status appwire.AuthStatusResponse
	if err := s.call(appwire.AuthStatusParams{Provider: name}, appwire.MethodEvenerAuthStatus, &status); err != nil {
		base.Action = appwire.ProvisionResultFailed
		base.Reason = err.Error()
		s.record(base)
		return s.failed(err)
	}
	if kind == hosts.CredKindGoogleJSON {
		if proceed, stop := s.allowCredentialDestination(name, base); !proceed {
			return stop
		}
		return s.pushGoogleCredential(selection, name, value, status, base)
	}
	// A host store value can only be replaced through the conditional write.
	if status.ActiveSource == "store" && !selection.Overwrite {
		base.Action = appwire.ProvisionResultSkipped
		base.Reason = "the host already stores a credential for this instance; overwrite was not requested"
		s.record(base)
		return false
	}
	if proceed, stop := s.allowCredentialDestination(name, base); !proceed {
		return stop
	}
	var resp appwire.ApiKeyConditionalSetResponse
	params := appwire.ApiKeyConditionalSetParams{
		Provider:         name,
		Value:            value,
		ExpectedSource:   status.ActiveSource,
		ExpectedRevision: status.ConfigRevision,
	}
	if err := s.call(params, appwire.MethodEvenerAuthApiKeyConditionalSet, &resp); err != nil {
		base.Action = appwire.ProvisionResultFailed
		base.Reason = err.Error()
		s.record(base)
		return s.failed(err)
	}
	base.Action = conditionalSetAction(resp.Action)
	base.Reason = resp.Reason
	s.record(base)
	return false
}

// allowCredentialDestination refuses a push when the host's live instance
// resolves a different destination than the controller's, so a key never
// travels to a gateway the host defined itself.
func (s *provisionRunState) allowCredentialDestination(name string, base appwire.ProvisionItemResult) (proceed, stop bool) {
	localInst, hasLocal := s.localInstance(name)
	if !hasLocal {
		return true, false
	}
	remoteInst, hasRemote := s.remoteInstance(name)
	if err := s.remoteInstancesErr; err != nil {
		s.recordFailed(base.Category, base.ID, base.Label, err.Error())
		return false, s.failed(err)
	}
	if hasRemote && !sameInstanceDestination(localInst, remoteInst) {
		base.Action, base.Reason = appwire.ProvisionResultSkipped,
			"the host's instance points to a different destination than the controller; overwrite the provider definition first"
		s.record(base)
		return false, false
	}
	return true, false
}

// pushGoogleCredential sends a Google credential JSON only when the instance is
// explicitly selected. An ambient ADC source or an existing host store value is
// left alone unless the selection asks to overwrite it.
func (s *provisionRunState) pushGoogleCredential(
	selection appwire.ProvisionSelection, name, value string,
	status appwire.AuthStatusResponse, base appwire.ProvisionItemResult,
) bool {
	existing := status.HasStoredFile || status.ActiveSource == "store"
	if !selection.Overwrite && existing {
		base.Action = appwire.ProvisionResultSkipped
		base.Reason = "the host already stores Google credentials for this instance; overwrite was not requested"
		s.record(base)
		return false
	}
	if !selection.Overwrite && status.ActiveSource == "adc" {
		base.Action = appwire.ProvisionResultSkipped
		base.Reason = "the host resolves this instance from ambient Google application-default credentials"
		s.record(base)
		return false
	}
	var resp appwire.AuthStatusResponse
	params := appwire.AuthCredentialJsonSetParams{
		Provider:                    name,
		Value:                       value,
		ExpectedEndpointFingerprint: s.remoteEndpointFingerprint(name),
	}
	if err := s.call(params, appwire.MethodEvenerAuthCredentialJsonSet, &resp); err != nil {
		base.Action = appwire.ProvisionResultFailed
		base.Reason = err.Error()
		s.record(base)
		return s.failed(err)
	}
	base.Action = appwire.ProvisionResultAdded
	if existing {
		base.Action = appwire.ProvisionResultUpdated
	}
	s.record(base)
	return false
}

// codexInstance reports whether the controller holds a signed-in Codex OAuth
// instance under this name, whose token is never copied to another host.
func (s *provisionRunState) codexInstance(name string) bool {
	for _, instance := range s.local.listing.Instances {
		if !strings.EqualFold(instance.Name, name) {
			continue
		}
		if instance.Auth == registry.AuthOAuthOpenAICodex {
			return true
		}
	}
	return false
}

// remoteInstance returns the host's own listing entry for this instance,
// fetched once per run. The entry answers both the destination comparison and
// the endpoint fingerprint credentialJson/set expects.
func (s *provisionRunState) remoteInstance(name string) (appwire.InstanceEntry, bool) {
	if !s.remoteInstancesRead {
		s.remoteInstancesRead = true
		s.remoteInstances = map[string]appwire.InstanceEntry{}
		var listing appwire.InstanceListResponse
		if err := s.call(appwire.EmptyParams{}, appwire.MethodEvenerInstanceList, &listing); err != nil {
			s.remoteInstancesErr = err
		} else {
			for _, descriptor := range listing.AvailableProviders {
				if descriptor.Setup != nil {
					s.remoteInstances[strings.ToLower(strings.TrimSpace(descriptor.Setup.Name))] = *descriptor.Setup
				}
			}
			for _, entry := range listing.Instances {
				s.remoteInstances[strings.ToLower(strings.TrimSpace(entry.Name))] = entry
			}
		}
	}
	entry, ok := s.remoteInstances[strings.ToLower(strings.TrimSpace(name))]
	return entry, ok
}

// remoteEndpointFingerprint returns the remote host's own fingerprint for this
// instance. It is keyed by the receiving hub's state key, so only the remote
// listing can produce the fence credentialJson/set expects.
func (s *provisionRunState) remoteEndpointFingerprint(name string) string {
	entry, _ := s.remoteInstance(name)
	return entry.EndpointFingerprint
}

// localInstance returns the controller's own listing entry for this instance.
func (s *provisionRunState) localInstance(name string) (appwire.InstanceEntry, bool) {
	for _, descriptor := range s.local.listing.AvailableProviders {
		if descriptor.Setup != nil && strings.EqualFold(strings.TrimSpace(descriptor.Setup.Name), strings.TrimSpace(name)) {
			return *descriptor.Setup, true
		}
	}
	for _, entry := range s.local.listing.Instances {
		if strings.EqualFold(strings.TrimSpace(entry.Name), strings.TrimSpace(name)) {
			return entry, true
		}
	}
	return appwire.InstanceEntry{}, false
}

// sameInstanceDestination reports whether two listings resolve the same
// endpoint; Vars and BaseURL are compared because a template can point at
// another gateway without changing ProviderID.
func sameInstanceDestination(local, remote appwire.InstanceEntry) bool {
	return strings.EqualFold(strings.TrimSpace(local.ProviderID), strings.TrimSpace(remote.ProviderID)) &&
		local.Protocol == remote.Protocol && local.Surface == remote.Surface && local.Auth == remote.Auth &&
		strings.TrimRight(strings.TrimSpace(local.BaseURL), "/") == strings.TrimRight(strings.TrimSpace(remote.BaseURL), "/") &&
		maps.Equal(local.Vars, remote.Vars)
}

func conditionalSetAction(action string) appwire.ProvisionResultAction {
	switch action {
	case appwire.ApiKeyConditionalSetActionAdded:
		return appwire.ProvisionResultAdded
	case appwire.ApiKeyConditionalSetActionUpdated:
		return appwire.ProvisionResultUpdated
	case appwire.ApiKeyConditionalSetActionSkipped:
		return appwire.ProvisionResultSkipped
	}
	return appwire.ProvisionResultFailed
}

// --- step 3: marketplaces and plugins ---------------------------------------

// runPlugins reconciles selected marketplaces first, then the selected plugins.
// A marketplace that failed, or a conflict left skipped without overwrite,
// skips every plugin that depends on it without dialing. A marketplace the
// controller references in place cannot be reconstructed on another host, so
// it and its plugins are refused rather than registered with a path the host
// cannot resolve.
func (s *provisionRunState) runPlugins() {
	if s.stop() {
		return
	}
	marketplaces := s.selectionsWithPrefix("marketplace:")
	plugins := s.selectionsWithPrefix("plugin:")
	if len(marketplaces) == 0 && len(plugins) == 0 {
		return
	}
	localMarketplaces := make(map[string]appwire.MarketplaceEntry, len(s.local.marketplaces))
	for _, entry := range s.local.marketplaces {
		localMarketplaces[entry.Name] = entry
	}
	blocked := map[string]bool{}
	// A marketplace added, edited, or refreshed earlier in this run already
	// carries a current catalog; installs from it reuse that fetch instead of
	// refreshing again for every missing plugin.
	freshMarketplaces := map[string]bool{}
	refreshFailed := map[string]error{}
	// catalogPlugins caches the plugin names each marketplace's checkout
	// already lists, so an install the host can already serve needs no refresh:
	// an offline origin cannot then block it. A browse that failed caches an
	// empty catalog, which lets the install fall back to one refresh.
	catalogPlugins := map[string]map[string]bool{}
	// The host's marketplace registration decides where a plugin install
	// would come from, so a plugin-only selection reads the list too.
	var listedMarketplaces appwire.MarketplaceListResponse
	var marketplaceListErr error
	if err := s.call(appwire.EmptyParams{}, appwire.MethodEvenerMarketplaceList, &listedMarketplaces); err != nil {
		for _, selection := range marketplaces {
			blocked[strings.TrimPrefix(selection.ID, "marketplace:")] = true
			s.record(appwire.ProvisionItemResult{
				ID: selection.ID, Category: appwire.ProvisionCategoryPlugins,
				Label:  strings.TrimPrefix(selection.ID, "marketplace:"),
				Action: appwire.ProvisionResultFailed, Reason: err.Error(),
			})
		}
		marketplaceListErr = err
		if s.failed(err) {
			return
		}
	}
	remoteMarketplaces := make(map[string]appwire.MarketplaceEntry, len(listedMarketplaces.Marketplaces))
	for _, entry := range listedMarketplaces.Marketplaces {
		remoteMarketplaces[entry.Name] = entry
	}
	if marketplaceListErr == nil {
		for _, selection := range marketplaces {
			if s.stop() {
				return
			}
			name := strings.TrimPrefix(selection.ID, "marketplace:")
			base := appwire.ProvisionItemResult{
				ID: selection.ID, Category: appwire.ProvisionCategoryPlugins, Label: name,
			}
			local, ok := localMarketplaces[name]
			if !ok {
				base.Action = appwire.ProvisionResultFailed
				base.Reason = "the controller no longer has this marketplace"
				s.record(base)
				continue
			}
			if !portableMarketplaceKind(local.Source.Kind) {
				base.Action = appwire.ProvisionResultSkipped
				base.Reason = "a locally referenced marketplace cannot be provisioned remotely"
				s.record(base)
				blocked[name] = true
				continue
			}
			remote, found := remoteMarketplaces[name]
			switch {
			case !found:
				var resp appwire.MarketplaceListResponse
				if err := s.call(appwire.MarketplaceAddParams{Name: name, Source: local.Source}, appwire.MethodEvenerMarketplaceAdd, &resp); err != nil {
					base.Action = appwire.ProvisionResultFailed
					base.Reason = err.Error()
					s.record(base)
					blocked[name] = true
					if s.failed(err) {
						return
					}
					continue
				}
				base.Action = appwire.ProvisionResultAdded
				remoteMarketplaces[name] = appwire.MarketplaceEntry{Name: name, Source: local.Source}
				freshMarketplaces[name] = true
			case reflect.DeepEqual(remote.Source, local.Source):
				base.Action = appwire.ProvisionResultUnchanged
			case !selection.Overwrite:
				base.Action = appwire.ProvisionResultSkipped
				base.Reason = "the host already registers this marketplace with a different source; overwrite was not requested"
				blocked[name] = true
			default:
				var resp appwire.MarketplaceListResponse
				source := local.Source
				params := appwire.MarketplaceEditParams{Name: name, Source: &source}
				if err := s.call(params, appwire.MethodEvenerMarketplaceEdit, &resp); err != nil {
					base.Action = appwire.ProvisionResultFailed
					base.Reason = err.Error()
					s.record(base)
					blocked[name] = true
					if s.failed(err) {
						return
					}
					continue
				}
				base.Action = appwire.ProvisionResultUpdated
				remoteMarketplaces[name] = appwire.MarketplaceEntry{Name: name, Source: local.Source}
				freshMarketplaces[name] = true
			}
			s.record(base)
		}
		s.progress = append(s.progress, fmt.Sprintf("marketplaces: %d selected", len(marketplaces)))
	}
	s.flush()

	if len(plugins) == 0 {
		return
	}
	// Without the marketplace list, every plugin is skipped before dialing.
	if marketplaceListErr != nil {
		for _, selection := range plugins {
			s.record(appwire.ProvisionItemResult{
				ID: selection.ID, Category: appwire.ProvisionCategoryPlugins,
				Label:  pluginSelectionLabel(selection.ID),
				Action: appwire.ProvisionResultSkipped,
				Reason: "the host's marketplace list could not be read, so this plugin's marketplace is unknown",
			})
		}
		s.flush()
		return
	}
	var remotePlugins appwire.PluginListResponse
	if err := s.call(appwire.EmptyParams{}, appwire.MethodEvenerPluginList, &remotePlugins); err != nil {
		for _, selection := range plugins {
			s.record(appwire.ProvisionItemResult{
				ID: selection.ID, Category: appwire.ProvisionCategoryPlugins,
				Label:  pluginSelectionLabel(selection.ID),
				Action: appwire.ProvisionResultFailed, Reason: err.Error(),
			})
		}
		s.failed(err)
		return
	}
	localPlugins := make(map[string]appwire.PluginEntry, len(s.local.plugins))
	for _, entry := range s.local.plugins {
		localPlugins[pluginKey(entry.Plugin, entry.Marketplace)] = entry
	}
	for _, selection := range plugins {
		if s.stop() {
			return
		}
		plugin, marketplace, ok := splitPluginSelection(selection.ID)
		base := appwire.ProvisionItemResult{
			ID: selection.ID, Category: appwire.ProvisionCategoryPlugins,
			Label: pluginSelectionLabel(selection.ID),
		}
		if !ok {
			base.Action = appwire.ProvisionResultFailed
			base.Reason = "the plugin selection is not in plugin@marketplace form"
			s.record(base)
			continue
		}
		local, ok := localPlugins[pluginKey(plugin, marketplace)]
		if !ok {
			base.Action = appwire.ProvisionResultFailed
			base.Reason = "the controller no longer has this plugin"
			s.record(base)
			continue
		}
		if blocked[marketplace] {
			base.Action = appwire.ProvisionResultSkipped
			base.Reason = "the marketplace this plugin comes from did not apply"
			s.record(base)
			continue
		}
		if row, known := localMarketplaces[marketplace]; known && !portableMarketplaceKind(row.Source.Kind) {
			base.Action = appwire.ProvisionResultSkipped
			base.Reason = "a locally referenced marketplace cannot be provisioned remotely"
			s.record(base)
			continue
		}
		remote, found := findPlugin(remotePlugins.Plugins, plugin, marketplace)
		if !found {
			// A host that registers this marketplace name with a different
			// source would install the plugin from someone else's repository.
			localMarketplace, hasLocalMarketplace := localMarketplaces[marketplace]
			remoteMarketplace, hasRemoteMarketplace := remoteMarketplaces[marketplace]
			if !hasLocalMarketplace || !hasRemoteMarketplace ||
				!sameMarketplaceSource(localMarketplace.Source, remoteMarketplace.Source) {
				base.Action = appwire.ProvisionResultSkipped
				base.Reason = "host marketplace does not match the controller's source"
				s.record(base)
				continue
			}
			// An install reads the host's existing checkout, which may predate
			// the plugin. Browsing the matching marketplace reads the catalog
			// the host already has: a plugin it lists installs directly, so an
			// offline origin cannot block an install from the checkout. Only a
			// plugin missing from that catalog refreshes the marketplace once;
			// a second missing plugin from the same marketplace reuses it, and
			// a failed refresh fails fast instead of stalling on another fetch.
			if !freshMarketplaces[marketplace] {
				if _, browsed := catalogPlugins[marketplace]; !browsed {
					var browse appwire.MarketplaceBrowseResponse
					err := s.call(appwire.MarketplaceBrowseParams{Name: marketplace}, appwire.MethodEvenerMarketplaceBrowse, &browse)
					if err != nil {
						if s.failed(err) {
							base.Action = appwire.ProvisionResultFailed
							base.Reason = err.Error()
							s.record(base)
							return
						}
						catalogPlugins[marketplace] = map[string]bool{}
					} else {
						catalog := make(map[string]bool, len(browse.Plugins))
						for _, entry := range browse.Plugins {
							catalog[entry.Name] = true
						}
						catalogPlugins[marketplace] = catalog
					}
				}
				if !catalogPlugins[marketplace][plugin] {
					if prevErr, alreadyFailed := refreshFailed[marketplace]; alreadyFailed {
						base.Action = appwire.ProvisionResultFailed
						base.Reason = prevErr.Error()
						s.record(base)
						continue
					}
					var refreshed appwire.MarketplaceListResponse
					if err := s.call(appwire.MarketplaceNameParams{Name: marketplace}, appwire.MethodEvenerMarketplaceRefresh, &refreshed); err != nil {
						base.Action = appwire.ProvisionResultFailed
						base.Reason = err.Error()
						s.record(base)
						refreshFailed[marketplace] = err
						if s.failed(err) {
							return
						}
						continue
					}
					freshMarketplaces[marketplace] = true
				}
			}
			var resp appwire.PluginListResponse
			params := appwire.PluginRefParams{Plugin: plugin, Marketplace: marketplace}
			if err := s.call(params, appwire.MethodEvenerPluginInstall, &resp); err != nil {
				base.Action = appwire.ProvisionResultFailed
				base.Reason = err.Error()
				s.record(base)
				if s.failed(err) {
					return
				}
				continue
			}
			base.Action = appwire.ProvisionResultAdded
			// A fresh install is enabled and not auto-upgrading.
			remote = appwire.PluginEntry{Plugin: plugin, Marketplace: marketplace, Enabled: true}
			if entry, ok := findPlugin(resp.Plugins, plugin, marketplace); ok {
				remote = entry
			}
		} else {
			// An installed plugin keeps the host's settings unless the
			// selection asks to overwrite them.
			if local.Enabled == remote.Enabled && local.AutoUpgrade == remote.AutoUpgrade {
				base.Action = appwire.ProvisionResultUnchanged
				s.record(base)
				continue
			}
			if !selection.Overwrite {
				base.Action = appwire.ProvisionResultSkipped
				base.Reason = "host already has this plugin installed with different settings; overwrite was not requested"
				s.record(base)
				continue
			}
			base.Action = appwire.ProvisionResultUpdated
		}
		if err := s.reconcilePlugin(plugin, marketplace, local, remote); err != nil {
			base.Action = appwire.ProvisionResultFailed
			base.Reason = err.Error()
			s.record(base)
			if s.failed(err) {
				return
			}
			continue
		}
		s.record(base)
	}
	s.progress = append(s.progress, fmt.Sprintf("plugins: %d selected", len(plugins)))
	s.flush()
}

// reconcilePlugin applies the local enable/disable and auto-upgrade state.
func (s *provisionRunState) reconcilePlugin(plugin, marketplace string, local, remote appwire.PluginEntry) error {
	params := appwire.PluginRefParams{Plugin: plugin, Marketplace: marketplace}
	if local.Enabled != remote.Enabled {
		var resp appwire.PluginListResponse
		method := appwire.MethodEvenerPluginDisable
		if local.Enabled {
			method = appwire.MethodEvenerPluginEnable
		}
		if err := s.call(params, method, &resp); err != nil {
			return err
		}
	}
	if local.AutoUpgrade != remote.AutoUpgrade {
		var resp appwire.PluginListResponse
		params := appwire.PluginSetAutoUpgradeParams{
			Plugin: plugin, Marketplace: marketplace, AutoUpgrade: local.AutoUpgrade,
		}
		if err := s.call(params, appwire.MethodEvenerPluginSetAutoUpgrade, &resp); err != nil {
			return err
		}
	}
	return nil
}

func pluginKey(plugin, marketplace string) string { return plugin + "\x00" + marketplace }

func findPlugin(entries []appwire.PluginEntry, plugin, marketplace string) (appwire.PluginEntry, bool) {
	for _, entry := range entries {
		if entry.Plugin == plugin && entry.Marketplace == marketplace {
			return entry, true
		}
	}
	return appwire.PluginEntry{}, false
}

// splitPluginSelection splits plugin:<plugin>@<marketplace> at the last @, so a
// plugin name that itself contains one still resolves.
func splitPluginSelection(id string) (string, string, bool) {
	rest, ok := strings.CutPrefix(id, "plugin:")
	if !ok {
		return "", "", false
	}
	at := strings.LastIndex(rest, "@")
	if at <= 0 || at == len(rest)-1 {
		return "", "", false
	}
	return rest[:at], rest[at+1:], true
}

func pluginSelectionLabel(id string) string {
	rest, _ := strings.CutPrefix(id, "plugin:")
	return rest
}

// --- step 4: AGENTS.md -------------------------------------------------------

func (s *provisionRunState) runAgentsDoc() {
	if s.stop() || !s.selected("agents-doc") {
		return
	}
	base := appwire.ProvisionItemResult{
		ID: "agents-doc", Category: appwire.ProvisionCategoryAgentsDoc, Label: agent.UserDocFile,
	}
	doc, err := s.provisioner.agentsDoc.Get()
	if err != nil {
		base.Action = appwire.ProvisionResultFailed
		base.Reason = err.Error()
		s.record(base)
		return
	}
	// An absent or empty document is nothing to provision: writing it would
	// erase the host's own instructions.
	if !doc.Exists || doc.Content == "" {
		base.Action = appwire.ProvisionResultSkipped
		base.Reason = "the controller has no AGENTS.md to provision"
		s.record(base)
		return
	}
	local := doc.Content
	var remote appwire.AgentsDocResponse
	if err := s.call(appwire.EmptyParams{}, appwire.MethodEvenerSettingsAgentsDocGet, &remote); err != nil {
		base.Action = appwire.ProvisionResultFailed
		base.Reason = err.Error()
		s.record(base)
		s.failed(err)
		return
	}
	switch {
	case remote.Exists && remote.Content == local:
		base.Action = appwire.ProvisionResultUnchanged
	case remote.Exists && !s.overwrite("agents-doc"):
		base.Action = appwire.ProvisionResultSkipped
		base.Reason = "the host holds a different AGENTS.md; overwrite was not requested"
	default:
		var resp appwire.AgentsDocResponse
		if err := s.call(appwire.AgentsDocSetParams{Content: local}, appwire.MethodEvenerSettingsAgentsDocSet, &resp); err != nil {
			base.Action = appwire.ProvisionResultFailed
			base.Reason = err.Error()
			s.record(base)
			s.failed(err)
			return
		}
		base.Action = appwire.ProvisionResultAdded
		if remote.Exists {
			base.Action = appwire.ProvisionResultUpdated
		}
	}
	s.record(base)
	s.progress = append(s.progress, "AGENTS.md applied")
	s.flush()
}

func (s *provisionRunState) selected(id string) bool {
	for _, selection := range s.work.selections {
		if selection.ID == id {
			return true
		}
	}
	return false
}

// --- step 5: portable launch defaults ---------------------------------------

func (s *provisionRunState) runLaunchDefaults() {
	if s.stop() {
		return
	}
	selections := s.selectionsWithPrefix("launch:")
	if len(selections) == 0 {
		return
	}
	failAll := func(reason string) {
		for _, selection := range selections {
			s.record(appwire.ProvisionItemResult{
				ID: selection.ID, Category: appwire.ProvisionCategoryLaunchDefaults,
				Label:  strings.TrimPrefix(selection.ID, "launch:"),
				Action: appwire.ProvisionResultFailed, Reason: reason,
			})
		}
		s.progress = append(s.progress, "launch defaults: "+s.sanitize(reason))
		s.flush()
	}
	if s.local.launchErr != nil {
		failAll(s.local.launchErr.Error())
		return
	}
	var wire appwire.LaunchConfigLayer
	if err := s.call(appwire.LaunchConfigGetLayerParams{CWD: "/", Layer: "global"}, appwire.MethodEvenerLaunchGetLayer, &wire); err != nil {
		failAll(err.Error())
		s.failed(err)
		return
	}
	selectedFields := make(map[string]bool, len(selections))
	overwriteFields := make(map[string]bool, len(selections))
	for _, selection := range selections {
		field := strings.TrimPrefix(selection.ID, "launch:")
		selectedFields[field] = true
		if selection.Overwrite {
			overwriteFields[field] = true
		}
	}
	merged, outcomes := hostprovision.MergePortableLaunchLayer(launchconfig.FromWire(wire), s.local.launch, selectedFields, overwriteFields)
	byField := make(map[string]hostprovision.LaunchMergeOutcome, len(outcomes))
	changed := false
	for _, outcome := range outcomes {
		byField[outcome.Field] = outcome
		if outcome.Action == hostprovision.ActionAdded || outcome.Action == hostprovision.ActionUpdated {
			changed = true
		}
	}
	if changed {
		params := appwire.LaunchConfigSetLayerParams{CWD: "/", Layer: "global", Config: launchconfig.ToWire(merged)}
		var resp appwire.LaunchConfigResolved
		if err := s.call(params, appwire.MethodEvenerLaunchSetLayer, &resp); err != nil {
			for _, selection := range selections {
				s.record(appwire.ProvisionItemResult{
					ID: selection.ID, Category: appwire.ProvisionCategoryLaunchDefaults,
					Label:  strings.TrimPrefix(selection.ID, "launch:"),
					Action: appwire.ProvisionResultFailed, Reason: err.Error(),
				})
			}
			s.failed(err)
			return
		}
	}
	for _, selection := range selections {
		field := strings.TrimPrefix(selection.ID, "launch:")
		base := appwire.ProvisionItemResult{
			ID: selection.ID, Category: appwire.ProvisionCategoryLaunchDefaults, Label: field,
		}
		outcome, ok := byField[field]
		if !ok {
			base.Action = appwire.ProvisionResultSkipped
			base.Reason = "the controller no longer sets this field"
			s.record(base)
			continue
		}
		base.Action = provisionResultAction(outcome.Action)
		base.Reason = outcome.Reason
		s.record(base)
	}
	s.progress = append(s.progress, fmt.Sprintf("launch defaults: %d selected", len(selections)))
	s.flush()
}

func provisionResultAction(action string) appwire.ProvisionResultAction {
	switch action {
	case hostprovision.ActionAdded:
		return appwire.ProvisionResultAdded
	case hostprovision.ActionUpdated:
		return appwire.ProvisionResultUpdated
	case hostprovision.ActionUnchanged:
		return appwire.ProvisionResultUnchanged
	case hostprovision.ActionSkipped:
		return appwire.ProvisionResultSkipped
	}
	return appwire.ProvisionResultFailed
}

// --- step 6: user files ------------------------------------------------------

func (s *provisionRunState) runUserFiles() {
	if s.stop() {
		return
	}
	userRoot := s.local.userRoot
	if userRoot == "" {
		if s.local.userRootErr != "" {
			s.failUserFileSelections(s.local.userRootErr)
			return
		}
		userRoot = s.provisioner.userRoot
	}
	s.runMCPAndCommands(userRoot)
	if s.stop() {
		return
	}
	s.runSkillBatches(userRoot)
}

// failUserFileSelections records every user-file selection failed for one
// category-level reason.
func (s *provisionRunState) failUserFileSelections(reason string) {
	for _, selection := range s.work.selections {
		if selection.ID == "" || s.done[selection.ID] {
			continue
		}
		if !strings.HasPrefix(selection.ID, "mcp:") && !strings.HasPrefix(selection.ID, "skill:") && !strings.HasPrefix(selection.ID, "command:") {
			continue
		}
		s.record(appwire.ProvisionItemResult{
			ID: selection.ID, Category: appwire.ProvisionCategoryUserFiles,
			Label:  userFileLabel(selection.ID),
			Action: appwire.ProvisionResultFailed, Reason: reason,
		})
	}
}

// runMCPAndCommands streams the selected mcp.json servers and commands in
// batches: an entry too large for a batch fails alone, so the rest still apply.
func (s *provisionRunState) runMCPAndCommands(userRoot string) {
	var batch provisionConfigBatch
	for _, selection := range s.work.selections {
		if s.stop() {
			return
		}
		want := appwire.ProvisionItemResult{ID: selection.ID, Category: appwire.ProvisionCategoryUserFiles}
		if name, ok := strings.CutPrefix(selection.ID, "mcp:"); ok {
			want.Label = name
			raw, ok := s.local.mcpServers[name]
			if !ok {
				s.recordFailed(want.Category, want.ID, name, "the controller's mcp.json no longer has this server")
				continue
			}
			payload := appwire.ProvisionMCPServerPayload{
				Name: name, RawJSON: raw, Overwrite: selection.Overwrite,
			}
			if batch.queue(s, want, payload, func() { batch.params.MCPServers = append(batch.params.MCPServers, payload) }) {
				return
			}
		}
		if name, ok := strings.CutPrefix(selection.ID, "command:"); ok {
			want.Label = name
			content, err := hostprovision.ReadUserCommandFile(userRoot, name)
			if err != nil {
				s.recordFailed(want.Category, want.ID, name, err.Error())
				continue
			}
			payload := appwire.ProvisionCommandPayload{
				Name: name, Content: content, Overwrite: selection.Overwrite,
			}
			if batch.queue(s, want, payload, func() { batch.params.Commands = append(batch.params.Commands, payload) }) {
				return
			}
		}
	}
	if batch.size > 0 && !s.stop() {
		s.sendConfigBatch(&batch, "mcp.json and commands")
	}
}

// provisionConfigBatch is one applyConfig request released as it is written.
type provisionConfigBatch struct {
	params   appwire.HostProvisionApplyConfigParams
	expected []appwire.ProvisionItemResult
	size     int
}

// queue marshals one entry into the pending batch, sending that batch first
// when the entry would push it over the target. It reports whether to stop.
func (b *provisionConfigBatch) queue(s *provisionRunState, want appwire.ProvisionItemResult, payload any, appendPayload func()) bool {
	encoded, err := json.Marshal(payload)
	if err != nil {
		s.recordFailed(want.Category, want.ID, want.Label, err.Error())
		return false
	}
	size := len(encoded) + 32
	if size > provisionConfigBatchTargetBytes {
		s.recordFailed(want.Category, want.ID, want.Label, "this entry exceeds the per-request transfer limit")
		return false
	}
	if b.size > 0 && b.size+size > provisionConfigBatchTargetBytes {
		if s.sendConfigBatch(b, "mcp.json and commands") {
			return true
		}
	}
	appendPayload()
	b.expected = append(b.expected, want)
	b.size += size
	return false
}

// sendConfigBatch writes the accumulated batch, records its per-item outcomes,
// and releases it before the caller reads another entry. It reports whether to stop.
func (s *provisionRunState) sendConfigBatch(batch *provisionConfigBatch, progress string) bool {
	sent, wants := batch.params, batch.expected
	*batch = provisionConfigBatch{}
	results, err := s.applyConfig(sent)
	if err != nil {
		for _, want := range wants {
			s.recordFailed(want.Category, want.ID, want.Label, err.Error())
		}
		if s.failed(err) || s.stop() {
			return true
		}
		s.flush()
		return false
	}
	s.applyResults(wants, results)
	s.progress = append(s.progress, fmt.Sprintf("%s: batch of %d applied", progress, len(wants)))
	s.flush()
	return false
}

func (s *provisionRunState) recordFailed(category appwire.ProvisionCategory, id, label, reason string) {
	s.record(appwire.ProvisionItemResult{
		ID: id, Category: category, Label: label,
		Action: appwire.ProvisionResultFailed, Reason: reason,
	})
}

// runSkillBatches reads each selected skill and sends it in the smallest number
// of bundle writes that keeps every batch at or under SkillBatchTargetBytes.
// Each batch is sent, and its encoded payload released, before the next skill
// is read, so only one batch's bytes are live and a skill that lands while the
// host answers a batch still travels in the next one. Progress is flushed after
// each batch, so a long skill transfer is visible while it runs.
func (s *provisionRunState) runSkillBatches(userRoot string) {
	selections := s.selectionsWithPrefix("skill:")
	if len(selections) == 0 {
		return
	}
	var batch provisionConfigBatch
	for _, selection := range selections {
		if s.stop() {
			return
		}
		name := strings.TrimPrefix(selection.ID, "skill:")
		files, err := hostprovision.ReadUserSkillFiles(userRoot, name)
		if err != nil {
			s.recordFailed(appwire.ProvisionCategoryUserFiles, selection.ID, name, err.Error())
			continue
		}
		// The encoded size is known before any base64 string is allocated, so
		// a full batch is sent instead of encoding the next batch's first skill.
		size := 0
		for _, file := range files {
			size += base64.StdEncoding.EncodedLen(len(file.Content)) + len(file.RelPath) + 64
		}
		if len(batch.params.Skills) > 0 && batch.size+size > hostprovision.SkillBatchTargetBytes {
			if s.sendConfigBatch(&batch, "skills") {
				return
			}
		}
		payload := appwire.ProvisionSkillPayload{Name: name, Overwrite: selection.Overwrite}
		for _, file := range files {
			payload.Files = append(payload.Files, appwire.ProvisionSkillFile{
				RelPath:       file.RelPath,
				ContentBase64: base64.StdEncoding.EncodeToString(file.Content),
				Executable:    file.Executable,
			})
		}
		batch.params.Skills = append(batch.params.Skills, payload)
		batch.expected = append(batch.expected, appwire.ProvisionItemResult{
			ID: selection.ID, Category: appwire.ProvisionCategoryUserFiles, Label: name,
		})
		batch.size += size
	}
	if len(batch.params.Skills) > 0 && !s.stop() {
		s.sendConfigBatch(&batch, "skills")
	}
}

func userFileLabel(id string) string {
	if _, rest, ok := strings.Cut(id, ":"); ok {
		return rest
	}
	return id
}
