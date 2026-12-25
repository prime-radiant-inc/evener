package hub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

// crashedSession is a hub over the files of a daemon that accepted a message
// and a queued follow-up, and the daemons the hub starts for that session. The
// processes are entries in alive: one that is not there is dead.
type crashedSession struct {
	t       *testing.T
	files   *unfinishedInputFixture
	cfg     hubcore.WebConfig
	ref     string
	first   rendezvous.Entry
	launch  func(context.Context) error
	mu      sync.Mutex
	alive   map[int]bool
	starts  int
	arrived []string
}

// newCrashedSession lists the first daemon as alive when serving, and as
// already dead at the hub's first look otherwise.
func newCrashedSession(t *testing.T, serving bool, age time.Duration) *crashedSession {
	t.Helper()
	s := &crashedSession{t: t, files: newUnfinishedInputFixture(t), alive: map[int]bool{}}
	id, workingDir := s.files.meta.ID, s.files.meta.EnvInfo.WorkingDir
	s.ref = localAppRef(id)
	indexPastTranscriptForTest(t, s.files.stateDir, id)

	daemon := appserver.NewServer(appserver.ServerConfig{ServerName: "daemon", SourceID: appwire.LocalSourceID})
	appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		thread := liveProjectThread(id, workingDir)
		thread.Evener.InstanceID = id
		thread.Evener.Capabilities = appwire.ThreadCapabilities{Send: true, Queue: true}
		return appwire.ThreadReadResponse{Thread: thread}, nil
	})
	appserver.HandleTyped(daemon.Router(), appwire.MethodTurnQueue, func(_ context.Context, params appwire.TurnQueueParams) (appwire.TurnQueueResponse, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.arrived = append(s.arrived, params.ClientMutationID)
		return appwire.TurnQueueResponse{Receipt: appwire.MutationReceipt{ClientMutationID: params.ClientMutationID, ThreadID: id, InstanceID: id}}, nil
	})
	server := httptest.NewServer(http.HandlerFunc(daemon.ServeWebSocket))
	t.Cleanup(server.Close)

	s.first = stubDaemonEntry(id, workingDir, exitedPID(t))
	s.first.StartedAt = time.Now().Add(-age)
	writeRendezvous(t, s.files.runDir, s.first)
	s.setAlive(s.first.PID, serving)
	roster := hubcore.NewRoster(s.files.runDir, s).SetProcessAlive(s.isAlive)
	roster.Refresh()
	s.cfg = hubcore.WebConfig{
		RunDir:      s.files.runDir,
		Roster:      roster,
		Past:        newRebuiltPastIndex(t, filepath.Join(s.files.root, "projects", "*")),
		ResumeLocks: hubcore.NewResumeLocks(),
		Archive:     hubcore.NewArchiveStore(filepath.Join(t.TempDir(), "index.db")),
	}
	s.cfg.Spawner = &fakeRPCSpawner{resume: func(ctx context.Context, _ hubcore.ResumeRequest) (rendezvous.Entry, error) {
		s.mu.Lock()
		s.starts++
		entry := s.first
		entry.PID += 1000 * s.starts
		s.mu.Unlock()
		if s.launch != nil {
			if err := s.launch(ctx); err != nil {
				return rendezvous.Entry{}, err
			}
		}
		entry.Endpoint = "ws" + strings.TrimPrefix(server.URL, "http")
		entry.StartedAt = time.Now().UTC()
		s.setAlive(entry.PID, true)
		writeRendezvous(t, s.files.runDir, entry)
		return entry, nil
	}}
	return s
}

func (s *crashedSession) setAlive(pid int, alive bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.alive[pid] = alive
}

func (s *crashedSession) isAlive(pid int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.alive[pid]
}

// Probe answers for the daemons that are alive.
func (s *crashedSession) Probe(entry rendezvous.Entry) hubcore.ProbeResult {
	if !s.isAlive(entry.PID) {
		return hubcore.ProbeResult{}
	}
	return hubcore.ProbeResult{SessionID: entry.SessionID, Status: appwire.ThreadStatusIdle, OK: true}
}

func (s *crashedSession) daemonStarts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.starts
}

func (s *crashedSession) served() bool {
	_, ok := liveDaemonForThread(s.cfg.Roster, s.files.meta.ID)
	return ok
}

// A daemon that dies takes the messages it had accepted out of anyone's hands:
// their senders hold a receipt and will not send them again. The hub starts the
// session for them without anyone acting.
func TestACrashedSessionRestartsForItsAcceptedMessages(t *testing.T) {
	for _, tc := range []struct {
		name string
		age  time.Duration
	}{
		{"daemon started today", time.Minute},
		{"daemon started days ago", 72 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCrashedSession(t, true, tc.age)
			hub, _ := newHubRPCTestServerWithWeb(t, s.cfg)
			defer hub.Close()
			s.setAlive(s.first.PID, false)
			s.cfg.Roster.Refresh()
			testwait.Until(t, "the hub to start the session again", s.served)
			if got := s.daemonStarts(); got != 1 {
				t.Fatalf("the hub started %d daemons, want 1", got)
			}
		})
	}
}

// A client that opened the crashed session reads saved history, and learns from
// the hub alone that a daemon runs its messages.
func TestTheRestartOfACrashedSessionReachesOpenClients(t *testing.T) {
	s := newCrashedSession(t, false, time.Minute)
	hub, web := newHubRPCTestServerWithWeb(t, s.cfg)
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	if _, err := client.ThreadRead(t.Context(), appwire.ThreadReadParams{Ref: s.ref, Subscribe: true}); err != nil {
		t.Fatalf("open the crashed session: %v", err)
	}
	web.crashRestarts.restart(t.Context(), s.gone(true))
	deadline := time.After(10 * time.Second)
	for {
		select {
		case notification, open := <-client.Notifications():
			if !open {
				t.Fatal("the hub ended the connection of the client that had the session open")
			}
			if notification.Method == appwire.NotifyEvenerThreadResync {
				return
			}
		case <-deadline:
			t.Fatal("the client that had the session open was not told of its new daemon")
		}
	}
}

// A session that dies again before it finished a message waits like one that did
// not start at all.
func TestASessionThatCrashesAgainWaitsForItsNextRestart(t *testing.T) {
	s := newCrashedSession(t, true, time.Minute)
	hub, _ := newHubRPCTestServerWithWeb(t, s.cfg)
	defer hub.Close()
	var died time.Time
	for start := 1; start <= 2; start++ {
		live, ok := liveDaemonForThread(s.cfg.Roster, s.files.meta.ID)
		if !ok {
			t.Fatalf("the session is not served before crash %d", start)
		}
		died = time.Now()
		s.setAlive(live.PID, false)
		s.cfg.Roster.Refresh()
		testwait.Until(t, "the hub to start the session again", s.served)
		if got := s.daemonStarts(); got != start {
			t.Fatalf("the hub started %d daemons, want %d", got, start)
		}
	}
	if waited := time.Since(died); waited < time.Second {
		t.Fatalf("the session was started again %v after its second crash", waited)
	}
}

// A person's message starts a stopped session too. Whichever of the two is
// first, they share one daemon and the message arrives once.
func TestAMessageAndTheRestartOfACrashedSessionShareOneDaemon(t *testing.T) {
	const message = "sent-after-the-crash"
	for _, tc := range []struct {
		name string
		// crash lets the hub see the dead daemon before the message is sent.
		crash bool
	}{
		{"restart first", true},
		{"message first", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCrashedSession(t, true, time.Minute)
			release := make(chan struct{})
			s.launch = func(ctx context.Context) error {
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			hub, _ := newHubRPCTestServerWithWeb(t, s.cfg)
			defer hub.Close()
			client := dialHubRPCInitialized(t, hub)
			s.setAlive(s.first.PID, false)
			if tc.crash {
				s.cfg.Roster.Refresh()
				testwait.Until(t, "the hub to start the session again", func() bool { return s.daemonStarts() == 1 })
			}
			sent := make(chan error, 1)
			go func() {
				sent <- appwiretest.TurnQueue(context.Background(), client, appwire.TurnQueueParams{
					Ref: s.ref, ExpectedInstanceID: s.files.meta.ID, ClientMutationID: message,
					Input: []appwire.InputItem{{Type: "text", Text: "carry on"}},
				})
			}()
			testwait.Until(t, "a daemon to be started", func() bool { return s.daemonStarts() == 1 })
			close(release)
			if err := <-sent; err != nil {
				t.Fatalf("the message was not delivered: %v", err)
			}
			s.cfg.Roster.Refresh()
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.starts != 1 || !slices.Equal(s.arrived, []string{message}) {
				t.Fatalf("daemons started = %d, messages that arrived = %q; want one daemon and the message once", s.starts, s.arrived)
			}
		})
	}
}
