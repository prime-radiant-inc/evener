import { CLAMP_ROUNDING, CLIP_ROUNDING } from "./menuGeometry";

/** Scroll `popup` the least that brings `row` back inside its scrollport, and
 * nothing at all when the row is already visible.
 *
 * The popup's own scrollTop is the only thing touched. scrollIntoView would
 * answer the same question through geometry, but on a pinch-zoomed page a row's
 * position is measured against the VISUAL viewport, so it can pan the page -
 * and this runs before the pass that writes the popup's new coordinates, so the
 * pan would head for where the popup used to be. Arithmetic in the popup's own
 * scroll space has no such reach. */
export function revealRow(popup: HTMLElement, row: HTMLElement): void {
  const rowTop = row.offsetTop;
  const rowBottom = rowTop + row.offsetHeight;
  // The box the reader can actually see INTO, not the border box. A classic
  // scrollbar laid out on the inline axis is part of `offsetHeight` and none of
  // `clientHeight`, so a row ending inside that strip is treated as whole by
  // every measurement that reads the offset box - and a reveal that stops
  // there leaves its bottom clipped under the scrollbar.
  const portHeight = popup.clientHeight || popup.offsetHeight;
  if (rowTop < popup.scrollTop) popup.scrollTop = rowTop;
  else if (rowBottom > popup.scrollTop + portHeight) {
    // A row taller than the scrollport cannot be shown whole, and the least
    // scroll that puts its END inside takes its BEGINNING out - the label of
    // the action the reader's Enter would invoke. Prefer the start and let
    // them scroll the rest, which is the direction they would read it anyway.
    popup.scrollTop = row.offsetHeight > portHeight ? rowTop : rowBottom - portHeight;
  }
  revealRowInline(popup, row);
}

/** The same question on the other axis: is the focused row's inline START inside
 * the box the popup shows?
 *
 * The overflow is read from the POPUP, not from the row's border box. A glyph
 * wider than the row can run past the popup while the row's own box still fits
 * it - the box was sized to the scrollport and the text was not - and comparing
 * the two widths then finds nothing to reveal. The popup's own scrollable width
 * is the statement that something is out of reach.
 *
 * Only the start is revealed, and only when it is out of view: a glyph that
 * cannot fit whole leaves the rest to the reader, whose own horizontal scroll
 * this must not undo. The popup's scroll space is the only thing moved, for the
 * same reason as the vertical axis - this runs before placement writes the
 * popup's new coordinates, and scrollIntoView would pan the page toward where
 * it used to be. */
export function revealRowInline(popup: HTMLElement, row: HTMLElement): void {
  const maximum = popup.scrollWidth - popup.clientWidth;
  if (maximum <= 0) return;
  const start = row.offsetLeft;
  if (start >= popup.scrollLeft && start < popup.scrollLeft + popup.clientWidth) return;
  popup.scrollLeft = Math.max(0, Math.min(start, maximum));
}

/** What the reveal question is asked of: the row's place in the popup's scroll
 * space, and the height of the scrollport that decides whether it fits.
 *
 * One recorded observation, because there is one question - is the focused row
 * inside the popup's visible area, and did layout put it outside - and every
 * other fact this widget can observe (which ids the list holds, whether the
 * popup's own box changed, whether the focused id vanished) is a proxy for it.
 * Each proxy acquired a case the others did not cover: a row inserted above
 * moves the row without changing the popup's box, a label that wraps moves it
 * without changing any id, and a shrink moves the scrollport under a row that
 * never moved at all.
 *
 * The scrollport's OFFSET is deliberately not part of it: scrollTop is the
 * reader's, and a row they scrolled away from is not a row layout hid. */
export interface RowObservation {
  top: number;
  height: number;
  portHeight: number;
  portWidth: number;
  /** The popup's scroll offset when this look was taken. Each observation is
   * read against its own offset: a clamp moves the whole list under a still
   * viewport, and judging the old frame at the new offset invents clipping
   * that no layout produced. */
  scrolledTo: number;
  /** The popup's INLINE offset for the same reason, and one more: it is the
   * reader's own horizontal drag when nothing else moved. The inline reveal
   * asks whether the row's start is in view, and a reader who dragged the
   * popup to the far end of an overflowing label has moved that start out of
   * view themselves - reading that as layout clipping and pulling the offset
   * back would make the rest of the glyph unreachable. */
  scrolledAlong: number;
  /** The row's inline start in the popup's content, so two looks can be asked
   * which of them had it on screen. The offset alone cannot answer that: a pass
   * that leaves the offset untouched still has to know whether the start was
   * already out of view before it decides to bring it back. */
  inlineStart: number;
  /** How far the popup can scroll inline - its content width past the width it
   * shows. Zero means nothing is out of reach on that axis. */
  scrollWidth: number;
}

export const observeRow = (popup: HTMLElement, row: HTMLElement): RowObservation => ({
  top: row.offsetTop,
  height: row.offsetHeight,
  inlineStart: row.offsetLeft,
  scrollWidth: popup.scrollWidth,
  // The scrollport the reader can see into, for the same reason `revealRow`
  // reads `clientHeight`: a scrollbar laid out on the inline axis belongs to
  // the offset box and not to the port, and counting it lets a row's last few
  // pixels pass as visible.
  portHeight: popup.clientHeight || popup.offsetHeight,
  // The width the reveal reads. A classic vertical scrollbar is part of the
  // OUTER width and none of the client width, so recording the outer one makes
  // a popup whose content runs between the two report no horizontal overflow at
  // all: a reader who dragged past the start is then judged to have their start
  // on screen, and the next position-only pass pulls them back.
  portWidth: popup.clientWidth || popup.offsetWidth,
  scrolledTo: popup.scrollTop,
  scrolledAlong: popup.scrollLeft,
});

/** Whether the row's inline START was inside the popup's visible width at the
 * offset this look was taken at. The popup's own overflow is where the width
 * comes from, not the row's border box: a glyph wider than the row runs past a
 * popup the row still fits, and only the popup's scroll space knows that. */
export const startInView = (obs: RowObservation): boolean => {
  const reach = obs.scrollWidth - obs.portWidth;
  if (reach <= 0) return true;
  return obs.inlineStart >= obs.scrolledAlong && obs.inlineStart < obs.scrolledAlong + obs.portWidth;
};

/** Reveal `row` inside `popup` if it is outside the visible area, and return
 * the new observation to record as the baseline for the next look.
 *
 * `reason` says only what the prior observation means. "layout" is a pass that
 * followed some change to the page, so a row that layout did not move is a row
 * the reader scrolled away from and must be left alone. "focus" is a
 * replacement this widget just focused because the row it was on was removed:
 * there is no earlier position to compare against and no scroll of the reader's
 * to preserve, so the visibility check alone decides. */
export function reconcileFocusedRowReveal(
  popup: HTMLElement,
  row: HTMLElement,
  before: RowObservation | null,
  reason: "layout" | "focus",
): RowObservation {
  const now = observeRow(popup, row);
  if (reason === "layout") {
    // `before === null` is the first look: the row was just focused and the
    // popup was placed around it, so layout has not moved it out of view.
    if (before === null) return now;
    // A scroll that has not been delivered yet is not a layout change. The
    // reader swipes the popup and, in the same moment, the keyboard's inset
    // settles and a resize places the popup - so this pass sees a new
    // offset while the row still sits where it sat in the content. Nothing
    // about the row moved; the reader moved the window over it, and the
    // position recorded here is theirs. Reading that offset as layout
    // clipping is what jumps them back to the top of the list. When nothing
    // else about the row changed there is nothing to compare at all.
    //
    // Nothing else means the row's own box and the scrollport too. A label
    // that wraps holds the row's TOP still - the offset moved under it and
    // the row grew downward - and returning here on the top alone would
    // both skip the reveal and save the clipped geometry as the baseline,
    // so the next pass would have no earlier unclipped frame left to notice
    // it against.
    const rowUnchanged = now.top === before.top && now.height === before.height && now.portHeight === before.portHeight;
    if (now.scrolledTo !== before.scrolledTo && rowUnchanged) return now;
    // The offset moved AND the row moved in the content by a DIFFERENT
    // amount, so the two did not travel together: part of the picture is
    // the reader's own scroll, undelivered when the swipe and the update
    // land in the same pass. Comparing the earlier look at the offset it
    // was taken at then measures the row against a view the reader has
    // already left, and a row they scrolled away from reads as a row
    // layout just clipped. Judging both looks at the offset the reader is
    // at NOW takes their scroll back out and leaves only what layout did.
    //
    // A clamp or an anchoring adjustment moves the row and the offset by
    // the SAME amount - that is what makes it one - so it takes the other
    // branch and keeps each look at its own offset, which is what lets a
    // clamp cancel.
    //
    // A CLAMP is the other way the two deltas differ while nobody
    // scrolled. A local session stops: Stop and Steer go above the reader
    // and Delete arrives below them, so the content shrinks, the popup's
    // maximum offset falls, and the browser pulls the offset back by LESS
    // than the row moved up. Unequal deltas alone therefore cannot mean
    // "the reader scrolled" - they also mean "the list shrank under an
    // offset that was past its new end". A clamp is read from the popup's
    // own range, the same way a scroller clamp is: the earlier offset was
    // past the maximum this pass allows, and what is left is exactly that
    // maximum. Then each look is judged at the offset it was taken at, so
    // the part of the row on screen cancels and only layout's own movement
    // counts.
    // The scrollport's height here is the one the comparison above already
    // uses, so the range and the interval cannot disagree about how tall
    // the visible area is.
    const maximum = popup.scrollHeight - now.portHeight;
    const clamped = before.scrolledTo > maximum && Math.abs(now.scrolledTo - maximum) <= CLAMP_ROUNDING;
    // The row and the offset are read at DIFFERENT precisions: `offsetTop`
    // is an integer, `scrollTop` is not. A browser's 36.5px anchoring
    // adjustment therefore reports 37px of row movement against 36.5px of
    // offset, and an exact comparison calls a correction the reader never
    // made a swipe. One pixel is the whole of that gap, and it is the same
    // pixel the clamp reading above already allows for the same reason.
    const rowMoved = now.top - before.top;
    const offsetMoved = now.scrolledTo - before.scrolledTo;
    const readerScrolled =
      !clamped && now.scrolledTo !== before.scrolledTo && Math.abs(rowMoved - offsetMoved) > CLAMP_ROUNDING;
    const was = readerScrolled ? { ...before, scrolledTo: now.scrolledTo } : before;
    // Each look is judged at the offset it was TAKEN at. A clamp moves the
    // whole list under a viewport that did not move, so reading the earlier
    // look at the later offset says the row climbed while the scrollport
    // stayed put - clipping no layout produced - and reading the later look
    // at the earlier offset says the same thing backwards. Measured where
    // each was taken, a clamp cancels: the row moved by exactly what the
    // offset gave back, so the part of it on screen is the part that was.
    // The part of the row the scrollport shows, measured from the row's OWN
    // top. Hidden-pixel counts cannot answer this: a row that grew by 16
    // adds 16 hidden pixels, and so does a row pushed 16 further under the
    // edge - one is new content below the fold, the other is the reader's
    // view of the row going away. Absolute coordinates cannot either: a
    // clamp moves the row and the offset together, so the two looks differ
    // in absolute terms while the same part of the row is on screen.
    // Relative to the row, a clamp cancels and only the row's own geometry
    // is left in the numbers.
    const showStart = (obs: RowObservation) => Math.max(0, obs.scrolledTo - obs.top);
    const showEnd = (obs: RowObservation) => Math.min(obs.height, obs.scrolledTo + obs.portHeight - obs.top);
    // The intervals are compared at that same pixel. A sub-pixel difference
    // between two looks is the rounding above, not a change in what the
    // reader can see: treating half a pixel as lost visibility scrolls the
    // popup for a correction that left the row exactly as it was.
    const fullyVisible = (obs: RowObservation) =>
      showStart(obs) <= CLIP_ROUNDING && showEnd(obs) >= obs.height - CLIP_ROUNDING;
    if (fullyVisible(now)) {
      // The popup can be capped narrower than a glyph - a zoomed-in
      // viewport leaves a few pixels of text room however the insets
      // yield - and the horizontal scroll is the only thing that can bring
      // it back. This is the same question on the other axis, asked of the
      // popup's own overflow: a glyph can run past the popup while the
      // row's border box still fits inside it.
      //
      // The inline start is the READER's when their own drag moved it out
      // of view: a drag along an overflowing label takes the start out of
      // view and leaves every other number alone, so no geometry changed
      // and this pass has nothing to repair. That has to be read from the
      // START'S VISIBILITY rather than from whether the offset moved in
      // this pass, because a drag is followed by passes that change nothing
      // at all: a visual-viewport pan with the popup's geometry untouched
      // arrives with the reader's new offset already recorded, and an
      // offset comparison then sees two equal numbers and pulls the reader
      // back to the start. A start that was on screen before and is not now
      // is the one case this pass wrote itself - a wrap, a narrower popup -
      // and is what the reveal is for.
      // Two ways a drag reads, and neither is layout's to undo: the offset
      // moved in this pass (the reader is dragging right now), or it was
      // already out of view when this pass began (their drag landed
      // between passes). Only a start that WAS on screen and is not now is
      // something this widget's own layout change did.
      if (now.scrolledAlong !== before.scrolledAlong) return now;
      if (!startInView(before) && !startInView(now)) return now;
      revealRowInline(popup, row);
      return now;
    }
    // Three ways layout can take a row out of sight, and one for rows it
    // never showed:
    //
    // - the row was fully in sight and is not any more. A label that wraps
    //   at the bottom edge slides past it this way, and the row was never
    //   hidden, so nothing about its hidden pixels says so;
    // - the part on show now starts further into the row than it did: the
    //   beginning went under the top edge;
    // - the part on show now ends sooner than the part the reader could
    //   still read. A row that shrinks pulls its own end up without the
    //   scrollport cutting anything, and one that grows pushes its end down
    //   into space that was never on screen - neither takes away what the
    //   reader was looking at. So the earlier interval is not compared
    //   against the row's old height but against the height it now has:
    //   the intersection of what was visible then with what the row still
    //   contains. That surviving portion is the part a resize can cut
    //   into - an unwrapped row with a shortened scrollport shows less of
    //   itself than the reader could read, even though the row shrank;
    // - a row with NO pixels on show in the earlier look is a row the reader
    //   or the list had already taken away. It stays that way however it
    //   grows or however the scrollport shrinks, because no pixel of it was
    //   ever on screen to lose.
    const becameClipped = fullyVisible(was);
    const wasOnScreen = showEnd(was) > showStart(was);
    const lostItsStart = showStart(now) > showStart(was) + CLIP_ROUNDING;
    // What the reader could still read a moment ago that the row still
    // contains: the earlier interval, cut to the row's present height.
    const survivedEnd = Math.min(showEnd(was), now.height);
    const lostItsEnd = showEnd(now) < survivedEnd - CLIP_ROUNDING;
    if (!becameClipped && !(wasOnScreen && (lostItsStart || lostItsEnd))) return now;
  }
  // A row inserted BELOW the focused one moves nothing above it, and the
  // reader's own scroll to the lower actions must survive that: the guards
  // above are what return there, since the row's own frame did not move.
  revealRow(popup, row);
  return now;
}
