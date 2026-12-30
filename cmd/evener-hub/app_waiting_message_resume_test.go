package hub

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

// requireUnsentForRetry fails unless err tells the caller that mutationID was
// not accepted and may be offered again without anyone acting.
func requireUnsentForRetry(t *testing.T, err error, mutationID string) {
	t.Helper()
	wire, ok := errors.AsType[appwire.WireError](err)
	if !ok {
		t.Fatalf("error %T=%v, want a WireError", err, err)
	}
	data, ok := appwire.DecodedErrorData(wire.Data)
	if !ok || data.ClientMutationID != mutationID || data.MutationOutcome != appwire.MutationOutcomeNotAccepted ||
		data.RetryDisposition != appwire.RetryDispositionAutomatic || data.EvenerErrorInfo != appwire.ErrorSessionUnavailable {
		t.Fatalf("wire=%+v, want %s not accepted, to be retried automatically", wire, mutationID)
	}
}

// waitingMessageSends are the ways a client sends a message that a stopped
// session has to be resumed for.
var waitingMessageSends = []struct {
	name string
	send func(client *appwire.Client, ref, instanceID, mutationID string) error
}{
	{"send", func(client *appwire.Client, ref, instanceID, mutationID string) error {
		_, err := client.TurnStart(context.Background(), appwire.TurnStartParams{Ref: ref, ExpectedInstanceID: instanceID, ClientMutationID: mutationID, Input: []appwire.InputItem{{Type: "text", Text: "carry on"}}})
		return err
	}},
	{"queue", func(client *appwire.Client, ref, instanceID, mutationID string) error {
		return appwiretest.TurnQueue(context.Background(), client, appwire.TurnQueueParams{Ref: ref, ExpectedInstanceID: instanceID, ClientMutationID: mutationID, Input: []appwire.InputItem{{Type: "text", Text: "carry on"}}})
	}},
}

// stoppedSessionTaking is a stopped session whose daemon, once resumed, answers
// each message with take.
func stoppedSessionTaking(t *testing.T, take func(mutationID string) error) (cfg hubcore.WebConfig, sessionID string, resumeCalls *int) {
	t.Helper()
	answer := func(mutationID string) (appwire.MutationReceipt, error) {
		if err := take(mutationID); err != nil {
			return appwire.MutationReceipt{}, err
		}
		return appwire.MutationReceipt{ClientMutationID: mutationID, Disposition: appwire.MutationDispositionApplied, ThreadID: sessionID, InstanceID: sessionID}, nil
	}
	cfg, sessionID, resumeCalls = parityResumeFixture(t, func(daemon *appserver.Server) {
		appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
			return appwire.ThreadReadResponse{Thread: appwire.Thread{
				ID: sessionID, SessionID: sessionID, Source: "local",
				Evener: appwire.EvenerThread{Ref: params.Ref, InstanceID: sessionID, Capabilities: appwire.ThreadCapabilities{Send: true, Queue: true}},
			}}, nil
		})
		appserver.HandleTyped(daemon.Router(), appwire.MethodTurnStart, func(_ context.Context, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
			receipt, err := answer(params.ClientMutationID)
			return appwire.TurnStartResponse{Receipt: receipt}, err
		})
		appserver.HandleTyped(daemon.Router(), appwire.MethodTurnQueue, func(_ context.Context, params appwire.TurnQueueParams) (appwire.TurnQueueResponse, error) {
			receipt, err := answer(params.ClientMutationID)
			return appwire.TurnQueueResponse{Receipt: receipt}, err
		})
	})
	return cfg, sessionID, resumeCalls
}

// TestMessageOutlivesAFailedResume pins that a message for a stopped session is
// unsent, not of unknown outcome, while the session cannot be started, and that
// the same message is delivered once it can.
func TestMessageOutlivesAFailedResume(t *testing.T) {
	for _, tc := range waitingMessageSends {
		t.Run(tc.name, func(t *testing.T) {
			const mutationID = "waiting-message"
			var accepted []string
			cfg, sessionID, resumeCalls := stoppedSessionTaking(t, func(id string) error {
				accepted = append(accepted, id)
				return nil
			})
			working := cfg.Spawner
			cfg.Spawner = &fakeRPCSpawner{resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
				return rendezvous.Entry{}, errors.New("process exited before rendezvous")
			}}
			server, web := newHubRPCTestServerWithWeb(t, cfg)
			defer server.Close()
			client := dialHubRPCInitialized(t, server)
			ref := "local:" + sessionID

			requireUnsentForRetry(t, tc.send(client, ref, sessionID, mutationID), mutationID)
			if len(accepted) != 0 {
				t.Fatalf("a daemon accepted %v while none could start", accepted)
			}

			web.cfg.Spawner.(*fakeRPCSpawner).resume = working.(*fakeRPCSpawner).resume
			if err := client.Request(t.Context(), appwire.MethodThreadResume, appwire.ThreadResumeParams{Ref: ref}, &appwire.ThreadResumeResponse{}); err != nil {
				t.Fatalf("a person's resume waited for the pause: %v", err)
			}
			if err := web.cfg.ResumeLocks.PausedResume(sessionID); err != nil {
				t.Fatalf("the pause outlives a person's resume: %v", err)
			}
			if err := tc.send(client, ref, sessionID, mutationID); err != nil {
				t.Fatalf("the message was not delivered once the session could start: %v", err)
			}
			if *resumeCalls != 1 || len(accepted) != 1 || accepted[0] != mutationID {
				t.Fatalf("resumes=%d accepted=%v, want one resume and the message once", *resumeCalls, accepted)
			}
		})
	}
}

// TestMessageOnlyAPersonCanHelpIsBlocked pins that a message whose session no
// resume of the hub's own can start is reported as blocked, so that its client
// shows it instead of offering it for ever.
func TestMessageOnlyAPersonCanHelpIsBlocked(t *testing.T) {
	// movedTo is a stopped session that moved to another one, which stop then
	// ends with a recovery of its own.
	movedTo := func(stop func(t *testing.T, locks *hubcore.ResumeLocks, current string)) func(t *testing.T) (hubcore.WebConfig, string) {
		return func(t *testing.T) (hubcore.WebConfig, string) {
			cfg, sessionID, _ := stoppedSessionTaking(t, func(string) error { return nil })
			cfg.ResumeLocks = hubcore.NewResumeLocks()
			current := identifier.MustNewSessionID()
			recordResumeRedirect(t, cfg.ResumeLocks, sessionID, current)
			stop(t, cfg.ResumeLocks, current)
			return cfg, sessionID
		}
	}
	for _, session := range []struct {
		name  string
		setup func(t *testing.T) (cfg hubcore.WebConfig, sessionID string)
	}{
		{"an ACP session without its owner", func(t *testing.T) (hubcore.WebConfig, string) {
			cfg, sessionID, _ := savedACPThread(t)
			return cfg, sessionID
		}},
		{"a delegated ACP child", func(t *testing.T) (hubcore.WebConfig, string) {
			cfg, _, childID := savedACPChildResumeConfig(t)
			return cfg, childID
		}},
		{"its current session was stopped", movedTo(endRedirectTarget)},
		{"its current session was stopped for a newer one", movedTo(func(t *testing.T, locks *hubcore.ResumeLocks, current string) {
			newer := identifier.MustNewSessionID()
			group := []string{current, newer}
			finish := locks.BeginForceStop(group)
			if _, err := locks.PersistForceStop(group, newer, daemonprocess.Target{}); err != nil {
				t.Fatal(err)
			}
			finish.Finish(true)
		})},
	} {
		for _, tc := range waitingMessageSends {
			t.Run(session.name+"/"+tc.name, func(t *testing.T) {
				const mutationID = "waiting-message"
				cfg, sessionID := session.setup(t)
				cfg.Spawner = &fakeRPCSpawner{resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
					t.Error("the hub started a daemon")
					return rendezvous.Entry{}, errors.New("not to be started")
				}}
				server := newHubRPCTestServer(t, cfg)
				defer server.Close()
				client := dialHubRPCInitialized(t, server)

				err := tc.send(client, "local:"+sessionID, sessionID, mutationID)
				wire, ok := errors.AsType[appwire.WireError](err)
				if !ok {
					t.Fatalf("error %T=%v, want a WireError", err, err)
				}
				data, _ := appwire.DecodedErrorData(wire.Data)
				if data.ClientMutationID != mutationID || data.MutationOutcome != appwire.MutationOutcomeUnknown || data.RetryDisposition != appwire.RetryDispositionBlocked {
					t.Fatalf("wire=%+v, want %s blocked", wire, mutationID)
				}
			})
		}
	}
}

// TestOnlyADeliveryOrAPersonEndsTheResumePause pins that a daemon which started
// has proven nothing yet. One that is gone again before it takes the message
// counts as a failed resume, so a session that dies right after every start is
// not started for every offer.
func TestOnlyADeliveryOrAPersonEndsTheResumePause(t *testing.T) {
	for _, tc := range waitingMessageSends {
		t.Run(tc.name, func(t *testing.T) {
			const mutationID = "waiting-message"
			var asked atomic.Int32
			var working atomic.Bool
			cfg, sessionID, _ := stoppedSessionTaking(t, func(string) error {
				asked.Add(1)
				if working.Load() {
					return nil
				}
				return appwire.SessionUnavailable("session has exited")
			})
			server, web := newHubRPCTestServerWithWeb(t, cfg)
			defer server.Close()
			client := dialHubRPCInitialized(t, server)
			ref := "local:" + sessionID
			locks := web.cfg.ResumeLocks
			longPause := func() {
				for range 6 {
					locks.PauseResume(sessionID, errDaemonDiedAgain)
				}
			}

			if err := tc.send(client, ref, sessionID, mutationID); err == nil {
				t.Fatal("a message was delivered to a daemon that is gone")
			}
			// An offer the hub resumes the session for asks its daemon before
			// and after the resume.
			testwait.Until(t, "an offer to wait for the pause", func() bool {
				before := asked.Load()
				if err := tc.send(client, ref, sessionID, mutationID); err == nil {
					t.Fatal("a message was delivered to a daemon that is gone")
				}
				return asked.Load() == before+1
			})

			longPause()
			if _, err := hubThreadAutoResume(t.Context(), web.cfg, web.sources, appwire.ThreadResumeParams{Ref: ref}); err != nil {
				t.Fatalf("automatic resume: %v", err)
			}
			if locks.PausedResume(sessionID) == nil {
				t.Fatal("a daemon that merely started ended the pause")
			}
			if _, err := hubThreadResume(t.Context(), web.cfg, web.sources, appwire.ThreadResumeParams{Ref: ref}); err != nil {
				t.Fatalf("a person's resume: %v", err)
			}
			if err := locks.PausedResume(sessionID); err != nil {
				t.Fatalf("the pause outlives a person's resume: %v", err)
			}

			longPause()
			working.Store(true)
			if err := tc.send(client, ref, sessionID, mutationID); err != nil {
				t.Fatalf("a working daemon did not get the message: %v", err)
			}
			if err := locks.PausedResume(sessionID); err != nil {
				t.Fatalf("the pause outlives a delivery: %v", err)
			}
		})
	}
}

// TestWaitingMessageDoesNotStartADaemonForEveryOffer pins that messages offered
// again and again to a session that cannot start share one attempt until its
// pause is over, while an action a person asks for tries at once.
func TestWaitingMessageDoesNotStartADaemonForEveryOffer(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "projects", "project-past-0000000000")
	sessionID := buildRPCParentSessionWithWorkingDir(t, stateDir, t.TempDir())
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	ref := "local:" + sessionID
	synctest.Test(t, func(t *testing.T) {
		launches := 0
		cfg := hubcore.WebConfig{Past: past, ResumeLocks: hubcore.NewResumeLocks(), Spawner: &fakeRPCSpawner{
			resume: func(context.Context, hubcore.ResumeRequest) (rendezvous.Entry, error) {
				launches++
				return rendezvous.Entry{}, errors.New("process exited before rendezvous")
			},
		}}
		offer := func(mutationID string) error {
			_, err := withSessionResume(t.Context(), cfg, appsource.NewRegistry(), ref, mutationID, nil, func() (appwire.EmptyResponse, error) {
				return appwire.EmptyResponse{}, appwire.SessionUnavailable("session has exited")
			})
			return err
		}

		requireUnsentForRetry(t, offer("m1"), "m1")
		requireUnsentForRetry(t, offer("m1"), "m1")
		requireUnsentForRetry(t, offer("m2"), "m2")
		if launches != 1 {
			t.Fatalf("launches = %d after three offers in a row, want 1", launches)
		}
		if err := offer(""); err == nil || launches != 2 {
			t.Fatalf("launches = %d (err %v) after a person's action, want another attempt", launches, err)
		}
		time.Sleep(time.Minute)
		requireUnsentForRetry(t, offer("m1"), "m1")
		if launches != 3 {
			t.Fatalf("launches = %d after the pause, want 3", launches)
		}
	})
}

// TestMessagesOfferedDuringAFailingResumeShareIt pins that messages which come
// while a resume runs start no daemon of their own once it failed.
func TestMessagesOfferedDuringAFailingResumeShareIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := hubcore.WebConfig{ResumeLocks: hubcore.NewResumeLocks()}
		launches := 0
		errs := make(chan error)
		for range 3 {
			go func() {
				errs <- resumeForWaitingMessage(t.Context(), cfg, "local:session", "", func() error {
					launches++
					time.Sleep(time.Second)
					return errors.New("process exited before rendezvous")
				})
			}()
		}
		for range 3 {
			if err := <-errs; err == nil {
				t.Error("a message was told that its session resumed")
			}
		}
		if launches != 1 {
			t.Fatalf("launches = %d for three offers at once, want 1", launches)
		}
	})
}
