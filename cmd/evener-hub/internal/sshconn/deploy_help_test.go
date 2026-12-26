package sshconn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
)

// TestValidateBuildSourceKeepsRefusals pins the exported entry point the hub
// calls at startup: it is verifyBuildSource's rules, unchanged.
func TestValidateBuildSourceKeepsRefusals(t *testing.T) {
	if _, err := ValidateBuildSource(""); err == nil || !strings.Contains(err.Error(), "no build source") {
		t.Fatalf("ValidateBuildSource(\"\") err = %v, want a missing-source error", err)
	}
	if _, err := ValidateBuildSource(t.TempDir()); err == nil || !strings.Contains(err.Error(), "not the evener checkout") {
		t.Fatalf("ValidateBuildSource(non-checkout) err = %v, want a wrong-checkout error", err)
	}
}

// installerRefusal drives the installer fallback to the refusal a controller
// with the given build channel and dirty stamp produces, and returns that error.
// The refusals fire before the installer is streamed, so the runner is armed to
// fail the test if the host is touched at all: a refusal that still wrote
// something would be a different defect.
func installerRefusal(t *testing.T, host hostreg.Host, help, channel, dirty string) error {
	t.Helper()
	origChannel, origDirty, origTag := buildinfo.Channel, buildinfo.GitDirty, buildinfo.ReleaseTag
	t.Cleanup(func() { buildinfo.Channel, buildinfo.GitDirty, buildinfo.ReleaseTag = origChannel, origDirty, origTag })
	buildinfo.Channel, buildinfo.GitDirty, buildinfo.ReleaseTag = channel, dirty, ""

	fr := &fakeRunner{runFn: func(_ context.Context, argv []string, _ io.Reader) ([]byte, error) {
		t.Errorf("the refused install reached the host: %v", argv)
		return nil, fmt.Errorf("unexpected remote command: %v", argv)
	}}
	m := newTestManager(t, testRegistry(t, host), fr, Options{DeployHelp: help})
	_, err := m.deployInstaller(context.Background(), host, Preflight{OS: "linux", Arch: "amd64", Home: "/home/dev"}, nil)
	if err == nil {
		t.Fatalf("deployInstaller succeeded for channel %q with GitDirty %q", channel, dirty)
	}
	return err
}

// TestInstallerRefusalsNameSuppliedDeployHelp pins the remedy seam for the
// installer-path refusals. They used to end in "use the atomic push path or
// Options.BuildBinary" — an internal field an operator cannot act on — so the
// slice's promise that the refusals name the hub's flags held only for the
// terminal version refusal. With Options.DeployHelp supplied, both installer
// refusals carry the hub's flags instead. The release-with-no-stamped-tag
// refusal is the one that used to end in a hardcoded "use the atomic push path"
// and ignore the seam; it now carries the same clause as its siblings.
func TestInstallerRefusalsNameSuppliedDeployHelp(t *testing.T) {
	const help = "set -deploy-binary <path> (a pre-built evener for the host's target) or -build-source <path>"
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}

	for _, tc := range []struct {
		name    string
		channel string
		dirty   string
	}{
		{"a dirty controller", "", "true"},
		{"a channel with no publishable artifact", "nightly", ""},
		{"an empty channel (buildinfo's dev)", "", ""},
		{"a release build with no stamped tag", "release", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := installerRefusal(t, host, help, tc.channel, tc.dirty)
			if !strings.Contains(err.Error(), help) {
				t.Fatalf("installer refusal does not carry the embedder's help text %q: %v", help, err)
			}
			if strings.Contains(err.Error(), "Options.") {
				t.Fatalf("installer refusal still names a library-internal field: %v", err)
			}
		})
	}
}

// TestInstallerRefusalsKeepTheLibraryRemedy pins the other half of the seam: an
// embedder that names no flags (Options.DeployHelp empty) still sees the
// library's own sentence, so its text is what it was before the field existed.
func TestInstallerRefusalsKeepTheLibraryRemedy(t *testing.T) {
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
	const want = "use the atomic push path or Options.BuildBinary"
	for _, tc := range []struct{ channel, dirty string }{
		{"", "true"},
		{"nightly", ""},
		{"release", ""},
	} {
		err := installerRefusal(t, host, "", tc.channel, tc.dirty)
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("library default remedy changed for channel %q dirty %q, want %q in: %v", tc.channel, tc.dirty, want, err)
		}
	}
}

// TestInstallerRefusalRemedies checks each installer refusal carries the
// supplied deploy help when configured and the library remedy otherwise.
func TestInstallerRefusalRemedies(t *testing.T) {
	const help = "set -deploy-binary <path> (a pre-built evener for the host's target) or -build-source <path>"
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
	for _, tc := range []struct {
		name    string
		channel string
		dirty   string
		help    string
		want    string
	}{
		{"dirty controller with deploy help", "", "true", help, ""},
		{"nightly channel with deploy help", "nightly", "", help, ""},
		{"dev channel with deploy help", "", "", help, ""},
		{"release without tag with deploy help", "release", "", help, ""},
		{"dirty controller with library remedy", "", "true", "", "use the atomic push path or Options.BuildBinary"},
		{"nightly channel with library remedy", "nightly", "", "", "use the atomic push path or Options.BuildBinary"},
		{"release without tag with library remedy", "release", "", "", "use the atomic push path or Options.BuildBinary"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := installerRefusal(t, host, tc.help, tc.channel, tc.dirty)
			if tc.help != "" {
				if !strings.Contains(err.Error(), tc.help) {
					t.Fatalf("installer refusal does not carry the embedder's help text %q: %v", tc.help, err)
				}
				if strings.Contains(err.Error(), "Options.") {
					t.Fatalf("installer refusal still names a library-internal field: %v", err)
				}
				return
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("library default remedy changed for channel %q dirty %q, want %q in: %v", tc.channel, tc.dirty, tc.want, err)
			}
		})
	}
}

// TestInstallerMovedChannelRefusal checks a moved snapshot channel is a
// terminal version mismatch and carries supplied deploy help when configured.
func TestInstallerMovedChannelRefusal(t *testing.T) {
	origSHA, origDirty, origChannel := buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel
	t.Cleanup(func() { buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel = origSHA, origDirty, origChannel })
	buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel = "newsha", "", "snapshot"

	const help = "set -deploy-binary <path> (a pre-built evener for the host's target) or -build-source <path>"
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
	for _, tc := range []struct {
		name         string
		help         string
		wantTerminal bool
	}{
		{"moved channel with deploy help", help, false},
		{"moved channel without deploy help", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fr := &fakeRunner{runFn: func(_ context.Context, argv []string, _ io.Reader) ([]byte, error) {
				joined := strings.Join(argv, " ")
				switch {
				case strings.Contains(joined, "evener-install.XXXXXX"):
					return nil, nil
				case strings.Contains(joined, "launch-check"):
					return launchContract("oldersha"), nil
				default:
					return nil, fmt.Errorf("unexpected remote command: %v", argv)
				}
			}}
			m := newTestManager(t, testRegistry(t, host), fr, Options{controllerVersionOverride: "newsha", DeployHelp: tc.help})
			_, err := m.deployInstaller(context.Background(), host, Preflight{OS: "linux", Arch: "amd64", Home: "/home/dev"}, nil)
			if !errors.Is(err, ErrVersionMismatch) {
				t.Fatalf("err = %v, want ErrVersionMismatch", err)
			}
			if tc.help != "" && !strings.Contains(err.Error(), tc.help) {
				t.Fatalf("moved-channel refusal does not name the remedy %q: %v", tc.help, err)
			}
			if !tc.wantTerminal {
				return
			}
			if errors.Is(err, ErrDeploy) {
				t.Fatalf("err = %v still wraps ErrDeploy, so the supervisor would retry forever", err)
			}
			if !isTerminal(err) {
				t.Fatalf("err = %v, want a terminal refusal rather than an endless retry", err)
			}
		})
	}
}

// TestInstallerMovedChannelRefusalNamesThePushPath pins acceptance criterion 7's
// message clause: the terminal refusal a moved channel produces names the
// path that does carry a provable identity, through the same Options.DeployHelp
// seam. The refusal's type and terminality are pinned by
// TestInstallerVersionMismatchIsTerminal; this adds the remedy clause,
// which is the half an operator acts on.
func TestInstallerMovedChannelRefusalNamesThePushPath(t *testing.T) {
	origSHA, origDirty, origChannel := buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel
	t.Cleanup(func() { buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel = origSHA, origDirty, origChannel })
	buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel = "newsha", "", "snapshot"

	const help = "set -deploy-binary <path> (a pre-built evener for the host's target) or -build-source <path>"
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
	fr := &fakeRunner{runFn: func(_ context.Context, argv []string, _ io.Reader) ([]byte, error) {
		joined := strings.Join(argv, " ")
		switch {
		case strings.Contains(joined, "evener-install.XXXXXX"):
			return nil, nil
		case strings.Contains(joined, "launch-check"):
			// The installer succeeded but fetched a newer snapshot than this
			// controller's commit: a moved channel.
			return launchContract("oldersha"), nil
		default:
			return nil, fmt.Errorf("unexpected remote command: %v", argv)
		}
	}}
	m := newTestManager(t, testRegistry(t, host), fr, Options{controllerVersionOverride: "newsha", DeployHelp: help})

	_, err := m.deployInstaller(context.Background(), host, Preflight{OS: "linux", Arch: "amd64", Home: "/home/dev"}, nil)
	if !errors.Is(err, ErrVersionMismatch) {
		t.Fatalf("err = %v, want ErrVersionMismatch", err)
	}
	if !strings.Contains(err.Error(), help) {
		t.Fatalf("moved-channel refusal does not name the remedy %q: %v", help, err)
	}
}

// unstampedRefusal drives a deploy that writes an artifact the controller did
// not stamp and returns the terminal post-phase refusal it produces. It reads
// the shipped message rather than the clause alone, so the remedy seam is pinned
// on the same error an operator would see.
func unstampedRefusal(t *testing.T, opts Options) error {
	t.Helper()
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
	fr, ep := deployRunnerForFixture(t, "linux", "amd64",
		func(call int) ([]byte, error) {
			if call == 0 {
				// The on-disk binary before the deploy.
				return []byte(`{"hub_endpoint_schema":1,"protocol":"evener-appwire-v5","version":"oldsha","launch_flags":["api-log"]}`), nil
			}
			// The artifact the deploy wrote: right platform, foreign identity.
			return launchContract("othersha"), nil
		},
		nil,
	)
	ep.stopped = true
	opts.controllerVersionOverride = "newsha"
	if opts.sleep == nil {
		opts.sleep = func(context.Context, time.Duration) error { return nil }
	}
	if opts.BuildBinary == nil {
		opts.BuildBinary = writeStageBinary
	}
	m := newTestManager(t, testRegistry(t, host), fr, opts)
	testDeployRecorder(t, m)
	testRestartRecorder(t, m)

	_, err := m.Ensure(context.Background(), "alpha")
	if !errors.Is(err, ErrDeployUnstamped) {
		t.Fatalf("Ensure err = %v, want ErrDeployUnstamped", err)
	}
	return err
}

// TestUnstampedRefusalNamesSuppliedDeployHelp pins the remedy seam for the
// post-phase build-identity refusal: an operator whose artifact or build was not
// stamped is told which flags to set, not the library's internal fields.
func TestUnstampedRefusalNamesSuppliedDeployHelp(t *testing.T) {
	const help = "set -deploy-binary <path> (a pre-built evener for the host's target) or -build-source <path>"
	err := unstampedRefusal(t, Options{DeployHelp: help})
	if !strings.Contains(err.Error(), help) {
		t.Fatalf("unstamped refusal does not carry the embedder's help text %q: %v", help, err)
	}
	if strings.Contains(err.Error(), "Options.") {
		t.Fatalf("unstamped refusal still names a library-internal field: %v", err)
	}
}

// TestUnstampedRefusalKeepsTheLibraryRemedy pins the other half of the seam: an
// embedder with no flags to name still sees the sentence the refusal carried
// before the remedy moved behind Options.DeployHelp.
func TestUnstampedRefusalKeepsTheLibraryRemedy(t *testing.T) {
	err := unstampedRefusal(t, Options{})
	const want = "supply an artifact built from this controller's tree, or a build source"
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("library default remedy changed, want %q in: %v", want, err)
	}
}

// TestUnstampedRefusalRemedies checks the post-deploy build-identity refusal
// carries supplied deploy help when configured and the library remedy otherwise.
func TestUnstampedRefusalRemedies(t *testing.T) {
	const help = "set -deploy-binary <path> (a pre-built evener for the host's target) or -build-source <path>"
	for _, tc := range []struct {
		name       string
		help       string
		want       string
		rejectOpts bool
	}{
		{"supplied deploy help", help, "", true},
		{"library remedy", "", "supply an artifact built from this controller's tree, or a build source", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := Options{}
			if tc.help != "" {
				opts.DeployHelp = tc.help
			}
			err := unstampedRefusal(t, opts)
			if tc.help != "" {
				if !strings.Contains(err.Error(), tc.help) {
					t.Fatalf("unstamped refusal does not carry the embedder's help text %q: %v", tc.help, err)
				}
				if tc.rejectOpts && strings.Contains(err.Error(), "Options.") {
					t.Fatalf("unstamped refusal still names a library-internal field: %v", err)
				}
				return
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("library default remedy changed, want %q in: %v", tc.want, err)
			}
		})
	}
}
