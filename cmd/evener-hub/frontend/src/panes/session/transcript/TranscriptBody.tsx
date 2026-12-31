import type {
  ItemModel,
  ThreadItemPosition,
  ThreadModel,
  TranscriptDisplayConfigV1,
  TranscriptProjection,
} from "@evener/appwire-client";
import {
  configFingerprint,
  itemIsIdentityOnly,
  itemTextPresence,
  positionKey,
  projectThread,
  scopedDisclosureId,
} from "@evener/appwire-client";
import type { ReactNode, RefObject } from "react";
import { createContext, useContext, useInsertionEffect, useLayoutEffect, useMemo, useReducer, useRef } from "react";
import { useStore } from "zustand";
import { activitySidebarStore } from "../../../shell/activitybar/activitySidebarStore";
import { workspaceStore } from "../../../shell/workspace";
import type { BodyHydrator } from "../../../stores/bodyHydrator";
import { outlineBounds, prefetchOlderOutlineAtMidpoint } from "../../../stores/outlineTranscriptSync";
import { usePrefsStore } from "../../../stores/prefs";
import { transcriptDisplayStore } from "../../../stores/transcriptDisplay";
import {
  createTranscriptRenderContext,
  disclosureScopeForSession,
  expandDetailsByDefault,
  type TranscriptRenderContextValue,
  TranscriptRenderProvider,
  type TranscriptRenderProviderProps,
  thinkingOpenByDefault,
} from "../../../transcriptDisplay/renderContext";
import { type CommittedVirtualListLayout, VirtualList, type VirtualListHandle } from "../../../widgets";
import {
  disclosureDefault,
  isDisclosureOpenExplicitly,
  isDisclosureOpenNow,
  migrateDisclosureChoice,
} from "../../../widgets/disclosure/disclosureStore";
import { modelLabel } from "../chrome/statusFormat";
import { BodyHydrationProvider, useHydratedThreadModel } from "./bodyHydration";
import { exchangeClosersFor } from "./exchangeClosers";
import { exchangeOpenersFor } from "./exchangeOpeners";
import { FlowOverlay } from "./flow/FlowOverlay";
import { isAtBottom, readScrollMetrics } from "./flow/scrollMetrics";
import type { CapturedTranscriptView } from "./flow/transcriptViewRegistry";
import type { UseTranscriptScrollResult } from "./flow/useTranscriptScroll";
import { useTranscriptViewRegistration } from "./flow/useTranscriptViewRegistration";
import { readingEntryPoint } from "./flow/viewAnchor";
import { createRowHeightCache, estimateTranscriptRowHeight, rowHeightCacheKey } from "./rowHeightEstimator";
import {
  createStreamSettlementMap,
  type StreamSettlement,
  type StreamSettlementMap,
  stableEntryKey,
} from "./stableEntryKey";
import {
  intentGroupDefaultOpen,
  TranscriptIntentGroupRowView,
  TranscriptItemRowView,
  TranscriptQuietYieldGroupRowView,
  type TranscriptRowViewProps,
  TranscriptSeenDividerRowView,
  TranscriptSystemGroupRowView,
  TranscriptToolRunRowView,
  TranscriptTurnFooterRowView,
} from "./TurnBlock";
import { toolRendererFor } from "./toolRenderers";
import { toolRunRowKey } from "./toolRuns";
import type { TranscriptReadView } from "./transcriptReadView";
import {
  type TranscriptAnchorEntry,
  type TranscriptBodyRow,
  transcriptAnchorEntriesForRows,
  transcriptEligibleDisclosureIdsForRows,
  transcriptFullBaselineDisclosureIdsForRows,
  transcriptRowsForProjection,
} from "./transcriptRows";
import { threadFingerprintForEntry } from "./types";
import { useEntityView } from "./useEntityView";
import "./messages";
import "./tools";
import styles from "../session.module.css";

const ESTIMATED_END_INSET_HEIGHT = 150;
// Before the scroll port exists, the estimator has no width to wrap against.
// A desktop reading column is the safest first-paint guess; the widget
// re-seeds every offscreen row once the real width bucket is known.
const FALLBACK_VIEWPORT_WIDTH = 720;
// Oversized disclosure-less messages hydrate a little beyond the viewport so
// a short scroll does not present a skeleton where prose belongs. Expanded
// disclosures use a tighter window: their body was explicitly asked for.
const DISCLOSURELESS_HYDRATION_OVERSCAN_ROWS = 20;
const EXPANDED_HYDRATION_OVERSCAN_ROWS = 15;
// Scaffold system rows are one-line labels; their bodies are never worth a
// fetch, so viewport hydration skips them.
const SCAFFOLD_SYSTEM_KINDS: ReadonlySet<string> = new Set([
  "system_prompt",
  "compaction",
  "context_compaction",
  "notes-context",
  "memory-context",
]);

// A restored outline row can record its missing body client-side instead of
// on the wire: cache skeletons carry the omitted-text marker, and
// identity-only rows carry nothing else. Both must hydrate like a row whose
// read set bodyOmitted, or a cached transcript shows empty prose forever.
function itemBodyOmitted(item: ItemModel): boolean {
  if (item.bodyOmitted === true) return true;
  return itemTextPresence(item) === "omitted" || itemIsIdentityOnly(item);
}

function disclosurelessHydrationItem(item: ItemModel): boolean {
  if (!itemBodyOmitted(item)) return false;
  if (item.type === "userMessage" || item.type === "agentMessage" || item.type === "steering") return true;
  return item.type === "systemMessage" && !SCAFFOLD_SYSTEM_KINDS.has(item.eventKind ?? "");
}

type RowEdge = "first" | "last";

function edgeEntry<T>(values: readonly T[], edge: RowEdge): T | undefined {
  return values.at(edge === "first" ? 0 : -1);
}

function rowEdgeItemPosition(row: TranscriptBodyRow | undefined, edge: RowEdge): ThreadItemPosition | undefined {
  if (row === undefined) return undefined;
  switch (row.kind) {
    case "item":
      return row.item.position;
    case "toolRun":
      return edgeEntry(row.run.entries, edge)?.item.position;
    case "systemGroup":
      return edgeEntry(row.items, edge)?.position;
    case "intentGroup":
    case "quietYieldGroup":
      return edgeEntry<(typeof row.entries)[number]>(row.entries, edge)?.item.position;
    default:
      return undefined;
  }
}

/** The position of the first or last item carried by rows within [from, to]. */
export function visiblePosition(
  rows: readonly TranscriptBodyRow[],
  from: number,
  edge: RowEdge,
  to: number = rows.length - 1,
): ThreadItemPosition | undefined {
  const start = Math.max(0, from);
  const end = Math.min(rows.length - 1, to);
  const step = edge === "first" ? 1 : -1;
  for (let index = edge === "first" ? start : end; index >= start && index <= end; index += step) {
    const position = rowEdgeItemPosition(rows[index], edge);
    if (position !== undefined) return position;
  }
  return undefined;
}

// The end inset row: the phone's floating composer overlays the transcript's
// bottom edge (PaneScaffold's footer overlay), so the scroll content carries
// its own trailing reserve - the last turn scrolls out from under the card
// instead of stopping behind it. Rendered on every surface as a row (panes
// never ask which host is showing); session.module.css measures it to the
// reserved height only under the phone's media gate, 0 everywhere else.
const END_INSET_ROW_ID = "transcript-end-inset";

export const TranscriptSourcePaneContext = createContext<string | undefined>(undefined);

export type { TranscriptAnchorEntry, TranscriptBodyRow } from "./transcriptRows";
// The row list is owned by transcriptRows.ts. These re-exports keep existing
// callers (Find's tests, the stores' cache, the paged conversation body) on
// one import site while they migrate; the values are the same ones the body
// renders.
export {
  transcriptAnchorEntriesForRows,
  transcriptEligibleDisclosureIdsForRows,
  transcriptFirstRowIndexForTurn,
  transcriptRowsForProjection,
  transcriptSeenDividerRowIndex,
  transcriptSourceTurnRowIndexesForRows,
} from "./transcriptRows";

type CoalescedGroupKind = "toolRun" | "systemGroup" | "intentGroup" | "quietYieldGroup";

/** One folded group's disclosure id and the stable keys of the members it
 * folds. A prepend that moves a group's leader changes the disclosure id while
 * the members overlap, which is how the body recognizes a group that must
 * carry its expansion forward. */
interface CoalescedGroupIdentity {
  readonly kind: CoalescedGroupKind;
  readonly disclosureId: string;
  readonly memberKeys: readonly string[];
}

function rowGroupIdentity(row: TranscriptBodyRow): CoalescedGroupIdentity | undefined {
  switch (row.kind) {
    case "toolRun":
      return {
        kind: "toolRun",
        disclosureId: row.run.id,
        memberKeys: row.run.entries.map((entry) => stableEntryKey(entry)),
      };
    case "systemGroup":
      return {
        kind: "systemGroup",
        disclosureId: row.disclosureKey,
        memberKeys: row.entries.map((entry) => stableEntryKey(entry)),
      };
    case "intentGroup":
      return {
        kind: "intentGroup",
        disclosureId: row.id,
        memberKeys: row.entries.map((entry) => stableEntryKey(entry)),
      };
    case "quietYieldGroup":
      return {
        kind: "quietYieldGroup",
        disclosureId: row.id,
        memberKeys: row.entries.map((entry) => stableEntryKey(entry)),
      };
    default:
      return undefined;
  }
}

export function coalescedGroupIdentities(rows: readonly TranscriptBodyRow[]): readonly CoalescedGroupIdentity[] {
  return rows.flatMap((row): CoalescedGroupIdentity[] => {
    const group = rowGroupIdentity(row);
    return group === undefined ? [] : [group];
  });
}

export interface TranscriptBodyProps {
  model: ThreadModel;
  config: TranscriptDisplayConfigV1;
  /**
   * A view already derived from this body's hydrated (model, config): the
   * projection, the rows built from it, and the anchor entries folded from
   * those rows. A caller that already derives the trio for its own manifest
   * hands it down so one model revision costs one derivation instead of the
   * caller's and the body's separate copies. Callers that supply no prepared
   * view (the standalone preview surface) derive their own, as they always
   * have. The three members travel together: they are one derivation, and a
   * partially supplied view would let the rendered rows diverge from the
   * projection the rest of the body reads.
   */
  preparedView?: {
    projection: TranscriptProjection;
    rows: readonly TranscriptBodyRow[];
    anchorEntries: readonly TranscriptAnchorEntry[];
    /**
     * The seen-divider turn id `rows` was built with. When it matches
     * `showSeenDividerTurnId`, the body reuses `rows` directly instead of
     * flattening the projection a second time.
     */
    seenDividerTurnId?: string;
    /**
     * The caller's settlement map and the disclosure migrations its own
     * reconcile produced. They travel together: reconciling one map twice
     * would bind each settled stream on the first call and report nothing on
     * the second, so a caller that reconciles must hand the migrations down
     * rather than leave the body to reconcile again.
     */
    settlement?: StreamSettlementMap;
    settlementMigrations?: readonly StreamSettlement[];
  };
  surface: "live" | "readOnly" | "preview";
  disclosureScope: string;
  sessionRef?: string;
  /**
   * The session's body store. Omitted by previews and by callers that have not
   * wired one yet; when present, resident bodies are layered over outline
   * items at projection time and the viewport requests the bodies it shows.
   */
  hydrator?: BodyHydrator;
  showSeenDividerTurnId?: string;
  /**
   * The open places the reader on a row (the unseen reply) instead of the
   * live end. The list must not also pin itself to the end while it mounts,
   * or that anchor wins the mount race and the landing never happens.
   */
  opensAtRow?: boolean;
  historyPosition?: UseTranscriptScrollResult["historyPosition"];
  loadOlderRow?: ReactNode;
  liveOverlay?: ReactNode;
  attentionOverlay?: ReactNode;
  onOverlayHeightChange?: (height: number) => void;
  listRef?: RefObject<VirtualListHandle | null>;
  onMeasurementsChange?: (layout?: CommittedVirtualListLayout) => void;
  trailingContent?: ReactNode;
  /**
   * An extra row appended AFTER the last transcript row, inside the virtual
   * list itself (unlike trailingContent, which sits beside the list and
   * therefore stays pinned). This is the slot for an interactive surface
   * that must scroll away with the transcript - the session pane's pending-
   * questions dock (composer/askDock): anchored to the composer's footer it
   * kept covering the bottom of the screen while the reader scrolled back
   * for context. As a real row it gets the list's own stable keying (id),
   * dynamic measurement, and end-anchored following: an arriving row follows
   * the tail for a reader at the bottom and does NOT yank a scrolled-back
   * reader. Virtual-list only - the preview surface (no virtual list) never
   * renders it. Interactive state inside the row must live in a store, not
   * component state: scrolling far enough away unmounts the row.
   */
  trailingRow?: { id: string; content: ReactNode };
  /** Stable pane identity for host-remount scroll state; optional for callers. */
  viewId?: string;
  /** Owning interactive pane; omitted by previews and non-owning renders. */
  sourcePaneId?: string;
  initialViewCapture?: CapturedTranscriptView;
  readView?: TranscriptReadView;
  /** The owning reader's following-bottom intent, used by reflow captures. */
  followingBottom?: () => boolean;
  readerScrolledUp?: () => boolean;
  /** The reader is held at a place they chose (the scroll owner's
   * holdsPlace): the list stops following new output until they let go, and
   * still keeps their place across older pages arriving above it. */
  holdsPlace?: boolean;
  onAnnounceViewChange?: (summary: string) => void;
  /** Reports the first and last positioned items in the visible range and whether the port is at its measured end. */
  onVisiblePosition?: (
    first: ThreadItemPosition | undefined,
    last: ThreadItemPosition | undefined,
    measuredEnd?: boolean,
  ) => void;
}

// Every rendered row carries the same identity attributes, and every live
// column the same class. One wrapper each keeps that contract in one place
// for all row kinds and both column branches. `turnId` is the source turn the
// row belongs to, so the unseen-reply landing can find the turn's first row.
function TranscriptRow({ id, turnId, children }: { id: string; turnId: string | undefined; children: ReactNode }) {
  return (
    <div data-testid="transcript-row" data-row-id={id} data-turn-id={turnId} className={styles.transcriptRow}>
      {children}
    </div>
  );
}

function TranscriptColumn({ children }: { children: ReactNode }) {
  return <div className={styles.transcriptContent}>{children}</div>;
}

/** The disclosure a row owns, if its height depends on one. */
function rowDisclosureId(row: TranscriptBodyRow, scope: string): string | undefined {
  switch (row.kind) {
    case "item":
      return row.entry.kind === "thinking" || row.item.type === "reasoning"
        ? scopedDisclosureId(scope, row.id)
        : undefined;
    case "toolRun":
      return scopedDisclosureId(scope, row.run.id);
    case "systemGroup":
      return scopedDisclosureId(scope, row.disclosureKey);
    case "intentGroup":
    case "quietYieldGroup":
      return scopedDisclosureId(scope, row.id);
    default:
      return undefined;
  }
}

/**
 * Whether a row's disclosure starts expanded with nothing recorded. Intent
 * groups open by preset or configuration, matching ProjectedIntentGroup.
 */
function rowDisclosureDefaultFor(row: TranscriptBodyRow, scope: string, config: TranscriptDisplayConfigV1): boolean {
  if (row.kind !== "intentGroup") return false;
  return intentGroupDefaultOpen(config, scope, row.id);
}

function rowTurnId(row: TranscriptBodyRow): string | undefined {
  switch (row.kind) {
    case "intentGroup":
    case "quietYieldGroup":
      return row.sourceTurnIds[0];
    case "seenDivider":
      return row.turnId;
    default:
      return row.turn.id;
  }
}

const EMPTY_STRING_SET: ReadonlySet<string> = new Set();

function sameStringSet(a: ReadonlySet<string>, b: ReadonlySet<string>): boolean {
  if (a === b) return true;
  if (a.size !== b.size) return false;
  for (const id of a) {
    if (!b.has(id)) return false;
  }
  return true;
}

// Covers every field read by exchangeOpenersFor and exchangeClosersFor on a turn.
function turnExchangeKey(turn: ThreadModel["turns"][number]): string {
  const parts = [`${turn.status}\0${turn.error != null ? "1" : "0"}`];
  for (const item of turn.items) {
    parts.push(`${item.id}\0${item.type}\0${item.status}\0${item.text ? "1" : "0"}`);
  }
  return parts.join("\x01");
}

function rowThreadFingerprint(row: TranscriptBodyRow, thread: ThreadModel): string {
  switch (row.kind) {
    case "item":
      return threadFingerprintForEntry(row.entry, thread);
    case "toolRun":
      return row.run.entries.map((entry) => threadFingerprintForEntry(entry, thread)).join("\0");
    case "intentGroup":
    case "quietYieldGroup":
      return row.entries.map((entry) => threadFingerprintForEntry(entry, thread)).join("\0");
    default:
      return "";
  }
}

interface RowSlotMemo {
  readonly row: TranscriptBodyRow;
  readonly index: number;
  readonly opensExchange: boolean | undefined;
  readonly closesExchange: boolean | undefined;
  readonly threadRef: string | undefined;
  readonly threadFingerprint: string;
  readonly settlement: TranscriptRowViewProps["settlement"];
  readonly sessionRef: string | undefined;
  readonly renderContext: TranscriptRenderContextValue;
  readonly agentLabel: string | undefined;
  readonly baselineRevision: number;
  readonly element: ReactNode;
}

interface RowSlotDescriptor {
  readonly render: (index: number, memoRef: RefObject<RowSlotMemo | undefined>) => ReactNode;
}

// Mounted slots consume the current rows even when the virtual list keeps
// the same keys. Its ResizeObserver owns any resulting change in height.
// Caching inside TranscriptSlot ensures unmounted rows release their JSX and
// any referenced hydratedModel bodies when they leave the virtual window.
const RowContent = createContext<RowSlotDescriptor>({ render: () => null });

function TranscriptSlot({ index }: { index: number }) {
  const descriptor = useContext(RowContent);
  const memoRef = useRef<RowSlotMemo | undefined>(undefined);
  return descriptor.render(index, memoRef);
}

// Activity refreshes update entity consumers without rebuilding the list passed
// as children. The list observes actual changes to row size independently.
function TranscriptActivityProvider(props: TranscriptRenderProviderProps & { thread: ThreadModel }) {
  const { ownerRef, ...entities } = useEntityView(
    props.sessionRef ?? props.thread.ref,
    props.thread,
    props.surface === "live",
  );
  return <TranscriptRenderProvider {...props} {...entities} entityOwnerRef={ownerRef} />;
}

export function TranscriptBody({
  model,
  config,
  preparedView,
  surface,
  disclosureScope,
  sessionRef,
  hydrator,
  showSeenDividerTurnId,
  opensAtRow = false,
  historyPosition,
  loadOlderRow,
  liveOverlay,
  attentionOverlay,
  onOverlayHeightChange,
  listRef,
  onMeasurementsChange,
  trailingContent,
  trailingRow,
  viewId,
  sourcePaneId: explicitSourcePaneId,
  initialViewCapture,
  readView,
  followingBottom,
  readerScrolledUp,
  holdsPlace = false,
  onAnnounceViewChange,
  onVisiblePosition,
}: TranscriptBodyProps) {
  const inheritedSourcePaneId = useContext(TranscriptSourcePaneContext);
  const sourcePaneId = explicitSourcePaneId ?? inheritedSourcePaneId;
  const focusFallbackRef = useRef<HTMLElement>(null);
  // A prepared pane subscribes once, above both Find and the mounted reader.
  const hydratedModel = useHydratedThreadModel(model, preparedView ? undefined : hydrator) ?? model;
  const boundaryPosition = onVisiblePosition && outlineBounds(hydratedModel.history?.turns ?? hydratedModel.turns).last;
  const projection = useMemo(
    () => preparedView?.projection ?? projectThread(hydratedModel, config),
    [preparedView?.projection, hydratedModel, config],
  );
  // A mounted stream keeps its stream-slot React key until the recorded item
  // that replaced it is bound; anchors and disclosure keys resolve forward to
  // the immutable recorded key from then on.
  // biome-ignore lint/correctness/useExhaustiveDependencies: a new session must start with a fresh settlement map even though the factory takes no arguments
  const ownSettlement = useMemo(() => createStreamSettlementMap(), [sessionRef, model.ref]);
  const settlement = preparedView?.settlement ?? ownSettlement;
  const settlementMigrations = useMemo(
    () =>
      preparedView?.settlementMigrations ??
      ownSettlement.reconcile(projection.turns.flatMap((turn) => turn.entries)).migratedDisclosures,
    [preparedView?.settlementMigrations, ownSettlement, projection],
  );
  const preparedRowsMatch = preparedView !== undefined && preparedView.seenDividerTurnId === showSeenDividerTurnId;
  const rows = useMemo(
    () =>
      preparedRowsMatch ? preparedView.rows : transcriptRowsForProjection(projection, showSeenDividerTurnId, config),
    [preparedView, preparedRowsMatch, projection, showSeenDividerTurnId, config],
  );
  // Source item ids from the projector plus the stable keys of the
  // disclosures the rendered rows actually own, so the Full-view baseline
  // reaches every disclosure on screen.
  const eligibleDisclosureIds = useMemo(
    () => transcriptEligibleDisclosureIdsForRows(rows, projection),
    [projection, rows],
  );
  const fullBaselineDisclosureIds = useMemo(
    () => transcriptFullBaselineDisclosureIdsForRows(rows, projection),
    [projection, rows],
  );
  const exchangeCacheRef = useRef<
    | {
        readonly turns: ThreadModel["turns"];
        readonly tailKey: string;
        readonly openers: ReadonlySet<string>;
        readonly closers: ReadonlySet<string>;
      }
    | undefined
  >(undefined);
  const { openers, closers } = useMemo(() => {
    const turns = hydratedModel.turns;
    if (turns.length === 0) {
      return { openers: EMPTY_STRING_SET, closers: EMPTY_STRING_SET };
    }
    const previous = exchangeCacheRef.current;
    const lastTurn = turns[turns.length - 1];
    let prefixMatches = previous !== undefined && previous.turns.length === turns.length;
    if (prefixMatches && previous !== undefined) {
      for (let i = 0; i < turns.length - 1; i += 1) {
        if (previous.turns[i] !== turns[i]) {
          prefixMatches = false;
          break;
        }
      }
    }
    if (prefixMatches && previous !== undefined && lastTurn !== undefined) {
      if (previous.turns[turns.length - 1] === lastTurn) {
        return { openers: previous.openers, closers: previous.closers };
      }
      const nextTailKey = turnExchangeKey(lastTurn);
      if (nextTailKey === previous.tailKey) {
        exchangeCacheRef.current = {
          turns,
          tailKey: nextTailKey,
          openers: previous.openers,
          closers: previous.closers,
        };
        return { openers: previous.openers, closers: previous.closers };
      }
    }
    const computedOpeners = exchangeOpenersFor(turns);
    const computedClosers = exchangeClosersFor(turns);
    const nextOpeners =
      previous !== undefined && sameStringSet(previous.openers, computedOpeners) ? previous.openers : computedOpeners;
    const nextClosers =
      previous !== undefined && sameStringSet(previous.closers, computedClosers) ? previous.closers : computedClosers;
    const tailKey = lastTurn !== undefined ? turnExchangeKey(lastTurn) : "";
    exchangeCacheRef.current = { turns, tailKey, openers: nextOpeners, closers: nextClosers };
    return { openers: nextOpeners, closers: nextClosers };
  }, [hydratedModel.turns]);
  const agentLabel = modelLabel(model.modelProvider, model.model);
  // Disclosure membership belongs to the provider's Full baseline. Appending
  // another disclosure does not change how a mounted item renders.
  const itemRenderFingerprint = [
    configFingerprint(config),
    JSON.stringify(projection.metadata),
    surface,
    sessionRef,
    disclosureScope,
    sourcePaneId,
  ].join("\0");
  // biome-ignore lint/correctness/useExhaustiveDependencies: itemRenderFingerprint covers projection semantics; retaining its identity avoids settled-row rerenders for unrelated stream deltas
  const itemRenderContext = useMemo(
    () =>
      createTranscriptRenderContext({
        config,
        metadata: projection.metadata,
        surface,
        sessionRef,
        disclosureScope,
        sourcePaneId,
      }),
    [itemRenderFingerprint],
  );
  const displayViewport = useStore(transcriptDisplayStore, (state) => state.viewport);
  const reportedVisibleRangeRef = useRef<{ positions: string; measuredEnd: boolean } | null>(null);
  // The end inset is the list's last row after the trailing row when one is
  // present (one synthetic row past every transcript row, keyed by its own
  // stable id so the list's append-following and measurement treat it like
  // any other row). An EMPTY transcript keeps zero rows: the reserve is for
  // sliding the last turn clear of the composer, and there is no turn to
  // slide - while the zero-row special cases (the placement fallbacks and the
  // empty-state paths) must keep seeing a rowless list.
  const endInsetIndex =
    rows.length === 0 && trailingRow === undefined ? -1 : rows.length + (trailingRow === undefined ? 0 : 1);
  // The estimator reads the inset index through a ref so a row appended or a
  // trailing-row object handed down on every render does not change the
  // estimator's identity and re-seed every cached offscreen row.
  const endInsetIndexRef = useRef(endInsetIndex);
  endInsetIndexRef.current = endInsetIndex;

  // Typography changes invalidate measured heights without resetting the reading position.
  const appearanceKey = usePrefsStore((s) => [s.fontSize, s.phoneDensity, s.transcriptMeasure].join(":"));
  const heightContext = useMemo(
    () => ({
      sessionKey: sessionRef ?? model.ref,
      configFingerprint: JSON.stringify([configFingerprint(config), appearanceKey]),
    }),
    [sessionRef, model.ref, config, appearanceKey],
  );
  const disclosureScopeId = useMemo(
    () => disclosureScopeForSession(itemRenderContext, sessionRef),
    [itemRenderContext, sessionRef],
  );
  // Only the transcript fades. Keep the composer, controls and first/last
  // lines at full contrast when there is nothing beyond an edge.
  const syncEdges = () => {
    const host = focusFallbackRef.current;
    const port = host?.firstElementChild;
    if (!host || !port) return;
    const top = port.scrollTop;
    const remaining = port.scrollHeight - port.clientHeight - top;
    const scrollable = port.scrollHeight > port.clientHeight + 1;
    host.toggleAttribute("data-more-above", scrollable && top > 1);
    host.toggleAttribute("data-more-below", scrollable && remaining > 1);
  };
  // A page boundary or the positions in a folded row can change without a
  // resize. Only those changes need a new measurement between list layouts.
  const reportViewport = (layoutChanged: boolean) => {
    const range = listRef?.current?.getVisibleRange();
    const port = listRef?.current?.getScrollElement();
    let layoutCurrent: boolean | undefined;
    const isLayoutCurrent = () => {
      if (layoutCurrent === undefined) {
        layoutCurrent = listRef?.current?.isLayoutCurrent() === true;
      }
      return layoutCurrent;
    };
    if (onVisiblePosition === undefined) {
      reportedVisibleRangeRef.current = null;
      if (!layoutChanged) return;
    } else if (rows.length === 0 || (range !== null && range !== undefined)) {
      // Report the measured end even with no visible rows: a forward page
      // whose rows the display hides can still advance the outline boundary.
      const live = !holdsPlace && followingBottom?.() === true;
      const withoutVisibleRange = live || range === null || range === undefined;
      // Preserving the reading line across a prepend can place the port at
      // the new page's bottom. Only the reader can reverse direction.
      const readingBack = readerScrolledUp?.();
      const first = withoutVisibleRange ? undefined : visiblePosition(rows, range.startIndex, "first", range.endIndex);
      const last =
        withoutVisibleRange || readingBack
          ? undefined
          : visiblePosition(rows, range.startIndex, "last", range.endIndex);
      // A forward page can advance the model boundary without changing the
      // visible positions, so the boundary is part of the report key and the
      // measured-end trigger rechecks against the new boundary.
      const boundaryKey = live || boundaryPosition === undefined ? "" : positionKey(boundaryPosition);
      const positions = `${first === undefined ? "" : positionKey(first)}\0${
        last === undefined ? "" : positionKey(last)
      }\0${boundaryKey}\0${!!readingBack}`;
      const reported = reportedVisibleRangeRef.current;
      if (!layoutChanged && reported?.positions === positions) return;
      if (!isLayoutCurrent()) {
        reportedVisibleRangeRef.current = null;
        return;
      }
      const measuredEnd = !readingBack && !!port && isAtBottom(readScrollMetrics(port));
      if (reported?.positions !== positions || reported.measuredEnd !== measuredEnd) {
        reportedVisibleRangeRef.current = { positions, measuredEnd };
        onVisiblePosition(first, last, measuredEnd);
      }
    } else {
      reportedVisibleRangeRef.current = null;
    }
    if (range === null || range === undefined) {
      return;
    }
    // Crossing the midpoint of the oldest loaded outline chunk pages in the
    // chunk above it; the store deduplicates per chunk, so the readable
    // pre-render scan below and every later layout share one request.
    // A list that has not scrolled yet is still settling its first paint; the
    // live surface anchors to the end after mount, so only a reader who has
    // moved the port can be said to be reading at the midpoint.
    // A place Find or another jump placed the reader at is not history they
    // scrolled into: a programmatic landing near the oldest chunk's midpoint
    // must not page older turns. The hold lifts when the reader moves.
    // A reader pinned to the live bottom has not scrolled up into history
    // either, even if a tall latest turn or landing settlement puts the first
    // visible row at or above the midpoint.
    if (
      !holdsPlace &&
      followingBottom?.() !== true &&
      isLayoutCurrent() &&
      port !== null &&
      port !== undefined &&
      port.scrollTop > 0
    ) {
      prefetchOlderOutlineAtMidpoint(sessionRef ?? model.ref, model, visiblePosition(rows, range.startIndex, "first"));
    }
  };
  // Body demand uses the virtualizer's visible indexes. A newly omitted
  // message needs hydration even if its row keeps the same key and size.
  const requestViewportHydration = () => {
    if (hydrator === undefined) return;
    const range = listRef?.current?.getVisibleRange();
    if (!range) return;
    const disclosureless: ItemModel[] = [];
    const expanded: ItemModel[] = [];
    const scan = (from: number, to: number, collect: (item: ItemModel) => void) => {
      const start = Math.max(0, from);
      const end = Math.min(rows.length - 1, to);
      for (let index = start; index <= end; index += 1) {
        const row = rows[index];
        if (row === undefined) continue;
        if (row.kind !== "item") continue;
        const item = row.item;
        if (!itemBodyOmitted(item) || hydrator.bodyFor(item) !== undefined) continue;
        collect(item);
      }
    };
    scan(
      range.startIndex - DISCLOSURELESS_HYDRATION_OVERSCAN_ROWS,
      range.endIndex + DISCLOSURELESS_HYDRATION_OVERSCAN_ROWS,
      (item) => {
        if (disclosurelessHydrationItem(item)) disclosureless.push(item);
      },
    );
    scan(
      range.startIndex - EXPANDED_HYDRATION_OVERSCAN_ROWS,
      range.endIndex + EXPANDED_HYDRATION_OVERSCAN_ROWS,
      (item) => {
        const open =
          item.type === "reasoning"
            ? isDisclosureOpenNow(scopedDisclosureId(disclosureScopeId, item.id), thinkingOpenByDefault(config))
            : item.type === "commandExecution"
              ? (() => {
                  const descriptor = toolRendererFor(item.toolName ?? "");
                  const fallback =
                    expandDetailsByDefault(config) ||
                    disclosureDefault(disclosureScopeId, item.id, false) ||
                    (descriptor.autoExpand?.(item) ?? false);
                  const disclosureId = scopedDisclosureId(disclosureScopeId, item.id);
                  return descriptor.foldByDefault
                    ? isDisclosureOpenExplicitly(disclosureId)
                    : isDisclosureOpenNow(disclosureId, fallback);
                })()
              : false;
        if (open) expanded.push(item);
      },
    );
    if (disclosureless.length > 0) hydrator.requestItems(disclosureless, "visible");
    if (expanded.length > 0) hydrator.requestItems(expanded, "overscan");
  };
  const renderToken = {};
  const layoutRenderTokenRef = useRef<object | null>(null);
  useLayoutEffect(() => {
    if (layoutRenderTokenRef.current === renderToken) return;
    syncEdges();
    reportViewport(false);
    requestViewportHydration();
  });
  // A stream that settled keeps the expansion the reader gave it while it was
  // streaming: the mounted stream id held the choice, the recorded item key
  // owns it from the settle on. Migrations are applied in an effect, never
  // inside the reconcile memo, so a render never writes to the store.
  useLayoutEffect(() => {
    for (const migration of settlementMigrations) {
      migrateDisclosureChoice(
        scopedDisclosureId(disclosureScopeId, migration.from),
        scopedDisclosureId(disclosureScopeId, migration.to),
      );
    }
  }, [disclosureScopeId, settlementMigrations]);
  // A prepend can merge older items into an existing group, moving its leader
  // and therefore its disclosure id. The group's members are the same, so the
  // reader's expansion follows the overlap to the new id.
  const coalescedGroups = useMemo(() => coalescedGroupIdentities(rows), [rows]);
  const coalescedGroupIdentity = `${sessionRef ?? model.ref}\0${disclosureScopeId}`;
  const previousCoalescedGroups = useRef<
    { readonly identity: string; readonly groups: readonly CoalescedGroupIdentity[] } | undefined
  >(undefined);
  useLayoutEffect(() => {
    const previous = previousCoalescedGroups.current;
    previousCoalescedGroups.current = { identity: coalescedGroupIdentity, groups: coalescedGroups };
    if (previous === undefined || previous.identity !== coalescedGroupIdentity || coalescedGroups.length === 0) return;
    const liveGroups = new Set(coalescedGroups.map((group) => `${group.kind}\0${group.disclosureId}`));
    // A leader that still renders keeps its own choice. Only superseded
    // leaders can hand their expansion to an overlapping replacement.
    const superseded = previous.groups.filter((group) => !liveGroups.has(`${group.kind}\0${group.disclosureId}`));
    if (superseded.length === 0) return;
    for (const group of coalescedGroups) {
      const memberSet = new Set(group.memberKeys);
      let best: CoalescedGroupIdentity | undefined;
      let bestOverlap = 0;
      for (const candidate of superseded) {
        if (candidate.kind !== group.kind) continue;
        const overlap = candidate.memberKeys.filter((key) => memberSet.has(key)).length;
        if (overlap > bestOverlap) {
          best = candidate;
          bestOverlap = overlap;
        }
      }
      if (best === undefined) continue;
      migrateDisclosureChoice(
        scopedDisclosureId(disclosureScopeId, best.disclosureId),
        scopedDisclosureId(disclosureScopeId, group.disclosureId),
      );
    }
  }, [coalescedGroupIdentity, coalescedGroups, disclosureScopeId]);
  // Measured heights outlive the rows that produced them, so scrolling back
  // to a row the browser already measured re-seeds it at its real height.
  const rowHeightCache = useMemo(() => createRowHeightCache(), []);
  const rowsRef = useRef(rows);
  rowsRef.current = rows;

  const portWidth = () => listRef?.current?.getScrollElement()?.clientWidth || undefined;
  const viewportWidth = () => portWidth() ?? FALLBACK_VIEWPORT_WIDTH;
  // The virtualizer can estimate the entire history in one render. Share that
  // render's width only until the list commits: a resize can re-seed rows
  // without rendering TranscriptBody again.
  const renderWidth = useRef<number | undefined>(undefined);

  const heightContextFor = (row: TranscriptBodyRow, width: number) => {
    const disclosureId = rowDisclosureId(row, disclosureScopeId);
    const disclosureSignature =
      disclosureId === undefined
        ? undefined
        : isDisclosureOpenNow(disclosureId, rowDisclosureDefaultFor(row, disclosureScopeId, config))
          ? "open"
          : "closed";
    return { ...heightContext, viewportWidth: width, ...(disclosureSignature ? { disclosureSignature } : {}) };
  };

  // Memoized so a settled row keeps its estimate across unrelated deltas,
  // while a session or display-config change hands the widget a new estimator
  // identity; the widget re-seeds every cached offscreen row when either the
  // identity or its own width bucket moves.
  // biome-ignore lint/correctness/useExhaustiveDependencies: the estimator reads the live rows, inset index, and cache through refs; its identity must change only with the session/config value, not a fresh config object holding the same value
  const estimateSize = useMemo(
    () =>
      (index: number): number => {
        if (index === endInsetIndexRef.current) return ESTIMATED_END_INSET_HEIGHT;
        const row = rowsRef.current[index];
        if (row === undefined) return ESTIMATED_END_INSET_HEIGHT;
        const context = heightContextFor(row, renderWidth.current ?? viewportWidth());
        return rowHeightCache.get(rowHeightCacheKey(row, context)) ?? estimateTranscriptRowHeight(row, context);
      },
    [heightContext.sessionKey, heightContext.configFingerprint, disclosureScopeId, rowHeightCache],
  );

  const recordMeasuredHeights = (layout: CommittedVirtualListLayout) => {
    const liveWidth = layout.virtualizer.scrollElement?.clientWidth ?? 0;
    const width = liveWidth > 0 ? liveWidth : viewportWidth();
    for (const item of layout.virtualizer.getVirtualItems()) {
      const element = layout.virtualizer.elementsCache.get(item.key);
      if (element === undefined || !element.isConnected) continue;
      const row = rowsRef.current[item.index];
      if (row === undefined) continue;
      rowHeightCache.set(rowHeightCacheKey(row, heightContextFor(row, width)), item.size);
    }
  };

  const disclosureBaselinePendingRef = useRef(false);
  const [baselineRevision, retryAfterDisclosureBaseline] = useReducer((revision: number) => revision + 1, 0);
  const viewRegistration = useTranscriptViewRegistration({
    enabled: surface !== "preview",
    id: viewId ?? `${surface}:${sessionRef ?? disclosureScope}`,
    logicalRef: sessionRef ?? model.ref,
    layout: displayViewport,
    viewKey: configFingerprint(config),
    initialViewCapture,
    readView,
    followingBottom,
    listRef,
    anchorEntries: preparedRowsMatch ? preparedView.anchorEntries : transcriptAnchorEntriesForRows(rows),
    settlement,
    // Include the synthetic rows: the trailing row when present, and the end
    // inset row whenever any content exists. Following-bottom view restores
    // target renderedRowCount - 1 - the inset row - which lands the last turn
    // clear of the floating composer on the phone and is a no-op at its
    // desktop height of 0.
    renderedRowCount: endInsetIndex + 1,
    canRestoreFocus: () => sourcePaneId === undefined || workspaceStore.getState().focusedPaneId === sourcePaneId,
    focusFallback: () => focusFallbackRef.current?.focus(),
    disclosureBaselinePending: disclosureBaselinePendingRef,
    announce: onAnnounceViewChange,
  });

  const renderRow = (row: TranscriptBodyRow, index: number) => {
    const viewProps = {
      index,
      settlement,
      sessionRef,
      renderContext: itemRenderContext,
      thread: hydratedModel,
      exchangeOpeners: openers,
      exchangeClosers: closers,
      agentLabel,
    };
    let content: ReactNode;
    switch (row.kind) {
      case "item":
        content = <TranscriptItemRowView row={row} {...viewProps} />;
        break;
      case "toolRun":
        content = <TranscriptToolRunRowView row={row} {...viewProps} />;
        break;
      case "systemGroup":
        content = <TranscriptSystemGroupRowView row={row} {...viewProps} />;
        break;
      case "intentGroup":
        content = <TranscriptIntentGroupRowView row={row} {...viewProps} />;
        break;
      case "quietYieldGroup":
        content = <TranscriptQuietYieldGroupRowView row={row} {...viewProps} />;
        break;
      case "turnFooter":
        content = <TranscriptTurnFooterRowView row={row} {...viewProps} />;
        break;
      case "seenDivider":
        content = <TranscriptSeenDividerRowView row={row} {...viewProps} />;
        break;
    }
    return (
      <TranscriptRow id={row.id} turnId={rowTurnId(row)}>
        {content}
      </TranscriptRow>
    );
  };

  // biome-ignore lint/correctness/useExhaustiveDependencies: renderRow is derived from the listed dependencies
  const renderSlot = useMemo<RowSlotDescriptor>(() => {
    const endInsetElement = (
      <div
        data-testid="transcript-end-inset"
        data-row-id={END_INSET_ROW_ID}
        aria-hidden="true"
        className={styles.transcriptEndInset}
      />
    );
    return {
      render: (index: number, memoRef: RefObject<RowSlotMemo | undefined>) => {
        if (index === endInsetIndex) {
          memoRef.current = undefined;
          return endInsetElement;
        }
        if (trailingRow !== undefined && index === rows.length) {
          memoRef.current = undefined;
          return (
            <TranscriptRow id={trailingRow.id} turnId={undefined}>
              {trailingRow.content}
            </TranscriptRow>
          );
        }
        const row = rows[index];
        if (!row) throw new Error(`Transcript row ${index} out of range for ${rows.length} rows`);
        const opensExchange = row.kind === "item" ? openers.has(row.item.id) : undefined;
        const closesExchange = row.kind === "item" ? closers.has(row.item.id) : undefined;
        const threadRef =
          row.kind === "toolRun" || row.kind === "intentGroup" || row.kind === "quietYieldGroup"
            ? hydratedModel.ref
            : undefined;
        const threadFingerprint = rowThreadFingerprint(row, hydratedModel);
        const previous = memoRef.current;
        if (
          previous !== undefined &&
          previous.row === row &&
          previous.index === index &&
          previous.opensExchange === opensExchange &&
          previous.closesExchange === closesExchange &&
          previous.threadRef === threadRef &&
          previous.threadFingerprint === threadFingerprint &&
          previous.settlement === settlement &&
          previous.sessionRef === sessionRef &&
          previous.renderContext === itemRenderContext &&
          previous.agentLabel === agentLabel &&
          previous.baselineRevision === baselineRevision
        ) {
          return previous.element;
        }
        const element = renderRow(row, index);
        memoRef.current = {
          row,
          index,
          opensExchange,
          closesExchange,
          threadRef,
          threadFingerprint,
          settlement,
          sessionRef,
          renderContext: itemRenderContext,
          agentLabel,
          baselineRevision,
          element,
        };
        return element;
      },
    };
  }, [
    rows,
    trailingRow,
    endInsetIndex,
    settlement,
    sessionRef,
    itemRenderContext,
    hydratedModel,
    openers,
    closers,
    agentLabel,
    baselineRevision,
  ]);

  const committedKeys = useRef<readonly string[]>([]);
  const trailingId = trailingRow?.id;
  const keys = useMemo(() => {
    const next = rows.map((row) => {
      // A recorded item can inherit its mounted stream's key. Folded runs
      // follow their tail, so comparing just the row ids would miss moves.
      if (row.kind === "item") return settlement.reactKeyFor(row.entry);
      if (row.kind === "toolRun") return toolRunRowKey(row.run);
      return row.id;
    });
    if (trailingId !== undefined) next.push(trailingId);
    if (next.length) next.push(END_INSET_ROW_ID);
    const previous = committedKeys.current;
    return next.length === previous.length && next.every((key, i) => key === previous[i]) ? previous : next;
  }, [rows, settlement, trailingId]);

  const onChange = () => {
    renderWidth.current = undefined;
    try {
      onMeasurementsChange?.();
    } finally {
      viewRegistration.restoreAfterMeasurement();
    }
  };
  const onLayout = (layout: CommittedVirtualListLayout) => {
    layoutRenderTokenRef.current = callbacks.current.renderToken;
    recordMeasuredHeights(layout);
    viewRegistration.restoreAfterLayout(layout);
    syncEdges();
    reportViewport(true);
    requestViewportHydration();
    if (onMeasurementsChange && !viewRegistration.isPlacementPending() && layout.isCurrent())
      onMeasurementsChange(layout);
  };
  // Child layout effects run first. Make the accepted pane callbacks available
  // before those effects, without making their identity a layout input.
  const callbacks = useRef({ onChange, onLayout, renderToken });
  useInsertionEffect(() => {
    callbacks.current = { onChange, onLayout, renderToken };
    committedKeys.current = keys;
  });

  const anchorToEnd = !viewRegistration.hasRetainedPlacement() && !opensAtRow;
  const followEnd = !holdsPlace && followingBottom?.() !== false;
  // biome-ignore lint/correctness/useExhaustiveDependencies: opening, paging, host and display transitions require placement even with unchanged row keys; callbacks read the committed presentation
  const virtualList = useMemo(() => {
    renderWidth.current = portWidth();
    return (
      <VirtualList
        ref={listRef}
        dynamic
        anchorToEnd={anchorToEnd}
        followEnd={followEnd}
        readingPoint={() => {
          const port = listRef?.current?.getScrollElement();
          return port ? readingEntryPoint(port) : undefined;
        }}
        count={keys.length}
        estimateSize={estimateSize}
        getItemKey={(index) => {
          const key = keys[index];
          if (key === undefined) throw new Error(`Transcript key ${index} out of range for ${keys.length} rows`);
          return key;
        }}
        renderRow={(index) => <TranscriptSlot index={index} />}
        onChange={() => callbacks.current.onChange()}
        onLayout={(layout) => callbacks.current.onLayout(layout)}
      />
    );
  }, [keys, listRef, anchorToEnd, followEnd, historyPosition, estimateSize, viewId, readView, displayViewport, config]);

  const list = (
    <section
      ref={focusFallbackRef}
      className={styles.transcriptList}
      data-testid="transcript-virtual-list"
      data-reading-scroll-host=""
      onScrollCapture={(event) => {
        if (event.target === event.currentTarget.firstElementChild) syncEdges();
      }}
      onPointerDownCapture={(event) => {
        const sidebar = activitySidebarStore.getState();
        if (event.button === 0 && !sidebar.open) sidebar.selectOwner(sessionRef ?? model.ref);
      }}
      aria-label="Transcript"
      tabIndex={-1}
    >
      <RowContent.Provider value={renderSlot}>{virtualList}</RowContent.Provider>
    </section>
  );

  let content: ReactNode;
  if (surface === "preview") {
    content = (
      <div data-testid="transcript-preview-flow">
        {rows.map((row, index) => (
          <div key={row.id}>{renderRow(row, index)}</div>
        ))}
      </div>
    );
  } else {
    let transcriptContent: ReactNode;
    if (surface === "live") {
      transcriptContent = (
        <FlowOverlay
          top={loadOlderRow}
          pill={liveOverlay}
          attentionOverlay={attentionOverlay}
          onOverlayHeightChange={onOverlayHeightChange}
        >
          <TranscriptColumn>
            {list}
            {trailingContent}
          </TranscriptColumn>
        </FlowOverlay>
      );
    } else {
      transcriptContent = (
        <>
          {loadOlderRow}
          <TranscriptColumn>
            {list}
            {trailingContent}
          </TranscriptColumn>
        </>
      );
    }
    content = <div className={styles.transcriptBody}>{transcriptContent}</div>;
  }

  return (
    <TranscriptActivityProvider
      config={config}
      projection={projection}
      eligibleDisclosureIds={eligibleDisclosureIds}
      fullBaselineDisclosureIds={fullBaselineDisclosureIds}
      baselinePendingRef={disclosureBaselinePendingRef}
      onBaselineCommit={retryAfterDisclosureBaseline}
      surface={surface}
      sessionRef={sessionRef}
      disclosureScope={disclosureScope}
      thread={hydratedModel}
      sourcePaneId={sourcePaneId}
    >
      <BodyHydrationProvider hydrator={hydrator}>{content}</BodyHydrationProvider>
    </TranscriptActivityProvider>
  );
}
