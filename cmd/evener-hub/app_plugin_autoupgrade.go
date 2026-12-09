package hub

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/execsupport/componentlog"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/plugins"
)

type pluginAutoUpgradeTicker interface {
	Chan() <-chan time.Time
	Stop()
}

type realPluginAutoUpgradeTicker struct{ *time.Ticker }

func (t realPluginAutoUpgradeTicker) Chan() <-chan time.Time { return t.C }

var newPluginAutoUpgradeTicker = func(interval time.Duration) pluginAutoUpgradeTicker {
	return realPluginAutoUpgradeTicker{time.NewTicker(interval)}
}

var pluginAutoUpgradeTick = runPluginAutoUpgradeTick

var (
	pluginListMarketplaces = func(ctx context.Context, mgr *plugins.Manager) (map[string]plugins.MarketplaceRef, error) {
		return mgr.ListMarketplaces(ctx)
	}
	pluginRefreshMarketplace = func(ctx context.Context, mgr *plugins.Manager, name string) error {
		return mgr.RefreshMarketplace(ctx, name)
	}
	pluginUpdateAutoUpgrade = func(ctx context.Context, mgr *plugins.Manager) ([]plugins.UpgradedPlugin, error) {
		return mgr.UpdateAutoUpgrade(ctx)
	}
)

// runPluginAutoUpgradeTick is the plain, timer-free core of the auto-upgrade
// daemon (design doc §9.1): refresh every known marketplace, then upgrade
// every installed plugin that can upgrade and has autoUpgrade enabled. It never
// returns an error itself — marketplace-refresh and per-plugin upgrade
// failures are collected into errs and written to stderr, so one bad
// marketplace or plugin never blocks the others (failure-isolated; the
// per-plugin isolation is inherited from plugins.Manager.UpdateAutoUpgrade).
//
// Factored out as a plain function (no ticker, no goroutine) so it is
// unit-testable without spinning a real timer: construct a Manager against a
// temp root, install fixtures, call this once, and assert on the result.
func runPluginAutoUpgradeTick(ctx context.Context, mgr *plugins.Manager, stderr io.Writer) (updated []plugins.UpgradedPlugin, errs []string) {
	log := componentlog.NewWriter("hub", stderr)
	logUpgrade := func(msg string) { log.Info("plugin auto-upgrade: " + msg) }
	mk, err := pluginListMarketplaces(ctx, mgr)
	if err != nil {
		msg := fmt.Sprintf("listing marketplaces: %v", err)
		logUpgrade(msg)
		return nil, []string{msg}
	}

	names := make([]string, 0, len(mk))
	for name := range mk {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if err := pluginRefreshMarketplace(ctx, mgr, name); err != nil {
			msg := fmt.Sprintf("refreshing marketplace %q: %v", name, err)
			errs = append(errs, msg)
			logUpgrade(msg)
		}
	}

	updated, err = pluginUpdateAutoUpgrade(ctx, mgr)
	if err != nil {
		errs = append(errs, err.Error())
		logUpgrade(err.Error())
	}
	return updated, errs
}

// startPluginAutoUpgradeDaemon runs runPluginAutoUpgradeTick once immediately
// (the design's "plus once on hub start") and then every interval until ctx is
// canceled. mgr is wired (wirePluginStoreBroadcast) by the caller, so a
// marketplace refresh or plugin upgrade that writes broadcasts on its own;
// this loop makes no notify call of its own. Meant to be launched with `go`
// from main, mirroring the hub's other ticker goroutines (roster watch,
// past-index rebuild, attention watcher).
func startPluginAutoUpgradeDaemon(ctx context.Context, mgr *plugins.Manager, interval time.Duration) {
	tick := func() {
		_, _ = pluginAutoUpgradeTick(ctx, mgr, os.Stderr)
	}
	tick()
	ticker := newPluginAutoUpgradeTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.Chan():
			tick()
		}
	}
}

// registerPluginAutoUpgradeHandlers registers the evener/plugin/checkNow RPC
// handler: it runs one daemon tick synchronously on demand and reports what
// happened, so a user isn't stuck waiting up to the full interval to see an
// opted-in plugin move. The full evener/plugin/* CRUD surface (list, install,
// upgrade, ...) is a separate phase's hubPluginsController; this handler only
// owns the auto-upgrade tick. mgr is wired (wirePluginStoreBroadcast) by the
// caller, so a marketplace refresh or plugin upgrade this tick makes
// broadcasts on its own; this handler makes no notify call of its own.
func registerPluginAutoUpgradeHandlers(server *appserver.Server, mgr *plugins.Manager) {
	appserver.HandleTyped(server.Router(), appwire.MethodEvenerPluginCheckNow, func(ctx context.Context, _ appwire.EmptyParams) (appwire.PluginCheckNowResponse, error) {
		updated, errs := runPluginAutoUpgradeTick(ctx, mgr, os.Stderr)
		refs := make([]string, len(updated))
		for i, u := range updated {
			refs[i] = u.Plugin + "@" + u.Marketplace
		}
		return appwire.PluginCheckNowResponse{Updated: refs, Errors: errs}, nil
	})
}
