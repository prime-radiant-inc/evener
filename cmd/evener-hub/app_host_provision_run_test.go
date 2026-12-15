package hub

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
	"primeradiant.com/evener/internal/testwait"
)

type provisionRunFixture struct {
	provisioner *hubHostProvisioner
	manager     *hubHostManager
	store       *hostops.Store
	entry       hostreg.Host
}

func newProvisionRunFixture(t *testing.T, online bool, handshake ...func(string, *appwire.Client) (appwire.InitializeResponse, bool)) *provisionRunFixture {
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

	reg, err := hostreg.New([]hostreg.Host{entry})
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
	cfg := hubcore.WebConfig{
		RemoteHostRegistry:   reg,
		RemoteHostOpsStore:   store,
		RemoteHostConfigPath: configPath,
		RemoteHostClientIfAttached: func(string) (*appwire.Client, bool) {
			if !online {
				return nil, false
			}
			return &appwire.Client{}, true
		},
		HubBootID: "test-boot",
	}
	if len(handshake) > 0 {
		cfg.RemoteHostHandshake = handshake[0]
	}
	manager := newHubHostManager(sources, nil, cfg, configPath, reg, nil)
	admin := newHubHostAdminController(newRecordingBroadcaster(), reg, sources)
	manager.testOnlyProvisionWork = func(context.Context, string) {}
	return &provisionRunFixture{
		provisioner: &hubHostProvisioner{hosts: manager, admin: admin},
		manager:     manager,
		store:       store,
		entry:       entry,
	}
}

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

func awaitProvisionSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	timer := time.NewTimer(testwait.Budget(t))
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
		t.Fatalf("timed out waiting for %s", what)
	}
}

func waitHostGateReleased(t *testing.T, gate hostops.Gate, host string) {
	t.Helper()
	testwait.UntilSeen(t, fmt.Sprintf("host gate %s to be released", host), func() (bool, string) {
		release, err := gate.TryAcquire(host, hostops.Holder{Kind: hostops.HolderManager, Activity: "test"})
		if err == nil {
			release()
			return true, ""
		}
		return false, fmt.Sprintf("provisioning worker still holds host gate: %v", err)
	})
}

func unexpectedMethodReply(method string) hostAdminReply {
	refusal := appwire.InvalidParams("unexpected remote method " + method)
	return hostAdminReply{wireErr: &refusal}
}

func decodeWorkerParams[T any](t *testing.T, raw json.RawMessage) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Errorf("decode %T: %v", out, err)
	}
	return out
}

func replyApplyConfigAdded(t *testing.T, params json.RawMessage) hostAdminReply {
	t.Helper()
	applied := decodeWorkerParams[appwire.HostProvisionApplyConfigParams](t, params)
	var results []appwire.ProvisionItemResult
	for _, s := range applied.MCPServers {
		results = append(results, workerResult("mcp:"+s.Name, appwire.ProvisionCategoryUserFiles, s.Name, appwire.ProvisionResultAdded))
	}
	for _, sk := range applied.Skills {
		results = append(results, workerResult("skill:"+sk.Name, appwire.ProvisionCategoryUserFiles, sk.Name, appwire.ProvisionResultAdded))
	}
	for _, cmd := range applied.Commands {
		results = append(results, workerResult("command:"+cmd.Name, appwire.ProvisionCategoryUserFiles, cmd.Name, appwire.ProvisionResultAdded))
	}
	return hostAdminReply{result: appwire.HostProvisionApplyConfigResponse{Results: results}}
}

func applyConfigBatches(t *testing.T, calls []hostAdminCall, checkMax bool) []appwire.HostProvisionApplyConfigParams {
	t.Helper()
	var batches []appwire.HostProvisionApplyConfigParams
	for _, call := range calls {
		if call.method != appwire.MethodEvenerHostProvisionApplyConfig {
			continue
		}
		if checkMax && len(call.params) > hostprovision.MaxApplyConfigBytes {
			t.Fatalf("applyConfig request carried %d bytes, want <= %d", len(call.params), hostprovision.MaxApplyConfigBytes)
		}
		batches = append(batches, decodeWorkerParams[appwire.HostProvisionApplyConfigParams](t, call.params))
	}
	return batches
}

func newProvisionWorkerFixture(
	t *testing.T, handle func(method string, params json.RawMessage) hostAdminReply,
) (*provisionPlanFixture, string) {
	t.Helper()
	client, calls, _ := newScriptedAdminClient(t, handle)
	return newProvisionWorkerStoreFixture(t, client, calls)
}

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
	// The worker writes the terminal record and releases the host gate before
	// its tracked goroutine exits; waiting on that goroutine is the completion
	// signal rather than a polling deadline around store.Record.
	fixture.manager.cfg.opsWG.Wait()
	record, ok := fixture.store.Record(resp.ID)
	if !ok {
		t.Fatalf("provision operation %s has no record after its worker exited", resp.ID)
	}
	switch record.State {
	case hostops.StateComplete, hostops.StateFailed, hostops.StateInterrupted:
	default:
		t.Fatalf("provision operation %s exited with non-terminal state %q: %+v", resp.ID, record.State, record)
	}
	return record
}

func workerResult(id string, category appwire.ProvisionCategory, label string, action appwire.ProvisionResultAction) appwire.ProvisionItemResult {
	return appwire.ProvisionItemResult{ID: id, Category: category, Label: label, Action: action}
}

func methodIndex(calls []hostAdminCall, method string) int {
	for i, call := range calls {
		if call.method == method {
			return i
		}
	}
	return -1
}

func methodCount(calls []hostAdminCall, method string) int {
	count := 0
	for _, call := range calls {
		if call.method == method {
			count++
		}
	}
	return count
}

func assertCountsMatchItems(t *testing.T, report *appwire.ProvisionReport) {
	t.Helper()
	if report == nil {
		t.Fatal("provision record carries no report")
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
		t.Fatalf("aggregate counts do not match items: %+v", report)
	}
}

func recordItem(t *testing.T, report *appwire.ProvisionReport, id string) appwire.ProvisionItemResult {
	t.Helper()
	for _, item := range report.Items {
		if item.ID == id {
			return item
		}
	}
	t.Fatalf("report has no item %q: %+v", id, report.Items)
	return appwire.ProvisionItemResult{}
}

func assertRecordOutcome(t *testing.T, record hostops.Record, wantState hostops.State, wantActions map[string]appwire.ProvisionResultAction) {
	t.Helper()
	if record.State != wantState {
		t.Fatalf("state = %q, want %q: %+v", record.State, wantState, record.Result)
	}
	assertCountsMatchItems(t, record.Provision)
	for id, want := range wantActions {
		if item := recordItem(t, record.Provision, id); item.Action != want {
			t.Fatalf("%s action = %q, want %q (reason %q)", id, item.Action, want, item.Reason)
		}
	}
}

func localInstanceEntry(t *testing.T, fixture *provisionPlanFixture, name string) appwire.InstanceEntry {
	t.Helper()
	listing, _, _, err := fixture.provisioner.instances.inspectProvisionSnapshot()
	if err != nil {
		t.Fatalf("inspectProvisionSnapshot: %v", err)
	}
	for _, entry := range listing.Instances {
		if strings.EqualFold(strings.TrimSpace(entry.Name), name) {
			return entry
		}
	}
	for _, d := range listing.AvailableProviders {
		if d.Setup != nil && strings.EqualFold(strings.TrimSpace(d.Setup.Name), name) {
			return *d.Setup
		}
	}
	t.Fatalf("controller listing has no instance %q", name)
	return appwire.InstanceEntry{}
}

func seedSizedSkills(t *testing.T, configRoot string, files, fileSize int, names ...string) []appwire.ProvisionSelection {
	t.Helper()
	block := bytes.Repeat([]byte{'x'}, fileSize)
	selections := make([]appwire.ProvisionSelection, 0, len(names))
	for _, name := range names {
		dir := filepath.Join(configRoot, "skills", name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("bulk skill\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		for i := range files {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("part-%d.bin", i)), block, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		selections = append(selections, appwire.ProvisionSelection{ID: "skill:" + name})
	}
	return selections
}

func seedRunPluginRegistry(t *testing.T, fixture *provisionPlanFixture, names ...string) {
	t.Helper()
	root := fixture.provisioner.plugins.mgr.Root
	const entry = `{"installPath":%q,"version":"1.0.0","installedAt":"2026-01-01T00:00:00Z","lastUpdated":"2026-01-01T00:00:00Z","enabled":true,"autoUpgrade":false,"source":{"source":"github","repo":"owner/repo"}}`
	entries := make([]string, 0, len(names))
	for _, name := range names {
		installPath := filepath.Join(root, "plugins", name)
		if err := os.MkdirAll(installPath, 0o700); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, fmt.Sprintf("%q:[%s]", name+"@m", fmt.Sprintf(entry, installPath)))
	}
	body := `{"version":2,"plugins":{` + strings.Join(entries, ",") + `}}`
	if err := os.WriteFile(filepath.Join(root, "installed_plugins.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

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
				t.Fatal("Run accepted malformed request, want InvalidParams")
			} else {
				assertWireCode(t, err, appwire.CodeInvalidParams)
			}
		})
	}
	if records := fixture.store.Records(); len(records) != 0 {
		t.Fatalf("refused admissions created %d records, want 0", len(records))
	}

	first, err := fixture.provisioner.Run(context.Background(), provisionRunParams("op-replay"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if first.ID == "" || first.ClientOperationID != "op-replay" || first.State != appwire.OperationStatePending {
		t.Fatalf("run response = %+v, want pending record echoing op-replay", first)
	}
	waitOperationState(t, fixture.store, first.ID, hostops.StateComplete)
	waitHostGateReleased(t, fixture.manager.cfg.gate, fixture.entry.Name)

	release, err := fixture.manager.cfg.gate.TryAcquire(fixture.entry.Name, hostops.Holder{
		Kind: hostops.HolderOperation, OperationID: "00000000000000000042",
	})
	if err != nil {
		t.Fatalf("hold gate: %v", err)
	}
	defer release()
	stale := provisionRunParams("op-replay")
	stale.Generation = 99
	stale.IncarnationID = "inc-99"
	replay, err := fixture.provisioner.Run(context.Background(), stale)
	if err != nil {
		t.Fatalf("dedup replay refused: %v", err)
	}
	if replay.ID != first.ID || replay.ClientOperationID != first.ClientOperationID || len(fixture.store.Records()) != 1 {
		t.Fatalf("replay = %+v, records = %d, want existing %+v", replay, len(fixture.store.Records()), first)
	}
}

func TestProvisionRun_AdmissionFences(t *testing.T) {
	t.Run("bridge origin refused", func(t *testing.T) {
		m := testHostManager([]hostreg.Host{{Name: "m4", SSH: "m4.example"}}, nil)
		ctx := withHostRoutingOrigin(context.Background(), hostRoutingOriginBridge)
		if _, err := (&hubHostProvisioner{hosts: m}).Run(ctx, provisionRunParams("op-bridge")); err == nil {
			t.Fatal("bridge-originated Run accepted, want InvalidParams")
		} else {
			assertWireCode(t, err, appwire.CodeInvalidParams)
		}
		if len(m.cfg.hosts.All()) != 1 {
			t.Fatal("refused bridge run mutated host set")
		}
	})

	for _, tc := range []struct {
		name     string
		online   bool
		setup    func(t *testing.T, f *provisionRunFixture, p *appwire.HostProvisionRunParams) (remnantID string)
		hs       func(string, *appwire.Client) (appwire.InitializeResponse, bool)
		wantInfo appwire.ErrorInfo
		wantCode int
	}{
		{
			name: "remnant", online: true,
			setup: func(t *testing.T, f *provisionRunFixture, _ *appwire.HostProvisionRunParams) string {
				return seedOpenRemnant(t, f.manager, f.entry.Name)
			},
			wantInfo: appwire.ErrorRemnantOpen, wantCode: appwire.CodeConflict,
		},
		{
			name: "busy operation", online: true,
			setup: func(t *testing.T, f *provisionRunFixture, _ *appwire.HostProvisionRunParams) string {
				rel, err := f.manager.cfg.gate.TryAcquire(f.entry.Name, hostops.Holder{Kind: hostops.HolderOperation, OperationID: "00000000000000000042"})
				if err != nil {
					t.Fatalf("hold gate: %v", err)
				}
				t.Cleanup(rel)
				return ""
			},
			wantInfo: appwire.ErrorHostBusyOperation, wantCode: appwire.CodeConflict,
		},
		{
			name: "busy transient", online: true,
			setup: func(t *testing.T, f *provisionRunFixture, _ *appwire.HostProvisionRunParams) string {
				rel, err := f.manager.cfg.gate.TryAcquire(f.entry.Name, hostops.Holder{Kind: hostops.HolderManager, Activity: "attach"})
				if err != nil {
					t.Fatalf("hold gate: %v", err)
				}
				t.Cleanup(rel)
				return ""
			},
			wantInfo: appwire.ErrorHostBusyTransient, wantCode: appwire.CodeConflict,
		},
		{
			name: "detached", online: false,
			wantInfo: appwire.ErrorHostDetached, wantCode: appwire.CodeUnavailable,
		},
		{
			name: "stale binding", online: true,
			setup: func(_ *testing.T, _ *provisionRunFixture, p *appwire.HostProvisionRunParams) string {
				p.Generation, p.IncarnationID = 6, "inc-6"
				return ""
			},
			wantInfo: appwire.ErrorStaleEntry, wantCode: appwire.CodeConflict,
		},
		{
			name: "non-bundle host", online: true,
			hs:       handshakeWithProvision("0.9.0", false),
			wantInfo: appwire.ErrorConflict, wantCode: appwire.CodeConflict,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var fixture *provisionRunFixture
			if tc.hs != nil {
				fixture = newProvisionRunFixture(t, tc.online, tc.hs)
			} else {
				fixture = newProvisionRunFixture(t, tc.online)
			}
			params := provisionRunParams("op-fence-" + tc.name)
			var remnantID string
			if tc.setup != nil {
				remnantID = tc.setup(t, fixture, &params)
			}
			_, err := fixture.provisioner.Run(context.Background(), params)
			info, data, code := deployWireInfo(t, err)
			if info != tc.wantInfo || code != tc.wantCode {
				t.Fatalf("refusal = (%q, code %d), want (%q, %d)", info, code, tc.wantInfo, tc.wantCode)
			}
			if remnantID != "" {
				var got string
				if uerr := json.Unmarshal(data["remnantId"], &got); uerr != nil || got != remnantID {
					t.Fatalf("remnantId = %q (%v), want %q", got, uerr, remnantID)
				}
			}
			if records := fixture.store.Records(); len(records) != 0 {
				t.Fatalf("refusal created records: %+v", records)
			}
		})
	}
}

func TestProvisionRun_WorkerLifetime(t *testing.T) {
	t.Run("survives RPC context cancellation", func(t *testing.T) {
		fixture := newProvisionRunFixture(t, true)
		started, releaseWorker := make(chan struct{}), make(chan struct{})
		fixture.manager.testOnlyProvisionWork = func(context.Context, string) {
			close(started)
			<-releaseWorker
		}
		ctx, cancel := context.WithCancel(context.Background())
		resp, err := fixture.provisioner.Run(ctx, provisionRunParams("op-cancel-rpc"))
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		awaitProvisionSignal(t, started, "worker start")
		cancel()
		close(releaseWorker)
		waitOperationState(t, fixture.store, resp.ID, hostops.StateComplete)
		waitHostGateReleased(t, fixture.manager.cfg.gate, fixture.entry.Name)
	})

	t.Run("controller shutdown marks interrupted and keeps flushed report", func(t *testing.T) {
		fixture := newProvisionRunFixture(t, true)
		flushed := make(chan struct{})
		report := &appwire.ProvisionReport{
			Added: 1,
			Items: []appwire.ProvisionItemResult{{
				ID: "provider:lunaroute", Category: appwire.ProvisionCategoryProviders, Label: "lunaroute", Action: appwire.ProvisionResultAdded,
			}},
		}
		fixture.manager.testOnlyProvisionWork = func(ctx context.Context, id string) {
			if _, err := fixture.store.Transition(id, hostops.StateRunning, func(record *hostops.Record) {
				record.Provision = report
			}); err != nil {
				t.Errorf("flush report: %v", err)
			}
			close(flushed)
			<-ctx.Done()
		}
		resp, err := fixture.provisioner.Run(context.Background(), provisionRunParams("op-shutdown"))
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		awaitProvisionSignal(t, flushed, "report flush")
		fixture.manager.ShutdownHostOperations(5 * time.Second)
		record := waitOperationState(t, fixture.store, resp.ID, hostops.StateInterrupted)
		if !reflect.DeepEqual(record.Provision, report) {
			t.Fatalf("interrupted report = %+v, want %+v", record.Provision, report)
		}
		waitHostGateReleased(t, fixture.manager.cfg.gate, fixture.entry.Name)
	})
}

// gateReleaseProbe wraps the per-host gate so a test can observe the exact
// instant the provisioning worker releases it: the first release of the host's
// gate reads the operation record the gate's holder promotion names. The worker
// must release the gate before that record's terminal state is written, so no
// client that observes a terminal record can still be refused busy by the
// finishing run's teardown.
type gateReleaseProbe struct {
	inner hostops.Gate
	store *hostops.Store
	host  string

	mu       sync.Mutex
	opID     string
	released bool
	state    hostops.State
	observed bool
}

func (g *gateReleaseProbe) TryAcquire(host string, holder hostops.Holder) (func(), error) {
	release, err := g.inner.TryAcquire(host, holder)
	if err != nil || host != g.host {
		return release, err
	}
	return func() {
		// The release is idempotent: the worker may call it once explicitly
		// and once more through its deferred backstop, and only the first
		// call observes the release instant.
		g.mu.Lock()
		first := !g.released
		g.released = true
		opID := g.opID
		g.mu.Unlock()
		if first && opID != "" {
			if record, ok := g.store.Record(opID); ok {
				g.mu.Lock()
				g.state, g.observed = record.State, true
				g.mu.Unlock()
			}
		}
		release()
	}, nil
}

func (g *gateReleaseProbe) HoldAs(host string, holder hostops.Holder) error {
	if host == g.host && holder.Kind == hostops.HolderOperation && strings.TrimSpace(holder.OperationID) != "" {
		g.mu.Lock()
		g.opID = holder.OperationID
		g.mu.Unlock()
	}
	return g.inner.HoldAs(host, holder)
}

func TestProvisionRun_ReleasesHostGateBeforeTerminalRecord(t *testing.T) {
	fixture := newProvisionRunFixture(t, true)
	probe := &gateReleaseProbe{inner: fixture.manager.cfg.gate, store: fixture.store, host: fixture.entry.Name}
	fixture.manager.cfg.gate = probe

	resp, err := fixture.provisioner.Run(context.Background(), provisionRunParams("op-gate-order"))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	waitOperationState(t, fixture.store, resp.ID, hostops.StateComplete)

	probe.mu.Lock()
	defer probe.mu.Unlock()
	if !probe.observed {
		t.Fatal("the probe never observed the worker's gate release")
	}
	if probe.state.Terminal() {
		t.Fatalf("the worker released the host gate after the record reached %q; a client that observed the terminal record could still be refused busy", probe.state)
	}
}

// The production worker path holds the same ordering the testOnly branch pins
// above: finish() releases the gate before it writes the completion record,
// so a client that polls the record to completion and immediately starts the
// next run is never refused busy by the finishing run's teardown.
func TestProvisionWorker_ReleasesHostGateBeforeCompletionRecord(t *testing.T) {
	fixture, _ := newProvisionWorkerFixture(t, func(method string, _ json.RawMessage) hostAdminReply {
		return unexpectedMethodReply(method)
	})
	if err := os.Remove(filepath.Join(fixture.configRoot, agent.UserDocFile)); err != nil {
		t.Fatal(err)
	}
	probe := &gateReleaseProbe{inner: fixture.manager.cfg.gate, store: fixture.store, host: fixture.hostEntry.Name}
	fixture.manager.cfg.gate = probe

	rec := runProvisionSelections(t, fixture, "worker-gate-order", []appwire.ProvisionSelection{{ID: "agents-doc", Overwrite: true}})
	assertRecordOutcome(t, rec, hostops.StateComplete, map[string]appwire.ProvisionResultAction{"agents-doc": appwire.ProvisionResultSkipped})

	probe.mu.Lock()
	defer probe.mu.Unlock()
	if !probe.observed {
		t.Fatal("the probe never observed the worker's gate release")
	}
	if probe.state.Terminal() {
		t.Fatalf("the worker released the host gate after the record reached %q; a client that observed the terminal record could still be refused busy", probe.state)
	}
}

func TestProvisionWorker_ExecutesInDependencyOrderAndSkipsFailedPrerequisites(t *testing.T) {
	var localInstances []appwire.InstanceEntry
	handle := func(method string, params json.RawMessage) hostAdminReply {
		switch method {
		case appwire.MethodEvenerInstanceList:
			return hostAdminReply{result: appwire.InstanceListResponse{Instances: localInstances}}
		case appwire.MethodEvenerHostProvisionApplyConfig:
			applied := decodeWorkerParams[appwire.HostProvisionApplyConfigParams](t, params)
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
		case appwire.MethodEvenerMarketplaceList, appwire.MethodEvenerMarketplaceAdd:
			return hostAdminReply{result: appwire.MarketplaceListResponse{}}
		case appwire.MethodEvenerPluginList:
			return hostAdminReply{result: appwire.PluginListResponse{}}
		case appwire.MethodEvenerPluginInstall:
			return hostAdminReply{result: appwire.PluginListResponse{Plugins: []appwire.PluginEntry{{Plugin: "p", Marketplace: "m", Enabled: true}}}}
		case appwire.MethodEvenerSettingsAgentsDocGet:
			return hostAdminReply{result: appwire.AgentsDocResponse{Exists: false}}
		case appwire.MethodEvenerSettingsAgentsDocSet:
			return hostAdminReply{result: appwire.AgentsDocResponse{Exists: true}}
		case appwire.MethodEvenerLaunchGetLayer:
			return hostAdminReply{result: appwire.LaunchConfigLayer{}}
		case appwire.MethodEvenerLaunchSetLayer:
			return hostAdminReply{result: appwire.LaunchConfigResolved{}}
		}
		return unexpectedMethodReply(method)
	}
	fixture, _ := newProvisionWorkerFixture(t, handle)
	localInstances = []appwire.InstanceEntry{localInstanceEntry(t, fixture, "lunaroute")}
	if err := fixture.creds.Set("shadowed-key", "sk-shadowed-dependency"); err != nil {
		t.Fatalf("seed dependent credential: %v", err)
	}
	record := runProvisionSelections(t, fixture, "worker-order", []appwire.ProvisionSelection{
		{ID: "provider:lunaroute"}, {ID: "provider:shadowed-key"},
		{ID: "cred:lunaroute"}, {ID: "cred:shadowed-key"},
		{ID: "marketplace:m"}, {ID: "plugin:p@m"},
		{ID: "agents-doc"}, {ID: "launch:model"}, {ID: "mcp:local"},
	})
	assertRecordOutcome(t, record, hostops.StateFailed, map[string]appwire.ProvisionResultAction{
		"provider:shadowed-key": appwire.ProvisionResultFailed,
		"cred:shadowed-key":     appwire.ProvisionResultSkipped,
		"cred:lunaroute":        appwire.ProvisionResultAdded,
		"agents-doc":            appwire.ProvisionResultAdded,
		"launch:model":          appwire.ProvisionResultAdded,
		"mcp:local":             appwire.ProvisionResultAdded,
		"marketplace:m":         appwire.ProvisionResultAdded,
		"plugin:p@m":            appwire.ProvisionResultAdded,
	})

	calls := fixture.calls()
	firstApply, lastApply := -1, -1
	for i, call := range calls {
		if call.method == appwire.MethodEvenerHostProvisionApplyConfig {
			if firstApply < 0 {
				firstApply = i
			}
			lastApply = i
		}
		if call.method == appwire.MethodEvenerAuthStatus && decodeWorkerParams[appwire.AuthStatusParams](t, call.params).Provider == "shadowed-key" {
			t.Fatal("worker dialed auth/status for failed provider's credential")
		}
		if call.method == appwire.MethodEvenerAuthApiKeyConditionalSet && decodeWorkerParams[appwire.ApiKeyConditionalSetParams](t, call.params).Provider == "shadowed-key" {
			t.Fatal("worker dialed conditionalSet for failed provider's credential")
		}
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
		if ordered[i-1].index < 0 || ordered[i].index < 0 || ordered[i-1].index >= ordered[i].index {
			t.Fatalf("call order invalid: %+v", ordered)
		}
	}
	if firstApply == lastApply {
		t.Fatal("user files did not get their own applyConfig call after providers")
	}
}

func TestProvisionWorker_MultiSkillBatchingUnder12MiB(t *testing.T) {
	fixture, _ := newProvisionWorkerFixture(t, func(method string, params json.RawMessage) hostAdminReply {
		if method != appwire.MethodEvenerHostProvisionApplyConfig {
			return unexpectedMethodReply(method)
		}
		return replyApplyConfigAdded(t, params)
	})
	selections := seedSizedSkills(t, fixture.configRoot, 5, hostprovision.MaxSkillFileBytes, "bulk-0", "bulk-1", "bulk-2", "bulk-3", "bulk-4")
	record := runProvisionSelections(t, fixture, "worker-skill-batches", selections)
	assertRecordOutcome(t, record, hostops.StateComplete, nil)
	if record.Provision.Added != 5 {
		t.Fatalf("report = %+v, want 5 added skills", record.Provision)
	}
	batches := applyConfigBatches(t, fixture.calls(), true)
	if len(batches) < 2 {
		t.Fatalf("5 oversized skills traveled in %d batches, want >= 2", len(batches))
	}
	for _, batch := range batches {
		encoded := 0
		for _, sk := range batch.Skills {
			for _, f := range sk.Files {
				encoded += len(f.ContentBase64)
			}
		}
		if encoded > hostprovision.SkillBatchTargetBytes {
			t.Fatalf("skill batch encoded %d bytes > target %d", encoded, hostprovision.SkillBatchTargetBytes)
		}
	}
	if len(record.Progress) < len(batches) {
		t.Fatalf("progress entries = %d, want >= %d batches", len(record.Progress), len(batches))
	}
}

func TestProvisionWorker_CredentialsRespectOverwriteAndGoogleJSONOptIn(t *testing.T) {
	t.Run("store skipped without overwrite, env delegates to host, JSON sent with fingerprint", func(t *testing.T) {
		var localInstances []appwire.InstanceEntry
		fixture, _ := newProvisionWorkerFixture(t, func(method string, params json.RawMessage) hostAdminReply {
			switch method {
			case appwire.MethodEvenerAuthStatus:
				switch decodeWorkerParams[appwire.AuthStatusParams](t, params).Provider {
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
				return hostAdminReply{result: appwire.ApiKeyConditionalSetResponse{Action: "skipped", Reason: "env supplies credential"}}
			case appwire.MethodEvenerAuthCredentialJsonSet:
				return hostAdminReply{result: appwire.AuthStatusResponse{ActiveSource: "store", HasStoredFile: true}}
			}
			return unexpectedMethodReply(method)
		})
		localInstances = []appwire.InstanceEntry{
			localInstanceEntry(t, fixture, "lunaroute"),
			localInstanceEntry(t, fixture, "vertex-arc"),
			localInstanceEntry(t, fixture, "shadowed-key"),
		}
		if err := fixture.creds.Set("shadowed-key", "sk-shadowed-secret"); err != nil {
			t.Fatal(err)
		}
		record := runProvisionSelections(t, fixture, "worker-credential-skip", []appwire.ProvisionSelection{
			{ID: "cred:lunaroute"}, {ID: "cred:vertex-arc"}, {ID: "cred:shadowed-key"},
		})
		assertRecordOutcome(t, record, hostops.StateComplete, map[string]appwire.ProvisionResultAction{
			"cred:lunaroute":    appwire.ProvisionResultSkipped,
			"cred:vertex-arc":   appwire.ProvisionResultAdded,
			"cred:shadowed-key": appwire.ProvisionResultSkipped,
		})
		var condLunaroute, condShadowed, jsonSets int
		for _, call := range fixture.calls() {
			switch call.method {
			case appwire.MethodEvenerAuthApiKeyConditionalSet:
				p := decodeWorkerParams[appwire.ApiKeyConditionalSetParams](t, call.params)
				switch p.Provider {
				case "lunaroute":
					condLunaroute++
				case "shadowed-key":
					condShadowed++
					if p.ExpectedSource != "env:SHADOWED_KEY" {
						t.Fatalf("ExpectedSource = %q, want env:SHADOWED_KEY", p.ExpectedSource)
					}
				}
			case appwire.MethodEvenerAuthCredentialJsonSet:
				p := decodeWorkerParams[appwire.AuthCredentialJsonSetParams](t, call.params)
				jsonSets++
				if p.Provider != "vertex-arc" || p.Value != planCredentialJSON || p.ExpectedEndpointFingerprint != "vertex-endpoint-fp" {
					t.Fatalf("credentialJson/set = %+v", p)
				}
			}
		}
		if condLunaroute != 0 || condShadowed != 1 || jsonSets != 1 {
			t.Fatalf("calls: lunaroute=%d shadowed=%d json=%d, want 0/1/1", condLunaroute, condShadowed, jsonSets)
		}
	})

	t.Run("overwrite replaces host store value with observed fences", func(t *testing.T) {
		var localInstances []appwire.InstanceEntry
		fixture, _ := newProvisionWorkerFixture(t, func(method string, params json.RawMessage) hostAdminReply {
			switch method {
			case appwire.MethodEvenerAuthStatus:
				return hostAdminReply{result: appwire.AuthStatusResponse{ActiveSource: "store", HasStoredFile: true, ConfigRevision: "rev-1"}}
			case appwire.MethodEvenerInstanceList:
				return hostAdminReply{result: appwire.InstanceListResponse{Instances: localInstances}}
			case appwire.MethodEvenerAuthApiKeyConditionalSet:
				p := decodeWorkerParams[appwire.ApiKeyConditionalSetParams](t, params)
				if p.ExpectedSource != "store" || p.ExpectedRevision != "rev-1" {
					t.Errorf("fences = (%q, %q), want (store, rev-1)", p.ExpectedSource, p.ExpectedRevision)
				}
				return hostAdminReply{result: appwire.ApiKeyConditionalSetResponse{Action: "updated"}}
			}
			return unexpectedMethodReply(method)
		})
		localInstances = []appwire.InstanceEntry{localInstanceEntry(t, fixture, "lunaroute")}
		record := runProvisionSelections(t, fixture, "worker-credential-overwrite", []appwire.ProvisionSelection{
			{ID: "cred:lunaroute", Overwrite: true},
		})
		assertRecordOutcome(t, record, hostops.StateComplete, map[string]appwire.ProvisionResultAction{
			"cred:lunaroute": appwire.ProvisionResultUpdated,
		})
	})

	t.Run("unselected Google JSON is never sent", func(t *testing.T) {
		fixture, _ := newProvisionWorkerFixture(t, func(method string, params json.RawMessage) hostAdminReply {
			if method == appwire.MethodEvenerAuthStatus {
				if decodeWorkerParams[appwire.AuthStatusParams](t, params).Provider == "vertex-arc" {
					t.Error("worker read status of unselected Google instance")
				}
				return hostAdminReply{result: appwire.AuthStatusResponse{ActiveSource: "store"}}
			}
			return unexpectedMethodReply(method)
		})
		record := runProvisionSelections(t, fixture, "worker-credential-unselected", []appwire.ProvisionSelection{{ID: "cred:lunaroute"}})
		assertRecordOutcome(t, record, hostops.StateComplete, nil)
	})

	t.Run("unrecognized stored JSON is skipped before any remote call", func(t *testing.T) {
		fixture, storePath := newProvisionWorkerFixture(t, func(method string, _ json.RawMessage) hostAdminReply {
			return unexpectedMethodReply(method)
		})
		const leaked = "secret-json-doc"
		if err := fixture.creds.Set("custom", `{"custom_token":"`+leaked+`"}`); err != nil {
			t.Fatal(err)
		}
		record := runProvisionSelections(t, fixture, "worker-credential-unrecognized", []appwire.ProvisionSelection{
			{ID: "cred:custom", Overwrite: true},
		})
		assertRecordOutcome(t, record, hostops.StateComplete, map[string]appwire.ProvisionResultAction{
			"cred:custom": appwire.ProvisionResultSkipped,
		})
		if got := nonInitMethods(fixture.calls()); len(got) != 0 {
			t.Fatalf("worker dialed remote for unrecognized credential: %v", got)
		}
		raw, err := os.ReadFile(storePath)
		if err != nil {
			t.Fatal(err)
		}
		assertNoSecrets(t, "operations.json", string(raw), map[string]string{"unrecognized doc": leaked})
	})
}

func TestProvisionWorker_PluginDependenciesAndRefresh(t *testing.T) {
	ownerRepo := appwire.MarketplaceSourceInput{Kind: "github", Repo: "owner/repo"}
	otherRepo := appwire.MarketplaceSourceInput{Kind: "github", Repo: "someone-else/repo"}

	t.Run("marketplace list failure blocks plugins without dialing plugin RPCs", func(t *testing.T) {
		fixture, _ := newProvisionWorkerFixture(t, func(method string, _ json.RawMessage) hostAdminReply {
			if method == appwire.MethodEvenerMarketplaceList {
				r := appwire.InternalError("marketplace registry unreadable")
				return hostAdminReply{wireErr: &r}
			}
			return unexpectedMethodReply(method)
		})
		record := runProvisionSelections(t, fixture, "worker-mkt-list-fail", []appwire.ProvisionSelection{
			{ID: "marketplace:m"}, {ID: "plugin:p@m"},
		})
		assertRecordOutcome(t, record, hostops.StateFailed, map[string]appwire.ProvisionResultAction{
			"marketplace:m": appwire.ProvisionResultFailed,
			"plugin:p@m":    appwire.ProvisionResultSkipped,
		})
	})

	t.Run("stalled marketplace fetch times out and releases gate", func(t *testing.T) {
		release := make(chan struct{})
		var once sync.Once
		handle := func(method string, _ json.RawMessage) hostAdminReply {
			switch method {
			case appwire.MethodEvenerHostProvisionApplyConfig:
				return hostAdminReply{result: appwire.HostProvisionApplyConfigResponse{Results: []appwire.ProvisionItemResult{
					workerResult("provider:lunaroute", appwire.ProvisionCategoryProviders, "lunaroute", appwire.ProvisionResultAdded),
				}}}
			case appwire.MethodEvenerMarketplaceList:
				return hostAdminReply{result: appwire.MarketplaceListResponse{}}
			case appwire.MethodEvenerMarketplaceAdd:
				<-release
				return hostAdminReply{result: appwire.MarketplaceListResponse{}}
			case appwire.MethodEvenerPluginList:
				return hostAdminReply{result: appwire.PluginListResponse{}}
			}
			return unexpectedMethodReply(method)
		}
		client, calls, _ := scriptedAdminRemote(t, handle, true)
		fixture, _ := newProvisionWorkerStoreFixture(t, client, calls)
		t.Cleanup(func() { once.Do(func() { close(release) }) })
		prev := provisionPluginFetchTimeout
		provisionPluginFetchTimeout = 50 * time.Millisecond
		t.Cleanup(func() { provisionPluginFetchTimeout = prev })

		record := runProvisionSelections(t, fixture, "worker-stalled-mkt", []appwire.ProvisionSelection{
			{ID: "provider:lunaroute"}, {ID: "marketplace:m"}, {ID: "plugin:p@m"},
		})
		assertRecordOutcome(t, record, hostops.StateFailed, map[string]appwire.ProvisionResultAction{
			"provider:lunaroute": appwire.ProvisionResultAdded,
			"marketplace:m":      appwire.ProvisionResultFailed,
			"plugin:p@m":         appwire.ProvisionResultSkipped,
		})
		if methodIndex(fixture.calls(), appwire.MethodEvenerPluginInstall) >= 0 {
			t.Fatal("worker installed plugin from failed marketplace")
		}
		waitHostGateReleased(t, fixture.manager.cfg.gate, fixture.hostEntry.Name)
	})

	t.Run("remote source mismatch skips plugin unless marketplace overwritten", func(t *testing.T) {
		script := func(method string, _ json.RawMessage) hostAdminReply {
			switch method {
			case appwire.MethodEvenerMarketplaceList:
				return hostAdminReply{result: appwire.MarketplaceListResponse{Marketplaces: []appwire.MarketplaceEntry{{Name: "m", Source: otherRepo}}}}
			case appwire.MethodEvenerMarketplaceEdit:
				return hostAdminReply{result: appwire.MarketplaceListResponse{}}
			case appwire.MethodEvenerPluginList:
				return hostAdminReply{result: appwire.PluginListResponse{}}
			case appwire.MethodEvenerPluginInstall:
				return hostAdminReply{result: appwire.PluginListResponse{Plugins: []appwire.PluginEntry{{Plugin: "p", Marketplace: "m", Enabled: true}}}}
			}
			return unexpectedMethodReply(method)
		}
		fxSkip, _ := newProvisionWorkerFixture(t, script)
		recSkip := runProvisionSelections(t, fxSkip, "worker-src-skip", []appwire.ProvisionSelection{{ID: "plugin:p@m"}})
		assertRecordOutcome(t, recSkip, hostops.StateComplete, map[string]appwire.ProvisionResultAction{"plugin:p@m": appwire.ProvisionResultSkipped})
		if methodIndex(fxSkip.calls(), appwire.MethodEvenerPluginInstall) >= 0 {
			t.Fatal("worker installed plugin despite marketplace source mismatch")
		}

		fxOver, _ := newProvisionWorkerFixture(t, script)
		recOver := runProvisionSelections(t, fxOver, "worker-src-overwrite", []appwire.ProvisionSelection{
			{ID: "marketplace:m", Overwrite: true}, {ID: "plugin:p@m"},
		})
		assertRecordOutcome(t, recOver, hostops.StateComplete, map[string]appwire.ProvisionResultAction{
			"marketplace:m": appwire.ProvisionResultUpdated, "plugin:p@m": appwire.ProvisionResultAdded,
		})
	})

	t.Run("existing plugin flags respect overwrite", func(t *testing.T) {
		flagMethods := []string{appwire.MethodEvenerPluginEnable, appwire.MethodEvenerPluginDisable, appwire.MethodEvenerPluginSetAutoUpgrade}
		script := func(method string, _ json.RawMessage) hostAdminReply {
			switch method {
			case appwire.MethodEvenerMarketplaceList:
				return hostAdminReply{result: appwire.MarketplaceListResponse{Marketplaces: []appwire.MarketplaceEntry{{Name: "m", Source: ownerRepo}}}}
			case appwire.MethodEvenerPluginList:
				return hostAdminReply{result: appwire.PluginListResponse{Plugins: []appwire.PluginEntry{{Plugin: "p", Marketplace: "m", Enabled: false, AutoUpgrade: true}}}}
			case appwire.MethodEvenerPluginEnable, appwire.MethodEvenerPluginDisable, appwire.MethodEvenerPluginSetAutoUpgrade:
				return hostAdminReply{result: appwire.PluginListResponse{}}
			}
			return unexpectedMethodReply(method)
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
			fixture, _ := newProvisionWorkerFixture(t, script)
			rec := runProvisionSelections(t, fixture, "worker-flags-"+tc.name, []appwire.ProvisionSelection{{ID: "plugin:p@m", Overwrite: tc.overwrite}})
			assertRecordOutcome(t, rec, hostops.StateComplete, map[string]appwire.ProvisionResultAction{"plugin:p@m": tc.wantAction})
			mutated := false
			for _, m := range flagMethods {
				mutated = mutated || methodIndex(fixture.calls(), m) >= 0
			}
			if mutated != tc.wantMutated {
				t.Fatalf("%s: mutated = %v, want %v", tc.name, mutated, tc.wantMutated)
			}
		}
	})

	t.Run("directory marketplace and plugin skipped without mutation RPCs", func(t *testing.T) {
		fixture, _ := newProvisionWorkerFixture(t, func(method string, _ json.RawMessage) hostAdminReply {
			switch method {
			case appwire.MethodEvenerMarketplaceList:
				return hostAdminReply{result: appwire.MarketplaceListResponse{}}
			case appwire.MethodEvenerPluginList:
				return hostAdminReply{result: appwire.PluginListResponse{}}
			}
			return unexpectedMethodReply(method)
		})
		rec := runProvisionSelections(t, fixture, "worker-dir-mkt", []appwire.ProvisionSelection{
			{ID: "marketplace:local", Overwrite: true}, {ID: "plugin:r@local", Overwrite: true},
		})
		assertRecordOutcome(t, rec, hostops.StateComplete, map[string]appwire.ProvisionResultAction{
			"marketplace:local": appwire.ProvisionResultSkipped, "plugin:r@local": appwire.ProvisionResultSkipped,
		})
	})

	t.Run("stale catalog refreshed once, installed skips refresh, catalog hit avoids refresh", func(t *testing.T) {
		var refreshed atomic.Bool
		staleScript := func(method string, params json.RawMessage) hostAdminReply {
			switch method {
			case appwire.MethodEvenerMarketplaceList:
				return hostAdminReply{result: appwire.MarketplaceListResponse{Marketplaces: []appwire.MarketplaceEntry{{Name: "m", Source: ownerRepo}}}}
			case appwire.MethodEvenerPluginList:
				return hostAdminReply{result: appwire.PluginListResponse{Plugins: []appwire.PluginEntry{{Plugin: "existing", Marketplace: "m", Enabled: true}}}}
			case appwire.MethodEvenerMarketplaceBrowse:
				return hostAdminReply{result: appwire.MarketplaceBrowseResponse{Name: "m", Plugins: []appwire.MarketplaceCatalogPlugin{{Name: "existing"}}}}
			case appwire.MethodEvenerMarketplaceRefresh:
				refreshed.Store(true)
				return hostAdminReply{result: appwire.MarketplaceListResponse{}}
			case appwire.MethodEvenerPluginInstall:
				ref := decodeWorkerParams[appwire.PluginRefParams](t, params)
				if !refreshed.Load() {
					r := appwire.InvalidParams("unknown plugin " + ref.Plugin)
					return hostAdminReply{wireErr: &r}
				}
				return hostAdminReply{result: appwire.PluginListResponse{Plugins: []appwire.PluginEntry{{Plugin: ref.Plugin, Marketplace: ref.Marketplace, Enabled: true}}}}
			}
			return unexpectedMethodReply(method)
		}

		fxRefresh, _ := newProvisionWorkerFixture(t, staleScript)
		seedRunPluginRegistry(t, fxRefresh, "existing", "new-a", "new-b")
		rec := runProvisionSelections(t, fxRefresh, "worker-refresh-once", []appwire.ProvisionSelection{
			{ID: "plugin:existing@m"}, {ID: "plugin:new-a@m"}, {ID: "plugin:new-b@m"},
		})
		assertRecordOutcome(t, rec, hostops.StateComplete, map[string]appwire.ProvisionResultAction{
			"plugin:existing@m": appwire.ProvisionResultUnchanged,
			"plugin:new-a@m":    appwire.ProvisionResultAdded,
			"plugin:new-b@m":    appwire.ProvisionResultAdded,
		})
		calls := fxRefresh.calls()
		if methodCount(calls, appwire.MethodEvenerMarketplaceBrowse) != 1 ||
			methodCount(calls, appwire.MethodEvenerMarketplaceRefresh) != 1 ||
			methodCount(calls, appwire.MethodEvenerPluginInstall) != 2 ||
			methodIndex(calls, appwire.MethodEvenerMarketplaceRefresh) > methodIndex(calls, appwire.MethodEvenerPluginInstall) {
			t.Fatalf("unexpected refresh/install call sequence: %v", nonInitMethods(calls))
		}

		refreshed.Store(false)
		fxInstalled, _ := newProvisionWorkerFixture(t, staleScript)
		seedRunPluginRegistry(t, fxInstalled, "existing")
		recInst := runProvisionSelections(t, fxInstalled, "worker-refresh-installed", []appwire.ProvisionSelection{{ID: "plugin:existing@m"}})
		assertRecordOutcome(t, recInst, hostops.StateComplete, map[string]appwire.ProvisionResultAction{"plugin:existing@m": appwire.ProvisionResultUnchanged})
		if methodIndex(fxInstalled.calls(), appwire.MethodEvenerMarketplaceRefresh) >= 0 {
			t.Fatal("refreshed marketplace for already-installed plugin")
		}

		var browseCalls, refreshCalls atomic.Int32
		fxHit, _ := newProvisionWorkerFixture(t, func(method string, params json.RawMessage) hostAdminReply {
			switch method {
			case appwire.MethodEvenerMarketplaceList:
				return hostAdminReply{result: appwire.MarketplaceListResponse{Marketplaces: []appwire.MarketplaceEntry{{Name: "m", Source: ownerRepo}}}}
			case appwire.MethodEvenerPluginList:
				return hostAdminReply{result: appwire.PluginListResponse{}}
			case appwire.MethodEvenerMarketplaceBrowse:
				browseCalls.Add(1)
				return hostAdminReply{result: appwire.MarketplaceBrowseResponse{Name: "m", Plugins: []appwire.MarketplaceCatalogPlugin{{Name: "new-a"}, {Name: "new-b"}}}}
			case appwire.MethodEvenerMarketplaceRefresh:
				refreshCalls.Add(1)
				r := appwire.InternalError("origin unavailable")
				return hostAdminReply{wireErr: &r}
			case appwire.MethodEvenerPluginInstall:
				ref := decodeWorkerParams[appwire.PluginRefParams](t, params)
				return hostAdminReply{result: appwire.PluginListResponse{Plugins: []appwire.PluginEntry{{Plugin: ref.Plugin, Marketplace: ref.Marketplace, Enabled: true}}}}
			}
			return unexpectedMethodReply(method)
		})
		seedRunPluginRegistry(t, fxHit, "existing", "new-a", "new-b")
		recHit := runProvisionSelections(t, fxHit, "worker-catalog-hit", []appwire.ProvisionSelection{{ID: "plugin:new-a@m"}, {ID: "plugin:new-b@m"}})
		assertRecordOutcome(t, recHit, hostops.StateComplete, map[string]appwire.ProvisionResultAction{
			"plugin:new-a@m": appwire.ProvisionResultAdded, "plugin:new-b@m": appwire.ProvisionResultAdded,
		})
		if browseCalls.Load() != 1 || refreshCalls.Load() != 0 {
			t.Fatalf("browse=%d refresh=%d, want 1/0", browseCalls.Load(), refreshCalls.Load())
		}
	})
}

func TestProvisionWorker_BrokenRemoteProvidersIsolated(t *testing.T) {
	fixture, _ := newProvisionWorkerFixture(t, func(method string, _ json.RawMessage) hostAdminReply {
		switch method {
		case appwire.MethodEvenerHostProvisionApplyConfig:
			return hostAdminReply{result: appwire.HostProvisionApplyConfigResponse{Results: []appwire.ProvisionItemResult{{
				ID: "provider:lunaroute", Category: appwire.ProvisionCategoryProviders, Label: "lunaroute",
				Action: appwire.ProvisionResultFailed, Reason: "providers.toml writes refused",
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
		return unexpectedMethodReply(method)
	})
	record := runProvisionSelections(t, fixture, "worker-providers-refused", []appwire.ProvisionSelection{
		{ID: "provider:lunaroute"}, {ID: "agents-doc"}, {ID: "launch:model"},
	})
	assertRecordOutcome(t, record, hostops.StateFailed, map[string]appwire.ProvisionResultAction{
		"provider:lunaroute": appwire.ProvisionResultFailed,
		"agents-doc":         appwire.ProvisionResultAdded,
		"launch:model":       appwire.ProvisionResultAdded,
	})
}

func TestProvisionWorker_RedactionAndSecretHygiene(t *testing.T) {
	t.Run("echoed secrets stay out of operations.json", func(t *testing.T) {
		const privateKeySentinel = "PRIVATE-KEY-SENTINEL"
		serviceAccount := `{"type":"service_account","client_email":"svc@example.com","private_key":"-----BEGIN PRIVATE KEY-----\n` +
			privateKeySentinel + `\n-----END PRIVATE KEY-----\n","refresh_token":"` + planCredentialSecret + `"}`
		var localInstances []appwire.InstanceEntry
		fixture, storePath := newProvisionWorkerFixture(t, func(method string, params json.RawMessage) hostAdminReply {
			switch method {
			case appwire.MethodEvenerHostProvisionApplyConfig:
				r := appwire.InternalError("host rejected: " + string(params))
				return hostAdminReply{wireErr: &r}
			case appwire.MethodEvenerAuthStatus:
				return hostAdminReply{result: appwire.AuthStatusResponse{ActiveSource: "none"}}
			case appwire.MethodEvenerInstanceList:
				return hostAdminReply{result: appwire.InstanceListResponse{Instances: localInstances}}
			case appwire.MethodEvenerAuthApiKeyConditionalSet:
				r := appwire.InternalError("rejected key " + decodeWorkerParams[appwire.ApiKeyConditionalSetParams](t, params).Value)
				return hostAdminReply{wireErr: &r}
			case appwire.MethodEvenerAuthCredentialJsonSet:
				r := appwire.InternalError("rejected cred " + decodeWorkerParams[appwire.AuthCredentialJsonSetParams](t, params).Value)
				return hostAdminReply{wireErr: &r}
			}
			return unexpectedMethodReply(method)
		})
		localInstances = []appwire.InstanceEntry{localInstanceEntry(t, fixture, "lunaroute")}
		if err := fixture.creds.Set("vertex-arc", serviceAccount); err != nil {
			t.Fatal(err)
		}
		record := runProvisionSelections(t, fixture, "worker-secret-hygiene", []appwire.ProvisionSelection{
			{ID: "provider:shadowed-key"}, {ID: "cred:shadowed-key"},
			{ID: "cred:lunaroute"}, {ID: "cred:vertex-arc"}, {ID: "mcp:local"},
		})
		if record.State != hostops.StateFailed {
			t.Fatalf("state = %q, want failed", record.State)
		}
		raw, err := os.ReadFile(storePath)
		if err != nil {
			t.Fatal(err)
		}
		assertNoSecrets(t, "operations.json", string(raw), map[string]string{
			"stored API key":              planAPIKeySecret,
			"providers.toml literal key":  planProvidersSecret,
			"Google JSON refresh token":   planCredentialSecret,
			"Google JSON private key":     privateKeySentinel,
			"mcp.json token":              planMCPEnvSecret,
			"private key banner fragment": "BEGIN PRIVATE KEY",
		})
	})

	t.Run("report IDs survive redaction while JSON-escaped PEM is scrubbed", func(t *testing.T) {
		const mcpToken = "mcp-secret-token"
		serviceAccount, privateKeyPEM := twoHubServiceAccountJSON(t)
		escapedKey, err := json.Marshal(privateKeyPEM)
		if err != nil {
			t.Fatal(err)
		}
		fixture, storePath := newProvisionWorkerFixture(t, func(method string, params json.RawMessage) hostAdminReply {
			switch method {
			case appwire.MethodEvenerHostProvisionApplyConfig:
				return replyApplyConfigAdded(t, params)
			case appwire.MethodEvenerAuthStatus:
				return hostAdminReply{result: appwire.AuthStatusResponse{ActiveSource: "none"}}
			case appwire.MethodEvenerAuthCredentialJsonSet:
				applied := decodeWorkerParams[appwire.AuthCredentialJsonSetParams](t, params)
				var doc map[string]json.RawMessage
				_ = json.Unmarshal([]byte(applied.Value), &doc)
				var key string
				_ = json.Unmarshal(doc["private_key"], &key)
				echoed, _ := json.Marshal(key)
				r := appwire.InternalError("could not sign with " + string(echoed))
				return hostAdminReply{wireErr: &r}
			}
			return unexpectedMethodReply(method)
		})
		if err := fixture.creds.Set("gcp-pem", serviceAccount); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(fixture.configRoot, "mcp.json"),
			[]byte(`{"mcpServers":{"github":{"command":"github","env":{"TOKEN":"`+mcpToken+`"}}}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		record := runProvisionSelections(t, fixture, "worker-redaction-boundary", []appwire.ProvisionSelection{
			{ID: "cred:gcp-pem"}, {ID: "mcp:github"},
		})
		assertRecordOutcome(t, record, hostops.StateFailed, map[string]appwire.ProvisionResultAction{"mcp:github": appwire.ProvisionResultAdded})
		for _, item := range record.Provision.Items {
			if strings.Contains(item.ID, "[redacted]") {
				t.Fatalf("report carries redacted item ID %q", item.ID)
			}
		}
		raw, err := os.ReadFile(storePath)
		if err != nil {
			t.Fatal(err)
		}
		assertNoSecrets(t, "operations.json", string(raw), map[string]string{
			"mcp.json env token":       mcpToken,
			"JSON-escaped private key": strings.Trim(string(escapedKey), `"`),
			"raw private key":          privateKeyPEM,
		})
	})
}

func TestProvisionWorker_SkipsAbsentOrEmptyLocalAgentsDoc(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prepare func(t *testing.T, path string)
	}{
		{"absent", func(t *testing.T, p string) {
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
		}},
		{"empty", func(t *testing.T, p string) {
			if err := os.WriteFile(p, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, _ := newProvisionWorkerFixture(t, func(method string, _ json.RawMessage) hostAdminReply {
				return unexpectedMethodReply(method)
			})
			tc.prepare(t, filepath.Join(fixture.configRoot, agent.UserDocFile))
			rec := runProvisionSelections(t, fixture, "worker-agents-doc-"+tc.name, []appwire.ProvisionSelection{{ID: "agents-doc", Overwrite: true}})
			assertRecordOutcome(t, rec, hostops.StateComplete, map[string]appwire.ProvisionResultAction{"agents-doc": appwire.ProvisionResultSkipped})
		})
	}
}

func TestProvisionWorker_DroppedBridgeAndUnknownMutationOutcome(t *testing.T) {
	for _, tc := range []struct {
		name   string
		method string
		params any
	}{
		{"agents doc set", appwire.MethodEvenerSettingsAgentsDocSet, appwire.AgentsDocSetParams{Content: "doc"}},
		{"apply config", appwire.MethodEvenerHostProvisionApplyConfig, appwire.HostProvisionApplyConfigParams{}},
	} {
		t.Run("unknown outcome "+tc.name, func(t *testing.T) {
			client, calls, _ := scriptedAdminRemote(t, func(string, json.RawMessage) hostAdminReply {
				return hostAdminReply{closeConn: true}
			}, false)
			fixture, _ := newProvisionWorkerStoreFixture(t, client, calls)
			remote, err := fixture.provisioner.admin.remoteSourceFor(fixture.hostEntry.Name)
			if err != nil {
				t.Fatal(err)
			}
			state := &provisionRunState{provisioner: fixture.provisioner, ctx: context.Background(), remote: remote}
			var out json.RawMessage
			err = state.call(tc.params, tc.method, &out)
			var wire appwire.WireError
			if !errors.As(err, &wire) {
				t.Fatalf("%s error = %T %v, want WireError", tc.method, err, err)
			}
			data, ok := appwire.DecodedErrorData(wire.Data)
			if !ok || data.EvenerErrorInfo != appwire.ErrorMutationOutcomeUnknown ||
				data.MutationOutcome != appwire.MutationOutcomeUnknown ||
				data.RetryDisposition != appwire.RetryDispositionBlocked || !state.disconnected {
				t.Fatalf("%s decoded = %+v ok=%v disconnected=%v", tc.method, data, ok, state.disconnected)
			}
		})
	}

	t.Run("mid-mutation drop preserves completed and skips remaining", func(t *testing.T) {
		handle := func(method string, _ json.RawMessage) hostAdminReply {
			switch method {
			case appwire.MethodEvenerHostProvisionApplyConfig:
				return hostAdminReply{result: appwire.HostProvisionApplyConfigResponse{Results: []appwire.ProvisionItemResult{
					workerResult("provider:lunaroute", appwire.ProvisionCategoryProviders, "lunaroute", appwire.ProvisionResultAdded),
				}}}
			case appwire.MethodEvenerSettingsAgentsDocGet:
				return hostAdminReply{result: appwire.AgentsDocResponse{Exists: false}}
			case appwire.MethodEvenerSettingsAgentsDocSet:
				return hostAdminReply{closeConn: true}
			}
			return unexpectedMethodReply(method)
		}
		fixture, _ := newProvisionWorkerFixture(t, handle)
		rec := runProvisionSelections(t, fixture, "worker-dropped-mid-mutation", []appwire.ProvisionSelection{
			{ID: "provider:lunaroute"}, {ID: "agents-doc"}, {ID: "mcp:docs"},
		})
		assertRecordOutcome(t, rec, hostops.StateFailed, map[string]appwire.ProvisionResultAction{
			"provider:lunaroute": appwire.ProvisionResultAdded,
			"agents-doc":         appwire.ProvisionResultFailed,
			"mcp:docs":           appwire.ProvisionResultSkipped,
		})
		if recordItem(t, rec.Provision, "agents-doc").Reason == "" {
			t.Fatal("dropped AGENTS.md write recorded empty failure reason")
		}
		calls := fixture.calls()
		if idx := methodIndex(calls, appwire.MethodEvenerSettingsAgentsDocSet); idx < 0 || idx != len(calls)-1 {
			t.Fatalf("calls after dropped AGENTS.md write: %v", nonInitMethods(calls))
		}
		waitHostGateReleased(t, fixture.manager.cfg.gate, fixture.hostEntry.Name)
	})
}

func TestProvisionWorker_SkillBatchTimeoutAndDropHandling(t *testing.T) {
	t.Run("timeout continues later batches", func(t *testing.T) {
		release := make(chan struct{})
		var once sync.Once
		handle := func(method string, params json.RawMessage) hostAdminReply {
			if method != appwire.MethodEvenerHostProvisionApplyConfig {
				return unexpectedMethodReply(method)
			}
			applied := decodeWorkerParams[appwire.HostProvisionApplyConfigParams](t, params)
			if len(applied.Skills) > 0 && applied.Skills[0].Name == "stall-0" {
				<-release
			}
			return replyApplyConfigAdded(t, params)
		}
		client, calls, _ := scriptedAdminRemote(t, handle, true)
		fixture, _ := newProvisionWorkerStoreFixture(t, client, calls)
		t.Cleanup(func() { once.Do(func() { close(release) }) })
		prev := provisionRPCTimeout
		// The stalled batch must still time out, while an unstalled ApplyConfig
		// batch clears the window with headroom: under the race lane's shard
		// load a plain round-trip takes seconds, so a tighter window turns the
		// later batches into unknown outcomes and fails the run.
		provisionRPCTimeout = 10 * time.Second
		t.Cleanup(func() { provisionRPCTimeout = prev })

		selections := seedSizedSkills(t, fixture.configRoot, 7, hostprovision.MaxSkillFileBytes, "stall-0", "stall-1", "stall-2")
		rec := runProvisionSelections(t, fixture, "worker-skill-timeout", selections)
		assertRecordOutcome(t, rec, hostops.StateFailed, map[string]appwire.ProvisionResultAction{
			"skill:stall-0": appwire.ProvisionResultFailed,
			"skill:stall-1": appwire.ProvisionResultFailed,
			"skill:stall-2": appwire.ProvisionResultAdded,
		})
		if len(applyConfigBatches(t, fixture.calls(), false)) != 2 {
			t.Fatalf("expected 2 skill batches")
		}
	})

	t.Run("dropped channel skips later batches and accounts for them", func(t *testing.T) {
		fixture, _ := newProvisionWorkerFixture(t, func(method string, params json.RawMessage) hostAdminReply {
			if method != appwire.MethodEvenerHostProvisionApplyConfig {
				return unexpectedMethodReply(method)
			}
			applied := decodeWorkerParams[appwire.HostProvisionApplyConfigParams](t, params)
			if len(applied.Skills) > 0 && applied.Skills[0].Name == "drop-0" {
				return hostAdminReply{closeConn: true}
			}
			t.Errorf("worker sent batch after channel dropped: %+v", applied.Skills)
			return unexpectedMethodReply(method)
		})
		selections := seedSizedSkills(t, fixture.configRoot, 7, hostprovision.MaxSkillFileBytes, "drop-0", "drop-1", "drop-2")
		rec := runProvisionSelections(t, fixture, "worker-skill-drop", selections)
		assertRecordOutcome(t, rec, hostops.StateFailed, map[string]appwire.ProvisionResultAction{
			"skill:drop-0": appwire.ProvisionResultFailed,
			"skill:drop-1": appwire.ProvisionResultFailed,
			"skill:drop-2": appwire.ProvisionResultSkipped,
		})
		if len(applyConfigBatches(t, fixture.calls(), false)) != 1 {
			t.Fatalf("expected only 1 skill batch before drop")
		}
	})
}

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

func scriptedSharedAdminRemote(
	t *testing.T, perChunk time.Duration, handle func(method string, params json.RawMessage) hostAdminReply,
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
					if server.Send(channelCtx, appwire.ErrorMessage(msg.Request.ID, *reply.wireErr)) != nil {
						return
					}
					continue
				}
				result = reply.result
			}
			data, err := json.Marshal(result)
			if err != nil || server.Send(channelCtx, appwire.ResponseMessage(msg.Request.ID, json.RawMessage(data))) != nil {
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
		return append([]hostAdminCall(nil), calls...)
	}
}

func TestProvisionWorker_SlowSkillUploadDoesNotTripReplyTimeout(t *testing.T) {
	client, calls := scriptedSharedAdminRemote(t, 100*time.Millisecond, func(method string, params json.RawMessage) hostAdminReply {
		if method != appwire.MethodEvenerHostProvisionApplyConfig {
			return unexpectedMethodReply(method)
		}
		return replyApplyConfigAdded(t, params)
	})
	fixture, _ := newProvisionWorkerStoreFixture(t, client, calls)
	prev := provisionRPCTimeout
	provisionRPCTimeout = 300 * time.Millisecond
	t.Cleanup(func() { provisionRPCTimeout = prev })

	selections := seedSizedSkills(t, fixture.configRoot, 5, 64<<10, "slow-0")
	rec := runProvisionSelections(t, fixture, "worker-slow-upload", selections)
	assertRecordOutcome(t, rec, hostops.StateComplete, map[string]appwire.ProvisionResultAction{"skill:slow-0": appwire.ProvisionResultAdded})
}

func TestProvisionWorker_SkillBatchesStreamBeforeReadingLaterSkills(t *testing.T) {
	var configRoot string
	staging := t.TempDir()
	seedSizedSkills(t, staging, 7, hostprovision.MaxSkillFileBytes, "stream-3")
	staged := filepath.Join(staging, "skills", "stream-3")

	fixture, _ := newProvisionWorkerFixture(t, func(method string, params json.RawMessage) hostAdminReply {
		if method != appwire.MethodEvenerHostProvisionApplyConfig {
			return unexpectedMethodReply(method)
		}
		applied := decodeWorkerParams[appwire.HostProvisionApplyConfigParams](t, params)
		names := make([]string, 0, len(applied.Skills))
		for _, sk := range applied.Skills {
			names = append(names, sk.Name)
		}
		if reflect.DeepEqual(names, []string{"stream-0", "stream-1"}) {
			if err := os.Rename(staged, filepath.Join(configRoot, "skills", "stream-3")); err != nil {
				t.Errorf("deliver stream-3: %v", err)
			}
		}
		return replyApplyConfigAdded(t, params)
	})
	configRoot = fixture.configRoot
	selections := append(seedSizedSkills(t, configRoot, 7, hostprovision.MaxSkillFileBytes, "stream-0", "stream-1", "stream-2"),
		appwire.ProvisionSelection{ID: "skill:stream-3"})
	rec := runProvisionSelections(t, fixture, "worker-stream-skills", selections)
	assertRecordOutcome(t, rec, hostops.StateComplete, map[string]appwire.ProvisionResultAction{
		"skill:stream-0": appwire.ProvisionResultAdded, "skill:stream-1": appwire.ProvisionResultAdded,
		"skill:stream-2": appwire.ProvisionResultAdded, "skill:stream-3": appwire.ProvisionResultAdded,
	})
}

func TestProvisionWorker_IsolatesBrokenLocalProviderSoHealthyOnesApply(t *testing.T) {
	fixture, _ := newProvisionWorkerFixture(t, func(method string, params json.RawMessage) hostAdminReply {
		if method != appwire.MethodEvenerHostProvisionApplyConfig {
			return unexpectedMethodReply(method)
		}
		applied := decodeWorkerParams[appwire.HostProvisionApplyConfigParams](t, params)
		var results []appwire.ProvisionItemResult
		for _, name := range []string{"lunaroute", "broken-gw"} {
			if strings.Contains(applied.ProvidersTOML, name) {
				results = append(results, workerResult("provider:"+name, appwire.ProvisionCategoryProviders, name, appwire.ProvisionResultAdded))
			}
		}
		return hostAdminReply{result: appwire.HostProvisionApplyConfigResponse{Results: results}}
	})
	authorPlanProvidersTOML(t, fixture, planProvidersTOML+"\n[providers.broken-gw]\nbase = \"no-such-base\"\n")
	if err := fixture.creds.Set("broken-gw", planAPIKeySecret); err != nil {
		t.Fatal(err)
	}
	rec := runProvisionSelections(t, fixture, "worker-broken-local-provider", []appwire.ProvisionSelection{
		{ID: "provider:lunaroute"}, {ID: "provider:broken-gw"}, {ID: "cred:broken-gw"},
	})
	assertRecordOutcome(t, rec, hostops.StateFailed, map[string]appwire.ProvisionResultAction{
		"provider:lunaroute": appwire.ProvisionResultAdded,
		"provider:broken-gw": appwire.ProvisionResultFailed,
		"cred:broken-gw":     appwire.ProvisionResultSkipped,
	})
	batches := applyConfigBatches(t, fixture.calls(), false)
	if len(batches) != 1 || strings.Contains(batches[0].ProvidersTOML, "broken-gw") || !strings.Contains(batches[0].ProvidersTOML, "lunaroute") {
		t.Fatalf("unexpected outgoing ProvidersTOML batches: %+v", batches)
	}
}

func TestProvisionWorker_SkipsCredentialWhenHostDestinationDiffers(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mutate     func(appwire.InstanceEntry) appwire.InstanceEntry
		wantAction appwire.ProvisionResultAction
		wantSets   int
	}{
		{
			name: "different gateway skips api key",
			mutate: func(e appwire.InstanceEntry) appwire.InstanceEntry {
				e.BaseURL = strings.TrimRight(e.BaseURL, "/") + "/other-gateway"
				return e
			},
			wantAction: appwire.ProvisionResultSkipped, wantSets: 0,
		},
		{
			name:       "matching gateway pushes api key",
			mutate:     func(e appwire.InstanceEntry) appwire.InstanceEntry { return e },
			wantAction: appwire.ProvisionResultAdded, wantSets: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var local appwire.InstanceEntry
			fixture, _ := newProvisionWorkerFixture(t, func(method string, _ json.RawMessage) hostAdminReply {
				switch method {
				case appwire.MethodEvenerInstanceList:
					return hostAdminReply{result: appwire.InstanceListResponse{Instances: []appwire.InstanceEntry{tc.mutate(local)}}}
				case appwire.MethodEvenerAuthStatus:
					return hostAdminReply{result: appwire.AuthStatusResponse{ActiveSource: "none"}}
				case appwire.MethodEvenerAuthApiKeyConditionalSet:
					return hostAdminReply{result: appwire.ApiKeyConditionalSetResponse{Action: "added"}}
				}
				return unexpectedMethodReply(method)
			})
			local = localInstanceEntry(t, fixture, "lunaroute")
			rec := runProvisionSelections(t, fixture, "worker-dest-"+tc.name, []appwire.ProvisionSelection{{ID: "cred:lunaroute"}})
			assertRecordOutcome(t, rec, hostops.StateComplete, map[string]appwire.ProvisionResultAction{"cred:lunaroute": tc.wantAction})
			if got := methodCount(fixture.calls(), appwire.MethodEvenerAuthApiKeyConditionalSet); got != tc.wantSets {
				t.Fatalf("conditionalSet calls = %d, want %d", got, tc.wantSets)
			}
		})
	}
}

func TestProvisionWorker_BatchesMCPAndCommandsAndIsolatesOversizedEntries(t *testing.T) {
	writeMCP := func(t *testing.T, root string, servers map[string]json.RawMessage) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"mcpServers": servers})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "mcp.json"), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeCmd := func(t *testing.T, root, name string, body []byte) {
		t.Helper()
		dir := filepath.Join(root, "commands")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".md"), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	handle := func(method string, params json.RawMessage) hostAdminReply {
		if method != appwire.MethodEvenerHostProvisionApplyConfig {
			return unexpectedMethodReply(method)
		}
		if len(params) > hostprovision.MaxApplyConfigBytes {
			r := appwire.InternalError("frame exceeds transfer limit")
			return hostAdminReply{wireErr: &r}
		}
		return replyApplyConfigAdded(t, params)
	}

	t.Run("splits entries totaling over frame limit", func(t *testing.T) {
		fixture, _ := newProvisionWorkerFixture(t, handle)
		const chunk = 4300 << 10
		writeMCP(t, fixture.configRoot, map[string]json.RawMessage{
			"big-a": json.RawMessage(`{"command":"run","args":["` + strings.Repeat("a", chunk) + `"]}`),
			"big-b": json.RawMessage(`{"command":"run","args":["` + strings.Repeat("b", chunk) + `"]}`),
			"big-c": json.RawMessage(`{"command":"run","args":["` + strings.Repeat("c", chunk) + `"]}`),
			"big-d": json.RawMessage(`{"command":"run","args":["` + strings.Repeat("d", chunk) + `"]}`),
		})
		writeCmd(t, fixture.configRoot, "one", []byte(strings.Repeat("x", 400<<10)))
		writeCmd(t, fixture.configRoot, "two", []byte("second command\n"))
		rec := runProvisionSelections(t, fixture, "worker-config-batches", []appwire.ProvisionSelection{
			{ID: "mcp:big-a"}, {ID: "mcp:big-b"}, {ID: "mcp:big-c"}, {ID: "mcp:big-d"},
			{ID: "command:one"}, {ID: "command:two"},
		})
		assertRecordOutcome(t, rec, hostops.StateComplete, map[string]appwire.ProvisionResultAction{
			"mcp:big-a": appwire.ProvisionResultAdded, "mcp:big-b": appwire.ProvisionResultAdded,
			"mcp:big-c": appwire.ProvisionResultAdded, "mcp:big-d": appwire.ProvisionResultAdded,
			"command:one": appwire.ProvisionResultAdded, "command:two": appwire.ProvisionResultAdded,
		})
		if len(applyConfigBatches(t, fixture.calls(), true)) < 2 {
			t.Fatal("expected >= 2 applyConfig batches")
		}
	})

	t.Run("isolates individually oversized entry", func(t *testing.T) {
		fixture, _ := newProvisionWorkerFixture(t, handle)
		writeMCP(t, fixture.configRoot, map[string]json.RawMessage{
			"oversized": json.RawMessage(`{"command":"run","args":["` + strings.Repeat("o", 13<<20) + `"]}`),
			"small":     json.RawMessage(`{"command":"run"}`),
		})
		writeCmd(t, fixture.configRoot, "tiny", []byte("tiny command\n"))
		rec := runProvisionSelections(t, fixture, "worker-config-oversized", []appwire.ProvisionSelection{
			{ID: "mcp:oversized"}, {ID: "mcp:small"}, {ID: "command:tiny"},
		})
		assertRecordOutcome(t, rec, hostops.StateFailed, map[string]appwire.ProvisionResultAction{
			"mcp:oversized": appwire.ProvisionResultFailed,
			"mcp:small":     appwire.ProvisionResultAdded,
			"command:tiny":  appwire.ProvisionResultAdded,
		})
		for _, b := range applyConfigBatches(t, fixture.calls(), true) {
			for _, srv := range b.MCPServers {
				if srv.Name == "oversized" {
					t.Fatal("worker sent individually oversized entry")
				}
			}
		}
	})
}
