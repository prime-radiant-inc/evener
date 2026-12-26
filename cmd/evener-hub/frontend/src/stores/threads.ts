import {
  type ComposerMention,
  canWriteSharedNotes,
  type ImageMarkerRange,
  isTurnError,
  liveBootGeneration,
  needsHarnessReconnect,
  retiresBootGeneration,
  retryEligibility,
  runsWithoutDaemon,
  servedWithoutDaemon,
  TURN_CONTINUATION_TEXT,
} from "@evener/appwire-client";
// threads.ts tracks the ThreadModel for every ref currently open in a pane,
// refcounted across panes sharing the same ref, and routes live wire
// notifications into the reducer for whichever tracked model(s) they target.
// It rides the single AppwireClientLike connection.ts wires via
// connectionStore.getState().connect(client) — this store has no
// connect() of its own — and reactively re-attaches its onNotification/onReady
// handlers to whatever client connectionStore currently holds, via a
// connectionStore.subscribe() wired at module load (see rewireClient).

import type {
  AnyNotification,
  AppwireClientLike,
  CurrentTranscriptAdmission,
  GoalSetResponse,
  ItemModel,
  JobActivityJob,
  JobOutputPage,
  MethodName,
  MethodTypes,
  ModelListResponse,
  SnapshotIdentity,
  TaskListResponse,
  ThreadClearResponse,
  ThreadForkResponse,
  ThreadItemPosition,
  ThreadModel,
  ThreadReadResponse,
} from "@evener/appwire-client";
import {
  acquireThreadSubscription,
  applyHistoryReadFailure,
  applyNotification,
  applyReadModel,
  applyReadResponse,
  attachmentMarkerKey,
  buildDehydratedComposerInput,
  buildDehydratedInput,
  buildInput,
  ClientNotReadyError,
  canonicalSkillNames,
  collectAuthoritativeMutationIds,
  compareBootGeneration,
  comparePositions,
  DAEMONLESS_BOOT_GENERATION,
  ErrorTranscriptHistoryFailed,
  errorText,
  frontierFromCursor,
  historyFallback,
  hostRequest,
  hydrateThread,
  type InputAttachment,
  invalidateHistory,
  isOutlineUnsupportedError,
  isStaleCursorError,
  issueLatestWindowRead,
  isTranscriptHistoryFailedError,
  isTranscriptIndexRebuildingError,
  itemIsIdentityOnly,
  LOCAL_HOST,
  mergeOlderItemPage,
  mutationErrorData,
  notificationPreservesConversation,
  notificationRoutingKey,
  notificationsPastRead,
  olderFrontierOf,
  olderPageBefore,
  oldestConnectedPosition,
  pruneBackgroundHistoryBodies,
  RequestTimeoutError,
  readDisposition,
  refreshHeldRows,
  refuseOlderCursor,
  resolvePendingEscalation,
  retireThreadSubscriptions,
  SHUT_DOWN_STATUSES,
  StoreMessageError,
  type ThreadSubscriptionLease,
  UnansweredForks,
  WireError,
  wireRejectionPayload,
  wireThreadSubscriptions,
  withDisplay,
  withHeldWaitingInput,
  withOlderFrontier,
  withoutEphemeralFlushRows,
} from "@evener/appwire-client";
import {
  COMPOSER_METHODS,
  type ConsumedQueueEntry,
  canEditQueuedMessage,
  canRemoveQueuedMessage,
  DIRECT_FALLBACK_METHODS,
  deliveredSourceIds,
  isUnansweredStop,
  type MutationDiscoveryReason,
  MutationDispatcher,
  neverLeftClient,
  notificationMutationIdentities,
  PENDING_TURN_METHODS,
  type PendingMessageFile,
  type PendingMessageImage,
  type PendingTurnEntry,
  queueEntryAt,
  recordedInputLineage,
  settledSourceIds,
  transcriptMutationIds,
  unansweredStopsHoldingUnsent,
  validConsumedClientMutationIds,
} from "@evener/appwire-client/state/mutation";
import { useEffect, useMemo, useSyncExternalStore } from "react";
import { useStore } from "zustand";
import { useShallow } from "zustand/react/shallow";
import { createStore } from "zustand/vanilla";
import { releaseSubagentRows } from "../panes/session/transcript/tools/subagentModuleStore";
import {
  attachmentPreviewUrls,
  base64ToBytes,
  computeBase64Digest,
  computeBlobDigest,
  hydrateMutationPayload,
  type WebInputAttachment,
} from "./attachmentHydration";
import { backgroundTranscriptOptions } from "./backgroundTranscriptOptions";
import { type BodyHydrator, normalizeItemToOutline } from "./bodyHydrator";
import { browserBroadcastChannelFactory } from "./browserBroadcastChannel";
import {
  applyCacheGapRule,
  attachCacheChannel,
  type CacheChannelMessage,
  type CacheLifetime,
  observeCacheEpoch,
  observedCacheEpoch,
  postCacheChannelMessage,
  resetCacheLifetimeForTests,
  suppressCacheLifetimesBefore,
} from "./cacheLifetime";
import { connectedClientPort, connectionStore } from "./connection";
import {
  advanceOlderPageGeneration,
  beginLocalOpening,
  installEntryRouteHost,
  isEntryTranscriptBackgroundOnly,
  olderPageGeneration,
  resetEntryTranscriptRoutesForTests,
  settleLocalOpening,
} from "./entryTranscriptRoutes";
import { acknowledgeHumanNote, resetHumanNoteDrafts } from "./humanNoteDrafts";
import { KeyedWaiters } from "./keyedWaiters";
import {
  effectiveWireId,
  isUnansweredClear,
  type MutationAttachment,
  type MutationCommit,
  type MutationIntent,
  type MutationOptimisticRecord,
  MutationOutbox,
  type MutationOutboxOptions,
  type MutationOutboxRecord,
  type MutationRecord,
  type MutationRecoveryRecord,
  type MutationStopBarrier,
  type MutationStopCapture,
  mayHaveRunInQueue,
  messagesInQueue,
  takenBackMessageId,
} from "./mutationOutbox";
import {
  type DisplayedRecoveryStopCapture,
  MutationOutboxIndexedDB,
  type MutationRecoveryResendResult,
  type RetargetedMutations,
} from "./mutationOutboxIndexedDB";
import {
  cachedModel,
  captureOutlineHistory,
  captureOutlineOverlay,
  clearOutlineCache,
  closeOutlineSession,
  commitOutlineRead,
  countOutlineCache,
  deleteOutlineCacheRefs,
  hasIdentityOnlyRows,
  hasOutlineSession,
  hasTranscriptCachePort,
  hubOutlineGap,
  hydrateOmittedAskUser,
  limitOutlineTurns,
  localOutlineSession,
  noteOutlineUnsupported,
  type OlderPage,
  OUTLINE_ITEM_LIMIT,
  openCachedOutline,
  outlineBounds,
  outlineDeltaDiscarded,
  outlineHydratorFor,
  outlineProtocolEnabled,
  outlineReadParams,
  outlineReadsDisabled,
  outlineWriteFence,
  pausedOutlineSession,
  prefetchOlderOutlineChunk,
  readOlderPage,
  reclaimOutlineBodiesForBackground,
  resetOutlineTranscriptSyncForTests,
  setOutlineCommitListener,
  setOutlineRepairRequester,
  setOutlineWriteSuppressionReader,
  settleOutlineWritesForTests,
  subscribeOutlineCacheWrites,
  TRANSCRIPT_ITEM_PAGE_SIZE,
  takePrefetchedOlderPage,
  waitForOutlineBase,
} from "./outlineTranscriptSync";
import { filterOverlayNotices } from "./overlayNotices";
import { createReadyGenerationCallback } from "./readyGenerationCallback";
import { isRecoveryFenced, isResumeOnly, isSendResumes, type ResumeOnlySignals } from "./recoveryFence";
import { createSecureUUID } from "./secureUUID";
import { adoptSessionActivityBootGeneration } from "./sessionActivity";
import { ShardedMap, shardedMap } from "./shardedMap";
import { resetTasksPanelStoreForTests } from "./tasksPanel";
import {
  backgroundHeldRefs,
  backgroundHolds,
  backgroundLeaseSequence,
  bumpOwnerGeneration,
  canonicalThreadOwnerActive,
  clearFinalReleaseOwner,
  foregroundHolds,
  hasFinalReleaseOwner,
  heldCountsAtStore,
  holdBackground,
  holdForeground,
  holdHistory,
  isFinalReleaseOwner,
  isMutationPinned,
  mutationPinnedRefs,
  nextBackgroundLeaseSequence,
  ownedOnlyByMutationPin,
  ownerGeneration,
  pinMutation,
  releaseBackground,
  releaseForeground,
  releaseHistory,
  resetThreadOwnersForTests,
  setFinalReleaseOwner,
  unpinMutation,
} from "./threadOwners";
import { appendFrameTime, isStorageFailure, isStorageTimeout, mapConflict, StopCanceledError } from "./threadsErrors";
import { encodedPayloadBytes } from "./transcriptPayloadBudget";
import {
  createTranscriptResidency,
  type ReceivedTranscriptUpdate,
  type TranscriptResidency,
  type TranscriptResidencySnapshot,
} from "./transcriptResidency";
import {
  advanceReadyEpoch,
  getReadyEpoch,
  getWiredClient,
  resetWiredClientForTests,
  setWiredClient,
  watchReadyGenerationRetirement,
} from "./wiredClient";

export type { InputAttachment } from "@evener/appwire-client";

// InputAttachment is this store's attachment shape: the staged bytes, either
// base64 (a legacy caller, a recovery restore) or the Blob a picker produced.
// The wire's InputItem (appwire/types_turn.go) carries a Data+MediaType+Name
// triple, and the marker rides its metadata so the daemon can pair the bytes
// with the composer's "[image N]" anchor. The outbox row keeps the bytes as a
// Blob instead, and its dehydrated payload carries the client-only identity
// (attachmentRefId, contentSha, size) in metadata until hydration strips it.
export type ComposerMutationRoute = "send" | "queue" | "steer" | "drain";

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

// Module-private bookkeeping the locked interface doesn't expose: pane
// refcounts per ref (see threadOwners.ts), the hydrate promise currently in
// flight for a ref (so two panes racing to ensureThread() the same ref share
// one thread/read instead of sending two), and which client this store has
// already wired its notification/ready handlers onto (plus that wiring's own
// unsubscribe functions - see rewireClient below).
// Per-ref "was a foreground/history/pin holder present" across owner changes,
// so a clear's suppression can tell a pre-clear holder's release from a fresh
// explicit foreground acquisition. Background membership is deliberately not a
// holder here: it never lifts suppression.
const cacheLifetimeHeld = new Map<string, boolean>();
// A generation changes whenever the last real pane releases and a new pane
// claims the ref. An ensure that fails after its pane lifecycle was retired
// must not roll back a replacement lifecycle's claim.
const ensureGenerations = new Map<string, number>();
// Pre-ready cache previews are refcounted independently of foreground holds so
// a pane mounted before readiness paints cached rows without owning the thread.
interface PreviewEntry {
  count: number;
  token?: number;
  open?: ReturnType<typeof openCachedOutline>;
}
const previewEntries = new Map<string, PreviewEntry>();
// A fresh foreground lifetime over a background-pruned display withholds that
// display's overlay until the durable outline restores its recorded bodies. The
// historical notice must never be the only content painted for an opening, so
// the pruned notice-only projection is held here across the cache lookup.
const heldBackgroundOverlays = new Map<string, ThreadModel["overlay"]>();

// Returns notices withheld while a pruned display restored its recorded
// bodies. The restoring paint consumes the hold itself; this covers a lookup
// that was superseded or outpaced by the read.
function releaseHeldBackgroundOverlay(ref: string): void {
  const held = heldBackgroundOverlays.get(ref);
  if (held === undefined) return;
  heldBackgroundOverlays.delete(ref);
  const withheld = threadsStore.getState().threads.get(ref);
  if (withheld?.history === undefined) return;
  putThreadModel(ref, withDisplay(withheld, withheld.history, { ...held, ...(withheld.overlay ?? {}) }));
}

type HeldHistoryItem = NonNullable<ThreadModel["history"]>["turns"][number]["items"][number];

function historyItemKey(item: HeldHistoryItem): string {
  return item.transcriptKey ?? item.id;
}

function hasPrunedIdentityRows(model: ThreadModel | undefined): boolean {
  return hasIdentityOnlyRows(model);
}

function hasDisplayableItems(model: ThreadModel): boolean {
  return model.turns.some((turn) => turn.items.length > 0);
}

function hasOmittedBodyRows(model: ThreadModel | undefined): boolean {
  return model?.history?.turns.some((turn) => turn.items.some((item) => item.bodyOmitted === true)) === true;
}

// A background-normalized display cannot act as a held-snapshot baseline: an
// empty delta from the source would leave its omitted bodies missing. An
// outline session keeps a complete slim outline, so only a pruned display or a
// legacy session's stripped bodies need a fresh window.
function needsBackgroundBodyRefresh(ref: string, model: ThreadModel | undefined): boolean {
  if (hasPrunedIdentityRows(model)) return true;
  return !hasOutlineSession(ref) && hasOmittedBodyRows(model);
}

// A background session keeps a readable transcript resident. An outline
// session's capture already normalized its rows and reclaims heavy bodies when
// the tab leaves; a legacy session is normalized here so only heavy bodies
// move out of memory, keeping every summary, message and event kind.
function normalizeBackgroundHistoryBodies(ref: string, model: ThreadModel): ThreadModel {
  if (hasOutlineSession(ref) || model.history === undefined) return model;
  let stripped = false;
  const history = {
    ...model.history,
    turns: model.history.turns.map((turn) => {
      let turnStripped = false;
      const items = turn.items.map((item) => {
        if (item.bodyOmitted === true) return item;
        const outline = normalizeItemToOutline(item);
        if (outline.bodyOmitted === true) turnStripped = true;
        return outline;
      });
      if (!turnStripped) return turn;
      stripped = true;
      return { ...turn, items };
    }),
  };
  if (!stripped) return model;
  return withDisplay(model, history, model.overlay ?? {});
}

/**
 * Completes a live projection from the durable outline. Identity-only rows from
 * background pruning take their cached outline (including stripped tool rows
 * whose text and output are empty) when the cached row is at least as new; live
 * history identity and newer live rows are preserved.
 */
function mergeCachedOutline(
  current: ThreadModel,
  cached: ThreadModel,
  held: ThreadModel["overlay"] | undefined,
): ThreadModel {
  const cachedHistory = cached.history;
  if (cachedHistory === undefined) return current;
  // Durable notices paint first, then notices withheld during opening; live
  // models keep stream/preview/tool overlays solely from current.overlay.
  const cachedOverlay = displayConfirmedLive(current) ? filterOverlayNotices(cached.overlay, true) : cached.overlay;
  const overlay = { ...(cachedOverlay ?? {}), ...(held ?? {}), ...(current.overlay ?? {}) };
  if (current.history === undefined) return withDisplay(cached, cachedHistory, overlay);
  const cachedItems = new Map<string, HeldHistoryItem>();
  for (const turn of cachedHistory.turns) {
    for (const item of turn.items) cachedItems.set(historyItemKey(item), item);
  }
  // The live projection owns turn order: it carries the chronological and
  // live-turn placement the pane is already anchored to. The durable rows only
  // supply outlines for the identity-only rows that projection holds.
  const turns = current.history.turns.map((turn) => ({
    ...turn,
    items: turn.items.map((item) => {
      if (!itemIsIdentityOnly(item)) return item;
      const row = cachedItems.get(historyItemKey(item));
      return row !== undefined && !itemIsIdentityOnly(row) && (row.version ?? 0) >= (item.version ?? 0) ? row : item;
    }),
  }));
  const history = {
    ...cachedHistory,
    ...current.history,
    turns,
    ...(cachedHistory.outlineComplete === undefined ? {} : { outlineComplete: cachedHistory.outlineComplete }),
    ...(cachedHistory.oldestOutlinePosition === undefined
      ? {}
      : { oldestOutlinePosition: cachedHistory.oldestOutlinePosition }),
  };
  return withDisplay({ ...current, history }, history, overlay);
}
// A generation changes at every local goal request and every accepted goal
// authority (a matching notification or full hydration). A request response may
// publish its derived local state only while its generation is still current, so
// neither a later request nor accepted authoritative state that arrived during
// the await can be overwritten by that delayed response. This is independent of
// producer age: an older producer that sends no goal notification leaves the
// request generation current and keeps the existing immediate local commit
// behavior.
const goalUpdateGenerations = new Map<string, number>();

function invalidateGoalResponseFallback(ref: string): void {
  goalUpdateGenerations.set(ref, (goalUpdateGenerations.get(ref) ?? 0) + 1);
}

function beginCanonicalThreadClaim(ref: string, supersedePinnedOnly = false): void {
  if (canonicalThreadOwnerActive(ref) && !(supersedePinnedOnly && ownedOnlyByMutationPin(ref))) return;
  bumpOwnerGeneration(ref);
}

function hasLiveThreadOwner(ref: string): boolean {
  return canonicalThreadOwnerActive(ref) || hasFinalReleaseOwner(ref) || (watchRefCounts.get(ref) ?? 0) > 0;
}

function dropCachedPreviewIfUnowned(ref: string): void {
  if (hasLiveThreadOwner(ref)) return;
  const model = threadsStore.getState().threads.get(ref);
  if (model !== undefined && displayConfirmedLive(model)) return;
  if (model !== undefined) {
    removeThreadModelIndex(threadsIndex, model);
    threadsStore.setState((s) => {
      if (!s.threads.has(ref)) return s;
      return { threads: shardedMap(s.threads).without(ref) };
    });
  }
  closeOutlineSession(ref);
}

function invalidateCachedPreviewTokens(): void {
  for (const entry of previewEntries.values()) entry.token = undefined;
}

function dropCachedPreviews(refs?: readonly string[]): void {
  const targets = refs === undefined ? [...previewEntries.keys()] : refs;
  for (const ref of targets) {
    const entry = previewEntries.get(ref);
    if (entry !== undefined) entry.token = undefined;
    dropCachedPreviewIfUnowned(ref);
  }
}

function canPreviewCachedThread(ref: string): boolean {
  const state = threadsStore.getState();
  const existing = state.threads.get(ref);
  return (
    (existing === undefined || hasPrunedIdentityRows(existing)) &&
    !state.deletedRefs.has(ref) &&
    !outlineWritesSuppressed(ref) &&
    !outlineReadsDisabled(ref) &&
    hasTranscriptCachePort()
  );
}

export async function previewCachedThread(ref: string): Promise<void> {
  const existing = previewEntries.get(ref);
  if (existing !== undefined) {
    existing.count += 1;
    return;
  }
  const entry: PreviewEntry = { count: 1 };
  previewEntries.set(ref, entry);
  if (!canPreviewCachedThread(ref)) return;
  const openingToken = beginLocalOpening(ref);
  entry.token = openingToken;
  const stillValid = (): boolean =>
    previewEntries.get(ref) === entry && entry.token === openingToken && canPreviewCachedThread(ref);
  try {
    entry.open = openCachedOutline(undefined, ref, { readerOpened: true, stillValid });
    const opened = await entry.open;
    if (opened?.model === undefined || !stillValid()) return;
    // A poisoned cache with no displayable rows left is not a preview: painting
    // it would show a blank pane until the authoritative read answers.
    if (hasPrunedIdentityRows(opened.model) && !hasDisplayableItems(opened.model)) return;
    const current = threadsStore.getState().threads.get(ref);
    if (current === undefined) {
      putThreadModel(ref, opened.model);
      hydrateOmittedAskUser(ref, opened.model);
      return;
    }
    const sameIncarnation =
      current.history?.incarnation === undefined ||
      opened.model.history?.incarnation === undefined ||
      current.history.incarnation === opened.model.history.incarnation;
    if (!sameIncarnation) return;
    const restored = mergeCachedOutline(current, opened.model, undefined);
    putThreadModel(ref, restored);
    hydrateOmittedAskUser(ref, restored);
  } finally {
    settleLocalOpening(ref, openingToken);
  }
}

export function releaseCachedThreadPreview(ref: string): void {
  const entry = previewEntries.get(ref);
  if (entry === undefined) return;
  if (entry.count > 1) {
    entry.count -= 1;
    return;
  }
  // A pane releases its preview immediately after claiming the connected
  // reader, before that reader's first microtask can take the lookup.
  if (entry.open && canonicalThreadOwnerActive(ref)) entry.count = 0;
  else previewEntries.delete(ref);
  if (hasLiveThreadOwner(ref)) {
    if (isEntryTranscriptBackgroundOnly(ref)) reclaimOutlineBodiesForBackground(ref);
    return;
  }
  dropCachedPreviewIfUnowned(ref);
}

function retireCanonicalThreadIfUnowned(ref: string): void {
  if (canonicalThreadOwnerActive(ref)) return;
  if (previewEntries.get(ref)?.count === 0) previewEntries.delete(ref);
  retireOwnedHydration("thread", ref);
  // The final cache drain retains the model, subscription and pending payload,
  // not the departed owner's repair verdict. Fence that verdict separately so
  // even a reacquisition cannot let this read publish a late repairing status.
  const pending = pendingThreadHydrations.get(ref);
  if (pending) pending.repairingRetired = true;
  clearThreadRepairingIfUnowned(ref);
}

function beginHistoryHold(ref: string): void {
  beginCanonicalThreadClaim(ref);
  holdHistory(ref);
  syncTranscriptResidencyOwners(ref);
  syncThreadSubscription(ref);
}

async function endHistoryHold(ref: string): Promise<void> {
  if (releaseHistory(ref) > 0) return;
  syncTranscriptResidencyOwners(ref);
  retireCanonicalThreadIfUnowned(ref);
  syncThreadSubscription(ref);
  if (!canonicalThreadOwnerActive(ref)) dropUnpinnedModel(ref);
}

function hydrationIntentFor(ref: string): HydrationIntent {
  return foregroundHolds(ref) > 0 || isMutationPinned(ref) ? "foreground" : "background";
}
// A generation changes at every local human-note request and every accepted
// notes authority (a matching evener/notes/updated or full hydration). Same
// contract as goalUpdateGenerations above: a notes/human/set response may
// publish its derived local state only while its generation is still current,
// so neither a later request nor accepted authoritative state that arrived
// during the await can be overwritten by that delayed response. Per-verb,
// not shared with urls: the two verbs write disjoint fields (humanNote vs
// sessionUrls), and a urls/updated push carries no note state — sharing one
// generation would drop a note commit on an unrelated URL removal.
// Durable ordering survives hydration: an older retry must not displace a
// newer queued note even when both share the current authority generation.
const notesLatestIntentSequences = new Map<string, number>();
const notesUpdateGenerations = new Map<string, number>();

function invalidateNotesResponseFallback(ref: string): void {
  notesUpdateGenerations.set(ref, (notesUpdateGenerations.get(ref) ?? 0) + 1);
}

// Pushes whose acceptance retires a response-derived local commit: the goal
// push retires setGoal's, the notes push retires setHumanNote's. The
// pending-hydration path (targeted sets below) and the steady-state path
// (the per-method blocks in handleNotification) must agree on exactly this
// set, so it lives here rather than inline in both.
function isFallbackInvalidatingPush(method: string): boolean {
  return method === "evener/goal/updated" || method === "evener/notes/updated";
}
// A ref's in-flight hydration read with the client and ready epoch it was
// issued under, so a waiter can tell a failure on the current connection from
// one that outlived it. includeTurns is meaningful for watched reads only: a
// rich caller cannot share a lean read in flight, a lean caller may share a
// rich one.
class InflightHydrations {
  readonly #entries = new Map<
    string,
    { promise: Promise<ThreadModel | null>; client: AppwireClientLike; epoch: number; includeTurns: boolean }
  >();

  get(ref: string): Promise<ThreadModel | null> | undefined {
    return this.#entries.get(ref)?.promise;
  }
  has(ref: string): boolean {
    return this.#entries.has(ref);
  }
  client(ref: string): AppwireClientLike | undefined {
    return this.#entries.get(ref)?.client;
  }
  epoch(ref: string): number | undefined {
    return this.#entries.get(ref)?.epoch;
  }
  includeTurns(ref: string): boolean {
    return this.#entries.get(ref)?.includeTurns ?? false;
  }
  // The entry leaves when its own read settles, unless a newer read has
  // replaced it since.
  start(
    ref: string,
    promise: Promise<ThreadModel | null>,
    client: AppwireClientLike,
    epoch: number,
    includeTurns = false,
  ): void {
    this.#entries.set(ref, { promise, client, epoch, includeTurns });
    void promise
      .finally(() => {
        if (this.#entries.get(ref)?.promise === promise) this.#entries.delete(ref);
      })
      .catch(() => {});
  }
  delete(ref: string): void {
    this.#entries.delete(ref);
  }
  clear(): void {
    this.#entries.clear();
  }
}
const inflightHydrates = new InflightHydrations();

// This process-local token scopes current checkpoints to this browser instance.
// It is deliberately regenerated on reload and never persisted as identity.
const currentAppliedSequences = new Map<string, number>();
const currentThreadIds = new Map<string, string>();
const currentRefsByThreadId = new Map<string, Set<string>>();
function setCurrentThreadId(ref: string, threadId: string): void {
  const previous = currentThreadIds.get(ref);
  if (previous === threadId) return;
  if (previous !== undefined) {
    const refs = currentRefsByThreadId.get(previous);
    refs?.delete(ref);
    if (refs?.size === 0) currentRefsByThreadId.delete(previous);
  }
  currentThreadIds.set(ref, threadId);
  let refs = currentRefsByThreadId.get(threadId);
  if (!refs) {
    refs = new Set();
    currentRefsByThreadId.set(threadId, refs);
  }
  refs.add(ref);
}

let residencyIfCreated: TranscriptResidency | undefined;
const currentAdmissions = new Map<string, CurrentTranscriptAdmission>();

const trackedHydrationCompletions = new Map<string, Promise<void>>();

function registerHydrationCompletion(ref: string, completion: Promise<void>): void {
  trackedHydrationCompletions.set(ref, completion);
  void completion.then(
    () => settleHydrationRegistration(ref, completion),
    () => settleHydrationRegistration(ref, completion),
  );
}

// A tracked read publishes its own settlement in trackedHydrationCompletions
// so waiting consumers await its convergence. Hydration registrations displace
// each other: the newer attempt owns the ref's convergence.
function registerHydrationSettlement(ref: string, hydration: Promise<unknown>): Promise<void> {
  const completion = hydration.then(
    () => undefined,
    () => undefined,
  );
  registerHydrationCompletion(ref, completion);
  return completion;
}

// The map holds only pending registrations: an entry leaves through this
// settle or through a release retiring the lifecycle the pending read
// belonged to, so absence means settled-or-released. A displaced registration
// never deletes the newer entry that displaced it.
function settleHydrationRegistration(ref: string, completion: Promise<void>): void {
  if (trackedHydrationCompletions.get(ref) !== completion) return;
  trackedHydrationCompletions.delete(ref);
}

// Deliberate retirement of the ref's current tracked settlement registration,
// for a lifetime that just ended: the registration's source read can no longer
// publish, so a reacquired background lease must issue a fresh read instead of
// awaiting it. The dead read's own late resolution stays inert because the
// identity check above no longer matches the map it left.
function retireTrackedHydrationRegistration(ref: string): void {
  trackedHydrationCompletions.delete(ref);
}

// The identity a pending hydration accepts frames for. Both facts come from an
// authority, never from the stream: the routing is seeded from the published
// model when the read starts and re-seeded from the authoritative snapshot at
// the response cut, which is what lets a ref-less (threadId-only) frame after
// the cut be judged against the thread the snapshot actually named.
//
// threadId is therefore absent only before the cut of a hydration that had no
// published model to seed from - and in exactly that window there is no model
// at this ref for a ref-less frame to reach, and the cut discards whatever the
// buffer took anyway (pinned by "frames before the response cut leave no
// trace" in threads.test.ts). Learning an id from a buffered frame there is
// unobservable, which is why nothing does (kata j4b0).
type PendingHydrationRouting = {
  ref: string;
  threadId?: string;
};
type PendingTranscriptUpdate = ReceivedTranscriptUpdate;
type PendingThreadHydration = {
  client: AppwireClientLike;
  epoch: number;
  // The ref's mutation-state generation when this read was issued. A
  // successful authoritative publication marks the read current only while
  // the generation still matches: a durable outbox change during the read
  // (a receipt, a refusal, a settle) outranks the snapshot it predates, so
  // discovery must read again.
  mutationGeneration: number;
  notifications: PendingTranscriptUpdate[];
  backgroundBytes: number;
  backgroundInvalidated?: boolean;
  routing: PendingHydrationRouting;
  // The tracked-hydration attempt that owns this pending entry (tracked
  // hydrations only): the per-ref sequence beginThreadHydration stamps from
  // trackedHydrationAttempts, which the Stop-cancellation unwind compares
  // against that map so only the ref's newest attempt may unwind.
  attempt?: number;
  // The model this hydration's latest-window read was issued against
  // (already carrying the bumped history.issuedGeneration - see
  // issuedGenerationFor), when the ref already held a v6 model. undefined for
  // a ref's very first read, or one whose held model predates v6: there is no
  // held history for issueLatestWindowRead/applyReadResponse to work from, so
  // the response goes through hydrateThread's plain-replace path instead.
  baseModel?: ThreadModel;
  // The request generation this hydration's thread/read carries
  // (ThreadReadParams.requestGeneration), echoed by the response and used to
  // discard a superseded ErrorTranscriptHistoryFailed rejection.
  requestGeneration?: number;
  // The per-ref read sequence history-requesting hydration reads stamp from
  // (threadReadSequences): pending-entry currency is per-kind, so only this
  // shared counter orders reads across the tracked and watched maps — an
  // older read of one kind cannot publish over a newer read of the other.
  // A lean watched read (no turns) neither advances it nor publishes a
  // repair-clearing verdict: it does not touch the transcript index, so it
  // has no cross-kind repair verdict to order.
  readSequence: number;
  repairingRetired?: boolean;
};
// A thread/read subscribes before it returns its snapshot. Notifications can
// therefore arrive in the gap between the source subscription and snapshot
// response. Keep the newest hydration's notifications out of the old model,
// then fold them onto the returned snapshot before publishing it.
const pendingThreadHydrations = new Map<string, PendingThreadHydration>();
// The per-ref read sequence history-requesting reads stamp their pendings
// from: each map keeps its own current entry, so pending-entry currency alone
// cannot order a tracked read against a watched one. Monotonic per ref, and
// advanced only by reads that request history — a lean watched read carries
// the current value instead, so it cannot fence out a tracked read's repair
// verdict.
const threadReadSequences = new Map<string, number>();
// Tracked-hydration attempts: one monotonically increasing counter per ref,
// stamped onto each tracked pending and never reset. This is the currency the
// Stop-cancellation unwind requires: only the ref's NEWEST attempt may unwind
// the dispatch gate and recovery obligation, because only it can still speak
// for the state a Stop would cancel. A superseded refresh published nothing
// (publishThreadHydration refuses it), and an overtaken one's banking belongs
// to the newer attempt's fresh proof now, so a stale cancellation re-arming
// recovery would clobber a resume that already succeeded.
const trackedHydrationAttempts = new Map<string, number>();
const pendingMutationReconciliations = new Map<string, Promise<void>>();
const pendingWatchedHydrations = new Map<string, PendingThreadHydration>();
// Clear retires response ownership, not the mounted owner's need for a read.
const clearHydrationDemands = new Map<HydrationOwnerKind, Map<string, number>>();

// --- Notification routing index ---------------------------------------------
//
// handleNotification fires for EVERY notification on the socket. During a
// streaming turn that is dozens of delta frames per second, and its old shape
// ran notificationTargetsThread over EVERY entry of threads/watchedThreads for
// EVERY frame — O(tracked threads) per token. notificationRoutingKey
// (protocol/reducer.ts) is the single source of the routing precedence: a
// frame targets models by its own params.ref first, else by its
// params.threadId, else nothing. The models a frame can target are therefore
// fully determined by the frame's own keys, and only threadId needs an index:
// the ref route is the map itself (model.ref === its map key — every model
// enters a map through hydrateThread(resp, ref, ...), see the put/remove
// helpers below, which are the only membership paths).
//
// byThreadId: threadId -> Set<ref>  (several models may share a threadId: the
// same thread watched lean in watchedThreads while pane-owned in threads, or
// distinct refs the daemon maps to one id). A threadId-routed frame resolves
// each ref back through the map at route time, so it always folds onto the
// live model — a stale model object cannot linger, only a stale ref could,
// and one ref per slot is exactly what the map's own key invariant already
// guarantees.
//
// Index stability — why model identity changes never desynchronize it:
// applyNotification, prependOlderTurns and resolvePendingEscalation all build
// their results with `...model`, and hydrateThread is the ONLY function that
// ever sets a model's ref/threadId (protocol/reducer.ts). A model's routing
// keys are therefore stable for its lifetime in a map, so the index only
// needs maintenance on membership changes (add/replace/remove) — a reducer
// fold that produces a new model object under the same keys costs ZERO index
// work. The put helpers' ref invariant is the loud failure mode: a future
// code path that somehow violated it throws there rather than silently
// mis-routing.
type ThreadModelIndex = Map<string, Set<string>>;

function newThreadModelIndex(): ThreadModelIndex {
  return new Map();
}

// Record ref under model.threadId. `previous` is the model being replaced in
// the same map slot (or undefined for a pure add); a replace whose threadId
// moved is handled exactly — both memberships are updated.
function putThreadModelIndex(index: ThreadModelIndex, previous: ThreadModel | undefined, model: ThreadModel): void {
  if (previous && previous.threadId !== model.threadId) removeThreadModelIndex(index, previous);
  let refs = index.get(model.threadId);
  if (!refs) {
    refs = new Set();
    index.set(model.threadId, refs);
  }
  refs.add(model.ref);
}

function removeThreadModelIndex(index: ThreadModelIndex, model: ThreadModel): void {
  const refs = index.get(model.threadId);
  if (!refs) return;
  refs.delete(model.ref);
  if (refs.size === 0) index.delete(model.threadId);
}

// routeByNotificationKey selects the models a frame targets: the single
// model for a ref-routed frame (no wrapper array), the model list for a
// threadId-routed frame, or null when the frame routes nowhere. Routing
// equivalence with the pre-index scan lives on applyToMap — one-line version:
// ref route = map.get(ref), threadId route = byThreadId.get(threadId)
// resolved through the map. `skippedRefs` mirrors the scan's own exclusion
// set (a pending hydration owns the ref for this frame).
function routeByNotificationKey(
  map: ReadonlyMap<string, ThreadModel>,
  index: ThreadModelIndex,
  n: AnyNotification,
  skippedRefs: ReadonlySet<string> | undefined,
): ThreadModel | ThreadModel[] | null {
  const key = notificationRoutingKey(n);
  if (!key) return null;
  if ("ref" in key) {
    const model = map.get(key.ref);
    // model.ref === map key is the store's invariant (see the put helpers);
    // the check keeps this route exactly equivalent to the scan even for a
    // model that somehow violates it, instead of folding onto it.
    if (!model || model.ref !== key.ref) return null;
    return skippedRefs?.has(model.ref) ? null : model;
  }
  const refs = index.get(key.threadId);
  if (!refs) return null;
  const candidates: ThreadModel[] = [];
  for (const ref of refs) {
    if (skippedRefs?.has(ref)) continue;
    const model = map.get(ref);
    if (model) candidates.push(model);
  }
  return candidates.length > 0 ? candidates : null;
}

const threadsIndex = newThreadModelIndex();
const watchedThreadsIndex = newThreadModelIndex();

// Shared empty pending-ref set: handleNotification's steady state (no
// hydration in flight) allocates nothing per frame.
const EMPTY_PENDING_REFS: ReadonlySet<string> = new Set();

// The membership maintenance surface for threads/watchedThreads — the ONLY
// places a model enters or leaves either map, so no future mutation site can
// forget its index line. Each computes the next map at the call site and
// passes a plain patch to setState (matching the release paths' shape): a
// zustand updater must stay a pure compute-next-state function, not a home
// for module-level side effects an updater rerun would replay.
//
// putThreadModel is exported for the dev harness seeders
// (dev/surface-sections/composer.tsx, dev/overflowharness-entry.tsx), which
// seed fixture panes exactly the way production hydration publishes real
// ones — through the same membership path, index maintenance included, so
// dev-seeded models are routable by ref AND threadId like any other.
// assertModelRefMatchesKey guards BOTH membership paths — pure add and
// replace. The replace path used to be the only one that threw, but a pure
// add filed under a key its own ref contradicts breaks the same map key ===
// model.ref invariant every ref-routed frame's map.get (and the index) leans
// on, so it throws for the same reason: loudly, before it can mis-route.
function assertModelRefMatchesKey(
  ref: string,
  model: ThreadModel,
  watched: boolean,
  previous: ThreadModel | undefined,
): void {
  if (model.ref === ref) return;
  const mapName = watched ? "watched " : "";
  if (!previous) {
    throw new Error(
      `threads store: added ${mapName}model ref disagrees with map key (${ref} != ${model.ref}) — map key and model.ref must agree`,
    );
  }
  throw new Error(
    `threads store: replaced ${mapName}model ref moved (${previous.ref} -> ${model.ref}) — map key and model.ref must agree`,
  );
}

export function putThreadModel(ref: string, model: ThreadModel): void {
  putThreadModels(ref, model, undefined);
}

function putWatchedThreadModel(ref: string, model: ThreadModel): void {
  putThreadModels(ref, undefined, model);
}

// putThreadModels is the dual-map variant the combined actions use: the SAME
// model (or its two per-map resolutions) lands in threads and watchedThreads
// through ONE setState, so a synchronous subscriber between the two halves
// of the update — the split the sequential putThreadModel +
// putWatchedThreadModel pair introduced — cannot observe threads updated
// while watchedThreads still holds the stale model. `threadModel`/
// `watchedModel` are the models to file (the caller computes them first:
// hydrateThread for clearThread, resolvePendingEscalation for
// resolveEscalation); pass undefined for either to leave that map untouched,
// matching the old single-setState patch shape exactly. Both routing indexes
// are maintained in the same step, and both put helpers' ref invariant is
// re-checked here (the same assertModelRefMatchesKey) rather than trusted.
function putThreadModels(
  ref: string,
  threadModel: ThreadModel | undefined,
  watchedModel: ThreadModel | undefined,
): void {
  const state = threadsStore.getState();
  const previousThread = state.threads.get(ref);
  const previousWatched = state.watchedThreads.get(ref);
  if (threadModel) assertModelRefMatchesKey(ref, threadModel, false, previousThread);
  if (watchedModel) assertModelRefMatchesKey(ref, watchedModel, true, previousWatched);

  const patch: Partial<ThreadsStoreState> = {};
  if (threadModel) {
    putThreadModelIndex(threadsIndex, previousThread, threadModel);
    patch.threads = shardedMap(state.threads).with(ref, threadModel);
  }
  if (watchedModel) {
    putThreadModelIndex(watchedThreadsIndex, previousWatched, watchedModel);
    patch.watchedThreads = shardedMap(state.watchedThreads).with(ref, watchedModel);
  }
  if (!threadModel && !watchedModel) return;
  threadsStore.setState(patch);
  // stop-cancellation-outbox §6, the cross-tab half: a published model whose
  // thread id differs from the one it replaces is a clear that landed
  // somewhere else - another tab dispatched it, and its response and
  // best-effort removal never reach this tab. The publication is the one clear
  // signal every tab observes on its own (the BroadcastChannel wakeup is a
  // timing hint, never an authority), so whichever tab sees the transition
  // completes the removal, scoped to the instance the transition provably
  // replaced: the current instance's canceled rows keep their explicit-Retry
  // contract.
  const supersededInstances = new Set<string>();
  // The comparison is the fused identity the fence uses (instanceId ??
  // threadId), never threadId alone: a replacement can rotate the instance
  // while retaining the thread id, and RoboRev's fresh review caught exactly
  // that rotation passing a threadId-only check.
  const supersededThreadInstance = threadInstanceID(previousThread);
  const supersededWatchedInstance = threadInstanceID(previousWatched);
  if (
    threadModel &&
    supersededThreadInstance !== undefined &&
    supersededThreadInstance !== threadInstanceID(threadModel)
  )
    supersededInstances.add(supersededThreadInstance);
  if (
    watchedModel &&
    supersededWatchedInstance !== undefined &&
    supersededWatchedInstance !== threadInstanceID(watchedModel)
  )
    supersededInstances.add(supersededWatchedInstance);
  for (const instanceThreadId of supersededInstances) discardSupersededInstanceCanceled(ref, instanceThreadId);
}

// The observing half of §6's cross-tab removal. Observation only: a model
// publication must never be what first mints the mutation runtime (its startup
// scan would then run on the next hydration instead of the first send). The
// no-runtime return below is unreachable in a connected tab: the ready flow
// mints the runtime (rewireClient's direct handleReady call, whose opening
// getMutationRuntime) before any publication that could observe a replacement
// instance completes, and a tab without IndexedDB never mints one but also has
// no durable rows to remove - so the rows this guard could skip are exactly
// none (pinned by the earliest-publication test in threads.test.ts).
function discardSupersededInstanceCanceled(targetRef: string, supersededThreadId: string): void {
  const runtime = mutationRuntime;
  if (!runtime) return;
  void runtime.storage
    .discardCanceledOfInstance(targetRef, supersededThreadId)
    .then(() => {
      if (!isCurrentMutationRuntime(runtime)) return;
      // Rows left the outbox: in-flight reads for the ref are stale.
      noteMutationStateChange(targetRef);
      // Every successful cleanup notifies AND refreshes pins, zero included -
      // the local discard path's own rule. Zero says what THIS tab's write
      // removed, never what another tab removed from under this tab's cached
      // projection or in-memory pin: zero is exactly what another tab's
      // identical cleanup leaves this one, and that other tab's removal may
      // have taken the ref's last durable row without this tab observing it.
      // The notify refreshes the projection; the pin refresh lets a later
      // releaseThread drop a model whose rows are already gone - a stale pin
      // keeps it pinned, and the cleared model leaks. The pin-only variant,
      // never the full refresh: a removal-triggered cleanup has authority
      // over the pin and none over dispatchability - a full refresh can read
      // the stores empty while an enqueue is mid-chain and de-arm a dispatch
      // the chain already scheduled (the supersede-discard listener's rule).
      notifyMutationPersistence([targetRef]);
      void refreshMutationPinAfterRemoval(runtime, targetRef).catch(() => {});
    })
    .catch(() => {});
}

function removeThreadModel(ref: string): void {
  cacheLifetimeHeld.delete(ref);
  const removed = threadsStore.getState().threads.get(ref);
  if (removed) removeThreadModelIndex(threadsIndex, removed);
  // The shell-only cache metadata leaves with the model: the fields' whole
  // meaning is "this ref's CURRENT model is an unverified cached shell", so a
  // final release must not leave a ref named with no model behind (Tasks 6/7
  // read them). The clear's suppression and the lease that armed it end with
  // the same final release (spec, "The clear-cached-sessions setting"):
  // premature suppression decays with the final release of each open ref,
  // so the next open of the same ref starts with no lease and no
  // suppression. Even a verified or suppression-only lifetime leaves here.
  threadsStore.setState((s) => {
    if (!s.cacheLifetimes.has(ref)) return s;
    return { cacheLifetimes: releaseCacheLifetime(s.cacheLifetimes, ref) };
  });
  threadsStore.setState((s) => {
    if (!s.threads.has(ref) && !s.frameTimes.has(ref) && !s.deletedRefs.has(ref)) return s;
    const nextThreads = shardedMap(s.threads).without(ref);
    const nextFrameTimes = new Map(s.frameTimes);
    nextFrameTimes.delete(ref);
    const nextDeletedRefs = new Set(s.deletedRefs);
    nextDeletedRefs.delete(ref);
    return {
      threads: nextThreads,
      frameTimes: nextFrameTimes,
      deletedRefs: nextDeletedRefs,
    };
  });
}

function removeWatchedThreadModel(ref: string): void {
  const removed = threadsStore.getState().watchedThreads.get(ref);
  if (removed) removeThreadModelIndex(watchedThreadsIndex, removed);
  threadsStore.setState((s) => {
    if (!s.watchedThreads.has(ref)) return s;
    return { watchedThreads: shardedMap(s.watchedThreads).without(ref) };
  });
}

// One owned hydration lifecycle per (ref, owner kind, owner generation). It
// exists only while that owner still needs a first authoritative model and the
// newest attempt has failed: the attempt that failed schedules exactly one
// retry through it, and every owner of that generation awaits the one
// firstHydration promise instead of racing its own read.
//
// Backoff paces those retries and nothing else. Release, client identity, ready
// epoch, and owner generation are the correctness fences, and they are all
// enforced by one mechanism: each of them retires this record, and retiring a
// record cancels the retry it holds (closeOwnedHydration).
type HydrationOwnerKind = "thread" | "watched";
type HydrationIntent = "foreground" | "background" | "final";

interface OwnedHydration {
  generation: number;
  retryAttempt: number;
  cancelRetry: (() => void) | null;
  // Settles with the model this lifecycle publishes, or null once the
  // lifecycle is retired (release, client swap, new ready generation) so a
  // waiting owner re-arms against the current generation instead of hanging.
  firstHydration: Promise<ThreadModel | null>;
  settle: (model: ThreadModel | null) => void;
}

const ownedThreadHydrations = new Map<string, OwnedHydration>();
const ownedWatchedHydrations = new Map<string, OwnedHydration>();

// A scheduler, not a clock: tests install a manual queue and invoke the retry
// callback directly, so no assertion in this store's suite depends on elapsed
// time. The returned function cancels the scheduled callback. Every retry pace
// below is the same shape: the delay for attempt N is the base doubled N-1
// times, capped at its ceiling.
type RetryScheduler = (attempt: number, retry: () => void) => () => void;

function backoffRetrySchedulerFor(baseMs: number, maxMs: number): RetryScheduler {
  return (attempt, retry) => {
    const delay = Math.min(maxMs, baseMs * 2 ** Math.max(0, attempt - 1));
    const timer = setTimeout(retry, delay);
    return () => clearTimeout(timer);
  };
}

const HYDRATION_RETRY_BASE_MS = 500;
const HYDRATION_RETRY_MAX_MS = 15_000;

const backoffHydrationRetryScheduler: RetryScheduler = backoffRetrySchedulerFor(
  HYDRATION_RETRY_BASE_MS,
  HYDRATION_RETRY_MAX_MS,
);

let hydrationRetryScheduler: RetryScheduler = backoffHydrationRetryScheduler;

export function installHydrationRetrySchedulerForTests(scheduler: RetryScheduler): () => void {
  const previous = hydrationRetryScheduler;
  hydrationRetryScheduler = scheduler;
  return () => {
    hydrationRetryScheduler = previous;
  };
}

// #4342's paced re-drive for a mutation the hub refused in band as transient
// backpressure: the row stays queued, and this paces when the next attempt
// goes out so a saturated hub is not hammered and a freed hub is re-driven
// promptly, mirroring the hydration retry's injectable seam.
const BACKPRESSURE_RETRY_BASE_MS = 500;
const BACKPRESSURE_RETRY_MAX_MS = 15_000;

const backoffBackpressureRetryScheduler: RetryScheduler = backoffRetrySchedulerFor(
  BACKPRESSURE_RETRY_BASE_MS,
  BACKPRESSURE_RETRY_MAX_MS,
);

let backpressureRetryScheduler = backoffBackpressureRetryScheduler;

export function installBackpressureRetrySchedulerForTests(scheduler: RetryScheduler): () => void {
  const previous = backpressureRetryScheduler;
  backpressureRetryScheduler = scheduler;
  return () => {
    backpressureRetryScheduler = previous;
  };
}

// A failed Send-resumes drive is not a dead end: while the ref's restart
// obligation stands, this owner re-drives the resume with capped backoff and
// no attempt limit, retiring the moment one resume lands (or the fence clears
// without it). Native's settle path already retries refused resumes for its
// parked rows; this is the browser's owner for the same recovery, mirroring
// the hydration and backpressure seams.
const RESUME_RETRY_BASE_MS = 5_000;
const RESUME_RETRY_MAX_MS = 60_000;

const backoffResumeRetryScheduler: RetryScheduler = backoffRetrySchedulerFor(RESUME_RETRY_BASE_MS, RESUME_RETRY_MAX_MS);

let resumeRetryScheduler = backoffResumeRetryScheduler;

export function installResumeRetrySchedulerForTests(scheduler: RetryScheduler): () => void {
  const previous = resumeRetryScheduler;
  resumeRetryScheduler = scheduler;
  return () => {
    resumeRetryScheduler = previous;
  };
}

// Per ref, the armed retry as one entry - its pace count and its cancel handle,
// one structure, not two kept in sync. Module-side like transientRefusalCancels:
// an imperative side-channel to timers the reactive state cannot hold. The
// entry outlives a fired callback (its handle is dropped then) so the pace keeps
// doubling across the loop; only retire - a landed resume, a cleared fence - may
// reset it. The cancel handle also retires an armed retry whose fence cleared by
// other means: the fire-time re-check retires it on the next wake rather than
// checking on every obligation transition. A retry an identity-changing resume
// armed also carries the resumed identity's Stop fences.
const resumeRetries = new Map<string, { attempt: number; cancel?: () => void; resumed?: ResumedStopFence }>();

// The one read every durable stop fence decision shares: a store that cannot
// answer is an unread epoch, and an unread epoch cancels nothing - the same
// store cannot have recorded the Stop either.
async function readDurableStopEpoch(runtime: MutationRuntime | null, ref: string): Promise<number | undefined> {
  if (runtime === null) return undefined;
  try {
    return await runtime.storage.readStopEpoch(ref);
  } catch {
    return undefined;
  }
}

// A fence judges only epochs that answered: undefined on either side is an
// unread store, not a Stop, so it is never a mismatch.
function stopEpochMoved(fresh: number | undefined, fence: number | undefined): boolean {
  return fresh !== undefined && fence !== undefined && fresh !== fence;
}

function scheduleResumeRetryForFence(
  ref: string,
  armedStopEpoch: number | undefined,
  armedResumedFence: ResumedStopFence | undefined,
  awaitsHub: boolean,
): void {
  const existing = resumeRetries.get(ref);
  // A prior arm can still stand when a NEW drive fails - a press that arrived
  // while the old backoff ticked. The standing entry's fences belong to the
  // drive that armed it; the failure now arming supersedes them with this
  // drive's fences, or the stale pre-Stop epoch would retire the new Send's
  // recovery at the next fire and leave its pressed row parked. The pace
  // count survives the supersession, so the backoff keeps its doubling.
  // An attempt that found no connection asked the hub nothing, so it slows
  // nothing down: the pace starts anew and the hub's return is met early.
  existing?.cancel?.();
  const attempt = awaitsHub ? 1 : (existing?.attempt ?? 0) + 1;
  // The Stop fences travel with the armed retry: the page's Stop generations
  // (this tab's Stops), the original ref's DURABLE stop epoch captured before
  // the attempt that armed it, and - for an identity-changing resume - the
  // resumed identity's generation and durable epoch captured at adoption; the
  // durable epochs are the ones a Stop from ANY tab bumps, including a
  // force-stop this page never sees as a generation. A fired drive that finds
  // any of them moved is a drive whose user intent a Stop has since reversed:
  // retire it instead of re-driving the resume and restarting the daemon the
  // user stopped. cancelPendingUserIntents retires the armed retry at this
  // page's own Stops, on either identity; these fire-time checks cover a Stop
  // that lands between the arm and this wake, and one from another tab.
  const armedStopGeneration = userIntentStopGenerations.get(ref) ?? 0;
  const cancel = resumeRetryScheduler(attempt, () => {
    // Drop only the handle, not the entry: the pace count persists so the
    // next failure schedules at the next step, and the re-check below still
    // owns retiring the whole entry when the fence is gone.
    const fired = { attempt, resumed: armedResumedFence };
    if (resumeRetries.has(ref)) resumeRetries.set(ref, fired);
    void (async () => {
      const state = threadsStore.getState();
      if (!state.threads.has(ref) || !state.restartBlockingObligations.has(ref)) {
        retireResumeRetry(ref);
        return;
      }
      if ((userIntentStopGenerations.get(ref) ?? 0) !== armedStopGeneration) {
        retireResumeRetry(ref);
        return;
      }
      // The durable fence is only as strong as the durable store: a Stop
      // cannot bump the epoch while that store is unreadable, and an arm that
      // could not read the epoch carries no fence to compare, so both unread
      // shapes check as unchanged rather than blocking the re-drive - and a
      // fire whose own read fails falls through to the drive rather than
      // silently stranding the retry.
      if (armedStopEpoch !== undefined) {
        const firedStopEpoch = await readDurableStopEpoch(mutationRuntime, ref);
        if (stopEpochMoved(firedStopEpoch, armedStopEpoch)) {
          retireResumeRetry(ref);
          return;
        }
      }
      // The resumed identity's fences: an identity-changing resume armed this
      // retry, so a Stop of the resumed ref - another pane of this page moves
      // its generation, another tab moves its durable epoch - retires it just
      // as a Stop of the original does.
      if (armedResumedFence !== undefined) {
        if ((userIntentStopGenerations.get(armedResumedFence.ref) ?? 0) !== armedResumedFence.generation) {
          retireResumeRetry(ref);
          return;
        }
        if (armedResumedFence.epoch !== undefined) {
          const firedResumedEpoch = await readDurableStopEpoch(mutationRuntime, armedResumedFence.ref);
          if (stopEpochMoved(firedResumedEpoch, armedResumedFence.epoch)) {
            retireResumeRetry(ref);
            return;
          }
        }
      }
      // The epoch read above was awaited: a Stop may have retired this retry
      // while it was pending, and a read that snapshotted before that Stop's
      // cancellation write passes the comparison above. Re-decide at the
      // point the drive is acquired - the entry may be gone (retired by the
      // Stop, or the fence cleared), a newer owner may have replaced it (the
      // entry is no longer this wake's), or the page's own Stop
      // generations may have moved. In every shape this wake no longer speaks
      // for the user's resume intent, and it owns nothing to retire.
      if (resumeRetries.get(ref) !== fired || (userIntentStopGenerations.get(ref) ?? 0) !== armedStopGeneration) {
        return;
      }
      void resumeFencedForSend(ref, true, { stopEpoch: armedStopEpoch, resumed: armedResumedFence });
    })();
  });
  resumeRetries.set(ref, { attempt, cancel, resumed: armedResumedFence });
}

function retireResumeRetry(ref: string): void {
  resumeRetries.get(ref)?.cancel?.();
  resumeRetries.delete(ref);
}

// Per ref, the cancel handle of the paced retry the ref's last in-band
// refusal armed. Serialized per-ref dispatch means at most one refused row
// per ref at a time (the FIFO head), so one handle per ref is exact. The
// refused-row fact itself (the row id and the pace count) lives in the
// store's transientRefusalPaces — one structure, not two kept in sync — so
// these handles are the only module-side state: an imperative side-channel to
// timers the reactive state cannot hold.
const transientRefusalCancels = new Map<string, () => void>();

// Records a hub backpressure refusal of one queued row: marks the row busy in
// the store and arms its paced retry, replacing any timer an earlier
// refusal for the row already armed. The retry re-drives the ref's ordinary
// dispatch, which every ready, discovery and lifecycle event also does —
// the pace only shortens the wait. The published entry leaves with
// settlement (pruneSettledTransientRefusals), not with the attempt: an
// in-flight attempt is still the refusal being worked.
function markTransientMutationRefusal(runtime: MutationRuntime, record: MutationOutboxRecord): void {
  const previous = threadsStore.getState().transientRefusalPaces.get(record.targetRef);
  const attempt = previous?.clientMutationId === record.clientMutationId ? previous.attempt + 1 : 1;
  // The refused row is the ref's one refused row (serialized dispatch), so
  // the retry an earlier refusal for it armed is superseded: cancel it
  // before arming the replacement, or refusals arriving faster than the
  // timer fires would stack one live timer per refusal.
  transientRefusalCancels.get(record.targetRef)?.();
  const cancelRetry = backpressureRetryScheduler(attempt, () => {
    // The handle is spent at its own fire: `transientRefusalRetryPending`
    // reads this map, and a fired timer must not keep suppressing the
    // projection hand-off once nothing is left to re-drive the ref - the
    // marker outlives the timer (it clears on settlement), so the map is
    // the one structure that tracks the timer's own lifetime.
    transientRefusalCancels.delete(record.targetRef);
    if (!isCurrentMutationRuntime(runtime)) return;
    scheduleMutationDispatch(runtime, [record.targetRef]);
  });
  transientRefusalCancels.set(record.targetRef, cancelRetry);
  threadsStore.setState((state) => ({
    transientRefusalPaces: new Map(state.transientRefusalPaces).set(record.targetRef, {
      clientMutationId: record.clientMutationId,
      attempt,
    }),
  }));
}

// The settlement half of the busy marker's contract: the marker clears when
// the refused record settles — a receipt, a recovery transfer, a blocked
// reclassification. Every settlement the dispatcher performs changes storage
// and notifies onStorageChange for the ref, so this prune rides that
// notification: it re-reads the refused row by its primary key and clears
// the entry when that row no longer sits submitting there. A refused retry
// does not disturb the ladder — the transient refusal path changes nothing a
// reader can see and notifies nothing.
async function pruneSettledTransientRefusals(runtime: MutationRuntime, targetRefs: Iterable<string>): Promise<void> {
  for (const targetRef of targetRefs) {
    const entry = threadsStore.getState().transientRefusalPaces.get(targetRef);
    if (!entry) continue;
    const cancelRetry = transientRefusalCancels.get(targetRef);
    // A failed read proves nothing, so it clears nothing: the marker and its
    // armed retry stay for a later recovery pass. The prune is fire-and-forget
    // at every call site, so containing the failure here is also what keeps a
    // storage error from escaping as an unhandled rejection.
    let row: MutationOutboxRecord | undefined;
    try {
      row = await runtime.storage.getOutbox(entry.clientMutationId);
    } catch {
      continue;
    }
    if (!isCurrentMutationRuntime(runtime)) return;
    if (row?.state === "submitting") continue;
    // The refused row settled: its entry, its busy marker, and any retry
    // still armed for it are spent. The identity checks keep a refusal that
    // replaced this entry between the read and the clear.
    cancelRetry?.();
    if (transientRefusalCancels.get(targetRef) === cancelRetry) transientRefusalCancels.delete(targetRef);
    threadsStore.setState((state) => {
      if (state.transientRefusalPaces.get(targetRef)?.clientMutationId !== entry.clientMutationId) return state;
      const next = new Map(state.transientRefusalPaces);
      next.delete(targetRef);
      return { transientRefusalPaces: next };
    });
  }
}

// A refused promote that lands in recovery AFTER its queue entry's delivery
// was already visible (the refusal's transfer follows a hydration that could
// not see it coming) must settle against the delivery evidence it arrives
// into: the storage-change notification the transfer fires is the one moment
// the runtime can reconcile the two without waiting for the next read.
// Fire-and-forget like the prune above: a storage failure stays contained.
async function retireDeliveredPromoteRecoveriesForRefs(
  runtime: MutationRuntime,
  targetRefs: Iterable<string>,
): Promise<void> {
  for (const targetRef of targetRefs) {
    const settled = settledSourceIds(trackedThreadModel(targetRef));
    if (settled.size === 0) continue;
    let retired: string[] = [];
    try {
      retired = await runtime.storage.retireDeliveredPromoteRecoveries(targetRef, settled);
    } catch {
      continue;
    }
    // The retirement deleted rows this tab's projections may still hold: the
    // storage-side delete reaches IndexedDB but no persistence subscriber
    // hears it, so a cached recovery row would render again until some later
    // read re-projects. The dispatcher's own onStorageChange fired BEFORE
    // this retire ran, so the notification it carried read the row still
    // present. Only a retirement that removed something owes a fresh one:
    // the gate keeps ordinary frames from waking the projection refresh for
    // every session with mere transcript evidence (which would start the
    // mutation runtime in hosts that never opened it). Sibling tabs hold the
    // same stale cache with no local retire to clear it, so the wake goes to
    // them; this tab's own refresh is the notifyMutationPersistence above.
    if (retired.length > 0) {
      notifyMutationPersistence([targetRef]);
      runtime.outbox.announceCrossTabWork(targetRef);
    }
    if (!isCurrentMutationRuntime(runtime)) return;
  }
}

let unwireNotification: (() => void) | null = null;
let unwireReady: (() => void) | null = null;

// This store's own guard: keybindings.ts and transcriptDisplay.ts wire the
// same connectionStore client through their own instances, so the three never
// contend over one shared registration slot.
const readyGenerationCallback = createReadyGenerationCallback();
let dispatchReadyClient: AppwireClientLike | null = null;
let dispatchReadyEpoch = -1;
const dispatchableMutationRefs = new Set<string>();
// Per ref, the clientMutationIds of that ref's durably committed rows this tab
// has not yet proven handled. The fallback's ordering guard asks exactly one
// question - does this ref have a committed row that has not been delivered? -
// and this map answers it with the rows themselves rather than a boolean that
// has to be guessed at. Deliberately NOT the mutation pins: that is a
// retention pin, and a canceled row (which leaves only on an explicit Retry or
// the thread going away) keeps a ref pinned with nothing left to deliver.
//   - a commit whose row is not born-canceled adds that row's id (every writer
//     can name its row: the send funnel from the record, the recovery writes
//     from the record they create or the id they reopen);
//   - a settle that proves delivery (settleReceipt / settleApplied) removes it;
//   - a successful read replaces the ref's ids with the non-canceled rows it
//     observed - also how a persisted row this tab never committed (a reload,
//     another tab) enters the set;
//   - a cancel path that cannot name its rows leaves them until that next
//     successful read;
//   - a failed read changes nothing: guessing "nothing is undelivered" while
//     storage is unreadable is precisely the reorder this guard exists to
//     prevent.
const undeliveredMutationIds = new Map<string, Set<string>>();
// Whether the guard's question is answered yes for a ref, for the places that
// want a bool (the fallback admission, disarmQuiescedMutationArm).
function hasUndeliveredMutation(ref: string): boolean {
  return (undeliveredMutationIds.get(ref)?.size ?? 0) > 0;
}
function noteUndeliveredMutation(ref: string, clientMutationId: string): void {
  const ids = undeliveredMutationIds.get(ref) ?? new Set<string>();
  ids.add(clientMutationId);
  undeliveredMutationIds.set(ref, ids);
}
// A proven delivery, from the two settle writes (see the runtime's storage
// wiring). This is what clears a settled row - no read required, so a settle
// whose clearing refresh fails cannot leave the guard armed forever. Only the
// id removal lives here; the read invalidation is separate and unconditional
// (see noteMutationStateChange), because a settle for a row this tab never
// registered still changed the ref's outbox.
function noteHandledMutation(clientMutationId: string): void {
  for (const [ref, ids] of undeliveredMutationIds) {
    if (!ids.delete(clientMutationId)) continue;
    if (ids.size === 0) undeliveredMutationIds.delete(ref);
  }
}
// A successful read is the authoritative snapshot of the ref: its ids are
// exactly the rows that read observed as non-canceled work.
function replaceUndeliveredMutations(ref: string, clientMutationIds: Iterable<string>): void {
  const ids = new Set(clientMutationIds);
  if (ids.size === 0) undeliveredMutationIds.delete(ref);
  else undeliveredMutationIds.set(ref, ids);
}
// The rule, in one place: ANY change to a ref's durable outbox state advances
// that ref's generation of read invalidation, so a read that began before the
// change discards its snapshot instead of restoring what the change resolved
// (or dropping what it added). Whoever performs the change names the ref: a
// commit, a settle (the storage reports the settled record's own ref), a cancel
// or a removal. A read's own reconciliation does not advance: reads are what
// the generation is compared against, and advancing there would let a newer
// read's snapshot be discarded by an older one.
const mutationStateGenerations = new Map<string, number>();
function noteMutationStateChange(ref: string): void {
  // The last journal ask did not cover a copy accepted since.
  acceptedCopyReplayKeys.delete(ref);
  mutationStateGenerations.set(ref, (mutationStateGenerations.get(ref) ?? 0) + 1);
}
// The mutation-state generation a ref's last authoritative read covered.
// Discovery keeps a ref with a retained accepted display copy discoverable
// for as long as the message waits, so without this marker every two-second
// pass would re-transfer the transcript for state the client already holds.
// A generation change (any durable outbox change, including a refusal whose
// reply only a read carries) or live outbox work opens the gate again; only
// once a read has run since the latest change does the poll stop.
const discoveryReadGenerations = new Map<string, number>();
function discoveryReadIsCurrent(ref: string): boolean {
  return discoveryReadGenerations.get(ref) === (mutationStateGenerations.get(ref) ?? 0);
}
// Per-ref count of durable enqueues whose write is still in flight (from the
// click until enqueueDurableMutation settles). dispatchableMutationRefs cannot
// serve this: a background pin refresh clears a ref's arm when the outbox reads
// empty, which it does while another enqueue's write is still uncommitted, so an
// arm is not proof that a concurrent enqueue is outstanding. This count is that
// proof, and only the fallback's ordering guard reads it.
const inflightDurableEnqueues = new Map<string, number>();

// Pane, watch and durable outbox holders share one local lease. Activity views
// hold their own leases on the same routing ref and actual client identity.
const threadSubscriptions = new Map<string, { client: AppwireClientLike; lease: ThreadSubscriptionLease }>();

function syncThreadSubscription(ref: string, client = getWiredClient()): ThreadSubscriptionLease | undefined {
  const previous = threadSubscriptions.get(ref);
  const held = hasLiveThreadOwner(ref);
  if (previous && (!held || previous.client !== client)) {
    previous.lease.release();
    threadSubscriptions.delete(ref);
  }
  if (!held) {
    closeOutlineSession(ref);
    return;
  }
  if (!client) return;
  const existing = threadSubscriptions.get(ref);
  if (existing) return existing.lease;
  const lease = acquireThreadSubscription(client, ref);
  threadSubscriptions.set(ref, { client, lease });
  return lease;
}

function releaseThreadSubscriptions(): void {
  for (const { lease } of threadSubscriptions.values()) lease.release();
  threadSubscriptions.clear();
}

function pinMutationRef(ref: string): void {
  beginCanonicalThreadClaim(ref);
  pinMutation(ref);
  syncTranscriptResidencyOwners(ref);
  syncThreadSubscription(ref);
}

function unpinMutationRef(ref: string): void {
  unpinMutation(ref);
  syncTranscriptResidencyOwners(ref);
  retireCanonicalThreadIfUnowned(ref);
  syncThreadSubscription(ref);
}

interface MutationRuntime {
  storage: MutationOutboxIndexedDB;
  // Bound to the attachment shape this host stages, like the outbox above.
  dispatcher: MutationDispatcher<MutationAttachment>;
  // The web's attachments carry bytes, so its outbox is the shared class bound
  // to the record shape with a Blob in it.
  outbox: MutationOutbox<MutationAttachment>;
  idleRecovery: Map<string, { key: string; retryAt: number }>;
  start: Promise<void>;
  active: boolean;
}

let mutationRuntime: MutationRuntime | null = null;
let mutationStorageForTests: MutationOutboxIndexedDB | null = null;
let createMutationBroadcastChannelForTests: NonNullable<MutationOutboxOptions["createBroadcastChannel"]> | undefined;

type MutationPersistenceListener = (targetRefs: string[], committed?: MutationCommit) => void;
const mutationPersistenceListeners = new Set<MutationPersistenceListener>();

// What became of a message that provably did not reach its session: the person
// took it back, the hub refused it for good, or, with `requeuedAs`, the person
// put it in line again under a new id. It is named by the id it goes out under.
interface UnsentMessageChange {
  clientMutationId: string;
  requeuedAs?: string;
}
type UnsentMessageListener = (change: UnsentMessageChange) => void;
const unsentMessageListeners = new Set<UnsentMessageListener>();

export function subscribeUnsentMessages(listener: UnsentMessageListener): () => void {
  unsentMessageListeners.add(listener);
  return () => unsentMessageListeners.delete(listener);
}

function publishUnsentMessage(change: UnsentMessageChange): void {
  for (const listener of unsentMessageListeners) listener(change);
}

function noteUnsentMessage(record: MutationOutboxRecord, requeuedAs?: string): void {
  if (!neverLeftClient(record)) return;
  publishUnsentMessage({
    clientMutationId: record.clientMutationId,
    ...(requeuedAs === undefined ? {} : { requeuedAs }),
  });
}

// What another tab, or this page's own next read, says about rows that left the
// shared outbox. "recorded": the other tab removed them because its history
// names them. "read": a read asked for as `readSequence` told this page the
// session's state.
export type RecordedElsewhereChange =
  | { kind: "recorded"; ref: string; clientMutationIds: string[] }
  | { kind: "read"; ref: string; readSequence: number };
type RecordedElsewhereListener = (change: RecordedElsewhereChange) => void;
const recordedElsewhereListeners = new Set<RecordedElsewhereListener>();

export function subscribeRecordedElsewhere(listener: RecordedElsewhereListener): () => void {
  recordedElsewhereListeners.add(listener);
  return () => recordedElsewhereListeners.delete(listener);
}

function publishRecordedElsewhere(change: RecordedElsewhereChange): void {
  for (const listener of recordedElsewhereListeners) listener(change);
}

// The newest read of `ref` that this page asked for.
export function latestReadSequence(ref: string): number {
  return threadReadSequences.get(ref) ?? 0;
}

// The tabs share the outbox but not their connections: one whose own connection
// is behind still has to show what this tab's history already names.
function announceRecorded(runtime: MutationRuntime, removed: readonly MutationRecord[]): void {
  const idsByRef = new Map<string, string[]>();
  for (const record of removed) {
    if (!PENDING_TURN_METHODS.includes(record.method)) continue;
    idsByRef.set(record.targetRef, [...(idsByRef.get(record.targetRef) ?? []), effectiveWireId(record)]);
  }
  for (const [ref, ids] of idsByRef) runtime.outbox.announceCrossTabWork(ref, ids);
}

function isCurrentMutationRuntime(runtime: MutationRuntime | null): runtime is MutationRuntime {
  return runtime?.active === true && mutationRuntime === runtime;
}

function notifyMutationPersistence(targetRefs: Iterable<string>, committed?: MutationCommit): void {
  const refs = [...new Set(targetRefs)];
  for (const listener of mutationPersistenceListeners) {
    try {
      listener(refs, committed);
    } catch (error) {
      // A projection listener cannot change the result of a durable write.
      console.error("Mutation persistence listener failed", error);
    }
  }
}

// A clear response describes the replacement session as it stood when the clear
// ran. A held model that already left the instance the clear closed is at least
// that new: it is the replacement as a later read or frame left it, or a session
// that followed it. An unconfirmed cached shell counts only when it names the
// replacement, since it can also be older than the closed instance.
function heldPastClear(held: ThreadModel | undefined, closedInstanceId: unknown, cleared: ThreadModel): boolean {
  const heldInstanceId = threadInstanceID(held);
  if (heldInstanceId === undefined || heldInstanceId === closedInstanceId) return false;
  return heldInstanceId === threadInstanceID(cleared) || displayConfirmedLive(held);
}

async function applyClearResponse(
  targetRef: string,
  response: ThreadClearResponse,
  record: MutationOutboxRecord,
): Promise<void> {
  invalidateGoalResponseFallback(targetRef);
  const model = hydrateThread({ thread: response.thread }, targetRef, Date.now());
  const closedInstanceId = record.payload.expectedInstanceId;
  const pastClear = (held: ThreadModel | undefined) => heldPastClear(held, closedInstanceId, model);
  if (pastClear(trackedThreadModel(targetRef))) {
    // Rows canceled in the session already on screen keep their Retry.
    if (typeof closedInstanceId === "string") discardSupersededInstanceCanceled(targetRef, closedInstanceId);
  } else {
    // The cleared model must never publish while the ref's canceled rows are
    // still durable: a Retry pressed against the published state, or a
    // discovery scan, would otherwise face a thread that claims to be cleared
    // but still holds live canceled rows in storage. The discard stays
    // best-effort - a failed write keeps the rows and publishes anyway - and
    // retryBlockedMutation's press-time refusal is what closes that residue.
    await discardCanceledMutations(targetRef);
  }
  // Before anything behind the Clear can go out. A write that fails leaves the
  // Clear unsettled, and its replayed answer comes back here.
  await requireMutationRuntime().storage.moveMessagesBehindClear(response.receipt.clientMutationId, {
    threadId: model.threadId,
    instanceId: model.instanceId,
  });
  forgetConsumedQueueRows(targetRef);
  // Judged after the awaits: a read can publish the replacement during them.
  const stateBefore = threadsStore.getState();
  const keepThread = pastClear(stateBefore.threads.get(targetRef));
  const keepWatched = pastClear(stateBefore.watchedThreads.get(targetRef));
  const keepTracked = pastClear(trackedThreadModel(targetRef));
  // The session-content clear's cache hook: the cleared model is a bare
  // hydrate with no history, so it would never match the write gates;
  // deleting the record in the same step is what keeps a cleared session's
  // next reload from painting pre-clear content from the shell.
  if (!keepTracked) deleteCachedRefs([targetRef]);
  // A read in flight over a replaced model may predate the clear, so it must
  // not publish. It may equally carry rows this response lacks, so a fresh read
  // takes its place below.
  const pendingThread = keepThread ? undefined : pendingThreadHydrations.get(targetRef);
  if (pendingThread) retirePendingHydration(targetRef, pendingThread, pendingThreadHydrations);
  const pendingWatched = keepWatched ? undefined : pendingWatchedHydrations.get(targetRef);
  if (pendingWatched) retirePendingHydration(targetRef, pendingWatched, pendingWatchedHydrations);
  const replaceThread = stateBefore.threads.has(targetRef) && !keepThread;
  // One setState for both maps (putThreadModels), so a synchronous subscriber
  // never sees threads cleared while watchedThreads still holds the old turns;
  // both routing indexes are maintained in the same step.
  putThreadModels(
    targetRef,
    replaceThread ? model : undefined,
    stateBefore.watchedThreads.has(targetRef) && !keepWatched ? model : undefined,
  );
  // A kept model's own read or frames already decided the ref's authority.
  if (!keepTracked) {
    threadsStore.setState((state) => {
      // This authoritative replacement retired the shell's pending read, so
      // publishThreadHydration will never clear its verification metadata.
      const cacheLifetimes = releaseCacheShell(state.cacheLifetimes, targetRef);
      const mutationAuthorityRefs = new Set(state.mutationAuthorityRefs);
      if (response.thread.evener.mutationStateAuthoritative === true) mutationAuthorityRefs.add(targetRef);
      else mutationAuthorityRefs.delete(targetRef);
      const mutationSnapshotRefs = new Set(state.mutationSnapshotRefs);
      if (response.thread.evener.mutationStateAuthoritative === true) mutationSnapshotRefs.add(targetRef);
      else mutationSnapshotRefs.delete(targetRef);
      return {
        cacheLifetimes,
        mutationAuthorityRefs,
        mutationSnapshotRefs,
        hydrations: replaceThread
          ? new Map(state.hydrations).set(targetRef, (state.hydrations.get(targetRef) ?? 0) + 1)
          : state.hydrations,
      };
    });
  }
  // Reconnect owns a client that is not ready.
  const client = getWiredClient();
  if (client?.state !== "ready") return;
  if (pendingThread) void retryTrackedHydration(client, getReadyEpoch(), targetRef).catch(() => {});
  if (pendingWatched) void retryWatchedHydration(client, getReadyEpoch(), targetRef).catch(() => {});
}

function dispatchGenerationReady(): boolean {
  return getWiredClient() === dispatchReadyClient && getReadyEpoch() === dispatchReadyEpoch;
}

// A pane can drain its own durable queue while unrelated sessions recover.
// Reconnect clears authority. A queue change invalidates the display snapshot,
// but does not undo the pane's reconciliation with this connection.
function foregroundDispatchReady(ref: string): boolean {
  return (
    foregroundHolds(ref) > 0 && dispatchReplayGateOpen(ref) && threadsStore.getState().mutationAuthorityRefs.has(ref)
  );
}

// currentDispatchClient is the dispatch admission: the wired client and its
// epoch must still be current, and the named ref must pass its fences. The
// `requireArmed` clause is the dispatcher's own precondition - a ref is
// dispatched only while it is in dispatchableMutationRefs, the set of refs with
// durable work waiting. enqueueMutationIntent's fallback asks the SAME question
// with requireArmed false: it has no durable row of its own, so it cannot be in
// that set for its own sake, and the clause's absence only means "the client is
// current and the ref is not fenced" - the admission the fallback needs. The
// refs that DO hold durable work are covered separately, by the fallback's own
// ordering guard: undeliveredMutationIds (the committed rows this tab has not
// proven delivered) plus inflightDurableEnqueues (a durable enqueue for the ref
// still in flight).
function currentDispatchClient(
  targetRef?: string,
  method?: string,
  requireArmed = true,
  options?: { storageBlockedAdmissible?: boolean },
): AppwireClientLike | null {
  // The dispatch-ready generation is the reconciled one, and reconciliation
  // needs durable storage. With no runtime there is nothing to reconcile, so the
  // wired ready client IS the dispatch generation: a send must still reach the
  // daemon when the tab has no IndexedDB at all (#4194).
  if (
    getMutationRuntime() !== null &&
    !dispatchGenerationReady() &&
    !(requireArmed && targetRef && foregroundDispatchReady(targetRef))
  )
    return null;
  if (targetRef && requireArmed && !dispatchableMutationRefs.has(targetRef)) return null;
  const state = threadsStore.getState();
  // A storage-blocked ref (its reconcile failed only because storage would not
  // answer) is fenced here like any reconcile failure: the durable dispatcher
  // waits for discovery's retry to reconcile before it can order anything.
  // The send fallback is the one caller that may admit it
  // ({ storageBlockedAdmissible }): a storage wedge must not strand a send,
  // and the fallback's own in-memory ordering guards carry the ordering
  // responsibility instead. Admitting the ref also waives the reconcile still
  // pending for it - that read sits on the same wedge, so waiting for it
  // cannot produce ordering facts anyway.
  const storageBlocked = targetRef !== undefined && state.mutationReconciliationStorageBlocked.has(targetRef);
  const storageBlockedWaived = storageBlocked && options?.storageBlockedAdmissible === true;
  if (
    targetRef &&
    (((storageBlocked || pendingMutationReconciliations.has(targetRef)) && !storageBlockedWaived) ||
      // A Force stop this page started is its own fence for its whole drain
      // window: the hub holds Stopping > 0 and refuses EVERY method there,
      // turn/start included (cmd/evener-hub's sessionActionRecoveryError). Read
      // independently of restartBlockingObligations, which a stale thread
      // refresh can clear while the RPC is still in flight.
      state.stoppingRefs.has(targetRef) ||
      // A reconnect read may allow folding, but explicit resume still owns
      // the destination identity and its outbox reconciliation until it ends.
      inFlightResumes.has(targetRef) ||
      Array.from(inFlightResumes.values()).some((drive) => drive.targetRef === targetRef) ||
      // A graceful shutdown's own cancellation write is in flight: the write is
      // an await and is not itself a fence, so a dispatch already scheduled for
      // the ref could be admitted in that window and put the row the Stop is
      // cancelling on the wire (#4552). Read only for the dispatcher's armed
      // lookup (requireArmed): the Send faces and the storage-failure direct
      // fallback must stay exactly as they were (Jesse's ruling), so a Send
      // during the window is still admitted.
      (requireArmed && shutdownDispatchGates.has(targetRef)) ||
      // A merely-resumable session's send must dispatch: the hub folds its
      // resume into turn/start, so the obligation does not park the mutation.
      // Only turn/start is carved out of the hub's recovery admission, though,
      // so the exemption holds only for that method: the dispatcher names the
      // record it is about to send (dispatcher.ts's method-aware lookup), and a
      // queued turn/queue/turn/steer/turn/interrupt parks instead of meeting a
      // refusal. The ref-less and pre-record calls pass no method, where the
      // exemption is the readiness answer they always were. Every other
      // obligation (Stop drain, restartRequired) still blocks it.
      //
      // This gate reads resumeOnlyDispatchable, NOT resumeOnlyModel:
      // dispatch asks "is this exact head record admissible?". At the
      // head-of-loop lookup the named record may itself be the turn/start with
      // nothing ahead of it, while resumeOnlyModel's hasQueuedNonSend
      // clause answers the ADMISSION question ("may a NEW send be minted behind
      // this queue?"), where a queued non-send row is genuinely ahead of the
      // candidate. Used here that clause refused the head turn/start before the
      // method-aware recheck could name it, so a ref holding [turn/start,
      // turn/queue] could neither resume nor drain its outbox. The method check
      // below still parks the tail non-send row.
      (state.restartBlockingObligations.has(targetRef) &&
        !(resumeOnlyDispatchable(targetRef) && (method === undefined || method === "turn/start"))) ||
      state.mutationReconciliationFailures.has(targetRef))
  )
    return null;
  if (targetRef && state.threads.get(targetRef)?.status.type === "restartRequired") return null;
  return getWiredClient()?.state === "ready" ? getWiredClient() : null;
}

function dropUnpinnedModel(ref: string): void {
  if (canonicalThreadOwnerActive(ref) || hasFinalReleaseOwner(ref)) return;
  cacheLifetimeHeld.delete(ref);
  forgetConsumedQueueRows(ref);
  // Nothing owns this ref any more, so no scheduled retry may outlive it.
  retireOwnedHydration("thread", ref);
  // A read still on the wire when the pin left belongs to the lifetime this
  // drain just ended: retire its pending entry and its inflight bookkeeping
  // the way releaseThread does, so a late resolution finds the publication
  // fence closed — and a pane reopening here starts its own fresh
  // hydration instead of adopting a promise whose rejection can no longer
  // schedule a retry.
  pendingThreadHydrations.delete(ref);
  inflightHydrates.delete(ref);
  // The settlement registration the claim entered for that read retires
  // with the same lifetime, the way releaseThread's no-owner cleanup retires
  // it beside the pending and inflight entries it ends: its read can no
  // longer publish, so a reacquired background lease must issue a fresh read
  // instead of awaiting it, and a parked opening waiter re-runs its verdict
  // instead of riding the backstop for a settlement that never comes.
  retireTrackedHydrationRegistration(ref);
  // The model is leaving `threads` here, so its index membership leaves with
  // it (see putThreadModel/removeThreadModel — the membership paths).
  const dropped = threadsStore.getState().threads.get(ref);
  if (dropped) removeThreadModelIndex(threadsIndex, dropped);
  // The clear's suppression and its lease end with this same final release
  // (removeThreadModel's own rule): premature suppression decays here too,
  // so a ref the pinned drain retires never stays suppressed with no model.
  threadsStore.setState((state) => {
    if (
      !state.threads.has(ref) &&
      !state.frameTimes.has(ref) &&
      !state.hydrations.has(ref) &&
      !state.cacheLifetimes.has(ref)
    )
      return state;
    const threads = shardedMap(state.threads).without(ref);
    const frameTimes = new Map(state.frameTimes);
    frameTimes.delete(ref);
    const hydrations = new Map(state.hydrations);
    hydrations.delete(ref);
    const cacheLifetimes = releaseCacheLifetime(state.cacheLifetimes, ref);
    return { threads, frameTimes, hydrations, cacheLifetimes };
  });
  residencyIfCreated?.removed(ref);
  // With the last durable claim gone, the repair flag follows unless a
  // watcher still holds the ref.
  clearThreadRepairingIfUnowned(ref);
}

async function refreshMutationPins(runtime: MutationRuntime, targetRefs: Iterable<string>): Promise<void> {
  if (!isCurrentMutationRuntime(runtime)) return;
  // Every dispatch tail - including the discovery-driven ones - re-reads the
  // ref's shared storage, so a refusal whose row another tab settled (this
  // tab's dispatcher never sees that settle) prunes here.
  void pruneSettledTransientRefusals(runtime, targetRefs);
  for (const targetRef of targetRefs) {
    if (!isCurrentMutationRuntime(runtime)) return;
    const generation = mutationStateGenerations.get(targetRef) ?? 0;
    // A failed read proves nothing, so it changes nothing: guessing "nothing is
    // undelivered" here is what let a later storage-timeout send dispatch ahead
    // of a committed row whose delivery no one had proven. The rejection still
    // propagates, so a caller that relied on it (the hydration reconciliation
    // aborts on it) keeps that flow.
    const [outbox, optimistic] = await Promise.all([
      runtime.storage.listOutbox(targetRef),
      runtime.storage.listOptimistic(targetRef),
    ]);
    if (!isCurrentMutationRuntime(runtime)) return;
    // A durable commit for this ref since the read began means this snapshot
    // predates it: discard rather than replace the commit's own ids.
    if ((mutationStateGenerations.get(targetRef) ?? 0) !== generation) continue;
    // A successful read is the authoritative snapshot: the ref's ids are
    // exactly the rows with live work this read observed. A superseded row is
    // terminal dead work - its send lives in the fresh row a mint queued,
    // which the snapshot registers on its own - so it must not keep the
    // fallback refused the way a canceled row never does either.
    replaceUndeliveredMutations(
      targetRef,
      outbox
        .filter((record) => record.state !== "canceled" && record.state !== "superseded")
        .map((record) => record.clientMutationId),
    );
    if (outbox.length > 0) {
      pinMutationRef(targetRef);
      continue;
    }
    if (optimistic.length > 0) {
      pinMutationRef(targetRef);
      // An optimistic row is accepted (settled), never undelivered work - the
      // empty outbox above already says so in the ids.
      dispatchableMutationRefs.delete(targetRef);
      continue;
    }
    unpinMutationRef(targetRef);
    dispatchableMutationRefs.delete(targetRef);
    dropUnpinnedModel(targetRef);
  }
}

// The pin half of refreshMutationPins alone, for the supersede-discard
// listener below: its trigger — rows just left the store through a
// fire-and-forget cleanup — has authority over whether the ref still needs
// its model pinned, and NONE over whether the ref is dispatchable. An
// enqueue mid-chain (a parked save replaying against a deadline, exactly the
// note editor's gated-save staging) re-arms the ref BEFORE its durable write
// commits, so a full refresh here can read the stores empty and de-arm a
// dispatch the enqueue chain already scheduled — the pinned-save tests pin
// that ordering. A pin left armed with no rows costs one no-op dispatch
// turn on the next discovery; a dispatch killed here costs the user's save.
async function refreshMutationPinAfterRemoval(runtime: MutationRuntime, targetRef: string): Promise<void> {
  if (!isCurrentMutationRuntime(runtime)) return;
  const generation = mutationStateGenerations.get(targetRef) ?? 0;
  // As in refreshMutationPins: a failed read proves nothing and changes
  // nothing, so nothing here catches it.
  const [outbox, optimistic] = await Promise.all([
    runtime.storage.listOutbox(targetRef),
    runtime.storage.listOptimistic(targetRef),
  ]);
  if (!isCurrentMutationRuntime(runtime)) return;
  // As in refreshMutationPins: a commit since the read began outranks it.
  if ((mutationStateGenerations.get(targetRef) ?? 0) !== generation) return;
  // As above, a superseded row is terminal dead work: only live rows count.
  replaceUndeliveredMutations(
    targetRef,
    outbox
      .filter((record) => record.state !== "canceled" && record.state !== "superseded")
      .map((record) => record.clientMutationId),
  );
  if (outbox.length > 0 || optimistic.length > 0) {
    pinMutationRef(targetRef);
    return;
  }
  unpinMutationRef(targetRef);
  dropUnpinnedModel(targetRef);
}

function scheduleMutationDispatch(runtime: MutationRuntime, targetRefs: Iterable<string>): void {
  if (!isCurrentMutationRuntime(runtime)) return;
  const refs = [...new Set(targetRefs)].filter((targetRef) => dispatchableMutationRefs.has(targetRef));
  if (refs.length === 0) return;
  void runtime.dispatcher
    .dispatchTargets(refs)
    .then(() => refreshMutationPins(runtime, refs))
    .catch(() => {
      // Durable records remain discoverable by the next ready/lifecycle scan.
    });
}

// The outbox's connection-wide discovery wake waits for all ready reads.
function wakeForegroundDuringRecovery(ref: string): void {
  if (dispatchGenerationReady() || !foregroundDispatchReady(ref)) return;
  const runtime = getMutationRuntime();
  if (runtime) scheduleMutationDispatch(runtime, [ref]);
}

// The dispatch gate a durable projection read opens. A resume-only ref's head
// send parks while its ref's outbox read is in flight (the pending-turns
// projection fails readiness closed through that window, and the predicate
// reads it), so the read resolving is what unparks it. Nothing else re-attempts
// that dispatch, so the projection hands the refs that (re)gained readiness
// here - the same explicit send-aside publishAndReconcileThreadHydration makes
// when its reconciliation opens the gate. A ref with no dispatchable mutation
// is a no-op.
export function notifyReadyForMutationDispatch(refs: Iterable<string>): void {
  const runtime = getMutationRuntime();
  if (!runtime) return;
  scheduleMutationDispatch(runtime, refs);
}

// True while the ref's paced-retry timer is live. That timer owns the
// re-drive of the ref's refused row, so a projection refresh completing in
// its window must not hand readiness to the dispatcher: the refusal's own
// notification can trigger exactly that refresh (a reopened row's rollback
// changed the projected shape), and the hand-off would redeliver the refused
// row immediately instead of waiting its pace step. The handle is consumed
// at the timer's fire (markTransientMutationRefusal), so the suppression
// always has a live re-drive behind it and ends when the timer does - the
// fired timer itself schedules the dispatch the hand-off would have.
export function transientRefusalRetryPending(targetRef: string): boolean {
  return transientRefusalCancels.has(targetRef);
}

// When the unanswered requests of a session no daemon runs may go out again,
// per ref. Each may start a daemon, so while they stay unanswered the pauses
// between them double up to a minute, the pace of an idle recovery scan.
const daemonlessResends = new Map<string, { pauseMs: number; dueAt: number }>();

function handleDiscoveredMutations(
  runtime: MutationRuntime,
  targetRefs: string[],
  reason: MutationDiscoveryReason,
  idleKeys?: ReadonlyMap<string, string>,
): void {
  if (!isCurrentMutationRuntime(runtime)) return;
  const state = threadsStore.getState();
  // The fast scan still sees new work from a tab whose broadcast was lost.
  // Use the durable key here: reconciling an identical accepted copy can
  // advance the read generation without changing the work waiting in storage.
  if (reason === "interval") {
    const previous = runtime.idleRecovery;
    runtime.idleRecovery = new Map();
    const now = performance.now();
    targetRefs = targetRefs.filter((ref) => {
      const key = idleKeys?.get(ref);
      if (key === undefined) return true;
      const last = previous.get(ref);
      if (pendingThreadHydrations.has(ref) || pendingMutationReconciliations.has(ref)) {
        // A read spanning a tick still covers its original key, not later work.
        if (last) runtime.idleRecovery.set(ref, last);
        return last?.key !== key;
      }
      if (
        last?.key === key &&
        now < last.retryAt &&
        state.threads.has(ref) &&
        state.pendingProjectionLoadedRefs.has(ref)
      ) {
        runtime.idleRecovery.set(ref, last);
        return false;
      }
      // Only a read sends an unanswered request again, so one that waits out
      // its pause is read when that ends. A resend re-queues under a new row,
      // so a pause it starts always comes with a new key.
      const dueAt = daemonlessResends.get(ref)?.dueAt ?? 0;
      runtime.idleRecovery.set(ref, { key, retryAt: dueAt > now ? dueAt : now + 60_000 });
      return true;
    });
  } else {
    for (const ref of targetRefs) runtime.idleRecovery.delete(ref);
  }
  // Storage-blocked refs ride the same retry: the wedge that failed their
  // reconcile lifts with storage itself, and this pass is what re-reads the
  // outbox and re-arms the ref once it does.
  const refs = [
    ...new Set([...targetRefs, ...state.mutationReconciliationFailures, ...state.mutationReconciliationStorageBlocked]),
  ];
  // An empty discovery requests a global projection; a fully deferred one does not.
  if (idleKeys && refs.length === 0) return;
  for (const targetRef of refs) pinMutationRef(targetRef);
  notifyMutationPersistence(refs);
  scheduleMutationDispatch(runtime, refs);

  const client = currentDispatchClient();
  if (!client) return;
  const epoch = dispatchReadyEpoch;
  for (const targetRef of refs) {
    if (pendingMutationReconciliations.has(targetRef)) continue;
    const refState = threadsStore.getState();
    if (
      dispatchableMutationRefs.has(targetRef) &&
      !refState.mutationReconciliationFailures.has(targetRef) &&
      // A storage-blocked ref must fall through to handleReady's reconcile
      // retry, not take the authority refresh: that refresh's outbox read
      // would wedge on the same storage, and only a successful reconcile
      // clears the storage-blocked fence.
      !refState.mutationReconciliationStorageBlocked.has(targetRef)
    ) {
      // This ref owes no read, so no resync retries its failed replay.
      retryFailedAcceptedCopyReplay(runtime, targetRef, refState.mutationAuthorityRefs.has(targetRef));
      // Another tab can block a shared record after this tab's snapshot.
      // Cached authority cannot settle that newly uncertain send.
      void refreshUncertainMutationAuthority(runtime, client, epoch, targetRef).catch(() => {
        // The next discovery pass retries after storage or transport recovers.
        runtime.idleRecovery.delete(targetRef);
      });
      continue;
    }
    const pending = pendingThreadHydrations.get(targetRef);
    if (pending?.client === client && pending.epoch === epoch) continue;
    // The ref stays discoverable while an accepted display copy waits. Only
    // the periodic interval is a recovery scan for a healthy ref: every other
    // reason is a real durable event or lifecycle transition, whose read is
    // exactly the one a just-committed reply or a newly visible session
    // depends on, so those keep reading. For an interval pass, a last
    // authoritative read that already covers the ref's current mutation
    // generation and owes no reconciliation leaves only live work or a real
    // invalidation with something to recover.
    if (
      reason === "interval" &&
      refState.threads.has(targetRef) &&
      refState.mutationAuthorityRefs.has(targetRef) &&
      !refState.mutationReconciliationFailures.has(targetRef) &&
      !refState.mutationReconciliationStorageBlocked.has(targetRef) &&
      discoveryReadIsCurrent(targetRef)
    ) {
      retryFailedAcceptedCopyReplay(runtime, targetRef, true);
      void hydrateDiscoveryRefForWork(runtime, client, epoch, targetRef, mutationStateGenerations.get(targetRef) ?? 0);
      continue;
    }
    void handleReady(client, epoch, targetRef, { paced: true });
  }
}

// The only reasons discovery still reads a ref whose last authoritative
// snapshot is current: live outbox work this pass has not seen (another tab's
// enqueue, or a send this tab has not dispatched yet), or a durable change
// that advanced the generation while the storage read was in flight. A
// canceled or superseded row is dead work. A failed read proves nothing, so
// it hydrates rather than leaving the ref unreconciled.
async function hydrateDiscoveryRefForWork(
  runtime: MutationRuntime,
  client: AppwireClientLike,
  epoch: number,
  targetRef: string,
  generation: number,
): Promise<void> {
  const hasWork = await runtime.storage
    .listOutbox(targetRef)
    .then((records) => records.some((record) => record.state !== "canceled" && record.state !== "superseded"))
    .catch(() => true);
  if (!hasWork && (mutationStateGenerations.get(targetRef) ?? 0) === generation) return;
  if (
    !isCurrentMutationRuntime(runtime) ||
    getWiredClient() !== client ||
    getReadyEpoch() !== epoch ||
    client.state !== "ready"
  )
    return;
  const pending = pendingThreadHydrations.get(targetRef);
  if (pending?.client === client && pending.epoch === epoch) return;
  void handleReady(client, epoch, targetRef, { paced: true });
}

async function refreshUncertainMutationAuthority(
  runtime: MutationRuntime,
  client: AppwireClientLike,
  epoch: number,
  targetRef: string,
): Promise<void> {
  const records = await runtime.storage.listOutbox(targetRef);
  // A Stop that holds nothing asks for no read while no daemon runs its
  // session: the hub tells a subscriber when one serves it again, and that read
  // delivers it.
  const model = threadsStore.getState().threads.get(targetRef);
  const stopsRest =
    model !== undefined &&
    runsWithoutDaemon(model.status, model.servingFacts) &&
    unansweredStopsHoldingUnsent(records).length === 0;
  if (
    !records.some((record) => record.state === "blockedUnknown" && !(stopsRest && record.method === "turn/interrupt"))
  )
    return;
  if (!isCurrentMutationRuntime(runtime) || currentDispatchClient() !== client || dispatchReadyEpoch !== epoch) return;
  if (pendingMutationReconciliations.has(targetRef) || pendingThreadHydrations.has(targetRef)) return;
  await handleReady(client, epoch, targetRef);
}

function getMutationRuntime(): MutationRuntime | null {
  if (mutationRuntime) return mutationRuntime;
  if (!globalThis.indexedDB) return null;

  let runtime: MutationRuntime | null = null;
  const storage =
    mutationStorageForTests ??
    new MutationOutboxIndexedDB({
      onWriteStalled: (waiting) => {
        if (isCurrentMutationRuntime(runtime)) threadsStore.setState({ mutationWriteStalled: waiting });
      },
    });
  // A proven delivery is what resolves a committed row's id: the two settle
  // writes are the only place this tab learns that a committed row reached the
  // daemon. `settleReceipt` is the dispatcher's receipt commit and
  // `settleApplied` the live-submission reconciliation. This is what clears a
  // settled row: no read has to succeed for the guard to stand down. The
  // invalidation is unconditional and comes with the settled record's own ref,
  // so a settle for a row this tab never registered still invalidates that
  // ref's in-flight reads (see noteMutationStateChange).
  const settleReceipt = storage.settleReceipt.bind(storage);
  storage.settleReceipt = async (clientMutationId, projectionState, queueEntryIds) => {
    const settled = await settleReceipt(clientMutationId, projectionState, queueEntryIds);
    if (settled) noteHandledMutation(clientMutationId);
    return settled;
  };
  const settleApplied = storage.settleApplied.bind(storage);
  storage.settleApplied = async (clientMutationId, options) => {
    const settled = await settleApplied(clientMutationId, options);
    if (settled) noteHandledMutation(clientMutationId);
    return settled;
  };
  // The settlement's wire sweep retires the wire's sibling rows from storage;
  // their in-memory registrations resolve through this listener, fired inside
  // the settlement itself - synchronously, like the resend wrapper's
  // retiredIds clearing - so a persistence read that fails next (a storage
  // hiccup) cannot leave the fallback guard armed on rows that no longer
  // exist. Clearing is idempotent and only ever names retired keys, so
  // concurrent settlements are safe to interleave.
  storage.setRetiredIdsListener?.((retiredIds) => {
    for (const retired of retiredIds) noteHandledMutation(retired);
  });
  storage.setSettledListener((targetRef) => noteMutationStateChange(targetRef));
  // §6's note-row supersede discard commits fire-and-forget AFTER the settle
  // that spawned it has already notified — the dispatcher's post-settlement
  // refresh may have completed before the cleanup's write does, and a
  // fire-and-forget write no other path observes leaves the removal invisible
  // to this runtime's projections and pins (the store's supersede-discard
  // test pins the notification; the pin refresh lets a releaseThread drop a
  // model whose row just left). Zero-deletion cleanups included: another tab
  // may have removed the rows, and zero is what leaves this tab's cached
  // projection and pin stale.
  storage.setSupersededDiscardListener((targetRef) => {
    if (!isCurrentMutationRuntime(runtime)) return;
    notifyMutationPersistence([targetRef]);
    void refreshMutationPinAfterRemoval(runtime, targetRef).catch(() => {});
  });
  // One client lookup for both halves of the mutation runtime: the dispatcher
  // asks it per target ref (with the record's method, for the resume-only
  // carve-out), and the outbox asks it ref-less for "is any client ready right
  // now". Wiring them from one function is what keeps the dispatcher's
  // readiness and the outbox's from drifting apart; the method is optional so
  // the same function satisfies the outbox's ref-only lookup too.
  const getClient = (targetRef?: string, method?: string): AppwireClientLike | null =>
    isCurrentMutationRuntime(runtime) ? currentDispatchClient(targetRef, method) : null;
  const dispatcher = new MutationDispatcher(storage, {
    getClient,
    hydratePayload: hydrateMutationPayload,
    getReplayClient: (targetRef, method) =>
      isCurrentMutationRuntime(runtime) ? currentDispatchClient(targetRef, method, false) : null,
    onStorageChange: (targetRefs, cause) => {
      // The dispatcher's own state changes - a settle, a recovery transfer, a
      // blocked reclassification - invalidate in-flight reads for every ref it
      // names, on the rule noteMutationStateChange states.
      for (const targetRef of targetRefs) noteMutationStateChange(targetRef);
      if (isCurrentMutationRuntime(runtime)) {
        // #4342 (round-11 review): the transient refusal's rollback
        // reverted only attempt evidence - fields no queue projection
        // carries - so the browser's projection refresh would read an
        // identical queue, and its newly-loaded hand-off would immediately
        // redispatch the refused row (observed 222 requests in ~350ms for
        // a clean rollback, 169 in ~370ms with residual evidence). Skip the
        // refresh for the unchanged shape; the fence-held cancellation
        // still refreshes, every non-refusal notification refreshes as
        // before, and native's own consumer ignores the cause and re-reads
        // regardless.
        if (cause?.kind !== "transientRefusal" || !cause.projectedShapeUnchanged) {
          notifyMutationPersistence(targetRefs);
        }
        void pruneSettledTransientRefusals(runtime, targetRefs);
        void retireDeliveredPromoteRecoveriesForRefs(runtime, targetRefs);
      }
    },
    onBlockedMutation: (targetRef, client) => {
      if (
        !isCurrentMutationRuntime(runtime) ||
        (currentDispatchClient() ?? currentDispatchClient(targetRef)) !== client
      )
        return;
      threadsStore.setState((state) => {
        const mutationAuthorityRefs = new Set(state.mutationAuthorityRefs);
        mutationAuthorityRefs.delete(targetRef);
        const mutationSnapshotRefs = new Set(state.mutationSnapshotRefs);
        mutationSnapshotRefs.delete(targetRef);
        // The durable blocking write may have failed, leaving a submitting
        // record. New enqueues must wait for successful reconciliation too.
        return {
          mutationAuthorityRefs,
          mutationSnapshotRefs,
          mutationReconciliationFailures: new Set(state.mutationReconciliationFailures).add(targetRef),
        };
      });
      // Let the periodic discovery pass refresh and reconcile. An immediate
      // read can prove absence while journal writes still fail, creating a
      // read/retry loop without giving persistence time to recover.
      dispatchableMutationRefs.delete(targetRef);
    },
    onTransientRefusal: (record) => {
      if (!isCurrentMutationRuntime(runtime)) return;
      markTransientMutationRefusal(runtime, record);
    },
    onRefused: (record) => {
      if (isCurrentMutationRuntime(runtime)) publishUnsentMessage({ clientMutationId: effectiveWireId(record) });
    },
    onClearResponse: applyClearResponse,
    onHumanNoteReconciled: (record) => {
      if (!isCurrentMutationRuntime(runtime)) return;
      const model = trackedThreadModel(record.targetRef);
      if (model) acknowledgeHumanNote(record, model.humanNote);
    },
    prepareHumanNoteResponse: (record) => {
      const ref = record.targetRef;
      const generation = notesUpdateGenerations.get(ref);
      notesLatestIntentSequences.set(ref, Math.max(notesLatestIntentSequences.get(ref) ?? 0, record.intentSequence));
      return (response) => {
        if (!isCurrentMutationRuntime(runtime)) return;
        const current =
          notesUpdateGenerations.get(ref) === generation &&
          notesLatestIntentSequences.get(ref) === record.intentSequence;
        if (current) {
          threadsStore.setState((state) => ({
            threads: replaceThread(state.threads, ref, (model) => ({ ...model, humanNote: response.note })),
            watchedThreads: replaceThread(state.watchedThreads, ref, (model) => ({
              ...model,
              humanNote: response.note,
            })),
          }));
        }
        acknowledgeHumanNote(record, current ? response.note : (trackedThreadModel(ref)?.humanNote ?? response.note));
      };
    },
  });
  const outbox = new MutationOutbox(storage, {
    getClient,
    onDiscover: (targetRefs, reason, idleKeys) => {
      if (runtime) handleDiscoveredMutations(runtime, targetRefs, reason, idleKeys);
    },
    onRecordedElsewhere: (ref, clientMutationIds) => {
      if (isCurrentMutationRuntime(runtime)) publishRecordedElsewhere({ kind: "recorded", ref, clientMutationIds });
    },
    // The browser's own discovery capabilities, named here rather than reached
    // for inside the shared class: sibling tabs over BroadcastChannel, the
    // window's online/focus, the document's visibility, and a timer. A host
    // without them passes nothing and the class does nothing with them.
    createBroadcastChannel: createMutationBroadcastChannelForTests ?? browserBroadcastChannelFactory(),
    lifecycleWindow: typeof window === "undefined" ? undefined : window,
    lifecycleDocument: typeof document === "undefined" ? undefined : document,
    setInterval: (callback, milliseconds) => globalThis.setInterval(callback, milliseconds),
    clearInterval: (intervalId) => globalThis.clearInterval(intervalId),
  });
  const initializedRuntime: MutationRuntime = {
    storage,
    dispatcher,
    outbox,
    idleRecovery: new Map(),
    start: Promise.resolve(),
    active: true,
  };
  runtime = initializedRuntime;
  mutationRuntime = initializedRuntime;
  initializedRuntime.start = outbox.start();
  return initializedRuntime;
}

// The refusal for a mutation that needed local persistence this tab does not
// have. Shared by requireMutationRuntime and the send funnel's no-IndexedDB
// branch so the two text cannot drift.
const INDEXEDDB_UNAVAILABLE = "threads store: IndexedDB is unavailable; mutation was not sent";

function requireMutationRuntime(): MutationRuntime {
  const runtime = getMutationRuntime();
  if (!runtime) throw new Error(INDEXEDDB_UNAVAILABLE);
  return runtime;
}

export interface MutationPersistenceSnapshot {
  outbox: MutationOutboxRecord[];
  optimistic: MutationOptimisticRecord[];
  recovery: MutationRecoveryRecord[];
}

export function subscribeMutationPersistence(listener: MutationPersistenceListener): () => void {
  mutationPersistenceListeners.add(listener);
  return () => mutationPersistenceListeners.delete(listener);
}

export async function readMutationPersistence(targetRef?: string): Promise<MutationPersistenceSnapshot> {
  const runtime = getMutationRuntime();
  if (!runtime) return { outbox: [], optimistic: [], recovery: [] };
  await runtime.start;
  const [outbox, displayed, optimistic, recovery, displayedRecovery] = await Promise.all([
    runtime.storage.listOutbox(targetRef),
    // A retargeted row's durable destination is the resumed ref while the
    // pane the user watches is the displayed one - the canceled strip
    // surfaces such rows under the displayed ref, so the persistence read
    // must load them too or the strip that names them never fills. Rows
    // the main read already returned (the destination ref's own rows)
    // win; the merge stays sorted by intentSequence like both reads.
    targetRef === undefined ? Promise.resolve([]) : runtime.storage.listOutboxDisplayedAt(targetRef),
    runtime.storage.listOptimistic(targetRef),
    runtime.storage.listRecovery(targetRef),
    // The recovery half of the displayed-ref merge: an edited retargeted
    // row's recovery is associated with the displayed session too, or the
    // tray the strip's own Edit opened loses the composition the moment
    // the displayed session reloads its durable projection.
    targetRef === undefined ? Promise.resolve([]) : runtime.storage.listRecoveryDisplayedAt(targetRef),
  ]);
  const seen = new Set(outbox.map((record) => record.clientMutationId));
  const merged = [...outbox];
  for (const record of displayed) {
    if (seen.has(record.clientMutationId)) continue;
    seen.add(record.clientMutationId);
    merged.push(record);
  }
  const seenRecovery = new Set(recovery.map((record) => record.clientMutationId));
  const mergedRecovery = [...recovery];
  for (const record of displayedRecovery) {
    if (seenRecovery.has(record.clientMutationId)) continue;
    seenRecovery.add(record.clientMutationId);
    mergedRecovery.push(record);
  }
  const bySequence = (left: { intentSequence: number }, right: { intentSequence: number }) =>
    left.intentSequence - right.intentSequence;
  merged.sort(bySequence);
  mergedRecovery.sort(bySequence);
  const inQueue = messagesInQueue(merged, mergedRecovery);
  const waiting = new Map(
    mergedRecovery
      .filter((record) => inQueue.has(record.clientMutationId))
      .map((record) => [record.clientMutationId, record]),
  );
  return {
    // A message that nobody may offer shows its words in the row of its cancel.
    outbox: merged.map((record) => {
      const message =
        record.method === "turn/cancelQueued" ? waiting.get(takenBackMessageId(effectiveWireId(record))) : undefined;
      return message
        ? { ...record, optimisticDisplay: { method: record.method, input: message.payload.input } }
        : record;
    }),
    optimistic,
    recovery: mergedRecovery.filter((record) => !waiting.has(record.clientMutationId)),
  };
}

// Waits until a queue cancel that asked for its message back is answered, held
// by a Stop, or ended with its conversation. A message that may have run stays a
// row for the person to look at.
function takenBackMessage(ref: string, messageId: string): Promise<MutationRecoveryRecord | undefined> {
  return new Promise((resolve) => {
    const look = async () => {
      const { outbox, recovery } = await readMutationPersistence(ref);
      const message = recovery.find((record) => record.clientMutationId === messageId);
      const asking = outbox.filter((record) => record.state !== "canceled");
      if (!message && messagesInQueue(asking, []).has(messageId)) return;
      unsubscribe();
      resolve(message && !mayHaveRunInQueue(message) ? message : undefined);
    };
    // A read that fails leaves the answer to the next change.
    const lookQuietly = () => void look().catch(() => {});
    const unsubscribe = subscribeMutationPersistence(lookQuietly);
    lookQuietly();
  });
}

const userIntentStopGenerations = new Map<string, number>();
// Stop generations come from one page-wide sequence, never a per-ref counter,
// and an entry once written persists for the page session - releaseThread
// deliberately does NOT prune. Deleting the only cancellation evidence let a
// fence miss a real Stop (baseline 0, Stop nonzero, release deletes, fence
// reads 0); tombstones with a clearing schedule need a fence-lifetime
// registry that does not exist, and one that never clears is this. Growth is
// bounded by the distinct refs a user actually Stops in the page's lifetime.
// Sequence values are forever-unique and start at 1, so an absent entry's
// `?? 0` stays below every real generation, an increased entry is exactly a
// landed Stop, and a Stop after a re-ensure never recycles an older value.
let userIntentStopSequence = 0;

function cancelPendingUserIntents(ref: string): void {
  // A user Stop reverses the Send intent the armed resume retry serves, so
  // the retry must die here too - at the one bump every Stop path (interrupt,
  // forceStop, shutdown) shares - or a fired drive would take a fresh stop
  // baseline, blind to this Stop, and restart the daemon the user just
  // stopped. An identity-changing resume armed its retry under the ORIGINAL
  // ref while carrying the resumed identity's fences, so a Stop naming the
  // resumed ref retires that retry too: the map is one entry per armed ref,
  // so the scan is exact and bounded by it.
  retireResumeRetry(ref);
  for (const [armedRef, entry] of resumeRetries) {
    if (entry.resumed?.ref === ref) retireResumeRetry(armedRef);
  }
  userIntentStopGenerations.set(ref, ++userIntentStopSequence);
}

// Marks/clears a Force stop this page started as in flight. A fresh Set each
// change (never mutating the initial state's Set) so a subscriber selects on
// the boolean and re-renders when the drain begins and ends.
function markStopping(ref: string, stopping: boolean): void {
  threadsStore.setState((state) => {
    if (state.stoppingRefs.has(ref) === stopping) return state;
    const stoppingRefs = new Set(state.stoppingRefs);
    if (stopping) stoppingRefs.add(ref);
    else stoppingRefs.delete(ref);
    return { stoppingRefs };
  });
  // A drain that just ended settles everything waiting on it. Reading the
  // store rather than `stopping` here is deliberate: a concurrent Stop for the
  // same ref can leave the flag set, and those waiters must keep waiting.
  if (!threadsStore.getState().stoppingRefs.has(ref)) settleDrainWaiters(ref);
}

// The refcounted group of Force stops this module has in flight for a ref.
// markStopping is a boolean Set with no ownership: two overlapping stops would
// clear the fence when the FIRST completed, while the second was still draining,
// and a stale thread/read refresh could then clear the restart obligation too -
// reopening mutation dispatch for the rest of the stop window. A bare count
// fixes that early clear but not the shared recovery obligation: each stop
// capturing the map's value and restoring it on its own abort can clobber a
// fence a sibling still owns, or write back a sibling's arming symbol. So the
// group records the pre-group obligation once, on the 0 -> 1 transition, and
// whether any member signalled a daemon, and settles both on the 1 -> 0
// transition.
interface StopGroup {
  count: number;
  // The obligation the ref held before the group's first stop armed its own
  // fence. endStop restores it only when no member of the group reached a
  // daemon.
  previousObligation: symbol | undefined;
  // The exact symbol this group armed on its 0 -> 1 transition. endStop
  // restores/deletes the ref's obligation only while the ref still holds THIS
  // symbol: a concurrent hydration can arm a fresh fence during an aborting
  // stop's cancellation await, and only a still-owned entry is the group's to
  // settle. Otherwise the group leaves the newer fence in place.
  ownObligation: symbol;
  // Whether any member reached client.forceStop, i.e. signalled a daemon. A
  // group that did keeps its armed fence (a later snapshot clears it); one that
  // never did restores previousObligation exactly.
  signalled: boolean;
}
const activeStops = new Map<string, StopGroup>();

// Arm the stopping fence and the recovery obligation on the 0 -> 1 transition
// only: every overlapping stop shares the one group, and endStop settles it once
// the count returns to 0. Capturing the pre-group obligation here - not per
// call - is what keeps an aborting stop from restoring a value another stop
// still owns.
function beginStop(ref: string): void {
  const existing = activeStops.get(ref);
  if (existing) {
    existing.count += 1;
    return;
  }
  const previousObligation = threadsStore.getState().restartBlockingObligations.get(ref);
  const ownObligation = Symbol();
  activeStops.set(ref, { count: 1, previousObligation, ownObligation, signalled: false });
  markStopping(ref, true);
  threadsStore.setState((state) => ({
    restartBlockingObligations: new Map(state.restartBlockingObligations).set(ref, ownObligation),
  }));
}

// Settle one member's return. `signalled` is true when the member reached
// client.forceStop (even if the RPC then rejected: the signal may still have
// reached the daemon). On the 1 -> 0 transition restore the pre-group obligation
// only when no member of the group ever signalled; a group that signalled keeps
// the fence armed until a later snapshot clears it, and no aborting member
// writes back its own captured value over an entry a sibling still owns. The
// ownership test is the group's own arming symbol, not merely "no sibling": a
// hydration can arm a fresh fence during the aborting member's cancellation
// await, and that newer fence must survive the abort untouched.
function endStop(ref: string, signalled: boolean): void {
  const group = activeStops.get(ref);
  if (!group) return;
  if (signalled) group.signalled = true;
  group.count -= 1;
  if (group.count > 0) return;
  activeStops.delete(ref);
  markStopping(ref, false);
  if (group.signalled) return;
  threadsStore.setState((state) => {
    // A hydration (publishAndReconcileThreadHydration) can arm a fresh
    // obligation during this aborting stop's cancellation await. Only a ref
    // still holding this group's own fence is the group's to restore; a newer
    // fence is left exactly as the hydration wrote it, rather than overwritten
    // with a stale captured value or deleted outright.
    if (state.restartBlockingObligations.get(ref) !== group.ownObligation) return {};
    const restartBlockingObligations = new Map(state.restartBlockingObligations);
    if (group.previousObligation === undefined) restartBlockingObligations.delete(ref);
    else restartBlockingObligations.set(ref, group.previousObligation);
    return { restartBlockingObligations };
  });
}

// The dispatch-only gate a graceful shutdown arms for the refs its cancellation
// writes reach (#4552; Jesse's 2026-10-13 ruling). A Stop's cancellation write
// is an await and is not itself a fence, so a dispatch already scheduled for the
// ref can be admitted in that window and put the row the Stop is cancelling on
// the wire. forceStop closes the window with stoppingRefs; a graceful shutdown
// must NOT, because that fence also refuses a Send the user makes during the
// window (isRecoveryFenced and isSendResumes read it). This gate is
// read by currentDispatchClient ALONE, never by the Send faces, so only the
// cancelled row is kept off the wire. The named ref's arm is held for the whole
// shutdown; the resume-swap target's is released as soon as its own write
// settles. Refcounted: two overlapping shutdowns must not clear each other's
// arm.
const shutdownDispatchGates = new Map<string, number>();

function armShutdownDispatchGate(ref: string): () => void {
  shutdownDispatchGates.set(ref, (shutdownDispatchGates.get(ref) ?? 0) + 1);
  // The release is idempotent per call, so a call site can release an arm early
  // (the resume-swap target's arm covers only its own write) and still release
  // unconditionally in its outer finally without double-decrementing.
  let released = false;
  return () => {
    if (released) return;
    released = true;
    const count = shutdownDispatchGates.get(ref);
    if (count === undefined) return;
    if (count > 1) {
      shutdownDispatchGates.set(ref, count - 1);
      return;
    }
    shutdownDispatchGates.delete(ref);
    // The ref's dispatch was fenced for the gate's window, and a dispatch
    // scheduled inside it (a Send admitted during the shutdown, say) was
    // refused. Re-schedule on the way out rather than leave the row parked
    // until the next discovery scan finds it.
    const runtime = getMutationRuntime();
    if (runtime) scheduleMutationDispatch(runtime, [ref]);
  };
}

// The explicit Resume action is the one user intent that still starts a daemon
// directly, and a Stop acknowledged while its reconnect or post-resume
// hydration is in flight must cancel it. Production fences that action through
// resumeStopBaseline below -- resume can return a NEW identity a per-ref fence
// captured beforehand cannot name -- so this per-ref form now serves the
// single-ref checks that remain (the tests pinning refreshThread's
// beforePublish window among them) and delegates to the baseline's per-ref
// compare rather than re-implementing it.
export function resumeStopFence(ref: string): () => void {
  const baseline = resumeStopBaseline();
  return () => baseline(ref);
}

// Resume can return a NEW identity, and that identity can be named by a Stop
// before resumeThread resolves: any surface already tracking the resumed ref
// (a prior load, a list row hydrated from hub state) records its Stop during
// the reconnect window. A fence captured after the resolve would take that
// Stop as its baseline and never fire. Snapshot every generation before the
// resume starts instead; the returned check fences any ref -- the old one the
// pane still shows and the new one the resume returns -- against its
// pre-resume baseline.
//
// Called with NO ref, the check fences globally: any generation that has
// increased since the snapshot throws. beforeRequest runs before the resumed
// identity is knowable, so a per-ref fence cannot name it -- any ref's
// acknowledged Stop in the reconnect window suppresses the resume RPC. Values
// only grow (the page-wide sequence), so an increased entry is exactly a
// landed Stop; a released ref's retained entry compares equal to its
// snapshot, which is correct -- release is not a Stop.
export function resumeStopBaseline(): (ref?: string) => void {
  const generations = new Map(userIntentStopGenerations);
  return (ref?: string) => {
    if (ref === undefined) {
      for (const [stoppedRef, generation] of userIntentStopGenerations) {
        if (generation > (generations.get(stoppedRef) ?? 0)) throw new StopCanceledError();
      }
      return;
    }
    if ((userIntentStopGenerations.get(ref) ?? 0) !== (generations.get(ref) ?? 0)) throw new StopCanceledError();
  };
}

// The store-driven resume for the Send-resumes face (R09). A send on a fenced
// ref parks in the durable outbox (enqueueMutationIntent admits its turn/start),
// and this driver runs the same sequence the standalone Resume button ran
// (Session.tsx's RestartRequiredNotice): snapshot every Stop generation before
// the resume starts, launch the resume with that global fence as beforeRequest,
// then re-hydrate the resumed identity behind a fence over BOTH refs - the old
// one the pane still shows and the new one the resume returned, which can be
// named by a Stop while the resume RPC or its hydration is in flight. The
// hydration's reconciliation clears the obligation, and the dispatcher's tails
// drain the parked row exactly once.
//
// Idempotent per ref: one resumeThread at a time (AppwireClient itself rejects a
// second), so a second press while a drive is running parks its row and rides
// the first drive's reconciliation. A failed drive publishes its reason for the
// press surface to toast, and is re-drivable by the next press.
let resumeFailureSeq = 0;
// Per ref, the ONE in-flight drive. Concurrent callers (a second send, the
// notice's Resume press) await the same promise, so they ride the same retarget,
// hydration, and publication instead of starting a second resumeThread. The
// owner fences both the source and resolved destination until that work ends.
interface ResumeDrive {
  promise: Promise<void>;
  targetRef: string;
  // Whether the retry owner started this drive (no user press awaits it): its
  // failure updates the existing resumeFailures record in place, while a
  // press's own failure - or a drive a press joined - mints a new seq.
  automatic: boolean;
  // Set when a press that joined this drive arrived AFTER the Stop that
  // canceled it: the press is fresh intent, and once this drive settles its
  // own drive starts. Pre-Stop joins leave it unset - their Stop was the
  // user's last word, and the pressed rows stay parked.
  restartAfterSettle?: boolean;
  // The resumed identity this drive was armed to speak for, before adoption
  // gives it a targetRef of its own: a press joining the un-adopted drive
  // snapshots this identity's fences too, or a Stop of that identity reads
  // as fresh intent through the original ref's untouched fences.
  inheritedResumed?: ResumedStopFence;
}
const inFlightResumes = new Map<string, ResumeDrive>();

// Waiters parked on a ref's Stop drain, settled by markStopping when the drain
// ends. A resolver is not a store subscription: the only write that can end a
// drain is markStopping's, so the waiters belong to that writer instead of
// riding every unrelated store change for the drain's whole length.
const drainWaiters = new KeyedWaiters<string, () => void>();

function settleDrainWaiters(ref: string): void {
  const waiters = drainWaiters.take(ref);
  if (waiters === undefined) return;
  for (const resolve of waiters) resolve();
}

// Resolves once no Stop this page started is still draining for ref. The
// caller re-reads the drain state rather than trusting a timer, because the
// hub's admission turns on the drain itself.
function waitForStopDrain(ref: string): Promise<void> {
  if (!threadsStore.getState().stoppingRefs.has(ref)) return Promise.resolve();
  return new Promise((resolve) => {
    drainWaiters.add(ref, resolve);
  });
}

// `automatic` marks the retry owner's re-drive (not a user press). Its failure
// updates the existing resumeFailures record in place - without a new seq - so
// the press surface toasts the press's own failure once and the paced retries
// behind it stay quiet. A press that JOINS an in-flight drive marks the drive
// here, so that drive's failure mints a fresh seq - the joined press still
// hears the failure as its own. The marker also snapshots the page's Stop
// generations the press arrived at - the keyed ref's, and the drive target's
// when it has already adopted another identity - so the drive's catch can
// tell a press that arrived AFTER the Stop that canceled it (fresh intent:
// generations unchanged since the press) from one the Stop superseded.
// The marker also snapshots the page's Stop generations the press arrived
// at and the durable epochs read the moment it joins. A Stop another tab
// lands is invisible to the page's generations, so the epoch is the only
// witness of one landing after the press - but a LOCAL Stop's durable write
// can still be in flight when the press joins, and the join's epoch read
// would then predate that Stop's own bump, so the epoch only arbitrates when
// no local Stop was mid-flight at the join; the page's generations are the
// exact witness for those.
const pressJoinedResumes = new Map<
  string,
  {
    generation: number;
    target?: { ref: string; generation: number };
    // The inherited identity an un-adopted armed drive speaks for: a Stop of
    // it must be visible to the join check even though the drive's targetRef
    // is still the original ref.
    inheritedTarget?: { ref: string; generation: number };
    epoch: Promise<number | undefined>;
    targetEpoch?: Promise<number | undefined>;
    inheritedTargetEpoch?: Promise<number | undefined>;
  }
>();

// The durable Stop fences one resume attempt is issued against, inherited
// from the armed retry that fired it: the original ref's stop epoch, and - for
// an identity-changing resume - the resumed identity's Stop generation and
// durable epoch. A drive that cannot even begin re-arms with the same fences
// instead of none.
interface InheritedStopFences {
  stopEpoch?: number;
  resumed?: ResumedStopFence;
}

// The resumed identity's Stop fences, captured when a drive adopts the
// identity: a Stop of the resumed ref - from another pane of this page (its
// generation) or another tab entirely (its durable epoch) - must retire the
// armed retry the drive's failure leaves, or the retry re-drives the original
// alias and restarts the session the user shut down.
interface ResumedStopFence {
  ref: string;
  generation: number;
  epoch: number | undefined;
}

async function resumeFencedForSend(ref: string, automatic = false, inherited: InheritedStopFences = {}): Promise<void> {
  const existing = inFlightResumes.get(ref);
  if (existing !== undefined) {
    if (!automatic) {
      // The drive a press joins speaks for the original ref always, the
      // identity it has already adopted (target), and - for a fired retry
      // that has not adopted yet - the inherited identity its arm carried.
      // The marker snapshots every one of those identities' fences, so a
      // Stop landing on ANY of them after the press is visible to the
      // restart check below.
      const joinedInherited =
        existing.targetRef === ref && existing.inheritedResumed !== undefined
          ? {
              ref: existing.inheritedResumed.ref,
              generation: userIntentStopGenerations.get(existing.inheritedResumed.ref) ?? 0,
            }
          : undefined;
      pressJoinedResumes.set(ref, {
        generation: userIntentStopGenerations.get(ref) ?? 0,
        target:
          existing.targetRef !== ref
            ? { ref: existing.targetRef, generation: userIntentStopGenerations.get(existing.targetRef) ?? 0 }
            : undefined,
        inheritedTarget: joinedInherited,
        epoch: readDurableStopEpoch(mutationRuntime, ref),
        targetEpoch: existing.targetRef !== ref ? readDurableStopEpoch(mutationRuntime, existing.targetRef) : undefined,
        inheritedTargetEpoch:
          joinedInherited !== undefined ? readDurableStopEpoch(mutationRuntime, joinedInherited.ref) : undefined,
      });
    }
    return existing.promise;
  }
  const stopBaseline = resumeStopBaseline();
  const drive: ResumeDrive = {
    promise: Promise.resolve().then(() => runResumeFencedForSend(ref, drive, stopBaseline, inherited)),
    targetRef: ref,
    automatic,
    inheritedResumed: inherited.resumed,
  };
  // Install the owner before resumeThread can reconnect and publish ready.
  inFlightResumes.set(ref, drive);
  try {
    await drive.promise;
  } finally {
    if (inFlightResumes.get(ref) === drive) {
      inFlightResumes.delete(ref);
      // Reconciliation's dispatch attempt ran behind this owner's fence.
      // Release must wake same-identity sends too, with all other gates intact.
      notifyReadyForMutationDispatch([ref, drive.targetRef]);
    }
    pressJoinedResumes.delete(ref);
    // A press that arrived after the Stop that canceled this drive survives
    // the cancellation: start the drive it asked for, now that this one has
    // settled and released the owner slot. Its baselines are captured fresh,
    // so the Stop that canceled this drive is part of the new drive's
    // baseline and only a Stop after the press can cancel the new drive.
    if (drive.restartAfterSettle === true) void resumeFencedForSend(ref, false);
  }
}

async function runResumeFencedForSend(
  ref: string,
  drive: ResumeDrive,
  stopBaseline: (ref?: string) => void,
  inherited: InheritedStopFences = {},
): Promise<void> {
  // Hoisted for the catch: which identity this drive reached, what its first
  // retarget moved, whether a Stop won the identity fence, whether this
  // drive registered a swap (it only does when the resume changed the ref).
  // The stop baseline is the
  // caller's, captured when the drive acquired ownership, so a Stop that
  // lands anywhere from acquisition to the last fence is visible to it.
  let resumedRef: string | undefined;
  let movedFirst: RetargetedMutations | null = null;
  let stopWon = false;
  let swapRegistered = false;
  // Whether a DURABLE epoch comparison did the canceling: a Stop another
  // tab landed, invisible to this page's generations. The joined-press
  // restart below arbitrates the durable epochs only in that shape - a
  // local Stop is witnessed exactly by the generations, and the press's own
  // epoch read may predate that Stop's still-in-flight durable write.
  let durableStopCanceled = false;
  // Whether this attempt only found that the connection is on its way back.
  let awaitsHub = false;
  // The durable stop epoch this attempt is issued against: inherited from the
  // fired retry's arm (so a drive whose storage read fails re-arms with the
  // SAME fence instead of none), then freshened from storage BEFORE the
  // readiness check and again before the resume request goes out: a drive
  // that never reaches the hub still arms carrying the ref's current epoch,
  // so a Stop another tab lands while the retry waits retires it at fire
  // instead of leaving an arm no fence can ever mismatch. A Stop from another
  // tab that lands while the attempt is in flight bumps the epoch past this
  // baseline, so the retry armed from this attempt's failure retires at fire
  // instead of adopting that Stop as its baseline and re-driving a session
  // the user stopped. An unreadable store leaves the inherited fence in
  // place: the same store cannot have recorded the Stop either.
  let attemptStopEpoch = inherited.stopEpoch;
  // The resumed identity's fences this attempt captured at adoption, for the
  // arm its failure may leave. Seeded from the inherited fence: an attempt
  // that fails before any resume answer - the hub goes away, the readiness
  // check throws - never adopts, and its re-arm must keep fencing the
  // identity the fired arm already carried. A later adoption replaces the
  // seed with its own fresh captures.
  let attemptResumedFence: ResumedStopFence | undefined = inherited.resumed;
  try {
    const attemptRuntime = mutationRuntime;
    if (attemptRuntime !== null) {
      const freshStopEpoch = await readDurableStopEpoch(attemptRuntime, ref);
      // An automatic attempt inherits the fence its fired arm carried, and a
      // fresh epoch that has moved past that fence is a Stop from another tab
      // landing between the fire's own read and this one - invisible to this
      // page's Stop generations. The user already reversed this attempt:
      // surface it as the Stop cancellation it is (the attempt aborts and arms
      // nothing) instead of rebasing the fence onto the Stop's own bump and
      // re-driving the session it stopped. A read that failed is not a Stop:
      // the attempt keeps the inherited fence.
      if (drive.automatic && stopEpochMoved(freshStopEpoch, inherited.stopEpoch)) {
        durableStopCanceled = true;
        throw new StopCanceledError();
      }
      attemptStopEpoch = freshStopEpoch ?? inherited.stopEpoch;
      // An identity-changing arm carried the resumed identity, and this
      // attempt's request is the one that restarts the daemon under it: a
      // Stop of that identity since the arm - another pane of this page moves
      // its generation, another tab moves its durable epoch - must abort
      // BEFORE the request goes out, not at the adoption that follows it.
      if (drive.automatic && inherited.resumed !== undefined) {
        if ((userIntentStopGenerations.get(inherited.resumed.ref) ?? 0) !== inherited.resumed.generation) {
          throw new StopCanceledError();
        }
        const freshResumedEpoch = await readDurableStopEpoch(attemptRuntime, inherited.resumed.ref);
        if (stopEpochMoved(freshResumedEpoch, inherited.resumed.epoch)) {
          durableStopCanceled = true;
          throw new StopCanceledError();
        }
      }
    }
    const client = getWiredClient();
    if (client === null || client.state !== "ready") {
      awaitsHub = client !== null && connectsByItself(client);
      throw new Error("Connect to the hub before resuming this session.");
    }
    // The baseline was taken when the drive acquired ownership, BEFORE the drain wait: a Stop that lands during the
    // wait is a person canceling the message this drive would send, and a
    // baseline captured after it would treat that Stop as already accounted for
    // and resume anyway.
    // A Stop this page started holds Stopping > 0 and the hub refuses even
    // turn/start for that window, so wait the drain out before resuming. Send
    // stays the single recovery action: the press parks its row and this drive
    // runs once the drain settles, instead of the user meeting a Resume button.
    // Only a drain in progress waits for another user action to settle.
    while (threadsStore.getState().stoppingRefs.has(ref)) await waitForStopDrain(ref);
    // The reconnect this resume forces is a window the attempt's own reads
    // cannot see: another tab's Stop can land after the attempt's epoch read
    // and before the replacement connection is admitted, and a connection
    // admitted after the Stop passes the hub's freshness guard - the request
    // would restart the session the other tab's user just stopped. The hook
    // below runs exactly there, after the reconnect settles and before the
    // request, so the automatic attempt re-reads both durable epochs and
    // cancels on a confirmed mismatch. A press keeps only its page-local
    // fence - it is this page's live intent, and only this page's own Stops
    // reverse it.
    const revalidateDurableStops = async (): Promise<void> => {
      const freshEpoch = await readDurableStopEpoch(mutationRuntime, ref);
      if (stopEpochMoved(freshEpoch, attemptStopEpoch)) {
        durableStopCanceled = true;
        throw new StopCanceledError();
      }
      if (inherited.resumed !== undefined) {
        const freshResumedEpoch = await readDurableStopEpoch(mutationRuntime, inherited.resumed.ref);
        if (stopEpochMoved(freshResumedEpoch, inherited.resumed.epoch)) {
          durableStopCanceled = true;
          throw new StopCanceledError();
        }
      }
      // A same-page shutdown can commit while those reads are in flight - a
      // snapshot predating the Stop's own durable write passes the epoch
      // comparisons above - so the page-local fence runs again here, the
      // last check before the request it guards.
      stopBaseline();
    };
    const { thread } = await client.resumeThread(ref, {
      beforeRequest: () => {
        // The page-local fence stays first and synchronous, exactly as
        // before: any acknowledged Stop on this page since the drive
        // acquired suppresses the request. A press's hook returns nothing
        // more - it is this page's live intent, fenced only by this page's
        // own Stops - so its request timing is what it always was.
        stopBaseline();
        // A press's request is on its way; an automatic retry revalidates the
        // durable fences first, so a Stop landing in the reconnect window still
        // cancels it before anything reaches the hub.
        if (!drive.automatic) return;
        return revalidateDurableStops();
      },
    });
    resumedRef = thread.evener.ref;
    drive.targetRef = resumedRef;
    // The resumed identity's Stop fences, captured at adoption: a Stop of the
    // resumed ref - from another pane of this page (its generation) or another
    // tab entirely (its durable epoch) - must retire the armed retry this
    // drive's failure leaves. An automatic attempt compares its fresh capture
    // with the fences it inherited: a Stop landing between the two is the user
    // reversing the resume this attempt serves, so the attempt aborts rather
    // than rebasing its fences onto the Stop's own bumps. A press's own drive
    // captures the fences with nothing inherited to compare.
    if (resumedRef !== ref) {
      const resumedGeneration = userIntentStopGenerations.get(resumedRef) ?? 0;
      const resumedEpoch = await readDurableStopEpoch(mutationRuntime, resumedRef);
      if (
        drive.automatic &&
        inherited.resumed !== undefined &&
        inherited.resumed.ref === resumedRef &&
        (inherited.resumed.generation !== resumedGeneration || stopEpochMoved(resumedEpoch, inherited.resumed.epoch))
      ) {
        if (stopEpochMoved(resumedEpoch, inherited.resumed.epoch)) durableStopCanceled = true;
        throw new StopCanceledError();
      }
      // An unread store cancels nothing: when this is the identity the
      // inherited fence already named, its known epoch survives the failed
      // read, so a Stop another tab lands in this window still has a fence
      // to compare at the next fire. A genuinely new identity has no known
      // epoch to keep.
      let armedResumedEpoch = resumedEpoch;
      if (armedResumedEpoch === undefined && inherited.resumed !== undefined && inherited.resumed.ref === resumedRef) {
        armedResumedEpoch = inherited.resumed.epoch;
      }
      attemptResumedFence = { ref: resumedRef, generation: resumedGeneration, epoch: armedResumedEpoch };
    }
    // The token the daemon's instance fence compares (server/appwire_thread_settings.go's
    // expectedInstanceID vs appThreadID), read the same fused way a fresh send
    // derives it (instanceId ?? threadId). Taken off the resume RESPONSE: the
    // resumed ref is usually not tracked yet, so the store has no model for it.
    const resumedIdentity = { threadId: thread.id, instanceId: thread.evener.instanceId };
    // The fence over BOTH refs runs before and after the hydration, exactly as
    // the button's own identityFence did: a Stop against either ref cancels the
    // publish. The pane only follows the new identity once the hydration has
    // survived that fence, so a canceled resume leaves it where it was. It is
    // also the drive's Stop signal: whichever evaluation throws - here, or the
    // one refreshThread runs before and after publication - records that a Stop
    // won, so the catch distinguishes a Stop from a transport failure without
    // matching error text.
    const identityFence = () => {
      try {
        stopBaseline(ref);
        stopBaseline(resumedRef);
      } catch (error) {
        stopWon = true;
        throw error;
      }
    };
    identityFence();
    // The old identity is superseded: move every row still parked under it to
    // the resumed ref BEFORE the hydrated read, so that read reconciles the rows
    // and the dispatch tails drain the pressed send exactly once under the new
    // identity. The swap is registered BEFORE the move, so a Stop landing inside
    // the move's window still reaches the resumed ref through it.
    if (resumedRef !== ref) {
      registerResumeSwap(ref, resumedRef);
      swapRegistered = true;
      movedFirst = await retargetParkedMutations(ref, resumedRef, resumedIdentity);
    }
    await threadsStore.getState().refreshThread(resumedRef, identityFence);
    identityFence();
    if (resumedRef !== ref) {
      // A send enqueued after the first snapshot while this drive was in flight
      // rode this same promise and parked under the old ref. Move those late
      // rows too, draining until a pass moves nothing.
      //
      // The old ref's restart obligation is NOT cleared by this drive:
      // publishThreadHydration clears only the HYDRATED ref's obligation
      // (threads.ts's reconciliation tail), and the hydration here is the
      // resumed ref. So a concurrent send on the old ref can still be admitted
      // and park while we drain. The inline loop stops at the first pass that
      // moves nothing, but a row committed inside THAT pass's own read window is
      // not in its snapshot, so the trailing pass below is scheduled
      // unconditionally - not only when the loop reaches its cap.
      for (let pass = 0; pass < RETARGET_DRAIN_PASSES; pass += 1) {
        if ((await retargetParkedMutations(ref, resumedRef, resumedIdentity)) === null) break;
      }
      // scheduleRetargetDrain queues a microtask, and this drive's remaining
      // synchronous work (the resumedIdentities publication just below, then the
      // return) completes before the microtask can run - so the trailing pass
      // fires after this drive has published the identity, and it is the last
      // drain this drive performs (it re-schedules itself only while rows keep
      // moving). Navigation is a later React effect, so the trailing pass can
      // still precede the pane swap; a press that lands after it starts a fresh
      // drive once this one has settled, so its row is still moved.
      scheduleRetargetDrain(ref, resumedRef, resumedIdentity);
      const swapTo = resumedRef;
      threadsStore.setState((state) => ({
        resumedIdentities: new Map(state.resumedIdentities).set(ref, swapTo),
      }));
    }
    // The drive succeeded: drop any earlier failure for this ref so a later
    // composer mount does not re-toast a superseded one, and retire the retry
    // owner - one landed resume is the whole recovery.
    retireResumeRetry(ref);
    threadsStore.setState((state) => {
      if (!state.resumeFailures.has(ref)) return {};
      const resumeFailures = new Map(state.resumeFailures);
      resumeFailures.delete(ref);
      return { resumeFailures };
    });
  } catch (error) {
    // A Stop that won after the first retarget had already moved rows: the Stop's
    // own cancel named the old ref, so without this the moved rows would still
    // deliver while the toast says canceled. Cancel exactly that work under the
    // resumed ref so the UI and the wire agree. A NON-stop failure is
    // deliberately different: the moved rows are preserved work queued under the
    // resumed identity, and they deliver when it reconnects - canceling them
    // there would lose the user's message.
    if (stopWon && movedFirst !== null && resumedRef !== undefined) {
      await cancelUnattemptedMutations(resumedRef).catch(() => {});
    }
    if (swapRegistered) endResumeSwap(ref);
    const message = error instanceof Error ? error.message : String(error);
    let stopCanceled = error instanceof StopCanceledError;
    // A Stop that lands mid-drive can surface here as a plain transport
    // failure - the Stop is killing the very daemon the resume reaches - so
    // the error type alone cannot be the Stop signal. Whatever the error, the
    // catch re-runs the drive's acquisition-time baseline: a Stop generation
    // that moved since the drive acquired ownership is a Stop that won, and
    // re-driving the resume would fight it. An identity-changing resume moved
    // the user's work under the resumed ref, so BOTH identities are fenced -
    // a Stop of the resumed ref must not leave the original ref's retry
    // re-driving a session the user shut down.
    if (!stopCanceled) {
      try {
        stopBaseline(ref);
        if (resumedRef !== undefined) stopBaseline(resumedRef);
      } catch {
        stopCanceled = true;
      }
    }
    // An automatic retry's failure keeps the record - and its seq, the press
    // surface's toast identity - updating only what it learned. A press's own
    // failure (or the first failure after a success cleared the record) mints
    // a new record and a new seq - and so does an automatic drive a press
    // joined, because that press still expects to hear the failure as its own.
    // The seq is read and minted outside the setter so the updater stays pure.
    // An attempt that waits for the hub is no failure: the message is safe in
    // the outbox, and the retry resumes the session once the hub is back.
    if (!awaitsHub || stopCanceled) {
      const existing = threadsStore.getState().resumeFailures.get(ref);
      const seq =
        drive.automatic && !pressJoinedResumes.has(ref) && existing !== undefined ? existing.seq : ++resumeFailureSeq;
      threadsStore.setState((state) => {
        const resumeFailures = new Map(state.resumeFailures);
        resumeFailures.set(ref, { seq, message, stopCanceled });
        return { resumeFailures };
      });
    }
    // A Stop that won is the user's own reversal of this drive - re-driving it
    // would fight the Stop - so only every other failure keeps the retry owner
    // armed while the obligation stands. The fire-time re-check retires the
    // retry if the fence cleared some other way first. The armed retry carries
    // the durable stop epoch captured BEFORE this attempt began, and - for an
    // identity-changing resume - the resumed identity's generation and durable
    // epoch captured at adoption, so a Stop from another tab or another pane of
    // this page, on either identity, retires it at fire too. A capture the
    // wedged store could not read arms without that durable fence: the same
    // store cannot have recorded the Stop either.
    if (!stopCanceled) {
      scheduleResumeRetryForFence(ref, attemptStopEpoch, attemptResumedFence, awaitsHub);
    } else {
      const join = pressJoinedResumes.get(ref);
      // A press that arrived AFTER the Stop that canceled this drive is
      // fresh user intent: the Send pressed on an already-stopped session
      // asks for a resume of its own, and its row must not park forever
      // because it happened to ride this doomed drive. The join's snapshot
      // separates the two: every identity the drive spoke for - the
      // original ref, the identity it had already adopted, and the inherited
      // identity its armed retry carried before adoption - fences the press
      // once the press snapshotted it, so a Stop landing on ANY of them
      // after the press reads as the user's later word and keeps the press
      // canceled. An identity the drive adopted only after the press joined
      // is not in the snapshot - the Stop that canceled on it may predate
      // the press, unknowably - so that press stays canceled.
      const joinIdentity = resumedRef ?? ref;
      if (join !== undefined) {
        const snapshottedIdentities = [join.target, join.inheritedTarget];
        const adoptedKnown =
          joinIdentity === ref
            ? join.target === undefined
            : snapshottedIdentities.some((entry) => entry !== undefined && entry.ref === joinIdentity);
        // A Stop another tab lands is invisible to the page's generations:
        // it is visible only in the durable epoch, so when a durable check
        // did the canceling the press survives only if the epochs it
        // arrived at are also unchanged since it, on every snapshotted
        // identity. A local Stop never reaches this comparison: the
        // generations arbitrate it exactly, and the press's own epoch read
        // may predate that Stop's still-in-flight durable write. Unread
        // epochs on both sides compare equal - the same store cannot have
        // recorded a Stop an unread snapshot missed.
        const epochsUnchanged = durableStopCanceled
          ? (await join.epoch) === (await readDurableStopEpoch(mutationRuntime, ref)) &&
            (join.target === undefined || join.targetEpoch === undefined
              ? true
              : (await join.targetEpoch) === (await readDurableStopEpoch(mutationRuntime, join.target.ref))) &&
            (join.inheritedTarget === undefined || join.inheritedTargetEpoch === undefined
              ? true
              : (await join.inheritedTargetEpoch) ===
                (await readDurableStopEpoch(mutationRuntime, join.inheritedTarget.ref)))
          : true;
        // The generation comparison runs AFTER those awaited reads: a Stop
        // this page lands while one of them is in flight is invisible to the
        // read's snapshot but moves the generations immediately, and running
        // this check before them would miss it - the restart drive would then
        // capture the newer Stop as its own baseline and resume over it.
        const generationsUnchanged =
          join.generation === (userIntentStopGenerations.get(ref) ?? 0) &&
          adoptedKnown &&
          snapshottedIdentities.every(
            (entry) => entry === undefined || entry.generation === (userIntentStopGenerations.get(entry.ref) ?? 0),
          );
        if (generationsUnchanged && epochsUnchanged) {
          drive.restartAfterSettle = true;
        }
      }
    }
  }
}

// The late-row drain's in-line bound: enough passes for the common case. The
// scheduled trailing pass runs regardless, so the bound never exits silently.
const RETARGET_DRAIN_PASSES = 3;

// A resume that changed identity is mid-swap: the rows it moved to the resumed
// ref are still the user's to cancel with a Stop pressed on the ref they are
// looking at, but a Stop's own durable cancel names only that ref. This map
// (old ref -> resumed ref) is the registration that closes the gap, live from
// the moment the resume response names the differing ref until the pane follows
// the identity that drive published (Session.tsx's effect, which clears the
// resumed identity) or the drive fails.
//
// It is NOT ended when the retarget machinery goes quiet: an empty drain pass
// proves only that no rows remain parked under the OLD ref - not that the rows
// already moved to the resumed ref were delivered, and not that the pane has
// followed (the follow is a later React commit). With the resumed ref itself
// fenced, the moved rows sit unattempted under it, and a Stop on the
// still-displayed old ref in that pre-navigation sliver would find no
// registration and let the message dispatch when the resumed ref clears.
const resumeSwapTargets = new Map<string, string>();

function registerResumeSwap(fromRef: string, toRef: string): void {
  resumeSwapTargets.set(fromRef, toRef);
}

// The registration ends at the pane's follow (clearResumedIdentity: the user is
// now looking at the resumed ref, so a Stop names it directly) or at this
// drive's failure (a failed drive publishes no identity, so no pane will ever
// follow to clear it). Idempotent: deleting an absent entry is a no-op.
function endResumeSwap(fromRef: string): void {
  resumeSwapTargets.delete(fromRef);
}

// The target a Stop pressed on `ref` must also cancel, read SYNCHRONOUSLY at the
// press: the pane's follow effect ends the registration, and forceStop and
// shutdown await their own cancellation write before they reach the cancel - a
// Stop pressed while the pane still showed `ref` must still cancel the rows the
// drive moved, even if the follow lands inside that await.
function resumeSwapTargetFor(ref: string): string | undefined {
  return resumeSwapTargets.get(ref);
}

// The Stop call sites' second cancel: while `ref` is mid-swap (the captured
// target is defined), a Stop pressed on it must also cancel the unattempted rows
// the drive moved to the resumed ref. Once the pane has followed the identity,
// a Stop is about the resumed ref's own rows (a Stop there names it directly)
// and the registration is gone, so the captured target is undefined.
async function cancelResumeSwapTarget(toRef: string | undefined): Promise<void> {
  if (toRef === undefined) return;
  await cancelUnattemptedMutations(toRef);
}

// One more drain pass, on a later task, re-scheduling itself while passes keep
// moving rows. The old ref's restart obligation is not cleared by the drive (see
// the drain loop's comment), so a concurrent send can park during the drain;
// this converges on a clean snapshot without blocking the event loop. The pass
// that moves nothing does NOT settle the Stop registration: it proves only that
// no rows remain parked under the old ref, not that the rows already moved to
// the resumed ref were delivered or that the pane has followed. The
// registration ends with that follow (endResumeSwap, from clearResumedIdentity)
// or with this drive's failure.
function scheduleRetargetDrain(
  fromRef: string,
  toRef: string,
  identity: { threadId?: string; instanceId?: string },
): void {
  queueMicrotask(() => {
    void retargetParkedMutations(fromRef, toRef, identity)
      .then((moved) => {
        if (moved !== null) scheduleRetargetDrain(fromRef, toRef, identity);
      })
      // Silence is deliberate, like the store's other fire-and-forget tails: the
      // resume itself already succeeded, so a resume-failure toast would be
      // wrong. A storage failure here just leaves the straggler parked under the
      // old ref - the pre-move behavior - where a later drive or a fresh
      // discovery retries it. The registration is deliberately NOT settled here
      // either: rows an earlier pass already moved to the resumed ref are still
      // the old ref's Stop to cancel while the pane has not followed.
      .catch(() => {});
  });
}

// Move the rows a resume left parked under its superseded ref onto the resumed
// ref, through the storage's retarget transaction, rewriting the rows' identity
// fields to `identity` so the daemon's instance fence accepts them under the
// resumed identity. The outbox bookkeeping the store keeps per ref moves with
// them: the old ref's undelivered ids are resolved and re-registered under the
// new ref, the new ref is pinned and armed for dispatch, and the old ref's arm
// is dropped if it is now idle. Returns what moved (null when nothing did) - an
// optimistic-only or recovery-only identity change still needs the new ref
// pinned and armed, and the drive needs the moved set to cancel that work if a
// Stop wins the swap.
async function retargetParkedMutations(
  fromRef: string,
  toRef: string,
  identity: { threadId?: string; instanceId?: string },
): Promise<RetargetedMutations | null> {
  const runtime = getMutationRuntime();
  if (!runtime) return null;
  const moved = await runtime.storage.retargetOutbox(fromRef, toRef, identity);
  if (moved.outbox.length === 0 && moved.optimistic.length === 0 && moved.recovery.length === 0) return null;
  for (const record of moved.outbox) {
    noteHandledMutation(record.clientMutationId);
    noteUndeliveredMutation(toRef, record.clientMutationId);
  }
  noteMutationStateChange(fromRef);
  noteMutationStateChange(toRef);
  disarmQuiescedMutationArm(fromRef);
  pinMutationRef(toRef);
  if (dispatchReplayGateOpen(toRef)) dispatchableMutationRefs.add(toRef);
  // BOTH refs: the destination's projection must show the moved rows, and the
  // superseded ref's projection still holds them (retargetOutbox removed them
  // from storage), so it must re-read and clear to the honest state. Dispatch is
  // scheduled for the destination only - the old ref has no rows left, so a
  // schedule there would be a no-op drain.
  notifyMutationPersistence([fromRef, toRef]);
  scheduleMutationDispatch(runtime, [toRef]);
  return moved;
}

// The snapshot-level refusals of retryBlockedMutation: a target the store
// cannot act on regardless of what the retry would find -- no live status, a
// restartRequired or notLoaded snapshot, no mutation authority, or a
// restart-blocking obligation. Shared with the pending rows' Retry button, which
// disables on exactly these so a fenced row never offers a Retry that always
// fails; the remaining refusals (an in-flight reconciliation or hydration, a
// reconciliation failure, a missing dispatch client) stay retry-time checks.
export function retryBlockedBySnapshot(
  statusType: string | undefined,
  hasMutationAuthority: boolean,
  restartObligated: boolean,
): boolean {
  return (
    statusType === undefined ||
    statusType === "restartRequired" ||
    statusType === "notLoaded" ||
    !hasMutationAuthority ||
    restartObligated
  );
}

// The per-target form of the snapshot refusals: a durable row's Retry is a
// verdict on its OWN destination, which for a retargeted row is not the pane
// that renders it. Reads exactly the inputs the press itself consults, so a
// row's disabled state and retryBlockedMutation's refusal cannot drift. A
// target whose model is absent or notLoaded keeps Retry disabled - the press
// would refuse on that snapshot too.
export function retryBlockedForTarget(targetRef: string): boolean {
  const state = threadsStore.getState();
  return (
    retryBlockedBySnapshot(
      state.threads.get(targetRef)?.status.type,
      state.mutationAuthorityRefs.has(targetRef),
      state.restartBlockingObligations.has(targetRef),
    ) || state.mutationReconciliationStorageBlocked.has(targetRef)
  );
}

// The reactive form of retryBlockedForTarget for a component rendering a
// row's Retry affordance: subscribes to exactly that function's inputs (the
// target's status type, its mutation authority, its restart obligation, its
// storage-blocked fence) and nothing else, so a row re-renders precisely
// when its own verdict flips.
export function useRetryBlockedForTarget(targetRef: string): boolean {
  const statusType = useThreadsStore((s) => s.threads.get(targetRef)?.status.type);
  const hasMutationAuthority = useThreadsStore((s) => s.mutationAuthorityRefs.has(targetRef));
  const restartObligated = useThreadsStore((s) => s.restartBlockingObligations.has(targetRef));
  const storageBlocked = useThreadsStore((s) => s.mutationReconciliationStorageBlocked.has(targetRef));
  return retryBlockedBySnapshot(statusType, hasMutationAuthority, restartObligated) || storageBlocked;
}

export async function retryBlockedMutation(
  clientMutationId: string,
  mode: "user" | "backgroundNote" = "user",
): Promise<boolean> {
  const runtime = requireMutationRuntime();
  // §4's stop barrier on the Retry path, the click-time capture: REQUESTED
  // here, inside the click's own synchronous prefix, before `await
  // runtime.start` and every other wait in the retry chain — the enqueue
  // barrier's own rule. The ref is unknown until the row is read, so the
  // capture rides that read: one readonly transaction carries the row AND
  // both stop epochs it crosses, making it the click's first storage
  // observation (on a cold connection the request itself issues the open).
  // A Stop whose cancel transaction commits after that snapshot bumps an
  // epoch past its capture half, and the mint below answers it the way the
  // enqueue barrier does — the fresh row commits born-canceled, never
  // dispatching past the newer Stop. A Stop committed before the capture
  // read's transaction can exist is the bounded residual §4 states for the
  // enqueue, and for the same reason: the deliberate post-Stop Retry §9 item
  // 7 protects is indistinguishable from it in the database.
  const captureRead = runtime.storage.getOutboxWithStopEpoch(clientMutationId);
  await runtime.start;
  // The capture is the click's PAIR: the row's destination epoch and, for a
  // retargeted resend, the still-displayed ref's. A Stop on either ref that
  // commits after this snapshot and before the release write below compares
  // newer against its half and the release refuses - the same commit-order
  // comparison the enqueue barrier carries, now on both refs the row crosses.
  const { record, stopEpoch, displayedStopEpoch } = await captureRead;
  if (record?.state !== "blockedUnknown" && record?.state !== "canceled") return false;
  // Only an explicit user Retry releases a canceled row (the one reversal the
  // design allows); background retry modes exist for delivery-uncertain rows
  // and must never resurrect a user's Stop.
  if (record.state === "canceled" && mode !== "user") return false;
  // A background note save keeps its blocked draft when Stop wins; it must
  // neither resume a session nor retry another kind of mutation.
  if (mode === "backgroundNote" && record.method !== "notes/human/set") return false;
  if (record.method === "notes/human/set" && !canWriteSharedNotes(trackedThreadModel(record.targetRef))) return false;
  const state = threadsStore.getState();
  // A Retry is a press-time verdict on a ref this tab can still vouch for.
  // The hub's deletion fence (deletedRefs) and a clear's replacement model are
  // the two states that say the world the row knew is gone: the discard that
  // should have removed the row is best-effort and may have failed, so the
  // press itself must refuse rather than release a row whose instance the
  // daemon would fence as stale anyway.
  if (state.deletedRefs.has(record.targetRef)) return false;
  const pressModel = state.threads.get(record.targetRef) ?? state.watchedThreads.get(record.targetRef);
  // The same fused identity check replacement detection uses (instanceId ??
  // threadId): the row's enqueue-time instance against the press model's.
  // A replacement that rotated the instance while retaining the thread id
  // must refuse here too — the daemon would fence the stale send anyway.
  const rowInstance = record.instanceId ?? record.threadId;
  if (rowInstance !== undefined && threadInstanceID(pressModel) !== rowInstance) return false;
  // The snapshot refusals and the storage-blocked fence are per-TARGET (the
  // row's own destination), shared with the pending rows' per-row button via
  // retryBlockedForTarget.
  if (retryBlockedForTarget(record.targetRef)) return false;
  if (
    pendingMutationReconciliations.has(record.targetRef) ||
    pendingThreadHydrations.has(record.targetRef) ||
    state.mutationReconciliationFailures.has(record.targetRef)
  )
    return false;
  const client = currentDispatchClient();
  if (!client) return false;
  const epoch = dispatchReadyEpoch;
  if (record.state === "canceled") {
    // The mint is durable before any dispatch. A canceled row provably
    // never reached the daemon, so it needs no reconciliation to prove
    // absence — mint, then let the same fenced resync-and-dispatch tail
    // every user retry uses carry the fresh row out. The mint never reopens
    // the old row: it removes it (§6's removal on explicit Retry, so its
    // chip leaves the canceled strip and a second press cannot mint the
    // same send twice) and queues a FRESH row at the ref's tail, fenced at
    // birth — a Stop that landed between the capture and this mint
    // outranks the Retry and the fresh row commits born-canceled for it.
    // The identity check is the capture's: a row whose durable destination
    // or instance no longer matches the press refuses, and the mint
    // returning undefined is this press's refusal.
    // Registered around the write: the minted row is undelivered work, and a
    // fallback send must see it before the async refresh can.
    const minted = await trackOutboxWrite(
      record.targetRef,
      () => runtime.storage.mintRetryFromRow(clientMutationId, { record, stopEpoch, displayedStopEpoch }),
      (fresh) =>
        fresh ? { clientMutationId: fresh.clientMutationId, undelivered: fresh.state !== "canceled" } : undefined,
    );
    if (!minted) return false;
    if (minted.method === "turn/interrupt") runtime.dispatcher.noteStoppedTurn(minted, pressModel?.runningTurnId);
    // The mint removed the predecessor row, so its in-memory delivery
    // registration resolves here, synchronously - the same shape the resend
    // path gives the recovery row it consumes. The fresh row keeps the
    // registration trackOutboxWrite just took, so unreadable storage cannot
    // strand the guard on a row that no longer exists.
    noteHandledMutation(clientMutationId);
    noteUnsentMessage(record, minted.clientMutationId);
    notifyMutationPersistence([record.targetRef]);
  } else if (record.method === "turn/interrupt") {
    runtime.dispatcher.noteStopPressedAgain(record, pressModel?.runningTurnId);
  }
  // Shared storage can become blocked after this tab's authoritative snapshot.
  // Only fresh reconciliation may settle it or restore it for dispatch.
  await handleReady(
    client,
    epoch,
    record.targetRef,
    // A background note save never dispatches (its own resend belongs to the
    // outbox's lifecycle scan) and reopens only the record it retries; a user
    // retry dispatches and reconciles the whole target.
    mode === "backgroundNote"
      ? { suppressTargetDispatch: () => false, reopenOnlyClientMutationId: clientMutationId }
      : undefined,
  );
  if (!isCurrentMutationRuntime(runtime) || currentDispatchClient() !== client || dispatchReadyEpoch !== epoch)
    return false;
  // A blockedUnknown row that is STILL parked after the reconciliation above is
  // one the crossed-Stop fence held - no automatic path may re-queue it, and
  // the user's Retry click is the one authorization that can. It runs after
  // the resync deliberately: an innocent parked row is re-queued by that
  // fresh authoritative read itself (the reconcile mints it a fresh row,
  // barrier-free like §4's recovery resends), and the crossed row's own
  // read may still settle it by receipt. Only the still-parked row mints:
  // the old row settles terminal "superseded" - never dispatched again, its
  // id and attempt evidence kept so a receipt or in-band refusal from the
  // real in-flight attempt still settles it exactly as before - and the
  // FRESH row inherits the predecessor's wire id (the daemon journals this
  // composition under it; a re-submission replays the first attempt's
  // receipt instead of double-applying), queues at the ref's tail, and is
  // fenced at birth: a Stop that landed inside the capture-to-mint window
  // makes it born-canceled rather than absorbed. A refused mint (the row's
  // durable destination or instance no longer matches the press) falls
  // through to the decision read below - the row it left parked reports
  // itself. Background retry modes never take this branch. A Stop stays parked
  // when the read found no daemon that could take it: it must not start one.
  const stopHasNoDaemon = record.method === "turn/interrupt" && retryBlockedForTarget(record.targetRef);
  if (record.state === "blockedUnknown" && mode === "user" && !stopHasNoDaemon) {
    const stillParked = await runtime.storage.getOutbox(clientMutationId);
    if (stillParked?.state === "blockedUnknown") {
      const minted = await trackOutboxWrite(
        record.targetRef,
        () => runtime.storage.mintRetryFromRow(clientMutationId, { record, stopEpoch, displayedStopEpoch }),
        (fresh) =>
          fresh ? { clientMutationId: fresh.clientMutationId, undelivered: fresh.state !== "canceled" } : undefined,
      );
      if (minted) {
        // The predecessor settled terminal superseded - its delivery is now
        // owed by the fresh row - so its in-memory registration resolves
        // here, synchronously; the fresh row keeps the registration
        // trackOutboxWrite just took. Unreadable storage cannot strand the
        // guard on the predecessor's id after the pair settles.
        noteHandledMutation(clientMutationId);
        notifyMutationPersistence([record.targetRef]);
        // The resync-and-dispatch tail above already ran its dispatch pass, so
        // the fresh row drives its own - the same kick a resend gives it.
        handleDiscoveredMutations(runtime, [record.targetRef], "enqueue");
      }
    }
  }
  const current = await runtime.storage.getOutbox(clientMutationId);
  return current?.state !== "blockedUnknown" && current?.state !== "canceled";
}

function localMutationIdentityMatches(record: MutationOutboxRecord, targetRef: string): boolean {
  const state = threadsStore.getState();
  const model = state.threads.get(targetRef) ?? state.watchedThreads.get(targetRef);
  return (
    record.targetRef === targetRef &&
    !state.deletedRefs.has(targetRef) &&
    model !== undefined &&
    (record.instanceId ?? record.threadId) === threadInstanceID(model)
  );
}

export async function editQueuedMutation(
  clientMutationId: string,
  targetRef: string,
): Promise<MutationRecoveryRecord | undefined> {
  const runtime = requireMutationRuntime();
  const capture = runtime.storage.getOutboxWithStopEpoch(clientMutationId);
  await runtime.start;
  const { record, stopEpoch } = await capture;
  if (!record || !canEditQueuedMessage(record) || !localMutationIdentityMatches(record, targetRef)) return undefined;
  const recovery = await runtime.storage.editQueuedMessage(record, { stopEpoch });
  if (recovery) {
    noteHandledMutation(clientMutationId);
    noteUnsentMessage(record);
    // The message waits no longer, so the other tabs drop its row too.
    runtime.outbox.announceCrossTabWork(targetRef);
  }
  noteMutationStateChange(targetRef);
  notifyMutationPersistence([targetRef]);
  return recovery;
}

export async function removeQueuedMutation(clientMutationId: string, targetRef: string): Promise<boolean> {
  const runtime = requireMutationRuntime();
  const capture = runtime.storage.getOutboxWithStopEpoch(clientMutationId);
  await runtime.start;
  const { record, stopEpoch } = await capture;
  if (!record || !canRemoveQueuedMessage(record) || !localMutationIdentityMatches(record, targetRef)) return false;
  const removed = await runtime.storage.removeQueuedMessage(record, { stopEpoch });
  if (removed) {
    noteHandledMutation(clientMutationId);
    noteUnsentMessage(record);
    // The person took the message back, so the other tabs drop it too.
    runtime.outbox.announceCrossTabWork(targetRef);
  }
  noteMutationStateChange(targetRef);
  notifyMutationPersistence([targetRef]);
  return removed;
}

interface QueuedMutationProjection {
  subscribe(listener: () => void): () => void;
  getOutbox(): ReadonlyMap<string, MutationOutboxRecord>;
  refresh(ref: string): Promise<boolean>;
}
let queuedMutationProjection: QueuedMutationProjection | undefined;

// The browser projection owns the snapshot. Register its read port rather
// than creating a second asynchronously refreshed copy in this selector.
export function installQueuedMutationProjection(projection: QueuedMutationProjection): void {
  queuedMutationProjection = projection;
}

export function useEditableQueuedMutationEntries(ref: string): MutationOutboxRecord[] {
  const projection = queuedMutationProjection;
  if (!projection) throw new Error("Queued mutation projection is not installed");
  const outbox = useSyncExternalStore(projection.subscribe, projection.getOutbox, projection.getOutbox);
  useEffect(() => {
    void projection.refresh(ref);
  }, [ref]);
  // Include removable controls so the strip can offer Remove without Edit,
  // and match a retargeted resend's displayed ref: the row targets the
  // destination a peer retargeted to while the pane that authored it stays
  // its displayedRef (records.ts' own field contract), so the author keeps
  // seeing the waiting row - the same association canceledEntries,
  // recoveryEntries and the blocked message rows already carry. Presentation
  // ownership only; submission routing reads the pending projection, never
  // this selector.
  return useMemo(
    () =>
      [...outbox.values()].filter(
        (record) => (record.targetRef === ref || record.displayedRef === ref) && canRemoveQueuedMessage(record),
      ),
    [outbox, ref],
  );
}

export function captureRecoveryStopBarrier(targetRef: string): Promise<MutationStopBarrier> {
  const barrier = requireMutationRuntime()
    .storage.readStopEpoch(targetRef)
    .then((stopEpoch) => ({ stopEpoch }));
  // The capture can fail while Composer is still awaiting its recovery write.
  // Keep that rejection for the sender without an unhandled interim promise.
  void barrier.catch(() => undefined);
  return barrier;
}

/** A recovery row and its durable destination's Stop epoch, from ONE readonly
 * storage snapshot. The recovery Send press requests this in its own
 * synchronous prefix - the Retry path's own capture discipline
 * (getOutboxWithStopEpoch): the snapshot is the press's first storage
 * observation, so a Stop pressed while the Send waits on persistence or
 * destination hydration stays in the fence's future, and a peer retarget that
 * lands inside those waits cannot move the destination under the press. */
export function readRecoveryWithStopEpoch(
  clientMutationId: string,
  displayedRef?: string,
): Promise<{ record: MutationRecoveryRecord | undefined; stopEpoch: number; displayedStopEpoch: number }> {
  const capture = requireMutationRuntime().storage.getRecoveryWithStopEpoch(clientMutationId, displayedRef);
  // The capture can fail while the Send is still awaiting its recovery write.
  // Keep that rejection for the sender without an unhandled interim promise.
  void capture.catch(() => undefined);
  return capture;
}

export async function updateRecoveryMutation(
  clientMutationId: string,
  targetRef: string,
  text: string,
  attachments: InputAttachment[],
  skillNames?: readonly string[],
  commandNames?: readonly string[],
  mentions?: readonly ComposerMention[],
  consumeRecoveryIds?: readonly string[],
  localDraftRevisionId?: string,
  expectedCompositionRevision?: number,
  expectedRecoveryRevisions?: Readonly<Record<string, number>>,
  compositionOwnerId?: string,
  composerText?: string,
  adoptedImageMarkers?: readonly number[],
  adoptedImageRanges?: readonly ImageMarkerRange[],
): Promise<MutationRecoveryRecord | undefined> {
  const runtime = requireMutationRuntime();
  await runtime.start;
  const durable = await durableAttachments(attachments);
  const record = await runtime.storage.updateRecoveryInput(
    clientMutationId,
    buildDehydratedComposerInput(
      text,
      dehydratedAttachmentRefs(durable, attachments),
      skillNames,
      commandNames,
      mentions,
    ),
    durable,
    composerText ?? text,
    durableComposerMentions(mentions),
    consumeRecoveryIds,
    localDraftRevisionId,
    expectedCompositionRevision,
    expectedRecoveryRevisions,
    compositionOwnerId,
    adoptedImageMarkers,
    adoptedImageRanges,
  );
  if (!record) return undefined;
  notifyMutationPersistence([targetRef]);
  return record;
}

// Preserve a stale pane's complete composition under a fresh recovery owner.
// The staled row is never written: the fresh owner reuses its method and
// target, and carries the local text, selections and attachment bytes.
export async function preserveRecoveryMutation(
  base: MutationRecoveryRecord,
  targetRef: string,
  text: string,
  attachments: InputAttachment[],
  skillNames?: readonly string[],
  commandNames?: readonly string[],
  mentions?: readonly ComposerMention[],
  compositionOwnerId?: string,
  localDraftRevisionId?: string,
  adoptedImageMarkers?: readonly number[],
  adoptedImageRanges?: readonly ImageMarkerRange[],
): Promise<MutationRecoveryRecord | undefined> {
  const runtime = requireMutationRuntime();
  await runtime.start;
  const durable = await durableAttachments(attachments);
  const record = await runtime.storage.preserveRecoveryComposition(
    base,
    buildDehydratedComposerInput(
      text,
      dehydratedAttachmentRefs(durable, attachments),
      skillNames,
      commandNames,
      mentions,
    ),
    durable,
    text,
    durableComposerMentions(mentions),
    compositionOwnerId,
    localDraftRevisionId,
    adoptedImageMarkers,
    adoptedImageRanges,
  );
  if (!record) return undefined;
  notifyMutationPersistence([targetRef]);
  return record;
}

export async function discardRecoveryMutation(
  clientMutationId: string,
  targetRef: string,
  shouldDiscard?: () => boolean,
  expectedCompositionRevision?: number,
): Promise<boolean> {
  const runtime = requireMutationRuntime();
  await runtime.start;
  const discarded = await runtime.storage.discardRecovery(clientMutationId, shouldDiscard, expectedCompositionRevision);
  if (discarded) {
    // A row left the outbox: in-flight reads for the ref are stale.
    noteMutationStateChange(targetRef);
    // The removed row's id is resolved: a later settle of a replacement, or
    // unreadable storage, must not keep blocking fallback sends behind it.
    noteHandledMutation(clientMutationId);
    // The deleted row was shared: sibling tabs cache it with no local
    // discard to clear, so they get the same wake a retire sends.
    runtime.outbox.announceCrossTabWork(targetRef);
    notifyMutationPersistence([targetRef]);
  }
  return discarded;
}

export async function resendRecoveryMutation(
  clientMutationId: string,
  targetRef: string,
  route: ComposerMutationRoute,
  text: string,
  attachments: InputAttachment[],
  skillNames?: readonly string[],
  commandNames?: readonly string[],
  mentions?: readonly ComposerMention[],
  barrierRead: MutationStopCapture | Promise<MutationStopCapture> = captureRecoveryStopBarrier(targetRef),
  expectedRecoveryRevisions?: Readonly<Record<string, number>>,
  compositionOwnerId?: string,
  displayedBarrierRead?: DisplayedRecoveryStopCapture | Promise<DisplayedRecoveryStopCapture>,
): Promise<MutationRecoveryResendResult> {
  const runtime = requireMutationRuntime();
  await runtime.start;
  // The resend is this pane's own send: its intent carries the same seat, so
  // a row a later refusal bounces from it restores into its authoring pane
  // instead of landing ownerless.
  const intent = await composerMutationIntent(
    targetRef,
    route,
    { text, attachments, skillNames, commandNames, mentions },
    compositionOwnerId,
  );
  const barrier = await barrierRead;
  // The displayed ref's fence, captured at the same press: a Stop on the
  // still-displayed session cancels this resend exactly like one on the
  // destination.
  const displayedBarrier = displayedBarrierRead === undefined ? undefined : await displayedBarrierRead;
  return dispatchRecoveryResend(runtime, clientMutationId, targetRef, () =>
    runtime.storage.resendRecoveryResult(
      clientMutationId,
      intent,
      barrier,
      expectedRecoveryRevisions,
      compositionOwnerId,
      displayedBarrier,
    ),
  );
}

// The person's Retry of a Clear that got no answer. It goes out under its own
// wire id, so the daemon's journal replays it if the first request landed.
export async function retryUnansweredClear(clientMutationId: string, targetRef: string): Promise<boolean> {
  const runtime = requireMutationRuntime();
  await runtime.start;
  const source = await runtime.storage.getRecovery(clientMutationId);
  if (!source || !isUnansweredClear(source)) return false;
  const { threadId, instanceId, method, payload, attachments, optimisticDisplay } = source;
  const intent = { targetRef, threadId, instanceId, method, payload, attachments, optimisticDisplay };
  const result = await dispatchRecoveryResend(runtime, clientMutationId, targetRef, () =>
    runtime.storage.resendRecoveryResult(clientMutationId, intent),
  );
  return result.status === "sent";
}

async function dispatchRecoveryResend(
  runtime: MutationRuntime,
  clientMutationId: string,
  targetRef: string,
  resend: () => Promise<MutationRecoveryResendResult>,
): Promise<MutationRecoveryResendResult> {
  // Registered around the write: the resent row is undelivered work, and a
  // fallback send must see it before the async refresh can.
  const result = await trackOutboxWrite(targetRef, resend, (outcome) =>
    outcome.status !== "sent"
      ? undefined
      : {
          clientMutationId: outcome.record.clientMutationId,
          undelivered: outcome.record.state !== "canceled",
        },
  );
  if (result.status !== "sent") return result;
  const { record } = result;
  // The resend mints a new row and removes the recovery row it came from, so
  // the old id is resolved: keep the new one (trackOutboxWrite registered it)
  // and drop the old, so a later settle of the new row or unreadable storage
  // does not strand the guard on a row that no longer exists. The siblings
  // the consumption retired went with it - a row deleted from storage has no
  // delivery left to owe.
  noteHandledMutation(clientMutationId);
  for (const retired of result.retiredIds) noteHandledMutation(retired);
  pinMutationRef(targetRef);
  notifyMutationPersistence([targetRef], { record, recoveryId: clientMutationId });
  handleDiscoveredMutations(runtime, [targetRef], "enqueue");
  // A resent row on the Send-resumes face parks like an ordinary send: drive the
  // resume it needs. Read after the write, which cannot have changed the face.
  if (sendResumesModel(targetRef)) void resumeFencedForSend(targetRef);
  return result;
}

export function setMutationStorageForTests(storage: MutationOutboxIndexedDB): void {
  if (mutationRuntime) throw new Error("setMutationStorageForTests must run before the mutation runtime starts");
  mutationStorageForTests = storage;
}

// Each host owns its provider instances. Removing its slot also detaches
// outstanding requests: they can still answer their callers, but cannot
// populate the next slot after credentials change or the store resets.
const modelListsByHost = new Map<string, { cached?: ModelListResponse; pending?: Promise<ModelListResponse> }>();

export function modelCatalogUpdatedHost(n: AnyNotification): string | undefined {
  if (n.method === "evener/auth/updated") return LOCAL_HOST;
  if (n.method === "evener/host/notification" && n.params.method === "evener/auth/updated") return n.params.host;
  return undefined;
}

// watchThread's own refcount/inflight bookkeeping - independent of
// refCounts/inflightHydrates above, so a watch and a real pane on the
// same ref never share (or fight over) one counter.
const watchRefCounts = new Map<string, number>();
const inflightWatchHydrates = new InflightHydrations();
// A generation changes whenever the last watcher releases. Late responses
// from that retired lifetime must not populate a new one.
const watchGenerations = new Map<string, number>();
// Per-ref "does any watcher want turns" flag (yd16 §4.2). Monotonic across a
// ref's watch lifetime: set true the first time any watchThread call asks for
// turns, never flipped back to false while watched, cleared only when the last
// watcher releases. Drives both the includeTurns read param and the
// lean-then-rich upgrade re-read in watchThread.
const watchIncludeTurns = new Map<string, boolean>();
// Whether the model currently in watchedThreads came from a rich read. This
// prevents a slower lean read from replacing a rich model that won the race,
// while still allowing a lean read to populate the store if its rich sibling
// was released before either response arrived.
const watchHydratedIncludeTurns = new Map<string, boolean>();

// heldSnapshot lets the server answer with HistoryChanges instead of a full
// re-read when nothing outside the client's window changed (spec "Reads":
// "Later completions of held items"). Sent whenever the request carries a
// held v6 model's identity - the server decides whether the read is
// daemon-served or daemonless; the client sends what it holds either way.
function threadReadParams(
  ref: string,
  client: AppwireClientLike,
  includeTurns: boolean,
  requestGeneration?: number,
  heldSnapshot?: SnapshotIdentity,
) {
  if (outlineProtocolEnabled(client) && !outlineReadsDisabled(ref))
    return outlineReadParams(ref, includeTurns, requestGeneration, heldSnapshot);
  return {
    includeTurns,
    itemsView: "full",
    itemLimit: TRANSCRIPT_ITEM_PAGE_SIZE,
    ...(requestGeneration !== undefined ? { requestGeneration } : {}),
    ...(heldSnapshot !== undefined && !outlineReadsDisabled(ref) ? { heldSnapshot } : {}),
  } as const;
}

// The heldSnapshot a pending hydration's thread/read carries: the base
// model's held history identity, when it has one with a recorded
// incarnation (a v6 model that has completed at least one latest-window
// read).
function heldSnapshotFor(baseModel: ThreadModel | undefined): SnapshotIdentity | undefined {
  const history = baseModel?.history;
  return history?.incarnation === undefined ? undefined : { incarnation: history.incarnation, length: history.length };
}

// A held snapshot whose length the kept update log no longer reaches (spec's
// "Below-floor update-log requests" follow-up) cannot be answered with the
// window alone - held items outside it may have changed with no way to tell
// - so the hub rejects it with TranscriptItemCursorStale rather than
// silently merging a bare window. shouldRetryWithoutHeldSnapshot, called
// from a thread/read catch block that already has `held` and `err` in
// scope, reports whether that is what happened and the caller should retry
// once with no held snapshot (for a full latest-window replacement). Both
// call sites inline that retry in their own nested try/catch (rather than
// wrapping transcript history recovery in the membership helper). The
// hydration owner retains all history and response-cut ordering authority.
function shouldRetryWithoutHeldSnapshot(held: SnapshotIdentity | undefined, err: unknown): boolean {
  return held !== undefined && isStaleCursorError(err);
}

// setThreadRepairing records the ref's latest latest-window read outcome for
// #4343's rebuilding status: true when the read answered the hub's
// transcriptIndexRebuilding discriminant, false when it answered anything
// else or succeeded. The rule is per-ref and per-read — the flag never
// outlives the read that set it — so the loading surface reading it stays
// honest through the whole repair-and-retry cycle, including the
// budget-exhausted transition to the history-failed diagnostic.
function setThreadRepairing(ref: string, repairing: boolean): void {
  threadsStore.setState((s) => {
    if (s.repairingRefs.has(ref) === repairing) return s;
    const next = new Set(s.repairingRefs);
    if (repairing) next.add(ref);
    else next.delete(ref);
    return { repairingRefs: next };
  });
}

// publishThreadRepairing is setThreadRepairing behind the same ownership fence
// publishThreadHydration and scheduleOwnedHydrationRetry use, plus what that
// fence cannot see across kinds: only the ref's CURRENT pending hydration,
// on the current client and ready epoch, whose read is the ref's newest of
// EITHER kind, may publish its repair outcome. A late resolution from an
// attempt a newer one superseded, from a lifetime its owner released (the
// releases retire its repair verdict or delete the pending entry), or from an
// older read of the other kind — still current in its own map — must not clear a flag a newer
// read set or recreate one a newer read already answered.
function publishThreadRepairing(
  kind: HydrationOwnerKind,
  ref: string,
  pending: PendingThreadHydration,
  repairing: boolean,
): void {
  const pendingHydrations = kind === "watched" ? pendingWatchedHydrations : pendingThreadHydrations;
  if (pending.repairingRetired) return;
  if (pendingHydrations.get(ref) !== pending) return;
  if (getWiredClient() !== pending.client || getReadyEpoch() !== pending.epoch) return;
  if ((threadReadSequences.get(ref) ?? 0) !== pending.readSequence) return;
  setThreadRepairing(ref, repairing);
}

// The repair flag never outlives its owners: the release that drops the ref's
// last holder of either kind clears it, because no read that could answer it
// honestly is still in flight — this release already fenced the pending
// entry a late read would need to publish one — and no owner remains to
// re-open the ref. A remaining holder of the other kind keeps the flag: their
// pane or card still renders the same in-flight repair.
function clearThreadRepairingIfUnowned(ref: string): void {
  if (canonicalThreadOwnerActive(ref)) return;
  if ((watchRefCounts.get(ref) ?? 0) > 0) return;
  setThreadRepairing(ref, false);
}

interface ThreadHydration {
  model: ThreadModel;
  response: ThreadReadResponse;
  heldSnapshotLength?: number;
  fixtureNotifications: ReceivedTranscriptUpdate[];
  // The source identity this read names for the ref, already filtered through
  // `liveBootGeneration`: a `daemonless` success is saved-history provenance
  // and names no source. The publication gates below adopt it, so a superseded
  // attempt's late response cannot re-adopt the daemon a replacement resync
  // already retired.
  sourceBootGeneration?: string;
}

// The two hydration lifecycles read a ref the same way and differ in these
// explicit places. A tracked read (a pane or background owner) always asks for
// turns, may run under a background AbortSignal with its own subscription
// lease, starts from the entry route's cached-unverified fence, and records a
// history failure on the entry repository. A watched read asks for turns only
// when a watcher wants them (lean watches omit them until an expanded card
// asks), has no signal, and records a history failure on the watched model.
type HydrationRead =
  | { kind: "thread"; signal?: AbortSignal; renewsOlderCursor?: boolean }
  | { kind: "watched"; includeTurns: boolean };

// The source identity a successful read, a live frame or a confirmed-absence
// failure establishes reaches this tab's activity store for the ref: the store
// that holds a delegate row must know whose daemon numbered its hold, or a
// replacement inherits a wait nothing can release. A token naming no owner
// adopts nothing, so an older peer's omission and the hub's `unknown-owner`
// refusal leave an established source's hold standing.
//
// A success carrying `daemonless` is saved-history provenance, not proof the
// daemon exited (docs/product/history-content.md): the hub fell back to
// recorded history, so the still-running source keeps its holds and the frames
// it publishes are not judged retired. `liveBootGeneration` is what reads that
// token; a *failed* read is the case that attests absence and calls here with
// the raw token.
//
// `heldBootGeneration` is what the ref's history already adopted. A token that
// generation IGNORES is a departed daemon's late frame — the reducer discards
// its content for the same reason — so it adopts nothing and retires nothing:
// the live source's holds are not a stale frame's to clear.
function adoptThreadSourceBootGeneration(
  client: AppwireClientLike,
  ref: string,
  bootGeneration: string | undefined,
  heldBootGeneration: string | undefined,
): void {
  if (retiresBootGeneration(heldBootGeneration, bootGeneration)) return;
  adoptSessionActivityBootGeneration(client, ref, bootGeneration);
}

// Whether the attempt that produced a read's outcome still owns the ref's
// hydration: its pending entry is the current one for its map, no newer
// history read of either kind has been issued since (`readSequence`, the only
// ordering that spans the tracked and watched maps), it read under the
// connection and ready generation still wired, and (tracked reads) the ref
// still has a canonical owner. Publication re-decides the same facts, and
// publishThreadRepairing already fences its verdict on the same sequence.
//
// An adoption that skipped them would let a superseded attempt re-adopt the
// daemon it was issued against — an initial read answering after a replacement
// resync already adopted the daemon that replaced it, or a watched rejection
// landing after the tracked read that published over it — and retire the
// replacement's holds. Nothing corrects that: an unchanged hold emits no
// update of its own.
function hydrationAttemptOwnsRef(ref: string, pending: PendingThreadHydration, tracked: boolean): boolean {
  if (pending.client !== getWiredClient() || pending.epoch !== getReadyEpoch()) return false;
  if ((threadReadSequences.get(ref) ?? 0) !== pending.readSequence) return false;
  if (!tracked) return pendingWatchedHydrations.get(ref) === pending;
  return pendingThreadHydrations.get(ref) === pending && canonicalThreadOwnerActive(ref);
}

// `daemonless` is the one token that needs the hub's word too. A peer too old
// to attest stamps it on every failed saved read, whether or not a daemon still
// runs the thread, and a forwarding layer passes that error through unchanged
// (`appwire.NormalizeForwardedHistoryError` demotes it where the forwarding is
// known, which is not here). Only `absenceAttested` turns the token into
// positive evidence that nobody owns the thread; an unqualified one names no
// source, so it adopts nothing and retires nothing. A numeric live-owner stamp
// ("2", "3@root") is evidence of a serving daemon on its own and still adopts;
// `unknown-owner` and an omission stay no-ops in `adoptBootGeneration`.
function readErrorBootGeneration(err: unknown): string | undefined {
  const attested =
    wireRejectionPayload(err, ErrorTranscriptHistoryFailed, "absenceAttested", (value) => value === true) === true;
  return wireRejectionPayload(err, ErrorTranscriptHistoryFailed, "bootGeneration", (value) => {
    if (typeof value !== "string") return undefined;
    if (value === DAEMONLESS_BOOT_GENERATION && !attested) return undefined;
    return value;
  });
}

// A pending Clear fences storage immediately. Retire displayed pages only
// when the Clear commits, even if a pane renders during the transaction.
function outlineWritesSuppressed(ref: string, access: "display" | "storage" = "storage"): boolean {
  const state = threadsStore.getState();
  return (
    (access === "storage" && state.clearInFlight !== undefined) || state.cacheLifetimes.get(ref)?.suppressed === true
  );
}

async function readThreadHydration(
  client: AppwireClientLike,
  ref: string,
  now: number,
  pending: PendingThreadHydration,
  read: HydrationRead,
): Promise<ThreadHydration> {
  const tracked = read.kind === "thread";
  const signal = tracked ? read.signal : undefined;
  const includeTurns = tracked || read.includeTurns;
  // Ownership without this attempt's pending marker: the commit re-checks it
  // after a deferred lookup, when the attempt may already be retired.
  const ownsRef = (): boolean => (tracked ? canonicalThreadOwnerActive(ref) : (watchRefCounts.get(ref) ?? 0) > 0);
  const stillOwned = (): boolean =>
    pending.client === getWiredClient() &&
    pending.epoch === getReadyEpoch() &&
    (tracked ? pendingThreadHydrations.get(ref) === pending : pendingWatchedHydrations.get(ref) === pending) &&
    ownsRef();
  let response: ThreadReadResponse;
  // A cached display is never a source baseline: the outline open below either
  // produces a fence-verified held snapshot or nothing at all.
  // A tracked refresh over a pruned or background-normalized display keeps its
  // base model for a terminal-failure diagnostic but must not continue that
  // history.
  const refreshDiscardsBase = tracked && needsBackgroundBodyRefresh(ref, pending.baseModel);
  const invalidated = pending.baseModel?.history?.invalidatedAtGeneration;
  let discardHeldHistory =
    refreshDiscardsBase || (invalidated !== undefined && (pending.requestGeneration ?? 0) <= invalidated);
  const unconfirmedPreview = pending.baseModel !== undefined && !displayConfirmedLive(pending.baseModel);
  if (unconfirmedPreview && (!outlineProtocolEnabled(client) || outlineReadsDisabled(ref))) {
    discardHeldHistory = true;
    closeOutlineSession(ref);
  }
  const ownerLease = syncThreadSubscription(ref, client);
  if (!ownerLease) throw new Error("Thread hydration has no subscription holder");
  // A background attempt gets its own lease so retirement can invalidate a
  // read deferred behind another membership transition without dropping the
  // canonical owner that still protects the final-release cut.
  const lease = signal ? acquireThreadSubscription(client, ref) : ownerLease;
  const releaseLease = () => lease.release();
  signal?.addEventListener("abort", releaseLease, { once: true });
  let held = discardHeldHistory || unconfirmedPreview ? undefined : heldSnapshotFor(pending.baseModel);
  // A hub answers an outline read that names what the client holds with the
  // changes alone, which carry no older cursor. The read that follows a refused
  // cursor names nothing, and so brings a window with a cursor of this hub. A
  // legacy full view always carries both.
  let renewsOlderCursor =
    tracked &&
    read.renewsOlderCursor === true &&
    held !== undefined &&
    invalidated === undefined &&
    outlineProtocolEnabled(client) &&
    !outlineReadsDisabled(ref);
  if (renewsOlderCursor) held = undefined;
  let poisonedOutline = false;
  let choosingBase = true;
  let waitingForAnswer = true;
  let openedOutline: Awaited<ReturnType<typeof openCachedOutline>>;
  let paintedPreview: ThreadModel | undefined;
  let timedOutPreview: ThreadModel | undefined;
  let cachedOpen: Promise<Awaited<ReturnType<typeof openCachedOutline>>> | undefined;
  // The pane holds paging and opening placement while a tracked cached open
  // runs: the rows it paints have no bodies yet, and geometry cannot tell that
  // first paint from a settled empty turn. A background open gates nothing.
  let openingToken: number | undefined;
  const settleOpening = (): void => {
    if (openingToken === undefined) return;
    settleLocalOpening(ref, openingToken);
    openingToken = undefined;
    releaseHeldBackgroundOverlay(ref);
  };
  const applyCachedOpen = (opened: Awaited<ReturnType<typeof openCachedOutline>>): void => {
    openedOutline = opened;
    const cached = opened?.model;
    if (!opened || cached === undefined || !stillOwned()) return;
    const state = threadsStore.getState();
    if (state.deletedRefs.has(ref) || outlineWritesSuppressed(ref)) return;
    const current = state.threads.get(ref);
    if (current !== displayedPreview) return;
    if (hasPrunedIdentityRows(cached)) {
      // A poisoned row is not a baseline: an empty delta would preserve its
      // holes. Keep its session and fence so this read's commit replaces the
      // bad row, and its model only as the terminal-failure base.
      poisonedOutline = true;
      discardHeldHistory = true;
      if (pending.baseModel === undefined) pending.baseModel = cached;
      if (!hasDisplayableItems(cached)) return;
    }
    let restored = cached;
    if (current !== undefined && !unconfirmedPreview) {
      if (!hasPrunedIdentityRows(current)) return;
      const currentIncarnation = current.history?.incarnation;
      const cachedIncarnation = cached.history?.incarnation;
      if (
        currentIncarnation !== undefined &&
        cachedIncarnation !== undefined &&
        currentIncarnation !== cachedIncarnation
      ) {
        return;
      }
      const heldOverlay = heldBackgroundOverlays.get(ref);
      heldBackgroundOverlays.delete(ref);
      restored = mergeCachedOutline(current, cached, heldOverlay);
    }
    if (tracked) putThreadModel(ref, restored);
    else putWatchedThreadModel(ref, restored);
    if (!discardHeldHistory && (pending.baseModel === undefined || unconfirmedPreview)) {
      pending.baseModel = restored;
      paintedPreview = restored;
      held = opened.heldSnapshot;
    }
    hydrateOmittedAskUser(ref, restored);
  };
  let displayedPreview: ThreadModel | undefined;
  if (outlineProtocolEnabled(client) && includeTurns) {
    const repair = pausedOutlineSession(ref);
    if (repair && !renewsOlderCursor) {
      // Replay the failed batch from the last committed cut the display still holds.
      // A hub that cannot page by position reaches the rows a trim left to the
      // disk copy only from the cursor of a full window.
      const { first } = outlineBounds(pending.baseModel?.history?.turns ?? []);
      const trimmed = comparePositions(repair.oldest, first) < 0;
      held =
        (!trimmed || pending.baseModel?.capabilities?.pageBefore) &&
        repair.cacheWritten &&
        held?.incarnation === repair.incarnation &&
        held.length >= repair.cacheSnapshotLength
          ? { incarnation: repair.incarnation, length: repair.cacheSnapshotLength }
          : undefined;
    }
    if (repair || held || renewsOlderCursor) {
      cachedOpen = outlineWriteFence(ref);
    } else if (!outlineReadsDisabled(ref) && !outlineWritesSuppressed(ref)) {
      const entry = tracked ? previewEntries.get(ref) : undefined;
      const preview = entry?.token === undefined ? undefined : entry.open;
      if (entry) {
        entry.token = undefined;
        entry.open = undefined;
        if (!entry.count) previewEntries.delete(ref);
      }
      if (tracked && ownsRef()) openingToken = beginLocalOpening(ref);
      displayedPreview = threadsStore.getState().threads.get(ref);
      const canPreviewLate = () =>
        tracked &&
        waitingForAnswer &&
        !signal?.aborted &&
        displayedPreview === undefined &&
        pending.baseModel === undefined &&
        !threadsStore.getState().threads.has(ref) &&
        hydrationAttemptOwnsRef(ref, pending, tracked) &&
        !outlineReadsDisabled(ref);
      const stillValid = () =>
        (choosingBase ? stillOwned() : canPreviewLate()) &&
        !threadsStore.getState().deletedRefs.has(ref) &&
        !outlineWritesSuppressed(ref);
      cachedOpen = openCachedOutline(client, ref, {
        preview,
        readerOpened: foregroundHolds(ref) > 0,
        stillValid,
        ...(tracked ? {} : { windowLimit: OUTLINE_ITEM_LIMIT }),
      });
      const opened = await waitForOutlineBase(cachedOpen);
      if (opened === "timeout") {
        if (preview && unconfirmedPreview && !discardHeldHistory) {
          timedOutPreview = pending.baseModel;
        } else if (canPreviewLate()) {
          // The wire base is fixed. A verified late hit can still fill a blank
          // pane until the source answers, without authorizing a delta.
          void cachedOpen
            .catch(() => undefined)
            .then((late) => {
              if (!late?.model || !stillValid() || !hasDisplayableItems(late.model)) return;
              timedOutPreview = late.model;
              putThreadModel(ref, late.model);
              hydrateOmittedAskUser(ref, late.model);
            });
        }
      } else applyCachedOpen(opened);
      choosingBase = false;
      settleOpening();
    }
    if (unconfirmedPreview && !held) discardHeldHistory = true;
  }
  const canIssue = () => !signal?.aborted && stillOwned() && !threadsStore.getState().deletedRefs.has(ref);
  let params = threadReadParams(ref, client, includeTurns, pending.requestGeneration, held);
  try {
    if (!canIssue()) {
      // Clear retires a lookup synchronously and re-arms it at commit or abort.
      // Keep its mounted waiters on that owner rather than issuing a retry.
      if (clearHydrationDemands.get(read.kind)?.get(ref) === hydrationOwnerGeneration(read.kind, ref) && ownsRef()) {
        openOwnedHydration(read.kind, ref);
      }
      throw new Error("Thread hydration attempt was retired");
    }
    try {
      response = await readThreadForgettingConfirmed(ref, lease, params);
    } catch (err) {
      if (signal?.aborted) throw err;
      const outlineUnsupported = isOutlineUnsupportedError(err);
      if (!outlineUnsupported && !shouldRetryWithoutHeldSnapshot(held, err)) throw err;
      // Logical retirement removes this operation before its issued request's
      // physical slot settles. Its still-live signal cannot authorize a retry.
      if (!canIssue()) throw err;
      // The serving peer cannot answer an outline view. Stay in the legacy
      // full view for this ref, in this and every later read.
      if (outlineUnsupported) noteOutlineUnsupported(ref);
      params = threadReadParams(ref, client, includeTurns, pending.requestGeneration, undefined);
      response = await readThreadForgettingConfirmed(ref, lease, params);
      discardHeldHistory = true;
    }
  } catch (err) {
    if (signal?.aborted) throw err;
    // thread/read is answered from the daemon's in-memory snapshot, so a
    // rejection here is a transport failure, not a slow file read and not a
    // lost claim. Ask this ref's owner generation to read again.
    markThreadDeletedIfFenced(ref, err);
    // #4343: a typed "index rebuilding" answer is a retryable state — record
    // it for the loading surface (set on this code, cleared by any other
    // outcome of this attempt's read, the success path below included; the
    // publishThreadRepairing fence drops a superseded attempt's late say).
    // A lean watched read publishes only an explicit rebuilding answer it
    // received itself: its ordinary rejection says nothing about the
    // transcript index, so it must not replace a tracked read's repair status
    // (the rejection-side twin of the success gate below).
    if (includeTurns || isTranscriptIndexRebuildingError(err)) {
      publishThreadRepairing(read.kind, ref, pending, isTranscriptIndexRebuildingError(err));
    }
    // A structured "history failed" response is not a transport hiccup: the
    // spec says the client shows one visible diagnostic and waits for a later
    // read to succeed, never auto-retrying in a loop. Applied only against
    // this hydration's own base model (superseded generations are ignored by
    // applyHistoryReadFailure itself).
    // A cold read has no wire baseline. Its terminal diagnostic belongs on the
    // preview this reader can actually see, including a late cache hit.
    if (isTranscriptHistoryFailedError(err) && pending.baseModel === undefined && cachedOpen !== undefined) {
      const late = await cachedOpen.catch(() => undefined);
      const state = threadsStore.getState();
      if (
        hydrationAttemptOwnsRef(ref, pending, tracked) &&
        !state.deletedRefs.has(ref) &&
        !outlineWritesSuppressed(ref)
      ) {
        pending.baseModel ??= (tracked ? state.threads : state.watchedThreads).get(ref);
        if (!pending.baseModel && late?.cached) pending.baseModel = cachedModel(late.cached, now);
      }
    }
    if (isTranscriptHistoryFailedError(err) && pending.baseModel) {
      const ownsAttempt = hydrationAttemptOwnsRef(ref, pending, tracked);
      // A rejection from a superseded attempt may change no activity: the
      // replacement's resync already adopted the source now serving the ref,
      // and this read's own token names the daemon it was issued against.
      if (ownsAttempt) {
        adoptThreadSourceBootGeneration(
          client,
          ref,
          readErrorBootGeneration(err),
          pending.baseModel.history?.bootGeneration,
        );
      }
      const failedModel = applyHistoryReadFailure(pending.baseModel, errorText(err), pending.requestGeneration ?? 0);
      if (!tracked) {
        putWatchedThreadModel(ref, failedModel);
      } else {
        putThreadModel(ref, failedModel);
      }
      const pendingHydrations = tracked ? pendingThreadHydrations : pendingWatchedHydrations;
      if (
        pending.client === getWiredClient() &&
        pending.epoch === getReadyEpoch() &&
        pendingHydrations.get(ref) === pending &&
        failedModel.history?.failed !== undefined
      ) {
        settleOwnedHydration(read.kind, ref, failedModel);
      }
    } else {
      scheduleOwnedHydrationRetry(read.kind, ref, pending);
    }
    throw err;
  } finally {
    waitingForAnswer = false;
    signal?.removeEventListener("abort", releaseLease);
    if (lease !== ownerLease) lease.release();
    settleOpening();
  }
  // A window of a record that grew cannot tell which held rows outside it
  // changed. The changes come first, over the rows on screen; the cursor stays
  // refused, so the demand that is left asks for it again.
  const heldHistory = pending.baseModel?.history;
  if (
    renewsOlderCursor &&
    heldHistory !== undefined &&
    !historyFallback(response) &&
    readDisposition(heldHistory, response) === "merge" &&
    (response.snapshot?.length ?? 0) > heldHistory.length
  ) {
    if (!canIssue()) throw new Error("Thread hydration attempt was retired");
    renewsOlderCursor = false;
    params = threadReadParams(ref, client, includeTurns, pending.requestGeneration, heldSnapshotFor(pending.baseModel));
    response = await readThreadForgettingConfirmed(ref, ownerLease, params);
  }
  // A delta that no longer answers the history this client holds is a stale
  // reply, not a page. Re-read without a held snapshot so the session is
  // resynchronized instead of staying behind the source.
  if (outlineProtocolEnabled(client) && outlineDeltaDiscarded(pending.baseModel?.history, response)) {
    if (!canIssue()) throw new Error("Thread hydration attempt was retired");
    params = threadReadParams(ref, client, includeTurns, pending.requestGeneration, undefined);
    response = await readThreadForgettingConfirmed(ref, ownerLease, params);
    discardHeldHistory = true;
  }
  if (signal?.aborted) throw new Error("Thread hydration attempt was retired");
  // The read succeeded: any repairing status from this attempt's earlier
  // read is over — a superseded attempt leaves the newer one's say standing.
  // Only a history-requesting read observed the index: a lean watch the hub
  // can answer without touching it saw nothing about the repair, so its
  // success must not clear a status a tracked read owns.
  if (includeTurns) publishThreadRepairing(read.kind, ref, pending, false);
  // A retry that dropped the held snapshot asked for, and must be treated
  // as, a full latest-window replacement: applyReadResponse would still
  // merge it (same incarnation/epoch, length >= held's), leaving every held
  // item outside the fresh window exactly as stale as it was -- precisely
  // the items TranscriptItemCursorStale exists to protect, since the window
  // alone cannot answer for them. hydrateThread discards the held history
  // instead, matching the hub's intent.
  // The hub only sets OlderCursor/Snapshot inside IncludeTurns, so a lean
  // watched read never asked for history: its absent cursor is not a
  // source-named end of older history (#5585).
  const frontier = includeTurns ? frontierFromCursor(response) : "unknown";
  // A pending fence cannot authorize a held snapshot, but a compatible saved
  // fallback still adds to the intact rows already on screen.
  const previewIncarnation = timedOutPreview?.history?.incarnation;
  const preserveFallback =
    historyFallback(response) &&
    (poisonedOutline ||
      refreshDiscardsBase ||
      (previewIncarnation !== undefined && previewIncarnation === response.snapshot?.incarnation));
  if (pending.baseModel) pending.baseModel = withHeldBackRows(pending.baseModel, ref, pending);
  const base = pending.baseModel ?? (preserveFallback ? timedOutPreview : undefined);
  const model =
    (!discardHeldHistory || preserveFallback) && (!paintedPreview || response.deltaOnly) && base?.history !== undefined
      ? tracked && !preserveFallback
        ? applyCacheGapRule(
            ref,
            base,
            response,
            now,
            threadsStore.getState().cacheLifetimes.get(ref),
            threadsStore.getState().threads.get(ref),
          )
        : applyReadResponse(base, response, now, frontier)
      : withHeldWaitingInput(hydrateThread(response, ref, now, frontier), base);
  // The response cut retires the buffered input its snapshot contains
  // (applyHydrationResponseCut). The entry repository also
  // receives this input, but only comparable versions may supersede the read:
  // recorded item/turn versions can preserve newer content outside its window,
  // and a higher queue revision can supersede its queue. Missing overlay slots
  // can be enriched under recorded coverage, never replacing response-owned
  // overlay slots or replaying their already-represented deltas.
  const fixtureNotifications = pending.notifications.slice();
  const cutModel = withoutResolvedEscalations(ref, pending, model);
  const heldSnapshotLength = params.heldSnapshot?.length;
  if (outlineProtocolEnabled(client) && stillOwned() && !isDiscardedReadResult(pending, cutModel)) {
    // A superseded reply must not replace the cache or retire a reader's page.
    // Check the attempt now: a successful publication can retire it before
    // the durable write gets its fence, while the ref still has an owner.
    void commitOutlineRead({
      client,
      ref,
      model: cutModel,
      response,
      heldSnapshotLength,
      renewsOlderCursor: renewsOlderCursor && !discardHeldHistory,
      ...(openedOutline?.fence === undefined ? {} : { fence: openedOutline.fence }),
      ...(cachedOpen === undefined ? {} : { pendingOpen: cachedOpen.catch(() => undefined) }),
      ...(openedOutline?.session === undefined
        ? {}
        : { cachedKey: openedOutline.session.cacheKey, requestedRefs: openedOutline.session.requestedRefs }),
      stillValid: () => ownsRef() && !threadsStore.getState().deletedRefs.has(ref) && !outlineWritesSuppressed(ref),
    });
  }
  applyHydrationResponseCut(pending, ref, cutModel);
  // The read names the source that served it, and a `daemonless` answer names
  // none (saved-history provenance, not proof the daemon exited). Adopting it
  // is the publication gates' call, not this attempt's: only an attempt that
  // still owns the ref may change its activity, or a superseded initial read
  // returning after a replacement resync would re-adopt the departed daemon
  // and retire the replacement's holds.
  const sourceBootGeneration = liveBootGeneration(response.bootGeneration);
  return {
    model:
      !discardHeldHistory &&
      paintedPreview?.history &&
      readDisposition(paintedPreview.history, response) === "merge" &&
      (historyFallback(response) || response.snapshot?.length === paintedPreview.history.length)
        ? applyReadModel(paintedPreview, cutModel, response.changes)
        : cutModel,
    response,
    heldSnapshotLength,
    fixtureNotifications,
    sourceBootGeneration,
  };
}

// The one place a rejection is checked for the hub's durable deletion fence
// (data.mutationOutcome === "targetDeleted" - cmd/evener-hub/app_sources.go's
// deletionFenceError) and recorded into `deletedRefs`, which Session.tsx
// reads to tell a genuinely gone ref apart from one merely slow to hydrate.
// The fence never clears, so this rejection is terminal for the ref's
// hydration lifecycle: scheduleOwnedHydrationRetry below reads the flag this
// sets and retires the lifecycle (settling any owner awaiting a first model
// and cancelling its retry) instead of arming another read, and
// ensureThread/watchThread's loops return on it. Recording the flag here is
// what lets all three paths agree on one terminal deleted state. The cache
// work the fence owes (spec, "The write seam") is delegated, never
// duplicated: markCacheSessionsDeleted is exactly the effect set a
// read-proven deletion owes the cache — join deletedRefs, cancel the
// pending write, delete the record, propagate — and its idempotence IS the
// retry contract: a later firing retries the delete a storage fault
// aborted, instead of this hook growing a second copy of those lines.
function markThreadDeletedIfFenced(ref: string, err: unknown): void {
  if (mutationErrorData(err)?.mutationOutcome !== "targetDeleted") return;
  releaseSubagentRows(ref);
  discardCanceledMutations(ref);
  markCacheSessionsDeleted([ref]);
}

// The removal half of a canceled row's lifecycle
// (docs/design/stop-cancellation-outbox.md §6): when the thread is cleared or
// the hub proves it deleted, its canceled rows leave with it. Best-effort —
// a storage failure keeps the rows visible for an explicit Retry, and the
// next clear/delete retries the removal.
function discardCanceledMutations(targetRef: string): Promise<void> {
  const runtime = getMutationRuntime();
  if (!runtime) return Promise.resolve();
  return runtime.storage
    .discardCanceled(targetRef)
    .then(() => {
      if (!isCurrentMutationRuntime(runtime)) return;
      // Rows left the outbox: in-flight reads for the ref are stale, whether or
      // not any of their ids was registered here.
      noteMutationStateChange(targetRef);
      // Every successful discard notifies, a zero count included: zero says
      // what THIS tab's write removed, never what another tab may have
      // removed from under this tab's cached projection - and the notify is
      // what refreshes that projection. The pin refresh follows for the same
      // reason: the discard may have removed the ref's last durable row, and
      // a stale pin keeps releaseThread from dropping the model.
      notifyMutationPersistence([targetRef]);
      // Fired, not awaited - the clear's publication must not wait on it -
      // but its rejection stays inside this best-effort envelope: the reads
      // it performs can fail (a timeout, a VersionError, a retired
      // connection) after the discard already committed.
      void refreshMutationPins(runtime, [targetRef]).catch(() => {});
    })
    .catch(() => {});
}

// The cancellation write every Stop path makes before its stop action
// (stop-cancellation-outbox §4): forceStop/shutdown carry no interrupt
// record, so this standalone write is their cancel moment. A failure of a
// real store's write throws, aborting the stop before the daemon is touched.
// No store at all (IndexedDB unavailable to this tab) is different: there
// are no durable rows to cancel and this tab can neither resurrect nor
// reopen any, so the rule has nothing to protect and the stop proceeds.
async function cancelUnattemptedMutations(ref: string): Promise<void> {
  const runtime = getMutationRuntime();
  if (!runtime) return;
  await runtime.start;
  const canceled = await runtime.storage.cancelUnattempted(ref);
  // Rows were canceled in the outbox: in-flight reads for the ref are stale,
  // whether or not their ids were registered here.
  noteMutationStateChange(ref);
  // The write named the ids it canceled, so they are provably undelivered no
  // more: leaving them would fail a later send closed for a row that never
  // reached the daemon. Only a cancel path that cannot name its rows may leave
  // them for the next successful read.
  for (const clientMutationId of canceled) noteHandledMutation(clientMutationId);
  // Notify on every successful write, zero canceled rows included: zero is
  // exactly what this tab sees when a sibling tab's Stop already canceled the
  // rows, and cancelUnattempted is a raw storage write — it announces nothing
  // over the BroadcastChannel and schedules no discovery — so this notify is
  // the only thing that refreshes this tab's projection and pins now rather
  // than at the next discovery scan. The discard paths carry the same
  // zero-included rule.
  notifyMutationPersistence([ref]);
}

// While the model serves a saved fallback, its live cursor names a different
// projection: paging with it would be rejected as stale. The saved view pages
// cursor-free from the oldest held row instead, and the live continuation is
// left untouched for recovery.
function savedFallbackPageParams(
  model: ThreadModel,
  ref: string,
  gapBefore?: ThreadItemPosition,
): { ref: string; itemsView: "full"; itemLimit: number; before: ThreadItemPosition } | undefined {
  if (!historyFallback(model.servingFacts)) return undefined;
  const before = gapBefore ?? oldestConnectedPosition(model);
  if (before === undefined) return undefined;
  return { ref, itemsView: "full", itemLimit: TRANSCRIPT_ITEM_PAGE_SIZE, before };
}

function olderItemsParams(
  ref: string,
  cursor: string | undefined,
  client: AppwireClientLike,
  before?: ThreadItemPosition,
) {
  const edge = { ref, ...(cursor ? { cursor } : {}), ...(before ? { before } : {}) };
  if (outlineProtocolEnabled(client) && !outlineReadsDisabled(ref)) {
    return { ...edge, itemsView: "outline", itemLimit: OUTLINE_ITEM_LIMIT } as const;
  }
  return { ...edge, itemsView: "full", itemLimit: TRANSCRIPT_ITEM_PAGE_SIZE } as const;
}

function attachmentBlob(attachment: InputAttachment): Blob {
  if (attachment.data === undefined) throw new Error("attachment bytes are not hydrated");
  return new Blob([base64ToBytes(attachment.data)], { type: attachment.mediaType });
}

// The durable form of a composer composition's attachments: one staging per
// attachment, carrying the bytes a picker produced (or the legacy caller's
// base64, decoded once) and the identifying metadata the dehydrated payload
// names. The hash is measured from the bytes this record actually holds, so a
// restore can pair a tile with bytes it already has.
async function durableAttachments(attachments?: readonly InputAttachment[]): Promise<MutationAttachment[]> {
  return Promise.all(
    (attachments ?? []).map(async (attachment) => {
      const withBlob = attachment as WebInputAttachment;
      const blob = withBlob.blob ?? attachmentBlob(attachment);
      // A recovery autosave hands back the composition it restored, hash
      // included; re-reading and re-hashing an unchanged Blob there would only
      // spend the press's window. Base64 bytes hash synchronously for the same
      // reason.
      const contentSha =
        attachment.contentSha ??
        (withBlob.blob === undefined && attachment.data !== undefined
          ? computeBase64Digest(attachment.data)
          : await computeBlobDigest(blob));
      return {
        presentationId: attachment.attachmentRefId ?? createSecureUUID(),
        marker: attachment.marker,
        kind: attachment.kind ?? "image",
        name: attachment.name ?? "attachment",
        mediaType: attachment.mediaType,
        size: attachment.size ?? blob.size,
        contentSha,
        blob,
      };
    }),
  );
}

// The durable outbox holds the payload without bytes; each placeholder names
// the staging hydration reads the bytes from. Names come from the caller's own
// attachment so an unnamed image stays unnamed on the wire.
function dehydratedAttachmentRefs(
  durable: readonly MutationAttachment[],
  attachments?: readonly InputAttachment[],
): InputAttachment[] {
  return durable.map((attachment, index) => ({
    marker: attachment.marker,
    kind: attachment.kind,
    mediaType: attachment.mediaType,
    ...(attachments?.[index]?.name === undefined ? {} : { name: attachments[index].name }),
    size: attachment.size,
    contentSha: attachment.contentSha,
    attachmentRefId: attachment.presentationId,
  }));
}

// A queue preview's image, as the promoted row's own attachment. A preview
// served from an attachment takes the bytes this page served its URL from as a
// staged attachment beside it (see promoteQueuedAsSteer), so the item carries
// the attachment's identity; an inline data URL's bytes ride the item itself.
// After a reload the cache starts empty, and a served preview with no staged
// bytes resolves nothing until the daemon publishes the promoted turn.
function previewImageRef(image: PendingMessageImage, marker: number): InputAttachment {
  const comma = image.src.startsWith("data:") ? image.src.indexOf(",") : -1;
  const header = comma < 0 ? "" : image.src.slice(5, comma);
  const [mediaType = "", ...parameters] = header.split(";");
  const inline = comma >= 0 && parameters.includes("base64");
  return {
    marker,
    kind: "image",
    mediaType: mediaType || "image/png",
    ...(image.name === undefined ? {} : { name: image.name }),
    ...(inline
      ? { data: image.src.slice(comma + 1) }
      : {
          ...(image.attachmentRefId === undefined ? {} : { attachmentRefId: image.attachmentRefId }),
          ...(image.contentSha === undefined ? {} : { contentSha: image.contentSha }),
        }),
  };
}

function trackedThreadModel(ref: string): ThreadModel | undefined {
  const state = threadsStore.getState();
  return state.threads.get(ref) ?? state.watchedThreads.get(ref);
}

function threadInstanceID(model: ThreadModel | undefined): string | undefined {
  return model?.instanceId ?? model?.threadId;
}

// The click's own Stop capture, requested before any await in the click's
// handler. The composer's intent now hashes the staged Blobs asynchronously,
// and a Stop pressed inside that hashing window must still land inside the
// enqueue's cancel comparison: reading the epoch later would see the
// post-Stop value and commit the row born un-canceled, where it would then
// dispatch after the Stop.
function captureComposerStopBarrier(ref: string): Promise<number> | undefined {
  const captured = getMutationRuntime()?.storage.readStopEpoch(ref);
  // The capture is taken before the enqueue knows whether it will be admitted
  // (a fence refusal, a not-ready client, no storage), so a refused click never
  // awaits this read. Attaching a handler now keeps that read's own rejection -
  // a superseded open, a storage timeout - from surfacing as an unhandled
  // rejection, while the promise handed to the write still rejects for the
  // enqueue that does await it.
  captured?.catch(() => {});
  return captured;
}

// Resolves to the id of the durable row it wrote; a send that went out directly
// has none.
async function sendMutationIntent(intent: MutationIntent, stopBarrier?: Promise<number>): Promise<string | undefined> {
  // The recovery fence is enforced at the shared admission every durable
  // action funnels through (enqueueMutationIntent's central check), so the
  // alternate send paths - the palette's slash fallthrough, the ask dock's
  // batch send, a failed turn's Retry - hear the same refusal the surfaces
  // render, with nothing parked behind it.
  //
  // The Send-resumes face is the one shape the fence admits: its send parks
  // (no RPC leaves while the obligation stands). After the durable write the
  // store runs the resume the standalone button used to, and the deferred
  // dispatch tails drain the parked row once the resume reconciles. The face
  // is read AFTER the write: a hydration that landed while the write was in
  // flight is the snapshot the admission saw, and re-reading here keeps the
  // drive from being skipped (or spuriously started) across that window.
  // Mark the composer's shared per-session submission guard for every ordinary
  // send path, not only the ones wrapped by submitWithPendingTracking: the
  // command palette's slash fallthrough and the ask dock call send() directly.
  // The marker must exist before the durable enqueue, because Retry can look
  // at an empty projection while that write is still in flight. A submission
  // the composer already marked owns the marker, so this call does not end it.
  const release = markInputSubmission(intent.targetRef);
  try {
    const record = await enqueueMutationIntent(intent, undefined, "enqueue", stopBarrier);
    if (sendResumesModel(intent.targetRef)) void resumeFencedForSend(intent.targetRef);
    return record?.clientMutationId;
  } finally {
    release();
  }
}

// Returns the release for a submission marker this call owns, or a no-op when
// an enclosing submission (submitWithPendingTracking, or Retry's own begin)
// already holds the ref's shared guard.
function markInputSubmission(ref: string): () => void {
  if (!beginSharedSubmission(ref)) return () => {};
  return () => endSharedSubmission(ref);
}

interface ComposerSubmission {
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

/** Mentions a durable record may carry. File mention identity is
 * editing-layer only: composerText already spells the inclusion, and the
 * contract restores a queued or recovered row's file mention as ordinary
 * text, so a durable row keeps skill and command identities but never a
 * pill. */
function durableComposerMentions(mentions?: readonly ComposerMention[]): readonly ComposerMention[] | undefined {
  return mentions?.filter((mention) => mention.kind !== "file");
}

async function composerMutationIntent(
  ref: string,
  route: ComposerMutationRoute,
  {
    text,
    attachments,
    skillNames,
    commandNames,
    mentions,
    adoptedImageMarkers,
    adoptedImageRanges,
  }: ComposerSubmission,
  compositionOwnerId?: string,
): Promise<MutationIntent> {
  const createdAt = Date.now();
  const model = trackedThreadModel(ref);
  // The store-side half of the skillInput gate (Task 12 gates the hub's
  // forwarding the same way): a target that does not advertise the
  // capability never receives a request carrying a selection, so no queue
  // entry, journal payload, or turn is created for it. An absent capability
  // reads exactly like a false one - an older daemon never sends it.
  // The gate measures what the request will actually carry: the dehydrated builder
  // canonicalizes (trims, drops empties and duplicates), so a whitespace-only
  // or empty-name list would send zero skill items and must not be refused.
  if (canonicalSkillNames(skillNames).length > 0 && model?.capabilities?.skillInput !== true) {
    throw new Error("skill selections are not supported on this target");
  }
  if (canonicalSkillNames(commandNames).length > 0 && model?.capabilities?.commandInput !== true) {
    throw new Error("command selections are not supported on this target");
  }
  // The file half of the same capability gate: the daemon materializes files
  // only when the target advertises it, so a payload carrying one is refused
  // here rather than journaled as a request the target cannot serve.
  if (
    (attachments ?? []).some((attachment) => (attachment.kind ?? "image") === "file") &&
    model?.capabilities?.fileInput !== true
  ) {
    throw new Error("file attachments are not supported on this target");
  }
  // Translated HERE, at the submit boundary. The untranslated text rides along
  // as composerText so a record that fails and lands in recovery can be
  // restored into a composer with its marker anchors intact - the tiles remove
  // those anchors, and prose is not one.
  const durable = await durableAttachments(attachments);
  const refs = dehydratedAttachmentRefs(durable, attachments);
  const input = buildDehydratedComposerInput(text, refs, skillNames, commandNames, mentions);
  const expectedInstanceId = threadInstanceID(model);
  const base = {
    targetRef: ref,
    threadId: model?.threadId,
    // The enqueue-time instance identity, persisted beside the thread id so
    // cleanup and Retry can compare the fused identity (instanceId ??
    // threadId) the fence uses — see discardCanceledOfInstance.
    instanceId: model?.instanceId,
    createdAt,
    attachments: durable,
    composerText: text,
    composerMentions: durableComposerMentions(mentions),
    // The missing-reference provenance rides the row: a record that restores
    // the text but not this fact would send the adopted anchor as prose, and
    // a number list alone would mark an identical literal beside it too.
    ...(adoptedImageMarkers?.length ? { adoptedImageMarkers: [...adoptedImageMarkers] } : {}),
    ...(adoptedImageRanges?.length ? { adoptedImageRanges: adoptedImageRanges.map((range) => ({ ...range })) } : {}),
    // The acting composer pane's seat, so a refusal's bounced row restores
    // into the pane that wrote it and no other.
    compositionOwnerId,
  };
  if (route === "send") {
    return {
      ...base,
      method: COMPOSER_METHODS.send,
      payload: { ref, expectedInstanceId, input },
      optimisticDisplay: { method: COMPOSER_METHODS.send, input },
    };
  }
  if (route === "queue" || route === "steer") {
    const method = COMPOSER_METHODS[route];
    return {
      ...base,
      method,
      payload: { ref, expectedInstanceId, input },
      optimisticDisplay: { method, input },
    };
  }
  // Drain's precondition is the queue revision it is swapping against, not a
  // turn: draining is destructive, so a queue that changed since the user saw
  // it must be rejected rather than swallowed into a steer they did not intend.
  const expectedQueueRevision = model?.queue?.revision ?? 0;
  return {
    ...base,
    method: COMPOSER_METHODS.drain,
    payload: { ref, expectedInstanceId, expectedQueueRevision, input },
    optimisticDisplay: { method: COMPOSER_METHODS.drain, input },
  };
}

// The pending-turns projection's synchronous view of a ref's durable outbox,
// published by pendingTurnsStore.ts at its own module load. Deliberately NOT
// read through the projection module: threads.ts cannot import it (it imports
// this one), so the projection registers its read here instead. The composer's
// blockedMutations selector and this read see the same durable rows; routing
// the store-wide predicate through it is what gives the press, enqueue and
// dispatch paths the delivery-uncertain signal the render already had.
//
// Failing closed: until a projection is installed the read answers "uncertain",
// so the carve-out never folds a resume ahead of rows nobody has reconciled.
// The projection is installed wherever a session pane is (Session/Composer
// import it), and every caller of the predicate acts on a loaded session.
interface ResumeOnlyProjection {
  // Whether `ref`'s durable outbox has been read and published into the
  // projection. An installed projection whose first durable read for the ref
  // has not resolved yet still holds an EMPTY outbox for it - the same map a
  // ref with no rows holds - so a predicate that read only hasBlockedUnknown/
  // hasQueuedNonSend would report "no uncertainty" through exactly the window
  // between hydration and the refresh completing, where an unreconciled
  // blockedUnknown row can sit. Both reads below therefore fail closed until
  // this is true, per ref.
  isLoaded(ref: string): boolean;
  hasBlockedUnknown(ref: string): boolean;
  // Queued non-turn/start rows (still "submitting", attempted or not): a
  // turn/start queued behind one starves at the target's FIFO, so a ref holding
  // one is not foldable.
  hasQueuedNonSend(ref: string): boolean;
  // Retry's pending-owner input, read at activation: the reconciled entries
  // for `ref`. The shared eligibility decision applies ownPendingTurnInput,
  // and threads.ts cannot import the pending-turns store back without a cycle,
  // so it registers the read here beside the fence's own. Readiness is the
  // threads store's own reactive `pendingProjectionLoadedRefs` copy.
  pendingTurnEntries(ref: string): readonly PendingTurnEntry[];
  // The same per-session submission guard ordinary Send/press uses
  // (submittingRefs through pendingTurnsStore). Retry begins and ends one
  // submission through it, so an ordinary send whose durable enqueue is still
  // in flight blocks Retry, and Retry's own window blocks a second send.
  beginSubmission(ref: string): boolean;
  endSubmission(ref: string): void;
}
let resumeOnlyProjection: ResumeOnlyProjection | null = null;

export function installResumeOnlyProjection(projection: ResumeOnlyProjection): void {
  resumeOnlyProjection = projection;
}

// The pending-turns projection publishes a ref's durable-read readiness here
// at the same moment it records it for the fence's own predicate: one
// authority, a reactive copy for consumers. A transition notifies subscribers,
// so a mounted Retry action re-renders unloaded -> loaded (or back) rather than
// reading a stale plain Set.
export function setPendingProjectionLoaded(ref: string, loaded: boolean): void {
  threadsStore.setState((state) => {
    if (state.pendingProjectionLoadedRefs.has(ref) === loaded) return {};
    const pendingProjectionLoadedRefs = new Set(state.pendingProjectionLoadedRefs);
    if (loaded) pendingProjectionLoadedRefs.add(ref);
    else pendingProjectionLoadedRefs.delete(ref);
    return { pendingProjectionLoadedRefs };
  });
}

// Whether ref's durable outbox holds delivery-uncertain (blockedUnknown) rows,
// as the pending-turns projection last published them. True when no projection
// is installed OR the ref's own durable outbox has not loaded yet (failing
// closed - an installed-but-unrefreshed projection holds an empty outbox for
// every ref). Exported so a surface that reasons about the fence can ask the
// same question the store-wide predicate does.
export function hasBlockedUnknown(ref: string): boolean {
  return (
    resumeOnlyProjection === null || !resumeOnlyProjection.isLoaded(ref) || resumeOnlyProjection.hasBlockedUnknown(ref)
  );
}

// Whether ref's durable outbox holds a queued non-turn/start row (still
// "submitting", attempted or not), as the pending-turns projection last
// published them. True when no projection is installed OR the ref's own
// durable outbox has not loaded yet (failing closed). Exported so a surface
// that reasons about the fence can ask the same question the store-wide
// predicate does.
export function hasQueuedNonSend(ref: string): boolean {
  return (
    resumeOnlyProjection === null || !resumeOnlyProjection.isLoaded(ref) || resumeOnlyProjection.hasQueuedNonSend(ref)
  );
}

// The pending owner's inputs for Retry's shared decision, read at activation
// rather than trusted from the render that disabled (or enabled) the button.
// A ref whose durable pending read has not resolved is UNKNOWN, not empty:
// activation fails closed through the gate's not-ready reason, exactly as the
// rendered action stays disabled. No installed projection is likewise unknown
// (and has no entries to offer).
function retryPendingInputNow(ref: string): {
  pendingMutations: readonly PendingTurnEntry[] | null;
  pendingMutationsReady: boolean;
} {
  const projection = resumeOnlyProjection;
  return {
    pendingMutations: projection?.pendingTurnEntries(ref) ?? null,
    // No installed projection is unknown, not empty, exactly as before the
    // shared decision.
    pendingMutationsReady: projection !== null && threadsStore.getState().pendingProjectionLoadedRefs.has(ref),
  };
}

// Retry's share of the composer's per-session submission guard. The pending
// store owns `submittingRefs`; no projection installed means no shared owner
// can certify the window, so Retry fails closed.
function beginSharedSubmission(ref: string): boolean {
  return resumeOnlyProjection?.beginSubmission(ref) ?? false;
}

function endSharedSubmission(ref: string): void {
  resumeOnlyProjection?.endSubmission(ref);
}

// isResumeOnly over the store's current model for ref: the ADMISSION
// predicate the press (liveControls) and enqueue (enqueueMutationIntent) paths
// share. Unlike isResumeOnly it reads the delivery-uncertain signal
// itself, from the pending-turns projection (hasBlockedUnknown), and the
// queued-non-send signal (hasQueuedNonSend), so a direct caller that bypassed
// the composer's own reads - the palette's slash fallthrough, the ask dock's
// batch send, a failed turn's Retry - still keeps the fence while blockedUnknown
// rows or a queued non-send row stand. It can also read the store's own
// in-flight Stop (stoppingRefs). Dispatch reads its sibling instead:
// resumeOnlyDispatchable omits the queued-non-send clause because at
// dispatch the named head record may itself be the send, with no non-send row
// ahead of it (currentDispatchClient).
export function resumeOnlyModel(ref: string): boolean {
  const model = threadsStore.getState().threads.get(ref);
  return model !== undefined && isResumeOnly(model, localFenceSignals(ref));
}

// The store's client-side fence signals, read once from the current state: the
// delivery-uncertain rows, the in-flight Stop, the queued non-send row, and the
// mutation-recency mark. resumeOnlyModel, sendResumesModel and
// sendDrivenModel all share this one literal.
function localFenceSignals(ref: string): ResumeOnlySignals {
  const state = threadsStore.getState();
  return {
    stopInFlight: state.stoppingRefs.has(ref),
    uncertainMessages: hasBlockedUnknown(ref),
    queuedNonSend: hasQueuedNonSend(ref),
    mutationStateAuthoritative: state.mutationAuthorityRefs.has(ref),
  };
}

// isSendResumes over the store's current model for ref: the ADMISSION
// predicate enqueueMutationIntent and the press (liveControls) share, read from
// the same store-wide signals resumeOnlyModel reads.
export function sendResumesModel(ref: string): boolean {
  const model = threadsStore.getState().threads.get(ref);
  return (
    model !== undefined &&
    isSendResumes(model, threadsStore.getState().restartBlockingObligations.has(ref), localFenceSignals(ref))
  );
}

// The two faces whose only recovery action is a Send: the merely-resumable fold
// and the Send-resumes face. The admission (enqueueMutationIntent) and the press
// (liveControls' pressRefusal) both admit turn/start for exactly this union, so
// they read this one helper rather than recombining the pair.
export function sendDrivenModel(ref: string): boolean {
  return resumeOnlyModel(ref) || sendResumesModel(ref);
}

// The DISPATCH reading of the resume-only carve-out, used by
// currentDispatchClient when it names the exact head record it is about to
// send. It is deliberately NOT resumeOnlyModel: the two callers ask
// genuinely different questions. resumeOnlyModel answers ADMISSION - "may
// a new send be minted behind this queue?" - where any queued non-send row is
// genuinely ahead of the candidate, so hasQueuedNonSend belongs. Dispatch asks
// "is this exact head record admissible?", and the head record is the next
// thing the wire sees: a queued non-send row BEHIND a head turn/start is not
// ahead of it, so it must not park the head. currentDispatchClient still
// exempts only turn/start (and the ref-less/pre-record calls), so the gate
// names a queued non-send method itself and parks it; this reading only stops
// a tail non-send row from refusing the head send. The delivery-uncertain and
// in-flight-Stop signals stay, because both fence the head record too.
export function resumeOnlyDispatchable(ref: string): boolean {
  const state = threadsStore.getState();
  const model = state.threads.get(ref);
  return (
    model !== undefined &&
    isResumeOnly(model, {
      stopInFlight: state.stoppingRefs.has(ref),
      uncertainMessages: hasBlockedUnknown(ref),
    })
  );
}

// The verbs the shared admission fences, each mapped to the refusal its own
// surface already renders (Composer's Send/Steer sentences, the pending rows'
// queue-actions sentence, the typed /clear idiom): the hub's recovery
// admission refuses exactly these methods for an obligation's whole window -
// turn/start, turn/steer, turn/queue, turn/drainAsSteer,
// turn/promoteQueuedAsSteer and turn/cancelQueued via
// withDeletionTargetOwnership, thread/clear through clearThreadWithResume's
// durable leg, notes/human/set through relayWithResume's - so an enqueue for
// a fenced ref could only mint durable intent that parks until the explicit
// Resume action clears the fence. turn/interrupt is the deliberate exemption:
// Stop is how the fenced window ends, the Stop button never disables for the
// fence, and the typed /interrupt agrees with the button
// (shell/palette/commands.ts's own carve-out, pinned there), so interrupt
// still enqueues and settles after Resume rather than refusing here. Any
// method absent from this table is therefore not fenced at admission - the
// table is the whole policy. turn/start is carved out for BOTH Send-driven
// shapes (sendDrivenModel): the merely-resumable fold
// (isResumeOnly), whose resume the hub folds into turn/start, and the
// Send-resumes face (isSendResumes), whose send parks and drives the
// store's resume. A live Stop drain or a restartRequired daemon is neither and
// still refuses it. turn/queue is carved out for the Send-resumes face alone: a
// message behind a waiting one parks and drives that resume too.
const RECOVERY_FENCE_REFUSALS: Record<string, string> = {
  "turn/start": "Send isn't available until this session is resumed",
  "turn/steer": "Steer isn't available until this session is resumed",
  "turn/queue": "Queue isn't available until this session is resumed",
  "turn/drainAsSteer": "Drain isn't available until this session is resumed",
  "turn/promoteQueuedAsSteer": "Queue actions aren't available until this session is resumed",
  "turn/cancelQueued": "Queue actions aren't available until this session is resumed",
  "thread/clear": "Clear isn't available until this session is resumed",
  "notes/human/set": "Notes aren't available until this session is resumed",
};

// DIRECT_FALLBACK_METHODS (the package's composer-verb map) holds the only
// mutations the direct fallback answers when storage fails their durable write
// (isStorageFailure): each has no response-side local commit beyond the wire
// call itself, so a plain RPC looks to the rest of the store exactly like the
// dispatched row would have. Every other durable write keeps its own contract
// and stays fail-closed - see the catch in enqueueMutationIntent.

// The one eligibility rule for a send that may take the direct path with no
// durable row: an ordinary enqueue of one of the four composer send verbs.
// turn/interrupt's cancel transaction and every non-send durable write keep
// their own contracts, so they never qualify.
function directSendEligible(method: string, durableWrite: "enqueue" | "interruptAndCancel"): boolean {
  return durableWrite === "enqueue" && DIRECT_FALLBACK_METHODS.has(method);
}

// The messages a person writes in a composer. Drain is left out: it acts on the
// daemon's queue as this client last saw it, like the other queue actions.
const MESSAGE_METHODS: ReadonlySet<string> = new Set([
  COMPOSER_METHODS.send,
  COMPOSER_METHODS.queue,
  COMPOSER_METHODS.steer,
]);

// Whether a client that is not ready is still on its way there: a closed one
// never gets there by itself.
function connectsByItself(client: AppwireClientLike): boolean {
  return (client.state === "connecting" || client.state === "reconnecting") && client.terminalReason === null;
}

// Whether a write made without a ready connection may wait in the outbox for
// one. A failed turn's Retry (preserveComposer) is no message of the person's,
// and it judges a turn this client cannot see now, so it is refused like the
// controls.
function waitsForConnection(client: AppwireClientLike, intent: MutationIntent): boolean {
  return connectsByItself(client) && MESSAGE_METHODS.has(intent.method) && intent.preserveComposer !== true;
}

// Whether a due note save must keep waiting in its draft: the client is away,
// the session's read on this connection has not landed, or the session takes no
// notes now. An ended or deleted session never takes the note, so its save goes
// on and is refused.
export function noteSaveWaits(ref: string): boolean {
  const state = threadsStore.getState();
  const model = trackedThreadModel(ref);
  if (state.deletedRefs.has(ref) || model?.status.type === "ended" || model?.status.type === "closed") return false;
  return (
    connectionStore.getState().client?.state !== "ready" ||
    !dispatchReplayGateOpen(ref) ||
    // A failed read is being retried, so the model is from before it.
    ownedThreadHydrations.has(ref) ||
    !displayConfirmedLive(model) ||
    !canWriteSharedNotes(model) ||
    isRecoveryFenced(state.restartBlockingObligations.has(ref) || state.stoppingRefs.has(ref))
  );
}

// The direct-dispatch admission for a composer send with no durable row behind
// it, shared by the two callers that may take that path: the storage-failure
// fallback in enqueueMutationIntent and its no-IndexedDB branch. It re-earns the
// admission the dispatcher would grant (currentDispatchClient, which re-checks
// the wired client and the ref's fences) and refuses to jump earlier durable
// work for the ref: undeliveredMutationIds holds the committed rows this tab has
// not proven delivered, and inflightDurableEnqueues counts durable enqueues
// whose write has not settled yet. Returns the client to dispatch against, or
// null when a fence or either ordering guard refuses it - the caller decides
// what a refusal raises.
function admitDirectSend(
  ref: string,
  intent: MutationIntent,
  options?: { storageBlockedAdmissible?: boolean },
): AppwireClientLike | null {
  const client = currentDispatchClient(ref, intent.method, false, options);
  if (client === null || hasUndeliveredMutation(ref) || (inflightDurableEnqueues.get(ref) ?? 0) > 0) return null;
  return client;
}

// Decrement a ref's in-flight durable-enqueue count, dropping the entry at
// zero. Paired exactly with the increment in enqueueMutationIntent and
// trackOutboxWrite, on both the settle and the throw path. A release with no
// matching acquire is a bookkeeping bug, not a normal case, so it throws rather
// than defaulting the missing entry to 1 - that default would also hide a
// double release or a mid-flight reset.
function releaseInflightDurableEnqueue(ref: string): void {
  const current = inflightDurableEnqueues.get(ref);
  if (current === undefined) {
    throw new Error(`threads store: released an in-flight durable enqueue for ${ref} that was never acquired`);
  }
  if (current > 1) inflightDurableEnqueues.set(ref, current - 1);
  else inflightDurableEnqueues.delete(ref);
}

// Register an outbox write that can create or re-queue rows this tab now owes
// delivery (resendRecovery, the Retry mint, the reconcile's automatic
// requeue), not only the send funnel. It is counted in flight for the
// fallback's concurrent-enqueue guard, and the ref is marked as holding
// undelivered work for every row the write commits that is not canceled.
// Without this the guard's in-memory state stays stale-empty until an async
// refresh reads the rows back - and if storage wedges first, a fallback send
// jumps the rows that were just written. Every caller names the rows it wrote:
// a reopened recovery row keeps its id, a resend returns the new record, and
// the reconcile's restore returns the rows it re-queued, so the settle that
// proves delivery can resolve each. (Writes that only REMOVE or cancel rows -
// discardRecovery, updateRecoveryInput, discardCanceled, discardCanceledOfInstance,
// cancelUnattempted - need no registration: they never create undelivered
// work, and the next refresh/hydration recomputes the ids from the records
// when it can read them.)
// The registration rule for rows an outbox write committed, in one place: the
// write changed the ref's outbox (in-flight reads are stale whether or not the
// rows it touched are undelivered work), and every committed row that is not
// canceled is undelivered work this tab owes. Both the in-flight-counting
// wrapper and the reconcile's registration-only requeue call this.
function noteCommittedOutboxRows(
  ref: string,
  committed: Array<{ clientMutationId: string; undelivered: boolean }>,
): void {
  if (committed.length === 0) return;
  noteMutationStateChange(ref);
  for (const row of committed) if (row.undelivered) noteUndeliveredMutation(ref, row.clientMutationId);
}

async function trackOutboxWriteRows<T>(
  ref: string,
  write: () => Promise<T>,
  committedRows: (result: T) => Array<{ clientMutationId: string; undelivered: boolean }>,
): Promise<T> {
  inflightDurableEnqueues.set(ref, (inflightDurableEnqueues.get(ref) ?? 0) + 1);
  try {
    const result = await write();
    noteCommittedOutboxRows(ref, committedRows(result));
    return result;
  } finally {
    releaseInflightDurableEnqueue(ref);
  }
}

// The single-row shape most writes take, delegating to the rows primitive so
// the in-flight accounting and the read-invalidation rule keep one home.
async function trackOutboxWrite<T>(
  ref: string,
  write: () => Promise<T>,
  committedRow: (result: T) => { clientMutationId: string; undelivered: boolean } | undefined,
): Promise<T> {
  return trackOutboxWriteRows(ref, write, (result) => {
    const committed = committedRow(result);
    return committed === undefined ? [] : [committed];
  });
}

// Remove a ref's dispatch arm once the ref is genuinely idle: it has no
// undelivered durable work (a non-canceled outbox row) and no durable enqueue
// still in flight. Ownership is deliberately NOT consulted - the arm is shared
// state, and with ownership two clicks can each decline to remove it (A's
// because B was still in flight at A's failure, B's because B never added it),
// leaving a stale arm with no durable row behind it. Quiescence is exactly the
// state in which an arm has nothing left to dispatch, so a stale one should go.
// the mutation pins is NOT read here either: it is a retention pin, and a ref
// whose only row is canceled (which leaves only on an explicit Retry or the
// thread going away) stays pinned forever.
function disarmQuiescedMutationArm(ref: string): void {
  if (!hasUndeliveredMutation(ref) && (inflightDurableEnqueues.get(ref) ?? 0) === 0) {
    dispatchableMutationRefs.delete(ref);
  }
}

// The hydrated-replay gate: a matching pending hydration for the ref keeps
// dispatch closed while its replay is in flight. Read at the moment it is
// consulted, never from a value captured earlier - the click's arming and the
// commit's re-arm both ask NOW, so a hydration that starts or finishes across
// the write is seen either way. (A captured snapshot would re-arm during a
// replay that started mid-write, or skip the re-arm for a hydration that
// finished mid-write, leaving the committed row unarmed until the next
// discovery.)
function dispatchReplayGateOpen(ref: string): boolean {
  const pending = pendingThreadHydrations.get(ref);
  return pending?.client !== getWiredClient() || pending.epoch !== getReadyEpoch();
}

async function enqueueMutationIntent(
  intent: MutationIntent,
  onCommitted?: (record: MutationOutboxRecord) => void,
  durableWrite: "enqueue" | "interruptAndCancel" = "enqueue",
  capturedStopBarrier?: Promise<number>,
  takenBack?: MutationIntent,
): Promise<MutationOutboxRecord | undefined> {
  const ref = intent.targetRef;
  // The recovery fence, enforced at the one funnel every durable action
  // passes through: a fenced local session's durable intent could only park
  // (the hub refuses these methods for the obligation's whole window), so it
  // is refused here - before any durable write, so every caller shape hears
  // the same admission refusal.
  const fenceRefusal = RECOVERY_FENCE_REFUSALS[intent.method];
  const admissionState = threadsStore.getState();
  if (
    fenceRefusal !== undefined &&
    // The obligation, OR an in-flight Stop of our own: a stale thread refresh
    // can clear restartBlockingObligations while the forceStop RPC still
    // drains, and the hub holds Stopping > 0 (refusing even turn/start) for
    // that whole window - so stopInFlight is an independent fence here, not
    // only a blocker of the resume-only carve-out below.
    isRecoveryFenced(admissionState.restartBlockingObligations.has(ref) || admissionState.stoppingRefs.has(ref)) &&
    // Two shapes admit turn/start at this funnel. A merely-resumable session
    // folds its resume into the send - the hub admits it (cmd/evener-hub's
    // sessionActionRecoveryError turn/start carve-out). The Send-resumes face
    // (isSendResumes) is the broad complement: its only recovery action
    // used to be the standalone Resume button, and a send now drives that
    // resume in the store (resumeFencedForSend) with the button's protections,
    // so its intent must be admitted to park rather than refused. There a
    // message behind a waiting one is a turn/queue, which parks and drives the
    // same resume. turn/start on a live Stop drain or a restartRequired daemon
    // is neither; every other fenced verb keeps the refusal unchanged.
    !(intent.method === "turn/start" && sendDrivenModel(ref)) &&
    !(intent.method === "turn/queue" && sendResumesModel(ref))
  )
    throw new Error(fenceRefusal);
  const client = requireClient();
  const runtime = getMutationRuntime();
  if (client.state !== "ready" && (runtime === null || !waitsForConnection(client, intent)))
    throw new Error(`threads store: cannot enqueue mutation while ${client.state}`);
  if (runtime === null) {
    // No IndexedDB at all: no durable row can be written, so the click-time
    // capture, the reconcile bookkeeping and the dispatcher do not exist either.
    // A composer send still goes out directly (see admitDirectSend); every other
    // durable write keeps its fail-closed contract. A ref the recovery fence
    // refuses to dispatch - a Send-resumes local session whose obligation still
    // stands, say - is refused here too, just as the storage-failure fallback
    // below refuses it.
    const dispatchClient = directSendEligible(intent.method, durableWrite) ? admitDirectSend(ref, intent) : null;
    if (dispatchClient === null) {
      throw new Error(INDEXEDDB_UNAVAILABLE);
    }
    await dispatchMutationDirectly(dispatchClient, intent);
    return undefined;
  }
  // §4's stop barrier, the click-time half: the capture's read transaction is
  // REQUESTED here, at true click time — inside the click's own synchronous
  // prefix, before `await runtime.start` and every other wait in the enqueue
  // chain — so nothing can take the queue position ahead of it. On a warm
  // connection the read's transaction is the click's first; on a cold one the
  // request itself issues the open, and the capture is the first transaction
  // the reopened connection creates. A Stop whose durable write is created
  // after this request lands either before the enqueue's own write — the
  // comparison reads its bump, and the row commits born-"canceled" — or after
  // it, where the Stop's cancel scan cancels the row directly. The one
  // unfenceable order is a Stop whose write is created before the capture's
  // transaction can exist at all (§4's honest boundary). The Stop's own
  // interrupt record passes no barrier (it IS the click the epoch records).
  const barrierRead =
    durableWrite === "enqueue" ? (capturedStopBarrier ?? runtime.storage.readStopEpoch(ref)) : undefined;
  await runtime.start;
  // Enqueue schedules discovery before returning; preserve the hydrated replay
  // gate now, but only a durable commit may pin this ref after its pane closes.
  // The click arms the ref for dispatch; a matching pending hydration keeps the
  // replay gate closed instead. Whether this click added the value or found it
  // already set no longer matters - the disarm is quiescence-based, not
  // ownership-based (see disarmQuiescedMutationArm).
  if (dispatchReplayGateOpen(ref)) {
    dispatchableMutationRefs.add(ref);
  }
  // Register this click's durable write as in flight for the ordering guard
  // below. It stays counted until the write settles, so a concurrent enqueue
  // the fallback must not jump stays visible even though it has not committed
  // (and so has not pinned, and its arm a refresh can clear).
  inflightDurableEnqueues.set(ref, (inflightDurableEnqueues.get(ref) ?? 0) + 1);
  let record: MutationOutboxRecord;
  try {
    // The click-time capture, awaited at the write it fences, and the durable
    // enqueue behind it, retried once on a storage timeout (see
    // enqueueDurableMutation).
    record = await enqueueDurableMutation(runtime, intent, onCommitted, durableWrite, barrierRead, takenBack);
  } catch (error) {
    // This click's write has settled; only OTHER enqueues remain counted.
    releaseInflightDurableEnqueue(ref);
    // The direct fallback answers ONLY a durable enqueue whose method is one of
    // the composer's four send verbs (DIRECT_FALLBACK_METHODS). Every other
    // durable write keeps its own contract and fails closed here:
    // turn/interrupt is Stop - its enqueue is enqueueInterruptAndCancel, the
    // one transaction in which the ref's cancelable rows turn "canceled" AND
    // the interrupt record is written, both land or neither does, so falling
    // back would dispatch the interrupt while writing no cancels and leave the
    // queued messages the click was cancelling still queued for a later
    // dispatch. thread/clear needs its response applied locally
    // (applyClearResponse) and notes/human/set needs its onCommitted to mark
    // the draft saved; turn/promoteQueuedAsSteer is a queue action, not a send.
    // A storage failure on any of those propagates exactly as every other
    // submission failure: the caller sees the refusal. This click's own write
    // has settled, so drop the ref's arm if it is now idle - see
    // disarmQuiescedMutationArm. (A Stop therefore lands here, not in the
    // fallback below, so its fail-closed decision lives with its invariant.)
    if (!directSendEligible(intent.method, durableWrite) || !isStorageFailure(error)) {
      disarmQuiescedMutationArm(ref);
      throw error;
    }
    // Storage failed a composer send's durable write - timed out or refused
    // outright (see isStorageFailure) - so send it as a plain
    // RPC right now, exactly as the non-durable operations do (setModel,
    // rename, compact, ...). The outbox row, the dispatcher, the
    // receipt/settle machinery and the recovery list are all skipped - there
    // is nothing durable to settle or replay.
    //
    // It must still re-earn the admission the dispatcher would grant, because
    // it is NOT the ref's durable FIFO head. currentDispatchClient is that
    // exact admission (the dispatcher asks it per ref and method), so re-run
    // it: it re-checks the wired client and readyEpoch - both may have changed
    // across the failed write - the client's ready state, and the ref's fences (a
    // pending reconciliation, a reconciliation failure, a Stop drain via
    // stoppingRefs, the restart obligation with turn/start's resume-only
    // carve-out, and restartRequired). requireArmed is off: the fallback's own
    // ordering guard is not the dispatcher's arm but the checks admitDirectSend
    // applies.
    // A reconcile the same storage wedge failed is admissible here and nowhere
    // else: storage-blocked is the one fence whose cause cannot be waited out
    // inside the wedge, so the fallback waives it (and the reconcile still
    // pending on that wedge) rather than strand the send. The pending record
    // is classified below when the fallback's own timeout observes the wedge,
    // so the waiver does not wait for the reconcile's own watchdog.
    //
    // A fallback send must not jump an earlier durable send for the ref, and
    // two in-memory facts cover what this tab can see. undeliveredMutationIds
    // holds the ref's committed rows this tab has not proven delivered. (Not
    // the mutation pins: that is a retention pin, and a canceled row keeps a
    // ref pinned with nothing left to deliver, so reading it would refuse the
    // fallback for a ref whose only row a Stop already canceled.) And
    // inflightDurableEnqueues counts durable enqueues whose write has not
    // settled yet - the CONCURRENT case a committed row cannot show: this
    // click's own was just released, so a nonzero count is another enqueue for
    // this ref still in flight, one that has not committed (so not undelivered
    // work yet) and whose dispatch arm a background refresh can clear. The
    // precise answer - whether the ref's nextDispatchable head is this send -
    // lives in storage, which just failed this send; these two are what the
    // in-memory state proves, and the fallback refuses on either rather than
    // reorder.
    // The storage that failed this write is the storage the reconcile reads,
    // so a reconcile still pending for the ref sits on the same failure:
    // classify it now rather than wait for it to reject. Without this, a send
    // whose fallback decision lands while the reconcile has not yet rejected
    // meets the pending fence and dies with the storage error - the exact
    // window the fallback exists to close. A reconcile that later succeeds
    // (a full origin's reads still answer) clears the record, so a read that
    // was healthy after all self-corrects.
    //
    // A full origin's QuotaExceededError refuses only writes, so its pending
    // reconcile may still finish and find an undelivered row this send then
    // jumps. That reorder is accepted on purpose (friction C13's per-ref
    // ordering gap). Keeping the pending fence for quota would fail the send
    // the person just made, in order to wait on a reconcile that usually finds
    // nothing; getting the send out wins.
    if (pendingMutationReconciliations.has(ref)) {
      threadsStore.setState((state) => ({
        mutationReconciliationStorageBlocked: new Set(state.mutationReconciliationStorageBlocked).add(ref),
      }));
    }
    const dispatchClient = admitDirectSend(ref, intent, { storageBlockedAdmissible: true });
    if (dispatchClient === null) {
      disarmQuiescedMutationArm(ref);
      throw error;
    }
    // The admission above proved the ref has no undelivered work and no enqueue
    // in flight, so it is idle: drop the arm - see disarmQuiescedMutationArm.
    disarmQuiescedMutationArm(ref);
    //
    // The forfeited cross-tab Stop fence: this send carries no click-time stop
    // epoch - whether the capture read failed, or the capture succeeded and only
    // the enqueue failed. The epoch is a commit-order comparison
    // against the durable row the enqueue would have written, not a wire
    // parameter (the dispatcher sends record.payload alone), so a send with no
    // row carries none either way. A Stop landing in another tab during that
    // window therefore cannot be honoured for it; the composer's draft is
    // untouched (it lives in localStorage), and a send is retryable by hand -
    // the trade the fallback makes against failing closed.
    await dispatchMutationDirectly(dispatchClient, intent);
    return undefined;
  }
  // The success path releases exactly once, here, BEFORE the post-commit
  // bookkeeping and its listeners run: a listener that consults
  // inflightDurableEnqueues sees this click already decremented, which is the
  // ordering the previous structure had. Keeping the bookkeeping OUTSIDE the
  // try means a throw from it can no longer re-enter a release (the
  // double-release bug), and this release is unreachable from an error path
  // because the only other exit from the try is the catch above.
  releaseInflightDurableEnqueue(ref);
  // Every commit bumps the generation refreshes check against: a born-canceled
  // row's pin must survive a stale refresh just as an undelivered row's markers
  // must.
  noteMutationStateChange(ref);
  pinMutationRef(ref);
  // A committed row is undelivered work unless the stop barrier committed it
  // born-canceled.
  const committedUndelivered = record.state !== "canceled";
  if (committedUndelivered) noteUndeliveredMutation(ref, record.clientMutationId);
  // A background pin refresh can clear the ref's arm while this write was in
  // flight (it reads the outbox empty before the commit), so re-arm on a
  // successful non-canceled commit rather than wait for the next hydration's
  // re-arm in publishAndReconcileThreadHydration. Gated by the same replay-gate
  // predicate as the click's own arming: a pending hydration still keeps the
  // gate closed.
  if (committedUndelivered && dispatchReplayGateOpen(ref)) {
    dispatchableMutationRefs.add(ref);
    wakeForegroundDuringRecovery(ref);
  }
  notifyMutationPersistence([ref], { record });
  return record;
}

// A durable write that timed out may mean only that storage is slow to
// answer, so try it a second time before giving up. The click-time capture is
// awaited ONCE here, before the ladder, and every attempt reuses that same
// observation: re-reading it would let a Stop landing between attempts become
// the retry's own baseline (the fence the capture exists to hold). Only a
// timeout is retried: a write the browser refused outright would be refused
// again. A rejecting
// capture, or a write that is not retried, propagates, and
// enqueueMutationIntent decides between the fallback and a hard failure.
const MUTATION_DURABLE_WRITE_ATTEMPTS = 2;
const MUTATION_DURABLE_WRITE_RETRY_DELAY_MS = 50;

async function enqueueDurableMutation(
  runtime: MutationRuntime,
  intent: MutationIntent,
  onCommitted: ((record: MutationOutboxRecord) => void) | undefined,
  durableWrite: "enqueue" | "interruptAndCancel",
  barrierRead: Promise<number> | undefined,
  takenBack?: MutationIntent,
): Promise<MutationOutboxRecord> {
  const barrier: MutationStopBarrier | undefined =
    barrierRead === undefined ? undefined : { stopEpoch: await barrierRead };
  for (let attempt = 1; ; attempt += 1) {
    try {
      return durableWrite === "interruptAndCancel"
        ? await runtime.outbox.enqueueInterruptAndCancel(intent, onCommitted)
        : await runtime.outbox.enqueueIntent(intent, onCommitted, barrier, takenBack);
    } catch (error) {
      if (!isStorageTimeout(error) || attempt >= MUTATION_DURABLE_WRITE_ATTEMPTS) throw error;
      await new Promise((resolve) => setTimeout(resolve, MUTATION_DURABLE_WRITE_RETRY_DELAY_MS));
    }
  }
}

// The fallback send's RPC is its only transport, so a failure on the wire is
// retried rather than surfaced. Only a transport failure earns the second
// attempt: a settled WireError is the daemon's own answer (a conflict or a
// malformed request cannot succeed on an identical retry), while a timeout or a
// dropped connection leaves the outcome unknown. The clientMutationId is minted
// ONCE, before the ladder, and every attempt reuses it - the daemon dedups by
// clientMutationId, so a reply lost after the mutation applied replays as a
// no-op on the retry instead of applying twice.
const MUTATION_FALLBACK_SEND_ATTEMPTS = 2;
// A dropped connection leaves the client "reconnecting", where a retry fired
// now only meets the client's own synchronous not-ready rejection. Wait for a
// ready client before the second attempt, bounded so a wedged hub cannot hang
// the send: 10s is the durable-write watchdog's own scale, which the composer
// already tolerates. The read paths never wait like this for a mutation because
// a blind retry could land twice - but every attempt here reuses one
// clientMutationId, so the daemon dedups them.
const MUTATION_FALLBACK_SEND_READY_WAIT_MS = 10_000;

// A small listener registry for module seams: publish isolates a throwing
// listener from the operation that is notifying it.
function createListenerSet<T>(label: string) {
  const listeners = new Set<(value: T) => void>();
  return {
    subscribe(listener: (value: T) => void): () => void {
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
      };
    },
    publish(value: T): void {
      for (const listener of listeners) {
        try {
          listener(value);
        } catch (error) {
          console.error(`${label} listener failed`, error);
        }
      }
    },
  };
}

// The id a storage-fallback send minted; see pendingTurns' recordDirectSend
// for why the pending store needs it.
export interface DirectSendAdmission {
  clientMutationId: string;
  createdAt: number;
}

const directSendAdmissions = createListenerSet<DirectSendAdmission>("Direct-send admission");

export function subscribeDirectSendAdmission(listener: (admission: DirectSendAdmission) => void): () => void {
  return directSendAdmissions.subscribe(listener);
}

// The imperative transport for a mutation whose durable write could not be
// made: the same plain RPC the non-durable operations issue. Delivery here is
// at-least-once, not deduplicated: the id is freshly minted and NOTHING durable
// holds it, so if this RPC lands but its response is lost, a retry of the same
// action mints a different id and the daemon cannot recognise the duplicate
// (the same gap Jesse's ruling documents in issue #3313). A rejection maps a
// conflict the same way the non-durable operations do.
async function dispatchMutationDirectly(client: AppwireClientLike, intent: MutationIntent): Promise<void> {
  const clientMutationId = createSecureUUID();
  // The fallback carries a dehydrated composer payload just like the durable
  // row does: hydrate the record's own Blobs here, since no outbox row and no
  // dispatcher will do it for this transport.
  const record: MutationRecord = {
    ...intent,
    payload: { ...intent.payload, clientMutationId },
    version: 1,
    clientMutationId,
    intentSequence: 0,
    createdAt: Date.now(),
  };
  const payload = await hydrateMutationPayload(record);
  let target = client;
  for (let attempt = 1; ; attempt += 1) {
    try {
      // Resolve the transport from the CURRENT target: a retry may run against
      // a rewired or waited-ready client, so the first client's request must
      // not be reused.
      const request = target.request as unknown as (
        method: string,
        params: Record<string, unknown>,
      ) => Promise<unknown>;
      await request.call(target, intent.method, payload);
      // Provenance for the id no durable row records: see pendingTurns'
      // recordDirectSend.
      directSendAdmissions.publish({ clientMutationId, createdAt: Date.now() });
      return;
    } catch (err) {
      if (err instanceof WireError || attempt >= MUTATION_FALLBACK_SEND_ATTEMPTS) throw mapConflict(err);
      // A failed client that has closed for good can never become ready again,
      // but a manual retry (ConnectionBanner) may already have wired a
      // replacement - which can itself still be connecting. Retry against it
      // once it is ready (bounded); surface at once only when no replacement
      // has been wired at all, rather than waiting out the bound for a failed
      // client that can never recover. requireClient() is rewire-aware, so it
      // reads the current client, not the failed one.
      if (target.state === "closed" || target.terminalReason !== null) {
        let replacement: AppwireClientLike | null = null;
        try {
          const current = requireClient();
          if (current !== target) replacement = current;
        } catch {
          replacement = null;
        }
        if (replacement === null) throw mapConflict(err);
        if (replacement.state !== "ready") {
          try {
            replacement = await requireReadyClient(MUTATION_FALLBACK_SEND_READY_WAIT_MS);
          } catch {
            throw mapConflict(err);
          }
        }
        target = replacement;
        continue;
      }
      try {
        target = await requireReadyClient(MUTATION_FALLBACK_SEND_READY_WAIT_MS);
      } catch {
        throw mapConflict(err);
      }
    }
  }
}

// A non-send durable write (thread/clear, notes/human/set,
// turn/promoteQueuedAsSteer) can never take the direct fallback, so
// enqueueMutationIntent always resolves with its committed record. This asserts
// that contract instead of casting it: a cast would hand the caller an
// undefined record its type called present, where a violation here throws. The
// union stays enqueueMutationIntent's own return; this is the honest narrow for
// a caller whose method is never one of the composer send verbs.
async function enqueueCommittedMutation(
  intent: MutationIntent,
  onCommitted?: (record: MutationOutboxRecord) => void,
  durableWrite: "enqueue" | "interruptAndCancel" = "enqueue",
  takenBack?: MutationIntent,
): Promise<MutationOutboxRecord> {
  const record = await enqueueMutationIntent(intent, onCommitted, durableWrite, undefined, takenBack);
  if (record === undefined) {
    throw new Error(`threads store: ${intent.method} unexpectedly took the direct send fallback`);
  }
  return record;
}

async function enqueueMutation(
  ref: string,
  method: MutationIntent["method"],
  payload: Record<string, unknown>,
  optimisticDisplay: unknown,
  attachments?: readonly MutationAttachment[],
  durableWrite: "enqueue" | "interruptAndCancel" = "enqueue",
  onCommitted?: (record: MutationOutboxRecord) => void,
): Promise<void> {
  await enqueueCommittedMutation(
    {
      targetRef: ref,
      threadId: threadsStore.getState().threads.get(ref)?.threadId,
      instanceId: threadsStore.getState().threads.get(ref)?.instanceId,
      method,
      payload,
      attachments: [...(attachments ?? [])],
      optimisticDisplay,
    },
    onCommitted,
    durableWrite,
  );
  notifyMutationPersistence([ref]);
}

function clearMutationIntent(ref: string): MutationIntent {
  const model = trackedThreadModel(ref);
  if (!model) throw new Error(`threads store: cannot clear unhydrated thread ${ref}`);
  const expectedInstanceId = threadInstanceID(model);
  if (!expectedInstanceId) throw new Error(`threads store: thread ${ref} has no instance identity`);
  return {
    targetRef: ref,
    threadId: model.threadId,
    instanceId: model.instanceId,
    method: "thread/clear",
    payload: { ref, expectedInstanceId },
    attachments: [],
    optimisticDisplay: { method: "thread/clear" },
  };
}

function expectedInstanceID(ref: string): string | undefined {
  return threadInstanceID(trackedThreadModel(ref));
}

function notificationRef(n: AnyNotification): string | undefined {
  const params = n.params as { ref?: unknown };
  return typeof params.ref === "string" ? params.ref : undefined;
}

function notificationThreadId(n: AnyNotification): string | undefined {
  const params = n.params as { threadId?: unknown };
  return typeof params.threadId === "string" ? params.threadId : undefined;
}

// Escalations this client resolved, per ref. A resolved escalation never
// returns, but the resolving client learns of it by its own acknowledgment,
// which the daemon's snapshot cut does not order: a read issued before the
// resolve, or one that starts while the approved tool is still rerunning, can
// carry the escalation. Every model this client builds from a read drops these.
const resolvedEscalationsByRef = new Map<string, Set<string>>();

function resolvedEscalationsFor(ref: string): Set<string> {
  let resolved = resolvedEscalationsByRef.get(ref);
  if (!resolved) {
    resolved = new Set();
    resolvedEscalationsByRef.set(ref, resolved);
  }
  return resolved;
}

// A live read issued after an escalation was resolved that no longer advertises
// it shows the daemon is done with it (it is dropped when the approved tool's
// rerun finishes), so that id can never come back and is forgotten. Ids resolved
// after the read was issued are kept: the read says nothing of them. Saved
// history is not a live snapshot and confirms nothing.
//
// Reads are answered out of order and adopted after they return, so a confirmed
// id is forgotten only while no read for the ref is in flight and no hydration
// is still adopting a response; each response is also stripped of resolved ids
// on arrival. The Set is trimmed in place; the transcript repository holds this
// same Set.
const threadReadsByRef = new Map<string, { inFlight: number; confirmed: Set<string> }>();

function forgetConfirmedEscalations(ref: string): void {
  const reads = threadReadsByRef.get(ref);
  if (!reads || reads.inFlight > 0 || pendingThreadHydrations.has(ref) || pendingWatchedHydrations.has(ref)) return;
  for (const escalationId of reads.confirmed) resolvedEscalationsByRef.get(ref)?.delete(escalationId);
  threadReadsByRef.delete(ref);
}

function readThreadForgettingConfirmed(
  ref: string,
  lease: ThreadSubscriptionLease,
  params: Parameters<ThreadSubscriptionLease["read"]>[0],
): ReturnType<ThreadSubscriptionLease["read"]> {
  const resolvedAtIssue = [...(resolvedEscalationsByRef.get(ref) ?? [])];
  const reads = threadReadsByRef.get(ref) ?? { inFlight: 0, confirmed: new Set<string>() };
  threadReadsByRef.set(ref, reads);
  reads.inFlight += 1;
  const settle = () => {
    reads.inFlight -= 1;
    forgetConfirmedEscalations(ref);
  };
  return lease.read(params).then(
    (response) => {
      const evener = response.thread.evener;
      const advertised = evener?.pendingEscalations ?? [];
      if (evener?.mutationStateAuthoritative === true) {
        const advertisedIds = new Set(advertised.map((e) => e.escalationId));
        for (const escalationId of resolvedAtIssue)
          if (!advertisedIds.has(escalationId)) reads.confirmed.add(escalationId);
      }
      const resolved = resolvedEscalationsByRef.get(ref);
      const kept = resolved ? advertised.filter((e) => !resolved.has(e.escalationId)) : advertised;
      settle();
      if (!evener || kept.length === advertised.length) return response;
      return { ...response, thread: { ...response.thread, evener: { ...evener, pendingEscalations: kept } } };
    },
    (error) => {
      settle();
      throw error;
    },
  );
}

function withoutResolvedEscalations(ref: string, pending: PendingThreadHydration, model: ThreadModel): ThreadModel {
  // A discarded response is the base model itself (isDiscardedReadResult).
  if (model === pending.baseModel) return model;
  let kept = model;
  for (const escalationId of resolvedEscalationsByRef.get(ref) ?? []) {
    kept = resolvePendingEscalation(kept, escalationId);
  }
  return kept;
}

function applyHydrationResponseCut(pending: PendingThreadHydration, ref: string, model: ThreadModel): void {
  // What the source sent before the response is represented by this model,
  // except a resolved escalation (see withoutResolvedEscalations). A hub that
  // forwards the read can deliver later notifications ahead of the response:
  // those stay. Notifications delivered after the response enter the buffer
  // later, and all of them remain ordered for replay.
  const later = new Set(
    notificationsPastRead(
      model,
      pending.notifications.map((update) => update.notification),
    ),
  );
  pending.notifications = pending.notifications.filter((update) => later.has(update.notification));
  const laterBytes = pending.notifications.reduce((bytes, update) => bytes + update.bytes, 0);
  releasePendingHydrationBytes(ref, pending, laterBytes);
  pending.routing = pendingHydrationRouting(ref, model);
}

// An answer of whole rows names only its window, so an update held back for it
// is the only word on a held row outside that window. An outline answer names
// every change since the held snapshot, or replaces the window.
function withHeldBackRows(model: ThreadModel, ref: string, pending: PendingThreadHydration): ThreadModel {
  if (outlineProtocolEnabled(pending.client) && !outlineReadsDisabled(ref)) return model;
  return refreshHeldRows(
    model,
    pending.notifications.map((update) => update.notification),
  );
}

// The page's own model takes the rows of a read that ends without an answer. An
// offscreen conversation keeps no bodies, as with a live update.
function shownWithHeldBackRows(model: ThreadModel, ref: string, pending: PendingThreadHydration): ThreadModel {
  const refreshed = withHeldBackRows(model, ref, pending);
  return refreshed !== model && isEntryTranscriptBackgroundOnly(ref)
    ? normalizeBackgroundHistoryBodies(ref, refreshed)
    : refreshed;
}

function releasePendingHydrationBytes(ref: string, pending: PendingThreadHydration, keep = 0): void {
  const released = pending.backgroundBytes - keep;
  if (released <= 0) return;
  residencyIfCreated?.releasePending(ref, released);
  pending.backgroundBytes = keep;
}

type PendingHydrationRetirementForTests = (retirement: {
  ref: string;
  retainedNotificationCount: number;
  hadBaseModel: boolean;
  notificationCount: number;
  hasBaseModel: boolean;
}) => void;

let pendingHydrationRetirementForTests: PendingHydrationRetirementForTests | undefined;

export function observePendingHydrationRetirementsForTests(
  observer: PendingHydrationRetirementForTests | undefined,
): () => void {
  const previous = pendingHydrationRetirementForTests;
  pendingHydrationRetirementForTests = observer;
  return () => {
    pendingHydrationRetirementForTests = previous;
  };
}

// Test-only: the mutation runtime's outbox broadcasts its cross-tab wakeups on
// the channel this factory returns, so a store test can install a recording
// channel and assert a retire that removed rows announced to sibling tabs.
export function installMutationBroadcastChannelForTests(
  create: NonNullable<MutationOutboxOptions["createBroadcastChannel"]> | undefined,
): () => void {
  const previous = createMutationBroadcastChannelForTests;
  createMutationBroadcastChannelForTests = create;
  return () => {
    createMutationBroadcastChannelForTests = previous;
  };
}

function retirePendingHydration(
  ref: string,
  pending: PendingThreadHydration,
  pendingHydrations: Map<string, PendingThreadHydration>,
): void {
  const isCurrent = pendingHydrations.get(ref) === pending;
  if (!isCurrent && pending.backgroundBytes <= 0 && pending.notifications.length === 0 && !pending.baseModel) return;
  const retainedNotificationCount = pending.notifications.length;
  const hadBaseModel = pending.baseModel !== undefined;
  pending.notifications = [];
  pending.baseModel = undefined;
  releasePendingHydrationBytes(ref, pending);
  if (isCurrent) pendingHydrations.delete(ref);
  forgetConfirmedEscalations(ref);
  pendingHydrationRetirementForTests?.({
    ref,
    retainedNotificationCount,
    hadBaseModel,
    notificationCount: pending.notifications.length,
    hasBaseModel: pending.baseModel !== undefined,
  });
}

function preserveLiveActiveTurn(snapshot: ThreadModel, live: ThreadModel | undefined): ThreadModel {
  const activeTurnId = snapshot.activeTurnId;
  if (
    activeTurnId === undefined ||
    live?.threadId !== snapshot.threadId ||
    threadInstanceID(live) !== threadInstanceID(snapshot) ||
    live?.activeTurnId !== activeTurnId ||
    snapshot.turns.some((turn) => turn.id === activeTurnId)
  )
    return snapshot;
  const liveTurn = live.turns.find((turn) => turn.id === activeTurnId);
  if (!liveTurn) return snapshot;
  return { ...snapshot, turns: [...snapshot.turns, liveTurn] };
}

// Buffering is decided by IDENTITY alone, the same rule applyToMap follows for
// live delivery: where a frame lands inside a model is the reducer's call, not
// this buffer's. turn/completed used to additionally need the routing's active
// turn to match, and the cost was the same as it was in the live router — a
// no-active-turn announcement carries a synthetic turn that is never anyone's
// active turn, so the gate dropped it, and a frame this buffer refuses is
// dropped outright: handleNotification also withholds it from the stale
// published model while the hydration is pending.
function targetsPendingHydration(n: AnyNotification, pending: PendingThreadHydration): boolean {
  const routing = pending.routing;
  const ref = notificationRef(n);
  const threadId = notificationThreadId(n);
  if (ref !== undefined) {
    if (ref !== routing.ref) return false;
    if (n.method === "evener/jobs/treeUpdated") return true;
    // A ref-targeted frame is authoritative for the requested subscription,
    // but once that subscription has also taught us its thread id, a
    // contradictory id is a different thread and must not enter this buffer.
    if (threadId !== undefined && routing.threadId !== undefined && threadId !== routing.threadId) return false;
    return true;
  }
  return threadId !== undefined && threadId === routing.threadId;
}

function pendingHydrationRouting(ref: string, model: ThreadModel | undefined): PendingHydrationRouting {
  return { ref, threadId: model?.threadId };
}

// Collects the refs a notification must skip in applyToMap because a pending
// hydration owns them for this frame — either the frame targets the pending
// record's own routing (so it is buffered for replay onto the eventual
// snapshot) or it is a contradictory ref-targeted frame: it belongs to this
// subscription's identity space, but its thread identity is unsafe to replay
// onto the stale model, so it is dropped. Only called when the pending map is
// non-empty (handleNotification guards), so the steady state allocates
// nothing for this.
function collectPendingRefs(
  pendingHydrations: Map<string, PendingThreadHydration>,
  n: AnyNotification,
  refs: Set<string>,
  targetedRefs?: Set<string>,
): void {
  const ref = notificationRef(n);
  for (const [pendingRef, pending] of pendingHydrations) {
    if (targetsPendingHydration(n, pending)) {
      bufferPendingNotification(pendingRef, pending, n, pendingHydrations);
      // Admission may retire this read. It no longer retains the frame or
      // owns a future publication, so it must not withhold the store fold.
      if (pendingHydrations.get(pendingRef) !== pending) continue;
      refs.add(pendingRef);
      targetedRefs?.add(pendingRef);
    } else if (ref === pendingRef) {
      refs.add(pendingRef);
    }
  }
}

// Records a new latest-window read against a v6 model's held history
// (issueLatestWindowRead), synchronously - before the request goes out - so
// two reads issued back to back (a targeted resync racing an initial read,
// say) get strictly increasing generations and the held model reflects the
// newer one immediately. A model with no history (not yet v6, or the ref's
// very first read) gets no generation: applyReadResponse has nothing to
// discard against, and hydrateThread's plain-replace path is what applies
// its response.
function issuedGenerationFor(model: ThreadModel | undefined): {
  baseModel: ThreadModel | undefined;
  requestGeneration: number | undefined;
} {
  if (!model?.history) return { baseModel: model, requestGeneration: undefined };
  const { model: bumped, requestGeneration } = issueLatestWindowRead(model);
  return { baseModel: bumped, requestGeneration };
}

// applyReadResponse (reducer.ts) discarded a hydration's response - it
// answered a request generation a later one already superseded (readDisposition
// "discard") - by returning the base model itself. The held model already
// reflects the newer read; publishing this response, or reconciling mutations
// against it, would overwrite that with older state.
function isDiscardedReadResult(pending: PendingThreadHydration, model: ThreadModel): boolean {
  return pending.baseModel !== undefined && model === pending.baseModel;
}

function ensureCacheLease(ref: string): void {
  threadsStore.setState((state) =>
    state.cacheLifetimes.get(ref)?.leaseEpoch !== undefined
      ? state
      : {
          cacheLifetimes: new Map(state.cacheLifetimes).set(ref, {
            ...state.cacheLifetimes.get(ref),
            leaseEpoch: observedCacheEpoch() ?? 0,
          }),
        },
  );
}

// The store-level mirror of the residency's clear lifetime record, driven from
// the same owner-change call sites (syncTranscriptResidencyOwners). Once the
// pre-clear holders release, the next explicit foreground acquisition is fresh;
// background churn and reconnect never make one.
function syncCacheLifetimeForeground(ref: string): void {
  const nowHeld = heldCountsAtStore(ref);
  const wasHeld = cacheLifetimeHeld.get(ref) ?? false;
  cacheLifetimeHeld.set(ref, nowHeld);
  if (wasHeld === nowHeld) return;
  const lifetime = threadsStore.getState().cacheLifetimes.get(ref);
  if (!lifetime?.clearSuppressed) return;
  if (wasHeld && !nowHeld) {
    // The last pre-clear holder released: a later acquisition may be fresh.
    if (lifetime.suppressionHoldsPreClearHolders) {
      threadsStore.setState((state) => {
        const current = state.cacheLifetimes.get(ref);
        if (!current?.suppressionHoldsPreClearHolders) return state;
        const cacheLifetimes = new Map(state.cacheLifetimes);
        cacheLifetimes.set(ref, { ...current, suppressionHoldsPreClearHolders: undefined });
        return { cacheLifetimes };
      });
    }
  }
}

// Retention alone grants no permission: automatic outbox pins and history
// work can hold a ref after Clear without starting a writable cache lifetime.
function acquireCacheLifetimeForeground(ref: string): void {
  threadsStore.setState((state) => {
    const current = state.cacheLifetimes.get(ref);
    if (!current?.clearSuppressed || current.suppressionHoldsPreClearHolders) return state;
    if (current.freshForegroundLifetime) return state;
    const cacheLifetimes = new Map(state.cacheLifetimes);
    cacheLifetimes.set(ref, { ...current, freshForegroundLifetime: true });
    return { cacheLifetimes };
  });
}

// An authoritative hydration ends the cached-shell window. A clear suppression
// is lifted only for a qualifying fresh explicit foreground lifetime; otherwise
// the suppression stands (deletion suppression is never lifted here because it
// carries no clearSuppressed marker).
function settleCacheLifetimeAfterHydration(ref: string): void {
  threadsStore.setState((state) => {
    const lifetime = state.cacheLifetimes.get(ref);
    if (lifetime?.clearSuppressed && lifetime.freshForegroundLifetime && heldCountsAtStore(ref)) {
      const cacheLifetimes = new Map(state.cacheLifetimes);
      cacheLifetimes.set(ref, { leaseEpoch: observedCacheEpoch() ?? 0 });
      return { cacheLifetimes };
    }
    const cacheLifetimes = releaseCacheShell(state.cacheLifetimes, ref);
    return cacheLifetimes === state.cacheLifetimes ? state : { cacheLifetimes };
  });
}

// A clear-suppressed ref whose pre-clear holders have released and whose new
// explicit foreground lifetime has begun: it must reconcile authoritatively
// even if a resident display model still exists. The ordinary healthy resident
// path is untouched (no clear suppression, no fresh lifetime).
function needsClearLifetimeReconciliation(ref: string): boolean {
  const lifetime = threadsStore.getState().cacheLifetimes.get(ref);
  return lifetime?.clearSuppressed === true && lifetime.freshForegroundLifetime === true && heldCountsAtStore(ref);
}

// A model assembled from the durable cache carries no live status yet
// (transcriptCache.ts's threadModelFromCache writes the empty type); every
// model confirmed by a read or a status frame carries a real one. The
// difference decides whether a display still owes the source a confirming
// read: the cache cannot answer live-only session fields such as skills and
// capabilities.
function displayConfirmedLive(model: ThreadModel | undefined): boolean {
  return model !== undefined && model.status.type !== "";
}

// Final release removes every part of the lifetime, but only after the
// release flush has checked the still-armed shell/suppression gates.
function releaseCacheLifetime(lifetimes: Map<string, CacheLifetime>, ref: string): Map<string, CacheLifetime> {
  const next = new Map(lifetimes);
  next.delete(ref);
  return next;
}

// An authoritative publish ends verification, not ownership. Keep even epoch
// zero and suppression without a lease; neither may disappear with the shell.
function releaseCacheShell(lifetimes: Map<string, CacheLifetime>, ref: string): Map<string, CacheLifetime> {
  const lifetime = lifetimes.get(ref);
  if (!lifetime?.shell && lifetime?.anchor === undefined) return lifetimes;
  if (lifetime.leaseEpoch === undefined && !lifetime.suppressed) return releaseCacheLifetime(lifetimes, ref);
  return new Map(lifetimes).set(ref, { leaseEpoch: lifetime.leaseEpoch, suppressed: lifetime.suppressed });
}

function beginThreadHydration(
  ref: string,
  client: AppwireClientLike,
  model: ThreadModel | undefined,
  epoch: number,
): PendingThreadHydration {
  // Restored mutations hydrate pinned refs without an ensureThread claim.
  // Capture their lifetime before any base publishes or read starts, so a
  // clear during hydration suppresses them through their final release too.
  ensureCacheLease(ref);
  const attempt = (trackedHydrationAttempts.get(ref) ?? 0) + 1;
  trackedHydrationAttempts.set(ref, attempt);
  const previousPending = pendingThreadHydrations.get(ref);
  const held = model && previousPending ? shownWithHeldBackRows(model, ref, previousPending) : model;
  if (previousPending) retirePendingHydration(ref, previousPending, pendingThreadHydrations);
  const readSequence = (threadReadSequences.get(ref) ?? 0) + 1;
  threadReadSequences.set(ref, readSequence);
  const { baseModel, requestGeneration } = issuedGenerationFor(held);
  if (baseModel && baseModel !== model) putThreadModel(ref, baseModel);
  const pending = {
    client,
    epoch,
    mutationGeneration: mutationStateGenerations.get(ref) ?? 0,
    notifications: [],
    backgroundBytes: 0,
    routing: pendingHydrationRouting(ref, baseModel ?? model),
    attempt,
    baseModel,
    requestGeneration,
    readSequence,
  };
  pendingThreadHydrations.set(ref, pending);
  return pending;
}

function beginWatchedHydration(
  ref: string,
  client: AppwireClientLike,
  model: ThreadModel | undefined,
  epoch: number,
  includeTurns: boolean,
): PendingThreadHydration {
  const previousPending = pendingWatchedHydrations.get(ref);
  const held = model && previousPending ? shownWithHeldBackRows(model, ref, previousPending) : model;
  if (previousPending) retirePendingHydration(ref, previousPending, pendingWatchedHydrations);
  // Only a history-requesting read orders the repair-status sequence: a
  // lean watch the hub can answer without touching the transcript index
  // must not advance the shared counter out from under a tracked read's
  // still-pending publication — the fence would drop the tracked read's
  // own verdict. The lean read carries the current value instead, which
  // satisfies the fence for the one verdict it did observe itself: its
  // catch-path rebuilding answer.
  let readSequence: number;
  if (includeTurns) {
    readSequence = (threadReadSequences.get(ref) ?? 0) + 1;
    threadReadSequences.set(ref, readSequence);
  } else {
    readSequence = threadReadSequences.get(ref) ?? 0;
  }
  const { baseModel, requestGeneration } = issuedGenerationFor(held);
  if (baseModel && baseModel !== model) putWatchedThreadModel(ref, baseModel);
  const pending = {
    client,
    epoch,
    mutationGeneration: mutationStateGenerations.get(ref) ?? 0,
    notifications: [],
    backgroundBytes: 0,
    routing: pendingHydrationRouting(ref, baseModel ?? model),
    baseModel,
    requestGeneration,
    readSequence,
  };
  pendingWatchedHydrations.set(ref, pending);
  return pending;
}

function bufferPendingNotification(
  ref: string,
  pending: PendingThreadHydration,
  notification: AnyNotification,
  pendingHydrations: Map<string, PendingThreadHydration>,
): void {
  const sequence = (currentAppliedSequences.get(ref) ?? 0) + 1;
  const update: PendingTranscriptUpdate = {
    sequence,
    now: Date.now(),
    notification,
    bytes: encodedPayloadBytes(notification),
  };
  if (backgroundHolds(ref) > 0) {
    if (!transcriptResidency().reservePending(ref, update.bytes)) {
      // The claim cannot retain the frame: arm paced replacement while the
      // pending claim still exists. This never frees the issued request's slot
      // before it settles.
      scheduleOwnedHydrationRetry(pendingHydrations === pendingWatchedHydrations ? "watched" : "thread", ref, pending);
      return;
    }
    pending.backgroundBytes += update.bytes;
  }
  currentAppliedSequences.set(ref, sequence);
  pending.notifications.push(update);
}

function replayHydrationNotifications(
  model: ThreadModel,
  notifications: ReceivedTranscriptUpdate[],
): { model: ThreadModel; appliedAt: number[]; waitUnread: boolean } {
  let hydrated = model;
  const appliedAt: number[] = [];
  let waitUnread = false;
  for (const update of notifications) {
    const folded = foldCanonicalNotification(hydrated, update.notification, update.now);
    const updated = folded.model;
    if (updated === hydrated) continue;
    if (statusLeavesWaitUnread(update.notification, hydrated, updated)) waitUnread = true;
    hydrated = updated;
    appliedAt.push(update.now);
  }
  return { model: hydrated, appliedAt, waitUnread };
}

// An older daemon's status frame carries no askPending, so the fold keeps the
// flags of the last read. They are out of date once the session starts to
// wait, or leaves a wait the model still shows; only a read says which
// question waits, or that none does. Counting changes of status alone keeps
// this to one read per change: neither a restated status nor the read itself
// is one. A session that shut down answered nothing, so its flags stand.
function statusLeavesWaitUnread(n: AnyNotification, before: ThreadModel, after: ThreadModel): boolean {
  return (
    n.method === "thread/status/changed" &&
    n.params.askPending === undefined &&
    before.status.type !== after.status.type &&
    !SHUT_DOWN_STATUSES.has(after.status.type) &&
    (after.status.type === "awaiting" || after.askPending || after.awaitingAnswer)
  );
}

// The outline cache takes a read at the read's own cut. Rows replayed onto it
// are written like any live update, or the next one would advance the saved
// snapshot past them.
function cacheReplayedHistory(ref: string, read: ThreadModel, replayed: ThreadModel): void {
  if (replayed.history !== read.history) captureOutlineHistory(ref, replayed, read, true);
}

// The clientMutationIds a published model holds. A delta read names only the
// rows that changed, so the rows held before it are still present even though
// the response does not repeat them.
function heldTranscriptMutationIds(model: ThreadModel | undefined): Set<string> {
  return transcriptMutationIds(model, model?.history?.turns);
}

// The mutation identities a tracked hydration's response proves present. A
// delta response proves nothing about rows it did not repeat, so the held
// identities join it; a full read's own set stands alone.
function authoritativeMutationIds(response: ThreadReadResponse, published: ThreadModel): Set<string> {
  const ids = collectAuthoritativeMutationIds(response);
  if (response.deltaOnly === true) {
    for (const id of heldTranscriptMutationIds(published)) ids.add(id);
  }
  return ids;
}

// A snapshot may publish only for the client and ready generation that own
// its hydration. Retired connections cannot overwrite replacement state.
function publishThreadHydration(
  ref: string,
  pending: PendingThreadHydration,
  model: ThreadModel,
  sourceBootGeneration: string | undefined,
): ThreadModel | null {
  if (pendingThreadHydrations.get(ref) !== pending) return null;
  if (getReadyEpoch() !== pending.epoch || getWiredClient() !== pending.client) return null;
  if (pending.backgroundInvalidated) {
    retirePendingHydration(ref, pending, pendingThreadHydrations);
    return null;
  }
  if (!canonicalThreadOwnerActive(ref)) {
    retirePendingHydration(ref, pending, pendingThreadHydrations);
    return null;
  }
  // A deletion that landed while this read was on the wire is terminal: the
  // response may not republish the ref or its cache rows.
  if (threadsStore.getState().deletedRefs.has(ref)) {
    retirePendingHydration(ref, pending, pendingThreadHydrations);
    return null;
  }
  // The attempt that owns the ref is the only one whose read may name the
  // source serving it. Adopted HERE, past every ownership check above and
  // before the model this read built is published, so a replaced daemon's
  // held rows leave in the same step the replacement's history lands - and a
  // superseded read's late response, which returned null above, adopts
  // nothing and retires nothing.
  if (hydrationAttemptOwnsRef(ref, pending, true)) {
    adoptThreadSourceBootGeneration(
      pending.client,
      ref,
      sourceBootGeneration,
      pending.baseModel?.history?.bootGeneration,
    );
  }

  const live = threadsStore.getState().threads.get(ref);
  const read = preserveLiveActiveTurn(model, live);
  const { model: hydrated, appliedAt, waitUnread } = replayHydrationNotifications(read, pending.notifications);
  cacheReplayedHistory(ref, read, hydrated);
  // Normalize recorded items into outline rows and remember resident bodies
  // before background pruning strips them, matching the live-frame path so
  // captureOutlineHistory never composes display rows from a pruned model.
  const captured = captureOutlineHistory(ref, hydrated);
  const outlineModel = isEntryTranscriptBackgroundOnly(ref)
    ? normalizeBackgroundHistoryBodies(ref, captured)
    : captured;
  // A frame buffered across this read's cut can invalidate the history it
  // replayed onto. The store's ordinary fold does not see a pending ref's
  // frames, so this publish is the one place that reacts: publish the
  // invalidated display, then issue the replacement read.
  const replayInvalidated =
    hydrated.history?.invalidatedAtGeneration !== undefined &&
    hydrated.history.invalidatedAtGeneration !== live?.history?.invalidatedAtGeneration;
  retirePendingHydration(ref, pending, pendingThreadHydrations);
  if (replayInvalidated) {
    putThreadModel(ref, outlineModel);
    void refreshTrackedThread(pending.client, pending.epoch, ref, true, { intent: hydrationIntentFor(ref) }).catch(
      () => {},
    );
    return null;
  }
  currentAdmissions.set(ref, {
    capabilities: hydrated.capabilities,
    capabilitySource: hydrated.capabilitySource,
    instanceId: hydrated.instanceId,
    ...(hydrated.harness === undefined ? {} : { harness: hydrated.harness }),
    resumeRequired: hydrated.resumeRequired,
    resumeOnlyFoldable: hydrated.resumeOnlyFoldable,
  });
  currentAppliedSequences.set(ref, currentAppliedSequences.get(ref) ?? 0);
  putThreadModel(ref, outlineModel);
  setCurrentThreadId(ref, outlineModel.threadId);
  hydrateOmittedAskUser(ref, outlineModel);
  // The first authoritative publish ends the cached-shell window: the flag
  // and the gap rule's anchor live only from the shell's arming until this
  // read's publish (spec, "The load seam"); the lease outlives
  // the window — until the ref's final release — for the clear's suppression
  // (Task 10).
  settleCacheLifetimeAfterHydration(ref);
  invalidateGoalResponseFallback(ref);
  invalidateNotesResponseFallback(ref);
  threadsStore.setState((s) => {
    const hydrations = new Map(s.hydrations);
    hydrations.set(ref, (hydrations.get(ref) ?? 0) + 1);
    if (appliedAt.length === 0) return { hydrations };
    const nextFrameTimes = new Map(s.frameTimes);
    let times = nextFrameTimes.get(ref) ?? [];
    for (const now of appliedAt) times = appendFrameTime(times, now);
    nextFrameTimes.set(ref, times);
    return { frameTimes: nextFrameTimes, hydrations };
  });
  settleOwnedHydration("thread", ref, outlineModel);
  // The live fold sees none of the frames replayed here, so their read starts
  // from this publication.
  if (waitUnread)
    void refreshTrackedThread(pending.client, pending.epoch, ref, true, { intent: hydrationIntentFor(ref) }).catch(
      () => {},
    );
  return outlineModel;
}

// The identity set each ref last replayed with. A repository read that proves
// the same set again has nothing new to ask the journal until the ref's outbox
// state changes (noteMutationStateChange), and these reads are
// frequent (every end/final/repair read), each costing a full optimistic-store
// scan when it runs.
const acceptedCopyReplayKeys = new Map<string, string>();

// A page without any row says nothing about delivery: the session may not have
// loaded its history yet. A page of rows does, also when it names no input,
// because one long turn's tool rows can fill it.
function shouldReplayAcceptedCopies(ref: string, response: ThreadReadResponse, model: ThreadModel): boolean {
  if (!model.turns.some((turn) => turn.items.length > 0)) return false;
  const ids = [...authoritativeMutationIds(response, model)].sort();
  const key = ids.join("\u0000");
  if (acceptedCopyReplayKeys.get(ref) === key) return false;
  acceptedCopyReplayKeys.set(ref, key);
  return true;
}

// Admission comes from a fresh accepted server read, not generic model publication.
// Clearing an obligation still requires tracked mutation reconciliation below;
// a repository end/final read cannot prove uncertain outbox rows absent.
function reconcileAcceptedReadRecovery(ref: string, response: ThreadReadResponse, model: ThreadModel): void {
  const authoritative = response.thread.evener.mutationStateAuthoritative === true;
  threadsStore.setState((state) => {
    // Every repository read would otherwise mint a new set and wake every
    // pending subscription on this ref; only a membership change matters.
    if (state.mutationAuthorityRefs.has(ref) === authoritative) return state;
    const mutationAuthorityRefs = new Set(state.mutationAuthorityRefs);
    if (authoritative) mutationAuthorityRefs.add(ref);
    else mutationAuthorityRefs.delete(ref);
    // Snapshot freshness stays owned by the generation-checked publication
    // path: a repository read cannot prove no queue frame landed after it.
    return { mutationAuthorityRefs };
  });
  const runtime = getMutationRuntime();
  // Repository-owned refs publish through their own repository rather than
  // through publishThreadHydration, so this is their prune boundary. It needs
  // no storage runtime: the registry is in-memory.
  if (authoritative) pruneConsumedQueueRows(ref, model);
  if (runtime && authoritative && shouldReplayAcceptedCopies(ref, response, model)) {
    // An older daemon can omit consumed ids for a promotion. These reads are
    // accepted history, so they are the same boundary as a tracked hydration:
    // ask the journal whether an absent retained source was delivered. An
    // overlapping tracked publication re-asks for the same ref; the
    // dispatcher coalesces that.
    void runtime.dispatcher.reconcileAcceptedCopies(ref, authoritativeMutationIds(response, model)).catch(() => {
      // A replay that failed (transient backpressure on the journal ask)
      // resolved nothing: a later read with the SAME identities must ask
      // again, not skip on the memo this pass already claimed.
      acceptedCopyReplayKeys.delete(ref);
    });
  }
  if (runtime && authoritative) {
    // A copy accepted before another client replaced this session cannot be
    // proven by replay: the replacement's identity fence rejects the old
    // payload before the journal is ever asked, and that rejection is
    // retryable by default, so the copy would wait forever. An authoritative
    // read that presents the replacement instance is itself the proof the old
    // session is gone — retire the copy rather than keep a Delivering row no
    // action can clear.
    const currentInstance = threadInstanceID(model);
    if (currentInstance !== undefined) {
      void runtime.dispatcher
        .retireReplacedInstanceAcceptedCopies(ref, currentInstance)
        .then(() => refreshMutationPins(runtime, [ref]))
        .catch(() => {
          // A later authoritative read runs the same retirement.
        });
    }
  }
  // The same delivery-evidence settle a tracked hydration runs: a repository
  // read is accepted history too, and its bounded window can hold the
  // delivered entry's lineage while the refused promote's recovery is what
  // a reload would resurrect. Repository-owned refs bypass the tracked
  // hydration's sweep, so this is their boundary.
  if (runtime && authoritative) {
    const evidence = settledSourceIds(model);
    void runtime.storage
      .retireDeliveredPromoteRecoveries(ref, evidence)
      .then((retired) => {
        if (retired.length > 0) {
          notifyMutationPersistence([ref]);
          runtime.outbox.announceCrossTabWork(ref);
        }
      })
      .catch(() => {
        // A later authoritative read runs the same retirement.
      });
  }
  if (model.status.type === "restartRequired" || response.thread.evener.resumeRequired === true) {
    threadsStore.setState((state) => ({
      restartBlockingObligations: new Map(state.restartBlockingObligations).set(ref, Symbol()),
    }));
  }
}

async function publishAndReconcileThreadHydration(
  ref: string,
  pending: PendingThreadHydration,
  hydration: ThreadHydration,
  // A background note retry proves absence only for the record it carries and
  // must not reopen an unrelated blocked row of the same ref (#1716); every
  // other caller leaves this undefined for the ordinary target-wide reopen.
  reopenOnlyClientMutationId?: string,
  intent: HydrationIntent = "foreground",
  onAuthoritativePublished?: (model: ThreadModel) => void,
  mutationStateGeneration?: number,
): Promise<ThreadModel | null> {
  if (pendingThreadHydrations.get(ref) !== pending || !canonicalThreadOwnerActive(ref)) return null;
  const clearingSuppression = needsClearLifetimeReconciliation(ref);
  const published = publishThreadHydration(ref, pending, hydration.model, hydration.sourceBootGeneration);
  if (!published) return null;
  // A fresh explicit foreground open after Settings Clear lifts suppression
  // inside publishThreadHydration; re-seed the durable outline under a fresh
  // post-Clear fence so subsequent live updates persist again.
  if (
    clearingSuppression &&
    outlineProtocolEnabled(pending.client) &&
    !outlineWritesSuppressed(ref) &&
    !threadsStore.getState().deletedRefs.has(ref)
  ) {
    void commitOutlineRead({
      client: pending.client,
      ref,
      model: published,
      response: hydration.response,
      heldSnapshotLength: hydration.heldSnapshotLength,
      readFreshFence: true,
      stillValid: () =>
        canonicalThreadOwnerActive(ref) &&
        !threadsStore.getState().deletedRefs.has(ref) &&
        !outlineWritesSuppressed(ref),
    });
  }
  pruneConsumedQueueRows(ref, published);
  retireUnlistedQueueRows(ref, pending, hydration.response, published);
  if (tellsSessionState(hydration.response, published)) {
    publishRecordedElsewhere({ kind: "read", ref, readSequence: pending.readSequence });
  }
  const snapshotCurrent =
    mutationStateGeneration === undefined || (mutationStateGenerations.get(ref) ?? 0) === mutationStateGeneration;
  threadsStore.setState((state) => {
    const current = state.mutationSnapshotRefs.has(ref);
    const nextCurrent = snapshotCurrent && hydration.response.thread.evener.mutationStateAuthoritative === true;
    if (current === nextCurrent) return state;
    const mutationSnapshotRefs = new Set(state.mutationSnapshotRefs);
    if (nextCurrent) mutationSnapshotRefs.add(ref);
    else mutationSnapshotRefs.delete(ref);
    return { mutationSnapshotRefs };
  });
  if (snapshotCurrent && hydration.response.thread.evener.mutationStateAuthoritative === true) {
    onAuthoritativePublished?.(published);
  }
  if (hydration.response.thread.evener.mutationStateAuthoritative === true) {
    const runtime = getMutationRuntime();
    if (runtime && snapshotCurrent) settleConsumedFromModel(runtime, ref, published);
  }
  reconcileAcceptedReadRecovery(ref, hydration.response, published);
  // The ref's authoritative snapshot is current only until the next durable
  // outbox change. Capture the generation this read was issued under; a
  // change during the read leaves the gate open for the next discovery pass.
  if (hydration.response.thread.evener.mutationStateAuthoritative === true) {
    if ((mutationStateGenerations.get(ref) ?? 0) === pending.mutationGeneration)
      discoveryReadGenerations.set(ref, pending.mutationGeneration);
    else discoveryReadGenerations.delete(ref);
  } else {
    discoveryReadGenerations.delete(ref);
  }
  const blockingObligation = threadsStore.getState().restartBlockingObligations.get(ref);
  if (intent === "background" || intent === "final") return published;
  // The authoritative read has succeeded, so the replay gate opens HERE — in
  // the same synchronous step publishThreadHydration deleted the ref's
  // pending-hydration entry — not after the storage hygiene below. Between
  // that delete and the end of these awaits, a lifecycle discovery scan sees
  // "no hydration in flight, not dispatchable" and mints a redundant targeted
  // resync; opening the gate first routes that scan to dispatch instead
  // (a no-op drain when nothing is dispatchable). The add in
  // refreshTrackedThread stays as the gate for its own await-completion path.
  if (isMutationPinned(ref)) dispatchableMutationRefs.add(ref);
  const runtime = getMutationRuntime();
  if (runtime) {
    // A newer snapshot may publish while an older storage transaction is in
    // flight. Serialize reconciliation and keep dispatch closed until the
    // latest snapshot has reconciled; older writes then cannot undo recovery.
    const previous = pendingMutationReconciliations.get(ref) ?? Promise.resolve();
    const reconciliation: Promise<void> = previous
      .catch(() => undefined)
      .then(async () => {
        // A published incompatibility remains a blocking obligation across
        // later saved snapshots and reconnects. Process it in order; only a
        // compatible snapshot afterward can prove that dispatch may resume.
        const current = () =>
          isCurrentMutationRuntime(runtime) &&
          (published.status.type === "restartRequired" ||
            (pending.epoch === getReadyEpoch() && pending.client === getWiredClient()));
        if (!current()) return;
        const mutationStateAuthoritative = hydration.response.thread.evener.mutationStateAuthoritative === true;
        const authoritativeIds = authoritativeMutationIds(
          hydration.response,
          published ?? threadsStore.getState().threads.get(ref),
        );
        const responseTranscriptIds = new Set<string>();
        for (const turn of hydration.response.thread.turns ?? []) {
          for (const item of turn.items ?? []) {
            if (item.clientMutationId) responseTranscriptIds.add(item.clientMutationId);
          }
        }
        if (hydration.response.deltaOnly === true) {
          for (const id of heldTranscriptMutationIds(published)) responseTranscriptIds.add(id);
        }
        const responsePendingIds = new Set(
          (hydration.response.thread.evener.pendingMutations ?? []).map((entry) => entry.clientMutationId),
        );
        const responseQueueIds = new Set(hydration.response.thread.evener.queue?.clientMutationIds ?? []);
        const queueEntryIdsById = new Map<string, readonly string[]>();
        for (const pendingMutation of hydration.response.thread.evener.pendingMutations ?? []) {
          if (pendingMutation.queueEntryIds && pendingMutation.queueEntryIds.length > 0) {
            queueEntryIdsById.set(pendingMutation.clientMutationId, pendingMutation.queueEntryIds);
          }
        }
        const responseQueue = hydration.response.thread.evener.queue;
        for (let index = 0; index < (responseQueue?.clientMutationIds?.length ?? 0); index += 1) {
          const id = responseQueue?.clientMutationIds?.[index];
          const entryId = responseQueue?.ids?.[index];
          if (!id || !entryId) continue;
          const known = queueEntryIdsById.get(id) ?? [];
          if (!known.includes(entryId)) queueEntryIdsById.set(id, [...known, entryId]);
        }
        announceRecorded(
          runtime,
          await runtime.dispatcher.reconcileIdentities(
            [...authoritativeIds].filter((id) => responseTranscriptIds.has(id)),
          ),
        );
        await runtime.dispatcher.reconcileIdentities(
          [...authoritativeIds].filter(
            (id) => !responseTranscriptIds.has(id) && (responsePendingIds.has(id) || responseQueueIds.has(id)),
          ),
          { retainDisplayCopy: true, queueEntryIdsById },
        );
        // A refused promote whose queue entry this response proves delivered
        // is a duplicate the projection suppresses while the proof is visible
        // - but the transcript window is bounded, so the proof can age out on
        // a later read. Settle the unedited recovery durably now (an edited
        // composition is the user's own unsent work and survives): the
        // delivered source speaks as a recorded item's own id (normal
        // consumption) or as a lineage id (inherited input) - never as the
        // queue's own id, which means still queued, not delivered.
        if (mutationStateAuthoritative) {
          const evidence = settledSourceIds(published);
          const retired = await runtime.storage.retireDeliveredPromoteRecoveries(ref, evidence);
          if (retired.length > 0) {
            notifyMutationPersistence([ref]);
            runtime.outbox.announceCrossTabWork(ref);
          }
        }
        if (!current()) return;
        // A bounded transcript or a clear can omit an accepted mutation from
        // the live projection. Retry unresolved records with their original
        // mutation ID and payload: the daemon journal replays accepted work,
        // and the original instance fence rejects a retry after a clear.
        // Saved snapshots contain no authoritative daemon receipt history, even
        // after an incompatible daemon has been stopped. Persist uncertainty so
        // reopening that saved snapshot cannot release an already accepted send.
        // Where the hub establishes that no daemon runs the session, no later
        // read can tell either: only a request starts one, so the originals go
        // out again. A Stop does not: there is no turn to end, and it must not
        // start a daemon. A session that waits to be resumed keeps them all.
        const live =
          mutationStateAuthoritative &&
          published.status.type !== "restartRequired" &&
          published.status.type !== "notLoaded";
        const resends =
          !live &&
          servedWithoutDaemon(hydration.response) &&
          hydration.response.thread.evener.resumeRequired !== true &&
          performance.now() >= (daemonlessResends.get(ref)?.dueAt ?? 0);
        if (live) {
          daemonlessResends.delete(ref);
          await runtime.dispatcher.settleUnansweredStops(hydration.response, true, () =>
            runtime.storage.listOutbox(ref),
          );
          // The daemon of a conversation that replaced another cannot answer for
          // that one's queue. Nothing waits there any more, but whether a message
          // that an open cancel asked for ran is not known.
          const instance = threadInstanceID(published);
          const asked = (await runtime.storage.listOutbox(ref))
            .filter((record) => record.method === "turn/cancelQueued" && record.state === "blockedUnknown")
            .map((record) => record.instanceId ?? record.threadId);
          for (const ended of new Set(asked))
            if (ended !== undefined && ended !== instance) discardSupersededInstanceCanceled(ref, ended);
        } else {
          await runtime.dispatcher.settleUnansweredStops(hydration.response, false, () =>
            runtime.storage.listOutbox(ref),
          );
          for (const record of await runtime.storage.listOutbox(ref)) {
            if (!current()) return;
            if (record.state !== "submitting") continue;
            if (isUnansweredStop(record)) await runtime.storage.markUnknown(record.clientMutationId, "blockedUnknown");
            else if (!resends || record.method === "thread/clear")
              await runtime.storage.markUnknown(record.clientMutationId, "blockedUnknown", { onlyAttempted: true });
          }
          // Only a message behind a parked Clear can start a stopped session,
          // so there the Clear must not hold it: it becomes a row that the
          // person retries or dismisses. Saved history that stands in for a
          // failed live read says nothing of a stop.
          if (published.status.type === "notLoaded" && !historyFallback(hydration.response)) {
            for (const record of await runtime.storage.listOutbox(ref)) {
              if (!current()) return;
              if (record.method !== "thread/clear" || record.state !== "blockedUnknown") continue;
              await runtime.storage.moveMessagesBehindClear(effectiveWireId(record), {
                threadId: published.threadId,
                instanceId: published.instanceId,
              });
              await runtime.storage.transferToRecovery(record.clientMutationId, "rejected", undefined, {
                wireDeliveryUncertain: true,
              });
            }
          }
          notifyMutationPersistence([ref]);
        }
        if (live || resends) {
          // restoreProvenAbsent reopens EVERY blockedUnknown row of the ref
          // that this read did not name. A scoped caller must reopen only its
          // own record: every other blocked row joins the set this reopen
          // excludes, so it stays blockedUnknown for a later target-wide
          // reconciliation. An unscoped caller keeps that whole-target reopen.
          let reopenExcludedIds = authoritativeIds;
          if (resends || reopenOnlyClientMutationId !== undefined) {
            reopenExcludedIds = new Set(authoritativeIds);
            for (const record of await runtime.storage.listOutbox(ref)) {
              if (record.state !== "blockedUnknown") continue;
              if (
                (resends && record.method === "turn/interrupt") ||
                (reopenOnlyClientMutationId !== undefined && record.clientMutationId !== reopenOnlyClientMutationId)
              )
                reopenExcludedIds.add(record.clientMutationId);
            }
            if (!current()) return;
          }
          // Round-12: the automatic mint registers the rows it re-queued,
          // exactly like the explicit Retry wrapper - the fresh row is
          // undelivered work this tab owes, and a fallback send must see it
          // before the pin refresh's background read (which failing storage
          // can starve forever). The predecessor's and the swept siblings'
          // registrations resolve through the storage write's own retiredIds
          // publication. Round-13 (the CI red on round-12): this registers
          // WITHOUT the in-flight durable-enqueue count. That count guards
          // USER enqueues a fallback send must not jump, but a background
          // reconcile wedged inside its own write would hold it forever, and
          // the pinned contract is that a wedged reconcile must not strand a
          // send. The pending-reconciliation fence owns this window: while
          // the reconcile is in flight the ref refuses the fallback unless
          // the fallback's own storage failure waives it - exactly the
          // storage-blocked waiver.
          const requeued = await runtime.dispatcher.restoreProvenAbsent(ref, reopenExcludedIds);
          if (resends && requeued.length > 0) {
            const pauseMs = Math.min(60_000, 2 * (daemonlessResends.get(ref)?.pauseMs ?? 1_000));
            daemonlessResends.set(ref, { pauseMs, dueAt: performance.now() + pauseMs });
          }
          noteCommittedOutboxRows(
            ref,
            requeued.map((row) => ({ clientMutationId: row.clientMutationId, undelivered: row.state !== "canceled" })),
          );
        }
        if (!current()) return;
        await refreshMutationPins(runtime, [ref]);
        // Descendant reads cannot prove an uncertain mutation absent. Explicitly
        // never-attempted intents need no receipt authority before first delivery.
        const mutationsReconciled =
          mutationStateAuthoritative ||
          (await runtime.storage.listOutbox(ref)).every((record) => record.attempted === false);
        // A newer incompatible snapshot owns a different obligation. An older
        // successful reconciliation cannot clear that newer restriction.
        if (
          current() &&
          mutationsReconciled &&
          published.status.type !== "restartRequired" &&
          hydration.response.thread.evener.resumeRequired !== true &&
          published.status.type !== "notLoaded" &&
          threadsStore.getState().restartBlockingObligations.get(ref) === blockingObligation
        ) {
          threadsStore.setState((state) => {
            const restartBlockingObligations = new Map(state.restartBlockingObligations);
            restartBlockingObligations.delete(ref);
            return { restartBlockingObligations };
          });
        }
      });
    pendingMutationReconciliations.set(ref, reconciliation);
    try {
      await reconciliation;
      if (
        pendingMutationReconciliations.get(ref) === reconciliation &&
        isCurrentMutationRuntime(runtime) &&
        pending.epoch === getReadyEpoch() &&
        pending.client === getWiredClient()
      ) {
        threadsStore.setState((state) => {
          // Returning the same reference skips the merge and the listener
          // pass (zustand/vanilla drops identical states), and a healthy ref
          // settles neither fence on most reconciles.
          if (!state.mutationReconciliationFailures.has(ref) && !state.mutationReconciliationStorageBlocked.has(ref))
            return state;
          const mutationReconciliationFailures = new Set(state.mutationReconciliationFailures);
          mutationReconciliationFailures.delete(ref);
          const mutationReconciliationStorageBlocked = new Set(state.mutationReconciliationStorageBlocked);
          mutationReconciliationStorageBlocked.delete(ref);
          return { mutationReconciliationFailures, mutationReconciliationStorageBlocked };
        });
      }
    } catch (error) {
      if (
        pendingMutationReconciliations.get(ref) === reconciliation &&
        isCurrentMutationRuntime(runtime) &&
        pending.epoch === getReadyEpoch() &&
        pending.client === getWiredClient()
      ) {
        // A storage failure is not a mutation-state fact: the same storage
        // that fails the durable write failed this read, so record
        // the ref aside as storage-blocked - the slice the send fallback may
        // admit - and let discovery retry the read on every pass. A genuine
        // failure recorded earlier (a real reconcile conflict, a blocked
        // shared record) must survive it: erasing it would unfence the
        // fallback through the waivable slice, so a storage failure only adds
        // the storage-blocked record. Any other failure keeps its old
        // meaning and supersedes the storage-blocked state, being the
        // stricter fence: record it in failures and clear the storage-blocked
        // record. A successful reconcile clears both.
        const storageBlocked = isStorageFailure(error);
        threadsStore.setState((state) => {
          const mutationReconciliationFailures = new Set(state.mutationReconciliationFailures);
          const mutationReconciliationStorageBlocked = new Set(state.mutationReconciliationStorageBlocked);
          if (storageBlocked) {
            mutationReconciliationStorageBlocked.add(ref);
          } else {
            mutationReconciliationFailures.add(ref);
            mutationReconciliationStorageBlocked.delete(ref);
          }
          return { mutationReconciliationFailures, mutationReconciliationStorageBlocked };
        });
      }
      throw error;
    } finally {
      if (pendingMutationReconciliations.get(ref) === reconciliation) pendingMutationReconciliations.delete(ref);
    }
    if (snapshotCurrent && hydration.response.thread.evener.mutationStateAuthoritative === true) {
      const recorded = hydration.response.deltaOnly === true ? heldTranscriptMutationIds(published) : new Set<string>();
      for (const turn of hydration.response.thread.turns ?? []) {
        for (const item of turn.items ?? []) if (item.clientMutationId) recorded.add(item.clientMutationId);
      }
      // An older daemon can omit consumed ids. A complete snapshot that
      // already records a user item is the point to ask the journal whether
      // an absent retained source was delivered, so storage and routing
      // retire alongside the projection. A page of rows that names no input
      // asks once per set of identities. The ask that reconcileAcceptedReadRecovery
      // makes finds no client while this reconciliation runs, and frees its claim.
      if (recorded.size > 0 || shouldReplayAcceptedCopies(ref, hydration.response, published)) {
        void runtime.dispatcher
          .reconcileAcceptedCopies(ref, authoritativeMutationIds(hydration.response, published))
          .catch(() => acceptedCopyReplayKeys.delete(ref));
      }
    }
  }
  return published;
}

function publishWatchedHydration(
  ref: string,
  pending: PendingThreadHydration,
  model: ThreadModel,
  includeTurns: boolean,
  generation: number,
  sourceBootGeneration: string | undefined,
): ThreadModel | null {
  // Same ready-generation gate as publishThreadHydration, for the same reason.
  // No owner check beside it: unlike a pinned thread ref, a watched ref cannot
  // outlive its claim while holding a pending entry — releaseWatchedThread is
  // the only decrementer and deletes the pending entry in the same block, and
  // the generation only advances while the count is zero, i.e. while no pending
  // entry exists. storeWatchedModel re-decides both a call later regardless.
  if (pendingWatchedHydrations.get(ref) !== pending) return null;
  if (getReadyEpoch() !== pending.epoch) return null;
  // Same gate on the adoption, for the same reason as publishThreadHydration:
  // a watched read superseded by a newer one may not name the source.
  //
  // A watched attempt and a tracked attempt hold separate pending entries, so
  // the entry check above does not prove this read is the ref's newest. A late
  // watched read from the daemon a tracked read has already replaced would
  // otherwise adopt that older generation back and retire the replacement's
  // hold - which nothing corrects, because an unchanged hold emits no update of
  // its own. `hydrationAttemptOwnsRef` spans both maps through `readSequence`,
  // so a tracked read issued since does retire this attempt's say.
  if (hydrationAttemptOwnsRef(ref, pending, false)) {
    adoptThreadSourceBootGeneration(
      pending.client,
      ref,
      sourceBootGeneration,
      pending.baseModel?.history?.bootGeneration,
    );
  }

  const live = threadsStore.getState().watchedThreads.get(ref);
  const read = preserveLiveActiveTurn(model, live);
  const replayed = replayHydrationNotifications(read, pending.notifications);
  cacheReplayedHistory(ref, read, replayed.model);
  retirePendingHydration(ref, pending, pendingWatchedHydrations);
  storeWatchedModel(ref, replayed.model, includeTurns, generation);
  settleOwnedHydration("watched", ref, replayed.model);
  if (replayed.waitUnread && getWiredClient() === pending.client) {
    void refreshWatchedThread(pending.client, pending.epoch, ref, true).catch(() => {});
  }
  return replayed.model;
}

// Fold one notification into matching models; real-pane updates also append
// the same timestamp to their liveness trace.
//
// Routing equivalence argument (why routeByNotificationKey is the scan):
// notificationTargetsThread (protocol/reducer.ts) targets a model by
// params.ref first, else by params.threadId, and both are read off the
// frame's own params — method-agnostic, so the equivalence holds for EVERY
// notification, in the generated catalog or not, and no per-method gate or
// fallback scan is needed:
//   - ref present: exactly the model with model.ref === params.ref, which is
//     map.get(params.ref) (model.ref === map key, hydrateThread
//     construction). A ref matching no map entry means the scan would select
//     nothing.
//   - ref absent, threadId present: exactly the models with
//     model.threadId === params.threadId, which is byThreadId.get(threadId)
//     resolved through the map. The reducer never rewrites threadId (only
//     hydrateThread sets it), so the index is authoritative.
//   - both absent: notificationTargetsThread returns false for every model —
//     the scan is a guaranteed no-op, and routeByNotificationKey's null
//     return produces the same result (no changedRefs, no frame-time writes).
// A reducer fold that produces a new model object keeps its ref/threadId
// (index-stability note above), so routing needs NO re-index here. For a
// ref-routed frame the router returns the single model directly (no wrapper
// array); changedRefs order differs from the scan's map-iteration order, but
// its only consumer (handleNotification's frameTimes loop) is
// order-insensitive, and applyToMap is module-private.
//
// The result names the entries the frame changed rather than a rewritten map.
// The caller applies them to the published map one entry at a time, so a frame
// that changes one model never copies the entries it did not touch.
function applyToMap(
  map: ReadonlyMap<string, ThreadModel>,
  index: ThreadModelIndex,
  n: AnyNotification,
  now: number,
  skippedRefs?: ReadonlySet<string>,
  previousModels: ReadonlyMap<string, ThreadModel> = map,
): {
  // The models this frame rewrote, keyed by ref, in fold order. Empty when the
  // frame changed nothing; the caller then publishes no new map at all. The
  // caller owns this bag and may project an entry before publishing it.
  updated: Map<string, ThreadModel>;
  changedRefs: string[];
  acceptedRefs: string[];
  // Refs whose thread/status/changed fold moved them OFF the shut-down set: the
  // merely-resumable window those refs' snapshots described has ended, so their
  // recovery obligation is the caller's to clear (see handleNotification).
  endedResumeOnlyRefs: string[];
} {
  const updates = new Map<string, ThreadModel>();
  const changedRefs: string[] = [];
  const acceptedRefs: string[] = [];
  const endedResumeOnlyRefs: string[] = [];
  const routed = routeByNotificationKey(map, index, n, skippedRefs);
  if (!routed) return { updated: updates, changedRefs, acceptedRefs, endedResumeOnlyRefs };
  for (const model of Array.isArray(routed) ? routed : [routed]) {
    acceptedRefs.push(model.ref);
    const folded = foldCanonicalNotification(model, n, now, previousModels.get(model.ref));
    if (folded.model === model) continue;
    updates.set(model.ref, folded.model);
    if (folded.endedResumeOnly) endedResumeOnlyRefs.push(model.ref);
    changedRefs.push(model.ref);
  }
  return { updated: updates, changedRefs, acceptedRefs, endedResumeOnlyRefs };
}

// applyThreadUpdates publishes `updates` over `map`, sharing every entry the
// frame did not rewrite. `project` may replace a rewritten model with the
// surface this map publishes for it. Returns null when there is nothing to
// publish, so a no-op frame keeps the published instance and its subscribers
// never run.
function applyThreadUpdates(
  map: ReadonlyMap<string, ThreadModel>,
  updates: ReadonlyMap<string, ThreadModel>,
  project?: (ref: string, model: ThreadModel) => ThreadModel,
): ReadonlyMap<string, ThreadModel> | null {
  if (updates.size === 0) return null;
  let next = shardedMap(map);
  for (const [ref, model] of updates) next = next.with(ref, project ? project(ref, model) : model);
  return next;
}

// A folded notification that moved a ref OFF the shut-down set ends the
// merely-resumable shape that ref's snapshot described: the resume the hub bit
// was stamped for has started, so the snapshot's resumeOnlyFoldable bit must
// not outlive the status that carried it. The bit is written ONLY by a snapshot
// hydration (reducer.ts's threadFields), while the thread/status/changed branch
// keeps ...model, so without this a stale bit would ride a live status. The
// predicate reads no status of its own, so this is where a bit whose shut-down
// snapshot has ended is cleared - the bit belongs to the snapshot, not to every
// later frame. The ref is reported so the caller clears the recovery obligation
// the same snapshot armed. Only the off-set direction counts: a fold onto the
// set (or within it) keeps the window, and the reverse transition is a shutdown,
// not a resume.
function settleResumeOnlyOffShutdown(previous: ThreadModel, updated: ThreadModel, endedRefs: string[]): ThreadModel {
  if (!SHUT_DOWN_STATUSES.has(previous.status.type) || SHUT_DOWN_STATUSES.has(updated.status.type)) {
    return updated;
  }
  // Only a model that genuinely carried the snapshot's resume-only shape ends
  // here. A ref that was never resume-only - a restart-required daemon, an
  // unconfirmed force-stop exit, connection recovery - keeps both its bit
  // (already false) and its recovery obligation: an off-shut-down status fold
  // alone is not evidence the hub resumed it, so clearing that ref's fence
  // would admit mutations the hub still rejects.
  if (previous.resumeOnlyFoldable !== true) {
    return updated;
  }
  // A Stop this page started still owns the ref's obligation until its RPC
  // settles (the hub holds Stopping > 0, refusing even turn/start, for that
  // whole window), so the ref is not reported for the obligation clear. Its bit
  // still clears with the snapshot.
  if (!activeStops.has(updated.ref)) endedRefs.push(updated.ref);
  return invalidateResumeOnlyForReconnect(updated);
}

// The reader and composer share one snapshot across activity-only frames.
// Keep one base per live model, never a chain of revisions.
const conversationSnapshots = new WeakMap<ThreadModel, ThreadModel>();

function foldCanonicalNotification(
  model: ThreadModel,
  notification: AnyNotification,
  now: number,
  previous: ThreadModel = model,
): { model: ThreadModel; endedResumeOnly: boolean } {
  const endedRefs: string[] = [];
  const display = isEntryTranscriptBackgroundOnly(model.ref) ? "onRead" : "immediate";
  const folded = applyNotification(model, notification, now, display);
  const updated = settleResumeOnlyOffShutdown(previous, folded, endedRefs);
  if (updated !== model && notificationPreservesConversation(notification.method, model, updated)) {
    conversationSnapshots.set(updated, conversationSnapshots.get(model) ?? model);
  }
  return { model: updated, endedResumeOnly: endedRefs.includes(model.ref) };
}

// The exact previous/next pair the notification currently being folded is
// about to publish, and the refs its own fold rewrote. A subscriber that runs
// inside that publication can name those refs instead of diffing the whole
// map; every other write sees undefined and reconciles from its snapshots.
let notificationThreadsTransition:
  | {
      previous: ReadonlyMap<string, ThreadModel>;
      next: ReadonlyMap<string, ThreadModel>;
      changedRefs: readonly string[];
    }
  | undefined;

// A delta can update just a watched delegate. The exact pre-write state
// distinguishes its publication from any nested write by a subscriber.
let beforeStreamDelta: ThreadsStoreState | undefined;

export function changedThreadRefs(
  state: ThreadsStoreState,
  previous: ThreadsStoreState,
): readonly string[] | undefined {
  const transition = notificationThreadsTransition;
  if (transition === undefined || state.threads !== transition.next || previous.threads !== transition.previous)
    return undefined;
  return transition.changedRefs;
}

function handleNotification(n: AnyNotification): void {
  if (n.method === "evener/thread/resync") {
    // A resync always re-reads the named ref, legacy and v6 threads alike:
    // legacy has no history.invalidatedAtGeneration for the generic
    // invalidation trigger below to notice, and a v6 model's re-read
    // naturally replaces (rather than merges) on this response, since a
    // resync's epoch/bootGeneration is newer by construction - readDisposition
    // takes that from the response's own identity, with no separate
    // invalidation step needed. Short-circuits before the generic fold so the
    // invalidation trigger below never double-issues a second read for it.
    const client = getWiredClient();
    if (client) void handleReady(client, getReadyEpoch(), n.params.ref);
    return;
  }
  const updatedHost = modelCatalogUpdatedHost(n);
  if (updatedHost !== undefined) modelListsByHost.delete(updatedHost);
  const mutationIdentities = notificationMutationIdentities(n);
  const now = Date.now();
  const wiredClient = getWiredClient();
  const route = notificationRoutingKey(n);
  const previousThreads = threadsStore.getState().threads;
  if (route) {
    const refs = "ref" in route ? [route.ref] : [...(currentRefsByThreadId.get(route.threadId) ?? [])];
    // A live frame stamps the generation its own publisher booted under. Every
    // activity store this tab holds for the routed refs adopts it, and adopts
    // nothing from a frame naming no owner (an older peer, or a hub-synthesized
    // notice). Adoption precedes this frame's own fold: a replacement's first
    // frame is what retires the daemon it replaced. A `history/updated` from the
    // hub's saved fallback carries `daemonless`, which is provenance for the
    // recorded history rather than a claim the daemon exited.
    if (n.method === "evener/delegate/updated" || n.method === "history/updated" || n.method === "overlay/upserted") {
      const stamped = (n.params as { bootGeneration?: string }).bootGeneration;
      const live = liveBootGeneration(stamped);
      if (wiredClient) {
        for (const ref of refs) {
          adoptThreadSourceBootGeneration(wiredClient, ref, live, trackedThreadModel(ref)?.history?.bootGeneration);
        }
      }
    }
  }
  if (route) {
    const refs = "ref" in route ? [route.ref] : [...(currentRefsByThreadId.get(route.threadId) ?? [])];
    for (const ref of refs) {
      const pending = pendingThreadHydrations.get(ref);
      if (pending && targetsPendingHydration(n, pending)) continue;
      const sequence = (currentAppliedSequences.get(ref) ?? 0) + 1;
      currentAppliedSequences.set(ref, sequence);
    }
  }
  // Accepted fallback-invalidating refs, one set per family: goal pushes
  // invalidate the goal fallback, notes pushes the notes fallback. A push never invalidates another family's
  // fallback (a urls/updated carries no note state, so it must not retire
  // a setHumanNote response commit).
  const acceptedGoalRefs = new Set<string>();
  const acceptedNotesRefs = new Set<string>();
  let acceptedPendingRefs: Set<string> | undefined;
  if (isFallbackInvalidatingPush(n.method)) {
    acceptedPendingRefs = n.method === "evener/goal/updated" ? acceptedGoalRefs : acceptedNotesRefs;
  }
  // Pending-hydration routing: pendingThreadHydrations/pendingWatchedHydrations
  // are intentionally left as plain map iterations (NOT indexed). They are
  // usually tiny — at most one entry per in-flight thread/read (bounded by
  // concurrent pane mounts and reconnect fan-out), not per tracked thread —
  // and targetsPendingHydration's decision depends on the pending record's
  // own learned routing (ref/threadId), so an index would add maintenance
  // surface to every hydration begin/publish/release for no measurable win.
  // The hot path this store pays per delta is the threads/watchedThreads
  // fan-out, which IS indexed (see applyToMap).
  let pendingRefs: ReadonlySet<string> = EMPTY_PENDING_REFS;
  if (pendingThreadHydrations.size > 0) {
    const refs = new Set<string>();
    collectPendingRefs(pendingThreadHydrations, n, refs, acceptedPendingRefs);
    if (refs.size > 0) pendingRefs = refs;
  }
  let pendingWatchedRefs: ReadonlySet<string> = EMPTY_PENDING_REFS;
  if (pendingWatchedHydrations.size > 0) {
    const refs = new Set<string>();
    collectPendingRefs(pendingWatchedHydrations, n, refs, acceptedPendingRefs);
    if (refs.size > 0) pendingWatchedRefs = refs;
  }
  // Read after the frame was offered to the pending reads: one that cannot hold
  // it publishes what it held.
  const { threads, frameTimes, watchedThreads } = threadsStore.getState();
  const {
    updated: threadUpdates,
    changedRefs: changedThreads,
    acceptedRefs: acceptedThreads,
    endedResumeOnlyRefs: endedThreadsResumeOnly,
  } = applyToMap(threads, threadsIndex, n, now, pendingRefs, previousThreads);
  const {
    updated: watchedUpdates,
    changedRefs: changedWatchedThreads,
    acceptedRefs: acceptedWatchedThreads,
    endedResumeOnlyRefs: endedWatchedResumeOnly,
  } = applyToMap(watchedThreads, watchedThreadsIndex, n, now, pendingWatchedRefs);
  // The background-only projection belongs to the entry the frame rewrote, so
  // it is folded into that entry as it is published rather than into a second
  // whole-map pass.
  const liveHistory = n.method === "history/updated";
  const deltaKey = n.method === "overlay/delta" ? n.params.key : undefined;
  const liveOverlay =
    n.method === "overlay/upserted" ||
    n.method === "overlay/delta" ||
    n.method === "overlay/reset" ||
    n.method === "overlay/end";
  // The hydrator and the queued live write need the frame's complete bodies;
  // the background-only display prunes them only after the capture has taken
  // its copy.
  const nextThreads = applyThreadUpdates(threads, threadUpdates, (ref, model) => {
    const captured = liveHistory ? captureOutlineHistory(ref, model, threads.get(ref), true) : model;
    if (liveOverlay) captureOutlineOverlay(ref, captured, threads.get(ref)?.overlay, deltaKey);
    const displayed =
      n.method !== "overlay/delta" && isEntryTranscriptBackgroundOnly(ref)
        ? normalizeBackgroundHistoryBodies(ref, captured)
        : captured;
    // A fresh foreground lifetime is restoring this display from the durable
    // outline; frames that land during the lookup keep their live bodies but
    // must not publish the held notices.
    if (heldBackgroundOverlays.has(ref)) {
      const held = heldBackgroundOverlays.get(ref);
      if (held !== undefined) {
        let nextHeld = held;
        if (n.method === "overlay/reset") {
          nextHeld = Object.fromEntries(
            Object.entries(held).filter(([, entry]) => entry?.streamId !== n.params.streamId),
          );
        }
        const newNotices = filterOverlayNotices(displayed.overlay, true);
        if (Object.keys(newNotices).length > 0) nextHeld = { ...nextHeld, ...newNotices };
        if (nextHeld !== held) heldBackgroundOverlays.set(ref, nextHeld);
      }
      const overlay = filterOverlayNotices(displayed.overlay, false);
      return displayed.history === undefined
        ? { ...displayed, overlay }
        : withDisplay(displayed, displayed.history, overlay);
    }
    return displayed;
  });
  const nextWatchedThreads = applyThreadUpdates(watchedThreads, watchedUpdates, (ref, model) => {
    const captured = liveHistory ? captureOutlineHistory(ref, model, watchedThreads.get(ref), true) : model;
    if (liveOverlay) captureOutlineOverlay(ref, captured, watchedThreads.get(ref)?.overlay, deltaKey);
    return watchIncludeTurns.get(ref) ? captured : pruneBackgroundHistoryBodies(captured);
  });
  const publishableThreads = nextThreads;
  const publishableChangedThreads = changedThreads;
  const publishableEndedResumeOnly = endedThreadsResumeOnly;
  if (n.method === "evener/goal/updated") {
    for (const ref of acceptedThreads) acceptedGoalRefs.add(ref);
    for (const ref of acceptedWatchedThreads) acceptedGoalRefs.add(ref);
    for (const ref of acceptedGoalRefs) invalidateGoalResponseFallback(ref);
  }
  if (n.method === "evener/notes/updated") {
    for (const ref of acceptedThreads) acceptedNotesRefs.add(ref);
    for (const ref of acceptedWatchedThreads) acceptedNotesRefs.add(ref);
    for (const ref of acceptedNotesRefs) invalidateNotesResponseFallback(ref);
  }
  const acceptedFrameRefs = new Set(publishableChangedThreads);

  // Settle a durable mutation only once the accepted model proves where its
  // message went: a recorded transcript item, a queue row, or a later
  // authoritative snapshot that no longer names it. A history frame this
  // client ignored or invalidated must not delete the only pending row. A
  // consumed queue id is banked on its queue frame and settled by the next
  // accepted snapshot, never by the frame itself.
  const settlementRef = notificationRef(n);
  // A provenance change carries no mutation identity and no queue frame, but
  // it is the only announcement a cancellation makes, so it has to reach the
  // settlement below.
  if (
    (mutationIdentities.length > 0 ||
      n.method === "thread/queueChanged" ||
      n.method === "thread/conversation-provenance/changed") &&
    settlementRef
  ) {
    const settledModel =
      publishableThreads?.get(settlementRef) ??
      nextWatchedThreads?.get(settlementRef) ??
      nextThreads?.get(settlementRef) ??
      threads.get(settlementRef) ??
      watchedThreads.get(settlementRef);
    const consumed =
      n.method === "thread/queueChanged" ? validConsumedClientMutationIds(n.params.consumedClientMutationIds) : [];
    // An accepted history frame proves the identities it names applied, even
    // when the projected model has not exposed the item yet. Only an ignored
    // or invalidated frame must leave the pending copy alone.
    const historyInvalid =
      settledModel?.history?.invalidatedAtGeneration !== undefined ||
      settledModel?.history?.awaited !== undefined ||
      settledModel?.history?.failed !== undefined;
    const frameEpoch =
      n.method === "history/updated" && typeof n.params.epoch === "number" ? n.params.epoch : undefined;
    const staleEpoch =
      frameEpoch !== undefined && settledModel?.history?.epoch !== undefined && frameEpoch < settledModel.history.epoch;
    // The shared history authority (reducer.ts's classifySignal) ignores an
    // older-boot frame even at an equal or higher epoch, so the frame's items
    // never enter the model. The fallback here must agree: a frame from a
    // boot this history already replaced names identities it cannot prove.
    const heldHistory = settledModel?.history;
    const staleBoot =
      n.method === "history/updated" &&
      heldHistory !== undefined &&
      compareBootGeneration(heldHistory.bootGeneration, n.params.bootGeneration) === "ignore";
    const frameNamesIdentity =
      n.method === "history/updated" &&
      !staleEpoch &&
      !staleBoot &&
      (n.params.items ?? []).some(
        (item) => "clientMutationId" in item && mutationIdentities.includes(String(item.clientMutationId)),
      );
    // A stale frame may still restamp lastFrameAt, which makes it "changed"
    // in the store without applying any of its identities. Only a frame the
    // history state machine accepted proves where a mutation went.
    const acceptedFrame =
      n.method === "history/updated" &&
      !historyInvalid &&
      ((acceptedFrameRefs.has(settlementRef) && !staleEpoch && !staleBoot) || frameNamesIdentity);
    // A read that is still out holds the frame back from `settledModel`, which
    // then cannot tell where a consumed message went.
    const withheld = (threads.has(settlementRef) ? pendingRefs : pendingWatchedRefs).has(settlementRef);
    const runtime = getMutationRuntime();
    if (n.method === "thread/queueChanged") {
      // A queue frame proves the transition, not that the replacement is
      // visible. Keep the display copy and ask its hydration owner for the
      // authoritative snapshot that names the message it became.
      const consumedFrom =
        previousThreads.get(settlementRef) ?? threadsStore.getState().watchedThreads.get(settlementRef);
      // A frame behind the snapshot the client already holds cannot prove a
      // removal; only a forward revision moves the queue it describes.
      const frameQueue = n.params.queue.revision > (consumedFrom?.queue?.revision ?? -1) ? n.params.queue : undefined;
      const carried = consumeQueueRows(settlementRef, consumedFrom, consumed, frameQueue);
      noteMutationStateChange(settlementRef);
      threadsStore.setState((state) => {
        if (!state.mutationSnapshotRefs.has(settlementRef)) return state;
        const mutationSnapshotRefs = new Set(state.mutationSnapshotRefs);
        mutationSnapshotRefs.delete(settlementRef);
        return { mutationSnapshotRefs };
      });
      // A frame that named no consumed ids still needs the refresh when the
      // carry found a vanished entry: the replacement that proves it landed
      // comes from the authoritative read, not from this frame.
      if (consumed.length > 0 || carried) {
        if (runtime && consumed.length > 0) {
          const pending = pendingConsumedSettlements.get(settlementRef) ?? new Set<string>();
          for (const id of consumed) pending.add(id);
          pendingConsumedSettlements.set(settlementRef, pending);
        }
        const client = getWiredClient();
        if (client) {
          void refreshTrackedThread(client, getReadyEpoch(), settlementRef, true, {
            intent: hydrationIntentFor(settlementRef),
          });
          void refreshWatchedThread(client, getReadyEpoch(), settlementRef, true);
        }
      }
    } else {
      let retireIds = mutationIdentities;
      let retainIds: string[] = [];
      if (!acceptedFrame && mutationIdentities.length > 0) {
        const transcriptIds = settledModel ? transcriptMutationIds(settledModel) : undefined;
        const queueIds = new Set(settledModel?.queue?.clientMutationIds ?? []);
        retireIds = transcriptIds ? mutationIdentities.filter((id) => transcriptIds.has(id)) : [];
        retainIds = transcriptIds ? mutationIdentities.filter((id) => queueIds.has(id) && !transcriptIds.has(id)) : [];
      }
      if (withheld && acceptedFrame) {
        // A drain or promotion also speaks for the messages it took along.
        const recorded = (n.params.items ?? []).filter((item) => item.clientMutationId);
        const inputIds = recorded.flatMap((item) => item.conversationInputIds ?? []);
        retireIds = [...new Set([...retireIds, ...inputIds.map((id) => id.replace(/^client:/, ""))])];
      }
      if (runtime && retireIds.length > 0) {
        // The rows leave storage now, so their messages stay in sight as kept
        // rows until the model names them.
        if (withheld) publishRecordedElsewhere({ kind: "recorded", ref: settlementRef, clientMutationIds: retireIds });
        void runtime.dispatcher
          .reconcileIdentities(retireIds)
          .then((removed) => {
            announceRecorded(runtime, removed);
            return refreshMutationPins(runtime, [settlementRef]);
          })
          .catch(() => {
            // A later snapshot or receipt retries the same identity settlement.
          });
      }
      if (runtime && retainIds.length > 0) {
        void runtime.dispatcher
          .reconcileIdentities(retainIds, { retainDisplayCopy: true })
          .then(() => refreshMutationPins(runtime, [settlementRef]))
          .catch(() => {
            // A later snapshot or receipt retries the same identity settlement.
          });
      }
      if (runtime && acceptedFrame && settledModel && !withheld) {
        settleConsumedFromModel(runtime, settlementRef, settledModel);
      }
      // A cancellation announces itself as provenance, never as a consumed
      // queue frame, so this is where its retained copy has to settle. The
      // build's own authority gates the answer: a stale snapshot proves
      // nothing about an input that is still waiting.
      if (
        runtime &&
        settledModel &&
        !withheld &&
        n.method === "thread/conversation-provenance/changed" &&
        (settledModel.conversationProvenance?.retiredInputs.length ||
          pendingConsumedSettlements.has(settlementRef) ||
          consumedQueueRows.has(settlementRef))
      ) {
        // The registry is the carried row's only home. A cancellation arrives
        // here and nowhere else, so it must prune directly rather than wait
        // for a read that may never come.
        pruneConsumedQueueRows(settlementRef, settledModel);
        settleConsumedFromModel(runtime, settlementRef, settledModel);
      }
    }
  }
  if (!nextThreads && !nextWatchedThreads && acceptedFrameRefs.size === 0) return;

  // history.invalidatedAtGeneration becoming set - or moving to a newer
  // signal, on re-invalidation - is the store's cue to issue a fresh
  // latest-window read (task-15-report.md's store contract). It covers
  // evener/thread/resync, and equally a history/updated or backfill page that
  // names another boot generation, a newer epoch, or an unseen incarnation
  // (reducer.ts's classifySignal): the reducer marks the thread invalid,
  // whatever notification carried the signal, and this is the one place that
  // reacts to it, so a re-read is never missed nor duplicated per method.
  const invalidatedThreadRefs = newlyInvalidatedHistoryRefs(threads, publishableThreads, publishableChangedThreads);
  const invalidatedWatchedRefs = newlyInvalidatedHistoryRefs(watchedThreads, nextWatchedThreads, changedWatchedThreads);
  const toolSurfaceChanged = (before: ThreadModel | undefined, after: ThreadModel | undefined): boolean => {
    if (!before || !after) return false;
    if (n.method === "evener/goal/updated") return Boolean(before.goal) !== Boolean(after.goal);
    if (n.method === "thread/model/changed") {
      return before.modelProvider !== after.modelProvider || before.model !== after.model;
    }
    return false;
  };
  const toolSurfaceThreadRefs = changedThreads.filter((ref) =>
    toolSurfaceChanged(previousThreads.get(ref), publishableThreads?.get(ref)),
  );
  const waitUnreadRefs = changedThreads.filter((ref) => {
    const before = previousThreads.get(ref);
    const after = publishableThreads?.get(ref);
    return before !== undefined && after !== undefined && statusLeavesWaitUnread(n, before, after);
  });
  const toolSurfaceWatchedRefs = changedWatchedThreads.filter((ref) =>
    toolSurfaceChanged(watchedThreads.get(ref), nextWatchedThreads?.get(ref)),
  );
  const waitUnreadWatchedRefs = changedWatchedThreads.filter((ref) => {
    const before = watchedThreads.get(ref);
    const after = nextWatchedThreads?.get(ref);
    return before !== undefined && after !== undefined && statusLeavesWaitUnread(n, before, after);
  });

  const patch: Partial<ThreadsStoreState> = {};
  if (publishableThreads) {
    patch.threads = publishableThreads;
  }
  if (publishableThreads || acceptedFrameRefs.size > 0) {
    const nextFrameTimes = new Map(frameTimes);
    for (const ref of acceptedFrameRefs) nextFrameTimes.set(ref, appendFrameTime(frameTimes.get(ref) ?? [], now));
    patch.frameTimes = nextFrameTimes;
  }
  if (nextWatchedThreads) {
    patch.watchedThreads = nextWatchedThreads;
  }
  if (publishableThreads) {
    notificationThreadsTransition = {
      previous: previousThreads,
      next: publishableThreads,
      changedRefs: publishableChangedThreads,
    };
  }
  if (n.method === "overlay/delta") beforeStreamDelta = threadsStore.getState();
  try {
    threadsStore.setState(patch);
  } finally {
    beforeStreamDelta = undefined;
    notificationThreadsTransition = undefined;
  }
  // Every accepted model was accounted before the synchronous subscriber call.

  // A status frame that moved a ref off the shut-down set ends the
  // merely-resumable window: the recovery obligation the same shut-down
  // snapshot armed is stale now, and leaving it armed would fence a session the
  // hub has resumed (stillFenced keeps Send and Queue off until a fresh read
  // clears it). Clear it here, in the same step the model's stale
  // resumeOnlyFoldable bit was cleared, so the composer routes normally. The
  // fold withholds a ref a Stop this page started still owns (see
  // settleResumeOnlyOffShutdown), so every reported ref is this clear's to make.
  if (publishableEndedResumeOnly.length > 0 || endedWatchedResumeOnly.length > 0) {
    const endedRefs = new Set([...publishableEndedResumeOnly, ...endedWatchedResumeOnly]);
    threadsStore.setState((state) => {
      const restartBlockingObligations = new Map(state.restartBlockingObligations);
      for (const ref of endedRefs) restartBlockingObligations.delete(ref);
      return { restartBlockingObligations };
    });
  }

  const refreshThreadRefs = new Set([...invalidatedThreadRefs, ...toolSurfaceThreadRefs, ...waitUnreadRefs]);
  const refreshWatchedRefs = new Set([...invalidatedWatchedRefs, ...toolSurfaceWatchedRefs, ...waitUnreadWatchedRefs]);
  if (refreshThreadRefs.size > 0 || refreshWatchedRefs.size > 0) {
    const client = getWiredClient();
    const epoch = getReadyEpoch();
    if (client) {
      // Fire-and-forget, the same idiom the old direct resync handling used:
      // refreshTrackedThread/refreshWatchedThread own their own currency
      // checks (client/epoch/refCount), so a race with a release or a
      // reconnect that lands before this read resolves is already handled.
      for (const ref of refreshThreadRefs)
        void refreshTrackedThread(client, epoch, ref, true, { intent: hydrationIntentFor(ref) });
      for (const ref of refreshWatchedRefs) void refreshWatchedThread(client, epoch, ref, true);
    }
  }
}

// Refs among `candidates` whose history.invalidatedAtGeneration is set in
// `next` and differs from what it was in `prev` - a fresh invalidation
// (first set, or re-armed at a newer signal; reducer.ts's classifySignal).
// Not every accepted notification invalidates, so this scans only the refs
// applyToMap actually changed, not the whole map.
function newlyInvalidatedHistoryRefs(
  prev: ReadonlyMap<string, ThreadModel>,
  next: ReadonlyMap<string, ThreadModel> | null,
  candidates: readonly string[],
): string[] {
  if (!next) return [];
  const refs: string[] = [];
  for (const ref of candidates) {
    const before = prev.get(ref)?.history?.invalidatedAtGeneration;
    const after = next.get(ref)?.history?.invalidatedAtGeneration;
    if (after !== undefined && after !== before) refs.push(ref);
  }
  return refs;
}

function storeWatchedModel(ref: string, model: ThreadModel, includeTurns: boolean, generation: number): void {
  if ((watchRefCounts.get(ref) ?? 0) <= 0) return;
  if ((watchGenerations.get(ref) ?? 0) !== generation) return;

  // A late lean reconnect snapshot cannot downgrade a rich snapshot that
  // already won an upgrade race in this same watch lifetime.
  const hydratedRich = watchHydratedIncludeTurns.get(ref) ?? false;
  if (!includeTurns && hydratedRich) return;
  watchHydratedIncludeTurns.set(ref, hydratedRich || includeTurns);
  invalidateGoalResponseFallback(ref);
  invalidateNotesResponseFallback(ref);
  putWatchedThreadModel(ref, !includeTurns ? pruneBackgroundHistoryBodies(model) : model);
}

function ownedHydrationsFor(kind: HydrationOwnerKind): Map<string, OwnedHydration> {
  return kind === "watched" ? ownedWatchedHydrations : ownedThreadHydrations;
}

// A ref is owned while a pane holds a claim, a watcher holds a claim, or a
// durable mutation record pins it. Ownership is what makes convergence this
// store's job at all; with none left there is nothing to converge for.
function hydrationOwnerActive(kind: HydrationOwnerKind, ref: string): boolean {
  if (kind === "watched") return (watchRefCounts.get(ref) ?? 0) > 0;
  return canonicalThreadOwnerActive(ref);
}

function hydrationOwnerGeneration(kind: HydrationOwnerKind, ref: string): number {
  return kind === "watched" ? (watchGenerations.get(ref) ?? 0) : ownerGeneration(ref);
}

function openOwnedHydration(kind: HydrationOwnerKind, ref: string): OwnedHydration {
  const lifecycles = ownedHydrationsFor(kind);
  const generation = hydrationOwnerGeneration(kind, ref);
  const existing = lifecycles.get(ref);
  if (existing?.generation === generation) return existing;
  if (existing) retireOwnedHydration(kind, ref);
  let settle: (model: ThreadModel | null) => void = () => {};
  const firstHydration = new Promise<ThreadModel | null>((resolve) => {
    settle = resolve;
  });
  const owned: OwnedHydration = { generation, retryAttempt: 0, cancelRetry: null, firstHydration, settle };
  lifecycles.set(ref, owned);
  return owned;
}

// Retirement is total, and it is the only fence the retry path needs. Closing a
// lifecycle removes its record AND cancels its scheduled callback in the same
// step, so a retired lifecycle cannot reach the wire: the production scheduler
// is clearTimeout, and a fired callback that somehow outruns its cancel finds
// its own record gone from the map and returns. Every state change that would
// invalidate a pending retry — client swap, ready-epoch bump, released claim,
// dropped pin, superseded owner generation — runs through here first, which is
// why none of them needs its own check inside the callback. Do not re-add one.
function closeOwnedHydration(kind: HydrationOwnerKind, ref: string, model: ThreadModel | null): void {
  const lifecycles = ownedHydrationsFor(kind);
  const owned = lifecycles.get(ref);
  if (!owned) return;
  lifecycles.delete(ref);
  owned.cancelRetry?.();
  owned.cancelRetry = null;
  owned.settle(model);
}

// A published authoritative model retires the lifecycle that was waiting for
// one, whichever attempt produced it — this owner's own retry, a reconnect, or
// a targeted resync. Settling at the single publish point (rather than on the
// retry's own promise) is what keeps an owner from waiting on a lifecycle some
// other attempt already satisfied, and resets the retry attempt with it.
function settleOwnedHydration(kind: HydrationOwnerKind, ref: string, model: ThreadModel): void {
  closeOwnedHydration(kind, ref, model);
}

function retireOwnedHydration(kind: HydrationOwnerKind, ref: string): void {
  closeOwnedHydration(kind, ref, null);
}

// A new client or a new ready epoch owns convergence for every ref: cancel the
// retries the retired generation scheduled and wake its owners so they re-arm
// against the current one.
function retireAllOwnedHydrations(): void {
  for (const ref of [...ownedThreadHydrations.keys()]) retireOwnedHydration("thread", ref);
  for (const ref of [...ownedWatchedHydrations.keys()]) retireOwnedHydration("watched", ref);
}

// scheduleOwnedHydrationRetry is the self-heal itself: the attempt that just
// failed in transport asks its owner generation to read again. At most one
// retry is outstanding per lifecycle — concurrent owners share it — and only
// while this attempt is still the newest one on the current client and ready
// epoch. A newer client, a newer ready generation, and a released claim each
// own convergence themselves, so none of them gets a retry from here.
//
// Every check below decides whether a retry is worth ARMING. Nothing re-checks
// them when it fires, because arming is guarded by a lifecycle record and
// retiring that record cancels the retry with it (closeOwnedHydration).
function scheduleOwnedHydrationRetry(kind: HydrationOwnerKind, ref: string, pending: PendingThreadHydration): void {
  const pendingHydrations = kind === "watched" ? pendingWatchedHydrations : pendingThreadHydrations;
  // A rejection removes only this attempt's own response-cut buffer, and it
  // removes it now rather than a microtask later: the retry scheduled below
  // must be able to see that no attempt is in flight for this ref. A newer
  // attempt already owns the entry, so leave that one — and its retry — alone.
  if (pendingHydrations.get(ref) !== pending) return;
  // The retry may answer with whole rows, which name no older change.
  const { threads, watchedThreads } = threadsStore.getState();
  const shown = (kind === "watched" ? watchedThreads : threads).get(ref);
  const kept = shown && shownWithHeldBackRows(shown, ref, pending);
  if (kept && kept !== shown) (kind === "watched" ? putWatchedThreadModel : putThreadModel)(ref, kept);
  retirePendingHydration(ref, pending, pendingHydrations);
  // A durably deleted target is terminal (see the `deletedRefs` field doc):
  // retire the lifecycle — cancelling its retry and settling any owner — and
  // arm nothing. markThreadDeletedIfFenced recorded the flag on the way here.
  if (threadsStore.getState().deletedRefs.has(ref)) {
    retireOwnedHydration(kind, ref);
    return;
  }
  const client = pending.client;
  const epoch = pending.epoch;
  if (getWiredClient() !== client || getReadyEpoch() !== epoch) return;
  if (!hydrationOwnerActive(kind, ref)) return;
  const owned = openOwnedHydration(kind, ref);
  if (owned.cancelRetry) return;
  // Not ready is not this lifecycle's to pace: that client generation's next
  // ready trigger re-reads what it tracks and retires this record either way.
  if (client.state !== "ready") return;
  owned.retryAttempt += 1;
  owned.cancelRetry = hydrationRetryScheduler(owned.retryAttempt, () => {
    // The whole fire-time fence: this callback belongs to one lifecycle record,
    // and it acts only while that record is still the live one for this ref.
    // See closeOwnedHydration for why nothing else has to be re-checked here.
    if (ownedHydrationsFor(kind).get(ref) !== owned) return;
    owned.cancelRetry = null;
    // Another attempt reached the wire while this retry waited; it owns the
    // next outcome, including scheduling the retry after it. Retirement says
    // nothing about a concurrent attempt, so this one is its own check.
    if (pendingHydrations.has(ref)) return;
    const retried =
      kind === "watched" ? retryWatchedHydration(client, epoch, ref) : retryTrackedHydration(client, epoch, ref);
    void retried.catch(() => {
      // A failed retry schedules the next one through this same path.
    });
  });
}

// The retry action for a real pane or a pinned outbox ref: one targeted
// authoritative refresh, then the same replay gate a resync opens — mutation
// replay stays closed until an authoritative read actually succeeds.
async function retryTrackedHydration(client: AppwireClientLike, epoch: number, ref: string): Promise<void> {
  dispatchableMutationRefs.delete(ref);
  await refreshTrackedThread(client, epoch, ref, true, { intent: hydrationIntentFor(ref) });
  const runtime = getMutationRuntime();
  if (!runtime || getWiredClient() !== client || getReadyEpoch() !== epoch || client.state !== "ready") return;
  if (dispatchableMutationRefs.has(ref)) scheduleMutationDispatch(runtime, [ref]);
}

async function retryWatchedHydration(client: AppwireClientLike, epoch: number, ref: string): Promise<void> {
  await refreshWatchedThread(client, epoch, ref, true);
}

// Both of a fenced refreshThread's fence evaluations owe the ref they cancel
// the same unwind: a Stop-canceled refresh must not leave standing what its
// session banked on the way - the dispatch gate the enqueue path or an
// earlier refresh opened, and the restart-blocking obligation a proven
// snapshot cleared - or the outbox's own later discovery scan would dispatch
// queued mutations on the strength of both despite the acknowledged Stop. The
// ref leaves the dispatchable set, and the obligation re-arms (the forceStop
// tail's own retention rule) until a fresh snapshot proves it can clear.
//
// But only the ref's NEWEST tracked-hydration attempt may unwind (the attempt
// is the caller's own beginThreadHydration stamp): a superseded refresh
// published nothing to bank, and an overtaken one's banking belongs to the
// newer attempt's fresh proof, so a stale cancellation re-arming recovery
// here would clobber a resume that already succeeded - including closing the
// newer attempt's reconciliation out of its own clear, whose captured
// obligation symbol would no longer match. A refresh that never began
// (no attempt) banked nothing either and does not unwind.
function unwindStopCanceledRefresh(ref: string, attempt?: number): void {
  if (attempt === undefined || trackedHydrationAttempts.get(ref) !== attempt) return;
  dispatchableMutationRefs.delete(ref);
  threadsStore.setState((state) => ({
    restartBlockingObligations: new Map(state.restartBlockingObligations).set(ref, Symbol()),
  }));
}

// refreshTrackedThread re-subscribes one real-pane/pinned ref and replaces its
// model wholesale from the fresh snapshot (hydrateThread) — snapshot recovery
// for notifications the old relay missed. A rejection keeps the last published
// model and leaves the next read to this ref's owned retry lifecycle.
interface TrackedRefreshOptions {
  /** Rethrow a failed read instead of leaving recovery to the owned retry. */
  reportFailure?: boolean;
  beforePublish?: () => void;
  reopenOnlyClientMutationId?: string;
  /** The hub refused the held older cursor, so the read must bring a new one. */
  renewsOlderCursor?: boolean;
  intent?: HydrationIntent;
  /** False when the caller already holds a wider completion registration. */
  registerCompletion?: boolean;
  /** Runs when a published model is also current mutation authority. */
  onAuthoritativePublished?: (model: ThreadModel) => void;
  /** Schedule through the transcript-residency scheduler even for a foreground-intent read. */
  paced?: boolean;
  /** A scheduled foreground recovery a cold pane claim can join as its own. */
  adoptable?: boolean;
}

async function refreshTrackedThread(
  client: AppwireClientLike,
  epoch: number,
  ref: string,
  targetedResync: boolean,
  options: TrackedRefreshOptions = {},
): Promise<number | undefined> {
  // The scheduler can join an existing repository end read. Apply the same
  // owner fence as refreshTrackedThreadNow before joining, so a released ref
  // cannot carry that retired read's rejection into the reconnect callback.
  if (!canonicalThreadOwnerActive(ref)) return undefined;
  const intent = options.intent ?? "foreground";
  if (intent !== "background" && !options.paced)
    return refreshTrackedThreadNow(client, epoch, ref, targetedResync, options);
  let attempt: number | undefined;
  const residency = transcriptResidency();
  residency.connection(getReadyEpoch(), getWiredClient()?.state === "ready");
  await residency.scheduleHydration(
    ref,
    intent === "background" ? "background" : "foreground",
    async (signal, scheduledIntent) => {
      attempt = await refreshTrackedThreadNow(
        client,
        epoch,
        ref,
        targetedResync,
        { ...options, intent: scheduledIntent, ...(scheduledIntent === "foreground" ? { adoptable: true } : {}) },
        signal,
      );
    },
    // Recovery needs a fresh read, even when its pending publication claim was
    // retired before the scheduler's issued predecessor has settled.
    targetedResync ? "replace" : "join",
  );
  return attempt;
}

async function refreshTrackedThreadNow(
  client: AppwireClientLike,
  epoch: number,
  ref: string,
  targetedResync: boolean,
  options: TrackedRefreshOptions = {},
  signal?: AbortSignal,
): Promise<number | undefined> {
  const {
    reportFailure = false,
    beforePublish,
    reopenOnlyClientMutationId,
    renewsOlderCursor,
    intent = "foreground",
  } = options;
  const registerCompletion = options.registerCompletion ?? true;
  // Returns the tracked-hydration attempt this refresh began, or undefined
  // when it never began one (an unowned ref, or an in-flight non-targeted
  // predecessor): refreshThread's tail recheck passes that attempt to
  // unwindStopCanceledRefresh, whose currency check needs to know which
  // attempt a cancellation belongs to.
  if (!canonicalThreadOwnerActive(ref)) return undefined;
  // A durably deleted ref is terminal for this tab (see the `deletedRefs`
  // field doc): no cached open, read, or retry may repopulate it.
  if (threadsStore.getState().deletedRefs.has(ref)) return undefined;
  const previous = pendingThreadHydrations.get(ref);
  if (!targetedResync && previous?.client === client && previous.epoch === epoch) return undefined;
  const existing = threadsStore.getState().threads.get(ref);
  const pending = beginThreadHydration(ref, client, existing, epoch);
  const retirePending = () => retirePendingHydration(ref, pending, pendingThreadHydrations);
  signal?.addEventListener("abort", retirePending, { once: true });
  const mutationStateGeneration = mutationStateGenerations.get(ref) ?? 0;
  // No pre-check here: pending.client is this `client` and pending.epoch is this
  // `epoch`, so publishThreadHydration re-decides exactly the same thing one
  // frame later, and returning null from there reconciles nothing either. The
  // gate lives in one place.
  const hydration = readThreadHydration(client, ref, Date.now(), pending, {
    kind: "thread",
    signal,
    renewsOlderCursor,
  }).then((result) => {
    if (signal?.aborted) return null;
    // Evaluated synchronously immediately before publication, with no await in
    // between: a canceled read never reaches putThreadModel, the
    // mutation-authority publication, or capture of the current Stop obligation.
    try {
      beforePublish?.();
    } catch (error) {
      // A Stop that lands while the refreshed read is still in flight cancels
      // HERE, before publication: the rejection propagates out of this
      // refresh's await and back through refreshThread's, so it never reaches
      // the tail recheck whose catch carried the unwind before. This
      // evaluation must unwind the canceled refresh itself, or the state
      // recovery banked before it - the open dispatch gate, the cleared
      // restart-blocking obligation - stays standing for the outbox's own
      // later discovery scan to dispatch against despite the acknowledged
      // Stop. The unwind carries this attempt so only the ref's newest
      // hydration performs it: a superseded read's late cancellation is
      // still its caller's honest rejection, but it banked nothing, and the
      // newer attempt owns the ref's convergence from fresh state.
      unwindStopCanceledRefresh(ref, pending.attempt);
      throw error;
    }
    if (isDiscardedReadResult(pending, result.model)) return pending.baseModel ?? null;
    return publishAndReconcileThreadHydration(
      ref,
      pending,
      result,
      reopenOnlyClientMutationId,
      intent === "background" && foregroundHolds(ref) > 0 ? "foreground" : intent,
      options.onAuthoritativePublished,
      mutationStateGeneration,
    );
  });
  if (registerCompletion) registerHydrationSettlement(ref, hydration);
  const hasPublishedModel = displayConfirmedLive(threadsStore.getState().threads.get(ref));
  // A failed targeted predecessor may already have removed `previous`.
  // Keep the newest targeted read adoptable by the still-active initial
  // caller until a sufficient model has actually published.
  const trackForActiveLifecycle =
    !hasPublishedModel &&
    (previous !== undefined || targetedResync || intent === "background" || options.adoptable === true);
  if (trackForActiveLifecycle) {
    inflightHydrates.start(ref, hydration, client, epoch);
  }
  try {
    const model = await hydration;
    if (model && intent === "foreground" && isMutationPinned(ref)) {
      dispatchableMutationRefs.add(ref);
      if (!targetedResync && client === getWiredClient() && epoch === getReadyEpoch())
        wakeForegroundDuringRecovery(ref);
    }
  } catch (error) {
    if (reportFailure) throw error;
    // The stale model stays published. Convergence is the owned hydration
    // lifecycle's job now (scheduleOwnedHydrationRetry, above).
  } finally {
    signal?.removeEventListener("abort", retirePending);
    retirePendingHydration(ref, pending, pendingThreadHydrations);
  }
  return pending.attempt;
}

// refreshWatchedThread is the watched-owner mirror of refreshTrackedThread.
async function refreshWatchedThread(
  client: AppwireClientLike,
  epoch: number,
  ref: string,
  targetedResync: boolean,
): Promise<void> {
  if ((watchRefCounts.get(ref) ?? 0) <= 0) return;
  const generation = watchGenerations.get(ref) ?? 0;
  const previous = pendingWatchedHydrations.get(ref);
  if (!targetedResync && previous?.client === client && previous.epoch === epoch) return;
  const includeTurns = watchIncludeTurns.get(ref) ?? false;
  const pending = beginWatchedHydration(
    ref,
    client,
    threadsStore.getState().watchedThreads.get(ref),
    epoch,
    includeTurns,
  );
  // Same as refreshTrackedThread: publishWatchedHydration re-decides this.
  const hydration = readThreadHydration(client, ref, Date.now(), pending, { kind: "watched", includeTurns }).then(
    ({ model, sourceBootGeneration }) =>
      isDiscardedReadResult(pending, model)
        ? (pending.baseModel ?? null)
        : publishWatchedHydration(ref, pending, model, includeTurns, generation, sourceBootGeneration),
  );
  const hasPublishedModel = threadsStore.getState().watchedThreads.has(ref);
  const hasSufficientPublishedModel =
    hasPublishedModel && (!includeTurns || (watchHydratedIncludeTurns.get(ref) ?? false));
  // Rich watched callers need the same adoption path as open callers,
  // and a published lean model is not sufficient for includeTurns.
  const trackForActiveLifecycle =
    (previous !== undefined && !hasPublishedModel) || (targetedResync && !hasSufficientPublishedModel);
  if (trackForActiveLifecycle) {
    inflightWatchHydrates.start(ref, hydration, client, epoch, includeTurns);
  }
  try {
    await hydration;
  } catch {
    // Same rationale as the real-pane path above.
  } finally {
    retirePendingHydration(ref, pending, pendingWatchedHydrations);
  }
}

// handleReady re-subscribes every currently-tracked ref by default, or only
// targetRef when a relay-recovery hint names one thread. Either path subscribes
// additively and replaces its model wholesale from the fresh snapshot
// (hydrateThread) — snapshot recovery for notifications the old relay missed.
// The full-set path fires on every client.onReady transition into "ready",
// including the very first — a no-op in practice, since nothing is tracked
// yet that early in the app's lifecycle — and every reconnect after it. Also
// called directly (not via onReady) from rewireClient below, for the case
// where a client swap lands on a client that is ALREADY ready — onReady only
// fires on a FUTURE transition, never retroactively for a client that
// reached "ready" before this store ever subscribed to it (see
// rewireClient's own comment).
async function handleReady(
  client: AppwireClientLike,
  epoch: number,
  targetRef?: string,
  // The targeted tail dispatches every dispatchable record of the target in
  // FIFO order, which is right when the caller is user intent on that session.
  // A caller that must not do that - a background note save, which must not
  // submit other pending mutations for the session - passes
  // `suppressTargetDispatch`; `false` suppresses the schedule. Evaluated
  // synchronously at the scheduling point, after every await.
  // `reopenOnlyClientMutationId` narrows the reconciliation's reopen to the
  // one record for the same caller: a background note retry must not return an
  // unrelated blocked row to submitting (#1716).
  options?: {
    suppressTargetDispatch?: () => boolean;
    reopenOnlyClientMutationId?: string;
    replayAcceptedCopies?: boolean;
    /** Shared across a discovered-ref fan-out so the outer replay sees them. */
    authoritativePublishedRefs?: Set<string>;
    /** The caller's outer replay pass covers this ref. */
    deferReplay?: boolean;
    /** Discovery permission to pace a targeted read when no pane holds it. */
    paced?: boolean;
  },
): Promise<void> {
  const targetedResync = targetRef !== undefined;
  if (targetRef) dispatchableMutationRefs.delete(targetRef);
  else daemonlessResends.clear();
  const runtime = getMutationRuntime();
  const discoveredPinnedRefs =
    runtime && !targetedResync
      ? runtime.start.then(() => runtime.storage.listTargetRefs()).catch(() => [] as string[])
      : Promise.resolve<string[]>([]);
  const refs = new Set<string>(
    targetRef ? [targetRef] : [...pendingThreadHydrations.keys(), ...backgroundHeldRefs(), ...mutationPinnedRefs()],
  );
  if (!targetRef) {
    for (const [ref, model] of threadsStore.getState().threads) {
      if (displayConfirmedLive(model) || (canonicalThreadOwnerActive(ref) && model.history?.failed !== undefined)) {
        refs.add(ref);
      }
    }
  }
  // The count map is the watch-holder authority: it holds a ref whose first
  // read failed before publishing a model, with no pending attempt left.
  const watchRefs = targetRef ? new Set([targetRef]) : new Set(watchRefCounts.keys());
  const authoritativePublishedRefs = options?.authoritativePublishedRefs ?? new Set<string>();
  const paceRef = (ref: string) => foregroundHolds(ref) === 0 && (!targetedResync || options?.paced === true);
  await Promise.all([
    ...Array.from(refs, (ref) =>
      refreshTrackedThread(client, epoch, ref, targetedResync, {
        reopenOnlyClientMutationId: options?.reopenOnlyClientMutationId,
        intent: hydrationIntentFor(ref),
        paced: paceRef(ref),
        onAuthoritativePublished: () => {
          authoritativePublishedRefs.add(ref);
        },
      }),
    ),
    ...Array.from(watchRefs, (ref) => refreshWatchedThread(client, epoch, ref, targetedResync)),
  ]);

  if (
    !isCurrentMutationRuntime(runtime) ||
    getWiredClient() !== client ||
    getReadyEpoch() !== epoch ||
    client.state !== "ready"
  )
    return;
  const replayRefs = new Set(refs);
  if (!targetedResync) {
    const alreadyHydrated = new Set(refs);
    const discovered = await discoveredPinnedRefs;
    // A pin is a fact about this runtime's storage, while rejoining is a fact
    // about this connection generation. This scan is a real IndexedDB read,
    // so reset or reconnect can land inside it; re-check both owners before
    // mutating the shared pin set or putting reads on the wire.
    if (!isCurrentMutationRuntime(runtime)) return;
    for (const ref of discovered) pinMutationRef(ref);
    for (const ref of discovered) replayRefs.add(ref);
    if (getWiredClient() !== client || getReadyEpoch() !== epoch || client.state !== "ready") return;
    await Promise.all(
      discovered
        .filter((ref) => !alreadyHydrated.has(ref))
        .map((ref) =>
          handleReady(client, epoch, ref, {
            authoritativePublishedRefs,
            deferReplay: true,
            paced: true,
          }),
        ),
    );
    if (
      !isCurrentMutationRuntime(runtime) ||
      getWiredClient() !== client ||
      getReadyEpoch() !== epoch ||
      client.state !== "ready"
    )
      return;
  }
  if (!targetedResync) {
    dispatchReadyClient = client;
    dispatchReadyEpoch = epoch;
    await runtime.outbox.connectionReady();
    if (options?.replayAcceptedCopies) {
      for (const ref of replayRefs) {
        failedAcceptedCopyReplays.delete(ref);
        if (authoritativePublishedRefs.has(ref)) {
          acceptedCopyReplayRefs.add(ref);
          runAcceptedCopyReplay(runtime, ref, false);
          continue;
        }
        // A saved session publishes no live mutation authority, so nothing there
        // proves a payload replay is safe (a peer's queue verb resumes a retired
        // daemon): ask the journal for its retained copies instead, naming each
        // copy's own threadId, and leave them when the hub cannot answer.
        runAcceptedCopyReplay(runtime, ref, true);
      }
    }
  } else if (targetRef && dispatchableMutationRefs.has(targetRef) && (options?.suppressTargetDispatch?.() ?? true)) {
    scheduleMutationDispatch(runtime, [targetRef]);
  }
  if (!targetedResync || !targetRef || options?.deferReplay === true) return;
  const authoritative = authoritativePublishedRefs.has(targetRef);
  if (authoritative && acceptedCopyReplayRefs.has(targetRef)) {
    // One replay per ref per reconnect. Leaving the flag set made every later
    // targeted resync of this ref replay every accepted copy again, because an
    // empty authoritative set makes each of them eligible. The flag exists to
    // cover the reconnect, not to become a permanent re-send policy.
    acceptedCopyReplayRefs.delete(targetRef);
    runAcceptedCopyReplay(runtime, targetRef, false);
  } else {
    retryFailedAcceptedCopyReplay(runtime, targetRef, authoritative);
  }
}

// A replay that failed resolved nothing, and a healthy ref may see no other
// read that asks, so the ref keeps its claim to one until a replay succeeds.
// Discovery scans and resyncs retry it, at a distance that widens with each
// failure: a hub can refuse the same copy for as long as it waits.
const failedAcceptedCopyReplays = new Map<string, { failures: number; retryAt: number }>();

function runAcceptedCopyReplay(runtime: MutationRuntime, ref: string, statusOnly: boolean): void {
  runtime.dispatcher.reconcileAcceptedCopies(ref, new Set(), { statusOnly }).then(
    () => {
      if (isCurrentMutationRuntime(runtime)) failedAcceptedCopyReplays.delete(ref);
    },
    () => {
      if (!isCurrentMutationRuntime(runtime)) return;
      const failures = (failedAcceptedCopyReplays.get(ref)?.failures ?? 0) + 1;
      // The first retry takes the next opportunity, later ones wait up to a minute.
      const delay = Math.min(2_000 * (2 ** (failures - 1) - 1), 60_000);
      failedAcceptedCopyReplays.set(ref, { failures, retryAt: performance.now() + delay });
    },
  );
}

function retryFailedAcceptedCopyReplay(runtime: MutationRuntime, ref: string, authoritative: boolean): void {
  const failed = failedAcceptedCopyReplays.get(ref);
  if (!failed || performance.now() < failed.retryAt) return;
  // The attempt in flight owns the claim until it answers.
  failed.retryAt = Number.POSITIVE_INFINITY;
  // Only a live read proves a payload replay safe; a status ask always is.
  runAcceptedCopyReplay(runtime, ref, !authoritative);
}

// rewireClient is the single place this store's onNotification/onReady
// handlers move to a new client. It is idempotent (a no-op once `client` is
// already the wired one) and is triggered two ways:
//   - reactively, by the connectionStore.subscribe() call below, the moment
//     connectionStore's own client reference changes — this is what fixes
//     the bug this whole describe block in threads.test.ts is named after:
//     a manual retry (shell/ConnectionBanner.tsx) that swaps in a fresh
//     AppwireClient used to leave this store's handlers attached to the now-
//     dead client until some pane happened to call an action, silently
//     starving every already-open pane of live deltas in the meantime.
//   - defensively, from requireClient() below, for the (never exercised in
//     practice, since this module's own top-level subscribe() call below
//     runs at import time, before any action can possibly run) case where
//     an action reaches requireClient() before that subscription has taken
//     effect.
// teardownWiring retires the current connection generation: its handlers are
// unsubscribed and its generation-scoped bookkeeping (epochs, wire
// subscriptions, owned hydrations, dispatch state) is cleared. rewireClient
// calls it before wiring the next client; detachClient calls it when
// connectionStore drops its client entirely. Both leave wiredClient not yet
// updated by the caller, so a stale firing between the two calls still sees
// the outgoing client's identity (never a half-swapped one).
function teardownWiring(): void {
  const outgoingClient = getWiredClient();
  const epoch = advanceReadyEpoch();
  residencyIfCreated?.connection(epoch, false);
  threadsStore.setState({ mutationAuthorityRefs: new Set(), mutationSnapshotRefs: new Set() });
  // Old leases belong to the outgoing client. The next hydration joins the
  // replacement client's membership without affecting activity owners.
  releaseThreadSubscriptions();
  // The subscription registry belongs to the outgoing connection too: retire
  // its handlers rather than letting them fire for a client this store no
  // longer holds.
  if (outgoingClient) retireThreadSubscriptions(outgoingClient);
  retireAllOwnedHydrations();
  dispatchReadyClient = null;
  dispatchReadyEpoch = -1;
  dispatchableMutationRefs.clear();
  // A carried row describes a queue transition this connection observed. The
  // next connection re-learns it from its own frames rather than inheriting a
  // row whose retirement evidence it never saw.
  consumedQueueRows.clear();
  unwireNotification?.();
  unwireNotification = null;
  unwireReady?.();
  unwireReady = null;
}

function rewireClient(client: AppwireClientLike): void {
  if (client === getWiredClient()) return;
  teardownWiring();
  setWiredClient(client);
  // Wire the shared subscription registry here, at connection time, so its
  // notification handler is registered once per connection instead of on the
  // first store action that happens to acquire a thread subscription.
  wireThreadSubscriptions(client);
  unwireNotification = client.onNotification(handleNotification);
  unwireReady = client.onReady(
    readyGenerationCallback(client, getWiredClient, () => {
      const epoch = advanceReadyEpoch();
      const replayAcceptedCopies = replayAcceptedCopiesOnReady;
      replayAcceptedCopiesOnReady = false;
      residencyIfCreated?.connection(epoch, true);
      threadsStore.setState({ mutationAuthorityRefs: new Set(), mutationSnapshotRefs: new Set() });
      // onReady is the SAME client reconnecting: its old connection's
      // subscriptions are server-side gone too, even though the client object
      // survives. handleReady re-subscribes the still-tracked refs.

      retireAllOwnedHydrations();
      dispatchReadyClient = null;
      dispatchReadyEpoch = -1;
      dispatchableMutationRefs.clear();
      invalidateHeldHistoriesForReconnect();
      void handleReady(client, getReadyEpoch(), undefined, { replayAcceptedCopies });
    }),
  );
  // onReady only fires on a FUTURE transition into "ready" (AppwireClient/
  // FakeClient both dispatch it from within setState/emitStateChange) — it
  // does NOT fire retroactively for a client that is already ready by the
  // time we subscribe. A manual retry's fresh client is typically already
  // ready at this point (ConnectionBanner awaits the new client's own
  // connect() before ever handing it to connectionStore.connect()), so
  // without this, swapping to an already-ready client would never
  // re-subscribe/re-hydrate this store's tracked refs at all.
  if (client.state === "ready") {
    const replayAcceptedCopies = replayAcceptedCopiesOnReady;
    replayAcceptedCopiesOnReady = false;
    residencyIfCreated?.connection(getReadyEpoch(), true);
    invalidateHeldHistoriesForReconnect();
    void handleReady(client, getReadyEpoch(), undefined, { replayAcceptedCopies });
  }
}

// detachClient tears the wiring down when connectionStore loses its client
// (state.client === null — a disconnect or reset). Without it wiredClient
// keeps pointing at the last client and its onNotification/onReady handlers
// stay registered, so a detached client that later reaches "ready" still
// passes readyGenerationCallback's currentClient() guard (which reads
// wiredClient) and runs handleReady for a connection this store no longer
// holds (issue #1749).
function detachClient(): void {
  teardownWiring();
  setWiredClient(null);
}

// A new connection (a reconnect, or a swapped-in client that is already
// ready) cannot be trusted to tell a live merge from a replace by identity
// alone: the daemon it lands on can report the very same boot generation,
// epoch and incarnation the client already held, even though entries were
// missed over the gap (task-15-report.md's "Live-merge gap" concern). Every
// v6 model this store still holds is therefore marked invalid before the
// reconnect's re-read goes out, so that read always replaces whole history
// rather than merging by version. A no-op the first time a client ever
// connects: nothing is tracked yet.
//
// The same connection change also invalidates the resumeOnlyFoldable bit: it
// is the PREVIOUS connection's answer (applyThreadResumeRequirement stamped it
// on a snapshot that connection produced), and the hub's connection-recovery
// fence can refuse a folded turn/start on the new connection. Clearing it here
// - the store's single connection-generation hook - is what keeps a send from
// folding from a bit the current connection has not re-stamped; a fresh read
// on the current connection restores folding.
function invalidateHeldHistoriesForReconnect(): void {
  const { threads, watchedThreads } = threadsStore.getState();
  for (const [ref, model] of threads) {
    if (!displayConfirmedLive(model)) continue;
    const next = invalidateResumeOnlyForReconnect(model.history ? invalidateHistory(model) : model);
    if (next !== model) putThreadModel(ref, next);
  }
  for (const [ref, model] of watchedThreads) {
    const next = invalidateResumeOnlyForReconnect(model.history ? invalidateHistory(model) : model);
    if (next !== model) putWatchedThreadModel(ref, next);
  }
}

// Clears the retained resumeOnlyFoldable bit: the outgoing connection's answer
// on a reconnect, and the shut-down snapshot a status fold ended. A model with
// an absent or already-false bit is returned in place, so neither caller writes
// for the sessions that were not foldable.
function invalidateResumeOnlyForReconnect(model: ThreadModel): ThreadModel {
  return model.resumeOnlyFoldable === true ? { ...model, resumeOnlyFoldable: false } : model;
}

// The single reactive trigger for rewireClient: every connectionStore
// change is checked for a (possibly new) client, and rewireClient itself
// no-ops unless the reference actually changed — so this fires harmlessly
// on state-only changes (e.g. a client's own onStateChange mirroring) too.
// Registered once, at module load, same lifetime as this module's other
// singleton bookkeeping (the thread owners, wiredClient, ...).
let replayAcceptedCopiesOnReady = false;
const acceptedCopyReplayRefs = new Set<string>();
const pendingConsumedSettlements = new Map<string, Set<string>>();
// Queue rows another client's transition consumed, kept visible here because
// this client never held a local copy of them. One entry per ref owns both the
// rows and the array the projection reads, so the array stays the same identity
// until the rows change and invalidation is a single delete.
// `leftAfterRead` is the newest read asked for when a row was last added.
type ConsumedQueueRows = {
  rows: Map<string, ConsumedQueueEntry>;
  list: ConsumedQueueEntry[] | undefined;
  leftAfterRead: number;
};
const consumedQueueRows = new Map<string, ConsumedQueueRows>();

function invalidateConsumedQueueRows(ref: string): void {
  const entry = consumedQueueRows.get(ref);
  if (entry) entry.list = undefined;
}

function consumeQueueRows(
  ref: string,
  previous: ThreadModel | undefined,
  consumed: readonly string[],
  nextQueue?: ThreadModel["queue"],
): boolean {
  const queue = previous?.queue;
  if (!queue) return false;
  // A daemon that omits consumedClientMutationIds still removes the entry it
  // promoted. The disappearance is then the only evidence the user's message
  // left the queue, so carry it rather than let it vanish for the rest of the
  // delivery wait. Retirement stays gated on a current authoritative snapshot,
  // exactly as for an entry this frame named.
  const disappeared = new Set<string>();
  if (consumed.length === 0 && nextQueue) {
    const stillQueued = new Set(nextQueue.ids ?? []);
    for (const id of queue.ids ?? []) if (!stillQueued.has(id)) disappeared.add(id);
    if (disappeared.size === 0) return false;
  } else if (consumed.length === 0) return false;
  const consumedIds = new Set(consumed);
  let entry = consumedQueueRows.get(ref);
  let added = false;
  for (let index = 0; index < (queue.ids?.length ?? 0); index += 1) {
    // Test membership on the raw id first: the shared reader canonicalizes the
    // selection arrays, which is wasted work for a row we do not carry.
    const clientMutationId = queue.clientMutationIds?.[index];
    const queued = queueEntryAt(queue, index);
    const { entryId } = queued;
    if (!entryId) continue;
    const carried = consumedIds.has(clientMutationId ?? "");
    // A disappeared entry is carried only when it names the client mutation
    // that produced it: retirement reads that identity, and a row nothing can
    // retire is the permanent-Delivering bug this whole path exists to end.
    const vanished = disappeared.has(entryId) && !!clientMutationId;
    if (!carried && !vanished) continue;
    entry ??= { rows: new Map(), list: undefined, leftAfterRead: 0 };
    if (!entry.rows.has(entryId)) {
      added = true;
      entry.leftAfterRead = threadReadSequences.get(ref) ?? 0;
    }
    entry.list = undefined;
    entry.rows.set(entryId, {
      entryId,
      clientMutationId: clientMutationId ?? "",
      text: queued.text,
      textComplete: queued.fullText !== undefined,
      imageCount: queued.imageCount,
      fileCount: queued.fileCount,
      skillNames: queued.skillNames,
      commandNames: queued.commandNames,
    });
  }
  if (entry && entry.rows.size > 0) consumedQueueRows.set(ref, entry);
  return added;
}

// The consumed rows still awaiting an authoritative replacement. A published,
// current, mutation-authoritative snapshot that records the entry's own
// identity settles them: the projection hides them from then on. So does a
// read that no longer lists the entry as waiting (retireUnlistedQueueRows).
const NO_CONSUMED_QUEUE_ENTRIES: ConsumedQueueEntry[] = [];

export function consumedQueueEntriesFor(ref: string): ConsumedQueueEntry[] {
  const entry = consumedQueueRows.get(ref);
  if (!entry) return NO_CONSUMED_QUEUE_ENTRIES;
  if (entry.list) return entry.list;
  // Stable for the pending stack's snapshot comparison: rebuilt only when a
  // new consumption changes the rows, never on a plain read.
  entry.list = [...entry.rows.values()];
  return entry.list;
}

// Retire carried rows the model proves landed. Called from the publication
// path, never from a render, so a discarded concurrent render cannot delete a
// row that never reached the screen.
function pruneConsumedQueueRows(ref: string, model: ThreadModel | undefined): void {
  const entry = consumedQueueRows.get(ref);
  if (!entry) return;
  // A drain or promotion records its own mutation id and names the queue
  // entries it owns, so an entry is delivered when a recorded owner claims it.
  // The consumed entry's own id is the fallback for direct delivery.
  const recorded = transcriptMutationIds(model);
  const owners = new Set<string>();
  for (const mutation of model?.pendingMutations ?? []) {
    if (!recorded.has(mutation.clientMutationId)) continue;
    for (const id of mutation.queueEntryIds ?? []) owners.add(id);
  }
  // A recorded item that inherited the consumed entry's conversation input is
  // the same proof once the consuming pending mutation has settled.
  for (const id of recordedInputLineage(model)) {
    owners.add(id.startsWith("client:") ? id.slice("client:".length) : id);
  }
  // A retired input will never be recorded, so it is the other way a carried
  // row ends. The daemon prefixes its own input ids with "client:".
  for (const id of model?.conversationProvenance?.retiredInputs ?? []) {
    owners.add(id.startsWith("client:") ? id.slice("client:".length) : id);
  }
  let changed = false;
  for (const [entryId, row] of entry.rows) {
    if (!recorded.has(row.clientMutationId) && !owners.has(entryId) && !owners.has(row.clientMutationId)) continue;
    entry.rows.delete(entryId);
    changed = true;
  }
  if (!changed) return;
  if (entry.rows.size === 0) consumedQueueRows.delete(ref);
  else invalidateConsumedQueueRows(ref);
}

// A page without any row may come from a session that has not loaded its
// history. A delta carries only what changed, so the held rows count there.
function pageHasRows(response: ThreadReadResponse, published: ThreadModel): boolean {
  const page = response.deltaOnly === true ? published.history?.turns : response.thread.turns;
  return page?.some((turn) => (turn.items?.length ?? 0) > 0) === true;
}

// Whether a read shows the session as it is: a daemon answered, or none runs
// and the saved history is all there is. Saved history that stands in for a
// failed live read may be older than what another tab has already seen.
function tellsSessionState(response: ThreadReadResponse, published: ThreadModel): boolean {
  return (
    pageHasRows(response, published) &&
    (response.thread.evener.mutationStateAuthoritative === true || servedWithoutDaemon(response))
  );
}

// Retire carried rows that a read shows wait no longer. The daemon lists an
// input as queued or pending until the transcript records it, so a live
// session's read that lists it as neither proves that it is recorded or
// canceled, also when the message lies before the page. A read asked for
// before the entry left the queue may be older than that change, and an empty
// page may come from a session that has not loaded its history: neither proves
// anything. A delta repeats the queue and the pending set but not the held rows.
function retireUnlistedQueueRows(
  ref: string,
  read: PendingThreadHydration,
  response: ThreadReadResponse,
  published: ThreadModel,
): void {
  const entry = consumedQueueRows.get(ref);
  if (!entry || read.readSequence <= entry.leftAfterRead) return;
  const { evener, status } = response.thread;
  if (
    evener.mutationStateAuthoritative !== true ||
    evener.resumeRequired === true ||
    status.type === "restartRequired" ||
    status.type === "notLoaded"
  )
    return;
  if (!pageHasRows(response, published)) return;
  const waiting = new Set([...(evener.queue?.ids ?? []), ...(evener.queue?.clientMutationIds ?? [])]);
  for (const mutation of evener.pendingMutations ?? []) {
    waiting.add(mutation.clientMutationId);
    for (const id of mutation.queueEntryIds ?? []) waiting.add(id);
  }
  const before = entry.rows.size;
  for (const [entryId, row] of entry.rows) {
    if (!waiting.has(entryId) && !waiting.has(row.clientMutationId)) entry.rows.delete(entryId);
  }
  if (entry.rows.size === before) return;
  if (entry.rows.size === 0) consumedQueueRows.delete(ref);
  else invalidateConsumedQueueRows(ref);
}

function forgetConsumedQueueRows(ref: string): void {
  consumedQueueRows.delete(ref);
  acceptedCopyReplayKeys.delete(ref);
}

// A consumed queue identity retires only when an accepted authoritative
// snapshot shows the message is no longer queued, pending, recorded, or
// waiting on a retired input. The queue frame that named the consumption keeps
// the copy visible until then.
function settleConsumedFromModel(runtime: MutationRuntime, ref: string, model: ThreadModel): void {
  // The same delivery-evidence settle the read paths run: an accepted live
  // frame can be the FIRST place a foreign consumer's delivery appears (no
  // local consumer record means no storage-change callback fires), so this
  // publication moment settles the refused promote here too.
  const evidence = settledSourceIds(model);
  void runtime.storage
    .retireDeliveredPromoteRecoveries(ref, evidence)
    .then((retired) => {
      if (retired.length > 0) {
        notifyMutationPersistence([ref]);
        runtime.outbox.announceCrossTabWork(ref);
      }
    })
    .catch(() => {
      // A later accepted snapshot runs the same retirement.
    });
  const pending = pendingConsumedSettlements.get(ref);
  // An input the daemon names as retired will never be recorded, so it settles
  // without any transcript evidence. A cancellation announces itself only this
  // way - a promotion's queue frame carries its consumed ids, a cancellation's
  // frame carries none - and a session this client never typed into has no
  // recorded clientMutationId to wait for at all.
  const retiredInputs = new Set(
    (model.conversationProvenance?.retiredInputs ?? []).map((id) =>
      id.startsWith("client:") ? id.slice("client:".length) : id,
    ),
  );
  // A recorded identity is already visible: the daemon retires a FAILED input
  // whose failure turn it recorded, and settling that would delete the row
  // while the transcript shows the failure.
  const recorded = transcriptMutationIds(model);
  const candidates = new Set(pending ?? []);
  for (const id of retiredInputs) if (!recorded.has(id)) candidates.add(id);
  if (candidates.size === 0) return;
  const settled = [...candidates].filter((id) => retiredInputs.has(id));
  const present = transcriptMutationIds(model);
  // Without a recorded user item the replacement is not visible yet; keep the
  // display copy rather than blinking the message out between the two states.
  if (present.size > 0) {
    for (const id of model.queue?.clientMutationIds ?? []) present.add(id);
    for (const mutation of model.pendingMutations ?? []) present.add(mutation.clientMutationId);
    for (const id of candidates) {
      if (!present.has(id) && !retiredInputs.has(id)) settled.push(id);
    }
  }
  if (settled.length === 0) return;
  for (const id of settled) pending?.delete(id);
  if (pending && pending.size === 0) pendingConsumedSettlements.delete(ref);
  void runtime.dispatcher
    .reconcileIdentities(settled)
    .then((removed) => {
      // A consumed message can also have been canceled: only one that the
      // history names, under its own id or through its replacement, counts.
      const delivered = deliveredSourceIds(model);
      announceRecorded(
        runtime,
        removed.filter((record) => delivered.has(effectiveWireId(record))),
      );
      return refreshMutationPins(runtime, [ref]);
    })
    .catch(() => {
      // A later accepted snapshot retries the same identity settlement.
    });
}

connectionStore.subscribe((state) => {
  if (state.client?.state !== "ready") replayAcceptedCopiesOnReady = true;
  const current = threadsStore.getState();
  if (
    state.client?.state !== "ready" &&
    (current.mutationAuthorityRefs.size > 0 || current.mutationSnapshotRefs.size > 0)
  ) {
    threadsStore.setState({ mutationAuthorityRefs: new Set(), mutationSnapshotRefs: new Set() });
  }
  if (state.client) rewireClient(state.client);
  else if (getWiredClient() !== null) detachClient();
});

// requireClient reads the client connection.ts wired via
// connectionStore.getState().connect(client) — threads.ts has no
// connect() of its own in the locked interface, so it rides connection.ts's
// single wiring point. The one thing that is threads-specific is the
// defensive rewireClient() call (see above), so it takes only the shared
// resolver and routes every client read through this rewire-aware wrapper -
// nothing here hands out a bare port whose request/onNotification would
// silently skip the rewire.
const { requireClient: resolveCurrentClient } = connectedClientPort("threads");
function requireClient(): AppwireClientLike {
  const client = resolveCurrentClient();
  rewireClient(client);
  return client;
}

// Fork requests whose answer never came, for the life of this page. Pressing
// the same fork again asks for the session the hub may already have made.
const unansweredForks = new UnansweredForks();

interface CompactionBaseline {
  instanceId?: string;
  incarnation?: string;
  newestPosition?: ThreadItemPosition;
  maxEntryIndex?: number;
  compactionKeys: Set<string>;
}

function isCompactionItem(item: Pick<ItemModel, "type" | "eventKind">): boolean {
  return (
    item.eventKind === "compaction" ||
    item.eventKind === "context_compaction" ||
    item.type === "compaction" ||
    item.type === "contextCompaction"
  );
}

function compactionItemKey(item: Pick<ItemModel, "id" | "transcriptKey" | "overlayKey">): string {
  return item.overlayKey ?? item.transcriptKey ?? item.id;
}

function threadItemsForCompaction(model: ThreadModel): ItemModel[] {
  const items: ItemModel[] = [];
  for (const turn of model.turns) items.push(...turn.items);
  if (model.history && model.history.turns !== model.turns) {
    for (const turn of model.history.turns) items.push(...turn.items);
  }
  return items;
}

function captureCompactionBaseline(model: ThreadModel | undefined): CompactionBaseline | undefined {
  if (!model) return undefined;
  let newestPosition: ThreadItemPosition | undefined;
  let maxEntryIndex: number | undefined;
  const compactionKeys = new Set<string>();
  for (const item of threadItemsForCompaction(model)) {
    if (!item.overlayKey && item.position && (!newestPosition || comparePositions(item.position, newestPosition) > 0)) {
      newestPosition = item.position;
    }
    if (
      item.transcriptEntryIndex !== undefined &&
      (maxEntryIndex === undefined || item.transcriptEntryIndex > maxEntryIndex)
    ) {
      maxEntryIndex = item.transcriptEntryIndex;
    }
    if (isCompactionItem(item)) compactionKeys.add(compactionItemKey(item));
  }
  return {
    instanceId: model.instanceId,
    incarnation: model.history?.incarnation,
    newestPosition,
    maxEntryIndex,
    compactionKeys,
  };
}

function isThreadCompacting(model: ThreadModel): boolean {
  return (
    model.status.type === "active" && !model.runningTurnId && !model.activeTurnId && Boolean(model.capabilities.send)
  );
}

function compactionObservedSince(baseline: CompactionBaseline | undefined, after: ThreadModel | undefined): boolean {
  if (!after) return false;
  if (baseline?.instanceId && after.instanceId && baseline.instanceId !== after.instanceId) return false;
  if (baseline?.incarnation && after.history?.incarnation && baseline.incarnation !== after.history.incarnation) {
    return false;
  }
  if (isThreadCompacting(after)) return true;
  if (!baseline) return false;
  for (const item of threadItemsForCompaction(after)) {
    if (!isCompactionItem(item)) continue;
    if (item.overlayKey) {
      if (!baseline.compactionKeys.has(item.overlayKey)) return true;
      continue;
    }
    if (item.position && baseline.newestPosition) {
      if (comparePositions(item.position, baseline.newestPosition) > 0) return true;
      continue;
    }
    if (item.transcriptEntryIndex !== undefined && baseline.maxEntryIndex !== undefined) {
      if (item.transcriptEntryIndex > baseline.maxEntryIndex) return true;
      continue;
    }
    if (!baseline.compactionKeys.has(compactionItemKey(item))) return true;
  }
  return false;
}

// One request on the wired client, with a wire Conflict reported as ConflictError.
async function requestMappingConflict<M extends MethodName>(
  method: M,
  params: MethodTypes[M]["params"],
): Promise<MethodTypes[M]["result"]> {
  const client = requireClient();
  try {
    return await client.request(method, params);
  } catch (err) {
    throw mapConflict(err);
  }
}

// waitForReadyOrRewire resolves once EITHER `client` itself fires its own
// onReady (the common case: the SAME client's automatic reconnect backoff
// lands) OR connectionStore's wired client identity changes out from under
// it (the rarer case: a manual retry - shell/ConnectionBanner.tsx - swaps in
// a genuinely different client while this one is still waiting), or rejects
// once `timeoutMs` elapses with neither. Always cleans up both subscriptions
// and the timer on whichever path settles first.
//
// Subscribes fresh to THIS client's own onReady on every call rather than
// sharing one module-level promise across callers: a single shared promise
// that only ever resolves once per client would need active re-arming every
// time the client leaves "ready" again, and a client that starts out ready
// (the common case - ConnectionBanner's manual retry awaits connect() before
// handing the client to connectionStore.connect()) gives that re-arming
// nothing to trigger off of. A fresh per-call subscription needs no such
// bookkeeping and is correct for every reconnect, not just the first.
function waitForReadyOrRewire(client: AppwireClientLike, timeoutMs: number): Promise<void> {
  return new Promise<void>((resolve, reject) => {
    const timer = setTimeout(() => {
      cleanup();
      reject(new ClientNotReadyError(`threads store: timed out waiting for a ready client after ${timeoutMs}ms`));
    }, timeoutMs);
    const unwireReady = client.onReady(() => {
      cleanup();
      resolve();
    });
    const unsubscribeSwap = connectionStore.subscribe((state) => {
      if (state.client && state.client !== client) {
        cleanup();
        resolve();
      }
    });
    function cleanup(): void {
      clearTimeout(timer);
      unwireReady();
      unsubscribeSwap();
    }
  });
}

// requireReadyClient waits out a reconnect rather than failing the caller
// with AppwireClient's synchronous "cannot call ... while reconnecting"
// rejection - the wait-and-retry shape that used to be hand-duplicated four
// times across ensureThread/watchThread's retry loops below, extracted once
// here and reused by both those call sites and the read-only actions
// (listJobs, listTasks, jobOutput, listModels, loadOlderTurns) that gate on
// it directly.
//
// Issue #195's RCA: transport-level queuing (in client.ts) was rejected as
// unsafe - a queued call retried blind across a reconnect could double-fire
// a non-idempotent mutation whose first attempt the server may already be
// executing. Read-only calls carry no such risk, so instead of queuing at
// the transport, callers that can safely blind-retry wait HERE for the
// client to become ready (or be rewired to one that already is), then issue
// one direct request() against a client already confirmed ready. Mutations
// (setModel, rename, compact, ..., and the outbox's own
// enqueueMutationIntent gate) deliberately do NOT call this - they keep
// AppwireClient's synchronous rejection, so a caller retrying a mutation
// whose first attempt may already be executing server-side can never have
// both attempts land. A composer message pressed while the client is away
// does not wait here either: its first attempt waits in the outbox (see
// waitsForConnection). The one mutation that does wait here is
// enqueueMutationIntent's storage-failure fallback send
// (dispatchMutationDirectly): it reuses ONE clientMutationId across its
// attempts, so the daemon dedups a replay and the double-land reason above
// does not hold.
//
// Loops rather than waiting once: a rewire mid-wait can land on a client
// that is ALSO not yet ready (a fresh client still mid-handshake), so this
// re-arms the wait on whatever client is current until one is actually
// ready or the shared deadline (not reset per iteration) elapses. Always
// returns the CURRENT client (a fresh requireClient() read) once ready,
// never one read before the wait.
//
// Bounded by timeoutMs so a genuinely-down hub cannot hang a caller forever:
// on timeout, throws ClientNotReadyError (protocol/errors.ts) rather than
// AppwireClient's own rejection text, so a caller can tell "gave up after
// waiting" apart from "rejected immediately" - and so friendlyErrorMessage/
// errorKind (protocol/errors.ts) still classify it as hub-unreachable for a
// caller that wants the same friendly message either way (see
// stores/activitySummary.ts's refreshRoot).
const REQUIRE_READY_TIMEOUT_MS = 15_000;

async function requireReadyClient(timeoutMs = REQUIRE_READY_TIMEOUT_MS): Promise<AppwireClientLike> {
  const deadline = Date.now() + timeoutMs;
  let client = requireClient();
  while (client.state !== "ready") {
    const remaining = deadline - Date.now();
    if (remaining <= 0) {
      throw new ClientNotReadyError(`threads store: timed out waiting for a ready client after ${timeoutMs}ms`);
    }
    await waitForReadyOrRewire(client, remaining);
    client = requireClient();
  }
  return client;
}

function replaceThread(
  models: ReadonlyMap<string, ThreadModel>,
  ref: string,
  update: (model: ThreadModel) => ThreadModel,
): ReadonlyMap<string, ThreadModel> {
  const current = models.get(ref);
  if (!current) return models;
  return shardedMap(models).with(ref, update(current));
}

export const threadsStore = createStore<ThreadsStoreState>(() => ({
  threads: ShardedMap.empty(),
  mutationWriteStalled: false,
  mutationReconciliationFailures: new Set(),
  mutationReconciliationStorageBlocked: new Set(),
  restartBlockingObligations: new Map(),
  mutationAuthorityRefs: new Set(),
  mutationSnapshotRefs: new Set(),
  transientRefusalPaces: new Map(),
  pendingProjectionLoadedRefs: new Set(),
  resumedIdentities: new Map(),
  resumeFailures: new Map(),
  stoppingRefs: new Set(),
  frameTimes: new Map(),
  hydrations: new Map(),
  localOpenings: new Map(),
  watchedThreads: ShardedMap.empty(),
  deletedRefs: new Set(),
  repairingRefs: new Set(),
  cacheLifetimes: new Map(),
  clearInFlight: undefined,

  clearResumedIdentity(ref) {
    // The pane followed the identity: its follow effect calls this, so this is
    // where a mid-swap Stop registration ends (see resumeSwapTargets). The user
    // is now on the resumed ref, and a Stop there names it directly.
    endResumeSwap(ref);
    threadsStore.setState((state) => {
      if (!state.resumedIdentities.has(ref)) return {};
      const resumedIdentities = new Map(state.resumedIdentities);
      resumedIdentities.delete(ref);
      return { resumedIdentities };
    });
  },

  async ensureThread(ref) {
    let client = requireClient();
    const count = foregroundHolds(ref);
    if (count === 0) {
      ensureGenerations.set(ref, (ensureGenerations.get(ref) ?? 0) + 1);
      beginCanonicalThreadClaim(ref, true);
      // A pinned model keeps its lifetime after the last pane releases it.
      ensureCacheLease(ref);
    }
    const generation = ensureGenerations.get(ref) ?? 0;
    holdForeground(ref);
    syncTranscriptResidencyOwners(ref);
    if (count === 0) acquireCacheLifetimeForeground(ref);
    syncThreadSubscription(ref, client);
    // Already hydrated: no re-read. The exception is a clear-suppressed ref
    // whose new explicit foreground lifetime owes an authoritative hydration
    // even while its stale display model is still resident.
    const displayed = threadsStore.getState().threads.get(ref);
    if (displayed !== undefined && !needsClearLifetimeReconciliation(ref)) {
      // Another mounted reader already owns the live bodies, so this claim
      // joins its display instead of arming a second hydration. A fresh
      // foreground lifetime over a cache-backed display still owes a
      // confirming read: the model may be a background-pruned projection, and
      // the load seam below reconciles it with the durable outline. An
      // ordinary live model is its own display and needs no re-read, but a
      // cache-painted model carries no live status and cannot answer
      // live-only session fields such as skills.
      if (count > 0) return;
      // A live-confirmed model needs no re-read unless a background pass
      // stripped its recorded bodies (an outline peer's identity rows, or a
      // legacy peer's omitted heavy bodies).
      if (displayConfirmedLive(displayed) && !needsBackgroundBodyRefresh(ref, displayed)) {
        // A retained display can still owe a queued reconnect read.
        residencyIfCreated?.promoteQueuedHydration(ref);
        return;
      }
    }
    // A fresh foreground lifetime over a background-pruned projection holds
    // that projection's notices back until the durable rows restore the
    // recorded bodies or the online grace expires.
    if (
      displayed !== undefined &&
      count === 0 &&
      hasOutlineSession(ref) &&
      hasPrunedIdentityRows(displayed) &&
      !needsClearLifetimeReconciliation(ref) &&
      !inflightHydrates.has(ref) &&
      client.state === "ready"
    ) {
      heldBackgroundOverlays.set(ref, filterOverlayNotices(displayed.overlay, true));
      const stripped = filterOverlayNotices(displayed.overlay, false);
      const shown =
        displayed.history === undefined
          ? { ...displayed, overlay: stripped }
          : withDisplay(displayed, displayed.history, stripped);
      putThreadModel(ref, shown);
    } else if (displayed === undefined || !displayConfirmedLive(displayed)) {
      // Yield one microtask before issuing a cold wire read so a same-tick
      // claim handoff (such as a pane's layout-committed readView superseding
      // its initial mount effect) retires without sending a duplicate read.
      await Promise.resolve();
      if (ensureGenerations.get(ref) !== generation || foregroundHolds(ref) <= 0) return;
    }

    const claimEpoch = getReadyEpoch();

    // The claim's hydration epoch, observed when the pane claimed the ref.
    // A ready transition during the claim's own read meets the same
    // contract as before the seam: handleReady refreshes the pending
    // hydration, and the re-arm loop below replaces an attempt whose
    // publish was refused. A held model arms at the current epoch, since a
    // ready pass has already gone by and nothing would replace a stale
    // arming that serves it. The creator alone chooses the base and publishes,
    // and a joiner sees the shell (threads.has) or the hydration
    // (inflightHydrates) and joins that instead.
    const currentBeforeRead = needsClearLifetimeReconciliation(ref)
      ? undefined
      : threadsStore.getState().threads.get(ref);
    let cachedBase: ThreadModel | undefined = currentBeforeRead;

    const startHydration = (
      hydrationClient: AppwireClientLike,
      hydrationEpoch: number,
    ): Promise<ThreadModel | null> => {
      const storeModel = needsClearLifetimeReconciliation(ref) ? undefined : threadsStore.getState().threads.get(ref);
      const pending = beginThreadHydration(ref, hydrationClient, cachedBase ?? storeModel, hydrationEpoch);
      const mutationStateGeneration = mutationStateGenerations.get(ref) ?? 0;
      const hydration = readThreadHydration(hydrationClient, ref, Date.now(), pending, { kind: "thread" })
        .then(async (result) => {
          const model = await publishAndReconcileThreadHydration(
            ref,
            pending,
            result,
            undefined,
            undefined,
            undefined,
            mutationStateGeneration,
          );
          // A message queued while this read was in flight found the ref not
          // yet dispatchable, so its enqueue discovery left it waiting.
          // Reconciliation has now opened the gate; deliver it here rather
          // than on the outbox's next periodic scan.
          const runtime = getMutationRuntime();
          if (model && runtime) scheduleMutationDispatch(runtime, [ref]);
          return model;
        })
        .finally(() => {
          retirePendingHydration(ref, pending, pendingThreadHydrations);
        });
      // .finally() re-throws inflight's own rejection on ITS OWN returned
      // promise — a separate object from `inflight` — so without a catch
      // here a failed hydrate becomes an unhandled rejection on top of the
      // one every caller already observes via `await inflight` below.
      // The pane's initial claim settles the same registration a tracked
      // refresh does: a pane that closes while the claim is pending and
      // reopens over the shell the background lease preserves observes the
      // claim's settlement from its own pending open instead of riding the
      // backstop. Replacement ownership is unchanged (the identity check and
      // displacement below), and the claim's own post-hydration re-open
      // excludes this registration from its wait (see exceptRegistration), so
      // the certification still promotes rather than self-certifying.
      registerHydrationSettlement(ref, hydration);
      inflightHydrates.start(ref, hydration, hydrationClient, hydrationEpoch);
      return hydration;
    };

    // A cold or cache-preview foreground claim adopts compatible queued
    // recovery work instead of issuing a second read after that queued task
    // frees a slot. Clear reconciliation needs its own authoritative base,
    // and a confirmed model still needing its bodies is refreshed by the
    // foreground read below; both retire an unstarted queued task instead.
    if (needsClearLifetimeReconciliation(ref)) {
      if (!inflightHydrates.has(ref)) residencyIfCreated?.removed(ref);
    } else if (displayed === undefined || !displayConfirmedLive(displayed)) {
      residencyIfCreated?.promoteQueuedHydration(ref);
    } else if (!inflightHydrates.has(ref)) {
      residencyIfCreated?.removed(ref);
    }
    let inflight = inflightHydrates.get(ref);
    if (!inflight) inflight = startHydration(client, cachedBase !== undefined ? getReadyEpoch() : claimEpoch);
    cachedBase = undefined; // the claim's arming consumed the shell; every re-arm reads the current model
    try {
      for (;;) {
        const inflightClient = inflightHydrates.client(ref) ?? client;
        const inflightEpoch = inflightHydrates.epoch(ref) ?? getReadyEpoch();
        try {
          const model = await inflight;
          if (model) {
            return;
          }
        } catch (err) {
          const replacement = inflightHydrates.get(ref);
          const lifecycleActive = ensureGenerations.get(ref) === generation && foregroundHolds(ref) > 0;
          if (lifecycleActive && replacement && replacement !== inflight) {
            inflight = replacement;
            continue;
          }
          if (lifecycleActive && displayConfirmedLive(threadsStore.getState().threads.get(ref))) return;
          // Release is terminal even when the failed read belongs to an old
          // connection. A reconnect cannot re-arm a pane that no longer exists.
          if (!lifecycleActive) return;
          // Durable deletion is the other terminal: return the result of the
          // lifecycle scheduleOwnedHydrationRetry already retired (see the
          // `deletedRefs` field doc) instead of re-arming another read.
          if (threadsStore.getState().deletedRefs.has(ref)) return;
          if (getWiredClient() !== inflightClient || getReadyEpoch() !== inflightEpoch) {
            if (displayConfirmedLive(threadsStore.getState().threads.get(ref))) return;
            // requireReadyClient re-reads the CURRENT client on the way out,
            // so a client captured before the wait is never stamped onto a
            // hydration that outlived it. Same shape as the re-arm below and
            // as both of watchThread's.
            client = await requireReadyClient();
            if (ensureGenerations.get(ref) !== generation || foregroundHolds(ref) <= 0) return;
            inflight = inflightHydrates.get(ref) ?? startHydration(client, getReadyEpoch());
            continue;
          }
          // A terminal history failure published onto a cached model keeps the
          // mounted claim and readable cache on this ready epoch without
          // auto-retrying; the next ready pass refreshes the still-owned model.
          if (
            isTranscriptHistoryFailedError(err) &&
            threadsStore.getState().threads.get(ref)?.history?.failed !== undefined
          ) {
            return;
          }
          // Same client, same ready epoch: the read failed in transport, not
          // because this pane lost the ref. The failed attempt owns one
          // scheduled retry for this owner generation, and every concurrent
          // owner waits on that one lifecycle rather than reading again here.
          const owned = ownedThreadHydrations.get(ref);
          if (owned?.generation !== hydrationOwnerGeneration("thread", ref)) throw err;
          const settled = await owned.firstHydration;
          if (settled?.history?.failed !== undefined) return;
          // Fall through to the shared re-arm below: it returns when the claim
          // is gone or a model published, and otherwise rejoins the newest
          // attempt on the current client.
        }

        if (foregroundHolds(ref) <= 0) return;
        if (displayConfirmedLive(threadsStore.getState().threads.get(ref))) return;
        if (threadsStore.getState().deletedRefs.has(ref)) return;

        client = await requireReadyClient();
        if (foregroundHolds(ref) <= 0) return;
        // Recheck after the possibly-long ready wait: a deletion fence can
        // land while this loop is waiting out a reconnect, and a ref known
        // deleted must not start another read on becoming ready.
        if (threadsStore.getState().deletedRefs.has(ref)) return;
        inflight = inflightHydrates.get(ref);
        if (!inflight) inflight = startHydration(client, getReadyEpoch());
      }
    } catch (err) {
      // This call's own claim (the increment above) never landed: undo it
      // via the same releaseThread() a caller would otherwise use, so a
      // caller that retries ensureThread() after a failure and then
      // releases exactly once (the normal mount/retry/unmount lifecycle)
      // doesn't strand a phantom refcount that keeps a never-hydrated ref
      // "tracked" forever (scanned by handleNotification on every
      // notification, with no pane left to ever release it). Reusing
      // releaseThread() rather than hand-rolling the decrement also means
      // its own <=0 guard already makes this safe if a concurrent
      // releaseThread() consumed this exact claim first.
      if (ensureGenerations.get(ref) === generation && foregroundHolds(ref) > 0) {
        threadsStore.getState().releaseThread(ref);
      }
      throw err;
    }
  },

  async releaseThreadAndWait(ref) {
    threadsStore.getState().releaseThread(ref);
  },

  releaseThread(ref) {
    const count = foregroundHolds(ref);
    if (count <= 0) return; // never tracked, or already released
    releaseForeground(ref);
    syncTranscriptResidencyOwners(ref);
    if (count > 1) return;
    // Other holders keep the subscription alive, and a lease released just
    // below cannot be retired through, so mark the released pane's pending
    // acquisition before the store drops its own hold. A reopened pane then
    // issues its own read instead of adopting an answer it never asked for
    // and cannot fence against its own model.
    if (pendingThreadHydrations.has(ref)) threadSubscriptions.get(ref)?.lease.retirePendingAcquisition();
    syncThreadSubscription(ref);
    releaseSubagentRows(ref);
    if (canonicalThreadOwnerActive(ref)) {
      // Final visible departure keeps completed outline rows with the
      // background owner (useThreadClaim.handoff.test.tsx) while reclaiming
      // evictable hydrated bodies and flushing any debounced live write.
      if (isEntryTranscriptBackgroundOnly(ref)) reclaimOutlineBodiesForBackground(ref);
      return;
    }
    // Release is terminal for this owner generation: cancel its scheduled
    // retry and wake anything still awaiting its first model.
    retireCanonicalThreadIfUnowned(ref);
    // A pending read belongs to this released pane lifecycle. Retire it
    // before a new ensureThread(ref) can claim the same ref; the old promise's
    // identity-guarded finally blocks must not remove a newer hydration.
    inflightHydrates.delete(ref);
    trackedHydrationCompletions.delete(ref);
    const pending = pendingThreadHydrations.get(ref);
    if (pending) retirePendingHydration(ref, pending, pendingThreadHydrations);
    // The Stop generation is the one per-ref structure release must NOT tear
    // down: it is the only cancellation evidence fences captured elsewhere
    // read, and those fences have no registered lifetime to prune against.
    // Retention is what lets a fence captured before a Stop keep firing after
    // the ref's last holder lets go (see the map's own comment above).
    // A watched lifecycle may still hold this ref (watchRefCounts), and its
    // model stays; only the pane's own tracking goes. Unsubscribe the wire
    // subscription when this was the last holder of either kind, so the hub
    // stops relaying a thread nobody renders and its relay can idle out.

    // frameTimes is dropped in lockstep — an untracked ref has no business
    // holding onto a liveness trace a future ensureThread() of the same ref
    // should start fresh, the same way it re-reads a fresh model.
    removeThreadModel(ref);
    // With the last tracked holder gone, the repair flag follows unless a
    // watched lifecycle still holds the ref.
    clearThreadRepairingIfUnowned(ref);
  },

  // watchThread is the transcript/tools stream's own sanctioned addition:
  // an additive, leaner (includeTurns:false) subscription to a child
  // thread for a delegate card's live view, refcounted
  // independently of ensureThread's own counter and stored in watchedThreads.
  async watchThread(ref, opts) {
    let client = requireClient();
    const wantTurns = opts?.includeTurns ?? false;
    if ((watchRefCounts.get(ref) ?? 0) === 0) {
      watchGenerations.set(ref, (watchGenerations.get(ref) ?? 0) + 1);
    }
    const generation = watchGenerations.get(ref) ?? 0;
    watchRefCounts.set(ref, (watchRefCounts.get(ref) ?? 0) + 1);
    syncThreadSubscription(ref, client);
    // Monotonic per-ref turns flag: once any watcher wants turns, keep them
    // for every watcher until the last release (yd16 §4.2).
    const hadTurns = watchIncludeTurns.get(ref) ?? false;
    const needTurns = hadTurns || wantTurns;
    watchIncludeTurns.set(ref, needTurns);
    const tracked = threadsStore.getState().watchedThreads.has(ref);
    // Upgrading: this ref is already tracked lean but this caller wants turns.
    // A fresh rich re-read is required because the .has(ref)/inflight-dedup
    // short-circuits below (which exist only to share ONE read across
    // concurrent first-mounts) would otherwise return the already-hydrated
    // lean model, which has no turns.
    const upgrading = tracked && wantTurns && !hadTurns;
    if (tracked && !upgrading) return; // already hydrated at the level we need

    const startHydration = (hydrationClient: AppwireClientLike): Promise<ThreadModel | null> => {
      const hydrationEpoch = getReadyEpoch();
      const pending = beginWatchedHydration(
        ref,
        hydrationClient,
        threadsStore.getState().watchedThreads.get(ref),
        hydrationEpoch,
        needTurns,
      );
      const hydration = readThreadHydration(hydrationClient, ref, Date.now(), pending, {
        kind: "watched",
        includeTurns: needTurns,
      })
        .then(({ model, sourceBootGeneration }) =>
          publishWatchedHydration(ref, pending, model, needTurns, generation, sourceBootGeneration),
        )
        .finally(() => {
          retirePendingHydration(ref, pending, pendingWatchedHydrations);
        });
      inflightWatchHydrates.start(ref, hydration, hydrationClient, hydrationEpoch, needTurns);
      return hydration;
    };

    let inflight = inflightWatchHydrates.get(ref);
    const inflightHasTurns = inflightWatchHydrates.includeTurns(ref);
    // A rich caller cannot share a lean request already in flight: the
    // response would be structurally missing the turns it requested. A
    // lean caller may share a rich request because the richer snapshot is
    // sufficient for both callers.
    if (!inflight || (needTurns && !inflightHasTurns)) inflight = startHydration(client);

    for (;;) {
      const inflightClient = inflightWatchHydrates.client(ref) ?? client;
      const inflightEpoch = inflightWatchHydrates.epoch(ref) ?? getReadyEpoch();
      try {
        const model = await inflight;
        if (model) return;
      } catch (err) {
        const replacement = inflightWatchHydrates.get(ref);
        const lifecycleActive = (watchRefCounts.get(ref) ?? 0) > 0 && (watchGenerations.get(ref) ?? 0) === generation;
        if (lifecycleActive && replacement && replacement !== inflight) {
          inflight = replacement;
          continue;
        }
        const hydrated = threadsStore.getState().watchedThreads.get(ref);
        if (lifecycleActive && hydrated && (!needTurns || (watchHydratedIncludeTurns.get(ref) ?? false))) return;
        // Durable deletion is terminal for this watcher (see the `deletedRefs`
        // field doc), and it is checked here - before the client/epoch branch
        // below, exactly as ensureThread does - so a fenced rejection that
        // coincides with a rewire returns instead of starting another read
        // against a ref already known deleted.
        if (threadsStore.getState().deletedRefs.has(ref)) return;
        if (getWiredClient() !== inflightClient || getReadyEpoch() !== inflightEpoch) {
          if ((watchRefCounts.get(ref) ?? 0) <= 0 || (watchGenerations.get(ref) ?? 0) !== generation) return;
          if (hydrated && (!needTurns || (watchHydratedIncludeTurns.get(ref) ?? false))) return;
          client = await requireReadyClient();
          inflight = inflightWatchHydrates.get(ref) ?? startHydration(client);
          continue;
        }
        // Release is terminal for this watcher generation, same as above.
        if (!lifecycleActive) return;
        // Same client, same ready epoch: the watcher still owns this ref, so
        // its own lifecycle reads again. Same contract as ensureThread above.
        const owned = ownedWatchedHydrations.get(ref);
        if (owned?.generation !== generation) throw err;
        await owned.firstHydration;
        // Fall through to the shared re-arm below, which re-checks the
        // rich/lean requirement a published model has to satisfy.
      }

      if ((watchRefCounts.get(ref) ?? 0) <= 0 || (watchGenerations.get(ref) ?? 0) !== generation) return;
      const hydrated = threadsStore.getState().watchedThreads.get(ref);
      if (hydrated && (!needTurns || (watchHydratedIncludeTurns.get(ref) ?? false))) return;
      if (threadsStore.getState().deletedRefs.has(ref)) return;

      client = await requireReadyClient();
      // Recheck after the possibly-long ready wait: a deletion fence can land
      // while this loop waits out a reconnect, and a ref known deleted must
      // not start another read on becoming ready.
      if (threadsStore.getState().deletedRefs.has(ref)) return;
      inflight = inflightWatchHydrates.get(ref);
      const currentInflightHasTurns = inflightWatchHydrates.includeTurns(ref);
      if (!inflight || (needTurns && !currentInflightHasTurns)) inflight = startHydration(client);
    }
  },

  releaseWatchedThread(ref) {
    const count = watchRefCounts.get(ref) ?? 0;
    if (count <= 0) return; // never tracked, or already released
    if (count > 1) {
      watchRefCounts.set(ref, count - 1);
      return;
    }
    watchRefCounts.delete(ref);
    syncThreadSubscription(ref);
    retireOwnedHydration("watched", ref);
    watchGenerations.set(ref, (watchGenerations.get(ref) ?? 0) + 1);
    // A retired lifecycle must not lend its pending hydrate to a new watcher.
    // The old promise may still settle, but its generation check prevents it
    // from publishing into the new lifecycle.
    inflightWatchHydrates.delete(ref);
    const pending = pendingWatchedHydrations.get(ref);
    if (pending) retirePendingHydration(ref, pending, pendingWatchedHydrations);
    // Drop the monotonic turns flag with the last watcher so a future watch of
    // the same ref starts lean again (yd16 §4.2).
    watchIncludeTurns.delete(ref);
    watchHydratedIncludeTurns.delete(ref);
    // The open-pane lifecycle may still hold this ref; only when it is gone
    // too does the wire subscription have no remaining holder.

    removeWatchedThreadModel(ref);
    // With the last watcher gone, the repair flag follows unless a tracked
    // pane still holds the ref.
    clearThreadRepairingIfUnowned(ref);
  },

  async refreshThread(ref, beforePublish): Promise<void> {
    const deadline = Date.now() + REQUIRE_READY_TIMEOUT_MS;
    let client: AppwireClientLike;
    do {
      const remaining = deadline - Date.now();
      if (remaining <= 0) {
        throw new ClientNotReadyError("threads store: timed out waiting for a ready client");
      }
      await requireReadyClient(remaining);
      client = requireClient();
    } while (client.state !== "ready");
    const attempt = await refreshTrackedThread(client, getReadyEpoch(), ref, true, {
      reportFailure: true,
      beforePublish,
    });
    // beforePublish was evaluated before publication, but reconciliation above
    // runs asynchronously after it. A Stop acknowledged in that window must
    // cancel the dispatch this refresh earned too, exactly as handleReady's
    // targeted tail rechecks its own fence at the scheduling point. The
    // rejection lands only after publication, so what the refresh earned on
    // the way is unwound with it: publication opened the ref's dispatch gate
    // and reconciliation may have cleared its recovery-blocked obligation,
    // and a later outbox discovery would dispatch queued mutations on the
    // strength of both if the fence left them banked.
    try {
      beforePublish?.();
    } catch (error) {
      // Stop canceled this refresh, so its earned dispatchability goes with
      // it: close the gate and re-arm recovery (the forceStop tail's own
      // retention rule) until a fresh snapshot proves it can clear - but only
      // while this refresh is still the ref's newest hydration attempt. An
      // overtaken refresh's cancellation is its caller's honest rejection,
      // while the newer attempt's fresh proof owns the ref now; unwinding
      // here would re-arm recovery over it, closing the newer attempt's
      // reconciliation out of its own clear.
      unwindStopCanceledRefresh(ref, attempt);
      throw error;
    }
    const runtime = getMutationRuntime();
    if (runtime) scheduleMutationDispatch(runtime, [ref]);
  },

  resumeSession(ref) {
    return resumeFencedForSend(ref);
  },

  async reconnectHarness(ref) {
    const model = threadsStore.getState().threads.get(ref);
    if (!model || !needsHarnessReconnect(model)) return;
    // Loading saved history must leave queued prompts for an explicit retry.
    await cancelUnattemptedMutations(ref);
    const client = await requireReadyClient();
    await client.resumeThread(ref);
    await threadsStore.getState().refreshThread(ref);
  },

  async loadOlderTurns(ref, afterRefusal = false) {
    beginHistoryHold(ref);
    try {
      // A shell's cursor belongs to whichever window the reconcile settles on;
      // paging below a shell the gap rule is about to replace races that
      // replacement (spec, "Scroll-back"). Scroll-back waits for the read.
      if (threadsStore.getState().cacheLifetimes.get(ref)?.shell) return;
      // Read-only, so it waits out a reconnect (issue #195's RCA) instead of
      // failing with AppwireClient's synchronous "cannot call ... while
      // reconnecting" rejection - see requireReadyClient's own comment.
      await requireReadyClient();
      await trackedHydrationCompletions.get(ref);
      const client = await requireReadyClient();
      const capturedEpoch = getReadyEpoch();
      const model = threadsStore.getState().threads.get(ref);
      if (!model) return;
      const capturedRef = model.ref;
      const capturedCursor = model.olderCursor;
      const capturedFrontier = model.olderFrontier;
      const gap = hubOutlineGap(ref, model);
      const capturedHydrations = threadsStore.getState().hydrations.get(ref) ?? 0;
      const capturedPageGeneration = olderPageGeneration(ref);
      // The same ownership/epoch/generation guard the server path uses, applied
      // before any local publication and before issuing a reconciliation.
      const stillOwned = (): boolean => {
        const current = threadsStore.getState().threads.get(ref);
        return (
          current !== undefined &&
          getWiredClient() === client &&
          getReadyEpoch() === capturedEpoch &&
          current.ref === capturedRef &&
          current.olderCursor === capturedCursor &&
          current.olderFrontier === capturedFrontier &&
          comparePositions(hubOutlineGap(ref, current)?.before, gap?.before) === 0 &&
          (threadsStore.getState().hydrations.get(ref) ?? 0) === capturedHydrations &&
          olderPageGeneration(ref) === capturedPageGeneration &&
          !pendingThreadHydrations.has(ref) &&
          !threadsStore.getState().deletedRefs.has(ref)
        );
      };
      if (!stillOwned()) return;
      // Never manufacture a wire cursor from a display-only boundary.
      if (!capturedCursor && !gap) return;
      const savedPageRequest = savedFallbackPageParams(model, ref, gap?.before);
      const local = localOutlineSession(ref);
      // A renewed cursor stands above the held rows. Rows held in memory end at
      // the model's edge, and a durable range at its own.
      const held = local && model.olderRebase ? local.oldest : local ? undefined : olderPageBefore(model);
      const rebase = model.capabilities?.pageBefore ? held : undefined;
      const publish = (next: ThreadModel) => {
        advanceOlderPageGeneration(ref, capturedPageGeneration);
        putThreadModel(ref, next);
        const nextCursor = threadsStore.getState().threads.get(ref)?.olderCursor;
        if (nextCursor !== undefined && outlineHydratorFor(ref) !== undefined) {
          void prefetchOlderOutlineChunk(ref, nextCursor).catch(() => {
            // A missed prefetch is only a slower next page, never a lost one.
          });
        }
      };
      // A memory-only page can be older than the latest authoritative read.
      // If the model rejects it, ask for the range again under that read.
      if (!local && capturedCursor && !gap && !savedPageRequest && !rebase) {
        const prefetched = takePrefetchedOlderPage(ref, capturedCursor);
        if (prefetched) {
          const merged = mergeOlderItemPage(model, prefetched);
          if (merged !== model) {
            publish(merged);
            return;
          }
        }
      }
      let page: OlderPage | undefined;
      try {
        const params = savedPageRequest ?? olderItemsParams(ref, capturedCursor, client, gap?.before ?? rebase);
        page = await readOlderPage(client, params, stillOwned);
      } catch (error) {
        if (isStaleCursorError(error)) {
          if (!stillOwned()) return;
          const refused = threadsStore.getState().threads.get(ref);
          if (refused && capturedCursor && !savedPageRequest) putThreadModel(ref, refuseOlderCursor(refused));
          if (afterRefusal) return;
          await refreshTrackedThread(client, capturedEpoch, capturedRef, true, { renewsOlderCursor: true });
          // The demand goes on from the read's cursor, if the read brought one.
          const reread = threadsStore.getState().threads.get(ref);
          if (reread?.olderCursor && olderFrontierOf(reread) !== "unknown")
            await threadsStore.getState().loadOlderTurns(ref, true);
          return;
        }
        throw error;
      }
      // A concurrent releaseThread() may have dropped this ref while the page
      // was in flight; don't resurrect it. Re-read (rather than reusing
      // `model`) so a live notification that arrived during the await isn't
      // clobbered by prepending onto a stale snapshot.
      if (!page || !stillOwned()) return;
      const resp = page.response;
      // Saved and gap pages extend the display without writing the cache.
      if (gap || savedPageRequest || historyFallback(resp)) {
        const current = threadsStore.getState().threads.get(ref);
        if (!current) return;
        const merged = mergeOlderItemPage(current, resp);
        // A short page can still leave a gap between the saved prefix and the tail.
        if (gap && !resp.nextCursor && merged !== current && merged.history?.invalidatedAtGeneration === undefined)
          gap.session.gapFilled = true;
        advanceOlderPageGeneration(ref, capturedPageGeneration);
        putThreadModel(ref, merged);
        return;
      }
      // The hub page borders the durable range, not necessarily the live tail.
      // Once stored, only the requesting reader walks across that boundary.
      const outcome = local && (await page.stash);
      const current = threadsStore.getState().threads.get(ref);
      if (!current || !stillOwned() || (local && localOutlineSession(ref) !== local)) return;
      if (local && outcome !== "applied") {
        // An unchanged cursor keeps the pager's demand alive. Reuse a page
        // refused by storage, but fetch again if its authority was rejected.
        if (outcome === "skipped" && capturedCursor)
          local.prefetchedOlder.set(capturedCursor, { response: resp, requested: true });
        return;
      }
      publish(local ? withOlderFrontier(current, resp.nextCursor) : mergeOlderItemPage(current, resp));
    } finally {
      await endHistoryHold(ref);
    }
  },

  async send(ref, text, attachments, skillNames, commandNames, mentions, compositionOwnerId, onEnqueued) {
    const stopBarrier = captureComposerStopBarrier(ref);
    const clientMutationId = await sendMutationIntent(
      await composerMutationIntent(
        ref,
        "send",
        { text, attachments, skillNames, commandNames, mentions },
        compositionOwnerId,
      ),
      stopBarrier,
    );
    if (clientMutationId !== undefined) onEnqueued?.(clientMutationId);
  },

  async continueTurn(ref, expectedTurnId) {
    // The one shared decision is re-read here, synchronously, at activation:
    // the render's captured button state is not authority. The canonical
    // latest turn, the clicked turn's current failure, the pending owner and
    // its readiness all enter the same gate the end-cap renders.
    const model = threadsStore.getState().threads.get(ref);
    if (!model) return;
    // Identity alone is not a failure. An authoritative refresh can keep the
    // same latest turn id and drop its error (or replace the turn), so the
    // activation resolves the current turn by that id and requires it to still
    // carry the failure the captured action belonged to.
    const currentTurn = model.turns.find((turn) => turn.id === expectedTurnId);
    const pending = retryPendingInputNow(ref);
    const decision = retryEligibility({
      clickedTurnId: expectedTurnId,
      thread: model,
      clickedTurnFailed: currentTurn !== undefined && isTurnError(currentTurn.error),
      pendingMutations: pending.pendingMutations,
      pendingMutationsReady: pending.pendingMutationsReady,
      // Browser Retry is durably routed: the enqueue funnel owns the live
      // client requirement and surfaces its refusal to the press. Moving that
      // check into eligibility would turn a reported failure into a silent
      // no-op, so the browser offers the action and the funnel answers.
      serviceReady: true,
    });
    if (!decision.allowed) return;
    // An ordinary Send/press marks the composer's shared submission guard
    // before its durable row is visible in the projection. Retry must join that
    // guard, not only its own read, or a press in that window would admit a
    // continuation that dispatches after the new message. The same guard
    // refuses a second Retry press while this one's enqueue is in flight.
    if (!beginSharedSubmission(ref)) return;
    const stopBarrier = captureComposerStopBarrier(ref);
    try {
      await sendMutationIntent(
        {
          ...(await composerMutationIntent(ref, "send", { text: TURN_CONTINUATION_TEXT })),
          preserveComposer: true,
        },
        stopBarrier,
      );
    } finally {
      endSharedSubmission(ref);
    }
  },

  async steer(ref, text, attachments, skillNames, commandNames, mentions, compositionOwnerId) {
    const stopBarrier = captureComposerStopBarrier(ref);
    await enqueueMutationIntent(
      await composerMutationIntent(
        ref,
        "steer",
        { text, attachments, skillNames, commandNames, mentions },
        compositionOwnerId,
      ),
      undefined,
      "enqueue",
      stopBarrier,
    );
  },

  async queue(ref, text, attachments, skillNames, commandNames, mentions, compositionOwnerId) {
    // A queue is composer input too: mark the shared guard for the enqueue's
    // window so Retry cannot enqueue a continuation ahead of the queued row
    // becoming visible in the projection.
    const release = markInputSubmission(ref);
    const stopBarrier = captureComposerStopBarrier(ref);
    try {
      await sendMutationIntent(
        await composerMutationIntent(
          ref,
          "queue",
          { text, attachments, skillNames, commandNames, mentions },
          compositionOwnerId,
        ),
        stopBarrier,
      );
    } finally {
      release();
    }
  },

  async interrupt(ref) {
    const runningTurnId = trackedThreadModel(ref)?.runningTurnId;
    cancelPendingUserIntents(ref);
    // Same mid-swap reach as forceStop's cancel above: a Stop pressed on the
    // old ref while a resume is moving its rows to the resumed ref must cancel
    // the moved rows too, or the message delivers under a Stop.
    await cancelResumeSwapTarget(resumeSwapTargetFor(ref));
    // Stop is session-scoped, always. Naming a turn here could only ever make
    // Stop fail: the id is missing in the windows Stop matters most -- a turn
    // the session started for itself, a boundary between two turns of one
    // drain, a cold client -- and stale in the race where a turn rolls over
    // between the click and the request. Neither refusal is what the button
    // means. "Stop" means stop what you are doing. The page keeps the turn for
    // itself: a Stop that got no answer must not go again to a later one.
    await enqueueMutation(
      ref,
      "turn/interrupt",
      { ref, expectedInstanceId: expectedInstanceID(ref) },
      { method: "turn/interrupt" },
      undefined,
      // The click is the cancel moment (stop-cancellation-outbox §4): the
      // ref's non-attempted rows turn "canceled" in the same transaction that
      // enqueues the interrupt, so both are durable or neither is.
      "interruptAndCancel",
      (record) => mutationRuntime?.dispatcher.noteStoppedTurn(record, runningTurnId),
    );
  },

  async drainAsSteer(ref, text, attachments, skillNames, commandNames, mentions, compositionOwnerId) {
    const stopBarrier = captureComposerStopBarrier(ref);
    await enqueueMutationIntent(
      await composerMutationIntent(
        ref,
        "drain",
        { text, attachments, skillNames, commandNames, mentions },
        compositionOwnerId,
      ),
      undefined,
      "enqueue",
      stopBarrier,
    );
  },

  async promoteQueuedAsSteer(ref, index, expectedEntryId, display, sourceMutationId) {
    // The entry id is the precondition that matters: it names the message being
    // promoted, so a queue that shifted underneath is caught without needing a
    // turn id that would only add a second way to fail. The optimistic input
    // carries the row's images too: the projection's steering arm reads this
    // input while the promotion is in flight (and after a refusal), and a
    // text-only input would zero the merged row's image count for exactly the
    // window in which the entry's Edit must stay refused.
    // The optimistic input previews the composition the promoted message
    // becomes. Locally staged attachments are dehydrated exactly like a
    // composer send's: the bytes stay in the record's attachments, and only the
    // markers and identity ride the payload. A queue row staged on another
    // client has no outbox Blob here, so the daemon's own preview is the only
    // copy of its bytes this client holds: an inline data URL's bytes ride the
    // input itself, because the projection renders the promoted row from this
    // input through every in-flight and refused state. A preview this page
    // served from an attachment is staged beside the item, so the row resolves
    // its thumbnail again after a reload; without either, the row keeps its
    // counts but loses its thumbnails until the daemon publishes the turn.
    // A daemon-supplied file instead keeps the attachment reference and
    // content hash the projection named, so the promoted row can fetch its
    // bytes on demand.
    const durable = (display.attachments ?? []).map((attachment) => ({
      ...attachment,
      kind: attachment.kind ?? "image",
    }));
    const projectedFiles = new Map<string, PendingMessageFile>();
    for (const file of display.files ?? []) {
      if (file.marker !== undefined) projectedFiles.set(attachmentMarkerKey("file", file.marker), file);
    }
    const refs: InputAttachment[] = dehydratedAttachmentRefs(durable, durable).map((ref) => {
      const projected = ref.kind === "file" ? projectedFiles.get(attachmentMarkerKey(ref.kind, ref.marker)) : undefined;
      return {
        ...ref,
        ...(projected?.path === undefined ? {} : { path: projected.path }),
        ...(projected?.sha === undefined ? {} : { sha: projected.sha }),
      };
    });
    let nextMarker = refs.length + 1;
    const previewRefs: InputAttachment[] = [];
    if (!durable.some((attachment) => (attachment.kind ?? "image") === "image")) {
      for (const image of display.images ?? []) {
        const preview = previewImageRef(image, nextMarker);
        // The bytes the queue row's preview was served from, when this page
        // still holds them: staged like a picked attachment, so the promoted
        // row restores its own thumbnail after the reload that empties the
        // preview cache. The cache is the one place a promotion can ask for
        // them.
        const served =
          image.attachmentRefId === undefined ? undefined : attachmentPreviewUrls.blob(image.attachmentRefId);
        if (served !== undefined && image.attachmentRefId !== undefined) {
          durable.push({
            presentationId: image.attachmentRefId,
            marker: nextMarker,
            kind: "image",
            name: image.name ?? "image",
            mediaType: served.type || preview.mediaType,
            size: served.size,
            ...(image.contentSha === undefined ? {} : { contentSha: image.contentSha }),
            blob: served,
          });
          // The bytes carry their own type: the composer re-encodes most
          // images to JPEG.
          previewRefs.push({ ...preview, mediaType: served.type || preview.mediaType });
        } else {
          previewRefs.push(preview);
        }
        nextMarker += 1;
      }
    }
    const fileRefs: InputAttachment[] = [];
    if (!durable.some((attachment) => attachment.kind === "file")) {
      for (const file of display.files ?? []) {
        fileRefs.push({
          marker: nextMarker,
          kind: "file",
          mediaType: file.mediaType ?? "application/octet-stream",
          name: file.name,
          ...(file.size === undefined ? {} : { size: file.size }),
          ...(file.path === undefined ? {} : { path: file.path }),
          ...(file.sha === undefined ? {} : { sha: file.sha }),
        });
        nextMarker += 1;
      }
    }
    await enqueueMutation(
      ref,
      COMPOSER_METHODS.promote,
      { ref, index, expectedInstanceId: expectedInstanceID(ref), expectedEntryId },
      {
        method: COMPOSER_METHODS.promote,
        // The promoted row's own identity: the queue entry's source
        // mutation when one exists. A refused promote's recovery row
        // suppresses through this id after the entry's consumer settles
        // (the recorded lineage speaks in it), where expectedEntryId's
        // ownership mapping no longer exists.
        ...(sourceMutationId !== undefined ? { sourceMutationId } : {}),
        // display.text is already wire-translated; only the composer's own text
        // needs the marker translator. Local attachments stay dehydrated; a
        // daemon-supplied preview's inline bytes ride their own items, and one
        // with no bytes rides the attachment identity the dehydrated builder
        // already writes into an item's metadata.
        input: [
          ...buildDehydratedInput(display.text, refs),
          ...previewRefs.flatMap((preview) =>
            preview.data === undefined && preview.attachmentRefId !== undefined
              ? buildDehydratedInput("", [preview])
              : buildInput("", [preview]),
          ),
          ...buildDehydratedInput("", fileRefs, display.skillNames, display.commandNames),
        ],
      },
      durable,
    );
  },

  async cancelQueued(ref, index, expectedEntryId) {
    await enqueueMutation(
      ref,
      "turn/cancelQueued",
      { ref, index, expectedInstanceId: expectedInstanceID(ref), expectedEntryId },
      { method: "turn/cancelQueued", index, expectedEntryId },
    );
  },

  async editQueued(ref, index, expectedEntryId, message) {
    const takenBack = await composerMutationIntent(ref, "queue", message);
    const cancel = await enqueueCommittedMutation(
      {
        targetRef: ref,
        threadId: takenBack.threadId,
        instanceId: takenBack.instanceId,
        method: "turn/cancelQueued",
        payload: { ref, index, expectedInstanceId: expectedInstanceID(ref), expectedEntryId },
        attachments: [],
        optimisticDisplay: { method: "turn/cancelQueued", index, expectedEntryId },
      },
      undefined,
      "enqueue",
      takenBack,
    );
    return takenBackMessage(ref, takenBackMessageId(cancel.clientMutationId));
  },

  async setModel(ref, modelProvider, model) {
    await requestMappingConflict("thread/model/set", { ref, modelProvider, model });
  },

  async setReasoningEffort(ref, level) {
    await requestMappingConflict("thread/reasoning-effort/set", { ref, reasoningEffort: level });
  },

  async setVisionModel(ref, visionModel) {
    await requestMappingConflict("thread/vision-model/set", { ref, visionModel });
  },

  async setGoal(ref, objective) {
    const client = requireClient();
    const generation = (goalUpdateGenerations.get(ref) ?? 0) + 1;
    goalUpdateGenerations.set(ref, generation);
    try {
      const response = await client.request("goal/set", { ref, objective });
      if (goalUpdateGenerations.get(ref) !== generation) return response;
      const goal = objective === "" ? null : { objective, status: "active", iterations: 0 };
      threadsStore.setState((state) => {
        const threads = replaceThread(state.threads, ref, (model) => ({ ...model, goal }));
        const watchedThreads = replaceThread(state.watchedThreads, ref, (model) => ({ ...model, goal }));
        if (threads === state.threads && watchedThreads === state.watchedThreads) return state;
        return { threads, watchedThreads };
      });
      return response;
    } catch (err) {
      throw mapConflict(err);
    }
  },

  async setHumanNote(ref, note, expectedInstanceId, onCommitted) {
    const model = trackedThreadModel(ref);
    if (!canWriteSharedNotes(model)) throw new StoreMessageError("Session cannot accept notes");
    const instanceId = threadInstanceID(model) ?? "";
    if (expectedInstanceId !== undefined && expectedInstanceId !== instanceId)
      throw new Error("Session instance changed");
    const generation = (notesUpdateGenerations.get(ref) ?? 0) + 1;
    notesUpdateGenerations.set(ref, generation);
    const queued = await enqueueCommittedMutation(
      {
        targetRef: ref,
        threadId: model?.threadId,
        instanceId: model?.instanceId,
        method: "notes/human/set",
        payload: { ref, expectedInstanceId: expectedInstanceId ?? instanceId, note },
        attachments: [],
        optimisticDisplay: null,
      },
      (record) => {
        notesLatestIntentSequences.set(ref, Math.max(notesLatestIntentSequences.get(ref) ?? 0, record.intentSequence));
        onCommitted?.(record);
      },
    );
    return queued;
  },

  async rename(ref, name) {
    await requestMappingConflict("evener/thread/name/set", { ref, name });
  },

  async compact(ref) {
    const baseline = captureCompactionBaseline(
      threadsStore.getState().threads.get(ref) ?? threadsStore.getState().watchedThreads.get(ref),
    );
    try {
      await requestMappingConflict("thread/compact/start", { ref });
    } catch (error) {
      if (!(error instanceof RequestTimeoutError)) throw error;
      // An older daemon answers only when compaction ends, while a dead link or
      // lost request leaves the session untouched. Reconcile against a fresh
      // read so a real compaction succeeds and an unconfirmed timeout surfaces.
      let after: ThreadModel | undefined;
      try {
        if (canonicalThreadOwnerActive(ref)) {
          await threadsStore.getState().refreshThread(ref);
          after = threadsStore.getState().threads.get(ref);
        } else {
          const response = await requestMappingConflict("thread/read", { ref, includeTurns: true });
          after = hydrateThread(response, ref, Date.now());
          if ((watchRefCounts.get(ref) ?? 0) > 0) {
            void refreshWatchedThread(requireClient(), getReadyEpoch(), ref, true);
          }
        }
      } catch {
        throw error;
      }
      if (!compactionObservedSince(baseline, after)) throw error;
    }
  },

  async clearThread(ref) {
    const createdAt = Date.now();
    const runtime = requireMutationRuntime();
    await runtime.start;
    await enqueueCommittedMutation({ ...clearMutationIntent(ref), createdAt });
    // A clear is fenced by the model's instance id, so it can dispatch while
    // an older resync read is in flight. applyClearResponse retires that read
    // and issues a fresh one.
    dispatchableMutationRefs.add(ref);
    await runtime.dispatcher.dispatchTargets([ref]);
    await refreshMutationPins(runtime, [ref]);
  },

  async forceStop(ref) {
    cancelPendingUserIntents(ref);
    // Arm the stopping fence and the recovery obligation synchronously with the
    // drain, BEFORE the first await: the hub holds Stopping > 0 for the whole
    // window and refuses even turn/start there (cmd/evener-hub's
    // sessionActionRecoveryError), so the store's own admission -
    // currentDispatchClient, enqueueMutationIntent, and every control surface
    // that reads this obligation - must fence that window too, not only the
    // restartRequired state the drain leaves behind. The in-flight Stop is not
    // itself a fence, so arming after the cancellation write's await would leave
    // that write's window unfenced. beginStop arms the group's shared fence and
    // captures the pre-group obligation on the 0 -> 1 transition; endStop
    // settles both when the last overlapping stop returns.
    beginStop(ref);
    // Capture the mid-swap target before the first await: the pane's follow
    // effect can clear the registration while the cancellation write below is
    // in flight, and this Stop was pressed while the pane still showed `ref`.
    const swapTarget = resumeSwapTargetFor(ref);
    // Whether this stop reached a daemon signal. A Stop that proceeds keeps the
    // fence; only a group in which no stop ever signalled restores the captured
    // obligation, on its last return.
    let signalled = false;
    try {
      // Write-first (stop-cancellation-outbox §4): the cancellation lands
      // durably before the stop RPC, so a storage failure aborts the stop here
      // with the daemon untouched and the user free to retry.
      await cancelUnattemptedMutations(ref);
      // A Stop pressed on the old ref while a resume is mid-swap must also
      // cancel the rows the drive already moved to the resumed ref.
      await cancelResumeSwapTarget(swapTarget);
      // Resolve the client in its own step, so a lookup failure is
      // distinguishable by construction from a signal failure: no client
      // means no signal reached any daemon, so - exactly like the
      // cancellation-storage abort above - the obligation is restored on the
      // group's last return, and refreshThread must NOT be kicked (while
      // offline it cannot clear the fence and only leaves a live session's
      // recovery fenced).
      const client = requireClient();
      // Reaching the call counts as signalling even if it rejects below: the
      // signal may have reached the daemon despite failed exit confirmation.
      signalled = true;
      await client.forceStop(ref);
    } catch (error) {
      if (signalled) {
        // The signal may have succeeded despite failed exit confirmation.
        // The fence armed by beginStop is retained until a fresh snapshot
        // proves it can clear. Reconcile the hub's recovery requirement without
        // delaying this error.
        void threadsStore
          .getState()
          .refreshThread(ref)
          .catch(() => {});
      }
      throw error;
    } finally {
      endStop(ref, signalled);
    }
  },

  async shutdown(ref) {
    cancelPendingUserIntents(ref);
    // Captured before the await, for forceStop's reason above.
    const swapTarget = resumeSwapTargetFor(ref);
    // The dispatch-only gate (#4552, Jesse's ruling): forceStop closes its
    // cancellation write's window with stoppingRefs, but a graceful shutdown
    // must not, because that fence also refuses a Send the user makes during the
    // window. This gate covers exactly the refs the Stop's cancellation writes
    // reach and is read by currentDispatchClient alone. Armed synchronously,
    // before the first await, so the whole write window is fenced.
    const releaseRef = armShutdownDispatchGate(ref);
    const releaseSwapTarget = swapTarget === undefined ? undefined : armShutdownDispatchGate(swapTarget);
    try {
      await cancelUnattemptedMutations(ref);
      if (swapTarget !== undefined) {
        // The swap target's own cancellation write is the only thing its arm
        // covers, so release it here rather than gating a live resumed ref for
        // the whole shutdown RPC.
        try {
          // Same mid-swap reach as forceStop's cancel above.
          await cancelResumeSwapTarget(swapTarget);
        } finally {
          releaseSwapTarget?.();
        }
      }
      await requestMappingConflict("thread/shutdown", { ref });
    } finally {
      releaseSwapTarget?.();
      releaseRef();
    }
  },

  async forkFromTurn(ref, opts) {
    const client = requireClient();
    try {
      return await unansweredForks.send(client, { ...opts, ref }, trackedThreadModel(ref), createSecureUUID);
    } catch (err) {
      throw mapConflict(err);
    }
  },

  async listModels(host, refresh) {
    const slot = modelListsByHost.get(host) ?? {};
    // Join a refresh ahead of the cached listing it replaces. Neither kind
    // of hit needs to wait for a reconnect.
    if (!refresh && slot.pending) return slot.pending;
    if (!refresh && slot.cached) return slot.cached;
    const request = requireReadyClient().then((client) =>
      hostRequest(client, host, "model/list", refresh ? { refresh: true } : {}),
    );
    slot.pending = request;
    modelListsByHost.set(host, slot);
    try {
      const resp = await request;
      if (slot.pending === request) slot.cached = resp;
      return resp;
    } finally {
      if (slot.pending === request) delete slot.pending;
    }
  },

  async listTasks(ref) {
    // Read-only, so it waits out a reconnect (issue #195's RCA) instead of
    // failing with AppwireClient's synchronous "cannot call ... while
    // reconnecting" rejection - see requireReadyClient's own comment.
    const client = await requireReadyClient();
    const resp = await client.request("evener/tasks/list", { ref });
    return resp.data;
  },

  async listJobs(ref, continuation) {
    // Read-only, so it waits out a reconnect (issue #195's RCA) instead of
    // failing with AppwireClient's synchronous "cannot call ... while
    // reconnecting" rejection - see requireReadyClient's own comment.
    const client = await requireReadyClient();
    // No mapConflict here either, same reasoning as listModels/listTasks above.
    const resp = await client.request("evener/jobs/list", { ref, ...(continuation ? { continuation } : {}) });
    return resp.data;
  },

  async jobOutput(ref, jobId, beforeBytes, maxBytes, isCurrent) {
    // Read-only, so it waits out a reconnect (issue #195's RCA) instead of
    // failing with AppwireClient's synchronous "cannot call ... while
    // reconnecting" rejection - see requireReadyClient's own comment.
    const client = await requireReadyClient();
    if (isCurrent !== undefined && !isCurrent()) throw new Error("job read is no longer current");
    const resp = await client.request("evener/jobs/output", {
      ref,
      jobId,
      ...(beforeBytes !== undefined ? { beforeBytes } : {}),
      ...(maxBytes !== undefined && maxBytes > 0 ? { maxBytes } : {}),
    });
    return resp.data;
  },

  async jobGet(ref, jobId, isCurrent) {
    // Read-only, so it waits out a reconnect (issue #195's RCA) instead of
    // failing with AppwireClient's synchronous "cannot call ... while
    // reconnecting" rejection - see requireReadyClient's own comment.
    const client = await requireReadyClient();
    if (isCurrent !== undefined && !isCurrent()) throw new Error("job read is no longer current");
    const resp = await client.request("evener/jobs/get", { ref, jobId });
    return resp.data;
  },

  async resolveEscalation(ref, escalationId, approve) {
    const client = requireClient();
    // Map a daemon Conflict to ConflictError, same as every other mutating
    // action: the daemon surfaces a stale/double/raced resolve as
    // appwire.Conflict() (server/appwire_turn_handlers.go's
    // handleAppSandboxEscalationResolve) precisely so the client drops the card
    // instead of retrying. mapConflict passes any non-conflict rejection
    // through unchanged, and the local clear below runs only on a resolve that
    // actually landed.
    try {
      await client.request("evener/sandbox/escalation/resolve", { ref, escalationId, approve });
    } catch (err) {
      throw mapConflict(err);
    }
    // One setState for both maps (putThreadModels), same as clearThread:
    // two sequential puts would let a synchronous subscriber see the
    // escalation cleared in threads but not yet in watchedThreads. Both
    // resolutions are computed first, then filed together; each is dropped
    // when the resolver made no change (same-reference no-op), matching the
    // old single-setState patch shape exactly.
    const stateBefore = threadsStore.getState();
    const model = stateBefore.threads.get(ref);
    const resolvedModel = model ? resolvePendingEscalation(model, escalationId) : undefined;
    const watchedModel = stateBefore.watchedThreads.get(ref);
    const resolvedWatched = watchedModel ? resolvePendingEscalation(watchedModel, escalationId) : undefined;
    putThreadModels(
      ref,
      resolvedModel !== undefined && resolvedModel !== model ? resolvedModel : undefined,
      resolvedWatched !== undefined && resolvedWatched !== watchedModel ? resolvedWatched : undefined,
    );
    // The daemon broadcasts the resolved notification to every other client, so
    // this one records the resolve itself (see resolvedEscalationsByRef), then
    // folds it through the same routing a broadcast takes for the models and
    // hydrations that are live now.
    resolvedEscalationsFor(ref).add(escalationId);
    const resolvedAnywhere =
      (model !== undefined && resolvedModel !== model) ||
      (watchedModel !== undefined && resolvedWatched !== watchedModel);
    const threadId = (model ?? watchedModel)?.threadId;
    if (resolvedAnywhere && threadId !== undefined) {
      handleNotification({
        method: "evener/sandbox/escalation/resolved",
        params: { threadId, ref, escalationId },
      });
    }
  },
}));

installEntryRouteHost({ store: threadsStore });

function onCacheEpochObserved(observed: number): void {
  if (!observeCacheEpoch(observed)) return;
  dropCachedPreviews();
  threadsStore.setState((s) => ({
    cacheLifetimes: suppressCacheLifetimesBefore(s.cacheLifetimes, observed, heldCountsAtStore),
  }));
}

function onCacheChannelMessage(message: CacheChannelMessage): void {
  if (message.kind === "deletion") {
    // Two things, not one, in one step (spec): arm the suppression and heal
    // the storage. The heal cannot be lost: IndexedDB serializes this delete
    // transaction after any in-flight write's, so it always runs after the
    // record it must remove.
    threadsStore.setState((s) => {
      const cacheLifetimes = new Map(s.cacheLifetimes);
      for (const ref of message.refs) cacheLifetimes.set(ref, { ...cacheLifetimes.get(ref), suppressed: true });
      return { cacheLifetimes };
    });
    deleteCachedRefs(message.refs);
  } else {
    onCacheEpochObserved(message.epoch); // Task 10's clear arm: the same backstop the aborted write uses
  }
}

attachCacheChannel(onCacheChannelMessage);

/** The deletion response's cache hook (spec, "The write seam"): keyed on the
 * response, not the caller — any deletion response that reports removed
 * thread ids reaches here through markDeletedSessionCaches, whichever
 * action produced it (session delete from the Rail or the chrome menu,
 * project delete). Joins deletedRefs (the immediate arm), cancels each
 * pending write, deletes each record, and propagates one message per action. */
export function markCacheSessionsDeleted(refs: string[]): void {
  if (refs.length === 0) return;
  threadsStore.setState((s) => {
    const deletedRefs = new Set(s.deletedRefs);
    for (const ref of refs) deletedRefs.add(ref);
    return { deletedRefs };
  });
  for (const ref of refs) {
    residencyIfCreated?.revoke(ref, "deleted");
  }
  deleteCachedRefs(refs);
  postCacheChannelMessage({ kind: "deletion", refs });
}

// Durable healing deletes every stored incarnation of each ref. Retirement of
// the tab's in-memory claims is synchronous and already happened above.
function deleteCachedRefs(refs: string[]): void {
  dropCachedPreviews(refs);
  void deleteOutlineCacheRefs(refs).catch(() => {
    // Durable storage is best-effort; the outbox owns no cache obligation.
  });
}

function reconcileClearInput(): void {
  if (threadsStore.getState().clearInFlight !== undefined) return;
  const demands = [...clearHydrationDemands];
  clearHydrationDemands.clear();
  const client = getWiredClient();
  for (const [kind, refs] of demands) {
    for (const [ref, generation] of refs) {
      if (
        generation !== hydrationOwnerGeneration(kind, ref) ||
        !hydrationOwnerActive(kind, ref) ||
        threadsStore.getState().deletedRefs.has(ref) ||
        client?.state !== "ready"
      )
        continue;
      // Ordinary refresh preserves publication fences and the held cache
      // lifetime's suppression. Reconnect owns a non-ready client.
      const retry = kind === "watched" ? retryWatchedHydration : retryTrackedHydration;
      void retry(client, getReadyEpoch(), ref).catch(() => {});
    }
  }
}

/** Clear cached session content (spec, "The clear-cached-sessions setting").
 * Synchronous in-memory step first — the only order that works, since
 * in-memory timer state cannot commit transactionally — then one
 * read-write transaction. The in-flight arm lives in clearInFlight, never
 * in the lifetimes: the write gate refuses open leases below the armed
 * epoch, the commit suppresses exactly those lifetimes, and the
 * abort drops the marker without touching their suppression at all — so an
 * abort is incapable of disarming another source's suppression (a sibling
 * deletion message, the aborted-write backstop) that arrived mid-flight.
 * The broadcast is commit-gated: a sibling never arms suppression for a
 * clear that did not happen. A clear that never reaches a definite commit
 * reverts its own in-memory effects — an earlier committed clear's
 * suppression stands — so open refs resume caching at their next
 * publication. */
export async function clearCachedSessions(): Promise<{ committed: boolean }> {
  const armed = Math.max(observedCacheEpoch() ?? 0, threadsStore.getState().clearInFlight ?? 0) + 1;
  threadsStore.setState({ clearInFlight: armed });
  // Synchronous logical retirement, before the transaction resolves: a
  // pre-Clear hydration must not publish into the same-tab clear window. Issued
  // reads keep their capacity charge; only their claim to publish is retired.
  for (const kind of ["thread", "watched"] as const) {
    const pendingHydrations = kind === "thread" ? pendingThreadHydrations : pendingWatchedHydrations;
    const demands = clearHydrationDemands.get(kind) ?? new Map<string, number>();
    clearHydrationDemands.set(kind, demands);
    for (const [ref, pending] of [...pendingHydrations]) {
      demands.set(ref, hydrationOwnerGeneration(kind, ref));
      retirePendingHydration(ref, pending, pendingHydrations);
    }
  }
  residencyIfCreated?.retireClaims();
  invalidateCachedPreviewTokens();
  // The outline cache is the tab's only durable Clear boundary.
  const result = await clearOutlineCache();
  if (!result.committed) {
    // The abort drops only its own marker — lifetime suppression is never touched,
    // so another source's mid-flight arming stands. Durable observations
    // never need reverting: optimistic arming did not change their epoch.
    threadsStore.setState((s) => (s.clearInFlight === armed ? { clearInFlight: undefined } : s));
    residencyIfCreated?.releaseClearClaim();
    reconcileClearInput();
    return { committed: false };
  }
  onCacheEpochObserved(result.epoch);
  residencyIfCreated?.clear(result.epoch);
  // Every open lease whose captured epoch predates the committed epoch: the
  // same set the marker refused during the flight, re-derived at commit so a
  // lease captured mid-flight is covered too.
  threadsStore.setState((s) => {
    const cacheLifetimes = suppressCacheLifetimesBefore(s.cacheLifetimes, result.epoch, heldCountsAtStore);
    return s.clearInFlight === armed ? { cacheLifetimes, clearInFlight: undefined } : { cacheLifetimes };
  });
  postCacheChannelMessage({ kind: "clear", epoch: result.epoch });
  reconcileClearInput();
  return { committed: true };
}

/** The settings row's reader (spec, "The clear-cached-sessions setting"):
 * the entry cache's session count. The failure discipline holds: undefined
 * means unavailable (a failed open or transaction), never a throw and never a
 * zero that would let the row claim a remedy ran. */
export async function countCachedSessions(): Promise<number | undefined> {
  return countOutlineCache();
}

/** Same-tab committed writes invalidate a mounted settings row immediately.
 * Sibling writes still use its existing per-render count. */
export function subscribeCacheWrites(listener: () => void): () => void {
  return subscribeOutlineCacheWrites(listener);
}

function transcriptResidency(): TranscriptResidency {
  if (residencyIfCreated) return residencyIfCreated;
  residencyIfCreated = createTranscriptResidency(
    {
      hydrate: async (ref, intent, signal) => {
        if (signal.aborted) return;
        const client = await requireReadyClient();
        if (signal.aborted || !canonicalThreadOwnerActive(ref)) return;
        const epoch = getReadyEpoch();
        await refreshTrackedThreadNow(client, epoch, ref, false, { intent }, signal);
      },
    },
    backgroundTranscriptOptions(),
  );
  return residencyIfCreated;
}

function syncTranscriptResidencyOwners(ref: string): void {
  residencyIfCreated?.connection(getReadyEpoch(), getWiredClient()?.state === "ready");
  syncCacheLifetimeForeground(ref);
}

export async function settleBackgroundTranscriptsForTests(): Promise<void> {
  // The reduced residency owns no disk work (its settled() is a no-op). The
  // outline cache writes are drained separately. Like the residency, this must
  // not await an issued network hydration: a caller's read may legitimately
  // never settle.
  await residencyIfCreated?.settled();
  await settleOutlineWritesForTests();
}

/** @internal Observe actual store hydration before the entry commit, without issuing a read. */
export async function settleEntryTranscriptForTests(ref: string): Promise<void> {
  await trackedHydrationCompletions.get(ref);
  await settleOutlineWritesForTests();
}

export function backgroundTranscriptSnapshotForTests(): TranscriptResidencySnapshot {
  return (
    residencyIfCreated?.snapshot() ?? {
      residentBytes: 0,
      pendingBytes: 0,
      workerBytes: 0,
      diskWorkers: 0,
      networkHydrations: 0,
      queuedHydrationRefs: [],
      committedWrites: 0,
      refs: new Map(),
    }
  );
}

export function pendingThreadHydrationUpdatesForTests(): readonly ReceivedTranscriptUpdate[] {
  return [...pendingThreadHydrations.values()].flatMap((pending) => pending.notifications);
}

export function pendingThreadHydrationBaseModelsForTests(): readonly ThreadModel[] {
  return [...pendingThreadHydrations.values()].flatMap((pending) => (pending.baseModel ? [pending.baseModel] : []));
}

export function acquireBackgroundThread(ref: string): BackgroundThreadLease {
  beginCanonicalThreadClaim(ref);
  holdBackground(ref);
  syncTranscriptResidencyOwners(ref);
  nextBackgroundLeaseSequence(ref);
  const ownerGenerationAtAcquire = ownerGeneration(ref);
  syncThreadSubscription(ref);

  let settleRetired: (() => void) | undefined;
  let stopWatchingReadyGeneration: (() => void) | undefined;
  const retired = new Promise<void>((resolve) => {
    settleRetired = resolve;
  });
  const acquisition = (async () => {
    if (threadsStore.getState().deletedRefs.has(ref) || displayConfirmedLive(threadsStore.getState().threads.get(ref)))
      return;
    try {
      const client = await requireReadyClient();
      const epoch = getReadyEpoch();
      if (client !== getWiredClient()) return;
      stopWatchingReadyGeneration = watchReadyGenerationRetirement(epoch, () => settleRetired?.());
      if (ownerGeneration(ref) !== ownerGenerationAtAcquire || !canonicalThreadOwnerActive(ref)) return;
      const completion = trackedHydrationCompletions.get(ref);
      if (completion) {
        await completion;
        return;
      }
      const inflight = inflightHydrates.get(ref);
      if (inflight) {
        await inflight.catch(() => null);
        return;
      }
      // Subscription membership alone says nothing about the cached history.
      if (displayConfirmedLive(threadsStore.getState().threads.get(ref))) return;
      await refreshTrackedThread(client, epoch, ref, false, { intent: "background" });
    } catch {
      // `ready` settles after its first bounded attempt, not as a currentness
      // certificate. The existing owner-scoped retry scheduler owns recovery.
    }
  })();
  const ready = Promise.race([acquisition, retired]).finally(() => stopWatchingReadyGeneration?.());

  let releasePromise: Promise<void> | undefined;
  return {
    ready,
    release(): Promise<void> {
      if (releasePromise) return releasePromise;
      settleRetired?.();
      const remaining = releaseBackground(ref);
      syncTranscriptResidencyOwners(ref);
      if (remaining > 0) {
        releasePromise = Promise.resolve();
        return releasePromise;
      }
      const releaseGeneration = nextBackgroundLeaseSequence(ref);
      setFinalReleaseOwner(ref, releaseGeneration);
      if (!canonicalThreadOwnerActive(ref)) {
        // A held attempt cannot certify a released owner's final state. Retire
        // it synchronously so its late response cannot publish into a new life.
        retireCanonicalThreadIfUnowned(ref);
        const pending = pendingThreadHydrations.get(ref);
        if (pending) retirePendingHydration(ref, pending, pendingThreadHydrations);
        inflightHydrates.delete(ref);
        trackedHydrationCompletions.delete(ref);
      }
      releasePromise = (async () => {
        // Yield once so a publication routed in the same turn is observed
        // before the owner census decides whether to drop the model.
        await Promise.resolve();
        if (isFinalReleaseOwner(ref, releaseGeneration)) clearFinalReleaseOwner(ref);
        if (backgroundLeaseSequence(ref) !== releaseGeneration || canonicalThreadOwnerActive(ref)) return;
        dropUnpinnedModel(ref);
        syncThreadSubscription(ref);
      })();
      return releasePromise;
    },
  };
}

// React reads the live store on every render. Only its wakeups share a deadline;
// ref-specific listeners compare against the state before the whole burst.
const presentationListeners = new Set<Parameters<typeof threadsStore.subscribe>[0]>();
let pendingPresentation: { previous: ThreadsStoreState; timer: ReturnType<typeof setTimeout> } | undefined;

function cancelPresentation(): void {
  if (!pendingPresentation) return;
  clearTimeout(pendingPresentation.timer);
  pendingPresentation = undefined;
}

function presentThreads(previous: ThreadsStoreState): void {
  cancelPresentation();
  for (const listener of presentationListeners) listener(threadsStore.getState(), previous);
}

threadsStore.subscribe((_state, previous) => {
  if (presentationListeners.size === 0) return;
  if (previous === beforeStreamDelta) {
    pendingPresentation ??= { previous, timer: setTimeout(() => presentThreads(previous), 60) };
  } else {
    presentThreads(pendingPresentation?.previous ?? previous);
  }
});

export const subscribeThreadPresentation: typeof threadsStore.subscribe = (listener) => {
  presentationListeners.add(listener);
  return () => {
    presentationListeners.delete(listener);
    if (presentationListeners.size === 0) cancelPresentation();
  };
};

const threadPresentation = { ...threadsStore, subscribe: subscribeThreadPresentation };

export function useThreadsStore(): ThreadsStoreState;
export function useThreadsStore<T>(selector: (state: ThreadsStoreState) => T): T;
export function useThreadsStore<T>(selector?: (state: ThreadsStoreState) => T): T | ThreadsStoreState {
  // Not a real conditional hook call - see stores/connection.ts's own
  // useConnectionStore for the full explanation (zustand's useStore has a
  // `selector = identity` JS default param, so both arms run identically).
  // biome-ignore lint/correctness/useHookAtTopLevel: same hook both arms, JS default param not a real conditional - see stores/connection.ts
  return selector ? useStore(threadPresentation, selector) : useStore(threadPresentation);
}

// Activity and liveness consumers subscribe directly to the current thread.
export function useConversationModel(ref: string): ThreadModel | undefined {
  return useThreadsStore((state) => {
    const model = state.threads.get(ref);
    return model && (conversationSnapshots.get(model) ?? model);
  });
}

// Transcript updates must not disturb a draft. Press handlers independently
// check the live thread before dispatching a command or submitting input.
export function useComposerModel(ref: string) {
  return useThreadsStore(
    useShallow((state) => {
      const thread = state.threads.get(ref);
      if (!thread) return undefined;
      return {
        harness: thread.harness,
        parentRef: thread.parentRef,
        status: thread.status,
        capabilities: thread.capabilities,
        capabilitySource: thread.capabilitySource,
        resumeRequired: thread.resumeRequired,
        resumeOnlyFoldable: thread.resumeOnlyFoldable,
        queue: thread.queue,
        diagnostics: thread.diagnostics,
        skills: thread.skills,
        tasks: thread.tasks,
        goal: thread.goal,
        activeTurnId: thread.activeTurnId,
      };
    }),
  );
}

/**
 * The body hydrator a session renders with. Hydration creates it, so the
 * hydration counter is part of the snapshot: the first cached or network
 * publish makes it appear without a separate subscription.
 */
export function useOutlineHydrator(ref: string): BodyHydrator | undefined {
  // Re-render on live hydration bumps as well as pre-ready cache preview paint
  // and teardown transitions.
  useThreadsStore((state) => (state.hydrations.get(ref) ?? 0) * 2 + (state.threads.has(ref) ? 1 : 0));
  return outlineHydratorFor(ref);
}

// resetThreadsStoreForTests resets every module-private/store field to its
// initial state. threads.ts is a singleton store (one Map, one refcount
// table, one wired-client marker) shared by the whole app, so
// threads.test.ts must reset it between tests to keep them isolated — no
// production code should ever call this. Calls the previous wiring's own
// unwire functions (rather than just dropping the references) so the next
// test's first rewireClient() call never fires a stale unwire closure from
// an unrelated, already-discarded FakeClient.
export function resetThreadsStoreForTests(): void {
  resolvedEscalationsByRef.clear();
  threadReadsByRef.clear();
  resetEntryTranscriptRoutesForTests();
  residencyIfCreated?.dispose();
  residencyIfCreated = undefined;
  currentAdmissions.clear();
  currentAppliedSequences.clear();
  currentThreadIds.clear();
  currentRefsByThreadId.clear();
  userIntentStopGenerations.clear();
  userIntentStopSequence = 0;
  activeStops.clear();
  shutdownDispatchGates.clear();
  inFlightResumes.clear();
  pressJoinedResumes.clear();
  resumeSwapTargets.clear();
  resetHumanNoteDrafts();
  notesLatestIntentSequences.clear();
  resetTasksPanelStoreForTests();
  if (mutationRuntime) {
    mutationRuntime.active = false;
    void mutationRuntime.outbox.stop();
    mutationRuntime.storage.close();
    mutationRuntime = null;
  }
  mutationStorageForTests = null;
  createMutationBroadcastChannelForTests = () => {
    const channel = new EventTarget();
    return Object.assign(channel, {
      postMessage() {},
      close() {},
    });
  };
  retireAllOwnedHydrations();
  inflightDurableEnqueues.clear();
  undeliveredMutationIds.clear();
  mutationStateGenerations.clear();
  discoveryReadGenerations.clear();
  dispatchableMutationRefs.clear();
  daemonlessResends.clear();
  for (const cancelRetry of transientRefusalCancels.values()) cancelRetry();
  transientRefusalCancels.clear();
  for (const retry of resumeRetries.values()) retry.cancel?.();
  resumeRetries.clear();
  dispatchReadyClient = null;
  dispatchReadyEpoch = -1;
  replayAcceptedCopiesOnReady = false;
  acceptedCopyReplayRefs.clear();
  failedAcceptedCopyReplays.clear();
  pendingConsumedSettlements.clear();
  consumedQueueRows.clear();
  resetThreadOwnersForTests();
  cacheLifetimeHeld.clear();
  // A pre-reset ensure may still await the cache. Do not reuse its generation
  // when the next test claims the same ref, or that old client can re-enter.
  for (const [ref, generation] of ensureGenerations) ensureGenerations.set(ref, generation + 1);
  previewEntries.clear();
  goalUpdateGenerations.clear();
  notesUpdateGenerations.clear();
  inflightHydrates.clear();
  resetCacheLifetimeForTests();
  trackedHydrationCompletions.clear();
  pendingThreadHydrations.clear();
  pendingMutationReconciliations.clear();
  watchRefCounts.clear();
  inflightWatchHydrates.clear();
  pendingWatchedHydrations.clear();
  clearHydrationDemands.clear();
  watchGenerations.clear();
  watchIncludeTurns.clear();
  watchHydratedIncludeTurns.clear();
  releaseThreadSubscriptions();
  threadsIndex.clear();
  watchedThreadsIndex.clear();
  modelListsByHost.clear();
  unwireNotification?.();
  unwireReady?.();
  unwireNotification = null;
  unwireReady = null;
  resetWiredClientForTests();
  // replace:true, rebuilt from getInitialState() rather than a partial merge
  // onto whatever threadsStore currently holds: Zustand's default setState
  // does Object.assign({}, state, partial), which copies every OTHER
  // current property - including any action method a test has vi.spyOn'd,
  // like send/queue/steer - forward into the new state object unchanged. A
  // spy installed before any later setState call (e.g. this file's own
  // focusSession helper, called after vi.spyOn(threadsStore.getState(),
  // "send") in CommandPalette.test.tsx) therefore survives vi.restoreAllMocks()
  // forever: restoreAllMocks() only restores the ORIGINAL object it patched,
  // not the merged object that has since superseded it as threadsStore's
  // current state. getInitialState() returns Zustand's own pristine,
  // closure-captured-once state object, untouched by any setState call ever
  // made, so rebuilding from it guarantees no stale spy on any action method
  // can outlive this reset (kata ycet).
  threadsStore.setState(
    {
      ...threadsStore.getInitialState(),
      threads: ShardedMap.empty(),
      frameTimes: new Map(),
      hydrations: new Map(),
      watchedThreads: ShardedMap.empty(),
      deletedRefs: new Set(),
      repairingRefs: new Set(),
      cacheLifetimes: new Map(),
      clearInFlight: undefined,
    },
    true,
  );
  resetOutlineTranscriptSyncForTests();
  installOutlineCacheHooks();
}

// The outline cache module never imports the store. The store installs the
// state it needs to gate writes and to ask for an authoritative repair.
function installOutlineCacheHooks(): void {
  setOutlineWriteSuppressionReader(outlineWritesSuppressed);
  setOutlineCommitListener((session, coveredCursor) => {
    const { ref, storedAuthority, olderCursor, oldest, outlineComplete, pending } = session;
    const state = threadsStore.getState();
    const current = state.threads.get(ref);
    const trim = (model: ThreadModel | undefined, limit: number) => {
      const history = model?.history;
      if (
        !model ||
        !history ||
        history.incarnation !== storedAuthority.incarnation ||
        history.length < storedAuthority.snapshotLength ||
        history.epoch !== storedAuthority.epoch ||
        history.bootGeneration !== storedAuthority.bootGeneration
      )
        return;
      const saved = historyFallback(model.servingFacts);
      const readLength = history.readLength ?? history.length;
      // A wider disk window and a prefetch both cover the read's older edge.
      // A live append changes the tail, but doesn't supersede that read.
      const advanced =
        !saved &&
        coveredCursor !== undefined &&
        model.olderCursor === coveredCursor &&
        coveredCursor !== olderCursor &&
        readLength <= storedAuthority.snapshotLength &&
        (outlineComplete || olderCursor !== undefined)
          ? withOlderFrontier(model, olderCursor)
          : undefined;
      if (history.length !== storedAuthority.snapshotLength || pending.items.size || pending.turns.size)
        return advanced;
      // The saved prefix has no copy on disk for a reader to page back to.
      const turns = limitOutlineTurns(history.turns, limit, "newest", saved ? oldest : undefined);
      if (model === current && readLength === session.untrimmedReadLength) {
        session.untrimmedReadLength = undefined;
        if (turns !== history.turns) session.tailTrims.set(history.turns, turns);
      }
      // A committed batch need not name every row this trim drops: another tab
      // can save a row first, and this tab's own write of it is then refused.
      // Readers joined to the tail take its rows before it rolls past them.
      if (model === current && turns !== history.turns && session.readers.size) {
        const recorded = withoutEphemeralFlushRows(history.turns);
        const items = recorded.flatMap((turn) => turn.items);
        for (const reader of session.readers) reader({ items, turns: recorded });
      }
      if (turns !== history.turns) {
        // Memory can reach past the disk range. Paging resumes where disk ends.
        const { first } = outlineBounds(history.turns);
        const past = !saved && first && oldest && comparePositions(first, oldest) < 0;
        const base = past && (outlineComplete || olderCursor) ? withOlderFrontier(model, olderCursor) : model;
        return withDisplay(advanced ?? base, { ...history, turns }, model.overlay ?? {});
      }
      return advanced;
    };
    const thread = trim(current, TRANSCRIPT_ITEM_PAGE_SIZE);
    const watched = trim(
      state.watchedThreads.get(ref),
      watchIncludeTurns.get(ref) === true ? OUTLINE_ITEM_LIMIT : TRANSCRIPT_ITEM_PAGE_SIZE,
    );
    if (thread || watched) putThreadModels(ref, thread, watched);
  });
  setOutlineRepairRequester((client, ref) => {
    // Reconnecting rereads every held session.
    if (client.state !== "ready") return;
    const epoch = getReadyEpoch();
    const repair = canonicalThreadOwnerActive(ref)
      ? refreshTrackedThread(client, epoch, ref, true, { intent: "background" })
      : (watchRefCounts.get(ref) ?? 0) > 0 && watchIncludeTurns.get(ref) === true
        ? refreshWatchedThread(client, epoch, ref, true)
        : undefined;
    void repair?.catch(() => {
      // The next authoritative read retries the repair.
    });
  });
}

installOutlineCacheHooks();
