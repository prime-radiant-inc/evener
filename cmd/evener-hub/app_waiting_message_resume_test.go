package hub

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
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

// TestMessageOutlivesAFailedResume pins that a message for a stopped session is
// unsent, not of unknown outcome, while the session cannot be started, and that
// the same message is delivered once it can.
func TestMessageOutlivesAFailedResume(t *testing.T) {
	input := []appwire.InputItem{{Type: "text", Text: "carry on"}}
	cases := []struct {
		name string
		send func(client *appwire.Client, ref, instanceID, mutationID string) error
	}{
		{"send", func(client *appwire.Client, ref, instanceID, mutationID string) error {
			_, err := client.TurnStart(context.Background(), appwire.TurnStartParams{Ref: ref, ExpectedInstanceID: instanceID, ClientMutationID: mutationID, Input: input})
			return err
		}},
		{"queue", func(client *appwire.Client, ref, instanceID, mutationID string) error {
			return appwiretest.TurnQueue(context.Background(), client, appwire.TurnQueueParams{Ref: ref, ExpectedInstanceID: instanceID, ClientMutationID: mutationID, Input: input})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const mutationID = "waiting-message"
			var sessionID string
			var accepted []string
			receipt := func(id string) appwire.MutationReceipt {
				accepted = append(accepted, id)
				return appwire.MutationReceipt{ClientMutationID: id, Disposition: appwire.MutationDispositionApplied, ThreadID: sessionID, InstanceID: sessionID}
			}
			cfg, sid, resumeCalls := parityResumeFixture(t, func(daemon *appserver.Server) {
				appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(_ context.Context, params appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
					return appwire.ThreadReadResponse{Thread: appwire.Thread{
						ID: sessionID, SessionID: sessionID, Source: "local",
						Evener: appwire.EvenerThread{Ref: params.Ref, InstanceID: sessionID, Capabilities: appwire.ThreadCapabilities{Send: true, Queue: true}},
					}}, nil
				})
				appserver.HandleTyped(daemon.Router(), appwire.MethodTurnStart, func(_ context.Context, params appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
					return appwire.TurnStartResponse{Receipt: receipt(params.ClientMutationID)}, nil
				})
				appserver.HandleTyped(daemon.Router(), appwire.MethodTurnQueue, func(_ context.Context, params appwire.TurnQueueParams) (appwire.TurnQueueResponse, error) {
					return appwire.TurnQueueResponse{Receipt: receipt(params.ClientMutationID)}, nil
				})
			})
			sessionID = sid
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
			web.cfg.ResumeLocks.EndResumePause(sessionID)
			if err := tc.send(client, ref, sessionID, mutationID); err != nil {
				t.Fatalf("the message was not delivered once the session could start: %v", err)
			}
			if *resumeCalls != 1 || len(accepted) != 1 || accepted[0] != mutationID {
				t.Fatalf("resumes=%d accepted=%v, want one resume and the message once", *resumeCalls, accepted)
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
