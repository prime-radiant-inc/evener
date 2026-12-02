package sshconn

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/internal/remoteinstall"
)

// TestInstallerPinsDefaultDirsAgainstInheritedEnv pins the round-twelve
// Medium that the default-path install left PREFIX/BINDIR/EVENER_SHARE_BINDIR to
// the remote shell environment, while the manager recorded and probed
// $HOME/.local/bin/evener. A non-interactive ssh session still carries whatever
// the server environment or the ssh user's login setup exports, so an inherited
// PREFIX (say /usr/local) installed the binary somewhere the manager never
// probes, records, or relaunches — while the deploy reported success. The default
// dirs are now passed explicitly; install.sh gives BINDIR and EVENER_SHARE_BINDIR
// precedence over PREFIX (install.sh:7-18), so the layout is pinned to the run
// target the manager records.
func TestInstallerPinsDefaultDirsAgainstInheritedEnv(t *testing.T) {
	// The fix's premise, pinned: install.sh derives its two directories from
	// PREFIX only as a FALLBACK. If that ever changes, this fails and the fix must
	// change with it rather than silently relying on an inherited variable.
	for _, line := range []string{
		"bindir=${BINDIR:-$prefix/bin}",
		"share_bindir=${EVENER_SHARE_BINDIR:-$prefix/share/evener/bin}",
	} {
		if !strings.Contains(string(remoteinstall.Script), line) {
			t.Fatalf("install.sh no longer treats BINDIR/EVENER_SHARE_BINDIR as the override for PREFIX (missing %q); an inherited PREFIX could install outside the recorded run target", line)
		}
	}

	const home = "/home/dev"
	bindir, shareBindir, target, err := installerDirs(hostreg.Host{Name: "alpha"}, Preflight{Home: home})
	if err != nil {
		t.Fatalf("installerDirs(default): %v", err)
	}
	if target != "/home/dev/.local/bin/evener" {
		t.Fatalf("run target = %q, want the installer default ~/.local/bin/evener", target)
	}
	got := remoteinstall.Command("snapshot", "", bindir, shareBindir)
	for _, want := range []string{"BINDIR=" + bindir, "EVENER_SHARE_BINDIR=" + shareBindir} {
		if !strings.Contains(got, want) {
			t.Fatalf("installer command does not pin %s: %q", want, got)
		}
	}
	// The hub passes no PREFIX, so the variable is pinned to empty rather than
	// left out: with BINDIR/EVENER_SHARE_BINDIR already pinned, an inherited
	// remote PREFIX could still move install.sh's fallback layout, and empty is
	// what makes install.sh compute the documented default.
	if !strings.Contains(got, "PREFIX=''") {
		t.Fatalf("installer command does not pin PREFIX to empty, so an inherited remote PREFIX could still move the fallback layout: %q", got)
	}
}

// TestInstallerCommandVerifiesByteCount pins the round-twelve Medium that
// the embedded installer was streamed with `cat > "$tmp" && sh "$tmp"` and no
// byte-count check, unlike pushBinaryRemote. ssh reports a dropped stream as a
// successful EOF, so `cat` exits 0 on a partial transfer and a truncated
// installer executed as a valid partial script, leaving a half-installed
// share/evener/bin. The count is checked — before the script is handed to sh, not
// after — exactly as the push path checks the binary it streams.
func TestInstallerCommandVerifiesByteCount(t *testing.T) {
	got := remoteinstall.Command("v1.2.3", "", "/opt/evener/bin", "/opt/evener/share/evener/bin")
	check := "v=$(wc -c < \"$tmp\" | tr -d '[:space:]') && [ \"$v\" = " + strconv.Itoa(len(remoteinstall.Script)) + " ]"
	if !strings.Contains(got, check) {
		t.Fatalf("the installer command does not check the streamed script's byte count: %q", got)
	}
	// The check must gate the execution: `cat > "$tmp" && <count> && env … sh "$tmp"`.
	// A check that ran after `sh` (or in a pipeline) would come too late.
	writeIdx := strings.Index(got, "cat > \"$tmp\"")
	checkIdx := strings.Index(got, check)
	shIdx := strings.Index(got, "sh \"$tmp\"")
	if writeIdx < 0 || checkIdx < 0 || shIdx < 0 {
		t.Fatalf("the installer command lost a step of the handoff: %q", got)
	}
	if writeIdx >= checkIdx || checkIdx >= shIdx {
		t.Fatalf("byte-count check is not between the write and the execution: %q", got)
	}
	if !strings.Contains(got[writeIdx:shIdx], "&& "+check+" && env ") {
		t.Fatalf("the byte-count check does not gate the execution: %q", got)
	}

	// The count the command checks is bound to the script it streams (the size
	// is not a parameter), so a command that counts any length other than the
	// embedded copy's is not representable; the end-to-end deploy test pins the
	// same number deployInstaller actually sends.
	if !strings.Contains(got, fmt.Sprintf("[ \"$v\" = %d ]", len(remoteinstall.Script))) {
		t.Fatalf("the installer command does not pin the embedded script's length (%d): %q", len(remoteinstall.Script), got)
	}
}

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
