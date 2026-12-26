package hub

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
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
		{name: "goes on after a clear", before: func(t *testing.T, s *crashedSession, _ *WebServer, _ *appwire.Client) {
			s.goesOnAfterAClear(t)
		}, starts: 1},
		{name: "goes on after a clear, archived by its row", before: func(t *testing.T, s *crashedSession, web *WebServer, _ *appwire.Client) {
			if err := web.cfg.Archive.Set("", "session", s.goesOnAfterAClear(t), true, time.Now()); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "deleted", before: func(t *testing.T, s *crashedSession, web *WebServer, _ *appwire.Client) {
			projectID, _ := stateDirProjectID(s.files.stateDir)
			if _, err := web.cfg.DeletionStore.BeginSession(projectID, hubcore.DeletionTarget{Ref: s.ref, ThreadID: s.files.meta.ID}); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "cleared", before: func(t *testing.T, s *crashedSession, _ *WebServer, _ *appwire.Client) {
			replacement, err := identifier.NewSessionID()
			if err != nil {
				t.Fatal(err)
			}
			s.saveMeta(t, schema.SessionMeta{ID: replacement, WorkspaceRef: s.ref})
		}},
		{name: "ACP", before: func(t *testing.T, s *crashedSession, _ *WebServer, _ *appwire.Client) {
			meta := s.files.meta
			meta.ACPHarness = "codex"
			s.saveMeta(t, meta)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCrashedSession(t, false, time.Minute)
			hub, web := newHubRPCTestServerWithWeb(t, s.cfg)
			defer hub.Close()
			tc.before(t, s, web, dialHubRPCInitialized(t, hub))
			ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
			defer cancel()
			web.crashRestarts.restart(ctx, s.gone(!tc.clean))
			if ctx.Err() != nil {
				t.Fatal("the hub went on trying to start the session")
			}
			if got := s.daemonStarts(); got != tc.starts {
				t.Fatalf("the hub started %d daemons, want %d", got, tc.starts)
			}
		})
	}
}

// goesOnAfterAClear makes the crashed session the one that answers for a
// conversation another session opened, and returns the opened session's ID,
// which the conversation's row keeps.
func (s *crashedSession) goesOnAfterAClear(t *testing.T) string {
	t.Helper()
	opened, err := identifier.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	s.first.WorkspaceRef = localAppRef(opened)
	meta := s.files.meta
	meta.WorkspaceRef = s.first.WorkspaceRef
	s.saveMeta(t, meta)
	return opened
}

// saveMeta puts a session's saved record in front of the hub.
func (s *crashedSession) saveMeta(t *testing.T, meta schema.SessionMeta) {
	t.Helper()
	if err := schema.SaveSessionMeta(s.files.stateDir, meta); err != nil {
		t.Fatal(err)
	}
	if _, err := s.cfg.Past.Rebuild(); err != nil {
		t.Fatal(err)
	}
}

// A session stays stopped after a person's stop that found no daemon, and after
// its last restart. A person's resume ends both.
func TestAResumeLetsACrashedSessionRestartAgain(t *testing.T) {
	for _, tc := range []struct {
		name string
		stay func(t *testing.T, s *crashedSession, web *WebServer, client *appwire.Client)
	}{
		{"after a person's stop", func(t *testing.T, s *crashedSession, _ *WebServer, client *appwire.Client) {
			if err := client.ThreadShutdown(t.Context(), appwire.ThreadShutdownParams{Ref: s.ref}); err != nil {
				t.Fatalf("ThreadShutdown: %v", err)
			}
		}},
		{"after its last restart", func(t *testing.T, s *crashedSession, web *WebServer, _ *appwire.Client) {
			id, locks := s.files.meta.ID, web.cfg.ResumeLocks
			input, err := web.crashRestarts.inputToRun(t.Context(), id)
			if err != nil || len(input) == 0 {
				t.Fatalf("input to run = %v, %v", input, err)
			}
			for _, ok := locks.NextCrashRestart(id, input); ok; _, ok = locks.NextCrashRestart(id, input) {
				locks.NoteCrashRestarted(id)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCrashedSession(t, false, time.Minute)
			hub, web := s.startHub()
			defer hub.Close()
			client := dialHubRPCInitialized(t, hub)
			tc.stay(t, s, web, client)
			web.crashRestarts.restart(t.Context(), s.gone(true))
			if got := s.daemonStarts(); got != 0 {
				t.Fatalf("the hub started %d daemons, want none before the resume", got)
			}
			if err := client.Request(t.Context(), appwire.MethodThreadResume, appwire.ThreadResumeParams{Ref: s.ref}, nil); err != nil {
				t.Fatalf("ThreadResume: %v", err)
			}
			s.die()
			testwait.Until(t, "the hub to start the session again", s.served)
			if got := s.daemonStarts(); got != 2 {
				t.Fatalf("daemons started = %d, want the resumed one and the one after its crash", got)
			}
		})
	}
}

// The hub alone knows of a Stop that found no daemon, and nobody has to resume
// the session through it: a daemon that runs again and takes a later message
// from a person ends that Stop. Taking anything else does not.
func TestAMessageADaemonTookEndsTheHoldOnACrashedSession(t *testing.T) {
	text := []appwire.InputItem{{Type: "text", Text: "carry on"}}
	for _, tc := range []struct {
		name    string
		message bool
		method  string
		params  func(s *crashedSession) any
	}{
		{"start", true, appwire.MethodTurnStart, func(s *crashedSession) any {
			return appwire.TurnStartParams{Ref: s.ref, ExpectedInstanceID: s.files.meta.ID, ClientMutationID: "later", Input: text}
		}},
		{"queue", true, appwire.MethodTurnQueue, func(s *crashedSession) any {
			return appwire.TurnQueueParams{Ref: s.ref, ExpectedInstanceID: s.files.meta.ID, ClientMutationID: "later", Input: text}
		}},
		{"steer", true, appwire.MethodTurnSteer, func(s *crashedSession) any {
			return appwire.TurnSteerParams{Ref: s.ref, ExpectedInstanceID: s.files.meta.ID, ClientMutationID: "later", Input: text}
		}},
		{"waiting messages sent now", true, appwire.MethodTurnDrainAsSteer, func(s *crashedSession) any {
			return appwire.TurnDrainAsSteerParams{Ref: s.ref, ExpectedInstanceID: s.files.meta.ID, ClientMutationID: "later"}
		}},
		{"one waiting message sent now", true, appwire.MethodTurnPromoteQueuedAsSteer, func(s *crashedSession) any {
			return appwire.TurnPromoteQueuedAsSteerParams{Ref: s.ref, ExpectedInstanceID: s.files.meta.ID, ClientMutationID: "later", ExpectedEntryID: "queue_1"}
		}},
		{"compaction", false, appwire.MethodThreadCompactStart, func(s *crashedSession) any {
			return appwire.ThreadCompactStartParams{Ref: s.ref}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCrashedSession(t, false, time.Minute)
			hub, web := newHubRPCTestServerWithWeb(t, s.cfg)
			defer hub.Close()
			client := dialHubRPCInitialized(t, hub)
			id := s.files.meta.ID
			stop := appwire.TurnInterruptParams{Ref: s.ref, ExpectedInstanceID: id, ClientMutationID: "stop"}
			if err := client.Request(t.Context(), appwire.MethodTurnInterrupt, stop, nil); err == nil {
				t.Fatal("a Stop was answered while no daemon ran")
			}
			s.serve(s.first.PID + 1)
			s.cfg.Roster.Refresh()
			if !web.cfg.ResumeLocks.CrashRestartHeld(id) {
				t.Fatal("a daemon that came up by itself ended the Stop")
			}
			if err := client.Request(t.Context(), tc.method, tc.params(s), nil); err != nil {
				t.Fatalf("%s: %v", tc.method, err)
			}
			if held := web.cfg.ResumeLocks.CrashRestartHeld(id); held == tc.message {
				t.Fatalf("the session is held stopped = %v, want %v", held, !tc.message)
			}
		})
	}
}

// restarterInBubble is a restarter over s's files for a synctest bubble, whose
// logger counts the warnings in warned.
func (s *crashedSession) restarterInBubble(warned *atomic.Int32) *crashRestarter {
	cfg := s.cfg
	cfg.Roster = hubcore.NewRoster(s.files.runDir, s).SetProcessAlive(s.isAlive)
	cfg.ResumeLocks = hubcore.NewResumeLocks()
	cfg.Log = slog.New(warningCounter{slog.DiscardHandler, warned})
	return newCrashRestarter(cfg, appsource.NewRegistry())
}

type warningCounter struct {
	slog.Handler
	warned *atomic.Int32
}

func (warningCounter) Enabled(context.Context, slog.Level) bool { return true }

func (h warningCounter) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h warningCounter) Handle(_ context.Context, record slog.Record) error {
	if record.Level >= slog.LevelWarn {
		h.warned.Add(1)
	}
	return nil
}

// A start that fails ran nothing, so the hub goes on trying, more and more
// rarely, and says so once.
func TestAFailedRestartIsTriedUntilNothingIsLeftToStart(t *testing.T) {
	s := newCrashedSession(t, false, time.Minute)
	synctest.Test(t, func(t *testing.T) {
		var warned atomic.Int32
		restarter := s.restarterInBubble(&warned)
		want := []time.Duration{0, time.Second, 3 * time.Second, 7 * time.Second, 15 * time.Second, 31 * time.Second, 61 * time.Second, 91 * time.Second, 121 * time.Second}
		begun := time.Now()
		var tries []time.Duration
		s.launch = func(context.Context) error {
			tries = append(tries, time.Since(begun))
			if len(tries) == len(want) {
				restarter.cfg.ResumeLocks.HoldCrashRestart(s.files.meta.ID, true)
			}
			return errors.New("process exited before rendezvous")
		}
		restarter.restart(t.Context(), s.gone(true))
		if !slices.Equal(tries, want) {
			t.Fatalf("the hub tried after %v, want %v", tries, want)
		}
		if got := warned.Load(); got != 1 {
			t.Fatalf("the hub warned %d times of one session that did not start", got)
		}
	})
}

// A journal the disk refuses to give may be readable later.
func TestACrashedSessionWhoseJournalCannotBeReadIsTriedAgain(t *testing.T) {
	s := newCrashedSession(t, false, time.Minute)
	journal, aside := s.files.journalPath(), filepath.Join(t.TempDir(), "journal")
	if err := os.Rename(journal, aside); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(journal, 0o700); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		var warned atomic.Int32
		restarter := s.restarterInBubble(&warned)
		s.launch = func(context.Context) error {
			restarter.cfg.ResumeLocks.HoldCrashRestart(s.files.meta.ID, true)
			return errors.New("process exited before rendezvous")
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			restarter.restart(t.Context(), s.gone(true))
		}()
		time.Sleep(time.Minute)
		synctest.Wait()
		if got := s.daemonStarts(); got != 0 {
			t.Fatalf("the hub started %d daemons without knowing what they are for", got)
		}
		if err := os.Remove(journal); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(aside, journal); err != nil {
			t.Fatal(err)
		}
		<-done
		if got := s.daemonStarts(); got != 1 {
			t.Fatalf("the hub started %d daemons once the journal could be read, want 1", got)
		}
	})
}

// The hub starts a few crashed sessions at a time. One that waits for its turn
// is not started against what a person did to it meanwhile.
func TestACrashedSessionWaitsForItsTurn(t *testing.T) {
	for _, tc := range []struct {
		name      string
		meanwhile func(t *testing.T, cfg hubcore.WebConfig, id string)
		starts    int
	}{
		{"untouched", func(*testing.T, hubcore.WebConfig, string) {}, 1},
		{"stopped by a person", func(_ *testing.T, cfg hubcore.WebConfig, id string) {
			cfg.ResumeLocks.HoldCrashRestart(id, true)
		}, 0},
		{"archived", func(t *testing.T, cfg hubcore.WebConfig, id string) {
			if err := cfg.Archive.Set("", "session", id, true, time.Now()); err != nil {
				t.Fatal(err)
			}
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCrashedSession(t, false, time.Minute)
			// The store keeps its connection once it finds the file there.
			if err := s.cfg.Archive.Set("", "session", "another", false, time.Now()); err != nil {
				t.Fatal(err)
			}
			if _, err := s.cfg.Archive.Decisions(); err != nil {
				t.Fatal(err)
			}
			synctest.Test(t, func(t *testing.T) {
				restarter := s.restarterInBubble(new(atomic.Int32))
				s.launch = func(context.Context) error {
					restarter.cfg.ResumeLocks.HoldCrashRestart(s.files.meta.ID, true)
					return errors.New("process exited before rendezvous")
				}
				for range maxCrashRestartsAtOnce {
					restarter.starts <- struct{}{}
				}
				done := make(chan struct{})
				go func() {
					defer close(done)
					restarter.restart(t.Context(), s.gone(true))
				}()
				synctest.Wait()
				if got := s.daemonStarts(); got != 0 {
					t.Fatalf("the hub started %d daemons beyond the %d it starts at a time", got, maxCrashRestartsAtOnce)
				}
				tc.meanwhile(t, restarter.cfg, s.files.meta.ID)
				<-restarter.starts
				<-done
				if got := s.daemonStarts(); got != tc.starts {
					t.Fatalf("the hub started %d daemons, want %d", got, tc.starts)
				}
			})
		})
	}
}

type midTurnCrashSnapshotAdapter struct {
	capture func()
}

func (a *midTurnCrashSnapshotAdapter) Name() string { return "openai" }

func (a *midTurnCrashSnapshotAdapter) Complete(context.Context, llm.Request) (llm.Response, error) {
	if a.capture != nil {
		a.capture()
	}
	return llm.Response{}, context.Canceled
}

func (a *midTurnCrashSnapshotAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func copyCrashSnapshotTree(dstRoot, srcRoot string) error {
	return filepath.WalkDir(srcRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if strings.Contains(d.Name(), ".tmp-") {
			return nil
		}
		rel, err := filepath.Rel(srcRoot, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dstRoot, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o600)
	})
}

func newMidTurnUnfinishedFixture(t *testing.T, withQueuedFollowUp bool) *unfinishedInputFixture {
	t.Helper()
	const project = "project-midturn-0000000000"
	running := t.TempDir()
	crashed := t.TempDir()
	turnCtx, cancelTurn := context.WithCancel(t.Context())
	defer cancelTurn()

	client := llm.NewClient()
	client.Register(&midTurnCrashSnapshotAdapter{
		capture: func() {
			if err := copyCrashSnapshotTree(crashed, running); err != nil {
				t.Errorf("copy mid-turn crash snapshot: %v", err)
			}
			cancelTurn()
		},
	})
	client.Register(&retirementNamerAdapter{})

	sess, err := agent.NewSession(
		client,
		provider.WithCheapModel(provider.NewOpenAIProfile("gpt-5.2"), retirementNamerProvider+"/namer"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		agent.SessionConfig{StateDir: filepath.Join(running, "projects", project), Sandbox: "off"},
	)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })

	ref := localAppRef(sess.ID())
	if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		Ref: ref, ClientMutationID: unfinishedStartID, Input: []appwire.InputItem{{Type: "text", Text: "mid-turn message"}},
	}); err != nil {
		t.Fatalf("accept start: %v", err)
	}
	if withQueuedFollowUp {
		if _, err := sess.AcceptClientMutationQueue(appwire.TurnQueueParams{
			Ref: ref, ClientMutationID: unfinishedQueueID, Input: []appwire.InputItem{{Type: "text", Text: "queued behind mid-turn"}},
		}); err != nil {
			t.Fatalf("accept queue: %v", err)
		}
	}
	_, _, _ = sess.ProcessClientMutationStart(turnCtx, nil)

	return &unfinishedInputFixture{
		t: t, root: crashed, stateDir: filepath.Join(crashed, "projects", project), runDir: t.TempDir(), meta: sess.Meta(),
		prober: fakeProber{shouldFail: true},
	}
}

// Re-executing an already-started turn after a crash can repeat side-effectful
// tool calls, so unattended crash restart of an interrupted turn requires the
// explicit resume_killed_sessions_on_boot opt-in, while unstarted accepted
// input still runs without it.
func TestACrashedSessionMidTurnHonorsResumeKilledSessionsOnBoot(t *testing.T) {
	for _, tc := range []struct {
		name           string
		midTurn        bool
		queuedFollowUp bool
		optIn          bool
		wantStarts     int
	}{
		{name: "mid-turn alone with opt-in disabled", midTurn: true, optIn: false, wantStarts: 0},
		{name: "mid-turn with queued follow-up and opt-in disabled", midTurn: true, queuedFollowUp: true, optIn: false, wantStarts: 0},
		{name: "mid-turn alone with opt-in enabled", midTurn: true, optIn: true, wantStarts: 1},
		{name: "mid-turn with queued follow-up and opt-in enabled", midTurn: true, queuedFollowUp: true, optIn: true, wantStarts: 1},
		{name: "unstarted accepted messages with opt-in disabled", midTurn: false, optIn: false, wantStarts: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newCrashedSession(t, false, time.Minute)
			if tc.midTurn {
				f := newMidTurnUnfinishedFixture(t, tc.queuedFollowUp)
				s.files = f
				id, workingDir := f.meta.ID, f.meta.EnvInfo.WorkingDir
				s.ref = localAppRef(id)
				indexPastTranscriptForTest(t, f.stateDir, id)
				s.first = stubDaemonEntry(id, workingDir, exitedPID(t))
				s.first.StartedAt = time.Now().Add(-time.Minute)
				writeRendezvous(t, f.runDir, s.first)
				roster := hubcore.NewRoster(f.runDir, s).SetProcessAlive(s.isAlive)
				roster.Refresh()
				s.cfg.RunDir = f.runDir
				s.cfg.Roster = roster
				s.cfg.Past = newRebuiltPastIndex(t, filepath.Join(f.root, "projects", "*"))
			}
			s.cfg.ResumeKilledSessionsOnBoot = tc.optIn

			hub, web := newHubRPCTestServerWithWeb(t, s.cfg)
			defer hub.Close()
			ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
			defer cancel()
			web.crashRestarts.restart(ctx, s.gone(true))
			if ctx.Err() != nil {
				t.Fatal("the hub went on trying to start the session")
			}
			if got := s.daemonStarts(); got != tc.wantStarts {
				t.Fatalf("the hub started %d daemons, want %d", got, tc.wantStarts)
			}
		})
	}
}
