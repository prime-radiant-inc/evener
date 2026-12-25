package agent

import (
	"errors"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
)

// A Stop that finds no running turn is told apart from every other refused
// Stop, also when the journal replays the refusal.
func TestInterruptRefusalNamesTheMissingTurn(t *testing.T) {
	store, err := NewHeadlessClientMutationStore(t.TempDir(), identifier.MustNewSessionID(), HeadlessClientMutationConfig{})
	if err != nil {
		t.Fatal(err)
	}
	refusal := func(id string, err error) appwire.ErrorInfo {
		t.Helper()
		wire, ok := errors.AsType[appwire.WireError](err)
		data, _ := appwire.DecodedErrorData(wire.Data)
		if !ok || data.ClientMutationID != id || data.MutationOutcome != appwire.MutationOutcomeNotAccepted ||
			data.RetryDisposition != appwire.RetryDispositionNone {
			t.Fatalf("error = %#v, want %s refused", err, id)
		}
		return data.EvenerErrorInfo
	}
	info := func(id string, sample HeadlessInterruptSample) appwire.ErrorInfo {
		t.Helper()
		_, err := store.InterruptTurn(appwire.TurnInterruptParams{ClientMutationID: id}, sample)
		return refusal(id, err)
	}
	session := newQueuePersistTestSession(t, t.TempDir())
	defer session.Close()
	for range 2 {
		if got := info("idle", HeadlessInterruptSample{}); got != appwire.ErrorTurnNotRunning {
			t.Errorf("idle harness session: info = %s", got)
		}
		_, err := session.InterruptClientMutation(t.Context(), appwire.TurnInterruptParams{ClientMutationID: "idle"}, func() {
			t.Error("a Stop of an idle session canceled something")
		})
		if got := refusal("idle", err); got != appwire.ErrorTurnNotRunning {
			t.Errorf("idle session: info = %s", got)
		}
	}
	second := false
	_, err = store.InterruptTurn(appwire.TurnInterruptParams{ClientMutationID: "first"}, HeadlessInterruptSample{
		Running: true, SessionProcessing: true, ExecutionRunning: true, ExecutionTurnID: "turn",
		CancelAndWait: func() {
			second = true
			if got := info("second", HeadlessInterruptSample{Running: true}); got == appwire.ErrorTurnNotRunning {
				t.Errorf("Stop beside a pending one: info = %s", got)
			}
		},
	})
	if err != nil || !second {
		t.Fatalf("first Stop: %v, second sent: %v", err, second)
	}
}
