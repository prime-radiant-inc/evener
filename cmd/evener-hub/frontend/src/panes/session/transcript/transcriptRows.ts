// The row inventory the transcript virtualizes. A turn is no longer one row:
// every visible entry is its own row, so prepending an earlier item of a split
// turn inserts rows above the reader instead of growing a measured turn from
// the top. This module owns the whole flattening decision - which entries
// render at all, which adjacent calls fold into one run, which consecutive
// notices coalesce, where the seen divider lands, and which row each turn's
// error pill jumps to - so the live list, the preview surface, anchor
// restoration, and Find all read ONE row list.
//
// Rows are keyed by immutable recorded identity (`stableEntryKey`): a recorded
// item's transcript key, never the projector's transferable
// `round:<id>:<type>` display key, so a prepend cannot hand a key to a
// different reply.
import type {
  ItemModel,
  ProjectedEntry,
  ProjectedTurn,
  TranscriptDisplayConfigV1,
  TranscriptMetadataVisibility,
  TranscriptProjection,
  TurnModel,
} from "@evener/appwire-client";
import {
  APPROVAL_DECISION_EVENT_KIND,
  attentionWarningNotice,
  entryDisplayKey,
  hasFailedNotification,
  hasItemFailure,
  htmlDisplayID,
  isActiveItem,
  isAgentSteer,
  isErrorEvent,
  isQuietYield,
  joinedReasoningParagraphs,
  steeringNotificationFragments,
} from "@evener/appwire-client";
import { type SystemRun, shouldGroup, systemRunFor } from "./messages/systemGrouping";
import { isCurrentThought } from "./messages/thoughtState";
import { hasVisibleTurnMeta } from "./messages/turnMeta";
import { sourceItemIdFor, stableEntryKey } from "./stableEntryKey";
import {
  actionGroupFacts,
  foldTurnEntries,
  intentGroupId,
  isSystemStep,
  isToolStep,
  type ToolRun,
  toolRunMemberAliases,
} from "./toolRuns";
import { isHookFailure } from "./transcriptVisibility";
import { asTurnError } from "./turnFailure";
import "./tools";
import { toolCallFailed, toolRendererFor } from "./toolRenderers";
import { weakMemo } from "./tools/toolFields";

type QuietWakeEntry = Extract<ProjectedEntry, { kind: "item" | "critical" | "thinking" }>;
interface QuietBlock {
  readonly entries: readonly QuietWakeEntry[];
  readonly quietCount: number;
}
/** Every projected entry that carries an item, the shapes a system run or a
 * tool run can absorb. A tool-repair notice is a `critical` entry, and the
 * group renderer folds it into the run like any other notice. */
type ItemBearingEntry = Exclude<ProjectedEntry, { kind: "intent" }>;

/** Only the outer rows of adjacent tool calls leave space against prose. */
export type ToolCardPosition = "only" | "first" | "middle" | "last";

export function quietYieldGroupId(firstEntryKey: string): string {
  return `quiet-yield-group:${firstEntryKey}`;
}

interface RowTurnBase {
  readonly id: string;
  readonly turn: TurnModel;
  readonly sourceTurnIndex: number;
}

export interface TranscriptItemRow extends RowTurnBase {
  readonly kind: "item";
  readonly entry: Exclude<ProjectedEntry, { kind: "intent" }>;
  readonly item: ItemModel;
  readonly toolCardPosition?: ToolCardPosition;
}

export interface TranscriptToolRunRow extends RowTurnBase {
  readonly kind: "toolRun";
  readonly run: ToolRun;
  readonly toolCardPosition?: ToolCardPosition;
}

export interface TranscriptSystemGroupRow extends RowTurnBase {
  readonly kind: "systemGroup";
  readonly items: readonly ItemModel[];
  readonly entries: readonly ItemBearingEntry[];
  readonly disclosureKey: string;
}

export interface TranscriptIntentGroupRow {
  readonly kind: "intentGroup";
  readonly id: string;
  readonly turn: TurnModel;
  /** The stretch's calls and thoughts, in reading order. */
  readonly entries: readonly ProjectedEntry[];
  /** Each entry's displayed turn, parallel to `entries`. */
  readonly turns: readonly TurnModel[];
  readonly sourceTurnIndex: number;
  readonly sourceTurnIndexes: readonly number[];
  readonly sourceTurnIds: readonly string[];
}

export interface TranscriptQuietYieldGroupRow {
  readonly kind: "quietYieldGroup";
  readonly id: string;
  readonly turn: TurnModel;
  readonly entries: readonly QuietWakeEntry[];
  readonly turns: readonly ProjectedTurn[];
  readonly quietCount: number;
  readonly sourceTurnIndex: number;
  readonly sourceTurnIndexes: readonly number[];
  readonly sourceTurnIds: readonly string[];
  readonly separatorTurn?: TurnModel;
}

export interface TranscriptTurnFooterRow extends RowTurnBase {
  readonly kind: "turnFooter";
  readonly showTurnSeparator: boolean;
  readonly showFailureEndCap: boolean;
}

export interface TranscriptSeenDividerRow {
  readonly kind: "seenDivider";
  readonly id: string;
  readonly turnId: string;
}

export type TranscriptBodyRow =
  | TranscriptItemRow
  | TranscriptToolRunRow
  | TranscriptSystemGroupRow
  | TranscriptIntentGroupRow
  | TranscriptQuietYieldGroupRow
  | TranscriptTurnFooterRow
  | TranscriptSeenDividerRow;

export interface TranscriptAnchorEntry {
  readonly id: string;
  readonly sourceIndex: number;
  readonly index: number;
  readonly isMessage: boolean;
  /** The source item this entry stands for, stable across views that name it
   * by different ids. Focus restoration matches it to survive a detail change. */
  readonly sourceItemId?: string;
  /** For a folded tool run: the entry ids it stands in for (toolRuns.ts). */
  readonly members?: readonly string[];
  /** Virtual row key of the row that owns this entry; see ViewAnchorPosition. */
  readonly rowKey?: string;
}

// ---- quiet wakes (shared with the transcript body's cross-turn coalescing) --

const QUIET_WAKE_BOUNDARY_EVENT_KINDS: ReadonlySet<string> = new Set([
  "warning",
  "interrupted",
  "loop_detection",
  "turn_limit",
  "tool_repair",
]);

const isRoutineDaemonNotificationSteer = weakMemo((item: ItemModel) => {
  if (
    item.type !== "steering" ||
    item.source === "user" ||
    item.steeringKind === "human-note" ||
    isAgentSteer(item.source)
  ) {
    return false;
  }
  const fragments = steeringNotificationFragments(item.text ?? "");
  if (hasFailedNotification(fragments)) return false;
  return item.steeringKind === "notification" || fragments !== null;
});

function isQuietWakeSystemBoundary(item: ItemModel, turnStatus: string | undefined): boolean {
  if (isErrorEvent(item) || attentionWarningNotice(item) !== null) return true;
  if (item.eventKind === APPROVAL_DECISION_EVENT_KIND) return true;
  if (item.eventKind !== undefined && QUIET_WAKE_BOUNDARY_EVENT_KINDS.has(item.eventKind)) return true;
  if (isHookFailure(item)) return true;
  return hasItemFailure(item) || isActiveItem(item, turnStatus);
}

function isQuietWakeBoundary(entry: ProjectedEntry, turnStatus: string | undefined): boolean {
  if (entry.kind === "intent") return true;
  if (entry.kind === "critical") return !isRoutineDaemonNotificationSteer(entry.item);
  if (entry.kind === "thinking") return entry.live || hasItemFailure(entry.item);
  const item = entry.item;
  switch (item.type) {
    case "reasoning":
      return isActiveItem(item, turnStatus) || hasItemFailure(item);
    case "steering":
      return !isRoutineDaemonNotificationSteer(item);
    case "systemMessage":
      return isQuietWakeSystemBoundary(item, turnStatus);
    default:
      return true;
  }
}

function isEmptyHiddenTurn(turn: ProjectedTurn): boolean {
  return turn.entries.length === 0 && !asTurnError(turn.source.error);
}

function quietWakeEntries(turn: ProjectedTurn): QuietBlock | undefined {
  if (turn.entries.length === 0) return undefined;
  if (asTurnError(turn.source.error) || turn.source.status === "failed" || turn.source.status === "interrupted") {
    return undefined;
  }
  const entries: QuietWakeEntry[] = [];
  let quietCount = 0;
  for (const entry of turn.entries) {
    if (isSuppressedEntry(entry)) continue;
    if (isQuietWakeBoundary(entry, turn.source.status)) return undefined;
    if (entry.kind === "item" && entry.item.type === "systemMessage" && isQuietYield(entry.item)) {
      quietCount += 1;
    }
    entries.push(entry as QuietWakeEntry);
  }
  return quietCount > 0 ? { entries, quietCount } : undefined;
}

type QuietAssemblyPlan =
  | { readonly kind: "turn"; readonly turnIndex: number }
  | {
      readonly kind: "loneQuiet";
      readonly turnIndex: number;
      readonly skippedBefore: readonly number[];
      readonly skippedAfter: readonly number[];
    }
  | {
      readonly kind: "quietGroup";
      readonly turnIndexes: readonly number[];
      readonly skipped: readonly number[];
      readonly trailing: boolean;
    };

/** Plans quiet-wake coalescing once for both action-segment planning and row
 * assembly. Only turns that actually coalesce into a quiet-yield group lose
 * planTurn's content rows; a lone quiet wake renders its own rows normally. */
function planQuietCoalescing(
  turns: readonly ProjectedTurn[],
  quietBlocks: readonly (QuietBlock | undefined)[],
  boundaryIndex: number,
): { readonly plans: readonly QuietAssemblyPlan[]; readonly coalescedTurns: ReadonlySet<number> } {
  const plans: QuietAssemblyPlan[] = [];
  const coalescedTurns = new Set<number>();
  // Empty hidden turns before the boundary wait for the next quiet group.
  let carrySkipped: number[] = [];
  let cursor = 0;
  while (cursor < turns.length) {
    const quiet = quietBlocks[cursor];
    if (quiet === undefined) {
      plans.push({ kind: "turn", turnIndex: cursor });
      cursor += 1;
      continue;
    }
    const blocks = [cursor];
    const skipped = [...carrySkipped];
    carrySkipped = [];
    let end = cursor + 1;
    let lastQuietEnd = cursor + 1;
    let pendingSkipped: number[] = [];
    let trailingBeforeBoundary: number[] = [];
    while (end < turns.length) {
      const candidate = turns[end];
      if (candidate === undefined) break;
      if (quietBlocks[end] === undefined) {
        if (!isEmptyHiddenTurn(candidate)) break;
        pendingSkipped.push(end);
        end += 1;
        continue;
      }
      const lastTurnIndex = blocks.at(-1) ?? cursor;
      if (boundaryIndex > lastTurnIndex && boundaryIndex <= end) {
        trailingBeforeBoundary = pendingSkipped.filter((index) => index < boundaryIndex);
        carrySkipped = pendingSkipped.filter((index) => index >= boundaryIndex);
        lastQuietEnd = end;
        break;
      }
      skipped.push(...pendingSkipped);
      pendingSkipped = [];
      blocks.push(end);
      end += 1;
      lastQuietEnd = end;
    }
    if (blocks.length === 1) {
      plans.push({
        kind: "loneQuiet",
        turnIndex: cursor,
        skippedBefore: skipped,
        skippedAfter: pendingSkipped,
      });
      carrySkipped = [];
      cursor = end;
      continue;
    }
    if (trailingBeforeBoundary.length > 0) skipped.push(...trailingBeforeBoundary);
    for (const index of blocks) coalescedTurns.add(index);
    plans.push({ kind: "quietGroup", turnIndexes: blocks, skipped, trailing: lastQuietEnd === turns.length });
    cursor = lastQuietEnd;
  }
  return { plans, coalescedTurns };
}

// ---- what renders at all ---------------------------------------------------

// The same immutable item participates in grouping, adjacency and row creation.
// Only the content test survives a change to its turn; live and outlined
// thoughts can still need a row even when their content is empty.
const isSuppressedItem = weakMemo((item: ItemModel) =>
  item.type === "reasoning"
    ? joinedReasoningParagraphs(item.reasoningSummaries).length === 0
    : toolRendererFor(item.toolName ?? "").suppress?.(item) === true,
);

/** A tool call (as a plain item or an intent entry) whose descriptor renders
 * nothing (task_list `view`, a malformed non-mutation) neither joins a tool
 * card nor splits one. */
function isSuppressedEntry(entry: ProjectedEntry): boolean {
  if (entry.kind !== "intent" && (entry.kind !== "item" || entry.item.type !== "commandExecution")) return false;
  return isSuppressedItem(entry.item);
}

/** An empty settled reply/thought renders nothing (AgentMessageItem's empty
 * finalize rule, ThinkBlock's removed-empty-thought rule); a live one keeps
 * its placeholder row. */
function isZeroRenderEntry(entry: ProjectedEntry, turnItems: readonly ItemModel[]): boolean {
  // An outlined thought or reply carries a preview or no body at all; its row
  // is the disclosure or hydration target that fetches the body, so it must
  // survive the empty check.
  if (entry.item.bodyOmitted === true) return false;
  if (entry.kind === "thinking") {
    return !entry.live && isSuppressedItem(entry.item);
  }
  if (entry.kind !== "item") return false;
  const item = entry.item;
  if (item.type === "agentMessage") {
    if (item.status === "inProgress") return !item.pendingText || item.pendingText.length === 0;
    return !item.text;
  }
  if (item.type === "reasoning") {
    if (item.status === "inProgress" && isCurrentThought(item, turnItems)) return false;
    return isSuppressedItem(item);
  }
  return false;
}

// ---- tool-card adjacency (TurnBlock.tsx's own rules) -----------------------

type ToolCardMembership = "row" | "suppressed" | "other";

function toolCardMembership(entry: ProjectedEntry | ToolRun): ToolCardMembership {
  if (entry.kind === "run") return "row";
  if (entry.kind === "intent") return isSuppressedEntry(entry) ? "suppressed" : "other";
  if (entry.item.type !== "commandExecution" || htmlDisplayID(entry.item)) return "other";
  return isSuppressedEntry(entry) ? "suppressed" : "row";
}

/** Each laid-out entry's position in its tool card, or undefined for a row that
 * is not a tool row. Computed on the UNFILTERED layout so a suppressed call
 * keeps its neighbours adjacent exactly as TurnBlock lays them out. */
function toolCardPositions(laidOut: readonly (ProjectedEntry | ToolRun)[]): (ToolCardPosition | undefined)[] {
  const positions: (ToolCardPosition | undefined)[] = new Array(laidOut.length).fill(undefined);
  let latest = -1;
  laidOut.forEach((entry, index) => {
    const membership = toolCardMembership(entry);
    if (membership === "suppressed") return;
    if (membership === "other") {
      latest = -1;
      return;
    }
    if (latest === -1) {
      positions[index] = "only";
    } else {
      positions[latest] = positions[latest] === "only" ? "first" : "middle";
      positions[index] = "last";
    }
    latest = index;
  });
  return positions;
}

// ---- turns and entries -----------------------------------------------------

function displayedTurn(turn: ProjectedTurn): TurnModel {
  const source = turn.source;
  const visible = turn.visibleItems;
  const allVisible =
    visible.length === source.items.length && visible.every((item, index) => item === source.items[index]);
  return allVisible ? source : { ...source, items: [...visible] };
}

interface IntentSegment {
  readonly id: string;
  readonly entries: readonly ProjectedEntry[];
  readonly turns: readonly TurnModel[];
  readonly sourceTurnIndexes: readonly number[];
  readonly sourceTurnIds: readonly string[];
  readonly firstTurnIndex: number;
  readonly lastTurnIndex: number;
}

/** A thought joins an action stretch like a call, but is never counted as an
 * action. */
function isActionStretchThought(entry: ProjectedEntry): boolean {
  return entry.kind !== "intent" && entry.item.type === "reasoning";
}

function isActionStretchEntry(entry: ProjectedEntry, tools: boolean): boolean {
  return (
    (tools && isToolStep(entry) && !toolCallFailed(entry.item)) ||
    entry.kind === "intent" ||
    isActionStretchThought(entry) ||
    isSystemStep(entry)
  );
}

/** A stretch member that renders nothing: an empty settled thought, or a call
 * its descriptor suppresses (task_list `view`, a malformed non-mutation). */
function isIgnoredStretchEntry(entry: ProjectedEntry, turnItems: readonly ItemModel[]): boolean {
  return isSuppressedEntry(entry) || (isActionStretchThought(entry) && isZeroRenderEntry(entry, turnItems));
}

/**
 * Records a contiguous intent run's segments. A run is one intentGroup row,
 * except where it must break: at a turn carrying a failure (the same split
 * TurnBlock already makes), at a turn that is not adjacent (a visible turn
 * between them breaks the run), where a coalesced quiet-wake turn would
 * discard the group row, and at the seen-divider boundary turn - a group
 * spanning the divider would leave the divider with no exact chronological
 * slot.
 *
 * A run holds calls and the thoughts among them (matching iPhone's action
 * groups), but only a run with at least one call becomes a group: thoughts
 * with no call in their stretch stay rows of their own, and a thought that
 * renders nothing or a suppressed call neither joins nor breaks a stretch.
 */
function intentSegments(
  tools: boolean,
  projection: TranscriptProjection,
  displayedTurns: readonly TurnModel[],
  boundaryIndex: number,
  coalescedQuietTurns: ReadonlySet<number>,
): {
  segmentByEntry: ReadonlyMap<ProjectedEntry, IntentSegment>;
  spannedTurnIndexes: ReadonlySet<number>;
  segmentEnds: ReadonlySet<number>;
} {
  const flat = projection.turns.flatMap((turn, turnIndex) => turn.entries.map((entry) => ({ entry, turnIndex, turn })));
  // Tool folding and quiet-wake grouping retain the projection's entry objects.
  const segmentByEntry = new Map<ProjectedEntry, IntentSegment>();
  const spannedTurnIndexes = new Set<number>();
  const segmentEnds = new Set<number>();
  const displayedFor = (item: (typeof flat)[number]) => displayedTurns[item.turnIndex] ?? displayedTurn(item.turn);

  const shouldSplit = (previous: number, current: number): boolean => {
    if (current <= previous) return false;
    if (boundaryIndex > previous && boundaryIndex <= current) return true;
    // A turn carrying a failure never shares a run with its neighbors: its
    // rendered end cap has to sit between them.
    const previousTurn = projection.turns[previous];
    const currentTurn = projection.turns[current];
    if (previousTurn !== undefined && asTurnError(previousTurn.source.error)) return true;
    if (currentTurn !== undefined && asTurnError(currentTurn.source.error)) return true;
    // A coalesced quiet-wake turn's rows are replaced by its quiet-yield
    // group. A thought before its yield can still join a preceding action
    // group whose row was emitted earlier, but a segment may not start in the
    // discarded turn and continue into later content.
    if (coalescedQuietTurns.has(previous)) return true;
    for (let mid = previous + 1; mid < current; mid += 1) {
      const middle = projection.turns[mid];
      if (middle === undefined || !isEmptyHiddenTurn(middle)) return true;
    }
    return false;
  };

  let cursor = 0;
  while (cursor < flat.length) {
    const first = flat[cursor];
    if (first === undefined || !isActionStretchEntry(first.entry, tools)) {
      cursor += 1;
      continue;
    }
    let end = cursor + 1;
    while (end < flat.length) {
      const next = flat[end];
      if (next === undefined || !isActionStretchEntry(next.entry, tools)) break;
      end += 1;
    }

    let members: (typeof flat)[number][] = [];
    let hasAction = false;
    const addSegment = () => {
      const run = members;
      const runHasAction = hasAction;
      members = [];
      hasAction = false;
      if (!runHasAction || run.length === 0) return;
      const firstMember = run[0];
      if (firstMember === undefined) return;
      const entries: ProjectedEntry[] = [];
      const turns: TurnModel[] = [];
      const sourceTurnIndexes: number[] = [];
      let previousTurnIndex = -1;
      for (const item of run) {
        entries.push(item.entry);
        turns.push(displayedFor(item));
        if (item.turnIndex !== previousTurnIndex) {
          sourceTurnIndexes.push(item.turnIndex);
          previousTurnIndex = item.turnIndex;
        }
      }
      const { firstAction } = actionGroupFacts(entries);
      if (firstAction === undefined) return;
      const lastMember = run.at(-1);
      const segment: IntentSegment = {
        id: intentGroupId(isToolStep(firstAction) ? stableEntryKey(firstAction) : firstAction.id),
        entries,
        turns,
        sourceTurnIndexes,
        sourceTurnIds: sourceTurnIndexes.map((turnIndex) => projection.turns[turnIndex]?.id ?? ""),
        firstTurnIndex: firstMember.turnIndex,
        lastTurnIndex: lastMember?.turnIndex ?? firstMember.turnIndex,
      };
      for (let span = segment.firstTurnIndex + 1; span < segment.lastTurnIndex; span += 1) {
        spannedTurnIndexes.add(span);
      }
      if (segment.firstTurnIndex !== segment.lastTurnIndex) {
        segmentEnds.add(segment.firstTurnIndex);
        segmentEnds.add(segment.lastTurnIndex);
      }
      for (const entry of entries) segmentByEntry.set(entry, segment);
    };
    for (let index = cursor; index < end; index += 1) {
      const current = flat[index];
      if (current === undefined) continue;
      const previous = flat[index - 1];
      if (index > cursor && previous !== undefined && shouldSplit(previous.turnIndex, current.turnIndex)) addSegment();
      if (!isIgnoredStretchEntry(current.entry, displayedFor(current).items)) {
        if (current.entry.kind === "intent" || isToolStep(current.entry)) hasAction = true;
        members.push(current);
      }
    }
    addSegment();
    cursor = end;
  }
  return { segmentByEntry, spannedTurnIndexes, segmentEnds };
}

// ---- per-turn blocks -------------------------------------------------------

interface TurnBlockPlan {
  readonly turnIndex: number;
  readonly turn: ProjectedTurn;
  readonly displayed: TurnModel;
  readonly quiet?: QuietBlock;
  readonly content: readonly TranscriptBodyRow[];
  readonly footer?: TranscriptTurnFooterRow;
}

function planTurn(
  projection: TranscriptProjection,
  turn: ProjectedTurn,
  turnIndex: number,
  displayed: TurnModel,
  quiet: QuietBlock | undefined,
  segmentByEntry: ReadonlyMap<ProjectedEntry, IntentSegment>,
  spannedTurnIndexes: ReadonlySet<number>,
): TurnBlockPlan {
  const laidOut = foldTurnEntries(turn, segmentByEntry);
  const positions = toolCardPositions(laidOut);
  const content: TranscriptBodyRow[] = [];
  const entriesByItemId = new Map<string, ItemBearingEntry>();
  for (const entry of turn.entries) {
    if (entry.kind !== "intent") entriesByItemId.set(entry.item.id, entry);
  }

  for (let index = 0; index < laidOut.length; index += 1) {
    const laid = laidOut[index];
    if (laid === undefined) continue;
    const position = positions[index];
    if (laid.kind === "run") {
      content.push({
        kind: "toolRun",
        id: laid.id,
        turn: displayed,
        sourceTurnIndex: turnIndex,
        run: laid,
        ...(position === undefined ? {} : { toolCardPosition: position }),
      });
      continue;
    }
    // A system divider outside a longer run still uses the step disclosure.
    const segment =
      segmentByEntry.get(laid) ??
      (isSystemStep(laid)
        ? {
            id: intentGroupId(laid.id),
            entries: [laid],
            turns: [displayed],
            sourceTurnIndexes: [turnIndex],
            sourceTurnIds: [turn.id],
          }
        : undefined);
    if (segment !== undefined) {
      if (segment.entries[0] === laid) {
        content.push({
          kind: "intentGroup",
          id: segment.id,
          turn: displayed,
          entries: segment.entries,
          turns: segment.turns,
          sourceTurnIndex: turnIndex,
          sourceTurnIndexes: segment.sourceTurnIndexes,
          sourceTurnIds: segment.sourceTurnIds,
        });
      }
      continue;
    }
    if (laid.kind === "intent") continue;
    if (isSuppressedEntry(laid) || isZeroRenderEntry(laid, displayed.items)) continue;
    if (laid.item.type === "systemMessage") {
      // SystemNoticeItem groups over the turn it is handed, and TurnBlock hands
      // it `shownTurn` (visibleItems only), so a hidden notice can neither join
      // nor break a visible notice's run.
      const run = systemRunFor(displayed.items, laid.item.id);
      if (run !== undefined && shouldGroup(run)) {
        if (!run.isFirst) continue;
        content.push(systemGroupRow(laid, run, displayed, turnIndex, entriesByItemId));
        continue;
      }
    }
    content.push({
      kind: "item",
      id: stableEntryKey(laid),
      turn: displayed,
      sourceTurnIndex: turnIndex,
      entry: laid,
      item: laid.item,
      ...(position === undefined ? {} : { toolCardPosition: position }),
    });
  }

  const failure = asTurnError(turn.source.error);
  let last: ProjectedEntry | ToolRun | undefined;
  for (let index = laidOut.length - 1; index >= 0; index -= 1) {
    const candidate = laidOut[index];
    if (candidate === undefined) continue;
    if (candidate.kind !== "run" && isIgnoredStretchEntry(candidate, displayed.items)) continue;
    last = candidate;
    break;
  }
  const lastSegment = last !== undefined && last.kind !== "run" ? segmentByEntry.get(last) : undefined;
  const spansIgnoredTurn = content.length === 0 && spannedTurnIndexes.has(turnIndex);
  // A turn whose entire content continues into a later turn's intent run keeps
  // no separator of its own: the run's last turn carries it once, at the end.
  const separatorSuppressed =
    spansIgnoredTurn || (lastSegment !== undefined && lastSegment.lastTurnIndex !== turnIndex);
  // A separator renders nothing while none of its metadata is enabled or the
  // turn carries none of it, so no footer row is reserved for it. A failure
  // still needs its footer for the end cap.
  const showTurnSeparator = !separatorSuppressed && hasVisibleTurnMeta(displayed, projection.metadata);
  const footer: TranscriptTurnFooterRow | undefined =
    showTurnSeparator || failure !== undefined
      ? {
          kind: "turnFooter",
          id: `turn-footer:${turn.id}`,
          turn: displayed,
          sourceTurnIndex: turnIndex,
          showTurnSeparator,
          showFailureEndCap: failure !== undefined,
        }
      : undefined;
  return { turnIndex, turn, displayed, ...(quiet === undefined ? {} : { quiet }), content, footer };
}

function systemGroupRow(
  leader: ItemBearingEntry,
  run: SystemRun,
  displayed: TurnModel,
  turnIndex: number,
  entriesByItemId: ReadonlyMap<string, ItemBearingEntry>,
): TranscriptSystemGroupRow {
  const entries: ItemBearingEntry[] = [];
  for (const item of run.items) {
    const entry = entriesByItemId.get(item.id);
    if (entry !== undefined) entries.push(entry);
  }
  const disclosureKey = stableEntryKey(leader);
  return {
    kind: "systemGroup",
    id: `system-group:${disclosureKey}`,
    turn: displayed,
    sourceTurnIndex: turnIndex,
    items: run.items,
    entries,
    disclosureKey,
  };
}

// ---- quiet-yield coalescing ------------------------------------------------

function quietGroupRow(
  blocks: readonly TurnBlockPlan[],
  skipped: readonly TurnBlockPlan[],
  trailing: boolean,
  segmentByEntry: ReadonlyMap<ProjectedEntry, IntentSegment>,
): TranscriptQuietYieldGroupRow {
  const firstBlock = blocks[0];
  if (firstBlock === undefined) throw new Error("quiet-yield group built with no turns");
  const entries: QuietWakeEntry[] = [];
  const turns: ProjectedTurn[] = [];
  for (const block of blocks) {
    for (const entry of block.quiet?.entries ?? []) {
      if (isActionStretchThought(entry) && segmentByEntry.has(entry)) continue;
      entries.push(entry);
      turns.push(block.turn);
    }
  }
  const quietCount = blocks.reduce((total, block) => total + (block.quiet?.quietCount ?? 0), 0);
  const firstEntry = entries[0];
  if (firstEntry === undefined) throw new Error("quiet-yield group built with no entries");
  const lastTurn = blocks.at(-1)?.turn.source;
  const sourceTurnIds = [...blocks.map((block) => block.turn.id), ...skipped.map((block) => block.turn.id)];
  const sourceTurnIndexes = [...blocks.map((block) => block.turnIndex), ...skipped.map((block) => block.turnIndex)];
  return {
    kind: "quietYieldGroup",
    id: quietYieldGroupId(stableEntryKey(firstEntry)),
    turn: firstBlock.displayed,
    entries,
    turns,
    quietCount,
    sourceTurnIndex: firstBlock.turnIndex,
    sourceTurnIndexes,
    sourceTurnIds,
    // Only the transcript's last group carries a trailing separator; a group
    // followed by more content leaves the separator to that content.
    ...(trailing && lastTurn !== undefined ? { separatorTurn: lastTurn } : {}),
  };
}

// ---- row assembly ----------------------------------------------------------

interface RowTurnSource {
  readonly turnIds: readonly string[];
  readonly turnIndexes: readonly number[];
}

/** One row's source turn ownership. Intent and quiet-yield groups span several
 * turns; every other row belongs to the one turn it carries. */
function rowTurnSource(row: TranscriptBodyRow): RowTurnSource {
  switch (row.kind) {
    case "intentGroup":
    case "quietYieldGroup":
      return { turnIds: row.sourceTurnIds, turnIndexes: row.sourceTurnIndexes };
    case "seenDivider":
      return { turnIds: [], turnIndexes: [] };
    default:
      return { turnIds: [row.turn.id], turnIndexes: [row.sourceTurnIndex] };
  }
}

function rowTurnIds(row: TranscriptBodyRow): readonly string[] {
  return rowTurnSource(row).turnIds;
}

function rowTurnIndexes(row: TranscriptBodyRow): readonly number[] {
  return rowTurnSource(row).turnIndexes;
}

function isUserMessageRow(row: TranscriptBodyRow): boolean {
  return row.kind === "item" && row.item.type === "userMessage";
}

function rowMinTurnIndex(row: TranscriptBodyRow): number {
  const indexes = rowTurnIndexes(row);
  return indexes.length === 0 ? Number.POSITIVE_INFINITY : Math.min(...indexes);
}

/**
 * The seen divider's insertion point: before the boundary turn's first
 * non-user row; failing that, after its last user row (before the turn
 * footer); failing that, at the turn's chronological boundary before the
 * next turn's first row. This matches TurnBlock's own placement rule - the
 * divider follows the messages that opened the turn.
 */
function seenDividerInsertionIndex(rows: readonly TranscriptBodyRow[], boundaryIndex: number): number {
  const belongs = (row: TranscriptBodyRow) => rowTurnIndexes(row).includes(boundaryIndex);
  const firstNonUser = rows.findIndex((row) => belongs(row) && !isUserMessageRow(row));
  if (firstNonUser >= 0) return firstNonUser;
  let lastUser = -1;
  rows.forEach((row, index) => {
    if (belongs(row) && isUserMessageRow(row)) lastUser = index;
  });
  if (lastUser >= 0) return lastUser + 1;
  const next = rows.findIndex((row) => rowMinTurnIndex(row) > boundaryIndex);
  return next >= 0 ? next : rows.length;
}

// ---- planner reuse ---------------------------------------------------------

function sameMetadata(left: TranscriptMetadataVisibility, right: TranscriptMetadataVisibility): boolean {
  return (
    left.roundTimings === right.roundTimings &&
    left.tokenCounts === right.tokenCounts &&
    left.estimatedCost === right.estimatedCost &&
    left.systemEvents === right.systemEvents &&
    left.promptEvents === right.promptEvents &&
    left.hookExits === right.hookExits
  );
}

function planTranscriptRows(
  tools: boolean,
  projection: TranscriptProjection,
  showSeenDividerTurnId: string | undefined,
  previousBlocks?: readonly (TurnBlockPlan | undefined)[],
): { readonly rows: readonly TranscriptBodyRow[]; readonly blocks: readonly (TurnBlockPlan | undefined)[] } {
  const boundaryIndex =
    showSeenDividerTurnId === undefined ? -1 : projection.turns.findIndex((turn) => turn.id === showSeenDividerTurnId);
  const displayedTurns: TurnModel[] = [];
  const quietBlocks: (QuietBlock | undefined)[] = [];
  const blocks = projection.turns.map((turn, turnIndex) => {
    const cached = previousBlocks?.[turnIndex];
    const matched = cached?.turn === turn ? cached : undefined;
    displayedTurns.push(matched?.displayed ?? displayedTurn(turn));
    quietBlocks.push(matched ? matched.quiet : quietWakeEntries(turn));
    return matched;
  });
  const { plans: quietPlans, coalescedTurns } = planQuietCoalescing(projection.turns, quietBlocks, boundaryIndex);
  const { segmentByEntry, spannedTurnIndexes, segmentEnds } = intentSegments(
    tools,
    projection,
    displayedTurns,
    boundaryIndex,
    coalescedTurns,
  );
  // A cross-turn segment can change either neighbor's content or suppress a
  // separator between them. Replan all its turns and retain none of them.
  projection.turns.forEach((turn, turnIndex) => {
    if (blocks[turnIndex] && !segmentEnds.has(turnIndex) && !spannedTurnIndexes.has(turnIndex)) return;
    blocks[turnIndex] = planTurn(
      projection,
      turn,
      turnIndex,
      displayedTurns[turnIndex] ?? displayedTurn(turn),
      quietBlocks[turnIndex],
      segmentByEntry,
      spannedTurnIndexes,
    );
  });

  const rows: TranscriptBodyRow[] = [];
  const pushTurnBlock = (turnIndex: number) => {
    const block = blocks[turnIndex];
    if (block === undefined) return;
    rows.push(...block.content);
    if (block.footer !== undefined) rows.push(block.footer);
  };
  for (const plan of quietPlans) {
    switch (plan.kind) {
      case "turn":
        pushTurnBlock(plan.turnIndex);
        break;
      case "loneQuiet":
        for (const index of plan.skippedBefore) pushTurnBlock(index);
        pushTurnBlock(plan.turnIndex);
        for (const index of plan.skippedAfter) pushTurnBlock(index);
        break;
      case "quietGroup": {
        const groupBlocks = plan.turnIndexes.flatMap((index) => {
          const block = blocks[index];
          return block === undefined ? [] : [block];
        });
        const skippedBlocks = plan.skipped.flatMap((index) => {
          const block = blocks[index];
          return block === undefined ? [] : [block];
        });
        rows.push(quietGroupRow(groupBlocks, skippedBlocks, plan.trailing, segmentByEntry));
        break;
      }
    }
  }

  if (boundaryIndex >= 0) {
    const divider: TranscriptSeenDividerRow = {
      kind: "seenDivider",
      id: `seen-divider:${showSeenDividerTurnId ?? ""}`,
      turnId: showSeenDividerTurnId ?? "",
    };
    const insertion = seenDividerInsertionIndex(rows, boundaryIndex);
    rows.splice(insertion, 0, divider);
  }

  for (const turnIndex of segmentEnds) blocks[turnIndex] = undefined;
  for (const turnIndex of spannedTurnIndexes) blocks[turnIndex] = undefined;
  return { rows, blocks };
}

/** One stateful row planner per transcript surface. It keeps its last
 * projection's independent turn blocks; a pane that renders a different thread
 * must not share it. */
export function createTranscriptRowPlanner(): typeof transcriptRowsForProjection {
  let previousBlocks: readonly (TurnBlockPlan | undefined)[] | undefined;
  let previousMetadata: TranscriptMetadataVisibility | undefined;
  let previousTools = false;
  return (projection, showSeenDividerTurnId, config) => {
    const tools = config?.content.kind === "preset" && config.content.level === "tools";
    const metadataMatches = previousMetadata !== undefined && sameMetadata(previousMetadata, projection.metadata);
    const planned = planTranscriptRows(
      tools,
      projection,
      showSeenDividerTurnId,
      metadataMatches && previousTools === tools ? previousBlocks : undefined,
    );
    previousTools = tools;
    previousBlocks = planned.blocks;
    previousMetadata = projection.metadata;
    return planned.rows;
  };
}

export function transcriptRowsForProjection(
  projection: TranscriptProjection,
  showSeenDividerTurnId?: string,
  config?: TranscriptDisplayConfigV1,
): readonly TranscriptBodyRow[] {
  const tools = config?.content.kind === "preset" && config.content.level === "tools";
  return planTranscriptRows(tools, projection, showSeenDividerTurnId).rows;
}

// ---- anchors, disclosure ids, and turn indexes -----------------------------

function itemAnchorEntry(row: TranscriptItemRow, index: number): TranscriptAnchorEntry {
  return {
    id: stableEntryKey(row.entry),
    sourceIndex: row.entry.sourceIndex,
    index,
    isMessage: row.entry.kind === "item" && row.entry.isMessage,
    sourceItemId: sourceItemIdFor(row.entry),
  };
}

function anchorEntriesForRow(row: TranscriptBodyRow, index: number): TranscriptAnchorEntry[] {
  switch (row.kind) {
    case "item":
      return [itemAnchorEntry(row, index)];
    case "toolRun": {
      const first = row.run.entries[0];
      if (first === undefined) return [];
      return [
        {
          id: row.run.id,
          sourceIndex: first.sourceIndex,
          index,
          isMessage: false,
          sourceItemId: sourceItemIdFor(first),
          members: toolRunMemberAliases(row.run),
        },
      ];
    }
    case "intentGroup":
    case "quietYieldGroup":
      return row.entries.map((entry) => ({
        id: stableEntryKey(entry),
        sourceIndex: entry.sourceIndex,
        index,
        isMessage: false,
        sourceItemId: sourceItemIdFor(entry),
        rowKey: row.id,
      }));
    case "systemGroup": {
      // The group's wrapper carries the leader's key, and every mounted
      // notice carries its own member id. Registering both lets a capture on
      // a notice follow the same member when a prepend changes the leader,
      // while the row key names the group's leader for the virtual list.
      const leader = row.entries[0];
      if (leader === undefined) return [];
      const group: TranscriptAnchorEntry = {
        id: row.disclosureKey,
        sourceIndex: leader.sourceIndex,
        index,
        isMessage: false,
        sourceItemId: sourceItemIdFor(leader),
        members: [
          ...row.entries.map((entry) => `system-group-member:${stableEntryKey(entry)}`),
          ...row.entries.map((entry) => stableEntryKey(entry)),
        ],
        rowKey: row.id,
      };
      return [
        group,
        ...row.entries.map(
          (entry): TranscriptAnchorEntry => ({
            id: `system-group-member:${stableEntryKey(entry)}`,
            sourceIndex: entry.sourceIndex,
            index,
            isMessage: false,
            sourceItemId: sourceItemIdFor(entry),
            rowKey: row.id,
          }),
        ),
      ];
    }
    default:
      return [];
  }
}

export function transcriptAnchorEntriesForRows(rows: readonly TranscriptBodyRow[]): readonly TranscriptAnchorEntry[] {
  return rows.flatMap(anchorEntriesForRow);
}

function sameItemAnchorEntry(left: TranscriptAnchorEntry, right: TranscriptAnchorEntry): boolean {
  return (
    left.id === right.id &&
    left.sourceIndex === right.sourceIndex &&
    left.index === right.index &&
    left.isMessage === right.isMessage &&
    left.sourceItemId === right.sourceItemId
  );
}

function sameOrderedEntries(previous: readonly ProjectedEntry[], current: readonly ProjectedEntry[]): boolean {
  return (
    previous === current ||
    (previous.length === current.length && previous.every((entry, index) => entry === current[index]))
  );
}

function sameAnchorInputs(previousRow: TranscriptBodyRow, row: TranscriptBodyRow, index: number): boolean {
  switch (previousRow.kind) {
    case "item":
      return (
        row.kind === "item" && sameItemAnchorEntry(itemAnchorEntry(previousRow, index), itemAnchorEntry(row, index))
      );
    case "toolRun":
      return (
        row.kind === "toolRun" &&
        previousRow.run.id === row.run.id &&
        sameOrderedEntries(previousRow.run.entries, row.run.entries)
      );
    case "intentGroup":
    case "quietYieldGroup":
      return (
        row.kind === previousRow.kind &&
        previousRow.id === row.id &&
        sameOrderedEntries(previousRow.entries, row.entries)
      );
    case "systemGroup":
      return (
        row.kind === "systemGroup" &&
        previousRow.id === row.id &&
        previousRow.disclosureKey === row.disclosureKey &&
        sameOrderedEntries(previousRow.entries, row.entries)
      );
    case "turnFooter":
    case "seenDivider":
      return row.kind === previousRow.kind;
  }
}

// Each pane retains only its latest rows. Unchanged rows need no field reads;
// a rewrapped group can reuse its anchors if the key and ordered members agree.
export function createTranscriptAnchorPlanner(): typeof transcriptAnchorEntriesForRows {
  let previous: { rows: readonly TranscriptBodyRow[]; anchors: readonly TranscriptAnchorEntry[] } | undefined;
  return (rows) => {
    const last = previous;
    if (rows === last?.rows) return last.anchors;
    if (
      last &&
      rows.length === last.rows.length &&
      rows.every((row, index) => {
        const prior = last.rows[index];
        return row === prior || (prior !== undefined && sameAnchorInputs(prior, row, index));
      })
    ) {
      last.rows = rows;
      return last.anchors;
    }
    previous = { rows, anchors: transcriptAnchorEntriesForRows(rows) };
    return previous.anchors;
  };
}

function disclosureIdsForEntry(entry: ProjectedEntry): string[] {
  const ids = [stableEntryKey(entry), entry.item.id];
  if (entry.item.type === "commandExecution") ids.push(`summary:${entry.item.id}`);
  return ids;
}

/**
 * The disclosure ids the rendered rows actually own. Full-view's
 * explicit-close baseline resets these, so each row contributes every id its
 * renderers key a disclosure by: the immutable recorded identity, the item id
 * a tool body and its summary use, and the keys of a folded run's members.
 * A stale `round:<id>:<type>` key reaches no rendered row after a prepend.
 */
export function transcriptEligibleDisclosureIdsForRows(
  rows: readonly TranscriptBodyRow[],
  projection: TranscriptProjection,
): readonly string[] {
  const eligible = new Set(projection.eligibleDisclosureIds);
  const ids: string[] = [];
  const seen = new Set<string>();
  const push = (id: string) => {
    if (seen.has(id)) return;
    seen.add(id);
    ids.push(id);
  };
  const pushEntry = (entry: ProjectedEntry) => {
    for (const id of disclosureIdsForEntry(entry)) push(id);
  };
  for (const row of rows) {
    switch (row.kind) {
      case "item": {
        const entry = row.entry;
        if (!eligible.has(entryDisplayKey(entry))) break;
        pushEntry(entry);
        break;
      }
      case "toolRun": {
        if (!row.run.entries.some((entry) => eligible.has(entryDisplayKey(entry)))) break;
        push(row.run.id);
        for (const entry of row.run.entries) {
          if (eligible.has(entryDisplayKey(entry))) pushEntry(entry);
        }
        break;
      }
      case "systemGroup": {
        const leader = row.entries[0];
        if (leader === undefined || !eligible.has(entryDisplayKey(leader))) break;
        push(row.disclosureKey);
        for (const entry of row.entries) {
          if (eligible.has(entryDisplayKey(entry))) pushEntry(entry);
        }
        break;
      }
      case "quietYieldGroup": {
        // The group mounts its members inside its own disclosure, which opts
        // out of every baseline, so its members join Full's open baseline
        // through the id list below rather than through this inventory.
        break;
      }
      default:
        break;
    }
  }
  return ids;
}

/**
 * Full also opens isolated steering disclosures and the members of a
 * quiet-yield group, whose disclosures sit inside a group that opts out of
 * every baseline. They belong to the open baseline only. Leaving Full
 * establishes the closed baseline over the inventory, and a thought whose own
 * preset keeps it open (Custom with "Thinking open by default") must not be
 * shut by that.
 */
export function transcriptFullBaselineDisclosureIdsForRows(
  rows: readonly TranscriptBodyRow[],
  projection: TranscriptProjection,
): readonly string[] {
  const eligible = new Set(projection.eligibleDisclosureIds);
  const ids: string[] = [];
  const seen = new Set<string>();
  const pushEntry = (entry: ProjectedEntry) => {
    for (const id of disclosureIdsForEntry(entry)) {
      if (seen.has(id)) continue;
      seen.add(id);
      ids.push(id);
    }
  };
  for (const row of rows) {
    // Isolated steering keeps its Intent disclosure when switching to Full.
    if (row.kind === "intentGroup" && row.entries.length === 1 && row.entries.some(isSystemStep)) {
      ids.push(row.id);
    }
    if (row.kind !== "quietYieldGroup") continue;
    for (const entry of row.entries) {
      if (eligible.has(entryDisplayKey(entry))) pushEntry(entry);
    }
  }
  return ids;
}

export function transcriptSourceTurnRowIndexesForRows(rows: readonly TranscriptBodyRow[]): ReadonlyMap<string, number> {
  const indexes = new Map<string, number>();
  rows.forEach((row, index) => {
    for (const turnId of rowTurnIds(row)) indexes.set(turnId, index);
  });
  return indexes;
}

export function transcriptFirstRowIndexForTurn(rows: readonly TranscriptBodyRow[], turnId: string): number {
  return rows.findIndex((row) => rowTurnIds(row).includes(turnId));
}

export function transcriptSeenDividerRowIndex(rows: readonly TranscriptBodyRow[], turnId: string | undefined): number {
  if (turnId === undefined) return -1;
  return rows.findIndex((row) => row.kind === "seenDivider" && row.turnId === turnId);
}
