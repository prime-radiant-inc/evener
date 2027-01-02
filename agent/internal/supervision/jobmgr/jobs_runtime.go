package jobmgr

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/execsupport/procgroup"
	"slices"
	"sync/atomic"
	"time"
)

func (jm *Manager) Listing() *job.Listing {
	return job.NewListing(jm.store, jm.sessionID, &jm.runs, &jm.mu)
}

func (jm *Manager) emitJobStarted(e jobstore.Event, run *job.Run) {
	if jm == nil || jm.emit == nil {
		return
	}
	jobType := string(e.Type)
	task := e.Task
	originTurnID := e.OriginTurnID
	originToolCallID := e.OriginToolCallID
	originItemID := e.OriginItemID
	background := false
	command := ""
	parentDelegateID := e.ParentDelegateID
	intent := ""
	if run != nil {
		if run.Rec != nil {
			if run.Rec.Type != "" {
				jobType = string(run.Rec.Type)
			}
			background = run.Rec.Background
			command = run.Rec.Command
			parentDelegateID = envvars.FirstNonEmpty(run.Rec.ParentDelegateID, parentDelegateID)
			task = envvars.FirstNonEmpty(run.Rec.Task, task)
			intent = run.Rec.Intent
			originTurnID = envvars.FirstNonEmpty(run.Rec.OriginTurnID, originTurnID)
			originToolCallID = envvars.FirstNonEmpty(run.Rec.OriginToolCallID, originToolCallID)
			originItemID = envvars.FirstNonEmpty(run.Rec.OriginItemID, originItemID)
		}
	}
	if jobType != string(jobstore.JobShell) {
		return
	}
	jm.emit(events.EventJobStarted, events.JobStartedData{
		JobID:            e.JobID,
		JobType:          jobType,
		Status:           string(jobstore.StatusRunning),
		Background:       background,
		Command:          command,
		ParentDelegateID: parentDelegateID,
		Task:             task,
		Intent:           intent,
		TranscriptRef:    jobstore.ShellTranscriptRef(e.JobID),
		OriginTurnID:     originTurnID,
		OriginToolCallID: originToolCallID,
		OriginItemID:     originItemID,
	}, provenance.Clone(e.Provenance))
}

func (jm *Manager) emitJobFinished(e jobstore.Event, run *job.Run) {
	if jm == nil || jm.emit == nil {
		return
	}
	jobType := string(e.Type)
	task := e.Task
	originTurnID := e.OriginTurnID
	originToolCallID := e.OriginToolCallID
	originItemID := e.OriginItemID
	background := false
	command := ""
	description := ""
	intent := ""
	parentDelegateID := e.ParentDelegateID
	if run != nil && run.Rec != nil {
		if run.Rec.Type != "" {
			jobType = string(run.Rec.Type)
		}
		background = run.Rec.Background
		command = run.Rec.Command
		description = run.Rec.Description
		intent = run.Rec.Intent
		parentDelegateID = envvars.FirstNonEmpty(run.Rec.ParentDelegateID, parentDelegateID)
		task = envvars.FirstNonEmpty(run.Rec.Task, task)
		originTurnID = envvars.FirstNonEmpty(run.Rec.OriginTurnID, originTurnID)
		originToolCallID = envvars.FirstNonEmpty(run.Rec.OriginToolCallID, originToolCallID)
		originItemID = envvars.FirstNonEmpty(run.Rec.OriginItemID, originItemID)
	}
	if jobType != string(jobstore.JobShell) {
		return
	}
	jm.emit(events.EventJobFinished, events.JobFinishedData{
		JobID:            e.JobID,
		JobType:          jobType,
		Status:           string(e.Status),
		Reason:           e.Reason,
		ExhaustionBudget: e.ExhaustionBudget,
		ExhaustionLimit:  e.ExhaustionLimit,
		ExitCode:         e.ExitCode,
		OutputBytes:      e.OutputBytes,
		TranscriptRef:    jobstore.ShellTranscriptRef(e.JobID),
		Background:       background,
		Command:          command,
		ParentDelegateID: parentDelegateID,
		Task:             task,
		Description:      envvars.FirstNonEmpty(description, task),
		Intent:           intent,
		OriginTurnID:     originTurnID,
		OriginToolCallID: originToolCallID,
		OriginItemID:     originItemID,
	}, provenance.Clone(e.Provenance))
}

func (jm *Manager) ReadOutput(jobID string, tailBytes int) (content string, total int64, truncated bool, err error) {
	return jm.ReadOutputEdge(jobID, tailBytes, false)
}

func (jm *Manager) ReadOutputFromHead(jobID string, headBytes int) (content string, total int64, truncated bool, err error) {
	return jm.ReadOutputEdge(jobID, headBytes, true)
}

func (jm *Manager) ReadOutputEdge(jobID string, maxBytes int, fromHead bool) (string, int64, bool, error) {
	run, rec, err := jm.RecordForRead(jobID)
	if err != nil {
		return "", 0, false, err
	}
	if run != nil {
		if fromHead {
			b, total, truncated, err := run.Output.Head(maxBytes)
			return job.StringOutputResult(b, total, truncated, err)
		}
		return job.TailOutput(run.Output, maxBytes)
	}
	if rec == nil {
		return "", 0, false, jobview.NotFound(jobID)
	}
	snapshot, err := jobview.ReadClosedOutput(jm.OutputPathForJob(rec, jobID), rec, maxBytes, fromHead)
	return string(snapshot.Content), snapshot.TotalBytes, snapshot.Truncated, err
}

func (jm *Manager) ReadOutputHeadTail(jobID string, inlineMaxBytes, headBytes, tailBytes int) (jobview.OutputExcerpt, error) {
	run, rec, err := jm.RecordForRead(jobID)
	if err != nil {
		return jobview.OutputExcerpt{}, err
	}
	if run != nil {
		return jobview.ReadLiveExcerpt(run.Output, inlineMaxBytes, headBytes, tailBytes)
	}
	if rec == nil {
		return jobview.OutputExcerpt{}, jobview.NotFound(jobID)
	}
	return jobview.ReadClosedExcerpt(jm.OutputPathForJob(rec, jobID), rec, inlineMaxBytes, headBytes, tailBytes)
}

// readOutputPage resolves the live owner first and reads one coherent raw
// page. The record it resolved is the projection's one source, so the rider
// never pairs this page's bytes with a record a second lookup re-resolved
// (settlement can land between the two).
func (jm *Manager) ReadOutputPage(jobID string, beforeBytes *int64, maxBytes int) (jobstore.OutputWindowSnapshot, *jobstore.JobRecord, bool, error) {
	run, rec, err := jm.RecordForRead(jobID)
	if err != nil {
		return jobstore.OutputWindowSnapshot{}, nil, false, err
	}
	if run != nil {
		page, err := run.Output.ReadPage(beforeBytes, maxBytes)
		return page, rec, true, err
	}
	if rec == nil {
		return jobstore.OutputWindowSnapshot{}, nil, false, nil
	}
	page, err := jobview.ReadOutputPage(jm.OutputPathForJob(rec, jobID), rec, beforeBytes, maxBytes)
	return page, rec, true, err
}

// recordForRead resolves jobID's record with the live-first order both
// readOutputPage and Session.JobGet depend on: the running record when the
// job is live, else the store's folded record. run is non-nil only when a live
// job owns jobID (readOutputPage reads the live output buffer through it);
// rec is a SNAPSHOT of the live record when the job is running, else the
// store's already-folded record, and nil when neither holds the job.
//
// The live record is cloned under jm.mu: the job path mutates it in place
// there (finalizeJob, stampLastActivityLocked), and a caller
// reads the returned record after the lock is released - the same reason every
// other live-record reader in this file clones under the lock.
func (jm *Manager) RecordForRead(jobID string) (run *job.Run, rec *jobstore.JobRecord, err error) {
	if jm == nil {
		return nil, nil, nil
	}
	jm.mu.Lock()
	run = jm.runs.Get(jobID)
	var snapshot *jobstore.JobRecord
	if run != nil {
		snapshot = run.Rec.Clone()
	}
	jm.mu.Unlock()
	if run != nil {
		return run, snapshot, nil
	}
	rec, err = jm.store.LoadJob(jobID)
	return nil, rec, err
}

// findJobRecord resolves one job's current record: the live snapshot while the
// job is still running, else the store's folded record.
func (jm *Manager) FindJobRecord(jobID string) (*jobstore.JobRecord, error) {
	rec, err := jm.store.LoadJob(jobID)
	if err != nil {
		return nil, err
	}
	// Read after the store: a live job's start is already durable, so a job the
	// store knows cannot be missed for having started in between.
	if live := jm.Listing().Live()[jobID]; live != nil {
		return live, nil
	}
	if rec == nil {
		return nil, jobview.NotFound(jobID)
	}
	return rec, nil
}

// flushLiveJobOutput flushes the output store of one job this manager is still
// running, if it has one.
func (jm *Manager) FlushLiveJobOutput(jobID string) error {
	jm.mu.Lock()
	run := jm.runs.Get(jobID)
	jm.mu.Unlock()
	if run == nil || run.Output == nil {
		return nil
	}
	return run.Output.Flush()
}

func (jm *Manager) AppendJobOutput(jobID string, output *jobstore.OutputStore, b []byte) (int, error) {
	return jm.AppendJobOutputWithProvenance(jobID, output, b, nil)
}

func (jm *Manager) AppendJobOutputWithProvenance(jobID string, output *jobstore.OutputStore, b []byte, p *provenance.Causal) (int, error) {
	if output == nil {
		return 0, nil
	}
	n, err := output.Append(b)
	if err == nil && n > 0 {
		// Len is the post-append lifetime byte count, the offset space the output
		// matcher scans in; pass it as the chunk's end offset.
		jm.FeedJobOutputWithProvenance(jobID, b[:n], output.Len(), p)
	}
	return n, err
}

func (jm *Manager) ReconcileLostJobs() error {
	loadRunning := func() (map[string]*jobstore.JobRecord, error) {
		return jm.store.LoadJobsWhere(func(rec *jobstore.JobRecord) bool { return rec.Status == jobstore.StatusRunning })
	}
	return jm.reconcileLostJobsWithLoad(loadRunning, jm.store.LoadWatches)
}

func (jm *Manager) reconcileLostJobsWithLoad(loadJobs func() (map[string]*jobstore.JobRecord, error), loadWatches func() (map[string]*jobstore.WatchRecord, error)) error {
	recs, err := loadJobs()
	if err != nil {
		return err
	}
	watches, err := loadWatches()
	if err != nil {
		return err
	}

	jm.mu.Lock()
	live := make(map[string]bool, jm.runs.Len())
	for jobID := range jm.runs.All() {
		live[jobID] = true
	}
	jm.mu.Unlock()

	localRecs := make(map[string]*jobstore.JobRecord, len(recs))
	copies := make(map[string]*jobstore.JobRecord)
	for jobID, rec := range recs {
		if rec.OwnerSessionID != "" && rec.OwnerSessionID != jm.sessionID {
			copies[jobID] = rec
			continue
		}
		localRecs[jobID] = rec
	}
	// The owner forwards an end once, when it has one. A copy that missed it
	// takes it from the owner's journal, whether or not the owner opens again.
	// The delegate tree has read the journals of its own delegates by now. One
	// that cannot be read belongs to a delegate the tree no longer knows: its
	// copies stay as they are for the next restore.
	ends, err := job.EndsRecordedByOwners(jm.dir, copies, jm.now())
	if err != nil && jm.emit != nil {
		jm.emit(events.EventWarning, delivery.WarningDataFromError("the state of a delegate's commands may be out of date, because its record of them could not be read", err), nil)
	}
	for _, jobID := range slices.Sorted(maps.Keys(ends)) {
		if err := jm.ForwardEvent(ends[jobID]); err != nil {
			return err
		}
	}

	for _, finished := range jobstore.Reconcile(localRecs, live, jm.now()) {
		rec := localRecs[finished.JobID]
		// The runtime that owned this job is gone. A background shell job's
		// process group survived it, adopted by init: reap it before recording
		// the loss, so the job does not outlive its session (#4843). The reap
		// re-verifies the group's start time, so a recycled pgid stays safe.
		job.ReapBackgroundProcessGroup(rec)
		// A retired delegate's output belongs to the runtime that wrote it and is
		// never read, so its unreadable artifacts cannot stop the restore.
		if string(rec.Type) != jobstore.DelegateResourceType {
			// Commit recovered output before recording its count: bytes batched in
			// the page cache survive a process-only crash, and a durable count
			// naming them would be rejected once a later power loss dropped them.
			if total, err := jobstore.CommitOutput(jm.OutputPathForJob(rec, finished.JobID)); err == nil {
				finished.OutputBytes = total
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		finished.Provenance = provenance.Clone(rec.Provenance)
		pending := jobstore.Event{
			Kind:        jobstore.EventJobNotificationPending,
			TS:          finished.TS,
			JobID:       finished.JobID,
			TerminalGen: finished.TerminalGen,
			Provenance:  provenance.Clone(rec.Provenance),
		}
		events := []jobstore.Event{finished, pending}
		events = append(events, recoveredTerminalWatchClearEvents(watches, finished.JobID, finished.TS)...)
		if err := jm.appendJobEvents(events); err != nil {
			return err
		}
		if jm.enqueue != nil {
			// The reconcile event's terminal facts are fresher than the
			// loaded record's; every other field projects from the record
			// through the shared constructor.
			notification := delivery.FromRecord(rec)
			notification.TerminalGen = finished.TerminalGen
			notification.Status = string(finished.Status)
			notification.Reason = finished.Reason
			notification.ExhaustionBudget = finished.ExhaustionBudget
			notification.ExhaustionLimit = finished.ExhaustionLimit
			notification.OutputBytes = finished.OutputBytes
			notification.ExitCode = finished.ExitCode
			jm.enqueue(notification)
		}
	}
	return nil
}

func recoveredTerminalWatchClearEvents(watches map[string]*jobstore.WatchRecord, jobID string, ts time.Time) []jobstore.Event {
	return WatchClearEventsForRecords(watches, ts, "auto_removed_terminal", func(watch *jobstore.WatchRecord) bool {
		return watch.Target == jobID
	})
}

func (jm *Manager) clearUnrestoredActiveWatches() error {
	watches, err := jm.store.LoadWatches()
	if err != nil {
		return err
	}
	cleared := WatchClearEventsForRecords(watches, jm.now(), "runtime_lost", includeAllWatchRecords)
	if err := jm.appendJobEvents(cleared); err != nil {
		return err
	}
	// Nothing has told these watchers their watch is gone. This runs inside the
	// constructor, before the session wires the notification and send rails and
	// before reconcileLostJobs makes the targets' terminal outcomes durable, so
	// the callback-cancellation or send notice is left to
	// noticeUnrestoredWatchEnds later in the restore sequence; the records are
	// what it has to speak from.
	for _, event := range cleared {
		if watch := watches[event.WatchID]; watch != nil {
			jm.watchesLostAtRestore = append(jm.watchesLostAtRestore, watch)
		}
	}
	return nil
}

func includeAllWatchRecords(*jobstore.WatchRecord) bool { return true }

func WatchClearEventsForRecords(watches map[string]*jobstore.WatchRecord, ts time.Time, endReason string, include func(*jobstore.WatchRecord) bool) []jobstore.Event {
	if len(watches) == 0 {
		return nil
	}
	var watchIDs []string
	for watchID, watch := range watches {
		if watch == nil || !watch.Active || watch.Generation == "" || !include(watch) {
			continue
		}
		watchIDs = append(watchIDs, watchID)
	}
	slices.Sort(watchIDs)
	events := make([]jobstore.Event, 0, len(watchIDs))
	for _, watchID := range watchIDs {
		watch := watches[watchID]
		events = append(events, jobstore.Event{
			Kind:    jobstore.EventWatchCleared,
			TS:      ts,
			WatchID: watchID,
			Watch: &jobstore.WatchEvent{
				Generation: watch.Generation,
				EndReason:  endReason,
			},
		})
	}
	return events
}

func (jm *Manager) OutputPathForJob(rec *jobstore.JobRecord, jobID string) string {
	if rec != nil && rec.OutputPath != "" {
		return rec.OutputPath
	}
	return filepath.Join(jm.dir, "jobs", jobID+".log")
}

// runningJobIDs returns a snapshot of the durably-started running job IDs.
func (jm *Manager) RunningJobIDs() []string {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	ids := make([]string, 0, jm.runs.Len())
	for id, run := range jm.runs.All() {
		if run.DurableStarted {
			ids = append(ids, id)
		}
	}
	return ids
}

// jobDone returns the completion channel of jobID's running job. The channel
// is captured from the registry so a later finish or abandonment cannot
// replace the handle before the caller waits on it.
func (jm *Manager) JobDone(jobID string) (<-chan struct{}, bool) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	run := jm.runs.Get(jobID)
	if run == nil {
		return nil, false
	}
	return run.Done(), true
}

// waitForJobDone waits up to timeout for jobID's captured completion channel.
// A job with no running run has already completed.
func (jm *Manager) WaitForJobDone(ctx context.Context, jobID string, timeout time.Duration) bool {
	done, ok := jm.JobDone(jobID)
	if !ok {
		return true
	}
	timer := jm.clock.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C():
		return false
	case <-ctx.Done():
		return false
	}
}

// StopReceipt is the exact process-local completion boundary for the run
// observed by stopWithReceipt. It is captured while jm.mu still protects that
// run, before its signal callback can begin asynchronous termination.
type StopReceipt struct {
	manager *Manager
	jobID   string
	run     *job.Run
}

func (r StopReceipt) Wait() error {
	if r.manager != nil && r.manager.stopReceiptBeforeWait != nil {
		r.manager.stopReceiptBeforeWait(r.jobID)
	}
	if r.run == nil || r.run.Done() == nil {
		return fmt.Errorf("owned job %s has no completion receipt", r.jobID)
	}
	<-r.run.Done()
	if job.RunCompletion(r.run.Completion.Load()) != job.RunCompletionDurable {
		return fmt.Errorf("owned job %s ended without durable completion", r.jobID)
	}
	return nil
}

func (jm *Manager) Stop(jobID string) (*jobstore.JobRecord, error) {
	rec, _, err := jm.stopWithReceipt(jobID)
	return rec, err
}

func (jm *Manager) stopRunningJobLocked(jobID string, run *job.Run) (*jobstore.JobRecord, *StopReceipt, func(), error) {
	rec := run.Rec.Clone()
	receipt := &StopReceipt{manager: jm, jobID: jobID, run: run}
	if run.Finalize != nil || run.Terminal != nil || run.Rec.Status.IsTerminal() {
		return rec, receipt, nil, nil
	}
	run.StopStatus = jobstore.StatusCancelled
	run.StopReason = "stopped_by_parent"
	rec.Status = run.StopStatus
	rec.Reason = run.StopReason
	return rec, receipt, run.Signal, nil
}

// stopRunningWithReceipts captures every durably-started run and accepts its
// stop while one jm.mu critical section excludes finalization and abandonment.
// Signal callbacks and the after-capture hook run only after the lock is
// released, signals first and the hook even when stopping a run reported an
// error.
func (jm *Manager) StopRunningWithReceipts() ([]*jobstore.JobRecord, []StopReceipt, error) {
	if jm == nil || jm.store == nil {
		return nil, nil, nil
	}
	jm.mu.Lock()
	var stopped []*jobstore.JobRecord
	var receipts []StopReceipt
	var signals []func()
	var stopErr error
	for jobID, run := range jm.runs.All() {
		if !run.DurableStarted {
			continue
		}
		rec, receipt, signal, err := jm.stopRunningJobLocked(jobID, run)
		if err != nil {
			stopErr = errors.Join(stopErr, err)
			continue
		}
		if rec != nil {
			stopped = append(stopped, rec)
		}
		if receipt != nil {
			receipts = append(receipts, *receipt)
		}
		if signal != nil {
			signals = append(signals, signal)
		}
	}
	jm.mu.Unlock()
	for _, signal := range signals {
		signal()
	}
	if jm.stopReceiptsAfterCapture != nil {
		jm.stopReceiptsAfterCapture()
	}
	return stopped, receipts, stopErr
}

// stopWithReceipt preserves stop's nonblocking contract while giving the
// delegate fatal-finalization path an exact run receipt to join. Callers must
// wait only after all subtree jobs have been signalled and no manager or
// session lock is held.
func (jm *Manager) stopWithReceipt(jobID string) (*jobstore.JobRecord, *StopReceipt, error) {
	jm.mu.Lock()
	run := jm.runs.Get(jobID)
	if run != nil {
		rec, receipt, signal, err := jm.stopRunningJobLocked(jobID, run)
		jm.mu.Unlock()
		if err != nil {
			return nil, nil, err
		}
		if signal != nil {
			signal()
		}
		return rec, receipt, nil
	}
	jm.mu.Unlock()

	rec, err := jm.store.LoadJob(jobID)
	if err != nil {
		return nil, nil, err
	}
	if rec == nil {
		return nil, nil, jobview.NotFound(jobID)
	}
	return rec, nil, nil
}

// leaveRunningLocked removes a run whose caller still has to close its output,
// tell its owner and signal done, and records that work for closeRuntimeState.
// The run leaves first because the owner's activity report counts the
// registry's runs and whoever wakes on done expects the run to be out of it.
// Callers hold jm.mu and invoke the returned accounting callback only after
// unlocking.
func (jm *Manager) leaveRunningLocked(run *job.Run) func() {
	jm.runs.Finish(run)
	if jm.stableParent != nil {
		return jm.stableParent.Finished
	}
	return nil
}

func (jm *Manager) Finalize(jobID string, status jobstore.Status, reason string, exitCode *int) error {
	return jm.finalizeWithRun(jobID, func(run *job.Run) (jobstore.Status, string, *int, error) {
		return status, reason, exitCode, nil
	})
}

// finalizeKeptSync finalizes a within-bound shell job that is being kept
// (complete-or-handle, spec §0.6). It fires watches but does NOT append
// EventJobNotificationPending or enqueue an owner notification — the model
// already received the complete result inline (spec §6.4d).
func (jm *Manager) FinalizeKeptSync(run *job.Run, status jobstore.Status, reason string, exitCode *int) error {
	defer jm.PublishWatchActivity()
	jm.mu.Lock()
	terminal := run.Terminal
	jm.mu.Unlock()
	terminal, err := jm.finishJob(run, terminal, func(*job.Run) (jobstore.Status, string, *int, error) {
		return status, reason, exitCode, nil
	})
	if err != nil {
		return err
	}

	jm.mu.Lock()
	if jm.runs.Get(run.Rec.JobID) != run || run.Terminal != terminal {
		jm.mu.Unlock()
		return nil
	}
	watchRegistryEvents, expiredWatches, watchRootProvenance := jm.expireJobWatchesLocked(run.Rec.JobID)
	if err := jm.appendRegistry(watchRegistryEvents); err != nil {
		jm.mu.Unlock()
		return err
	}
	watchNotifications, watchDeliveries := jm.completeExpiredJobWatchesLocked(run.Rec.JobID, expiredWatches, watchRootProvenance)
	jm.mu.Unlock()
	jm.enqueueWatchNotifications(watchNotifications)
	jm.recordWatchSendsAndKick(watchDeliveries)
	// No EventJobNotificationPending, no jm.enqueue call: kept within-bound
	// jobs completed before the tool returned (spec §6.4d).

	jm.mu.Lock()
	var finished func()
	if jm.runs.Get(run.Rec.JobID) == run && run.Terminal == terminal {
		finished = jm.leaveRunningLocked(run)
	}
	jm.mu.Unlock()
	if finished != nil {
		finished()
	}
	_ = run.Output.Close()
	if run.DelegateShell != nil {
		run.DelegateShell.Finish()
	}
	run.CloseDoneDurable()
	return nil
}

func (jm *Manager) finalizeWithRun(jobID string, prepare job.PrepareFinish) error {
	return jm.runs.Finalize(&jm.mu, jobID, func(run *job.Run, terminal *job.TerminalJob) error {
		terminal, err := jm.finishJob(run, terminal, prepare)
		if err != nil {
			return err
		}
		return jm.armFinalizedJob(run, terminal)
	})
}

// Both kept and notified jobs forward and emit the durable finish before
// settling watches. Only notified jobs then arm an owner notification.
func (jm *Manager) finishJob(run *job.Run, terminal *job.TerminalJob, prepare job.PrepareFinish) (*job.TerminalJob, error) {
	terminal, err := jm.runs.FinishOrReplay(&jm.mu, run, terminal, prepare, jm.now, jm.appendEvent)
	if err != nil {
		return nil, err
	}
	if err := jm.forwardFinishedJob(run, terminal); err != nil {
		return nil, err
	}
	jm.emitFinishedJob(run, terminal)
	return terminal, nil
}

func (jm *Manager) forwardFinishedJob(run *job.Run, terminal *job.TerminalJob) error {
	if terminal == nil || terminal.FinishedForwarded {
		return nil
	}
	if jm.forwardDisabled(run) {
		return nil
	}
	if err := jm.ForwardSnapshot(terminal.Finished); err != nil {
		return err
	}
	jm.mu.Lock()
	if jm.runs.Get(run.Rec.JobID) == run && run.Terminal == terminal {
		terminal.FinishedForwarded = true
	}
	jm.mu.Unlock()
	return nil
}

func (jm *Manager) emitFinishedJob(run *job.Run, terminal *job.TerminalJob) {
	if terminal == nil || terminal.FinishedEmitted {
		return
	}
	jm.emitJobFinished(terminal.Finished, run)
	jm.mu.Lock()
	if jm.runs.Get(run.Rec.JobID) == run && run.Terminal == terminal {
		terminal.FinishedEmitted = true
	}
	jm.mu.Unlock()
}

func (jm *Manager) HasLiveRuns() bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.runs.Len() > 0
}

func (jm *Manager) HasNoticeEmissionInFlight() bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return jm.noticesInFlight > 0
}

func (jm *Manager) noteNoticeEmission(delta int) {
	jm.mu.Lock()
	jm.noticesInFlight += delta
	jm.mu.Unlock()
}

// enqueueNotifications queues a group of notifications onto the owner's rail
// and wakes it ONCE, reporting whether anything was queued (a manager with no
// rail wired queues nothing, and its owner still owes a kick). Every notice
// still travels the same single enqueue rail; only the wake is held, so one
// event that has several things to say costs the model one turn, not one turn
// per thing. Without a session-wired hold it degrades to a wake per notice,
// which is the old behavior and still correct — just noisier.
func (jm *Manager) EnqueueNotifications(notifs []delivery.JobNotification) bool {
	if len(notifs) == 0 || jm.enqueue == nil {
		return false
	}
	release := func() {}
	if jm.holdWake != nil {
		release = jm.holdWake()
	}
	defer release()
	for _, n := range notifs {
		jm.enqueue(n)
	}
	return true
}

func (jm *Manager) armFinalizedJob(run *job.Run, terminal *job.TerminalJob) error {
	defer jm.PublishWatchActivity()
	jm.noteNoticeEmission(1)
	defer jm.noteNoticeEmission(-1)
	jm.mu.Lock()
	if jm.runs.Get(run.Rec.JobID) != run || run.Terminal != terminal {
		jm.mu.Unlock()
		return nil
	}
	pendingAppended := terminal.NotificationPendingAppended
	var watchNotifications []delivery.JobNotification
	var watchDeliveries []watchSendDelivery
	var watchRegistryEvents []jobstore.Event
	var expiredWatches []expiredJobWatch
	var watchRootProvenance *provenance.Causal
	if !pendingAppended {
		watchRegistryEvents, expiredWatches, watchRootProvenance = jm.expireJobWatchesLocked(run.Rec.JobID)
	}

	// A completion is ONE event with two things to say: the watches it settled
	// and the job's own terminal status. They are collected here and queued
	// together at the end, so an idle owner is woken once and reads both in the
	// same notification turn instead of being interrupted twice about the same
	// completion. Only the wake is coalesced — every durable record below is
	// written exactly where and when it was before.
	var ownNotices []delivery.JobNotification
	var watchSendRecorded bool
	flushNotices := func() {
		if queued := jm.EnqueueNotifications(ownNotices); watchSendRecorded && !queued {
			jm.Kick()
		}
		ownNotices = nil
		watchSendRecorded = false
	}

	if !pendingAppended {
		if err := jm.appendRegistry(watchRegistryEvents); err != nil {
			jm.mu.Unlock()
			return err
		}
		watchNotifications, watchDeliveries = jm.completeExpiredJobWatchesLocked(run.Rec.JobID, expiredWatches, watchRootProvenance)
		jm.mu.Unlock()
		ownNotices = jm.routeWatchNotifications(watchNotifications)
		var tokens []delivery.JobNotification
		tokens, watchSendRecorded, _ = jm.recordWatchSends(watchDeliveries)
		ownNotices = append(ownNotices, tokens...)
	} else {
		jm.mu.Unlock()
	}

	if !pendingAppended {
		pending := jobstore.Event{
			Kind:        jobstore.EventJobNotificationPending,
			TS:          terminal.Finished.TS,
			JobID:       run.Rec.JobID,
			TerminalGen: terminal.Generation,
			Provenance:  provenance.Clone(run.Rec.Provenance),
		}
		if err := jm.appendEvent(pending); err != nil {
			flushNotices()
			return err
		}
		jm.mu.Lock()
		if jm.runs.Get(run.Rec.JobID) == run && run.Terminal == terminal {
			terminal.NotificationPending = pending
			terminal.NotificationPendingAppended = true
		}
		jm.mu.Unlock()
	}

	if hook := jm.testOnlyAfterNotifyPendingAppend; hook != nil && terminal.NotificationPendingAppended {
		hook(run.Rec.JobID)
	}

	if err := jm.forwardPendingJobNotification(run, terminal); err != nil {
		flushNotices()
		return err
	}
	stable, err := jm.persistStableShellAttention(run.Rec.JobID)
	if err != nil {
		flushNotices()
		return err
	}

	jm.mu.Lock()
	if jm.runs.Get(run.Rec.JobID) != run {
		jm.mu.Unlock()
		flushNotices()
		return nil
	}
	finished := jm.leaveRunningLocked(run)
	jm.mu.Unlock()
	if finished != nil {
		finished()
	}

	_ = run.Output.Close()

	if !stable {
		// Enqueue the terminal owner notification BEFORE closing done: anything that
		// wakes on done (blocked reads, boundary checks) must find the notification
		// already queued, or a notification turn driven right after the wake drains
		// an empty queue and the delivery slips a boundary. The watch settlements
		// collected above ride the same enqueue, in the documented order — watch
		// notices first, then the terminal.
		ownNotices = append(ownNotices, delivery.FromRecord(run.Rec))
	}
	flushNotices()
	if run.DelegateShell != nil {
		run.DelegateShell.Finish()
	}
	run.CloseDoneDurable()
	return nil
}

// persistStableShellAttention reports whether the sampled parent owns the
// notification. Later changes to event forwarding cannot reroute that wake.
func (jm *Manager) persistStableShellAttention(jobID string) (bool, error) {
	jm.mu.Lock()
	parent := jm.stableParent
	parentDelegateID := jm.parentDelegateID
	jm.mu.Unlock()
	record, err := parent.ArmCompletion(jm.store, parentDelegateID, jobID)
	if err != nil {
		return true, err
	}
	if record == nil {
		return false, nil
	}
	if hook := jm.testOnlyAfterStableAttentionArm; hook != nil {
		hook(record.JobID)
	}
	if record.NotifyState != jobstore.NotifyDelivered {
		delivered := jobstore.Event{
			Kind:        jobstore.EventJobNotificationDelivered,
			TS:          jm.now(),
			JobID:       record.JobID,
			TerminalGen: record.TerminalGen,
		}
		if err := jm.appendEvent(delivered); err != nil {
			return true, err
		}
		if err := jm.ForwardSnapshot(delivered); err != nil {
			parent.WarnForwardFailure(err)
		}
	}
	return true, nil
}

func (jm *Manager) forwardPendingJobNotification(run *job.Run, terminal *job.TerminalJob) error {
	if terminal == nil || terminal.NotificationPendingForwarded || !terminal.NotificationPendingAppended {
		return nil
	}
	if jm.forwardDisabled(run) {
		return nil
	}
	if err := jm.ForwardSnapshot(terminal.NotificationPending); err != nil {
		return err
	}
	jm.mu.Lock()
	if jm.runs.Get(run.Rec.JobID) == run && run.Terminal == terminal {
		terminal.NotificationPendingForwarded = true
	}
	jm.mu.Unlock()
	return nil
}

func (jm *Manager) forwardDisabled(run *job.Run) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	return run != nil && run.ForwardDisabled
}

func (jm *Manager) ArmPendingTerminalNotifications() error {
	recs, err := jm.store.LoadJobsWhere(func(rec *jobstore.JobRecord) bool {
		// Restore re-arm filters to OWNED records (spec §3 settle). A forwarded
		// copy of a direct child's own job (OwnerSessionID is the child, not this
		// session) is a DRIVE SIGNAL, not the parent's render: re-arming it onto
		// the parent's rail would wake-storm the parent about jobs it does not own
		// at every restart. The child's own ledger re-arms in the child's own
		// restore and renders in the child's own turn; the parent drives it.
		rearm, _ := job.RearmTerminalNotification(rec, jm.sessionID)
		return rearm
	})
	if err != nil {
		return err
	}
	for _, rec := range slices.SortedFunc(maps.Values(recs), jobview.CompareNewestFirst) {
		pending := jobstore.Event{
			Kind:        jobstore.EventJobNotificationPending,
			TS:          jm.now(),
			JobID:       rec.JobID,
			TerminalGen: rec.TerminalGen,
			Provenance:  provenance.Clone(rec.Provenance),
		}
		if _, appendEvent := job.RearmTerminalNotification(rec, jm.sessionID); appendEvent {
			if err := jm.appendEvent(pending); err != nil {
				return err
			}
		}
		stable, err := jm.persistStableShellAttention(rec.JobID)
		if err != nil {
			return err
		}
		if stable {
			continue
		}
		if jm.enqueue != nil {
			jm.enqueue(delivery.FromRecord(rec))
		}
	}
	return nil
}

// reminderRunLocked borrows live state only while the caller holds jm.mu.
func (jm *Manager) reminderRunLocked(run *job.Run) job.ReminderRun {
	if run == nil {
		return job.ReminderRun{}
	}
	return job.ReminderRun{
		Record:        run.Rec,
		State:         &run.Reminders,
		SessionID:     jm.sessionID,
		Hold:          jm.goalHold,
		Terminal:      run.Terminal != nil,
		Transitioning: run.IsTransitioningLocked(),
	}
}

// syncGoalHold mirrors the owning session's parked goal hold into the
// reminder timer using a monotonic epoch so concurrent park/unpark transitions
// outside s.mu cannot reorder.
func (jm *Manager) SyncGoalHold(active bool, epoch uint64) {
	if jm == nil || epoch == 0 {
		return
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if now, changed := jm.goalHold.Sync(active, epoch, jm.now); changed {
		jm.reconcileLongRunningTimerLocked(now)
	}
}

// armLongRunningReminder reconciles the owner's silence-reminder timer when a
// shell job becomes a background job (explicit background start or promotion),
// so a job still inside its foreground window holds no timer.
func (jm *Manager) ArmLongRunningReminder() {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	jm.reconcileLongRunningTimerLocked(jm.now())
}

// reconcileLongRunningTimerLocked schedules jm.longRunningTimer for the
// earliest upcoming silence or goal-hold deadline across live shell jobs,
// pulling an existing timer forward if needed and clearing it once no job
// remains eligible. Callers must hold jm.mu.
func (jm *Manager) reconcileLongRunningTimerLocked(now time.Time) {
	if jm.closing {
		jm.stopLongRunningReminderLocked()
		return
	}
	var earliest time.Time
	for _, run := range jm.runs.All() {
		earliest = jm.reminderRunLocked(run).Earliest(earliest)
	}
	if earliest.IsZero() {
		jm.stopLongRunningReminderLocked()
		return
	}
	if jm.longRunningTimer != nil && !earliest.Before(jm.longRunningTimerAt) {
		return
	}
	if jm.longRunningTimer != nil {
		if !jm.longRunningTimer.Stop() {
			// The current timer's callback has already started and is waiting
			// on jm.mu; let it acquire the lock and reconcile from live state.
			return
		}
		jm.longRunningTimer = nil
		jm.longRunningTimerAt = time.Time{}
	}
	delay := max(earliest.Sub(now), 0)
	jm.longRunningTimerAt = earliest
	jm.longRunningTimer = jm.reminderClock.AfterFunc(delay, jm.fireLongRunningReminder)
}

// stopLongRunningReminderLocked ends the silence-reminder timer. The caller
// holds jm.mu.
func (jm *Manager) stopLongRunningReminderLocked() {
	if jm.longRunningTimer != nil {
		jm.longRunningTimer.Stop()
		jm.longRunningTimer = nil
	}
	jm.longRunningTimerAt = time.Time{}
}

// fireLongRunningReminder sends the owner ONE notification listing every shell
// job whose silence deadline has arrived, on the same rail a job completion
// uses, so an idle session is woken and an active turn receives it with its
// next model request. Active jobs that keep producing output are skipped and
// push the timer forward lazily with zero wake-ups.
func (jm *Manager) fireLongRunningReminder() {
	jm.mu.Lock()
	if jm.closing {
		jm.mu.Unlock()
		return
	}
	now := jm.now()
	var due []*jobstore.JobRecord
	var finalJobIDs []string
	var goalHoldJobIDs map[string]bool
	var stillSilent map[string]delivery.SilentReminderSnapshot
	for _, run := range jm.runs.All() {
		decision := jm.reminderRunLocked(run).Fire(now)
		if decision.StillSilent {
			if stillSilent == nil {
				stillSilent = make(map[string]delivery.SilentReminderSnapshot)
			}
			stillSilent[run.Rec.JobID] = delivery.SilentReminderSnapshot{
				Rec:      run.Rec.Clone(),
				Final:    decision.Final,
				GoalHold: decision.GoalHold,
			}
		}
		if !decision.Fired {
			continue
		}
		due = append(due, run.Rec.Clone())
		if decision.GoalHold {
			if goalHoldJobIDs == nil {
				goalHoldJobIDs = make(map[string]bool)
			}
			goalHoldJobIDs[run.Rec.JobID] = true
		}
		if decision.Final {
			finalJobIDs = append(finalJobIDs, run.Rec.JobID)
		}
	}
	jm.stopLongRunningReminderLocked()
	jm.reconcileLongRunningTimerLocked(now)
	jm.mu.Unlock()

	if len(due) == 0 {
		return
	}
	slices.Sort(finalJobIDs)
	n := delivery.LongRunningJobsNotification(due, finalJobIDs, goalHoldJobIDs, now, jobstore.NewWatchSendDeliveryID())
	n.LongRunningReminder.StillSilent = stillSilent
	jm.EnqueueNotifications([]delivery.JobNotification{n})
}

// refreshLongRunningReminder re-validates a queued long_running_jobs reminder
// against live shell state at delivery time (with pendingJobNotifsMu released),
// dropping jobs that exited or (for silence-only reminders) emitted new output
// since the reminder fired.
func (jm *Manager) RefreshLongRunningReminder(n delivery.JobNotification) (delivery.JobNotification, bool) {
	if jm == nil || n.LongRunningReminder == nil {
		return n, true
	}
	jm.mu.Lock()
	now := jm.now()
	var jobs []*jobstore.JobRecord
	var finalJobIDs []string
	var goalHoldJobIDs map[string]bool
	for id, snap := range n.LongRunningReminder.Listed {
		run := jm.runs.Get(id)
		keep, final := jm.reminderRunLocked(run).Revalidate(snap)
		if !keep {
			continue
		}
		if snap.GoalHold {
			if goalHoldJobIDs == nil {
				goalHoldJobIDs = make(map[string]bool)
			}
			goalHoldJobIDs[id] = true
		}
		jobs = append(jobs, run.Rec.Clone())
		if final {
			finalJobIDs = append(finalJobIDs, id)
		}
	}
	jm.mu.Unlock()
	if len(jobs) == 0 {
		return delivery.JobNotification{}, false
	}
	if len(jobs) == len(n.LongRunningReminder.Listed) && len(finalJobIDs) == len(n.FinalSilenceReminderJobs) {
		return n, true
	}
	slices.Sort(finalJobIDs)
	out := delivery.LongRunningJobsNotification(jobs, finalJobIDs, goalHoldJobIDs, now, "")
	out.Provenance = n.Provenance
	return out, true
}

const (
	// shellDefaultTailBytes is the small peek tail shown inline when output
	// exceeds the ride-whole budget, and for running-job snapshots. The full
	// output stays in the OutputStore, reachable via the job transcript_ref.
	shellDefaultTailBytes = 1024
	// shellInlineOutputBytes is the read budget for delegate report output
	// (a bounded final result, not raw logs); shell peeks use shellDefaultTailBytes.
	shellInlineOutputBytes = 64 * 1024
)

var ErrDelayedShellStartForwardFailed = errors.New("delayed shell start forward failed")
var errDelayedShellStartForwardFailed = ErrDelayedShellStartForwardFailed
var ErrDelayedShellStartForwardTerminalFailed = errors.New("delayed shell start forward terminal append failed")
var errDelayedShellStartForwardTerminalFailed = ErrDelayedShellStartForwardTerminalFailed

// BeforeWaitTimeoutDecision invokes the production-nil test hook before a
// foreground wait timeout decision.
func (jm *Manager) BeforeWaitTimeoutDecision(timedOut *atomic.Bool) {
	if jm.shellBeforeWaitTimeoutDecision != nil {
		jm.shellBeforeWaitTimeoutDecision(timedOut)
	}
}

// BeforeBlockTimeoutDecision invokes the production-nil test hook before a
// block timeout decision.
func (jm *Manager) BeforeBlockTimeoutDecision(timedOut *atomic.Bool) {
	if jm.shellBeforeBlockTimeoutDecision != nil {
		jm.shellBeforeBlockTimeoutDecision(timedOut)
	}
}

// MarkRunBackground promotes run to a background job under jm.mu.
func (jm *Manager) MarkRunBackground(run *job.Run) {
	jm.mu.Lock()
	run.Rec.Background = true
	jm.mu.Unlock()
}

// ShellSpec carries the shell fields NewDelayedShell needs without pulling
// agent/internal/shelltool into jobmgr.
type ShellSpec struct {
	Command     string
	Intent      string
	WorkingDir  string
	Background  bool
	Description string
}

// ShellResult carries the outcome of a foreground timeout or failed start
// record without pulling agent/internal/shelltool into jobmgr.
type ShellResult struct {
	JobID               string
	Type                string
	Status              string
	Reason              string
	RunningInBackground bool
	TimedOut            bool
	ExitCode            *int
	Output              string
	Truncated           bool
	TotalBytes          int64
	DroppedBytes        int64
}

func shellStartFailure(text string) ShellResult {
	return ShellResult{
		Type:   string(jobstore.JobShell),
		Status: string(jobstore.StatusFailed),
		Reason: "start_failed",
		Output: text,
	}
}

// ShellNotRecorded settles run, whose start CommitDelayedShell could not record
// for err, and returns the failure result. The command is not kept, but what it did stands.
func (jm *Manager) ShellNotRecorded(run *job.Run, err error) ShellResult {
	if errors.Is(err, errDelayedShellStartForwardTerminalFailed) {
		go jm.ShellFinalization(run.Rec.JobID, jobstore.StatusFailed, "forward_failed", nil).UntilDurable(jm.clock)
	} else if !errors.Is(err, errDelayedShellStartForwardFailed) {
		jm.DiscardDelayedShell(run)
	}
	return shellStartFailure(fmt.Sprintf("The command started, but Evener could not record its job and stopped it: %v\nIt may already have changed something: check before you run it again.", err))
}

func (jm *Manager) FinishForegroundRuntimeTimeout(run *job.Run, wait job.WaitResult) ShellResult {
	status, reason, exitCode := jm.ShellTerminalWithSignal(run, wait.ExitCode, wait.SignalName, true, wait.Err)
	if err := jm.CommitDelayedShell(run); err != nil {
		return jm.ShellNotRecorded(run, err)
	}
	output, total, truncated, _ := job.TailOutput(run.Output, shellDefaultTailBytes)
	dropped := run.Output.RetainedStart()
	finalize := jm.ShellFinalization(run.Rec.JobID, status, reason, exitCode)
	if err := finalize.WithRetry(jm.clock); err != nil {
		go finalize.UntilDurable(jm.clock)
		return ShellResult{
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
	return ShellResult{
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

func (jm *Manager) NewDelayedShell(args ShellSpec) (*job.Run, error) {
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
		return nil, ErrClosing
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

func (jm *Manager) SetShellSignal(run *job.Run, signal func()) {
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
func (jm *Manager) SetShellProcessIdentity(run *job.Run, pid int) {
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

func (jm *Manager) CommitDelayedShell(run *job.Run) error {
	jm.mu.Lock()
	if jm.runs.Get(run.Rec.JobID) != run {
		if jm.closing {
			jm.mu.Unlock()
			return ErrClosing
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
		return ErrClosing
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

func (jm *Manager) DiscardDelayedShell(run *job.Run) {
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

func (jm *Manager) FinalizeShellWhenDone(run *job.Run, process *job.Process) {
	wait := process.Wait()
	status, reason, exitCode := jm.ShellTerminalWithSignal(run, wait.ExitCode, wait.SignalName, process.TimedOut.Load(), wait.Err)
	jm.ShellFinalization(run.Rec.JobID, status, reason, exitCode).UntilDurable(jm.clock)
}

func (jm *Manager) ShellFinalization(jobID string, status jobstore.Status, reason string, exitCode *int) job.Finalization {
	return func() error { return jm.Finalize(jobID, status, reason, exitCode) }
}

func (jm *Manager) KeptSyncFinalization(run *job.Run, status jobstore.Status, reason string, exitCode *int) job.Finalization {
	return func() error { return jm.FinalizeKeptSync(run, status, reason, exitCode) }
}

func (jm *Manager) ShellTerminalWithSignal(run *job.Run, exitCode int, signalName string, timedOut bool, waitErr error) (jobstore.Status, string, *int) {
	code := exitCode
	jm.mu.Lock()
	stopStatus, stopReason := run.StopStatus, run.StopReason
	jm.mu.Unlock()
	status, reason := job.TerminalDecision(stopStatus, stopReason, exitCode, signalName, timedOut, waitErr)
	return status, reason, &code
}
