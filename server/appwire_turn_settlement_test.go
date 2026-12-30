package server

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
)

// lastStatus is the newest thread/status/changed broadcast for threadID.
func lastStatus(t *testing.T, srv *Server, threadID string) string {
	t.Helper()
	statuses := statusNotifications(t, srv, threadID)
	if len(statuses) == 0 {
		t.Fatalf("no status broadcast for %s", threadID)
	}
	return statuses[len(statuses)-1].Status.Type
}

// TestServerAppWireAbandonedCarrierReplaysDeferredTerminal tables the
// abandoned-carrier replay for app-identity and status-only roots, in both
// idle and closed terminal states.
func TestServerAppWireAbandonedCarrierReplaysDeferredTerminal(t *testing.T) {
	statusOnlyWait := func(state string) func(*testing.T, *appwire.Client, string) {
		return func(t *testing.T, client *appwire.Client, threadID string) {
			deadline := time.After(time.Second)
			for {
				select {
				case notification := <-client.Notifications():
					if (state == "idle" && notification.Method != appwire.NotifyThreadStatusChanged) ||
						(state == "closed" && notification.Method != appwire.NotifyThreadClosed) {
						continue
					}
					if state == "idle" {
						var params appwire.ThreadStatusChangedParams
						if err := json.Unmarshal(notification.Params, &params); err != nil {
							t.Fatalf("decode status: %v", err)
						}
						if params.Status.Type != appwire.ThreadStatusIdle {
							continue
						}
					}
					read, err := client.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: "local:" + threadID})
					if err != nil {
						t.Fatalf("read after deferred %s status: %v", state, err)
					}
					if read.Thread.Status.Type != state {
						t.Fatalf("read status=%q, want %q", read.Thread.Status.Type, state)
					}
					return
				case <-deadline:
					t.Fatalf("status-only identity received no deferred %s notification", state)
				}
			}
		}
	}
	statusOnlyDefer := func(state string) func(*testing.T, *Server, string) {
		return func(_ *testing.T, srv *Server, threadID string) {
			srv.SetProcessingTurn("abandoned-turn")
			BridgeEvent(srv, events.SessionEvent{Kind: events.EventSessionEnd, SessionID: threadID, Data: events.SessionEndData{Reason: "abandoned", State: state}}, nil)
		}
	}
	cases := []struct {
		name          string
		threadID      string
		appIdentity   bool
		deferTerminal func(*testing.T, *Server, string)
		wait          func(*testing.T, *appwire.Client, string)
	}{
		{
			name:        "replays deferred idle status with app identity",
			threadID:    "th_abandoned_carrier",
			appIdentity: true,
			deferTerminal: func(_ *testing.T, srv *Server, threadID string) {
				srv.SetProcessingTurn("abandoned-turn")
				BridgeEvent(srv, events.SessionEvent{Kind: events.EventSessionEnd, SessionID: threadID, Data: events.SessionEndData{Reason: "turn_failed", State: "idle"}}, nil)
			},
			wait: func(t *testing.T, client *appwire.Client, threadID string) {
				deadline := time.After(time.Second)
				for {
					select {
					case notification := <-client.Notifications():
						if notification.Method != appwire.NotifyThreadStatusChanged {
							continue
						}
						var params appwire.ThreadStatusChangedParams
						if err := json.Unmarshal(notification.Params, &params); err != nil {
							t.Fatalf("decode status: %v", err)
						}
						if params.Status.Type == appwire.ThreadStatusIdle {
							read, err := client.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: "local:" + threadID})
							if err != nil {
								t.Fatalf("read after deferred terminal status: %v", err)
							}
							if read.Thread.Status.Type != appwire.ThreadStatusIdle || read.Thread.Evener.ActiveTurnID != "" {
								t.Fatalf("read after deferred terminal status=(status %q, active %q), want idle/empty", read.Thread.Status.Type, read.Thread.Evener.ActiveTurnID)
							}
							return
						}
					case <-deadline:
						t.Fatal("subscribed client received no idle terminal status after abandoned carrier")
					}
				}
			},
		},
		{
			name:        "replays deferred closed status with app identity",
			threadID:    "th_abandoned_closed",
			appIdentity: true,
			deferTerminal: func(_ *testing.T, srv *Server, threadID string) {
				srv.SetProcessingTurn("abandoned-closed-turn")
				// An interrupted SESSION_END defers here; an uninterrupted closed event closes the session in the same commit (sessionEventClosesSession).
				srv.RecordAppEvent(events.SessionEvent{Kind: events.EventSessionEnd, SessionID: threadID, Data: events.SessionEndData{Interrupted: true, State: "closed", Reason: "interrupted"}})
			},
			wait: func(t *testing.T, client *appwire.Client, threadID string) {
				deadline := time.After(time.Second)
				for {
					select {
					case notification := <-client.Notifications():
						if notification.Method != appwire.NotifyThreadClosed {
							continue
						}
						var params map[string]any
						if err := json.Unmarshal(notification.Params, &params); err != nil {
							t.Fatalf("decode closed params: %v", err)
						}
						if params["threadId"] != threadID {
							t.Fatalf("deferred closed threadId=%v, want %s", params["threadId"], threadID)
						}
						if params["reason"] != "interrupted" {
							t.Fatalf("deferred closed reason=%v, want interrupted", params["reason"])
						}
						read, err := client.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: "local:" + threadID})
						if err != nil {
							t.Fatalf("read after deferred closed status: %v", err)
						}
						if read.Thread.Status.Type != appwire.ThreadStatusClosed {
							t.Fatalf("read after deferred closed status=%q, want closed", read.Thread.Status.Type)
						}
						return
					case <-deadline:
						t.Fatal("subscribed client received no deferred thread/closed notification")
					}
				}
			},
		},
		{
			name:          "status-only identity replays deferred idle",
			threadID:      "status-only-abandoned",
			deferTerminal: statusOnlyDefer("idle"),
			wait:          statusOnlyWait("idle"),
		},
		{
			name:          "status-only identity replays deferred closed",
			threadID:      "status-only-abandoned",
			deferTerminal: statusOnlyDefer("closed"),
			wait:          statusOnlyWait("closed"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(ServerConfig{})
			if tc.appIdentity {
				setAppIdentity(t, srv, "local", tc.threadID)
			} else {
				seedStatus(srv, StatusInfo{SessionID: tc.threadID, State: "active"})
			}
			client := dialServerAppWire(t, srv)
			if _, err := client.ThreadRead(context.Background(), appwire.ThreadReadParams{Ref: "local:" + tc.threadID, Subscribe: true}); err != nil {
				t.Fatalf("subscribe: %v", err)
			}
			tc.deferTerminal(t, srv, tc.threadID)
			srv.SetProcessing(false)
			tc.wait(t, client, tc.threadID)
		})
	}
}

// TestServerAppWireFinishSettlesTheStoredRest tables the turn-settlement
// finish cases: the broadcast and read agree on the stored rest, the idle
// placeholder, or a spent active forecast.
func TestServerAppWireFinishSettlesTheStoredRest(t *testing.T) {
	priorCase := func(prior string) func(*testing.T, *Server, string) {
		return func(t *testing.T, srv *Server, threadID string) {
			srv.SetState(prior)
			srv.SetProcessing(true)
			srv.SetProcessingTurn("t1")
			srv.SetProcessing(false)
			if got := lastStatus(t, srv, threadID); got != appwire.ThreadStatusIdle {
				t.Fatalf("prior %s: finish broadcast %q, want the idle placeholder", prior, got)
			}
			if read := readThreadOverWire(t, srv, "local:"+threadID); read.Status.Type != appwire.ThreadStatusIdle {
				t.Fatalf("prior %s: read %q, want idle until the turn's end", prior, read.Status.Type)
			}
		}
	}
	cases := []struct {
		name     string
		threadID string
		run      func(*testing.T, *Server, string)
	}{
		{
			name:     "finish before a turn's end over awaiting publishes idle",
			threadID: "th_prior_" + appwire.ThreadStatusAwaiting,
			run:      priorCase(appwire.ThreadStatusAwaiting),
		},
		{
			name:     "finish before a turn's end over system error publishes idle",
			threadID: "th_prior_" + appwire.ThreadStatusSystemError,
			run:      priorCase(appwire.ThreadStatusSystemError),
		},
		{
			name:     "finish of a pass with no turn publishes the stored rest",
			threadID: "th_no_turn",
			run: func(t *testing.T, srv *Server, threadID string) {
				srv.SetState(appwire.ThreadStatusAwaiting)
				srv.SetProcessing(true)
				srv.SetProcessing(false)
				if got := lastStatus(t, srv, threadID); got != appwire.ThreadStatusAwaiting {
					t.Fatalf("finish broadcast %q, want awaiting", got)
				}
				if read := readThreadOverWire(t, srv, "local:"+threadID); read.Status.Type != appwire.ThreadStatusAwaiting {
					t.Fatalf("read %q, want awaiting", read.Status.Type)
				}
			},
		},
		{
			name:     "finish after an interrupted end publishes its state",
			threadID: "th_interrupted_rest",
			run: func(t *testing.T, srv *Server, threadID string) {
				srv.SetState(appwire.ThreadStatusIdle)
				srv.SetProcessing(true)
				srv.SetProcessingTurn("t1")
				BridgeEvent(srv, events.SessionEvent{Kind: events.EventExecutionStarted, SessionID: threadID, Data: events.ExecutionStartedData{TurnID: "t1"}}, nil)
				BridgeEvent(srv, events.SessionEvent{Kind: events.EventSessionEnd, SessionID: threadID, Data: events.SessionEndData{Reason: "interrupted", State: appwire.ThreadStatusSystemError, Interrupted: true}}, nil)
				srv.SetProcessing(false)
				if read := readThreadOverWire(t, srv, "local:"+threadID); read.Status.Type != appwire.ThreadStatusSystemError {
					t.Fatalf("read %q, want the interrupted end's systemError", read.Status.Type)
				}
				if got := lastStatus(t, srv, threadID); got != appwire.ThreadStatusSystemError {
					t.Fatalf("finish broadcast %q, want the interrupted end's systemError", got)
				}
			},
		},
		{
			name:     "finish resolves a spent active forecast",
			threadID: "th_interrupted",
			run: func(t *testing.T, srv *Server, threadID string) {
				srv.SetProcessing(true)
				srv.SetProcessingTurn("t1")
				BridgeEvent(srv, events.SessionEvent{Kind: events.EventExecutionStarted, SessionID: threadID, Data: events.ExecutionStartedData{TurnID: "t1"}}, nil)
				BridgeEvent(srv, events.SessionEvent{Kind: events.EventSessionEnd, SessionID: threadID, Data: events.SessionEndData{Reason: "interrupted", State: appwire.ThreadStatusActive, Interrupted: true}}, nil)
				srv.SetProcessing(false)
				read := readThreadOverWire(t, srv, "local:"+threadID)
				if read.Status.Type != appwire.ThreadStatusIdle {
					t.Fatalf("read %q, want the spent forecast read as idle", read.Status.Type)
				}
				if got := lastStatus(t, srv, threadID); got != appwire.ThreadStatusIdle {
					t.Fatalf("finish broadcast %q, want idle", got)
				}

				// A later pass that ran no turn (a notification wake the session filters
				// out) resolves a forecast its turn's end left stored.
				srv.SetState(appwire.ThreadStatusActive)
				srv.SetProcessing(true)
				srv.SetProcessing(false)
				if read := readThreadOverWire(t, srv, "local:"+threadID); read.Status.Type != appwire.ThreadStatusIdle {
					t.Fatalf("after a no-op pass, read %q, want idle", read.Status.Type)
				}
			},
		},
		{
			name:     "a new turn's end starts unstated",
			threadID: "th_two_turns",
			run: func(t *testing.T, srv *Server, threadID string) {
				srv.SetProcessing(true)
				srv.SetProcessingTurn("a")
				BridgeEvent(srv, events.SessionEvent{Kind: events.EventExecutionStarted, SessionID: threadID, Data: events.ExecutionStartedData{TurnID: "a"}}, nil)
				BridgeEvent(srv, events.SessionEvent{Kind: events.EventSessionEnd, SessionID: threadID, Data: events.SessionEndData{Reason: "interrupted", State: appwire.ThreadStatusSystemError, Interrupted: true}}, nil)
				srv.SetProcessingTurn("b")
				srv.SetProcessing(false)
				if got := lastStatus(t, srv, threadID); got != appwire.ThreadStatusIdle {
					t.Fatalf("finish broadcast %q, want the idle placeholder for turn b", got)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(ServerConfig{})
			setAppIdentity(t, srv, "local", tc.threadID)
			tc.run(t, srv, tc.threadID)
		})
	}
}

// TestServerAppWireFailedClaimEndsIdle tables the unclaimed stable turn and
// failed claim session-end cases.
func TestServerAppWireFailedClaimEndsIdle(t *testing.T) {
	cases := []struct {
		name     string
		threadID string
		end      func(*Server, string)
	}{
		{
			name:     "unclaimed stable turn recorded",
			threadID: "th_unclaimed",
			end: func(srv *Server, threadID string) {
				srv.RecordAppEvent(events.SessionEvent{Kind: events.EventSessionEnd, SessionID: threadID, Data: events.SessionEndData{Reason: "input_complete", State: "idle"}})
			},
		},
		{
			name:     "failed claim bridged",
			threadID: "th_failed_claim",
			end: func(srv *Server, threadID string) {
				BridgeEvent(srv, events.SessionEvent{Kind: events.EventSessionEnd, SessionID: threadID, Data: events.SessionEndData{State: "idle"}}, nil)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(ServerConfig{})
			setAppIdentity(t, srv, "local", tc.threadID)
			srv.SetProcessingTurn("turn_unclaimed")
			srv.SetProcessing(false)
			tc.end(srv, tc.threadID)
			read := srv.appThreadReadSnapshot(appwire.ThreadReadParams{Ref: "local:" + tc.threadID})
			if read.Thread.Evener.ActiveTurnID != "" || read.Thread.Status.Type != appwire.ThreadStatusIdle {
				t.Fatalf("read = (active %q, status %q), want idle after the failed claim", read.Thread.Evener.ActiveTurnID, read.Thread.Status.Type)
			}
		})
	}
}
