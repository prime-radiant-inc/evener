package events

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// Typed event payload structs. JSON tags match the map keys used previously.

// ExecutionFrontier is one atomic recorded-execution stamp. Sequence orders
// installs within one runtime registration, never across runtimes or on wire.
type ExecutionFrontier struct {
	TurnID   string `json:"turn_id,omitempty"`
	Sequence uint64 `json:"-"`
}

// SessionStartData is the payload for an EventSessionStart event.
type SessionStartData struct {
	WorkingDir        string `json:"working_dir,omitempty"`
	Profile           string `json:"profile"`
	Model             string `json:"model"`
	Restored          bool   `json:"restored,omitempty"`
	Turns             int    `json:"turns,omitempty"`
	LastInputTokens   int    `json:"last_input_tokens,omitempty"`
	ContextWindowSize int    `json:"context_window_size,omitempty"`
	// TranscriptEntries is the number of entries already persisted in the
	// transcript at the moment this event fires (0 for a fresh session, whose
	// transcript is empty at SessionStart). A live-event consumer that also
	// projects turn ids from a cold read of the same transcript (kata eptj:
	// internal/apptranscript numbers turn_N by entry index) must seed its own
	// turn counter at or above this value on Restored, or its first live turn
	// mints an id the reload path already assigned to a persisted entry.
	TranscriptEntries int `json:"transcript_entries,omitempty"`
	// State is the session's state at the moment SessionStart fires, carried
	// so a restored session's re-derived state (a completed, unanswered
	// ask_user call at the transcript tail rests "awaiting"; see
	// agent.SessionAwaiting) reaches the wire instead of an assumed idle. A
	// fresh session always starts idle and leaves this empty; downstream
	// consumers already default an empty/unrecognized value to idle.
	State                   string               `json:"state,omitempty"`
	CurrentWork             *CurrentWorkSeedData `json:"current_work,omitempty"`
	TaskStoreOwnerSessionID string               `json:"task_store_owner_session_id,omitempty"`
	LatestExecutionTurnID   string               `json:"latest_execution_turn_id,omitempty"`
	// ACPHarness names the foreign ACP harness that owns this session. It is
	// set only for a hosted ACP child, whose row is not a native profile.
	ACPHarness string `json:"acp_harness,omitempty"`
	// Sandbox and SandboxNet are the sandbox request the session started
	// under, as its configuration persists it: the mode name (empty is off)
	// and the network decision (nil is the default, on). A subagent's thread
	// reports them as its access (S15).
	Sandbox    string `json:"sandbox,omitempty"`
	SandboxNet *bool  `json:"sandbox_net,omitempty"`
	// Tools is a subagent's registered tool inventory at session start. Root
	// sessions read their inventory from the envelope, so only subagents carry
	// it here; the descendant's event-shaped thread projection has no other
	// source. Empty for sessions whose event predates the field.
	Tools []appwire.EvenerToolInfo `json:"tools,omitempty"`
	// TaskPublicationEpoch identifies the process-local TaskStore incarnation;
	// TaskPublicationRevision orders its snapshots. Both are in-process routing
	// metadata and never enter event JSON.
	TaskPublicationEpoch    uint64 `json:"-"`
	TaskPublicationRevision uint64 `json:"-"`
	// LatestExecutionSequence is the internal half of LatestExecutionTurnID's
	// atomic stamp, used only by the descendant install fence.
	LatestExecutionSequence uint64 `json:"-"`
}

// CurrentWorkSeedData is the self-contained task and goal state carried at
// session start. A nil seed means unknown; within a present seed, nil Goal is
// an authoritative clear and nil Tasks means task state is unavailable.
type CurrentWorkSeedData struct {
	Tasks *TaskStateData `json:"tasks,omitempty"`
	Goal  *GoalStateData `json:"goal"`
}

// SessionEndData is the payload for an EventSessionEnd event.
type SessionEndData struct {
	Reason string `json:"reason"`
	State  string `json:"state,omitempty"`
	Turns  int    `json:"turns,omitempty"`
	// Interrupted is true when the input was aborted via the interrupt
	// signal (POST /interrupt or TurnInterrupt RPC). When set, the
	// session remains alive (State="idle") but the active turn was cut
	// short; the appwire projection maps this to a "canceled" turn
	// status while the thread status stays idle.
	Interrupted bool `json:"interrupted,omitempty"`
}

// UserInputData is the payload for an EventUserInput event.
type UserInputData struct {
	Text             string           `json:"text"`
	Images           []UserInputImage `json:"images,omitempty"`
	Files            []UserInputFile  `json:"files,omitempty"`
	ClientMutationID string           `json:"client_mutation_id,omitempty"`
	StableTurnID     string           `json:"stable_turn_id,omitempty"`
	// Turn is the 1-based transcript entry index for this USER_INPUT turn.
	// The hub renderer uses it for turn-targeted operations such as fork.
	Turn int `json:"turn,omitempty"`
}

// UserInputImage carries enough metadata for the UI to render a thumbnail.
// MediaType is e.g. "image/png"; Data is the raw bytes (JSON un/marshals as
// base64); Name is the original filename when known.
type UserInputImage struct {
	MediaType string `json:"media_type"`
	Data      []byte `json:"data,omitempty"`
	Name      string `json:"name,omitempty"`
}

// UserInputFile carries one materialized attachment's metadata beside the
// prose on a user-input event, so hook and diagnostic consumers can name the
// files without reading their bytes.
type UserInputFile struct {
	Name      string `json:"name"`
	MediaType string `json:"media_type,omitempty"`
	Size      int64  `json:"size"`
	SHA       string `json:"sha,omitempty"`
	Path      string `json:"path,omitempty"`
	Marker    int    `json:"marker,omitempty"`
}

// AssistantTextStartData is the payload for an EventAssistantTextStart event.
type AssistantTextStartData struct {
	Model string `json:"model"`
}

// AssistantTextDeltaData is the payload for an EventAssistantTextDelta event.
type AssistantTextDeltaData struct {
	Delta string `json:"delta"`
}

// AssistantTextResetData is the payload for an EventAssistantTextReset event.
// It carries no fields: the reset always targets the active turn's in-progress
// assistant message, which consumers already track.
type AssistantTextResetData struct{}

// CommunicatePreviewStartData opens a provisional communicate item scoped to a
// single tool call. It is only committed by the matching successful call.
type CommunicatePreviewStartData struct {
	Authorship *schema.TranscriptAuthorship `json:"authorship,omitempty"`
	CallID     string                       `json:"call_id"`
}

// CommunicatePreviewDeltaData carries text for a provisional communicate item.
type CommunicatePreviewDeltaData struct {
	CallID string `json:"call_id"`
	Delta  string `json:"delta"`
}

// CommunicatePreviewResetData discards a provisional communicate item.
// Quiet is true when the call turned out to be a quiet yield and only that
// preview should be retired without discarding the attempt's other live work.
type CommunicatePreviewResetData struct {
	CallID string `json:"call_id"`
	Quiet  bool   `json:"quiet,omitempty"`
}

// ModelRetryData is the payload for an EventModelRetry event: a model call
// failed with a retryable error and will be tried again after DelayMS.
//
// Attempt counts retries, so the first retry is 1; MaxAttempts is the whole
// budget including the initial try (MaxRetries+1), which makes "attempt 9 of
// 11" renderable without the consumer knowing the policy. ErrorClass and
// StatusCode carry why, so a reader can tell a rate limit from a 503. Message
// is the provider's own text, already sanitized of credentials by the llm
// error types.
//
// AttemptCap is the honest denominator: MaxAttempts (the full policy budget)
// until the current retry group has a consume-phase failure, then the
// early-stop bound the streak rule will actually enforce. Rendering
// MaxAttempts once that has happened promises retries the early-stop rule
// won't spend. Both are zero when the failure is a rate limit the policy
// retries against a wall-clock budget instead of an attempt count; consumers
// should render the bare attempt number in that case. GroupElapsedMS is
// wall-clock time since the retry group's
// first attempt (one model call, spanning every retry within it), so a
// client can render how long the current call has been running rather than
// just an attempt count.
//
// WaitStartedAt and ResumesAt name a usage-limit wait, never an ordinary
// retry: the wait's identity (a strictly increasing session-local
// sequence, not a wall-clock instant — a later wait of the same turn
// always compares greater) and the absolute epoch-ms instant the call
// resumes. The zero-delay retry that ends a wait carries the same
// WaitStartedAt and no ResumesAt.
//
// WaitFailure is the wait's own failure summary — the same summary the
// session's read path serves while the call waits (the session's quota wait
// failure): the headline, the structured cause, the resume instant, and the
// wait's stamp.
// A projection that serves reads from stored events (a descendant's thread)
// materializes the wait from it without consulting the live session. It is
// nil for every ordinary retry and for the zero-delay retry that ends a wait.
type ModelRetryData struct {
	Attempt        int                    `json:"attempt"`
	MaxAttempts    int                    `json:"max_attempts"`
	DelayMS        int64                  `json:"delay_ms"`
	ErrorClass     string                 `json:"error_class,omitempty"`
	StatusCode     int                    `json:"status_code,omitempty"`
	Message        string                 `json:"message,omitempty"`
	Model          string                 `json:"model,omitempty"`
	GroupElapsedMS int64                  `json:"group_elapsed_ms"`
	AttemptCap     int                    `json:"attempt_cap"`
	WaitStartedAt  uint64                 `json:"wait_started_at,omitempty"`
	ResumesAt      int64                  `json:"resumes_at,omitempty"`
	WaitFailure    *appwire.ThreadFailure `json:"wait_failure,omitempty"`
}

// ReasoningSummaryDeltaData is the payload for an EventReasoningSummaryDelta
// event: an incremental chunk of the model's reasoning summary. SummaryIndex
// increments when the model opens a new reasoning section.
type ReasoningSummaryDeltaData struct {
	Delta        string `json:"delta"`
	SummaryIndex int    `json:"summary_index"`
}

// AssistantTextEndData is the payload for an EventAssistantTextEnd event.
// Provider is the registry instance the round dispatched on; with Model it
// forms the instance/model reference the round's cost resolves from
// (spec §7.5). It is omitted by producers that never knew one.
type AssistantTextEndData struct {
	Text         string    `json:"text"`
	Usage        llm.Usage `json:"usage"`
	FinishReason string    `json:"finish_reason"`
	Model        string    `json:"model"`
	Provider     string    `json:"provider,omitempty"`
	Reasoning    string    `json:"reasoning,omitempty"`
}

// ToolCallStartData is the payload for an EventToolCallStart event.
type ToolCallStartData struct {
	ToolName      string `json:"tool_name"`
	CallID        string `json:"call_id"`
	ArgumentsJSON string `json:"arguments_json,omitempty"`
	Description   string `json:"description,omitempty"`
	IsResultTool  bool   `json:"is_result_tool,omitempty"`
}

// ToolCallOutputDeltaData is the payload for an EventToolCallOutputDelta event.
type ToolCallOutputDeltaData struct {
	ToolName string `json:"tool_name"`
	CallID   string `json:"call_id"`
	Delta    string `json:"delta"`
}

// OutputImage is a lightweight descriptor for an image produced by a tool. It
// carries placement and fetch metadata for dashboards; it never carries image
// bytes.
type OutputImage struct {
	Source    string `json:"source"`
	Name      string `json:"name,omitempty"`
	MediaType string `json:"media_type,omitempty"`
	Size      int64  `json:"size,omitempty"`
	URL       string `json:"url,omitempty"`
	SHA       string `json:"sha,omitempty"`
	Path      string `json:"path,omitempty"`
}

// OutputImageSourceToolResult tags a descriptor whose bytes came back inside
// the tool result itself, as opposed to a file the call named that a reader
// can re-read off disk ("written-file", "read-file", "shell-path").
const OutputImageSourceToolResult = "tool-result"

// defaultOutputImageMediaType is what a tool result carrying image bytes but no
// media type is reported as. Callers that know better pass their own.
const defaultOutputImageMediaType = "image/png"

// ToolResultOutputImage describes the image bytes a tool returned alongside its
// text, addressed by the sha256 of those bytes.
//
// It is the ONE place the sha-addressed descriptor's field values are decided.
// The same image is described twice over a session's life — once live, from the
// tool result in hand (agent/session_tools.go), and once on reload, from the
// same bytes read back out of the transcript
// (internal/apptranscript.ToolResultOutputImages) — and the two must agree
// field for field or a session changes appearance when it is reloaded.
//
// URL is deliberately absent: the route that serves the bytes belongs to
// whichever server is publishing this thread, and neither the agent nor the
// transcript projector knows it. The sha is the content identity; the server
// stamps the URL.
//
// Reports false when there is no image to describe: no bytes at all, or bytes
// that are not an image. A tool result can carry a PDF (read_file routes a
// document through the same ImageResult the vision side-channel consumes), and
// a document is not something a thumbnail strip can render — describing one as
// an OutputImage only buys a fetch whose bytes the browser discards.
func ToolResultOutputImage(name string, data []byte, mediaType string) (OutputImage, bool) {
	if len(data) == 0 {
		return OutputImage{}, false
	}
	if mediaType == "" {
		mediaType = defaultOutputImageMediaType
	}
	if !strings.HasPrefix(mediaType, "image/") {
		return OutputImage{}, false
	}
	return OutputImage{
		Source:    OutputImageSourceToolResult,
		Name:      name,
		MediaType: mediaType,
		Size:      int64(len(data)),
		SHA:       ImageSHA(data),
	}, true
}

// ImageSHA is the content address every sha-addressed image route in evener keys
// on: lowercase hex sha256 of the raw bytes.
func ImageSHA(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// ToolEndExcerptRunes bounds the Output and Error text a TOOL_CALL_END carries.
// Those bytes already streamed as TOOL_CALL_OUTPUT_DELTA events, so the end
// event carries only the excerpt a reader that missed them renders; a frame
// that renders that payload reads this same bound, so the payload and its
// reader cannot drift.
const ToolEndExcerptRunes = 1000

// BoundToolField bounds text to ToolEndExcerptRunes and returns the text's full
// byte length when it was cut, or 0 when text was sent whole. The length is how
// a reader knows it holds an excerpt, and what lets a frame report truncation
// from the true size.
//
// The excerpt is a prefix sharing text's bytes, never a rebuilt string: this
// runs on the emit path for every tool call, so a rune-slice round trip here
// would charge an output's whole length in four-byte runes to a change made to
// stop copying that output.
func BoundToolField(text string) (string, int) {
	runes := 0
	for i := range text {
		if runes == ToolEndExcerptRunes {
			return text[:i], len(text)
		}
		runes++
	}
	return text, 0
}

// ToolCallEndData is the payload for an EventToolCallEnd event.
type ToolCallEndData struct {
	ToolName      string `json:"tool_name"`
	CallID        string `json:"call_id"`
	ArgumentsJSON string `json:"arguments_json,omitempty"`
	IsResultTool  bool   `json:"is_result_tool,omitempty"`
	// Output is a bounded excerpt of the tool's output, not the whole of it.
	// The same bytes already streamed as TOOL_CALL_OUTPUT_DELTA events, so a
	// consumer that watched them accumulates the tail itself; this field is
	// what a reader that missed the deltas renders. OutputBytes is set only
	// when Output stands for a longer text, to that text's byte length, so its
	// presence is how a reader knows it holds an excerpt. A text that fits is
	// sent whole and carries no length.
	Output      string `json:"output,omitempty"`
	OutputBytes int    `json:"output_bytes,omitempty"`
	// Error follows Output's contract, and ErrorBytes its length convention.
	Error        string        `json:"error,omitempty"`
	ErrorBytes   int           `json:"error_bytes,omitempty"`
	OutputRef    string        `json:"output_ref,omitempty"`
	OutputImages []OutputImage `json:"output_images,omitempty"`
	// PrevalOnly is true when Error came from prepareToolCall's pre-dispatch
	// repair step (an unknown tool name, or arguments that still fail schema
	// validation after repair) and the tool's own ExecuteCall never ran (kata
	// hgm1). It is the wire-level fact a client needs to tell "the model's
	// call itself was malformed, and nothing downstream of the model - a
	// human answering ask_user, a command touching the filesystem - ever
	// ran" apart from "the tool ran and its own work failed or was denied":
	// same Error-is-non-empty shape, very different meaning to a reader.
	PrevalOnly bool `json:"preval_only,omitempty"`

	// ToolState is an optional JSON snapshot produced by the tool
	// executor. Dashboards and other consumers render from this directly
	// rather than reconstructing state by replaying the event stream.
	// The LLM never sees this field.
	ToolState json.RawMessage `json:"tool_state,omitempty"`
}

// ToolResultImagesPersistedData is the payload for an
// EventToolResultImagesPersisted event: the round's tool calls whose result
// image bytes are now in the transcript, in call order.
//
// It carries no descriptors of its own. The descriptors are already on each
// call's TOOL_CALL_END (ToolCallEndData.OutputImages); this says only that the
// bytes behind them have landed somewhere a reader can fetch from. A consumer
// that mints a fetchable URL from a descriptor holds it until its call id
// appears here — see internal/appprojector.
type ToolResultImagesPersistedData struct {
	CallIDs []string `json:"call_ids,omitempty"`
}

// ToolCallRepairedData reports the repairs applied to a tool call's arguments.
// Each entry in Changes is encoded "kind:field:detail".
type ToolCallRepairedData struct {
	ToolName string   `json:"tool_name"`
	CallID   string   `json:"call_id"`
	Changes  []string `json:"changes"`
}

// SandboxEscalationRequestedData is the payload for an
// EventSandboxEscalationRequested event (M7): a harness-raised, human-gated
// sandbox-exemption approval request. Its fields mirror sandbox.EscalationRequest
// but stay in the events package (plain values) so the projector can map it to the
// AppWire notification without importing agent/sandbox. DeniedPath carries the FULL
// location an approval reaches, every symlink in its parent directory resolved,
// for informed consent — only non-sensitive (containment) denials ever escalate,
// so the full path is safe and necessary; a sensitive path (which never escalates)
// degrades to "<denied>" as a defensive floor. RequestedPath is the path as the
// tool call spelled it, set only when it differs from DeniedPath. File contents
// never appear.
type SandboxEscalationRequestedData struct {
	EscalationID  string `json:"escalation_id"`
	Mode          string `json:"mode"`
	Tool          string `json:"tool"`
	Kind          string `json:"kind"`
	DeniedPath    string `json:"denied_path"`
	RequestedPath string `json:"requested_path,omitempty"`
	Command       string `json:"command,omitempty"`
	OutputSoFar   string `json:"output_so_far,omitempty"`
	PartiallyRan  bool   `json:"partially_ran,omitempty"`
	OuterCallID   string `json:"outer_call_id,omitempty"`
	InnerCallID   string `json:"inner_call_id,omitempty"`
}

// SandboxEscalationResolvedData is the payload for an
// EventSandboxEscalationResolved event (M7, wire-honesty spec Part B): the
// escalation named by EscalationID left the pending set, by explicit resolve,
// turn-interrupt, or session close. It carries no decision (reason/approved) —
// the sole consumer clears its card by id identically regardless of outcome,
// and the producer (the convergence point in escalateOnSandboxDenial) cannot
// reliably distinguish close-cancel from interrupt anyway. Additive later if a
// "resolved elsewhere" toast ever wants more.
type SandboxEscalationResolvedData struct {
	EscalationID string `json:"escalation_id"`
}

// SteeringSourceUser marks steering that originated from the human user —
// the UI steer action, or queued user input drained as steering — as opposed
// to daemon/system-generated nudges (task reminders, loop detection, hook
// context, job notifications, …). UIs render user-sourced steering as a user
// message rather than a system steering divider (issue #24).
const SteeringSourceUser = "user"

// SteeringSourceParent marks steering a delegate's parent agent sent into its
// running turn with delegate_send. UIs label it "From parent" rather than
// rendering it as the human's words or as a daemon nudge.
const SteeringSourceParent = "parent"

// SteeringSourcePeer marks steering another session on the hub sent with
// delegate_send. It carries no authority from the human: it never answers an
// ask_user question and is never rendered or summarized as their words.
const SteeringSourcePeer = "peer"

// Steering kinds name what the daemon injected, set at the injection site and
// carried to the UI so a label is ground truth rather than a guess at the
// message's prose. Absent kind means "unknown" and the UI claims nothing.
const (
	SteeringKindInterrupted        = "interrupted"
	SteeringKindInterruptedSalvage = "interrupted-salvage"
	SteeringKindHookContext        = "hook-context"
	SteeringKindPrecompactHook     = "precompact-hook"
	SteeringKindCompactNudge       = "compact-nudge"
	SteeringKindImageDescription   = "image-description"
	SteeringKindNoToolCalls        = "no-tool-calls"
	SteeringKindLoopDetected       = "loop-detected"
	SteeringKindTasksDone          = "tasks-done"
	SteeringKindTaskInactive       = "task-inactive"
	SteeringKindNoteHandoff        = "note-handoff"
	SteeringKindGoalObjective      = "goal-objective"
	SteeringKindTranscriptPointer  = "transcript-pointer"
	SteeringKindCurrentTask        = "current-task"
	SteeringKindTaskList           = "task-list"
	SteeringKindNotification       = "notification"
	SteeringKindProviderFailure    = "provider-failure"
	SteeringKindHumanNote          = "human-note"
	// SteeringKindDelegateNudge is a subagent's missing-result reminder. It is
	// a runtime reminder, not the caller speaking, so it must not arrive as
	// fresh user input (#3734).
	SteeringKindDelegateNudge = "delegate-nudge"
	// SteeringKindSessionMessage is a message from another session on the hub.
	SteeringKindSessionMessage = "session-message"
)

// AllSteeringKinds is every kind a call site may emit. Task 3's coverage test
// asserts each one is produced somewhere; a kind that stops being emitted
// fails that test rather than going stale unnoticed (the failure mode the
// deleted read-only classifier rule demonstrated).
var AllSteeringKinds = []string{
	SteeringKindInterrupted,
	SteeringKindInterruptedSalvage,
	SteeringKindHookContext,
	SteeringKindPrecompactHook,
	SteeringKindCompactNudge,
	SteeringKindImageDescription,
	SteeringKindNoToolCalls,
	SteeringKindLoopDetected,
	SteeringKindTasksDone,
	SteeringKindTaskInactive,
	SteeringKindNoteHandoff,
	SteeringKindGoalObjective,
	SteeringKindTranscriptPointer,
	SteeringKindCurrentTask,
	SteeringKindTaskList,
	SteeringKindNotification,
	SteeringKindProviderFailure,
	SteeringKindHumanNote,
	SteeringKindDelegateNudge,
	SteeringKindSessionMessage,
}

// SteeringInjectedData is the payload for an EventSteeringInjected event.
type SteeringInjectedData struct {
	Text             string           `json:"text"`
	Images           []UserInputImage `json:"images,omitempty"`
	Files            []UserInputFile  `json:"files,omitempty"`
	ClientMutationID string           `json:"client_mutation_id,omitempty"`
	StableTurnID     string           `json:"stable_turn_id,omitempty"`
	// Source carries the steering provenance: SteeringSourceUser for
	// human-sent steering, empty for daemon/system steering. Optional and
	// additive; absent means system.
	Source string `json:"source,omitempty"`
	// Kind names what was injected (events.SteeringKind*). Optional and
	// additive; absent means the daemon did not say, and the UI shows no kind.
	Kind string `json:"kind,omitempty"`
	// TaskCompletion carries the structured dependencies associated with a
	// tasks-done steering message. It is nil for every other steering kind.
	TaskCompletion *TaskCompletionSteeringData `json:"task_completion,omitempty"`
}

// TaskCompletionSteeringData identifies live work that still blocks session
// completion after the task list itself reaches a terminal state.
type TaskCompletionSteeringData struct {
	CompletionState     TaskCompletionState `json:"completion_state"`
	BlockingDelegateIDs []string            `json:"blocking_delegate_ids"`
}

// TaskCompletionState is the machine-readable disposition of a terminal task
// list. It distinguishes a session ready to finish from one still waiting on
// work that the session explicitly treated as blocking.
type TaskCompletionState string

const (
	// TaskCompletionReadyForFinalOutput means no live dependency still blocks
	// the session after its task list reaches a terminal state.
	TaskCompletionReadyForFinalOutput TaskCompletionState = "ready_for_final_output"
	// TaskCompletionWaitingForBlockingDelegates means one or more synchronous
	// delegate results must arrive before the session decides whether to finish.
	TaskCompletionWaitingForBlockingDelegates TaskCompletionState = "waiting_for_blocking_delegates"
)

// QueueChangedData carries an authoritative snapshot of the per-session
// input queue after a mutation (kata r80p). Preview entries are FIFO with
// the head at index 0 and have been collapsed to a single line. IDs is
// FIFO-aligned with Preview and carries each entry's stable queue-entry id
// (minted at enqueue time) so a client can promote a specific entry by
// identity rather than by bare index (review F1, issue #22). Texts is
// FIFO-aligned with Preview and carries each entry's FULL untruncated text
// so the edit affordance (issue #23) can restore the complete message into
// the composer — the preview line alone would silently truncate multi-line
// messages.
type QueueChangedData struct {
	Depth             int                    `json:"depth"`
	Revision          uint64                 `json:"revision"`
	Preview           []string               `json:"preview,omitempty"`
	IDs               []string               `json:"ids,omitempty"`
	ClientMutationIDs []string               `json:"client_mutation_ids,omitempty"`
	Texts             []string               `json:"texts,omitempty"`
	Actors            []appwire.SessionActor `json:"actors,omitempty"`
	// SkillNames is FIFO-aligned with Preview and carries each entry's
	// canonical skill selections (empty slice for an entry with none), so
	// editing or returning a queued entry can restore its chips — a queued
	// {type:"skill"} item is otherwise unrecoverable by any path.
	SkillNames [][]string `json:"skill_names,omitempty"`
	// CommandNames retains each queued entry's explicit command selections.
	CommandNames [][]string `json:"command_names,omitempty"`
	// Mentions retains FIFO-aligned editing locations independently of names.
	Mentions [][]appwire.InputMention `json:"mentions,omitempty"`
	// ImageCounts is FIFO-aligned with Preview and carries each entry's
	// image count, so a client can refuse a text-only edit of another
	// client's queued text+image row: the restore seam cannot carry the
	// images, and the edit's cancel half would destroy them.
	ImageCounts []int `json:"image_counts,omitempty"`
	// FileCounts is FIFO-aligned with Preview and carries each entry's
	// non-inline attachment count, so a client can refuse an edit that would
	// drop a queued message's uploaded files. Nil when no entry carries one.
	FileCounts []int `json:"file_counts,omitempty"`
	// ConsumedClientMutationIDs names the queued entries THIS push's
	// transition just consumed (currently: a drain folding the queue into
	// steering) so a client can settle those optimistic records by positive
	// evidence instead of inferring consumption from sequence order (issue
	// #1704). It is a one-shot transition fact about this push, never a
	// property of the durable queue itself — unset on every push that is not
	// the consuming transition.
	ConsumedClientMutationIDs []string `json:"consumed_client_mutation_ids,omitempty"`
}

// TaskSummaryData is the current task summary carried by a TaskUpdatedData
// snapshot. It deliberately exposes only enough state for a status row.
type TaskSummaryData struct {
	ID          int    `json:"id"`
	Description string `json:"description"`
}

// TaskStateData is an authoritative task-list progress snapshot.
type TaskStateData struct {
	Total     int              `json:"total"`
	Done      int              `json:"done"`
	Cancelled int              `json:"cancelled"`
	Remaining int              `json:"remaining"`
	Current   *TaskSummaryData `json:"current,omitempty"`
}

// TaskUpdatedData is the payload for an EventTaskUpdated event: the current
// task-list progress after an append or status change, so subscribers refresh
// the task-status row without re-polling.
type TaskUpdatedData struct {
	Total                   int              `json:"total"`
	Done                    int              `json:"done"`
	Cancelled               int              `json:"cancelled"`
	Remaining               int              `json:"remaining"`
	Current                 *TaskSummaryData `json:"current,omitempty"`
	TaskStoreOwnerSessionID string           `json:"task_store_owner_session_id,omitempty"`
	// TaskPublicationEpoch and TaskPublicationRevision are internal ordering
	// metadata assigned by the shared TaskStore publication serializer. They never
	// enter event JSON.
	TaskPublicationEpoch    uint64 `json:"-"`
	TaskPublicationRevision uint64 `json:"-"`
}

// SessionNameChangedData is the payload for an EventSessionNameChanged event.
type SessionNameChangedData struct {
	Name   string `json:"name"`
	Source string `json:"source,omitempty"`
}

// ModelChangedData is the payload for an EventModelChanged event: SetModel
// committed a provider/model switch. OldProvider/OldModel and
// NewProvider/NewModel let subscribers diff the change; ReasoningEffortLevels,
// SupportsReasoning and DefaultReasoningEffort describe the NEW profile so
// pickers re-key without a separate model/list round trip.
type ModelChangedData struct {
	OldProvider           string   `json:"old_provider"`
	OldModel              string   `json:"old_model"`
	NewProvider           string   `json:"new_provider"`
	NewModel              string   `json:"new_model"`
	ReasoningEffortLevels []string `json:"reasoning_effort_levels,omitempty"`
	SupportsReasoning     bool     `json:"supports_reasoning,omitempty"`
	// DefaultReasoningEffort is the effort the new model runs at while the
	// session's own effort is unset (agent.DefaultReasoningEffort); empty
	// when the new model does not reason, or when the new model's dialect
	// would not carry the tier the switch resolves.
	DefaultReasoningEffort string `json:"default_reasoning_effort,omitempty"`
	// MarkerText is the persisted switch-marker text ("Switched model: <old>
	// → <new>", plus any warning lines) — the exact text SetModel wrote to
	// the transcript's TurnModelSwitch turn. The live projector renders it
	// verbatim as a systemMessage item so live and replay stay byte-identical.
	MarkerText          string  `json:"marker_text,omitempty"`
	ContextUsed         int     `json:"context_used,omitempty"`
	ContextWindow       int     `json:"context_window,omitempty"`
	ContextPressure     float64 `json:"context_pressure,omitempty"`
	ContextAssumed      bool    `json:"context_assumed,omitempty"`
	CompactionThreshold int     `json:"compaction_threshold,omitempty"`
}

// NextModelChangedData is the payload for an EventNextModelChanged event: the
// model a live session's next turn will run on, announced when SetModel
// accepts and queues a mid-turn pick, and again naming the session's current
// profile when a queued pick's deferred validation rejects it. It carries what
// EventModelChanged cannot: a ModelChangedData on the stream is a commit
// publication, serialized by the commit lock and ordered with the switch
// marker, so an accepted-but-not-yet-applied pick rides its own kind. The
// reasoning fields describe the announced profile so a client's pickers re-key
// without a model/list round trip. The context fields are the settlement
// current at announcement - the running model's - so a subscriber's context
// meter does not re-basis against a model that has not started a turn yet;
// the boundary's ModelChangedData re-settles them against the new profile.
type NextModelChangedData struct {
	Provider               string   `json:"provider"`
	Model                  string   `json:"model"`
	ReasoningEffortLevels  []string `json:"reasoning_effort_levels,omitempty"`
	SupportsReasoning      bool     `json:"supports_reasoning,omitempty"`
	DefaultReasoningEffort string   `json:"default_reasoning_effort,omitempty"`
	ContextUsed            int      `json:"context_used,omitempty"`
	ContextWindow          int      `json:"context_window,omitempty"`
	ContextPressure        float64  `json:"context_pressure,omitempty"`
	ContextAssumed         bool     `json:"context_assumed,omitempty"`
	CompactionThreshold    int      `json:"compaction_threshold,omitempty"`
}

// ReasoningEffortChangedData is the payload for an EventReasoningEffortChanged
// event: SetReasoningEffort committed a new effort value (already normalized;
// empty means unset/default).
type ReasoningEffortChangedData struct {
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

// VisionModelChangedData is the payload for an EventVisionModelChanged event:
// SetVisionModel committed a new vision side-channel setting ("", "off", or a
// model ref). Old and new let subscribers diff the change.
type VisionModelChangedData struct {
	OldVisionModel string `json:"old_vision_model"`
	NewVisionModel string `json:"new_vision_model"`
}

// TurnLimitData is the payload for an EventTurnLimit event.
type TurnLimitData struct {
	MaxTurns              int `json:"max_turns,omitempty"`
	MaxToolRoundsPerInput int `json:"max_tool_rounds_per_input,omitempty"`
}

// LoopDetectionData is the payload for an EventLoopDetection event.
type LoopDetectionData struct {
	Message string `json:"message"`
}

// CommunicateData is the payload for an EventCommunicate event.
type CommunicateData struct {
	CallID      string `json:"call_id,omitempty"`
	EndTurn     bool   `json:"end_turn"`
	AwaitAnswer bool   `json:"await_answer,omitempty"`
	Message     string `json:"message"`
	EndReason   string `json:"end_reason,omitempty"`
}

// SkillActivatedData is the payload for an EventSkillActivated event.
type SkillActivatedData struct {
	Name string `json:"name"`
}

// ContextCompactionData is the payload for an EventContextCompaction event.
type ContextCompactionData struct {
	Layer           string `json:"layer,omitempty"`
	TurnsBefore     int    `json:"turns_before,omitempty"`
	TurnsAfter      int    `json:"turns_after,omitempty"`
	EstTokensBefore int    `json:"est_tokens_before,omitempty"`
	EstTokensAfter  int    `json:"est_tokens_after,omitempty"`
}

// CompactionTurnData is the payload for an EventCompactionTurn event.
type CompactionTurnData struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// WarningCodeDelegateAbandonedByDrain identifies a drain abandonment warning.
const WarningCodeDelegateAbandonedByDrain = "delegate_abandoned_by_drain"

// WarningCodeContextBudget identifies the informational context-budget
// notices (a context-usage heads-up, an output-allocation clamp, a predictive
// checkpoint that fell back to the deterministic one): context management
// that worked, not a failure. Clients demote and verbosity-gate
// these warnings by this stable code, never by matching their prose.
const WarningCodeContextBudget = "context_budget"

// WarningCodeContextWindowAssumed identifies the one-time notice that the
// session's model has no known context window, so compaction is budgeting
// against a conservative assumed window instead (issue #4564). Clients show
// it as a configuration disclosure carrying the remedy — declare
// context_window on the model's provider row — not as an error.
const WarningCodeContextWindowAssumed = "context_window_assumed"

// WarningCodePluginCompatibility identifies plugin, skill, and evener-wide
// command settings that Evener preserves but does not enforce. The affected
// content remains available, so clients show this advisory only in full
// transcript detail.
const WarningCodePluginCompatibility = "plugin_compatibility"

// WarningCodeSkillDiagnostic identifies a skill-source problem or collision.
// Healthy skills remain usable; clients retain this warning at ordinary detail.
const WarningCodeSkillDiagnostic = "skill_diagnostic"

// WarningCodeLegacyDelegateState identifies the notice that a session's job
// journal holds retired delegate state, which is left in place and ignored.
const WarningCodeLegacyDelegateState = "legacy_delegate_state"

// WarningCodeMCPReconnected identifies a restored MCP connection. Clients show
// it as quiet detail; the retried tool call reports its own outcome separately.
const WarningCodeMCPReconnected = "mcp_reconnected"

// WarningCodeDelegateAttentionRestore identifies a failed attempt to get a
// delegate's owed attention where it belongs: restoring its cold runtime to
// deliver it, or escalating it to the root when a closed ancestor fences it
// off. The session retries on its own and warns once per failure episode, so
// clients show this warning only at their most detailed level, by this stable
// code.
const WarningCodeDelegateAttentionRestore = "delegate_attention_restore"

// WarningCodeDelegateAttentionUndeliverable identifies the notice that a
// delegate's owed attention could be neither delivered nor handed to the
// root, so Evener stopped trying until new attention arrives or the daemon
// restarts. Clients show it at every level.
const WarningCodeDelegateAttentionUndeliverable = "delegate_attention_undeliverable"

// WarningCodeDelegateAttentionDriveRefused identifies the notice that a
// delegate's owed attention is held by a guard: a wake eligibility or drive
// predicate refused it, naming the predicate on the warning's
// RefusedPredicate field. Evener retries on its own with backoff while the
// attention is owed, and warns once per refusal episode, so clients show this
// warning only at their most detailed level, by this stable code.
const WarningCodeDelegateAttentionDriveRefused = "delegate_attention_drive_refused"

// WarningCodeDelegateStartDeliveryReplay identifies the notice that a
// committed delegate start could not replay an owed delivery. The parcel is
// requeued and the start continues.
const WarningCodeDelegateStartDeliveryReplay = "delegate_start_delivery_replay"

// WarningCodeDelegateDeliveryResultLost identifies the notice that a stop
// abandoned an inline delivery receipt after proving the owning tool commit
// was gone: the delegate's result reached no tool result and is lost.
const WarningCodeDelegateDeliveryResultLost = "delegate_delivery_result_lost"

// WarningCodeAttentionPaused identifies the notice that a permanent provider
// failure (a dead credential, a spent quota) has paused delivering background
// updates to a session until something changes. Unlike the informational
// codes, clients show it at every level: it is news the user must act on.
const WarningCodeAttentionPaused = "attention_paused"

// WarningCodeSummaryFailure identifies a failed conversation summarization.
const WarningCodeSummaryFailure = "summary_failure"

// WarningCodeSessionCloseBudget identifies the warning that the close budget
// stopped waiting for event-stream joins. Its hint records the session-log
// outcome, so human-facing clients surface that hint with the message.
const WarningCodeSessionCloseBudget = "session_close_budget"

// WarningData is the payload for an EventWarning event.
type WarningData struct {
	Message           string `json:"message"`
	Source            string `json:"source,omitempty"`
	Code              string `json:"code,omitempty"`
	DelegateID        string `json:"delegate_id,omitempty"`
	Title             string `json:"title,omitempty"`
	Hint              string `json:"hint,omitempty"`
	ApproxTokens      int    `json:"approx_tokens,omitempty"`
	ContextWindowSize int    `json:"context_window_size,omitempty"`
	Percent           int    `json:"percent,omitempty"`
	// PluginName names the plugin a hook-configuration warning is about (empty
	// for warnings unrelated to plugin hooks). Carries only the plugin name, no
	// hook payload or secrets.
	PluginName string `json:"plugin_name,omitempty"`
	// EventName is the offending hook event name (or, for an invalid matcher,
	// the event the matcher was declared under) for a hook-configuration
	// warning. Carries only the name, no hook payload or secrets.
	EventName string `json:"event_name,omitempty"`
	// RefusedPredicate is the stable identifier of the guard predicate that
	// refused a delegate attention wake eligibility or drive, on the warning
	// that reports the refusal. It is a machine token — one of "binding",
	// "recovery_required", "finalizing", "reservation", "start_blocked" or
	// "fatal_run_gated" (the agent package's unexported
	// delegateAttentionRefused* constants, whose values are named here so
	// wire consumers can key on them without importing the agent package) —
	// never prose, so clients and tests can key on which predicate held the
	// wake without matching wording.
	RefusedPredicate string `json:"refused_predicate,omitempty"`
	// SummaryFailure carries bounded route and failure metadata, never provider text.
	SummaryFailure *diagnostic.SummaryFailure `json:"summary_failure,omitempty"`
}

// ErrorData is the payload for an EventError event.
type ErrorData struct {
	Error  string `json:"error"`
	Source string `json:"source,omitempty"`
	Title  string `json:"title,omitempty"`
	Hint   string `json:"hint,omitempty"`
	// Cause is an optional structured classifier. Today only provider
	// failures populate it; consumers can typed-branch on Cause.Kind
	// instead of substring-matching the Error message (kata ts0x). A nil
	// Cause means the failure source is unknown (back-compat default).
	Cause *ErrorCause `json:"cause,omitempty"`
	// Recorded reports that the session recorded this error as a
	// TURN_FAILURE entry, so history shows it; an error not recorded is
	// shown only live.
	Recorded bool `json:"recorded,omitempty"`
}

// ErrorCause describes a structured root cause for an EventError. Consumers
// typed-branch on Kind rather than substring-matching the message (kata ts0x).
// Kinds include "provider" (HTTP failure from an LLM adapter) and
// "signInRequired" (the user must sign in to a provider instance again).
type ErrorCause struct {
	Kind     string `json:"kind"`
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	Status   int    `json:"status,omitempty"`
}

// JobStartedData is the payload for an EventJobStarted event.
type JobStartedData struct {
	JobID            string `json:"job_id"`
	JobType          string `json:"job_type"`
	Status           string `json:"status"`
	RootSessionID    string `json:"root_session_id,omitempty"`
	TreeRevision     uint64 `json:"tree_revision,omitempty"`
	FromWatch        bool   `json:"from_watch,omitempty"`
	Background       bool   `json:"background,omitempty"`
	Command          string `json:"command,omitempty"`
	ParentDelegateID string `json:"parent_delegate_id,omitempty"`
	DelegateID       string `json:"delegate_id,omitempty"`
	Task             string `json:"task,omitempty"`
	Intent           string `json:"intent,omitempty"`
	TranscriptRef    string `json:"transcript_ref,omitempty"`
	OriginTurnID     string `json:"origin_turn_id,omitempty"`
	OriginToolCallID string `json:"origin_tool_call_id,omitempty"`
	OriginItemID     string `json:"origin_item_id,omitempty"`
}

// JobFinishedData is the payload for an EventJobFinished event.
type JobFinishedData struct {
	JobID            string `json:"job_id"`
	JobType          string `json:"job_type"`
	Status           string `json:"status"`
	Reason           string `json:"reason"`
	RootSessionID    string `json:"root_session_id,omitempty"`
	TreeRevision     uint64 `json:"tree_revision,omitempty"`
	ExhaustionBudget string `json:"exhaustion_budget,omitempty"`
	ExhaustionLimit  int    `json:"exhaustion_limit,omitempty"`
	Resumable        *bool  `json:"resumable,omitempty"`
	ExitCode         *int   `json:"exit_code,omitempty"`
	OutputBytes      int64  `json:"output_bytes"`
	TranscriptRef    string `json:"transcript_ref,omitempty"`
	FromWatch        bool   `json:"from_watch,omitempty"`
	Background       bool   `json:"background,omitempty"`
	Command          string `json:"command,omitempty"`
	ParentDelegateID string `json:"parent_delegate_id,omitempty"`
	DelegateID       string `json:"delegate_id,omitempty"`
	Task             string `json:"task,omitempty"`
	Description      string `json:"description,omitempty"`
	Intent           string `json:"intent,omitempty"`
	OriginTurnID     string `json:"origin_turn_id,omitempty"`
	OriginToolCallID string `json:"origin_tool_call_id,omitempty"`
	OriginItemID     string `json:"origin_item_id,omitempty"`
}

// DelegateUpdatedData is one immutable stable-delegate read-model snapshot.
// It intentionally carries no activation job identity or call-scoped wait
// result: clients control the resource by DelegateID and order state by
// ProjectionRevision while merging LatestActivityAt independently.
type DelegateUpdatedData struct {
	RunGeneration    uint64 `json:"run_generation"`
	DelegateID       string `json:"delegate_id"`
	OwnerSessionID   string `json:"owner_session_id"`
	RootSessionID    string `json:"root_session_id"`
	ChildSessionID   string `json:"child_session_id"`
	ChildRef         string `json:"child_ref,omitempty"`
	TranscriptRef    string `json:"transcript_ref"`
	ParentDelegateID string `json:"parent_delegate_id,omitempty"`
	// AncestorSessionIDs are the subagent sessions whose own threads list this
	// delegate (it is in their subtree), nearest first. The root's thread lists
	// every delegate through OwnerSessionID, so the root is not repeated here.
	AncestorSessionIDs  []string              `json:"ancestor_session_ids,omitempty"`
	Type                string                `json:"type"`
	Lifecycle           string                `json:"lifecycle"`
	Phase               string                `json:"phase"`
	Status              string                `json:"status"`
	Outcome             string                `json:"outcome,omitempty"`
	Reason              string                `json:"reason,omitempty"`
	Error               string                `json:"error,omitempty"`
	Terminal            bool                  `json:"terminal,omitempty"`
	Resumable           bool                  `json:"resumable"`
	NeedsAttention      bool                  `json:"needs_attention"`
	NotResumableReason  string                `json:"not_resumable_reason,omitempty"`
	ProjectionRevision  uint64                `json:"projection_revision"`
	Task                string                `json:"task,omitempty"`
	Description         string                `json:"description,omitempty"`
	AgentType           string                `json:"agent_type,omitempty"`
	RequestedModel      string                `json:"requested_model,omitempty"`
	ResolvedProfileID   string                `json:"resolved_profile_id,omitempty"`
	ResolvedModel       string                `json:"resolved_model,omitempty"`
	Model               string                `json:"model,omitempty"`
	ReasoningEffort     string                `json:"reasoning_effort,omitempty"`
	OriginTurnID        string                `json:"origin_turn_id,omitempty"`
	OriginToolCallID    string                `json:"origin_tool_call_id,omitempty"`
	OriginItemID        string                `json:"origin_item_id,omitempty"`
	RunStartedAt        string                `json:"run_started_at,omitempty"`
	RunEndedAt          string                `json:"run_ended_at,omitempty"`
	LatestActivityAt    string                `json:"latest_activity_at,omitempty"`
	LatestIntent        string                `json:"latest_intent,omitempty"`
	RunningForMS        *int64                `json:"running_for_ms,omitempty"`
	QuietForMS          *int64                `json:"quiet_for_ms,omitempty"`
	DurationMS          *int64                `json:"duration_ms,omitempty"`
	PacketKind          string                `json:"packet_kind,omitempty"`
	Message             json.RawMessage       `json:"message,omitempty"`
	StructuredResult    json.RawMessage       `json:"structured_result,omitempty"`
	StructuredValid     *bool                 `json:"structured_result_valid,omitempty"`
	StructuredReason    string                `json:"structured_result_reason,omitempty"`
	Warnings            []string              `json:"warnings,omitempty"`
	Diagnostics         []string              `json:"diagnostics,omitempty"`
	ExhaustionBudget    string                `json:"exhaustion_budget,omitempty"`
	ExhaustionLimit     int                   `json:"exhaustion_limit,omitempty"`
	ExhaustionResumable *bool                 `json:"exhaustion_resumable,omitempty"`
	DelegationAllowance int                   `json:"delegation_allowance,omitempty"`
	ParentWatchGranted  bool                  `json:"parent_watch_granted,omitempty"`
	Usage               *DelegateUsageData    `json:"usage,omitempty"`
	Worktree            *DelegateWorktreeData `json:"worktree,omitempty"`
	// DrainHeldByJobs is the same hold the SessionDelegate row carries: this
	// delegate's finalization drain is waiting on its own running jobs.
	// RunningJobCount and OldestRunningJobStartedAt phrase that hold. The frame
	// carries all three because a client replaces a row's mutating fields with
	// the frame's, so a frame that omitted them would erase the wait exactly
	// while the drain is reporting activity. All are absent without the hold,
	// which stays "no fact" rather than "known idle".
	DrainHeldByJobs           bool   `json:"drain_held_by_jobs,omitempty"`
	RunningJobCount           int    `json:"running_job_count,omitempty"`
	OldestRunningJobStartedAt string `json:"oldest_running_job_started_at,omitempty"`
	// DrainHeldBySubagents and RunningSubagentCount carry the same hold for
	// descendant open subagents, so a parked coordinator reports the wait
	// instead of its frozen pre-drain intent. The frame carries them for the
	// reason the job hold is carried: a client replaces a row's mutating fields
	// with the frame's, so omitting them would erase the wait.
	DrainHeldBySubagents bool `json:"drain_held_by_subagents,omitempty"`
	RunningSubagentCount int  `json:"running_subagent_count,omitempty"`
	// HoldSequence is the source-side order of the complete hold sample above.
	// The source bumps it when the sampled hold changes; a consumer applies the
	// highest sequence it has seen and ignores a delayed sample. Absent when no
	// sample ever differed.
	HoldSequence uint64 `json:"hold_sequence,omitempty"`
}

// DelegateUsageData reports cumulative model-token usage for a stable delegate
// snapshot.
type DelegateUsageData struct {
	InputTokens     int64 `json:"input_tokens"`
	OutputTokens    int64 `json:"output_tokens"`
	CacheReadTokens int64 `json:"cache_read_tokens"`
	TotalTokens     int64 `json:"total_tokens"`
}

// DelegateWorktreeData reports the retained isolated-worktree state attached
// to a stable delegate snapshot.
type DelegateWorktreeData struct {
	Path    string `json:"path"`
	Branch  string `json:"branch"`
	HeadSHA string `json:"head_sha"`
	Ahead   int    `json:"ahead"`
	Dirty   bool   `json:"dirty"`
}

// PluginLoadedData is the payload for an EventPluginLoaded event.
type PluginLoadedData struct {
	Name       string `json:"name"`
	Dir        string `json:"dir"`
	SkillCount int    `json:"skill_count"`
	AgentCount int    `json:"agent_count"`
	MCPCount   int    `json:"mcp_count"`
	// ManifestFlavor is which manifest directory the plugin loaded from:
	// "claude" (.claude-plugin) or "codex" (.codex-plugin).
	ManifestFlavor string `json:"manifest_flavor,omitempty"`
	// ManifestPath is the absolute path of the loaded plugin.json.
	ManifestPath string `json:"manifest_path,omitempty"`
}

// ToolInventoryData is the payload for an EventToolInventoryChanged event.
// Tools is the session's complete registered inventory after the change.
type ToolInventoryData struct {
	Tools []appwire.EvenerToolInfo `json:"tools,omitempty"`
}

// HookStartData is the payload for an EventHookStart event.
type HookStartData struct {
	Event      string `json:"event"`
	HookType   string `json:"hook_type"`
	Matcher    string `json:"matcher"`
	PluginName string `json:"plugin_name"`
}

// HookEndData is the payload for an EventHookEnd event.
type HookEndData struct {
	Event      string `json:"event"`
	HookType   string `json:"hook_type"`
	Matcher    string `json:"matcher"`
	PluginName string `json:"plugin_name"`
	ExitCode   int    `json:"exit_code"`
	DurationMS int64  `json:"duration_ms"`
}

// ForkSummaryData is the payload for an EventForkSummary event.
type ForkSummaryData struct {
	Turn int `json:"turn"`
}

// PromptLoadedData is the payload for an EventPromptLoaded event.
type PromptLoadedData struct {
	Label string `json:"label"`
	Size  int    `json:"size"`
}

// GoalContinuationData is the payload for an EventGoalContinuation event. Text is
// a compact human-facing marker for the continuation (e.g. "Continuing toward:
// <objective>"), NOT the full rendered continuation prompt — that scaffolding goes
// to the model via the steering turn and is kept out of the UI projection.
type GoalContinuationData struct {
	Text string `json:"text"`
	// StableTurnID names the turn this continuation opens, so the AppWire
	// projection adopts the daemon's own id instead of minting one its
	// mutation preconditions will not accept. Empty means unnamed, which is
	// what a session nobody serves does. Mirrors UserInputData.
	StableTurnID string `json:"stable_turn_id,omitempty"`
}

// GoalEndedData is the payload for an EventGoalEnded event. It reports the
// terminal goal status, the reason the loop stopped, and how many continuation
// turns were taken.
type GoalEndedData struct {
	Status     string `json:"status"`
	Reason     string `json:"reason,omitempty"`
	Iterations int    `json:"iterations"`
}

// GoalStateData is the complete client-facing state of a session goal.
type GoalStateData struct {
	Objective  string `json:"objective"`
	Status     string `json:"status"`
	Iterations int    `json:"iterations"`
}

// GoalUpdatedData is the payload for EventGoalUpdated. Goal is deliberately
// not omitempty: nil is an explicit clear and must serialize as "goal":null.
type GoalUpdatedData struct {
	Goal *GoalStateData `json:"goal"`
}

// NotesUpdatedData carries the session whiteboards after a mutation.
type NotesUpdatedData struct {
	HumanNote string `json:"human_note"`
	AgentNote string `json:"agent_note"`
}

// UrlsUpdatedData carries the session URL list after a mutation.
type UrlsUpdatedData struct {
	URLs []SessionURLData `json:"urls"`
}

// SessionURLData is one URL list entry on the event stream.
type SessionURLData struct {
	ID      string `json:"id"`
	URL     string `json:"url"`
	Label   string `json:"label,omitempty"`
	AddedBy string `json:"added_by,omitempty"`
	AddedAt int64  `json:"added_at,omitempty"`
}

// EnvironmentData is the payload for an EventEnvironment event.
type EnvironmentData struct {
	TurnID string `json:"turn_id"`
	Text   string `json:"text"`
}

// EnvironmentChangedData is the payload for an EventEnvironmentChanged event.
type EnvironmentChangedData struct {
	WorkingDir string `json:"working_dir"`
}

// TurnEndedData is the payload for an EventTurnEnded event.
type TurnEndedData struct {
	TurnDurationMS int64 `json:"turn_duration_ms"`
}

// RoundStartedData is the payload for an EventRoundStarted event.
type RoundStartedData struct {
	Authorship *schema.TranscriptAuthorship `json:"authorship,omitempty"`
	RoundID    string                       `json:"round_id"`
}

// RoundEndedData is the payload for an EventRoundEnded event.
type RoundEndedData struct {
	RoundID string `json:"round_id"`
}

// ExecutionStartedData is the payload for an EventExecutionStarted event.
type ExecutionStartedData struct {
	TurnID string `json:"turn_id"`
}

// ExecutionFirstRecordedData identifies the first entry recorded for an
// execution. It is provenance, not a promise that this remains the frontier.
type ExecutionFirstRecordedData struct {
	TurnID string `json:"turn_id"`
}

// ExecutionEndedData is the payload for an EventExecutionEnded event.
type ExecutionEndedData struct {
	TurnID string `json:"turn_id"`
	// Status is how the execution ended: completed, failed or interrupted —
	// the status its completion entry records, or the status the input loop
	// saw when no completion entry was recorded.
	Status string `json:"status"`
}

// TurnStartedData is the payload for an EventTurnStarted event.
type TurnStartedData struct {
	// TurnID is the identity the daemon's mutation preconditions accept for
	// this turn. Empty when the daemon could not reserve one -- an interrupt is
	// already pending, or another mutation still owns the slot -- in which case
	// the AppWire projection mints its own id, closes and opens the turn as
	// usual so its items stay separate, and publishes NO active status for it.
	// Announcing active would render Stop and Steer against an id the daemon
	// does not hold, and every control they offer would be rejected with
	// nothing shown (kata 2f41): worse than the absent buttons an unnameable
	// turn already gets.
	TurnID string `json:"turn_id,omitempty"`
	// GoalResume marks a silent goal resumption: this process's drain decision,
	// not a turn property.
	GoalResume bool `json:"-"`
}

// SubLMUsageData is the payload for an EventSubLMUsage event. It reports billed
// token usage from one single-shot sub-LM completion (including schema-validation
// failures where provider tokens were spent).
type SubLMUsageData struct {
	QueryID        string    `json:"query_id,omitempty"`
	AttemptGroupID string    `json:"attempt_group_id,omitempty"`
	CellID         string    `json:"cell_id,omitempty"`
	OuterCallID    string    `json:"outer_call_id,omitempty"`
	RequestedRoute string    `json:"requested_route,omitempty"`
	ActualRoute    string    `json:"actual_route,omitempty"`
	Usage          llm.Usage `json:"usage"`
	DurationMS     int64     `json:"duration_ms,omitempty"`
	Status         string    `json:"status,omitempty"`
}

// CodeCallActivityData is the payload for an EventCodeCallActivity event. It
// reports live activity inside a run_code cell.
type CodeCallActivityData struct {
	OuterCallID    string `json:"outer_call_id,omitempty"`
	InnerCallID    string `json:"inner_call_id,omitempty"`
	CellID         string `json:"cell_id,omitempty"`
	Kind           string `json:"kind"` // "tool" | "llm" | "phase" | "log"
	Name           string `json:"name,omitempty"`
	Intent         string `json:"intent,omitempty"`
	Phase          string `json:"phase,omitempty"`
	Status         string `json:"status,omitempty"` // "started" | "completed" | "error"
	DurationMS     int64  `json:"duration_ms,omitempty"`
	Error          string `json:"error,omitempty"`
	LaunchedHandle string `json:"launched_handle,omitempty"`
}
