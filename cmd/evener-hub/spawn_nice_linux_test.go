//go:build linux

package hub

import (
	"bytes"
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
)

// TestDaemonNiceThreadHelperProcess stands in for a multithreaded daemon: it
// keeps extra OS threads busy and, once the test signals it, launches a
// command from each so the test reads the niceness those commands inherit.
func TestDaemonNiceThreadHelperProcess(t *testing.T) {
	if os.Getenv("EVENER_DAEMON_NICE_HELPER") != "1" {
		t.Skip("helper process for TestStartDaemonWithNiceRaisesDaemonLaunchedCommands")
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

// TestStartDaemonWithNiceRaisesDaemonLaunchedCommands proves the configured
// niceness reaches the work a daemon does, not just its thread-group leader.
// The daemon inherits the priority from its first instruction, so a command
// forked from any of its threads carries it, and the raised launcher thread
// never becomes a hub thread.
func TestStartDaemonWithNiceRaisesDaemonLaunchedCommands(t *testing.T) {
	dir := t.TempDir()
	trigger := filepath.Join(dir, "trigger")
	output := filepath.Join(dir, "launched-nice")
	ready := filepath.Join(dir, "ready")
	target := raisableNice(t, 5)
	callerBefore := callerThreadNice(t)
	var hubLog bytes.Buffer
	pid, err := startDaemonWithNice(target, &hubLog, func() (int, int, error) {
		helper := exec.Command(os.Args[0], "-test.run=^TestDaemonNiceThreadHelperProcess$")
		helper.SysProcAttr = daemonSysProcAttr()
		helper.Env = append(os.Environ(),
			"EVENER_DAEMON_NICE_HELPER=1",
			"EVENER_DAEMON_NICE_TRIGGER="+trigger,
			"EVENER_DAEMON_NICE_OUTPUT="+output,
			"EVENER_DAEMON_NICE_READY="+ready,
		)
		if err := helper.Start(); err != nil {
			return 0, 0, err
		}
		t.Cleanup(func() {
			_ = helper.Process.Kill()
			_ = helper.Wait()
		})
		return helper.Process.Pid, helper.Process.Pid, nil
	})
	if err != nil {
		t.Fatalf("start multithreaded daemon: %v", err)
	}
	if hubLog.Len() != 0 {
		t.Fatalf("startDaemonWithNice logged on success: %q", hubLog.String())
	}
	if got := callerThreadNice(t); got != callerBefore {
		t.Fatalf("launch raised the hub's caller thread from %d to %d", callerBefore, got)
	}
	waitForFile(t, ready)

	for _, nice := range daemonThreadNices(t, pid) {
		if nice < target {
			t.Fatalf("daemon thread nice = %d, want at least the applied %d", nice, target)
		}
	}
	if err := os.WriteFile(trigger, nil, 0o600); err != nil {
		t.Fatalf("signal daemon to launch commands: %v", err)
	}
	for _, nice := range waitForLaunchedNices(t, output, 2) {
		if nice < target {
			t.Fatalf("daemon-launched command nice = %d, want at least the applied %d", nice, target)
		}
	}
}

// callerThreadNice reads the calling thread's niceness; Linux keeps niceness
// per thread, so a raised launcher thread would show up here if the runtime
// returned it to the pool.
func callerThreadNice(t *testing.T) int {
	t.Helper()
	prio, err := syscall.Getpriority(syscall.PRIO_PROCESS, syscall.Gettid())
	if err != nil {
		t.Fatalf("getpriority(thread): %v", err)
	}
	return 20 - prio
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

// runSpawnNiceInitialThreadProbe launches a daemon from the process's initial
// thread (the one whose tid equals the pid) and exits the process; it never
// returns, because the probe child must not fall through into the suite.
// TestMain gates it before any setup can park the main goroutine onto
// another thread: the runtime hands a just-spawned goroutine to the blocked
// caller's thread, so the launch inherits the initial thread only while its
// caller is still on it. Raising and retiring the initial thread would
// wedge the runtime's unexitable main thread at the daemon's niceness and
// report the hub process itself as lowered, so the probe fails on exactly
// that. The marker file is the probe's witness: the driver reads the file's
// existence, not the child's output, and a probe that cannot reach the
// initial thread drops it.
func runSpawnNiceInitialThreadProbe() {
	fail := func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "spawn-nice initial-thread probe: "+format+"\n", args...)
		os.Exit(1)
	}
	leave := func() {
		_ = os.Remove(os.Getenv(spawnNiceInitialThreadMarkerEnv))
		os.Exit(0)
	}
	marker := os.Getenv(spawnNiceInitialThreadMarkerEnv)
	if err := os.WriteFile(marker, []byte("ran\n"), 0o600); err != nil {
		fail("write marker: %v", err)
	}
	if tid := syscall.Gettid(); tid != os.Getpid() {
		leave()
	}
	nice, err := syscall.Getpriority(syscall.PRIO_PROCESS, os.Getpid())
	if err != nil {
		fail("read the hub niceness: %v", err)
	}
	hubNice := 20 - nice
	target := 5
	if hubNice >= 5 {
		if hubNice >= maxDaemonNice {
			leave()
		}
		target = hubNice + 1
	}
	var raisedTid, daemon int
	var hubLog bytes.Buffer
	daemon, err = startDaemonWithNice(target, &hubLog, func() (int, int, error) {
		raisedTid = syscall.Gettid()
		return startDaemonNiceChildProcess()
	})
	if err != nil {
		fail("start daemon: %v", err)
	}
	daemonNice, err := syscall.Getpriority(syscall.PRIO_PROCESS, daemon)
	if err != nil {
		fail("read the daemon niceness: %v", err)
	}
	if proc, findErr := os.FindProcess(daemon); findErr == nil {
		_ = proc.Signal(syscall.SIGTERM)
		_, _ = proc.Wait()
	}
	hubAfter, err := syscall.Getpriority(syscall.PRIO_PROCESS, os.Getpid())
	if err != nil {
		fail("reread the hub niceness: %v", err)
	}
	if raisedTid == os.Getpid() {
		fail("the raised launcher is the initial thread (tid %d)", raisedTid)
	}
	if got := 20 - hubAfter; got != hubNice {
		fail("launching raised the hub process from %d to %d", hubNice, got)
	}
	if got := 20 - daemonNice; got != target {
		fail("daemon nice = %d, want the applied %d (hub log: %q)", got, target, hubLog.String())
	}
	if hubLog.Len() != 0 {
		fail("startDaemonWithNice logged on success: %q", hubLog.String())
	}
	os.Exit(0)
}

// TestStartDaemonWithNiceLeavesTheInitialThreadUntouched pins the scheduling
// race that puts the daemon-launch goroutine on the process's initial thread,
// the one whose tid equals the pid. The driver re-executes the test binary as
// a probe child gated at TestMain, before any setup can park the main
// goroutine off the initial thread, with GOMAXPROCS=1 so no other machine can
// steal the launch goroutine; it takes the child's exit status as the verdict
// and skips only when the child reports it could not reach the initial
// thread this run.
func TestStartDaemonWithNiceLeavesTheInitialThreadUntouched(t *testing.T) {
	probe := filepath.Join(t.TempDir(), "initial-thread")
	out, err := reexecSelfArgs(t, nil,
		spawnNiceInitialThreadMarkerEnv+"="+probe,
		"GOMAXPROCS=1",
	)
	if err != nil {
		t.Fatalf("launch from the initial thread failed: %v\n%s", err, out)
	}
	if _, statErr := os.Stat(probe); statErr != nil {
		t.Skip("the probe child could not reach the initial thread this run")
	}
}
