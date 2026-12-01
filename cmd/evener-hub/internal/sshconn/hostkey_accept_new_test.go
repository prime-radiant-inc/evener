package sshconn

// These tests pin the host-key trust boundary: only the first contact of an
// explicit Connect may ask OpenSSH to accept a never-seen host key, and every
// other command — later preflight probes, deploy, the attach bridge, startup
// and background reconnects, Preflight, and AttachUnderGate — keeps strict
// verification. OpenSSH's StrictHostKeyChecking=no is never emitted.

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
)

// strictHostKeyOption returns the StrictHostKeyChecking value an ssh argv
// carries, or "" when it carries none.
func strictHostKeyOption(argv []string) string {
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == "-o" && strings.HasPrefix(argv[i+1], "StrictHostKeyChecking=") {
			return strings.TrimPrefix(argv[i+1], "StrictHostKeyChecking=")
		}
	}
	return ""
}

// sawRemoteCommand reports whether any argv carries exactly remote as its
// remote command.
func sawRemoteCommand(argvs [][]string, remote string) bool {
	for _, argv := range argvs {
		if sshRemoteCommand(argv) == remote {
			return true
		}
	}
	return false
}

// requireNoHostKeyOverride fails when any argv carries a
// StrictHostKeyChecking option of any value.
func requireNoHostKeyOverride(t *testing.T, what string, argvs [][]string) {
	t.Helper()
	for _, argv := range argvs {
		if opt := strictHostKeyOption(argv); opt != "" {
			t.Fatalf("%s carried StrictHostKeyChecking=%s: %v", what, opt, argv)
		}
	}
}

func hostKeyTestOptions() Options {
	return Options{ConnectTimeout: 7 * time.Second, ServerAliveInterval: 9 * time.Second, ServerAliveCountMax: 2}
}

// The marked builder is the unmarked builder plus the accept-new option before
// the "--" terminator, and it is identical without the mark.
func TestRawCommandArgvWithHostKeyOnlyAcceptsNewWhenMarked(t *testing.T) {
	t.Parallel()
	opts := hostKeyTestOptions()
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example", KeyPath: "/keys/alpha"}

	plain := rawCommandArgv(opts, host, "uname -s")
	if got := rawCommandArgvWithHostKey(context.Background(), opts, host, "uname -s"); !slices.Equal(got, plain) {
		t.Fatalf("unmarked first contact = %v, want the ordinary raw argv %v", got, plain)
	}

	got := rawCommandArgvWithHostKey(withAcceptNewHostKey(context.Background()), opts, host, "uname -s")
	want := slices.Concat(
		sshBaseArgv(opts),
		[]string{"-o", "StrictHostKeyChecking=accept-new"},
		sshIdentityArgv(host),
		sshDest(host),
		[]string{"uname -s"},
	)
	if !slices.Equal(got, want) {
		t.Fatalf("marked first contact = %v, want %v", got, want)
	}
	term := slices.Index(got, "--")
	accept := slices.Index(got, "StrictHostKeyChecking=accept-new")
	if term < 0 || accept < 0 || accept > term {
		t.Fatalf("accept-new option is not an ssh option before --: %v", got)
	}
}

// Only the first-contact builder may set StrictHostKeyChecking, and no builder
// may ever disable verification.
func TestSSHArgvBuildersNeverDisableHostKeyChecking(t *testing.T) {
	t.Parallel()
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example", KeyPath: "/keys/alpha", EvenerPath: "/opt/evener/bin/evener"}
	opts := hostKeyTestOptions()
	marked := withAcceptNewHostKey(context.Background())

	unchanged := map[string][]string{
		"rawCommandArgv":    rawCommandArgv(opts, host, "uname -s"),
		"evenerCommandArgv": evenerCommandArgv(opts, host, "launch-check", "--json"),
		"channelArgv":       channelArgv(opts, host),
	}
	for name, argv := range unchanged {
		if opt := strictHostKeyOption(argv); opt != "" {
			t.Fatalf("%s set StrictHostKeyChecking=%s: %v", name, opt, argv)
		}
	}

	builders := map[string][]string{
		"rawCommandArgv":            unchanged["rawCommandArgv"],
		"evenerCommandArgv":         unchanged["evenerCommandArgv"],
		"channelArgv":               unchanged["channelArgv"],
		"rawCommandArgvWithHostKey": rawCommandArgvWithHostKey(marked, opts, host, "uname -s"),
	}
	for name, argv := range builders {
		if opt := strictHostKeyOption(argv); opt == "no" {
			t.Fatalf("%s disabled host-key checking: %v", name, argv)
		}
	}
}

// A hostile registry value still lands strictly after "--", so accepting a new
// host key can never turn it into a controller-side ssh option.
func TestFirstContactArgvKeepsHostileHostAfterTerminator(t *testing.T) {
	t.Parallel()
	const hostile = "-oProxyCommand=touch /tmp/pwned"
	argv := rawCommandArgvWithHostKey(withAcceptNewHostKey(context.Background()), Options{}, hostreg.Host{Name: "evil", SSH: hostile}, "uname -s")
	term := slices.Index(argv, "--")
	if term < 0 {
		t.Fatalf("first contact argv has no option terminator: %v", argv)
	}
	if dest := slices.Index(argv, hostile); dest != term+1 {
		t.Fatalf("hostile dest at %d is not the argument after -- at %d: %v", dest, term, argv)
	}
	if accept := slices.Index(argv, "StrictHostKeyChecking=accept-new"); accept < 0 || accept > term {
		t.Fatalf("accept-new option is not before the terminator: %v", argv)
	}
}

// Explicit Connect (Ensure) accepts a never-seen key on its first preflight
// contact only: every later probe and the attach bridge stay strictly verified.
func TestEnsureAcceptsNewHostKeyOnlyOnFirstContact(t *testing.T) {
	m, fr, _ := attachUnderGateManager(t, Options{})
	if _, err := m.Ensure(t.Context(), "alpha"); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if got := len(fr.recordedStarts()); got != 1 {
		t.Fatalf("attach bridge starts = %d, want 1", got)
	}
	all := append(fr.recordedRuns(), fr.recordedStarts()...)
	firstContacts := 0
	for _, argv := range all {
		if sshRemoteCommand(argv) == "uname -s" {
			firstContacts++
			term := slices.Index(argv, "--")
			accept := slices.Index(argv, "StrictHostKeyChecking=accept-new")
			if term < 0 || accept < 0 || accept > term {
				t.Fatalf("first contact did not accept-new before --: %v", argv)
			}
			continue
		}
		if opt := strictHostKeyOption(argv); opt != "" {
			t.Fatalf("a command other than the first contact set StrictHostKeyChecking=%s: %v", opt, argv)
		}
	}
	if firstContacts != 1 {
		t.Fatalf("first-contact commands = %d, want 1", firstContacts)
	}
}

// Background reconnects never accept a new key: recovery must keep failing
// closed on a changed host key.
func TestBackgroundReconnectDoesNotAcceptNewHostKey(t *testing.T) {
	m, fr, host := attachUnderGateManager(t, Options{})
	lock := m.hostLock(host.Name)
	defer m.releaseHostLock(host.Name)
	if !m.reconnectOnce(t.Context(), host, lock) && !m.Attached(host.Name) {
		t.Fatal("reconnectOnce neither attached nor reported another attempt")
	}
	if !m.Attached(host.Name) {
		t.Fatal("reconnectOnce did not attach")
	}
	runs := fr.recordedRuns()
	if !sawRemoteCommand(runs, "uname -s") {
		t.Fatalf("the reconnect issued no preflight first contact: %v", runs)
	}
	requireNoHostKeyOverride(t, "background reconnect", append(runs, fr.recordedStarts()...))
}

// The startup reconnect ladder dials with strict verification too.
func TestStartupReconnectDoesNotAcceptNewHostKey(t *testing.T) {
	fixture := newStartupHostFixture(true)
	log := &startupEventLog{}
	m := fixture.manager(t, Options{OnEvent: log.record})
	if err := m.StartReconnect("alpha"); err != nil {
		t.Fatalf("StartReconnect: %v", err)
	}
	log.waitFor(t, "the startup attach", startupKind(EventAttached))
	fr := m.runner.(*fakeRunner)
	runs := fr.recordedRuns()
	if !sawRemoteCommand(runs, "uname -s") {
		t.Fatalf("the startup loop issued no preflight first contact: %v", runs)
	}
	requireNoHostKeyOverride(t, "startup reconnect", append(runs, fr.recordedStarts()...))
}

// A direct Preflight and an operation-owned AttachUnderGate stay strictly
// verified: neither is a user-visible explicit Connect.
func TestPreflightAndAttachUnderGateDoNotAcceptNewHostKey(t *testing.T) {
	m, fr, host := attachUnderGateManager(t, Options{})

	if _, err := m.Preflight(t.Context(), host); err != nil {
		t.Fatalf("Preflight: %v", err)
	}
	runs := fr.recordedRuns()
	if !sawRemoteCommand(runs, "uname -s") {
		t.Fatalf("Preflight issued no first contact: %v", runs)
	}
	requireNoHostKeyOverride(t, "Preflight", append(runs, fr.recordedStarts()...))

	release, err := m.TryAcquire(host.Name, attachUnderGateCaller())
	if err != nil {
		t.Fatalf("TryAcquire: %v", err)
	}
	defer release()
	beforeRuns, beforeStarts := len(fr.recordedRuns()), len(fr.recordedStarts())
	_, handoff, err := m.AttachUnderGate(t.Context(), host, attachUnderGateCaller(), true)
	if err != nil {
		t.Fatalf("AttachUnderGate: %v", err)
	}
	if !handoff() {
		t.Fatal("the handoff did not start the supervisor")
	}
	attachedRuns := fr.recordedRuns()[beforeRuns:]
	attachedStarts := fr.recordedStarts()[beforeStarts:]
	if len(attachedRuns) == 0 {
		t.Fatal("AttachUnderGate ran no remote command")
	}
	requireNoHostKeyOverride(t, "AttachUnderGate", append(attachedRuns, attachedStarts...))
}
