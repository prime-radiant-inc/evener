// Package jobstore provides the pure, Session-free durable substrate for Evener's job-control system.
package jobstore

import (
	"time"

	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
)

// JobType identifies the runtime that owns a job.
type JobType string

const (
	JobShell JobType = "shell"
)

// DelegateResourceType is the job type historical delegate resource rows carry
// in the journal. Stable delegates use their own store; these rows are ignored
// historical metadata, not a supported job type.
const DelegateResourceType = "delegate"

// Status identifies the lifecycle state of a job. It is the declared job
// machine in appwire, so the store, the activity projections and the client
// unions name the same closed set. IsTerminal comes from that declaration.
type Status = appwire.JobStatus

const (
	StatusRunning   = appwire.JobStatusRunning
	StatusCompleted = appwire.JobStatusCompleted
	// StatusCommandExitedNonzero is the terminal state of a job whose
	// supervised command ran to a reaped exit and reported failure: the job
	// system did its work (launch, supervision, capture), the COMMAND is
	// what failed. StatusFailed is reserved for the job system's own
	// failures, so this vocabulary keeps "the job ran a command that
	// failed" apart from "the job failed".
	StatusCommandExitedNonzero = appwire.JobStatusCommandExitedNonzero
	// StatusCommandKilled is the companion: the job system reaped the
	// process fine, but the command was terminated by a signal before it
	// could exit on its own. The reason attr carries the signal name.
	StatusCommandKilled = appwire.JobStatusCommandKilled
	StatusFailed        = appwire.JobStatusFailed
	StatusCancelled     = appwire.JobStatusCancelled
	StatusStopped       = appwire.JobStatusStopped
	StatusExhausted     = appwire.JobStatusExhausted
)

// NotifyState identifies terminal-notification delivery progress.
type NotifyState string

const (
	NotifyNotArmed  NotifyState = "not_armed"
	NotifyPending   NotifyState = "pending"
	NotifyDelivered NotifyState = "delivered"
	// NotifyConsumed means the caller learned the job ended by reading its
	// terminal job_status, not by being shown the notification. The caller was
	// told either way — which is why it settles the pending notification — but
	// it is a separate value from NotifyDelivered so the durable ledger and
	// evener-doctor keep saying which of the two actually happened.
	NotifyConsumed NotifyState = "consumed"
)

type WatchRecord struct {
	WatchID                  string    `json:"watch_id"`
	HubRef                   string    `json:"hub_ref,omitempty"`
	Generation               string    `json:"generation"`
	OwnerSessionID           string    `json:"owner_session_id"`
	VisibleSessionID         string    `json:"visible_session_id"`
	Target                   string    `json:"target"`
	SendTo                   string    `json:"send_to,omitempty"`
	ConfigHash               string    `json:"config_hash"`
	Condition                string    `json:"condition,omitempty"`
	Note                     string    `json:"note,omitempty"`
	Deliveries               int       `json:"deliveries,omitempty"`
	Active                   bool      `json:"active"`
	EndReason                string    `json:"end_reason,omitempty"`
	Source                   string    `json:"source,omitempty"`
	SourceDelegateID         string    `json:"source_delegate_id,omitempty"`
	SourceDelegateGeneration uint64    `json:"source_delegate_generation,omitempty"`
	StableReceiver           bool      `json:"stable_receiver,omitempty"`
	NotifyOnRunEnd           bool      `json:"notify_on_run_end,omitempty"`
	OneShotDeadline          time.Time `json:"-"`
	EndedAt                  time.Time `json:"ended_at,omitzero"`
	EndedSeq                 int       `json:"ended_seq,omitempty"`
	// Receiver identity, folded out of the registration's config snapshot: WHO
	// this watch reports to, which owner/visible cannot say because a receiver
	// watch installs on the owner's manager and names the owner in both. Empty on
	// an owner's own watch and on any row written before the snapshot carried it.
	ReceiverSessionID  string `json:"receiver_session_id,omitempty"`
	ReceiverDelegateID string `json:"receiver_delegate_id,omitempty"`
}

type WatchConfigSnapshot struct {
	Target             string                    `json:"target"`
	OutputMatch        string                    `json:"output_match,omitempty"`
	ProgressIntervalMS int                       `json:"progress_interval_ms,omitempty"`
	Events             []string                  `json:"events,omitempty"`
	Every              int                       `json:"every,omitempty"`
	EventFilter        *WatchEventFilterSnapshot `json:"event_filter,omitempty"`
	SendTo             string                    `json:"send_to,omitempty"`
	// Receiver identity is part of the watch's configured identity — two watches
	// that differ only in who receives them are different watches — so it belongs
	// in the hashed snapshot rather than beside it. These stay LAST because the
	// config hash is the snapshot's JSON encoding: appending here reproduces the
	// exact bytes the hash was computed over when they rode a wrapper struct, so
	// every already-durable config hash keeps matching.
	ReceiverSessionID        string `json:"receiver_session_id,omitempty"`
	ReceiverDelegateID       string `json:"receiver_delegate_id,omitempty"`
	Source                   string `json:"source,omitempty"`
	SourceDelegateID         string `json:"source_delegate_id,omitempty"`
	SourceDelegateGeneration uint64 `json:"source_delegate_generation,omitempty"`
	StableReceiver           bool   `json:"stable_receiver,omitempty"`
	// A timer's mode and note are part of its configured identity: a one-shot
	// and a repeating timer collapse to the same derived interval, and the note
	// is what its fire says on arrival. These stay after the receiver fields for
	// the same reason those stayed last — a non-timer config omits all three, so
	// its JSON encoding, and the config hash taken over it, are unchanged.
	AfterSeconds  int    `json:"after_seconds,omitempty"`
	RepeatSeconds int    `json:"repeat_seconds,omitempty"`
	Note          string `json:"note,omitempty"`
	HubRef        string `json:"hub_ref,omitempty"`
	HubInstance   string `json:"hub_instance,omitempty"`
	HubGeneration string `json:"hub_generation,omitempty"`
	HubCaller     string `json:"hub_caller,omitempty"`
	HubCompletion bool   `json:"hub_completion,omitempty"`
}

type WatchEventFilterSnapshot struct {
	ToolName string `json:"tool_name,omitempty"`
	Status   string `json:"status,omitempty"`
}

// WatchSendKey identifies the coalescing slot for a durable watch-send frame.
type WatchSendKey struct {
	VisibleSessionID        string `json:"visible_session_id"`
	WatchID                 string `json:"watch_id,omitempty"`
	WatchTarget             string `json:"watch_target"`
	ResolvedWatchedIdentity string `json:"resolved_watched_identity"`
	ResolvedSendTo          string `json:"resolved_send_to"`
	WatchGeneration         string `json:"watch_generation"`
}

// WatchSendState is the durable payload for a pending or terminal watch-send
// delivery state.
type WatchSendState struct {
	Key                      WatchSendKey       `json:"key"`
	DeliveryID               string             `json:"delivery_id"`
	UpdateSeq                uint64             `json:"update_seq,omitempty"`
	Frame                    string             `json:"frame,omitempty"`
	TriggerIdentity          string             `json:"trigger_identity,omitempty"`
	TriggerReason            string             `json:"trigger_reason,omitempty"`
	CoalescedCount           int                `json:"coalesced_count,omitempty"`
	ReceiverSessionID        string             `json:"receiver_session_id,omitempty"`
	ReceiverDelegateID       string             `json:"receiver_delegate_id,omitempty"`
	SourceDelegateID         string             `json:"source_delegate_id,omitempty"`
	SourceDelegateGeneration uint64             `json:"source_delegate_generation,omitempty"`
	StableReceiver           bool               `json:"stable_receiver,omitempty"`
	NotificationJobID        string             `json:"notification_job_id,omitempty"`
	DiagnosticReason         string             `json:"diagnostic_reason,omitempty"`
	SelfInfluenceDepth       int                `json:"self_influence_depth,omitempty"`
	CreatedAt                time.Time          `json:"created_at"`
	UpdatedAt                time.Time          `json:"updated_at"`
	Provenance               *provenance.Causal `json:"provenance,omitempty"`
	// EndNotice marks the teardown frame a watch sends when it ends without ever
	// having fired: the watch is telling its watcher the condition can no longer
	// match. It is not a condition fire, and the runtime does not count it as a
	// delivery, so readers of the log must not either. Marked at the source
	// because the distinction is otherwise only legible in the trigger prose.
	EndNotice bool `json:"end_notice,omitempty"`
}

// WatchSendRecord is the folded durable state for pending watch-send frames.
type WatchSendRecord struct {
	Pending map[WatchSendKey]*WatchSendState
	settled map[WatchSendKey]uint64
	runs    map[watchRunBinding]watchRunFacts
}

// HasSend distinguishes a missing first write from an already settled send.
func (r WatchSendRecord) HasSend(key WatchSendKey) bool {
	_, settled := r.settled[key]
	return settled || r.Pending[key] != nil
}

type watchRunBinding struct {
	visible, id, generation string
	source                  string
	run                     uint64
	receiver, delegate      string
}

type watchRunFacts struct {
	delivered, issued bool
}

func (s *WatchSendState) runBinding() watchRunBinding {
	return watchRunBinding{s.Key.VisibleSessionID, s.Key.WatchID, s.Key.WatchGeneration,
		s.SourceDelegateID, s.SourceDelegateGeneration, s.ReceiverSessionID, s.ReceiverDelegateID}
}

// RunEnd answers for the original binding. The sequence space spans all the
// registration's send keys, including settled drops and historical aliases.
func (r WatchSendRecord) RunEnd(w *WatchRecord) (silent, issued bool, high uint64) {
	if w == nil || !w.StableReceiver || w.SourceDelegateID == "" || w.SourceDelegateGeneration == 0 {
		return false, false, 0
	}
	binding := watchRunBinding{w.VisibleSessionID, w.WatchID, w.Generation,
		w.SourceDelegateID, w.SourceDelegateGeneration, w.ReceiverSessionID, w.ReceiverDelegateID}
	facts := r.runs[binding]
	silent = !facts.delivered
	for key, state := range r.Pending {
		if key.WatchID == w.WatchID && key.WatchGeneration == w.Generation {
			high = max(high, state.UpdateSeq)
			if state.StableReceiver && !state.EndNotice && state.runBinding() == binding {
				silent = false
			}
		}
	}
	for key, seq := range r.settled {
		if key.WatchID == w.WatchID && key.WatchGeneration == w.Generation {
			high = max(high, seq)
		}
	}
	return silent, facts.issued, high
}

// JobRecord is the durable storage shape reconstructed from the job event log.
type JobRecord struct {
	JobID            string  `json:"job_id"`
	Type             JobType `json:"type"`
	Status           Status  `json:"status"`
	Reason           string  `json:"reason,omitempty"`
	ExhaustionBudget string  `json:"exhaustion_budget,omitempty"`
	ExhaustionLimit  int     `json:"exhaustion_limit,omitempty"`
	Description      string  `json:"description,omitempty"`
	Command          string  `json:"command,omitempty"`
	// Intent is the tool call's `intent` argument (the model's own one-line
	// statement of why this command is being run), captured at launch.
	// Distinct from Description (the shell tool's separate `description`
	// arg): Description is a human gloss for the command; Intent is the
	// purpose the caller stated. Both may be present, and either may be
	// empty when the model omitted it.
	Intent string `json:"intent,omitempty"`
	// Background records that a shell job was launched or promoted into
	// background execution. The start event carries this evidence, so it
	// survives terminal outcomes and journal reconstruction. An unmarked
	// start does not prove background execution. JobRecord JSON stays unchanged.
	Background bool `json:"-"`
	// WorkingDir is the launch-time working directory of a background shell
	// job, recorded so manage_worktree remove/sweep's live-work guard
	// (liveWorkUnder) can refuse deleting a worktree a shell job is running
	// under. Usually the executing env's WorkingDirectory() when the shell
	// tool call started it, but the shell tool's optional `cwd` argument lets
	// the model choose a different (validated, sandbox-confined) starting
	// directory instead — so this may be model-chosen, not just inherited.
	// Best-effort: a command
	// that itself `cd`s elsewhere after launch (e.g. `cd elsewhere && foo`) is
	// invisible to it — only the initial value is tracked.
	WorkingDir string `json:"working_dir,omitempty"`
	// ProcessGroupID and ProcessStartTime name the process group a background
	// shell job's command runs in, and the identity of that group's leader, so
	// a later daemon can reap the group when this one dies without teardown
	// (SIGKILL, crash, OOM: issue #4843). Both are recorded only while the
	// launch is still ours to testify about, so a zero group is "nothing to
	// reap" and a detached command never gets one: it runs in its own session,
	// outside Evener's process set.
	//
	// ProcessStartTime is a PID-reuse guard. A reaper re-reads the leader's
	// start time and signals the group only when it matches, so a recycled
	// pid/pgid belonging to an unrelated process is never signaled.
	ProcessGroupID   int        `json:"process_group_id,omitempty"`
	ProcessStartTime *time.Time `json:"process_start_time,omitempty"`
	Task             string     `json:"task,omitempty"`
	ParentSessionID  string     `json:"parent_session_id,omitempty"`
	OwnerSessionID   string     `json:"owner_session_id"`
	VisibleToSession string     `json:"visible_to_session_id"`
	ParentJobID      string     `json:"parent_job_id,omitempty"`
	ParentDelegateID string     `json:"parent_delegate_id,omitempty"`
	OriginTurnID     string     `json:"origin_turn_id,omitempty"`
	OriginToolCallID string     `json:"origin_tool_call_id,omitempty"`
	OriginItemID     string     `json:"origin_item_id,omitempty"`
	StartedAt        time.Time  `json:"started_at"`
	// Phase is the running job's finer-grained supervision state (starting,
	// process_running, awaiting_model, model_streaming, tool_running),
	// restamped as the runtime observes activity. No event carries it, so a
	// record folded from the store has it empty and defaultJobPhase substitutes
	// a per-type default. Live-only, like LastActivity.
	Phase string `json:"-"`
	// LastActivity is the in-memory timestamp of the job's most recent
	// parent-observable activity (output append or start). It is a supervision
	// signal for RUNNING jobs and is intentionally NOT folded from a durable
	// event: a record reloaded from the store has it nil, and the projection
	// falls back to EndedAt (then StartedAt). See projectJobRecordForViewer.
	LastActivity           *time.Time         `json:"-"`
	EndedAt                *time.Time         `json:"ended_at,omitempty"`
	ExitCode               *int               `json:"exit_code,omitempty"`
	OutputPath             string             `json:"output_path,omitempty"`
	OutputBytes            int64              `json:"output_bytes"`
	StructuredResult       any                `json:"structured_result,omitempty"`
	StructuredResultValid  *bool              `json:"structured_result_valid,omitempty"`
	StructuredResultReason string             `json:"structured_result_reason,omitempty"`
	TerminalGen            string             `json:"terminal_generation,omitempty"`
	NotifyState            NotifyState        `json:"terminal_notification_state"`
	Provenance             *provenance.Causal `json:"provenance,omitempty"`
	NotificationProvenance *provenance.Causal `json:"notification_provenance,omitempty"`
	// StatusFromMalformedFinish reports that the record's current Status was
	// copied from a job_finished event that declared no END — a nonterminal
	// status on the very event that says the run is over. Such a status is not a
	// statement about the running job, it is the absence of one recorded where the
	// answer should be.
	//
	// Derived state about the event that supplied Status, not a durable field:
	// nothing writes it and it never round-trips, which is why it stays out of the
	// JSON encoding. A later TERMINAL finish replaces the status and clears it, so
	// a repaired journal records confidence again.
	StatusFromMalformedFinish bool `json:"-"`
}

func NewJobID(ownerSessionID string) string {
	return identifier.MustNewJobID(ownerSessionID)
}

func NewWatchID() string {
	return identifier.MustNewWatchID()
}

func NewWatchGeneration() string {
	return identifier.MustNewWatchGeneration()
}

func NewWatchSendDeliveryID() string {
	return identifier.MustNewWatchDeliveryID()
}

// ShellTranscriptRef is the transcript reference of a shell job's output.
func ShellTranscriptRef(jobID string) string {
	return "job:" + jobID
}

// JobTranscriptRef is the transcript reference a job's record can be read
// under; only a shell job keeps a readable output transcript.
func JobTranscriptRef(rec *JobRecord) string {
	if rec == nil {
		return ""
	}
	if rec.Type == JobShell && rec.JobID != "" {
		return ShellTranscriptRef(rec.JobID)
	}
	return ""
}
