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
import { isQuietYield, scopedDisclosureId, statedIntentOf } from "@evener/appwire-client";
import {
  disclosureScopeForSession,
  expandDetailsByDefault,
  type TranscriptRenderContextValue,
  useTranscriptRenderContext,
} from "../../../transcriptDisplay/renderContext";
import "./tools";
import { useTranscriptDisplayStore } from "../../../stores/transcriptDisplay";
import surfaceStyles from "../../../styles/surface.module.css";
import { Disclosure } from "../../../widgets";
import { disclosureDefault, isDisclosureOpen } from "../../../widgets/disclosure/disclosureStore";
import { requireClass } from "../../../widgets/internal/requireClass";
import transcriptStyles from "../session.module.css";
import { SeenDivider } from "./flow/SeenDivider";
import { rowRoleFor } from "./layoutRoles";
import { TurnSeparator } from "./messages";
import { SystemNoticeGroup } from "./messages/SystemNoticeItem";
import { type StreamSettlementMap, sourceItemIdFor, stableEntryKey } from "./stableEntryKey";
import { ToolRunGroup } from "./ToolRunGroup";
import { TurnFailureEndCap } from "./TurnFailureEndCap";
import { actionGroupFacts, intentGroupId, isToolStep, type ToolRun, toolRunMemberAliases } from "./toolRuns";
import stepStyles from "./toolrungroup.module.css";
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
import { itemRendererFor, threadFingerprintForEntry } from "./types";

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
    // The source item, stable across views that name it by different ids: a
    // Tools row wears the recorded transcript key while Intent wears
    // `intent:<item id>`. Focus restoration matches this one identity.
    "data-view-anchor-source-item": sourceItemIdFor(entry),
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
  return { ...anchor, "data-view-anchor-members": toolRunMemberAliases(run).join(",") };
}

// A closed intent group mounts none of its entries, so the group itself
// stands in for them: its first action's anchor (a leading thought does not
// name the group), listing every entry it holds. Open, each entry carries its
// own anchor instead.
function closedIntentGroupAnchorFor(
  leader: ProjectedEntry | undefined,
  entries: readonly ProjectedEntry[],
  viewAnchorIndex: number | undefined,
) {
  if (!leader) return undefined;
  const anchor = projectedEntryAnchor(leader, viewAnchorIndex);
  if (!anchor) return undefined;
  return { ...anchor, "data-view-anchor-members": entries.map((entry) => stableEntryKey(entry)).join(",") };
}

function alignedTurn<T>(turns: readonly T[], index: number, group: string): T {
  const turn = turns[index];
  if (turn === undefined) throw new Error(`${group} entry ${index} has no turn`);
  return turn;
}

/** Whether an intent group starts expanded with nothing recorded. ProjectedIntentGroup
 * and the height estimator's disclosure default read the same rule. */
export function intentGroupDefaultOpen(config: TranscriptDisplayConfigV1, scope: string, identity: string): boolean {
  const openSteps =
    config.content.kind === "preset" && (config.content.level === "intent" || config.content.level === "tools");
  return openSteps || expandDetailsByDefault(config) || disclosureDefault(scope, identity, false);
}

export interface ProjectedIntentGroupProps {
  entries: readonly ProjectedEntry[];
  /** Each entry's displayed turn, parallel to `entries`; a group spanning
   * turns lists one per member. */
  turns: readonly TurnModel[];
  rowId?: string;
  sourceTurnIds?: readonly string[];
  separatorTurn?: TurnModel;
  viewAnchorIndex?: number;
  showSeenDivider?: boolean;
  settlement?: Pick<StreamSettlementMap, "reactKeyFor">;
  sessionRef?: string;
  renderContext?: TranscriptRenderContextValue;
  thread?: ThreadModel;
}

export function ProjectedIntentGroup({
  entries,
  turns,
  rowId,
  sourceTurnIds = [],
  separatorTurn,
  viewAnchorIndex,
  showSeenDivider = false,
  settlement,
  sessionRef,
  renderContext,
  thread,
}: ProjectedIntentGroupProps) {
  const context = useTranscriptRenderContext(renderContext);
  const { config } = context;
  const scope = disclosureScopeForSession(context, undefined);
  const { firstAction, actionCount } = actionGroupFacts(entries);
  const firstEntry = firstAction ?? entries[0];
  const identity =
    rowId ?? intentGroupId(firstEntry && isToolStep(firstEntry) ? stableEntryKey(firstEntry) : firstEntry?.id);
  const disclosureKey = scopedDisclosureId(scope, identity);
  const fallback = intentGroupDefaultOpen(config, scope, identity);
  // A single phone intent is already a disclosure. Keep the outer group for
  // Chat (collapsed by design) and for groups that include other entries.
  const mobile = useTranscriptDisplayStore((s) => s.viewport === "mobile");
  const standalone =
    mobile &&
    entries.length === 1 &&
    actionCount === 1 &&
    config.content.kind === "preset" &&
    config.content.level === "intent";
  // isDisclosureOpen subscribes to the store. A live group can become a
  // standalone row (or vice versa) without remounting when the preset changes.
  const disclosureOpen = isDisclosureOpen(disclosureKey, fallback);
  const open = standalone || disclosureOpen;

  const rows = (
    <div className={standalone ? transcriptStyles.intentGroupItems : stepStyles.body}>
      <div className={transcriptStyles.intentGroupRows}>
        {open &&
          entries.map((entry, index) => {
            const memberKey = stableEntryKey(entry);
            const entryTurn = alignedTurn(turns, index, "intent group");
            return (
              <div
                key={settlement?.reactKeyFor(entry) ?? memberKey}
                className={stepStyles.step}
                data-item-id={entry.kind === "item" ? entry.item.id : undefined}
                {...projectedEntryAnchor(entry, viewAnchorIndex)}
              >
                <ProjectedItem
                  entry={entry}
                  turn={entryTurn}
                  live={isItemLive(entry.item)}
                  displayKey={memberKey}
                  sessionRef={sessionRef}
                  renderContext={context}
                  thread={thread}
                />
              </div>
            );
          })}
      </div>
    </div>
  );
  return (
    <>
      {showSeenDivider && <SeenDivider />}
      <div
        className={transcriptStyles.intentGroup}
        data-transcript-row-id={rowId}
        data-transcript-source-turn-ids={sourceTurnIds.join(",") || undefined}
        {...(open ? undefined : closedIntentGroupAnchorFor(firstEntry, entries, viewAnchorIndex))}
      >
        {standalone ? (
          rows
        ) : (
          <Disclosure
            variant="quiet"
            id={disclosureKey}
            defaultOpen={fallback}
            data-testid="intent-group"
            summaryClassName={stepStyles.summary}
            summary={`${actionCount} step${actionCount === 1 ? "" : "s"}`}
          >
            {rows}
          </Disclosure>
        )}
        {separatorTurn && <TurnSeparator turn={separatorTurn} />}
      </div>
    </>
  );
}

// One projected item rendered by its type's registered renderer, with the
// entry-kind flags the transcript row views share.
function ProjectedItem({
  entry,
  turn,
  live,
  displayKey,
  sessionRef,
  renderContext,
  thread,
  opensExchange,
  closesExchange,
  agentLabel,
}: {
  entry: ProjectedEntry;
  turn: TurnModel;
  live: boolean;
  displayKey: string;
  sessionRef?: string;
  renderContext: TranscriptRenderContextValue;
  thread?: ThreadModel;
  opensExchange?: boolean;
  closesExchange?: boolean;
  agentLabel?: string;
}) {
  const ItemRenderer = itemRendererFor(entry.item.type);
  const projectedSummary =
    entry.kind === "critical"
      ? entry.summary
      : entry.kind === "intent" && statedIntentOf(entry.item) === undefined
        ? entry.rationale
        : undefined;
  return (
    <ItemRenderer
      item={entry.item}
      turn={turn}
      live={live}
      sessionRef={sessionRef}
      displayKey={displayKey}
      opensExchange={opensExchange}
      closesExchange={closesExchange}
      agentLabel={agentLabel}
      projectedSummary={projectedSummary}
      contentFree={entry.kind === "thinking"}
      contentFreeLive={entry.kind === "thinking" ? entry.live : undefined}
      redacted={entry.kind === "critical" && entry.redacted}
      renderContext={renderContext}
      thread={thread}
      threadFingerprint={threadFingerprintForEntry(entry, thread)}
    />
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
  const context = useTranscriptRenderContext(renderContext);
  const scope = disclosureScopeForSession(context, sessionRef);
  const disclosureKey = scopedDisclosureId(scope, rowId);
  const open = isDisclosureOpen(disclosureKey, false, { ignoreBaseline: true });
  const count =
    quietCount ?? entries.filter((entry) => entry.item.type === "systemMessage" && isQuietYield(entry.item)).length;
  const first = entries[0];
  const closedAnchor =
    !open && first && viewAnchorIndex !== undefined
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
        {...closedAnchor}
      >
        <div className={CLASS.runContent} data-prose="">
          <Disclosure
            variant="quiet"
            id={disclosureKey}
            defaultOpen={false}
            ignoreBaseline
            data-testid="quiet-yield-group"
            summary={<span data-count={count}>{count} quiet yields</span>}
          >
            <div className={CLASS.quietYieldGroupBody} data-testid="quiet-yield-group-body" data-message-body="">
              {open &&
                entries.map((entry, idx) => {
                  // The same identity the row, its anchor, Find's `opens`, and
                  // nested disclosure use: key the wrapper by the stable entry key.
                  const memberKey = stableEntryKey(entry);
                  const currentTurn = alignedTurn(turns, idx, "quiet-yield group");
                  const turn = currentTurn.source;
                  const isTurnEnd = turns[idx + 1]?.id !== currentTurn.id;
                  return (
                    <div key={memberKey} {...projectedEntryAnchor(entry, viewAnchorIndex)}>
                      <ProjectedItem
                        entry={entry}
                        turn={turn}
                        live={false}
                        sessionRef={sessionRef}
                        displayKey={memberKey}
                        renderContext={context}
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
  readonly settlement?: Pick<StreamSettlementMap, "reactKeyFor">;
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
  const itemRenderContext = useTranscriptRenderContext(renderContext);
  const item = row.item;
  const opensExchange = exchangeOpeners?.has(item.id);
  const closesExchange = exchangeClosers?.has(item.id);
  const renderedItem = (
    <ProjectedItem
      entry={row.entry}
      turn={row.turn}
      live={isItemLive(item)}
      sessionRef={sessionRef}
      displayKey={row.id}
      opensExchange={opensExchange}
      closesExchange={closesExchange}
      agentLabel={agentLabel}
      renderContext={itemRenderContext}
      thread={thread}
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
      data-prose={
        item.type === "agentMessage" || (item.type === "systemMessage" && isQuietYield(item)) ? "" : undefined
      }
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
  return (
    <div
      className={row.toolCardPosition ? TOOL_RUN_SEGMENT : CLASS.runContent}
      data-testid="run-content"
      data-tool-card={row.toolCardPosition}
      data-step-group=""
      // The run's own anchor keeps the summary position; an open run also
      // anchors every mounted member, so a reading point on a call survives a
      // prepend that changes the run's leader.
      {...runAnchorFor(row.run, index)}
    >
      <ToolRunGroup
        run={row.run}
        turn={row.turn}
        sessionRef={sessionRef}
        renderContext={renderContext}
        thread={thread}
        memberAnchorFor={(entry) => projectedEntryAnchor(entry, index)}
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
  // The group's own anchor keeps the leader's key (its Find identity and the
  // summary's place on the page). Every notice below it wears a member id of
  // its own under a stable prefix, so a reading point on one never measures
  // the summary's box, and the notice keeps the same member id when a prepend
  // ahead of the leader turns it into an ordinary member.
  const anchor = leader ? projectedEntryAnchor(leader, index, row.disclosureKey) : undefined;
  const entriesById = new Map(row.entries.map((entry) => [entry.item.id, entry] as const));
  const memberIdFor = (entry: Exclude<(typeof row.entries)[number], { kind: "intent" }>) =>
    `system-group-member:${stableEntryKey(entry)}`;
  return (
    <div
      className={CLASS.runContent}
      {...anchor}
      data-view-anchor-members={[
        ...row.entries.map(memberIdFor),
        ...row.entries.map((entry) => stableEntryKey(entry)),
      ].join(",")}
    >
      <SystemNoticeGroup
        items={row.items}
        turn={row.turn}
        sessionRef={sessionRef}
        // Every mounted notice is anchored, including the first, so a prepend
        // that changes the leader resolves the line the reader was on instead
        // of comparing the group's summary box with a notice's. While the
        // group is closed the summary's member aliases stand in for all of
        // them.
        memberAnchorFor={(item) => {
          const entry = entriesById.get(item.id);
          return entry === undefined ? undefined : projectedEntryAnchor(entry, index, memberIdFor(entry));
        }}
      />
    </div>
  );
}

export function TranscriptIntentGroupRowView({
  row,
  index,
  settlement,
  sessionRef,
  renderContext,
  thread,
}: TranscriptRowViewProps & { row: TranscriptIntentGroupRow }) {
  return (
    <ProjectedIntentGroup
      entries={row.entries}
      turns={row.turns}
      rowId={row.id}
      sourceTurnIds={row.sourceTurnIds}
      viewAnchorIndex={index}
      settlement={settlement}
      sessionRef={sessionRef}
      renderContext={renderContext}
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
      renderContext={renderContext}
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
