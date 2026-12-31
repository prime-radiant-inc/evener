package job

import (
	"errors"
	"iter"
	"maps"
	"path/filepath"
	"slices"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/provenance"
)

// RearmTerminalNotification selects owned, undelivered terminal generations
// on restore. Only a not-yet-armed record needs a fresh pending event.
func RearmTerminalNotification(rec *jobstore.JobRecord, sessionID string) (rearm, appendEvent bool) {
	if rec.OwnerSessionID != "" && rec.OwnerSessionID != sessionID {
		return false, false
	}
	terminalPending := rec.Status.IsTerminal() && rec.TerminalGen != "" &&
		(rec.NotifyState == jobstore.NotifyNotArmed || rec.NotifyState == jobstore.NotifyPending)
	if !terminalPending {
		return false, false
	}
	return true, rec.NotifyState == jobstore.NotifyNotArmed
}

// ChildJournal identifies the records a child owns for one parent. Its journal
// may also contain copies forwarded by descendants.
type ChildJournal struct {
	Store            *jobstore.Store
	OwnerSessionID   string
	ParentJobID      string
	ParentDelegateID string
}

func (child ChildJournal) ownsTerminal(rec *jobstore.JobRecord) bool {
	if rec == nil ||
		rec.ParentJobID != child.ParentJobID || rec.ParentDelegateID != child.ParentDelegateID ||
		rec.OwnerSessionID != child.OwnerSessionID ||
		!rec.Status.IsTerminal() ||
		rec.TerminalGen == "" {
		return false
	}
	return rec.Status != jobstore.StatusFailed || rec.Reason != "forward_failed"
}

// TerminalEvents replays each start before its end. A failed start stops the
// caller before the end is dated, and forwarding runs outside the store lock.
func (child ChildJournal) TerminalEvents(now func() time.Time) (iter.Seq[jobstore.Event], error) {
	recs, err := child.Store.LoadJobsWhere(child.ownsTerminal)
	if err != nil {
		return nil, err
	}
	return func(yield func(jobstore.Event) bool) {
		for _, rec := range recs {
			started := StartedEvent(rec)
			// Copies preserve the launch origin, but only the owner may reap the process.
			started.ProcessGroupID, started.ProcessStartTime = 0, nil
			started.Task = rec.Task
			started.ParentSessionID = rec.ParentSessionID
			started.OriginTurnID = rec.OriginTurnID
			started.OriginToolCallID = rec.OriginToolCallID
			started.OriginItemID = rec.OriginItemID
			if !yield(started) || !yield(recordedEnd(rec, now())) {
				return
			}
		}
	}, nil
}

func (child ChildJournal) PendingNotifications() (map[string]*jobstore.JobRecord, error) {
	return child.Store.LoadJobsWhere(func(rec *jobstore.JobRecord) bool {
		return rec.NotifyState == jobstore.NotifyPending && child.ownsTerminal(rec)
	})
}

func RecoveredEventTime(rec *jobstore.JobRecord, now func() time.Time) time.Time {
	if rec.EndedAt != nil {
		return *rec.EndedAt
	}
	return now()
}

// recordedEnd is the job_finished event that gives a copy of rec the end rec
// has. now dates an end that carries no time of its own.
func recordedEnd(rec *jobstore.JobRecord, now time.Time) jobstore.Event {
	if rec.EndedAt != nil {
		now = *rec.EndedAt
	}
	return jobstore.Event{
		Kind:                   jobstore.EventJobFinished,
		TS:                     now,
		JobID:                  rec.JobID,
		Status:                 rec.Status,
		Reason:                 rec.Reason,
		ExhaustionBudget:       rec.ExhaustionBudget,
		ExhaustionLimit:        rec.ExhaustionLimit,
		ExitCode:               rec.ExitCode,
		EndedAt:                rec.EndedAt,
		OutputBytes:            rec.OutputBytes,
		StructuredResult:       rec.StructuredResult,
		StructuredResultValid:  rec.StructuredResultValid,
		StructuredResultReason: rec.StructuredResultReason,
		TerminalGen:            rec.TerminalGen,
		Provenance:             provenance.Clone(rec.Provenance),
	}
}

// EndsRecordedByOwners returns the end of each copied job whose owner's journal
// records one. The owners' session directories lie beside dir, the one the
// copies are in. It only reads the journals: an owner at work has its own open.
// One that cannot be read does not keep back the ends the others record: they
// are returned along with the error.
func EndsRecordedByOwners(dir string, copies map[string]*jobstore.JobRecord, now time.Time) (map[string]jobstore.Event, error) {
	owned := make(map[string]map[string]bool)
	for jobID, rec := range copies {
		if owned[rec.OwnerSessionID] == nil {
			owned[rec.OwnerSessionID] = make(map[string]bool)
		}
		owned[rec.OwnerSessionID][jobID] = true
	}
	ends := make(map[string]jobstore.Event)
	var unread []error
	for _, ownerID := range slices.Sorted(maps.Keys(owned)) {
		jobIDs := owned[ownerID]
		recorded, _, err := jobstore.ReadEventsWhere(filepath.Join(filepath.Dir(dir), ownerID, "jobs.jsonl"), func(event *jobstore.Event) bool { return jobIDs[event.JobID] })
		if err != nil {
			unread = append(unread, err)
			continue
		}
		for jobID, rec := range jobstore.Fold(recorded) {
			if rec.Status.IsTerminal() && rec.TerminalGen != "" {
				ends[jobID] = recordedEnd(rec, now)
			}
		}
	}
	return ends, errors.Join(unread...)
}

// AlreadyForwarded reports whether this journal already holds the forwarded
// event: a job_started for the job, or a job_finished or job_notification_pending
// for the same terminal generation. Child restore re-forwards every terminal
// record the child owns so a forward interrupted by a crash is repaired; this
// check is what keeps a completed forward from being repeated on each restore.
func AlreadyForwarded(store *jobstore.Store, e jobstore.Event) (bool, error) {
	switch e.Kind {
	case jobstore.EventJobStarted, jobstore.EventJobFinished, jobstore.EventJobNotificationPending:
	default:
		return false, nil
	}
	return store.HasJobEvent(e.Kind, e.JobID, e.TerminalGen)
}
