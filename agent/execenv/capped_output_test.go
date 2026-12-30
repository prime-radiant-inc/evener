package execenv

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/sandbox"
)

func TestOutputCaptureCapRidesSandboxInvocationGrant(t *testing.T) {
	t.Parallel()
	small := 4096
	env := &LocalExecutionEnvironment{
		RootDir:          t.TempDir(),
		Sandbox:          &sandbox.ResolvedPolicy{Mode: sandbox.ModeWorkspaceWrite},
		outputCaptureCap: &small,
	}
	granted, ok := env.WithSandboxInvocationGrant("/granted/path", "/granted/path").(*LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("WithSandboxInvocationGrant returned %T, want *LocalExecutionEnvironment", granted)
	}
	if got := granted.outputCaptureCapBytes(); got != small {
		t.Fatalf("granted clone capture cap = %d, want the parent's %d", got, small)
	}
}

// cappedTestEnv returns an environment whose buffered-command capture cap is
// capBytes, the injectable seam production code reads per command.
func cappedTestEnv(t *testing.T, root string, capBytes int) *LocalExecutionEnvironment {
	t.Helper()
	env := NewLocalExecutionEnvironment(root)
	env.outputCaptureCap = &capBytes
	return env
}

// TestOutputCaptureCapSeamDefaultsAndRidesWorkingDirectory pins the seam
// contract and its WithWorkingDirectory propagation, which main landed (via
// #4621) without a test: the production default is 8MiB, a set seam overrides
// it, a non-positive seam falls back, and the re-rooting clone carries it.
func TestOutputCaptureCapSeamDefaultsAndRidesWorkingDirectory(t *testing.T) {
	t.Parallel()
	env := NewLocalExecutionEnvironment(t.TempDir())
	if got := env.outputCaptureCapBytes(); got != maxCapturedOutputBytes {
		t.Fatalf("default capture cap = %d, want the %d-byte production default", got, maxCapturedOutputBytes)
	}
	small := 4096
	env.outputCaptureCap = &small
	if got := env.outputCaptureCapBytes(); got != small {
		t.Fatalf("capture cap = %d, want the seam's %d", got, small)
	}
	for _, invalid := range []int{0, -1} {
		env.outputCaptureCap = &invalid
		if got := env.outputCaptureCapBytes(); got != maxCapturedOutputBytes {
			t.Fatalf("capture cap for seam %d = %d, want the production default", invalid, got)
		}
	}
	env.outputCaptureCap = &small
	child := env.WithWorkingDirectory(t.TempDir())
	if got := child.outputCaptureCapBytes(); got != small {
		t.Fatalf("re-rooted child capture cap = %d, want the parent's %d", got, small)
	}
}

// endlessWriterRuntime is the scripted stand-in for a firehose command that
// never exits on its own: Start floods the captured stdout with more than the
// cap in one deterministic in-process write — no dependence on how fast a real
// writer fills the pipe, the flake `yes` brought to loaded runners — and Wait
// blocks until the runtime is signalled, the way a real endless writer runs
// until the timeout kills it.
type endlessWriterRuntime struct {
	inertCommandRuntime
	config     commandRuntimeConfig
	terminated chan struct{}
	stop       sync.Once
}

func newEndlessWriterRuntime() *endlessWriterRuntime {
	return &endlessWriterRuntime{terminated: make(chan struct{})}
}

func (c *endlessWriterRuntime) Args() []string                        { return []string{"endless-writer"} }
func (c *endlessWriterRuntime) Configure(config commandRuntimeConfig) { c.config = config }
func (c *endlessWriterRuntime) Start() error {
	_, _ = c.config.Stdout.Write(bytes.Repeat([]byte("ENDLESS-WRITE-"), 200_000)) // ~2.8MiB, far past any test cap
	return nil
}
func (c *endlessWriterRuntime) Wait() error {
	<-c.terminated
	return nil
}
func (c *endlessWriterRuntime) Terminate() {
	c.stop.Do(func() { close(c.terminated) })
}
func (c *endlessWriterRuntime) Kill() { c.Terminate() }

// endlessWriterFactory routes both command shapes to the endless writer.
type endlessWriterFactory struct{}

func (endlessWriterFactory) Shell(string) commandRuntime { return newEndlessWriterRuntime() }
func (endlessWriterFactory) Argv(string, ...string) commandRuntime {
	return newEndlessWriterRuntime()
}

// TestExecArgv_InfiniteOutputStaysBoundedUntilTheTimeoutKillsIt is the scripted
// replacement for the parked branch's real-`yes` version: it proves the capture
// stays bounded and flagged while an endless writer runs past the 100ms timeout,
// with no dependence on writer speed. Main has no timeout-with-cap test.
func TestExecArgv_InfiniteOutputStaysBoundedUntilTheTimeoutKillsIt(t *testing.T) {
	const capBytes = 64 * 1024
	env := cappedTestEnv(t, t.TempDir(), capBytes)
	env.commandFactory = endlessWriterFactory{}

	start := time.Now()
	res, err := env.ExecArgv(context.Background(), "endless-writer", nil, 100, "", nil)
	dur := time.Since(start)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
	if !res.TimedOut || res.ExitCode != 124 {
		t.Fatalf("res = %+v, want the timeout kill (timed_out, exit 124)", res)
	}
	if dur > 3*time.Second {
		t.Fatalf("timeout handling took %s, want the 100ms timeout plus teardown", dur)
	}
	if !res.StdoutTruncated {
		t.Fatalf("stdout capture is %d bytes without the truncated flag, want the cap to have tripped", len(res.Stdout))
	}
	if len(res.Stdout) > capBytes+64 {
		t.Fatalf("stdout capture is %d bytes, want at most the %d-byte cap plus the marker", len(res.Stdout), capBytes)
	}
	if !strings.HasPrefix(res.Stdout, "ENDLESS-WRITE-") {
		t.Fatalf("stdout capture lost the head of the stream; starts with %q", res.Stdout[:min(len(res.Stdout), 16)])
	}
}

// TestExecCommand_CapsStderrIndependentlyOfStdout pins the per-stream bound main
// does not test: a stdout-only command keeps an exact stdout while a stderr
// firehose is capped and flagged on its own.
func TestExecCommand_CapsStderrIndependentlyOfStdout(t *testing.T) {
	if _, err := execLookPath("head"); err != nil {
		t.Skip("head not available")
	}
	const capBytes = 64 * 1024
	const firehose = 67108864 // 64MiB, far past the cap
	env := cappedTestEnv(t, t.TempDir(), capBytes)

	res, err := env.ExecCommand(context.Background(),
		"printf %s 'OUT-ONLY'; head -c "+strconv.Itoa(firehose)+" /dev/zero 1>&2",
		10_000, "", nil)
	if err != nil {
		t.Fatalf("ExecCommand: %v (res=%+v)", err, res)
	}
	if res.Stdout != "OUT-ONLY" {
		t.Fatalf("stdout = %q, want the untouched %d-byte stream", res.Stdout, len("OUT-ONLY"))
	}
	if res.StdoutTruncated {
		t.Fatal("stdout was reported truncated, want the untouched stream")
	}
	if !res.StderrTruncated {
		t.Fatalf("stderr capture of a %d-byte stream reports untruncated", firehose)
	}
	if len(res.Stderr) <= capBytes || len(res.Stderr) > capBytes+64 {
		t.Fatalf("stderr capture is %d bytes, want the %d-byte cap plus a bounded marker between the windows", len(res.Stderr), capBytes)
	}
}

// TestExecCommand_UnderCapPassesThroughWhole pins the end-to-end under-cap path
// main does not test: a command whose output fits the cap reaches the caller
// byte for byte and reports untruncated.
func TestExecCommand_UnderCapPassesThroughWhole(t *testing.T) {
	if _, err := execLookPath("head"); err != nil {
		t.Skip("head not available")
	}
	const capBytes = 256 * 1024
	const headMark = "U-HEAD-9k"
	const tailMark = "-U-TAIL4z"
	nullLen := 200_000
	env := cappedTestEnv(t, t.TempDir(), capBytes)

	res, err := env.ExecCommand(context.Background(),
		"printf %s '"+headMark+"'; head -c "+strconv.Itoa(nullLen)+" /dev/zero; printf %s '"+tailMark+"'",
		10_000, "", nil)
	if err != nil {
		t.Fatalf("ExecCommand: %v (res=%+v)", err, res)
	}
	want := headMark + strings.Repeat("\x00", nullLen) + tailMark
	if res.Stdout != want {
		t.Fatalf("under-cap capture is %d bytes, want the exact %d-byte stream byte for byte", len(res.Stdout), len(want))
	}
	if res.StdoutTruncated {
		t.Fatalf("under-cap capture of %d bytes at cap %d reports truncated", len(want), capBytes)
	}
	if res.TimedOut || res.ExitCode != 0 {
		t.Fatalf("command did not complete on its own: %+v", res)
	}
}

// TestBufferedCommandCaptureIsBounded pins the exec-side half of the single
// capture sink: a buffered command whose stdout runs past the cap keeps its
// head and tail around an omission marker and reports StdoutTruncated, so an
// output firehose cannot grow the capture with the stream (#4557). The rg arm
// consumes exactly this flag to discard a corrupted capture.
func TestBufferedCommandCaptureIsBounded(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	content := strings.Repeat("A", 20000-19) + "\nTAIL-MARKER-12345\n"
	flood := filepath.Join(dir, "flood.bin")
	if err := os.WriteFile(flood, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "flood")
	writeExecFixture(t, script, "#!/bin/sh\nexec cat "+shellQuotePath(flood)+"\n")

	capBytes := 4096
	env := NewLocalExecutionEnvironment(dir)
	defer env.Cleanup()
	env.outputCaptureCap = &capBytes
	res, err := env.ExecArgv(context.Background(), script, nil, 10_000, dir, nil)
	if err != nil {
		t.Fatalf("ExecArgv: %v", err)
	}
	if !res.StdoutTruncated {
		t.Fatalf("stdout of %d bytes under a %d-byte cap reported untruncated", len(content), capBytes)
	}
	if len(res.Stdout) > capBytes+len(fmt.Sprintf(outputOmissionMarker, 0))+16 {
		t.Fatalf("capped stdout = %d bytes, want at most the %d-byte cap plus the marker", len(res.Stdout), capBytes)
	}
	if !strings.Contains(res.Stdout, "bytes omitted") {
		t.Fatalf("capped stdout = %q, want an omission marker", res.Stdout)
	}
	if !strings.HasSuffix(res.Stdout, "TAIL-MARKER-12345\n") {
		t.Fatalf("capped stdout lost the tail; ends with %q", lastChars(res.Stdout, 32))
	}
	if res.StderrTruncated {
		t.Fatal("stderr reported truncated on an empty stream")
	}
}

// lastChars is a bounded tail for failure messages.
func lastChars(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[len(s)-n:]
}
