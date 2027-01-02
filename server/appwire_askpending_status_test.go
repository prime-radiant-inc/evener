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

// A status frame carries the pending question's observation identity from the
// same envelope sample as AskPending, matching the snapshot identity and
// surviving the active-to-settled transition while the question waits.
func TestRecordedStatusFrameCarriesPendingQuestionIdentity(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	question := &appwire.PendingQuestion{
		Question: "Which one?",
		Options:  []string{"A", "B"},
		Count:    2,
		TurnID:   "turn-ask",
		CallID:   "call-ask",
	}
	state := &appwire.PendingAskState{Version: 1, InstanceID: "th_1", Revision: 0}
	setEnvelope(srv, func(e *stubThreadEnvelopeSource) {
		e.askPending = true
		e.question = question
		e.pendingAsk = state
	})
	want := appwire.QuestionObservationEntryID(appwire.EvenerThread{PendingAsk: state})

	startExecution(srv, "th_1", "t_go")
	statuses := statusNotifications(t, srv, "th_1")
	active := statuses[len(statuses)-1]
	if active.AskPending == nil || !*active.AskPending || active.PendingQuestionID != want {
		t.Fatalf("active status askPending=%v pendingQuestionId=%q, want true %q", active.AskPending, active.PendingQuestionID, want)
	}
	if got := appwire.QuestionObservationEntryID(srv.appThread().Evener); got != active.PendingQuestionID {
		t.Fatalf("active snapshot question identity = %q, want stamped %q", got, active.PendingQuestionID)
	}

	srv.RecordAppEvent(events.SessionEvent{
		Kind:      events.EventSessionEnd,
		SessionID: "th_1",
		Data:      events.SessionEndData{Reason: "input_complete", State: appwire.ThreadStatusAwaiting},
	})
	statuses = statusNotifications(t, srv, "th_1")
	settled := statuses[len(statuses)-1]
	if settled.PendingQuestionID != want {
		t.Fatalf("settled status pendingQuestionId = %q, want the active question identity %q", settled.PendingQuestionID, want)
	}
	if got := appwire.QuestionObservationEntryID(srv.appThread().Evener); got != want {
		t.Fatalf("settled snapshot question identity = %q, want %q", got, want)
	}

	nextState := &appwire.PendingAskState{Version: 1, InstanceID: "th_1", Revision: 7}
	setEnvelope(srv, func(e *stubThreadEnvelopeSource) { e.pendingAsk = nextState })
	startExecution(srv, "th_1", "t_next")
	statuses = statusNotifications(t, srv, "th_1")
	changed := statuses[len(statuses)-1]
	wantNext := appwire.QuestionObservationEntryID(appwire.EvenerThread{PendingAsk: nextState})
	if wantNext == want || changed.PendingQuestionID != wantNext {
		t.Fatalf("changed status pendingQuestionId = %q, want %q (prior %q)", changed.PendingQuestionID, wantNext, want)
	}
	if got := appwire.QuestionObservationEntryID(srv.appThread().Evener); got != wantNext {
		t.Fatalf("changed snapshot question identity = %q, want %q", got, wantNext)
	}

	// Clearing the question advances the pending-ask revision and drops both
	// the pending flag and the status question identity.
	clearedState := &appwire.PendingAskState{Version: 1, InstanceID: "th_1", Revision: 8}
	setEnvelope(srv, func(e *stubThreadEnvelopeSource) {
		e.askPending = false
		e.question = nil
		e.pendingAsk = clearedState
	})
	srv.RecordAppEvent(events.SessionEvent{
		Kind:      events.EventSessionEnd,
		SessionID: "th_1",
		Data:      events.SessionEndData{Reason: "input_complete", State: appwire.ThreadStatusIdle},
	})
	statuses = statusNotifications(t, srv, "th_1")
	cleared := statuses[len(statuses)-1]
	if cleared.AskPending == nil || *cleared.AskPending || cleared.PendingQuestionID != "" {
		t.Fatalf("cleared status askPending=%v pendingQuestionId=%q, want false and empty", cleared.AskPending, cleared.PendingQuestionID)
	}
}

// A source that reports no pending-ask state carries no question identity even
// while its separate pending question makes AskPending true.
func TestRecordedStatusFrameOmitsPendingQuestionIdentityWithoutState(t *testing.T) {
	srv := NewServer(ServerConfig{})
	setAppIdentity(t, srv, "local", "th_1")
	setEnvelope(srv, func(e *stubThreadEnvelopeSource) {
		e.askPending = true
		e.question = &appwire.PendingQuestion{Question: "No state?", Count: 1}
		e.pendingAsk = nil
	})
	srv.RecordAppEvent(events.SessionEvent{
		Kind:      events.EventSessionEnd,
		SessionID: "th_1",
		Data:      events.SessionEndData{Reason: "input_complete", State: appwire.ThreadStatusAwaiting},
	})
	statuses := statusNotifications(t, srv, "th_1")
	stateless := statuses[len(statuses)-1]
	if stateless.AskPending == nil || !*stateless.AskPending || stateless.PendingQuestionID != "" {
		t.Fatalf("state-less status askPending=%v pendingQuestionId=%q, want true and empty", stateless.AskPending, stateless.PendingQuestionID)
	}
}
