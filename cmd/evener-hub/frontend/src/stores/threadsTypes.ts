// Shared public and internal types for the threads store and its peer modules.
// Pure type-only leaf: imports zero other `threads*.ts` modules so every peer
// can reference ThreadsStoreState and companion shapes without introducing
// type-level or runtime import cycles.

import type {
  ComposerMention,
  GoalSetResponse,
  ImageMarkerRange,
  InputAttachment,
  JobActivityJob,
  JobOutputPage,
  ModelListResponse,
  TaskListResponse,
  ThreadForkResponse,
  ThreadModel,
} from "@evener/appwire-client";
import type { PendingMessageFile, PendingMessageImage } from "@evener/appwire-client/state/mutation";
import type { CacheLifetime } from "./cacheLifetime";
import type {
  MutationAttachment,
  MutationCommit,
  MutationOptimisticRecord,
  MutationOutboxRecord,
  MutationRecoveryRecord,
} from "./mutationOutbox";
import type { openCachedOutline } from "./outlineTranscriptSync";

export type { InputAttachment } from "@evener/appwire-client";

// InputAttachment is this store's attachment shape: the staged bytes, either
// base64 (a legacy caller, a recovery restore) or the Blob a picker produced.
// The wire's InputItem (appwire/types_turn.go) carries a Data+MediaType+Name
// triple, and the marker rides its metadata so the daemon can pair the bytes
// with the composer's "[image N]" anchor. The outbox row keeps the bytes as a
// Blob instead, and its dehydrated payload carries the client-only identity
// (attachmentRefId, contentSha, size) in metadata until hydration strips it.
export type ComposerMutationRoute = "send" | "queue" | "steer" | "drain";

export interface ComposerSubmission {
  text: string;
  attachments?: InputAttachment[];
  skillNames?: readonly string[];
  commandNames?: readonly string[];
  mentions?: readonly ComposerMention[];
  /** The adopted anchors this composition's text spells with no bytes behind
   * them, by exact position, so a bounced row's repair deletes the adopted
   * spelling and not an identical literal beside it. */
  adoptedImageMarkers?: readonly number[];
  adoptedImageRanges?: readonly ImageMarkerRange[];
}

// ForkFromTurnOptions mirrors ThreadForkParams verbatim (appwire/types_turn.go)
// minus ref (a separate positional argument, like every other
// action here). Fork and aside are the SAME wire method with mutually
// exclusive param sets (aside excludes sourceItemKey/editedInput/deferInput/
// label per that struct's own doc comment) - the Go type itself is one flat
// struct with no type-level split enforcing this, so this TS type mirrors
// that honestly rather than inventing a discriminated union the wire
// doesn't have; enforcing the exclusion is the caller's (T5's) job.
export interface ForkFromTurnOptions {
  sourceItemKey?: string;
  editedInput?: string;
  label?: string;
  modelProvider?: string;
  model?: string;
  deferInput?: boolean;
  aside?: boolean;
}

// The ghost's display input (steering-ghost spec §3): the row's full text
// - or the daemon's own preview placeholder when the row is image-only -
// plus its canonical skill selections, so the optimistic promote record
// previews the message it will become instead of the action's wire
// parameters. images carries the parts the queue wire never speaks (the
// merged projection row's own bytes), so the promotion's optimistic input -
// and the row that renders from it through every in-flight and refused
// state - keeps the image count the entry really owns.
export interface PromoteDisplayInput {
  text: string;
  skillNames?: readonly string[];
  commandNames?: readonly string[];
  images?: readonly PendingMessageImage[];
  files?: readonly PendingMessageFile[];
  /** The queue row's own staged bytes, when this client still holds them. The
   * optimistic input is dehydrated, so it previews the same attachment counts
   * without re-encoding the bytes. */
  attachments?: readonly MutationAttachment[];
}

export interface ThreadsStoreState {
  threads: ReadonlyMap<string, ThreadModel>;
  mutationWriteStalled: boolean;
  // Refs whose durable reconcile failed for a reason other than storage: the
  // ref waits for discovery's retry before anything is dispatched.
  mutationReconciliationFailures: ReadonlySet<string>;
  // Reconciliation failures this page attributes to unavailable storage rather
  // than a mutation-state conflict: the same wedge that fences the durable
  // write also fails the reconcile read, and treating that as a real failure
  // fences the direct-dispatch fallback too, re-breaking the promise that a
  // send survives a storage wedge. Storage-blocked refs stay fenced for the
  // durable dispatcher; the send fallback is the one caller that may admit
  // them. Recorded at the reconcile's rejection, or classified earlier by the
  // send fallback's own storage-timeout observation while the reconcile is
  // still pending. Cleared by a successful reconciliation; retried by every
  // discovery pass.
  mutationReconciliationStorageBlocked: ReadonlySet<string>;
  restartBlockingObligations: ReadonlyMap<string, symbol>;
  mutationAuthorityRefs: ReadonlySet<string>;
  // Refs whose current model came from a successfully published authoritative
  // hydration. A queue frame invalidates it until the next such snapshot.
  mutationSnapshotRefs: ReadonlySet<string>;
  // #4342: per session ref, the row the hub last refused in band as
  // transient backpressure (connectionBackpressure: notAccepted plus an
  // automatic retry disposition) and the consecutive refusal count pacing
  // its retry. Every pending-row surface reads it the same way: the row
  // whose id equals this entry's clientMutationId shows the hub has not
  // accepted it yet (Retrying / Waiting for the hub) instead of an ordinary
  // in-flight row. The entry leaves with settlement
  // (pruneSettledTransientRefusals) and a fresh refusal replaces it at the
  // next pace step; one bypassed by a direct row removal (no dispatcher
  // notification) lingers invisibly until the ref's next refusal replaces
  // it.
  transientRefusalPaces: ReadonlyMap<string, { clientMutationId: string; attempt: number }>;
  // Refs whose durable pending/outbox projection has published a read. The
  // pending-turns projection owns the answer; it is published here so a
  // consumer React-renders on the loaded/unloaded transition instead of
  // reading a plain Set it does not subscribe to. Retry fails closed for a ref
  // outside this set.
  pendingProjectionLoadedRefs: ReadonlySet<string>;
  // The resumed identity when a store-driven resume (resumeFencedForSend)
  // returned a different ref than it started with, keyed by the ref the pane
  // was showing. The pane reads this and follows the new identity (Session.tsx)
  // then clears it: a store cannot navigate, so this slice is the one seam
  // between the resume driver and the pane that started it. An entry that
  // survives (the pane closed before it could follow) is read by the next pane
  // opened on that ref, which then follows the identity itself, so a resume is
  // never lost to a closed pane.
  resumedIdentities: ReadonlyMap<string, string>;
  // The most recent store-driven resume failure per ref, for the composer to
  // toast (a store cannot push a toast). Keyed by ref with a monotonic seq so
  // the observer toasts each failure exactly once; cleared when a drive
  // succeeds, and the composer seeds its dedup from the seq on mount so a
  // remount never re-toasts a failure that predates it.
  // stopCanceled marks the failure a user's Stop caused (StopCanceledError).
  resumeFailures: ReadonlyMap<string, { seq: number; message: string; stopCanceled: boolean }>;
  clearResumedIdentity(ref: string): void;
  // Refs with a Force stop RPC this page started still in flight. The hub holds
  // Stopping > 0 for exactly that window and refuses even turn/start for the
  // drain (cmd/evener-hub's sessionActionRecoveryError), so a notLoaded snapshot
  // taken mid-drain must not be read as the merely-resumable shape
  // (isResumeOnly). Cleared when the RPC settles. A stop another client
  // started is not observable here (no wire signal carries Stopping), so that
  // rare window degrades to the same bounded refusal the normal fence covers.
  stoppingRefs: ReadonlySet<string>;
  // Per-ref ring of live-notification arrival timestamps, for
  // widgets/cadence's Cadence trace - see appendFrameTime below. Deliberately
  // NOT part of ThreadModel/the reducer: it is display-liveness bookkeeping
  // the store layers on top, not wire-derived thread state, and (unlike
  // `threads`) it only grows from notifications actually applied live - a
  // hydrate/re-hydrate never seeds or resets it (see handleReady/rewireClient
  // below, which touch `threads` but not this map).
  frameTimes: Map<string, number[]>;
  // Per-ref count of full-snapshot publishes (initial hydration and every
  // rehydration - reconnect handleReady, targeted resync). A consumer that
  // retains derived state across a hydration watches this to notice a
  // WHOLESALE model replacement whose visible fields happen not to change -
  // e.g. jobsUpdatedAt is null on both sides of a resync, yet activity
  // retained across the gap may be stale. Like frameTimes, this is store
  // bookkeeping, not wire-derived thread state.
  hydrations: Map<string, number>;
  // Per-ref token of the in-flight entry-fixture local opening (the reader
  // restoring recorded bodies from disk). Present means "the pane is showing
  // the background-evicted first paint, whose rows react-virtual measures at
  // zero"; paging callers hold while it is present. The token makes a newer
  // opening supersede an older one, so an old opening settling cannot clear a
  // newer hold. Store state (not a module ref) so consumers re-render when it
  // settles.
  localOpenings: Map<string, number>;
  // Lean child subscriptions are independent from real pane ownership.
  watchedThreads: ReadonlyMap<string, ThreadModel>;
  // Refs whose hydration has been durably rejected by the hub's own
  // deletion fence (data.mutationOutcome === "targetDeleted" - see
  // readThreadHydration's catch below and cmd/evener-hub/app_sources.go's
  // deletionFenceError). That fence never clears once set, so once a ref
  // lands here it stays - unlike `threads`, this is not cleared on a
  // re-hydration attempt, because a deleted ref never gets one that
  // succeeds. A consumer (Session.tsx) reads this to tell "still loading" a
  // ref apart from "gone". It is also the terminal marker for that ref's
  // hydration lifecycle: scheduleOwnedHydrationRetry retires the lifecycle
  // (settling any awaiting owner, cancelling its retry) and arms no further
  // read once this is set, and ensureThread/watchThread return on it - see
  // markThreadDeletedIfFenced. An ordinary transient rejection is still
  // presumed transport and keeps its retry-forever contract.
  deletedRefs: Set<string>;
  /** Refs whose latest latest-window read answered the hub's
   * transcriptIndexRebuilding discriminant (#4343): one owned repair runs
   * off the read path, the store's paced hydration retry keeps re-reading,
   * and the loading surface shows "Repairing session history" for these
   * refs. Set when the latest read failed with the code, cleared by the
   * next read that does not — success or any other failure, the
   * budget-exhausted history-failed answer included — and dropped with the
   * ref's model state on release. Unlike `deletedRefs` this is not terminal:
   * it follows the ref's reads. */
  repairingRefs: Set<string>;
  /** Cache state follows the owned model through its final release, including
   * mutation pins. A sibling deletion can create a suppression-only record
   * before a claim captures its lease; that record must not block a cold read.
   * Verification clears only shell/anchor, never the lease or suppression. */
  cacheLifetimes: Map<string, CacheLifetime>;
  /** The epoch this tab's in-flight clear armed (spec, "The
   * clear-cached-sessions setting"): while set, the write seam refuses every
   * open lease whose captured epoch predates it. The clear's arm lives here,
   * never in the lifetime's suppression — the commit marks the old leases, the abort
   * just drops the marker — so no abort can touch another source's
   * suppression (a sibling deletion message, the aborted-write backstop)
   * that arrived while the clear was in flight. undefined when no clear is
   * in flight. */
  clearInFlight: number | undefined;
  ensureThread(ref: string): Promise<void>;
  // beforePublish, when given, is evaluated synchronously immediately before
  // this refresh publishes its snapshot. A throw cancels the read's result so
  // a canceled action never republishes over newer authoritative state.
  refreshThread(ref: string, beforePublish?: () => void): Promise<void>;
  // One entry point for the R09 resume sequence (resumeStopBaseline +
  // client.resumeThread + the identity fence + refreshThread), so every trigger
  // - the composer/palette/ask-dock send, the recovery resend, and the session
  // notice's own Resume button - runs the same copy. Resolves when the drive
  // settles; a failure is published to resumeFailures rather than thrown, and
  // the identity-follow effect carries the draft and navigates.
  resumeSession(ref: string): Promise<void>;
  reconnectHarness(ref: string): Promise<void>;
  releaseThread(ref: string): void;
  releaseThreadAndWait(ref: string): Promise<void>;
  // Additive, leaner subscription to a child thread for a delegate card's
  // row's live view (see this file's own doc comment). opts.includeTurns
  // upgrades the read to carry the child's turn history for the expanded
  // card's Activity feed (yd16 §4.2); it is MONOTONIC per ref — once any
  // watcher asks for turns they stay until the last watcher releases. The
  // default (no opts) is the lean includeTurns:false read.
  watchThread(ref: string, opts?: { includeTurns?: boolean }): Promise<void>;
  releaseWatchedThread(ref: string): void;
  /** `afterRefusal` marks the one page that follows a refused cursor's re-read:
   * refused again, it waits for the next demand. */
  loadOlderTurns(ref: string, afterRefusal?: boolean): Promise<void>;
  // skillNames carries the composer's canonical skill selections for the
  // request. It is gated: a non-empty selection requires the target's
  // advertised capabilities.skillInput to be true, and a refusal throws
  // before anything durable is written (composerMutationIntent's own gate).
  // onEnqueued hears the id of the outbox row that holds the message, if one does.
  send(
    ref: string,
    text: string,
    attachments?: InputAttachment[],
    skillNames?: readonly string[],
    commandNames?: readonly string[],
    mentions?: readonly ComposerMention[],
    compositionOwnerId?: string,
    onEnqueued?: (clientMutationId: string) => void,
  ): Promise<void>;
  // Re-issues the failed turn's continuation. `expectedTurnId` is the failure
  // the rendered action belonged to: activation rechecks the canonical latest
  // turn and the live outbox projection before submitting, so a callback
  // captured before the model advanced submits nothing.
  continueTurn(ref: string, expectedTurnId: string): Promise<void>;
  steer(
    ref: string,
    text: string,
    attachments?: InputAttachment[],
    skillNames?: readonly string[],
    commandNames?: readonly string[],
    mentions?: readonly ComposerMention[],
    compositionOwnerId?: string,
  ): Promise<void>;
  queue(
    ref: string,
    text: string,
    attachments?: InputAttachment[],
    skillNames?: readonly string[],
    commandNames?: readonly string[],
    mentions?: readonly ComposerMention[],
    compositionOwnerId?: string,
  ): Promise<void>;
  interrupt(ref: string): Promise<void>;
  // drainAsSteer atomically appends the composer's current text/attachments
  // (if any) to the input queue, then drains the whole queue into the
  // active turn as one steering message (turn/drainAsSteer, kata 0bq1 Path
  // B) - see this file's own describe block for why `text` is a required
  // param here, not the bare `drainAsSteer(ref)` the plan's terse pseudocode
  // showed.
  drainAsSteer(
    ref: string,
    text: string,
    attachments?: InputAttachment[],
    skillNames?: readonly string[],
    commandNames?: readonly string[],
    mentions?: readonly ComposerMention[],
    compositionOwnerId?: string,
  ): Promise<void>;
  // Removes one queued message and injects it as steering into the in-flight
  // turn (issue #22). expectedEntryId, when non-empty, is the id the daemon
  // minted for that message (QueueState.IDs) and decides which one goes: the
  // daemon finds it wherever it stands now, and does nothing when it already
  // left the queue.
  promoteQueuedAsSteer(
    ref: string,
    index: number,
    expectedEntryId: string,
    display: PromoteDisplayInput,
    sourceMutationId?: string,
  ): Promise<void>;
  // Removes the queued follow-up at index so it is never consumed (issue
  // #23; also the removal half of the composer's edit-and-recompose flow).
  // expectedEntryId must match the entry at index: a mismatch (the queue
  // shifted under the caller's snapshot) is a Conflict. The authoritative removal result is owned by the asynchronous dispatcher;
  // this resolves once the intent itself is durably committed.
  cancelQueued(ref: string, index: number, expectedEntryId: string): Promise<void>;
  // The same removal for a message the person wants to change. Resolves once
  // the daemon has answered: with the recovery row that now holds the message,
  // or undefined when the message stays with the daemon.
  editQueued(
    ref: string,
    index: number,
    expectedEntryId: string,
    message: ComposerSubmission,
  ): Promise<MutationRecoveryRecord | undefined>;
  setModel(ref: string, modelProvider: string, model: string): Promise<void>;
  setReasoningEffort(ref: string, level: string): Promise<void>;
  setVisionModel(ref: string, visionModel: string): Promise<void>;
  // Sets or clears the session's /goal objective (an empty objective
  // clears it). Returns whether the goal loop started immediately (false
  // when cleared, or when a turn is already running and the goal picks up
  // after it). A successful response commits the known goal state locally;
  // the structured goal update push keeps every other client synchronized.
  setGoal(ref: string, objective: string): Promise<GoalSetResponse>;
  // Durably enqueues the human shared-note (an empty note clears it). Returns
  // the committed outbox record, not the daemon acknowledgment. Receipt
  // responses and evener/notes/updated publish canonical note state. A note
  // save is never a composer send, so it never takes enqueueMutationIntent's
  // direct fallback (DIRECT_FALLBACK_METHODS) and always resolves with the
  // committed record; enqueueCommittedMutation asserts that a non-send method
  // never returns undefined rather than casting the type.
  setHumanNote(
    ref: string,
    note: string,
    expectedInstanceId?: string,
    onCommitted?: (record: MutationOutboxRecord) => void,
  ): Promise<MutationOutboxRecord>;
  rename(ref: string, name: string): Promise<void>;
  compact(ref: string): Promise<void>;
  // Clears the thread's conversation through the durable mutation outbox. The
  // daemon's response carries the replacement snapshot; the dispatcher hands
  // it to applyClearResponse before settling the intent so both real and lean
  // views switch to the new instance together.
  clearThread(ref: string): Promise<void>;
  shutdown(ref: string): Promise<void>;
  forceStop(ref: string): Promise<void>;
  // Forks a thread from a source turn, or - with opts.aside - forks the
  // session at its current tip into a side thread (same wire method,
  // mutually exclusive param sets - see ForkFromTurnOptions). The response
  // describes a DIFFERENT ref (the new child thread), so this never touches
  // the parent's own tracked model; the caller (T5) opens the child as its
  // own pane via ensureThread on the returned ref.
  forkFromTurn(ref: string, opts: ForkFromTurnOptions): Promise<ThreadForkResponse>;
  // The session owner's catalog, shared by its pickers until that host's
  // credentials or models change. Refresh asks the owner for a live listing.
  listModels(host: string, refresh?: boolean): Promise<ModelListResponse>;
  // Lists the session's task rows. Null is unavailable; [] is an authoritative
  // empty list. The caller adapts the wire fields with parseTaskListData.
  listTasks(ref: string): Promise<TaskListResponse["data"]>;
  // Explicit retained tree reader for callers of evener/jobs/list. Browser
  // activity views use SessionActivityStore; this method returns the wire's
  // untyped data field unchanged and owns no background refresh or retry.
  listJobs(ref: string, continuation?: string): Promise<unknown>;
  // An explicit beforeBytes pages backwards, ending at that lifetime byte
  // offset. Omission selects the latest page; explicit zero stays zero.
  // maxBytes > 0 bounds the window (appwire.JobsOutputParams.MaxBytes) - the
  // activity strip's preview uses it to fetch a couple hundred bytes instead
  // of the daemon's default tail.
  jobOutput(
    ref: string,
    jobId: string,
    beforeBytes?: number,
    maxBytes?: number,
    isCurrent?: () => boolean,
  ): Promise<JobOutputPage>;
  // Reads one job's metadata (evener/jobs/get): the activity-job shape,
  // including the untruncated command.
  jobGet(ref: string, jobId: string, isCurrent?: () => boolean): Promise<JobActivityJob>;
  // Answers one evener/sandbox/escalation/requested via evener/sandbox/
  // escalation/resolve. On success, removes the escalation from whichever
  // of threads/watchedThreads currently track `ref` (both, if both do -
  // see ThreadsStoreState's own doc comment on why they're independent
  // maps). On rejection, propagates unchanged - the caller (the
  // escalation rail) owns surfacing the failure.
  resolveEscalation(ref: string, escalationId: string, approve: boolean): Promise<void>;
}

export interface BackgroundThreadLease {
  readonly ready: Promise<void>;
  release(): Promise<void>;
}

export interface PreviewEntry {
  count: number;
  token?: number;
  open?: ReturnType<typeof openCachedOutline>;
}

export type HydrationIntent = "foreground" | "background" | "final";

export interface OwnedHydration {
  generation: number;
  retryAttempt: number;
  cancelRetry: (() => void) | null;
  // Settles with the model this lifecycle publishes, or null once the
  // lifecycle is retired (release, client swap, new ready generation) so a
  // waiting owner re-arms against the current generation instead of hanging.
  firstHydration: Promise<ThreadModel | null>;
  settle: (model: ThreadModel | null) => void;
}

export type RetryScheduler = (attempt: number, retry: () => void) => () => void;

export type MutationPersistenceListener = (targetRefs: string[], committed?: MutationCommit) => void;

// What became of a message that provably did not reach its session: the person
// took it back, the hub refused it for good, or, with `requeuedAs`, the person
// put it in line again under a new id. It is named by the id it goes out under.
export interface UnsentMessageChange {
  clientMutationId: string;
  requeuedAs?: string;
}

export type UnsentMessageListener = (change: UnsentMessageChange) => void;

// What another tab, or this page's own next read, says about rows that left the
// shared outbox. "recorded": the other tab removed them because its history
// names them. "read": a read asked for as `readSequence` told this page the
// session's state.
export type RecordedElsewhereChange =
  | { kind: "recorded"; ref: string; clientMutationIds: string[] }
  | { kind: "read"; ref: string; readSequence: number };

export type RecordedElsewhereListener = (change: RecordedElsewhereChange) => void;

export interface MutationPersistenceSnapshot {
  outbox: MutationOutboxRecord[];
  optimistic: MutationOptimisticRecord[];
  recovery: MutationRecoveryRecord[];
}

// The id a storage-fallback send minted; see pendingTurns' recordDirectSend
// for why the pending store needs it.
export interface DirectSendAdmission {
  clientMutationId: string;
  createdAt: number;
}
