// Package job supervises shell processes and their durable output.
package job

import (
	"context"
	"io"
	"sync/atomic"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/execsupport/procgroup"
)

const (
	DefaultBlockTimeoutMS = 120000
	MinBlockTimeoutMS     = 1000
	MaxBlockTimeoutMS     = 600000
)

// PhaseProcessRunning is the running shell job's supervision phase while its
// process runs.
const PhaseProcessRunning = "process_running"

type WaitResult struct {
	ExitCode   int
	SignalName string
	Err        error
}

type Process struct {
	clock    clock.Clock
	wait     chan WaitResult
	deadline <-chan struct{}
	TimedOut atomic.Bool
	Signal   func()
}

// Start covers sandbox startup with the runtime deadline. Register the signal
// and process identity before reaping: Stop may already be waiting for them.
// On startup failure the process still reports whether its deadline fired.
func Start(ctx context.Context, clk clock.Clock, se execenv.StreamingExecutor, command, dir string, maxRuntimeMS int, out io.Writer, register func(signal func(), pid int)) (*Process, error) {
	startCtx, detachStartCtx := NewStartOnlyContext(ctx)
	p := &Process{clock: clk, wait: make(chan WaitResult, 1)}
	started, processDone := make(chan struct{}), make(chan struct{})
	if maxRuntimeMS > 0 {
		timeoutCh := make(chan struct{})
		p.deadline = timeoutCh
		timer := clk.NewTimer(time.Duration(maxRuntimeMS) * time.Millisecond)
		go func() {
			defer timer.Stop()
			select {
			case <-timer.C():
				p.TimedOut.Store(true)
				startCtx.Cancel(context.DeadlineExceeded)
				select {
				case <-started:
					p.Signal()
				case <-processDone:
				}
				close(timeoutCh)
			case <-processDone:
			}
		}()
	}
	handle, err := se.StreamCommand(startCtx, command, dir, nil, out)
	detachStartCtx()
	if err != nil {
		close(processDone)
		return p, err
	}
	p.Signal = handle.Signal
	close(started)
	register(handle.Signal, handle.Pid)
	go func() {
		code, err := handle.Wait()
		signalName := ""
		if handle.SignalName != nil {
			signalName = handle.SignalName()
		}
		close(processDone)
		p.wait <- WaitResult{ExitCode: code, SignalName: signalName, Err: err}
	}()
	return p, nil
}

// Wait consumes the single exit result after backgrounding or promotion.
func (p *Process) Wait() WaitResult {
	return <-p.wait
}

type WakeReason int

const (
	Exited WakeReason = iota
	RuntimeDeadline
	BlockDeadline
	Cancelled
)

// Foreground keeps the wait timer alive through foreground settlement. Only
// BlockDeadline leaves the exit result for a subsequent Wait.
type Foreground struct {
	Reason  WakeReason
	Result  WaitResult
	Started time.Time
	timer   clock.Timer
}

func (w Foreground) Stop() {
	if w.timer != nil {
		w.timer.Stop()
	}
}

func (p *Process) WaitForeground(ctx context.Context, blockTimeout time.Duration, waitForRuntimeDeadline bool) Foreground {
	w := Foreground{Started: p.clock.Now()}
	var blockTimerCh <-chan time.Time
	if !waitForRuntimeDeadline || p.deadline == nil {
		w.timer = p.clock.NewTimer(blockTimeout)
		blockTimerCh = w.timer.C()
	}
	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}
	select {
	case w.Result = <-p.wait:
		w.Reason = Exited
	case <-p.deadline:
		w.Reason = RuntimeDeadline
		w.Result = p.Wait()
	case <-blockTimerCh:
		w.Reason = BlockDeadline
	case <-ctxDone:
		p.Signal()
		w.Reason = Cancelled
		w.Result = p.Wait()
	}
	return w
}

// ClampBlockTimeoutMS applies the foreground wait bounds before launch.
func ClampBlockTimeoutMS(timeoutMS int) int {
	if timeoutMS == 0 {
		return DefaultBlockTimeoutMS
	}
	if timeoutMS < MinBlockTimeoutMS {
		return MinBlockTimeoutMS
	}
	if timeoutMS > MaxBlockTimeoutMS {
		return MaxBlockTimeoutMS
	}
	return timeoutMS
}

// ReapBackgroundProcessGroup ends the record's process group when the record
// names a running background shell job and the group's leader still carries the
// recorded start time. It reports whether it signaled the group at all.
//
// The group is killed at once, with no SIGTERM grace: the owning daemon is gone,
// so the job owes nobody a graceful stop, and a grace period cannot be made
// safe. A SIGTERM that ended the leader would let init reap it and free its pid,
// and the fresh identity check needed before any escalation would then refuse to
// signal — leaving descendants that ignore SIGTERM alive and holding their
// ports. One verified SIGKILL ends the whole group instead.
func ReapBackgroundProcessGroup(rec *jobstore.JobRecord) bool {
	if rec == nil || !rec.Background || rec.Status != jobstore.StatusRunning ||
		rec.ProcessGroupID <= 0 || rec.ProcessStartTime == nil {
		return false
	}
	pgid, started := rec.ProcessGroupID, *rec.ProcessStartTime
	if !processIdentityMatches(pgid, started) {
		return false
	}
	procgroup.Kill(pgid)
	return true
}

// processIdentityMatches reports whether pid is still the process the durable
// record names. An unreadable start time is a mismatch: doubt never signals.
func processIdentityMatches(pid int, started time.Time) bool {
	live, ok := procgroup.ProcessStartTime(pid)
	return ok && live.Equal(started)
}
