import {
  canEditQueuedMessage,
  canRemoveQueuedMessage,
  matchesQueuedMessageSnapshot,
} from "@evener/appwire-client/state/mutation";
import { requestResult } from "./idbConnection";
import type {
  MutationOutboxRecord,
  MutationRecoveryKind,
  MutationRecoveryRecord,
  MutationStopBarrier,
} from "./mutationOutbox";
import { effectiveWireId } from "./mutationOutbox";
import {
  type MutationOutboxIDBRuntime,
  OUTBOX_STORE,
  RECOVERY_STORE,
  SEQUENCE_STORE,
  stopEpochOf,
  type VersionedMutationRecoveryRecord,
} from "./mutationOutboxIDBSchema";
import { mayHaveTakenMessage, wireIdentityUncertain } from "./mutationOutboxIDBShape";
import { endEdit, resolveWireFamily, retireWireSiblings } from "./mutationOutboxIDBWireFamily";

export async function transferToRecovery(
  runtime: MutationOutboxIDBRuntime,
  clientMutationId: string,
  recoveryKind: MutationRecoveryKind,
  recoveryReason?: string,
  options?: { wireDeliveryUncertain?: boolean },
): Promise<MutationRecoveryRecord | undefined> {
  return runtime.write([OUTBOX_STORE, RECOVERY_STORE], "transferToRecovery", async (transaction) => {
    const outbox = transaction.objectStore(OUTBOX_STORE);
    const record = await requestResult<MutationOutboxRecord | undefined>(outbox.get(clientMutationId));
    if (!record) {
      // Another tab, which knows nothing of the message, moved the cancel.
      const moved =
        recoveryKind === "rejected" && !options?.wireDeliveryUncertain
          ? await requestResult<MutationRecoveryRecord | undefined>(
              transaction.objectStore(RECOVERY_STORE).get(clientMutationId),
            )
          : undefined;
      if (moved) await endEdit(transaction, moved, false);
      return undefined;
    }
    if (record.method === "turn/cancelQueued" && recoveryKind === "rejected") {
      // Only a daemon can say whether an attempt with no answer took the
      // message out. Until one does the cancel stays open, and the queue
      // passes it: where no daemon runs, a later message is what starts one.
      if (options?.wireDeliveryUncertain && mayHaveTakenMessage(record)) {
        if (record.state !== "superseded")
          await requestResult(outbox.put({ ...record, state: "blockedUnknown", stopFenced: true }));
        return undefined;
      }
      await endEdit(transaction, record, false);
    } else await endEdit(transaction, record, true);
    // Note saves own their recovery state and can re-transfer the same row;
    // only a composer composition may not be replaced once edited.
    if (record.method !== "notes/human/set") {
      const existingRecovery = await requestResult<VersionedMutationRecoveryRecord | undefined>(
        transaction.objectStore(RECOVERY_STORE).get(clientMutationId),
      );
      if (existingRecovery && (existingRecovery.compositionRevision ?? 0) > 0) return undefined;
      // The wire coalesce: terminal refusals can arrive for BOTH halves of
      // a superseded wire pair - the original key and its minted
      // replacement carrying the inherited wire id - and transfers keyed
      // on the storage key alone would leave two independent sendable
      // copies of the SAME wire mutation, whose separate resends assign
      // independent wire ids and can submit the composition twice. When
      // the transfer's effective wire id already has a live recovery copy,
      // the refused row still leaves the outbox but no second copy is
      // created - the existing copy is the composition's one recovery.
      // Nothing here replaces a recovery record, so an independently
      // edited composition keeps the compositionRevision guard's existing
      // protection.
      // The wire-copy lookup is the wire family's own question (one home
      // with the settlement and resend sweeps, so it cannot diverge).
      const family = await resolveWireFamily(transaction, effectiveWireId(record), { readRecovery: true });
      const wireCopy = family.recovery.find((existing) => existing.clientMutationId !== clientMutationId);
      if (wireCopy) {
        await requestResult(outbox.delete(clientMutationId));
        return wireCopy;
      }
    }
    const recovery: VersionedMutationRecoveryRecord = {
      ...record,
      recoveryKind,
      recoveryReason,
      compositionRevision: 0,
      ...(options?.wireDeliveryUncertain
        ? {
            wireDeliveryUncertain: true,
            originalWirePayload: { ...record.payload },
            originalWireAttachments: record.attachments,
          }
        : {}),
    };
    await requestResult(transaction.objectStore(RECOVERY_STORE).put(recovery));
    await requestResult(outbox.delete(clientMutationId));
    return recovery;
  });
}

export async function editQueuedMessage(
  runtime: MutationOutboxIDBRuntime,
  expected: MutationOutboxRecord,
  barrier: MutationStopBarrier,
): Promise<MutationRecoveryRecord | undefined> {
  return runtime.write([OUTBOX_STORE, RECOVERY_STORE, SEQUENCE_STORE], "editQueuedMessage", async (transaction) => {
    const outbox = transaction.objectStore(OUTBOX_STORE);
    const record = await requestResult<MutationOutboxRecord | undefined>(outbox.get(expected.clientMutationId));
    if (!record || !matchesQueuedMessageSnapshot(record, expected) || !canEditQueuedMessage(record)) return undefined;
    if ((await stopEpochOf(transaction, record.targetRef)) !== barrier.stopEpoch) return undefined;
    const existingRecovery = await requestResult<VersionedMutationRecoveryRecord | undefined>(
      transaction.objectStore(RECOVERY_STORE).get(record.clientMutationId),
    );
    if (
      existingRecovery &&
      existingRecovery.method !== "notes/human/set" &&
      (existingRecovery.compositionRevision ?? 0) > 0
    )
      return undefined;
    // The wire's recovery carriers - the same resolution the transfer
    // coalesce uses. A late refusal of the row's predecessor can leave an
    // UNEDITED recovery copy under the predecessor's key while this row
    // waits in the outbox, invisible to the own-key check above; editing
    // would then insert a SECOND copy of the same wire, and both ride the
    // persistence read into an activation's consolidation - the same text
    // and attachments merged twice into one active recovery. The ruling's
    // mechanical coalesce: the editing recovery this write creates under
    // the row's key IS the wire's one recovery, and the unedited carrier
    // retires in the same write. An INDEPENDENTLY EDITED carrier instead
    // owns the wire's editing session and this edit refuses - the own-key
    // guard's rule, one more transition.
    const wireCarrier = (
      await resolveWireFamily(transaction, effectiveWireId(record), { readRecovery: true })
    ).recovery.find((existing) => existing.clientMutationId !== record.clientMutationId);
    if (wireCarrier && wireCarrier.method !== "notes/human/set" && (wireCarrier.compositionRevision ?? 0) > 0)
      return undefined;
    // Jesse's 2026-11-03 ruling on the #5583 collision: editing is the
    // user's call for uncertain rows too, and the duplicate problem is
    // solved mechanically, not by hiding the verb. An edit of a row whose
    // delivery is uncertain carries the wire's uncertainty identity into
    // the editing recovery - the same stamping transferToRecovery does -
    // so an UNCHANGED resend replays under the inherited wire id (journal
    // dedup, no double-apply) while changed content resends as the user's
    // new message under a fresh id. wireIdentityUncertain (the one home,
    // shared with the mint's inheritance) decides; canceled rows and
    // unattempted submitting rows are provably not delivered - no marker,
    // fresh resends.
    const uncertainEdit = wireIdentityUncertain(record, effectiveWireId(record));
    const recovery: VersionedMutationRecoveryRecord = {
      ...record,
      recoveryKind: "editing",
      compositionRevision: 0,
      ...(uncertainEdit
        ? {
            wireDeliveryUncertain: true,
            originalWirePayload: { ...record.payload },
            originalWireAttachments: record.attachments,
          }
        : {}),
    };
    await requestResult(transaction.objectStore(RECOVERY_STORE).put(recovery));
    await requestResult(outbox.delete(record.clientMutationId));
    if (wireCarrier) await requestResult(transaction.objectStore(RECOVERY_STORE).delete(wireCarrier.clientMutationId));
    return recovery;
  });
}

export async function removeQueuedMessage(
  runtime: MutationOutboxIDBRuntime,
  expected: MutationOutboxRecord,
  barrier: MutationStopBarrier,
): Promise<boolean> {
  const outcome = await runtime.write(
    [OUTBOX_STORE, RECOVERY_STORE, SEQUENCE_STORE],
    "removeQueuedMessage",
    async (transaction) => {
      const outbox = transaction.objectStore(OUTBOX_STORE);
      const record = await requestResult<MutationOutboxRecord | undefined>(outbox.get(expected.clientMutationId));
      if (!record || !matchesQueuedMessageSnapshot(record, expected) || !canRemoveQueuedMessage(record))
        return undefined;
      if ((await stopEpochOf(transaction, record.targetRef)) !== barrier.stopEpoch) return undefined;
      // Round-10 seam 2 (Jesse's 2026-11-03 ruling): removal ends the
      // composition, so it ends the wire - the round-9 routing at the #5583
      // seam. The removed row's wire siblings retire atomically in the same
      // write - the superseded predecessor in the outbox AND the wire's
      // UNEDITED recovery copies (a late refusal's carrier under the
      // predecessor's key, which would otherwise keep offering the removed
      // input for resend; the family sweep's unedited-only rule keeps an
      // independently edited draft, the user's live work) - or a delayed
      // terminal refusal for the wire would resurrect work the user
      // removed. The retired keys - INCLUDING the removed row's own, a live
      // pending row carrying a registration - reach the retiredIds
      // post-commit notification so the runtime clears without waiting for
      // a background read. No state filter here, unlike the mint's
      // generation bound: remove ends the composition entirely, exactly like
      // round-9's consolidation and discard, while the mint keeps a live
      // successor. If the wire's in-flight attempt genuinely lands, the
      // message may still appear in the conversation - it delivered;
      // nothing may re-queue it locally.
      const retiredIds = await retireWireSiblings(transaction, effectiveWireId(record), {
        excludeKeys: new Set([record.clientMutationId]),
        sweepOptimistic: false,
        sweepRecovery: true,
      });
      await requestResult(outbox.delete(record.clientMutationId));
      return { retiredIds: [...retiredIds, record.clientMutationId] };
    },
  );
  if (!outcome) return false;
  if (outcome.retiredIds.length > 0) runtime.emitRetiredIds(outcome.retiredIds);
  return true;
}

// A refused promote whose queue entry another transition already SETTLED -
// delivered, or confirmed canceled (an input the daemon names retired will
// never deliver, so a removed message must not resurrect as refused work)
// - is a duplicate the projection suppresses while the proof is visible,
// but a bounded transcript window can drop the proof on a reload, so the
// hydration path settles the UNEDITED record durably here (render-side
// suppression alone would resurrect the row). An edited composition is the
// user's own unsent work and survives every sweep
// (settlementRetiresRecovery's rule, read structurally).
export async function retireDeliveredPromoteRecoveries(
  runtime: MutationOutboxIDBRuntime,
  targetRef: string,
  settledSourceIds: ReadonlySet<string>,
): Promise<string[]> {
  if (settledSourceIds.size === 0) return [];
  const retired = await runtime.write<string[]>(
    [RECOVERY_STORE, OUTBOX_STORE],
    "retireDeliveredPromoteRecoveries",
    async (transaction) => {
      const store = transaction.objectStore(RECOVERY_STORE);
      const records = await requestResult<MutationRecoveryRecord[]>(store.getAll());
      const retiredIds: string[] = [];
      const sweptRetiredIds: string[] = [];
      for (const record of records) {
        if (record.targetRef !== targetRef && record.displayedRef !== targetRef) continue;
        if (record.recoveryKind !== "rejected") continue;
        if (record.method !== "turn/promoteQueuedAsSteer") continue;
        if ((record.compositionRevision ?? 0) > 0) continue;
        const display = record.optimisticDisplay;
        const displaySource: Record<string, unknown> | undefined =
          display !== null && typeof display === "object" ? (display as Record<string, unknown>) : undefined;
        const sourceMutationId =
          typeof displaySource?.sourceMutationId === "string" ? displaySource.sourceMutationId : undefined;
        if (sourceMutationId === undefined || !settledSourceIds.has(sourceMutationId)) continue;
        // The recovery's same-wire outbox siblings retire in the same
        // transaction (discardRecovery's rule): a superseded predecessor a
        // retry left behind would otherwise transferToRecovery a fresh
        // refused copy for the already-delivered message off its own delayed
        // terminal refusal. Their ids publish through the retiredIds
        // channel, not the return: callers gate on the recoveries they
        // owned, while the runtime's delivery registrations clear by swept
        // key exactly as every other wire-family sweep publishes them.
        sweptRetiredIds.push(
          ...(await retireWireSiblings(transaction, effectiveWireId(record), {
            excludeKeys: new Set([record.clientMutationId]),
            sweepOptimistic: false,
            sweepRecovery: false,
          })),
        );
        await requestResult(store.delete(record.clientMutationId));
        retiredIds.push(record.clientMutationId);
      }
      if (sweptRetiredIds.length > 0) runtime.emitRetiredIds(sweptRetiredIds);
      return retiredIds;
    },
  );
  if (retired.length > 0) runtime.notifyQuietly(() => runtime.emitSettled(targetRef));
  return retired;
}
