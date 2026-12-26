package server

import (
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
)

// TestBridgeAppliesEventsToStatusAndNotifications covers every single-event
// bridge contract: notification forwarding, session-start status and provided
// state, turn counting, session end and interrupted session end, and ignoring
// events for a retired session identity.
func TestBridgeAppliesEventsToStatusAndNotifications(t *testing.T) {
	type bridgeCase struct {
		name   string
		setup  func(*testing.T, *Server)
		events []events.SessionEvent
		assert func(*testing.T, *Server)
	}
	for _, tc := range []bridgeCase{
		{
			name: "forwards notes update to notifications",
			events: []events.SessionEvent{{
				Kind:      events.EventNotesUpdated,
				SessionID: "s1",
				Data:      events.NotesUpdatedData{HumanNote: "hello"},
			}},
			assert: func(t *testing.T, srv *Server) {
				items := srv.AppNotificationsAfter(0, "s1")
				if len(items) == 0 {
					t.Fatal("expected at least one appwire notification")
				}
				last := items[len(items)-1]
				if last.Notification.Method != appwire.NotifyEvenerNotesUpdated {
					t.Fatalf("notification method: got %q, want %q", last.Notification.Method, appwire.NotifyEvenerNotesUpdated)
				}
			},
		},
		{
			name: "session start updates status",
			events: []events.SessionEvent{{
				Kind:      events.EventSessionStart,
				SessionID: "s1",
				Data: events.SessionStartData{
					Profile: "openai",
					Model:   "gpt-5",
				},
			}},
			assert: func(t *testing.T, srv *Server) {
				status := srv.GetStatus()
				if status.SessionID != "s1" {
					t.Errorf("session_id: got %q, want s1", status.SessionID)
				}
				if status.Model != "gpt-5" {
					t.Errorf("model: got %q, want gpt-5", status.Model)
				}
				if status.State != "idle" {
					t.Errorf("state: got %q, want idle", status.State)
				}
			},
		},
		{
			name: "session start uses provided state",
			events: []events.SessionEvent{{
				Kind:      events.EventSessionStart,
				SessionID: "s1",
				Data: events.SessionStartData{
					Profile:  "openai",
					Model:    "gpt-5",
					Restored: true,
					State:    "awaiting",
				},
			}},
			assert: func(t *testing.T, srv *Server) {
				if status := srv.GetStatus(); status.State != "awaiting" {
					t.Errorf("state: got %q, want awaiting", status.State)
				}
			},
		},
		{
			name: "assistant text end increments turns",
			events: []events.SessionEvent{
				{
					Kind:      events.EventAssistantTextEnd,
					SessionID: "s1",
					Data:      events.AssistantTextEndData{Text: "hi"},
				},
				{
					Kind:      events.EventAssistantTextEnd,
					SessionID: "s1",
					Data:      events.AssistantTextEndData{Text: "bye"},
				},
			},
			assert: func(t *testing.T, srv *Server) {
				if status := srv.GetStatus(); status.Turns != 2 {
					t.Errorf("turns: got %d, want 2", status.Turns)
				}
			},
		},
		{
			name: "session end closes",
			events: []events.SessionEvent{{
				Kind:      events.EventSessionEnd,
				SessionID: "s1",
				Data:      events.SessionEndData{Reason: "done"},
			}},
			assert: func(t *testing.T, srv *Server) {
				if status := srv.GetStatus(); status.State != "closed" {
					t.Errorf("state: got %q, want closed", status.State)
				}
				srv.mu.RLock()
				processing := srv.processing
				srv.mu.RUnlock()
				if processing {
					t.Error("processing: got true, want false")
				}
			},
		},
		{
			name: "session end uses provided state",
			events: []events.SessionEvent{{
				Kind:      events.EventSessionEnd,
				SessionID: "s1",
				Data:      events.SessionEndData{Reason: "input_complete", State: "idle"},
			}},
			assert: func(t *testing.T, srv *Server) {
				if status := srv.GetStatus(); status.State != "idle" {
					t.Errorf("state: got %q, want idle", status.State)
				}
			},
		},
		{
			// An interrupted end leaves processing set, since the cancelled
			// turn is still unwinding, but states the session's resting state.
			name: "interrupted session end keeps processing",
			setup: func(_ *testing.T, srv *Server) {
				srv.SetProcessing(true)
				srv.SetState("active")
			},
			events: []events.SessionEvent{{
				Kind:      events.EventSessionEnd,
				SessionID: "s1",
				Data:      events.SessionEndData{Reason: "interrupted", State: "idle", Interrupted: true},
			}},
			assert: func(t *testing.T, srv *Server) {
				if status := srv.GetStatus(); status.State != "idle" {
					t.Errorf("state: got %q, want the end's idle", status.State)
				}
				srv.mu.RLock()
				processing := srv.processing
				srv.mu.RUnlock()
				if !processing {
					t.Error("processing: got false, want true")
				}
			},
		},
		{
			name: "stale event after identity change is ignored",
			setup: func(t *testing.T, srv *Server) {
				setAppIdentity(t, srv, "local", "new-session")
				srv.UpdateSessionInfo("new-session", "gpt-5", "openai")
				srv.SetState("idle")
			},
			events: []events.SessionEvent{{
				Kind:      events.EventSessionEnd,
				SessionID: "old-session",
				Data:      events.SessionEndData{Reason: "clear", State: "closed"},
			}},
			assert: func(t *testing.T, srv *Server) {
				status := srv.GetStatus()
				if status.SessionID != "new-session" || status.State != "idle" {
					t.Fatalf("status after stale event=%+v, want new-session idle", status)
				}
				if items := srv.AppNotificationsAfter(0, "new-session"); len(items) != 0 {
					t.Fatalf("stale event was projected under new session: %+v", items)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(ServerConfig{AppReplaySize: 100})
			if tc.setup != nil {
				tc.setup(t, srv)
			}
			feedBridge(srv, tc.events...)
			tc.assert(t, srv)
		})
	}
}

// TestBridgeUpdatesSessionMetadataBeforeProjectionCommit pins the order the
// bridge announces an identity in: the status a SessionStart carries -- session
// id, model, profile and state -- must already be true by the time the
// projection commit publishes the notification that announces it. Otherwise a
// client that reduces thread/started and then reads thread/read can observe the
// two disagreeing, and on thread/clear the disagreement spans a whole session swap.
//
// beforeAppProjectionCommit runs on the bridge's own goroutine immediately
// before CommitProjection, so it samples exactly the window the notification is
// published in.
func TestBridgeUpdatesSessionMetadataBeforeProjectionCommit(t *testing.T) {
	srv := NewServer(ServerConfig{AppReplaySize: 100})
	var atCommit StatusInfo
	sampled := false
	srv.mu.Lock()
	srv.beforeAppProjectionCommit = func() {
		if sampled {
			return
		}
		sampled = true
		atCommit = srv.GetStatus()
	}
	srv.mu.Unlock()

	feedBridge(srv, events.SessionEvent{
		Kind:      events.EventSessionStart,
		SessionID: "s1",
		Data: events.SessionStartData{
			Profile: "openai",
			Model:   "gpt-5",
			State:   "awaiting",
		},
	})

	if !sampled {
		t.Fatal("projection commit never ran for the session start")
	}
	if atCommit.SessionID != "s1" || atCommit.Model != "gpt-5" || atCommit.Profile != "openai" || atCommit.State != "awaiting" {
		t.Fatalf(
			"status at projection commit = (session %q, model %q, profile %q, state %q); want (s1, gpt-5, openai, awaiting)",
			atCommit.SessionID, atCommit.Model, atCommit.Profile, atCommit.State,
		)
	}
}

// TestBridgeDropsStatusOfAnEventAdmittedBeforeIdentityReplacement covers the
// interleaving /clear opens and nothing else closes.
//
// The bridge tests acceptance without a lock and then applies the event's
// status. An identity replacement landing between the two would let a
// straggling SESSION_START from the thread/clear session just retired write that
// retired session's id, model, profile and state over the replacement's --
// permanently, since no later event re-derives them.
//
// The two calls here are literally the bridge's two steps, in order, with the
// replacement placed between them. No goroutines, so the interleaving under
// test is the one that runs, every time.
func TestBridgeDropsStatusOfAnEventAdmittedBeforeIdentityReplacement(t *testing.T) {
	srv := NewServer(ServerConfig{AppReplaySize: 100})
	setAppIdentity(t, srv, "local", "retired")
	retiredStart := events.SessionEvent{
		Kind:      events.EventSessionStart,
		SessionID: "retired",
		Data: events.SessionStartData{
			Profile: "retired-profile",
			Model:   "retired-model",
			State:   "awaiting",
		},
	}
	if !srv.acceptsSessionEvent(retiredStart.SessionID) {
		t.Fatal("the bridge would not have admitted the event this test is about")
	}

	setAppIdentity(t, srv, "local", "replacement")
	srv.UpdateSessionInfo("replacement", "replacement-model", "replacement-profile")
	srv.SetState("idle")

	srv.applySessionEventStatus(retiredStart)

	status := srv.GetStatus()
	if status.SessionID != "replacement" || status.Model != "replacement-model" ||
		status.Profile != "replacement-profile" || status.State != "idle" {
		t.Fatalf(
			"a retired session's admitted event rewrote the replacement's status: (session %q, model %q, profile %q, state %q)",
			status.SessionID, status.Model, status.Profile, status.State,
		)
	}
}

func TestBridgeWithObserver_InvokesObserverAndForwardsEvents(t *testing.T) {
	srv := NewServer(ServerConfig{AppReplaySize: 100})
	want := events.SessionEvent{
		Kind:      events.EventAssistantTextDelta,
		SessionID: "s1",
		Data:      events.AssistantTextDeltaData{Delta: "hello"},
	}
	var observed []events.SessionEvent
	BridgeEvent(srv, want, func(ev events.SessionEvent) {
		observed = append(observed, ev)
	})
	if len(observed) != 1 {
		t.Fatalf("observer saw %+v, want %+v", observed, want)
	}
	if got := observed[0]; got.Kind != want.Kind || got.SessionID != want.SessionID {
		t.Fatalf("observer saw %+v, want %+v", got, want)
	}
}

func TestBridge_RecordsAppWireNotifications(t *testing.T) {
	st := newServedTranscript(t, NewServer(ServerConfig{AppReplaySize: 100}), "th_1")
	srv := st.srv
	feedBridge(srv,
		threadEvent("th_1", events.RoundStartedData{RoundID: "r_1"}),
		threadEvent("th_1", events.AssistantTextDeltaData{Delta: "hi"}),
	)

	items := srv.AppNotificationsAfter(0, "th_1")
	if len(items) == 0 {
		t.Fatal("expected app-wire notifications")
	}
	found := false
	for _, item := range items {
		if item.Notification.Method == appwire.NotifyOverlayUpserted {
			found = true
		}
	}
	if !found {
		t.Fatalf("notifications=%+v, want the delta's overlay stream", items)
	}
}
