package sshconn

import (
	"context"
	"errors"
	"fmt"
	"io"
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
					disk, running, started := requested, "predecessor-build", "2026-01-01T00:00:00Z"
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
						case strings.Contains(command, "systemctl restart"), strings.Contains(command, "systemctl start"):
							restarts++
							running, started = disk, "2026-01-02T00:00:00Z"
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
							if after.replaced.version != "predecessor-build" || after.replaced.startedAt.Format(time.RFC3339) != "2026-01-01T00:00:00Z" {
								t.Fatalf("guard lost original predecessor: %+v", after)
							}
						} else if after.replaced != pending.replaced {
							t.Fatalf("pre-write guard changed predecessor: before=%+v after=%+v", pending, after)
						}
						if !errors.Is(err, refusal) || writes != wantWrites || restarts != 0 || running != "predecessor-build" || started != "2026-01-01T00:00:00Z" || !after.deployment || after.restart != wantRestart || after.start || after.command != "" || after.writeAcknowledged != wantAcknowledged || after.expectedVersion != pending.expectedVersion || after.expectedGitSHA != pending.expectedGitSHA {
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
						if !errors.Is(err, wantErr) || writes != 2 || restarts != 0 || running != "predecessor-build" || !pending.deployment || !pending.restart || pending.expectedVersion != requested || pending.replaced.startedAt.Format(time.RFC3339) != "2026-01-01T00:00:00Z" || pending.writeAcknowledged != (drift == "repair-wrong-build") {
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
	for _, scenario := range []string{"predecessor-probe", "uncertain-write", "uncertain-deploy-only"} {
		t.Run(scenario, func(t *testing.T) {
			requestedOnDisk, requestedRunning := false, false
			started := "2026-01-01T00:00:00Z"
			writes, restarts := 0, 0
			interrupted := errors.New("transport interrupted")
			fr := deployRunner(t, func(int) ([]byte, error) {
				return launchContract("dev"), nil
			}, func(call int) ([]byte, error) {
				if scenario == "predecessor-probe" && call == 0 {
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
					if scenario != "predecessor-probe" && writes == 1 {
						return nil, interrupted
					}
					requestedOnDisk = true
				case strings.Contains(command, "systemctl restart"), strings.Contains(command, "systemctl start"):
					restarts++
					requestedRunning = requestedOnDisk
					started = "2026-01-02T00:00:00Z"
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
			if (err != nil) != (scenario != "predecessor-probe") {
				t.Fatalf("deploy: err=%v writes=%d", err, writes)
			}
			if _, err := m.RestartForOperation(t.Context(), registeredTestHost(t, m, host), after, nil); err != nil {
				t.Fatalf("restart: %v", err)
			}
			ch, err := m.Ensure(t.Context(), host.Name)
			wantWrites := 2
			if scenario == "predecessor-probe" {
				wantWrites = 1
			}
			if err != nil || ch == nil || writes != wantWrites || restarts != 1 || !requestedRunning || m.pendingRestart(host.Name).active() {
				t.Fatalf("recovery: err=%v channel=%v writes=%d restarts=%d requestedRunning=%v pending=%+v", err, ch, writes, restarts, requestedRunning, m.pendingRestart(host.Name))
			}
		})
	}
}

func TestIsTerminalDrift(t *testing.T) {
	mismatch := &ExecutableMismatchError{Host: "alpha"}
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{name: "typed executable mismatch", err: fmt.Errorf("%w: %w", ErrRestart, mismatch), want: true},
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
	if pending := m.pendingRestart(host.Name); !pending.start || pending.deployment || pending.inPlaceDispatched || !pending.active() {
		t.Fatalf("after RetainStartupRecoveryForOperation: %+v, want start recovery retained and the deployment cleared", pending)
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
			deployment: true, restart: true, command: "evener hub start --config x",
			expectedVersion: "oldsha", installTarget: targetPath,
			selected: &selectedOwner{host: host, report: hubendpoint.Report{State: "running"}},
		})
	}

	t.Run("skip-owner-probe supersedes an ensure intent", func(t *testing.T) {
		host := hostreg.Host{Name: "alpha", SSH: "alpha.example"}
		registry := testRegistry(t, host)
		host, _ = registry.Get(host.Name)
		fr := newRunner()
		m := newTestManager(t, registry, fr, Options{controllerVersionOverride: "newsha", BuildBinary: writeStageBinary})
		seedRetained(t, m, host)
		target, _, err := m.DeployForOperationWithSpec(t.Context(), host, Preflight{OS: "linux", Arch: "amd64"}, true, nil, nil, DeployTargetSpec{
			TargetPath: targetPath, ExpectedVersion: "newsha", SkipOwnerProbe: true,
		})
		if err != nil || target != targetPath {
			t.Fatalf("DeployForOperationWithSpec = (%q, %v), want %q", target, err, targetPath)
		}
		pending := m.pendingRestart(host.Name)
		if pending.selected != nil || pending.command != "" || !pending.deployment || !pending.restart {
			t.Fatalf("pending after a skip-owner-probe deploy = %+v, want no selected owner or command", pending)
		}
		if pending.installTarget != targetPath || pending.expectedVersion != "newsha" {
			t.Fatalf("pending write identity = %+v, want target %q and version %q", pending, targetPath, "newsha")
		}
		if got := m.resolvedTarget(host.Name); got != targetPath {
			t.Fatalf("resolved target = %q, want the spec target %q", got, targetPath)
		}
		requireNoRemoteOps(t, fr, "skip-owner-probe deploy", opHubEndpoint, opProcessFiles, opProcessArgv, opLaunchdList, opUserName, opSystemdUnits)
	})

	t.Run("skip-owner-probe supersedes an explicit operation", func(t *testing.T) {
		host := hostreg.Host{Name: "alpha", SSH: "alpha.example"}
		registry := testRegistry(t, host)
		host, _ = registry.Get(host.Name)
		fr := newRunner()
		m := newTestManager(t, registry, fr, Options{controllerVersionOverride: "newsha", BuildBinary: writeStageBinary})
		prior := pendingRestartState{
			deployment: true, restart: true, command: "evener hub start --config x",
			expectedVersion: "oldsha", installTarget: targetPath,
			selected: &selectedOwner{host: host, report: hubendpoint.Report{State: "running"}},
			binding:  &effectBinding{registration: host, operationID: "op-1"},
		}
		m.storePendingRestart(host.Name, prior)
		superseded := ""
		journal := &DeploymentJournal{OperationID: "op-2", Supersede: func(priorOperationID string) error {
			superseded = priorOperationID
			return nil
		}}
		target, _, err := m.DeployForOperationWithSpec(t.Context(), host, Preflight{OS: "linux", Arch: "amd64"}, true, func() error { return nil }, journal, DeployTargetSpec{
			TargetPath: targetPath, ExpectedVersion: "newsha", SkipOwnerProbe: true,
		})
		if err != nil || target != targetPath || superseded != "op-1" {
			t.Fatalf("DeployForOperationWithSpec = (%q, %v, superseded %q), want %q and op-1", target, err, superseded, targetPath)
		}
		if pending := m.pendingRestart(host.Name); pending.selected != nil || pending.command != "" {
			t.Fatalf("pending after an explicit skip-owner-probe supersession = %+v, want no selected owner or command", pending)
		}
		requireNoRemoteOps(t, fr, "skip-owner-probe explicit deploy", opHubEndpoint, opProcessFiles, opProcessArgv, opLaunchdList, opUserName, opSystemdUnits)
	})

	t.Run("skip-owner-probe repair refuses redirected symlink target", func(t *testing.T) {
		const (
			symlinkPath      = "/srv/evener/bin/evener"
			recordedTarget   = "/srv/evener/v1/evener"
			redirectedTarget = "/srv/evener/v2/evener"
		)
		host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: symlinkPath}
		registry := testRegistry(t, host)
		host, _ = registry.Get(host.Name)
		writes := 0
		fr := &fakeRunner{runFn: func(_ context.Context, argv []string, stdin io.Reader) ([]byte, error) {
			remote := sshRemoteCommand(argv)
			switch classifyRemote(argv) {
			case opInstallDirProbe:
				return nil, nil
			case opResolveExec:
				if strings.Contains(remote, recordedTarget) {
					return []byte(recordedTarget + "\n"), nil
				}
				return []byte(redirectedTarget + "\n"), nil
			case opBinaryInstall:
				writes++
				if stdin != nil {
					_, _ = io.Copy(io.Discard, stdin)
				}
				return nil, nil
			case opLaunchCheck:
				return launchContract("oldsha"), nil
			default:
				return nil, fmt.Errorf("unexpected remote command: %v", argv)
			}
		}}
		m := newTestManager(t, registry, fr, Options{controllerVersionOverride: "newsha", BuildBinary: writeStageBinary})
		m.storePendingRestart(host.Name, pendingRestartState{
			deployment: true, restart: true, skipOwnerProbe: true,
			expectedVersion: "newsha", installTarget: recordedTarget,
		})
		_, err := m.RestartForOperation(t.Context(), host, Preflight{OS: "linux", Arch: "amd64"}, nil)
		if !errors.Is(err, errOwnerSelectionMismatch) || writes != 0 {
			t.Fatalf("RestartForOperation on redirected symlink = %v (writes=%d), want errOwnerSelectionMismatch and 0 writes", err, writes)
		}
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

func TestHostServiceManagedDetectsSystemdAndLaunchd(t *testing.T) {
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
	runningReport := `{"schema_version":1,"state":"running","config_path":"/home/dev/.config/evener/hub.toml","hub_state_root":"/home/dev/.local/state/evener","configured_listen_addr":"127.0.0.1:9180","listen_source":"default","running":{"schema_version":1,"boot_id":"boot-1","pid":4242,"started_at":"2026-10-15T00:00:00Z","config_path":"/home/dev/.config/evener/hub.toml","hub_state_root":"/home/dev/.local/state/evener","requested_listen_addr":"127.0.0.1:9180","listen_source":"default","bound_addr":"127.0.0.1:9180","local_url":"http://127.0.0.1:9180","loopback_url":"http://127.0.0.1:9180","version":"dev"}}`

	cases := []struct {
		name      string
		osName    string
		secondOut string
		want      bool
	}{
		{name: "linux system systemd unit", osName: "linux", secondOut: "0::/system.slice/evener-hub.service\n", want: true},
		{name: "linux user systemd unit", osName: "linux", secondOut: "0::/user.slice/user-1000.slice/user@1000.service/app.slice/evener-hub.service\n", want: true},
		{name: "linux ad-hoc session scope", osName: "linux", secondOut: "0::/user.slice/user-1000.slice/session-42.scope\n", want: false},
		{name: "linux container root cgroup", osName: "linux", secondOut: "0::/\n", want: false},
		{name: "darwin launchd evener-hub job", osName: "darwin", secondOut: "PID\tStatus\tLabel\n4242\t0\tcom.primeradiant.evener-hub\n", want: true},
		{name: "darwin ad-hoc process absent from launchctl", osName: "darwin", secondOut: "PID\tStatus\tLabel\n9999\t0\tcom.apple.Finder\n", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			fr := &fakeRunner{runFn: func(_ context.Context, _ []string, _ io.Reader) ([]byte, error) {
				calls++
				if calls == 1 {
					return []byte(runningReport), nil
				}
				return []byte(tc.secondOut), nil
			}}
			m := newTestManager(t, testRegistry(t, host), fr, Options{})
			got, err := m.HostServiceManaged(t.Context(), host, Preflight{OS: tc.osName, Arch: "amd64", LaunchCheckKnown: true, HubEndpointSchema: 1})
			if err != nil {
				t.Fatalf("HostServiceManaged: %v", err)
			}
			if got != tc.want {
				t.Fatalf("HostServiceManaged(%s) = %t, want %t", tc.name, got, tc.want)
			}
		})
	}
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
			SkipOwnerProbe:  true,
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
			SkipOwnerProbe:  true,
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
					SkipOwnerProbe:  true,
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
			SkipOwnerProbe:  true,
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
			SkipOwnerProbe:  true,
		})
		if !installed || !errors.Is(err, ErrHostProtocolNewer) {
			t.Fatalf("DeployForOperationWithSpec = %v (installed=%t), want ErrHostProtocolNewer after install", err, installed)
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
			SkipOwnerProbe:  true,
		})
		if err != nil || !installed || after.Version != "bbbbbbb" {
			t.Fatalf("DeployForOperationWithSpec alias = (%+v, %v, installed=%t), want bbbbbbb installed", after, err, installed)
		}
		if gotShareBindir != "/Users/jesse/.local/share/evener/bin" {
			t.Fatalf("EVENER_SHARE_BINDIR = %q, want /Users/jesse/.local/share/evener/bin", gotShareBindir)
		}
		if err := m.hubExecutableMatches(t.Context(), host, servingLaunch); err != nil {
			t.Fatalf("hubExecutableMatches after cross-prefix alias installer deploy failed: %v (alias now resolves to %q)", err, links[configuredAlias])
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
			SkipOwnerProbe:  true,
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

func TestDiscoverLegacyRunningTargetAndInstalledPathTarget(t *testing.T) {
	t.Run("configured evener_path wins without SSH probes", func(t *testing.T) {
		host := hostreg.Host{Name: "alpha", SSH: "dev@alpha.example", EvenerPath: "/opt/evener/bin/evener"}
		m := newTestManager(t, testRegistry(t, host), refusingRunner(t), Options{})
		if got := m.DiscoverLegacyRunningTarget(t.Context(), host, Preflight{OS: "linux"}); got != host.EvenerPath {
			t.Fatalf("DiscoverLegacyRunningTarget = %q, want %q", got, host.EvenerPath)
		}
	})

	t.Run("symlinked version-named binary returns installable launch symlink while deduplicating canonical path", func(t *testing.T) {
		host := hostreg.Host{Name: "alpha", SSH: "dev@alpha.example"}
		fr := &fakeRunner{runFn: func(_ context.Context, argv []string, _ io.Reader) ([]byte, error) {
			remote := strings.Join(argv, " ")
			switch {
			case strings.HasSuffix(remote, "launchctl list"):
				return []byte("4242\t0\tcom.evener.hub\n"), nil
			case strings.Contains(remote, "ps -A -o pid=,user=,command="):
				return []byte("4242 dev /home/dev/.local/bin/evener hub\n"), nil
			case strings.Contains(remote, "ps -o user= -p 4242"):
				return []byte("dev\n"), nil
			case strings.Contains(remote, "/proc/4242/cmdline"):
				return []byte("/home/dev/.local/bin/evener\x00hub\x00"), nil
			case strings.Contains(remote, "evener_resolve"):
				// Canonical target has versioned basename; installable launch symlink has basename "evener".
				return []byte("/home/dev/.local/share/evener/bin/evener-v1.2.3\n"), nil
			default:
				return nil, fmt.Errorf("unexpected remote command: %v", argv)
			}
		}}
		m := newTestManager(t, testRegistry(t, host), fr, Options{})
		got := m.DiscoverLegacyRunningTarget(t.Context(), host, Preflight{OS: "darwin"})
		if got != "/home/dev/.local/bin/evener" {
			t.Fatalf("DiscoverLegacyRunningTarget = %q, want installable symlink /home/dev/.local/bin/evener", got)
		}
	})

	t.Run("two distinct canonical running hubs return empty as ambiguous", func(t *testing.T) {
		host := hostreg.Host{Name: "alpha", SSH: "dev@alpha.example"}
		fr := &fakeRunner{runFn: func(_ context.Context, argv []string, _ io.Reader) ([]byte, error) {
			remote := strings.Join(argv, " ")
			switch {
			case strings.Contains(remote, "list-units"):
				return nil, errors.New("no systemd")
			case strings.Contains(remote, "ps -A -o pid=,user=,command="):
				return []byte("101 dev /opt/a/evener hub\n202 dev /opt/b/evener hub\n"), nil
			case strings.Contains(remote, "ps -o user= -p "):
				return []byte("dev\n"), nil
			case strings.Contains(remote, "/proc/101/cmdline"):
				return []byte("/opt/a/evener\x00hub\x00"), nil
			case strings.Contains(remote, "/proc/202/cmdline"):
				return []byte("/opt/b/evener\x00hub\x00"), nil
			case strings.Contains(remote, "/opt/a/evener"):
				return []byte("/opt/a/evener\n"), nil
			case strings.Contains(remote, "/opt/b/evener"):
				return []byte("/opt/b/evener\n"), nil
			default:
				return nil, fmt.Errorf("unexpected remote command: %v", argv)
			}
		}}
		m := newTestManager(t, testRegistry(t, host), fr, Options{})
		if got := m.DiscoverLegacyRunningTarget(t.Context(), host, Preflight{OS: "linux"}); got != "" {
			t.Fatalf("DiscoverLegacyRunningTarget ambiguous = %q, want empty", got)
		}
	})

	t.Run("bare argv[0] under custom PREFIX uses process executable evidence and preserves installable launch symlink", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			goos       string
			procExe    string
			pathResult string
			hasSymlink bool
			want       string
		}{
			{
				name:       "linux custom PREFIX with absent SSH PATH preserves bin/evener symlink",
				goos:       "linux",
				procExe:    "/opt/custom/share/evener/bin/evener",
				hasSymlink: true,
				want:       "/opt/custom/bin/evener",
			},
			{
				name:       "linux custom PREFIX ignores unrelated stale evener on SSH PATH",
				goos:       "linux",
				procExe:    "/opt/custom/share/evener/bin/evener",
				pathResult: "/usr/bin/evener",
				hasSymlink: true,
				want:       "/opt/custom/bin/evener",
			},
			{
				name:       "linux custom direct binary without share layout returns backing path",
				goos:       "linux",
				procExe:    "/opt/custom/bin/evener",
				hasSymlink: false,
				want:       "/opt/custom/bin/evener",
			},
			{
				name:       "darwin custom PREFIX uses lsof txt mapping and preserves bin/evener symlink",
				goos:       "darwin",
				procExe:    "/opt/custom/share/evener/bin/evener",
				hasSymlink: true,
				want:       "/opt/custom/bin/evener",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				host := hostreg.Host{Name: "alpha", SSH: "dev@alpha.example"}
				fr := &fakeRunner{runFn: func(_ context.Context, argv []string, _ io.Reader) ([]byte, error) {
					remote := sshRemoteCommand(argv)
					switch {
					case strings.Contains(remote, "list-units"), remote == "launchctl list":
						return nil, errors.New("no supervisor")
					case remote == "ps -A -o pid=,user=,command=":
						return []byte("4242 dev evener hub --addr=[::]:0\n"), nil
					case remote == "ps -o user= -p 4242":
						return []byte("dev\n"), nil
					case remote == hubArgvRemote("4242"):
						if tc.goos == "darwin" {
							return nil, errors.New("no proc")
						}
						return []byte("evener\x00hub\x00--addr=[::]:0\x00"), nil
					case remote == "ps -p 4242 -ww -o command=":
						return []byte("evener hub --addr=[::]:0\n"), nil
					case remote == "readlink /proc/4242/exe":
						return []byte(tc.procExe + "\n"), nil
					case remote == "lsof -a -p 4242 -d txt -F pftn":
						return []byte("p4242\nftxt\ntREG\nn" + tc.procExe + "\nftxt\ntREG\nn/usr/lib/dyld\n"), nil
					case remote == "command -v evener":
						if tc.pathResult != "" {
							return []byte(tc.pathResult + "\n"), nil
						}
						return nil, errors.New("exit status 1")
					case remote == resolveDeployCommand(tc.procExe):
						return []byte(tc.procExe + "\n"), nil
					case remote == resolveDeployCommand("/opt/custom/bin/evener"):
						if tc.hasSymlink {
							return []byte(tc.procExe + "\n"), nil
						}
						return nil, errors.New("missing")
					case tc.pathResult != "" && remote == resolveDeployCommand(tc.pathResult):
						return []byte(tc.pathResult + "\n"), nil
					default:
						return nil, fmt.Errorf("unexpected remote command: %s", remote)
					}
				}}
				m := newTestManager(t, testRegistry(t, host), fr, Options{})
				if got := m.DiscoverLegacyRunningTarget(t.Context(), host, Preflight{OS: tc.goos}); got != tc.want {
					t.Fatalf("DiscoverLegacyRunningTarget = %q, want %q", got, tc.want)
				}
			})
		}
	})

	t.Run("DiscoverInstalledPathTarget resolves installable evener on PATH and rejects non-evener", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			output string
			runErr error
			want   string
		}{
			{name: "installable evener on PATH", output: "/usr/local/bin/evener\n", want: "/usr/local/bin/evener"},
			{name: "rejects non-evener basename", output: "/usr/local/bin/evener-dev\n", want: ""},
			{name: "absent from PATH", runErr: errors.New("exit status 1"), want: ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				host := hostreg.Host{Name: "alpha", SSH: "dev@alpha.example"}
				fr := &fakeRunner{runFn: func(_ context.Context, _ []string, _ io.Reader) ([]byte, error) {
					return []byte(tc.output), tc.runErr
				}}
				m := newTestManager(t, testRegistry(t, host), fr, Options{})
				if got := m.DiscoverInstalledPathTarget(t.Context(), host); got != tc.want {
					t.Fatalf("DiscoverInstalledPathTarget = %q, want %q", got, tc.want)
				}
			})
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
				SkipOwnerProbe:  true,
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
			SkipOwnerProbe:  true,
		})
		if !installed {
			t.Fatal("binary install never ran")
		}
		if !errors.Is(err, sshDrop) || errors.Is(err, ErrDeployArtifactUnusable) || errors.Is(err, ErrHostProtocolNewer) {
			t.Fatalf("DeployForOperationWithSpec on post-install SSH drop = %v, want wrapped sshDrop and neither schema refusal", err)
		}
	})
}

func TestInterruptedLegacyDeploymentResumesLegacyPredecessorProof(t *testing.T) {
	for _, via := range []string{"restart-recovery", "ensure-connect"} {
		t.Run(via, func(t *testing.T) {
			host := hostreg.Host{Name: "alpha", SSH: "dev@alpha.example", EvenerPath: "/opt/evener/bin/evener", ConfigPath: "/srv/selected.toml"}
			restarted := false
			stoppedReport := remoteEndpointFixture(host.ConfigPath, "127.0.0.1:19371", "boot-old")
			stoppedReport.HubStateRoot = "/srv/state"
			stoppedReport.State, stoppedReport.Reason, stoppedReport.Running = "stopped", "", nil
			runningReport := remoteEndpointFixture(host.ConfigPath, "127.0.0.1:19371", "boot-new")
			runningReport.HubStateRoot = "/srv/state"
			runningReport.Running.HubStateRoot = "/srv/state"
			runningReport.Running.PID = 5151
			runningReport.Running.Version = "newsha"
			runningReport.Running.StartedAt = time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)

			systemdUnit := "Id=evener-hub.service\nMainPID=4242\nUser=dev\nExecStart={ path=/opt/evener/bin/evener ; argv[]=/opt/evener/bin/evener hub --config=/srv/selected.toml --addr=[::]:0 ; ignore_errors=no ; }\nWorkingDirectory=/srv\n"
			systemdUnitAfter := strings.ReplaceAll(systemdUnit, "MainPID=4242", "MainPID=5151")

			fr := &fakeRunner{
				startFn: goodStartFn(t),
				runFn: func(_ context.Context, argv []string, stdin io.Reader) ([]byte, error) {
					if stdin != nil {
						_, _ = io.Copy(io.Discard, stdin)
					}
					remote := sshRemoteCommand(argv)
					switch {
					case remote == serviceDefinitionRemote(supervisor{kind: supervisorSystemd, label: "evener-hub.service"}):
						return []byte("1234 567\n"), nil
					case strings.Contains(remote, "systemctl show --property=Environment --value"):
						return nil, nil
					case strings.Contains(remote, "systemctl show --property=User,EnvironmentFiles"):
						return []byte("User=dev\nEnvironmentFiles=\nPassEnvironment=\nUnsetEnvironment=\nSetLoginEnvironment=yes\n"), nil
					case strings.Contains(remote, "getent passwd"):
						return []byte("/home/dev\n"), nil
					case strings.Contains(remote, "hub endpoint --json"):
						if restarted {
							return []byte(mustOwnerJSON(t, runningReport)), nil
						}
						return []byte(mustOwnerJSON(t, stoppedReport)), nil
					case strings.Contains(remote, "cat >"):
						return nil, nil
					case strings.Contains(remote, "test -d"):
						return nil, nil
					case strings.Contains(remote, "if test -e"):
						return nil, nil
					case strings.Contains(remote, "launch-check"):
						return launchContract("newsha"), nil
					case strings.Contains(remote, "/environ"):
						return []byte("HOME=/home/dev\x00"), nil
					case classifyRemote(argv) == opUnameKernel:
						return []byte("Linux\n"), nil
					case classifyRemote(argv) == opUnameArch:
						return []byte("x86_64\n"), nil
					case classifyRemote(argv) == opEnvironment:
						return []byte("HOME=/home/dev\nXDG_STATE_HOME=\nXDG_CONFIG_HOME=\n"), nil
					case classifyRemote(argv) == opUserID:
						return []byte("1000\n"), nil
					case strings.Contains(remote, "systemctl restart"):
						restarted = true
						return nil, nil
					case strings.Contains(remote, "/proc/locks"), strings.Contains(remote, "fdinfo"):
						if restarted {
							return []byte("5151"), nil
						}
						return []byte("4242"), nil
					case strings.Contains(remote, "boot_id"):
						if restarted {
							return []byte("kernel-boot\n12600\n"), nil
						}
						return []byte("kernel-boot\n12500\n"), nil
					case strings.Contains(remote, "ps -o user="):
						return []byte("dev\n"), nil
					case strings.Contains(remote, "/cmdline"):
						return []byte("/opt/evener/bin/evener\x00hub\x00--config=/srv/selected.toml\x00--addr=[::]:0\x00"), nil
					case strings.Contains(remote, "/cwd"):
						return []byte("/srv\n"), nil
					case strings.Contains(remote, "evener_resolve"):
						return []byte("/opt/evener/bin/evener\n"), nil
					case strings.Contains(remote, "systemctl list-units --type=service"):
						return []byte("evener-hub.service loaded active running Evener Hub\n"), nil
					case strings.Contains(remote, "systemctl --user list-units"):
						return []byte(""), nil
					case strings.Contains(remote, "systemctl show --property=Id,MainPID"):
						if restarted {
							return []byte(systemdUnitAfter), nil
						}
						return []byte(systemdUnit), nil
					case strings.Contains(remote, "pwd -P"):
						return []byte("/srv\n"), nil
					case strings.Contains(remote, "cat /proc/"):
						return []byte("0::/system.slice/evener-hub.service\n"), nil
					case strings.Contains(remote, "/api/health"):
						return []byte(`{"version":"newsha","mobile_api_version":1,"hub_addr":"127.0.0.1:19371","started_at":"2026-10-16T12:00:00Z"}`), nil
					default:
						return nil, fmt.Errorf("unexpected remote command: %s", remote)
					}
				},
			}
			reg := testRegistry(t, host)
			host, _ = reg.Get(host.Name)
			m := newTestManager(t, reg, fr, Options{
				controllerVersionOverride: "newsha",
				BuildBinary:               writeStageBinary,
				sleep:                     func(context.Context, time.Duration) error { return nil },
			})
			recordConnectionOperations(t, m)

			// Step 1: Legacy deploy installs and acknowledges the new binary, then SSH drops before restart runs.
			_, _, err := m.DeployForOperationWithSpec(t.Context(), host, Preflight{OS: "linux", Arch: "amd64", Home: "/home/dev"}, true, nil, nil, DeployTargetSpec{
				TargetPath:             host.EvenerPath,
				ExpectedVersion:        "newsha",
				SkipOwnerProbe:         true,
				AllowLegacyPredecessor: true,
			})
			if err != nil {
				t.Fatalf("DeployForOperationWithSpec: %v", err)
			}

			// Step 2: Resume through Restart recovery or Connect (Ensure). Both must reuse
			// legacy predecessor proof to resolve the flock-only systemd service instead of
			// treating the stopped endpoint report as a stopped root and refusing the live service.
			if via == "restart-recovery" {
				holder := attachUnderGateCaller()
				release, err := m.TryAcquire(host.Name, holder)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				res, err := m.RecoverDeploymentForRestart(t.Context(), host, holder, nil)
				if err != nil || res == nil || !restarted {
					t.Fatalf("RecoverDeploymentForRestart = (%+v, %v, restarted=%t), want completed legacy systemd restart", res, err, restarted)
				}
			} else {
				ch, err := m.Ensure(t.Context(), host.Name)
				if err != nil || ch == nil || !restarted {
					t.Fatalf("Ensure after interrupted legacy deploy = (%v, %v, restarted=%t), want completed legacy systemd restart and attach", ch, err, restarted)
				}
				t.Cleanup(func() { _ = ch.Close() })
			}
		})
	}
}

func TestInterruptedCrossPlatformLegacyInstallerResumesWhenReleaseInstalledOnDisk(t *testing.T) {
	origChannel, origTag, origSHA, origDirty := buildinfo.Channel, buildinfo.ReleaseTag, buildinfo.GitSHA, buildinfo.GitDirty
	t.Cleanup(func() {
		buildinfo.Channel, buildinfo.ReleaseTag, buildinfo.GitSHA, buildinfo.GitDirty = origChannel, origTag, origSHA, origDirty
	})
	buildinfo.Channel, buildinfo.ReleaseTag, buildinfo.GitSHA, buildinfo.GitDirty = "release", "v1.2.3", "1234567", ""

	for _, tc := range []struct {
		name         string
		via          string
		diskUpgraded bool
		wantErr      error
	}{
		{name: "restart-recovery acknowledges verified release on disk and resumes legacy restart", via: "restart-recovery", diskUpgraded: true},
		{name: "ensure-connect acknowledges verified release on disk and resumes legacy restart", via: "ensure-connect", diskUpgraded: true},
		{name: "unverified old binary on disk keeps errRetainedInstaller refusal", via: "restart-recovery", diskUpgraded: false, wantErr: errRetainedInstaller},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origChannel, origDirty, origTag := buildinfo.Channel, buildinfo.GitDirty, buildinfo.ReleaseTag
			t.Cleanup(func() { buildinfo.Channel, buildinfo.GitDirty, buildinfo.ReleaseTag = origChannel, origDirty, origTag })
			buildinfo.Channel, buildinfo.GitDirty, buildinfo.ReleaseTag = "release", "", "v0.4.0"

			const releaseVersion = "abc1234"
			const (
				remoteOS   = "linux"
				remoteArch = "amd64"
				unameOS    = "Linux"
				unameArch  = "x86_64"
			)
			host := hostreg.Host{Name: "alpha", SSH: "dev@alpha.example", EvenerPath: "/opt/evener/bin/evener", ConfigPath: "/srv/selected.toml"}
			restarted := false
			dropInstaller := true
			stoppedReport := remoteEndpointFixture(host.ConfigPath, "127.0.0.1:19371", "boot-old")
			stoppedReport.HubStateRoot = "/srv/state"
			stoppedReport.State, stoppedReport.Reason, stoppedReport.Running = "stopped", "", nil
			runningReport := remoteEndpointFixture(host.ConfigPath, "127.0.0.1:19371", "boot-new")
			runningReport.HubStateRoot = "/srv/state"
			runningReport.Running.HubStateRoot = "/srv/state"
			runningReport.Running.PID = 5151
			runningReport.Running.Version = releaseVersion
			runningReport.Running.StartedAt = time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)

			systemdUnit := "Id=evener-hub.service\nMainPID=4242\nUser=dev\nExecStart={ path=/opt/evener/bin/evener ; argv[]=/opt/evener/bin/evener hub --config=/srv/selected.toml --addr=[::]:0 ; ignore_errors=no ; }\nWorkingDirectory=/srv\n"
			systemdUnitAfter := strings.ReplaceAll(systemdUnit, "MainPID=4242", "MainPID=5151")

			fr := &fakeRunner{
				startFn: goodStartFn(t),
				runFn: func(_ context.Context, argv []string, stdin io.Reader) ([]byte, error) {
					if stdin != nil {
						_, _ = io.Copy(io.Discard, stdin)
					}
					remote := sshRemoteCommand(argv)
					switch {
					case remote == serviceDefinitionRemote(supervisor{kind: supervisorSystemd, label: "evener-hub.service"}):
						return []byte("1234 567\n"), nil
					case strings.Contains(remote, "systemctl show --property=Environment --value"):
						return nil, nil
					case strings.Contains(remote, "systemctl show --property=User,EnvironmentFiles"):
						return []byte("User=dev\nEnvironmentFiles=\nPassEnvironment=\nUnsetEnvironment=\nSetLoginEnvironment=yes\n"), nil
					case strings.Contains(remote, "getent passwd"):
						return []byte("/home/dev\n"), nil
					case strings.Contains(remote, "hub endpoint --json"):
						if restarted {
							return []byte(mustOwnerJSON(t, runningReport)), nil
						}
						return []byte(mustOwnerJSON(t, stoppedReport)), nil
					case strings.Contains(remote, "EVENER_INSTALL_VERSION="):
						if dropInstaller {
							dropInstaller = false
							return nil, errors.New("ssh reply dropped right after install.sh replaced binary")
						}
						return nil, nil
					case strings.Contains(remote, "launch-check"):
						if !dropInstaller && tc.diskUpgraded {
							return launchContract(releaseVersion), nil
						}
						return []byte(fmt.Sprintf(`{"protocol":%q,"version":"oldsha","launch_flags":["api-log"]}`, appwire.ProtocolVersion)), nil
					case strings.Contains(remote, "/environ"):
						return []byte("HOME=/home/dev\x00"), nil
					case classifyRemote(argv) == opUnameKernel:
						return []byte(unameOS + "\n"), nil
					case classifyRemote(argv) == opUnameArch:
						return []byte(unameArch + "\n"), nil
					case classifyRemote(argv) == opEnvironment:
						return []byte("HOME=/home/dev\nXDG_STATE_HOME=\nXDG_CONFIG_HOME=\n"), nil
					case classifyRemote(argv) == opUserID:
						return []byte("1000\n"), nil
					case strings.Contains(remote, "systemctl restart"):
						restarted = true
						return nil, nil
					case strings.Contains(remote, "/proc/locks"), strings.Contains(remote, "fdinfo"):
						if restarted {
							return []byte("5151"), nil
						}
						return []byte("4242"), nil
					case strings.Contains(remote, "boot_id"):
						if restarted {
							return []byte("kernel-boot\n12600\n"), nil
						}
						return []byte("kernel-boot\n12500\n"), nil
					case strings.Contains(remote, "ps -o user="):
						return []byte("dev\n"), nil
					case strings.Contains(remote, "/cmdline"):
						return []byte("/opt/evener/bin/evener\x00hub\x00--config=/srv/selected.toml\x00--addr=[::]:0\x00"), nil
					case strings.Contains(remote, "/cwd"):
						return []byte("/srv\n"), nil
					case strings.Contains(remote, "evener_resolve_alias"):
						return nil, errors.New("not a symlink")
					case strings.Contains(remote, "evener_resolve"):
						return []byte("/opt/evener/bin/evener\n"), nil
					case strings.Contains(remote, "systemctl list-units --type=service"):
						return []byte("evener-hub.service loaded active running Evener Hub\n"), nil
					case strings.Contains(remote, "systemctl --user list-units"):
						return []byte(""), nil
					case strings.Contains(remote, "systemctl show --property=Id,MainPID"):
						if restarted {
							return []byte(systemdUnitAfter), nil
						}
						return []byte(systemdUnit), nil
					case strings.Contains(remote, "pwd -P"):
						return []byte("/srv\n"), nil
					case strings.Contains(remote, "cat /proc/"):
						return []byte("0::/system.slice/evener-hub.service\n"), nil
					case strings.Contains(remote, "/api/health"):
						return fmt.Appendf(nil, `{"version":%q,"mobile_api_version":1,"hub_addr":"127.0.0.1:19371","started_at":"2026-10-16T12:00:00Z"}`, releaseVersion), nil
					default:
						return nil, fmt.Errorf("unexpected remote command: %s", remote)
					}
				},
			}
			reg := testRegistry(t, host)
			host, _ = reg.Get(host.Name)
			m := newTestManager(t, reg, fr, Options{
				controllerVersionOverride: releaseVersion,
				sleep:                     func(context.Context, time.Duration) error { return nil },
			})
			recordConnectionOperations(t, m)

			// Step 1: Installer-channel legacy deploy drops SSH before reply, leaving writeAcknowledged=false.
			_, _, err := m.DeployForOperationWithSpec(t.Context(), host, Preflight{OS: remoteOS, Arch: remoteArch, Home: "/home/dev"}, true, nil, nil, DeployTargetSpec{
				TargetPath:             host.EvenerPath,
				ExpectedVersion:        releaseVersion,
				Channel:                "release",
				SkipOwnerProbe:         true,
				AllowLegacyPredecessor: true,
			})
			if err == nil {
				t.Fatal("expected dropped installer reply error")
			}
			if pending := m.pendingRestart(host.Name); !pending.deployment || pending.writeAcknowledged || !pending.allowLegacyPredecessor {
				t.Fatalf("pending after dropped installer reply = %+v, want unacknowledged legacy deployment", pending)
			}

			// Step 2: Resume via Restart recovery or Connect (Ensure).
			if tc.via == "restart-recovery" {
				holder := attachUnderGateCaller()
				release, err := m.TryAcquire(host.Name, holder)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				res, err := m.RecoverDeploymentForRestart(t.Context(), host, holder, nil)
				if tc.wantErr != nil {
					if !errors.Is(err, tc.wantErr) || restarted {
						t.Fatalf("RecoverDeploymentForRestart = (%+v, %v, restarted=%t), want %v and restarted=false", res, err, restarted, tc.wantErr)
					}
					return
				}
				if err != nil || res == nil || !restarted {
					t.Fatalf("RecoverDeploymentForRestart = (%+v, %v, restarted=%t), want completed legacy systemd restart", res, err, restarted)
				}
			} else {
				ch, err := m.Ensure(t.Context(), host.Name)
				if err != nil || ch == nil || !restarted {
					t.Fatalf("Ensure after dropped cross-platform legacy installer = (%v, %v, restarted=%t), want completed legacy restart and attach", ch, err, restarted)
				}
				t.Cleanup(func() { _ = ch.Close() })
			}
		})
	}
}

func TestInterruptedLegacySelectedRestartRecovery(t *testing.T) {
	for _, tc := range []struct {
		name            string
		via             string // "restart-recovery" or "ensure-connect"
		stateAfterDrop  string // "predecessor-still-live", "predecessor-absent", "successor-running"
		wantRestartCmds int
		wantStartCmds   int
	}{
		{
			name:            "restart-recovery retries systemctl restart when legacy systemd predecessor stays live after SSH drop",
			via:             "restart-recovery",
			stateAfterDrop:  "predecessor-still-live",
			wantRestartCmds: 2, // 1 dropped + 1 retried
		},
		{
			name:            "ensure-connect retries systemctl restart when legacy systemd predecessor stays live after SSH drop",
			via:             "ensure-connect",
			stateAfterDrop:  "predecessor-still-live",
			wantRestartCmds: 2, // 1 dropped + 1 retried
		},
		{
			name:            "absent predecessor keeps start-only recovery",
			via:             "restart-recovery",
			stateAfterDrop:  "predecessor-absent",
			wantRestartCmds: 1, // initial dropped restart
			wantStartCmds:   1, // start-only recovery
		},
		{
			name:            "already-running successor settles without restarting again",
			via:             "restart-recovery",
			stateAfterDrop:  "successor-running",
			wantRestartCmds: 1, // initial dropped restart only
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := hostreg.Host{Name: "alpha", SSH: "dev@alpha.example", EvenerPath: "/opt/evener/bin/evener", ConfigPath: "/srv/selected.toml"}
			phase := "before-drop" // "before-drop" -> "after-drop" -> "recovered"
			restartCalls := 0
			startCalls := 0

			stoppedReport := remoteEndpointFixture(host.ConfigPath, "127.0.0.1:19371", "boot-old")
			stoppedReport.HubStateRoot = "/srv/state"
			stoppedReport.State, stoppedReport.Reason, stoppedReport.Running = "stopped", "", nil
			runningReport := remoteEndpointFixture(host.ConfigPath, "127.0.0.1:19371", "boot-new")
			runningReport.HubStateRoot = "/srv/state"
			runningReport.Running.HubStateRoot = "/srv/state"
			runningReport.Running.PID = 5151
			runningReport.Running.Version = buildinfo.Version()
			runningReport.Running.StartedAt = time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)

			systemdUnitOld := "Id=evener-hub.service\nMainPID=4242\nUser=dev\nExecStart={ path=/opt/evener/bin/evener ; argv[]=/opt/evener/bin/evener hub --config=/srv/selected.toml --addr=[::]:0 ; ignore_errors=no ; }\nWorkingDirectory=/srv\n"
			systemdUnitStopped := strings.ReplaceAll(systemdUnitOld, "MainPID=4242", "MainPID=0")
			systemdUnitNew := strings.ReplaceAll(systemdUnitOld, "MainPID=4242", "MainPID=5151")

			isSuccessorLive := func() bool {
				return phase == "recovered" || (phase == "after-drop" && tc.stateAfterDrop == "successor-running")
			}
			isPredecessorAbsent := func() bool {
				return phase == "after-drop" && tc.stateAfterDrop == "predecessor-absent"
			}

			fr := &fakeRunner{
				startFn: goodStartFn(t),
				runFn: func(_ context.Context, argv []string, stdin io.Reader) ([]byte, error) {
					if stdin != nil {
						_, _ = io.Copy(io.Discard, stdin)
					}
					remote := sshRemoteCommand(argv)
					switch {
					case remote == serviceDefinitionRemote(supervisor{kind: supervisorSystemd, label: "evener-hub.service"}):
						return []byte("1234 567\n"), nil
					case strings.Contains(remote, "systemctl show --property=Environment --value"):
						return nil, nil
					case strings.Contains(remote, "systemctl show --property=User,EnvironmentFiles"):
						return []byte("User=dev\nEnvironmentFiles=\nPassEnvironment=\nUnsetEnvironment=\nSetLoginEnvironment=yes\n"), nil
					case strings.Contains(remote, "getent passwd"):
						return []byte("/home/dev\n"), nil
					case strings.Contains(remote, "hub endpoint --json"):
						if isSuccessorLive() {
							return []byte(mustOwnerJSON(t, runningReport)), nil
						}
						return []byte(mustOwnerJSON(t, stoppedReport)), nil
					case strings.Contains(remote, "launch-check"):
						return launchContract(buildinfo.Version()), nil
					case strings.Contains(remote, "/environ"):
						return []byte("HOME=/home/dev\x00"), nil
					case classifyRemote(argv) == opUnameKernel:
						return []byte("Linux\n"), nil
					case classifyRemote(argv) == opUnameArch:
						return []byte("x86_64\n"), nil
					case classifyRemote(argv) == opEnvironment:
						return []byte("HOME=/home/dev\nXDG_STATE_HOME=\nXDG_CONFIG_HOME=\n"), nil
					case classifyRemote(argv) == opUserID:
						return []byte("1000\n"), nil
					case strings.Contains(remote, "systemctl restart"):
						restartCalls++
						if phase == "before-drop" {
							phase = "after-drop"
							return nil, errors.New("ssh dropped at systemctl restart dispatch")
						}
						phase = "recovered"
						return nil, nil
					case strings.Contains(remote, "systemctl start"):
						startCalls++
						phase = "recovered"
						return nil, nil
					case strings.Contains(remote, "/proc/locks"), strings.Contains(remote, "fdinfo"):
						if isSuccessorLive() {
							return []byte("5151"), nil
						}
						if isPredecessorAbsent() {
							return []byte(""), nil
						}
						return []byte("4242"), nil
					case strings.Contains(remote, "boot_id"):
						if isSuccessorLive() {
							return []byte("kernel-boot\n12600\n"), nil
						}
						return []byte("kernel-boot\n12500\n"), nil
					case strings.Contains(remote, "ps -o user="):
						return []byte("dev\n"), nil
					case strings.Contains(remote, "/cmdline"):
						return []byte("/opt/evener/bin/evener\x00hub\x00--config=/srv/selected.toml\x00--addr=[::]:0\x00"), nil
					case strings.Contains(remote, "/cwd"):
						return []byte("/srv\n"), nil
					case strings.Contains(remote, "evener_resolve"):
						return []byte("/opt/evener/bin/evener\n"), nil
					case strings.Contains(remote, "systemctl list-units --type=service"):
						if isPredecessorAbsent() {
							return []byte("evener-hub.service loaded inactive dead Evener Hub\n"), nil
						}
						return []byte("evener-hub.service loaded active running Evener Hub\n"), nil
					case strings.Contains(remote, "systemctl --user list-units"):
						return []byte(""), nil
					case strings.Contains(remote, "systemctl show --property=Id,MainPID"):
						if isSuccessorLive() {
							return []byte(systemdUnitNew), nil
						}
						if isPredecessorAbsent() {
							return []byte(systemdUnitStopped), nil
						}
						return []byte(systemdUnitOld), nil
					case strings.Contains(remote, "pwd -P"):
						return []byte("/srv\n"), nil
					case strings.Contains(remote, "cat /proc/"):
						return []byte("0::/system.slice/evener-hub.service\n"), nil
					case strings.Contains(remote, "/api/health"):
						return fmt.Appendf(nil, `{"version":%q,"mobile_api_version":1,"hub_addr":"127.0.0.1:19371","started_at":"2026-10-16T12:00:00Z"}`, buildinfo.Version()), nil
					default:
						return nil, fmt.Errorf("unexpected remote command: %s", remote)
					}
				},
			}
			reg := testRegistry(t, host)
			host, _ = reg.Get(host.Name)
			m := newTestManager(t, reg, fr, Options{
				controllerVersionOverride: buildinfo.Version(),
				OwnExecutable:             true,
				sleep:                     func(context.Context, time.Duration) error { return nil },
			})
			recordConnectionOperations(t, m)

			// Step 1: Legacy restart records the live predecessor and drops SSH at dispatch.
			_, err := m.RestartLegacyWithResultForOperation(t.Context(), host, Preflight{OS: "linux", Arch: "amd64", Home: "/home/dev"}, nil)
			if err == nil {
				t.Fatal("expected dropped systemctl restart dispatch error")
			}
			pending := m.pendingRestart(host.Name)
			if pending.selected == nil || !pending.selected.legacyPredecessor || pending.deployment {
				t.Fatalf("pending after dropped legacy restart dispatch = %+v, want selected legacy predecessor with deployment=false", pending)
			}

			// Step 2: Recover via Restart or Connect.
			if tc.via == "restart-recovery" {
				holder := attachUnderGateCaller()
				release, err := m.TryAcquire(host.Name, holder)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				res, err := m.RecoverDeploymentForRestart(t.Context(), host, holder, nil)
				if err != nil || res == nil {
					t.Fatalf("RecoverDeploymentForRestart = (%+v, %v), want completed recovery", res, err)
				}
			} else {
				ch, err := m.Ensure(t.Context(), host.Name)
				if err != nil || ch == nil {
					t.Fatalf("Ensure after dropped legacy restart dispatch = (%v, %v), want completed recovery and attach", ch, err)
				}
				t.Cleanup(func() { _ = ch.Close() })
			}
			if restartCalls != tc.wantRestartCmds || startCalls != tc.wantStartCmds {
				t.Fatalf("systemd calls: restart=%d start=%d, want restart=%d start=%d", restartCalls, startCalls, tc.wantRestartCmds, tc.wantStartCmds)
			}
		})
	}
}

func TestInterruptedDarwinAdHocLegacyRestartRecovery(t *testing.T) {
	for _, tc := range []struct {
		name           string
		via            string // "restart-recovery" or "ensure-connect"
		stateAfterDrop string // "predecessor-exited", "predecessor-still-live"
		wantKillCalls  int
		wantLaunchCmds int
	}{
		{
			name:           "restart-recovery takes start-only path after cached ad-hoc Darwin PID exits",
			via:            "restart-recovery",
			stateAfterDrop: "predecessor-exited",
			wantKillCalls:  1, // initial kill succeeded before SSH dropped
			wantLaunchCmds: 1, // start-only recovery launches replacement
		},
		{
			name:           "ensure-connect takes start-only path after cached ad-hoc Darwin PID exits",
			via:            "ensure-connect",
			stateAfterDrop: "predecessor-exited",
			wantKillCalls:  1,
			wantLaunchCmds: 1,
		},
		{
			name:           "restart-recovery retries kill and relaunch when cached ad-hoc Darwin PID stays live",
			via:            "restart-recovery",
			stateAfterDrop: "predecessor-still-live",
			wantKillCalls:  2, // initial dropped kill + retried kill
			wantLaunchCmds: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const (
				installedLink = "/Users/dev/.local/bin/evener"
				sharedBacking = "/Users/dev/.local/share/evener/bin/evener"
			)
			host := hostreg.Host{Name: "alpha", SSH: "dev@alpha.example", EvenerPath: installedLink, ConfigPath: "/srv/selected.toml"}
			phase := "before-drop" // "before-drop" -> "after-drop" -> "killed" -> "recovered"
			killCalls := 0
			launchCalls := 0

			stoppedReport := remoteEndpointFixture(host.ConfigPath, "127.0.0.1:19371", "boot-old")
			stoppedReport.HubStateRoot = "/srv/state"
			stoppedReport.State, stoppedReport.Reason, stoppedReport.Running = "stopped", "", nil
			runningReport := remoteEndpointFixture(host.ConfigPath, "127.0.0.1:19371", "boot-new")
			runningReport.HubStateRoot = "/srv/state"
			runningReport.Running.HubStateRoot = "/srv/state"
			runningReport.Running.PID = 5151
			runningReport.Running.Version = buildinfo.Version()
			runningReport.Running.StartedAt = time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)

			isOldAlive := func() bool {
				return phase == "before-drop" || (phase == "after-drop" && tc.stateAfterDrop == "predecessor-still-live")
			}
			isSuccessorLive := func() bool {
				return phase == "recovered"
			}

			fr := &fakeRunner{
				startFn: goodStartFn(t),
				runFn: func(_ context.Context, argv []string, stdin io.Reader) ([]byte, error) {
					if stdin != nil {
						_, _ = io.Copy(io.Discard, stdin)
					}
					remote := sshRemoteCommand(argv)
					switch {
					case strings.Contains(remote, "hub endpoint --json"):
						if isSuccessorLive() {
							return []byte(mustOwnerJSON(t, runningReport)), nil
						}
						return []byte(mustOwnerJSON(t, stoppedReport)), nil
					case strings.Contains(remote, "launch-check"):
						return launchContract(buildinfo.Version()), nil
					case classifyRemote(argv) == opUnameKernel:
						return []byte("Darwin\n"), nil
					case classifyRemote(argv) == opUnameArch:
						return []byte("arm64\n"), nil
					case classifyRemote(argv) == opEnvironment:
						return []byte("HOME=/Users/dev\nXDG_STATE_HOME=\nXDG_CONFIG_HOME=\n"), nil
					case classifyRemote(argv) == opUserID:
						return []byte("501\n"), nil
					case remote == "launchctl list":
						return []byte(""), nil
					case remote == "ps -A -o pid=,user=,command=":
						if isOldAlive() {
							return []byte("4242 dev evener hub --config=/srv/selected.toml --addr=[::]:0\n"), nil
						}
						return []byte(""), nil
					case remote == processAliveRemote("4242"):
						if isOldAlive() {
							return []byte(pidAliveMarker + "\n"), nil
						}
						return []byte(pidGoneMarker + "\n"), nil
					case remote == "ps -p 4242 -o lstart=":
						if !isOldAlive() {
							return nil, errors.New("exit status 1")
						}
						return []byte("Fri Oct 16 10:00:00 2026\n"), nil
					case remote == "ps -p 5151 -o lstart=":
						return []byte("Fri Oct 16 12:00:00 2026\n"), nil
					case remote == "ps -o user= -p 4242", remote == "ps -o user= -p 5151":
						return []byte("dev\n"), nil
					case remote == hubArgvRemote("4242"), remote == hubArgvRemote("5151"):
						return []byte(""), nil
					case remote == "ps -p 4242 -ww -o command=":
						return []byte("evener hub --config=/srv/selected.toml --addr=[::]:0\n"), nil
					case remote == "ps -p 5151 -ww -o command=":
						return []byte(installedLink + " hub --config=/srv/selected.toml --addr=[::]:0\n"), nil
					case remote == "lsof -a -p 4242 -d cwd -Fn":
						return []byte("p4242\nfcwd\nn/srv\n"), nil
					case remote == "lsof -a -p 5151 -d cwd -Fn":
						return []byte("p5151\nfcwd\nn/srv\n"), nil
					case remote == "lsof -a -p 4242 -d txt -F pftn":
						return []byte("p4242\nftxt\ntREG\nn" + sharedBacking + "\nftxt\ntREG\nn/usr/lib/dyld\n"), nil
					case remote == "lsof -p 4242 -a -d 1,2":
						return []byte(""), nil
					case remote == darwinEnvironmentRemote("4242"), remote == darwinEnvironmentRemote("5151"):
						return []byte("HOME=/Users/dev\x00"), nil
					case strings.Contains(remote, "stat -f '%d %i'") && strings.Contains(remote, "hub.lock"):
						return []byte("16777234 777\n"), nil
					case remote == "lsof -a -p 4242 -F pftDi":
						return []byte("p4242\nf3\ntREG\nD0x1000012\ni777\n"), nil
					case strings.Contains(remote, "evener_resolve"):
						return []byte(sharedBacking + "\n"), nil
					case strings.Contains(remote, "pwd -P"):
						return []byte("/srv\n"), nil
					case strings.Contains(remote, "kill -- 4242"), strings.Contains(remote, "kill -TERM -- 4242"):
						killCalls++
						if phase == "before-drop" {
							phase = "after-drop"
							return nil, errors.New("ssh dropped right after kill signal")
						}
						phase = "killed"
						return nil, nil
					case strings.Contains(remote, "nohup ") && strings.Contains(remote, installedLink):
						launchCalls++
						phase = "recovered"
						return nil, nil
					case strings.Contains(remote, "/api/health"):
						return fmt.Appendf(nil, `{"version":%q,"mobile_api_version":1,"hub_addr":"127.0.0.1:19371","started_at":"2026-10-16T12:00:00Z"}`, buildinfo.Version()), nil
					default:
						return nil, fmt.Errorf("unexpected remote command: %s", remote)
					}
				},
			}
			reg := testRegistry(t, host)
			host, _ = reg.Get(host.Name)
			m := newTestManager(t, reg, fr, Options{
				controllerVersionOverride: buildinfo.Version(),
				OwnExecutable:             true,
				sleep:                     func(context.Context, time.Duration) error { return nil },
			})
			recordConnectionOperations(t, m)

			// Step 1: Ad-hoc Darwin legacy restart records witness pid 4242 and drops SSH at stop.
			_, err := m.RestartLegacyWithResultForOperation(t.Context(), host, Preflight{OS: "darwin", Arch: "arm64", UID: "501", Home: "/Users/dev"}, nil)
			if err == nil {
				t.Fatal("expected dropped ad-hoc Darwin stop error")
			}
			pending := m.pendingRestart(host.Name)
			if pending.selected == nil || !pending.selected.legacyPredecessor || pending.selected.supervisor.kind != supervisorNone || pending.deployment {
				t.Fatalf("pending after dropped Darwin ad-hoc stop = %+v, want ad-hoc legacy predecessor", pending)
			}

			// Step 2: Recover via Restart or Connect.
			if tc.via == "restart-recovery" {
				holder := attachUnderGateCaller()
				release, err := m.TryAcquire(host.Name, holder)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				res, err := m.RecoverDeploymentForRestart(t.Context(), host, holder, nil)
				if err != nil || res == nil {
					t.Fatalf("RecoverDeploymentForRestart = (%+v, %v), want completed recovery", res, err)
				}
			} else {
				ch, err := m.Ensure(t.Context(), host.Name)
				if err != nil || ch == nil {
					t.Fatalf("Ensure after dropped Darwin ad-hoc stop = (%v, %v), want completed recovery and attach", ch, err)
				}
				t.Cleanup(func() { _ = ch.Close() })
			}
			if killCalls != tc.wantKillCalls || launchCalls != tc.wantLaunchCmds {
				t.Fatalf("ad-hoc Darwin recovery calls: kill=%d launch=%d, want kill=%d launch=%d", killCalls, launchCalls, tc.wantKillCalls, tc.wantLaunchCmds)
			}
		})
	}
}

func TestInterruptedSamePlatformLegacyPushReplaysOnEnsureConnect(t *testing.T) {
	for _, tc := range []struct {
		name         string
		diskNewer    bool
		wantErr      error
		wantReplaced bool
	}{
		{
			name:         "ensure-connect replays pending legacy push when old schema-0 binary remains on disk",
			wantReplaced: true,
		},
		{
			name:         "ensure-connect refuses if another controller upgraded disk to a newer protocol",
			diskNewer:    true,
			wantErr:      ErrHostProtocolNewer,
			wantReplaced: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := hostreg.Host{Name: "alpha", SSH: "dev@alpha.example", EvenerPath: "/opt/evener/bin/evener", ConfigPath: "/srv/selected.toml"}
			dropWrite := true
			installedNew := false
			restarted := false

			stoppedReport := remoteEndpointFixture(host.ConfigPath, "127.0.0.1:19371", "boot-old")
			stoppedReport.HubStateRoot = "/srv/state"
			stoppedReport.State, stoppedReport.Reason, stoppedReport.Running = "stopped", "", nil
			runningReport := remoteEndpointFixture(host.ConfigPath, "127.0.0.1:19371", "boot-new")
			runningReport.HubStateRoot = "/srv/state"
			runningReport.Running.HubStateRoot = "/srv/state"
			runningReport.Running.PID = 5151
			runningReport.Running.Version = buildinfo.Version()
			runningReport.Running.StartedAt = time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)

			systemdUnitOld := "Id=evener-hub.service\nMainPID=4242\nUser=dev\nExecStart={ path=/opt/evener/bin/evener ; argv[]=/opt/evener/bin/evener hub --config=/srv/selected.toml --addr=[::]:0 ; ignore_errors=no ; }\nWorkingDirectory=/srv\n"
			systemdUnitNew := strings.ReplaceAll(systemdUnitOld, "MainPID=4242", "MainPID=5151")

			fr := &fakeRunner{
				startFn: goodStartFn(t),
				runFn: func(_ context.Context, argv []string, stdin io.Reader) ([]byte, error) {
					if stdin != nil {
						_, _ = io.Copy(io.Discard, stdin)
					}
					remote := sshRemoteCommand(argv)
					switch {
					case remote == serviceDefinitionRemote(supervisor{kind: supervisorSystemd, label: "evener-hub.service"}):
						return []byte("1234 567\n"), nil
					case strings.Contains(remote, "systemctl show --property=Environment --value"):
						return nil, nil
					case strings.Contains(remote, "systemctl show --property=User,EnvironmentFiles"):
						return []byte("User=dev\nEnvironmentFiles=\nPassEnvironment=\nUnsetEnvironment=\nSetLoginEnvironment=yes\n"), nil
					case strings.Contains(remote, "getent passwd"):
						return []byte("/home/dev\n"), nil
					case strings.Contains(remote, "hub endpoint --json"):
						if restarted {
							return []byte(mustOwnerJSON(t, runningReport)), nil
						}
						return []byte(mustOwnerJSON(t, stoppedReport)), nil
					case strings.Contains(remote, "launch-check"):
						if installedNew {
							return launchContract(buildinfo.Version()), nil
						}
						if !dropWrite && tc.diskNewer {
							if strings.Contains(remote, "--protocol") {
								return []byte("unsupported appwire protocol"), errors.New("exit status 1")
							}
							return []byte(`{"hub_endpoint_schema":1,"protocol":"evener-appwire-v99","version":"future","launch_flags":["api-log"]}`), nil
						}
						// Old v0.3.15 binary on disk omits hub_endpoint_schema (schema 0).
						return []byte(fmt.Sprintf(`{"protocol":%q,"version":"oldsha","launch_flags":["api-log"]}`, appwire.ProtocolVersion)), nil
					case strings.Contains(remote, "test -d"), strings.Contains(remote, "if test -e"):
						return nil, nil
					case strings.Contains(remote, "cat >"):
						if dropWrite {
							dropWrite = false
							return nil, errors.New("ssh dropped before atomic rename")
						}
						installedNew = true
						return nil, nil
					case strings.Contains(remote, "/environ"):
						return []byte("HOME=/home/dev\x00"), nil
					case classifyRemote(argv) == opUnameKernel:
						return []byte("Linux\n"), nil
					case classifyRemote(argv) == opUnameArch:
						return []byte("x86_64\n"), nil
					case classifyRemote(argv) == opEnvironment:
						return []byte("HOME=/home/dev\nXDG_STATE_HOME=\nXDG_CONFIG_HOME=\n"), nil
					case classifyRemote(argv) == opUserID:
						return []byte("1000\n"), nil
					case strings.Contains(remote, "systemctl restart"):
						restarted = true
						return nil, nil
					case strings.Contains(remote, "/proc/locks"), strings.Contains(remote, "fdinfo"):
						if restarted {
							return []byte("5151"), nil
						}
						return []byte("4242"), nil
					case strings.Contains(remote, "boot_id"):
						if restarted {
							return []byte("kernel-boot\n12600\n"), nil
						}
						return []byte("kernel-boot\n12500\n"), nil
					case strings.Contains(remote, "ps -o user="):
						return []byte("dev\n"), nil
					case strings.Contains(remote, "/cmdline"):
						return []byte("/opt/evener/bin/evener\x00hub\x00--config=/srv/selected.toml\x00--addr=[::]:0\x00"), nil
					case strings.Contains(remote, "/cwd"):
						return []byte("/srv\n"), nil
					case strings.Contains(remote, "evener_resolve"):
						return []byte("/opt/evener/bin/evener\n"), nil
					case strings.Contains(remote, "systemctl list-units --type=service"):
						return []byte("evener-hub.service loaded active running Evener Hub\n"), nil
					case strings.Contains(remote, "systemctl --user list-units"):
						return []byte(""), nil
					case strings.Contains(remote, "systemctl show --property=Id,MainPID"):
						if restarted {
							return []byte(systemdUnitNew), nil
						}
						return []byte(systemdUnitOld), nil
					case strings.Contains(remote, "pwd -P"):
						return []byte("/srv\n"), nil
					case strings.Contains(remote, "cat /proc/"):
						return []byte("0::/system.slice/evener-hub.service\n"), nil
					case strings.Contains(remote, "/api/health"):
						return fmt.Appendf(nil, `{"version":%q,"mobile_api_version":1,"hub_addr":"127.0.0.1:19371","started_at":"2026-10-16T12:00:00Z"}`, buildinfo.Version()), nil
					default:
						return nil, fmt.Errorf("unexpected remote command: %s", remote)
					}
				},
			}
			reg := testRegistry(t, host)
			host, _ = reg.Get(host.Name)
			m := newTestManager(t, reg, fr, Options{
				controllerVersionOverride: buildinfo.Version(),
				BuildBinary:               writeStageBinary,
				sleep:                     func(context.Context, time.Duration) error { return nil },
			})
			recordConnectionOperations(t, m)

			// Step 1: Same-platform legacy push records its target and drops before atomic rename.
			_, _, err := m.DeployForOperationWithSpec(t.Context(), host, Preflight{OS: "linux", Arch: "amd64", Home: "/home/dev"}, true, nil, nil, DeployTargetSpec{
				TargetPath:             host.EvenerPath,
				ExpectedVersion:        buildinfo.Version(),
				SkipOwnerProbe:         true,
				AllowLegacyPredecessor: true,
			})
			if err == nil {
				t.Fatal("expected dropped legacy push error")
			}
			if pending := m.pendingRestart(host.Name); !pending.deployment || pending.writeAcknowledged || !pending.allowLegacyPredecessor || pending.selected != nil {
				t.Fatalf("pending after dropped legacy push = %+v, want unacknowledged legacy push with nil selected owner", pending)
			}

			// Step 2: Connect (Ensure) replays the authorized write and finishes legacy restart.
			ch, err := m.Ensure(t.Context(), host.Name)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) || installedNew || restarted {
					t.Fatalf("Ensure with newer disk = (%v, %v, installed=%t, restarted=%t), want %v without mutation", ch, err, installedNew, restarted, tc.wantErr)
				}
				return
			}
			if err != nil || ch == nil || !installedNew || !restarted {
				t.Fatalf("Ensure after dropped legacy push = (%v, %v, installed=%t, restarted=%t), want replayed push, legacy restart, and attach", ch, err, installedNew, restarted)
			}
			t.Cleanup(func() { _ = ch.Close() })
		})
	}
}
