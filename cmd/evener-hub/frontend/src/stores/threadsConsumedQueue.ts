// Consumed queue row tracking and accepted-copy replay settlement for the
// threads store. Owns the per-ref carried queue entries and settlement sets;
// the store supplies narrow callbacks for pins, announcements, and read sequence.

import { servedWithoutDaemon, type ThreadModel, type ThreadReadResponse } from "@evener/appwire-client";
import {
  type ConsumedQueueEntry,
  deliveredSourceIds,
  queueEntryAt,
  recordedInputLineage,
  settledSourceIds,
  transcriptMutationIds,
} from "@evener/appwire-client/state/mutation";
import { effectiveWireId, type MutationRecord } from "./mutationOutbox";
import type { PendingThreadHydration } from "./threadsHydration";
import type { MutationRuntime } from "./threadsSend";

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

const NO_CONSUMED_QUEUE_ENTRIES: ConsumedQueueEntry[] = [];

export interface ConsumedQueueDeps {
  threadReadSequence(ref: string): number;
  clearAcceptedCopyReplayKey(ref: string): void;
  notifyMutationPersistence(targetRefs: Iterable<string>): void;
  announceRecorded(runtime: MutationRuntime, removed: readonly MutationRecord[]): void;
  refreshMutationPins(runtime: MutationRuntime, targetRefs: Iterable<string>): Promise<void>;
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
export function tellsSessionState(response: ThreadReadResponse, published: ThreadModel): boolean {
  return (
    pageHasRows(response, published) &&
    (response.thread.evener.mutationStateAuthoritative === true || servedWithoutDaemon(response))
  );
}

export function createConsumedQueue(deps: ConsumedQueueDeps) {
  let replayAcceptedCopiesOnReady = false;
  const acceptedCopyReplayRefs = new Set<string>();
  const pendingConsumedSettlements = new Map<string, Set<string>>();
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
    const actors = new Map(previous.pendingMutations?.map((mutation) => [mutation.clientMutationId, mutation.actor]));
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
        entry.leftAfterRead = deps.threadReadSequence(ref);
      }
      entry.list = undefined;
      entry.rows.set(entryId, {
        entryId,
        clientMutationId: clientMutationId ?? "",
        actor: queue.actors?.[index] ?? (clientMutationId ? actors.get(clientMutationId) : undefined),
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
  function consumedQueueEntriesFor(ref: string): ConsumedQueueEntry[] {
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
    deps.clearAcceptedCopyReplayKey(ref);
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
          deps.notifyMutationPersistence([ref]);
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
        deps.announceRecorded(
          runtime,
          removed.filter((record) => delivered.has(effectiveWireId(record))),
        );
        return deps.refreshMutationPins(runtime, [ref]);
      })
      .catch(() => {
        // A later accepted snapshot retries the same identity settlement.
      });
  }

  return {
    get replayAcceptedCopiesOnReady() {
      return replayAcceptedCopiesOnReady;
    },
    set replayAcceptedCopiesOnReady(value: boolean) {
      replayAcceptedCopiesOnReady = value;
    },
    acceptedCopyReplayRefs,
    pendingConsumedSettlements,
    consumedQueueRows,
    consumeQueueRows,
    consumedQueueEntriesFor,
    pruneConsumedQueueRows,
    retireUnlistedQueueRows,
    forgetConsumedQueueRows,
    settleConsumedFromModel,
    reset() {
      replayAcceptedCopiesOnReady = false;
      acceptedCopyReplayRefs.clear();
      pendingConsumedSettlements.clear();
      consumedQueueRows.clear();
    },
  };
}
