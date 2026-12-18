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

// prepareACPProbeDir creates a disposable canonical directory and checks ACP
// launch admission for probe operations (Check connection and option
// discovery). The caller must invoke cleanup when err == nil.
func prepareACPProbeDir(cfg hubcore.WebConfig) (dir string, cleanup func(), sandboxRefused bool, err error) {
	dir, err = os.MkdirTemp("", "evener-acp-probe-")
	if err != nil {
		return "", nil, false, err
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	canonical, err := hubCanonicalizeDir(dir)
	if err != nil {
		cleanup()
		return "", nil, false, err
	}
	if _, err := admitACPLaunch(cfg, canonical); err != nil {
		cleanup()
		return "", nil, true, err
	}
	return canonical, cleanup, false, nil
}

func probeResolvedHarness(ctx context.Context, cfg hubcore.WebConfig, profile acpprofile.Profile) string {
	dir, cleanup, _, err := prepareACPProbeDir(cfg)
	if err != nil {
		return "failed"
	}
	defer cleanup()
	cmd := profile.NewCommand(ctx, dir)
	child, err := acpclient.Open(ctx, cmd, dir, "", nil, nil, profile.Secrets(cmd))
	if err != nil && child != nil {
		// Open kept the handle because its close could not confirm exit.
		_ = child.Close()
	}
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
