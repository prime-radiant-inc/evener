package hub

import (
	"context"
	"os"
	"strings"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/execsupport/componentlog"
	"primeradiant.com/evener/internal/acpclient"
	"primeradiant.com/evener/internal/acpprofile"
)

// hubHarnessOptions answers evener/harness/options: the config option
// selectors one ACP harness advertises for new sessions on this host. The
// first call probes the harness with initialize and session/options only, so
// a harness that requires sign-in still answers; the result is pinned to the
// installation and served from the registry cache until the installation
// changes. Absent or stale options degrade to an empty list, never to a
// launch failure.
func hubHarnessOptions(ctx context.Context, cfg hubcore.WebConfig, params appwire.HarnessOptionsParams) (appwire.HarnessOptionsResponse, error) {
	id := strings.TrimSpace(params.Harness)
	if !foreignHarness(id) {
		return appwire.HarnessOptionsResponse{Options: []appwire.HarnessConfigOption{}}, appwire.InvalidParams("Config options belong to an external harness.")
	}
	profile, err := lookupACPProfile(id)
	if err != nil {
		return appwire.HarnessOptionsResponse{Options: []appwire.HarnessConfigOption{}}, appwire.Unavailable(err.Error())
	}
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		return appwire.HarnessOptionsResponse{Options: []appwire.HarnessConfigOption{}}, appwire.Unavailable(err.Error())
	}
	if cached := acpprofile.AdvertisedOptionsFor(root, id, profile.Fingerprint()); cached != nil {
		return appwire.HarnessOptionsResponse{Options: harnessOptionsList(cached)}, nil
	}
	dir, err := os.MkdirTemp("", "evener-acp-probe-")
	if err != nil {
		return appwire.HarnessOptionsResponse{Options: []appwire.HarnessConfigOption{}}, appwire.Unavailable(err.Error())
	}
	defer func(path string) { _ = os.RemoveAll(path) }(dir)
	dir, err = hubCanonicalizeDir(dir)
	if err != nil {
		return appwire.HarnessOptionsResponse{Options: []appwire.HarnessConfigOption{}}, appwire.Unavailable(err.Error())
	}
	if _, err := admitACPLaunch(cfg, dir); err != nil {
		return appwire.HarnessOptionsResponse{Options: []appwire.HarnessConfigOption{}}, appwire.Unavailable("This host's sandbox does not allow starting the harness.")
	}
	probe, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	options, err := acpclient.ProbeConfigOptions(probe, profile.NewCommand(probe, dir), dir)
	if err != nil {
		return appwire.HarnessOptionsResponse{Options: []appwire.HarnessConfigOption{}}, appwire.Unavailable("The harness did not report its options.")
	}
	advertised := acpprofile.FromSessionConfigOptions(options)
	// The cache is an optimization for later New Session opens; a harness
	// whose options cannot be persisted still answers this call.
	if err := acpprofile.SaveAdvertisedOptions(root, id, profile.Fingerprint(), advertised); err != nil {
		componentlog.NewWriter("hub", hubDiagnosticOutput()).Warn("could not persist advertised ACP harness options")
	}
	return appwire.HarnessOptionsResponse{Options: harnessOptionsList(advertised)}, nil
}

// harnessOptionsList converts advertised options into a non-nil slice so the
// evener/harness/options RPC always marshals an array (never null) for
// harnesses that advertise zero options.
func harnessOptionsList(options []acpprofile.AdvertisedOption) []appwire.HarnessConfigOption {
	out := harnessConfigOptions(options)
	if out == nil {
		return []appwire.HarnessConfigOption{}
	}
	return out
}
