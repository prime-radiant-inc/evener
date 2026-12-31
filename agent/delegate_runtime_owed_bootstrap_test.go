package agent

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

// TestCovAbortOwedDelegateBootstrap covers abortOwedDelegateBootstrap: the error-cleanup path that iterates
// restored candidates in reverse, calling prepareDeferredOwedStart for each
// not-done entry.
func TestCovAbortOwedDelegateBootstrap(t *testing.T) {
	controller, _ := newDelegateControllerTestHarness(t, 3, 1)
	root := &Session{
		id:                 "root-session",
		state:              SessionProcessing,
		delegateController: controller,
		subagents:          newSubagentManager(nil),
		stream:             newEventStream(4),
	}
	controller.rootRuntime = root

	newRestored := func(delegateID string) owedBootstrapRuntime {
		t.Helper()
		seedDelegateControllerRunning(t, controller, delegateID, "")
		child := &Session{
			id:        "child-" + delegateID,
			subagents: newSubagentManager(nil),
			stream:    newEventStream(1),
		}
		sub := &subagent{id: child.id, sess: child}
		root.subagents.track(sub)
		lease := delegateLease{delegateID: delegateID, generation: 1}
		controller.mu.Lock()
		controller.live[delegateID].bindFixtureRuntime(child)
		descriptor := controller.durable[delegateID].Descriptor
		controller.mu.Unlock()
		return owedBootstrapRuntime{
			owner: root,
			sub:   sub,
			started: delegateStartCommit{
				lease:      lease,
				descriptor: descriptor,
			},
		}
	}

	first := newRestored("dlg_first")
	second := newRestored("dlg_second")
	doneChild := &Session{id: "child-done", subagents: newSubagentManager(nil), stream: newEventStream(1)}
	doneSub := &subagent{id: doneChild.id, sess: doneChild}
	root.subagents.track(doneSub)
	gate := &owedBootstrapRestore{
		restored: []owedBootstrapRuntime{first, {sub: doneSub}, second},
		done:     map[*subagent]bool{doneSub: true},
	}
	if err := root.abortOwedDelegateBootstrap(gate, errors.New("test abort")); err != nil {
		t.Fatalf("abort owed bootstrap: %v", err)
	}

	root.delegateDeliveryMu.Lock()
	gotOrder := make([]string, 0, len(root.pendingDelegateDeliveries))
	for _, delivery := range root.pendingDelegateDeliveries {
		gotOrder = append(gotOrder, delivery.delegateID)
	}
	root.delegateDeliveryMu.Unlock()
	if want := []string{"dlg_second", "dlg_first"}; !reflect.DeepEqual(gotOrder, want) {
		t.Fatalf("cleanup delivery order = %v, want reverse restored order %v", gotOrder, want)
	}
	for _, restored := range []owedBootstrapRuntime{first, second} {
		if got := root.subagents.get(restored.sub.id); got != nil {
			t.Fatalf("unfinished restored subagent %q remained tracked", restored.sub.id)
		}
		restored.sub.sess.mu.Lock()
		state := restored.sub.sess.state
		restored.sub.sess.mu.Unlock()
		if state != SessionClosed {
			t.Fatalf("unfinished restored session %q state = %v, want closed", restored.sub.id, state)
		}
	}
	if got := root.subagents.get(doneSub.id); got != doneSub {
		t.Fatalf("done restored subagent = %p, want retained %p", got, doneSub)
	}
	doneChild.mu.Lock()
	doneState := doneChild.state
	doneChild.mu.Unlock()
	if doneState == SessionClosed {
		t.Fatal("done restored session was cleaned up")
	}
}

func TestCovAdmitOwedDelegateAttentionStarts_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	if err := s.admitOwedDelegateAttentionStarts(); err == nil {
		t.Fatal("nil session should return error")
	}
}

func TestCovAdmitOwedDelegateAttentionStarts_NilController(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if err := s.admitOwedDelegateAttentionStarts(); err == nil {
		t.Fatal("nil controller should return error")
	}
}

func TestCovAdmitOwedDelegateAttentionStarts_EmptyStateDir(t *testing.T) {
	t.Parallel()
	s := &Session{delegateController: &delegateTreeController{}}
	if err := s.admitOwedDelegateAttentionStarts(); err != nil {
		t.Fatalf("empty StateDir should return nil: %v", err)
	}
}

// TestCovOwedBootstrapRestoreOpen covers owedBootstrapRestore.open.
func TestCovOwedBootstrapRestoreOpen(t *testing.T) {
	t.Parallel()
	gate := &owedBootstrapRestore{
		held:    true,
		pending: make(map[*Session]func()),
		done:    make(map[*subagent]bool),
	}
	// Add a pending callback.
	called := false
	sess := &Session{}
	gate.pending[sess] = func() { called = true }
	gate.open()
	if gate.held {
		t.Fatal("held should be false after open")
	}
	if !called {
		t.Fatal("pending callback should be called")
	}
	if len(gate.pending) != 0 {
		t.Fatal("pending should be cleared")
	}
	if gate.restored != nil {
		t.Fatal("restored should be cleared")
	}
	if gate.done != nil {
		t.Fatal("done should be cleared")
	}

	// Open with no pending — no panic.
	gate2 := &owedBootstrapRestore{held: true, pending: make(map[*Session]func()), done: make(map[*subagent]bool)}
	gate2.open()
	if gate2.held {
		t.Fatal("held should be false")
	}
}

// TestCovOwedBootstrapRestoreAdd_NilNotify covers owedBootstrapRestore.add: nil notify callback.
func TestCovOwedBootstrapRestoreAdd_NilNotify(t *testing.T) {
	t.Parallel()
	gate := &owedBootstrapRestore{held: true, pending: make(map[*Session]func()), done: make(map[*subagent]bool)}
	sub := &subagent{sess: &Session{}}
	// sess has nil notifyFunc — should return error.
	err := gate.add(&Session{}, sub, delegateStartCommit{})
	if err == nil {
		t.Fatal("nil notifyFunc should return error")
	}
	if !strings.Contains(err.Error(), "notify callback is unavailable") {
		t.Fatalf("error: %v", err)
	}
}
