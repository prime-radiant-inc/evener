import {
  defaultRangeExtractor,
  elementScroll,
  measureElement,
  observeElementOffset,
  observeElementRect,
  type Range,
  type ScrollToOptions,
  useVirtualizer,
  type Virtualizer,
} from "@tanstack/react-virtual";
import { type ReactNode, type Ref, useCallback, useImperativeHandle, useLayoutEffect, useReducer, useRef } from "react";
import { flushSync } from "react-dom";
import { requireClass } from "../internal/requireClass";
import { widthBucketFor } from "../internal/widthBucket";
import { MERMAID_DIAGRAM_ATTR } from "../mermaid/markers";
import { pruneMeasuredKeys } from "./measuredKeys";
import styles from "./virtuallist.module.css";

export interface CommittedVirtualListLayout {
  readonly virtualizer: Virtualizer<HTMLDivElement, HTMLDivElement>;
  isCurrent(): boolean;
  scrollToOffset(offset: number): void;
  cancelPendingScroll(): void;
  syncReaderMovement(beforeOffset: number): void;
}

export interface VirtualListHandle {
  scrollToIndex: (index: number, options?: ScrollToOptions) => void;
  /**
   * The raw scrolling DOM node (this widget's own `root`, the one element
   * with `overflow-y: auto`) - an escape hatch for a consumer that needs
   * scroll-behavior concerns VirtualList deliberately doesn't own itself
   * (stick-to-bottom, near-top paging triggers, persisted scroll-position
   * restore; see the session transcript pane's flow/ hooks). Returns null
   * before mount, same as any ref.
   */
  getScrollElement: () => HTMLDivElement | null;
  /** Whether the measured rows, sizer and viewport agree with the current layout. */
  isLayoutCurrent: () => boolean;
  /**
   * The index range currently rendered (including overscan - the same
   * window `renderRow` is called over, per this widget's own top-of-file
   * comment), derived from @tanstack/react-virtual's own getVirtualItems()
   * (already called by this widget's render; just never surfaced past it
   * before now). null when nothing has been measured/rendered yet (e.g.
   * before mount, or `count === 0`) - a consumer that needs "is index N
   * currently visible" (the session transcript's error-anchor pill - see
   * flow/useTranscriptScroll.ts) treats null as "don't know, assume not
   * visible" rather than crashing.
   */
  getVisibleRange: () => { startIndex: number; endIndex: number } | null;
  /** Absolute placement replaces any earlier index reconciliation target. */
  scrollToOffset?: (offset: number) => void;
  /** True when rendered dynamic rows and the DOM sizer agree with measurements. */
  isMeasurementReady?: () => boolean;
  /**
   * Declare the reader is moving backward before any scroll event says so. A
   * native backward key's smooth scroll starts a frame or two after its keydown
   * - sometimes late enough that the gesture marker has expired before the
   * first scroll event (#4065) - so the movement record cannot wait for that
   * event to arm the size-change rule's protection of a partially visible
   * reading point.
   */
  noteBackwardMovement?: () => void;
}

export interface VirtualListProps {
  count: number;
  estimateSize: (index: number) => number;
  renderRow: (index: number) => ReactNode;
  /**
   * Opt in to post-mount remeasurement (@tanstack/react-virtual's
   * `measureElement`): each rendered row's real DOM height corrects its
   * cached size instead of `estimateSize` staying authoritative forever.
   * Off by default so every fixed/known-height consumer (e.g. the gallery
   * demo) is completely unaffected - only a consumer whose rows vary
   * unpredictably (e.g. the session transcript's turn list: one tool call
   * vs. a long streamed response) needs this.
   */
  dynamic?: boolean;
  /**
   * Keys each rendered row by a stable identity instead of react-virtual's
   * default (raw index). Needed by any consumer that PREPENDS rows (the
   * session transcript's older-turn paging): without it, an index shift
   * makes React reuse each row's DOM node - and dynamic mode's measured-
   * height cache, which is also keyed by this same identity - for a
   * DIFFERENT logical row than before, corrupting both live DOM state and
   * cached sizes. Omitted (the default) leaves every existing fixed-
   * identity consumer (e.g. the gallery demo) completely unaffected.
   */
  getItemKey?: (index: number) => string | number;
  /**
   * Called after react-virtual changes its rendered range or measurements.
   * Consumers can finish layout work that depends on a row becoming measured
   * without timers or polling. The arguments are exactly upstream's onChange
   * (the virtualizer instance and its sync flag); a consumer that only needs
   * "something changed" ignores both, as before.
   */
  onChange?: (instance: Virtualizer<HTMLDivElement, HTMLDivElement>, sync: boolean) => void;
  /** Measured geometry after the rows and sizer commit, with live validity checks. */
  onLayout?: (layout: CommittedVirtualListLayout) => void;
  /**
   * Opt in to end-anchored following (virtual-core 3.17's anchorTo:"end" +
   * followOnAppend - the locked dependency tree already carries it, via
   * react-virtual 3.14.7's own @tanstack/virtual-core@3.17.5 pin). Meant for
   * live-append lists like the session transcript:
   *  - While the reader is within END_ANCHOR_THRESHOLD_PX of the end, row
   *    re-measurements (dynamic settling after mount, a streaming last row
   *    growing) keep the viewport pinned to the TRUE end - so "open at the
   *    latest turn" survives the estimate->measured correction instead of
   *    stranding the reader mid-transcript.
   *  - An append while the reader is at the end follows it; an append while
   *    the reader has scrolled back does NOT move the viewport (the at-end
   *    check reads real DOM geometry at append time, so it can't be fooled
   *    by a stale "was at bottom" flag).
   *  - A prepend (loadOlder paging) keeps the currently-visible row anchored
   *    instead of jumping - the compensation useTranscriptScroll used to do
   *    by hand, done by the virtualizer with per-item precision.
   * Off by default: fixed-height consumers (the gallery demo) want none of
   * this. Requires getItemKey to be meaningful (the follow/anchor decisions
   * are keyed) - both transcript consumers already pass one.
   */
  anchorToEnd?: boolean;
  /**
   * With anchorToEnd, whether a reader at the end is carried along with it
   * (default). Off, the list still compensates prepends by key, but no
   * position counts as the end: neither an append nor a growing row moves
   * the port. For a reader held at a place they chose, which can be the end.
   */
  followEnd?: boolean;
  /**
   * The entry holding the reader's reading point, as of the last scroll: its
   * row, identity, place within that row, its own height, and the viewport it
   * was read in. Content arriving below that entry grows the row without
   * moving the reader, so compensating it as content above them pushes them
   * past what they were reading.
   */
  readingPoint?: () =>
    | {
        row: number;
        id: string;
        offset: number;
        offsetInRow: number;
        height: number;
        width: number;
        viewport: number;
      }
    | undefined;
  ref?: Ref<VirtualListHandle>;
}

const CLASS = {
  root: requireClass(styles.root, "virtuallist.module.css", "root"),
  sizer: requireClass(styles.sizer, "virtuallist.module.css", "sizer"),
  item: requireClass(styles.item, "virtuallist.module.css", "item"),
};

// Rows above/below the viewport so fast scrolling and keyboard paging don't
// flash blank rows before the next frame paints. Generous enough that the row
// above a reader moving backward is already mounted and measured before it
// reaches the viewport top.
const DEFAULT_OVERSCAN = 14;

// How close to the true end (px) counts as "following the tail" when
// anchorToEnd is on. Matches the transcript scroll metrics' own
// AT_BOTTOM_THRESHOLD_PX (panes/session/transcript/flow/scrollMetrics.ts):
// a few pixels, rounding-safe but effectively "truly at the bottom" - the
// reader who has scrolled back even one line of text (~20px) must NOT be
// treated as following the tail, or the transcript yanks underneath them.
// Duplicated rather than imported because the import direction is panes ->
// widgets, never the reverse.
const END_ANCHOR_THRESHOLD_PX = 4;

// A leaf block is the smallest unit a reader's eye rests on: a paragraph,
// heading, list item, quote, code block, table, rule or diagram. Growth above
// the leaf the reader is looking at pushes it down inside its row; growth below
// it does not.
const LEAF_BLOCK_SELECTOR = `p, pre, blockquote, li, h1, h2, h3, h4, h5, h6, table, hr, [${MERMAID_DIAGRAM_ATTR}]`;

// iOS defers scroll adjustments through the whole touch gesture and a short
// tail after it, because momentum keeps moving the port after the finger
// lifts; a write made at touchend would fight the fling.
const IOS_TOUCH_SETTLE_MS = 150;

type ItemKey = string | number | bigint;

function isIosWebKit(): boolean {
  if (typeof navigator === "undefined") return false;
  if (/iP(hone|od|ad)/.test(navigator.userAgent)) return true;
  return navigator.platform === "MacIntel" && navigator.maxTouchPoints > 0;
}

// The first leaf block below the viewport top. Rows whose message body is a
// bare content node (an image gallery, a widget) have no leaf descendant, so
// the first content child of the message body is the leaf itself.
function findVisibleLeafBlock(row: HTMLElement, viewportTop: number): HTMLElement | undefined {
  const candidates = Array.from(row.querySelectorAll<HTMLElement>(LEAF_BLOCK_SELECTOR));
  let appended = 0;
  for (const body of row.querySelectorAll<HTMLElement>("[data-message-body]")) {
    for (const child of body.children) {
      if (child instanceof HTMLElement && !child.querySelector(LEAF_BLOCK_SELECTOR)) {
        candidates.push(child);
        appended += 1;
      }
    }
  }
  // querySelectorAll already returns document order; only the bare body
  // children appended above need merging into it.
  if (appended > 0) {
    candidates.sort((a, b) => (a === b ? 0 : a.compareDocumentPosition(b) & Node.DOCUMENT_POSITION_FOLLOWING ? -1 : 1));
  }
  for (const candidate of candidates) {
    const rect = candidate.getBoundingClientRect();
    if (rect.width > 0 && rect.height > 0 && rect.bottom > viewportTop) return candidate;
  }
  return undefined;
}

function hasCommittedGeometry(
  instance: Virtualizer<HTMLDivElement, HTMLDivElement>,
  measured: WeakMap<Element, number>,
): boolean {
  const port = instance.scrollElement;
  const sizer = port?.firstElementChild;
  const rect = instance.scrollRect;
  if (!port || port.clientWidth <= 0 || port.clientHeight <= 0 || !rect || !(sizer instanceof HTMLElement))
    return false;
  // Upstream observes the border box, which includes native scrollbar space.
  if (Math.abs(rect.width - port.offsetWidth) > 1.5 || Math.abs(rect.height - port.offsetHeight) > 1.5) return false;
  if (Math.abs(sizer.getBoundingClientRect().height - instance.getTotalSize()) > 1.5) return false;
  return instance.getVirtualItems().every((item) => {
    const row = instance.elementsCache.get(item.key);
    if (!row || row.parentElement !== sizer || row.getAttribute("data-index") !== String(item.index)) return false;
    const observed = measured.get(row);
    const height = row.getBoundingClientRect().height;
    const translation = Number.parseFloat(row.style.transform.match(/^translateY\(([-\d.]+)px\)$/)?.[1] ?? "NaN");
    // Filtered turns retain keyed rows with exactly zero measured size.
    const empty = observed === 0 && height === 0 && item.size === 0;
    return (
      observed !== undefined &&
      (empty || (observed > 0 && height > 0)) &&
      Math.abs(observed - height) <= 1.5 &&
      Math.abs(height - item.size) <= 1.5 &&
      Number.isFinite(translation) &&
      Math.abs(translation - item.start) <= 1.5
    );
  });
}

/**
 * Windows `count` rows down to the visible range via @tanstack/react-virtual
 * (already a dependency): `renderRow(index)` is only called for rows near
 * the viewport, however large `count` is. Row sizes come from
 * `estimateSize` alone - no `measureElement` wiring, so it never re-reads
 * the DOM after mount, which is exactly right for the fixed/known-height
 * rows this wave's consumers have and keeps this a thin wrapper rather
 * than a dynamic-height layout engine.
 */
export function VirtualList({
  count,
  estimateSize,
  renderRow,
  dynamic,
  getItemKey,
  onChange,
  onLayout,
  anchorToEnd,
  followEnd = true,
  readingPoint,
  ref,
}: VirtualListProps) {
  const scrollRef = useRef<HTMLDivElement>(null);
  const clampedScrollRef = useRef<{ offset: number; clampedOffset: number } | null>(null);
  const commitGeometryRef = useRef<{ result: boolean } | null>(null);
  const [, requestGeometryCommit] = useReducer((revision: number) => revision + 1, 0);
  const measuredHeightsRef = useRef(new WeakMap<Element, number>());
  const publishOffsetRef = useRef<((offset: number, isScrolling: boolean) => void) | null>(null);
  const backwardMovementRef = useRef(false);
  const readingPointRef = useRef<
    | { row: number; id: string; offset: number; offsetInRow: number; height: number; width: number; viewport: number }
    | undefined
  >(undefined);
  // The key of the row holding the last recorded reading point. A count change
  // can insert rows above it (a preset switch, a prepend), moving the row to a
  // new index while the list still renders at the old offset.
  const readingRowKeyRef = useRef<ItemKey | undefined>(undefined);
  // The index that key held when it was captured. A count change shifts every
  // row by the same delta, so the extractor can probe the expected index
  // instead of scanning the whole list for it.
  const readingRowIndexRef = useRef<number | undefined>(undefined);
  // The reading row to keep mounted across a count change until the rendered
  // window reaches it again.
  const pinnedReadingKeyRef = useRef<ItemKey | undefined>(undefined);
  const prevCountRef = useRef(count);
  // The measurement-ready check runs from a layout effect, which can precede
  // the commit that would update a closure over count.
  const countRef = useRef(count);
  countRef.current = count;
  // The stable rangeExtractor reads the current key extractor through this ref,
  // so an inline getItemKey prop does not rebuild the extractor each render.
  const getItemKeyRef = useRef(getItemKey);
  getItemKeyRef.current = getItemKey;
  const recordedReadingTopRef = useRef<number | null>(null);
  // Every key the present DOM elements have been measured under, whether or
  // not the size differed from the estimate: itemSizeCache only receives the
  // differing sizes, so it cannot answer "has this row ever been measured".
  const measuredKeysRef = useRef(new Set<ItemKey>());
  // The row whose element triggered the resize being decided right now. Set
  // by the measurement wrapper immediately before upstream calls the rule.
  const measuredKeySnapshotRef = useRef<{ key: ItemKey; wasMeasured: boolean } | null>(null);
  // The leaf block the reader's eye rests on inside the recorded reading row,
  // and its place relative to that row's top. Content above it changing size
  // moves it inside the row, however the row itself moved on screen.
  const readingBlockRef = useRef<{ row: number; element: HTMLElement; offsetInRow: number; line: number } | null>(null);
  // The leaf a size change was deferred for during an iOS gesture, kept with
  // the place it held before the change. Its identity is how the flush knows
  // the reader is still on that content.
  const deferredCrossingRef = useRef<{ element: HTMLElement; offsetInRow: number; minLine: number } | null>(null);
  const deferredScrollOffsetRef = useRef<number | null>(null);
  const selfWriteRef = useRef<{ target: number } | null>(null);
  const iosTouchingRef = useRef(false);
  const iosJustTouchEndedRef = useRef(false);
  const layoutContextRef = useRef<{ widthBucket: number; estimateSize: (index: number) => number } | null>(null);
  const flushDeferredCrossingRef = useRef<() => void>(() => {});
  const recordReadingPointRef = useRef<() => void>(() => {});

  // The reading point is the one the reader had when they last moved. A
  // measurement that does not move the port leaves it alone, so a late growth
  // cannot redefine the reader's point by filling the viewport top itself.
  const recordReadingPoint = (force = false) => {
    const port = scrollRef.current;
    if (!port) return;
    const recorded = readingPointRef.current;
    const viewportChanged =
      recorded === undefined || recorded.width !== port.clientWidth || recorded.viewport !== port.clientHeight;
    // A reflow's own rule places the reading point, so a scroll event that
    // arrives while the recorded viewport no longer matches the port is not
    // the reader moving: it would pin a mid-reflow position as their place.
    if (viewportChanged && !force && recorded !== undefined) return;
    if (!force && !viewportChanged && recordedReadingTopRef.current === port.scrollTop) return;
    recordedReadingTopRef.current = port.scrollTop;
    readingPointRef.current = readingPoint?.();
    readingBlockRef.current = null;
    const point = readingPointRef.current;
    if (!point) return;
    readingRowKeyRef.current = virtualizer.options.getItemKey(point.row);
    readingRowIndexRef.current = point.row;
    const rowElement = port.querySelector<HTMLElement>(`[data-index="${point.row}"]`);
    if (!rowElement) return;
    // The reading point names one entry. A later reply in the same turn sits
    // below the reader, so its movement must not be read as growth above them.
    const entry = Array.from(rowElement.querySelectorAll<HTMLElement>("[data-view-anchor-id]")).find(
      (node) => node.dataset.viewAnchorId === point.id,
    );
    if (!entry) return;
    const visible = findVisibleLeafBlock(entry, port.getBoundingClientRect().top);
    if (!visible) return;
    const rowTop = rowElement.getBoundingClientRect().top;
    readingBlockRef.current = {
      row: point.row,
      element: visible,
      offsetInRow: visible.getBoundingClientRect().top - rowTop,
      line: port.getBoundingClientRect().top - rowTop,
    };
  };
  const pendingMeasurementsRef = useRef<Set<HTMLDivElement> | null>(null);

  // A measured list keeps the reader's place across row measurements (the
  // size-change rule below, and completing scroll writes the browser clamped)
  // while following the end, and always for a reader (onLayout): TranscriptBody
  // turns anchorToEnd off while a retained placement is pending. onLayout also
  // feeds the rule's movement record, which outlives the core's scroll
  // direction (reset 150ms after the last scroll).
  const keepsPlaceOnMeasure = dynamic && (anchorToEnd || onLayout !== undefined);

  // The one scroll write. Upstream's size-change rule reaches it through the
  // scrollToFn option with `adjustments`; the leaf-block compensation calls it
  // directly, so it never issues a second absolute scroll command.
  const writeScroll = (
    offset: number,
    options: { adjustments?: number; behavior?: "auto" | "smooth" | "instant" },
    instance: Virtualizer<HTMLDivElement, HTMLDivElement>,
  ) => {
    commitGeometryRef.current = null;
    if (options.adjustments === undefined) {
      // An absolute command supersedes any deferred compensation.
      deferredCrossingRef.current = null;
      selfWriteRef.current = null;
    }
    elementScroll(offset, options, instance);
    const port = instance.scrollElement;
    const target = offset + (options.adjustments ?? 0);
    if (options.adjustments !== undefined && port) {
      // A write past the current sizer clamps; publish the intended offset so
      // the read-back does not look like reader movement.
      selfWriteRef.current = { target: Math.max(0, target) };
    }
    if (!keepsPlaceOnMeasure) return;
    clampedScrollRef.current =
      port && target > Math.max(0, port.scrollHeight - port.clientHeight)
        ? { offset: target, clampedOffset: port.scrollTop }
        : null;
  };

  // A deferred correction belongs to the leaf it was measured for as long as
  // the reading line stays between the line's own recorded place and the
  // leaf's recorded bottom. Growth above the line moves the leaf without
  // moving the reader; a scroll above the recorded line or past the leaf's
  // bottom carried the reader onto other content, including a paragraph just
  // above the leaf. Returns the leaf's signed displacement from its recorded
  // place, or null once the line has left it.
  const deferredCrossingDisplacement = (
    port: HTMLElement,
    deferred: { element: HTMLElement; offsetInRow: number; minLine: number },
  ): number | null => {
    const rowElement = deferred.element.closest<HTMLElement>("[data-index]");
    if (rowElement === null) return null;
    const leaf = deferred.element.getBoundingClientRect();
    const rowTop = rowElement.getBoundingClientRect().top;
    const line = port.getBoundingClientRect().top - rowTop;
    // A line at or above the row's start reads the content before this turn.
    // Compensating a growth inside the row would pull the reader back into it.
    if (line <= 0) return null;
    if (line < deferred.minLine || line > deferred.offsetInRow + leaf.height) return null;
    return leaf.top - rowTop - deferred.offsetInRow;
  };

  // A crossing correction deferred through an iOS gesture lands once the
  // gesture and its momentum tail have settled, added to wherever the reader
  // ended up. A reader whose line left the deferred leaf is reading something
  // else and keeps their place. One correction is measured from the committed
  // geometry, so several measurements in the gesture pay for the content above
  // the leaf once. An absolute placement requested during the gesture waits on
  // the same flush and supersedes any crossing correction.
  const flushDeferredCrossing = () => {
    const deferredScrollOffset = deferredScrollOffsetRef.current;
    const deferred = deferredCrossingRef.current;
    if (deferred === null && deferredScrollOffset === null) return;
    const port = scrollRef.current;
    if (!port || !virtualizer.scrollElement) return;
    if (virtualizer.isScrolling || iosTouchingRef.current || iosJustTouchEndedRef.current) return;
    const current = port.scrollTop;
    const max = Math.max(0, port.scrollHeight - port.clientHeight);
    // Rubber-banding and the overscroll restore themselves; writing there
    // fights the bounce and lands on the wrong offset.
    if (current < 0 || current > max) return;
    if (deferredScrollOffset !== null) {
      deferredScrollOffsetRef.current = null;
      deferredCrossingRef.current = null;
      backwardMovementRef.current = false;
      virtualizer.scrollToOffset(deferredScrollOffset, { align: "start", behavior: "auto" });
      return;
    }
    if (deferred === null) return;
    deferredCrossingRef.current = null;
    if (!deferred.element.isConnected) return;
    const measured = deferredCrossingDisplacement(port, deferred);
    if (measured === null) return;
    const displacement = Math.round(measured);
    if (displacement === 0) return;
    const pending = clampedScrollRef.current;
    const target = Math.max(current, pending?.offset ?? 0);
    writeScroll(target, { adjustments: displacement, behavior: undefined }, virtualizer);
    virtualizer.scrollOffset = Math.max(0, target + displacement);
    if (hasCommittedGeometry(virtualizer, measuredHeightsRef.current)) recordReadingPoint(true);
  };
  useLayoutEffect(() => {
    flushDeferredCrossingRef.current = flushDeferredCrossing;
    recordReadingPointRef.current = () => recordReadingPoint();
  });

  // Equal-estimate measurements and same-range rectangles do not notify the
  // core. Record actual observations and request their missing React commit.
  const geometryOptions = {
    ...(dynamic || onLayout
      ? {
          measureElement: (
            node: HTMLDivElement,
            entry: ResizeObserverEntry | undefined,
            instance: Virtualizer<HTMLDivElement, HTMLDivElement>,
          ) => {
            // Rounding down lets the preceding row overlap the next reading point.
            commitGeometryRef.current = null;
            const box = entry?.borderBoxSize?.[0];
            const height = box ? Math.ceil(box.blockSize) : measureElement(node, entry, instance);
            const previous = measuredHeightsRef.current.get(node);
            measuredHeightsRef.current.set(node, height);
            if (previous !== height) requestGeometryCommit();
            const index = instance.indexFromElement(node);
            if (index >= 0) {
              const key = instance.options.getItemKey(index);
              measuredKeySnapshotRef.current = {
                key,
                wasMeasured: measuredKeysRef.current.has(key) || instance.itemSizeCache.has(key),
              };
              measuredKeysRef.current.add(key);
            }
            return height;
          },
        }
      : {}),
    // A dynamic list (job output) re-estimates offscreen rows on a width
    // bucket change, and the core does not notify when a rectangle change
    // leaves its range alone. Observe the rectangle for those lists too, so
    // the re-seed effect gets its commit.
    ...(dynamic || onLayout
      ? {
          observeElementRect: (
            instance: Virtualizer<HTMLDivElement, HTMLDivElement>,
            publish: (rect: { width: number; height: number }) => void,
          ) => {
            let previous: { width: number; height: number } | undefined;
            return observeElementRect(instance, (rect) => {
              const changed = !previous || previous.width !== rect.width || previous.height !== rect.height;
              previous = rect;
              publish(rect);
              if (changed) requestGeometryCommit();
            });
          },
        }
      : {}),
    ...(dynamic || onLayout
      ? {
          observeElementOffset: (
            instance: Virtualizer<HTMLDivElement, HTMLDivElement>,
            publish: (offset: number, isScrolling: boolean) => void,
          ) => {
            publishOffsetRef.current = publish;
            const dispose = observeElementOffset(instance, (offset, isScrolling) => {
              const selfWrite = selfWriteRef.current;
              if (selfWrite !== null) {
                selfWriteRef.current = null;
                // A measured adjustment is already in the core's offset. Let it
                // consume the write without starting a scroll and a second
                // layout when the scroll settles. Keep an active gesture active.
                const echo = offset === selfWrite.target && offset === instance.scrollOffset;
                publish(
                  Math.abs(offset - selfWrite.target) <= 1.5 ? selfWrite.target : offset,
                  isScrolling && (!echo || instance.isScrolling),
                );
              } else {
                if (isScrolling) {
                  // A reader's own scroll re-baselines the reading point here,
                  // not in onChange: a scroll that leaves the rendered range
                  // unchanged never reaches onChange, and a stale baseline would
                  // compensate the next measurement against the wrong place. The
                  // movement record also outlives the core's scroll direction,
                  // which resets 150ms after the last scroll event.
                  const previous = instance.scrollOffset;
                  // A count change that inserts rows above the reader moves the
                  // core's offset before its write lands, so the write's own
                  // scroll event reports the offset it already holds. That is
                  // the virtualizer keeping the row in place, not the reader
                  // moving, and re-recording here would lose the member the
                  // reading line was on.
                  if (previous === null || offset !== previous) {
                    if (previous !== null) backwardMovementRef.current = offset < previous;
                    recordReadingPointRef.current();
                  }
                  // A deferred correction belongs to the leaf it was measured
                  // for, judged by that leaf's recorded place rather than the
                  // reading point this scroll re-recorded from the shifted
                  // layout: growth above the line moves the leaf there without
                  // moving the reader. A reader who moved onto other content,
                  // even inside the same row, is not waiting for that content
                  // to settle.
                  const deferred = deferredCrossingRef.current;
                  const deferredPort = deferred === null ? null : instance.scrollElement;
                  if (
                    deferred !== null &&
                    (deferredPort === null || deferredCrossingDisplacement(deferredPort, deferred) === null)
                  ) {
                    deferredCrossingRef.current = null;
                  }
                  // A port move redefines where the reader is; the row pinned
                  // across a count change need not stay mounted off-window.
                  pinnedReadingKeyRef.current = undefined;
                }
                publish(offset, isScrolling);
              }
              flushDeferredCrossingRef.current();
            });
            return () => {
              if (publishOffsetRef.current === publish) publishOffsetRef.current = null;
              backwardMovementRef.current = false;
              dispose?.();
            };
          },
        }
      : {}),
  };

  // A count change can insert rows above the reader's row (a verbosity preset
  // that reveals tool rows, a prepend) and move it to a new index in one
  // commit. The normal window is computed from the pre-change offset, so the
  // reading row would unmount for a frame and remount as a new DOM node,
  // losing focus, selection and any external reference to it. Keep that one
  // row inside the rendered index list until the window reaches it again.
  // The pin is released as soon as the row is in the normal window, or once
  // the reader moves the port (below).
  const rangeExtractor = useCallback((range: Range) => {
    const base = defaultRangeExtractor(range);
    const pinnedKey = pinnedReadingKeyRef.current;
    if (pinnedKey === undefined || range.count === 0) return base;
    const keyAt = (index: number) => getItemKeyRef.current?.(index) ?? index;
    const matches = (index: number) => index >= 0 && index < range.count && keyAt(index) === pinnedKey;
    let pinnedIndex = -1;
    // Item keys are unique, so the row is at its last index plus the count
    // change. Probe the few rows around that prediction before scanning.
    const expected = readingRowIndexRef.current;
    if (expected !== undefined) {
      for (const candidate of [expected - 2, expected - 1, expected, expected + 1, expected + 2]) {
        if (matches(candidate)) {
          pinnedIndex = candidate;
          break;
        }
      }
    }
    if (pinnedIndex < 0) {
      for (let index = 0; index < range.count; index += 1) {
        if (keyAt(index) === pinnedKey) {
          pinnedIndex = index;
          break;
        }
      }
    }
    if (pinnedIndex < 0) {
      pinnedReadingKeyRef.current = undefined;
      return base;
    }
    if (base.includes(pinnedIndex)) {
      pinnedReadingKeyRef.current = undefined;
      return base;
    }
    let insertAt = base.length;
    for (let position = 0; position < base.length; position += 1) {
      if ((base[position] ?? 0) > pinnedIndex) {
        insertAt = position;
        break;
      }
    }
    base.splice(insertAt, 0, pinnedIndex);
    return base;
  }, []);

  const virtualizer = useVirtualizer<HTMLDivElement, HTMLDivElement>({
    count,
    getScrollElement: () => scrollRef.current,
    estimateSize,
    overscan: DEFAULT_OVERSCAN,
    getItemKey,
    rangeExtractor,
    onChange: (instance, sync) => {
      // A clamped write and a deferred crossing correction both name an offset
      // the port cannot hold yet, so the committed geometry below is the
      // baseline.
      if (deferredCrossingRef.current === null && clampedScrollRef.current === null) recordReadingPoint();
      onChange?.(instance, sync);
    },
    ...geometryOptions,
    ...(anchorToEnd
      ? {
          anchorTo: "end" as const,
          followOnAppend: followEnd,
          // The core's distance from the end is never negative, so no
          // position is within a negative threshold.
          scrollEndThreshold: followEnd ? END_ANCHOR_THRESHOLD_PX : -1,
        }
      : {}),
    ...(keepsPlaceOnMeasure || onLayout !== undefined ? { scrollToFn: writeScroll } : {}),
  });
  // Pin before the window is computed: the count-change render must already
  // include the reading row, or React unmounts its element in this commit.
  if (count !== prevCountRef.current) {
    const previousCount = prevCountRef.current;
    prevCountRef.current = count;
    if (readingRowKeyRef.current !== undefined) {
      pinnedReadingKeyRef.current = readingRowKeyRef.current;
      const index = readingRowIndexRef.current;
      if (index !== undefined) readingRowIndexRef.current = index + (count - previousCount);
    }
  }
  const items = virtualizer.getVirtualItems();
  const totalSize = virtualizer.getTotalSize();

  // The handle is attached before the layout effects below run consumer
  // callbacks, so a consumer callback that reserves the port sees it
  // populated even in the commit that re-creates the handle.
  useImperativeHandle(
    ref,
    () => ({
      scrollToIndex: (index, options) => {
        commitGeometryRef.current = null;
        backwardMovementRef.current = false;
        virtualizer.scrollToIndex(index, options);
      },
      scrollToOffset: (offset) => {
        commitGeometryRef.current = null;
        virtualizer.scrollToOffset(offset);
      },
      getScrollElement: () => scrollRef.current,
      isMeasurementReady: () => {
        const el = scrollRef.current;
        if (!el || el.clientHeight === 0) return false;
        const sizer = el.firstElementChild as HTMLElement | null;
        if (Number.parseFloat(sizer?.style.height ?? "") !== virtualizer.getTotalSize()) return false;
        if (!dynamic || countRef.current === 0) return true;
        const rows = virtualizer.getVirtualItems();
        return (
          rows.length > 0 &&
          rows.every((item) => {
            const node = virtualizer.elementsCache.get(item.key);
            if (!node) return false;
            const observed = measuredHeightsRef.current.get(node);
            const height = node.getBoundingClientRect().height;
            // Filtered turns retain keyed rows with exactly zero measured size.
            const empty = observed === 0 && height === 0 && item.size === 0;
            return (
              observed !== undefined &&
              (empty || (observed > 0 && height > 0)) &&
              Math.abs(observed - height) <= 1.5 &&
              Math.abs(height - item.size) <= 1.5
            );
          })
        );
      },
      isLayoutCurrent: () =>
        commitGeometryRef.current !== null
          ? commitGeometryRef.current.result
          : hasCommittedGeometry(virtualizer, measuredHeightsRef.current),
      noteBackwardMovement: () => {
        backwardMovementRef.current = true;
      },
      getVisibleRange: () => {
        // Mounted rows include the overscan above and below the viewport,
        // which premeasures them without showing them.
        const top = virtualizer.scrollOffset ?? 0;
        const bottom = top + (virtualizer.scrollRect?.height ?? 0);
        const items = virtualizer.getVirtualItems().filter((item) => item.end > top && item.start < bottom);
        const first = items[0];
        const last = items[items.length - 1];
        if (!first || !last) return null;
        return { startIndex: first.index, endIndex: last.index };
      },
    }),
    [dynamic, virtualizer],
  );

  const cancelPendingScroll = () => {
    commitGeometryRef.current = null;
    const hadClampedScroll = clampedScrollRef.current !== null;
    clampedScrollRef.current = null;
    deferredScrollOffsetRef.current = null;
    backwardMovementRef.current = false;
    const port = scrollRef.current;
    if (!port) return;
    const scrollTop = port.scrollTop;
    // The queued frame reads the current target. Replacing it with the port's
    // offset would undo a one-pixel gesture and discard deferred iOS resizes.
    // biome-ignore lint/complexity/useLiteralKeys: Use typed access until TanStack exposes public scroll cancellation.
    virtualizer["scrollState"] = null;
    // Even a same-offset command can leave an unread write echo that would
    // swallow the first pixel. Consume it without ending a native drag.
    const scrolling = !hadClampedScroll && virtualizer.scrollOffset === scrollTop && virtualizer.isScrolling;
    publishOffsetRef.current?.(scrollTop, scrolling);
  };
  const syncReaderMovement = (beforeOffset: number) => {
    const port = scrollRef.current;
    if (!port || !Number.isFinite(beforeOffset) || port.scrollTop === beforeOffset) return;
    const afterOffset = port.scrollTop;
    backwardMovementRef.current = afterOffset < beforeOffset;
    // Observations preserve signed movement without replacing a newer command.
    publishOffsetRef.current?.(beforeOffset, false);
    publishOffsetRef.current?.(afterOffset, true);
  };

  // Upstream onChange runs before React commits the new sizer and row window.
  // Measurement writes precede the sizer commit, and consumers restoring a
  // measured position need that committed geometry. Running all three steps in
  // one layout effect shares a single synchronous geometry check per commit
  // while keeping mutations (writeScroll, measureElement, scrollToOffset) live.
  useLayoutEffect(() => {
    let inCommit = true;
    const checkCommittedGeometry = () => {
      if (!inCommit) return hasCommittedGeometry(virtualizer, measuredHeightsRef.current);
      if (commitGeometryRef.current !== null) return commitGeometryRef.current.result;
      const result = hasCommittedGeometry(virtualizer, measuredHeightsRef.current);
      commitGeometryRef.current = { result };
      return result;
    };
    try {
      // Row translations and the viewport commit here, after any upstream
      // onChange already ran with the pre-commit geometry. A snapshot taken
      // mid-compensation names a position the reader never held, so replace it
      // with the committed one. A deferred crossing correction owns its leaf
      // until it lands, even if this commit inserted content above the leaf.
      if (deferredCrossingRef.current === null && clampedScrollRef.current === null && checkCommittedGeometry()) {
        recordReadingPoint(true);
      }
      if (onChange) {
        onChange(virtualizer, false);
        commitGeometryRef.current = null;
      }

      const pending = clampedScrollRef.current;
      clampedScrollRef.current = null;
      const port = scrollRef.current;
      let flushed = false;
      if (pending !== null && port !== null) {
        flushed = port.scrollTop === pending.clampedOffset && virtualizer.scrollOffset === pending.offset;
        if (flushed) {
          port.scrollTop = pending.offset;
          commitGeometryRef.current = null;
        }
      }
      if (flushed && deferredCrossingRef.current === null && checkCommittedGeometry()) {
        recordReadingPoint(true);
      }

      if (!onLayout) return;
      const committedPort = scrollRef.current;
      const committed: CommittedVirtualListLayout = {
        virtualizer,
        isCurrent: () =>
          scrollRef.current === committedPort &&
          virtualizer.scrollElement === committedPort &&
          checkCommittedGeometry(),
        scrollToOffset: (offset) => {
          commitGeometryRef.current = null;
          backwardMovementRef.current = false;
          if (iosGestureActive(virtualizer)) {
            // Native momentum owns the port until it settles; a placement
            // written now is overwritten by the fling.
            deferredScrollOffsetRef.current = offset;
            return;
          }
          deferredScrollOffsetRef.current = null;
          virtualizer.scrollToOffset(offset, { align: "start", behavior: "auto" });
        },
        cancelPendingScroll,
        syncReaderMovement,
      };
      if (committed.isCurrent()) {
        onLayout(committed);
      }
    } finally {
      inCommit = false;
      commitGeometryRef.current = null;
    }
  });

  // A resize that left the reader's own entry exactly where it was inside its
  // row happened below their reading line, whether the entry grew or shrank. A
  // shrink that can reach the row's own top edge keeps the top-edge rule below,
  // which is what a reader near that edge follows. A reflow (different width or
  // viewport) has its own rule for where the reading point belongs, and a
  // reader at the end is following new content, so neither is held here.
  // A prepend can move the reading row to a new index, so its recorded key,
  // not the index it held when the point was taken, names the row.
  const isReadingPointRow = (item: { index: number; key: ItemKey }) => {
    const recorded = readingPointRef.current;
    if (!recorded) return false;
    return readingRowKeyRef.current !== undefined ? item.key === readingRowKeyRef.current : recorded.row === item.index;
  };
  const keepsReadingEntry = (
    item: { index: number; key: ItemKey },
    instance: Virtualizer<HTMLDivElement, HTMLDivElement>,
    offset: number,
  ) => {
    const port = instance.scrollElement;
    const recorded = readingPointRef.current;
    if (!port || !recorded) return false;
    if (!isReadingPointRow(item)) return false;
    if (port.clientWidth !== recorded.width || port.clientHeight !== recorded.viewport) return false;
    const entry = Array.from(port.querySelectorAll<HTMLElement>("[data-view-anchor-id]")).find(
      (node) => node.dataset.viewAnchorId === recorded.id,
    );
    if (!entry) return false;
    const viewportTop = port.getBoundingClientRect().top;
    const rect = entry.getBoundingClientRect();
    if (Math.abs(rect.top - viewportTop - recorded.offset) > 1) return false;
    // Growth inside the entry (a diagram above the visible paragraph) keeps the
    // entry's top and moves the text under the reading line, so only an entry
    // that kept its own height grew after the reader.
    if (Math.abs(rect.height - recorded.height) > 1) return false;
    return offset + recorded.viewport < instance.getTotalSize() - 4;
  };

  // A touch, its momentum tail, or a fling owns the port on iOS: corrections
  // wait for the settled offset instead of being written through the finger.
  const iosGestureActive = (instance: Virtualizer<HTMLDivElement, HTMLDivElement>): boolean =>
    isIosWebKit() && (iosTouchingRef.current || iosJustTouchEndedRef.current || instance.isScrolling);

  // The reading point can be a member of a row whose siblings above it grew:
  // an older page can insert calls into an expanded run. The member keeps its
  // place in the content but moves on screen, which keepsReadingEntry rejects.
  // Its own movement inside the row is the insertion above it, so pay exactly
  // that displacement instead of following the row's top edge.
  const readingAnchorDisplacement = (
    item: { index: number; key: ItemKey },
    instance: Virtualizer<HTMLDivElement, HTMLDivElement>,
    offset: number,
  ): { element: HTMLElement; offsetInRow: number; adjustment: number } | undefined => {
    const port = instance.scrollElement;
    const recorded = readingPointRef.current;
    const block = readingBlockRef.current;
    if (!port || !recorded || !isReadingPointRow(item)) return undefined;
    if (port.clientWidth !== recorded.width || port.clientHeight !== recorded.viewport) return undefined;
    if (offset + recorded.viewport >= instance.getTotalSize() - 4) return undefined;
    const row = port.querySelector<HTMLElement>(`[data-index="${item.index}"]`);
    if (!row) return undefined;
    // A row that exposes a body leaf block already moves the reader's text
    // through crossingDecision; this rule covers anchors without one, such as
    // a tool call member inside an expanded run.
    if (block?.element.isConnected && row.contains(block.element)) return undefined;
    const anchor = Array.from(row.querySelectorAll<HTMLElement>("[data-view-anchor-id]")).find(
      (node) => node.dataset.viewAnchorId === recorded.id,
    );
    if (!anchor) return undefined;
    const displacement = anchor.getBoundingClientRect().top - row.getBoundingClientRect().top - recorded.offsetInRow;
    return Math.abs(displacement) <= 1
      ? undefined
      : { element: anchor, offsetInRow: recorded.offsetInRow, adjustment: Math.round(displacement) };
  };

  // A member correction shares the leaf path's deferral: while an iOS gesture
  // owns the port, hold the member's recorded place and let the settled flush
  // pay the displacement if the reader is still on that member.
  const deferReadingAnchor = (
    displacement: { element: HTMLElement; offsetInRow: number; adjustment: number },
    instance: Virtualizer<HTMLDivElement, HTMLDivElement>,
  ): boolean => {
    if (!iosGestureActive(instance)) return false;
    deferredCrossingRef.current ??= {
      element: displacement.element,
      offsetInRow: displacement.offsetInRow,
      // The reading line sat inside the member when it was captured, so the
      // member's recorded top is the line's floor: a fling above it carried
      // the reader onto other content.
      minLine: displacement.offsetInRow,
    };
    return true;
  };

  // A leaf block inside a backward crossing row moved because content above it
  // changed size, so compensate exactly that signed displacement. Content
  // below the reading line arrived after the reader and leaves their place
  // alone. During an iOS gesture the correction is deferred to the leaf's
  // settled place instead of being written through the finger.
  const crossingDecision = (
    item: { index: number; key: ItemKey; start: number; end: number },
    instance: Virtualizer<HTMLDivElement, HTMLDivElement>,
    offset: number,
  ): boolean | undefined => {
    const port = instance.scrollElement;
    const recorded = readingPointRef.current;
    const block = readingBlockRef.current;
    if (!port || !recorded || !block) return undefined;
    if (!isReadingPointRow(item)) return undefined;
    if (!block.element.isConnected) return undefined;
    if (port.clientWidth !== recorded.width || port.clientHeight !== recorded.viewport) return undefined;
    // A reader at the end is following new content, not holding a place.
    if (offset + recorded.viewport >= instance.getTotalSize() - 4) return undefined;
    const rowElement = block.element.closest<HTMLElement>("[data-index]");
    if (!rowElement || rowElement.dataset.index !== String(item.index)) return undefined;
    const displacement =
      block.element.getBoundingClientRect().top - rowElement.getBoundingClientRect().top - block.offsetInRow;
    if (Math.abs(displacement) <= 1) return false;
    if (iosGestureActive(instance)) {
      // Keep the first baseline for the whole gesture: later measurements in
      // the same gesture measure the same leaf from the place it started.
      deferredCrossingRef.current ??= {
        element: block.element,
        offsetInRow: block.offsetInRow,
        minLine: Math.min(block.line, block.offsetInRow),
      };
      return false;
    }
    const adjustment = Math.round(displacement);
    if (adjustment === 0) return false;
    // Later changes in this batch measure against the place this leaf now
    // holds, so the compensation is paid once.
    block.offsetInRow += adjustment;
    writeScroll(offset, { adjustments: adjustment, behavior: undefined }, instance);
    instance.scrollOffset = Math.max(0, offset + adjustment);
    return false;
  };

  // Width changes can remeasure cached rows during a backward gesture.
  // Anchor rows fully above the viewport while retaining the upstream
  // protection against adjustment within a partially visible backward row.
  virtualizer.shouldAdjustScrollPositionOnItemSizeChange = keepsPlaceOnMeasure
    ? (item, _delta, instance) => {
        // The intended offset includes earlier adjustments in this batch,
        // even before the DOM sizer grows enough to accept those writes.
        const offset = instance.scrollOffset ?? instance.scrollElement?.scrollTop ?? 0;
        const backward = instance.scrollDirection === "backward" || backwardMovementRef.current;
        if (keepsReadingEntry(item, instance, offset) && (_delta > 0 || offset + _delta > item.start)) {
          return false;
        }
        const snapshot = measuredKeySnapshotRef.current?.key === item.key ? measuredKeySnapshotRef.current : null;
        if (snapshot) measuredKeySnapshotRef.current = null;
        const wasMeasured =
          snapshot?.wasMeasured ?? (instance.itemSizeCache.has(item.key) || measuredKeysRef.current.has(item.key));
        // A shrink moved content inside this row, in either scroll direction,
        // and the leaf's own displacement is the only thing that separates a
        // resize below the reading line from one that moved the reader's entry.
        if (wasMeasured && item.start < offset && item.end > offset) {
          const anchorDisplacement = readingAnchorDisplacement(item, instance, offset);
          if (anchorDisplacement !== undefined) {
            if (deferReadingAnchor(anchorDisplacement, instance)) return false;
            writeScroll(offset, { adjustments: anchorDisplacement.adjustment, behavior: undefined }, instance);
            instance.scrollOffset = Math.max(0, offset + anchorDisplacement.adjustment);
            return false;
          }
          if (backward || _delta < 0) {
            const decision = crossingDecision(item, instance, offset);
            if (decision !== undefined) return decision;
          }
        }
        // With no leaf to follow, a shrinking crossing row keeps its top edge.
        // Subtracting its whole shrink is only meaningful when the viewport can
        // reach that edge; otherwise the row leaves the viewport and the
        // reading line with it.
        if (_delta < 0 && item.start < offset && item.end > offset && Math.max(0, offset + _delta) < item.start) {
          return false;
        }
        return item.start < offset && (!wasMeasured || !backward || item.end <= offset);
      }
    : undefined;

  // Dynamic mode exposes whether the virtualizer currently OWNS and has
  // measured a row's PRESENT element, distinct from any historical size it
  // remembers for the row's key. react-virtual's itemSizeCache is historical:
  // resizeItem only writes it when the measured size differs from the
  // remembered/estimated one, so a row whose real height equals its estimate
  // never enters it, and a stale zero from a prior element survives a remount
  // until the ResizeObserver reports again. Neither is measurement readiness.
  // Ref attachment must not measure synchronously: collapsing short rows can
  // mount another window, whose refs notify React inside the same nested commit
  // chain. Drain each window after the commit, but commit its corrected sizer
  // before the browser delivers scroll/resize observations. New refs join the
  // next microtask, not this measurement stack.
  const measureRef = useCallback(
    (node: HTMLDivElement | null) => {
      if (node === null) {
        virtualizer.measureElement(null);
        return;
      }
      const pending = pendingMeasurementsRef.current;
      if (pending) {
        pending.add(node);
        return;
      }
      const batch = new Set([node]);
      pendingMeasurementsRef.current = batch;
      queueMicrotask(() => {
        if (pendingMeasurementsRef.current !== batch) return;
        pendingMeasurementsRef.current = null;
        const port = scrollRef.current;
        if (!port) return;
        flushSync(() => {
          virtualizer.measureElement(null);
          for (const row of batch) {
            if (!row.isConnected || row.parentElement !== port.firstElementChild) continue;
            virtualizer.measureElement(row);
            // Attaching the present element is also this key's first
            // observation when a scroll defers the measurement itself: the
            // rule must treat its later growth as a re-measurement, not as a
            // size the reader never saw.
            const index = virtualizer.indexFromElement(row);
            if (index >= 0) {
              const key = virtualizer.options.getItemKey(index);
              measuredKeysRef.current.add(key);
            }
            row.setAttribute("data-measured", "");
          }
        });
      });
    },
    [virtualizer],
  );
  useLayoutEffect(() => {
    if (!dynamic) return;
    return () => {
      pendingMeasurementsRef.current = null;
    };
  }, [dynamic]);

  // iOS defers our own partial adjustment while a touch is in flight and for
  // the momentum tail after it, matching the core's own size-change deferral.
  useLayoutEffect(() => {
    if (!dynamic) return;
    const port = scrollRef.current;
    if (!port) return;
    let timer: number | null = null;
    let touchTarget: HTMLElement | null = null;
    const detachTouchTarget = () => {
      if (touchTarget === null) return;
      touchTarget.removeEventListener("touchend", onTouchEnd);
      touchTarget.removeEventListener("touchcancel", onTouchEnd);
      touchTarget = null;
    };
    // A cancelled touch ends the gesture too; without this the deferral would
    // outlive the gesture and hold a compensation until the next touch. The
    // touched row can leave the tree mid-fling, and then touchend bubbles only
    // through its detached subtree, never reaching this port: the touch keeps
    // the target it started on, whose own end still arrives. A pointercancel
    // is not a finger lift: WebKit sends it when it takes the drag over for
    // native scrolling, and the touch is still down.
    const onTouchEnd = () => {
      if (!iosTouchingRef.current) return;
      iosTouchingRef.current = false;
      detachTouchTarget();
      if (!isIosWebKit()) return;
      if (timer !== null) window.clearTimeout(timer);
      iosJustTouchEndedRef.current = true;
      timer = window.setTimeout(() => {
        timer = null;
        iosJustTouchEndedRef.current = false;
        flushDeferredCrossingRef.current();
      }, IOS_TOUCH_SETTLE_MS);
    };
    const onTouchStart = (event: TouchEvent) => {
      iosTouchingRef.current = true;
      iosJustTouchEndedRef.current = false;
      if (timer !== null) {
        window.clearTimeout(timer);
        timer = null;
      }
      detachTouchTarget();
      const target = event.target;
      if (target instanceof HTMLElement) {
        touchTarget = target;
        target.addEventListener("touchend", onTouchEnd, { passive: true });
        target.addEventListener("touchcancel", onTouchEnd, { passive: true });
      }
    };
    port.addEventListener("touchstart", onTouchStart, { passive: true });
    port.addEventListener("touchend", onTouchEnd, { passive: true });
    port.addEventListener("touchcancel", onTouchEnd, { passive: true });
    return () => {
      port.removeEventListener("touchstart", onTouchStart);
      port.removeEventListener("touchend", onTouchEnd);
      port.removeEventListener("touchcancel", onTouchEnd);
      detachTouchTarget();
      if (timer !== null) window.clearTimeout(timer);
      iosTouchingRef.current = false;
      iosJustTouchEndedRef.current = false;
    };
  }, [dynamic]);

  // The core keeps a row's measured size across viewport widths and estimator
  // changes. A stale offscreen size would remount that row at the old layout,
  // so re-seed every measured row outside the rendered window from the current
  // estimate when the width bucket or the estimator changes. Mounted rows are
  // left alone: the ResizeObserver owns their present height, and discarding it
  // would undo the compensation for a row that grew in the same commit.
  useLayoutEffect(() => {
    if (!dynamic) return;
    const port = scrollRef.current;
    if (!port) return;
    const widthBucket = widthBucketFor(port.clientWidth);
    const previous = layoutContextRef.current;
    layoutContextRef.current = { widthBucket, estimateSize };
    if (previous === null) return;
    if (previous.widthBucket === widthBucket && previous.estimateSize === estimateSize) return;
    // A prepend shifts every index, so each row is resolved by its key at its
    // current index: resizeItem writes through getItemKey(index), and a
    // remembered index would land the estimate on a different row.
    // resizeItem runs the size-change rule, and a re-estimate of an offscreen
    // row above the reader returns true from it, issuing a scroll adjustment
    // per row. For a reader at the tail that is not the end anchor's own
    // correction: rows below the viewport shrink the end too, so compensating
    // only the rows above leaves the reader above the end, and every later row
    // in the loop re-seeds against a distance that no longer counts as the
    // end. At the tail the end anchor's own branch in resizeItem already
    // carries the reader through the whole re-seed, so suppress the rule
    // there; a reader up in history still needs the rule's per-row
    // compensation for the reflow.
    const endDistance = Math.max(
      0,
      virtualizer.getTotalSize() - (virtualizer.scrollRect?.height ?? 0) - (virtualizer.scrollOffset ?? 0),
    );
    // A held reader (followEnd off) satisfies no position against the core's
    // negative scrollEndThreshold, so the end distance alone must not count as
    // following the tail here either.
    const anchorsTail =
      virtualizer.options.anchorTo === "end" && endDistance <= (virtualizer.options.scrollEndThreshold ?? -1);
    const sizeChangeRule = virtualizer.shouldAdjustScrollPositionOnItemSizeChange;
    // Every decision reads the layout as it stood before this loop resized
    // anything, or the writes the earlier rows issue during the loop move the
    // offsets the later rows compare against. Only rows that ended entirely
    // above the viewport may carry the reader.
    // The core's measurement list is a live view it rewrites in place when a
    // change handler reads the layout, so the pre-loop sizes are copied into
    // plain numbers before the first resize. Walking the rows from the last
    // down keeps each earlier row outside that rewrite's range until its own
    // turn, so every row's delta is the difference from its own old size.
    const initialOffset = virtualizer.scrollOffset ?? port.scrollTop;
    const rawMeasurements = virtualizer.measurementsCache;
    const snapshot = Array.from({ length: count }, (_, index) => {
      const measurement = rawMeasurements[index];
      return measurement ? { end: measurement.end } : undefined;
    });
    virtualizer.shouldAdjustScrollPositionOnItemSizeChange = anchorsTail
      ? () => false
      : (item) => (snapshot[item.index]?.end ?? item.end) <= initialOffset;
    try {
      for (let index = count - 1; index >= 0; index -= 1) {
        const key = virtualizer.options.getItemKey(index);
        if (virtualizer.elementsCache.get(key)?.isConnected) continue;
        if (!virtualizer.itemSizeCache.has(key)) continue;
        virtualizer.resizeItem(index, estimateSize(index));
        measuredKeysRef.current.delete(key);
      }
    } finally {
      virtualizer.shouldAdjustScrollPositionOnItemSizeChange = sizeChangeRule;
    }
  });

  // A rolling window replaces the item set without changing the count, so
  // bookkeeping keyed by row identity would grow with the stream's lifetime.
  // Rows that remain in the list keep their entries, even off-window.
  useLayoutEffect(() => {
    if (!(dynamic || onLayout)) return;
    pruneMeasuredKeys(measuredKeysRef.current, (index) => virtualizer.options.getItemKey(index), count);
  });

  return (
    <div ref={scrollRef} className={CLASS.root}>
      <div className={CLASS.sizer} style={{ height: totalSize }}>
        {items.map((item) => (
          <div
            key={item.key}
            data-index={item.index}
            ref={dynamic ? measureRef : undefined}
            className={CLASS.item}
            // dynamic mode never writes an inline height here: measureElement
            // reads this same element's offsetHeight (both on mount and via
            // ResizeObserver), so if the virtualizer's own item.size were
            // written back as this element's height, the read would always
            // just play back what was last written - no box-size change is
            // ever observable, and a row's real content height is never
            // adopted (T5b's live finding: a settled row stayed pinned at its
            // 96px estimate while its real content measured 337px, silently
            // overlapping the next row). Leaving height unset lets the box's
            // rendered size come from the content alone (the .item class's
            // position: absolute takes it out of flow, so this never affects
            // layout of anything else) - non-dynamic rows are unaffected,
            // keeping their known/fixed height exactly as before.
            style={
              dynamic
                ? { transform: `translateY(${item.start}px)` }
                : { height: item.size, transform: `translateY(${item.start}px)` }
            }
          >
            {renderRow(item.index)}
          </div>
        ))}
      </div>
    </div>
  );
}
