package sshconn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/internal/hubendpoint"
)

func TestDetachedStartCommand(t *testing.T) {
	got := detachedStartCommand([]string{"/opt/evener/bin/evener", "hub", "--config", "/etc/evener/hub.toml", "--addr", "127.0.0.1:9180"})
	want := "nohup /opt/evener/bin/evener hub --config /etc/evener/hub.toml --addr 127.0.0.1:9180 </dev/null >/dev/null 2>&1 &"
	if got != want {
		t.Fatalf("detachedStartCommand = %q, want %q", got, want)
	}
}

func TestValidateExecutableWrapsErrPendingLaunchDrift(t *testing.T) {
	pending := pendingRestartState{command: "nohup evener hub", expectedVersion: "target"}
	err := pending.validateExecutable("m5max", Preflight{LaunchCheckKnown: true, Version: "drifted"})
	if !errors.Is(err, ErrPendingLaunchDrift) {
		t.Fatalf("validateExecutable err = %v, want errors.Is(ErrPendingLaunchDrift)", err)
	}
	if !errors.Is(err, ErrVersionMismatch) {
		t.Fatalf("validateExecutable err = %v, want errors.Is(ErrVersionMismatch)", err)
	}
	if err := pending.validateExecutable("m5max", Preflight{LaunchCheckKnown: true, Version: "target"}); err != nil {
		t.Fatalf("validateExecutable(matching executable) = %v, want nil", err)
	}
}

func TestExpectedServedBuildPinsOnlyTheControllersBuild(t *testing.T) {
	origChannel, origSHA := buildinfo.Channel, buildinfo.GitSHA
	t.Cleanup(func() { buildinfo.Channel, buildinfo.GitSHA = origChannel, origSHA })
	buildinfo.Channel, buildinfo.GitSHA = "snapshot", "controllersha"

	for _, tc := range []struct {
		name        string
		facts       Preflight
		wantVersion string
		wantGitSHA  string
	}{
		{"the controller's build", Preflight{LaunchCheckKnown: true, Version: "newsha"}, "newsha", "controllersha"},
		{"the host's own build", Preflight{LaunchCheckKnown: true, Version: "oldsha"}, "oldsha", ""},
		{"an unreadable contract", Preflight{}, "newsha", "controllersha"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotVersion, gotSHA := expectedServedBuild(tc.facts, "newsha")
			if gotVersion != tc.wantVersion || gotSHA != tc.wantGitSHA {
				t.Fatalf("expectedServedBuild = (%q, %q), want (%q, %q)", gotVersion, gotSHA, tc.wantVersion, tc.wantGitSHA)
			}
		})
	}
}

func TestEnsureVersionMatchesAttachesWithoutDeploy(t *testing.T) {
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
	fr := &fakeRunner{runFn: cannedRun(nil), startFn: goodStartFn(t)}
	m := newTestManager(t, testRegistry(t, host), fr, Options{
		controllerVersionOverride: "dev",
		BuildBinary:               writeStageBinary,
	})
	ch, err := m.Ensure(t.Context(), "alpha")
	if err != nil || ch == nil {
		t.Fatalf("Ensure = (%v, %v), want live channel", ch, err)
	}
	defer func() { _ = ch.Close() }()
	requireNoRemoteOps(t, fr, "matching running hub", opBinaryInstall, opRelaunch)
}

func TestEnsureUnsupportedTargetDoesNotDeploy(t *testing.T) {
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example"}
	fr := &fakeRunner{runFn: cannedRun(map[remoteOp][]byte{opUnameKernel: []byte("FreeBSD\n")}), startFn: goodStartFn(t)}
	m := newTestManager(t, testRegistry(t, host), fr, Options{BuildBinary: writeStageBinary})
	if _, err := m.Ensure(t.Context(), "alpha"); !errors.Is(err, ErrUnsupportedHost) {
		t.Fatalf("Ensure err = %v, want ErrUnsupportedHost", err)
	}
	requireNoRemoteOps(t, fr, "unsupported target", opBinaryInstall, opRelaunch)
}

func TestEnsureAttachesToAnotherBuildWhenProtocolMatches(t *testing.T) {
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
	fr := &fakeRunner{
		runFn: cannedRun(map[remoteOp][]byte{
			opLaunchCheck: launchContract("other-build"),
		}),
		startFn: goodStartFn(t),
	}
	modelEndpoint(t, fr, "other-build", "")
	m := newTestManager(t, testRegistry(t, host), fr, Options{
		controllerVersionOverride: "controller-build",
		BuildBinary:               writeStageBinary,
	})
	ch, err := m.Ensure(t.Context(), "alpha")
	if err != nil || ch == nil {
		t.Fatalf("Ensure = (%v, %v), want attached channel", ch, err)
	}
	defer func() { _ = ch.Close() }()
	requireNoRemoteOps(t, fr, "compatible different build", opBinaryInstall, opRelaunch)
}

func TestStartStoppedHubEndpointOnly(t *testing.T) {
	t.Run("starts stopped hub via configured evener_path and waits for endpoint running", func(t *testing.T) {
		host := hostreg.Host{
			Name:       "alpha",
			SSH:        "alpha.example",
			EvenerPath: "/opt/evener/bin/evener",
			ConfigPath: "/srv/hub.toml",
			Addr:       "127.0.0.1:9191",
		}
		var startCmd string
		fr := &fakeRunner{runFn: cannedRun(nil), startFn: goodStartFn(t)}
		ep := modelEndpoint(t, fr, "v1.0.0", "")
		ep.stopped = true
		base := fr.runFn
		fr.runFn = func(ctx context.Context, argv []string, stdin io.Reader) ([]byte, error) {
			if classifyRemote(argv) == opRelaunch {
				startCmd = sshRemoteCommand(argv)
			}
			return base(ctx, argv, stdin)
		}
		m := newTestManager(t, testRegistry(t, host), fr, Options{
			sleep: func(context.Context, time.Duration) error { return nil },
		})
		facts := endpointTestFacts()
		facts.Version = "v1.0.0"

		got, fresh, err := m.startStoppedHub(t.Context(), host, facts, "v1.0.0", "", nil, false)
		if err != nil {
			t.Fatalf("startStoppedHub: %v", err)
		}
		if got.version != "v1.0.0" || !fresh || ep.starts != 1 {
			t.Fatalf("got=%+v fresh=%t starts=%d, want v1.0.0 fresh=true and 1 start", got, fresh, ep.starts)
		}
		wantCmd := detachedStartCommand([]string{"/opt/evener/bin/evener", "hub", "--config", "/srv/hub.toml", "--addr", "127.0.0.1:9191"})
		if startCmd != wantCmd {
			t.Fatalf("start command = %q, want %q", startCmd, wantCmd)
		}
		if m.pendingRestart(host.Name).active() {
			t.Fatalf("pending restart remained active after verified start: %+v", m.pendingRestart(host.Name))
		}
		requireNoRemoteOps(t, fr, "endpoint-only start", opProcessFiles, opProcessArgv, opProcessCmdline, opProcessKill, opSystemdUnits, opSystemdStart, opSystemdRestart, opLaunchdList, opLaunchdKick)
	})

	t.Run("running hub without in-place restart refuses with ErrEndpointMigration and ErrRestart without killing", func(t *testing.T) {
		host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
		fr := &fakeRunner{runFn: cannedRun(nil)}
		ep := modelEndpoint(t, fr, "old-build", "")
		ep.stopped = false
		m := newTestManager(t, testRegistry(t, host), fr, Options{
			sleep: func(context.Context, time.Duration) error { return nil },
		})
		_, _, err := m.startStoppedHub(t.Context(), host, endpointTestFacts(), "new-build", "", nil, false)
		if !errors.Is(err, ErrEndpointMigration) || !errors.Is(err, ErrRestart) || !isTerminal(err) {
			t.Fatalf("startStoppedHub(running) err = %v, want terminal ErrEndpointMigration + ErrRestart", err)
		}
		if ep.starts != 0 {
			t.Fatalf("starts = %d, want 0", ep.starts)
		}
		requireNoRemoteOps(t, fr, "running hub refusal", opRelaunch, opProcessKill, opSystemdRestart, opLaunchdKick)
	})

	t.Run("pre-endpoint binary refuses with ErrEndpointMigration without starting", func(t *testing.T) {
		host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
		fr := &fakeRunner{runFn: cannedRun(nil)}
		m := newTestManager(t, testRegistry(t, host), fr, Options{})
		facts := endpointTestFacts()
		facts.HubEndpointSchema = 0
		_, _, err := m.startStoppedHub(t.Context(), host, facts, "dev", "", nil, true)
		if !errors.Is(err, ErrEndpointMigration) {
			t.Fatalf("startStoppedHub(pre-endpoint) err = %v, want ErrEndpointMigration", err)
		}
		requireNoRemoteOps(t, fr, "pre-endpoint refusal", opRelaunch)
	})

	t.Run("invalid host.Addr refuses with ErrHostAddr before starting", func(t *testing.T) {
		host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener", Addr: "not-a-host-port"}
		fr := &fakeRunner{runFn: cannedRun(nil)}
		ep := modelEndpoint(t, fr, "dev", "")
		ep.stopped = true
		m := newTestManager(t, testRegistry(t, host), fr, Options{})
		_, _, err := m.startStoppedHub(t.Context(), host, endpointTestFacts(), "dev", "", nil, true)
		if !errors.Is(err, ErrHostAddr) || ep.starts != 0 {
			t.Fatalf("startStoppedHub(bad addr) = (err=%v, starts=%d), want ErrHostAddr and 0 starts", err, ep.starts)
		}
	})

	t.Run("timeout waiting for started hub returns ErrRestart and retains pending start", func(t *testing.T) {
		host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
		fr := &fakeRunner{runFn: func(_ context.Context, argv []string, _ io.Reader) ([]byte, error) {
			switch classifyRemote(argv) {
			case opHubEndpoint:
				report := remoteEndpointFixture("/home/dev/.config/evener/hub.toml", "127.0.0.1:9180", "boot-1")
				report.State = "stopped"
				report.Running = nil
				return []byte(mustEndpointJSON(t, report)), nil
			case opRelaunch:
				return nil, nil
			default:
				return nil, fmt.Errorf("unexpected remote command: %v", argv)
			}
		}}
		m := newTestManager(t, testRegistry(t, host), fr, Options{
			sleep: func(context.Context, time.Duration) error { return nil },
		})
		_, _, err := m.startStoppedHub(t.Context(), host, endpointTestFacts(), "v1.0.0", "", nil, true)
		if !errors.Is(err, ErrRestart) {
			t.Fatalf("startStoppedHub(timeout) err = %v, want ErrRestart", err)
		}
		if pending := m.pendingRestart(host.Name); !pending.active() || !pending.start {
			t.Fatalf("pending after start timeout = %+v, want active start intent", pending)
		}
	})

	t.Run("pending start settles cleanly when hub already came up", func(t *testing.T) {
		host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
		fr := &fakeRunner{runFn: cannedRun(nil)}
		ep := modelEndpoint(t, fr, "v1.0.0", "")
		ep.stopped = false
		m := newTestManager(t, testRegistry(t, host), fr, Options{})
		m.setPendingStart(host.Name, detachedStartCommand([]string{host.EvenerPath, "hub"}), "v1.0.0", "", nil)
		got, fresh, err := m.startStoppedHub(t.Context(), host, endpointTestFacts(), "v1.0.0", "", nil, false)
		if err != nil || !fresh || got.version != "v1.0.0" || ep.starts != 0 || m.pendingRestart(host.Name).active() {
			t.Fatalf("settle pending start = (%+v, fresh=%t, err=%v, starts=%d, pending=%+v)", got, fresh, err, ep.starts, m.pendingRestart(host.Name))
		}
	})
}

// TestEnsureRefusesPreEndpointAndRunningIncompatibleBeforeDeploy proves that
// automatic Connect deploy checks endpoint capability and running-hub
// replaceability BEFORE building or writing any binary:
//   - an existing pre-endpoint hub (running or stopped) returns
//     ErrEndpointMigration with zero writes;
//   - an endpoint-capable hub already running an incompatible protocol returns
//     ErrEndpointMigration with zero writes;
//   - fresh installs (ExecutableMissing) and stopped endpoint-capable hubs
//     continue to upgrade and start cleanly.
func TestEnsureRefusesPreEndpointAndRunningIncompatibleBeforeDeploy(t *testing.T) {
	const targetPath = "/opt/evener/bin/evener"
	writeStage := func(_ context.Context, _, _, out string) error {
		return os.WriteFile(out, []byte("controller-binary"), 0o700)
	}

	for _, tc := range []struct {
		name             string
		missing          bool
		diskSchema       int
		diskProtocol     string
		diskVersion      string
		endpointState    string
		liveIncompatible bool
		wantErr          error
		wantWrites       int
		wantStarts       int
	}{
		{
			name:             "pre-endpoint running hub refuses before writing",
			diskSchema:       0,
			diskProtocol:     "evener-appwire-v5",
			diskVersion:      "v0.3.6",
			endpointState:    "running",
			liveIncompatible: true,
			wantErr:          ErrEndpointMigration,
			wantWrites:       0,
			wantStarts:       0,
		},
		{
			name:          "pre-endpoint stopped hub refuses before writing",
			diskSchema:    0,
			diskProtocol:  "evener-appwire-v5",
			diskVersion:   "v0.3.6",
			endpointState: "stopped",
			wantErr:       ErrEndpointMigration,
			wantWrites:    0,
			wantStarts:    0,
		},
		{
			name:             "endpoint-capable running incompatible hub refuses before writing",
			diskSchema:       1,
			diskProtocol:     "evener-appwire-v5",
			diskVersion:      "v0.3.10",
			endpointState:    "running",
			liveIncompatible: true,
			wantErr:          ErrEndpointMigration,
			wantWrites:       0,
			wantStarts:       0,
		},
		{
			name:          "fresh install deploys and starts cleanly",
			missing:       true,
			endpointState: "stopped",
			wantErr:       nil,
			wantWrites:    1,
			wantStarts:    1,
		},
		{
			name:          "stopped endpoint-capable older-protocol hub upgrades and starts cleanly",
			diskSchema:    1,
			diskProtocol:  "evener-appwire-v5",
			diskVersion:   "v0.3.10",
			endpointState: "stopped",
			wantErr:       nil,
			wantWrites:    1,
			wantStarts:    1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: targetPath}
			missing := tc.missing
			diskSchema := tc.diskSchema
			diskProtocol := tc.diskProtocol
			diskVersion := tc.diskVersion
			state := tc.endpointState
			runningVersion := tc.diskVersion
			var builds, writes, starts, records int

			fr := &fakeRunner{
				runFn: func(_ context.Context, argv []string, _ io.Reader) ([]byte, error) {
					switch classifyRemote(argv) {
					case opUnameKernel:
						return []byte("Linux\n"), nil
					case opUnameArch:
						return []byte("x86_64\n"), nil
					case opUserID:
						return []byte("1000\n"), nil
					case opEnvironment:
						return []byte("HOME=/home/dev\nXDG_STATE_HOME=\nXDG_CONFIG_HOME=\n"), nil
					case opResolveExec:
						return []byte(targetPath + "\n"), nil
					case opPresenceProbe, opRunnableProbe:
						if missing {
							return nil, exitStatus(t, 1)
						}
						return nil, nil
					case opLaunchCheck:
						if missing {
							return nil, exitStatus(t, 127)
						}
						return []byte(fmt.Sprintf(`{"hub_endpoint_schema":%d,"protocol":%q,"version":%q,"launch_flags":["api-log"]}`, diskSchema, diskProtocol, diskVersion)), nil
					case opHubEndpoint:
						report := remoteEndpointFixture("/home/dev/.config/evener/hub.toml", "127.0.0.1:9180", "boot-1")
						report.State = state
						if state == "stopped" {
							report.Running = nil
						} else {
							report.Running.Version = runningVersion
							report.Running.StartedAt = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
						}
						return []byte(mustEndpointJSON(t, report)), nil
					case opBinaryInstall:
						writes++
						missing = false
						diskSchema = 1
						diskProtocol = appwire.ProtocolVersion
						diskVersion = "controller-build"
						return nil, nil
					case opRelaunch:
						starts++
						state = "running"
						runningVersion = diskVersion
						return nil, nil
					default:
						return nil, nil
					}
				},
				startFn: func(context.Context, []string, io.Writer) (Stdio, error) {
					if state != "running" {
						return nil, errors.New("no listener")
					}
					if tc.liveIncompatible && runningVersion != "controller-build" {
						return initializeReplyBridge(func(request appwire.Request) appwire.Message {
							return appwire.ErrorMessage(request.ID, legacyIncompatibleRefusal("evener-appwire-v5"))
						}), nil
					}
					return newFakeBridge(appwire.ProtocolVersion).stdio, nil
				},
			}
			m := newTestManager(t, testRegistry(t, host), fr, Options{
				controllerVersionOverride: "controller-build",
				BuildBinary: func(ctx context.Context, goos, goarch, out string) error {
					builds++
					return writeStage(ctx, goos, goarch, out)
				},
				sleep: func(context.Context, time.Duration) error { return nil },
			})
			m.SetEnsureDeployHook(func(hostreg.Host) (func(error), error) {
				records++
				return func(error) {}, nil
			})
			m.SetEnsureRestartHook(func(hostreg.Host) (func(error), error) {
				records++
				return func(error) {}, nil
			})

			ch, err := m.Ensure(t.Context(), host.Name)
			if tc.wantErr != nil {
				if ch != nil || !errors.Is(err, tc.wantErr) {
					t.Fatalf("Ensure = (%v, %v), want error %v", ch, err, tc.wantErr)
				}
				if builds != 0 || writes != 0 || starts != 0 || records != 0 {
					t.Fatalf("side effects before refusal: builds=%d writes=%d starts=%d records=%d, want all 0", builds, writes, starts, records)
				}
				return
			}
			if err != nil || ch == nil {
				t.Fatalf("Ensure = (%v, %v), want attached channel", ch, err)
			}
			if writes != tc.wantWrites || starts != tc.wantStarts {
				t.Fatalf("writes=%d starts=%d, want %d/%d", writes, starts, tc.wantWrites, tc.wantStarts)
			}
		})
	}
}

func TestReconnectNeverStartsAStoppedHub(t *testing.T) {
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
	fr := &fakeRunner{
		runFn: cannedRun(nil),
		startFn: func(context.Context, []string, io.Writer) (Stdio, error) {
			return nil, errors.New("bridge has no listener")
		},
	}
	ep := modelEndpoint(t, fr, "dev", "")
	ep.stopped = true
	m := newTestManager(t, testRegistry(t, host), fr, Options{})
	if _, err := m.ensureOnce(t.Context(), host, false); err == nil {
		t.Fatal("reconnect against stopped hub succeeded, want error")
	}
	if ep.starts != 0 {
		t.Fatalf("reconnect started stopped hub %d times, want 0", ep.starts)
	}
}

func TestEnsureDeploysStoppedOlderProtocolAndStarts(t *testing.T) {
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
	installed, started := false, false
	fr, ep := deployRunnerForFixture(t, "linux", "amd64",
		func(int) ([]byte, error) {
			if !installed {
				return []byte(`{"hub_endpoint_schema":1,"protocol":"evener-appwire-v4","version":"oldsha","launch_flags":["api-log"]}`), nil
			}
			return launchContract("newsha"), nil
		},
		func(int) ([]byte, error) {
			if !started {
				return nil, errors.New("stopped")
			}
			return []byte(`{"version":"newsha","mobile_api_version":1,"hub_addr":"127.0.0.1:9180","started_at":"2026-01-02T00:00:00Z"}`), nil
		},
	)
	ep.stopped = true
	base := fr.runFn
	fr.runFn = func(ctx context.Context, argv []string, stdin io.Reader) ([]byte, error) {
		switch classifyRemote(argv) {
		case opBinaryInstall:
			installed = true
		case opRelaunch:
			started = true
		}
		return base(ctx, argv, stdin)
	}
	m := newTestManager(t, testRegistry(t, host), fr, Options{
		controllerVersionOverride: "newsha",
		BuildBinary:               writeStageBinary,
		sleep:                     func(context.Context, time.Duration) error { return nil },
	})
	testDeployRecorder(t, m)
	testRestartRecorder(t, m)

	ch, err := m.Ensure(t.Context(), "alpha")
	if err != nil || ch == nil {
		t.Fatalf("Ensure stopped older-protocol host = (%v, %v), want live channel", ch, err)
	}
	defer func() { _ = ch.Close() }()
	if !installed || ep.starts != 1 {
		t.Fatalf("installed=%t starts=%d, want true and 1", installed, ep.starts)
	}
}

func TestChannelArgvAndBootstrapShareHostAddrResolution(t *testing.T) {
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example", ConfigPath: "/etc/evener/hub.toml", Addr: "127.0.0.1:9191"}
	opts := Options{HubListenAddr: "127.0.0.1:9999"}
	if got := explicitHostAddr(opts, host); got != "127.0.0.1:9191" {
		t.Fatalf("explicitHostAddr(host.Addr set) = %q, want 127.0.0.1:9191", got)
	}
	hostNoAddr := host
	hostNoAddr.Addr = ""
	if got := explicitHostAddr(opts, hostNoAddr); got != "127.0.0.1:9999" {
		t.Fatalf("explicitHostAddr(fallback) = %q, want 127.0.0.1:9999", got)
	}
	boot := hubBootstrapArgv(opts, host, "/opt/evener")
	if strings.Join(boot, " ") != "/opt/evener hub --config /etc/evener/hub.toml --addr 127.0.0.1:9191" {
		t.Fatalf("hubBootstrapArgv = %q", strings.Join(boot, " "))
	}
	if strings.Contains(strings.Join(channelArgv(opts, host), " "), "--addr") {
		t.Fatalf("channelArgv carried --addr: %v", channelArgv(opts, host))
	}
}

func TestPendingStartNotSettledForWrongSnapshotCommit(t *testing.T) {
	savedChannel, savedSHA := buildinfo.Channel, buildinfo.GitSHA
	t.Cleanup(func() { buildinfo.Channel, buildinfo.GitSHA = savedChannel, savedSHA })
	buildinfo.Channel, buildinfo.GitSHA = "snapshot", "wantedsha"

	pending := pendingRestartState{
		start:           true,
		command:         "nohup /opt/evener hub </dev/null >/dev/null 2>&1 &",
		expectedVersion: "snapshot",
		expectedGitSHA:  "wantedsha",
	}
	facts := endpointTestFacts()
	if pending.completedBy(hubIdentity{version: "snapshot", gitSHA: "othersha", startedAt: time.Now()}, facts) {
		t.Fatal("pending start settled on mismatched snapshot SHA")
	}
	if !pending.completedBy(hubIdentity{version: "snapshot", gitSHA: "wantedsha", startedAt: time.Now()}, facts) {
		t.Fatal("pending start did not settle on matching snapshot SHA")
	}
}

func TestCanPushTargetHonorsFixedArtifactTarget(t *testing.T) {
	host := hostreg.Host{Name: "m5max", SSH: "m5max.example"}
	buildCalled := false
	installerCalled := false
	fr := &fakeRunner{runFn: func(_ context.Context, argv []string, _ io.Reader) ([]byte, error) {
		cmd := strings.Join(argv, " ")
		remote := argv[len(argv)-1]
		switch {
		case strings.Contains(cmd, "install") || strings.Contains(cmd, "sh -s"):
			installerCalled = true
			return nil, fmt.Errorf("unexpected installer fallback: %s", cmd)
		case strings.Contains(remote, "command -v evener"):
			return []byte("/Users/jesse/.local/bin/evener\n"), nil
		case strings.Contains(remote, "evener_resolve"):
			return []byte("/Users/jesse/.local/bin/evener\n"), nil
		case strings.Contains(cmd, "launch-check"):
			return []byte(`{"hub_endpoint_schema":1,"protocol":"` + appwire.ProtocolVersion + `","version":"oldsha","launch_flags":["api-log"]}`), nil
		default:
			return nil, fmt.Errorf("unexpected remote command: %s", cmd)
		}
	}}
	artifactOS, artifactArch := "linux", "amd64"
	m := newTestManager(t, testRegistry(t, host), fr, Options{
		BuildBinary: func(_ context.Context, goos, goarch, _ string) error {
			buildCalled = true
			return fmt.Errorf("%w: artifact targets %s/%s, host needs %s/%s", ErrDeployArtifactUnusable, artifactOS, artifactArch, goos, goarch)
		},
		DeployArtifactTarget: func() (string, string) {
			return artifactOS, artifactArch
		},
	})
	if !m.CanPushTarget(Preflight{OS: "linux", Arch: "amd64"}) {
		t.Fatal("CanPushTarget(matching fixed target) = false, want true")
	}
	if m.CanPushTarget(Preflight{OS: "darwin", Arch: "arm64"}) {
		t.Fatal("CanPushTarget(mismatched fixed target) = true, want false")
	}
	if !m.WillPush(Preflight{OS: "darwin", Arch: "arm64"}) {
		t.Fatal("WillPush(mismatched explicit -deploy-binary) = false, want true")
	}
	if m.PushesOwnExecutable() {
		t.Fatal("PushesOwnExecutable = true for explicit -deploy-binary, want false")
	}
	if !m.HasExplicitDeploySource() {
		t.Fatal("HasExplicitDeploySource = false for explicit -deploy-binary, want true")
	}
	_, err := m.deployWithSpec(context.Background(), host, Preflight{Host: host.Name, OS: "darwin", Arch: "arm64", Home: "/Users/jesse"}, nil, nil, DeployTargetSpec{})
	if !errors.Is(err, ErrDeployArtifactUnusable) {
		t.Fatalf("deployWithSpec(mismatched explicit binary) = %v, want ErrDeployArtifactUnusable", err)
	}
	if !buildCalled || installerCalled {
		t.Fatalf("buildCalled=%t installerCalled=%t, want true and false", buildCalled, installerCalled)
	}
	artifactOS, artifactArch = "darwin", "arm64"
	if !m.CanPushTarget(Preflight{OS: "darwin", Arch: "arm64"}) {
		t.Fatal("CanPushTarget(after replacement) = false, want true")
	}
	if m.CanPushTarget(Preflight{OS: "linux", Arch: "amd64"}) {
		t.Fatal("CanPushTarget(old target after replacement) = true, want false")
	}
}

type fakeExitCodeError int

func (e fakeExitCodeError) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e fakeExitCodeError) ExitCode() int { return int(e) }

func TestResolveRemotePathClassifiesMissingExitDistinctFromOtherErrors(t *testing.T) {
	host := hostreg.Host{Name: "m5max", SSH: "jesse@m5max.example"}
	for _, tc := range []struct {
		name        string
		out         []byte
		err         error
		wantMissing bool
	}{
		{name: "missing exit 42 with empty stdout", err: fakeExitCodeError(resolvePathMissingExitCode), wantMissing: true},
		{name: "missing exit 42 wrapped in RunError", err: &RunError{Err: fakeExitCodeError(resolvePathMissingExitCode)}, wantMissing: true},
		{name: "exit 42 with unexpected stdout", out: []byte("noise\n"), err: fakeExitCodeError(resolvePathMissingExitCode), wantMissing: false},
		{name: "symlink cycle exit 1", err: fakeExitCodeError(1), wantMissing: false},
		{name: "ssh transport exit 255", err: fakeExitCodeError(255), wantMissing: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fr := &fakeRunner{runFn: func(_ context.Context, _ []string, _ io.Reader) ([]byte, error) {
				return tc.out, tc.err
			}}
			m := newTestManager(t, testRegistry(t, host), fr, Options{})
			_, err := m.resolveRemotePath(context.Background(), host, "/opt/missing/evener")
			if errors.Is(err, ErrRemotePathMissing) != tc.wantMissing {
				t.Fatalf("resolveRemotePath err = %v, want ErrRemotePathMissing=%v", err, tc.wantMissing)
			}
		})
	}
}

func TestIdentityFromReport(t *testing.T) {
	if _, ok := identityFromReport(hubendpoint.Report{State: "stopped"}); ok {
		t.Fatal("stopped report yielded running identity")
	}
	started := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	id, ok := identityFromReport(hubendpoint.Report{
		State:   "running",
		Running: &hubendpoint.Record{Version: "v1.2.3", BackendGitSHA: "abc1234", StartedAt: started},
	})
	if !ok || id.version != "v1.2.3" || id.gitSHA != "abc1234" || !id.startedAt.Equal(started) {
		t.Fatalf("identityFromReport = (%+v, %t), want v1.2.3/abc1234", id, ok)
	}
}

func TestStartStoppedHubStartingStateWaitsAndRetriesWithoutDuplicateSpawn(t *testing.T) {
	const wantVersion = "v1.2.3"
	startedAt := time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)

	t.Run("starting state returns retryable ErrRestart without spawning second hub and settles once running", func(t *testing.T) {
		host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
		var (
			mu                sync.Mutex
			state             = "stopped"
			launches          int
			startingRemaining int
		)
		fr := deployRunner(t, func(int) ([]byte, error) {
			return launchContract(wantVersion), nil
		}, nil)
		baseRun := fr.runFn
		fr.runFn = func(ctx context.Context, argv []string, stdin io.Reader) ([]byte, error) {
			command := strings.Join(argv, " ")
			switch {
			case strings.Contains(command, " hub endpoint --json"):
				mu.Lock()
				cur := state
				if cur == "starting" && startingRemaining > 0 {
					startingRemaining--
					if startingRemaining == 0 {
						state = "running"
					}
				}
				mu.Unlock()
				report := remoteEndpointFixture("/home/dev/.config/evener/hub.toml", "127.0.0.1:9180", "boot-starting")
				switch cur {
				case "stopped":
					report.State, report.Running = "stopped", nil
				case "starting":
					report.State, report.Running = "starting", nil
				default:
					report.State = "running"
					report.Running.Version = wantVersion
					report.Running.BackendGitSHA = wantVersion
					report.Running.StartedAt = startedAt
				}
				return []byte(mustEndpointJSON(t, report)), nil
			case classifyRemote(argv) == opRelaunch:
				mu.Lock()
				launches++
				state = "starting"
				mu.Unlock()
				return nil, nil
			}
			return baseRun(ctx, argv, stdin)
		}
		m := newTestManager(t, testRegistry(t, host), fr, Options{
			controllerVersionOverride: wantVersion,
			sleep:                     func(context.Context, time.Duration) error { return nil },
		})
		recordConnectionOperations(t, m)

		// First explicit Connect launches the stopped hub; it remains in "starting"
		// past the wait window and leaves a pending start.
		ch, err := m.Ensure(t.Context(), host.Name)
		if ch != nil || !errors.Is(err, ErrRestart) || errors.Is(err, ErrEndpointMigration) || isTerminal(err) {
			t.Fatalf("first Ensure(slow start) = (%v, %v), want retryable ErrRestart", ch, err)
		}
		if launches != 1 || !m.pendingRestart(host.Name).active() {
			t.Fatalf("after first slow start: launches=%d pending=%+v, want 1 and active", launches, m.pendingRestart(host.Name))
		}

		// Second attempt while hub is STILL "starting": must NOT spawn a second hub,
		// must NOT return terminal ErrEndpointMigration, and must retain pending start.
		ch, err = m.Ensure(t.Context(), host.Name)
		if ch != nil || !errors.Is(err, ErrRestart) || errors.Is(err, ErrEndpointMigration) || isTerminal(err) {
			t.Fatalf("second Ensure(still starting) = (%v, %v), want retryable non-terminal ErrRestart", ch, err)
		}
		if launches != 1 || !m.pendingRestart(host.Name).active() {
			t.Fatalf("after still-starting retry: launches=%d pending=%+v, want 1 and active", launches, m.pendingRestart(host.Name))
		}

		// Third attempt: endpoint reports "starting" once then transitions to "running"
		// with the expected build. waitStartedHub must verify and settle cleanly.
		mu.Lock()
		startingRemaining = 2
		mu.Unlock()
		ch, err = m.Ensure(t.Context(), host.Name)
		if err != nil || ch == nil {
			t.Fatalf("third Ensure(starting -> running) = (%v, %v), want attached channel", ch, err)
		}
		t.Cleanup(func() { _ = ch.Close() })
		if launches != 1 || m.pendingRestart(host.Name).active() {
			t.Fatalf("after settlement: launches=%d pending=%+v, want 1 and cleared", launches, m.pendingRestart(host.Name))
		}
	})

	t.Run("StartReconnect supervisor retries through starting state without terminal EventFailed", func(t *testing.T) {
		host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
		var (
			mu              sync.Mutex
			state           = "stopped"
			launches        int
			startingPolls   int
			sawFailedEvent  bool
			attachedEventCh = make(chan struct{}, 1)
		)
		fr := deployRunner(t, func(int) ([]byte, error) {
			return launchContract(wantVersion), nil
		}, nil)
		baseRun := fr.runFn
		fr.runFn = func(ctx context.Context, argv []string, stdin io.Reader) ([]byte, error) {
			command := strings.Join(argv, " ")
			switch {
			case strings.Contains(command, " hub endpoint --json"):
				mu.Lock()
				cur := state
				if cur == "starting" {
					startingPolls++
					// Stay in "starting" past the first attempt's full wait window
					// so the supervisor actually retries across backoff, then flip to running.
					if startingPolls > restartHealthAttempts+5 {
						state = "running"
						cur = "running"
					}
				}
				mu.Unlock()
				report := remoteEndpointFixture("/home/dev/.config/evener/hub.toml", "127.0.0.1:9180", "boot-starting-sup")
				switch cur {
				case "stopped":
					report.State, report.Running = "stopped", nil
				case "starting":
					report.State, report.Running = "starting", nil
				default:
					report.State = "running"
					report.Running.Version = wantVersion
					report.Running.BackendGitSHA = wantVersion
					report.Running.StartedAt = startedAt
				}
				return []byte(mustEndpointJSON(t, report)), nil
			case classifyRemote(argv) == opRelaunch:
				mu.Lock()
				launches++
				state = "starting"
				mu.Unlock()
				return nil, nil
			}
			return baseRun(ctx, argv, stdin)
		}
		m := newTestManager(t, testRegistry(t, host), fr, Options{
			controllerVersionOverride: wantVersion,
			BackoffBase:               time.Millisecond,
			BackoffMax:                2 * time.Millisecond,
			sleep:                     func(context.Context, time.Duration) error { return nil },
			OnEvent: func(ev Event) {
				if ev.Kind == EventFailed {
					mu.Lock()
					sawFailedEvent = true
					mu.Unlock()
				}
				if ev.Kind == EventAttached {
					select {
					case attachedEventCh <- struct{}{}:
					default:
					}
				}
			},
		})
		recordConnectionOperations(t, m)

		m.StartReconnect(host.Name)
		select {
		case <-attachedEventCh:
		case <-time.After(5 * time.Second):
			mu.Lock()
			failed, gotLaunches, polls := sawFailedEvent, launches, startingPolls
			mu.Unlock()
			t.Fatalf("supervisor did not attach after starting->running transition (sawFailed=%t launches=%d startingPolls=%d)", failed, gotLaunches, polls)
		}
		mu.Lock()
		failed, gotLaunches := sawFailedEvent, launches
		mu.Unlock()
		if failed || gotLaunches != 1 || m.pendingRestart(host.Name).active() {
			t.Fatalf("supervisor result: sawFailed=%t launches=%d pending=%+v, want false/1/cleared", failed, gotLaunches, m.pendingRestart(host.Name))
		}
	})
}
