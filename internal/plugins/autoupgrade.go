package plugins

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

// UpgradedPlugin is one installed plugin whose sha actually changed during an
// UpdateAutoUpgrade pass. No-ops (sha unchanged, or a directory source that
// can never change) are omitted.
type UpgradedPlugin struct {
	Plugin      string
	Marketplace string
	Entry       InstallEntry
}

// upgradeAuto acquires the manager lock and, while holding it, upgrades
// plugin only if it is (still) eligible for unattended upgrade: AutoUpgrade
// enabled, and a source that can upgrade (sourceCannotUpgrade). See
// upgradeLocked for why the eligibility check and the change-detection both
// happen fresh, under this same lock acquisition, rather than against a
// snapshot taken before the lock was acquired.
func (m *Manager) upgradeAuto(ctx context.Context, plugin, marketplace string) (entry InstallEntry, changed, skipped bool, err error) {
	release, err := m.lockStore(ctx, installAcquireLock, 30*time.Second)
	if err != nil {
		return InstallEntry{}, false, false, err
	}
	defer release()
	return m.upgradeLocked(ctx, plugin, marketplace, true)
}

// UpdateAutoUpgrade attempts upgrades for opted-in installations, including
// those disabled for launch. UpdateAll ignores the opt-in flag.
//
// Enumerate keys once but read consent and compare revisions under each
// pair's store lock. This honors an intervening opt-out and keeps overlapping
// timer and manual passes from reporting the same change twice. Return
// changed revisions alongside any errors.
func (m *Manager) UpdateAutoUpgrade(ctx context.Context) ([]UpgradedPlugin, error) {
	if err := m.migrateStore(ctx); err != nil {
		return nil, err
	}
	reg, err := m.loadRegistry()
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(reg.Plugins))
	for key := range reg.Plugins {
		keys = append(keys, key)
	}
	slices.Sort(keys)

	var updated []UpgradedPlugin
	var errs []string
	for _, key := range keys {
		plugin, marketplace := splitKey(key)
		entry, changed, skipped, err := m.upgradeAuto(ctx, plugin, marketplace)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", key, err))
			continue
		}
		if skipped || !changed {
			continue
		}
		updated = append(updated, UpgradedPlugin{Plugin: plugin, Marketplace: marketplace, Entry: entry})
	}
	if len(errs) > 0 {
		return updated, fmt.Errorf("some auto-upgrades failed:\n%s", strings.Join(errs, "\n"))
	}
	return updated, nil
}
