import type { RefObject } from "react";
import type { VirtualListHandle } from "../../../../widgets";
import type { TranscriptReadView } from "../transcriptReadView";
import { isAtBottom, readScrollMetrics, type ScrollMetrics } from "./scrollMetrics";
import type { CapturedTranscriptView } from "./transcriptViewRegistry";

export interface ViewAnchorPosition {
  id: string;
  /** Item position in the unfiltered transcript; shared across every representation. */
  sourceIndex: number;
  /** The source item this anchor stands for, stable across views that name it
   * by different ids (a recorded transcript key in Tools, `intent:<item id>`
   * in Intent). Focus restoration matches it after a detail change. */
  sourceItemId?: string;
  /** VirtualList row containing this entry. */
  index: number;
  /** Row top relative to the scroll viewport top. */
  offset: number;
  /** Measured entry height; used to identify content crossing the viewport top. */
  height?: number;
  /** User/agent content survives every focused representation. */
  isMessage: boolean;
  /** For a folded tool run (toolRuns.ts): the entry ids it stands in for. A
   * capture on any of them resolves to this anchor. */
  members?: readonly string[];
  /** The anchor's box was measured on its closed disclosure summary. */
  closedGroup?: true;
  /** Virtual row key of the row that owns this entry. A row keyed by its
   * leader (an intent or quiet-yield group) changes when a prepend adds
   * actions ahead of it, so a held member's row no longer matches. */
  rowKey?: string;
}

export interface ViewAnchor {
  id: string;
  sourceIndex: number;
  offset: number;
  isMessage: boolean;
  /** Entry ids a closed group summary stands in for (TurnBlock's
   * data-view-anchor-members). Its own id is one of them. */
  members?: readonly string[];
  /** Captured while the group was already a closed summary. */
  closedGroup?: true;
}

export interface RestoredViewAnchor {
  id: string;
  index: number;
  offset: number;
}

/** The part of a mounted stream's settlement handoff an anchor lookup needs:
 * a stream id captured before the round was recorded still names the reply
 * that replaced it. */
export interface AnchorSettlement {
  resolveAnchorId(id: string): string;
}

export function captureTopAnchor(position: ViewAnchorPosition): ViewAnchor {
  return {
    id: position.id,
    sourceIndex: position.sourceIndex,
    offset: position.offset,
    isMessage: position.isMessage,
    ...(position.members ? { members: position.members } : {}),
    ...(position.closedGroup ? { closedGroup: true } : {}),
  };
}

// The rendered position that stands for a captured anchor's source item. One
// source item wears a different id per view - intent:<id> in Intent, <id> in
// Tools/Full, tools:<id>:… for a summary, run:<id> once it folds - so after
// the literal id, match the source identity (sourceIdentity strips the view
// prefixes) with the source index agreeing where the capture carries one,
// then a folded run whose members explicitly carry the item (roborev on PR
// #947). Membership outranks the index fallback: a split-turn prepend can put
// an unrelated item at the captured index while the run still names the call
// the reader was on.
export function positionForAnchor(
  anchor: { id: string; sourceIndex?: number },
  positions: readonly ViewAnchorPosition[],
  settlement?: AnchorSettlement,
): ViewAnchorPosition | undefined {
  // A capture made while a reply was still streaming names the stream slot.
  // The projection has since recorded the reply under its own stable key, so
  // resolve the id through the settlement handoff before matching.
  const anchorId = settlement?.resolveAnchorId(anchor.id) ?? anchor.id;
  const exact = positions.find((position) => position.id === anchorId);
  if (exact) return exact;
  const identity = sourceIdentity(anchorId);
  const sameSource = positions.find(
    (position) =>
      sourceIdentity(position.id) === identity &&
      (anchor.sourceIndex === undefined || position.sourceIndex === anchor.sourceIndex),
  );
  if (sameSource) return sameSource;
  // A folded run's members are the entries it stands in for. Resolve them
  // before the positional fallback: a prepend can occupy the captured source
  // index, and the run's own member list still identifies the reader's call.
  const member = positions.find((position) =>
    position.members?.some((candidate) => candidate === anchorId || sourceIdentity(candidate) === identity),
  );
  if (member) return member;
  // A view change renames one source item: Intent names an action
  // `intent:<item id>` while Tools names the recorded item by its transcript
  // key. The projection's source index names the source item in every
  // representation, so it resolves the pair their ids cannot when no member
  // list names it.
  if (anchor.sourceIndex !== undefined) {
    const sameIndex = positions.find((position) => position.sourceIndex === anchor.sourceIndex);
    if (sameIndex) return sameIndex;
  }
  return undefined;
}

export function restoreTopAnchor(
  anchor: ViewAnchor,
  positions: readonly ViewAnchorPosition[],
  settlement?: AnchorSettlement,
): RestoredViewAnchor | undefined {
  const same = positionForAnchor(anchor, positions, settlement);
  if (same) return { id: same.id, index: same.index, offset: anchor.offset };

  const nearest = positions
    .filter((position) => position.isMessage)
    .sort((a, b) => {
      const distance = Math.abs(a.sourceIndex - anchor.sourceIndex) - Math.abs(b.sourceIndex - anchor.sourceIndex);
      // Equal-distance ties resolve to the preceding message, keeping the
      // content the reader just passed rather than skipping forward.
      return distance || a.sourceIndex - b.sourceIndex;
    })[0];
  return nearest ? { id: nearest.id, index: nearest.index, offset: anchor.offset } : undefined;
}

export function readAnchorPositions(el: HTMLElement): ViewAnchorPosition[] {
  const viewportTop = el.getBoundingClientRect().top;
  return Array.from(el.querySelectorAll<HTMLElement>("[data-view-anchor-id]")).map((row, renderedIndex) => {
    const summary = closedGroupSummary(row);
    const closedGroup =
      summary !== undefined ||
      row.querySelector(
        'details[data-testid="quiet-yield-group"]:not([open]), details[data-testid="system-notice-group"]:not([open])',
      ) !== null;
    const rect = (summary ?? row).getBoundingClientRect();
    const sourceIndex = Number(row.dataset.viewAnchorSourceIndex ?? renderedIndex);
    const members = row.dataset.viewAnchorMembers;
    const sourceItemId = row.dataset.viewAnchorSourceItem;
    return {
      id: row.dataset.viewAnchorId ?? "",
      sourceIndex,
      ...(sourceItemId ? { sourceItemId } : {}),
      index: Number(row.dataset.viewAnchorIndex ?? sourceIndex),
      offset: rect.top - viewportTop,
      height: rect.height,
      isMessage: row.dataset.viewAnchorMessage === "true",
      ...(members ? { members: members.split(",") } : {}),
      ...(closedGroup ? { closedGroup: true } : {}),
    };
  });
}

// The share of the viewport a reader's own message may take above the divider
// before the opening drops it: past this the reply would start too far down.
const OPENING_CONTEXT_SHARE = 0.4;

/** Where a session opening at its unseen reply lands, as an offset from the
 * top of the scroll port's viewport; undefined while the row holding the
 * divider is not rendered. The landing is the top of the divider's turn - the
 * turn's first row, found by the `data-turn-id` every item-level row carries -
 * so the reader's own message gives the reply its context, unless that message
 * is long enough to push the divider down the viewport: then it is the
 * divider itself. */
export function unseenReplyLandingOffset(port: HTMLElement): number | undefined {
  const divider = port.querySelector<HTMLElement>("[data-seen-divider]");
  if (!divider) return undefined;
  const portTop = port.getBoundingClientRect().top;
  const dividerTop = divider.getBoundingClientRect().top - portTop;
  const turnId = divider.dataset.turnId ?? divider.closest<HTMLElement>("[data-turn-id]")?.dataset.turnId;
  if (turnId === undefined) return dividerTop;
  // Rows are siblings, not one wrapper, so the turn's top is its FIRST row in
  // document order - the user message that opened it.
  const firstRow = Array.from(port.querySelectorAll<HTMLElement>("[data-turn-id]")).find(
    (row) => row.dataset.turnId === turnId,
  );
  if (!firstRow) return dividerTop;
  const turnTop = firstRow.getBoundingClientRect().top - portTop;
  return dividerTop - turnTop <= port.clientHeight * OPENING_CONTEXT_SHARE ? turnTop : dividerTop;
}

export function topVisiblePosition(positions: readonly ViewAnchorPosition[]): ViewAnchorPosition | undefined {
  // Overscan entries are rendered above the viewport. The anchor is the entry
  // whose measured box actually crosses the viewport top, not the first DOM
  // entry and not merely the first entry whose top happens to be nonnegative.
  const crossing = positions
    .filter((position) => position.offset <= 0 && position.offset + (position.height ?? 0) > 0)
    .sort((a, b) => b.offset - a.offset)[0];
  if (crossing) return crossing;
  return positions.filter((position) => position.offset >= 0).sort((a, b) => a.offset - b.offset)[0];
}

/**
 * The entry that holds the reader's reading point: the innermost rendered
 * entry whose box crosses the viewport top, read from the anchors themselves
 * rather than from the list's cached row geometry. A transcript row bundles
 * many entries, so a row can grow under the reader without moving the entry
 * they are reading.
 */
export function readingEntryPoint(
  el: HTMLElement,
):
  | { row: number; id: string; offset: number; offsetInRow: number; height: number; width: number; viewport: number }
  | undefined {
  const viewport = el.getBoundingClientRect();
  let best: { entry: HTMLElement; rect: DOMRect } | undefined;
  for (const node of el.querySelectorAll<HTMLElement>("[data-view-anchor-id]")) {
    // In document order only a descendant can displace a crossing entry.
    // A visible fallback must still yield to a later crossing anywhere.
    const crossing = best !== undefined && best.rect.top <= viewport.top;
    const nested = best?.entry.contains(node);
    if (crossing && !nested) break;
    const rect = node.getBoundingClientRect();
    if (rect.bottom <= viewport.top || rect.top >= viewport.bottom || rect.width <= 0 || rect.height <= 0) continue;
    if (best && rect.top > viewport.top && (crossing || !nested)) continue;
    if (node.getClientRects().length === 0) continue;
    best = { entry: node, rect };
  }
  if (!best) return undefined;
  const { entry, rect } = best;
  const index = entry.dataset.viewAnchorIndex;
  if (index === undefined) return undefined;
  const rowElement = entry.closest<HTMLElement>("[data-row-id]");
  return {
    row: Number(index),
    id: entry.dataset.viewAnchorId ?? "",
    offset: rect.top - viewport.top,
    offsetInRow: rect.top - (rowElement?.getBoundingClientRect().top ?? rect.top),
    height: rect.height,
    width: el.clientWidth,
    viewport: el.clientHeight,
  };
}

interface CapturedFocusMetadata {
  readonly anchorId: string;
  readonly sourceIdentity: string;
  readonly sourceItemId?: string;
  readonly sourceIndex?: number;
  readonly descendantPath: readonly number[];
  readonly element: HTMLElement;
}

const capturedAnchorMetadata = new WeakMap<CapturedTranscriptView, ViewAnchor>();
const capturedFocusMetadata = new WeakMap<CapturedTranscriptView, CapturedFocusMetadata>();
export const retainedPlacements = new WeakMap<HTMLElement, { logicalRef?: string; captured: CapturedTranscriptView }>();

function sourceIdentity(id: string): string {
  if (id.startsWith("intent:")) return id.slice("intent:".length);
  // A folded tool run's anchor is its first entry's id under the run prefix
  // (toolRuns.ts): a focus captured on that entry before the turn settled
  // still resolves to the run it folded into.
  if (id.startsWith("run:")) return id.slice("run:".length);
  if (id.startsWith("tools:")) return id.slice("tools:".length).split(":")[0] ?? id;
  // A system notice group's mounted notices wear member ids under this prefix
  // (TurnBlock's memberIdFor) so they stay distinct from the group's own
  // anchor, which keeps the leader's key for Find.
  if (id.startsWith("system-group-member:")) return id.slice("system-group-member:".length);
  return id;
}

function descendantPath(root: HTMLElement, element: HTMLElement): readonly number[] {
  const path: number[] = [];
  let current: HTMLElement = element;
  while (current !== root) {
    const parent = current.parentElement;
    if (!parent) return [];
    const index = Array.from(parent.children).indexOf(current);
    if (index < 0) return [];
    path.unshift(index);
    current = parent;
  }
  return path;
}

function descendantAtPath(root: HTMLElement, path: readonly number[]): HTMLElement | undefined {
  let current: HTMLElement = root;
  for (const index of path) {
    const next = current.children[index];
    if (!next) return undefined;
    if (!(next instanceof HTMLElement)) return undefined;
    current = next;
  }
  return current;
}

function isFocusableDescendant(element: HTMLElement): boolean {
  return element.matches("button, summary, a[href], input, select, textarea, [tabindex]");
}

function sourceIndexFromDataset(element: HTMLElement): number | undefined {
  const value = Number(element.dataset.viewAnchorSourceIndex);
  return Number.isSafeInteger(value) ? value : undefined;
}

function focusMetadataFor(el: HTMLElement): CapturedFocusMetadata | undefined {
  const active = el.ownerDocument.activeElement;
  if (!(active instanceof HTMLElement) || active === el || !el.contains(active)) return undefined;
  const anchor = Array.from(el.querySelectorAll<HTMLElement>("[data-view-anchor-id]")).find(
    (candidate) => candidate === active || candidate.contains(active),
  );
  const anchorId = anchor?.dataset.viewAnchorId;
  if (!anchor || !anchorId) return undefined;
  const sourceItemId = anchor.dataset.viewAnchorSourceItem;
  return {
    anchorId,
    sourceIdentity: sourceIdentity(anchorId),
    ...(sourceItemId ? { sourceItemId } : {}),
    sourceIndex: sourceIndexFromDataset(anchor),
    descendantPath: descendantPath(anchor, active),
    element: active,
  };
}

/** Capture the state that must survive a projected transcript replacement. */
export function captureElementView(
  el: HTMLElement,
  measure: (element: HTMLElement) => ScrollMetrics = readScrollMetrics,
  measureAnchors: (element: HTMLElement) => ViewAnchorPosition[] = readAnchorPositions,
  positioningRevision?: number,
  followingBottomIntent = false,
): CapturedTranscriptView {
  const metrics = measure(el);
  const scrollable = Math.max(0, metrics.scrollHeight - metrics.clientHeight);
  const firstVisible = topVisiblePosition(measureAnchors(el));
  const focusMetadata = focusMetadataFor(el);
  const captured: CapturedTranscriptView = {
    anchorId: firstVisible?.id,
    anchorOffset: firstVisible?.offset ?? 0,
    normalizedOffset: scrollable > 0 ? metrics.scrollTop / scrollable : 0,
    // The sample can be a measurement frame short of the end; the owner's
    // intent keeps a following capture on the end through a reflow.
    followingBottom: followingBottomIntent || isAtBottom(metrics),
    focusedEntryId: focusMetadata?.anchorId,
    ...(positioningRevision !== undefined ? { positioningRevision } : {}),
    ...(firstVisible?.height && firstVisible.height > 0 && el.clientWidth > 0 && el.clientHeight > 0
      ? {
          readingPoint: {
            entryHeight: firstVisible.height,
            viewportHeight: el.clientHeight,
            viewportWidth: el.clientWidth,
          },
        }
      : {}),
  };
  if (firstVisible) capturedAnchorMetadata.set(captured, captureTopAnchor(firstVisible));
  if (focusMetadata) capturedFocusMetadata.set(captured, focusMetadata);
  return captured;
}

export function captureTranscriptFocus(
  el: HTMLElement,
  captured: CapturedTranscriptView,
  followingBottomIntent = false,
): CapturedTranscriptView {
  const focusMetadata = focusMetadataFor(el);
  // Pending geometry preserves the reading point, but focus can move in the rendered view.
  const next = {
    ...captured,
    ...(followingBottomIntent ? { followingBottom: true } : {}),
    focusedEntryId: focusMetadata?.anchorId,
  };
  const anchorMetadata = capturedAnchorMetadata.get(captured);
  if (anchorMetadata) capturedAnchorMetadata.set(next, anchorMetadata);
  if (focusMetadata) capturedFocusMetadata.set(next, focusMetadata);
  return next;
}

export function readingPointOffset(
  captured: CapturedTranscriptView,
  entryHeight: number,
  viewportHeight: number,
  viewportWidth: number,
): number {
  const point = captured.readingPoint;
  if (!point || captured.anchorOffset > 0) return captured.anchorOffset;
  // A viewport-height-only change leaves the entry as it was, so the reading
  // line stays exactly where it was. An entry that changed height at the same
  // width (a disclosure, say) still takes the bounded rules below.
  if (point.viewportWidth === viewportWidth && point.entryHeight === entryHeight) return captured.anchorOffset;
  const oldDepth = Math.max(0, point.entryHeight - point.viewportHeight);
  if (-captured.anchorOffset > oldDepth) {
    // The entry's top is above the viewport and its tail is showing, so the
    // reader is reading where it ends: keep that end where it was rather than
    // filling the pane with the entry.
    const tail = point.entryHeight + captured.anchorOffset;
    return Math.min(0, tail - entryHeight);
  }
  const progress = oldDepth === 0 ? 0 : -captured.anchorOffset / oldDepth;
  const newDepth = Math.max(0, entryHeight - viewportHeight);
  return progress === 0 || newDepth === 0 ? 0 : -progress * newDepth;
}

export function anchorFromCapture(
  captured: CapturedTranscriptView,
  candidates: readonly ViewAnchorPosition[],
  settlement?: AnchorSettlement,
): ViewAnchor | undefined {
  const metadata = capturedAnchorMetadata.get(captured);
  // A capture made while a reply was still streaming names its slot; the
  // recorded reply it became is what the restored rows carry.
  if (metadata)
    return settlement === undefined ? metadata : { ...metadata, id: settlement.resolveAnchorId(metadata.id) };
  if (captured.anchorId === undefined) return undefined;
  const source = positionForAnchor({ id: captured.anchorId }, candidates, settlement);
  if (!source) return undefined;
  return captureTopAnchor({ ...source, offset: captured.anchorOffset });
}

// A folded run's anchor answers for every entry it folded (its members): a
// focus captured on the third call of a run that has since folded restores to
// the run - its summary when closed, the row itself when open.
function membersMatch(members: readonly string[] | undefined, metadata: CapturedFocusMetadata): boolean {
  return (
    members?.some((member) => member === metadata.anchorId || sourceIdentity(member) === metadata.sourceIdentity) ??
    false
  );
}

function focusCandidateMatches(candidate: ViewAnchorPosition, metadata: CapturedFocusMetadata): boolean {
  if (candidate.id === metadata.anchorId) return true;
  if (membersMatch(candidate.members, metadata)) return true;
  if (metadata.sourceItemId !== undefined && candidate.sourceItemId === metadata.sourceItemId) return true;
  if (sourceIdentity(candidate.id) !== metadata.sourceIdentity) return false;
  return metadata.sourceIndex === undefined || candidate.sourceIndex === metadata.sourceIndex;
}

function focusNodeMatches(candidate: HTMLElement, metadata: CapturedFocusMetadata): boolean {
  if (candidate.dataset.viewAnchorId === metadata.anchorId) return true;
  if (membersMatch(candidate.dataset.viewAnchorMembers?.split(","), metadata)) return true;
  const sourceItemId = candidate.dataset.viewAnchorSourceItem;
  if (metadata.sourceItemId !== undefined && sourceItemId === metadata.sourceItemId) return true;
  if (sourceIdentity(candidate.dataset.viewAnchorId ?? "") !== metadata.sourceIdentity) return false;
  const sourceIndex = sourceIndexFromDataset(candidate);
  return metadata.sourceIndex === undefined || sourceIndex === undefined || sourceIndex === metadata.sourceIndex;
}

// A closed disclosure that owns the anchor: a folded tool run and an intent
// group each wrap their own <details> in one anchor that lists its members
// (TurnBlock's foldedAnchorFor), and their entries mount only while open, so
// while closed the summary is the thing to measure and focus.
function closedGroupSummary(anchor: HTMLElement): HTMLElement | undefined {
  const summary = anchor.querySelector(
    ':scope > details:is([data-testid="tool-run"], [data-testid="intent-group"]):not([open]) > summary',
  );
  return summary instanceof HTMLElement ? summary : undefined;
}

function focusAnchor(anchor: HTMLElement, metadata: CapturedFocusMetadata): boolean {
  const summary = closedGroupSummary(anchor);
  if (summary) {
    summary.focus();
    if (summary.ownerDocument.activeElement === summary) return true;
  }
  if (metadata.element.isConnected && anchor.contains(metadata.element)) {
    metadata.element.focus();
    if (metadata.element.ownerDocument.activeElement === metadata.element) return true;
  }
  const descendant = descendantAtPath(anchor, metadata.descendantPath);
  if (descendant && isFocusableDescendant(descendant)) {
    descendant.focus();
    if (descendant.ownerDocument.activeElement === descendant) return true;
  }
  // Production anchors are divs. Make only this programmatic fallback
  // focusable; tab order remains unchanged because -1 is not tabbable.
  anchor.tabIndex = -1;
  anchor.focus();
  return anchor.ownerDocument.activeElement === anchor;
}

type FocusRestoreResult = "not-focused" | "restored" | "waiting" | "missing";

export function focusCapturedEntry(
  el: HTMLElement,
  captured: CapturedTranscriptView,
  candidates: readonly ViewAnchorPosition[],
  listRef: RefObject<VirtualListHandle | null> | undefined,
  pending: PendingTranscriptViewRestore,
  settlement?: AnchorSettlement,
): FocusRestoreResult {
  if (captured.focusedEntryId === undefined) return "not-focused";
  const rawMetadata =
    capturedFocusMetadata.get(captured) ??
    ({
      anchorId: captured.focusedEntryId,
      sourceIdentity: sourceIdentity(captured.focusedEntryId),
      descendantPath: [],
      element: el.ownerDocument.activeElement instanceof HTMLElement ? el.ownerDocument.activeElement : el,
    } satisfies CapturedFocusMetadata);
  const resolvedAnchorId = settlement?.resolveAnchorId(rawMetadata.anchorId) ?? rawMetadata.anchorId;
  const resolvedSourceItemId =
    rawMetadata.sourceItemId === undefined
      ? undefined
      : (settlement?.resolveAnchorId(rawMetadata.sourceItemId) ?? rawMetadata.sourceItemId);
  const metadata: CapturedFocusMetadata = {
    ...rawMetadata,
    anchorId: resolvedAnchorId,
    sourceIdentity: sourceIdentity(resolvedAnchorId),
    ...(resolvedSourceItemId === undefined ? {} : { sourceItemId: resolvedSourceItemId }),
  };
  const focused = Array.from(el.querySelectorAll<HTMLElement>("[data-view-anchor-id]")).find((candidate) =>
    focusNodeMatches(candidate, metadata),
  );
  if (focused) {
    return focusAnchor(focused, metadata) ? "restored" : "missing";
  }

  const logicalFocus = candidates.find((candidate) => focusCandidateMatches(candidate, metadata));
  if (logicalFocus) {
    if (!pending.focusScrollRequested && listRef?.current) {
      pending.focusScrollRequested = true;
      listRef.current.scrollToIndex(logicalFocus.index, { align: "start" });
      return "waiting";
    }
    if (!pending.focusScrollRequested) return "missing";
    // The list was asked to bring the candidate's row into view. A rendered
    // row with no matching anchor means the anchor is hidden by a closed
    // disclosure: waiting cannot mount it, and the section fallback takes over.
    const row = el.querySelector<HTMLElement>(`[data-index="${logicalFocus.index}"]`);
    return row === null ? "waiting" : "missing";
  }
  return "missing";
}

export interface PendingTranscriptViewRestore {
  readonly captured: CapturedTranscriptView;
  readonly readView?: TranscriptReadView;
  readonly positioningRevision?: number;
  readonly restoreFocus: boolean;
  target?: RestoredViewAnchor;
  scrollRequested: boolean;
  anchorRestored: boolean;
  focusScrollRequested: boolean;
  viewportReflow: boolean;
}

export interface PendingViewAnchor {
  anchor: ViewAnchor | undefined;
  proportion: number;
  target?: RestoredViewAnchor;
  scrollRequested?: boolean;
  /** Set for a session opening at its unseen reply: the row holding the seen
   * divider, which the landing puts at the top of the viewport. */
  openingRow?: number;
  /** The opening row request was re-issued after the list could place rows. */
  rowPlacementRetried?: boolean;
}
