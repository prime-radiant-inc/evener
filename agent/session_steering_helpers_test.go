package agent

import (
	"context"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/llm"
)

func queueWatchProvenance() *provenance.Causal {
	return &provenance.Causal{WatchKeys: []provenance.WatchKey{{WatchID: "queue-watch", WatchGeneration: "1"}}}
}

// The default queued-input drain configuration is accepted for a cancelled turn
// and builds a usable next-turn context.
func TestQueuedInputDrainOnInterruptDefaultsToADrainContext(t *testing.T) {
	t.Parallel()
	ctx := WithQueuedInputDrainOnInterrupt(context.Background(), nil)
	cfg, ok := interruptDrainConfig(ctx, context.Canceled)
	if !ok {
		t.Fatal("default queued-input drain config was rejected")
	}
	if got := cfg.nextTurnContext(); got == nil {
		t.Fatal("default queued-input drain context was nil")
	}
}

// Steering from every entry point lands in the queue, hook context is wrapped
// as a system reminder, empty hook text is dropped, and draining empties the
// pending state.
func TestSteeringEntryPointsQueueAndDrain(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	if s.hasPendingSteering() {
		t.Fatal("new session unexpectedly has pending steering")
	}
	s.Steer("plain")
	s.steerWithProvenance("provenance", queueWatchProvenance(), "")
	if !s.trySteerWithProvenanceAndNotify("notify", queueWatchProvenance(), "") {
		t.Fatal("open session rejected steering with notify")
	}
	s.deliverHookContext("")
	s.deliverHookContext("hook context")
	s.deliverHookUserMessage("")
	s.deliverHookUserMessage("hook warning")
	entries := s.drainSteering()
	if len(entries) != 4 {
		t.Fatalf("steering entries = %d, want 4 (plain, provenance, notify, hook context or message)", len(entries))
	}
	if got := wrapHookContext("hook context"); got == "hook context" || !strings.Contains(got, "hook context") {
		t.Fatalf("wrapped hook context = %q, want the text inside a wrapper", got)
	}
	if msg := (&Session{}).steeringMessageToLLM(entries[0]); msg.Role != llm.RoleUser {
		t.Fatalf("text steering role = %q, want user", msg.Role)
	}
	if s.hasPendingSteering() {
		t.Fatal("drained steering remains pending")
	}
}
