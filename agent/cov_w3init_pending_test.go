package agent

import (
	"context"
	"reflect"
	"testing"

	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/plugin"
)

// TestW3Init_PendingSessionStart_NilReceiver covers the nil-receiver guard.
func TestW3Init_PendingSessionStart_NilReceiver(t *testing.T) {
	t.Parallel()
	var s *Session
	_, _, gotResult, gotKind := s.pendingSessionStartForUserTurn(context.Background())
	if gotResult || gotKind {
		t.Fatalf("nil receiver returned result=%v kind=%v, want both false", gotResult, gotKind)
	}
}

// TestW3Init_PendingSessionStart_NoPendingHook covers the early return: with no
// hook in flight the call reports neither a result nor a kind to run.
func TestW3Init_PendingSessionStart_NoPendingHook(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	_, _, gotResult, gotKind := s.pendingSessionStartForUserTurn(context.Background())
	if gotResult || gotKind {
		t.Fatalf("no-pending call returned result=%v kind=%v, want both false", gotResult, gotKind)
	}
}

// TestW3Init_PendingSessionStart_CtxCancelledInLoop covers the in-loop context
// cancellation arm: an in-flight hook plus an already-cancelled context returns
// without a result.
func TestW3Init_PendingSessionStart_CtxCancelledInLoop(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	kind := plugin.SessionStartKindStartup
	s.mu.Lock()
	s.pendingSessionStartInFlight = true
	s.pendingSessionStartKind = &kind
	s.pendingSessionStartResult = nil
	s.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, gotResult, gotKind := s.pendingSessionStartForUserTurn(ctx)
	if gotResult || gotKind {
		t.Fatalf("cancelled-in-loop returned result=%v kind=%v, want both false", gotResult, gotKind)
	}
}

// TestW3Init_PendingSessionStart_AfterFuncBroadcast covers the AfterFunc
// registration and its cancel-triggered broadcast: the waiter blocks, the
// wait-entered seam cancels the context, and the AfterFunc wakes the cond so the
// loop re-checks the context and returns.
func TestW3Init_PendingSessionStart_AfterFuncBroadcast(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	kind := plugin.SessionStartKindStartup
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	s.pendingSessionStartInFlight = true
	s.pendingSessionStartKind = &kind
	s.pendingSessionStartResult = nil
	// Called while holding s.mu, just before the cond wait. Cancelling here makes
	// the freshly registered AfterFunc fire and broadcast, waking the wait.
	s.pendingSessionStartWaitEntered = cancel
	s.mu.Unlock()

	_, _, gotResult, gotKind := s.pendingSessionStartForUserTurn(ctx)
	if gotResult || gotKind {
		t.Fatalf("afterfunc-broadcast returned result=%v kind=%v, want both false", gotResult, gotKind)
	}
}

// TestW3Init_PendingSessionStart_RestoreRunResultReachesNextUserTurnOnce pins
// the deferred-restore path: the hook runs once for the restore, its result is
// held for the first accepted user turn (which must not run the hook again),
// and that turn consumes it.
func TestW3Init_PendingSessionStart_RestoreRunResultReachesNextUserTurnOnce(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	s.deferSessionStartHooks(plugin.SessionStartKindResume)

	kind, ok := s.beginPendingSessionStartHooksForRestoreSideEffects()
	if !ok || kind != plugin.SessionStartKindResume {
		t.Fatalf("begin = (%q, %v), want the pending resume kind", kind, ok)
	}
	if _, again := s.beginPendingSessionStartHooksForRestoreSideEffects(); again {
		t.Fatal("a restore run already in flight began a second time")
	}

	want := hooks.RunResult{ModelContext: []string{"restored context"}}
	s.finishPendingSessionStartHooksForRestoreSideEffects(kind, want)

	got, _, haveResult, shouldRun := s.pendingSessionStartForUserTurn(context.Background())
	if !haveResult || shouldRun {
		t.Fatalf("user turn after the restore run: haveResult=%v shouldRun=%v, want the stored result and no second run", haveResult, shouldRun)
	}
	if !reflect.DeepEqual(got.ModelContext, want.ModelContext) {
		t.Fatalf("stored result ModelContext = %v, want %v", got.ModelContext, want.ModelContext)
	}
	if _, _, haveResult, shouldRun := s.pendingSessionStartForUserTurn(context.Background()); haveResult || shouldRun {
		t.Fatalf("second user turn: haveResult=%v shouldRun=%v, want nothing left pending", haveResult, shouldRun)
	}
}

// TestW3Init_PendingSessionStart_NilAndEmptyKindsAreNoOps covers the guards: a
// nil session has no pending hook to begin, and deferring an empty kind leaves
// nothing pending.
func TestW3Init_PendingSessionStart_NilAndEmptyKindsAreNoOps(t *testing.T) {
	t.Parallel()
	var nilSession *Session
	if _, ok := nilSession.beginPendingSessionStartHooksForRestoreSideEffects(); ok {
		t.Fatal("nil session began a pending hook")
	}
	nilSession.deferSessionStartHooks(plugin.SessionStartKindResume)
	nilSession.finishPendingSessionStartHooksForRestoreSideEffects(plugin.SessionStartKindResume, hooks.RunResult{})

	s := newSession(t)
	s.deferSessionStartHooks("")
	if _, ok := s.beginPendingSessionStartHooksForRestoreSideEffects(); ok {
		t.Fatal("deferring an empty kind left a pending hook")
	}
}
