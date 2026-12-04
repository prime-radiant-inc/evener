// Per-delegate presentation state shared by the tool row and its card.

import type { ActivityDelegate, EntityView, EvenerDelegateInfo, ItemModel, ThreadModel } from "@evener/appwire-client";
import { findEntityView, parseArgs, parseJSONObject, stableDelegateDisplayStatus, str } from "@evener/appwire-client";
import { useStore } from "zustand";
import { createStore } from "zustand/vanilla";
import type { CadenceState, ChipTone } from "../../../../widgets";

export type DelegatePresentation = ActivityDelegate | EvenerDelegateInfo;

// A populated entity scope owns current state; an absent match cannot be
// replaced by a different owner or the launch receipt's historical status.
export function currentDelegate(
  delegateId: string | undefined,
  sessionRef: string | undefined,
  thread: ThreadModel | undefined,
  entities?: ReadonlyMap<string, EntityView>,
  childRef?: string,
): DelegatePresentation | undefined {
  if (!sessionRef || !delegateId) return undefined;
  if (entities) {
    const entity = findEntityView(entities, "delegate", delegateId, sessionRef);
    if (entity?.kind !== "delegate" || (childRef && entity.open.ref !== childRef)) return undefined;
    return entity.row?.delegate ?? entity.stable;
  }
  return thread?.delegates?.find(
    (delegate) => delegate.delegateId === delegateId && (!childRef || delegate.transcriptRef === childRef),
  );
}

export type SubagentRowKind = "running" | "done" | "stopped" | "failed" | "unknown";
export type DelegateStatusKey = SubagentRowKind | "idle" | "exhausted";
type DelegateStableView = Parameters<typeof stableDelegateDisplayStatus>[0];

type DelegateStatusVocabulary = { label: string; chipTone: ChipTone; cadence: CadenceState; glyph: string };

// One delegate status vocabulary; "idle" and "exhausted" override the kind.
export const DELEGATE_STATUS: Record<DelegateStatusKey, DelegateStatusVocabulary> = {
  running: { label: "Running", chipTone: "alive", cadence: "working", glyph: "●" },
  done: { label: "Idle · reported", chipTone: "neutral", cadence: "ended", glyph: "✓" },
  idle: { label: "Idle", chipTone: "neutral", cadence: "ended", glyph: "✓" },
  stopped: { label: "Stopped", chipTone: "neutral", cadence: "ended", glyph: "■" },
  failed: { label: "Failed", chipTone: "danger", cadence: "failed", glyph: "×" },
  exhausted: { label: "Exhausted", chipTone: "attention", cadence: "failed", glyph: "×" },
  unknown: { label: "Status unavailable", chipTone: "neutral", cadence: "idle", glyph: "?" },
};

// The stable projection's display status outranks the frozen receipt's kind.
export function delegateStatusKey(kind: SubagentRowKind, stable?: DelegateStableView): DelegateStatusKey {
  const display = stable ? stableDelegateDisplayStatus(stable) : undefined;
  return display === "exhausted" || display === "idle" ? display : kind;
}

export interface SubagentRow {
  rowKey: string;
  receiptStatus?: string;
  launching?: boolean;
  exhaustionBudget?: string;
  exhaustionLimit?: number;
  delegateId?: string;
  transcriptRef?: string;
  startedAt?: string;
  completedAt?: string;
  resultPreview: string;
}

interface ModuleStoreState {
  turnRowsByKey: Map<string, Map<string, SubagentRow>>;
}

const moduleStore = createStore<ModuleStoreState>(() => ({
  turnRowsByKey: new Map(),
}));

// Turn ids restart per session; NUL keeps the pair collision-free.
export function turnScopeKey(sessionRef: string | undefined, turnId: string): string {
  return `${sessionRef ?? ""}\0${turnId}`;
}

export function itemScopeKey(sessionRef: string | undefined, itemId: string): string {
  return `${sessionRef ?? ""}\0${itemId}`;
}

// Mirrors rowFromDelegateItem so the tool-row status targets its own card.
export function rowKeyForDelegateItem(item: ItemModel): string {
  const args = parseArgs(item.argumentsJSON);
  const parsed = parseJSONObject(item.output);
  const delegateId = str(parsed ?? args, "delegate_id");
  return resolveRowKey(delegateId, item.callId ?? item.id);
}

// Only the owner projection or an explicitly in-flight launch proves current
// activity. A frozen receipt remains evidence about the past, not a fallback.
export function effectiveRowKind(row: Pick<SubagentRow, "launching">, stable?: DelegatePresentation): SubagentRowKind {
  if (stable) return classifyJobStatus(stableDelegateDisplayStatus(stable));
  return row.launching ? "running" : "unknown";
}

// The one derivation of a delegate row's live state: the launch receipt's
// parsed output (for the stable identity), the owner projection (read only
// under the row's own session - a projection without its session is not this
// row's to read), and the display kind that outranks the frozen receipt. The
// row's indicator and the standalone status line both consume this, so the
// two surfaces cannot drift.
export function delegateStableState(
  item: ItemModel,
  live: boolean,
  sessionRef: string | undefined,
  thread: ThreadModel | undefined,
  entities?: ReadonlyMap<string, EntityView>,
): { parsed: Record<string, unknown> | undefined; stable: DelegatePresentation | undefined; kind: SubagentRowKind } {
  const parsed = parseJSONObject(item.output);
  const outlined = item.outlineMeta?.delegate;
  const delegateId = (parsed ? str(parsed, "delegate_id") : undefined) || outlined?.delegateId;
  const stable = currentDelegate(
    delegateId,
    sessionRef,
    thread,
    entities,
    (parsed ? str(parsed, "transcript_ref") : undefined) || outlined?.transcriptRef,
  );
  return { parsed, stable, kind: effectiveRowKind({ launching: live || item.status === "inProgress" }, stable) };
}

// The delegate call creates a row; later renders update it in place. A
// call-keyed placeholder may migrate to its durable delegate key.
export function upsertSubagentRow(scopeKey: string, row: SubagentRow, migrateFromRowKey?: string): void {
  moduleStore.setState((s) => {
    const rows = new Map(s.turnRowsByKey.get(scopeKey) ?? []);
    if (migrateFromRowKey && migrateFromRowKey !== row.rowKey) rows.delete(migrateFromRowKey);
    rows.set(row.rowKey, row);

    const turnRowsByKey = new Map(s.turnRowsByKey);
    turnRowsByKey.set(scopeKey, rows);
    return { turnRowsByKey };
  });
}

export function removeSubagentRow(scopeKey: string, rowKey: string): void {
  moduleStore.setState((state) => {
    const existing = state.turnRowsByKey.get(scopeKey);
    if (!existing?.has(rowKey)) return state;
    const rows = new Map(existing);
    rows.delete(rowKey);
    const turnRowsByKey = new Map(state.turnRowsByKey);
    if (rows.size === 0) {
      turnRowsByKey.delete(scopeKey);
    } else {
      turnRowsByKey.set(scopeKey, rows);
    }
    return { turnRowsByKey };
  });
}

// A deliberate stop is terminal but distinct from success or failure.
export function classifyJobStatus(status: string | undefined): SubagentRowKind {
  if (status === undefined) return "unknown";
  if (["failed", "errored", "error", "exhausted", "command_exited_nonzero", "command_killed"].includes(status)) {
    return "failed";
  }
  if (["cancelled", "stopped"].includes(status)) return "stopped";
  if (["completed", "done", "succeeded", "idle"].includes(status)) return "done";
  return status === "running" ? "running" : "unknown";
}

// Prefixes prevent equal raw ids from different identity classes colliding.
export function resolveRowKey(delegateId: string | undefined, fallback: string): string {
  if (delegateId) return `dlg:${delegateId}`;
  return `call:${fallback}`;
}

export function useSubagentRow(scopeKey: string, rowKey: string): SubagentRow | undefined {
  return useStore(moduleStore, (s) => s.turnRowsByKey.get(scopeKey)?.get(rowKey));
}

export function useRunningSubagentCount(scopeKey: string | undefined, delegates?: EvenerDelegateInfo[]): number {
  return useStore(moduleStore, (s) => {
    if (scopeKey === undefined) return 0;
    let count = 0;
    for (const row of s.turnRowsByKey.get(scopeKey)?.values() ?? []) {
      const stable = row.delegateId ? delegates?.find((delegate) => delegate.delegateId === row.delegateId) : undefined;
      if (effectiveRowKind(row, stable) === "running") count++;
    }
    return count;
  });
}

export function releaseSubagentRows(sessionRef: string): void {
  moduleStore.setState((state) => {
    const prefix = `${sessionRef}\0`;
    const turnRowsByKey = new Map(state.turnRowsByKey);
    let changed = false;
    for (const scopeKey of turnRowsByKey.keys()) {
      if (!scopeKey.startsWith(prefix)) continue;
      turnRowsByKey.delete(scopeKey);
      changed = true;
    }
    return changed ? { turnRowsByKey } : state;
  });
}

export function resetSubagentModuleStoreForTests(): void {
  moduleStore.setState({
    turnRowsByKey: new Map(),
  });
}
