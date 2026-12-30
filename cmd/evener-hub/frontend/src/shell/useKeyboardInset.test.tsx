// @vitest-environment jsdom

// Pins the hook half of the keyboard fix (see useKeyboardInset.ts's header
// for the full rationale): --keyboard-inset tracks the visual viewport's
// occluded bottom strip. The fake visualViewport below is the external
// boundary (the browser's own object); everything under test is the real hook.
import { renderHook } from "@testing-library/react";
import { afterEach, describe, expect, test, vi } from "vitest";
import { RecordingResizeObserver } from "../resizeObserverTestUtils";
import { keyboardInset, useKeyboardInset } from "./useKeyboardInset";

class FakeVisualViewport extends EventTarget {
  height = 700;
  offsetTop = 0;
  scale = 1;

  fire(type: "resize" | "scroll"): void {
    this.dispatchEvent(new Event(type));
  }
}

function installVisualViewport(): FakeVisualViewport {
  const fake = new FakeVisualViewport();
  vi.stubGlobal("visualViewport", fake);
  return fake;
}

const originalInnerHeight = Object.getOwnPropertyDescriptor(window, "innerHeight");
const originalClientHeight = Object.getOwnPropertyDescriptor(document.documentElement, "clientHeight");

function setInnerHeight(px: number): void {
  Object.defineProperty(window, "innerHeight", { value: px, configurable: true, writable: true });
}

function setClientHeight(px: number): void {
  Object.defineProperty(document.documentElement, "clientHeight", { value: px, configurable: true });
}

afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  if (originalInnerHeight) Object.defineProperty(window, "innerHeight", originalInnerHeight);
  if (originalClientHeight) Object.defineProperty(document.documentElement, "clientHeight", originalClientHeight);
  else Reflect.deleteProperty(document.documentElement, "clientHeight");
  document.documentElement.scrollTop = 0;
  document.documentElement.style.removeProperty("--keyboard-inset");
});

describe("keyboardInset", () => {
  test("is the layout-viewport strip hanging below the visual viewport", () => {
    expect(keyboardInset({ height: 400, offsetTop: 0, scale: 1 }, 768)).toBe(368);
  });

  test("subtracts the visual viewport's scroll offset", () => {
    expect(keyboardInset({ height: 400, offsetTop: 100, scale: 1 }, 768)).toBe(268);
  });

  test("never goes negative when the visual viewport covers the layout viewport", () => {
    expect(keyboardInset({ height: 800, offsetTop: 0, scale: 1 }, 768)).toBe(0);
  });

  test("reports 0 under pinch zoom, which occludes nothing", () => {
    expect(keyboardInset({ height: 400, offsetTop: 0, scale: 2 }, 768)).toBe(0);
  });
});

describe("useKeyboardInset", () => {
  test("sets --keyboard-inset on mount and tracks resize and scroll events", () => {
    const vv = installVisualViewport();
    setInnerHeight(768);
    vv.height = 768;
    const { unmount } = renderHook(() => useKeyboardInset());
    expect(document.documentElement.style.getPropertyValue("--keyboard-inset")).toBe("0px");

    vv.height = 400; // keyboard opened
    vv.fire("resize");
    expect(document.documentElement.style.getPropertyValue("--keyboard-inset")).toBe("368px");

    for (const height of [-33554432, -21, 0]) {
      vv.height = height; // WebKit is switching displays during a fold.
      vv.fire("resize");
      expect(document.documentElement.style.getPropertyValue("--keyboard-inset")).toBe("0px");
    }

    vv.height = 400;
    vv.offsetTop = 100; // Safari scrolled the visual viewport down
    vv.fire("scroll");
    expect(document.documentElement.style.getPropertyValue("--keyboard-inset")).toBe("268px");

    unmount();
  });

  test("reads the shrunk layout viewport when resizes-content leaves window.innerHeight stale", () => {
    const vv = installVisualViewport();
    setInnerHeight(580);
    setClientHeight(580);
    vv.height = 580;
    const { unmount } = renderHook(() => useKeyboardInset());
    expect(document.documentElement.style.getPropertyValue("--keyboard-inset")).toBe("0px");

    // Keyboard opens under interactive-widget=resizes-content: the layout
    // viewport and visualViewport both shrink to 374 while window.innerHeight
    // stays stale at 580.
    setClientHeight(374);
    vv.height = 374;
    vv.fire("resize");
    expect(document.documentElement.style.getPropertyValue("--keyboard-inset")).toBe("0px");

    // Keyboard closes, then opens with visualViewport shrinking before the
    // layout viewport commits: window resize settles --keyboard-inset back to 0.
    setClientHeight(580);
    vv.height = 580;
    vv.fire("resize");
    vv.height = 374;
    vv.fire("resize");
    expect(document.documentElement.style.getPropertyValue("--keyboard-inset")).toBe("206px");

    setClientHeight(374);
    window.dispatchEvent(new Event("resize"));
    expect(document.documentElement.style.getPropertyValue("--keyboard-inset")).toBe("0px");

    unmount();
  });

  test("returns a panned mobile shell to the top when Safari already fits it above the keyboard", () => {
    const vv = installVisualViewport();
    const root = document.documentElement;
    const shell = document.createElement("div");
    vi.spyOn(shell, "getBoundingClientRect").mockImplementation(() => new DOMRect(0, -root.scrollTop, 402, 384));
    const { unmount } = renderHook(() => useKeyboardInset({ current: shell }));

    vv.height = 286;
    vv.offsetTop = 98;
    root.scrollTop = 98;
    vv.scale = 2;
    vv.fire("scroll");
    expect(root.scrollTop).toBe(98);

    vv.scale = 1;
    vv.fire("scroll");
    expect(root.scrollTop).toBe(0);
    expect(root.style.getPropertyValue("--keyboard-inset")).toBe("0px");
    unmount();
  });

  test("clears the inset when Safari fits the shell after the final viewport event", () => {
    RecordingResizeObserver.reset();
    vi.stubGlobal("ResizeObserver", RecordingResizeObserver);
    const vv = installVisualViewport();
    const shell = document.createElement("div");
    let height = 714;
    vi.spyOn(shell, "getBoundingClientRect").mockImplementation(() => new DOMRect(0, 0, 402, height));
    vv.height = height;
    const { unmount } = renderHook(() => useKeyboardInset({ current: shell }));
    const style = document.documentElement.style;

    vv.height = 384;
    vv.fire("resize");
    expect(style.getPropertyValue("--keyboard-inset")).toBe("330px");

    height = vv.height;
    const observer = RecordingResizeObserver.instances.find((item) => item.observed.includes(shell));
    observer?.resize();
    expect(style.getPropertyValue("--keyboard-inset")).toBe("0px");
    unmount();
    expect(observer?.disconnected).toBe(true);
  });

  test("measures the rendered mobile shell height when 100dvh exceeds documentElement.clientHeight in standalone black-translucent portrait", () => {
    const vv = installVisualViewport();
    setInnerHeight(951);
    setClientHeight(869);
    vv.height = 951;
    const shell = document.createElement("div");
    let shellHeight = 951;
    vi.spyOn(shell, "getBoundingClientRect").mockImplementation(() => new DOMRect(0, 0, 669, shellHeight));
    const shellRef = { current: shell };

    const { rerender, unmount } = renderHook(({ ref }: { ref: typeof shellRef | undefined }) => useKeyboardInset(ref), {
      initialProps: { ref: shellRef as typeof shellRef | undefined },
    });
    expect(document.documentElement.style.getPropertyValue("--keyboard-inset")).toBe("0px");

    // Keyboard opens without shrinking 100dvh: occluded height is 951 - 600 = 351px.
    vv.height = 600;
    vv.fire("resize");
    expect(document.documentElement.style.getPropertyValue("--keyboard-inset")).toBe("351px");

    // On engines where interactive-widget=resizes-content shrinks 100dvh alongside
    // visualViewport while window.innerHeight stays stale, inset settles back to 0px.
    shellHeight = 600;
    window.dispatchEvent(new Event("resize"));
    expect(document.documentElement.style.getPropertyValue("--keyboard-inset")).toBe("0px");

    // When the caller omits the ref (desktop shell), fall back to clientHeight.
    shellHeight = 951;
    rerender({ ref: undefined });
    expect(document.documentElement.style.getPropertyValue("--keyboard-inset")).toBe("269px");

    unmount();
  });

  test("unmount removes the variable and every listener it added", () => {
    const vv = installVisualViewport();
    setInnerHeight(768);
    const vvAddSpy = vi.spyOn(vv, "addEventListener");
    const vvRemoveSpy = vi.spyOn(vv, "removeEventListener");
    const winAddSpy = vi.spyOn(window, "addEventListener");
    const winRemoveSpy = vi.spyOn(window, "removeEventListener");
    const { unmount } = renderHook(() => useKeyboardInset());
    const vvAdded = vvAddSpy.mock.calls.map(([type, listener]) => ({ type, listener }));
    const winAdded = winAddSpy.mock.calls
      .filter(([type]) => type === "resize")
      .map(([type, listener]) => ({ type, listener }));
    expect(vvAdded.map(({ type }) => type).sort()).toEqual(["resize", "scroll"]);
    expect(winAdded.map(({ type }) => type)).toEqual(["resize"]);

    unmount();
    for (const { type, listener } of vvAdded) {
      expect(vvRemoveSpy).toHaveBeenCalledWith(type, listener);
    }
    for (const { type, listener } of winAdded) {
      expect(winRemoveSpy).toHaveBeenCalledWith(type, listener);
    }
    expect(document.documentElement.style.getPropertyValue("--keyboard-inset")).toBe("");
  });

  test("is a no-op when the browser has no visualViewport", () => {
    vi.stubGlobal("visualViewport", null);
    const { unmount } = renderHook(() => useKeyboardInset());
    expect(document.documentElement.style.getPropertyValue("--keyboard-inset")).toBe("");
    unmount();
  });
});
