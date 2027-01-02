import { type RefObject, useEffect, useRef } from "react";
import { ownerWindowOf } from "../internal/documentRealm";
import { watchViewport } from "../internal/viewportWatch";
import {
  type AnchoredTrigger,
  CLAMP_ROUNDING,
  isScrollContainer,
  scrollContainerOf,
  topLevelWrapperOf,
  triggerMeasurablyHidden,
  triggerVisibleOnScreen,
} from "./menuGeometry";
import { classifyScrollerScroll, recordFor, type ScrollerRecord } from "./scrollerTracking";

export interface MenuViewportRefs {
  rootRef: RefObject<HTMLDivElement | null>;
  triggerRef: RefObject<HTMLButtonElement | null>;
  popupRef: RefObject<HTMLUListElement | null>;
  anchoredTriggerRef: RefObject<AnchoredTrigger | null>;
  triggerVisibleAtLastPlacementRef: RefObject<boolean>;
  scrollerRecordsRef: RefObject<WeakMap<Element, ScrollerRecord>>;
}

export interface MenuViewportActions {
  placeMenu: () => void;
  placeAfterLayout: () => void;
  viewportMovedSincePlacement: () => boolean;
  revealFocusedRowIfClipped: (popup: HTMLElement, reason?: "layout" | "focus") => void;
  closeMenu: (restoreWithoutScroll?: boolean) => void;
  closeMenuRestoringFocusWithoutScroll: () => void;
}

export interface UseMenuViewportOptions {
  isOpen: boolean;
  ownerDocument: Document;
  refs: MenuViewportRefs;
  actions: MenuViewportActions;
}

export function useMenuViewport({ isOpen, ownerDocument, refs, actions }: UseMenuViewportOptions) {
  const { rootRef, triggerRef, popupRef, anchoredTriggerRef, triggerVisibleAtLastPlacementRef, scrollerRecordsRef } =
    refs;
  const {
    placeMenu,
    placeAfterLayout,
    viewportMovedSincePlacement,
    revealFocusedRowIfClipped,
    closeMenu,
    closeMenuRestoringFocusWithoutScroll,
  } = actions;
  // The growth is recorded separately from the rect because a clamp has a CAUSE
  // and only one: a taller viewport leaves less content below the current
  // offset. It cannot be read off the rect's own record, because the pass the
  // resize itself runs would have overwritten it before the clamp arrived. It
  // is consumed by the next scroll, so it can only ever excuse the one
  // correction that resize caused.
  const grewBeforeScrollRef = useRef(false);
  const lastViewportHeightRef = useRef(0);
  const observedViewportHeightRef = useRef(0);

  // A scroll that can move the trigger out from under the fixed popup
  // closes the menu; a scroll anywhere else leaves it open (see Menu's own doc
  // comment for the rule and its reasoning). The listener is capture-phase
  // because "scroll" doesn't bubble - capture still reaches every ancestor on
  // the way down to whatever actually scrolled, so one window listener sees
  // every scroller.
  //
  // The event is not the decision, though. A scroller that holds the trigger
  // emits `scroll` for two different reasons, and only one of them moves the
  // trigger:
  //
  // - the reader scrolled it, which slides the trigger out from under a popup
  //   that is fixed in the viewport's coordinates, and
  // - the browser CLAMPED it, because a viewport that grew left less content
  //   below the current offset than the offset assumed. The rail near its end
  //   is the everyday case: make the window taller and its maximum scroll
  //   offset drops, so the browser pulls scrollTop back with no user behind it
  //   and emits `scroll` for the correction.
  //
  // Reading which happened is one geometry question, and the same one the
  // reveal path asks: did the thing I anchored to move? A clamp leaves the
  // trigger's rect exactly where the last placement pass recorded it. Anything
  // that does move it is a scroll that really did take the trigger away, so
  // the dismissal stands.
  useEffect(() => {
    if (!isOpen) return;
    // The widget's own window: a popout's scrolls and resizes never reach the
    // opener's window.
    const ownerWindow = ownerWindowOf(ownerDocument);
    // The height the next resize is compared against, and no growth to excuse
    // yet. Seeded here rather than at module scope so a popout's own window is
    // the one measured.
    lastViewportHeightRef.current = ownerWindow.innerHeight;
    grewBeforeScrollRef.current = false;
    // The offset each scroller held when this menu opened. Without this, the
    // first scroll of the trigger's own container could only be judged by the
    // rect, and a clamp that arrives as the very first event would be read as
    // the reader leaving.
    const seeded = scrollerRecordsRef.current;
    const triggerEl = triggerRef.current;
    for (let node: HTMLElement | null = triggerEl; node !== null; node = node.parentElement) {
      if (!isScrollContainer(node, ownerWindow)) continue;
      if (triggerEl !== null) seeded.set(node, recordFor(triggerEl, node, ownerWindow));
    }
    function onScrollCapture(event: Event) {
      const target = event.target;
      if (target === null) return;
      // nodeType, not instanceof: an element in another realm keeps that
      // realm's prototype, so the opener's Element/Document reject it.
      const nodeType = (target as Node).nodeType;
      // The whole document/window scrolling moves every trigger; a
      // container scrolling moves the trigger only when the trigger lives
      // inside it. Anything else (e.g. the session transcript beside this
      // menu's chrome) can't move the popup's anchor, so the menu stays.
      if (
        nodeType === 9 ||
        target === ownerWindow ||
        (nodeType === 1 && rootRef.current !== null && (target as Element).contains(rootRef.current))
      ) {
        // A scroll this scroller emitted with nobody behind it - the browser
        // correcting an offset a bigger scrollport made invalid, or holding the
        // reader's view still while a live list grows above the trigger - is
        // read from the geometry, never from the event. See
        // classifyScrollerScroll for the three causes and how they separate.
        //
        // Either correction re-anchors even when the trigger's rect changed:
        // the content the trigger sits in moved, so the trigger really does
        // move, and the popup has to follow it. What neither may do is move the
        // trigger OFF SCREEN - a correction never carries it out of the
        // viewport, so one that did is a reader's scroll however the numbers
        // read.
        const anchored = anchoredTriggerRef.current;
        const rect = triggerRef.current?.getBoundingClientRect();
        const grew = grewBeforeScrollRef.current;
        grewBeforeScrollRef.current = false;
        const stayed =
          anchored !== null && rect !== undefined && rect.left === anchored.left && rect.top === anchored.top;
        const cause =
          nodeType === 1 && target !== ownerWindow
            ? classifyScrollerScroll(target as Element, triggerRef.current, scrollerRecordsRef.current)
            : "scrolled";
        // Inside the WINDOW is not the same as inside what the reader can see:
        // a rail scrolled far enough hides its own rows behind its header, and
        // a trigger there is still within the window's bounds. Every scroll
        // container above the trigger clips it, so the answer has to come from
        // the narrowest of them as well.
        const stillOnScreen =
          rect !== undefined && triggerRef.current !== null && triggerVisibleOnScreen(triggerRef.current, ownerWindow);
        // WebKit restores the pan that revealed the editor as the keyboard
        // closes. The trigger stays at its document position and moves on
        // screen by exactly the pan the growing visual viewport gave back.
        const visual = ownerWindow.visualViewport;
        const returnedPan = anchored && visual ? anchored.viewportTop - visual.offsetTop : 0;
        const restoredPagePan =
          (nodeType === 9 || target === ownerWindow) &&
          anchored &&
          rect &&
          visual &&
          returnedPan > 0 &&
          visual.height > anchored.viewportHeight &&
          rect.left === anchored.left &&
          Math.abs(rect.top - anchored.top - returnedPan) <= CLAMP_ROUNDING &&
          Math.abs(rect.top + ownerWindow.scrollY - anchored.documentTop) <= CLAMP_ROUNDING;
        if ((restoredPagePan || cause !== "scrolled") && stillOnScreen) placeNowAndAfterLayout();
        // The growth fallback reads "an unchanged rect since the last
        // placement" as "the browser clamped, and nobody moved the trigger".
        // That reading is only worth keeping while the trigger is somewhere a
        // reader can see: a rail header can already have covered it when the
        // resize pass measured it, and an unchanged rect there is a trigger
        // held still behind the header, not one the correction preserved.
        else if (stayed && grew && stillOnScreen) placeNowAndAfterLayout();
        // A correction that left the trigger off screen still dismisses, but it
        // dismisses the way layout does: the browser moved the rail to hold the
        // reader's place, and a plain restore would move it straight back to
        // reveal a trigger they cannot see. A reader's own scroll keeps the
        // ordinary close - they chose where to go, and the trigger coming back
        // into view is the consequence of that choice.
        //
        // Who moved it is the question, and "is it visible now" cannot answer
        // it - that is the same trap the mutation path had. A correction that
        // follows a resize finds the trigger in the position the RESIZE put it:
        // scroll anchoring holds the row still, `scrollTop` moves to pay for a
        // live insertion above the anchor, and the correction is the browser
        // preserving the reader's view of a row the viewport had already taken.
        // Dismissing there undoes the resize that just kept the menu open, one
        // notification later. The placement pass records whether the trigger
        // was in sight when the popup was laid out, and that is the fact this
        // needs: a correction may only dismiss a trigger that WAS visible then.
        // The visual-viewport signature is the other half, unchanged from the
        // observer: a zoom that moved the region without a placement since
        // leaves the visibility reading describing a viewport that no longer
        // exists. Both are read here, and neither is spent - the placement pass
        // owns them.
        else if (cause !== "scrolled") {
          const layoutTook = !viewportMovedSincePlacement() && triggerVisibleAtLastPlacementRef.current;
          if (layoutTook) closeMenuRestoringFocusWithoutScroll();
          else placeNowAndAfterLayout();
        } else closeMenu();
      }
    }
    // A resize re-anchors, it never dismisses. The resize this menu actually
    // sees on a phone is its own doing: opening moved focus out of the
    // composer's editor (FocusScope above), the software keyboard closed, and
    // index.html's `interactive-widget=resizes-content` grew the layout
    // viewport back by the keyboard's height - a window `resize` with no
    // pointer behind it. Closing on that swallowed the very tap that opened
    // the menu. A reader's dismissal is a press, and a press outside
    // the menu still closes it at the press (useDismissOnOutsidePress above);
    // it does not arrive as a resize. A real layout change (a window drag, a
    // rotation) therefore keeps the menu open and correctly attached instead
    // of making it vanish.
    // Measure now (so the popup is never a frame behind the event) AND once
    // more after layout (so it also lands on wherever Dockview's deferred
    // layout put the trigger - see placeAfterLayout above). It still never
    // closes: a resize is not a press.
    const placeNowAndAfterLayout = () => {
      placeMenu();
      placeAfterLayout();
    };
    // A clamp can only follow a window that GREW, and the scroll it emits comes
    // after this handler has already re-anchored. Recording the growth here is
    // what lets the scroll be read as the browser's correction rather than the
    // reader's. Shrinking the window cannot clamp anything up: it makes more
    // content below the offset, not less.
    const resizeToPlace = () => {
      const now = ownerWindow.innerHeight;
      if (now > lastViewportHeightRef.current) grewBeforeScrollRef.current = true;
      lastViewportHeightRef.current = now;
      placeNowAndAfterLayout();
    };
    return watchViewport(rootRef.current, onScrollCapture, resizeToPlace);
  }, [
    isOpen,
    anchoredTriggerRef,
    closeMenu,
    closeMenuRestoringFocusWithoutScroll,
    ownerDocument,
    placeAfterLayout,
    placeMenu,
    rootRef,
    scrollerRecordsRef,
    triggerRef,
    triggerVisibleAtLastPlacementRef,
    viewportMovedSincePlacement,
  ]);

  // A resize event is not the only thing that moves the trigger, and the
  // resize itself is not the moment the trigger has finished moving:
  //
  // - iOS Safari resizes only the VISUAL viewport when the keyboard leaves.
  //   The mobile shell spends that as `padding-bottom: var(--keyboard-inset)`
  //   (AppShell.module.css), which slides the composer and this trigger with
  //   it, and the window's own `resize` never fires. useKeyboardInset listens
  //   on that same visual viewport, as NextNeedsYou's list already does.
  // - A desktop window resize reaches this widget before Dockview finishes its
  //   own layout: Dockview resizes from an observed box, delivered a frame
  //   after the window's resize, so the trigger's rect at the resize event is
  //   its OLD one and the footer then moves again with no further window
  //   event.
  //
  // Both are the same fact - the trigger ended up somewhere else - so both get
  // the same answer: re-measure once the trigger has actually moved, after
  // layout, instead of trusting the rect a resize event happened to catch. A
  // ResizeObserver on the trigger covers a trigger whose box changes, and
  // fires after layout; the visual-viewport listener covers a trigger that is
  // only translated. Feature-detected, as Popover does it: jsdom has no
  // ResizeObserver, and the resize handler above is then the whole behavior.
  useEffect(() => {
    if (!isOpen) return;
    // `ownerWindowOf` is declared to return the `Window` interface, which omits
    // the realm's own constructors - the half `defaultView` carries as
    // `Window & typeof globalThis`. The observers below are read off this
    // window, so that half is restored here, where they are read.
    const ownerWindow = ownerWindowOf(ownerDocument) as Window & typeof globalThis;
    // The height the FIRST observation is judged against: whatever the window
    // was when this menu opened. Seeding it here rather than comparing against
    // the ref's initial zero is what keeps a chip that arrives before any
    // resize from reading as a resize.
    observedViewportHeightRef.current = ownerWindow.innerHeight;
    const visualViewport = ownerWindow.visualViewport;
    // `resize` covers the viewport changing size; `scroll` covers it moving
    // without changing size. On iOS the visual viewport scrolls under a
    // fixed-position layout when the keyboard's inset settles, and that moves
    // the trigger relative to the popup with no `resize` and no window scroll
    // at all - so the layout moves and nothing else says so. Both route
    // through the same scheduler, which coalesces them into one frame.
    //
    // Neither is a dismissal: a visual-viewport scroll is the layout moving
    // under the popup, not the reader scrolling away from it. The dismissal
    // paths stay where they are - a document scroll or a scroll of the
    // trigger's own container still closes the menu (onScrollCapture above).
    // A visual viewport's own events never reach that window capture
    // listener, so the two cannot fight.
    visualViewport?.addEventListener("resize", placeAfterLayout);
    visualViewport?.addEventListener("scroll", placeAfterLayout);
    const Observer = ownerWindow.ResizeObserver;
    // A box changing size is not always good news for the popup's anchor, and
    // the question "is the trigger hidden" cannot say WHO hid it. Two different
    // events produce the same observation:
    //
    // - the reader shrank the window, so the rail is shorter and the row it
    //   held fell outside the rail's client area. That is the resize the menu
    //   already accounts for - the same gesture as the Android keyboard leaving
    //   - and the answer is to clamp the popup into view, never to dismiss.
    // - a chip appeared above the rail and took height out of it. Nothing the
    //   reader did, and nothing the resize handler saw, so the menu has no
    //   business staying open with focus on a trigger nothing shows.
    //
    // Three facts separate them, all read rather than inferred:
    //
    //   * the window's own height, if it changed since the last observation;
    //   * the VISIBLE viewport, if it moved since the last placement - a pinch
    //     zoom leaves `innerHeight` alone, and iOS's keyboard inset is the same
    //     shape, so this is the only reading that covers it;
    //   * whether the trigger was in sight at that placement at all. A trigger
    //     the viewport had already taken is not one layout just hid, and a
    //     delivery per re-placement must not turn it into a dismissal.
    //
    // The height is taken here and nowhere else, so one viewport move can
    // excuse at most one box delivery - the call after it records the new value,
    // and a chip arriving later is judged on its own. A delivery that finds the
    // trigger visible only re-places, so it spends nothing: it has no dismissal
    // to excuse.
    // A delivery that names ONLY the popup is placement's own consequence:
    // the cap written from the visible viewport changes the popup's box in the
    // same pass that re-anchors it after a zoom. Such a delivery can say the
    // popup resized; it can never say that layout hid the trigger. (An empty
    // entry list - a test double, or a browser that batches the callback - is
    // not this case, so it is judged by the same rule as any other.)
    const popupOnly = (entries: ResizeObserverEntry[]) =>
      entries.length > 0 && entries.every((entry) => entry.target === popupRef.current);
    const onObservedSize = (entries: ResizeObserverEntry[]) => {
      const viewportChanged = ownerWindow.innerHeight !== observedViewportHeightRef.current;
      observedViewportHeightRef.current = ownerWindow.innerHeight;
      // An observation that lands between that move and its placement frame is
      // still the viewport's, never layout's.
      const viewportMoved = viewportMovedSincePlacement();
      const el = triggerRef.current;
      if (el !== null && triggerMeasurablyHidden(el, ownerWindow)) {
        // A viewport change owns what the observation shows, and so does the
        // popup's own re-placement. Both keep the menu.
        if (viewportChanged || viewportMoved || popupOnly(entries)) {
          placeAfterLayout();
          return;
        }
        // The remaining question is whether LAYOUT just hid the trigger for
        // the first time. A trigger already out of sight at the last placement
        // was put there by a viewport move - the case this widget exists to
        // survive - and one observation per re-placement must not turn it into
        // a dismissal.
        if (!triggerVisibleAtLastPlacementRef.current) {
          placeAfterLayout();
          return;
        }
        closeMenuRestoringFocusWithoutScroll();
        return;
      }
      placeAfterLayout();
    };
    const observer = typeof Observer === "undefined" ? null : new Observer(onObservedSize);
    // The trigger's box covers a trigger that resized; the POPUP's box covers
    // a caller that changed the item set, which changes the popup's height
    // without touching the trigger at all - adding "Find in session..." to an
    // upward-opening popup would otherwise keep its old top and overlap the
    // trigger. Popover observes its own panel for the same reason. A pure
    // translation of a fixed-size trigger fires NEITHER of those, and the
    // resize frame alone can run before the pane reflows - which is why the
    // trigger's ancestors, whose boxes the pane's reflow does change, are
    // observed as well.
    const triggerEl = triggerRef.current;
    const popupEl = popupRef.current;
    if (observer !== null) {
      if (triggerEl !== null) observer.observe(triggerEl);
      if (popupEl !== null) observer.observe(popupEl);
      // The trigger's own box is constant in the case that matters most: the
      // docked pane reflows and translates the footer, and the composer's
      // fixed-size button moves without resizing. What does change size is
      // the pane around it, so every ancestor up to the body is observed too.
      // That is what makes this the pane's own layout notification without
      // the widget knowing Dockview exists - the walk is short (a handful of
      // wrappers), and redundant notifications coalesce into one frame.
      let ancestor = triggerEl?.parentElement ?? null;
      while (ancestor !== null && ancestor !== ownerDocument.body) {
        observer.observe(ancestor);
        ancestor = ancestor.parentElement;
      }
    }
    // A box observer answers "something changed size". The remaining way the
    // trigger moves with every box unchanged is content arriving ABOVE it: a
    // session entering the rail's Live section pushes the pinned section - and
    // the trigger in it - down, while the fixed-height scroller, the sections,
    // the trigger and the popup all keep their sizes. That insertion is not a
    // resize and no event names it, so it is watched as what it is: a mutation
    // in the box that lays the trigger out.
    //
    // The scope is the trigger's scroll container when it has one - the only
    // box whose own content can slide the trigger without resizing anything -
    // and otherwise the trigger's top-level wrapper, which is everything in
    // normal flow that could push it.
    //
    // A subtree watch reaches siblings too: in the shell that wrapper holds the
    // transcript beside the composer, and streaming replaces transcript DOM
    // continuously - a record per token, each scheduling a synchronous geometry
    // read. Those records cannot move this trigger, because a scroller's
    // content is laid out on its own and does not displace anything outside it.
    // So a record is ignored when it sits inside a scroller the trigger is NOT
    // in. That covers a trigger with no scroller of its own (the composer
    // button) as well as one inside the rail: in both, the transcript is
    // somebody else's scroller.
    const ancestorsOfTrigger = new Set<Element>();
    for (let node: HTMLElement | null = triggerEl; node !== null; node = node.parentElement) {
      ancestorsOfTrigger.add(node);
    }
    const Mutations = ownerWindow.MutationObserver;
    const movedTheTrigger = (records: MutationRecord[]): boolean =>
      records.some((record) => {
        const target = record.target;
        // A character-data record's target is a Text node, which has no
        // parentElement of its own - and the text node is already INSIDE the
        // box that lays it out, so the walk starts at its parent. Starting
        // below it would skip the scroller that decides the answer.
        const from = target.nodeType === 1 ? (target as Element) : (target.parentElement ?? null);
        // From the node ITSELF: an insertion into a scroller has that scroller
        // as the record's target, and starting at its parent would walk right
        // past the scroller that decides the answer.
        for (let node: Element | null = from; node !== null; node = node.parentElement) {
          if (!ancestorsOfTrigger.has(node) && isScrollContainer(node, ownerWindow)) return false;
        }
        return true;
      });
    // A content change can take the trigger away with no scroll behind it. An
    // insertion BELOW the row the browser anchors pushes everything under it
    // down, so a trigger near the bottom of the scrollport slides past the
    // header while `scrollTop` never moves - nothing to classify, no event to
    // classify it from, and a repositioned popup left holding keyboard focus on
    // a trigger no reader can see. The visibility question is asked HERE, off
    // the same predicate the scroll path uses, and it decides between the two
    // answers a content change has: re-anchor while the trigger is still
    // visible, dismiss when it is measurably gone. A trigger whose geometry
    // cannot be read is neither, and keeps the menu - no measurement is not
    // evidence of absence.
    const mutations: MutationObserver | null =
      typeof Mutations === "undefined" || triggerEl === null
        ? null
        : new Mutations((records) => {
            if (!movedTheTrigger(records)) return;
            // A content change asks the same question the box observer asks -
            // "is the trigger hidden" - and has to take the same answer with
            // it. A rail's timestamp update arrives one beat after the resize
            // or the zoom that clipped its row, and nothing in that update hid
            // the trigger: the viewport already had it. Dismissing there takes
            // the menu away for the very viewport move the placement pass had
            // just kept it through - the bug this widget exists to fix,
            // arriving late. So the two readings the placement pass records
            // decide: a viewport that moved since, or a trigger that was
            // already out of sight when the popup was placed, both make this
            // change placement's. Only a trigger that WAS in sight at that
            // placement and is not now was hidden by this content change.
            const hidden = triggerMeasurablyHidden(triggerEl, ownerWindow);
            if (hidden && !viewportMovedSincePlacement() && triggerVisibleAtLastPlacementRef.current) {
              // Focus goes back to a trigger the reader cannot see, and a
              // plain restore scrolls the rail to it. Preserve the offsets so
              // the dismissal costs them nothing.
              closeMenuRestoringFocusWithoutScroll();
              return;
            }
            placeAfterLayout();
          });
    if (mutations !== null && triggerEl !== null) {
      // characterData, because a heading above the trigger can be RENAMED in
      // place: another tab's session title gets longer, the text node's value
      // changes with no node inserted or removed, the heading wraps, and the
      // trigger moves down. The sizes of every observed box can stay identical,
      // so there is no other notification this widget would receive.
      mutations.observe(scrollContainerOf(triggerEl, ownerWindow) ?? topLevelWrapperOf(triggerEl, ownerDocument), {
        childList: true,
        characterData: true,
        subtree: true,
      });
    }
    // A label inside the popup can change without any box resizing: an activity
    // count arrives on Overview and the row wraps onto a second line, pushing a
    // lower row out of the scrollport. No id changes, the popup's own box does
    // not change, and the row that moved is not the one whose box changed - so
    // this is watched as what it is, a content change inside the popup, and the
    // pass then asks the same geometry question it asks everywhere else.
    const popupMutations: MutationObserver | null =
      typeof Mutations === "undefined" || popupEl === null ? null : new Mutations(() => placeAfterLayout());
    if (popupMutations !== null && popupEl !== null) {
      popupMutations.observe(popupEl, { childList: true, characterData: true, subtree: true });
    }
    // The reader scrolling INSIDE the popup never reaches the capture handler
    // above: the popup is portalled out of rootRef, so it is not "a scroller
    // that holds the trigger" and it must not be - a popup scroll is not a
    // dismissal. It IS however the offset every later look must be judged
    // against, because the reader is entitled to where they scrolled. Without
    // this the recorded frame stays at the offset from when focus arrived, and
    // a later clamp reads a row the reader had long since scrolled past as a
    // row that was on screen.
    const onPopupScroll = () => {
      const popup = popupRef.current;
      if (popup === null) return;
      // A scroll tells this widget where the reader is; it does not tell it
      // whether LAYOUT also moved the row. When a reflow and a scroll land in
      // the same frame the scroll event can arrive first, and overwriting the
      // baseline here would hand the queued placement frame a "before" that
      // already contains the reflow - the clip it was queued to find would
      // compare equal, and the reveal would be skipped while Enter still
      // invoked a clipped action.
      //
      // Asking the reveal instead of writing the baseline by hand is the same
      // decision the placement pass makes: it compares the earlier look with
      // the row as it is now, records the new look, and reveals only when that
      // difference is layout's rather than the reader's. A plain swipe moves
      // the offset and leaves the row's box alone, so nothing is revealed and
      // the offset simply becomes the new baseline.
      revealFocusedRowIfClipped(popup, "layout");
    };
    popupEl?.addEventListener("scroll", onPopupScroll, { passive: true });
    return () => {
      visualViewport?.removeEventListener("resize", placeAfterLayout);
      visualViewport?.removeEventListener("scroll", placeAfterLayout);
      observer?.disconnect();
      mutations?.disconnect();
      popupMutations?.disconnect();
      popupEl?.removeEventListener("scroll", onPopupScroll);
    };
  }, [
    isOpen,
    closeMenuRestoringFocusWithoutScroll,
    ownerDocument,
    placeAfterLayout,
    popupRef,
    revealFocusedRowIfClipped,
    triggerRef,
    triggerVisibleAtLastPlacementRef,
    viewportMovedSincePlacement,
  ]);
}
