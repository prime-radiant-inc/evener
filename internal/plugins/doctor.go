package plugins

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type doctorTempFile interface {
	Name() string
	Close() error
}

var (
	doctorCreateTemp   = func(dir, pattern string) (doctorTempFile, error) { return os.CreateTemp(dir, pattern) }
	doctorGitAvailable = gitAvailable
)

// Doctor finding levels.
const (
	LevelOK   = "OK"
	LevelWarn = "WARN"
	LevelFail = "FAIL"
)

// Doctor finding categories group related checks in the report.
const (
	catRegistry    = "registry"
	catMarketplace = "marketplace"
	catComponent   = "component"
	catAutoUpgrade = "autoupgrade"
	catEnvironment = "environment"
)

// Doctor checks: each finding names the check that produced it, so a reader of
// the report (or a test) can tell findings apart without parsing Message.
const (
	checkStoreUnusable                = "store_unusable"
	checkInstallPathInaccessible      = "install_path_inaccessible"
	checkInstallPathNotDir            = "install_path_not_directory"
	checkVersionMismatch              = "version_mismatch"
	checkComponentInvalid             = "component_invalid"
	checkComponentLoads               = "component_loads"
	checkAutoUpgradeInPlace           = "auto_upgrade_in_place"
	checkOrphanScanSkipped            = "orphan_scan_skipped"
	checkOrphanScanRegistryUnreadable = "orphan_scan_registry_unreadable"
	checkCacheUnreadable              = "cache_unreadable"
	checkRetainedCacheRevision        = "retained_cache_revision"
	checkMarketplacePendingRename     = "marketplace_pending_rename"
	checkMarketplaceUnfetched         = "marketplace_unfetched"
	checkMarketplaceMissing           = "marketplace_missing"
	checkMarketplaceNotGitRepo        = "marketplace_not_git_repo"
	checkMarketplaceCatalogInvalid    = "marketplace_catalog_invalid"
	checkMarketplaceStale             = "marketplace_stale"
	checkMarketplaceHealthy           = "marketplace_healthy"
	checkGitAvailable                 = "git_available"
	checkGitMissing                   = "git_missing"
	checkStoreRootNotWritable         = "store_root_not_writable"
	checkStoreRootAbsent              = "store_root_absent"
	checkStoreRootWritable            = "store_root_writable"
)

// marketplaceStaleAfter is how long since a git-backed marketplace's last
// fetch/pull before doctor flags it as stale. Directory sources have no
// "pull" and are never flagged for staleness.
const marketplaceStaleAfter = 30 * 24 * time.Hour

// doctorOrphanLockWait is how long the retained-revision check waits for
// the store lock. Doctor is a report somebody is sitting in front of, so it
// does not queue behind the git fetches install, upgrade and marketplace
// refresh hold that lock across; a lock still busy after this becomes a
// finding of its own.
const doctorOrphanLockWait = time.Second

// DoctorFinding is one read-only plugin-store health check result. Level is
// one of LevelOK, LevelWarn, LevelFail; Check names the check that produced it.
type DoctorFinding struct {
	Level       string `json:"level"`
	Category    string `json:"category"`
	Check       string `json:"check"`
	Path        string `json:"path,omitempty"`
	Message     string `json:"message"`
	Remediation string `json:"remediation,omitempty"`
}

// Doctor reports the health of the plugin store. It checks
// registry and disk agreement, marketplace health, enabled components,
// auto-upgrade sanity, and the environment (git, store writability). It never
// mutates store state.
//
// A returned error means the store's own bookkeeping (installed_plugins.json
// or known_marketplaces.json) failed to parse — the same failure every other
// Manager verb would hit. A per-plugin or per-marketplace problem is never
// returned as an error; it becomes a FAIL finding instead, so the rest of the
// report is still useful. A store root that cannot be used is a finding too,
// and the report is then that finding and the git check, which is the only
// other one that does not need the store.
func (m *Manager) Doctor() ([]DoctorFinding, error) {
	// A root that cannot be used is an environment problem, and Doctor reports
	// those as findings — this is the one it exists to report, since it
	// explains every other check that cannot run. There is nothing under such
	// a root to check either: the registry and the marketplaces file would be
	// read from, and the writability probe written into, whatever directory
	// the process happens to be in. git is the exception, because it is on
	// PATH rather than in the store, and a report that dropped it would hide a
	// second thing the user has to fix.
	if err := m.storeRootError(); err != nil {
		return []DoctorFinding{doctorGitFinding(), {
			Level:       LevelFail,
			Category:    catEnvironment,
			Check:       checkStoreUnusable,
			Message:     fmt.Sprintf("plugin store is unusable: %v", err),
			Remediation: "point the store at an absolute path: set XDG_CONFIG_HOME or HOME to an absolute directory, or pass an absolute --store-root to evener-doctor (--plugin-root to evener serve)",
		}}, nil
	}

	reg, err := m.loadRegistry()
	if err != nil {
		return nil, err
	}
	mk, err := m.loadMarketplaces()
	if err != nil {
		return nil, err
	}

	var findings []DoctorFinding

	keys := slices.Sorted(maps.Keys(reg.Plugins))
	for _, key := range keys {
		entries := reg.Plugins[key]
		if len(entries) == 0 {
			continue
		}
		_, marketplace := splitKey(key)
		findings = append(findings, m.doctorEntry(key, entries[0], usedInPlace(entries[0].Source, mk[marketplace]))...)
	}

	findings = append(findings, m.doctorOrphanCacheDirs()...)

	names := slices.Sorted(maps.Keys(mk))
	for _, name := range names {
		findings = append(findings, m.doctorMarketplace(name, mk[name]))
	}

	findings = append(findings, m.doctorEnvironment()...)
	return findings, nil
}

// doctorEntry checks one registry entry: install-path drift, on-disk version
// drift, component validity (enabled entries only), and auto-upgrade sanity.
// A missing or non-directory install path is the one blocking problem — it
// short-circuits the rest, since there is nothing left at that path to check.
// inPlace is an estimate from store records. A relative catalog entry
// can change to a Git source before the next upgrade.
func (m *Manager) doctorEntry(key string, e InstallEntry, inPlace bool) []DoctorFinding {
	info, err := os.Stat(e.InstallPath)
	if err != nil {
		return []DoctorFinding{{
			Level: LevelFail, Category: catRegistry, Check: checkInstallPathInaccessible,
			Message:     fmt.Sprintf("%s: install path %s is inaccessible: %v", key, e.InstallPath, err),
			Remediation: "Check the path and permissions. Saved sessions may need the original directory. For new sessions, reinstall only after reviewing the source. Upgrading to the same revision cannot restore missing files.",
		}}
	}
	if !info.IsDir() {
		return []DoctorFinding{{
			Level: LevelFail, Category: catRegistry, Check: checkInstallPathNotDir,
			Message:     fmt.Sprintf("%s: install path %s is not a directory", key, e.InstallPath),
			Remediation: "Check what replaced the directory. Preserve its contents before changing the installation. Saved sessions may still need the original files.",
		}}
	}

	var findings []DoctorFinding

	if diskVer := pluginManifestVersion(e.InstallPath); diskVer != "" && diskVer != e.Version {
		// Upgrading to the same commit leaves the recorded version alone.
		remediation := "Compare the installed files with the current catalog source. Upgrading to the same revision leaves the recorded version unchanged. Reinstalling enables the plugin and turns off auto-upgrade."
		if inPlace {
			remediation = "If you edited local files, check that the catalog still points to that directory before reinstalling to record the version. Reinstalling enables the plugin and turns off auto-upgrade."
		}
		findings = append(findings, DoctorFinding{
			Level: LevelWarn, Category: catRegistry, Check: checkVersionMismatch,
			Message:     fmt.Sprintf("%s: registry version %q does not match on-disk plugin.json version %q", key, e.Version, diskVer),
			Remediation: remediation,
		})
	}

	if e.Enabled {
		if err := validatePluginDir(e.InstallPath); err != nil {
			findings = append(findings, DoctorFinding{
				Level: LevelFail, Category: catComponent, Check: checkComponentInvalid,
				Message:     fmt.Sprintf("%s: %v", key, err),
				Remediation: "Check the plugin manifest and components. Disable the plugin to exclude it from the default selection for new sessions.",
			})
		} else {
			findings = append(findings, DoctorFinding{
				Level: LevelOK, Category: catComponent, Check: checkComponentLoads,
				Message: key + ": loads cleanly",
			})
		}
	}

	if e.AutoUpgrade && inPlace {
		findings = append(findings, DoctorFinding{
			Level: LevelWarn, Category: catAutoUpgrade, Check: checkAutoUpgradeInPlace,
			Message:     key + ": auto-upgrade is on for an apparent directory source. Files used in place need no download.",
			Remediation: "Check that the catalog still points to the local directory. Turn off auto-upgrade if you use the files in place.",
		})
	}

	return findings
}

// sourceCannotUpgrade is the skip condition UpdateAll and the auto-upgrade
// sweep share (install.go): a directory source is referenced in place and has
// nothing to fetch a new version from. A marketplace-relative "./subdir" copy
// can upgrade, from its refreshed marketplace clone (fetchPluginSource).
func sourceCannotUpgrade(src Source) bool {
	return src.Kind == SourceDirectory && !src.Rel
}

// usedInPlace infers local use from the saved plugin source and today's
// marketplace. A changed or missing registration can make that inference
// stale. Reinstallation resolves the current catalog entry from scratch.
func usedInPlace(src Source, marketplace MarketplaceRef) bool {
	return sourceCannotUpgrade(src) || (src.Rel && marketplace.Source.Kind == SourceDirectory)
}

// doctorOrphanCacheDirs walks cache/<marketplace>/<plugin>/<revision> and
// reports published directories not named by the registry as retained. They
// can still belong to a stopped or cold session in any state root.
//
// Alone among Doctor's checks this one draws its conclusion from two pieces of
// store state, so a writer caught between them invents it: a materialize
// creates the revision dir before it records the entry. Reading the registry
// and cache under the store lock keeps that comparison coherent. The registry
// Doctor's other checks read is the one from before the lock, so this reads
// its own.
func (m *Manager) doctorOrphanCacheDirs() []DoctorFinding {
	// A store with no cache directory has no retained revisions or writer
	// to wait for, so it is answered without going near the lock at all.
	if _, err := os.Stat(m.cacheDir()); errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	release, err := m.acquireStoreLock(context.Background(), acquireExistingLock, m.lockPath(), doctorOrphanLockWait)
	if err != nil {
		return []DoctorFinding{{
			Level: LevelWarn, Category: catRegistry, Check: checkOrphanScanSkipped,
			Message:     fmt.Sprintf("skipped the check for unreferenced cache directories: %v", err),
			Remediation: "Check the lock error. Retry after a competing operation finishes, or check file permissions and filesystem locking support.",
		}}
	}
	defer release()

	reg, err := m.loadRegistry()
	if err != nil {
		return []DoctorFinding{{
			Level: LevelFail, Category: catRegistry, Check: checkOrphanScanRegistryUnreadable,
			Message: fmt.Sprintf("reading the registry for the unreferenced cache directory check: %v", err),
		}}
	}
	referenced := referencedInstallPaths(reg)

	marketplaceEnts, err := os.ReadDir(m.cacheDir())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return []DoctorFinding{{
			Level: LevelFail, Category: catRegistry, Check: checkCacheUnreadable,
			Message: fmt.Sprintf("reading cache directory %s: %v", m.cacheDir(), err),
		}}
	}

	var findings []DoctorFinding
	var visit func(string, int)
	visit = func(path string, depth int) {
		// Retained legacy marketplace names can add arbitrary path levels.
		// A package manifest, not a fixed depth, identifies a revision root.
		// Stop there so companion directories are never mistaken for revisions.
		if depth >= 3 {
			for _, flavor := range []string{".claude-plugin", ".codex-plugin"} {
				manifest, err := os.Stat(filepath.Join(path, flavor, "plugin.json"))
				if err == nil && !manifest.IsDir() {
					if !referenced[filepath.Clean(path)] {
						findings = append(findings, DoctorFinding{
							Level: LevelOK, Category: catRegistry, Check: checkRetainedCacheRevision, Path: path,
							Message: fmt.Sprintf("retained plugin revision %s is not the current registry selection; sessions may still use it", path),
						})
					}
					return
				}
			}
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			return
		}
		for _, entry := range entries {
			if entry.IsDir() {
				visit(filepath.Join(path, entry.Name()), depth+1)
			}
		}
	}
	for _, entry := range marketplaceEnts {
		if entry.IsDir() {
			visit(filepath.Join(m.cacheDir(), entry.Name()), 1)
		}
	}
	return findings
}

// doctorMarketplace checks one known marketplace. An unfetched seed pointer
// (empty InstallLocation) is healthy by design — it is cloned lazily on first
// use. Otherwise the clone must exist, be a valid git repo (for non-directory
// sources), and parse as a catalog; staleness is flagged separately and only
// once the marketplace is otherwise healthy.
func (m *Manager) doctorMarketplace(name string, ref MarketplaceRef) DoctorFinding {
	// Doctor reads the file as recorded, without the store lock that would
	// rename an entry like this (lockStore), so the rename is still pending.
	// It is the whole finding: every other remediation would name a name
	// that is about to change. The predicate is the migration's, so doctor
	// cannot call a name healthy that the next lock holder would rename.
	if pendingMigration(name) {
		return DoctorFinding{
			Level: LevelWarn, Category: catMarketplace, Check: checkMarketplacePendingRename,
			Message:     name + ": recorded under a name the store no longer accepts; the next plugin operation renames it",
			Remediation: "For the default store, run `evener plugin marketplace list` to migrate the name. Use the resulting name for future operations.",
		}
	}
	if ref.InstallLocation == "" {
		return DoctorFinding{Level: LevelOK, Category: catMarketplace, Check: checkMarketplaceUnfetched, Message: name + ": seeded, not yet fetched"}
	}

	// A directory source has nothing to fetch — RefreshMarketplace only bumps
	// its timestamp for one — so a broken pointer needs re-adding, not a
	// refresh.
	fixIt := "Check the registered source and refresh the marketplace."
	if ref.Source.Kind == SourceDirectory {
		fixIt = "Check the local directory and its catalog. Restore access at the original path or edit the source in Settings after reviewing it."
	}

	info, err := os.Stat(ref.InstallLocation)
	if err != nil || !info.IsDir() {
		return DoctorFinding{
			Level: LevelFail, Category: catMarketplace, Check: checkMarketplaceMissing,
			Message:     fmt.Sprintf("%s: install location %s is missing or not a directory", name, ref.InstallLocation),
			Remediation: fixIt,
		}
	}

	if ref.Source.Kind != SourceDirectory && doctorGitAvailable() {
		if _, err := git(context.Background(), ref.InstallLocation, "rev-parse", "--git-dir"); err != nil {
			return DoctorFinding{
				Level: LevelFail, Category: catMarketplace, Check: checkMarketplaceNotGitRepo,
				Message:     fmt.Sprintf("%s: %s is not a valid git repository", name, ref.InstallLocation),
				Remediation: fixIt,
			}
		}
	}

	if _, err := ParseCatalog(m.catalogRoot(ref)); err != nil {
		return DoctorFinding{
			Level: LevelFail, Category: catMarketplace, Check: checkMarketplaceCatalogInvalid,
			Message:     fmt.Sprintf("%s: marketplace.json invalid: %v", name, err),
			Remediation: fixIt,
		}
	}

	if ref.Source.Kind != SourceDirectory {
		if age := m.now().Sub(ref.LastUpdated); age > marketplaceStaleAfter {
			return DoctorFinding{
				Level: LevelWarn, Category: catMarketplace, Check: checkMarketplaceStale,
				Message:     fmt.Sprintf("%s: last updated %s ago", name, age.Round(time.Hour)),
				Remediation: "Check the registered source and refresh the marketplace.",
			}
		}
	}

	return DoctorFinding{Level: LevelOK, Category: catMarketplace, Check: checkMarketplaceHealthy, Message: name + ": healthy"}
}

// doctorGitFinding reports whether git is on PATH. It is the one check that
// does not look at the store, so it is also the one Doctor can still make when
// the store root is unusable.
func doctorGitFinding() DoctorFinding {
	if doctorGitAvailable() {
		return DoctorFinding{Level: LevelOK, Category: catEnvironment, Check: checkGitAvailable, Message: "git is available on PATH"}
	}
	return DoctorFinding{
		Level: LevelWarn, Category: catEnvironment, Check: checkGitMissing,
		Message:     "git not found on PATH",
		Remediation: "install git; marketplace/plugin fetch, clone, and upgrade all shell out to it",
	}
}

// doctorEnvironment checks the two preconditions every other operation
// depends on: git for fetch/clone/pull, and a writable store root.
func (m *Manager) doctorEnvironment() []DoctorFinding {
	findings := []DoctorFinding{doctorGitFinding()}

	switch exists, err := m.checkStoreWritable(); {
	case err != nil:
		findings = append(findings, DoctorFinding{
			Level: LevelFail, Category: catEnvironment, Check: checkStoreRootNotWritable,
			Message:     fmt.Sprintf("store root %s is not writable: %v", m.Root, err),
			Remediation: "check ownership and permissions on " + m.Root,
		})
	case !exists:
		findings = append(findings, DoctorFinding{
			Level: LevelOK, Category: catEnvironment, Check: checkStoreRootAbsent,
			Message: fmt.Sprintf("store root %s does not exist yet (created on first plugin or marketplace operation)", m.Root),
		})
	default:
		findings = append(findings, DoctorFinding{Level: LevelOK, Category: catEnvironment, Check: checkStoreRootWritable, Message: fmt.Sprintf("store root %s is writable", m.Root)})
	}
	return findings
}

// checkStoreWritable probes store-root writability WITHOUT creating it —
// Doctor must never mutate store state. A root that does not exist yet (a
// fresh machine, before any plugin/marketplace operation has run) is reported
// via exists=false rather than treated as a failure. When the root does
// exist, it is probed with a throwaway temp file, without disturbing any real
// state.
func (m *Manager) checkStoreWritable() (exists bool, err error) {
	// Deriving the root is what refuses an unresolved one, before the probe
	// creates its temp file. Under a relative root that file landed in the
	// working directory, which is a write from the one verb that promises to
	// make none. Doctor turns the root away before it gets here; this keeps
	// the promise for any caller that does not.
	root, err := m.storePath()
	if err != nil {
		return false, err
	}
	info, statErr := os.Stat(root)
	if statErr != nil {
		if errors.Is(statErr, fs.ErrNotExist) {
			return false, nil
		}
		return false, statErr
	}
	if !info.IsDir() {
		return true, fmt.Errorf("%s is not a directory", root)
	}

	f, err := doctorCreateTemp(root, ".doctor-write-test-*")
	if err != nil {
		return true, err
	}
	name := f.Name()
	if cerr := f.Close(); cerr != nil {
		_ = os.Remove(name)
		return true, cerr
	}
	return true, os.Remove(name)
}

// RenderDoctorFindings renders findings as a human-readable report: an
// OK/WARN/FAIL summary line, then every finding grouped by category (in the
// order each category first appears) with its remediation, if any.
func RenderDoctorFindings(findings []DoctorFinding) string {
	var b strings.Builder
	var ok, warn, fail int
	for _, f := range findings {
		switch f.Level {
		case LevelOK:
			ok++
		case LevelWarn:
			warn++
		case LevelFail:
			fail++
		}
	}
	fmt.Fprintf(&b, "%d OK, %d WARN, %d FAIL\n", ok, warn, fail)

	var order []string
	byCategory := map[string][]DoctorFinding{}
	for _, f := range findings {
		if _, seen := byCategory[f.Category]; !seen {
			order = append(order, f.Category)
		}
		byCategory[f.Category] = append(byCategory[f.Category], f)
	}
	for _, cat := range order {
		fmt.Fprintf(&b, "\n[%s]\n", cat)
		for _, f := range byCategory[cat] {
			fmt.Fprintf(&b, "  %-4s %s\n", f.Level, f.Message)
			if f.Remediation != "" {
				fmt.Fprintf(&b, "       -> %s\n", f.Remediation)
			}
		}
	}
	return b.String()
}
