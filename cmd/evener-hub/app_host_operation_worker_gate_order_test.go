package hub

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"primeradiant.com/evener/cmd/evener-hub/internal/hostops"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostreg"
	"primeradiant.com/evener/cmd/evener-hub/internal/sshconn"
)

// finishOrderProbe wraps the per-host gate and records the operation record's
// state at two points a finishing worker controls: when it releases the gate,
// and when an Ensure finish restores the manager holder. Both must happen
// before the terminal record becomes observable.
type finishOrderProbe struct {
	inner hostops.Gate
	store *hostops.Store
	host  string

	mu              sync.Mutex
	opID            string
	released        bool
	releaseState    hostops.State
	releaseObserved bool
	restored        bool
	restoreState    hostops.State
	restoreObserved bool
}

func (g *finishOrderProbe) TryAcquire(host string, holder hostops.Holder) (func(), error) {
	release, err := g.inner.TryAcquire(host, holder)
	if err != nil || host != g.host {
		return release, err
	}
	return func() {
		g.mu.Lock()
		first := !g.released
		g.released = true
		opID := g.opID
		g.mu.Unlock()
		if first && opID != "" {
			if record, ok := g.store.Record(opID); ok {
				g.mu.Lock()
				g.releaseState, g.releaseObserved = record.State, true
				g.mu.Unlock()
			}
		}
		release()
	}, nil
}

func (g *finishOrderProbe) HoldAs(host string, holder hostops.Holder) error {
	g.mu.Lock()
	opID := g.opID
	isRestore := host == g.host && holder.Kind == hostops.HolderManager && opID != "" && !g.restored
	if isRestore {
		g.restored = true
	}
	g.mu.Unlock()
	if isRestore {
		if record, ok := g.store.Record(opID); ok {
			g.mu.Lock()
			g.restoreState, g.restoreObserved = record.State, true
			g.mu.Unlock()
		}
	}
	if err := g.inner.HoldAs(host, holder); err != nil {
		return err
	}
	if host == g.host && holder.Kind == hostops.HolderOperation && holder.OperationID != "" {
		g.mu.Lock()
		g.opID = holder.OperationID
		g.mu.Unlock()
	}
	return nil
}

// TestOperationWorkerReleasesHostGateBeforeTerminalRecord pins the deploy and
// restart worker's teardown ordering on success, failure, and shutdown: the
// gate must be released before the terminal record is written, so a client
// that polls the record to a terminal state and immediately admits the next
// operation cannot be refused with a spurious busy.
func TestOperationWorkerReleasesHostGateBeforeTerminalRecord(t *testing.T) {
	failed := errors.New("injected failure")
	terminal := fmt.Errorf("%w: fixture", sshconn.ErrProtocolIncompatible)
	tests := []struct {
		name  string
		build func(t *testing.T, tr *exitTrace) exitHub
	}{
		{"deploy completes", func(t *testing.T, tr *exitTrace) exitHub {
			return deployExitHub(t, exitSeams{trace: tr}.build(t), true)
		}},
		{"deploy fails", func(t *testing.T, tr *exitTrace) exitHub {
			return deployExitHub(t, exitSeams{trace: tr, deployErr: failed}.build(t), false)
		}},
		{"planned restart completes", func(t *testing.T, tr *exitTrace) exitHub {
			return deployExitHub(t, exitSeams{trace: tr}.build(t), false)
		}},
		{"reattach fails", func(t *testing.T, tr *exitTrace) exitHub {
			return restartExitHub(t, exitSeams{trace: tr, attachFailures: map[int]error{1: terminal}}.build(t))
		}},
		{"shutdown during the deploy", func(t *testing.T, tr *exitTrace) exitHub {
			var hub exitHub
			seams := exitSeams{trace: tr, deployErr: context.Canceled, afterDeploy: func() { cancelOperations(hub.m) }}.build(t)
			hub = deployExitHub(t, seams, false)
			return hub
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tr := &exitTrace{}
			hub := tc.build(t, tr)
			probe := &finishOrderProbe{inner: hub.m.cfg.gate, store: hub.store, host: "m4"}
			hub.m.cfg.gate = probe

			id, err := hub.start()
			if err != nil {
				t.Fatalf("start the operation: %v", err)
			}
			hub.m.cfg.opsWG.Wait()
			record, ok := hub.store.Record(id)
			if !ok || !record.State.Terminal() {
				t.Fatalf("record = %+v (present %v), want a terminal state", record, ok)
			}
			probe.mu.Lock()
			defer probe.mu.Unlock()
			if !probe.releaseObserved {
				t.Fatal("the probe never observed the worker's gate release")
			}
			if probe.releaseState.Terminal() {
				t.Fatalf("the worker released the host gate after the record reached %q; a client that observed the terminal record could still be refused busy", probe.releaseState)
			}
		})
	}
}

// TestOperationWorkerHandsOffSupervisorBeforeReleasingGate guards the other
// half of the ordering: the supervisor handoff still runs under the still-held
// gate, and the gate release follows it.
func TestOperationWorkerHandsOffSupervisorBeforeReleasingGate(t *testing.T) {
	var hub exitHub
	var handoffSawGateHeld bool
	seams := deploySeams{
		attachUnderGate: func(_ context.Context, _ hostreg.Host, _ hostops.Holder, _ bool) (func() bool, error) {
			return func() bool {
				handoffSawGateHeld = gateHeldBy(hub.m, "m4")
				return true
			}, nil
		},
	}
	hub = deployExitHub(t, seams, false)
	probe := &finishOrderProbe{inner: hub.m.cfg.gate, store: hub.store, host: "m4"}
	hub.m.cfg.gate = probe

	id, err := hub.start()
	if err != nil {
		t.Fatalf("start the operation: %v", err)
	}
	hub.m.cfg.opsWG.Wait()
	record, _ := hub.store.Record(id)
	if record.State != hostops.StateComplete {
		t.Fatalf("state = %q, want complete (result %+v)", record.State, record.Result)
	}
	if !handoffSawGateHeld {
		t.Fatal("the supervisor handoff ran after the gate was released")
	}
	probe.mu.Lock()
	defer probe.mu.Unlock()
	if !probe.releaseObserved || probe.releaseState.Terminal() {
		t.Fatalf("release observed=%v state=%q, want a release before the terminal record", probe.releaseObserved, probe.releaseState)
	}
}

// TestEnsureFinishRestoresHolderBeforeTerminalRecord pins the Ensure-finish
// ordering for every terminal outcome: the gate holder returns to the attach
// class before the terminal record is written, so no client sees a finished
// operation still named as the gate's holder.
func TestEnsureFinishRestoresHolderBeforeTerminalRecord(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want hostops.State
	}{
		{"complete", nil, hostops.StateComplete},
		{"interrupted", context.Canceled, hostops.StateInterrupted},
		{"failed", errors.New("injected failure"), hostops.StateFailed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			entry := deployTestHost()
			configPath := deployTestConfigPath(t, entry)
			m, store, registry := deployTestHub(t, configPath, []hostreg.Host{entry}, deploySeams{})
			probe := &finishOrderProbe{inner: m.cfg.gate, store: store, host: entry.Name}
			m.cfg.gate = probe
			live, ok := registry.Get(entry.Name)
			if !ok {
				t.Fatal("the registry carries no entry")
			}

			release, err := m.cfg.gate.TryAcquire(entry.Name, hostops.Holder{Kind: hostops.HolderManager, Activity: "attach"})
			if err != nil {
				t.Fatalf("TryAcquire: %v", err)
			}
			defer release()
			finish, err := m.EnsureDeploy(live)
			if err != nil {
				t.Fatalf("EnsureDeploy: %v", err)
			}
			records := store.Records()
			if len(records) != 1 {
				t.Fatalf("records = %d, want one Ensure operation", len(records))
			}
			id := records[0].ID

			finish(tc.err)
			record, ok := store.Record(id)
			if !ok || record.State != tc.want {
				t.Fatalf("record = %+v (present %v), want state %q", record, ok, tc.want)
			}
			probe.mu.Lock()
			defer probe.mu.Unlock()
			if !probe.restoreObserved {
				t.Fatal("the probe never observed the holder restore")
			}
			if probe.restoreState.Terminal() {
				t.Fatalf("the holder was restored after the record reached %q; a contender could still be told a finished operation is running", probe.restoreState)
			}
		})
	}
}
