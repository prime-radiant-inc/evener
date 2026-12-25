// useTranscriptScroll: the transcript pane's one scroll-behavior hook -
// stick-to-bottom, the new-content pill's count/needs-you state, near-top
// loadOlder triggering, and view-mode scroll-anchor capture/restore. Kept
// as a single hook (rather than several independently-attaching ones)
// because every one of these concerns reads and reacts to the SAME scroll
// element and the SAME "did the turn/item shape change" signal - splitting
// them would mean multiple native scroll listeners racing on one DOM node
// for no benefit.
//
// What this hook deliberately does NOT own anymore: raw scroll-position
// COMPENSATION. Prepend (loadOlder) anchoring, estimate->measured settle
// correction, and follow-on-append are the VirtualList's own job since it
// grew an end-anchor (widgets/virtuallist's anchorToEnd, backed by
// virtual-core 3.17's anchorTo:"end" + followOnAppend): the virtualizer
// reads REAL DOM geometry at the moment of the mutation, where this hook's
// hand-rolled scrollTop math had to trust estimated sizes and could strand
// a freshly-opened session mid-transcript (or mis-time a yank). Doing both
// would double-compensate every prepend.
//
// Design notes:
//  - "At bottom before the mutation" is measured continuously by the native
//    scroll listener into wasAtBottomRef, NOT re-measured inside the
//    content-changed effect (which runs AFTER the DOM already committed the
//    new turns/items) - the ref always reflects the last REAL scroll
//    position, which is inherently "pre-mutation" relative to whatever
//    content change happens next.
//  - `measure` is the injectable seam for geometry (jsdom performs no real
//    layout - see scrollMetrics.ts and VirtualList's own test suite doc
//    comment); production defaults to reading the real DOM, tests
//    substitute a controlled fake.
//  - A prepend is detected by diffing the FIRST turn's id across renders,
//    not an out-of-band "a loadOlder call is in flight" flag: a live append
//    can land while a loadOlder request is still in flight, and diffing the
//    data's own shape stays correct regardless of that interleaving.

import { comparePositions, type ThreadItemPosition, type ThreadModel, type TurnModel } from "@evener/appwire-client";
import { type RefObject, useCallback, useLayoutEffect, useMemo, useReducer, useRef, useState } from "react";
import { useStore } from "zustand";
import { threadsStore } from "../../../../stores/threads";
import type { CommittedVirtualListLayout, VirtualListHandle } from "../../../../widgets";
import { stableItemKey } from "../stableEntryKey";
import { isDormantTranscript } from "../transcriptVisibility";
import { asTurnError } from "../turnFailure";
import {
  contentGrewBelowViewport,
  contentIsUnmeasured,
  isAtBottom,
  isEndBelowFold,
  isWithinLookahead,
  portGeometryTargets,
  readScrollMetrics,
  type ScrollMetrics,
  shouldAutoLoadOlder,
} from "./scrollMetrics";
import { failedTurnCount, isAttentionWorthy, isFailedTurn, totalItemCount } from "./scrollPredicates";
import { type CapturedTranscriptView, retainTranscriptView } from "./transcriptViewRegistry";
import { readerScrollInput, useReaderGestures } from "./useReaderGestures";
import {
  type AnchorSettlement,
  captureTopAnchor,
  type PendingViewAnchor,
  readAnchorPositions,
  restoreTopAnchor,
  retainedPlacements,
  topVisiblePosition,
  unseenReplyLandingOffset,
  type ViewAnchorPosition,
} from "./viewAnchor";

export interface UseTranscriptScrollOptions {
  ref: string;
  /** Mounted pane lifetime, including same-view model reloads. */
  viewId?: string;
  keepViewRemount?: () => boolean;
  model: ThreadModel | undefined;
  /** Live failures can arrive outside the displayed window. */
  tail?: ThreadModel;
  listRef: RefObject<VirtualListHandle | null>;
  loadOlder: (reason?: "fill") => Promise<void>;
  cancelOlder?: () => void;
  /** Injectable measurement seam - defaults to the real DOM (readScrollMetrics). */
  measure?: (el: HTMLElement) => ScrollMetrics;
  /** Identity of the currently rendered transcript representation. */
  viewKey?: string;
  /** A retained reader restores its measured view instead of landing fresh at the end. */
  initialViewCapture?: CapturedTranscriptView;
  /**
   * The row holding the seen divider, when this open should land there
   * instead of at the end: the session has a finished reply the reader has
   * not seen. Read once per opened session; a reader with a retained place of
   * their own keeps it.
   */
  openAtRow?: number;
  /** Injectable seam for where the unseen reply's landing sits relative to
   * the viewport top; undefined while its row is not rendered. */
  measureUnseenLanding?: (el: HTMLElement) => number | undefined;
  onReaderIntent?: () => void;
  onReaderMovement?: (beforeOffset: number) => void;
  /** Injectable stable-entry geometry seam; production reads data-view-anchor elements. */
  measureAnchors?: (el: HTMLElement) => ViewAnchorPosition[];
  /** All entries in the active representation, including those in virtualized-out rows. */
  anchorEntries?: readonly Omit<ViewAnchorPosition, "offset" | "height">[];
  /** First positioned item the active detail level shows, even if offscreen. */
  firstRenderedPosition?: ThreadItemPosition;
  /** Resolves a pre-settlement stream anchor id to the recorded item's key. */
  settlement?: AnchorSettlement;
  /** Number of rows in the active transformed representation. */
  renderedRowCount?: number;
  /** Source turn id to active transformed-row index. */
  sourceTurnRowIndexes?: ReadonlyMap<string, number>;
  /**
   * The session pane's pending-questions dock is a virtual row
   * (TranscriptBody's trailingRow), and an in-progress ask_user item
   * COMPLETING activates it without any turn/item shape change - neither
   * itemCount nor firstTurnId nor failedTurns moves, so the content-changed
   * effect never fires for it. This option carries the dock's own pending
   * signal (askDockStore via Session.tsx's useAskDockPending) so the hook
   * can treat its rising edge as new content: a reader who is not at the
   * bottom gets the new-content pill (needs-you styling comes free -
   * isAttentionWorthy reads the wire's askPending), and jumpToBottom lands
   * on the dock row because renderedRowCount counts it (same PR's count
   * fix). A reader at the bottom gets nothing: the end-anchored list
   * already followed the appended row into view.
   */
  askDockPending?: boolean;
  /**
   * The dock pending set's activation counter (askDockStore's
   * activationEpoch). The pill edge keys on THIS, not the boolean: a
   * snapshot resync can atomically replace the pending set (old batch
   * answered elsewhere, new one pending) without the boolean ever leaving
   * true, and that replacement is exactly the moment a scrolled-away reader
   * most needs the pill. Same-set additions don't bump it - the reader was
   * already told.
   */
  askDockActivationEpoch?: number;
  /** Whether a pending trailing row (held steering, queued, sending, or a
   * durable failure family) mounts an otherwise dormant transcript. */
  pendingRowsVisible?: boolean;
  /** Newer history exists beyond this view's bounded window, so touching the
   * window bottom is not the live tail. */
  hasNewer?: boolean;
  /** Returns this view's bounded window to the warm live tail; present while a page is held. */
  returnToLive?: () => void;
  /**
   * The held-steering ghost stack's arrival counter (Session's
   * usePendingArrivalEpoch). Same role as askDockActivationEpoch: a held steer
   * APPEARING changes no turn/item shape, so this carries the arrival edge
   * for the pill. Removals never bump it (announced, not counted), so a
   * departure leaves the pill alone.
   */
  heldEpoch?: number;
}

// How close to its target an unseen-reply landing counts as placed: scroll
// offsets round to the device pixel.
const LANDING_TOLERANCE_PX = 1.5;

// The end-anchored VirtualList owns the transcript's position; this is the one
// call that tells it "the end". The mount landing, an append's follow, and a
// leading-edge change's re-target all make exactly this request.
function scrollToLastRow(listRef: RefObject<VirtualListHandle | null>, count: number): void {
  if (count > 0) listRef.current?.scrollToIndex(count - 1, { align: "end" });
}

/** Where the anchored failed turn sits relative to the scroll port's visible
 * box: `undefined` when nothing in the viewport can say. */
interface ErrorAnchorPlacement {
  intersects: boolean;
  above: boolean;
}

/**
 * Whether the anchored failed turn's own `[data-turn-error]` end cap (or, for a
 * row that renders the failure inline, the row itself) is inside the scroll
 * port's box, and if not, whether it sits above it.
 *
 * The rendered range is only a proxy: a row can be inside the virtualizer's
 * overscan and still be off screen, and the error cap can be taller or shorter
 * than its row. Real rects decide it whenever the anchor's row is mounted.
 *
 * A handle that has no `[data-index]` rows at all (unit tests' bare fake list,
 * or a virtualizer that has not rendered yet) has no rects to read, so the
 * measured visible range answers instead, as this check did before the end cap
 * existed.
 */
function errorAnchorPlacement(
  port: HTMLElement,
  anchor: number,
  range: { startIndex: number; endIndex: number } | null,
): ErrorAnchorPlacement | undefined {
  if (port.querySelector("[data-index]") === null) {
    if (range === null) return undefined;
    return { intersects: anchor >= range.startIndex && anchor <= range.endIndex, above: anchor < range.startIndex };
  }
  const row = port.querySelector<HTMLElement>(`[data-index="${anchor}"]`);
  if (row === null) {
    // Not mounted: the range still says which side of the viewport it is on.
    if (range === null) return undefined;
    return { intersects: false, above: anchor < range.startIndex };
  }
  const target = row.querySelector<HTMLElement>("[data-turn-error]") ?? row;
  const rect = target.getBoundingClientRect();
  const portRect = port.getBoundingClientRect();
  return {
    intersects: rect.bottom > portRect.top && rect.top < portRect.bottom,
    above: rect.bottom <= portRect.top,
  };
}

/** The stable identity of the first item in the first turn that has one. */
function firstItemIdentity(turns: readonly TurnModel[]): string | undefined {
  for (const turn of turns) {
    const first = turn.items[0];
    if (first !== undefined) return stableItemKey(first);
  }
  return undefined;
}

/** Where an item's stable identity sits in `turns`: its turn and how many
 * items precede it. */
function itemsBefore(turns: readonly TurnModel[], key: string) {
  let itemCount = 0;
  for (const [turnIndex, turn] of turns.entries()) {
    for (const each of turn.items) {
      if (stableItemKey(each) === key) return { turnIndex, itemCount, position: each.position };
      itemCount += 1;
    }
  }
  return undefined;
}

export interface UseTranscriptScrollResult {
  /** Items rendered since the reader last was at (or returned to) the bottom. */
  pillCount: number;
  /** True whenever the jump-to-latest pill should be on offer: the reader is
   * away from the bottom (even with nothing new - the pill is a scroll-
   * position affordance first, per docs/web-ui/decisions.md's "a
   * jump-to-latest pill when scrolled up"), OR unseen items/failures are
   * pending. Sourced from real DOM geometry in the scroll listener, so a
   * jump that lands short leaves it true instead of stranding the reader. */
  pillVisible: boolean;
  /** True while the pill is showing AND the thread is currently attention-worthy
   * (askPending, or a status the pane's own Cadence mapping treats as needs-you) -
   * recomputed live every render, so a later status flip upgrades the pill
   * in place even if it lands after the reader scrolled away or after the
   * content that produced it. */
  pillNeedsYou: boolean;
  /** True while a failed turn the reader hasn't seen yet is anchored (see
   * "the error anchor" below) - outranks pillNeedsYou per the pinned
   * contract (contracts-transcript-scroll-liveness.md §5: "error outranks
   * a simultaneous needs-you state"). Exposed independently of
   * pillNeedsYou rather than pre-resolved here: precedence is a rendering
   * decision for whoever consumes both (NewContentPill), not this hook's
   * job to collapse into one value. */
  pillError: boolean;
  /** Direction for the NewContentPill's chevron arrow. "up" when the error
   * anchor (if active) is above the current viewport, "down" otherwise
   * (normal case: new content below, or no error anchor). */
  pillArrowDirection: "up" | "down";
  /** Whether the reader follows the bottom; reflow captures preserve this. */
  isFollowingBottom: () => boolean;
  /** Scrolls to the last turn and clears the pill's count/error state -
   * unless an error anchor is active, in which case it jumps to THAT turn's
   * index instead (see "the error anchor" below). The pill's VISIBILITY is
   * not cleared by the click itself: it stays on offer until the landing's
   * scroll event (or an at-bottom measurement at click time) confirms
   * arrival. Also the target for a manual click on NewContentPill. */
  jumpToBottom: () => void;
  /** Announce that the READER is moving the transcript right now, for scroll
   * actions this hook cannot observe from the scroll port: the transcript's
   * keyboard chords are dispatched from `window` and write `scrollTop`
   * directly (useTranscriptScrollKeys), so no port listener ever sees them.
   * Call it immediately BEFORE the scroll write. The bottom-hold correction
   * refuses to re-pin while a gesture is pending in the same frame - see the
   * scroll listener. Stable identity; safe to call from a long-lived handler. */
  /** Lands the reader on a row inside the transcript, as a jump they asked
   * for: it ends bottom-following and supersedes any pending placement, so
   * neither pulls them back off the row. */
  jumpToRow: (index: number) => void;
  /** Keeps the reader where they chose to look: the same transition as
   * jumpToRow, for a place that is already in view. New output then offers
   * the way back to latest instead of carrying them off. */
  holdPosition: () => void;
  /** Gives a held place back: the reader is wherever geometry says, which at
   * the end means following again. */
  releaseHold: () => void;
  /** True from holdPosition until the reader moves the transcript or jumps to
   * latest. A held place is not the end even where the end is in view, so the
   * list must not follow new output while this is set. */
  holdsPlace: boolean;
  /** Paging and a clamped return to live can both leave rows and offsets unchanged. */
  historyPosition: { openingPending: boolean; hasNewer: boolean; returnRequest: number };
  markGesture: (readerIntent?: boolean, beforeOffset?: number) => void;
  /** Records that the reader is up in history, for scroll writes this hook
   * cannot observe (the transcript's keyboard chords). Arms the 3-viewport
   * lookahead band; cleared by ref changes, remounts, arriving at the bottom,
   * and the jumps the reader asks for (jumpToBottom, jumpToRow and Find). */
  markReaderScrolledUp: () => void;
  /** True while seeking or reading back, even if the entire page fits. */
  isReaderScrolledUp: () => boolean;
  /** True until a page brings the reader older content they can see. */
  isSeekingOlder: () => boolean;
  /** A clamped step at either edge has no scroll event to carry its direction. */
  pageAtBoundary: (direction: -1 | 1) => void;
  /** Capture the top stable row immediately before changing view mode. */
  captureViewAnchor: () => void;
  /** Finish a pending restore after VirtualList reports new measurements. */
  restoreViewAnchorAfterMeasurement: (layout?: CommittedVirtualListLayout) => void;
  /**
   * True only while the unseen-reply opening landing is still in flight. The
   * consumer gates the list's end anchor on this so the opening can win the
   * mount race, but the gate lifts the moment the landing settles instead of
   * staying on for as long as the reply is unread.
   */
  openingAtRow: boolean;
}

export function useTranscriptScroll({
  ref,
  viewId,
  keepViewRemount,
  model,
  tail = model,
  listRef,
  loadOlder,
  cancelOlder,
  measure = readScrollMetrics,
  viewKey = "everything",
  initialViewCapture,
  openAtRow,
  measureUnseenLanding = unseenReplyLandingOffset,
  measureAnchors = readAnchorPositions,
  anchorEntries,
  firstRenderedPosition,
  settlement,
  renderedRowCount: renderedRowCountInput,
  sourceTurnRowIndexes,
  askDockPending = false,
  askDockActivationEpoch = 0,
  pendingRowsVisible = false,
  heldEpoch = 0,
  onReaderIntent,
  onReaderMovement,
  hasNewer = false,
  returnToLive,
}: UseTranscriptScrollOptions): UseTranscriptScrollResult {
  const keepViewRemountRef = useRef(keepViewRemount);
  keepViewRemountRef.current = keepViewRemount;
  useLayoutEffect(() => {
    if (viewId === undefined) return;
    return retainTranscriptView(viewId, ref, () => keepViewRemountRef.current?.() ?? true);
  }, [viewId, ref]);
  const [pillCount, setPillCount] = useState(0);
  // A live failure has an identity even when its row is outside this page.
  const [errorAnchorTurnId, setErrorAnchorTurnId] = useState<string>();
  // Arrow direction for the pill: "up" when the anchor is above the visible
  // range, "down" otherwise (normal case or no anchor). Updated whenever
  // scroll position changes (in handleScroll), so it's always in sync with
  // the current viewport state.
  const [pillArrowDirection, setPillArrowDirection] = useState<"up" | "down">("down");
  // "The reader is away from the bottom" as RENDER state (wasAtBottomRef is
  // the same fact as a ref, for the long-lived scroll closure). This is what
  // lets the pill be a scroll-position affordance - visible whenever the
  // reader has scrolled back, even with zero new items - rather than only a
  // new-content counter. Updated everywhere wasAtBottomRef is written:
  // handleScroll (the common path), the one-time mount init, and the per-ref
  // reset. jumpToBottom SETS it in the error-anchor branch (the landing is
  // deliberately not the bottom) and, in the bottom-seeking branch, clears
  // it ONLY from a measurement that already reads at-bottom (where no scroll
  // - and so no landing event - will happen); otherwise the scroll triggered
  // by the jump fires handleScroll on landing, which clears it only once the
  // reader has ACTUALLY arrived - so a jump that lands short leaves the pill
  // on offer instead of vanishing into a stranded mid-transcript position.
  const [awayFromBottom, setAwayFromBottom] = useState(false);
  // A place the reader chose (holdPosition). Geometry cannot say it is not
  // the end when the whole transcript fits the port, so the choice is kept
  // here until the reader moves or jumps to latest.
  const heldRef = useRef(false);
  const [holdsPlace, setHoldsPlace] = useState(false);
  const setHeld = useCallback((held: boolean) => {
    heldRef.current = held;
    setHoldsPlace(held);
  }, []);

  const wasAtBottomRef = useRef(true);
  const hasNewerRef = useRef(hasNewer);
  hasNewerRef.current = hasNewer;
  const returnToLiveRef = useRef(returnToLive);
  returnToLiveRef.current = returnToLive;
  const pendingLiveJumpRef = useRef(false);
  // The long-lived following-bottom intent behind wasAtBottomRef: it survives
  // passive measurement corrections that leave a following reader a few pixels
  // short (docs/superpowers/specs/2026-10-04-shared-transcript-reader-reflow-design.md,
  // "Following the bottom before reflow"), but clears when the reader leaves.
  const endFollowIntentRef = useRef(true);
  // One predicate for every following-bottom decision: reflow captures, the
  // re-anchor, and appended content must agree on whether the reader follows.
  const isFollowingBottom = useCallback(
    () => !hasNewerRef.current && (endFollowIntentRef.current || wasAtBottomRef.current),
    [],
  );
  // The offset an upward wheel started from, until the re-anchor reads it, the
  // reader returns to the end, or the session changes. A wheel's own scroll can
  // land a frame or more after the input under load; the marker's one-frame
  // veto can have cleared by then, so this longer-lived record lets the
  // geometry say the reader left the end.
  const wheelAwayOffsetRef = useRef<number | null>(null);
  const noteWheelAway = useCallback((beforeOffset: number) => {
    wheelAwayOffsetRef.current = beforeOffset;
  }, []);
  // A short page can be at both ends. Keep the reader's direction after an
  // older page arrives, but only seek past pages the current detail hides.
  const scrollbackRef = useRef<"idle" | "seeking" | "reading" | "returning">("idle");
  const markReaderScrolledUp = useCallback(() => {
    scrollbackRef.current = "seeking";
  }, []);
  const isReaderScrolledUp = useCallback(
    () => scrollbackRef.current === "seeking" || scrollbackRef.current === "reading",
    [],
  );
  const isSeekingOlder = useCallback(() => scrollbackRef.current === "seeking", []);
  const pendingInitialEndRef = useRef<string | null>(null);
  // The session whose opening placement has been chosen. A transcript that
  // remounts under the same session is not a second open, so it never sends a
  // reader back to the unseen reply they have since read past.
  const openedRef = useRef<string | null>(null);
  const pendingViewAnchorRef = useRef<PendingViewAnchor | null>(null);
  const [openingAtRow, setOpeningAtRow] = useState(false);
  // The pending anchor and the opening-row render flag are one piece of state:
  // a write to the ref always updates the flag that gates the open-at-row
  // behavior, so the two cannot drift apart.
  const setPendingViewAnchor = useCallback((next: PendingViewAnchor | null) => {
    pendingViewAnchorRef.current = next;
    setOpeningAtRow(next?.openingRow !== undefined);
  }, []);
  // Reader-gesture state for the bottom-hold correction (see the scroll
  // listener). Hook-level rather than effect-local so markGesture can be handed
  // out with a stable identity.
  //
  // A marker vetoes the event its own gesture caused, and nothing else. A
  // session switch cannot be that event: the first scroll a newly-opened session
  // gets is its own mount scroll-to-end, which no gesture aimed at the previous
  // transcript is responsible for, and which is the landing this correction
  // exists to get right. So the per-ref reset below clears them all - the
  // pieces of state and the pending clearing frame's handle, whose null is what
  // lets the new session's first gesture schedule a frame of its own - alongside
  // every other piece of per-session state.
  // Frames the pending marker has left before its clearing frame clears it; a
  // marker is pending while this is above zero.
  const gestureFramesLeftRef = useRef(0);
  const readerGestureRef = useRef<{ beforeOffset: number; admitted: boolean } | undefined>(undefined);
  const readerCallbacksRef = useRef({ onReaderIntent, onReaderMovement, onReaderAway: noteWheelAway });
  readerCallbacksRef.current = { onReaderIntent, onReaderMovement, onReaderAway: noteWheelAway };
  const pendingBottomJumpRef = useRef<{
    element: HTMLElement;
    scrollHeight: number;
    clientHeight: number;
  } | null>(null);
  // The geometry the previous measurement saw. Read only to classify the NEXT
  // scroll event (see handleScroll). Deliberately NOT reset alongside the other
  // per-ref state below: the mount block reseeds it from a fresh measurement in
  // the same effect pass, before the scroll listener is attached, so no handler
  // can ever read the previous session's geometry.
  const lastScrollGeometryRef = useRef<ScrollMetrics>({ scrollTop: 0, scrollHeight: 0, clientHeight: 0 });
  const pageAtBoundaryRef = useRef<((direction: -1 | 1) => void) | undefined>(undefined);
  const [returnRequest, recheckViewport] = useReducer((revision: number) => revision + 1, 0);
  const {
    pointerDraggingRef,
    middleButtonHeldRef,
    markGesture,
    forgetPendingMarker,
    markNativeKey,
    markWheel,
    markUpwardScroll,
    startTouch,
    continueTouch,
    endTouch,
    startPointerDrag,
    continuePointerDrag,
    endPointerDrag,
    endAutoscrollOnFocusLoss,
    forgetGesturesWhenHidden,
  } = useReaderGestures({
    listRef,
    measure,
    gestureFramesLeftRef,
    readerGestureRef,
    readerCallbacksRef,
    lastScrollGeometryRef,
    pendingViewAnchorRef,
    pendingBottomJumpRef,
    pendingInitialEndRef,
    pageAtBoundaryRef,
    markReaderScrolledUp,
  });

  const firstTurnIdRef = useRef<string | undefined>(undefined);
  const firstItemKeyRef = useRef<string | undefined>(undefined);
  const baselineItemCountRef = useRef(0);
  const initializedRef = useRef(false);
  // The ref this hook's per-ref state was initialized for. The Session pane
  // is NOT keyed by ref (DockHost's PaneHost renders <Component params=...>
  // with no key), so clicking a different session in the sidebar updates
  // params.ref on the SAME mounted component instance - useTranscriptScroll's
  // own refs (initializedRef, wasAtBottomRef, baselineItemCountRef,
  // firstTurnIdRef, resolvedFailedTurnIdsRef, errorAnchorTurnId) all persist
  // across that change. Without a reset, the new session opens wherever the
  // virtualizer defaults (initializedRef is already true, so the mount
  // effect's scroll-to-bottom is skipped) and stick-to-bottom / pill counts
  // are computed against the PREVIOUS session's scroll state. refForInitRef
  // detects the change and re-initializes every per-ref piece of state so
  // the new session is treated as a fresh open (always land at the bottom).
  const refForInitRef = useRef<string | undefined>(ref);
  // True while the end position we asked for is still the reader's wish. A
  // reader's own scroll replaces it; an index target the caller asked for (a
  // failed-turn jump) is never replaced by this flag.
  const pendingEndTargetRef = useRef(false);
  // Turn IDs whose failure (if any) has already been accounted for - seen
  // live while at the bottom, already anchored-and-cleared, or currently
  // the active anchor (added the moment it's chosen - see the
  // content-changed effect below). Keyed by ID rather than a scan
  // POSITION/watermark deliberately: a turn can be observed as
  // not-yet-failed by one effect run (e.g. triggered by an unrelated
  // item's growth) and only fail on a LATER run - a position-based "how
  // far have I scanned" cutoff would already have advanced past it by
  // then and could never find it again, even after the dependency array
  // is fixed to notice the failure at all (this was the actual review
  // finding: the wire's real turn/completed EventError path streams items
  // normally, THEN settles via a bare stamp with no new items - see
  // failedTurnCount's own comment for the trigger half of that fix). IDs
  // are also stable when prepending older turns or switching reader pages.
  const resolvedFailedTurnIdsRef = useRef<Set<string>>(new Set());
  const errorAnchorTurnIdRef = useRef(errorAnchorTurnId);
  errorAnchorTurnIdRef.current = errorAnchorTurnId;

  // "Latest" ref so the scroll listener - attached far less often than every
  // render - never invokes a stale loadOlder closure. Necessary specifically
  // because useTranscript.ts's own loadOlder callback changes identity on
  // every loadingOlder flip (its de-dupe guard reads loadingOlder from that
  // same closure); calling a stale one could read a stale de-dupe flag.
  const loadOlderRef = useRef(loadOlder);
  loadOlderRef.current = loadOlder;

  const itemCount = totalItemCount(model);
  const turnsLength = model?.turns.length ?? 0;
  const renderedRowCount = renderedRowCountInput ?? turnsLength;
  const firstTurnId = model?.turns[0]?.id;
  // A prepend can leave the leading turn's id alone (a split turn: items appear
  // above the reader inside turn 0) or move it while the reader's first loaded
  // item stays put (a whole turn inserted above an empty leading turn). The
  // first ITEM's stable identity catches both; firstTurnId alone catches
  // neither. Track the recorded edge: a notice can lead the live display
  // and disappear on scrollback without any recorded row being evicted.
  const firstItemKey = firstItemIdentity(model?.history?.turns ?? model?.turns ?? []);
  // Content-changed effect trigger (see that effect's own dependency-array
  // comment for why itemCount/firstTurnId alone can't reach a bare-stamp
  // turn failure).
  const failedTurns = failedTurnCount(tail);
  // NOT turnsLength > 0 (kata cmjb): a real evener session's transcript
  // always carries at least the synthetic prelude turn (isDormantTranscript's
  // own comment), so turnsLength is already 1 - and this would already be
  // true - before the VirtualList this hook depends on has ever mounted;
  // Session.tsx renders EmptyTranscript, not the real transcript, for that
  // exact state. A dormant session's turns.length going 1 -> 2 (the prelude
  // gains its first real turn) would then leave hasContent unchanged, so the
  // mount effect below would silently never re-run at the one render where
  // VirtualList actually appears - initializedRef stuck false, no
  // scroll-to-bottom, no scroll listener, no stick-to-bottom, for the rest
  // of the pane's mounted life. isDormantTranscript plus pendingRowsVisible
  // mirrors Session.tsx's own render condition exactly, so this flips at the
  // SAME transition VirtualList actually mounts at. Ask-only dormant
  // behavior is intentionally unchanged. The model is part of that condition:
  // pending rows are this browser's own and can be known while the session is
  // still loading, when no list is mounted yet.
  const hasContent = model !== undefined && (pendingRowsVisible || !isDormantTranscript(model.turns));
  // Track hasContent transitions so a false->true flip (VirtualList remounts
  // after the model briefly went undefined - e.g. a store resync that clears
  // the thread, or the same ref re-hydrating) re-runs the one-time
  // scroll-to-bottom. initializedRef alone can't see this: it was set true on
  // the first hydration and never resets, so a remount on the SAME ref would
  // skip the scroll-to-bottom and strand the reader at the virtualizer's
  // default top position. (A ref CHANGE is handled separately by
  // refForInitRef below; this handles the same-ref remount.)
  const prevHasContentRef = useRef(hasContent);
  // Also kept in refs for the scroll listener/jumpToBottom, which are not
  // re-created on every render (see the effects below).
  const itemCountRef = useRef(itemCount);
  itemCountRef.current = itemCount;
  const renderedRowCountRef = useRef(renderedRowCount);
  renderedRowCountRef.current = renderedRowCount;
  // Resolve against this render before a pending jump resumes. Several turns
  // can share one row, and the same index on another page is unrelated.
  const errorAnchorIndexRef = useRef<number | null>(null);
  const errorRow =
    errorAnchorTurnId === undefined
      ? undefined
      : sourceTurnRowIndexes
        ? sourceTurnRowIndexes.get(errorAnchorTurnId)
        : model?.turns.findIndex((turn) => turn.id === errorAnchorTurnId);
  errorAnchorIndexRef.current =
    errorRow === undefined || errorRow < 0 ? null : Math.min(errorRow, Math.max(0, renderedRowCount - 1));
  // Latest ref for model itself: the content-changed effect below needs the
  // full turns array (to size a detected prepend), but must NOT re-run on
  // every streaming delta just because `model` is a fresh object reference -
  // its dependency array is itemCount/firstTurnId (primitives) precisely so
  // a pure text-delta re-render (which changes neither) is free, matching
  // the wave's own "per-delta work never re-renders the settled transcript"
  // constraint in spirit even though this hook's own work is cheap either way.
  const modelRef = useRef(model);
  modelRef.current = model;
  const tailRef = useRef(tail);
  tailRef.current = tail;
  // The store owns whether this ref's recorded history is still being restored
  // from disk (the entry-backed local opening). While it is, the pane's first
  // paint shows the evicted snapshot - rows the virtualizer measures at zero -
  // and paging must hold regardless of that geometry.
  const openingPending = useStore(threadsStore, (state) => state.localOpenings.has(ref));
  const historyPosition = useMemo(
    () => ({ openingPending, hasNewer, returnRequest }),
    [openingPending, hasNewer, returnRequest],
  );
  const openingPendingRef = useRef(openingPending);
  openingPendingRef.current = openingPending;
  // An upward input on an at-top port scrolls nothing, so the lookahead
  // trigger below never sees it. Record the demand before the guards: a
  // recorded restore still painting its rows and a port with nothing measured
  // yet must not page now, but the settlement check pages for this demand once
  // placement is committed.
  pageAtBoundaryRef.current = (direction) => {
    const el = listRef.current?.getScrollElement();
    if (!el) return;
    if (direction === 1) {
      // Release the page to the same measured-end check as a scroll.
      if (isReaderScrolledUp()) {
        scrollbackRef.current = "returning";
        recheckViewport();
      }
      return;
    }
    markReaderScrolledUp();
    if (openingPendingRef.current || contentIsUnmeasured(el)) return;
    loadOlderRef.current().catch(() => {});
  };
  // The previous-pending transition is scoped to the ref AND the port it was
  // observed on. Session persists across ref changes (see refForInitRef below),
  // so an unkeyed boolean would read the NEXT session's ordinary state as THIS
  // session's opening settling and submit the next session's older-page demand
  // before its own initial scroll placement. A ref or port change is
  // navigation, not settlement: reseed and take no load action.
  const openingTransitionRef = useRef<{ ref: string; port: HTMLElement | null; pending: boolean }>({
    ref,
    port: null,
    pending: openingPending,
  });

  const resumeOpening = useCallback(
    (layout?: CommittedVirtualListLayout) => {
      const list = listRef.current;
      const port = list?.getScrollElement();
      const previous = openingTransitionRef.current;
      if (!port || openingPendingRef.current || previous.ref !== ref || previous.port !== port || !previous.pending)
        return;
      // Real readers resume only after child registration and our own placement.
      // Older handles without committed geometry retain their immediate check.
      if (
        list?.isMeasurementReady &&
        (!layout?.isCurrent() ||
          layout.virtualizer.scrollElement !== port ||
          pendingInitialEndRef.current === ref ||
          pendingViewAnchorRef.current !== null)
      )
        return;
      openingTransitionRef.current = { ref, port, pending: false };
      port.removeAttribute("data-opening-hold");
      const metrics = measure(port);
      // Only a reader who is up in history authorizes a page by position; a
      // mounting pane's own placement near the top does not. A genuinely short
      // page still fills via shouldAutoLoadOlder.
      if (isSeekingOlder() && isWithinLookahead(metrics) && !contentIsUnmeasured(port))
        loadOlderRef.current().catch(() => {});
      else if (shouldAutoLoadOlder(port)) loadOlderRef.current("fill").catch(() => {});
    },
    [ref, listRef, measure, isSeekingOlder],
  );

  // While the recorded opening is pending, hold BOTH paging triggers: stamp the
  // scroll port so the short-page row's own geometry check holds (that row owns
  // its own observer), and gate the near-top trigger above. When the opening
  // settles - success, failure or no restored model - the store publishes the
  // change, this effect runs, the stamp lifts, and a one-shot re-check lets a
  // genuinely short or near-top page fill without waiting for a resize or
  // scroll event that may never arrive. Disposal clears the store hold the same
  // way, so a torn-down opening cannot strand the row watching a stale stamp.
  useLayoutEffect(() => {
    const port = listRef.current?.getScrollElement();
    if (!port) return;
    const previous = openingTransitionRef.current;
    if (previous.ref !== ref || previous.port !== port) {
      openingTransitionRef.current = { ref, port, pending: openingPending };
      if (openingPending) port.setAttribute("data-opening-hold", "");
      else port.removeAttribute("data-opening-hold");
      return;
    }
    if (openingPending) {
      port.setAttribute("data-opening-hold", "");
      openingTransitionRef.current = { ref, port, pending: true };
      return;
    }
    if (!previous.pending) {
      port.removeAttribute("data-opening-hold");
      return;
    }
    resumeOpening();
  });

  // The count half of the pill's state: what arrived below the reader, and the
  // baseline it is counted from. Cleared whenever the reader is caught up.
  const clearNewContent = useCallback(() => {
    setPillCount(0);
    baselineItemCountRef.current = itemCountRef.current;
  }, []);

  // The anchor half, deliberately separate: a failed turn is only "seen" when
  // its own row (or its `[data-turn-error]` cap) is inside the viewport. Being
  // at the bottom while the failure sits a page up is not seeing it, so the
  // count's "caught up" reasoning must not resolve the anchor.
  const clearErrorAnchor = useCallback(() => {
    setErrorAnchorTurnId(undefined);
    errorAnchorIndexRef.current = null;
    errorAnchorTurnIdRef.current = undefined;
    // With the anchor gone the pill's next jump heads for the bottom, never
    // up - and because the pill now STAYS VISIBLE after an anchor click, a
    // stale "up" arrow would otherwise render on the plain "latest" pill
    // until the next scroll event recomputes it.
    setPillArrowDirection("down");
  }, []);

  // Re-evaluate the active error anchor against the viewport: clear only the
  // anchor (leaving unrelated unseen counts intact) once its cap intersects
  // the viewport, and keep the arrow direction pointed toward it otherwise.
  const reconcileErrorAnchor = useCallback(
    (el: HTMLElement) => {
      const anchor = errorAnchorIndexRef.current;
      if (anchor !== null) {
        const placement = errorAnchorPlacement(el, anchor, listRef.current?.getVisibleRange() ?? null);
        if (placement?.intersects) {
          clearErrorAnchor();
        } else if (placement?.above) {
          setPillArrowDirection("up");
        } else {
          // Inside the viewport, below it, or not yet measurable: the normal
          // case, where the way to latest is down.
          setPillArrowDirection("down");
        }
      } else {
        // No error anchor - always point down (new content is below).
        setPillArrowDirection("down");
      }
    },
    [clearErrorAnchor, listRef],
  );

  const holdPosition = useCallback(() => {
    setPendingViewAnchor(null);
    pendingBottomJumpRef.current = null;
    readerGestureRef.current = undefined;
    // A place the hook placed the reader at is not history they scrolled into:
    // a Find landing inside the lookahead band must not page older turns.
    scrollbackRef.current = "idle";
    readerCallbacksRef.current.onReaderIntent?.();
    // Wherever the reader is held, it is not the bottom until measured
    // geometry says so.
    wasAtBottomRef.current = false;
    endFollowIntentRef.current = false;
    setAwayFromBottom(true);
    setHeld(true);
  }, [setHeld, setPendingViewAnchor]);

  const releaseHold = useCallback(() => {
    if (!heldRef.current) return;
    setHeld(false);
    const el = listRef.current?.getScrollElement();
    if (!el || hasNewerRef.current || !isAtBottom(measure(el))) return;
    wasAtBottomRef.current = true;
    endFollowIntentRef.current = true;
    setAwayFromBottom(false);
  }, [listRef, measure, setHeld]);

  const jumpToRow = useCallback(
    (index: number) => {
      holdPosition();
      listRef.current?.scrollToIndex(index, { align: "start" });
    },
    [holdPosition, listRef],
  );

  const jumpToBottom = useCallback(() => {
    setPendingViewAnchor(null);
    pendingBottomJumpRef.current = null;
    readerGestureRef.current = undefined;
    scrollbackRef.current = "idle";
    readerCallbacksRef.current.onReaderIntent?.();
    const anchor = errorAnchorIndexRef.current;
    if (anchor === null) cancelOlder?.();
    // A held page is reported by returnToLive's presence; release it even when
    // its first page still includes the tail (hasNewer false). Only a failure
    // with a row on this page can land without first returning to live.
    if (anchor === null && returnToLiveRef.current !== undefined) {
      pendingLiveJumpRef.current = true;
      returnToLiveRef.current();
      return;
    }
    pendingLiveJumpRef.current = false;
    if (anchor !== null) {
      // Jumps INTO the transcript, not to the bottom - wasAtBottomRef must
      // stay false, or the very next mutation's stick-to-bottom check would
      // yank the reader away from the row they just navigated to (see
      // "the error anchor" - the whole point of an anchor is to land THERE).
      listRef.current?.scrollToIndex(anchor, { align: "start" });
      wasAtBottomRef.current = false;
      endFollowIntentRef.current = false;
      // Mirror into render state like every other wasAtBottomRef write site:
      // the landing is not the bottom, so the pill stays on offer.
      setAwayFromBottom(true);
    } else {
      setHeld(false);
      const count = renderedRowCountRef.current;
      // Bottom state is NEVER set optimistically: wasAtBottomRef and
      // awayFromBottom only come from measured geometry. So measure BEFORE
      // requesting any scroll - scrollToIndex can synchronously move the DOM
      // to its estimate-derived end, which would make an after-the-fact
      // measurement describe the jump's own unconfirmed landing rather than
      // the reader's position at click time.
      const el = listRef.current?.getScrollElement();
      const m = el ? measure(el) : undefined;
      if (m && isAtBottom(m)) {
        // Already at the true bottom by measurement: no scroll will happen,
        // so no landing event will fire - confirm arrival from the
        // measurement itself.
        wasAtBottomRef.current = true;
        endFollowIntentRef.current = true;
        setAwayFromBottom(false);
      } else {
        // The pre-jump measurement is authoritative for the reader's CURRENT
        // position: they are away from the bottom. Write that into both
        // trackers before requesting the jump - the DOM can move without a
        // scroll event (content growth above the viewport, measurement
        // corrections), leaving the trackers stale at at-bottom, and a stale
        // at-bottom would let an append in the landing window auto-stick and
        // would hide the pill the moment clearNewContent() runs below.
        wasAtBottomRef.current = false;
        endFollowIntentRef.current = false;
        setAwayFromBottom(true);
        // scrollToIndex engages the virtualizer's own machinery (scrollState
        // -> measurement during the scroll, the reconcile loop, and the
        // anchorToEnd pinning that holds the end across later
        // estimate->measured corrections). But its target offset derives from
        // the measurement cache - ESTIMATES for every row between here and
        // the end that has never been rendered - so the landing it computes
        // is not guaranteed to be the true bottom, and whether a correction
        // arrives afterward is timing-dependent (the reconcile loop settles
        // after one stable frame; ResizeObserver delivery is async). That
        // shortfall was the unreliable jump: the pill had already been
        // cleared, and with no new content arriving there was no affordance
        // left to recover with.
        //
        // So after engaging the virtualizer, pin the scroll element to its
        // true DOM maximum directly - exact by construction, whatever the
        // estimates say. Later measurement corrections only ever change
        // scrollHeight, and the end-anchor (threshold 4px; the pin leaves the
        // distance at 0) keeps the viewport pinned to the new true end.
        //
        // Arrival is confirmed only by the landing's own scroll event
        // (handleScroll): until then the reader is still away, so an append
        // in that window increments the pill instead of auto-sticking on an
        // unconfirmed jump, and a landing that later corrections leave short
        // keeps the pill on offer.
        pendingEndTargetRef.current = false;
        if (count > 0) listRef.current?.scrollToIndex(count - 1, { align: "end" });
        if (el) {
          // Pin from LIVE geometry, re-measured after scrollToIndex: the
          // pre-jump measurement m is only for the at-bottom classification
          // above - engaging the virtualizer may already have corrected the
          // DOM maximum, and a pin computed from the stale value could land
          // short.
          const live = measure(el);
          pendingBottomJumpRef.current = {
            element: el,
            scrollHeight: live.scrollHeight,
            clientHeight: live.clientHeight,
          };
          el.scrollTop = Math.max(0, live.scrollHeight - live.clientHeight);
        }
      }
    }
    // An active error anchor is NOT resolved by the click: the jump lands on
    // its turn, and only the landing's own geometry says the reader saw it.
    clearNewContent();
  }, [listRef, clearNewContent, measure, cancelOlder, setHeld, setPendingViewAnchor]);

  const captureViewAnchor = useCallback(() => {
    pendingInitialEndRef.current = null;
    const el = listRef.current?.getScrollElement();
    if (!el) {
      setOpeningAtRow(false);
      return;
    }
    const m = measure(el);
    const scrollable = Math.max(0, m.scrollHeight - m.clientHeight);
    const positions = measureAnchors(el);
    const firstVisible = topVisiblePosition(positions);
    setPendingViewAnchor({
      anchor: firstVisible ? captureTopAnchor(firstVisible) : undefined,
      proportion: scrollable > 0 ? m.scrollTop / scrollable : 0,
    });
  }, [listRef, measure, measureAnchors, setPendingViewAnchor]);

  const restorePendingViewAnchor = useCallback(
    (layout?: CommittedVirtualListLayout) => {
      if (pendingInitialEndRef.current === ref) {
        const list = listRef.current;
        const el = list?.getScrollElement();
        if (!el || (list?.isMeasurementReady?.() === false && !layout?.isCurrent())) return;
        pendingInitialEndRef.current = null;
        // An end request made against the initial sizer can be clamped to zero.
        // Finish that fresh-open default once the real measured sizer commits.
        const retained = retainedPlacements.get(el);
        if (retained?.logicalRef !== ref && gestureFramesLeftRef.current <= 0) {
          pendingEndTargetRef.current = true;
          scrollToLastRow(listRef, renderedRowCountRef.current);
          const metrics = measure(el);
          el.scrollTop = Math.max(0, metrics.scrollHeight - metrics.clientHeight);
        }
      }
      const pending = pendingViewAnchorRef.current;
      if (!pending) return;
      const el = listRef.current?.getScrollElement();
      if (!el) return;

      if (pending.openingRow !== undefined) {
        // A recorded transcript still restoring its bodies paints empty turns
        // first: the divider renders in them and the short sizer reads as its
        // own end. The landing belongs to the restored geometry, and the
        // measurements the restore produces bring it back here.
        if (openingPendingRef.current) return;
        // The row's own scroll request is still bringing it into the window;
        // every row that holds the boundary turn renders the divider, so the
        // measurement that commits the row finds it.
        const landingOffset = measureUnseenLanding(el);
        if (landingOffset === undefined) {
          // The mount's request runs while the sizer is still estimates, so an
          // early commit can carry the port past the row and leave the divider
          // outside every rendered window. A list that can place rows now
          // answers the same request against measured geometry; one retry is
          // enough because the landing itself then takes over.
          const list = listRef.current;
          if (!pending.rowPlacementRetried && list?.isMeasurementReady?.() === true) {
            pending.rowPlacementRetried = true;
            list.scrollToIndex(pending.openingRow, { align: "start" });
          }
          return;
        }
        const bounds = measure(el);
        const landing = Math.max(0, Math.min(el.scrollTop + landingOffset, bounds.scrollHeight - bounds.clientHeight));
        const list = listRef.current;
        // A handle that reports no committed geometry places once; a real
        // list keeps the landing pending until a committed layout finds it
        // already in place, because the rows the first placement brings into
        // the window measure far from their estimates and move it.
        const placesOnce = list?.isMeasurementReady === undefined;
        const inPlace = Math.abs(landing - el.scrollTop) <= LANDING_TOLERANCE_PX;
        if (!inPlace) {
          el.scrollTop = landing;
          // An absolute placement replaces the row target the virtualizer is
          // still reconciling, which would otherwise pull back to the row's top.
          list?.scrollToOffset?.(landing);
        }
        if (!placesOnce && (!inPlace || layout?.isCurrent() !== true)) return;
        setPendingViewAnchor(null);
        // Retire whatever target the virtualizer still holds from the
        // placements on the way here, or its next reconcile would return to it.
        layout?.cancelPendingScroll();
        // A reply short enough to fit leaves the reader at the true end with
        // no scroll event to say so; the geometry in hand does.
        if (!hasNewerRef.current && isAtBottom(measure(el))) {
          wasAtBottomRef.current = true;
          endFollowIntentRef.current = true;
          queueMicrotask(() => setAwayFromBottom(false));
        }
        return;
      }

      const measured = measureAnchors(el);
      const positions = anchorEntries?.map((entry) => ({ ...entry, offset: 0 })) ?? measured;
      const restored =
        pending.target ?? (pending.anchor ? restoreTopAnchor(pending.anchor, positions, settlement) : undefined);
      if (!restored) {
        const m = measure(el);
        el.scrollTop = pending.proportion * Math.max(0, m.scrollHeight - m.clientHeight);
        setPendingViewAnchor(null);
        return;
      }

      const current = measured.find((position) => position.id === restored.id);
      if (current) {
        el.scrollTop += current.offset - restored.offset;
        setPendingViewAnchor(null);
        return;
      }

      // Keep the target and desired offset pending. VirtualList's onChange seam
      // calls this function again after scrollToIndex renders/measures the row.
      // Mark first because react-virtual can notify synchronously from the call.
      if (!pending.scrollRequested) {
        pending.target = restored;
        pending.scrollRequested = true;
        listRef.current?.scrollToIndex(restored.index, { align: "start" });
      }
    },
    [ref, listRef, measure, measureAnchors, measureUnseenLanding, anchorEntries, settlement, setPendingViewAnchor],
  );

  const restoreViewAnchorAfterMeasurement = useCallback(
    (layout?: CommittedVirtualListLayout) => {
      restorePendingViewAnchor(layout);
      if (!layout) return;
      resumeOpening(layout);
      if (!layout.isCurrent()) return;
      const port = listRef.current?.getScrollElement();
      if (!port) return;
      // A short return can reach the live end without changing scrollTop.
      if (scrollbackRef.current === "returning" && !hasNewerRef.current) {
        scrollbackRef.current = "idle";
        if (!heldRef.current && !pendingViewAnchorRef.current && isAtBottom(measure(port))) {
          wasAtBottomRef.current = true;
          endFollowIntentRef.current = true;
          setAwayFromBottom(false);
          clearNewContent();
        }
      }
      if (errorAnchorIndexRef.current !== null) reconcileErrorAnchor(port);
    },
    [restorePendingViewAnchor, resumeOpening, listRef, measure, clearNewContent, reconcileErrorAnchor],
  );

  // Mount / (re)attach. Guarded by initializedRef so the one-time restore-
  // or-default-to-bottom positioning and baseline recording happen exactly
  // once per "the scroll element became available" transition (initial
  // mount, or VirtualList mounting for the first time once a previously-
  // empty thread gets its first turn) - hasContent is what makes this rerun
  // for that later transition, since a plain RefObject mutation alone
  // triggers no rerun.
  // biome-ignore lint/correctness/useExhaustiveDependencies: both flags below are deliberate, re-verified against this rule - see the two comments inside
  useLayoutEffect(() => {
    // Ref change on a persistent Session instance (sidebar click to a
    // different session reuses the pane - see refForInitRef's own comment):
    // reset every per-ref piece of state so the new session is treated as a
    // fresh open. This runs before the initializedRef guard below so that
    // guard re-executes its scroll-to-bottom for the new ref.
    //
    // A same-ref remount (hasContent false->true: the model briefly went
    // undefined and VirtualList unmounted, then re-hydrated) is caught here
    // too: initializedRef was left true from the first hydration, so without
    // this reset the remount would skip the scroll-to-bottom and strand the
    // reader at the top.
    //
    // This block runs BEFORE the scroll-element null check below: a ref
    // change or remount can land on a render where VirtualList hasn't mounted
    // yet (model undefined), so `el` is null - the reset must still fire so
    // the LATER render where VirtualList appears treats it as a fresh open.
    const hasContentRemounted = !prevHasContentRef.current && hasContent;
    if (refForInitRef.current !== ref || hasContentRemounted) {
      refForInitRef.current = ref;
      initializedRef.current = false;
      wasAtBottomRef.current = true;
      endFollowIntentRef.current = true;
      setAwayFromBottom(false);
      setHeld(false);
      firstTurnIdRef.current = undefined;
      firstItemKeyRef.current = undefined;
      scrollbackRef.current = "idle";
      baselineItemCountRef.current = 0;
      pendingInitialEndRef.current = null;
      setPendingViewAnchor(null);
      pendingBottomJumpRef.current = null;
      pendingLiveJumpRef.current = false;
      wheelAwayOffsetRef.current = null;
      resolvedFailedTurnIdsRef.current = new Set();
      setErrorAnchorTurnId(undefined);
      errorAnchorIndexRef.current = null;
      errorAnchorTurnIdRef.current = undefined;
      setPillCount(0);
      // The next event any of these would meet is the mount scroll below, which
      // belongs to the new session and to no gesture.
      forgetPendingMarker();
      pointerDraggingRef.current = false;
      middleButtonHeldRef.current = false;
      endTouch();
    }
    prevHasContentRef.current = hasContent;

    const el = listRef.current?.getScrollElement();
    if (!el) return;

    if (!initializedRef.current) {
      readerScrollInput.set(el, "opening");
      // Opening a session always lands at the end (kata cmjb, Jesse's call):
      // the latest content is what a reader clicks in for. This deliberately
      // replaced the earlier per-ref restore of a stored scroll offset — the
      // whole persistence (threads.ts scrollPositions + the debounced writer
      // that lived below) was removed with it, not just bypassed.
      //
      // The one exception is a finished reply the reader has not seen
      // (openAtRow): that open lands on the seen divider at the reply's
      // start, so the reader reads it from the top instead of scrolling back
      // from its end to find where it began.
      const retained = retainedPlacements.get(el);
      const captured = retained?.logicalRef === ref ? retained.captured : undefined;
      const freshOpen = !captured && (!initialViewCapture || initialViewCapture.followingBottom);
      const opensAtUnseen = freshOpen && openAtRow !== undefined && openedRef.current !== ref;
      openedRef.current = ref;
      if (opensAtUnseen) {
        // The divider's exact place is only known once its row renders:
        // the pending anchor finishes the landing from the measurement
        // callback, and a reader's own movement cancels it like any other.
        setPendingViewAnchor({
          anchor: undefined,
          proportion: 0,
          openingRow: openAtRow,
          scrollRequested: true,
        });
        listRef.current?.scrollToIndex(openAtRow, { align: "start" });
      } else if (freshOpen) {
        pendingEndTargetRef.current = true;
        scrollToLastRow(listRef, renderedRowCountRef.current);
        pendingInitialEndRef.current = listRef.current?.isMeasurementReady?.() === false ? ref : null;
      }
      const m = measure(el);
      lastScrollGeometryRef.current = m;
      // A retained placement lands after its rows measure, so this geometry
      // can still be estimates that fit the port; its capture says where the reader is.
      // An open at the unseen reply is away from the end until its landing
      // measures otherwise: unmeasured geometry that happens to fit the port
      // must not start following the end and undo the landing.
      wasAtBottomRef.current =
        opensAtUnseen || hasNewerRef.current
          ? false
          : ((captured ?? initialViewCapture)?.followingBottom ?? isAtBottom(m));
      endFollowIntentRef.current = wasAtBottomRef.current;
      setAwayFromBottom(!wasAtBottomRef.current);
      firstTurnIdRef.current = firstTurnId;
      firstItemKeyRef.current = firstItemKey;
      baselineItemCountRef.current = itemCountRef.current;
      // Failures already present at mount are history, even if the reader
      // opens on a retained page that does not include the live end.
      for (const t of tailRef.current?.turns ?? []) {
        if (isFailedTurn(t)) resolvedFailedTurnIdsRef.current.add(t.id);
      }
      initializedRef.current = true;
    }

    function handleScroll() {
      // el is already narrowed non-null above, but that narrowing doesn't
      // carry into this nested closure's own type - it's the same `const`,
      // never reassigned, so re-checking it here is a formality, not a real
      // possibility.
      if (!el) return;
      const m = measure(el);
      const jump = pendingBottomJumpRef.current;
      pendingBottomJumpRef.current = null;
      const jumpLanded =
        jump?.element === el && jump.scrollHeight === m.scrollHeight && jump.clientHeight === m.clientHeight;
      // Consumed here, not merely read: see markGesture on why the frame
      // boundary alone cannot be trusted to clear it. A held middle button is
      // read rather than consumed - native autoscroll scrolls the port for as
      // long as it is down, so every scroll event it produces is the reader's.
      //
      // Only an event the gesture could have caused consumes the marker: one
      // whose content and viewport heights held. A measurement correction
      // (heights changed) can land between a native key and its smooth scroll,
      // a frame or two later; it is still vetoed, but leaves the marker for the key's
      // own scroll, measured from the corrected offset.
      const gestured = gestureFramesLeftRef.current > 0 || middleButtonHeldRef.current;
      const previous = lastScrollGeometryRef.current;
      const heightsHeld = m.scrollHeight === previous.scrollHeight && m.clientHeight === previous.clientHeight;
      // A prepend or measurement above the reading line can advance the
      // offset by the growth itself. Only travel beyond it is forward input.
      if (
        hasNewerRef.current &&
        isReaderScrolledUp() &&
        m.clientHeight === previous.clientHeight &&
        m.scrollTop - previous.scrollTop > Math.max(0, m.scrollHeight - previous.scrollHeight)
      ) {
        scrollbackRef.current = "idle";
      }
      if (heightsHeld) {
        gestureFramesLeftRef.current = 0;
      } else if (readerGestureRef.current) {
        readerGestureRef.current = { ...readerGestureRef.current, beforeOffset: m.scrollTop };
      }
      // Content measured in BELOW a transcript that was already at the true
      // bottom, in the SAME scroll port, with the offset never moving
      // backwards: the virtualizer correcting its own estimates, not the reader
      // leaving.
      //
      // The offset clause alone does not carry that premise - the virtualizer
      // writes scrollTop too (applyScrollAdjustment), and writes it BACKWARDS
      // when a row above the viewport shrinks. What excludes a shrink is the
      // scrollHeight clause: there is strictly MORE content than the last
      // measurement saw. And a correction only ever changes how much content
      // there is, never the size of the box holding it, so a clientHeight that
      // moved is a resized (or first-ever-measured) viewport, which is not this
      // case and keeps the pill it would otherwise suppress.
      //
      // One narrow window where this misreads the reader: an upward flick begun
      // from the EXACT bottom during a mount-time measurement storm can have its
      // first frame swallowed, when a forward correction coalesced into the same
      // frame exceeds the reader's own delta and the net offset reads as
      // advanced. It self-releases on the very next event, where their continued
      // scroll moves the offset back with no further growth to hide it.
      //
      // The end-anchor is meant to hold the end across those corrections, but
      // its follow can under-count one that lands after the scroll-to-end
      // reconcile has already torn down (virtual-core's reconcileScroll settles
      // on the first frame whose target stops moving) - measured in the
      // transcript scroll guard as scrollHeight 17076 -> 17221 against an offset
      // that moved only 16374 -> 16432. Past the anchor's own 4px threshold it
      // disengages, and nothing moves the transcript again: a session the reader
      // has never touched is stranded short of the latest content, offering a
      // jump-to-latest pill at mount.
      //
      // So re-pin to the new true bottom - exact from the geometry in hand,
      // whatever the estimates say, the same pin jumpToBottom lands on - and
      // leave the trackers describing the bottom they already described. Arrival
      // is confirmed by the pin's own scroll event, like every other landing
      // here; a pin that a further correction leaves short is simply corrected
      // again by the next one.
      //
      // The early return defers the REST of this listener - the error anchor's
      // own clear, the pill's arrow direction, and the near-top loadOlder
      // trigger - to that same pin event. It always arrives: this branch is only
      // taken when the gap is already past the at-bottom threshold, so the
      // assignment genuinely moves scrollTop and the browser dispatches for it.
      const geometryAtBottom = isAtBottom(m);
      const atBottom = geometryAtBottom && !hasNewerRef.current;
      if (geometryAtBottom) wheelAwayOffsetRef.current = null;
      // A wheel that started at the end can have its own scroll arrive after
      // the marker's frame. If that movement has landed before any re-anchor
      // consumed the record, retire follow here too: a content growth below may
      // fire this listener without a resize/font trigger.
      const wheelAwayOffset = wheelAwayOffsetRef.current;
      if (wheelAwayOffset !== null && m.scrollTop < wheelAwayOffset) {
        wheelAwayOffsetRef.current = null;
        endFollowIntentRef.current = false;
        wasAtBottomRef.current = false;
        readerCallbacksRef.current.onReaderMovement?.(wheelAwayOffset);
      }
      // The reader moved: where they are now is theirs to say again. Measured
      // against the last geometry, not the gesture's own record, which a
      // command that writes the offset before reporting it has already
      // advanced to the new place.
      if (
        heldRef.current &&
        (gestured || pointerDraggingRef.current) &&
        heightsHeld &&
        m.scrollTop !== previous.scrollTop
      ) {
        setHeld(false);
      }
      const gesture = readerGestureRef.current;
      const beforeOffset = gesture?.beforeOffset ?? previous.scrollTop;
      if ((gestured || pointerDraggingRef.current) && m.scrollTop !== beforeOffset && heightsHeld) {
        if (!atBottom) {
          // The movement report captures the view synchronously; clear the
          // intent first so the capture records the reader's new position.
          endFollowIntentRef.current = false;
          wasAtBottomRef.current = false;
        }
        if (!gesture?.admitted) {
          readerScrollInput.delete(el);
          setPendingViewAnchor(null);
          readerCallbacksRef.current.onReaderIntent?.();
        }
        readerCallbacksRef.current.onReaderMovement?.(beforeOffset);
        readerGestureRef.current = { beforeOffset: m.scrollTop, admitted: true };
        // Movement within the live-end tolerance clears lookahead below, so
        // it must not spend the drag's page before the reader leaves the end.
        if (!atBottom && m.scrollTop < beforeOffset) markUpwardScroll();
      }
      lastScrollGeometryRef.current = m;
      // A reader's own movement replaces an END target the virtualizer is still
      // reconciling. A mount's or a restore's scrollToIndex lands a frame or two
      // later (react-virtual reconciles in an animation frame), and re-applying
      // it would throw away the position the reader just took. Only end targets
      // are replaced: an index target the caller asked for (a failed-turn jump)
      // must still land on its row.
      if (atBottom) {
        pendingEndTargetRef.current = false;
      } else if (
        pendingEndTargetRef.current &&
        (gestured || pointerDraggingRef.current || heightsHeld) &&
        m.scrollTop !== previous.scrollTop
      ) {
        pendingEndTargetRef.current = false;
        listRef.current?.scrollToOffset?.(m.scrollTop);
      }
      if (!gestured && wasAtBottomRef.current && contentGrewBelowViewport(previous, m)) {
        el.scrollTop = Math.max(0, m.scrollHeight - m.clientHeight);
        return;
      }
      // A measurement write can reach the old sizer's end before it commits.
      // Passive admission needs committed geometry. An explicit jump instead
      // confirms its first landing against the live geometry it pinned.
      const layoutCurrent = listRef.current?.isLayoutCurrent() === true;
      // A port whose content fits is at the bottom of nothing: every offset
      // satisfies isAtBottom, so the offset cannot say where the reader is. A
      // port that fitted before this event as well was never scrollable and the
      // ordinary rules above decide it, so only the TRANSITION from overflowing
      // to fitting is read here - and content cannot lose its bottom without a
      // measurement. That measurement is the collapse (issue #4962: every
      // rendered row measured at height 0 with the live-edge row at 80px,
      // scrollHeight 80634 -> 80 against a 549px port, offset clamped to 0).
      // Admitting it as an arrival took the New Content pill away from a reader
      // who had genuinely wheeled back, and the growth pin then carried them to
      // the true end when the rows measured again. A reader who was not already
      // following keeps the position they chose, and the pill offering the way
      // back to latest.
      const collapsedToFit =
        layoutCurrent && m.scrollHeight <= m.clientHeight && previous.scrollHeight > previous.clientHeight;
      // A backward measurement can also leave the old sizer's end before
      // commit. Keep established end-follow intent through that passive gap,
      // but let the reader leave immediately, including during reflow.
      // A measurement above the reader moves the offset by exactly the extent it
      // lost, and no other passive write moves it backward, so a fall smaller
      // than both the shrink and the viewport is a correction. A fall of more
      // than a whole screenful while nothing shrank is the reader's own travel:
      // no correction accounts for it, and only a marked jump writes the offset
      // backward. A background session opened at the live end is still measuring
      // its rows below the viewer - the extent still growing - when the reader
      // scrolls up, so held heights cannot decide this one.
      const measurementShrink = Math.max(0, previous.scrollHeight - m.scrollHeight);
      const readerBackward =
        !pendingEndTargetRef.current &&
        m.scrollTop < previous.scrollTop &&
        previous.scrollTop - m.scrollTop > Math.max(measurementShrink, m.clientHeight);
      const preserveEndFollow =
        wasAtBottomRef.current &&
        !gestured &&
        !pointerDraggingRef.current &&
        m.clientHeight === previous.clientHeight &&
        !layoutCurrent &&
        !readerBackward;
      const wasFollowingBefore = wasAtBottomRef.current;
      // Neither a held place nor an unseen-reply landing is an arrival at
      // the end, even when the end is temporarily in view.
      // An unseen-reply landing still in flight scrolls toward a row whose
      // offset is an estimate, and a sizer shorter than that estimate clamps
      // it to its own end for a frame. That is not the reader arriving at the
      // end: the landing says where they are once it settles.
      const arrived = atBottom && !heldRef.current && pendingViewAnchorRef.current?.openingRow === undefined;
      // After the measured opening lands at the end, a native scrollbar can
      // take over without producing a touch, wheel or pointer event.
      if (
        readerScrollInput.get(el) === "opening" &&
        arrived &&
        m.scrollTop > 0 &&
        layoutCurrent &&
        !openingPendingRef.current &&
        !pendingInitialEndRef.current &&
        !pendingViewAnchorRef.current
      ) {
        readerScrollInput.set(el, "followingEnd");
      }
      wasAtBottomRef.current =
        preserveEndFollow || (arrived && (wasFollowingBefore || jumpLanded || (layoutCurrent && !collapsedToFit)));
      // Only a real arrival (not a one-frame clamp) establishes the intent; a
      // stable-geometry backward move clears it.
      if (arrived && (wasFollowingBefore || jumpLanded || gestured)) {
        endFollowIntentRef.current = true;
      } else if (!atBottom && pendingInitialEndRef.current !== ref) {
        if (gestured || pointerDraggingRef.current) {
          // A reader moving by wheel, touch or key left the end.
          endFollowIntentRef.current = false;
        } else if (heightsHeld) {
          // A scrollbar drag has no gesture marker; stable geometry and a
          // backward offset is the reader leaving.
          if (m.scrollTop < previous.scrollTop) {
            endFollowIntentRef.current = false;
            // Same reading for lookahead, but only where nothing of the hook's
            // own is placing the reader: a jump, a held place or a pending
            // anchor moves the port too, and that is not history they scrolled
            // into.
            if (layoutCurrent && !heldRef.current && pendingViewAnchorRef.current === null) markUpwardScroll();
          }
        } else if (readerBackward) {
          // The same reading while a reflow is uncommitted.
          endFollowIntentRef.current = false;
          if (!heldRef.current && pendingViewAnchorRef.current === null && !openingPendingRef.current)
            markUpwardScroll();
        }
      }
      setAwayFromBottom(!wasAtBottomRef.current);
      if (wasAtBottomRef.current) {
        clearNewContent();
        // The live end is not history; a fresh scroll up arms it again.
        scrollbackRef.current = "idle";
      }
      // The error anchor also clears on its own once its failed turn
      // is actually inside the viewport - narrower than clearNewContent above
      // (only the anchor, not the rest of the pill: other still-unseen
      // content below it is unrelated and must stay counted). The virtualizer's
      // range puts a row in the OVERSCAN too, which is why the end cap's own
      // rect decides whenever the row is mounted.
      reconcileErrorAnchor(el);
      // useTranscript.ts's own loadOlder has no internal catch - a rejected
      // thread/turns/list request propagates through its returned promise
      // uncaught unless the caller handles it; best-effort here, matching
      // Session.tsx's own ensureThread(ref).catch(() => {}) precedent for
      // the exact same shape of gap. (A dedicated unit test asserting "no
      // unhandledRejection fires" was attempted and abandoned - vitest's
      // own runner appears to intercept process-level unhandledRejection
      // dispatch in a way a per-test process.on listener can't reliably
      // observe here, so it couldn't discriminate the buggy state from the
      // fixed one; the full-suite exit-code check DOES catch this class of
      // regression - confirmed empirically: a genuinely uncaught rejection
      // exits 1 even though the individual test that triggered it "passes".)
      // The mount/measurement scroll of a transcript that is still painting its
      // rows sits at scrollTop 0 with nothing measured, which reads as a reader
      // at the top of a short transcript. That is the same transient empty
      // render the geometry fill guards against; paging it would issue a network
      // history request during an opening that must be local-only. The trigger
      // resumes once any rendered row has a measured height.
      //
      // The store's local-opening state holds this trigger through the whole
      // recorded restore, including rows react-virtual has already MEASURED at
      // zero (the evicted first paint): measurement readiness alone cannot tell
      // those rows from a settled transcript's legitimately empty turn.
      // Position authorizes a page only for a reader who is up in history: the
      // mount's own placement, the opening hold, and the virtualizer's
      // corrections all leave a small scrollTop without the reader having
      // asked to read back. The lookahead band is the whole test: its 1500px
      // floor already covers the near-top range.
      if (isSeekingOlder() && isWithinLookahead(m) && !contentIsUnmeasured(el) && !openingPendingRef.current)
        loadOlderRef.current().catch(() => {});
    }

    // A geometry change that never produces a scroll event: a webfont swaps in
    // after the mount's landing (scrollHeight grows while the offset stays
    // pinned - measured 11466 -> 11487 at document.fonts.ready), the
    // virtualizer adopts newly-measured row heights without moving scrollTop,
    // or the port itself shrinks because something outside the transcript grew
    // (the pane header's cadence trace appearing - measured clientHeight
    // 671 -> 667 - or the composer gaining a line). Each leaves the reader
    // short of the true bottom with wasAtBottomRef still true: no pill, nothing
    // to click. Re-pin to the true bottom from live geometry.
    //
    // No growth-since-baseline test here, unlike the scroll listener's
    // contentGrewBelowViewport: a scroll event may be the reader's own
    // movement, so that path has to prove the change was not them, but these
    // triggers never are (and the gesture veto below covers a reader mid-way
    // through one). "Was following the bottom, and the true end is out of
    // view" is the whole condition, which also holds when a scroll event in
    // the same frame already took the shrunk geometry as its baseline (scroll
    // events dispatch before ResizeObserver delivery), and for a shortfall
    // inside isAtBottom's rounding tolerance, which nothing else would ever
    // correct. A reader who is not following (neither intent nor
    // wasAtBottomRef) is never moved.
    let reanchorRetryFrame: number | null = null;
    // Re-run once the frame boundary clears a pending gesture marker (the same
    // frame markGesture schedules its own clear on). Only armed for a growth
    // the gesture actually vetoed, so it is not a poll: for a drag or wheel the
    // marker is gone by the next frame (a native key's within three), and
    // for the one unbounded case (a stationary middle-button hold) it stops the
    // moment the hold does.
    function scheduleReanchorRetry() {
      if (reanchorRetryFrame !== null) return;
      reanchorRetryFrame = requestAnimationFrame(() => {
        reanchorRetryFrame = null;
        reanchorIfEndLeftView();
      });
    }
    function reanchorIfEndLeftView() {
      if (!el) return;
      const m = measure(el);
      const wheelAwayOffset = wheelAwayOffsetRef.current;
      if (wheelAwayOffset !== null && m.scrollTop < wheelAwayOffset) {
        wheelAwayOffsetRef.current = null;
        // At the true end the record is stale: the reader is back where they
        // were, so following stays.
        if (!isAtBottom(m)) {
          // A wheel whose own scroll landed after the marker's one frame still
          // took the reader away; a resize/font re-anchor must not pin them
          // back.
          endFollowIntentRef.current = false;
          wasAtBottomRef.current = false;
          // The marker expired before this movement was classified, so report
          // it here: the virtual list's backward-movement rule must protect the
          // reading point when a partially visible row later measures.
          readerCallbacksRef.current.onReaderMovement?.(wheelAwayOffset);
          // The re-anchor runs inside the resize observer; mirror the away
          // state after that callback rather than re-rendering inside it.
          queueMicrotask(() => setAwayFromBottom(true));
        }
      }
      const followingEnd = isFollowingBottom();
      // The same gesture veto the scroll listener applies, but READ rather than
      // consumed: this is not the event a pending gesture caused (content
      // growth fires none), so the marker must survive for the scroll event
      // that the gesture's own movement still delivers.
      const gestured = gestureFramesLeftRef.current > 0 || middleButtonHeldRef.current;
      const endLeftView = isEndBelowFold(m);
      const shouldReanchor = followingEnd && endLeftView;
      // A vetoed correction MUST be retried: the marker can outlive this
      // trigger with no further resize or font event (a stationary
      // middle-button hold, a selection drag), and a dropped correction would
      // leave the reader permanently short of the bottom with wasAtBottomRef
      // still true and no pill to recover with.
      if (shouldReanchor && gestured) {
        scheduleReanchorRetry();
        return;
      }
      lastScrollGeometryRef.current = m;
      if (shouldReanchor) {
        el.scrollTop = Math.max(0, m.scrollHeight - m.clientHeight);
      }
    }

    let disposed = false;
    // The fonts trigger covers the swap landing before the virtualizer has
    // re-measured the rows; the observer covers the row measurement itself
    // (the content) and the port's own resize (the scroll element).
    const fonts = document.fonts;
    if (fonts) {
      void fonts.ready
        .then(() => {
          if (!disposed) reanchorIfEndLeftView();
        })
        .catch(() => {});
    }
    let geometryObserver: ResizeObserver | undefined;
    if (typeof ResizeObserver !== "undefined") {
      geometryObserver = new ResizeObserver(() => {
        if (!disposed) reanchorIfEndLeftView();
      });
      for (const target of portGeometryTargets(el)) geometryObserver.observe(target);
    }

    function cancelInitialEndOnReaderScroll() {
      if (!el || pendingInitialEndRef.current !== ref) return;
      const current = measure(el);
      const previous = lastScrollGeometryRef.current;
      if (
        current.scrollTop < previous.scrollTop ||
        current.clientHeight !== previous.clientHeight ||
        current.scrollHeight <= previous.scrollHeight
      ) {
        pendingInitialEndRef.current = null;
      }
    }
    // Native scrollbar movement has no wheel event. Classify it before the
    // virtualizer's bubble listener can finish a still-pending mount default.
    el.addEventListener("scroll", cancelInitialEndOnReaderScroll, true);
    // Classify real movement before the body's capture-only scroll listener.
    el.addEventListener("scroll", handleScroll, { capture: true });
    el.addEventListener("keydown", markNativeKey);
    el.addEventListener("wheel", markWheel, { passive: true });
    el.addEventListener("touchstart", startTouch, { passive: true });
    el.addEventListener("touchmove", continueTouch, { passive: true });
    el.addEventListener("touchend", endTouch, { passive: true });
    el.addEventListener("touchcancel", endTouch, { passive: true });
    el.addEventListener("pointerdown", startPointerDrag, { passive: true });
    el.addEventListener("pointermove", continuePointerDrag, { passive: true });
    el.addEventListener("pointerup", endPointerDrag, { passive: true });
    el.addEventListener("pointercancel", endPointerDrag, { passive: true });
    el.addEventListener("pointerleave", endPointerDrag, { passive: true });
    window.addEventListener("blur", endAutoscrollOnFocusLoss, { passive: true });
    document.addEventListener("visibilitychange", forgetGesturesWhenHidden, { passive: true });
    return () => {
      disposed = true;
      if (reanchorRetryFrame !== null) cancelAnimationFrame(reanchorRetryFrame);
      geometryObserver?.disconnect();
      el.removeEventListener("scroll", cancelInitialEndOnReaderScroll, true);
      el.removeEventListener("scroll", handleScroll, { capture: true });
      el.removeEventListener("keydown", markNativeKey);
      el.removeEventListener("wheel", markWheel);
      el.removeEventListener("touchstart", startTouch);
      el.removeEventListener("touchmove", continueTouch);
      el.removeEventListener("touchend", endTouch);
      el.removeEventListener("touchcancel", endTouch);
      el.removeEventListener("pointerdown", startPointerDrag);
      el.removeEventListener("pointermove", continuePointerDrag);
      el.removeEventListener("pointerup", endPointerDrag);
      el.removeEventListener("pointercancel", endPointerDrag);
      el.removeEventListener("pointerleave", endPointerDrag);
      window.removeEventListener("blur", endAutoscrollOnFocusLoss);
      document.removeEventListener("visibilitychange", forgetGesturesWhenHidden);
    };
    // firstTurnId is intentionally NOT a dependency: it's only read inside
    // the initializedRef-guarded one-time block above, which - since
    // initializedRef never resets - executes exactly once per mount, at
    // whichever render actually flips hasContent (or the first render, if
    // content is there from the start). That render's closure already has
    // the fresh firstTurnId; every later change to firstTurnId (e.g. a
    // loadOlder prepend) happens after initializedRef.current is already
    // true, when this gated block no longer runs at all - so a later
    // effect re-run with a stale firstTurnId in its closure, if one ever
    // happened, still wouldn't read it. The listener itself also needs no
    // re-attachment when content changes: clearNewContent/clearErrorAnchor
    // and loadOlderRef.current
    // read fresh state at call time regardless.
    //
    // hasContent is listed despite not being read in this effect's body at
    // all - it exists purely to force a re-run at the "VirtualList mounts
    // for the first time" transition (a ref becoming non-null triggers no
    // re-render/effect on its own; hasContent flipping does).
    //
    // The gesture handlers ARE listed, rather than left to the ignore above:
    // every one is useCallback-stable, so naming them costs no extra effect
    // runs, and it keeps this rule's silence scoped to the two flags it was
    // written for.
  }, [
    ref,
    listRef,
    measure,
    clearNewContent,
    reconcileErrorAnchor,
    hasContent,
    isReaderScrolledUp,
    markNativeKey,
    markWheel,
    markUpwardScroll,
    startTouch,
    continueTouch,
    endTouch,
    startPointerDrag,
    continuePointerDrag,
    endPointerDrag,
    endAutoscrollOnFocusLoss,
    forgetGesturesWhenHidden,
    forgetPendingMarker,
    setPendingViewAnchor,
  ]);

  // A mode change commits a different row set into the same VirtualList. This
  // layout effect runs after that commit and after the list's own layout work,
  // so the stable row can first be brought into the measured window, then have
  // its exact viewport offset corrected synchronously before paint.
  // biome-ignore lint/correctness/useExhaustiveDependencies: viewKey is deliberately trigger-only
  useLayoutEffect(() => {
    restoreViewAnchorAfterMeasurement();
  }, [viewKey, restoreViewAnchorAfterMeasurement]);

  // The unseen reply keeps its turn but not its row: rows above it coalesce
  // when a restore lands and shift when older history loads. A landing still
  // in flight follows the turn to its new row, or its divider would never
  // enter the window the first request brought in. A landing that has settled
  // is the reader's place, and a row change no longer moves it.
  //
  // A landing in flight is also withdrawn when the opening goes back to the
  // live end: something started waiting there (a question's body restoring
  // into the dock) before the reply's row rendered.
  useLayoutEffect(() => {
    const pending = pendingViewAnchorRef.current;
    if (pending?.openingRow === undefined || pending.openingRow === openAtRow) return;
    if (openAtRow === undefined) {
      setPendingViewAnchor(null);
      pendingEndTargetRef.current = true;
      wasAtBottomRef.current = true;
      endFollowIntentRef.current = true;
      setAwayFromBottom(false);
      scrollToLastRow(listRef, renderedRowCountRef.current);
      return;
    }
    pending.openingRow = openAtRow;
    listRef.current?.scrollToIndex(openAtRow, { align: "start" });
  }, [openAtRow, listRef, setPendingViewAnchor]);

  // The gate follows the landing itself, so any path that clears the pending
  // anchor (a reader gesture, a view-mode capture, a withdrawal) lifts it too.
  // The explicit writes above keep it correct within the commit that settles
  // the landing; this keeps it honest for the paths this hook does not own.
  useLayoutEffect(() => {
    const opening = pendingViewAnchorRef.current?.openingRow !== undefined;
    setOpeningAtRow((current) => (current === opening ? current : opening));
  });

  // A view whose newer history sits beyond its bounded window is not at the
  // live tail even when its port touches the window bottom. Once the warm
  // tail arrives - or a held page that already includes the tail is released
  // - a pending jump-to-latest completes against the warm model.
  useLayoutEffect(() => {
    if (hasNewer) {
      wasAtBottomRef.current = false;
      endFollowIntentRef.current = false;
      setAwayFromBottom(true);
    } else if (pendingLiveJumpRef.current && !returnToLive) {
      jumpToBottom();
    }
  }, [hasNewer, returnToLive, jumpToBottom]);

  // A detached page can move independently of the live tail. Count arrivals
  // since the last commit, accounting for items trimmed from the other end.
  const previousTailRef = useRef(tail);
  useLayoutEffect(() => {
    const previous = previousTailRef.current;
    previousTailRef.current = tail;
    if (!hasNewer || !tail || !previous || previous.ref !== tail.ref || previous.turns === tail.turns) return;
    const first = firstItemIdentity(tail.turns);
    if (!first) return;
    const retained = itemsBefore(previous.turns, first);
    const oldFirst = firstItemIdentity(previous.turns);
    if (!retained && oldFirst && itemsBefore(tail.turns, oldFirst)) return; // Backfill.
    const kept = retained ? totalItemCount(previous) - retained.itemCount : 0;
    const added = totalItemCount(tail) - kept;
    if (added > 0) setPillCount((count) => count + added);
  }, [tail, hasNewer]);

  // The ask dock's activation edge (see the options' own doc comments): new
  // answerable content appeared below without any transcript shape change.
  // Keyed on the activation EPOCH, not the pending boolean, so an atomic
  // pending-set replacement (a resync swapping an answered-elsewhere batch
  // for a new one) re-fires it while the boolean never left true. Declared
  // AFTER the mount effect above so a ref change (which resets
  // wasAtBottomRef to true for the fresh open) is already reflected when
  // this edge evaluates, and a session OPENED with an already-pending ask
  // never fires it - initial mount scrolls to the end, so the dock starts
  // visible and there is nothing unseen to count.
  const prevAskDockEpochRef = useRef(askDockActivationEpoch);
  useLayoutEffect(() => {
    const previous = prevAskDockEpochRef.current;
    prevAskDockEpochRef.current = askDockActivationEpoch;
    if (askDockActivationEpoch === previous || askDockActivationEpoch === 0) return;
    if (!initializedRef.current || wasAtBottomRef.current) return;
    setPillCount((count) => count + 1);
  }, [askDockActivationEpoch]);

  // The held-steer stack's arrival edge (see the option's doc comment):
  // keyed on the epoch, never on stack presence, and a pane opened with a
  // hold already in flight never fires it (initial mount scrolls to the
  // end; the first observation baselines without a bump).
  const prevHeldEpochRef = useRef(heldEpoch);
  useLayoutEffect(() => {
    const previous = prevHeldEpochRef.current;
    prevHeldEpochRef.current = heldEpoch;
    if (heldEpoch === previous || heldEpoch === 0) return;
    if (!initializedRef.current || wasAtBottomRef.current) return;
    setPillCount((count) => count + 1);
  }, [heldEpoch]);

  // Content-changed reaction: fires only when the turn/item SHAPE actually
  // changes (item count, the first turn's identity, or the failed-turn
  // count, all primitives) - never on a pure streaming-text delta, which
  // changes model.turns's object reference but none of those values, so
  // React skips re-running an effect whose primitive deps didn't change.
  // biome-ignore lint/correctness/useExhaustiveDependencies: failedTurns is deliberately trigger-only (never read in the body below) - see its own doc comment above for why a bare-stamp turn failure needs it anyway
  useLayoutEffect(() => {
    if (!initializedRef.current) return;
    const el = listRef.current?.getScrollElement();
    if (!el) return;
    // A passive measurement correction can leave the geometry a few pixels
    // short while the reader still follows the end; the intent survives that
    // gap, so appended content must keep following.
    const followingEnd = isFollowingBottom();

    const currentModel = modelRef.current;
    const prevFirstTurnId = firstTurnIdRef.current;
    const prevFirstItemKey = firstItemKeyRef.current;
    const firstItemMoved =
      prevFirstItemKey !== undefined && firstItemKey !== undefined && firstItemKey !== prevFirstItemKey;
    // The turn-id signal covers a prepended turn that has no items of its own:
    // a bare-stamp failed turn, or any empty turn, inserted above the leading
    // turn moves the id while the first item's identity stays put. Without
    // this clause that insertion reads as ordinary growth, and the historical
    // failure it carries could be anchored as if it were live.
    const isPrepend =
      firstItemMoved || (prevFirstTurnId !== undefined && firstTurnId !== undefined && firstTurnId !== prevFirstTurnId);

    if (isPrepend && currentModel) {
      // Where the old leading item sits now. A split turn prepends items
      // INSIDE the leading turn, where the turn id alone reads "nothing
      // happened" and a turn-index count would treat the newly arrived items
      // as history even though they are the prepend itself.
      const moved = prevFirstItemKey === undefined ? undefined : itemsBefore(currentModel.turns, prevFirstItemKey);
      const lostLeadingItem = firstItemMoved && !moved;
      // Replacing either edge can move the anchor farther than the net height
      // change. Measure reader travel from the adjusted window in both directions.
      if (lostLeadingItem || hasNewerRef.current) lastScrollGeometryRef.current = measure(el);
      if (lostLeadingItem) {
        // The old leading row was evicted, not pushed down by an older page.
        if (isReaderScrolledUp()) scrollbackRef.current = "idle";
      } else if (isSeekingOlder() && moved?.position && comparePositions(firstRenderedPosition, moved.position) < 0) {
        // A prepend satisfied this gesture. Resizing or settling its page key
        // must not trade the newly readable rows for yet another page.
        scrollbackRef.current = "reading";
      }
      const prevIndex = moved?.turnIndex ?? currentModel.turns.findIndex((t) => t.id === prevFirstTurnId);
      if (prevIndex === -1) {
        // A disjoint page changes the item baseline. Only a replacement that
        // also lost the live failure invalidates the reader's target.
        baselineItemCountRef.current = itemCount;
        const target = errorAnchorTurnIdRef.current;
        if (target && !tailRef.current?.turns.some((turn) => turn.id === target && isFailedTurn(turn))) {
          clearErrorAnchor();
        }
      } else {
        const prependedCount =
          moved?.itemCount ?? currentModel.turns.slice(0, prevIndex).reduce((sum, t) => sum + t.items.length, 0);
        // Prepended history is backfill, not "new" - advance the baseline by
        // exactly what loadOlder added so the pill count stays unaffected.
        baselineItemCountRef.current += prependedCount;
        // Prepended (historical) turns are backfill, not new - same
        // "backfill, not new" reasoning as baselineItemCountRef just above,
        // applied to failure tracking: a failed turn the reader is only
        // now paging UP into is already-known history, not a live event to
        // anchor on. Without this, a later append-triggered scan could find
        // it as "the first unresolved failed turn" and wrongly anchor on
        // stale history instead of (or ahead of) a genuinely new failure.
        for (const t of currentModel.turns.slice(0, prevIndex)) {
          if (isFailedTurn(t)) resolvedFailedTurnIdsRef.current.add(t.id);
          // A failure end cap is readable even when the projection hides
          // every item in the turn. It has no item position of its own.
          if (isSeekingOlder() && asTurnError(t.error)) scrollbackRef.current = "reading";
        }
      }
      // The visible row is anchored by the end-anchored VirtualList
      // (anchorToEnd) with real per-item geometry, and this hook still never
      // writes scrollTop itself. But the mount's (or a jump's)
      // scrollToIndex(count-1, {align:"end"}) leaves the virtualizer's
      // reconcile loop holding THAT row index, and a leading-edge change
      // shifts every row's index - so the stale index now names a row a page
      // above the true end, and the reconcile drags the viewport up to it,
      // leaving a reader who opened at the bottom a page short of the latest
      // with the jump-to-latest pill showing. When the reader is following
      // the bottom, re-issuing the end target with the NEW last row keeps that
      // loop pointed at the bottom; a reader scrolled away is left alone.
      if (followingEnd) {
        pendingEndTargetRef.current = true;
        scrollToLastRow(listRef, renderedRowCountRef.current);
      }
    } else {
      // Failed-turn tracking runs independent of item growth - the real
      // wire's turn/completed EventError path settles with a BARE stamp
      // (no items - see isFailedTurn's own comment), so a failure can
      // arrive without ever moving `unseen` off zero below. failedTurns
      // (the dependency that gets this effect to fire at all for that
      // case) is what makes this reachable; wasAtBottomRef alone then
      // decides the outcome: at the bottom, every currently-unresolved
      // failure is "seen" and resolved in bulk (matching "a failed turn
      // arriving at the bottom never creates an anchor"); scrolled away,
      // the FIRST unresolved one becomes the anchor, but only while none is
      // already active (contracts §5's anchor points at a single row - a
      // later failure doesn't steal it, it stays pending for its own turn
      // once this one clears).
      const live = tailRef.current;
      if (live) {
        if (followingEnd) {
          for (const t of live.turns) {
            if (isFailedTurn(t)) resolvedFailedTurnIdsRef.current.add(t.id);
          }
        } else if (errorAnchorTurnIdRef.current === undefined) {
          const firstUnresolved = live.turns.find(
            (t) => isFailedTurn(t) && !resolvedFailedTurnIdsRef.current.has(t.id),
          );
          if (firstUnresolved) {
            resolvedFailedTurnIdsRef.current.add(firstUnresolved.id);
            setErrorAnchorTurnId(firstUnresolved.id);
          }
        }
      }

      const unseen = hasNewerRef.current ? 0 : itemCount - baselineItemCountRef.current;
      if (unseen > 0) {
        if (followingEnd) {
          pendingEndTargetRef.current = true;
          scrollToLastRow(listRef, renderedRowCountRef.current);
          wasAtBottomRef.current = true;
          endFollowIntentRef.current = true;
          baselineItemCountRef.current = itemCount;
        } else {
          setPillCount(unseen);
        }
      }
    }

    firstTurnIdRef.current = firstTurnId;
    firstItemKeyRef.current = firstItemKey;
    // model is read via modelRef.current (see above), not closed over here,
    // specifically so this effect does NOT re-run on every streaming delta.
    // failedTurns is the one exception to "primitives derived from model
    // don't need model itself in this list" being sufficient: a turn's
    // failure can flip with NEITHER itemCount NOR firstTurnId changing (the
    // bare-stamp settle above), so without it this whole failed-turn branch
    // would silently never run for that real wire shape.
  }, [
    itemCount,
    firstTurnId,
    firstItemKey,
    firstRenderedPosition,
    isSeekingOlder,
    isReaderScrolledUp,
    failedTurns,
    listRef,
    measure,
    renderedRowCount,
    sourceTurnRowIndexes,
    clearErrorAnchor,
  ]);

  // pillVisible is the union of every reason to offer the jump: scrolled
  // back (the always-on case), unseen items pending, or an unseen failure
  // anchored. The latter two imply the former in practice (both are only
  // ever set while wasAtBottomRef is false, which handleScroll had already
  // mirrored into awayFromBottom) - listing them just keeps the value right
  // even in the gap between a content change and the next scroll event.
  const pillVisible = hasNewer || awayFromBottom || pillCount > 0 || errorAnchorTurnId !== undefined;

  return {
    pillCount,
    openingAtRow,
    markGesture,
    markReaderScrolledUp,
    isReaderScrolledUp,
    isSeekingOlder,
    pageAtBoundary: pageAtBoundaryRef.current,
    pillVisible,
    // needs-you is gated on VISIBILITY, not on a nonzero count: an awaiting
    // flip that lands after the reader scrolled away (no new items at all)
    // still upgrades the on-offer pill in place. The dock's own pending
    // signal is part of the predicate, not just the model: model.askPending
    // is snapshot-authoritative (only hydrateThread sets it - no
    // notification carries it), so a live-arriving ask would otherwise read
    // as generic "new" content until the next snapshot.
    pillNeedsYou: pillVisible && (isAttentionWorthy(model) || askDockPending),
    pillError: errorAnchorTurnId !== undefined,
    pillArrowDirection,
    isFollowingBottom,
    jumpToBottom,
    jumpToRow,
    holdPosition,
    releaseHold,
    holdsPlace,
    historyPosition,
    captureViewAnchor,
    restoreViewAnchorAfterMeasurement,
  };
}
