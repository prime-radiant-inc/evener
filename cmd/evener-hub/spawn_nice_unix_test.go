//go:build linux || darwin

package hub

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/launchconfig"
)

// startDaemonNiceChildProcess starts a real child the way the hub starts a
// daemon (its own session, so its pid is its process group) and returns its
// pid twice, for callers that report the child pid to the launcher.
func startDaemonNiceChildProcess() (int, int, error) {
	cmd := exec.Command("sleep", "300")
	cmd.SysProcAttr = daemonSysProcAttr()
	if err := cmd.Start(); err != nil {
		return 0, 0, err
	}
	return cmd.Process.Pid, cmd.Process.Pid, nil
}

// processNice reads pid's scheduling niceness. Linux's raw getpriority
// syscall (what syscall.Getpriority wraps) reports 20-nice; Darwin's reports
// the niceness itself.
func processNice(t *testing.T, pid int) int {
	t.Helper()
	prio, err := syscall.Getpriority(syscall.PRIO_PROCESS, pid)
	if err != nil {
		t.Fatalf("getpriority(%d): %v", pid, err)
	}
	if runtime.GOOS == "linux" {
		return 20 - prio
	}
	return prio
}

// raisableNice is the niceness an unprivileged process may set on the thread
// that launches a child: base, or one step above a hub that already runs at or
// past base, since lowering niceness needs CAP_SYS_NICE.
func raisableNice(t *testing.T, base int) int {
	t.Helper()
	if current := processNice(t, os.Getpid()); current >= base {
		if current >= maxDaemonNice {
			t.Skip("the hub process already runs at the lowest priority")
		}
		return current + 1
	}
	return base
}

// TestStartDaemonWithNiceRaisesTheDaemon proves the configured lowering
// reaches the real daemon a launch forks, stays out of the hub log, and that
// the knob's default leaves the inherited priority alone.
func TestStartDaemonWithNiceRaisesTheDaemon(t *testing.T) {
	t.Parallel()
	target := raisableNice(t, 5)
	hubNice := processNice(t, os.Getpid())
	var hubLog bytes.Buffer
	pid, err := startDaemonWithNice(target, &hubLog, startDaemonNiceChildProcess)
	if err != nil {
		t.Fatalf("start daemon: %v", err)
	}
	reapFakeDaemon(t, pid)
	if got := processNice(t, pid); got != target {
		t.Fatalf("daemon nice = %d, want the applied %d (hub log: %q)", got, target, hubLog.String())
	}
	if hubLog.Len() != 0 {
		t.Fatalf("startDaemonWithNice logged on success: %q", hubLog.String())
	}
	if got := processNice(t, os.Getpid()); got != hubNice {
		t.Fatalf("launching raised the hub process from %d to %d", hubNice, got)
	}

	unsetPid, err := startDaemonWithNice(0, &hubLog, startDaemonNiceChildProcess)
	if err != nil {
		t.Fatalf("start daemon without a nice value: %v", err)
	}
	reapFakeDaemon(t, unsetPid)
	if got := processNice(t, unsetPid); got != hubNice {
		t.Fatalf("daemon nice = %d with the knob unset, want the inherited %d", got, hubNice)
	}
	if hubLog.Len() != 0 {
		t.Fatalf("startDaemonWithNice(0) logged: %q", hubLog.String())
	}
}

// TestHubSpawnResumeApplyDaemonNice proves HubSpawner's configured value
// reaches the real processes BOTH launch paths start: the spawned daemon and
// the resumed daemon carry the Cfg.DaemonNice priority, read back from the
// kernel while each child is alive.
func TestHubSpawnResumeApplyDaemonNice(t *testing.T) {
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run")
	bin := filepath.Join(dir, "fake-evener")
	writeResumeFakeEvener(t, bin, `  mkdir -p "$EVENER_RUN_DIR"
  cat > "$EVENER_RUN_DIR/$$.json" <<EOF
{"pid":$$,"address":"127.0.0.1:1","started_at":"2999-01-01T00:00:00Z"}
EOF
  exec sleep 300
`)

	daemonNice := raisableNice(t, 5)
	cfg := DefaultConfig()
	cfg.SpawnTimeout = 2 * time.Second
	cfg.DaemonNice = daemonNice
	spawner := HubSpawner{Cfg: cfg, EvenerBinary: bin, RunDir: runDir, HubToken: "generated-token"}

	spawned, err := spawner.Spawn(context.Background(), hubcore.SpawnRequest{
		Resolved:   launchconfig.Resolved{Effective: launchconfig.Layer{Model: "ollama/test"}},
		WorkingDir: dir,
		Provider:   "ollama",
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	reapFakeDaemon(t, spawned.PID)
	if got := processNice(t, spawned.PID); got != daemonNice {
		t.Fatalf("spawned daemon nice = %d, want the configured %d", got, daemonNice)
	}

	resumed, err := spawner.Resume(context.Background(), hubcore.ResumeRequest{
		SessionID:  "01JRESUME",
		Resolved:   launchconfig.Resolved{Effective: launchconfig.Layer{Model: "ollama/test"}},
		WorkingDir: dir,
		Provider:   "ollama",
	})
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	reapFakeDaemon(t, resumed.PID)
	if got := processNice(t, resumed.PID); got != daemonNice {
		t.Fatalf("resumed daemon nice = %d, want the configured %d", got, daemonNice)
	}
}
