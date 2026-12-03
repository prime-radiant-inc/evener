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

// startDaemonNiceChild starts a real child that stays alive until the test
// ends, so the assertions read the scheduling priority the kernel actually
// gave it rather than a value the test modelled.
func startDaemonNiceChild(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sleep", "300")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return cmd.Process.Pid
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

// raisableNice is the niceness an unprivileged process may set on a child:
// base, or one step above a hub that already runs at or past base, since
// lowering niceness needs CAP_SYS_NICE.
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

// TestApplyDaemonNiceRaisesChildNice proves the hub's lowering of a daemon's
// scheduling priority reaches the real child process, and that a successful
// application stays out of the hub log.
func TestApplyDaemonNiceRaisesChildNice(t *testing.T) {
	t.Parallel()
	pid := startDaemonNiceChild(t)
	target := raisableNice(t, 5)
	var hubLog bytes.Buffer
	applyDaemonNice(pid, target, &hubLog)
	if got := processNice(t, pid); got != target {
		t.Fatalf("child nice = %d, want the applied %d (hub log: %q)", got, target, hubLog.String())
	}
	if hubLog.Len() != 0 {
		t.Fatalf("applyDaemonNice logged on success: %q", hubLog.String())
	}
}

// TestApplyDaemonNiceWithoutAValueLeavesChildNice proves the knob's default
// (0) leaves the daemon at the hub's own priority.
func TestApplyDaemonNiceWithoutAValueLeavesChildNice(t *testing.T) {
	t.Parallel()
	pid := startDaemonNiceChild(t)
	before := processNice(t, pid)
	var hubLog bytes.Buffer
	applyDaemonNice(pid, 0, &hubLog)
	if got := processNice(t, pid); got != before {
		t.Fatalf("applyDaemonNice(0) changed the child's nice from %d to %d", before, got)
	}
	if hubLog.Len() != 0 {
		t.Fatalf("applyDaemonNice(0) logged: %q", hubLog.String())
	}
}

// TestApplyDaemonNiceIgnoresMissingChild proves a child that already exited is
// not treated as a launch failure: Setpriority's ESRCH stays out of the hub
// log, since the rendezvous wait reports the child's exit itself.
func TestApplyDaemonNiceIgnoresMissingChild(t *testing.T) {
	t.Parallel()
	var hubLog bytes.Buffer
	// Above every platform's pid ceiling, so no process can answer it.
	applyDaemonNice(1<<30, 5, &hubLog)
	if hubLog.Len() != 0 {
		t.Fatalf("applyDaemonNice logged for an exited child: %q", hubLog.String())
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
