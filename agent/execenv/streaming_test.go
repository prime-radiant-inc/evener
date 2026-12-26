//go:build linux || darwin

package execenv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/internal/testwait"
)

var errStreamWrite = errors.New("stream write failed")

// Compile-time assertion that the local env implements the optional interface.
var _ StreamingExecutor = (*LocalExecutionEnvironment)(nil)

func TestStreamCommandCapturesOutputAndExit(t *testing.T) {
	env := &LocalExecutionEnvironment{RootDir: t.TempDir()}
	if err := env.Initialize(); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var buf bytes.Buffer
	h, err := env.StreamCommand(context.Background(), "printf 'stdout\n'; printf 'stderr\n' >&2", "", nil, &lockedWriter{&mu, &buf})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if !pidTracked(env, h.Pid) {
		t.Fatalf("pid %d was not tracked before Wait", h.Pid)
	}
	code, err := h.Wait()
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if pidTracked(env, h.Pid) {
		t.Fatalf("pid %d still tracked after Wait", h.Pid)
	}
	mu.Lock()
	got := buf.String()
	mu.Unlock()
	if !strings.Contains(got, "stdout\n") || !strings.Contains(got, "stderr\n") {
		t.Errorf("streamed output = %q", got)
	}
}

func TestStreamCommandWaitStopsDescendantsAfterLeaderExit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		exitCode int
		grace    time.Duration
	}{
		{name: "success", exitCode: 0, grace: 20 * time.Millisecond},
		{name: "failure", exitCode: 42, grace: 20 * time.Millisecond},
		{name: "immediate cleanup", exitCode: 0, grace: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := &LocalExecutionEnvironment{
				RootDir:          t.TempDir(),
				terminationGrace: &tc.grace,
			}
			if err := env.Initialize(); err != nil {
				t.Fatal(err)
			}

			out := newReadyWriter("READY")
			command := fmt.Sprintf("sleep 300 & printf 'CHILD=%%s READY\\n' $!; exit %d", tc.exitCode)
			h, err := env.StreamCommand(context.Background(), command, "", nil, out)
			if err != nil {
				t.Fatalf("stream: %v", err)
			}

			type waitResult struct {
				code int
				err  error
			}
			waitDone := make(chan waitResult, 1)
			go func() {
				code, waitErr := h.Wait()
				waitDone <- waitResult{code: code, err: waitErr}
			}()

			select {
			case <-out.ready:
			case <-time.After(5 * time.Second):
				h.Signal()
				<-waitDone
				t.Fatalf("child did not start; output: %q", out.String())
			}

			var childPID int
			if _, err := fmt.Sscanf(out.String(), "CHILD=%d READY", &childPID); err != nil || childPID <= 0 {
				h.Signal()
				<-waitDone
				t.Fatalf("child pid missing from output %q: %v", out.String(), err)
			}

			select {
			case result := <-waitDone:
				if result.err != nil || result.code != tc.exitCode {
					t.Fatalf("wait = (%d, %v), want leader exit %d", result.code, result.err, tc.exitCode)
				}
			case <-time.After(time.Second):
				h.Signal()
				<-waitDone
				t.Fatal("Wait remained blocked after the command leader exited")
			}

			deadline := time.Now().Add(time.Second)
			groupGone := func() bool { return syscall.Kill(-h.Pid, 0) == syscall.ESRCH }
			childGone := func() bool { return syscall.Kill(childPID, 0) == syscall.ESRCH }
			for (!groupGone() || !childGone()) && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if !groupGone() || !childGone() {
				t.Fatalf("processes remain alive after Wait: group %d gone=%v, child %d gone=%v",
					h.Pid, groupGone(), childPID, childGone())
			}
		})
	}
}

// TestStreamCommandWaitDeliversLeaderOutputThroughForcedCleanup pins that
// output the leader wrote before exiting reaches the stream writer even when
// Wait's descendant cleanup escalates to SIGKILL (zero grace) before the
// output copier has read the pipe. A CI run on 2026-08-17 lost the leader's
// READY line exactly this way: the copier goroutine had not been scheduled
// when the kill path closed the reader, silently truncating buffered output.
// The hook holds the copier until the process group is provably dead, so the
// copier reads only after forced cleanup already ran.
func TestStreamCommandWaitDeliversLeaderOutputThroughForcedCleanup(t *testing.T) {
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseCopier := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseCopier)
	orig := streamOutputCopyStart
	streamOutputCopyStart = func() { <-release }
	t.Cleanup(func() { streamOutputCopyStart = orig })

	grace := time.Duration(0)
	env := &LocalExecutionEnvironment{RootDir: t.TempDir(), terminationGrace: &grace}
	if err := env.Initialize(); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var buf bytes.Buffer
	// The background child ignores SIGTERM and keeps respawning, so the output
	// pipe provably stays open until the SIGKILL escalation tears the group
	// down. That forces Wait through the forced-cleanup path every run.
	command := `sh -c 'trap "" TERM; while :; do sleep 1; done' & printf 'MARKER\n'; exit 0`
	h, err := env.StreamCommand(context.Background(), command, "", nil, &lockedWriter{&mu, &buf})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}

	type waitResult struct {
		code int
		err  error
	}
	waitDone := make(chan waitResult, 1)
	go func() {
		code, waitErr := h.Wait()
		waitDone <- waitResult{code: code, err: waitErr}
	}()

	// Group death proves Wait already ran Terminate and Kill; only then may the
	// copier run, recreating the starved-copier schedule deterministically.
	deadline := time.Now().Add(5 * time.Second)
	for syscall.Kill(-h.Pid, 0) != syscall.ESRCH {
		if time.Now().After(deadline) {
			releaseCopier()
			h.Signal()
			<-waitDone
			t.Fatalf("process group %d survived forced cleanup", h.Pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
	releaseCopier()

	select {
	case result := <-waitDone:
		if result.err != nil || result.code != 0 {
			t.Fatalf("wait = (%d, %v), want (0, nil)", result.code, result.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after the copier was released")
	}

	mu.Lock()
	got := buf.String()
	mu.Unlock()
	if !strings.Contains(got, "MARKER") {
		t.Fatalf("leader output truncated by forced cleanup: %q", got)
	}
}

func TestStreamCommandSignalStops(t *testing.T) {
	env := &LocalExecutionEnvironment{RootDir: t.TempDir()}
	_ = env.Initialize()
	h, err := env.StreamCommand(context.Background(), "sleep 30", "", nil, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	done := make(chan int, 1)
	go func() { c, _ := h.Wait(); done <- c }()
	h.Signal()
	h.Signal()
	h.Signal()
	select {
	case <-done: // process group killed; Wait returned
	case <-time.After(5 * time.Second):
		t.Fatal("Signal did not stop the process within 5s")
	}
}

// Signal asks the command to stop before it is killed, so the command can finish
// its own cleanup.
func TestStreamCommandSignalLetsTheCommandCleanUp(t *testing.T) {
	grace := testwait.Budget(t)
	env := &LocalExecutionEnvironment{RootDir: t.TempDir(), terminationGrace: &grace}
	if err := env.Initialize(); err != nil {
		t.Fatal(err)
	}
	out := newReadyWriter("READY")
	h, err := env.StreamCommand(context.Background(),
		"trap 'echo CLEANED; exit 7' TERM; echo READY; while :; do sleep 0.05; done", "", nil, out)
	if err != nil {
		t.Fatal(err)
	}
	// Once Wait returns, the process id may belong to another process.
	waited := false
	t.Cleanup(func() {
		if !waited {
			_ = syscall.Kill(-h.Pid, syscall.SIGKILL)
			_, _ = h.Wait()
		}
	})
	testwait.Receive(t, "the command to install its handler", out.ready)

	h.Signal()

	code, err := h.Wait()
	waited = true
	if err != nil || code != 7 {
		t.Fatalf("Wait = (%d, %v), want the command's own exit code 7", code, err)
	}
	if !strings.Contains(out.String(), "CLEANED") {
		t.Fatalf("output = %q, want the cleanup output", out.String())
	}
}

// A finished command's process id may belong to another process, so a late
// Signal does nothing.
func TestStreamCommandSignalAfterWaitDoesNothing(t *testing.T) {
	command := &scriptedCommandRuntime{pid: 4242}
	env := NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(env.Cleanup)
	env.commandFactory = scriptedCommandFactory{argv: command}
	h, err := env.StreamCommand(context.Background(), "command", "", nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if code, err := h.Wait(); err != nil || code != 0 {
		t.Fatalf("Wait = (%d, %v), want (0, nil)", code, err)
	}

	h.Signal()

	if command.terminateCalls != 0 || command.killCalls != 0 {
		t.Fatalf("a finished command was signalled: terminate=%d kill=%d", command.terminateCalls, command.killCalls)
	}
}

type detachableContext struct {
	context.Context
	detached bool
}

func (c *detachableContext) DetachAfterStart() { c.detached = true }

// A shell job's context covers only the start; the environment releases it once
// the command runs, so ending the turn doesn't stop the job.
func TestStreamCommandReleasesAStartOnlyContext(t *testing.T) {
	env := NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(env.Cleanup)
	ctx := &detachableContext{Context: context.Background()}
	h, err := env.StreamCommand(ctx, "true", "", nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if !ctx.detached {
		t.Error("the context was not released after the start")
	}
	if code, err := h.Wait(); err != nil || code != 0 {
		t.Errorf("Wait = (%d, %v), want (0, nil)", code, err)
	}
}

// A directory that is gone stops a command from starting, however it is run.
func TestCommandInAMissingDirectoryReportsTheFailedStart(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing")
	env := NewLocalExecutionEnvironment(dir)
	t.Cleanup(env.Cleanup)

	h, err := env.StreamCommand(context.Background(), "exit 0", missing, nil, io.Discard)
	if err == nil || h != nil {
		t.Errorf("StreamCommand = (%v, %v), want no handle and an error", h, err)
	}
	result, err := env.ExecCommand(context.Background(), "exit 0", 0, missing, nil)
	if err == nil || result.ExitCode != 127 {
		t.Errorf("ExecCommand = (exit %d, %v), want exit 127 and an error", result.ExitCode, err)
	}
}

// TestStreamCommandSignalKillsWholeProcessGroup pins that Signal terminates
// every process-group member by actual liveness (kill(pid,0) → ESRCH), not
// just by Wait returning: both the exec'd-replacement shape from the runaway
// e2e card (sh -c '...; exec sleep N') and a forked background child. A live
// run on 2026-06-12 suspected an orphaned exec'd sleep after run_timeout; the
// evidence was a pgrep -f self-match, but nothing pinned real group death.
func TestStreamCommandSignalKillsWholeProcessGroup(t *testing.T) {
	env := &LocalExecutionEnvironment{RootDir: t.TempDir()}
	if err := env.Initialize(); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var buf bytes.Buffer
	h, err := env.StreamCommand(context.Background(),
		"sh -c 'sleep 300 & echo CHILD=$!; echo READY; exec sleep 300'",
		"", nil, &lockedWriter{&mu, &buf})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var childPID int
	for time.Now().Before(deadline) {
		mu.Lock()
		out := buf.String()
		mu.Unlock()
		if strings.Contains(out, "READY") {
			for line := range strings.SplitSeq(out, "\n") {
				if rest, ok := strings.CutPrefix(line, "CHILD="); ok {
					childPID, _ = strconv.Atoi(strings.TrimSpace(rest))
				}
			}
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if childPID <= 0 {
		t.Fatalf("never parsed forked child pid; output: %q", buf.String())
	}

	// READY prints before the exec, so signaling now could kill the shell
	// pre-exec and never exercise the exec'd-replacement case. Wait until the
	// handle's pid has actually become the sleep before signaling.
	execDeadline := time.Now().Add(5 * time.Second)
	for {
		cmdline, err := processCommandName(h.Pid)
		if err == nil && strings.HasPrefix(cmdline, "sleep") {
			break
		}
		if time.Now().After(execDeadline) {
			t.Fatalf("pid %d never became the exec'd sleep; cmdline=%q err=%v", h.Pid, cmdline, err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	h.Signal()

	waitDone := make(chan struct{})
	go func() { _, _ = h.Wait(); close(waitDone) }()
	select {
	case <-waitDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Wait did not return after Signal")
	}

	gone := func(pid int) bool { return syscall.Kill(pid, 0) == syscall.ESRCH }
	deadline = time.Now().Add(4 * time.Second) // SIGTERM immediate, SIGKILL escalation at 2s
	for time.Now().Before(deadline) {
		if gone(h.Pid) && gone(childPID) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("process group member survived Signal: exec'd pid %d gone=%v, forked child pid %d gone=%v",
		h.Pid, gone(h.Pid), childPID, gone(childPID))
}

func processCommandName(pid int) (string, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err == nil {
		return strings.TrimRight(string(data), "\x00"), nil
	}
	out, psErr := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "comm=").Output()
	if psErr != nil {
		return "", fmt.Errorf("%w; ps: %w", err, psErr)
	}
	return strings.TrimSpace(string(out)), nil
}

func TestStreamCommandSignalAfterWaitNoops(t *testing.T) {
	env := &LocalExecutionEnvironment{RootDir: t.TempDir()}
	if err := env.Initialize(); err != nil {
		t.Fatal(err)
	}
	h, err := env.StreamCommand(context.Background(), "true", "", nil, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	code, err := h.Wait()
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}

	called := make(chan struct{})
	go func() {
		h.Signal()
		h.Signal()
		close(called)
	}()
	testwait.Receive(t, "Signal after Wait to return", called)
}

func TestStreamCommandWaitReturnsStreamErrors(t *testing.T) {
	env := &LocalExecutionEnvironment{RootDir: t.TempDir()}
	if err := env.Initialize(); err != nil {
		t.Fatal(err)
	}
	h, err := env.StreamCommand(context.Background(), "printf 'output\n'", "", nil, failingWriter{})
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	code, err := h.Wait()
	if !errors.Is(err, errStreamWrite) {
		t.Fatalf("wait error = %v, want %v", err, errStreamWrite)
	}
	if code != 127 {
		t.Errorf("exit code = %d, want 127", code)
	}
	if pidTracked(env, h.Pid) {
		t.Fatalf("pid %d still tracked after Wait", h.Pid)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	b  *bytes.Buffer
}

type readyWriter struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	marker string
	ready  chan struct{}
	once   sync.Once
}

func newReadyWriter(marker string) *readyWriter {
	return &readyWriter{marker: marker, ready: make(chan struct{})}
}

func (w *readyWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buf.Write(p)
	ready := strings.Contains(w.buf.String(), w.marker)
	w.mu.Unlock()
	if ready {
		w.once.Do(func() { close(w.ready) })
	}
	return n, err
}

func (w *readyWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func pidTracked(env *LocalExecutionEnvironment, pid int) bool {
	_, ok := env.runningPIDs.Load(pid)
	return ok
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) {
	return 0, errStreamWrite
}
