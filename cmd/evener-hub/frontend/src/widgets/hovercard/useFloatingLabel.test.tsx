import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { StrictMode, useRef } from "react";
import { createPortal } from "react-dom";
import { createRoot } from "react-dom/client";
import { afterEach, expect, test, vi } from "vitest";
import { appendPopout } from "../internal/popoutTestUtils";
import { POINTER_CLICK_WINDOW_MS, SHOW_DELAY_MS, useFloatingLabel } from "./useFloatingLabel";

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

function advance(ms: number) {
  act(() => {
    vi.advanceTimersByTime(ms);
  });
}

function Harness({ measure = () => {} }: { measure?: () => void }) {
  const observe = useRef<HTMLSpanElement>(null);
  const { visible, wrapperRef, triggerProps } = useFloatingLabel({ measure, observe });

  return (
    <span ref={wrapperRef}>
      <button type="button" {...triggerProps}>
        Trigger
      </button>
      {visible && (
        <span ref={observe} data-testid="observed-label">
          Label
        </span>
      )}
    </span>
  );
}

function installResizeObserver() {
  const observe = vi.fn();
  const disconnect = vi.fn();
  let callback: ResizeObserverCallback | undefined;
  let instance: StubResizeObserver | undefined;

  class StubResizeObserver {
    constructor(nextCallback: ResizeObserverCallback) {
      callback = nextCallback;
      instance = this;
    }

    observe = observe;
    unobserve = vi.fn();
    disconnect = disconnect;
  }

  vi.stubGlobal("ResizeObserver", StubResizeObserver);

  return {
    observe,
    disconnect,
    fire() {
      if (!callback || !instance) throw new Error("ResizeObserver was not constructed");
      callback([], instance as unknown as ResizeObserver);
    },
  };
}

test("shows after 300ms and hides immediately", () => {
  vi.useFakeTimers();
  render(<Harness />);
  const trigger = screen.getByRole("button", { name: "Trigger" });

  fireEvent.mouseEnter(trigger);
  advance(299);
  expect(screen.queryByTestId("observed-label")).toBeNull();

  advance(1);
  expect(screen.getByTestId("observed-label")).toBeTruthy();

  fireEvent.mouseLeave(trigger);
  expect(screen.queryByTestId("observed-label")).toBeNull();
});

test("focus uses the same delay and blur hides immediately", () => {
  vi.useFakeTimers();
  render(<Harness />);
  const trigger = screen.getByRole("button", { name: "Trigger" });

  fireEvent.focus(trigger);
  advance(299);
  expect(screen.queryByTestId("observed-label")).toBeNull();

  advance(1);
  expect(screen.getByTestId("observed-label")).toBeTruthy();

  fireEvent.blur(trigger);
  expect(screen.queryByTestId("observed-label")).toBeNull();
});

test("blur cancels a pending focus show", () => {
  vi.useFakeTimers();
  render(<Harness />);
  const trigger = screen.getByRole("button", { name: "Trigger" });

  fireEvent.focus(trigger);
  advance(150);
  fireEvent.blur(trigger);
  advance(300);

  expect(screen.queryByTestId("observed-label")).toBeNull();
});

test("scroll cancels a pending show", () => {
  vi.useFakeTimers();
  render(<Harness />);
  const trigger = screen.getByRole("button", { name: "Trigger" });

  fireEvent.mouseEnter(trigger);
  advance(150);
  act(() => window.dispatchEvent(new Event("scroll")));
  advance(300);

  expect(screen.queryByTestId("observed-label")).toBeNull();
});

test("viewport resize cancels a pending show", () => {
  vi.useFakeTimers();
  render(<Harness />);
  const trigger = screen.getByRole("button", { name: "Trigger" });

  fireEvent.mouseEnter(trigger);
  advance(150);
  act(() => window.dispatchEvent(new Event("resize")));
  advance(300);

  expect(screen.queryByTestId("observed-label")).toBeNull();
});

test("scroll dismisses a visible label and cancels a re-armed show", () => {
  vi.useFakeTimers();
  render(<Harness />);
  const trigger = screen.getByRole("button", { name: "Trigger" });

  fireEvent.mouseEnter(trigger);
  advance(300);
  expect(screen.getByTestId("observed-label")).toBeTruthy();

  fireEvent.mouseEnter(trigger);
  act(() => window.dispatchEvent(new Event("scroll")));
  expect(screen.queryByTestId("observed-label")).toBeNull();

  advance(300);
  expect(screen.queryByTestId("observed-label")).toBeNull();
});

test("viewport resize dismisses a visible label", () => {
  vi.useFakeTimers();
  render(<Harness />);
  const trigger = screen.getByRole("button", { name: "Trigger" });

  fireEvent.mouseEnter(trigger);
  advance(300);
  expect(screen.getByTestId("observed-label")).toBeTruthy();

  act(() => window.dispatchEvent(new Event("resize")));
  expect(screen.queryByTestId("observed-label")).toBeNull();
});

// A hovercard in a Dockview popout lives in another window. The label's
// dismissal pair has to listen there: the opener's window never scrolls or
// resizes when that popout does.
test("a label mounted in a popout document dismisses on that window's scroll", () => {
  vi.useFakeTimers();
  const { frame, doc, win } = appendPopout();
  const view = render(createPortal(<Harness />, doc.body));
  try {
    const trigger = doc.querySelector("button");
    if (!trigger) throw new Error("popout trigger missing");
    fireEvent.mouseEnter(trigger);
    advance(SHOW_DELAY_MS);
    expect(doc.querySelector('[data-testid="observed-label"]')).not.toBeNull();

    act(() => win.dispatchEvent(new win.Event("scroll")));
    expect(doc.querySelector('[data-testid="observed-label"]')).toBeNull();
  } finally {
    view.unmount();
    frame.remove();
  }
});

test("unmount clears a pending show timer", () => {
  vi.useFakeTimers();
  const { unmount } = render(<Harness />);

  fireEvent.mouseEnter(screen.getByRole("button", { name: "Trigger" }));
  expect(vi.getTimerCount()).toBe(1);

  unmount();
  expect(vi.getTimerCount()).toBe(0);
});

test("observes the shown label, re-measures box changes, and disconnects on cleanup", () => {
  vi.useFakeTimers();
  const observer = installResizeObserver();
  const measure = vi.fn();
  const { unmount } = render(<Harness measure={measure} />);

  fireEvent.mouseEnter(screen.getByRole("button", { name: "Trigger" }));
  advance(300);
  const observedLabel = screen.getByTestId("observed-label");
  expect(observer.observe).toHaveBeenCalledWith(observedLabel);
  expect(measure).not.toHaveBeenCalled();

  act(() => observer.fire());
  expect(measure).toHaveBeenCalledTimes(1);

  unmount();
  expect(observer.disconnect).toHaveBeenCalledTimes(1);
});

// Counts live callback identities registered on a Document, keyed by event type
// and capture flag. The native methods still run, so the listeners counted are
// the ones actually installed. Two consumers with distinct callbacks count
// twice; one shared callback counts once. The pre-existing listeners present
// before the render are a baseline, subtracted from every reading.
function tallyDocumentListeners(target: Document) {
  const proto = EventTarget.prototype;
  const originalAdd = Object.getOwnPropertyDescriptor(proto, "addEventListener");
  const originalRemove = Object.getOwnPropertyDescriptor(proto, "removeEventListener");
  if (!originalAdd || !originalRemove) throw new Error("EventTarget.prototype has no own listener methods");
  const nativeAdd = originalAdd.value as EventTarget["addEventListener"];
  const nativeRemove = originalRemove.value as EventTarget["removeEventListener"];

  const live = new Map<string, Set<EventListenerOrEventListenerObject>>();
  const keyOf = (type: string, capture: boolean) => `${type}|${capture}`;
  const captureOf = (options?: boolean | AddEventListenerOptions) =>
    typeof options === "boolean" ? options : options?.capture === true;

  function trackedAdd(
    this: EventTarget,
    type: string,
    listener: EventListenerOrEventListenerObject | null,
    options?: boolean | AddEventListenerOptions,
  ) {
    if (this === target && listener !== null) {
      const key = keyOf(type, captureOf(options));
      let identities = live.get(key);
      if (!identities) {
        identities = new Set();
        live.set(key, identities);
      }
      identities.add(listener);
    }
    return nativeAdd.call(this, type, listener, options);
  }

  function trackedRemove(
    this: EventTarget,
    type: string,
    listener: EventListenerOrEventListenerObject | null,
    options?: boolean | AddEventListenerOptions,
  ) {
    if (this === target && listener !== null) {
      live.get(keyOf(type, captureOf(options)))?.delete(listener);
    }
    return nativeRemove.call(this, type, listener, options);
  }

  Object.defineProperty(proto, "addEventListener", { configurable: true, writable: true, value: trackedAdd });
  Object.defineProperty(proto, "removeEventListener", { configurable: true, writable: true, value: trackedRemove });

  const baseline = new Map<string, number>();
  for (const [key, identities] of live) baseline.set(key, identities.size);

  return {
    net(type: string, capture: boolean) {
      return (live.get(keyOf(type, capture))?.size ?? 0) - (baseline.get(keyOf(type, capture)) ?? 0);
    },
    restore() {
      Object.defineProperty(proto, "addEventListener", originalAdd);
      Object.defineProperty(proto, "removeEventListener", originalRemove);
    },
  };
}

const CONSUMER_IDS = Array.from({ length: 100 }, (_, index) => `consumer-${index}`);

function ConsumerSet({ count }: { count: number }) {
  const ids = CONSUMER_IDS.slice(0, count);
  return (
    <div>
      {ids.map((id) => (
        <Harness key={id} />
      ))}
    </div>
  );
}

function installTogglingMatchMedia(initialHoverless: boolean) {
  let hoverless = initialHoverless;
  vi.stubGlobal("matchMedia", (query: string) => ({
    matches: hoverless && query === "(hover: none)",
    media: query,
    onchange: null,
    addListener: () => {},
    removeListener: () => {},
    addEventListener: () => {},
    removeEventListener: () => {},
    dispatchEvent: () => false,
  }));
  return {
    set(next: boolean) {
      hoverless = next;
    },
  };
}

test("shares pointer tracking across any number of mounted consumers", () => {
  const tally = tallyDocumentListeners(document);
  try {
    for (const count of [1, 10, 100]) {
      const view = render(<ConsumerSet count={count} />);
      expect(tally.net("pointerdown", true)).toBe(1);
      expect(tally.net("pointerup", true)).toBe(1);
      expect(tally.net("pointercancel", true)).toBe(1);
      expect(tally.net("pointermove", true)).toBe(1);
      expect(tally.net("visibilitychange", true)).toBe(1);

      view.unmount();
      expect(tally.net("pointerdown", true)).toBe(0);
      expect(tally.net("pointerup", true)).toBe(0);
      expect(tally.net("pointercancel", true)).toBe(0);
      expect(tally.net("pointermove", true)).toBe(0);
      expect(tally.net("visibilitychange", true)).toBe(0);
    }
  } finally {
    tally.restore();
  }
});

test("keeps one listener through partial unmount and starts clean on remount", () => {
  vi.useFakeTimers();
  const tally = tallyDocumentListeners(document);
  try {
    const view = render(<ConsumerSet count={3} />);
    expect(tally.net("pointerdown", true)).toBe(1);

    view.rerender(<ConsumerSet count={2} />);
    expect(tally.net("pointerdown", true)).toBe(1);
    view.rerender(<ConsumerSet count={1} />);
    expect(tally.net("pointerdown", true)).toBe(1);
    view.rerender(<ConsumerSet count={0} />);
    expect(tally.net("pointerdown", true)).toBe(0);
    expect(tally.net("pointerup", true)).toBe(0);
    expect(tally.net("pointercancel", true)).toBe(0);

    // Remounting starts a fresh owner, and keyboard focus still reveals.
    view.rerender(<ConsumerSet count={1} />);
    expect(tally.net("pointerdown", true)).toBe(1);
    fireEvent.focus(screen.getByRole("button", { name: "Trigger" }));
    advance(SHOW_DELAY_MS);
    expect(screen.getByTestId("observed-label")).toBeTruthy();
  } finally {
    tally.restore();
  }
});

test("a StrictMode remount settles on one shared owner", () => {
  const tally = tallyDocumentListeners(document);
  try {
    const view = render(
      <StrictMode>
        <ConsumerSet count={2} />
      </StrictMode>,
    );
    expect(tally.net("pointerdown", true)).toBe(1);
    expect(tally.net("pointerup", true)).toBe(1);
    expect(tally.net("pointercancel", true)).toBe(1);
    expect(tally.net("pointermove", true)).toBe(1);
    expect(tally.net("visibilitychange", true)).toBe(1);

    view.unmount();
    expect(tally.net("pointerdown", true)).toBe(0);
    expect(tally.net("pointerup", true)).toBe(0);
    expect(tally.net("pointercancel", true)).toBe(0);
    expect(tally.net("pointermove", true)).toBe(0);
    expect(tally.net("visibilitychange", true)).toBe(0);
  } finally {
    tally.restore();
  }
});

test("pointer-focus suppression follows the current hoverless mode while keyboard focus still reveals", () => {
  vi.useFakeTimers();
  vi.setSystemTime(1_000_000);
  const media = installTogglingMatchMedia(true);
  render(<Harness />);
  const trigger = screen.getByRole("button", { name: "Trigger" });

  // Hoverless: the focus a press takes reveals nothing.
  fireEvent.pointerDown(trigger, { pointerId: 1, button: 0 });
  fireEvent.focus(trigger);
  advance(SHOW_DELAY_MS);
  expect(screen.queryByTestId("observed-label")).toBeNull();

  // Hoverless keyboard focus, with no pointer in flight and none recent, reveals.
  fireEvent.pointerUp(trigger, { pointerId: 1 });
  advance(POINTER_CLICK_WINDOW_MS + 1);
  fireEvent.focus(trigger);
  advance(SHOW_DELAY_MS);
  expect(screen.getByTestId("observed-label")).toBeTruthy();

  // Hover-capable: the same press-then-focus reveals.
  media.set(false);
  fireEvent.blur(trigger);
  fireEvent.pointerDown(trigger, { pointerId: 2, button: 0 });
  fireEvent.focus(trigger);
  advance(SHOW_DELAY_MS);
  expect(screen.getByTestId("observed-label")).toBeTruthy();
});

test("a press whose release never arrives stops suppressing hoverless keyboard focus", () => {
  vi.useFakeTimers();
  vi.setSystemTime(1_000_000);
  installTogglingMatchMedia(true);
  render(<Harness />);
  const trigger = screen.getByRole("button", { name: "Trigger" });

  // The browser never delivers pointerup or pointercancel for this press.
  fireEvent.pointerDown(trigger, { pointerId: 7, button: 0 });
  fireEvent.focus(trigger);
  advance(SHOW_DELAY_MS);
  expect(screen.queryByTestId("observed-label")).toBeNull();

  // Long after the press, keyboard focus is the keyboard's, not the press's.
  fireEvent.blur(trigger);
  advance(60_000);
  fireEvent.focus(trigger);
  advance(SHOW_DELAY_MS);
  expect(screen.getByTestId("observed-label")).toBeTruthy();
});

// The resize observer belongs to the window of the element it watches: the
// opener's constructor cannot observe a popout's node, and delivery would
// follow the opener's lifecycle.
test("a label moved into a popout observes through that window's ResizeObserver", async () => {
  vi.useFakeTimers();
  const { frame, doc, win } = appendPopout();
  const observe = vi.fn();
  class WindowResizeObserver {
    observe = observe;
    disconnect = vi.fn();
  }
  Object.defineProperty(win, "ResizeObserver", { configurable: true, value: WindowResizeObserver });
  const measure = vi.fn();
  const host = document.createElement("div");
  document.body.append(host);
  const root = createRoot(host);
  try {
    act(() => root.render(<Harness measure={measure} />));
    const trigger = host.querySelector("button");
    if (!trigger) throw new Error("trigger missing");
    fireEvent.mouseEnter(trigger);
    advance(SHOW_DELAY_MS);
    expect(observe).not.toHaveBeenCalled();

    act(() => {
      doc.body.appendChild(host);
    });
    await act(async () => {});

    expect(observe).toHaveBeenCalledTimes(1);
  } finally {
    act(() => root.unmount());
    frame.remove();
    host.remove();
  }
});

function WrapperWithNestedModal() {
  const observe = useRef<HTMLSpanElement>(null);
  const { visible, wrapperRef, triggerProps } = useFloatingLabel({ measure: () => {}, observe });

  return (
    <span ref={wrapperRef} {...triggerProps}>
      <button type="button">Trigger</button>
      <div role="dialog" aria-modal="true">
        <input type="text" aria-label="Nested input" />
      </div>
      {visible && (
        <span ref={observe} data-testid="observed-label">
          Label
        </span>
      )}
    </span>
  );
}

test("wrapper focus and blur ignore and dismiss for a modal nested inside the wrapper", () => {
  vi.useFakeTimers();
  render(<WrapperWithNestedModal />);
  const trigger = screen.getByRole("button", { name: "Trigger" });
  const modalInput = screen.getByRole("textbox", { name: "Nested input" });

  // Focusing directly inside the nested modal never opens the label.
  act(() => modalInput.focus());
  advance(SHOW_DELAY_MS);
  expect(screen.queryByTestId("observed-label")).toBeNull();

  // Moving focus from the nested modal back to the trigger reveals the label.
  act(() => trigger.focus());
  advance(SHOW_DELAY_MS);
  expect(screen.getByTestId("observed-label")).toBeTruthy();

  // Moving focus from the trigger into the nested modal dismisses immediately.
  act(() => modalInput.focus());
  expect(screen.queryByTestId("observed-label")).toBeNull();
  advance(SHOW_DELAY_MS);
  expect(screen.queryByTestId("observed-label")).toBeNull();

  // Moving focus into the nested modal while hovered also dismisses immediately.
  act(() => modalInput.blur());
  fireEvent.mouseEnter(trigger);
  advance(SHOW_DELAY_MS);
  expect(screen.getByTestId("observed-label")).toBeTruthy();
  act(() => modalInput.focus());
  expect(screen.queryByTestId("observed-label")).toBeNull();
  fireEvent.mouseEnter(trigger);
  advance(SHOW_DELAY_MS);
  expect(screen.queryByTestId("observed-label")).toBeNull();
});

test("a nested modal inside a popout focusTarget suppresses and dismisses the label across realms", () => {
  const { frame, doc } = appendPopout();
  function PopoutHarness() {
    const observe = useRef<HTMLSpanElement>(null);
    const rowRef = useRef<HTMLDivElement>(null);
    const { visible, wrapperRef, triggerProps } = useFloatingLabel({
      measure: () => {},
      observe,
      focusTarget: () => rowRef.current,
    });
    return (
      <div ref={rowRef} role="treeitem" tabIndex={0} data-testid="popout-row">
        <span ref={wrapperRef} {...triggerProps}>
          <button type="button">Trigger</button>
        </span>
        <div role="dialog" aria-modal="true">
          <input type="text" aria-label="Popout modal field" />
        </div>
        {visible && (
          <span ref={observe} data-testid="observed-label">
            Label
          </span>
        )}
      </div>
    );
  }
  const view = render(createPortal(<PopoutHarness />, doc.body));
  try {
    const row = doc.querySelector<HTMLElement>('[data-testid="popout-row"]');
    const modalInput = doc.querySelector<HTMLElement>("input");
    if (!row || !modalInput) throw new Error("popout elements missing");

    act(() => row.focus());
    expect(doc.querySelector('[data-testid="observed-label"]')).not.toBeNull();

    act(() => modalInput.focus());
    expect(doc.querySelector('[data-testid="observed-label"]')).toBeNull();
  } finally {
    view.unmount();
    frame.remove();
  }
});
