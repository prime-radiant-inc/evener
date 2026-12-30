package agent

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
)

const (
	// shellRideWholeBytes is the ride-whole threshold: completed output at or below
	// this rides back inline (ephemeral, no durable job); above it the output
	// becomes a navigable handle (job_id + a small peek tail). Kept small so the
	// tool manages the agent's context instead of auto-injecting large output.
	shellRideWholeBytes = 6 * 1024
	// shellDefaultTailBytes is the small peek tail shown inline when output
	// exceeds the ride-whole budget, and for running-job snapshots. The full
	// output stays in the OutputStore, reachable via the job transcript_ref.
	shellDefaultTailBytes = 1024
	// shellInlineOutputBytes is the read budget for delegate report output
	// (a bounded final result, not raw logs); shell peeks use shellDefaultTailBytes.
	shellInlineOutputBytes = 64 * 1024
)

var errDelayedShellStartForwardFailed = errors.New("delayed shell start forward failed")
var errDelayedShellStartForwardTerminalFailed = errors.New("delayed shell start forward terminal append failed")

type shellMode string

const (
	shellModeForeground shellMode = "foreground"
	shellModeBackground shellMode = "background"
	shellModeDetached   shellMode = "detached"
)

type shellArgs struct {
	Command     string
	Description string
	// Intent is the tool call's `intent` argument (see ctxToolCallIntent):
	// Intent is the tool call's `intent` argument (see tool.IntentFromContext):
	// why the model says it is running the command. Stamped onto the job
	// record so job surfaces can show it with the command.
	Intent                 string
	Mode                   shellMode
	Background             bool
	BlockTimeoutMS         int
	MaxRuntimeMS           int
	WaitForRuntimeDeadline bool
	// NotifyOnKeptSync arms the normal owner terminal notification for a
	// retained foreground shell job (used by nested run_code calls whose outer
	// cell output may omit the job_id, letting outer-round settlement consume
	// the notification only when surfaced). Direct shell calls leave this false
	// so finalizeKeptSync avoids duplicate inline notifications.
	NotifyOnKeptSync bool
	// WorkingDir is the resolved, validated absolute directory the command
	// runs in: env.WorkingDirectory() by default, or the shell tool's
	// optional model-supplied `cwd` argument once resolved and checked against
	// the active command policy (resolveShellWorkingDir). It rides onto the
	// job record so manage_worktree remove/sweep's live-work guard can see
	// which worktree, if any, a background shell job is running under (spec
	// §5 remove step 4, §7 liveWorkUnder).
	WorkingDir string
}

type shellResult struct {
	JobID               string
	Type                string
	Status              string
	Reason              string
	RunningInBackground bool
	TimedOut            bool
	// WaitElapsedMS is the measured foreground wait for a promoted command:
	// how long the tool actually blocked before the wait bound expired and the
	// command became a durable background job. Zero for every non-promoted
	// result. It lets the model's pacing arithmetic use the real wait
	// (~max_wait_ms) rather than the command's intended duration (#501).
	WaitElapsedMS int64
	ExitCode      *int
	Output        string
	Truncated     bool
	TotalBytes    int64
	DroppedBytes  int64
	// settle is non-nil when the command finished within its max_wait_ms bound.
	// Calling settle(true) commits the delayed job (making it durable) and
	// finalizes it, returning its job_id. Calling settle(false) discards the
	// delayed job (ephemeral result). See complete-or-handle invariant (spec §0.6).
	settle func(keep bool) string
}

// shellNotStarted is the result of a command Evener could not start. Its text is
// all that tells the model and the person why.
func shellNotStarted(err error) shellResult {
	return shellStartFailure(fmt.Sprintf("shell start failed: %v", err))
}

// shellNotRecorded settles run, whose start commitDelayedShell could not record
// for err, and is its result. The command is not kept, but what it did stands.
func (jm *jobManager) shellNotRecorded(run *runningJob, err error) shellResult {
	if errors.Is(err, errDelayedShellStartForwardTerminalFailed) {
		go jm.shellFinalization(run.rec.JobID, jobstore.StatusFailed, "forward_failed", nil).UntilDurable(jm.clock)
	} else if !errors.Is(err, errDelayedShellStartForwardFailed) {
		jm.discardDelayedShell(run)
	}
	return shellStartFailure(fmt.Sprintf("The command started, but Evener could not record its job and stopped it: %v\nIt may already have changed something: check before you run it again.", err))
}

func shellStartFailure(text string) shellResult {
	return shellResult{
		Type:   string(jobstore.JobShell),
		Status: string(jobstore.StatusFailed),
		Reason: "start_failed",
		Output: text,
	}
}

type delegateShellReceipt struct {
	mu         sync.Mutex
	controller *delegateTreeController
	token      delegateWorkToken
	jobID      string
	committed  bool
	resolved   bool
}

func (receipt *delegateShellReceipt) commit(cancel context.CancelFunc) error {
	if receipt == nil {
		return nil
	}
	receipt.mu.Lock()
	defer receipt.mu.Unlock()
	if receipt.resolved || receipt.committed {
		return nil
	}
	cancelNow, err := receipt.controller.CommitShellWork(receipt.token, receipt.jobID, cancel)
	if err != nil {
		return err
	}
	receipt.committed = true
	if cancelNow {
		cancel()
	}
	return nil
}

func (receipt *delegateShellReceipt) abort() {
	if receipt == nil {
		return
	}
	receipt.mu.Lock()
	defer receipt.mu.Unlock()
	if receipt.resolved || receipt.committed {
		return
	}
	_ = receipt.controller.AbortShellWork(receipt.token)
	receipt.resolved = true
}

func (receipt *delegateShellReceipt) finish() {
	if receipt == nil {
		return
	}
	receipt.mu.Lock()
	defer receipt.mu.Unlock()
	if receipt.resolved {
		return
	}
	if receipt.committed {
		_, _ = receipt.controller.ReportShellFinished(receipt.token, receipt.jobID)
	} else {
		_ = receipt.controller.AbortShellWork(receipt.token)
	}
	receipt.resolved = true
}

type shellOutputWriter struct {
	jm     *jobManager
	jobID  string
	output *jobstore.OutputStore
}

func (w shellOutputWriter) Write(b []byte) (int, error) {
	return w.jm.appendJobOutput(w.jobID, w.output, b)
}

func runShell(ctx context.Context, jm *jobManager, se execenv.StreamingExecutor, args shellArgs) shellResult {
	blockTimeout := time.Duration(job.ClampBlockTimeoutMS(args.BlockTimeoutMS)) * time.Millisecond
	if ctx != nil {
		select {
		case <-ctx.Done():
			return shellNotStarted(ctx.Err())
		default:
		}
	}

	run, err := jm.newDelayedShell(args)
	if err != nil {
		return shellNotStarted(err)
	}

	writer := shellOutputWriter{jm: jm, jobID: run.rec.JobID, output: run.output}
	process, err := job.Start(ctx, jm.clock, se, args.Command, args.WorkingDir, args.MaxRuntimeMS, writer, func(signal func(), pid int) {
		jm.setShellSignal(run, signal)
		jm.setShellProcessIdentity(run, pid)
	})
	if err != nil {
		if process.TimedOut.Load() {
			return jm.finishForegroundRuntimeTimeout(run, job.WaitResult{ExitCode: 124, Err: err})
		}
		jm.discardDelayedShell(run)
		return shellNotStarted(err)
	}

	if args.Background {
		if err := jm.commitDelayedShell(run); err != nil {
			process.Signal()
			return jm.shellNotRecorded(run, err)
		}
		jm.armLongRunningReminder()
		go jm.finalizeShellWhenDone(run, process)
		return shellResult{
			JobID:               run.rec.JobID,
			Type:                string(run.rec.Type),
			Status:              string(jobstore.StatusRunning),
			RunningInBackground: true,
		}
	}

	wake := process.WaitForeground(ctx, blockTimeout, args.WaitForRuntimeDeadline)
	defer wake.Stop()
	wait := wake.Result
	switch wake.Reason {
	case job.Exited:
		if jm.shellBeforeWaitTimeoutDecision != nil {
			jm.shellBeforeWaitTimeoutDecision(&process.TimedOut)
		}
		if process.TimedOut.Load() {
			return jm.finishForegroundRuntimeTimeout(run, wait)
		}
		status, reason, exitCode := jm.shellTerminalWithSignal(run, wait.ExitCode, wait.SignalName, process.TimedOut.Load(), wait.Err)
		output, total, truncated, _ := job.FullOutput(run.output)
		// complete-or-handle (spec §0.6): defer keep/discard so marshalShellToolResult
		// can apply both layers (embed budget + tool-result char bound) before deciding.
		settle := func(keep bool) string {
			if !keep {
				jm.discardDelayedShell(run)
				return ""
			}
			if err := jm.commitDelayedShell(run); err != nil {
				jm.discardDelayedShell(run)
				return ""
			}
			if args.NotifyOnKeptSync {
				// Nested run_code shell calls can discard or summarize the job
				// handle in the outer reply, so arm the durable terminal
				// notification and let outer-round settlement consume it only
				// when surfaced.
				finalize := jm.shellFinalization(run.rec.JobID, status, reason, exitCode)
				if err := finalize.WithRetry(jm.clock); err != nil {
					go finalize.UntilDurable(jm.clock)
				}
			} else if err := jm.finalizeKeptSync(run, status, reason, exitCode); err != nil {
				// finalizeKeptSync writes the terminal event without arming owner
				// notification (spec §6.4d: synchronous completion needs no duplicate
				// terminal notification). Retry that same no-notification path on error.
				go jm.keptSyncFinalization(run, status, reason, exitCode).UntilDurable(jm.clock)
			}
			return run.rec.JobID
		}
		return shellResult{
			Type:                string(run.rec.Type),
			Status:              string(status),
			Reason:              reason,
			RunningInBackground: false,
			TimedOut:            process.TimedOut.Load(),
			ExitCode:            exitCode,
			Output:              output,
			Truncated:           truncated,
			TotalBytes:          total,
			DroppedBytes:        run.output.RetainedStart(),
			settle:              settle,
		}
	case job.RuntimeDeadline:
		return jm.finishForegroundRuntimeTimeout(run, wait)
	case job.BlockDeadline:
		if jm.shellBeforeBlockTimeoutDecision != nil {
			jm.shellBeforeBlockTimeoutDecision(&process.TimedOut)
		}
		if process.TimedOut.Load() {
			return jm.finishForegroundRuntimeTimeout(run, process.Wait())
		}
		jm.mu.Lock()
		run.rec.Background = true
		jm.mu.Unlock()
		if err := jm.commitDelayedShell(run); err != nil {
			process.Signal()
			return jm.shellNotRecorded(run, err)
		}
		output, total, truncated, _ := job.TailOutput(run.output, shellDefaultTailBytes)
		jm.armLongRunningReminder()
		go jm.finalizeShellWhenDone(run, process)
		return shellResult{
			JobID:               run.rec.JobID,
			Type:                string(run.rec.Type),
			Status:              string(jobstore.StatusRunning),
			Reason:              "foreground_timeout",
			RunningInBackground: true,
			TimedOut:            true,
			WaitElapsedMS:       jm.clock.Now().Sub(wake.Started).Milliseconds(),
			Output:              output,
			Truncated:           truncated,
			TotalBytes:          total,
			DroppedBytes:        run.output.RetainedStart(),
		}
	case job.Cancelled:
		output, total, truncated, _ := job.FullOutput(run.output)
		jm.discardDelayedShell(run)
		return shellResult{
			Type:                string(run.rec.Type),
			Status:              string(jobstore.StatusStopped),
			Reason:              "cancelled",
			RunningInBackground: false,
			TimedOut:            false,
			ExitCode:            &wait.ExitCode,
			Output:              output,
			Truncated:           truncated,
			TotalBytes:          total,
			DroppedBytes:        run.output.RetainedStart(),
		}
	}
	panic("unknown foreground wake reason")
}

func (jm *jobManager) finishForegroundRuntimeTimeout(run *runningJob, wait job.WaitResult) shellResult {
	status, reason, exitCode := jm.shellTerminalWithSignal(run, wait.ExitCode, wait.SignalName, true, wait.Err)
	if err := jm.commitDelayedShell(run); err != nil {
		return jm.shellNotRecorded(run, err)
	}
	output, total, truncated, _ := job.TailOutput(run.output, shellDefaultTailBytes)
	dropped := run.output.RetainedStart()
	finalize := jm.shellFinalization(run.rec.JobID, status, reason, exitCode)
	if err := finalize.WithRetry(jm.clock); err != nil {
		go finalize.UntilDurable(jm.clock)
		return shellResult{
			JobID:               run.rec.JobID,
			Type:                string(run.rec.Type),
			Status:              string(jobstore.StatusFailed),
			Reason:              "finalize_failed",
			RunningInBackground: true,
			TimedOut:            false,
			ExitCode:            exitCode,
			Output:              output,
			Truncated:           truncated,
			TotalBytes:          total,
			DroppedBytes:        dropped,
		}
	}
	return shellResult{
		JobID:               run.rec.JobID,
		Type:                string(run.rec.Type),
		Status:              string(status),
		Reason:              reason,
		RunningInBackground: false,
		TimedOut:            false,
		ExitCode:            exitCode,
		Output:              output,
		Truncated:           truncated,
		TotalBytes:          total,
		DroppedBytes:        dropped,
	}
}

func (jm *jobManager) newDelayedShell(args shellArgs) (*runningJob, error) {
	if args.Background {
		// A background command owes its record as soon as it runs, so a journal
		// that cannot take one keeps the command from running at all.
		if err := jm.appendEvents(nil); err != nil {
			return nil, err
		}
	}
	startedAt := jm.now()
	jobID, outputPath, output, err := job.CreateOutput(jm.store, jm.dir, jm.sessionID, maxJobOutputRetentionBytes, jm.newJobID, jm.createOutput)
	if err != nil {
		return nil, err
	}
	parentJobID, parentDelegateID := jm.currentJobParent()
	receipt, err := jm.beginDelegateShellReceipt(jobID)
	if err != nil {
		_ = output.Close()
		_ = jobstore.RemoveOutputArtifacts(outputPath)
		return nil, err
	}
	run := &runningJob{
		rec: &jobstore.JobRecord{
			JobID:            jobID,
			Type:             jobstore.JobShell,
			Status:           jobstore.StatusRunning,
			Command:          args.Command,
			Intent:           args.Intent,
			WorkingDir:       args.WorkingDir,
			Background:       args.Background,
			Description:      args.Description,
			OwnerSessionID:   jm.sessionID,
			VisibleToSession: jm.sessionID,
			ParentJobID:      parentJobID,
			ParentDelegateID: parentDelegateID,
			StartedAt:        startedAt,
			Phase:            jobPhaseProcessRunning,
			LastActivity:     &startedAt,
			OutputPath:       outputPath,
			Provenance:       jm.currentCausalProvenance(),
		},
		output:        output,
		signal:        func() {},
		done:          make(chan struct{}),
		delegateShell: receipt,
	}

	jm.mu.Lock()
	if jm.closing {
		jm.mu.Unlock()
		receipt.abort()
		_ = output.Close()
		_ = jobstore.RemoveOutputArtifacts(outputPath)
		return nil, errJobManagerClosing
	}
	jm.running[jobID] = run
	owner := jm.stableOwner
	jm.mu.Unlock()
	// A managed job on a delegate child holds the lane-marker parent's
	// activity evidence from its start until the last running job ends —
	// the child may settle with this job still live.
	if owner != nil {
		owner.managedJobStarted()
	}
	return run, nil
}

func (jm *jobManager) beginDelegateShellReceipt(jobID string) (*delegateShellReceipt, error) {
	jm.mu.Lock()
	controller := jm.delegateController
	lease := jm.delegateLease
	jm.mu.Unlock()
	if controller == nil || lease.delegateID == "" {
		return nil, nil
	}
	token, err := controller.BeginShellWork(lease)
	if err != nil {
		return nil, err
	}
	return &delegateShellReceipt{controller: controller, token: token, jobID: jobID}, nil
}

func (jm *jobManager) setShellSignal(run *runningJob, signal func()) {
	var signalNow func()
	jm.mu.Lock()
	if jm.running[run.rec.JobID] == run {
		run.signal = signal
		if run.stopStatus != "" {
			signalNow = signal
		}
	}
	jm.mu.Unlock()
	if signalNow != nil {
		signalNow()
	}
}

// setShellProcessIdentity records the process group the command runs in (the
// child leads its own group, see execenv's procgroup.SysProcAttr) and the
// leader's start time, while the child is still unreaped: os/exec holds its pid
// until Wait, so the identity read cannot land on a recycled pid. The durable
// start event carries both, which is what lets a later daemon verify and reap
// this group if the daemon dies without teardown (#4843). A command that has
// already ended has no identity to record and none to reap.
func (jm *jobManager) setShellProcessIdentity(run *runningJob, pid int) {
	started, ok := processStartedAt(pid)
	if pid <= 0 || !ok {
		return
	}
	jm.mu.Lock()
	if jm.running[run.rec.JobID] == run {
		run.rec.ProcessGroupID = pid
		run.rec.ProcessStartTime = &started
	}
	jm.mu.Unlock()
}

func (jm *jobManager) commitDelayedShell(run *runningJob) error {
	jm.mu.Lock()
	if jm.running[run.rec.JobID] != run {
		if jm.closing {
			jm.mu.Unlock()
			return errJobManagerClosing
		}
		jm.mu.Unlock()
		return nil
	}
	if run.durableStarted {
		jm.mu.Unlock()
		return nil
	}
	if jm.closing {
		jm.mu.Unlock()
		return errJobManagerClosing
	}
	rec := run.rec.Clone()

	started := job.StartedEvent(rec)
	if err := jm.appendEvent(started); err != nil {
		jm.mu.Unlock()
		return err
	}
	if err := jm.forwardLocked(started); err != nil {
		if closeErr := run.output.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		if terminalErr := job.AppendStartForwardFailure(rec, run.output, jm.now, jm.appendEvent); terminalErr != nil {
			run.forwardDisabled = true
			jm.mu.Unlock()
			return errors.Join(errDelayedShellStartForwardTerminalFailed, err, terminalErr)
		}
		err = errors.Join(errDelayedShellStartForwardFailed, err)
		leavingRunning := false
		if jm.running[run.rec.JobID] == run {
			jm.leaveRunningLocked(run)
			leavingRunning = true
		}
		owner := jm.stableOwner
		jm.mu.Unlock()
		if leavingRunning && owner != nil {
			owner.managedJobFinished()
		}
		run.delegateShell.abort()
		run.closeDone()
		return err
	}

	if jm.running[run.rec.JobID] == run {
		run.durableStarted = true
	}
	jm.mu.Unlock()
	if err := run.delegateShell.commit(run.signal); err != nil {
		return err
	}
	jm.emitJobStarted(started, run)
	return nil
}

func (jm *jobManager) discardDelayedShell(run *runningJob) {
	jm.mu.Lock()
	leavingRunning := false
	if jm.running[run.rec.JobID] == run {
		jm.leaveRunningLocked(run)
		leavingRunning = true
	}
	owner := jm.stableOwner
	jm.mu.Unlock()
	if leavingRunning && owner != nil {
		owner.managedJobFinished()
	}

	run.delegateShell.abort()
	_ = run.output.Close()
	_ = jobstore.RemoveOutputArtifacts(run.rec.OutputPath)
	run.closeDone()
}

func (jm *jobManager) finalizeShellWhenDone(run *runningJob, process *job.Process) {
	wait := process.Wait()
	status, reason, exitCode := jm.shellTerminalWithSignal(run, wait.ExitCode, wait.SignalName, process.TimedOut.Load(), wait.Err)
	jm.shellFinalization(run.rec.JobID, status, reason, exitCode).UntilDurable(jm.clock)
}

func (jm *jobManager) shellFinalization(jobID string, status jobstore.Status, reason string, exitCode *int) job.Finalization {
	return func() error { return jm.finalize(jobID, status, reason, exitCode) }
}

func (jm *jobManager) keptSyncFinalization(run *runningJob, status jobstore.Status, reason string, exitCode *int) job.Finalization {
	return func() error { return jm.finalizeKeptSync(run, status, reason, exitCode) }
}

func (jm *jobManager) shellTerminalWithSignal(run *runningJob, exitCode int, signalName string, timedOut bool, waitErr error) (jobstore.Status, string, *int) {
	code := exitCode
	jm.mu.Lock()
	stopStatus, stopReason := run.stopStatus, run.stopReason
	jm.mu.Unlock()
	status, reason := job.TerminalDecision(stopStatus, stopReason, exitCode, signalName, timedOut, waitErr)
	return status, reason, &code
}
