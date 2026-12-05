package hub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/rendezvous"
)

// selectiveProber confirms only one PID, so a fixture can hold one live row
// beside rows whose probe fails.
type selectiveProber struct {
	okPID int
}

func (p selectiveProber) Probe(entry rendezvous.Entry) hubcore.ProbeResult {
	if entry.PID == p.okPID {
		return hubcore.ProbeResult{SessionID: entry.SessionID, Status: appwire.ThreadStatusIdle, OK: true}
	}
	return hubcore.ProbeResult{}
}

// stubDaemonEntry is a rendezvous record whose endpoint answers nothing; the
// fixture's prober decides whether the roster publishes it live or crashed.
func stubDaemonEntry(sessionID, workingDir string, pid int) rendezvous.Entry {
	return rendezvous.Entry{
		PID:          pid,
		Protocol:     appwire.ProtocolVersion,
		Endpoint:     "ws://127.0.0.1:1/unreachable",
		SourceID:     appwire.LocalSourceID,
		ThreadID:     sessionID,
		SessionID:    sessionID,
		WorkspaceRef: appwire.Ref{SourceID: appwire.LocalSourceID, ThreadID: sessionID}.String(),
		WorkingDir:   workingDir,
		StartedAt:    time.Now().UTC().Add(-time.Minute),
	}
}

// answeringReplacementDaemon runs one replacement daemon a resume's spawn
// can hand back, and returns the rendezvous entry that names it.
func answeringReplacementDaemon(t *testing.T, sessionID, workingDir string, pid int) rendezvous.Entry {
	t.Helper()
	daemon := appserver.NewServer(appserver.ServerConfig{ServerName: "daemon", SourceID: appwire.LocalSourceID})
	appserver.HandleTyped(daemon.Router(), appwire.MethodThreadRead, func(context.Context, appwire.ThreadReadParams) (appwire.ThreadReadResponse, error) {
		return appwire.ThreadReadResponse{Thread: liveProjectThread(sessionID, workingDir)}, nil
	})
	server := httptest.NewServer(http.HandlerFunc(daemon.ServeWebSocket))
	t.Cleanup(server.Close)
	return rendezvous.Entry{
		PID:          pid,
		Protocol:     appwire.ProtocolVersion,
		Endpoint:     "ws" + strings.TrimPrefix(server.URL, "http"),
		SourceID:     appwire.LocalSourceID,
		ThreadID:     sessionID,
		SessionID:    sessionID,
		WorkspaceRef: appwire.Ref{SourceID: appwire.LocalSourceID, ThreadID: sessionID}.String(),
		WorkingDir:   workingDir,
		StartedAt:    time.Now().UTC(),
	}
}

// TestBootResumeCandidatesMatchesDaemonsThisBootFindsGone pins the live-set
// rule: a stored row resumes when this boot can prove its daemon gone — a
// leftover rendezvous file whose process the verifier says is not the daemon,
// or no leftover at all with the session absent from the listing (the
// SIGTERM-at-hub-death class). A live daemon in the listing, and a daemon the
// verifier vouches for, never resume.
func TestBootResumeCandidatesMatchesDaemonsThisBootFindsGone(t *testing.T) {
	reclaimed, hardKilled, vouched, replaced, cleanExit, tookPID := hubtest.SessionID(t), hubtest.SessionID(t), hubtest.SessionID(t), hubtest.SessionID(t), hubtest.SessionID(t), hubtest.SessionID(t)
	otherSession := hubtest.SessionID(t)
	rows := []hubcore.LiveSessionRow{
		{SessionID: reclaimed, PID: 10},
		{SessionID: hardKilled, PID: 20},
		{SessionID: vouched, PID: 30},
		{SessionID: replaced, PID: 40},
		{SessionID: cleanExit, PID: 50},
		{SessionID: tookPID, PID: 60},
	}
	entries := []rendezvous.Entry{
		stubDaemonEntry(reclaimed, "", 10),
		stubDaemonEntry(hardKilled, "", 20),
		stubDaemonEntry(vouched, "", 30),
		stubDaemonEntry(otherSession, "", 60),
	}
	// The listing post-refresh: hardKilled keeps its crashed row (a fresh
	// crash), vouched is published crashed too, and a live replacement
	// serves replaced. reclaimed's file was already retention-reclaimed and
	// cleanExit never left one, so neither is listed.
	listing := []hubcore.LiveEntry{
		{PID: 20, SessionID: hardKilled, Crashed: true},
		{PID: 30, SessionID: vouched, Crashed: true},
		{PID: 41, SessionID: replaced},
	}
	gone := map[int]bool{10: true, 20: true, 30: false}
	got := bootResumeCandidates(rows, entries, listing, func(entry rendezvous.Entry) bool {
		return gone[entry.PID]
	})
	want := []hubcore.LiveSessionRow{
		{SessionID: cleanExit, PID: 50},
		{SessionID: reclaimed, PID: 10},
		{SessionID: hardKilled, PID: 20},
		{SessionID: tookPID, PID: 60},
	}
	sort.Slice(want, func(i, j int) bool { return want[i].SessionID < want[j].SessionID })
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("bootResumeCandidates = %+v, want %+v", got, want)
	}
}

// TestResumeKilledBootSessionsResumesTheHardKilledDaemon covers the leftover
// file class: the rendezvous file survived the daemon, the verifier says the
// process is gone, and the resume replaces the dead owner.
func TestResumeKilledBootSessionsResumesTheHardKilledDaemon(t *testing.T) {
	root := t.TempDir()
	workingDir := t.TempDir()
	runDir := filepath.Join(root, "run")
	stateDir := filepath.Join(root, "projects", "project-8290-0000000000")
	sessionID := buildRPCSessionWithWorkingDir(t, stateDir, hubtest.SessionID(t), workingDir)

	deadPID := exitedPID(t)
	deadEntry := stubDaemonEntry(sessionID, workingDir, deadPID)
	writeRendezvous(t, runDir, deadEntry)

	// A second session whose daemon survived the restart: its live-set row
	// must not resume it.
	survivorID := hubtest.SessionID(t)
	survivorPID := deadPID + 100
	writeRendezvous(t, runDir, stubDaemonEntry(survivorID, workingDir, survivorPID))

	roster := hubcore.NewRoster(runDir, selectiveProber{okPID: survivorPID})
	roster.SetProcessAlive(func(pid int) bool { return pid == survivorPID })
	roster.Refresh()
	if live, ok := roster.Find(sessionID); !ok || !live.Crashed {
		t.Fatalf("fixture did not publish a crashed row for the dead daemon: (%+v, %v)", live, ok)
	}

	replacement := answeringReplacementDaemon(t, sessionID, workingDir, deadPID+1000)
	spawnCalls := 0
	spawner := &fakeRPCSpawner{resume: func(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
		spawnCalls++
		if req.SessionID != sessionID {
			t.Fatalf("replacement resume session=%q, want %q", req.SessionID, sessionID)
		}
		writeRendezvous(t, runDir, replacement)
		return replacement, nil
	}}
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	cfg := hubcore.WebConfig{
		RunDir:      runDir,
		Roster:      roster,
		Spawner:     spawner,
		Past:        past,
		ResumeLocks: hubcore.NewResumeLocks(),
	}

	resumeKilledBootSessions(t.Context(), cfg, newHubSourceRegistry(cfg), []hubcore.LiveSessionRow{
		{SessionID: sessionID, PID: deadPID},
		{SessionID: survivorID, PID: survivorPID},
	}, []rendezvous.Entry{deadEntry}, func(entry rendezvous.Entry) bool {
		return entry.PID == deadPID
	}, nil)

	if spawnCalls != 1 {
		t.Fatalf("replacement spawns=%d, want 1 (only the daemon that died with the hub)", spawnCalls)
	}
	if live, ok := liveDaemonForThread(roster, sessionID); !ok || live.PID != replacement.PID {
		t.Fatalf("live owner after boot resume=(pid %d, ok %v), want the replacement pid %d", live.PID, ok, replacement.PID)
	}
}

// TestResumeKilledBootSessionsResumesTheDaemonThatExitedAtHubDeath covers the
// knob's primary scenario: a supervised restart SIGTERMs every daemon in the
// cgroup, each tears down cleanly and removes its rendezvous file, and the
// sessions sit exited with no roster row at the next boot. The live-set rows
// are the only evidence they were live, so they resume through the sweep.
func TestResumeKilledBootSessionsResumesTheDaemonThatExitedAtHubDeath(t *testing.T) {
	root := t.TempDir()
	workingDir := t.TempDir()
	runDir := filepath.Join(root, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(root, "projects", "project-8292-0000000000")
	sessionID := buildRPCSessionWithWorkingDir(t, stateDir, hubtest.SessionID(t), workingDir)

	roster := hubcore.NewRoster(runDir, failedRPCProber{})
	roster.Refresh()
	if _, ok := roster.Find(sessionID); ok {
		t.Fatal("fixture expected no roster row for the cleanly exited session")
	}

	replacement := answeringReplacementDaemon(t, sessionID, workingDir, 4242)
	spawnCalls := 0
	spawner := &fakeRPCSpawner{resume: func(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
		spawnCalls++
		writeRendezvous(t, runDir, replacement)
		return replacement, nil
	}}
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	cfg := hubcore.WebConfig{
		RunDir:      runDir,
		Roster:      roster,
		Spawner:     spawner,
		Past:        past,
		ResumeLocks: hubcore.NewResumeLocks(),
	}

	resumeKilledBootSessions(t.Context(), cfg, newHubSourceRegistry(cfg), []hubcore.LiveSessionRow{
		{SessionID: sessionID, PID: 108084},
	}, nil, func(rendezvous.Entry) bool { return true }, func(format string, args ...any) {
		t.Logf(format, args...)
	})

	if spawnCalls != 1 {
		t.Fatalf("replacement spawns=%d, want 1 (the session that exited when the hub was killed)", spawnCalls)
	}
	if live, ok := liveDaemonForThread(roster, sessionID); !ok || live.PID != replacement.PID {
		t.Fatalf("live owner after boot resume=(pid %d, ok %v), want the replacement pid %d", live.PID, ok, replacement.PID)
	}
}

func TestResumeKilledBootSessionsContinuesPastAFailedResume(t *testing.T) {
	root := t.TempDir()
	workingDir := t.TempDir()
	runDir := filepath.Join(root, "run")
	stateDir := filepath.Join(root, "projects", "project-8291-0000000000")
	sessionA := buildRPCSessionWithWorkingDir(t, stateDir, hubtest.SessionID(t), workingDir)
	sessionB := buildRPCSessionWithWorkingDir(t, stateDir, hubtest.SessionID(t), workingDir)
	deadA, deadB := exitedPID(t), exitedPID(t)
	entryA := stubDaemonEntry(sessionA, workingDir, deadA)
	entryB := stubDaemonEntry(sessionB, workingDir, deadB)
	writeRendezvous(t, runDir, entryA)
	writeRendezvous(t, runDir, entryB)

	roster := hubcore.NewRoster(runDir, failedRPCProber{})
	roster.SetProcessAlive(func(int) bool { return false })
	roster.Refresh()

	var spawnCalls int
	var failedSession string
	deads := map[string]int{sessionA: deadA, sessionB: deadB}
	spawner := &fakeRPCSpawner{resume: func(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
		spawnCalls++
		if spawnCalls == 1 {
			failedSession = req.SessionID
			return rendezvous.Entry{}, context.DeadlineExceeded
		}
		replacement := answeringReplacementDaemon(t, req.SessionID, workingDir, deads[req.SessionID]+1000)
		writeRendezvous(t, runDir, replacement)
		return replacement, nil
	}}
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	cfg := hubcore.WebConfig{
		RunDir:      runDir,
		Roster:      roster,
		Spawner:     spawner,
		Past:        past,
		ResumeLocks: hubcore.NewResumeLocks(),
	}

	resumeKilledBootSessions(t.Context(), cfg, newHubSourceRegistry(cfg), []hubcore.LiveSessionRow{
		{SessionID: sessionA, PID: deadA},
		{SessionID: sessionB, PID: deadB},
	}, []rendezvous.Entry{entryA, entryB}, func(rendezvous.Entry) bool { return true }, nil)

	if spawnCalls != 2 {
		t.Fatalf("replacement spawns=%d, want 2 (a failed first resume must not stop the sweep)", spawnCalls)
	}
	if failedSession == "" {
		t.Fatal("no resume was attempted")
	}
	succeeded := sessionB
	if failedSession == sessionB {
		succeeded = sessionA
	}
	if live, ok := liveDaemonForThread(roster, succeeded); !ok || live.Crashed {
		t.Fatalf("the session after the failed one was not resumed: (%+v, %v)", live, ok)
	}
	if live, ok := liveDaemonForThread(roster, failedSession); ok && !live.Crashed {
		t.Fatalf("the failed resume left a live daemon behind: (%+v)", live)
	}
}

// A roster refresh that observes a daemon's departure while the hub itself is
// shutting down must not rewrite the live-set: a supervised restart SIGTERMs
// the hub and every daemon at once, and a departure observed in that window is
// exactly the death the next boot's sweep must adjudicate, not one the dying
// hub settles by erasing the row.
func TestMaintainLiveSessionsFreezesWhenShutdownBegins(t *testing.T) {
	stateRoot := t.TempDir()
	store := hubcore.NewLiveSessionsStore(stateRoot)
	session := hubtest.SessionID(t)
	if err := store.Replace([]hubcore.LiveSessionRow{{SessionID: session, PID: 10}}); err != nil {
		t.Fatalf("seed the live-set: %v", err)
	}
	// The roster's listing no longer holds the daemon.
	roster := hubcore.NewRosterWithEntries()

	shutdown, cancel := context.WithCancel(context.Background())
	cancel()
	r := &hubRuntime{roster: roster, liveSessions: store, lifetime: shutdown}
	r.maintainLiveSessions()

	rows, err := store.Snapshot()
	if err != nil {
		t.Fatalf("snapshot the frozen live-set: %v", err)
	}
	if len(rows) != 1 || rows[0].SessionID != session {
		t.Fatalf("live-set after a shutdown-time refresh = %+v, want the recorded row kept", rows)
	}

	// While the hub is running, the same departure is recorded: a crash the
	// running hub watches leaves the live-set, which is what lets the next
	// boot tell it from a daemon that died with the hub.
	running := &hubRuntime{roster: roster, liveSessions: store}
	running.maintainLiveSessions()

	rows, err = store.Snapshot()
	if err != nil {
		t.Fatalf("snapshot the rewritten live-set: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("live-set after a running-hub refresh = %+v, want the departed session gone", rows)
	}
}

// The recording side of the live-set is production wiring, not just a tested
// method: the roster's change hook — the one wireNavigationInvalidation
// registers — must record a daemon that appears live, or the replacement hub
// boots to a live-set that names nothing. This drives the real registration
// over a real roster and web server; only daemon liveness is faked, through
// the same prober the sweep tests use, because the wiring under test is the
// hook, not the probe.
func TestRosterChangeHookRecordsLiveSessions(t *testing.T) {
	root := t.TempDir()
	runDir := filepath.Join(root, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	stateRoot := filepath.Join(root, "hub")
	session := hubtest.SessionID(t)
	entry := answeringReplacementDaemon(t, session, t.TempDir(), 4242)
	writeRendezvous(t, runDir, entry)

	roster := hubcore.NewRoster(runDir, selectiveProber{okPID: entry.PID})
	past := newRebuiltPastIndex(t, filepath.Join(root, "projects", "*"))
	cfg := hubcore.WebConfig{
		RunDir:      runDir,
		Roster:      roster,
		Spawner:     &fakeRPCSpawner{},
		Past:        past,
		ResumeLocks: hubcore.NewResumeLocks(),
	}
	hub, web := newHubRPCTestServerWithWeb(t, testWebConfig(t, cfg))
	defer hub.Close()

	store := hubcore.NewLiveSessionsStore(stateRoot)
	r := &hubRuntime{
		roster:       roster,
		past:         past,
		liveSessions: store,
		inputs:       &hubcore.InputsVersion{},
		archive:      hubcore.NewArchiveStore(filepath.Join(root, "archive.db")),
		favorite:     hubcore.NewFavoriteStore(filepath.Join(root, "favorite.db")),
		remoteCache:  &hubcore.RemoteThreadCache{},
		pinSections:  hubcore.NewPinSectionStore(filepath.Join(root, "pins.db")),
		sessionSeen:  hubcore.NewSessionSeenStore(filepath.Join(root, "seen.db")),
	}
	r.wireNavigationInvalidation(web)

	// The daemon appears: the publication must fire the registered hook and
	// the hook must record it.
	roster.Refresh()

	rows, err := store.Snapshot()
	if err != nil {
		t.Fatalf("snapshot the live-set: %v", err)
	}
	if len(rows) != 1 || rows[0].SessionID != session || rows[0].PID != entry.PID {
		t.Fatalf("live-set after the daemon appeared = %+v, want the live daemon's session and PID", rows)
	}
}
