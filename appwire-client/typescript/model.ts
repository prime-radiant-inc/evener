// UI-ready thread/turn/item model. reducer.ts folds wire shapes (Thread,
// Turn, ThreadItem, AnyNotification, ...) from ./types.gen.ts into this
// shape; components should only ever read this model, never the wire types
// directly.

import type { HarnessDiagnosticReport } from "./errors";
import type { HistoryServingFacts } from "./historyServing";
import type {
  ACPPermission,
  CommandDescriptor,
  ConversationProvenanceState,
  EvenerDelegateInfo,
  EvenerSkillInfo,
  EvenerTurnSlots,
  EvenerUsage,
  GoalState,
  OverlayItem,
  PendingAskCall,
  PendingMutation,
  QueueState,
  SandboxEscalationRequested,
  SessionURL,
  TaskAggregate,
  ThreadAccess,
  ThreadCapabilities,
  ThreadItemOutlineMeta,
  ThreadItemPosition,
  ThreadStatus,
  ThreadTurnsListResponse,
  TranscriptAuthorship,
} from "./types.gen";

// A single image handle on an item: `src` is the already-resolved fetch URL
// (reducer.ts keeps the wire's url ?? path ?? name ?? source precedence for
// it), while name/path/source are the wire's own separate fields carried
// through UNRESOLVED alongside it — restoring the provenance a renderer
// needs to caption an image (or, later, group it by where it came from)
// instead of the reducer collapsing every image down to whichever field won
// that fallback and discarding the rest. source only ever comes
// from an OutputImage (a tool result); an InputItem (a user-sent or steered
// image) has no such field and never populates it.
export interface ItemImage {
  src: string;
  name?: string;
  path?: string;
  source?: string;
}

/** A file the user attached to a turn (wire ThreadItem.files). The hub owns no
 * served URL for these bytes, so the model carries the wire's metadata as it
 * arrived; `marker` is the composer marker the user's text named. */
export interface ItemFile {
  name: string;
  mediaType?: string;
  size: number;
  sha?: string;
  path?: string;
  marker?: number;
}

export interface ItemModel {
  authorship?: TranscriptAuthorship;
  id: string;
  turnId: string;
  // Stable identity across historical/live projections. Display ids can be
  // minted differently for the same persisted transcript item.
  transcriptKey?: string;
  position?: ThreadItemPosition;
  // The item's 1-based position in the parent transcript's ENTRY list (wire
  // ThreadItem.transcriptEntryIndex), counting every entry - user, assistant,
  // checkpoint - not just the ones that opened a turn. transcriptKey above is
  // what a thread/fork divergence position is actually sent as
  // (ThreadForkParams.sourceItemKey, parsed by
  // cmd/evener-hub/app_threadlifecycle.go's parseSourceItemKey into this same
  // index before it feeds agent.ForkSessionAtUserTurn). turnId is NOT
  // interchangeable with either - a replayed transcript numbers turn_N off
  // the entry index and makes the two look equal, but every live minter
  // numbers turns off its own counter.
  // Undefined when the wire carried none, which means "no persisted transcript
  // position" and never entry 0; a fork affordance must refuse rather than
  // guess (see UserMessageItem.tsx).
  transcriptEntryIndex?: number;
  clientMutationId?: string;
  // Wire ThreadItem.conversationInputIds: the conversation inputs a recorded
  // user item speaks for. A promotion or drain records its own
  // clientMutationId but inherits the consumed entry's input ids, so this is
  // what ties a delivered message back to the queue entry another client
  // consumed (see recordedInputLineage).
  conversationInputIds?: string[];
  // Wire ThreadItem.observation.answerToTurnIds: the pending question
  // executions (by turn id) this accepted input resolved — the server-stamped
  // link naming the ask round a reply answers (issue #5836). Undefined for
  // ordinary messages, for answers from a daemon that predates the
  // observation, and for any item whose wire carried no observation; a
  // consumer must fall back to the composed "[answers]" text shape there.
  // Names the QUESTION's turn, not the reply's own turn.
  answerToTurnIds?: string[];
  // Wire ThreadItem.observation.resolvedAskCalls: admission's per-call
  // evidence behind answerToTurnIds — the exact ask_user calls (execution
  // turn AND call id) this input's admission CAPTURED (issue #6323). It is
  // the captured set, not a record of which calls this reply cleared: two
  // fenced replies admitted against the same pending revision can carry the
  // same capture, and the first to settle clears those calls. The link above
  // collapses a whole execution to one turn, so several calls in one
  // execution share it; this list names WHICH calls were captured, and a
  // ask row is identified by its own (turnId, callId). How a client uses that
  // identity to choose a recap is a display decision this field does not make:
  // the shipped clients still select recaps from the turn link and the reply
  // text. Undefined for ordinary messages, for unfenced
  // whole-set answers (which record no call list), for any answer from a
  // daemon that predates the field, and on a BOUNDED read that omitted the
  // list to fit its page. Undefined too for a fenced inline steer answering a
  // question in its own still-running execution: the projection emits an
  // observation only when the answer has a recorded turn link, and that steer
  // records none, so the captured calls never reach the wire. The reverse is
  // not a symmetric absence — the turn links EXCLUDE the active execution,
  // while a published call list can still contain calls captured there — so
  // this list is never merely the turn links at call granularity. Today's
  // selector still chooses recaps from the turn link and the reply text, which
  // is what an absent list leaves it with; choosing recaps from this list is
  // the recap follow-up. An omitted list arriving with a positive
  // resolvedAskLegacyCount is not the same absence as a reply that never had
  // one: the count still says unnamed questions were captured, so a composed
  // line cannot be proven to belong to a named call.
  resolvedAskCalls?: PendingAskCall[];
  // Wire ThreadItem.observation.resolvedAskLegacyCount: how many questions
  // admission's capture ALSO held WITHOUT being able to name them, restored
  // from records that predate call ids (issue #6323). Their headers never reach
  // the wire, so a composed answer line cannot be attributed to a named call
  // while this is nonzero - one of these may share the header the line names.
  // The count is evidence about attribution, not a display rule: deciding what
  // a client shows from it is the recap follow-up, and the shipped clients
  // still select recaps from the turn link and the reply text. A bounded read
  // KEEPS this count even when it omits the call list, because the count is
  // what makes the omission safe to read: an omitted list with a positive
  // count is not the same absence as a reply that never carried one. Undefined
  // when every captured question is named.
  resolvedAskLegacyCount?: number;
  actor?: import("./types.gen").SessionActor;
  type: string; // wire ThreadItem.type verbatim
  text: string; // settled text
  pendingText?: string[]; // in-flight delta chunks (join on complete)
  toolName?: string;
  callId?: string;
  argumentsJSON?: string;
  // Tool-call intent — the wire ThreadItem.description, surfaced for the
  // subagent Activity feed. Dropped historically by wireItemToModel; now carried.
  description?: string;
  // The wire ThreadItem.eventKind: a stable typed discriminator naming what a
  // systemMessage item is ("system_prompt", "compaction", "skill_activated",
  // …; appwire.ThreadItemEventKind* on the Go side). The transcript renderer
  // classifies scaffold/system items off this typed field instead of guessing
  // from the item's char count. Empty/undefined for non-system
  // items and for a system item projected by a daemon predating a given kind.
  eventKind?: string;
  // The wire's steering kind (events.SteeringKind* on the Go side): what the
  // daemon injected, named at the injection site. The transcript labels a
  // steer from this rather than pattern-matching its prose. Undefined for
  // non-steering items, for user-sourced steering, and for a steer projected
  // by a daemon predating the field — in which case the UI shows no kind.
  steeringKind?: string;
  // Structured detail behind a system item's prose text (wire ThreadItem.raw),
  // e.g. `{roundTimings: {...}}` for a round_timings item - lets a renderer
  // read real numbers instead of re-parsing the human-readable text.
  // Undefined for every item type that doesn't attach one.
  raw?: unknown;
  output?: string;
  // Tool-result error text (wire ThreadItem.error): populated instead of
  // output when a tool call failed or was denied. The wire projects item
  // status "completed" even for an errored call (internal/appprojector and
  // internal/apptranscript both hardcode it - a Go follow-up), so error
  // PRESENCE, not status, is what distinguishes a failed/denied call (e.g. a
  // denied ask_user) from a clean completion. Carried on both the live
  // item/completed and the snapshot/reload paths (both fold through
  // reducer's wireItemToModel).
  error?: string;
  // Wire ThreadItem.prevalOnly: true when `error` came from the
  // daemon rejecting the call before it ever reached the tool's real
  // execution (an unknown tool name, or arguments still failing schema
  // validation after repair) - a malformed request the model made, not a
  // real tool run that failed or was denied. Meaningless when `error` is
  // undefined. Renderers use this, together with whether a later call to
  // the same tool succeeded, to tell a self-corrected bounce apart from a
  // genuine failure worth staying open forever.
  prevalOnly?: boolean;
  // A shell tool call's process exit code, promoted onto the settled item as a
  // typed wire field (ThreadItem.exitCode, wire-honesty spec Part A). undefined
  // for a still-running/backgrounded call, for any non-shell tool, and for an
  // old daemon that doesn't populate it (the shell descriptor then falls back
  // to parsing the output footer text). A real 0 is a clean exit, distinct from
  // undefined — never conflate the two.
  exitCode?: number;
  images?: ItemImage[];
  outputImages?: ItemImage[];
  files?: ItemFile[];
  status?: string;
  source?: string;
  reasoningSummaries?: string[][]; // per summaryIndex chunk lists
  startedAt?: string;
  completedAt?: string;
  // Client-observed arrival times stamped by the reducer from its `now`
  // parameter (never a clock read) — NOT wire truth: the wire never carries
  // reasoning timestamps at all (reasoning ThreadItems get no StartedAt/
  // CompletedAt on either the live projector or the historical reader; see
  // reducer.ts's appendReasoningDelta comment for the file:line receipts).
  // Consumers should prefer the wire startedAt/completedAt pair above when
  // present and fall back to these only when it is absent. Hydrated/
  // historical items never carry these — only a reducer that has actually
  // observed the item live stamps them.
  observedStartedAt?: string;
  observedCompletedAt?: string;
  // Populated only by the reducer's `case "warning"` fold (see reducer.ts);
  // undefined for every other item.
  warning?: { source?: string; title?: string; hint?: string; code?: string };
  /** The wire ThreadItem.version: the highest contributing entry ordinal + 1.
   * Merges keep the higher version; undefined on overlay items and on items
   * from a pre-v6 read. */
  version?: number;
  /** The wire ThreadItem.roundId: the round an ASSISTANT-projected item came
   * from. History holding it covers that round's overlay streams. */
  roundId?: string;
  /** The wire ThreadItem.completedAtEntry: on a tool item, the entry ordinal + 1
   * of the TOOL_RESULTS entry that completed it. Once set, the overlay's
   * execution state for the item is dropped. */
  completedAtEntry?: number;
  /** Set on display items the overlay contributes: the OverlayItem.key of a
   * stream, preview, notice or unmatched tool item, and of the tool overlay
   * laid over a history item (whose id and version stay the history item's).
   * Undefined on plain history items. */
  overlayKey?: string;
  /** The wire ThreadItem.bodyOmitted: this row's body (tool arguments, output,
   * raw payload, long text) was stripped by an outline view, and the view's
   * preview fields stand in for it until the body is fetched. */
  bodyOmitted?: boolean;
  /** The wire ThreadItem.bodyBytes: the serialized size of the body an
   * outline view omitted, when the daemon measures one. */
  bodyBytes?: number;
  /** The wire ThreadItem.ephemeralFlush: a live row every read re-delivers
   * while it is still ephemeral, so a read whose snapshot grew past held
   * history supersedes the copy held until then. Never persisted. */
  ephemeralFlush?: boolean;
  /** The wire ThreadItem.outlineMeta: the indexed summary an outline view
   * keeps in place of a stripped body. */
  outlineMeta?: ThreadItemOutlineMeta;
}

export interface TurnModel {
  id: string;
  status: string;
  items: ItemModel[];
  startedAt?: string;
  completedAt?: string;
  durationMs?: number;
  usage?: unknown;
  cost?: unknown;
  error?: unknown;
  /** The wire Turn.version: the highest contributing entry ordinal + 1.
   * Merges keep the higher version; undefined on a placeholder turn the overlay
   * opened before history held the turn, and on pre-v6 reads. */
  version?: number;
}

// SYSTEM_PRELUDE_TURN_ID is the synthetic turn id for content that belongs
// before the session's first real turn - appwire.SystemPreludeTurnID on the
// wire. apptranscript.PreludeTurn's system-prompt scaffold and appprojector's
// bundled SESSION_START-time announcements (plugin loads, prompt-loaded
// notices) both use it, so a transcript whose only turn is this one has never
// had a real turn: the session is dormant. It is also the one turn
// id that fixes its own POSITION - reducer.ts and the hub's snapshot reduction
// (server/appwire_turns.go) both place it at the front of the transcript
// however late its first frame arrives. Real turns always use "turn_N"
// (N >= 1), so this can never collide with one.
//
// It lives here, in the protocol layer's model home, because both the reducer
// that places the turn and the panes that classify it need the same literal;
// model.ts is the one module both already import, and it is free of side
// effects, so reaching for the id never drags in a renderer registration.
export const SYSTEM_PRELUDE_TURN_ID = "turn_system";

// A model call that failed with a retryable error and is waiting to be tried
// again. Attempt counts retries (the first retry is 1); maxAttempts is the whole
// budget including the initial try, so "attempt 9 of 11" renders without the
// client knowing the daemon's retry policy.
export interface ModelRetryState {
  attempt: number;
  maxAttempts: number;
  delayMs: number;
  errorClass?: string;
  statusCode?: number;
  turnId?: string;
  // The retrying call's model (wire ThreadModelRetryParams.model), undefined
  // for a daemon predating the field. Unnarrowed - a fallback chain walk
  // means this can equal or differ from ThreadModel.model; LivenessLine.tsx
  // decides whether to name it (design doc Component 1's model-identity rule).
  model?: string;
  // Wall-clock ms since the retry group's first attempt (one model call,
  // spanning every retry within it) - a snapshot the daemon took when it
  // reported THIS attempt, not a value that ticks locally between reports.
  groupElapsedMs: number;
  // The honest denominator to render instead of maxAttempts: the same policy
  // budget until the group has a consume-phase failure, then the early-stop
  // bound that will actually apply (events.ModelRetryData's own doc comment).
  // Rendering maxAttempts once the two diverge promises retries the early-
  // stop rule won't spend.
  attemptCap: number;
  // Client stamp (the reducer's own `now`) of when this notification was
  // processed - not wire data. LivenessLine.tsx compares it against
  // lastFrameAt/now to tell "still waiting" from "in progress" without a new
  // event kind (design doc Component 1: "delay expired, or a delta arrived").
  receivedAt: number;
}

// The retrying call's recorded model output as the last LIVE observation left
// it (transcriptHistory's readCarriesNewModelOutput). A saved-index /
// failed-live fallback read may not retire the wake's zero-delay chip, but its
// merge still adopts the output it carries into held history; comparing the
// next live read against that enriched cache alone would call the same version
// old and leave the chip standing (#7391). Keyed by the wait whose wake chip it
// protects, so a later wait or turn never reads it.
export interface QuotaRetryOutputBaseline {
  // The ended stamp of the wait whose wake left the zero-delay chip.
  waitStamp: number;
  turnId: string;
  // [itemIdentity, version] pairs; an absent wire version stays undefined,
  // which the novelty comparison reads as the lowest.
  versions: ReadonlyArray<readonly [string, number | undefined]>;
}

// CapabilitySource names the frame that last wrote ThreadModel.capabilities.
// "read" is a thread/read snapshot, "statusFrame" a thread/status/changed that
// carried a set, and "none" a model that has only ever held what its first read
// gave it. The two writers are the only ones there are (reducer.ts), which is
// itself the point: if a client is holding a set that disagrees with the status
// beside it, one of exactly two frames put it there.
export type CapabilitySource = "read" | "statusFrame" | "none";

export interface ThreadDiagnostics {
  // Owning session's loaded inventory for live completion, never controller discovery.
  commands?: CommandDescriptor[];
  // Snapshot-only plugin inventory. An absent diagnostics object, or an
  // object without plugins, means the daemon could not provide the inventory;
  // an empty array is an authoritative empty inventory.
  plugins?: Array<{ name: string }>;
  // Snapshot-only tool inventory. An absent diagnostics object, or an object
  // without tools, means the daemon could not provide the inventory; an empty
  // array is an authoritative empty inventory.
  tools?: Array<{ name: string; source: string }>;
}

/**
 * The recorded history a thread holds and the read identity it was taken
 * under (spec "Recorded length", "Reads", "Live history notifications").
 * reducer.ts owns every field; stores read `invalidatedAtGeneration` and
 * `failed` to decide when to issue a read and what to show.
 */
export interface HistoryState {
  /** The boot generation token the held history was read under ("" before any
   * v6 read). See bootGeneration.ts's compareBootGeneration. */
  bootGeneration: string;
  /** The resync epoch the held history was read under. Adopted only from
   * successful latest-window reads. */
  epoch: number;
  /** The held snapshot's index incarnation: compared by equality only. */
  incarnation?: string;
  /** The held snapshot's recorded length: the latest-window read's or accepted
   * live history/updated watermark, which is what a request's heldSnapshot
   * names unless `wholeLength` stands below it. */
  length: number;
  /** Set while a read that ended without an answer is owed: the length up to
   * which nothing is missing. Later updates still move `length` and show their
   * rows, but only a read from here can name what lies between. A request's
   * heldSnapshot and a saved copy name this length; an answer that states its
   * own cut ends it. */
  wholeLength?: number;
  /** The latest-window read's length watermark for `pageDisposition`, set once
   * live `history/updated` frames advance `length` past it (omitted when
   * `length` is already the latest-window read's length). */
  readLength?: number;
  /** The highest request generation whose latest-window response was applied. */
  appliedGeneration: number;
  /** The newest request generation issued for this thread (issueLatestWindowRead).
   * Never reset, not even when a read replaces the whole history. */
  issuedGeneration: number;
  /** Set while the thread is invalid (a higher boot generation, a newer epoch,
   * another incarnation, a resync push, or invalidateHistory on reconnect): the
   * newest request generation issued when it was last invalidated. Nothing
   * merges until a latest-window response to a later generation replaces the
   * whole history. A newer signal while invalid moves it again, so a store
   * issues a latest-window read whenever this value changes (after the one in
   * flight, if any, returns and is dropped). */
  invalidatedAtGeneration?: number;
  /** While invalid: the newest boot generation and epoch that invalidated the
   * thread. The replacing read must be no older, and only a newer signal
   * re-arms the thread. */
  awaited?: { bootGeneration: string; epoch: number };
  /** The incarnation an update or page announced while invalidating: backfill
   * pages from it wait in `deferredPages` until its latest window applied. */
  pendingIncarnation?: string;
  /** Pages of `pendingIncarnation`, merged after its latest window replaces. */
  deferredPages: ThreadTurnsListResponse[];
  /** Closed ranges observed by normal serving-fact pages under this history
   * identity. Their snapshot lengths fence older omissions and additions,
   * independently of the latest-window completeness in `length`. Absence
   * records no page authority. */
  replacementScopes?: {
    from: ThreadItemPosition;
    to: ThreadItemPosition;
    representedSnapshot: number;
    /** The highest entry ordinal the observation returned: the boundary of
     * what it can have omitted. Row versions use this same ordinal scale;
     * `representedSnapshot` counts transcript bytes and never bounds them. */
    representedOrdinal?: number;
  }[];
  /** The one diagnostic to show while the thread's history failed
   * (ErrorTranscriptHistoryFailed). History is held unchanged and nothing
   * merges until a latest-window read succeeds; the overlay keeps updating. */
  failed?: string;
  /** The recorded turns, in display order, with their items ordered by
   * position. ThreadModel.turns is this plus the overlay. */
  turns: TurnModel[];
  /** The oldest outline position the held history covers. A bounded outline
   * read names its own cut here; undefined on a complete read and on a client
   * that only ever held full reads. */
  oldestOutlinePosition?: ThreadItemPosition;
  /** Whether the held outline covers the whole recorded history. A bounded
   * outline read reports false when older chunks remain on the server; absent
   * on a full read and on clients predating outline reads. */
  outlineComplete?: boolean;
}

// Orders by (entry, item, sub). An item with no position sorts after every
// positioned one. History merges and persisted range validation share it.
export function comparePositions(left: ThreadItemPosition | undefined, right: ThreadItemPosition | undefined): number {
  if (!left || !right) return left ? -1 : right ? 1 : 0;
  return left.entry - right.entry || left.item - right.item || (left.sub ?? 0) - (right.sub ?? 0);
}

/** Older-history frontier provenance (#5585). A cursor is opaque, so
 * `"unknown"` and `"none"` are sentinels the source never returns. */
export type OlderFrontier = "unknown" | "none" | (string & {});

/** Rows a read found missing between its window and older rows already held.
 * olderCursor continues above the gap; the run of rows below it keeps its own
 * continuation here. */
export interface OlderGap {
  /** The newest and the oldest row of the run held below the gap. */
  to: ThreadItemPosition;
  from: ThreadItemPosition;
  /** What continues below `from`; "unknown" when nothing usable does. */
  olderCursor: string | undefined;
  olderFrontier: OlderFrontier;
  /** The next gap further down. */
  below: OlderGap | undefined;
}

export function hasForeignHarness(thread: Pick<ThreadModel, "harness">): boolean {
  return !!thread.harness && thread.harness !== "evener";
}

/** A saved foreign thread must reconnect before either client may submit a prompt. */
export function needsHarnessReconnect(thread: Pick<ThreadModel, "harness" | "resumeRequired">): boolean {
  return hasForeignHarness(thread) && thread.resumeRequired === true;
}

/**
 * Why a foreign thread's harness generation can take no more input, or
 * undefined while none has failed. A native session resting on a failed turn
 * carries a failure title too, but its transcript already shows that failure.
 */
export function harnessFailedTitle(
  thread: Pick<ThreadModel, "harness" | "status" | "failureTitle">,
): string | undefined {
  if (!hasForeignHarness(thread) || thread.status.type !== "systemError") return undefined;
  return thread.failureTitle || undefined;
}

export interface ThreadModel {
  ref: string;
  servingFacts?: HistoryServingFacts;
  parentRef?: string;
  // The wire's EvenerThread.kind. Fork children must not charge their
  // inherited prefix to their own token total (threadUsage.ts's sessionTokens).
  kind?: string;
  threadId: string;
  // The serving session image bytes belong to (the wire Thread.sessionId at
  // hydrate, falling back to the thread id exactly as the hub's
  // stampThreadImageURLs does). reducer.ts rebuilds sha-addressed
  // /s/{route}/images/{sha} fallbacks from this — never from ref, which can
  // be a stable workspace alias for a different session than the one that
  // served the bytes. Optional so models assembled by hand (test fixtures,
  // dev harnesses) keep compiling; the reducer falls back to threadId there.
  imageSessionId?: string;
  // The current daemon/session instance behind this stable ref. Clear uses
  // it as the fencing precondition so an intent cannot replace a newer
  // instance that took the ref after a reconnect or restart.
  instanceId?: string;
  name: string;
  status: ThreadStatus;
  /** Foreign runtime on the owning host. Native sessions omit it. */
  harness?: string;
  // The envelope failure's title (EvenerThread.Failure.Title). On a foreign
  // thread it explains a failed harness generation (a restore failure or a
  // mid-flight vendor exit), which no transcript row carries. On a native
  // session it is the headline of the failed turn the session rests on, or of
  // the usage limit a working one waits out. harnessFailedTitle tells them
  // apart. Snapshot-authoritative like the harness identity: a fresh read
  // without it clears a held title.
  failureTitle?: string;
  // The thread's last harness failure (EvenerThread.harnessFailure and its
  // hub-rendered harnessFailureText), kept together because the clients render
  // them as one unit. Snapshot-only and snapshot-authoritative like failureTitle:
  // a read without it clears a held diagnostic.
  harnessFailure?: HarnessDiagnosticReport;
  // ResumeRequired is the hub's recovery fence, carried straight from
  // appwire.EvenerThread.ResumeRequired on the snapshot: recovery stopped this
  // session and every action waits for an explicit thread/resume, while saved
  // transcripts and shared notes stay readable. The SharedNotes capability is
  // deliberately retained while fenced, so this flag is the only model signal
  // separating a fenced live+idle session from an editable one. Snapshot-only:
  // an explicit resume re-hydrates the model with the flag cleared.
  resumeRequired?: boolean;
  // ResumeOnlyFoldable is the hub's own admission answer, carried straight from
  // appwire.EvenerThread.ResumeOnlyFoldable on the snapshot: a turn/start sent
  // right now would be admitted under the resume-only carve-out, so the send
  // folds the pending resume into itself. The hub stamps it only when that
  // admission would actually succeed, which is why the client keys its Send
  // offer on this bit rather than inferring the shape from resumeRequired plus
  // a missing send capability - that same overlay also clears send for a Stop
  // drain, an unconfirmed force-stop exit, the connection-recovery fence, and
  // a daemon on an incompatible protocol. Snapshot-only: a resume that clears
  // the fence re-hydrates the model without it.
  resumeOnlyFoldable?: boolean;
  /** The session's immutable start-time Manager property, projected by its daemon. */
  manager?: boolean;
  // The provider instance the snapshot named for the running model
  // (Thread.evener.profile), kept apart from model/modelProvider because it is
  // what makes a snapshot's raw model id addressable as "provider/model".
  // thread/model/changed names the provider itself, and the reducer stores it
  // here too: an equal provider/model pair must stay addressable after a live
  // switch. Absent from a daemon that reports no profile.
  modelProfile?: string;
  modelProvider: string;
  model: string;
  reasoningEffort?: string;
  // The tier the session's model runs at while reasoningEffort is unset (wire
  // EvenerThread.defaultReasoningEffort): what an unset "(default)" effort
  // actually means. Undefined when the model does not reason, the row is
  // unresolved, or the daemon predates it. Replaced with the rest of the
  // reasoning profile on thread/model/changed.
  defaultReasoningEffort?: string;
  visionModel: string;
  askPending: boolean;
  // The wire's awaited-answer wait (EvenerThread.awaitingAnswer): the agent
  // ended its turn on communicate_next send_and_await_answer and the human has
  // not replied. Wire-authoritative like askPending: hydrate sets it from the
  // snapshot, and thread/status/changed refreshes it under the same
  // absent-means-no-update rule.
  awaitingAnswer: boolean;
  // Surface-on-entry snapshot of blocked sandbox-exemption approval cards
  // (M7) — appwire/types_thread.go's ThreadEvener.PendingEscalations doc comment: "a
  // HUMAN-CLIENT field only ... never part of the model's transcript or any
  // model-visible projection." THREAD-level, never a turn item; always an
  // array (hydrateThread defaults an absent wire value to []).
  pendingEscalations: SandboxEscalationRequested[];
  pendingAcpPermissions?: ACPPermission[];
  // The display structure every consumer reads. For a v6 read it is derived
  // from `history` and `overlay` (reducer.ts): recorded turns ordered by their
  // first item's position, tool state laid over in-progress items, notices at
  // their anchors, and streams and previews at the end of their turn.
  turns: TurnModel[];
  activeTurnId?: string;
  /** The recorded history behind `turns`. Absent on a model built from a pre-v6
   * read or assembled by hand, which then merges no versioned history. */
  history?: HistoryState;
  /** The live overlay (streams, previews, running tools, notices) by
   * OverlayItem.key. Replaced by every read; absent where `history` is. */
  overlay?: Record<string, OverlayItem>;
  /** The running turn (thread/status/changed's activeTurnId; the read's
   * evener.activeTurnId). An inProgress turn displays as running only while it
   * is this one (itemFailure.ts's displayTurnStatus). */
  runningTurnId?: string;
  queue: QueueState | null;
  pendingMutations?: PendingMutation[];
  /** The starts among `pendingMutations` whose arrival showed that no queued
   * message is parked ahead of them. Only the frames tell: neither the set nor
   * the queue says which of a start and a queued message came first. */
  startsDue?: readonly string[];
  /** The read behind this model could not tell which input still waits
   * (withHeldWaitingInput). */
  waitingInputUnknown?: boolean;
  // The daemon's materialized conversation provenance. `retiredInputs` names
  // inputs that ended before reaching canonical history (a canceled or
  // failed-before-recording message), which is the only durable evidence a
  // pending row has that its message will never arrive.
  conversationProvenance?: ConversationProvenanceState;
  tasks: TaskAggregate | null;
  // Snapshot-only catalogs from the owning thread/read. Live completion uses
  // commands directly, the separate palette still scopes its global plugins.
  diagnostics?: ThreadDiagnostics;
  // Stable delegates are controller-fold snapshots, never activation jobs.
  // Live updates are fenced by projectionRevision; latestActivityAt is
  // independently max-merged because transcript activity is durable outside
  // the lifecycle event sequence.
  delegates?: EvenerDelegateInfo[];
  skills?: EvenerSkillInfo[];
  turnSlots?: EvenerTurnSlots | null;
  // Bumped (to the reducer's frame time) by every evener/job/started and
  // evener/job/finished for this thread; the jobs panel re-fetches its list when
  // this changes. null until the first push arrives.
  jobsUpdatedAt: number | null;
  // The root activity tree's monotonic lifecycle revision. Null until a
  // evener/jobs/treeUpdated notification names this thread as the root whose tree
  // changed.
  jobsTreeRevision: number | null;
  olderCursor?: string;
  /**
   * The provenance of the older-history frontier (#5585). `"unknown"`: no
   * accepted source read has named one — a cache seed, or a model assembled by
   * hand. `"none"`: a source read or page named no older history. Any other
   * value is the opaque cursor the source returned.
   *
   * `olderCursor` alone cannot tell an unknown frontier from a source-named
   * "no more history", so consumers that need that distinction read this
   * field, treating an absent value as `"unknown"` (olderFrontierOf).
   */
  olderFrontier?: OlderFrontier;
  /** The oldest row held without a gap up to the live end, when olderCursor
   * stands above it: a hub that pages from a position is asked from here, so
   * no held row is loaded again (olderPageBefore). Never saved. */
  olderRebase?: ThreadItemPosition;
  /** The gap olderCursor pages into, while one is open. Never saved. */
  olderGap?: OlderGap;
  lastFrameAt: number; // liveness input
  // The in-flight model-call retry, when one is pending (evener/thread/modelRetry).
  // Liveness input, and deliberately NOT a lastFrameAt restamp: the model has
  // produced nothing, so the quiet/stall clock must keep running. This only
  // explains the silence it is already measuring. Sticky and cumulative
  // (design doc Component 1): survives deltas and other mid-grind item
  // completions (a systemMessage announcement, a user item) so a provider
  // grinding through retries never looks like the indicator vanished for no
  // reason. Cleared only on a turn boundary (turn/started, turn/completed) or
  // the completion of the model's own output item (assistant message,
  // reasoning, tool call) - see reducer.ts's applyNotification.
  modelRetry?: ModelRetryState;
  // The instant a model call waiting out a provider usage limit resumes by
  // itself, as an ISO string (wire: EvenerThread.Failure.ResumesAt, an
  // epoch-ms instant; absent for any failure that is not a wait, for a usage
  // limit with no known reset, and once the wait ends). Two producers: the
  // thread read's failure summary — the daemon samples its live quota wait
  // into the same failure summary a failed turn uses
  // (agent/session_state.go's RestingFailure) and carries it on a WORKING
  // thread, so a session that reloads can still say when its call resumes —
  // and a stamped live start announcement, which names the same instant as
  // its own resumesAt so a pane already open when the limit hits holds the
  // absolute deadline too. An unstamped frame (a daemon that predates the
  // stamp) installs none — there is no receipt clock — so an older daemon
  // shows no wait in the pane, period. The next read refreshes the instant,
  // and clears it with an explicit undefined when that read's failure names
  // no resume time.
  quotaResumesAt?: string;
  // The identity of the wait quotaResumesAt names: the daemon-issued
  // waitStartedAt sequence the wait's start announcement and the read's
  // failure summary both carry (EvenerThread.Failure.WaitStartedAt,
  // ThreadModelRetryParams.WaitStartedAt). A strictly increasing
  // per-session sequence — never a wall-clock instant, never the client's
  // receipt time — so a later wait of the same turn compares greater even
  // when the two waits' reset deadlines match exactly. Every ordering
  // decision between waits compares these stamps: never turn ids, which name
  // only the call site, and never clocks, which can repeat or step back.
  // An unstamped frame (a daemon that predates the stamp) installs no wait
  // at all — this field is what gates the install, so without it no deadline
  // and no chip arrive either — and an unstamped frame's only power is to
  // END a held wait by turn ownership. Produced by the same sources as
  // quotaResumesAt: the read's failure summary and a stamped start
  // announcement.
  quotaWaitStartedAt?: number;
  // The stamp of the newest wait whose end the client has observed, kept
  // after the wait's deadline, stamp and chip are gone. A frame whose own
  // stamp names a wait that already ended — a late start for the ended wait,
  // or a buffered read that captured the wait while it still stood — is not
  // news, whatever turn the frame names, so a late announcement cannot
  // restamp a wait the daemon already ended. Monotonic: a later wait's wake
  // moves it forward, never back.
  quotaWaitEndedStamp?: number;
  // The retrying call's output the last LIVE observation held, captured when a
  // saved-index / failed-live fallback read is about to merge that call's
  // post-wake output into held history (#7391). Only a zero-delay quota chip
  // consults it, and only for the wait its own stamp names.
  quotaRetryOutputBaseline?: QuotaRetryOutputBaseline;
  // Wave 5 T1: the following are all sourced from thread.evener
  // (appwire/types_thread.go's EvenerThread) and are SNAPSHOT-ONLY -
  // hydrateThread populates them, and applyNotification updates them ONLY
  // where a real notification actually carries the field (see each field's
  // own note below); everything else here is stale until the next
  // thread/read (e.g. a reconnect re-hydrate) and there is no live-push
  // wire-candidate yet.
  // Not snapshot-only, unlike its neighbours here: thread/status/changed
  // carries the set that goes with the status it announces, and the reducer
  // applies it. It has to, because the hub derives send/steer/
  // queue FROM whether a turn is in flight - a set cut before the turn
  // describes a session that no longer exists by the time the composer reads
  // it back. Absent on a status frame still means "no update".
  capabilities: ThreadCapabilities;
  // Which frame last WROTE capabilities. The symptom is a
  // working session drawn with no Stop, reported from live use and not
  // reproduced in three live measurements -- so the set itself is not enough
  // evidence: what matters is where it came from and what the thread looked
  // like when it arrived. Purely diagnostic; nothing renders off it.
  //
  // Optional because it is a breadcrumb rather than state: a model assembled
  // without one (test fixtures, and any future construction site with nothing
  // to say) reads as "none" rather than forcing every builder to answer a
  // question about provenance it does not have.
  capabilitySource?: CapabilitySource;
  // Goal is null when no /goal objective is set (wire: EvenerThread.Goal
  // *GoalState, omitempty). Hydration and accepted evener/goal/updated pushes
  // are authoritative. goal/set's response-derived value is only an immediate
  // fallback until either authoritative path is accepted.
  goal: GoalState | null;
  // HumanNote is the human's session whiteboard, line breaks kept (wire:
  // EvenerThread.HumanNote, omitempty). Empty means unset. Hydration and
  // accepted evener/notes/updated pushes are authoritative. notes/human/set's
  // response-derived value is only an immediate fallback until either
  // authoritative path is accepted.
  humanNote: string;
  // AgentNote is the agent's session whiteboard, line breaks kept (wire:
  // EvenerThread.AgentNote, omitempty). Empty means unset. Read-only in the
  // UI; updated by the same evener/notes/updated push as humanNote.
  agentNote: string;
  // SessionUrls is the agent-curated session URL list (wire:
  // EvenerThread.SessionURLs, omitempty). Empty means no links. Hydration
  // and accepted evener/urls/updated pushes are authoritative; urls/remove's
  // response carries no state (the push is the authority). No human
  // add-URL affordance exists.
  sessionUrls: SessionURL[];
  // The figures a turn moves: these context fields, usage, cost, workMillis and
  // activeTurnStartedAt. Hydration sets them, and every thread/status/changed
  // that carries meters replaces them together, so an open client shows after a
  // turn what a fresh read returns. A frame without the block (an older daemon)
  // leaves them alone.
  contextUsed: number;
  contextWindow: number;
  contextPressure: number;
  // ContextAssumed is true while contextWindow above is the daemon's
  // conservative ASSUMPTION for an unknown window (wire:
  // EvenerThread.ContextAssumed, omitempty) rather than a size anything
  // vouches for - the meters mark the capacity as an estimate ("~") when it
  // is set. Absent means the window is real.
  contextAssumed: boolean;
  // CompactionThreshold is the active token threshold at which automatic
  // context compaction triggers for this session's model (wire:
  // EvenerThread.CompactionThreshold, omitempty), or 0 when the default
  // window-percentage threshold governs.
  compactionThreshold: number;
  // Usage is null (not a zero-valued object) when the daemon has no token
  // data at all (an old daemon or a source-backed thread that omits the field) -
  // EvenerThread.Usage uses nil to signal "no token data" rather than rendering
  // ↑0 ↓0.
  usage: EvenerUsage | null;
  // Cost is the session-level estimated dollar total (wire: EvenerThread.Cost) -
  // the "~$X.XX" string EstimateCost derives SERVER-SIDE from the cumulative
  // usage at the thread's model price (the pricing table never crosses the
  // wire), the session-scope sibling of TurnModel.cost. undefined/null (never
  // "") when the daemon omits it: no token data, or an uncataloged model - an
  // honest "unknown" the status row renders as NO cost chip, never a
  // misleading "~$0.00".
  cost?: string | null;
  // failedToolCalls is how many of this session's tool calls failed, counted
  // SERVER-SIDE over the whole transcript (wire: EvenerThread.FailedToolCalls).
  // It is not derivable here: thread/read windows turns, so a count over
  // model.turns covers only the loaded suffix, and a "0 failed" from a partial
  // window is the very misreading the figure exists to prevent.
  //
  // Both a live and a cold session carry it, from different producers: the
  // daemon counts a running session's failures as it writes them to the
  // transcript, and the hub counts a finished one by reading that transcript
  // back. Same rule (agent/transcript's FailedToolResult), same whole-session
  // scope, so the figure does not jump when a session goes cold.
  //
  // undefined means nobody counted — an unreadable transcript, a session with
  // no transcript at all, or a producer that does not derive it (an old daemon,
  // a source-backed thread that omits the field). A real 0 means the whole
  // session was counted and nothing failed. Consumers must render BOTH as
  // nothing: absent is unknown, and zero is not news.
  // thread/status/changed refreshes it.
  failedToolCalls?: number;
  // The session's sandbox mode and network setting (wire EvenerThread.access,
  // S15), for the Session sheet's Access section. Undefined when the daemon or
  // hub predates it: not known, so the section is left out. Snapshot-only: a
  // session's sandbox is fixed when it starts.
  access?: ThreadAccess;
  workMillis: number;
  // activeTurnStartedAt is undefined when no turn is active (an ISO string,
  // like every other timestamp on this model, converted from the wire's
  // epoch-ms EvenerThread.ActiveTurnStartedAt).
  activeTurnStartedAt?: string;
  // lastTurnEndedAt is when the session's last turn ended (S4), an ISO string
  // converted from the wire's epoch-ms EvenerThread.LastTurnEndedAt; undefined
  // before any turn has ended and from an older daemon. The phone marks a
  // session seen through it. No live push: a re-read replaces it.
  lastTurnEndedAt?: string;
  // reasoningEffortLevels/supportsReasoning DO get a live update, but only
  // via thread/model/changed (a model switch describes the new model's full
  // profile - see reducer.ts's own case) - never independently pushed.
  reasoningEffortLevels: string[];
  supportsReasoning: boolean;
  // Location facts from the wire Thread snapshot: cwd is always present;
  // gitBranch/projectPath only when known. Consumed by the session chrome's
  // location cluster and doc-pane cwd-relativization. Snapshot-only - a
  // reconnect re-hydrates them; nothing pushes them live.
  cwd: string;
  // The session's retained artifacts directory on the hub that serves it
  // (wire Thread.evener.artifactsDir), absent when no local path names one. A
  // file: link is openable through the doc pane only when it resolves inside
  // cwd or inside this directory, so a link's destination is checked against
  // both rather than guessed at.
  artifactsDir?: string;
  // The session's named scratch directory on the hub that serves it (wire
  // Thread.evener.scratchDir), absent when no local path names one. An
  // absolute path a tool named — a screenshot, session-local output — is
  // openable through the doc pane only when it resolves inside cwd, this
  // model's artifacts directory, or this directory.
  scratchDir?: string;
  gitBranch?: string;
  // Display-only input to remote parsing; keep raw origins out of checkpoints.
  gitOriginUrl?: string;
  projectPath?: string;
  // When the session began and when its state was last written, as ISO
  // strings (the model's timestamp convention) converted from the wire's
  // top-level Thread.createdAt/updatedAt, which are Unix SECONDS - a
  // different unit from the millisecond stamps on evener.activeTurnStartedAt
  // and on turns (see detailsAccounting.ts's epochSecondsToISO). undefined
  // while no read of this thread knew the instant (Go's zero value). Snapshot-only
  // like the fields above; the session-details panel reads them.
  createdAt?: string;
  updatedAt?: string;
}

// Shared record shapes for the local transcript cache. The cache is derived
// storage: a fresh read can always refill it, so these types describe what a
// cache adapter persists, never a second source of truth.

export type OutlineWriteMode = "replace" | "delta" | "prepend";

/** The history line a write's rows came from. */
export interface CacheSourceAuthority {
  readonly bootGeneration: string;
  readonly epoch: number;
  readonly incarnation: string;
  readonly snapshotLength: number;
}

/** A read's deletion fences: the hub's Clear epoch and the generation of every
 * ref the write was requested for. A write whose captured fence no longer
 * matches storage is refused. */
export interface CacheFence {
  readonly clearEpoch: number;
  readonly refGenerations: Readonly<Record<string, number>>;
}

/** Display scalars cached alongside an outline so an opening can paint before
 * the network answers. */
export interface CachedSessionHeader {
  ref: string;
  threadId: string;
  name: string;
  modelProvider: string;
  model: string;
  imageSessionId?: string;
  olderCursor?: string;
  /** The live overlay a cache-only open paints until the socket answers. */
  overlay?: Record<string, OverlayItem>;
  savedAt: number;
}

export interface CacheResolvedIdentity {
  readonly hubScope: string;
  readonly hostId: string;
  readonly sessionId: string;
  readonly incarnation: string;
}

export interface CachedSessionMeta {
  readonly cacheKey: string;
  readonly hubScope: string;
  readonly hostId: string;
  readonly sessionId: string;
  readonly requestedRefs: readonly string[];
  readonly resolvedIdentity: CacheResolvedIdentity;
  readonly incarnation: string;
  readonly bootGeneration: string;
  readonly epoch: number;
  readonly snapshotLength: number;
  readonly outlineComplete: boolean;
  /** Every stored row is complete, and the durable outline covers a contiguous
   * range through the snapshot tail. A replacement sets it; later writes carry
   * it only while they stay contiguous and free of identity-only rows. */
  readonly outlineValidated?: boolean;
  /** Turn IDs whose scalar metadata is stored without any item yet, so a
   * windowed read can still return them without enumerating every turn. */
  readonly scalarOnlyTurnIds?: readonly string[];
  /** Turn IDs whose items arrived before their scalar metadata, so a later
   * scalar-only write must not mistake them for empty turns. */
  readonly provisionalTurnIds?: readonly string[];
  readonly oldestOutlinePosition?: ThreadItemPosition;
  readonly newestOutlinePosition?: ThreadItemPosition;
  readonly cachedHeader?: CachedSessionHeader;
  readonly savedAt: number;
  readonly accessedAt: number;
  /** The rail's archive decision, so eviction can spare unarchived sessions. */
  readonly archived?: boolean;
  readonly outlineBytes: number;
  readonly bodyBytes: number;
}

export interface CachedOutlineItem {
  readonly transcriptKey: string;
  readonly position: ThreadItemPosition;
  readonly version: number;
  /** The item's text was omitted by the wire, so an empty text is not authoritative. */
  readonly textOmitted?: boolean;
  /** The item carries identity and ordering only; a later page brings its body. */
  readonly identityOnly?: boolean;
  readonly item: ItemModel;
}

export interface CachedTurnScalars {
  readonly turnId: string;
  readonly version?: number;
  readonly metadata: Omit<TurnModel, "id" | "items">;
}

export interface CachedItemBody {
  readonly transcriptKey: string;
  readonly version: number;
  readonly item: ItemModel;
  readonly encodedBytes: number;
  readonly accessedAt: number;
}

export interface CachedSessionOutline {
  readonly meta: CachedSessionMeta;
  readonly items: readonly CachedOutlineItem[];
  readonly turns: readonly CachedTurnScalars[];
}

export interface OutlineCacheWrite {
  readonly hubScope: string;
  readonly cacheKey: string;
  readonly mode: OutlineWriteMode;
  readonly fence: CacheFence;
  readonly sourceAuthority: CacheSourceAuthority;
  /** The snapshot length the write's rows continue from. Required for "delta". */
  readonly baseSnapshotLength?: number;
  /** The cut the write expects to prepend in front of. Required for "prepend". */
  readonly expectedOldestPosition?: ThreadItemPosition;
  /** The snapshot length the prepend page was read at. Required for "prepend". */
  readonly pageSnapshotLength?: number;
  readonly meta: CachedSessionMeta;
  readonly items: readonly CachedOutlineItem[];
  readonly turns: readonly CachedTurnScalars[];
}

/** A cache write's durable outcome. "applied" means the write was accepted;
 * it also covers an idempotent no-op putBodies whose bodies are already
 * stored at equal or newer versions. */
export type CacheWriteOutcome =
  | "applied"
  | "ignored"
  | "stale-fence"
  | "source-authority"
  | "incarnation-mismatch"
  | "predecessor-gap"
  | "prepend-position"
  | "page-authority"
  | "session-missing"
  | "invalid"
  | "skipped";
