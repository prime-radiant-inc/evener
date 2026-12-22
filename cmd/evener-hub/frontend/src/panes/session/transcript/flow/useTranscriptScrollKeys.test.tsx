// Tests for useTranscriptScrollKeys (webui-keybindings-p3 Task 1): the
// session transcript's keyboard scroll seam. Each mounted Session pane
// registers its own transcript.* handlers against the shared keybindings
// registry; the multi-instance rule (a handler returns false when its pane
// is not workspaceStore.focusedPaneId) is the SelectionQuote clobber class
// from Phase 2a, pinned here with a two-pane test. Chord dispatch goes
// through the REAL dispatcher/defaults (installKeybindings) so these tests
// also pin the Alt+Arrow chords themselves, the editable-target suppression,
// and mobile inertness (rail.toggle's no-registration pattern).
import { ACTIONS, DEFAULT_BINDINGS } from "@evener/appwire-client";
import { act, cleanup, fireEvent, renderHook, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { keybindingsRegistry } from "../../../../keybindings/appRegistry";
import { installKeybindings } from "../../../../shell/installKeybindings";
import { MOBILE_QUERY, resetMobileViewportForTests } from "../../../../shell/useIsMobile";
import { resetWorkspaceStoreForTests, workspaceStore } from "../../../../shell/workspace";
import type { VirtualListHandle } from "../../../../widgets/virtuallist";
import { mountReaderScene } from "../transcriptReaderTestUtils";
import {
  TRANSCRIPT_LINE_SCROLL_PX,
  TRANSCRIPT_PAGE_SCROLL_RATIO,
  useTranscriptScrollKeys,
} from "./useTranscriptScrollKeys";

function keydown(init: KeyboardEventInit): KeyboardEvent {
  return new KeyboardEvent("keydown", { bubbles: true, cancelable: true, ...init });
}

// A VirtualListHandle double whose scroll element is a real (layout-free)
// jsdom div: scrollTop assignment sticks in jsdom, and clientHeight is
// defined explicitly (500px) so the page-scroll step has geometry to read.
function renderPaneKeys(
  paneId: string,
  { mounted = true, pageAtBoundary }: { mounted?: boolean; pageAtBoundary?: (direction: -1 | 1) => void } = {},
) {
  const el = document.createElement("div");
  Object.defineProperty(el, "clientHeight", { value: 500, configurable: true });
  document.body.appendChild(el);
  const scrollToIndex = vi.fn();
  const listRef = {
    current: {
      scrollToIndex,
      getScrollElement: () => (mounted ? el : null),
      isLayoutCurrent: () => mounted,
      getVisibleRange: () => null,
    } as VirtualListHandle,
  };
  const jumpToBottom = vi.fn();
  // Records the offset AT THE MOMENT the marker is called. The marker fires
  // just after the write now (it turns on whether the write moved anything), so
  // what this pins is that it still runs in the SAME task as its write: each
  // entry is the offset that write produced, not the one before it and not a
  // later frame's.
  const markedAt: number[] = [];
  const markGesture = vi.fn(() => {
    markedAt.push(el.scrollTop);
  });
  const markReaderScrolledUp = vi.fn();
  const hook = renderHook(() =>
    useTranscriptScrollKeys({ paneId, listRef, jumpToBottom, markGesture, markReaderScrolledUp, pageAtBoundary }),
  );
  return { el, scrollToIndex, jumpToBottom, markGesture, markReaderScrolledUp, markedAt, unmount: hook.unmount };
}

// jsdom's scrollTop is an unclamped slot, so a chord that a real browser would
// refuse (scrolling down at the bottom) still "moves" it. These tests need the
// browser's own clamp to exist, since the gesture marker now turns on whether
// the write moved anything.
function clampScrollTop(el: HTMLElement, scrollHeight: number): void {
  let value = 0;
  Object.defineProperty(el, "scrollHeight", { value: scrollHeight, configurable: true });
  Object.defineProperty(el, "scrollTop", {
    configurable: true,
    get: () => value,
    set: (next: number) => {
      value = Math.max(0, Math.min(next, scrollHeight - el.clientHeight));
    },
  });
}

beforeEach(() => {
  resetWorkspaceStoreForTests();
  installKeybindings();
});

afterEach(() => {
  cleanup();
  document.body.innerHTML = "";
  vi.unstubAllGlobals();
  resetMobileViewportForTests();
});

test.each(["top", "live"] as const)("actual %s command supersedes held semantic reflow", async (command) => {
  const scene = mountReaderScene(`command-${command}`);
  try {
    await scene.start();
    await scene.holdReflow();
    await act(async () => {
      if (command === "top") document.body.dispatchEvent(keydown({ key: "Home", altKey: true }));
      else fireEvent.click(screen.getByRole("button", { name: "Jump to live" }));
    });
    await act(async () => scene.external.notify());
    await act(async () => scene.frames.release());
    expect(scene.port().scrollTop).toBe(command === "top" ? 0 : 1300);
  } finally {
    scene.dispose();
  }
});

test("genuine focused page and line keys admit the actual backward pair before held shrink", async () => {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
  const scene = mountReaderScene("signed-key");
  try {
    await scene.start();
    // Two genuine 360px pages and two 40px lines land at the literal 100px.
    // The DOM before value is never replaced by a displaced virtual offset.
    await scene.holdReflow();
    await act(async () => {
      for (let index = 0; index < 2; index += 1)
        document.body.dispatchEvent(keydown({ key: "ArrowUp", altKey: true, shiftKey: true }));
      for (let index = 0; index < 2; index += 1) document.body.dispatchEvent(keydown({ key: "ArrowUp", altKey: true }));
    });
    expect(scene.port().scrollTop).toBe(100);
    await act(async () => scene.frames.release());
    await act(async () => vi.runOnlyPendingTimers());
    await act(async () => scene.external.notify());
    await act(async () => scene.frames.release());
    expect(scene.port().scrollTop).toBe(100);
    expect(scene.capture()).toMatchObject({ anchorId: "current-entry", anchorOffset: -100 });
  } finally {
    scene.dispose();
    vi.useRealTimers();
  }
});

test("edge-only focused key leaves older width restoration admitted", async () => {
  const scene = mountReaderScene("edge-key");
  try {
    await scene.start(0);
    const revision = scene.view.positioningRevision;
    await scene.holdReflow();
    await act(async () => document.body.dispatchEvent(keydown({ key: "ArrowUp", altKey: true })));
    await act(async () => scene.external.notify());
    expect(scene.view.positioningRevision).toBe(revision);
    expect(scene.port().scrollTop).toBe(0);
  } finally {
    scene.dispose();
  }
});

test("Alt+ArrowDown scrolls only the focused pane's transcript (two-pane multi-instance pin)", () => {
  const a = renderPaneKeys("pane_a");
  const b = renderPaneKeys("pane_b");
  workspaceStore.setState({ focusedPaneId: "pane_a" });

  window.dispatchEvent(keydown({ key: "ArrowDown", code: "ArrowDown", altKey: true }));
  expect(a.el.scrollTop).toBe(TRANSCRIPT_LINE_SCROLL_PX);
  expect(b.el.scrollTop).toBe(0);

  workspaceStore.setState({ focusedPaneId: "pane_b" });
  window.dispatchEvent(keydown({ key: "ArrowDown", code: "ArrowDown", altKey: true }));
  expect(a.el.scrollTop).toBe(TRANSCRIPT_LINE_SCROLL_PX);
  expect(b.el.scrollTop).toBe(TRANSCRIPT_LINE_SCROLL_PX);
});

test("Alt+ArrowUp scrolls the focused transcript up one line step", () => {
  const a = renderPaneKeys("pane_a");
  workspaceStore.setState({ focusedPaneId: "pane_a" });
  a.el.scrollTop = 100;

  window.dispatchEvent(keydown({ key: "ArrowUp", code: "ArrowUp", altKey: true }));
  expect(a.el.scrollTop).toBe(100 - TRANSCRIPT_LINE_SCROLL_PX);
});

test("Alt+Shift+ArrowDown/Up page the focused transcript by ~0.9 of the viewport", () => {
  const a = renderPaneKeys("pane_a");
  workspaceStore.setState({ focusedPaneId: "pane_a" });

  window.dispatchEvent(keydown({ key: "ArrowDown", code: "ArrowDown", altKey: true, shiftKey: true }));
  expect(a.el.scrollTop).toBe(450);

  window.dispatchEvent(keydown({ key: "ArrowUp", code: "ArrowUp", altKey: true, shiftKey: true }));
  expect(a.el.scrollTop).toBe(0);
});

test("the Alt+Shift page chords do NOT also fire the plain line-scroll bindings", () => {
  const a = renderPaneKeys("pane_a");
  workspaceStore.setState({ focusedPaneId: "pane_a" });

  window.dispatchEvent(keydown({ key: "ArrowDown", code: "ArrowDown", altKey: true, shiftKey: true }));
  // Exactly the page step, not page+line (the line binding requires Shift to
  // be absent).
  expect(a.el.scrollTop).toBe(450);
});

test("Alt+Arrow scroll chords are suppressed from editable targets", () => {
  const a = renderPaneKeys("pane_a");
  workspaceStore.setState({ focusedPaneId: "pane_a" });
  const input = document.createElement("input");
  document.body.appendChild(input);

  input.dispatchEvent(keydown({ key: "ArrowDown", code: "ArrowDown", altKey: true }));
  expect(a.el.scrollTop).toBe(0);

  window.dispatchEvent(keydown({ key: "ArrowDown", code: "ArrowDown", altKey: true }));
  expect(a.el.scrollTop).toBe(TRANSCRIPT_LINE_SCROLL_PX);
});

test("a keydown no pane accepts is not preventDefaulted (unfocused panes decline, unmounted lists decline)", () => {
  const a = renderPaneKeys("pane_a");
  // pane_b registers handlers too, but its VirtualList has no scroll element.
  renderPaneKeys("pane_b", { mounted: false });
  // Nobody focused: both handlers decline.
  const unfocused = keydown({ key: "ArrowDown", code: "ArrowDown", altKey: true });
  window.dispatchEvent(unfocused);
  expect(unfocused.defaultPrevented).toBe(false);
  expect(a.el.scrollTop).toBe(0);

  // Focused but the transcript's VirtualList has not mounted a scroll
  // element yet (a dormant session renders EmptyTranscript, no list).
  workspaceStore.setState({ focusedPaneId: "pane_b" });
  const unmounted = keydown({ key: "ArrowDown", code: "ArrowDown", altKey: true });
  window.dispatchEvent(unmounted);
  expect(unmounted.defaultPrevented).toBe(false);
});

test("unmounting a pane unregisters only that pane's handlers", () => {
  const a = renderPaneKeys("pane_a");
  const b = renderPaneKeys("pane_b");
  workspaceStore.setState({ focusedPaneId: "pane_b" });
  b.unmount();

  const event = keydown({ key: "ArrowDown", code: "ArrowDown", altKey: true });
  window.dispatchEvent(event);
  expect(event.defaultPrevented).toBe(false);
  expect(a.el.scrollTop).toBe(0);

  workspaceStore.setState({ focusedPaneId: "pane_a" });
  window.dispatchEvent(keydown({ key: "ArrowDown", code: "ArrowDown", altKey: true }));
  expect(a.el.scrollTop).toBe(TRANSCRIPT_LINE_SCROLL_PX);
});

// Phase 4a assigned the default chords (the p4 plan's Design decision 2):
// Alt+Home/Alt+End complete the Alt-arrow scroll family, same plain policy.
test("transcript.scrollTop/scrollBottom default to Alt+Home/Alt+End", () => {
  expect(DEFAULT_BINDINGS.find((b) => b.actionId === ACTIONS.transcriptScrollTop)?.chord).toBe("Alt+Home");
  expect(DEFAULT_BINDINGS.find((b) => b.actionId === ACTIONS.transcriptScrollBottom)?.chord).toBe("Alt+End");
});

test("Alt+Home/Alt+End drive the focused pane's virtualizer (the real default chords)", () => {
  const a = renderPaneKeys("pane_a");
  const b = renderPaneKeys("pane_b");
  workspaceStore.setState({ focusedPaneId: "pane_a" });

  window.dispatchEvent(keydown({ key: "Home", code: "Home", altKey: true }));
  expect(a.scrollToIndex).toHaveBeenCalledWith(0, { align: "start" });
  expect(b.scrollToIndex).not.toHaveBeenCalled();

  window.dispatchEvent(keydown({ key: "End", code: "End", altKey: true }));
  expect(a.jumpToBottom).toHaveBeenCalledOnce();
  expect(b.jumpToBottom).not.toHaveBeenCalled();
});

test("Alt+Home/Alt+End are suppressed from editable targets (Home/End keep their caret meaning)", () => {
  const a = renderPaneKeys("pane_a");
  workspaceStore.setState({ focusedPaneId: "pane_a" });
  const input = document.createElement("input");
  document.body.appendChild(input);

  input.dispatchEvent(keydown({ key: "Home", code: "Home", altKey: true }));
  input.dispatchEvent(keydown({ key: "End", code: "End", altKey: true }));
  expect(a.scrollToIndex).not.toHaveBeenCalled();
  expect(a.jumpToBottom).not.toHaveBeenCalled();
});

// jsdom has no matchMedia at all (useIsMobile.test.ts's header documents the
// probe); a matching stub puts every useIsMobile consumer on mobile.
function installMobileViewport(): void {
  vi.stubGlobal(
    "matchMedia",
    vi.fn((media: string) => ({
      media,
      matches: media === MOBILE_QUERY,
      addEventListener: () => {},
      removeEventListener: () => {},
    })),
  );
}

test("mobile: no transcript scroll handlers register at all (the rail.toggle inertness pattern)", () => {
  installMobileViewport();
  const a = renderPaneKeys("pane_a");
  workspaceStore.setState({ focusedPaneId: "pane_a" });

  expect(keybindingsRegistry.getState().actions.get(ACTIONS.transcriptLineDown)).toBeUndefined();
  const event = keydown({ key: "ArrowDown", code: "ArrowDown", altKey: true });
  window.dispatchEvent(event);
  expect(a.el.scrollTop).toBe(0);
  expect(event.defaultPrevented).toBe(false);
});

// useTranscriptScroll's bottom-hold correction refuses to re-pin a transcript
// while the reader is gesturing at it. These chords scroll by writing scrollTop
// straight to the element, dispatched from `window` - a listener on the scroll
// port never sees them (roborev medium 1 on f998582) - so they announce
// themselves through the marker instead.
test("the line and page scroll chords mark a reader gesture when the write moves the port", () => {
  const a = renderPaneKeys("pane_a");
  workspaceStore.setState({ focusedPaneId: "pane_a" });
  clampScrollTop(a.el, 4000);
  a.el.scrollTop = 500;

  document.body.dispatchEvent(keydown({ key: "ArrowUp", altKey: true }));

  const afterLine = 500 - TRANSCRIPT_LINE_SCROLL_PX;
  expect(a.el.scrollTop).toBe(afterLine);
  expect(a.markedAt).toEqual([afterLine]);

  document.body.dispatchEvent(keydown({ key: "ArrowUp", altKey: true, shiftKey: true }));

  const afterPage = afterLine - 500 * TRANSCRIPT_PAGE_SCROLL_RATIO;
  expect(a.el.scrollTop).toBe(afterPage);
  expect(a.markedAt).toEqual([afterLine, afterPage]);
});

// roborev medium on fb07321. scrollTop assignments clamp, so a chord aimed past
// an edge writes nothing - and marking a gesture there vetoes a late measurement
// correction landing in the same frame, which (a veto records the reader as away
// from the bottom) disarms the re-pin until they return to the bottom.
test.each([
  ["Alt+ArrowDown", { key: "ArrowDown", altKey: true }],
  ["Alt+Shift+ArrowDown", { key: "ArrowDown", altKey: true, shiftKey: true }],
])("%s at the bottom writes nothing and marks no gesture", (_label, chord) => {
  const a = renderPaneKeys("pane_a");
  workspaceStore.setState({ focusedPaneId: "pane_a" });
  clampScrollTop(a.el, 2000);
  a.el.scrollTop = 4000; // clamped to the true bottom, 2000 - 500
  expect(a.el.scrollTop).toBe(1500);

  document.body.dispatchEvent(keydown(chord));

  expect(a.el.scrollTop).toBe(1500);
  expect(a.markGesture).not.toHaveBeenCalled();
});

test.each([
  ["Alt+ArrowUp", { key: "ArrowUp", altKey: true }],
  ["Alt+Shift+ArrowUp", { key: "ArrowUp", altKey: true, shiftKey: true }],
])("%s at the top writes nothing and marks no gesture", (_label, chord) => {
  const a = renderPaneKeys("pane_a");
  workspaceStore.setState({ focusedPaneId: "pane_a" });
  clampScrollTop(a.el, 2000);
  a.el.scrollTop = 0;

  document.body.dispatchEvent(keydown(chord));

  expect(a.el.scrollTop).toBe(0);
  expect(a.markGesture).not.toHaveBeenCalled();
});

test("a chord an unfocused pane declines marks no gesture on it", () => {
  // The marker must not fire for a pane that did not scroll: a false gesture
  // vetoes a legitimate bottom correction, and that veto is not recoverable
  // until the reader returns to the bottom.
  const a = renderPaneKeys("pane_a");
  const b = renderPaneKeys("pane_b");
  workspaceStore.setState({ focusedPaneId: "pane_a" });

  document.body.dispatchEvent(keydown({ key: "ArrowUp", altKey: true }));

  expect(a.markGesture).toHaveBeenCalledTimes(1);
  expect(b.markGesture).not.toHaveBeenCalled();
});

// The lookahead gate reads the reader's direction from the scroll port's own
// listener, which never sees these chords: they are dispatched from `window`
// and write scrollTop directly. Each chord that moves UP therefore reports the
// direction itself - and a chord that moves DOWN does not, since it is not
// reading back into history.
test("the scroll-up chords report the reader's direction to the lookahead gate", () => {
  const a = renderPaneKeys("pane_a");
  workspaceStore.setState({ focusedPaneId: "pane_a" });
  a.el.scrollTop = 1000;

  window.dispatchEvent(keydown({ key: "ArrowUp", code: "ArrowUp", altKey: true }));
  expect(a.markReaderScrolledUp).toHaveBeenCalledTimes(1);

  window.dispatchEvent(keydown({ key: "ArrowUp", code: "ArrowUp", altKey: true, shiftKey: true }));
  expect(a.markReaderScrolledUp).toHaveBeenCalledTimes(2);

  window.dispatchEvent(keydown({ key: "Home", code: "Home", altKey: true }));
  expect(a.markReaderScrolledUp).toHaveBeenCalledTimes(3);
  expect(a.scrollToIndex).toHaveBeenCalledWith(0, { align: "start" });

  window.dispatchEvent(keydown({ key: "ArrowDown", code: "ArrowDown", altKey: true }));
  expect(a.markReaderScrolledUp).toHaveBeenCalledTimes(3);
});

test("an unfocused pane's up-chord reports nothing", () => {
  const a = renderPaneKeys("pane_a");
  const b = renderPaneKeys("pane_b");
  workspaceStore.setState({ focusedPaneId: "pane_b" });
  a.el.scrollTop = 1000;

  window.dispatchEvent(keydown({ key: "ArrowUp", code: "ArrowUp", altKey: true }));

  expect(a.markReaderScrolledUp).not.toHaveBeenCalled();
  expect(b.markReaderScrolledUp).toHaveBeenCalledTimes(1);
});

// A port already at its top cannot move, so the chord's write is clamped away
// and no scroll event can carry the reader's demand for history. The chord
// forwards that demand through the same guarded older-page request wheel and
// touch input use.
test.each([
  ["Alt+ArrowUp", { key: "ArrowUp", code: "ArrowUp", altKey: true }],
  ["Alt+Shift+ArrowUp", { key: "ArrowUp", code: "ArrowUp", altKey: true, shiftKey: true }],
  ["Alt+Home", { key: "Home", code: "Home", altKey: true }],
])("%s at the top requests the older page", (_label, chord) => {
  const pageAtBoundary = vi.fn();
  const a = renderPaneKeys("pane_a", { pageAtBoundary });
  workspaceStore.setState({ focusedPaneId: "pane_a" });
  clampScrollTop(a.el, 2000);
  a.el.scrollTop = 0;

  document.body.dispatchEvent(keydown(chord));

  expect(pageAtBoundary.mock.calls).toEqual([[-1]]);
  expect(a.el.scrollTop).toBe(0);
});

test("up-chords below the top scroll without requesting the older page", () => {
  const pageAtBoundary = vi.fn();
  const a = renderPaneKeys("pane_a", { pageAtBoundary });
  workspaceStore.setState({ focusedPaneId: "pane_a" });
  a.el.scrollTop = 1000;

  document.body.dispatchEvent(keydown({ key: "ArrowUp", code: "ArrowUp", altKey: true }));
  document.body.dispatchEvent(keydown({ key: "ArrowUp", code: "ArrowUp", altKey: true, shiftKey: true }));
  document.body.dispatchEvent(keydown({ key: "Home", code: "Home", altKey: true }));

  expect(pageAtBoundary).not.toHaveBeenCalled();
});

test("a Find landing at the top does not page, and Alt+ArrowUp there does", async () => {
  const loadOlder = vi.fn(async () => {});
  const scene = mountReaderScene("find-landing-top", undefined, undefined, loadOlder);
  try {
    // The reader's own upward wheel at 900 is not a top-boundary request.
    await scene.start();
    const requestedBeforeLanding = loadOlder.mock.calls.length;
    await act(async () => scene.flow().jumpToRow(0));
    await act(async () => scene.external.notify());
    expect(scene.port().scrollTop).toBe(0);
    expect(loadOlder).toHaveBeenCalledTimes(requestedBeforeLanding);

    await act(async () => {
      document.body.dispatchEvent(keydown({ key: "ArrowUp", code: "ArrowUp", altKey: true }));
    });
    expect(loadOlder).toHaveBeenCalledTimes(requestedBeforeLanding + 1);
  } finally {
    scene.dispose();
  }
});
