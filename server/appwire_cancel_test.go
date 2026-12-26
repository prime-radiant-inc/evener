package server

// Tests for the turn/cancelQueued appwire method (issue #23): the daemon
// removes the queued follow-up at the requested index so it is never
// consumed, echoing the removed entry's full text and image count. Like
// turn/promoteQueuedAsSteer, cancel does NOT require an active turn — a
// queued entry is cancellable whenever it is still queued. Failures are
// honest: closed → Conflict, negative index → InvalidParams, no callback →
// Unavailable, and a session-side rejection (the index fell out of range or
// the expected entry id no longer matches, review F1) propagates as
// Conflict.

import (
	"context"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func TestServerAppWireTurnCancelQueuedDispatchesIndex(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	srv.SetProcessing(true)
	seedStatus(srv, StatusInfo{SessionID: "th_1", State: "active"})
	gotIndex := -1
	var gotExpectedID string
	srv.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
		Cancel: func(params appwire.TurnCancelQueuedParams) (appwire.TurnCancelQueuedResponse, error) {
			gotIndex = params.Index
			gotExpectedID = params.ExpectedEntryID
			return appwire.TurnCancelQueuedResponse{RemovedText: "the removed text", RemovedImages: 2}, nil
		},
	})

	conn := newAppWireTestConn(t, srv)
	got := appWireCall[appwire.TurnCancelQueuedResponse](t, conn, appwire.MethodTurnCancelQueued, appwire.TurnCancelQueuedParams{ClientMutationID: "test-mutation", ExpectedInstanceID: "th_1", Ref: "local:th_1", Index: 1, ExpectedEntryID: "q_1_abc"})
	if gotIndex != 1 || gotExpectedID != "q_1_abc" {
		t.Fatalf("cancel func got index=%d expectedID=%q, want 1/q_1_abc", gotIndex, gotExpectedID)
	}
	if got.RemovedText != "the removed text" || got.RemovedImages != 2 {
		t.Fatalf("response=%+v, want removedText/removedImages echoed", got)
	}
}

// TestServerAppWireTurnCancelQueuedAllowedWhileIdle pins the difference from
// promote: canceling a queued follow-up does not require an in-flight turn.
func TestServerAppWireTurnCancelQueuedAllowedWhileIdle(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	srv.SetProcessing(false)
	seedStatus(srv, StatusInfo{SessionID: "th_1", State: "idle"})
	called := 0
	srv.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
		Cancel: func(appwire.TurnCancelQueuedParams) (appwire.TurnCancelQueuedResponse, error) {
			called++
			return appwire.TurnCancelQueuedResponse{RemovedText: "text"}, nil
		},
	})

	conn := newAppWireTestConn(t, srv)
	appWireCall[appwire.TurnCancelQueuedResponse](t, conn, appwire.MethodTurnCancelQueued, appwire.TurnCancelQueuedParams{ClientMutationID: "test-mutation", ExpectedInstanceID: "th_1", ExpectedEntryID: "test-entry", Ref: "local:th_1", Index: 0})
	if called != 1 {
		t.Fatalf("cancel func called %d times, want 1", called)
	}
}

func TestServerAppWireTurnCancelQueuedRejectsNegativeIndex(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	srv.SetProcessing(true)
	seedStatus(srv, StatusInfo{SessionID: "th_1", State: "active"})
	srv.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
		Cancel: func(appwire.TurnCancelQueuedParams) (appwire.TurnCancelQueuedResponse, error) {
			return appwire.TurnCancelQueuedResponse{}, nil
		},
	})

	conn := newAppWireTestConn(t, srv)
	werr := appWireCallError(t, conn, appwire.MethodTurnCancelQueued, appwire.TurnCancelQueuedParams{ClientMutationID: "test-mutation", ExpectedInstanceID: "th_1", ExpectedEntryID: "test-entry", Ref: "local:th_1", Index: -1})
	if werr.Code != appwire.CodeInvalidParams {
		t.Fatalf("error=%+v, want InvalidParams", werr)
	}
}

func TestServerAppWireTurnCancelQueuedDelegatesWhenProjectionIsClosed(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	srv.SetProcessing(false)
	seedStatus(srv, StatusInfo{SessionID: "th_1", State: "closed"})
	called := 0
	srv.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
		Cancel: func(appwire.TurnCancelQueuedParams) (appwire.TurnCancelQueuedResponse, error) {
			called++
			return appwire.TurnCancelQueuedResponse{RemovedText: "stored"}, nil
		},
	})

	conn := newAppWireTestConn(t, srv)
	appWireCall[appwire.TurnCancelQueuedResponse](t, conn, appwire.MethodTurnCancelQueued, appwire.TurnCancelQueuedParams{ClientMutationID: "test-mutation", ExpectedInstanceID: "th_1", ExpectedEntryID: "test-entry", Ref: "local:th_1", Index: 0})
	if called != 1 {
		t.Fatalf("closed projection dispatch: called=%d, want 1", called)
	}
}

func TestServerAppWireTurnCancelQueuedUnavailableWithoutFunc(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	srv.SetProcessing(true)
	seedStatus(srv, StatusInfo{SessionID: "th_1", State: "active"})

	conn := newAppWireTestConn(t, srv)
	werr := appWireCallError(t, conn, appwire.MethodTurnCancelQueued, appwire.TurnCancelQueuedParams{ClientMutationID: "test-mutation", ExpectedInstanceID: "th_1", ExpectedEntryID: "test-entry", Ref: "local:th_1", Index: 0})
	if werr.Code != appwire.CodeUnavailable {
		t.Fatalf("error=%+v, want Unavailable", werr)
	}
}

// TestServerAppWireTurnCancelQueuedPropagatesSessionError pins the review-F2
// mapping: session-side rejections (stale index, shifted id) are Conflicts
// so the client can re-sync its preview.
func TestServerAppWireTurnCancelQueuedPropagatesSessionError(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	srv.SetProcessing(true)
	seedStatus(srv, StatusInfo{SessionID: "th_1", State: "active"})
	srv.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
		Cancel: func(appwire.TurnCancelQueuedParams) (appwire.TurnCancelQueuedResponse, error) {
			return appwire.TurnCancelQueuedResponse{}, appwire.Conflict("cancel: queue index 3 out of range (depth 1)")
		},
	})

	conn := newAppWireTestConn(t, srv)
	werr := appWireCallError(t, conn, appwire.MethodTurnCancelQueued, appwire.TurnCancelQueuedParams{ClientMutationID: "test-mutation", ExpectedInstanceID: "th_1", ExpectedEntryID: "test-entry", Ref: "local:th_1", Index: 3})
	if werr.Code != appwire.CodeConflict {
		t.Fatalf("error=%+v, want Conflict", werr)
	}
}

// TestServerAppWireTurnCancelQueuedThroughSession exercises the full stack
// the way cmd/evener serve wires it: the RPC drives the real agent session's
// CancelQueued, so the canceled entry leaves the queue (and is never
// consumed) while the other queued message stays queued. The thread
// snapshot carries the full Texts the edit affordance restores into the
// composer.
func TestServerAppWireTurnCancelQueuedThroughSession(t *testing.T) {
	sess, script, _, _ := newScriptedSession(t)
	defer sess.Close()
	started := make(chan struct{})
	release := make(chan struct{})
	turnDone := make(chan struct{})
	script.script(func(llm.Request) (llm.Response, error) {
		close(started)
		<-release
		return llm.Response{}, context.Canceled
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		_, _ = sess.ProcessInput(ctx, "keep turn active", nil)
		close(turnDone)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("session did not enter active turn")
	}

	for _, msg := range []string{"alpha\nwith a second line", "bravo"} {
		if err := enqueueText(sess, msg); err != nil {
			t.Fatalf("Enqueue %q: %v", msg, err)
		}
	}

	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", sess.ID())
	srv.SetProcessing(true)
	seedStatus(srv, StatusInfo{SessionID: sess.ID(), State: "active"})
	srv.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
		Cancel: sess.AcceptClientMutationCancelQueued,
	})
	publishSessionQueueEnvelope(srv, sess)

	conn := newAppWireTestConn(t, srv)

	// The thread snapshot must carry the full untruncated texts and the
	// entry ids the UI sends back as expected identity.
	read := appWireCall[appwire.ThreadReadResponse](t, conn, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: "local:" + sess.ID()})
	queue := read.Thread.Evener.Queue
	if len(queue.IDs) != 2 || queue.IDs[0] == "" || queue.IDs[1] == "" {
		t.Fatalf("thread queue IDs = %#v, want two non-empty ids", queue.IDs)
	}
	if len(queue.Texts) != 2 || queue.Texts[0] != "alpha\nwith a second line" || queue.Texts[1] != "bravo" {
		t.Fatalf("thread queue Texts = %#v, want full untruncated texts", queue.Texts)
	}

	// The entry id names the message, whatever index the client saw it at.
	removed := appWireCall[appwire.TurnCancelQueuedResponse](t, conn, appwire.MethodTurnCancelQueued, appwire.TurnCancelQueuedParams{ClientMutationID: "cancel-alpha", ExpectedInstanceID: sess.ID(), Ref: "local:" + sess.ID(), Index: 1, ExpectedEntryID: queue.IDs[0]})
	if removed.RemovedText != "alpha\nwith a second line" {
		t.Fatalf("removedText = %q, want the full multi-line message", removed.RemovedText)
	}
	if preview := queuePreview(sess); len(preview) != 1 || preview[0] != "bravo" {
		t.Fatalf("QueuePreview after cancel: got %#v, want [bravo]", preview)
	}

	// A message that has left the queue is refused, and the one that stands at
	// its index stays.
	gone := appWireCallError(t, conn, appwire.MethodTurnCancelQueued, appwire.TurnCancelQueuedParams{ClientMutationID: "cancel-gone", ExpectedInstanceID: sess.ID(), Ref: "local:" + sess.ID(), Index: 0, ExpectedEntryID: queue.IDs[0]})
	if gone.Code != appwire.CodeConflict {
		t.Fatalf("cancel of a removed message: error=%+v, want Conflict", gone)
	}
	if preview := queuePreview(sess); len(preview) != 1 {
		t.Fatalf("QueuePreview after the refusal: got %#v, want [bravo]", preview)
	}
	cancel()
	close(release)
	select {
	case <-turnDone:
	case <-time.After(time.Second):
		t.Fatal("session turn did not finish after cancel")
	}
}

// TestServerAppWireTurnCancelQueued tables the handlers' dispatch, refusal and
// error cases for canceling a queued follow-up.
func TestServerAppWireTurnCancelQueued(t *testing.T) {
	setup := func(t *testing.T, processing bool, state string) *Server {
		t.Helper()
		srv := NewServer(ServerConfig{})
		setAppIdentity(t, srv, "local", "th_1")
		srv.SetProcessing(processing)
		seedStatus(srv, StatusInfo{SessionID: "th_1", State: state})
		return srv
	}
	cases := []struct {
		name string
		run  func(t *testing.T)
	}{
		{
			name: "dispatches index and expected entry id",
			run: func(t *testing.T) {
				srv := setup(t, true, "active")
				gotIndex := -1
				var gotExpectedID string
				srv.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
					Cancel: func(params appwire.TurnCancelQueuedParams) (appwire.TurnCancelQueuedResponse, error) {
						gotIndex = params.Index
						gotExpectedID = params.ExpectedEntryID
						return appwire.TurnCancelQueuedResponse{RemovedText: "the removed text", RemovedImages: 2}, nil
					},
				})

				conn := newAppWireTestConn(t, srv)
				got := appWireCall[appwire.TurnCancelQueuedResponse](t, conn, appwire.MethodTurnCancelQueued, appwire.TurnCancelQueuedParams{ClientMutationID: "test-mutation", ExpectedInstanceID: "th_1", Ref: "local:th_1", Index: 1, ExpectedEntryID: "q_1_abc"})
				if gotIndex != 1 || gotExpectedID != "q_1_abc" {
					t.Fatalf("cancel func got index=%d expectedID=%q, want 1/q_1_abc", gotIndex, gotExpectedID)
				}
				if got.RemovedText != "the removed text" || got.RemovedImages != 2 {
					t.Fatalf("response=%+v, want removedText/removedImages echoed", got)
				}
			},
		},
		{
			name: "allowed while idle",
			run: func(t *testing.T) {
				srv := setup(t, false, "idle")
				called := 0
				srv.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
					Cancel: func(appwire.TurnCancelQueuedParams) (appwire.TurnCancelQueuedResponse, error) {
						called++
						return appwire.TurnCancelQueuedResponse{RemovedText: "text"}, nil
					},
				})

				conn := newAppWireTestConn(t, srv)
				appWireCall[appwire.TurnCancelQueuedResponse](t, conn, appwire.MethodTurnCancelQueued, appwire.TurnCancelQueuedParams{ClientMutationID: "test-mutation", ExpectedInstanceID: "th_1", ExpectedEntryID: "test-entry", Ref: "local:th_1", Index: 0})
				if called != 1 {
					t.Fatalf("cancel func called %d times, want 1", called)
				}
			},
		},
		{
			name: "rejects negative index",
			run: func(t *testing.T) {
				srv := setup(t, true, "active")
				srv.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
					Cancel: func(appwire.TurnCancelQueuedParams) (appwire.TurnCancelQueuedResponse, error) {
						return appwire.TurnCancelQueuedResponse{}, nil
					},
				})

				conn := newAppWireTestConn(t, srv)
				werr := appWireCallError(t, conn, appwire.MethodTurnCancelQueued, appwire.TurnCancelQueuedParams{ClientMutationID: "test-mutation", ExpectedInstanceID: "th_1", ExpectedEntryID: "test-entry", Ref: "local:th_1", Index: -1})
				if werr.Code != appwire.CodeInvalidParams {
					t.Fatalf("error=%+v, want InvalidParams", werr)
				}
			},
		},
		{
			name: "delegates when projection is closed",
			run: func(t *testing.T) {
				srv := setup(t, false, "closed")
				called := 0
				srv.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
					Cancel: func(appwire.TurnCancelQueuedParams) (appwire.TurnCancelQueuedResponse, error) {
						called++
						return appwire.TurnCancelQueuedResponse{RemovedText: "stored"}, nil
					},
				})

				conn := newAppWireTestConn(t, srv)
				appWireCall[appwire.TurnCancelQueuedResponse](t, conn, appwire.MethodTurnCancelQueued, appwire.TurnCancelQueuedParams{ClientMutationID: "test-mutation", ExpectedInstanceID: "th_1", ExpectedEntryID: "test-entry", Ref: "local:th_1", Index: 0})
				if called != 1 {
					t.Fatalf("closed projection dispatch: called=%d, want 1", called)
				}
			},
		},
		{
			name: "unavailable without func",
			run: func(t *testing.T) {
				srv := setup(t, true, "active")

				conn := newAppWireTestConn(t, srv)
				werr := appWireCallError(t, conn, appwire.MethodTurnCancelQueued, appwire.TurnCancelQueuedParams{ClientMutationID: "test-mutation", ExpectedInstanceID: "th_1", ExpectedEntryID: "test-entry", Ref: "local:th_1", Index: 0})
				if werr.Code != appwire.CodeUnavailable {
					t.Fatalf("error=%+v, want Unavailable", werr)
				}
			},
		},
		{
			name: "propagates session error",
			run: func(t *testing.T) {
				srv := setup(t, true, "active")
				srv.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
					Cancel: func(appwire.TurnCancelQueuedParams) (appwire.TurnCancelQueuedResponse, error) {
						return appwire.TurnCancelQueuedResponse{}, appwire.Conflict("cancel: queue index 3 out of range (depth 1)")
					},
				})

				conn := newAppWireTestConn(t, srv)
				werr := appWireCallError(t, conn, appwire.MethodTurnCancelQueued, appwire.TurnCancelQueuedParams{ClientMutationID: "test-mutation", ExpectedInstanceID: "th_1", ExpectedEntryID: "test-entry", Ref: "local:th_1", Index: 3})
				if werr.Code != appwire.CodeConflict {
					t.Fatalf("error=%+v, want Conflict", werr)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, tc.run)
	}
}
