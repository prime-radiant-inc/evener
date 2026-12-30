package agent

import (
	"context"
	"errors"
	"testing"

	"primeradiant.com/evener/agent/events"
)

// Context management runs response side effects only for a response that is
// still wanted: a cancelled context reports its error and the effect never runs.
func TestCtxHostWithResponseSideEffectsSkipsTheEffectWhenCancelled(t *testing.T) {
	t.Parallel()
	h := &ctxHost{s: newSession(t)}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	ran := false
	err := h.WithResponseSideEffects(ctx, func() { ran = true })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("WithResponseSideEffects error = %v, want context.Canceled", err)
	}
	if ran {
		t.Fatal("the side effect ran for a cancelled response")
	}
}

// Context management reports its warnings through the session's event stream.
func TestCtxHostEmitReachesTheSessionEventStream(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	stop := recordEvents(s)
	(&ctxHost{s: s}).Emit(events.EventWarning, events.WarningData{Message: "host-emitted"})

	var found bool
	for _, ev := range stop() {
		if w, ok := ev.Data.(events.WarningData); ok && w.Message == "host-emitted" {
			found = true
		}
	}
	if !found {
		t.Fatal("the warning emitted through the context host never reached the session event stream")
	}
}
