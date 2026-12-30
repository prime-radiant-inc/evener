package server

import (
	"encoding/json"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
)

// TestAppThreadFailureCount tables the count's measured and unmeasured cases:
// a measured count reaches thread/read, while an unmeasured figure stays
// absent.
func TestAppThreadFailureCount(t *testing.T) {
	cases := []struct {
		name       string
		install    bool
		count      int
		measured   bool
		wantCount  int
		wantAbsent bool
	}{
		{name: "carries the live count", install: true, count: 6, measured: true, wantCount: 6},
		{name: "carries a measured zero", install: true, count: 0, measured: true, wantCount: 0},
		{name: "omits an unmeasured zero", install: true, count: 0, measured: false, wantAbsent: true},
		{name: "omits the count on a daemon that never wired it", wantAbsent: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(ServerConfig{})
			seedStatus(srv, StatusInfo{SessionID: "s1", State: "active"})
			if tc.install {
				setEnvelope(srv, func(e *stubThreadEnvelopeSource) {
					e.failedToolCalls = tc.count
					e.failuresMeasured = tc.measured
				})
			}

			thread := srv.appThread()
			if tc.wantAbsent {
				if thread.Evener.FailedToolCalls != nil {
					t.Fatalf("appThread().Evener.FailedToolCalls = %d, want absent", *thread.Evener.FailedToolCalls)
				}
				return
			}
			if thread.Evener.FailedToolCalls == nil {
				t.Fatalf("appThread().Evener.FailedToolCalls = nil, want %d", tc.wantCount)
			}
			if got := *thread.Evener.FailedToolCalls; got != tc.wantCount {
				t.Fatalf("appThread().Evener.FailedToolCalls = %d, want %d", got, tc.wantCount)
			}
		})
	}
}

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
	srv := newIdentifiedTestServer(t, "local", "th_1")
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

func runUnmeasuredExecutions(t *testing.T, check func(*testing.T, *Server)) {
	t.Helper()
	cases := []struct {
		name    string
		install bool
	}{
		{name: "omits an unmeasured zero", install: true},
		{name: "omits the count on a daemon that never wired it"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newIdentifiedTestServer(t, "local", "th_1")
			if tc.install {
				setEnvelope(srv, func(e *stubThreadEnvelopeSource) {
					e.failedToolCalls = 0
					e.failuresMeasured = false
				})
			}

			startExecution(srv, "th_1", "t_go")
			check(t, srv)
		})
	}
}

// TestStatusChangeFailureCount tables the unmeasured and unwired cases: an
// unmeasured count stays off the status frame.
func TestStatusChangeFailureCount(t *testing.T) {
	runUnmeasuredExecutions(t, func(t *testing.T, srv *Server) {
		for _, params := range statusNotifications(t, srv, "th_1") {
			if params.FailedToolCalls != nil {
				t.Fatalf("thread/status/changed carried %d for an unmeasured session, want absent", *params.FailedToolCalls)
			}
		}
	})
}

// A long execution accumulates failures a watching client cannot see until the
// execution ends -- kata 895d's live measurement: a single turn with 3 shell
// failures spanned ~26s wall-clock. So while an execution is published, a
// change in the running failure count is pushed at once as the execution's own
// thread/status/changed{active}, which carries the count; an unchanged count
// pushes nothing, so a turn with no failures adds no notifications (the volume
// objection the kata itself raised).
func TestRunningExecutionPushesTheFailureCountWhenItChanges(t *testing.T) {
	srv := newIdentifiedTestServer(t, "local", "th_1")
	publishFailureCount(srv, 0)
	startExecution(srv, "th_1", "t_go")
	toolEnded := func() {
		srv.RecordAppEvent(threadEvent("th_1", events.ToolCallEndData{ToolName: "shell", CallID: "call"}))
	}

	toolEnded() // unchanged since the execution's own status
	publishFailureCount(srv, 1)
	toolEnded()
	toolEnded() // unchanged since the last push

	statuses := statusNotifications(t, srv, "th_1")
	if len(statuses) != 2 {
		t.Fatalf("statuses = %+v, want the execution's active status and one push for the moved count", statuses)
	}
	if first := statuses[0]; first.FailedToolCalls == nil || *first.FailedToolCalls != 0 {
		t.Fatalf("execution status FailedToolCalls = %v, want a measured 0", first.FailedToolCalls)
	}
	pushed := statuses[1]
	if pushed.Status.Type != appwire.ThreadStatusActive || pushed.ActiveTurnID != "t_go" {
		t.Fatalf("pushed status = %+v, want active naming the running t_go", pushed)
	}
	if pushed.FailedToolCalls == nil || *pushed.FailedToolCalls != 1 {
		t.Fatalf("pushed FailedToolCalls = %v, want 1 (the count just moved)", pushed.FailedToolCalls)
	}
}

// With no execution published the count waits for the next status transition,
// as it always has.
func TestAnIdleThreadDoesNotPushTheFailureCount(t *testing.T) {
	srv := newIdentifiedTestServer(t, "local", "th_1")
	publishFailureCount(srv, 2)
	srv.RecordAppEvent(threadEvent("th_1", events.ToolCallEndData{ToolName: "shell", CallID: "call"}))
	if statuses := statusNotifications(t, srv, "th_1"); len(statuses) != 0 {
		t.Fatalf("idle thread pushed %+v, want nothing", statuses)
	}
}

// A new identity starts with no memory of the previous session's last pushed
// count: its own figure is compared with what its own statuses carried.
func TestTheLastPushedFailureCountResetsOnNewIdentity(t *testing.T) {
	srv := newIdentifiedTestServer(t, "local", "th_1")
	publishFailureCount(srv, 3)
	startExecution(srv, "th_1", "t_one")

	setAppIdentity(t, srv, "local", "th_2")
	srv.mu.RLock()
	remembered := srv.appPushedFailedToolCalls
	srv.mu.RUnlock()
	if remembered != nil {
		t.Fatalf("the replaced session's pushed count %d survived the identity change", *remembered)
	}
	publishFailureCount(srv, 3)
	startExecution(srv, "th_2", "t_two")
	srv.RecordAppEvent(threadEvent("th_2", events.ToolCallEndData{ToolName: "shell", CallID: "call"}))
	publishFailureCount(srv, 4)
	srv.RecordAppEvent(threadEvent("th_2", events.ToolCallEndData{ToolName: "shell", CallID: "call"}))

	statuses := statusNotifications(t, srv, "th_2")
	if len(statuses) != 2 {
		t.Fatalf("th_2 statuses = %+v, want its execution's status and one push", statuses)
	}
	if statuses[0].FailedToolCalls == nil || *statuses[0].FailedToolCalls != 3 {
		t.Fatalf("th_2's execution status FailedToolCalls = %v, want its own 3", statuses[0].FailedToolCalls)
	}
	if statuses[1].FailedToolCalls == nil || *statuses[1].FailedToolCalls != 4 {
		t.Fatalf("th_2's push FailedToolCalls = %v, want 4", statuses[1].FailedToolCalls)
	}
}

// TestRunningExecutionFailureCountOmitted tables the unmeasured and unwired
// cases: a running execution's status carries no unmeasured count.
func TestRunningExecutionFailureCountOmitted(t *testing.T) {
	runUnmeasuredExecutions(t, func(t *testing.T, srv *Server) {
		srv.RecordAppEvent(threadEvent("th_1", events.ToolCallEndData{ToolName: "shell", CallID: "call"}))

		statuses := statusNotifications(t, srv, "th_1")
		if len(statuses) != 1 {
			t.Fatalf("statuses = %+v, want only the execution's own", statuses)
		}
		if statuses[0].FailedToolCalls != nil {
			t.Fatalf("status carried %d for an unmeasured session, want absent", *statuses[0].FailedToolCalls)
		}
	})
}
