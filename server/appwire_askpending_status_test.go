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
