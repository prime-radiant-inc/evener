// Pure scroll-geometry helpers shared by useTranscriptScroll.ts. Kept
// side-effect-free and DOM-shape-only (never taking an HTMLElement directly
// in isAtBottom/isNearTop) so the "is the reader at the bottom" decision the
// wave's own binding constraints call out as needing an injectable
// measurement seam (jsdom performs no real layout - see VirtualList's own
// test suite doc comment) can be tested honestly, without pretending jsdom's
// always-zero scrollTop/scrollHeight/clientHeight are real geometry.

export interface ScrollMetrics {
  scrollTop: number;
  scrollHeight: number;
  clientHeight: number;
}

// "At the bottom" means the reader is at the TRUE end of the scrollable
// content, not merely near it. A threshold of a few pixels tolerates the
// sub-pixel rounding browsers apply to scrollTop/scrollHeight without ever
// treating a reader who has scrolled back by even one line of text (~20px)
// as "at the bottom" - the previous 50px legacy value let autoscroll engage
// while the reader was comfortably scrolled back into history, yanking the
// transcript underneath them. One line of text is far larger than 4px, so
// this is effectively "truly at the bottom" while remaining rounding-safe.
export const AT_BOTTOM_THRESHOLD_PX = 4;

// Legacy renderer.js parity (same doc, §15): isNearTop is "scrollTop < 200".
export const NEAR_TOP_THRESHOLD_PX = 200;

/**
 * True when the reader is within `thresholdPx` of the true bottom - or the
 * content doesn't scroll at all (scrollHeight <= clientHeight), which reads
 * as "already at the bottom" rather than "can't be near a bottom that
 * doesn't exist".
 */
export function isAtBottom(metrics: ScrollMetrics, thresholdPx: number = AT_BOTTOM_THRESHOLD_PX): boolean {
  const gap = metrics.scrollHeight - metrics.scrollTop - metrics.clientHeight;
  return gap <= thresholdPx;
}

/**
 * True when `current` shows content measured in BELOW a transcript that was
 * already at the bottom, in the SAME scroll port, with the offset never moving
 * backwards: the virtualizer correcting its own estimates, not the reader
 * leaving. The geometry half of the scroll listener's bottom-hold correction,
 * where a scroll event may be the reader's own and the change has to be shown
 * not to be theirs.
 *
 * The caller supplies the "was at bottom" and "no reader gesture" clauses,
 * which are hook state rather than geometry.
 */
export function contentGrewBelowViewport(previous: ScrollMetrics, current: ScrollMetrics): boolean {
  return (
    !isAtBottom(current) &&
    current.clientHeight === previous.clientHeight &&
    current.scrollHeight > previous.scrollHeight &&
    current.scrollTop >= previous.scrollTop
  );
}

/**
 * True when any of the content's true end sits below the fold - the exact
 * bottom, with none of isAtBottom's rounding tolerance. The no-scroll-event
 * re-anchor's condition (useTranscriptScroll's reanchorIfEndLeftView): a reader
 * following the bottom is pinned to the true end, so a shortfall of even a few
 * pixels (a pane header growing 4px over the transcript) is one to correct.
 */
export function isEndBelowFold(metrics: ScrollMetrics): boolean {
  return metrics.scrollHeight - metrics.scrollTop - metrics.clientHeight > 0;
}

/** True when `scrollTop` is close enough to the top to trigger older-turn paging. */
export function isNearTop(scrollTop: number, thresholdPx: number = NEAR_TOP_THRESHOLD_PX): boolean {
  return scrollTop < thresholdPx;
}

// Three viewports of lookahead, with a floor: a short pane still pre-loads a
// useful page before the reader reaches the top, and the floor is well inside a
// page of items at every density, so one authorized page never has to be
// followed by another the reader's next flick would have to wait for.
export const LOOKAHEAD_MIN_PX = 1500;

/** How far above the top a reader may be and still count as approaching it:
 * three viewports, never less than LOOKAHEAD_MIN_PX. */
export function lookaheadThresholdPx(clientHeight: number): number {
  return Math.max(LOOKAHEAD_MIN_PX, clientHeight * 3);
}

/** True when `scrollTop` is inside the authorized-lookahead band above the top. */
export function isWithinLookahead(metrics: ScrollMetrics): boolean {
  return metrics.scrollTop < lookaheadThresholdPx(metrics.clientHeight);
}

/** The real-DOM default measurement - the seam useTranscriptScroll.ts's
 * `measure` param defaults to; tests inject their own instead. */
export function readScrollMetrics(el: HTMLElement): ScrollMetrics {
  return { scrollTop: el.scrollTop, scrollHeight: el.scrollHeight, clientHeight: el.clientHeight };
}

/**
 * Whether a transcript with older history should load a page now: true while
 * the rendered content does not fill its scroll port.
 *
 * A page that already overflows is the near-top scroll trigger's job, on both
 * surfaces. The one case that trigger cannot see is a page too short to scroll
 * at all - nothing to scroll means no scroll event ever fires - and that is
 * what this fills.
 */
export function shouldAutoLoadOlder(el: HTMLElement): boolean {
  // A port with no rendered box has not been laid out yet (or is hidden):
  // "nothing overflows" is vacuously true there, and reading that as "the page
  // is too short" would load older history before the transcript is visible.
  // The triggers re-check on every geometry change, so the load happens once
  // the port does have a box.
  if (el.clientHeight <= 0 && el.offsetHeight <= 0) return false;
  // The store-owned recorded opening holds paging: the pane is painting the
  // background-evicted snapshot, whose rows measure zero, and reading that as
  // "too short" would page history over the network during a local-only
  // opening. useTranscriptScroll stamps the port while the opening is pending
  // and lifts it (with a one-shot re-check) the moment it settles.
  if (el.hasAttribute("data-opening-hold")) return false;
  // A transcript that has rendered rows but has not measured them yet reads as
  // zero-height content: its sizer is sized from measured rows, so until the
  // first measurement lands the port looks too short to scroll. That is a
  // transient empty render, not a short transcript - the entry-backed local
  // opening paints the background-pruned model first and would otherwise page
  // in history over the network before the restored model is on screen. Once
  // any rendered row carries real height, the short-page reading is honest and
  // the geometry check decides as before.
  if (contentIsUnmeasured(el)) return false;
  return el.scrollHeight <= el.clientHeight;
}

/**
 * True while the port's content element has rendered rows and any of them has
 * no measured height yet. The virtualizer renders its rows first and adopts
 * their real heights a moment later, so a paint mid-measurement can show one
 * measured row beside thirteen zero-height ones and a total far smaller than
 * the transcript really is. A genuinely empty transcript has no rows at all
 * and is not this state; the short-page check still decides it.
 *
 * A zero-height row is only *unmeasured* while the virtualizer has not yet
 * taken ownership of its present element. A legitimately empty row (a projected
 * turn with no entries) still has an element the virtualizer measures - at
 * zero - and must not veto paging forever. VirtualList marks a row
 * `data-measured` at the moment the virtualizer takes ownership of that row's
 * current element (its measureElement ref), which is a CURRENT-ownership fact,
 * not the historical size react-virtual remembers for the key. Only a row whose
 * present element the virtualizer has not yet owned is treated as unmeasured.
 *
 * Exported because the same transient empty render reaches the near-top scroll
 * trigger too: the pane's mount scroll during an unmeasured paint has scrollTop
 * at zero, which reads as "the reader is at the top of a short transcript".
 */
export function contentIsUnmeasured(el: HTMLElement): boolean {
  const content = el.firstElementChild;
  if (!(content instanceof HTMLElement)) return false;
  const rows = content.children;
  if (rows.length === 0) return false;
  for (const row of rows) {
    if (!(row instanceof HTMLElement) || row.offsetHeight > 0) continue;
    // A row the virtualizer has already measured is measured-zero, not
    // unmeasured: an empty projected turn keeps a real zero-height wrapper.
    if (row.hasAttribute("data-measured")) continue;
    return true;
  }
  return false;
}

/**
 * The nodes a transcript paging trigger observes to re-check its geometry
 * whenever it changes: the scroll port itself (a pane resize) and the port's
 * content (the rows settling, or the transcript shrinking below the port).
 *
 * Both the scroll coordinator and the paging row need exactly these, and both
 * depend on the VirtualList's `root > sizer` shape to find the second, so that
 * assumption lives here rather than in two observers that could drift apart.
 */
export function portGeometryTargets(el: HTMLElement): HTMLElement[] {
  const targets = [el];
  const content = el.firstElementChild;
  if (content instanceof HTMLElement) targets.push(content);
  return targets;
}
