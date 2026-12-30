// Folding a run of finished, uneventful tool calls into one row (critique
// R9, principle 2 / decisions.md topic 06 Alt A): once a turn has settled,
// the reader does not need four separate rows saying a file was read - they
// need one row naming what the run amounted to, which opens to the rows when
// they do.
//
// Three rules keep the fold honest, and every one of them is about not
// hiding something the reader would want:
//
//   - a LIVE turn never folds. While the agent is still working, each call
//     appearing is the progress signal;
//   - anything other than a plain, completed call or system step breaks the
//     run and stays visible on its own: a failure, a call still in flight, a
//     descriptor that auto-expands, a `fold: "never"` card (a delegate, an
//     ask, a task list), any descriptor that has not opted in at all (an
//     unregistered or MCP tool may have side effects the reader must see,
//     so only `fold: "quiet"` and `fold: "consequential"` join a run), and
//     other entries (prose, reasoning, a system notice). A break
//     flushes the run rather than spanning it, so a folded row can never
//     gather calls the reader saw separated by an answer;
//   - a run has to be worth folding. Two rows are not clutter; three are.
import {
  hasItemFailure,
  type ItemModel,
  isAgentSteer,
  isSuppressedSteeringKind,
  type ProjectedEntry,
  type ProjectedTurn,
  steeringNotificationFragments,
} from "@evener/appwire-client";
import { stableEntryKey } from "./stableEntryKey";
import { type ResolvedToolRendererDescriptor, toolRendererFor } from "./toolRenderers";

import { weakMemo } from "./tools/toolFields";

type SystemStep = Extract<ProjectedEntry, { kind: "critical" }>;

/** Only the ordinary system divider is a step. Messages, notes and notification
 * cards (including older ones identified by their markup) keep their own rows. */
export function isSystemStep(entry: ProjectedEntry): entry is SystemStep {
  return entry.kind === "critical" && entry.item.type === "steering" && isSystemDivider(entry.item);
}

const isSystemDivider = weakMemo((item: ItemModel) => {
  return (
    item.source !== "user" &&
    !isAgentSteer(item.source) &&
    item.steeringKind !== "human-note" &&
    item.steeringKind !== "notification" &&
    item.steeringKind !== "session-message" &&
    !isSuppressedSteeringKind(item.steeringKind) &&
    !item.bodyOmitted &&
    !hasItemFailure(item) &&
    !!item.text &&
    !steeringNotificationFragments(item.text)
  );
});

export type ToolItemEntry = Extract<ProjectedEntry, { kind: "item" }> | SystemStep;

export interface ToolRun {
  kind: "run";
  /** Derived from the first folded entry, so the run's disclosure state is
   * stable across re-renders of the same turn. */
  id: string;
  entries: ToolItemEntry[];
}

/** Every identity a folded run's anchor answers to: each member's recorded
 * transcript key and its source item id. A view capture names the item by the
 * id its own view shows, so the run must answer for both. */
export function toolRunMemberAliases(run: ToolRun): readonly string[] {
  return run.entries.flatMap((entry) => {
    const key = stableEntryKey(entry);
    return key === entry.item.id ? [key] : [key, entry.item.id];
  });
}

export interface FoldOptions {
  /** False while the turn is still running - see the header. */
  turnSettled: boolean;
  grouped?: ReadonlyMap<ProjectedEntry, unknown>;
  descriptorFor: (
    toolName: string,
  ) => Pick<ResolvedToolRendererDescriptor, "summary" | "fold" | "failed" | "autoExpand">;
}

// Two folded rows save one row and cost a click; three start to read as
// clutter. The threshold is the whole reason a pair stays expanded.
const MIN_RUN = 3;

function foldable(entry: ProjectedEntry, opts: FoldOptions): entry is ToolItemEntry {
  if (opts.grouped?.has(entry)) return false;
  if (isSystemStep(entry)) return true;
  if (!isToolStep(entry)) return false;
  const { item } = entry;
  if (item.status !== "completed") return false;
  // The same failure the row itself renders (protocol/itemFailure.ts), not a
  // looser re-reading of the wire fields: a call carrying a real failure must
  // not fold away behind a quiet run summary, and an error string with nothing
  // in it is not a reason to keep a clean call out of one.
  //
  if (hasItemFailure(item)) return false;
  const descriptor = opts.descriptorFor(item.toolName ?? "");
  if (descriptor.fold !== "quiet" && descriptor.fold !== "consequential") return false;
  if (descriptor.failed?.(item) || descriptor.autoExpand?.(item)) return false;
  return true;
}

/** The virtual row key of a folded run. Folding waits for the turn to settle,
 * so the mutation a settled run sees is an older page prepending calls ahead
 * of it: the first entry (and run.id) moves while the last entry does not.
 * Keying the row by the last entry keeps the mounted row in place so its
 * reading point survives the prepend. */
export function toolRunRowKey(run: ToolRun): string {
  const last = run.entries[run.entries.length - 1];
  return last === undefined ? run.id : `run-tail:${stableEntryKey(last)}`;
}

export function foldToolRuns(entries: readonly ProjectedEntry[], opts: FoldOptions): (ProjectedEntry | ToolRun)[] {
  if (!opts.turnSettled) return [...entries];
  const out: (ProjectedEntry | ToolRun)[] = [];
  let run: ToolItemEntry[] = [];
  const flush = () => {
    const first = run[0];
    if (first && run.length >= MIN_RUN) out.push({ kind: "run", id: `run:${first.id}`, entries: run });
    else out.push(...run);
    run = [];
  };
  for (const entry of entries) {
    if (foldable(entry, opts)) {
      run.push(entry);
      continue;
    }
    flush();
    out.push(entry);
  }
  flush();
  return out;
}

// Keep command and file details inside the disclosure.
export function runLabel(run: ToolRun): string {
  return `${run.entries.length} steps`;
}

/**
 * The one fold every consumer of a turn's entries must agree on. TurnBlock
 * renders from it and TranscriptBody registers scroll/focus anchors from it,
 * so a folded run is ONE anchor in both places (its id, the first entry's
 * source index) and never a set of entry ids that no rendered element carries
 * while the run is closed. "inProgress" is TurnModel.status's live literal
 * (the projector reads the same one).
 */
export function foldTurnEntries(
  turn: ProjectedTurn,
  grouped?: ReadonlyMap<ProjectedEntry, unknown>,
): (ProjectedEntry | ToolRun)[] {
  return foldToolRuns(turn.entries, {
    turnSettled: turn.source.status !== "inProgress",
    descriptorFor: toolRendererFor,
    ...(grouped ? { grouped } : {}),
  });
}

/** The disclosure id a run of action rows is folded under: the row id both
 * TurnBlock and TranscriptBody give the group, and the one Find opens to
 * reveal a member's rationale. */
export function intentGroupId(firstEntryId: string | undefined): string {
  return `intent-group:${firstEntryId ?? "empty"}`;
}

export type IntentGroupEntry = Extract<ProjectedEntry, { kind: "intent" }> | ToolItemEntry;

// The projector keeps interactions such as questions in critical rows.
export function isToolStep(
  entry: ProjectedEntry,
): entry is Extract<ProjectedEntry, { kind: "item" }> & { item: { type: "commandExecution" } } {
  // Published HTML is a message. Folding it would dispose its live frame.
  return entry.kind === "item" && !entry.isMessage && entry.item.type === "commandExecution";
}

export interface ActionGroupFacts {
  readonly firstAction: IntentGroupEntry | undefined;
  readonly actionCount: number;
}

/** The one rule for which entry names an action group and how many actions it
 * counts: the first intent, tool call or system step in reading order, never a thought. */
export function actionGroupFacts(entries: readonly ProjectedEntry[]): ActionGroupFacts {
  let firstAction: IntentGroupEntry | undefined;
  let actionCount = 0;
  for (const entry of entries) {
    if (entry.kind !== "intent" && !isSystemStep(entry) && !isToolStep(entry)) continue;
    firstAction ??= entry;
    actionCount += 1;
  }
  return { firstAction, actionCount };
}
