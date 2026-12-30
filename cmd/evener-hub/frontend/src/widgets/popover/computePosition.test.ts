import { describe, expect, test } from "vitest";
import {
  clampIntoViewport,
  computePopoverPosition,
  EDGE_MARGIN,
  resolveAxis,
  TRIGGER_GAP,
  transformOriginFor,
} from "./computePosition";

// clampIntoViewport is the shift primitive resolveAxis falls back to and the
// whole of widgets/tooltip's horizontal collision handling - see
// widgets/tooltip/computePosition.ts for why the tooltip needs a shift where
// the popover needs a flip.
test("clampIntoViewport leaves a box that already fits where it is", () => {
  expect(clampIntoViewport(100, 80, 1000)).toBe(100);
});
test("clampIntoViewport slides a box back from the far edge, keeping EDGE_MARGIN", () => {
  // 960 + 80 would end at 1040, past both the viewport and its margin.
  expect(clampIntoViewport(960, 80, 1000)).toBe(1000 - 80 - EDGE_MARGIN);
});
test("clampIntoViewport slides a box back from the near edge, keeping EDGE_MARGIN", () => {
  expect(clampIntoViewport(-40, 80, 1000)).toBe(EDGE_MARGIN);
});
test("a box too wide for both margins pins to the near edge and overhangs the far one", () => {
  // 240 + 2*8 = 256 > 250, so one margin has to give. The near edge wins:
  // overhanging the far margin costs reserved clear space; violating the near
  // one would push the box's leading edge off-screen.
  expect(clampIntoViewport(20, 240, 250)).toBe(EDGE_MARGIN);
});

test("resolveAxis returns primary when it fits", () => {
  expect(resolveAxis(10, 500, 100, 1000)).toBe(10);
});
test("resolveAxis flips when primary overflows and flipped fits", () => {
  // primary 950 + size 100 = 1050 > 1000 - 8; flipped 40 >= 8 -> flip
  expect(resolveAxis(950, 40, 100, 1000)).toBe(40);
});
test("resolveAxis clamps when neither side fits", () => {
  // primary 950 overflows; flipped -5 < 8 -> clamp into [8, 1000-100-8=892]
  expect(resolveAxis(950, -5, 100, 1000)).toBe(892);
});
test("resolveAxis flips rather than letting primary use the trailing margin", () => {
  // primary 615 + 180 = 795, inside 800 but only 5px of clear space where the
  // reserved margin is 8 -> flip to 620, which keeps the full margin.
  expect(resolveAxis(615, 620, 180, 800)).toBe(620);
});
test("resolveAxis accepts a flip that uses the trailing margin but stays on screen", () => {
  // primary overflows; flipped 813 + 180 = 993 is on screen in a 1000px
  // viewport with 7px to spare - one short of the 8px margin, so requiring the
  // margin would clamp to 1000 - 180 - 8 = 812 instead. The flip is the
  // fallback that exists for exactly this case.
  expect(resolveAxis(1000, 813, 180, 1000)).toBe(813);
});
test("resolveAxis rejects a flip that runs past the far edge", () => {
  // primary overflows, flipped 900 + 180 = 1080 is offscreen -> clamp.
  expect(resolveAxis(1000, 900, 180, 1000)).toBe(1000 - 180 - EDGE_MARGIN);
});
test("computePopoverPosition opens below the trigger by TRIGGER_GAP", () => {
  const rect = { left: 20, right: 120, top: 30, bottom: 50 } as DOMRect;
  const pos = computePopoverPosition(rect, { width: 80, height: 40 });
  expect(pos.top).toBe(50 + TRIGGER_GAP);
  expect(pos.left).toBe(20);
  expect(EDGE_MARGIN).toBe(8);
});

test("a caller-supplied viewport decides the clamp, not the global window", () => {
  // A popout larger than the opener's window: a trigger past the opener's edge
  // still fits the popout, so it must not be flipped back inside the opener.
  const trigger = { left: 1500, right: 1700, top: 100, bottom: 140 } as DOMRect;
  const position = computePopoverPosition(trigger, { width: 300, height: 200 }, { width: 2000, height: 1200 });
  expect(position.left).toBe(1500);
  expect(position.top).toBe(144);
});

describe("transformOriginFor", () => {
  const trigger = { top: 100, left: 200 };

  test("a popup below the trigger, left-aligned, grows from its top-left corner", () => {
    expect(transformOriginFor(trigger, { top: 124, left: 200 })).toBe("left top");
  });

  test("a popup flipped above and right-aligned grows from its bottom-right corner", () => {
    expect(transformOriginFor(trigger, { top: 40, left: 150 })).toBe("right bottom");
  });
});

test("a composer menu prefers the space above but flips down when necessary", () => {
  const trigger = { left: 100, right: 140, top: 200, bottom: 240 } as DOMRect;
  const popup = { width: 120, height: 80 };
  const viewport = { width: 390, height: 844 };
  expect(computePopoverPosition(trigger, popup, viewport, true).top).toBe(120 - TRIGGER_GAP);
  expect(computePopoverPosition(trigger, popup, viewport).top).toBe(240 + TRIGGER_GAP);
  const nearTop = { ...trigger, top: 8, bottom: 48 } as DOMRect;
  expect(computePopoverPosition(nearTop, popup, viewport, true).top).toBe(48 + TRIGGER_GAP);
});
