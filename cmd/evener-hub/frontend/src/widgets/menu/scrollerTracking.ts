import { ownerWindowOf } from "../internal/documentRealm";
import { CLAMP_ROUNDING, isScrollContainer } from "./menuGeometry";

/** One look at a scroller: its offset, the trigger's place in the content, and
 * the places of the rows the browser could be anchoring on. All positions are
 * content coordinates, so a difference between two looks is something the
 * CONTENT did. */
export interface WitnessPosition {
  node: Element;
  top: number;
}

/** What one look at a scroller saw: how far it was scrolled, and where the
 * trigger sat inside its content. */
export interface ScrollerRecord {
  scrollTop: number;
  /** The trigger's place in the scroller's CONTENT, not in the viewport: the
   * trigger's rect top minus the scroller's own, with the offset added back. A
   * scroller's screen position does not move while its own content scrolls, so
   * a difference between two of these is a difference the content made. */
  contentTop: number;
  /** Rows inside the same scroller, and where each sat in the content. The
   * trigger alone cannot tell a reader's drag from the browser holding a
   * DIFFERENT row still: when a live row changes bands with both bands still
   * populated and no height changed, the trigger's own content position does
   * not move at all, and the browser corrects the offset around whichever row
   * it anchored. A row the browser held still moves in the content by exactly
   * the offset it gave back.
   *
   * A record of several, because which row that is belongs to the browser: a
   * heading, a row of either band, or the first row of the block the reader's
   * view starts in can each be the anchor, and only the one the browser
   * actually held can explain the offset. */
  witnesses: WitnessPosition[];
  /** The scroller's inline offset. A rail that scrolls SIDEWAYS to reach a
   * deeply nested row can have that row disappear under a scrollLeft the
   * browser then clamps - with scrollTop untouched, so a classifier reading
   * only the vertical axis sees no offset at all and cannot tell the
   * correction from nothing happening. */
  scrollLeft: number;
}

/** Where `triggerEl` sits inside `scroller`'s content: the difference between
 * two readings is what the content above the trigger did, with the reader's own
 * scroll taken back out. */
function contentTopOf(
  triggerEl: HTMLElement,
  scroller: Element,
  scrollerTop = scroller.getBoundingClientRect().top,
): number {
  return triggerEl.getBoundingClientRect().top - scrollerTop + scroller.scrollTop;
}

/** How many visible rows are asked whether the browser held them still. The
 * anchor is always near the top of the visible block, so the scan's first few
 * boxed leaves cover it; the cap keeps a long transcript from turning every
 * classified scroll into a walk of its whole subtree. */
const WITNESS_LIMIT = 8;

/** Rows the browser could have anchored on: the INNERMOST VISIBLE boxed
 * elements in the scroller, outside the trigger's subtree.
 *
 * Inner-most rather than first-with-a-box, because the two differ exactly where
 * this matters. A section wrapper around the rows - the rail's Live band - has a
 * box, but its top does not move when a session changes bands INSIDE it, so a
 * witness taken there reports that nothing happened while the rows under it
 * moved. The innermost box is inside a row, and anything inside a row moves
 * with that row. A box that is glued to the viewport (fixed or sticky) does not
 * move with the content either, so it is not a witness; those are rare enough
 * in a scroller that skipping them is cheap.
 *
 * VISIBLE, because a heading of the same section is a boxed leaf too and sits
 * first in document order. A heading the reader has scrolled past keeps its
 * place in the content when a live row changes bands beneath it, so a witness
 * taken there reports that nothing happened while the browser corrects the
 * offset around the row it is actually looking at. Only a box inside the
 * scrollport can be the row the browser held still.
 *
 * A SET rather than one, because which row the browser anchors on is its
 * choice, not this widget's. Asking them all and accepting the first that
 * accounts for the offset finds whatever the browser actually held, where
 * betting on a single box keeps selecting a row the update happened to leave
 * alone.
 *
 * A GROUP THAT HOLDS THE TRIGGER is descended into rather than skipped. In the
 * rail the trigger is a button on a session row INSIDE the Live band, so the
 * band's wrapper contains both the trigger and every row the browser could have
 * anchored - skipping the wrapper would leave the section that holds the
 * trigger with no witness at all, which is every menu in the rail. The
 * trigger's own subtree is still excluded, one element at a time, because the
 * trigger's row moves with the trigger and a witness that always moves with it
 * can never explain anything. */
function witnessesIn(scroller: Element, triggerEl: HTMLElement, ownerWindow: Window): Element[] {
  const port = scroller.getBoundingClientRect();
  // The visible band in the same viewport coordinates the candidates report.
  // A scroller that resolves no height at all (jsdom, an unstubbed fixture)
  // leaves the band empty, and then no box can be shown to be in view.
  const portTop = port.top;
  const portBottom = port.top + (scroller.clientHeight || port.height);
  const found: Element[] = [];
  // Walked DOWN from the scroller, and a subtree whose own box is outside the
  // scrollport is abandoned without looking inside it. A rail scrolled to the
  // bottom holds hundreds of rows the reader cannot see; asking each of them
  // is a geometry read per row on every placement, and the row's own box
  // answers the same question for all of its descendants at once.
  function collect(parent: Element): void {
    for (const child of Array.from(parent.children)) {
      if (found.length >= WITNESS_LIMIT) return;
      // The trigger's own row moves with the trigger, so it can never explain
      // where the browser's view sits - and neither can anything inside it.
      if (triggerEl.contains(child)) continue;
      const rect = child.getBoundingClientRect();
      // A box with no height says nothing about where its contents are: a
      // wrapper that resolves none (a plain div in jsdom without a stubbed
      // rect) sits above the rows the browser anchors on. Pruning on its own
      // box would abandon the whole section, so it is descended into and its
      // rows answer for themselves.
      const boxed = rect.height > 0;
      if (boxed && (rect.bottom <= portTop || rect.top >= portBottom)) continue;
      const style = ownerWindow.getComputedStyle(child);
      const position = style.position;
      if (position === "fixed" || position === "sticky") continue;
      // A TRANSFORMED box moves without going anywhere. A working-status
      // spinner rotating between two looks reports a new rect top while its row
      // sits exactly where it sat, and that movement can land within a pixel of
      // the offset the reader scrolled by - so the one reading that must never
      // be excused, the reader leaving, would be read as the browser holding the
      // view. Only a layout box is evidence: the row that holds a spinner is a
      // stable candidate, and the fallback below keeps it one.
      if (style.transform !== "none" && style.transform !== "") continue;
      // A box that HOLDS the trigger is the trigger's own row, and a witness
      // that always moves with the trigger explains nothing. Its siblings are
      // the section's other rows and are exactly the rows the browser anchors
      // on, so this descends instead of stopping - the rail's Live band wraps
      // the trigger's row, and refusing to look inside it would leave every
      // menu in the rail with no witness at all.
      if (child.contains(triggerEl)) {
        collect(child);
        continue;
      }
      // Descend first: the movement this looks for happens BELOW a container,
      // and only a box inside a row moves with that row.
      const before = found.length;
      collect(child);
      // Nothing inside it is on screen - a row whose own bottom edge is the
      // only part of it in view has all of its content above the scrollport -
      // so the ROW is the only thing that can carry the movement. Without this
      // it is neither a leaf (it has boxed children) nor a container with a
      // visible child, and the browser can anchor on a row nothing records.
      if (found.length === before && boxed) found.push(child);
    }
  }
  collect(scroller);
  return found;
}

export function recordFor(triggerEl: HTMLElement, scroller: Element, ownerWindow: Window): ScrollerRecord {
  // The set is taken fresh on EVERY look, including the rows that have just
  // become visible. A set of survivors only goes stale in a way that defeats
  // its purpose: a live list replaces rows as fast as it reorders them, so
  // after a few updates every recorded element can be one the browser no
  // longer looks at, and the row it IS holding has never been in the set at
  // all. The next adjustment then has no element that moved with it, and the
  // menu closes on an update nobody caused.
  //
  // Comparing two looks is still safe, because the positions compared are the
  // ones the EARLIER record captured: an element is only used when it was
  // recorded then and is still connected now.
  const witnesses: WitnessPosition[] = witnessesIn(scroller, triggerEl, ownerWindow).map((node) => ({
    node,
    top: contentTopOf(node as HTMLElement, scroller),
  }));
  return {
    scrollTop: scroller.scrollTop,
    scrollLeft: scroller.scrollLeft,
    contentTop: contentTopOf(triggerEl, scroller),
    witnesses,
  };
}

/** Re-record where the trigger sits inside every scroller that holds it, for the
 * scrollers whose offset has not moved since the last look.
 *
 * A placement pass follows a LAYOUT change rather than a scroll. When a live
 * row arrives inside the visible area the trigger moves deeper into the content
 * while the offset does not move at all, so the recorded position is stale from
 * the moment the menu re-anchors around it. A later anchoring adjustment then
 * measures its offset step against a content position that already includes
 * the earlier shift, the two no longer cancel, and the menu closes on an update
 * the reader did not cause.
 *
 * A scroller whose offset HAS moved is left exactly as it was: that movement is
 * a scroll this widget has not classified yet, and overwriting the offset here
 * would erase the only evidence of what the scroll did - a clamp or an
 * anchoring adjustment would then read as the reader leaving. Either axis
 * counts, because a rail that scrolls sideways clamps the inline offset on its
 * own: a placement triggered by the row that disappeared would otherwise
 * overwrite the pre-clamp offset while the vertical one it watches sat still. */
export function refreshScrollerBaselines(
  triggerEl: HTMLElement,
  ownerWindow: Window,
  records: WeakMap<Element, ScrollerRecord>,
): void {
  for (let node: HTMLElement | null = triggerEl; node !== null; node = node.parentElement) {
    if (!isScrollContainer(node, ownerWindow)) continue;
    const recorded = records.get(node);
    if (recorded !== undefined && (recorded.scrollTop !== node.scrollTop || recorded.scrollLeft !== node.scrollLeft)) {
      continue;
    }
    records.set(node, recordFor(triggerEl, node, ownerWindow));
  }
}

/** What a scroller that holds the trigger just did, read from its own numbers.
 *
 * A `scroll` from it has three causes, and only the last one takes the trigger
 * away from the reader:
 *
 * - a CLAMP: the offset the last look saw pointed past an end that then moved
 *   up under it, and what is left is exactly the new maximum. The viewport or a
 *   container grew, with no reader behind it. Nothing about the window is
 *   needed, which is what makes this catch a container that grew while
 *   `innerHeight` stayed put.
 * - an ANCHORING adjustment: content arrived above the trigger, so the browser
 *   moved the offset by the same amount it moved the trigger deeper into the
 *   content. That is what holds the reader's view still while a live list grows
 *   above them, and the trigger is exactly where they left it.
 * - a SCROLL: the offset moved and the trigger's place in the content did not,
 *   which is the trigger sliding out from under a popup fixed in the viewport's
 *   coordinates. That is the reader leaving.
 *
 * The first two are a reader's scroll with nobody behind them, and both are
 * read from the geometry rather than trusted from the event. A reader who
 * scrolls up lands anywhere below the maximum, and one who scrolls to the end
 * lands ON the maximum from an offset that was already legal - so `previous >
 * maximum` is what separates a clamp from a reader. Each call records what it
 * saw, so the next one compares against it. */
export function classifyScrollerScroll(
  scroller: Element,
  triggerEl: HTMLElement | null,
  records: WeakMap<Element, ScrollerRecord>,
): "clamp" | "anchoring" | "scrolled" {
  if (triggerEl === null) return "scrolled";
  const now = scroller.scrollTop;
  const previous = records.get(scroller);
  const contentTop = contentTopOf(triggerEl, scroller);
  records.set(scroller, recordFor(triggerEl, scroller, ownerWindowOf(scroller)));
  if (previous === undefined) return "scrolled";
  // The same reading on the other axis, and it has to come first: a rail wide
  // enough to scroll sideways clamps its inline offset when the row that made
  // it wide disappears, and leaves `scrollTop` alone. A vertical reading then
  // finds no offset change at all and cannot say whether the correction
  // happened - so a menu belonging to an untouched, still-visible row closes on
  // a row that left somewhere else in the rail. Both the endpoint and the
  // previous offset are the scroller's own numbers, so a reader scrolling
  // sideways to a legal place is not a clamp and still dismisses.
  const maximum = scroller.scrollHeight - scroller.clientHeight;
  const moved = now - previous.scrollTop;
  const contentMoved = contentTop - previous.contentTop;
  const verticalClamped = previous.scrollTop > maximum && Math.abs(now - maximum) <= CLAMP_ROUNDING;
  const maximumLeft = scroller.scrollWidth - scroller.clientWidth;
  if (previous.scrollLeft > maximumLeft && Math.abs(scroller.scrollLeft - maximumLeft) <= CLAMP_ROUNDING) {
    // One axis being a correction does not make the gesture one. A row that
    // made the rail wide disappears, the browser gives back the inline offset,
    // and the reader scrolls down in the same moment: the inline half is the
    // browser's, the vertical half is theirs, and the popup has to go. So the
    // inline clamp only counts when the OTHER axis is quiet, or explained by a
    // correction of its own - otherwise this is a reader's scroll that happened
    // to coincide with a range that contracted.
    const verticalExplained =
      moved === 0 || verticalClamped || (contentMoved !== 0 && Math.abs(contentMoved - moved) <= CLAMP_ROUNDING);
    return verticalExplained ? "clamp" : "scrolled";
  }
  // The browser may land a correction a fraction short of the endpoint the
  // whole-pixel `scrollHeight - clientHeight` describes: 199.5 against 200 is a
  // clamp, and an exact equality calls it a reader's scroll and closes the
  // menu. The rounding is allowed only within a pixel - and only as the SECOND
  // half of the reading. The first half still has to hold: the offset this
  // scroller last reported pointed PAST the range it now allows. A reader who
  // scrolls to the end arrives from an offset that was already legal, so the
  // tolerance cannot turn an ordinary scroll into a correction.
  // The mirror of that reading, and the same trap: a rail wide enough to scroll
  // sideways can be scrolled sideways at the moment its vertical range
  // contracts. The browser gives back a vertical offset it can no longer honour
  // (a taller scrollport) and the reader drags along the other axis - one event
  // carrying both. Reading the vertical correction first and returning on it
  // excused the drag with it, and the popup stayed anchored to a row the reader
  // had just scrolled away from.
  //
  // The inline reading above cannot rescue it: that block has already returned
  // for every inline offset that WAS a correction, so an inline offset that
  // moved and reached here came from a place that was already legal. The reader
  // is the only one who moves a scroller to a legal place, so this is their
  // scroll. Returning "scrolled" rather than falling through matters, because a
  // clamp's own geometry - the trigger held still while the offset gives back -
  // satisfies the anchoring test below exactly, and would re-anchor the popup
  // over a gesture the reader made.
  if (verticalClamped) return scroller.scrollLeft === previous.scrollLeft ? "clamp" : "scrolled";
  // The offset moved, in the same direction as the trigger's place in the
  // content, by exactly as much. Nothing but an insertion or removal above the
  // trigger moves the two together like that: a reader's drag moves the offset
  // and leaves the content alone, so `contentMoved` is zero. This one reading
  // needs no other witness - the equality IS the statement that the content
  // above the trigger changed by what the reader did not scroll.
  //
  // Both directions count, because a rail both gains and loses rows. A session
  // arriving above the anchor grows the offset; one LEAVING above it shrinks
  // the offset by the height that went, and slides the rest of the content up
  // with it. The reader is sitting still in both, and in both the trigger is
  // where they left it.
  //
  // UNEQUAL is not evidence on its own, and this is the trap: a row arriving
  // BETWEEN the anchor and the trigger grows the trigger's content position by
  // its height without asking the browser for any correction at all, so a
  // reader who scrolled 12px in the same moment shows 12 of offset against 40
  // of content movement - larger, same direction, and nothing to do with
  // anchoring. The difference has to be paid for by the row the browser
  // actually held, which is what the witness set below is for.
  // The tolerance needs the content to have moved at all. A slow trackpad drag
  // advances the rail a pixel per event and leaves the trigger exactly where it
  // was in the content, so `contentMoved` is zero and the difference from
  // `moved` is a whole pixel - inside the tolerance - which would let the menu
  // follow the entire gesture instead of dismissing. A genuine fractional
  // correction always moves the content by about the offset it gives back, so
  // requiring a non-zero movement costs that case nothing.
  if (moved !== 0 && contentMoved !== 0 && Math.abs(contentMoved - moved) <= CLAMP_ROUNDING) return "anchoring";
  // The trigger cannot always say so. A Live session moving from Idle to
  // Working crosses the row the browser anchored on: both bands stay populated,
  // the moved row keeps its height, and the trigger's own place in the content
  // does not change at all - while the browser still corrects the offset to
  // hold the row it anchored. The rows that were VISIBLE in the same scroller
  // answer the same question from where the browser is actually looking: the
  // one it held still moved in the content by exactly the offset it gave back.
  // A reader's drag moves them with the content, by that same amount and no
  // explanation, so this cannot be read from a scroll they made.
  //
  // ANY of them, because the anchor is the browser's pick: it holds the row the
  // reader's view starts at, which can be a heading, a row of the band above,
  // or the first row that stayed put while a neighbour changed bands. Requiring
  // a particular one to be the anchor asks this widget to guess; one row moving
  // by EXACTLY the offset is the statement that the browser held THAT row. At
  // least as much is not the same statement: an insertion of its own moves a
  // row below it by more than the offset, and accepting that would let any
  // live update excuse any scroll the reader makes at the same moment.
  //
  // A witness the update removed has no position to report, and a detached
  // element's rect is zeros - which would read as a huge movement in whichever
  // direction the numbers happened to fall. It says nothing, so it is skipped.
  // The scroller's own screen position does not move while its content scrolls,
  // so it is read once for the whole set rather than once per witness.
  const scrollerTop = scroller.getBoundingClientRect().top;
  for (const witness of previous.witnesses) {
    if (!witness.node.isConnected) continue;
    const witnessMoved = contentTopOf(witness.node as HTMLElement, scroller, scrollerTop) - witness.top;
    if (witnessMoved === 0) continue;
    // Within a pixel, because a rect can be fractional while the offset the
    // browser corrected is whole. Anything larger is a row that moved for its
    // own reasons and says nothing about where the browser's view sits.
    if (moved !== 0 && Math.abs(witnessMoved - moved) <= CLAMP_ROUNDING) return "anchoring";
  }
  return "scrolled";
}
