package hub

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/testperm"
	"primeradiant.com/evener/internal/selfupdate"
)

func TestHubRestartRefusesUnsupportedPlatform(t *testing.T) {
	previous := hubRestartSupported
	hubRestartSupported = func() bool { return false }
	t.Cleanup(func() { hubRestartSupported = previous })

	_, err := hubRestart(context.Background(), appwire.HubRestartParams{})
	if !errors.Is(err, errInPlaceRestartUnsupported) {
		t.Fatalf("hubRestart error = %v, want %v", err, errInPlaceRestartUnsupported)
	}
	assertEvenerErrorInfo(t, err, appwire.ErrorInPlaceRestartUnsupported)
}

func TestHubRestartRefusesMissingLaunchPath(t *testing.T) {
	previousSupported := hubRestartSupported
	hubRestartSupported = func() bool { return true }
	t.Cleanup(func() { hubRestartSupported = previousSupported })

	previousPath := hubLaunchEntrypoint
	hubLaunchEntrypoint = ""
	t.Cleanup(func() { hubLaunchEntrypoint = previousPath })
	previousLaunchErr := errHubLaunchEntrypoint
	errHubLaunchEntrypoint = nil
	t.Cleanup(func() { errHubLaunchEntrypoint = previousLaunchErr })

	_, err := hubRestart(context.Background(), appwire.HubRestartParams{})
	if !errors.Is(err, errHubRestartLaunchPath) {
		t.Fatalf("hubRestart error = %v, want %v", err, errHubRestartLaunchPath)
	}
	assertEvenerErrorInfo(t, err, appwire.ErrorInPlaceRestartUnsupported)
}

func TestHubRestartRefusesNonEvenerTarget(t *testing.T) {
	previousSupported := hubRestartSupported
	hubRestartSupported = func() bool { return true }
	t.Cleanup(func() { hubRestartSupported = previousSupported })

	previousPath := hubLaunchEntrypoint
	hubLaunchEntrypoint = writeProbeScript(t, "echo 'git version 2.43.0'")
	t.Cleanup(func() { hubLaunchEntrypoint = previousPath })

	if _, err := hubRestart(context.Background(), appwire.HubRestartParams{}); err == nil {
		t.Fatal("hubRestart accepted a non-Evener binary")
	}
}

func TestHubRestartRefusesRepointedMalformedConfigSymlink(t *testing.T) {
	setBuild(t, "abc1234", "release")
	t.Cleanup(func() { hubUpdateMu = sync.Mutex{} })

	previousSupported := hubRestartSupported
	hubRestartSupported = func() bool { return true }
	t.Cleanup(func() { hubRestartSupported = previousSupported })

	dir := t.TempDir()
	goodCfg := filepath.Join(dir, "good.toml")
	badCfg := filepath.Join(dir, "bad.toml")
	linkCfg := filepath.Join(dir, "hub.toml")
	if err := os.WriteFile(goodCfg, []byte("addr = \"127.0.0.1:9180\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badCfg, []byte("addr = [\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(badCfg, linkCfg); err != nil {
		t.Fatal(err)
	}

	// Build a real evener binary once per test binary (shared liveStackBinaries
	// cache) so hubRestart executes the actual production `hub endpoint --json`
	// TOML parser in the process's own cwd and environment.
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("abs repo root: %v", err)
	}
	bin := filepath.Join(liveStackBinaries(t, repoRoot), "evener")
	previousPath := hubLaunchEntrypoint
	hubLaunchEntrypoint = bin
	t.Cleanup(func() { hubLaunchEntrypoint = previousPath })
	previousLaunchErr := errHubLaunchEntrypoint
	errHubLaunchEntrypoint = nil
	t.Cleanup(func() { errHubLaunchEntrypoint = previousLaunchErr })

	// Launch through the relative config symlink from dir to prove cwd + symlink
	// + env resolution match what syscall.Exec inherits.
	t.Chdir(dir)
	previousArgs := hubProcessArgs
	hubProcessArgs = func() []string { return []string{bin, "hub", "--config", "./hub.toml"} }
	t.Cleanup(func() { hubProcessArgs = previousArgs })

	scheduled := 0
	previousSchedule := scheduleHubRestartOnly
	scheduleHubRestartOnly = func(context.Context, restartPin, string, []string) { scheduled++ }
	t.Cleanup(func() { scheduleHubRestartOnly = previousSchedule })

	_, err = hubRestart(context.Background(), appwire.HubRestartParams{})
	if err == nil {
		t.Fatal("hubRestart scheduled an exec despite repointed malformed hub.toml symlink")
	}
	assertEvenerErrorInfo(t, err, appwire.ErrorRestartConfigInvalid)
	if scheduled != 0 {
		t.Fatalf("scheduled = %d, want 0 on malformed config symlink", scheduled)
	}

	// Repoint the symlink back to the valid config: hubRestart now succeeds.
	if err := os.Remove(linkCfg); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(goodCfg, linkCfg); err != nil {
		t.Fatal(err)
	}
	resp, err := hubRestart(context.Background(), appwire.HubRestartParams{})
	if err != nil {
		t.Fatalf("hubRestart with valid config symlink: %v", err)
	}
	if !resp.Restarting || scheduled != 1 {
		t.Fatalf("resp=%+v scheduled=%d, want restarting=true scheduled=1", resp, scheduled)
	}
}

func TestHubRestartRefusesMovedStateRootOrRepointedConfig(t *testing.T) {
	setBuild(t, "abc1234", "release")
	t.Cleanup(func() { hubUpdateMu = sync.Mutex{} })

	previousSupported := hubRestartSupported
	hubRestartSupported = func() bool { return true }
	t.Cleanup(func() { hubRestartSupported = previousSupported })

	dir := t.TempDir()
	stateA := filepath.Join(dir, "state-a")
	stateB := filepath.Join(dir, "state-b")
	goodCfg := filepath.Join(dir, "good.toml")
	otherCfg := filepath.Join(dir, "other.toml")
	linkCfg := filepath.Join(dir, "hub.toml")
	writeTOML := func(path, addr, root string) {
		t.Helper()
		content := "addr = \"" + addr + "\"\nhub_state_root = \"" + root + "\"\n"
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeTOML(goodCfg, "127.0.0.1:19180", stateA)
	writeTOML(otherCfg, "127.0.0.1:19180", stateB)
	if err := os.Symlink(goodCfg, linkCfg); err != nil {
		t.Fatal(err)
	}
	goodCanonical, err := filepath.EvalSymlinks(goodCfg)
	if err != nil {
		t.Fatal(err)
	}
	prevPublished := setHubPublishedEndpoint(goodCanonical, stateA, true)
	t.Cleanup(func() { restoreHubPublishedEndpoint(prevPublished) })

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("abs repo root: %v", err)
	}
	bin := filepath.Join(liveStackBinaries(t, repoRoot), "evener")
	previousPath := hubLaunchEntrypoint
	hubLaunchEntrypoint = bin
	t.Cleanup(func() { hubLaunchEntrypoint = previousPath })
	previousLaunchErr := errHubLaunchEntrypoint
	errHubLaunchEntrypoint = nil
	t.Cleanup(func() { errHubLaunchEntrypoint = previousLaunchErr })

	t.Chdir(dir)
	previousArgs := hubProcessArgs
	hubProcessArgs = func() []string { return []string{bin, "hub", "--config", "./hub.toml"} }
	t.Cleanup(func() { hubProcessArgs = previousArgs })

	scheduled := 0
	previousSchedule := scheduleHubRestartOnly
	scheduleHubRestartOnly = func(context.Context, restartPin, string, []string) { scheduled++ }
	t.Cleanup(func() { scheduleHubRestartOnly = previousSchedule })

	// 1. Repointing the config symlink to another valid TOML with a different
	// hub_state_root must refuse with RestartConfigInvalid while staying attached.
	if err := os.Remove(linkCfg); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(otherCfg, linkCfg); err != nil {
		t.Fatal(err)
	}
	_, err = hubRestart(context.Background(), appwire.HubRestartParams{})
	if err == nil {
		t.Fatal("hubRestart scheduled exec after config symlink moved to a different hub_state_root")
	}
	assertEvenerErrorInfo(t, err, appwire.ErrorRestartConfigInvalid)
	if scheduled != 0 {
		t.Fatalf("scheduled = %d, want 0 after symlink redirect", scheduled)
	}

	// 2. Same config symlink restored, but editing hub_state_root in place also refuses.
	if err := os.Remove(linkCfg); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(goodCfg, linkCfg); err != nil {
		t.Fatal(err)
	}
	writeTOML(goodCfg, "127.0.0.1:19180", stateB)
	_, err = hubRestart(context.Background(), appwire.HubRestartParams{})
	if err == nil {
		t.Fatal("hubRestart scheduled exec after hub_state_root changed in place")
	}
	assertEvenerErrorInfo(t, err, appwire.ErrorRestartConfigInvalid)
	if scheduled != 0 {
		t.Fatalf("scheduled = %d, want 0 after state root change", scheduled)
	}

	// 3. Listener change within the same canonical config and state root succeeds.
	writeTOML(goodCfg, "127.0.0.1:19181", stateA)
	resp, err := hubRestart(context.Background(), appwire.HubRestartParams{})
	if err != nil {
		t.Fatalf("hubRestart after in-place listener change: %v", err)
	}
	if !resp.Restarting || scheduled != 1 {
		t.Fatalf("resp=%+v scheduled=%d, want restarting=true scheduled=1", resp, scheduled)
	}
}

func TestHubRestartForwardsAddrOverrideToEndpointValidation(t *testing.T) {
	setBuild(t, "abc1234", "release")
	t.Cleanup(func() { hubUpdateMu = sync.Mutex{} })

	previousSupported := hubRestartSupported
	hubRestartSupported = func() bool { return true }
	t.Cleanup(func() { hubRestartSupported = previousSupported })

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "hub.toml")
	if err := os.WriteFile(cfgPath, []byte("hub_state_root = \""+filepath.Join(dir, "state")+"\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("abs repo root: %v", err)
	}
	bin := filepath.Join(liveStackBinaries(t, repoRoot), "evener")
	previousPath := hubLaunchEntrypoint
	hubLaunchEntrypoint = bin
	t.Cleanup(func() { hubLaunchEntrypoint = previousPath })
	previousLaunchErr := errHubLaunchEntrypoint
	errHubLaunchEntrypoint = nil
	t.Cleanup(func() { errHubLaunchEntrypoint = previousLaunchErr })

	// Empty EVENER_HUB_LISTEN_ADDR is invalid when no --addr flag overrides it,
	// but startup accepts a valid --addr override under flag > env > config
	// precedence. Staged endpoint validation must honor that same --addr.
	t.Setenv("EVENER_HUB_LISTEN_ADDR", "")

	cases := []struct {
		name           string
		ctx            context.Context
		procArgs       []string
		boundAddr      string
		bindEphemeral  bool
		wantEndpoint   []string
		wantRestartArg string
		wantArgs       []string
	}{
		{
			name:           "direct browser explicit --addr overrides empty env",
			ctx:            context.Background(),
			procArgs:       []string{bin, "hub", "--config", cfgPath, "--addr", "127.0.0.1:19180"},
			wantEndpoint:   []string{"hub", "endpoint", "--json", "--config=" + cfgPath, "--addr=127.0.0.1:19180"},
			wantRestartArg: "127.0.0.1:19180",
		},
		{
			name:           "direct browser ephemeral :0 forwards bound port",
			ctx:            context.Background(),
			procArgs:       []string{bin, "hub", "--config=" + cfgPath, "-addr=127.0.0.1:0"},
			boundAddr:      "127.0.0.1:43210",
			bindEphemeral:  true,
			wantEndpoint:   []string{"hub", "endpoint", "--json", "--config=" + cfgPath, "--addr=127.0.0.1:43210"},
			wantRestartArg: "127.0.0.1:43210",
		},
		{
			name:           "bridge origin ephemeral :0 keeps port zero",
			ctx:            withHostRoutingOrigin(context.Background(), hostRoutingOriginBridge),
			procArgs:       []string{bin, "hub", "--config", cfgPath, "--addr", "127.0.0.1:0"},
			boundAddr:      "127.0.0.1:43210",
			bindEphemeral:  true,
			wantEndpoint:   []string{"hub", "endpoint", "--json", "--config=" + cfgPath, "--addr=127.0.0.1:0"},
			wantRestartArg: "127.0.0.1:0",
		},
		{
			// A replacement binary may be an older release that does not
			// register --wait-lock, so the one-shot startup grace must not
			// travel through an in-place restart.
			name:           "direct browser drops --wait-lock and its value",
			ctx:            context.Background(),
			procArgs:       []string{bin, "hub", "--config", cfgPath, "--wait-lock", "2s", "--addr", "127.0.0.1:19180"},
			wantEndpoint:   []string{"hub", "endpoint", "--json", "--config=" + cfgPath, "--addr=127.0.0.1:19180"},
			wantRestartArg: "127.0.0.1:19180",
			wantArgs:       []string{"hub", "--config", cfgPath, "--addr", "127.0.0.1:19180"},
		},
		{
			name:           "bridge origin drops --wait-lock=value",
			ctx:            withHostRoutingOrigin(context.Background(), hostRoutingOriginBridge),
			procArgs:       []string{bin, "hub", "--config=" + cfgPath, "--wait-lock=3s", "--addr=127.0.0.1:0"},
			boundAddr:      "127.0.0.1:43210",
			bindEphemeral:  true,
			wantEndpoint:   []string{"hub", "endpoint", "--json", "--config=" + cfgPath, "--addr=127.0.0.1:0"},
			wantRestartArg: "127.0.0.1:0",
			wantArgs:       []string{"hub", "--config=" + cfgPath, "--addr=127.0.0.1:0"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hubUpdateMu = sync.Mutex{}
			prevArgs := hubProcessArgs
			hubProcessArgs = func() []string { return tc.procArgs }
			t.Cleanup(func() { hubProcessArgs = prevArgs })
			prevBound, prevEph := hubBoundAddr, hubBindWasEphemeral
			hubBoundAddr, hubBindWasEphemeral = tc.boundAddr, tc.bindEphemeral
			t.Cleanup(func() { hubBoundAddr, hubBindWasEphemeral = prevBound, prevEph })

			var scheduledArgs []string
			prevSchedule := scheduleHubRestartOnly
			scheduleHubRestartOnly = func(_ context.Context, _ restartPin, _ string, args []string) {
				scheduledArgs = append([]string(nil), args...)
			}
			t.Cleanup(func() { scheduleHubRestartOnly = prevSchedule })

			resp, err := hubRestart(tc.ctx, appwire.HubRestartParams{})
			if err != nil {
				t.Fatalf("hubRestart(%s): %v", tc.name, err)
			}
			if !resp.Restarting {
				t.Fatalf("resp.Restarting = false, want true")
			}
			if !strings.Contains(strings.Join(scheduledArgs, " "), tc.wantRestartArg) {
				t.Fatalf("scheduledArgs = %q, want %q", scheduledArgs, tc.wantRestartArg)
			}
			if tc.wantArgs != nil && strings.Join(scheduledArgs, "\x00") != strings.Join(tc.wantArgs, "\x00") {
				t.Fatalf("scheduledArgs = %q, want %q", scheduledArgs, tc.wantArgs)
			}
			restartArgs := hubRestartArgsForOrigin(tc.ctx, hubProcessArgs())
			gotEndpoint := hubEndpointCommandArgs(restartArgs)
			if strings.Join(gotEndpoint, "\x00") != strings.Join(tc.wantEndpoint, "\x00") {
				t.Fatalf("hubEndpointCommandArgs(%q) = %q, want %q", restartArgs, gotEndpoint, tc.wantEndpoint)
			}
		})
	}
}

func TestHubRestartRefusesHangingTarget(t *testing.T) {
	previousSupported := hubRestartSupported
	hubRestartSupported = func() bool { return true }
	t.Cleanup(func() { hubRestartSupported = previousSupported })

	previousPath := hubLaunchEntrypoint
	hubLaunchEntrypoint = writeProbeScript(t, "sleep 5")
	t.Cleanup(func() { hubLaunchEntrypoint = previousPath })

	previousTimeout := hubProbeTimeout
	hubProbeTimeout = 50 * time.Millisecond
	t.Cleanup(func() { hubProbeTimeout = previousTimeout })

	if _, err := hubRestart(context.Background(), appwire.HubRestartParams{}); !errors.Is(err, errHubProbeTimeout) {
		t.Fatalf("hubRestart error = %v, want the probe timeout", err)
	}
}

func TestHubRestartSchedulesAtLaunchPath(t *testing.T) {
	setBuild(t, "abc1234", "release")
	t.Cleanup(func() { hubUpdateMu = sync.Mutex{} })

	previousSupported := hubRestartSupported
	hubRestartSupported = func() bool { return true }
	t.Cleanup(func() { hubRestartSupported = previousSupported })

	path := writeProbeScript(t, "echo 'evener abc1234 (2026-10-21T00:00:00Z)'")
	previousPath := hubLaunchEntrypoint
	hubLaunchEntrypoint = path
	t.Cleanup(func() { hubLaunchEntrypoint = previousPath })

	previousArgs := hubProcessArgs
	hubProcessArgs = func() []string { return []string{path, "hub", "-addr", "127.0.0.1:9180"} }
	t.Cleanup(func() { hubProcessArgs = previousArgs })

	startedAt := time.Date(2026, 10, 21, 12, 0, 0, 123, time.UTC)
	previousStarted := hubProcessStartedAt
	hubProcessStartedAt = startedAt
	t.Cleanup(func() { hubProcessStartedAt = previousStarted })

	shareDir := t.TempDir()
	previousShare := hubLaunchShareBinDir
	hubLaunchShareBinDir = shareDir
	t.Cleanup(func() { hubLaunchShareBinDir = previousShare })

	type scheduleCall struct {
		pin    restartPin
		binary string
		args   []string
	}
	var calls []scheduleCall
	previousSchedule := scheduleHubRestartOnly
	scheduleHubRestartOnly = func(_ context.Context, pin restartPin, binary string, args []string) {
		calls = append(calls, scheduleCall{pin: pin, binary: binary, args: args})
	}
	t.Cleanup(func() { scheduleHubRestartOnly = previousSchedule })

	resp, err := hubRestart(context.Background(), appwire.HubRestartParams{})
	if err != nil {
		t.Fatalf("hubRestart: %v", err)
	}
	if !resp.Restarting {
		t.Fatal("response did not report restarting")
	}
	if resp.TargetVersion != "abc1234" {
		t.Fatalf("target version = %q, want abc1234", resp.TargetVersion)
	}
	if resp.CurrentVersion != buildinfo.Version() {
		t.Fatalf("current version = %q, want %q", resp.CurrentVersion, buildinfo.Version())
	}
	if !resp.Incarnation.Equal(startedAt) {
		t.Fatalf("incarnation = %v, want %v", resp.Incarnation, startedAt)
	}
	if len(calls) != 1 {
		t.Fatalf("scheduled %d restarts, want 1", len(calls))
	}
	if calls[0].binary != path || calls[0].pin.path != path || calls[0].pin.sha256Hex == "" || calls[0].pin.shareBinDir != shareDir {
		t.Fatalf("scheduled call = %+v, want the pinned launch path", calls[0])
	}
	if len(calls[0].args) != 3 || calls[0].args[0] != "hub" {
		t.Fatalf("restart args = %v, want the process arguments after argv[0]", calls[0].args)
	}
}

func TestHubRestartRefusesWhenUpdateInProgress(t *testing.T) {
	setBuild(t, "abc1234", "release")
	t.Cleanup(func() { hubUpdateMu = sync.Mutex{} })

	previousSupported := hubRestartSupported
	hubRestartSupported = func() bool { return true }
	t.Cleanup(func() { hubRestartSupported = previousSupported })

	previousPath := hubLaunchEntrypoint
	hubLaunchEntrypoint = writeProbeScript(t, "echo 'evener abc1234 (2026-10-21T00:00:00Z)'")
	t.Cleanup(func() { hubLaunchEntrypoint = previousPath })

	hubUpdateMu.Lock()
	_, err := hubRestart(context.Background(), appwire.HubRestartParams{})
	if !errors.Is(err, errHubUpdateInProgress) {
		t.Fatalf("hubRestart error = %v, want %v", err, errHubUpdateInProgress)
	}
	assertEvenerErrorInfo(t, err, appwire.ErrorUpdateInProgress)
}

func TestHubRestartAbortsWhenTargetChangesDuringProbe(t *testing.T) {
	setBuild(t, "abc1234", "release")
	t.Cleanup(func() { hubUpdateMu = sync.Mutex{} })

	previousSupported := hubRestartSupported
	hubRestartSupported = func() bool { return true }
	t.Cleanup(func() { hubRestartSupported = previousSupported })

	path := writeProbeScript(t, "echo 'evener abc1234 (2026-10-21T00:00:00Z)'")
	previousPath := hubLaunchEntrypoint
	hubLaunchEntrypoint = path
	t.Cleanup(func() { hubLaunchEntrypoint = previousPath })
	previousErr := errHubLaunchEntrypoint
	errHubLaunchEntrypoint = nil
	t.Cleanup(func() { errHubLaunchEntrypoint = previousErr })

	previousProbe := probeHubBinaryFn
	probeHubBinaryFn = func(path string) (string, error) {
		if err := os.WriteFile(path, []byte("changed"), 0o755); err != nil {
			t.Fatal(err)
		}
		return "abc1234", nil
	}
	t.Cleanup(func() { probeHubBinaryFn = previousProbe })

	if _, err := hubRestart(context.Background(), appwire.HubRestartParams{}); err == nil {
		t.Fatal("hubRestart accepted a target that changed during its probe")
	}
}

func TestHubRestartOnlyExecFailureReleasesLock(t *testing.T) {
	previousDelay := hubRestartDelay
	hubRestartDelay = 0
	t.Cleanup(func() { hubRestartDelay = previousDelay })

	previousExec := execHubBinary
	execHubBinary = func(string, []string) error { return errors.New("exec failed") }
	t.Cleanup(func() { execHubBinary = previousExec })

	stderr := newSyncWriter("restart failed")
	previousStderr := hubUpdateStderr
	hubUpdateStderr = stderr
	t.Cleanup(func() { hubUpdateStderr = previousStderr })

	hubUpdateMu = sync.Mutex{}
	hubUpdateMu.Lock()
	t.Cleanup(func() { hubUpdateMu = sync.Mutex{} })

	path := writeProbeScript(t, "echo 'evener abc1234 (2026-10-21T00:00:00Z)'")
	pin, err := pinInstalledBinary(path)
	if err != nil {
		t.Fatal(err)
	}
	scheduleHubRestartOnlyAfterResponse(context.Background(), pin, path, []string{"hub"})

	<-stderr.done
	if !hubUpdateMu.TryLock() {
		t.Fatal("failed exec left the update mutex locked")
	}
	hubUpdateMu.Unlock()
}

func TestHubRestartOnlyUsesManagedInstallLock(t *testing.T) {
	previousDelay := hubRestartDelay
	hubRestartDelay = 0
	t.Cleanup(func() { hubRestartDelay = previousDelay })

	previousExec := execHubBinary
	execHubBinary = func(string, []string) error { return errors.New("exec failed") }
	t.Cleanup(func() { execHubBinary = previousExec })

	stderr := newSyncWriter("restart failed")
	previousStderr := hubUpdateStderr
	hubUpdateStderr = stderr
	t.Cleanup(func() { hubUpdateStderr = previousStderr })

	hubUpdateMu = sync.Mutex{}
	hubUpdateMu.Lock()
	t.Cleanup(func() { hubUpdateMu = sync.Mutex{} })

	path := writeProbeScript(t, "echo 'evener abc1234 (2026-10-21T00:00:00Z)'")
	pin, err := pinInstalledBinary(path)
	if err != nil {
		t.Fatal(err)
	}
	shareDir := t.TempDir()
	pin.shareBinDir = shareDir
	scheduleHubRestartOnlyAfterResponse(context.Background(), pin, path, []string{"hub"})

	<-stderr.done
	if _, err := os.Stat(filepath.Join(shareDir, ".install.lock")); err != nil {
		t.Fatalf("managed restart did not use the install lock: %v", err)
	}
}

func TestHubRestartOnlyHoldsManagedInstallLockAcrossExec(t *testing.T) {
	previousDelay := hubRestartDelay
	hubRestartDelay = 0
	t.Cleanup(func() { hubRestartDelay = previousDelay })

	entered := make(chan struct{})
	release := make(chan struct{})
	previousExec := execHubBinary
	execHubBinary = func(string, []string) error {
		close(entered)
		<-release
		return errors.New("exec failed")
	}
	t.Cleanup(func() { execHubBinary = previousExec })

	stderr := newSyncWriter("restart failed")
	previousStderr := hubUpdateStderr
	hubUpdateStderr = stderr
	t.Cleanup(func() { hubUpdateStderr = previousStderr })

	hubUpdateMu = sync.Mutex{}
	hubUpdateMu.Lock()
	t.Cleanup(func() { hubUpdateMu = sync.Mutex{} })

	path := writeProbeScript(t, "echo 'evener abc1234 (2026-10-21T00:00:00Z)'")
	pin, err := pinInstalledBinary(path)
	if err != nil {
		t.Fatal(err)
	}
	pin.shareBinDir = t.TempDir()
	scheduleHubRestartOnlyAfterResponse(context.Background(), pin, path, []string{"hub"})
	<-entered

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	if _, err := selfupdate.AcquireInstallLockForVerify(ctx, pin.shareBinDir); err == nil {
		cancel()
		close(release)
		t.Fatal("installer acquired the lock while the restart was between verify and exec")
	}
	cancel()
	close(release)
	<-stderr.done
}

func TestHubRestartOnlyContinuesWhenInstallDirIsNotWritable(t *testing.T) {
	previousDelay := hubRestartDelay
	hubRestartDelay = 0
	t.Cleanup(func() { hubRestartDelay = previousDelay })

	executed := false
	previousExec := execHubBinary
	execHubBinary = func(string, []string) error {
		executed = true
		return errors.New("exec failed")
	}
	t.Cleanup(func() { execHubBinary = previousExec })

	stderr := newSyncWriter("restart failed")
	previousStderr := hubUpdateStderr
	hubUpdateStderr = stderr
	t.Cleanup(func() { hubUpdateStderr = previousStderr })

	hubUpdateMu = sync.Mutex{}
	hubUpdateMu.Lock()
	t.Cleanup(func() { hubUpdateMu = sync.Mutex{} })

	path := writeProbeScript(t, "echo 'evener abc1234 (2026-10-21T00:00:00Z)'")
	pin, err := pinInstalledBinary(path)
	if err != nil {
		t.Fatal(err)
	}
	testperm.RequireUnwritableDirEnforced(t)
	shareDir := t.TempDir()
	if err := os.Chmod(shareDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(shareDir, 0o755) })
	pin.shareBinDir = shareDir
	scheduleHubRestartOnlyAfterResponse(context.Background(), pin, path, []string{"hub"})

	select {
	case <-stderr.done:
	case <-time.After(5 * time.Second):
		t.Fatal("restart did not report a failure")
	}
	if !executed {
		t.Fatal("restart did not reach exec without a writable install lock")
	}
}

func TestHubRestartOnlyAbortsWhileAnotherInstallerHoldsTheLock(t *testing.T) {
	previousDelay := hubRestartDelay
	hubRestartDelay = 0
	t.Cleanup(func() { hubRestartDelay = previousDelay })
	previousLockTimeout := hubRestartLockTimeout
	hubRestartLockTimeout = 100 * time.Millisecond
	t.Cleanup(func() { hubRestartLockTimeout = previousLockTimeout })

	executed := false
	previousExec := execHubBinary
	execHubBinary = func(string, []string) error {
		executed = true
		return errors.New("exec failed")
	}
	t.Cleanup(func() { execHubBinary = previousExec })

	stderr := newSyncWriter("restart aborted")
	previousStderr := hubUpdateStderr
	hubUpdateStderr = stderr
	t.Cleanup(func() { hubUpdateStderr = previousStderr })

	hubUpdateMu = sync.Mutex{}
	hubUpdateMu.Lock()
	t.Cleanup(func() { hubUpdateMu = sync.Mutex{} })

	path := writeProbeScript(t, "echo 'evener abc1234 (2026-10-21T00:00:00Z)'")
	pin, err := pinInstalledBinary(path)
	if err != nil {
		t.Fatal(err)
	}
	shareDir := t.TempDir()
	holder, err := selfupdate.AcquireInstallLockForVerify(context.Background(), shareDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(holder)
	pin.shareBinDir = shareDir
	scheduleHubRestartOnlyAfterResponse(context.Background(), pin, path, []string{"hub"})

	select {
	case <-stderr.done:
	case <-time.After(5 * time.Second):
		t.Fatal("restart did not abort while another installer held the lock")
	}
	if executed {
		t.Fatal("restart proceeded while another installer held the lock")
	}
}

// TestLaunchBinaryDigestInvalidatesOnSameSizeReplacement proves the digest
// cache notices a replaced executable even when the new bytes have the same
// size and the old mtime: the path now names a different file.
func TestLaunchBinaryDigestInvalidatesOnSameSizeReplacement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "evener")
	first := []byte("#!/bin/sh\necho first\n")
	second := []byte("#!/bin/sh\necho secnd\n")
	if len(first) != len(second) {
		t.Fatalf("test data lengths differ: %d != %d", len(first), len(second))
	}
	if err := os.WriteFile(path, first, 0o755); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	firstDigest, err := launchBinaryDigest(path)
	if err != nil {
		t.Fatal(err)
	}

	tmp := filepath.Join(dir, "replacement")
	if err := os.WriteFile(tmp, second, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmp, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}

	secondDigest, err := launchBinaryDigest(path)
	if err != nil {
		t.Fatal(err)
	}
	if secondDigest == firstDigest {
		t.Fatal("digest cache returned the pre-replacement bytes")
	}
}

func TestHubRestartOnlyAbortsWhenBinarySwapped(t *testing.T) {
	previousDelay := hubRestartDelay
	hubRestartDelay = 0
	t.Cleanup(func() { hubRestartDelay = previousDelay })

	execCalled := false
	previousExec := execHubBinary
	execHubBinary = func(string, []string) error {
		execCalled = true
		return nil
	}
	t.Cleanup(func() { execHubBinary = previousExec })

	stderr := newSyncWriter("restart aborted")
	previousStderr := hubUpdateStderr
	hubUpdateStderr = stderr
	t.Cleanup(func() { hubUpdateStderr = previousStderr })

	hubUpdateMu = sync.Mutex{}
	hubUpdateMu.Lock()
	t.Cleanup(func() { hubUpdateMu = sync.Mutex{} })

	path := writeProbeScript(t, "echo 'evener abc1234 (2026-10-21T00:00:00Z)'")
	pin, err := pinInstalledBinary(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("changed"), 0o755); err != nil {
		t.Fatal(err)
	}
	scheduleHubRestartOnlyAfterResponse(context.Background(), pin, path, []string{"hub"})

	<-stderr.done
	if execCalled {
		t.Fatal("exec ran after the target changed")
	}
	if !hubUpdateMu.TryLock() {
		t.Fatal("aborted restart left the update mutex locked")
	}
	hubUpdateMu.Unlock()
}

func TestResolveLaunchEntrypoint(t *testing.T) {
	target := writeProbeScript(t, "echo 'evener abc1234 (2026-10-21T00:00:00Z)'")
	other := writeProbeScript(t, "echo 'evener def5678 (2026-10-21T00:00:00Z)'")
	link := filepath.Join(t.TempDir(), "evener-link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}

	t.Run("same file", func(t *testing.T) {
		got, err := resolveLaunchEntrypoint([]string{target, "hub"}, func() (string, error) { return target, nil })
		if err != nil || got != target {
			t.Fatalf("resolveLaunchEntrypoint = %q, %v; want %q", got, err, target)
		}
	})
	t.Run("symlink preserves the entrypoint", func(t *testing.T) {
		got, err := resolveLaunchEntrypoint([]string{link, "hub"}, func() (string, error) { return target, nil })
		if err != nil || got != link {
			t.Fatalf("resolveLaunchEntrypoint = %q, %v; want the symlink %q", got, err, link)
		}
	})
	t.Run("different executable", func(t *testing.T) {
		if _, err := resolveLaunchEntrypoint([]string{target, "hub"}, func() (string, error) { return other, nil }); err == nil {
			t.Fatal("resolveLaunchEntrypoint accepted a different executable")
		}
	})
	t.Run("empty argv", func(t *testing.T) {
		if _, err := resolveLaunchEntrypoint(nil, func() (string, error) { return target, nil }); err == nil {
			t.Fatal("resolveLaunchEntrypoint accepted empty argv")
		}
	})
}

func TestProbeHubBinaryAcceptsVersionWithStderrDiagnostics(t *testing.T) {
	path := writeProbeScript(t, "echo 'evener abc1234 (2026-10-21T00:00:00Z)'\necho 'diagnostic' >&2")
	got, err := probeHubBinary(path)
	if err != nil {
		t.Fatalf("probeHubBinary: %v", err)
	}
	if got != "abc1234" {
		t.Fatalf("probeHubBinary = %q, want abc1234", got)
	}
}

func TestProbeHubBinaryBoundsForkedChild(t *testing.T) {
	path := writeProbeScript(t, "(sleep 5) & sleep 5")
	previousTimeout := hubProbeTimeout
	hubProbeTimeout = 50 * time.Millisecond
	t.Cleanup(func() { hubProbeTimeout = previousTimeout })

	done := make(chan error, 1)
	go func() {
		_, err := probeHubBinary(path)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, errHubProbeTimeout) {
			t.Fatalf("probe error = %v, want the timeout", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("probe waited for a forked child holding stdout")
	}
}

func TestRestartExecHelperProcess(t *testing.T) {
	if os.Getenv("EVENER_RESTART_HELPER") != "1" {
		return
	}
	target := os.Getenv("EVENER_RESTART_TARGET")
	pin, err := pinInstalledBinary(target)
	if err != nil {
		t.Fatal(err)
	}
	hubRestartDelay = 0
	hubUpdateStderr = io.Discard
	hubUpdateMu.Lock()
	scheduleHubRestartOnlyAfterResponse(context.Background(), pin, target, []string{"hub"})
	// The goroutine should exec the target and replace this process.
	time.Sleep(5 * time.Second)
	t.Fatal("exec did not replace the helper process")
}

func TestRestartExecRunsTheTargetInTheSamePID(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("in-place exec is Unix-only")
	}
	dir := t.TempDir()
	out := filepath.Join(dir, "pid")
	target := filepath.Join(dir, "target.sh")
	if err := os.WriteFile(target, []byte("#!/bin/sh\nprintf '%s' \"$$\" > \"$EVENER_RESTART_OUT\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=TestRestartExecHelperProcess")
	cmd.Env = append(os.Environ(),
		"EVENER_RESTART_HELPER=1",
		"EVENER_RESTART_TARGET="+target,
		"EVENER_RESTART_OUT="+out,
	)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	childPID := cmd.Process.Pid
	if err := cmd.Wait(); err != nil {
		t.Fatalf("helper process: %v", err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(data)); got != strconv.Itoa(childPID) {
		t.Fatalf("executed PID = %q, want the helper PID %d", got, childPID)
	}
}

func TestHubRestartRPCIsRegistered(t *testing.T) {
	setBuild(t, "abc1234", "release")
	t.Cleanup(func() { hubUpdateMu = sync.Mutex{} })

	previousSupported := hubRestartSupported
	hubRestartSupported = func() bool { return true }
	t.Cleanup(func() { hubRestartSupported = previousSupported })

	previousPath := hubLaunchEntrypoint
	hubLaunchEntrypoint = writeProbeScript(t, "echo 'evener abc1234 (2026-10-21T00:00:00Z)'")
	t.Cleanup(func() { hubLaunchEntrypoint = previousPath })

	previousSchedule := scheduleHubRestartOnly
	scheduleHubRestartOnly = func(context.Context, restartPin, string, []string) {}
	t.Cleanup(func() { scheduleHubRestartOnly = previousSchedule })
	previousErr := errHubLaunchEntrypoint
	errHubLaunchEntrypoint = nil
	t.Cleanup(func() { errHubLaunchEntrypoint = previousErr })

	appServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{}), appsource.NewRegistry())
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)

	var resp appwire.HubRestartResponse
	if err := client.Request(context.Background(), appwire.MethodEvenerHubRestart, appwire.HubRestartParams{}, &resp); err != nil {
		t.Fatalf("evener/hub/restart: %v", err)
	}
	if !resp.Restarting || resp.TargetVersion != "abc1234" {
		t.Fatalf("response = %+v, want restarting into abc1234", resp)
	}
}

func writeProbeScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "evener")
	endpointStub := ""
	if strings.Contains(body, "evener ") && !strings.Contains(body, "sleep") {
		endpointStub = "if [ \"$1\" = \"endpoint\" ] || [ \"$2\" = \"endpoint\" ]; then\n" +
			"printf '%s\\n' '{\"schema_version\":1,\"state\":\"stopped\",\"config_path\":\"/tmp/hub.toml\",\"hub_state_root\":\"/tmp/state\",\"configured_listen_addr\":\"127.0.0.1:9180\",\"listen_source\":\"default\"}'\n" +
			"exit 0\n" +
			"fi\n"
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+endpointStub+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// assertEvenerErrorInfo asserts err carries the appwire discriminator the
// controller branches on, without matching the refusal's prose.
func assertEvenerErrorInfo(t *testing.T, err error, want appwire.ErrorInfo) {
	t.Helper()
	_, data := wireErrorData(t, err)
	if data.EvenerErrorInfo != want {
		t.Fatalf("evenerErrorInfo = %q, want %q", data.EvenerErrorInfo, want)
	}
}

// TestHubRestartEntrypointFailureCarriesItsInPlaceRefusal pins the refusal
// discriminator for a controller whose launch entrypoint could not be resolved:
// the remote must read it as the in-place-restart arm it falls back from.
func TestHubRestartEntrypointFailureCarriesItsInPlaceRefusal(t *testing.T) {
	previousSupported := hubRestartSupported
	hubRestartSupported = func() bool { return true }
	previousEntrypoint, previousErr := hubLaunchEntrypoint, errHubLaunchEntrypoint
	hubLaunchEntrypoint, errHubLaunchEntrypoint = "/opt/evener/bin/evener", errors.New("entrypoint resolution failed")
	t.Cleanup(func() {
		hubRestartSupported = previousSupported
		hubLaunchEntrypoint, errHubLaunchEntrypoint = previousEntrypoint, previousErr
	})
	_, err := hubRestart(context.Background(), appwire.HubRestartParams{})
	if !errors.Is(err, errHubLaunchEntrypoint) {
		t.Fatalf("hubRestart err = %v, want the entrypoint failure preserved", err)
	}
	assertEvenerErrorInfo(t, err, appwire.ErrorInPlaceRestartUnsupported)
}

// TestHubRestartRefusalCarriesItsDiscriminatorOverRPC pins the bytes a remote
// controller actually reads: the in-place-restart refusal crosses JSON-RPC with
// its evenerErrorInfo discriminator intact.
func TestHubRestartRefusalCarriesItsDiscriminatorOverRPC(t *testing.T) {
	previousSupported := hubRestartSupported
	hubRestartSupported = func() bool { return false }
	t.Cleanup(func() { hubRestartSupported = previousSupported })

	appServer := newHubAppServer(testWebConfig(t, hubcore.WebConfig{}), appsource.NewRegistry())
	hub := httptest.NewServer(http.HandlerFunc(appServer.ServeWebSocket))
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)

	var resp appwire.HubRestartResponse
	err := client.Request(context.Background(), appwire.MethodEvenerHubRestart, appwire.HubRestartParams{}, &resp)
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("error = %T %v, want an appwire.WireError", err, err)
	}
	data, ok := wire.Data.(map[string]any)
	if !ok {
		t.Fatalf("wire data = %#v, want the decoded error data object", wire.Data)
	}
	if data["evenerErrorInfo"] != string(appwire.ErrorInPlaceRestartUnsupported) {
		t.Fatalf("evenerErrorInfo = %#v, want %q", data["evenerErrorInfo"], appwire.ErrorInPlaceRestartUnsupported)
	}
}
