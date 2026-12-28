package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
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
	"primeradiant.com/evener/internal/testwait"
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
	f := newRestartRecoveryFixture(t, runner, buildinfo.Version)

	// 1. Fresh provisioning: Ensure installs build A and starts the stopped hub.
	if _, err := f.manager.Ensure(t.Context(), f.host.Name); err != nil {
		t.Fatalf("fresh provisioning Ensure: %v", err)
	}
	f.runner.assertState(t, 1, 1, 1, 0, endpointBuildA, endpointStartA)

	// 2. Plan + Deploy build B: pushes build B and restarts in place via evener/hub/restart.
	buildinfo.GitSHA = endpointBuildB
	plan, err := f.m.Plan(t.Context(), appwire.HostPlanParams{Name: f.host.Name})
	if err != nil || plan.HostPlanPlanned == nil {
		t.Fatalf("Plan = (%+v, %v), want planned", plan, err)
	}
	deploy, err := f.m.Deploy(t.Context(), appwire.HostDeployParams{
		Name: f.host.Name, Token: plan.Token, OperationID: "deploy-b",
	})
	if err != nil {
		t.Fatalf("Deploy admission: %v", err)
	}
	f.m.cfg.opsWG.Wait()
	assertOpState(t, f.store, deploy.ID, hostops.StateComplete)
	f.runner.assertState(t, 2, 2, 1, 1, endpointBuildB, endpointStartB)

	// 3. Standalone Restart: restarts in place via evener/hub/restart.
	restart := admitRestartWhenGateFree(t, f.m, appwire.HostRestartParams{
		Name: f.host.Name, Generation: f.host.Generation, IncarnationID: f.host.IncarnationID,
		OperationID: "restart-inplace",
	})
	f.m.cfg.opsWG.Wait()
	assertOpState(t, f.store, restart.ID, hostops.StateComplete)
	f.runner.assertState(t, 2, 2, 1, 2, endpointBuildB, endpointStartC)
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
	f := newRestartRecoveryFixture(t, runner, func() string { return endpointBuildB })
	ch, err := f.manager.Ensure(t.Context(), f.host.Name)
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	plan, err := f.m.Plan(t.Context(), appwire.HostPlanParams{Name: f.host.Name})
	if err != nil || plan.HostPlanPlanned == nil {
		t.Fatalf("Plan = (%+v, %v), want planned", plan, err)
	}
	deploy, err := f.m.Deploy(t.Context(), appwire.HostDeployParams{
		Name: f.host.Name, Token: plan.Token, OperationID: "interrupted-write",
	})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	f.m.cfg.opsWG.Wait()
	assertOpState(t, f.store, deploy.ID, hostops.StateFailed)

	// Simulate the remote hub stopping after the interrupted deploy.
	f.runner.mu.Lock()
	f.runner.runningVersion, f.runner.startedAt = "", ""
	f.runner.mu.Unlock()
	_ = ch.Close()
	waitHostDetachedAndQuiescent(t, f.m, f.manager, f.host.Name)

	restart := admitRestartWhenGateFree(t, f.m, appwire.HostRestartParams{
		Name: f.host.Name, Generation: f.host.Generation, IncarnationID: f.host.IncarnationID,
		OperationID: "recover-stopped",
	})
	f.m.cfg.opsWG.Wait()
	assertOpState(t, f.store, restart.ID, hostops.StateComplete)
	f.runner.assertState(t, 2, 2, 1, 0, endpointBuildB, endpointStartB)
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
	f := newRestartRecoveryFixture(t, runner, func() string { return endpointBuildA })
	if _, err := f.manager.Ensure(t.Context(), f.host.Name); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	restart, err := f.m.Restart(t.Context(), appwire.HostRestartParams{
		Name: f.host.Name, Generation: f.host.Generation, IncarnationID: f.host.IncarnationID,
		OperationID: "restart-no-inplace",
	})
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}
	f.m.cfg.opsWG.Wait()
	record := assertOpState(t, f.store, restart.ID, hostops.StateFailed)
	if code := operationDiagnosticCode(t, record); code != appwire.HostDiagnosticCodeOldRemoteBinary {
		t.Fatalf("diagnostic code = %q, want %q", code, appwire.HostDiagnosticCodeOldRemoteBinary)
	}
	f.runner.assertState(t, 0, 0, 0, 0, endpointBuildA, endpointStartA)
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
	f := newRestartRecoveryFixture(t, runner, func() string { return endpointBuildB })
	ch, err := f.manager.Ensure(t.Context(), f.host.Name)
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
	restart, err := f.m.Restart(t.Context(), appwire.HostRestartParams{
		Name: f.host.Name, Generation: f.host.Generation, IncarnationID: f.host.IncarnationID,
		OperationID: "no-authorized-installation",
	})
	if err != nil {
		t.Fatal(err)
	}
	f.m.cfg.opsWG.Wait()
	assertOpState(t, f.store, restart.ID, hostops.StateFailed)
	f.runner.assertState(t, 0, 0, 0, 0, endpointBuildA, endpointStartA)
}

func crossPlatformUname() (kernel, arch string) {
	if runtime.GOOS == "darwin" {
		return "Linux", "x86_64"
	}
	return "Darwin", "arm64"
}

// TestCrossPlatformPublishedChannelDeploySymlinkAliasUsesInPlaceRestart proves
// that when configured evener_path and running launchPath are distinct symlink
// aliases resolving to the same verified installed binary after install.sh
// runs, published-channel Deploy restarts in place via AppWire rather than
// falling back to the stopped-only helper. When install.sh diverges the two
// paths instead, Deploy refuses in-place restart rather than execing the old
// binary.
func TestCrossPlatformPublishedChannelDeploySymlinkAliasUsesInPlaceRestart(t *testing.T) {
	sha, dirty, channel := buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel
	t.Cleanup(func() { buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel = sha, dirty, channel })
	buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel = endpointBuildA, "", "snapshot"

	const (
		configuredAlias = "/usr/local/bin/evener"
		launchAlias     = "/home/ops/.local/bin/evener"
		sharedBacking   = "/home/ops/.local/share/evener/bin/evener"
		divergedBacking = "/usr/local/share/evener/bin/evener"
	)
	remoteOS, remoteArch := crossPlatformUname()

	for _, tc := range []struct {
		name           string
		divergeInstall bool
		wantState      hostops.State
		wantInPlace    int
		wantVersion    string
		wantStarted    string
	}{
		{
			name:        "shared backing alias restarts in place over AppWire",
			wantState:   hostops.StateComplete,
			wantInPlace: 1,
			wantVersion: endpointBuildB,
			wantStarted: endpointStartB,
		},
		{
			name:           "diverged post-install symlink refuses in-place restart",
			divergeInstall: true,
			wantState:      hostops.StateFailed,
			wantInPlace:    0,
			wantVersion:    endpointBuildA,
			wantStarted:    endpointStartA,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &endpointRemoteRunner{
				diskVersion:        endpointBuildA,
				runningVersion:     endpointBuildA,
				startedAt:          endpointStartA,
				restartSupported:   true,
				unameS:             remoteOS,
				unameM:             remoteArch,
				launchPath:         launchAlias,
				resolvedLaunchPath: sharedBacking,
				installVersion:     endpointBuildB,
				resolvePaths: map[string]string{
					configuredAlias: sharedBacking,
					launchAlias:     sharedBacking,
					sharedBacking:   sharedBacking,
				},
				postInstallTarget: func() string {
					if tc.divergeInstall {
						return divergedBacking
					}
					return sharedBacking
				}(),
			}
			host := deployTestHost()
			host.EvenerPath = configuredAlias
			f := newRestartRecoveryFixtureForHost(t, host, runner, nil)
			tipCheck := func(context.Context, string) (string, error) { return endpointBuildB, nil }
			f.m.cfg.checkChannelTip = tipCheck

			if _, err := f.manager.Ensure(t.Context(), f.host.Name); err != nil {
				t.Fatalf("Ensure: %v", err)
			}
			plan, err := f.m.Plan(t.Context(), appwire.HostPlanParams{Name: f.host.Name})
			if err != nil || plan.HostPlanPlanned == nil {
				t.Fatalf("Plan = (%+v, %v), want planned", plan, err)
			}
			if plan.Plan.Strategy != appwire.HostDeployStrategyRemoteInstaller {
				t.Fatalf("strategy = %q, want %q", plan.Plan.Strategy, appwire.HostDeployStrategyRemoteInstaller)
			}
			deploy, err := f.m.Deploy(t.Context(), appwire.HostDeployParams{
				Name: f.host.Name, Token: plan.Token, OperationID: "op-alias-" + tc.name,
			})
			if err != nil {
				t.Fatalf("Deploy admission: %v", err)
			}
			f.m.cfg.opsWG.Wait()
			assertOpState(t, f.store, deploy.ID, tc.wantState)
			f.runner.assertState(t, 0, 0, 0, tc.wantInPlace, tc.wantVersion, tc.wantStarted)
			f.runner.mu.Lock()
			installs := f.runner.installs
			shareDir := f.runner.lastInstallShareDir
			f.runner.mu.Unlock()
			if installs != 1 {
				t.Fatalf("install.sh runs = %d, want 1", installs)
			}
			if shareDir != "/home/ops/.local/share/evener/bin" {
				t.Fatalf("EVENER_SHARE_BINDIR = %q, want %q", shareDir, "/home/ops/.local/share/evener/bin")
			}
		})
	}
}

// TestInterruptedPushDeployBeforeRestartRecoversViaInPlaceRestart proves that
// when push Deploy installs and verifies a new build on disk but SSH drops
// before evener/hub/restart reaches the hub (leaving the original compatible
// process running), reconnect attaches to the compatible predecessor while
// keeping the deployment pending, and explicit Restart drives in-place
// evener/hub/restart and settles the pending operation after verifying the
// requested build and new process start time.
func TestInterruptedPushDeployBeforeRestartRecoversViaInPlaceRestart(t *testing.T) {
	sha, dirty, channel := buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel
	t.Cleanup(func() { buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel = sha, dirty, channel })
	buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel = endpointBuildB, "", ""

	for _, reconnectFirst := range []bool{true, false} {
		name := "direct-restart-while-detached"
		if reconnectFirst {
			name = "reconnect-then-explicit-restart"
		}
		t.Run(name, func(t *testing.T) {
			runner := &endpointRemoteRunner{
				diskVersion:           endpointBuildA,
				runningVersion:        endpointBuildA,
				startedAt:             endpointStartA,
				restartSupported:      true,
				dropBridgeAfterVerify: true,
			}
			f := newRestartRecoveryFixture(t, runner, buildinfo.Version)
			ch, err := f.manager.Ensure(t.Context(), f.host.Name)
			if err != nil {
				t.Fatalf("initial Ensure: %v", err)
			}
			f.runner.mu.Lock()
			f.runner.onDrop = func() { _ = ch.Close() }
			f.runner.mu.Unlock()
			plan, err := f.m.Plan(t.Context(), appwire.HostPlanParams{Name: f.host.Name})
			if err != nil || plan.HostPlanPlanned == nil {
				t.Fatalf("Plan = (%+v, %v), want planned", plan, err)
			}
			deploy, err := f.m.Deploy(t.Context(), appwire.HostDeployParams{
				Name: f.host.Name, Token: plan.Token, OperationID: "interrupted-before-restart-" + name,
			})
			if err != nil {
				t.Fatalf("Deploy admission: %v", err)
			}
			f.m.cfg.opsWG.Wait()
			assertOpState(t, f.store, deploy.ID, hostops.StateFailed)
			f.runner.assertState(t, 1, 1, 0, 0, endpointBuildA, endpointStartA)
			waitHostDetachedAndQuiescent(t, f.m, f.manager, f.host.Name)

			if reconnectFirst {
				if _, err := f.manager.Ensure(t.Context(), f.host.Name); err != nil {
					t.Fatalf("reconnect Ensure while pending deployment awaits in-place restart: %v", err)
				}
			}
			restart := admitRestartWhenGateFree(t, f.m, appwire.HostRestartParams{
				Name: f.host.Name, Generation: f.host.Generation, IncarnationID: f.host.IncarnationID,
				OperationID: "recover-inplace-" + name,
			})
			f.m.cfg.opsWG.Wait()
			assertOpState(t, f.store, restart.ID, hostops.StateComplete)
			f.runner.assertState(t, 1, 1, 0, 1, endpointBuildB, endpointStartB)
			if _, err := f.manager.Ensure(t.Context(), f.host.Name); err != nil {
				t.Fatalf("post-settlement Ensure: %v", err)
			}
		})
	}
}

// TestCrossPlatformImplicitEvenerPathBackingBinaryUsesInPlaceRestart proves
// that when a cross-platform host has no configured evener_path and is running
// directly from its managed backing binary (~/.local/share/evener/bin/evener),
// published-channel Deploy uses the verified launcher path returned by the
// installer for post-install alias resolution and restarts in place over
// AppWire when both resolve to the same binary, while still refusing in-place
// restart when they resolve to different binaries.
func TestCrossPlatformImplicitEvenerPathBackingBinaryUsesInPlaceRestart(t *testing.T) {
	sha, dirty, channel, tag := buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel, buildinfo.ReleaseTag
	t.Cleanup(func() {
		buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel, buildinfo.ReleaseTag = sha, dirty, channel, tag
	})
	buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel, buildinfo.ReleaseTag = "v1.0.0", "", "release", "v1.0.0"

	const (
		installedLauncher = "/home/ops/.local/bin/evener"
		installedBacking  = "/home/ops/.local/share/evener/bin/evener"
		otherBacking      = "/opt/other/share/evener/bin/evener"
	)
	remoteOS, remoteArch := crossPlatformUname()

	for _, tc := range []struct {
		name        string
		launchPath  string
		wantPlanOK  bool
		wantState   hostops.State
		wantInPlace int
		wantVersion string
		wantStarted string
	}{
		{
			name:        "shared backing binary restarts in place over AppWire",
			launchPath:  installedBacking,
			wantPlanOK:  true,
			wantState:   hostops.StateComplete,
			wantInPlace: 1,
			wantVersion: "v1.0.0",
			wantStarted: endpointStartB,
		},
		{
			name:        "diverged backing binary refuses before writing with EvenerPathMismatch",
			launchPath:  otherBacking,
			wantPlanOK:  false,
			wantInPlace: 0,
			wantVersion: "v0.9.0",
			wantStarted: endpointStartA,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &endpointRemoteRunner{
				diskVersion:        "v0.9.0",
				runningVersion:     "v0.9.0",
				startedAt:          endpointStartA,
				restartSupported:   true,
				unameS:             remoteOS,
				unameM:             remoteArch,
				defaultLauncher:    installedLauncher,
				launchPath:         tc.launchPath,
				resolvedLaunchPath: tc.launchPath,
				installVersion:     "v1.0.0",
				resolvePaths: map[string]string{
					installedLauncher: installedBacking,
					installedBacking:  installedBacking,
					otherBacking:      otherBacking,
				},
			}
			host := deployTestHost()
			host.EvenerPath = ""
			f := newRestartRecoveryFixtureForHost(t, host, runner, nil)

			if _, err := f.manager.Ensure(t.Context(), f.host.Name); err != nil {
				t.Fatalf("Ensure: %v", err)
			}
			plan, err := f.m.Plan(t.Context(), appwire.HostPlanParams{Name: f.host.Name})
			if !tc.wantPlanOK {
				if err != nil || plan.HostPlanNoToken == nil || plan.StaleFacts.Reason != appwire.HostPlanReasonTargetPathMismatch {
					t.Fatalf("Plan = (%+v, %v), want target-path-mismatch no-token", plan, err)
				}
				if plan.Diagnostic == nil || plan.Diagnostic.Code != appwire.HostDiagnosticCodeEvenerPathMismatch {
					t.Fatalf("diagnostic = %+v, want %q", plan.Diagnostic, appwire.HostDiagnosticCodeEvenerPathMismatch)
				}
				f.runner.mu.Lock()
				installs := f.runner.installs
				f.runner.mu.Unlock()
				if installs != 0 {
					t.Fatalf("installs = %d, want 0 (must refuse before writing)", installs)
				}
				f.runner.assertState(t, 0, 0, 0, 0, tc.wantVersion, tc.wantStarted)
				return
			}
			if err != nil || plan.HostPlanPlanned == nil {
				t.Fatalf("Plan = (%+v, %v), want planned", plan, err)
			}
			if plan.Plan.Strategy != appwire.HostDeployStrategyRemoteInstaller {
				t.Fatalf("strategy = %q, want %q", plan.Plan.Strategy, appwire.HostDeployStrategyRemoteInstaller)
			}
			deploy, err := f.m.Deploy(t.Context(), appwire.HostDeployParams{
				Name: f.host.Name, Token: plan.Token, OperationID: "op-implicit-backing-" + tc.name,
			})
			if err != nil {
				t.Fatalf("Deploy admission: %v", err)
			}
			f.m.cfg.opsWG.Wait()
			assertOpState(t, f.store, deploy.ID, tc.wantState)
			f.runner.assertState(t, 0, 0, 0, tc.wantInPlace, tc.wantVersion, tc.wantStarted)
		})
	}
}

// TestInterruptedPublishedReleaseDeployMidInstallRecoversViaRestart proves that
// when a published-release Deploy for a cross-platform host drops SSH mid-install
// before write acknowledgment while the compatible old hub keeps running,
// reconnect attaches cleanly to the compatible running hub while keeping the
// unfinished install pending, and explicit Restart re-runs the published-release
// installer preserving the recorded launcher and pinned release, drives in-place
// evener/hub/restart, and settles the pending deployment.
func TestInterruptedPublishedReleaseDeployMidInstallRecoversViaRestart(t *testing.T) {
	sha, dirty, channel, tag := buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel, buildinfo.ReleaseTag
	t.Cleanup(func() {
		buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel, buildinfo.ReleaseTag = sha, dirty, channel, tag
	})
	buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel, buildinfo.ReleaseTag = "v1.0.0", "", "release", "v1.0.0"

	const (
		launcher = "/home/ops/.local/bin/evener"
		backing  = "/home/ops/.local/share/evener/bin/evener"
	)
	remoteOS, remoteArch := crossPlatformUname()

	for _, reconnectFirst := range []bool{true, false} {
		name := "direct-restart-while-detached"
		if reconnectFirst {
			name = "reconnect-then-explicit-restart"
		}
		t.Run(name, func(t *testing.T) {
			runner := &endpointRemoteRunner{
				diskVersion:        "v0.9.0",
				runningVersion:     "v0.9.0",
				startedAt:          endpointStartA,
				restartSupported:   true,
				unameS:             remoteOS,
				unameM:             remoteArch,
				defaultLauncher:    launcher,
				launchPath:         launcher,
				resolvedLaunchPath: backing,
				installVersion:     "v1.0.0",
				failFirstInstall:   true,
				resolvePaths: map[string]string{
					launcher: backing,
					backing:  backing,
				},
			}
			host := deployTestHost()
			host.EvenerPath = launcher
			f := newRestartRecoveryFixtureForHost(t, host, runner, nil)

			ch, err := f.manager.Ensure(t.Context(), f.host.Name)
			if err != nil {
				t.Fatalf("initial Ensure: %v", err)
			}
			f.runner.mu.Lock()
			f.runner.onDrop = func() { _ = ch.Close() }
			f.runner.mu.Unlock()
			plan, err := f.m.Plan(t.Context(), appwire.HostPlanParams{Name: f.host.Name})
			if err != nil || plan.HostPlanPlanned == nil {
				t.Fatalf("Plan = (%+v, %v), want planned", plan, err)
			}
			if plan.Plan.Strategy != appwire.HostDeployStrategyRemoteInstaller || plan.Plan.Channel != "release" || plan.Plan.TargetRevision != "v1.0.0" {
				t.Fatalf("plan = %+v, want remote-installer/release/v1.0.0", plan.Plan)
			}
			deploy, err := f.m.Deploy(t.Context(), appwire.HostDeployParams{
				Name: f.host.Name, Token: plan.Token, OperationID: "mid-install-drop-" + name,
			})
			if err != nil {
				t.Fatalf("Deploy admission: %v", err)
			}
			f.m.cfg.opsWG.Wait()
			assertOpState(t, f.store, deploy.ID, hostops.StateFailed)
			f.runner.assertState(t, 0, 0, 0, 0, "v0.9.0", endpointStartA)
			waitHostDetachedAndQuiescent(t, f.m, f.manager, f.host.Name)

			if reconnectFirst {
				if _, err := f.manager.Ensure(t.Context(), f.host.Name); err != nil {
					t.Fatalf("reconnect Ensure while unfinished release install awaits Restart: %v", err)
				}
				f.runner.mu.Lock()
				installsAfterReconnect := f.runner.installs
				f.runner.mu.Unlock()
				if installsAfterReconnect != 1 {
					t.Fatalf("install.sh runs after reconnect = %d, want 1 (reconnect should attach without mutating)", installsAfterReconnect)
				}
			}
			restart := admitRestartWhenGateFree(t, f.m, appwire.HostRestartParams{
				Name: f.host.Name, Generation: f.host.Generation, IncarnationID: f.host.IncarnationID,
				OperationID: "recover-release-install-" + name,
			})
			f.m.cfg.opsWG.Wait()
			assertOpState(t, f.store, restart.ID, hostops.StateComplete)
			f.runner.assertState(t, 0, 0, 0, 1, "v1.0.0", endpointStartB)
			f.runner.mu.Lock()
			totalInstalls := f.runner.installs
			lastRef := f.runner.lastInstallRef
			lastBindir := f.runner.lastInstallBindir
			f.runner.mu.Unlock()
			if totalInstalls != 2 || lastRef != "v1.0.0" || lastBindir != "/home/ops/.local/bin" {
				t.Fatalf("recovery install = (runs=%d ref=%q bindir=%q), want (2, \"v1.0.0\", \"/home/ops/.local/bin\")", totalInstalls, lastRef, lastBindir)
			}
			if _, err := f.manager.Ensure(t.Context(), f.host.Name); err != nil {
				t.Fatalf("post-settlement Ensure: %v", err)
			}
		})
	}
}

// TestFailedInPlaceRestartVerificationRetainsDeploymentAndRecovers proves that
// when an in-flight evener/hub/restart drops SSH before the remote hub acts on
// it and reattach times out, RetainStartupRecoveryForOperation clears only the
// dispatch marker and preserves the verified deployment intent:
//   - when the compatible predecessor is still running on reconnect, Ensure
//     attaches cleanly without ErrEndpointMigration and explicit Restart
//     completes the deployment in place via evener/hub/restart;
//   - when the remote hub crashed/stopped instead, reconnect recovers it via
//     startStoppedHub.
func TestFailedInPlaceRestartVerificationRetainsDeploymentAndRecovers(t *testing.T) {
	sha, dirty, channel := buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel
	t.Cleanup(func() { buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel = sha, dirty, channel })
	buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel = endpointBuildB, "", ""

	for _, tc := range []struct {
		name           string
		crashOnDrop    bool
		wantStarts     int
		wantInPlace    int
		wantStartStamp string
	}{
		{
			name:           "predecessor still running attaches on reconnect and completes via Restart",
			crashOnDrop:    false,
			wantStarts:     0,
			wantInPlace:    1,
			wantStartStamp: endpointStartB,
		},
		{
			name:           "stopped hub recovers via startStoppedHub on reconnect",
			crashOnDrop:    true,
			wantStarts:     1,
			wantInPlace:    0,
			wantStartStamp: endpointStartB,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &endpointRemoteRunner{
				diskVersion:           endpointBuildA,
				runningVersion:        endpointBuildA,
				startedAt:             endpointStartA,
				restartSupported:      true,
				dropBeforeInPlaceExec: true,
				crashOnInPlaceDrop:    tc.crashOnDrop,
				// Exceeds the short probe window below: the initial Plan runs
				// with the production deadline, so a loaded host's slow probe
				// response must not fail it.
				delayFirstRunningProbe: 50 * time.Millisecond,
				// Deploy admission probes through the same seam; the
				// production deadline must absorb a slow probe there too.
				delaySecondRunningProbe: 50 * time.Millisecond,
			}
			f := newRestartRecoveryFixture(t, runner, buildinfo.Version)

			if _, err := f.manager.Ensure(t.Context(), f.host.Name); err != nil {
				t.Fatalf("initial Ensure: %v", err)
			}
			plan, err := f.m.Plan(t.Context(), appwire.HostPlanParams{Name: f.host.Name})
			if err != nil || plan.HostPlanPlanned == nil {
				t.Fatalf("Plan no-token = %+v, err = %v, want planned", plan.HostPlanNoToken, err)
			}
			// The short probe timeout exists only so the in-flight drop's
			// post-restart reattach window (refreshWindow = 4*probeTimeout)
			// expires quickly, and it arms inside the dispatch hook: Deploy
			// admission probes through the same planProbe seam as Plan, so
			// shortening before Deploy would let a loaded host's slow probe
			// fail admission (the delay pins above) instead of exercising
			// the drop. Production calls the hook after the in-place request
			// drops the channel and before the verify flow reads the window.
			// The wrap keeps the manager's dispatch marker recording, so the
			// failed verification retains a genuinely dispatched intent and the
			// reconnect below exercises its conversion back to startup
			// recovery. The initial Plan ran with the production deadline; the
			// reconnect and explicit restart restore it below. ProbeFailed
			// is the only timing-dependent no-token arm reachable from this
			// fixture; every other arm is deterministic.
			f.m.cfg.restartDropTimeout = 50 * time.Millisecond
			productionDispatchHook := f.m.cfg.markInPlaceDispatched
			f.m.cfg.markInPlaceDispatched = func(name string, holder hostops.Holder) error {
				if err := productionDispatchHook(name, holder); err != nil {
					return err
				}
				f.m.cfg.probeTimeout = 20 * time.Millisecond
				return nil
			}
			deploy, err := f.m.Deploy(t.Context(), appwire.HostDeployParams{
				Name: f.host.Name, Token: plan.Token, OperationID: "inflight-drop-" + tc.name,
			})
			if err != nil {
				t.Fatalf("Deploy admission: %v", err)
			}
			f.m.cfg.opsWG.Wait()
			assertOpState(t, f.store, deploy.ID, hostops.StateFailed)
			waitHostDetachedAndQuiescent(t, f.m, f.manager, f.host.Name)

			// The failed deploy's reattach window has expired; restore the
			// production deadlines and the dispatch hook before the
			// reconnect and explicit restart.
			f.m.cfg.probeTimeout = 0
			f.m.cfg.restartDropTimeout = 0
			f.m.cfg.markInPlaceDispatched = productionDispatchHook

			// SSH returns after the reattach window expired.
			f.runner.mu.Lock()
			f.runner.blockBridge = false
			f.runner.mu.Unlock()

			if _, err := f.manager.Ensure(t.Context(), f.host.Name); err != nil {
				t.Fatalf("reconnect Ensure after failed in-place verification: %v", err)
			}
			if tc.crashOnDrop {
				f.runner.assertState(t, 1, 1, tc.wantStarts, tc.wantInPlace, endpointBuildB, tc.wantStartStamp)
				return
			}
			// Compatible predecessor is attached while deployment remains pending.
			f.runner.assertState(t, 1, 1, 0, 0, endpointBuildA, endpointStartA)

			restart := admitRestartWhenGateFree(t, f.m, appwire.HostRestartParams{
				Name: f.host.Name, Generation: f.host.Generation, IncarnationID: f.host.IncarnationID,
				OperationID: "finish-after-inflight-drop",
			})
			f.m.cfg.opsWG.Wait()
			assertOpState(t, f.store, restart.ID, hostops.StateComplete)
			f.runner.assertState(t, 1, 1, tc.wantStarts, tc.wantInPlace, endpointBuildB, tc.wantStartStamp)
			if _, err := f.manager.Ensure(t.Context(), f.host.Name); err != nil {
				t.Fatalf("post-settlement Ensure: %v", err)
			}
		})
	}
}

// TestRestartOnStoppedDetachedHubStartsOnceWithoutReplacement proves that
// explicit Restart on a detached stopped hub (including v0.3.34-style builds
// whose evener/host/running omits launchPath and restartSupported) starts it
// once, attaches cleanly, and completes OK:true without trying to replace the
// freshly started process, while an already-running detached hub still goes
// through in-place replacement.
func TestRestartOnStoppedDetachedHubStartsOnceWithoutReplacement(t *testing.T) {
	t.Run("stopped v0.3.34-style hub starts once and completes Restart", func(t *testing.T) {
		runner := &endpointRemoteRunner{
			diskVersion:           "v0.3.34",
			runningVersion:        "",
			startedAt:             "",
			restartSupported:      false,
			omitLaunchPathOnProbe: true,
			probeStartOffset:      time.Second,
		}
		f := newRestartRecoveryFixture(t, runner, func() string { return "v0.3.34" })

		restart, err := f.m.Restart(t.Context(), appwire.HostRestartParams{
			Name: f.host.Name, Generation: f.host.Generation, IncarnationID: f.host.IncarnationID,
			OperationID: "restart-stopped-v0334",
		})
		if err != nil {
			t.Fatalf("Restart admission: %v", err)
		}
		f.m.cfg.opsWG.Wait()
		record := assertOpState(t, f.store, restart.ID, hostops.StateComplete)
		if record.Result == nil || !record.Result.OK {
			t.Fatalf("record.Result = %+v, want OK:true", record.Result)
		}
		if !f.manager.Attached(f.host.Name) {
			t.Fatal("host is not attached after starting stopped hub via Restart")
		}
		f.runner.assertState(t, 0, 0, 1, 0, "v0.3.34", endpointStartA)
	})

	t.Run("already-running detached hub still performs in-place replacement", func(t *testing.T) {
		runner := &endpointRemoteRunner{
			diskVersion:      endpointBuildA,
			runningVersion:   endpointBuildA,
			startedAt:        endpointStartA,
			restartSupported: true,
		}
		f := newRestartRecoveryFixture(t, runner, func() string { return endpointBuildA })

		restart, err := f.m.Restart(t.Context(), appwire.HostRestartParams{
			Name: f.host.Name, Generation: f.host.Generation, IncarnationID: f.host.IncarnationID,
			OperationID: "restart-running-detached",
		})
		if err != nil {
			t.Fatalf("Restart admission: %v", err)
		}
		f.m.cfg.opsWG.Wait()
		record := assertOpState(t, f.store, restart.ID, hostops.StateComplete)
		if record.Result == nil || !record.Result.OK {
			t.Fatalf("record.Result = %+v, want OK:true", record.Result)
		}
		if !f.manager.Attached(f.host.Name) {
			t.Fatal("host is not attached after in-place Restart")
		}
		f.runner.assertState(t, 0, 0, 0, 1, endpointBuildA, endpointStartB)
	})
}

// TestRestartOnModernAttachedHubWithMismatchedEvenerPathReportsEvenerPathMismatch
// proves that Restart on a modern attached hub advertising in-place restart
// whose configured evener_path resolves to a different installation fails with
// HostDiagnosticCodeEvenerPathMismatch rather than falling through to the
// stopped-only helper and surfacing HostDiagnosticCodeOldRemoteBinary.
func TestRestartOnModernAttachedHubWithMismatchedEvenerPathReportsEvenerPathMismatch(t *testing.T) {
	const (
		servingLauncher = "/home/ops/.local/bin/evener"
		servingBacking  = "/home/ops/.local/share/evener/bin/evener"
		otherConfigured = "/opt/other/bin/evener"
	)
	runner := &endpointRemoteRunner{
		diskVersion:        endpointBuildA,
		runningVersion:     endpointBuildA,
		startedAt:          endpointStartA,
		restartSupported:   true,
		launchPath:         servingLauncher,
		resolvedLaunchPath: servingBacking,
		resolvePaths: map[string]string{
			servingLauncher: servingBacking,
			servingBacking:  servingBacking,
			otherConfigured: otherConfigured,
		},
	}
	host := deployTestHost()
	host.EvenerPath = otherConfigured
	f := newRestartRecoveryFixtureForHost(t, host, runner, nil)
	if _, err := f.manager.Ensure(t.Context(), f.host.Name); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	restart, err := f.m.Restart(t.Context(), appwire.HostRestartParams{
		Name: f.host.Name, Generation: f.host.Generation, IncarnationID: f.host.IncarnationID,
		OperationID: "restart-modern-path-mismatch",
	})
	if err != nil {
		t.Fatalf("Restart admission: %v", err)
	}
	f.m.cfg.opsWG.Wait()
	record := assertOpState(t, f.store, restart.ID, hostops.StateFailed)
	if record.Result == nil || record.Result.Diagnostic == nil || record.Result.Diagnostic.Code != appwire.HostDiagnosticCodeEvenerPathMismatch {
		t.Fatalf("record.Result = %+v, want diagnostic %q", record.Result, appwire.HostDiagnosticCodeEvenerPathMismatch)
	}
	f.runner.assertState(t, 0, 0, 0, 0, endpointBuildA, endpointStartA)
}

// TestDeployRefusesPreWriteWithoutAppWireRestartEvidence proves that both Plan
// and opRun.deploy refuse a Deploy+restart before writing to disk when the
// attached running hub omits AppWire restart evidence (such as v0.3.34).
func TestDeployRefusesPreWriteWithoutAppWireRestartEvidence(t *testing.T) {
	sha, dirty, channel := buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel
	t.Cleanup(func() { buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel = sha, dirty, channel })
	buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel = endpointBuildB, "", ""

	t.Run("Plan refuses v0.3.34-style hub before minting a token", func(t *testing.T) {
		runner := &endpointRemoteRunner{
			diskVersion:           "v0.3.34",
			runningVersion:        "v0.3.34",
			startedAt:             endpointStartA,
			restartSupported:      false,
			omitLaunchPathOnProbe: true,
		}
		f := newRestartRecoveryFixture(t, runner, buildinfo.Version)
		if _, err := f.manager.Ensure(t.Context(), f.host.Name); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		plan, err := f.m.Plan(t.Context(), appwire.HostPlanParams{Name: f.host.Name})
		if err != nil || plan.HostPlanNoToken == nil || plan.StaleFacts.Reason != appwire.HostPlanReasonEndpointMigration {
			t.Fatalf("Plan = (%+v, %v), want endpoint-migration no-token", plan, err)
		}
		if plan.Diagnostic == nil || plan.Diagnostic.Code != appwire.HostDiagnosticCodeOldRemoteBinary {
			t.Fatalf("diagnostic = %+v, want %q", plan.Diagnostic, appwire.HostDiagnosticCodeOldRemoteBinary)
		}
		if _, ok := f.store.OutstandingToken(f.host.Name); ok {
			t.Fatal("Plan minted a token despite missing AppWire restart evidence")
		}
		f.runner.assertState(t, 0, 0, 0, 0, "v0.3.34", endpointStartA)
	})

	t.Run("opRun.deploy refuses before writing if probe omits restart evidence", func(t *testing.T) {
		runner := &endpointRemoteRunner{
			diskVersion:      endpointBuildA,
			runningVersion:   endpointBuildA,
			startedAt:        endpointStartA,
			restartSupported: true,
		}
		f := newRestartRecoveryFixture(t, runner, buildinfo.Version)
		if _, err := f.manager.Ensure(t.Context(), f.host.Name); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		plan, err := f.m.Plan(t.Context(), appwire.HostPlanParams{Name: f.host.Name})
		if err != nil || plan.HostPlanPlanned == nil || !plan.Plan.RestartFollows {
			t.Fatalf("Plan = (%+v, %v), want planned with RestartFollows=true", plan, err)
		}
		// Simulate the running probe omitting restart capability when Deploy runs.
		f.runner.mu.Lock()
		f.runner.restartSupported = false
		f.runner.omitLaunchPathOnProbe = true
		f.runner.mu.Unlock()

		deploy, err := f.m.Deploy(t.Context(), appwire.HostDeployParams{
			Name: f.host.Name, Token: plan.Token, OperationID: "deploy-no-restart-evidence",
		})
		if err != nil {
			t.Fatalf("Deploy admission: %v", err)
		}
		f.m.cfg.opsWG.Wait()
		record := assertOpState(t, f.store, deploy.ID, hostops.StateFailed)
		if record.Result == nil || record.Result.Diagnostic == nil || record.Result.Diagnostic.Code != appwire.HostDiagnosticCodeOldRemoteBinary {
			t.Fatalf("record.Result = %+v, want diagnostic %q", record.Result, appwire.HostDiagnosticCodeOldRemoteBinary)
		}
		f.runner.assertState(t, 0, 0, 0, 0, endpointBuildA, endpointStartA)
	})
}

// TestCrossPlatformManagedBackingBinaryBindsVerifiedLauncher proves that when
// an attached cross-platform host with unset evener_path runs from its managed
// backing binary (~/.local/share/evener/bin/evener) while SSH PATH also has a
// separate /usr/local/bin/evener, Plan verifies and binds ~/.local/bin/evener
// and Deploy installs there without overwriting /usr/local/bin/evener; when
// ~/.local/bin/evener resolves to a different binary, Plan and Deploy refuse
// with HostDiagnosticCodeEvenerPathMismatch before writing anything.
func TestCrossPlatformManagedBackingBinaryBindsVerifiedLauncher(t *testing.T) {
	sha, dirty, channel, tag := buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel, buildinfo.ReleaseTag
	t.Cleanup(func() {
		buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel, buildinfo.ReleaseTag = sha, dirty, channel, tag
	})
	buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel, buildinfo.ReleaseTag = "v1.0.0", "", "release", "v1.0.0"

	const (
		managedLauncher = "/home/ops/.local/bin/evener"
		managedBacking  = "/home/ops/.local/share/evener/bin/evener"
		pathBinary      = "/usr/local/bin/evener"
		pathBacking     = "/usr/local/share/evener/bin/evener"
		otherBacking    = "/opt/other/share/evener/bin/evener"
	)
	remoteOS, remoteArch := crossPlatformUname()

	t.Run("verified managed launcher binds and installs without overwriting SSH PATH binary", func(t *testing.T) {
		runner := &endpointRemoteRunner{
			diskVersion:        "v0.9.0",
			runningVersion:     "v0.9.0",
			startedAt:          endpointStartA,
			restartSupported:   true,
			unameS:             remoteOS,
			unameM:             remoteArch,
			pathEvener:         pathBinary,
			defaultLauncher:    managedLauncher,
			launchPath:         managedBacking,
			resolvedLaunchPath: managedBacking,
			installVersion:     "v1.0.0",
			resolvePaths: map[string]string{
				managedLauncher: managedBacking,
				managedBacking:  managedBacking,
				pathBinary:      pathBacking,
			},
		}
		host := deployTestHost()
		host.EvenerPath = ""
		f := newRestartRecoveryFixtureForHost(t, host, runner, nil)
		if _, err := f.manager.Ensure(t.Context(), f.host.Name); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		plan, err := f.m.Plan(t.Context(), appwire.HostPlanParams{Name: f.host.Name})
		if err != nil || plan.HostPlanPlanned == nil {
			t.Fatalf("Plan = (%+v, %v), want planned", plan, err)
		}
		if plan.Plan.TargetPath != managedLauncher {
			t.Fatalf("Plan.TargetPath = %q, want %q", plan.Plan.TargetPath, managedLauncher)
		}
		deploy, err := f.m.Deploy(t.Context(), appwire.HostDeployParams{
			Name: f.host.Name, Token: plan.Token, OperationID: "managed-launcher-bound",
		})
		if err != nil {
			t.Fatalf("Deploy admission: %v", err)
		}
		f.m.cfg.opsWG.Wait()
		assertOpState(t, f.store, deploy.ID, hostops.StateComplete)
		f.runner.assertState(t, 0, 0, 0, 1, "v1.0.0", endpointStartB)
		f.runner.mu.Lock()
		bindir, shareDir, installs := f.runner.lastInstallBindir, f.runner.lastInstallShareDir, f.runner.installs
		f.runner.mu.Unlock()
		if installs != 1 || bindir != "/home/ops/.local/bin" || shareDir != "/home/ops/.local/share/evener/bin" {
			t.Fatalf("install dirs = (installs=%d BINDIR=%q EVENER_SHARE_BINDIR=%q), want 1, /home/ops/.local/bin, /home/ops/.local/share/evener/bin (must never overwrite %s)",
				installs, bindir, shareDir, pathBinary)
		}
	})

	t.Run("diverged managed launcher refuses before writing with EvenerPathMismatch", func(t *testing.T) {
		runner := &endpointRemoteRunner{
			diskVersion:        "v0.9.0",
			runningVersion:     "v0.9.0",
			startedAt:          endpointStartA,
			restartSupported:   true,
			unameS:             remoteOS,
			unameM:             remoteArch,
			pathEvener:         pathBinary,
			defaultLauncher:    managedLauncher,
			launchPath:         managedBacking,
			resolvedLaunchPath: managedBacking,
			installVersion:     "v1.0.0",
			resolvePaths: map[string]string{
				managedLauncher: otherBacking,
				managedBacking:  managedBacking,
				pathBinary:      pathBacking,
			},
		}
		host := deployTestHost()
		host.EvenerPath = ""
		f := newRestartRecoveryFixtureForHost(t, host, runner, nil)
		if _, err := f.manager.Ensure(t.Context(), f.host.Name); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		plan, err := f.m.Plan(t.Context(), appwire.HostPlanParams{Name: f.host.Name})
		if err != nil || plan.HostPlanNoToken == nil || plan.StaleFacts.Reason != appwire.HostPlanReasonTargetPathMismatch {
			t.Fatalf("Plan = (%+v, %v), want target-path-mismatch no-token", plan, err)
		}
		if plan.Diagnostic == nil || plan.Diagnostic.Code != appwire.HostDiagnosticCodeEvenerPathMismatch {
			t.Fatalf("diagnostic = %+v, want %q", plan.Diagnostic, appwire.HostDiagnosticCodeEvenerPathMismatch)
		}
		if _, ok := f.store.OutstandingToken(f.host.Name); ok {
			t.Fatal("Plan minted a token despite diverged managed launcher")
		}
		f.runner.mu.Lock()
		installs := f.runner.installs
		f.runner.mu.Unlock()
		if installs != 0 {
			t.Fatalf("installs = %d, want 0 (must refuse before writing)", installs)
		}
		f.runner.assertState(t, 0, 0, 0, 0, "v0.9.0", endpointStartA)
	})

	t.Run("launcher diverging after Plan refuses Deploy before writing", func(t *testing.T) {
		runner := &endpointRemoteRunner{
			diskVersion:        "v0.9.0",
			runningVersion:     "v0.9.0",
			startedAt:          endpointStartA,
			restartSupported:   true,
			unameS:             remoteOS,
			unameM:             remoteArch,
			pathEvener:         pathBinary,
			defaultLauncher:    managedLauncher,
			launchPath:         managedBacking,
			resolvedLaunchPath: managedBacking,
			installVersion:     "v1.0.0",
			resolvePaths: map[string]string{
				managedLauncher: managedBacking,
				managedBacking:  managedBacking,
				pathBinary:      pathBacking,
			},
		}
		host := deployTestHost()
		host.EvenerPath = ""
		f := newRestartRecoveryFixtureForHost(t, host, runner, nil)
		if _, err := f.manager.Ensure(t.Context(), f.host.Name); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		plan, err := f.m.Plan(t.Context(), appwire.HostPlanParams{Name: f.host.Name})
		if err != nil || plan.HostPlanPlanned == nil || plan.Plan.TargetPath != managedLauncher {
			t.Fatalf("Plan = (%+v, %v), want planned with TargetPath=%q", plan, err, managedLauncher)
		}
		// Repoint managedLauncher elsewhere before Deploy executes.
		f.runner.mu.Lock()
		f.runner.resolvePaths[managedLauncher] = otherBacking
		f.runner.mu.Unlock()
		_, err = f.m.Deploy(t.Context(), appwire.HostDeployParams{
			Name: f.host.Name, Token: plan.Token, OperationID: "managed-launcher-drifted",
		})
		if err == nil {
			t.Fatal("Deploy succeeded after managed launcher diverged from running backing binary")
		}
		f.runner.mu.Lock()
		installs := f.runner.installs
		f.runner.mu.Unlock()
		if installs != 0 {
			t.Fatalf("installs = %d, want 0 (must refuse before writing)", installs)
		}
		f.runner.assertState(t, 0, 0, 0, 0, "v0.9.0", endpointStartA)
	})
}

// TestDeployRefusesUnmatchableCustomBasenameAndPassesConfirmedTarget proves
// that when an attached host with unset evener_path runs from an unsupported
// custom basename (like /opt/evener-canary) while SSH PATH exposes a separate
// /usr/local/bin/evener, both Plan and opRun.deploy refuse before writing with
// HostDiagnosticCodeEvenerPathMismatch (zero builds/writes), and whenever a
// Deploy plan confirms a target path, opRun.deploy passes that confirmed target
// through to deployWithSpec instead of letting SSH PATH substitute another path.
func TestDeployRefusesUnmatchableCustomBasenameAndPassesConfirmedTarget(t *testing.T) {
	sha, dirty, channel := buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel
	t.Cleanup(func() { buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel = sha, dirty, channel })
	buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel = endpointBuildB, "", ""

	const (
		customCanary    = "/opt/evener-canary"
		defaultLauncher = "/home/ops/.local/bin/evener"
		pathBinary      = "/usr/local/bin/evener"
	)

	t.Run("custom unsupported basename refuses Plan before minting token", func(t *testing.T) {
		runner := &endpointRemoteRunner{
			diskVersion:        endpointBuildA,
			runningVersion:     endpointBuildA,
			startedAt:          endpointStartA,
			restartSupported:   true,
			pathEvener:         pathBinary,
			defaultLauncher:    defaultLauncher,
			launchPath:         customCanary,
			resolvedLaunchPath: customCanary,
			resolvePaths: map[string]string{
				customCanary:    customCanary,
				defaultLauncher: "/home/ops/.local/share/evener/bin/evener",
				pathBinary:      pathBinary,
			},
		}
		host := deployTestHost()
		host.EvenerPath = ""
		f := newRestartRecoveryFixtureForHost(t, host, runner, buildinfo.Version)
		if _, err := f.manager.Ensure(t.Context(), f.host.Name); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		plan, err := f.m.Plan(t.Context(), appwire.HostPlanParams{Name: f.host.Name})
		if err != nil || plan.HostPlanNoToken == nil || plan.StaleFacts.Reason != appwire.HostPlanReasonTargetPathMismatch {
			t.Fatalf("Plan = (%+v, %v), want target-path-mismatch no-token", plan, err)
		}
		if plan.Diagnostic == nil || plan.Diagnostic.Code != appwire.HostDiagnosticCodeEvenerPathMismatch {
			t.Fatalf("diagnostic = %+v, want %q", plan.Diagnostic, appwire.HostDiagnosticCodeEvenerPathMismatch)
		}
		if _, ok := f.store.OutstandingToken(f.host.Name); ok {
			t.Fatal("Plan minted a deploy token for an unmatchable custom basename")
		}
		f.runner.assertState(t, 0, 0, 0, 0, endpointBuildA, endpointStartA)
	})

	t.Run("opRun.deploy refuses before writing when target cannot update serving binary", func(t *testing.T) {
		runner := &endpointRemoteRunner{
			diskVersion:        endpointBuildA,
			runningVersion:     endpointBuildA,
			startedAt:          endpointStartA,
			restartSupported:   true,
			pathEvener:         pathBinary,
			defaultLauncher:    defaultLauncher,
			launchPath:         defaultLauncher,
			resolvedLaunchPath: defaultLauncher,
			resolvePaths: map[string]string{
				customCanary:    customCanary,
				defaultLauncher: defaultLauncher,
				pathBinary:      pathBinary,
			},
		}
		host := deployTestHost()
		host.EvenerPath = ""
		f := newRestartRecoveryFixtureForHost(t, host, runner, buildinfo.Version)
		if _, err := f.manager.Ensure(t.Context(), f.host.Name); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		plan, err := f.m.Plan(t.Context(), appwire.HostPlanParams{Name: f.host.Name})
		if err != nil || plan.HostPlanPlanned == nil || plan.Plan.TargetPath != defaultLauncher {
			t.Fatalf("Plan = (%+v, %v), want planned with TargetPath=%q", plan, err, defaultLauncher)
		}
		// Switch the live probe to report an unmatchable custom basename before Deploy runs.
		f.runner.mu.Lock()
		f.runner.launchPath = customCanary
		f.runner.resolvedLaunchPath = customCanary
		f.runner.mu.Unlock()
		deploy, err := f.m.Deploy(t.Context(), appwire.HostDeployParams{
			Name: f.host.Name, Token: plan.Token, OperationID: "deploy-custom-canary-mismatch",
		})
		if err != nil {
			t.Fatalf("Deploy admission: %v", err)
		}
		f.m.cfg.opsWG.Wait()
		record := assertOpState(t, f.store, deploy.ID, hostops.StateFailed)
		if record.Result == nil || record.Result.Diagnostic == nil || record.Result.Diagnostic.Code != appwire.HostDiagnosticCodeEvenerPathMismatch {
			t.Fatalf("record.Result = %+v, want diagnostic %q", record.Result, appwire.HostDiagnosticCodeEvenerPathMismatch)
		}
		f.runner.assertState(t, 0, 0, 0, 0, endpointBuildA, endpointStartA)
	})

	t.Run("deploy-only plan passes confirmed non-empty target through instead of SSH PATH", func(t *testing.T) {
		runner := &endpointRemoteRunner{
			diskVersion:        endpointBuildB,
			runningVersion:     endpointBuildB,
			startedAt:          endpointStartA,
			restartSupported:   true,
			pathEvener:         pathBinary,
			defaultLauncher:    defaultLauncher,
			launchPath:         customCanary,
			resolvedLaunchPath: customCanary,
			resolvePaths: map[string]string{
				defaultLauncher: defaultLauncher,
				pathBinary:      pathBinary,
			},
		}
		host := deployTestHost()
		host.EvenerPath = ""
		f := newRestartRecoveryFixtureForHost(t, host, runner, buildinfo.Version)
		if _, err := f.manager.Ensure(t.Context(), f.host.Name); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		plan, err := f.m.Plan(t.Context(), appwire.HostPlanParams{Name: f.host.Name})
		if err != nil || plan.HostPlanPlanned == nil || plan.Plan.RestartFollows {
			t.Fatalf("deploy-only Plan = (%+v, %v), want planned with RestartFollows=false", plan, err)
		}
		if plan.Plan.TargetPath != defaultLauncher {
			t.Fatalf("Plan.TargetPath = %q, want %q", plan.Plan.TargetPath, defaultLauncher)
		}
		deploy, err := f.m.Deploy(t.Context(), appwire.HostDeployParams{
			Name: f.host.Name, Token: plan.Token, OperationID: "deploy-only-confirmed-target",
		})
		if err != nil {
			t.Fatalf("Deploy admission: %v", err)
		}
		f.m.cfg.opsWG.Wait()
		assertOpState(t, f.store, deploy.ID, hostops.StateComplete)
		f.runner.mu.Lock()
		wrotePath := f.runner.lastWriteTarget
		f.runner.mu.Unlock()
		if wrotePath != defaultLauncher {
			t.Fatalf("pushed write target = %q, want confirmed plan target %q (must never substitute SSH PATH %q)",
				wrotePath, defaultLauncher, pathBinary)
		}
	})
}

// TestDeployOnlyPushCreatesMissingImplicitDefaultDirAndKeepsExplicitRefusal
// proves that a deploy-only push targeting the confirmed implicit default
// (~/.local/bin/evener, unset evener_path) creates ~/.local/bin via mkdir -p
// and writes to ~/.local/bin/evener rather than rejecting the missing directory
// or falling back to SSH PATH, while an explicitly configured evener_path with
// a missing parent directory still refuses without mkdir.
func TestDeployOnlyPushCreatesMissingImplicitDefaultDirAndKeepsExplicitRefusal(t *testing.T) {
	sha, dirty, channel := buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel
	t.Cleanup(func() { buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel = sha, dirty, channel })
	buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel = endpointBuildB, "", ""

	const (
		customCanary    = "/opt/evener-canary"
		defaultLauncher = "/home/ops/.local/bin/evener"
		pathBinary      = "/usr/local/bin/evener"
	)

	t.Run("unset evener_path deploy-only push creates missing ~/.local/bin and writes confirmed target", func(t *testing.T) {
		runner := &endpointRemoteRunner{
			diskVersion:        endpointBuildB,
			runningVersion:     endpointBuildB,
			startedAt:          endpointStartA,
			restartSupported:   true,
			pathEvener:         pathBinary,
			launchPath:         customCanary,
			resolvedLaunchPath: customCanary,
			missingLocalBinDir: true,
			resolvePaths: map[string]string{
				pathBinary: pathBinary,
			},
		}
		host := deployTestHost()
		host.EvenerPath = ""
		f := newRestartRecoveryFixtureForHost(t, host, runner, buildinfo.Version)
		if _, err := f.manager.Ensure(t.Context(), f.host.Name); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		plan, err := f.m.Plan(t.Context(), appwire.HostPlanParams{Name: f.host.Name})
		if err != nil || plan.HostPlanPlanned == nil || plan.Plan.RestartFollows {
			t.Fatalf("deploy-only Plan = (%+v, %v), want planned with RestartFollows=false", plan, err)
		}
		if plan.Plan.TargetPath != defaultLauncher {
			t.Fatalf("Plan.TargetPath = %q, want %q", plan.Plan.TargetPath, defaultLauncher)
		}
		deploy, err := f.m.Deploy(t.Context(), appwire.HostDeployParams{
			Name: f.host.Name, Token: plan.Token, OperationID: "deploy-only-create-default-dir",
		})
		if err != nil {
			t.Fatalf("Deploy admission: %v", err)
		}
		f.m.cfg.opsWG.Wait()
		assertOpState(t, f.store, deploy.ID, hostops.StateComplete)
		f.runner.mu.Lock()
		wrotePath, mkdirDirs := f.runner.lastWriteTarget, append([]string(nil), f.runner.mkdirDirs...)
		f.runner.mu.Unlock()
		if wrotePath != defaultLauncher {
			t.Fatalf("pushed write target = %q, want %q (must never substitute SSH PATH %q)", wrotePath, defaultLauncher, pathBinary)
		}
		if len(mkdirDirs) != 1 || mkdirDirs[0] != "/home/ops/.local/bin" {
			t.Fatalf("mkdirDirs = %v, want [/home/ops/.local/bin]", mkdirDirs)
		}
	})

	t.Run("explicit evener_path with missing parent dir refuses without mkdir", func(t *testing.T) {
		const explicitMissing = "/opt/missing/bin/evener"
		runner := &endpointRemoteRunner{
			diskVersion:        endpointBuildB,
			runningVersion:     endpointBuildB,
			startedAt:          endpointStartA,
			restartSupported:   true,
			launchPath:         explicitMissing,
			resolvedLaunchPath: explicitMissing,
			resolvePaths: map[string]string{
				explicitMissing: explicitMissing,
			},
		}
		host := deployTestHost()
		host.EvenerPath = explicitMissing
		f := newRestartRecoveryFixtureForHost(t, host, runner, buildinfo.Version)
		if _, err := f.manager.Ensure(t.Context(), f.host.Name); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
		plan, err := f.m.Plan(t.Context(), appwire.HostPlanParams{Name: f.host.Name})
		if err != nil || plan.HostPlanPlanned == nil {
			t.Fatalf("Plan = (%+v, %v), want planned", plan, err)
		}
		deploy, err := f.m.Deploy(t.Context(), appwire.HostDeployParams{
			Name: f.host.Name, Token: plan.Token, OperationID: "explicit-missing-dir",
		})
		if err != nil {
			t.Fatalf("Deploy admission: %v", err)
		}
		f.m.cfg.opsWG.Wait()
		assertOpState(t, f.store, deploy.ID, hostops.StateFailed)
		f.runner.mu.Lock()
		mkdirCount := len(f.runner.mkdirDirs)
		f.runner.mu.Unlock()
		if mkdirCount != 0 {
			t.Fatalf("mkdir called %d times for explicit evener_path, want 0", mkdirCount)
		}
		f.runner.assertState(t, 0, 0, 0, 0, endpointBuildB, endpointStartA)
	})
}

// TestStandaloneRestartOnRunningV0334HubUsesAppWireRestart proves that
// standalone Restart on a running v0.3.34-style hub (unset evener_path, no
// pending deployment, evener/host/running omits launchPath and restartSupported)
// tries evener/hub/restart over AppWire and verifies the successor, while a
// peer that truly lacks evener/hub/restart (or has an explicit evener_path
// override without executable-match evidence) still surfaces OldRemoteBinary.
func TestStandaloneRestartOnRunningV0334HubUsesAppWireRestart(t *testing.T) {
	for _, tc := range []struct {
		name               string
		evenerPath         string
		serveHubRestartRPC bool
		wantState          hostops.State
		wantCode           string
		wantInPlace        int
		wantStart          string
	}{
		{
			name:               "running v0.3.34 hub with unset evener_path restarts via AppWire",
			evenerPath:         "",
			serveHubRestartRPC: true,
			wantState:          hostops.StateComplete,
			wantInPlace:        1,
			wantStart:          endpointStartB,
		},
		{
			name:               "running hub lacking evener/hub/restart still reports OldRemoteBinary",
			evenerPath:         "",
			serveHubRestartRPC: false,
			wantState:          hostops.StateFailed,
			wantCode:           appwire.HostDiagnosticCodeOldRemoteBinary,
			wantInPlace:        0,
			wantStart:          endpointStartA,
		},
		{
			name:               "explicit evener_path keeps executable-match guard without probe metadata",
			evenerPath:         "/opt/evener/bin/evener",
			serveHubRestartRPC: true,
			wantState:          hostops.StateFailed,
			wantCode:           appwire.HostDiagnosticCodeOldRemoteBinary,
			wantInPlace:        0,
			wantStart:          endpointStartA,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &endpointRemoteRunner{
				diskVersion:           "v0.3.34",
				runningVersion:        "v0.3.34",
				startedAt:             endpointStartA,
				defaultLauncher:       "/home/ops/.local/bin/evener",
				restartSupported:      false,
				omitLaunchPathOnProbe: true,
				serveHubRestartRPC:    tc.serveHubRestartRPC,
			}
			host := deployTestHost()
			host.EvenerPath = tc.evenerPath
			f := newRestartRecoveryFixtureForHost(t, host, runner, func() string { return "v0.3.34" })
			if _, err := f.manager.Ensure(t.Context(), f.host.Name); err != nil {
				t.Fatalf("Ensure: %v", err)
			}
			restart := admitRestartWhenGateFree(t, f.m, appwire.HostRestartParams{
				Name: f.host.Name, Generation: f.host.Generation, IncarnationID: f.host.IncarnationID,
				OperationID: "restart-v0334-" + tc.name,
			})
			f.m.cfg.opsWG.Wait()
			record := assertOpState(t, f.store, restart.ID, tc.wantState)
			if tc.wantCode != "" {
				if record.Result == nil || record.Result.Diagnostic == nil || record.Result.Diagnostic.Code != tc.wantCode {
					t.Fatalf("record.Result = %+v, want diagnostic %q", record.Result, tc.wantCode)
				}
			} else if record.Result == nil || !record.Result.OK {
				t.Fatalf("record.Result = %+v, want OK:true", record.Result)
			}
			f.runner.assertState(t, 0, 0, 0, tc.wantInPlace, "v0.3.34", tc.wantStart)
		})
	}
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

// waitHostDetachedAndQuiescent waits until the dropped channel's supervisor
// has cleared the dead channel and released the per-host gate before parking
// in its backoff sleep, so subsequent Restart/Ensure calls never race the
// supervisor's teardown critical section.
func waitHostDetachedAndQuiescent(t *testing.T, m *hubHostManager, manager *sshconn.Manager, hostName string) {
	t.Helper()
	testwait.Until(t, "supervisor teardown to detach and release host gate", func() bool {
		if manager.Attached(hostName) {
			return false
		}
		release, err := m.cfg.gate.TryAcquire(hostName, hostops.Holder{Kind: hostops.HolderPlan})
		if err != nil {
			return false
		}
		release()
		return true
	})
}

// admitRestartWhenGateFree submits Restart once any retiring channel supervisor
// has released the transient host gate, failing immediately on any non-busy error.
func admitRestartWhenGateFree(t *testing.T, m *hubHostManager, params appwire.HostRestartParams) appwire.HostRestartResponse {
	t.Helper()
	var resp appwire.HostRestartResponse
	testwait.Until(t, "host gate free for Restart admission", func() bool {
		var err error
		resp, err = m.Restart(t.Context(), params)
		if err == nil {
			return true
		}
		if data, ok := typedWireErrorData(err); ok && data.EvenerErrorInfo == appwire.ErrorHostBusyTransient {
			return false
		}
		t.Fatalf("Restart admission: %v", err)
		return false
	})
	return resp
}

func newEndpointHub(t *testing.T, runner *endpointRemoteRunner, artifact func() string) (*hubHostManager, *sshconn.Manager, *hostops.Store, hostreg.Host) {
	t.Helper()
	return newEndpointHubForHost(t, deployTestHost(), runner, artifact)
}

func newEndpointHubForHost(t *testing.T, host hostreg.Host, runner *endpointRemoteRunner, artifact func() string) (*hubHostManager, *sshconn.Manager, *hostops.Store, hostreg.Host) {
	t.Helper()
	registry, err := hostreg.New([]hostreg.Host{host})
	if err != nil {
		t.Fatal(err)
	}
	host, _ = registry.Get(host.Name)
	store, err := hostops.Open(hostops.StorePath(t.TempDir()), hostops.RetentionPolicy{})
	if err != nil {
		t.Fatal(err)
	}
	opts := sshconn.Options{
		Runner:      runner,
		Stderr:      io.Discard,
		BackoffBase: time.Hour,
		BackoffMax:  time.Hour,
	}
	if artifact != nil {
		opts.BuildBinary = func(_ context.Context, _, _, out string) error {
			runner.mu.Lock()
			runner.builds++
			runner.mu.Unlock()
			return os.WriteFile(out, []byte(artifact()), 0o700)
		}
	}
	manager := sshconn.New(registry, opts)
	t.Cleanup(func() { _ = manager.Close() })
	m := newHubHostManager(nil, manager, hubcore.WebConfig{
		RemoteHostOpsStore: store,
		HubBootID:          "endpoint-test-boot",
	}, deployTestConfigPath(t, host), registry, testLogger(t))
	t.Cleanup(func() { m.ShutdownHostOperations(operationsShutdownTimeout) })
	return m, manager, store, host
}

// restartRecoveryFixture bundles the hub manager, connection manager, operations
// store, host entry and remote runner that the host restart and recovery tests
// build.
type restartRecoveryFixture struct {
	m       *hubHostManager
	manager *sshconn.Manager
	store   *hostops.Store
	host    hostreg.Host
	runner  *endpointRemoteRunner
}

func newRestartRecoveryFixture(t *testing.T, runner *endpointRemoteRunner, artifact func() string) *restartRecoveryFixture {
	t.Helper()
	m, manager, store, host := newEndpointHub(t, runner, artifact)
	return &restartRecoveryFixture{m: m, manager: manager, store: store, host: host, runner: runner}
}

func newRestartRecoveryFixtureForHost(t *testing.T, host hostreg.Host, runner *endpointRemoteRunner, artifact func() string) *restartRecoveryFixture {
	t.Helper()
	m, manager, store, registered := newEndpointHubForHost(t, host, runner, artifact)
	return &restartRecoveryFixture{m: m, manager: manager, store: store, host: registered, runner: runner}
}

// endpointRemoteRunner models a remote host strictly at the endpoint + AppWire
// boundary: uname, env probe, launch-check, hub endpoint --json, cat > push,
// nohup start, and AppWire bridge (initialize, evener/host/running,
// evener/hub/restart). Any unexpected SSH command fails immediately.
type endpointRemoteRunner struct {
	mu                    sync.Mutex
	diskVersion           string
	runningVersion        string
	startedAt             string
	unameS                string
	unameM                string
	defaultLauncher       string
	pathEvener            string
	launchPath            string
	resolvedLaunchPath    string
	installVersion        string
	probeStartOffset      time.Duration
	resolvePaths          map[string]string
	postInstallTarget     string
	lastInstallShareDir   string
	lastInstallBindir     string
	lastInstallRef        string
	lastWriteTarget       string
	mkdirDirs             []string
	missingLocalBinDir    bool
	serveHubRestartRPC    bool
	onDrop                func()
	missing               bool
	missingError          error
	launchError           error
	failFirstWrite        bool
	failFirstInstall      bool
	dropBridgeAfterVerify bool
	dropBeforeInPlaceExec bool
	crashOnInPlaceDrop    bool
	blockBridge           bool
	omitLaunchPathOnProbe bool
	restartSupported      bool
	// delayFirstRunningProbe stalls the first evener/host/running response once,
	// simulating a slow probe round trip on a loaded host.
	delayFirstRunningProbe time.Duration
	// delaySecondRunningProbe stalls the second evener/host/running
	// response once; this test uses it to pin the production probe
	// deadline at Deploy admission, whose under-gate probe shares the
	// planProbe seam with Plan.
	delaySecondRunningProbe time.Duration
	builds                  int
	writes                  int
	installs                int
	starts                  int
	inPlaceRestarts         int
	startTick               int
	streams                 []*probeFakeStdio
}

func (r *endpointRemoteRunner) nextStartLocked() string {
	if r.startTick == 0 && r.startedAt == endpointStartA {
		r.startTick = 1
	}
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
		if r.unameS != "" {
			return []byte(r.unameS + "\n"), nil
		}
		return []byte("Linux\n"), nil
	case strings.HasSuffix(command, "uname -m"):
		if r.unameM != "" {
			return []byte(r.unameM + "\n"), nil
		}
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
		out := fmt.Appendf(nil, `{"hub_endpoint_schema":1,"protocol":%q,"version":%q,"launch_flags":["api-log"]}`, appwire.ProtocolVersion, r.diskVersion)
		if r.dropBridgeAfterVerify && r.writes > 0 {
			r.dropBridgeAfterVerify = false
			onDrop := r.onDrop
			for _, s := range r.streams {
				_ = s.Kill()
			}
			if onDrop != nil {
				r.mu.Unlock()
				onDrop()
				r.mu.Lock()
			}
		}
		return out, nil
	case strings.Contains(command, "if test -x"), strings.Contains(command, "if test -e"):
		if r.missing {
			return nil, r.missingError
		}
		return nil, nil
	case strings.Contains(command, "mkdir -p "):
		if _, rest, ok := strings.Cut(remote, "mkdir -p "); ok {
			dir := strings.Trim(strings.TrimSpace(rest), "'\"")
			r.mkdirDirs = append(r.mkdirDirs, dir)
			if dir == "/home/ops/.local/bin" {
				r.missingLocalBinDir = false
			}
		}
		return nil, nil
	case strings.Contains(command, "test -d "):
		if strings.Contains(remote, "/opt/evener/bin") {
			return nil, nil
		}
		if strings.Contains(remote, "/home/ops/.local/bin") && !r.missingLocalBinDir {
			return nil, nil
		}
		return nil, errors.New("exit status 1")
	case strings.Contains(command, `if [ -e "$p" ] || [ -L "$p" ]; then exit 1; fi`):
		if strings.Contains(remote, "/home/ops/.local/bin/evener") && !r.missingLocalBinDir {
			return []byte("/home/ops/.local/bin/evener\n"), nil
		}
		return nil, errors.New("exit status 1")
	case strings.Contains(command, `"${HOME-}/.local/bin/evener"`):
		if r.defaultLauncher != "" {
			return []byte(r.defaultLauncher + "\n"), nil
		}
		return nil, nil
	case strings.Contains(command, "command -v evener"):
		// Simulate non-interactive SSH PATH (optionally exposing a separate binary).
		if r.pathEvener != "" {
			return []byte(r.pathEvener + "\n"), nil
		}
		return nil, nil
	case strings.Contains(command, "evener_resolve"):
		if len(r.resolvePaths) > 0 {
			for p, target := range r.resolvePaths {
				if strings.Contains(remote, "'"+p+"'") || strings.Contains(remote, " "+p) {
					return []byte(target + "\n"), nil
				}
			}
		}
		if strings.Contains(remote, "/home/ops/.local/bin/evener") && r.writes == 0 {
			return nil, errors.New("exit status 42")
		}
		return []byte("/opt/evener/bin/evener\n"), nil
	case strings.Contains(command, "EVENER_SHARE_BINDIR="):
		r.installs++
		extractEnv := func(key string) string {
			if _, rest, ok := strings.Cut(remote, key+"="); ok {
				field := rest
				if i := strings.IndexAny(field, " \t\n"); i >= 0 {
					field = field[:i]
				}
				return strings.Trim(field, "'\"")
			}
			return ""
		}
		r.lastInstallShareDir = extractEnv("EVENER_SHARE_BINDIR")
		r.lastInstallBindir = extractEnv("BINDIR")
		r.lastInstallRef = extractEnv("EVENER_INSTALL_VERSION")
		if r.installs == 1 && r.failFirstInstall {
			onDrop := r.onDrop
			for _, s := range r.streams {
				_ = s.Kill()
			}
			if onDrop != nil {
				r.mu.Unlock()
				onDrop()
				r.mu.Lock()
			}
			return nil, errors.New("ssh transport dropped mid-install")
		}
		if r.installVersion != "" {
			r.diskVersion = r.installVersion
		}
		if r.postInstallTarget != "" && r.resolvePaths != nil {
			if _, ok := r.resolvePaths["/usr/local/bin/evener"]; ok {
				r.resolvePaths["/usr/local/bin/evener"] = r.postInstallTarget
			}
		}
		r.missing = false
		return nil, nil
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
		if _, rest, ok := strings.Cut(remote, "mv "); ok {
			if fields := strings.Fields(rest); len(fields) >= 2 {
				r.lastWriteTarget = strings.Trim(fields[1], "'\"")
			}
		}
		return nil, nil
	default:
		return nil, fmt.Errorf("unexpected remote command: %v", argv)
	}
}

func (r *endpointRemoteRunner) Start(context.Context, []string, io.Writer) (sshconn.Stdio, error) {
	r.mu.Lock()
	present := r.runningVersion != ""
	blocked := r.blockBridge
	r.mu.Unlock()
	if !present || blocked {
		return nil, errors.New("no listener")
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	stdio := &probeFakeStdio{inW: inW, outR: outR, inR: inR, outW: outW, waitDone: make(chan struct{})}
	r.mu.Lock()
	r.streams = append(r.streams, stdio)
	r.mu.Unlock()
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
				delay := r.delayFirstRunningProbe
				r.delayFirstRunningProbe = 0
				if delay == 0 {
					delay = r.delaySecondRunningProbe
					r.delaySecondRunningProbe = 0
				}
				lp := r.launchPath
				if lp == "" && !r.omitLaunchPathOnProbe {
					lp = "/opt/evener/bin/evener"
				}
				rlp := r.resolvedLaunchPath
				if rlp == "" && !r.omitLaunchPathOnProbe {
					rlp = lp
				}
				if r.omitLaunchPathOnProbe {
					lp = ""
					rlp = ""
				}
				probeStart := r.startedAt
				if r.probeStartOffset != 0 && probeStart != "" {
					if parsed, err := time.Parse(time.RFC3339, probeStart); err == nil {
						probeStart = parsed.Add(r.probeStartOffset).UTC().Format(time.RFC3339)
					}
				}
				resp := appwire.HostRunningResponse{
					BuildRevision:      r.runningVersion,
					Healthy:            true,
					ProcessStartTime:   probeStart,
					LaunchPath:         lp,
					ResolvedLaunchPath: rlp,
					RestartSupported:   r.restartSupported,
				}
				r.mu.Unlock()
				if delay > 0 {
					time.Sleep(delay)
				}
				response = appwire.ResponseMessage(msg.Request.ID, resp)
			case appwire.MethodEvenerHubRestart:
				r.mu.Lock()
				if !r.restartSupported && !r.serveHubRestartRPC {
					r.mu.Unlock()
					response = appwire.ErrorMessage(msg.Request.ID, appwire.MethodNotFound(msg.Request.Method))
					break
				}
				if r.dropBeforeInPlaceExec {
					r.dropBeforeInPlaceExec = false
					r.blockBridge = true
					if r.crashOnInPlaceDrop {
						r.runningVersion, r.startedAt = "", ""
					}
					r.mu.Unlock()
					_ = stdio.Kill()
					return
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
