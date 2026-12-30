package sshconn

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
)

// TestPreflightProbesInstallerDefaultWithoutADeploy pins the round-twelve
// Medium that the installer-default fallback probe ran only when m.canDeploy()
// was true, so a controller with no build source (or an unpublishable installer
// ref) could not discover a perfectly good installed binary that is simply off
// the non-interactive PATH — preflight reported ErrExecutableMissing and the
// attach failed for a host that needed no deploy at all. Only the later
// deploy decision is gated on canDeploy.
func TestPreflightProbesInstallerDefaultWithoutADeploy(t *testing.T) {
	const resolved = "/home/dev/.local/bin/evener"
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example"} // no evener_path
	fr := &fakeRunner{runFn: func(_ context.Context, argv []string, _ io.Reader) ([]byte, error) {
		switch classifyRemote(argv) {
		case opUnameKernel:
			return []byte("Linux\n"), nil
		case opUnameArch:
			return []byte("x86_64\n"), nil
		case opEnvironment:
			return []byte("HOME=/home/dev\nXDG_STATE_HOME=\nXDG_CONFIG_HOME=\n"), nil
		case opUserID:
			return []byte("1000\n"), nil
		case opLaunchCheck:
			switch launchCheckTarget(argv) {
			case resolved:
				return []byte(goodLaunchCheck), nil
			case "evener":
				// The non-interactive PATH carries no evener.
				return []byte("sh: 1: evener: not found\n"), exitStatus(t, 127)
			}
			return nil, fmt.Errorf("unexpected launch-check target: %v", argv)
		case opPresenceProbe:
			// The dedicated executable probe: absent.
			return nil, exitStatus(t, 1)
		case opDefaultInstall:
			// The classifier matches the probe's guard, not its path, so pin the
			// documented default here: a probe pointed elsewhere must not pass.
			if !strings.Contains(strings.Join(argv, " "), "${HOME-}/.local/bin/evener") {
				return nil, fmt.Errorf("installer-default probe does not name ~/.local/bin/evener: %v", argv)
			}
			return []byte(resolved + "\n"), nil
		default:
			return nil, fmt.Errorf("unexpected remote command: %v", argv)
		}
	}}
	m := newTestManager(t, testRegistry(t, host), fr, Options{})
	if m.canDeploy() {
		t.Fatal("test premise: an unstamped controller with no build source must not be able to deploy")
	}

	facts, err := m.preflight(context.Background(), host)
	if err != nil {
		t.Fatalf("preflight: %v (an installed binary off the non-interactive PATH must be discovered even with no deploy configured)", err)
	}
	if !facts.LaunchCheckKnown || facts.Version != "dev" {
		t.Fatalf("preflight did not read the installer-default binary's contract: %+v", facts)
	}
	if got := m.resolvedTarget(host.Name); got != resolved {
		t.Fatalf("preflight did not record the discovered target: got %q, want %q", got, resolved)
	}
}

// Build equality is irrelevant to ordinary startup eligibility, including dev
// and dirty identities. Protocol and launch capabilities still govern startup.
func TestBuildLabelsDoNotRequireDeployment(t *testing.T) {
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example"}
	m := newTestManager(t, testRegistry(t, host), &fakeRunner{}, Options{BuildBinary: writeStageBinary})
	for _, version := range []string{"abc1234-dirty", "dev", "abc1234", "other"} {
		facts := Preflight{LaunchCheckKnown: true, Protocol: appwire.ProtocolVersion, Version: version, LaunchFlags: []string{requiredLaunchFlag}}
		if m.deployRequired(facts) {
			t.Fatalf("build %q required deployment", version)
		}
		facts.LaunchFlags = nil
		if !m.deployRequired(facts) {
			t.Fatal("missing startup capability did not require repair")
		}
	}
}

// TestUnrelatedHealthBodyIsNotTheHostsHub verifies that probeRunningHub only
// accepts a validated hub endpoint report, rejecting arbitrary JSON objects.
func TestUnrelatedHealthBodyIsNotTheHostsHub(t *testing.T) {
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example"}
	for _, body := range []string{
		`{"version":"newsha"}`,
		`{"status":"ok","version":"newsha"}`,
		`{"version":"newsha","mobile_api_version":1,"hub_addr":"127.0.0.2:9180"}`,
		`{"version":"newsha","mobile_api_version":7,"hub_addr":"127.0.0.1:9180"}`,
	} {
		fr := &fakeRunner{runFn: func(_ context.Context, _ []string, _ io.Reader) ([]byte, error) {
			return []byte(body), nil
		}}
		m := newTestManager(t, testRegistry(t, host), fr, Options{controllerVersionOverride: "newsha"})
		if got, ok := m.probeRunningHub(context.Background(), host, endpointTestFacts()); ok {
			t.Fatalf("an unrelated body was read as the host's hub: %s -> %+v", body, got)
		}
	}

	// Discovery now returns the selected hub's validated endpoint report, not
	// an arbitrary health object from a configured listener.
	report := remoteEndpointFixture("/home/dev/.config/evener/hub.toml", "127.0.0.1:9180", "boot-one")
	report.Running.Version = "newsha"
	fr := &fakeRunner{runFn: func(_ context.Context, _ []string, _ io.Reader) ([]byte, error) {
		return []byte(mustEndpointJSON(t, report)), nil
	}}
	m := newTestManager(t, testRegistry(t, host), fr, Options{controllerVersionOverride: "newsha"})
	got, ok := m.probeRunningHub(context.Background(), host, endpointTestFacts())
	if !ok || got.version != "newsha" {
		t.Fatalf("the host's hub was not recognized: (%+v,%v)", got, ok)
	}
}
