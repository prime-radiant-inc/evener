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

// runPluginAutoUpgradeTick refreshes all registered marketplaces in order,
// then attempts eligible upgrades. A listing error ends the pass. Other
// errors are logged and returned alongside any successful changes.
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

// startPluginAutoUpgradeDaemon starts the ticker after the first pass.
// The manager reports store changes through its shared callback.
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

// registerPluginAutoUpgradeHandlers exposes a manual pass, including
// marketplace refresh, even when background upgrades are off.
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
