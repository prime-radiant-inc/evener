import { requestResult } from "./idbConnection";
import type { MutationOutboxRecord } from "./mutationOutbox";
import {
  allocateSequence,
  ENQUEUE_STORES,
  fenceCrossedSinceEnqueue,
  type MutationOutboxIDBRuntime,
  OUTBOX_STORE,
  SEQUENCE_STORE,
  stopEpochOf,
  type TargetSequence,
} from "./mutationOutboxIDBSchema";
import { priorUnresolvedAttempts } from "./mutationOutboxIDBShape";
import { mintFreshRow, newerNoteSaveWaiting } from "./mutationOutboxIDBWireFamily";

// Commit attempt evidence before transport so another tab or a reload cannot
// mistake a possibly delivered mutation for an unsent intent. Each attempt
// counts: two tabs may dispatch one row concurrently, and the count is what
// lets a refusal roll back its own attempt without erasing the other's. A
// record written before the count field existed carries its evidence as
// the bare attempted boolean, which reads as one unresolved attempt.
export async function markAttempted(runtime: MutationOutboxIDBRuntime, clientMutationId: string): Promise<boolean> {
  return runtime.write([OUTBOX_STORE, SEQUENCE_STORE], "markAttempted", async (transaction) => {
    const store = transaction.objectStore(OUTBOX_STORE);
    const record = await requestResult<MutationOutboxRecord | undefined>(store.get(clientMutationId));
    if (record?.state !== "submitting") return false;
    const unresolvedAttempts = priorUnresolvedAttempts(record) + 1;
    // The choke-point fence: the ONE gate every dispatch passes, so no path
    // can put a crossed row on the wire. Every other fence (the cancel scan,
    // the born-canceled birth compare of an enqueue or a mint) is
    // defense-in-depth from here on - this comparison is the enforcement
    // point, commit-ordered against every Stop that can still lose a race
    // with the transport. A row's baselines are immutable for its whole
    // life, so the comparison is always against the row's own birth.
    //
    // The fence reads the epochs only for rows the cancel scan cannot
    // cancel. A fresh modern row (no attempt evidence, baseline stamped at
    // birth) with a lagging baseline was necessarily crossed by a Stop
    // whose own cancel scan matched it on either ref it crosses and
    // canceled it while unattempted - so by the time this transaction reads
    // the row, the state check above has already refused it. For those rows
    // the fence reads nothing and this transaction keeps the request
    // sequence byte-identical the note editor's tightly-sequenced drain
    // stages against (the extra read wedges that drain's replay - pinned by
    // NotesPanel's superseded-save test). Rows that DO read: one carrying
    // attempt evidence (a preserved attempt, or an unresolved concurrent
    // attempt - the rows the scan skips); one whose explicit count a
    // refusal's rollback wrote (a rolled-back row is attempted-then-proven-
    // unsent, and the scan argument no longer covers it - the Stop crossed
    // it while its attempt was in flight and the rollback re-opened it, so
    // this gate is the only fence left); and a row from before the capture
    // field existed. The batched read costs one extra request with nothing
    // else pending: the row's ref is unknown before the row read, so it
    // reads the whole small sequence store in the same event delivery.
    const evidenced = record.attempted === true || priorUnresolvedAttempts(record) > 0;
    const rolledBack = record.unresolvedAttempts !== undefined;
    const legacyCapture = record.stopEpochAtEnqueue === undefined;
    // Survival proves a missing capture's birth epoch only for a row with
    // NO attempt evidence: a provably unattempted row - attempted === false
    // with no unresolved-attempt count - that lived through every Stop's
    // cancel scan was necessarily never crossed, because any crossing
    // would have canceled it while unattempted. An EVIDENCED row
    // (attempted, or a live unresolved count) survived because the scan
    // SKIPS attempted rows, not because no Stop crossed, and a row from
    // before the attempted field existed is unknown evidence of the same
    // kind. Those rows keep the conservative ZERO baseline instead of the
    // current-epoch initialization: initializing to now would absorb every
    // historical Stop and let this gate redispatch input a Stop already
    // cancelled, while zero trips the fence on any historical Stop and
    // parks them delivery-uncertain, never redispatched. For the provably
    // unattempted row the epoch as it stands IS the epoch it was born at:
    // initialize the capture here, one-time, and the fence compares
    // against the birth epoch instead of an inherited zero. A row's stored
    // capture never moves again after this write.
    const provablyUnattempted = record.attempted === false && record.unresolvedAttempts === undefined;
    const uncertainEvidence = evidenced || (legacyCapture && !provablyUnattempted);
    if (evidenced || rolledBack || legacyCapture) {
      const sequences = await requestResult<TargetSequence[]>(transaction.objectStore(SEQUENCE_STORE).getAll());
      const epochOf = (ref: string) => sequences.find((sequence) => sequence.targetRef === ref)?.stopEpoch ?? 0;
      const stopEpochAtEnqueue =
        legacyCapture && provablyUnattempted ? epochOf(record.targetRef) : (record.stopEpochAtEnqueue ?? 0);
      if (
        await fenceCrossedSinceEnqueue(
          transaction,
          { ...record, stopEpochAtEnqueue },
          {
            stopEpoch: epochOf(record.targetRef),
            displayedStopEpoch: record.displayedRef === undefined ? undefined : epochOf(record.displayedRef),
          },
        )
      ) {
        // The fence's verdict is the row's truth: a row with no attempt
        // evidence provably never left any tab, so the Stop's verdict is
        // truthful cancellation; a row carrying evidence may already be in
        // flight, so it parks delivery-uncertain for a receipt or refusal
        // to settle - never canceled by absence (§5: attempted rows are
        // uncertain, not canceled). The refused pass mints no attempt
        // evidence: a fence-refused second tab's write must not inflate the
        // count a real attempt's own refusal then rolls back - the count
        // stays what the real attempts made it, or the refusal would leave
        // a phantom attempt holding a provably unsent row uncertain
        // forever. The park carries the fence's stamp: the Stop is the
        // reason this row is not delivering, and the queue must still pass
        // it (the liveness semantics live at nextDispatchable).
        await requestResult(
          store.put(
            uncertainEvidence
              ? {
                  ...record,
                  state: "blockedUnknown",
                  attempted: true,
                  unresolvedAttempts: priorUnresolvedAttempts(record),
                  stopEpochAtEnqueue,
                  stopFenced: true,
                }
              : { ...record, state: "canceled", attempted: false, unresolvedAttempts: 0, stopEpochAtEnqueue },
          ),
        );
        return false;
      }
      await requestResult(store.put({ ...record, attempted: true, unresolvedAttempts, stopEpochAtEnqueue }));
      return true;
    }
    await requestResult(store.put({ ...record, attempted: true, unresolvedAttempts }));
    return true;
  });
}

// Rolls the refused attempt's pre-transport evidence back after the hub
// authoritatively refused the attempt in band (#4342's
// connectionBackpressure). Resolves to true only when the row returns to
// its never-attempted dispatchable shape: with earlier or concurrent
// unresolved attempts remaining, their evidence survives (attempted stays
// true) and the row keeps its uncertain treatment; a row parked
// blockedUnknown while its only attempt was in flight reopens, because the
// refusal is authoritative proof that park's uncertainty resolves, while
// one parked with earlier evidence stays parked.
// The refusal's rollback, and the arithmetic of which of this row's
// attempts the refusal proves never landed - plus the one verdict the
// refusal itself proves: #4342's rule. A Stop whose cancel scan skipped
// this attempted row bumped the epoch while the attempt was in flight,
// and the in-band refusal proves the attempt never landed - so the row
// holds canceled here, released only by an explicit Retry (a mint now),
// never dispatchable ahead of the interrupt the Stop already queued. This
// is the Stop's own truthful verdict applied where the refusal proves the
// row unsent, not a re-validation of stored baselines: a row an explicit
// Retry re-queues is a FRESH row with its own birth captures, so no
// carve-out is needed, and the comparison is always against the row's own
// immutable birth. With markAttempted the enforcement point, this seam's
// fence is defense-in-depth.
export async function unmarkAttempted(runtime: MutationOutboxIDBRuntime, clientMutationId: string): Promise<boolean> {
  // The fence consult below reads the ref's stop epoch, so the sequence
  // store is in this transaction's scope alongside the outbox.
  return runtime.write([OUTBOX_STORE, SEQUENCE_STORE], "unmarkAttempted", async (transaction) => {
    const store = transaction.objectStore(OUTBOX_STORE);
    const record = await requestResult<MutationOutboxRecord | undefined>(store.get(clientMutationId));
    const priorAttempts = record ? priorUnresolvedAttempts(record) : 0;
    if (record?.state === "submitting") {
      const unresolvedAttempts = Math.max(0, priorAttempts - 1);
      if (await fenceCrossedSinceEnqueue(transaction, record)) {
        // #4342's rollback hold: the refusal proves only ITS OWN attempt
        // never landed. With other attempts still outstanding the row
        // stays delivery-uncertain - the survivors keep their evidence and
        // the Stop's fence stamps the park so the interrupt proceeds - so
        // only a fully drained row takes the Stop's cancellation here.
        if (unresolvedAttempts > 0) {
          await requestResult(
            store.put({
              ...record,
              state: "blockedUnknown",
              attempted: true,
              unresolvedAttempts,
              stopFenced: true,
            }),
          );
          return false;
        }
        await requestResult(store.put({ ...record, state: "canceled", attempted: false, unresolvedAttempts: 0 }));
        return false;
      }
      await requestResult(store.put({ ...record, attempted: unresolvedAttempts > 0, unresolvedAttempts }));
      return unresolvedAttempts === 0;
    }
    if (record?.state === "blockedUnknown") {
      const unresolvedAttempts = priorAttempts;
      const fenceCrossed = await fenceCrossedSinceEnqueue(transaction, record);
      if (unresolvedAttempts > 1) {
        // The same #4342 hold: one refusal proves one attempt. The
        // survivors keep their evidence, and a crossed fence stamps the
        // park so the interrupt proceeds.
        await requestResult(
          store.put({
            ...record,
            unresolvedAttempts: unresolvedAttempts - 1,
            ...(fenceCrossed ? { stopFenced: true } : {}),
          }),
        );
        return false;
      }
      if (fenceCrossed) {
        await requestResult(store.put({ ...record, state: "canceled", attempted: false, unresolvedAttempts: 0 }));
        return false;
      }
      await requestResult(store.put({ ...record, state: "submitting", attempted: false, unresolvedAttempts: 0 }));
      return true;
    }
    return false;
  });
}

export async function markUnknown(
  runtime: MutationOutboxIDBRuntime,
  clientMutationId: string,
  state: "blockedUnknown",
  options?: { onlyAttempted: boolean },
): Promise<boolean> {
  // The literal type already narrows this at compile time, but an untyped
  // caller (a JS bridge, dev tooling) could still ask for "canceled" - the
  // user's durable Stop decision that only an explicit Retry releases - and
  // this delivery-uncertainty path must never fabricate one. The native
  // adapter's guard is the same check.
  if (state !== "blockedUnknown") throw new Error('markUnknown only names "blockedUnknown"');
  return runtime.write(OUTBOX_STORE, undefined, async (transaction) => {
    const store = transaction.objectStore(OUTBOX_STORE);
    const record = await requestResult<MutationOutboxRecord | undefined>(store.get(clientMutationId));
    if (!record || (options?.onlyAttempted && record.attempted === false)) return false;
    // A canceled row is the user's durable decision, and a superseded row
    // is a settled terminal fact (its work lives in the fresh row a mint
    // or reconcile queued); an uncertain-outcome write must reclassify
    // neither back into something a reconcile could re-queue.
    if (record.state === "canceled" || record.state === "superseded") return false;
    if (record.state !== state) await requestResult(store.put({ ...record, state }));
    return true;
  });
}

// Reopen unresolved records after a live authoritative read. Missing IDs
// are not proof of non-delivery: bounded transcripts omit older work.
// Preserve the original mutation ID and entire payload so the daemon's
// durable journal can replay its receipt, or the original instance fence
// can reject a retry after a clear. Known IDs stay on the receipt path.
// Returns the IDs this pass decided: each reopened to submitting, or - for
// a retargeted resend that took a Stop on either ref it crosses while it
// sat parked and provably unattempted - held canceled outright. An
// ATTEMPTED row the same fence stops is not decided at all: its attempt may
// already be delivered with the response lost, and absence from a bounded
// read proves nothing, so the crossed Stop fences redispatch only - the row
// stays delivery-uncertain for a receipt or refusal to settle, the same
// truth the refusal rollback's fence derives from an actual refusal.
export async function restoreProvenAbsent(
  runtime: MutationOutboxIDBRuntime,
  targetRef: string,
  authoritativeIds: ReadonlySet<string>,
): Promise<MutationOutboxRecord[]> {
  // Round-12: the automatic mint published nothing while the explicit
  // Retry wrapper transferred both registrations - so a predecessor
  // superseded by reconcile kept its in-memory delivery registration until
  // the pin refresh's background read, and failing reads kept it armed on
  // work that can never dispatch again. Every key this pass retires now
  // publishes through the post-commit retiredIds channel, and the rows it
  // re-queues return to the caller so it registers them synchronously -
  // the same transfer the explicit Retry wrapper performs at its mint.
  const retiredIds: string[] = [];
  const restored = await runtime.write(ENQUEUE_STORES, undefined, async (transaction) => {
    const store = transaction.objectStore(OUTBOX_STORE);
    const records = await requestResult<MutationOutboxRecord[]>(store.getAll());
    const requeued: MutationOutboxRecord[] = [];
    // The epochs every parked row on this ref compares against, read once
    // for the pass (displayed refs memoized: retargeted rows share one).
    const targetStopEpoch = await stopEpochOf(transaction, targetRef);
    const displayedStopEpochs = new Map<string, number>();
    for (const record of records) {
      if (record.targetRef !== targetRef) continue;
      if (record.state !== "blockedUnknown") continue;
      if (authoritativeIds.has(record.clientMutationId)) continue;
      // The dual-ref fence at the reconcile seam, for EVERY parked row -
      // retargeted or ordinary: a Stop that landed on either ref the send
      // crosses while the row sat parked must stop this re-queue. What the
      // fence may DECIDE depends on what the row proves: an unattempted row
      // provably never reached the hub, so the Stop's verdict is truthful
      // cancellation; an attempted row may already be delivered with its
      // response lost, and a bounded read that omits it proves nothing, so
      // the fence holds it parked, stamped with the Stop -
      // delivery-uncertain, never re-dispatched, still settleable by a
      // receipt or a refusal. With markAttempted the enforcement point,
      // this seam's fence is defense-in-depth.
      let displayedStopEpoch: number | undefined;
      if (record.displayedRef !== undefined) {
        displayedStopEpoch = displayedStopEpochs.get(record.displayedRef);
        if (displayedStopEpoch === undefined) {
          displayedStopEpoch = await stopEpochOf(transaction, record.displayedRef);
          displayedStopEpochs.set(record.displayedRef, displayedStopEpoch);
        }
      }
      if (
        await fenceCrossedSinceEnqueue(transaction, record, {
          stopEpoch: targetStopEpoch,
          displayedStopEpoch,
        })
      ) {
        if (record.attempted === false) {
          const fenceCanceled = { ...record, state: "canceled" as const };
          await requestResult(store.put(fenceCanceled));
          requeued.push(fenceCanceled);
          retiredIds.push(record.clientMutationId);
        } else {
          await requestResult(store.put({ ...record, state: "blockedUnknown", stopFenced: true }));
        }
        continue;
      }
      // A note save is per-session state, not FIFO work: a newer save for
      // the same note that is already queued or waiting carries the truth.
      // The older row settles superseded without minting; the newer save
      // is the note's one live send.
      if (record.method === "notes/human/set" && (await newerNoteSaveWaiting(transaction, record))) {
        await requestResult(store.put({ ...record, state: "superseded" }));
        retiredIds.push(record.clientMutationId);
        continue;
      }
      // Reconciliation NEVER re-enables the old row: an innocent parked
      // row mints a FRESH row in the background - barrier-free like
      // §4's recovery resends, fenced at birth by construction - and the
      // old row settles terminal "superseded", keeping its id and attempt
      // evidence for the receipt a real in-flight attempt can still
      // bring. The fresh row inherits the predecessor's wire id (the row
      // is delivery-uncertain: the daemon may already have applied it,
      // and a re-submission under the inherited id replays rather than
      // double-applies), and takes over the predecessor's place in the
      // ref's order: rows written later stay behind it, still parked or
      // never attempted. A sequence names one row per ref, so the
      // predecessor, which no longer dispatches, moves to a new one before
      // the fresh row is added.
      const retiredSequence = await allocateSequence(transaction, targetRef);
      await requestResult(store.put({ ...record, state: "superseded", intentSequence: retiredSequence }));
      retiredIds.push(record.clientMutationId);
      const fresh = await mintFreshRow(
        transaction,
        record,
        {
          stopEpoch: targetStopEpoch,
          displayedStopEpoch,
          bornCanceled: false,
          automaticReopen: true,
        },
        retiredIds,
        { createMutationId: () => runtime.createMutationId(), now: () => runtime.now() },
      );
      requeued.push(fresh);
    }
    return requeued;
  });
  if (retiredIds.length > 0) runtime.emitRetiredIds(retiredIds);
  return restored;
}
