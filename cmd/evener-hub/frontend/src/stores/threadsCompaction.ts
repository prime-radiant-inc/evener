// Pure compaction baseline capture and observation helpers for the threads store.

import { comparePositions, type ThreadItemPosition, type ThreadModel } from "@evener/appwire-client";

export interface CompactionBaseline {
  instanceId?: string;
  incarnation?: string;
  newestPosition?: ThreadItemPosition;
  maxEntryIndex?: number;
}

function recordedTurnsForCompaction(model: ThreadModel) {
  return model.history ? model.history.turns : model.turns;
}

export function captureCompactionBaseline(model: ThreadModel | undefined): CompactionBaseline | undefined {
  if (!model) return undefined;
  let newestPosition: ThreadItemPosition | undefined;
  let maxEntryIndex: number | undefined;
  for (const turn of recordedTurnsForCompaction(model)) {
    for (const item of turn.items) {
      if (item.overlayKey) continue;
      if (item.position && (!newestPosition || comparePositions(item.position, newestPosition) > 0)) {
        newestPosition = item.position;
      }
      if (
        item.transcriptEntryIndex !== undefined &&
        (maxEntryIndex === undefined || item.transcriptEntryIndex > maxEntryIndex)
      ) {
        maxEntryIndex = item.transcriptEntryIndex;
      }
    }
  }
  return {
    instanceId: model.instanceId,
    incarnation: model.history?.incarnation,
    newestPosition,
    maxEntryIndex,
  };
}

function isThreadCompacting(model: ThreadModel): boolean {
  return (
    model.status.type === "active" && !model.runningTurnId && !model.activeTurnId && Boolean(model.capabilities.send)
  );
}

export function compactionObservedSince(
  baseline: CompactionBaseline | undefined,
  after: ThreadModel | undefined,
): boolean {
  if (!after) return false;
  if (baseline?.instanceId && after.instanceId && baseline.instanceId !== after.instanceId) return false;
  if (baseline?.incarnation && after.history?.incarnation && baseline.incarnation !== after.history.incarnation) {
    return false;
  }
  if (isThreadCompacting(after)) return true;
  if (!baseline) return false;
  for (const turn of recordedTurnsForCompaction(after)) {
    for (const item of turn.items) {
      if (item.overlayKey || item.eventKind !== "compaction") continue;
      if (item.position && baseline.newestPosition) {
        if (comparePositions(item.position, baseline.newestPosition) > 0) return true;
        continue;
      }
      if (item.transcriptEntryIndex !== undefined && baseline.maxEntryIndex !== undefined) {
        if (item.transcriptEntryIndex > baseline.maxEntryIndex) return true;
        continue;
      }
      if (
        baseline.newestPosition === undefined &&
        baseline.maxEntryIndex === undefined &&
        (item.position !== undefined || item.transcriptEntryIndex !== undefined)
      ) {
        return true;
      }
    }
  }
  return false;
}
