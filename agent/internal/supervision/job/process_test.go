package job

import (
	"context"
	"errors"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
)

// The terminal decision splits the command's outcome from the job system's:
// a reaped process that exited nonzero is a COMMAND failure (the job ran it
// fine — the three-way split of tool-call-failed / job-failed / job-ran-a-
// command-that-failed), a signalled process is a COMMAND kill, and only
// supervision failures remain job failures.
func TestShellTerminalDecisionSplitsCommandOutcomeFromJobFailure(t *testing.T) {
	t.Parallel()
	waitErr := errors.New("wait failed")
	tests := []struct {
		name       string
		exitCode   int
		signalName string
		timedOut   bool
		waitErr    error
		wantStatus jobstore.Status
		wantReason string
	}{
		{
			name:       "clean exit",
			exitCode:   0,
			wantStatus: jobstore.StatusCompleted,
			wantReason: "exit_zero",
		},
		{
			name:       "command exited nonzero",
			exitCode:   7,
			wantStatus: jobstore.StatusCommandExitedNonzero,
			wantReason: "exit_nonzero",
		},
		{
			name:       "command killed by named signal",
			exitCode:   -9,
			signalName: "SIGKILL",
			wantStatus: jobstore.StatusCommandKilled,
			wantReason: "killed_by_signal: SIGKILL",
		},
		{
			name:       "command killed by unnamed signal",
			exitCode:   -9,
			wantStatus: jobstore.StatusCommandKilled,
			wantReason: "killed_by_signal",
		},
		{
			name:       "runtime timeout",
			timedOut:   true,
			wantStatus: jobstore.StatusStopped,
			wantReason: "run_timeout",
		},
		{
			name:       "supervision wait failed",
			waitErr:    waitErr,
			wantStatus: jobstore.StatusFailed,
			wantReason: "wait_failed",
		},
		{
			// The executor reports a non-exit wait failure beside exit code 127.
			name:       "supervision wait failed beside the executor's exit code",
			exitCode:   127,
			waitErr:    waitErr,
			wantStatus: jobstore.StatusFailed,
			wantReason: "wait_failed",
		},
		{
			name:       "runtime timeout beats a wait error",
			exitCode:   127,
			timedOut:   true,
			waitErr:    waitErr,
			wantStatus: jobstore.StatusStopped,
			wantReason: "run_timeout",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			status, reason := TerminalDecision("", "", tt.exitCode, tt.signalName, tt.timedOut, tt.waitErr)
			if status != tt.wantStatus || reason != tt.wantReason {
				t.Fatalf("decision = (%q, %q), want (%q, %q)", status, reason, tt.wantStatus, tt.wantReason)
			}
			if !status.IsTerminal() {
				t.Fatalf("status %q must be terminal", status)
			}
		})
	}
	// An explicit stop still dominates every signal below it and passes
	// through verbatim.
	status, reason := TerminalDecision(jobstore.StatusStopped, "stopped_by_parent", 7, "SIGKILL", true, waitErr)
	if status != jobstore.StatusStopped || reason != "stopped_by_parent" {
		t.Fatalf("stop must win: got (%q, %q)", status, reason)
	}
}

func TestStartOnlyContextSeesPreCanceledParent(t *testing.T) {
	t.Parallel()
	parent, cancel := context.WithCancel(context.Background())
	cancel()
	startCtx, detach := NewStartOnlyContext(parent)
	detach()

	select {
	case <-startCtx.Done():
	case <-time.After(30 * time.Second):
		t.Fatal("start-only context did not observe pre-canceled parent")
	}
	if startCtx.Err() == nil {
		t.Fatal("start-only context Err() = nil, want cancellation")
	}
}

func TestStartOnlyContextIgnoresCancellationAfterDetach(t *testing.T) {
	t.Parallel()
	parent, cancel := context.WithCancel(context.Background())
	startCtx, detach := NewStartOnlyContext(parent)
	detach()
	cancel()

	select {
	case <-startCtx.Done():
		t.Fatal("start-only context cancelled after detach")
	// Negative wait: asserts detach severed propagation, so Done()
	// must NOT fire in this window. There is no completion signal to await
	// instead; kept short by design since lengthening it only slows the suite
	// without proving more (the assertion above already catches a late fire
	// were the window longer).
	case <-time.After(100 * time.Millisecond):
	}
	if startCtx.Err() != nil {
		t.Fatalf("start-only context Err() = %v, want nil", startCtx.Err())
	}
}

func TestClampShellBlockTimeoutMS(t *testing.T) {
	t.Parallel()
	cases := []struct{ in, want int }{
		{0, DefaultBlockTimeoutMS},
		{-1, MinBlockTimeoutMS},
		{MinBlockTimeoutMS - 1, MinBlockTimeoutMS},
		{MinBlockTimeoutMS, MinBlockTimeoutMS},
		{MinBlockTimeoutMS + 1, MinBlockTimeoutMS + 1},
		{MaxBlockTimeoutMS, MaxBlockTimeoutMS},
		{MaxBlockTimeoutMS + 1, MaxBlockTimeoutMS},
	}
	for _, tc := range cases {
		if got := ClampBlockTimeoutMS(tc.in); got != tc.want {
			t.Errorf("ClampBlockTimeoutMS(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// The start-only context reports no deadline and no values, and once detached
// it ignores a cancellation of its own.
func TestStartOnlyContextHasNoDeadlineOrValuesAndIgnoresCancelAfterDetach(t *testing.T) {
	t.Parallel()
	ctx, detach := NewStartOnlyContext(context.Background())
	if deadline, ok := ctx.Deadline(); ok {
		t.Fatalf("Deadline = %v, want none", deadline)
	}
	if got := ctx.Value(struct{}{}); got != nil {
		t.Fatalf("Value = %v, want nil", got)
	}
	detach()
	ctx.Cancel(context.Canceled)
	if err := ctx.Err(); err != nil {
		t.Fatalf("Err = %v after cancel following detach, want nil", err)
	}
}

// A command started from an already-canceled context is canceled from the
// start, and canceling without a cause reads as plain cancellation.
func TestStartOnlyContextFromACanceledParentIsCanceled(t *testing.T) {
	t.Parallel()
	parent, cancel := context.WithCancel(context.Background())
	cancel()
	ctx, _ := NewStartOnlyContext(parent)
	if err := ctx.Err(); err == nil {
		t.Fatal("a context started from a canceled parent must report canceled")
	}

	fresh, detach := NewStartOnlyContext(context.Background())
	defer detach()
	fresh.Cancel(nil)
	if err := fresh.Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("Err after cancel(nil) = %v, want context.Canceled", err)
	}
}

// TestStartOnlyContextDelegatesDeadlineAndValue covers the Deadline and Value
// methods, which forward to the parent context.
func TestStartOnlyContextDelegatesDeadlineAndValue(t *testing.T) {
	t.Parallel()
	type ctxKey struct{}
	deadline := time.Now().Add(time.Hour)
	parent, cancel := context.WithDeadline(context.WithValue(context.Background(), ctxKey{}, "v"), deadline)
	defer cancel()

	startCtx, detach := NewStartOnlyContext(parent)
	defer detach()

	gotDeadline, ok := startCtx.Deadline()
	if !ok || !gotDeadline.Equal(deadline) {
		t.Fatalf("Deadline() = (%v, %v), want (%v, true)", gotDeadline, ok, deadline)
	}
	if got := startCtx.Value(ctxKey{}); got != "v" {
		t.Fatalf("Value(ctxKey) = %v, want v", got)
	}
}

func TestBackoffDelayCallersKeepTheirSchedules(t *testing.T) {
	ms := time.Millisecond
	for attempt, want := range []time.Duration{20 * ms, 40 * ms, 50 * ms, 50 * ms} {
		if got := FinalizeBackoff(attempt); got != want {
			t.Fatalf("FinalizeBackoff(%d) = %v, want %v", attempt, got, want)
		}
	}
}
