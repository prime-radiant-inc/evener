package job

import (
	"errors"
	"time"

	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/jobstore"
)

const (
	FinalizeAttempts      = 5
	finalizeRetryDelay    = 20 * time.Millisecond
	FinalizeMaxRetryDelay = 50 * time.Millisecond
)

// Finalization persists a completed job through its designated notification path.
type Finalization func() error

func (finalize Finalization) WithRetry(clk clock.Clock) error {
	var err error
	for attempt := range FinalizeAttempts {
		err = finalize()
		if err == nil {
			return nil
		}
		if attempt+1 < FinalizeAttempts {
			clk.Sleep(FinalizeBackoff(attempt))
		}
	}
	return err
}

func (finalize Finalization) UntilDurable(clk clock.Clock) {
	attempt := 0
	for {
		if err := finalize(); err == nil || errors.Is(err, jobstore.ErrStoreClosed) {
			return
		}
		clk.Sleep(FinalizeBackoff(attempt))
		attempt++
	}
}

func FinalizeBackoff(attempt int) time.Duration {
	return backoff.Delay(attempt, finalizeRetryDelay, FinalizeMaxRetryDelay)
}

func TerminalDecision(stopStatus jobstore.Status, stopReason string, exitCode int, signalName string, timedOut bool, waitErr error) (jobstore.Status, string) {
	if stopStatus != "" {
		return stopStatus, stopReason
	}
	if timedOut {
		return jobstore.StatusStopped, "run_timeout"
	}
	if waitErr != nil {
		return jobstore.StatusFailed, "wait_failed"
	}
	if exitCode == 0 {
		return jobstore.StatusCompleted, "exit_zero"
	}
	// A signalled or nonzero exit is the COMMAND's outcome, not the job
	// system's failure: the machinery launched, supervised, and reaped the
	// process fine. Only the wait/supervision arms above stay StatusFailed.
	if exitCode < 0 {
		if signalName == "" {
			return jobstore.StatusCommandKilled, "killed_by_signal"
		}
		return jobstore.StatusCommandKilled, "killed_by_signal: " + signalName
	}
	return jobstore.StatusCommandExitedNonzero, "exit_nonzero"
}
