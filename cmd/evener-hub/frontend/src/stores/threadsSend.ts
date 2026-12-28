// Sending and durable enqueue: composer input preparation, Stop barriers, the
// direct-send fallback and the durable write path. This module never imports
// threads.ts at runtime; the store supplies itself and narrow callbacks.

import {
  type AppwireClientLike,
  buildDehydratedComposerInput,
  type ComposerMention,
  canonicalSkillNames,
  type ImageMarkerRange,
  type InputAttachment,
  type ThreadModel,
  WireError,
} from "@evener/appwire-client";
import {
  COMPOSER_METHODS,
  DIRECT_FALLBACK_METHODS,
  type MutationDispatcher,
  type PendingMessageImage,
} from "@evener/appwire-client/state/mutation";
import type { StoreApi } from "zustand/vanilla";
import {
  base64ToBytes,
  computeBase64Digest,
  computeBlobDigest,
  hydrateMutationPayload,
  type WebInputAttachment,
} from "./attachmentHydration";
import type {
  MutationAttachment,
  MutationIntent,
  MutationOutbox,
  MutationOutboxRecord,
  MutationRecord,
  MutationStopBarrier,
} from "./mutationOutbox";
import type { MutationOutboxIndexedDB } from "./mutationOutboxIndexedDB";
import { createSecureUUID } from "./secureUUID";
import type { ComposerMutationRoute, DirectSendAdmission, ThreadsStoreState } from "./threads";
import { isStorageTimeout, mapConflict } from "./threadsErrors";

type SendStore = StoreApi<ThreadsStoreState>;

export interface MutationRuntime {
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

export interface OutboxWriteDeps {
  noteMutationStateChange: (ref: string) => void;
  noteUndeliveredMutation: (ref: string, clientMutationId: string) => void;
  inflightDurableEnqueues: Map<string, number>;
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
export async function durableAttachments(attachments?: readonly InputAttachment[]): Promise<MutationAttachment[]> {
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
export function dehydratedAttachmentRefs(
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
export function previewImageRef(image: PendingMessageImage, marker: number): InputAttachment {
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

export function trackedThreadModel(store: SendStore, ref: string): ThreadModel | undefined {
  const state = store.getState();
  return state.threads.get(ref) ?? state.watchedThreads.get(ref);
}

// The click's own Stop capture, requested before any await in the click's
// handler. The composer's intent now hashes the staged Blobs asynchronously,
// and a Stop pressed inside that hashing window must still land inside the
// enqueue's cancel comparison: reading the epoch later would see the
// post-Stop value and commit the row born un-canceled, where it would then
// dispatch after the Stop.
export function captureComposerStopBarrier(
  ref: string,
  getMutationRuntime: () => MutationRuntime | null,
): Promise<number> | undefined {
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

// Returns the release for a submission marker this call owns, or a no-op when
// an enclosing submission (submitWithPendingTracking, or Retry's own begin)
// already holds the ref's shared guard.
export function markInputSubmission(
  ref: string,
  beginSharedSubmission: (ref: string) => boolean,
  endSharedSubmission: (ref: string) => void,
): () => void {
  if (!beginSharedSubmission(ref)) return () => {};
  return () => endSharedSubmission(ref);
}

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

/** Mentions a durable record may carry. File mention identity is
 * editing-layer only: composerText already spells the inclusion, and the
 * contract restores a queued or recovered row's file mention as ordinary
 * text, so a durable row keeps skill and command identities but never a
 * pill. */
export function durableComposerMentions(mentions?: readonly ComposerMention[]): readonly ComposerMention[] | undefined {
  return mentions?.filter((mention) => mention.kind !== "file");
}

export async function composerMutationIntent(
  store: SendStore,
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
  threadInstanceId: (model: ThreadModel | undefined) => string | undefined,
  compositionOwnerId?: string,
): Promise<MutationIntent> {
  const createdAt = Date.now();
  const model = trackedThreadModel(store, ref);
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
  const expectedInstanceId = threadInstanceId(model);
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
export const RECOVERY_FENCE_REFUSALS: Record<string, string> = {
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
export function directSendEligible(method: string, durableWrite: "enqueue" | "interruptAndCancel"): boolean {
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
export function connectsByItself(client: AppwireClientLike): boolean {
  return (client.state === "connecting" || client.state === "reconnecting") && client.terminalReason === null;
}

// Whether a write made without a ready connection may wait in the outbox for
// one. A failed turn's Retry (preserveComposer) is no message of the person's,
// and it judges a turn this client cannot see now, so it is refused like the
// controls.
export function waitsForConnection(client: AppwireClientLike, intent: MutationIntent): boolean {
  return connectsByItself(client) && MESSAGE_METHODS.has(intent.method) && intent.preserveComposer !== true;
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
export function admitDirectSend(
  ref: string,
  intent: MutationIntent,
  currentDispatchClient: (
    ref: string,
    method: string,
    requireArmed: boolean,
    options?: { storageBlockedAdmissible?: boolean },
  ) => AppwireClientLike | null,
  hasUndeliveredMutation: (ref: string) => boolean,
  inflightDurableEnqueues: ReadonlyMap<string, number>,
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
export function releaseInflightDurableEnqueue(ref: string, inflightDurableEnqueues: Map<string, number>): void {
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
export function noteCommittedOutboxRows(
  ref: string,
  committed: Array<{ clientMutationId: string; undelivered: boolean }>,
  deps: OutboxWriteDeps,
): void {
  if (committed.length === 0) return;
  deps.noteMutationStateChange(ref);
  for (const row of committed) if (row.undelivered) deps.noteUndeliveredMutation(ref, row.clientMutationId);
}

async function trackOutboxWriteRows<T>(
  ref: string,
  write: () => Promise<T>,
  committedRows: (result: T) => Array<{ clientMutationId: string; undelivered: boolean }>,
  deps: OutboxWriteDeps,
): Promise<T> {
  deps.inflightDurableEnqueues.set(ref, (deps.inflightDurableEnqueues.get(ref) ?? 0) + 1);
  try {
    const result = await write();
    noteCommittedOutboxRows(ref, committedRows(result), deps);
    return result;
  } finally {
    releaseInflightDurableEnqueue(ref, deps.inflightDurableEnqueues);
  }
}

// The single-row shape most writes take, delegating to the rows primitive so
// the in-flight accounting and the read-invalidation rule keep one home.
export async function trackOutboxWrite<T>(
  ref: string,
  write: () => Promise<T>,
  committedRow: (result: T) => { clientMutationId: string; undelivered: boolean } | undefined,
  deps: OutboxWriteDeps,
): Promise<T> {
  return trackOutboxWriteRows(
    ref,
    write,
    (result) => {
      const committed = committedRow(result);
      return committed === undefined ? [] : [committed];
    },
    deps,
  );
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
export function disarmQuiescedMutationArm(
  ref: string,
  hasUndeliveredMutation: (ref: string) => boolean,
  inflightDurableEnqueues: ReadonlyMap<string, number>,
  deleteDispatchableRef: (ref: string) => void,
): void {
  if (!hasUndeliveredMutation(ref) && (inflightDurableEnqueues.get(ref) ?? 0) === 0) {
    deleteDispatchableRef(ref);
  }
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

export async function enqueueDurableMutation(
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

// The imperative transport for a mutation whose durable write could not be
// made: the same plain RPC the non-durable operations issue. Delivery here is
// at-least-once, not deduplicated: the id is freshly minted and NOTHING durable
// holds it, so if this RPC lands but its response is lost, a retry of the same
// action mints a different id and the daemon cannot recognise the duplicate
// (the same gap Jesse's ruling documents in issue #3313). A rejection maps a
// conflict the same way the non-durable operations do.
export async function dispatchMutationDirectly(
  client: AppwireClientLike,
  intent: MutationIntent,
  requireClient: () => AppwireClientLike,
  requireReadyClient: (timeoutMs?: number) => Promise<AppwireClientLike>,
  publishDirectSendAdmission: (admission: DirectSendAdmission) => void,
): Promise<void> {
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
      publishDirectSendAdmission({ clientMutationId, createdAt: Date.now() });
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

export function clearMutationIntent(
  store: SendStore,
  threadInstanceId: (model: ThreadModel | undefined) => string | undefined,
  ref: string,
): MutationIntent {
  const model = trackedThreadModel(store, ref);
  if (!model) throw new Error(`threads store: cannot clear unhydrated thread ${ref}`);
  const expectedInstanceId = threadInstanceId(model);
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

export function expectedInstanceID(
  store: SendStore,
  threadInstanceId: (model: ThreadModel | undefined) => string | undefined,
  ref: string,
): string | undefined {
  return threadInstanceId(trackedThreadModel(store, ref));
}
