package sshconn

// These tests pin the host-key trust boundary: only the first contact of an
// explicit Connect (marked with WithAcceptNewHostKey) whose effective ssh
// config leaves StrictHostKeyChecking at its default ("ask") may ask OpenSSH
// to accept a never-seen host key. Explicit StrictHostKeyChecking yes,
// unmarked Ensure calls (such as discovery), later preflight probes, deploy,
// the attach bridge, startup and background reconnects, Preflight, and
// AttachUnderGate keep strict verification. StrictHostKeyChecking=no is never
// emitted.

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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

	got := rawCommandArgvWithHostKey(WithAcceptNewHostKey(context.Background()), opts, host, "uname -s")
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
	marked := WithAcceptNewHostKey(context.Background())

	unchanged := map[string][]string{
		"rawCommandArgv":    rawCommandArgv(opts, host, "uname -s"),
		"evenerCommandArgv": evenerCommandArgv(opts, host, "launch-check", "--json"),
		"channelArgv":       channelArgv(opts, host),
		"sshConfigDumpArgv": sshConfigDumpArgv(opts, host, "/tmp/probe.cfg", "/tmp/probe.log"),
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
		"sshConfigDumpArgv":         unchanged["sshConfigDumpArgv"],
		"rawCommandArgvWithHostKey": rawCommandArgvWithHostKey(marked, opts, host, "uname -s"),
	}
	for name, argv := range builders {
		if opt := strictHostKeyOption(argv); opt == "no" {
			t.Fatalf("%s disabled host-key checking: %v", name, argv)
		}
	}
}

// A hostile registry value still lands strictly after "--", so accepting a new
// host key or probing ssh -G can never turn it into a controller-side ssh option.
func TestFirstContactArgvKeepsHostileHostAfterTerminator(t *testing.T) {
	t.Parallel()
	const hostile = "-oProxyCommand=touch /tmp/pwned"
	host := hostreg.Host{Name: "evil", SSH: hostile}
	argv := rawCommandArgvWithHostKey(WithAcceptNewHostKey(context.Background()), Options{}, host, "uname -s")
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
	dump := sshConfigDumpArgv(Options{}, host, "/tmp/probe.cfg", "/tmp/probe.log")
	dumpTerm := slices.Index(dump, "--")
	if dumpTerm < 0 || slices.Index(dump, hostile) != dumpTerm+1 {
		t.Fatalf("sshConfigDumpArgv did not keep hostile dest after --: %v", dump)
	}
}

// isSSHConfigDump reports whether argv is an `ssh ... -G -- <dest>` config probe.
func isSSHConfigDump(argv []string) bool {
	term := slices.Index(argv, "--")
	return term > 0 && slices.Contains(argv[:term], "-G")
}

// Unmarked Ensure (e.g., Manager discovery through thread/list) must never
// accept a new host key or override StrictHostKeyChecking.
func TestUnmarkedEnsureDoesNotAcceptNewHostKey(t *testing.T) {
	m, fr, _ := attachUnderGateManager(t, Options{})
	if _, err := m.Ensure(t.Context(), "alpha"); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	runs := fr.recordedRuns()
	if !sawRemoteCommand(runs, "uname -s") {
		t.Fatalf("Ensure issued no preflight first contact: %v", runs)
	}
	for _, argv := range runs {
		if isSSHConfigDump(argv) {
			t.Fatalf("unmarked Ensure probed ssh -G unexpectedly: %v", argv)
		}
	}
	requireNoHostKeyOverride(t, "unmarked Ensure", append(runs, fr.recordedStarts()...))
}

// sshConfigLogPath returns the -E log file path carried by an ssh -G argv, if any.
func sshConfigLogPath(argv []string) string {
	term := slices.Index(argv, "--")
	if term < 0 {
		term = len(argv)
	}
	for i := 0; i+1 < term; i++ {
		if argv[i] == "-E" {
			return argv[i+1]
		}
	}
	return ""
}

// Explicit Connect (WithAcceptNewHostKey) accepts a never-seen key on its first
// preflight contact only when native ssh -G reports "ask", the fallback probe
// resolves StrictHostKeyChecking to "accept-new", and the fallback probe read
// every config file that native ssh -G loaded; explicit ask, yes ("true"), no,
// missed system includes, and unreadable config stay untouched.
func TestEnsureAcceptsNewHostKeyOnlyOnFirstContact(t *testing.T) {
	t.Run("unset StrictHostKeyChecking upgrades first contact to accept-new", func(t *testing.T) {
		m, fr, _ := attachUnderGateManager(t, Options{})
		base := fr.runFn
		fr.runFn = func(ctx context.Context, argv []string, stdin io.Reader) ([]byte, error) {
			if isSSHConfigDump(argv) {
				if logPath := sshConfigLogPath(argv); logPath != "" {
					_ = os.WriteFile(logPath, []byte("debug1: Reading configuration data /etc/ssh/ssh_config\r\n"), 0o600)
				}
				if slices.Contains(argv, "-F") {
					return []byte("hostname alpha.example\nstricthostkeychecking accept-new\n"), nil
				}
				return []byte("hostname alpha.example\nstricthostkeychecking ask\n"), nil
			}
			return base(ctx, argv, stdin)
		}
		if _, err := m.Ensure(WithAcceptNewHostKey(t.Context()), "alpha"); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		if got := len(fr.recordedStarts()); got != 1 {
			t.Fatalf("attach bridge starts = %d, want 1", got)
		}
		all := append(fr.recordedRuns(), fr.recordedStarts()...)
		firstContacts := 0
		for _, argv := range all {
			if isSSHConfigDump(argv) {
				if opt := strictHostKeyOption(argv); opt != "" {
					t.Fatalf("ssh -G probe carried StrictHostKeyChecking=%s: %v", opt, argv)
				}
				continue
			}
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
	})

	t.Run("fallback probe missing a native system include mentioning StrictHostKeyChecking stays untouched", func(t *testing.T) {
		for _, line := range []string{"StrictHostKeyChecking ask\n", "StrictHostKeyChecking=ask\n"} {
			dropIn := filepath.Join(t.TempDir(), "strict.conf")
			if err := os.WriteFile(dropIn, []byte(line), 0o600); err != nil {
				t.Fatalf("write drop-in: %v", err)
			}
			m, fr, _ := attachUnderGateManager(t, Options{})
			base := fr.runFn
			fr.runFn = func(ctx context.Context, argv []string, stdin io.Reader) ([]byte, error) {
				if isSSHConfigDump(argv) {
					if logPath := sshConfigLogPath(argv); logPath != "" {
						if slices.Contains(argv, "-F") {
							_ = os.WriteFile(logPath, []byte("debug1: Reading configuration data /etc/ssh/ssh_config\r\n"), 0o600)
						} else {
							_ = os.WriteFile(logPath, []byte("debug1: Reading configuration data /etc/ssh/ssh_config\r\ndebug1: Reading configuration data "+dropIn+"\r\n"), 0o600)
						}
					}
					if slices.Contains(argv, "-F") {
						return []byte("stricthostkeychecking accept-new\n"), nil
					}
					return []byte("stricthostkeychecking ask\n"), nil
				}
				return base(ctx, argv, stdin)
			}
			if _, err := m.Ensure(WithAcceptNewHostKey(t.Context()), "alpha"); err != nil {
				t.Fatalf("Ensure: %v", err)
			}
			requireNoHostKeyOverride(t, "missed strict drop-in", append(fr.recordedRuns(), fr.recordedStarts()...))
		}
	})

	t.Run("fallback probe missing an unreadable native include stays untouched", func(t *testing.T) {
		missingDropIn := filepath.Join(t.TempDir(), "unreadable.conf")
		m, fr, _ := attachUnderGateManager(t, Options{})
		base := fr.runFn
		fr.runFn = func(ctx context.Context, argv []string, stdin io.Reader) ([]byte, error) {
			if isSSHConfigDump(argv) {
				if logPath := sshConfigLogPath(argv); logPath != "" {
					if slices.Contains(argv, "-F") {
						_ = os.WriteFile(logPath, []byte("debug1: Reading configuration data /etc/ssh/ssh_config\r\n"), 0o600)
					} else {
						_ = os.WriteFile(logPath, []byte("debug1: Reading configuration data /etc/ssh/ssh_config\r\ndebug1: Reading configuration data "+missingDropIn+"\r\n"), 0o600)
					}
				}
				if slices.Contains(argv, "-F") {
					return []byte("stricthostkeychecking accept-new\n"), nil
				}
				return []byte("stricthostkeychecking ask\n"), nil
			}
			return base(ctx, argv, stdin)
		}
		if _, err := m.Ensure(WithAcceptNewHostKey(t.Context()), "alpha"); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		requireNoHostKeyOverride(t, "unreadable missed drop-in", append(fr.recordedRuns(), fr.recordedStarts()...))
	})

	t.Run("fallback probe missing a SendEnv-only native drop-in still allows accept-new", func(t *testing.T) {
		dropIn := filepath.Join(t.TempDir(), "sendenv.conf")
		if err := os.WriteFile(dropIn, []byte("# comment mentioning StrictHostKeyChecking\nSendEnv LANG LC_*\n"), 0o600); err != nil {
			t.Fatalf("write drop-in: %v", err)
		}
		m, fr, _ := attachUnderGateManager(t, Options{})
		base := fr.runFn
		fr.runFn = func(ctx context.Context, argv []string, stdin io.Reader) ([]byte, error) {
			if isSSHConfigDump(argv) {
				if logPath := sshConfigLogPath(argv); logPath != "" {
					if slices.Contains(argv, "-F") {
						_ = os.WriteFile(logPath, []byte("debug1: Reading configuration data /etc/ssh/ssh_config\r\n"), 0o600)
					} else {
						_ = os.WriteFile(logPath, []byte("debug1: Reading configuration data /etc/ssh/ssh_config\r\ndebug1: Reading configuration data "+dropIn+"\r\n"), 0o600)
					}
				}
				if slices.Contains(argv, "-F") {
					return []byte("stricthostkeychecking accept-new\n"), nil
				}
				return []byte("stricthostkeychecking ask\n"), nil
			}
			return base(ctx, argv, stdin)
		}
		if _, err := m.Ensure(WithAcceptNewHostKey(t.Context()), "alpha"); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		var sawAcceptNew bool
		for _, argv := range fr.recordedRuns() {
			if sshRemoteCommand(argv) == "uname -s" && strictHostKeyOption(argv) == "accept-new" {
				sawAcceptNew = true
			}
		}
		if !sawAcceptNew {
			t.Fatalf("Ensure did not enable accept-new when missed drop-in only sets SendEnv: %v", fr.recordedRuns())
		}
	})

	for _, tc := range []struct {
		name      string
		nativeOut string
		nativeErr error
		probeOut  string
		probeErr  error
	}{
		{name: "native ssh -G reports yes even if -F probe misses relative include", nativeOut: "stricthostkeychecking true\n", probeOut: "stricthostkeychecking accept-new\n"},
		{name: "explicit StrictHostKeyChecking ask", nativeOut: "stricthostkeychecking ask\n", probeOut: "stricthostkeychecking ask\n"},
		{name: "explicit StrictHostKeyChecking yes (true in ssh -G)", nativeOut: "stricthostkeychecking true\n", probeOut: "stricthostkeychecking true\n"},
		{name: "explicit StrictHostKeyChecking yes literal", nativeOut: "stricthostkeychecking yes\n", probeOut: "stricthostkeychecking yes\n"},
		{name: "explicit StrictHostKeyChecking no", nativeOut: "stricthostkeychecking no\n", probeOut: "stricthostkeychecking no\n"},
		{name: "native ssh -G probe failed", nativeErr: errors.New("native ssh -G failed"), probeOut: "stricthostkeychecking accept-new\n"},
		{name: "fallback ssh -G probe failed", nativeOut: "stricthostkeychecking ask\n", probeErr: errors.New("fallback ssh -G failed")},
	} {
		t.Run(tc.name+" stays untouched", func(t *testing.T) {
			m, fr, _ := attachUnderGateManager(t, Options{})
			base := fr.runFn
			fr.runFn = func(ctx context.Context, argv []string, stdin io.Reader) ([]byte, error) {
				if isSSHConfigDump(argv) {
					if slices.Contains(argv, "-F") {
						return []byte(tc.probeOut), tc.probeErr
					}
					return []byte(tc.nativeOut), tc.nativeErr
				}
				return base(ctx, argv, stdin)
			}
			if _, err := m.Ensure(WithAcceptNewHostKey(t.Context()), "alpha"); err != nil {
				t.Fatalf("Ensure: %v", err)
			}
			requireNoHostKeyOverride(t, tc.name, append(fr.recordedRuns(), fr.recordedStarts()...))
		})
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

// Exercise real OpenSSH (`ssh -G -F <probe>`) against a fixture-owned config
// with absolute include paths inside t.TempDir() (independent of the runner
// account's passwd home and /etc/ssh/ssh_config), proving explicit
// `StrictHostKeyChecking ask`, `yes`, `no`, and `Match final` directives win
// ahead of the trailing fallback while unset hosts resolve to `accept-new`.
func TestShouldAcceptNewHostKeyRespectsExplicitSSHConfig(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("ssh not available on PATH")
	}
	dir := t.TempDir()
	fixturePath := filepath.Join(dir, "fixture_ssh_config")
	cfg := strings.Join([]string{
		"Host explicit-ask",
		"  StrictHostKeyChecking ask",
		"Host explicit-yes",
		"  StrictHostKeyChecking yes",
		"Host explicit-no",
		"  StrictHostKeyChecking no",
		"Host unset-host",
		"  User bob",
		"Match final host final-ask",
		"  StrictHostKeyChecking ask",
		"",
	}, "\n")
	if err := os.WriteFile(fixturePath, []byte(cfg), 0o600); err != nil {
		t.Fatalf("write fixture ssh config: %v", err)
	}
	probePath := filepath.Join(dir, "probe_ssh_config")
	if err := os.WriteFile(probePath, []byte(buildSSHHostKeyProbeConfig(fixturePath)), 0o600); err != nil {
		t.Fatalf("write probe ssh config: %v", err)
	}

	runner := execRunner{}
	for _, tc := range []struct {
		host string
		want bool
	}{
		{host: "explicit-ask", want: false},
		{host: "explicit-yes", want: false},
		{host: "explicit-no", want: false},
		{host: "final-ask", want: false},
		{host: "unset-host", want: true},
		{host: "brand-new-host", want: true},
	} {
		t.Run(tc.host, func(t *testing.T) {
			logPath := filepath.Join(dir, tc.host+".log")
			out, err := runner.Run(t.Context(), sshConfigDumpArgv(Options{}, hostreg.Host{Name: tc.host, SSH: tc.host}, probePath, logPath), nil)
			if err != nil {
				t.Fatalf("ssh -G -F probe for %q: %v (%s)", tc.host, err, out)
			}
			logBytes, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatalf("read probe log for %q: %v", tc.host, err)
			}
			readFiles := sshConfigReadFiles(logBytes)
			if _, ok := readFiles[fixturePath]; !ok {
				t.Fatalf("probe log for %q did not record fixture %q: %v", tc.host, fixturePath, readFiles)
			}
			got := sshConfigStrictHostKeyChecking(out) == "accept-new"
			if got != tc.want {
				t.Fatalf("probe accept-new for %q = %t (effective=%q), want %t", tc.host, got, sshConfigStrictHostKeyChecking(out), tc.want)
			}
		})
	}
}
