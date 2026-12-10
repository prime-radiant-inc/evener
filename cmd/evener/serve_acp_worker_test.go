package main

import (
	"context"
	"errors"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/acpclient"
)

func newTestACPWorker(t *testing.T) *acpWorker {
	t.Helper()
	stateDir := t.TempDir()
	workDir := t.TempDir()
	store, err := acpbridge.Open(stateDir, "thread-acp-worker-test", "fixture", workDir)
	if err != nil {
		t.Fatalf("acpbridge.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return &acpWorker{
		ctx:      t.Context(),
		id:       "thread-acp-worker-test",
		stateDir: stateDir,
		profile:  "fixture",
		store:    store,
	}
}

func TestACPWorkerStartUnavailableMarksNotAccepted(t *testing.T) {
	t.Parallel()
	w := newTestACPWorker(t)
	w.dead = true

	_, err := w.start(appwire.TurnStartParams{
		ClientMutationID: "mut-dead-1",
		Input:            []appwire.InputItem{{Type: "text", Text: "scheduled prompt"}},
		RequireIdle:      true,
	})
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("err = %T (%v), want appwire.WireError", err, err)
	}
	if wire.Code != appwire.CodeUnavailable {
		t.Fatalf("wire.Code = %d, want CodeUnavailable (%d)", wire.Code, appwire.CodeUnavailable)
	}
	data, ok := appwire.ErrorDataOf(wire.Data)
	if !ok {
		t.Fatalf("wire.Data = %#v, want typed ErrorData", wire.Data)
	}
	if data.MutationOutcome != appwire.MutationOutcomeNotAccepted {
		t.Fatalf("MutationOutcome = %q, want %q", data.MutationOutcome, appwire.MutationOutcomeNotAccepted)
	}
	if data.ClientMutationID != "mut-dead-1" {
		t.Fatalf("ClientMutationID = %q, want %q", data.ClientMutationID, "mut-dead-1")
	}
}

func TestACPWorkerStartRequireIdleRejectsActiveAndPendingPermission(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(*acpWorker)
	}{
		{
			name:  "active run",
			setup: func(w *acpWorker) { w.active = &acpRun{id: "turn-1"} },
		},
		{
			name: "pending permission",
			setup: func(w *acpWorker) {
				w.pending = map[string]*acpPendingPermission{"perm-1": {}}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newTestACPWorker(t)
			w.child = new(acpclient.Session)
			tc.setup(w)
			_, err := w.start(appwire.TurnStartParams{
				ClientMutationID: "mut-busy-1",
				Input:            []appwire.InputItem{{Type: "text", Text: "prompt"}},
				RequireIdle:      true,
			})
			var wire appwire.WireError
			if !errors.As(err, &wire) {
				t.Fatalf("err = %v, want WireError", err)
			}
			if wire.Code != appwire.CodeConflict {
				t.Fatalf("wire.Code = %d, want CodeConflict (%d)", wire.Code, appwire.CodeConflict)
			}
			data, ok := appwire.ErrorDataOf(wire.Data)
			if !ok || data.EvenerErrorInfo != appwire.ErrorTargetBusy || data.MutationOutcome != appwire.MutationOutcomeNotAccepted {
				t.Fatalf("wire.Data = %#v, want ErrorTargetBusy + NotAccepted", wire.Data)
			}
		})
	}
}

func TestACPWorkerInterruptWhenIdleDistinguishesQuiescedFromMutationCollision(t *testing.T) {
	t.Parallel()
	w := newTestACPWorker(t)

	// Record a completed turn/start receipt so we can compare a real
	// mutation-ID collision against an idle quiesced interrupt.
	r, _, err := w.store.Begin("mut-start-1", "hi", []byte(`[{"type":"text","text":"hi"}]`))
	if err != nil {
		t.Fatalf("store.Begin: %v", err)
	}
	if err := w.store.Finish(r.TurnID, acpbridge.StatusCompleted, ""); err != nil {
		t.Fatalf("store.Finish: %v", err)
	}

	_, collisionErr := w.interrupt(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "mut-start-1",
	})
	var collisionWire appwire.WireError
	if !errors.As(collisionErr, &collisionWire) || collisionWire.Code != appwire.CodeConflict {
		t.Fatalf("collision err = %v, want CodeConflict WireError", collisionErr)
	}

	_, idleErr := w.interrupt(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "mut-stop-idle",
	})
	var idleWire appwire.WireError
	if !errors.As(idleErr, &idleWire) || idleWire.Code != appwire.CodeConflict {
		t.Fatalf("idle interrupt err = %v, want CodeConflict WireError", idleErr)
	}
	if idleWire.Message == collisionWire.Message {
		t.Fatalf("idle quiesced interrupt returned mutation-collision wire error (%q); must report quiesced conflict", idleWire.Message)
	}

	// Replaying the same rejected idle interrupt ID must produce the same
	// quiesced conflict rather than mutating into a mutation-ID collision.
	_, replayErr := w.interrupt(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "mut-stop-idle",
	})
	var replayWire appwire.WireError
	if !errors.As(replayErr, &replayWire) || replayWire.Code != appwire.CodeConflict {
		t.Fatalf("replay idle interrupt err = %v, want CodeConflict WireError", replayErr)
	}
	if replayWire.Message != idleWire.Message {
		t.Fatalf("replay idle interrupt message = %q, want %q", replayWire.Message, idleWire.Message)
	}
}
