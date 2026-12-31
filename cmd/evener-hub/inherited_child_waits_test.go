//go:build linux || darwin

package hub

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/internal/selfupdate"
	"primeradiant.com/evener/internal/testwait"
)

const (
	inheritedChildHelperModeEnv  = "HUB_INHERITED_CHILD_HELPER_MODE"
	inheritedChildHelperPIDEnv   = "HUB_INHERITED_CHILD_HELPER_PID"
	inheritedChildHelperPIDsEnv  = "HUB_INHERITED_CHILD_HELPER_PIDS"
	inheritedChildEntryMarkerEnv = "HUB_INHERITED_CHILD_ENTRY_MARKER"
)

func TestInheritedChildWaitHelper(t *testing.T) {
	switch os.Getenv(inheritedChildHelperModeEnv) {
	case "pre":
		runInheritedChildPre(t)
	case "post":
		runInheritedChildPost(t)
	}
}

func runInheritedChildPre(t *testing.T) {
	t.Helper()
	live := exec.Command("cat")
	live.Stdin = os.Stdin
	if err := live.Start(); err != nil {
		t.Fatalf("start live child: %v", err)
	}
	liveDone := make(chan struct{})
	go func() {
		_ = live.Wait()
		close(liveDone)
	}()
	t.Cleanup(func() {
		_ = live.Process.Kill()
		<-liveDone
	})
	exited := exec.Command("sh", "-c", "exit 0")
	if err := exited.Start(); err != nil {
		t.Fatalf("start exited child: %v", err)
	}
	t.Cleanup(func() { _ = exited.Wait() })
	testwait.UntilSeen(t, "exited child to become a zombie", func() (bool, string) {
		exists, zombie, detail := inheritedChildState(exited.Process.Pid)
		return exists && zombie, detail
	})
	if exists, zombie, detail := inheritedChildState(live.Process.Pid); !exists || zombie {
		t.Fatalf("live child before exec: %s", detail)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(inheritedChildHelperModeEnv, "post")
	t.Setenv(inheritedChildHelperPIDEnv, strconv.Itoa(os.Getpid()))
	t.Setenv(inheritedChildHelperPIDsEnv, fmt.Sprintf("%d,%d", live.Process.Pid, exited.Process.Pid))
	if err := selfupdate.Restart(exe, os.Args[1:]); err != nil {
		t.Fatalf("restart: %v", err)
	}
}

func runInheritedChildPost(t *testing.T) {
	t.Helper()
	wantPID, err := strconv.Atoi(os.Getenv(inheritedChildHelperPIDEnv))
	if err != nil {
		t.Fatalf("helper PID: %v", err)
	}
	if os.Getpid() != wantPID {
		t.Fatalf("exec changed the PID: got %d, want %d", os.Getpid(), wantPID)
	}
	fields := strings.Split(os.Getenv(inheritedChildHelperPIDsEnv), ",")
	if len(fields) != 2 {
		t.Fatalf("helper child PIDs = %q", os.Getenv(inheritedChildHelperPIDsEnv))
	}
	livePID, err := strconv.Atoi(fields[0])
	if err != nil {
		t.Fatalf("live child PID: %v", err)
	}
	exitedPID, err := strconv.Atoi(fields[1])
	if err != nil {
		t.Fatalf("exited child PID: %v", err)
	}
	t.Cleanup(func() {
		for _, pid := range []int{livePID, exitedPID} {
			reapInheritedChildTestPID(pid)
		}
	})
	if rc := RunProcess([]string{"--version"}, strings.NewReader(""), io.Discard, io.Discard); rc != 0 {
		t.Fatalf("hub process entry returned %d", rc)
	}
	marker := os.Getenv(inheritedChildEntryMarkerEnv)
	if err := os.WriteFile(marker, []byte("entered"), 0o600); err != nil {
		t.Fatalf("write entry marker: %v", err)
	}
	testwait.UntilSeen(t, "already-exited inherited child reaped", func() (bool, string) {
		exists, _, detail := inheritedChildState(exitedPID)
		return !exists, detail
	})
	fresh := exec.Command("sh", "-c", "exit 0")
	if err := fresh.Start(); err != nil {
		t.Fatalf("start post-entry command: %v", err)
	}
	freshWaited := false
	t.Cleanup(func() {
		if !freshWaited {
			_ = fresh.Process.Kill()
			_ = fresh.Wait()
		}
	})
	testwait.UntilSeen(t, "post-entry command to wait as a zombie for its own owner", func() (bool, string) {
		exists, zombie, detail := inheritedChildState(fresh.Process.Pid)
		return exists && zombie, detail
	})
	if err := fresh.Wait(); err != nil {
		t.Fatalf("post-entry command wait: %v", err)
	}
	freshWaited = true
	testwait.UntilSeen(t, "inherited live child reaped after exit", func() (bool, string) {
		exists, _, detail := inheritedChildState(livePID)
		return !exists, detail
	})
}

func reapInheritedChildTestPID(pid int) {
	var status unix.WaitStatus
	for {
		_, err := unix.Wait4(pid, &status, unix.WNOHANG, nil)
		if !errors.Is(err, unix.EINTR) {
			return
		}
	}
}

// TestInheritedChildWaitsRecoverAfterRestartExec runs a real process with an
// active watcher on one direct child and an already-exited direct child, then
// execs itself in place through selfupdate.Restart. Hub process entry must
// recover exact waits for both inherited children while leaving a command
// spawned after entry to its own waiter.
func TestInheritedChildWaitsRecoverAfterRestartExec(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "entered")
	cmd := exec.Command(exe, "-test.run=^TestInheritedChildWaitHelper$", "-test.count=1")
	cmd.Stdin = stdinR
	cmd.Env = append(os.Environ(),
		inheritedChildHelperModeEnv+"=pre",
		inheritedChildEntryMarkerEnv+"="+marker,
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		t.Fatal(err)
	}
	_ = stdinR.Close()
	waited := false
	t.Cleanup(func() {
		_ = stdinW.Close()
		if !waited {
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			_ = cmd.Wait()
			waited = true
		}
	})
	testwait.Until(t, "helper hub process entry", func() bool {
		_, err := os.Stat(marker)
		return err == nil
	})
	if err := stdinW.Close(); err != nil {
		t.Fatal(err)
	}
	waitErr := cmd.Wait()
	waited = true
	if waitErr != nil {
		t.Fatalf("helper failed: %v\nstdout:\n%s\nstderr:\n%s", waitErr, stdout.String(), stderr.String())
	}
}

// TestInProcessRunLeavesFreshChildWaitOwnership proves the in-process entry
// leaves a direct child's waiter alone; only the production process entry
// recovers inherited waits.
func TestInProcessRunLeavesFreshChildWaitOwnership(t *testing.T) {
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command("cat")
	child.Stdin = stdinR
	if err := child.Start(); err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		t.Fatal(err)
	}
	_ = stdinR.Close()
	waitDone := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = child.Wait()
		close(waitDone)
	}()
	t.Cleanup(func() {
		_ = stdinW.Close()
		select {
		case <-waitDone:
		default:
			_ = child.Process.Kill()
			<-waitDone
		}
	})
	if rc := Run([]string{"--version"}, strings.NewReader(""), io.Discard, io.Discard); rc != 0 {
		t.Fatalf("hub entry returned %d", rc)
	}
	if err := stdinW.Close(); err != nil {
		t.Fatal(err)
	}
	testwait.Receive(t, "fresh child wait after in-process Run", waitDone)
	if waitErr != nil {
		t.Fatalf("fresh child wait: %v", waitErr)
	}
}
