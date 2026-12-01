package hub

// evener/host/deploy and evener/host/restart tests (deploy pipeline 08b §6,
// §10, §11, §12). The rows: the fixed processing order with dedup first and the
// token consumed exactly once; the typed token, remnant, busy, detached and
// stale refusals with the token unconsumed and no record; the under-gate
// re-resolution and the terminal-operation scan; the restart incarnation pair;
// worker lifetime (a client disconnect leaves the operation running; controller
// shutdown records `interrupted` and releases the gate); the planned-restart
// path with the seam-(d) interim pinned; and the post-operation refresh's
// verified success and verbatim failures.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostops"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/sshconn"
)

// deployTestHost is the configured host the operation tests act on.
func deployTestHost() hostreg.Host {
	return hostreg.Host{
		Name:       "m4",
		SSH:        "m4.example",
		User:       "ops",
		EvenerPath: "/opt/evener/bin/evener",
		Roots:      []string{"/srv/work"},
	}
}

// deployTestHome is the attached channel's reported home, so the deploy target
// resolves the same way for the handler and the test.
const deployTestHome = "/home/ops"

// deployTestFacts is the attached channel's captured preflight.
func deployTestFacts(entry hostreg.Host) sshconn.Preflight {
	return sshconn.Preflight{
		Host:     entry.Name,
		OS:       "linux",
		Arch:     "amd64",
		Home:     deployTestHome,
		UID:      "1000",
		Version:  "v0.9.0",
		Protocol: appwire.ProtocolVersion,
	}
}

// deployTestTarget is the target path the token binds and the handler
// re-resolves.
func deployTestTarget(t *testing.T, entry hostreg.Host) string {
	t.Helper()
	target, err := sshconn.DeployRunTargetFor(entry, deployTestHome)
	if err != nil {
		t.Fatalf("DeployRunTargetFor: %v", err)
	}
	return target
}

// deployWireInfo extracts the typed discriminator and data from a refused
// handler call.
func deployWireInfo(t *testing.T, err error) (appwire.ErrorInfo, map[string]json.RawMessage, int) {
	t.Helper()
	if err == nil {
		t.Fatal("the call succeeded, want a typed refusal")
	}
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("error = %T (%v), want an appwire.WireError", err, err)
	}
	raw, merr := json.Marshal(wire.Data)
	if merr != nil {
		t.Fatalf("marshal refusal data: %v", merr)
	}
	var data map[string]json.RawMessage
	if uerr := json.Unmarshal(raw, &data); uerr != nil {
		t.Fatalf("unmarshal refusal data %s: %v", raw, uerr)
	}
	var info appwire.ErrorInfo
	if uerr := json.Unmarshal(data["evenerErrorInfo"], &info); uerr != nil {
		t.Fatalf("refusal data %s carries no evenerErrorInfo: %v", raw, uerr)
	}
	return info, data, wire.Code
}

// deployTestConfigPath writes a machine-managed hub.toml declaring entries and
// returns its path: the fixture every operation test's handler fingerprints.
func deployTestConfigPath(t *testing.T, entries ...hostreg.Host) string {
	t.Helper()
	configPath := filepath.Join(t.TempDir(), "hub.toml")
	if err := os.WriteFile(configPath, []byte(planTestHubTOML(entries)), 0o600); err != nil {
		t.Fatalf("write hub.toml: %v", err)
	}
	return configPath
}

// restartProbeScript scripts the two probes a restart-follows operation makes:
// the pre-replacement probe (beforeVersion at before) and the post-operation
// refresh probe (afterVersion at after).
func restartProbeScript(t *testing.T, beforeVersion, afterVersion string, before, after time.Time) func(ctx context.Context, host hostreg.Host, client *appwire.Client, epoch appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error) {
	t.Helper()
	launch := deployTestHost().EvenerPath
	return probeScript(t,
		hubcore.HostRuntimeProbe{Version: beforeVersion, RunningHealthy: true, ProcessStartTime: &before, LaunchPath: launch, RestartSupported: true},
		hubcore.HostRuntimeProbe{Version: afterVersion, RunningHealthy: true, ProcessStartTime: &after, LaunchPath: launch, RestartSupported: true},
	)
}

// probeScript builds a probe seam that answers the given probes in order and
// keeps answering the last one: the operation path probes once before the
// replacement (step 3 for a deploy, the worker's own probe for a restart) and
// once after it.
func probeScript(t *testing.T, probes ...hubcore.HostRuntimeProbe) func(ctx context.Context, host hostreg.Host, client *appwire.Client, epoch appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error) {
	t.Helper()
	if len(probes) == 0 {
		t.Fatal("probeScript needs at least one probe")
	}
	var calls atomic.Int64
	return func(context.Context, hostreg.Host, *appwire.Client, appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error) {
		index := int(calls.Add(1)) - 1
		if index >= len(probes) {
			index = len(probes) - 1
		}
		return probes[index], nil
	}
}

// deployProbeScript scripts the deploy path's probes for a token whose running
// version differs from the controller's revision: the step-(3) probe (the token
// binding) and the post-restart refresh probe, which must report the controller
// revision and a changed process start time.
func deployProbeScript(t *testing.T) func(ctx context.Context, host hostreg.Host, client *appwire.Client, epoch appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error) {
	before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	after := before.Add(time.Minute)
	return restartProbeScript(t, "v0.9.0", "v1.2.3", before, after)
}

// deploySeams is the test's control over the operation path's seams. Nil
// fields take the happy-path values.
type deploySeams struct {
	facts          func(ctx context.Context, host hostreg.Host) (hubcore.HostPlanFacts, error)
	probe          func(ctx context.Context, host hostreg.Host, client *appwire.Client, epoch appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error)
	attached       func(name string) (sshconn.Preflight, bool)
	clientAttached func(name string) (*appwire.Client, bool)
	deploy         func(ctx context.Context, host hostreg.Host, facts sshconn.Preflight) (string, sshconn.Preflight, error)
	restart        func(ctx context.Context, host hostreg.Host, facts sshconn.Preflight) error
	// restartVersion names the scripted restart's target; empty uses facts.Version.
	restartVersion string
	// attachUnderGate is the operation-owned attach/reattach seam (§6 seam (d)).
	// Nil takes a handoff-only stub: no manager owns channels in these tests, so
	// the worker's reattach is a no-op unless a test scripts it.
	attachUnderGate func(ctx context.Context, entry hostreg.Host, holder hostops.Holder, explicit bool) (func() bool, error)
	counters        *deployCounters
}

// deployCounters counts the worker's seam invocations.
type deployCounters struct {
	deploys  atomic.Int64
	restarts atomic.Int64
}

// deployTestHub builds a manager wired the way the operation tests need it:
// the live registry, an operation store, an attached-only client seam, and the
// test's seams.
func deployTestHub(t *testing.T, configPath string, entries []hostreg.Host, seams deploySeams) (*hubHostManager, *hostops.Store, *hostreg.Registry) {
	t.Helper()
	registry, err := hostreg.New(entries)
	if err != nil {
		t.Fatalf("hostreg.New: %v", err)
	}
	store, err := hostops.Open(hostops.StorePath(t.TempDir()), hostops.RetentionPolicy{})
	if err != nil {
		t.Fatalf("hostops.Open: %v", err)
	}
	counters := seams.counters
	if counters == nil {
		counters = &deployCounters{}
	}
	facts := seams.facts
	if facts == nil {
		facts = func(_ context.Context, host hostreg.Host) (hubcore.HostPlanFacts, error) {
			return planTestFacts(host), nil
		}
	}
	probe := seams.probe
	if probe == nil {
		probe = func(_ context.Context, host hostreg.Host, _ *appwire.Client, _ appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error) {
			return hubcore.HostRuntimeProbe{Version: "v0.9.0", RunningHealthy: true, LaunchPath: host.EvenerPath, RestartSupported: true}, nil
		}
	}
	attached := seams.attached
	if attached == nil {
		attached = func(string) (sshconn.Preflight, bool) { return deployTestFacts(deployTestHost()), true }
	}
	clientAttached := seams.clientAttached
	if clientAttached == nil {
		clientAttached = func(string) (*appwire.Client, bool) { return &appwire.Client{}, true }
	}
	deploy := seams.deploy
	if deploy == nil {
		deploy = func(_ context.Context, host hostreg.Host, f sshconn.Preflight) (string, sshconn.Preflight, error) {
			counters.deploys.Add(1)
			return deployTestTarget(t, host), f, nil
		}
	}
	restart := seams.restart
	if restart == nil {
		restart = func(context.Context, hostreg.Host, sshconn.Preflight) error {
			counters.restarts.Add(1)
			return nil
		}
	}
	attachUnderGate := seams.attachUnderGate
	if attachUnderGate == nil {
		attachUnderGate = func(context.Context, hostreg.Host, hostops.Holder, bool) (func() bool, error) {
			return func() bool { return true }, nil
		}
	}
	cfg := hubcore.WebConfig{
		RemoteHostRegistry:         registry,
		RemoteHostOpsStore:         store,
		RemoteHostConfigPath:       configPath,
		RemoteHostClientIfAttached: clientAttached,
		RemoteHostPlanFacts:        facts,
		RemoteHostPlanProbe:        probe,
		HubBootID:                  "test-boot",
	}
	m := newHubHostManager(nil, nil, cfg, configPath, registry, silentLogger())
	m.cfg.deployHost = func(ctx context.Context, host hostreg.Host, facts sshconn.Preflight, _ bool, _ func() error, _ *sshconn.DeploymentJournal) (string, sshconn.Preflight, error) {
		return deploy(ctx, host, facts)
	}
	m.cfg.restartHost = func(ctx context.Context, host hostreg.Host, facts sshconn.Preflight, _ func() error) (string, error) {
		target := seams.restartVersion
		if target == "" {
			target = facts.Version
		}
		return target, restart(ctx, host, facts)
	}
	m.cfg.attachedFacts = attached
	m.cfg.attachUnderGate = attachUnderGate
	return m, store, registry
}

// mintDeployToken mints a token bound to entry and the test's hub.toml
// fingerprint, with the running state the caller names.
func mintDeployToken(t *testing.T, store *hostops.Store, m *hubHostManager, entry hostreg.Host, runningVersion string, healthy bool, controllerRevision string) hostops.Token {
	t.Helper()
	request := mintDeployTokenRequest(t, m, entry)
	request.RunningVersion = runningVersion
	request.RunningHealthy = healthy
	request.ControllerRevision = controllerRevision
	request.TargetPath = deployTestTarget(t, entry)
	return mintTokenOrFatal(t, store, request)
}

// mintDeployTokenRequest resolves the live host entry and prefills the
// token request fields every mint shares; the mint helpers pin only
// the running state and target they differ in.
func mintDeployTokenRequest(t *testing.T, m *hubHostManager, entry hostreg.Host) hostops.MintRequest {
	t.Helper()
	if live, ok := m.liveHost(entry.Name); ok {
		entry = live
	}
	fingerprint, ok := m.hostTOMLFingerprint(entry.Name)
	if !ok {
		t.Fatal("the test hub.toml does not fingerprint")
	}
	return hostops.MintRequest{
		Host:               entry.Name,
		Generation:         entry.Generation,
		IncarnationID:      entry.IncarnationID,
		EntryHash:          hostEntryFingerprint(entry),
		HubTOMLFingerprint: fingerprint,
		FactsRevision:      testEntryFactDigest("facts"),
		FactsCapturedAt:    time.Now().UTC(),
		FreshnessBound:     hostops.DefaultFreshnessBound,
		TTL:                hostops.DefaultTokenTTL,
	}
}

// mintTokenOrFatal mints the request and fails the test on refusal.
func mintTokenOrFatal(t *testing.T, store *hostops.Store, request hostops.MintRequest) hostops.Token {
	t.Helper()
	token, err := store.MintTokenIfQuiescent(request, store.Sequence())
	if err != nil {
		t.Fatalf("MintTokenIfQuiescent: %v", err)
	}
	return token
}

// testEntryFactDigest renders a canonical digest for the test facts revision.
func testEntryFactDigest(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(sum[:])
}

// waitOperationState waits for the record to reach want, failing after a
// generous bound (the worker runs on its own goroutine).
func waitOperationState(t *testing.T, store *hostops.Store, id string, want hostops.State) hostops.Record {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		record, ok := store.Record(id)
		if !ok {
			t.Fatalf("record %s disappeared", id)
		}
		if record.State == want {
			return record
		}
		if record.State.Terminal() {
			t.Fatalf("record %s reached %q with result %+v, want %q", id, record.State, record.Result, want)
		}
		if time.Now().After(deadline) {
			t.Fatalf("record %s stayed %q, want %q", id, record.State, want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestHostDeployRunsTheFixedOrderAndCompletes is the happy path: the token is
// consumed exactly once, the fresh record answers `pending`, the worker runs
// the deploy and the verified refresh, and the record reaches `complete`.
func TestHostDeployRunsTheFixedOrderAndCompletes(t *testing.T) {
	entry := deployTestHost()
	configPath := deployTestConfigPath(t, entry)
	m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{probe: deployProbeScript(t)})
	token := mintDeployToken(t, store, m, entry, "v0.9.0", true, "v1.2.3")

	response, err := m.Deploy(context.Background(), appwire.HostDeployParams{
		Name: entry.Name, Token: token.Value, OperationID: "op-1",
	})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if response.State != appwire.OperationStatePending || response.ClientOperationID != "op-1" || response.ID == "" {
		t.Fatalf("deploy response = %+v, want a fresh pending record echoing op-1", response)
	}
	if _, ok := store.OutstandingToken(entry.Name); ok {
		t.Fatal("the deploy left the consumed token row behind")
	}
	record := waitOperationState(t, store, response.ID, hostops.StateComplete)
	if record.Result == nil || !record.Result.OK {
		t.Fatalf("completed record carries result %+v", record.Result)
	}
	if len(record.Progress) == 0 {
		t.Fatal("the completed record carries no progress")
	}
	// The refresh's verified facts are what the completion is proved by; the
	// probe presented the record's persisted epoch, never a default.
	if record.Kind != hostops.KindDeploy || record.Host != entry.Name {
		t.Fatalf("record = %+v", record)
	}
}

// TestHostDeployDedupFirstReturnsTheRecordWithoutConsuming pins §6 step 1: a
// same-key replay returns the existing record with no token validation and no
// consumption — even when the presented token is unusable.
func TestHostDeployDedupFirstReturnsTheRecordWithoutConsuming(t *testing.T) {
	entry := deployTestHost()
	configPath := deployTestConfigPath(t, entry)
	m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{probe: deployProbeScript(t)})
	token := mintDeployToken(t, store, m, entry, "v0.9.0", true, "v1.2.3")
	first, err := m.Deploy(context.Background(), appwire.HostDeployParams{
		Name: entry.Name, Token: token.Value, OperationID: "op-1",
	})
	if err != nil {
		t.Fatalf("first Deploy: %v", err)
	}
	waitOperationState(t, store, first.ID, hostops.StateComplete)

	// The replay presents a token row nobody minted: dedup answers before any
	// token validation, so the record comes back.
	replay, err := m.Deploy(context.Background(), appwire.HostDeployParams{
		Name: entry.Name, Token: strings.Repeat("A", 32), OperationID: "op-1",
	})
	if err != nil {
		t.Fatalf("replayed Deploy: %v", err)
	}
	if replay.ID != first.ID || replay.State != appwire.OperationStateComplete {
		t.Fatalf("replay = %+v, want record %s in state complete", replay, first.ID)
	}
}

// TestHostDeployRefusesTypedTokenErrors pins §11's four token refusals and
// their class: no record, the token row where one exists untouched.
func TestHostDeployRefusesTypedTokenErrors(t *testing.T) {
	entry := deployTestHost()
	configPath := deployTestConfigPath(t, entry)
	m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{probe: deployProbeScript(t)})
	token := mintDeployToken(t, store, m, entry, "v0.9.0", true, "v1.2.3")

	// Mismatched: a value outside the wire's token shape.
	_, err := m.Deploy(context.Background(), appwire.HostDeployParams{
		Name: entry.Name, Token: "not-a-token", OperationID: "op-mismatched",
	})
	if info, _, code := deployWireInfo(t, err); info != appwire.ErrorTokenMismatched || code != appwire.CodeConflict {
		t.Fatalf("mismatched refusal = (%q, code %d), want (%q, %d)", info, code, appwire.ErrorTokenMismatched, appwire.CodeConflict)
	}

	// Superseded: a second mint replaces the row's nonce.
	superseded := token
	replacement := mintDeployToken(t, store, m, entry, "v0.9.0", true, "v1.2.3")
	_, err = m.Deploy(context.Background(), appwire.HostDeployParams{
		Name: entry.Name, Token: superseded.Value, OperationID: "op-superseded",
	})
	if info, _, _ := deployWireInfo(t, err); info != appwire.ErrorTokenSuperseded {
		t.Fatalf("superseded refusal = %q, want %q", info, appwire.ErrorTokenSuperseded)
	}
	if row, ok := store.OutstandingToken(entry.Name); !ok || row.Value != replacement.Value {
		t.Fatalf("the superseded refusal disturbed the current row: %+v", row)
	}

	// Expired: the presented row is expired. The store's clock is the real clock,
	// so the fixture's TTL is spent by sleeping past a sub-second... the token
	// fixture mints the default five-minute TTL; expiry is exercised against the
	// store directly (hostops' own clock-injected tests) and through the consume
	// path below by consuming the row and replaying it.
	consumed, err := m.Deploy(context.Background(), appwire.HostDeployParams{
		Name: entry.Name, Token: replacement.Value, OperationID: "op-1",
	})
	if err != nil {
		t.Fatalf("a fresh token refused: %v", err)
	}
	waitOperationState(t, store, consumed.ID, hostops.StateComplete)
	// Consumed-then-replayed reads as token-missing (§12): the row is gone.
	_, err = m.Deploy(context.Background(), appwire.HostDeployParams{
		Name: entry.Name, Token: replacement.Value, OperationID: "op-replayed",
	})
	if info, _, _ := deployWireInfo(t, err); info != appwire.ErrorTokenMissing {
		t.Fatalf("consumed-token replay refusal = %q, want %q", info, appwire.ErrorTokenMissing)
	}
	if row, ok := store.OutstandingToken(entry.Name); ok {
		t.Fatalf("a token row survived the consume: %+v", row)
	}
}

// TestHostDeployRefusesRemnantOpenPastDedup pins §6 step 2's fence: the
// remnant-open arm fires past the dedup check, and a dedup hit is unaffected.
func TestHostDeployRefusesRemnantOpenPastDedup(t *testing.T) {
	entry := deployTestHost()
	configPath := deployTestConfigPath(t, entry)
	m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
		probe: deployProbeScript(t),
	})
	token := mintDeployToken(t, store, m, entry, "v0.9.0", true, "v1.2.3")
	created, err := m.Deploy(context.Background(), appwire.HostDeployParams{
		Name: entry.Name, Token: token.Value, OperationID: "op-1",
	})
	if err != nil {
		t.Fatalf("Deploy before the fence: %v", err)
	}
	waitOperationState(t, store, created.ID, hostops.StateComplete)

	remnantID := seedOpenRemnant(t, m, entry.Name)
	recordsBefore := len(store.Records())
	fresh := mintDeployToken(t, store, m, entry, "v0.9.0", true, "v1.2.3")
	_, err = m.Deploy(context.Background(), appwire.HostDeployParams{
		Name: entry.Name, Token: fresh.Value, OperationID: "op-2",
	})
	info, data, code := deployWireInfo(t, err)
	if info != appwire.ErrorRemnantOpen || code != appwire.CodeConflict {
		t.Fatalf("remnant refusal = (%q, code %d), want (%q, %d)", info, code, appwire.ErrorRemnantOpen, appwire.CodeConflict)
	}
	var gotRemnantID string
	if uerr := json.Unmarshal(data["remnantId"], &gotRemnantID); uerr != nil || gotRemnantID != remnantID {
		t.Fatalf("remnantId = %q (%v), want %q", gotRemnantID, uerr, remnantID)
	}
	if _, ok := store.OutstandingToken(entry.Name); !ok {
		t.Fatal("the remnant refusal consumed the token")
	}
	if got := len(store.Records()); got != recordsBefore {
		t.Fatalf("the remnant refusal created records: %d, want %d", got, recordsBefore)
	}

	// A dedup hit beats the fence.
	replay, err := m.Deploy(context.Background(), appwire.HostDeployParams{
		Name: entry.Name, Token: strings.Repeat("C", 32), OperationID: "op-1",
	})
	if err != nil {
		t.Fatalf("dedup hit with an open remnant refused: %v", err)
	}
	if replay.ID != created.ID {
		t.Fatalf("replay id = %q, want the original record %q", replay.ID, created.ID)
	}
}

// seedOpenRemnant stages an open teardown remnant fencing name and returns its id.
func seedOpenRemnant(t *testing.T, m *hubHostManager, name string) string {
	t.Helper()
	host, ok := m.cfg.hosts.Get(name)
	if !ok {
		t.Fatalf("no live host %q", name)
	}
	remnantID := mintRemnantID()
	remnant := newTeardownRemnant(hostRemnantKindRemove, "remove-host", host, "", m.nowTime())
	entries := m.cfg.store.snapshot()
	if err := m.persistHosts(entries, entries, hostPersistChange{remnant: &pendingHostRemnant{RemnantID: remnantID, Remnant: remnant}}); err != nil {
		t.Fatalf("stage remnant: %v", err)
	}
	return remnantID
}

// TestHostDeployRefusesABusyGate pins §5's busy classes as deploy renders them
// and the holder publication sub-window: an operation-held gate names the
// record id; the pre-record window and a plan-held gate render the transient
// form with no operation reference.
func TestHostDeployRefusesABusyGate(t *testing.T) {
	entry := deployTestHost()
	configPath := deployTestConfigPath(t, entry)
	m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{})
	token := mintDeployToken(t, store, m, entry, "v0.9.0", true, "v1.2.3")

	// The pre-record window: a deploy holds the gate with no record yet.
	preRecord, err := m.cfg.gate.TryAcquire(entry.Name, hostops.Holder{Kind: hostops.HolderOperation})
	if err != nil {
		t.Fatalf("TryAcquire: %v", err)
	}
	_, err = m.Deploy(context.Background(), appwire.HostDeployParams{
		Name: entry.Name, Token: token.Value, OperationID: "op-1",
	})
	if info, _, code := deployWireInfo(t, err); info != appwire.ErrorHostBusyTransient || code != appwire.CodeConflict {
		t.Fatalf("pre-record busy = (%q, %d), want (%q, %d)", info, code, appwire.ErrorHostBusyTransient, appwire.CodeConflict)
	}
	// The promotion: the same hold names its operation once the record exists.
	if err := m.cfg.gate.HoldAs(entry.Name, hostops.Holder{Kind: hostops.HolderOperation, OperationID: "00000000000000000042"}); err != nil {
		t.Fatalf("HoldAs: %v", err)
	}
	_, err = m.Deploy(context.Background(), appwire.HostDeployParams{
		Name: entry.Name, Token: token.Value, OperationID: "op-1",
	})
	info, data, _ := deployWireInfo(t, err)
	var operationID string
	if uerr := json.Unmarshal(data["operationId"], &operationID); uerr != nil {
		t.Fatalf("busy data carries no operationId: %v", uerr)
	}
	if info != appwire.ErrorHostBusyOperation || operationID != "00000000000000000042" {
		t.Fatalf("promoted busy = (%q, %q), want (%q, 00000000000000000042)",
			info, operationID, appwire.ErrorHostBusyOperation)
	}
	preRecord()

	// A plan-held gate renders the transient form with no operation reference.
	planRelease, err := m.cfg.gate.TryAcquire(entry.Name, hostops.Holder{Kind: hostops.HolderPlan})
	if err != nil {
		t.Fatalf("TryAcquire(plan): %v", err)
	}
	_, err = m.Deploy(context.Background(), appwire.HostDeployParams{
		Name: entry.Name, Token: token.Value, OperationID: "op-1",
	})
	info, data, _ = deployWireInfo(t, err)
	if info != appwire.ErrorHostBusyTransient {
		t.Fatalf("plan-held busy = %q, want %q", info, appwire.ErrorHostBusyTransient)
	}
	if _, ok := data["operationId"]; ok {
		t.Fatal("the transient form carried an operationId")
	}
	planRelease()

	// The token survived every contended attempt.
	if _, ok := store.OutstandingToken(entry.Name); !ok {
		t.Fatal("a busy refusal consumed the token")
	}
}

// TestHostDeployRefusesDetachedAndLeavesTheToken pins §6's detached-during-
// deploy rule: the channel gone at the gated probe is `host-detached`, the
// token is unconsumed and no record exists.
func TestHostDeployRefusesDetachedAndLeavesTheToken(t *testing.T) {
	entry := deployTestHost()
	configPath := deployTestConfigPath(t, entry)
	m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
		probe: func(context.Context, hostreg.Host, *appwire.Client, appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error) {
			return hubcore.HostRuntimeProbe{}, fmt.Errorf("%w: no live channel", errHostDetached)
		},
	})
	token := mintDeployToken(t, store, m, entry, "v0.9.0", true, "v1.2.3")
	_, err := m.Deploy(context.Background(), appwire.HostDeployParams{
		Name: entry.Name, Token: token.Value, OperationID: "op-1",
	})
	info, _, code := deployWireInfo(t, err)
	if info != appwire.ErrorHostDetached || code != appwire.CodeUnavailable {
		t.Fatalf("detached refusal = (%q, code %d), want (%q, %d)", info, code, appwire.ErrorHostDetached, appwire.CodeUnavailable)
	}
	if _, ok := store.OutstandingToken(entry.Name); !ok {
		t.Fatal("the detached refusal consumed the token")
	}
	if got := len(store.Records()); got != 0 {
		t.Fatalf("the detached refusal created records: %d", got)
	}
	if _, ok := store.ProbeEpoch(entry.Name); ok {
		t.Fatal("the detached refusal left a probe epoch behind")
	}
}

// TestHostDeployUnderGateRevalidationRefusesRunningDrift pins §6 step 3's
// execution-time re-resolution: a probe result that differs from the token's
// bindings is a typed stale-entry refusal with no record and no consumption.
func TestHostDeployUnderGateRevalidationRefusesRunningDrift(t *testing.T) {
	entry := deployTestHost()
	configPath := deployTestConfigPath(t, entry)
	m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
		probe: func(context.Context, hostreg.Host, *appwire.Client, appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error) {
			return hubcore.HostRuntimeProbe{Version: "v0.8.0", RunningHealthy: true}, nil
		},
	})
	token := mintDeployToken(t, store, m, entry, "v0.9.0", true, "v1.2.3")
	_, err := m.Deploy(context.Background(), appwire.HostDeployParams{
		Name: entry.Name, Token: token.Value, OperationID: "op-1",
	})
	info, data, code := deployWireInfo(t, err)
	if info != appwire.ErrorStaleEntry || code != appwire.CodeConflict {
		t.Fatalf("drift refusal = (%q, code %d), want (%q, %d)", info, code, appwire.ErrorStaleEntry, appwire.CodeConflict)
	}
	var binding string
	if uerr := json.Unmarshal(data["binding"], &binding); uerr != nil || binding != "running-version" {
		t.Fatalf("stale binding = %q (%v), want running-version", binding, uerr)
	}
	if _, ok := store.OutstandingToken(entry.Name); !ok {
		t.Fatal("the drift refusal consumed the token")
	}
	if got := len(store.Records()); got != 0 {
		t.Fatalf("the drift refusal created records: %d", got)
	}
	if _, ok := store.ProbeEpoch(entry.Name); ok {
		t.Fatal("the drift refusal left its probe epoch behind")
	}
}

// TestHostDeployUnderGateRevalidationRefusesFingerprintDrift pins the
// hub.toml-fingerprint arm: a hand edit between plan and deploy refuses.
func TestHostDeployUnderGateRevalidationRefusesFingerprintDrift(t *testing.T) {
	entry := deployTestHost()
	configPath := deployTestConfigPath(t, entry)
	m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{})
	token := mintDeployToken(t, store, m, entry, "v0.9.0", true, "v1.2.3")
	edited := entry
	edited.SSH = "m4-elsewhere.example"
	if err := os.WriteFile(configPath, []byte(planTestHubTOML([]hostreg.Host{edited})), 0o600); err != nil {
		t.Fatalf("rewrite hub.toml: %v", err)
	}
	_, err := m.Deploy(context.Background(), appwire.HostDeployParams{
		Name: entry.Name, Token: token.Value, OperationID: "op-1",
	})
	info, data, _ := deployWireInfo(t, err)
	var binding string
	if uerr := json.Unmarshal(data["binding"], &binding); uerr != nil || info != appwire.ErrorStaleEntry || binding != "hub.toml-fingerprint" {
		t.Fatalf("fingerprint drift refusal = (%q, %q, %v), want (stale-entry, hub.toml-fingerprint)", info, binding, uerr)
	}
	if _, ok := store.OutstandingToken(entry.Name); !ok {
		t.Fatal("the fingerprint drift refusal consumed the token")
	}
}

// TestHostDeployRefusesAConcurrentTerminalOperation pins §6 step 3's closing
// scan: an operation that finishes while the probe ran refuses the deploy with
// stale-entry (concurrent-terminal-op), token unconsumed.
func TestHostDeployRefusesAConcurrentTerminalOperation(t *testing.T) {
	entry := deployTestHost()
	configPath := deployTestConfigPath(t, entry)
	var store *hostops.Store
	var m *hubHostManager
	var otherID string
	m, store, _ = deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
		probe: func(context.Context, hostreg.Host, *appwire.Client, appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error) {
			// A terminal operation lands during the probe window.
			live, ok := m.liveHost(entry.Name)
			if !ok {
				return hubcore.HostRuntimeProbe{}, errors.New("the host vanished from the registry")
			}
			outcome, err := store.Create(hostops.OperationCreateRequest{
				ClientOperationID: "op-other", Host: entry.Name, Kind: hostops.KindRestart,
				Pair:           hostops.OperationPair{Generation: live.Generation, IncarnationID: live.IncarnationID},
				BootID:         "test-boot",
				SequenceBefore: store.Sequence(),
			})
			if err != nil {
				return hubcore.HostRuntimeProbe{}, err
			}
			record := outcome.Record
			otherID = record.ID
			if _, err := store.Transition(record.ID, hostops.StateFailed, func(r *hostops.Record) {
				r.Result = &hostops.Result{OK: false, Message: "done elsewhere"}
			}); err != nil {
				return hubcore.HostRuntimeProbe{}, err
			}
			return hubcore.HostRuntimeProbe{Version: "v0.9.0", RunningHealthy: true}, nil
		},
	})
	token := mintDeployToken(t, store, m, entry, "v0.9.0", true, "v1.2.3")
	_, err := m.Deploy(context.Background(), appwire.HostDeployParams{
		Name: entry.Name, Token: token.Value, OperationID: "op-1",
	})
	info, data, _ := deployWireInfo(t, err)
	var binding string
	_ = json.Unmarshal(data["binding"], &binding)
	if info != appwire.ErrorStaleEntry || binding != "concurrent-terminal-op" {
		t.Fatalf("concurrent-terminal refusal = (%q, %q), want (stale-entry, concurrent-terminal-op)", info, binding)
	}
	if otherID == "" {
		t.Fatal("the probe seam never created the competing record")
	}
	if _, ok := store.OutstandingToken(entry.Name); !ok {
		t.Fatal("the concurrent-terminal refusal consumed the token")
	}
	if got := len(store.Records()); got != 1 {
		t.Fatalf("records = %d, want only the competing record", got)
	}
}

// TestHostRestartRunsTheOperationAndCompletes is the restart happy path: a
// fresh create answers `pending`, the worker runs the 04b restart path, the
// post-operation probe proves the new process, and the record completes.
func TestHostRestartRunsTheOperationAndCompletes(t *testing.T) {
	entry := deployTestHost()
	entry.Generation = 2
	entry.IncarnationID = "inc-new"
	configPath := deployTestConfigPath(t, entry)
	before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	after := before.Add(time.Minute)
	m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
		restartVersion: "v1.2.3",
		probe:          restartProbeScript(t, "v1.2.3", "v1.2.3", before, after),
	})
	response, err := m.Restart(context.Background(), appwire.HostRestartParams{
		Name: entry.Name, OperationID: "op-1", Generation: 2, IncarnationID: "inc-new",
	})
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}
	if response.State != appwire.OperationStatePending {
		t.Fatalf("restart response = %+v, want pending", response)
	}
	record := waitOperationState(t, store, response.ID, hostops.StateComplete)
	if record.Kind != hostops.KindRestart || record.Generation != 2 || record.IncarnationID != "inc-new" {
		t.Fatalf("restart record = %+v", record)
	}
	if len(record.FencingEpoch) == 0 {
		t.Fatal("the restart record carries no fencing epoch")
	}
}

// TestHostRestartPostVerifyUnhealthyClassifiesAsRestartFailed pins the
// diagnostic classification of post-restart verification failures: when the
// replacement reattaches and reports healthy=false, the saved diagnostic carries
// code restart-failed while preserving the probe result in detail/message, and
// a more specific preflight failure after restart keeps its own code.
func TestHostRestartPostVerifyUnhealthyClassifiesAsRestartFailed(t *testing.T) {
	t.Run("unhealthy post-restart probe classifies as restart-failed", func(t *testing.T) {
		entry := deployTestHost()
		entry.Generation = 2
		entry.IncarnationID = "inc-unhealthy"
		configPath := deployTestConfigPath(t, entry)
		before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
		after := before.Add(time.Minute)
		var calls int
		m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			restartVersion: "v1.2.3",
			probe: func(_ context.Context, _ hostreg.Host, _ *appwire.Client, _ appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error) {
				calls++
				if calls == 1 {
					return hubcore.HostRuntimeProbe{Version: "v1.2.3", RunningHealthy: true, ProcessStartTime: &before}, nil
				}
				return hubcore.HostRuntimeProbe{Version: "v1.2.3", RunningHealthy: false, ProcessStartTime: &after}, nil
			},
		})
		response, err := m.Restart(context.Background(), appwire.HostRestartParams{
			Name: entry.Name, OperationID: "op-unhealthy", Generation: 2, IncarnationID: "inc-unhealthy",
		})
		if err != nil {
			t.Fatalf("Restart: %v", err)
		}
		record := waitOperationState(t, store, response.ID, hostops.StateFailed)
		if record.Result == nil || record.Result.Diagnostic == nil {
			t.Fatalf("failed restart record = %+v, want structured diagnostic", record)
		}
		if record.Result.Diagnostic.Code != appwire.HostDiagnosticCodeRestartFailed {
			t.Fatalf("diagnostic code = %q, want %q (detail=%q)",
				record.Result.Diagnostic.Code, appwire.HostDiagnosticCodeRestartFailed, record.Result.Diagnostic.Detail)
		}
		if !strings.Contains(record.Result.Diagnostic.Detail, "unhealthy") || !strings.Contains(record.Result.Message, "unhealthy") {
			t.Fatalf("detail=%q message=%q, want unhealthy probe outcome preserved",
				record.Result.Diagnostic.Detail, record.Result.Message)
		}
	})

	t.Run("more specific post-restart error keeps its own diagnostic code", func(t *testing.T) {
		entry := deployTestHost()
		entry.Generation = 2
		entry.IncarnationID = "inc-preflight-decode"
		configPath := deployTestConfigPath(t, entry)
		before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
		m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			restartVersion: "v1.2.3",
			probe:          restartProbeScript(t, "v1.2.3", "v1.2.3", before, before.Add(time.Minute)),
			facts: func(_ context.Context, _ hostreg.Host) (hubcore.HostPlanFacts, error) {
				return hubcore.HostPlanFacts{}, fmt.Errorf("%w: bad json", sshconn.ErrPreflightDecode)
			},
		})
		response, err := m.Restart(context.Background(), appwire.HostRestartParams{
			Name: entry.Name, OperationID: "op-preflight-decode", Generation: 2, IncarnationID: "inc-preflight-decode",
		})
		if err != nil {
			t.Fatalf("Restart: %v", err)
		}
		record := waitOperationState(t, store, response.ID, hostops.StateFailed)
		if record.Result == nil || record.Result.Diagnostic == nil {
			t.Fatalf("failed restart record = %+v, want structured diagnostic", record)
		}
		if record.Result.Diagnostic.Code != appwire.HostDiagnosticCodePreflightFailed {
			t.Fatalf("diagnostic code = %q, want %q", record.Result.Diagnostic.Code, appwire.HostDiagnosticCodePreflightFailed)
		}
	})
}

// TestHostRestartIncarnationPair pins §12's restart incarnation row at the
// handler: a retry repeating the old pair replays the retained record, a pair
// older than current with no record refuses stale-entry, and a reuse naming the
// new pair opens fresh.
func TestHostRestartIncarnationPair(t *testing.T) {
	entry := deployTestHost()
	entry.Generation = 2
	entry.IncarnationID = "inc-new"
	configPath := deployTestConfigPath(t, entry)
	before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	after := before.Add(time.Minute)
	m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
		restartVersion: "v1.2.3",
		probe:          restartProbeScript(t, "v1.2.3", "v1.2.3", before, after),
	})

	// The retained record from before the update: pinned to the superseded pair.
	retainedOutcome, err := store.Create(hostops.OperationCreateRequest{
		ClientOperationID: "op-old", Host: entry.Name, Kind: hostops.KindRestart,
		Pair:           hostops.OperationPair{Generation: 1, IncarnationID: "inc-old"},
		BootID:         "test-boot",
		SequenceBefore: store.Sequence(),
	})
	if err != nil {
		t.Fatalf("Create retained: %v", err)
	}
	retained := retainedOutcome.Record
	if _, err := store.Transition(retained.ID, hostops.StateFailed, func(r *hostops.Record) {
		r.Result = &hostops.Result{OK: false, Message: "old outcome"}
	}); err != nil {
		t.Fatalf("Transition retained: %v", err)
	}

	// A lost-response retry repeating the old pair replays the retained record.
	replay, err := m.Restart(context.Background(), appwire.HostRestartParams{
		Name: entry.Name, OperationID: "op-old", Generation: 1, IncarnationID: "inc-old",
	})
	if err != nil {
		t.Fatalf("old-pair retry: %v", err)
	}
	if replay.ID != retained.ID || replay.State != appwire.OperationStateFailed {
		t.Fatalf("old-pair retry = %+v, want the retained %s", replay, retained.ID)
	}

	// A pair older than current with no retained record is stale-entry.
	_, err = m.Restart(context.Background(), appwire.HostRestartParams{
		Name: entry.Name, OperationID: "op-other", Generation: 1, IncarnationID: "inc-missing",
	})
	info, data, _ := deployWireInfo(t, err)
	var binding string
	_ = json.Unmarshal(data["binding"], &binding)
	if info != appwire.ErrorStaleEntry || binding != "pruned-generation" {
		t.Fatalf("stale-pair refusal = (%q, %q), want (stale-entry, pruned-generation)", info, binding)
	}

	// The same operation ID naming the new pair opens fresh.
	fresh, err := m.Restart(context.Background(), appwire.HostRestartParams{
		Name: entry.Name, OperationID: "op-old", Generation: 2, IncarnationID: "inc-new",
	})
	if err != nil {
		t.Fatalf("new-pair reuse: %v", err)
	}
	if fresh.ID == retained.ID {
		t.Fatalf("the new-pair reuse replayed the superseded record %s", retained.ID)
	}
	waitOperationState(t, store, fresh.ID, hostops.StateComplete)
}

// TestHostOperationWorkerSurvivesAClientDisconnect pins §6's worker lifetime:
// the operation's worker runs under the controller-lifetime context, so
// canceling the RPC's context after the record exists neither cancels the
// worker nor stops it completing.
func TestHostOperationWorkerSurvivesAClientDisconnect(t *testing.T) {
	entry := deployTestHost()
	configPath := deployTestConfigPath(t, entry)
	entered := make(chan struct{})
	proceed := make(chan struct{})
	var sawCanceled atomic.Bool
	m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
		probe: deployProbeScript(t),
		deploy: func(ctx context.Context, host hostreg.Host, f sshconn.Preflight) (string, sshconn.Preflight, error) {
			close(entered)
			<-proceed
			if ctx.Err() != nil {
				sawCanceled.Store(true)
			}
			return deployTestTarget(t, host), f, nil
		},
	})
	token := mintDeployToken(t, store, m, entry, "v0.9.0", true, "v1.2.3")
	rpcCtx, cancelRPC := context.WithCancel(context.Background())
	response, err := m.Deploy(rpcCtx, appwire.HostDeployParams{
		Name: entry.Name, Token: token.Value, OperationID: "op-1",
	})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	<-entered
	cancelRPC()
	close(proceed)
	waitOperationState(t, store, response.ID, hostops.StateComplete)
	if sawCanceled.Load() {
		t.Fatal("the worker's context was canceled by the client disconnect")
	}
}

// TestHostOperationShutdownInterruptsAndReleasesTheGate pins the shutdown half
// of §6's worker lifetime: controller shutdown records `interrupted` with the
// shutdown note and releases the host's gate.
func TestHostOperationShutdownInterruptsAndReleasesTheGate(t *testing.T) {
	entry := deployTestHost()
	configPath := deployTestConfigPath(t, entry)
	entered := make(chan struct{})
	m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
		deploy: func(ctx context.Context, host hostreg.Host, f sshconn.Preflight) (string, sshconn.Preflight, error) {
			close(entered)
			<-ctx.Done()
			return "", f, ctx.Err()
		},
	})
	token := mintDeployToken(t, store, m, entry, "v0.9.0", true, "v1.2.3")
	response, err := m.Deploy(context.Background(), appwire.HostDeployParams{
		Name: entry.Name, Token: token.Value, OperationID: "op-1",
	})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	<-entered
	if moved := m.ShutdownHostOperations(2 * time.Second); moved != 0 {
		// The worker settles its own record; the pass is the belt-and-braces
		// half and must find nothing left.
		t.Fatalf("shutdown's leftover pass moved %d records, want 0 (the worker settled)", moved)
	}
	record, ok := store.Record(response.ID)
	if !ok || record.State != hostops.StateInterrupted {
		t.Fatalf("record after shutdown = %+v, want interrupted", record)
	}
	if record.Result == nil || record.Result.OK {
		t.Fatalf("interrupted note = %+v, want a failed result", record.Result)
	}
	if _, err := m.cfg.gate.TryAcquire(entry.Name, hostops.Holder{Kind: hostops.HolderPlan}); err != nil {
		t.Fatalf("the shutdown did not release the host's gate: %v", err)
	}
}

// gateHeldBy reports whether the hub's per-host gate for name is held by anyone
// other than this probe: a try-acquire that fails busy proves a holder.
func gateHeldBy(m *hubHostManager, name string) bool {
	release, err := m.cfg.gate.TryAcquire(name, hostops.Holder{Kind: hostops.HolderPlan})
	if err != nil {
		return true
	}
	release()
	return false
}

// progressText renders a record's progress lines for substring assertions.
func progressText(record hostops.Record) string {
	lines := make([]string, 0, len(record.Progress))
	for _, entry := range record.Progress {
		lines = append(lines, entry.Message)
	}
	return strings.Join(lines, "\n")
}

// TestHostDeployPlannedRestartReattachesUnderTheHeldGate pins §6 seam (d) and
// §12's restart-reattach row: the worker retains the host's gate across the
// restart's channel drop, reattaches through the gate-aware primitive — never
// the normal attach path — re-probes over the reattached channel, and hands the
// supervisor off under the still-held gate before releasing it.
func TestHostDeployPlannedRestartReattachesUnderTheHeldGate(t *testing.T) {
	entry := deployTestHost()
	configPath := deployTestConfigPath(t, entry)
	before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	after := before.Add(90 * time.Second)
	var restartSawGateHeld, reattachSawGateHeld, handoffSawGateHeld atomic.Bool
	var reattachCalls, handoffCalls atomic.Int64
	var m *hubHostManager
	var store *hostops.Store
	m, store, _ = deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
		probe: restartProbeScript(t, "dev", "dev", before, after),
		restart: func(context.Context, hostreg.Host, sshconn.Preflight) error {
			restartSawGateHeld.Store(gateHeldBy(m, entry.Name))
			return nil
		},
		attachUnderGate: func(_ context.Context, got hostreg.Host, holder hostops.Holder, explicit bool) (func() bool, error) {
			reattachSawGateHeld.Store(gateHeldBy(m, entry.Name))
			if explicit {
				t.Error("the post-restart reattach ran with explicit=true; a reattach must never bootstrap a hub")
			}
			live, ok := m.liveHost(got.Name)
			if !ok || !hostreg.SameRegistration(live, got) {
				return nil, fmt.Errorf("the reattach ran for %q/%d, not the live registration %+v", got.Name, got.Generation, live)
			}
			if holder.Kind != hostops.HolderOperation || holder.OperationID == "" {
				return nil, fmt.Errorf("the reattach presented holder %+v, want the operation holder naming the record", holder)
			}
			reattachCalls.Add(1)
			return func() bool {
				handoffSawGateHeld.Store(gateHeldBy(m, entry.Name))
				handoffCalls.Add(1)
				return true
			}, nil
		},
	})
	token := mintDeployToken(t, store, m, entry, "dev", true, "dev")
	response, err := m.Deploy(context.Background(), appwire.HostDeployParams{
		Name: entry.Name, Token: token.Value, OperationID: "op-1",
	})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	record := waitOperationState(t, store, response.ID, hostops.StateComplete)
	if !restartSawGateHeld.Load() {
		t.Fatal("the restart step ran without the host's gate held")
	}
	if !reattachSawGateHeld.Load() {
		t.Fatal("the operation-owned reattach ran without the host's gate held")
	}
	if !handoffSawGateHeld.Load() {
		t.Fatal("the supervisor handoff ran after the gate was released")
	}
	if got := reattachCalls.Load(); got != 1 {
		t.Fatalf("reattach calls = %d, want 1", got)
	}
	if got := handoffCalls.Load(); got != 1 {
		t.Fatalf("handoff calls = %d, want 1", got)
	}
	if record.Result == nil || !record.Result.OK {
		t.Fatalf("planned-restart record result = %+v, want ok", record.Result)
	}
	progress := progressText(record)
	if !strings.Contains(progress, "under the held host gate") {
		t.Fatalf("the record does not name the under-gate reattach:\n%s", progress)
	}
	if strings.Contains(progress, "releasing the host gate") {
		t.Fatalf("the seam-(d) interim release point survives:\n%s", progress)
	}
}

// TestHostRestartUnattachedAttachFirstsUnderTheHeldGate pins §6's attach-first
// arm and §12's row: a restart whose host has no attached channel runs the
// operation-owned attach under the already-held gate first (never refusing
// host-detached), names the attach-first path in the record, and still
// reattaches after the restart drops that channel.
func TestHostRestartUnattachedAttachFirstsUnderTheHeldGate(t *testing.T) {
	entry := deployTestHost()
	entry.Generation = 2
	entry.IncarnationID = "inc-new"
	configPath := deployTestConfigPath(t, entry)
	before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	after := before.Add(time.Minute)
	var attachedState atomic.Bool
	var attachCalls, attachFirstCalls, restartCalls atomic.Int64
	var attachGateFree atomic.Bool
	var m *hubHostManager
	var store *hostops.Store
	m, store, _ = deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
		restartVersion: "dev",
		probe:          restartProbeScript(t, "dev", "dev", before, after),
		clientAttached: func(string) (*appwire.Client, bool) { return &appwire.Client{}, attachedState.Load() },
		attached:       func(string) (sshconn.Preflight, bool) { return deployTestFacts(entry), attachedState.Load() },
		restart: func(context.Context, hostreg.Host, sshconn.Preflight) error {
			restartCalls.Add(1)
			attachedState.Store(false) // the restart drops the channel
			return nil
		},
		attachUnderGate: func(_ context.Context, _ hostreg.Host, _ hostops.Holder, explicit bool) (func() bool, error) {
			call := attachCalls.Add(1)
			if call == 1 && !explicit {
				t.Error("the attach-first arm ran with explicit=false; a first attach keeps the bootstrap semantics")
			}
			if call == 2 && explicit {
				t.Error("the post-restart reattach ran with explicit=true; a reattach must never bootstrap a hub")
			}
			if !gateHeldBy(m, entry.Name) {
				attachGateFree.Store(true)
			}
			if call == 1 {
				attachFirstCalls.Add(1)
			}
			attachedState.Store(true)
			return func() bool { return true }, nil
		},
	})
	// The host is unattached: the handler must accept the restart and let the
	// worker attach first, never refuse host-detached.
	response, err := m.Restart(context.Background(), appwire.HostRestartParams{
		Name: entry.Name, OperationID: "op-1", Generation: 2, IncarnationID: "inc-new",
	})
	if err != nil {
		t.Fatalf("Restart on an unattached host: %v", err)
	}
	record := waitOperationState(t, store, response.ID, hostops.StateComplete)
	if got := restartCalls.Load(); got != 1 {
		t.Fatalf("restart calls = %d, want 1", got)
	}
	if got := attachCalls.Load(); got != 2 {
		t.Fatalf("attach calls = %d, want the attach-first plus the post-restart reattach", got)
	}
	if got := attachFirstCalls.Load(); got != 1 {
		t.Fatalf("attach-first calls = %d, want 1", got)
	}
	if attachGateFree.Load() {
		t.Fatal("an attach-under-gate call ran without the host's gate held")
	}
	if record.Result == nil || !record.Result.OK {
		t.Fatalf("attach-first restart record result = %+v, want ok", record.Result)
	}
	progress := progressText(record)
	if !strings.Contains(progress, "attach-first") {
		t.Fatalf("the record does not name the attach-first path:\n%s", progress)
	}
}

// TestHostRestartDroppedChannelAttachFirstsUnderTheHeldGate pins the
// detached-window rule: a restart whose channel drops between the handler's
// resolution and the worker's start attaches first under the held gate. The
// attach-first decision is re-evaluated where the channel is used, never
// trusted from the earlier check.
func TestHostRestartDroppedChannelAttachFirstsUnderTheHeldGate(t *testing.T) {
	entry := deployTestHost()
	entry.Generation = 2
	entry.IncarnationID = "inc-new"
	configPath := deployTestConfigPath(t, entry)
	before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	after := before.Add(time.Minute)
	var attachState atomic.Bool
	var clientChecks, attachCalls, attachFirstCalls atomic.Int64
	var m *hubHostManager
	var store *hostops.Store
	m, store, _ = deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
		restartVersion: "dev",
		probe:          restartProbeScript(t, "dev", "dev", before, after),
		clientAttached: func(string) (*appwire.Client, bool) {
			// The handler's check (the first call) sees the host attached; the
			// drop lands before the worker's own check, which must attach first.
			return &appwire.Client{}, clientChecks.Add(1) == 1 || attachState.Load()
		},
		attached: func(string) (sshconn.Preflight, bool) { return deployTestFacts(entry), attachState.Load() },
		restart: func(context.Context, hostreg.Host, sshconn.Preflight) error {
			attachState.Store(false) // the restart drops the channel
			return nil
		},
		attachUnderGate: func(_ context.Context, _ hostreg.Host, _ hostops.Holder, explicit bool) (func() bool, error) {
			call := attachCalls.Add(1)
			if call == 1 {
				attachFirstCalls.Add(1)
			}
			if call == 1 && !explicit {
				t.Error("the attach-first arm ran with explicit=false; a first attach keeps the bootstrap semantics")
			}
			if call == 2 && explicit {
				t.Error("the post-restart reattach ran with explicit=true; a reattach must never bootstrap a hub")
			}
			attachState.Store(true)
			return func() bool { return true }, nil
		},
	})
	response, err := m.Restart(context.Background(), appwire.HostRestartParams{
		Name: entry.Name, OperationID: "op-1", Generation: 2, IncarnationID: "inc-new",
	})
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}
	record := waitOperationState(t, store, response.ID, hostops.StateComplete)
	if got := attachFirstCalls.Load(); got != 1 {
		t.Fatalf("attach-first calls = %d, want 1 for the channel that dropped before the worker", got)
	}
	if got := attachCalls.Load(); got != 2 {
		t.Fatalf("attach calls = %d, want the attach-first plus the post-restart reattach", got)
	}
	if record.Result == nil || !record.Result.OK {
		t.Fatalf("dropped-window restart record result = %+v, want ok", record.Result)
	}
	if progress := progressText(record); !strings.Contains(progress, "attach-first") {
		t.Fatalf("the record does not name the attach-first path:\n%s", progress)
	}
}

// TestHostRestartAttachFirstHandsOffWhenTheRestartFails pins the retained
// handoff: when a restart fails after the attach-first attached the host, the
// worker still hands that channel to a supervisor under the held gate before
// releasing — a failed restart must never strand a live attached channel.
func TestHostRestartAttachFirstHandsOffWhenTheRestartFails(t *testing.T) {
	entry := deployTestHost()
	entry.Generation = 2
	entry.IncarnationID = "inc-new"
	configPath := deployTestConfigPath(t, entry)
	before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	after := before.Add(time.Minute)
	var attachedState atomic.Bool
	var handoffCalls atomic.Int64
	var handoffSawGateHeld atomic.Bool
	handedOffCh := make(chan struct{}, 1)
	var m *hubHostManager
	var store *hostops.Store
	m, store, _ = deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
		restartVersion: "dev",
		probe:          restartProbeScript(t, "dev", "dev", before, after),
		clientAttached: func(string) (*appwire.Client, bool) { return &appwire.Client{}, attachedState.Load() },
		attached:       func(string) (sshconn.Preflight, bool) { return deployTestFacts(entry), attachedState.Load() },
		restart: func(context.Context, hostreg.Host, sshconn.Preflight) error {
			return errors.New("the restart command failed before replacing the process")
		},
		attachUnderGate: func(_ context.Context, _ hostreg.Host, _ hostops.Holder, explicit bool) (func() bool, error) {
			attachedState.Store(true)
			return func() bool {
				handoffSawGateHeld.Store(gateHeldBy(m, entry.Name))
				handoffCalls.Add(1)
				select {
				case handedOffCh <- struct{}{}:
				default:
				}
				return true
			}, nil
		},
	})
	response, err := m.Restart(context.Background(), appwire.HostRestartParams{
		Name: entry.Name, OperationID: "op-1", Generation: 2, IncarnationID: "inc-new",
	})
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}
	record := waitOperationState(t, store, response.ID, hostops.StateFailed)
	if record.Result == nil || record.Result.OK {
		t.Fatalf("failed restart record result = %+v, want a failure", record.Result)
	}
	// The restart-failure path records its outcome through fail(), which hands
	// the channel off before m.failOperation writes the terminal state, so the
	// handoff has run by the time the record reads failed; the worker's
	// deferred finish is only the backstop for exits that return without a
	// failure. Wait on the handoff signal rather than assuming it already ran.
	select {
	case <-handedOffCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("handoff calls = %d, want the attach-first channel handed off despite the failed restart", handoffCalls.Load())
	}
	if got := handoffCalls.Load(); got != 1 {
		t.Fatalf("handoff calls = %d, want the attach-first channel handed off despite the failed restart", got)
	}
	if !handoffSawGateHeld.Load() {
		t.Fatal("the handoff ran after the gate was released")
	}
}

// TestHostRestartReattachRetriesATransientAttachFailure pins the restored
// tolerance: under the held gate the dropped channel's supervisor cannot
// reconnect, so a host still coming back up after a reboot can refuse the
// reattach dial with a retryable error. A transient failure is retried within
// the refresh window instead of failing the whole restart on the first dial,
// and the record shows the reattach path exactly once — retries are one step,
// not many.
func TestHostRestartReattachRetriesATransientAttachFailure(t *testing.T) {
	entry := deployTestHost()
	entry.Generation = 2
	entry.IncarnationID = "inc-new"
	configPath := deployTestConfigPath(t, entry)
	before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	after := before.Add(time.Minute)
	var attachCalls, handedOff atomic.Int64
	var m *hubHostManager
	var store *hostops.Store
	m, store, _ = deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
		restartVersion: "dev",
		probe:          restartProbeScript(t, "dev", "dev", before, after),
		clientAttached: func(string) (*appwire.Client, bool) { return &appwire.Client{}, true },
		attached:       func(string) (sshconn.Preflight, bool) { return deployTestFacts(entry), true },
		restart:        func(context.Context, hostreg.Host, sshconn.Preflight) error { return nil },
		attachUnderGate: func(_ context.Context, _ hostreg.Host, _ hostops.Holder, explicit bool) (func() bool, error) {
			if explicit {
				t.Error("the post-restart reattach ran with explicit=true; a reattach must never bootstrap a hub")
			}
			if call := attachCalls.Add(1); call <= 2 {
				// The host is not accepting dials yet: a retryable transport error.
				return nil, errors.New("dial tcp 10.0.0.5:22: connect: connection refused")
			}
			return func() bool { handedOff.Add(1); return true }, nil
		},
	})
	m.cfg.probeTimeout = 300 * time.Millisecond // refreshWindow = 1.2s: two retries fit
	response, err := m.Restart(context.Background(), appwire.HostRestartParams{
		Name: entry.Name, OperationID: "op-1", Generation: 2, IncarnationID: "inc-new",
	})
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}
	record := waitOperationState(t, store, response.ID, hostops.StateComplete)
	if record.Result == nil || !record.Result.OK {
		t.Fatalf("transient-reattach restart record result = %+v, want ok", record.Result)
	}
	if got := attachCalls.Load(); got != 3 {
		t.Fatalf("attach calls = %d, want 3 (two transient refusals, then the success)", got)
	}
	if got := handedOff.Load(); got != 1 {
		t.Fatalf("handoff calls = %d, want 1", got)
	}
	progress := progressText(record)
	if got := strings.Count(progress, "reattaching the host under the held host gate"); got != 1 {
		t.Fatalf("the record shows %d reattach progress lines, want 1:\n%s", got, progress)
	}
}

// TestHostRestartReattachFailsFastOnATerminalAttachFailure pins the other side
// of the tolerance: a terminal attach cause cannot be fixed by waiting, so the
// reattach fails on the first attempt and the record carries the terminal
// cause verbatim.
func TestHostRestartReattachFailsFastOnATerminalAttachFailure(t *testing.T) {
	// The attach fails for a terminal cause; the record must carry this one.
	const terminalDetail = "fixture: host speaks another protocol"
	terminalCause := fmt.Errorf("%w: %s", sshconn.ErrProtocolIncompatible, terminalDetail)
	entry := deployTestHost()
	entry.Generation = 2
	entry.IncarnationID = "inc-new"
	configPath := deployTestConfigPath(t, entry)
	before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	after := before.Add(time.Minute)
	var attachCalls atomic.Int64
	var m *hubHostManager
	var store *hostops.Store
	m, store, _ = deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
		restartVersion: "dev",
		probe:          restartProbeScript(t, "dev", "dev", before, after),
		clientAttached: func(string) (*appwire.Client, bool) { return &appwire.Client{}, true },
		attached:       func(string) (sshconn.Preflight, bool) { return deployTestFacts(entry), true },
		restart:        func(context.Context, hostreg.Host, sshconn.Preflight) error { return nil },
		attachUnderGate: func(_ context.Context, _ hostreg.Host, _ hostops.Holder, _ bool) (func() bool, error) {
			attachCalls.Add(1)
			return nil, terminalCause
		},
	})
	m.cfg.probeTimeout = 300 * time.Millisecond
	response, err := m.Restart(context.Background(), appwire.HostRestartParams{
		Name: entry.Name, OperationID: "op-1", Generation: 2, IncarnationID: "inc-new",
	})
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}
	record := waitOperationState(t, store, response.ID, hostops.StateFailed)
	if got := attachCalls.Load(); got != 1 {
		t.Fatalf("attach calls = %d, want 1: a terminal cause must not be retried", got)
	}
	if record.Result == nil || record.Result.OK {
		t.Fatalf("terminal-reattach restart record result = %+v, want a failure", record.Result)
	}
	if diag := record.Result.Diagnostic; diag == nil || diag.Code != appwire.HostDiagnosticCodeProtocolIncompatible {
		t.Fatalf("the record's diagnostic = %+v, want %q", diag, appwire.HostDiagnosticCodeProtocolIncompatible)
	} else if !strings.Contains(diag.Detail, terminalDetail) {
		t.Fatalf("the record does not carry the terminal cause the attach returned:\n%s", diag.Detail)
	}
	if progress := progressText(record); strings.Count(progress, "reattaching the host under the held host gate") != 1 {
		t.Fatalf("the record does not show the reattach path exactly once:\n%s", progress)
	}
}

// TestHostRestartReattachReportsAnExhaustedRefreshWindow pins the honest
// failure arm: when the host never comes back within the refresh window, the
// retry stops at the bound, the operation fails with a message naming the
// window, and the last cause travels with it — never a claim of success.
func TestHostRestartReattachReportsAnExhaustedRefreshWindow(t *testing.T) {
	entry := deployTestHost()
	entry.Generation = 2
	entry.IncarnationID = "inc-new"
	configPath := deployTestConfigPath(t, entry)
	before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	after := before.Add(time.Minute)
	var attachCalls atomic.Int64
	var m *hubHostManager
	var store *hostops.Store
	m, store, _ = deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
		restartVersion: "dev",
		probe:          restartProbeScript(t, "dev", "dev", before, after),
		clientAttached: func(string) (*appwire.Client, bool) { return &appwire.Client{}, true },
		attached:       func(string) (sshconn.Preflight, bool) { return deployTestFacts(entry), true },
		restart:        func(context.Context, hostreg.Host, sshconn.Preflight) error { return nil },
		attachUnderGate: func(_ context.Context, _ hostreg.Host, _ hostops.Holder, _ bool) (func() bool, error) {
			attachCalls.Add(1)
			return nil, errors.New("dial tcp 10.0.0.5:22: connect: connection refused")
		},
	})
	m.cfg.probeTimeout = 100 * time.Millisecond // refreshWindow = 400ms
	response, err := m.Restart(context.Background(), appwire.HostRestartParams{
		Name: entry.Name, OperationID: "op-1", Generation: 2, IncarnationID: "inc-new",
	})
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}
	record := waitOperationState(t, store, response.ID, hostops.StateFailed)
	if got := attachCalls.Load(); got < 2 || got > 3 {
		t.Fatalf("attach calls = %d, want the retry bounded by the window (2 or 3)", got)
	}
	if record.Result == nil || record.Result.OK {
		t.Fatalf("exhausted-window restart record result = %+v, want a failure", record.Result)
	}
	if record.Result.Diagnostic == nil || !strings.Contains(record.Result.Diagnostic.Detail, "connection refused") {
		t.Fatalf("the last cause did not travel with the failure diagnostic:\n%+v", record.Result)
	}
	if progress := progressText(record); strings.Count(progress, "reattaching the host under the held host gate") != 1 {
		t.Fatalf("the record does not show the reattach path exactly once:\n%s", progress)
	}
}

// promotionFailingGate fails the first HoldAs it sees — the record promotion
// startOperation logs as non-fatal — and tracks the holder its inner gate
// carries, so a test can prove the worker restores the holder before its attach
// (the gate-aware primitive requires the gate to carry the holder presented).
type promotionFailingGate struct {
	inner hostops.Gate
	mu    sync.Mutex
	calls int
	// effective is the holder the inner gate carries: what TryAcquire
	// registered, or what the last successful HoldAs published.
	effective hostops.Holder
}

func (g *promotionFailingGate) TryAcquire(host string, holder hostops.Holder) (func(), error) {
	release, err := g.inner.TryAcquire(host, holder)
	if err == nil {
		g.mu.Lock()
		g.effective = holder
		g.mu.Unlock()
	}
	return release, err
}

func (g *promotionFailingGate) HoldAs(host string, holder hostops.Holder) error {
	g.mu.Lock()
	g.calls++
	fail := g.calls == 1
	g.mu.Unlock()
	if fail {
		// The promotion that could not publish: the inner gate keeps the
		// pre-record holder TryAcquire registered.
		return hostops.ErrGateNotHeld
	}
	if err := g.inner.HoldAs(host, holder); err != nil {
		return err
	}
	g.mu.Lock()
	g.effective = holder
	g.mu.Unlock()
	return nil
}

func (g *promotionFailingGate) effectiveHolder() hostops.Holder {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.effective
}

// holderTrackingGate delegates to inner and records the holder the inner gate
// carries, so a test can observe the gate's holder across the attach ladder's
// own holder changes (an Ensure-triggered deploy promotes it and restores the
// manager holder when the step finishes).
type holderTrackingGate struct {
	inner hostops.Gate
	mu    sync.Mutex
	// effective is the holder the inner gate carries: what TryAcquire
	// registered, or what the last successful HoldAs published.
	effective hostops.Holder
}

func (g *holderTrackingGate) TryAcquire(host string, holder hostops.Holder) (func(), error) {
	release, err := g.inner.TryAcquire(host, holder)
	if err == nil {
		g.mu.Lock()
		g.effective = holder
		g.mu.Unlock()
	}
	return release, err
}

func (g *holderTrackingGate) HoldAs(host string, holder hostops.Holder) error {
	if err := g.inner.HoldAs(host, holder); err != nil {
		return err
	}
	g.mu.Lock()
	g.effective = holder
	g.mu.Unlock()
	return nil
}

func (g *holderTrackingGate) effectiveHolder() hostops.Holder {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.effective
}

// TestHostRestartRestoresTheHolderAfterANestedEnsureDeploy pins the nested-
// deploy interaction: the attach ladder can run an Ensure-triggered deploy
// whose recorder promotes the gate to the inner operation and whose finish
// restores the manager holder. The worker must re-assert its own holder after
// the attach — otherwise the handoff's own-hold precondition refuses and a
// published channel is left unsupervised with the operation recorded failed.
func TestHostRestartRestoresTheHolderAfterANestedEnsureDeploy(t *testing.T) {
	entry := deployTestHost()
	entry.Generation = 2
	entry.IncarnationID = "inc-new"
	configPath := deployTestConfigPath(t, entry)
	before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	after := before.Add(time.Minute)
	var gate *holderTrackingGate
	var handoffRefused atomic.Bool
	var m *hubHostManager
	var store *hostops.Store
	m, store, _ = deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
		restartVersion: "dev",
		probe:          restartProbeScript(t, "dev", "dev", before, after),
		attachUnderGate: func(_ context.Context, got hostreg.Host, holder hostops.Holder, explicit bool) (func() bool, error) {
			if explicit {
				t.Error("the post-restart reattach ran with explicit=true; a reattach must never bootstrap a hub")
			}
			// The attach ladder ran an Ensure-triggered deploy: its recorder
			// promoted the gate to the inner operation, and its finish restored
			// the manager holder, exactly as m.EnsureDeploy/finishEnsureOperation
			// do in production.
			if err := gate.HoldAs(got.Name, hostops.Holder{Kind: hostops.HolderManager, Activity: "attach"}); err != nil {
				return nil, err
			}
			return func() bool {
				if got := gate.effectiveHolder(); got != holder {
					handoffRefused.Store(true)
					return false
				}
				return true
			}, nil
		},
	})
	gate = &holderTrackingGate{inner: m.cfg.gate}
	m.cfg.gate = gate

	response, err := m.Restart(context.Background(), appwire.HostRestartParams{
		Name: entry.Name, OperationID: "op-1", Generation: 2, IncarnationID: "inc-new",
	})
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}
	record := waitOperationState(t, store, response.ID, hostops.StateComplete)
	if handoffRefused.Load() {
		t.Fatal("the handoff's own-hold precondition refused after the nested Ensure deploy")
	}
	if record.Result == nil || !record.Result.OK {
		t.Fatalf("restart record result = %+v, want ok", record.Result)
	}
	if got := gate.effectiveHolder(); got.OperationID != record.ID {
		t.Fatalf("the gate carries holder %+v, want the operation holder %q restored", got, record.ID)
	}
}

// TestHostRestartRestoresTheOperationHolderBeforeTheAttach pins the contract
// agreement between the non-fatal record promotion and the primitive's
// own-holder precondition: a promotion that could not publish must not leave
// the worker presenting a holder the gate does not carry.
func TestHostRestartRestoresTheOperationHolderBeforeTheAttach(t *testing.T) {
	entry := deployTestHost()
	entry.Generation = 2
	entry.IncarnationID = "inc-new"
	configPath := deployTestConfigPath(t, entry)
	before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	after := before.Add(time.Minute)
	var gate *promotionFailingGate
	var m *hubHostManager
	var store *hostops.Store
	m, store, _ = deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
		restartVersion: "dev",
		probe:          restartProbeScript(t, "dev", "dev", before, after),
		attachUnderGate: func(_ context.Context, _ hostreg.Host, holder hostops.Holder, explicit bool) (func() bool, error) {
			// The primitive refuses unless the gate carries the presented
			// holder, so standing that check in here makes a lost promotion
			// observably fatal without it.
			if got := gate.effectiveHolder(); got.OperationID != holder.OperationID {
				return nil, fmt.Errorf("the gate carries holder %+v, the attach presents %+v", got, holder)
			}
			return func() bool { return true }, nil
		},
	})
	gate = &promotionFailingGate{inner: m.cfg.gate}
	m.cfg.gate = gate

	response, err := m.Restart(context.Background(), appwire.HostRestartParams{
		Name: entry.Name, OperationID: "op-1", Generation: 2, IncarnationID: "inc-new",
	})
	if err != nil {
		t.Fatalf("Restart despite the failed record promotion: %v", err)
	}
	record := waitOperationState(t, store, response.ID, hostops.StateComplete)
	if record.Result == nil || !record.Result.OK {
		t.Fatalf("restart record result = %+v, want ok", record.Result)
	}
	gate.mu.Lock()
	calls, effective := gate.calls, gate.effective
	gate.mu.Unlock()
	if calls < 2 {
		t.Fatalf("HoldAs calls = %d, want the failed promotion plus the worker's restore", calls)
	}
	if effective.OperationID != record.ID {
		t.Fatalf("the gate carries holder %+v, want the record holder %q restored", effective, record.ID)
	}
}

// nthHoldAsFailingGate fails the chosen HoldAs call (1-based) and delegates
// every other call, so a test can break one specific holder publication — the
// post-attach restore, say — without disturbing the others.
type nthHoldAsFailingGate struct {
	inner  hostops.Gate
	mu     sync.Mutex
	calls  int
	failAt int
}

func (g *nthHoldAsFailingGate) TryAcquire(host string, holder hostops.Holder) (func(), error) {
	return g.inner.TryAcquire(host, holder)
}

func (g *nthHoldAsFailingGate) HoldAs(host string, holder hostops.Holder) error {
	g.mu.Lock()
	g.calls++
	fail := g.calls == g.failAt
	g.mu.Unlock()
	if fail {
		return hostops.ErrGateNotHeld
	}
	return g.inner.HoldAs(host, holder)
}

// TestHostRestartKeepsThePublishedChannelsHandoffWhenTheHolderRestoreFails pins
// the restore-failure contract: when the post-attach holder restore fails after
// the attach published a channel, the worker still invokes that channel's
// handoff before recording the failure, so a published channel is never left
// without the supervisor start its handoff owns.
func TestHostRestartKeepsThePublishedChannelsHandoffWhenTheHolderRestoreFails(t *testing.T) {
	entry := deployTestHost()
	entry.Generation = 2
	entry.IncarnationID = "inc-new"
	configPath := deployTestConfigPath(t, entry)
	before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	after := before.Add(time.Minute)
	var handoffCalls atomic.Int64
	var m *hubHostManager
	var store *hostops.Store
	m, store, _ = deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
		restartVersion: "dev",
		probe:          restartProbeScript(t, "dev", "dev", before, after),
		attachUnderGate: func(_ context.Context, _ hostreg.Host, _ hostops.Holder, explicit bool) (func() bool, error) {
			if explicit {
				t.Error("the post-restart reattach ran with explicit=true; a reattach must never bootstrap a hub")
			}
			return func() bool {
				handoffCalls.Add(1)
				return true
			}, nil
		},
	})
	// Call 1 is the record promotion, call 2 the pre-attach restore, call 3 the
	// post-attach restore: failing only call 3 leaves the gate held by the
	// operation holder, so the handoff itself can still run.
	m.cfg.gate = &nthHoldAsFailingGate{inner: m.cfg.gate, failAt: 3}

	response, err := m.Restart(context.Background(), appwire.HostRestartParams{
		Name: entry.Name, OperationID: "op-1", Generation: 2, IncarnationID: "inc-new",
	})
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}
	record := waitOperationState(t, store, response.ID, hostops.StateFailed)
	if record.Result == nil || record.Result.OK {
		t.Fatalf("failure = %+v, want the restore failure recorded", record.Result)
	}
	if got := handoffCalls.Load(); got != 1 {
		t.Fatalf("handoff calls = %d, want the published channel's handoff invoked despite the restore failure", got)
	}
}

// TestHostRestartWithoutAnAttachSeamPreservesTheNoManagerArm pins the
// manager-less contract: with no operation-owned attach wired there is no
// channel to reattach, so the worker's arm is a no-op success — exactly the
// interim wait's manager-less arm — and the refresh's own attachment check
// still decides completion.
func TestHostRestartWithoutAnAttachSeamPreservesTheNoManagerArm(t *testing.T) {
	entry := deployTestHost()
	entry.Generation = 2
	entry.IncarnationID = "inc-new"
	configPath := deployTestConfigPath(t, entry)
	before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	after := before.Add(time.Minute)
	m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
		restartVersion: "dev",
		probe:          restartProbeScript(t, "dev", "dev", before, after),
	})
	m.cfg.attachUnderGate = nil // the manager-less configuration

	response, err := m.Restart(context.Background(), appwire.HostRestartParams{
		Name: entry.Name, OperationID: "op-1", Generation: 2, IncarnationID: "inc-new",
	})
	if err != nil {
		t.Fatalf("Restart without an attach seam: %v", err)
	}
	record := waitOperationState(t, store, response.ID, hostops.StateComplete)
	if record.Result == nil || !record.Result.OK {
		t.Fatalf("restart record result = %+v, want ok", record.Result)
	}
}

// TestHostRestartAttachFirstProbesTheFreshlyAttachedClient pins the probe's
// client source: the pre-restart probe resolves the live client after the
// attach-first attach, never a value captured before the worker ran — the
// attach-first arm's probe must see the client the attach just published, not
// nil and not the dropped predecessor.
func TestHostRestartAttachFirstProbesTheFreshlyAttachedClient(t *testing.T) {
	entry := deployTestHost()
	entry.Generation = 2
	entry.IncarnationID = "inc-new"
	configPath := deployTestConfigPath(t, entry)
	before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	after := before.Add(time.Minute)
	var attachState atomic.Bool
	var published atomic.Pointer[appwire.Client]
	var probeSawStaleClient atomic.Bool
	probe := restartProbeScript(t, "dev", "dev", before, after)
	var m *hubHostManager
	var store *hostops.Store
	m, store, _ = deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
		restartVersion: "dev",
		probe: func(ctx context.Context, host hostreg.Host, client *appwire.Client, epoch appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error) {
			if client == nil || client != published.Load() {
				probeSawStaleClient.Store(true)
			}
			return probe(ctx, host, client, epoch)
		},
		clientAttached: func(string) (*appwire.Client, bool) {
			if !attachState.Load() {
				return nil, false
			}
			return published.Load(), true
		},
		attached: func(string) (sshconn.Preflight, bool) { return deployTestFacts(entry), attachState.Load() },
		restart: func(context.Context, hostreg.Host, sshconn.Preflight) error {
			attachState.Store(false) // the restart drops the channel
			return nil
		},
		attachUnderGate: func(_ context.Context, _ hostreg.Host, _ hostops.Holder, explicit bool) (func() bool, error) {
			published.Store(&appwire.Client{})
			attachState.Store(true)
			return func() bool { return true }, nil
		},
	})
	response, err := m.Restart(context.Background(), appwire.HostRestartParams{
		Name: entry.Name, OperationID: "op-1", Generation: 2, IncarnationID: "inc-new",
	})
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}
	record := waitOperationState(t, store, response.ID, hostops.StateComplete)
	if record.Result == nil || !record.Result.OK {
		t.Fatalf("restart record result = %+v, want ok", record.Result)
	}
	if probeSawStaleClient.Load() {
		t.Fatal("a running probe received nil or a client other than the freshly attached one")
	}
}

// TestHostDeployPostRefreshRecordsAnUnverifiableFailureVerbatim pins §6's
// verification rule: a post-restart probe whose process start time did not
// change is a recorded failure, never a clean success.
func TestHostDeployPostRefreshRecordsAnUnverifiableFailureVerbatim(t *testing.T) {
	entry := deployTestHost()
	configPath := deployTestConfigPath(t, entry)
	same := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
		probe: restartProbeScript(t, "dev", "dev", same, same),
	})
	token := mintDeployToken(t, store, m, entry, "dev", true, "dev")
	response, err := m.Deploy(context.Background(), appwire.HostDeployParams{
		Name: entry.Name, Token: token.Value, OperationID: "op-1",
	})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	record := waitOperationState(t, store, response.ID, hostops.StateFailed)
	if record.Result == nil || record.Result.OK {
		t.Fatalf("failed record result = %+v, want a failure", record.Result)
	}

}

// TestEnsureTriggeredDeployIsADurableOperationNamingItsRecord pins §6's
// Ensure-triggered operation and §12's "Ensure busy names its operation": the
// hook persists the record with its fencing epoch under the held gate, the gate
// hold publishes the operation so a contender's refusal names the record id,
// and the finish records the outcome.
func TestEnsureTriggeredDeployIsADurableOperationNamingItsRecord(t *testing.T) {
	entry := deployTestHost()
	configPath := deployTestConfigPath(t, entry)
	m, store, registry := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{})
	live, ok := registry.Get(entry.Name)
	if !ok {
		t.Fatal("the registry carries no entry")
	}

	// The Ensure path holds the host's gate when it deploys.
	release, err := m.cfg.gate.TryAcquire(entry.Name, hostops.Holder{Kind: hostops.HolderManager, Activity: "attach"})
	if err != nil {
		t.Fatalf("TryAcquire: %v", err)
	}
	finish, err := m.EnsureDeploy(live)
	if err != nil {
		t.Fatalf("EnsureDeploy: %v", err)
	}
	records := store.Records()
	if len(records) != 1 {
		t.Fatalf("records = %d, want the one Ensure operation", len(records))
	}
	record := records[0]
	if record.State != hostops.StatePending || record.Kind != hostops.KindDeploy {
		t.Fatalf("Ensure record = %+v, want a pending deploy", record)
	}
	if !strings.HasPrefix(record.ClientOperationID, "ensure-") {
		t.Fatalf("client operation id = %q, want the server-minted ensure- form", record.ClientOperationID)
	}
	if len(record.FencingEpoch) == 0 {
		t.Fatal("the Ensure record carries no fencing epoch")
	}

	// A contender while the Ensure deploy is in flight is refused with the
	// operation class naming the record.
	_, err = m.cfg.gate.TryAcquire(entry.Name, hostops.Holder{Kind: hostops.HolderPlan})
	var busy *hostops.BusyError
	if !errors.As(err, &busy) || busy.Holder.Kind != hostops.HolderOperation || busy.Holder.OperationID != record.ID {
		t.Fatalf("contender busy = %+v (%v), want the Ensure operation %s", busy, err, record.ID)
	}

	finish(nil)
	done, _ := store.Record(record.ID)
	if done.State != hostops.StateComplete || done.Result == nil || !done.Result.OK {
		t.Fatalf("finished Ensure record = %+v, want complete", done)
	}
	// Once the step is over the holder goes back to the ladder's attach class:
	// a contender must not be told the finished operation is still running.
	_, err = m.cfg.gate.TryAcquire(entry.Name, hostops.Holder{Kind: hostops.HolderPlan})
	if !errors.As(err, &busy) {
		t.Fatalf("contender after the finish = %v, want a busy refusal", err)
	}
	if busy.Holder.Kind != hostops.HolderManager {
		t.Fatalf("holder after the finish = %+v, want the manager's attach class", busy.Holder)
	}
	release()
}

// TestEnsureRestartIsADurableOperationNamingItsRecord is the restart-only twin
// of the Ensure-deploy record test: the hook persists a restart record with its
// fencing epoch under the held gate before the leg's first remote command,
// publishes it as the gate holder, and hands back the finish that records the
// outcome.
func TestEnsureRestartIsADurableOperationNamingItsRecord(t *testing.T) {
	entry := deployTestHost()
	configPath := deployTestConfigPath(t, entry)
	m, store, registry := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{})
	live, ok := registry.Get(entry.Name)
	if !ok {
		t.Fatal("the registry carries no entry")
	}

	// The Ensure path holds the host's gate when it restarts.
	release, err := m.cfg.gate.TryAcquire(entry.Name, hostops.Holder{Kind: hostops.HolderManager, Activity: "attach"})
	if err != nil {
		t.Fatalf("TryAcquire: %v", err)
	}
	finish, err := m.EnsureRestart(live)
	if err != nil {
		t.Fatalf("EnsureRestart: %v", err)
	}
	records := store.Records()
	if len(records) != 1 {
		t.Fatalf("records = %d, want the one Ensure restart", len(records))
	}
	record := records[0]
	if record.State != hostops.StatePending || record.Kind != hostops.KindRestart {
		t.Fatalf("Ensure restart record = %+v, want a pending restart", record)
	}
	if !strings.HasPrefix(record.ClientOperationID, "ensure-") {
		t.Fatalf("client operation id = %q, want the server-minted ensure- form", record.ClientOperationID)
	}
	if len(record.FencingEpoch) == 0 {
		t.Fatal("the Ensure restart record carries no fencing epoch")
	}

	// A contender while the restart leg is in flight is refused with the
	// operation class naming the record.
	_, err = m.cfg.gate.TryAcquire(entry.Name, hostops.Holder{Kind: hostops.HolderPlan})
	var busy *hostops.BusyError
	if !errors.As(err, &busy) || busy.Holder.Kind != hostops.HolderOperation || busy.Holder.OperationID != record.ID {
		t.Fatalf("contender busy = %+v (%v), want the Ensure restart %s", busy, err, record.ID)
	}

	finish(nil)
	done, _ := store.Record(record.ID)
	if done.State != hostops.StateComplete || done.Result == nil || !done.Result.OK {
		t.Fatalf("finished Ensure restart record = %+v, want complete", done)
	}
	release()
}

// TestEnsureRestartRefusesWithoutAStore pins persisted-before-launch for the
// restart-only path too: with no operation store wired the attempt refuses
// rather than restarting unrecorded (§6's "a reconnect with no durable record
// performs no mutating SSH command").
func TestEnsureRestartRefusesWithoutAStore(t *testing.T) {
	entry := deployTestHost()
	entry.Generation = 1
	entry.IncarnationID = "inc-1"
	m := &hubHostManager{cfg: &hostManagerConfig{log: silentLogger()}}
	if _, err := m.EnsureRestart(entry); err == nil {
		t.Fatal("EnsureRestart without an operation store succeeded")
	}
}

// TestEnsureTriggeredDeployRefusesWithoutAStore pins persisted-before-launch:
// with no operation store wired the Ensure deploy refuses rather than running
// unrecorded.
func TestEnsureTriggeredDeployRefusesWithoutAStore(t *testing.T) {
	entry := deployTestHost()
	entry.Generation = 1
	entry.IncarnationID = "inc-1"
	m := &hubHostManager{cfg: &hostManagerConfig{log: silentLogger()}}
	if _, err := m.EnsureDeploy(entry); err == nil {
		t.Fatal("EnsureDeploy without an operation store succeeded")
	}
}

// TestHostDeployPostRefreshRefusesAVersionMismatch pins that the
// post-operation revision check reads the consumed token's own bindings: a refresh probe
// that reports a verifiable revision other than the deployed one is a recorded
// failure naming the revision that was wanted, never a clean success.
func TestHostDeployPostRefreshRefusesAVersionMismatch(t *testing.T) {
	entry := deployTestHost()
	configPath := deployTestConfigPath(t, entry)
	before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	after := before.Add(time.Minute)
	m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
		probe: restartProbeScript(t, "v0.9.0", "v9.9.9", before, after),
	})
	token := mintDeployToken(t, store, m, entry, "v0.9.0", true, "v1.2.3")
	response, err := m.Deploy(context.Background(), appwire.HostDeployParams{
		Name: entry.Name, Token: token.Value, OperationID: "op-1",
	})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	record := waitOperationState(t, store, response.ID, hostops.StateFailed)
	if record.Result == nil || !strings.Contains(record.Result.Message, `want the deploy build "v1.2.3"`) {
		t.Fatalf("failure message %q does not name the deployed revision the token bound", record.Result.Message)
	}
}

// TestHostDeploySkipsTheRestartWhenTheHostIsCurrent pins that the worker's
// restart decision comes from the consumed token's bindings: a host already
// healthy on the controller's revision is not restarted, and the refresh's
// process-start-time requirement does not apply to it.
func TestHostDeploySkipsTheRestartWhenTheHostIsCurrent(t *testing.T) {
	entry := deployTestHost()
	configPath := deployTestConfigPath(t, entry)
	same := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	counters := &deployCounters{}
	m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
		counters: counters,
		probe:    restartProbeScript(t, "v1.2.3", "v1.2.3", same, same),
	})
	token := mintDeployToken(t, store, m, entry, "v1.2.3", true, "v1.2.3")
	response, err := m.Deploy(context.Background(), appwire.HostDeployParams{
		Name: entry.Name, Token: token.Value, OperationID: "op-1",
	})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	waitOperationState(t, store, response.ID, hostops.StateComplete)
	if got := counters.restarts.Load(); got != 0 {
		t.Fatalf("restart calls = %d, want 0 for a host already on the controller's revision", got)
	}
}

// editingGate wraps the test hub's gate and runs edit at one hook — the
// acquisition or the promotion — so a test can land a hub.toml edit exactly in
// the window a check must catch.
type editingGate struct {
	inner hostops.Gate
	onTry func()
	onAs  func()
}

func (g *editingGate) TryAcquire(host string, holder hostops.Holder) (func(), error) {
	if g.onTry != nil {
		g.onTry()
	}
	return g.inner.TryAcquire(host, holder)
}

func (g *editingGate) HoldAs(host string, holder hostops.Holder) error {
	if g.onAs != nil {
		g.onAs()
	}
	return g.inner.HoldAs(host, holder)
}

// TestHostRestartRefusesFingerprintDriftUnderTheGate pins §6's restart arm of
// the post-acquisition re-read: an edit landing between restart's resolution
// and its gate is a typed stale-entry refusal with no record.
func TestHostRestartRefusesFingerprintDriftUnderTheGate(t *testing.T) {
	entry := deployTestHost()
	configPath := deployTestConfigPath(t, entry)
	m, store, registry := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{})
	live, ok := registry.Get(entry.Name)
	if !ok {
		t.Fatal("the registry carries no entry")
	}
	edited := live
	edited.SSH = "m4-elsewhere.example"
	m.cfg.gate = &editingGate{
		inner: m.cfg.gate,
		onTry: func() {
			if err := os.WriteFile(configPath, []byte(planTestHubTOML([]hostreg.Host{edited})), 0o600); err != nil {
				t.Errorf("rewrite hub.toml: %v", err)
			}
		},
	}
	_, err := m.Restart(context.Background(), appwire.HostRestartParams{
		Name: entry.Name, OperationID: "op-1", Generation: live.Generation, IncarnationID: live.IncarnationID,
	})
	info, data, _ := deployWireInfo(t, err)
	var binding string
	_ = json.Unmarshal(data["binding"], &binding)
	if info != appwire.ErrorStaleEntry || binding != "hub.toml-fingerprint" {
		t.Fatalf("under-gate drift refusal = (%q, %q), want (stale-entry, hub.toml-fingerprint)", info, binding)
	}
	if got := len(store.Records()); got != 0 {
		t.Fatalf("the drift refusal created records: %d", got)
	}
}

// TestHostRestartRefusesFingerprintDriftBeforeTheRestart pins §6's final
// restart check: an edit landing after the handler's checks but before the
// worker's pre-restart re-read aborts with no restart and a recorded
// stale-entry failure.
func TestHostRestartRefusesFingerprintDriftBeforeTheRestart(t *testing.T) {
	entry := deployTestHost()
	configPath := deployTestConfigPath(t, entry)
	counters := &deployCounters{}
	m, store, registry := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{counters: counters})
	live, ok := registry.Get(entry.Name)
	if !ok {
		t.Fatal("the registry carries no entry")
	}
	edited := live
	edited.SSH = "m4-elsewhere.example"
	m.cfg.gate = &editingGate{
		inner: m.cfg.gate,
		onAs: func() {
			if err := os.WriteFile(configPath, []byte(planTestHubTOML([]hostreg.Host{edited})), 0o600); err != nil {
				t.Errorf("rewrite hub.toml: %v", err)
			}
		},
	}
	response, err := m.Restart(context.Background(), appwire.HostRestartParams{
		Name: entry.Name, OperationID: "op-1", Generation: live.Generation, IncarnationID: live.IncarnationID,
	})
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}
	record := waitOperationState(t, store, response.ID, hostops.StateFailed)
	if record.Result == nil || record.Result.Diagnostic == nil {
		t.Fatalf("failure = %+v, want the stale-entry hub.toml-fingerprint classification", record.Result)
	}
	if diag := record.Result.Diagnostic; diag.Code != appwire.HostDiagnosticCodeStaleEntry ||
		!strings.Contains(diag.Detail, string(appwire.StaleEntryBindingHubTOMLFingerprint)) {
		t.Fatalf("failure = %+v, want the stale-entry fingerprint note", record.Result)
	}
	if got := counters.restarts.Load(); got != 0 {
		t.Fatalf("restart calls = %d, want 0: the drift must abort before the irreversible step", got)
	}
}

// TestEnsureTriggeredDeployRunsAfterATerminalRecord pins the High review
// finding: the Ensure path's create reads its pre-operation sequence under the
// held gate, so an operation that finished before the attempt (or a boot
// interrupted transition) never refuses every later Ensure-triggered deploy.
func TestEnsureTriggeredDeployRunsAfterATerminalRecord(t *testing.T) {
	entry := deployTestHost()
	configPath := deployTestConfigPath(t, entry)
	m, store, registry := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{})
	live, ok := registry.Get(entry.Name)
	if !ok {
		t.Fatal("the registry carries no entry")
	}
	// One terminal operation on the host, and a boot-pass interrupted record:
	// both advance the store's sequence past zero.
	done := createPairRecordForTest(t, store, live, hostops.KindDeploy, "op-old")
	if done.Sequence == 0 {
		t.Fatal("the fixture did not stamp a sequence")
	}
	if moved, err := store.InterruptInFlight(hostops.InterruptedNote); err != nil || moved != 0 {
		t.Fatalf("InterruptInFlight = (%d, %v), want (0, nil)", moved, err)
	}

	release, err := m.cfg.gate.TryAcquire(entry.Name, hostops.Holder{Kind: hostops.HolderManager, Activity: "attach"})
	if err != nil {
		t.Fatalf("TryAcquire: %v", err)
	}
	finish, err := m.EnsureDeploy(live)
	if err != nil {
		t.Fatalf("EnsureDeploy after a terminal record: %v", err)
	}
	finish(nil)
	release()
	records := store.Records()
	if len(records) != 2 {
		t.Fatalf("records = %d, want the old one plus a fresh Ensure record", len(records))
	}
	fresh, ok := store.Record(records[1].ID)
	if !ok || fresh.State != hostops.StateComplete || fresh.ClientOperationID == done.ClientOperationID {
		t.Fatalf("fresh Ensure record = %+v, want a new complete record", fresh)
	}
}

// createPairRecordForTest persists and completes one record for the live entry.
func createPairRecordForTest(t *testing.T, store *hostops.Store, entry hostreg.Host, kind hostops.Kind, clientID string) hostops.Record {
	t.Helper()
	outcome, err := store.Create(hostops.OperationCreateRequest{
		ClientOperationID: clientID, Host: entry.Name, Kind: kind,
		Pair:           hostops.OperationPair{Generation: entry.Generation, IncarnationID: entry.IncarnationID},
		BootID:         "test-boot",
		SequenceBefore: store.Sequence(),
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	done, err := store.Transition(outcome.Record.ID, hostops.StateComplete, func(r *hostops.Record) {
		r.Result = &hostops.Result{OK: true, Message: "done"}
	})
	if err != nil {
		t.Fatalf("Transition: %v", err)
	}
	return done
}

// TestHostRestartInWriteDedupClosesTheRace pins the Medium review finding: a
// concurrent call with the same operation ID that creates its record while this
// one waits for the gate is replayed by the write's own locked dedup check, so
// one operation ID never yields two records (and two restarts).
func TestHostRestartInWriteDedupClosesTheRace(t *testing.T) {
	entry := deployTestHost()
	configPath := deployTestConfigPath(t, entry)
	counters := &deployCounters{}
	m, store, registry := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{counters: counters})
	live, ok := registry.Get(entry.Name)
	if !ok {
		t.Fatal("the registry carries no entry")
	}
	var racer hostops.Record
	// The pre-gate lookup has already missed when the gate acquisition runs
	// this hook: it is exactly the window between lookup and write.
	m.cfg.gate = &editingGate{
		inner: m.cfg.gate,
		onTry: func() {
			racer = createPairRecordForTest(t, store, live, hostops.KindRestart, "op-1")
		},
	}
	response, err := m.Restart(context.Background(), appwire.HostRestartParams{
		Name: entry.Name, OperationID: "op-1", Generation: live.Generation, IncarnationID: live.IncarnationID,
	})
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}
	if racer.ID == "" {
		t.Fatal("the fixture never created the racing record")
	}
	if response.ID != racer.ID {
		t.Fatalf("response id = %s, want the racing record %s", response.ID, racer.ID)
	}
	if got := len(store.Records()); got != 1 {
		t.Fatalf("records = %d, want one: the same operation ID must not create a second record", got)
	}
	if got := counters.restarts.Load(); got != 0 {
		t.Fatalf("restart calls = %d, want 0: a replayed dedup hit launches no worker", got)
	}
}

// TestHostOperationWorkerFailsWithoutASeam pins the Low review finding: a hub
// with no deploy step wired records a failure instead of panicking the worker
// goroutine.
func TestHostOperationWorkerFailsWithoutASeam(t *testing.T) {
	entry := deployTestHost()
	configPath := deployTestConfigPath(t, entry)
	m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{probe: deployProbeScript(t)})
	m.cfg.deployHost = nil
	token := mintDeployToken(t, store, m, entry, "v0.9.0", true, "v1.2.3")
	response, err := m.Deploy(context.Background(), appwire.HostDeployParams{
		Name: entry.Name, Token: token.Value, OperationID: "op-1",
	})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	record := waitOperationState(t, store, response.ID, hostops.StateFailed)
	if record.Result == nil || record.Result.OK {
		t.Fatalf("failure = %+v, want the missing-seam refusal recorded", record.Result)
	}
}

type hubRPCScript struct {
	mu       sync.Mutex
	methods  []string
	respond  func(method string, params json.RawMessage) (any, error)
	drop     func(method string) bool
	lost     chan struct{}
	lostOnce sync.Once
}

func (s *hubRPCScript) closeLost() {
	if s.lost != nil {
		s.lostOnce.Do(func() { close(s.lost) })
	}
}

func (s *hubRPCScript) record(method string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.methods = append(s.methods, method)
}

func (s *hubRPCScript) called(method string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Contains(s.methods, method)
}

type scriptedFrame struct {
	msg       appwire.Message
	drop      bool
	dropAfter bool
}

type scriptedHubTransport struct {
	script    *hubRPCScript
	frames    chan scriptedFrame
	closed    chan struct{}
	closeOnce sync.Once
}

func (t *scriptedHubTransport) Send(_ context.Context, msg appwire.Message) error {
	if msg.Request == nil {
		return nil
	}
	req := *msg.Request
	t.script.record(req.Method)
	if t.script.drop != nil && t.script.drop(req.Method) {
		t.frames <- scriptedFrame{drop: true}
		return nil
	}
	resp, err := t.script.respond(req.Method, req.Params)
	if err != nil {
		wire, ok := errors.AsType[appwire.WireError](err)
		if !ok {
			wire = appwire.InternalError(err.Error())
		}
		t.frames <- scriptedFrame{msg: appwire.Message{Error: &appwire.ErrorResponse{ID: req.ID, Error: wire}}}
		return nil
	}
	dropAfter := false
	if r, ok := resp.(appwire.HubRestartResponse); ok {
		dropAfter = r.Restarting
	}
	t.frames <- scriptedFrame{
		msg:       appwire.Message{Response: &appwire.Response{ID: req.ID, Result: resp}},
		dropAfter: dropAfter,
	}
	return nil
}

func (t *scriptedHubTransport) Recv(ctx context.Context) (appwire.Message, error) {
	select {
	case frame := <-t.frames:
		if frame.drop {
			t.script.closeLost()
			return appwire.Message{}, io.EOF
		}
		if frame.dropAfter {
			go func() {
				time.Sleep(5 * time.Millisecond)
				t.script.closeLost()
			}()
		}
		return frame.msg, nil
	case <-t.closed:
		return appwire.Message{}, io.EOF
	case <-ctx.Done():
		return appwire.Message{}, ctx.Err()
	}
}

func (t *scriptedHubTransport) Close() error {
	t.closeOnce.Do(func() { close(t.closed) })
	return nil
}

func newScriptedHubClient(t *testing.T, script *hubRPCScript) *appwire.Client {
	t.Helper()
	transport := &scriptedHubTransport{
		script: script,
		frames: make(chan scriptedFrame, 8),
		closed: make(chan struct{}),
	}
	client := appwire.NewClient(transport)
	client.Start(context.Background())
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func operationDiagnosticCode(t *testing.T, record hostops.Record) string {
	t.Helper()
	if record.Result == nil || record.Result.Diagnostic == nil {
		t.Fatalf("record %s carries no diagnostic: %+v", record.ID, record.Result)
	}
	return record.Result.Diagnostic.Code
}

func TestHubAssistedPushRestartCompletesWithoutSSHProbes(t *testing.T) {
	entry := deployTestHost()
	configPath := deployTestConfigPath(t, entry)
	before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	after := before.Add(time.Minute)
	counters := &deployCounters{}
	script := &hubRPCScript{
		lost: make(chan struct{}),
		respond: func(string, json.RawMessage) (any, error) {
			return appwire.HubRestartResponse{Restarting: true, CurrentVersion: "v0.9.0", TargetVersion: "v1.2.3"}, nil
		},
	}
	client := newScriptedHubClient(t, script)
	m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
		probe:          restartProbeScript(t, "v0.9.0", "v1.2.3", before, after),
		clientAttached: func(string) (*appwire.Client, bool) { return client, true },
		counters:       counters,
	})
	var spec sshconn.DeployTargetSpec
	var marked, cleared, retained atomic.Int64
	m.cfg.deployHostWithSpec = func(_ context.Context, host hostreg.Host, facts sshconn.Preflight, _ bool, _ func() error, _ *sshconn.DeploymentJournal, got sshconn.DeployTargetSpec) (string, sshconn.Preflight, error) {
		spec = got
		afterFacts := facts
		afterFacts.Version = "v1.2.3"
		return deployTestTarget(t, host), afterFacts, nil
	}
	m.cfg.channelLost = func(string) (<-chan struct{}, bool) { return script.lost, true }
	m.cfg.restartHub = hubRestartWireRequest
	m.cfg.markInPlaceDispatched = func(string, hostops.Holder) error { marked.Add(1); return nil }
	m.cfg.clearPendingRestart = func(string, hostops.Holder) error { cleared.Add(1); return nil }
	m.cfg.retainStartupRecovery = func(hostreg.Host, hostops.Holder, string, func() error) error { retained.Add(1); return nil }

	token := mintDeployToken(t, store, m, entry, "v0.9.0", true, "v1.2.3")
	response, err := m.Deploy(context.Background(), appwire.HostDeployParams{
		Name: entry.Name, Token: token.Value, OperationID: "op-hub-restart",
	})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	record := waitOperationState(t, store, response.ID, hostops.StateComplete)
	if record.Result == nil || !record.Result.OK {
		t.Fatalf("completed record carries result %+v", record.Result)
	}
	if !spec.SkipOwnerProbe || spec.TargetPath != token.TargetPath || spec.ExpectedVersion != "v1.2.3" || spec.PredecessorStartedAt == nil || !spec.PredecessorStartedAt.Equal(before) {
		t.Fatalf("deploy spec = %+v, want confirmed target, version, SkipOwnerProbe=true, and predecessor start", spec)
	}
	if !script.called(appwire.MethodEvenerHubRestart) {
		t.Fatal("the worker did not call evener/hub/restart")
	}
	if marked.Load() != 1 || cleared.Load() != 1 || retained.Load() != 0 {
		t.Fatalf("lifecycle counters marked=%d cleared=%d retained=%d, want 1/1/0", marked.Load(), cleared.Load(), retained.Load())
	}
	if counters.restarts.Load() != 0 {
		t.Fatalf("SSH restart calls = %d, want 0", counters.restarts.Load())
	}
}

func TestHubAssistedRestartTransportDropAndUnsupportedAndNoStompAndRetain(t *testing.T) {
	t.Run("transport drop completes via in-place dispatch", func(t *testing.T) {
		entry := deployTestHost()
		configPath := deployTestConfigPath(t, entry)
		before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
		after := before.Add(time.Minute)
		script := &hubRPCScript{
			lost:    make(chan struct{}),
			drop:    func(method string) bool { return method == appwire.MethodEvenerHubRestart },
			respond: func(string, json.RawMessage) (any, error) { return nil, nil },
		}
		client := newScriptedHubClient(t, script)
		m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			probe:          restartProbeScript(t, "v0.9.0", "v1.2.3", before, after),
			clientAttached: func(string) (*appwire.Client, bool) { return client, true },
		})
		var marked, cleared atomic.Int64
		m.cfg.channelLost = func(string) (<-chan struct{}, bool) { return script.lost, true }
		m.cfg.restartHub = hubRestartWireRequest
		m.cfg.markInPlaceDispatched = func(string, hostops.Holder) error { marked.Add(1); return nil }
		m.cfg.clearPendingRestart = func(string, hostops.Holder) error { cleared.Add(1); return nil }
		token := mintDeployToken(t, store, m, entry, "v0.9.0", true, "v1.2.3")
		response, err := m.Deploy(context.Background(), appwire.HostDeployParams{
			Name: entry.Name, Token: token.Value, OperationID: "op-drop",
		})
		if err != nil {
			t.Fatalf("Deploy: %v", err)
		}
		waitOperationState(t, store, response.ID, hostops.StateComplete)
		if marked.Load() != 1 || cleared.Load() != 1 {
			t.Fatalf("marked=%d cleared=%d, want 1/1", marked.Load(), cleared.Load())
		}
	})

	t.Run("unsupported refusal falls back to SSH restart", func(t *testing.T) {
		entry := deployTestHost()
		configPath := deployTestConfigPath(t, entry)
		before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
		after := before.Add(time.Minute)
		script := &hubRPCScript{
			lost: make(chan struct{}),
			respond: func(string, json.RawMessage) (any, error) {
				return nil, appwire.InPlaceRestartUnsupported("not supported")
			},
		}
		client := newScriptedHubClient(t, script)
		counters := &deployCounters{}
		m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			probe:          restartProbeScript(t, "v0.9.0", "v1.2.3", before, after),
			clientAttached: func(string) (*appwire.Client, bool) { return client, true },
			counters:       counters,
		})
		m.cfg.channelLost = func(string) (<-chan struct{}, bool) { return script.lost, true }
		m.cfg.restartHub = hubRestartWireRequest
		token := mintDeployToken(t, store, m, entry, "v0.9.0", true, "v1.2.3")
		response, err := m.Deploy(context.Background(), appwire.HostDeployParams{
			Name: entry.Name, Token: token.Value, OperationID: "op-unsupported",
		})
		if err != nil {
			t.Fatalf("Deploy: %v", err)
		}
		waitOperationState(t, store, response.ID, hostops.StateComplete)
		if counters.restarts.Load() != 1 {
			t.Fatalf("SSH restarts = %d, want 1", counters.restarts.Load())
		}
	})

	t.Run("update-in-progress fails without SSH stomp", func(t *testing.T) {
		entry := deployTestHost()
		configPath := deployTestConfigPath(t, entry)
		script := &hubRPCScript{
			lost: make(chan struct{}),
			respond: func(string, json.RawMessage) (any, error) {
				return nil, appwire.UpdateInProgress("another update is running")
			},
		}
		client := newScriptedHubClient(t, script)
		counters := &deployCounters{}
		m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			clientAttached: func(string) (*appwire.Client, bool) { return client, true },
			counters:       counters,
		})
		m.cfg.channelLost = func(string) (<-chan struct{}, bool) { return script.lost, true }
		m.cfg.restartHub = hubRestartWireRequest
		token := mintDeployToken(t, store, m, entry, "v0.9.0", true, "v1.2.3")
		response, err := m.Deploy(context.Background(), appwire.HostDeployParams{
			Name: entry.Name, Token: token.Value, OperationID: "op-busy",
		})
		if err != nil {
			t.Fatalf("Deploy: %v", err)
		}
		record := waitOperationState(t, store, response.ID, hostops.StateFailed)
		if code := operationDiagnosticCode(t, record); code != appwire.HostDiagnosticCodeRestartFailed {
			t.Fatalf("diagnostic = %q, want %q", code, appwire.HostDiagnosticCodeRestartFailed)
		}
		if counters.restarts.Load() != 0 {
			t.Fatalf("SSH restarts = %d, want 0", counters.restarts.Load())
		}
	})

	t.Run("verification failure after channel drop retains startup recovery", func(t *testing.T) {
		entry := deployTestHost()
		configPath := deployTestConfigPath(t, entry)
		before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
		script := &hubRPCScript{
			lost: make(chan struct{}),
			respond: func(string, json.RawMessage) (any, error) {
				return appwire.HubRestartResponse{Restarting: true}, nil
			},
		}
		client := newScriptedHubClient(t, script)
		m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			probe: probeScript(t,
				hubcore.HostRuntimeProbe{Version: "v0.9.0", RunningHealthy: true, ProcessStartTime: &before, LaunchPath: entry.EvenerPath, RestartSupported: true},
				hubcore.HostRuntimeProbe{Version: "v1.2.3", RunningHealthy: true, ProcessStartTime: &before, LaunchPath: entry.EvenerPath, RestartSupported: true},
			),
			clientAttached: func(string) (*appwire.Client, bool) { return client, true },
		})
		var marked, cleared, retained atomic.Int64
		m.cfg.channelLost = func(string) (<-chan struct{}, bool) { return script.lost, true }
		m.cfg.restartHub = hubRestartWireRequest
		m.cfg.markInPlaceDispatched = func(string, hostops.Holder) error { marked.Add(1); return nil }
		m.cfg.clearPendingRestart = func(string, hostops.Holder) error { cleared.Add(1); return nil }
		m.cfg.retainStartupRecovery = func(hostreg.Host, hostops.Holder, string, func() error) error { retained.Add(1); return nil }
		token := mintDeployToken(t, store, m, entry, "v0.9.0", true, "v1.2.3")
		response, err := m.Deploy(context.Background(), appwire.HostDeployParams{
			Name: entry.Name, Token: token.Value, OperationID: "op-retain",
		})
		if err != nil {
			t.Fatalf("Deploy: %v", err)
		}
		waitOperationState(t, store, response.ID, hostops.StateFailed)
		if marked.Load() != 1 || cleared.Load() != 0 || retained.Load() != 1 {
			t.Fatalf("marked=%d cleared=%d retained=%d, want 1/0/1", marked.Load(), cleared.Load(), retained.Load())
		}
	})
}

func TestDeployRefusedWhenDeployDisabled(t *testing.T) {
	entry := deployTestHost()
	configPath := deployTestConfigPath(t, entry)
	counters := &deployCounters{}
	m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{counters: counters})
	m.cfg.deployDisabled = func() bool { return true }
	token := mintDeployToken(t, store, m, entry, "v0.9.0", true, "v1.2.3")
	response, err := m.Deploy(context.Background(), appwire.HostDeployParams{
		Name: entry.Name, Token: token.Value, OperationID: "op-disabled",
	})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	record := waitOperationState(t, store, response.ID, hostops.StateFailed)
	if code := operationDiagnosticCode(t, record); code != appwire.HostDiagnosticCodeDeployDisabled {
		t.Fatalf("diagnostic = %q, want %q", code, appwire.HostDiagnosticCodeDeployDisabled)
	}
	if counters.deploys.Load() != 0 {
		t.Fatalf("deploys = %d, want 0 under -no-deploy", counters.deploys.Load())
	}
}

func TestPlanAndDeployBindRunningLaunchPathWhenEvenerPathUnset(t *testing.T) {
	entry := deployTestHost()
	entry.EvenerPath = ""
	configPath := deployTestConfigPath(t, entry)
	before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
	after := before.Add(time.Minute)
	const observedLaunch = "/opt/evener/evener"
	script := &hubRPCScript{
		lost: make(chan struct{}),
		respond: func(method string, _ json.RawMessage) (any, error) {
			if method == appwire.MethodEvenerHubRestart {
				return appwire.HubRestartResponse{Restarting: true}, nil
			}
			return nil, appwire.MethodNotFound(method)
		},
	}
	client := newScriptedHubClient(t, script)
	var probes atomic.Int32
	var gotSpec sshconn.DeployTargetSpec
	m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
		probe: func(_ context.Context, _ hostreg.Host, _ *appwire.Client, _ appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error) {
			if probes.Add(1) <= 2 {
				return hubcore.HostRuntimeProbe{
					Version: "v0.9.0", RunningHealthy: true, ProcessStartTime: &before,
					LaunchPath: observedLaunch, RestartSupported: true,
				}, nil
			}
			return hubcore.HostRuntimeProbe{
				Version: buildinfo.Version(), RunningHealthy: true, ProcessStartTime: &after,
				LaunchPath: observedLaunch, RestartSupported: true,
			}, nil
		},
		clientAttached: func(string) (*appwire.Client, bool) { return client, true },
	})
	m.cfg.channelLost = func(string) (<-chan struct{}, bool) { return script.lost, true }
	m.cfg.restartHub = hubRestartWireRequest
	m.cfg.deployHostWithSpec = func(_ context.Context, _ hostreg.Host, facts sshconn.Preflight, _ bool, _ func() error, _ *sshconn.DeploymentJournal, spec sshconn.DeployTargetSpec) (string, sshconn.Preflight, error) {
		gotSpec = spec
		facts.Version = buildinfo.Version()
		return buildinfo.Version(), facts, nil
	}
	planned, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name})
	if err != nil || planned.HostPlanPlanned == nil {
		t.Fatalf("Plan = %+v/%v, want planned", planned, err)
	}
	if planned.Plan.TargetPath != observedLaunch {
		t.Fatalf("Plan TargetPath = %q, want %q", planned.Plan.TargetPath, observedLaunch)
	}
	response, err := m.Deploy(context.Background(), appwire.HostDeployParams{
		Name: entry.Name, Token: planned.Token, OperationID: "op-bind-launch-path",
	})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	waitOperationState(t, store, response.ID, hostops.StateComplete)
	if gotSpec.TargetPath != observedLaunch || !gotSpec.SkipOwnerProbe {
		t.Fatalf("deploy spec = %+v, want TargetPath=%q SkipOwnerProbe=true", gotSpec, observedLaunch)
	}

	t.Run("non-installable launch basename preserves SSH PATH discovery", func(t *testing.T) {
		entry := deployTestHost()
		entry.EvenerPath = ""
		configPath := deployTestConfigPath(t, entry)
		before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
		after := before.Add(time.Minute)
		const nonInstallableLaunch = "/opt/evener/current/evener-hub"
		var gotSpec sshconn.DeployTargetSpec
		var probes atomic.Int32
		counters := &deployCounters{}
		script := &hubRPCScript{
			lost: make(chan struct{}),
			respond: func(string, json.RawMessage) (any, error) {
				return appwire.HubRestartResponse{Restarting: true}, nil
			},
		}
		client := newScriptedHubClient(t, script)
		m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			probe: func(_ context.Context, _ hostreg.Host, _ *appwire.Client, _ appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error) {
				if probes.Add(1) <= 2 {
					return hubcore.HostRuntimeProbe{
						Version: "v0.9.0", RunningHealthy: true, ProcessStartTime: &before,
						LaunchPath: nonInstallableLaunch, RestartSupported: true,
					}, nil
				}
				return hubcore.HostRuntimeProbe{
					Version: buildinfo.Version(), RunningHealthy: true, ProcessStartTime: &after,
					LaunchPath: nonInstallableLaunch, RestartSupported: true,
				}, nil
			},
			clientAttached: func(string) (*appwire.Client, bool) { return client, true },
			counters:       counters,
		})
		m.cfg.channelLost = func(string) (<-chan struct{}, bool) { return script.lost, true }
		m.cfg.restartHub = hubRestartWireRequest
		m.cfg.deployHostWithSpec = func(_ context.Context, _ hostreg.Host, facts sshconn.Preflight, _ bool, _ func() error, _ *sshconn.DeploymentJournal, spec sshconn.DeployTargetSpec) (string, sshconn.Preflight, error) {
			gotSpec = spec
			facts.Version = buildinfo.Version()
			return "/usr/local/bin/evener", facts, nil
		}
		planned, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name})
		if err != nil || planned.HostPlanPlanned == nil {
			t.Fatalf("Plan = %+v/%v, want planned", planned, err)
		}
		if planned.Plan.TargetPath == nonInstallableLaunch {
			t.Fatalf("Plan accepted non-installable basename %q as TargetPath", nonInstallableLaunch)
		}
		response, err := m.Deploy(context.Background(), appwire.HostDeployParams{
			Name: entry.Name, Token: planned.Token, OperationID: "op-noninstallable-launch-path",
		})
		if err != nil {
			t.Fatalf("Deploy: %v", err)
		}
		waitOperationState(t, store, response.ID, hostops.StateComplete)
		if gotSpec.TargetPath != "" || gotSpec.SkipOwnerProbe {
			t.Fatalf("deploy spec = (TargetPath=%q, SkipOwnerProbe=%t), want empty TargetPath and SkipOwnerProbe=false so SSH PATH lookup and ownership checks run", gotSpec.TargetPath, gotSpec.SkipOwnerProbe)
		}
		if script.called(appwire.MethodEvenerHubRestart) || counters.restarts.Load() != 1 {
			t.Fatalf("hub/restart called=%t sshRestarts=%d, want false and 1 (no in-place restart without a positively matched deploy target)", script.called(appwire.MethodEvenerHubRestart), counters.restarts.Load())
		}
	})

	t.Run("cross-platform installer fallback keeps implicit SSH target instead of binding share/evener/bin launch path", func(t *testing.T) {
		origChannel, origTag := buildinfo.Channel, buildinfo.ReleaseTag
		t.Cleanup(func() { buildinfo.Channel, buildinfo.ReleaseTag = origChannel, origTag })
		buildinfo.Channel, buildinfo.ReleaseTag = "release", "v1.0.0"

		entry := deployTestHost()
		entry.EvenerPath = ""
		configPath := deployTestConfigPath(t, entry)
		before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
		after := before.Add(time.Minute)
		const managedShareLaunch = "/home/ops/.local/share/evener/bin/evener"
		var gotSpec sshconn.DeployTargetSpec
		var probes atomic.Int32
		m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			probe: func(_ context.Context, _ hostreg.Host, _ *appwire.Client, _ appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error) {
				if probes.Add(1) <= 2 {
					return hubcore.HostRuntimeProbe{
						Version: "v0.9.0", RunningHealthy: true, ProcessStartTime: &before,
						LaunchPath: managedShareLaunch, RestartSupported: true,
					}, nil
				}
				return hubcore.HostRuntimeProbe{
					Version: buildinfo.Version(), RunningHealthy: true, ProcessStartTime: &after,
					LaunchPath: managedShareLaunch, RestartSupported: true,
				}, nil
			},
			clientAttached: func(string) (*appwire.Client, bool) { return &appwire.Client{}, true },
		})
		m.cfg.willPush = func(sshconn.Preflight) bool { return false }
		m.cfg.deployHostWithSpec = func(_ context.Context, _ hostreg.Host, facts sshconn.Preflight, _ bool, _ func() error, _ *sshconn.DeploymentJournal, spec sshconn.DeployTargetSpec) (string, sshconn.Preflight, error) {
			gotSpec = spec
			facts.Version = buildinfo.Version()
			return "/home/ops/.local/bin/evener", facts, nil
		}
		planned, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name})
		if err != nil || planned.HostPlanPlanned == nil {
			t.Fatalf("Plan = %+v/%v, want planned", planned, err)
		}
		if planned.Plan.TargetPath == managedShareLaunch {
			t.Fatalf("installer fallback Plan bound managed share launch path %q instead of standard installer target", managedShareLaunch)
		}
		response, err := m.Deploy(context.Background(), appwire.HostDeployParams{
			Name: entry.Name, Token: planned.Token, OperationID: "op-installer-implicit-target",
		})
		if err != nil {
			t.Fatalf("Deploy: %v", err)
		}
		waitOperationState(t, store, response.ID, hostops.StateComplete)
		if gotSpec.TargetPath != "" || gotSpec.SkipOwnerProbe {
			t.Fatalf("installer fallback deploy spec = (TargetPath=%q, SkipOwnerProbe=%t), want empty TargetPath and SkipOwnerProbe=false", gotSpec.TargetPath, gotSpec.SkipOwnerProbe)
		}
	})
}

func TestDeployPushKeepsOwnerProbeWhenTargetDiffersOrLaunchPathOmitted(t *testing.T) {
	for i, tc := range []struct {
		name               string
		configuredPath     string
		launchPath         string
		resolvedLaunchPath string
		pinned             bool
		missingTarget      bool
		creatableTarget    string
		canonicalTarget    string
		canonicalLaunch    string
		installerFallback  bool
		remoteInstaller    bool
		wantSkipOwnerProbe bool
		wantMismatchFail   bool
	}{
		{
			name:               "distinct configured installation preserves pre-write owner probe",
			configuredPath:     "/srv/other/evener",
			launchPath:         "/opt/evener/bin/evener",
			resolvedLaunchPath: "/opt/evener/bin/evener",
			canonicalTarget:    "/srv/other/evener",
			wantSkipOwnerProbe: false,
		},
		{
			name:               "unset evener_path with omitted launch path preserves pre-write owner probe",
			configuredPath:     "",
			launchPath:         "",
			resolvedLaunchPath: "",
			wantSkipOwnerProbe: false,
		},
		{
			name:               "symlink alias to same file keeps fast owner-probe skip",
			configuredPath:     "/usr/local/bin/evener",
			launchPath:         "/Users/jesse/.local/bin/evener",
			resolvedLaunchPath: "/Users/jesse/.local/share/evener/bin/evener",
			canonicalTarget:    "/Users/jesse/.local/share/evener/bin/evener",
			canonicalLaunch:    "/Users/jesse/.local/share/evener/bin/evener",
			wantSkipOwnerProbe: true,
		},
		{
			name:               "repointed launch symlink to different installation preserves owner probe and SSH restart",
			configuredPath:     "/opt/install-a/bin/evener",
			launchPath:         "/opt/alias/bin/evener",
			resolvedLaunchPath: "/opt/install-a/share/evener/bin/evener",
			canonicalTarget:    "/opt/install-a/share/evener/bin/evener",
			canonicalLaunch:    "/opt/install-b/share/evener/bin/evener",
			wantSkipOwnerProbe: false,
		},
		{
			name:               "repointed configured symlink while confirmation dialog is open fails before deploy write with evener-path-mismatch",
			configuredPath:     "/opt/alias/bin/evener",
			launchPath:         "/opt/alias/bin/evener",
			resolvedLaunchPath: "/opt/install-a/share/evener/bin/evener",
			pinned:             true,
			canonicalTarget:    "/opt/install-b/share/evener/bin/evener",
			canonicalLaunch:    "/opt/install-b/share/evener/bin/evener",
			wantMismatchFail:   true,
		},
		{
			name:               "atomic replacement at same backing path keeps fast owner-probe skip",
			configuredPath:     "/Users/jesse/.local/bin/evener",
			launchPath:         "/Users/jesse/.local/bin/evener",
			resolvedLaunchPath: "/Users/jesse/.local/share/evener/bin/evener",
			canonicalTarget:    "/Users/jesse/.local/share/evener/bin/evener",
			canonicalLaunch:    "/Users/jesse/.local/share/evener/bin/evener",
			wantSkipOwnerProbe: true,
		},
		{
			name:               "deleted standalone binary with creatable parent directory keeps fast owner-probe skip on pinned hub",
			configuredPath:     "/opt/standalone/evener",
			launchPath:         "/opt/standalone/evener",
			resolvedLaunchPath: "/opt/standalone/evener",
			pinned:             true,
			missingTarget:      true,
			creatableTarget:    "/opt/standalone/evener",
			wantSkipOwnerProbe: true,
		},
		{
			name:               "remote-installer deploy to deleted standalone binary with creatable parent directory keeps fast owner-probe skip on pinned hub",
			configuredPath:     "/opt/standalone/evener",
			launchPath:         "/opt/standalone/evener",
			resolvedLaunchPath: "/opt/standalone/evener",
			pinned:             true,
			missingTarget:      true,
			creatableTarget:    "/opt/standalone/evener",
			installerFallback:  true,
			remoteInstaller:    true,
			wantSkipOwnerProbe: true,
		},
		{
			name:               "unpinned peer deleted standalone binary with creatable parent directory keeps fast owner-probe skip",
			configuredPath:     "/opt/standalone/evener",
			launchPath:         "/opt/standalone/evener",
			resolvedLaunchPath: "",
			pinned:             false,
			missingTarget:      true,
			creatableTarget:    "/opt/standalone/evener",
			wantSkipOwnerProbe: true,
		},
		{
			name:               "unpinned peer remote-installer deleted standalone binary keeps fast owner-probe skip",
			configuredPath:     "/opt/standalone/evener",
			launchPath:         "/opt/standalone/evener",
			resolvedLaunchPath: "",
			pinned:             false,
			missingTarget:      true,
			creatableTarget:    "/opt/standalone/evener",
			installerFallback:  true,
			remoteInstaller:    true,
			wantSkipOwnerProbe: true,
		},
		{
			name:               "unpinned peer dangling configured symlink preserves owner probe",
			configuredPath:     "/opt/standalone/evener",
			launchPath:         "/opt/standalone/evener",
			resolvedLaunchPath: "",
			pinned:             false,
			missingTarget:      true,
			creatableTarget:    "",
			wantSkipOwnerProbe: false,
		},
		{
			name:               "dangling configured symlink preserves owner probe even on pinned hub",
			configuredPath:     "/opt/standalone/evener",
			launchPath:         "/opt/standalone/evener",
			resolvedLaunchPath: "/opt/standalone/evener",
			pinned:             true,
			missingTarget:      true,
			creatableTarget:    "",
			wantSkipOwnerProbe: false,
		},
		{
			name:               "cross-platform installer fallback on symlink alias preserves owner probe and SSH restart",
			configuredPath:     "/usr/local/bin/evener",
			launchPath:         "/Users/jesse/.local/bin/evener",
			resolvedLaunchPath: "/Users/jesse/.local/share/evener/bin/evener",
			canonicalTarget:    "/Users/jesse/.local/share/evener/bin/evener",
			canonicalLaunch:    "/Users/jesse/.local/share/evener/bin/evener",
			installerFallback:  true,
			wantSkipOwnerProbe: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := deployTestHost()
			entry.EvenerPath = tc.configuredPath
			configPath := deployTestConfigPath(t, entry)
			before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
			after := before.Add(time.Minute)
			script := &hubRPCScript{
				lost: make(chan struct{}),
				respond: func(string, json.RawMessage) (any, error) {
					return appwire.HubRestartResponse{Restarting: true}, nil
				},
			}
			client := newScriptedHubClient(t, script)
			var gotSpec sshconn.DeployTargetSpec
			m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
				restartVersion: buildinfo.Version(),
				probe: probeScript(t,
					hubcore.HostRuntimeProbe{Version: "v0.9.0", RunningHealthy: true, ProcessStartTime: &before, LaunchPath: tc.launchPath, ResolvedLaunchPath: tc.resolvedLaunchPath, ResolvedLaunchPathPinned: tc.pinned, RestartSupported: true},
					hubcore.HostRuntimeProbe{Version: buildinfo.Version(), RunningHealthy: true, ProcessStartTime: &after, LaunchPath: tc.launchPath, ResolvedLaunchPath: tc.resolvedLaunchPath, ResolvedLaunchPathPinned: tc.pinned, RestartSupported: true},
				),
				clientAttached: func(string) (*appwire.Client, bool) { return client, true },
			})
			m.cfg.channelLost = func(string) (<-chan struct{}, bool) { return script.lost, true }
			m.cfg.restartHub = hubRestartWireRequest
			if tc.installerFallback {
				m.cfg.willPush = func(sshconn.Preflight) bool { return false }
			}
			m.cfg.resolveRemotePath = func(_ context.Context, _ hostreg.Host, p string) (string, error) {
				if tc.missingTarget {
					return "", sshconn.ErrRemotePathMissing
				}
				if tc.canonicalTarget != "" && p == tc.configuredPath {
					return tc.canonicalTarget, nil
				}
				if tc.canonicalLaunch != "" && p == tc.launchPath {
					return tc.canonicalLaunch, nil
				}
				return p, nil
			}
			m.cfg.resolveCreateTarget = func(_ context.Context, _ hostreg.Host, _ string) (string, error) {
				if tc.creatableTarget != "" {
					return tc.creatableTarget, nil
				}
				return "", sshconn.ErrDeploy
			}
			deployCalled := false
			m.cfg.deployHostWithSpec = func(_ context.Context, _ hostreg.Host, facts sshconn.Preflight, _ bool, _ func() error, _ *sshconn.DeploymentJournal, spec sshconn.DeployTargetSpec) (string, sshconn.Preflight, error) {
				deployCalled = true
				gotSpec = spec
				facts.Version = buildinfo.Version()
				return buildinfo.Version(), facts, nil
			}
			var tokenValue string
			if tc.remoteInstaller {
				origChannel := buildinfo.Channel
				t.Cleanup(func() { buildinfo.Channel = origChannel })
				buildinfo.Channel = "snapshot"
				m.cfg.checkChannelTip = func(context.Context, string) (string, error) { return buildinfo.Version(), nil }
				planRes, planErr := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name})
				if planErr != nil || planRes.HostPlanPlanned == nil {
					t.Fatalf("Plan(remote-installer) = (%+v, %v), want planned", planRes, planErr)
				}
				tokenValue = planRes.Token
				m.cfg.planProbe = probeScript(t,
					hubcore.HostRuntimeProbe{Version: "v0.9.0", RunningHealthy: true, ProcessStartTime: &before, LaunchPath: tc.launchPath, ResolvedLaunchPath: tc.resolvedLaunchPath, ResolvedLaunchPathPinned: tc.pinned, RestartSupported: true},
					hubcore.HostRuntimeProbe{Version: buildinfo.Version(), RunningHealthy: true, ProcessStartTime: &after, LaunchPath: tc.launchPath, ResolvedLaunchPath: tc.resolvedLaunchPath, ResolvedLaunchPathPinned: tc.pinned, RestartSupported: true},
				)
			} else {
				token := mintDeployToken(t, store, m, entry, "v0.9.0", true, buildinfo.Version())
				tokenValue = token.Value
			}
			response, err := m.Deploy(context.Background(), appwire.HostDeployParams{
				Name: entry.Name, Token: tokenValue, OperationID: fmt.Sprintf("op-owner-probe-%d", i),
			})
			if err != nil {
				t.Fatalf("Deploy: %v", err)
			}
			if tc.wantMismatchFail {
				rec := waitOperationState(t, store, response.ID, hostops.StateFailed)
				if deployCalled {
					t.Fatal("deployHostWithSpec was called after a confirmed configured symlink redirect")
				}
				if rec.Result == nil || rec.Result.Diagnostic == nil ||
					rec.Result.Diagnostic.Code != appwire.HostDiagnosticCodeEvenerPathMismatch ||
					rec.Result.Diagnostic.Heal == nil || rec.Result.Diagnostic.Heal.Kind != appwire.HostHealKindEditHost {
					t.Fatalf("Deploy diagnostic = %+v, want evener-path-mismatch + edit-host", rec.Result)
				}
				return
			}
			waitOperationState(t, store, response.ID, hostops.StateComplete)
			if gotSpec.SkipOwnerProbe != tc.wantSkipOwnerProbe {
				t.Fatalf("SkipOwnerProbe = %v, want %v", gotSpec.SkipOwnerProbe, tc.wantSkipOwnerProbe)
			}
		})
	}
}

func TestStandaloneRestartHubAssistedPendingUpdateAndProtocolGuard(t *testing.T) {
	t.Run("accepts pending on-disk update via response or transport drop", func(t *testing.T) {
		for _, dropPipe := range []bool{false, true} {
			entry := deployTestHost()
			configPath := deployTestConfigPath(t, entry)
			before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
			after := before.Add(time.Minute)
			script := &hubRPCScript{
				lost: make(chan struct{}),
				drop: func(string) bool { return dropPipe },
				respond: func(string, json.RawMessage) (any, error) {
					return appwire.HubRestartResponse{Restarting: true, TargetVersion: "v1.2.3"}, nil
				},
			}
			client := newScriptedHubClient(t, script)
			counters := &deployCounters{}
			m, store, registry := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
				facts: func(_ context.Context, host hostreg.Host) (hubcore.HostPlanFacts, error) {
					f := deployTestFacts(host)
					f.Version = "v1.2.3"
					return hostPlanFactsFromPreflight(host, f, after), nil
				},
				probe:          restartProbeScript(t, "v0.9.0", "v1.2.3", before, after),
				clientAttached: func(string) (*appwire.Client, bool) { return client, true },
				counters:       counters,
			})
			m.cfg.channelLost = func(string) (<-chan struct{}, bool) { return script.lost, true }
			m.cfg.restartHub = hubRestartWireRequest
			live, _ := registry.Get(entry.Name)
			response, err := m.Restart(context.Background(), appwire.HostRestartParams{
				Name: entry.Name, OperationID: fmt.Sprintf("op-disk-%t", dropPipe), Generation: live.Generation, IncarnationID: live.IncarnationID,
			})
			if err != nil {
				t.Fatalf("Restart: %v", err)
			}
			waitOperationState(t, store, response.ID, hostops.StateComplete)
			if counters.restarts.Load() != 0 {
				t.Fatalf("SSH restarts = %d, want 0", counters.restarts.Load())
			}
		}
	})

	t.Run("checks probe launch path protocol when evener_path is omitted and refuses newer protocol", func(t *testing.T) {
		entry := deployTestHost()
		entry.EvenerPath = ""
		configPath := deployTestConfigPath(t, entry)
		before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
		after := before.Add(time.Minute)
		const recordedLaunch = "/opt/custom/bin/evener"
		script := &hubRPCScript{
			lost: make(chan struct{}),
			respond: func(string, json.RawMessage) (any, error) {
				return appwire.HubRestartResponse{Restarting: true}, nil
			},
		}
		client := newScriptedHubClient(t, script)
		m, store, registry := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			probe: probeScript(t,
				hubcore.HostRuntimeProbe{Version: "v1.0.0", RunningHealthy: true, ProcessStartTime: &before, LaunchPath: recordedLaunch, RestartSupported: true},
				hubcore.HostRuntimeProbe{Version: "v2.0.0", RunningHealthy: true, ProcessStartTime: &after, LaunchPath: recordedLaunch, RestartSupported: true},
			),
			clientAttached: func(string) (*appwire.Client, bool) { return client, true },
		})
		m.cfg.channelLost = func(string) (<-chan struct{}, bool) { return script.lost, true }
		m.cfg.restartHub = hubRestartWireRequest
		var checkedPath string
		m.cfg.checkInstalledProtocol = func(_ context.Context, host hostreg.Host, _ sshconn.Preflight) (string, error) {
			checkedPath = host.EvenerPath
			return "", fmt.Errorf("%w: %s speaks newer protocol", sshconn.ErrHostProtocolNewer, host.EvenerPath)
		}
		live, _ := registry.Get(entry.Name)
		response, err := m.Restart(context.Background(), appwire.HostRestartParams{
			Name: entry.Name, OperationID: "op-newer-proto", Generation: live.Generation, IncarnationID: live.IncarnationID,
		})
		if err != nil {
			t.Fatalf("Restart: %v", err)
		}
		record := waitOperationState(t, store, response.ID, hostops.StateFailed)
		if checkedPath != recordedLaunch {
			t.Fatalf("checkedPath = %q, want %q", checkedPath, recordedLaunch)
		}
		if code := operationDiagnosticCode(t, record); code != appwire.HostDiagnosticCodeProtocolNewer {
			t.Fatalf("diagnostic = %q, want %q", code, appwire.HostDiagnosticCodeProtocolNewer)
		}
		if script.called(appwire.MethodEvenerHubRestart) {
			t.Fatal("evener/hub/restart dispatched despite newer staged protocol")
		}
	})

	t.Run("falls back to SSH restart when live probe omits launch path or restartSupported is false", func(t *testing.T) {
		entry := deployTestHost()
		entry.EvenerPath = ""
		configPath := deployTestConfigPath(t, entry)
		before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
		after := before.Add(time.Minute)
		script := &hubRPCScript{
			lost: make(chan struct{}),
			respond: func(string, json.RawMessage) (any, error) {
				return appwire.HubRestartResponse{Restarting: true}, nil
			},
		}
		client := newScriptedHubClient(t, script)
		counters := &deployCounters{}
		m, store, registry := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			restartVersion: "v1.0.0",
			probe: probeScript(t,
				hubcore.HostRuntimeProbe{Version: "v1.0.0", RunningHealthy: true, ProcessStartTime: &before},
				hubcore.HostRuntimeProbe{Version: "v1.0.0", RunningHealthy: true, ProcessStartTime: &after},
			),
			clientAttached: func(string) (*appwire.Client, bool) { return client, true },
			counters:       counters,
		})
		m.cfg.channelLost = func(string) (<-chan struct{}, bool) { return script.lost, true }
		m.cfg.restartHub = hubRestartWireRequest
		live, _ := registry.Get(entry.Name)
		response, err := m.Restart(context.Background(), appwire.HostRestartParams{
			Name: entry.Name, OperationID: "op-no-launch", Generation: live.Generation, IncarnationID: live.IncarnationID,
		})
		if err != nil {
			t.Fatalf("Restart: %v", err)
		}
		waitOperationState(t, store, response.ID, hostops.StateComplete)
		if script.called(appwire.MethodEvenerHubRestart) {
			t.Fatal("evener/hub/restart ran when live probe omitted launch path")
		}
		if counters.restarts.Load() != 1 {
			t.Fatalf("SSH restarts = %d, want 1", counters.restarts.Load())
		}
	})
	t.Run("verification failure after channel drop retains startup recovery with captured version", func(t *testing.T) {
		entry := deployTestHost()
		configPath := deployTestConfigPath(t, entry)
		before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
		script := &hubRPCScript{
			lost: make(chan struct{}),
			respond: func(string, json.RawMessage) (any, error) {
				return appwire.HubRestartResponse{Restarting: true, CurrentVersion: "v1.0.0", TargetVersion: "v2.0.0"}, nil
			},
		}
		client := newScriptedHubClient(t, script)
		m, store, registry := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			probe: probeScript(t,
				hubcore.HostRuntimeProbe{Version: "v1.0.0", RunningHealthy: true, ProcessStartTime: &before, LaunchPath: entry.EvenerPath, RestartSupported: true},
				hubcore.HostRuntimeProbe{Version: "v1.0.0", RunningHealthy: true, ProcessStartTime: &before, LaunchPath: entry.EvenerPath, RestartSupported: true},
			),
			clientAttached: func(string) (*appwire.Client, bool) { return client, true },
		})
		var retainedVersion string
		var retainedHasValidator bool
		m.cfg.channelLost = func(string) (<-chan struct{}, bool) { return script.lost, true }
		m.cfg.restartHub = hubRestartWireRequest
		m.cfg.checkInstalledProtocol = func(_ context.Context, _ hostreg.Host, _ sshconn.Preflight) (string, error) {
			return "v2.0.0", nil
		}
		m.cfg.retainStartupRecovery = func(_ hostreg.Host, _ hostops.Holder, expectedVersion string, validate func() error) error {
			retainedVersion = expectedVersion
			retainedHasValidator = validate != nil
			return nil
		}
		live, _ := registry.Get(entry.Name)
		response, err := m.Restart(context.Background(), appwire.HostRestartParams{
			Name: entry.Name, OperationID: "op-standalone-retain", Generation: live.Generation, IncarnationID: live.IncarnationID,
		})
		if err != nil {
			t.Fatalf("Restart: %v", err)
		}
		waitOperationState(t, store, response.ID, hostops.StateFailed)
		if retainedVersion != "v2.0.0" || !retainedHasValidator {
			t.Fatalf("retainStartupRecovery got version=%q hasValidator=%v, want \"v2.0.0\" and true", retainedVersion, retainedHasValidator)
		}
	})

	t.Run("malformed remote hub.toml refuses before dispatching in-place restart and keeps hub attached", func(t *testing.T) {
		entry := deployTestHost()
		configPath := deployTestConfigPath(t, entry)
		before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
		script := &hubRPCScript{
			lost: make(chan struct{}),
			respond: func(string, json.RawMessage) (any, error) {
				return appwire.HubRestartResponse{Restarting: true}, nil
			},
		}
		client := newScriptedHubClient(t, script)
		counters := &deployCounters{}
		m, store, registry := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			probe: probeScript(t,
				hubcore.HostRuntimeProbe{Version: "v1.0.0", RunningHealthy: true, ProcessStartTime: &before, LaunchPath: entry.EvenerPath, RestartSupported: true},
			),
			clientAttached: func(string) (*appwire.Client, bool) { return client, true },
			counters:       counters,
		})
		m.cfg.channelLost = func(string) (<-chan struct{}, bool) { return script.lost, true }
		m.cfg.restartHub = hubRestartWireRequest
		var validatedHost hostreg.Host
		m.cfg.validateEndpointConfig = func(_ context.Context, host hostreg.Host, _ sshconn.Preflight) error {
			validatedHost = host
			return fmt.Errorf("%w: host %q endpoint inspection: toml: line 1: malformed config", sshconn.ErrSSHStart, host.Name)
		}
		live, _ := registry.Get(entry.Name)
		response, err := m.Restart(context.Background(), appwire.HostRestartParams{
			Name: entry.Name, OperationID: "op-bad-toml", Generation: live.Generation, IncarnationID: live.IncarnationID,
		})
		if err != nil {
			t.Fatalf("Restart: %v", err)
		}
		record := waitOperationState(t, store, response.ID, hostops.StateFailed)
		if validatedHost.EvenerPath != entry.EvenerPath {
			t.Fatalf("validatedHost.EvenerPath = %q, want %q", validatedHost.EvenerPath, entry.EvenerPath)
		}
		if script.called(appwire.MethodEvenerHubRestart) || counters.restarts.Load() != 0 {
			t.Fatalf("hub/restart called=%t sshRestarts=%d, want false and 0 on malformed remote hub.toml", script.called(appwire.MethodEvenerHubRestart), counters.restarts.Load())
		}
		if record.Result == nil || record.Result.OK {
			t.Fatalf("record.Result = %+v, want failed result reporting config parse error", record.Result)
		}
	})

	t.Run("remote restart-config-invalid refusal fails without SSH fallback and keeps hub attached", func(t *testing.T) {
		entry := deployTestHost()
		configPath := deployTestConfigPath(t, entry)
		before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
		script := &hubRPCScript{
			lost: make(chan struct{}),
			respond: func(string, json.RawMessage) (any, error) {
				return nil, appwire.RestartConfigInvalid("restart config validation: toml syntax error")
			},
		}
		client := newScriptedHubClient(t, script)
		counters := &deployCounters{}
		m, store, registry := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			probe: probeScript(t,
				hubcore.HostRuntimeProbe{Version: "v1.0.0", RunningHealthy: true, ProcessStartTime: &before, LaunchPath: entry.EvenerPath, RestartSupported: true},
			),
			clientAttached: func(string) (*appwire.Client, bool) { return client, true },
			counters:       counters,
		})
		m.cfg.channelLost = func(string) (<-chan struct{}, bool) { return script.lost, true }
		m.cfg.restartHub = hubRestartWireRequest
		live, _ := registry.Get(entry.Name)
		response, err := m.Restart(context.Background(), appwire.HostRestartParams{
			Name: entry.Name, OperationID: "op-remote-bad-symlink", Generation: live.Generation, IncarnationID: live.IncarnationID,
		})
		if err != nil {
			t.Fatalf("Restart: %v", err)
		}
		record := waitOperationState(t, store, response.ID, hostops.StateFailed)
		if !script.called(appwire.MethodEvenerHubRestart) || counters.restarts.Load() != 0 {
			t.Fatalf("hub/restart called=%t sshRestarts=%d, want true and 0 on remote restart-config-invalid", script.called(appwire.MethodEvenerHubRestart), counters.restarts.Load())
		}
		if record.Result == nil || record.Result.OK {
			t.Fatalf("record.Result = %+v, want failed result reporting remote config validation refusal", record.Result)
		}
	})

	t.Run("service-managed host routes standalone restart through supervisor-aware SSH path", func(t *testing.T) {
		entry := deployTestHost()
		configPath := deployTestConfigPath(t, entry)
		before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
		after := before.Add(time.Minute)
		script := &hubRPCScript{
			lost: make(chan struct{}),
			respond: func(string, json.RawMessage) (any, error) {
				return appwire.HubRestartResponse{Restarting: true}, nil
			},
		}
		client := newScriptedHubClient(t, script)
		counters := &deployCounters{}
		m, store, registry := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			restartVersion: "v1.0.0",
			probe: probeScript(t,
				hubcore.HostRuntimeProbe{Version: "v1.0.0", RunningHealthy: true, ProcessStartTime: &before, LaunchPath: entry.EvenerPath, RestartSupported: true},
				hubcore.HostRuntimeProbe{Version: "v1.0.0", RunningHealthy: true, ProcessStartTime: &after, LaunchPath: entry.EvenerPath, RestartSupported: true},
			),
			clientAttached: func(string) (*appwire.Client, bool) { return client, true },
			counters:       counters,
		})
		m.cfg.channelLost = func(string) (<-chan struct{}, bool) { return script.lost, true }
		m.cfg.restartHub = hubRestartWireRequest
		m.cfg.isServiceManaged = func(_ context.Context, _ hostreg.Host, _ sshconn.Preflight) (bool, error) {
			return true, nil
		}
		live, _ := registry.Get(entry.Name)
		response, err := m.Restart(context.Background(), appwire.HostRestartParams{
			Name: entry.Name, OperationID: "op-service-managed", Generation: live.Generation, IncarnationID: live.IncarnationID,
		})
		if err != nil {
			t.Fatalf("Restart: %v", err)
		}
		waitOperationState(t, store, response.ID, hostops.StateComplete)
		if script.called(appwire.MethodEvenerHubRestart) || counters.restarts.Load() != 1 {
			t.Fatalf("hub/restart called=%t sshRestarts=%d, want false and 1 for service-managed standalone restart", script.called(appwire.MethodEvenerHubRestart), counters.restarts.Load())
		}
	})

	t.Run("repointed launch symlink falls back to SSH restart while atomic replacement at same backing path stays in place", func(t *testing.T) {
		const (
			configuredLink = "/opt/install-a/bin/evener"
			launchAlias    = "/opt/alias/bin/evener"
			installABack   = "/opt/install-a/share/evener/bin/evener"
			installBBack   = "/opt/install-b/share/evener/bin/evener"
		)
		for i, tc := range []struct {
			name             string
			configuredPath   string
			launchPath       string
			startupResolved  string
			launchTarget     string
			wantHubRestart   bool
			wantSSHRestarts  int64
			wantMismatchFail bool
		}{
			{
				name:            "repointed launch symlink avoids executing installation B via hub/restart",
				configuredPath:  configuredLink,
				launchTarget:    installBBack,
				wantHubRestart:  false,
				wantSSHRestarts: 1,
			},
			{
				name:             "repointed configured launch symlink refuses with evener-path-mismatch instead of stopping A and launching B over SSH",
				configuredPath:   launchAlias,
				launchTarget:     installBBack,
				wantHubRestart:   false,
				wantSSHRestarts:  0,
				wantMismatchFail: true,
			},
			{
				name:            "atomic replacement at same backing path preserves in-place hub/restart",
				configuredPath:  configuredLink,
				launchTarget:    installABack,
				wantHubRestart:  true,
				wantSSHRestarts: 0,
			},
			{
				name:            "same-prefix standalone-to-managed installer conversion preserves in-place hub/restart",
				configuredPath:  configuredLink,
				launchPath:      configuredLink,
				startupResolved: configuredLink,
				launchTarget:    installABack,
				wantHubRestart:  true,
				wantSSHRestarts: 0,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				entry := deployTestHost()
				entry.EvenerPath = tc.configuredPath
				configPath := deployTestConfigPath(t, entry)
				before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
				after := before.Add(time.Minute)
				script := &hubRPCScript{
					lost: make(chan struct{}),
					respond: func(string, json.RawMessage) (any, error) {
						return appwire.HubRestartResponse{Restarting: true, CurrentVersion: "v1.0.0", TargetVersion: "v1.0.0"}, nil
					},
				}
				client := newScriptedHubClient(t, script)
				counters := &deployCounters{}
				probeLaunch := tc.launchPath
				if probeLaunch == "" {
					probeLaunch = launchAlias
				}
				probeResolved := tc.startupResolved
				if probeResolved == "" {
					probeResolved = installABack
				}
				m, store, registry := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
					restartVersion: "v1.0.0",
					probe: probeScript(t,
						hubcore.HostRuntimeProbe{
							Version:                  "v1.0.0",
							RunningHealthy:           true,
							ProcessStartTime:         &before,
							LaunchPath:               probeLaunch,
							ResolvedLaunchPath:       probeResolved,
							ResolvedLaunchPathPinned: true,
							RestartSupported:         true,
						},
						hubcore.HostRuntimeProbe{
							Version:                  "v1.0.0",
							RunningHealthy:           true,
							ProcessStartTime:         &after,
							LaunchPath:               probeLaunch,
							ResolvedLaunchPath:       installABack,
							ResolvedLaunchPathPinned: true,
							RestartSupported:         true,
						},
					),
					clientAttached: func(string) (*appwire.Client, bool) { return client, true },
					counters:       counters,
				})
				m.cfg.channelLost = func(string) (<-chan struct{}, bool) { return script.lost, true }
				m.cfg.restartHub = hubRestartWireRequest
				m.cfg.resolveRemotePath = func(_ context.Context, _ hostreg.Host, p string) (string, error) {
					switch p {
					case configuredLink, installABack:
						if p == configuredLink && tc.launchPath == configuredLink {
							return tc.launchTarget, nil
						}
						return installABack, nil
					case launchAlias:
						return tc.launchTarget, nil
					default:
						return "", sshconn.ErrRemotePathMissing
					}
				}
				live, _ := registry.Get(entry.Name)
				response, err := m.Restart(context.Background(), appwire.HostRestartParams{
					Name: entry.Name, OperationID: fmt.Sprintf("op-repointed-restart-%d", i), Generation: live.Generation, IncarnationID: live.IncarnationID,
				})
				if err != nil {
					t.Fatalf("Restart: %v", err)
				}
				if tc.wantMismatchFail {
					rec := waitOperationState(t, store, response.ID, hostops.StateFailed)
					if rec.Result == nil || rec.Result.Diagnostic == nil ||
						rec.Result.Diagnostic.Code != appwire.HostDiagnosticCodeEvenerPathMismatch ||
						rec.Result.Diagnostic.Heal == nil || rec.Result.Diagnostic.Heal.Kind != appwire.HostHealKindEditHost {
						t.Fatalf("Restart diagnostic = %+v, want evener-path-mismatch + edit-host", rec.Result)
					}
				} else {
					waitOperationState(t, store, response.ID, hostops.StateComplete)
				}
				if script.called(appwire.MethodEvenerHubRestart) != tc.wantHubRestart || counters.restarts.Load() != tc.wantSSHRestarts {
					t.Fatalf("hub/restart called=%t sshRestarts=%d, want %t and %d",
						script.called(appwire.MethodEvenerHubRestart), counters.restarts.Load(), tc.wantHubRestart, tc.wantSSHRestarts)
				}
			})
		}
	})
}

func TestHubAssistedRestartDeadlineReconcilesAndReleasesGate(t *testing.T) {
	for _, tc := range []struct {
		name            string
		mode            string
		wantState       hostops.State
		wantSSHRestarts int64
	}{
		{name: "timed-out RPC with open bridge fails uncertain without SSH stomp", mode: "timeout-open-bridge", wantState: hostops.StateFailed, wantSSHRestarts: 0},
		{name: "accepted restart whose bridge stays open fails uncertain without SSH stomp", mode: "accepted-open-bridge", wantState: hostops.StateFailed, wantSSHRestarts: 0},
		{name: "provably unsent request falls back cleanly to SSH", mode: "not-sent", wantState: hostops.StateComplete, wantSSHRestarts: 1},
		{name: "channel drop during timeout reattaches and verifies against staged launch version", mode: "channel-lost", wantState: hostops.StateComplete, wantSSHRestarts: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := deployTestHost()
			launchPath := entry.EvenerPath
			if tc.mode == "channel-lost" {
				// Simulate an ad-hoc hub launched from an explicit path while
				// evener_path is unset and PATH preflight reports an older build.
				entry.EvenerPath = ""
				launchPath = "/opt/custom/evener"
			}
			configPath := deployTestConfigPath(t, entry)
			before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
			after := before.Add(time.Minute)
			lost := make(chan struct{})
			counters := &deployCounters{}
			var probes atomic.Int32
			m, store, registry := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
				restartVersion: "v1.0.0",
				probe: func(_ context.Context, _ hostreg.Host, _ *appwire.Client, _ appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error) {
					n := probes.Add(1)
					if n == 1 || (n == 2 && tc.mode == "timeout-open-bridge") {
						return hubcore.HostRuntimeProbe{Version: "v1.0.0", RunningHealthy: true, ProcessStartTime: &before, LaunchPath: launchPath, RestartSupported: true}, nil
					}
					version := "v1.0.0"
					if tc.mode == "channel-lost" {
						version = "v2.0.0"
					}
					return hubcore.HostRuntimeProbe{Version: version, RunningHealthy: true, ProcessStartTime: &after, LaunchPath: launchPath, RestartSupported: true}, nil
				},
				clientAttached: func(string) (*appwire.Client, bool) { return &appwire.Client{}, true },
				counters:       counters,
			})
			if tc.mode == "channel-lost" {
				m.cfg.planFacts = func(_ context.Context, _ hostreg.Host) (hubcore.HostPlanFacts, error) {
					return hubcore.HostPlanFacts{OS: "linux", Arch: "amd64", Protocol: appwire.ProtocolVersion, Version: "v0.1.0", CapturedAt: time.Now().UTC()}, nil
				}
				m.cfg.checkInstalledProtocol = func(_ context.Context, _ hostreg.Host, _ sshconn.Preflight) (string, error) {
					return "v2.0.0", nil
				}
			}
			m.cfg.restartDropTimeout = 40 * time.Millisecond
			m.cfg.probeTimeout = 40 * time.Millisecond
			m.cfg.channelLost = func(string) (<-chan struct{}, bool) { return lost, true }
			m.cfg.restartHub = func(ctx context.Context, _ *appwire.Client) (appwire.HubRestartResponse, error) {
				switch tc.mode {
				case "accepted-open-bridge":
					return appwire.HubRestartResponse{Restarting: true, CurrentVersion: "v1.0.0", TargetVersion: "v1.0.0"}, nil
				case "not-sent":
					<-ctx.Done()
					return appwire.HubRestartResponse{}, appwire.RequestNotSentError{Err: ctx.Err()}
				default:
					<-ctx.Done()
					if tc.mode == "channel-lost" {
						close(lost)
					}
					return appwire.HubRestartResponse{}, ctx.Err()
				}
			}
			live, _ := registry.Get(entry.Name)
			response, err := m.Restart(context.Background(), appwire.HostRestartParams{
				Name: entry.Name, OperationID: "op-timeout-" + tc.mode, Generation: live.Generation, IncarnationID: live.IncarnationID,
			})
			if err != nil {
				t.Fatalf("Restart: %v", err)
			}
			waitOperationState(t, store, response.ID, tc.wantState)
			m.cfg.opsWG.Wait()
			if counters.restarts.Load() != tc.wantSSHRestarts {
				t.Fatalf("SSH restarts = %d, want %d", counters.restarts.Load(), tc.wantSSHRestarts)
			}
			if tc.mode == "timeout-open-bridge" && probes.Load() != 1 {
				t.Fatalf("probes = %d, want 1 (no extra reconciliation probe)", probes.Load())
			}
			if gateHeldBy(m, entry.Name) {
				t.Fatal("host gate remained held after timed-out restart settled")
			}
		})
	}
}

func TestCrossPlatformRemoteInstallerPlanAndDeploy(t *testing.T) {
	t.Run("snapshot channel plans remote-installer, accepts moved tip, and restarts in place", func(t *testing.T) {
		entry := deployTestHost()
		configPath := deployTestConfigPath(t, entry)
		before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
		after := before.Add(time.Minute)
		counters := &deployCounters{}
		script := &hubRPCScript{
			lost: make(chan struct{}),
			respond: func(string, json.RawMessage) (any, error) {
				return appwire.HubRestartResponse{Restarting: true, CurrentVersion: "v0.9.0", TargetVersion: "eeeeeee"}, nil
			},
		}
		client := newScriptedHubClient(t, script)
		m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			probe: probeScript(t,
				hubcore.HostRuntimeProbe{Version: "v0.9.0", RunningHealthy: true, ProcessStartTime: &before, LaunchPath: entry.EvenerPath, RestartSupported: true},
				hubcore.HostRuntimeProbe{Version: "v0.9.0", RunningHealthy: true, ProcessStartTime: &before, LaunchPath: entry.EvenerPath, RestartSupported: true},
				hubcore.HostRuntimeProbe{Version: "eeeeeee", RunningHealthy: true, ProcessStartTime: &after, LaunchPath: entry.EvenerPath, RestartSupported: true},
			),
			clientAttached: func(string) (*appwire.Client, bool) { return client, true },
			counters:       counters,
		})
		origChannel := buildinfo.Channel
		t.Cleanup(func() { buildinfo.Channel = origChannel })
		buildinfo.Channel = "snapshot"
		m.cfg.willPush = func(sshconn.Preflight) bool { return false }
		m.cfg.checkChannelTip = func(_ context.Context, channel string) (string, error) {
			if channel != "snapshot" {
				t.Fatalf("checkChannelTip channel = %q, want snapshot", channel)
			}
			return "abcdef1234567890", nil
		}
		var gotSpec sshconn.DeployTargetSpec
		m.cfg.deployHostWithSpec = func(_ context.Context, host hostreg.Host, facts sshconn.Preflight, _ bool, _ func() error, _ *sshconn.DeploymentJournal, spec sshconn.DeployTargetSpec) (string, sshconn.Preflight, error) {
			gotSpec = spec
			afterFacts := facts
			// Snapshot tip advanced between Plan (abcdef1) and install (eeeeeee).
			afterFacts.Version = "eeeeeee"
			return deployTestTarget(t, host), afterFacts, nil
		}
		m.cfg.channelLost = func(string) (<-chan struct{}, bool) { return script.lost, true }
		m.cfg.restartHub = hubRestartWireRequest

		planResult, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name})
		if err != nil || planResult.HostPlanPlanned == nil {
			t.Fatalf("Plan = (%+v, %v), want planned", planResult, err)
		}
		plan := planResult.Plan
		if plan.Strategy != appwire.HostDeployStrategyRemoteInstaller || plan.Channel != "snapshot" ||
			plan.TargetRevision != "abcdef1" || !plan.RestartFollows {
			t.Fatalf("plan = %+v, want remote-installer/snapshot/abcdef1/restartFollows=true", plan)
		}
		deployResp, err := m.Deploy(context.Background(), appwire.HostDeployParams{
			Name: entry.Name, Token: planResult.Token, OperationID: "op-snapshot-installer",
		})
		if err != nil {
			t.Fatalf("Deploy: %v", err)
		}
		record := waitOperationState(t, store, deployResp.ID, hostops.StateComplete)
		if record.Result == nil || !record.Result.OK {
			t.Fatalf("completed record carries result %+v", record.Result)
		}
		if !gotSpec.AllowChannelTip || gotSpec.Channel != "snapshot" || gotSpec.ExpectedVersion != "abcdef1" || !gotSpec.SkipOwnerProbe {
			t.Fatalf("deploy spec = %+v, want AllowChannelTip/snapshot/abcdef1/SkipOwnerProbe", gotSpec)
		}
		if !script.called(appwire.MethodEvenerHubRestart) || counters.restarts.Load() != 0 {
			t.Fatalf("hub/restart called=%v sshRestarts=%d, want true and 0", script.called(appwire.MethodEvenerHubRestart), counters.restarts.Load())
		}
	})

	t.Run("release channel pins stamped ReleaseTag and refuses tag-less release terminally", func(t *testing.T) {
		origChannel, origTag := buildinfo.Channel, buildinfo.ReleaseTag
		t.Cleanup(func() { buildinfo.Channel, buildinfo.ReleaseTag = origChannel, origTag })
		buildinfo.Channel = "release"

		entry := deployTestHost()
		configPath := deployTestConfigPath(t, entry)
		before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
		m, _, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			probe: probeScript(t,
				hubcore.HostRuntimeProbe{Version: "v0.9.0", RunningHealthy: true, ProcessStartTime: &before, LaunchPath: entry.EvenerPath, RestartSupported: true},
				hubcore.HostRuntimeProbe{Version: "v0.9.0", RunningHealthy: true, ProcessStartTime: &before, LaunchPath: entry.EvenerPath, RestartSupported: true},
			),
			clientAttached: func(string) (*appwire.Client, bool) { return &appwire.Client{}, true },
		})
		m.cfg.willPush = func(sshconn.Preflight) bool { return false }

		buildinfo.ReleaseTag = ""
		noTag, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name})
		if err != nil || noTag.HostPlanNoToken == nil || !noTag.Terminal || noTag.StaleFacts.Reason != appwire.HostPlanReasonCrossPlatformNoSource {
			t.Fatalf("tag-less release Plan = (%+v, %v), want terminal cross-platform-no-source", noTag, err)
		}

		buildinfo.ReleaseTag = "v1.2.3"
		planned, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name})
		if err != nil || planned.HostPlanPlanned == nil {
			t.Fatalf("tagged release Plan = (%+v, %v), want planned", planned, err)
		}
		if p := planned.Plan; p.Strategy != appwire.HostDeployStrategyRemoteInstaller || p.Channel != "release" || p.TargetRevision != buildinfo.Version() || !p.RestartFollows {
			t.Fatalf("release plan = %+v, want remote-installer/release/%q/restartFollows=true", p, buildinfo.Version())
		}

		// When the host already runs the exact stamped healthy release build,
		// release channel plans restartFollows=false (matching push behavior).
		origSHA, origDirty := buildinfo.GitSHA, buildinfo.GitDirty
		t.Cleanup(func() { buildinfo.GitSHA, buildinfo.GitDirty = origSHA, origDirty })
		buildinfo.GitSHA, buildinfo.GitDirty = "1234567", ""
		m.cfg.planProbe = probeScript(t,
			hubcore.HostRuntimeProbe{Version: buildinfo.Version(), RunningHealthy: true, ProcessStartTime: &before, LaunchPath: entry.EvenerPath, RestartSupported: true},
		)
		sameRelease, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name})
		if err != nil || sameRelease.HostPlanPlanned == nil {
			t.Fatalf("same-version release Plan = (%+v, %v), want planned", sameRelease, err)
		}
		if sameRelease.Plan.RestartFollows {
			t.Fatalf("same-version healthy release plan set restartFollows=true, want false")
		}

		// When a pinned hub serves from a standalone regular file, install.sh
		// converts that file into a symlink to share/evener/bin/evener, so even
		// a same-version release plan must restart to align the pinned path.
		m.cfg.planProbe = probeScript(t,
			hubcore.HostRuntimeProbe{
				Version:                  buildinfo.Version(),
				RunningHealthy:           true,
				ProcessStartTime:         &before,
				LaunchPath:               entry.EvenerPath,
				ResolvedLaunchPath:       entry.EvenerPath,
				ResolvedLaunchPathPinned: true,
				RestartSupported:         true,
			},
		)
		standaloneRelease, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name})
		if err != nil || standaloneRelease.HostPlanPlanned == nil {
			t.Fatalf("standalone same-version release Plan = (%+v, %v), want planned", standaloneRelease, err)
		}
		if !standaloneRelease.Plan.RestartFollows {
			t.Fatalf("standalone same-version release plan set restartFollows=false, want true (install.sh converts standalone file to managed launcher)")
		}

		// When the hub already serves through a managed launcher whose backing
		// path stays unchanged, same-version healthy release keeps restartFollows=false.
		managedHost := deployTestHost()
		managedHost.EvenerPath = "/opt/custom/bin/evener"
		managedCfg := deployTestConfigPath(t, managedHost)
		mManaged, _, _ := deployTestHub(t, managedCfg, []hostreg.Host{managedHost}, deploySeams{
			probe: probeScript(t,
				hubcore.HostRuntimeProbe{
					Version:                  buildinfo.Version(),
					RunningHealthy:           true,
					ProcessStartTime:         &before,
					LaunchPath:               "/opt/custom/bin/evener",
					ResolvedLaunchPath:       "/opt/custom/share/evener/bin/evener",
					ResolvedLaunchPathPinned: true,
					RestartSupported:         true,
				},
			),
			clientAttached: func(string) (*appwire.Client, bool) { return &appwire.Client{}, true },
		})
		mManaged.cfg.willPush = func(sshconn.Preflight) bool { return false }
		mManaged.cfg.resolveRemotePath = func(_ context.Context, _ hostreg.Host, p string) (string, error) {
			if p == "/opt/custom/bin/evener" || p == "/opt/custom/share/evener/bin/evener" {
				return "/opt/custom/share/evener/bin/evener", nil
			}
			return "", sshconn.ErrRemotePathMissing
		}
		managedRelease, err := mManaged.Plan(context.Background(), appwire.HostPlanParams{Name: managedHost.Name})
		if err != nil || managedRelease.HostPlanPlanned == nil {
			t.Fatalf("managed same-version release Plan = (%+v, %v), want planned", managedRelease, err)
		}
		if managedRelease.Plan.RestartFollows {
			t.Fatalf("managed same-version healthy release plan set restartFollows=true, want false")
		}
	})

	t.Run("no cross-platform source refuses terminally and tip lookup failure refuses retryably", func(t *testing.T) {
		origChannel := buildinfo.Channel
		t.Cleanup(func() { buildinfo.Channel = origChannel })

		entry := deployTestHost()
		configPath := deployTestConfigPath(t, entry)
		before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
		m, _, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			probe: probeScript(t,
				hubcore.HostRuntimeProbe{Version: "v0.9.0", RunningHealthy: true, ProcessStartTime: &before},
				hubcore.HostRuntimeProbe{Version: "v0.9.0", RunningHealthy: true, ProcessStartTime: &before},
			),
			clientAttached: func(string) (*appwire.Client, bool) { return &appwire.Client{}, true },
		})
		m.cfg.willPush = func(sshconn.Preflight) bool { return false }
		buildinfo.Channel = ""
		noSrc, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name})
		if err != nil || noSrc.HostPlanNoToken == nil || !noSrc.Terminal || noSrc.StaleFacts.Reason != appwire.HostPlanReasonCrossPlatformNoSource {
			t.Fatalf("no source Plan = (%+v, %v), want terminal cross-platform-no-source", noSrc, err)
		}

		buildinfo.Channel = "snapshot"
		m.cfg.checkChannelTip = func(context.Context, string) (string, error) { return "", errors.New("github unavailable") }
		tipErr, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name})
		if err != nil || tipErr.HostPlanNoToken == nil || tipErr.Terminal || tipErr.StaleFacts.Reason != appwire.HostPlanReasonRefreshFailed {
			t.Fatalf("tip failure Plan = (%+v, %v), want retryable refresh-failed", tipErr, err)
		}
	})

	t.Run("cross-prefix symlink alias on remote-installer preserves owner probe and SSH restart", func(t *testing.T) {
		origChannel := buildinfo.Channel
		t.Cleanup(func() { buildinfo.Channel = origChannel })
		buildinfo.Channel = "snapshot"

		entry := deployTestHost()
		entry.EvenerPath = "/usr/local/bin/evener"
		configPath := deployTestConfigPath(t, entry)
		before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
		after := before.Add(time.Minute)
		counters := &deployCounters{}
		script := &hubRPCScript{
			lost: make(chan struct{}),
			respond: func(string, json.RawMessage) (any, error) {
				return appwire.HubRestartResponse{Restarting: true}, nil
			},
		}
		client := newScriptedHubClient(t, script)
		m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			restartVersion: "abcdef1",
			probe: probeScript(t,
				hubcore.HostRuntimeProbe{Version: "v0.9.0", RunningHealthy: true, ProcessStartTime: &before, LaunchPath: "/Users/jesse/.local/bin/evener", ResolvedLaunchPath: "/Users/jesse/.local/share/evener/bin/evener", RestartSupported: true},
				hubcore.HostRuntimeProbe{Version: "v0.9.0", RunningHealthy: true, ProcessStartTime: &before, LaunchPath: "/Users/jesse/.local/bin/evener", ResolvedLaunchPath: "/Users/jesse/.local/share/evener/bin/evener", RestartSupported: true},
				hubcore.HostRuntimeProbe{Version: "abcdef1", RunningHealthy: true, ProcessStartTime: &after, LaunchPath: "/Users/jesse/.local/bin/evener", ResolvedLaunchPath: "/Users/jesse/.local/share/evener/bin/evener", RestartSupported: true},
			),
			clientAttached: func(string) (*appwire.Client, bool) { return client, true },
			counters:       counters,
		})
		m.cfg.willPush = func(sshconn.Preflight) bool { return false }
		m.cfg.checkChannelTip = func(context.Context, string) (string, error) { return "abcdef1234567890", nil }
		m.cfg.channelLost = func(string) (<-chan struct{}, bool) { return script.lost, true }
		m.cfg.restartHub = hubRestartWireRequest
		m.cfg.resolveRemotePath = func(_ context.Context, _ hostreg.Host, p string) (string, error) {
			switch p {
			case "/usr/local/bin/evener", "/Users/jesse/.local/bin/evener", "/Users/jesse/.local/share/evener/bin/evener":
				return "/Users/jesse/.local/share/evener/bin/evener", nil
			default:
				return p, nil
			}
		}
		var gotSpec sshconn.DeployTargetSpec
		m.cfg.deployHostWithSpec = func(_ context.Context, host hostreg.Host, facts sshconn.Preflight, _ bool, _ func() error, _ *sshconn.DeploymentJournal, spec sshconn.DeployTargetSpec) (string, sshconn.Preflight, error) {
			gotSpec = spec
			afterFacts := facts
			afterFacts.Version = "abcdef1"
			return deployTestTarget(t, host), afterFacts, nil
		}
		planResult, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name})
		if err != nil || planResult.HostPlanPlanned == nil {
			t.Fatalf("Plan = (%+v, %v), want planned", planResult, err)
		}
		deployResp, err := m.Deploy(context.Background(), appwire.HostDeployParams{
			Name: entry.Name, Token: planResult.Token, OperationID: "op-installer-alias",
		})
		if err != nil {
			t.Fatalf("Deploy: %v", err)
		}
		waitOperationState(t, store, deployResp.ID, hostops.StateComplete)
		if gotSpec.SkipOwnerProbe {
			t.Fatal("cross-prefix symlink alias on remote-installer set SkipOwnerProbe=true, want false")
		}
		if script.called(appwire.MethodEvenerHubRestart) || counters.restarts.Load() != 1 {
			t.Fatalf("hub/restart called=%t sshRestarts=%d, want false and 1 for cross-prefix alias installer deploy", script.called(appwire.MethodEvenerHubRestart), counters.restarts.Load())
		}
	})

	t.Run("unset evener_path with custom-prefix LaunchPath binds serving path for remote-installer and restarts in place", func(t *testing.T) {
		origChannel := buildinfo.Channel
		t.Cleanup(func() { buildinfo.Channel = origChannel })
		buildinfo.Channel = "snapshot"

		entry := deployTestHost()
		entry.EvenerPath = ""
		configPath := deployTestConfigPath(t, entry)
		before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
		after := before.Add(time.Minute)
		const customServing = "/opt/custom/bin/evener"
		counters := &deployCounters{}
		script := &hubRPCScript{
			lost: make(chan struct{}),
			respond: func(string, json.RawMessage) (any, error) {
				return appwire.HubRestartResponse{Restarting: true, CurrentVersion: "v0.9.0", TargetVersion: "abcdef1"}, nil
			},
		}
		client := newScriptedHubClient(t, script)
		m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			probe: probeScript(t,
				hubcore.HostRuntimeProbe{Version: "v0.9.0", RunningHealthy: true, ProcessStartTime: &before, LaunchPath: customServing, RestartSupported: true},
				hubcore.HostRuntimeProbe{Version: "v0.9.0", RunningHealthy: true, ProcessStartTime: &before, LaunchPath: customServing, RestartSupported: true},
				hubcore.HostRuntimeProbe{Version: "abcdef1", RunningHealthy: true, ProcessStartTime: &after, LaunchPath: customServing, RestartSupported: true},
			),
			clientAttached: func(string) (*appwire.Client, bool) { return client, true },
			counters:       counters,
		})
		m.cfg.willPush = func(sshconn.Preflight) bool { return false }
		m.cfg.checkChannelTip = func(context.Context, string) (string, error) { return "abcdef1234567890", nil }
		m.cfg.channelLost = func(string) (<-chan struct{}, bool) { return script.lost, true }
		m.cfg.restartHub = hubRestartWireRequest
		var gotSpec sshconn.DeployTargetSpec
		m.cfg.deployHostWithSpec = func(_ context.Context, _ hostreg.Host, facts sshconn.Preflight, _ bool, _ func() error, _ *sshconn.DeploymentJournal, spec sshconn.DeployTargetSpec) (string, sshconn.Preflight, error) {
			gotSpec = spec
			afterFacts := facts
			afterFacts.Version = "abcdef1"
			return customServing, afterFacts, nil
		}

		planResult, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name})
		if err != nil || planResult.HostPlanPlanned == nil {
			t.Fatalf("Plan = (%+v, %v), want planned", planResult, err)
		}
		if planResult.Plan.TargetPath != customServing {
			t.Fatalf("Plan TargetPath = %q, want %q", planResult.Plan.TargetPath, customServing)
		}
		deployResp, err := m.Deploy(context.Background(), appwire.HostDeployParams{
			Name: entry.Name, Token: planResult.Token, OperationID: "op-custom-prefix-installer",
		})
		if err != nil {
			t.Fatalf("Deploy: %v", err)
		}
		waitOperationState(t, store, deployResp.ID, hostops.StateComplete)
		if gotSpec.TargetPath != customServing || !gotSpec.SkipOwnerProbe {
			t.Fatalf("deploy spec = (TargetPath=%q, SkipOwnerProbe=%t), want %q and true", gotSpec.TargetPath, gotSpec.SkipOwnerProbe, customServing)
		}
		if !script.called(appwire.MethodEvenerHubRestart) || counters.restarts.Load() != 0 {
			t.Fatalf("hub/restart called=%t sshRestarts=%d, want true and 0", script.called(appwire.MethodEvenerHubRestart), counters.restarts.Load())
		}
	})

	t.Run("managerless hub keeps push deploy source default", func(t *testing.T) {
		m := newHubHostManager(nil, nil, hubcore.WebConfig{}, "", nil, nil)
		if !m.willPushTarget("darwin", "arm64") {
			t.Fatal("managerless willPushTarget = false, want true")
		}
	})
}

func TestLegacySSHUpgradePlanAndDeploy(t *testing.T) {
	t.Run("detached pre-endpoint host plans and executes legacy-ssh-upgrade with discovered target", func(t *testing.T) {
		entry := deployTestHost()
		entry.EvenerPath = ""
		configPath := deployTestConfigPath(t, entry)
		after := time.Date(2026, 9, 27, 12, 1, 0, 0, time.UTC)
		const discoveredPath = "/opt/legacy/bin/evener"
		var isAttached atomic.Bool
		m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			probe: probeScript(t,
				hubcore.HostRuntimeProbe{Version: buildinfo.Version(), RunningHealthy: true, ProcessStartTime: &after},
			),
			clientAttached: func(string) (*appwire.Client, bool) {
				if isAttached.Load() {
					return &appwire.Client{}, true
				}
				return nil, false
			},
		})
		m.cfg.legacyPreflight = func(_ context.Context, host hostreg.Host) (sshconn.Preflight, error) {
			return sshconn.Preflight{Host: host.Name, OS: "linux", Arch: "amd64", Home: "/home/ops"}, sshconn.ErrEndpointMigration
		}
		m.cfg.discoverLegacyTarget = func(_ context.Context, _ hostreg.Host, _ sshconn.Preflight) string { return discoveredPath }
		var gotSpec sshconn.DeployTargetSpec
		var legacyRestarts atomic.Int64
		m.cfg.deployHostWithSpec = func(_ context.Context, _ hostreg.Host, facts sshconn.Preflight, _ bool, _ func() error, _ *sshconn.DeploymentJournal, spec sshconn.DeployTargetSpec) (string, sshconn.Preflight, error) {
			gotSpec = spec
			afterFacts := facts
			afterFacts.Version = buildinfo.Version()
			afterFacts.HubEndpointSchema = 1
			return discoveredPath, afterFacts, nil
		}
		m.cfg.restartLegacyHostWithResult = func(_ context.Context, _ hostreg.Host, _ sshconn.Preflight, _ func() error) (sshconn.RestartResult, error) {
			legacyRestarts.Add(1)
			return sshconn.RestartResult{TargetVersion: buildinfo.Version(), StartedAt: after}, nil
		}
		m.cfg.attachUnderGate = func(_ context.Context, _ hostreg.Host, _ hostops.Holder, _ bool) (func() bool, error) {
			isAttached.Store(true)
			return func() bool { return true }, nil
		}

		// Without AllowLegacyUpgrade, detached host returns unattached.
		plainPlan, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name})
		if err != nil || plainPlan.HostPlanNoToken == nil || plainPlan.StaleFacts.Reason != appwire.HostPlanReasonUnattached {
			t.Fatalf("plain detached Plan = (%+v, %v), want unattached", plainPlan, err)
		}

		// With AllowLegacyUpgrade, detached pre-endpoint host plans legacy-ssh-upgrade.
		legacyPlan, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name, AllowLegacyUpgrade: true})
		if err != nil || legacyPlan.HostPlanPlanned == nil {
			t.Fatalf("legacy detached Plan = (%+v, %v), want planned", legacyPlan, err)
		}
		if legacyPlan.Plan.Strategy != appwire.HostDeployStrategyLegacySSHUpgrade || legacyPlan.Plan.TargetPath != discoveredPath || !legacyPlan.Plan.RestartFollows {
			t.Fatalf("legacy plan = %+v, want legacy-ssh-upgrade/%q/restartFollows=true", legacyPlan.Plan, discoveredPath)
		}
		deployResp, err := m.Deploy(context.Background(), appwire.HostDeployParams{
			Name: entry.Name, Token: legacyPlan.Token, OperationID: "op-detached-legacy",
		})
		if err != nil {
			t.Fatalf("Deploy legacy: %v", err)
		}
		record := waitOperationState(t, store, deployResp.ID, hostops.StateComplete)
		if record.Result == nil || !record.Result.OK {
			t.Fatalf("legacy record result = %+v, want OK", record.Result)
		}
		if gotSpec.TargetPath != discoveredPath || !gotSpec.SkipOwnerProbe || legacyRestarts.Load() != 1 {
			t.Fatalf("spec=%+v legacyRestarts=%d, want target=%q SkipOwnerProbe=true restarts=1", gotSpec, legacyRestarts.Load(), discoveredPath)
		}
	})

	t.Run("attached handler-absent host without evener_path binds discovered target and refuses newer endpoint schema", func(t *testing.T) {
		entry := deployTestHost()
		entry.EvenerPath = ""
		configPath := deployTestConfigPath(t, entry)
		const discoveredPath = "/usr/local/bin/evener"
		m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			probe: func(_ context.Context, _ hostreg.Host, _ *appwire.Client, _ appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error) {
				return hubcore.HostRuntimeProbe{}, PlanHandlerAbsentError{}
			},
			clientAttached: func(string) (*appwire.Client, bool) { return &appwire.Client{}, true },
		})
		m.cfg.legacyPreflight = func(_ context.Context, host hostreg.Host) (sshconn.Preflight, error) {
			return sshconn.Preflight{Host: host.Name, OS: "linux", Arch: "amd64", Home: "/home/ops"}, nil
		}
		m.cfg.discoverLegacyTarget = func(_ context.Context, _ hostreg.Host, _ sshconn.Preflight) string { return discoveredPath }
		m.cfg.deployHostWithSpec = func(_ context.Context, _ hostreg.Host, facts sshconn.Preflight, _ bool, _ func() error, _ *sshconn.DeploymentJournal, _ sshconn.DeployTargetSpec) (string, sshconn.Preflight, error) {
			return "", facts, fmt.Errorf("%w: host %q's installed executable reports hub endpoint schema 99, newer than this controller's schema 1", sshconn.ErrHostProtocolNewer, entry.Name)
		}

		planned, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name, AllowLegacyUpgrade: true})
		if err != nil || planned.HostPlanPlanned == nil || planned.Plan.Strategy != appwire.HostDeployStrategyLegacySSHUpgrade || planned.Plan.TargetPath != discoveredPath {
			t.Fatalf("attached handler-absent legacy Plan = (%+v, %v), want legacy-ssh-upgrade/%q", planned, err, discoveredPath)
		}
		deployResp, err := m.Deploy(context.Background(), appwire.HostDeployParams{
			Name: entry.Name, Token: planned.Token, OperationID: "op-legacy-newer-schema",
		})
		if err != nil {
			t.Fatalf("Deploy legacy newer schema: %v", err)
		}
		record := waitOperationState(t, store, deployResp.ID, hostops.StateFailed)
		if code := operationDiagnosticCode(t, record); code != appwire.HostDiagnosticCodeProtocolNewer {
			t.Fatalf("diagnostic code = %q, want %q", code, appwire.HostDiagnosticCodeProtocolNewer)
		}
	})

	t.Run("detached legacy plan refuses host that already supports managed endpoints", func(t *testing.T) {
		entry := deployTestHost()
		configPath := deployTestConfigPath(t, entry)
		m, _, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			clientAttached: func(string) (*appwire.Client, bool) { return nil, false },
		})
		m.cfg.legacyPreflight = func(_ context.Context, host hostreg.Host) (sshconn.Preflight, error) {
			return sshconn.Preflight{Host: host.Name, OS: "linux", Arch: "amd64", HubEndpointSchema: 1}, nil
		}
		res, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name, AllowLegacyUpgrade: true})
		if err != nil || res.HostPlanNoToken == nil || res.StaleFacts.Reason != appwire.HostPlanReasonUnattached {
			t.Fatalf("managed-schema detached legacy Plan = (%+v, %v), want unattached refusal", res, err)
		}
	})

	t.Run("detached legacy deploy refuses host upgraded to managed endpoints between plan and deploy", func(t *testing.T) {
		entry := deployTestHost()
		configPath := deployTestConfigPath(t, entry)
		m, _, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			clientAttached: func(string) (*appwire.Client, bool) { return nil, false },
		})
		var call atomic.Int32
		m.cfg.legacyPreflight = func(_ context.Context, host hostreg.Host) (sshconn.Preflight, error) {
			if call.Add(1) == 1 {
				return sshconn.Preflight{Host: host.Name, OS: "linux", Arch: "amd64", Home: "/home/ops"}, sshconn.ErrEndpointMigration
			}
			// Host was upgraded to schema 1 by another actor before Deploy ran.
			return sshconn.Preflight{Host: host.Name, OS: "linux", Arch: "amd64", Home: "/home/ops", HubEndpointSchema: 1}, nil
		}
		planned, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name, AllowLegacyUpgrade: true})
		if err != nil || planned.HostPlanPlanned == nil {
			t.Fatalf("legacy Plan = (%+v, %v), want planned", planned, err)
		}
		_, err = m.Deploy(context.Background(), appwire.HostDeployParams{
			Name: entry.Name, Token: planned.Token, OperationID: "op-upgraded-in-window",
		})
		if err == nil {
			t.Fatal("Deploy accepted legacy token after detached host upgraded to managed endpoint schema")
		}
	})

	t.Run("unwired controller planProbe never mints legacy upgrade and non-evener basename is refused at plan time", func(t *testing.T) {
		entry := deployTestHost()
		entry.EvenerPath = "/opt/custom/evener-custom"
		configPath := deployTestConfigPath(t, entry)
		m, _, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			clientAttached: func(string) (*appwire.Client, bool) { return nil, false },
		})
		m.cfg.legacyPreflight = func(_ context.Context, host hostreg.Host) (sshconn.Preflight, error) {
			return sshconn.Preflight{Host: host.Name, OS: "linux", Arch: "amd64", Home: "/home/ops"}, sshconn.ErrEndpointMigration
		}
		badTargetPlan, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name, AllowLegacyUpgrade: true})
		if err != nil || badTargetPlan.HostPlanNoToken == nil || badTargetPlan.StaleFacts.Reason != appwire.HostPlanReasonTargetMissingPrereq {
			t.Fatalf("non-evener basename legacy Plan = (%+v, %v), want target-missing-prereq refusal", badTargetPlan, err)
		}

		entry2 := deployTestHost()
		configPath2 := deployTestConfigPath(t, entry2)
		m2, _, _ := deployTestHub(t, configPath2, []hostreg.Host{entry2}, deploySeams{
			clientAttached: func(string) (*appwire.Client, bool) { return &appwire.Client{}, true },
		})
		m2.cfg.planProbe = nil
		unwiredPlan, err := m2.Plan(context.Background(), appwire.HostPlanParams{Name: entry2.Name, AllowLegacyUpgrade: true})
		if err != nil || unwiredPlan.HostPlanNoToken == nil || unwiredPlan.StaleFacts.Reason != appwire.HostPlanReasonHandlerAbsent {
			t.Fatalf("unwired planProbe legacy Plan = (%+v, %v), want handler-absent no-token refusal", unwiredPlan, err)
		}
	})

	t.Run("cross-platform legacy-ssh-upgrade selects published channel and allows channel tip", func(t *testing.T) {
		entry := deployTestHost()
		configPath := deployTestConfigPath(t, entry)
		after := time.Date(2026, 9, 27, 12, 5, 0, 0, time.UTC)
		var isAttached atomic.Bool
		var gotSpec sshconn.DeployTargetSpec
		m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			probe: func(_ context.Context, _ hostreg.Host, _ *appwire.Client, _ appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error) {
				return hubcore.HostRuntimeProbe{Version: "v2.0.0", RunningHealthy: true, ProcessStartTime: &after, LaunchPath: entry.EvenerPath, RestartSupported: true}, nil
			},
			clientAttached: func(string) (*appwire.Client, bool) {
				if !isAttached.Load() {
					return nil, false
				}
				return &appwire.Client{}, true
			},
		})
		origChannel := buildinfo.Channel
		t.Cleanup(func() { buildinfo.Channel = origChannel })
		buildinfo.Channel = "snapshot"
		m.cfg.willPush = func(sshconn.Preflight) bool { return false }
		m.cfg.checkChannelTip = func(_ context.Context, channel string) (string, error) {
			if channel != "snapshot" {
				return "", fmt.Errorf("unexpected channel %q", channel)
			}
			return "v2.0.0", nil
		}
		m.cfg.legacyPreflight = func(_ context.Context, host hostreg.Host) (sshconn.Preflight, error) {
			return sshconn.Preflight{Host: host.Name, OS: "darwin", Arch: "arm64", Home: "/Users/ops"}, sshconn.ErrEndpointMigration
		}
		m.cfg.deployHostWithSpec = func(_ context.Context, _ hostreg.Host, facts sshconn.Preflight, _ bool, _ func() error, _ *sshconn.DeploymentJournal, spec sshconn.DeployTargetSpec) (string, sshconn.Preflight, error) {
			gotSpec = spec
			afterFacts := facts
			afterFacts.Version = "v2.0.0"
			afterFacts.HubEndpointSchema = 1
			return entry.EvenerPath, afterFacts, nil
		}
		m.cfg.restartLegacyHostWithResult = func(_ context.Context, _ hostreg.Host, _ sshconn.Preflight, _ func() error) (sshconn.RestartResult, error) {
			return sshconn.RestartResult{TargetVersion: "v2.0.0", StartedAt: after}, nil
		}
		m.cfg.attachUnderGate = func(_ context.Context, _ hostreg.Host, _ hostops.Holder, _ bool) (func() bool, error) {
			isAttached.Store(true)
			return func() bool { return true }, nil
		}
		planned, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name, AllowLegacyUpgrade: true})
		if err != nil || planned.HostPlanPlanned == nil || planned.Plan.Strategy != appwire.HostDeployStrategyLegacySSHUpgrade {
			t.Fatalf("cross-platform legacy Plan = (%+v, %v), want planned legacy-ssh-upgrade", planned, err)
		}
		deployResp, err := m.Deploy(context.Background(), appwire.HostDeployParams{
			Name: entry.Name, Token: planned.Token, OperationID: "op-cross-legacy",
		})
		if err != nil {
			t.Fatalf("Deploy cross-platform legacy: %v", err)
		}
		record := waitOperationState(t, store, deployResp.ID, hostops.StateComplete)
		if record.Result == nil || !record.Result.OK {
			t.Fatalf("cross-platform legacy record = %+v, want OK", record.Result)
		}
		if gotSpec.Channel != "snapshot" || !gotSpec.AllowChannelTip || !gotSpec.SkipOwnerProbe {
			t.Fatalf("cross-platform legacy spec = %+v, want Channel=snapshot AllowChannelTip=true SkipOwnerProbe=true", gotSpec)
		}
	})

	t.Run("resolves custom PREFIX legacy target before checking endpoint schema eligibility", func(t *testing.T) {
		const customTarget = "/opt/custom/bin/evener"
		entry := deployTestHost()
		entry.EvenerPath = "" // unset; Connect already installed schema-1 at ~/.local/bin/evener
		configPath := deployTestConfigPath(t, entry)
		after := time.Date(2026, 9, 27, 12, 10, 0, 0, time.UTC)
		var isAttached atomic.Bool
		var gotTarget string
		customUpgraded := false
		m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			probe: func(_ context.Context, _ hostreg.Host, _ *appwire.Client, _ appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error) {
				return hubcore.HostRuntimeProbe{Version: buildinfo.Version(), RunningHealthy: true, ProcessStartTime: &after, LaunchPath: customTarget, RestartSupported: true}, nil
			},
			clientAttached: func(string) (*appwire.Client, bool) {
				if !isAttached.Load() {
					return nil, false
				}
				return &appwire.Client{}, true
			},
		})
		m.cfg.discoverLegacyTarget = func(_ context.Context, _ hostreg.Host, _ sshconn.Preflight) string {
			return customTarget
		}
		m.cfg.legacyPreflight = func(_ context.Context, host hostreg.Host) (sshconn.Preflight, error) {
			if host.EvenerPath == customTarget {
				if customUpgraded {
					return sshconn.Preflight{Host: host.Name, OS: "linux", Arch: "amd64", Home: "/home/ops", EvenerPath: customTarget, HubEndpointSchema: 1, LaunchCheckKnown: true, Version: buildinfo.Version()}, nil
				}
				return sshconn.Preflight{Host: host.Name, OS: "linux", Arch: "amd64", Home: "/home/ops", EvenerPath: customTarget, HubEndpointSchema: 0, LaunchCheckKnown: true, Version: "oldsha"}, sshconn.ErrEndpointMigration
			}
			// Default ~/.local/bin/evener already speaks schema 1 from an earlier Connect.
			return sshconn.Preflight{Host: host.Name, OS: "linux", Arch: "amd64", Home: "/home/ops", EvenerPath: "/home/ops/.local/bin/evener", HubEndpointSchema: 1, LaunchCheckKnown: true, Version: buildinfo.Version()}, nil
		}
		m.cfg.deployHostWithSpec = func(_ context.Context, _ hostreg.Host, facts sshconn.Preflight, _ bool, _ func() error, _ *sshconn.DeploymentJournal, spec sshconn.DeployTargetSpec) (string, sshconn.Preflight, error) {
			gotTarget = spec.TargetPath
			afterFacts := facts
			afterFacts.Version = buildinfo.Version()
			afterFacts.HubEndpointSchema = 1
			return spec.TargetPath, afterFacts, nil
		}
		m.cfg.restartLegacyHostWithResult = func(_ context.Context, _ hostreg.Host, _ sshconn.Preflight, _ func() error) (sshconn.RestartResult, error) {
			return sshconn.RestartResult{TargetVersion: buildinfo.Version(), StartedAt: after}, nil
		}
		m.cfg.attachUnderGate = func(_ context.Context, _ hostreg.Host, _ hostops.Holder, _ bool) (func() bool, error) {
			isAttached.Store(true)
			return func() bool { return true }, nil
		}

		planned, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name, AllowLegacyUpgrade: true})
		if err != nil || planned.HostPlanPlanned == nil || planned.Plan.Strategy != appwire.HostDeployStrategyLegacySSHUpgrade || planned.Plan.TargetPath != customTarget {
			t.Fatalf("custom PREFIX legacy Plan = (%+v, %v), want planned legacy-ssh-upgrade targeting %q", planned, err, customTarget)
		}
		deployResp, err := m.Deploy(context.Background(), appwire.HostDeployParams{
			Name: entry.Name, Token: planned.Token, OperationID: "op-custom-prefix-legacy",
		})
		if err != nil {
			t.Fatalf("Deploy custom PREFIX legacy: %v", err)
		}
		record := waitOperationState(t, store, deployResp.ID, hostops.StateComplete)
		if record.Result == nil || !record.Result.OK || gotTarget != customTarget {
			t.Fatalf("custom PREFIX legacy record = (%+v, target=%q), want OK targeting %q", record.Result, gotTarget, customTarget)
		}

		// When the discovered custom PREFIX target itself already speaks schema 1,
		// legacy planning must still refuse in favor of ordinary Deploy.
		m.cfg.opsWG.Wait()
		isAttached.Store(false)
		customUpgraded = true
		refused, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name, AllowLegacyUpgrade: true})
		if err != nil || refused.HostPlanNoToken == nil || refused.StaleFacts.Reason != appwire.HostPlanReasonUnattached {
			t.Fatalf("upgraded custom PREFIX legacy Plan = (%+v, %v), want host-unattached refusal", refused, err)
		}
	})

	t.Run("fresh host with missing executable is refused by legacy plan and deploy revalidation while custom PREFIX remains discoverable", func(t *testing.T) {
		// (a) Genuinely fresh host (ExecutableMissing, no discovered legacy binary): Plan refuses to Connect provisioning.
		freshEntry := deployTestHost()
		freshEntry.EvenerPath = ""
		freshCfg := deployTestConfigPath(t, freshEntry)
		mFresh, _, _ := deployTestHub(t, freshCfg, []hostreg.Host{freshEntry}, deploySeams{
			clientAttached: func(string) (*appwire.Client, bool) { return nil, false },
		})
		mFresh.cfg.discoverLegacyTarget = func(_ context.Context, _ hostreg.Host, _ sshconn.Preflight) string { return "" }
		mFresh.cfg.legacyPreflight = func(_ context.Context, host hostreg.Host) (sshconn.Preflight, error) {
			return sshconn.Preflight{Host: host.Name, OS: "linux", Arch: "amd64", Home: "/home/ops", ExecutableMissing: true}, nil
		}
		freshPlan, err := mFresh.Plan(context.Background(), appwire.HostPlanParams{Name: freshEntry.Name, AllowLegacyUpgrade: true})
		if err != nil || freshPlan.HostPlanNoToken == nil || freshPlan.StaleFacts.Reason != appwire.HostPlanReasonUnattached {
			t.Fatalf("fresh host legacy Plan = (%+v, %v), want host-unattached refusal", freshPlan, err)
		}

		// (b) Executable disappears between legacy Plan and Confirm Deploy: Deploy revalidation refuses.
		vanishEntry := deployTestHost()
		vanishCfg := deployTestConfigPath(t, vanishEntry)
		mVanish, _, _ := deployTestHub(t, vanishCfg, []hostreg.Host{vanishEntry}, deploySeams{
			clientAttached: func(string) (*appwire.Client, bool) { return nil, false },
		})
		vanished := false
		mVanish.cfg.legacyPreflight = func(_ context.Context, host hostreg.Host) (sshconn.Preflight, error) {
			if vanished {
				return sshconn.Preflight{Host: host.Name, OS: "linux", Arch: "amd64", Home: "/home/ops", ExecutableMissing: true}, nil
			}
			return sshconn.Preflight{Host: host.Name, OS: "linux", Arch: "amd64", Home: "/home/ops", EvenerPath: host.EvenerPath, HubEndpointSchema: 0, LaunchCheckKnown: true, Version: "oldsha"}, sshconn.ErrEndpointMigration
		}
		vanishPlan, err := mVanish.Plan(context.Background(), appwire.HostPlanParams{Name: vanishEntry.Name, AllowLegacyUpgrade: true})
		if err != nil || vanishPlan.HostPlanPlanned == nil {
			t.Fatalf("vanish legacy Plan = (%+v, %v), want planned", vanishPlan, err)
		}
		vanished = true
		if _, err := mVanish.Deploy(context.Background(), appwire.HostDeployParams{
			Name: vanishEntry.Name, Token: vanishPlan.Token, OperationID: "op-vanished-legacy",
		}); err == nil {
			t.Fatal("Deploy accepted legacy token after executable disappeared on detached host")
		}

		// (c) Default preflight returns ExecutableMissing, but running custom PREFIX legacy binary is discovered.
		const customTarget = "/opt/custom/bin/evener"
		customEntry := deployTestHost()
		customEntry.EvenerPath = ""
		customCfg := deployTestConfigPath(t, customEntry)
		mCustom, _, _ := deployTestHub(t, customCfg, []hostreg.Host{customEntry}, deploySeams{
			clientAttached: func(string) (*appwire.Client, bool) { return nil, false },
		})
		mCustom.cfg.discoverLegacyTarget = func(_ context.Context, _ hostreg.Host, _ sshconn.Preflight) string {
			return customTarget
		}
		mCustom.cfg.legacyPreflight = func(_ context.Context, host hostreg.Host) (sshconn.Preflight, error) {
			if host.EvenerPath == customTarget {
				return sshconn.Preflight{Host: host.Name, OS: "linux", Arch: "amd64", Home: "/home/ops", EvenerPath: customTarget, HubEndpointSchema: 0, LaunchCheckKnown: true, Version: "oldsha"}, sshconn.ErrEndpointMigration
			}
			return sshconn.Preflight{Host: host.Name, OS: "linux", Arch: "amd64", Home: "/home/ops", ExecutableMissing: true}, nil
		}
		customPlan, err := mCustom.Plan(context.Background(), appwire.HostPlanParams{Name: customEntry.Name, AllowLegacyUpgrade: true})
		if err != nil || customPlan.HostPlanPlanned == nil || customPlan.Plan.TargetPath != customTarget {
			t.Fatalf("custom PREFIX with missing default legacy Plan = (%+v, %v), want planned targeting %q", customPlan, err, customTarget)
		}
	})

	t.Run("refuses detached host with newer hub_endpoint_schema on same AppWire protocol before admitting or writing", func(t *testing.T) {
		entry := deployTestHost()
		cfg := deployTestConfigPath(t, entry)
		m, _, _ := deployTestHub(t, cfg, []hostreg.Host{entry}, deploySeams{
			clientAttached: func(string) (*appwire.Client, bool) { return nil, false },
		})
		newerSchema := false
		m.cfg.legacyPreflight = func(_ context.Context, host hostreg.Host) (sshconn.Preflight, error) {
			if newerSchema {
				return sshconn.Preflight{
					Host: host.Name, OS: "linux", Arch: "amd64", Home: "/home/ops",
					EvenerPath: host.EvenerPath, Protocol: appwire.ProtocolVersion,
					HubEndpointSchema: 99, LaunchCheckKnown: true, Version: "future-build",
				}, sshconn.ErrEndpointMigration
			}
			return sshconn.Preflight{
				Host: host.Name, OS: "linux", Arch: "amd64", Home: "/home/ops",
				EvenerPath: host.EvenerPath, Protocol: appwire.ProtocolVersion,
				HubEndpointSchema: 0, LaunchCheckKnown: true, Version: "oldsha",
			}, sshconn.ErrEndpointMigration
		}

		// Plan must refuse when target reports a newer endpoint schema alongside ErrEndpointMigration.
		newerSchema = true
		refused, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name, AllowLegacyUpgrade: true})
		if err != nil || refused.HostPlanNoToken == nil || refused.StaleFacts.Reason != appwire.HostPlanReasonRefreshFailed {
			t.Fatalf("newer-schema legacy Plan = (%+v, %v), want refresh-failed no-token refusal", refused, err)
		}

		// Deploy revalidation must also refuse if the target upgrades to a newer schema between Plan and Deploy.
		newerSchema = false
		planned, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name, AllowLegacyUpgrade: true})
		if err != nil || planned.HostPlanPlanned == nil {
			t.Fatalf("pre-endpoint legacy Plan = (%+v, %v), want planned", planned, err)
		}
		newerSchema = true
		if _, err := m.Deploy(context.Background(), appwire.HostDeployParams{
			Name: entry.Name, Token: planned.Token, OperationID: "op-newer-schema-window",
		}); err == nil {
			t.Fatal("Deploy accepted legacy token after target upgraded to a newer hub_endpoint_schema")
		}
	})

	t.Run("end-to-end detached legacy upgrade through real sshconn.Manager replaces predecessor and verifies reattached successor", func(t *testing.T) {
		sha, dirty, channel := buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel
		t.Cleanup(func() { buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel = sha, dirty, channel })
		buildinfo.GitSHA, buildinfo.GitDirty, buildinfo.Channel = "legacye2e1", "", ""

		host := deployTestHost()
		host.EvenerPath = "" // let real DiscoverLegacyRunningTarget resolve /opt/evener/bin/evener from systemd
		registry, err := hostreg.New([]hostreg.Host{host})
		if err != nil {
			t.Fatal(err)
		}
		store, err := hostops.Open(hostops.StorePath(t.TempDir()), hostops.RetentionPolicy{})
		if err != nil {
			t.Fatal(err)
		}
		runner := &restartRecoveryRunner{
			diskVersion:           "oldlegacy0",
			runningVersion:        "oldlegacy0",
			startedAt:             restartStartA,
			acknowledgeFirstWrite: true,
			legacyPredecessor:     true,
		}
		manager := sshconn.New(registry, sshconn.Options{
			Runner: runner,
			Stderr: io.Discard,
			BuildBinary: func(_ context.Context, _, _, outPath string) error {
				return os.WriteFile(outPath, []byte(buildinfo.Version()), 0o755)
			},
		})
		t.Cleanup(func() { _ = manager.Close() })
		m := newHubHostManager(nil, manager, hubcore.WebConfig{
			RemoteHostOpsStore: store,
			HubBootID:          "legacy-e2e-boot",
		}, deployTestConfigPath(t, host), registry, testLogger(t))
		t.Cleanup(func() { m.ShutdownHostOperations(operationsShutdownTimeout) })

		// Step 1: Plan through real sshconn.Manager preflight + running-process discovery.
		planned, err := m.Plan(t.Context(), appwire.HostPlanParams{Name: host.Name, AllowLegacyUpgrade: true})
		if err != nil || planned.HostPlanPlanned == nil {
			t.Fatalf("real legacy Plan = (%+v, %v), want planned", planned, err)
		}
		if planned.Plan.Strategy != appwire.HostDeployStrategyLegacySSHUpgrade || planned.Plan.TargetPath != "/opt/evener/bin/evener" {
			t.Fatalf("real legacy Plan fields = %+v, want legacy-ssh-upgrade targeting /opt/evener/bin/evener", planned.Plan)
		}

		// Step 2: Confirm Deploy through real DeployForOperationWithSpec + RestartLegacyWithResultForOperation + AttachUnderGate + probeBridge.
		deployResp, err := m.Deploy(t.Context(), appwire.HostDeployParams{
			Name: host.Name, Token: planned.Token, OperationID: "op-real-legacy-e2e",
		})
		if err != nil {
			t.Fatalf("real legacy Deploy admission: %v", err)
		}
		m.cfg.opsWG.Wait()
		assertRestartRecoveryRecord(t, store, deployResp.ID, hostops.StateComplete)

		runner.mu.Lock()
		writes, restarts, afterProbes := runner.writes, runner.restarts, runner.afterProbes
		gotVersion, gotStart := runner.runningVersion, runner.startedAt
		epochs := len(runner.probeEpochs)
		runner.mu.Unlock()

		if writes != 1 || restarts != 1 || afterProbes < 1 || epochs < 1 {
			t.Fatalf("real legacy effects: writes=%d restarts=%d afterProbes=%d epochs=%d, want 1/1/>=1/>=1", writes, restarts, afterProbes, epochs)
		}
		if gotVersion != buildinfo.Version() || gotStart == restartStartA || gotStart == "" {
			t.Fatalf("reattached successor identity: version=%q startedAt=%q, want version=%q and fresh start time", gotVersion, gotStart, buildinfo.Version())
		}
		if !manager.Attached(host.Name) {
			t.Fatal("host is not attached after real legacy SSH upgrade")
		}
	})

	t.Run("attached v0.3.15 host supporting running probe but omitting hub_endpoint_schema surfaces endpoint-migration and completes legacy upgrade", func(t *testing.T) {
		entry := deployTestHost()
		configPath := deployTestConfigPath(t, entry)
		before := time.Date(2026, 9, 27, 12, 0, 0, 0, time.UTC)
		after := time.Date(2026, 9, 27, 12, 10, 0, 0, time.UTC)
		upgraded := false
		m, store, _ := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{
			probe: func(_ context.Context, _ hostreg.Host, _ *appwire.Client, _ appwire.FencingEpoch) (hubcore.HostRuntimeProbe, error) {
				if upgraded {
					return hubcore.HostRuntimeProbe{Version: buildinfo.Version(), RunningHealthy: true, ProcessStartTime: &after, LaunchPath: entry.EvenerPath, RestartSupported: true}, nil
				}
				// v0.3.15 serves evener/host/running while omitting hub_endpoint_schema.
				return hubcore.HostRuntimeProbe{Version: "oldsha", RunningHealthy: true, ProcessStartTime: &before}, nil
			},
			clientAttached: func(string) (*appwire.Client, bool) { return &appwire.Client{}, true },
		})
		m.cfg.planFacts = func(_ context.Context, host hostreg.Host) (hubcore.HostPlanFacts, error) {
			if upgraded {
				return hostPlanFactsFromPreflight(host, sshconn.Preflight{
					Host: host.Name, OS: "linux", Arch: "amd64", Home: "/home/ops",
					EvenerPath: host.EvenerPath, HubEndpointSchema: 1, LaunchCheckKnown: true, Version: buildinfo.Version(),
				}, after), nil
			}
			return hubcore.HostPlanFacts{}, sshconn.ErrEndpointMigration
		}
		targetUpgradedOnDisk := false
		m.cfg.legacyPreflight = func(_ context.Context, host hostreg.Host) (sshconn.Preflight, error) {
			if targetUpgradedOnDisk {
				return sshconn.Preflight{Host: host.Name, OS: "linux", Arch: "amd64", Home: "/home/ops", EvenerPath: host.EvenerPath, HubEndpointSchema: 1, LaunchCheckKnown: true, Version: buildinfo.Version()}, nil
			}
			return sshconn.Preflight{Host: host.Name, OS: "linux", Arch: "amd64", Home: "/home/ops", EvenerPath: host.EvenerPath, HubEndpointSchema: 0, LaunchCheckKnown: true, Version: "oldsha"}, sshconn.ErrEndpointMigration
		}
		m.cfg.deployHostWithSpec = func(_ context.Context, _ hostreg.Host, facts sshconn.Preflight, _ bool, _ func() error, _ *sshconn.DeploymentJournal, _ sshconn.DeployTargetSpec) (string, sshconn.Preflight, error) {
			afterFacts := facts
			afterFacts.Version = buildinfo.Version()
			afterFacts.HubEndpointSchema = 1
			return entry.EvenerPath, afterFacts, nil
		}
		m.cfg.restartLegacyHostWithResult = func(_ context.Context, _ hostreg.Host, _ sshconn.Preflight, _ func() error) (sshconn.RestartResult, error) {
			upgraded = true
			return sshconn.RestartResult{TargetVersion: buildinfo.Version(), StartedAt: after}, nil
		}
		m.cfg.attachUnderGate = func(_ context.Context, _ hostreg.Host, _ hostops.Holder, _ bool) (func() bool, error) {
			return func() bool { return true }, nil
		}

		// Standard Plan without opt-in surfaces typed endpoint-migration arm.
		ordinary, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name})
		if err != nil || ordinary.HostPlanNoToken == nil || ordinary.StaleFacts.Reason != appwire.HostPlanReasonEndpointMigration || !ordinary.StaleFacts.Attached {
			t.Fatalf("attached v0.3.15 ordinary Plan = (%+v, %v), want attached endpoint-migration no-token", ordinary, err)
		}

		// Explicit legacy Plan mints token even while attached.
		planned, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name, AllowLegacyUpgrade: true})
		if err != nil || planned.HostPlanPlanned == nil || planned.Plan.Strategy != appwire.HostDeployStrategyLegacySSHUpgrade {
			t.Fatalf("attached v0.3.15 legacy Plan = (%+v, %v), want planned legacy-ssh-upgrade", planned, err)
		}

		// Confirm Deploy revalidates target schema under gate (accepting working running probe when disk is still schema 0).
		deployResp, err := m.Deploy(context.Background(), appwire.HostDeployParams{
			Name: entry.Name, Token: planned.Token, OperationID: "op-attached-v0315",
		})
		if err != nil {
			t.Fatalf("attached v0.3.15 legacy Deploy admission: %v", err)
		}
		record := waitOperationState(t, store, deployResp.ID, hostops.StateComplete)
		if record.Result == nil || !record.Result.OK {
			t.Fatalf("attached v0.3.15 legacy record = %+v, want OK", record.Result)
		}

		// If disk upgrades to schema 1 before Confirm Deploy while running probe works, Deploy must refuse in favor of ordinary Deploy.
		m.cfg.opsWG.Wait()
		upgraded = false
		planned2, err := m.Plan(context.Background(), appwire.HostPlanParams{Name: entry.Name, AllowLegacyUpgrade: true})
		if err != nil || planned2.HostPlanPlanned == nil {
			t.Fatalf("second attached v0.3.15 legacy Plan = (%+v, %v), want planned", planned2, err)
		}
		targetUpgradedOnDisk = true
		if _, err := m.Deploy(context.Background(), appwire.HostDeployParams{
			Name: entry.Name, Token: planned2.Token, OperationID: "op-attached-already-schema1",
		}); err == nil {
			t.Fatal("Deploy accepted legacy token for attached host after disk already carried schema 1 alongside working running probe")
		}
	})
}
