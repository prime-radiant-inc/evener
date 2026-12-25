package plugins

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

var (
	installAcquireLock   = acquireLock
	installEnsureFetched = func(m *Manager, ctx context.Context, marketplace string) (MarketplaceRef, error) {
		return m.ensureFetched(ctx, marketplace)
	}
	installParseCatalog     = ParseCatalog
	installFetchSource      = fetchPluginSource
	installRemoveAll        = os.RemoveAll
	installMkdirAll         = os.MkdirAll
	installRename           = os.Rename
	installManifestFallback = ensureManifestFallback
	installValidateDir      = validatePluginDir
	installManifestVersion  = pluginManifestVersion
	installLoadRegistry     = LoadRegistry
	installSaveRegistry     = SaveRegistry
)

func registryKey(plugin, marketplace string) string { return plugin + "@" + marketplace }

// loadRegistry and saveRegistry are the only ways this package reaches
// installed_plugins.json. Both derive the path through storePath, so a caller
// that never takes the store lock — List, and the update sweeps, which
// enumerate the registry before they lock anything — is refused an unresolved
// root by construction rather than by remembering to ask.
func (m *Manager) loadRegistry() (Registry, error) {
	path, err := m.storePath(registryFileName)
	if err != nil {
		return Registry{}, err
	}
	reg, err := installLoadRegistry(path)
	if err != nil {
		return Registry{}, m.storeFileFailed(err, "reading %s", registryFileName)
	}
	return reg, nil
}

// saveRegistry is the shared boundary every mutation (Install, Upgrade,
// SetEnabled/SetAutoUpgrade, Remove, and the marketplace rename path's own
// registry save) writes installed_plugins.json through, so scrubbing here
// once - installSaveRegistry's own error can name this machine's absolute
// plugin-store path directly - covers every caller instead of wrapping each
// one individually.
func (m *Manager) saveRegistry(reg Registry) error {
	path, err := m.storePath(registryFileName)
	if err != nil {
		return err
	}
	if err := installSaveRegistry(path, reg); err != nil {
		_, _ = fmt.Fprintf(m.stderr(), "warning: saving %s failed: %v\n", registryFileName, err)
		return fmt.Errorf("saving %s failed; see the hub's log for detail", registryFileName)
	}
	m.markStoreChanged(StoreChanged{Plugins: true})
	return nil
}

// catalogPlugin finds a named plugin's entry + its marketplace ref, lazily
// fetching a seeded-but-unfetched marketplace first. Callers (Install/Upgrade)
// already hold m.lockPath(), which ensureFetched requires.
func (m *Manager) catalogPlugin(ctx context.Context, marketplace, plugin string) (MarketplaceRef, CatalogPlugin, error) {
	ref, err := installEnsureFetched(m, ctx, marketplace)
	if err != nil {
		return MarketplaceRef{}, CatalogPlugin{}, err
	}
	cat, err := installParseCatalog(m.catalogRoot(ref))
	if err != nil {
		return MarketplaceRef{}, CatalogPlugin{}, m.storeFileFailed(err, "reading marketplace.json for %s", marketplace)
	}
	if p, ok := cat.plugin(plugin); ok {
		return ref, p, nil
	}
	return MarketplaceRef{}, CatalogPlugin{}, fmt.Errorf("plugin %q in marketplace %q: %w", plugin, marketplace, ErrPluginNotFound)
}

// stagePlugin resolves a plugin's source. For a directory-marketplace it returns
// the in-place dir (staged=false, empty sha, no copy). Otherwise it fetches into
// a staging dir (staged=true), audits its links, and returns that dir, the
// resolved sha and the links the audit dropped, for warnDroppedLinks; the
// caller must either commitStaged it or remove it, then remove its owned parent.
func (m *Manager) stagePlugin(ctx context.Context, marketplace, plugin string, ref MarketplaceRef, cp CatalogPlugin) (dir, sha string, dropped []string, staged bool, err error) {
	// A relative path starts at the catalog, which a git-subdir marketplace
	// keeps below the root of its repository. The repository bounds the path
	// and the plugin's links alike, so the path is taken from that root first.
	src := cp.Source
	if src.Rel && ref.Source.Kind == SourceGitSubdir {
		src.Path = filepath.Join(ref.Source.Path, src.Path)
	}
	inPlace, err := resolveCatalogSource(ref, src)
	if err != nil || inPlace != "" {
		return inPlace, "", nil, false, err
	}
	// Preparation happens under the store's private publishing area, never in
	// the content root: a fetch's Git directory must not exist where a session
	// can be granted it, even for the moment before publication.
	parent := m.publishingDir(marketplace, plugin)
	if err := installMkdirAll(parent, 0o700); err != nil {
		return "", "", nil, false, err
	}
	// A legacy marketplace may have published beneath any fixed scratch
	// name. Reserve a fresh container, including fetchPluginSource's sibling
	// clone scratch, and remove only this invocation's container.
	owned, err := os.MkdirTemp(parent, ".staging-")
	if err != nil {
		return "", "", nil, false, err
	}
	// The marker proves this container is ours before anything is fetched into
	// it, so a later sweep can tell an abandoned fetch from someone else's
	// directory wearing the same prefix.
	if err := os.WriteFile(filepath.Join(owned, stagingMarker), nil, 0o600); err != nil {
		_ = installRemoveAll(owned)
		return "", "", nil, false, err
	}
	staging := filepath.Join(owned, "payload")
	sha, err = installFetchSource(ctx, src, ref.InstallLocation, staging)
	if err != nil {
		_ = installRemoveAll(owned)
		return "", "", nil, false, err
	}
	// The audit runs before anything reads the staged tree, so manifest
	// synthesis and validation see only the links that will be published.
	dropped, err = auditPluginContent(staging)
	if err != nil {
		_ = installRemoveAll(owned)
		return "", "", nil, false, err
	}
	return staging, sha, dropped, true, nil
}

// commitStaged publishes a staging dir stagePlugin prepared and audited. It
// never replaces a published revision, even when the source revisits an older
// SHA.
func (m *Manager) commitStaged(marketplace, plugin, staging, sha string) (string, error) {
	if (isGitName(marketplace) || isGitName(plugin)) && m.managedContentClean() {
		// Invalidate before even creating the namespace. If this write fails,
		// preserve the content that the previous clean marker describes.
		if err := m.writeManagedContentState(managedContentUnverified); err != nil {
			_ = installRemoveAll(staging)
			return "", err
		}
	}
	parent := filepath.Join(m.cacheDir(), marketplace, plugin)
	if err := installMkdirAll(parent, 0o755); err != nil {
		_ = installRemoveAll(staging)
		return "", err
	}
	final := ""
	if sha != "" {
		candidate := filepath.Join(parent, sha)
		if _, err := os.Lstat(candidate); os.IsNotExist(err) {
			final = candidate
		} else if err != nil {
			_ = installRemoveAll(staging)
			return "", err
		}
	}
	if final == "" {
		// MkdirTemp reserves a sibling while the store lock is held. Remove
		// only that empty reservation before renaming into its unique name.
		reserved, err := os.MkdirTemp(parent, "revision-")
		if err != nil {
			_ = installRemoveAll(staging)
			return "", err
		}
		if err := os.Remove(reserved); err != nil {
			_ = installRemoveAll(reserved)
			_ = installRemoveAll(staging)
			return "", err
		}
		final = reserved
	}
	if err := publishStaged(staging, final, installRename); err != nil {
		_ = installRemoveAll(staging)
		return "", err
	}
	return final, nil
}

// Install installs plugin from marketplace, enabled.
func (m *Manager) Install(ctx context.Context, plugin, marketplace string) (InstallEntry, error) {
	release, err := m.lockStore(ctx, installAcquireLock, 30*time.Second)
	if err != nil {
		return InstallEntry{}, err
	}
	defer release()

	if err := validNameComponent("marketplace", marketplace); err != nil {
		return InstallEntry{}, err
	}
	if err := validNameComponent("plugin", plugin); err != nil {
		return InstallEntry{}, err
	}

	ref, cp, err := m.catalogPlugin(ctx, marketplace, plugin)
	if err != nil {
		return InstallEntry{}, err
	}
	dir, sha, dropped, staged, err := m.stagePlugin(ctx, marketplace, plugin, ref, cp)
	if err != nil {
		return InstallEntry{}, err
	}
	if staged {
		staging := dir
		defer func() { _ = installRemoveAll(filepath.Dir(staging)) }()
	}
	note, err := installManifestFallback(dir, staged, cp)
	if err != nil {
		return InstallEntry{}, err
	}
	if err := installValidateDir(dir); err != nil {
		return InstallEntry{}, fmt.Errorf("installed plugin failed validation: %w", err)
	}
	if staged {
		final, cerr := m.commitStaged(marketplace, plugin, dir, sha)
		if cerr != nil {
			return InstallEntry{}, cerr
		}
		dir = final
	}

	now := m.now().UTC()
	entry := InstallEntry{
		InstallPath:  dir,
		Version:      computeVersion(installManifestVersion(dir), cp.Source.Ref, sha),
		GitCommitSha: sha,
		InstalledAt:  now,
		LastUpdated:  now,
		Enabled:      true,
		AutoUpgrade:  false,
		Source:       cp.Source,
		Note:         note,
	}
	reg, err := m.loadRegistry()
	if err != nil {
		return InstallEntry{}, err
	}
	reg.Plugins[registryKey(plugin, marketplace)] = []InstallEntry{entry}
	if err := m.saveRegistry(reg); err != nil {
		return InstallEntry{}, err
	}
	m.warnDroppedLinks(registryKey(plugin, marketplace), dropped)
	return entry, nil
}

// Upgrade re-resolves plugin from its marketplace. If the sha changed it
// validates in staging, publishes a new immutable directory, and repoints the
// registry. GC retains the prior directory for live and resumable sessions.
// If the sha is unchanged (or the source is an in-place directory) it is a true
// no-op: the staging clone is discarded and the published dir is never touched.
//
// Upgrade always upgrades once called, regardless of the plugin's AutoUpgrade
// flag: it is the explicit-consent path (`evener plugin upgrade`, UpdateAll).
// The auto-upgrade daemon uses upgradeAuto instead, which re-checks the flag
// under the same lock immediately before acting — see upgradeLocked.
func (m *Manager) Upgrade(ctx context.Context, plugin, marketplace string) (InstallEntry, error) {
	release, err := m.lockStore(ctx, installAcquireLock, 30*time.Second)
	if err != nil {
		return InstallEntry{}, err
	}
	defer release()
	entry, _, _, err := m.upgradeLocked(ctx, plugin, marketplace, false)
	return entry, err
}

// upgradeLocked contains the actual mechanics of Upgrade. The caller MUST
// already hold m.lockPath() for the duration of this call (Upgrade and
// upgradeAuto both acquire it before calling in).
//
// If requireAutoUpgrade is true, the plugin's CURRENT AutoUpgrade flag and
// whether its source can upgrade are read fresh from the registry — under the
// lock the caller is holding, immediately before any fetch — and the upgrade is
// skipped (skipped=true, no error) if the plugin is no longer eligible. This
// is what lets the auto-upgrade daemon honor a SetAutoUpgrade(false) (or a
// switch to a directory source) that lands after a sweep started
// but before it reached this plugin's turn; requireAutoUpgrade=false (the
// explicit-consent path) never skips on the flag.
//
// changed reports whether the sha actually moved, computed entirely from this
// call's own fresh prev/after comparison — never from a caller-supplied
// snapshot — so callers can trust it even when another sweep or an explicit
// upgrade races this one.
func (m *Manager) upgradeLocked(ctx context.Context, plugin, marketplace string, requireAutoUpgrade bool) (entry InstallEntry, changed, skipped bool, err error) {
	if err := validNameComponent("marketplace", marketplace); err != nil {
		return InstallEntry{}, false, false, err
	}
	if err := validNameComponent("plugin", plugin); err != nil {
		return InstallEntry{}, false, false, err
	}

	key := registryKey(plugin, marketplace)
	reg, err := m.loadRegistry()
	if err != nil {
		return InstallEntry{}, false, false, err
	}
	entries, ok := reg.Plugins[key]
	if !ok || len(entries) == 0 {
		return InstallEntry{}, false, false, fmt.Errorf("%s: %w", key, ErrNotInstalled)
	}
	prev := entries[0]

	if requireAutoUpgrade && (!prev.AutoUpgrade || sourceCannotUpgrade(prev.Source)) {
		return prev, false, true, nil
	}

	ref, cp, err := m.catalogPlugin(ctx, marketplace, plugin)
	if err != nil {
		return InstallEntry{}, false, false, err
	}
	staging, sha, dropped, staged, err := m.stagePlugin(ctx, marketplace, plugin, ref, cp)
	if err != nil {
		return InstallEntry{}, false, false, err
	}
	if staged {
		defer func() { _ = installRemoveAll(filepath.Dir(staging)) }()
	}
	if !staged || sha == prev.GitCommitSha {
		return prev, false, false, nil
	}

	note, err := installManifestFallback(staging, true, cp)
	if err != nil {
		return InstallEntry{}, false, false, err
	}
	if err := installValidateDir(staging); err != nil {
		return InstallEntry{}, false, false, fmt.Errorf("upgraded plugin failed validation: %w", err)
	}
	final, err := m.commitStaged(marketplace, plugin, staging, sha)
	if err != nil {
		return InstallEntry{}, false, false, err
	}

	prev.InstallPath = final
	prev.GitCommitSha = sha
	prev.Version = computeVersion(installManifestVersion(final), cp.Source.Ref, sha)
	prev.LastUpdated = m.now().UTC()
	prev.Source = cp.Source
	prev.Note = note
	reg.Plugins[key] = []InstallEntry{prev}
	if err := m.saveRegistry(reg); err != nil {
		return InstallEntry{}, false, false, err
	}
	m.warnDroppedLinks(key, dropped)
	return prev, true, false, nil
}

func (m *Manager) mutateEntry(ctx context.Context, plugin, marketplace string, fn func(*InstallEntry)) error {
	release, err := m.lockStore(ctx, installAcquireLock, 30*time.Second)
	if err != nil {
		return err
	}
	defer release()
	key := registryKey(plugin, marketplace)
	reg, err := m.loadRegistry()
	if err != nil {
		return err
	}
	entries, ok := reg.Plugins[key]
	if !ok || len(entries) == 0 {
		return fmt.Errorf("%s: %w", key, ErrNotInstalled)
	}
	e := entries[0]
	fn(&e)
	reg.Plugins[key] = []InstallEntry{e}
	return m.saveRegistry(reg)
}

func (m *Manager) SetEnabled(ctx context.Context, plugin, marketplace string, enabled bool) error {
	return m.mutateEntry(ctx, plugin, marketplace, func(e *InstallEntry) { e.Enabled = enabled })
}

func (m *Manager) SetAutoUpgrade(ctx context.Context, plugin, marketplace string, on bool) error {
	return m.mutateEntry(ctx, plugin, marketplace, func(e *InstallEntry) { e.AutoUpgrade = on })
}

// Remove uninstalls plugin: the registry save lands first, so a save failure is
// a plain refusal that leaves the entry installed and its cache dir untouched.
// Only once that save has landed does the cache dir's own removal run - a
// failure there is litter the caller cannot undo (reported as
// ErrPluginUninstalledCacheRemains, the plugin analogue of
// RemoveMarketplace's ErrMarketplaceUnregisteredCloneRemains), but the plugin
// itself is already gone from List. A plugin referenced in place
// (directory-source marketplace) has no cache dir to remove and leaves the
// source untouched.
func (m *Manager) Remove(ctx context.Context, plugin, marketplace string) error {
	release, err := m.lockStore(ctx, installAcquireLock, 30*time.Second)
	if err != nil {
		return err
	}
	defer release()
	key := registryKey(plugin, marketplace)
	reg, err := m.loadRegistry()
	if err != nil {
		return err
	}
	entries, ok := reg.Plugins[key]
	if !ok {
		return fmt.Errorf("%s: %w", key, ErrNotInstalled)
	}
	cache := ""
	if len(entries) > 0 {
		if p := entries[0].InstallPath; strings.HasPrefix(p, m.cacheDir()+string(os.PathSeparator)) {
			cache = p
		}
	}
	delete(reg.Plugins, key)
	if err := m.saveRegistry(reg); err != nil {
		return err
	}
	if cache != "" {
		if err := installRemoveAll(cache); err != nil {
			return m.cacheRemovalFailed(key, err)
		}
	}
	return nil
}

// cacheRemovalFailed reports that removing key's cache directory failed as a
// cleanup step whose own registry change already applied - not a write failure
// itself, since Remove has already saved the uninstall by the time this runs.
// The error wraps ErrPluginUninstalledCacheRemains, so a caller can tell this
// applied-with-litter outcome from a plain refusal by errors.Is instead of
// assuming a non-nil error means the plugin is still installed; the sentinel's
// own comment records that no production caller branches on it yet, because
// #1634's plugin-updated broadcast is what refreshes clients. removeErr's own
// text can carry this machine's absolute plugin-store path (os.RemoveAll
// returns a *fs.PathError that names it), so it goes to the hub's log instead
// of the RPC caller.
func (m *Manager) cacheRemovalFailed(key string, removeErr error) error {
	_, _ = fmt.Fprintf(m.stderr(), "warning: removing %s's cache failed: %v\n", key, removeErr)
	return fmt.Errorf("plugin %q: %w; see the hub's log for detail", key, ErrPluginUninstalledCacheRemains)
}

type ListItem struct {
	Plugin          string    `json:"plugin"`
	Marketplace     string    `json:"marketplace"`
	Version         string    `json:"version"`
	Enabled         bool      `json:"enabled"`
	AutoUpgrade     bool      `json:"autoUpgrade"` //nolint:tagliatelle // matches Claude Code plugin/marketplace JSON schema
	Broken          bool      `json:"broken"`
	InstallPath     string    `json:"installPath"`               //nolint:tagliatelle // matches Claude Code plugin/marketplace JSON schema
	GitCommitSha    string    `json:"gitCommitSha"`              //nolint:tagliatelle // matches Claude Code plugin/marketplace JSON schema
	InstalledAt     time.Time `json:"installedAt"`               //nolint:tagliatelle // matches Claude Code plugin/marketplace JSON schema
	LastUpdated     time.Time `json:"lastUpdated"`               //nolint:tagliatelle // matches Claude Code plugin/marketplace JSON schema
	UpdateAvailable bool      `json:"updateAvailable,omitempty"` //nolint:tagliatelle // matches the camelCase keys beside it

	// ReadSet is the validation read set ListWithReadSet recorded with Broken:
	// every manifest, component, and hook input that can change it, including
	// the class of a failed stat. Ordinary List leaves it nil; it is in-process
	// data for the hub's notices gate and never part of the CLI JSON.
	ReadSet []ReadStamp `json:"-"`
}

func splitKey(key string) (plugin, marketplace string) {
	if plugin, marketplace, ok := strings.CutLast(key, "@"); ok {
		return plugin, marketplace
	}
	return key, ""
}

// List returns every installed plugin. It reads the registry without the
// store lock and runs behind the migration barrier (loadMigratedMarketplaces)
// like the marketplace listing does, so it observes the store after its
// legacy marketplace names have been migrated; the barrier's lock is released
// again before the registry is read.
// RegistryStamp is the stat identity of the installed-plugin registry file:
// it moves on every install, uninstall, enable, or upgrade that changes what
// List reads. It does not cover in-place changes to installed files — pair
// it with the validation read set ListWithReadSet returns when caching what
// validation reads. A periodic reader re-reads the plugin world only when it
// moves.
type RegistryStamp struct {
	Exists  bool
	ModTime time.Time
	Size    int64
}

// RegistryStamp returns the registry file's current stat identity. A
// registry that is missing or a store root that cannot be resolved reports
// the zero stamp, which is itself a stable identity for an empty registry.
func (m *Manager) RegistryStamp() RegistryStamp {
	path, err := m.storePath(registryFileName)
	if err != nil {
		return RegistryStamp{}
	}
	info, err := os.Stat(path)
	if err != nil {
		return RegistryStamp{}
	}
	return RegistryStamp{Exists: true, ModTime: info.ModTime(), Size: info.Size()}
}

func (m *Manager) List(ctx context.Context) ([]ListItem, error) {
	return m.list(ctx, func(dir string) ([]ReadStamp, error) {
		return nil, installValidateDir(dir)
	})
}

// ListWithReadSet is List plus the validation read set each plugin's Broken
// answer was derived from, for the hub's notices gate. Ordinary List validates
// with Load and records no read set.
func (m *Manager) ListWithReadSet(ctx context.Context) ([]ListItem, error) {
	return m.list(ctx, validatePluginDirReadSet)
}

func (m *Manager) list(ctx context.Context, validate func(string) ([]ReadStamp, error)) ([]ListItem, error) {
	mk, err := m.loadMigratedMarketplaces(ctx, installAcquireLock)
	if err != nil {
		return nil, err
	}
	reg, err := m.loadRegistry()
	if err != nil {
		return nil, err
	}
	out := registryListItems(reg, mk)
	for i := range out {
		reads, err := validate(out[i].InstallPath)
		out[i].Broken = err != nil
		out[i].ReadSet = reads
		out[i].UpdateAvailable = m.updateAvailable(registryKey(out[i].Plugin, out[i].Marketplace), out[i].GitCommitSha)
	}
	return out, nil
}

// registryListItems converts installed registry entries to their listing
// shape, ordered by plugin then marketplace. Keys are split against mk's
// recorded marketplace names so a legacy name containing '@' still decodes at
// its real boundary; keys without a recorded owner fall back to splitKey. It
// reads only the supplied snapshots so preview can enumerate installed
// candidates without the migration barrier or process-environment validation
// List performs.
func registryListItems(reg Registry, mk Marketplaces) []ListItem {
	// Non-nil even when nothing is installed: callers (cmd/evener/plugincmd.go's
	// `list --json`) JSON-encode this directly, and a nil slice would encode as
	// `null` instead of `[]`.
	out := []ListItem{}
	for key, entries := range reg.Plugins {
		if len(entries) == 0 {
			continue
		}
		e := entries[0]
		plugin, marketplace := splitKey(key)
		if owner, ok := registryKeyOwner(key, mk); ok {
			plugin, marketplace = strings.TrimSuffix(key, "@"+owner), owner
		}
		out = append(out, ListItem{
			Plugin:       plugin,
			Marketplace:  marketplace,
			Version:      e.Version,
			Enabled:      e.Enabled,
			AutoUpgrade:  e.AutoUpgrade,
			InstallPath:  e.InstallPath,
			GitCommitSha: e.GitCommitSha,
			InstalledAt:  e.InstalledAt,
			LastUpdated:  e.LastUpdated,
		})
	}
	slices.SortFunc(out, func(a, b ListItem) int {
		if c := cmp.Compare(a.Plugin, b.Plugin); c != 0 {
			return c
		}
		return cmp.Compare(a.Marketplace, b.Marketplace)
	})
	return out
}

// UpdateAll upgrades every installed plugin that can upgrade: a git-backed
// one, or one stored in its marketplace's own repo (a directory source is used
// in place, so it is skipped). Failures are collected but do not stop the
// others.
func (m *Manager) UpdateAll(ctx context.Context) ([]InstallEntry, error) {
	if err := m.migrateStore(ctx); err != nil {
		return nil, err
	}
	reg, err := m.loadRegistry()
	if err != nil {
		return nil, err
	}
	keys := slices.Sorted(maps.Keys(reg.Plugins))

	var updated []InstallEntry
	var errs []string
	for _, key := range keys {
		entries := reg.Plugins[key]
		if len(entries) == 0 {
			continue
		}
		e := entries[0]
		if sourceCannotUpgrade(e.Source) {
			continue
		}
		plugin, marketplace := splitKey(key)
		entry, err := m.Upgrade(ctx, plugin, marketplace)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", key, err))
			continue
		}
		updated = append(updated, entry)
	}
	if len(errs) > 0 {
		return updated, fmt.Errorf("some upgrades failed:\n%s", strings.Join(errs, "\n"))
	}
	return updated, nil
}
