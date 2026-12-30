//go:build linux

package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/internal/testwait"
)

// These tests stand a script in for bubblewrap to cover what admission does
// when the launcher misbehaves: whatever bubblewrap reports or fails to report,
// a process waiting on the block fd never runs, and Admit returns.

// fakeLauncher writes a bubblewrap stand-in that starts a process waiting on
// the block fd, which creates ran when it reads past the wait. The stand-in
// writes that process's pid to pidFile and then does what report says.
func fakeLauncher(t *testing.T, report string) (w *Wrapper, ran, pidFile string) {
	t.Helper()
	facts := requireRealBwrap(t)
	dir := t.TempDir()
	ran, pidFile = filepath.Join(dir, "ran"), filepath.Join(dir, "pid")
	script := "#!/bin/bash\ninfo=$2 block=$4\n" +
		"( exec {info}>&-; read -r -u \"$block\" _; touch " + shellquote.Literal(ran) + " ) &\n" +
		"echo $! > " + shellquote.Literal(pidFile) + " || exit 1\n" +
		report + "\n"
	launcher := filepath.Join(dir, "launcher")
	if err := os.WriteFile(launcher, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	facts.Home = t.TempDir()
	rp, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite}, facts, varTmpDir(t))
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	w, err = NewWrapper(rp, launcher, SessionDirs{Scratch: t.TempDir(), Tmp: t.TempDir()})
	if err != nil {
		t.Fatalf("NewWrapper: %v", err)
	}
	return w, ran, pidFile
}

// requireWaiterGone checks that the process that waited on the block fd is
// gone and never ran past its wait.
func requireWaiterGone(t *testing.T, ran, pidFile string) {
	t.Helper()
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read the waiting process's pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("the waiting process's pid: %v", err)
	}
	testwait.Until(t, "the process waiting on the block fd to be gone", func() bool { return processGone(pid) })
	if _, err := os.Lstat(ran); err == nil {
		t.Fatal("a process waiting on the block fd ran past its wait")
	}
}

// processGone reports whether pid names no live process.
func processGone(pid int) bool {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+1:]))
	return len(fields) > 0 && fields[0] == "Z"
}

func startConfined(t *testing.T, w *Wrapper) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("/bin/true")
	if err := w.Confine(cmd, "/"); err != nil {
		t.Fatalf("Confine: %v", err)
	}
	if err := cmd.Start(); err != nil {
		_ = Admit(context.Background(), cmd)
		t.Fatalf("Start: %v", err)
	}
	return cmd
}

// A launcher that exits without naming a sandbox leaves nothing waiting.
func TestAdmissionStopsWhatALauncherLeftWithoutNamingIt(t *testing.T) {
	w, ran, pidFile := fakeLauncher(t, "exit 1")
	cmd := startConfined(t, w)
	_ = Admit(context.Background(), cmd)
	_ = cmd.Wait()
	requireWaiterGone(t, ran, pidFile)
}

// A launcher whose report names no sandbox is refused, and what it started
// is stopped.
func TestAdmissionRefusesAnUnreadableReport(t *testing.T) {
	w, ran, pidFile := fakeLauncher(t, "echo '{\"child-pid\": 0}' >&\"$info\"; exec sleep 10")
	cmd := startConfined(t, w)
	err := Admit(context.Background(), cmd)
	_ = cmd.Wait()
	requirePolicyRefusal(t, err)
	requireWaiterGone(t, ran, pidFile)
}

// A spawn whose context ends before the launcher reports returns the
// context's error promptly and leaves nothing waiting.
func TestAdmissionStopsALauncherThatNeverReportsOnceTheContextEnds(t *testing.T) {
	w, ran, pidFile := fakeLauncher(t, "exec sleep 10")
	cmd := startConfined(t, w)
	testwait.Until(t, "the process waiting on the block fd to start", func() bool {
		data, err := os.ReadFile(pidFile)
		return err == nil && len(data) > 0
	})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	begin := time.Now()
	err := Admit(ctx, cmd)
	_ = cmd.Wait()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Admit = %v, want the spawn's context error", err)
	}
	if elapsed := time.Since(begin); elapsed > 5*time.Second {
		t.Fatalf("Admit took %v after its context ended", elapsed)
	}
	requireWaiterGone(t, ran, pidFile)
}

// A host that does not let evener see whether the sandbox is held refuses
// the command rather than waiting for its context.
func TestBwrapAdmissionRefusesWhenTheSandboxCannotBeObserved(t *testing.T) {
	for name, readErr := range map[string]error{"denied": unix.EACCES, "absent": unix.ENOENT} {
		t.Run(name, func(t *testing.T) {
			facts := requireRealBwrap(t)
			facts.Home = t.TempDir()
			work := varTmpDir(t)
			w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeWorkspaceWrite}, work)
			marker := filepath.Join(work, "marker")
			saved := readHeldSyscall
			t.Cleanup(func() { readHeldSyscall = saved })
			readHeldSyscall = func(int) ([]byte, error) { return nil, readErr }
			cmd, _ := confinedScript(t, w, "echo x > "+marker)
			if err := w.Confine(cmd, work); err != nil {
				t.Fatalf("Confine: %v", err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			err := startAndAdmit(ctx, cmd)
			_ = cmd.Wait()
			requirePolicyRefusal(t, err)
			requireAbsent(t, marker)
		})
	}
}

// A host that does not let evener see whether a sandbox is held has no backend at
// startup either, so no session is reported sandboxed there and then refused at
// every command.
func TestProbeRefusesAHostWhereTheSandboxCannotBeObserved(t *testing.T) {
	facts := requireRealBwrap(t)
	saved := readHeldSyscall
	t.Cleanup(func() { readHeldSyscall = saved })
	readHeldSyscall = func(int) ([]byte, error) { return nil, unix.EACCES }
	if got := bwrapUsernsCheck(hostProbeSystem{}, facts.BwrapPath); got != CheckFailed {
		t.Errorf("the capability check gave %s, want failed", checkOutcomeName(got))
	}
	_, err := Resolve(SandboxPolicy{Mode: ModeWorkspaceWrite}, RealProber{}.Probe(), t.TempDir())
	requirePolicyRefusal(t, err)
}
