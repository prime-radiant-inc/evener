package hub

import (
	"bytes"
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/rendezvous"
)

// stoppedSessionFixture is a saved session without a daemon and the daemon its
// resume starts. The daemon sends the session's frames to the connections that
// subscribed to it and to no other. subscribedReads counts the reads that asked
// it for a live subscription, which is what the daemon takes for a viewer.
type stoppedSessionFixture struct {
	cfg             hubcore.WebConfig
	sessionID       string
	ref             string
	daemon          *appserver.Server
	resumeCalls     *int
	subscribedReads *atomic.Int64
}

func newStoppedSessionFixture(t *testing.T) stoppedSessionFixture {
	t.Helper()
	fixture := stoppedSessionFixture{subscribedReads: &atomic.Int64{}}
	// The handlers below run only after the fixture has its session id.
	thread := func(ref string) appwire.Thread {
		return appwire.Thread{
			ID:        fixture.sessionID,
			SessionID: fixture.sessionID,
			Source:    "local",
			Evener: appwire.EvenerThread{
				Ref:        ref,
				InstanceID: fixture.sessionID,
				Capabilities: appwire.ThreadCapabilities{
					Send: true, Clear: true, Compact: true, Goal: true, SharedNotes: true, ChangeVisionModel: true,
				},
			},
		}
	}
	receipt := func(id string) appwire.MutationReceipt {
		return appwire.MutationReceipt{ClientMutationID: id, ThreadID: fixture.sessionID, InstanceID: fixture.sessionID, TurnID: "turn_1"}
	}
	fixture.cfg, fixture.sessionID, fixture.resumeCalls = parityResumeFixture(t, func(daemon *appserver.Server) {
		fixture.daemon = daemon
		router := daemon.Router()
		appserver.HandleTyped(router, appwire.MethodThreadRead, func(ctx context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			if params.Subscribe {
				fixture.subscribedReads.Add(1)
				if err := appserver.SubscribeWithAdmission(ctx, fixture.sessionID, false); err != nil {
					return appwire.ThreadReadResponse{}, err
				}
			}
			return appwire.ThreadReadResponse{Thread: thread(params.Ref)}, nil
		})
		appserver.HandleTyped(router, appwire.MethodTurnStart, func(_ context.Context, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
			return appwire.TurnStartResponse{Receipt: receipt(params.ClientMutationID)}, nil
		})
		appserver.HandleTyped(router, appwire.MethodTurnQueue, func(_ context.Context, params appwire.TurnQueueParams) (appwire.TurnQueueResponse, error) {
			return appwire.TurnQueueResponse{Receipt: receipt(params.ClientMutationID)}, nil
		})
		appserver.HandleTyped(router, appwire.MethodTurnSteer, func(_ context.Context, params appwire.TurnSteerParams) (appwire.TurnSteerResponse, error) {
			return appwire.TurnSteerResponse{Receipt: receipt(params.ClientMutationID)}, nil
		})
		appserver.HandleTyped(router, appwire.MethodGoalSet, func(context.Context, appwire.GoalSetParams) (appwire.GoalSetResponse, error) {
			return appwire.GoalSetResponse{Started: true}, nil
		})
		appserver.HandleTyped(router, appwire.MethodNotesHumanSet, func(_ context.Context, params appwire.NotesHumanSetParams) (appwire.NotesHumanSetResponse, error) {
			return appwire.NotesHumanSetResponse{Note: params.Note, Receipt: receipt(params.ClientMutationID)}, nil
		})
		appserver.HandleTyped(router, appwire.MethodUrlsRemove, func(context.Context, appwire.UrlsRemoveParams) (appwire.UrlsRemoveResponse, error) {
			return appwire.UrlsRemoveResponse{}, nil
		})
		appserver.HandleTyped(router, appwire.MethodThreadCompactStart, func(context.Context, appwire.ThreadCompactStartParams) (appwire.EmptyResponse, error) {
			return appwire.EmptyResponse{}, nil
		})
		appserver.HandleTyped(router, appwire.MethodThreadClear, func(_ context.Context, params appwire.ThreadClearParams) (appwire.ThreadClearResponse, error) {
			return appwire.ThreadClearResponse{Thread: thread(params.Ref), Ref: params.Ref, Receipt: receipt(params.ClientMutationID)}, nil
		})
		appserver.HandleTyped(router, appwire.MethodThreadVisionModelSet, func(context.Context, appwire.ThreadVisionModelSetParams) (appwire.EmptyResponse, error) {
			return appwire.EmptyResponse{}, nil
		})
	})
	fixture.ref = "local:" + fixture.sessionID
	return fixture
}

// requireFrame requires that a frame of the resumed session reaches the client
// behind changes.
func (f stoppedSessionFixture) requireFrame(t *testing.T, changes <-chan struct{}) {
	t.Helper()
	emit := time.NewTicker(20 * time.Millisecond)
	defer emit.Stop()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case <-changes:
			return
		case <-emit.C:
			f.daemon.Broadcast(f.sessionID, appwire.NotifyThreadReasoningEffortChanged, appwire.ThreadReasoningEffortChangedParams{
				ThreadID: f.sessionID, Ref: f.ref, ReasoningEffort: "high",
			})
		case <-deadline:
			t.Fatal("no frame of the resumed session reached the client that had it open")
		}
	}
}

// watchThread subscribes client to ref and answers every resync the way the
// apps do, with another subscribed read. The returned channel signals each
// reasoning-effort frame the client receives.
func watchThread(t *testing.T, client *appwire.Client, ref string) <-chan struct{} {
	t.Helper()
	read := func() error {
		_, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: ref, Subscribe: true})
		return err
	}
	if err := read(); err != nil {
		t.Fatalf("subscribe to the stopped session: %v", err)
	}
	changes := make(chan struct{}, 1)
	reads := make(chan struct{}, 1)
	go func() {
		defer close(reads)
		for notification := range client.Notifications() {
			switch notification.Method {
			case appwire.NotifyEvenerThreadResync:
				select {
				case reads <- struct{}{}:
				default:
				}
			case appwire.NotifyThreadReasoningEffortChanged:
				select {
				case changes <- struct{}{}:
				default:
				}
			}
		}
	}()
	go func() {
		for range reads {
			_ = read()
		}
	}()
	return changes
}

// nearHubOf starts a hub that reaches far over the attach bridge, as the host
// named "far".
func nearHubOf(t *testing.T, far *httptest.Server) *httptest.Server {
	t.Helper()
	bridge := dialProvisionBridge(t, far)
	near, web := newHubRPCTestServerWithWeb(t, hubcore.WebConfig{Past: hubcore.NewPastIndex("")})
	t.Cleanup(near.Close)
	web.sources.Add(appsource.NewRemoteHubSource("far", nil, func(context.Context, string) (*appwire.Client, error) {
		return bridge, nil
	}))
	return near
}

// TestResumeReachesClientsThatOpenedTheStoppedSession covers every way the hub
// resumes a session on somebody's behalf. A client that opened the session
// while it was stopped holds a subscription to saved history only, so it stays
// on that history for as long as nobody tells it a daemon is running. The
// client may be on this hub or on another one that reaches this hub as a host,
// and so may whoever resumes the session.
func TestResumeReachesClientsThatOpenedTheStoppedSession(t *testing.T) {
	text := []appwire.InputItem{{Type: "text", Text: "carry on"}}
	type actor func(ctx context.Context, fixture stoppedSessionFixture, web *WebServer, client *appwire.Client) error
	request := func(method string, params func(stoppedSessionFixture) any) actor {
		return func(ctx context.Context, fixture stoppedSessionFixture, _ *WebServer, client *appwire.Client) error {
			return client.Request(ctx, method, params(fixture), nil)
		}
	}
	for name, act := range map[string]actor{
		"queue": request(appwire.MethodTurnQueue, func(f stoppedSessionFixture) any {
			return appwire.TurnQueueParams{Ref: f.ref, ClientMutationID: "m1", ExpectedInstanceID: f.sessionID, Input: text}
		}),
		"steer": request(appwire.MethodTurnSteer, func(f stoppedSessionFixture) any {
			return appwire.TurnSteerParams{Ref: f.ref, ClientMutationID: "m1", ExpectedInstanceID: f.sessionID, Input: text}
		}),
		"start": request(appwire.MethodTurnStart, func(f stoppedSessionFixture) any {
			return appwire.TurnStartParams{Ref: f.ref, ClientMutationID: "m1", ExpectedInstanceID: f.sessionID, Input: text}
		}),
		"start that requires an idle session": request(appwire.MethodTurnStart, func(f stoppedSessionFixture) any {
			return appwire.TurnStartParams{Ref: f.ref, ClientMutationID: "m1", ExpectedInstanceID: f.sessionID, Input: text, RequireIdle: true}
		}),
		"goal": request(appwire.MethodGoalSet, func(f stoppedSessionFixture) any {
			return appwire.GoalSetParams{Ref: f.ref, Objective: "ship it"}
		}),
		"human note": request(appwire.MethodNotesHumanSet, func(f stoppedSessionFixture) any {
			return appwire.NotesHumanSetParams{Ref: f.ref, ClientMutationID: "m1", ExpectedInstanceID: f.sessionID, Note: "note"}
		}),
		"url removal": request(appwire.MethodUrlsRemove, func(f stoppedSessionFixture) any {
			return appwire.UrlsRemoveParams{Ref: f.ref, ClientMutationID: "m1", ExpectedInstanceID: f.sessionID, ID: "url_1"}
		}),
		"compact": request(appwire.MethodThreadCompactStart, func(f stoppedSessionFixture) any {
			return appwire.ThreadCompactStartParams{Ref: f.ref}
		}),
		"clear": request(appwire.MethodThreadClear, func(f stoppedSessionFixture) any {
			return appwire.ThreadClearParams{Ref: f.ref, ClientMutationID: "m1", ExpectedInstanceID: f.sessionID}
		}),
		"vision model": request(appwire.MethodThreadVisionModelSet, func(f stoppedSessionFixture) any {
			return appwire.ThreadVisionModelSetParams{Ref: f.ref, VisionModel: "openai/gpt-5"}
		}),
		"resume after a hub start": func(ctx context.Context, f stoppedSessionFixture, web *WebServer, _ *appwire.Client) error {
			_, err := hubThreadAutoResume(ctx, web.cfg, web.sources, appwire.ThreadResumeParams{Session: f.sessionID})
			return err
		},
		"start that a daemon refused on its way out": func(ctx context.Context, f stoppedSessionFixture, web *WebServer, _ *appwire.Client) error {
			return resumeAfterConfirmedRetirement(ctx, web.cfg, web.sources, appwire.TurnStartParams{ThreadID: f.sessionID, ClientMutationID: "m1"})
		},
	} {
		for place, at := range map[string]struct{ watchNear, actNear bool }{
			"on the session's hub":                      {},
			"watched from a near hub":                   {watchNear: true},
			"watched from a near hub and resumed by it": {watchNear: true, actNear: true},
		} {
			t.Run(name+" "+place, func(t *testing.T) {
				fixture := newStoppedSessionFixture(t)
				hub, web := newHubRPCTestServerWithWeb(t, fixture.cfg)
				t.Cleanup(hub.Close)
				watchHub, watchRef, actHub, acting := hub, fixture.ref, hub, fixture
				if at.watchNear {
					watchHub, watchRef = nearHubOf(t, hub), "far:"+fixture.sessionID
				}
				if at.actNear {
					actHub, acting.ref = watchHub, watchRef
				}
				changes := watchThread(t, dialHubRPCInitialized(t, watchHub), watchRef)

				if err := act(t.Context(), acting, web, dialHubRPCInitialized(t, actHub)); err != nil {
					t.Fatal(err)
				}
				if *fixture.resumeCalls != 1 {
					t.Fatalf("resume calls = %d, want 1", *fixture.resumeCalls)
				}
				fixture.requireFrame(t, changes)
			})
		}
	}
}

// TestResumeWhoseCallerLeftReachesOpenClients covers a caller that loses its
// connection while the daemon it asked for restores the session. The daemon
// comes up without it, and nobody else asked for it.
func TestResumeWhoseCallerLeftReachesOpenClients(t *testing.T) {
	fixture := newStoppedSessionFixture(t)
	spawner := fixture.cfg.Spawner.(*fakeRPCSpawner)
	comeUp := spawner.resume
	restoring, left := make(chan struct{}), make(chan hubcore.ResumeRequest)
	spawner.resume = func(ctx context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
		close(restoring)
		<-ctx.Done()
		req.PendingLaunch.HandOff()
		left <- req
		return rendezvous.Entry{}, errResumeStillStarting
	}
	hub := newHubRPCTestServer(t, fixture.cfg)
	t.Cleanup(hub.Close)
	changes := watchThread(t, dialHubRPCInitialized(t, hub), fixture.ref)

	caller := dialHubRPCInitialized(t, hub)
	go func() {
		_ = caller.Request(t.Context(), appwire.MethodTurnQueue, appwire.TurnQueueParams{
			Ref: fixture.ref, ClientMutationID: "m1", ExpectedInstanceID: fixture.sessionID,
			Input: []appwire.InputItem{{Type: "text", Text: "carry on"}},
		}, nil)
	}()
	<-restoring
	caller.Close()
	launch := <-left
	launch.PendingLaunch.Settle(comeUp(t.Context(), launch))

	fixture.requireFrame(t, changes)
}

// TestResumeOfAnUnwatchedSessionAddsNoViewer covers the other half: a daemon
// counts a live subscription as somebody who can answer an approval, so a
// resume nobody is watching must not create one.
func TestResumeOfAnUnwatchedSessionAddsNoViewer(t *testing.T) {
	fixture := newStoppedSessionFixture(t)
	hub := newHubRPCTestServer(t, fixture.cfg)
	t.Cleanup(hub.Close)
	client := dialHubRPCInitialized(t, hub)
	if err := client.Request(t.Context(), appwire.MethodTurnQueue, appwire.TurnQueueParams{
		Ref: fixture.ref, ClientMutationID: "m1", ExpectedInstanceID: fixture.sessionID,
		Input: []appwire.InputItem{{Type: "text", Text: "carry on"}},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if *fixture.resumeCalls != 1 {
		t.Fatalf("resume calls = %d, want 1", *fixture.resumeCalls)
	}
	if got := fixture.subscribedReads.Load(); got != 0 {
		t.Fatalf("subscribed reads of an unwatched session = %d, want 0", got)
	}
}

// TestSteerToAStoppedSessionReachesItOnce covers the message of somebody whose
// client still shows the session at work: the client steers, and the daemon it
// steers is gone. The words belong in the session either way, and the client's
// repeat of a request whose answer it lost must not add them again. The resumed
// session is idle, so it asks its daemon for a turn that takes the words, as it
// does for a later steer that finds it idle.
func TestSteerToAStoppedSessionReachesItOnce(t *testing.T) {
	t.Run("named by ref", func(t *testing.T) {
		steerStoppedSession(t, func(f *retirementResumeFixture, params *appwire.TurnSteerParams) { params.Ref = f.ref })
	})
	t.Run("named by thread", func(t *testing.T) {
		steerStoppedSession(t, func(f *retirementResumeFixture, params *appwire.TurnSteerParams) { params.ThreadID = f.sessionID })
	})
}

func steerStoppedSession(t *testing.T, name func(*retirementResumeFixture, *appwire.TurnSteerParams)) {
	t.Helper()
	stateDir := filepath.Join(t.TempDir(), "projects", "steered-0000000000")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	f := newRetirementResumeFixture(t, retirementResumeOptions{stateDir: stateDir})
	f.confirmExit(t)
	hub := newHubRPCTestServer(t, hubcore.WebConfig{
		RunDir: f.runDir, Roster: f.roster, Spawner: f.spawner, ResumeLocks: f.locks, StateDir: f.stateDir,
		Past: newRebuiltPastIndex(t, f.stateDir),
	})
	t.Cleanup(hub.Close)
	client := dialHubRPCInitialized(t, hub)
	steer := func(id, words string, want appwire.MutationDisposition) {
		t.Helper()
		params := appwire.TurnSteerParams{
			ClientMutationID: id, ExpectedInstanceID: f.sessionID,
			Input: []appwire.InputItem{{Type: "text", Text: words}},
		}
		name(f, &params)
		var response appwire.TurnSteerResponse
		if err := client.Request(t.Context(), appwire.MethodTurnSteer, params, &response); err != nil {
			t.Fatalf("steer %s: %v", id, err)
		}
		if response.Receipt.ClientMutationID != id || response.Receipt.Disposition != want {
			t.Fatalf("receipt = %+v, want %q for %q", response.Receipt, want, id)
		}
	}
	runPending := func() (turns int) {
		t.Helper()
		for {
			_, ran, err := f.sess.ProcessPendingUserInput(t.Context(), nil)
			if err != nil {
				t.Fatalf("run the steered session: %v", err)
			}
			if !ran {
				return turns
			}
			turns++
		}
	}

	steer("steer-after-exit", "STEERED-WORDS", appwire.MutationDispositionApplied)
	steer("steer-after-exit", "STEERED-WORDS", appwire.MutationDispositionReplayed)
	if got := f.launches.Load(); got != 1 {
		t.Fatalf("resumes = %d, want 1", got)
	}
	if got := runPending(); got != 1 {
		t.Fatalf("the steer ran %d turns, want 1", got)
	}

	// The daemon runs pending input when the session asks for it.
	asked := make(chan struct{}, 1)
	f.sess.SetPendingUserInputWakeFunc(func() {
		select {
		case asked <- struct{}{}:
		default:
		}
	})
	steer("steer-while-idle", "MORE-WORDS", appwire.MutationDispositionApplied)
	select {
	case <-asked:
	default:
		t.Fatal("an idle session accepted a steer and asked for no turn")
	}
	if got := runPending(); got != 1 {
		t.Fatalf("the steer to the idle session ran %d turns, want 1", got)
	}

	saved, err := os.ReadFile(schema.SessionTranscriptPath(f.stateDir, f.sessionID))
	if err != nil {
		t.Fatal(err)
	}
	for _, words := range []string{"STEERED-WORDS", "MORE-WORDS"} {
		if got := bytes.Count(saved, []byte(words)); got != 1 {
			t.Fatalf("the session records %s %d times, want once", words, got)
		}
	}
}
