package hub

// evener/host/provision/run tests (spec §8): the admission half of a durable
// provisioning run. They pin the validation refusals, dedup-first replay
// against a held gate, the remnant and gate fences, the detached refusal that
// creates no record, and the worker's controller-lifetime execution shell —
// an RPC cancellation must not reach it, and a controller shutdown must settle
// the record `interrupted` while preserving the report already flushed.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostops"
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

// waitProvisionGateReleased polls the host gate until it is free: the worker
// releases it after it settles the record, so a state check alone does not
// order the release before this assertion.
func waitProvisionGateReleased(t *testing.T, fixture *provisionRunFixture) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		release, err := fixture.manager.cfg.gate.TryAcquire(fixture.entry.Name, hostops.Holder{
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
