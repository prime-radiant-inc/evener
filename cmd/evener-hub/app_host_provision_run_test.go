package hub

// evener/host/provision/run tests (spec §8): the admission half of a durable
// provisioning run. They pin the validation refusals, dedup-first replay
// against a held gate, the remnant and gate fences, the detached refusal that
// creates no record, and the worker's controller-lifetime execution shell —
// an RPC cancellation must not reach it, and a controller shutdown must settle
// the record `interrupted` while preserving the report already flushed.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostops"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostprovision"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

// provisionRunFixture is the controller half of a run call: a live host
// registry, a durable operation store, a per-host gate, and the attached-only
// seams the admission reads.
type provisionRunFixture struct {
	provisioner *hubHostProvisioner
	manager     *hubHostManager
	store       *hostops.Store
	entry       hostreg.Host
}

func newProvisionRunFixture(t *testing.T, online bool) *provisionRunFixture {
	t.Helper()
	entry := planTestHost()
	entry.Generation = 7
	entry.IncarnationID = "inc-7"

	source := appsource.NewRemoteHubSource(entry.Name, entry.Roots, func(context.Context, string) (*appwire.Client, error) {
		return nil, appwire.Unavailable("the fixture never dials")
	})
	source.SetHostOnline(func() bool { return online })
	sources := appsource.NewRegistry()
	sources.Add(source)

	registry, err := hostreg.New([]hostreg.Host{entry})
	if err != nil {
		t.Fatalf("hostreg.New: %v", err)
	}
	store, err := hostops.Open(hostops.StorePath(t.TempDir()), hostops.RetentionPolicy{})
	if err != nil {
		t.Fatalf("hostops.Open: %v", err)
	}
	configPath := filepath.Join(t.TempDir(), "hub.toml")
	if err := os.WriteFile(configPath, []byte(planTestHubTOML([]hostreg.Host{entry})), 0o600); err != nil {
		t.Fatalf("write hub.toml: %v", err)
	}
	manager := newHubHostManager(sources, nil, hubcore.WebConfig{
		RemoteHostRegistry:   registry,
		RemoteHostOpsStore:   store,
		RemoteHostConfigPath: configPath,
		RemoteHostClientIfAttached: func(string) (*appwire.Client, bool) {
			if !online {
				return nil, false
			}
			return &appwire.Client{}, true
		},
		HubBootID: "test-boot",
	}, configPath, registry, nil)
	admin := newHubHostAdminController(newRecordingBroadcaster(), registry, sources)
	// The admission tests exercise the run's fences, not the six-step worker;
	// a no-op worker keeps their background record on the lifecycle shape they
	// assert. The worker itself is covered by the TestProvisionWorker_ tests.
	manager.testOnlyProvisionWork = func(context.Context, string) {}
	return &provisionRunFixture{
		provisioner: &hubHostProvisioner{hosts: manager, admin: admin},
		manager:     manager,
		store:       store,
		entry:       entry,
	}
}

// provisionRunParams is one well-formed run request for the fixture host.
func provisionRunParams(operationID string) appwire.HostProvisionRunParams {
	return appwire.HostProvisionRunParams{
		Name:          "m4",
		OperationID:   operationID,
		Generation:    7,
		IncarnationID: "inc-7",
		Selections: []appwire.ProvisionSelection{
			{ID: "provider:lunaroute"},
			{ID: "marketplace:m", Overwrite: true},
		},
	}
}

// awaitProvisionSignal bounds a wait on a worker seam so a regression fails
// the test instead of hanging it.
func awaitProvisionSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// waitHostGateReleased polls the host gate until it is free: the worker
// releases it after it settles the record, so a state check alone does not
// order the release before this assertion.
func waitHostGateReleased(t *testing.T, gate hostops.Gate, host string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		release, err := gate.TryAcquire(host, hostops.Holder{
			Kind: hostops.HolderManager, Activity: "test",
		})
		if err == nil {
			release()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the provisioning worker still holds the host gate: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func waitProvisionGateReleased(t *testing.T, fixture *provisionRunFixture) {
	t.Helper()
	waitHostGateReleased(t, fixture.manager.cfg.gate, fixture.entry.Name)
}

func waitPlanGateReleased(t *testing.T, fixture *provisionPlanFixture) {
	t.Helper()
	waitHostGateReleased(t, fixture.manager.cfg.gate, fixture.hostEntry.Name)
}

// TestProvisionRun_ValidationAndDedupReplay pins the admission refusals and
// dedup-first: malformed requests are InvalidParams and record nothing, while
// repeating one client operation ID — even with a stale pair — returns the
// existing record without acquiring the held gate or creating a second.
func TestProvisionRun_ValidationAndDedupReplay(t *testing.T) {
	fixture := newProvisionRunFixture(t, true)
	for _, tc := range []struct {
		name   string
		mutate func(*appwire.HostProvisionRunParams)
	}{
		{"empty name", func(p *appwire.HostProvisionRunParams) { p.Name = "  " }},
		{"missing operation id", func(p *appwire.HostProvisionRunParams) { p.OperationID = "" }},
		{"oversized operation id", func(p *appwire.HostProvisionRunParams) { p.OperationID = string(make([]byte, 129)) }},
		{"zero generation", func(p *appwire.HostProvisionRunParams) { p.Generation = 0 }},
		{"empty incarnation id", func(p *appwire.HostProvisionRunParams) { p.IncarnationID = " " }},
		{"no selections", func(p *appwire.HostProvisionRunParams) { p.Selections = nil }},
		{"empty selection id", func(p *appwire.HostProvisionRunParams) {
			p.Selections = []appwire.ProvisionSelection{{ID: "provider:lunaroute"}, {ID: " "}}
		}},
		{"duplicate selection ids", func(p *appwire.HostProvisionRunParams) {
			p.Selections = []appwire.ProvisionSelection{{ID: "provider:lunaroute"}, {ID: " provider:lunaroute "}}
		}},
		{"unknown host", func(p *appwire.HostProvisionRunParams) { p.Name = "ghost" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			params := provisionRunParams("op-validation-" + tc.name)
			tc.mutate(&params)
			if _, err := fixture.provisioner.Run(context.Background(), params); err == nil {
				t.Fatal("Run accepted a malformed request, want InvalidParams")
			} else {
				assertWireCode(t, err, appwire.CodeInvalidParams)
			}
		})
	}
	if records := fixture.store.Records(); len(records) != 0 {
		t.Fatalf("refused admissions created %d records, want none: %+v", len(records), records)
	}

	first, err := fixture.provisioner.Run(context.Background(), provisionRunParams("op-replay"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if first.ID == "" || first.ClientOperationID != "op-replay" || first.State != appwire.OperationStatePending {
		t.Fatalf("run response = %+v, want a fresh pending record echoing op-replay", first)
	}
	waitOperationState(t, fixture.store, first.ID, hostops.StateComplete)
	waitProvisionGateReleased(t, fixture)

	// A replay is answered before the gate, so a held gate cannot turn it into
	// a busy refusal, and a stale pair cannot turn it into a stale refusal.
	release, err := fixture.manager.cfg.gate.TryAcquire(fixture.entry.Name, hostops.Holder{
		Kind: hostops.HolderOperation, OperationID: "00000000000000000042",
	})
	if err != nil {
		t.Fatalf("hold the host gate for the replay: %v", err)
	}
	defer release()
	stale := provisionRunParams("op-replay")
	stale.Generation = 99
	stale.IncarnationID = "inc-99"
	replay, err := fixture.provisioner.Run(context.Background(), stale)
	if err != nil {
		t.Fatalf("dedup replay with a held gate refused: %v", err)
	}
	if replay.ID != first.ID || replay.ClientOperationID != first.ClientOperationID {
		t.Fatalf("replay = %+v, want the existing record %+v", replay, first)
	}
	if got := len(fixture.store.Records()); got != 1 {
		t.Fatalf("the replay created a second record: %d records, want 1", got)
	}
}

// TestProvisionRun_RespectsRemnantFenceAndHostGate pins §8.1's fences: an open
// teardown remnant is `remnant-open`, a held gate is the typed busy arm for its
// holder class, and a detached host is refused with no record created.
func TestProvisionRun_RespectsRemnantFenceAndHostGate(t *testing.T) {
	t.Run("remnant", func(t *testing.T) {
		fixture := newProvisionRunFixture(t, true)
		remnantID := seedOpenRemnant(t, fixture.manager, fixture.entry.Name)
		_, err := fixture.provisioner.Run(context.Background(), provisionRunParams("op-remnant"))
		info, data, code := deployWireInfo(t, err)
		if info != appwire.ErrorRemnantOpen || code != appwire.CodeConflict {
			t.Fatalf("remnant refusal = (%q, code %d), want (%q, %d)", info, code, appwire.ErrorRemnantOpen, appwire.CodeConflict)
		}
		var got string
		if uerr := json.Unmarshal(data["remnantId"], &got); uerr != nil || got != remnantID {
			t.Fatalf("remnantId = %q (%v), want %q", got, uerr, remnantID)
		}
		if records := fixture.store.Records(); len(records) != 0 {
			t.Fatalf("the remnant refusal created records: %+v", records)
		}
	})

	t.Run("busy operation", func(t *testing.T) {
		fixture := newProvisionRunFixture(t, true)
		release, err := fixture.manager.cfg.gate.TryAcquire(fixture.entry.Name, hostops.Holder{
			Kind: hostops.HolderOperation, OperationID: "00000000000000000042",
		})
		if err != nil {
			t.Fatalf("hold the host gate: %v", err)
		}
		defer release()
		_, err = fixture.provisioner.Run(context.Background(), provisionRunParams("op-busy-operation"))
		info, _, code := deployWireInfo(t, err)
		if info != appwire.ErrorHostBusyOperation || code != appwire.CodeConflict {
			t.Fatalf("busy refusal = (%q, code %d), want (%q, %d)", info, code, appwire.ErrorHostBusyOperation, appwire.CodeConflict)
		}
		if records := fixture.store.Records(); len(records) != 0 {
			t.Fatalf("the busy refusal created records: %+v", records)
		}
	})

	t.Run("busy transient", func(t *testing.T) {
		fixture := newProvisionRunFixture(t, true)
		release, err := fixture.manager.cfg.gate.TryAcquire(fixture.entry.Name, hostops.Holder{
			Kind: hostops.HolderManager, Activity: "attach",
		})
		if err != nil {
			t.Fatalf("hold the host gate: %v", err)
		}
		defer release()
		_, err = fixture.provisioner.Run(context.Background(), provisionRunParams("op-busy-transient"))
		info, _, code := deployWireInfo(t, err)
		if info != appwire.ErrorHostBusyTransient || code != appwire.CodeConflict {
			t.Fatalf("busy refusal = (%q, code %d), want (%q, %d)", info, code, appwire.ErrorHostBusyTransient, appwire.CodeConflict)
		}
		if records := fixture.store.Records(); len(records) != 0 {
			t.Fatalf("the busy refusal created records: %+v", records)
		}
	})

	t.Run("detached", func(t *testing.T) {
		fixture := newProvisionRunFixture(t, false)
		_, err := fixture.provisioner.Run(context.Background(), provisionRunParams("op-detached"))
		info, _, code := deployWireInfo(t, err)
		if info != appwire.ErrorHostDetached || code != appwire.CodeUnavailable {
			t.Fatalf("detached refusal = (%q, code %d), want (%q, %d)", info, code, appwire.ErrorHostDetached, appwire.CodeUnavailable)
		}
		if records := fixture.store.Records(); len(records) != 0 {
			t.Fatalf("the detached refusal created records: %+v", records)
		}
	})
}

// TestProvisionRun_StaleBindingRefused pins that a request whose (generation,
// incarnationId) pair does not name the live registration is a stale-entry
// refusal, never a fresh operation on the wrong host identity.
func TestProvisionRun_StaleBindingRefused(t *testing.T) {
	fixture := newProvisionRunFixture(t, true)
	stale := provisionRunParams("op-stale")
	stale.Generation = 6
	stale.IncarnationID = "inc-6"
	_, err := fixture.provisioner.Run(context.Background(), stale)
	info, _, code := deployWireInfo(t, err)
	if info != appwire.ErrorStaleEntry || code != appwire.CodeConflict {
		t.Fatalf("stale refusal = (%q, code %d), want (%q, %d)", info, code, appwire.ErrorStaleEntry, appwire.CodeConflict)
	}
	if records := fixture.store.Records(); len(records) != 0 {
		t.Fatalf("the stale refusal created records: %+v", records)
	}
}

// TestProvisionRun_SurvivesRPCContextCancellation pins the worker lifetime:
// the RPC's context is cancelled after Run returned, and the worker — running
// under the controller-lifetime context — still settles the record `complete`
// and releases the gate.
func TestProvisionRun_SurvivesRPCContextCancellation(t *testing.T) {
	fixture := newProvisionRunFixture(t, true)
	started := make(chan struct{})
	releaseWorker := make(chan struct{})
	fixture.manager.testOnlyProvisionWork = func(context.Context, string) {
		close(started)
		<-releaseWorker
	}

	ctx, cancel := context.WithCancel(context.Background())
	resp, err := fixture.provisioner.Run(ctx, provisionRunParams("op-cancel-rpc"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	awaitProvisionSignal(t, started, "the provisioning worker to start")
	cancel()
	close(releaseWorker)

	waitOperationState(t, fixture.store, resp.ID, hostops.StateComplete)
	waitProvisionGateReleased(t, fixture)
}

// TestProvisionRun_ControllerShutdownMarksInterrupted pins the controller
// shutdown half: cancelling the controller-lifetime context settles an
// in-flight record `interrupted` while preserving the provision report the
// worker already flushed, and the gate is released.
func TestProvisionRun_ControllerShutdownMarksInterrupted(t *testing.T) {
	fixture := newProvisionRunFixture(t, true)
	flushed := make(chan struct{})
	report := &appwire.ProvisionReport{
		Added: 1,
		Items: []appwire.ProvisionItemResult{{
			ID:       "provider:lunaroute",
			Category: appwire.ProvisionCategoryProviders,
			Label:    "lunaroute",
			Action:   appwire.ProvisionResultAdded,
		}},
	}
	fixture.manager.testOnlyProvisionWork = func(ctx context.Context, id string) {
		if _, err := fixture.store.Transition(id, hostops.StateRunning, func(record *hostops.Record) {
			record.Provision = report
		}); err != nil {
			t.Errorf("flush the provision report: %v", err)
		}
		close(flushed)
		<-ctx.Done()
	}

	resp, err := fixture.provisioner.Run(context.Background(), provisionRunParams("op-shutdown"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	awaitProvisionSignal(t, flushed, "the worker to flush its report")
	fixture.manager.ShutdownHostOperations(5 * time.Second)

	record := waitOperationState(t, fixture.store, resp.ID, hostops.StateInterrupted)
	if !reflect.DeepEqual(record.Provision, report) {
		t.Fatalf("interrupted record report = %+v, want the flushed %+v", record.Provision, report)
	}
	waitProvisionGateReleased(t, fixture)
}

// TestProvisionRun_RefusesBridgeOrigin pins the controller-local admission:
// a request a peer hub forwarded over its attach bridge is refused before any
// host is read or any record is written.
func TestProvisionRun_RefusesBridgeOrigin(t *testing.T) {
	m := testHostManager([]hostreg.Host{{Name: "m4", SSH: "m4.example"}}, nil)
	ctx := withHostRoutingOrigin(context.Background(), hostRoutingOriginBridge)
	if _, err := (&hubHostProvisioner{hosts: m}).Run(ctx, provisionRunParams("op-bridge")); err == nil {
		t.Fatal("bridge-originated Run accepted, want InvalidParams")
	} else {
		assertWireCode(t, err, appwire.CodeInvalidParams)
	}
	if got := len(m.cfg.hosts.All()); got != 1 {
		t.Fatalf("the refused bridge run mutated the host set: %d hosts, want 1", got)
	}
}

// newProvisionWorkerFixture is a plan fixture wired to a durable operation
// store, so the ordered worker can be exercised through the real admission
// path and its record read back from disk.
func newProvisionWorkerFixture(
	t *testing.T, handle func(method string, params json.RawMessage) hostAdminReply,
) (*provisionPlanFixture, string) {
	t.Helper()
	client, calls, _ := newScriptedAdminClient(t, handle)
	return newProvisionWorkerStoreFixture(t, client, calls)
}

// newProvisionWorkerStoreFixture is the worker fixture over a caller-scripted
// remote client, so a test that holds one request can still be answered for
// the requests after it.
func newProvisionWorkerStoreFixture(
	t *testing.T, client *appwire.Client, calls func() []hostAdminCall,
) (*provisionPlanFixture, string) {
	t.Helper()
	var storePath string
	fixture := newProvisionPlanFixtureWithRemote(t, true, client, calls, nil,
		func(cfg *hubcore.WebConfig, f *provisionPlanFixture) {
			storePath = hostops.StorePath(t.TempDir())
			store, err := hostops.Open(storePath, hostops.RetentionPolicy{})
			if err != nil {
				t.Fatalf("hostops.Open: %v", err)
			}
			cfg.RemoteHostOpsStore = store
			cfg.HubBootID = "test-boot"
			f.store = store
		})
	fixture.storePath = storePath
	return fixture, storePath
}

// runProvisionSelections admits one worker run and waits for its terminal
// state.
func runProvisionSelections(
	t *testing.T, fixture *provisionPlanFixture, operationID string, selections []appwire.ProvisionSelection,
) hostops.Record {
	t.Helper()
	resp, err := fixture.provisioner.Run(context.Background(), appwire.HostProvisionRunParams{
		Name:          fixture.hostEntry.Name,
		OperationID:   operationID,
		Generation:    fixture.hostEntry.Generation,
		IncarnationID: fixture.hostEntry.IncarnationID,
		Selections:    selections,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return waitProvisionTerminal(t, fixture.store, resp.ID)
}

func waitProvisionTerminal(t *testing.T, store *hostops.Store, id string) hostops.Record {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		record, ok := store.Record(id)
		if ok {
			switch record.State {
			case hostops.StateComplete, hostops.StateFailed, hostops.StateInterrupted:
				return record
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("provision operation %s did not settle; last record = %+v", id, record)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func workerResult(id string, category appwire.ProvisionCategory, label string, action appwire.ProvisionResultAction) appwire.ProvisionItemResult {
	return appwire.ProvisionItemResult{ID: id, Category: category, Label: label, Action: action}
}

// methodIndex is the first call index for method, or -1.
func methodIndex(calls []hostAdminCall, method string) int {
	for i, call := range calls {
		if call.method == method {
			return i
		}
	}
	return -1
}

// assertCountsMatchItems pins the report's invariant: aggregate counts equal
// the per-item outcomes.
func assertCountsMatchItems(t *testing.T, report *appwire.ProvisionReport) {
	t.Helper()
	if report == nil {
		t.Fatal("the provision record carries no report")
	}
	counts := map[appwire.ProvisionResultAction]int{}
	for _, item := range report.Items {
		counts[item.Action]++
	}
	if report.Added != counts[appwire.ProvisionResultAdded] ||
		report.Updated != counts[appwire.ProvisionResultUpdated] ||
		report.Unchanged != counts[appwire.ProvisionResultUnchanged] ||
		report.Skipped != counts[appwire.ProvisionResultSkipped] ||
		report.Failed != counts[appwire.ProvisionResultFailed] ||
		report.ActionNeeded != counts[appwire.ProvisionResultActionNeeded] {
		t.Fatalf("aggregate counts do not match the items: %+v", report)
	}
}

func recordItem(t *testing.T, report *appwire.ProvisionReport, id string) appwire.ProvisionItemResult {
	t.Helper()
	for _, item := range report.Items {
		if item.ID == id {
			return item
		}
	}
	t.Fatalf("the report has no item %q: %+v", id, report.Items)
	return appwire.ProvisionItemResult{}
}

// TestProvisionWorker_ExecutesInDependencyOrderAndSkipsFailedPrerequisites
// pins the six-step order and the provider->credential dependency: a provider
// the host refuses leaves its credential skipped without a status read or a
// conditional write, while independent items still run.
func TestProvisionWorker_ExecutesInDependencyOrderAndSkipsFailedPrerequisites(t *testing.T) {
	var localInstances []appwire.InstanceEntry
	handle := func(method string, params json.RawMessage) hostAdminReply {
		switch method {
		case appwire.MethodEvenerInstanceList:
			return hostAdminReply{result: appwire.InstanceListResponse{Instances: localInstances}}
		case appwire.MethodEvenerHostProvisionApplyConfig:
			var applied appwire.HostProvisionApplyConfigParams
			if err := json.Unmarshal(params, &applied); err != nil {
				t.Errorf("decode applyConfig: %v", err)
			}
			var results []appwire.ProvisionItemResult
			if applied.ProvidersTOML != "" {
				results = append(results,
					workerResult("provider:lunaroute", appwire.ProvisionCategoryProviders, "lunaroute", appwire.ProvisionResultAdded),
					appwire.ProvisionItemResult{
						ID: "provider:shadowed-key", Category: appwire.ProvisionCategoryProviders, Label: "shadowed-key",
						Action: appwire.ProvisionResultFailed, Reason: "the host refused this provider entry",
					})
			}
			for _, server := range applied.MCPServers {
				results = append(results, workerResult("mcp:"+server.Name, appwire.ProvisionCategoryUserFiles, server.Name, appwire.ProvisionResultAdded))
			}
			return hostAdminReply{result: appwire.HostProvisionApplyConfigResponse{Results: results}}
		case appwire.MethodEvenerAuthStatus:
			return hostAdminReply{result: appwire.AuthStatusResponse{ActiveSource: "none"}}
		case appwire.MethodEvenerAuthApiKeyConditionalSet:
			return hostAdminReply{result: appwire.ApiKeyConditionalSetResponse{Action: "added"}}
		case appwire.MethodEvenerMarketplaceList:
			return hostAdminReply{result: appwire.MarketplaceListResponse{}}
		case appwire.MethodEvenerMarketplaceAdd:
			return hostAdminReply{result: appwire.MarketplaceListResponse{}}
		case appwire.MethodEvenerPluginList:
			return hostAdminReply{result: appwire.PluginListResponse{}}
		case appwire.MethodEvenerPluginInstall:
			return hostAdminReply{result: appwire.PluginListResponse{Plugins: []appwire.PluginEntry{
				{Plugin: "p", Marketplace: "m", Enabled: true},
			}}}
		case appwire.MethodEvenerSettingsAgentsDocGet:
			return hostAdminReply{result: appwire.AgentsDocResponse{Exists: false}}
		case appwire.MethodEvenerSettingsAgentsDocSet:
			return hostAdminReply{result: appwire.AgentsDocResponse{Exists: true}}
		case appwire.MethodEvenerLaunchGetLayer:
			return hostAdminReply{result: appwire.LaunchConfigLayer{}}
		case appwire.MethodEvenerLaunchSetLayer:
			return hostAdminReply{result: appwire.LaunchConfigResolved{}}
		}
		refusal := appwire.InvalidParams("unexpected remote method " + method)
		return hostAdminReply{wireErr: &refusal}
	}
	fixture, _ := newProvisionWorkerFixture(t, handle)
	localInstances = []appwire.InstanceEntry{localInstanceEntry(t, fixture, "lunaroute")}
	if err := fixture.creds.Set("shadowed-key", "sk-shadowed-dependency"); err != nil {
		t.Fatalf("seed dependent credential: %v", err)
	}
	record := runProvisionSelections(t, fixture, "worker-order", []appwire.ProvisionSelection{
		{ID: "provider:lunaroute"},
		{ID: "provider:shadowed-key"},
		{ID: "cred:lunaroute"},
		{ID: "cred:shadowed-key"},
		{ID: "marketplace:m"},
		{ID: "plugin:p@m"},
		{ID: "agents-doc"},
		{ID: "launch:model"},
		{ID: "mcp:local"},
	})
	if record.State != hostops.StateFailed {
		t.Fatalf("state = %q, want failed: %+v", record.State, record.Result)
	}

	calls := fixture.calls()
	firstApply, lastApply := -1, -1
	for i, call := range calls {
		if call.method != appwire.MethodEvenerHostProvisionApplyConfig {
			continue
		}
		if firstApply < 0 {
			firstApply = i
		}
		lastApply = i
	}
	ordered := []struct {
		name  string
		index int
	}{
		{"providers applyConfig", firstApply},
		{"auth/status", methodIndex(calls, appwire.MethodEvenerAuthStatus)},
		{"marketplace/list", methodIndex(calls, appwire.MethodEvenerMarketplaceList)},
		{"plugin/list", methodIndex(calls, appwire.MethodEvenerPluginList)},
		{"plugin/install", methodIndex(calls, appwire.MethodEvenerPluginInstall)},
		{"agentsDoc/get", methodIndex(calls, appwire.MethodEvenerSettingsAgentsDocGet)},
		{"launch/getLayer", methodIndex(calls, appwire.MethodEvenerLaunchGetLayer)},
		{"launch/setLayer", methodIndex(calls, appwire.MethodEvenerLaunchSetLayer)},
		{"user-files applyConfig", lastApply},
	}
	for i := 1; i < len(ordered); i++ {
		if ordered[i-1].index < 0 || ordered[i].index < 0 {
			t.Fatalf("%s was not called: %+v", ordered[i].name, ordered)
		}
		if ordered[i-1].index >= ordered[i].index {
			t.Fatalf("call order is wrong: %s at %d, then %s at %d",
				ordered[i-1].name, ordered[i-1].index, ordered[i].name, ordered[i].index)
		}
	}
	if firstApply == lastApply {
		t.Fatal("user files did not get their own applyConfig call after the provider call")
	}

	for _, call := range calls {
		var provider string
		switch call.method {
		case appwire.MethodEvenerAuthStatus:
			var params appwire.AuthStatusParams
			if err := json.Unmarshal(call.params, &params); err != nil {
				t.Errorf("decode auth/status: %v", err)
			}
			provider = params.Provider
		case appwire.MethodEvenerAuthApiKeyConditionalSet:
			var params appwire.ApiKeyConditionalSetParams
			if err := json.Unmarshal(call.params, &params); err != nil {
				t.Errorf("decode conditionalSet: %v", err)
			}
			provider = params.Provider
		default:
			continue
		}
		if provider == "shadowed-key" {
			t.Fatalf("the worker dialed the credential of a failed provider: %s %+v", call.method, call.params)
		}
	}

	report := record.Provision
	assertCountsMatchItems(t, report)
	if item := recordItem(t, report, "provider:shadowed-key"); item.Action != appwire.ProvisionResultFailed {
		t.Fatalf("provider:shadowed-key action = %q, want failed", item.Action)
	}
	if item := recordItem(t, report, "cred:shadowed-key"); item.Action != appwire.ProvisionResultSkipped {
		t.Fatalf("cred:shadowed-key action = %q, want skipped", item.Action)
	}
	for _, id := range []string{"cred:lunaroute", "agents-doc", "launch:model", "mcp:local", "marketplace:m", "plugin:p@m"} {
		if item := recordItem(t, report, id); item.Action != appwire.ProvisionResultAdded {
			t.Fatalf("%s action = %q, want added", id, item.Action)
		}
	}
	if report.Failed != 1 || report.Skipped != 1 {
		t.Fatalf("report = %+v, want exactly one failed and one skipped item", report)
	}
}

// TestProvisionWorker_MultiSkillBatchingUnder12MiB pins Review Focus #1: five
// skills that together exceed the batch target travel in more than one bundle
// write, each batch stays under the batch target and the wire bound, and every
// skill still lands.
func TestProvisionWorker_MultiSkillBatchingUnder12MiB(t *testing.T) {
	handle := func(method string, params json.RawMessage) hostAdminReply {
		if method != appwire.MethodEvenerHostProvisionApplyConfig {
			refusal := appwire.InvalidParams("unexpected remote method " + method)
			return hostAdminReply{wireErr: &refusal}
		}
		var applied appwire.HostProvisionApplyConfigParams
		if err := json.Unmarshal(params, &applied); err != nil {
			t.Errorf("decode applyConfig: %v", err)
		}
		var results []appwire.ProvisionItemResult
		for _, skill := range applied.Skills {
			results = append(results, workerResult("skill:"+skill.Name, appwire.ProvisionCategoryUserFiles, skill.Name, appwire.ProvisionResultAdded))
		}
		return hostAdminReply{result: appwire.HostProvisionApplyConfigResponse{Results: results}}
	}
	fixture, _ := newProvisionWorkerFixture(t, handle)

	const skillCount = 5
	const fileCount = 5
	block := bytes.Repeat([]byte{'x'}, hostprovision.MaxSkillFileBytes)
	var selections []appwire.ProvisionSelection
	for i := range skillCount {
		name := fmt.Sprintf("bulk-%d", i)
		dir := filepath.Join(fixture.configRoot, "skills", name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("bulk skill\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		for f := range fileCount {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("part-%d.bin", f)), block, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		selections = append(selections, appwire.ProvisionSelection{ID: "skill:" + name})
	}
	record := runProvisionSelections(t, fixture, "worker-skill-batches", selections)
	if record.State != hostops.StateComplete {
		t.Fatalf("state = %q, want complete: %+v", record.State, record.Result)
	}

	batches := 0
	for _, call := range fixture.calls() {
		if call.method != appwire.MethodEvenerHostProvisionApplyConfig {
			continue
		}
		var applied appwire.HostProvisionApplyConfigParams
		if err := json.Unmarshal(call.params, &applied); err != nil {
			t.Fatalf("decode applyConfig: %v", err)
		}
		if len(applied.Skills) == 0 {
			continue
		}
		batches++
		encoded := 0
		for _, skill := range applied.Skills {
			for _, file := range skill.Files {
				encoded += len(file.ContentBase64)
			}
		}
		if encoded > hostprovision.SkillBatchTargetBytes {
			t.Fatalf("a skill batch carries %d encoded bytes, over the %d-byte target", encoded, hostprovision.SkillBatchTargetBytes)
		}
		if len(call.params) >= hostprovision.MaxApplyConfigBytes {
			t.Fatalf("a skill batch is %d bytes, over the %d-byte wire bound", len(call.params), hostprovision.MaxApplyConfigBytes)
		}
	}
	if batches < 2 {
		t.Fatalf("five oversized skills traveled in %d bundle writes, want at least 2", batches)
	}
	report := record.Provision
	assertCountsMatchItems(t, report)
	if report.Added != skillCount {
		t.Fatalf("report = %+v, want %d added skills", report, skillCount)
	}
	if len(record.Progress) < batches {
		t.Fatalf("progress has %d entries for %d batches, want one flush per batch", len(record.Progress), batches)
	}
}

// TestProvisionWorker_CredentialsRespectOverwriteAndGoogleJSONOptIn pins the
// credential table: a host store value is not touched without overwrite, an
// overwrite goes through the conditional write with the observed source and
// revision, host-side env/providers.toml sources are reported by the host, and
// a Google credential JSON is sent only for a selected instance.
func TestProvisionWorker_CredentialsRespectOverwriteAndGoogleJSONOptIn(t *testing.T) {
	t.Run("store is skipped without overwrite and JSON is sent when selected", func(t *testing.T) {
		var localInstances []appwire.InstanceEntry
		handle := func(method string, params json.RawMessage) hostAdminReply {
			switch method {
			case appwire.MethodEvenerAuthStatus:
				var status appwire.AuthStatusParams
				if err := json.Unmarshal(params, &status); err != nil {
					t.Errorf("decode auth/status: %v", err)
				}
				switch status.Provider {
				case "lunaroute":
					return hostAdminReply{result: appwire.AuthStatusResponse{ActiveSource: "store", HasStoredFile: true, ConfigRevision: "rev-1"}}
				case "vertex-arc":
					return hostAdminReply{result: appwire.AuthStatusResponse{ActiveSource: "none"}}
				case "shadowed-key":
					return hostAdminReply{result: appwire.AuthStatusResponse{ActiveSource: "env:SHADOWED_KEY"}}
				}
			case appwire.MethodEvenerInstanceList:
				entries := make([]appwire.InstanceEntry, 0, len(localInstances))
				for _, entry := range localInstances {
					if strings.EqualFold(entry.Name, "vertex-arc") {
						entry.EndpointFingerprint = "vertex-endpoint-fp"
					}
					entries = append(entries, entry)
				}
				return hostAdminReply{result: appwire.InstanceListResponse{Instances: entries}}
			case appwire.MethodEvenerAuthApiKeyConditionalSet:
				return hostAdminReply{result: appwire.ApiKeyConditionalSetResponse{
					Action: "skipped", Reason: "the host's environment supplies this credential",
				}}
			case appwire.MethodEvenerAuthCredentialJsonSet:
				return hostAdminReply{result: appwire.AuthStatusResponse{ActiveSource: "store", HasStoredFile: true}}
			}
			refusal := appwire.InvalidParams("unexpected remote method " + method)
			return hostAdminReply{wireErr: &refusal}
		}
		fixture, _ := newProvisionWorkerFixture(t, handle)
		localInstances = []appwire.InstanceEntry{
			localInstanceEntry(t, fixture, "lunaroute"),
			localInstanceEntry(t, fixture, "vertex-arc"),
			localInstanceEntry(t, fixture, "shadowed-key"),
		}
		if err := fixture.creds.Set("shadowed-key", "sk-shadowed-secret"); err != nil {
			t.Fatalf("seed env-shadowed credential: %v", err)
		}
		record := runProvisionSelections(t, fixture, "worker-credential-skip", []appwire.ProvisionSelection{
			{ID: "cred:lunaroute"},
			{ID: "cred:vertex-arc"},
			{ID: "cred:shadowed-key"},
		})
		if record.State != hostops.StateComplete {
			t.Fatalf("state = %q, want complete: %+v", record.State, record.Result)
		}
		var conditionalLunaroute, conditionalShadowed, jsonSets int
		for _, call := range fixture.calls() {
			switch call.method {
			case appwire.MethodEvenerAuthApiKeyConditionalSet:
				var params appwire.ApiKeyConditionalSetParams
				if err := json.Unmarshal(call.params, &params); err != nil {
					t.Errorf("decode conditionalSet: %v", err)
				}
				switch params.Provider {
				case "lunaroute":
					conditionalLunaroute++
				case "shadowed-key":
					conditionalShadowed++
					if params.ExpectedSource != "env:SHADOWED_KEY" {
						t.Fatalf("conditionalSet ExpectedSource = %q, want the host's env source", params.ExpectedSource)
					}
				}
			case appwire.MethodEvenerAuthCredentialJsonSet:
				var params appwire.AuthCredentialJsonSetParams
				if err := json.Unmarshal(call.params, &params); err != nil {
					t.Errorf("decode credentialJson/set: %v", err)
				}
				jsonSets++
				if params.Provider != "vertex-arc" || params.Value != planCredentialJSON {
					t.Fatalf("credentialJson/set = %+v, want the selected vertex-arc JSON", params)
				}
				if params.ExpectedEndpointFingerprint != "vertex-endpoint-fp" {
					t.Fatalf("credentialJson/set ExpectedEndpointFingerprint = %q, want the remote instance's fingerprint %q",
						params.ExpectedEndpointFingerprint, "vertex-endpoint-fp")
				}
			}
		}
		if conditionalLunaroute != 0 {
			t.Fatal("the worker called conditionalSet for a host store value without overwrite")
		}
		if conditionalShadowed != 1 {
			t.Fatalf("conditionalSet calls for the env-shadowed credential = %d, want 1 (the host reports the skip)", conditionalShadowed)
		}
		if jsonSets != 1 {
			t.Fatalf("credentialJson/set calls = %d, want exactly the explicitly selected instance", jsonSets)
		}
		report := record.Provision
		assertCountsMatchItems(t, report)
		if item := recordItem(t, report, "cred:lunaroute"); item.Action != appwire.ProvisionResultSkipped {
			t.Fatalf("cred:lunaroute action = %q, want skipped", item.Action)
		}
		if item := recordItem(t, report, "cred:vertex-arc"); item.Action != appwire.ProvisionResultAdded {
			t.Fatalf("cred:vertex-arc action = %q, want added", item.Action)
		}
		if item := recordItem(t, report, "cred:shadowed-key"); item.Action != appwire.ProvisionResultSkipped {
			t.Fatalf("cred:shadowed-key action = %q, want the host's skipped verdict", item.Action)
		}
	})

	t.Run("overwrite replaces a host store value", func(t *testing.T) {
		var localInstances []appwire.InstanceEntry
		handle := func(method string, params json.RawMessage) hostAdminReply {
			switch method {
			case appwire.MethodEvenerAuthStatus:
				return hostAdminReply{result: appwire.AuthStatusResponse{ActiveSource: "store", HasStoredFile: true, ConfigRevision: "rev-1"}}
			case appwire.MethodEvenerInstanceList:
				return hostAdminReply{result: appwire.InstanceListResponse{Instances: localInstances}}
			case appwire.MethodEvenerAuthApiKeyConditionalSet:
				var conditional appwire.ApiKeyConditionalSetParams
				if err := json.Unmarshal(params, &conditional); err != nil {
					t.Errorf("decode conditionalSet: %v", err)
				}
				if conditional.ExpectedSource != "store" || conditional.ExpectedRevision != "rev-1" {
					t.Errorf("conditionalSet fences = (%q, %q), want (store, rev-1)", conditional.ExpectedSource, conditional.ExpectedRevision)
				}
				return hostAdminReply{result: appwire.ApiKeyConditionalSetResponse{Action: "updated"}}
			}
			refusal := appwire.InvalidParams("unexpected remote method " + method)
			return hostAdminReply{wireErr: &refusal}
		}
		fixture, _ := newProvisionWorkerFixture(t, handle)
		localInstances = []appwire.InstanceEntry{localInstanceEntry(t, fixture, "lunaroute")}
		record := runProvisionSelections(t, fixture, "worker-credential-overwrite", []appwire.ProvisionSelection{
			{ID: "cred:lunaroute", Overwrite: true},
		})
		if record.State != hostops.StateComplete {
			t.Fatalf("state = %q, want complete: %+v", record.State, record.Result)
		}
		if item := recordItem(t, record.Provision, "cred:lunaroute"); item.Action != appwire.ProvisionResultUpdated {
			t.Fatalf("cred:lunaroute action = %q, want updated", item.Action)
		}
	})

	t.Run("unselected Google JSON is never sent", func(t *testing.T) {
		handle := func(method string, params json.RawMessage) hostAdminReply {
			switch method {
			case appwire.MethodEvenerAuthStatus:
				var status appwire.AuthStatusParams
				if err := json.Unmarshal(params, &status); err != nil {
					t.Errorf("decode auth/status: %v", err)
				}
				if status.Provider == "vertex-arc" {
					t.Error("the worker read the status of an unselected Google instance")
				}
				return hostAdminReply{result: appwire.AuthStatusResponse{ActiveSource: "store"}}
			case appwire.MethodEvenerAuthCredentialJsonSet:
				t.Error("the worker sent a Google credential JSON that was not selected")
			}
			refusal := appwire.InvalidParams("unexpected remote method " + method)
			return hostAdminReply{wireErr: &refusal}
		}
		fixture, _ := newProvisionWorkerFixture(t, handle)
		record := runProvisionSelections(t, fixture, "worker-credential-unselected", []appwire.ProvisionSelection{
			{ID: "cred:lunaroute"},
		})
		if record.State != hostops.StateComplete {
			t.Fatalf("state = %q, want complete: %+v", record.State, record.Result)
		}
	})

	t.Run("unrecognized stored JSON is skipped before any remote call", func(t *testing.T) {
		handle := func(method string, params json.RawMessage) hostAdminReply {
			switch method {
			case appwire.MethodEvenerAuthStatus:
				t.Error("the worker read auth status for a value it cannot tell apart from a credential document")
				return hostAdminReply{result: appwire.AuthStatusResponse{ActiveSource: "none"}}
			case appwire.MethodEvenerAuthApiKeyConditionalSet, appwire.MethodEvenerAuthCredentialJsonSet:
				t.Errorf("the worker tried to push an unrecognized stored document through %s", method)
			}
			refusal := appwire.InvalidParams("unexpected remote method " + method)
			return hostAdminReply{wireErr: &refusal}
		}
		fixture, storePath := newProvisionWorkerFixture(t, handle)
		const leaked = "secret-json-doc"
		if err := fixture.creds.Set("custom", `{"custom_token":"`+leaked+`"}`); err != nil {
			t.Fatalf("seed unrecognized credential: %v", err)
		}
		record := runProvisionSelections(t, fixture, "worker-credential-unrecognized", []appwire.ProvisionSelection{
			{ID: "cred:custom", Overwrite: true},
		})
		if record.State != hostops.StateComplete {
			t.Fatalf("state = %q, want complete: %+v", record.State, record.Result)
		}
		report := record.Provision
		assertCountsMatchItems(t, report)
		if item := recordItem(t, report, "cred:custom"); item.Action != appwire.ProvisionResultSkipped {
			t.Fatalf("cred:custom action = %q, want skipped (reason %q)", item.Action, item.Reason)
		}
		for _, method := range []string{
			appwire.MethodEvenerAuthStatus,
			appwire.MethodEvenerAuthApiKeyConditionalSet,
			appwire.MethodEvenerAuthCredentialJsonSet,
		} {
			if methodIndex(fixture.calls(), method) >= 0 {
				t.Fatalf("the worker dialed %s for a stored value it cannot classify", method)
			}
		}
		raw, err := os.ReadFile(storePath)
		if err != nil {
			t.Fatalf("read operations.json: %v", err)
		}
		if strings.Contains(string(raw), leaked) {
			t.Fatal("the durable record carries the unrecognized stored document")
		}
	})
}

// TestProvisionWorker_MarketplaceListFailureBlocksPlugins pins the
// category-level dependency: when the host cannot list its marketplaces, the
// selected plugins are skipped without a plugin list or install call.
func TestProvisionWorker_MarketplaceListFailureBlocksPlugins(t *testing.T) {
	handle := func(method string, params json.RawMessage) hostAdminReply {
		switch method {
		case appwire.MethodEvenerMarketplaceList:
			refusal := appwire.InternalError("the host's marketplace registry could not be read")
			return hostAdminReply{wireErr: &refusal}
		case appwire.MethodEvenerPluginList, appwire.MethodEvenerPluginInstall:
			t.Errorf("the worker dialed %s after the marketplace list failed", method)
			refusal := appwire.InvalidParams("unexpected remote method " + method)
			return hostAdminReply{wireErr: &refusal}
		}
		refusal := appwire.InvalidParams("unexpected remote method " + method)
		return hostAdminReply{wireErr: &refusal}
	}
	fixture, _ := newProvisionWorkerFixture(t, handle)
	record := runProvisionSelections(t, fixture, "worker-marketplace-list-failure", []appwire.ProvisionSelection{
		{ID: "marketplace:m"},
		{ID: "plugin:p@m"},
	})
	if record.State != hostops.StateFailed {
		t.Fatalf("state = %q, want failed: %+v", record.State, record.Result)
	}
	report := record.Provision
	assertCountsMatchItems(t, report)
	if item := recordItem(t, report, "marketplace:m"); item.Action != appwire.ProvisionResultFailed {
		t.Fatalf("marketplace:m action = %q, want failed", item.Action)
	}
	if item := recordItem(t, report, "plugin:p@m"); item.Action != appwire.ProvisionResultSkipped {
		t.Fatalf("plugin:p@m action = %q, want skipped", item.Action)
	}
}

// TestProvisionWorker_StalledMarketplaceFetchTimesOutAndReleasesGate pins the
// per-RPC bound on remote work: a fetch the host never answers fails its own
// item instead of holding the host gate for the controller's lifetime. The
// provider added before it stays in the report, the plugin that depends on the
// stalled marketplace is skipped without a dial, and the gate is free again.
func TestProvisionWorker_StalledMarketplaceFetchTimesOutAndReleasesGate(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFetch := func() { releaseOnce.Do(func() { close(release) }) }
	handle := func(method string, params json.RawMessage) hostAdminReply {
		switch method {
		case appwire.MethodEvenerHostProvisionApplyConfig:
			return hostAdminReply{result: appwire.HostProvisionApplyConfigResponse{Results: []appwire.ProvisionItemResult{
				workerResult("provider:lunaroute", appwire.ProvisionCategoryProviders, "lunaroute", appwire.ProvisionResultAdded),
			}}}
		case appwire.MethodEvenerMarketplaceList:
			return hostAdminReply{result: appwire.MarketplaceListResponse{}}
		case appwire.MethodEvenerMarketplaceAdd:
			// A host that accepted the request but never answers it.
			<-release
			return hostAdminReply{result: appwire.MarketplaceListResponse{}}
		case appwire.MethodEvenerPluginList:
			return hostAdminReply{result: appwire.PluginListResponse{}}
		}
		refusal := appwire.InvalidParams("unexpected remote method " + method)
		return hostAdminReply{wireErr: &refusal}
	}
	client, calls, _ := scriptedAdminRemote(t, handle, true)
	fixture, _ := newProvisionWorkerStoreFixture(t, client, calls)
	// Registered after the fixture so it runs before the fixture's own
	// cleanup, which waits for the scripted server to drain.
	t.Cleanup(releaseFetch)
	previousTimeout := provisionPluginFetchTimeout
	provisionPluginFetchTimeout = 50 * time.Millisecond
	t.Cleanup(func() { provisionPluginFetchTimeout = previousTimeout })

	resp, err := fixture.provisioner.Run(context.Background(), appwire.HostProvisionRunParams{
		Name:          fixture.hostEntry.Name,
		OperationID:   "worker-stalled-marketplace-fetch",
		Generation:    fixture.hostEntry.Generation,
		IncarnationID: fixture.hostEntry.IncarnationID,
		Selections: []appwire.ProvisionSelection{
			{ID: "provider:lunaroute"},
			{ID: "marketplace:m"},
			{ID: "plugin:p@m"},
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	// A stalled fetch must settle the run on its own bound, so this wait is
	// deliberately shorter than the ordinary terminal wait.
	deadline := time.Now().Add(5 * time.Second)
	var record hostops.Record
	var ok bool
	for {
		record, ok = fixture.store.Record(resp.ID)
		if ok {
			switch record.State {
			case hostops.StateComplete, hostops.StateFailed, hostops.StateInterrupted:
				goto settled
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("provision operation %s did not settle while a remote fetch stalled; last record = %+v", resp.ID, record)
		}
		time.Sleep(5 * time.Millisecond)
	}
settled:
	if record.State != hostops.StateFailed {
		t.Fatalf("state = %q, want failed: %+v", record.State, record.Result)
	}
	report := record.Provision
	assertCountsMatchItems(t, report)
	if item := recordItem(t, report, "provider:lunaroute"); item.Action != appwire.ProvisionResultAdded {
		t.Fatalf("provider:lunaroute action = %q, want the item completed before the stall retained", item.Action)
	}
	if item := recordItem(t, report, "marketplace:m"); item.Action != appwire.ProvisionResultFailed {
		t.Fatalf("marketplace:m action = %q, want failed", item.Action)
	}
	if item := recordItem(t, report, "plugin:p@m"); item.Action != appwire.ProvisionResultSkipped {
		t.Fatalf("plugin:p@m action = %q, want skipped", item.Action)
	}
	if methodIndex(fixture.calls(), appwire.MethodEvenerPluginInstall) >= 0 {
		t.Fatal("the worker installed a plugin from a marketplace that never applied")
	}
	waitPlanGateReleased(t, fixture)
}

// TestProvisionWorker_SkipsPluginInstallWhenRemoteMarketplaceSourceDiffers
// pins the source fence on an install: a plugin selected without its
// marketplace installs only when the host registers that marketplace name with
// the controller's own source. A marketplace edited earlier in the same run
// satisfies the fence.
func TestProvisionWorker_SkipsPluginInstallWhenRemoteMarketplaceSourceDiffers(t *testing.T) {
	otherSource := appwire.MarketplaceSourceInput{Kind: "github", Repo: "someone-else/repo"}
	newScriptedHandle := func() func(string, json.RawMessage) hostAdminReply {
		return func(method string, params json.RawMessage) hostAdminReply {
			switch method {
			case appwire.MethodEvenerMarketplaceList:
				return hostAdminReply{result: appwire.MarketplaceListResponse{Marketplaces: []appwire.MarketplaceEntry{
					{Name: "m", Source: otherSource},
				}}}
			case appwire.MethodEvenerMarketplaceEdit:
				return hostAdminReply{result: appwire.MarketplaceListResponse{}}
			case appwire.MethodEvenerPluginList:
				return hostAdminReply{result: appwire.PluginListResponse{}}
			case appwire.MethodEvenerPluginInstall:
				return hostAdminReply{result: appwire.PluginListResponse{Plugins: []appwire.PluginEntry{
					{Plugin: "p", Marketplace: "m", Enabled: true},
				}}}
			}
			refusal := appwire.InvalidParams("unexpected remote method " + method)
			return hostAdminReply{wireErr: &refusal}
		}
	}

	t.Run("plugin alone is skipped", func(t *testing.T) {
		fixture, _ := newProvisionWorkerFixture(t, newScriptedHandle())
		record := runProvisionSelections(t, fixture, "worker-remote-source-mismatch", []appwire.ProvisionSelection{
			{ID: "plugin:p@m"},
		})
		if record.State != hostops.StateComplete {
			t.Fatalf("state = %q, want complete: %+v", record.State, record.Result)
		}
		report := record.Provision
		assertCountsMatchItems(t, report)
		if item := recordItem(t, report, "plugin:p@m"); item.Action != appwire.ProvisionResultSkipped {
			t.Fatalf("plugin:p@m action = %q, want skipped (reason %q)", item.Action, item.Reason)
		}
		for _, method := range []string{appwire.MethodEvenerPluginInstall, appwire.MethodEvenerMarketplaceEdit} {
			if methodIndex(fixture.calls(), method) >= 0 {
				t.Fatalf("the worker dialed %s for a plugin whose remote marketplace source differs", method)
			}
		}
	})

	t.Run("selected marketplace overwrite satisfies the fence", func(t *testing.T) {
		fixture, _ := newProvisionWorkerFixture(t, newScriptedHandle())
		record := runProvisionSelections(t, fixture, "worker-remote-source-overwrite", []appwire.ProvisionSelection{
			{ID: "marketplace:m", Overwrite: true},
			{ID: "plugin:p@m"},
		})
		if record.State != hostops.StateComplete {
			t.Fatalf("state = %q, want complete: %+v", record.State, record.Result)
		}
		report := record.Provision
		assertCountsMatchItems(t, report)
		if item := recordItem(t, report, "marketplace:m"); item.Action != appwire.ProvisionResultUpdated {
			t.Fatalf("marketplace:m action = %q, want updated", item.Action)
		}
		if item := recordItem(t, report, "plugin:p@m"); item.Action != appwire.ProvisionResultAdded {
			t.Fatalf("plugin:p@m action = %q, want added", item.Action)
		}
		if methodIndex(fixture.calls(), appwire.MethodEvenerPluginInstall) < 0 {
			t.Fatal("the worker never installed a plugin whose marketplace it had just replaced with the controller's source")
		}
	})
}

// TestProvisionWorker_ExistingPluginFlagsRespectOverwrite pins the flag
// reconciliation of an already-installed plugin: differing enable and
// auto-upgrade state is left alone unless the selection asks for an overwrite.
func TestProvisionWorker_ExistingPluginFlagsRespectOverwrite(t *testing.T) {
	flagMethods := []string{
		appwire.MethodEvenerPluginEnable,
		appwire.MethodEvenerPluginDisable,
		appwire.MethodEvenerPluginSetAutoUpgrade,
	}
	handle := func(method string, params json.RawMessage) hostAdminReply {
		switch method {
		case appwire.MethodEvenerMarketplaceList:
			return hostAdminReply{result: appwire.MarketplaceListResponse{Marketplaces: []appwire.MarketplaceEntry{
				{Name: "m", Source: appwire.MarketplaceSourceInput{Kind: "github", Repo: "owner/repo"}},
			}}}
		case appwire.MethodEvenerPluginList:
			return hostAdminReply{result: appwire.PluginListResponse{Plugins: []appwire.PluginEntry{
				{Plugin: "p", Marketplace: "m", Enabled: false, AutoUpgrade: true},
			}}}
		case appwire.MethodEvenerPluginEnable, appwire.MethodEvenerPluginDisable, appwire.MethodEvenerPluginSetAutoUpgrade:
			return hostAdminReply{result: appwire.PluginListResponse{}}
		}
		refusal := appwire.InvalidParams("unexpected remote method " + method)
		return hostAdminReply{wireErr: &refusal}
	}

	for _, tc := range []struct {
		name        string
		overwrite   bool
		wantAction  appwire.ProvisionResultAction
		wantMutated bool
	}{
		{"without overwrite", false, appwire.ProvisionResultSkipped, false},
		{"with overwrite", true, appwire.ProvisionResultUpdated, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, _ := newProvisionWorkerFixture(t, handle)
			record := runProvisionSelections(t, fixture, "worker-plugin-flags-"+tc.name, []appwire.ProvisionSelection{
				{ID: "plugin:p@m", Overwrite: tc.overwrite},
			})
			if record.State != hostops.StateComplete {
				t.Fatalf("state = %q, want complete: %+v", record.State, record.Result)
			}
			report := record.Provision
			assertCountsMatchItems(t, report)
			if item := recordItem(t, report, "plugin:p@m"); item.Action != tc.wantAction {
				t.Fatalf("plugin:p@m action = %q, want %q (reason %q)", item.Action, tc.wantAction, item.Reason)
			}
			calls := fixture.calls()
			mutated := false
			for _, method := range flagMethods {
				if methodIndex(calls, method) >= 0 {
					mutated = true
				}
			}
			if mutated != tc.wantMutated {
				t.Fatalf("the worker mutated the installed plugin's flags = %v, want %v: %+v", mutated, tc.wantMutated, calls)
			}
		})
	}
}

// TestProvisionWorker_BrokenRemoteProvidersIsolated pins Review Focus #3: a
// host that refuses providers.toml still receives AGENTS.md and launch
// defaults, and the report counts the partial work exactly.
func TestProvisionWorker_BrokenRemoteProvidersIsolated(t *testing.T) {
	handle := func(method string, params json.RawMessage) hostAdminReply {
		switch method {
		case appwire.MethodEvenerHostProvisionApplyConfig:
			return hostAdminReply{result: appwire.HostProvisionApplyConfigResponse{Results: []appwire.ProvisionItemResult{{
				ID: "provider:lunaroute", Category: appwire.ProvisionCategoryProviders, Label: "lunaroute",
				Action: appwire.ProvisionResultFailed, Reason: "providers.toml writes are refused on this host",
			}}}}
		case appwire.MethodEvenerSettingsAgentsDocGet:
			return hostAdminReply{result: appwire.AgentsDocResponse{Exists: false}}
		case appwire.MethodEvenerSettingsAgentsDocSet:
			return hostAdminReply{result: appwire.AgentsDocResponse{Exists: true}}
		case appwire.MethodEvenerLaunchGetLayer:
			return hostAdminReply{result: appwire.LaunchConfigLayer{}}
		case appwire.MethodEvenerLaunchSetLayer:
			return hostAdminReply{result: appwire.LaunchConfigResolved{}}
		}
		refusal := appwire.InvalidParams("unexpected remote method " + method)
		return hostAdminReply{wireErr: &refusal}
	}
	fixture, _ := newProvisionWorkerFixture(t, handle)
	record := runProvisionSelections(t, fixture, "worker-providers-refused", []appwire.ProvisionSelection{
		{ID: "provider:lunaroute"},
		{ID: "agents-doc"},
		{ID: "launch:model"},
	})
	if record.State != hostops.StateFailed {
		t.Fatalf("state = %q, want failed: %+v", record.State, record.Result)
	}
	report := record.Provision
	assertCountsMatchItems(t, report)
	if report.Failed != 1 || report.Added != 2 || report.Skipped != 0 || report.Unchanged != 0 {
		t.Fatalf("report = %+v, want one failed provider and two added items", report)
	}
	if item := recordItem(t, report, "provider:lunaroute"); item.Action != appwire.ProvisionResultFailed {
		t.Fatalf("provider:lunaroute action = %q, want failed", item.Action)
	}
	for _, id := range []string{"agents-doc", "launch:model"} {
		if item := recordItem(t, report, id); item.Action != appwire.ProvisionResultAdded {
			t.Fatalf("%s action = %q, want added despite the provider failure", id, item.Action)
		}
	}
}

// TestProvisionWorker_OperationsJSONContainsZeroSecrets pins Review Focus #4:
// secrets the run handles — the stored API key, a Google JSON private key, the
// literal providers.toml key, and an mcp.json token — never reach
// operations.json, even when the remote echoes them back in error messages.
func TestProvisionWorker_OperationsJSONContainsZeroSecrets(t *testing.T) {
	const privateKeySentinel = "PRIVATE-KEY-SENTINEL"
	serviceAccount := `{"type":"service_account","client_email":"svc@example.com","private_key":"-----BEGIN PRIVATE KEY-----\n` +
		privateKeySentinel + `\n-----END PRIVATE KEY-----\n","refresh_token":"` + planCredentialSecret + `"}`
	var localInstances []appwire.InstanceEntry
	handle := func(method string, params json.RawMessage) hostAdminReply {
		switch method {
		case appwire.MethodEvenerHostProvisionApplyConfig:
			var applied appwire.HostProvisionApplyConfigParams
			if err := json.Unmarshal(params, &applied); err != nil {
				t.Errorf("decode applyConfig: %v", err)
			}
			reason := "the host rejected the payload: " + string(params)
			refusal := appwire.InternalError(reason)
			return hostAdminReply{wireErr: &refusal}
		case appwire.MethodEvenerAuthStatus:
			return hostAdminReply{result: appwire.AuthStatusResponse{ActiveSource: "none"}}
		case appwire.MethodEvenerInstanceList:
			return hostAdminReply{result: appwire.InstanceListResponse{Instances: localInstances}}
		case appwire.MethodEvenerAuthApiKeyConditionalSet:
			var conditional appwire.ApiKeyConditionalSetParams
			if err := json.Unmarshal(params, &conditional); err != nil {
				t.Errorf("decode conditionalSet: %v", err)
			}
			refusal := appwire.InternalError("the host rejected the stored key " + conditional.Value)
			return hostAdminReply{wireErr: &refusal}
		case appwire.MethodEvenerAuthCredentialJsonSet:
			var credential appwire.AuthCredentialJsonSetParams
			if err := json.Unmarshal(params, &credential); err != nil {
				t.Errorf("decode credentialJson/set: %v", err)
			}
			refusal := appwire.InternalError("the host rejected the credential JSON " + credential.Value)
			return hostAdminReply{wireErr: &refusal}
		}
		refusal := appwire.InvalidParams("unexpected remote method " + method)
		return hostAdminReply{wireErr: &refusal}
	}
	fixture, storePath := newProvisionWorkerFixture(t, handle)
	localInstances = []appwire.InstanceEntry{localInstanceEntry(t, fixture, "lunaroute")}
	if err := fixture.creds.Set("vertex-arc", serviceAccount); err != nil {
		t.Fatalf("seed service-account credential: %v", err)
	}
	record := runProvisionSelections(t, fixture, "worker-secret-hygiene", []appwire.ProvisionSelection{
		{ID: "provider:shadowed-key"},
		{ID: "cred:shadowed-key"},
		{ID: "cred:lunaroute"},
		{ID: "cred:vertex-arc"},
		{ID: "mcp:local"},
	})
	if record.State != hostops.StateFailed {
		t.Fatalf("state = %q, want failed: %+v", record.State, record.Result)
	}
	raw, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatalf("read operations.json: %v", err)
	}
	for name, secret := range map[string]string{
		"stored API key":              planAPIKeySecret,
		"providers.toml literal key":  planProvidersSecret,
		"Google JSON refresh token":   planCredentialSecret,
		"Google JSON private key":     privateKeySentinel,
		"mcp.json token":              planMCPEnvSecret,
		"private key banner fragment": "BEGIN PRIVATE KEY",
	} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("operations.json contains the %s", name)
		}
	}
}

// TestProvisionWorker_SkipsDirectDirectoryMarketplaceAndPluginSelection pins
// that a selection naming a marketplace the controller references in place is
// refused: its source cannot be reconstructed on another host, and the plugin
// that comes from it is skipped rather than installed from a path only the
// controller can see.
func TestProvisionWorker_SkipsDirectDirectoryMarketplaceAndPluginSelection(t *testing.T) {
	handle := func(method string, params json.RawMessage) hostAdminReply {
		switch method {
		case appwire.MethodEvenerMarketplaceList:
			return hostAdminReply{result: appwire.MarketplaceListResponse{}}
		case appwire.MethodEvenerPluginList:
			return hostAdminReply{result: appwire.PluginListResponse{}}
		}
		refusal := appwire.InvalidParams("unexpected remote method " + method)
		return hostAdminReply{wireErr: &refusal}
	}
	fixture, _ := newProvisionWorkerFixture(t, handle)
	record := runProvisionSelections(t, fixture, "worker-directory-marketplace", []appwire.ProvisionSelection{
		{ID: "marketplace:local", Overwrite: true},
		{ID: "plugin:r@local", Overwrite: true},
	})
	if record.State != hostops.StateComplete {
		t.Fatalf("state = %q, want complete: %+v", record.State, record.Result)
	}
	report := record.Provision
	assertCountsMatchItems(t, report)
	for _, id := range []string{"marketplace:local", "plugin:r@local"} {
		if item := recordItem(t, report, id); item.Action != appwire.ProvisionResultSkipped {
			t.Fatalf("%s action = %q, want skipped (reason %q)", id, item.Action, item.Reason)
		}
	}
	for _, method := range []string{
		appwire.MethodEvenerMarketplaceAdd,
		appwire.MethodEvenerMarketplaceEdit,
		appwire.MethodEvenerPluginInstall,
	} {
		if methodIndex(fixture.calls(), method) >= 0 {
			t.Fatalf("the worker dialed %s for a marketplace the controller references in place", method)
		}
	}
}

// TestProvisionWorker_SkipsAbsentOrEmptyLocalAgentsDoc pins that a direct
// agents-doc selection never overwrites the host's instructions with nothing:
// a controller with no AGENTS.md, or an empty one, skips the item without
// reading or writing the host's copy, even when overwrite was requested.
func TestProvisionWorker_SkipsAbsentOrEmptyLocalAgentsDoc(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, fixture *provisionPlanFixture)
	}{
		{
			name: "absent",
			prepare: func(t *testing.T, fixture *provisionPlanFixture) {
				t.Helper()
				if err := os.Remove(filepath.Join(fixture.configRoot, agent.UserDocFile)); err != nil {
					t.Fatalf("remove the controller's AGENTS.md: %v", err)
				}
			},
		},
		{
			name: "empty",
			prepare: func(t *testing.T, fixture *provisionPlanFixture) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(fixture.configRoot, agent.UserDocFile), nil, 0o600); err != nil {
					t.Fatalf("empty the controller's AGENTS.md: %v", err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handle := func(method string, params json.RawMessage) hostAdminReply {
				if method == appwire.MethodEvenerSettingsAgentsDocGet || method == appwire.MethodEvenerSettingsAgentsDocSet {
					t.Errorf("the worker dialed %s for a controller with no AGENTS.md to send", method)
				}
				refusal := appwire.InvalidParams("unexpected remote method " + method)
				return hostAdminReply{wireErr: &refusal}
			}
			fixture, _ := newProvisionWorkerFixture(t, handle)
			tc.prepare(t, fixture)
			record := runProvisionSelections(t, fixture, "worker-agents-doc-"+tc.name, []appwire.ProvisionSelection{
				{ID: "agents-doc", Overwrite: true},
			})
			if record.State != hostops.StateComplete {
				t.Fatalf("state = %q, want complete: %+v", record.State, record.Result)
			}
			report := record.Provision
			assertCountsMatchItems(t, report)
			if item := recordItem(t, report, "agents-doc"); item.Action != appwire.ProvisionResultSkipped {
				t.Fatalf("agents-doc action = %q, want skipped (reason %q)", item.Action, item.Reason)
			}
		})
	}
}

// TestProvisionWorker_ReportIDsSurviveRedactionAndEscapedSecretsDoNot pins the
// redaction boundary: an mcp.json server named after its own command keeps its
// report ID, while the env token the entry carries and a JSON-escaped PEM the
// host echoes back both stay out of the durable record.
func TestProvisionWorker_ReportIDsSurviveRedactionAndEscapedSecretsDoNot(t *testing.T) {
	const mcpToken = "mcp-secret-token"
	serviceAccount, privateKeyPEM := twoHubServiceAccountJSON(t)
	escapedKey, err := json.Marshal(privateKeyPEM)
	if err != nil {
		t.Fatalf("encode the fixture's private key: %v", err)
	}
	escapedKeyText := strings.Trim(string(escapedKey), `"`)

	handle := func(method string, params json.RawMessage) hostAdminReply {
		switch method {
		case appwire.MethodEvenerHostProvisionApplyConfig:
			var applied appwire.HostProvisionApplyConfigParams
			if err := json.Unmarshal(params, &applied); err != nil {
				t.Errorf("decode applyConfig: %v", err)
			}
			var results []appwire.ProvisionItemResult
			for _, server := range applied.MCPServers {
				results = append(results, workerResult("mcp:"+server.Name, appwire.ProvisionCategoryUserFiles, server.Name, appwire.ProvisionResultAdded))
			}
			return hostAdminReply{result: appwire.HostProvisionApplyConfigResponse{Results: results}}
		case appwire.MethodEvenerAuthStatus:
			return hostAdminReply{result: appwire.AuthStatusResponse{ActiveSource: "none"}}
		case appwire.MethodEvenerAuthCredentialJsonSet:
			var applied appwire.AuthCredentialJsonSetParams
			if err := json.Unmarshal(params, &applied); err != nil {
				t.Errorf("decode credentialJson/set: %v", err)
			}
			// The host parses the document and echoes the key back encoded,
			// the way a JSON-shaped refusal renders it.
			var document map[string]json.RawMessage
			if err := json.Unmarshal([]byte(applied.Value), &document); err != nil {
				t.Errorf("decode the credential document: %v", err)
			}
			var key string
			if err := json.Unmarshal(document["private_key"], &key); err != nil {
				t.Errorf("decode the credential's private key: %v", err)
			}
			echoed, err := json.Marshal(key)
			if err != nil {
				t.Errorf("encode the echoed private key: %v", err)
			}
			refusal := appwire.InternalError("the host could not sign with " + string(echoed))
			return hostAdminReply{wireErr: &refusal}
		}
		refusal := appwire.InvalidParams("unexpected remote method " + method)
		return hostAdminReply{wireErr: &refusal}
	}
	fixture, storePath := newProvisionWorkerFixture(t, handle)
	if err := fixture.creds.Set("gcp-pem", serviceAccount); err != nil {
		t.Fatalf("seed service-account credential: %v", err)
	}
	if err := os.WriteFile(filepath.Join(fixture.configRoot, "mcp.json"),
		[]byte(`{"mcpServers":{"github":{"command":"github","env":{"TOKEN":"`+mcpToken+`"}}}}`), 0o600); err != nil {
		t.Fatalf("write the controller's mcp.json: %v", err)
	}
	record := runProvisionSelections(t, fixture, "worker-redaction-boundary", []appwire.ProvisionSelection{
		{ID: "cred:gcp-pem"},
		{ID: "mcp:github"},
	})
	if record.State != hostops.StateFailed {
		t.Fatalf("state = %q, want failed: %+v", record.State, record.Result)
	}
	report := record.Provision
	assertCountsMatchItems(t, report)
	if item := recordItem(t, report, "mcp:github"); item.Action != appwire.ProvisionResultAdded {
		t.Fatalf("mcp:github action = %q, want added (reason %q)", item.Action, item.Reason)
	}
	for _, item := range report.Items {
		if strings.Contains(item.ID, "[redacted]") {
			t.Fatalf("the report carries a redacted item ID %q: %+v", item.ID, report.Items)
		}
	}
	raw, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatalf("read operations.json: %v", err)
	}
	for name, secret := range map[string]string{
		"mcp.json env token":       mcpToken,
		"JSON-escaped private key": escapedKeyText,
		"raw private key":          privateKeyPEM,
	} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("operations.json contains the %s", name)
		}
	}
}

// TestProvisionWorker_CallMarksDroppedMutationOutcomeUnknown pins the dispatch
// seam: every mutating method travels through AdminMutationCall, so a response
// lost after dispatch is a typed unknown outcome with a blocked retry, and the
// state stops starting further remote work instead of treating the loss as a
// plain channel refusal.
func TestProvisionWorker_CallMarksDroppedMutationOutcomeUnknown(t *testing.T) {
	handle := func(string, json.RawMessage) hostAdminReply {
		return hostAdminReply{closeConn: true}
	}
	for _, tc := range []struct {
		name   string
		method string
		params any
	}{
		{"agents doc set", appwire.MethodEvenerSettingsAgentsDocSet, appwire.AgentsDocSetParams{Content: "doc"}},
		{"apply config", appwire.MethodEvenerHostProvisionApplyConfig, appwire.HostProvisionApplyConfigParams{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, calls, _ := scriptedAdminRemote(t, handle, false)
			fixture, _ := newProvisionWorkerStoreFixture(t, client, calls)
			remote, err := fixture.provisioner.admin.remoteSourceFor(fixture.hostEntry.Name)
			if err != nil {
				t.Fatalf("resolve the scripted remote: %v", err)
			}
			state := &provisionRunState{
				provisioner: fixture.provisioner,
				ctx:         context.Background(),
				remote:      remote,
			}
			var out json.RawMessage
			err = state.call(tc.params, tc.method, &out)
			if err == nil {
				t.Fatalf("%s succeeded despite the dropped response", tc.method)
			}
			var wire appwire.WireError
			if !errors.As(err, &wire) {
				t.Fatalf("%s error = %T %v, want a typed WireError", tc.method, err, err)
			}
			data, ok := appwire.DecodedErrorData(wire.Data)
			if !ok ||
				data.EvenerErrorInfo != appwire.ErrorMutationOutcomeUnknown ||
				data.MutationOutcome != appwire.MutationOutcomeUnknown ||
				data.RetryDisposition != appwire.RetryDispositionBlocked {
				t.Fatalf("%s decoded error data = %+v, %v; want an unknown outcome with a blocked retry",
					tc.method, data, ok)
			}
			if !state.disconnected {
				t.Fatalf("%s was not marked disconnected after the response loss", tc.method)
			}
		})
	}
}

// TestProvisionWorker_DroppedBridgeMidMutationPreservesCompletedAndSkipsRemaining
// pins the end-to-end shape of a response lost mid-mutation: the provider that
// completed stays in the report, the AGENTS.md write that lost its answer is
// failed with the transport's own unknown-outcome reason, every later item is
// skipped without a dial, and the gate is released.
func TestProvisionWorker_DroppedBridgeMidMutationPreservesCompletedAndSkipsRemaining(t *testing.T) {
	handle := func(method string, params json.RawMessage) hostAdminReply {
		switch method {
		case appwire.MethodEvenerHostProvisionApplyConfig:
			var applied appwire.HostProvisionApplyConfigParams
			if err := json.Unmarshal(params, &applied); err != nil {
				t.Errorf("decode applyConfig: %v", err)
			}
			return hostAdminReply{result: appwire.HostProvisionApplyConfigResponse{Results: []appwire.ProvisionItemResult{
				workerResult("provider:lunaroute", appwire.ProvisionCategoryProviders, "lunaroute", appwire.ProvisionResultAdded),
			}}}
		case appwire.MethodEvenerSettingsAgentsDocGet:
			return hostAdminReply{result: appwire.AgentsDocResponse{Exists: false}}
		case appwire.MethodEvenerSettingsAgentsDocSet:
			// The host saves the document, then the bridge drops before the
			// answer reaches the controller.
			return hostAdminReply{closeConn: true}
		}
		refusal := appwire.InvalidParams("unexpected remote method " + method)
		return hostAdminReply{wireErr: &refusal}
	}

	// Compute the reason the transport reports for this loss from the same
	// AdminMutationCall, so the assertion never hardcodes its prose.
	probeClient, probeCalls, _ := scriptedAdminRemote(t, handle, false)
	probeFixture, _ := newProvisionWorkerStoreFixture(t, probeClient, probeCalls)
	probeRemote, err := probeFixture.provisioner.admin.remoteSourceFor(probeFixture.hostEntry.Name)
	if err != nil {
		t.Fatalf("resolve the probe remote: %v", err)
	}
	probeState := &provisionRunState{
		provisioner: probeFixture.provisioner,
		ctx:         context.Background(),
		remote:      probeRemote,
	}
	var probeResult appwire.AgentsDocResponse
	wantErr := probeState.call(appwire.AgentsDocSetParams{Content: "local agents doc\n"},
		appwire.MethodEvenerSettingsAgentsDocSet, &probeResult)
	var wantWire appwire.WireError
	if !errors.As(wantErr, &wantWire) {
		t.Fatalf("probe call error = %T %v, want the transport's typed outcome-unknown WireError", wantErr, wantErr)
	}
	if data, _ := appwire.DecodedErrorData(wantWire.Data); data.EvenerErrorInfo != appwire.ErrorMutationOutcomeUnknown {
		t.Fatalf("probe decoded error data = %+v, want %q", data, appwire.ErrorMutationOutcomeUnknown)
	}
	wantReason := wantWire.Error()

	fixture, _ := newProvisionWorkerFixture(t, handle)
	record := runProvisionSelections(t, fixture, "worker-dropped-mid-mutation", []appwire.ProvisionSelection{
		{ID: "provider:lunaroute"},
		{ID: "agents-doc"},
		{ID: "mcp:docs"},
	})
	if record.State != hostops.StateFailed {
		t.Fatalf("state = %q, want failed: %+v", record.State, record.Result)
	}
	report := record.Provision
	assertCountsMatchItems(t, report)
	if item := recordItem(t, report, "provider:lunaroute"); item.Action != appwire.ProvisionResultAdded {
		t.Fatalf("provider:lunaroute action = %q, want the completed item retained (reason %q)", item.Action, item.Reason)
	}
	if item := recordItem(t, report, "agents-doc"); item.Action != appwire.ProvisionResultFailed || item.Reason != wantReason {
		t.Fatalf("agents-doc = (%q, %q), want failed with the transport's reason %q", item.Action, item.Reason, wantReason)
	}
	if item := recordItem(t, report, "mcp:docs"); item.Action != appwire.ProvisionResultSkipped {
		t.Fatalf("mcp:docs action = %q, want skipped (reason %q)", item.Action, item.Reason)
	}
	calls := fixture.calls()
	agentsDocSet := methodIndex(calls, appwire.MethodEvenerSettingsAgentsDocSet)
	if agentsDocSet < 0 {
		t.Fatal("the worker never attempted the AGENTS.md write")
	}
	if agentsDocSet != len(calls)-1 {
		t.Fatalf("the worker made %d remote calls after the dropped AGENTS.md write: %+v",
			len(calls)-agentsDocSet-1, calls[agentsDocSet+1:])
	}
	waitPlanGateReleased(t, fixture)
}

// seedOversizedSkills writes the largest skills ReadUserSkillFiles accepts.
// Three of them exceed the batch target once base64-encoded, so they split
// into a full first batch and a second batch.
func seedOversizedSkills(t *testing.T, configRoot string, names ...string) []appwire.ProvisionSelection {
	t.Helper()
	block := bytes.Repeat([]byte{'x'}, hostprovision.MaxSkillFileBytes)
	selections := make([]appwire.ProvisionSelection, 0, len(names))
	for _, name := range names {
		dir := filepath.Join(configRoot, "skills", name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("bulk skill\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		// 7 files of MaxSkillFileBytes stay under the per-skill total cap but
		// encode to more than a third of the batch target.
		for file := range 7 {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("part-%d.bin", file)), block, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		selections = append(selections, appwire.ProvisionSelection{ID: "skill:" + name})
	}
	return selections
}

// seedSizedSkill writes one skill with the named number of fixed-size files,
// so a test can size a batch frame without exceeding the per-file cap.
func seedSizedSkill(t *testing.T, configRoot, name string, files, fileSize int) []appwire.ProvisionSelection {
	t.Helper()
	dir := filepath.Join(configRoot, "skills", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("bulk skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	block := bytes.Repeat([]byte{'x'}, fileSize)
	for file := range files {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("part-%d.bin", file)), block, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return []appwire.ProvisionSelection{{ID: "skill:" + name}}
}

// TestProvisionWorker_SkillBatchTimeoutContinuesLaterBatches pins the batch
// loop: one batch's own timeout fails only that batch's skills while the
// channel is still attached, so later independent batches still travel; a
// dropped channel stops the later batch but every unattempted selection is
// still accounted for in the settled report.
func TestProvisionWorker_SkillBatchTimeoutContinuesLaterBatches(t *testing.T) {
	t.Run("timeout continues later batches", func(t *testing.T) {
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseFirst := func() { releaseOnce.Do(func() { close(release) }) }
		handle := func(method string, params json.RawMessage) hostAdminReply {
			if method != appwire.MethodEvenerHostProvisionApplyConfig {
				refusal := appwire.InvalidParams("unexpected remote method " + method)
				return hostAdminReply{wireErr: &refusal}
			}
			var applied appwire.HostProvisionApplyConfigParams
			if err := json.Unmarshal(params, &applied); err != nil {
				t.Errorf("decode applyConfig: %v", err)
			}
			if len(applied.Skills) > 0 && applied.Skills[0].Name == "stall-0" {
				// A host that accepted the batch but never answers it.
				<-release
			}
			var results []appwire.ProvisionItemResult
			for _, skill := range applied.Skills {
				results = append(results, workerResult("skill:"+skill.Name, appwire.ProvisionCategoryUserFiles,
					skill.Name, appwire.ProvisionResultAdded))
			}
			return hostAdminReply{result: appwire.HostProvisionApplyConfigResponse{Results: results}}
		}
		client, calls, _ := scriptedAdminRemote(t, handle, true)
		fixture, _ := newProvisionWorkerStoreFixture(t, client, calls)
		t.Cleanup(releaseFirst)
		previousTimeout := provisionRPCTimeout
		// Long enough for the second batch's multi-megabyte round trip, short
		// enough that the stalled first batch settles within the test.
		provisionRPCTimeout = 2 * time.Second
		t.Cleanup(func() { provisionRPCTimeout = previousTimeout })

		selections := seedOversizedSkills(t, fixture.configRoot, "stall-0", "stall-1", "stall-2")
		record := runProvisionSelections(t, fixture, "worker-skill-batch-timeout", selections)
		if record.State != hostops.StateFailed {
			t.Fatalf("state = %q, want failed: %+v", record.State, record.Result)
		}
		report := record.Provision
		assertCountsMatchItems(t, report)
		if item := recordItem(t, report, "skill:stall-0"); item.Action != appwire.ProvisionResultFailed || item.Reason == "" {
			t.Fatalf("skill:stall-0 = (%q, %q), want failed with the timeout reason", item.Action, item.Reason)
		}
		if item := recordItem(t, report, "skill:stall-1"); item.Action != appwire.ProvisionResultFailed {
			t.Fatalf("skill:stall-1 action = %q, want failed with the batch that timed out (reason %q)", item.Action, item.Reason)
		}
		if item := recordItem(t, report, "skill:stall-2"); item.Action != appwire.ProvisionResultAdded {
			t.Fatalf("skill:stall-2 action = %q, want added by the later batch (reason %q)", item.Action, item.Reason)
		}
		batches := 0
		for _, call := range fixture.calls() {
			if call.method != appwire.MethodEvenerHostProvisionApplyConfig {
				continue
			}
			var applied appwire.HostProvisionApplyConfigParams
			if err := json.Unmarshal(call.params, &applied); err != nil {
				t.Fatalf("decode applyConfig: %v", err)
			}
			if len(applied.Skills) > 0 {
				batches++
			}
		}
		if batches != 2 {
			t.Fatalf("skill batches sent = %d, want the second batch attempted after the first timed out", batches)
		}
	})

	t.Run("dropped channel skips later batches but accounts for them", func(t *testing.T) {
		handle := func(method string, params json.RawMessage) hostAdminReply {
			if method != appwire.MethodEvenerHostProvisionApplyConfig {
				refusal := appwire.InvalidParams("unexpected remote method " + method)
				return hostAdminReply{wireErr: &refusal}
			}
			var applied appwire.HostProvisionApplyConfigParams
			if err := json.Unmarshal(params, &applied); err != nil {
				t.Errorf("decode applyConfig: %v", err)
			}
			if len(applied.Skills) > 0 && applied.Skills[0].Name == "drop-0" {
				return hostAdminReply{closeConn: true}
			}
			t.Errorf("the worker sent a skill batch after the channel dropped: %+v", applied.Skills)
			refusal := appwire.InvalidParams("the channel already dropped")
			return hostAdminReply{wireErr: &refusal}
		}
		fixture, _ := newProvisionWorkerFixture(t, handle)
		selections := seedOversizedSkills(t, fixture.configRoot, "drop-0", "drop-1", "drop-2")
		record := runProvisionSelections(t, fixture, "worker-skill-batch-dropped", selections)
		if record.State != hostops.StateFailed {
			t.Fatalf("state = %q, want failed: %+v", record.State, record.Result)
		}
		report := record.Provision
		assertCountsMatchItems(t, report)
		if item := recordItem(t, report, "skill:drop-0"); item.Action != appwire.ProvisionResultFailed {
			t.Fatalf("skill:drop-0 action = %q, want failed (reason %q)", item.Action, item.Reason)
		}
		if item := recordItem(t, report, "skill:drop-1"); item.Action != appwire.ProvisionResultFailed {
			t.Fatalf("skill:drop-1 action = %q, want failed with the batch that lost its response", item.Action)
		}
		if item := recordItem(t, report, "skill:drop-2"); item.Action != appwire.ProvisionResultSkipped {
			t.Fatalf("skill:drop-2 action = %q, want skipped so the terminal report accounts for it", item.Action)
		}
		batches := 0
		for _, call := range fixture.calls() {
			if call.method != appwire.MethodEvenerHostProvisionApplyConfig {
				continue
			}
			var applied appwire.HostProvisionApplyConfigParams
			if err := json.Unmarshal(call.params, &applied); err != nil {
				t.Fatalf("decode applyConfig: %v", err)
			}
			if len(applied.Skills) > 0 {
				batches++
			}
		}
		if batches != 1 {
			t.Fatalf("skill batches sent = %d, want only the batch the dropped channel killed", batches)
		}
	})
}

// slowUploadConn delays every 64 KiB it writes, so a large skill batch takes
// far longer to upload than the worker's reply bound while the upload still
// progresses. It stands in for a host bridge on a slow, healthy link.
type slowUploadConn struct {
	net.Conn
	perChunk time.Duration
}

func (c *slowUploadConn) Write(p []byte) (int, error) {
	const chunk = 64 << 10
	written := 0
	for written < len(p) {
		end := min(written+chunk, len(p))
		n, err := c.Conn.Write(p[written:end])
		written += n
		if err != nil {
			return written, err
		}
		time.Sleep(c.perChunk)
	}
	return written, nil
}

// scriptedSharedAdminRemote is scriptedAdminRemote over a shared stream whose
// client writes are slow, so a test can hold one frame's upload longer than the
// worker's reply bound while the host still answers promptly once it receives
// the frame.
func scriptedSharedAdminRemote(
	t *testing.T,
	perChunk time.Duration,
	handle func(method string, params json.RawMessage) hostAdminReply,
) (*appwire.Client, func() []hostAdminCall) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	channelCtx, cancel := context.WithCancel(context.Background())
	server := appwire.NewStreamTransport(serverConn)

	var mu sync.Mutex
	var calls []hostAdminCall
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			msg, err := server.Recv(channelCtx)
			if err != nil {
				return
			}
			if msg.Request == nil {
				continue
			}
			mu.Lock()
			calls = append(calls, hostAdminCall{method: msg.Request.Method, params: msg.Request.Params})
			mu.Unlock()
			result := any(appwire.InitializeResponse{ProtocolVersion: appwire.ProtocolVersion, SourceID: "local"})
			if msg.Request.Method != appwire.MethodInitialize {
				reply := handle(msg.Request.Method, msg.Request.Params)
				if reply.wireErr != nil {
					if err := server.Send(channelCtx, appwire.ErrorMessage(msg.Request.ID, *reply.wireErr)); err != nil {
						return
					}
					continue
				}
				result = reply.result
			}
			data, err := json.Marshal(result)
			if err != nil {
				t.Errorf("encode scripted reply to %s: %v", msg.Request.Method, err)
				return
			}
			if err := server.Send(channelCtx, appwire.ResponseMessage(msg.Request.ID, json.RawMessage(data))); err != nil {
				return
			}
		}
	}()

	client := appwire.NewClient(appwire.NewSharedStreamTransport(channelCtx,
		&slowUploadConn{Conn: clientConn, perChunk: perChunk}, 10*time.Second))
	client.Start(channelCtx)
	if _, err := client.Initialize(channelCtx, appwire.InitializeParams{}); err != nil {
		cancel()
		_ = clientConn.Close()
		_ = serverConn.Close()
		t.Fatalf("initialize scripted shared remote: %v", err)
	}
	t.Cleanup(func() {
		cancel()
		_ = client.Close()
		_ = clientConn.Close()
		_ = serverConn.Close()
		<-done
	})
	return client, func() []hostAdminCall {
		mu.Lock()
		defer mu.Unlock()
		out := make([]hostAdminCall, len(calls))
		copy(out, calls)
		return out
	}
}

// TestProvisionWorker_SlowSkillUploadDoesNotTripReplyTimeout pins when the
// worker's reply bound starts: a batch whose frame takes longer than the bound
// to upload but whose host answers promptly still applies. The shared
// transport's own per-chunk write timeout covers the upload, and the reply
// clock starts only once the frame is on the wire.
func TestProvisionWorker_SlowSkillUploadDoesNotTripReplyTimeout(t *testing.T) {
	handle := func(method string, params json.RawMessage) hostAdminReply {
		if method != appwire.MethodEvenerHostProvisionApplyConfig {
			refusal := appwire.InvalidParams("unexpected remote method " + method)
			return hostAdminReply{wireErr: &refusal}
		}
		var applied appwire.HostProvisionApplyConfigParams
		if err := json.Unmarshal(params, &applied); err != nil {
			t.Errorf("decode applyConfig: %v", err)
		}
		var results []appwire.ProvisionItemResult
		for _, skill := range applied.Skills {
			results = append(results, workerResult("skill:"+skill.Name, appwire.ProvisionCategoryUserFiles,
				skill.Name, appwire.ProvisionResultAdded))
		}
		return hostAdminReply{result: appwire.HostProvisionApplyConfigResponse{Results: results}}
	}
	// Seven 64 KiB chunks of frame upload in about 700ms: far longer than the
	// reply bound, while the host's answer to a payload this size still lands
	// well inside it even on a race-instrumented build.
	client, calls := scriptedSharedAdminRemote(t, 100*time.Millisecond, handle)
	fixture, _ := newProvisionWorkerStoreFixture(t, client, calls)
	previousTimeout := provisionRPCTimeout
	// Long enough for the host's prompt reply, far shorter than the upload of
	// the skill batch over the slow but healthy link.
	provisionRPCTimeout = 300 * time.Millisecond
	t.Cleanup(func() { provisionRPCTimeout = previousTimeout })

	selections := seedSizedSkill(t, fixture.configRoot, "slow-0", 5, 64<<10)
	record := runProvisionSelections(t, fixture, "worker-slow-skill-upload", selections)
	if record.State != hostops.StateComplete {
		t.Fatalf("state = %q, want complete: %+v", record.State, record.Result)
	}
	report := record.Provision
	assertCountsMatchItems(t, report)
	if item := recordItem(t, report, "skill:slow-0"); item.Action != appwire.ProvisionResultAdded {
		t.Fatalf("skill:slow-0 action = %q, want added (reason %q)", item.Action, item.Reason)
	}
	if methodIndex(fixture.calls(), appwire.MethodEvenerHostProvisionApplyConfig) < 0 {
		t.Fatal("the worker never sent the skill batch")
	}
}

// seedRunPluginRegistry replaces the fixture's installed-plugin registry with
// the named plugins from marketplace m, so a worker test controls exactly
// which plugins the host already has.
func seedRunPluginRegistry(t *testing.T, fixture *provisionPlanFixture, names ...string) {
	t.Helper()
	root := fixture.provisioner.plugins.mgr.Root
	const entry = `{"installPath":%q,"version":"1.0.0","installedAt":"2026-01-01T00:00:00Z","lastUpdated":"2026-01-01T00:00:00Z","enabled":true,"autoUpgrade":false,"source":{"source":"github","repo":"owner/repo"}}`
	plugins := make([]string, 0, len(names))
	for _, name := range names {
		installPath := filepath.Join(root, "plugins", name)
		if err := os.MkdirAll(installPath, 0o700); err != nil {
			t.Fatal(err)
		}
		plugins = append(plugins, fmt.Sprintf("%q:[%s]", name+"@m", fmt.Sprintf(entry, installPath)))
	}
	body := `{"version":2,"plugins":{` + strings.Join(plugins, ",") + `}}`
	if err := os.WriteFile(filepath.Join(root, "installed_plugins.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestProvisionWorker_RefreshesExistingMarketplaceOnceBeforeInstallingMissingPlugins
// pins the stale-catalog repair: a plugin install reads the host's existing
// checkout, so a marketplace registered with the controller's own source is
// refreshed once before the first missing plugin from it is installed, and the
// refreshed catalog serves every later plugin from that marketplace. An
// already-installed plugin never causes a refresh.
func TestProvisionWorker_RefreshesExistingMarketplaceOnceBeforeInstallingMissingPlugins(t *testing.T) {
	source := appwire.MarketplaceSourceInput{Kind: "github", Repo: "owner/repo"}
	handle := func(refreshed *atomic.Bool) func(string, json.RawMessage) hostAdminReply {
		return func(method string, params json.RawMessage) hostAdminReply {
			switch method {
			case appwire.MethodEvenerMarketplaceList:
				return hostAdminReply{result: appwire.MarketplaceListResponse{Marketplaces: []appwire.MarketplaceEntry{
					{Name: "m", Source: source},
				}}}
			case appwire.MethodEvenerPluginList:
				return hostAdminReply{result: appwire.PluginListResponse{Plugins: []appwire.PluginEntry{
					{Plugin: "existing", Marketplace: "m", Enabled: true},
				}}}
			case appwire.MethodEvenerMarketplaceBrowse:
				var name appwire.MarketplaceBrowseParams
				if err := json.Unmarshal(params, &name); err != nil {
					t.Errorf("decode marketplace/browse: %v", err)
				}
				if name.Name != "m" {
					t.Errorf("marketplace/browse named %q, want m", name.Name)
				}
				// The host's checkout predates the two new plugins.
				return hostAdminReply{result: appwire.MarketplaceBrowseResponse{Name: "m",
					Plugins: []appwire.MarketplaceCatalogPlugin{{Name: "existing"}}}}
			case appwire.MethodEvenerMarketplaceRefresh:
				var name appwire.MarketplaceNameParams
				if err := json.Unmarshal(params, &name); err != nil {
					t.Errorf("decode marketplace/refresh: %v", err)
				}
				if name.Name != "m" {
					t.Errorf("marketplace/refresh named %q, want m", name.Name)
				}
				refreshed.Store(true)
				return hostAdminReply{result: appwire.MarketplaceListResponse{}}
			case appwire.MethodEvenerPluginInstall:
				var ref appwire.PluginRefParams
				if err := json.Unmarshal(params, &ref); err != nil {
					t.Errorf("decode plugin/install: %v", err)
				}
				// The host's clone only carries the new catalog entries after
				// a refresh; before one the install reads as an unknown plugin.
				if !refreshed.Load() {
					refusal := appwire.InvalidParams("unknown plugin " + ref.Plugin)
					return hostAdminReply{wireErr: &refusal}
				}
				return hostAdminReply{result: appwire.PluginListResponse{Plugins: []appwire.PluginEntry{
					{Plugin: ref.Plugin, Marketplace: ref.Marketplace, Enabled: true},
				}}}
			}
			refusal := appwire.InvalidParams("unexpected remote method " + method)
			return hostAdminReply{wireErr: &refusal}
		}
	}

	t.Run("a stale catalog is refreshed once for every missing plugin", func(t *testing.T) {
		var refreshed atomic.Bool
		fixture, _ := newProvisionWorkerFixture(t, handle(&refreshed))
		seedRunPluginRegistry(t, fixture, "existing", "new-a", "new-b")
		record := runProvisionSelections(t, fixture, "worker-marketplace-refresh", []appwire.ProvisionSelection{
			{ID: "plugin:existing@m"},
			{ID: "plugin:new-a@m"},
			{ID: "plugin:new-b@m"},
		})
		if record.State != hostops.StateComplete {
			t.Fatalf("state = %q, want complete: %+v", record.State, record.Result)
		}
		report := record.Provision
		assertCountsMatchItems(t, report)
		for id, want := range map[string]appwire.ProvisionResultAction{
			"plugin:existing@m": appwire.ProvisionResultUnchanged,
			"plugin:new-a@m":    appwire.ProvisionResultAdded,
			"plugin:new-b@m":    appwire.ProvisionResultAdded,
		} {
			if item := recordItem(t, report, id); item.Action != want {
				t.Fatalf("%s action = %q, want %q (reason %q)", id, item.Action, want, item.Reason)
			}
		}
		var refreshCalls, installCalls []int
		for i, call := range fixture.calls() {
			switch call.method {
			case appwire.MethodEvenerMarketplaceRefresh:
				refreshCalls = append(refreshCalls, i)
			case appwire.MethodEvenerPluginInstall:
				installCalls = append(installCalls, i)
			case appwire.MethodEvenerPluginUpgrade:
				t.Fatalf("the worker upgraded an already-installed plugin: %+v", call)
			}
		}
		if len(refreshCalls) != 1 {
			t.Fatalf("evener/marketplace/refresh calls = %d, want exactly one for this marketplace", len(refreshCalls))
		}
		if len(installCalls) != 2 {
			t.Fatalf("evener/plugin/install calls = %d, want one per missing plugin", len(installCalls))
		}
		if refreshCalls[0] > installCalls[0] {
			t.Fatalf("the refresh (call %d) came after the first install (call %d)", refreshCalls[0], installCalls[0])
		}
		browseCalls := 0
		for _, call := range fixture.calls() {
			if call.method == appwire.MethodEvenerMarketplaceBrowse {
				browseCalls++
			}
		}
		if browseCalls != 1 {
			t.Fatalf("evener/marketplace/browse calls = %d, want one for this marketplace", browseCalls)
		}
	})

	t.Run("an already-installed plugin alone never refreshes", func(t *testing.T) {
		var refreshed atomic.Bool
		fixture, _ := newProvisionWorkerFixture(t, handle(&refreshed))
		seedRunPluginRegistry(t, fixture, "existing")
		record := runProvisionSelections(t, fixture, "worker-marketplace-refresh-installed", []appwire.ProvisionSelection{
			{ID: "plugin:existing@m"},
		})
		if record.State != hostops.StateComplete {
			t.Fatalf("state = %q, want complete: %+v", record.State, record.Result)
		}
		if item := recordItem(t, record.Provision, "plugin:existing@m"); item.Action != appwire.ProvisionResultUnchanged {
			t.Fatalf("plugin:existing@m action = %q, want unchanged (reason %q)", item.Action, item.Reason)
		}
		if methodIndex(fixture.calls(), appwire.MethodEvenerMarketplaceRefresh) >= 0 {
			t.Fatal("the worker refreshed a marketplace for a plugin that was already installed")
		}
	})

	t.Run("catalog with plugin installs without refresh when origin fails", func(t *testing.T) {
		var browseCalls, refreshCalls atomic.Int32
		unavailableOrigin := func(method string, params json.RawMessage) hostAdminReply {
			switch method {
			case appwire.MethodEvenerMarketplaceList:
				return hostAdminReply{result: appwire.MarketplaceListResponse{Marketplaces: []appwire.MarketplaceEntry{
					{Name: "m", Source: source},
				}}}
			case appwire.MethodEvenerPluginList:
				return hostAdminReply{result: appwire.PluginListResponse{}}
			case appwire.MethodEvenerMarketplaceBrowse:
				browseCalls.Add(1)
				return hostAdminReply{result: appwire.MarketplaceBrowseResponse{Name: "m",
					Plugins: []appwire.MarketplaceCatalogPlugin{{Name: "new-a"}, {Name: "new-b"}}}}
			case appwire.MethodEvenerMarketplaceRefresh:
				refreshCalls.Add(1)
				refusal := appwire.InternalError("the marketplace origin is unavailable")
				return hostAdminReply{wireErr: &refusal}
			case appwire.MethodEvenerPluginInstall:
				var ref appwire.PluginRefParams
				if err := json.Unmarshal(params, &ref); err != nil {
					t.Errorf("decode plugin/install: %v", err)
				}
				return hostAdminReply{result: appwire.PluginListResponse{Plugins: []appwire.PluginEntry{
					{Plugin: ref.Plugin, Marketplace: ref.Marketplace, Enabled: true},
				}}}
			}
			refusal := appwire.InvalidParams("unexpected remote method " + method)
			return hostAdminReply{wireErr: &refusal}
		}
		fixture, _ := newProvisionWorkerFixture(t, unavailableOrigin)
		seedRunPluginRegistry(t, fixture, "existing", "new-a", "new-b")
		record := runProvisionSelections(t, fixture, "worker-marketplace-catalog-hit", []appwire.ProvisionSelection{
			{ID: "plugin:new-a@m"},
			{ID: "plugin:new-b@m"},
		})
		if record.State != hostops.StateComplete {
			t.Fatalf("state = %q, want complete: %+v", record.State, record.Result)
		}
		report := record.Provision
		assertCountsMatchItems(t, report)
		for _, id := range []string{"plugin:new-a@m", "plugin:new-b@m"} {
			if item := recordItem(t, report, id); item.Action != appwire.ProvisionResultAdded {
				t.Fatalf("%s action = %q, want added from the catalog the host already has (reason %q)", id, item.Action, item.Reason)
			}
		}
		if got := browseCalls.Load(); got != 1 {
			t.Fatalf("evener/marketplace/browse calls = %d, want one for this marketplace", got)
		}
		if got := refreshCalls.Load(); got != 0 {
			t.Fatalf("evener/marketplace/refresh calls = %d, want none when the catalog already lists the plugin", got)
		}
	})
}

// TestProvisionWorker_SkillBatchesStreamBeforeReadingLaterSkills pins the
// streaming batch loop: each batch is sent, and its payload released, before
// the next skill is read, so a skill that lands while the host answers batch
// one still travels in batch two.
func TestProvisionWorker_SkillBatchesStreamBeforeReadingLaterSkills(t *testing.T) {
	var configRoot string
	staging := t.TempDir()
	seedOversizedSkills(t, staging, "stream-3")
	staged := filepath.Join(staging, "skills", "stream-3")
	handle := func(method string, params json.RawMessage) hostAdminReply {
		if method != appwire.MethodEvenerHostProvisionApplyConfig {
			refusal := appwire.InvalidParams("unexpected remote method " + method)
			return hostAdminReply{wireErr: &refusal}
		}
		var applied appwire.HostProvisionApplyConfigParams
		if err := json.Unmarshal(params, &applied); err != nil {
			t.Errorf("decode applyConfig: %v", err)
		}
		var names []string
		for _, skill := range applied.Skills {
			names = append(names, skill.Name)
		}
		if reflect.DeepEqual(names, []string{"stream-0", "stream-1"}) {
			// The host answers batch one by delivering stream-3, which the
			// worker may only discover if it has not read every skill yet.
			if err := os.Rename(staged, filepath.Join(configRoot, "skills", "stream-3")); err != nil {
				t.Errorf("deliver stream-3: %v", err)
			}
		}
		var results []appwire.ProvisionItemResult
		for _, skill := range applied.Skills {
			results = append(results, workerResult("skill:"+skill.Name, appwire.ProvisionCategoryUserFiles,
				skill.Name, appwire.ProvisionResultAdded))
		}
		return hostAdminReply{result: appwire.HostProvisionApplyConfigResponse{Results: results}}
	}
	fixture, _ := newProvisionWorkerFixture(t, handle)
	configRoot = fixture.configRoot
	selections := seedOversizedSkills(t, configRoot, "stream-0", "stream-1", "stream-2")
	selections = append(selections, appwire.ProvisionSelection{ID: "skill:stream-3"})

	record := runProvisionSelections(t, fixture, "worker-skill-batch-streaming", selections)
	if record.State != hostops.StateComplete {
		t.Fatalf("state = %q, want complete: %+v", record.State, record.Result)
	}
	report := record.Provision
	assertCountsMatchItems(t, report)
	if report.Added != 4 {
		t.Fatalf("report = %+v, want all four skills added", report)
	}
	for _, name := range []string{"stream-0", "stream-1", "stream-2", "stream-3"} {
		if item := recordItem(t, report, "skill:"+name); item.Action != appwire.ProvisionResultAdded {
			t.Fatalf("skill:%s action = %q, want added (reason %q)", name, item.Action, item.Reason)
		}
	}
}

// localInstanceEntry reads one entry from the fixture's own instance listing,
// so a destination test compares the host's answer against the controller's
// real resolution instead of a hand-built copy of it.
func localInstanceEntry(t *testing.T, fixture *provisionPlanFixture, name string) appwire.InstanceEntry {
	t.Helper()
	listing, _, _, err := fixture.provisioner.instances.inspectProvisionSnapshot()
	if err != nil {
		t.Fatalf("read the controller's instance listing: %v", err)
	}
	for _, entry := range listing.Instances {
		if strings.EqualFold(strings.TrimSpace(entry.Name), name) {
			return entry
		}
	}
	for _, descriptor := range listing.AvailableProviders {
		if descriptor.Setup != nil && strings.EqualFold(strings.TrimSpace(descriptor.Setup.Name), name) {
			return *descriptor.Setup
		}
	}
	t.Fatalf("the controller's listing has no instance %q", name)
	return appwire.InstanceEntry{}
}

// TestProvisionWorker_IsolatesBrokenLocalProviderSoHealthyOnesApply pins that a
// selected provider the controller itself isolated (LoadError set) is reported
// failed individually and left out of the outgoing providers.toml, so its
// healthy siblings still apply and its credential is skipped.
func TestProvisionWorker_IsolatesBrokenLocalProviderSoHealthyOnesApply(t *testing.T) {
	handle := func(method string, params json.RawMessage) hostAdminReply {
		if method != appwire.MethodEvenerHostProvisionApplyConfig {
			refusal := appwire.InvalidParams("unexpected remote method " + method)
			return hostAdminReply{wireErr: &refusal}
		}
		var applied appwire.HostProvisionApplyConfigParams
		if err := json.Unmarshal(params, &applied); err != nil {
			t.Errorf("decode applyConfig: %v", err)
		}
		var results []appwire.ProvisionItemResult
		for _, name := range []string{"lunaroute", "broken-gw"} {
			if strings.Contains(applied.ProvidersTOML, name) {
				results = append(results, workerResult("provider:"+name, appwire.ProvisionCategoryProviders, name, appwire.ProvisionResultAdded))
			}
		}
		return hostAdminReply{result: appwire.HostProvisionApplyConfigResponse{Results: results}}
	}
	fixture, _ := newProvisionWorkerFixture(t, handle)
	authorPlanProvidersTOML(t, fixture, planProvidersTOML+`
[providers.broken-gw]
base = "no-such-base"
`)
	if err := fixture.creds.Set("broken-gw", planAPIKeySecret); err != nil {
		t.Fatalf("seed broken provider credential: %v", err)
	}
	record := runProvisionSelections(t, fixture, "worker-broken-local-provider", []appwire.ProvisionSelection{
		{ID: "provider:lunaroute"},
		{ID: "provider:broken-gw"},
		{ID: "cred:broken-gw"},
	})
	report := record.Provision
	assertCountsMatchItems(t, report)
	if item := recordItem(t, report, "provider:lunaroute"); item.Action != appwire.ProvisionResultAdded {
		t.Fatalf("provider:lunaroute action = %q, want added", item.Action)
	}
	if item := recordItem(t, report, "provider:broken-gw"); item.Action != appwire.ProvisionResultFailed {
		t.Fatalf("provider:broken-gw action = %q, want failed", item.Action)
	}
	if item := recordItem(t, report, "cred:broken-gw"); item.Action != appwire.ProvisionResultSkipped {
		t.Fatalf("cred:broken-gw action = %q, want skipped after its provider failed", item.Action)
	}
	var providerBatches int
	for _, call := range fixture.calls() {
		if call.method != appwire.MethodEvenerHostProvisionApplyConfig {
			continue
		}
		var applied appwire.HostProvisionApplyConfigParams
		if err := json.Unmarshal(call.params, &applied); err != nil {
			t.Errorf("decode applyConfig: %v", err)
		}
		if applied.ProvidersTOML == "" {
			continue
		}
		providerBatches++
		if strings.Contains(applied.ProvidersTOML, "broken-gw") {
			t.Fatalf("the outgoing providers.toml carries the broken entry: %s", applied.ProvidersTOML)
		}
		if !strings.Contains(applied.ProvidersTOML, "lunaroute") {
			t.Fatalf("the outgoing providers.toml dropped the healthy entry: %s", applied.ProvidersTOML)
		}
	}
	if providerBatches != 1 {
		t.Fatalf("providers.toml applyConfig calls = %d, want one batch of the healthy providers", providerBatches)
	}
}

// TestProvisionWorker_SkipsCredentialWhenHostDestinationDiffers pins the
// destination fence's worker half: the key travels only to a host instance that
// resolves the controller's own destination.
func TestProvisionWorker_SkipsCredentialWhenHostDestinationDiffers(t *testing.T) {
	run := func(t *testing.T, mutate func(appwire.InstanceEntry) appwire.InstanceEntry) (hostops.Record, *provisionPlanFixture) {
		t.Helper()
		var local appwire.InstanceEntry
		handle := func(method string, params json.RawMessage) hostAdminReply {
			switch method {
			case appwire.MethodEvenerInstanceList:
				return hostAdminReply{result: appwire.InstanceListResponse{Instances: []appwire.InstanceEntry{mutate(local)}}}
			case appwire.MethodEvenerAuthStatus:
				return hostAdminReply{result: appwire.AuthStatusResponse{ActiveSource: "none"}}
			case appwire.MethodEvenerAuthApiKeyConditionalSet:
				return hostAdminReply{result: appwire.ApiKeyConditionalSetResponse{Action: "added"}}
			}
			refusal := appwire.InvalidParams("unexpected remote method " + method)
			return hostAdminReply{wireErr: &refusal}
		}
		fixture, _ := newProvisionWorkerFixture(t, handle)
		local = localInstanceEntry(t, fixture, "lunaroute")
		record := runProvisionSelections(t, fixture, "worker-credential-destination", []appwire.ProvisionSelection{
			{ID: "cred:lunaroute"},
		})
		return record, fixture
	}

	t.Run("different gateway skips the api key without sending it", func(t *testing.T) {
		record, fixture := run(t, func(entry appwire.InstanceEntry) appwire.InstanceEntry {
			entry.BaseURL = strings.TrimRight(entry.BaseURL, "/") + "/other-gateway"
			return entry
		})
		if item := recordItem(t, record.Provision, "cred:lunaroute"); item.Action != appwire.ProvisionResultSkipped {
			t.Fatalf("cred:lunaroute action = %q, want skipped for a different destination", item.Action)
		}
		if calls := methodCount(fixture.calls(), appwire.MethodEvenerAuthApiKeyConditionalSet); calls != 0 {
			t.Fatalf("evener/auth/apiKey/conditionalSet calls = %d, want 0", calls)
		}
	})

	t.Run("matching gateway pushes the api key", func(t *testing.T) {
		record, fixture := run(t, func(entry appwire.InstanceEntry) appwire.InstanceEntry { return entry })
		if item := recordItem(t, record.Provision, "cred:lunaroute"); item.Action != appwire.ProvisionResultAdded {
			t.Fatalf("cred:lunaroute action = %q, want added for a matching destination", item.Action)
		}
		if calls := methodCount(fixture.calls(), appwire.MethodEvenerAuthApiKeyConditionalSet); calls != 1 {
			t.Fatalf("evener/auth/apiKey/conditionalSet calls = %d, want 1", calls)
		}
	})
}

// methodCount counts the calls the scripted remote recorded for method.
func methodCount(calls []hostAdminCall, method string) int {
	count := 0
	for _, call := range calls {
		if call.method == method {
			count++
		}
	}
	return count
}

// writeFixtureMCPServers replaces the fixture's global mcp.json with the given
// server entries.
func writeFixtureMCPServers(t *testing.T, fixture *provisionPlanFixture, servers map[string]json.RawMessage) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"mcpServers": servers})
	if err != nil {
		t.Fatalf("encode mcp.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(fixture.configRoot, "mcp.json"), body, 0o600); err != nil {
		t.Fatalf("write mcp.json: %v", err)
	}
}

// writeFixtureCommand writes one user command file under the fixture's config
// root.
func writeFixtureCommand(t *testing.T, fixture *provisionPlanFixture, name string, content []byte) {
	t.Helper()
	dir := filepath.Join(fixture.configRoot, "commands")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir commands: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, name+".md"), content, 0o600); err != nil {
		t.Fatalf("write command %s: %v", name, err)
	}
}

// TestProvisionWorker_BatchesMCPAndCommandsAndIsolatesOversizedEntries pins the
// transfer limit: entries travel in applyConfig batches under the frame bound,
// and one entry too large for any batch fails alone after the rest apply.
func TestProvisionWorker_BatchesMCPAndCommandsAndIsolatesOversizedEntries(t *testing.T) {
	replyAdded := func(method string, params json.RawMessage) hostAdminReply {
		if method != appwire.MethodEvenerHostProvisionApplyConfig {
			refusal := appwire.InvalidParams("unexpected remote method " + method)
			return hostAdminReply{wireErr: &refusal}
		}
		if len(params) > hostprovision.MaxApplyConfigBytes {
			refusal := appwire.InternalError("the request frame exceeds the transfer limit")
			return hostAdminReply{wireErr: &refusal}
		}
		var applied appwire.HostProvisionApplyConfigParams
		if err := json.Unmarshal(params, &applied); err != nil {
			t.Errorf("decode applyConfig: %v", err)
		}
		var results []appwire.ProvisionItemResult
		for _, server := range applied.MCPServers {
			results = append(results, workerResult("mcp:"+server.Name, appwire.ProvisionCategoryUserFiles, server.Name, appwire.ProvisionResultAdded))
		}
		for _, command := range applied.Commands {
			results = append(results, workerResult("command:"+command.Name, appwire.ProvisionCategoryUserFiles, command.Name, appwire.ProvisionResultAdded))
		}
		return hostAdminReply{result: appwire.HostProvisionApplyConfigResponse{Results: results}}
	}
	applyBatches := func(t *testing.T, fixture *provisionPlanFixture) []appwire.HostProvisionApplyConfigParams {
		t.Helper()
		var batches []appwire.HostProvisionApplyConfigParams
		for _, call := range fixture.calls() {
			if call.method != appwire.MethodEvenerHostProvisionApplyConfig {
				continue
			}
			if len(call.params) > hostprovision.MaxApplyConfigBytes {
				t.Fatalf("an applyConfig request carried %d bytes, want at most %d", len(call.params), hostprovision.MaxApplyConfigBytes)
			}
			var applied appwire.HostProvisionApplyConfigParams
			if err := json.Unmarshal(call.params, &applied); err != nil {
				t.Errorf("decode applyConfig: %v", err)
			}
			batches = append(batches, applied)
		}
		return batches
	}

	t.Run("splits entries totalling over the frame limit", func(t *testing.T) {
		fixture, _ := newProvisionWorkerFixture(t, replyAdded)
		const chunk = 4300 << 10
		servers := map[string]json.RawMessage{
			"big-a": json.RawMessage(`{"command":"run","args":["` + strings.Repeat("a", chunk) + `"]}`),
			"big-b": json.RawMessage(`{"command":"run","args":["` + strings.Repeat("b", chunk) + `"]}`),
			"big-c": json.RawMessage(`{"command":"run","args":["` + strings.Repeat("c", chunk) + `"]}`),
			"big-d": json.RawMessage(`{"command":"run","args":["` + strings.Repeat("d", chunk) + `"]}`),
		}
		writeFixtureMCPServers(t, fixture, servers)
		writeFixtureCommand(t, fixture, "one", []byte(strings.Repeat("x", 400<<10)))
		writeFixtureCommand(t, fixture, "two", []byte("second command\n"))
		record := runProvisionSelections(t, fixture, "worker-config-batches", []appwire.ProvisionSelection{
			{ID: "mcp:big-a"}, {ID: "mcp:big-b"}, {ID: "mcp:big-c"}, {ID: "mcp:big-d"},
			{ID: "command:one"}, {ID: "command:two"},
		})
		if record.State != hostops.StateComplete {
			t.Fatalf("state = %q, want complete: %+v", record.State, record.Result)
		}
		batches := applyBatches(t, fixture)
		if len(batches) < 2 {
			t.Fatalf("applyConfig batches = %d, want the entries split across more than one", len(batches))
		}
		report := record.Provision
		assertCountsMatchItems(t, report)
		for _, id := range []string{"mcp:big-a", "mcp:big-b", "mcp:big-c", "mcp:big-d", "command:one", "command:two"} {
			if item := recordItem(t, report, id); item.Action != appwire.ProvisionResultAdded {
				t.Fatalf("%s action = %q, want added (reason %q)", id, item.Action, item.Reason)
			}
		}
	})

	t.Run("isolates an individually oversized entry", func(t *testing.T) {
		fixture, _ := newProvisionWorkerFixture(t, replyAdded)
		servers := map[string]json.RawMessage{
			"oversized": json.RawMessage(`{"command":"run","args":["` + strings.Repeat("o", 13<<20) + `"]}`),
			"small":     json.RawMessage(`{"command":"run"}`),
		}
		writeFixtureMCPServers(t, fixture, servers)
		writeFixtureCommand(t, fixture, "tiny", []byte("tiny command\n"))
		record := runProvisionSelections(t, fixture, "worker-config-oversized", []appwire.ProvisionSelection{
			{ID: "mcp:oversized"},
			{ID: "mcp:small"},
			{ID: "command:tiny"},
		})
		if record.State != hostops.StateFailed {
			t.Fatalf("state = %q, want failed for the oversized entry: %+v", record.State, record.Result)
		}
		report := record.Provision
		assertCountsMatchItems(t, report)
		if item := recordItem(t, report, "mcp:oversized"); item.Action != appwire.ProvisionResultFailed {
			t.Fatalf("mcp:oversized action = %q, want failed", item.Action)
		}
		for _, call := range fixture.calls() {
			if call.method != appwire.MethodEvenerHostProvisionApplyConfig {
				continue
			}
			var applied appwire.HostProvisionApplyConfigParams
			if err := json.Unmarshal(call.params, &applied); err != nil {
				t.Errorf("decode applyConfig: %v", err)
			}
			for _, server := range applied.MCPServers {
				if server.Name == "oversized" {
					t.Fatal("the worker sent an entry that individually exceeds the transfer limit")
				}
			}
		}
		for _, id := range []string{"mcp:small", "command:tiny"} {
			if item := recordItem(t, report, id); item.Action != appwire.ProvisionResultAdded {
				t.Fatalf("%s action = %q, want added alongside the isolated oversized entry", id, item.Action)
			}
		}
	})
}
