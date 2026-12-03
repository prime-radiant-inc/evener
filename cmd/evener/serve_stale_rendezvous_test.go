package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"primeradiant.com/evener/rendezvous"
)

// reapedPID starts and reaps a short-lived process, returning a PID that no
// process owns any more.
func reapedPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatalf("reap stand-in process: %v", err)
	}
	return cmd.Process.Pid
}

// A cold-starting daemon removes only its own session's dead predecessors. A
// live PID and an unrelated session's entry are left for their own owners.
func TestReclaimStaleSessionEntriesRemovesOnlyDeadSessionPredecessors(t *testing.T) {
	runDir := t.TempDir()
	stalePID := reapedPID(t)
	otherPID := reapedPID(t)

	live := exec.Command("sleep", "60")
	if err := live.Start(); err != nil {
		t.Fatalf("start stand-in live daemon: %v", err)
	}
	t.Cleanup(func() { _ = live.Process.Kill(); _ = live.Wait() })

	own := rendezvous.Entry{PID: os.Getpid(), SessionID: "01OWN", ThreadID: "01OWN"}
	stale := rendezvous.Entry{PID: stalePID, SessionID: "01OWN", ThreadID: "01OWN", StartedAt: time.Now().Add(-time.Minute).UTC()}
	liveSameSession := rendezvous.Entry{PID: live.Process.Pid, SessionID: "01OWN", ThreadID: "01OWN", StartedAt: time.Now().UTC()}
	otherSession := rendezvous.Entry{PID: otherPID, SessionID: "02OTHER", ThreadID: "02OTHER", StartedAt: time.Now().Add(-time.Minute).UTC()}

	for _, entry := range []rendezvous.Entry{stale, liveSameSession, otherSession} {
		if _, err := rendezvous.Write(runDir, entry); err != nil {
			t.Fatalf("write rendezvous %d: %v", entry.PID, err)
		}
	}

	reclaimStaleSessionEntries(runDir, own, io.Discard)

	if _, err := os.Stat(filepath.Join(runDir, strconv.Itoa(stalePID)+".json")); !os.IsNotExist(err) {
		t.Fatalf("stale predecessor file still on disk: err=%v", err)
	}
	for _, entry := range []rendezvous.Entry{liveSameSession, otherSession} {
		if _, err := os.Stat(filepath.Join(runDir, strconv.Itoa(entry.PID)+".json")); err != nil {
			t.Fatalf("entry %d should have been left in place: %v", entry.PID, err)
		}
	}
}

// A resumed daemon reclaims its own session's defunct predecessor as part of
// starting up, through the same path a user's `evener serve --resume` takes.
func TestServeResumeReclaimsDefunctSessionPredecessor(t *testing.T) {
	installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
	stateDir := t.TempDir()
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	seedResumableSession(t, stateDir, sessionID, sessionID)

	runDir := t.TempDir()
	stale := rendezvous.Entry{
		PID:       reapedPID(t),
		SessionID: sessionID,
		ThreadID:  sessionID,
		StartedAt: time.Now().Add(-time.Minute).UTC(),
	}
	if _, err := rendezvous.Write(runDir, stale); err != nil {
		t.Fatalf("write defunct predecessor: %v", err)
	}

	deps := defaultServeDeps()
	deps.ensureConfigDirs = func() error { return nil }
	deps.seedMarketplaces = func(context.Context) error { return nil }
	var cancel context.CancelFunc
	deps.notifyContext = func(ctx context.Context, _ ...os.Signal) (context.Context, context.CancelFunc) {
		next, stop := context.WithCancel(ctx)
		cancel = stop
		return next, stop
	}
	deps.serveHTTP = func(*http.Server, net.Listener) error {
		cancel()
		return http.ErrServerClosed
	}

	if err := runServeWithDeps([]string{
		"--model", "openai/gpt-test",
		"--addr", "127.0.0.1:0",
		"--resume", sessionID,
		"--dir", t.TempDir(),
		"--state-dir", stateDir,
		"--run-dir", runDir,
	}, deps); err != nil {
		t.Fatalf("runServeWithDeps(resume): %v", err)
	}

	if _, err := os.Stat(filepath.Join(runDir, strconv.Itoa(stale.PID)+".json")); !os.IsNotExist(err) {
		t.Fatalf("resumed daemon left its defunct predecessor on disk: err=%v", err)
	}
}
