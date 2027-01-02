package agent

import (
	"context"
	"fmt"
	"slices"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"primeradiant.com/evener/agent/internal/supervision/watch"
)

// WatchEventKindNames lists the public event kinds accepted by watch requests.
var WatchEventKindNames = jobmgr.WatchEventKindNames

const (
	// shellDefaultTailBytes is the small peek tail shown inline when output
	// exceeds the ride-whole budget, and for running-job snapshots. The full
	// output stays in the OutputStore, reachable via the job transcript_ref.
	shellDefaultTailBytes = 1024
	// shellInlineOutputBytes is the read budget for delegate report output
	// (a bounded final result, not raw logs); shell peeks use shellDefaultTailBytes.
	shellInlineOutputBytes = 64 * 1024
)

func shellResultFromJobmgr(r jobmgr.ShellResult) shelltool.Result {
	return shelltool.Result{
		JobID:               r.JobID,
		Type:                r.Type,
		Status:              r.Status,
		Reason:              r.Reason,
		RunningInBackground: r.RunningInBackground,
		TimedOut:            r.TimedOut,
		ExitCode:            r.ExitCode,
		Output:              r.Output,
		Truncated:           r.Truncated,
		TotalBytes:          r.TotalBytes,
		DroppedBytes:        r.DroppedBytes,
	}
}

type shellOutputWriter struct {
	jm     *jobmgr.Manager
	jobID  string
	output *jobstore.OutputStore
}

// shellNotStarted is the result of a command Evener could not start. Its text is
// all that tells the model and the person why.
func shellNotStarted(err error) shelltool.Result {
	return shellStartFailure(fmt.Sprintf("shell start failed: %v", err))
}

func shellStartFailure(text string) shelltool.Result {
	return shelltool.Result{
		Type:   string(jobstore.JobShell),
		Status: string(jobstore.StatusFailed),
		Reason: "start_failed",
		Output: text,
	}
}

func (w shellOutputWriter) Write(b []byte) (int, error) {
	return w.jm.AppendJobOutput(w.jobID, w.output, b)
}

func runShell(ctx context.Context, jm *jobmgr.Manager, se execenv.StreamingExecutor, args shelltool.Request) shelltool.Result {
	blockTimeout := time.Duration(job.ClampBlockTimeoutMS(args.BlockTimeoutMS)) * time.Millisecond
	if ctx != nil {
		select {
		case <-ctx.Done():
			return shellNotStarted(ctx.Err())
		default:
		}
	}

	run, err := jm.NewDelayedShell(jobmgr.ShellSpec{Command: args.Command, Intent: args.Intent, WorkingDir: args.WorkingDir, Background: args.Background, Description: args.Description})
	if err != nil {
		return shellNotStarted(err)
	}

	writer := shellOutputWriter{jm: jm, jobID: run.Rec.JobID, output: run.Output}
	process, err := job.Start(ctx, jm.Clock(), se, args.Command, args.WorkingDir, args.MaxRuntimeMS, writer, func(signal func(), pid int) {
		jm.SetShellSignal(run, signal)
		jm.SetShellProcessIdentity(run, pid)
	})
	if err != nil {
		if process.TimedOut.Load() {
			return shellResultFromJobmgr(jm.FinishForegroundRuntimeTimeout(run, job.WaitResult{ExitCode: 124, Err: err}))
		}
		jm.DiscardDelayedShell(run)
		return shellNotStarted(err)
	}

	if args.Background {
		if err := jm.CommitDelayedShell(run); err != nil {
			process.Signal()
			return shellResultFromJobmgr(jm.ShellNotRecorded(run, err))
		}
		jm.ArmLongRunningReminder()
		go jm.FinalizeShellWhenDone(run, process)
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
		jm.BeforeWaitTimeoutDecision(&process.TimedOut)
		if process.TimedOut.Load() {
			return shellResultFromJobmgr(jm.FinishForegroundRuntimeTimeout(run, wait))
		}
		status, reason, exitCode := jm.ShellTerminalWithSignal(run, wait.ExitCode, wait.SignalName, process.TimedOut.Load(), wait.Err)
		output, total, truncated, _ := job.FullOutput(run.Output)
		// complete-or-handle (spec §0.6): defer keep/discard so shelltool.Render
		// can apply both layers (embed budget + tool-result char bound) before deciding.
		settle := func(keep bool) string {
			if !keep {
				jm.DiscardDelayedShell(run)
				return ""
			}
			if err := jm.CommitDelayedShell(run); err != nil {
				jm.DiscardDelayedShell(run)
				return ""
			}
			if args.NotifyOnKeptSync {
				// Nested run_code shell calls can discard or summarize the job
				// handle in the outer reply, so arm the durable terminal
				// notification and let outer-round settlement consume it only
				// when surfaced.
				finalize := jm.ShellFinalization(run.Rec.JobID, status, reason, exitCode)
				if err := finalize.WithRetry(jm.Clock()); err != nil {
					go finalize.UntilDurable(jm.Clock())
				}
			} else if err := jm.FinalizeKeptSync(run, status, reason, exitCode); err != nil {
				// finalizeKeptSync writes the terminal event without arming owner
				// notification (spec §6.4d: synchronous completion needs no duplicate
				// terminal notification). Retry that same no-notification path on error.
				go jm.KeptSyncFinalization(run, status, reason, exitCode).UntilDurable(jm.Clock())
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
		return shellResultFromJobmgr(jm.FinishForegroundRuntimeTimeout(run, wait))
	case job.BlockDeadline:
		jm.BeforeBlockTimeoutDecision(&process.TimedOut)
		if process.TimedOut.Load() {
			return shellResultFromJobmgr(jm.FinishForegroundRuntimeTimeout(run, process.Wait()))
		}
		jm.MarkRunBackground(run)
		if err := jm.CommitDelayedShell(run); err != nil {
			process.Signal()
			return shellResultFromJobmgr(jm.ShellNotRecorded(run, err))
		}
		output, total, truncated, _ := job.TailOutput(run.Output, shellDefaultTailBytes)
		jm.ArmLongRunningReminder()
		go jm.FinalizeShellWhenDone(run, process)
		return shelltool.Result{
			JobID:               run.Rec.JobID,
			Type:                string(run.Rec.Type),
			Status:              string(jobstore.StatusRunning),
			Reason:              "foreground_timeout",
			RunningInBackground: true,
			TimedOut:            true,
			WaitElapsedMS:       jm.Clock().Now().Sub(wake.Started).Milliseconds(),
			Output:              output,
			Truncated:           truncated,
			TotalBytes:          total,
			DroppedBytes:        run.Output.RetainedStart(),
		}
	case job.Cancelled:
		output, total, truncated, _ := job.FullOutput(run.Output)
		jm.DiscardDelayedShell(run)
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

// holdsRuntimeForOwnTimer reports whether releasing this runtime would lose a
// timer the session armed for itself. A resting session's timer fires only
// while its runtime is resident.
func (s *Session) holdsRuntimeForOwnTimer() bool {
	return s.jobManager != nil && s.jobManager.HoldsRuntimeForTimer()
}

// endOwnTimers ends every timer this session armed for itself. A Stop of a
// delegate calls it: a timer keeps the runtime resident and would otherwise
// wake the stopped delegate again. So does a fatal run error, after which no
// timer can wake the delegate. The timers end in memory at once, whatever
// the journal says; a record it refuses is owed and retried.
func (s *Session) endOwnTimers() {
	if s == nil || s.jobManager == nil {
		return
	}
	jm := s.jobManager
	if !jm.EndOwnTimerWatches() {
		return
	}
	jm.PublishWatchActivity()
	if err := jm.RecordOwedTimerEnds(); err != nil {
		s.emit(delivery.WarningDataFromError("record the end of a stopped delegate's timer", err))
	}
}

// jobManagerForToken resolves which jobManager owns a token's pending state.
func (s *Session) jobManagerForToken(tok *delivery.WatchSendToken) *jobmgr.Manager {
	if tok == nil {
		return nil
	}
	if tok.ChildSessionID == "" {
		return s.jobManager
	}
	if s.subagents == nil {
		return nil
	}
	if sub := s.subagents.get(tok.ChildSessionID); sub != nil && sub.sess != nil {
		return sub.sess.jobManager
	}
	return nil
}

// formatWatchStatuses projects the supplied configs into structured status rows,
// ordered by (source, id).
//
// The rows are ordered before returning. The walk above reads a registry
// snapshot, so without this the order varies between two snapshots of unchanged
// state -- unstable wire output, and row churn for a consumer that rebuilds its
// rows from it. The order lives here, next to the projection, rather than at
// each call site: four callers sorted the result afterward, and the fifth
// published an unordered projection that no test could distinguish from a
// changed one.
//
// It reads only config fields, so it takes no lock: the per-instant RFC3339Nano
// formatting and the sort run entirely outside the walk's lock.
func formatWatchStatuses(cfgs []watch.Snapshot) []WatchStatusInfo {
	statuses := make([]WatchStatusInfo, len(cfgs))
	for i := range cfgs {
		statuses[i] = watchStatusInfo(&cfgs[i])
	}
	sortWatchStatuses(statuses)
	return statuses
}

func sortWatchStatuses(statuses []WatchStatusInfo) {
	slices.SortStableFunc(statuses, func(a, b WatchStatusInfo) int {
		return watch.Compare(a.Source, a.ID, b.Source, b.ID)
	})
}

// LiveWatchRowsForSessions resolves the supplied thread IDs to the live watch
// rows that belong on each of their rows, in one pass over this session's live
// tree.
//
// The thread LIST path is why it exists: that path knows every row ID before it
// samples any of them, and resolving them one at a time would search the
// descendant tree once per row and ask every manager for its rows once per row
// -- a lock and a fresh slice per manager per row -- so a page of N sessions
// against N managers would pay up to N x N of both. A page takes one lock per
// manager: each manager appends its watches once, keyed by the row each one
// belongs on, and every requested ID reads its rows back out of that.
//
// An entry exists only for an ID this session can answer for: the root, or a
// live descendant. A present entry with an empty non-nil slice is a real answer
// -- that row has no watches now, so a watch cleared since the last refresh
// leaves the row; an absent ID (empty or unknown) means "no fresh sample, leave
// the cached projection alone". No IDs means no answers: nil.
func (s *Session) LiveWatchRowsForSessions(sessionIDs []string) map[string][]WatchStatusInfo {
	if s == nil || len(sessionIDs) == 0 {
		return nil
	}
	answerable := make(map[string]*Session, len(sessionIDs))
	answerable[s.ID()] = s
	for _, descendant := range s.liveDescendantSessions() {
		if descendant == nil {
			continue
		}
		answerable[descendant.ID()] = descendant
	}
	// The managers a row's watches can live in: every answerable session's own
	// manager, plus the sessions a delegate controller lets hold a receiver watch
	// for one of them -- a delegate session is not a subagent descendant, so its
	// manager would otherwise be missed. One controller serves its whole tree, so
	// its source list is asked for once, not once per row.
	rows := make(map[string][]WatchStatusInfo, len(answerable))
	seenManagers := make(map[*jobmgr.Manager]struct{}, len(answerable))
	seenControllers := make(map[*delegateTreeController]struct{}, 1)
	appendManager := func(session *Session) {
		if session == nil || session.jobManager == nil {
			return
		}
		if _, ok := seenManagers[session.jobManager]; ok {
			return
		}
		seenManagers[session.jobManager] = struct{}{}
		pending := session.jobManager.WatchStatusSnapshots()
		for i := range pending {
			rows[pending[i].Row] = append(rows[pending[i].Row], watchStatusInfo(&pending[i].Cfg))
		}
	}
	for _, session := range answerable {
		appendManager(session)
		controller := session.delegateController
		if controller == nil {
			continue
		}
		if _, ok := seenControllers[controller]; ok {
			continue
		}
		seenControllers[controller] = struct{}{}
		for _, source := range session.stableWatchSourceSessions() {
			appendManager(source)
		}
	}
	out := make(map[string][]WatchStatusInfo, len(sessionIDs))
	for _, sessionID := range sessionIDs {
		if _, ok := answerable[sessionID]; !ok {
			continue
		}
		sessionRows := rows[sessionID]
		if sessionRows == nil {
			sessionRows = []WatchStatusInfo{}
		}
		sortWatchStatuses(sessionRows)
		out[sessionID] = sessionRows
	}
	return out
}

func watchStatusInfo(s *watch.Snapshot) WatchStatusInfo {
	var cadences []WatchCadenceInfo
	for cadence := range s.Cadences {
		cadences = append(cadences, WatchCadenceInfo(cadence))
	}
	return WatchStatusInfo{
		ID:             s.ID,
		Source:         watch.PublicSource(s.Source, s.Target),
		Target:         s.Target,
		SendTo:         s.SendTo,
		Note:           s.Note,
		Cadence:        cadences,
		OutputMatch:    s.OutputMatch,
		Events:         append([]string(nil), s.Events...),
		WildcardEvents: s.WildcardEvents,
		Deliveries:     s.Accounting.Deliveries(),
		DeliveryTimes:  s.Accounting.DeliveryTimes(),
		CreatedAt:      s.CreatedAt.Format(time.RFC3339Nano),
		Active:         s.Active(),
	}
}
