package hub

import (
	"context"
	"errors"
	"os"
	"time"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/acpclient"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acplaunch"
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

// probeResolvedHarness opens the profile's harness once. outcome is "opened",
// "loginRequired" or "failed". record is true when d describes a harness
// failure, a login requirement included; a refusal by sandbox admission or a
// probe directory that could not be made ran no harness and records nothing.
func probeResolvedHarness(ctx context.Context, cfg hubcore.WebConfig, profile acpprofile.Profile) (outcome string, d acpdiag.Diagnostic, record bool) {
	root, rootErr := userdirs.DefaultStateRoot()
	if rootErr != nil {
		return "failed", acpdiag.Diagnostic{}, false
	}
	dir, cleanup, _, err := prepareACPProbeDir(cfg)
	if err != nil {
		return "failed", acpdiag.Diagnostic{}, false
	}
	defer cleanup()
	cmd := profile.NewCommand(ctx, dir)
	child, err := acpclient.Open(ctx, cmd, dir, "", nil, nil, profile.Secrets(cmd))
	if err != nil && child != nil {
		// Open kept the handle because its close could not confirm exit.
		_ = child.Close()
	}
	if err == nil {
		err = child.Close()
		// A successful check also refreshes the config options this
		// installation advertises, so New Session selectors stay current
		// without a launch.
		_ = acpprofile.SaveAdvertisedOptions(root, profile.ID, profile.Fingerprint(), acplaunch.AdvertisedOptions(child.ConfigOptions()))
		if err == nil {
			return "opened", acpdiag.Diagnostic{}, false
		}
	}
	outcome = "failed"
	// A Check always closes its session, so a start that may have created
	// one still reports the sign-in the harness asked for.
	if errors.Is(err, acpclient.ErrAuthenticationRequired) {
		outcome = "loginRequired"
	}
	d, record = acplaunch.Diagnose(ctx, acplaunch.Input{
		Root: root, ID: profile.ID, Profile: profile, Resolved: true,
		Env: cmd.Env, Launcher: acpdiag.LauncherCheck, WorkingDir: dir, Err: err, Now: time.Now(),
	})
	return outcome, d, record
}
