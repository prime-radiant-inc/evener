import type { ComposerMention, ImageMarkerRange, InputItem } from "@evener/appwire-client";
import { requestResult } from "./idbConnection";
import { ownClientId } from "./mutationClientIdentity";
import type {
  MutationAttachment,
  MutationIntent,
  MutationOutboxRecord,
  MutationRecoveryRecord,
  MutationStopBarrier,
} from "./mutationOutbox";
import { effectiveWireId } from "./mutationOutbox";
import {
  allocateSequence,
  assertMutationIdAvailable,
  type DisplayedRecoveryStopCapture,
  ENQUEUE_STORES,
  type MutationOutboxIDBRuntime,
  type MutationRecoveryResendResult,
  OUTBOX_STORE,
  RECOVERY_STORE,
  stopEpochOf,
  type VersionedMutationRecoveryRecord,
} from "./mutationOutboxIDBSchema";
import {
  isLegacyMarkerlessAttachmentItem,
  mayHaveTakenMessage,
  sameJsonShape,
  sameRecoveryComposition,
} from "./mutationOutboxIDBShape";
import { endEdit, retireWireSiblings } from "./mutationOutboxIDBWireFamily";

export async function updateRecoveryInput(
  runtime: MutationOutboxIDBRuntime,
  clientMutationId: string,
  input: InputItem[],
  attachments?: MutationAttachment[],
  composerText?: string,
  composerMentions?: readonly ComposerMention[],
  consumeRecoveryIds?: readonly string[],
  localDraftRevisionId?: string,
  expectedCompositionRevision?: number,
  expectedRecoveryRevisions?: Readonly<Record<string, number>>,
  compositionOwnerId?: string,
  adoptedImageMarkers?: readonly number[],
  adoptedImageRanges?: readonly ImageMarkerRange[],
): Promise<MutationRecoveryRecord | undefined> {
  const outcome = await runtime.write([RECOVERY_STORE, OUTBOX_STORE], "updateRecoveryInput", async (transaction) => {
    const store = transaction.objectStore(RECOVERY_STORE);
    const record = await requestResult<VersionedMutationRecoveryRecord | undefined>(store.get(clientMutationId));
    if (!record) return undefined;
    const sources = [...new Set(consumeRecoveryIds)].filter((id) => id !== clientMutationId);
    const expected = new Map(Object.entries(expectedRecoveryRevisions ?? {}));
    // Existing scalar callers remain compatible for the owner only. A
    // supplied map is authoritative for every row in the transaction.
    if (expectedRecoveryRevisions === undefined && expectedCompositionRevision !== undefined)
      expected.set(clientMutationId, expectedCompositionRevision);
    // A consolidation must be based on the exact durable owner snapshot the
    // caller merged. Compare inside this transaction, before either writing
    // the replacement or deleting any secondary recovery rows.
    if (!expected.has(clientMutationId) || (record.compositionRevision ?? 0) !== expected.get(clientMutationId))
      return undefined;
    const consumedSources: MutationRecoveryRecord[] = [];
    for (const id of sources) {
      const source = await requestResult<MutationRecoveryRecord | undefined>(store.get(id));
      if (
        !source ||
        source.targetRef !== record.targetRef ||
        !expected.has(id) ||
        ((source as VersionedMutationRecoveryRecord).compositionRevision ?? 0) !== expected.get(id)
      )
        return undefined;
      consumedSources.push(source);
    }
    const next: VersionedMutationRecoveryRecord = {
      ...record,
      compositionRevision: (record.compositionRevision ?? 0) + 1,
      // The composition owner is durable identity: a write that does not name
      // a new owner keeps the row's existing seat rather than de-owning it.
      compositionOwnerId: compositionOwnerId ?? record.compositionOwnerId,
      payload: { ...record.payload, input },
      optimisticDisplay:
        record.optimisticDisplay && typeof record.optimisticDisplay === "object"
          ? { ...record.optimisticDisplay, input }
          : { method: record.method, input },
      attachments: attachments ?? record.attachments,
      composerText: composerText ?? record.composerText,
      localDraftRevisionId: localDraftRevisionId ?? record.localDraftRevisionId,
      // Locations belong to composerText. A full replacement can omit them
      // to clear old atoms, while a partial update preserves the pair.
      composerMentions: composerText === undefined ? (composerMentions ?? record.composerMentions) : composerMentions,
      // Provenance belongs to composerText for the same reason its locations
      // do, and it is written explicitly (never defaulted from the record) so
      // an edit that repairs the missing reference can retire it: the marker
      // is no longer an adoption once the person deletes it or attaches the
      // bytes, and a stale set would refuse a send the text no longer needs.
      adoptedImageMarkers: adoptedImageMarkers as readonly number[] | undefined,
      // Positions belong to composerText exactly as the numbers do, and are
      // written explicitly for the same reason: a repair has to be able to
      // retire one occurrence without retiring an identical literal.
      adoptedImageRanges: adoptedImageRanges as readonly ImageMarkerRange[] | undefined,
    };
    await requestResult(store.put(next));
    // Round-9 Medium: consuming a recovery row ends its wire's life in this
    // same write, exactly like the resend's consume. A consumed source's
    // superseded outbox predecessors - the rows whose delayed terminal
    // refusal would otherwise find no live carrier and mint a fresh
    // sendable recovery of content the merge already carries - retire
    // here, atomically with the consumption, and their ids reach the
    // runtime's registration clearing through the same retiredIds channel
    // every other retired row uses. The sweep reads the outbox only: the
    // survivor keeps its own wire, and no unedited same-wire recovery copy
    // can exist beside a live row (the transfer coalesce), so this write
    // needs no recovery read it did not already make.
    const retiredIds: string[] = [];
    const swept = new Set<string>();
    for (const source of consumedSources) {
      const wireId = effectiveWireId(source);
      if (swept.has(wireId)) continue;
      swept.add(wireId);
      retiredIds.push(
        ...(await retireWireSiblings(transaction, wireId, {
          excludeKeys: new Set([clientMutationId, ...sources]),
          sweepOptimistic: false,
          sweepRecovery: false,
        })),
      );
    }
    for (const id of sources) await requestResult(store.delete(id));
    return { next, retiredIds };
  });
  if (!outcome) return undefined;
  if (outcome.retiredIds.length > 0) runtime.emitRetiredIds(outcome.retiredIds);
  return outcome.next;
}

// A stale lease can no longer write its row, but the composition in the
// composer is still the user's unsent work. Preserve it under a fresh
// recovery owner without touching the peer's row. A stale row still holding
// this exact composition already preserves it, so no duplicate is written.
export async function preserveRecoveryComposition(
  runtime: MutationOutboxIDBRuntime,
  base: MutationRecoveryRecord,
  input: InputItem[],
  attachments: MutationAttachment[],
  composerText: string,
  composerMentions?: readonly ComposerMention[],
  compositionOwnerId?: string,
  localDraftRevisionId?: string,
  adoptedImageMarkers?: readonly number[],
  adoptedImageRanges?: readonly ImageMarkerRange[],
): Promise<MutationRecoveryRecord | undefined> {
  return runtime.write(ENQUEUE_STORES, "preserveRecoveryComposition", async (transaction) => {
    const recoveryStore = transaction.objectStore(RECOVERY_STORE);
    const stale = await requestResult<VersionedMutationRecoveryRecord | undefined>(
      recoveryStore.get(base.clientMutationId),
    );
    // A stale row already holding this exact composition preserves it.
    if (
      stale &&
      sameRecoveryComposition(
        stale,
        input,
        composerText,
        composerMentions,
        attachments,
        adoptedImageMarkers,
        adoptedImageRanges,
      )
    )
      return stale;
    const intentSequence = await allocateSequence(transaction, base.targetRef);
    const clientMutationId = runtime.createMutationId();
    await assertMutationIdAvailable(transaction, clientMutationId);
    const record: VersionedMutationRecoveryRecord = {
      version: 1,
      clientMutationId,
      originClientId: ownClientId(),
      intentSequence,
      createdAt: runtime.now(),
      targetRef: base.targetRef,
      threadId: base.threadId,
      instanceId: base.instanceId,
      method: base.method,
      // The preserved draft is INDEPENDENT work, not a replay of its base:
      // its payload id is its OWN fresh key, so the wire family of the
      // predecessor it was preserved from - whose late settlement sweeps
      // its own unedited copies - cannot reach it (round-6 H:1613: an
      // independently preserved composition is not a wire sibling).
      payload: { ...base.payload, ref: base.targetRef, input, clientMutationId },
      attachments,
      optimisticDisplay: { method: base.method, input },
      composerText,
      composerMentions,
      adoptedImageMarkers: adoptedImageMarkers as readonly number[] | undefined,
      adoptedImageRanges: adoptedImageRanges as readonly ImageMarkerRange[] | undefined,
      recoveryKind: "rejected",
      recoveryReason: base.recoveryReason,
      compositionRevision: 0,
      // A preserve that does not name a new owner keeps the preserved row
      // findable by the seat that authored its base composition.
      compositionOwnerId: compositionOwnerId ?? base.compositionOwnerId,
      // The displayed-session association is part of the composition: a
      // retargeted recovery's preserved replacement keeps the displayed
      // ref, or the displayed session's tray - which matches recoveries by
      // displayedRef - loses the composition after any reload.
      ...(base.displayedRef === undefined ? {} : { displayedRef: base.displayedRef }),
      localDraftRevisionId,
      state: "submitting",
      attempted: false,
      unresolvedAttempts: 0,
      stopEpochAtEnqueue: await stopEpochOf(transaction, base.targetRef),
    };
    await requestResult(recoveryStore.put(record));
    return record;
  });
}

export async function discardRecovery(
  runtime: MutationOutboxIDBRuntime,
  clientMutationId: string,
  shouldDiscard?: () => boolean,
  expectedCompositionRevision?: number,
): Promise<boolean> {
  const outcome = await runtime.write([RECOVERY_STORE, OUTBOX_STORE], "discardRecovery", async (transaction) => {
    const store = transaction.objectStore(RECOVERY_STORE);
    const record = await requestResult<MutationRecoveryRecord | undefined>(store.get(clientMutationId));
    if (!record) return undefined;
    if (
      expectedCompositionRevision !== undefined &&
      ((record as VersionedMutationRecoveryRecord).compositionRevision ?? 0) !== expectedCompositionRevision
    )
      return undefined;
    // Evaluate immediately at the durable deletion boundary, after every
    // asynchronous prerequisite. Callers use this to invalidate a discard
    // that became stale while it was waiting to reach storage.
    if (shouldDiscard && !shouldDiscard()) return undefined;
    // Round-9 Medium: an explicit discard ends the composition, so it ends
    // the wire. The row's superseded outbox predecessors retire atomically
    // with the discard - or a delayed terminal refusal would resurrect the
    // discarded composition as a fresh sendable recovery - and their ids
    // reach the runtime's registration clearing through the same
    // retiredIds channel every other retired row uses.
    const retiredIds = await retireWireSiblings(transaction, effectiveWireId(record), {
      excludeKeys: new Set([clientMutationId]),
      sweepOptimistic: false,
      sweepRecovery: false,
    });
    await requestResult(store.delete(clientMutationId));
    // A refused cancel that still has its message hides it, so nobody has seen
    // the message: it ends with the cancel unless the queue may have let it go.
    const { wireDeliveryUncertain } = record as VersionedMutationRecoveryRecord;
    if (record.recoveryKind === "rejected")
      await endEdit(transaction, record, wireDeliveryUncertain === true && mayHaveTakenMessage(record));
    return { retiredIds };
  });
  if (!outcome) return false;
  if (outcome.retiredIds.length > 0) runtime.emitRetiredIds(outcome.retiredIds);
  return true;
}

export async function resendRecoveryResult(
  runtime: MutationOutboxIDBRuntime,
  sourceIds: string | readonly string[],
  intent: MutationIntent,
  barrier?: MutationStopBarrier,
  expectedRecoveryRevisions?: Readonly<Record<string, number>>,
  compositionOwnerId?: string,
  displayedBarrier?: DisplayedRecoveryStopCapture,
): Promise<MutationRecoveryResendResult> {
  if (!intent.targetRef.trim()) throw new Error("targetRef is required");
  return runtime.write(ENQUEUE_STORES, "resendRecovery", async (transaction) => {
    const recoveryStore = transaction.objectStore(RECOVERY_STORE);
    const ids = [...new Set(typeof sourceIds === "string" ? [sourceIds] : sourceIds)];
    if (ids.length === 0) return { status: "refused" };
    let consumed = false;
    let refused = false;
    const consumedWireIds = new Set<string>();
    const consumedUncertainWireIds = new Set<string>();
    const consumedOriginals: Array<{ method: string; frozen: Record<string, unknown> | undefined }> = [];
    for (const id of ids) {
      const recovery = await requestResult<MutationRecoveryRecord | undefined>(recoveryStore.get(id));
      if (!recovery) {
        consumed = true;
        continue;
      }
      consumedWireIds.add(effectiveWireId(recovery));
      const frozen = (recovery as VersionedMutationRecoveryRecord).originalWirePayload;
      consumedOriginals.push({ method: recovery.method, frozen: frozen ? { ...frozen } : undefined });
      if ((recovery as VersionedMutationRecoveryRecord).wireDeliveryUncertain === true)
        consumedUncertainWireIds.add(effectiveWireId(recovery));
      const durableRevision = (recovery as VersionedMutationRecoveryRecord).compositionRevision ?? 0;
      // A caller that supplies no map is the legacy resend path and accepts
      // the durable row as it stands. A supplied map stays authoritative: a
      // missing id is a stale caller and is refused.
      const expected = expectedRecoveryRevisions === undefined ? durableRevision : expectedRecoveryRevisions[id];
      const sameOwner =
        compositionOwnerId !== undefined &&
        (recovery as VersionedMutationRecoveryRecord).compositionOwnerId === compositionOwnerId;
      if (
        recovery.targetRef !== intent.targetRef ||
        expected === undefined ||
        (durableRevision !== expected && !sameOwner)
      )
        refused = true;
    }
    if (refused) return { status: "refused" };
    if (consumed) return { status: "consumed" };
    const intentSequence = await allocateSequence(transaction, intent.targetRef);
    const nextMutationId = runtime.createMutationId();
    await assertMutationIdAvailable(transaction, nextMutationId);
    // The resend is the user's deliberate post-Stop send (§4's exemption),
    // so its fresh row captures the target's current epoch like any new
    // submission: its own refused redeliveries stay transient instead of
    // fence-canceling against a Stop that predates the resend.
    const stopEpoch = await stopEpochOf(transaction, intent.targetRef);
    const displayedStopEpoch =
      displayedBarrier === undefined
        ? 0
        : // An ordinary resend's displayed ref IS its destination: the one
          // read serves both halves.
          displayedBarrier.displayedRef === intent.targetRef
          ? stopEpoch
          : await stopEpochOf(transaction, displayedBarrier.displayedRef);
    // The resent row stages fresh presentation ids, so every payload
    // metadata.attachmentRefId must follow its bytes to the new id: an id
    // left naming the old staging would hydrate to a missing attachment.
    const presentationRemap = new Map<string, string>();
    const attachments = intent.attachments.map((attachment) => {
      const presentationId = runtime.createPresentationId();
      if (attachment.presentationId !== undefined) presentationRemap.set(attachment.presentationId, presentationId);
      return { ...attachment, presentationId };
    });
    const remapInputAttachmentRefs = (value: unknown): InputItem[] | undefined => {
      if (!Array.isArray(value)) return undefined;
      let changed = false;
      const input = (value as InputItem[]).map((item) => {
        const refId = item.metadata?.attachmentRefId;
        if (refId === undefined) return item;
        const mapped = presentationRemap.get(refId);
        if (mapped === undefined) return item;
        changed = true;
        return { ...item, metadata: { ...item.metadata, attachmentRefId: mapped } };
      });
      return changed ? input : undefined;
    };
    // The wire-inheritance rule, one home with the mint's (mintFreshRow):
    // a consumed recovery whose refusal never reached the daemon leaves
    // the wire delivery-uncertain - an outstanding attempt of the same wire
    // can still apply - so the resend carries the INHERITED wire id inside
    // its payload under its fresh storage key, and the daemon's journal
    // replays the re-submission instead of applying the composition twice.
    // Inheritance is only sound for a BYTE-IDENTICAL replay: the daemon
    // journals a client mutation by id together with its method and payload
    // hash, and a re-submission carrying either a different method or a
    // different payload is a MISMATCH it refuses before journaling - which
    // would land the new row back in a marked-uncertain recovery whose next
    // resend inherits the same id and mismatches again, forever (round-6
    // M:1761). Byte-identical means identical to the composition the daemon
    // JOURNALED, not to the record as it stands at consume time (round-7
    // High): the composer's autosave replaces payload.input in place, and
    // the Send path itself persists the composition before resending, so
    // the current payload - and the compositionRevision every such persist
    // bumps - cannot tell an edit from a no-op save. The frozen
    // originalWirePayload (stamped at transferToRecovery) is the immutable
    // reference; a marked record without one is a legacy row and fails
    // closed to a fresh id. Edited or rerouted content is NEW work under a
    // fresh id. A
    // journaled rejection resolved the wire authoritatively (the daemon
    // will never apply it), and a consolidation of several wires is merged
    // work the journal never saw as one composition: fresh ids too.
    const stripPayloadId = (payload: Record<string, unknown>): Record<string, unknown> => {
      const { clientMutationId: _id, ...rest } = payload;
      return rest;
    };
    const soleConsumedWireId = consumedWireIds.size === 1 ? [...consumedWireIds][0] : undefined;
    const replaysOriginalPayload = consumedOriginals.every(
      (original) =>
        original.frozen !== undefined && sameJsonShape(stripPayloadId(intent.payload), stripPayloadId(original.frozen)),
    );
    // Round-8 High: a byte-identical replay of a delivery-uncertain wire
    // keeps the wire's identity AS A UNIT - id, method, and payload, the
    // three fields the daemon's journal replays together. The composer's
    // destination routing can rewrite the method (a Send pressed while the
    // destination is busy - busy with the wire's OWN outstanding sibling
    // attempt - routes as a queue), and judging identity on the rewritten
    // method would mint a fresh id for a composition whose sibling RPC can
    // still apply: double delivery through a client-side route choice. The
    // frozen original is the reference for the method too - an unchanged
    // replay submits under the ORIGINAL method with the inherited id, and
    // the route cannot mint a second wire for the same composition. Edited
    // content fails the payload compare and keeps the route's method as
    // NEW work under a fresh id, exactly as before.
    const firstOriginal = consumedOriginals[0];
    const uncertainReplay =
      soleConsumedWireId !== undefined &&
      firstOriginal !== undefined &&
      replaysOriginalPayload &&
      consumedUncertainWireIds.has(soleConsumedWireId) &&
      consumedOriginals.every((original) => original.method === firstOriginal.method);
    const replayMethod = uncertainReplay && firstOriginal !== undefined ? firstOriginal.method : undefined;
    const replayFrozenPayload =
      uncertainReplay &&
      firstOriginal?.frozen !== undefined &&
      Array.isArray(firstOriginal.frozen.input) &&
      firstOriginal.frozen.input.some(isLegacyMarkerlessAttachmentItem)
        ? firstOriginal.frozen
        : undefined;
    const resendIntent = replayMethod === undefined ? intent : { ...intent, method: replayMethod };
    const inheritedWireId = uncertainReplay ? soleConsumedWireId : undefined;
    const resendInput =
      replayFrozenPayload !== undefined ? undefined : remapInputAttachmentRefs(resendIntent.payload.input);
    const resendPayload =
      replayFrozenPayload !== undefined
        ? replayFrozenPayload
        : resendInput === undefined
          ? resendIntent.payload
          : { ...resendIntent.payload, input: resendInput };
    const displayInput = resendIntent.optimisticDisplay
      ? remapInputAttachmentRefs((resendIntent.optimisticDisplay as { input?: unknown }).input)
      : undefined;
    const optimisticDisplay =
      resendIntent.optimisticDisplay && displayInput !== undefined
        ? { ...resendIntent.optimisticDisplay, input: displayInput }
        : resendIntent.optimisticDisplay;
    const record: MutationOutboxRecord = {
      ...resendIntent,
      payload: { ...resendPayload, clientMutationId: inheritedWireId ?? nextMutationId },
      attachments,
      ...(optimisticDisplay === undefined ? {} : { optimisticDisplay }),
      version: 1,
      clientMutationId: nextMutationId,
      // The resend is a fresh submission by whichever client performed it -
      // the recovering tab's own identity, not the original sender's.
      originClientId: ownClientId(),
      intentSequence,
      createdAt: runtime.now(),
      state:
        (barrier !== undefined && stopEpoch > barrier.stopEpoch) ||
        (displayedBarrier !== undefined && displayedStopEpoch > displayedBarrier.stopEpoch)
          ? "canceled"
          : "submitting",
      // Retain the displayed-ref cancellation ownership past the enqueue:
      // a Stop pressed on the still-displayed session after this row
      // commits (while its dispatch waits out a reconnect) must still be
      // able to cancel it.
      ...(displayedBarrier === undefined
        ? {}
        : {
            displayedRef: displayedBarrier.displayedRef,
            displayedStopEpochAtEnqueue: displayedStopEpoch,
          }),
      attempted: false,
      stopEpochAtEnqueue: stopEpoch,
    };
    await requestResult(transaction.objectStore(OUTBOX_STORE).add(record));
    // Consume-time sibling retirement: transferToRecovery's wire coalesce
    // consults only LIVE recovery rows, so once this resend consumes a
    // recovery, a delayed terminal refusal for any other row of that wire
    // would find no wire copy and mint a NEW sendable recovery for work
    // this resend already delivers. Every remaining row of a consumed
    // recovery's wire retires in the same write transaction that consumes
    // it - the settled superseded predecessor, a replacement still
    // submitting mid-flight (its late outcomes land inert on a missing
    // row, the same semantics a late receipt against a settled row already
    // has), and a canceled duplicate whose row leaves the pending stack with the
    // consumption, the same tail-position surface an explicit requeue
    // already has. The wire's one live row is the fresh row this resend
    // just created, excluded by key.
    // Consume-time sibling retirement through the one wire-family sweep:
    // every remaining row of a consumed wire retires in the same write
    // transaction that consumes it - outbox rows whatever their state (the
    // fresh resend row is the composition's one live row, excluded by key),
    // and unedited recovery copies of the wire beyond the consumed ones
    // (settlementRetiresRecovery keeps an edited composition). Optimistic
    // copies stay: a resend proves nothing about delivery, and accepted
    // copies are settlement's own business. The consumed ids themselves are
    // deleted below whatever their revision, by the consume contract.
    const retiredIds: string[] = [];
    const swept = new Set<string>();
    for (const wireId of consumedWireIds) {
      if (swept.has(wireId)) continue;
      swept.add(wireId);
      retiredIds.push(
        ...(await retireWireSiblings(transaction, wireId, {
          excludeKeys: new Set([record.clientMutationId, ...ids]),
          sweepOptimistic: false,
          sweepRecovery: false,
        })),
      );
    }
    for (const id of ids) await requestResult(recoveryStore.delete(id));
    return { status: "sent", record, retiredIds };
  });
}
