//go:build unix

package hub

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
)

// The boot resume sweep has to survive as startup wiring, not only as a
// tested function: a hub that starts with resume_killed_sessions_on_boot on,
// a live-set row left by the previous instance, and no rendezvous file at all
// (the supervised restart's SIGTERM teardown removes each daemon's own file)
// must resume that session through the real startup path, spawner included.
// The sweep unit tests cannot see this composition — the store read before
// the first roster refresh, and the launch that follows it — so this test
// drives runMain end to end and watches what the spawner execs.
func TestRunMainBootResumeRestoresTheSessionThePreviousHubLost(t *testing.T) {
	_, cfg, deps := newTraceMainTestDeps(t)
	cfg.ResumeKilledSessionsOnBoot = true
	deps.loadConfig = func(string, bool) (Config, error) { return cfg, nil }

	// A past session the resume can discover: a project dir under the state
	// glob, its session meta, and an empty transcript.
	session := hubtest.SessionID(t)
	stateDir := filepath.Join(filepath.Dir(cfg.StateGlob), "project-repo-0000000000")
	if err := os.MkdirAll(filepath.Join(stateDir, "sessions"), 0o755); err != nil {
		t.Fatalf("create the session dir: %v", err)
	}
	now := time.Unix(1700000000, 0).UTC()
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
		ID: session, ProfileID: "openai", Model: "gpt-5",
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: t.TempDir()},
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("seed the session meta: %v", err)
	}
	writer, err := transcript.NewWriter(
		filepath.Join(stateDir, "sessions", session+".transcript.jsonl"),
		transcript.Header{SessionID: session, CreatedAt: now, ProfileID: "openai", Model: "gpt-5"})
	if err != nil {
		t.Fatalf("seed the transcript: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close the seeded transcript: %v", err)
	}

	// The previous hub's live-set names the session; its daemon left no
	// rendezvous file behind.
	store := hubcore.NewLiveSessionsStore(cfg.HubStateRoot)
	if err := store.Replace([]hubcore.LiveSessionRow{{SessionID: session, PID: 999999}}); err != nil {
		t.Fatalf("seed the live-set: %v", err)
	}

	requireStartupSpawns(t, cfg, deps, session)
}

// A daemon that dies while no hub runs leaves its rendezvous file behind. The
// next hub starts the session when it still has accepted messages to run, also
// when the daemon was old enough for the first refresh to clear its file away.
func TestRunMainRestartsASessionThatCrashedWhileTheHubWasAway(t *testing.T) {
	for _, tc := range []struct {
		name string
		age  time.Duration
	}{
		{"daemon started today", time.Minute},
		{"daemon started days ago", 72 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, cfg, deps := newTraceMainTestDeps(t)
			f := newUnfinishedInputFixture(t)
			cfg.StateGlob = filepath.Join(f.root, "projects", "*")
			deps.loadConfig = func(string, bool) (Config, error) { return cfg, nil }
			left := stubDaemonEntry(f.meta.ID, f.meta.EnvInfo.WorkingDir, exitedPID(t))
			left.StartedAt = time.Now().Add(-tc.age)
			writeRendezvous(t, cfg.RunDir, left)

			requireStartupSpawns(t, cfg, deps, f.meta.ID)
		})
	}
}

// requireStartupSpawns starts the hub over a stub evener and fails unless the
// startup itself launches a daemon for session.
func requireStartupSpawns(t *testing.T, cfg Config, deps mainDeps, session string) {
	t.Helper()
	// The resume's credential gate checks the persisted profile's key
	// presence; nothing dials the provider — the stub daemon below never
	// leaves the machine.
	t.Setenv("OPENAI_API_KEY", "hermetic-boot-resume-key")

	// A stub evener: launch-check answers the wire contract, and serve
	// registers a rendezvous file so the resume completes, records its
	// arguments, and stays up a moment for any post-spawn probe. The marker
	// comes last because it ends the test: a hub that shuts down before the
	// daemon registers kills the shell, and a write the shell had already
	// forked would land while the test directories are being removed.
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-evener")
	marker := filepath.Join(dir, "serve-args")
	writeResumeFakeEvener(t, bin, "  mkdir -p \"$EVENER_RUN_DIR\"\n"+
		"  cat > \"$EVENER_RUN_DIR/$$.json\" <<EOF\n"+
		"{\"pid\":$$,\"address\":\"127.0.0.1:1\",\"started_at\":\"2999-01-01T00:00:00Z\"}\n"+
		"EOF\n"+
		"  printf '%s\\n' \"$@\" >> "+marker+"\n"+
		"  sleep 2\n"+
		"  exit 0\n")

	// Hold serve until the sweep has spawned (bounded: nothing about the
	// sweep is worth hanging a test on).
	deps.serve = func(context.Context, hubHTTPServer) error {
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			if args, readErr := os.ReadFile(marker); readErr == nil && strings.Contains(string(args), session) {
				return nil
			}
			time.Sleep(10 * time.Millisecond)
		}
		return nil
	}

	// runMain logs from its own goroutine and the boot-resume sweep logs
	// from a background one, so stderr needs the concurrency-safe sink the
	// package already uses for runMain tests.
	var stderr lockedBuffer
	if err := runMain([]string{"-addr", cfg.Addr, "-evener", bin}, &stderr, deps); err != nil {
		t.Fatalf("runMain: %v, stderr=%s", err, stderr.String())
	}
	args, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("startup spawned no daemon; stderr=%s", stderr.String())
	}
	if !strings.Contains(string(args), session) {
		t.Fatalf("startup's spawn args = %q, want session %s resumed; stderr=%s", args, session, stderr.String())
	}
}
