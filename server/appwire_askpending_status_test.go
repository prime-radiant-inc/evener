package server

import (
	"testing"

	"primeradiant.com/evener/agent/events"

	"primeradiant.com/evener/appwire"
)

func TestRunningStatusPublishesAcceptedReplyOnceOnItsOwnTurn(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "root")
	setEnvelope(srv, func(e *stubThreadEnvelopeSource) { e.awaitingAnswer = true })
	srv.SetProcessingTurn("answer")
	cursor := srv.appNotifier.CurrentSequence()
	src := envelopeSourceFor(srv)
	src.awaitingAnswer = false
	steered := threadEvent("root", events.SteeringInjectedData{Text: "reply"})
	BridgeEvent(srv, steered, nil)
	if got := statusNotificationsAfter(t, srv, cursor, "root"); len(got) != 0 {
		t.Fatalf("older input published over a pending execution: %+v", got)
	}
	BridgeEvent(srv, threadEvent("root", events.ExecutionStartedData{TurnID: "answer"}), nil)
	BridgeEvent(srv, steered, nil)
	BridgeEvent(srv, steered, nil)
	got := statusNotificationsAfter(t, srv, cursor, "root")
	if len(got) != 1 || got[0].ActiveTurnID != "answer" || got[0].AwaitingAnswer == nil || *got[0].AwaitingAnswer {
		t.Fatalf("wanted one current active reply, got %+v", got)
	}
}

// askPending is otherwise snapshot-only: the hub stamps it into thread
// snapshots and no notification carries a change, so every client keeps
// showing "question waiting" after the answer until its next read (#1613).
// Every clear of the pending set is a turn boundary — a resolving user turn or
// an interrupt — which is exactly when thread/status/changed is announced, so
// the flag rides that frame, like the failure count and the capability set
// beside it.
func TestStatusChangeCarriesAskPendingWhileAQuestionWaits(t *testing.T) {
	srv := NewServer(ServerConfig{})
	seedStatus(srv, StatusInfo{SessionID: "s1", State: "awaiting"})
	setEnvelope(srv, func(e *stubThreadEnvelopeSource) { e.askPending = true })

	stamped, ok := srv.stampAskPendingOnStatusChange(appwire.NotifyThreadStatusChanged,
		appwire.ThreadStatusChangedParams{ThreadID: "th_1"}).(appwire.ThreadStatusChangedParams)
	if !ok {
		t.Fatal("stamping a status change did not answer with status params")
	}
	if stamped.AskPending == nil || !*stamped.AskPending {
		t.Fatalf("askPending=%v, want the waiting question announced", stamped.AskPending)
	}
}

// The clear is the case the issue is about: the answer resolves the question,
// the pending set empties, and the status frame that goes with the resumed turn
// says so, so no client has to reread to stop saying "question waiting".
func TestStatusChangeCarriesAskPendingClearedByTheAnswer(t *testing.T) {
	srv := NewServer(ServerConfig{})
	seedStatus(srv, StatusInfo{SessionID: "s1", State: "awaiting"})
	setEnvelope(srv, func(e *stubThreadEnvelopeSource) { e.askPending = true })
	// The answer: the pending set empties and the turn resumes.
	setEnvelope(srv, func(e *stubThreadEnvelopeSource) { e.askPending = false })
	seedStatus(srv, StatusInfo{SessionID: "s1", State: "working"})

	stamped, ok := srv.stampAskPendingOnStatusChange(appwire.NotifyThreadStatusChanged,
		appwire.ThreadStatusChangedParams{ThreadID: "th_1"}).(appwire.ThreadStatusChangedParams)
	if !ok {
		t.Fatal("stamping a status change did not answer with status params")
	}
	if stamped.AskPending == nil {
		t.Fatal("askPending is absent, so a client cannot tell the question was answered")
	}
	if *stamped.AskPending {
		t.Fatal("askPending=true after the answer, want the clear announced")
	}
}

// Every other notification and every other params shape passes through, like
// the two stampers beside this one.
func TestStampAskPendingLeavesEverythingElseAlone(t *testing.T) {
	srv := NewServer(ServerConfig{})
	other := appwire.OverlayDeltaParams{ThreadID: "th_1"}
	if got := srv.stampAskPendingOnStatusChange("some.other.method", other); got != other {
		t.Fatal("a notification that is not a status change must pass through")
	}
	if got := srv.stampAskPendingOnStatusChange(appwire.NotifyThreadStatusChanged, "wrong type"); got != "wrong type" {
		t.Fatal("params that are not status params must pass through")
	}
}

// The stamper above is only reached if both notification egress loops call it
// (appwire_record_events.go), so this drives a real session event through
// the server and reads the frame it recorded — the shape
// appwire_failure_push_test.go and appwire_capabilities_push_test.go use for the
// two fields that ride this frame beside askPending. Dropping the call from
// either loop fails here.
func TestRecordedStatusFrameCarriesAskPending(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	setEnvelope(srv, func(e *stubThreadEnvelopeSource) { e.askPending = true })

	startExecution(srv, "th_1", "t_go")

	statuses := statusNotifications(t, srv, "th_1")
	if len(statuses) == 0 {
		t.Fatal("no thread/status/changed was recorded for the turn going active")
	}
	active := statuses[len(statuses)-1]
	if active.AskPending == nil {
		t.Fatal("the recorded status frame carries no askPending, so a client cannot learn the flag moved")
	}
	if !*active.AskPending {
		t.Fatal("the recorded status frame says no question is waiting, want the envelope's own value")
	}

	// And the clear: the answer empties the pending set, and the frame that goes
	// with the next transition says so.
	setEnvelope(srv, func(e *stubThreadEnvelopeSource) { e.askPending = false })
	srv.RecordAppEvent(events.SessionEvent{
		Kind:      events.EventSessionEnd,
		SessionID: "th_1",
		Data:      events.SessionEndData{Reason: "input_complete", State: "idle"},
	})

	statuses = statusNotifications(t, srv, "th_1")
	settled := statuses[len(statuses)-1]
	if settled.AskPending == nil || *settled.AskPending {
		t.Fatalf("recorded askPending=%v after the answer, want an explicit false", settled.AskPending)
	}
}

// awaitingAnswer is snapshot-only like askPending, and its clears are turn
// boundaries too, so the status frame carries it with an explicit value in
// both directions. A client that kept a "waiting for you" row must stop
// showing it when the human's reply resumes the session.
func TestStatusChangeCarriesAwaitingAnswerWhileTheAgentWaits(t *testing.T) {
	srv := NewServer(ServerConfig{})
	seedStatus(srv, StatusInfo{SessionID: "s1", State: "awaiting"})
	setEnvelope(srv, func(e *stubThreadEnvelopeSource) { e.awaitingAnswer = true })

	stamped, ok := srv.stampAwaitingAnswerOnStatusChange(appwire.NotifyThreadStatusChanged,
		appwire.ThreadStatusChangedParams{ThreadID: "th_1"}).(appwire.ThreadStatusChangedParams)
	if !ok {
		t.Fatal("stamping a status change did not answer with status params")
	}
	if stamped.AwaitingAnswer == nil || !*stamped.AwaitingAnswer {
		t.Fatalf("awaitingAnswer=%v, want the waiting agent announced", stamped.AwaitingAnswer)
	}
}

func TestStatusChangeCarriesAwaitingAnswerClearedByTheReply(t *testing.T) {
	srv := NewServer(ServerConfig{})
	seedStatus(srv, StatusInfo{SessionID: "s1", State: "awaiting"})
	setEnvelope(srv, func(e *stubThreadEnvelopeSource) { e.awaitingAnswer = true })
	setEnvelope(srv, func(e *stubThreadEnvelopeSource) { e.awaitingAnswer = false })
	seedStatus(srv, StatusInfo{SessionID: "s1", State: "working"})

	stamped, ok := srv.stampAwaitingAnswerOnStatusChange(appwire.NotifyThreadStatusChanged,
		appwire.ThreadStatusChangedParams{ThreadID: "th_1"}).(appwire.ThreadStatusChangedParams)
	if !ok {
		t.Fatal("stamping a status change did not answer with status params")
	}
	if stamped.AwaitingAnswer == nil {
		t.Fatal("awaitingAnswer is absent, so a client cannot tell the wait ended")
	}
	if *stamped.AwaitingAnswer {
		t.Fatal("awaitingAnswer=true after the reply, want the clear announced")
	}
}

func TestStampAwaitingAnswerLeavesEverythingElseAlone(t *testing.T) {
	srv := NewServer(ServerConfig{})
	other := appwire.OverlayDeltaParams{ThreadID: "th_1"}
	if got := srv.stampAwaitingAnswerOnStatusChange("some.other.method", other); got != other {
		t.Fatal("a notification that is not a status change must pass through")
	}
	if got := srv.stampAwaitingAnswerOnStatusChange(appwire.NotifyThreadStatusChanged, "wrong type"); got != "wrong type" {
		t.Fatal("params that are not status params must pass through")
	}
}

// Drive a real session event through the server so both the recorded frame and
// the thread snapshot read the same envelope value, and the clear reaches the
// frame that goes with the resumed turn.
func TestRecordedStatusFrameCarriesAwaitingAnswer(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	setEnvelope(srv, func(e *stubThreadEnvelopeSource) {
		e.awaitingAnswer = true
		e.awaitingAnswerTurnID = "t_paused"
	})

	startExecution(srv, "th_1", "t_go")

	statuses := statusNotifications(t, srv, "th_1")
	if len(statuses) == 0 {
		t.Fatal("no thread/status/changed was recorded for the turn going active")
	}
	active := statuses[len(statuses)-1]
	if active.AwaitingAnswer == nil || !*active.AwaitingAnswer {
		t.Fatalf("recorded awaitingAnswer=%v, want the envelope's own value", active.AwaitingAnswer)
	}
	evener := srv.appThread().Evener
	if !evener.AwaitingAnswer || evener.AwaitingAnswerTurnID != "t_paused" {
		t.Fatalf("thread snapshot = (awaitingAnswer=%v, turnID=%q), want (true, %q)", evener.AwaitingAnswer, evener.AwaitingAnswerTurnID, "t_paused")
	}

	setEnvelope(srv, func(e *stubThreadEnvelopeSource) {
		e.awaitingAnswer = false
		e.awaitingAnswerTurnID = "t_stale"
	})
	srv.RecordAppEvent(events.SessionEvent{
		Kind:      events.EventSessionEnd,
		SessionID: "th_1",
		Data:      events.SessionEndData{Reason: "input_complete", State: "idle"},
	})

	statuses = statusNotifications(t, srv, "th_1")
	settled := statuses[len(statuses)-1]
	if settled.AwaitingAnswer == nil || *settled.AwaitingAnswer {
		t.Fatalf("recorded awaitingAnswer=%v after the reply, want an explicit false", settled.AwaitingAnswer)
	}
	evener = srv.appThread().Evener
	if evener.AwaitingAnswer || evener.AwaitingAnswerTurnID != "" {
		t.Fatalf("thread snapshot after clear = (awaitingAnswer=%v, turnID=%q), want cleared", evener.AwaitingAnswer, evener.AwaitingAnswerTurnID)
	}
}

// TestStatusChangeCarriesAskState tables the asking flag's set and clear on
// thread/status/changed.
func TestStatusChangeCarriesAskPending(t *testing.T) {
	cases := []struct {
		name  string
		clear bool
		want  bool
	}{
		{name: "while a question waits", want: true},
		{name: "cleared by the answer", clear: true, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(ServerConfig{})
			seedStatus(srv, StatusInfo{SessionID: "s1", State: "awaiting"})
			setEnvelope(srv, func(e *stubThreadEnvelopeSource) { e.askPending = true })
			if tc.clear {
				setEnvelope(srv, func(e *stubThreadEnvelopeSource) { e.askPending = false })
				seedStatus(srv, StatusInfo{SessionID: "s1", State: "working"})
			}

			stamped, ok := srv.stampAskPendingOnStatusChange(appwire.NotifyThreadStatusChanged,
				appwire.ThreadStatusChangedParams{ThreadID: "th_1"}).(appwire.ThreadStatusChangedParams)
			if !ok {
				t.Fatal("stamping a status change did not answer with status params")
			}
			if stamped.AskPending == nil {
				t.Fatalf("askPending is absent, want %v", tc.want)
			}
			if *stamped.AskPending != tc.want {
				t.Fatalf("askPending=%v, want %v", *stamped.AskPending, tc.want)
			}
		})
	}
}

// TestStatusChangeCarriesAwaitingAnswer tables the waiting flag's set and
// clear on thread/status/changed.
func TestStatusChangeCarriesAwaitingAnswer(t *testing.T) {
	cases := []struct {
		name  string
		clear bool
		want  bool
	}{
		{name: "while the agent waits", want: true},
		{name: "cleared by the reply", clear: true, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(ServerConfig{})
			seedStatus(srv, StatusInfo{SessionID: "s1", State: "awaiting"})
			setEnvelope(srv, func(e *stubThreadEnvelopeSource) { e.awaitingAnswer = true })
			if tc.clear {
				setEnvelope(srv, func(e *stubThreadEnvelopeSource) { e.awaitingAnswer = false })
				seedStatus(srv, StatusInfo{SessionID: "s1", State: "working"})
			}

			stamped, ok := srv.stampAwaitingAnswerOnStatusChange(appwire.NotifyThreadStatusChanged,
				appwire.ThreadStatusChangedParams{ThreadID: "th_1"}).(appwire.ThreadStatusChangedParams)
			if !ok {
				t.Fatal("stamping a status change did not answer with status params")
			}
			if stamped.AwaitingAnswer == nil {
				t.Fatalf("awaitingAnswer is absent, want %v", tc.want)
			}
			if *stamped.AwaitingAnswer != tc.want {
				t.Fatalf("awaitingAnswer=%v, want %v", *stamped.AwaitingAnswer, tc.want)
			}
		})
	}
}

// TestStampAskStateLeavesEverythingElseAlone tables the two stampers' pass
// through of other notifications and other params shapes.
func TestStampAskStateLeavesEverythingElseAlone(t *testing.T) {
	cases := []struct {
		name  string
		stamp func(*Server, string, any) any
	}{
		{name: "askPending", stamp: func(s *Server, method string, params any) any {
			return s.stampAskPendingOnStatusChange(method, params)
		}},
		{name: "awaitingAnswer", stamp: func(s *Server, method string, params any) any {
			return s.stampAwaitingAnswerOnStatusChange(method, params)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(ServerConfig{})
			other := appwire.OverlayDeltaParams{ThreadID: "th_1"}
			if got := tc.stamp(srv, "some.other.method", other); got != other {
				t.Fatal("a notification that is not a status change must pass through")
			}
			if got := tc.stamp(srv, appwire.NotifyThreadStatusChanged, "wrong type"); got != "wrong type" {
				t.Fatal("params that are not status params must pass through")
			}
		})
	}
}

// TestRecordedStatusFrameCarriesAskState tables the recorded status frame for
// askPending and awaitingAnswer, including the awaiting thread snapshot.
func TestRecordedStatusFrameCarriesAskState(t *testing.T) {
	cases := []struct {
		name          string
		setActive     func(*stubThreadEnvelopeSource)
		setCleared    func(*stubThreadEnvelopeSource)
		field         func(appwire.ThreadStatusChangedParams) *bool
		checkSnapshot bool
	}{
		{
			name:       "askPending",
			setActive:  func(e *stubThreadEnvelopeSource) { e.askPending = true },
			setCleared: func(e *stubThreadEnvelopeSource) { e.askPending = false },
			field:      func(p appwire.ThreadStatusChangedParams) *bool { return p.AskPending },
		},
		{
			name: "awaitingAnswer",
			setActive: func(e *stubThreadEnvelopeSource) {
				e.awaitingAnswer = true
				e.awaitingAnswerTurnID = "t_paused"
			},
			setCleared: func(e *stubThreadEnvelopeSource) {
				e.awaitingAnswer = false
				e.awaitingAnswerTurnID = "t_stale"
			},
			field:         func(p appwire.ThreadStatusChangedParams) *bool { return p.AwaitingAnswer },
			checkSnapshot: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(ServerConfig{})
			setAppIdentity(t, srv, "local", "th_1")
			setEnvelope(srv, tc.setActive)

			startExecution(srv, "th_1", "t_go")

			statuses := statusNotifications(t, srv, "th_1")
			if len(statuses) == 0 {
				t.Fatal("no thread/status/changed was recorded for the turn going active")
			}
			active := statuses[len(statuses)-1]
			if got := tc.field(active); got == nil || !*got {
				t.Fatalf("recorded value=%v, want the envelope's own true", got)
			}
			if tc.checkSnapshot {
				evener := srv.appThread().Evener
				if !evener.AwaitingAnswer || evener.AwaitingAnswerTurnID != "t_paused" {
					t.Fatalf("thread snapshot = (awaitingAnswer=%v, turnID=%q), want (true, %q)", evener.AwaitingAnswer, evener.AwaitingAnswerTurnID, "t_paused")
				}
			}

			setEnvelope(srv, tc.setCleared)
			srv.RecordAppEvent(events.SessionEvent{
				Kind:      events.EventSessionEnd,
				SessionID: "th_1",
				Data:      events.SessionEndData{Reason: "input_complete", State: "idle"},
			})

			statuses = statusNotifications(t, srv, "th_1")
			settled := statuses[len(statuses)-1]
			if got := tc.field(settled); got == nil || *got {
				t.Fatalf("recorded value=%v after the answer, want an explicit false", got)
			}
			if tc.checkSnapshot {
				evener := srv.appThread().Evener
				if evener.AwaitingAnswer || evener.AwaitingAnswerTurnID != "" {
					t.Fatalf("thread snapshot after clear = (awaitingAnswer=%v, turnID=%q), want cleared", evener.AwaitingAnswer, evener.AwaitingAnswerTurnID)
				}
			}
		})
	}
}
