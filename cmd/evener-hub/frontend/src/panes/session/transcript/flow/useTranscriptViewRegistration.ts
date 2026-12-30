import { type RefObject, useCallback, useLayoutEffect, useReducer, useRef } from "react";
import { isEntryTranscriptLocalOpening } from "../../../../stores/entryTranscriptRoutes";
import { threadsStore } from "../../../../stores/threads";
import type { CommittedVirtualListLayout, VirtualListHandle } from "../../../../widgets";
import type { TranscriptReadView } from "../transcriptReadView";
import { isAtBottom, readScrollMetrics, type ScrollMetrics } from "./scrollMetrics";
import {
  type CapturedTranscriptView,
  completeTranscriptViewRestore,
  registerTranscriptView,
  retainedTranscriptCapture,
} from "./transcriptViewRegistry";
import {
  type AnchorSettlement,
  anchorFromCapture,
  captureElementView,
  captureTranscriptFocus,
  focusCapturedEntry,
  type PendingTranscriptViewRestore,
  positionForAnchor,
  readAnchorPositions,
  readingPointOffset,
  restoreTopAnchor,
  retainedPlacements,
  type ViewAnchorPosition,
} from "./viewAnchor";

export interface UseTranscriptViewRegistrationOptions {
  enabled: boolean;
  id: string;
  logicalRef?: string;
  layout?: string;
  viewKey?: string;
  initialViewCapture?: CapturedTranscriptView;
  readView?: TranscriptReadView;
  listRef?: RefObject<VirtualListHandle | null>;
  measure?: (el: HTMLElement) => ScrollMetrics;
  measureAnchors?: (el: HTMLElement) => ViewAnchorPosition[];
  anchorEntries?: readonly Omit<ViewAnchorPosition, "offset" | "height">[];
  /** Resolves a pre-settlement stream anchor id to the recorded item's key. */
  settlement?: AnchorSettlement;
  renderedRowCount?: number;
  /** Restore DOM focus only while this view still owns workspace focus. */
  canRestoreFocus?: () => boolean;
  focusFallback?: () => void;
  announce?: (summary: string) => void;
  /** Reads the owning reader's live following-bottom intent for reflow captures. */
  followingBottom?: () => boolean;
  /** Reports whether a disclosure baseline update awaits the commit that renders it. */
  disclosureBaselinePending?: { current: boolean };
}

export interface UseTranscriptViewRegistrationResult {
  restoreAfterMeasurement(): void;
  hasRetainedPlacement(): boolean;
  isPlacementPending(): boolean;
  restoreAfterLayout(layout: CommittedVirtualListLayout): void;
}

function captureIsCurrent(captured: CapturedTranscriptView, readView?: TranscriptReadView): boolean {
  return (
    !readView ||
    (readView.alive &&
      (captured.positioningRevision === undefined || captured.positioningRevision === readView.positioningRevision))
  );
}

function viewportChanged(captured: CapturedTranscriptView | undefined, el: HTMLElement): boolean {
  const point = captured?.readingPoint;
  return !!point && (point.viewportWidth !== el.clientWidth || point.viewportHeight !== el.clientHeight);
}

/**
 * Registers the shared body with the transition registry without taking
 * ownership of ordinary append/prepend scrolling. The body calls the result
 * from VirtualList's measurement callback; the view-key layout effect covers
 * hosts whose row measurement callback does not fire for a config commit.
 */
export function useTranscriptViewRegistration(
  options: UseTranscriptViewRegistrationOptions,
): UseTranscriptViewRegistrationResult {
  const { enabled, id, logicalRef, layout, readView } = options;
  const [, retryOpeningPlacement] = useReducer((revision: number) => revision + 1, 0);
  const optionsRef = useRef(options);
  optionsRef.current = options;
  const latestCaptureRef = useRef<CapturedTranscriptView | undefined>(undefined);
  const previousAnchorEntriesRef = useRef(options.anchorEntries);
  const observedPlanRef = useRef(false);
  const heldForOpeningRef = useRef(false);
  if ((options.anchorEntries?.length ?? 0) > 0) observedPlanRef.current = true;
  const regroupCaptureRef = useRef<CapturedTranscriptView | undefined>(undefined);
  const committedLayoutRef = useRef<CommittedVirtualListLayout | undefined>(undefined);
  const pendingRef = useRef<PendingTranscriptViewRestore | null>(
    options.initialViewCapture && captureIsCurrent(options.initialViewCapture, readView)
      ? {
          captured: options.initialViewCapture,
          readView,
          positioningRevision: readView?.positioningRevision,
          restoreFocus: true,
          scrollRequested: false,
          anchorRestored: false,
          focusScrollRequested: false,
          viewportReflow: false,
        }
      : null,
  );
  const placementIdentityRef = useRef({ id, logicalRef });
  if (placementIdentityRef.current.id !== id || placementIdentityRef.current.logicalRef !== logicalRef) {
    // Child measurement effects run before registration effects. A reused
    // pane must discard the old demand before those children can consume it.
    pendingRef.current = null;
    latestCaptureRef.current = undefined;
    committedLayoutRef.current = undefined;
    // Completed placement is also owned by that identity, not by the reused
    // DOM port. Keep it for same-view child-to-parent initialization only.
    const el = options.listRef?.current?.getScrollElement();
    if (el) retainedPlacements.delete(el);
    placementIdentityRef.current = { id, logicalRef };
  }
  // A live turn's completed calls render as standalone rows until the turn
  // settles and its calls fold into one run row (toolRuns.ts). The coalesced
  // row has a new virtual key, so the list's same-row measurement correction
  // does not apply, and no viewport size changed to trip the reflow path:
  // without a restore, the reader's place in the call they were reading is
  // lost. An open intent or quiet-yield group does not change shape, but a
  // prepend that adds actions ahead of its leader changes the group row's
  // leader-based virtual key the same way, so the list's reading-point row no
  // longer matches. The capture that holds that place is still current when
  // this render starts, and a child's layout effect replaces it before this
  // hook's effects run, so the transition is detected here and carried to the
  // arming effect below.
  if (options.anchorEntries !== previousAnchorEntriesRef.current) {
    const previousEntries = previousAnchorEntriesRef.current;
    previousAnchorEntriesRef.current = options.anchorEntries;
    let held = pendingRef.current?.captured ?? latestCaptureRef.current;
    const el = options.listRef?.current?.getScrollElement();
    if (el) {
      const followingBottom = options.followingBottom?.() === true;
      if (held !== undefined) {
        // Keyboard focus moves without a scroll capture; read the active
        // transcript target before this commit replaces its row.
        held = captureTranscriptFocus(el, held, followingBottom);
        if (pendingRef.current === null) latestCaptureRef.current = held;
      } else {
        const refreshed = captureTranscriptFocus(
          el,
          { anchorOffset: 0, normalizedOffset: 0, followingBottom },
          followingBottom,
        );
        if (refreshed.focusedEntryId !== undefined) held = refreshed;
      }
    }
    const rowRegrouped = (id: string): boolean => {
      if (previousEntries === undefined) return false;
      const heldIds = new Set([id, options.settlement?.resolveAnchorId(id)]);
      const wasStandalone = previousEntries.some((entry) => heldIds.has(entry.id) && entry.members === undefined);
      const movedIntoRun = options.anchorEntries?.some((entry) => entry.members?.some((member) => heldIds.has(member)));
      const heldBefore = previousEntries.find((entry) => heldIds.has(entry.id));
      const heldAfter = options.anchorEntries?.find((entry) => heldIds.has(entry.id));
      const regroupedRow =
        heldBefore !== undefined && heldAfter !== undefined && heldBefore.rowKey !== heldAfter.rowKey;
      // A collapsed system-notice group's own anchor keeps its leader's key, and
      // a prepend that adds an earlier notice into the group makes that key a
      // member alias of the new leader's row instead of a row id of its own. The
      // held id then names no row at all, while the group still stands for it.
      const swallowedAsMember = heldBefore?.rowKey !== undefined && heldAfter === undefined && movedIntoRun === true;
      return (wasStandalone && movedIntoRun) || regroupedRow || swallowedAsMember;
    };
    if (held !== undefined) {
      const anchorRegrouped = held.anchorId !== undefined && !held.followingBottom && rowRegrouped(held.anchorId);
      const focusedRegrouped = held.focusedEntryId !== undefined && rowRegrouped(held.focusedEntryId);
      if (anchorRegrouped || focusedRegrouped) regroupCaptureRef.current = held;
    }
  }

  const restoreAfterMeasurement = useCallback(() => {
    const pending = pendingRef.current;
    if (!pending) return;
    const currentOptions = optionsRef.current;
    const el = currentOptions.listRef?.current?.getScrollElement();
    const committed = committedLayoutRef.current;
    if (
      pending.readView !== currentOptions.readView ||
      pending.positioningRevision !== currentOptions.readView?.positioningRevision ||
      !captureIsCurrent(pending.captured, currentOptions.readView)
    ) {
      pendingRef.current = null;
      latestCaptureRef.current = undefined;
      if (el && committed?.virtualizer.scrollElement === el) committed.cancelPendingScroll();
      return;
    }
    if (!currentOptions.enabled || !el || !committed?.isCurrent() || committed.virtualizer.scrollElement !== el) return;
    if (currentOptions.disclosureBaselinePending?.current === true) return;
    if (currentOptions.logicalRef !== undefined && isEntryTranscriptLocalOpening(currentOptions.logicalRef)) {
      // An opening delays the restore by design; once it settles, an empty
      // plan is the answer the reader gets, not a plan still to come.
      heldForOpeningRef.current = true;
      return;
    }

    const confirmScrollOffset = () => {
      if (Math.abs(el.scrollTop - (committed.virtualizer.scrollOffset ?? 0)) > 1.5) {
        committed.cancelPendingScroll();
      }
      return committed.isCurrent() && Math.abs(el.scrollTop - (committed.virtualizer.scrollOffset ?? 0)) <= 1.5;
    };
    const measure = currentOptions.measure ?? readScrollMetrics;
    const measureAnchors = currentOptions.measureAnchors ?? readAnchorPositions;
    const measured = measureAnchors(el);
    const candidates = currentOptions.anchorEntries?.map((entry) => ({ ...entry, offset: 0 })) ?? measured;
    if (pending.captured.followingBottom) {
      const count = currentOptions.renderedRowCount ?? 0;
      if (count > 0 && !pending.scrollRequested) {
        pending.scrollRequested = true;
        currentOptions.listRef?.current?.scrollToIndex(count - 1, { align: "end" });
      }
      if (!committed.isCurrent() || !isAtBottom(measure(el))) return;
      if (!confirmScrollOffset()) return;
      if (pending.restoreFocus && currentOptions.canRestoreFocus?.() !== false) {
        const focusResult = focusCapturedEntry(
          el,
          pending.captured,
          candidates,
          currentOptions.listRef,
          pending,
          currentOptions.settlement,
        );
        if (focusResult === "waiting") return;
        if (focusResult === "missing") currentOptions.focusFallback?.();
      }
      pendingRef.current = null;
      latestCaptureRef.current = captureElementView(
        el,
        measure,
        measureAnchors,
        currentOptions.readView?.positioningRevision,
        currentOptions.followingBottom?.(),
      );
      completeTranscriptViewRestore(currentOptions.id, currentOptions.logicalRef);
      return;
    }

    const anchor = anchorFromCapture(pending.captured, candidates, currentOptions.settlement);
    if (!pending.anchorRestored) {
      const pendingTargetStillExists =
        pending.target === undefined || candidates.some((candidate) => candidate.id === pending.target?.id);
      if (!pendingTargetStillExists) {
        pending.target = undefined;
        pending.scrollRequested = false;
      }
      // The capture can name a member call inside an expanded run: item-level
      // rows mount each call with its own anchor, while the static inventory
      // holds only the run row. Resolve the mounted member first, so the call's
      // captured offset lands on the call rather than on the whole run's top.
      // A run outside the rendered window still restores through its own row,
      // and a closed run falls back to its summary because only that anchor is
      // mounted.
      const capturedAnchorId =
        anchor === undefined ? undefined : (currentOptions.settlement?.resolveAnchorId(anchor.id) ?? anchor.id);
      const capturedOnSummary = anchor?.closedSummary === true || anchor?.members?.includes(anchor.id) === true;
      // A closed summary keeps the captured run's id: it is the group row, not
      // a mounted call, unless the capture was already taken on that summary.
      const mountedMember =
        capturedAnchorId === undefined
          ? undefined
          : measured.find(
              (position) =>
                position.id === capturedAnchorId &&
                position.height !== undefined &&
                position.height > 0 &&
                (position.closedSummary !== true || capturedOnSummary),
            );
      const restored =
        mountedMember !== undefined
          ? {
              id: mountedMember.id,
              index: mountedMember.index,
              offset: anchor?.offset ?? pending.captured.anchorOffset,
            }
          : (pending.target ?? (anchor ? restoreTopAnchor(anchor, candidates, currentOptions.settlement) : undefined));
      if (!restored) {
        // A mount can measure before its first row plan commits: the port is
        // empty, so no candidate can answer for the captured row yet. When
        // the capture names a row and this view has never committed a plan,
        // keep the restore armed instead of falling back to a proportion of
        // an empty port, which would land at the end once content arrives. A
        // positional capture or a plan without the row still falls back.
        const namesRow = anchor !== undefined || pending.captured.anchorId !== undefined;
        if (candidates.length === 0 && namesRow && !observedPlanRef.current && !heldForOpeningRef.current) return;
        const metrics = measure(el);
        const scrollable = Math.max(0, metrics.scrollHeight - metrics.clientHeight);
        const offset = Math.max(0, Math.min(1, pending.captured.normalizedOffset)) * scrollable;
        if (Math.abs(el.scrollTop - offset) > 1.5) {
          committed.scrollToOffset(offset);
          return;
        }
        if (!confirmScrollOffset()) return;
        pending.anchorRestored = true;
      } else {
        // A closed intent or quiet-yield group mounts only its summary, which
        // stands in for every member. A prepend that replaces the leader makes
        // the capture's old leader id exist only in that summary's member
        // aliases. Its own id is one of the members, so a capture taken on the
        // summary keeps its offset while the replacement is still visible. A
        // capture taken on a now-hidden member lands at the summary's edge.
        const current =
          measured.find((position) => position.id === restored.id) ??
          measured.find((position) => position.members?.includes(restored.id) === true);
        if (current) {
          if (!current.height || current.height <= 0) return;
          // A member can disappear inside a group that folded or closed around
          // it: the item rows become one run summary, and the capture resolves
          // through that summary's members. The member's deep offset cannot
          // apply to the short summary; landing it there scrolls the summary
          // out of view and leaves the restore armed against the row it just
          // scrolled past. Land the summary at the visible edge instead, and
          // keep the captured offset whenever the member itself is mounted.
          const resolvedAnchor =
            anchor === undefined ? undefined : positionForAnchor(anchor, candidates, currentOptions.settlement);
          const mountedSummary = current.closedSummary === true || current.id !== restored.id;
          const fellBackToGroup =
            mountedMember === undefined &&
            !capturedOnSummary &&
            (mountedSummary || (resolvedAnchor?.members !== undefined && restored.id === resolvedAnchor.id));
          const sameSource =
            mountedMember !== undefined ||
            (!fellBackToGroup &&
              anchor !== undefined &&
              positionForAnchor(anchor, candidates, currentOptions.settlement)?.id === restored.id);
          let desired: number;
          if (!pending.viewportReflow && !fellBackToGroup) {
            desired = current.closedSummary && restored.offset + current.height <= 0 ? 0 : restored.offset;
          } else if (sameSource) {
            desired = readingPointOffset(pending.captured, current.height, el.clientHeight, el.clientWidth);
          } else {
            desired = Math.max(restored.offset, -Math.max(0, current.height - el.clientHeight));
          }
          const offset = Math.max(
            0,
            Math.min(el.scrollTop + current.offset - desired, el.scrollHeight - el.clientHeight),
          );
          if (Math.abs(el.scrollTop - offset) > 1.5) {
            committed.scrollToOffset(offset);
            return;
          }
          if (current.offset >= el.clientHeight || current.offset + current.height <= 0) return;
          if (!confirmScrollOffset()) return;
          pending.anchorRestored = true;
        } else if (!pending.scrollRequested) {
          pending.target = restored;
          pending.scrollRequested = true;
          currentOptions.listRef?.current?.scrollToIndex(restored.index, { align: "start" });
          return;
        } else {
          return;
        }
      }
    }

    if (pending.restoreFocus && currentOptions.canRestoreFocus?.() !== false) {
      const focusResult = focusCapturedEntry(
        el,
        pending.captured,
        candidates,
        currentOptions.listRef,
        pending,
        currentOptions.settlement,
      );
      if (focusResult === "waiting") return;
      if (focusResult === "missing") currentOptions.focusFallback?.();
    }
    pendingRef.current = null;
    latestCaptureRef.current = captureElementView(
      el,
      measure,
      measureAnchors,
      currentOptions.readView?.positioningRevision,
      currentOptions.followingBottom?.(),
    );
    completeTranscriptViewRestore(currentOptions.id, currentOptions.logicalRef);
  }, []);

  const capture = useCallback((): CapturedTranscriptView => {
    const currentOptions = optionsRef.current;
    const el = currentOptions.listRef?.current?.getScrollElement();
    if (pendingRef.current)
      return el ? captureTranscriptFocus(el, pendingRef.current.captured) : pendingRef.current.captured;
    const before = latestCaptureRef.current;
    const committed = committedLayoutRef.current;
    const valid = !!el && !!committed?.isCurrent() && committed.virtualizer.scrollElement === el;
    if (before && (!valid || viewportChanged(before, el))) return el ? captureTranscriptFocus(el, before) : before;
    if (!el || !valid) return { anchorOffset: 0, normalizedOffset: 0, followingBottom: false };
    const next = captureElementView(
      el,
      currentOptions.measure,
      currentOptions.measureAnchors,
      currentOptions.readView?.positioningRevision,
      currentOptions.followingBottom?.(),
    );
    latestCaptureRef.current = next;
    return next;
  }, []);

  const restoreAfterLayout = useCallback(
    (committed: CommittedVirtualListLayout) => {
      const currentOptions = optionsRef.current;
      const el = currentOptions.listRef?.current?.getScrollElement();
      if (
        !currentOptions.enabled ||
        currentOptions.readView?.alive === false ||
        !el ||
        !committed.isCurrent() ||
        committed.virtualizer.scrollElement !== el
      )
        return;
      committedLayoutRef.current = committed;
      const before = pendingRef.current?.captured ?? latestCaptureRef.current;
      if (before && viewportChanged(before, el)) {
        if (pendingRef.current) {
          pendingRef.current.viewportReflow = true;
        } else if (
          before.readingPoint?.viewportWidth === el.clientWidth &&
          !(before.followingBottom && currentOptions.followingBottom?.() !== false)
        ) {
          // A height-only resize at the same width does not reflow text; adopt
          // the browser's or host's (for example, StackHost top-bar
          // compensation) live offset directly rather than snapping back to the
          // pre-resize top edge.
          latestCaptureRef.current = undefined;
        } else {
          pendingRef.current = {
            captured: before,
            readView: currentOptions.readView,
            positioningRevision: currentOptions.readView?.positioningRevision,
            restoreFocus: false,
            scrollRequested: false,
            anchorRestored: false,
            focusScrollRequested: false,
            viewportReflow: true,
          };
        }
      }
      restoreAfterMeasurement();
      if (!pendingRef.current) capture();
    },
    [capture, restoreAfterMeasurement],
  );

  const restore = useCallback((captured: CapturedTranscriptView): void => {
    const readView = optionsRef.current.readView;
    if (!captureIsCurrent(captured, readView)) return;
    heldForOpeningRef.current = false;
    pendingRef.current = {
      captured,
      readView,
      positioningRevision: readView?.positioningRevision,
      restoreFocus: true,
      scrollRequested: false,
      anchorRestored: false,
      focusScrollRequested: false,
      viewportReflow: false,
    };
    const currentOptions = optionsRef.current;
    const el = currentOptions.listRef?.current?.getScrollElement();
    if (el) retainedPlacements.set(el, { logicalRef: currentOptions.logicalRef, captured });
  }, []);

  // A restored tool body can hydrate after the virtualizer's first commit.
  // Hold the same point in that entry as its measured height settles. Stop
  // immediately on navigation or reader input, including scrollbar drags.
  useLayoutEffect(() => {
    const saved = options.initialViewCapture;
    const el = options.listRef?.current?.getScrollElement();
    if (!enabled || !el || !saved?.anchorId || saved.followingBottom || !saved.readingPoint) return;
    let frame = 0;
    const revision = readView?.positioningRevision;
    const events = ["wheel", "touchstart", "pointerdown", "keydown"];
    const align = () => {
      if (!captureIsCurrent(saved, readView) || revision !== readView?.positioningRevision) return;
      const opts = optionsRef.current;
      if (opts.id !== id) return;
      // The opening owns placement until it publishes a settled row plan.
      if (opts.logicalRef !== undefined && isEntryTranscriptLocalOpening(opts.logicalRef)) return;
      const position = (opts.measureAnchors ?? readAnchorPositions)(el).find((x) => x.id === saved.anchorId);
      const layout = committedLayoutRef.current;
      if (!position?.height || !layout?.isCurrent() || layout.virtualizer.scrollElement !== el) return;
      const target = readingPointOffset(saved, position.height, el.clientHeight, el.clientWidth);
      const delta = position.offset - target;
      if (Math.abs(delta) > 1.5) layout.scrollToOffset(Math.max(0, el.scrollTop + delta));
    };
    const schedule = () => {
      cancelAnimationFrame(frame);
      frame = requestAnimationFrame(align);
    };
    const observer = new ResizeObserver(schedule);
    observer.observe(el.firstElementChild ?? el);
    const stop = () => {
      observer.disconnect();
      cancelAnimationFrame(frame);
      clearTimeout(expiry);
      for (const event of events) el.ownerDocument.removeEventListener(event, stop, true);
    };
    const expiry = setTimeout(stop, 3000);
    for (const event of events) el.ownerDocument.addEventListener(event, stop, true);
    schedule();
    return stop;
  }, [enabled, id, readView, options.initialViewCapture, options.listRef]);

  const announce = useCallback((summary: string) => {
    optionsRef.current.announce?.(summary);
  }, []);

  useLayoutEffect(() => {
    if (!enabled) return;
    const unregister = registerTranscriptView({
      id,
      logicalRef,
      layout,
      capture,
      restore: (captured) => {
        if (optionsRef.current.id === id && optionsRef.current.readView === readView) restore(captured);
      },
      announce,
    });
    return unregister;
  }, [announce, capture, enabled, id, logicalRef, layout, readView, restore]);

  // biome-ignore lint/correctness/useExhaustiveDependencies: id replaces the exact live port subscription
  useLayoutEffect(() => {
    if (!enabled || !readView) return;
    const el = optionsRef.current.listRef?.current?.getScrollElement();
    if (!el) return;
    let revision = readView.positioningRevision;
    return readView.subscribe((beforeOffset) => {
      const currentOptions = optionsRef.current;
      if (currentOptions.readView !== readView || currentOptions.listRef?.current?.getScrollElement() !== el) return;
      const committed = committedLayoutRef.current;
      if (!readView.alive || revision !== readView.positioningRevision) {
        revision = readView.positioningRevision;
        pendingRef.current = null;
        latestCaptureRef.current = undefined;
        if (committed?.virtualizer.scrollElement === el) committed.cancelPendingScroll();
      } else if (
        beforeOffset !== undefined &&
        Number.isFinite(beforeOffset) &&
        committed?.virtualizer.scrollElement === el
      ) {
        committed.syncReaderMovement(beforeOffset);
        // The reader can choose visible content before its new size is committed.
        latestCaptureRef.current = captureElementView(
          el,
          currentOptions.measure,
          currentOptions.measureAnchors,
          readView.positioningRevision,
          currentOptions.followingBottom?.(),
        );
      }
    });
  }, [capture, enabled, id, readView]);

  // biome-ignore lint/correctness/useExhaustiveDependencies: id is trigger-only, a reader identity change replaces its port listener
  useLayoutEffect(() => {
    if (!enabled) return;
    const el = optionsRef.current.listRef?.current?.getScrollElement();
    if (!el) return;
    const observeStablePosition = () => {
      const committed = committedLayoutRef.current;
      if (!committed?.isCurrent() || committed.virtualizer.scrollElement !== el) return;
      if (pendingRef.current) restoreAfterMeasurement();
      if (pendingRef.current) return;
      if (viewportChanged(latestCaptureRef.current, el)) return;
      capture();
    };
    el.addEventListener("scroll", observeStablePosition);
    return () => el.removeEventListener("scroll", observeStablePosition);
  }, [capture, enabled, id, restoreAfterMeasurement]);

  // Retry settlement through React's accepted projection, not synchronously
  // against the previous DOM in the store publication callback. Only pending
  // placement reads the current opening authority, keeping snapshot rendering
  // independent of store reads. Child layouts before this subscription and
  // settlement before subscription are covered by the current-state check in
  // restoreAfterMeasurement and the unconditional commit retry below.
  useLayoutEffect(() => {
    if (!enabled || logicalRef === undefined) return;
    return threadsStore.subscribe((state, previous) => {
      if (state.localOpenings.has(logicalRef) !== previous.localOpenings.has(logicalRef)) retryOpeningPlacement();
    });
  }, [enabled, logicalRef]);

  // A coalesced run or a regrouped intent/quiet-yield row that swallowed the
  // held reading point arms the ordinary captured-view restore: once the row
  // mounts, the surviving mounted member lands at its prior viewport offset,
  // and a closed run falls back to its summary. A reader following the live
  // end stays pinned to the end instead.
  useLayoutEffect(() => {
    const captured = regroupCaptureRef.current;
    if (captured === undefined) return;
    regroupCaptureRef.current = undefined;
    const currentOptions = optionsRef.current;
    if (!currentOptions.enabled || currentOptions.readView?.alive === false) return;
    if (currentOptions.followingBottom?.() === true && captured.focusedEntryId === undefined) return;
    if (!captureIsCurrent(captured, currentOptions.readView)) return;
    heldForOpeningRef.current = false;
    pendingRef.current = {
      captured,
      readView: currentOptions.readView,
      positioningRevision: currentOptions.readView?.positioningRevision,
      restoreFocus: captured.focusedEntryId !== undefined,
      scrollRequested: false,
      anchorRestored: false,
      focusScrollRequested: false,
      viewportReflow: false,
    };
    restoreAfterMeasurement();
  });

  // A virtualizer notification can precede its sizer's DOM commit. Retry
  // after each commit as well as from the actual measurement callback.
  useLayoutEffect(() => {
    restoreAfterMeasurement();
  });

  return {
    restoreAfterMeasurement,
    restoreAfterLayout,
    isPlacementPending: () => pendingRef.current !== null,
    hasRetainedPlacement: () => {
      const captured = pendingRef.current?.captured ?? retainedTranscriptCapture(id, logicalRef);
      return captured !== undefined && !captured.followingBottom;
    },
  };
}
