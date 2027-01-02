import { requestResult } from "./idbConnection";
import { ownClientId } from "./mutationClientIdentity";
import type {
  MutationOptimisticRecord,
  MutationOutboxRecord,
  MutationRecord,
  MutationRecoveryRecord,
} from "./mutationOutbox";
import { effectiveWireId, settlementRetiresRecovery, takenBackMessageId } from "./mutationOutbox";
import {
  allocateSequence,
  assertMutationIdAvailable,
  OPTIMISTIC_STORE,
  OUTBOX_STORE,
  RECOVERY_STORE,
  type VersionedMutationRecoveryRecord,
} from "./mutationOutboxIDBSchema";
import { isCancelableByStop, wireIdentityUncertain } from "./mutationOutboxIDBShape";

export async function cancelUnattemptedInTx(transaction: IDBTransaction, targetRef: string): Promise<string[]> {
  const store = transaction.objectStore(OUTBOX_STORE);
  const records = await requestResult<MutationOutboxRecord[]>(store.getAll());
  const canceled: string[] = [];
  for (const record of records) {
    // A retargeted recovery resend carries the displayed ref it was sent
    // from, so a Stop on that still-displayed session cancels it too - the
    // post-enqueue half of the dual-ref Stop fence. Ordinary rows name only
    // their own targetRef.
    if (record.targetRef !== targetRef && record.displayedRef !== targetRef) continue;
    if (!isCancelableByStop(record)) continue;
    await requestResult(store.put({ ...record, state: "canceled" }));
    canceled.push(record.clientMutationId);
  }
  return canceled;
}

// THE WIRE FAMILY, one home for "which records belong to this composition":
// every record of one effective wire id across all three stores. The wire
// is the identity the daemon journals and settles prove, so every sweep -
// a settlement retiring the wire's remaining rows, the recovery resend
// consuming a wire, the transfer coalesce looking for a live copy - must ask
// the SAME question or the sweeps diverge per seam, which is exactly the
// corner pattern rounds 3-5 kept finding (a submitting sibling here, a
// recovery sibling there, one store forgotten).
export async function resolveWireFamily(
  transaction: IDBTransaction,
  wireId: string,
  options: { readOptimistic?: boolean; readRecovery?: boolean } = {},
): Promise<{
  outbox: MutationOutboxRecord[];
  optimistic: MutationOptimisticRecord[];
  recovery: MutationRecoveryRecord[];
}> {
  // Reads only the stores this transaction spans AND the caller sweeps: a
  // settlement resolves all three once; the resend consume reads the
  // outbox alone (its write must not wait on recovery projection reads);
  // the transfer coalesce asks for the recovery copies only. One read
  // round per question - the note editor's tightly-sequenced flows wedge
  // on extra read rounds inside a write (the markAttempted precedent), so
  // no sweeper re-resolves what it already holds.
  const read = async <T>(store: string, wanted: boolean): Promise<T[]> =>
    wanted && transaction.objectStoreNames.contains(store)
      ? requestResult<T[]>(transaction.objectStore(store).getAll())
      : [];
  const [outbox, optimistic, recovery] = await Promise.all([
    read<MutationOutboxRecord>(OUTBOX_STORE, true),
    read<MutationOptimisticRecord>(OPTIMISTIC_STORE, options.readOptimistic === true),
    read<MutationRecoveryRecord>(RECOVERY_STORE, options.readRecovery === true),
  ]);
  return {
    outbox: outbox.filter((record) => effectiveWireId(record) === wireId),
    optimistic: optimistic.filter((record) => effectiveWireId(record) === wireId),
    recovery: recovery.filter((record) => effectiveWireId(record) === wireId),
  };
}

// Retire the wire's records, one rule per store so every caller shares it:
// outbox rows delete whatever their state (the wire's outcome decided, they
// are dead work; their late outcomes land inert on a missing row, the same
// semantics a late receipt against a settled row already has); recovery rows
// retire only when UNEDITED (settlementRetiresRecovery - an independently
// edited composition survives every sweep); optimistic rows delete only when
// the caller proves delivery (a settlement) - a resend has no such proof and
// leaves accepted copies to settlement's own authority. Returns every retired
// storage key so the caller can resolve in-memory bookkeeping synchronously.
// The family is one the caller already resolved (resolveWireFamily), so
// no sweeper re-reads what it holds.
export async function retireWireFamily(
  transaction: IDBTransaction,
  family: {
    outbox: MutationOutboxRecord[];
    optimistic: MutationOptimisticRecord[];
    recovery: MutationRecoveryRecord[];
  },
  options: {
    excludeKeys: ReadonlySet<string>;
    sweepOptimistic: boolean;
    sweepRecovery: boolean;
    // The generation bound's state filter: retire only terminal
    // "superseded" copies, leaving every LIVE row of the wire untouched.
    // Used by the mint (mintFreshRow) - the redundant older generations
    // of a wire are safe to delete precisely because they are terminal,
    // while a submitting sibling mid-flight keeps its lifecycle and
    // evidence whatever the mint is doing.
    onlySuperseded?: boolean;
  },
): Promise<string[]> {
  const retired: string[] = [];
  for (const record of family.outbox) {
    if (options.excludeKeys.has(record.clientMutationId)) continue;
    if (options.onlySuperseded === true && record.state !== "superseded") continue;
    await requestResult(transaction.objectStore(OUTBOX_STORE).delete(record.clientMutationId));
    retired.push(record.clientMutationId);
  }
  if (options.sweepOptimistic) {
    for (const record of family.optimistic) {
      if (options.excludeKeys.has(record.clientMutationId)) continue;
      await requestResult(transaction.objectStore(OPTIMISTIC_STORE).delete(record.clientMutationId));
      retired.push(record.clientMutationId);
    }
  }
  if (options.sweepRecovery) {
    for (const record of family.recovery) {
      if (options.excludeKeys.has(record.clientMutationId)) continue;
      if (!settlementRetiresRecovery(record)) continue;
      await requestResult(transaction.objectStore(RECOVERY_STORE).delete(record.clientMutationId));
      retired.push(record.clientMutationId);
    }
  }
  return retired;
}

// Resolve-and-retire for callers that do not already hold the family (the
// resend consume). The read flags follow the sweep flags so the write never
// waits on stores it will not touch.
export async function retireWireSiblings(
  transaction: IDBTransaction,
  wireId: string,
  options: {
    excludeKeys: ReadonlySet<string>;
    sweepOptimistic: boolean;
    sweepRecovery: boolean;
    onlySuperseded?: boolean;
  },
): Promise<string[]> {
  const family = await resolveWireFamily(transaction, wireId, {
    readOptimistic: options.sweepOptimistic,
    readRecovery: options.sweepRecovery,
  });
  return retireWireFamily(transaction, family, options);
}

// Ends the edit whose cancel the daemon will not answer with the message. The
// message still runs, so a copy of it would run twice. When the cancel may have
// taken it out, the copy may be the only one: it stays, marked as one that may
// have arrived. A copy the person has already changed is theirs.
export async function endEdit(
  transaction: IDBTransaction,
  cancel: MutationOutboxRecord,
  mayBeTaken: boolean,
): Promise<void> {
  if (cancel.method !== "turn/cancelQueued") return;
  const store = transaction.objectStore(RECOVERY_STORE);
  const messageId = takenBackMessageId(effectiveWireId(cancel));
  const message = await requestResult<VersionedMutationRecoveryRecord | undefined>(store.get(messageId));
  if (!message || !settlementRetiresRecovery(message)) return;
  if (mayBeTaken) await requestResult(store.put({ ...message, state: "blockedUnknown" }));
  else await requestResult(store.delete(messageId));
}

// The settle-time retirement ruling: a settled note save is the note's
// truth, and an OLDER blockedUnknown note row on the same target is stale
// work that a later reconcile could still re-queue as a fresh row -
// dispatching the older text AFTER the newer save landed. The
// mint's own ordering guard only sees newer saves that are still queued or
// waiting; a newer save that already settled is invisible to it. Retire the
// older row to terminal "superseded" here, in the settlement's own write:
// state change only, keeping its id and attempt evidence so a receipt or
// in-band refusal from its own real in-flight attempt still settles it,
// exactly like the mint's superseded semantics - and superseded rows never
// dispatch again (nextDispatchable returns only submitting rows).
export async function retireOlderBlockedNoteRows(
  transaction: IDBTransaction,
  source: MutationRecord | undefined,
): Promise<string[]> {
  if (source?.method !== "notes/human/set") return [];
  const store = transaction.objectStore(OUTBOX_STORE);
  const records = await requestResult<MutationOutboxRecord[]>(store.getAll());
  const supersededIds: string[] = [];
  for (const record of records) {
    if (
      record.method === "notes/human/set" &&
      record.targetRef === source.targetRef &&
      record.intentSequence < source.intentSequence &&
      record.state === "blockedUnknown"
    ) {
      await requestResult(store.put({ ...record, state: "superseded" }));
      supersededIds.push(record.clientMutationId);
    }
  }
  // The ids return to the settlement's retiredIds notification: these rows
  // leave every pending surface in this same write, so the runtime's
  // in-memory delivery registrations must clear through the same
  // post-commit channel every other retired row uses - or a storage wedge
  // before the next background read leaves them refusing fallback sends
  // for work that can never dispatch again (round-8 Medium).
  return supersededIds;
}

// A later accepted note supersedes refused earlier text, not chat recovery
// or unresolved transport. Retire it in the same canonical-settlement write.
export async function discardSupersededNoteRecovery(
  transaction: IDBTransaction,
  source: MutationRecord | undefined,
): Promise<void> {
  if (source?.method !== "notes/human/set") return;
  const store = transaction.objectStore(RECOVERY_STORE);
  const records = await requestResult<MutationRecoveryRecord[]>(store.getAll());
  for (const record of records) {
    if (
      record.method === "notes/human/set" &&
      record.targetRef === source.targetRef &&
      record.intentSequence < source.intentSequence &&
      settlementRetiresRecovery(record)
    ) {
      await requestResult(store.delete(record.clientMutationId));
    }
  }
}

// Whether a newer save for the same note is already queued or waiting in
// the outbox: the reconcile mint's ordering guard. "The same note" is the
// session's human note - one note per target ref. A newer REJECTED save
// sitting in recovery does not count: its retry is the editor's next
// save, never a dispatch this row could overtake, and a canceled newer
// save is the user's own durable decision against that text.
export async function newerNoteSaveWaiting(
  transaction: IDBTransaction,
  record: MutationOutboxRecord,
): Promise<boolean> {
  const records = await requestResult<MutationOutboxRecord[]>(transaction.objectStore(OUTBOX_STORE).getAll());
  return records.some(
    (candidate) =>
      candidate.method === "notes/human/set" &&
      candidate.targetRef === record.targetRef &&
      candidate.intentSequence > record.intentSequence &&
      (candidate.state === "submitting" || candidate.state === "blockedUnknown"),
  );
}

// The enqueue shape every mint shares (mintRetryFromRow and the
// reconcile's innocent re-queue): a place in the ref's order, a fresh
// storage key asserted absent from all three active stores, both stop
// epochs read in the caller's own transaction and stamped as this row's
// birth captures - immutable for its whole life - the composition's
// identity (target, thread, instance, composer fields, attachments)
// carried over from the predecessor, and `displayedRef` retained so a Stop
// on the still-displayed session can still cancel the row. `inheritWireId`
// names the wire-id rule: a blockedUnknown predecessor may already be
// delivered, so the fresh row re-submits under its id and the daemon's
// journal replays rather than double-applies; a canceled predecessor
// provably never left any tab, so the fresh row carries its OWN fresh id.
// The fresh row is born clean - no attempt evidence, no residual count, no
// fence stamp - exactly like any enqueue's.
export async function mintFreshRow(
  transaction: IDBTransaction,
  source: MutationOutboxRecord,
  fresh: {
    stopEpoch: number;
    displayedStopEpoch: number | undefined;
    bornCanceled: boolean;
    // Reconciliation's proven-absent mint. It can run in ANY tab, and the
    // fresh row must keep the SENDER's provenance or the sender's
    // recordSubmittedHere never claims it and its own Send/Queue routing
    // mis-routes behind the send. No person moved the message either, so
    // the row keeps the source's sequence, which the caller has freed, and
    // the creation time pending rows are ordered by. An explicit Retry
    // press is a user-chosen actor: it stamps the pressing tab and queues
    // at the ref's tail.
    automaticReopen?: boolean;
  },
  retiredIds: string[],
  deps: { createMutationId: () => string; now: () => number },
): Promise<MutationOutboxRecord> {
  let intentSequence = fresh.automaticReopen
    ? source.intentSequence
    : await allocateSequence(transaction, source.targetRef);
  let createdAt = fresh.automaticReopen ? source.createdAt : deps.now();
  // A Clear that may have gone out keeps its place: behind a message written
  // after it, it would erase that message. The superseded row takes the tail
  // instead, because a ref never holds one sequence twice.
  if (!fresh.automaticReopen && source.method === "thread/clear" && source.state === "blockedUnknown") {
    await requestResult(transaction.objectStore(OUTBOX_STORE).put({ ...source, state: "superseded", intentSequence }));
    intentSequence = source.intentSequence;
    createdAt = source.createdAt;
  }
  const clientMutationId = deps.createMutationId();
  await assertMutationIdAvailable(transaction, clientMutationId);
  // The payload id IS the uncertainty marker, decided by
  // wireIdentityUncertain (the one home, shared with the edit seam's
  // stamping): a delivery-uncertain source - blockedUnknown, or carrying
  // an id inherited from an uncertain predecessor - re-submits under its
  // effective wire id so the daemon's journal replays rather than
  // double-applies, and only a source whose effective wire id is its own
  // key, an ordinary canceled row that provably never left any tab, takes
  // a fresh id. Repeated mints never lose the original wire identity the
  // daemon's replay journal knows.
  const inheritedWireId = effectiveWireId(source);
  const inheritWireId = wireIdentityUncertain(source, inheritedWireId);
  const record: MutationOutboxRecord = {
    ...source,
    payload: {
      ...source.payload,
      clientMutationId: inheritWireId ? inheritedWireId : clientMutationId,
    },
    clientMutationId,
    originClientId: fresh.automaticReopen ? (source.originClientId ?? ownClientId()) : ownClientId(),
    intentSequence,
    createdAt,
    state: fresh.bornCanceled ? "canceled" : "submitting",
    attempted: false,
    stopEpochAtEnqueue: fresh.stopEpoch,
    ...(source.displayedRef === undefined
      ? {}
      : {
          displayedRef: source.displayedRef,
          displayedStopEpochAtEnqueue: fresh.displayedStopEpoch,
        }),
  };
  // Born clean, exactly like any enqueue's row: no attempt evidence, no
  // residual count (a count a refusal's rollback wrote is what puts a
  // rolled-back row back through the gate - a fresh row needs no such
  // trace, and the missing field keeps its markAttempted byte-identical),
  // no fence stamp.
  delete record.unresolvedAttempts;
  delete record.stopFenced;
  await requestResult(transaction.objectStore(OUTBOX_STORE).add(record));
  if (source.method === "turn/cancelQueued" && !inheritWireId) {
    // The message a cancel takes back stays tied to the row that asks for it.
    const recovery = transaction.objectStore(RECOVERY_STORE);
    const message = await requestResult<MutationRecoveryRecord | undefined>(
      recovery.get(takenBackMessageId(inheritedWireId)),
    );
    if (message) {
      const messageId = takenBackMessageId(clientMutationId);
      await requestResult(recovery.delete(message.clientMutationId));
      await requestResult(
        recovery.add({
          ...message,
          clientMutationId: messageId,
          payload: { ...message.payload, clientMutationId: messageId },
        }),
      );
    }
  }
  // Round-10 Medium: the generation bound lives at the mint - the one
  // place the accumulation is created. While the daemon's journal write
  // keeps failing, each reconcile cycle (and each explicit Retry) settles
  // one full generation superseded - payload and image bytes retained -
  // and this mint queues another full copy under the inherited wire id;
  // unbounded, a prolonged outage accumulated byte-identical superseded
  // copies until the origin quota exhausted and further mints failed.
  // Every generation of one wire shares the same wire id, so a late
  // receipt or refusal reconciles through ANY one retained evidence row:
  // retiring the redundant OLDER superseded siblings here, in the mint's
  // own write, bounds retention at one evidence-bearing superseded row per
  // wire (the predecessor the caller just settled is the newest) - never
  // zero, so the late-outcome contract keeps its evidence. The swept ids
  // publish through the post-commit retiredIds channel like every other
  // retirement transition: the explicit Retry wrapper clears its own
  // predecessor, but a chain with ANY automatic cycle leaks - a
  // superseded generation's in-memory delivery registration is otherwise
  // cleared only by the background pin refresh, and failed reads leave
  // it armed on work that can never dispatch again. The mint is the one
  // home both arms share, so every key it retires publishes here.
  retiredIds.push(
    ...(await retireWireSiblings(transaction, inheritedWireId, {
      excludeKeys: new Set([source.clientMutationId, record.clientMutationId]),
      sweepOptimistic: false,
      sweepRecovery: false,
      onlySuperseded: true,
    })),
  );
  return record;
}
