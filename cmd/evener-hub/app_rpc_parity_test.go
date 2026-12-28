package hub

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/rendezvous"
)

// parityResumeDaemon builds a fake daemon that answers ThreadRead with the
// given capabilities and registers the supplied mutation handler, plus a
// spawner whose Resume writes a rendezvous entry pointing at that daemon. It
// returns a WebConfig wired to a rebuilt past index for sessionID so
// hubKnowsRef(ref) is true and auto-resume is eligible. resumeCalls is
// incremented on every Resume.
func parityResumeFixture(t *testing.T, register func(daemon *appserver.Server)) (cfg hubcore.WebConfig, sessionID string, resumeCalls *int) {
	t.Helper()
	root := t.TempDir()
	workingDir := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-past-0000000000")
	sessionID = buildRPCParentSessionWithWorkingDir(t, stateDir, workingDir)
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))

	daemon := appserver.NewServer(appserver.ServerConfig{ServerName: "daemon", SourceID: "local"})
	register(daemon)
	daemonHTTP := httptest.NewServer(http.HandlerFunc(daemon.ServeWebSocket))
	t.Cleanup(daemonHTTP.Close)

	runDir := t.TempDir()
	calls := 0
	spawner := &fakeRPCSpawner{
		resume: func(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
			if req.SessionID != sessionID || req.StateDir != stateDir || req.WorkingDir != workingDir {
				t.Errorf("resume request=%+v", req)
				return rendezvous.Entry{}, errCallbackCheckFailed
			}
			calls++
			entry := rendezvous.Entry{
				PID:        106,
				Protocol:   appwire.ProtocolVersion,
				Endpoint:   "ws" + daemonHTTP.URL[len("http"):],
				SourceID:   "local",
				ThreadID:   sessionID,
				SessionID:  sessionID,
				WorkingDir: workingDir,
			}
			writeRendezvous(t, runDir, entry)
			return entry, nil
		},
	}
	// A daemon that answers a probe names its session. Without the name, a scan
	// that overlaps a resume holds the daemon's PID and leaves it no route.
	roster := hubcore.NewRoster(runDir, forceStopProberFunc(func(entry rendezvous.Entry) hubcore.ProbeResult {
		return hubcore.ProbeResult{OK: true, SessionID: entry.SessionID, Status: appwire.ThreadStatusIdle}
	}))
	cfg = hubcore.WebConfig{RunDir: runDir, Roster: roster, Spawner: spawner, Past: past}
	return cfg, sessionID, &calls
}

// handlePastThreadResume registers the resumed daemon's handler for a table
// row's mutation, checks the request reference, and records the value the row
// expects the daemon to receive.
func handlePastThreadResume[P, R any](t *testing.T, daemon *appserver.Server, method, ref string, refOf func(P) string, valueOf func(P) string, received *string, reply R) {
	t.Helper()
	appserver.HandleTyped(daemon.Router(), method, func(_ context.Context, params P) (R, error) {
		if got := refOf(params); got != ref {
			t.Errorf("%s ref=%q", method, got)
			var zero R
			return zero, errCallbackCheckFailed
		}
		*received = valueOf(params)
		return reply, nil
	})
}

// TestHubRPCMutationsResumePastThreadOnce proves the session mutations that
// share the managed resume path act on a cold local session by resuming it
// exactly once, forwarding the request to the resumed daemon, and returning
// the daemon's reply.
func TestHubRPCMutationsResumePastThreadOnce(t *testing.T) {
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	const ref = "local:" + sessionID
	cases := []struct {
		name         string
		capabilities appwire.ThreadCapabilities
		instanceID   string
		call         func(context.Context, *appwire.Client) (any, error)
		handle       func(*testing.T, *appserver.Server, *string)
		wantReply    any
		wantReceived string
	}{
		{
			// clear can act on a cold local session through the same managed
			// resume path as the other session actions.
			name:         "thread/clear resumes the past thread once and forwards the mutation id",
			capabilities: appwire.ThreadCapabilities{Clear: true},
			instanceID:   sessionID,
			call: func(ctx context.Context, client *appwire.Client) (any, error) {
				return client.ThreadClear(ctx, appwire.ThreadClearParams{Ref: ref, ClientMutationID: "clear-past", ExpectedInstanceID: sessionID})
			},
			handle: func(t *testing.T, daemon *appserver.Server, received *string) {
				handlePastThreadResume(t, daemon, appwire.MethodThreadClear, ref,
					func(params appwire.ThreadClearParams) string { return params.Ref },
					func(params appwire.ThreadClearParams) string { return params.ClientMutationID },
					received, appwire.ThreadClearResponse{Ref: ref})
			},
			wantReply:    appwire.ThreadClearResponse{Ref: ref},
			wantReceived: "clear-past",
		},
		{
			// Setting a goal on an exited session resumes the daemon and
			// retries. This was the live user-reachable bug: the capability was
			// advertised true on a past thread but no resume was wired, so the
			// UI offered /goal and it failed (kata qp94/xr4x).
			name:         "goal/set resumes the past thread once and forwards the objective",
			capabilities: appwire.ThreadCapabilities{Goal: true},
			call: func(ctx context.Context, client *appwire.Client) (any, error) {
				return client.GoalSet(ctx, appwire.GoalSetParams{Ref: ref, Objective: "ship it"})
			},
			handle: func(t *testing.T, daemon *appserver.Server, received *string) {
				handlePastThreadResume(t, daemon, appwire.MethodGoalSet, ref,
					func(params appwire.GoalSetParams) string { return params.Ref },
					func(params appwire.GoalSetParams) string { return params.Objective },
					received, appwire.GoalSetResponse{Started: true})
			},
			wantReply:    appwire.GoalSetResponse{Started: true},
			wantReceived: "ship it",
		},
		{
			// Setting a human note on an exited session resumes the daemon and
			// retries, mirroring the table's goal/set row (notes/human/set
			// shares the same withSessionResume path as goal/set).
			name:         "notes/human/set resumes the past thread once and forwards the note",
			capabilities: appwire.ThreadCapabilities{SharedNotes: true},
			call: func(ctx context.Context, client *appwire.Client) (any, error) {
				return client.NotesHumanSet(ctx, appwire.NotesHumanSetParams{Ref: ref, ClientMutationID: "note-past", ExpectedInstanceID: sessionID, Note: "whiteboard note"})
			},
			handle: func(t *testing.T, daemon *appserver.Server, received *string) {
				handlePastThreadResume(t, daemon, appwire.MethodNotesHumanSet, ref,
					func(params appwire.NotesHumanSetParams) string { return params.Ref },
					func(params appwire.NotesHumanSetParams) string { return params.Note },
					received, appwire.NotesHumanSetResponse{Note: "whiteboard note"})
			},
			wantReply:    appwire.NotesHumanSetResponse{Note: "whiteboard note"},
			wantReceived: "whiteboard note",
		},
		{
			// Removing a URL on an exited session resumes the daemon and
			// retries, mirroring the table's goal/set row (urls/remove shares
			// the same withSessionResume path as goal/set).
			name:         "urls/remove resumes the past thread once and forwards the removed id",
			capabilities: appwire.ThreadCapabilities{SharedNotes: true},
			call: func(ctx context.Context, client *appwire.Client) (any, error) {
				return client.UrlsRemove(ctx, appwire.UrlsRemoveParams{Ref: ref, ClientMutationID: "url-rm-past", ExpectedInstanceID: sessionID, ID: "u1"})
			},
			handle: func(t *testing.T, daemon *appserver.Server, received *string) {
				handlePastThreadResume(t, daemon, appwire.MethodUrlsRemove, ref,
					func(params appwire.UrlsRemoveParams) string { return params.Ref },
					func(params appwire.UrlsRemoveParams) string { return params.ID },
					received, appwire.UrlsRemoveResponse{})
			},
			wantReply:    appwire.UrlsRemoveResponse{},
			wantReceived: "u1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var received string
			cfg, _, resumeCalls := parityResumeFixture(t, func(daemon *appserver.Server) {
				appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
					return appwire.ThreadReadResponse{Thread: appwire.Thread{
						ID:        sessionID,
						SessionID: sessionID,
						Source:    "local",
						Evener: appwire.EvenerThread{
							Ref:          params.Ref,
							InstanceID:   tc.instanceID,
							Capabilities: tc.capabilities,
						},
					}}, nil
				})
				tc.handle(t, daemon, &received)
			})

			hub := newHubRPCTestServer(t, cfg)
			defer hub.Close()
			client := dialHubRPCInitialized(t, hub)
			reply, err := tc.call(context.Background(), client)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if !reflect.DeepEqual(reply, tc.wantReply) {
				t.Fatalf("%s reply=%+v, want %+v", tc.name, reply, tc.wantReply)
			}
			if *resumeCalls != 1 {
				t.Fatalf("%s resume calls=%d, want 1", tc.name, *resumeCalls)
			}
			if received != tc.wantReceived {
				t.Fatalf("%s daemon received %q, want %q", tc.name, received, tc.wantReceived)
			}
		})
	}
}

// TestHubRPCThreadClearResumesPastThread proves clear can act on a cold local
// session through the same managed resume path as the other session actions.
func TestHubRPCThreadClearResumesPastThread(t *testing.T) {
	var sessionID string
	clearCalled := false
	cfg, sid, resumeCalls := parityResumeFixture(t, func(daemon *appserver.Server) {
		appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			return appwire.ThreadReadResponse{Thread: appwire.Thread{
				ID:        sessionID,
				SessionID: sessionID,
				Source:    "local",
				Evener: appwire.EvenerThread{
					Ref:          params.Ref,
					InstanceID:   sessionID,
					Capabilities: appwire.ThreadCapabilities{Clear: true},
				},
			}}, nil
		})
		appserver.HandleTyped(daemon.Router(), appwire.MethodThreadClear, func(_ context.Context, params appwire.ThreadClearParams) (appwire.ThreadClearResponse, error) {
			if params.Ref != "local:"+sessionID {
				t.Errorf("clear ref=%q", params.Ref)
				return appwire.ThreadClearResponse{}, errCallbackCheckFailed
			}
			clearCalled = true
			return appwire.ThreadClearResponse{Ref: params.Ref}, nil
		})
	})
	sessionID = sid

	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	response, err := client.ThreadClear(context.Background(), appwire.ThreadClearParams{Ref: "local:" + sessionID, ClientMutationID: "clear-past", ExpectedInstanceID: sessionID})
	if err != nil {
		t.Fatalf("ThreadClear: %v", err)
	}
	if response.Ref != "local:"+sessionID {
		t.Fatalf("ThreadClear ref=%q, want local:%s", response.Ref, sessionID)
	}
	if *resumeCalls != 1 {
		t.Fatalf("resume calls=%d, want 1", *resumeCalls)
	}
	if !clearCalled {
		t.Fatal("clear was not routed to the resumed daemon")
	}
}

// TestHubRPCThreadNameSetEditsPastThreadWithoutResume proves renaming an ended
// local session updates its metadata without launching a daemon.
func TestHubRPCThreadNameSetEditsPastThreadWithoutResume(t *testing.T) {
	var sessionID string
	renamedTo := ""
	cfg, sid, resumeCalls := parityResumeFixture(t, func(daemon *appserver.Server) {
		appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			return appwire.ThreadReadResponse{Thread: appwire.Thread{
				ID:        sessionID,
				SessionID: sessionID,
				Source:    "local",
				Evener: appwire.EvenerThread{
					Ref:          params.Ref,
					Capabilities: appwire.ThreadCapabilities{Rename: true},
				},
			}}, nil
		})
		appserver.HandleTyped(daemon.Router(), appwire.MethodEvenerThreadNameSet, func(_ context.Context, params appwire.ThreadNameSetParams) (appwire.EmptyResponse, error) {
			if params.Ref != "local:"+sessionID {
				t.Errorf("rename ref=%q", params.Ref)
				return appwire.EmptyResponse{}, errCallbackCheckFailed
			}
			renamedTo = params.Name
			return appwire.EmptyResponse{}, nil
		})
	})
	sessionID = sid

	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	if err := client.ThreadNameSet(context.Background(), appwire.ThreadNameSetParams{Ref: "local:" + sessionID, Name: "renamed"}); err != nil {
		t.Fatalf("ThreadNameSet: %v", err)
	}
	if *resumeCalls != 0 {
		t.Fatalf("resume calls=%d, want 0", *resumeCalls)
	}
	if renamedTo != "" {
		t.Fatalf("daemon rename=%q, want no daemon call", renamedTo)
	}
	entry, ok := cfg.Past.Find(sessionID)
	if !ok {
		t.Fatalf("past session %q not found", sessionID)
	}
	meta, err := schema.LoadSessionMeta(entry.StateDir, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Name != "renamed" || meta.NameSource != "user" {
		t.Fatalf("renamed meta=%+v", meta)
	}
}

// TestHubRPCGoalSetResumesPastThread proves setting a goal on an exited
// session resumes the daemon and retries. This was the live user-reachable
// bug: the capability was advertised true on a past thread but no resume was
// wired, so the UI offered /goal and it failed (kata qp94/xr4x).
func TestHubRPCGoalSetResumesPastThread(t *testing.T) {
	var sessionID string
	goalObjective := ""
	cfg, sid, resumeCalls := parityResumeFixture(t, func(daemon *appserver.Server) {
		appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			return appwire.ThreadReadResponse{Thread: appwire.Thread{
				ID:        sessionID,
				SessionID: sessionID,
				Source:    "local",
				Evener: appwire.EvenerThread{
					Ref:          params.Ref,
					Capabilities: appwire.ThreadCapabilities{Goal: true},
				},
			}}, nil
		})
		appserver.HandleTyped(daemon.Router(), appwire.MethodGoalSet, func(_ context.Context, params appwire.GoalSetParams) (appwire.GoalSetResponse, error) {
			if params.Ref != "local:"+sessionID {
				t.Errorf("goal ref=%q", params.Ref)
				return appwire.GoalSetResponse{}, errCallbackCheckFailed
			}
			goalObjective = params.Objective
			return appwire.GoalSetResponse{Started: true}, nil
		})
	})
	sessionID = sid

	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	resp, err := client.GoalSet(context.Background(), appwire.GoalSetParams{Ref: "local:" + sessionID, Objective: "ship it"})
	if err != nil {
		t.Fatalf("GoalSet: %v", err)
	}
	if !resp.Started {
		t.Fatal("GoalSet response Started=false, want true")
	}
	if *resumeCalls != 1 {
		t.Fatalf("resume calls=%d, want 1", *resumeCalls)
	}
	if goalObjective != "ship it" {
		t.Fatalf("goalObjective=%q, want %q", goalObjective, "ship it")
	}
}

// TestHubRPCNotesHumanSetResumesPastThread proves setting a human note on an
// exited session resumes the daemon and retries, mirroring
// TestHubRPCGoalSetResumesPastThread (notes/human/set shares the same
// withSessionResume path as goal/set).
func TestHubRPCNotesHumanSetResumesPastThread(t *testing.T) {
	var sessionID string
	noteText := ""
	cfg, sid, resumeCalls := parityResumeFixture(t, func(daemon *appserver.Server) {
		appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			return appwire.ThreadReadResponse{Thread: appwire.Thread{
				ID:        sessionID,
				SessionID: sessionID,
				Source:    "local",
				Evener: appwire.EvenerThread{
					Ref:          params.Ref,
					Capabilities: appwire.ThreadCapabilities{SharedNotes: true},
				},
			}}, nil
		})
		appserver.HandleTyped(daemon.Router(), appwire.MethodNotesHumanSet, func(_ context.Context, params appwire.NotesHumanSetParams) (appwire.NotesHumanSetResponse, error) {
			if params.Ref != "local:"+sessionID {
				t.Errorf("notes ref=%q", params.Ref)
				return appwire.NotesHumanSetResponse{}, errCallbackCheckFailed
			}
			noteText = params.Note
			return appwire.NotesHumanSetResponse{Note: params.Note}, nil
		})
	})
	sessionID = sid

	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	resp, err := client.NotesHumanSet(context.Background(), appwire.NotesHumanSetParams{Ref: "local:" + sessionID, ClientMutationID: "note-past", ExpectedInstanceID: sessionID, Note: "whiteboard note"})
	if err != nil {
		t.Fatalf("NotesHumanSet: %v", err)
	}
	if resp.Note != "whiteboard note" {
		t.Fatalf("NotesHumanSet note=%q, want %q", resp.Note, "whiteboard note")
	}
	if *resumeCalls != 1 {
		t.Fatalf("resume calls=%d, want 1", *resumeCalls)
	}
	if noteText != "whiteboard note" {
		t.Fatalf("noteText=%q, want %q", noteText, "whiteboard note")
	}
}

// TestHubRPCUrlsRemoveResumesPastThread proves removing a URL on an exited
// session resumes the daemon and retries, mirroring
// TestHubRPCGoalSetResumesPastThread (urls/remove shares the same
// withSessionResume path as goal/set).
func TestHubRPCUrlsRemoveResumesPastThread(t *testing.T) {
	var sessionID string
	removedID := ""
	cfg, sid, resumeCalls := parityResumeFixture(t, func(daemon *appserver.Server) {
		appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			return appwire.ThreadReadResponse{Thread: appwire.Thread{
				ID:        sessionID,
				SessionID: sessionID,
				Source:    "local",
				Evener: appwire.EvenerThread{
					Ref:          params.Ref,
					Capabilities: appwire.ThreadCapabilities{SharedNotes: true},
				},
			}}, nil
		})
		appserver.HandleTyped(daemon.Router(), appwire.MethodUrlsRemove, func(_ context.Context, params appwire.UrlsRemoveParams) (appwire.UrlsRemoveResponse, error) {
			if params.Ref != "local:"+sessionID {
				t.Errorf("urls ref=%q", params.Ref)
				return appwire.UrlsRemoveResponse{}, errCallbackCheckFailed
			}
			removedID = params.ID
			return appwire.UrlsRemoveResponse{}, nil
		})
	})
	sessionID = sid

	hub := newHubRPCTestServer(t, cfg)
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	if _, err := client.UrlsRemove(context.Background(), appwire.UrlsRemoveParams{Ref: "local:" + sessionID, ClientMutationID: "url-rm-past", ExpectedInstanceID: sessionID, ID: "u1"}); err != nil {
		t.Fatalf("UrlsRemove: %v", err)
	}
	if *resumeCalls != 1 {
		t.Fatalf("resume calls=%d, want 1", *resumeCalls)
	}
	if removedID != "u1" {
		t.Fatalf("removedID=%q, want %q", removedID, "u1")
	}
}

// TestHubRPCThreadShutdownExitedSessionIsNoOpSuccess proves that shutting down
// an already-exited session succeeds as a no-op WITHOUT resuming it — we must
// never resurrect a daemon just to kill it (kata qp94 carve-out).
func TestHubRPCThreadShutdownExitedSessionIsNoOpSuccess(t *testing.T) {
	root := t.TempDir()
	workingDir := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-past-0000000000")
	sessionID := buildRPCParentSessionWithWorkingDir(t, stateDir, workingDir)
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	runDir := t.TempDir()
	resumeCalled := false
	spawner := &fakeRPCSpawner{
		resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
			resumeCalled = true
			return rendezvous.Entry{}, nil
		},
	}
	roster := hubcore.NewRoster(runDir, nil)
	hub := newHubRPCTestServer(t, hubcore.WebConfig{RunDir: runDir, Roster: roster, Spawner: spawner, Past: past})
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	if err := client.ThreadShutdown(context.Background(), appwire.ThreadShutdownParams{Ref: "local:" + sessionID}); err != nil {
		t.Fatalf("ThreadShutdown on exited session: %v, want no-op success", err)
	}
	if resumeCalled {
		t.Fatal("shutdown resurrected an exited session; must be a no-op")
	}
}

// TestHubRPCThreadForkExitedSessionSucceeds proves forking a local session
// that has no live daemon works without a resume: the local fork reads the
// parent's transcript from the state dir directly, so an exited session forks
// identically to a live one (kata qp94 fork parity).
func TestHubRPCThreadForkExitedSessionSucceeds(t *testing.T) {
	root := t.TempDir()
	workingDir := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-past-0000000000")
	sessionID := buildRPCParentSessionWithWorkingDir(t, stateDir, workingDir)
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	runDir := t.TempDir()
	resumeCalled := false
	spawner := &fakeRPCSpawner{
		resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
			resumeCalled = true
			return rendezvous.Entry{}, nil
		},
	}
	roster := hubcore.NewRoster(runDir, nil)
	hub := newHubRPCTestServer(t, hubcore.WebConfig{RunDir: runDir, Roster: roster, Spawner: spawner, Past: past})
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	resp, err := appwiretest.ThreadFork(context.Background(), client, appwire.ThreadForkParams{
		Ref:           "local:" + sessionID,
		SourceItemKey: "apptranscript-item-v2:t_1:0:0",
		EditedInput:   "edited",
	})
	if err != nil {
		t.Fatalf("ThreadFork on exited session: %v", err)
	}
	if resp.Thread.ID == "" || resp.Thread.ID == sessionID {
		t.Fatalf("fork child id=%q, want a fresh child id", resp.Thread.ID)
	}
	if resumeCalled {
		t.Fatal("local fork resurrected the parent daemon; it should read the state dir directly")
	}
}

// TestHubRPCTurnControlsDoNotResumeExitedSession locks in the qp94 exception
// classification: the controls that act on a turn already in flight
// (interrupt, drainAsSteer, promoteQueuedAsSteer, cancelQueued) gate on that
// turn, which a cold exited session cannot have. They must fail at the gate
// rather than resurrect the daemon — resuming to a fresh idle session would
// give the control nothing to act on.
//
// Queue and steer are deliberately NOT in this set: both carry the user's own
// words, and neither needs a turn to act on, because an idle daemon runs one
// for them. They have the same resume-and-retry contract as send; the positive
// half is TestHubRPCUserInputResumesExitedSession.
func TestHubRPCTurnControlsDoNotResumeExitedSession(t *testing.T) {
	sessionID := "02wMz5Txv1C3Hut0M8GCeB"
	ref := "local:" + sessionID
	ctx := context.Background()

	cases := []struct {
		name string
		call func(*appwire.Client) error
	}{
		{"interrupt", func(c *appwire.Client) error {
			return appwiretest.TurnInterrupt(ctx, c, appwire.TurnInterruptParams{ClientMutationID: "test-mutation", ExpectedInstanceID: sessionID, Ref: ref})
		}},
		{"drainAsSteer", func(c *appwire.Client) error {
			return appwiretest.TurnDrainAsSteer(ctx, c, appwire.TurnDrainAsSteerParams{ClientMutationID: "test-mutation", ExpectedInstanceID: sessionID, ExpectedQueueRevision: 0, Ref: ref, Input: []appwire.InputItem{{Type: "text", Text: "x"}}})
		}},
		{"promoteQueuedAsSteer", func(c *appwire.Client) error {
			return appwiretest.TurnPromoteQueuedAsSteer(ctx, c, appwire.TurnPromoteQueuedAsSteerParams{ClientMutationID: "test-mutation", ExpectedInstanceID: sessionID, ExpectedEntryID: "test-entry", Ref: ref, Index: 0})
		}},
		{"cancelQueued", func(c *appwire.Client) error {
			_, err := c.TurnCancelQueued(ctx, appwire.TurnCancelQueuedParams{ClientMutationID: "test-mutation", ExpectedInstanceID: sessionID, ExpectedEntryID: "test-entry", Ref: ref, Index: 0})
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, resumeCalled := newExitedSessionHub(t)
			if err := tc.call(client); err == nil {
				t.Fatalf("%s on exited session succeeded; want gate error", tc.name)
			}
			if *resumeCalled {
				t.Fatalf("%s resurrected an exited session; turn controls must stay live-only", tc.name)
			}
		})
	}
}

// newExitedSessionHub serves one local thread known only to the past index —
// no daemon behind it — and reports whether anything resumed it. It is the
// fixture for the turn controls' resume classification, both halves.
func newExitedSessionHub(t *testing.T) (*appwire.Client, *bool) {
	t.Helper()
	root := t.TempDir()
	workingDir := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-past-0000000000")
	buildRPCParentSessionWithWorkingDir(t, stateDir, workingDir)
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	runDir := t.TempDir()
	resumeCalled := false
	spawner := &fakeRPCSpawner{
		resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
			resumeCalled = true
			return rendezvous.Entry{}, nil
		},
	}
	roster := hubcore.NewRoster(runDir, nil)
	hub := newHubRPCTestServer(t, hubcore.WebConfig{RunDir: runDir, Roster: roster, Spawner: spawner, Past: past})
	t.Cleanup(hub.Close)
	client := dialHubRPCInitialized(t, hub)
	return client, &resumeCalled
}

// TestHubRPCUserInputResumesExitedSession is the positive half of the
// classification above: a queued or steered message is the user speaking, so
// either write against an exited session resumes the daemon the same way send
// does instead of being refused. The write itself is not asserted here (this
// fixture's spawner publishes no daemon, so there is nothing to write to); the
// delivery end to end is cmd/evener-hub/e2e_queue_prompt_exited_test.go and
// TestSteerToAStoppedSessionReachesItOnce.
func TestHubRPCUserInputResumesExitedSession(t *testing.T) {
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	input := []appwire.InputItem{{Type: "text", Text: "x"}}
	for name, send := range map[string]func(*appwire.Client) error{
		"queue": func(c *appwire.Client) error {
			return appwiretest.TurnQueue(context.Background(), c, appwire.TurnQueueParams{
				ClientMutationID: "test-mutation", ExpectedInstanceID: sessionID, Ref: "local:" + sessionID, Input: input,
			})
		},
		"steer": func(c *appwire.Client) error {
			return appwiretest.TurnSteer(context.Background(), c, appwire.TurnSteerParams{
				ClientMutationID: "test-mutation", ExpectedInstanceID: sessionID, Ref: "local:" + sessionID, Input: input,
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			client, resumeCalled := newExitedSessionHub(t)
			err := send(client)
			if err == nil {
				t.Fatal("the write succeeded with no daemon to take it")
			}
			if !*resumeCalled {
				t.Fatalf("the write did not resume the exited session: %v", err)
			}
		})
	}
}

// TestHubRPCConcurrentMutationsResumeExitedSessionOnce proves the RPC
// auto-resume path serializes concurrent resume attempts for one exited
// session behind the per-session lock, exactly as the REST send path does
// (kata sm1a). Two mutations racing on a cold session must resume the daemon
// once, not twice.
func TestHubRPCConcurrentMutationsResumeExitedSessionOnce(t *testing.T) {
	root := t.TempDir()
	workingDir := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-past-0000000000")
	sessionID := buildRPCParentSessionWithWorkingDir(t, stateDir, workingDir)
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))

	daemon := appserver.NewServer(appserver.ServerConfig{ServerName: "daemon", SourceID: "local"})
	appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		return appwire.ThreadReadResponse{Thread: appwire.Thread{
			ID: sessionID, SessionID: sessionID, Source: "local",
			Evener: appwire.EvenerThread{Ref: params.Ref, Capabilities: appwire.ThreadCapabilities{Compact: true}},
		}}, nil
	})
	appserver.HandleTyped(daemon.Router(), appwire.MethodThreadCompactStart, func(context.Context, appwire.ThreadCompactStartParams) (appwire.EmptyResponse, error) {
		return appwire.EmptyResponse{}, nil
	})
	daemonHTTP := httptest.NewServer(http.HandlerFunc(daemon.ServeWebSocket))
	defer daemonHTTP.Close()

	runDir := t.TempDir()
	roster := hubcore.NewRoster(runDir, fakeProber{sessionID: sessionID, status: appwire.ThreadStatusIdle})
	var resumeCalls atomic.Int32
	spawner := &fakeRPCSpawner{
		resume: func(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
			n := resumeCalls.Add(1)
			// Hold the resume in flight so a second concurrent caller is
			// guaranteed to be waiting on the per-session lock while this one
			// registers the daemon.
			time.Sleep(150 * time.Millisecond)
			entry := rendezvous.Entry{
				PID: 106 + int(n), Protocol: appwire.ProtocolVersion,
				Endpoint: "ws" + daemonHTTP.URL[len("http"):], SourceID: "local",
				ThreadID: sessionID, SessionID: sessionID, WorkingDir: workingDir,
			}
			// Write directly (not the writeRendezvous helper) so a losing
			// concurrent resume can't t.Fatalf from this goroutine. A unique PID
			// per call keeps two racing resumes from colliding on one file, so
			// the failure surfaces cleanly as a resume-count mismatch.
			if _, err := rendezvous.Write(runDir, entry); err != nil {
				return rendezvous.Entry{}, err
			}
			roster.Refresh()
			return entry, nil
		},
	}
	hub := newHubRPCTestServer(t, hubcore.WebConfig{RunDir: runDir, Roster: roster, Spawner: spawner, Past: past})
	defer hub.Close()

	clientA := dialHubRPC(t, hub)
	defer clientA.Close()
	clientB := dialHubRPC(t, hub)
	defer clientB.Close()
	for _, c := range []*appwire.Client{clientA, clientB} {
		mustInitializeHubClient(t, c)
	}

	var wg sync.WaitGroup
	wg.Add(2)
	errs := make([]error, 2)
	go func() {
		defer wg.Done()
		errs[0] = clientA.ThreadCompactStart(context.Background(), appwire.ThreadCompactStartParams{Ref: "local:" + sessionID})
	}()
	go func() {
		defer wg.Done()
		errs[1] = clientB.ThreadCompactStart(context.Background(), appwire.ThreadCompactStartParams{Ref: "local:" + sessionID})
	}()
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent mutation %d failed: %v", i, err)
		}
	}
	if got := resumeCalls.Load(); got != 1 {
		t.Fatalf("resume calls=%d, want 1 (concurrent resumes must serialize behind the per-session lock)", got)
	}
}

// TestSessionResumeRetryCorrelation pins what withSessionResume reports when
// the retry its own resume made possible fails. Every session mutation that
// shares withSessionResume (notes/human/set, urls/remove, clear, goal/set,
// turn/queue) must correlate that failure the same way turn/start's retry does.
//
// An uncorrelated failure names no clientMutationId, so the caller's mutation
// dispatcher cannot classify it; it is wrapped as a blocked unknown outcome so
// the input is retained. The original attempt reached the owning source by
// definition (that is what raised the session-unavailable failure), so a retry
// that fails source resolution proves nothing about what that earlier attempt
// did: it stays blocked-unknown too. Every outcome carries the caller's
// clientMutationId so the browser's outbox, the TUI's draft restore and every
// other surface can settle the record instead of leaving it submitting forever.
//
// The once closure is withSessionResume's own seam: it stands in for the
// relayWithResume shape, whose retry failure is whatever sourceForThread
// returned.
func TestSessionResumeRetryCorrelation(t *testing.T) {
	const mutationID = "mutation-session-resume-retry"

	cases := []struct {
		name            string
		firstErr        error
		retryErr        error
		wantOutcome     appwire.MutationOutcome
		wantDisposition appwire.RetryDisposition
	}{
		{
			name:            "uncorrelated retry failure is blocked-unknown",
			firstErr:        appwire.SessionUnavailable("session has exited"),
			retryErr:        appwire.InternalError("resumed session refused the retry without naming the mutation"),
			wantOutcome:     appwire.MutationOutcomeUnknown,
			wantDisposition: appwire.RetryDispositionBlocked,
		},
		{
			name:            "retry that fails source resolution is blocked-unknown",
			firstErr:        appwire.SessionUnavailable("session has exited"),
			retryErr:        errors.New("source registry unavailable"),
			wantOutcome:     appwire.MutationOutcomeUnknown,
			wantDisposition: appwire.RetryDispositionBlocked,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var sessionID string
			cfg, sid, resumeCalls := parityResumeFixture(t, func(daemon *appserver.Server) {
				appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
					return appwire.ThreadReadResponse{Thread: appwire.Thread{
						ID:        sessionID,
						SessionID: sessionID,
						Source:    "local",
						Evener:    appwire.EvenerThread{Ref: params.Ref},
					}}, nil
				})
			})
			sessionID = sid
			// The hub's own source registry is what withSessionResume's resume
			// reads the freshly-resumed thread back through.
			server, web := newHubRPCTestServerWithWeb(t, cfg)
			defer server.Close()
			ref := "local:" + sessionID

			attempts := 0
			_, err := withSessionResume(context.Background(), cfg, web.sources, ref, mutationID, nil, func() (appwire.EmptyResponse, error) {
				attempts++
				if attempts == 1 {
					return appwire.EmptyResponse{}, tc.firstErr
				}
				return appwire.EmptyResponse{}, tc.retryErr
			})
			if err == nil {
				t.Fatal("withSessionResume reported success although the retry failed")
			}
			if attempts != 2 {
				t.Fatalf("attempts=%d, want 2 (the original and the post-resume retry)", attempts)
			}
			if *resumeCalls != 1 {
				t.Fatalf("resume calls=%d, want 1", *resumeCalls)
			}

			var wire appwire.WireError
			if !errors.As(err, &wire) {
				t.Fatalf("withSessionResume error %T=%v, want a WireError", err, err)
			}
			data, ok := wire.Data.(appwire.ErrorData)
			if !ok {
				t.Fatalf("wire data %#v is not appwire.ErrorData", wire.Data)
			}
			if data.ClientMutationID != mutationID {
				t.Fatalf("the retry failure names clientMutationId %q, want %q: the caller cannot correlate it (wire=%+v)",
					data.ClientMutationID, mutationID, wire)
			}
			if data.MutationOutcome != tc.wantOutcome || data.RetryDisposition != tc.wantDisposition {
				t.Fatalf("mutationOutcome=%q retryDisposition=%q, want %q/%q (wire=%+v)",
					data.MutationOutcome, data.RetryDisposition, tc.wantOutcome, tc.wantDisposition, wire)
			}
		})
	}
}

// TestSessionResumeResumeDeletionFailureKeepsDeletionOutcome pins what
// withSessionResume reports when the auto-resume its own retry needed fails
// because the target was deleted.
//
// The target can be deleted between the first attempt's session-unavailable
// failure and the auto-resume that failure triggered; the resume then fails on
// the deletion fence with an error that names NO mutation (the hub's resume
// fences carry no caller id -- see resumeThreadLockedLaunch). That deletion is
// this caller's to reconcile, so it must come back keeping its own outcome
// (targetDeleted / none) and carrying the caller's own, verbatim id, rather than
// hidden behind the blocked-unknown envelope: the caller's mutation hit a
// deleted target, and its record is reconciled as orphaned instead of retained.
func TestSessionResumeResumeDeletionFailureKeepsDeletionOutcome(t *testing.T) {
	const verbatim = " mutation-padded "

	var sessionID string
	cfg, sid, resumeCalls := parityResumeFixture(t, func(daemon *appserver.Server) {
		appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			return appwire.ThreadReadResponse{Thread: appwire.Thread{
				ID:        sessionID,
				SessionID: sessionID,
				Source:    "local",
				Evener:    appwire.EvenerThread{Ref: params.Ref},
			}}, nil
		})
	})
	sessionID = sid
	server, web := newHubRPCTestServerWithWeb(t, cfg)
	defer server.Close()
	ref := "local:" + sessionID

	store, err := hubcore.NewDeletionStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// The store is wired empty: the first attempt's own deletion fence must pass so
	// the attempt runs. The target is deleted from inside that attempt -- after its
	// fence check and before the auto-resume it triggers reads it -- which is the
	// window the finding describes.
	cfg.DeletionStore = store

	attempts := 0
	_, err = withSessionResume(context.Background(), cfg, web.sources, ref, verbatim, nil, func() (appwire.EmptyResponse, error) {
		attempts++
		if _, err := store.Begin("project-fence-0123456789", []hubcore.DeletionTarget{{
			Ref:      ref,
			ThreadID: sessionID,
		}}); err != nil {
			t.Fatalf("record the deletion: %v", err)
		}
		// The first attempt finds the exited session and triggers the resume.
		return appwire.EmptyResponse{}, appwire.SessionUnavailable("session has exited")
	})
	if err == nil {
		t.Fatal("withSessionResume reported success although the resume failed")
	}
	if attempts != 1 {
		t.Fatalf("attempts=%d, want 1 (the retry must not run after a failed resume)", attempts)
	}
	if *resumeCalls != 0 {
		t.Fatalf("spawner resume calls=%d, want 0 (the deletion fence refuses before any launch)", *resumeCalls)
	}

	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("withSessionResume error %T=%v, want a WireError", err, err)
	}
	data, ok := wire.Data.(appwire.ErrorData)
	if !ok {
		t.Fatalf("wire data %#v is not appwire.ErrorData", wire.Data)
	}
	if data.MutationOutcome != appwire.MutationOutcomeTargetDeleted || data.RetryDisposition != appwire.RetryDispositionNone {
		t.Fatalf("outcome=%q retryDisposition=%q, want targetDeleted/none: a deleted target is reconcilable, not an unknown outcome (wire=%+v)",
			data.MutationOutcome, data.RetryDisposition, wire)
	}
	if data.ClientMutationID != verbatim {
		t.Fatalf("the deletion names clientMutationId %q, want the caller's verbatim %q: an unnamed deletion must be stamped, not left uncorrelated (wire=%+v)",
			data.ClientMutationID, verbatim, wire)
	}
}

// TestResumeSiblingAliasDeletionIsNotTheCallersToClaim pins the alias scope of
// that rule, in two halves that share one production resume.
//
// A resume fences the requested target and then every alias of its ownership
// group (resumeThreadLockedLaunch / deletionFenceErrorForGroup), and it reports
// the first alias it finds deleted, so a resume failure can name a SIBLING alias
// rather than the target this mutation addressed. First this test drives the real
// auto-resume with only the sibling deleted and asserts the refusal it produces
// names the sibling -- the evidence that the shape is reachable, not hypothetical.
// Then it feeds that real refusal to the mutation boundary
// (mutationResumeFailureError) and asserts the mutation keeps the blocked-unknown
// envelope: a sibling's deletion is not the caller's to reconcile, so the record
// is retained rather than settled as orphaned on a target that may still exist.
//
// The requested-target half of the contrast is covered end-to-end by
// TestSessionResumeResumeDeletionFailureKeepsDeletionOutcome.
func TestResumeSiblingAliasDeletionIsNotTheCallersToClaim(t *testing.T) {
	const verbatim = " mutation-padded "

	var sessionID string
	cfg, sid, _ := parityResumeFixture(t, func(daemon *appserver.Server) {
		appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			return appwire.ThreadReadResponse{Thread: appwire.Thread{
				ID:        sessionID,
				SessionID: sessionID,
				Source:    "local",
				Evener:    appwire.EvenerThread{Ref: params.Ref},
			}}, nil
		})
	})
	sessionID = sid
	ref := "local:" + sessionID
	sibling := identifier.MustNewSessionID()

	// One recovery group holds the requested session and a sibling alias of it, so
	// the resume's group fence covers both.
	cfg.ResumeLocks = hubcore.NewResumeLocks()
	if _, err := cfg.ResumeLocks.PersistForceStop([]string{sibling, sessionID}, sessionID, daemonprocess.Target{}); err != nil {
		t.Fatal(err)
	}

	server, web := newHubRPCTestServerWithWeb(t, cfg)
	defer server.Close()

	// Only the SIBLING alias is deleted; the requested target is not. The
	// requested target's own fence therefore passes and the group fence is what
	// fails the resume.
	store, err := hubcore.NewDeletionStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Begin("project-fence-0123456789", []hubcore.DeletionTarget{{
		Ref:      "local:" + sibling,
		ThreadID: sibling,
	}}); err != nil {
		t.Fatal(err)
	}
	cfg.DeletionStore = store

	// The production auto-resume, addressed to the requested target, fails on the
	// sibling alias's deletion.
	_, err = hubThreadAutoResume(context.Background(), cfg, web.sources, appwire.ThreadResumeParams{Ref: ref})
	if err == nil {
		t.Fatal("the auto-resume reported success although the sibling alias is deleted")
	}
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("auto-resume error %T=%v, want a WireError", err, err)
	}
	// The resume really failed on the SIBLING's deletion, not the requested
	// target's: the refusal names the sibling alias.
	if want := "target has been deleted: local:" + sibling; wire.Message != want {
		t.Fatalf("auto-resume refusal message = %q, want %q -- the resume's group fence must be the one that failed (wire=%+v)", wire.Message, want, wire)
	}

	// The mutation boundary must not claim that sibling deletion for the caller.
	got := mutationResumeFailureError(cfg, ref, "", verbatim, err)
	var gotWire appwire.WireError
	if !errors.As(got, &gotWire) {
		t.Fatalf("mutation failure %T=%v, want a WireError", got, got)
	}
	data, ok := gotWire.Data.(appwire.ErrorData)
	if !ok {
		t.Fatalf("wire data %#v is not appwire.ErrorData", gotWire.Data)
	}
	if data.MutationOutcome != appwire.MutationOutcomeUnknown || data.RetryDisposition != appwire.RetryDispositionBlocked {
		t.Fatalf("a sibling-alias deletion must not settle the caller's record as its own deleted target: outcome=%q retryDisposition=%q, want unknown/blocked (wire=%+v)",
			data.MutationOutcome, data.RetryDisposition, gotWire)
	}
	if data.ClientMutationID != verbatim {
		t.Fatalf("the blocked outcome names clientMutationId %q, want the caller's verbatim %q (wire=%+v)", data.ClientMutationID, verbatim, gotWire)
	}
}

// TestMutationResumeFailureErrorRecognizesResolvedOwnershipTarget pins that a
// deletion the resume reports for the caller's OWN resolved target is claimed for
// the caller, even though the caller addressed a stable alias whose own ref is not
// the deleted record -- while a SIBLING alias's deletion still is not claimed.
//
// A stable alias can resolve to a different current target (resumeOwnership walks
// the redirect chain a completed resume records), the resume fences that resolved
// ownership, and the resume discards the resolved target when it fails. Deciding
// by the alias alone would therefore throw away an outcome the hub already knew
// and report unknown/blocked instead.
func TestMutationResumeFailureErrorRecognizesResolvedOwnershipTarget(t *testing.T) {
	const verbatim = " mutation-padded "

	var sessionID string
	cfg, sid, _ := parityResumeFixture(t, func(daemon *appserver.Server) {
		appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			return appwire.ThreadReadResponse{Thread: appwire.Thread{
				ID:        sessionID,
				SessionID: sessionID,
				Source:    "local",
				Evener:    appwire.EvenerThread{Ref: params.Ref},
			}}, nil
		})
	})
	sessionID = sid
	// alias is the stable id the caller addresses, target is the current session it
	// resolves to, and sibling is a third alias of the same recovery group.
	alias := sessionID
	target := identifier.MustNewSessionID()
	sibling := identifier.MustNewSessionID()
	ref := "local:" + alias

	cfg.ResumeLocks = hubcore.NewResumeLocks()
	if _, err := cfg.ResumeLocks.PersistForceStop([]string{alias, target, sibling}, target, daemonprocess.Target{}); err != nil {
		t.Fatal(err)
	}

	server, web := newHubRPCTestServerWithWeb(t, cfg)
	defer server.Close()

	cases := []struct {
		name            string
		deleted         string
		wantOutcome     appwire.MutationOutcome
		wantDisposition appwire.RetryDisposition
	}{
		{
			name:            "a deletion of the target the alias resolves to is the caller's own",
			deleted:         target,
			wantOutcome:     appwire.MutationOutcomeTargetDeleted,
			wantDisposition: appwire.RetryDispositionNone,
		},
		{
			name:            "a sibling alias's deletion still is not the caller's own",
			deleted:         sibling,
			wantOutcome:     appwire.MutationOutcomeUnknown,
			wantDisposition: appwire.RetryDispositionBlocked,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, err := hubcore.NewDeletionStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.Begin("project-fence-0123456789", []hubcore.DeletionTarget{{
				Ref:      "local:" + tc.deleted,
				ThreadID: tc.deleted,
			}}); err != nil {
				t.Fatal(err)
			}
			cfg.DeletionStore = store

			// The production auto-resume, addressed to the ALIAS, fails on the
			// ownership group fence's report of the deleted alias.
			_, resumeErr := hubThreadAutoResume(context.Background(), cfg, web.sources, appwire.ThreadResumeParams{Ref: ref})
			if resumeErr == nil {
				t.Fatal("the auto-resume reported success although an alias of the ownership group is deleted")
			}
			var wire appwire.WireError
			if !errors.As(resumeErr, &wire) {
				t.Fatalf("auto-resume error %T=%v, want a WireError", resumeErr, resumeErr)
			}
			if want := "target has been deleted: local:" + tc.deleted; wire.Message != want {
				t.Fatalf("auto-resume refusal message = %q, want %q -- the group fence must be the one that failed (wire=%+v)", wire.Message, want, wire)
			}

			got := mutationResumeFailureError(cfg, ref, "", verbatim, resumeErr)
			var gotWire appwire.WireError
			if !errors.As(got, &gotWire) {
				t.Fatalf("mutation failure %T=%v, want a WireError", got, got)
			}
			data, ok := gotWire.Data.(appwire.ErrorData)
			if !ok {
				t.Fatalf("wire data %#v is not appwire.ErrorData", gotWire.Data)
			}
			if data.MutationOutcome != tc.wantOutcome || data.RetryDisposition != tc.wantDisposition {
				t.Fatalf("outcome=%q retryDisposition=%q, want %q/%q (wire=%+v)",
					data.MutationOutcome, data.RetryDisposition, tc.wantOutcome, tc.wantDisposition, gotWire)
			}
			if data.ClientMutationID != verbatim {
				t.Fatalf("the outcome names clientMutationId %q, want the caller's verbatim %q (wire=%+v)", data.ClientMutationID, verbatim, gotWire)
			}
		})
	}
}

// TestHubRPCResumeRetrySourceResolutionFailureIsNotAccepted pins that a retry
// which fails source resolution is NOT accepted as proof that the whole
// mutation was rejected, through the real RPC surface of each caller:
// thread/clear, the relayWithResume shapes and turn/queue.
//
// The first attempt reaches the exited session's source and fails there with
// SessionUnavailable, the hub resumes it, and the retry's sourceForThread then
// fails because the owning source is gone from the registry. Because the ORIGINAL
// attempt reached a source -- a source call that loses its response does not turn
// a possibly-applied mutation into a known rejection -- the whole operation is
// not proven pre-dispatch, so the caller must be told the outcome is UNKNOWN and
// blocked, carrying its own clientMutationId, rather than being told the
// mutation was rejected (not-accepted) or left submitting because the retry
// failure names nothing the dispatcher can correlate.
func TestHubRPCResumeRetrySourceResolutionFailureIsNotAccepted(t *testing.T) {
	cases := []struct {
		name     string
		dispatch func(t *testing.T, client *appwire.Client, ref, sessionID, mutationID string) error
	}{
		{
			name: "thread/clear via clearThreadWithResume",
			dispatch: func(t *testing.T, client *appwire.Client, ref, sessionID, mutationID string) error {
				t.Helper()
				_, err := client.ThreadClear(context.Background(), appwire.ThreadClearParams{
					Ref: ref, ClientMutationID: mutationID, ExpectedInstanceID: sessionID,
				})
				return err
			},
		},
		{
			name: "notes/human/set via relayWithResume",
			dispatch: func(t *testing.T, client *appwire.Client, ref, sessionID, mutationID string) error {
				t.Helper()
				_, err := client.NotesHumanSet(context.Background(), appwire.NotesHumanSetParams{
					Ref: ref, ClientMutationID: mutationID, ExpectedInstanceID: sessionID, Note: "whiteboard",
				})
				return err
			},
		},
		{
			name: "urls/remove via relayWithResume",
			dispatch: func(t *testing.T, client *appwire.Client, ref, sessionID, mutationID string) error {
				t.Helper()
				_, err := client.UrlsRemove(context.Background(), appwire.UrlsRemoveParams{
					Ref: ref, ClientMutationID: mutationID, ExpectedInstanceID: sessionID, ID: "u1",
				})
				return err
			},
		},
		{
			name: "turn/queue via withSessionResume",
			dispatch: func(t *testing.T, client *appwire.Client, ref, sessionID, mutationID string) error {
				t.Helper()
				return appwiretest.TurnQueue(context.Background(), client, appwire.TurnQueueParams{
					Ref: ref, ClientMutationID: mutationID, ExpectedInstanceID: sessionID,
					Input: []appwire.InputItem{{Type: "text", Text: "queue it"}},
				})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// hubSources is wired after the server exists; the daemon's thread
			// read runs later, during the resume, by which time it is set.
			var hubSources *appsource.Registry
			var sessionID string
			// resumeTimeReads counts the daemon's thread/read invocations and the
			// spawner resumes already recorded when each one ran. This fixture's
			// premise is that the owning source is removed by the RESUME's own read,
			// so the first attempt never reaches the daemon (it fails on the hub's
			// local source with a session-unavailable error, which is what makes the
			// resume fire at all, rather than a method-not-found from this daemon's
			// router -- which only registers thread/read).
			resumeTimeReads := 0
			resumesAtRead := -1
			var resumeCalls *int
			var cfg hubcore.WebConfig
			var sid string
			cfg, sid, resumeCalls = parityResumeFixture(t, func(daemon *appserver.Server) {
				appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
					// The resume's thread read is the last thing resume does.
					// Removing the owning source here makes the post-resume retry's
					// sourceForThread fail: the pre-dispatch failure under test.
					resumeTimeReads++
					resumesAtRead = *resumeCalls
					if hubSources != nil {
						hubSources.Remove("local")
					}
					return appwire.ThreadReadResponse{Thread: appwire.Thread{
						ID:        sessionID,
						SessionID: sessionID,
						Source:    "local",
						Evener: appwire.EvenerThread{
							Ref:          params.Ref,
							Capabilities: appwire.ThreadCapabilities{Clear: true, Goal: true, SharedNotes: true},
						},
					}}, nil
				})
			})
			sessionID = sid

			server, web := newHubRPCTestServerWithWeb(t, cfg)
			defer server.Close()
			hubSources = web.sources

			client := dialHubRPC(t, server)
			defer client.Close()
			mustInitializeHubClient(t, client)

			mutationID := "mutation-source-resolution-retry"
			ref := "local:" + sessionID
			err := tc.dispatch(t, client, ref, sessionID, mutationID)
			if err == nil {
				t.Fatal("the mutation reported success although the retry's source resolution failed")
			}
			if *resumeCalls != 1 {
				t.Fatalf("resume calls=%d, want 1", *resumeCalls)
			}
			// The premises the assertions rest on, pinned rather than assumed: the
			// daemon was read exactly once, and that read happened AFTER the resume
			// (so the source was removed at resume time, and the first attempt
			// failed against the hub's own local source -- a session-unavailable
			// failure, the only thing that triggers this resume).
			if resumeTimeReads != 1 {
				t.Fatalf("daemon thread/read calls=%d, want 1 (the resume's own read; the first attempt must not reach the daemon)", resumeTimeReads)
			}
			if resumesAtRead != 1 {
				t.Fatalf("the daemon's thread/read ran with %d spawner resumes recorded, want 1: the source must be removed by the RESUME's read, not the initial capability read", resumesAtRead)
			}

			var wire appwire.WireError
			if !errors.As(err, &wire) {
				t.Fatalf("error %T=%v, want a WireError", err, err)
			}
			data, ok := wire.Data.(map[string]any)
			if !ok {
				t.Fatalf("wire data %#v is not map[string]any", wire.Data)
			}
			if data["clientMutationId"] != mutationID ||
				data["mutationOutcome"] != string(appwire.MutationOutcomeUnknown) ||
				data["retryDisposition"] != string(appwire.RetryDispositionBlocked) {
				t.Fatalf("an original attempt that reached a source is not proven pre-dispatch, so a retry that failed source resolution must be blocked-unknown for %q: wire=%+v data=%#v",
					mutationID, wire, data)
			}
		})
	}
}
