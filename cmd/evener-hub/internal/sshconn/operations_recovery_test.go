package sshconn

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostops"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/internal/hubendpoint"
)

func TestRefreshLaunchContractUpdatesAbsenceOnlyOnSuccessfulProbe(t *testing.T) {
	absent := exitStatus(t, 1)
	for _, missing := range []bool{false, true} {
		for _, probe := range []string{"valid", "malformed", "transport", "absent"} {
			t.Run(fmt.Sprintf("missing=%t/%s", missing, probe), func(t *testing.T) {
				host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
				fr := &fakeRunner{runFn: func(_ context.Context, argv []string, _ io.Reader) ([]byte, error) {
					command := strings.Join(argv, " ")
					if strings.Contains(command, "if test -e") {
						if probe == "absent" {
							return nil, absent
						}
						return nil, nil
					}
					if !strings.Contains(command, "launch-check") {
						t.Fatalf("unexpected command: %s", command)
					}
					switch probe {
					case "malformed":
						return []byte(`{`), nil
					case "absent":
						return nil, &RunError{Err: exitStatus(t, 127)}
					case "transport":
						return nil, errors.New("interrupted probe")
					default:
						return launchContract("dev"), nil
					}
				}}
				m := newTestManager(t, testRegistry(t, host), fr, Options{})
				facts, err := m.refreshLaunchContract(t.Context(), host, Preflight{ExecutableMissing: missing})
				if probe == "valid" {
					if err != nil || facts.ExecutableMissing || !facts.LaunchCheckKnown || facts.Version != "dev" {
						t.Fatalf("successful probe: facts=%+v err=%v", facts, err)
					}
				} else if err == nil || facts.ExecutableMissing != missing || facts.LaunchCheckKnown {
					t.Fatalf("failed probe changed absence/unknown facts: facts=%+v err=%v", facts, err)
				}
				if probe == "absent" && !errors.Is(err, ErrExecutableMissing) {
					t.Fatalf("missing executable lost its classification: %v", err)
				}
			})
		}
	}
}

func TestRecoverDeploymentForRestartRequiresOwnGateAndRegistration(t *testing.T) {
	for _, scenario := range []string{"no-hold", "other-holder", "stale-registration"} {
		t.Run(scenario, func(t *testing.T) {
			writes := 0
			fr := deployRunner(t, func(int) ([]byte, error) {
				if writes > 0 {
					return []byte(`{`), nil
				}
				return launchContract("dev"), nil
			}, nil)
			run := fr.runFn
			fr.runFn = func(ctx context.Context, argv []string, stdin io.Reader) ([]byte, error) {
				if strings.Contains(strings.Join(argv, " "), "cat >") {
					writes++
				}
				return run(ctx, argv, stdin)
			}
			host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
			registry := testRegistry(t, host)
			host, _ = registry.Get(host.Name)
			m := newTestManager(t, registry, fr, Options{controllerVersionOverride: "dev", BuildBinary: writeStageBinary})
			facts, err := m.preflight(t.Context(), host)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := m.DeployForOperation(t.Context(), registeredTestHost(t, m, host), facts, false, nil, nil); err == nil || writes != 1 {
				t.Fatalf("expected failed acknowledged deployment: writes=%d err=%v", writes, err)
			}
			holder := attachUnderGateCaller()
			if scenario != "no-hold" {
				release, err := m.TryAcquire(host.Name, holder)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
			}
			wantErr := hostops.ErrGateNotHeld
			if scenario == "other-holder" {
				holder.OperationID = "another-operation"
			}
			if scenario == "stale-registration" {
				host.Generation++
				wantErr = ErrHostNotFound
			}
			runs := len(fr.recordedRuns())
			result, err := m.RecoverDeploymentForRestart(t.Context(), host, holder, nil)
			if !errors.Is(err, wantErr) || result != nil || len(fr.recordedRuns()) != runs || !m.pendingRestart(host.Name).deployment {
				t.Fatalf("recovery crossed guard or lost intent: result=%+v err=%v commands=%d→%d", result, err, runs, len(fr.recordedRuns()))
			}
		})
	}
}

func TestOperationRestartReconcilesFreshDeploymentDrift(t *testing.T) {
	for _, restart := range []bool{false, true} {
		for _, acknowledged := range []bool{false, true} {
			for _, drift := range []string{"unchanged", "cached-different", "compatible-build", "protocol", "protocol-refusal", "startup-flag", "unreadable", "repair-write-failure", "repair-wrong-build", "guard-before-repair", "guard-after-repair"} {
				t.Run(fmt.Sprintf("restart=%t/acknowledged=%t/%s", restart, acknowledged, drift), func(t *testing.T) {
					const requested = "requested-build"
					disk, running, started := requested, "", "2026-01-01T00:00:00Z"
					if drift == "cached-different" {
						disk = "cached-build"
					}
					writes, restarts := 0, 0
					verificationFailed := false
					protocolRefused := false
					var badContract []byte
					fr := deployRunner(t, func(int) ([]byte, error) {
						if writes == 1 && acknowledged && !verificationFailed {
							// The write succeeded, but its verification did not. Even a
							// deploy-only request must retain its installation intent.
							verificationFailed = true
							return []byte(`{`), nil
						}
						if protocolRefused {
							return []byte("unsupported appwire protocol"), errors.New("launch-check refused")
						}
						if badContract != nil {
							return badContract, nil
						}
						return launchContract(disk), nil
					}, func(int) ([]byte, error) {
						if running == "" {
							return nil, errors.New("stopped")
						}
						return fmt.Appendf(nil, `{"version":%q,"mobile_api_version":1,"hub_addr":"127.0.0.1:9180","started_at":%q}`, running, started), nil
					})
					run := fr.runFn
					fr.runFn = func(ctx context.Context, argv []string, stdin io.Reader) ([]byte, error) {
						switch command := strings.Join(argv, " "); {
						case strings.Contains(command, "cat >"):
							writes++
							if (writes == 1 && !acknowledged) || (writes == 2 && drift == "repair-write-failure") {
								return nil, errors.New("interrupted write")
							}
							disk, badContract, protocolRefused = requested, nil, false
							if writes == 2 && drift == "repair-wrong-build" {
								disk = "incorrect-install"
							}
						case classifyRemote(argv) == opRelaunch:
							restarts++
							running, started = disk, "2026-01-02T00:00:00Z"
							return nil, nil
						}
						return run(ctx, argv, stdin)
					}
					host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
					m := newTestManager(t, testRegistry(t, host), fr, Options{
						controllerVersionOverride: requested, BuildBinary: writeStageBinary,
						sleep: func(context.Context, time.Duration) error { return nil },
					})
					host, _ = m.reg.Get(host.Name)
					recordConnectionOperations(t, m)
					facts, err := m.preflight(t.Context(), host)
					if err != nil {
						t.Fatal(err)
					}
					if _, _, err := m.DeployForOperation(t.Context(), registeredTestHost(t, m, host), facts, restart, nil, nil); err == nil {
						t.Fatal("initial deployment unexpectedly verified")
					}
					pending := m.pendingRestart(host.Name)
					if !pending.deployment || pending.restart != restart || pending.writeAcknowledged != acknowledged || writes != 1 || restarts != 0 {
						t.Fatalf("initial deployment: pending=%+v writes=%d restarts=%d", pending, writes, restarts)
					}
					disk = "drifted-build"
					wantWrites := 2
					switch drift {
					case "unchanged", "cached-different":
						disk = requested
						if acknowledged {
							wantWrites = 1
						}
					case "protocol":
						badContract = []byte(`{"hub_endpoint_schema":1,"protocol":"other-protocol","version":"drifted-build","launch_flags":["api-log"]}`)
					case "protocol-refusal":
						protocolRefused = true
					case "startup-flag":
						badContract = fmt.Appendf(nil, `{"hub_endpoint_schema":1,"protocol":%q,"version":"drifted-build","launch_flags":[]}`, appwire.ProtocolVersion)
					case "unreadable":
						badContract = []byte(`{`)
					}
					refusal := errors.New("operation entry changed")
					restored := false
					guard := func() error {
						if !restored && (drift == "guard-before-repair" || drift == "guard-after-repair" && writes == 2) {
							return refusal
						}
						return nil
					}
					version, err := m.RestartForOperation(t.Context(), registeredTestHost(t, m, host), facts, guard)
					if strings.HasPrefix(drift, "guard-") {
						after := m.pendingRestart(host.Name)
						wantWrites, wantAcknowledged := 1, acknowledged
						wantRestart := pending.restart
						if drift == "guard-after-repair" {
							wantWrites, wantAcknowledged = 2, true
							wantRestart = true
						}
						if !errors.Is(err, refusal) || writes != wantWrites || restarts != 0 || running != "" || !after.deployment || after.restart != wantRestart || after.start || after.writeAcknowledged != wantAcknowledged || after.expectedVersion != pending.expectedVersion || after.expectedGitSHA != pending.expectedGitSHA {
							t.Fatalf("guard changed owned intent or process: err=%v writes=%d restarts=%d pending=%+v", err, writes, restarts, after)
						}
						if drift == "guard-before-repair" && !reflect.DeepEqual(after, pending) {
							t.Fatalf("refused renewal changed pending effect: before=%+v after=%+v", pending, after)
						}
						m.opts.controllerVersionOverride = "later-controller"
						restored = true
						version, err = m.RestartForOperation(t.Context(), registeredTestHost(t, m, host), facts, nil)
					}
					if drift == "repair-write-failure" || drift == "repair-wrong-build" {
						wantErr := ErrDeploy
						if drift == "repair-wrong-build" {
							wantErr = ErrDeployUnstamped
						}
						pending = m.pendingRestart(host.Name)
						if !errors.Is(err, wantErr) || writes != 2 || restarts != 0 || running != "" || !pending.deployment || !pending.restart || pending.expectedVersion != requested || pending.writeAcknowledged != (drift == "repair-wrong-build") {
							t.Fatalf("failed repair lost intent or replaced predecessor: err=%v writes=%d restarts=%d running=%q pending=%+v", err, writes, restarts, running, pending)
						}
						version, err = m.RestartForOperation(t.Context(), registeredTestHost(t, m, host), facts, nil)
						wantWrites = 3
					}
					if err != nil || version != requested || writes != wantWrites || restarts != 1 || disk != requested || running != requested || m.pendingRestart(host.Name).active() {
						t.Fatalf("fresh recovery: err=%v version=%q writes=%d restarts=%d disk=%q running=%q pending=%+v", err, version, writes, restarts, disk, running, m.pendingRestart(host.Name))
					}
				})
			}
		}
	}
}

func TestOperationRestartReconcilesDeployment(t *testing.T) {
	for _, scenario := range []string{"stopped-deploy", "uncertain-write", "uncertain-deploy-only"} {
		t.Run(scenario, func(t *testing.T) {
			requestedOnDisk, requestedRunning := false, false
			started := "2026-01-01T00:00:00Z"
			writes, restarts := 0, 0
			interrupted := errors.New("transport interrupted")
			fr := deployRunner(t, func(int) ([]byte, error) {
				return launchContract("dev"), nil
			}, func(int) ([]byte, error) {
				if !requestedRunning {
					return nil, interrupted
				}
				return fmt.Appendf(nil, `{"version":"dev","mobile_api_version":1,"hub_addr":"127.0.0.1:9180","started_at":%q}`, started), nil
			})
			run := fr.runFn
			fr.runFn = func(ctx context.Context, argv []string, stdin io.Reader) ([]byte, error) {
				command := strings.Join(argv, " ")
				switch {
				case strings.Contains(command, "cat >"):
					writes++
					if scenario != "stopped-deploy" && writes == 1 {
						return nil, interrupted
					}
					requestedOnDisk = true
				case classifyRemote(argv) == opRelaunch:
					restarts++
					requestedRunning = requestedOnDisk
					started = "2026-01-02T00:00:00Z"
					return nil, nil
				}
				return run(ctx, argv, stdin)
			}
			host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
			m := newTestManager(t, testRegistry(t, host), fr, Options{
				controllerVersionOverride: "dev", BuildBinary: writeStageBinary,
				sleep: func(context.Context, time.Duration) error { return nil },
			})
			recordConnectionOperations(t, m)
			facts, err := m.preflight(t.Context(), host)
			if err != nil {
				t.Fatal(err)
			}
			_, after, err := m.DeployForOperation(t.Context(), registeredTestHost(t, m, host), facts, scenario != "uncertain-deploy-only", nil, nil)
			if (err != nil) != (scenario != "stopped-deploy") {
				t.Fatalf("deploy: err=%v writes=%d", err, writes)
			}
			if _, err := m.RestartForOperation(t.Context(), registeredTestHost(t, m, host), after, nil); err != nil {
				t.Fatalf("restart: %v", err)
			}
			ch, err := m.Ensure(t.Context(), host.Name)
			wantWrites := 2
			if scenario == "stopped-deploy" {
				wantWrites = 1
			}
			if err != nil || ch == nil || writes != wantWrites || restarts != 1 || !requestedRunning || m.pendingRestart(host.Name).active() {
				t.Fatalf("recovery: err=%v channel=%v writes=%d restarts=%d requestedRunning=%v pending=%+v", err, ch, writes, restarts, requestedRunning, m.pendingRestart(host.Name))
			}
		})
	}
}

func TestIsTerminalDrift(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "endpoint migration", err: fmt.Errorf("%w: %w", ErrEndpointMigration, ErrRestart), want: true},
		{name: "controller restart required", err: ErrControllerRestartRequired, want: true},
		{name: "controller restart required wrapped in a restart", err: fmt.Errorf("%w: %w", ErrRestart, ErrControllerRestartRequired), want: true},
		{name: "plain restart", err: ErrRestart, want: false},
	} {
		if got := isTerminal(tc.err); got != tc.want {
			t.Fatalf("%s: isTerminal(%v) = %t, want %t", tc.name, tc.err, got, tc.want)
		}
	}
}

func TestChannelLost(t *testing.T) {
	ch := &Channel{lost: make(chan struct{})}
	select {
	case <-ch.Lost():
		t.Fatal("a fresh channel reported its link lost")
	default:
	}
	ch.markLost()
	select {
	case <-ch.Lost():
	default:
		t.Fatal("markLost did not close Lost()")
	}
	ch.markLost()
	select {
	case <-ch.Lost():
	default:
		t.Fatal("a repeated markLost reopened Lost()")
	}
}

func TestInPlaceRestartLifecycle(t *testing.T) {
	host := hostreg.Host{Name: "alpha", SSH: "dev@alpha.example", EvenerPath: "/opt/evener/bin/evener"}
	registry := testRegistry(t, host)
	host, _ = registry.Get(host.Name)
	m := newTestManager(t, registry, &fakeRunner{startFn: goodStartFn(t)}, Options{})
	holder := attachUnderGateCaller()
	if err := m.MarkInPlaceRestartDispatched(host.Name, holder); !errors.Is(err, hostops.ErrGateNotHeld) {
		t.Fatalf("MarkInPlaceRestartDispatched without the gate = %v, want ErrGateNotHeld", err)
	}
	if err := m.ClearPendingRestartForOperation(host.Name, holder); !errors.Is(err, hostops.ErrGateNotHeld) {
		t.Fatalf("ClearPendingRestartForOperation without the gate = %v, want ErrGateNotHeld", err)
	}
	if err := m.RetainStartupRecoveryForOperation(host, holder, "tipsha1234", nil); !errors.Is(err, hostops.ErrGateNotHeld) {
		t.Fatalf("RetainStartupRecoveryForOperation without the gate = %v, want ErrGateNotHeld", err)
	}
	release, err := m.TryAcquire(host.Name, holder)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	seed := func() {
		m.storePendingRestart(host.Name, pendingRestartState{
			deployment: true, restart: true, writeAcknowledged: true, expectedVersion: "tipsha1234",
			installTarget: host.EvenerPath,
			replaced:      hubIdentity{version: "oldsha", startedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
		})
	}
	attempt := &ensureAttempt{
		m:            m,
		ctx:          t.Context(),
		host:         host,
		facts:        Preflight{OS: "linux", Arch: "amd64", Protocol: appwire.ProtocolVersion, Version: "tipsha1234"},
		report:       hubendpoint.Report{State: "running"},
		runningKnown: true,
		running:      hubIdentity{version: "tipsha1234", startedAt: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)},
	}
	seed()
	if ch, err := attempt.attachLive(); err != nil || ch != nil {
		t.Fatalf("attachLive before an in-place dispatch = (%v, %v), want the pending effect to block the attach", ch, err)
	}
	if err := m.MarkInPlaceRestartDispatched(host.Name, holder); err != nil {
		t.Fatal(err)
	}
	if pending := m.pendingRestart(host.Name); !pending.inPlaceDispatched || !pending.active() || !pending.deployment {
		t.Fatalf("after MarkInPlaceRestartDispatched: %+v, want the intent preserved and marked dispatched", pending)
	}
	// settlePending must NOT clear an in-place deployment intent during reattach
	// even when the endpoint report already shows the new build and start time:
	// the operation clears or converts the intent only after AppWire verification.
	if err := attempt.settlePending(); err != nil {
		t.Fatalf("settlePending while in-place restart is dispatched: %v", err)
	}
	if pending := m.pendingRestart(host.Name); !pending.inPlaceDispatched || !pending.active() || !pending.deployment {
		t.Fatalf("settlePending cleared or altered in-place deployment intent before AppWire verification: %+v", pending)
	}
	stoppedAttempt := &ensureAttempt{
		m:      m,
		ctx:    t.Context(),
		host:   host,
		facts:  Preflight{OS: "linux", Arch: "amd64", Protocol: appwire.ProtocolVersion},
		report: hubendpoint.Report{State: "stopped"},
	}
	if ch, err := stoppedAttempt.attachLive(); ch != nil || !errors.Is(err, ErrSSHStart) || isTerminal(err) {
		t.Fatalf("attachLive while in-place restart endpoint is momentarily stopped = (%v, %v), want retryable ErrSSHStart so reattach stays read-only", ch, err)
	}
	ch, err := attempt.attachLive()
	if err != nil || ch == nil {
		t.Fatalf("attachLive after an in-place dispatch = (%v, %v), want a direct attach", ch, err)
	}
	t.Cleanup(func() { _ = ch.Close() })
	if !m.pendingRestart(host.Name).active() {
		t.Fatal("attaching cleared the in-place restart intent before verification")
	}
	if err := m.ClearPendingRestartForOperation(host.Name, holder); err != nil {
		t.Fatal(err)
	}
	if m.pendingRestart(host.Name).active() {
		t.Fatal("ClearPendingRestartForOperation left the verified intent active")
	}

	seed()
	if err := m.RetainStartupRecoveryForOperation(host, holder, "tipsha1234", nil); err != nil {
		t.Fatal(err)
	}
	if pending := m.pendingRestart(host.Name); !pending.deployment || !pending.restart || pending.start || pending.inPlaceDispatched || !pending.active() {
		t.Fatalf("after RetainStartupRecoveryForOperation: %+v, want verified deployment intent retained with only inPlaceDispatched cleared", pending)
	}
	if err := m.ClearPendingRestartForOperation(host.Name, holder); err != nil {
		t.Fatal(err)
	}
	if err := m.MarkInPlaceRestartDispatched(host.Name, holder); err != nil {
		t.Fatal(err)
	}
	if pending := m.pendingRestart(host.Name); pending.active() || pending.inPlaceDispatched {
		t.Fatalf("MarkInPlaceRestartDispatched without prior intent fabricated %+v", pending)
	}
	if err := m.RetainStartupRecoveryForOperation(host, holder, "", nil); err != nil {
		t.Fatal(err)
	}
	if pending := m.pendingRestart(host.Name); pending.active() {
		t.Fatalf("RetainStartupRecoveryForOperation without prior intent or version fabricated %+v", pending)
	}
	validateCalls := 0
	if err := m.RetainStartupRecoveryForOperation(host, holder, "v1.2.3", func() error {
		validateCalls++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	pending := m.pendingRestart(host.Name)
	if !pending.active() || !pending.start || pending.deployment || pending.expectedVersion != "v1.2.3" || pending.binding == nil {
		t.Fatalf("standalone RetainStartupRecoveryForOperation = %+v, want entry-bound start intent for v1.2.3", pending)
	}
	if err := m.checkEffectBinding(pending.binding); err != nil || validateCalls != 1 {
		t.Fatalf("checkEffectBinding = %v (calls=%d), want nil with 1 call", err, validateCalls)
	}
}

func TestDeployWithSpec(t *testing.T) {
	const targetPath = "/srv/evener/evener"
	newRunner := func() *fakeRunner {
		return &fakeRunner{runFn: func(_ context.Context, argv []string, stdin io.Reader) ([]byte, error) {
			switch classifyRemote(argv) {
			case opInstallDirProbe:
				return nil, nil
			case opResolveExec:
				return []byte(targetPath + "\n"), nil
			case opBinaryInstall:
				if stdin != nil {
					_, _ = io.Copy(io.Discard, stdin)
				}
				return nil, nil
			case opPresenceProbe:
				return nil, nil
			case opLaunchCheck:
				return launchContract("newsha"), nil
			default:
				return nil, fmt.Errorf("unexpected remote command: %v", argv)
			}
		}}
	}
	seedRetained := func(t *testing.T, m *Manager, host hostreg.Host) {
		t.Helper()
		m.storePendingRestart(host.Name, pendingRestartState{
			deployment: true, restart: true, start: true,
			expectedVersion: "oldsha", installTarget: targetPath,
		})
	}

	t.Run("supersedes an ensure intent without owner scraping", func(t *testing.T) {
		host := hostreg.Host{Name: "alpha", SSH: "alpha.example"}
		registry := testRegistry(t, host)
		host, _ = registry.Get(host.Name)
		fr := newRunner()
		m := newTestManager(t, registry, fr, Options{controllerVersionOverride: "newsha", BuildBinary: writeStageBinary})
		seedRetained(t, m, host)
		target, _, err := m.DeployForOperationWithSpec(t.Context(), host, Preflight{OS: "linux", Arch: "amd64"}, true, nil, nil, DeployTargetSpec{
			TargetPath: targetPath, ExpectedVersion: "newsha",
		})
		if err != nil || target != targetPath {
			t.Fatalf("DeployForOperationWithSpec = (%q, %v), want %q", target, err, targetPath)
		}
		pending := m.pendingRestart(host.Name)
		if pending.start || !pending.deployment || !pending.restart {
			t.Fatalf("pending after deploy = %+v, want active deployment with cleared start", pending)
		}
		if pending.installTarget != targetPath || pending.expectedVersion != "newsha" {
			t.Fatalf("pending write identity = %+v, want target %q and version %q", pending, targetPath, "newsha")
		}
		if got := m.resolvedTarget(host.Name); got != targetPath {
			t.Fatalf("resolved target = %q, want the spec target %q", got, targetPath)
		}
		requireNoRemoteOps(t, fr, "spec deploy", opHubEndpoint)
	})

	t.Run("supersedes an explicit operation without owner scraping", func(t *testing.T) {
		host := hostreg.Host{Name: "alpha", SSH: "alpha.example"}
		registry := testRegistry(t, host)
		host, _ = registry.Get(host.Name)
		fr := newRunner()
		m := newTestManager(t, registry, fr, Options{controllerVersionOverride: "newsha", BuildBinary: writeStageBinary})
		prior := pendingRestartState{
			deployment: true, restart: true, start: true,
			expectedVersion: "oldsha", installTarget: targetPath,
			binding: &effectBinding{registration: host, operationID: "op-1"},
		}
		m.storePendingRestart(host.Name, prior)
		superseded := ""
		journal := &DeploymentJournal{OperationID: "op-2", Supersede: func(priorOperationID string) error {
			superseded = priorOperationID
			return nil
		}}
		target, _, err := m.DeployForOperationWithSpec(t.Context(), host, Preflight{OS: "linux", Arch: "amd64"}, true, func() error { return nil }, journal, DeployTargetSpec{
			TargetPath: targetPath, ExpectedVersion: "newsha",
		})
		if err != nil || target != targetPath || superseded != "op-1" {
			t.Fatalf("DeployForOperationWithSpec = (%q, %v, superseded %q), want %q and op-1", target, err, superseded, targetPath)
		}
		if pending := m.pendingRestart(host.Name); pending.start {
			t.Fatalf("pending after an explicit supersession = %+v, want cleared start", pending)
		}
		requireNoRemoteOps(t, fr, "explicit spec deploy", opHubEndpoint)
	})
}

func TestCheckInstalledProtocolRefusesNewerProtocol(t *testing.T) {
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
	t.Run("newer staged protocol refused", func(t *testing.T) {
		fr := &fakeRunner{runFn: func(_ context.Context, _ []string, _ io.Reader) ([]byte, error) {
			return []byte(`{"protocol":"evener-appwire-v999","version":"v9.9.9","hub_endpoint_schema":1}`), nil
		}}
		m := newTestManager(t, testRegistry(t, host), fr, Options{})
		if _, err := m.CheckInstalledProtocol(t.Context(), host, Preflight{OS: "linux", Arch: "amd64"}); !errors.Is(err, ErrHostProtocolNewer) {
			t.Fatalf("CheckInstalledProtocol = %v, want ErrHostProtocolNewer", err)
		}
	})
	t.Run("compatible staged protocol accepted", func(t *testing.T) {
		fr := &fakeRunner{runFn: func(_ context.Context, _ []string, _ io.Reader) ([]byte, error) {
			return launchContract("v1.0.0"), nil
		}}
		m := newTestManager(t, testRegistry(t, host), fr, Options{})
		version, err := m.CheckInstalledProtocol(t.Context(), host, Preflight{OS: "linux", Arch: "amd64"})
		if err != nil || version != "v1.0.0" {
			t.Fatalf("CheckInstalledProtocol = (%q, %v), want (\"v1.0.0\", nil)", version, err)
		}
	})
}

func TestValidateEndpointConfigAndWillPush(t *testing.T) {
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
	facts := Preflight{OS: "linux", Arch: "amd64", LaunchCheckKnown: true, HubEndpointSchema: 1}
	t.Run("ValidateEndpointConfig rejects malformed hub.toml and accepts valid report", func(t *testing.T) {
		badFR := &fakeRunner{runFn: func(_ context.Context, _ []string, _ io.Reader) ([]byte, error) {
			return []byte("[hub] config: toml: line 1: invalid syntax\n"), &RunError{Err: exitStatus(t, 1)}
		}}
		mBad := newTestManager(t, testRegistry(t, host), badFR, Options{})
		if err := mBad.ValidateEndpointConfig(t.Context(), host, facts); !errors.Is(err, ErrSSHStart) {
			t.Fatalf("ValidateEndpointConfig malformed = %v, want ErrSSHStart", err)
		}

		goodFR := &fakeRunner{runFn: func(_ context.Context, _ []string, _ io.Reader) ([]byte, error) {
			return []byte(`{"schema_version":1,"state":"running","config_path":"/home/dev/.config/evener/hub.toml","hub_state_root":"/home/dev/.local/state/evener","configured_listen_addr":"127.0.0.1:9180","listen_source":"default","running":{"schema_version":1,"boot_id":"boot-1","pid":4242,"started_at":"2026-10-15T00:00:00Z","config_path":"/home/dev/.config/evener/hub.toml","hub_state_root":"/home/dev/.local/state/evener","requested_listen_addr":"127.0.0.1:9180","listen_source":"default","bound_addr":"127.0.0.1:9180","local_url":"http://127.0.0.1:9180","loopback_url":"http://127.0.0.1:9180","version":"dev"}}`), nil
		}}
		mGood := newTestManager(t, testRegistry(t, host), goodFR, Options{})
		if err := mGood.ValidateEndpointConfig(t.Context(), host, facts); err != nil {
			t.Fatalf("ValidateEndpointConfig valid = %v, want nil", err)
		}
	})

	t.Run("WillPush distinguishes binary pushes from cross-platform installer fallback", func(t *testing.T) {
		reg := testRegistry(t, host)
		ownMgr := newTestManager(t, reg, &fakeRunner{}, Options{BuildBinary: writeStageBinary, OwnExecutable: true})
		if ownMgr.WillPush(Preflight{OS: "plan9", Arch: "riscv64"}) {
			t.Fatal("OwnExecutable WillPush returned true for a foreign platform")
		}
		buildSrcMgr := newTestManager(t, reg, &fakeRunner{}, Options{BuildSource: "/srv/evener-src"})
		if !buildSrcMgr.WillPush(Preflight{OS: "darwin", Arch: "arm64"}) {
			t.Fatal("BuildSource WillPush returned false for a cross-platform target")
		}
		noBuildMgr := newTestManager(t, reg, &fakeRunner{}, Options{})
		if noBuildMgr.WillPush(Preflight{OS: "linux", Arch: "amd64"}) {
			t.Fatal("no-build WillPush returned true")
		}
	})
}

func TestDeployInstallerWithSpecChannelTipAndProtocolNewer(t *testing.T) {
	origChannel, origSHA, origDirty := buildinfo.Channel, buildinfo.GitSHA, buildinfo.GitDirty
	t.Cleanup(func() {
		buildinfo.Channel, buildinfo.GitSHA, buildinfo.GitDirty = origChannel, origSHA, origDirty
	})
	buildinfo.Channel = "snapshot"
	buildinfo.GitSHA = "aaaaaaa"
	buildinfo.GitDirty = ""

	const targetPath = "/Users/dev/.local/bin/evener"
	runInstallerCase := func(t *testing.T, installedContract []byte, spec DeployTargetSpec) (*Manager, Preflight, error, bool) {
		t.Helper()
		host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: targetPath}
		reg := testRegistry(t, host)
		host, _ = reg.Get(host.Name)
		installed := false
		fr := &fakeRunner{runFn: func(_ context.Context, argv []string, stdin io.Reader) ([]byte, error) {
			if stdin != nil {
				_, _ = io.Copy(io.Discard, stdin)
			}
			remote := sshRemoteCommand(argv)
			switch {
			case strings.Contains(remote, "EVENER_INSTALL_VERSION="):
				installed = true
				return nil, nil
			case strings.Contains(remote, "launch-check"):
				if !installed {
					return launchContract("aaaaaaa"), nil
				}
				if strings.Contains(remote, "--protocol") && strings.Contains(string(installedContract), "evener-appwire-v999") {
					return fmt.Appendf(nil, "unsupported appwire protocol %q (supported %q)\n", appwire.ProtocolVersion, "evener-appwire-v999"), &RunError{Err: exitStatus(t, 1)}
				}
				return installedContract, nil
			default:
				return nil, nil
			}
		}}
		m := newTestManager(t, reg, fr, Options{controllerVersionOverride: "aaaaaaa"})
		_, after, err := m.DeployForOperationWithSpec(t.Context(), host, Preflight{OS: "darwin", Arch: "arm64", Home: "/Users/dev"}, true, nil, nil, spec)
		return m, after, err, installed
	}

	t.Run("accepts planned snapshot tip without post-install tip lookup", func(t *testing.T) {
		tipCalls := 0
		m, after, err, installed := runInstallerCase(t, launchContract("bbbbbbb"), DeployTargetSpec{
			TargetPath:      targetPath,
			ExpectedVersion: "bbbbbbb",
			AllowChannelTip: true,
			Channel:         "snapshot",
			CheckChannelTip: func(context.Context, string) (string, error) {
				tipCalls++
				return "bbbbbbb1234567890", nil
			},
		})
		if err != nil || !installed {
			t.Fatalf("DeployForOperationWithSpec = %v (installed=%t), want nil and true", err, installed)
		}
		// One pre-install snapshot capture; zero post-install lookups needed.
		if after.Version != "bbbbbbb" || tipCalls != 1 {
			t.Fatalf("after.Version=%q tipCalls=%d, want bbbbbbb and 1", after.Version, tipCalls)
		}
		if pending := m.pendingRestart("alpha"); pending.expectedVersion != "bbbbbbb" || pending.expectedGitSHA != "" {
			t.Fatalf("pending = %+v, want expectedVersion=bbbbbbb and empty expectedGitSHA", pending)
		}
	})

	t.Run("accepts moved snapshot tip verified by CheckChannelTip and stamps pending intent", func(t *testing.T) {
		tipCalls := 0
		m, after, err, installed := runInstallerCase(t, launchContract("ccccccc"), DeployTargetSpec{
			TargetPath:      targetPath,
			ExpectedVersion: "bbbbbbb",
			AllowChannelTip: true,
			Channel:         "snapshot",
			CheckChannelTip: func(context.Context, string) (string, error) {
				tipCalls++
				return "ccccccc9876543210", nil
			},
		})
		if err != nil || !installed {
			t.Fatalf("DeployForOperationWithSpec = %v (installed=%t), want nil and true", err, installed)
		}
		// Resolved once pre-install and cached in acceptedChannelTip (no duplicate lookup in completeDeployLegWithSpec).
		if after.Version != "ccccccc" || tipCalls != 1 {
			t.Fatalf("after.Version=%q tipCalls=%d, want ccccccc and 1", after.Version, tipCalls)
		}
		if pending := m.pendingRestart("alpha"); pending.expectedVersion != "ccccccc" || pending.expectedGitSHA != "" {
			t.Fatalf("pending = %+v, want expectedVersion=ccccccc and empty expectedGitSHA", pending)
		}
	})

	t.Run("accepts pre-install snapshot tip even if channel advances again or lookup fails post-install", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			postTip string
			postErr error
		}{
			{name: "channel advances again during download", postTip: "eeeeeee1111111111"},
			{name: "post-install tip lookup returns network error", postErr: errors.New("github unreachable")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				calls := 0
				m, after, err, installed := runInstallerCase(t, launchContract("ccccccc"), DeployTargetSpec{
					TargetPath:      targetPath,
					ExpectedVersion: "bbbbbbb",
					AllowChannelTip: true,
					Channel:         "snapshot",
					CheckChannelTip: func(context.Context, string) (string, error) {
						calls++
						if calls == 1 {
							return "ccccccc9876543210", nil
						}
						return tc.postTip, tc.postErr
					},
				})
				if err != nil || !installed {
					t.Fatalf("DeployForOperationWithSpec = %v (installed=%t), want nil and true", err, installed)
				}
				if after.Version != "ccccccc" || calls != 1 {
					t.Fatalf("after.Version=%q calls=%d, want ccccccc and 1", after.Version, calls)
				}
				if pending := m.pendingRestart("alpha"); pending.expectedVersion != "ccccccc" {
					t.Fatalf("pending.expectedVersion = %q, want ccccccc", pending.expectedVersion)
				}
			})
		}
	})

	t.Run("rejects unverified commit with ErrVersionMismatch", func(t *testing.T) {
		_, _, err, installed := runInstallerCase(t, launchContract("ddddddd"), DeployTargetSpec{
			TargetPath:      targetPath,
			ExpectedVersion: "bbbbbbb",
			AllowChannelTip: true,
			Channel:         "snapshot",
			CheckChannelTip: func(context.Context, string) (string, error) {
				return "ccccccc9876543210", nil
			},
		})
		if !installed || !errors.Is(err, ErrVersionMismatch) {
			t.Fatalf("DeployForOperationWithSpec = %v (installed=%t), want ErrVersionMismatch after install", err, installed)
		}
	})

	t.Run("refuses installed binary speaking newer AppWire protocol before restart", func(t *testing.T) {
		newerContract := []byte(`{"protocol":"evener-appwire-v999","version":"bbbbbbb","hub_endpoint_schema":1,"launch_flags":["api-log"]}`)
		_, _, err, installed := runInstallerCase(t, newerContract, DeployTargetSpec{
			TargetPath:      targetPath,
			ExpectedVersion: "bbbbbbb",
			AllowChannelTip: true,
			Channel:         "snapshot",
		})
		if !installed || !errors.Is(err, ErrHostProtocolNewer) {
			t.Fatalf("DeployForOperationWithSpec = %v (installed=%t), want ErrHostProtocolNewer after install", err, installed)
		}
	})

	t.Run("installer share bindir layouts", func(t *testing.T) {
		const (
			aliasConfigured = "/usr/local/bin/evener"
			aliasServing    = "/Users/jesse/.local/bin/evener"
			aliasBacking    = "/Users/jesse/.local/share/evener/bin/evener"
			regularConfig   = "/var/opt/evener/bin/evener"
			regularPhysical = "/private/var/opt/evener/bin/evener"
		)
		rows := []struct {
			name            string
			configuredPath  string
			symlinkAlias    bool
			initialLinks    map[string]string
			sharedBacking   string
			physicalRegular string
			wantShareBindir string
			wantPreservedTo string
		}{
			{
				name:            "cross-prefix symlink alias preserves shared backing",
				configuredPath:  aliasConfigured,
				symlinkAlias:    true,
				initialLinks:    map[string]string{aliasConfigured: aliasBacking, aliasServing: aliasBacking},
				sharedBacking:   aliasBacking,
				wantShareBindir: "/Users/jesse/.local/share/evener/bin",
				wantPreservedTo: "/Users/jesse/.local/share/evener/bin/evener",
			},
			{
				name:            "regular executable under symlinked parent keeps standard share bindir",
				configuredPath:  regularConfig,
				physicalRegular: regularPhysical,
				wantShareBindir: "/var/opt/evener/share/evener/bin",
			},
		}
		for _, tc := range rows {
			t.Run(tc.name, func(t *testing.T) {
				host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: tc.configuredPath}
				reg := testRegistry(t, host)
				host, _ = reg.Get(host.Name)
				links := make(map[string]string, len(tc.initialLinks))
				maps.Copy(links, tc.initialLinks)
				installed := false
				var gotShareBindir string
				fr := &fakeRunner{runFn: func(_ context.Context, argv []string, stdin io.Reader) ([]byte, error) {
					if stdin != nil {
						_, _ = io.Copy(io.Discard, stdin)
					}
					remote := sshRemoteCommand(argv)
					switch {
					case strings.Contains(remote, "EVENER_INSTALL_VERSION="):
						installed = true
						for field := range strings.FieldsSeq(remote) {
							if v, ok := strings.CutPrefix(field, "EVENER_SHARE_BINDIR="); ok {
								gotShareBindir = strings.Trim(v, "'\"")
							}
						}
						if tc.symlinkAlias && gotShareBindir != "" {
							// Model install.sh's `ln -s "$share_bindir/evener" "$bindir/evener"`.
							links[tc.configuredPath] = gotShareBindir + "/evener"
						}
						return nil, nil
					case strings.Contains(remote, "launch-check"):
						if !installed {
							return launchContract("aaaaaaa"), nil
						}
						return launchContract("bbbbbbb"), nil
					case strings.Contains(remote, "evener_resolve_alias"), classifyRemote(argv) == opResolveExec:
						if tc.symlinkAlias {
							for p, target := range links {
								if strings.Contains(remote, p) {
									return []byte(target + "\n"), nil
								}
							}
							return []byte(tc.sharedBacking + "\n"), nil
						}
						if strings.Contains(remote, "evener_resolve_alias") {
							return nil, &RunError{Err: exitStatus(t, 1)}
						}
						return []byte(tc.physicalRegular + "\n"), nil
					default:
						return nil, nil
					}
				}}
				m := newTestManager(t, reg, fr, Options{controllerVersionOverride: "aaaaaaa"})
				_, after, err := m.DeployForOperationWithSpec(t.Context(), host, Preflight{OS: "darwin", Arch: "arm64", Home: "/Users/jesse"}, true, nil, nil, DeployTargetSpec{
					TargetPath:      tc.configuredPath,
					ExpectedVersion: "bbbbbbb",
					AllowChannelTip: true,
					Channel:         "snapshot",
				})
				if err != nil || !installed || after.Version != "bbbbbbb" {
					t.Fatalf("DeployForOperationWithSpec = (%+v, %v, installed=%t), want bbbbbbb installed", after, err, installed)
				}
				if gotShareBindir != tc.wantShareBindir {
					t.Fatalf("EVENER_SHARE_BINDIR = %q, want %q", gotShareBindir, tc.wantShareBindir)
				}
				if tc.symlinkAlias && links[tc.configuredPath] != tc.wantPreservedTo {
					t.Fatalf("alias target = %q, want preserved %q", links[tc.configuredPath], tc.wantPreservedTo)
				}
			})
		}
	})

	t.Run("preserves shared backing file when evener_path is a cross-prefix symlink alias so SSH ownership matches", func(t *testing.T) {
		const (
			configuredAlias = "/usr/local/bin/evener"
			servingLaunch   = "/Users/jesse/.local/bin/evener"
			sharedBacking   = "/Users/jesse/.local/share/evener/bin/evener"
		)
		host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: configuredAlias}
		reg := testRegistry(t, host)
		host, _ = reg.Get(host.Name)
		links := map[string]string{
			configuredAlias: sharedBacking,
			servingLaunch:   sharedBacking,
		}
		installed := false
		var gotShareBindir string
		fr := &fakeRunner{runFn: func(_ context.Context, argv []string, stdin io.Reader) ([]byte, error) {
			if stdin != nil {
				_, _ = io.Copy(io.Discard, stdin)
			}
			remote := sshRemoteCommand(argv)
			switch {
			case strings.Contains(remote, "EVENER_INSTALL_VERSION="):
				installed = true
				for field := range strings.FieldsSeq(remote) {
					if v, ok := strings.CutPrefix(field, "EVENER_SHARE_BINDIR="); ok {
						gotShareBindir = strings.Trim(v, "'\"")
					}
				}
				if gotShareBindir != "" {
					// Model install.sh's `ln -s "$share_bindir/evener" "$bindir/evener"`.
					links[configuredAlias] = gotShareBindir + "/evener"
				}
				return nil, nil
			case strings.Contains(remote, "launch-check"):
				if !installed {
					return launchContract("aaaaaaa"), nil
				}
				return launchContract("bbbbbbb"), nil
			case strings.Contains(remote, "evener_resolve_alias"), classifyRemote(argv) == opResolveExec:
				for p, target := range links {
					if strings.Contains(remote, p) {
						return []byte(target + "\n"), nil
					}
				}
				return []byte(sharedBacking + "\n"), nil
			default:
				return nil, nil
			}
		}}
		m := newTestManager(t, reg, fr, Options{controllerVersionOverride: "aaaaaaa"})
		_, after, err := m.DeployForOperationWithSpec(t.Context(), host, Preflight{OS: "darwin", Arch: "arm64", Home: "/Users/jesse"}, true, nil, nil, DeployTargetSpec{
			TargetPath:      configuredAlias,
			ExpectedVersion: "bbbbbbb",
			AllowChannelTip: true,
			Channel:         "snapshot",
		})
		if err != nil || !installed || after.Version != "bbbbbbb" {
			t.Fatalf("DeployForOperationWithSpec alias = (%+v, %v, installed=%t), want bbbbbbb installed", after, err, installed)
		}
		if gotShareBindir != "/Users/jesse/.local/share/evener/bin" {
			t.Fatalf("EVENER_SHARE_BINDIR = %q, want /Users/jesse/.local/share/evener/bin", gotShareBindir)
		}
		if links[configuredAlias] != sharedBacking {
			t.Fatalf("alias target = %q, want preserved %q", links[configuredAlias], sharedBacking)
		}
	})

	t.Run("regular executable under symlinked parent directory keeps standard EVENER_SHARE_BINDIR", func(t *testing.T) {
		const (
			configuredRegular = "/var/opt/evener/bin/evener"
			physicalRegular   = "/private/var/opt/evener/bin/evener"
		)
		host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: configuredRegular}
		reg := testRegistry(t, host)
		host, _ = reg.Get(host.Name)
		installed := false
		var gotShareBindir string
		fr := &fakeRunner{runFn: func(_ context.Context, argv []string, stdin io.Reader) ([]byte, error) {
			if stdin != nil {
				_, _ = io.Copy(io.Discard, stdin)
			}
			remote := sshRemoteCommand(argv)
			switch {
			case strings.Contains(remote, "EVENER_INSTALL_VERSION="):
				installed = true
				for field := range strings.FieldsSeq(remote) {
					if v, ok := strings.CutPrefix(field, "EVENER_SHARE_BINDIR="); ok {
						gotShareBindir = strings.Trim(v, "'\"")
					}
				}
				return nil, nil
			case strings.Contains(remote, "launch-check"):
				if !installed {
					return launchContract("aaaaaaa"), nil
				}
				return launchContract("bbbbbbb"), nil
			case strings.Contains(remote, "evener_resolve_alias"):
				// Regular file, not a symlink: evener_resolve_alias exits 1.
				return nil, &RunError{Err: exitStatus(t, 1)}
			case classifyRemote(argv) == opResolveExec:
				// Physical parent /var -> /private/var spells a different string for the same directory.
				return []byte(physicalRegular + "\n"), nil
			default:
				return nil, nil
			}
		}}
		m := newTestManager(t, reg, fr, Options{controllerVersionOverride: "aaaaaaa"})
		_, after, err := m.DeployForOperationWithSpec(t.Context(), host, Preflight{OS: "darwin", Arch: "arm64", Home: "/Users/jesse"}, true, nil, nil, DeployTargetSpec{
			TargetPath:      configuredRegular,
			ExpectedVersion: "bbbbbbb",
			AllowChannelTip: true,
			Channel:         "snapshot",
		})
		if err != nil || !installed || after.Version != "bbbbbbb" {
			t.Fatalf("DeployForOperationWithSpec symlinked parent = (%+v, %v, installed=%t), want bbbbbbb installed", after, err, installed)
		}
		if gotShareBindir != "/var/opt/evener/share/evener/bin" {
			t.Fatalf("EVENER_SHARE_BINDIR = %q, want /var/opt/evener/share/evener/bin (must not collide with BINDIR physical dir)", gotShareBindir)
		}
	})

	t.Run("resolveSymlinkAliasCommand distinguishes real cross-prefix symlink from symlinked parent directory", func(t *testing.T) {
		root := t.TempDir()
		realParent := filepath.Join(root, "private", "var", "opt", "evener", "bin")
		if err := os.MkdirAll(realParent, 0o755); err != nil {
			t.Fatal(err)
		}
		realExe := filepath.Join(realParent, "evener")
		if err := os.WriteFile(realExe, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		linkParentRoot := filepath.Join(root, "var")
		if err := os.Symlink(filepath.Join(root, "private", "var"), linkParentRoot); err != nil {
			t.Fatal(err)
		}
		viaParentLink := filepath.Join(linkParentRoot, "opt", "evener", "bin", "evener")
		if out, err := exec.Command("sh", "-c", resolveSymlinkAliasCommand(viaParentLink)).CombinedOutput(); err == nil {
			t.Fatalf("resolveSymlinkAliasCommand accepted regular file under symlinked parent dir: out=%q", string(out))
		}

		sameDirAlias := filepath.Join(linkParentRoot, "opt", "evener", "bin", "evener-alias")
		if err := os.Symlink(realExe, sameDirAlias); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("sh", "-c", resolveSymlinkAliasCommand(sameDirAlias)).CombinedOutput(); err == nil {
			t.Fatalf("resolveSymlinkAliasCommand accepted symlink inside the same physical directory: out=%q", string(out))
		}

		aliasDir := filepath.Join(root, "usr", "local", "bin")
		if err := os.MkdirAll(aliasDir, 0o755); err != nil {
			t.Fatal(err)
		}
		crossPrefixAlias := filepath.Join(aliasDir, "evener")
		if err := os.Symlink(realExe, crossPrefixAlias); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("sh", "-c", resolveSymlinkAliasCommand(crossPrefixAlias)).CombinedOutput()
		if err != nil {
			t.Fatalf("resolveSymlinkAliasCommand rejected cross-prefix symlink alias: %v (out=%q)", err, string(out))
		}
		wantReal, err := filepath.EvalSymlinks(realExe)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(string(out)); got != wantReal {
			t.Fatalf("resolveSymlinkAliasCommand(crossPrefixAlias) = %q, want %q", got, wantReal)
		}
	})
}

func TestDeployForOperationWithSpecClassifiesPostInstallEndpointSchema(t *testing.T) {
	const targetPath = "/opt/evener/bin/evener"
	for _, tc := range []struct {
		name           string
		afterContract  string
		wantSentinel   error
		forbidSentinel error
	}{
		{
			name:           "pre-endpoint artifact omitting hub_endpoint_schema fails as ErrDeployArtifactUnusable not ErrEndpointMigration",
			afterContract:  fmt.Sprintf(`{"protocol":%q,"version":"newsha","launch_flags":["api-log"]}`, appwire.ProtocolVersion),
			wantSentinel:   ErrDeployArtifactUnusable,
			forbidSentinel: ErrEndpointMigration,
		},
		{
			name:           "installed artifact with newer hub_endpoint_schema fails as ErrHostProtocolNewer",
			afterContract:  fmt.Sprintf(`{"hub_endpoint_schema":99,"protocol":%q,"version":"newsha","launch_flags":["api-log"]}`, appwire.ProtocolVersion),
			wantSentinel:   ErrHostProtocolNewer,
			forbidSentinel: ErrEndpointMigration,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: targetPath}
			reg := testRegistry(t, host)
			host, _ = reg.Get(host.Name)
			installed := false
			fr := &fakeRunner{runFn: func(_ context.Context, argv []string, stdin io.Reader) ([]byte, error) {
				if stdin != nil {
					_, _ = io.Copy(io.Discard, stdin)
				}
				switch classifyRemote(argv) {
				case opInstallDirProbe:
					return nil, nil
				case opResolveExec:
					return []byte(targetPath + "\n"), nil
				case opBinaryInstall:
					installed = true
					return nil, nil
				case opPresenceProbe:
					return nil, nil
				case opLaunchCheck:
					if !installed {
						return launchContract("oldsha"), nil
					}
					return []byte(tc.afterContract), nil
				default:
					return nil, fmt.Errorf("unexpected remote command: %v", argv)
				}
			}}
			m := newTestManager(t, reg, fr, Options{controllerVersionOverride: "newsha", BuildBinary: writeStageBinary})
			_, _, err := m.DeployForOperationWithSpec(t.Context(), host, Preflight{OS: "linux", Arch: "amd64"}, true, nil, nil, DeployTargetSpec{
				TargetPath:      targetPath,
				ExpectedVersion: "newsha",
			})
			if !installed {
				t.Fatal("binary install never ran")
			}
			if !errors.Is(err, tc.wantSentinel) || errors.Is(err, tc.forbidSentinel) {
				t.Fatalf("DeployForOperationWithSpec = %v, want %v and not %v", err, tc.wantSentinel, tc.forbidSentinel)
			}
		})
	}

	t.Run("SSH drop during post-install launch-check preserves transport error instead of stale pre-install schema 0", func(t *testing.T) {
		host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: targetPath}
		reg := testRegistry(t, host)
		host, _ = reg.Get(host.Name)
		installed := false
		sshDrop := errors.New("ssh connection reset during launch-check")
		fr := &fakeRunner{runFn: func(_ context.Context, argv []string, stdin io.Reader) ([]byte, error) {
			if stdin != nil {
				_, _ = io.Copy(io.Discard, stdin)
			}
			switch classifyRemote(argv) {
			case opInstallDirProbe:
				return nil, nil
			case opResolveExec:
				return []byte(targetPath + "\n"), nil
			case opBinaryInstall:
				installed = true
				return nil, nil
			case opLaunchCheck:
				if !installed {
					return []byte(fmt.Sprintf(`{"protocol":%q,"version":"oldsha","launch_flags":["api-log"]}`, appwire.ProtocolVersion)), nil
				}
				return nil, sshDrop
			default:
				return nil, fmt.Errorf("unexpected remote command: %v", argv)
			}
		}}
		m := newTestManager(t, reg, fr, Options{controllerVersionOverride: "newsha", BuildBinary: writeStageBinary})
		stalePreEndpointFacts := Preflight{OS: "linux", Arch: "amd64", LaunchCheckKnown: true, HubEndpointSchema: 0, Protocol: appwire.ProtocolVersion}
		_, _, err := m.DeployForOperationWithSpec(t.Context(), host, stalePreEndpointFacts, true, nil, nil, DeployTargetSpec{
			TargetPath:      targetPath,
			ExpectedVersion: "newsha",
		})
		if !installed {
			t.Fatal("binary install never ran")
		}
		if !errors.Is(err, sshDrop) || errors.Is(err, ErrDeployArtifactUnusable) || errors.Is(err, ErrHostProtocolNewer) {
			t.Fatalf("DeployForOperationWithSpec on post-install SSH drop = %v, want wrapped sshDrop and neither schema refusal", err)
		}
	})

	t.Run("pre-write guard refuses newer hub_endpoint_schema on same AppWire protocol without writing", func(t *testing.T) {
		host := hostreg.Host{Name: "alpha", SSH: "dev@alpha.example", EvenerPath: targetPath}
		writes := 0
		fr := &fakeRunner{runFn: func(_ context.Context, argv []string, stdin io.Reader) ([]byte, error) {
			if stdin != nil {
				_, _ = io.Copy(io.Discard, stdin)
			}
			remote := sshRemoteCommand(argv)
			switch {
			case strings.Contains(remote, "evener_resolve"):
				return []byte(targetPath + "\n"), nil
			case strings.Contains(remote, "test -d"), strings.Contains(remote, "if test -e"):
				return nil, nil
			case strings.Contains(remote, "launch-check"):
				return []byte(fmt.Sprintf(`{"hub_endpoint_schema":99,"protocol":%q,"version":"future-build","launch_flags":["api-log"]}`, appwire.ProtocolVersion)), nil
			case strings.Contains(remote, "cat >"):
				writes++
				return nil, nil
			default:
				return nil, fmt.Errorf("unexpected remote command: %s", remote)
			}
		}}
		m := newTestManager(t, testRegistry(t, host), fr, Options{
			controllerVersionOverride: "newsha",
			BuildBinary:               writeStageBinary,
		})
		_, _, err := m.DeployForOperationWithSpec(t.Context(), host, Preflight{OS: "linux", Arch: "amd64"}, true, nil, nil, DeployTargetSpec{
			TargetPath:      targetPath,
			ExpectedVersion: "newsha",
		})
		if !errors.Is(err, ErrHostProtocolNewer) || writes != 0 {
			t.Fatalf("pre-write newer schema guard = (err=%v, writes=%d), want ErrHostProtocolNewer and 0 writes", err, writes)
		}
	})
}
