package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/execsupport/procgroup"
)

const (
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

// shellNotStarted is the result of a command Evener could not start. Its text is
// all that tells the model and the person why.
func shellNotStarted(err error) shelltool.Result {
	return shellStartFailure(fmt.Sprintf("shell start failed: %v", err))
}

// shellNotRecorded settles run, whose start commitDelayedShell could not record
// for err, and is its result. The command is not kept, but what it did stands.
func (jm *jobManager) shellNotRecorded(run *job.Run, err error) shelltool.Result {
	if errors.Is(err, errDelayedShellStartForwardTerminalFailed) {
		go jm.shellFinalization(run.Rec.JobID, jobstore.StatusFailed, "forward_failed", nil).UntilDurable(jm.clock)
	} else if !errors.Is(err, errDelayedShellStartForwardFailed) {
		jm.discardDelayedShell(run)
	}
	return shellStartFailure(fmt.Sprintf("The command started, but Evener could not record its job and stopped it: %v\nIt may already have changed something: check before you run it again.", err))
}

func shellStartFailure(text string) shelltool.Result {
	return shelltool.Result{
		Type:   string(jobstore.JobShell),
		Status: string(jobstore.StatusFailed),
		Reason: "start_failed",
		Output: text,
	}
}

type shellOutputWriter struct {
	jm     *jobManager
	jobID  string
	output *jobstore.OutputStore
}

func (w shellOutputWriter) Write(b []byte) (int, error) {
	return w.jm.appendJobOutput(w.jobID, w.output, b)
}

func runShell(ctx context.Context, jm *jobManager, se execenv.StreamingExecutor, args shelltool.Request) shelltool.Result {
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

	writer := shellOutputWriter{jm: jm, jobID: run.Rec.JobID, output: run.Output}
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
		return shelltool.Result{
			JobID:               run.Rec.JobID,
			Type:                string(run.Rec.Type),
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
		output, total, truncated, _ := job.FullOutput(run.Output)
		// complete-or-handle (spec §0.6): defer keep/discard so shelltool.Render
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
				finalize := jm.shellFinalization(run.Rec.JobID, status, reason, exitCode)
				if err := finalize.WithRetry(jm.clock); err != nil {
					go finalize.UntilDurable(jm.clock)
				}
			} else if err := jm.finalizeKeptSync(run, status, reason, exitCode); err != nil {
				// finalizeKeptSync writes the terminal event without arming owner
				// notification (spec §6.4d: synchronous completion needs no duplicate
				// terminal notification). Retry that same no-notification path on error.
				go jm.keptSyncFinalization(run, status, reason, exitCode).UntilDurable(jm.clock)
			}
			return run.Rec.JobID
		}
		return shelltool.Result{
			Type:                string(run.Rec.Type),
			Status:              string(status),
			Reason:              reason,
			RunningInBackground: false,
			TimedOut:            process.TimedOut.Load(),
			ExitCode:            exitCode,
			Output:              output,
			Truncated:           truncated,
			TotalBytes:          total,
			DroppedBytes:        run.Output.RetainedStart(),
			Settle:              settle,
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
		run.Rec.Background = true
		jm.mu.Unlock()
		if err := jm.commitDelayedShell(run); err != nil {
			process.Signal()
			return jm.shellNotRecorded(run, err)
		}
		output, total, truncated, _ := job.TailOutput(run.Output, shellDefaultTailBytes)
		jm.armLongRunningReminder()
		go jm.finalizeShellWhenDone(run, process)
		return shelltool.Result{
			JobID:               run.Rec.JobID,
			Type:                string(run.Rec.Type),
			Status:              string(jobstore.StatusRunning),
			Reason:              "foreground_timeout",
			RunningInBackground: true,
			TimedOut:            true,
			WaitElapsedMS:       jm.clock.Now().Sub(wake.Started).Milliseconds(),
			Output:              output,
			Truncated:           truncated,
			TotalBytes:          total,
			DroppedBytes:        run.Output.RetainedStart(),
		}
	case job.Cancelled:
		output, total, truncated, _ := job.FullOutput(run.Output)
		jm.discardDelayedShell(run)
		return shelltool.Result{
			Type:                string(run.Rec.Type),
			Status:              string(jobstore.StatusStopped),
			Reason:              "cancelled",
			RunningInBackground: false,
			TimedOut:            false,
			ExitCode:            &wait.ExitCode,
			Output:              output,
			Truncated:           truncated,
			TotalBytes:          total,
			DroppedBytes:        run.Output.RetainedStart(),
		}
	}
	panic("unknown foreground wake reason")
}

func (jm *jobManager) finishForegroundRuntimeTimeout(run *job.Run, wait job.WaitResult) shelltool.Result {
	status, reason, exitCode := jm.shellTerminalWithSignal(run, wait.ExitCode, wait.SignalName, true, wait.Err)
	if err := jm.commitDelayedShell(run); err != nil {
		return jm.shellNotRecorded(run, err)
	}
	output, total, truncated, _ := job.TailOutput(run.Output, shellDefaultTailBytes)
	dropped := run.Output.RetainedStart()
	finalize := jm.shellFinalization(run.Rec.JobID, status, reason, exitCode)
	if err := finalize.WithRetry(jm.clock); err != nil {
		go finalize.UntilDurable(jm.clock)
		return shelltool.Result{
			JobID:               run.Rec.JobID,
			Type:                string(run.Rec.Type),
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
	return shelltool.Result{
		JobID:               run.Rec.JobID,
		Type:                string(run.Rec.Type),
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

func (jm *jobManager) newDelayedShell(args shelltool.Request) (*job.Run, error) {
	if args.Background {
		// A background command owes its record as soon as it runs, so a journal
		// that cannot take one keeps the command from running at all.
		if err := jm.appendEvents(nil); err != nil {
			return nil, err
		}
	}
	startedAt := jm.now()
	jobID, outputPath, output, err := job.CreateOutput(jm.store, jm.dir, jm.sessionID, job.MaxOutputRetentionBytes, jm.newJobID, jm.createOutput)
	if err != nil {
		return nil, err
	}
	parentJobID, parentDelegateID, begin := jm.currentJobParent()
	var receipt *job.ShellReceipt
	if begin != nil {
		receipt, err = begin(jobID)
		if err != nil {
			_ = output.Close()
			_ = jobstore.RemoveOutputArtifacts(outputPath)
			return nil, err
		}
	}
	run := job.NewRun(&jobstore.JobRecord{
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
		Phase:            jobview.PhaseProcessRunning,
		LastActivity:     &startedAt,
		OutputPath:       outputPath,
		Provenance:       jm.currentCausalProvenance(),
	}, output, func() {})
	run.DelegateShell = receipt

	jm.mu.Lock()
	if jm.closing {
		jm.mu.Unlock()
		if receipt != nil {
			receipt.Abort()
		}
		_ = output.Close()
		_ = jobstore.RemoveOutputArtifacts(outputPath)
		return nil, errJobManagerClosing
	}
	jm.runs.Put(run)
	parent := jm.stableParent
	jm.mu.Unlock()
	// A managed job on a delegate child holds the lane-marker parent's
	// activity evidence from its start until the last running job ends —
	// the child may settle with this job still live.
	if parent != nil {
		parent.Started()
	}
	return run, nil
}

func (jm *jobManager) setShellSignal(run *job.Run, signal func()) {
	var signalNow func()
	jm.mu.Lock()
	if jm.runs.Get(run.Rec.JobID) == run {
		run.Signal = signal
		if run.StopStatus != "" {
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
func (jm *jobManager) setShellProcessIdentity(run *job.Run, pid int) {
	started, ok := procgroup.ProcessStartTime(pid)
	if pid <= 0 || !ok {
		return
	}
	jm.mu.Lock()
	if jm.runs.Get(run.Rec.JobID) == run {
		run.Rec.ProcessGroupID = pid
		run.Rec.ProcessStartTime = &started
	}
	jm.mu.Unlock()
}

func (jm *jobManager) commitDelayedShell(run *job.Run) error {
	jm.mu.Lock()
	if jm.runs.Get(run.Rec.JobID) != run {
		if jm.closing {
			jm.mu.Unlock()
			return errJobManagerClosing
		}
		jm.mu.Unlock()
		return nil
	}
	if run.DurableStarted {
		jm.mu.Unlock()
		return nil
	}
	if jm.closing {
		jm.mu.Unlock()
		return errJobManagerClosing
	}
	rec := run.Rec.Clone()

	started := job.StartedEvent(rec)
	if err := jm.appendEvent(started); err != nil {
		jm.mu.Unlock()
		return err
	}
	if err := jm.forwardLocked(started); err != nil {
		if closeErr := run.Output.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		if terminalErr := job.AppendStartForwardFailure(rec, run.Output, jm.now, jm.appendEvent); terminalErr != nil {
			run.ForwardDisabled = true
			jm.mu.Unlock()
			return errors.Join(errDelayedShellStartForwardTerminalFailed, err, terminalErr)
		}
		err = errors.Join(errDelayedShellStartForwardFailed, err)
		var finished func()
		if jm.runs.Get(run.Rec.JobID) == run {
			finished = jm.leaveRunningLocked(run)
		}
		jm.mu.Unlock()
		if finished != nil {
			finished()
		}
		if run.DelegateShell != nil {
			run.DelegateShell.Abort()
		}
		run.CloseDone()
		return err
	}

	if jm.runs.Get(run.Rec.JobID) == run {
		run.DurableStarted = true
	}
	jm.mu.Unlock()
	if run.DelegateShell != nil {
		if err := run.DelegateShell.Commit(run.Signal); err != nil {
			return err
		}
	}
	jm.emitJobStarted(started, run)
	return nil
}

func (jm *jobManager) discardDelayedShell(run *job.Run) {
	jm.mu.Lock()
	var finished func()
	if jm.runs.Get(run.Rec.JobID) == run {
		finished = jm.leaveRunningLocked(run)
	}
	jm.mu.Unlock()
	if finished != nil {
		finished()
	}

	if run.DelegateShell != nil {
		run.DelegateShell.Abort()
	}
	_ = run.Output.Close()
	_ = jobstore.RemoveOutputArtifacts(run.Rec.OutputPath)
	run.CloseDone()
}

func (jm *jobManager) finalizeShellWhenDone(run *job.Run, process *job.Process) {
	wait := process.Wait()
	status, reason, exitCode := jm.shellTerminalWithSignal(run, wait.ExitCode, wait.SignalName, process.TimedOut.Load(), wait.Err)
	jm.shellFinalization(run.Rec.JobID, status, reason, exitCode).UntilDurable(jm.clock)
}

func (jm *jobManager) shellFinalization(jobID string, status jobstore.Status, reason string, exitCode *int) job.Finalization {
	return func() error { return jm.finalize(jobID, status, reason, exitCode) }
}

func (jm *jobManager) keptSyncFinalization(run *job.Run, status jobstore.Status, reason string, exitCode *int) job.Finalization {
	return func() error { return jm.finalizeKeptSync(run, status, reason, exitCode) }
}

func (jm *jobManager) shellTerminalWithSignal(run *job.Run, exitCode int, signalName string, timedOut bool, waitErr error) (jobstore.Status, string, *int) {
	code := exitCode
	jm.mu.Lock()
	stopStatus, stopReason := run.StopStatus, run.StopReason
	jm.mu.Unlock()
	status, reason := job.TerminalDecision(stopStatus, stopReason, exitCode, signalName, timedOut, waitErr)
	return status, reason, &code
}

// errNoJobStore marks a durable read through a manager without a bound job
// store. Ownership routing treats it as a fallback to the forwarded record.
var errNoJobStore = errors.New("job manager has no job store")

// loadStoredJob reads one persisted job record without overlaying a newer live
// snapshot. Callers resolving an owner use this stored evidence; findJobRecord
// is the current-record read.
func (jm *jobManager) loadStoredJob(jobID string) (*jobstore.JobRecord, error) {
	if jm == nil || jm.store == nil {
		return nil, errNoJobStore
	}
	return jm.store.LoadJob(jobID)
}

// ownsSession reports whether sessionID is this manager's own session.
func (jm *jobManager) ownsSession(sessionID string) bool {
	return jm != nil && sessionID == jm.sessionID
}

// activeChildJobs returns this manager's persisted non-terminal child jobs for
// parentJobID.
func (jm *jobManager) activeChildJobs(parentJobID string) (map[string]*jobstore.JobRecord, error) {
	if jm == nil || jm.store == nil {
		return nil, errNoJobStore
	}
	return jm.store.LoadJobsWhere(func(rec *jobstore.JobRecord) bool {
		return rec.ParentJobID == parentJobID && !rec.Status.IsTerminal()
	})
}

func (s *Session) ownerJobManagerFor(jobID string) (*jobManager, *jobstore.JobRecord) {
	if s == nil || s.jobManager == nil {
		return nil, nil
	}
	rec, err := s.jobManager.loadStoredJob(jobID)
	if err != nil {
		return nil, nil
	}
	if rec == nil || (rec.ParentJobID == "" && rec.ParentDelegateID == "") || rec.OwnerSessionID == "" || rec.OwnerSessionID == s.id {
		return nil, rec
	}
	if s.subagents == nil {
		return nil, rec
	}
	sub := s.subagents.get(rec.OwnerSessionID)
	if sub == nil || sub.sess == nil || sub.sess.jobManager == nil {
		return nil, rec
	}
	if rec.ParentDelegateID != "" && sub.sess.owningDelegateID != rec.ParentDelegateID {
		return nil, rec
	}
	sub.mu.Lock()
	closed := sub.closed
	sub.mu.Unlock()
	if closed {
		return nil, rec
	}
	owner := sub.sess.jobManager
	if _, err := owner.loadStoredJob(jobID); errors.Is(err, errNoJobStore) || errors.Is(err, jobstore.ErrStoreClosed) {
		return nil, rec
	}
	return owner, rec
}

// walkDescendantJobs implements job_list(include_descendants=true) (spec §2): it
// walks the LIVE descendant tree at read time, surfacing the caller's own jobs
// (depth 0) plus every live descendant's jobs, each annotated with its
// owner_session_id and the depth of the store it was surfaced from.
//
// Leaf-lock discipline: each store is read independently under its own lock (via
// the job listing read, which loads + locks that one jobManager); no jobManager
// lock is held across the recursion. Children are enumerated through s.subagents
// and only LIVE (non-closed) children are recursed into — a dead descendant's
// terminal record survives only as the forwarded copy in an ancestor store.
//
// Dedupe rule: the owner session's record (OwnerSessionID == that store's
// session) is authoritative; a forwarded copy of the same job_id found in an
// ancestor store is suppressed in favor of the owner record discovered by
// recursing into the live child. Each job_id therefore appears once, at its
// real owner's depth — except a dead descendant's job, whose only surviving row
// is the forwarded copy at the ancestor store's depth.
func (s *Session) walkDescendantJobs(filter jobview.Filter) ([]jobListEntry, int, error) {
	merged := map[string]descendantWalkRow{}
	if err := s.collectDescendantJobs(s, 0, filter, merged); err != nil {
		return nil, 0, err
	}

	rows := make([]descendantWalkRow, 0, len(merged))
	for _, row := range merged {
		rows = append(rows, row)
	}
	slices.SortFunc(rows, func(a, b descendantWalkRow) int { return jobview.CompareNewestFirst(a.rec, b.rec) })
	total := len(rows)
	start, end := filter.Bounds(total)
	rows = rows[start:end]

	jobs := make([]jobListEntry, 0, len(rows))
	for _, row := range rows {
		jobs = append(jobs, projectDescendantWalkRow(s, row))
	}
	return jobs, total, nil
}

func projectDescendantWalkRow(viewer *Session, row descendantWalkRow) jobListEntry {
	// Project against the row's owner session (the T11 advisory), defaulting
	// to the caller for safety when no owner was recorded.
	projectSession := row.ownerSess
	if projectSession == nil {
		projectSession = viewer
	}
	entry := projectJobRecordForViewer(viewer, projectSession, row.rec)
	entry.Depth = row.depth
	return entry
}

type descendantWalkRow struct {
	rec       *jobstore.JobRecord
	depth     int
	isOwner   bool
	ownerSess *Session
}

// collectDescendantJobs reads node's store (leaf-lock), merges its rows into
// merged with the owner-authoritative dedupe rule, then recurses into node's
// LIVE direct children at depth+1.
func (s *Session) collectDescendantJobs(node *Session, depth int, filter jobview.Filter, merged map[string]descendantWalkRow) error {
	jm, err := sessionJobManager(node)
	if err != nil {
		// The caller's own store (depth 0) error is surfaced — a depth-0 failure
		// is the same failure plain job_list reports, and swallowing it would
		// silently return an empty list with success. A descendant store error
		// (depth >= 1) stays best-effort: a dead descendant store is expected, and
		// its terminal copy survives as the forwarded copy in an ancestor store.
		if depth == 0 {
			return err
		}
		return nil
	}
	// IncludeNested surfaces forwarded copies in this store so a dead
	// descendant's terminal copy survives; Limit is cleared so the global sort
	// and limit apply once over the merged set, not per store.
	storeFilter := filter
	storeFilter.IncludeNested = true
	storeFilter.IncludeDescendants = false
	storeFilter.Limit = 0
	storeFilter.Offset = 0
	recs, _, err := jm.listing().ListPage(storeFilter)
	if err != nil {
		if depth == 0 {
			return err
		}
		return nil
	}
	for _, rec := range recs {
		isOwner := jm.ownsSession(rec.OwnerSessionID)
		existing, seen := merged[rec.JobID]
		// Owner record wins over a forwarded copy. Between two records of the
		// same authority the shallower (already-recorded) one is kept.
		if !jobview.KeepIncomingDescendantRow(seen, existing.isOwner, isOwner) {
			continue
		}
		// ownerSess is the session this row was read from (node), so the LIST
		// projection keys resumability on the owner, not the root caller (the
		// T11 advisory; mirrors the depth >= 2 read path).
		merged[rec.JobID] = descendantWalkRow{rec: rec, depth: depth, isOwner: isOwner, ownerSess: node}
	}

	if node.subagents == nil {
		return nil
	}
	for _, child := range node.liveSubagentSessions() {
		_ = s.collectDescendantJobs(child, depth+1, filter, merged)
	}
	return nil
}

// liveSubagentSessions returns the live (non-closed) direct-child sessions.
// The walk releases the manager mutex after copying the child list, then
// reads each closed flag under that child's mutex.
func (s *Session) liveSubagentSessions() []*Session {
	if s.subagents == nil {
		return nil
	}
	subs := s.subagents.directSubagents()

	live := make([]*Session, 0, len(subs))
	for _, sub := range subs {
		if sub == nil || sub.sess == nil {
			continue
		}
		sub.mu.Lock()
		closed := sub.closed
		sub.mu.Unlock()
		if closed {
			continue
		}
		live = append(live, sub.sess)
	}
	return live
}

// hasWorkingSubagent reports whether a direct child is still at work
// (subagentActive): running, driven, or finalizing a generation until its
// finalize tail has delivered the report. A finished child's runtime kept warm
// for a quick follow-up is not. Only direct children are read: a child's
// generation cannot finish while its own delegates still run, since its
// finalization drains its subtree first.
func (s *Session) hasWorkingSubagent() bool {
	for _, sub := range s.liveDirectSubagents() {
		if active, _ := s.subagentActive(sub); active {
			return true
		}
	}
	return false
}

// liveSubagentSessionsBounded returns the live ordinary-subagent descendant
// sessions of s, treating any session whose ID is in stopIDs as a leaf: it
// neither reports nor descends past one. A live delegate runtime is tracked as a
// subagent of its parent (delegateRuntime.adopt -> subagents.track), so without
// this boundary a session would appear in the subtree of every delegate ancestor
// and delegate-anchoring would depend on map iteration order. Passing the live
// delegate runtime sessions as stopIDs confines each session to its NEAREST
// delegate ancestor.
func (s *Session) liveSubagentSessionsBounded(stopIDs map[string]struct{}) []*Session {
	if s == nil {
		return nil
	}
	var out []*Session
	var walk func(node *Session)
	walk = func(node *Session) {
		for _, child := range node.liveSubagentSessions() {
			if child == nil {
				continue
			}
			if _, stop := stopIDs[child.ID()]; stop {
				continue
			}
			out = append(out, child)
			walk(child)
		}
	}
	walk(s)
	return out
}

// liveDirectSubagents returns the live (non-closed) direct-child subagents,
// matching liveSubagentSessions's leaf-lock discipline: the manager mutex is
// released before each sub.mu is taken, and the closed flag is read under the
// sub's own lock. The drive-signal reader (spec §3) needs the *subagent (not just
// its Session) to apply the live/idle guard and launch the drive turn.
func (s *Session) liveDirectSubagents() []*subagent {
	if s.subagents == nil {
		return nil
	}
	subs := s.subagents.directSubagents()

	live := make([]*subagent, 0, len(subs))
	for _, sub := range subs {
		if sub == nil || sub.sess == nil {
			continue
		}
		sub.mu.Lock()
		closed := sub.closed
		sub.mu.Unlock()
		if closed {
			continue
		}
		live = append(live, sub)
	}
	return live
}

// liveSubagentSession returns the live (non-closed) direct-child session for id,
// or nil. The closed flag is read under the sub's own lock, matching
// liveSubagentSessions's leaf-lock discipline.
func liveSubagentSession(mgr *subagentManager, id string) *Session {
	if mgr == nil {
		return nil
	}
	sub := mgr.get(id)
	if sub == nil || sub.sess == nil {
		return nil
	}
	sub.mu.Lock()
	closed := sub.closed
	sub.mu.Unlock()
	if closed {
		return nil
	}
	return sub.sess
}

func (s *Session) nestedOrLocalJobManager(jobID string) (*jobManager, *jobstore.JobRecord, error) {
	local, err := sessionJobManager(s)
	if err != nil {
		return nil, nil, err
	}
	owner, forwarded := s.ownerJobManagerFor(jobID)
	if owner == nil {
		if forwarded != nil {
			return local, forwarded, nil
		}
		rec, err := local.findJobRecord(jobID)
		return local, rec, err
	}
	rec, err := owner.findJobRecord(jobID)
	if err != nil {
		if errors.Is(err, jobstore.ErrStoreClosed) && forwarded != nil {
			return local, forwarded, nil
		}
		return nil, nil, err
	}
	return owner, rec, nil
}

// resolveDescendantJobOwner resolves a job owned by a session at depth >= 2 in
// the live subtree (spec §2): the one-hop ownerJobManagerFor reaches only direct
// children, so a grandchild-or-deeper owner is found by recursing the LIVE
// subtree (DFS through liveSubagentSessions, the same enumeration
// collectDescendantJobs uses) and applying the existing single-hop
// ownerJobManagerFor step at each hop until the owner store holds the job_id. It
// returns the owner's jobManager, the owner Session (the load-bearing T11
// advisory: projection and resumability must key on the owner, not the root
// caller), the owner's DIRECT PARENT session (where the single-hop forwarded
// terminal copy lands — the closed-store read fallback resolves against it; for
// a direct child of the caller the parent IS the caller), the owner's record,
// and whether the owner was found.
//
// Leaf-lock discipline matches the walk: each store is read under its own lock
// (ownerJobManagerFor loads the node's store; liveSubagentSessions takes each
// sub.mu only to read the closed flag), and NO jobManager or session lock is
// held across the recursion.
func (s *Session) resolveDescendantJobOwner(jobID string) (*jobManager, *Session, *Session, *jobstore.JobRecord, bool) {
	if s == nil {
		return nil, nil, nil, nil, false
	}
	for _, child := range s.liveSubagentSessions() {
		// One single-hop step at this node: a job owned by a DIRECT child of
		// child is reachable through child.ownerJobManagerFor. The owner's direct
		// parent is therefore child.
		if owner, rec := child.ownerJobManagerFor(jobID); owner != nil {
			ownerSess := liveSubagentSession(child.subagents, rec.OwnerSessionID)
			if found, err := owner.findJobRecord(jobID); err == nil && ownerSess != nil {
				return owner, ownerSess, child, found, true
			}
		}
		// The child itself may own the job (a depth >= 2 owner with no further
		// descendants below it). Its direct parent is s.
		if rec, err := child.jobManager.loadStoredJob(jobID); err == nil && rec != nil && rec.OwnerSessionID == child.id {
			return child.jobManager, child, s, rec, true
		}
		// Recurse deeper into the live subtree.
		if owner, ownerSess, ownerParent, rec, ok := child.resolveDescendantJobOwner(jobID); ok {
			return owner, ownerSess, ownerParent, rec, ok
		}
	}
	return nil, nil, nil, nil, false
}

func (s *Session) stopNestedOrLocal(jobID string) (*jobstore.JobRecord, error) {
	local, err := sessionJobManager(s)
	if err != nil {
		return nil, err
	}
	owner, forwarded := s.ownerJobManagerFor(jobID)
	if owner != nil {
		// Spec 5.8's not_controllable path is reserved for future cross-process
		// owners; a live in-process owner routes directly to its job manager.
		rec, err := owner.stop(jobID)
		if err != nil {
			return rec, err
		}
		return rec, nil
	}
	if forwarded != nil && (forwarded.ParentJobID != "" || forwarded.ParentDelegateID != "") && forwarded.OwnerSessionID != s.id {
		if forwarded.Status.IsTerminal() {
			return forwarded.Clone(), nil
		}
		if guidance := s.notControllableDescendantError(jobID); guidance != nil {
			return nil, guidance
		}
		return nil, fmt.Errorf("not_controllable: nested job %q owner runtime is not live", jobID)
	}
	// A non-direct descendant (a grandchild-or-deeper job the caller neither owns
	// nor reaches through a direct child) is not directly controllable: the caller
	// must stop its direct delegate to cascade-stop the subtree (spec §2). This is
	// surfaced as guidance rather than silently routed.
	if guidance := s.notControllableDescendantError(jobID); guidance != nil {
		return nil, guidance
	}
	rec, err := local.stop(jobID)
	if err != nil {
		return rec, err
	}
	return rec, nil
}

// notControllableDescendantError returns the spec §2 non-direct-descendant
// guidance error if jobID is owned by a session in the caller's live subtree
// other than a direct child it owns the job through. It names the owning
// descendant session and the direct delegate the caller CAN stop to cascade-stop
// the subtree. Returns nil when jobID is not such a descendant.
func (s *Session) notControllableDescendantError(jobID string) error {
	child := s.directChildOwningDescendant(jobID)
	if child == nil {
		return nil
	}
	_, _, _, ownerRec, _ := s.resolveDescendantJobOwner(jobID)
	ownerID := child.id
	if ownerRec != nil && ownerRec.OwnerSessionID != "" {
		ownerID = ownerRec.OwnerSessionID
	}
	handle := child.owningDelegateID
	if handle == "" {
		return fmt.Errorf("not_controllable: job %q is owned by descendant session %q, not your direct delegate; stop your direct delegate for session %q to cascade-stop its subtree", jobID, ownerID, child.id)
	}
	return fmt.Errorf("not_controllable: job %q is owned by descendant session %q; stop your direct delegate %q to cascade-stop its subtree", jobID, ownerID, handle)
}

func (s *Session) stopChildren(parentJobID string) ([]*jobstore.JobRecord, error) {
	local, err := sessionJobManager(s)
	if err != nil {
		return nil, err
	}
	recs, err := local.activeChildJobs(parentJobID)
	if err != nil {
		return nil, err
	}

	var stopped []*jobstore.JobRecord
	var stopErr error
	for jobID := range recs {
		stoppedRec, err := s.stopNestedOrLocal(jobID)
		if err != nil {
			stopErr = errors.Join(stopErr, err)
			continue
		}
		if stoppedRec != nil {
			stopped = append(stopped, stoppedRec)
		}
	}
	return stopped, stopErr
}

// stopDelegateSubtreeAndWait stops every managed shell in a stable delegate's
// live session subtree, then joins the exact runs observed by that stop. The
// traversal holds no job-manager or session lock across recursion or waits.
func (s *Session) stopDelegateSubtreeAndWait(childSession *Session) ([]*jobstore.JobRecord, error) {
	stopped, receipts, stopErr := s.stopDelegateSubtreeWithReceipts(childSession)
	for _, receipt := range receipts {
		stopErr = errors.Join(stopErr, receipt.wait())
	}
	return stopped, stopErr
}

func (s *Session) stopDelegateSubtreeWithReceipts(childSession *Session) ([]*jobstore.JobRecord, []jobStopReceipt, error) {
	if childSession == nil {
		return nil, nil, nil
	}
	var stopped []*jobstore.JobRecord
	var receipts []jobStopReceipt
	var stopErr error
	for _, grandchild := range childSession.liveSubagentSessions() {
		recs, childReceipts, err := s.stopDelegateSubtreeWithReceipts(grandchild)
		stopped = append(stopped, recs...)
		receipts = append(receipts, childReceipts...)
		stopErr = errors.Join(stopErr, err)
	}
	managerStopped, managerReceipts, err := childSession.jobManager.stopRunningWithReceipts()
	stopped = append(stopped, managerStopped...)
	receipts = append(receipts, managerReceipts...)
	stopErr = errors.Join(stopErr, err)
	return stopped, receipts, stopErr
}

// directChildOwningDescendant returns the caller's direct-child session whose
// LIVE subtree owns jobID (spec §2's non-direct-descendant case). It is used to
// build the not_controllable guidance: a caller cannot directly control a job it
// does not own, but it CAN stop the direct delegate at the top of that job's
// subtree. Returns nil if jobID is not a known descendant of any live direct
// child. Leaf-lock: the per-hop resolution is the same single-hop step the live
// walk uses; no lock is held across the recursion.
func (s *Session) directChildOwningDescendant(jobID string) *Session {
	if s == nil {
		return nil
	}
	for _, child := range s.liveSubagentSessions() {
		// The direct child itself owns the job (a one-hop descendant).
		if rec, err := child.jobManager.loadStoredJob(jobID); err == nil && rec != nil && rec.OwnerSessionID == child.id {
			return child
		}
		// A session deeper in this child's live subtree owns the job (two+ hops).
		if _, _, _, _, ok := child.resolveDescendantJobOwner(jobID); ok {
			return child
		}
	}
	return nil
}

func (jm *jobManager) forwardLocked(e jobstore.Event) error {
	if jm.forward == nil || (jm.parentJobID == "" && jm.parentDelegateID == "") {
		return nil
	}
	return jm.forward(e)
}

func (jm *jobManager) forwardSnapshot(e jobstore.Event) error {
	jm.mu.Lock()
	forward := jm.forward
	parentJobID := jm.parentJobID
	parentDelegateID := jm.parentDelegateID
	jm.mu.Unlock()
	if forward == nil || (parentJobID == "" && parentDelegateID == "") {
		return nil
	}
	return forward(e)
}

func (jm *jobManager) recoverForwardedTerminalEvents() error {
	jm.mu.Lock()
	forward := jm.forward
	parentJobID := jm.parentJobID
	parentDelegateID := jm.parentDelegateID
	jm.mu.Unlock()
	if forward == nil || (parentJobID == "" && parentDelegateID == "") {
		return nil
	}

	child := job.ChildJournal{
		Store: jm.store, OwnerSessionID: jm.sessionID,
		ParentJobID: parentJobID, ParentDelegateID: parentDelegateID,
	}
	replay, err := child.TerminalEvents(jm.now)
	if err != nil {
		return err
	}
	for event := range replay {
		if err := forward(event); err != nil {
			return err
		}
	}
	return nil
}

func (jm *jobManager) recoverForwardedPendingNotifications() error {
	jm.mu.Lock()
	forward := jm.forward
	parentJobID := jm.parentJobID
	parentDelegateID := jm.parentDelegateID
	jm.mu.Unlock()
	if forward == nil || (parentJobID == "" && parentDelegateID == "") {
		return nil
	}

	child := job.ChildJournal{
		Store: jm.store, OwnerSessionID: jm.sessionID,
		ParentJobID: parentJobID, ParentDelegateID: parentDelegateID,
	}
	recs, err := child.PendingNotifications()
	if err != nil {
		return err
	}
	for _, rec := range recs {
		if err := forward(jobstore.Event{
			Kind:        jobstore.EventJobNotificationPending,
			TS:          job.RecoveredEventTime(rec, jm.now),
			JobID:       rec.JobID,
			TerminalGen: rec.TerminalGen,
			Provenance:  provenance.Clone(delivery.RecordNotificationProvenance(rec)),
		}); err != nil {
			return err
		}
	}
	return nil
}

var forwardEventAfterAppend func(*jobManager)

func (jm *jobManager) forwardEvent(e jobstore.Event) error {
	e.VisibleToSession = jm.sessionID
	// The copy lands in an ancestor's journal, which a crash reap or a sibling
	// branch's repair scans; the live group identity stays in the owner's own
	// journal, where only the owner's loss may reap it (#4843 review).
	e.ProcessGroupID, e.ProcessStartTime = 0, nil
	if held, err := job.AlreadyForwarded(jm.store, e); err != nil {
		return err
	} else if held {
		return nil
	}
	if err := jm.store.Append(e); err != nil {
		return err
	}
	if forwardEventAfterAppend != nil {
		forwardEventAfterAppend(jm)
	}
	if e.Kind != jobstore.EventJobNotificationPending || jm.enqueue == nil {
		return nil
	}
	rec, err := jm.store.LoadJob(e.JobID)
	if err != nil {
		return err
	}
	if rec == nil || !jobstore.ShouldDeliver(rec) {
		return nil
	}
	// Owner-scoped notifications (spec §3/§10 drive-down): a forwarded event only
	// ever arrives from a CHILD, so the record is owned by a descendant, never by
	// this session. Appending it above preserves visibility (the parent can still
	// job_list down the tree) and the drive signal, but pushing it onto this
	// session's rail would interrupt the parent about a job it did not create. The
	// owner (the subagent) renders it on its own rail and is driven; this session
	// is notified only about its own jobs (incl. its direct delegates, which
	// finalize through the parent's own jm.enqueue, not forwardEvent). This is the
	// live counterpart of the restore-path filter in armPendingTerminalNotifications.
	if rec.OwnerSessionID != "" && rec.OwnerSessionID != jm.sessionID {
		return nil
	}
	jm.enqueue(delivery.FromRecord(rec))
	return nil
}
