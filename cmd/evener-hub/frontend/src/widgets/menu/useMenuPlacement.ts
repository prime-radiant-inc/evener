import { type RefObject, useCallback, useEffect, useLayoutEffect, useRef, useState } from "react";
import { ownerWindowOf } from "../internal/documentRealm";
import { positionFromVisibleViewport, rectInVisibleViewport, visibleViewportBounds } from "../internal/visibleViewport";
// Flip-then-clamp overlay placement, shared verbatim with the Popover
// primitive (§3.4). computeMenuPosition/resolveAxis/EDGE_MARGIN/TRIGGER_GAP
// were extracted from here into widgets/popover/computePosition.ts so Menu
// and Popover position identically; the aliases keep every call site below
// byte-identical to the pre-extraction Menu.
import {
  computePopoverPosition as computeMenuPosition,
  EDGE_MARGIN,
  type PopoverPosition as MenuPosition,
  TRIGGER_GAP,
  transformOriginFor,
} from "../popover/computePosition";
import {
  type AnchoredTrigger,
  CAP_ROUNDING,
  NARROW_POPUP_WIDTH,
  triggerMeasurablyHidden,
  visibleViewportSignature,
} from "./menuGeometry";
import { type RowObservation, reconcileFocusedRowReveal } from "./popupReveal";
import { refreshScrollerBaselines, type ScrollerRecord } from "./scrollerTracking";

export interface UseMenuPlacementOptions {
  isOpen: boolean;
  ownerDocument: Document;
  triggerRef: RefObject<HTMLButtonElement | null>;
  popupRef: RefObject<HTMLUListElement | null>;
  itemRefs: RefObject<(HTMLLIElement | null)[]>;
  popupNarrowClass: string;
}

export function useMenuPlacement({
  isOpen,
  ownerDocument,
  triggerRef,
  popupRef,
  itemRefs,
  popupNarrowClass,
}: UseMenuPlacementOptions) {
  const [position, setPosition] = useState<MenuPosition | null>(null);
  const [origin, setOrigin] = useState<string | undefined>(undefined);

  // The pending "after layout" placement frame, declared here because DISMISSAL
  // has to cancel it. A frame queued by a resize can outlive the scroll that
  // dismisses the menu: the popup stays mounted through its exit (`usePresence`),
  // so a frame that runs in between re-places a popup that is already fading
  // out, moving it to wherever the trigger has scrolled to. Cancelling in an
  // effect is too late - effects run after the paint that frame may precede.
  const frameRef = useRef<number | null>(null);

  // Where the focused row sat the last time this widget looked, and in what
  // scrollport. The reveal runs on the answer to one question, so this is the
  // one fact it is answered from: layout moved the row (or the scrollport under
  // it) AND the row is now outside the visible area. Anything else - a list
  // change, a vanished id, a resized popup - is only a REASON to re-ask.
  const rowObservationRef = useRef<RowObservation | null>(null);
  // Whether the row focus landed on still has to be brought into the popup's
  // view. Armed whenever focus settles on a row by the widget's own doing -
  // the open, and a replacement after a list change - and spent by the next
  // placement pass, which is the first moment the popup's box is known.
  const initialRevealPendingRef = useRef(false);

  // Whether the trigger was inside what the reader can see when the popup was
  // last placed. This is the fact that separates "layout just hid the trigger"
  // from "the viewport moved and we placed the popup around a trigger it had
  // already taken": only the first is a dismissal. A container's box shrinking
  // and a pinch zoom are the same shape of event, and the difference is exactly
  // this - whether there was ever a placement in which the trigger could be
  // seen.
  const triggerVisibleAtLastPlacementRef = useRef(true);
  // The visible region as it stood at the last placement pass, and as it stood
  // at the last observation. A pinch zoom changes the visual viewport without
  // touching `innerHeight`, so the window's height alone would read a zoom as a
  // layout change whenever the observer's delivery beats the placement frame -
  // and dismiss the menu for the gesture that was supposed to keep it.
  const visibleViewportAtPlacementRef = useRef<string | null>(null);
  // The window's own height at that same pass. The signature above covers it
  // wherever there is no visual viewport; where there is one, the signature
  // describes only the visible region, and a layout-viewport resize can leave
  // it unchanged. Read only to classify a placement, never spent.
  const innerHeightAtPlacementRef = useRef<number | null>(null);

  // Where the trigger's rect was at the last placement pass. A scroll of a
  // scroller that holds the trigger means "the trigger moved out from under the
  // fixed popup", and that is true exactly when the trigger's rect is no longer
  // where this recorded it.
  const anchoredTriggerRef = useRef<AnchoredTrigger | null>(null);
  // What each scroller that holds the trigger looked like at the last look: its
  // offset, and where the trigger sat inside its content. Two numbers, because
  // the offset alone cannot say who moved it. A clamp is the offset pulled back
  // to a maximum that shrank under it - the case a window height cannot see at
  // all, since the rail's list grows when its Needs You chip disappears with
  // `innerHeight` untouched. An anchoring adjustment is the offset growing by
  // exactly the amount the trigger moved deeper into the content, which is a
  // live list growing above the reader. A reader's own scroll moves the offset
  // and leaves the trigger where it was in the content.
  const scrollerRecordsRef = useRef(new WeakMap<Element, ScrollerRecord>());

  // Opens with a naive, unflipped position (left-aligned to the trigger,
  // below it - the same fixed geometry the pre-portal popup always used)
  // computed synchronously from the trigger's OWN rect, which is all that's
  // available yet - the popup itself hasn't rendered a single frame, so its
  // real size can't be measured until it has. The measuring layout effect
  // below corrects this to the actual flipped/clamped position on the very
  // next tick, before the browser paints (see that effect's own comment);
  // this is deliberately never null and the popup is deliberately never
  // hidden in between - see that same comment for why.
  const openPlacement = useCallback((triggerRect: DOMRect | undefined) => {
    // Each open starts with no placement behind it. The visibility baselines
    // below describe the viewport a popup was last laid out in, and one left
    // over from a previous open would classify this open's first clipping as a
    // repeat of that older placement's. Cleared here so the first pass of
    // every open is the window that has nothing to preserve.
    visibleViewportAtPlacementRef.current = null;
    innerHeightAtPlacementRef.current = null;
    triggerVisibleAtLastPlacementRef.current = true;
    setPosition(triggerRect ? { top: triggerRect.bottom + TRIGGER_GAP, left: triggerRect.left } : { top: 0, left: 0 });
  }, []);

  const cancelPlacement = useCallback(() => {
    if (frameRef.current !== null) {
      ownerWindowOf(ownerDocument).cancelAnimationFrame(frameRef.current);
      frameRef.current = null;
    }
  }, [ownerDocument]);

  // Has the region placement answers to moved since the last placement pass?
  // A pinch zoom and iOS's keyboard inset both move the VISUAL viewport and
  // leave `innerHeight` alone, so the layout height cannot answer this on its
  // own - and neither can the trigger's current rect, which is the same
  // clipped position whether the viewport moved under it or layout pushed it
  // out. Read, never consumed: it is the placement pass that moves the
  // baseline, so a notification that only re-places leaves this reading intact
  // for whichever one judges the same move next.
  //
  // Shared by every path that has to decide WHO moved the trigger - the scroll
  // handler, and both observers inside the viewport effect - because the answer
  // is one fact and two definitions of it drift apart.
  const viewportMovedSincePlacement = useCallback(
    () => visibleViewportAtPlacementRef.current !== visibleViewportSignature(ownerWindowOf(ownerDocument)),
    [ownerDocument],
  );

  /** Reveal the focused row if it is outside the popup's visible area, and do
   * nothing in every other case.
   *
   * This is the ONLY place that decides to reveal, and it decides on one
   * question: is the focused row clipped? Every other fact the widget can
   * observe - a changed id list, a vanished focused id, a resized popup, a text
   * node that arrived - is a reason to RE-ASK, never a reason to reveal on its
   * own. Asking from four doors and answering in one place is what keeps a
   * newly-noticed trigger from becoming a new mechanism. */
  const revealFocusedRowIfClipped = useCallback(
    (popup: HTMLElement, reason: "layout" | "focus" = "layout") => {
      const row = itemRefs.current.find((node) => node !== null && node === ownerDocument.activeElement) ?? null;
      if (row === null) {
        // Focus is not on a row (an initial open, or the reader moved it), so no
        // row's geometry is this widget's to keep in view.
        rowObservationRef.current = null;
        return;
      }
      rowObservationRef.current = reconcileFocusedRowReveal(popup, row, rowObservationRef.current, reason);
    },
    [ownerDocument, itemRefs],
  );

  // Measures the trigger and the popup's own natural (unclamped) size and
  // moves the popup to the flipped/clamped position - see computeMenuPosition
  // above. Runs in the commit that mounts the popup, and again on every
  // viewport resize while it is open (the resize handler in useMenuViewport),
  // so the popup follows its trigger rather than closing when the viewport
  // changes under it.
  const placeMenu = useCallback(() => {
    const triggerEl = triggerRef.current;
    const popupEl = popupRef.current;
    if (!triggerEl || !popupEl) return;
    // The trigger's own viewport: a menu in a Dockview popout must flip and
    // clamp against that window's edges, not the opener's.
    const ownerWindow = ownerWindowOf(ownerDocument);
    const triggerRect = triggerEl.getBoundingClientRect();
    // The popup's own size is its untransformed layout box (offset*), not its
    // rect: this runs in the commit that mounts it, while the entrance still
    // holds it at its scaled-down `from` keyframe, and a rect would place a
    // popup that is about to be larger than the box it was measured as.
    //
    // The visible region is the VISUAL viewport, not the layout viewport: a
    // pinch zoom (or any visual-viewport shrink) leaves innerHeight describing
    // an area the reader cannot see, so flipping and clamping against it puts
    // actions offscreen. Rect and offsets are both in layout-viewport CSS
    // pixels, so translating the trigger into the visual viewport's own
    // coordinates, placing there, and translating back keeps the shared
    // flip-then-clamp math unchanged. Without a visual viewport the two are
    // the same region and the translation is zero.
    const visible = visibleViewportBounds(ownerWindow);
    anchoredTriggerRef.current = {
      left: triggerRect.left,
      top: triggerRect.top,
      documentTop: triggerRect.top + ownerWindow.scrollY,
      viewportTop: visible.top,
      viewportHeight: visible.height,
    };
    const localTriggerRect = rectInVisibleViewport(triggerRect, visible);
    // The stylesheet caps the popup at 100dvh minus both margins, which is the
    // LAYOUT viewport. After a pinch zoom the visible area can be half of that,
    // so the popup keeps a height it cannot show: it is placed at the visible
    // top edge and still runs past the visible bottom, and its own scrollport
    // ends out there too, so the lower actions cannot be scrolled to at all.
    // Capping to the visible height fixes the box AND the scrollport, and it is
    // written before the measurement below so offsetHeight reports the capped
    // box in a browser. Not a dismissal: a shorter popup scrolls, and the menu
    // stays open.
    //
    // The width needs the same treatment, and additionally has to let the
    // popup's own 180px min-width yield: zoomed in far enough, the visible
    // width is narrower than that floor, and an uncapped popup would be pinned
    // to the visible left edge with its labels running off the right - at every
    // pan position, since the pin follows the edge. A narrower popup WRAPS, so
    // the text stays readable instead of being clipped. max-width cannot beat
    // min-width in CSS, so both are written.
    const maxBlockSize = `${Math.max(0, visible.height - 2 * EDGE_MARGIN)}px`;
    if (popupEl.style.maxBlockSize !== maxBlockSize) popupEl.style.maxBlockSize = maxBlockSize;
    const availableWidth = visible.width - 2 * EDGE_MARGIN;
    const maxInlineSize = `${Math.max(0, availableWidth)}px`;
    if (popupEl.style.maxInlineSize !== maxInlineSize) popupEl.style.maxInlineSize = maxInlineSize;
    // The inline insets yield when the visible width is too narrow to hold them
    // and a glyph - 52px of viewport caps the popup at 36, which its own 4 and
    // the row's 12 would leave 4px of. They are functions of the visible width
    // ONLY, never of the popup's measured width: a class that changed the
    // padding would drop the measurement 24px in the same pass the measurement
    // decided the class, and the popup would alternate between the two sizes
    // every frame it stayed open.
    const narrowInsets = availableWidth < NARROW_POPUP_WIDTH;
    const minInlineSize = narrowInsets ? "0" : "";
    if (popupEl.style.minWidth !== minInlineSize) popupEl.style.minWidth = minInlineSize;
    const inlinePad = narrowInsets ? "0px" : "";
    const rowInlinePad = narrowInsets ? "var(--space-1)" : "";
    if (popupEl.style.getPropertyValue("--menu-inline-pad") !== inlinePad) {
      popupEl.style.setProperty("--menu-inline-pad", inlinePad);
    }
    if (popupEl.style.getPropertyValue("--menu-row-inline-pad") !== rowInlinePad) {
      popupEl.style.setProperty("--menu-row-inline-pad", rowInlinePad);
    }
    // The stylesheet sizes the popup to `max-content`, so the width measured
    // here is the popup's own request capped by the visible width: below the
    // cap it is what the labels want, at the cap it is as much as the reader
    // can see. Only that second case wraps - the cap is then what forced the
    // break, and without the break a long label (the session activity count at
    // the largest text setting is one) runs past the scrollport and reading it
    // needs a horizontal scroll. Wrapping is keyed on the measurement rather
    // than on the cap being smaller than the stylesheet's floor: a cap at or
    // above 180 still narrows the popup. Comparing the cap against the layout
    // viewport instead would wrap every menu, since the cap always reserves
    // both edge margins.
    //
    // A zoom can leave the cap fractional (180.25) while offsetWidth reports
    // the rounded integer (180), so the comparison allows that rounding: a
    // popup within a pixel of the cap is at it, which is the case that still
    // needs the break.
    const capped = popupEl.offsetWidth >= availableWidth - CAP_ROUNDING;
    popupEl.classList.toggle(popupNarrowClass, capped);
    const placed = computeMenuPosition(
      localTriggerRect,
      { width: popupEl.offsetWidth, height: popupEl.offsetHeight },
      { width: visible.width, height: visible.height },
    );
    // A shorter scrollport - or a narrower popup, whose labels wrap onto more
    // lines and so make every row taller - can leave the row the reader is on
    // below it. Enter would then activate a row whose label and focus ring are
    // out of sight. Width counts as well as height because an already-capped
    // popup that narrows further wraps another line with its box height
    // unchanged, and because the cap applying at all is one way to narrow.
    // Revealing on every pass is what must not happen: it would undo the
    // reader's own scroll to the lower actions the moment a pan or a row
    // appearing above re-places the popup.
    //
    // The reveal moves the POPUP's own scrollTop and nothing else.
    // scrollIntoView would answer the same question through geometry, but on a
    // pinch-zoomed page the row's position is measured against the VISUAL
    // viewport, so it can pan the page itself - before this pass has written
    // the popup's new coordinates, it pans toward where the popup used to be.
    // Arithmetic in the popup's own scroll space has no such reach.
    revealFocusedRowIfClipped(popupEl);
    // The one reveal that is not about layout moving a row: the row focus
    // landed on when the menu opened. FocusScope focuses it with
    // `preventScroll` so the page never moves, which also means the browser
    // will not scroll the popup for it - and in a capped or zoomed popup that
    // row can already be below the scrollport before anything has changed.
    // Enter would then invoke an action the reader has never seen. This runs
    // once, on the first pass after the open, and only ever moves the popup's
    // own scroll.
    // Only write when it actually moved: the observers can report a mutation
    // that changes nothing about placement (a text node elsewhere in the same
    // scroller), and a state write per notification would re-render the open
    // popup on every one of them.
    const next = positionFromVisibleViewport(placed, visible);
    setPosition((current) =>
      current !== null && current.left === next.left && current.top === next.top ? current : next,
    );
    // This pass has just laid the popup out around wherever the trigger is NOW,
    // so that is the position any later scroll is judged against - see
    // refreshScrollerBaselines.
    refreshScrollerBaselines(triggerEl, ownerWindow, scrollerRecordsRef.current);
    // What the observer's dismissal question is answered against: a trigger
    // that was already out of sight here was put there by the viewport, and a
    // later observation of the same clipping is not layout's doing.
    //
    // Except when this pass is the one that SAW the clipping for the first
    // time. A layout change that hides the trigger - the Needs You chip taking
    // height out of the rail - can land between the event that queues this
    // frame and the frame itself, and the observation that names the change
    // arrives after it. Recording the newly clipped trigger as "already hidden"
    // here would make that observation read as a repeat of a viewport move, and
    // its dismissal would be skipped: the popup stays open and focused after
    // its trigger has gone. So the last VISIBLE baseline stands until something
    // classifies the change - a viewport that moved, an initial open (no
    // baseline yet), or the observer's own dismissal.
    const currentlyVisible = !triggerMeasurablyHidden(triggerEl, ownerWindow);
    const nextViewportSignature = visibleViewportSignature(ownerWindow);
    const viewportMoved =
      visibleViewportAtPlacementRef.current !== null && visibleViewportAtPlacementRef.current !== nextViewportSignature;
    const heightChanged = innerHeightAtPlacementRef.current !== ownerWindow.innerHeight;
    if (currentlyVisible) {
      triggerVisibleAtLastPlacementRef.current = true;
    } else if (visibleViewportAtPlacementRef.current === null || viewportMoved || heightChanged) {
      // The trigger this pass measured was already out of sight because the
      // viewport took it (or this is the first placement, which has nothing to
      // preserve). Its later observations are the viewport's, not layout's.
      triggerVisibleAtLastPlacementRef.current = false;
    }
    visibleViewportAtPlacementRef.current = nextViewportSignature;
    innerHeightAtPlacementRef.current = ownerWindow.innerHeight;
    // The origin is read against the trigger's rect, so it takes the same
    // translated position: `placed` is in the visual viewport's coordinates,
    // and comparing it with a layout-coordinate trigger picks the wrong edge
    // once the visual viewport is panned far enough to cross the trigger.
    setOrigin(transformOriginFor(triggerRect, next));
  }, [ownerDocument, popupNarrowClass, popupRef, revealFocusedRowIfClipped, triggerRef]);

  // Re-measure ONCE on the next frame. A resize event is not the moment the
  // trigger has finished moving: the docked pane reflows after it, and the
  // footer can be somewhere else by the next frame with no further event to
  // say so. The next frame is the widget's own "after layout" point - a
  // getBoundingClientRect there forces the settled layout rather than reading
  // the rect the resize happened to catch - and it is the point a widget can
  // reach: none of them knows Dockview, so none subscribes to its layout
  // event. Coalesced through one pending frame, so a burst of notifications -
  // a resize, a visual-viewport change and an observation together -
  // re-measures once.
  const placeAfterLayout = useCallback(() => {
    if (frameRef.current !== null) return;
    const ownerWindow = ownerWindowOf(ownerDocument);
    frameRef.current = ownerWindow.requestAnimationFrame(() => {
      frameRef.current = null;
      placeMenu();
    });
  }, [ownerDocument, placeMenu]);

  // A menu that leaves mid-frame must not place itself afterwards, and this
  // document may no longer be the one it is leaving in. Closing cancels the
  // frame HERE rather than in the cleanup below, because the cleanup for a
  // document change is not a close: without this the frame a resize queued
  // would run while the popup plays its exit (it stays mounted through that -
  // usePresence) and re-place it away from where the reader last saw it.
  useEffect(() => {
    if (isOpen || frameRef.current === null) return;
    cancelPlacement();
  }, [isOpen, cancelPlacement]);

  // Unmount, and a move to another document, have no close to cancel the frame.
  useEffect(() => {
    return () => {
      cancelPlacement();
    };
  }, [cancelPlacement]);

  // The measuring pass above is a layout effect, so it - and the re-render
  // its setPosition call causes - both complete before the browser's next
  // paint, in the same commit as the mount itself: nothing ever visibly
  // jumps, even though the popup is visible (never visibility: hidden) for
  // the brief moment between the naive position openMenu set and this one.
  // Hiding it for that moment was tried and reverted - see this task's
  // report: it made the popup unreachable to FocusScope's own tabbable() scan
  // (an ancestor walk that treats a hidden ancestor as making every
  // descendant untabbable, correctly, since that's the general case a widget
  // nested inside e.g. a collapsed accordion needs) for however long the
  // popup stayed hidden, which could lose the race against FocusScope's own
  // mount effect - moving focus nowhere instead of the first item.
  useLayoutEffect(() => {
    if (!isOpen) return;
    // The open is the one moment focus is placed on a row the reader has not
    // seen yet. Whatever the popup's box turns out to be, that row has to be
    // inside it before the menu is anyone's to press Enter on.
    initialRevealPendingRef.current = true;
    placeMenu();
  }, [isOpen, placeMenu]);

  return {
    position,
    origin,
    rowObservationRef,
    initialRevealPendingRef,
    anchoredTriggerRef,
    triggerVisibleAtLastPlacementRef,
    scrollerRecordsRef,
    viewportMovedSincePlacement,
    revealFocusedRowIfClipped,
    placeMenu,
    placeAfterLayout,
    openPlacement,
    cancelPlacement,
  };
}
