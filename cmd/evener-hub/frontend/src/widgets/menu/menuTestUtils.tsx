import { act } from "@testing-library/react";
import { useState } from "react";
import { onTestFinished, vi } from "vitest";
import { Textarea } from "../textarea";
import { Menu, type MenuItem } from "./index";

// jsdom's DOMRect derives the edges from the box, so a scenario states only the
// four numbers it actually cares about and the arithmetic lives in one place.
export const box = (left: number, top: number, width: number, height: number): DOMRect =>
  new DOMRect(left, top, width, height);

export function items(overrides?: Partial<Record<string, Partial<MenuItem>>>): MenuItem[] {
  const base: MenuItem[] = [
    { id: "rename", label: "Rename", onSelect: vi.fn() },
    { id: "duplicate", label: "Duplicate", onSelect: vi.fn() },
    { id: "delete", label: "Delete", onSelect: vi.fn() },
  ];
  if (!overrides) return base;
  return base.map((item) => (overrides[item.id] ? { ...item, ...overrides[item.id] } : item));
}

// SessionMenu's own shape and order (shell/sessionMenu/SessionMenu.tsx), with
// the one entry SessionChrome drops on a short viewport: "Find in session…"
// sits BEFORE Pin and Archive in the inspection group. Dropping it moves both
// of them down one index.
export function sessionActionsItems(showFind: boolean): MenuItem[] {
  const inspection: MenuItem[] = [
    { id: "overview", label: "Overview", onSelect: vi.fn() },
    ...(showFind ? [{ id: "find", label: "Find in session…", onSelect: vi.fn() }] : []),
  ];
  return [
    ...inspection,
    { id: "rename", label: "Rename", onSelect: vi.fn() },
    { id: "pin", label: "Pin this session…", onSelect: vi.fn() },
    { id: "archive", label: "Archive", onSelect: vi.fn() },
  ];
}

// The composer's own shape, reduced to what the keyboard case needs: a text
// field the person is typing into (so the software keyboard is up) beside a
// Menu trigger in the same control row.
export function ComposerLikeSurface() {
  const [draft, setDraft] = useState("");
  return (
    <div>
      <Textarea aria-label="Message" value={draft} onChange={(event) => setDraft(event.target.value)} />
      <Menu trigger="Actions" items={items()} />
    </div>
  );
}

type RectSource = DOMRect | (() => DOMRect);
type NumberSource = number | (() => number);
type RowMeasurement = number | { anyLi: NumberSource } | ((index: number) => number);

interface MenuLayoutOptions {
  trigger: RectSource | { match: (el: HTMLElement) => boolean; rect: RectSource };
  popup: {
    rect: RectSource;
    // The UNTRANSFORMED layout box (offsetWidth/offsetHeight). Defaults to the
    // popup rect's dimensions; animation or a fractional cap can make the two
    // differ, and callers pass the difference here.
    layout?: { width?: NumberSource; height?: NumberSource };
    rows?: {
      height?: RowMeasurement;
      top?: RowMeasurement;
      width?: RowMeasurement;
      left?: RowMeasurement;
    };
  };
  elements?: Record<string, RectSource>;
  clientHeights?: Record<string, NumberSource>;
  scrollWidth?: NumberSource;
  clientWidth?: NumberSource;
  custom?: (el: HTMLElement) => DOMRect | undefined;
  fallback?: RectSource;
  onMeasure?: (el: HTMLElement) => void;
  win?: Window & typeof globalThis;
}

function resolveRect(source: RectSource): DOMRect {
  return typeof source === "function" ? source() : source;
}

function resolveNumber(source: NumberSource): number {
  return typeof source === "function" ? source() : source;
}

function rowIndex(el: HTMLElement): number {
  if (el.tagName !== "LI" || el.parentElement === null) return -1;
  return Array.prototype.indexOf.call(el.parentElement.children, el);
}

function measureRow(el: HTMLElement, source: RowMeasurement): number {
  if (el.tagName !== "LI") return 0;
  if (typeof source === "number") return source;
  if (typeof source === "function") {
    const index = rowIndex(el);
    return index >= 0 ? source(index) : 0;
  }
  return resolveNumber(source.anyLi);
}

let restoreRegistered = false;

// Every helper restores mocks and globals when the test finishes, matching the
// explicit try/finally cleanup each scenario used to carry. Registering per
// test keeps a failing test's cleanup identical to its passing path.
function registerRestore(): void {
  if (restoreRegistered) return;
  restoreRegistered = true;
  onTestFinished(() => {
    restoreRegistered = false;
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });
}

export function setWindowSize(
  size: { innerWidth?: number; innerHeight?: number },
  win: Window & typeof globalThis = window,
): void {
  for (const key of ["innerWidth", "innerHeight"] as const) {
    if (size[key] !== undefined) {
      Object.defineProperty(win, key, { configurable: true, value: size[key] });
    }
  }
}

export function stubWindowSize(
  size: { innerWidth?: number; innerHeight?: number },
  win: Window & typeof globalThis = window,
): void {
  for (const key of ["innerWidth", "innerHeight"] as const) {
    if (size[key] === undefined) continue;
    const original = Object.getOwnPropertyDescriptor(win, key);
    onTestFinished(() => {
      if (original) Object.defineProperty(win, key, original);
      else Reflect.deleteProperty(win, key);
    });
  }
  setWindowSize(size, win);
  registerRestore();
}

interface FakeVisualViewport extends EventTarget {
  width: number;
  height: number;
  offsetLeft: number;
  offsetTop: number;
}

export function stubVisualViewport(initial: {
  width: number;
  height: number;
  offsetLeft?: number;
  offsetTop?: number;
}): FakeVisualViewport {
  const viewport = new EventTarget() as FakeVisualViewport;
  viewport.width = initial.width;
  viewport.height = initial.height;
  viewport.offsetLeft = initial.offsetLeft ?? 0;
  viewport.offsetTop = initial.offsetTop ?? 0;
  vi.stubGlobal("visualViewport", viewport);
  registerRestore();
  return viewport;
}

export function captureResize(): {
  fire: (entries?: ResizeObserverEntry[]) => void;
} {
  let callback: ResizeObserverCallback | null = null;
  class CapturingResizeObserver {
    constructor(observed: ResizeObserverCallback) {
      callback = observed;
    }
    observe() {}
    unobserve() {}
    disconnect() {}
  }
  vi.stubGlobal("ResizeObserver", CapturingResizeObserver);
  registerRestore();
  return {
    fire: (entries = []) => {
      act(() => {
        callback?.(entries, {} as ResizeObserver);
      });
    },
  };
}

export function captureMutations(): Map<Element, MutationCallback> {
  const callbacks = new Map<Element, MutationCallback>();
  class CapturingMutationObserver {
    constructor(private readonly callback: MutationCallback) {}
    observe(target: Element): void {
      callbacks.set(target, this.callback);
    }
    disconnect(): void {}
    takeRecords(): MutationRecord[] {
      return [];
    }
  }
  vi.stubGlobal("MutationObserver", CapturingMutationObserver);
  registerRestore();
  return callbacks;
}

// A frame the component will see once, with the position it computed inside
// the frame: rAF is captured rather than awaited so the test drives the exact
// moment the widget re-measures, instead of racing a timer.
export function captureFrames(): { flush: () => void } {
  const pending = new Map<number, FrameRequestCallback>();
  let nextHandle = 0;
  vi.spyOn(window, "requestAnimationFrame").mockImplementation((callback) => {
    nextHandle += 1;
    pending.set(nextHandle, callback);
    return nextHandle;
  });
  // A frame the widget cancels must never run, or a test could not tell
  // "cancelled" from "ran and happened to agree".
  vi.spyOn(window, "cancelAnimationFrame").mockImplementation((handle) => {
    pending.delete(handle);
  });
  registerRestore();
  return {
    flush: () => {
      act(() => {
        const callbacks = [...pending.values()];
        pending.clear();
        for (const callback of callbacks) callback(0);
      });
    },
  };
}

export function stubMenuLayout(options: MenuLayoutOptions): void {
  const win = options.win ?? window;
  const trigger = options.trigger;
  const triggerMatches = "match" in trigger ? trigger.match : (el: HTMLElement) => el.tagName === "BUTTON";
  const triggerRect = "match" in trigger ? trigger.rect : trigger;
  const rows = options.popup.rows;
  const layout = options.popup.layout;
  const elements = options.elements;
  const clientHeights = options.clientHeights;
  const scrollWidth = options.scrollWidth;
  const clientWidth = options.clientWidth;
  const rowHeight = rows?.height;
  const rowTop = rows?.top;
  const rowWidth = rows?.width;
  const rowLeft = rows?.left;
  const popupRect = () => resolveRect(options.popup.rect);
  const popupWidth = () => (layout?.width !== undefined ? resolveNumber(layout.width) : popupRect().width);
  const popupHeight = () => (layout?.height !== undefined ? resolveNumber(layout.height) : popupRect().height);
  const isPopup = (el: HTMLElement) => el.tagName === "UL";

  vi.spyOn(win.HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (this: HTMLElement) {
    options.onMeasure?.(this);
    if (triggerMatches(this)) return resolveRect(triggerRect);
    const testid = this.getAttribute("data-testid");
    if (testid !== null && elements && testid in elements) {
      return resolveRect(elements[testid] as RectSource);
    }
    const custom = options.custom?.(this);
    if (custom !== undefined) return custom;
    if (isPopup(this)) return popupRect();
    return resolveRect(options.fallback ?? box(0, 0, 0, 0));
  });

  vi.spyOn(win.HTMLElement.prototype, "offsetWidth", "get").mockImplementation(function (this: HTMLElement) {
    if (isPopup(this)) return popupWidth();
    return rowWidth === undefined ? 0 : measureRow(this, rowWidth);
  });

  vi.spyOn(win.HTMLElement.prototype, "offsetHeight", "get").mockImplementation(function (this: HTMLElement) {
    if (isPopup(this)) return popupHeight();
    return rowHeight === undefined ? 0 : measureRow(this, rowHeight);
  });

  if (rowTop !== undefined) {
    vi.spyOn(win.HTMLElement.prototype, "offsetTop", "get").mockImplementation(function (this: HTMLElement) {
      return measureRow(this, rowTop);
    });
  }

  if (rowLeft !== undefined) {
    vi.spyOn(win.HTMLElement.prototype, "offsetLeft", "get").mockImplementation(function (this: HTMLElement) {
      return measureRow(this, rowLeft);
    });
  }

  if (scrollWidth !== undefined) {
    vi.spyOn(win.HTMLElement.prototype, "scrollWidth", "get").mockImplementation(function (this: HTMLElement) {
      return isPopup(this) ? resolveNumber(scrollWidth) : 0;
    });
  }

  if (clientWidth !== undefined) {
    vi.spyOn(win.HTMLElement.prototype, "clientWidth", "get").mockImplementation(function (this: HTMLElement) {
      return isPopup(this) ? resolveNumber(clientWidth) : 0;
    });
  }

  if (clientHeights !== undefined) {
    vi.spyOn(win.HTMLElement.prototype, "clientHeight", "get").mockImplementation(function (this: HTMLElement) {
      const testid = this.getAttribute("data-testid");
      if (testid !== null && testid in clientHeights) {
        return resolveNumber(clientHeights[testid] as NumberSource);
      }
      return isPopup(this) ? popupHeight() : 0;
    });
  }

  registerRestore();
}

// jsdom performs no layout: supplies the untransformed layout box the Menu
// measures its popup by (offsetWidth/offsetHeight) for the UL in `win`.
export function stubPopupLayoutBox(win: Window & typeof globalThis, width: number, height: number): void {
  const isPopup = (el: HTMLElement) => el.tagName === "UL";
  vi.spyOn(win.HTMLElement.prototype, "offsetWidth", "get").mockImplementation(function (this: HTMLElement) {
    return isPopup(this) ? width : 0;
  });
  vi.spyOn(win.HTMLElement.prototype, "offsetHeight", "get").mockImplementation(function (this: HTMLElement) {
    return isPopup(this) ? height : 0;
  });
  registerRestore();
}
