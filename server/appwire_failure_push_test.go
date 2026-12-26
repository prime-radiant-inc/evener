package server

import (
	"encoding/json"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
)

// statusNotifications pulls every thread/status/changed the server broadcast.
func statusNotifications(t *testing.T, srv *Server, threadID string) []appwire.ThreadStatusChangedParams {
	t.Helper()
	return statusNotificationsAfter(t, srv, 0, threadID)
}

// statusNotificationsAfter pulls the thread/status/changed frames recorded
// after cursor, decoded params only.
func statusNotificationsAfter(t *testing.T, srv *Server, cursor uint64, threadID string) []appwire.ThreadStatusChangedParams {
	t.Helper()
	var out []appwire.ThreadStatusChangedParams
	for _, n := range srv.AppNotificationsAfter(cursor, threadID) {
		if n.Notification.Method != appwire.NotifyThreadStatusChanged {
			continue
		}
		var params appwire.ThreadStatusChangedParams
		if err := json.Unmarshal(n.Notification.Params, &params); err != nil {
			t.Fatalf("decode thread/status/changed params: %v", err)
		}
		out = append(out, params)
	}
	return out
}

// A watching client holds the count as a snapshot until the next thread/read,
// so without a push a session that was clean when the client attached and
// failed later keeps saying nothing — the exact reader the count was built for
// (kata 12rq). Every status transition is a turn boundary, so the figure rides
// along there.
func TestStatusChangeCarriesTheRunningFailureCount(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	publishFailureCount(srv, 0)

	startExecution(srv, "th_1", "t_go")
	publishFailureCount(srv, 4)
	srv.RecordAppEvent(events.SessionEvent{Kind: events.EventSessionEnd, SessionID: "th_1", Data: events.SessionEndData{Reason: "input_complete", State: "idle"}})

	statuses := statusNotifications(t, srv, "th_1")
	if len(statuses) == 0 {
		t.Fatal("no thread/status/changed notifications recorded")
	}
	last := statuses[len(statuses)-1]
	if last.FailedToolCalls == nil {
		t.Fatal("last thread/status/changed carried no failure count, want the running figure")
	}
	if got := *last.FailedToolCalls; got != 4 {
		t.Fatalf("thread/status/changed FailedToolCalls = %d, want 4", got)
	}
}

func TestStatusChangeOmitsAnUnmeasuredFailureCount(t *testing.T) {
	// Unmeasured must not ride along as a zero: a client that took it would
	// then be showing a clean run it was never told about. Absence on this
	// notification means "no update" and leaves whatever the hydrate said.
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	setEnvelope(srv, func(e *stubThreadEnvelopeSource) { e.failedToolCalls = 0; e.failuresMeasured = false })

	startExecution(srv, "th_1", "t_go")

	for _, params := range statusNotifications(t, srv, "th_1") {
		if params.FailedToolCalls != nil {
			t.Fatalf("thread/status/changed carried %d for an unmeasured session, want absent", *params.FailedToolCalls)
		}
	}
}

func TestStatusChangeOmitsTheCountOnADaemonThatNeverWiredIt(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")

	startExecution(srv, "th_1", "t_go")

	for _, params := range statusNotifications(t, srv, "th_1") {
		if params.FailedToolCalls != nil {
			t.Fatalf("thread/status/changed carried %d with no callback wired, want absent", *params.FailedToolCalls)
		}
	}
}

// TestStatusChangeFailureCount tables the unmeasured and unwired cases: an
// unmeasured count stays off the status frame whether the source reports zero
// or a non-zero figure.
func TestStatusChangeFailureCount(t *testing.T) {
	cases := []struct {
		name     string
		install  bool
		count    int
		measured bool
	}{
		{name: "omits an unmeasured zero", install: true, count: 0, measured: false},
		{name: "omits an unmeasured non-zero count", install: true, count: 5, measured: false},
		{name: "omits the count on a daemon that never wired it"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(ServerConfig{})
			setAppIdentity(t, srv, "local", "th_1")
			if tc.install {
				setEnvelope(srv, func(e *stubThreadEnvelopeSource) {
					e.failedToolCalls = tc.count
					e.failuresMeasured = tc.measured
				})
			}

			startExecution(srv, "th_1", "t_go")

			for _, params := range statusNotifications(t, srv, "th_1") {
				if params.FailedToolCalls != nil {
					t.Fatalf("thread/status/changed carried %d for an unmeasured session, want absent", *params.FailedToolCalls)
				}
			}
		})
	}
}
