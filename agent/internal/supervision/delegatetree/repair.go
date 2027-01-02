package delegatetree

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	agentevent "primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/filecheck"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/supervision/job"
	watchpkg "primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/provenance"
)

// ShellNotificationIdentity names one shell job completion generation.
type ShellNotificationIdentity struct {
	JobID              string
	TerminalGeneration string
}

// ShellRuntimeLossEvidence holds the shell-journal facts gathered before
// applying cold runtime-loss repair for one delegate.
type ShellRuntimeLossEvidence struct {
	RunningJobIDs       []string
	PendingNotification []ShellNotificationIdentity
	TerminalWatchJobIDs []string
	UnnotifiedTerminal  []ShellNotificationIdentity
	WatchFree           bool
}

// ShellRepairPlan specifies the exact shell journal repairs to execute for a
// single delegate's job store.
type ShellRepairPlan struct {
	DelegateID          string
	StorePath           string
	RunningJobIDs       []string
	PendingNotification []ShellNotificationIdentity
	TerminalWatchJobIDs []string
	UnnotifiedTerminal  []ShellNotificationIdentity
	SuppressOwnerNotify bool
	OwnerRests          bool
}

// JobIDs returns every job ID referenced by plan.
func (plan ShellRepairPlan) JobIDs() map[string]bool {
	ids := make(map[string]bool)
	for _, jobID := range slices.Concat(plan.RunningJobIDs, plan.TerminalWatchJobIDs) {
		ids[jobID] = true
	}
	for _, identity := range slices.Concat(plan.PendingNotification, plan.UnnotifiedTerminal) {
		ids[identity.JobID] = true
	}
	return ids
}

// ShellAttentionBootstrapTarget names one delegate whose terminal shell
// notifications must be repaired during bootstrap without constructing a
// Session.
type ShellAttentionBootstrapTarget struct {
	DelegateID string
	Descriptor delegatestore.Descriptor
	StorePath  string
}

// ReconcileRequirements describes the shell stores and attention transcripts
// that CollectReconcileEvidence must inspect.
type ReconcileRequirements struct {
	EvidenceVersion      uint64
	StopRequestSeq       uint64
	ShellStores          map[string]string
	AttentionTranscripts map[string]string
	ShellEvidence        *ShellEvidenceMemo
}

// ReconcileEvidence carries the facts collected by CollectReconcileEvidence.
type ReconcileEvidence struct {
	EvidenceVersion uint64
	StopRequestSeq  uint64
	Shells          map[string]ShellRuntimeLossEvidence
	Attention       map[string][]string
}

// ShellEvidenceMemo keeps the runtime-loss evidence last read from each shell
// journal. An entry stands for one exact file; failed reads are never kept.
// The zero value is ready to use, and returned evidence is shared read-only.
type ShellEvidenceMemo struct {
	mu      sync.Mutex
	entries map[string]shellEvidenceEntry
}

type shellEvidenceEntry struct {
	journal  os.FileInfo
	evidence ShellRuntimeLossEvidence
}

// Cached returns evidence only for the same unchanged journal.
func (m *ShellEvidenceMemo) Cached(path string, journal os.FileInfo) (ShellRuntimeLossEvidence, bool) {
	m.mu.Lock()
	entry, known := m.entries[path]
	m.mu.Unlock()
	return entry.evidence, known && filecheck.SameJournalContent(entry.journal, journal)
}

// Read returns path's evidence, decoding the journal only when it is not the
// file the kept evidence came from.
func (m *ShellEvidenceMemo) Read(path string) (ShellRuntimeLossEvidence, error) {
	journal, statErr := os.Stat(path)
	if statErr == nil {
		if evidence, ok := m.Cached(path, journal); ok {
			return evidence, nil
		}
	}
	evidence, err := CollectShellRuntimeLossEvidence(path)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil || statErr != nil {
		delete(m.entries, path)
		return evidence, err
	}
	if m.entries == nil {
		m.entries = make(map[string]shellEvidenceEntry)
	}
	m.entries[path] = shellEvidenceEntry{journal: journal, evidence: evidence}
	return evidence, nil
}

// RepairStableShellAttentionTarget completes terminal shell handoffs for one
// delegate without constructing its owning Session. Receiver transcript fsync
// precedes source acknowledgement, so a crash can only replay the same
// attention ID.
func RepairStableShellAttentionTarget(target ShellAttentionBootstrapTarget, stateDir string, now func() time.Time, open delivery.AttentionWriterOpener) (err error) {
	store, err := jobstore.Open(target.StorePath)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	owed, err := store.LoadJobsWhere(func(record *jobstore.JobRecord) bool {
		return record.Type == jobstore.JobShell && record.ParentDelegateID == target.DelegateID && record.Status.IsTerminal() && record.TerminalGen != "" && record.NotifyState == jobstore.NotifyPending
	})
	if err != nil {
		return err
	}
	jobIDs := slices.Sorted(maps.Keys(owed))
	path, sessionID, err := delivery.DelegateTranscriptPathFromRef(stateDir, target.Descriptor.TranscriptRef)
	if err != nil {
		return err
	}
	if sessionID != target.Descriptor.ChildSessionID {
		return fmt.Errorf("stable shell receiver transcript session %q does not match %q", sessionID, target.Descriptor.ChildSessionID)
	}
	for _, jobID := range jobIDs {
		record, err := store.LoadJob(jobID)
		if err != nil {
			return err
		}
		if record == nil || record.Type != jobstore.JobShell || record.ParentDelegateID != target.DelegateID || !record.Status.IsTerminal() || record.TerminalGen == "" || record.NotifyState != jobstore.NotifyPending {
			continue
		}
		attentionID := job.ShellAttentionID(record.JobID, record.TerminalGen)
		content := StableShellAttentionContent(target.StorePath, target.Descriptor, record)
		if _, err := delivery.AppendColdNotification(path, sessionID, attentionID, content, now(), open); err != nil {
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

// StableShellAttentionContent renders the byte-identical replay notification
// block for a terminal shell job owned by a stable delegate.
func StableShellAttentionContent(storePath string, descriptor delegatestore.Descriptor, record *jobstore.JobRecord) string {
	notification := delivery.FromRecord(record)
	reader := delivery.TranscriptReaderAbsent
	if slices.Contains(descriptor.ToolNameCeiling, "read_transcript") {
		reader = delivery.TranscriptReaderDirect
		if slices.Contains(descriptor.ToolNameCeiling, "run_code") &&
			strings.EqualFold(strings.TrimSpace(descriptor.Config.ToolMode), toolcatalog.ModeCodeModeOnly) {
			reader = delivery.TranscriptReaderNested
		}
	}
	excerpt := StableShellNotificationExcerpt(storePath, record, reader)
	return delivery.FormatJobNotificationBlock(notification, excerpt, reader)
}

// StableShellNotificationExcerpt reads the bounded terminal excerpt for a
// delegate-owned shell job notification.
func StableShellNotificationExcerpt(storePath string, record *jobstore.JobRecord, reader delivery.TranscriptReaderMode) delivery.NotificationExcerpt {
	if record == nil || !record.Status.IsTerminal() {
		return delivery.NotificationExcerpt{}
	}
	path := record.OutputPath
	if path == "" {
		path = filepath.Join(filepath.Dir(storePath), "jobs", record.JobID+".log")
	}
	if record.Type == jobstore.JobShell {
		parts, err := jobview.ReadClosedExcerpt(path, record, delivery.TerminalShellInlineMaxBytes, delivery.TerminalShellHeadBytes, delivery.TerminalShellTailBytes)
		if err != nil {
			return delivery.NotificationExcerpt{}
		}
		n := delivery.FromRecord(record)
		return delivery.FormatShellNotificationExcerpt(parts, delivery.NotificationTranscriptRef(n), reader)
	}
	excerpt, err := jobview.ReadClosedOutput(path, record, delivery.TerminalExcerptBytes, true)
	if err != nil || len(excerpt.Content) == 0 {
		return delivery.NotificationExcerpt{}
	}
	return delivery.FormatTruncatedHeadExcerpt(string(excerpt.Content), excerpt.Truncated)
}

// RepairStableShellAttentionForTargets runs bootstrap repair over sorted
// delegate targets whose shell store exists as a regular file.
func RepairStableShellAttentionForTargets(targets []ShellAttentionBootstrapTarget, stateDir string, now func() time.Time, open delivery.AttentionWriterOpener) error {
	slices.SortFunc(targets, func(a, b ShellAttentionBootstrapTarget) int { return cmp.Compare(a.DelegateID, b.DelegateID) })
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	for _, target := range targets {
		info, err := os.Stat(target.StorePath)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("stat stable shell source journal: %w", err)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("stable shell source journal %s is not a regular file", target.StorePath)
		}
		if err := RepairStableShellAttentionTarget(target, stateDir, now, open); err != nil {
			return err
		}
	}
	return nil
}

// CollectReconcileEvidence reads shell stores before receiver transcripts for
// each delegate in sorted order.
func CollectReconcileEvidence(stateDir string, requirements ReconcileRequirements, reader attentionfold.Reader) (ReconcileEvidence, error) {
	evidence := ReconcileEvidence{
		EvidenceVersion: requirements.EvidenceVersion,
		StopRequestSeq:  requirements.StopRequestSeq,
		Shells:          make(map[string]ShellRuntimeLossEvidence),
		Attention:       make(map[string][]string),
	}
	ids := make(map[string]struct{}, len(requirements.ShellStores)+len(requirements.AttentionTranscripts))
	for id := range requirements.ShellStores {
		ids[id] = struct{}{}
	}
	for id := range requirements.AttentionTranscripts {
		ids[id] = struct{}{}
	}
	ordered := make([]string, 0, len(ids))
	for id := range ids {
		ordered = append(ordered, id)
	}
	slices.Sort(ordered)
	for _, delegateID := range ordered {
		// The source shell ledger is always read before its receiver transcript.
		// A durable source acknowledgement follows receiver fsync, so this order
		// cannot observe a handoff as absent from both ledgers.
		if storePath := requirements.ShellStores[delegateID]; storePath != "" {
			shells, err := requirements.ShellEvidence.Read(storePath)
			if err != nil {
				return ReconcileEvidence{}, err
			}
			evidence.Shells[delegateID] = shells
		}
		if ref := requirements.AttentionTranscripts[delegateID]; ref != "" {
			path, expectedSessionID, err := delivery.DelegateTranscriptPathFromRef(stateDir, ref)
			if err != nil {
				return ReconcileEvidence{}, err
			}
			pending, err := reader.Pending(path, expectedSessionID)
			if err != nil {
				return ReconcileEvidence{}, err
			}
			evidence.Attention[delegateID] = pending
		}
	}
	return evidence, nil
}

// CollectShellRuntimeLossEvidence folds a single jobs.jsonl into the
// runtime-loss evidence needed for cold delegate repair.
func CollectShellRuntimeLossEvidence(path string) (ShellRuntimeLossEvidence, error) {
	events, diagnostics, err := jobstore.ReadEventsWhere(path, nil)
	if err != nil {
		return ShellRuntimeLossEvidence{}, err
	}
	records := jobstore.Fold(events)
	watches := jobstore.FoldWatches(events)
	ids := make([]string, 0, len(records))
	for jobID := range records {
		ids = append(ids, jobID)
	}
	slices.Sort(ids)
	// A detached send can outlive its registration. A torn tail still needs
	// the writer's repair even if the readable prefix holds no watches.
	evidence := ShellRuntimeLossEvidence{WatchFree: !diagnostics.TornTail}
	for i := range events {
		if events[i].Watch != nil || events[i].WatchSend != nil {
			evidence.WatchFree = false
			break
		}
	}
	for _, jobID := range ids {
		record := records[jobID]
		if record == nil || record.Type != jobstore.JobShell {
			continue
		}
		if record.Status == jobstore.StatusRunning {
			evidence.RunningJobIDs = append(evidence.RunningJobIDs, jobID)
		}
		if record.Status.IsTerminal() && record.NotifyState == jobstore.NotifyPending && record.TerminalGen != "" {
			evidence.PendingNotification = append(evidence.PendingNotification, ShellNotificationIdentity{
				JobID:              jobID,
				TerminalGeneration: record.TerminalGen,
			})
		}
		if record.Status.IsTerminal() && record.TerminalGen != "" && hasActiveSendWatchFor(watches, jobID) {
			evidence.TerminalWatchJobIDs = append(evidence.TerminalWatchJobIDs, jobID)
		}
		if record.Status.IsTerminal() && record.TerminalGen != "" && record.NotifyState == jobstore.NotifyNotArmed {
			evidence.UnnotifiedTerminal = append(evidence.UnnotifiedTerminal, ShellNotificationIdentity{
				JobID:              jobID,
				TerminalGeneration: record.TerminalGen,
			})
		}
	}
	return evidence, nil
}

func hasActiveSendWatchFor(watches map[string]*jobstore.WatchRecord, jobID string) bool {
	for _, watch := range watches {
		if watch != nil && watch.Active && watch.SendTo != "" && watch.Generation != "" &&
			watch.VisibleSessionID != "" && watch.Target == jobID {
			return true
		}
	}
	return false
}

// ExecuteShellRepair opens plan.StorePath and runs RepairShells.
func ExecuteShellRepair(plan ShellRepairPlan, now time.Time) error {
	if plan.StorePath == "" {
		return errors.New("delegate shell repair store path is empty")
	}
	info, err := os.Stat(plan.StorePath)
	if err != nil {
		return fmt.Errorf("stat delegate shell repair store: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("delegate shell repair store %s is not a regular file", plan.StorePath)
	}
	return jobstore.WithStore(plan.StorePath, func(store *jobstore.Store) error {
		return RepairShells(store, plan, now)
	})
}

// RepairShells appends the recovery events planned for one delegate's shell
// store.
func RepairShells(store *jobstore.Store, plan ShellRepairPlan, now time.Time) error {
	planned := plan.JobIDs()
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
	spoke := watchpkg.GenerationsThatSpoke(sends)

	runningIDs := append([]string(nil), plan.RunningJobIDs...)
	slices.Sort(runningIDs)
	copies := make(map[string]*jobstore.JobRecord)
	for _, jobID := range runningIDs {
		if record := records[jobID]; record != nil && record.ParentDelegateID != plan.DelegateID {
			copies[jobID] = record
		}
	}
	ownerEnds, err := job.EndsRecordedByOwners(filepath.Dir(plan.StorePath), copies, now)
	if err != nil {
		return err
	}
	events := make([]jobstore.Event, 0, len(runningIDs)*3+len(plan.PendingNotification))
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
		job.ReapBackgroundProcessGroup(record)
		finished := jobstore.Reconcile(map[string]*jobstore.JobRecord{jobID: record}, nil, now)
		if len(finished) != 1 {
			continue
		}
		finish := finished[0]
		finish.Provenance = provenance.Clone(record.Provenance)
		outputPath := record.OutputPath
		if outputPath == "" {
			outputPath = filepath.Join(filepath.Dir(plan.StorePath), "jobs", jobID+".log")
		}
		if end, recorded := ownerEnds[jobID]; recorded {
			finish = end
		} else if total, commitErr := jobstore.CommitOutput(outputPath); commitErr == nil {
			finish.OutputBytes = total
		} else if !errors.Is(commitErr, os.ErrNotExist) {
			return commitErr
		}
		events = append(events, finish)
		if plan.OwnerRests {
			continue
		}
		notificationKind := jobstore.EventJobNotificationPending
		if plan.SuppressOwnerNotify {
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

	pending := append([]ShellNotificationIdentity(nil), plan.PendingNotification...)
	slices.SortFunc(pending, func(a, b ShellNotificationIdentity) int {
		if c := cmp.Compare(a.JobID, b.JobID); c != 0 {
			return c
		}
		return cmp.Compare(a.TerminalGeneration, b.TerminalGeneration)
	})
	seenPending := make(map[ShellNotificationIdentity]struct{})
	for _, identity := range pending {
		if _, seen := seenPending[identity]; seen {
			continue
		}
		seenPending[identity] = struct{}{}
		record := records[identity.JobID]
		if record == nil || record.Type != jobstore.JobShell || record.TerminalGen != identity.TerminalGeneration || record.NotifyState != jobstore.NotifyPending {
			continue
		}
		if plan.SuppressOwnerNotify {
			events = append(events, jobstore.Event{
				Kind:        jobstore.EventJobNotificationConsumed,
				TS:          now,
				JobID:       identity.JobID,
				TerminalGen: identity.TerminalGeneration,
			})
		}
	}
	for _, jobID := range plan.TerminalWatchJobIDs {
		record := records[jobID]
		if record == nil || record.Type != jobstore.JobShell || !record.Status.IsTerminal() || record.TerminalGen == "" {
			continue
		}
		events = append(events, WatchEndNoticeEvents(watches, record, spoke, now)...)
	}
	for _, identity := range plan.UnnotifiedTerminal {
		record := records[identity.JobID]
		if record == nil || record.Type != jobstore.JobShell || !record.Status.IsTerminal() || record.TerminalGen != identity.TerminalGeneration || record.NotifyState != jobstore.NotifyNotArmed {
			continue
		}
		kind := jobstore.EventJobNotificationPending
		if plan.SuppressOwnerNotify {
			kind = jobstore.EventJobNotificationConsumed
		}
		events = append(events, jobstore.Event{
			Kind:        kind,
			TS:          now,
			JobID:       identity.JobID,
			TerminalGen: identity.TerminalGeneration,
		})
	}
	clearedIDs := make([]string, 0, len(clearedJobs))
	for jobID := range clearedJobs {
		clearedIDs = append(clearedIDs, jobID)
	}
	slices.Sort(clearedIDs)
	for _, jobID := range clearedIDs {
		events = append(events, RecoveredTerminalSendWatchClearEvents(watches, jobID, now)...)
	}
	return store.AppendBatch(events)
}

// RecoveredTerminalSendWatchClearEvents clears the send watches for a job the
// cold repair just made terminal. No-send callback watches remain active for
// the child's restore.
func RecoveredTerminalSendWatchClearEvents(watches map[string]*jobstore.WatchRecord, jobID string, ts time.Time) []jobstore.Event {
	return watchpkg.ClearEventsForRecords(watches, ts, "auto_removed_terminal", func(watch *jobstore.WatchRecord) bool {
		return watch.Target == jobID && watch.SendTo != ""
	})
}

// WatchEndNoticeEvents builds the clear for every active send watch targeting
// a terminal job and, for a generation that never emitted a frame, the durable
// end-notice frame.
func WatchEndNoticeEvents(watches map[string]*jobstore.WatchRecord, record *jobstore.JobRecord, spoke map[watchpkg.FrameOrigin]bool, now time.Time) []jobstore.Event {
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
		resolved, err := watchpkg.ResolveSendTarget(watch.SendTo, record.JobID)
		if err != nil {
			continue
		}
		if !spoke[watchpkg.FrameOrigin{WatchID: watch.WatchID, Generation: watch.Generation}] {
			trigger := fmt.Sprintf(
				"watch ended: %s is terminal (status=%s reason=%s output_bytes=%d); condition never matched",
				watch.Target, record.Status, record.Reason, record.OutputBytes,
			)
			deliveryID := jobstore.NewWatchSendDeliveryID()
			ev := agentevent.SessionEvent{SessionID: watch.VisibleSessionID}
			state := jobstore.WatchSendState{
				Key: jobstore.WatchSendKey{
					VisibleSessionID:        watch.VisibleSessionID,
					WatchID:                 watch.WatchID,
					WatchTarget:             watch.Target,
					ResolvedWatchedIdentity: watch.Target,
					ResolvedSendTo:          resolved,
					WatchGeneration:         watch.Generation,
				},
				DeliveryID:               deliveryID,
				UpdateSeq:                1,
				TriggerIdentity:          watch.Target,
				TriggerReason:            trigger,
				Frame:                    watchpkg.Frame(watch.WatchID, "", watch.Target, trigger, deliveryID, ev, record.Provenance, nil),
				Provenance:               provenance.WithWatch(record.Provenance, watch.WatchID, watch.Generation, deliveryID, watch.VisibleSessionID, watch.Target),
				ReceiverSessionID:        watch.ReceiverSessionID,
				ReceiverDelegateID:       watch.ReceiverDelegateID,
				SourceDelegateID:         watch.SourceDelegateID,
				SourceDelegateGeneration: watch.SourceDelegateGeneration,
				StableReceiver:           watch.StableReceiver,
				EndNotice:                true,
			}
			events = append(events, jobstore.Event{Kind: jobstore.EventWatchSendPending, TS: now, WatchSend: &state})
		}
		events = append(events, watchpkg.ClearEventsForRecords(watches, now, "auto_removed_terminal", func(candidate *jobstore.WatchRecord) bool {
			return candidate == watch
		})...)
	}
	return events
}

// FilterRepairableShellEvidence drops jobs owned by committed live shell work.
// Callers hold the owning controller's mutex when gathering liveJobIDs.
func FilterRepairableShellEvidence(evidence ShellRuntimeLossEvidence, liveJobIDs map[string]struct{}) ShellRuntimeLossEvidence {
	if len(liveJobIDs) == 0 {
		return evidence
	}
	filtered := ShellRuntimeLossEvidence{}
	for _, jobID := range evidence.RunningJobIDs {
		if _, live := liveJobIDs[jobID]; !live {
			filtered.RunningJobIDs = append(filtered.RunningJobIDs, jobID)
		}
	}
	for _, notification := range evidence.PendingNotification {
		if _, live := liveJobIDs[notification.JobID]; !live {
			filtered.PendingNotification = append(filtered.PendingNotification, notification)
		}
	}
	for _, jobID := range evidence.TerminalWatchJobIDs {
		if _, live := liveJobIDs[jobID]; !live {
			filtered.TerminalWatchJobIDs = append(filtered.TerminalWatchJobIDs, jobID)
		}
	}
	for _, notification := range evidence.UnnotifiedTerminal {
		if _, live := liveJobIDs[notification.JobID]; !live {
			filtered.UnnotifiedTerminal = append(filtered.UnnotifiedTerminal, notification)
		}
	}
	return filtered
}

// StopReconcileEvidenceMatchesState reports whether evidence covers every
// durable shell ledger and exactly the active stop's attention membership. An
// omitted member is not an empty pending-attention set.
func StopReconcileEvidenceMatchesState(evidence ReconcileEvidence, state delegatestore.State, stopRequestSeq uint64, stopMembers map[string]struct{}) bool {
	if stopMembers == nil || evidence.StopRequestSeq != stopRequestSeq || len(evidence.Shells) != len(state) || len(evidence.Attention) != len(stopMembers) {
		return false
	}
	for id, aggregate := range state {
		if aggregate == nil {
			return false
		}
		if _, exists := evidence.Shells[id]; !exists {
			return false
		}
	}
	for id := range stopMembers {
		if state[id] == nil {
			return false
		}
		if _, exists := evidence.Attention[id]; !exists {
			return false
		}
	}
	return true
}

// ReconcileEvidenceMatchesState reports whether evidence covers every durable
// shell ledger and attention transcript.
func ReconcileEvidenceMatchesState(evidence ReconcileEvidence, state delegatestore.State) bool {
	if len(evidence.Shells) != len(state) || len(evidence.Attention) != len(state) {
		return false
	}
	for id, aggregate := range state {
		if aggregate == nil {
			return false
		}
		if _, exists := evidence.Shells[id]; !exists {
			return false
		}
		if _, exists := evidence.Attention[id]; !exists {
			return false
		}
	}
	return true
}
