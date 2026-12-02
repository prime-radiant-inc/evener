package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostops"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/sshconn"
	"primeradiant.com/evener/internal/hubendpoint"
)

const (
	endpointBuildA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	endpointBuildB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	endpointStartA = "2026-01-01T00:00:00Z"
	endpointStartB = "2026-01-02T00:00:00Z"
	endpointStartC = "2026-01-03T00:00:00Z"
)

// TestHostProvisionDeployAndRestartInPlace exercises the real hubHostManager
// and real sshconn.Manager together through the endpoint-only model: fresh
// provisioning installs and starts a stopped hub via startStoppedHub, Deploy
// pushes a new build and restarts in place via evener/hub/restart, and
// standalone Restart restarts in place over AppWire without process forensics.
func TestHostProvisionDeployAndRestartInPlace(t *testing.T) {
	sha, dirty, channel := buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel
	t.Cleanup(func() { buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel = sha, dirty, channel })
	buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel = endpointBuildA, "", ""

	runner := &endpointRemoteRunner{
		missing:          true,
		missingError:     exitCodeErr(t, 1),
		restartSupported: true,
	}
	m, manager, store, host := newEndpointHub(t, runner, func() string { return buildinfo.Version() })

	// 1. Fresh provisioning: Ensure installs build A and starts the stopped hub.
	if _, err := manager.Ensure(t.Context(), host.Name); err != nil {
		t.Fatalf("fresh provisioning Ensure: %v", err)
	}
	runner.assertState(t, 1, 1, 1, 0, endpointBuildA, endpointStartA)

	// 2. Plan + Deploy build B: pushes build B and restarts in place via evener/hub/restart.
	buildinfo.GitSHA = endpointBuildB
	plan, err := m.Plan(t.Context(), appwire.HostPlanParams{Name: host.Name})
	if err != nil || plan.HostPlanPlanned == nil {
		t.Fatalf("Plan = (%+v, %v), want planned", plan, err)
	}
	deploy, err := m.Deploy(t.Context(), appwire.HostDeployParams{
		Name: host.Name, Token: plan.Token, OperationID: "deploy-b",
	})
	if err != nil {
		t.Fatalf("Deploy admission: %v", err)
	}
	m.cfg.opsWG.Wait()
	assertOpState(t, store, deploy.ID, hostops.StateComplete)
	runner.assertState(t, 2, 2, 1, 1, endpointBuildB, endpointStartB)

	// 3. Standalone Restart: restarts in place via evener/hub/restart.
	restart, err := m.Restart(t.Context(), appwire.HostRestartParams{
		Name: host.Name, Generation: host.Generation, IncarnationID: host.IncarnationID,
		OperationID: "restart-inplace",
	})
	if err != nil {
		t.Fatalf("Restart admission: %v", err)
	}
	m.cfg.opsWG.Wait()
	assertOpState(t, store, restart.ID, hostops.StateComplete)
	runner.assertState(t, 2, 2, 1, 2, endpointBuildB, endpointStartC)
}

// TestHostRestartRecoversStoppedInterruptedDeploy verifies that when a deploy
// write fails and the hub later stops, Restart repairs the interrupted
// deployment on disk and starts the stopped hub via startStoppedHub.
func TestHostRestartRecoversStoppedInterruptedDeploy(t *testing.T) {
	sha, dirty, channel := buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel
	t.Cleanup(func() { buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel = sha, dirty, channel })
	buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel = endpointBuildB, "", ""

	runner := &endpointRemoteRunner{
		diskVersion:      endpointBuildA,
		runningVersion:   endpointBuildA,
		startedAt:        endpointStartA,
		restartSupported: true,
		failFirstWrite:   true,
	}
	m, manager, store, host := newEndpointHub(t, runner, func() string { return endpointBuildB })
	ch, err := manager.Ensure(t.Context(), host.Name)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	plan, err := m.Plan(t.Context(), appwire.HostPlanParams{Name: host.Name})
	if err != nil || plan.HostPlanPlanned == nil {
		t.Fatalf("Plan = (%+v, %v), want planned", plan, err)
	}
	deploy, err := m.Deploy(t.Context(), appwire.HostDeployParams{
		Name: host.Name, Token: plan.Token, OperationID: "interrupted-write",
	})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	m.cfg.opsWG.Wait()
	assertOpState(t, store, deploy.ID, hostops.StateFailed)

	// Simulate the remote hub stopping after the interrupted deploy.
	runner.mu.Lock()
	runner.runningVersion, runner.startedAt = "", ""
	runner.mu.Unlock()
	_ = ch.Close()

	restart, err := m.Restart(t.Context(), appwire.HostRestartParams{
		Name: host.Name, Generation: host.Generation, IncarnationID: host.IncarnationID,
		OperationID: "recover-stopped",
	})
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}
	m.cfg.opsWG.Wait()
	assertOpState(t, store, restart.ID, hostops.StateComplete)
	runner.assertState(t, 2, 2, 1, 0, endpointBuildB, endpointStartB)
}

// TestHostRestartRefusesRunningHubWithoutInPlaceSupport verifies that a running
// remote hub that does not support evener/hub/restart fails cleanly with
// HostDiagnosticCodeOldRemoteBinary rather than scraping /proc or killing it.
func TestHostRestartRefusesRunningHubWithoutInPlaceSupport(t *testing.T) {
	runner := &endpointRemoteRunner{
		diskVersion:      endpointBuildA,
		runningVersion:   endpointBuildA,
		startedAt:        endpointStartA,
		restartSupported: false,
	}
	m, manager, store, host := newEndpointHub(t, runner, func() string { return endpointBuildA })
	if _, err := manager.Ensure(t.Context(), host.Name); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	restart, err := m.Restart(t.Context(), appwire.HostRestartParams{
		Name: host.Name, Generation: host.Generation, IncarnationID: host.IncarnationID,
		OperationID: "restart-no-inplace",
	})
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}
	m.cfg.opsWG.Wait()
	record := assertOpState(t, store, restart.ID, hostops.StateFailed)
	if code := operationDiagnosticCode(t, record); code != appwire.HostDiagnosticCodeOldRemoteBinary {
		t.Fatalf("diagnostic code = %q, want %q", code, appwire.HostDiagnosticCodeOldRemoteBinary)
	}
	runner.assertState(t, 0, 0, 0, 0, endpointBuildA, endpointStartA)
}

// TestHostRestartRejectsFailedLaunchCheckWithoutDeployment verifies that a
// compatible live hub still attaches when its on-disk binary fails launch-check,
// while standalone Restart refuses without mutating the host.
func TestHostRestartRejectsFailedLaunchCheckWithoutDeployment(t *testing.T) {
	runner := &endpointRemoteRunner{
		diskVersion:      endpointBuildB,
		runningVersion:   endpointBuildA,
		startedAt:        endpointStartA,
		launchError:      &sshconn.RunError{Err: exitCodeErr(t, 2)},
		restartSupported: false,
	}
	m, manager, store, host := newEndpointHub(t, runner, func() string { return endpointBuildB })
	ch, err := manager.Ensure(t.Context(), host.Name)
	if err != nil {
		t.Fatalf("compatible Connect despite disk command failure: %v", err)
	}
	var live appwire.HostRunningResponse
	if err := ch.Client().Request(t.Context(), appwire.MethodEvenerHostRunning, appwire.HostRunningParams{}, &live); err != nil {
		t.Fatal(err)
	}
	if live.BuildRevision != endpointBuildA || ch.Preflight().LaunchCheckKnown || ch.Preflight().Version != "" {
		t.Fatalf("live and disk identity: live=%+v disk=%+v", live, ch.Preflight())
	}
	restart, err := m.Restart(t.Context(), appwire.HostRestartParams{
		Name: host.Name, Generation: host.Generation, IncarnationID: host.IncarnationID,
		OperationID: "no-authorized-installation",
	})
	if err != nil {
		t.Fatal(err)
	}
	m.cfg.opsWG.Wait()
	assertOpState(t, store, restart.ID, hostops.StateFailed)
	runner.assertState(t, 0, 0, 0, 0, endpointBuildA, endpointStartA)
}

func exitCodeErr(t *testing.T, code int) error {
	t.Helper()
	err := exec.Command("sh", "-c", "exit "+strconv.Itoa(code)).Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != code {
		t.Fatalf("exit fixture(%d): %v", code, err)
	}
	return err
}

func assertOpState(t *testing.T, store *hostops.Store, id string, want hostops.State) hostops.Record {
	t.Helper()
	record, ok := store.Record(id)
	if !ok {
		t.Fatalf("operation %q not found", id)
	}
	if record.State != want {
		t.Fatalf("operation %q: state=%s result=%+v, want %s", id, record.State, record.Result, want)
	}
	return record
}

func newEndpointHub(t *testing.T, runner *endpointRemoteRunner, artifact func() string) (*hubHostManager, *sshconn.Manager, *hostops.Store, hostreg.Host) {
	t.Helper()
	host := deployTestHost()
	registry, err := hostreg.New([]hostreg.Host{host})
	if err != nil {
		t.Fatal(err)
	}
	host, _ = registry.Get(host.Name)
	store, err := hostops.Open(hostops.StorePath(t.TempDir()), hostops.RetentionPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	manager := sshconn.New(registry, sshconn.Options{
		Runner:      runner,
		Stderr:      io.Discard,
		BackoffBase: 10 * time.Millisecond,
		BuildBinary: func(_ context.Context, _, _, out string) error {
			runner.mu.Lock()
			runner.builds++
			runner.mu.Unlock()
			return os.WriteFile(out, []byte(artifact()), 0o700)
		},
	})
	t.Cleanup(func() { _ = manager.Close() })
	m := newHubHostManager(nil, manager, hubcore.WebConfig{
		RemoteHostOpsStore: store,
		HubBootID:          "endpoint-test-boot",
	}, deployTestConfigPath(t, host), registry, testLogger(t))
	t.Cleanup(func() { m.ShutdownHostOperations(operationsShutdownTimeout) })
	return m, manager, store, host
}

// endpointRemoteRunner models a remote host strictly at the endpoint + AppWire
// boundary: uname, env probe, launch-check, hub endpoint --json, cat > push,
// nohup start, and AppWire bridge (initialize, evener/host/running,
// evener/hub/restart). Any unexpected SSH command fails immediately.
type endpointRemoteRunner struct {
	mu               sync.Mutex
	diskVersion      string
	runningVersion   string
	startedAt        string
	missing          bool
	missingError     error
	launchError      error
	failFirstWrite   bool
	restartSupported bool
	builds           int
	writes           int
	starts           int
	inPlaceRestarts  int
	startTick        int
}

func (r *endpointRemoteRunner) nextStartLocked() string {
	r.startTick++
	switch r.startTick {
	case 1:
		return endpointStartA
	case 2:
		return endpointStartB
	default:
		return fmt.Sprintf("2026-01-%02dT00:00:00Z", r.startTick)
	}
}

func (r *endpointRemoteRunner) assertState(t *testing.T, builds, writes, starts, inPlace int, version, started string) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.builds != builds || r.writes != writes || r.starts != starts || r.inPlaceRestarts != inPlace ||
		r.runningVersion != version || r.startedAt != started {
		t.Fatalf("remote state: builds=%d writes=%d starts=%d inPlace=%d version=%q start=%q, want %d/%d/%d/%d/%q/%q",
			r.builds, r.writes, r.starts, r.inPlaceRestarts, r.runningVersion, r.startedAt,
			builds, writes, starts, inPlace, version, started)
	}
}

func (r *endpointRemoteRunner) Run(ctx context.Context, argv []string, stdin io.Reader) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	command := strings.Join(argv, " ")
	remote := sshRemoteCommand(argv)
	switch {
	case strings.HasSuffix(command, "uname -s"):
		return []byte("Linux\n"), nil
	case strings.HasSuffix(command, "uname -m"):
		return []byte("x86_64\n"), nil
	case strings.HasSuffix(command, "id -u"):
		return []byte("1000\n"), nil
	case remote == hostFixtureEnvironmentProbe:
		return runHostFixtureEnvironmentProbe(ctx, remote, []string{"HOME=/home/ops", "XDG_STATE_HOME=", "XDG_CONFIG_HOME="})
	case strings.Contains(command, "launch-check"):
		if r.launchError != nil {
			return nil, r.launchError
		}
		if r.missing {
			return nil, r.missingError
		}
		return fmt.Appendf(nil, `{"hub_endpoint_schema":1,"protocol":%q,"version":%q,"launch_flags":["api-log"]}`, appwire.ProtocolVersion, r.diskVersion), nil
	case strings.Contains(command, "if test -x"), strings.Contains(command, "if test -e"):
		if r.missing {
			return nil, r.missingError
		}
		return nil, nil
	case strings.Contains(command, "test -d /opt/evener/bin"):
		return nil, nil
	case strings.Contains(command, `"${HOME-}/.local/bin/evener"`):
		return nil, nil
	case strings.Contains(command, "evener_resolve"):
		return []byte("/opt/evener/bin/evener\n"), nil
	case strings.Contains(command, " hub endpoint --json"):
		var report hubendpoint.Report
		if err := json.Unmarshal([]byte(hostFixtureSelectedEndpoint), &report); err != nil {
			return nil, err
		}
		report.ConfigPath = "/home/ops/.config/evener/hub.toml"
		report.HubStateRoot = "/home/ops/.local/state/evener"
		report.ConfiguredListenAddr = "127.0.0.1:9180"
		if r.runningVersion == "" {
			report.State, report.Running = "stopped", nil
		} else {
			report.State = "running"
			report.Running.ConfigPath = report.ConfigPath
			report.Running.HubStateRoot = report.HubStateRoot
			report.Running.RequestedListenAddr = report.ConfiguredListenAddr
			report.Running.BoundAddr = report.ConfiguredListenAddr
			report.Running.LocalURL = "http://127.0.0.1:9180"
			report.Running.LoopbackURL = "http://127.0.0.1:9180"
			report.Running.Version = r.runningVersion
			report.Running.BackendGitSHA = r.runningVersion
			report.Running.StartedAt, _ = time.Parse(time.RFC3339, r.startedAt)
		}
		return json.Marshal(report)
	case strings.Contains(command, "nohup"):
		r.starts++
		r.runningVersion = r.diskVersion
		if r.startedAt == "" {
			if r.startTick == 0 && r.diskVersion == endpointBuildB {
				r.startTick = 1
			}
			r.startedAt = r.nextStartLocked()
		}
		return nil, nil
	case strings.Contains(command, "cat >"):
		r.writes++
		if r.writes == 1 && r.failFirstWrite {
			return nil, errors.New("interrupted transport")
		}
		data, err := io.ReadAll(stdin)
		if err != nil {
			return nil, err
		}
		r.diskVersion = string(data)
		r.missing = false
		return nil, nil
	default:
		return nil, fmt.Errorf("unexpected remote command: %v", argv)
	}
}

func (r *endpointRemoteRunner) Start(context.Context, []string, io.Writer) (sshconn.Stdio, error) {
	r.mu.Lock()
	present := r.runningVersion != ""
	r.mu.Unlock()
	if !present {
		return nil, errors.New("no listener")
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	stdio := &probeFakeStdio{inW: inW, outR: outR, inR: inR, outW: outW, waitDone: make(chan struct{})}
	go func() {
		server := appwire.NewStreamTransport(&probeStream{in: outW, out: inR})
		defer func() { _ = server.Close() }()
		for {
			msg, err := server.Recv(context.Background())
			if err != nil {
				return
			}
			if msg.Request == nil {
				continue
			}
			var response appwire.Message
			dropAfter := false
			switch msg.Request.Method {
			case appwire.MethodInitialize:
				response = appwire.ResponseMessage(msg.Request.ID, appwire.InitializeResponse{
					ProtocolVersion: appwire.ProtocolVersion,
					SourceID:        "local",
				})
			case appwire.MethodEvenerHostRunning:
				r.mu.Lock()
				resp := appwire.HostRunningResponse{
					BuildRevision:      r.runningVersion,
					Healthy:            true,
					ProcessStartTime:   r.startedAt,
					LaunchPath:         "/opt/evener/bin/evener",
					ResolvedLaunchPath: "/opt/evener/bin/evener",
					RestartSupported:   r.restartSupported,
				}
				r.mu.Unlock()
				response = appwire.ResponseMessage(msg.Request.ID, resp)
			case appwire.MethodEvenerHubRestart:
				r.mu.Lock()
				if !r.restartSupported {
					r.mu.Unlock()
					response = appwire.ErrorMessage(msg.Request.ID, appwire.MethodNotFound(msg.Request.Method))
					break
				}
				current := r.runningVersion
				r.inPlaceRestarts++
				r.runningVersion = r.diskVersion
				r.startedAt = r.nextStartLocked()
				target := r.runningVersion
				r.mu.Unlock()
				response = appwire.ResponseMessage(msg.Request.ID, appwire.HubRestartResponse{
					Restarting:     true,
					CurrentVersion: current,
					TargetVersion:  target,
				})
				dropAfter = true
			default:
				response = appwire.ErrorMessage(msg.Request.ID, appwire.MethodNotFound(msg.Request.Method))
			}
			if err := server.Send(context.Background(), response); err != nil {
				return
			}
			if dropAfter {
				_ = stdio.Kill()
				return
			}
		}
	}()
	return stdio, nil
}
