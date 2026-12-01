package sshconn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
)

// snapshotController pins a snapshot-channel controller whose own commit is sha.
// The returned tip is a published commit ahead of it, which the mutable channel
// admits after the installer fetches it.
func snapshotController(t *testing.T, sha string) (tip string) {
	t.Helper()
	origSHA, origDirty, origChannel := buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel
	t.Cleanup(func() {
		buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel = origSHA, origDirty, origChannel
	})
	buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel = sha, "", "snapshot"
	return "29e22a56b1c2d3e4f5a6b7c8d9e0f1a2b3c4d5e6"
}

// crossPlatformUname returns the supported host target opposite this
// controller's own, or skips when no such host exists for the platform running
// the test (preflight supports only linux/amd64 and darwin/arm64).
func crossPlatformUname(t *testing.T) (kernel, arch string) {
	t.Helper()
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "linux/amd64":
		return "Darwin", "arm64"
	case "darwin/arm64":
		return "Linux", "x86_64"
	default:
		t.Skipf("no supported cross-platform host target for controller %s/%s", runtime.GOOS, runtime.GOARCH)
		return "", ""
	}
}

// freshInstallerHost models a host with no evener at all whose install is
// scripted at the remote boundary. The portable debug/install commands answer,
// and the installed binary reports whatever version and protocol the test set.
type freshInstallerHost struct {
	kernel, arch      string
	installedVersion  string
	installedProtocol string
	installerRan      bool
	relaunched        bool
}

func (h *freshInstallerHost) runner(t *testing.T) *fakeRunner {
	t.Helper()
	const runTarget = "/home/dev/.local/bin/evener"
	fr := &fakeRunner{runFn: func(_ context.Context, argv []string, stdin io.Reader) ([]byte, error) {
		switch classifyRemote(argv) {
		case opDefaultInstall:
			return nil, nil // no installer-default binary
		case opUnameKernel:
			return []byte(h.kernel + "\n"), nil
		case opUnameArch:
			return []byte(h.arch + "\n"), nil
		case opUserID:
			return []byte("1000\n"), nil
		case opEnvironment:
			return []byte("HOME=/home/dev\nXDG_STATE_HOME=\nXDG_CONFIG_HOME=\n"), nil
		case opPresenceProbe:
			if h.installerRan {
				return nil, nil
			}
			return nil, exitStatus(t, 1)
		case opLaunchCheck:
			if !h.installerRan {
				return []byte("sh: 1: evener: not found\n"), exitStatus(t, 127)
			}
			if strings.Contains(strings.Join(argv, " "), "--protocol") && h.installedProtocol != appwire.ProtocolVersion {
				return []byte("unsupported appwire protocol\n"), exitStatus(t, 1)
			}
			return []byte(fmt.Sprintf(`{"hub_endpoint_schema":1,"protocol":%q,"version":%q,"launch_flags":["api-log"]}`,
				h.installedProtocol, h.installedVersion)), nil
		case opCommandLookup:
			if h.installerRan {
				return []byte(runTarget + "\n"), nil
			}
			return []byte(evenerPathMissingMarker + "\n"), nil
		case opBinaryInstall:
			h.installerRan = true
			if stdin != nil {
				_, _ = io.ReadAll(stdin)
			}
			return nil, nil
		case opResolveExec, opCreateTarget:
			return []byte(runTarget + "\n"), nil
		case opMakeDir, opInstallDirProbe, opSystemdUnits:
			return nil, nil
		case opListenerProbe:
			if h.relaunched {
				return []byte("4242\n"), nil
			}
			return []byte(noListenerMarker + "\n"), nil
		case opRelaunch:
			h.relaunched = true
			return nil, nil
		case opHealth:
			if !h.relaunched {
				return nil, errors.New("curl: (7) Failed to connect")
			}
			// A moved snapshot tip has no controller pin: an empty (or different)
			// backend_git_sha must be accepted once the version matches.
			return []byte(fmt.Sprintf(`{"version":%q,"backend_git_sha":"","mobile_api_version":1,"hub_addr":"127.0.0.1:9180"}`, h.installedVersion)), nil
		default:
			return nil, fmt.Errorf("unexpected remote command: %v", argv)
		}
	}}
	fr.startFn = func(ctx context.Context, argv []string, stderr io.Writer) (Stdio, error) {
		if !h.relaunched {
			return nil, errors.New("bridge has no listener")
		}
		return goodStartFn(t)(ctx, argv, stderr)
	}
	selected := modelSelectedProcess(t, fr, runTarget, h.installedVersion, h.installedVersion)
	selected.stopped, selected.adhoc = true, true
	return fr
}

func newChannelTipManager(t *testing.T, fr *fakeRunner, opts Options) *Manager {
	t.Helper()
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example"}
	m := newTestManager(t, testRegistry(t, host), fr, opts)
	testDeployRecorder(t, m)
	testRestartRecorder(t, m)
	return m
}

// A snapshot controller behind the channel tip reaches a fresh cross-platform
// host through the installer, which fetches the moved tip. Ensure must verify
// the installed commit against the published channel and attach, instead of
// refusing it as an unstamped build.
func TestEnsureFreshCrossPlatformHostAcceptsMovedSnapshotTip(t *testing.T) {
	tip := snapshotController(t, "e19745c")
	kernel, arch := crossPlatformUname(t)
	h := &freshInstallerHost{kernel: kernel, arch: arch, installedVersion: "29e22a5", installedProtocol: appwire.ProtocolVersion}
	fr := h.runner(t)
	checked := 0
	m := newChannelTipManager(t, fr, Options{
		controllerVersionOverride: "e19745c",
		BuildBinary:               writeStageBinary,
		OwnExecutable:             true,
		CheckChannelTip: func(_ context.Context, channel string) (string, error) {
			checked++
			return tip, nil
		},
		sleep: func(context.Context, time.Duration) error { return nil },
	})

	ch, err := m.Ensure(t.Context(), "alpha")
	if err != nil || ch == nil {
		t.Fatalf("Ensure: channel=%v err=%v (a moved snapshot tip the channel published must be accepted)", ch, err)
	}
	if !h.installerRan || !h.relaunched {
		t.Fatalf("installerRan=%t relaunched=%t, want the installer to install and the hub to start", h.installerRan, h.relaunched)
	}
	if checked == 0 {
		t.Fatal("Ensure never consulted the channel tip, so the installed commit was not verified against the published channel")
	}
}

// The channel moving forward may also move the protocol forward. Ensure must
// refuse that as a newer host rather than start or attach a binary it cannot
// speak to.
func TestEnsureMovedSnapshotTipWithNewerProtocolIsRefused(t *testing.T) {
	tip := snapshotController(t, "e19745c")
	kernel, arch := crossPlatformUname(t)
	h := &freshInstallerHost{kernel: kernel, arch: arch, installedVersion: "29e22a5", installedProtocol: "evener-appwire-v999"}
	fr := h.runner(t)
	m := newChannelTipManager(t, fr, Options{
		controllerVersionOverride: "e19745c",
		BuildBinary:               writeStageBinary,
		OwnExecutable:             true,
		CheckChannelTip:           func(context.Context, string) (string, error) { return tip, nil },
		sleep:                     func(context.Context, time.Duration) error { return nil },
	})

	ch, err := m.Ensure(t.Context(), "alpha")
	if ch != nil || !errors.Is(err, ErrHostProtocolNewer) || !isTerminal(err) {
		t.Fatalf("Ensure: channel=%v err=%v terminal=%v, want a terminal ErrHostProtocolNewer", ch, err, isTerminal(err))
	}
	if h.relaunched || len(fr.recordedStarts()) != 0 {
		t.Fatalf("relaunched=%t starts=%d, want no start and no attach for a newer protocol", h.relaunched, len(fr.recordedStarts()))
	}
}

// A commit the published channel does not name is not the controller's build
// and not the tip, so the deploy stays the terminal version refusal it was.
func TestEnsureInstalledCommitOutsideTheChannelTipIsRefused(t *testing.T) {
	tip := snapshotController(t, "e19745c")
	kernel, arch := crossPlatformUname(t)
	h := &freshInstallerHost{kernel: kernel, arch: arch, installedVersion: "deadbee", installedProtocol: appwire.ProtocolVersion}
	fr := h.runner(t)
	m := newChannelTipManager(t, fr, Options{
		controllerVersionOverride: "e19745c",
		BuildBinary:               writeStageBinary,
		OwnExecutable:             true,
		CheckChannelTip:           func(context.Context, string) (string, error) { return tip, nil },
		sleep:                     func(context.Context, time.Duration) error { return nil },
	})

	ch, err := m.Ensure(t.Context(), "alpha")
	if ch != nil || !errors.Is(err, ErrVersionMismatch) || !isTerminal(err) {
		t.Fatalf("Ensure: channel=%v err=%v terminal=%v, want a terminal ErrVersionMismatch", ch, err, isTerminal(err))
	}
	if h.relaunched || len(fr.recordedStarts()) != 0 {
		t.Fatalf("relaunched=%t starts=%d, want no start and no attach for an unverified commit", h.relaunched, len(fr.recordedStarts()))
	}
}

// The channel-tip allowance belongs to the installer fallback only. A push
// deploys this controller's own artifact, so the post-deploy identity check
// stays strict even when the host reports a commit the channel names.
func TestEnsurePushPathStillRejectsAMovedChannelTip(t *testing.T) {
	tip := snapshotController(t, "e19745c")
	h := &freshInstallerHost{kernel: "Linux", arch: "x86_64", installedVersion: "29e22a5", installedProtocol: appwire.ProtocolVersion}
	fr := h.runner(t)
	m := newChannelTipManager(t, fr, Options{
		controllerVersionOverride: "e19745c",
		BuildBinary:               writeStageBinary,
		CheckChannelTip:           func(context.Context, string) (string, error) { return tip, nil },
		sleep:                     func(context.Context, time.Duration) error { return nil },
	})

	ch, err := m.Ensure(t.Context(), "alpha")
	if ch != nil || !errors.Is(err, ErrDeployUnstamped) || !isTerminal(err) {
		t.Fatalf("Ensure: channel=%v err=%v terminal=%v, want the push path's terminal ErrDeployUnstamped", ch, err, isTerminal(err))
	}
	if !h.installerRan {
		t.Fatal("push deploy never ran")
	}
}

// An already-serving host whose protocol is older is upgraded through the
// installer. The restart must expect the commit the channel installed, not the
// controller's stale commit, and must not pin the controller's SHA: the health
// answer carries the moved tip and an empty backend_git_sha.
func TestEnsureUpgradeToMovedSnapshotTipRestartsOnTheInstalledCommit(t *testing.T) {
	tip := snapshotController(t, "e19745c")
	kernel, _ := crossPlatformUname(t)
	hostOS, hostArch := "darwin", "arm64"
	if kernel == "Linux" {
		hostOS, hostArch = "linux", "amd64"
	}
	diskVersion, diskProtocol := "old-build", "evener-appwire-v5"
	runningVersion := "old-build"
	restarted := false
	fr, selected := deployRunnerForFixture(t, hostOS, hostArch, func(int) ([]byte, error) {
		return []byte(fmt.Sprintf(`{"hub_endpoint_schema":1,"protocol":%q,"version":%q,"launch_flags":["api-log"]}`, diskProtocol, diskVersion)), nil
	}, func(int) ([]byte, error) {
		started := "2026-01-01T00:00:00Z"
		if restarted {
			started = "2026-01-02T00:00:00Z"
		}
		return []byte(fmt.Sprintf(`{"version":%q,"mobile_api_version":1,"hub_addr":"127.0.0.1:9180","started_at":%q}`, runningVersion, started)), nil
	})
	base := fr.runFn
	fr.runFn = func(ctx context.Context, argv []string, stdin io.Reader) ([]byte, error) {
		switch classifyRemote(argv) {
		case opBinaryInstall:
			diskVersion, diskProtocol = "29e22a5", appwire.ProtocolVersion
		case opSystemdRestart:
			restarted = true
			runningVersion = "29e22a5"
		case opLaunchdKick:
			restarted = true
			runningVersion = "29e22a5"
			selected.mutated = true
			return nil, nil
		}
		return base(ctx, argv, stdin)
	}
	attempts := 0
	fr.startFn = func(ctx context.Context, argv []string, stderr io.Writer) (Stdio, error) {
		attempts++
		if attempts == 1 {
			return initializeReplyBridge(func(request appwire.Request) appwire.Message {
				return appwire.ErrorMessage(request.ID, legacyIncompatibleRefusal("evener-appwire-v5"))
			}), nil
		}
		return goodStartFn(t)(ctx, argv, stderr)
	}
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
	m := newTestManager(t, testRegistry(t, host), fr, Options{
		controllerVersionOverride: "e19745c",
		BuildBinary:               writeStageBinary,
		OwnExecutable:             true,
		CheckChannelTip:           func(context.Context, string) (string, error) { return tip, nil },
		sleep:                     func(context.Context, time.Duration) error { return nil },
	})
	testDeployRecorder(t, m)
	testRestartRecorder(t, m)

	ch, err := m.Ensure(t.Context(), "alpha")
	if err != nil || ch == nil {
		t.Fatalf("Ensure: channel=%v err=%v (the moved tip the installer fetched must be the expected serving build)", ch, err)
	}
	if !restarted || attempts != 2 {
		t.Fatalf("restarted=%t attempts=%d, want one upgrade restart and a post-restart attach", restarted, attempts)
	}
}

// When the remote installer writes a published snapshot commit but the
// controller's channel-metadata lookup temporarily fails, Ensure must report a
// retryable deploy error rather than terminal ErrVersionMismatch, and the next
// Connect must verify the already-installed recorded target read-only without
// re-running the installer or wedging on retained-write recovery.
func TestEnsureUpgradeRecoversAfterTransientChannelTipLookupFailure(t *testing.T) {
	tip := snapshotController(t, "e19745c")
	kernel, _ := crossPlatformUname(t)
	hostOS, hostArch := "darwin", "arm64"
	if kernel == "Linux" {
		hostOS, hostArch = "linux", "amd64"
	}
	diskVersion, diskProtocol := "old-build", "evener-appwire-v5"
	runningVersion := "old-build"
	installs, restarted := 0, false
	fr, selected := deployRunnerForFixture(t, hostOS, hostArch, func(int) ([]byte, error) {
		return []byte(fmt.Sprintf(`{"hub_endpoint_schema":1,"protocol":%q,"version":%q,"launch_flags":["api-log"]}`, diskProtocol, diskVersion)), nil
	}, func(int) ([]byte, error) {
		started := "2026-01-01T00:00:00Z"
		if restarted {
			started = "2026-01-02T00:00:00Z"
		}
		return []byte(fmt.Sprintf(`{"version":%q,"mobile_api_version":1,"hub_addr":"127.0.0.1:9180","started_at":%q}`, runningVersion, started)), nil
	})
	base := fr.runFn
	fr.runFn = func(ctx context.Context, argv []string, stdin io.Reader) ([]byte, error) {
		switch classifyRemote(argv) {
		case opBinaryInstall:
			installs++
			diskVersion, diskProtocol = "29e22a5", appwire.ProtocolVersion
		case opSystemdRestart:
			restarted = true
			runningVersion = "29e22a5"
		case opLaunchdKick:
			restarted = true
			runningVersion = "29e22a5"
			selected.mutated = true
			return nil, nil
		}
		return base(ctx, argv, stdin)
	}
	fr.startFn = func(ctx context.Context, argv []string, stderr io.Writer) (Stdio, error) {
		if !restarted {
			return initializeReplyBridge(func(request appwire.Request) appwire.Message {
				return appwire.ErrorMessage(request.ID, legacyIncompatibleRefusal("evener-appwire-v5"))
			}), nil
		}
		return goodStartFn(t)(ctx, argv, stderr)
	}
	tipAvailable := false
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
	m := newTestManager(t, testRegistry(t, host), fr, Options{
		controllerVersionOverride: "e19745c",
		BuildBinary:               writeStageBinary,
		OwnExecutable:             true,
		CheckChannelTip: func(context.Context, string) (string, error) {
			if !tipAvailable {
				return "", errors.New("metadata lookup timed out")
			}
			return tip, nil
		},
		sleep: func(context.Context, time.Duration) error { return nil },
	})
	testDeployRecorder(t, m)
	testRestartRecorder(t, m)

	ch, err := m.Ensure(t.Context(), "alpha")
	if ch != nil || !errors.Is(err, ErrDeploy) || errors.Is(err, ErrVersionMismatch) || isTerminal(err) {
		t.Fatalf("first Ensure = (ch=%v, err=%v, terminal=%v), want retryable ErrDeploy (not terminal ErrVersionMismatch)", ch, err, isTerminal(err))
	}
	if installs != 1 || restarted {
		t.Fatalf("after failed metadata lookup: installs=%d restarted=%t, want 1 and false", installs, restarted)
	}

	tipAvailable = true
	ch, err = m.Ensure(t.Context(), "alpha")
	if err != nil || ch == nil {
		t.Fatalf("retry Ensure after metadata recovery: ch=%v err=%v, want recovery and attach", ch, err)
	}
	if installs != 1 {
		t.Fatalf("installs after recovery = %d, want 1 (must verify installed target read-only without re-writing)", installs)
	}
	if !restarted {
		t.Fatal("retry Ensure did not restart the remote hub into the verified installed build")
	}
}
