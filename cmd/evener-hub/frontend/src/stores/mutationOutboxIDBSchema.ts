import { requestResult } from "./idbConnection";
import type {
  MutationAttachment,
  MutationOptimisticRecord,
  MutationOutboxRecord,
  MutationRecoveryRecord,
  MutationStopCapture,
} from "./mutationOutbox";

export type MutationOutboxOperation =
  | "markAttempted"
  | "unmarkAttempted"
  | "enqueueIntent"
  | "enqueueInterruptAndCancel"
  | "cancelUnattempted"
  | "discardCanceled"
  | "mintRetry"
  | "settleReceipt"
  | "transferToRecovery"
  | "updateRecoveryInput"
  | "retireDeliveredPromoteRecoveries"
  | "preserveRecoveryComposition"
  | "discardRecovery"
  | "resendRecovery"
  | "editQueuedMessage"
  | "removeQueuedMessage"
  | "retargetOutbox"
  | "moveMessagesBehindClear";

export type VersionedMutationRecoveryRecord = MutationRecoveryRecord & {
  compositionRevision?: number;
  // Set only by a refusal that never reached the daemon (the hub refused the
  // request's shape before any execution, so the daemon journaled nothing for
  // the wire): the wire may still be applied by an outstanding attempt, and
  // the recovery's resend must INHERIT the wire identity so the daemon's
  // journal replays instead of applying the composition twice.
  wireDeliveryUncertain?: boolean;
  // The wire's JOURNALED composition, frozen at transferToRecovery time on a
  // delivery-uncertain recovery. The resend's byte-identity is judged against
  // this immutable copy, never the record's mutable payload: the composer's
  // autosave replaces payload.input in place, and the Send path itself
  // persists before resending, so the current payload - and the
  // compositionRevision every such persist bumps - cannot tell an edit from
  // a no-op save. Absent on journaled-rejected recoveries (fresh ids there)
  // and on legacy marked rows written before this field existed, which fail
  // closed to a fresh id.
  originalWirePayload?: Record<string, unknown>;
  // The staged bytes behind originalWirePayload, frozen in the same breath.
  // The payload's attachmentRefId names one of these presentation ids, and an
  // edit that replaces the record's own attachments must not take the bytes
  // the uncertain wire may still need away from the resend or the retained
  // accepted copy.
  originalWireAttachments?: MutationAttachment[];
};

export type MutationRecoveryResendResult =
  // retiredIds: the outbox rows the consumption retired (every other row of
  // a consumed recovery's wire - the caller resolves their in-memory
  // delivery registrations in the same breath).
  | { status: "sent"; record: MutationOutboxRecord; retiredIds: string[] }
  | { status: "consumed" }
  | { status: "refused" };

// The verbs that carry a message and nothing of the conversation it was written
// in: a drain or a promotion points at that conversation's queue.
export const MESSAGE_METHODS: ReadonlySet<string> = new Set(["turn/start", "turn/queue", "turn/steer"]);

// What retargetOutbox moved to the resumed ref, by store: the caller drives its
// per-ref bookkeeping when ANY of them moved (an optimistic-only or
// recovery-only identity change still needs the new ref pinned and armed).
export interface RetargetedMutations {
  outbox: MutationOutboxRecord[];
  optimistic: MutationOptimisticRecord[];
  recovery: MutationRecoveryRecord[];
}

export interface MutationOutboxIndexedDBOptions {
  indexedDB?: IDBFactory;
  databaseName?: string;
  createMutationId?: () => string;
  createPresentationId?: () => string;
  now?: () => number;
  onWriteStalled?: (waiting: boolean) => void;
  // Storage-fault seam used to prove IndexedDB rollback at commit boundaries.
  beforeCommit?: (operation: MutationOutboxOperation) => void;
  // Diagnostic sink for the outbox database's open/watchdog/upgrade/retire
  // failure paths. Purely observational: a throwing reporter cannot change the
  // storage outcome. Defaults to one console.warn line with a stable prefix.
  onOpenDiagnostic?: (diagnostic: MutationOutboxOpenDiagnostic) => void;
}

// The displayed-ref half a recovery Send's press must name, beyond the base
// capture pair (MutationStopCapture): the ref this pane renders, whose Stop
// epoch the resend fences alongside the destination's - after a peer
// retarget the two differ, and a Stop on the still-displayed session names
// the displayed ref, so the resend stamps it on the row it enqueues.
export type DisplayedRecoveryStopCapture = MutationStopCapture & { displayedRef: string };

export const DATABASE_NAME = "evener-mutation-outbox";
// Version 6 is a compatibility fence, not a schema migration: the upgrade
// handler below is unchanged and purely additive. This build persists
// dehydrated records: the payload names each attachment by its marker and
// attachmentRefId while the bytes live in the record's Blob attachments. A
// version-5 tab reading such a row finds no inline `data` and dispatches a
// request with no attachment bytes at all. A version-4 tab is worse still: it
// fences only at the seams around dispatch, so a mixed-version share would
// let it commit attempt evidence on - and then redispatch - a row a newer Stop
// crossed, while its cancel scan misses displayed-ref rows entirely (the
// original #5182 High again, mixed-version); it also re-enables parked rows in
// place, so it could reopen a "superseded" row this build settles terminal at
// a mint, and its markUnknown would reclassify one back to blockedUnknown -
// reopening a path around the explicit-Retry mint entirely. The older eras'
// hazards (uncounted attempt evidence, a canceled row stalling an old tab's
// FIFO) sit below that and stay fenced by the same bump. An older open against
// this database fails with VersionError, and the old tab fails closed
// (storage-unavailable errors) instead of silently misfencing: the safe
// mixed-version state is a reload, never a silent share
// (docs/design/stop-cancellation-outbox.md §8).
// The schema-fence version, exported so tests assert against the production
// constant rather than a literal a future bump strands.
export const DATABASE_VERSION = 6;
export const OUTBOX_STORE = "outbox";
export const OPTIMISTIC_STORE = "optimistic";
export const RECOVERY_STORE = "recovery";
export const SEQUENCE_STORE = "sequences";
export const TARGET_SEQUENCE_INDEX = "byTargetSequence";
export const STORAGE_WAIT_MS = 10_000;

// The store scope every enqueue transaction opens: the three active record
// stores plus the sequence store. All three record stores are locked so the
// cross-store clientMutationId uniqueness check (#assertMutationIdAvailable)
// reads and writes under one transaction.
export const ENQUEUE_STORES = [OUTBOX_STORE, OPTIMISTIC_STORE, RECOVERY_STORE, SEQUENCE_STORE];

// The DOMException names IndexedDB uses when storage itself refuses: a full
// origin, a browser that denies this origin storage, a schema version another
// tab moved, a connection closed under the transaction, a transaction the
// browser aborted, an internal failure. Names that judge the record written
// (DataError, DataCloneError, ConstraintError: its key, its payload, a
// duplicate id) or that only this code's own bugs raise (NotFoundError for a
// missing store, TransactionInactiveError for a request on a finished
// transaction) are absent on purpose. An AbortError cannot stand in for a
// record judgment: the outbox adapter races a transaction's body against its
// completion, so a body that throws rejects with its own error before the
// abort it causes is reported, and IDBConnection rejects an open whose schema
// upgrade threw with IDBUpgradeError, not the abort.
const STORAGE_REFUSAL_NAMES: ReadonlySet<string> = new Set([
  "QuotaExceededError",
  "SecurityError",
  "VersionError",
  "InvalidStateError",
  "UnknownError",
  "AbortError",
]);

// Whether IndexedDB raised this error because storage refused. Matched by name
// because DOMExceptions from another realm fail instanceof.
export function isStorageRefusal(error: unknown): boolean {
  const name = typeof error === "object" && error !== null ? (error as { name?: unknown }).name : undefined;
  return typeof name === "string" && STORAGE_REFUSAL_NAMES.has(name);
}

// The outbox's storage failed: an open the database refused or that another
// tab's older schema blocked, a connection superseded mid-open, or a read or
// write the browser refused. Callers tell storage failing from a rejected
// record by this brand, never by message.
//
// The one neutral message is what a person reads. The same error covers reads,
// Stop, cancel, and enqueue writes, so the sentence must read after any action
// headline ("Send failed: ...", "Stop failed: ...") and name neither a draft
// nor a cause. What the browser or this adapter said is the `cause`.
export class MutationStorageError extends Error {
  constructor(cause?: unknown) {
    super("It didn't go through. Try again.", { cause });
    this.name = "MutationStorageError";
  }
}

// An open or a transaction that timed out. It is a bare retryable detail, never
// a gate - a stuck open is not remembered, so every later operation still
// attempts the open and a send after the open recovers succeeds.
export class MutationStorageTimeoutError extends MutationStorageError {
  constructor() {
    super();
    this.name = "MutationStorageTimeoutError";
  }
}

// The four failure-prone paths on the outbox database. These are the open
// failures that can precede the wedged Chromium connection coordinator
// (crbug 40278488), where open() fires neither success, error, nor blocked, so
// a later recurrence is only visible through what was recorded on the way in.
// Observation only: nothing here changes the storage outcome.
export type MutationOutboxOpenDiagnosticPath =
  | "open-timeout"
  | "open-blocked"
  | "upgrade-abandoned"
  | "versionchange-retire";

export interface MutationOutboxOpenDiagnostic {
  // The database the path ran against, and its schema version fence.
  database: string;
  version: number;
  path: MutationOutboxOpenDiagnosticPath;
  // True when an open's schema-upgrade (versionchange) transaction was live at
  // the moment the record was made: always true for an upgradeneeded handler,
  // true for a timeout that lands while the upgrade is still open, false once
  // the upgrade has committed or for the blocked and retire paths.
  versionchangeTransaction: boolean;
}

// The default sink: one console line with a stable prefix, greppable from a
// device log. It is the only place that knows about the console, so tests
// inject their own reporter and assert on records, not console text.
export function warnOpenDiagnostic(diagnostic: MutationOutboxOpenDiagnostic): void {
  console.warn("evener mutation outbox:", diagnostic);
}

// A real run - the dev server or a built bundle - gets the console line; the
// unit-test process does not, because tests install their own reporter and the
// shared console guard treats any unspied output as a failure. This is the same
// test-aware branch AppShell and ConnectionBanner already use, and it changes
// no storage behavior.
export const DEFAULT_OPEN_DIAGNOSTIC: (diagnostic: MutationOutboxOpenDiagnostic) => void =
  import.meta.env.MODE === "test" ? () => {} : warnOpenDiagnostic;

export interface TargetSequence {
  targetRef: string;
  lastSequence: number;
  // The ref's durable stop epoch (§4's stop barrier): bumped inside every
  // Stop's cancel transaction and compared by an enqueue carrying a click-time
  // capture. Rides the sequence row so the barrier needs no schema change.
  stopEpoch?: number;
}

// Shared transaction, ID, clock, and post-commit listener seams passed from
// MutationOutboxIndexedDB to its write workflow modules.
export interface MutationOutboxIDBRuntime {
  write<T>(
    stores: string | string[],
    operation: MutationOutboxOperation | undefined,
    body: (transaction: IDBTransaction) => Promise<T>,
  ): Promise<T>;
  createMutationId(): string;
  createPresentationId(): string;
  now(): number;
  notifyQuietly(notify: () => void): void;
  emitSettled(targetRef: string): void;
  emitRetiredIds(retiredIds: string[]): void;
  emitSupersededDiscard(targetRef: string): void;
}

export function upgradeMutationOutboxSchema(database: IDBDatabase): void {
  if (!database.objectStoreNames.contains(OUTBOX_STORE)) {
    const outbox = database.createObjectStore(OUTBOX_STORE, { keyPath: "clientMutationId" });
    outbox.createIndex(TARGET_SEQUENCE_INDEX, ["targetRef", "intentSequence"], { unique: true });
  }
  if (!database.objectStoreNames.contains(OPTIMISTIC_STORE)) {
    const optimistic = database.createObjectStore(OPTIMISTIC_STORE, { keyPath: "clientMutationId" });
    optimistic.createIndex(TARGET_SEQUENCE_INDEX, ["targetRef", "intentSequence"], { unique: true });
  }
  if (!database.objectStoreNames.contains(RECOVERY_STORE)) {
    const recovery = database.createObjectStore(RECOVERY_STORE, { keyPath: "clientMutationId" });
    recovery.createIndex(TARGET_SEQUENCE_INDEX, ["targetRef", "intentSequence"]);
  }
  if (!database.objectStoreNames.contains(SEQUENCE_STORE)) {
    database.createObjectStore(SEQUENCE_STORE, { keyPath: "targetRef" });
  }
}

// The cross-store uniqueness invariant the port's enqueue contract states
// (appwire-client .../mutation/outbox.ts): a freshly generated
// clientMutationId must be absent from all three active stores before it is
// written. The outbox's own `add` rejects a within-store duplicate as its
// backstop; this catches a collision with a record that has already moved to
// optimistic or recovery, which would otherwise let a later settlement keyed
// on the id overwrite or discard that older active record. Throws before any
// write, so the enclosing transaction aborts and its sequence allocation
// rolls back; the id is rejected, never silently regenerated.
export async function assertMutationIdAvailable(transaction: IDBTransaction, clientMutationId: string): Promise<void> {
  const [outbox, optimistic, recovery] = await Promise.all([
    requestResult(transaction.objectStore(OUTBOX_STORE).get(clientMutationId)),
    requestResult(transaction.objectStore(OPTIMISTIC_STORE).get(clientMutationId)),
    requestResult(transaction.objectStore(RECOVERY_STORE).get(clientMutationId)),
  ]);
  if (outbox !== undefined || optimistic !== undefined || recovery !== undefined) {
    throw new Error(`clientMutationId is already active in the mutation outbox: ${clientMutationId}`);
  }
}

export async function allocateSequence(transaction: IDBTransaction, targetRef: string): Promise<number> {
  const store = transaction.objectStore(SEQUENCE_STORE);
  const current = await requestResult<TargetSequence | undefined>(store.get(targetRef));
  const next = (current?.lastSequence ?? 0) + 1;
  // The spread preserves the row's stopEpoch: an allocation that dropped it
  // would silently reset the ref's stop barrier for every later enqueue.
  await requestResult(store.put({ ...current, targetRef, lastSequence: next } satisfies TargetSequence));
  return next;
}

export async function stopEpochOf(transaction: IDBTransaction, targetRef: string): Promise<number> {
  const row = await requestResult<TargetSequence | undefined>(transaction.objectStore(SEQUENCE_STORE).get(targetRef));
  return row?.stopEpoch ?? 0;
}

// One Stop, one bump, inside the Stop's own cancel transaction: the bump is
// what a later-committing enqueue compares its click-time capture against.
export async function bumpStopEpoch(transaction: IDBTransaction, targetRef: string): Promise<void> {
  const store = transaction.objectStore(SEQUENCE_STORE);
  const current = await requestResult<TargetSequence | undefined>(store.get(targetRef));
  await requestResult(
    store.put({
      ...current,
      targetRef,
      lastSequence: current?.lastSequence ?? 0,
      stopEpoch: (current?.stopEpoch ?? 0) + 1,
    } satisfies TargetSequence),
  );
}

// The dual-ref fence's ONE predicate, the comparison every fence site
// consumes: whether a Stop landed on either ref the row crosses since its
// enqueue-time baselines were captured. A missing baseline or a missing
// displayed ref reads as never (zero), the conservative direction. The
// optional epochs hand the predicate readings the caller's own transaction
// already took (the reauthorization path validates and refreshes against
// one read per ref), so folding a site here costs no extra sequence-store
// reads. A Stop does not cross a queue cancel: it starts no turn, and only
// the answer to its repeat says whose the message is.
export async function fenceCrossedSinceEnqueue(
  transaction: IDBTransaction,
  record: MutationOutboxRecord,
  epochs?: { stopEpoch?: number; displayedStopEpoch?: number },
): Promise<boolean> {
  if (record.method === "turn/cancelQueued") return false;
  const stopEpoch = epochs?.stopEpoch ?? (await stopEpochOf(transaction, record.targetRef));
  if (stopEpoch > (record.stopEpochAtEnqueue ?? 0)) return true;
  if (record.displayedRef === undefined) return false;
  const displayedStopEpoch = epochs?.displayedStopEpoch ?? (await stopEpochOf(transaction, record.displayedRef));
  return displayedStopEpoch > (record.displayedStopEpochAtEnqueue ?? 0);
}
