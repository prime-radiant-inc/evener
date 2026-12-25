package hub

import (
	"context"
	"encoding/json"
	"testing"

	"primeradiant.com/evener/appwire"
)

// lateReaderSource answers a read with the state it had when the read began,
// after whatever the test does in the meantime.
type lateReaderSource struct {
	relayBroadcastSource
	duringRead func()
}

func (s *lateReaderSource) ReadThread(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
	if s.duringRead != nil {
		s.duringRead()
	}
	return appwire.ThreadReadResponse{Thread: s.thread}, nil
}

func (s *lateReaderSource) record(length int64) {
	s.notifications <- *appwire.NotificationMessage(appwire.NotifyHistoryUpdated, appwire.HistoryUpdatedParams{
		ThreadID: s.thread.ID,
		Ref:      s.thread.Evener.Ref,
		Snapshot: appwire.SnapshotIdentity{Incarnation: "one", Length: length},
	}).Notification
}

func nextRelayedFrame(t *testing.T, client *appwire.Client) appwire.Notification {
	t.Helper()
	select {
	case got := <-client.Notifications():
		return got
	case <-t.Context().Done():
		t.Fatal("the test ended before the frame arrived")
		return appwire.Notification{}
	}
}

func requireHistoryLength(t *testing.T, got appwire.Notification, want int64) {
	t.Helper()
	var params appwire.HistoryUpdatedParams
	if got.Method != appwire.NotifyHistoryUpdated {
		t.Fatalf("got %s, want the history update of length %d", got.Method, want)
	}
	if err := json.Unmarshal(got.Params, &params); err != nil {
		t.Fatal(err)
	}
	if params.Snapshot.Length != want {
		t.Fatalf("got the history update of length %d, want %d", params.Snapshot.Length, want)
	}
}

// A client that opens a conversation another client already watches is
// registered for frames after its answer was read. What the watcher received in
// between is in neither that answer nor a later frame, so the client has to be
// told before it takes the next update for its new cut.
func TestHubReadTellsAClientWhatPassedWhileItWasAnswered(t *testing.T) {
	const ref = "far:th"
	source := &lateReaderSource{relayBroadcastSource: relayBroadcastSource{
		id:            "far",
		thread:        appwire.Thread{ID: "th", SessionID: "th", Source: "far", Evener: appwire.EvenerThread{Ref: ref}},
		notifications: make(chan appwire.Notification),
		canceled:      make(chan struct{}, 1),
	}}
	hub := newWebSourceTestServer(t, source)
	read := func(client *appwire.Client) {
		t.Helper()
		if _, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref, Subscribe: true}); err != nil {
			t.Fatal(err)
		}
	}
	watcher, late := dialHubRPCInitialized(t, hub), dialHubRPCInitialized(t, hub)
	read(watcher)

	source.duringRead = func() {
		source.record(2)
		requireHistoryLength(t, nextRelayedFrame(t, watcher), 2)
	}
	read(late)
	source.duringRead = nil
	source.record(3)

	resync := nextRelayedFrame(t, late)
	if resync.Method != appwire.NotifyEvenerThreadResync {
		t.Fatalf("first frame after the answer is %s, want %s", resync.Method, appwire.NotifyEvenerThreadResync)
	}
	var target appwire.ThreadResyncParams
	if err := json.Unmarshal(resync.Params, &target); err != nil {
		t.Fatal(err)
	}
	if target.Ref != ref || target.ThreadID != "th" {
		t.Fatalf("resync names %q %q, want the conversation that was read", target.Ref, target.ThreadID)
	}
	requireHistoryLength(t, nextRelayedFrame(t, late), 3)
	// The client already watching missed nothing and is asked for nothing.
	requireHistoryLength(t, nextRelayedFrame(t, watcher), 3)

	// The re-read runs on a registered connection: frames keep arriving while
	// it is answered, so it ends the exchange.
	source.duringRead = func() {
		source.record(4)
		requireHistoryLength(t, nextRelayedFrame(t, late), 4)
	}
	read(late)
	source.duringRead = nil
	source.record(5)
	requireHistoryLength(t, nextRelayedFrame(t, late), 5)

	// An answer during which nothing passed is complete.
	next := dialHubRPCInitialized(t, hub)
	read(next)
	source.record(6)
	requireHistoryLength(t, nextRelayedFrame(t, next), 6)
}
