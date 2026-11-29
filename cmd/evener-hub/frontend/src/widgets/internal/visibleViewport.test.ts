import { afterEach, expect, test, vi } from "vitest";
import { positionFromVisibleViewport, rectInVisibleViewport, visibleViewportBounds } from "./visibleViewport";

const originalInnerWidth = Object.getOwnPropertyDescriptor(window, "innerWidth");
const originalInnerHeight = Object.getOwnPropertyDescriptor(window, "innerHeight");

afterEach(() => {
  document.documentElement.style.removeProperty("--home-safe-left");
  document.documentElement.style.removeProperty("--home-safe-right");
  vi.unstubAllGlobals();
  if (originalInnerWidth) Object.defineProperty(window, "innerWidth", originalInnerWidth);
  if (originalInnerHeight) Object.defineProperty(window, "innerHeight", originalInnerHeight);
});

function ownerWindow(fields: {
  innerWidth: number;
  innerHeight: number;
  visualViewport?: { offsetLeft: number; offsetTop: number; width: number; height: number };
}): Window {
  return fields as unknown as Window;
}

test("without a visual viewport the layout viewport is the visible region", () => {
  expect(visibleViewportBounds(ownerWindow({ innerWidth: 800, innerHeight: 600 }))).toEqual({
    left: 0,
    top: 0,
    width: 800,
    height: 600,
  });
});

test("a visual viewport supplies its own offset and size", () => {
  const bounds = visibleViewportBounds(
    ownerWindow({
      innerWidth: 800,
      innerHeight: 600,
      visualViewport: { offsetLeft: 40, offsetTop: 10, width: 320, height: 400 },
    }),
  );
  expect(bounds).toEqual({ left: 40, top: 10, width: 320, height: 400 });
});

test("a rect and its placement translate into the visible viewport and back", () => {
  const bounds = { left: 40, top: 10, width: 320, height: 400 };
  const rect = { left: 100, right: 180, top: 60, bottom: 100 } as DOMRect;
  const local = rectInVisibleViewport(rect, bounds);
  expect([local.left, local.right, local.top, local.bottom]).toEqual([60, 140, 50, 90]);
  expect(positionFromVisibleViewport({ left: 60, top: 50 }, bounds)).toEqual({ left: 100, top: 60 });
});

test("narrows horizontal bounds by --home-safe-right and --home-safe-left and clamps visualViewport", () => {
  Object.defineProperty(window, "innerWidth", { configurable: true, value: 466 });
  Object.defineProperty(window, "innerHeight", { configurable: true, value: 678 });

  document.documentElement.style.setProperty("--home-safe-right", "84px");
  expect(visibleViewportBounds(window)).toEqual({
    left: 0,
    top: 0,
    width: 382,
    height: 678,
  });

  document.documentElement.style.removeProperty("--home-safe-right");
  document.documentElement.style.setProperty("--home-safe-left", "84px");
  expect(visibleViewportBounds(window)).toEqual({
    left: 84,
    top: 0,
    width: 382,
    height: 678,
  });

  document.documentElement.style.removeProperty("--home-safe-left");
  document.documentElement.style.setProperty("--home-safe-right", "84px");
  vi.stubGlobal("visualViewport", { offsetLeft: 20, offsetTop: 10, width: 420, height: 500 });
  expect(visibleViewportBounds(window)).toEqual({
    left: 20,
    top: 10,
    width: 362,
    height: 500,
  });

  vi.stubGlobal("visualViewport", { offsetLeft: 400, offsetTop: 10, width: 66, height: 500 });
  const pastSafeEdge = visibleViewportBounds(window);
  expect(pastSafeEdge.width).toBe(0);
  expect(pastSafeEdge.width).toBeGreaterThanOrEqual(0);
});
