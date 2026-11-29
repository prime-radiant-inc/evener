// @vitest-environment node

// `run.mjs` judges the interruption preparation by `committedGeometryChanged`,
// so the width-insensitive row that failed CI (#8007) is pinned here at the
// driver/test seam instead of in a browser run that only samples it on some
// scroll positions.
//
// `run.mjs` cannot be imported to check the call site itself: it reads the
// fixture from stdin at module load, so the last case pins that call site in
// its source text.
//
// The recorded constants are the #8007 failure's own geometry: the selected
// virtual row narrowed from 622px to 542px while its height stayed at exactly
// 3589.9375px, so a height-only rule rejected a preparation that did commit a
// new width.
import { readFileSync } from "node:fs";
import { expect, test } from "vitest";
import { committedGeometryChanged } from "./committedGeometry.mjs";

const FAILING_RUN = { before: { width: 622, height: 3589.9375 }, prepared: { width: 542, height: 3589.9375 } };

test("accepts the #8007 row whose width changed but whose height did not", () => {
  // The rule the guard used before: height alone, beyond 1.5px.
  const heightOnly = Math.abs(FAILING_RUN.prepared.height - FAILING_RUN.before.height) > 1.5;
  expect(heightOnly).toBe(false);
  expect(committedGeometryChanged(FAILING_RUN.before, FAILING_RUN.prepared)).toBe(true);
});

test("accepts a row that rewrapped to a new height at the narrower port", () => {
  expect(committedGeometryChanged({ width: 622, height: 1200 }, { width: 542, height: 1286 })).toBe(true);
});

test("rejects a row whose committed box did not change at all", () => {
  expect(committedGeometryChanged({ width: 542, height: 3589.9375 }, { width: 542, height: 3589.9375 })).toBe(false);
});

test("keeps both axes inside the tolerance", () => {
  expect(committedGeometryChanged({ width: 600, height: 300 }, { width: 601.5, height: 301.5 })).toBe(false);
  expect(committedGeometryChanged({ width: 600, height: 300 }, { width: 601.51, height: 301.51 })).toBe(true);
});

test("run.mjs judges the prepared row with this rule", () => {
  const source = readFileSync(new URL("./run.mjs", import.meta.url), "utf8");
  expect(source).toContain("committedGeometryChanged(before.rowBox, {");
  expect(source).toContain("width: observation.prepared.rowWidth");
  expect(source).toContain("height: observation.prepared.rowHeight");
});

test("run.mjs holds the scrollport measurement for a width-only row", () => {
  const source = readFileSync(new URL("./run.mjs", import.meta.url), "utf8");
  // The hold queues the scrollport's own resize entry, so a row that does not
  // rewrap still leaves the width commit pending until native input arrives.
  expect(source).toContain("(entry.target === state.row || entry.target === state.port)");
  expect(source).toContain("a width-only preparation keeps the scrollport's changed width measurement queued until native input");
});
