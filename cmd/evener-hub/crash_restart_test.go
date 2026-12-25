package hub

import (
	"context"
	"errors"
	"os"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/internal/testwait"
)

// gone is the first daemon's departure as the roster announces it.
func (s *crashedSession) gone(crashed bool) hubcore.LiveEntry {
	return hubcore.LiveEntry{Entry: s.first, SessionID: s.files.meta.ID, Crashed: crashed}
}

// A session comes back by itself only for messages it still has to run, and
// never against a person who stopped it, archived it or deleted it.
func TestACrashedSessionStaysStopped(t *testing.T) {
	type action = func(t *testing.T, s *crashedSession, web *WebServer, client *appwire.Client)
	for _, tc := range []struct {
		name string
		// before is what happened to the session before the hub looks at it.
		before action
		clean  bool
		starts int
	}{
		{name: "messages waiting", before: func(*testing.T, *crashedSession, *WebServer, *appwire.Client) {}, starts: 1},
		{name: "daemon shut down by itself", before: func(*testing.T, *crashedSession, *WebServer, *appwire.Client) {}, clean: true},
		{name: "nothing accepted", before: func(t *testing.T, s *crashedSession, _ *WebServer, _ *appwire.Client) {
			if err := os.Remove(s.files.journalPath()); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "journal cannot be read", before: func(t *testing.T, s *crashedSession, _ *WebServer, _ *appwire.Client) {
			if err := os.Truncate(s.files.journalPath(), 40); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "stopped by a person", before: func(t *testing.T, s *crashedSession, _ *WebServer, client *appwire.Client) {
			stop := appwire.TurnInterruptParams{Ref: s.ref, ExpectedInstanceID: s.files.meta.ID, ClientMutationID: "stop"}
			if err := client.Request(t.Context(), appwire.MethodTurnInterrupt, stop, nil); err == nil {
				t.Fatal("a Stop was answered while no daemon ran")
			}
		}},
		{name: "shut down by a person", before: func(t *testing.T, s *crashedSession, _ *WebServer, client *appwire.Client) {
			if err := client.ThreadShutdown(t.Context(), appwire.ThreadShutdownParams{Ref: s.ref}); err != nil {
				t.Fatalf("ThreadShutdown: %v", err)
			}
		}},
		{name: "force-stopped", before: func(t *testing.T, s *crashedSession, web *WebServer, _ *appwire.Client) {
			fence := web.cfg.ResumeLocks.BeginForceStop([]string{s.files.meta.ID})
			if _, err := web.cfg.ResumeLocks.PersistForceStop([]string{s.files.meta.ID}, s.files.meta.ID, daemonprocess.Target{}); err != nil {
				t.Fatal(err)
			}
			fence.Finish(true)
		}},
		{name: "archived", before: func(t *testing.T, s *crashedSession, web *WebServer, _ *appwire.Client) {
			if err := web.cfg.Archive.Set("", "session", s.files.meta.ID, true, time.Now()); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "deleted", before: func(t *testing.T, s *crashedSession, web *WebServer, _ *appwire.Client) {
			projectID, _ := stateDirProjectID(s.files.stateDir)
			if _, err := web.cfg.DeletionStore.BeginSession(projectID, hubcore.DeletionTarget{Ref: s.ref, ThreadID: s.files.meta.ID}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCrashedSession(t, false, time.Minute)
			hub, web := newHubRPCTestServerWithWeb(t, s.cfg)
			defer hub.Close()
			tc.before(t, s, web, dialHubRPCInitialized(t, hub))
			web.crashRestarts.restart(t.Context(), s.gone(!tc.clean))
			if got := s.daemonStarts(); got != tc.starts {
				t.Fatalf("the hub started %d daemons, want %d", got, tc.starts)
			}
		})
	}
}

// A stop a person made while no daemon ran holds until the session runs again.
func TestAResumeEndsTheHoldOnACrashedSession(t *testing.T) {
	s := newCrashedSession(t, false, time.Minute)
	hub, _ := newHubRPCTestServerWithWeb(t, s.cfg)
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	if err := client.ThreadShutdown(t.Context(), appwire.ThreadShutdownParams{Ref: s.ref}); err != nil {
		t.Fatalf("ThreadShutdown: %v", err)
	}
	if err := client.Request(t.Context(), appwire.MethodThreadResume, appwire.ThreadResumeParams{Ref: s.ref}, nil); err != nil {
		t.Fatalf("ThreadResume: %v", err)
	}
	live, ok := liveDaemonForThread(s.cfg.Roster, s.files.meta.ID)
	if !ok {
		t.Fatal("the resumed session is not served")
	}
	s.setAlive(live.PID, false)
	s.cfg.Roster.Refresh()
	testwait.Until(t, "the hub to start the session again", s.served)
	if got := s.daemonStarts(); got != 2 {
		t.Fatalf("daemons started = %d, want the resumed one and the one after its crash", got)
	}
}

// A session that cannot start waits longer from try to try and then stays
// stopped with its messages waiting. A person's resume gives it all its tries
// again.
func TestRestartsOfASessionThatCannotStartArePacedAndEnd(t *testing.T) {
	s := newCrashedSession(t, false, time.Minute)
	synctest.Test(t, func(t *testing.T) {
		begun := time.Now()
		var tries []time.Duration
		s.launch = func(context.Context) error {
			tries = append(tries, time.Since(begun))
			return errors.New("process exited before rendezvous")
		}
		cfg := s.cfg
		cfg.Roster = hubcore.NewRoster(s.files.runDir, s).SetProcessAlive(s.isAlive)
		cfg.ResumeLocks = hubcore.NewResumeLocks()
		restarter := newCrashRestarter(cfg, appsource.NewRegistry())

		restarter.restart(t.Context(), s.gone(true))
		want := []time.Duration{0, time.Second, 3 * time.Second, 7 * time.Second, 15 * time.Second, 31 * time.Second, 61 * time.Second}
		if !slices.Equal(tries, want) {
			t.Fatalf("the hub tried after %v, want %v", tries, want)
		}
		restarter.restart(t.Context(), s.gone(true))
		if len(tries) != len(want) {
			t.Fatalf("the hub tried %d more times for the same messages, want none", len(tries)-len(want))
		}
		cfg.ResumeLocks.EndResumePause(s.files.meta.ID)
		cfg.ResumeLocks.NoteSessionResumed(s.files.meta.ID, true)
		restarter.restart(t.Context(), s.gone(true))
		if len(tries) != 2*len(want) {
			t.Fatalf("the hub tried %d times after a person's resume, want %d", len(tries)-len(want), len(want))
		}
	})
}
