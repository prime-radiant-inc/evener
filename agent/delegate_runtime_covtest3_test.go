package agent

import (
	"context"
	"errors"
	"testing"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/llm"
)

// TestDelegateRuntimeSend_NilOwner covers the nil-owner path in send
// (line 781-782).
func TestDelegateRuntimeSend_NilOwner(t *testing.T) {
	t.Parallel()
	var runtime delegateRuntime
	outcome := runtime.send(context.Background(), "dlg_1", "hello", 0)
	if outcome.result.Err == nil {
		t.Fatal("expected error for nil owner")
	}
}

// TestDelegateRuntimeSend_NilController covers the nil-controller path
// (line 781-782) with a non-nil owner but nil delegateController.
func TestDelegateRuntimeSend_NilController(t *testing.T) {
	t.Parallel()
	runtime := delegateRuntime{owner: &Session{}}
	outcome := runtime.send(context.Background(), "dlg_1", "hello", 0)
	if outcome.result.Err == nil {
		t.Fatal("expected error for nil controller")
	}
}

// A send that names no delegate or carries no message is refused as a malformed
// request: it is not looked up as an unknown target and never wakes the delegate.
func TestDelegateRuntimeSend_RefusesMissingArguments(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	fixture.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("woken by an empty message") },
	})
	root := restoreSupervisionRoot(t, fixture, nil)
	runtime := delegateRuntime{owner: root}
	if err := runtime.send(context.Background(), "", "hello", 0).result.Err; err == nil || errors.Is(err, errDelegateNotControllable) {
		t.Fatalf("send without a delegate id = %v, want a malformed-request refusal", err)
	}
	if err := runtime.send(context.Background(), fixture.delegateID, "", 0).result.Err; err == nil {
		t.Fatal("send without a message was accepted")
	}
	if sub := root.subagents.get(fixture.childID); sub != nil {
		t.Fatal("a refused send brought the delegate's runtime up")
	}
}

// TestRuntimeForDelegateOwner_NilController covers the nil-controller guard
// in runtimeForDelegateOwnerLocked.
func TestRuntimeForDelegateOwner_NilController(t *testing.T) {
	t.Parallel()
	var c *delegateTreeController
	if got := c.runtimeForDelegateOwnerLocked(delegateSnapshot{}); got != nil {
		t.Fatal("expected nil for nil controller")
	}
}
