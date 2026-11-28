import { expect, test } from "vitest";
import {
  AT_BOTTOM_THRESHOLD_PX,
  contentGrewBelowViewport,
  isAtBottom,
  isEndBelowFold,
  isNearTop,
  isWithinLookahead,
  lookaheadThresholdPx,
  NEAR_TOP_THRESHOLD_PX,
  readScrollMetrics,
  type ScrollMetrics,
  shouldAutoLoadOlder,
} from "./scrollMetrics";

// isAtBottom: "at the bottom" means the reader is at the TRUE end of the
// scrollable content, not merely near it. The threshold is a few pixels
// (rounding-safe, far smaller than one line of text ~20px) so a reader who
// has scrolled back even one line is NOT treated as at the bottom - the
// legacy 50px value let autoscroll engage while scrolled comfortably back.
test("isAtBottom: true when scrollTop+clientHeight exactly equals scrollHeight (pixel-perfect bottom)", () => {
  expect(isAtBottom({ scrollTop: 950, scrollHeight: 1000, clientHeight: 50 })).toBe(true);
});

test("isAtBottom: true within the 4px threshold (rounding tolerance)", () => {
  expect(isAtBottom({ scrollTop: 946, scrollHeight: 1000, clientHeight: 50 })).toBe(true); // gap = 4
});

test("isAtBottom: false just past the 4px threshold (one line of text is ~20px, far larger)", () => {
  expect(isAtBottom({ scrollTop: 945, scrollHeight: 1000, clientHeight: 50 })).toBe(false); // gap = 5
});

test("isAtBottom: true for a short thread that doesn't scroll at all (scrollHeight <= clientHeight)", () => {
  expect(isAtBottom({ scrollTop: 0, scrollHeight: 100, clientHeight: 200 })).toBe(true);
});

test("isAtBottom: false when scrolled far up", () => {
  expect(isAtBottom({ scrollTop: 0, scrollHeight: 5000, clientHeight: 500 })).toBe(false);
});

test("isAtBottom: accepts a custom threshold, overriding the 4px default", () => {
  expect(isAtBottom({ scrollTop: 800, scrollHeight: 1000, clientHeight: 100 }, 100)).toBe(true); // gap = 100
  expect(isAtBottom({ scrollTop: 800, scrollHeight: 1000, clientHeight: 100 }, 4)).toBe(false);
});

// contentGrewBelowViewport: the geometry half of the scroll listener's
// bottom-hold correction, which has to show a change was not the reader's own
// scroll. The no-scroll-event re-anchor uses isEndBelowFold instead.
const AT_BOTTOM_BEFORE: ScrollMetrics = { scrollTop: 950, scrollHeight: 1000, clientHeight: 50 };

test("contentGrewBelowViewport: true when content grew below a pinned offset in the same box", () => {
  expect(contentGrewBelowViewport(AT_BOTTOM_BEFORE, { scrollTop: 950, scrollHeight: 1021, clientHeight: 50 })).toBe(
    true,
  );
});

test("contentGrewBelowViewport: false when the offset already moved to the new bottom", () => {
  expect(contentGrewBelowViewport(AT_BOTTOM_BEFORE, { scrollTop: 971, scrollHeight: 1021, clientHeight: 50 })).toBe(
    false,
  );
});

test("contentGrewBelowViewport: false when the port itself changed size", () => {
  expect(contentGrewBelowViewport(AT_BOTTOM_BEFORE, { scrollTop: 950, scrollHeight: 1100, clientHeight: 100 })).toBe(
    false,
  );
});

test("contentGrewBelowViewport: false when the content did not grow", () => {
  expect(contentGrewBelowViewport(AT_BOTTOM_BEFORE, { scrollTop: 950, scrollHeight: 1000, clientHeight: 50 })).toBe(
    false,
  );
});

test("contentGrewBelowViewport: false when the offset moved backwards (the reader left)", () => {
  expect(contentGrewBelowViewport(AT_BOTTOM_BEFORE, { scrollTop: 900, scrollHeight: 1021, clientHeight: 50 })).toBe(
    false,
  );
});

test("contentGrewBelowViewport: false within the at-bottom threshold (nothing to correct)", () => {
  expect(contentGrewBelowViewport(AT_BOTTOM_BEFORE, { scrollTop: 950, scrollHeight: 1003, clientHeight: 50 })).toBe(
    false,
  );
});

test("AT_BOTTOM_THRESHOLD_PX is the 4px default (rounding-safe, smaller than one line of text)", () => {
  expect(AT_BOTTOM_THRESHOLD_PX).toBe(4);
});

// isNearTop: legacy parity threshold (parity doc §15) - "scrollTop < 200
// triggers older-turn paging".
test("isNearTop: true below the 200px threshold", () => {
  expect(isNearTop(199)).toBe(true);
});

test("isNearTop: false at exactly the 200px threshold (strict less-than, matching legacy)", () => {
  expect(isNearTop(200)).toBe(false);
});

test("isNearTop: true at scrollTop 0", () => {
  expect(isNearTop(0)).toBe(true);
});

test("isNearTop: accepts a custom threshold, overriding the 200px default", () => {
  expect(isNearTop(150, 100)).toBe(false);
  expect(isNearTop(50, 100)).toBe(true);
});

test("NEAR_TOP_THRESHOLD_PX is the legacy-matching 200px default", () => {
  expect(NEAR_TOP_THRESHOLD_PX).toBe(200);
});

// The upward lookahead band: three viewports, never less than 1500px. The
// near-top trigger alone pages too late for a fast upward flick - by the time
// scrollTop is under 200px the reader has already outrun the page they are
// reading, so the DOM has to be refilled a few viewports early.
test("lookaheadThresholdPx: three viewports of a tall port", () => {
  expect(lookaheadThresholdPx(1000)).toBe(3000);
});

test("lookaheadThresholdPx: the 1500px floor for a short port", () => {
  expect(lookaheadThresholdPx(500)).toBe(1500);
});

test("lookaheadThresholdPx: still the 1500px floor at exactly three short viewports", () => {
  expect(lookaheadThresholdPx(400)).toBe(1500);
});

test("isWithinLookahead: true at the very top", () => {
  expect(isWithinLookahead({ scrollTop: 0, scrollHeight: 5000, clientHeight: 500 })).toBe(true);
});

test("isWithinLookahead: true just inside the band, far past the 200px near-top edge", () => {
  expect(isNearTop(1499)).toBe(false);
  expect(isWithinLookahead({ scrollTop: 1499, scrollHeight: 5000, clientHeight: 500 })).toBe(true);
});

test("isWithinLookahead: false at exactly the threshold (strict less-than, matching isNearTop)", () => {
  expect(isWithinLookahead({ scrollTop: 1500, scrollHeight: 5000, clientHeight: 500 })).toBe(false);
});

test("isWithinLookahead: the band follows a tall port's own three viewports", () => {
  expect(isWithinLookahead({ scrollTop: 2999, scrollHeight: 9000, clientHeight: 1000 })).toBe(true);
  expect(isWithinLookahead({ scrollTop: 3000, scrollHeight: 9000, clientHeight: 1000 })).toBe(false);
});

// readScrollMetrics: the real-DOM measurement seam. Kept as its own named
// function (rather than reading el.scrollTop/scrollHeight/clientHeight
// inline at every call site) specifically so useTranscriptScroll.ts can
// accept an injected replacement for tests - jsdom performs no real layout
// (every element's scroll* property defaults to 0/0/0, same limitation
// VirtualList's own test suite documents), so a test that wants to drive
// realistic scroll scenarios must be able to substitute this function
// entirely rather than fight jsdom's fixed zeros. This test proves the
// PRODUCTION default reads the three real DOM properties, nothing more.
test("readScrollMetrics reads scrollTop/scrollHeight/clientHeight straight off the element", () => {
  const el = document.createElement("div");
  Object.defineProperty(el, "scrollTop", { configurable: true, value: 120 });
  Object.defineProperty(el, "scrollHeight", { configurable: true, value: 2000 });
  Object.defineProperty(el, "clientHeight", { configurable: true, value: 400 });

  expect(readScrollMetrics(el)).toEqual({ scrollTop: 120, scrollHeight: 2000, clientHeight: 400 });
});

// isEndBelowFold: the exact true end, with none of isAtBottom's tolerance - a
// reader following the bottom is re-pinned even for a 4px shortfall.
test("isEndBelowFold: false at the exact bottom", () => {
  expect(isEndBelowFold({ scrollTop: 950, scrollHeight: 1000, clientHeight: 50 })).toBe(false);
});

test("isEndBelowFold: true for a shortfall inside isAtBottom's tolerance", () => {
  const shortByFour: ScrollMetrics = { scrollTop: 950, scrollHeight: 1000, clientHeight: 46 };
  expect(isAtBottom(shortByFour)).toBe(true);
  expect(isEndBelowFold(shortByFour)).toBe(true);
});

// shouldAutoLoadOlder: the geometry fill, which covers the one case the
// near-top trigger cannot see - a page too short to scroll, so no scroll event
// ever fires.
test("shouldAutoLoadOlder: false once the content overflows its port", () => {
  const el = document.createElement("div");
  Object.defineProperty(el, "scrollHeight", { configurable: true, value: 5000 });
  Object.defineProperty(el, "clientHeight", { configurable: true, value: 500 });
  expect(shouldAutoLoadOlder(el)).toBe(false);
});

test("shouldAutoLoadOlder: true while the content does not fill the port (nothing to scroll)", () => {
  const el = document.createElement("div");
  Object.defineProperty(el, "scrollHeight", { configurable: true, value: 300 });
  Object.defineProperty(el, "clientHeight", { configurable: true, value: 500 });
  expect(shouldAutoLoadOlder(el)).toBe(true);
});

// A port with no rendered box has not been laid out yet (or is hidden):
// "nothing overflows" is vacuously true there, and reading that as "the page
// is too short" would load older history before the transcript is visible.
test("shouldAutoLoadOlder: false for a port with no rendered box", () => {
  const el = document.createElement("div");
  Object.defineProperty(el, "scrollHeight", { configurable: true, value: 0 });
  Object.defineProperty(el, "clientHeight", { configurable: true, value: 0 });
  Object.defineProperty(el, "offsetHeight", { configurable: true, value: 0 });
  expect(shouldAutoLoadOlder(el)).toBe(false);
});

// Laid out but with no content height yet: an empty transcript (this is also
// the shape jsdom's fixed zeros present, which is why the box check reads
// offsetHeight as well as clientHeight).
test("shouldAutoLoadOlder: true for a laid-out port with no content height", () => {
  const el = document.createElement("div");
  Object.defineProperty(el, "scrollHeight", { configurable: true, value: 0 });
  Object.defineProperty(el, "clientHeight", { configurable: true, value: 0 });
  Object.defineProperty(el, "offsetHeight", { configurable: true, value: 500 });
  expect(shouldAutoLoadOlder(el)).toBe(true);
});

test("shouldAutoLoadOlder: true when the content exactly fills the port (still unscrollable)", () => {
  const el = document.createElement("div");
  Object.defineProperty(el, "scrollHeight", { configurable: true, value: 500 });
  Object.defineProperty(el, "clientHeight", { configurable: true, value: 500 });
  expect(shouldAutoLoadOlder(el)).toBe(true);
});

test("shouldAutoLoadOlder: false once the content exceeds the port by a single pixel", () => {
  const el = document.createElement("div");
  Object.defineProperty(el, "scrollHeight", { configurable: true, value: 501 });
  Object.defineProperty(el, "clientHeight", { configurable: true, value: 500 });
  expect(shouldAutoLoadOlder(el)).toBe(false);
});

// The real-browser entry-slice failure: the pane paints the background-pruned
// model first, so the virtualizer's rows exist but measure zero height until
// its measurement lands. Reading that unmeasured DOM as "too short" paged in
// history over the network during a local-only opening. The port's ROWS, not
// its scrollHeight, are what show the transcript is still painting.
test("shouldAutoLoadOlder: false while rendered rows are still unmeasured (transient empty render)", () => {
  const el = document.createElement("div");
  const sizer = document.createElement("div");
  el.appendChild(sizer);
  for (let index = 0; index < 14; index += 1) sizer.appendChild(document.createElement("div"));
  Object.defineProperty(el, "scrollHeight", { configurable: true, value: 752 });
  Object.defineProperty(el, "clientHeight", { configurable: true, value: 752 });
  expect(shouldAutoLoadOlder(el)).toBe(false);
});

test("shouldAutoLoadOlder: true once a measured row shows the content really is short", () => {
  const el = document.createElement("div");
  const sizer = document.createElement("div");
  el.appendChild(sizer);
  const row = document.createElement("div");
  Object.defineProperty(row, "offsetHeight", { configurable: true, value: 40 });
  sizer.appendChild(row);
  Object.defineProperty(el, "scrollHeight", { configurable: true, value: 300 });
  Object.defineProperty(el, "clientHeight", { configurable: true, value: 500 });
  expect(shouldAutoLoadOlder(el)).toBe(true);
});

// The browser's real transient: the virtualizer had measured one row (53px)
// while thirteen were still zero, totalling far less than the transcript
// really is. One measured row beside unmeasured ones is still mid-paint.
test("shouldAutoLoadOlder: false while only some rendered rows have measured", () => {
  const el = document.createElement("div");
  const sizer = document.createElement("div");
  el.appendChild(sizer);
  for (let index = 0; index < 13; index += 1) sizer.appendChild(document.createElement("div"));
  const measured = document.createElement("div");
  Object.defineProperty(measured, "offsetHeight", { configurable: true, value: 53 });
  sizer.appendChild(measured);
  Object.defineProperty(el, "scrollHeight", { configurable: true, value: 752 });
  Object.defineProperty(el, "clientHeight", { configurable: true, value: 752 });
  expect(shouldAutoLoadOlder(el)).toBe(false);
});

// N1 (second review): a settled transcript can keep a legitimately EMPTY row -
// projectThread retains a turn with no projected entries, TranscriptBody keeps
// its virtual wrapper, and TurnBlock can render nothing - so the wrapper stays
// zero-height after the virtualizer has measured it. VirtualList marks each
// measured item with `data-measured`, so a measured-zero row beside visible
// content is not the transient unmeasured paint: the short-page check decides.
test("shouldAutoLoadOlder: true when a measured zero-height row sits beside visible content", () => {
  const el = document.createElement("div");
  const sizer = document.createElement("div");
  el.appendChild(sizer);
  const emptyTurn = document.createElement("div");
  emptyTurn.setAttribute("data-measured", "");
  sizer.appendChild(emptyTurn);
  const visible = document.createElement("div");
  Object.defineProperty(visible, "offsetHeight", { configurable: true, value: 40 });
  sizer.appendChild(visible);
  Object.defineProperty(el, "scrollHeight", { configurable: true, value: 300 });
  Object.defineProperty(el, "clientHeight", { configurable: true, value: 500 });
  expect(shouldAutoLoadOlder(el)).toBe(true);
});

// The measured-zero exemption is keyed on the virtualizer's own record, not on
// height: a zero-height row with no `data-measured` is still estimate-only and
// holds paging, even beside a row that has measured positive.
test("shouldAutoLoadOlder: false while a zero row has not been measured, beside a positive row", () => {
  const el = document.createElement("div");
  const sizer = document.createElement("div");
  el.appendChild(sizer);
  sizer.appendChild(document.createElement("div"));
  const visible = document.createElement("div");
  Object.defineProperty(visible, "offsetHeight", { configurable: true, value: 40 });
  sizer.appendChild(visible);
  Object.defineProperty(el, "scrollHeight", { configurable: true, value: 300 });
  Object.defineProperty(el, "clientHeight", { configurable: true, value: 500 });
  expect(shouldAutoLoadOlder(el)).toBe(false);
});

// The store-owned recorded opening holds paging while the pane paints the
// background-evicted snapshot. useTranscriptScroll stamps the port until the
// opening settles; the short-page row must read that stamp as a hold even
// though the port's measured geometry already looks short.
test("shouldAutoLoadOlder: false while the port carries the record-opening hold", () => {
  const el = document.createElement("div");
  el.setAttribute("data-opening-hold", "");
  Object.defineProperty(el, "scrollHeight", { configurable: true, value: 300 });
  Object.defineProperty(el, "clientHeight", { configurable: true, value: 500 });
  Object.defineProperty(el, "offsetHeight", { configurable: true, value: 500 });
  expect(shouldAutoLoadOlder(el)).toBe(false);
  el.removeAttribute("data-opening-hold");
  expect(shouldAutoLoadOlder(el)).toBe(true);
});

test("isEndBelowFold: false for content that does not scroll at all", () => {
  expect(isEndBelowFold({ scrollTop: 0, scrollHeight: 100, clientHeight: 200 })).toBe(false);
});
