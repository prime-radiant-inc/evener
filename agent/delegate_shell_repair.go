package agent

import (
	"strings"

	"cmp"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	agentevent "primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/transcript"
)

type stableShellAttentionBootstrapTarget struct {
	delegateID string
	descriptor delegatestore.Descriptor
	storePath  string
}

// repairStableShellAttentionForBootstrap completes terminal shell handoffs
// without constructing the owning delegate Session. Receiver transcript fsync
// precedes the exact source acknowledgement, so a crash can only replay the
// same attention ID.
func repairStableShellAttentionForBootstrap(c *delegateTreeController) error {
	if c == nil {
		return errors.New("stable shell bootstrap controller is nil")
	}
	c.mu.Lock()
	targets := make([]stableShellAttentionBootstrapTarget, 0, len(c.durable))
	for delegateID, aggregate := range c.durable {
		if aggregate == nil || !aggregate.Resumable || aggregate.PendingStopSeq != 0 || aggregate.Phase == delegatestore.PhaseClosed || c.unavailable[delegateID] != nil {
			continue
		}
		targets = append(targets, stableShellAttentionBootstrapTarget{
			delegateID: delegateID,
			descriptor: cloneDelegateStartDescriptor(aggregate.Descriptor),
		})
	}
	c.mu.Unlock()
	slices.SortFunc(targets, func(a, b stableShellAttentionBootstrapTarget) int { return cmp.Compare(a.delegateID, b.delegateID) })
	for _, target := range targets {
		if err := c.handOverShellCompletions(target.delegateID, target.descriptor); err != nil {
			c.noteStorageUnavailable(target.delegateID, err)
		}
	}
	return nil
}

// handOverShellCompletions writes the command completions that the delegate's
// journal still owes it to its transcript. No runtime of the delegate may have
// the two open.
func (c *delegateTreeController) handOverShellCompletions(delegateID string, descriptor delegatestore.Descriptor) error {
	now, open := c.now, c.attentionOpen
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	if open == nil {
		open = transcript.OpenWriterForSession
	}
	return repairStableShellAttentionTarget(stableShellAttentionBootstrapTarget{
		delegateID: delegateID,
		descriptor: descriptor,
		storePath:  filepath.Join(jobsDir(c.stateDir, descriptor.ChildSessionID), "jobs.jsonl"),
	}, c.stateDir, now, open)
}

func repairStableShellAttentionTarget(target stableShellAttentionBootstrapTarget, stateDir string, now func() time.Time, open delegateAttentionWriterOpener) (err error) {
	info, err := os.Stat(target.storePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat stable shell source journal: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("stable shell source journal %s is not a regular file", target.storePath)
	}
	store, err := jobstore.Open(target.storePath)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	owed, err := store.LoadJobsWhere(func(record *jobstore.JobRecord) bool {
		return record.Type == jobstore.JobShell && record.ParentDelegateID == target.delegateID && record.Status.IsTerminal() && record.TerminalGen != "" && record.NotifyState == jobstore.NotifyPending
	})
	if err != nil {
		return err
	}
	jobIDs := slices.Sorted(maps.Keys(owed))
	path, sessionID, err := delegateTranscriptPathFromRef(stateDir, target.descriptor.TranscriptRef)
	if err != nil {
		return err
	}
	if sessionID != target.descriptor.ChildSessionID {
		return fmt.Errorf("stable shell receiver transcript session %q does not match %q", sessionID, target.descriptor.ChildSessionID)
	}
	for _, jobID := range jobIDs {
		record, err := store.LoadJob(jobID)
		if err != nil {
			return err
		}
		if record == nil || record.Type != jobstore.JobShell || record.ParentDelegateID != target.delegateID || !record.Status.IsTerminal() || record.TerminalGen == "" || record.NotifyState != jobstore.NotifyPending {
			continue
		}
		attentionID := stableShellAttentionID(record.JobID, record.TerminalGen)
		content := stableShellAttentionContent(target.storePath, target.descriptor, record)
		if _, err := appendColdDelegateNotificationDurablyWithOpen(path, sessionID, attentionID, content, now(), open); err != nil {
			return err
		}
		if err := store.Append(jobstore.Event{
			Kind:        jobstore.EventJobNotificationDelivered,
			TS:          now(),
			JobID:       record.JobID,
			TerminalGen: record.TerminalGen,
		}); err != nil {
			return err
		}
	}
	return nil
}

func stableShellAttentionContent(storePath string, descriptor delegatestore.Descriptor, record *jobstore.JobRecord) string {
	notification := jobNotificationFromRecord(record)
	// The descriptor persists the child's code-mode settings: a
	// code_mode_only delegate reads through run_code's tools.read_transcript,
	// and the replay must stay byte-identical to the live path's wording or
	// the durable append refuses the conflicting body under the same
	// attention ID and the restore cannot resume.
	reader := transcriptReaderAbsent
	if hasString(descriptor.ToolNameCeiling, "read_transcript") {
		reader = transcriptReaderDirect
		if hasString(descriptor.ToolNameCeiling, "run_code") &&
			strings.EqualFold(strings.TrimSpace(descriptor.Config.ToolMode), ToolModeCodeModeOnly) {
			reader = transcriptReaderNested
		}
	}
	excerpt := stableShellNotificationExcerptWithReadTranscript(storePath, record, reader)
	return formatJobNotificationBlock(notification, excerpt, reader)
}

func stableShellNotificationExcerpt(storePath string, record *jobstore.JobRecord) notificationExcerpt {
	return stableShellNotificationExcerptWithReadTranscript(storePath, record, transcriptReaderAbsent)
}

func stableShellNotificationExcerptWithReadTranscript(storePath string, record *jobstore.JobRecord, reader transcriptReaderMode) notificationExcerpt {
	if record == nil || !record.Status.IsTerminal() {
		return notificationExcerpt{}
	}
	path := record.OutputPath
	if path == "" {
		path = filepath.Join(filepath.Dir(storePath), "jobs", record.JobID+".log")
	}
	if record.Type == jobstore.JobShell {
		parts, err := readJobOutputHeadTail(closedJobOutputEdgeReader(path, record), terminalShellInlineMaxBytes, terminalShellHeadBytes, terminalShellTailBytes)
		if err != nil {
			return notificationExcerpt{}
		}
		n := jobNotificationFromRecord(record)
		return formatShellNotificationExcerpt(parts, notificationTranscriptRef(n), reader)
	}
	excerpt, _, truncated, err := readClosedJobOutput(path, record, terminalExcerptBytes, true)
	if err != nil || excerpt == "" {
		return notificationExcerpt{}
	}
	return formatTruncatedHeadExcerpt(excerpt, truncated)
}

func collectDelegateReconcileEvidence(stateDir string, requirements delegateReconcileRequirements) (delegateReconcileEvidence, error) {
	evidence := delegateReconcileEvidence{
		evidenceVersion: requirements.evidenceVersion,
		stopRequestSeq:  requirements.stopRequestSeq,
		shells:          make(map[string]shellRuntimeLossEvidence),
		attention:       make(map[string][]string),
	}
	ids := make(map[string]struct{}, len(requirements.shellStores)+len(requirements.attentionTranscripts))
	for id := range requirements.shellStores {
		ids[id] = struct{}{}
	}
	for id := range requirements.attentionTranscripts {
		ids[id] = struct{}{}
	}
	ordered := make([]string, 0, len(ids))
	for id := range ids {
		ordered = append(ordered, id)
	}
	slices.Sort(ordered)
	for _, delegateID := range ordered {
		// An unavailable delegate has no readable evidence, and no plan may be
		// made for it. The empty entries keep it from holding back the others.
		if requirements.unavailable[delegateID] {
			evidence.shells[delegateID] = shellRuntimeLossEvidence{}
			if requirements.attentionTranscripts[delegateID] != "" {
				evidence.attention[delegateID] = nil
			}
			continue
		}
		// The source shell ledger is always read before its receiver transcript.
		// A durable source acknowledgement follows receiver fsync, so this order
		// cannot observe a handoff as absent from both ledgers.
		if storePath := requirements.shellStores[delegateID]; storePath != "" {
			shells, err := requirements.shellEvidence.read(storePath)
			if err != nil {
				return delegateReconcileEvidence{}, delegateStorageFailure(delegateID, err)
			}
			evidence.shells[delegateID] = shells
		}
		if ref := requirements.attentionTranscripts[delegateID]; ref != "" {
			path, expectedSessionID, err := delegateTranscriptPathFromRef(stateDir, ref)
			if err != nil {
				return delegateReconcileEvidence{}, err
			}
			pending, err := readPendingDelegateAttention(path, expectedSessionID)
			if err != nil {
				return delegateReconcileEvidence{}, delegateStorageFailure(delegateID, err)
			}
			evidence.attention[delegateID] = pending
		}
	}
	return evidence, nil
}

func collectShellRuntimeLossEvidence(path string) (shellRuntimeLossEvidence, error) {
	events, err := jobstore.ReadEvents(path)
	if err != nil {
		return shellRuntimeLossEvidence{}, err
	}
	records := jobstore.Fold(events)
	watches := jobstore.FoldWatches(events)
	ids := make([]string, 0, len(records))
	for jobID := range records {
		ids = append(ids, jobID)
	}
	slices.Sort(ids)
	evidence := shellRuntimeLossEvidence{runningOwners: make(map[string]string)}
	for _, jobID := range ids {
		record := records[jobID]
		if record == nil || record.Type != jobstore.JobShell {
			continue
		}
		if record.Status == jobstore.StatusRunning {
			evidence.runningJobIDs = append(evidence.runningJobIDs, jobID)
			evidence.runningOwners[jobID] = record.OwnerSessionID
		}
		if record.Status.IsTerminal() && record.NotifyState == jobstore.NotifyPending && record.TerminalGen != "" {
			evidence.pendingNotification = append(evidence.pendingNotification, shellNotificationIdentity{
				jobID:              jobID,
				terminalGeneration: record.TerminalGen,
			})
		}
		if record.Status.IsTerminal() && record.TerminalGen != "" && hasActiveSendWatchFor(watches, jobID) {
			evidence.terminalWatchJobIDs = append(evidence.terminalWatchJobIDs, jobID)
		}
		// A terminal job whose live finish path armed a completion notification
		// but still reads not_armed is the finish-only prefix: the notification
		// record was lost with the torn batch.
		if shellTerminalNeedsNotification(record) && record.NotifyState == jobstore.NotifyNotArmed {
			evidence.unnotifiedTerminal = append(evidence.unnotifiedTerminal, shellNotificationIdentity{
				jobID:              jobID,
				terminalGeneration: record.TerminalGen,
			})
		}
	}
	return evidence, nil
}

// shellTerminalNeedsNotification reports whether a terminal shell record still
// at not_armed has an unsettled completion. Any durable foreground shell record
// exists only because its output could not ride inline; the live path settles
// its notification only after the tool reply is durable
// (consumePersistedTerminalJobNotifications). A background shell always owes a
// notification. The existing restore contract, rearmTerminalNotificationDecision,
// re-arms every owned terminal not_armed record for the same reason: a record
// still at not_armed has no durable evidence that the caller learned the
// outcome, and a repeated notification is preferred to a lost one.
func shellTerminalNeedsNotification(record *jobstore.JobRecord) bool {
	if record == nil || !record.Status.IsTerminal() || record.TerminalGen == "" {
		return false
	}
	return true
}

// hasActiveSendWatchFor reports whether a send watch that can still be cleared
// targets jobID. A no-send callback watch is left for the child's restore,
// which is the only path that can cancel it and tell its receiver; clearing it
// here would drop that notice. A watch with no generation cannot produce a
// clear event, so counting it would create a repair plan with nothing to write.
func hasActiveSendWatchFor(watches map[string]*jobstore.WatchRecord, jobID string) bool {
	for _, watch := range watches {
		if watch != nil && watch.Active && watch.SendTo != "" && watch.Generation != "" &&
			watch.VisibleSessionID != "" && watch.Target == jobID {
			return true
		}
	}
	return false
}

// jobIDs is every job the plan names.
func (plan delegateShellRepairPlan) jobIDs() map[string]bool {
	ids := make(map[string]bool)
	for _, jobID := range slices.Concat(plan.runningJobIDs, plan.terminalWatchJobIDs) {
		ids[jobID] = true
	}
	for _, identity := range slices.Concat(plan.pendingNotification, plan.unnotifiedTerminal) {
		ids[identity.jobID] = true
	}
	return ids
}

func executeDelegateShellRepair(plan delegateShellRepairPlan, now time.Time) error {
	if plan.storePath == "" {
		return errors.New("delegate shell repair store path is empty")
	}
	info, err := os.Stat(plan.storePath)
	if err != nil {
		return fmt.Errorf("stat delegate shell repair store: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("delegate shell repair store %s is not a regular file", plan.storePath)
	}
	// The journal's helper can have it open, and records of its own to add.
	return jobstore.WithStore(plan.storePath, func(store *jobstore.Store) error {
		return repairDelegateShells(store, plan, now)
	})
}

func repairDelegateShells(store *jobstore.Store, plan delegateShellRepairPlan, now time.Time) error {
	planned := plan.jobIDs()
	records, err := store.LoadJobsWhere(func(rec *jobstore.JobRecord) bool { return planned[rec.JobID] })
	if err != nil {
		return err
	}
	watches, err := store.LoadWatches()
	if err != nil {
		return err
	}
	var sends []jobstore.Event
	if len(watches) > 0 {
		sends, err = store.LoadEventsWhere(func(event *jobstore.Event) bool { return event.WatchSend != nil })
		if err != nil {
			return err
		}
	}
	// Any frame this generation ever persisted means the watch already spoke,
	// including a first output-match frame still pending after the crash. The
	// terminal loop below must not synthesize an end notice for such a
	// generation: the notice shares the frame's key and first UpdateSeq, so
	// FoldWatchSends would replace the matched output with a claim that the
	// condition never matched.
	spoke := watchGenerationsThatSpoke(sends)

	runningIDs := append([]string(nil), plan.runningJobIDs...)
	slices.Sort(runningIDs)
	copies := make(map[string]*jobstore.JobRecord)
	for _, jobID := range runningIDs {
		if record := records[jobID]; record != nil && record.ParentDelegateID != plan.delegateID {
			copies[jobID] = record
		}
	}
	ownerEnds, err := endsRecordedByOwners(filepath.Dir(plan.storePath), copies, plan.closedOwners, now)
	if err != nil {
		return err
	}
	events := make([]jobstore.Event, 0, len(runningIDs)*3+len(plan.pendingNotification))
	clearedJobs := make(map[string]struct{})
	seenRunning := make(map[string]struct{})
	for _, jobID := range runningIDs {
		if _, seen := seenRunning[jobID]; seen {
			continue
		}
		seenRunning[jobID] = struct{}{}
		record := records[jobID]
		if record == nil || record.Type != jobstore.JobShell || record.Status != jobstore.StatusRunning {
			continue
		}
		// The delegate runtime that owned this job is gone, so a background shell
		// job's process group survived it, adopted by init: reap the group before
		// recording the job stopped, or it outlives its session (#4843). The reap
		// re-verifies the group's start time, so a recycled pgid stays safe.
		reapBackgroundProcessGroup(record)
		finished := jobstore.Reconcile(map[string]*jobstore.JobRecord{jobID: record}, nil, now)
		if len(finished) != 1 {
			continue
		}
		finish := finished[0]
		finish.Provenance = provenance.Clone(record.Provenance)
		outputPath := record.OutputPath
		if outputPath == "" {
			outputPath = filepath.Join(filepath.Dir(plan.storePath), "jobs", jobID+".log")
		}
		// Commit recovered output before recording its count, for the same reason
		// the live reconciliation path does: a count this log cannot back is
		// rejected forever once a later power loss drops the unflushed bytes.
		if end, recorded := ownerEnds[jobID]; recorded {
			finish = end
		} else if total, commitErr := jobstore.CommitOutput(outputPath); commitErr == nil {
			finish.OutputBytes = total
		} else if !errors.Is(commitErr, os.ErrNotExist) {
			return commitErr
		}
		events = append(events, finish)
		if plan.ownerRests {
			continue
		}
		notificationKind := jobstore.EventJobNotificationPending
		if plan.suppressOwnerNotify {
			notificationKind = jobstore.EventJobNotificationConsumed
		}
		events = append(events, jobstore.Event{
			Kind:        notificationKind,
			TS:          now,
			JobID:       jobID,
			TerminalGen: finish.TerminalGen,
			Provenance:  provenance.Clone(record.Provenance),
		})
		clearedJobs[jobID] = struct{}{}
	}

	pending := append([]shellNotificationIdentity(nil), plan.pendingNotification...)
	slices.SortFunc(pending, func(a, b shellNotificationIdentity) int {
		if c := cmp.Compare(a.jobID, b.jobID); c != 0 {
			return c
		}
		return cmp.Compare(a.terminalGeneration, b.terminalGeneration)
	})
	seenPending := make(map[shellNotificationIdentity]struct{})
	for _, identity := range pending {
		if _, seen := seenPending[identity]; seen {
			continue
		}
		seenPending[identity] = struct{}{}
		record := records[identity.jobID]
		if record == nil || record.Type != jobstore.JobShell || record.TerminalGen != identity.terminalGeneration || record.NotifyState != jobstore.NotifyPending {
			continue
		}
		if plan.suppressOwnerNotify {
			events = append(events, jobstore.Event{
				Kind:        jobstore.EventJobNotificationConsumed,
				TS:          now,
				JobID:       identity.jobID,
				TerminalGen: identity.terminalGeneration,
			})
			// Do not clear this job's watches here. Send watches were cleared
			// with their durable end notice by the terminalWatchJobIDs loop
			// above. A no-send callback watch must stay active: the child's
			// restore is the only path that can cancel it and route its
			// receiver's cancellation notice.
		}
	}
	for _, jobID := range plan.terminalWatchJobIDs {
		record := records[jobID]
		if record == nil || record.Type != jobstore.JobShell || !record.Status.IsTerminal() || record.TerminalGen == "" {
			continue
		}
		// The terminal event is already durable, so its send watches must be
		// cleared. A generation that never emitted a frame also gets the end
		// notice the child's restore would have sent.
		events = append(events, watchEndNoticeEvents(watches, record, spoke, now)...)
	}
	for _, identity := range plan.unnotifiedTerminal {
		record := records[identity.jobID]
		if record == nil || record.Type != jobstore.JobShell || !record.Status.IsTerminal() || record.TerminalGen != identity.terminalGeneration || record.NotifyState != jobstore.NotifyNotArmed {
			continue
		}
		kind := jobstore.EventJobNotificationPending
		if plan.suppressOwnerNotify {
			kind = jobstore.EventJobNotificationConsumed
		}
		events = append(events, jobstore.Event{
			Kind:        kind,
			TS:          now,
			JobID:       identity.jobID,
			TerminalGen: identity.terminalGeneration,
		})
	}
	clearedIDs := make([]string, 0, len(clearedJobs))
	for jobID := range clearedJobs {
		clearedIDs = append(clearedIDs, jobID)
	}
	slices.Sort(clearedIDs)
	for _, jobID := range clearedIDs {
		events = append(events, recoveredTerminalSendWatchClearEvents(watches, jobID, now)...)
	}
	return store.AppendBatch(events)
}

// recoveredTerminalSendWatchClearEvents clears the send watches for a job the
// cold repair just made terminal. A no-send callback watch is left active for
// the child's restore, which is the only path that can cancel it and route its
// receiver's cancellation notice; clearing it here would drop that notice
// permanently (#5834 review).
func recoveredTerminalSendWatchClearEvents(watches map[string]*jobstore.WatchRecord, jobID string, ts time.Time) []jobstore.Event {
	return watchClearEventsForRecords(watches, ts, "auto_removed_terminal", func(watch *jobstore.WatchRecord) bool {
		return watch.Target == jobID && watch.SendTo != ""
	})
}

// watchEndNoticeEvents builds the clear for every active send watch targeting a
// terminal job and, for a generation that never emitted a frame, the durable
// end-notice frame. It mirrors the live terminal teardown and the restart-side
// noticeUnrestoredWatchEnds: a generation that already spoke keeps its pending
// frame, and a generation that never did gets one frame saying the condition
// can no longer match. Every routable watch is cleared either way. A watch that
// cannot be routed is left active for the child's restore path.
func watchEndNoticeEvents(watches map[string]*jobstore.WatchRecord, record *jobstore.JobRecord, spoke map[watchFrameOrigin]bool, now time.Time) []jobstore.Event {
	var watchIDs []string
	for watchID, watch := range watches {
		if watch == nil || !watch.Active || watch.SendTo == "" || watch.Generation == "" ||
			watch.VisibleSessionID == "" || watch.Target != record.JobID {
			continue
		}
		watchIDs = append(watchIDs, watchID)
	}
	slices.Sort(watchIDs)
	var events []jobstore.Event
	for _, watchID := range watchIDs {
		watch := watches[watchID]
		resolved, err := resolveWatchSendTarget(watch.SendTo, record.JobID)
		if err != nil {
			continue
		}
		if !spoke[watchFrameOrigin{watchID: watch.WatchID, generation: watch.Generation}] {
			cfg := &watchConfig{
				watchID:            watch.WatchID,
				sourcePublic:       watchPublicSource(watch.Source, watch.Target),
				receiverSessionID:  watch.ReceiverSessionID,
				receiverDelegateID: watch.ReceiverDelegateID,
				target:             watch.Target,
				send:               &watchSendArgs{To: watch.SendTo},
				generation:         watch.Generation,
				pending:            make(map[jobstore.WatchSendKey]*jobstore.WatchSendState),
				sourceDelegateID:   watch.SourceDelegateID,
				sourceGeneration:   watch.SourceDelegateGeneration,
				stableReceiver:     watch.StableReceiver,
			}
			manager := &jobManager{sessionID: watch.VisibleSessionID}
			root := agentevent.SessionEvent{SessionID: watch.VisibleSessionID, Provenance: provenance.Clone(record.Provenance)}
			trigger := watchEndedUnfiredMessage(watch.Target, record.Status, record.Reason, record.OutputBytes)
			delivery := manager.watchSendSnapshot(cfg, watch.Target, trigger, root)
			delivery.allowAfterTerminalExpiry = true
			delivery.endNotice = true
			delivery = manager.snapshotWatchSendFrame(delivery)
			state := manager.watchSendState(delivery, resolved)
			state.CreatedAt, state.UpdatedAt = now, now
			events = append(events, jobstore.Event{Kind: jobstore.EventWatchSendPending, TS: now, WatchSend: &state})
		}
		events = append(events, watchClearEventsForRecords(watches, now, "auto_removed_terminal", func(candidate *jobstore.WatchRecord) bool {
			return candidate == watch
		})...)
	}
	return events
}
