package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/provenance"
)

const (
	defaultShellBlockTimeoutMS = 120000
	minShellBlockTimeoutMS     = 1000
	maxShellBlockTimeoutMS     = 600000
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
	shellInlineOutputBytes     = 64 * 1024
	shellFinalizeAttempts      = 5
	shellFinalizeRetryDelay    = 20 * time.Millisecond
	shellFinalizeMaxRetryDelay = 50 * time.Millisecond
)

const (
	headSampleReason = "head_sample_141"
	headSampleNote   = "head sample complete; likely upstream SIGPIPE"
)

func completedHeadSample(status, reason string, exitCode *int) bool {
	return status == string(jobstore.StatusCompleted) && reason == headSampleReason &&
		exitCode != nil && *exitCode == 141
}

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
	// job record so manage_worktree remove/prune's live-work guard can see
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

type shellWaitResult struct {
	exitCode           int
	signalName         string
	err                error
	headSampleLines    int
	headSampleProducer string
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
	blockTimeout := time.Duration(clampShellBlockTimeoutMS(args.BlockTimeoutMS)) * time.Millisecond
	if ctx != nil {
		select {
		case <-ctx.Done():
			return shellResult{Type: string(jobstore.JobShell), Status: string(jobstore.StatusFailed), Reason: "start_failed"}
		default:
		}
	}

	run, err := jm.newDelayedShell(args)
	if err != nil {
		return shellResult{Type: string(jobstore.JobShell), Status: string(jobstore.StatusFailed), Reason: "start_failed"}
	}

	startCtx, detachStartCtx := newStartOnlyContext(ctx)
	handle, err := se.StreamCommand(startCtx, args.Command, args.WorkingDir, nil, shellOutputWriter{jm: jm, jobID: run.rec.JobID, output: run.output})
	detachStartCtx()
	if err != nil {
		jm.discardDelayedShell(run)
		return shellResult{
			Type:   string(jobstore.JobShell),
			Status: string(jobstore.StatusFailed),
			Reason: "start_failed",
			Output: fmt.Sprintf("shell start failed: %v", err),
		}
	}

	jm.setShellSignal(run, handle.Signal)
	jm.setShellProcessIdentity(run, handle.Pid)
	waitCh := make(chan shellWaitResult, 1)
	processDone := make(chan struct{})
	var runtimeTimeoutCh <-chan struct{}
	var runtimeTimedOut atomic.Bool

	go func() {
		code, err := handle.Wait()
		signalName := ""
		if handle.SignalName != nil {
			signalName = handle.SignalName()
		}
		close(processDone)
		waitCh <- shellWaitResult{exitCode: code, signalName: signalName, err: err, headSampleLines: handle.HeadSampleLines, headSampleProducer: handle.HeadSampleProducer}
	}()

	if args.MaxRuntimeMS > 0 {
		timeoutCh := make(chan struct{})
		runtimeTimeoutCh = timeoutCh
		timer := jm.clock.NewTimer(time.Duration(args.MaxRuntimeMS) * time.Millisecond)
		go func() {
			defer timer.Stop()
			select {
			case <-timer.C():
				runtimeTimedOut.Store(true)
				handle.Signal()
				close(timeoutCh)
			case <-processDone:
			}
		}()
	}

	if args.Background {
		if err := jm.commitDelayedShell(run); err != nil {
			handle.Signal()
			if errors.Is(err, errDelayedShellStartForwardTerminalFailed) {
				go jm.finalizeShellUntilDurable(run.rec.JobID, jobstore.StatusFailed, "forward_failed", nil)
			} else if !errors.Is(err, errDelayedShellStartForwardFailed) {
				jm.discardDelayedShell(run)
			}
			return shellResult{Type: string(jobstore.JobShell), Status: string(jobstore.StatusFailed), Reason: "start_failed"}
		}
		jm.armLongRunningReminder()
		go jm.finalizeShellWhenDone(run, waitCh, &runtimeTimedOut)
		return shellResult{
			JobID:               run.rec.JobID,
			Type:                string(run.rec.Type),
			Status:              string(jobstore.StatusRunning),
			RunningInBackground: true,
		}
	}

	// waitStarted is measured on the same clock that arms the wait timer, so
	// the elapsed wait reported to the model is the real interval the mockable
	// clock observed, not the command's own intended duration (#501).
	waitStarted := jm.clock.Now()
	var blockTimerCh <-chan time.Time
	if !args.WaitForRuntimeDeadline || args.MaxRuntimeMS <= 0 {
		timer := jm.clock.NewTimer(blockTimeout)
		defer timer.Stop()
		blockTimerCh = timer.C()
	}
	var ctxDone <-chan struct{}
	if ctx != nil {
		ctxDone = ctx.Done()
	}
	select {
	case wait := <-waitCh:
		if jm.shellBeforeWaitTimeoutDecision != nil {
			jm.shellBeforeWaitTimeoutDecision(&runtimeTimedOut)
		}
		if runtimeTimedOut.Load() {
			return jm.finishForegroundRuntimeTimeout(run, wait)
		}
		status, reason, exitCode := jm.shellTerminalWithSignal(run, wait, runtimeTimedOut.Load())
		output, total, truncated, _ := fullOutput(run.output)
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
				if err := jm.finalizeShellWithRetry(run.rec.JobID, status, reason, exitCode); err != nil {
					go jm.finalizeShellUntilDurable(run.rec.JobID, status, reason, exitCode)
				}
			} else if err := jm.finalizeKeptSync(run, status, reason, exitCode); err != nil {
				// finalizeKeptSync writes the terminal event without arming owner
				// notification (spec §6.4d: synchronous completion needs no duplicate
				// terminal notification). Retry that same no-notification path on error.
				go jm.finalizeKeptSyncUntilDurable(run, status, reason, exitCode)
			}
			return run.rec.JobID
		}
		return shellResult{
			Type:                string(run.rec.Type),
			Status:              string(status),
			Reason:              reason,
			RunningInBackground: false,
			TimedOut:            runtimeTimedOut.Load(),
			ExitCode:            exitCode,
			Output:              output,
			Truncated:           truncated,
			TotalBytes:          total,
			DroppedBytes:        run.output.RetainedStart(),
			settle:              settle,
		}
	case <-runtimeTimeoutCh:
		wait := <-waitCh
		return jm.finishForegroundRuntimeTimeout(run, wait)
	case <-blockTimerCh:
		if jm.shellBeforeBlockTimeoutDecision != nil {
			jm.shellBeforeBlockTimeoutDecision(&runtimeTimedOut)
		}
		if runtimeTimedOut.Load() {
			wait := <-waitCh
			return jm.finishForegroundRuntimeTimeout(run, wait)
		}
		jm.mu.Lock()
		run.rec.Background = true
		jm.mu.Unlock()
		if err := jm.commitDelayedShell(run); err != nil {
			handle.Signal()
			if errors.Is(err, errDelayedShellStartForwardTerminalFailed) {
				go jm.finalizeShellUntilDurable(run.rec.JobID, jobstore.StatusFailed, "forward_failed", nil)
			} else if !errors.Is(err, errDelayedShellStartForwardFailed) {
				jm.discardDelayedShell(run)
			}
			return shellResult{Type: string(jobstore.JobShell), Status: string(jobstore.StatusFailed), Reason: "start_failed"}
		}
		output, total, truncated, _ := tailOutput(run.output, shellDefaultTailBytes)
		jm.armLongRunningReminder()
		go jm.finalizeShellWhenDone(run, waitCh, &runtimeTimedOut)
		return shellResult{
			JobID:               run.rec.JobID,
			Type:                string(run.rec.Type),
			Status:              string(jobstore.StatusRunning),
			Reason:              "foreground_timeout",
			RunningInBackground: true,
			TimedOut:            true,
			WaitElapsedMS:       jm.clock.Now().Sub(waitStarted).Milliseconds(),
			Output:              output,
			Truncated:           truncated,
			TotalBytes:          total,
			DroppedBytes:        run.output.RetainedStart(),
		}
	case <-ctxDone:
		handle.Signal()
		wait := <-waitCh
		output, total, truncated, _ := fullOutput(run.output)
		jm.discardDelayedShell(run)
		return shellResult{
			Type:                string(run.rec.Type),
			Status:              string(jobstore.StatusStopped),
			Reason:              "cancelled",
			RunningInBackground: false,
			TimedOut:            false,
			ExitCode:            &wait.exitCode,
			Output:              output,
			Truncated:           truncated,
			TotalBytes:          total,
			DroppedBytes:        run.output.RetainedStart(),
		}
	}
}

func fullOutput(output *jobstore.OutputStore) (string, int64, bool, error) {
	_, total, _, err := output.Tail(0)
	if err != nil {
		return "", total, false, err
	}
	if total == 0 {
		return "", 0, false, nil
	}
	return tailOutput(output, int(total))
}

type startOnlyContext struct {
	parent     context.Context
	done       chan struct{}
	detach     chan struct{}
	cancelOnce sync.Once
	detachOnce sync.Once
	mu         sync.Mutex
	err        error
	detached   bool
}

func newStartOnlyContext(parent context.Context) (*startOnlyContext, func()) {
	if parent == nil {
		parent = context.Background()
	}
	ctx := &startOnlyContext{
		parent: parent,
		done:   make(chan struct{}),
		detach: make(chan struct{}),
	}
	if err := parent.Err(); err != nil {
		ctx.cancel(err)
		return ctx, ctx.detachStart
	}
	go func() {
		select {
		case <-parent.Done():
			ctx.cancel(parent.Err())
		case <-ctx.detach:
		}
	}()
	return ctx, ctx.detachStart
}

func (c *startOnlyContext) Deadline() (time.Time, bool) {
	return c.parent.Deadline()
}

func (c *startOnlyContext) Done() <-chan struct{} {
	return c.done
}

func (c *startOnlyContext) Err() error {
	select {
	case <-c.done:
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.err
	default:
		return nil
	}
}

func (c *startOnlyContext) Value(key any) any {
	return c.parent.Value(key)
}

func (c *startOnlyContext) DetachAfterStart() {
	c.detachStart()
}

func (c *startOnlyContext) cancel(err error) {
	if err == nil {
		err = context.Canceled
	}
	c.cancelOnce.Do(func() {
		c.mu.Lock()
		if c.detached {
			c.mu.Unlock()
			return
		}
		c.err = err
		c.mu.Unlock()
		close(c.done)
	})
}

func (c *startOnlyContext) detachStart() {
	c.detachOnce.Do(func() {
		c.mu.Lock()
		c.detached = true
		c.mu.Unlock()
		close(c.detach)
	})
}

func (jm *jobManager) finishForegroundRuntimeTimeout(run *runningJob, wait shellWaitResult) shellResult {
	status, reason, exitCode := jm.shellTerminalWithSignal(run, wait, true)
	if err := jm.commitDelayedShell(run); err != nil {
		if errors.Is(err, errDelayedShellStartForwardTerminalFailed) {
			go jm.finalizeShellUntilDurable(run.rec.JobID, jobstore.StatusFailed, "forward_failed", nil)
		} else if !errors.Is(err, errDelayedShellStartForwardFailed) {
			jm.discardDelayedShell(run)
		}
		return shellResult{Type: string(jobstore.JobShell), Status: string(jobstore.StatusFailed), Reason: "start_failed"}
	}
	output, total, truncated, _ := tailOutput(run.output, shellDefaultTailBytes)
	dropped := run.output.RetainedStart()
	if err := jm.finalizeShellWithRetry(run.rec.JobID, status, reason, exitCode); err != nil {
		go jm.finalizeShellUntilDurable(run.rec.JobID, status, reason, exitCode)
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

func clampShellBlockTimeoutMS(timeoutMS int) int {
	if timeoutMS == 0 {
		return defaultShellBlockTimeoutMS
	}
	if timeoutMS < minShellBlockTimeoutMS {
		return minShellBlockTimeoutMS
	}
	if timeoutMS > maxShellBlockTimeoutMS {
		return maxShellBlockTimeoutMS
	}
	return timeoutMS
}

func (jm *jobManager) newDelayedShell(args shellArgs) (*runningJob, error) {
	startedAt := jm.now()
	jobID, outputPath, output, err := jm.createJobOutput()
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

// jobStartedEvent is the durable EventJobStarted for a freshly created shell
// job record.
func jobStartedEvent(rec *jobstore.JobRecord) jobstore.Event {
	startedAt := rec.StartedAt
	return jobstore.Event{
		Kind:             jobstore.EventJobStarted,
		TS:               startedAt,
		JobID:            rec.JobID,
		Type:             rec.Type,
		Command:          rec.Command,
		Background:       rec.Background,
		Intent:           rec.Intent,
		Description:      rec.Description,
		OwnerSessionID:   rec.OwnerSessionID,
		VisibleToSession: rec.VisibleToSession,
		ParentJobID:      rec.ParentJobID,
		ParentDelegateID: rec.ParentDelegateID,
		StartedAt:        &startedAt,
		OutputPath:       rec.OutputPath,
		WorkingDir:       rec.WorkingDir,
		ProcessGroupID:   rec.ProcessGroupID,
		ProcessStartTime: rec.ProcessStartTime,
		Provenance:       provenance.Clone(rec.Provenance),
	}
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

	started := jobStartedEvent(rec)
	if err := jm.appendEvent(started); err != nil {
		jm.mu.Unlock()
		return err
	}
	if err := jm.forwardLocked(started); err != nil {
		if closeErr := run.output.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		if terminalErr := jm.appendStartForwardFailure(rec.JobID, run.output, rec.Provenance); terminalErr != nil {
			run.forwardDisabled = true
			jm.mu.Unlock()
			return errors.Join(errDelayedShellStartForwardTerminalFailed, err, terminalErr)
		}
		err = errors.Join(errDelayedShellStartForwardFailed, err)
		leavingRunning := false
		if jm.running[run.rec.JobID] == run {
			delete(jm.running, run.rec.JobID)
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
		delete(jm.running, run.rec.JobID)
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

func (jm *jobManager) finalizeShellWhenDone(run *runningJob, waitCh <-chan shellWaitResult, runtimeTimedOut *atomic.Bool) {
	wait := <-waitCh
	status, reason, exitCode := jm.shellTerminalWithSignal(run, wait, runtimeTimedOut.Load())
	jm.finalizeShellUntilDurable(run.rec.JobID, status, reason, exitCode)
}

func (jm *jobManager) finalizeShellWithRetry(jobID string, status jobstore.Status, reason string, exitCode *int) error {
	var err error
	for attempt := range shellFinalizeAttempts {
		err = jm.finalize(jobID, status, reason, exitCode)
		if err == nil {
			return nil
		}
		if attempt+1 < shellFinalizeAttempts {
			jm.clock.Sleep(shellFinalizeBackoff(attempt))
		}
	}
	return err
}

func (jm *jobManager) finalizeShellUntilDurable(jobID string, status jobstore.Status, reason string, exitCode *int) {
	attempt := 0
	for {
		if err := jm.finalize(jobID, status, reason, exitCode); err == nil || errors.Is(err, jobstore.ErrStoreClosed) {
			return
		}
		jm.clock.Sleep(shellFinalizeBackoff(attempt))
		attempt++
	}
}

func (jm *jobManager) finalizeKeptSyncUntilDurable(run *runningJob, status jobstore.Status, reason string, exitCode *int) {
	attempt := 0
	for {
		if err := jm.finalizeKeptSync(run, status, reason, exitCode); err == nil || errors.Is(err, jobstore.ErrStoreClosed) {
			return
		}
		jm.clock.Sleep(shellFinalizeBackoff(attempt))
		attempt++
	}
}

func shellFinalizeBackoff(attempt int) time.Duration {
	return backoffDelay(attempt, shellFinalizeRetryDelay, shellFinalizeMaxRetryDelay)
}

func (jm *jobManager) shellTerminalWithSignal(run *runningJob, wait shellWaitResult, timedOut bool) (jobstore.Status, string, *int) {
	code := wait.exitCode
	jm.mu.Lock()
	stopStatus, stopReason := run.stopStatus, run.stopReason
	jm.mu.Unlock()
	status, reason := shellTerminalDecisionWithSignal(stopStatus, stopReason, wait.exitCode, wait.signalName, timedOut, wait.err)
	if status == jobstore.StatusCommandExitedNonzero && stopStatus == "" &&
		wait.exitCode == 141 && wait.signalName == "" && wait.headSampleLines > 0 &&
		completeHeadSample(run, wait.headSampleLines, wait.headSampleProducer) {
		status, reason = jobstore.StatusCompleted, headSampleReason
	}
	return status, reason, &code
}

// completeHeadSample verifies that the retained output is exactly the complete
// head sample: unpruned within the job retention bound, newline-terminated,
// with the requested line count and no producer missing-file diagnostic
// standing in for a match.
func completeHeadSample(run *runningJob, lines int, producer string) bool {
	b, total, truncated, err := run.output.Tail(maxJobOutputRetentionBytes)
	if err != nil || truncated || int64(len(b)) != total || !bytes.HasSuffix(b, []byte("\n")) ||
		bytes.Count(b, []byte("\n")) != lines {
		return false
	}
	for line := range bytes.SplitSeq(b, []byte("\n")) {
		if headSampleProducerDiagnostic(line, producer) {
			return false
		}
	}
	return true
}

// headSampleProducerDiagnostic reports whether line is a missing-file
// diagnostic from one of the recognized pipeline producers, rather than
// ordinary matching output that happens to contain the same words.
func headSampleProducerDiagnostic(line []byte, producer string) bool {
	lineProducer, rest, ok := bytes.Cut(bytes.TrimSpace(line), []byte(": "))
	if !ok || string(lineProducer) != producer {
		return false
	}
	switch producer {
	case "grep", "rg", "sched":
	default:
		return false
	}
	lower := bytes.ToLower(rest)
	return bytes.Contains(lower, []byte("no such file or directory")) ||
		bytes.Contains(lower, []byte("not found"))
}

func shellTerminalDecisionWithSignal(stopStatus jobstore.Status, stopReason string, exitCode int, signalName string, timedOut bool, waitErr error) (jobstore.Status, string) {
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
