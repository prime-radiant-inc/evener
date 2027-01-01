package delegatestore

import (
	"encoding/json"
	"fmt"
	"time"

	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

type State map[string]*Aggregate

// SettledGeneration returns the newest generation that has settled,
// excluding an open run in progress.
func (a *Aggregate) SettledGeneration() uint64 {
	if a == nil || a.Generation == 0 {
		return 0
	}
	if a.CurrentRunOpen {
		return a.Generation - 1
	}
	return a.Generation
}

// Phase is the delegate's durable aggregate phase, declared by the delegate
// machine in appwire. The fold's legal edges come from that declaration.
type Phase = appwire.DelegatePhase

const (
	PhaseIdle     = appwire.DelegatePhaseIdle
	PhaseRunning  = appwire.DelegatePhaseRunning
	PhaseSettling = appwire.DelegatePhaseSettling
	PhaseStopping = appwire.DelegatePhaseStopping
	PhaseClosed   = appwire.DelegatePhaseClosed
)

type RunTrigger string

const (
	TriggerInitial    RunTrigger = "initial"
	TriggerOwnerInput RunTrigger = "owner_input"
	TriggerAttention  RunTrigger = "attention"
)

type RunDisposition string

const (
	DispositionReported          RunDisposition = "reported"
	DispositionTerminalError     RunDisposition = "terminal_error"
	DispositionCompletedNoAction RunDisposition = "completed_no_action"
)

// OutcomeStatus is one delegate run's terminal outcome, declared by the
// delegate outcome machine in appwire.
type OutcomeStatus = appwire.DelegateOutcome

const (
	OutcomeCompleted = appwire.DelegateOutcomeCompleted
	OutcomeFailed    = appwire.DelegateOutcomeFailed
	OutcomeExhausted = appwire.DelegateOutcomeExhausted
	OutcomeCancelled = appwire.DelegateOutcomeCancelled
	OutcomeStopped   = appwire.DelegateOutcomeStopped
)

// ReasonStoppedByParent is the outcome reason of a generation a parent's stop
// ended.
const ReasonStoppedByParent = "stopped_by_parent"

// ReasonInputPersistFailed is the outcome reason of a generation whose input
// never reached the child's transcript, so none of it ran.
const ReasonInputPersistFailed = "input_persist_failed"

type ExhaustionBudget string

const (
	ExhaustionBudgetTurns               ExhaustionBudget = "max_turns"
	ExhaustionBudgetToolRounds          ExhaustionBudget = "max_tool_rounds_per_input"
	ExhaustionBudgetServerContinuations ExhaustionBudget = "max_server_continuations"
)

type PacketKind string

const MaxTerminalStructuredResultBytes = 1024 * 1024

const (
	PacketReported      PacketKind = "reported"
	PacketTerminalError PacketKind = "terminal_error"
	// PacketUpdate is a running generation's mid-work update, queued by
	// delegate_update_posted. It never settles a run: validateTerminalPacket
	// refuses it on every terminal path.
	PacketUpdate PacketKind = "update"
)

// StructuredResultSource names where a terminal packet's structured result
// came from (#3548): a result schema's own output, or a no-schema delegate's
// captured default output envelope, which a client unwraps to its data.
// Without the marker a schema result that wears the default envelope's exact
// shape is byte-identical to a no-schema capture.
type StructuredResultSource string

const (
	StructuredResultSourceSchema          StructuredResultSource = "schema"
	StructuredResultSourceDefaultEnvelope StructuredResultSource = "default_envelope"
)

type Descriptor struct {
	ChildSessionID   string `json:"child_session_id"`
	TranscriptRef    string `json:"transcript_ref"`
	ParentDelegateID string `json:"parent_delegate_id,omitempty"`
	OwnerSessionID   string `json:"owner_session_id"`
	VisibleSessionID string `json:"visible_session_id,omitempty"`
	OriginTurnID     string `json:"origin_turn_id,omitempty"`
	OriginToolCallID string `json:"origin_tool_call_id,omitempty"`
	OriginItemID     string `json:"origin_item_id,omitempty"`
	Task             string `json:"task"`
	// Description is optional identifying text beside Task. The current runtime
	// writes only the empty value, so a new delegate's brief is recorded in Task
	// alone. Readers prefer Description and fall back to Task (the activity
	// ancestor Title, the native subagent row). The field stays in the schema
	// because journals written by older runtimes recorded the brief in both.
	Description string `json:"description,omitempty"`
	AgentType   string `json:"agent_type"`
	// ACPHarness names the foreign ACP harness that owns the child run. A
	// non-empty value marks an ACP delegate, whose harness owns the tool
	// surface, so no native tool ceiling applies to it.
	ACPHarness        string              `json:"acp_harness,omitempty"`
	RequestedModel    string              `json:"requested_model,omitempty"`
	ResolvedProfileID string              `json:"resolved_profile_id,omitempty"`
	ResolvedModel     string              `json:"resolved_model,omitempty"`
	FrozenRolePrompt  string              `json:"frozen_role_prompt,omitempty"`
	TaskTemplates     []task.TaskTemplate `json:"task_templates,omitempty"`
	ToolNameCeiling   []string            `json:"tool_name_ceiling,omitempty"`
	// CeilingReachabilityExcluded names the tools the ceiling dropped for
	// REACHABILITY rather than role authorization: the child could not register
	// them in the workspace the ceiling was computed in (a CLI-only MCP server's
	// tools, a Manager-composition-only tool). They are recorded separately
	// because the two reasons have different lifetimes. A role denial is
	// permanent; reachability can change under the delegate, and when it does the
	// tool must come back. Absent on descriptors written before this field
	// existed, where no reachability exclusion is known to have been applied.
	CeilingReachabilityExcluded []string `json:"ceiling_reachability_excluded,omitempty"`
	FrozenSkillNames            []string `json:"frozen_skill_names,omitempty"`
	FrozenSkillBodies           []string `json:"frozen_skill_bodies,omitempty"`
	// FrozenSkillMetadata carries each frozen preload's typed provenance
	// (description, source, content digests) alongside the unchanged
	// names/bodies. Absent on legacy descriptors, where the provenance stays
	// unknown rather than reconstructed.
	FrozenSkillMetadata []schema.FrozenSkillPreload `json:"frozen_skill_metadata,omitempty"`
	WorkingDir          string                      `json:"working_dir,omitempty"`
	LocalEnvPolicy      string                      `json:"local_env_policy,omitempty"`
	ResultSchema        json.RawMessage             `json:"result_schema,omitempty"`
	ExplicitToolGrants  []string                    `json:"explicit_tool_grants,omitempty"`
	DelegationAllowance int                         `json:"delegation_allowance,omitempty"`
	Isolation           string                      `json:"isolation,omitempty"`
	// Name is the caller-supplied label, set once at creation and immutable.
	// With isolation:"worktree" it also names the lane's branch (mirrored in
	// WorktreeBranch); otherwise it is display-only. Absent on legacy
	// descriptors and unnamed delegates, where the zero value renders as
	// absent. Addressing never uses it — every surface stays keyed to the
	// delegate id.
	Name string `json:"name,omitempty"`
	// WorktreeBranch is the mnemonic git branch of a worktree-isolated
	// delegate's lane; empty means the branch is the delegate id. The lane
	// directory, sidecar, and all addressing stay id-keyed either way.
	WorktreeBranch                string                `json:"worktree_branch,omitempty"`
	Sandbox                       *SandboxSnapshot      `json:"sandbox,omitempty"`
	Config                        schema.ConfigSnapshot `json:"config"`
	SharedTaskStoreOwnerSessionID string                `json:"shared_task_store_owner_session_id,omitempty"`
	ParentWatchGranted            bool                  `json:"parent_watch_granted,omitempty"`
	Provenance                    *provenance.Causal    `json:"provenance,omitempty"`
	Resumable                     bool                  `json:"resumable"`
}

// AcceptResultSchema validates schema as a JSON Schema document and untrusted
// schema input, then returns its marshaled bytes. A nil or empty schema is a
// no-op.
func AcceptResultSchema(schema map[string]any) (json.RawMessage, error) {
	if len(schema) == 0 {
		return nil, nil
	}
	if err := llm.ValidateSchemaDocument(schema); err != nil {
		return nil, fmt.Errorf("invalid result schema: %w", err)
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return nil, fmt.Errorf("invalid result schema: %w", err)
	}
	if _, err := llm.CompileUntrustedJSONSchema("urn:evener:delegate-result-schema", raw); err != nil {
		return nil, fmt.Errorf("invalid result schema: %w", err)
	}
	return raw, nil
}

// RestoreResultSchema decodes the descriptor's committed result schema. A nil
// or empty schema restores as nil, and each call returns an independent map.
func (d Descriptor) RestoreResultSchema() (map[string]any, error) {
	if len(d.ResultSchema) == 0 {
		return nil, nil
	}
	var resultSchema map[string]any
	if err := json.Unmarshal(d.ResultSchema, &resultSchema); err != nil {
		return nil, fmt.Errorf("decode committed delegate result schema: %w", err)
	}
	return resultSchema, nil
}

type SandboxSnapshot struct {
	Mode               string   `json:"mode"`
	WriteBlocked       bool     `json:"write_blocked,omitempty"`
	Network            *bool    `json:"network,omitempty"`
	DenylistAdd        []string `json:"denylist_add,omitempty"`
	DenylistRemove     []string `json:"denylist_remove,omitempty"`
	ExtraWritableRoots []string `json:"extra_writable_roots,omitempty"`
	ExtraReadRoots     []string `json:"extra_read_roots,omitempty"`
}

type Aggregate struct {
	// CreatedAt is immutable membership order, independent of later run updates.
	CreatedAt          time.Time       `json:"created_at,omitzero"`
	DelegateID         string          `json:"delegate_id"`
	Descriptor         Descriptor      `json:"descriptor"`
	Generation         uint64          `json:"generation"`
	Trigger            RunTrigger      `json:"trigger,omitempty"`
	Phase              Phase           `json:"phase"`
	CurrentRunOpen     bool            `json:"current_run_open"`
	InlineOnly         bool            `json:"inline_only,omitempty"`
	OwnerCellID        string          `json:"owner_cell_id,omitempty"`
	OwnerCallID        string          `json:"owner_call_id,omitempty"`
	PreparedTerminal   *TerminalPacket `json:"prepared_terminal,omitempty"`
	Resumable          bool            `json:"resumable"`
	NotResumableReason string          `json:"not_resumable_reason,omitempty"`
	NeedsAttention     bool            `json:"needs_attention"`
	// AttentionHoldReleasedGeneration is the newest generation whose settled
	// user-stop quiet a later event released. It is monotonic and zero when no
	// release was ever journaled, and it is deliberately not part of
	// publicProjection: it orders the quiet against its release for a cold
	// restore, and no client reads it.
	AttentionHoldReleasedGeneration uint64            `json:"attention_hold_released_generation,omitempty"`
	RunStartedAt                    time.Time         `json:"run_started_at,omitzero"`
	LatestActivityAt                time.Time         `json:"latest_activity_at,omitzero"`
	LatestIntent                    string            `json:"latest_intent,omitempty"`
	LatestOutcome                   *Outcome          `json:"latest_outcome,omitempty"`
	LatestPacket                    *TerminalPacket   `json:"latest_packet,omitempty"`
	PendingDeliveries               []PendingDelivery `json:"pending_deliveries,omitempty"`
	// PendingAttention is the delegate's durable queue of attention rows: the
	// reports, updates and notices the delegate still owes a presentation.
	// NeedsAttention is a projection of this queue, recomputed by the same
	// Apply that changes it, so the flag and the queue cannot drift apart.
	PendingAttention []PendingAttention `json:"pending_attention,omitempty"`
	// ResolvedAttention is the folded set of attention identities this delegate
	// has already presented and resolved. It is disjoint from PendingAttention by
	// construction: a resolve adds the id, a queue removes it. The journal
	// replays both, so a cold restore knows which transcript rows were consumed
	// even though no transcript resolution marker was written. It is in-memory
	// only — the journal events are the durable record, and no snapshot or public
	// projection needs the set.
	ResolvedAttention map[string]struct{} `json:"-"`
	PendingStopSeq    uint64              `json:"pending_stop_seq,omitempty"`
	// PendingStopAt is when the pending subtree stop was REQUESTED, taken from
	// the request event's own timestamp, and zero whenever PendingStopSeq is.
	// PendingStopSeq answers "was a stop asked for"; only this answers "how long
	// ago", which is what a caller deciding whether the target can still honour
	// it needs. A journal written before this field existed folds it zero, so
	// readers must treat zero as "unknown", never as "just now".
	PendingStopAt      time.Time `json:"pending_stop_at,omitzero"`
	ProjectionRevision uint64    `json:"projection_revision"`
}

// Outcome is how a run ended. Reason is a code (runtime_lost, cancelled…);
// Error is a failed run's cause in words, its error's first line, empty for
// any other ending and in journals written before it existed.
type Outcome struct {
	Status           OutcomeStatus    `json:"status"`
	Reason           string           `json:"reason,omitempty"`
	Error            string           `json:"error,omitempty"`
	EndedAt          time.Time        `json:"ended_at"`
	ExhaustionBudget ExhaustionBudget `json:"exhaustion_budget,omitempty"`
	ExhaustionLimit  int              `json:"exhaustion_limit,omitempty"`
	Resumable        *bool            `json:"resumable,omitempty"`
}

type TerminalPacket struct {
	Kind                   PacketKind      `json:"kind"`
	Message                json.RawMessage `json:"message"`
	StructuredResult       json.RawMessage `json:"structured_result,omitempty"`
	StructuredResultValid  *bool           `json:"structured_result_valid,omitempty"`
	StructuredResultReason string          `json:"structured_result_reason,omitempty"`
	// StructuredResultSource names where StructuredResult came from (#3548),
	// so a client can tell a schema result from a no-schema capture without
	// matching the envelope's shape. Empty on packets recorded before the
	// field existed, where the client falls back to the shape heuristic.
	StructuredResultSource StructuredResultSource `json:"structured_result_source,omitempty"`
	Warnings               []string               `json:"warnings,omitempty"`
	Metadata               json.RawMessage        `json:"metadata,omitempty"`
}

type PendingDelivery struct {
	DeliveryID      string         `json:"delivery_id"`
	Generation      uint64         `json:"generation"`
	OwnerDelegateID string         `json:"owner_delegate_id,omitempty"`
	InlineOnly      bool           `json:"inline_only,omitempty"`
	Packet          TerminalPacket `json:"packet"`
}

// PendingAttention is one owed attention row, keyed by the AttentionID of the
// transcript turn that carries its rendered message. Rows are resolved by
// identity, in any order: a consumed report, a discarded stop row and an
// escalated fence all leave by their own id, never by queue position.
type PendingAttention struct {
	AttentionID string `json:"attention_id"`
	// Committed marks a row whose wake the controller published. A row a start
	// commit copies from the transcript is an uncommitted rider until its own
	// arm admits it, so the queue alone cannot tell a row that passed the
	// admission gate from one the generation merely carries.
	Committed bool `json:"committed,omitempty"`
	// HeldThrough is the settled generation whose user stop quieted this row.
	// A held row stays durably queued and keeps its presentation for a later
	// release, but it never raises NeedsAttention and no automatic drive
	// selects it. Zero means the row is presentable. A fresh committed wake or
	// an explicit send clears the hold; the stop that stamps it is the only
	// writer.
	HeldThrough uint64 `json:"held_through,omitempty"`
}
