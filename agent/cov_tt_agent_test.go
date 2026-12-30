package agent

import (
	"context"
	"testing"

	"primeradiant.com/evener/agent/events"
)

// TestCtxHostForwardsToSession covers the ctxHost adapter methods, which bridge
// a *Session to the contextmgr.Host seam.
func TestCtxHostForwardsToSession(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withStateDir(t.TempDir()))
	h := &ctxHost{s: sess}

	if h.Profile() == nil {
		t.Fatal("ctxHost.Profile() = nil, want the session profile")
	}
	if h.ID() != sess.ID() {
		t.Fatalf("ctxHost.ID() = %q, want %q", h.ID(), sess.ID())
	}
	if h.StateDir() != sess.StateDir() {
		t.Fatalf("ctxHost.StateDir() = %q, want %q", h.StateDir(), sess.StateDir())
	}

	ran := false
	if err := h.WithResponseSideEffects(context.Background(), func() { ran = true }); err != nil {
		t.Fatalf("ctxHost.WithResponseSideEffects() error = %v", err)
	}
	if !ran {
		t.Fatal("WithResponseSideEffects did not run the callback")
	}

	// Emit forwards to the session emitter; a fresh session with no hooks
	// configured routes the warning through the event stream without side effects.
	h.Emit(events.EventWarning, events.WarningData{Message: "cov-tt warning"})
}

// TestIsResultToolDefinition covers the communicate-default, wire-name match,
// and no-match arms.
func TestIsResultToolDefinition(t *testing.T) {
	t.Parallel()
	if !isResultToolDefinition("communicate", "anything", "") {
		t.Fatal("canonical communicate should be a result tool")
	}
	if !isResultToolDefinition("other", "report", "report") {
		t.Fatal("wire name matching the result tool name should be a result tool")
	}
	if isResultToolDefinition("other", "wire", "report") {
		t.Fatal("non-matching tool should not be a result tool")
	}
	// Empty result tool name defaults to "communicate".
	if !isResultToolDefinition("other", "communicate", "") {
		t.Fatal("empty result tool name should default to communicate")
	}
}
