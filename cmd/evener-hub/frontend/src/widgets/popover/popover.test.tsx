import { act, fireEvent, render, screen } from "@testing-library/react";
import { createRoot } from "react-dom/client";
import { expect, test, vi } from "vitest";
import { readModuleCss } from "../../styles/cssBlock";
import { Dialog } from "../dialog";
import { appendPopout } from "../internal/popoutTestUtils";
import { Popover } from "./index";

// The §3.4 guarantee: the panel is an out-of-flow overlay portaled to
// document.body, so opening it never pushes page content down (never reflows).

test("the panel is not in the document while closed", () => {
  render(
    <Popover open={false} onClose={() => {}} trigger={<button type="button">open</button>} data-testid="panel">
      <div>panel body</div>
    </Popover>,
  );
  expect(screen.queryByTestId("panel")).toBeNull();
});

test("when open, the panel is portaled to document.body, not nested under the trigger wrapper", () => {
  render(
    <Popover open onClose={() => {}} trigger={<button type="button">open</button>} data-testid="panel">
      <div>panel body</div>
    </Popover>,
  );
  const panel = screen.getByTestId("panel");
  expect(panel).toBeTruthy();

  // The trigger button lives inside Popover's in-flow wrapper <span>; the
  // panel must NOT share that wrapper (that would reflow). Walk the panel's
  // ancestry: it reaches document.body without passing through the trigger's
  // own wrapper span.
  const triggerButton = screen.getByRole("button", { name: "open" });
  const triggerWrapper = triggerButton.parentElement;
  expect(triggerWrapper).not.toBeNull();

  let ancestor: HTMLElement | null = panel.parentElement;
  let reachedBody = false;
  while (ancestor) {
    expect(ancestor).not.toBe(triggerWrapper);
    if (ancestor === document.body) {
      reachedBody = true;
      break;
    }
    ancestor = ancestor.parentElement;
  }
  expect(reachedBody).toBe(true);
});

// closeOnScroll: the model picker's own list scrolls, and a page scroll behind
// the panel must not dismiss a picker mid-interaction - so the scroll/resize
// close pair is an opt-out. Menu-shaped consumers keep the default.
test("by default a window scroll closes the panel", () => {
  const onClose = vi.fn();
  render(
    <Popover open onClose={onClose} trigger={<button type="button">open</button>} data-testid="panel">
      <div>panel body</div>
    </Popover>,
  );

  window.dispatchEvent(new Event("scroll"));

  expect(onClose).toHaveBeenCalled();
});

test("closeOnScroll={false} keeps the panel open through a window scroll and a resize", () => {
  const onClose = vi.fn();
  render(
    <Popover
      open
      onClose={onClose}
      closeOnScroll={false}
      trigger={<button type="button">open</button>}
      data-testid="panel"
    >
      <div>panel body</div>
    </Popover>,
  );

  window.dispatchEvent(new Event("scroll"));
  window.dispatchEvent(new Event("resize"));

  expect(onClose).not.toHaveBeenCalled();
  expect(screen.getByTestId("panel")).toBeTruthy();
});

// A panel whose content arrives asynchronously (the model picker's catalog
// fetch: a narrow loading skeleton, then a full-width list) changes size after
// the open-time measure. Placement must follow, or a flipped panel computed
// off the small size hangs off the viewport edge - observed live at 390px: a
// 98px skeleton right-aligned to its trigger, grown to 368px, 6px off-screen.
test("re-measures placement when the panel's own size changes after opening", async () => {
  // jsdom ships no ResizeObserver; a manual stub lets the test drive the
  // observation callback the same way a real size change would.
  const callbacks: ResizeObserverCallback[] = [];
  class StubResizeObserver {
    constructor(cb: ResizeObserverCallback) {
      callbacks.push(cb);
    }
    observe() {}
    unobserve() {}
    disconnect() {}
  }
  const original = globalThis.ResizeObserver;
  globalThis.ResizeObserver = StubResizeObserver as unknown as typeof ResizeObserver;
  // Every element reports the same rect in jsdom (all zeros), so assert on the
  // re-measure happening at all: a second computePopoverPosition pass runs and
  // the panel keeps a concrete inline placement.
  try {
    render(
      <Popover open onClose={() => {}} trigger={<button type="button">open</button>} data-testid="panel">
        <div>panel body</div>
      </Popover>,
    );
    const panel = screen.getByTestId("panel");
    expect(callbacks).toHaveLength(1);

    const grow = callbacks[0];
    if (!grow) throw new Error("expected Popover to observe its panel for size changes");
    await act(async () => {
      grow([], {} as ResizeObserver);
    });

    expect(panel.style.top).not.toBe("");
    expect(panel.style.left).not.toBe("");
  } finally {
    globalThis.ResizeObserver = original;
  }
});

// The panel animates in from scale(0.96) (popoverFadeScale), and the measuring
// layout effect runs in the same commit that mounts it - the frame where that
// `from` keyframe is still in force. getBoundingClientRect() reports the box
// AFTER transforms, so measuring the panel that way reads 96% of the settled
// size and places a panel that is about to be 4% wider. Measured live against
// a real hub at a 390px viewport: a 376px directory panel rected as 361px,
// clamped to left 21.03, and settled at right 397.03 - seven pixels past the
// viewport's own edge, with the same panel landing at left 8 / right 384 once
// the animation was disabled. offsetWidth/offsetHeight report the untransformed
// layout box, which is the size the panel will actually settle at.
//
// jsdom performs no layout, so both metrics have to be supplied here; the point
// of the test is which of the two the component reads, and the two are given
// deliberately different values so only one placement can result.
test("places the panel from its untransformed layout box, not its mid-animation rect", () => {
  const SETTLED_WIDTH = 376;
  const ANIMATING_WIDTH = Math.round(SETTLED_WIDTH * 0.96); // 361, scale(0.96)
  // A trigger hard against the right edge, so the placement flips and the
  // panel's own width lands in the arithmetic (a left-aligned placement would
  // read the same either way and prove nothing).
  const TRIGGER = { left: 900, right: 940, top: 100, bottom: 120 };

  const isPanel = (el: Element) => (el as HTMLElement).dataset?.testid === "panel";
  const originalRect = Element.prototype.getBoundingClientRect;
  const originalOffsetWidth = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "offsetWidth");
  const originalOffsetHeight = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "offsetHeight");

  Element.prototype.getBoundingClientRect = function stubbedRect(this: Element) {
    if (isPanel(this)) return { ...TRIGGER, width: ANIMATING_WIDTH, height: 100 } as DOMRect;
    if (this.tagName === "SPAN") return { ...TRIGGER, width: 40, height: 20 } as DOMRect;
    return originalRect.call(this);
  };
  Object.defineProperty(HTMLElement.prototype, "offsetWidth", {
    configurable: true,
    get(this: HTMLElement) {
      return isPanel(this) ? SETTLED_WIDTH : 0;
    },
  });
  Object.defineProperty(HTMLElement.prototype, "offsetHeight", {
    configurable: true,
    get(this: HTMLElement) {
      return isPanel(this) ? 100 : 0;
    },
  });

  try {
    render(
      <Popover open onClose={() => {}} trigger={<button type="button">open</button>} data-testid="panel">
        <div>panel body</div>
      </Popover>,
    );
    // Right-aligned to the trigger: 940 - 376 = 564. Measuring the animating
    // 361px box instead would have produced 940 - 361 = 579, and the panel
    // would then grow 15px past where it was placed.
    expect(screen.getByTestId("panel").style.left).toBe(`${TRIGGER.right - SETTLED_WIDTH}px`);
  } finally {
    Element.prototype.getBoundingClientRect = originalRect;
    restoreOwnProperty(HTMLElement.prototype, "offsetWidth", originalOffsetWidth);
    restoreOwnProperty(HTMLElement.prototype, "offsetHeight", originalOffsetHeight);
  }
});

// A phone browser pans its visual viewport over the layout viewport - the
// on-screen keyboard, or a pinch zoom. The placement answers to the visible
// region, then translates back into the layout coordinates position:fixed
// uses, so the panel still sits against its trigger after the pan.
test("a panned visual viewport places the panel in layout coordinates", () => {
  const fakeViewport = new EventTarget() as EventTarget & {
    width: number;
    height: number;
    offsetLeft: number;
    offsetTop: number;
  };
  fakeViewport.width = 800;
  fakeViewport.height = 400;
  fakeViewport.offsetLeft = 0;
  fakeViewport.offsetTop = 400;
  vi.stubGlobal("visualViewport", fakeViewport);

  // The trigger in layout coordinates: 500..528, i.e. 100..128 in the visible
  // region, which starts 400 down.
  const TRIGGER = { left: 100, right: 140, top: 500, bottom: 528, width: 40, height: 28 };
  const isPanel = (el: Element) => (el as HTMLElement).dataset?.testid === "panel";
  const originalRect = Element.prototype.getBoundingClientRect;
  const originalOffsetWidth = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "offsetWidth");
  const originalOffsetHeight = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "offsetHeight");

  Element.prototype.getBoundingClientRect = function stubbedRect(this: Element) {
    if (this.tagName === "SPAN") return { ...TRIGGER } as DOMRect;
    return originalRect.call(this);
  };
  Object.defineProperty(HTMLElement.prototype, "offsetWidth", {
    configurable: true,
    get(this: HTMLElement) {
      return isPanel(this) ? 160 : 0;
    },
  });
  Object.defineProperty(HTMLElement.prototype, "offsetHeight", {
    configurable: true,
    get(this: HTMLElement) {
      return isPanel(this) ? 120 : 0;
    },
  });

  try {
    render(
      <Popover open onClose={() => {}} trigger={<button type="button">open</button>} data-testid="panel">
        <div>panel body</div>
      </Popover>,
    );
    // Placed below the trigger in the visible region (128 + 4) and translated
    // back across the 400px pan: 132 + 400. Dropping the translation would
    // leave the panel at 132, a pan-distance above its trigger.
    expect(screen.getByTestId("panel").style.top).toBe("532px");
  } finally {
    vi.unstubAllGlobals();
    Element.prototype.getBoundingClientRect = originalRect;
    restoreOwnProperty(HTMLElement.prototype, "offsetWidth", originalOffsetWidth);
    restoreOwnProperty(HTMLElement.prototype, "offsetHeight", originalOffsetHeight);
  }
});

// Puts back exactly what was there, including "nothing at all" - a stub left
// installed on HTMLElement.prototype would follow every later test file in the
// same worker.
function restoreOwnProperty(target: object, key: string, descriptor: PropertyDescriptor | undefined) {
  if (descriptor) Object.defineProperty(target, key, descriptor);
  else delete (target as Record<string, unknown>)[key];
}

// A conversation in a Dockview popout lives in its own window. The panel has to
// land in that window and hear that window's dismissal events; the opener's
// document would show the list in the wrong window and never close it.
function popoutHost(): { host: HTMLElement; document: Document; cleanup: () => void } {
  const { frame, doc } = appendPopout();
  const host = doc.createElement("div");
  doc.body.appendChild(host);
  return { host, document: doc, cleanup: () => frame.remove() };
}

test("in a popout the panel portals into the trigger's document and dismisses there", ({ onTestFinished }) => {
  const { host, document: popout, cleanup } = popoutHost();
  // RTL's own cleanup removes its container from the opener's body, which a
  // popout container is not; this case mounts its own root instead.
  const root = createRoot(host);
  onTestFinished(() => {
    act(() => root.unmount());
    cleanup();
  });
  const onClose = vi.fn();
  act(() =>
    root.render(
      <Popover open onClose={onClose} trigger={<button type="button">open</button>} data-testid="panel">
        <div>panel body</div>
      </Popover>,
    ),
  );

  expect(popout.querySelector('[data-testid="panel"]')).toBeTruthy();
  expect(document.querySelector('[data-testid="panel"]')).toBeNull();

  // An outside click in the opener must not dismiss a panel that lives in the
  // popout, and the same click in the popout must.
  document.dispatchEvent(new MouseEvent("mousedown", { bubbles: true }));
  expect(onClose).not.toHaveBeenCalled();
  popout.dispatchEvent(new MouseEvent("mousedown", { bubbles: true }));
  expect(onClose).toHaveBeenCalled();
});

// Dockview moves an existing panel into a popout window, so a trigger that
// mounted in the opener can belong to the popout by the time the panel opens.
test("a trigger moved into a popout before opening portals into that document", async ({ onTestFinished }) => {
  const { document: popout, cleanup } = popoutHost();
  const container = document.createElement("div");
  document.body.appendChild(container);
  const root = createRoot(container);
  onTestFinished(() => {
    act(() => root.unmount());
    container.remove();
    cleanup();
  });
  const panel = (
    <Popover open={false} onClose={() => {}} trigger={<button type="button">open</button>} data-testid="panel">
      <div>panel body</div>
    </Popover>
  );
  act(() => root.render(panel));

  // The move happens while the panel is closed; opening it afterwards has to
  // resolve the document again rather than trusting the mount-time one. The
  // popover now tracks the move, so the move itself is a React update.
  // The mutation observer delivers the move on a microtask, so the flush has
  // to be async for the tracked-document render to land inside act.
  await act(async () => {
    popout.body.appendChild(container);
  });
  act(() =>
    root.render(
      <Popover open onClose={() => {}} trigger={<button type="button">open</button>} data-testid="panel">
        <div>panel body</div>
      </Popover>,
    ),
  );

  expect(popout.querySelector('[data-testid="panel"]')).toBeTruthy();
  expect(document.querySelector('[data-testid="panel"]')).toBeNull();
});

// An open panel belongs to the window its trigger is in. Dockview can move a
// mounted trigger between windows without a render; the shared portal seam
// turns that move into one, so the panel and its dismissal follow.
test("an open panel follows its trigger into another document", async () => {
  const { frame, doc } = appendPopout();
  const onClose = vi.fn();
  const host = document.createElement("div");
  document.body.append(host);
  const root = createRoot(host);
  try {
    act(() =>
      root.render(
        <Popover open onClose={onClose} trigger={<button type="button">open</button>} data-testid="panel">
          <div>panel body</div>
        </Popover>,
      ),
    );
    expect(document.querySelector('[data-testid="panel"]')).not.toBeNull();

    act(() => {
      doc.body.appendChild(host);
    });
    await act(async () => {});

    const panel = doc.querySelector('[data-testid="panel"]');
    expect(panel).not.toBeNull();
    expect(document.querySelector('[data-testid="panel"]')).toBeNull();

    fireEvent.mouseDown(doc.body);
    expect(onClose).toHaveBeenCalled();
  } finally {
    act(() => root.unmount());
    frame.remove();
    host.remove();
  }
});

// Escape belongs to the popover, not to whatever encloses it: an enclosing
// overlay must not also close, and no ancestor sees a press the popover
// consumed.
test("Escape closes the popover and stops there", () => {
  const onClose = vi.fn();
  const onDialogClose = vi.fn();
  const onAncestorKeyDown = vi.fn();
  render(
    <Dialog open onClose={onDialogClose} title="t">
      {/* biome-ignore lint/a11y/noStaticElementInteractions: test-only event-bubbling probe, not a rendered widget */}
      <div onKeyDown={onAncestorKeyDown}>
        <Popover open onClose={onClose} trigger={<button type="button">open</button>} data-testid="panel">
          <div>panel body</div>
        </Popover>
      </div>
    </Dialog>,
  );

  fireEvent.keyDown(screen.getByTestId("panel"), { key: "Escape" });

  expect(onClose).toHaveBeenCalledOnce();
  expect(onAncestorKeyDown).not.toHaveBeenCalled();
  expect(onDialogClose).not.toHaveBeenCalled();
});

test("popover, picker, Needs You list, and ActivityPeek width caps subtract Duo safe-area gutters while keeping desktop widths and in-bounds Popover placement", () => {
  const popoverCss = readModuleCss(import.meta.url, "popover.module.css");
  expect(popoverCss).toMatch(
    /\.panel\s*\{[^}]*max-width:\s*calc\(100dvw\s*-\s*var\(--home-safe-left,\s*0px\)\s*-\s*var\(--home-safe-right,\s*0px\)\s*-\s*var\(--space-4\)\);/,
  );
  const pickerCss = readModuleCss(import.meta.url, "../internal/pickerPanel.module.css");
  expect(pickerCss).toMatch(/\.popoverPanel\s*\{[^}]*width:\s*380px;/);
  expect(pickerCss).toMatch(
    /\.popoverPanel\s*\{[^}]*max-width:\s*calc\(100dvw\s*-\s*var\(--home-safe-left,\s*0px\)\s*-\s*var\(--home-safe-right,\s*0px\)\s*-\s*var\(--space-4\)\);/,
  );
  const needsYouCss = readModuleCss(import.meta.url, "../../panes/session/nextNeedsYou.module.css");
  expect(needsYouCss).toMatch(
    /\.list\s*\{[^}]*max-width:\s*min\(24rem,\s*calc\(100vw\s*-\s*var\(--home-safe-left,\s*0px\)\s*-\s*var\(--home-safe-right,\s*0px\)\s*-\s*var\(--space-4\)\s*\*\s*2\)\);/,
  );
  const zoomCss = readModuleCss(import.meta.url, "../../panes/zoom/zoom.module.css");
  expect(zoomCss).toMatch(
    /\.peek\s*\{[^}]*width:\s*min\(400px,\s*calc\(100vw\s*-\s*var\(--home-safe-left,\s*0px\)\s*-\s*var\(--home-safe-right,\s*0px\)\s*-\s*var\(--space-4\)\s*\*\s*2\)\);/,
  );

  vi.stubGlobal("innerWidth", 466);
  vi.stubGlobal("innerHeight", 678);
  const style = document.documentElement.style;
  try {
    // Right 84px gutter: usable column [0, 382], capped width 466 - 84 - 16 = 366.
    style.setProperty("--home-safe-right", "84px");
    const rightMount = render(
      <Popover open onClose={() => {}} trigger={<button type="button">model</button>} data-testid="picker">
        <div>catalog</div>
      </Popover>,
    );
    const rightPanel = screen.getByTestId("picker");
    const rightTrigger = screen.getByRole("button", { name: "model" }).parentElement as HTMLElement;
    vi.spyOn(rightTrigger, "getBoundingClientRect").mockReturnValue(new DOMRect(300, 120, 80, 32));
    Object.defineProperty(rightPanel, "offsetWidth", { configurable: true, value: 366 });
    Object.defineProperty(rightPanel, "offsetHeight", { configurable: true, value: 240 });
    rightMount.rerender(
      <Popover
        open
        closeOnScroll={false}
        onClose={() => {}}
        trigger={<button type="button">model</button>}
        data-testid="picker"
      >
        <div>catalog</div>
      </Popover>,
    );
    const rightLeft = Number.parseFloat(rightPanel.style.left);
    expect(rightLeft).toBeGreaterThanOrEqual(8);
    expect(rightLeft + 366).toBeLessThanOrEqual(382);
    rightMount.unmount();

    // Left 84px gutter: usable column [84, 466], capped width 366.
    style.removeProperty("--home-safe-right");
    style.setProperty("--home-safe-left", "84px");
    const leftMount = render(
      <Popover open onClose={() => {}} trigger={<button type="button">model</button>} data-testid="picker-left">
        <div>catalog</div>
      </Popover>,
    );
    const leftPanel = screen.getByTestId("picker-left");
    const leftTrigger = screen.getByRole("button", { name: "model" }).parentElement as HTMLElement;
    vi.spyOn(leftTrigger, "getBoundingClientRect").mockReturnValue(new DOMRect(90, 120, 80, 32));
    Object.defineProperty(leftPanel, "offsetWidth", { configurable: true, value: 366 });
    Object.defineProperty(leftPanel, "offsetHeight", { configurable: true, value: 240 });
    leftMount.rerender(
      <Popover
        open
        closeOnScroll={false}
        onClose={() => {}}
        trigger={<button type="button">model</button>}
        data-testid="picker-left"
      >
        <div>catalog</div>
      </Popover>,
    );
    const leftLeft = Number.parseFloat(leftPanel.style.left);
    expect(leftLeft).toBeGreaterThanOrEqual(84 + 8);
    expect(leftLeft + 366).toBeLessThanOrEqual(466);
    leftMount.unmount();
  } finally {
    style.removeProperty("--home-safe-left");
    style.removeProperty("--home-safe-right");
    vi.unstubAllGlobals();
  }
});
