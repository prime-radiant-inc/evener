package delivery

import (
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/envvars"
)

// JobNotificationKind distinguishes a terminal wake from a watch delivery.
type JobNotificationKind uint8

const (
	JobNotificationKindTerminal JobNotificationKind = iota
	JobNotificationKindWatch
)

// JobNotificationEventWatch is the status and job type a watch frame carries.
const JobNotificationEventWatch = "watch"

// JobNotification is the in-memory wake record for a durable job notification.
type JobNotification struct {
	// Kind distinguishes terminal wakes from watch deliveries. Status remains
	// payload: a job.notification watch carries the completed job's status.
	Kind                                                       JobNotificationKind
	JobID, JobType, Status, Reason, Description, TranscriptRef string
	// Intent is the caller's stated rationale for the run (the shell tool
	// call's `intent` argument), projected from the job record. The web card
	// renders it on the head line beside the title.
	Intent string
	// TerminalGen is the exact durable terminal generation this terminal
	// notification represents.
	TerminalGen      string
	ExhaustionBudget string
	ExhaustionLimit  int
	Resumable        *bool
	OutputBytes      int64
	ExitCode         *int
	// Provenance is the causal origin carried with this notification: the
	// triggering watch's lineage so the notification turn it drives stamps the
	// same origin and a same-watch retrigger is suppressed.
	Provenance *provenance.Causal
	// WatchSend marks this entry as a watch-send wake token: render-by-key
	// against the owning jobManager's CURRENT pending state at accept time
	// (spec §4.3). The frame text is deliberately NOT carried here.
	WatchSend *WatchSendToken
	// Watch fields (in-memory only). WatchID identifies the firing timer so
	// the session can fold repeated ticks; Fires is how many folded into this
	// entry; IntervalSeconds and Terminal carry what the timer block needs.
	// Note is the watch's own prose payload and rides every fire, timer or not.
	// Only the timer fire path stamps WatchID, and the session drops a
	// non-terminal entry whose watch key no longer resolves (an orphaned tick).
	WatchID string
	Fires   int
	// DeliveryOrdinal is this watch's own model-facing delivery count at the
	// instant this fire was built, and it is the identity of THIS fire: the
	// next fire of the same watch carries a larger one. It exists because a
	// repeating timer delivers the same watch, job and reason again and again,
	// so those three cannot name a delivery -- while a durable attention row
	// is keyed by delivery (LIFE-01, #2340). Zero means the notice carries no
	// per-fire ordinal: a diagnostic, a send token, a non-watch notice.
	DeliveryOrdinal int
	Note            string
	IntervalSeconds int
	Terminal        bool
	// OriginWatchID is the watch that produced this notification, carried for
	// display only (rendered as the watch_id frame attribute so a reader can
	// identify which watch to inspect or clear). It is NEVER consulted by
	// delivery gating: unlike WatchID above — which the session's orphan-tick
	// drop reads, and which only the timer path may stamp because only a
	// timer's key slot reconstructs from its id — stamping a timer-identity
	// field on a condition fire or teardown would swallow that notice as an
	// orphaned tick once its watch detaches. Job-targeted fires, teardown
	// notices, and send-rail diagnostics stamp this; timer fires keep WatchID.
	OriginWatchID string
	// BackstopFires, when set, is how many times the originating watch has
	// delivered within watchBackstopWindow; the rendered notification then
	// carries the hourly backstop notice (watchBackstopNotice).
	BackstopFires int
	// OwnMessageHops, when set, is how many of the receiving session's own
	// messages this fire's event descends from; the rendered notification then
	// says the event was caused by the receiver's own message
	// (ownMessageNotice).
	OwnMessageHops int
	// FinalSilenceReminderJobs names the shell job IDs in a long_running_jobs
	// reminder that just reached the per-stretch reminder cap for their
	// current silent stretch; the reminder's render appends a system
	// notification for them.
	FinalSilenceReminderJobs []string
	// LongRunningReminder carries the structured job snapshot for a
	// long_running_jobs reminder so replacing an undelivered entry in the
	// inbox queue can preserve still-silent jobs without locking the manager.
	LongRunningReminder *longRunningReminderState
	// ReceiverSessionID, ReceiverNotify and ReceiverHoldWake route no-send
	// watch notifications for concrete descendant watches back to the
	// ancestor session that installed them. They are in-memory only; active
	// watches are not restored without a live installer. ReceiverHoldWake is
	// the matching in-memory receiver rail hold; it is nil for restored or
	// otherwise non-live callbacks. Delivery stores them and never calls them.
	ReceiverSessionID string
	ReceiverNotify    func(JobNotification)
	ReceiverHoldWake  func() func()
	// WatchSendFrame is the rendered frame, populated only between filter and
	// format inside one accept pass (never persisted, never enqueued).
	WatchSendFrame string
}

// IsWatch reports whether n is a watch delivery rather than a terminal wake.
func (n JobNotification) IsWatch() bool {
	return n.Kind == JobNotificationKindWatch
}

// IsLongRunningJobsReminder reports whether n is the reminder built by
// LongRunningJobsNotification. Its identity on the wire is the reason attr.
func (n JobNotification) IsLongRunningJobsReminder() bool {
	return n.IsWatch() && n.JobID == "" && n.WatchID == "" && n.Reason == longRunningJobsReason
}

// WatchSendToken identifies a pending caller-targeted watch send. Tokens are
// at-least-once and harmless when stale: render-by-key skips any token whose
// pending state was replaced, cleared, dropped, or already settled.
type WatchSendToken struct {
	ChildSessionID string // "" = the session's own jobManager
	Key            jobstore.WatchSendKey
	UpdateSeq      uint64
	DeliveryID     string
}

// WatchSendTokenNotification builds the wake token for a pending caller-targeted
// watch send.
func WatchSendTokenNotification(childSessionID string, state jobstore.WatchSendState) JobNotification {
	return JobNotification{
		Kind:       JobNotificationKindWatch,
		JobID:      state.Key.ResolvedWatchedIdentity,
		Status:     JobNotificationEventWatch,
		Reason:     state.TriggerReason,
		Provenance: provenance.Clone(state.Provenance),
		WatchSend: &WatchSendToken{
			ChildSessionID: childSessionID,
			Key:            state.Key,
			UpdateSeq:      state.UpdateSeq,
			DeliveryID:     state.DeliveryID,
		},
	}
}

// WatchNotification builds a watch delivery notice for jobID carrying reason.
func WatchNotification(jobID, reason string) JobNotification {
	return JobNotification{
		Kind:    JobNotificationKindWatch,
		JobID:   jobID,
		JobType: JobNotificationEventWatch,
		Status:  JobNotificationEventWatch,
		Reason:  reason,
	}
}

// RecordNotificationProvenance is the causal provenance a record's notification
// carries: the explicit NotificationProvenance set at finish time, falling back
// to the record's own Provenance. Callers wrap the result with provenance.Clone.
func RecordNotificationProvenance(rec *jobstore.JobRecord) *provenance.Causal {
	if rec.NotificationProvenance != nil {
		return rec.NotificationProvenance
	}
	return rec.Provenance
}

// jobRecordNotificationLabel is the label a job notification carries for its
// job: the record's own gloss (the shell tool's separate `description`
// argument), falling back to the delegate task. NEVER the command: this label
// renders on the web card's head line beside the title, where the command
// would headline a failed job with its invocation instead of its purpose.
// Identification-by-command stays with the jobs listing
// (projectJobRecordAt's jobRecordDisplayLabel).
func jobRecordNotificationLabel(rec *jobstore.JobRecord) string {
	return envvars.FirstNonEmpty(rec.Description, rec.Task)
}

// FromRecord projects a job record into the notification its terminal wake
// carries.
func FromRecord(rec *jobstore.JobRecord) JobNotification {
	return JobNotification{
		JobID:            rec.JobID,
		TerminalGen:      rec.TerminalGen,
		JobType:          string(rec.Type),
		Description:      jobRecordNotificationLabel(rec),
		Intent:           rec.Intent,
		Status:           string(rec.Status),
		Reason:           rec.Reason,
		ExhaustionBudget: rec.ExhaustionBudget,
		ExhaustionLimit:  rec.ExhaustionLimit,
		TranscriptRef:    jobstore.JobTranscriptRef(rec),
		OutputBytes:      rec.OutputBytes,
		ExitCode:         rec.ExitCode,
		Provenance:       provenance.Clone(RecordNotificationProvenance(rec)),
	}
}

// WithJobFinishedIdentity stamps a job.notification watch's default (thin)
// JobNotification with the concrete completed job's identity, read straight
// off the triggering EventJobFinished payload rather than a store record — a
// self/parent-target watch fires under the job manager's lock (onSessionEvent),
// where a FromRecord-style store read would deadlock against its live job
// records. The manager's emitJobFinished builds that payload from the same job
// record FromRecord reads at terminal-flush time and stamps the record's own
// label and intent on it, so this mirrors that mapping — including the
// never-the-command label policy (jobRecordNotificationLabel) — instead of
// diverging into a second, thinner notification shape. data.Command stays the
// jobs listing's identification field and is never a label source here (kata
// 673k: without the identity stamp, self-watch JOB_FINISHED frames carry
// job_id="" and no way to tell which of several concurrent jobs finished).
func WithJobFinishedIdentity(n JobNotification, data events.JobFinishedData) JobNotification {
	n.JobID = data.JobID
	n.JobType = data.JobType
	n.Description = envvars.FirstNonEmpty(data.Description, data.Task)
	n.Intent = data.Intent
	n.Status = data.Status
	n.Reason = data.Reason
	n.ExhaustionBudget = data.ExhaustionBudget
	n.ExhaustionLimit = data.ExhaustionLimit
	n.Resumable = data.Resumable
	n.TranscriptRef = data.TranscriptRef
	n.OutputBytes = data.OutputBytes
	n.ExitCode = data.ExitCode
	return n
}

// ClassifyDurable is the pure durable-notification classification core: given
// the drained durable notifications, the loaded job records, and a per-job
// "already injected into history" snapshot, it partitions the durable entries
// into fresh survivors and already-injected replays. It applies the
// ShouldDeliver gate and the terminal-generation dedupe (DedupeKey), so an
// exact duplicate terminal event contributes at most one deliverable. It takes
// only data snapshots and performs no I/O, locking, mutation, or event
// emission.
func ClassifyDurable[W any](
	durableRaw []JobNotification,
	recs map[string]*jobstore.JobRecord,
	alreadyInjected map[string]bool,
) (survivors, injected []Deliverable[W]) {
	seen := make(map[jobstore.DedupeKey]bool)
	for _, n := range durableRaw {
		rec := recs[n.JobID]
		if rec == nil || !jobstore.ShouldDeliver(rec) {
			continue
		}
		key := rec.DedupeKey()
		if seen[key] {
			continue
		}
		seen[key] = true
		deliverable := Deliverable[W]{
			Notification: FromRecord(rec),
			TerminalGen:  rec.TerminalGen,
		}
		if alreadyInjected[rec.JobID] {
			injected = append(injected, deliverable)
			continue
		}
		survivors = append(survivors, deliverable)
	}
	return survivors, injected
}
