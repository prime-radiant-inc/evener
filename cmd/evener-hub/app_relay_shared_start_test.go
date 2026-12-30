package hub

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
)

type turnCountingRelaySource struct {
	scriptedRelaySource
	turns int
}

func (s *turnCountingRelaySource) StartTurn(context.Context, appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
	s.turns++
	return appwire.TurnStartResponse{}, nil
}

// Several requests can need the relay of one session at once: the first starts
// it and the others wait. What ends the first request alone is no answer to the
// others, while a source that refuses the relay refuses it to all.
func TestHubTurnStartThatWaitsForAnotherRequestsRelay(t *testing.T) {
	const threadID = "th_shared_start"
	sourceFailure := errors.New("the source refused")
	for name, tc := range map[string]struct {
		end        func(leave context.CancelFunc, server *appserver.Server, results chan<- relaySubscribeResult)
		refuse     bool
		subscribes bool
		want       error
	}{
		"the first request is canceled": {
			end:        func(leave context.CancelFunc, _ *appserver.Server, _ chan<- relaySubscribeResult) { leave() },
			subscribes: true,
		},
		"the first request's subscription is withdrawn": {
			end: func(_ context.CancelFunc, _ *appserver.Server, results chan<- relaySubscribeResult) {
				results <- relaySubscribeResult{notifications: make(chan appwire.Notification)}
			},
			refuse:     true,
			subscribes: true,
		},
		"the source fails": {
			end: func(_ context.CancelFunc, _ *appserver.Server, results chan<- relaySubscribeResult) {
				results <- relaySubscribeResult{err: sourceFailure}
			},
			want: sourceFailure,
		},
		"the hub stops": {
			end: func(_ context.CancelFunc, server *appserver.Server, _ chan<- relaySubscribeResult) {
				_ = server.Shutdown(context.Background())
			},
			want: context.Canceled,
		},
	} {
		t.Run(name, func(t *testing.T) {
			results := make(chan relaySubscribeResult)
			subscribeCalls := make(chan struct{}, 4)
			source := &turnCountingRelaySource{thread: codexRelayThread(threadID), results: results, subscribeCalls: subscribeCalls}
			type first struct{}
			cfg := hubcore.WebConfig{}
			cfg.RelayHooks.RegisterSubscription = func(ctx context.Context, _ string, _ bool) bool {
				return !tc.refuse || ctx.Value(first{}) == nil
			}
			server := appserver.NewServer(appserver.ServerConfig{ServerName: "relay-test", SourceID: "local"})
			relays := newHubRelay(server, cfg, appsource.NewRegistry())

			firstCtx, leave := context.WithCancel(context.WithValue(t.Context(), first{}, true))
			defer leave()
			firstDone := make(chan error, 1)
			go func() {
				firstDone <- relays.startRelay(firstCtx, source, appwire.ThreadReadParams{Ref: "codex:" + threadID}, source.thread)
			}()
			awaitRelaySubscribeCall(t, subscribeCalls)
			waiting := make(chan struct{}, 4)
			t.Cleanup(installObserveHubRelayWait(func() { waiting <- struct{}{} }))
			turnCtx, cancelTurn := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancelTurn()
			turnDone := make(chan error, 1)
			go func() {
				_, err := relays.startTurn(turnCtx, source, appwire.TurnStartParams{Ref: "codex:" + threadID, ClientMutationID: "m1"})
				turnDone <- err
			}()
			<-waiting

			tc.end(leave, server, results)
			if err := <-firstDone; err == nil {
				t.Error("the request that ended reports a relay")
			}
			if tc.subscribes {
				select {
				case results <- relaySubscribeResult{notifications: make(chan appwire.Notification)}:
				case err := <-turnDone:
					t.Fatalf("the message was answered with the end of another request: %v", err)
				}
			}
			if err := <-turnDone; !errors.Is(err, tc.want) {
				t.Errorf("turn/start error = %v, want %v", err, tc.want)
			}
			if delivered := source.turns == 1; delivered != tc.subscribes {
				t.Errorf("the source took the message: %t, want %t", delivered, tc.subscribes)
			}
		})
	}
}

// A relay of a local session that was ready and has ended since says nothing
// about the read that waited for it to be ready.
func TestHubThreadReadThatWaitedForARelayThatEndedAgainStartsItsOwn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		thread := appwire.Thread{ID: "thread-ended-relay", Source: "local", Evener: appwire.EvenerThread{Ref: "local:thread-ended-relay"}}
		canonical := appwire.LocalRef(thread.ID)
		source := &relaySessionTestSource{thread: thread, lease: &scriptedRelaySessionLease{
			readResult: appsource.RelayReadResult{
				Response: appwire.ThreadReadResponse{Thread: thread},
				Handoff:  &guardedRelayHandoff{prepareAllowed: true, commitAllowed: true},
			},
			deliveries: make(chan appsource.RelayDelivery),
		}}
		server := appserver.NewServer(appserver.ServerConfig{ServerName: "relay-test", SourceID: "local"})
		relays := newHubRelay(server, hubcore.WebConfig{}, appsource.NewRegistry())
		ended := &hubRelayHandle{ready: make(chan struct{}), cancel: func() {}, canonical: canonical}
		relays.canonical[canonical] = ended

		done := make(chan error, 1)
		go func() {
			read, err := relays.readThread(t.Context(), source, appwire.ThreadReadParams{Ref: thread.Evener.Ref, Subscribe: true})
			if read != nil {
				read.finish(false)
			}
			done <- err
		}()
		synctest.Wait()
		// The reader wakes only after the relay's own request has let go of it.
		relays.mu.Lock()
		ended.established = true
		relays.finishHandleLocked(ended, nil)
		relays.maybeFinishHandleLocked(ended)
		relays.mu.Unlock()
		if err := <-done; err != nil {
			t.Errorf("read error = %v, want a relay of its own", err)
		}
		_ = server.Shutdown(t.Context())
	})
}

// A relay start the deletion fence refuses before it subscribes ends for the
// refused request alone: a request that waited for it starts anew and gets the
// answer that holds by then.
func TestHubRelayStartThatWaitedForOneTheDeletionFenceRefused(t *testing.T) {
	for name, stillDeleted := range map[string]bool{"the deletion stands": true, "the deletion is gone": false} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store, err := hubcore.NewDeletionStore(t.TempDir())
				if err != nil {
					t.Fatal(err)
				}
				release := make(chan struct{})
				var checks atomic.Int32
				original := deletionTargetState
				defer func() { deletionTargetState = original }()
				deletionTargetState = func(*hubcore.DeletionStore, string, string) (hubcore.DeletionState, bool) {
					if checks.Add(1) == 1 {
						<-release
						return hubcore.DeletionStateDeleting, true
					}
					return hubcore.DeletionStateDeleting, stillDeleted
				}
				const threadID = "th_fenced_start"
				results := make(chan relaySubscribeResult, 1)
				results <- relaySubscribeResult{notifications: make(chan appwire.Notification)}
				source := &turnCountingRelaySource{thread: codexRelayThread(threadID), results: results, subscribeCalls: make(chan struct{}, 1)}
				server := appserver.NewServer(appserver.ServerConfig{ServerName: "relay-test", SourceID: "local"})
				relays := newHubRelay(server, hubcore.WebConfig{DeletionStore: store}, appsource.NewRegistry())
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				start := func() <-chan error {
					done := make(chan error, 1)
					go func() {
						done <- relays.startRelay(ctx, source, appwire.ThreadReadParams{Ref: "codex:" + threadID}, source.thread)
					}()
					synctest.Wait()
					return done
				}
				refused := start()
				waited := start()
				close(release)
				if err := <-refused; !isTargetDeletedError(err) {
					t.Errorf("refused start error = %v, want targetDeleted", err)
				}
				if err := <-waited; isTargetDeletedError(err) != stillDeleted || !stillDeleted && err != nil {
					t.Errorf("waiting start error = %v, want its own answer (deleted: %t)", err, stillDeleted)
				}
				_ = server.Shutdown(t.Context())
			})
		})
	}
}
