package hub

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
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

func TestBootResumeCandidatesSelectsCrashedStoredDaemonsOnly(t *testing.T) {
	crashed, live, superseded, gone := hubtest.SessionID(t), hubtest.SessionID(t), hubtest.SessionID(t), hubtest.SessionID(t)
	listing := []hubcore.LiveEntry{
		{Entry: rendezvous.Entry{PID: 10}, SessionID: crashed, Crashed: true},
		{Entry: rendezvous.Entry{PID: 20}, SessionID: live},
		{Entry: rendezvous.Entry{PID: 31}, SessionID: superseded, Crashed: true},
	}
	got := bootResumeCandidates([]hubcore.LiveSessionRow{
		{SessionID: crashed, PID: 10},
		{SessionID: live, PID: 20},
		{SessionID: superseded, PID: 30},
		{SessionID: gone, PID: 40},
	}, listing)
	want := []hubcore.LiveSessionRow{{SessionID: crashed, PID: 10}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("bootResumeCandidates = %+v, want %+v", got, want)
	}
}

func TestResumeKilledBootSessionsResumesTheDaemonThatDiedWithTheHub(t *testing.T) {
	root := t.TempDir()
	workingDir := t.TempDir()
	runDir := filepath.Join(root, "run")
	stateDir := filepath.Join(root, "projects", "project-8290-0000000000")
	sessionID := buildRPCSessionWithWorkingDir(t, stateDir, hubtest.SessionID(t), workingDir)

	// The daemon that died with the hub: its rendezvous file names a
	// process that has exited, so the roster publishes the session crashed.
	deadPID := exitedPID(t)
	writeRendezvous(t, runDir, stubDaemonEntry(sessionID, workingDir, deadPID))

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
	if live, ok := roster.Find(survivorID); !ok || live.Crashed {
		t.Fatalf("fixture did not publish a live row for the surviving daemon: (%+v, %v)", live, ok)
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
	}, nil)

	if spawnCalls != 1 {
		t.Fatalf("replacement spawns=%d, want 1 (only the daemon that died with the hub)", spawnCalls)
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
	writeRendezvous(t, runDir, stubDaemonEntry(sessionA, workingDir, deadA))
	writeRendezvous(t, runDir, stubDaemonEntry(sessionB, workingDir, deadB))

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
	}, nil)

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
