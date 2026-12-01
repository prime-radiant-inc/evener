package hub

// evener/host/running tests (deploy pipeline 08b §6 step 2, §10, §12's "The
// running probe" and "The running-health definition" rows): the handler's
// direction-scoped admission, the required fencing epoch with the serving hub's
// persist/validate semantics, the revision/health/process-start-time response,
// and the health predicate's forced-false cases as data — never a probe
// failure. The catalog registration itself is pinned by
// TestHubRouterMatchesCatalog; one test here drives the real server to prove
// the registered path admits the attached session and refuses a browser one.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostops"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/testfs"
)

// runningTestManager builds a manager whose running handler is wired the way
// the tests need it: a temp state root, injected free-space and write-probe
// seams (so no test depends on the host's real disk), and a local roster the
// test controls.
func runningTestManager(t *testing.T, seams hostRunningConfig) *hubHostManager {
	t.Helper()
	store, err := hostops.Open(hostops.StorePath(t.TempDir()), hostops.RetentionPolicy{})
	if err != nil {
		t.Fatalf("hostops.Open: %v", err)
	}
	cfg := hubcore.WebConfig{
		HubStateRoot:       t.TempDir(),
		RemoteHostOpsStore: store,
		HubBootID:          "test-boot",
		HubProcessStart:    time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC),
	}
	m := newHubHostManager(nil, nil, cfg, "", nil, nil)
	if seams.freeSpace != nil {
		m.cfg.running.freeSpace = seams.freeSpace
	}
	if seams.writeProbe != nil {
		m.cfg.running.writeProbe = seams.writeProbe
	}
	m.cfg.running.roster = seams.roster
	m.cfg.running.stateRoots = []string{cfg.HubStateRoot}
	m.cfg.running.minFreeSpaceBytes = seams.minFreeSpaceBytes
	return m
}

// bridgeCtx is the context an attached controller session's request carries
// (the /rpc edge stamps the bridge origin the attach bridge presents).
func bridgeCtx() context.Context {
	return withHostRoutingOrigin(context.Background(), hostRoutingOriginBridge)
}

// TestHostRunningServesItsOwnRevisionHealthAndStartTime pins §10's response:
// this hub's own revision from the same source as the controllerBuild input,
// its health flag, and its process start time when known.
func TestHostRunningServesItsOwnRevisionHealthAndStartTime(t *testing.T) {
	m := runningTestManager(t, hostRunningConfig{
		freeSpace:         func(string) (uint64, error) { return 1 << 40, nil },
		writeProbe:        func(string) error { return nil },
		minFreeSpaceBytes: DefaultHostMinFreeSpaceBytes,
	})
	response, err := m.HostRunning(bridgeCtx(), appwire.HostRunningParams{
		FencingEpoch: appwire.FencingEpoch{BootID: "boot-1", OpSeq: 1},
	})
	if err != nil {
		t.Fatalf("HostRunning: %v", err)
	}
	if response.BuildRevision != buildinfo.Version() {
		t.Fatalf("buildRevision = %q, want %q", response.BuildRevision, buildinfo.Version())
	}
	if !response.Healthy {
		t.Fatal("a hub with a writable, spacious state root and no restart-required work reported unhealthy")
	}
	if response.ProcessStartTime != "2026-09-27T12:00:00Z" {
		t.Fatalf("processStartTime = %q, want the hub's own start instant", response.ProcessStartTime)
	}
}

// TestHubProcessStartMatchesHealthAndEndpointStartTime pins that the process
// start instant wired into evener/host/running (hubProcessStart) is identical
// to hubProcessStartedAt (published in hub-endpoint.json and /api/health), so
// post-start equality checks compare the exact same nanosecond timestamp.
func TestHubProcessStartMatchesHealthAndEndpointStartTime(t *testing.T) {
	if !hubProcessStart.Equal(hubProcessStartedAt) {
		t.Fatalf("hubProcessStart (%s) != hubProcessStartedAt (%s)",
			hubProcessStart.Format(time.RFC3339Nano), hubProcessStartedAt.Format(time.RFC3339Nano))
	}
}

// TestHostRunningSelfReportsLaunchAndRestartState pins HostRunning's
// self-reported launch path, canonical target, and restart support using a
// canonical temp root so macOS /var vs /private/var symlinks match.
func TestHostRunningSelfReportsLaunchAndRestartState(t *testing.T) {
	home := testfs.CanonicalTempDir(t)
	binDir := filepath.Join(home, ".local", "bin")
	shareBinDir := filepath.Join(home, ".local", "share", "evener", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(shareBinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	managed := filepath.Join(shareBinDir, "evener")
	if err := os.WriteFile(managed, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	launch := filepath.Join(binDir, "evener")
	if err := os.Symlink(managed, launch); err != nil {
		t.Fatal(err)
	}

	previousPath := hubLaunchEntrypoint
	previousResolved := hubLaunchResolvedPath
	previousShare := hubLaunchShareBinDir
	previousSHA := hubLaunchBinarySHA256
	previousLaunchErr := errHubLaunchEntrypoint
	t.Cleanup(func() {
		hubLaunchEntrypoint = previousPath
		hubLaunchResolvedPath = previousResolved
		hubLaunchShareBinDir = previousShare
		hubLaunchBinarySHA256 = previousSHA
		errHubLaunchEntrypoint = previousLaunchErr
	})
	if err := recordHubLaunchEntrypoint([]string{launch, "hub"}, func() (string, error) { return managed, nil }); err != nil {
		t.Fatalf("recordHubLaunchEntrypoint: %v", err)
	}
	previousSupported := hubRestartSupported
	hubRestartSupported = func() bool { return true }
	t.Cleanup(func() { hubRestartSupported = previousSupported })

	m := runningTestManager(t, hostRunningConfig{
		freeSpace:         func(string) (uint64, error) { return 1 << 40, nil },
		writeProbe:        func(string) error { return nil },
		minFreeSpaceBytes: DefaultHostMinFreeSpaceBytes,
	})
	response, err := m.HostRunning(bridgeCtx(), appwire.HostRunningParams{
		FencingEpoch: appwire.FencingEpoch{BootID: "boot-1", OpSeq: 1},
	})
	if err != nil {
		t.Fatalf("HostRunning: %v", err)
	}
	if response.LaunchPath != launch {
		t.Fatalf("launchPath = %q, want %q", response.LaunchPath, launch)
	}
	if response.ResolvedLaunchPath != managed {
		t.Fatalf("resolvedLaunchPath = %q, want %q", response.ResolvedLaunchPath, managed)
	}
	if !response.ResolvedLaunchPathPinned {
		t.Fatal("a hub with startup-captured resolvedLaunchPath reported resolvedLaunchPathPinned false")
	}
	if !response.RestartSupported {
		t.Fatal("a hub with a usable restart path reported restartSupported false")
	}

	// Repointing the launch symlink to a second installation while this hub
	// stays running must keep reporting the original startup backing executable
	// so Plan detects the live path drift instead of treating the new target as
	// the running process.
	otherBin := filepath.Join(t.TempDir(), "evener")
	if err := os.WriteFile(otherBin, []byte("#!/bin/sh\n# second install\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(launch); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(otherBin, launch); err != nil {
		t.Fatal(err)
	}
	afterRepoint, err := m.HostRunning(bridgeCtx(), appwire.HostRunningParams{
		FencingEpoch: appwire.FencingEpoch{BootID: "boot-1", OpSeq: 2},
	})
	if err != nil {
		t.Fatalf("HostRunning after symlink repoint: %v", err)
	}
	if afterRepoint.LaunchPath != launch {
		t.Fatalf("after repoint launchPath = %q, want %q", afterRepoint.LaunchPath, launch)
	}
	if afterRepoint.ResolvedLaunchPath != managed || !afterRepoint.ResolvedLaunchPathPinned {
		t.Fatalf("after repoint = (%q, pinned=%v), want original startup backing (%q, pinned=true; not %q)", afterRepoint.ResolvedLaunchPath, afterRepoint.ResolvedLaunchPathPinned, managed, otherBin)
	}
}

// TestHostRunningRefusesBrowserAndForwardedOrigins pins the direction-scoped
// admission: only the attached session the probe arrived on is admitted — a
// browser or local request and any other forwarded origin are refused with the
// unavailable-class unauthenticated probe refusal.
func TestHostRunningRefusesBrowserAndForwardedOrigins(t *testing.T) {
	m := runningTestManager(t, hostRunningConfig{
		freeSpace:  func(string) (uint64, error) { return 1 << 40, nil },
		writeProbe: func(string) error { return nil },
	})
	params := appwire.HostRunningParams{FencingEpoch: appwire.FencingEpoch{BootID: "boot-1", OpSeq: 1}}
	for _, tc := range []struct {
		name string
		ctx  context.Context
	}{
		{name: "a local (browser) request", ctx: context.Background()},
		{name: "a forwarded request", ctx: withHostRoutingOrigin(context.Background(), "forwarded")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := m.HostRunning(tc.ctx, params)
			assertWireCode(t, err, appwire.CodeUnavailable)
			if !errors.Is(err, errProbeUnauthenticated) {
				t.Fatalf("refusal %q does not name the unauthenticated probe", err)
			}
		})
	}
}

// TestHostRunningRequiresTheEpoch pins §10's required-epoch rule: an epoch
// absent or defaulted on the wire — an all-zero pair — is a typed
// `probe-failed` refusal ("no epoch presented"), never served as an unfenced
// write, and nothing is persisted.
func TestHostRunningRequiresTheEpoch(t *testing.T) {
	m := runningTestManager(t, hostRunningConfig{
		freeSpace:  func(string) (uint64, error) { return 1 << 40, nil },
		writeProbe: func(string) error { return nil },
	})
	for _, epoch := range []appwire.FencingEpoch{{}, {BootID: "boot-1"}, {OpSeq: 3}} {
		_, err := m.HostRunning(bridgeCtx(), appwire.HostRunningParams{FencingEpoch: epoch})
		assertWireCode(t, err, appwire.CodeUnavailable)
		if !errors.Is(err, errProbeEpochMissing) {
			t.Fatalf("epoch %+v refusal %q does not name the missing epoch", epoch, err)
		}
	}
	if _, ok := m.opsStore().GuardEpoch(); ok {
		t.Fatal("an epoch-less call persisted a guard epoch")
	}
}

// TestHostRunningPersistsAndRefusesStaleEpochs pins §10's serving-side
// semantics: the presented epoch is persisted before the answer, a replay of it
// is idempotent, and an older epoch for the same boot is refused without
// probing — the store's row does not move.
func TestHostRunningPersistsAndRefusesStaleEpochs(t *testing.T) {
	probed := 0
	m := runningTestManager(t, hostRunningConfig{
		freeSpace: func(string) (uint64, error) {
			probed++
			return 1 << 40, nil
		},
		writeProbe: func(string) error { return nil },
	})
	if _, err := m.HostRunning(bridgeCtx(), appwire.HostRunningParams{FencingEpoch: appwire.FencingEpoch{BootID: "boot-1", OpSeq: 5}}); err != nil {
		t.Fatalf("HostRunning(5): %v", err)
	}
	stored, ok := m.opsStore().GuardEpoch()
	if !ok || stored.BootID != "boot-1" || stored.OpSeq != 5 {
		t.Fatalf("persisted guard epoch = %+v/%v, want boot-1/5", stored, ok)
	}
	if probed == 0 {
		t.Fatal("the first call never evaluated the health predicate")
	}
	before := probed
	if _, err := m.HostRunning(bridgeCtx(), appwire.HostRunningParams{FencingEpoch: appwire.FencingEpoch{BootID: "boot-1", OpSeq: 4}}); err == nil {
		t.Fatal("a stale epoch was served")
	} else if !errors.Is(err, hostops.ErrStaleGuardEpoch) {
		t.Fatalf("stale refusal = %q, want the stale-epoch refusal", err)
	}
	if probed != before {
		t.Fatal("a stale epoch was probed; the refusal must happen without probing")
	}
	if stored, _ := m.opsStore().GuardEpoch(); stored.OpSeq != 5 {
		t.Fatalf("the stale refusal moved the persisted epoch to %+v", stored)
	}
	if _, err := m.HostRunning(bridgeCtx(), appwire.HostRunningParams{FencingEpoch: appwire.FencingEpoch{BootID: "boot-1", OpSeq: 5}}); err != nil {
		t.Fatalf("replayed current epoch refused: %v", err)
	}
}

// TestHostRunningHealthForcedFalseCasesAreData pins §10's health definition as
// forced-false cases: each condition returns healthy: false while the response
// itself still succeeds, and the free-space floor is checked before the write
// probe runs.
func TestHostRunningHealthForcedFalseCasesAreData(t *testing.T) {
	params := appwire.HostRunningParams{FencingEpoch: appwire.FencingEpoch{BootID: "boot-1", OpSeq: 1}}

	t.Run("a restart-required daemon on the local roster", func(t *testing.T) {
		probedWrite := false
		m := runningTestManager(t, hostRunningConfig{
			freeSpace:  func(string) (uint64, error) { return 1 << 40, nil },
			writeProbe: func(string) error { probedWrite = true; return nil },
			roster: hubcore.NewRosterWithEntries(hubcore.LiveEntry{
				PID:    4242,
				Status: appwire.ThreadStatusRestartRequired,
			}),
		})
		response, err := m.HostRunning(bridgeCtx(), params)
		if err != nil {
			t.Fatalf("HostRunning: %v", err)
		}
		if response.Healthy {
			t.Fatal("a hub with a restart-required daemon reported healthy")
		}
		if response.BuildRevision == "" {
			t.Fatal("the forced-false response dropped the build revision")
		}
		if probedWrite {
			t.Fatal("the health predicate wrote a probe despite the failed restart-required check")
		}
	})

	t.Run("free space below the owner-set floor", func(t *testing.T) {
		probedWrite := false
		m := runningTestManager(t, hostRunningConfig{
			freeSpace:         func(string) (uint64, error) { return uint64(DefaultHostMinFreeSpaceBytes - 1), nil },
			writeProbe:        func(string) error { probedWrite = true; return nil },
			minFreeSpaceBytes: DefaultHostMinFreeSpaceBytes,
		})
		response, err := m.HostRunning(bridgeCtx(), params)
		if err != nil {
			t.Fatalf("HostRunning: %v", err)
		}
		if response.Healthy {
			t.Fatal("a hub below its minimum-free-space knob reported healthy")
		}
		if probedWrite {
			t.Fatal("the write probe ran below the free-space floor; the floor is checked first")
		}
	})

	t.Run("an unwritable state root", func(t *testing.T) {
		m := runningTestManager(t, hostRunningConfig{
			freeSpace:  func(string) (uint64, error) { return 1 << 40, nil },
			writeProbe: func(string) error { return errors.New("read-only file system") },
		})
		response, err := m.HostRunning(bridgeCtx(), params)
		if err != nil {
			t.Fatalf("HostRunning: %v", err)
		}
		if response.Healthy {
			t.Fatal("a hub whose state-root write probe failed reported healthy")
		}
	})

	t.Run("an unanswerable free-space query", func(t *testing.T) {
		m := runningTestManager(t, hostRunningConfig{
			freeSpace:  func(string) (uint64, error) { return 0, errors.New("statfs failed") },
			writeProbe: func(string) error { return nil },
		})
		response, err := m.HostRunning(bridgeCtx(), params)
		if err != nil {
			t.Fatalf("HostRunning: %v", err)
		}
		if response.Healthy {
			t.Fatal("a hub that could not answer the free-space query reported healthy")
		}
	})
}

// TestHostRunningWriteProbeIsAtomicAndLeavesNoStrays pins §10's write-probe
// shape: a real temp-plus-rename probe inside the state dir, fsynced, then
// removed — no file survives the probe — and the boot prune removes exactly the
// prefix-matching strays a crash left, never an operator file.
func TestHostRunningWriteProbeIsAtomicAndLeavesNoStrays(t *testing.T) {
	dir := t.TempDir()
	if err := hostStateRootWriteProbe(dir); err != nil {
		t.Fatalf("hostStateRootWriteProbe: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("the write probe left %v behind, want nothing", names)
	}

	// A crash between the rename and the remove leaves a prefix-matching stray;
	// the boot prune removes it and only it.
	orphan := filepath.Join(dir, hostStateRootProbePrefix+"target-deadbeef")
	operator := filepath.Join(dir, "operator-file")
	for _, path := range []string{orphan, operator} {
		if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
			t.Fatalf("WriteFile(%s): %v", path, err)
		}
	}
	if pruned := pruneHostRunningProbeStrays(dir); pruned != 1 {
		t.Fatalf("prune removed %d files, want exactly the one stray", pruned)
	}
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the stray probe file survived the boot prune")
	}
	if _, err := os.Stat(operator); err != nil {
		t.Fatalf("the boot prune touched an operator file: %v", err)
	}
}

// TestHostRunningThroughTheRealServer pins the registration end to end: the
// real server construction installs the method, a browser-origin (markerless)
// call is refused, and a call carrying the bridge marker — the attached
// session's own origin — is served.
func TestHostRunningThroughTheRealServer(t *testing.T) {
	store, err := hostops.Open(hostops.StorePath(t.TempDir()), hostops.RetentionPolicy{})
	if err != nil {
		t.Fatalf("hostops.Open: %v", err)
	}
	cfg := hubcore.WebConfig{
		HubStateRoot:          t.TempDir(),
		RemoteHostOpsStore:    store,
		HubBootID:             "test-boot",
		HubProcessStart:       time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC),
		HostMinFreeSpaceBytes: DefaultHostMinFreeSpaceBytes,
	}
	server, web := newHubRPCTestServerWithWeb(t, cfg)
	defer server.Close()
	if web.hostManage == nil {
		t.Fatal("the real server construction did not install the host-management surface")
	}
	// The handler's state root is the temp root from cfg; the predicate runs
	// the real free-space query against it, so its free bytes must clear the
	// floor — a temp root on a nearly-full volume would flake the healthy
	// assertion. The refusal/admission halves do not depend on the health flag.
	params := appwire.HostRunningParams{FencingEpoch: appwire.FencingEpoch{BootID: "boot-1", OpSeq: 1}}

	local := dialHubRPCInitialized(t, server)
	var refused appwire.HostRunningResponse
	assertWireCode(t, local.Request(context.Background(), appwire.MethodEvenerHostRunning, params, &refused), appwire.CodeUnavailable)

	bridge := dialHubRPCWithHeaders(t, server, http.Header{bridgeOriginHeader: []string{"1"}})
	defer bridge.Close()
	mustInitializeHubClient(t, bridge)
	var served appwire.HostRunningResponse
	if err := bridge.Request(context.Background(), appwire.MethodEvenerHostRunning, params, &served); err != nil {
		t.Fatalf("evener/host/running over the bridge: %v", err)
	}
	if served.BuildRevision != buildinfo.Version() {
		t.Fatalf("buildRevision = %q, want %q", served.BuildRevision, buildinfo.Version())
	}
	if served.ProcessStartTime != "2026-09-27T12:00:00Z" {
		t.Fatalf("processStartTime = %q, want the hub's own start instant", served.ProcessStartTime)
	}
}

// dialHubRPCWithHeaders dials the hub's /rpc edge with extra request headers,
// the way the attach bridge presents its cooperative origin marker.
func dialHubRPCWithHeaders(t *testing.T, hub *httptest.Server, header http.Header) *appwire.Client {
	t.Helper()
	transport, err := appwire.DialWebSocketWithHeaders(context.Background(), "ws"+hub.URL[len("http"):]+"/rpc", hub.Client(), header)
	if err != nil {
		t.Fatalf("dial hub rpc with headers: %v", err)
	}
	client := appwire.NewClient(transport)
	client.Start(context.Background())
	return client
}

// TestHostRunningSerializesAdmissionAndProbe pins the serving hub's
// serialization of §10's admission-plus-probe window: while one call's write
// probe is in flight, a second call cannot advance the admitted epoch (it
// waits on the hub's probe mutex), so the first probe always runs under the
// epoch it admitted — never under one a concurrent call advanced.
func TestHostRunningSerializesAdmissionAndProbe(t *testing.T) {
	var m *hubHostManager
	var mu sync.Mutex
	var order []string
	aProbeEntered := make(chan struct{})
	releaseA := make(chan struct{})
	probeCalls := 0
	m = runningTestManager(t, hostRunningConfig{
		freeSpace: func(string) (uint64, error) { return 1 << 40, nil },
		writeProbe: func(string) error {
			mu.Lock()
			probeCalls++
			call := probeCalls
			mu.Unlock()
			stored, _ := m.opsStore().GuardEpoch()
			if call == 1 {
				mu.Lock()
				order = append(order, fmt.Sprintf("a-probe@%d", stored.OpSeq))
				mu.Unlock()
				close(aProbeEntered)
				<-releaseA
				mu.Lock()
				order = append(order, "a-probe-done")
				mu.Unlock()
				return nil
			}
			mu.Lock()
			order = append(order, fmt.Sprintf("b-probe@%d", stored.OpSeq))
			mu.Unlock()
			return nil
		},
	})

	aDone := make(chan error, 1)
	go func() {
		_, err := m.HostRunning(bridgeCtx(), appwire.HostRunningParams{FencingEpoch: appwire.FencingEpoch{BootID: "boot-1", OpSeq: 5}})
		aDone <- err
	}()
	<-aProbeEntered

	bDone := make(chan error, 1)
	go func() {
		_, err := m.HostRunning(bridgeCtx(), appwire.HostRunningParams{FencingEpoch: appwire.FencingEpoch{BootID: "boot-1", OpSeq: 6}})
		bDone <- err
	}()
	// The second call cannot complete while the first call's probe is parked:
	// poll long enough that a missing serialization would have let it through.
	deadline := time.Now().Add(2 * time.Second)
	for {
		select {
		case err := <-bDone:
			t.Fatalf("the second call completed while the first call's probe was in flight: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			break
		}
		runtime.Gosched()
	}
	close(releaseA)
	if err := <-aDone; err != nil {
		t.Fatalf("first HostRunning: %v", err)
	}
	if err := <-bDone; err != nil {
		t.Fatalf("second HostRunning: %v", err)
	}
	if len(order) != 3 {
		t.Fatalf("probe order = %v, want the first probe's two marks and the second's one", order)
	}
	if order[0] != "a-probe@5" || order[1] != "a-probe-done" || order[2] != "b-probe@6" {
		t.Fatalf("probe order = %v, want a-probe@5, a-probe-done, b-probe@6", order)
	}
	if stored, _ := m.opsStore().GuardEpoch(); stored.OpSeq != 6 {
		t.Fatalf("final guard epoch = %+v, want the second call's", stored)
	}
}

// TestHostRunningProcessStartTimeKeepsSubSecondPrecision pins §10's
// processStartTime as the same-clock restart proof it feeds: RFC3339Nano, so
// two hub incarnations started within the same wall-clock second are still
// distinguishable, and the value parses back to the exact instant.
func TestHostRunningProcessStartTimeKeepsSubSecondPrecision(t *testing.T) {
	start := time.Date(2026, 9, 27, 12, 0, 0, 123456789, time.UTC)
	m := runningTestManager(t, hostRunningConfig{
		freeSpace:  func(string) (uint64, error) { return 1 << 40, nil },
		writeProbe: func(string) error { return nil },
	})
	m.cfg.running.processStart = start

	first, err := m.HostRunning(bridgeCtx(), appwire.HostRunningParams{FencingEpoch: appwire.FencingEpoch{BootID: "boot-1", OpSeq: 1}})
	if err != nil {
		t.Fatalf("HostRunning: %v", err)
	}
	if first.ProcessStartTime != "2026-09-27T12:00:00.123456789Z" {
		t.Fatalf("processStartTime = %q, want the nanosecond-precise RFC3339 form", first.ProcessStartTime)
	}
	parsed, err := time.Parse(time.RFC3339, first.ProcessStartTime)
	if err != nil {
		t.Fatalf("time.Parse(%q): %v", first.ProcessStartTime, err)
	}
	if !parsed.Equal(start) {
		t.Fatalf("parsed processStartTime = %v, want %v", parsed, start)
	}

	// Two incarnations in the same second: a truncated string would make the
	// replacement indistinguishable from no restart at all.
	m.cfg.running.processStart = start.Add(time.Nanosecond)
	second, err := m.HostRunning(bridgeCtx(), appwire.HostRunningParams{FencingEpoch: appwire.FencingEpoch{BootID: "boot-1", OpSeq: 2}})
	if err != nil {
		t.Fatalf("second HostRunning: %v", err)
	}
	if second.ProcessStartTime == first.ProcessStartTime {
		t.Fatalf("two incarnations in one second render identically (%q)", second.ProcessStartTime)
	}
}
