package hub

// Tests for POST /s/<id>/promote-queued (issue #22): the hub REST fallback
// for the queue-preview row's promote action. The hub relays the index to
// the daemon's turn/promoteQueuedAsSteer; failures surface honestly (400 on
// a malformed body, 404 when the session isn't live, the daemon's Conflict
// when the turn already ended or the index no longer resolves).

// Tests for POST /s/<id>/cancel-queued (issue #23): the hub REST fallback
// for the queue-preview row's cancel action (and the removal half of the
// row's edit action). The hub relays the index to the daemon's
// turn/cancelQueued and passes the removed-text echo back to the client;
// failures surface honestly (400 on a malformed body, 404 when the session
// isn't live, the daemon's Conflict when the index no longer resolves or
// the queue shifted under the client's snapshot, review F1).

import (
	"context"
	"errors"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
)

// queuedRowRecordingSource is a scripted remote source that records the
// queued-row params (promote or cancel) it was asked to relay.
type queuedRowRecordingSource struct {
	*scriptedAppSource
	gotIndex      int
	gotExpectedID string
	calls         int
	removedText   string
}

func (s *queuedRowRecordingSource) PromoteQueuedAsSteer(_ context.Context, params appwire.TurnPromoteQueuedAsSteerParams) (appwire.TurnPromoteQueuedAsSteerResponse, error) {
	s.calls++
	s.gotIndex = params.Index
	s.gotExpectedID = params.ExpectedEntryID
	return appwire.TurnPromoteQueuedAsSteerResponse{}, nil
}

func (s *queuedRowRecordingSource) CancelQueued(_ context.Context, params appwire.TurnCancelQueuedParams) (appwire.TurnCancelQueuedResponse, error) {
	s.calls++
	s.gotIndex = params.Index
	s.gotExpectedID = params.ExpectedEntryID
	return appwire.TurnCancelQueuedResponse{RemovedText: s.removedText}, nil
}

func newPromoteThread() appwire.Thread {
	return appwire.Thread{
		ID: "thread-1", SessionID: "thread-1", Source: "remote", Name: "promote test",
		CWD: "/work/project", ModelProvider: "provider/model",
		Status: appwire.ThreadStatus{Type: "active"},
		Turns:  []appwire.Turn{{ID: "turn-1", Status: appwire.TurnStatusCompleted}},
		Evener: appwire.EvenerThread{Ref: "remote:thread-1", ActiveTurnID: "turn-2",
			Capabilities: appwire.ThreadCapabilities{Steer: true, Queue: true}},
	}
}

// newCancelThread uses the REALISTIC mid-turn capability set (review C1):
// Send is false while a turn is in flight — exactly when the queue preview
// and its cancel/edit buttons exist. An earlier draft of this test stubbed
// the impossible combination {Send:true, Steer:true, Queue:true}, which
// masked that gating cancel on the Send capability 503'd every real
// mid-turn cancel/edit.
func newCancelThread() appwire.Thread {
	return appwire.Thread{
		ID: "thread-1", SessionID: "thread-1", Source: "remote", Name: "cancel test",
		CWD: "/work/project", ModelProvider: "provider/model",
		Status: appwire.ThreadStatus{Type: "active"},
		Turns:  []appwire.Turn{{ID: "turn-1", Status: appwire.TurnStatusCompleted}},
		Evener: appwire.EvenerThread{Ref: "remote:thread-1", ActiveTurnID: "turn-2",
			Capabilities: appwire.ThreadCapabilities{Send: false, Steer: true, Queue: true}},
	}
}

// newQueuedRowRelayServer registers source and returns the hub app server the
// queued-row relay tests dispatch through.
func newQueuedRowRelayServer(source *queuedRowRecordingSource) *appserver.Server {
	registry := appsource.NewRegistry()
	registry.Add(source)
	return newHubAppServer(hubcore.WebConfig{Past: hubcore.NewPastIndex("")}, registry)
}

// TestHubRPCPromoteQueuedAsSteerRelays drives the appwire RPC path: the hub
// app server must route turn/promoteQueuedAsSteer to the source owning the
// ref, forwarding the index, and reject a negative index client-side.
func TestHubRPCPromoteQueuedAsSteerRelays(t *testing.T) {
	source := &queuedRowRecordingSource{
		scriptedAppSource: &scriptedAppSource{id: "remote", thread: newPromoteThread()},
		gotIndex:          -1,
	}
	server := newQueuedRowRelayServer(source)
	dispatch := func(params appwire.TurnPromoteQueuedAsSteerParams) error {
		_, err := dispatchAppwire[any](context.Background(), t, server.Router(), appwire.MethodTurnPromoteQueuedAsSteer, params)
		return err
	}

	if err := dispatch(appwire.TurnPromoteQueuedAsSteerParams{ClientMutationID: "test-mutation", ExpectedInstanceID: "thread-1", Ref: "remote:thread-1", Index: 2, ExpectedEntryID: "q_9_def"}); err != nil {
		t.Fatalf("dispatch promote: %v", err)
	}
	if source.calls != 1 || source.gotIndex != 2 {
		t.Fatalf("promote relay calls=%d index=%d, want 1/2", source.calls, source.gotIndex)
	}
	if source.gotExpectedID != "q_9_def" {
		t.Fatalf("promote relay expectedEntryId=%q, want q_9_def", source.gotExpectedID)
	}

	err := dispatch(appwire.TurnPromoteQueuedAsSteerParams{ClientMutationID: "test-mutation", ExpectedInstanceID: "thread-1", ExpectedEntryID: "test-entry", Ref: "remote:thread-1", Index: -1})
	if err == nil {
		t.Fatal("expected error for negative index")
	}
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams {
		t.Fatalf("err=%v, want InvalidParams wire error", err)
	}
	if source.calls != 1 {
		t.Fatalf("source called %d times after negative index, want 1", source.calls)
	}
}

// TestHubRPCCancelQueuedRelays drives the appwire RPC path: the hub app
// server must route turn/cancelQueued to the source owning the ref,
// forwarding the index and echoing the removal, and reject a negative index
// client-side. The scripted thread carries the realistic mid-turn caps
// {Send:false, Steer:true, Queue:true} (review C1), so this also pins that
// the relay gates on Queue — a Send-gated relay would 503 here.
func TestHubRPCCancelQueuedRelays(t *testing.T) {
	source := &queuedRowRecordingSource{
		scriptedAppSource: &scriptedAppSource{id: "remote", thread: newCancelThread()},
		gotIndex:          -1,
	}
	source.removedText = "echo me"
	server := newQueuedRowRelayServer(source)
	dispatch := func(params appwire.TurnCancelQueuedParams) (any, error) {
		return dispatchAppwire[any](context.Background(), t, server.Router(), appwire.MethodTurnCancelQueued, params)
	}

	result, err := dispatch(appwire.TurnCancelQueuedParams{ClientMutationID: "test-mutation", ExpectedInstanceID: "thread-1", Ref: "remote:thread-1", Index: 2, ExpectedEntryID: "q_9_def"})
	if err != nil {
		t.Fatalf("dispatch cancel: %v", err)
	}
	if source.calls != 1 || source.gotIndex != 2 {
		t.Fatalf("cancel relay calls=%d index=%d, want 1/2", source.calls, source.gotIndex)
	}
	if source.gotExpectedID != "q_9_def" {
		t.Fatalf("cancel relay expectedEntryId=%q, want q_9_def", source.gotExpectedID)
	}
	resp, ok := result.(appwire.TurnCancelQueuedResponse)
	if !ok {
		t.Fatalf("result type=%T, want TurnCancelQueuedResponse", result)
	}
	if resp.RemovedText != "echo me" {
		t.Fatalf("removedText=%q, want echo me", resp.RemovedText)
	}

	_, err = dispatch(appwire.TurnCancelQueuedParams{ClientMutationID: "test-mutation", ExpectedInstanceID: "thread-1", ExpectedEntryID: "test-entry", Ref: "remote:thread-1", Index: -1})
	if err == nil {
		t.Fatal("expected error for negative index")
	}
	var wireErr appwire.WireError
	if !errors.As(err, &wireErr) || wireErr.Code != appwire.CodeInvalidParams {
		t.Fatalf("err=%v, want InvalidParams wire error", err)
	}
	if source.calls != 1 {
		t.Fatalf("source called %d times after negative index, want 1", source.calls)
	}
}
