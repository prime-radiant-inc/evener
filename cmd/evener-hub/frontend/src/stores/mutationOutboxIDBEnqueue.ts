import { requestResult } from "./idbConnection";
import { ownClientId } from "./mutationClientIdentity";
import type {
  MutationIntent,
  MutationOptimisticRecord,
  MutationOutboxRecord,
  MutationRecord,
  MutationRecoveryRecord,
  MutationRetryCapture,
  MutationStopBarrier,
} from "./mutationOutbox";
import { effectiveWireId, messagesInQueue, takenBackMessageId } from "./mutationOutbox";
import {
  allocateSequence,
  assertMutationIdAvailable,
  bumpStopEpoch,
  ENQUEUE_STORES,
  MESSAGE_METHODS,
  type MutationOutboxIDBRuntime,
  OPTIMISTIC_STORE,
  OUTBOX_STORE,
  RECOVERY_STORE,
  type RetargetedMutations,
  SEQUENCE_STORE,
  stopEpochOf,
  type TargetSequence,
  type VersionedMutationRecoveryRecord,
} from "./mutationOutboxIDBSchema";
import { isUnansweredCancel, mayHaveTakenMessage } from "./mutationOutboxIDBShape";
import { cancelUnattemptedInTx, endEdit, mintFreshRow } from "./mutationOutboxIDBWireFamily";

export async function enqueueIntent(
  runtime: MutationOutboxIDBRuntime,
  intent: MutationIntent,
  barrier?: MutationStopBarrier,
  takenBack?: MutationIntent,
): Promise<MutationOutboxRecord> {
  if (!intent.targetRef.trim()) throw new Error("targetRef is required");
  return runtime.write(ENQUEUE_STORES, "enqueueIntent", async (transaction) => {
    // §4's stop barrier: a Stop whose cancel transaction committed while
    // this submission was in flight - after the click, before this write
    // issued - has left the ref's durable stop epoch past the click-time
    // capture. The row commits born-"canceled": announced for the canceled
    // pending stack, never dispatched, released only by an explicit Retry.
    const stopEpoch = await stopEpochOf(transaction, intent.targetRef);
    const canceledByBarrier = barrier !== undefined && stopEpoch > barrier.stopEpoch;
    const intentSequence = await allocateSequence(transaction, intent.targetRef);
    const clientMutationId = runtime.createMutationId();
    await assertMutationIdAvailable(transaction, clientMutationId);
    const record: MutationOutboxRecord = {
      ...intent,
      payload: { ...intent.payload, clientMutationId },
      version: 1,
      clientMutationId,
      originClientId: ownClientId(),
      intentSequence,
      createdAt: intent.createdAt ?? runtime.now(),
      state: canceledByBarrier ? "canceled" : "submitting",
      attempted: false,
      // The barrier's own read, stored: the refusal rollback's fence
      // compares the ref's epoch at rollback time against this capture.
      stopEpochAtEnqueue: stopEpoch,
    };
    await requestResult(transaction.objectStore(OUTBOX_STORE).add(record));
    if (takenBack) {
      const messageId = takenBackMessageId(clientMutationId);
      const message: VersionedMutationRecoveryRecord = {
        ...record,
        ...takenBack,
        payload: { ...takenBack.payload, clientMutationId: messageId },
        clientMutationId: messageId,
        createdAt: record.createdAt,
        state: "submitting",
        recoveryKind: "editing",
        compositionRevision: 0,
      };
      await requestResult(transaction.objectStore(RECOVERY_STORE).add(message));
    }
    return record;
  });
}

// Stop's durable write: the ref's cancelable rows turn "canceled" in the
// same readwrite transaction that enqueues the turn/interrupt record, so
// the user's click is the cancel moment and both land or neither does.
// The cancellations are written before the interrupt is added so the scan
// cannot cancel the interrupt itself, and an aborted commit rolls both back.
export async function enqueueInterruptAndCancel(
  runtime: MutationOutboxIDBRuntime,
  intent: MutationIntent,
): Promise<MutationOutboxRecord> {
  if (!intent.targetRef.trim()) throw new Error("targetRef is required");
  // Round-12: the Stop's cancel retires its canceled rows from live
  // delivery, so their ids reach the runtime's delivery registrations
  // through the same post-commit channel - a Stop-canceled row must not
  // keep the fallback guard armed on work that will never dispatch.
  const retiredIds: string[] = [];
  const interrupted = await runtime.write(ENQUEUE_STORES, "enqueueInterruptAndCancel", async (transaction) => {
    const outbox = transaction.objectStore(OUTBOX_STORE);
    retiredIds.push(...(await cancelUnattemptedInTx(transaction, intent.targetRef)));
    await bumpStopEpoch(transaction, intent.targetRef);
    const intentSequence = await allocateSequence(transaction, intent.targetRef);
    const clientMutationId = runtime.createMutationId();
    await assertMutationIdAvailable(transaction, clientMutationId);
    // The Stop's own interrupt passes no barrier - it IS the click the
    // epoch records - so its capture is the epoch its Stop just bumped: a
    // refusal of the interrupt itself redelivers like any transient
    // refusal instead of fence-canceling the Stop's own row.
    const stopEpoch = await stopEpochOf(transaction, intent.targetRef);
    const record: MutationOutboxRecord = {
      ...intent,
      payload: { ...intent.payload, clientMutationId },
      version: 1,
      clientMutationId,
      originClientId: ownClientId(),
      intentSequence,
      createdAt: runtime.now(),
      state: "submitting",
      attempted: false,
      stopEpochAtEnqueue: stopEpoch,
    };
    await requestResult(outbox.add(record));
    return record;
  });
  if (retiredIds.length > 0) runtime.emitRetiredIds(retiredIds);
  return interrupted;
}

// forceStop/shutdown carry no interrupt record, but their cancellation
// write obeys the same rule: rows canceled first, stop action second, so a
// storage failure aborts the stop instead of orphaning it. Returns the ids
// that moved to "canceled".
export async function cancelUnattempted(runtime: MutationOutboxIDBRuntime, targetRef: string): Promise<string[]> {
  return runtime.write([OUTBOX_STORE, SEQUENCE_STORE], "cancelUnattempted", async (transaction) => {
    const canceled = await cancelUnattemptedInTx(transaction, targetRef);
    await bumpStopEpoch(transaction, targetRef);
    return canceled;
  });
}

// A canceled row's only exits are an explicit Retry and the thread going
// away; this is the going-away half, called when a clear lands or the hub's
// deletion fence proves the ref is gone. Returns the deleted ids.
export async function discardCanceled(runtime: MutationOutboxIDBRuntime, targetRef: string): Promise<string[]> {
  return runtime.write([OUTBOX_STORE, RECOVERY_STORE], "discardCanceled", async (transaction) => {
    const store = transaction.objectStore(OUTBOX_STORE);
    const records = await requestResult<MutationOutboxRecord[]>(store.getAll());
    const discarded: string[] = [];
    for (const record of records) {
      if (record.targetRef !== targetRef || record.state !== "canceled") continue;
      await requestResult(store.delete(record.clientMutationId));
      await endEdit(transaction, record, mayHaveTakenMessage(record));
      discarded.push(record.clientMutationId);
    }
    return discarded;
  });
}

// §6's cross-tab removal: clear in one tab, observe in another. A published
// replacement instance proves the superseded instance is gone, so its
// canceled rows leave in whichever tab observes the transition, and with them
// the queue cancels that only its daemon could answer. Rows of any
// other instance - including the current one, whose explicit Retry is still
// the user's to make - are never touched.
export async function discardCanceledOfInstance(
  runtime: MutationOutboxIDBRuntime,
  targetRef: string,
  supersededInstanceId: string,
): Promise<string[]> {
  return runtime.write([OUTBOX_STORE, RECOVERY_STORE], "discardCanceled", async (transaction) => {
    const store = transaction.objectStore(OUTBOX_STORE);
    const records = await requestResult<MutationOutboxRecord[]>(store.getAll());
    const discarded: string[] = [];
    for (const record of records) {
      const unanswered = isUnansweredCancel(record);
      if (record.targetRef !== targetRef || (record.state !== "canceled" && !unanswered)) continue;
      // The fused identity the fence uses (instanceId ?? threadId), never
      // threadId alone: a replacement can rotate the instance while
      // retaining the thread id, and the rows such a replacement obsoletes
      // carry the enqueue-time instance this must compare. Rows written
      // before the field existed fall back to their threadId — exactly
      // what a model with no instanceId presents.
      if ((record.instanceId ?? record.threadId) !== supersededInstanceId) continue;
      await requestResult(store.delete(record.clientMutationId));
      await endEdit(transaction, record, unanswered);
      discarded.push(record.clientMutationId);
    }
    return discarded;
  });
}

// The one re-queue of a parked row: an explicit user Retry, as a MINT. The
// old row is never reopened, refreshed, or re-validated - it settles
// terminal, and the work moves to a FRESH row through the enqueue shape,
// fenced at birth in this same transaction. The capture is the click's own
// snapshot (getOutboxWithStopEpoch, the Retry twin of enqueueIntent's
// barrier read), and it is the mint's one check:
//  - Identity: the row must still be parked in the state the capture read
//    (canceled or blockedUnknown) with the same durable destination and
//    fused instance (instanceId ?? threadId). A peer retarget inside the
//    capture-to-mint window changes the row's world out from under the
//    press, and the mint refuses - the park record's survivor, dead by
//    construction here: no stored past travels with the mint, so no
//    release transaction can compare a captured epoch against a
//    possibly-retargeted row.
//  - Birth fence: a Stop whose cancel transaction committed between the
//    capture and this mint bumped an epoch past its capture half. The mint
//    never absorbs it: the fresh row commits born-"canceled" for it -
//    announced in the pending stack, never dispatched - the same
//    commit-order comparison the enqueue barrier carries. A capture taken
//    after the newest Stop compares equal and mints born-submitting: that
//    Retry is §4's deliberate post-Stop send.
// The terminal settlement differs by predecessor: a canceled row is
// REMOVED (§6's removal on explicit Retry - it provably never left any
// tab, holds no evidence a receipt could settle, and its row must leave
// the pending stack so a second press cannot mint the same send twice);
// a blockedUnknown row keeps its id and attempt evidence as "superseded"
// - never dispatched again (nextDispatchable returns only submitting
// rows), still settleable by the receipt or in-band refusal of the real
// in-flight attempt exactly as before. The mint creates sibling work; it
// never claims to replace the predecessor's outcome. The wire id follows
// the predecessor: a canceled row provably never left any tab, so the
// fresh row carries its own fresh id; a blockedUnknown row may already be
// delivered, so the fresh row inherits the predecessor's id inside its
// payload - the daemon journals client mutations by id and renders the
// re-submission from that record with disposition "replayed", never
// double-applying the send.
export async function mintRetryFromRow(
  runtime: MutationOutboxIDBRuntime,
  clientMutationId: string,
  capture: MutationRetryCapture,
): Promise<MutationOutboxRecord | undefined> {
  // Round-12: every key the mint retires - the predecessor the caller
  // settles or removes, and the bound's swept redundant siblings -
  // publishes through the post-commit retiredIds channel, so the runtime's
  // delivery registrations resolve synchronously instead of waiting for a
  // background pin refresh that failing storage can starve forever.
  const retiredIds: string[] = [];
  const minted = await runtime.write(ENQUEUE_STORES, "mintRetry", async (transaction) => {
    const store = transaction.objectStore(OUTBOX_STORE);
    const record = await requestResult<MutationOutboxRecord | undefined>(store.get(clientMutationId));
    if (record === undefined) return undefined;
    if (record.state !== "canceled" && record.state !== "blockedUnknown") return undefined;
    // The one identity check: the durable world the capture vouched for is
    // the only one this press may re-queue under.
    const captured = capture.record;
    if (record.targetRef !== captured?.targetRef) return undefined;
    if ((record.instanceId ?? record.threadId) !== (captured.instanceId ?? captured.threadId)) return undefined;
    // The terminal settlement of the predecessor.
    if (record.state === "blockedUnknown") {
      await requestResult(store.put({ ...record, state: "superseded" }));
    } else {
      await requestResult(store.delete(clientMutationId));
    }
    retiredIds.push(clientMutationId);
    // The birth fence: both epochs read in this same transaction, compared
    // against the capture the way enqueueIntent compares its barrier.
    const stopEpoch = await stopEpochOf(transaction, record.targetRef);
    const displayedStopEpoch =
      record.displayedRef === undefined ? undefined : await stopEpochOf(transaction, record.displayedRef);
    const bornCanceled =
      stopEpoch > capture.stopEpoch ||
      (displayedStopEpoch !== undefined && displayedStopEpoch > capture.displayedStopEpoch);
    return mintFreshRow(
      transaction,
      record,
      {
        stopEpoch,
        displayedStopEpoch,
        bornCanceled,
      },
      retiredIds,
      { createMutationId: () => runtime.createMutationId(), now: () => runtime.now() },
    );
  });
  if (retiredIds.length > 0) runtime.emitRetiredIds(retiredIds);
  return minted;
}

// R09: a store-driven resume can return a different identity, and the rows
// parked under the superseded ref can never dispatch again (nothing names that
// ref), so they follow the pane to the resumed ref. targetRef and payload.ref
// are rewritten, the identity fields (threadId, instanceId, and the payload's
// expectedInstanceId) are rewritten to the resumed identity so the daemon's
// instance fence accepts the row, and a fresh sequence is allocated under the
// new ref (keeping the relative order). The clientMutationId is PRESERVED: the
// resumed hydration's reconciliation and every settle lookup key on it. The
// matching optimistic copies and the recovery rows (a rejected turn awaiting
// Retry) move too, so the new ref's pending stack and recovery list show them
// and Retry's fused-identity check (retryBlockedMutation) matches the resumed
// model. Canceled rows stay behind - a Stop canceled them, and only an
// explicit Retry on the identity that owns them revives one. Callers
// re-target only while the old ref's dispatch is held closed by the recovery
// obligation, so no row here is mid-dispatch.
export async function retargetOutbox(
  runtime: MutationOutboxIDBRuntime,
  fromRef: string,
  toRef: string,
  identity: { threadId?: string; instanceId?: string },
): Promise<RetargetedMutations> {
  if (fromRef === toRef) return { outbox: [], optimistic: [], recovery: [] };
  return runtime.write(
    [OUTBOX_STORE, OPTIMISTIC_STORE, RECOVERY_STORE, SEQUENCE_STORE],
    "retargetOutbox",
    async (transaction) => {
      const outboxStore = transaction.objectStore(OUTBOX_STORE);
      const optimisticStore = transaction.objectStore(OPTIMISTIC_STORE);
      const recoveryStore = transaction.objectStore(RECOVERY_STORE);
      const sequenceStore = transaction.objectStore(SEQUENCE_STORE);
      // One read of the new ref's sequence row, then consecutive numbering for
      // the whole batch, then one put - the lists are sorted, so order is kept.
      const sequence = await requestResult<TargetSequence | undefined>(sequenceStore.get(toRef));
      let lastSequence = sequence?.lastSequence ?? 0;
      // The refusal fence compares against the destination ref's own
      // counter, so a moved row's capture rebases to that counter here -
      // the source ref's historical epoch must not travel with the row.
      const toStopEpoch = await stopEpochOf(transaction, toRef);
      // The identity token the daemon's instance fence compares: the same
      // fused reading a fresh send takes (instanceId ?? threadId).
      const instanceToken = identity.instanceId ?? identity.threadId;
      // The single rewrite every loop shares: a fresh sequence, the new target
      // ref, payload.ref, and the resumed identity's threadId/instanceId and
      // expectedInstanceId. The clientMutationId is deliberately untouched.
      const move = async (store: IDBObjectStore, record: MutationRecord): Promise<MutationRecord> => {
        lastSequence += 1;
        const retargeted: MutationRecord = {
          ...record,
          targetRef: toRef,
          threadId: identity.threadId,
          instanceId: identity.instanceId,
          payload: {
            ...record.payload,
            ref: toRef,
            ...("expectedInstanceId" in record.payload ? { expectedInstanceId: instanceToken } : {}),
          },
          intentSequence: lastSequence,
          ...("stopEpochAtEnqueue" in record ? { stopEpochAtEnqueue: toStopEpoch } : {}),
        };
        await requestResult(store.put(retargeted));
        return retargeted;
      };
      const bySequence = <T extends { intentSequence: number }>(records: T[]) =>
        records.sort((left, right) => left.intentSequence - right.intentSequence);
      const outboxHere = (await requestResult<MutationOutboxRecord[]>(outboxStore.getAll())).filter(
        (record) => record.targetRef === fromRef,
      );
      const eligibleOutbox = bySequence(outboxHere.filter((record) => record.state !== "canceled"));
      // The accepted-but-unreflected copies follow whether or not their outbox
      // row is still present: the resumed ref's reconciliation settles them by
      // clientMutationId, and the new ref's pending stack renders them.
      const eligibleOptimistic = bySequence(
        (await requestResult<MutationOptimisticRecord[]>(optimisticStore.getAll())).filter(
          (record) => record.targetRef === fromRef,
        ),
      );
      // A recovery row is a rejected turn awaiting Retry; Retry's own
      // fused-identity check compares the row's instanceId ?? threadId against
      // the press model's, so under the superseded ref it can never be retried
      // and the identity rewrite below is what makes it reachable under the
      // resumed one. A message whose queue cancel stays behind stays with it.
      const inQueue = messagesInQueue(
        outboxHere.filter((record) => record.state === "canceled"),
        [],
      );
      const eligibleRecovery = bySequence(
        (await requestResult<MutationRecoveryRecord[]>(recoveryStore.getAll())).filter(
          (record) => record.targetRef === fromRef && !inQueue.has(record.clientMutationId),
        ),
      );
      const outbox: MutationOutboxRecord[] = [];
      const optimistic: MutationOptimisticRecord[] = [];
      const recovery: MutationRecoveryRecord[] = [];
      for (const record of eligibleOutbox) outbox.push((await move(outboxStore, record)) as MutationOutboxRecord);
      for (const record of eligibleOptimistic)
        optimistic.push((await move(optimisticStore, record)) as MutationOptimisticRecord);
      for (const record of eligibleRecovery)
        recovery.push((await move(recoveryStore, record)) as MutationRecoveryRecord);
      if (lastSequence !== (sequence?.lastSequence ?? 0)) {
        await requestResult(sequenceStore.put({ ...sequence, targetRef: toRef, lastSequence }));
      }
      return { outbox, optimistic, recovery };
    },
  );
}

// Gives the messages written after a Clear the conversation that replaced the
// one it cleared: they were stamped with the old one, which refuses them. Only
// a message that provably never went out moves. One written before the Clear,
// or resent under the id of an attempt that may have landed, stays with the
// old conversation.
export async function moveMessagesBehindClear(
  runtime: MutationOutboxIDBRuntime,
  clearWireId: string,
  replacement: { threadId?: string; instanceId?: string },
): Promise<void> {
  await runtime.write(OUTBOX_STORE, "moveMessagesBehindClear", async (transaction) => {
    const store = transaction.objectStore(OUTBOX_STORE);
    const records = await requestResult<MutationOutboxRecord[]>(store.getAll());
    const clear = records.find(
      (record) =>
        record.method === "thread/clear" && record.state !== "superseded" && effectiveWireId(record) === clearWireId,
    );
    if (!clear) return;
    const cleared = clear.instanceId ?? clear.threadId;
    // A saved view names no instance, so there the thread id alone has to
    // show that the conversation was replaced.
    if (
      replacement.threadId === clear.threadId &&
      (replacement.instanceId === undefined || replacement.instanceId === cleared)
    )
      return;
    for (const record of records) {
      if (
        record.targetRef !== clear.targetRef ||
        record.intentSequence <= clear.intentSequence ||
        record.createdAt < clear.createdAt ||
        record.attempted !== false ||
        (record.instanceId ?? record.threadId) !== cleared ||
        effectiveWireId(record) !== record.clientMutationId ||
        !MESSAGE_METHODS.has(record.method)
      )
        continue;
      await requestResult(
        store.put({
          ...record,
          ...replacement,
          payload: { ...record.payload, expectedInstanceId: replacement.instanceId ?? replacement.threadId },
        }),
      );
    }
  });
}
