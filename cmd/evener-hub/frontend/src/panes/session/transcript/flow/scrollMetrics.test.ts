import { expect, test } from "vitest";
import {
  AT_BOTTOM_THRESHOLD_PX,
  contentGrewBelowViewport,
  isAtBottom,
  isEndBelowFold,
  isWithinLookahead,
  lookaheadThresholdPx,
  readScrollMetrics,
  type ScrollMetrics,
  shouldAutoLoadOlder,
} from "./scrollMetrics";

test("AT_BOTTOM_THRESHOLD_PX is the 4px default (rounding-safe, smaller than one line of text)", () => {
  expect(AT_BOTTOM_THRESHOLD_PX).toBe(4);
});

test.each([
  { name: "pixel-perfect bottom", metrics: { scrollTop: 950, scrollHeight: 1000, clientHeight: 50 }, expected: true },
  { name: "within 4px threshold", metrics: { scrollTop: 946, scrollHeight: 1000, clientHeight: 50 }, expected: true },
  {
    name: "just past 4px threshold",
    metrics: { scrollTop: 945, scrollHeight: 1000, clientHeight: 50 },
    expected: false,
  },
  {
    name: "short unscrollable thread",
    metrics: { scrollTop: 0, scrollHeight: 100, clientHeight: 200 },
    expected: true,
  },
  { name: "scrolled far up", metrics: { scrollTop: 0, scrollHeight: 5000, clientHeight: 500 }, expected: false },
  {
    name: "custom threshold met",
    metrics: { scrollTop: 800, scrollHeight: 1000, clientHeight: 100 },
    threshold: 100,
    expected: true,
  },
  {
    name: "custom threshold exceeded",
    metrics: { scrollTop: 800, scrollHeight: 1000, clientHeight: 100 },
    threshold: 4,
    expected: false,
  },
])("isAtBottom: $name", ({ metrics, threshold, expected }) => {
  expect(isAtBottom(metrics, threshold)).toBe(expected);
});

// contentGrewBelowViewport: the geometry half of the scroll listener's
// bottom-hold correction, which has to show a change was not the reader's own
// scroll. The no-scroll-event re-anchor uses isEndBelowFold instead.
const AT_BOTTOM_BEFORE: ScrollMetrics = { scrollTop: 950, scrollHeight: 1000, clientHeight: 50 };

test.each([
  {
    name: "content grew below pinned offset in same box",
    next: { scrollTop: 950, scrollHeight: 1021, clientHeight: 50 },
    expected: true,
  },
  {
    name: "offset already moved to new bottom",
    next: { scrollTop: 971, scrollHeight: 1021, clientHeight: 50 },
    expected: false,
  },
  {
    name: "port itself changed size",
    next: { scrollTop: 950, scrollHeight: 1100, clientHeight: 100 },
    expected: false,
  },
  { name: "content did not grow", next: { scrollTop: 950, scrollHeight: 1000, clientHeight: 50 }, expected: false },
  { name: "offset moved backwards", next: { scrollTop: 900, scrollHeight: 1021, clientHeight: 50 }, expected: false },
  {
    name: "within at-bottom threshold",
    next: { scrollTop: 950, scrollHeight: 1003, clientHeight: 50 },
    expected: false,
  },
])("contentGrewBelowViewport: $name", ({ next, expected }) => {
  expect(contentGrewBelowViewport(AT_BOTTOM_BEFORE, next)).toBe(expected);
});

test.each([
  { clientHeight: 1000, expected: 3000 },
  { clientHeight: 500, expected: 1500 },
  { clientHeight: 400, expected: 1500 },
])("lookaheadThresholdPx($clientHeight) => $expected", ({ clientHeight, expected }) => {
  expect(lookaheadThresholdPx(clientHeight)).toBe(expected);
});

test.each([
  { name: "at the very top", metrics: { scrollTop: 0, scrollHeight: 5000, clientHeight: 500 }, expected: true },
  {
    name: "just inside 1500px band",
    metrics: { scrollTop: 1499, scrollHeight: 5000, clientHeight: 500 },
    expected: true,
  },
  {
    name: "at threshold (strict less-than)",
    metrics: { scrollTop: 1500, scrollHeight: 5000, clientHeight: 500 },
    expected: false,
  },
  {
    name: "inside tall port three-viewport band",
    metrics: { scrollTop: 2999, scrollHeight: 9000, clientHeight: 1000 },
    expected: true,
  },
  {
    name: "at tall port three-viewport band",
    metrics: { scrollTop: 3000, scrollHeight: 9000, clientHeight: 1000 },
    expected: false,
  },
])("isWithinLookahead: $name", ({ metrics, expected }) => {
  expect(isWithinLookahead(metrics)).toBe(expected);
});

// readScrollMetrics: the production default reads the three real DOM properties
// so useTranscriptScroll can substitute it in jsdom tests.
test("readScrollMetrics reads scrollTop/scrollHeight/clientHeight straight off the element", () => {
  const el = document.createElement("div");
  Object.defineProperty(el, "scrollTop", { configurable: true, value: 120 });
  Object.defineProperty(el, "scrollHeight", { configurable: true, value: 2000 });
  Object.defineProperty(el, "clientHeight", { configurable: true, value: 400 });

  expect(readScrollMetrics(el)).toEqual({ scrollTop: 120, scrollHeight: 2000, clientHeight: 400 });
});

test.each([
  {
    name: "at exact bottom",
    metrics: { scrollTop: 950, scrollHeight: 1000, clientHeight: 50 },
    atBottom: true,
    expected: false,
  },
  {
    name: "4px shortfall inside isAtBottom tolerance",
    metrics: { scrollTop: 950, scrollHeight: 1000, clientHeight: 46 },
    atBottom: true,
    expected: true,
  },
  {
    name: "unscrollable short content",
    metrics: { scrollTop: 0, scrollHeight: 100, clientHeight: 200 },
    atBottom: true,
    expected: false,
  },
])("isEndBelowFold: $name", ({ metrics, atBottom, expected }) => {
  expect(isAtBottom(metrics)).toBe(atBottom);
  expect(isEndBelowFold(metrics)).toBe(expected);
});

function portWith(
  scrollHeight: number,
  clientHeight: number,
  opts: { offsetHeight?: number; rows?: Array<{ offsetHeight?: number; measured?: boolean }> } = {},
): HTMLDivElement {
  const el = document.createElement("div");
  Object.defineProperty(el, "scrollHeight", { configurable: true, value: scrollHeight });
  Object.defineProperty(el, "clientHeight", { configurable: true, value: clientHeight });
  if (opts.offsetHeight !== undefined) {
    Object.defineProperty(el, "offsetHeight", { configurable: true, value: opts.offsetHeight });
  }
  if (opts.rows) {
    const sizer = document.createElement("div");
    for (const spec of opts.rows) {
      const row = document.createElement("div");
      if (spec.measured) row.setAttribute("data-measured", "");
      if (spec.offsetHeight !== undefined) {
        Object.defineProperty(row, "offsetHeight", { configurable: true, value: spec.offsetHeight });
      }
      sizer.appendChild(row);
    }
    el.appendChild(sizer);
  }
  return el;
}

const unmeasured = (count: number) => Array.from({ length: count }, () => ({}));

test.each([
  { name: "overflows port", el: () => portWith(5000, 500), expected: false },
  { name: "does not fill port", el: () => portWith(300, 500), expected: true },
  { name: "no rendered box", el: () => portWith(0, 0, { offsetHeight: 0 }), expected: false },
  { name: "laid-out port with no content height", el: () => portWith(0, 0, { offsetHeight: 500 }), expected: true },
  { name: "exactly fills port", el: () => portWith(500, 500), expected: true },
  { name: "exceeds port by 1px", el: () => portWith(501, 500), expected: false },
  { name: "all rendered rows unmeasured", el: () => portWith(752, 752, { rows: unmeasured(14) }), expected: false },
  {
    name: "measured row confirms short content",
    el: () => portWith(300, 500, { rows: [{ offsetHeight: 40 }] }),
    expected: true,
  },
  {
    name: "only some rendered rows measured",
    el: () => portWith(752, 752, { rows: [...unmeasured(13), { offsetHeight: 53 }] }),
    expected: false,
  },
  {
    name: "measured zero-height row beside visible content",
    el: () => portWith(300, 500, { rows: [{ measured: true }, { offsetHeight: 40 }] }),
    expected: true,
  },
  {
    name: "unmeasured zero-height row beside visible content",
    el: () => portWith(300, 500, { rows: [{}, { offsetHeight: 40 }] }),
    expected: false,
  },
])("shouldAutoLoadOlder: $name", ({ el, expected }) => {
  expect(shouldAutoLoadOlder(el())).toBe(expected);
});

// The store-owned recorded opening holds paging while the pane paints the
// background-evicted snapshot; removing the stamp lets the short-page check run.
test("shouldAutoLoadOlder: false while the port carries the record-opening hold", () => {
  const el = portWith(300, 500, { offsetHeight: 500 });
  el.setAttribute("data-opening-hold", "");
  expect(shouldAutoLoadOlder(el)).toBe(false);
  el.removeAttribute("data-opening-hold");
  expect(shouldAutoLoadOlder(el)).toBe(true);
});
