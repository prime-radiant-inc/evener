package sshconn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/internal/testswap"
)

// The executable on disk can drift independently of the process serving the hub.
type recoveryExecutable struct {
	version    string
	protocol   string
	flags      []string
	missing    error
	unreadable bool
}

func recoveryBuild(version string) recoveryExecutable {
	return recoveryExecutable{version: version, protocol: appwire.ProtocolVersion, flags: []string{"api-log"}}
}

func (e *recoveryExecutable) launchCheck(int) ([]byte, error) {
	if e.missing != nil {
		return nil, e.missing
	}
	if e.unreadable {
		return []byte("unreadable launch contract"), nil
	}
	return json.Marshal(map[string]any{"hub_endpoint_schema": 1, "protocol": e.protocol, "version": e.version, "launch_flags": e.flags})
}

func preflightRecoveryHost(t *testing.T, fr *fakeRunner, controller string, deployDisabled bool) (*Manager, hostreg.Host, Preflight) {
	t.Helper()
	host := hostreg.Host{Name: "alpha", SSH: "alpha.example", EvenerPath: "/opt/evener/bin/evener"}
	m := newTestManager(t, testRegistry(t, host), fr, Options{
		DeployDisabled: deployDisabled, controllerVersionOverride: controller,
		BuildBinary: writeStageBinary, sleep: func(context.Context, time.Duration) error { return nil },
	})
	host = registeredTestHost(t, m, host)
	recordConnectionOperations(t, m)
	facts, err := m.preflight(t.Context(), host)
	if err != nil {
		t.Fatal(err)
	}
	return m, host, facts
}

func TestDeploymentRecoveryRetainsUnverifiedContract(t *testing.T) {
	testswap.Swap(t, &buildinfo.Channel, "snapshot")
	testswap.Swap(t, &buildinfo.GitSHA, "requested-sha")
	absentExit := exitStatus(t, 1)
	for _, approvedRestart := range []bool{false, true} {
		for _, drift := range []string{"protocol", "startup-flag", "unknown", "absent", "restored-contract", "different-build"} {
			t.Run(fmt.Sprintf("restart=%t/%s", approvedRestart, drift), func(t *testing.T) {
				disk := recoveryBuild("host-A")
				served, pin := disk.version, "old-sha"
				started, present := "2026-01-01T00:00:00Z", false
				writes, restarts, bridges := 0, 0, 0
				fr := deployRunner(t, disk.launchCheck, func(int) ([]byte, error) {
					if !present {
						return nil, errors.New("no listener")
					}
					return []byte(fmt.Sprintf(`{"version":%q,"backend_git_sha":%q,"mobile_api_version":1,"hub_addr":"127.0.0.1:9180","started_at":%q}`, served, pin, started)), nil
				})
				run, start := fr.runFn, fr.startFn
				fr.runFn = func(ctx context.Context, argv []string, stdin io.Reader) ([]byte, error) {
					command := strings.Join(argv, " ")
					switch {
					case strings.Contains(command, "cat >"):
						writes++
						disk = recoveryBuild("snapshot")
						if writes == 1 {
							switch drift {
							case "protocol":
								disk.protocol = "incompatible-protocol"
							case "unknown":
								disk.unreadable = true
							case "absent":
								disk.missing = absentExit
							default:
								disk.flags = nil
							}
						}
					case classifyRemote(argv) == opRelaunch:
						restarts++
						present, served, pin, started = true, disk.version, "requested-sha", "2026-01-02T00:00:00Z"
						return nil, nil
					case strings.Contains(command, "if test -e"), strings.Contains(command, "if test -x"):
						return nil, disk.missing
					}
					return run(ctx, argv, stdin)
				}
				fr.startFn = func(ctx context.Context, argv []string, stderr io.Writer) (Stdio, error) {
					bridges++
					if !present {
						return nil, errors.New("no listener")
					}
					return start(ctx, argv, stderr)
				}
				m, host, facts := preflightRecoveryHost(t, fr, "snapshot", false)
				wantErr := ErrLaunchContract
				switch drift {
				case "protocol":
					wantErr = ErrProtocolIncompatible
				case "unknown":
					wantErr = ErrPreflightDecode
				case "absent":
					wantErr = ErrExecutableMissing
				}
				if _, _, err := m.DeployForOperation(t.Context(), host, facts, approvedRestart, nil, nil); !errors.Is(err, wantErr) {
					t.Fatalf("initial post-write validation: %v", err)
				}
				pending := m.pendingRestart(host.Name)
				if !pending.deployment || !pending.writeAcknowledged || pending.restart != approvedRestart || pending.expectedVersion != "snapshot" || pending.expectedGitSHA != "requested-sha" || writes != 1 || restarts != 0 {
					t.Fatalf("unverified deployment: pending=%+v writes=%d restarts=%d", pending, writes, restarts)
				}
				present = false
				settlesInstall := drift == "restored-contract" || drift == "different-build" || drift == "absent"
				wantWrites, wantBridges := 2, 1
				if drift == "restored-contract" || drift == "different-build" {
					disk.flags = []string{"api-log"}
					if drift == "restored-contract" {
						wantWrites = 1
					} else {
						disk.version = "other-C"
					}
				}
				ch, err := m.ensureOnce(t.Context(), host, false)
				if ch != nil {
					defer func(ch *Channel) { _ = ch.Close() }(ch)
				}
				if !approvedRestart && settlesInstall {
					if err == nil || ch != nil || bridges != 1 || writes != wantWrites || restarts != 0 || present || served != "host-A" || started != "2026-01-01T00:00:00Z" || m.pendingRestart(host.Name).active() {
						t.Fatalf("deploy-only settlement started stopped hub: err=%v channel=%v bridges=%d writes=%d restarts=%d present=%t served=%s started=%s pending=%+v", err, ch, bridges, writes, restarts, present, served, started, m.pendingRestart(host.Name))
					}
					wantBridges = 2
				} else if !approvedRestart || drift == "unknown" {
					if !errors.Is(err, wantErr) || ch != nil || bridges != 0 || writes != 1 || restarts != 0 || present || served != "host-A" || started != "2026-01-01T00:00:00Z" || !reflect.DeepEqual(m.pendingRestart(host.Name), pending) {
						t.Fatalf("lost installation ownership: err=%v channel=%v bridges=%d writes=%d restarts=%d present=%t served=%s started=%s pending=%+v, want %+v", err, ch, bridges, writes, restarts, present, served, started, m.pendingRestart(host.Name), pending)
					}
				}
				if !approvedRestart || drift == "unknown" {
					// Only this explicit Restart may promote deploy-only intent to replacement.
					version, restartErr := m.RestartForOperation(t.Context(), host, facts, nil)
					if restartErr != nil || version != "snapshot" {
						t.Fatalf("explicit repair: version=%s err=%v", version, restartErr)
					}
					ch, err = m.ensureOnce(t.Context(), host, false)
					if ch != nil {
						defer func(ch *Channel) { _ = ch.Close() }(ch)
					}
				}
				if err != nil || ch == nil || writes != wantWrites || restarts != 1 || bridges != wantBridges || !present || served != "snapshot" || pin != "requested-sha" || started != "2026-01-02T00:00:00Z" || m.pendingRestart(host.Name).active() {
					t.Fatalf("recovered deployment: err=%v channel=%v writes=%d restarts=%d bridges=%d present=%t served=%s pin=%s started=%s pending=%+v", err, ch, writes, restarts, bridges, present, served, pin, started, m.pendingRestart(host.Name))
				}
			})
		}
	}
}

func TestRestartRecoveryValidatesExecutableBeforeMutation(t *testing.T) {
	testswap.Swap(t, &buildinfo.Channel, "snapshot")
	absentExit := exitStatus(t, 1)
	for _, ingress := range []string{"ensure", "reconnect", "restart"} {
		for _, disabled := range []bool{true, false} {
			for _, drift := range []string{"protocol", "protocol-pinned", "startup-flag", "absent", "unknown", "matching-build", "different-build", "different-build-wrong-live", "different-build-unknown-live", "completed-build"} {
				t.Run(fmt.Sprintf("%s/disabled=%t/%s", ingress, disabled, drift), func(t *testing.T) {
					// Restore the pin only after the manager has joined its reconnect supervisors.
					testswap.Swap(t, &buildinfo.GitSHA, "requested-sha")
					target, controller, expectedPin := "host-A", "controller-B", ""
					if drift == "protocol-pinned" {
						target, controller = "snapshot", "snapshot"
					}
					disk := recoveryBuild(target)
					started, served := "2026-01-01T00:00:00Z", disk.version
					running, effects, writes := false, 0, 0
					fr := deployRunner(t, disk.launchCheck, func(int) ([]byte, error) {
						if !running {
							return nil, errors.New("no listener")
						}
						return []byte(fmt.Sprintf(`{"version":%q,"backend_git_sha":"requested-sha","mobile_api_version":1,"hub_addr":"127.0.0.1:9180","started_at":%q}`, served, started)), nil
					})
					run := fr.runFn
					fr.runFn = func(ctx context.Context, argv []string, stdin io.Reader) ([]byte, error) {
						command := strings.Join(argv, " ")
						switch {
						case classifyRemote(argv) == opRelaunch:
							effects++
							if effects == 1 {
								running = false
								return nil, errors.New("interrupted launch")
							}
							running, served, started = true, disk.version, fmt.Sprintf("2026-01-%02dT00:00:00Z", effects)
							return nil, nil
						case strings.Contains(command, "cat >"), strings.Contains(command, "evener-install.XXXXXX"):
							writes++
						case strings.Contains(command, "if test -e"):
							return nil, disk.missing
						}
						return run(ctx, argv, stdin)
					}
					m, host, facts := preflightRecoveryHost(t, fr, controller, disabled)
					_, err := m.Ensure(t.Context(), host.Name)
					if !errors.Is(err, ErrRestart) {
						t.Fatalf("initial interruption: %v", err)
					}
					pending := m.pendingRestart(host.Name)
					if pending.deployment || !pending.start || pending.expectedVersion != target || pending.expectedGitSHA != expectedPin || effects != 1 || writes != 0 {
						t.Fatalf("launch intent: %+v, effects=%d writes=%d", pending, effects, writes)
					}
					m.opts.controllerVersionOverride = "later-controller"
					buildinfo.GitSHA = "later-pin"
					var wantErr error
					switch drift {
					case "protocol", "protocol-pinned":
						disk.protocol, wantErr = "incompatible-protocol", ErrProtocolIncompatible
					case "startup-flag":
						disk.flags, wantErr = nil, ErrLaunchContract
					case "absent":
						disk.missing, wantErr = absentExit, ErrExecutableMissing
					case "unknown":
						disk.unreadable, wantErr = true, ErrPreflightDecode
					case "different-build":
						disk.version, wantErr = "other-C", ErrVersionMismatch
					case "different-build-wrong-live":
						disk.version, served, wantErr = "other-C", "unrelated-D", ErrVersionMismatch
					case "different-build-unknown-live":
						disk.version, started, wantErr = "other-C", "", ErrVersionMismatch
					case "completed-build":
						running, started = true, "2026-01-02T00:00:00Z"
					}
					beforeRunning, beforeStarted, beforeServed := running, started, served
					connect := func() (*Channel, error) {
						if ingress == "reconnect" {
							return m.ensureOnce(t.Context(), host, false)
						}
						if ingress == "restart" {
							if _, err := m.RestartForOperation(t.Context(), host, facts, nil); err != nil {
								return nil, err
							}
						}
						return m.Ensure(t.Context(), host.Name)
					}
					ch, err := connect()
					if ch != nil {
						defer func() { _ = ch.Close() }()
					}
					wantEffects := 2
					if drift == "completed-build" {
						wantEffects = 1
					}
					if wantErr != nil {
						refusedEffects := 1
						if running != beforeRunning || started != beforeStarted || served != beforeServed {
							t.Fatalf("invalid target mutated process: running=%t started=%s served=%s", running, started, served)
						}
						if !errors.Is(err, wantErr) || ch != nil || effects != refusedEffects || writes != 0 || !reflect.DeepEqual(m.pendingRestart(host.Name), pending) {
							t.Fatalf("unsafe recovery: err=%v channel=%v effects=%d writes=%d pending=%+v, want %+v", err, ch, effects, writes, m.pendingRestart(host.Name), pending)
						}
						disk = recoveryBuild(target)
						running, started, served = false, "2026-01-01T00:00:00Z", target
						ch, err = connect()
						if ch != nil {
							defer func() { _ = ch.Close() }()
						}
					}
					if err != nil || ch == nil || effects != wantEffects || writes != 0 || !running || served != target || started != "2026-01-02T00:00:00Z" || m.pendingRestart(host.Name).active() {
						t.Fatalf("repaired recovery: err=%v channel=%v effects=%d writes=%d running=%t started=%s served=%s pending=%+v", err, ch, effects, writes, running, started, served, m.pendingRestart(host.Name))
					}
				})
			}
		}
	}
}
