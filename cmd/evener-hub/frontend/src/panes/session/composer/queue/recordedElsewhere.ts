// The rows this page has shown that are gone from the outbox all tabs share.
//
// Another tab can remove a row because its history names the message, while this
// page's own connection has not brought the message yet. This page then keeps
// the row in memory, as an accepted one, until it can show the message itself.
// Only the other tab knows why a row went, so a row that left the outbox without
// its word is remembered here but not shown: its word can come later, and a
// message that a person took back never gets one.
import type { ThreadModel } from "@evener/appwire-client";
import {
  acceptedRecord,
  carriesOptimisticInput,
  effectiveWireId,
  type MutationOptimisticRecord,
  type MutationOutboxRecord,
  type MutationPersistenceSnapshot,
  type MutationRecord,
  PENDING_TURN_METHODS,
} from "@evener/appwire-client/state/mutation";
import type { MutationAttachment } from "../../../../stores/mutationOutbox";

type Snapshot = MutationPersistenceSnapshot<MutationAttachment>;
type ShownRow = MutationOutboxRecord<MutationAttachment> | MutationOptimisticRecord<MutationAttachment>;

interface GoneRow {
  copy: MutationOptimisticRecord<MutationAttachment>;
  recorded: boolean;
  // The newest read this page had asked for when it learned that the row was
  // gone. Only a later one can tell whether the session still has the message to
  // show, whether or not the other tab's word came before its answer.
  afterRead: number;
}

export interface RecordedElsewhere {
  // Notes that another tab's history names these messages. `shown` are the rows
  // this page shows now.
  noteRecorded(ref: string, wireIds: readonly string[], shown: Iterable<ShownRow>, afterRead: number): void;
  // `snapshot` with the rows this page keeps for `targets`, remembering what of
  // `shown` it no longer holds.
  complete(
    targets: ReadonlySet<string>,
    snapshot: Snapshot,
    shown: Iterable<ShownRow>,
    readSequence: (ref: string) => number,
  ): Snapshot;
  // Ends what a read asked for as `readSequence` covers, and what `ended` says.
  // Both return the storage keys of the rows that must go.
  endCovered(ref: string, readSequence: number): string[];
  endWhere(ended: (ref: string, wireId: string, record: MutationRecord<MutationAttachment>) => boolean): string[];
  size(): number;
  clear(): void;
}

// Whether the conversation `model` shows is still the one the row was written
// for. A saved view names no instance, so there the thread has to do.
export function sameConversation(record: MutationRecord<MutationAttachment>, model: ThreadModel): boolean {
  if (record.instanceId !== undefined && model.instanceId !== undefined) return record.instanceId === model.instanceId;
  return record.threadId === undefined || record.threadId === model.threadId;
}

export function createRecordedElsewhere(): RecordedElsewhere {
  const gone = new Map<string, GoneRow>();

  function remember(row: ShownRow, recorded: boolean, afterRead: number): void {
    if (!PENDING_TURN_METHODS.includes(row.method) || !carriesOptimisticInput(row)) return;
    if (row.state === "canceled" || row.state === "superseded") return;
    gone.set(effectiveWireId(row), { copy: acceptedRecord(row), recorded, afterRead });
  }

  function endWhere(ended: (wireId: string, row: GoneRow) => boolean): string[] {
    const keys: string[] = [];
    for (const [wireId, row] of gone) {
      if (!ended(wireId, row)) continue;
      gone.delete(wireId);
      if (row.recorded) keys.push(row.copy.clientMutationId);
    }
    return keys;
  }

  return {
    noteRecorded(ref, wireIds, shown, afterRead) {
      const named = new Set(wireIds);
      for (const row of shown) {
        const wireId = effectiveWireId(row);
        if (row.targetRef !== ref || !named.has(wireId)) continue;
        const known = gone.get(wireId);
        remember(row, true, known?.copy.targetRef === ref ? known.afterRead : afterRead);
      }
      for (const wireId of named) {
        const row = gone.get(wireId);
        if (row?.copy.targetRef === ref) gone.set(wireId, { ...row, recorded: true });
      }
    },

    complete(targets, snapshot, shown, readSequence) {
      const stored = new Set([...snapshot.outbox, ...snapshot.optimistic, ...snapshot.recovery].map(effectiveWireId));
      for (const row of shown) {
        const wireId = effectiveWireId(row);
        if (!targets.has(row.targetRef) || stored.has(wireId) || gone.has(wireId)) continue;
        remember(row, false, readSequence(row.targetRef));
      }
      const kept = [...gone]
        .filter(([wireId, row]) => row.recorded && targets.has(row.copy.targetRef) && !stored.has(wireId))
        .map(([, row]) => row.copy);
      if (kept.length === 0) return snapshot;
      const optimistic = [...snapshot.optimistic, ...kept].sort((a, b) => a.intentSequence - b.intentSequence);
      return { ...snapshot, optimistic };
    },

    endCovered: (ref, readSequence) => endWhere((_, row) => row.copy.targetRef === ref && readSequence > row.afterRead),
    endWhere: (ended) => endWhere((wireId, row) => ended(row.copy.targetRef, wireId, row.copy)),
    size: () => gone.size,
    clear: () => gone.clear(),
  };
}
