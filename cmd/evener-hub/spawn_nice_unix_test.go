//go:build linux || darwin

package hub

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/launchconfig"
)

// TestDaemonNiceThreadHelperProcess stands in for a multithreaded daemon: it
// keeps extra OS threads busy and, once the test signals it, launches a
// command from each so the test reads the niceness those commands inherit.
func TestDaemonNiceThreadHelperProcess(t *testing.T) {
	if os.Getenv("EVENER_DAEMON_NICE_HELPER") != "1" {
		t.Skip("helper process for TestApplyDaemonNiceRaisesDaemonLaunchedCommands")
	}
	trigger := os.Getenv("EVENER_DAEMON_NICE_TRIGGER")
	output := os.Getenv("EVENER_DAEMON_NICE_OUTPUT")
	ready := os.Getenv("EVENER_DAEMON_NICE_READY")
	var locked sync.WaitGroup
	locked.Add(2)
	for range 2 {
		go func() {
			runtime.LockOSThread()
			locked.Done()
			for {
				if _, err := os.Stat(trigger); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			out, err := exec.Command("sh", "-c", "cat /proc/self/stat").Output()
			nice := "unreadable"
			if err == nil {
				if fields := strings.Fields(string(out)); len(fields) > 18 {
					nice = fields[18]
				}
			}
			f, err := os.OpenFile(output, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			if err == nil {
				_, _ = fmt.Fprintln(f, nice)
				_ = f.Close()
			}
		}()
	}
	locked.Wait()
	if err := os.WriteFile(ready, nil, 0o600); err != nil {
		t.Fatalf("signal readiness: %v", err)
	}
	for {
		time.Sleep(time.Second)
	}
}

// startDaemonNiceChild starts a real child the way the hub starts a daemon
// (its own session, so its pid is its process group) and keeps it alive until
// the test ends, so the assertions read the scheduling priority the kernel
// actually gave it rather than a value the test modelled.
func startDaemonNiceChild(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sleep", "300")
	cmd.SysProcAttr = daemonSysProcAttr()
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

// TestApplyDaemonNiceRaisesDaemonLaunchedCommands proves the configured
// niceness reaches the work a daemon does, not just its thread-group leader.
// Linux keeps niceness per thread and a command forked from a thread the hub
// did not raise inherits the hub's own priority, so every thread the daemon
// already runs must be raised.
func TestApplyDaemonNiceRaisesDaemonLaunchedCommands(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux keeps niceness per thread; this test reads /proc")
	}
	dir := t.TempDir()
	trigger := filepath.Join(dir, "trigger")
	output := filepath.Join(dir, "launched-nice")
	ready := filepath.Join(dir, "ready")
	helper := exec.Command(os.Args[0], "-test.run=^TestDaemonNiceThreadHelperProcess$")
	helper.SysProcAttr = daemonSysProcAttr()
	helper.Env = append(os.Environ(),
		"EVENER_DAEMON_NICE_HELPER=1",
		"EVENER_DAEMON_NICE_TRIGGER="+trigger,
		"EVENER_DAEMON_NICE_OUTPUT="+output,
		"EVENER_DAEMON_NICE_READY="+ready,
	)
	if err := helper.Start(); err != nil {
		t.Fatalf("start multithreaded daemon: %v", err)
	}
	t.Cleanup(func() {
		_ = helper.Process.Kill()
		_ = helper.Wait()
	})
	waitForFile(t, ready)

	target := raisableNice(t, 5)
	var hubLog bytes.Buffer
	applyDaemonNice(helper.Process.Pid, target, &hubLog)
	if hubLog.Len() != 0 {
		t.Fatalf("applyDaemonNice logged on success: %q", hubLog.String())
	}
	for _, nice := range daemonThreadNices(t, helper.Process.Pid) {
		if nice < target {
			t.Fatalf("daemon thread nice = %d, want at least the applied %d", nice, target)
		}
	}

	if err := os.WriteFile(trigger, nil, 0o600); err != nil {
		t.Fatalf("signal daemon to launch commands: %v", err)
	}
	launched := waitForLaunchedNices(t, output, 2)
	for _, nice := range launched {
		if nice < target {
			t.Fatalf("daemon-launched command nice = %d, want at least the applied %d", nice, target)
		}
	}
}

// waitForFile waits for the helper's readiness marker.
func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("helper did not become ready within the deadline")
}

// waitForLaunchedNices reads the niceness of every command the helper
// launched, waiting until want have reported.
func waitForLaunchedNices(t *testing.T, path string, want int) []int {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	var nices []int
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil {
			nices = nices[:0]
			for field := range strings.FieldsSeq(string(data)) {
				nice, err := strconv.Atoi(field)
				if err != nil {
					t.Fatalf("helper reported %q rather than a niceness", field)
				}
				nices = append(nices, nice)
			}
			if len(nices) >= want {
				return nices
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("helper launched %d commands, want %d", len(nices), want)
	return nil
}

// daemonThreadNices reads every thread's niceness from /proc.
func daemonThreadNices(t *testing.T, pid int) []int {
	t.Helper()
	taskDir := filepath.Join("/proc/"+strconv.Itoa(pid), "task")
	tasks, err := os.ReadDir(taskDir)
	if err != nil {
		t.Fatalf("read %s: %v", taskDir, err)
	}
	nices := make([]int, 0, len(tasks))
	for _, task := range tasks {
		data, err := os.ReadFile(filepath.Join(taskDir, task.Name(), "stat"))
		if err != nil {
			continue
		}
		fields := strings.Fields(string(data))
		if len(fields) <= 18 {
			t.Fatalf("thread %s stat has %d fields", task.Name(), len(fields))
		}
		nice, err := strconv.Atoi(fields[18])
		if err != nil {
			t.Fatalf("thread %s niceness %q: %v", task.Name(), fields[18], err)
		}
		nices = append(nices, nice)
	}
	if len(nices) == 0 {
		t.Fatalf("daemon %d has no readable threads", pid)
	}
	return nices
}
