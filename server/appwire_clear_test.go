package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
)

// setReplacingClearFunc installs the standard successful clear callback: swap
// a replacement instance in under the request's stable ref, the way the
// daemon's real clear does.
func setReplacingClearFunc(srv *Server, nextID string) {
	srv.SetClearFunc(func(_ context.Context, params appwire.ThreadClearParams) error {
		prepared, err := PrepareAppIdentityForRef("local", nextID, params.Ref, "")
		if err != nil {
			return err
		}
		srv.ReplaceAppIdentity(prepared.WithBootGeneration("1"), nil)
		return nil
	})
}

// requireMutationErrorData asserts err is a WireError whose ErrorData names
// the given mutation and outcome.
func requireMutationErrorData(t *testing.T, err error, wantID string, wantOutcome appwire.MutationOutcome) {
	t.Helper()
	if err == nil {
		t.Fatalf("mutation %q succeeded, want a %s error", wantID, wantOutcome)
	}
	data := errorDataOf(t, err)
	if data.ClientMutationID != wantID || data.MutationOutcome != wantOutcome {
		t.Fatalf("mutation error data = %#v, want clientMutationID %q outcome %q", data, wantID, wantOutcome)
	}
}

func TestServerAppWireThreadClearInvokesConfiguredClear(t *testing.T) {
	srv := newIdentifiedTestServer(t, "local", "old")
	called := false
	srv.SetClearFunc(func(context.Context, appwire.ThreadClearParams) error {
		called = true
		return nil
	})

	if _, err := srv.handleAppThreadClear(context.Background(), appwire.ThreadClearParams{
		Ref:                "local:old",
		ClientMutationID:   "clear-1",
		ExpectedInstanceID: "old",
	}); err != nil {
		t.Fatalf("handleAppThreadClear: %v", err)
	}
	if !called {
		t.Fatal("clear callback was not called")
	}
}

func TestServerAppWireThreadClearReplaysTheSameReplacement(t *testing.T) {
	stateDir := t.TempDir()
	srv := NewServer(ServerConfig{StateDir: stateDir})
	setAppIdentity(t, srv, "local", "old")
	calls := 0
	srv.SetClearFunc(func(_ context.Context, params appwire.ThreadClearParams) error {
		calls++
		prepared, err := PrepareAppIdentityForRef("local", "new", params.Ref, "")
		if err != nil {
			return err
		}
		srv.ReplaceAppIdentity(prepared.WithBootGeneration("1"), nil)
		return nil
	})

	params := appwire.ThreadClearParams{Ref: "local:old", ClientMutationID: "clear-1", ExpectedInstanceID: "old"}
	first, err := srv.handleAppThreadClear(context.Background(), params)
	if err != nil {
		t.Fatalf("first clear: %v", err)
	}
	second, err := srv.handleAppThreadClear(context.Background(), params)
	if err != nil {
		t.Fatalf("replayed clear: %v", err)
	}
	if calls != 1 {
		t.Fatalf("clear callback calls = %d, want 1", calls)
	}
	if first.Thread.ID != "new" || second.Thread.ID != "new" {
		t.Fatalf("clear thread ids = (%q, %q), want replacement new", first.Thread.ID, second.Thread.ID)
	}
	if !first.Thread.Evener.MutationStateAuthoritative || !second.Thread.Evener.MutationStateAuthoritative {
		t.Fatal("root clear snapshots must identify the authoritative replacement mutation state")
	}
	if first.Ref != params.Ref || second.Ref != params.Ref {
		t.Fatalf("clear refs = (%q, %q), want stable %q", first.Ref, second.Ref, params.Ref)
	}
	if first.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("first disposition = %q, want applied", first.Receipt.Disposition)
	}
	if second.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("replay disposition = %q, want replayed", second.Receipt.Disposition)
	}
	if second.Receipt.InstanceID != "new" {
		t.Fatalf("replay instance id = %q, want new", second.Receipt.InstanceID)
	}

	// A new server process can replay the durable receipt without invoking a
	// replacement callback again. Installing the current instance under the
	// stable ref models the daemon's normal startup sequence.
	restarted := NewServer(ServerConfig{StateDir: stateDir})
	prepared, err := PrepareAppIdentityForRef("local", "new", params.Ref, "")
	if err != nil {
		t.Fatalf("prepare restarted identity: %v", err)
	}
	restarted.ReplaceAppIdentity(prepared.WithBootGeneration("1"), nil)
	replayed, err := restarted.handleAppThreadClear(context.Background(), params)
	if err != nil {
		t.Fatalf("restart replay: %v", err)
	}
	if replayed.Thread.ID != "new" || replayed.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("restart replay = (%q, %q), want (new, replayed)", replayed.Thread.ID, replayed.Receipt.Disposition)
	}

	if !replayed.Thread.Evener.MutationStateAuthoritative {
		t.Fatal("persisted clear receipt lost replacement mutation authority")
	}

	wrongWorkspace := NewServer(ServerConfig{StateDir: stateDir})
	setAppIdentity(t, wrongWorkspace, "local", "other")
	if _, err := wrongWorkspace.handleAppThreadClear(context.Background(), params); err == nil {
		t.Fatal("clear receipt replayed for a different stable workspace")
	}
}

// TestServerAppWireThreadClearReplaysWhileATurnHoldsTheMutationReadGate pins
// the recovery path after a lost response: the replacement is serving, a turn
// holds WithMutationRead, and the retry must replay the saved receipt rather
// than fail before reading it.
func TestServerAppWireThreadClearReplaysWhileATurnHoldsTheMutationReadGate(t *testing.T) {
	srv := NewServer(ServerConfig{StateDir: t.TempDir()})
	setAppIdentity(t, srv, "local", "old")
	setReplacingClearFunc(srv, "new")
	params := appwire.ThreadClearParams{Ref: "local:old", ClientMutationID: "clear-1", ExpectedInstanceID: "old"}
	if _, err := srv.handleAppThreadClear(context.Background(), params); err != nil {
		t.Fatalf("first clear: %v", err)
	}

	held := make(chan struct{})
	release := make(chan struct{})
	go func() {
		srv.WithMutationRead(func() {
			close(held)
			<-release
		})
	}()
	<-held
	defer close(release)

	replayed, err := srv.handleAppThreadClear(context.Background(), params)
	if err != nil {
		t.Fatalf("replayed clear while a replacement turn held the gate: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed || replayed.Thread.ID != "new" {
		t.Fatalf("replay = (%q, %q), want (new, replayed)", replayed.Thread.ID, replayed.Receipt.Disposition)
	}
}

// TestServerAppWireThreadClearWaitsForAnInFlightInputStep pins the user's
// clear against the serve input loop: a step that holds WithMutationRead
// without running a turn (the idle start probe, a wake with nothing to do) is
// brief, so clear waits for it and then replaces the instance. A turn the
// server reports as running still refuses clear at once rather than making it
// wait out the turn.
func TestServerAppWireThreadClearWaitsForAnInFlightInputStep(t *testing.T) {
	holdInputStep := func(t *testing.T, srv *Server) (release func()) {
		t.Helper()
		held := make(chan struct{})
		done := make(chan struct{})
		go func() {
			srv.WithMutationRead(func() {
				close(held)
				<-done
			})
		}()
		<-held
		return sync.OnceFunc(func() { close(done) })
	}

	t.Run("idle step", func(t *testing.T) {
		srv := NewServer(ServerConfig{StateDir: t.TempDir()})
		setAppIdentity(t, srv, "local", "old")
		setReplacingClearFunc(srv, "new")
		release := holdInputStep(t, srv)
		defer release()

		result := make(chan error, 1)
		go func() {
			_, err := srv.handleAppThreadClear(context.Background(), appwire.ThreadClearParams{
				Ref: "local:old", ClientMutationID: "clear-1", ExpectedInstanceID: "old",
			})
			result <- err
		}()
		select {
		case err := <-result:
			t.Fatalf("clear answered %v while an input step was in flight; want it to wait for the step", err)
		case <-time.After(50 * time.Millisecond):
		}
		release()
		if err := <-result; err != nil {
			t.Fatalf("clear after the input step finished: %v", err)
		}
		if got := srv.appThread().ID; got != "new" {
			t.Fatalf("live instance after clear = %q, want the replacement", got)
		}
	})

	t.Run("step becomes a turn", func(t *testing.T) {
		srv := NewServer(ServerConfig{StateDir: t.TempDir()})
		setAppIdentity(t, srv, "local", "old")
		setReplacingClearFunc(srv, "new")
		interrupts := make(chan struct{}, 1)
		srv.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
			Interrupt: func(context.Context, appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
				interrupts <- struct{}{}
				return appwire.TurnInterruptResponse{}, nil
			},
		})
		release := holdInputStep(t, srv)
		defer release()

		result := make(chan error, 1)
		go func() {
			_, err := srv.handleAppThreadClear(context.Background(), appwire.ThreadClearParams{
				Ref: "local:old", ClientMutationID: "clear-1", ExpectedInstanceID: "old",
			})
			result <- err
		}()
		select {
		case err := <-result:
			t.Fatalf("clear answered %v while an input step was in flight; want it to wait for the step", err)
		case <-time.After(50 * time.Millisecond):
		}
		// The step the clear is waiting on starts a turn: clear is refused
		// rather than waiting out the turn, and the user can still stop it.
		srv.SetProcessing(true)
		requireMutationErrorData(t, <-result, "clear-1", appwire.MutationOutcomeNotAccepted)
		if got := srv.appThread().ID; got != "old" {
			t.Fatalf("live instance after a refused clear = %q, want the original", got)
		}
		if _, err := srv.handleAppTurnInterrupt(context.Background(), appwire.TurnInterruptParams{
			Ref: "local:old", ClientMutationID: "interrupt-1", ExpectedInstanceID: "old",
		}); err != nil {
			t.Fatalf("turn/interrupt after clear was refused for the turn: %v", err)
		}
		<-interrupts
	})

	t.Run("caller gives up", func(t *testing.T) {
		srv := NewServer(ServerConfig{StateDir: t.TempDir()})
		setAppIdentity(t, srv, "local", "old")
		setReplacingClearFunc(srv, "new")
		release := holdInputStep(t, srv)
		defer release()

		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() {
			_, err := srv.handleAppThreadClear(ctx, appwire.ThreadClearParams{
				Ref: "local:old", ClientMutationID: "clear-1", ExpectedInstanceID: "old",
			})
			result <- err
		}()
		cancel()
		requireMutationErrorData(t, <-result, "clear-1", appwire.MutationOutcomeNotAccepted)
		if got := srv.appThread().ID; got != "old" {
			t.Fatalf("live instance after an abandoned clear = %q, want the original", got)
		}
	})

	t.Run("running turn", func(t *testing.T) {
		srv := NewServer(ServerConfig{StateDir: t.TempDir()})
		setAppIdentity(t, srv, "local", "old")
		setReplacingClearFunc(srv, "new")
		srv.SetProcessing(true)
		release := holdInputStep(t, srv)
		defer release()

		_, err := srv.handleAppThreadClear(context.Background(), appwire.ThreadClearParams{
			Ref: "local:old", ClientMutationID: "clear-1", ExpectedInstanceID: "old",
		})
		requireMutationErrorData(t, err, "clear-1", appwire.MutationOutcomeNotAccepted)
		if got := srv.appThread().ID; got != "old" {
			t.Fatalf("live instance after a refused clear = %q, want the original", got)
		}
	})
}

func TestServerAppWireThreadClearRejectsConcurrentDifferentMutation(t *testing.T) {
	srv := newIdentifiedTestServer(t, "local", "old")
	entered := make(chan struct{})
	release := make(chan struct{})
	var mu sync.Mutex
	calls := 0
	srv.SetClearFunc(func(_ context.Context, _ appwire.ThreadClearParams) error {
		mu.Lock()
		calls++
		mu.Unlock()
		close(entered)
		<-release
		return nil
	})

	firstResult := make(chan error, 1)
	go func() {
		_, err := srv.handleAppThreadClear(context.Background(), appwire.ThreadClearParams{
			Ref: "local:old", ClientMutationID: "clear-1", ExpectedInstanceID: "old",
		})
		firstResult <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("first clear did not enter callback")
	}
	_, err := srv.handleAppThreadClear(context.Background(), appwire.ThreadClearParams{
		Ref: "local:old", ClientMutationID: "clear-2", ExpectedInstanceID: "old",
	})
	if err == nil {
		t.Fatal("concurrent second clear succeeded")
	}
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("concurrent clear error = %T %v, want WireError", err, err)
	}
	data, ok := wire.Data.(appwire.ErrorData)
	if !ok || data.ClientMutationID != "clear-2" || data.MutationOutcome != appwire.MutationOutcomeNotAccepted {
		t.Fatalf("concurrent clear error data = %#v, want named notAccepted mutation", wire.Data)
	}
	close(release)
	if err := <-firstResult; err != nil {
		t.Fatalf("first clear: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("clear callback calls = %d, want 1", calls)
	}
}

func TestServerAppWireThreadClearFencesTurnMutationWhileReplacing(t *testing.T) {
	srv := newIdentifiedTestServer(t, "local", "old")
	entered := make(chan struct{})
	release := make(chan struct{})
	interruptCalls := 0
	srv.SetClearFunc(func(_ context.Context, _ appwire.ThreadClearParams) error {
		close(entered)
		<-release
		prepared, err := PrepareAppIdentityForRef("local", "new", "local:old", "")
		if err != nil {
			return err
		}
		srv.ReplaceAppIdentity(prepared.WithBootGeneration("1"), nil)
		return nil
	})
	srv.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
		Interrupt: func(context.Context, appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
			interruptCalls++
			return appwire.TurnInterruptResponse{}, nil
		},
	})

	clearResult := make(chan error, 1)
	go func() {
		_, err := srv.handleAppThreadClear(context.Background(), appwire.ThreadClearParams{
			Ref: "local:old", ClientMutationID: "clear-1", ExpectedInstanceID: "old",
		})
		clearResult <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("clear did not enter callback")
	}

	_, err := srv.handleAppTurnInterrupt(context.Background(), appwire.TurnInterruptParams{
		Ref: "local:old", ClientMutationID: "interrupt-1", ExpectedInstanceID: "old",
	})
	if err == nil {
		t.Fatal("turn mutation succeeded while clear was replacing the instance")
	}
	data := errorDataOf(t, err)
	if data.ClientMutationID != "interrupt-1" || data.MutationOutcome != appwire.MutationOutcomeNotAccepted {
		t.Fatalf("turn mutation error data = %#v, want named notAccepted mutation", data)
	}
	if interruptCalls != 0 {
		t.Fatalf("interrupt callback calls = %d, want 0", interruptCalls)
	}

	close(release)
	if err := <-clearResult; err != nil {
		t.Fatalf("clear: %v", err)
	}
}

// A clear refuses while a turn is unresolved or the instance has moved on,
// with a stale instance reporting notAccepted.
func TestServerAppWireThreadClearRefusesUnresolvedWorkAndStaleInstance(t *testing.T) {
	cases := []struct {
		name        string
		processing  bool
		params      appwire.ThreadClearParams
		wantOutcome *appwire.MutationOutcome
		wantError   string
	}{
		{
			name:       "unresolved work",
			processing: true,
			params: appwire.ThreadClearParams{
				Ref: "local:old", ClientMutationID: "clear-busy", ExpectedInstanceID: "old",
			},
			wantError: "clear succeeded while a turn was unresolved",
		},
		{
			name:       "stale instance",
			processing: false,
			params: appwire.ThreadClearParams{
				Ref: "local:old", ClientMutationID: "clear-stale", ExpectedInstanceID: "not-old",
			},
			wantOutcome: ptrTo(appwire.MutationOutcomeNotAccepted),
			wantError:   "clear succeeded with a stale instance",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newIdentifiedTestServer(t, "local", "old")
			srv.SetClearFunc(func(context.Context, appwire.ThreadClearParams) error { return nil })
			srv.SetProcessing(tc.processing)
			_, err := srv.handleAppThreadClear(context.Background(), tc.params)
			if err == nil {
				t.Fatal(tc.wantError)
			}
			if tc.wantOutcome != nil {
				data := errorDataOf(t, err)
				if data.MutationOutcome != *tc.wantOutcome {
					t.Fatalf("stale clear error data = %#v, want %s", data, *tc.wantOutcome)
				}
			}
		})
	}
}

func ptrTo[T any](v T) *T { return &v }

func TestServerAppWireThreadClearRejectsStaleInstanceAndUnresolvedWork(t *testing.T) {
	srv := newIdentifiedTestServer(t, "local", "old")
	srv.SetClearFunc(func(context.Context, appwire.ThreadClearParams) error { return nil })

	srv.SetProcessing(true)
	_, err := srv.handleAppThreadClear(context.Background(), appwire.ThreadClearParams{
		Ref: "local:old", ClientMutationID: "clear-busy", ExpectedInstanceID: "old",
	})
	if err == nil {
		t.Fatal("clear succeeded while a turn was unresolved")
	}
	srv.SetProcessing(false)

	_, err = srv.handleAppThreadClear(context.Background(), appwire.ThreadClearParams{
		Ref: "local:old", ClientMutationID: "clear-stale", ExpectedInstanceID: "not-old",
	})
	if err == nil {
		t.Fatal("clear succeeded with a stale instance")
	}
	data := errorDataOf(t, err)
	if data.MutationOutcome != appwire.MutationOutcomeNotAccepted {
		t.Fatalf("stale clear error data = %#v, want notAccepted", data)
	}
}

func TestServerRejectsOldInstanceTurnMutationsAfterClear(t *testing.T) {
	tests := []struct {
		name string
		call func(*Server) error
	}{
		{
			name: "start",
			call: func(srv *Server) error {
				_, err := srv.handleAppTurnStart(context.Background(), appwire.TurnStartParams{
					Ref:                "local:old",
					ClientMutationID:   "start-old",
					ExpectedInstanceID: "old",
					Input:              []appwire.InputItem{{Type: "text", Text: "late start"}},
				})
				return err
			},
		},
		{
			name: "steer",
			call: func(srv *Server) error {
				_, err := srv.handleAppTurnSteer(context.Background(), appwire.TurnSteerParams{
					Ref:                "local:old",
					ClientMutationID:   "steer-old",
					ExpectedInstanceID: "old",
					Input:              []appwire.InputItem{{Type: "text", Text: "late steer"}},
				})
				return err
			},
		},
		{
			name: "interrupt",
			call: func(srv *Server) error {
				_, err := srv.handleAppTurnInterrupt(context.Background(), appwire.TurnInterruptParams{
					Ref:                "local:old",
					ClientMutationID:   "interrupt-old",
					ExpectedInstanceID: "old",
				})
				return err
			},
		},
		{
			name: "queue",
			call: func(srv *Server) error {
				_, err := srv.handleAppTurnQueue(context.Background(), appwire.TurnQueueParams{
					Ref:                "local:old",
					ClientMutationID:   "queue-old",
					ExpectedInstanceID: "old",
					Input:              []appwire.InputItem{{Type: "text", Text: "late queue"}},
				})
				return err
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newIdentifiedTestServer(t, "local", "old")
			prepared, err := PrepareAppIdentityForRef("local", "new", "local:old", "")
			if err != nil {
				t.Fatalf("prepare replacement: %v", err)
			}
			srv.ReplaceAppIdentity(prepared.WithBootGeneration("1"), nil)
			calls := 0
			srv.SetRetrySafeTurnFunctions(RetrySafeTurnFunctions{
				Start: func(appwire.TurnStartParams) (appwire.TurnStartResponse, error) {
					calls++
					return appwire.TurnStartResponse{}, nil
				},
				Steer: func(appwire.TurnSteerParams) (appwire.TurnSteerResponse, error) {
					calls++
					return appwire.TurnSteerResponse{}, nil
				},
				Interrupt: func(context.Context, appwire.TurnInterruptParams) (appwire.TurnInterruptResponse, error) {
					calls++
					return appwire.TurnInterruptResponse{}, nil
				},
				Queue: func(appwire.TurnQueueParams) (appwire.TurnQueueResponse, error) {
					calls++
					return appwire.TurnQueueResponse{}, nil
				},
			})

			err = tt.call(srv)
			if err == nil {
				t.Fatal("old-generation mutation succeeded")
			}
			var wire appwire.WireError
			if !errors.As(err, &wire) {
				t.Fatalf("old-generation mutation error = %T %v, want WireError", err, err)
			}
			data, ok := wire.Data.(appwire.ErrorData)
			if !ok || data.MutationOutcome != appwire.MutationOutcomeNotAccepted || data.RetryDisposition != appwire.RetryDispositionNone {
				t.Fatalf("old-generation mutation error data = %#v, want notAccepted", wire.Data)
			}
			if calls != 0 {
				t.Fatalf("old-generation mutation callback calls = %d, want 0", calls)
			}
		})
	}
}

// TestServerAppWireThreadClearJournalKeepsOneRecordPerRef pins the journal's
// size bound: a clear installs a new live instance under the stable ref, so an
// older clear's record can no longer be a live client's retry (its expected
// instance is gone) and a new reservation supersedes it. Without this the
// journal grows by one full ThreadClearResponse per clear, forever.
func TestServerAppWireThreadClearJournalKeepsOneRecordPerRef(t *testing.T) {
	stateDir := t.TempDir()
	srv := NewServer(ServerConfig{StateDir: stateDir})
	setAppIdentity(t, srv, "local", "gen-0")
	generations := []string{"gen-1", "gen-2"}
	calls := 0
	srv.SetClearFunc(func(_ context.Context, params appwire.ThreadClearParams) error {
		if calls >= len(generations) {
			return errors.New("unexpected extra clear callback")
		}
		next := generations[calls]
		calls++
		prepared, err := PrepareAppIdentityForRef("local", next, params.Ref, "")
		if err != nil {
			return err
		}
		srv.ReplaceAppIdentity(prepared.WithBootGeneration("1"), nil)
		return nil
	})

	if _, err := srv.handleAppThreadClear(context.Background(), appwire.ThreadClearParams{
		Ref: "local:gen-0", ClientMutationID: "clear-1", ExpectedInstanceID: "gen-0",
	}); err != nil {
		t.Fatalf("first clear: %v", err)
	}
	if _, err := srv.handleAppThreadClear(context.Background(), appwire.ThreadClearParams{
		Ref: "local:gen-0", ClientMutationID: "clear-2", ExpectedInstanceID: "gen-1",
	}); err != nil {
		t.Fatalf("second clear: %v", err)
	}

	srv.mu.RLock()
	_, oldHeld := srv.clearJournal.records["clear-1"]
	newRecord, newHeld := srv.clearJournal.records["clear-2"]
	total := len(srv.clearJournal.records)
	srv.mu.RUnlock()
	if oldHeld {
		t.Fatal("superseded clear record survived a newer clear of the same ref")
	}
	if !newHeld || newRecord.State != threadClearApplied || total != 1 {
		t.Fatalf("clearRecords after two clears = (held=%t state=%q total=%d), want only clear-2, applied", newHeld, newRecord.State, total)
	}

	loaded, err := loadThreadClearJournal(threadClearJournalPath(stateDir))
	if err != nil {
		t.Fatalf("reload journal: %v", err)
	}
	if len(loaded) != 1 {
		t.Fatalf("journal records on disk = %d, want 1", len(loaded))
	}
	if _, ok := loaded["clear-2"]; !ok {
		t.Fatal("journal on disk lost the newest clear record")
	}

	// The newest clear still replays its durable receipt; the superseded one
	// is refused as stale without running the callback again.
	replayed, err := srv.handleAppThreadClear(context.Background(), appwire.ThreadClearParams{
		Ref: "local:gen-0", ClientMutationID: "clear-2", ExpectedInstanceID: "gen-1",
	})
	if err != nil {
		t.Fatalf("replay newest clear: %v", err)
	}
	if replayed.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("newest clear replay disposition = %q, want replayed", replayed.Receipt.Disposition)
	}
	_, err = srv.handleAppThreadClear(context.Background(), appwire.ThreadClearParams{
		Ref: "local:gen-0", ClientMutationID: "clear-1", ExpectedInstanceID: "gen-0",
	})
	requireMutationErrorData(t, err, "clear-1", appwire.MutationOutcomeNotAccepted)
	if calls != 2 {
		t.Fatalf("clear callback calls = %d, want 2", calls)
	}
}

// TestServerAppWireThreadClearKeepsTheReceiptsOfOtherSessions runs two daemons of
// one project over the journal they share. Each started before either cleared,
// so neither has read the other's receipt. A client whose clear lost its answer
// asks again after the daemon restarted, on the replacement or, when nothing
// says that it was installed, on the session from before the clear.
func TestServerAppWireThreadClearKeepsTheReceiptsOfOtherSessions(t *testing.T) {
	for _, restartedOn := range []string{"first-next", "first"} {
		t.Run(restartedOn, func(t *testing.T) {
			stateDir := t.TempDir()
			daemon := func(thread string) *Server {
				srv := NewServer(ServerConfig{StateDir: stateDir})
				setAppIdentity(t, srv, "local", thread)
				setReplacingClearFunc(srv, thread+"-next")
				return srv
			}
			first, second := daemon("first"), daemon("second")
			clearOf := func(thread, mutation string) appwire.ThreadClearParams {
				return appwire.ThreadClearParams{Ref: "local:" + thread, ClientMutationID: mutation, ExpectedInstanceID: thread}
			}
			if _, err := first.handleAppThreadClear(t.Context(), clearOf("first", "clear-first")); err != nil {
				t.Fatal(err)
			}
			if _, err := second.handleAppThreadClear(t.Context(), clearOf("second", "clear-second")); err != nil {
				t.Fatal(err)
			}

			restarted := NewServer(ServerConfig{StateDir: stateDir})
			prepared, err := PrepareAppIdentityForRef("local", restartedOn, "local:first", "")
			if err != nil {
				t.Fatal(err)
			}
			restarted.ReplaceAppIdentity(prepared.WithBootGeneration("2"), nil)
			restarted.SetClearFunc(func(context.Context, appwire.ThreadClearParams) error {
				t.Error("the repeated clear replaced the session again")
				return nil
			})
			replayed, err := restarted.handleAppThreadClear(t.Context(), clearOf("first", "clear-first"))
			if err != nil {
				t.Fatalf("repeated clear: %v", err)
			}
			if replayed.Thread.ID != "first-next" || replayed.Receipt.Disposition != appwire.MutationDispositionReplayed {
				t.Fatalf("repeated clear = (%q, %q), want (first-next, replayed)", replayed.Thread.ID, replayed.Receipt.Disposition)
			}

			// The restarted daemon's next clear leaves the other session's receipt.
			setReplacingClearFunc(restarted, "first-last")
			if _, err := restarted.handleAppThreadClear(t.Context(), appwire.ThreadClearParams{
				Ref: "local:first", ClientMutationID: "clear-again", ExpectedInstanceID: restartedOn,
			}); err != nil {
				t.Fatal(err)
			}
			requireDurableReplay(t, stateDir, clearOf("second", "clear-second"))
		})
	}
}

// Every clear of every daemon lands in the journal, also when they run at once.
func TestThreadClearJournalKeepsRecordsWrittenAtOnce(t *testing.T) {
	stateDir := t.TempDir()
	const daemons = 8
	var writers sync.WaitGroup
	for i := range daemons {
		journal := openThreadClearJournal(stateDir)
		writers.Go(func() {
			ref := fmt.Sprintf("local:%d", i)
			if _, err := journal.reserve(threadClearRecord{ClientMutationID: ref, Ref: ref, State: threadClearReserved}); err != nil {
				t.Error(err)
			}
			if err := journal.markApplied(ref, nil); err != nil {
				t.Error(err)
			}
		})
	}
	writers.Wait()
	records := openThreadClearJournal(stateDir).records
	if len(records) != daemons {
		t.Fatalf("journal holds %d records, want %d", len(records), daemons)
	}
	for id, record := range records {
		if record.State != threadClearApplied {
			t.Errorf("record %s is %s, want applied", id, record.State)
		}
	}
}

// TestServerAppWireThreadClearFailedClearRestoresSupersededReceipt pins that
// superseding is tied to actually replacing the instance: a newer clear's
// reservation evicts the older receipt, but when its callback fails and
// installs nothing, the older receipt is live again and must still replay.
func TestServerAppWireThreadClearFailedClearRestoresSupersededReceipt(t *testing.T) {
	stateDir := t.TempDir()
	srv := NewServer(ServerConfig{StateDir: stateDir})
	setAppIdentity(t, srv, "local", "gen-0")
	setReplacingClearFunc(srv, "gen-1")
	if _, err := srv.handleAppThreadClear(context.Background(), appwire.ThreadClearParams{
		Ref: "local:gen-0", ClientMutationID: "clear-1", ExpectedInstanceID: "gen-0",
	}); err != nil {
		t.Fatalf("first clear: %v", err)
	}

	srv.SetClearFunc(func(context.Context, appwire.ThreadClearParams) error {
		return errors.New("replacement provisioning failed")
	})
	if _, err := srv.handleAppThreadClear(context.Background(), appwire.ThreadClearParams{
		Ref: "local:gen-0", ClientMutationID: "clear-2", ExpectedInstanceID: "gen-1",
	}); err == nil {
		t.Fatal("failed newer clear reported success")
	}

	replayed, err := srv.handleAppThreadClear(context.Background(), appwire.ThreadClearParams{
		Ref: "local:gen-0", ClientMutationID: "clear-1", ExpectedInstanceID: "gen-0",
	})
	if err != nil {
		t.Fatalf("replay of the older clear after a failed newer clear: %v", err)
	}
	if replayed.Thread.ID != "gen-1" || replayed.Receipt.Disposition != appwire.MutationDispositionReplayed {
		t.Fatalf("older clear replay = (%q, %q), want (gen-1, replayed)", replayed.Thread.ID, replayed.Receipt.Disposition)
	}

	loaded, err := loadThreadClearJournal(threadClearJournalPath(stateDir))
	if err != nil {
		t.Fatalf("reload journal: %v", err)
	}
	if len(loaded) != 1 {
		t.Fatalf("journal records on disk = %d, want 1", len(loaded))
	}
	if _, ok := loaded["clear-1"]; !ok {
		t.Fatal("journal on disk lost the restored receipt")
	}
}

// TestServerAppWireThreadClearFailureReleasesGateAndReservation covers the half
// of the clear fence a success path cannot: a clear whose replacement callback
// fails must hand back both the mutation gate and its journal reservation, or
// one transient failure turns into a clear that is refused forever.
func TestServerAppWireThreadClearFailureReleasesGateAndReservation(t *testing.T) {
	stateDir := t.TempDir()
	srv := NewServer(ServerConfig{StateDir: stateDir})
	setAppIdentity(t, srv, "local", "old")
	srv.SetClearFunc(func(context.Context, appwire.ThreadClearParams) error {
		return errors.New("replacement provisioning failed")
	})

	_, err := srv.handleAppThreadClear(context.Background(), appwire.ThreadClearParams{
		Ref: "local:old", ClientMutationID: "clear-fails", ExpectedInstanceID: "old",
	})
	requireMutationErrorData(t, err, "clear-fails", appwire.MutationOutcomeNotAccepted)

	srv.mu.RLock()
	_, held := srv.clearJournal.records["clear-fails"]
	srv.mu.RUnlock()
	if held {
		t.Fatal("failed clear left its reservation in clearRecords")
	}

	setReplacingClearFunc(srv, "new")
	response, err := srv.handleAppThreadClear(context.Background(), appwire.ThreadClearParams{
		Ref: "local:old", ClientMutationID: "clear-retry", ExpectedInstanceID: "old",
	})
	if err != nil {
		t.Fatalf("clear after a failed clear: %v", err)
	}
	if response.Thread.ID != "new" || response.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("clear after a failed clear = (%q, %q), want (new, applied)", response.Thread.ID, response.Receipt.Disposition)
	}
}

// TestServerAppWireThreadClearRestoresReservationWhenRollbackPersistFails pins
// the failure path's failure path: when the callback fails AND the journal
// write that would remove the reservation also fails, the reservation must stay
// in memory (matching the journal on disk) and the client must hear
// mutationOutcomeUnknown -- then the SAME mutation id must be able to retry to
// completion once persistence recovers.
func TestServerAppWireThreadClearRestoresReservationWhenRollbackPersistFails(t *testing.T) {
	stateDir := t.TempDir()
	srv := NewServer(ServerConfig{StateDir: stateDir})
	setAppIdentity(t, srv, "local", "old")
	// Replacing the journal file with a directory makes the rollback persist
	// fail without any production fault seam (a rename cannot replace a
	// directory). The callback installs the fault after the reservation has
	// already been persisted.
	journalPath := threadClearJournalPath(stateDir)
	srv.SetClearFunc(func(context.Context, appwire.ThreadClearParams) error {
		if err := os.Remove(journalPath); err != nil {
			t.Fatalf("remove journal: %v", err)
		}
		if err := os.Mkdir(journalPath, 0o700); err != nil {
			t.Fatalf("install journal write fault: %v", err)
		}
		return errors.New("replacement provisioning failed")
	})

	_, err := srv.handleAppThreadClear(context.Background(), appwire.ThreadClearParams{
		Ref: "local:old", ClientMutationID: "clear-wedged", ExpectedInstanceID: "old",
	})
	requireMutationErrorData(t, err, "clear-wedged", appwire.MutationOutcomeUnknown)

	srv.mu.RLock()
	record, held := srv.clearJournal.records["clear-wedged"]
	srv.mu.RUnlock()
	if !held || record.State != threadClearReserved {
		t.Fatalf("clearRecords after unpersistable rollback = (%#v, %t), want the reserved record restored", record, held)
	}

	if err := os.Remove(journalPath); err != nil {
		t.Fatalf("clear journal write fault: %v", err)
	}
	setReplacingClearFunc(srv, "new")
	response, err := srv.handleAppThreadClear(context.Background(), appwire.ThreadClearParams{
		Ref: "local:old", ClientMutationID: "clear-wedged", ExpectedInstanceID: "old",
	})
	if err != nil {
		t.Fatalf("retry after persistence recovered: %v", err)
	}
	if response.Thread.ID != "new" || response.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("recovered retry = (%q, %q), want (new, applied)", response.Thread.ID, response.Receipt.Disposition)
	}
}

func TestDescendantAfterClearUsesStableParentRef(t *testing.T) {
	srv := NewServer(ServerConfig{StateDir: t.TempDir()})
	setAppIdentity(t, srv, "local", "old")
	setReplacingClearFunc(srv, "new")
	if _, err := srv.handleAppThreadClear(t.Context(), appwire.ThreadClearParams{
		Ref: "local:old", ClientMutationID: "clear-1", ExpectedInstanceID: "old",
	}); err != nil {
		t.Fatal(err)
	}

	for _, event := range []events.SessionEvent{
		{Kind: events.EventUserInput, SessionID: "child", Data: events.UserInputData{Text: "child work"}},
		{Kind: events.EventSessionStart, SessionID: "child", Data: events.SessionStartData{}},
	} {
		srv.RecordDescendantAppEvent("new", event)
		child, err := srv.handleAppThreadRead(t.Context(), appwire.ThreadReadParams{Ref: "local:child"})
		if err != nil {
			t.Fatal(err)
		}
		if child.Thread.Evener.ParentRef != "local:old" {
			t.Errorf("parent after %s = %q, want stable local:old", event.Kind, child.Thread.Evener.ParentRef)
		}
		parent, err := srv.handleAppThreadRead(t.Context(), appwire.ThreadReadParams{Ref: child.Thread.Evener.ParentRef})
		if err != nil {
			t.Errorf("resolve descendant parent after %s: %v", event.Kind, err)
		} else if parent.Thread.ID != "new" || parent.Thread.Evener.Ref != "local:old" {
			t.Errorf("parent after %s = %+v, want replacement new at local:old", event.Kind, parent.Thread)
		}
	}

	started := false
	for _, notification := range srv.AppNotificationsAfter(0, "child") {
		if notification.Notification.Method != appwire.NotifyThreadStarted {
			continue
		}
		var params appwire.ThreadStartedParams
		if err := json.Unmarshal(notification.Notification.Params, &params); err != nil {
			t.Fatal(err)
		}
		if params.Thread.Evener.ParentRef != "local:old" {
			t.Errorf("started parent = %q, want stable local:old", params.Thread.Evener.ParentRef)
		}
		started = true
	}
	if !started {
		t.Fatal("descendant start was not published")
	}
}
