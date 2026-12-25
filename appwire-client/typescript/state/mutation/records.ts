import type { AttachmentKind } from "../../attachmentLimits";
import type { ComposerMention } from "../../composerInput";
import type { ImageMarkerRange } from "../../textareaMarkers";
import type { SecureRandomSource } from "./secureUUID";
import { createSecureUUID, tryOrUndefined } from "./secureUUID";

// The durable shape of a mutation this client submitted, and the one question
// every reader of a shared outbox has to answer about it: did THIS client
// submit it?
//
// A mutation outlives the call that made it. The web persists each one before
// dispatch and reads them back out of storage the whole origin shares, so the
// record is the evidence — of what was submitted, by whom, and how far it
// got — that a projection, a dispatcher and a recovery surface all read. Those
// readers are the same on any host; the storage under them is not (IndexedDB
// on the web, whatever native brings). This module is the shape and the
// provenance rule alone: no storage, no scheduling, no DOM.
//
// Attachment bytes are the one thing the shape cannot name portably (a Blob is
// a browser type, and a phone has no such thing), so a record carries the
// attachment's identifying metadata and each host extends it with whatever it
// actually stores — see MutationAttachmentRef.

// What every host can say about one staged attachment. `marker` is the
// composer marker number it was staged under: what pairs the attachment back
// to its "[image N]" anchor in composerText when a failed record is restored
// into a composer, recorded rather than re-derived from array position at
// restore time. `presentationId` names one staging of the bytes: a host mints
// a new one whenever it stages bytes, so two attachments with the same
// presentationId carry the same bytes (the projection relies on this to tell
// a fresh read of a record from a change without reading the bytes).
export interface MutationAttachmentRef {
  presentationId: string;
  marker: number;
  name: string;
  mediaType: string;
  /** Which kind of attachment this ref stages. Absent on rows written before
   * file attachments existed, and read as "image". */
  kind?: AttachmentKind;
  /** The staged bytes' length, when the host knows it. A dehydrated record
   * carries it so a restore can render and cap the tile without the bytes. */
  size?: number;
  /** The staged bytes' content hash, when the host knows it. Lets a restore
   * pair a tile with bytes it already holds. */
  contentSha?: string;
}

// The wire id a composition travels under: the payload's clientMutationId
// when it carries one (a minted row re-submitting under its predecessor's
// id), the record's own storage key otherwise. This is the id the daemon
// journals the composition under - receipts, refusals, and authoritative
// feeds all name it - so every identity comparison that meets the wire uses
// this, while storage operations stay keyed on the record's own id. The
// difference between the two is exactly the inherited-uncertainty marker a
// mint leaves: a row whose effective wire id differs from its own key is a
// replacement of possibly-delivered work.
export function effectiveWireId(record: { clientMutationId: string; payload: { clientMutationId?: unknown } }): string {
  const payloadId = record.payload.clientMutationId;
  return typeof payloadId === "string" && payloadId !== "" ? payloadId : record.clientMutationId;
}

// "canceled" is the durable record of a user's Stop: the row was never
// attempted, so cancellation is a fact about the client, not a guess about
// the daemon. Only an explicit user Retry re-queues its work; no scan,
// reopen, or reclassification path may move it. "superseded" is the terminal
// settlement of a blockedUnknown row an explicit Retry or a proven-absent
// reconcile re-queued as a FRESH row: never dispatched again
// (nextDispatchable returns only submitting rows), never reopened - but its
// id and attempt evidence stay, so a receipt or in-band refusal from the real
// in-flight attempt still settles it exactly as before. The mint creates
// sibling work; it never claims to replace the predecessor's outcome.
export type MutationOutboxState = "submitting" | "blockedUnknown" | "canceled" | "superseded";
export type MutationRecoveryKind = "rejected" | "orphaned" | "editing";

// One submission as the client made it. The attachment type is a parameter so
// a host can carry its own bytes (the web's Blob) on the same record shape
// without that type reaching this module.
export interface MutationIntent<A extends MutationAttachmentRef = MutationAttachmentRef> {
  targetRef: string;
  threadId?: string;
  // The instance the target carried when this intent was made — the SAME
  // identity `expectedInstanceId` fences with (the model's instanceId, with
  // the thread id as its pre-instance fallback). Cleanup and Retry compare
  // this against the fused identity the current model presents, so a
  // replacement that rotates the instance while retaining the thread id is
  // still detected as a replacement. Optional because records written before
  // the field existed carry none, and such a row's identity falls back to its
  // threadId — exactly what a model with no instanceId presents.
  instanceId?: string;
  // When the person pressed, for an intent that takes time to write: it decides
  // whether a message belongs before or after a Clear. The write's own time
  // stands in when it is absent.
  createdAt?: number;
  method: string;
  payload: Record<string, unknown>;
  attachments: A[];
  optimisticDisplay: unknown;
  // The composer's text exactly as typed, "[image N]" anchors intact. The
  // payload's own text is not a substitute: a composer translates every marker
  // to prose at the submit boundary, so a payload restored straight into a
  // composer would carry sentences about images in place of the anchors its
  // tiles remove. Absent on intents no composer authored. Canonical skill
  // selections need no sibling field here: they ride payload.input as
  // {type: "skill", name} items, so the outbox, optimistic and recovery
  // records all carry them in the one record they already persist.
  composerText?: string;
  composerMentions?: readonly ComposerMention[];
  // The markers of composerText this composition's writer did NOT stage: an
  // anchor another writer's draft spelled whose bytes never travelled with
  // that text. The composer refuses to send one (the web's
  // unbackedImageMarkersIn), and a record without this fact would restore the
  // text as if it had staged every marker it names - so a reload would ship
  // the orphaned anchor as literal prose, or pair it with a retained tile at
  // the same number. Absent on records written before the field existed, on
  // rows no composer assembled, and on every composition with no adoption; a
  // marker is only ever here when a staging gesture could not have written it.
  adoptedImageMarkers?: readonly number[];
  // WHERE those anchors are, when the writer knew. The number list alone cannot
  // tell an adopted "[image 1]" from an identical literal the person typed
  // before it, so a repair after a reload would delete the first spelling -
  // the person's own prose - and leave the missing reference refusing Send.
  // Absent on rows written before the field existed; a reader then marks every
  // occurrence of an adopted number, as those builds did.
  adoptedImageRanges?: readonly ImageMarkerRange[];
  // The composer pane's durable seat that authored this composition. It
  // rides the outbox record into the recovery row a refusal creates, so the
  // authoring pane's mount restore can find its own bounced work - and no
  // other pane's. Absent on non-composer and native enqueues.
  compositionOwnerId?: string;
  // Native local-draft ownership only. Never copied into the RPC payload;
  // absent on older rows and on hosts that do not use native draft capture.
  draftCaptureToken?: string;
  // A transcript action did not consume the composer. Refusal recovery stays
  // explicit rather than replacing even an empty draft. Local only, not RPC.
  preserveComposer?: boolean;
}

export interface MutationRecord<A extends MutationAttachmentRef = MutationAttachmentRef> extends MutationIntent<A> {
  version: 1;
  clientMutationId: string;
  // The daemon queue entries a confirmed receipt or pending projection says
  // this command's message owns. Never populated from a local promotion's
  // expected-entry precondition: that names a different message until the
  // daemon confirms consumption.
  queueEntryIds?: readonly string[];
  // Which client (page, app instance) submitted this mutation. Storage is
  // shared per origin, so without it every reader claims every other reader's
  // records as its own — see isOwnMutationRecord. Optional because records
  // written before the field existed carry none, and unattributed records stay
  // claimable rather than losing their sender's routing mid-deploy.
  originClientId?: string;
  intentSequence: number;
  createdAt: number;
}

export interface MutationOutboxRecord<A extends MutationAttachmentRef = MutationAttachmentRef>
  extends MutationRecord<A> {
  state: MutationOutboxState;
  attempted?: boolean;
  // How many attempts this row has in flight or unresolved - a mark
  // increments, an in-band refusal decrements its own. `attempted` is the
  // boolean the reconcile park and Stop's cancel guard read; this count is
  // what keeps that boolean honest when one row carries more than one
  // unresolved attempt (two tabs dispatching concurrently, or a
  // transport-failed attempt followed by a refused retry). Optional because
  // records written before the field existed carry none: a missing count
  // then reads as the attempted boolean's own evidence - one unresolved
  // attempt when true, zero when false - and a record with neither field
  // (a row from before this field, persisted untouched through every later schema
  // version) keeps one unresolved attempt as its baseline, because its
  // delivery state from that era is unknown and only an explicit
  // `attempted: false` proves no earlier attempt.
  unresolvedAttempts?: number;
  // The ref the composer that sent this row was DISPLAYING when it enqueued
  // the row: a recovery resend can target a destination a peer retargeted
  // the row to, while the sending pane still displays the superseded ref -
  // and a Stop on that displayed session must still cancel the row, or the
  // send dispatches after a Stop the user pressed on the session they were
  // looking at. Absent on ordinary enqueues and on rows written before the
  // field existed; Stop's cancel scan matches a missing value as never.
  displayedRef?: string;
  // The displayed ref's own stop epoch at enqueue time - the twin of
  // stopEpochAtEnqueue for the ref `displayedRef` names. Every seam that can
  // make an attempted or parked row dispatchable again (a refusal's rollback,
  // a reconcile's reopen) checks BOTH epochs before it reopens, so a Stop on
  // the still-displayed session holds the row canceled exactly like one on
  // the destination. Absent on ordinary rows; a missing capture reads as
  // zero, the conservative direction.
  displayedStopEpochAtEnqueue?: number;
  // The ref's stop epoch at enqueue time - the barrier's own read,
  // stored. A refusal proves the attempt never landed, and a Stop whose
  // cancel scan skipped this attempted row bumped the epoch after this
  // capture - the refusal's rollback then holds the row canceled (released
  // only by an explicit Retry) instead of returning it dispatchable ahead
  // of the interrupt that Stop already queued. A Stop before the first
  // dispatch needs no capture: the cancel scan cancels the unattempted row
  // outright, so the enqueue-time capture fences exactly the reachable
  // interleavings. Optional because rows written before the field existed
  // carry none; a missing capture reads as zero, the conservative direction.
  stopEpochAtEnqueue?: number;
  // True only on a row a crossed Stop FENCED - the pre-transport gate's park
  // and the reconcile's crossed-hold - naming the Stop as the reason the row
  // is not delivering. The fence stops the row's DELIVERY, not the queue: a
  // row so stamped must not block what follows it in FIFO order, because the
  // thing most likely queued behind it is the Stop's own interrupt, which the
  // daemon must receive for the session to stop. A row parked for any other
  // reason (an attempt whose outcome nobody can vouch for) carries no stamp
  // and keeps the queue closed behind it - the conservative direction. The web
  // stamps one more row: a queue cancel that only a daemon can settle, refused
  // where none runs, because a message behind it is what starts one.
  // Absent on rows written before the field existed and on rows native owns.
  stopFenced?: boolean;
}

export interface MutationOptimisticRecord<A extends MutationAttachmentRef = MutationAttachmentRef>
  extends MutationRecord<A> {
  state: "accepted";
}

export interface MutationRecoveryRecord<A extends MutationAttachmentRef = MutationAttachmentRef>
  extends MutationOutboxRecord<A> {
  recoveryKind: MutationRecoveryKind;
  // Composition CAS version; absent on older records and interpreted as zero.
  compositionRevision?: number;
  // Composer pane that last wrote this composition. Stable across child
  // remounts and distinct for every pane; absent on older or native records.
  compositionOwnerId?: string;
  // Local browser draft snapshot incorporated into this recovery row. Not an
  // RPC field; absent on older rows and on native recovery records.
  localDraftRevisionId?: string;
  // Why the daemon refused, in its own words. Without it a recovery row can
  // only say that something did not happen: a Steer or Stop refused with
  // nothing on screen explaining why. Optional because records written before
  // this existed carry no reason, and because some recovery kinds (orphaned)
  // have no daemon message to carry.
  recoveryReason?: string;
}

// --- receipt settlement ------------------------------------------------------

// The accepted optimistic copy of a record a "pending" receipt settled: the
// one whitelist of fields the web IndexedDB adapter and the native adapter
// both build by hand, so the two can no longer drift. Every field is named
// explicitly rather than spread, because a source may be a recovery record
// (recoveryKind/recoveryReason) or an outbox record (attempted, its own
// state) and none of those is part of MutationOptimisticRecord: spreading one
// would leak the outbox-only `attempted` flag into the accepted row the
// optimistic table and its readers expect.
export function acceptedRecord<A extends MutationAttachmentRef = MutationAttachmentRef>(
  source: MutationRecord<A>,
): MutationOptimisticRecord<A> {
  return {
    version: source.version,
    clientMutationId: source.clientMutationId,
    // Provenance survives the outbox -> optimistic transition: dropping it
    // would make the accepted-but-unreflected mutation unattributed, and every
    // tab would claim it as its own send.
    originClientId: source.originClientId,
    intentSequence: source.intentSequence,
    createdAt: source.createdAt,
    targetRef: source.targetRef,
    threadId: source.threadId,
    // The enqueue-time instance rides the transition like provenance does:
    // dropping it would leave the accepted record identifying itself by
    // threadId alone, the pre-instance shape a replacement that retains the
    // thread id is invisible to.
    instanceId: source.instanceId,
    method: source.method,
    ...(source.queueEntryIds ? { queueEntryIds: source.queueEntryIds } : {}),
    payload: source.payload,
    attachments: source.attachments,
    optimisticDisplay: source.optimisticDisplay,
    draftCaptureToken: source.draftCaptureToken,
    state: "accepted",
  };
}

// The "receipt carries input display" half of the rule `retainsAcceptedCopy`
// builds on: the source record's display holds an input array the pending row
// renders.
export function carriesOptimisticInput(record: { optimisticDisplay: unknown }): boolean {
  const display = record.optimisticDisplay;
  return display !== null && typeof display === "object" && "input" in display && Array.isArray(display.input);
}

// Whether a receipt settles a record into an accepted optimistic copy instead
// of retiring it. A "pending" receipt means accepted but not yet described by
// authoritative state. The daemon reports pending for exactly the mutations
// whose acceptance a read cannot yet prove (every input-bearing turn verb and
// notes/human/set), and the host owes each of them a kept copy until a later
// read's authoritative ids settle it. For the turn verbs the kept copy is the
// optimistic display itself; a note carries no display, but its kept copy is
// what tells humanNoteDrafts' post-retry lookup an accepted save is pending
// rather than settled elsewhere. A receipt-only control (a Stop) settles
// terminal at acceptance and keeps no copy. Both adapters call this, so the
// retention rule cannot drift between them.
export function retainsAcceptedCopy(
  source: { optimisticDisplay: unknown; method: string },
  projectionState: string,
): boolean {
  return projectionState === "pending" && (carriesOptimisticInput(source) || source.method === "notes/human/set");
}

// Whether settling a record also retires its recovery row. A recovery row a
// composer has edited (compositionRevision above zero) holds the user's
// unsent text and outlives the settlement; hosts with no composer never write
// a revision, so every row of theirs settles.
export function settlementRetiresRecovery(recovery: { compositionRevision?: number }): boolean {
  return (recovery.compositionRevision ?? 0) === 0;
}

// --- client provenance -------------------------------------------------------

// The store this client's identity is remembered in: per client, stable across
// that client's restarts. The web passes a lazy sessionStorage adapter (per
// tab, surviving a reload); a host without one passes `undefined` and gets a
// per-process identity that lives as long as the instance does. Structural on
// purpose — no DOM types here — and every access is guarded, because a
// storage can throw as easily as it can be missing.
export interface ClientIdentityStorage {
  getItem(key: string): string | null;
  setItem(key: string, value: string): void;
}

export interface ClientIdentity {
  ownClientId(): string;
  isOwnMutationRecord(record: { originClientId?: string }): boolean;
}

const STORAGE_KEY = "evener-hub.mutation-client-identity";

// A fresh storeable identity, over the same secure-UUID helper mutation ids
// use: createSecureUUID already prefers randomUUID and falls back to an
// RFC4122-shaped id built from getRandomValues, or, lacking either, its own
// documented non-crypto id — so this module carries no second fallback of
// its own, and no default source: a host's random capability (globalThis.crypto,
// expo-crypto, none) is never this package's to assume.
function newClientIdentity(randomSource: SecureRandomSource): string {
  return `mutation-client-${createSecureUUID(randomSource)}`;
}

// One identity per instance, not a module singleton: the package names no
// browser global (sessionStorage is the web's, not every host's), and a host
// that builds a second instance over a second storage — a second tab's
// worker, a test double — must get a second identity rather than silently
// inheriting the first instance's.
//
// One client, one identity: once an instance has an identity — adopted from
// storage or generated — it is returned as-is and never replaced. In
// particular an identity created while storage was unavailable must survive
// storage becoming available later; reading storage again would switch
// identity mid-life and make records stamped with the first one look like
// another client's.
export function createClientIdentity(
  storage: ClientIdentityStorage | undefined,
  randomSource: SecureRandomSource,
): ClientIdentity {
  let identity: string | undefined;

  function ownClientId(): string {
    if (identity !== undefined) return identity;
    // Best-effort: the identity below keeps this client consistent either way.
    const stored = tryOrUndefined(() => storage?.getItem(STORAGE_KEY));
    if (stored !== null && stored !== undefined && stored !== "") {
      identity = stored;
      return stored;
    }
    const generated = newClientIdentity(randomSource);
    identity = generated;
    tryOrUndefined(() => storage?.setItem(STORAGE_KEY, generated));
    return generated;
  }

  // Whether a durable record belongs to this client: unattributed records
  // (written before the field existed) stay claimable so an in-flight
  // submission survives a deploy, but a record naming another client is
  // never ours.
  function isOwnMutationRecord(record: { originClientId?: string }): boolean {
    return record.originClientId === undefined || record.originClientId === ownClientId();
  }

  return { ownClientId, isOwnMutationRecord };
}
