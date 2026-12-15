package hub

import (
	"context"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/internal/selfupdate"
)

var runHubSelfUpgrade = selfupdate.Upgrade

// hubUpgrade answers evener/upgrade: install the requested channel's build
// without restarting into it (the caller execs manually, unlike
// evener/update/apply). The target resolves through validateUpdateChannel,
// so only the release and snapshot channels are installable; arbitrary
// release tags are refused, as they are for the update/check and
// update/apply siblings. It takes hubUpdateMu so it can't race
// hubUpdateApply over selfupdate's fixed .tmp install path, and always
// releases it before returning since it never execs.
func hubUpgrade(ctx context.Context, params appwire.UpgradeParams) (appwire.UpgradeResponse, error) {
	channel, err := validateUpdateChannel(params.Requested)
	if err != nil {
		return appwire.UpgradeResponse{}, err
	}
	if err := tryLockHubUpdate(); err != nil {
		return appwire.UpgradeResponse{}, err
	}
	defer hubUpdateMu.Unlock()

	if localBuildInstallRefused() {
		return appwire.UpgradeResponse{}, errLocalBuildInstallTarget
	}
	prefix, binDir, shareBinDir := hubInstallDirs()
	result, err := runHubSelfUpgradeWithTimeout(ctx, selfupdate.Options{
		Requested:      channel,
		CurrentChannel: buildinfo.UpgradeChannel(),
		Prefix:         prefix,
		BinDir:         binDir,
		ShareBinDir:    shareBinDir,
	})
	if err != nil {
		return appwire.UpgradeResponse{}, err
	}
	return appwire.UpgradeResponse{
		Release:        result.Release,
		Channel:        result.Channel,
		URL:            result.URL,
		Archive:        result.Archive,
		Prefix:         result.Prefix,
		BinDir:         result.BinDir,
		ShareBinDir:    result.ShareBinDir,
		Installed:      result.Installed,
		RestartMessage: result.RestartMessage,
	}, nil
}
