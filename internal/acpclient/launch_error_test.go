package acpclient

import (
	"context"
	"errors"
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

// openFailure opens cmd expecting the launch to fail and returns the
// *LaunchError the failure carries.
func openFailure(ctx context.Context, t *testing.T, cmd *exec.Cmd, resumeID string) (*LaunchError, error) {
	t.Helper()
	s, err := Open(ctx, cmd, cmd.Dir, resumeID, nil, nil, nil)
	if err == nil {
		_ = s.Close()
		t.Fatal("opened a session that should have failed")
	}
	var le *LaunchError
	if !errors.As(err, &le) {
		t.Fatalf("failure is not a *LaunchError: %v", err)
	}
	return le, err
}

func rejectWith(cmd *exec.Cmd, code string) {
	cmd.Env = append(cmd.Env, "EVENER_ACP_TEST_CODE="+code)
}

// triggeredDeadline is a context whose deadline passes when expire is called,
// so a test lets it fire only after the harness reached the state under test.
type triggeredDeadline struct {
	context.Context
	passed chan struct{}
	once   sync.Once
}

func newTriggeredDeadline(t *testing.T) *triggeredDeadline {
	return &triggeredDeadline{Context: t.Context(), passed: make(chan struct{})}
}

func (c *triggeredDeadline) Done() <-chan struct{} { return c.passed }

func (c *triggeredDeadline) Err() error {
	select {
	case <-c.passed:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func (c *triggeredDeadline) expire() { c.once.Do(func() { close(c.passed) }) }

// openFailureAfter opens cmd in the background, waits until the peer writes
// marker in its working directory, runs trigger, and returns the failure the
// open ends with.
func openFailureAfter(ctx context.Context, t *testing.T, cmd *exec.Cmd, marker string, trigger func()) *LaunchError {
	t.Helper()
	type outcome struct {
		s   *Session
		err error
	}
	result := make(chan outcome, 1)
	go func() {
		s, err := Open(ctx, cmd, cmd.Dir, "", nil, nil, nil)
		result <- outcome{s, err}
	}()
	testwait.Until(t, "the peer to write "+marker, func() bool {
		_, err := os.Stat(filepath.Join(cmd.Dir, marker))
		return err == nil
	})
	trigger()
	select {
	case o := <-result:
		if o.err == nil {
			_ = o.s.Close()
			t.Fatal("opened a session that should have failed")
		}
		var le *LaunchError
		if !errors.As(o.err, &le) {
			t.Fatalf("failure is not a *LaunchError: %v", o.err)
		}
		return le
	case <-time.After(testwait.Budget(t)):
		t.Fatal("Open did not return after the trigger")
		return nil
	}
}

func TestExitBeforeInitializeIsRefused(t *testing.T) {
	le, err := openFailure(deadline(t), t, command(t, "stderr-then-exit"), "")
	if le.Step != StepInitialize || le.SessionNew != SessionNewNotSent {
		t.Fatalf("step %q, session/new %v", le.Step, le.SessionNew)
	}
	if le.Exit.Code != 7 || le.Exit.ByEvener {
		t.Fatalf("exit %+v", le.Exit)
	}
	if !strings.Contains(le.Stderr, "stderr-canary") {
		t.Fatalf("stderr %q", le.Stderr)
	}
	if !le.Refused() {
		t.Fatal("an exit before initialize is a refusal")
	}
	if strings.Contains(err.Error(), "stderr-canary") {
		t.Fatalf("stderr leaked into the error text: %v", err)
	}
}

func TestSessionNewErrorIsRefusedAndPrivate(t *testing.T) {
	cmd := command(t, "reject:session/new")
	rejectWith(cmd, "-32603")
	le, err := openFailure(deadline(t), t, cmd, "")
	if le.SessionNew != SessionNewAnswered || le.Step != StepSessionNew {
		t.Fatalf("step %q, session/new %v", le.Step, le.SessionNew)
	}
	if le.Peer == nil || le.Peer.Message != "peer-message-canary" || le.Peer.Code != -32603 {
		t.Fatalf("peer %+v", le.Peer)
	}
	if !le.Exit.ByEvener || !le.Refused() {
		t.Fatalf("exit %+v refused %v", le.Exit, le.Refused())
	}
	if strings.Contains(err.Error(), "peer-message-canary") || strings.Contains(err.Error(), "peer-data-canary") {
		t.Fatalf("peer diagnostics leaked into the error text: %v", err)
	}
}

func TestInitializeAgentInfoIsReported(t *testing.T) {
	cmd := command(t, "no-session-id")
	le, _ := openFailure(deadline(t), t, cmd, "")
	if le.InitializeName != "peer-agent" || le.InitializeVersion != "1.2" {
		t.Fatalf("initialize info %q %q", le.InitializeName, le.InitializeVersion)
	}
}

func TestSessionNewHangIsUncertain(t *testing.T) {
	ctx := newTriggeredDeadline(t)
	le := openFailureAfter(ctx, t, command(t, "stall-new"), "session-new-received", ctx.expire)
	if le.SessionNew != SessionNewPending || !le.DeadlineExceeded {
		t.Fatalf("session/new %v deadline %v", le.SessionNew, le.DeadlineExceeded)
	}
	if le.Refused() {
		t.Fatal("a session/new that may have been created is not a refusal")
	}
	if !le.Exit.ByEvener {
		t.Fatalf("exit %+v: the bind deadline's teardown is Evener's", le.Exit)
	}
}

func TestInitializeHangIsRefused(t *testing.T) {
	ctx := newTriggeredDeadline(t)
	le := openFailureAfter(ctx, t, command(t, "stall"), "initialize-received", ctx.expire)
	if le.Step != StepInitialize || !le.DeadlineExceeded || !le.Refused() {
		t.Fatalf("step %q deadline %v refused %v", le.Step, le.DeadlineExceeded, le.Refused())
	}
	if !le.Exit.ByEvener {
		t.Fatalf("exit %+v: the bind deadline's teardown is Evener's", le.Exit)
	}
}

func TestPreStartFailuresAreRefusedLaunchErrors(t *testing.T) {
	t.Run("invalid command", func(t *testing.T) {
		cmd := command(t, "stream")
		cmd.Env = nil
		le, err := openFailure(deadline(t), t, cmd, "")
		if le.Step != StepSpawn || !le.Refused() || !le.Exit.Confirmed {
			t.Fatalf("step %q refused %v exit %+v", le.Step, le.Refused(), le.Exit)
		}
		if errors.Is(err, ErrStartFailed) {
			t.Fatalf("a rejected command never reached start: %v", err)
		}
	})
	t.Run("cancelled before start", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		cmd := command(t, "stream")
		le, err := openFailure(ctx, t, cmd, "")
		if le.Step != StepSpawn || !le.Refused() || !errors.Is(err, context.Canceled) {
			t.Fatalf("step %q refused %v err %v", le.Step, le.Refused(), err)
		}
	})
	t.Run("resume is never refused", func(t *testing.T) {
		cmd := command(t, "stream")
		cmd.Env = nil
		le, _ := openFailure(deadline(t), t, cmd, "saved-9")
		if le.Fresh || le.Refused() {
			t.Fatalf("fresh %v refused %v", le.Fresh, le.Refused())
		}
	})
}

func TestAnswerWithoutSessionIDIsRefused(t *testing.T) {
	le, _ := openFailure(deadline(t), t, command(t, "no-session-id"), "")
	if le.SessionNew != SessionNewAnswered || !le.Refused() {
		t.Fatalf("session/new %v refused %v", le.SessionNew, le.Refused())
	}
}

// An answer without a session id after a line Evener cannot read may not be the
// answer the harness gave to session/new, so the start stays uncertain.
func TestAnswerWithoutSessionIDAfterUnreadableLineIsUncertain(t *testing.T) {
	le, _ := openFailure(deadline(t), t, command(t, "noise-then-no-session-id"), "")
	if le.SessionNew != SessionNewPending || le.Refused() {
		t.Fatalf("session/new %v refused %v", le.SessionNew, le.Refused())
	}
}

// An authentication error after a line Evener cannot read may not be the
// answer to session/new, so the start is not the refused authentication start.
func TestAuthenticationErrorAfterUnreadableLineIsUncertain(t *testing.T) {
	cmd := command(t, "noise-then-reject:session/new")
	rejectWith(cmd, "-32000")
	le, err := openFailure(deadline(t), t, cmd, "")
	if errors.Is(err, ErrStartAuthRequired) || le.SessionNew != SessionNewPending || le.Refused() {
		t.Fatalf("auth-required %v session/new %v refused %v", errors.Is(err, ErrStartAuthRequired), le.SessionNew, le.Refused())
	}
}

func TestUndecodableSuccessReplyIsUncertain(t *testing.T) {
	le, _ := openFailure(deadline(t), t, command(t, "undecodable-session-id"), "")
	if le.SessionNew != SessionNewPending || le.Refused() {
		t.Fatalf("session/new %v refused %v: the harness replied with a result and may have created a session", le.SessionNew, le.Refused())
	}
	if le.Peer != nil {
		t.Fatalf("peer %+v recorded for a reply that was not an error", le.Peer)
	}
}

func TestNullErrorOnSuccessReplyIsNotAnErrorReply(t *testing.T) {
	le, _ := openFailure(deadline(t), t, command(t, "undecodable-session-id-null-error"), "")
	if le.Refused() || le.Peer != nil || le.SessionNew != SessionNewPending {
		t.Fatalf("session/new %v refused %v peer %+v: \"error\":null is a success reply", le.SessionNew, le.Refused(), le.Peer)
	}
}

// The watcher's verdict on a frame matches the one bind reaches when the SDK
// delivers that frame as the session/new reply, so a reply read just before the
// deadline counts the same as one delivered.
func TestReplyWatcherRecognizesAnswersThatCreateNoSession(t *testing.T) {
	for _, tc := range []struct {
		name  string
		frame string
		want  bool
	}{
		{"error reply", `{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"m"}}`, true},
		{"empty result", `{"jsonrpc":"2.0","id":2,"result":{}}`, true},
		{"empty session id", `{"jsonrpc":"2.0","id":2,"result":{"sessionId":""}}`, true},
		{"null result", `{"jsonrpc":"2.0","id":2,"result":null}`, true},
		{"absent result", `{"jsonrpc":"2.0","id":2}`, true},
		{"empty result with null error", `{"jsonrpc":"2.0","id":2,"result":{},"error":null}`, true},
		{"session id", `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"vendor-7"}}`, false},
		{"undecodable session id", `{"jsonrpc":"2.0","id":2,"result":{"sessionId":5}}`, false},
		{"notification", `{"jsonrpc":"2.0","method":"session/update","params":{}}`, false},
		{"null id", `{"jsonrpc":"2.0","id":null,"result":{}}`, false},
		{"request from the harness", `{"jsonrpc":"2.0","id":9,"method":"fs/read_text_file","params":{}}`, false},
		{"empty result for another id", `{"jsonrpc":"2.0","id":1,"result":{}}`, false},
		{"error reply for another id", `{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"m"}}`, false},
		{"empty result for a string id", `{"jsonrpc":"2.0","id":"2","result":{}}`, false},
		{"empty result for the id spelled another way", `{"jsonrpc":"2.0","id":2.0,"result":{}}`, false},
		{"stray error after a session id under the id spelled another way", `{"jsonrpc":"2.0","id":2.0,"result":{"sessionId":"vendor-7"}}` + "\n" + `{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"m"}}`, false},
		{"stray error after a session id under the id with an exponent", `{"jsonrpc":"2.0","id":20e-1,"result":{"sessionId":"vendor-7"}}` + "\n" + `{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"m"}}`, false},
		{"duplicate after a session id", `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"vendor-7"}}` + "\n" + `{"jsonrpc":"2.0","id":2,"result":{}}`, false},
		{"error that is a string", `{"jsonrpc":"2.0","id":2,"error":"junk"}`, false},
		{"error that is a number", `{"jsonrpc":"2.0","id":2,"error":5}`, false},
		{"error whose code is not a number", `{"jsonrpc":"2.0","id":2,"error":{"code":"x","message":"m"}}`, false},
		{"jsonrpc that is not a string", `{"jsonrpc":2,"id":2,"result":{}}`, false},
		{"error with no fields", `{"jsonrpc":"2.0","id":2,"error":{}}`, true},
		{"empty result without jsonrpc", `{"id":2,"result":{}}`, true},
		{"error reply after a malformed session id frame", `{"jsonrpc":2,"id":2,"result":{"sessionId":"vendor-7"}}` + "\n" + `{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"m"}}`, false},
		{"error reply after a malformed error frame", `{"jsonrpc":"2.0","id":2,"error":"junk"}` + "\n" + `{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"m"}}`, false},
		{"error reply after a malformed frame under the id spelled another way", `{"jsonrpc":2,"id":2.0,"result":{"sessionId":"vendor-7"}}` + "\n" + `{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"m"}}`, false},
		{"error reply after a malformed frame for another id", `{"jsonrpc":2,"id":1,"result":{}}` + "\n" + `{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"m"}}`, true},
		{"error reply after a truncated answer", `{"jsonrpc":"2.0","id":2,"result":{"sessionId":"vendor-7"` + "\n" + `{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"m"}}`, false},
		{"error reply after a line that is not JSON", "starting harness\n" + `{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"m"}}`, false},
		{"error reply after a JSON value that is not an object", "[1]\n" + `{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"m"}}`, false},
		{"error reply after a blank line", "   \n" + `{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"m"}}`, true},
		{"error reply after a session id with no id", `{"jsonrpc":"2.0","result":{"sessionId":"vendor-7"}}` + "\n" + `{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"m"}}`, false},
		{"error reply after a session id under a null id", `{"jsonrpc":"2.0","id":null,"result":{"sessionId":"vendor-7"}}` + "\n" + `{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"m"}}`, false},
		{"error reply after a session id under a string id", `{"jsonrpc":"2.0","id":"2","result":{"sessionId":"vendor-7"}}` + "\n" + `{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"m"}}`, false},
		{"error reply after a notification", `{"jsonrpc":"2.0","method":"session/update","params":{}}` + "\n" + `{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"m"}}`, true},
		{"error reply after a malformed session id frame under a string id", `{"jsonrpc":2,"id":"2","result":{"sessionId":"vendor-7"}}` + "\n" + `{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"m"}}`, false},
		{"error reply after a malformed session id frame with no id", `{"jsonrpc":2,"result":{"sessionId":"vendor-7"}}` + "\n" + `{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"m"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := &promptPipe{Writer: io.Discard}
			if _, err := requests.Write([]byte(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/w","mcpServers":[]}}` + "\n")); err != nil {
				t.Fatal(err)
			}
			w := newReplyWatcher(strings.NewReader(tc.frame+"\n"), requests)
			if _, err := io.Copy(io.Discard, w); err != nil {
				t.Fatal(err)
			}
			if got := w.answeredWithoutSession(); got != tc.want {
				t.Fatalf("answeredWithoutSession = %v, want %v", got, tc.want)
			}
		})
	}
}

// The watcher cannot tell whether the line it dropped was the answer to
// session/new, so a reply after it proves nothing: judging ends there.
func TestReplyWatcherEndsJudgingAtAnOverlongLine(t *testing.T) {
	head := "x" + strings.Repeat(" ", maxWatchedLine)
	errorReply := `{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"m"}}` + "\n"
	for _, tc := range []struct {
		name  string
		after string
		want  bool
	}{
		{"tail that decodes alone", errorReply, false},
		{"reply on the next line", errorReply + errorReply, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := &promptPipe{Writer: io.Discard}
			if _, err := requests.Write([]byte(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/w","mcpServers":[]}}` + "\n")); err != nil {
				t.Fatal(err)
			}
			// Each Read returns bytes of one reader only, so the watcher sees the
			// head overflow before any of the tail arrives.
			w := newReplyWatcher(io.MultiReader(strings.NewReader(head), strings.NewReader(tc.after)), requests)
			if _, err := io.Copy(io.Discard, w); err != nil {
				t.Fatal(err)
			}
			if got := w.answeredWithoutSession(); got != tc.want {
				t.Fatalf("answeredWithoutSession = %v, want %v", got, tc.want)
			}
		})
	}
}

// A line longer than maxWatchedLine ends judging however the stream is split
// into reads, including when one read holds the whole line and its newline.
func TestReplyWatcherEndsJudgingAtAnOverlongLineHeldInOneRead(t *testing.T) {
	requests := &promptPipe{Writer: io.Discard}
	w := newReplyWatcher(strings.NewReader(""), requests)
	if _, err := requests.Write([]byte(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/w","mcpServers":[]}}` + "\n")); err != nil {
		t.Fatal(err)
	}
	errorReply := `{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"m"}}`
	padded := `{"jsonrpc":"2.0","id":2,` + strings.Repeat(" ", maxWatchedLine) + `"error":{"code":-32603,"message":"m"}}`
	w.scan([]byte(padded + "\n" + errorReply + "\n"))
	if w.answeredWithoutSession() {
		t.Fatal("an overlong line in one read left the start refusable")
	}
}

// A line read before session/new is recorded cannot answer it, so only the
// lines after the request raise doubt.
func TestReplyWatcherDoubtsOnlyLinesReadAfterSessionNew(t *testing.T) {
	requests := &promptPipe{Writer: io.Discard}
	w := newReplyWatcher(strings.NewReader(""), requests)
	w.scan([]byte("starting harness\n"))
	w.scan([]byte(strings.Repeat(" ", maxWatchedLine+1)))
	w.scan([]byte("tail\n"))
	if _, err := requests.Write([]byte(`{"jsonrpc":"2.0","id":2,"method":"session/new","params":{"cwd":"/w","mcpServers":[]}}` + "\n")); err != nil {
		t.Fatal(err)
	}
	w.scan([]byte(`{"jsonrpc":"2.0","id":2,"error":{"code":-32603,"message":"m"}}` + "\n"))
	if !w.answeredWithoutSession() {
		t.Fatal("lines read before session/new was sent ended judging")
	}
}

// An error reply for a request other than the binding in flight is not the
// peer's answer to it, so it is not recorded as the peer's error.
func TestForeignErrorReplyIsNotThePeersError(t *testing.T) {
	le, _ := openFailure(deadline(t), t, command(t, "foreign-error-then-exit"), "")
	if le.Peer != nil {
		t.Fatalf("peer %+v recorded for an error reply to another request", le.Peer)
	}
	if le.Step != StepSessionNew || !le.Exit.Confirmed || le.Exit.ByEvener || le.SessionNew != SessionNewPending {
		t.Fatalf("step %v exit %+v session/new %v", le.Step, le.Exit, le.SessionNew)
	}
}

func TestResumeFailureIsNeverRefused(t *testing.T) {
	cmd := command(t, "reject:session/resume")
	rejectWith(cmd, "-32603")
	le, _ := openFailure(deadline(t), t, cmd, "saved-8")
	if le.Fresh || le.Refused() {
		t.Fatalf("fresh %v refused %v", le.Fresh, le.Refused())
	}
}

func TestContextCancelIsAttributedToEvener(t *testing.T) {
	base := command(t, "stall")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := exec.CommandContext(ctx, base.Path)
	cmd.Dir, cmd.Env = base.Dir, base.Env
	le := openFailureAfter(t.Context(), t, cmd, "initialize-received", cancel)
	if !le.Exit.ByEvener {
		t.Fatalf("exit %+v", le.Exit)
	}
}

func TestLastStderrLineIsCaptured(t *testing.T) {
	le, _ := openFailure(deadline(t), t, command(t, "last-line"), "")
	if !strings.Contains(le.Stderr, "final-canary") {
		t.Fatalf("stderr %q", le.Stderr)
	}
}

func TestChattyStderrDoesNotBlockOpen(t *testing.T) {
	cmd := command(t, "chatty-stderr")
	s, err := Open(deadline(t), cmd, cmd.Dir, "", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

// killStderrHolderAtCleanup kills the descendant the peer started in dir.
func killStderrHolderAtCleanup(t *testing.T, dir string) {
	t.Cleanup(func() {
		pid, err := os.ReadFile(filepath.Join(dir, "grandchild.pid"))
		if err != nil {
			return
		}
		if n, err := strconv.Atoi(string(pid)); err == nil {
			if p, err := os.FindProcess(n); err == nil {
				_ = p.Kill()
			}
		}
	})
}

func TestGrandchildHoldingStderrDoesNotDelayTeardown(t *testing.T) {
	cmd := command(t, "grandchild-stderr")
	killStderrHolderAtCleanup(t, cmd.Dir)
	begin := time.Now()
	openFailure(deadline(t), t, cmd, "")
	elapsed := time.Since(begin)
	// The grandchild outlives the harness's group kill and holds stderr open, so
	// teardown waits out the grace period and no longer.
	// The descendant sleeps far longer than the bound, so the upper bound
	// still proves the grace limits the wait, with slack for a loaded runner.
	if elapsed < 400*time.Millisecond || elapsed > 10*time.Second {
		t.Fatalf("teardown took %v", elapsed)
	}
}

func TestEvenerCancelThatTerminatesIsAttributedToEvener(t *testing.T) {
	base := command(t, "stall")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cmd := exec.CommandContext(ctx, base.Path)
	cmd.Dir, cmd.Env = base.Dir, base.Env
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	le := openFailureAfter(t.Context(), t, cmd, "initialize-received", cancel)
	if !le.Exit.ByEvener {
		t.Fatalf("exit %+v", le.Exit)
	}
}

func TestCleanCloseDoesNotWaitForStderr(t *testing.T) {
	cmd := command(t, "stderr-holder")
	killStderrHolderAtCleanup(t, cmd.Dir)
	s, err := Open(deadline(t), cmd, cmd.Dir, "", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	begin := time.Now()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// The descendant holds stderr open for 30 s, so a Close that waited for the
	// drain would run to the bound.
	if elapsed := time.Since(begin); elapsed > 10*time.Second {
		t.Fatalf("close took %v", elapsed)
	}
	pid, err := os.ReadFile(filepath.Join(cmd.Dir, "grandchild.pid"))
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(string(pid))
	if err != nil {
		t.Fatal(err)
	}
	holder, err := os.FindProcess(n)
	if err != nil {
		t.Fatal(err)
	}
	if holder.Signal(syscall.Signal(0)) != nil {
		t.Fatal("the descendant exited, so Close was not tested against a held stderr")
	}
}

func TestProtocolMismatchIsRefused(t *testing.T) {
	le, _ := openFailure(deadline(t), t, command(t, "bad-version"), "")
	if !le.ProtocolMismatch || le.Step != StepInitialize || !le.Refused() {
		t.Fatalf("mismatch %v step %q refused %v", le.ProtocolMismatch, le.Step, le.Refused())
	}
}

// reapedState runs argv to completion and returns its process state, killing
// the process first when kill is set.
func reapedState(t *testing.T, kill bool, argv ...string) *os.ProcessState {
	t.Helper()
	cmd := exec.Command(argv[0], argv[1:]...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	if kill {
		_ = cmd.Process.Kill()
	}
	_ = cmd.Wait()
	return cmd.ProcessState
}

// A kill Evener sent to a harness that had already exited on its own did not
// end it: only a process that died to that kill, or one Evener's own command
// cancellation stopped, is Evener's doing.
func TestExitIsAttributedToEvenerOnlyWhenItsStopEndedTheProcess(t *testing.T) {
	exitedOnItsOwn := reapedState(t, false, "sh", "-c", "exit 7")
	killed := reapedState(t, true, "sleep", "30")
	for _, tc := range []struct {
		name             string
		state            *os.ProcessState
		canceled, killed bool
		want             bool
	}{
		{"exited on its own before teardown's kill", exitedOnItsOwn, false, true, false},
		{"killed by teardown", killed, false, true, true},
		{"cancel that the harness answered by exiting", exitedOnItsOwn, true, false, true},
		{"no stop attempt", exitedOnItsOwn, false, false, false},
		{"died to a signal nobody sent", killed, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := exitOf(tc.state, tc.canceled, tc.killed).ByEvener; got != tc.want {
				t.Fatalf("ByEvener = %v, want %v", got, tc.want)
			}
		})
	}
}

func openBound(t *testing.T, mode string, secrets map[string]string, args ...string) *Session {
	t.Helper()
	cmd := command(t, mode)
	cmd.Args = append(cmd.Args, args...)
	s, err := Open(deadline(t), cmd, cmd.Dir, "", nil, nil, secrets)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func waitDone(t *testing.T, s *Session) {
	t.Helper()
	select {
	case <-s.Done():
	case <-time.After(testwait.Budget(t)):
		t.Fatal("harness did not end")
	}
}

func TestEndedReportsAHarnessThatExitedAfterBind(t *testing.T) {
	s := openBound(t, "exit-after-bind", nil)
	waitDone(t, s)
	le := s.Ended()
	if le == nil {
		t.Fatal("Ended is nil after Done")
	}
	if le.Step != StepRunning || le.Fresh {
		t.Fatalf("step %q fresh %v", le.Step, le.Fresh)
	}
	if le.Exit.Code != 5 || !le.Exit.Confirmed || le.Exit.ByEvener {
		t.Fatalf("exit %+v", le.Exit)
	}
	if le.Elapsed <= 0 {
		t.Fatalf("elapsed %v", le.Elapsed)
	}
	if !strings.Contains(le.Stderr, "ended-canary") {
		t.Fatalf("stderr %q", le.Stderr)
	}
	if le.InitializeName != "peer-agent" || le.InitializeVersion != "1.2" {
		t.Fatalf("initialize identity %q %q", le.InitializeName, le.InitializeVersion)
	}
}

func TestEndedScrubsHandedSecrets(t *testing.T) {
	const handedArg = "handed-argument-0123"
	s := openBound(t, "exit-after-bind", map[string]string{handedArg: "<arg 1>"}, "first", handedArg)
	waitDone(t, s)
	le := s.Ended()
	if strings.Contains(le.Stderr, handedArg) || !strings.Contains(le.Stderr, "<arg 1>") {
		t.Fatalf("stderr %q", le.Stderr)
	}
}

func TestEndedAfterCloseIsEvenersKill(t *testing.T) {
	s := openBound(t, "advertise", nil)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	le := s.Ended()
	if le == nil || !le.Exit.ByEvener || !le.Exit.Confirmed {
		t.Fatalf("ended %+v", le)
	}
}

func TestEndedBeforeDoneIsNil(t *testing.T) {
	s := openBound(t, "advertise", nil)
	if le := s.Ended(); le != nil {
		t.Fatalf("ended %+v while running", le)
	}
}

func TestCloseAfterTheHarnessEndedWaitsForItsStderr(t *testing.T) {
	cmd := command(t, "exit-after-bind-stderr-holder")
	killStderrHolderAtCleanup(t, cmd.Dir)
	s, err := Open(deadline(t), cmd, cmd.Dir, "", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitDone(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	returned := time.Now()
	// A descendant holds stderr open after the harness exited on its own, so
	// Close waits out the grace period, counted from the reap, and no longer.
	// The descendant sleeps far longer than the bound, so the upper bound still
	// proves the grace limits the wait, with slack for a loaded runner.
	if returned.Before(s.reapedAt.Add(400*time.Millisecond)) || returned.Sub(s.reapedAt) > 10*time.Second {
		t.Fatalf("close returned %v after the reap", returned.Sub(s.reapedAt))
	}
}

func TestLateCloseAfterTheHarnessEndedDoesNotWaitForStderr(t *testing.T) {
	cmd := command(t, "exit-after-bind-stderr-holder")
	killStderrHolderAtCleanup(t, cmd.Dir)
	s, err := Open(deadline(t), cmd, cmd.Dir, "", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	waitDone(t, s)
	// The grace is measured from the reap, so a Close after it has elapsed has
	// nothing left to wait for even though the descendant still holds stderr.
	testwait.Until(t, "the stderr grace after the reap to pass", func() bool {
		return time.Now().After(s.reapedAt.Add(stderrWait))
	})
	begin := time.Now()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// A tripwire, not a timing measurement: a Close that waited afresh would
	// take the whole 500 ms grace, so any elapsed time near it fails.
	if elapsed := time.Since(begin); elapsed > 300*time.Millisecond {
		t.Fatalf("close took %v", elapsed)
	}
}
