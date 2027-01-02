import { requestResult } from "./idbConnection";
import type {
  MutationOptimisticRecord,
  MutationOutboxRecord,
  MutationRecord,
  MutationRecoveryRecord,
} from "./mutationOutbox";
import {
  acceptedRecord,
  carriesOptimisticInput,
  effectiveWireId,
  retainsAcceptedCopy,
  settlementRetiresRecovery,
} from "./mutationOutbox";
import {
  type MutationOutboxIDBRuntime,
  OPTIMISTIC_STORE,
  OUTBOX_STORE,
  RECOVERY_STORE,
} from "./mutationOutboxIDBSchema";
import { retainedDisplaySource } from "./mutationOutboxIDBShape";
import {
  discardSupersededNoteRecovery,
  resolveWireFamily,
  retireOlderBlockedNoteRows,
  retireWireFamily,
} from "./mutationOutboxIDBWireFamily";

// A settlement's recovery-sibling tail: the settle's own write never reads
// the recovery store (a submission's settlement must not wait on recovery
// projection reads), so the unedited same-wire recovery copies - sendable
// delivered work once the wire settles - retire here, initiated with the
// settle and fire-and-forget like the supersede discard. An independently
// edited composition survives it (settlementRetiresRecovery), and the
// retired keys reach the host's bookkeeping through the same listener.
function sweepSettledWireRecoverySiblings(runtime: MutationOutboxIDBRuntime, wireId: string, exclude: string[]): void {
  void runtime
    .write([RECOVERY_STORE], undefined, async (transaction) => {
      const family = await resolveWireFamily(transaction, wireId, { readRecovery: true });
      const retiredIds = await retireWireFamily(transaction, family, {
        excludeKeys: new Set(exclude),
        sweepOptimistic: false,
        sweepRecovery: true,
      });
      if (retiredIds.length > 0) runtime.emitRetiredIds(retiredIds);
      return retiredIds;
    })
    .catch(() => {
      // The supersede-discard rule: a failed cleanup leaves the copies for a
      // later settlement or sweep to retire.
    });
}

// The same supersede, for the ref's earlier stop-canceled note rows: a
// canceled row provably never left the client, and the note editor's only
// "retry" is the user's next save (its retry branch is gated on
// blockedUnknown), so without this discard the canceled row - still holding
// its note text - would pin listTargetRefs until the thread is cleared or
// deleted. Only canceled rows leave: a newer save supersedes nothing that is
// delivery-uncertain.
// The supersede discard runs in its own write AFTER the settlement
// commits, never inside it: the settle's commit boundary is the moment the
// world (and the note editor's parked-save replay) observes the settle, and
// carrying this scan inside the transaction delayed that boundary past what
// the replay's staging tolerates (NotesPanel's B-save-behind-A tests).
// Supersede cleanup is best-effort: a failed write leaves the canceled rows
// for the next settle, clear, or delete - the discardCanceledMutations rule.
function discardSupersededCanceledNotesAfterSettle(
  runtime: MutationOutboxIDBRuntime,
  source: MutationRecord | undefined,
): void {
  if (source?.method !== "notes/human/set") return;
  void runtime
    .write(OUTBOX_STORE, "discardCanceled", async (transaction) => {
      const store = transaction.objectStore(OUTBOX_STORE);
      const records = await requestResult<MutationOutboxRecord[]>(store.getAll());
      for (const record of records) {
        if (
          record.method === "notes/human/set" &&
          record.targetRef === source.targetRef &&
          record.state === "canceled" &&
          record.intentSequence < source.intentSequence
        ) {
          await requestResult(store.delete(record.clientMutationId));
        }
      }
    })
    .then(() => {
      // The cleanup completed, zero deletions included: the owning
      // runtime's projections and pins last saw this ref before the
      // removal, and this fire-and-forget write is the only thing that can
      // tell them.
      runtime.notifyQuietly(() => runtime.emitSupersededDiscard(source.targetRef));
    })
    .catch(() => {
      // Left for the next settle, clear, or delete.
    });
}

// The settlement's full outcome: what settled and every sibling row the
// wire sweep retired, so the runtime can resolve in-memory bookkeeping
// synchronously (the boolean settleReceipt is what the shared dispatcher
// interface exposes; retiredIds is this host's own bookkeeping channel).
export async function settleReceiptResult(
  runtime: MutationOutboxIDBRuntime,
  clientMutationId: string,
  projectionState: string,
  queueEntryIds?: readonly string[],
): Promise<{ settled: boolean; retiredIds: string[] }> {
  let settledSource: MutationRecord | undefined;
  let settledWireId: string | undefined;
  const settled = await runtime.write<{ settled: boolean; retiredIds: string[] }>(
    [OUTBOX_STORE, OPTIMISTIC_STORE, RECOVERY_STORE],
    "settleReceipt",
    async (transaction) => {
      const outbox = transaction.objectStore(OUTBOX_STORE);
      const optimistic = transaction.objectStore(OPTIMISTIC_STORE);
      const recovery = transaction.objectStore(RECOVERY_STORE);
      const [outboxRecord, optimisticRecord, recoveryRecord] = await Promise.all([
        requestResult<MutationOutboxRecord | undefined>(outbox.get(clientMutationId)),
        requestResult<MutationOptimisticRecord | undefined>(optimistic.get(clientMutationId)),
        requestResult<MutationRecoveryRecord | undefined>(recovery.get(clientMutationId)),
      ]);
      const named = outboxRecord ?? recoveryRecord ?? optimisticRecord;
      // The wire id the settlement travels under: the daemon journals the
      // composition by it, so a receipt proves EVERY record sharing it -
      // the superseded predecessor behind a settled replacement, or the
      // replacement carrying a predecessor's id when the feed names the
      // predecessor's own record. Resolve the pair by effective wire
      // identity, or one side lingers retained and pinning its ref after
      // delivery.
      const wireId = named ? effectiveWireId(named) : clientMutationId;
      // The main settle write reads only the outbox and optimistic stores:
      // a submission's settlement must never WAIT on recovery projection
      // reads (the composer's committed-send contract, the same shape the
      // resend's consume sweep pins). The wire's unedited recovery siblings
      // retire in the sweep the settle initiates on its way out, below.
      const family = await resolveWireFamily(transaction, wireId, {
        readOptimistic: true,
        readRecovery: false,
      });
      settledWireId = wireId;
      const siblings = [...family.outbox, ...family.optimistic].filter(
        (record) => record.clientMutationId !== clientMutationId,
      );
      // Round-6 M:776: a wire whose every outbox and optimistic carrier is
      // gone but whose unedited recovery copy still lives has a subject to
      // settle - the late authoritative event proves the WIRE delivered,
      // and the sendable tray row claiming already-delivered work must
      // retire. This recovery read happens only when nothing else named
      // the wire, so the ordinary settlement never waits on it. An edited
      // composition is its own work and survives (settlementRetiresRecovery).
      let wireCarriers: MutationRecoveryRecord[] = [];
      if (!named && siblings.length === 0) {
        const recoveryFamily = await resolveWireFamily(transaction, wireId, { readRecovery: true });
        wireCarriers = recoveryFamily.recovery.filter(
          (record) => record.clientMutationId !== clientMutationId && settlementRetiresRecovery(record),
        );
        if (wireCarriers.length === 0) return { settled: false, retiredIds: [] };
      }
      // The named record settles with today's semantics; when the receipt
      // names a wire id whose own record is already gone, the replacement
      // carrying that wire id is the subject. Every other sibling only
      // retires - the composition settled once, and one accepted copy is
      // enough.
      const subject = (named ?? siblings[0] ?? wireCarriers[0]) as MutationRecord;
      settledSource = subject;
      await discardSupersededNoteRecovery(transaction, subject);
      const supersededNoteIds = await retireOlderBlockedNoteRows(transaction, subject);
      const retained = retainsAcceptedCopy(subject, projectionState);
      // The receipt's accepted copy must describe the composition the wire
      // actually carried. An edited recovery's current payload is unsent
      // work, so retain its frozen original input instead.
      const retainedSource = retained ? retainedDisplaySource(subject) : undefined;
      if (retainedSource) {
        // The accepted whitelist lives in the package's acceptedRecord so
        // this adapter and native's build the same row.
        await requestResult(
          optimistic.put(
            acceptedRecord(
              queueEntryIds && queueEntryIds.length > 0 ? { ...retainedSource, queueEntryIds } : retainedSource,
            ),
          ),
        );
      } else if (optimisticRecord) {
        // The delete stays CONDITIONAL on the named optimistic record: a
        // repeated pending receipt must leave the retained accepted copy
        // in place (the round-1 M3 corner - an unconditional delete of
        // whatever the wire pair holds would erase accepted input's only
        // durable pending representation).
        await requestResult(optimistic.delete(clientMutationId));
      }
      if (named) {
        if (outboxRecord) await requestResult(outbox.delete(clientMutationId));
        if (recoveryRecord && settlementRetiresRecovery(recoveryRecord))
          await requestResult(recovery.delete(clientMutationId));
      } else if (wireCarriers.length > 0) {
        // The wire lives only as unedited recovery copies: the carrier is
        // the subject and retires with the settlement.
        await requestResult(recovery.delete(subject.clientMutationId));
      } else {
        // A receipt for a record already gone settles the replacement
        // that carries its wire id.
        await requestResult(outbox.delete(subject.clientMutationId));
        if (!retained) await requestResult(optimistic.delete(subject.clientMutationId));
      }
      // The one sibling sweep: the wire family's outbox and optimistic rows
      // here; an unedited recovery copy of the wire retires with the
      // settlement too (it is sendable delivered work otherwise) in the
      // sweep initiated below, while an independently edited composition
      // survives every sweep.
      const retiredIds = await retireWireFamily(transaction, family, {
        excludeKeys: new Set([clientMutationId, subject.clientMutationId]),
        sweepOptimistic: true,
        sweepRecovery: false,
      });
      // Round-6 M:817: a fallback subject (the replacement the event
      // settled by wire identity, or a carrier above) was deleted from
      // storage by this settlement, so its key reaches the retired ids the
      // runtime clears in-memory registrations from - exactly like the
      // sweep's own rows. The named record's id the runtime clears itself.
      if (named === undefined) retiredIds.push(subject.clientMutationId);
      retiredIds.push(...supersededNoteIds);
      return { settled: true, retiredIds };
    },
  );
  if (!settled.settled) return settled;
  // The settlement's own write never waits on recovery projection reads;
  // this sweep - initiated here, fire-and-forget like the supersede
  // discard - retires the wire's unedited recovery siblings through the
  // same one-home rules. A later read of the recovery store queues behind
  // it (same-connection transaction ordering), so observers see the
  // retired state, never the stale sendable one.
  if (settledWireId !== undefined) {
    sweepSettledWireRecoverySiblings(runtime, settledWireId, [
      clientMutationId,
      settledSource?.clientMutationId ?? clientMutationId,
    ]);
  }
  discardSupersededCanceledNotesAfterSettle(runtime, settledSource);
  const settledRef = settledSource?.targetRef;
  if (settledRef !== undefined) runtime.notifyQuietly(() => runtime.emitSettled(settledRef));
  if (settled.retiredIds.length > 0) runtime.emitRetiredIds(settled.retiredIds);
  return settled;
}

export async function settleAppliedResult(
  runtime: MutationOutboxIDBRuntime,
  clientMutationId: string,
  options?: { retainDisplayCopy?: boolean; queueEntryIds?: readonly string[] },
): Promise<{ settled: boolean; retiredIds: string[]; record?: MutationRecord }> {
  let settledSource: MutationRecord | undefined;
  let settledWireId: string | undefined;
  const settled = await runtime.write<{ settled: boolean; retiredIds: string[] }>(
    [OUTBOX_STORE, OPTIMISTIC_STORE, RECOVERY_STORE],
    undefined,
    async (transaction) => {
      const outbox = transaction.objectStore(OUTBOX_STORE);
      const optimistic = transaction.objectStore(OPTIMISTIC_STORE);
      const recovery = transaction.objectStore(RECOVERY_STORE);
      const [outboxRecord, optimisticRecord, recoveryRecord] = await Promise.all([
        requestResult<MutationOutboxRecord | undefined>(outbox.get(clientMutationId)),
        requestResult<MutationOptimisticRecord | undefined>(optimistic.get(clientMutationId)),
        requestResult<MutationRecoveryRecord | undefined>(recovery.get(clientMutationId)),
      ]);
      const named = outboxRecord ?? optimisticRecord ?? recoveryRecord;
      // The same wire-identity resolution as settleReceipt: an applied
      // settlement proves the whole wire pair, and retiring the other side
      // is what keeps a superseded predecessor from lingering retained
      // and pinned after its replacement is applied.
      const wireId = named ? effectiveWireId(named) : clientMutationId;
      // The main settle write reads only the outbox and optimistic stores:
      // a submission's settlement must never WAIT on recovery projection
      // reads (the composer's committed-send contract, the same shape the
      // resend's consume sweep pins). The wire's unedited recovery siblings
      // retire in the sweep the settle initiates on its way out, below.
      const family = await resolveWireFamily(transaction, wireId, {
        readOptimistic: true,
        readRecovery: false,
      });
      settledWireId = wireId;
      const siblings = [...family.outbox, ...family.optimistic].filter(
        (record) => record.clientMutationId !== clientMutationId,
      );
      // Round-6 M:776: a wire whose every outbox and optimistic carrier is
      // gone but whose unedited recovery copy still lives has a subject to
      // settle - the late authoritative event proves the WIRE delivered,
      // and the sendable tray row claiming already-delivered work must
      // retire. This recovery read happens only when nothing else named
      // the wire, so the ordinary settlement never waits on it. An edited
      // composition is its own work and survives (settlementRetiresRecovery).
      let wireCarriers: MutationRecoveryRecord[] = [];
      if (!named && siblings.length === 0) {
        const recoveryFamily = await resolveWireFamily(transaction, wireId, { readRecovery: true });
        wireCarriers = recoveryFamily.recovery.filter(
          (record) => record.clientMutationId !== clientMutationId && settlementRetiresRecovery(record),
        );
        if (wireCarriers.length === 0) return { settled: false, retiredIds: [], record: undefined };
      }
      const subject = (named ?? siblings[0] ?? wireCarriers[0]) as MutationRecord;
      await discardSupersededNoteRecovery(transaction, subject);
      const supersededNoteIds = await retireOlderBlockedNoteRows(transaction, subject);
      const displaySource = options?.retainDisplayCopy === true ? retainedDisplaySource(subject) : undefined;
      const retainedSource = displaySource && carriesOptimisticInput(displaySource) ? displaySource : undefined;
      const settleOptimisticCopy = async (key: string, deleteWhenMissing: boolean): Promise<void> => {
        if (retainedSource) {
          await requestResult(
            optimistic.put(
              acceptedRecord(
                options?.queueEntryIds && options.queueEntryIds.length > 0
                  ? { ...retainedSource, queueEntryIds: options.queueEntryIds }
                  : retainedSource,
              ),
            ),
          );
        } else if (deleteWhenMissing) {
          await requestResult(optimistic.delete(key));
        }
      };
      if (named) {
        if (outboxRecord) await requestResult(outbox.delete(clientMutationId));
        await settleOptimisticCopy(clientMutationId, optimisticRecord !== undefined);
        if (recoveryRecord && settlementRetiresRecovery(recoveryRecord))
          await requestResult(recovery.delete(clientMutationId));
      } else if (wireCarriers.length > 0) {
        // The wire lives only as unedited recovery copies: the carrier is
        // the subject. When the caller needs the display copy, convert it to
        // the optimistic store before retiring the recovery row.
        await settleOptimisticCopy(subject.clientMutationId, false);
        await requestResult(recovery.delete(subject.clientMutationId));
      } else {
        await requestResult(outbox.delete(subject.clientMutationId));
        await settleOptimisticCopy(subject.clientMutationId, true);
      }
      // The same one sibling sweep as settleReceipt.
      const retiredIds = await retireWireFamily(transaction, family, {
        excludeKeys: new Set([clientMutationId, subject.clientMutationId]),
        sweepOptimistic: true,
        sweepRecovery: false,
      });
      // The same M:817 rule as settleReceipt: a fallback subject's key
      // reaches the retired ids.
      if (named === undefined) retiredIds.push(subject.clientMutationId);
      retiredIds.push(...supersededNoteIds);
      settledSource = subject;
      return { settled: true, retiredIds, record: subject };
    },
  );
  if (!settled.settled) return settled;
  // The settlement's own write never waits on recovery projection reads;
  // this sweep - initiated here, fire-and-forget like the supersede
  // discard - retires the wire's unedited recovery siblings through the
  // same one-home rules. A later read of the recovery store queues behind
  // it (same-connection transaction ordering), so observers see the
  // retired state, never the stale sendable one.
  if (settledWireId !== undefined) {
    sweepSettledWireRecoverySiblings(runtime, settledWireId, [
      clientMutationId,
      settledSource?.clientMutationId ?? clientMutationId,
    ]);
  }
  discardSupersededCanceledNotesAfterSettle(runtime, settledSource);
  const settledRef = settledSource?.targetRef;
  if (settledRef !== undefined) runtime.notifyQuietly(() => runtime.emitSettled(settledRef));
  if (settled.retiredIds.length > 0) runtime.emitRetiredIds(settled.retiredIds);
  return settled;
}
