package hub

import (
	"context"
	"errors"
	"os"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/acpclient"
	"primeradiant.com/evener/internal/acpprofile"
)

func probeResolvedHarness(ctx context.Context, cfg hubcore.WebConfig, profile acpprofile.Profile) string {
	dir, err := os.MkdirTemp("", "evener-acp-probe-")
	if err != nil {
		return "failed"
	}
	defer func(path string) { _ = os.RemoveAll(path) }(dir)
	dir, err = hubCanonicalizeDir(dir)
	if err != nil {
		return "failed"
	}
	if _, err := admitACPLaunch(cfg, dir); err != nil {
		return "failed"
	}
	cmd := profile.NewCommand(ctx, dir)
	child, err := acpclient.Open(ctx, cmd, dir, "", nil)
	if errors.Is(err, acpclient.ErrStartAuthRequired) {
		return "loginRequired"
	}
	if err != nil {
		return "failed"
	}
	closeErr := child.Close()
	// A successful check also refreshes the config options this installation
	// advertises, so New Session selectors stay current without a launch.
	if root, rootErr := userdirs.DefaultStateRoot(); rootErr == nil {
		_ = acpprofile.SaveAdvertisedOptions(root, profile.ID, profile.Fingerprint(), acpprofile.FromSessionConfigOptions(child.ConfigOptions()))
	}
	if closeErr != nil {
		return "failed"
	}
	return "opened"
}
