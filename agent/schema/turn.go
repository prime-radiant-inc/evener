package schema

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// CommunicateNext values select what happens after a communicate call.
const (
	CommunicateNextSendAndEndTurn       = "send_and_end_turn"
	CommunicateNextSendAndAwaitAnswer   = "send_and_await_answer"
	CommunicateNextSendAndContinue      = "send_and_continue"
	CommunicateNextLogQuietlyAndEndTurn = "log_quietly_and_end_turn"
)

// NormalizeQuietNote collapses runs of whitespace into single spaces and trims
// leading and trailing whitespace without truncating the note.
func NormalizeQuietNote(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

// CommunicateNextValues lists all valid values of the communicate next enum.
var CommunicateNextValues = []string{
	CommunicateNextSendAndEndTurn,
	CommunicateNextSendAndContinue,
	CommunicateNextLogQuietlyAndEndTurn,
}

// CommunicateNextValuesWithAwaitAnswer lists every valid next value for a
// session with a human partner to ask: the base values plus
// send_and_await_answer, which ends the turn flagged for their answer.
var CommunicateNextValuesWithAwaitAnswer = slices.Insert(
	slices.Clone(CommunicateNextValues), 1, CommunicateNextSendAndAwaitAnswer,
)

// CommunicateArgsOutcome classifies a communicate tool call's arguments,
// resolving next (defaulting omitted/empty to send_and_end_turn) and
// historical end_turn values. ok is false when raw is empty or malformed JSON.
func CommunicateArgsOutcome(raw json.RawMessage) (endTurn, quiet, ok bool) {
	if len(raw) == 0 {
		return false, false, false
	}
	var args struct {
		Next    string `json:"next"`
		EndTurn *bool  `json:"end_turn"`
	}
	if json.Unmarshal(raw, &args) != nil {
		return false, false, false
	}
	switch strings.TrimSpace(args.Next) {
	case CommunicateNextLogQuietlyAndEndTurn:
		return false, true, true
	case CommunicateNextSendAndAwaitAnswer:
		return true, false, true
	case CommunicateNextSendAndContinue:
		return false, false, true
	case CommunicateNextSendAndEndTurn:
		return true, false, true
	case "":
		if args.EndTurn != nil {
			return *args.EndTurn, false, true
		}
		return true, false, true
	default:
		return false, false, true
	}
}

// CommunicateToolState records the tool verdict independently of display output.
type CommunicateToolState struct {
	Accepted        *bool  `json:"communicate_accepted,omitempty"`
	AwaitAnswer     *bool  `json:"communicate_await_answer,omitempty"`
	EndTurn         *bool  `json:"communicate_end_turn,omitempty"`
	Quiet           *bool  `json:"communicate_quiet,omitempty"`
	QuietNote       string `json:"communicate_quiet_note,omitempty"`
	QuietCommentary string `json:"communicate_quiet_commentary,omitempty"`
	BoundaryPending bool   `json:"communicate_boundary_pending,omitempty"`
}

// DecodeCommunicateToolState reads the persisted tool state.
func DecodeCommunicateToolState(raw json.RawMessage) (CommunicateToolState, bool) {
	var state CommunicateToolState
	err := json.Unmarshal(raw, &state)
	return state, err == nil
}

// IsQuiet reports whether the tool yielded without replying.
func (s CommunicateToolState) IsQuiet() bool {
	return s.Quiet != nil && *s.Quiet
}

// IsAwaitAnswer reports whether the tool call ended the turn waiting on a
// free-form human answer.
func (s CommunicateToolState) IsAwaitAnswer() bool {
	return s.AwaitAnswer != nil && *s.AwaitAnswer
}

// IsQuietCommunicateState reports typed evidence of a quiet yield.
func IsQuietCommunicateState(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	state, ok := DecodeCommunicateToolState(raw)
	return ok && state.IsQuiet()
}

// QuietCommunicateNote returns the normalized quiet note when raw records a
// quiet yield, or "" otherwise.
func QuietCommunicateNote(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	state, ok := DecodeCommunicateToolState(raw)
	if !ok || !state.IsQuiet() {
		return ""
	}
	return strings.TrimSpace(state.QuietNote)
}

// QuietCommunicateCommentary returns the assistant prose that accompanied a
// quiet yield when raw records one, or "" otherwise.
func QuietCommunicateCommentary(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	state, ok := DecodeCommunicateToolState(raw)
	if !ok || !state.IsQuiet() {
		return ""
	}
	return strings.TrimSpace(state.QuietCommentary)
}

// TurnKind identifies the category of a Turn in the Session history.
type TurnKind string

const (
	// TurnUserInput is a turn carrying input from the user.
	TurnUserInput TurnKind = "USER_INPUT"
	// TurnSteering is a turn carrying steering input from the user.
	TurnSteering TurnKind = "STEERING"
	// TurnAssistant is a turn carrying an assistant message.
	TurnAssistant TurnKind = "ASSISTANT"
	// TurnTool is a turn carrying tool output. Old transcripts may use this
	// kind (value "TOOL"); current code writes TurnToolResults instead.
	TurnTool TurnKind = "TOOL"
	// TurnToolResults is a turn carrying aggregated tool results from one round.
	TurnToolResults TurnKind = "TOOL_RESULTS" // Aggregated tool results from one round.
	// TurnSystem is a turn carrying a system message.
	TurnSystem TurnKind = "SYSTEM"
	// TurnCheckpoint is a turn carrying a deterministic checkpoint from compaction Layer 3.
	TurnCheckpoint TurnKind = "CHECKPOINT" // Deterministic checkpoint from compaction Layer 3.
	// TurnSummary is a turn carrying an LLM-generated summary from compaction Layer 4.
	TurnSummary TurnKind = "SUMMARY" // LLM-generated summary from compaction Layer 4.
	// TurnModelSwitch is a turn carrying a persisted marker for a successful
	// mid-session model switch. Presentational only: rendered as a
	// systemMessage item by both projection paths, and excluded from
	// expandHistory (never sent to the model).
	TurnModelSwitch TurnKind = "MODEL_SWITCH"
	// TurnFailure is a turn recording that the turn in progress failed
	// terminally — the diagnostic rides Turn.Error. Presentational only: like
	// TurnModelSwitch it is rendered as a systemMessage item by both
	// projection paths and excluded from expandHistory (never sent to the
	// model). Without it a failure existed only as a live event, so a reload
	// showed the prompt and no answer and read as a hang rather than a break.
	TurnFailure TurnKind = "TURN_FAILURE"
	// TurnHookCompleted is a turn recording that one plugin hook finished —
	// the detail rides Turn.Hook. Presentational only, exactly like
	// TurnModelSwitch and TurnFailure: rendered as a systemMessage item by
	// both projection paths and excluded from expandHistory, because a hook's
	// own bookkeeping is not conversation. Without it a hook exit existed
	// only as a live event, so the two Settings → Transcript hook-exit
	// toggles had nothing to act on for any session a reader came back to
	// (kata qm9y).
	TurnHookCompleted TurnKind = "HOOK_COMPLETED"
	// TurnEnvironment is a harness-injected environment-context update (cwd,
	// date, sandbox, git branch, resource pressure) rendered as a diff by
	// agent/envctx. Unlike the presentational kinds above it IS
	// model-bound: expandHistory passes its user-role message through, and
	// because it is only ever appended (never edited) it preserves
	// provider prompt caches. UIs render it as harness chrome, not user speech.
	TurnEnvironment TurnKind = "ENVIRONMENT"
	// TurnNotesContext is a harness-injected shared-notes snapshot (human and
	// agent whiteboards plus the session URL list). Like TurnEnvironment it IS
	// model-bound (except for agent-only tool-round self-echoes, which
	// expandHistory omits until compaction): expandHistory passes its user-role
	// message through, and it is only ever appended (never edited) so provider
	// prompt caches survive. UIs render it as harness chrome, not user speech.
	// The persisted note is the source of truth; each turn carries a fresh
	// projection of it.
	TurnNotesContext TurnKind = "NOTES_CONTEXT"
	// TurnMemoryContext carries one boundary's lower-trust memory news for
	// every scope, as one system notification.
	TurnMemoryContext TurnKind = "MEMORY_CONTEXT"
	// TurnAttentionResolution records the terminal disposition of one durable
	// attention item. Provider projection excludes it; generic presentation may
	// retain the marker while hiding its private metadata.
	TurnAttentionResolution TurnKind = "ATTENTION_RESOLUTION"

	// The kinds below are transcript only (see TranscriptOnly): they are
	// written to the transcript for the history projection and never enter a
	// session's in-memory history.

	// TurnCompletion records how an execution turn ended — the detail rides
	// Turn.Completion. It is the last entry of the turn's execution span.
	TurnCompletion TurnKind = "TURN_COMPLETION"
	// TurnReopen marks a turn that recovery reclaimed and runs again under
	// the same TurnID: the turn is open again until its next completion.
	TurnReopen TurnKind = "TURN_REOPEN"
	// TurnCommunicate records a communicate message at the moment it is
	// delivered — the detail rides Turn.Communicate.
	TurnCommunicate TurnKind = "COMMUNICATE"
	// TurnNotice records a presentational notice that is history rather than
	// an ephemeral live notice — the detail rides Turn.Notice.
	TurnNotice TurnKind = "NOTICE"
)

// TurnFormatIdentity is the entry format that carries persisted turn
// identity (TurnID, TurnKind and the other identity fields). An entry without
// it is a legacy entry, whose turn identity readers infer as they always have.
const TurnFormatIdentity = 1

// PublicTranscript reports whether entries of this kind appear in the public
// transcript, the one read_transcript and doctor transcript number turn by
// turn. Resolution markers carry no model/public content, and transcript-only
// entries exist for the history projection alone; both are omitted entirely so
// interleaved tool calls and results remain adjacent.
func (k TurnKind) PublicTranscript() bool {
	return k != TurnAttentionResolution && !k.TranscriptOnly()
}

// InPublicTranscript reports whether this turn occupies a position in the
// public transcript: the document read_transcript renders, the JSONL it emits,
// and the turn map doctor transcript numbers. It is PublicTranscript plus the
// per-entry exclusion that kind alone cannot express: a compaction fold copy
// (OriginalOrdinal set) repeats the entry its original already supplied, so it
// holds no position of its own. Every surface that numbers or selects public
// entries asks this one question, so the number two of them report for the
// same entry cannot drift apart.
func (t *Turn) InPublicTranscript() bool {
	return t.Kind.PublicTranscript() && t.OriginalOrdinal == nil
}

// TranscriptOnly reports whether entries of this kind are written to the
// transcript only. They never enter a session's in-memory history, resume
// skips them, and every other consumer of transcript entries skips them too:
// they exist for the history projection alone.
func (k TurnKind) TranscriptOnly() bool {
	switch k {
	case TurnCompletion, TurnReopen, TurnCommunicate, TurnNotice:
		return true
	default:
		return false
	}
}

// IsCompaction reports whether k marks a compaction: a resumed session's
// history starts at the last such turn, which stands in for everything before.
func (k TurnKind) IsCompaction() bool {
	return k == TurnCheckpoint || k == TurnSummary
}

// HarnessContext reports whether entries of this kind are context the harness
// projects into the model conversation rather than conversation a person or the
// model produced: model-bound, text-only user-role messages that are only ever
// appended. Consumers that pass conversation through, count it, or label it
// derive that set here rather than listing the kinds again.
func (k TurnKind) HarnessContext() bool {
	switch k {
	case TurnEnvironment, TurnNotesContext, TurnMemoryContext:
		return true
	default:
		return false
	}
}

// TurnSpanKind is the kind of turn an entry opens. It is persisted on the
// first entry of each turn only.
type TurnSpanKind string

const (
	// TurnSpanExecution is a real run of the model.
	TurnSpanExecution TurnSpanKind = "execution"
	// TurnSpanGap holds standalone entries recorded between executions.
	TurnSpanGap TurnSpanKind = "gap"
	// TurnSpanDelivery holds one entry delivered while no execution ran, or
	// written by a writer with no session.
	TurnSpanDelivery TurnSpanKind = "delivery"
	// TurnSpanPrelude holds a fresh session's startup entries, before its
	// first execution.
	TurnSpanPrelude TurnSpanKind = "prelude"
)

// TurnCompletionStatus is how an execution turn ended.
type TurnCompletionStatus string

// The statuses an execution turn ends with.
const (
	TurnCompleted   TurnCompletionStatus = "completed"
	TurnFailed      TurnCompletionStatus = "failed"
	TurnInterrupted TurnCompletionStatus = "interrupted"
)

// TurnCompletionInfo is the persisted end of an execution turn.
type TurnCompletionInfo struct {
	Status      TurnCompletionStatus `json:"status"`
	CompletedAt time.Time            `json:"completed_at"`
	DurationMS  int64                `json:"duration_ms"`
	// Acceptance of an explicit reply deferred until Stop hooks settled.
	AcceptedCommunicateCallID string  `json:"accepted_communicate_call_id,omitempty"`
	ReplacementReply          *string `json:"replacement_reply,omitempty"`
}

// CommunicateInfo is the persisted form of one delivered communicate message.
// It mirrors events.CommunicateData deliberately rather than reusing it: this
// shape is persisted transcript data and must stay stable on its own.
type CommunicateInfo struct {
	CallID      string `json:"call_id,omitempty"`
	EndTurn     bool   `json:"end_turn"`
	AwaitAnswer bool   `json:"await_answer,omitempty"`
	Message     string `json:"message"`
	// EndReason is retained for replay of historical communicate entries.
	EndReason string `json:"end_reason,omitempty"`
}

// NoticeKind names a presentational notice.
type NoticeKind string

// The presentational notices, named as the live notices they replace.
const (
	NoticeToolRepair     NoticeKind = "tool_repair"
	NoticeGoalEnded      NoticeKind = "goal_ended"
	NoticeTurnLimit      NoticeKind = "turn_limit"
	NoticeSkillActivated NoticeKind = "skill_activated"
	// NoticeApprovalDecision records a human's Allow or Deny on a sandbox
	// escalation (S16). It has no live notice of its own: the escalation's
	// card is the live form, and this is its history.
	NoticeApprovalDecision NoticeKind = "approval_decision"
)

// NoticeInfo is a persisted presentational notice: its kind and exactly one
// payload. Each payload mirrors the live event's data field for field, for
// the same reason HookInfo mirrors its event.
type NoticeInfo struct {
	Actor          SessionActor          `json:"actor,omitzero"`
	Kind           NoticeKind            `json:"kind"`
	ToolRepair     *ToolRepairNotice     `json:"tool_repair,omitempty"`
	GoalEnded      *GoalEndedNotice      `json:"goal_ended,omitempty"`
	TurnLimit      *TurnLimitNotice      `json:"turn_limit,omitempty"`
	SkillActivated *SkillActivatedNotice `json:"skill_activated,omitempty"`
	// ApprovalDecision rides a NoticeApprovalDecision notice.
	ApprovalDecision *ApprovalDecisionNotice `json:"approval_decision,omitempty"`
}

// Validate enforces NoticeInfo's own doc contract: exactly one of the payload
// fields is set, and it matches Kind. Nothing else enforces this; the read
// side (internal/apptranscript/notice.go's noticeAnnouncement) drops a
// mismatch silently rather than erroring, so the write side must refuse to
// record one in the first place.
func (n NoticeInfo) Validate() error {
	matched := false
	count := 0
	for kind, present := range map[NoticeKind]bool{
		NoticeToolRepair:       n.ToolRepair != nil,
		NoticeGoalEnded:        n.GoalEnded != nil,
		NoticeTurnLimit:        n.TurnLimit != nil,
		NoticeSkillActivated:   n.SkillActivated != nil,
		NoticeApprovalDecision: n.ApprovalDecision != nil,
	} {
		if !present {
			continue
		}
		count++
		if kind == n.Kind {
			matched = true
		}
	}
	switch {
	case count == 0:
		return fmt.Errorf("notice kind %q has no payload", n.Kind)
	case count > 1:
		return fmt.Errorf("notice kind %q has %d payloads, want exactly one", n.Kind, count)
	case !matched:
		return fmt.Errorf("notice kind %q does not match its payload", n.Kind)
	}
	return nil
}

// ToolRepairNotice mirrors events.ToolCallRepairedData.
type ToolRepairNotice struct {
	ToolName string   `json:"tool_name"`
	CallID   string   `json:"call_id"`
	Changes  []string `json:"changes"`
}

// GoalEndedNotice mirrors events.GoalEndedData.
type GoalEndedNotice struct {
	Status     string `json:"status"`
	Reason     string `json:"reason,omitempty"`
	Iterations int    `json:"iterations"`
}

// TurnLimitNotice mirrors events.TurnLimitData.
type TurnLimitNotice struct {
	MaxTurns              int `json:"max_turns,omitempty"`
	MaxToolRoundsPerInput int `json:"max_tool_rounds_per_input,omitempty"`
}

// ApprovalDecisionNotice is a human's decision on one sandbox escalation: the
// escalation it answered, whether it was allowed, and what the card asked
// about (the denied tool, the card's kind and the path). It carries what the
// card showed and nothing else, never file contents.
type ApprovalDecisionNotice struct {
	EscalationID string `json:"escalation_id"`
	Approved     bool   `json:"approved"`
	Tool         string `json:"tool"`
	Kind         string `json:"kind"`
	DeniedPath   string `json:"denied_path"`
}

// SessionActor is transcript persistence metadata, separate from its AppWire
// projection. An agent actor's AgentRef and AgentSessionID name the session
// that assigned this session's opening task.
type SessionActor struct {
	Kind           string `json:"kind"`
	ManagerRef     string `json:"manager_ref,omitempty"`
	ProjectManager bool   `json:"project_manager,omitempty"`
	AgentRef       string `json:"agent_ref,omitempty"`
	AgentSessionID string `json:"agent_session_id,omitempty"`
}

// SkillActivatedNotice mirrors events.SkillActivatedData.
type SkillActivatedNotice struct {
	Name string `json:"name"`
}

// AttentionResolutionInfo identifies one durable attention item and its
// terminal disposition. The resolution is append-only so cold reconciliation
// can repeat safely after a crash.
type AttentionResolutionInfo struct {
	AttentionID      string `json:"attention_id"`
	Disposition      string `json:"disposition"`
	ResumeGeneration uint64 `json:"resume_generation,omitempty"`
}

// DelegateDeliveryCommit records which exact tool call durably received one
// delegate delivery on this tool-result turn. One call may receive several in
// its turn (a delegate_send wait carrying earlier results ahead of its own).
// It is private persistence metadata, not model content.
type DelegateDeliveryCommit struct {
	ToolCallID string `json:"tool_call_id"`
	DeliveryID string `json:"delivery_id"`
}

// CodeCalls is a slice of CodeCallEvidence stored via pointer on Turn so
// non-code-mode turns carry an 8-byte pointer instead of a 24-byte slice header.
type CodeCalls []CodeCallEvidence

// NewCodeCalls returns a pointer to a deep-copied non-empty CodeCalls slice,
// or nil when entries is empty.
func NewCodeCalls(entries []CodeCallEvidence) *CodeCalls {
	if len(entries) == 0 {
		return nil
	}
	c := CodeCalls(CloneCodeCallEvidences(entries))
	return &c
}

// Slice returns the underlying CodeCallEvidence slice, or nil for a nil receiver.
func (c *CodeCalls) Slice() []CodeCallEvidence {
	if c == nil {
		return nil
	}
	return *c
}

// Clone returns an independently mutable deep copy, or nil when empty.
func (c *CodeCalls) Clone() *CodeCalls {
	if c == nil || len(*c) == 0 {
		return nil
	}
	return NewCodeCalls(*c)
}

// CodeCallEvidence records structured execution provenance for one run_code
// tool call on its owning TurnToolResults entry.
type CodeCallEvidence struct {
	OuterCallID       string                `json:"outer_call_id"`
	ResultOrdinal     int                   `json:"result_ordinal"`
	CellID            string                `json:"cell_id,omitempty"`
	WorkspaceGenID    string                `json:"workspace_gen_id,omitempty"`
	DurationMS        int64                 `json:"duration_ms,omitempty"`
	Status            string                `json:"status,omitempty"`
	WorkspaceManifest string                `json:"workspace_manifest,omitempty"`
	Phases            []CodePhaseRecord     `json:"phases,omitempty"`
	ToolCalls         []CodeToolCallRecord  `json:"tool_calls,omitempty"`
	LLMCalls          []CodeLLMCallRecord   `json:"llm_calls,omitempty"`
	AgentCalls        []CodeAgentCallRecord `json:"agent_calls,omitempty"`
	OmittedCalls      int                   `json:"omitted_calls,omitempty"`
}

// Clone returns an independently mutable copy of CodeCallEvidence.
func (e CodeCallEvidence) Clone() CodeCallEvidence {
	out := e
	out.Phases = append([]CodePhaseRecord(nil), e.Phases...)
	out.ToolCalls = append([]CodeToolCallRecord(nil), e.ToolCalls...)
	out.LLMCalls = append([]CodeLLMCallRecord(nil), e.LLMCalls...)
	out.AgentCalls = append([]CodeAgentCallRecord(nil), e.AgentCalls...)
	return out
}

// CloneCodeCallEvidences deep-copies a slice of CodeCallEvidence records.
func CloneCodeCallEvidences(src []CodeCallEvidence) []CodeCallEvidence {
	if len(src) == 0 {
		return nil
	}
	out := make([]CodeCallEvidence, len(src))
	for i := range src {
		out[i] = src[i].Clone()
	}
	return out
}

// CodePhaseRecord records one named phase transition emitted by a code cell.
type CodePhaseRecord struct {
	Phase       string `json:"phase"`
	TimestampMS int64  `json:"timestamp_ms"`
}

// CodeToolCallRecord records one nested host tool call issued from inside a code cell.
type CodeToolCallRecord struct {
	CallID         string `json:"call_id,omitempty"`
	Tool           string `json:"tool"`
	Intent         string `json:"intent,omitempty"`
	Phase          string `json:"phase,omitempty"`
	ArgsPreview    string `json:"args_preview,omitempty"`
	OK             bool   `json:"ok"`
	DurationMS     int64  `json:"duration_ms,omitempty"`
	ErrorCode      string `json:"error_code,omitempty"`
	LaunchedHandle string `json:"launched_handle,omitempty"`
}

// CodeLLMCallRecord records one sub-LM query issued from inside a code cell.
type CodeLLMCallRecord struct {
	QueryID          string `json:"query_id,omitempty"`
	AttemptGroupID   string `json:"attempt_group_id,omitempty"`
	Intent           string `json:"intent,omitempty"`
	Phase            string `json:"phase,omitempty"`
	RequestedRoute   string `json:"requested_route,omitempty"`
	ActualRoute      string `json:"actual_route,omitempty"`
	InputTokens      int    `json:"input_tokens,omitempty"`
	OutputTokens     int    `json:"output_tokens,omitempty"`
	CacheReadTokens  int    `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int    `json:"cache_write_tokens,omitempty"`
	ReasoningTokens  int    `json:"reasoning_tokens,omitempty"`
	TotalTokens      int    `json:"total_tokens,omitempty"`
	DurationMS       int64  `json:"duration_ms,omitempty"`
	Status           string `json:"status,omitempty"`
	Error            string `json:"error,omitempty"`
}

// CodeAgentCallRecord records one nested delegate spawn or wait issued from inside a code cell.
type CodeAgentCallRecord struct {
	DelegateID     string `json:"delegate_id,omitempty"`
	ChildSessionID string `json:"child_session_id,omitempty"`
	AgentType      string `json:"agent_type,omitempty"`
	Model          string `json:"model,omitempty"`
	Intent         string `json:"intent,omitempty"`
	Phase          string `json:"phase,omitempty"`
	Status         string `json:"status,omitempty"`
	TranscriptRef  string `json:"transcript_ref,omitempty"`
	Worktree       string `json:"worktree,omitempty"`
	DurationMS     int64  `json:"duration_ms,omitempty"`
	Mutated        bool   `json:"mutated,omitempty"`
}

// HookInfo is the persisted detail of one completed hook: the same fields the
// live events.HookEndData carries, so a reloaded transcript describes the hook
// exactly as the live session did rather than in a poorer summary of it.
//
// It mirrors the event payload deliberately rather than reusing it: this shape
// is persisted transcript data and must stay stable independently of the
// event's evolution.
type HookInfo struct {
	Event      string `json:"event,omitempty"`
	HookType   string `json:"hook_type,omitempty"`
	Matcher    string `json:"matcher,omitempty"`
	PluginName string `json:"plugin_name,omitempty"`
	// ExitCode is the hook process's own exit status. It is deliberately NOT
	// omitempty: exit 0 is the single most common value and the meaningful
	// one for "Hook exits (normal only)", so a clean hook must persist as a
	// present zero rather than as an absent field a reader cannot distinguish
	// from "no code was recorded".
	ExitCode   int   `json:"exit_code"`
	DurationMS int64 `json:"duration_ms,omitempty"`
}

// Announcement renders the one-line summary a reader sees for this hook. It
// lives here, on the persisted shape, so the live projector and the reloaded
// transcript build the identical sentence: a returning reader who was shown a
// differently-worded line than the watching one saw would be a smaller
// version of the divergence kata qm9y is about.
func (h HookInfo) Announcement() string {
	label := strings.TrimSpace(h.Event)
	if label == "" {
		label = "hook"
	}
	parts := []string{label + " hook"}
	for _, field := range []string{h.PluginName, h.Matcher, h.HookType} {
		if v := strings.TrimSpace(field); v != "" {
			parts = append(parts, v)
		}
	}
	parts = append(parts, fmt.Sprintf("exit %d", h.ExitCode))
	return strings.Join(parts, " ")
}

// TurnFailureInfo is the persisted diagnostic of a failed turn: the same
// message/source/title/hint/cause a live client receives on the error event,
// so a reloaded transcript describes the failure exactly as the live session
// did rather than in a poorer summary of it.
type TurnFailureInfo struct {
	Message string `json:"message"`
	Source  string `json:"source,omitempty"`
	Title   string `json:"title,omitempty"`
	Hint    string `json:"hint,omitempty"`
	// Cause is an optional structured classifier so readers can typed-branch
	// instead of substring-matching Message. Nil means the failure source is
	// unknown.
	Cause *TurnFailureCause `json:"cause,omitempty"`
	// SteeringCarrier marks the TurnFailure shapes that are ALSO a resolution
	// boundary: a steering carrier turn whose acceptance already cleared
	// askPending before it recorded nothing else useful. Two shapes set it:
	//   - the carrier's own steer failed to append, so it recorded nothing
	//     else at all — no TurnSteering, no TurnUserInput, nothing
	//     (agent/session_lifecycle.go's acceptSteeringCarrierInput,
	//     carrierSteerUndelivered).
	//   - the carrier's claimed steer failed its skill-selection prepare
	//     (agent/session_queue.go's recordFailedSteeringSelection, when the
	//     failing steer is the one the carrier claim is draining).
	// Both read the turn's mere ACCEPTANCE as having already cleared
	// askPending unconditionally on entry, before its steer ever tried to
	// land (processOneInput's "Pending asks resolve with this accepted turn")
	// — but ONLY when the claimed steer itself answers the ask
	// (steeringCarrierClaimAnswersAsk, agent/session_tools_ask.go): a
	// human-note carrier's entry clear is skipped, so its own failure
	// (either shape) leaves this false and askPending stays live-pending.
	//
	// turnResolvesAskBoundary (agent/session_tools_ask.go) reads this flag as
	// a resolution boundary for deriveRestoredAskPending/deriveRestoredState,
	// so a restore agrees with the live session on whether this failure left
	// askPending live-pending.
	SteeringCarrier bool `json:"steering_carrier,omitempty"`
}

// TurnFailureCause is the structured root cause of a failed turn. It mirrors
// the event-side cause deliberately rather than reusing it: this shape is
// persisted transcript data, and must stay stable independently of the event
// payload's evolution.
type TurnFailureCause struct {
	Kind     string `json:"kind"`
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	Status   int    `json:"status,omitempty"`
}

// ModelSwitchInfo records the resolved provider instances and model IDs on
// either side of a successful model switch. These are configuration identities,
// not model aliases reported by a provider response.
type ModelSwitchInfo struct {
	OldProvider string `json:"old_provider"`
	OldModel    string `json:"old_model"`
	NewProvider string `json:"new_provider"`
	NewModel    string `json:"new_model"`
	// ContextWindow is the window the session budgets against after the
	// switch (the assumed window when the new model's is unknown), and
	// ContextWindowSource says where it came from.
	ContextWindow       int    `json:"context_window,omitempty"`
	ContextWindowSource string `json:"context_window_source,omitempty"`
}

// GoalContinuationInfo keeps the human-facing notice separate from the full
// continuation input in Message, which remains available to resumed models.
type GoalContinuationInfo struct {
	Text string `json:"text"`
}

// AskResolution is the admission-time pending set consumed by a fenced answer.
// A nil carrier on a turn preserves legacy whole-set resolution semantics.
type AskResolution struct {
	Calls       []appwire.PendingAskCall `json:"calls"`
	LegacyCount int                      `json:"legacy_count"`
}

// AttachedFile describes one user attachment materialized into the session
// scratch's uploads directory. It never carries raw bytes: Path names the
// durable file and SHA/Size let a later reader verify it without opening it
// on the transcript path.
type AttachedFile struct {
	Name      string `json:"name"`
	MediaType string `json:"media_type,omitempty"`
	Size      int64  `json:"size"`
	SHA       string `json:"sha,omitempty"`
	Path      string `json:"path,omitempty"`
	Marker    int    `json:"marker,omitempty"`
}

// TurnStored is the byte range of the transcript line a turn's persisted
// form was written as. It is provenance, not a guess: the range is the licence
// to re-read that turn's dropped payload bytes.
type TurnStored struct {
	Offset int64
	Length int64
}

// TurnBodyStub is the priced residue a turn holds after its payload bytes are
// dropped. Parts is target-independent because only text and non-media tool
// results are stubbable.
type TurnBodyStub struct {
	Parts llm.TokenParts
}

// Turn is the Session's typed history item. Steering turns are kept distinct for observability,
// but are converted to user-role messages when building the LLM request.
// Fields MUST stay declared in alphabetical JSON-key order: the public
// line projection (agent's publicTranscriptLine) re-marshals the turn
// through string-keyed maps, which sort keys alphabetically, and relies
// on this struct's field order matching that sort so a projected line
// stays byte-identical to the persisted one.
// TestReadSessionTranscriptExpansionLosslesslyReturnsEverySemanticTurn
// pins the round trip. attention_id, attention_resolution, and
// delegate_delivery_commits are deleted by the projection rather than
// projected, so turns carrying them are not byte-identical by design;
// they stay sorted here too so a future key lands in one obvious place.
type Turn struct {
	// AcceptedReply identifies bare assistant prose, or a Stop hook replacement,
	// that settled the execution as a visible final reply.
	AcceptedReply bool          `json:"accepted_reply,omitempty"`
	Actor         *SessionActor `json:"actor,omitempty"`
	// AnswerToTurnIDs names the pending question executions resolved by this
	// accepted input. Missing evidence never establishes continuation.
	AnswerToTurnIDs []string       `json:"answer_to_turn_ids,omitempty"`
	AskResolution   *AskResolution `json:"ask_resolution,omitempty"`
	AttemptGroupID  string         `json:"attempt_group_id,omitempty"`
	// AttentionID identifies steering that requires durable terminal cleanup.
	// It is empty for ordinary steering and all non-steering turns.
	AttentionID string `json:"attention_id,omitempty"`
	// AttentionResolution is set only on TurnAttentionResolution turns.
	AttentionResolution *AttentionResolutionInfo `json:"attention_resolution,omitempty"`
	Authorship          *TranscriptAuthorship    `json:"authorship,omitempty"`
	// CausalKnown distinguishes a newly recorded, known-empty origin from an
	// unstamped older entry whose ancestry is unknown. Do not infer one from nil.
	Causal      *provenance.Causal `json:"causal,omitempty"`
	CausalKnown bool               `json:"causal_known,omitempty"`
	// ClientMutationID identifies retry-safe client-authored input. StableTurnID
	// preserves the logical turn identity across live events and transcript
	// recovery for both client input and daemon goal continuations.
	ClientMutationID string              `json:"client_mutation_id,omitempty"`
	CodeCalls        *CodeCalls          `json:"code_calls,omitempty"`
	CommandInput     *CommandInputRecord `json:"command_input,omitempty"`
	// Communicate carries a delivered message on TurnCommunicate entries.
	Communicate *CommunicateInfo `json:"communicate,omitempty"`
	// Completion carries how an execution ended on TurnCompletion entries.
	Completion              *TurnCompletionInfo           `json:"completion,omitempty"`
	ConversationCoverageRef string                        `json:"conversation_coverage_ref,omitempty"`
	ConversationFrontier    *ConversationFrontier         `json:"conversation_frontier,omitempty"`
	ConversationInputIDs    []string                      `json:"conversation_input_ids,omitempty"`
	ConversationProvenance  *ConversationOutputProvenance `json:"conversation_provenance,omitempty"`
	DelegateDeliveryCommits []DelegateDeliveryCommit      `json:"delegate_delivery_commits,omitempty"`
	// Error carries the diagnostic of a terminally failed turn. Set only on
	// TurnFailure turns; nil everywhere else.
	Error *TurnFailureInfo `json:"error,omitempty"`
	// Files describes the user attachments materialized for this input. It is
	// metadata only; the bytes live in Path.
	Files []AttachedFile `json:"files,omitempty"`
	// Format is the entry's format: TurnFormatIdentity on every entry that
	// carries persisted turn identity, zero on legacy entries. Readers branch
	// on it rather than on which identity fields happen to be present.
	Format int `json:"format,omitempty"`
	// GoalContinuation marks goal-engine steering that opens a fresh logical
	// turn and displays a compact notice rather than its model instructions.
	GoalContinuation *GoalContinuationInfo `json:"goal_continuation,omitempty"`
	// Hook carries the detail of one completed plugin hook. Set only on
	// TurnHookCompleted turns; nil everywhere else.
	Hook    *HookInfo   `json:"hook,omitempty"`
	Kind    TurnKind    `json:"kind"`    // category of this history item
	Message llm.Message `json:"message"` // the underlying LLM message
	// Model is the configured model the session was using when the entry was
	// recorded, so cost can be computed from the entry's usage alone.
	Model string `json:"model,omitempty"`
	// ModelSwitch carries resolved identities on TurnModelSwitch turns.
	ModelSwitch *ModelSwitchInfo `json:"model_switch,omitempty"`
	// Notice carries a presentational notice on TurnNotice entries.
	Notice *NoticeInfo `json:"notice,omitempty"`
	// OriginalOrdinal is set on a copy a compaction fold re-appends after its
	// markers: the entry ordinal of the entry it copies. Copies are model
	// history for resume, and are neither projected nor announced.
	OriginalOrdinal *uint64 `json:"original_ordinal,omitempty"`
	// OwningTurnID identifies the logical turn that owns an ordinary steering
	// entry. It differs from StableTurnID, which identifies the client mutation.
	OwningTurnID string `json:"owning_turn_id,omitempty"`
	// QuietCompanion identifies an assistant response whose prose accompanied a
	// quiet communicate call in the same round. The prose is hidden from the
	// chat transcript, which shows the quiet yield notice instead.
	QuietCompanion bool `json:"quiet_companion,omitempty"`
	// QuietYield identifies a bare assistant response that parked the turn
	// quietly while wakeable work remained live or after a wake needing no reply.
	QuietYield bool `json:"quiet_yield,omitempty"`
	// ResponseContextBoundary names the context boundary the request that
	// produced this assistant turn was planned against: the latest checkpoint
	// or summary turn at planning time, or "none" when history held none. It is
	// empty on turns recorded before the field existed, which continuation
	// eligibility leaves unchecked.
	ResponseContextBoundary string `json:"response_context_boundary,omitempty"`
	ResponseContextMarker   string `json:"response_context_marker,omitempty"`
	ResponseEndpoint        string `json:"response_endpoint,omitempty"`
	ResponseEndpointFamily  string `json:"response_endpoint_family,omitempty"`
	// ResponseFinishReason is the normalized provider finish reason
	// (llm.Response.Finish.Reason) from the response that produced this turn.
	// It is set on assistant turns and on a TURN_FAILURE that reports empty
	// response exhaustion. Empty on turns recorded before the field existed
	// and whenever no finish reason was reported.
	ResponseFinishReason string `json:"response_finish_reason,omitempty"`
	// ResponseID is the provider's response identifier (from llm.Response.ID),
	// recorded on assistant turns and surfaced in ATIF trajectory export.
	ResponseID                      string `json:"response_id,omitempty"`
	ResponseIDHash                  string `json:"response_id_hash,omitempty"`
	ResponseModel                   string `json:"response_model,omitempty"`
	ResponseProtocol                string `json:"response_protocol,omitempty"`
	ResponseProvider                string `json:"response_provider,omitempty"`
	ResponseRequestFingerprint      string `json:"response_request_fingerprint,omitempty"`
	ResponseRequestModel            string `json:"response_request_model,omitempty"`
	ResponseStorageScopeFingerprint string `json:"response_storage_scope_fingerprint,omitempty"`
	// ResultToolName identifies communicate when advertised under a custom name.
	ResultToolName string `json:"result_tool_name,omitempty"`
	// RoundID names the model round an ASSISTANT entry (including a salvage
	// entry) records: every request from the round's first attempt up to the
	// first recorded ASSISTANT entry shares it.
	RoundID string `json:"round_id,omitempty"`
	// SkillState carries explicit typed operation records, not inferred history.
	SkillState   *SkillTurnState `json:"skill_state,omitempty"`
	StableTurnID string          `json:"stable_turn_id,omitempty"`
	// SteeringKind records what a TurnSteering entry was (events.SteeringKind*),
	// so a reloaded transcript labels a steer the same way the live path did.
	SteeringKind string `json:"steering_kind,omitempty"`
	// SteeringSource records the provenance of a TurnSteering entry:
	// "user" for human-sent steering (the UI steer action or queued user
	// input drained as steering), empty for daemon/system nudges. Persisted
	// so replay/hydration can render user steering as user speech
	// (issue #24). Empty on non-steering turns.
	SteeringSource string    `json:"steering_source,omitempty"`
	Timestamp      time.Time `json:"timestamp"` // when the turn was recorded (UTC)
	// TurnID is the turn this entry belongs to: turn_m<N> for a
	// client-mutation turn, turn_system for the prelude, t_<id> otherwise.
	// Unlike StableTurnID it is set on every entry that carries identity.
	TurnID string `json:"turn_id,omitempty"`
	// TurnKind is set on the first entry of each turn only.
	TurnKind TurnSpanKind `json:"turn_kind,omitempty"`
	// Usage carries the token-usage stats reported by the provider; set only on
	// assistant turns.
	Usage                    llm.Usage                         `json:"usage"`
	VoicePresentation        *appwire.VoicePresentationContext `json:"voice_presentation,omitempty"`
	VoicePresentationInputID string                            `json:"voice_presentation_input_id,omitempty"`

	// Stored and BodyStub are daemon-side resident-history state, never
	// transcript or projection data: the durable file stays the authority.
	Stored   *TurnStored   `json:"-"`
	BodyStub *TurnBodyStub `json:"-"`
}

// NewTurn creates a Turn with the current UTC time.
func NewTurn(kind TurnKind, msg llm.Message) Turn {
	return Turn{Kind: kind, Message: msg, Timestamp: time.Now().UTC()}
}
