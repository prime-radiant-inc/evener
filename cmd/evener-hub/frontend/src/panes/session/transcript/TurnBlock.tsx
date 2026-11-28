// TurnBlock is the turn skeleton VirtualList windows over: it renders one
// turn's items, in wire order, each through the item-renderer registry
// (types.ts's itemRendererFor - a raw fallback for every type without a
// dedicated renderer yet). The side-effect import below registers
// ToolCallItem for "commandExecution" items the moment TurnBlock itself is
// ever imported, regardless of what else the app happens to have loaded -
// the real SessionPane composition must never depend on import ORDER to
// get tool calls rendered correctly.

import type {
  ItemModel,
  ProjectedEntry,
  ProjectedTurn,
  ThreadModel,
  TranscriptDisplayConfigV1,
  TurnModel,
} from "@evener/appwire-client";
import { displayTurnStatus, entryDisplayKey, isQuietYield, scopedDisclosureId } from "@evener/appwire-client";
import type { ReactNode } from "react";
import {
  disclosureScopeForSession,
  expandDetailsByDefault,
  type TranscriptRenderContextValue,
  useTranscriptRenderContext,
} from "../../../transcriptDisplay/renderContext";
import "./tools";
import surfaceStyles from "../../../styles/surface.module.css";
import { Disclosure } from "../../../widgets";
import { disclosureDefault, isDisclosureOpen } from "../../../widgets/disclosure/disclosureStore";
import { requireClass } from "../../../widgets/internal/requireClass";
import transcriptStyles from "../session.module.css";
import { SeenDivider } from "./flow/SeenDivider";
import { rowRoleFor } from "./layoutRoles";
import { TurnSeparator } from "./messages";
import { SystemNoticeGroup } from "./messages/SystemNoticeItem";
import { stableEntryKey } from "./stableEntryKey";
import { ToolCallItem } from "./ToolCallItem";
import { ToolRunGroup } from "./ToolRunGroup";
import { TurnFailureEndCap } from "./TurnFailureEndCap";
import { toolRendererFor } from "./toolRenderers";
import { foldTurnEntries, intentGroupId, intentRunAt, type ToolRun } from "./toolRuns";
import type {
  TranscriptIntentGroupRow,
  TranscriptItemRow,
  TranscriptQuietYieldGroupRow,
  TranscriptSeenDividerRow,
  TranscriptSystemGroupRow,
  TranscriptToolRunRow,
  TranscriptTurnFooterRow,
} from "./transcriptRows";
import styles from "./turnblock.module.css";
import { asTurnError } from "./turnFailure";
import { itemRendererFor, threadFingerprintForItem } from "./types";

export interface TurnBlockProps {
  turn: ProjectedTurn | TurnModel;
  // The owning session's ref, threaded from Session.tsx so the turn-failure
  // end-cap can wire its recovery action (re-issue the turn). Optional: the
  // diagnostic renders without it, only the recovery button is withheld until
  // Session.tsx passes it down.
  sessionRef?: string;
  // The transcript-wide set of exchange-opening agent item ids, threaded from
  // Session.tsx so item renderers can know whether to show an eyebrow.
  exchangeOpeners?: ReadonlySet<string>;
  // The transcript-wide set of exchange-closing agent item ids (the last
  // text-bearing agentMessage before the next userMessage or transcript
  // end), threaded from Session.tsx so the terminal message can carry its
  // own treatment.
  exchangeClosers?: ReadonlySet<string>;
  // The session's short model/provider label, threaded from Session.tsx.
  agentLabel?: string;
  // Renders the "you left off here" marker (SeenDivider, kata g2ez) above
  // this turn's content. Session.tsx sets this on whichever single turn
  // useSeenDivider.ts names as the boundary - defaults false so every
  // other turn is unaffected.
  showSeenDivider?: boolean;
  // VirtualList windows whole turns while scroll coordination anchors at
  // projected-entry granularity. The projector supplies each entry's stable
  // source index; this is the row index that contains it.
  viewAnchorIndex?: number;
  /** Suppressed on a fragment that precedes a cross-turn intent group. */
  showTurnSeparator?: boolean;
  renderContext?: TranscriptRenderContextValue;
  thread?: ThreadModel;
}

const CLASS = {
  turn: requireClass(styles.turn, "turnblock.module.css", "turn"),
  runContent: requireClass(styles.runContent, "turnblock.module.css", "runContent"),
  quietYieldGroupBody: requireClass(styles.quietYieldGroupBody, "turnblock.module.css", "quietYieldGroupBody"),
};

// Only the ends of a tool run add space between calls and surrounding prose.
const TOOL_RUN_SEGMENT = `${CLASS.runContent} ${requireClass(surfaceStyles.toolRunSegment, "surface.module.css", "toolRunSegment")}`;

// isItemLive is the per-item liveness signal every item renderer receives
// as `live` (ItemRenderProps.live): wire-accurate against the
// item/started -> item/completed status transition ("inProgress" ->
// "completed"/"failed"/...; reducer.ts's wireItemToModel carries the wire
// item's own `status` straight through). Exported for direct testing.
//
// Known wire gap this deliberately does NOT work around: a reasoning item
// never receives a live item/completed at all (no notification case emits
// one - only a full turn/completed settles it), so it reads as "live" for
// the whole rest of the turn once started. That's a per-type liveness
// nuance for T2's think-block renderer to address if needed; this generic
// signal stays a direct, honest reflection of the wire's own status field.
export function isItemLive(item: ItemModel): boolean {
  return item.status === "inProgress";
}

export function projectedEntryAnchor(
  entry: ProjectedEntry,
  viewAnchorIndex: number | undefined,
  id: string = stableEntryKey(entry),
) {
  if (viewAnchorIndex === undefined) return undefined;
  return {
    // The immutable recorded identity, matching the row id, its disclosure
    // and its Find hit: a streamed reply keeps its anchor when history
    // records its round and when an older reply takes the round's key.
    "data-view-anchor-id": id,
    "data-view-anchor-index": viewAnchorIndex,
    "data-view-anchor-source-index": entry.sourceIndex,
    "data-view-anchor-turn-id": entry.turnId,
    "data-view-anchor-message": entry.kind === "item" && entry.isMessage,
  } as const;
}

// A folded run stands in for its entries in the anchor list too: it borrows
// the first folded entry's turn and source index, under the run's own id, so
// no two anchors can ever claim the same id when the run is open.
function runAnchorFor(run: ToolRun, viewAnchorIndex: number | undefined) {
  const first = run.entries[0];
  if (!first) return undefined;
  const anchor = projectedEntryAnchor(first, viewAnchorIndex, run.id);
  if (!anchor) return undefined;
  // The ids this anchor stands in for, so a scroll position or focus
  // captured on the second or third call (useTranscriptScroll) still finds
  // its way back to the run once the calls have folded.
  return { ...anchor, "data-view-anchor-members": run.entries.map((entry) => stableEntryKey(entry)).join(",") };
}

// A closed intent group mounts none of its entries, so the group itself
// stands in for them: its first entry's anchor, listing every entry it holds.
// Open, each entry carries its own anchor instead.
function closedIntentGroupAnchorFor(
  entries: readonly Extract<ProjectedEntry, { kind: "intent" }>[],
  viewAnchorIndex: number | undefined,
) {
  const first = entries[0];
  if (!first) return undefined;
  const anchor = projectedEntryAnchor(first, viewAnchorIndex);
  if (!anchor) return undefined;
  return { ...anchor, "data-view-anchor-members": entries.map((entry) => stableEntryKey(entry)).join(",") };
}

/** Whether an intent group starts expanded with nothing recorded. ProjectedIntentGroup
 * and the height estimator's disclosure default read the same rule. */
export function intentGroupDefaultOpen(config: TranscriptDisplayConfigV1, scope: string, identity: string): boolean {
  const namedIntent = config.content.kind === "preset" && config.content.level === "intent";
  return namedIntent || expandDetailsByDefault(config) || disclosureDefault(scope, identity, false);
}

export interface ProjectedIntentGroupProps {
  entries: readonly Extract<ProjectedEntry, { kind: "intent" }>[];
  rowId?: string;
  sourceTurnIds?: readonly string[];
  separatorTurn?: TurnModel;
  viewAnchorIndex?: number;
  showSeenDivider?: boolean;
  sessionRef?: string;
  renderContext?: TranscriptRenderContextValue;
  thread?: ThreadModel;
}

export function ProjectedIntentGroup({
  entries,
  rowId,
  sourceTurnIds = [],
  separatorTurn,
  viewAnchorIndex,
  showSeenDivider = false,
  sessionRef,
  renderContext,
  thread,
}: ProjectedIntentGroupProps) {
  const context = useTranscriptRenderContext();
  const { config } = context;
  const scope = disclosureScopeForSession(context, undefined);
  const identity = rowId ?? intentGroupId(entries[0]?.id);
  const disclosureKey = scopedDisclosureId(scope, identity);
  const fallback = intentGroupDefaultOpen(config, scope, identity);
  const open = isDisclosureOpen(disclosureKey, fallback);
  return (
    <>
      {showSeenDivider && <SeenDivider />}
      <div
        className={transcriptStyles.intentGroup}
        data-transcript-row-id={rowId}
        data-transcript-source-turn-ids={sourceTurnIds.join(",") || undefined}
        {...(open ? undefined : closedIntentGroupAnchorFor(entries, viewAnchorIndex))}
      >
        <Disclosure
          variant="rule"
          id={disclosureKey}
          defaultOpen={fallback}
          data-testid="intent-group"
          summary={`${entries.length} action${entries.length === 1 ? "" : "s"}`}
        >
          <div className={transcriptStyles.intentGroupItems}>
            <div className={transcriptStyles.intentGroupRows}>
              {entries.map((entry) => (
                <div key={entryDisplayKey(entry)} {...projectedEntryAnchor(entry, viewAnchorIndex)}>
                  <ToolCallItem
                    item={entry.item}
                    turn={{ id: entry.turnId, status: "completed", items: [entry.item] }}
                    live={entry.item.status === "inProgress"}
                    sessionRef={sessionRef}
                    projectedSummary={!entry.item.description?.trim() ? entry.rationale : undefined}
                    renderContext={renderContext ?? context}
                    thread={thread}
                    threadFingerprint={threadFingerprintForItem(
                      entry.item,
                      thread,
                      toolRendererFor(entry.item.toolName ?? "").summarySuffix?.(entry.item, thread),
                    )}
                  />
                </div>
              ))}
            </div>
          </div>
        </Disclosure>
        {separatorTurn && <TurnSeparator turn={separatorTurn} />}
      </div>
    </>
  );
}

export interface ProjectedQuietYieldGroupProps {
  entries: readonly Extract<ProjectedEntry, { kind: "item" | "critical" | "thinking" }>[];
  turns: readonly ProjectedTurn[];
  quietCount?: number;
  rowId: string;
  sourceTurnIds?: readonly string[];
  separatorTurn?: TurnModel;
  viewAnchorIndex?: number;
  showSeenDivider?: boolean;
  sessionRef?: string;
  renderContext?: TranscriptRenderContextValue;
  thread?: ThreadModel;
}

export function ProjectedQuietYieldGroup({
  entries,
  turns,
  quietCount,
  rowId,
  sourceTurnIds = [],
  separatorTurn,
  viewAnchorIndex,
  showSeenDivider = false,
  sessionRef,
  renderContext,
  thread,
}: ProjectedQuietYieldGroupProps) {
  const context = useTranscriptRenderContext();
  const itemRenderContext = renderContext ?? context;
  const scope = disclosureScopeForSession(context, sessionRef);
  const disclosureKey = scopedDisclosureId(scope, rowId);
  const open = isDisclosureOpen(disclosureKey, false, { ignoreBaseline: true });
  const count =
    quietCount ?? entries.filter((entry) => entry.item.type === "systemMessage" && isQuietYield(entry.item)).length;
  const first = entries[0];
  const closedAnchor =
    first && viewAnchorIndex !== undefined
      ? {
          ...projectedEntryAnchor(first, viewAnchorIndex),
          "data-view-anchor-members": entries.map((entry) => stableEntryKey(entry)).join(","),
        }
      : undefined;
  return (
    <>
      {showSeenDivider && <SeenDivider />}
      <div
        className={CLASS.turn}
        data-transcript-row-id={rowId}
        data-transcript-source-turn-ids={sourceTurnIds.join(",") || undefined}
        {...(open ? undefined : closedAnchor)}
      >
        <div className={CLASS.runContent}>
          <Disclosure
            variant="quiet"
            id={disclosureKey}
            defaultOpen={false}
            ignoreBaseline
            data-testid="quiet-yield-group"
            summary={<span data-count={count}>{count} quiet yields</span>}
          >
            <div className={CLASS.quietYieldGroupBody} data-testid="quiet-yield-group-body" data-message-body="">
              {entries.map((entry, idx) => {
                const ItemRenderer = itemRendererFor(entry.item.type);
                // The same identity the row, its anchor, Find's `opens`, and
                // settlement migration use: a nested thought's disclosure is
                // keyed by the display key it is handed.
                const memberKey = stableEntryKey(entry);
                const turn = turns[idx]?.source;
                const isTurnEnd = turn !== undefined && turns[idx + 1]?.id !== turns[idx]?.id;
                return (
                  <div key={memberKey} {...projectedEntryAnchor(entry, viewAnchorIndex)}>
                    <ItemRenderer
                      item={entry.item}
                      turn={turn ?? { id: entry.turnId, status: "completed", items: [entry.item] }}
                      live={false}
                      sessionRef={sessionRef}
                      displayKey={memberKey}
                      projectedSummary={entry.kind === "critical" ? entry.summary : undefined}
                      contentFree={entry.kind === "thinking"}
                      contentFreeLive={entry.kind === "thinking" ? entry.live : undefined}
                      redacted={entry.kind === "critical" && entry.redacted}
                      renderContext={itemRenderContext}
                      thread={thread}
                    />
                    {isTurnEnd && <TurnSeparator turn={turn} />}
                  </div>
                );
              })}
            </div>
          </Disclosure>
        </div>
        {!open && separatorTurn && <TurnSeparator turn={separatorTurn} />}
      </div>
    </>
  );
}

function projectedForDirectTurn(turn: TurnModel): ProjectedTurn {
  const entries = turn.items.map((item, sourceIndex) => ({
    kind: "item" as const,
    id: item.id,
    turnId: turn.id,
    sourceIndex,
    item,
    isMessage: item.type === "userMessage" || item.type === "agentMessage",
  }));
  return { id: turn.id, source: turn, entries, visibleItems: turn.items };
}

function isProjectedTurn(turn: ProjectedTurn | TurnModel): turn is ProjectedTurn {
  return "source" in turn && "entries" in turn && "visibleItems" in turn;
}

/** Only the outer rows of adjacent tool calls leave space against prose. */
type ToolCardPosition = "only" | "first" | "middle" | "last";

/** How a laid-out entry relates to a tool card: "row" renders a tool row (a
 * folded run, or a tool call), "suppressed" is a tool call whose descriptor
 * renders nothing, so it neither joins a card nor splits one, and "other" is
 * any row that ends the card. */
type ToolCardMembership = "row" | "suppressed" | "other";

function toolCardMembership(entry: ProjectedEntry | ToolRun): ToolCardMembership {
  if (entry.kind === "run") return "row";
  if (entry.kind === "intent") return "other";
  if (entry.item.type !== "commandExecution") return "other";
  return toolRendererFor(entry.item.toolName ?? "").suppress?.(entry.item) ? "suppressed" : "row";
}

/** Each laid-out entry's position in its tool card, or undefined for a row
 * that is not a tool row. */
function toolCardPositions(laidOut: readonly (ProjectedEntry | ToolRun)[]): (ToolCardPosition | undefined)[] {
  const positions: (ToolCardPosition | undefined)[] = new Array(laidOut.length).fill(undefined);
  // The index of the open card's latest row, or -1 between cards.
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

function isUserMessageEntry(entry: ProjectedEntry | ToolRun): boolean {
  return entry.kind === "item" && entry.item.type === "userMessage";
}

export function TurnBlock({
  turn,
  sessionRef,
  exchangeOpeners,
  exchangeClosers,
  agentLabel,
  showSeenDivider = false,
  viewAnchorIndex,
  showTurnSeparator = true,
  renderContext,
  thread,
}: TurnBlockProps) {
  const providerContext = useTranscriptRenderContext();
  const itemRenderContext = renderContext ?? providerContext;
  const projectedTurn = isProjectedTurn(turn) ? turn : projectedForDirectTurn(turn);
  const sourceTurn = projectedTurn.source;
  // A failed turn carries a TurnError (only genuine failures do - the projector
  // sets it alongside status "failed", never on a completed or user-cancelled
  // turn); its presence is the signal to close the turn with a diagnostic
  // end-cap, corroborated by the honest status "failed" the wire stamps.
  const failure = asTurnError(sourceTurn.error);
  // Spec "Turn status": running state lives in the overlay, never the wire's
  // own status - an open turn the thread does not name as its running turn
  // displays as interrupted (a crash-left-open turn, or one whose execution
  // stood down), not as running forever. A display rule only; sourceTurn's
  // own status is untouched.
  const displayStatus = displayTurnStatus(sourceTurn, thread ?? {});
  const visibleItems = projectedTurn.visibleItems;
  const allItemsVisible =
    visibleItems.length === sourceTurn.items.length &&
    visibleItems.every((item, index) => item === sourceTurn.items[index]);
  const shownTurn: TurnModel = allItemsVisible ? sourceTurn : { ...sourceTurn, items: [...visibleItems] };
  const viewAnchorFor = (entry: ProjectedEntry) => projectedEntryAnchor(entry, viewAnchorIndex);
  // Once a turn has settled, a run of uneventful tool calls collapses to one
  // row (critique R9, toolRuns.ts). "inProgress" is the wire's own live turn
  // status (the projector reads the same literal), so a turn still working
  // keeps every call visible as it arrives.
  const laidOut = foldTurnEntries(projectedTurn);
  const cardPositions = toolCardPositions(laidOut);
  const renderedEntries: ReactNode[] = [];
  // The seen divider marks where the unseen reply starts, so it follows the
  // messages that opened the turn: what the reader sent is not new to them.
  let seenDividerPending = showSeenDivider;
  for (let index = 0; index < laidOut.length; index += 1) {
    const entry = laidOut[index];
    if (!entry) continue;
    if (seenDividerPending && !isUserMessageEntry(entry)) {
      seenDividerPending = false;
      renderedEntries.push(<SeenDivider key="seen-divider" />);
    }
    if (entry.kind === "run") {
      renderedEntries.push(
        <div
          key={entry.id}
          className={cardPositions[index] ? TOOL_RUN_SEGMENT : CLASS.runContent}
          data-testid="run-content"
          data-tool-card={cardPositions[index]}
          // The whole run is one position for scroll coordination, open or
          // closed - see ToolRunGroup's header.
          {...runAnchorFor(entry, viewAnchorIndex)}
        >
          <ToolRunGroup
            run={entry}
            turn={shownTurn}
            sessionRef={sessionRef}
            renderContext={itemRenderContext}
            thread={thread}
          />
        </div>,
      );
      continue;
    }
    if (entry.kind === "intent") {
      const run = intentRunAt(laidOut, index);
      index = run.end - 1;
      renderedEntries.push(
        <ProjectedIntentGroup
          key={intentGroupId(run.entries[0]?.id)}
          entries={run.entries}
          viewAnchorIndex={viewAnchorIndex}
          sessionRef={sessionRef}
          renderContext={itemRenderContext}
          thread={thread}
        />,
      );
      continue;
    }
    const item = entry.item;
    const ItemRenderer = itemRendererFor(item.type);
    const opensExchange = exchangeOpeners?.has(item.id);
    const closesExchange = exchangeClosers?.has(item.id);
    // One display key per entry: the row key, the renderer's stable identity
    // and the anchor all share it.
    const displayKey = entryDisplayKey(entry);
    const renderedItem = (
      <ItemRenderer
        item={item}
        turn={shownTurn}
        live={isItemLive(item)}
        sessionRef={sessionRef}
        displayKey={displayKey}
        opensExchange={opensExchange}
        closesExchange={closesExchange}
        agentLabel={agentLabel}
        projectedSummary={entry.kind === "critical" ? entry.summary : undefined}
        contentFree={entry.kind === "thinking"}
        contentFreeLive={entry.kind === "thinking" ? entry.live : undefined}
        redacted={entry.kind === "critical" && entry.redacted}
        renderContext={itemRenderContext}
        thread={thread}
        threadFingerprint={threadFingerprintForItem(
          item,
          thread,
          toolRendererFor(item.toolName ?? "").summarySuffix?.(item, thread),
        )}
      />
    );
    if (rowRoleFor(item, { opensExchange }) === "speaker") {
      renderedEntries.push(
        <div key={displayKey} {...viewAnchorFor(entry)}>
          {renderedItem}
        </div>,
      );
    } else {
      renderedEntries.push(
        <div
          key={displayKey}
          className={cardPositions[index] ? TOOL_RUN_SEGMENT : CLASS.runContent}
          data-testid="run-content"
          data-tool-card={cardPositions[index]}
          {...viewAnchorFor(entry)}
        >
          {renderedItem}
        </div>,
      );
    }
  }
  if (seenDividerPending) renderedEntries.push(<SeenDivider key="seen-divider" />);
  return (
    <div className={CLASS.turn} data-testid="turn-block" data-turn-id={sourceTurn.id} data-turn-status={displayStatus}>
      {renderedEntries}
      {failure && <TurnFailureEndCap error={failure} turnId={sourceTurn.id} sessionRef={sessionRef} />}
      {showTurnSeparator && <TurnSeparator turn={sourceTurn} />}
    </div>
  );
}

// ---- item-level row views --------------------------------------------------
//
// TranscriptBody virtualizes one row per item (transcriptRows.ts), so the
// renderers that used to live inside TurnBlock's per-turn loop are exported
// here and shared by the live list, the preview surface, and the surrounding
// tests. Each view answers for exactly one row kind; presentation rules (the
// speaker/run split, tool-card adjacency, disclosure keys) stay with the
// components that own them.

export interface TranscriptRowViewProps {
  /** Row index in the flattened transcript row list; the scroll anchor. */
  readonly index: number;
  readonly sessionRef?: string;
  readonly renderContext?: TranscriptRenderContextValue;
  readonly thread?: ThreadModel;
  readonly exchangeOpeners?: ReadonlySet<string>;
  readonly exchangeClosers?: ReadonlySet<string>;
  readonly agentLabel?: string;
}

export function TranscriptItemRowView({
  row,
  index,
  sessionRef,
  renderContext,
  exchangeOpeners,
  exchangeClosers,
  agentLabel,
  thread,
}: TranscriptRowViewProps & { row: TranscriptItemRow }) {
  const providerContext = useTranscriptRenderContext();
  const itemRenderContext = renderContext ?? providerContext;
  const item = row.item;
  const ItemRenderer = itemRendererFor(item.type);
  const opensExchange = exchangeOpeners?.has(item.id);
  const closesExchange = exchangeClosers?.has(item.id);
  const renderedItem = (
    <ItemRenderer
      item={item}
      turn={row.turn}
      live={isItemLive(item)}
      sessionRef={sessionRef}
      displayKey={row.id}
      opensExchange={opensExchange}
      closesExchange={closesExchange}
      agentLabel={agentLabel}
      projectedSummary={row.entry.kind === "critical" ? row.entry.summary : undefined}
      contentFree={row.entry.kind === "thinking"}
      contentFreeLive={row.entry.kind === "thinking" ? row.entry.live : undefined}
      redacted={row.entry.kind === "critical" && row.entry.redacted}
      renderContext={itemRenderContext}
      thread={thread}
      threadFingerprint={threadFingerprintForItem(
        item,
        thread,
        toolRendererFor(item.toolName ?? "").summarySuffix?.(item, thread),
      )}
    />
  );
  const anchor = projectedEntryAnchor(row.entry, index, row.id);
  if (rowRoleFor(item, { opensExchange }) === "speaker") {
    return <div {...anchor}>{renderedItem}</div>;
  }
  return (
    <div
      className={row.toolCardPosition ? TOOL_RUN_SEGMENT : CLASS.runContent}
      data-testid="run-content"
      data-tool-card={row.toolCardPosition}
      {...anchor}
    >
      {renderedItem}
    </div>
  );
}

export function TranscriptToolRunRowView({
  row,
  index,
  sessionRef,
  renderContext,
  thread,
}: TranscriptRowViewProps & { row: TranscriptToolRunRow }) {
  const providerContext = useTranscriptRenderContext();
  const itemRenderContext = renderContext ?? providerContext;
  return (
    <div
      className={row.toolCardPosition ? TOOL_RUN_SEGMENT : CLASS.runContent}
      data-testid="run-content"
      data-tool-card={row.toolCardPosition}
      // The whole run is one position for scroll coordination, open or closed.
      {...runAnchorFor(row.run, index)}
    >
      <ToolRunGroup
        run={row.run}
        turn={row.turn}
        sessionRef={sessionRef}
        renderContext={itemRenderContext}
        thread={thread}
      />
    </div>
  );
}

export function TranscriptSystemGroupRowView({
  row,
  index,
  sessionRef,
}: TranscriptRowViewProps & { row: TranscriptSystemGroupRow }) {
  const leader = row.entries[0];
  const anchor = leader ? projectedEntryAnchor(leader, index, row.disclosureKey) : undefined;
  return (
    <div {...anchor} data-view-anchor-members={row.entries.map((entry) => stableEntryKey(entry)).join(",")}>
      <SystemNoticeGroup items={row.items} turn={row.turn} sessionRef={sessionRef} />
    </div>
  );
}

export function TranscriptIntentGroupRowView({
  row,
  index,
  sessionRef,
  renderContext,
  thread,
}: TranscriptRowViewProps & { row: TranscriptIntentGroupRow }) {
  const providerContext = useTranscriptRenderContext();
  return (
    <ProjectedIntentGroup
      entries={row.entries}
      rowId={row.id}
      sourceTurnIds={row.sourceTurnIds}
      viewAnchorIndex={index}
      sessionRef={sessionRef}
      renderContext={renderContext ?? providerContext}
      thread={thread}
    />
  );
}

export function TranscriptQuietYieldGroupRowView({
  row,
  index,
  sessionRef,
  renderContext,
  thread,
}: TranscriptRowViewProps & { row: TranscriptQuietYieldGroupRow }) {
  const providerContext = useTranscriptRenderContext();
  return (
    <ProjectedQuietYieldGroup
      entries={row.entries}
      turns={row.turns}
      quietCount={row.quietCount}
      rowId={row.id}
      sourceTurnIds={row.sourceTurnIds}
      separatorTurn={row.separatorTurn}
      viewAnchorIndex={index}
      sessionRef={sessionRef}
      renderContext={renderContext ?? providerContext}
      thread={thread}
    />
  );
}

export function TranscriptTurnFooterRowView({
  row,
  sessionRef,
}: TranscriptRowViewProps & { row: TranscriptTurnFooterRow }) {
  const failure = asTurnError(row.turn.error);
  return (
    <>
      {failure && row.showFailureEndCap && (
        <TurnFailureEndCap error={failure} turnId={row.turn.id} sessionRef={sessionRef} />
      )}
      {row.showTurnSeparator && <TurnSeparator turn={row.turn} />}
    </>
  );
}

export function TranscriptSeenDividerRowView({ row }: TranscriptRowViewProps & { row: TranscriptSeenDividerRow }) {
  return <SeenDivider turnId={row.turnId} />;
}
