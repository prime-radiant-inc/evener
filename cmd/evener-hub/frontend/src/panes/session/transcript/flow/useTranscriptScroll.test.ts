import type { ThreadModel, TurnModel } from "@evener/appwire-client";
import { act, cleanup, fireEvent, render, renderHook, screen } from "@testing-library/react";
import { createElement, createRef } from "react";
import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import { RecordingResizeObserver } from "../../../../resizeObserverTestUtils";
import { conversationPaneLifetime } from "../../../../shell/paneLifetime";
import { resetThreadsStoreForTests, threadsStore } from "../../../../stores/threads";
import { type CommittedVirtualListLayout, VirtualList, type VirtualListHandle } from "../../../../widgets/virtuallist";
import { mountReaderScene } from "../transcriptReaderTestUtils";
import { installTranscriptGeometry } from "../transcriptReadingGeometryTestUtils";
import { retainedTranscriptReadView } from "../transcriptReadView";
import type { ScrollMetrics } from "./scrollMetrics";
import {
  definePort,
  item,
  makeListHandle,
  makeMeasure,
  model,
  mountScroll,
  nestedScroller,
  turn,
} from "./transcriptScrollTestUtils";
import {
  type CapturedTranscriptView,
  resetTranscriptViewRegistryForTests,
  transitionTranscriptViews,
} from "./transcriptViewRegistry";
import { useTranscriptScroll } from "./useTranscriptScroll";
import { useTranscriptViewRegistration } from "./useTranscriptViewRegistration";
import {
  captureElementView,
  captureTopAnchor,
  captureTranscriptFocus,
  restoreTopAnchor,
  type ViewAnchorPosition,
} from "./viewAnchor";

// A genuine reader wheel that moves the transcript UP, and the scroll event it
// produces: the hook's real wheel handler records the gesture's starting offset
// from the port's own scrollTop, so the bare element moves alongside the
// injected measurement. This is what arms the authorized-lookahead latch.
function wheelUpAndScroll(
  el: HTMLDivElement,
  set: (next: Partial<ScrollMetrics>) => void,
  from: number,
  to: number,
): void {
  set({ scrollTop: from });
  el.scrollTop = from;
  act(() => {
    el.dispatchEvent(new WheelEvent("wheel", { deltaY: -100, bubbles: true }));
  });
  set({ scrollTop: to });
  el.scrollTop = to;
  act(() => {
    el.dispatchEvent(new Event("scroll"));
  });
}

// Drives the store's opening state the way openEntryTranscriptFixture does:
// through a published store update, never by repairing the DOM from the test.
function setLocalOpening(ref: string, pending: boolean): void {
  threadsStore.setState((state) => {
    const localOpenings = new Map(state.localOpenings);
    if (pending) localOpenings.set(ref, 1);
    else localOpenings.delete(ref);
    return { localOpenings };
  });
}

// jsdom implements no TouchEvent constructor, so a touch is a plain Event
// carrying the one field the hook reads.
function touchEvent(type: string, clientY: number): Event {
  const event = new Event(type, { bubbles: true });
  Object.defineProperty(event, "touches", { value: [{ clientY }] });
  return event;
}

function pointerEvent(type: string, init: PointerEventInit): PointerEvent {
  return new PointerEvent(type, { bubbles: true, ...init });
}

// A mouse drag's events, the shape the pointer path is meant to track.
const MOUSE_DOWN: PointerEventInit = { pointerType: "mouse", button: 0, buttons: 1, isPrimary: true };
const MOUSE_DRAG: PointerEventInit = { pointerType: "mouse", button: -1, buttons: 1, isPrimary: true };

// Native middle-button autoscroll: press, then the port scrolls continuously.
const MIDDLE_DOWN: PointerEventInit = { pointerType: "mouse", button: 1, buttons: 4, isPrimary: true };
const MIDDLE_DRAG: PointerEventInit = { pointerType: "mouse", button: -1, buttons: 4, isPrimary: true };

const AT_BOTTOM: ScrollMetrics = { scrollTop: 950, scrollHeight: 1000, clientHeight: 50 };
const SCROLLED_AWAY: ScrollMetrics = { scrollTop: 0, scrollHeight: 5000, clientHeight: 500 };
const RETAINED_AWAY_FROM_BOTTOM: CapturedTranscriptView = {
  anchorId: "i1",
  anchorOffset: -100,
  normalizedOffset: 0.08,
  followingBottom: false,
};

beforeEach(() => {
  resetThreadsStoreForTests();
  resetTranscriptViewRegistryForTests();
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

test("fresh end-follow survives a passive backward row measurement", async () => {
  const scene = await act(async () =>
    mountReaderScene("hook-initial-end-shrink", [6508], { estimate: 6508, viewportHeight: 665 }),
  );
  try {
    await act(async () => scene.external.notify());
    await act(async () => scene.frames.release());
    expect(scene.port().scrollTop).toBe(5843);
    expect(scene.capture()?.followingBottom).toBe(true);
    scene.geometry.rowHeights[0] = 6490;
    await act(async () => scene.external.notify((target) => target.dataset.index === "0"));
    await act(async () => scene.frames.release());
    expect(scene.port().scrollTop).toBe(5825);
    expect(scene.capture()?.followingBottom).toBe(true);
    scene.geometry.rowHeights[0] = 7000;
    await act(async () => scene.external.notify());
    await act(async () => scene.frames.release());
    expect(scene.port().scrollTop).toBe(6335);
    expect(scene.capture()?.followingBottom).toBe(true);
  } finally {
    scene.dispose();
  }
});

test.each([
  { input: "passive", expected: 9957, following: true },
  { input: "wheel", expected: 5725, following: false },
])(
  "fresh end-follow respects $input movement before a backward measurement commits",
  async ({ input, expected, following }) => {
    const scene = await act(async () =>
      mountReaderScene(`hook-initial-end-before-commit-${input}`, [6508], {
        estimate: 96,
        viewportHeight: 665,
      }),
    );
    try {
      await act(async () => scene.external.notify());
      await act(async () => scene.frames.release());
      expect(scene.port().scrollTop).toBe(5843);
      expect(scene.capture()?.followingBottom).toBe(true);
      await act(async () => {
        scene.geometry.rowHeights[0] = 6490;
        scene.external.notify((target) => target.dataset.index === "0");
        expect(scene.port().scrollTop).toBe(5825);
        expect(scene.port().scrollHeight).toBe(6508);
        expect(scene.listRef.current?.isLayoutCurrent()).toBe(false);
        scene.port().dispatchEvent(new Event("scroll"));
        if (input === "wheel") {
          scene.port().dispatchEvent(new WheelEvent("wheel", { deltaY: -100, bubbles: true }));
          scene.port().scrollTop = 5725;
          scene.port().dispatchEvent(new Event("scroll"));
        }
        scene.appendRow(4132);
      });
      await act(async () => scene.external.notify());
      await act(async () => scene.frames.release());
      expect(scene.port().scrollTop).toBe(expected);
      expect(scene.capture()?.followingBottom).toBe(following);
      expect(scene.flow().pillVisible).toBe(!following);
    } finally {
      scene.dispose();
    }
  },
);

test("fresh end-follow survives streaming append during a backward row measurement", async () => {
  const scene = await act(async () =>
    mountReaderScene("hook-initial-end-append", [6508], { estimate: 6508, viewportHeight: 665 }),
  );
  try {
    await act(async () => scene.external.notify());
    await act(async () => scene.frames.release());
    expect(scene.port().scrollTop).toBe(5843);
    expect(scene.capture()?.followingBottom).toBe(true);
    scene.geometry.rowHeights[0] = 6490;
    await act(async () => scene.appendRow(4132));
    await act(async () => scene.external.notify());
    await act(async () => scene.frames.release());
    expect(scene.port().scrollTop).toBe(9957);
    expect(scene.capture()?.followingBottom).toBe(true);
    await act(async () => scene.appendRow(4132));
    await act(async () => scene.external.notify());
    await act(async () => scene.frames.release());
    expect(scene.port().scrollTop).toBe(14089);
    expect(scene.capture()?.followingBottom).toBe(true);
  } finally {
    scene.dispose();
  }
});

test("genuine wheel admission retires the actual outstanding index writer", async () => {
  const scene = await act(async () =>
    mountReaderScene("hook-index", [500, 500, 500, 500, 500], { estimate: 500, viewportHeight: 500 }),
  );
  try {
    await scene.start(1000);
    await act(async () => scene.listRef.current?.scrollToIndex(4, { align: "start" }));
    expect(scene.port().scrollTop).toBe(2000);
    expect(scene.frames.pending.size).toBeGreaterThan(0);
    await act(async () => {
      scene.port().dispatchEvent(new WheelEvent("wheel", { deltaY: -1000, bubbles: true }));
      scene.port().scrollTop = 1000;
      scene.port().dispatchEvent(new Event("scroll"));
    });
    scene.geometry.rowHeights[3] = 1000;
    await act(async () => scene.external.notify((target) => target.dataset.index === "3"));
    await act(async () => scene.frames.release());
    expect(scene.port().scrollTop).toBe(1000);
    expect(scene.layout().virtualizer.scrollOffset).toBe(1000);
    expect(scene.port().querySelector('[data-index="2"]')?.getBoundingClientRect().top).toBe(0);
  } finally {
    scene.dispose();
  }
});

test("genuine wheel admission drops queued clamp work without a scroll event", async () => {
  const scene = await act(async () =>
    mountReaderScene("hook-clamp", [300, 300, 300, 300, 300], { estimate: 300, viewportHeight: 500 }),
  );
  try {
    await scene.start(1000);
    let scrollEvents = 0;
    scene.port().addEventListener("scroll", () => {
      scrollEvents += 1;
    });
    await act(async () => {
      scene.geometry.rowHeights[0] = 1300;
      scene.external.notify((target) => target.dataset.index === "0");
      expect(scene.port().scrollTop).toBe(1000);
      scene.port().dispatchEvent(new WheelEvent("wheel", { deltaY: -10, bubbles: true }));
    });
    await act(async () => scene.frames.release());
    expect(scene.port().scrollTop).toBe(1000);
    expect(scene.layout().virtualizer.scrollOffset).toBe(1000);
    expect(scrollEvents).toBe(0);
  } finally {
    scene.dispose();
  }
});

test("temporary end clamping during reflow does not replace the restored reading point with bottom-follow", async () => {
  // Rows are item-level, so each turn contributes one row and the reading row
  // is the second turn's item.
  const scene = await act(async () => mountReaderScene("hook-transient-end", [500, 1600, 1000, 0]));
  try {
    await scene.start(1400);
    const readingRowTop = () => scene.port().querySelector('[data-index="1"]')?.getBoundingClientRect().top;
    expect(scene.capture()).toMatchObject({
      anchorId: "tail-1-entry",
      anchorOffset: -900,
      followingBottom: false,
    });
    act(() => {
      scene.geometry.width = 352;
      scene.geometry.rowHeights[0] = 2000;
      scene.external.notify((target) => target.dataset.index === "0");
      scene.port().dispatchEvent(new Event("scroll"));
    });
    act(() => scene.external.notify((target) => target === scene.port()));
    expect(readingRowTop()).toBe(-900);
    act(() => scene.external.notify((target) => target === scene.port().firstElementChild));
    expect(readingRowTop()).toBe(-900);
    await act(async () => scene.frames.release());
    expect(scene.capture()).toMatchObject({ anchorId: "tail-1-entry", anchorOffset: -900, followingBottom: false });
  } finally {
    scene.dispose();
  }
});

test("a downward wheel resumes live follow after the viewport grows to fit the entire history", async () => {
  const scene = await act(async () => mountReaderScene("hook-fitting-history", [400, 400]));
  try {
    await scene.start(0);
    await act(async () => scene.frames.release());
    await act(async () => scene.frames.release());
    scene.geometry.viewportHeight = 1200;
    await act(async () => scene.external.notify());
    await act(async () => scene.frames.release());
    await act(async () => scene.frames.release());
    const port = scene.port();
    expect(port.scrollTop).toBe(0);
    expect(port.scrollHeight).toBeLessThanOrEqual(port.clientHeight);
    expect(scene.flow().isReaderScrolledUp()).toBe(true);
    expect(scene.flow().isFollowingBottom()).toBe(false);
    expect(scene.flow().pillVisible).toBe(true);
    await act(async () => {
      port.dispatchEvent(new WheelEvent("wheel", { deltaY: 100, bubbles: true }));
    });
    await act(async () => scene.frames.release());
    const following = scene.flow().isFollowingBottom();
    const pill = scene.flow().pillVisible;
    scene.geometry.rowHeights[1] = 1200;
    await act(async () => scene.external.notify());
    await act(async () => scene.frames.release());
    expect(port.scrollHeight - port.clientHeight).toBeGreaterThan(0);
    expect({ following, pill, gap: port.scrollHeight - port.clientHeight - port.scrollTop }).toEqual({
      following: true,
      pill: false,
      gap: 0,
    });
  } finally {
    scene.dispose();
  }
});

test.each(["wheel", "Jump to live"] as const)(
  "%s reaches the true end and keeps following later row growth",
  async (input) => {
    const scene = await act(async () => mountReaderScene(`hook-real-end-${input}`, [500, 1600, 1000]));
    try {
      await scene.start(1400);
      expect(scene.capture()?.followingBottom).toBe(false);
      await act(async () => {
        if (input === "wheel") {
          scene.port().dispatchEvent(new WheelEvent("wheel", { deltaY: 1300, bubbles: true }));
          scene.port().scrollTop = 2700;
          scene.port().dispatchEvent(new Event("scroll"));
        } else {
          screen.getByRole("button", { name: "Jump to live" }).click();
        }
      });
      expect(scene.port().scrollTop).toBe(2700);
      expect(scene.capture()?.followingBottom).toBe(true);
      scene.geometry.rowHeights[2] = 1400;
      await act(async () => scene.external.notify());
      await act(async () => scene.frames.release());
      expect(scene.port().scrollTop).toBe(3100);
      expect(scene.capture()?.followingBottom).toBe(true);
    } finally {
      scene.dispose();
    }
  },
);

test("Jump to live confirms its landing while viewport measurement is pending and follows the committed end", async () => {
  const scene = await act(async () => mountReaderScene("hook-pending-end-jump", [500, 1600, 1000]));
  try {
    await scene.start(1400);
    expect(scene.flow().pillVisible).toBe(true);
    scene.geometry.viewportHeight = 300;
    expect(scene.listRef.current?.isLayoutCurrent()).toBe(false);
    await act(async () => screen.getByRole("button", { name: "Jump to live" }).click());
    expect(scene.port().scrollTop).toBe(2800);
    // The landing's scroll event arrives in the next frame's scroll steps.
    await act(async () => scene.frames.release());
    expect(scene.listRef.current?.isLayoutCurrent()).toBe(false);
    expect(scene.flow().pillVisible).toBe(false);
    scene.geometry.rowHeights[2] = 1400;
    await act(async () => scene.external.notify());
    await act(async () => scene.frames.release());
    expect(scene.port().scrollTop).toBe(3200);
    expect(scene.capture()?.followingBottom).toBe(true);
  } finally {
    scene.dispose();
  }
});

test("following-bottom intent survives a passive measurement correction and clears on reader movement", async () => {
  const scene = await act(async () =>
    mountReaderScene("hook-following-intent", [6000, 40], { estimate: 6000, viewportHeight: 718 }),
  );
  try {
    await scene.start(1400);
    expect(scene.flow().isFollowingBottom()).toBe(false);
    await act(async () => scene.flow().jumpToBottom());
    await act(async () => scene.frames.release());
    expect(scene.flow().isFollowingBottom()).toBe(true);

    // A passive measurement frame changes the port height and writes the
    // offset backwards. The reader did not gesture, so intent survives.
    scene.geometry.viewportHeight = 714;
    scene.geometry.rowHeights[0] = (scene.geometry.rowHeights[0] ?? 0) + 1;
    await act(async () => {
      scene.port().scrollTop = 5303;
      fireEvent.scroll(scene.port());
    });
    expect(scene.flow().isFollowingBottom()).toBe(true);

    // A scrollbar drag moves the reader away while geometry holds.
    await act(async () => {
      scene.port().scrollTop = 0;
      fireEvent.scroll(scene.port());
    });
    expect(scene.flow().isFollowingBottom()).toBe(false);
  } finally {
    scene.dispose();
  }
});

test("an ungestured backward fall larger than the viewport leaves the end while rows still measure", () => {
  const handle = makeListHandle();
  // A reflow that has not committed: the layout the measurements describe is
  // not current yet, the same window a background session opened at the live
  // end is in while its rows are still being measured.
  (handle.ref.current as unknown as { isLayoutCurrent: () => boolean }).isLayoutCurrent = () => false;
  const m = makeMeasure({ scrollTop: 950, scrollHeight: 1000, clientHeight: 50 });
  const loadOlder = vi.fn().mockResolvedValue(undefined);
  const { result } = renderHook(() =>
    useTranscriptScroll({
      ref: "ref_a",
      model: model([turn("t1", ["i1"])], { olderCursor: "cursor" }),
      listRef: handle.ref,
      loadOlder,
      measure: m.measure,
    }),
  );
  act(() => {
    handle.el.scrollTop = 950;
    handle.el.dispatchEvent(new Event("scroll"));
  });
  expect(result.current.isFollowingBottom()).toBe(true);

  // A measurement below the reader grows the extent while they fall to the
  // top: the heights are not held, and the fall is far more than the extent
  // gained, so it is their own travel.
  act(() => {
    m.set({ scrollTop: 0, scrollHeight: 1400 });
    handle.el.scrollTop = 0;
    handle.el.dispatchEvent(new Event("scroll"));
  });
  expect(result.current.isFollowingBottom()).toBe(false);
  expect(result.current.isReaderScrolledUp()).toBe(true);
  expect(loadOlder).toHaveBeenCalled();
});

test("upward wheel, touch, and key input at the top requests older history after a held landing", () => {
  const loadOlder = vi.fn().mockResolvedValue(undefined);
  const { result, el, set } = mountScroll({
    metrics: { scrollTop: 950, scrollHeight: 2000, clientHeight: 100 },
    model: model([turn("t1", ["i1"])], { olderCursor: "cursor" }),
    loadOlder,
  });
  // The reader scrolls to the top, so the ordinary lookahead trigger asks once.
  act(() => {
    set({ scrollTop: 0 });
    el.scrollTop = 0;
    el.dispatchEvent(new Event("scroll"));
  });
  expect(loadOlder).toHaveBeenCalledTimes(1);

  // Find lands on the same top row: the landing holds the place and clears the
  // latch, and its own scroll event must not page.
  loadOlder.mockClear();
  act(() => result.current.jumpToRow(0));
  act(() => {
    el.scrollTop = 0;
    el.dispatchEvent(new Event("scroll"));
  });
  expect(loadOlder).not.toHaveBeenCalled();

  // The port cannot move further up, so each input asks for the page itself.
  act(() => {
    el.dispatchEvent(new WheelEvent("wheel", { deltaY: -100, bubbles: true }));
  });
  expect(loadOlder).toHaveBeenCalledTimes(1);
  act(() => {
    el.dispatchEvent(touchEvent("touchstart", 200));
    el.dispatchEvent(touchEvent("touchmove", 300));
    el.dispatchEvent(touchEvent("touchend", 300));
  });
  expect(loadOlder).toHaveBeenCalledTimes(2);
  act(() => {
    el.dispatchEvent(new KeyboardEvent("keydown", { key: "ArrowUp", bubbles: true, cancelable: true }));
  });
  expect(loadOlder).toHaveBeenCalledTimes(3);
});

test("a wheel the compositor applies before the passive handler arms older-history lookahead", () => {
  const loadOlder = vi.fn().mockResolvedValue(undefined);
  const { el, set } = mountScroll({
    metrics: { scrollTop: 50, scrollHeight: 2000, clientHeight: 100 },
    model: model([turn("t1", ["i1"])], { olderCursor: "cursor" }),
    loadOlder,
  });
  // Establish the geometry the wheel starts from.
  act(() => {
    el.scrollTop = 50;
    el.dispatchEvent(new Event("scroll"));
  });
  expect(loadOlder).not.toHaveBeenCalled();

  // The reader wheels up; the compositor moves the port to the top before the
  // passive handler runs, so the handler sees the movement already applied.
  act(() => {
    set({ scrollTop: 0 });
    el.scrollTop = 0;
    el.dispatchEvent(new WheelEvent("wheel", { deltaY: -100, bubbles: true }));
  });
  // The scroll event that movement produces cannot attribute it to the marker,
  // which records the port's post-wheel offset.
  act(() => {
    el.dispatchEvent(new Event("scroll"));
  });
  expect(loadOlder).toHaveBeenCalledTimes(1);
});

test("an append's in-flight end target survives an ungestured measurement scroll", () => {
  const handle = makeListHandle();
  const scrollToOffset = vi.fn();
  (handle.ref.current as unknown as { scrollToOffset: (offset: number) => void }).scrollToOffset = scrollToOffset;
  // The reflow's measurements are not committed yet.
  (handle.ref.current as unknown as { isLayoutCurrent: () => boolean }).isLayoutCurrent = () => false;
  const m = makeMeasure({ scrollTop: 16825, scrollHeight: 17524, clientHeight: 699 });
  const loadOlder = vi.fn().mockResolvedValue(undefined);
  const first = model([turn("t1", ["i1"])], { olderCursor: "cursor" });
  const { result, rerender } = renderHook(
    ({ current }: { current: ThreadModel }) =>
      useTranscriptScroll({
        ref: "ref_a",
        model: current,
        listRef: handle.ref,
        loadOlder,
        measure: m.measure,
      }),
    { initialProps: { current: first } },
  );
  act(() => {
    handle.el.scrollTop = 16825;
    handle.el.dispatchEvent(new Event("scroll"));
  });
  expect(result.current.isFollowingBottom()).toBe(true);

  // A new turn appends while the reader follows the bottom: the hook arms its
  // end target and asks the list for the last row.
  act(() => {
    rerender({ current: model([turn("t1", ["i1"]), turn("t2", ["i2"])], { olderCursor: "cursor" }) });
  });
  expect(handle.scrollToIndex).toHaveBeenCalledWith(1, { align: "end" });

  // Before that end reconcile settles, the newly mounted rows measure: one
  // shrank and another grew, so the extent net-grew while the offset fell more
  // than a viewport. This is the in-flight measurement commit, not the
  // reader's own travel; it must not cancel the end target or end follow.
  act(() => {
    m.set({ scrollTop: 15624, scrollHeight: 17609 });
    handle.el.scrollTop = 15624;
    handle.el.dispatchEvent(new Event("scroll"));
  });
  expect(scrollToOffset).not.toHaveBeenCalled();
  expect(result.current.isFollowingBottom()).toBe(true);
});

test("the first pixel of an upward wheel survives a settled live-end placement", async () => {
  const scene = await act(async () =>
    mountReaderScene("hook-wheel-first-pixel", [700, 723], { estimate: 700, viewportHeight: 1197 }),
  );
  try {
    await act(async () => scene.external.notify());
    await act(async () => scene.frames.release());
    const port = scene.port();
    expect(port.scrollTop).toBe(226);
    expect(scene.frames.pending.size).toBe(0);

    // WebKit can deliver the wheel before the first small compositor step.
    await act(async () => {
      port.dispatchEvent(new WheelEvent("wheel", { deltaY: -1197, bubbles: true }));
      port.scrollTop = 225;
      scene.frames.release();
    });
    expect(port.scrollTop).toBe(225);
    expect(scene.layout().virtualizer.scrollOffset).toBe(225);

    await act(async () => {
      port.scrollTop = 100;
      scene.frames.release();
    });
    expect(scene.flow().isFollowingBottom()).toBe(false);
    await act(async () => scene.flow().jumpToBottom());
    await act(async () => scene.frames.release());
    expect(port.scrollTop).toBe(226);
    scene.geometry.rowHeights[1] = 823;
    await act(async () => scene.external.notify());
    await act(async () => scene.frames.release());
    expect(port.scrollTop).toBe(326);
    expect(scene.flow().isFollowingBottom()).toBe(true);
  } finally {
    scene.dispose();
  }
});

test("an away wheel retires end-follow before its delayed scroll can be read as a measurement growth", async () => {
  const scene = await act(async () =>
    mountReaderScene("hook-wheel-delayed-reanchor", [1600, 500, 500, 500, 500], {
      estimate: 500,
      viewportHeight: 400,
    }),
  );
  try {
    await scene.start();
    await act(async () => scene.flow().jumpToBottom());
    await act(async () => scene.frames.release());
    expect(scene.flow().isFollowingBottom()).toBe(true);
    const end = scene.port().scrollTop;
    expect(end).toBe(scene.port().scrollHeight - scene.port().clientHeight);
    // Clear the record the scene's own start wheel left, so this test pins its
    // own wheel.
    await act(async () => {
      scene.port().scrollTop = end;
      scene.port().dispatchEvent(new Event("scroll"));
    });

    // The wheel starts the reader away from the end. Its marker frame passes
    // before the browser's own scroll event reaches the listener, so the
    // delayed scroll cannot be the marker's veto.
    await act(async () => {
      scene.port().dispatchEvent(new WheelEvent("wheel", { deltaY: -900, bubbles: true }));
    });
    await act(async () => scene.frames.release());
    // A resize that lands before the wheel's delayed movement must not consume
    // the recorded offset.
    await act(async () => scene.external.notify());
    await act(async () => {
      scene.port().scrollTop = end - 900;
    });

    // A measurement growth arrives before that scroll event: it must not pin
    // the reader back to the end. The wheel's recorded start offset outlives
    // the one-frame marker, so the geometry says the reader left.
    scene.geometry.rowHeights[0] = (scene.geometry.rowHeights[0] ?? 0) + 100;
    await act(async () => scene.external.notify());
    expect(scene.flow().isFollowingBottom()).toBe(false);
    expect(scene.flow().pillVisible).toBe(true);
    // The row above the viewport grew, so the virtualizer preserves the
    // reading position by that amount; what must not happen is a pin to the
    // new end (which would put the reader back at scrollHeight - clientHeight).
    expect(scene.port().scrollTop).toBeLessThan(scene.port().scrollHeight - scene.port().clientHeight - 4);
  } finally {
    scene.dispose();
  }
});

test("a wheel-away record clears when the reader returns to the end", async () => {
  const scene = await act(async () =>
    mountReaderScene("hook-wheel-return-to-end", [1600, 500, 500, 500, 500], {
      estimate: 500,
      viewportHeight: 400,
    }),
  );
  try {
    await scene.start();
    await act(async () => scene.flow().jumpToBottom());
    await act(async () => scene.frames.release());
    const end = scene.port().scrollTop;
    // Settle the previous-geometry record at the end, so the wheel records the
    // offset the reader actually left.
    await act(async () => {
      scene.port().scrollTop = end;
      scene.port().dispatchEvent(new Event("scroll"));
    });

    // Wheel away, then return to the true end before any re-anchor consumes
    // the record.
    await act(async () => {
      scene.port().dispatchEvent(new WheelEvent("wheel", { deltaY: -900, bubbles: true }));
      scene.port().scrollTop = end - 900;
    });
    await act(async () => scene.frames.release());
    await act(async () => scene.flow().jumpToBottom());
    await act(async () => scene.frames.release());
    expect(scene.flow().isFollowingBottom()).toBe(true);

    // A backward measurement correction at the true end must keep following:
    // the stale wheel offset must not retire it.
    scene.geometry.rowHeights[0] = Math.max(100, (scene.geometry.rowHeights[0] ?? 0) - 100);
    await act(async () => scene.external.notify());
    await act(async () => scene.frames.release());
    expect(scene.flow().isFollowingBottom()).toBe(true);
  } finally {
    scene.dispose();
  }
});

test("a delayed wheel whose marker expired retires on its own scroll event", async () => {
  const scene = await act(async () =>
    mountReaderScene("hook-wheel-delayed-scroll", [1600, 500, 500, 500, 500], {
      estimate: 500,
      viewportHeight: 400,
    }),
  );
  try {
    await scene.start();
    await act(async () => scene.flow().jumpToBottom());
    await act(async () => scene.frames.release());
    const end = scene.port().scrollTop;
    await act(async () => {
      scene.port().scrollTop = end;
      scene.port().dispatchEvent(new Event("scroll"));
    });

    await act(async () => {
      scene.port().dispatchEvent(new WheelEvent("wheel", { deltaY: -900, bubbles: true }));
    });
    await act(async () => scene.frames.release());
    // A resize before the delayed movement retains the recorded offset.
    await act(async () => scene.external.notify());

    // The delayed scroll lands with a height change, so the listener cannot
    // use its stable-geometry backward-move branch; the recorded wheel start
    // must retire follow and report the movement.
    scene.geometry.rowHeights[0] = (scene.geometry.rowHeights[0] ?? 0) + 100;
    await act(async () => {
      scene.port().scrollTop = end - 900;
      scene.port().dispatchEvent(new Event("scroll"));
    });
    expect(scene.flow().isFollowingBottom()).toBe(false);
    expect(scene.flow().pillVisible).toBe(true);
  } finally {
    scene.dispose();
  }
});

test.each(["before", "after"] as const)(
  "backward wheel delivered %s compositor movement survives idle before partial measurement",
  async (delivery) => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const scene = await act(async () =>
      mountReaderScene(`hook-wheel-${delivery}`, [1600, 500, 500, 500, 500], {
        estimate: 500,
        viewportHeight: 400,
      }),
    );
    try {
      await scene.start();
      scene.geometry.rowHeights[0] = 1628;
      await act(async () => {
        if (delivery === "after") scene.port().scrollTop = 100;
        scene.port().dispatchEvent(new WheelEvent("wheel", { deltaY: -800, bubbles: true }));
        if (delivery === "before") scene.port().scrollTop = 100;
        scene.port().dispatchEvent(new Event("scroll"));
      });
      expect(scene.port().scrollTop).toBe(100);
      await act(async () => scene.frames.release());
      await act(async () => vi.advanceTimersByTime(scene.layout().virtualizer.options.isScrollingResetDelay));
      expect(scene.layout().virtualizer.scrollDirection).toBeNull();
      await act(async () => scene.external.notify((target) => target.dataset.index === "0"));
      await act(async () => scene.frames.release());
      expect(scene.port().scrollTop).toBe(100);
      expect(scene.layout().virtualizer.scrollOffset).toBe(100);
      expect(scene.port().querySelector('[data-index="0"]')?.getBoundingClientRect().top).toBe(-100);
    } finally {
      scene.dispose();
      vi.useRealTimers();
    }
  },
);

test("reader transfer retains admitted movement before the final row measurement", async () => {
  const scene = await act(async () =>
    mountReaderScene("hook-unmeasured-transfer", [1600, 500, 500, 500, 500], {
      estimate: 500,
      viewportHeight: 400,
    }),
  );
  try {
    await scene.start();
    scene.geometry.rowHeights[0] = 1628;
    await act(async () => {
      scene.port().scrollTop = 100;
      scene.port().dispatchEvent(new WheelEvent("wheel", { deltaY: -800, bubbles: true }));
      scene.port().dispatchEvent(new Event("scroll"));
    });
    expect(scene.layout().isCurrent()).toBe(false);
    const transferred = scene.capture();
    expect(transferred?.anchorId).toBe("current-entry");
    expect(transferred?.anchorOffset).toBe(-100);
    scene.remount(transferred);
    await act(async () => scene.external.notify());
    await act(async () => scene.frames.release());
    expect(scene.port().scrollTop).toBe(100);
    expect(scene.layout().virtualizer.scrollOffset).toBe(100);
    expect(scene.port().querySelector('[data-index="0"]')?.getBoundingClientRect().top).toBe(-100);
  } finally {
    scene.dispose();
  }
});

test.each([
  { direction: "backward", want: 100, top: -100 },
  { direction: "forward", want: 228, top: -228 },
  { direction: "index", want: 0, top: 0 },
])(
  "real $direction movement arbitration survives a valid commit before later partial measurement",
  async ({ direction, want, top }) => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const scene = await act(async () =>
      mountReaderScene(`hook-committed-${direction}`, [1600, 500, 500, 500, 500], {
        estimate: 500,
        viewportHeight: 400,
      }),
    );
    try {
      await scene.start();
      await act(async () => {
        scene.port().dispatchEvent(new WheelEvent("wheel", { deltaY: -800, bubbles: true }));
        scene.port().scrollTop = 100;
        scene.port().dispatchEvent(new Event("scroll"));
      });
      await act(async () => scene.frames.release());
      expect(scene.layout().isCurrent()).toBe(true);
      if (direction === "forward")
        await act(async () => {
          scene.port().dispatchEvent(new WheelEvent("wheel", { deltaY: 100, bubbles: true }));
          scene.port().scrollTop = 200;
          scene.port().dispatchEvent(new Event("scroll"));
        });
      if (direction === "index")
        await act(async () =>
          document.body.dispatchEvent(
            new KeyboardEvent("keydown", { bubbles: true, cancelable: true, key: "Home", altKey: true }),
          ),
        );
      await act(async () => scene.frames.release());
      await act(async () => vi.advanceTimersByTime(scene.layout().virtualizer.options.isScrollingResetDelay));
      expect(scene.layout().virtualizer.scrollDirection).toBeNull();
      scene.geometry.rowHeights[0] = 1628;
      await act(async () => scene.external.notify((target) => target.dataset.index === "0"));
      await act(async () => scene.frames.release());
      expect(scene.port().scrollTop).toBe(want);
      expect(scene.layout().virtualizer.scrollOffset).toBe(want);
      expect(scene.port().querySelector('[data-index="0"]')?.getBoundingClientRect().top).toBe(top);
    } finally {
      scene.dispose();
      vi.useRealTimers();
    }
  },
);

test.each(["backward", "forward", "index"] as const)(
  "real %s key movement arbitration survives core idle before partial measurement",
  async (direction) => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const scene = await act(async () =>
      mountReaderScene(`hook-signed-${direction}`, [1600, 500, 500, 500, 500], {
        estimate: 500,
        viewportHeight: 400,
      }),
    );
    try {
      await scene.start();
      // A supported absolute request is genuinely outstanding before input.
      await act(async () => scene.layout().scrollToOffset(900));
      scene.geometry.rowHeights[0] = 700;
      await act(async () => {
        for (let index = 0; index < 2; index += 1)
          document.body.dispatchEvent(
            new KeyboardEvent("keydown", {
              bubbles: true,
              cancelable: true,
              key: "ArrowUp",
              altKey: true,
              shiftKey: true,
            }),
          );
        for (let index = 0; index < 2; index += 1)
          document.body.dispatchEvent(
            new KeyboardEvent("keydown", { bubbles: true, cancelable: true, key: "ArrowUp", altKey: true }),
          );
      });
      expect(scene.port().scrollTop).toBe(100);
      if (direction === "forward")
        await act(async () =>
          document.body.dispatchEvent(
            new KeyboardEvent("keydown", { bubbles: true, cancelable: true, key: "ArrowDown", altKey: true }),
          ),
        );
      if (direction === "index")
        await act(async () =>
          document.body.dispatchEvent(
            new KeyboardEvent("keydown", { bubbles: true, cancelable: true, key: "Home", altKey: true }),
          ),
        );
      await act(async () => scene.frames.release());
      await act(async () => vi.advanceTimersByTime(scene.layout().virtualizer.options.isScrollingResetDelay));
      expect(scene.layout().virtualizer.scrollDirection).toBeNull();
      await act(async () => scene.external.notify((target) => target.dataset.index === "0"));
      await act(async () => scene.frames.release());
      const want = direction === "backward" ? 100 : 0;
      expect(scene.port().scrollTop).toBe(want);
      expect(scene.layout().virtualizer.scrollOffset).toBe(want);
      expect(scene.port().querySelector('[data-index="0"]')?.getBoundingClientRect().top).toBe(want === 0 ? 0 : -100);
    } finally {
      scene.dispose();
      vi.useRealTimers();
    }
  },
);

test.each([
  { size: 600, want: 1100 },
  { size: 400, want: 900 },
])("genuine backward input retains fully-above compensation at $size px", async ({ size, want }) => {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
  const scene = await act(async () =>
    mountReaderScene(`above-${size}`, [500, 500, 500, 500, 500], { estimate: 500, viewportHeight: 500 }),
  );
  try {
    await scene.start(1200);
    await act(async () => {
      for (let index = 0; index < 5; index += 1)
        document.body.dispatchEvent(
          new KeyboardEvent("keydown", { bubbles: true, cancelable: true, key: "ArrowUp", altKey: true }),
        );
    });
    expect(scene.port().scrollTop).toBe(1000);
    await act(async () => scene.frames.release());
    await act(async () => vi.advanceTimersByTime(scene.layout().virtualizer.options.isScrollingResetDelay));
    scene.geometry.rowHeights[0] = size;
    await act(async () => scene.external.notify((target) => target.dataset.index === "0"));
    await act(async () => scene.frames.release());
    expect(scene.port().scrollTop).toBe(want);
    expect(scene.layout().virtualizer.scrollOffset).toBe(want);
    expect(scene.port().querySelector('[data-index="2"]')?.getBoundingClientRect().top).toBe(0);
  } finally {
    scene.dispose();
    vi.useRealTimers();
  }
});

test("genuine movement cancels on first equal-estimate geometry without cache membership", async () => {
  const scene = await act(async () =>
    mountReaderScene(
      "first-movement",
      Array.from({ length: 200 }, () => 96),
      { estimate: 96, viewportHeight: 500 },
    ),
  );
  try {
    await scene.start(4992);
    expect(scene.layout().virtualizer.itemSizeCache.has("tail-46")).toBe(false);
    await act(async () => scene.listRef.current?.scrollToIndex(199, { align: "start" }));
    expect(scene.frames.pending.size).toBeGreaterThan(0);
    await act(async () => {
      scene.port().dispatchEvent(new WheelEvent("wheel", { bubbles: true, deltaY: -18000 }));
      scene.port().scrollTop = 100;
      scene.port().dispatchEvent(new Event("scroll"));
    });
    await act(async () => scene.external.notify());
    await act(async () => scene.frames.release());
    expect(scene.port().scrollTop).toBe(100);
    expect(scene.layout().virtualizer.scrollOffset).toBe(100);
    expect(scene.layout().isCurrent()).toBe(true);
  } finally {
    scene.dispose();
  }
});

describe("stick-to-bottom vs. the new-content pill", () => {
  test("a held row mounts the scroll coordinator for an otherwise dormant transcript", () => {
    const list = makeListHandle();
    const handle = list.ref.current;
    (list.ref as { current: VirtualListHandle | null }).current = null;
    const { measure } = makeMeasure(AT_BOTTOM);
    const { rerender } = renderHook(
      ({ pendingRowsVisible, rowCount }) =>
        useTranscriptScroll({
          ref: "ref_a",
          model: model([turn("turn_system", [])]),
          listRef: list.ref,
          loadOlder: vi.fn(),
          measure,
          renderedRowCount: rowCount,
          pendingRowsVisible,
        }),
      { initialProps: { pendingRowsVisible: false, rowCount: 0 } },
    );

    (list.ref as { current: VirtualListHandle | null }).current = handle;
    rerender({ pendingRowsVisible: true, rowCount: 1 });

    expect(list.scrollToIndex).toHaveBeenCalledWith(0, { align: "end" });
  });

  test("a transcript that loads behind an already pending row opens at the live end and tracks the reader", () => {
    const list = makeListHandle();
    const handle = list.ref.current;
    (list.ref as { current: VirtualListHandle | null }).current = null;
    const { measure, set } = makeMeasure(AT_BOTTOM);
    const loading: { m: ThreadModel | undefined; rowCount: number } = { m: undefined, rowCount: 1 };
    const { result, rerender } = renderHook(
      ({ m, rowCount }) =>
        useTranscriptScroll({
          ref: "ref_a",
          model: m,
          listRef: list.ref,
          loadOlder: vi.fn(),
          measure,
          renderedRowCount: rowCount,
          pendingRowsVisible: true,
        }),
      { initialProps: loading },
    );

    // The pane draws no list until it has a model, whatever is pending.
    (list.ref as { current: VirtualListHandle | null }).current = handle;
    rerender({ m: model([turn("t1", ["i1"])]), rowCount: 2 });

    expect(list.scrollToIndex).toHaveBeenCalledWith(1, { align: "end" });

    set(SCROLLED_AWAY);
    act(() => {
      list.el.dispatchEvent(new Event("scroll"));
    });
    expect(result.current.pillVisible).toBe(true);
  });

  test("a held arrival epoch bump while scrolled away surfaces the new-content pill once", () => {
    const { result, rerender } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"])]),
      loadOlder: vi.fn(),
      renderedRowCount: 1,
      pendingRowsVisible: false,
      heldEpoch: 0,
    });
    expect(result.current.pillCount).toBe(0);

    // A held steer arrives while the reader is scrolled away: no turn/item
    // shape changed, so the epoch is the only edge. Pinned after roborev
    // #2140 found the edge effect had no observable-behavior test at all.
    rerender({ model: model([turn("t1", ["i1"])]), pendingRowsVisible: true, heldEpoch: 1, renderedRowCount: 2 });
    expect(result.current.pillCount).toBe(1);

    // The same epoch again (a plain rerender, or a departure - which never
    // bumps) adds nothing.
    rerender({ model: model([turn("t1", ["i1"])]), pendingRowsVisible: true, heldEpoch: 1, renderedRowCount: 2 });
    expect(result.current.pillCount).toBe(1);
  });

  test("initial end targeting uses the transformed row count", () => {
    const { scrollToIndex } = mountScroll({
      metrics: AT_BOTTOM,
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"]), turn("t3", ["i3"])]),
      loadOlder: vi.fn(),
      renderedRowCount: 1,
      sourceTurnRowIndexes: new Map([
        ["t1", 0],
        ["t2", 0],
        ["t3", 0],
      ]),
    });

    expect(scrollToIndex).toHaveBeenCalledWith(0, { align: "end" });
  });

  test("at the bottom before a mutation: the viewport sticks to the newly-last turn, no pill", () => {
    const { result, rerender, scrollToIndex } = mountScroll({
      metrics: AT_BOTTOM,
      model: model([turn("t1", ["i1"])]),
      loadOlder: vi.fn(),
    });
    scrollToIndex.mockClear(); // drop the initial-mount positioning call

    rerender({ model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]) });

    expect(scrollToIndex).toHaveBeenCalledWith(1, { align: "end" });
    expect(result.current.pillCount).toBe(0);
  });

  test("append-follow targets the final transformed row after three source turns coalesce", () => {
    const { rerender, scrollToIndex } = mountScroll({
      metrics: AT_BOTTOM,
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"]), turn("t3", ["i3"])]),
      loadOlder: vi.fn(),
      renderedRowCount: 1,
      sourceTurnRowIndexes: new Map([
        ["t1", 0],
        ["t2", 0],
        ["t3", 0],
      ]),
    });
    scrollToIndex.mockClear();

    rerender({
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"]), turn("t3", ["i3"]), turn("t4", ["i4"])]),
      renderedRowCount: 2,
      sourceTurnRowIndexes: new Map([
        ["t1", 0],
        ["t2", 0],
        ["t3", 0],
        ["t4", 1],
      ]),
    });

    expect(scrollToIndex).toHaveBeenCalledWith(1, { align: "end" });
  });

  test("scrolled away before a mutation: the viewport does not move, and the pill counts the newly-added items", () => {
    const { result, rerender, scrollToIndex } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"])]),
      loadOlder: vi.fn(),
    });
    scrollToIndex.mockClear();

    rerender({ model: model([turn("t1", ["i1"]), turn("t2", ["i2", "i3"])]) });

    expect(scrollToIndex).not.toHaveBeenCalled();
    expect(result.current.pillCount).toBe(2);
  });

  test("scrolled away: consecutive append batches accumulate the pill count", () => {
    const { result, rerender } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"])]),
      loadOlder: vi.fn(),
    });

    rerender({ model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]) });
    expect(result.current.pillCount).toBe(1);
    rerender({ model: model([turn("t1", ["i1"]), turn("t2", ["i2", "i3"])]) });
    expect(result.current.pillCount).toBe(2);
  });

  test("streaming text growth within an existing item (no new item) never bumps the pill", () => {
    const streamingItem = item("i1", "t1", { status: "inProgress", pendingText: ["he"] });
    const { result, rerender } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([{ id: "t1", status: "inProgress", items: [streamingItem] }]),
      loadOlder: vi.fn(),
    });

    const grownItem = { ...streamingItem, pendingText: ["he", "llo"] };
    rerender({ model: model([{ id: "t1", status: "inProgress", items: [grownItem] }]) });

    expect(result.current.pillCount).toBe(0);
  });
});

describe("clearing the pill", () => {
  test("jumpToBottom scrolls to the last turn and clears the pill count", () => {
    const { result, rerender, scrollToIndex } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"])]),
      loadOlder: vi.fn(),
    });
    rerender({ model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]) });
    expect(result.current.pillCount).toBe(1);
    scrollToIndex.mockClear();

    act(() => result.current.jumpToBottom());

    expect(scrollToIndex).toHaveBeenCalledWith(1, { align: "end" });
    expect(result.current.pillCount).toBe(0);
  });

  test("a manual scroll back to the bottom clears the pill on its own, without calling jumpToBottom", () => {
    const { result, rerender, el, set } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"])]),
      loadOlder: vi.fn(),
    });
    rerender({ model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]) });
    expect(result.current.pillCount).toBe(1);

    act(() => {
      set(AT_BOTTOM);
      el.dispatchEvent(new Event("scroll"));
    });

    expect(result.current.pillCount).toBe(0);
  });
});

// The jump-to-latest pill is a SCROLL-POSITION affordance (docs/web-ui/
// decisions.md: "a jump-to-latest pill when scrolled up"), not a new-content
// counter: it must be on offer whenever the reader is away from the bottom,
// even when nothing new has arrived - and a jump that lands short must leave
// it on offer rather than stranding the reader with no affordance.
describe("the pill while scrolled back (no new content)", () => {
  test("scrolling away from the bottom makes the pill visible even when nothing new arrived", () => {
    const { result, el, set } = mountScroll({ metrics: AT_BOTTOM, model: model([turn("t1", ["i1"])]) });
    expect(result.current.pillVisible).toBe(false);
    expect(result.current.pillCount).toBe(0);

    act(() => {
      set(SCROLLED_AWAY);
      el.dispatchEvent(new Event("scroll"));
    });

    expect(result.current.pillVisible).toBe(true);
    // Still no count - nothing arrived; the pill is the plain jump-to-latest form.
    expect(result.current.pillCount).toBe(0);
    expect(result.current.pillError).toBe(false);
  });

  test("scrolling back to the bottom hides the pill again", () => {
    const { result, el, set } = mountScroll({ metrics: AT_BOTTOM, model: model([turn("t1", ["i1"])]) });

    act(() => {
      set(SCROLLED_AWAY);
      el.dispatchEvent(new Event("scroll"));
    });
    expect(result.current.pillVisible).toBe(true);

    act(() => {
      set(AT_BOTTOM);
      el.dispatchEvent(new Event("scroll"));
    });
    expect(result.current.pillVisible).toBe(false);
  });

  test("an attention-worthy thread upgrades the scrolled-back pill to needs-you even at count 0", () => {
    const { result, rerender, el, set } = mountScroll({ metrics: AT_BOTTOM, model: model([turn("t1", ["i1"])]) });

    act(() => {
      set(SCROLLED_AWAY);
      el.dispatchEvent(new Event("scroll"));
    });
    expect(result.current.pillNeedsYou).toBe(false);

    // The awaiting flip can land after the reader scrolled away (no new
    // items at all) - the visible pill still upgrades in place.
    rerender({ model: model([turn("t1", ["i1"])], { askPending: true }) });
    expect(result.current.pillNeedsYou).toBe(true);
  });

  test("at the bottom, an attention-worthy thread alone does not show the pill", () => {
    const { result } = mountScroll({ metrics: AT_BOTTOM, model: model([turn("t1", ["i1"])], { askPending: true }) });

    expect(result.current.pillVisible).toBe(false);
    expect(result.current.pillNeedsYou).toBe(false);
  });

  test("a jump that lands short of the bottom leaves the pill on offer instead of stranding the reader", () => {
    // Start at the bottom with the pill hidden, then scroll away so the pill
    // appears - the test must prove the JUMP preserves that visibility across
    // a short landing, not merely that a pre-existing pill survives one.
    const { result, el, set } = mountScroll({
      metrics: AT_BOTTOM,
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
    });

    expect(result.current.pillVisible).toBe(false);

    // Scroll away from the bottom: the pill appears (plain "latest" form).
    act(() => {
      set(SCROLLED_AWAY);
      el.dispatchEvent(new Event("scroll"));
    });
    expect(result.current.pillVisible).toBe(true);

    act(() => result.current.jumpToBottom());
    // The post-jump scroll event reports the short landing - the measure seam
    // stays at SCROLLED_AWAY, simulating the real failure mode, where the
    // virtualizer's estimate-derived landing is corrected by later
    // measurements to somewhere that is NOT the true bottom...
    act(() => {
      el.dispatchEvent(new Event("scroll"));
    });

    // ...and the pill must still be on offer (plain form), not cleared.
    expect(result.current.pillVisible).toBe(true);
  });

  test("an append before the jump's landing is confirmed does not auto-stick on the unconfirmed jump", () => {
    const { result, rerender, el, scrollToIndex, set } = mountScroll({
      metrics: AT_BOTTOM,
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
    });

    // Scroll away: the pill appears and wasAtBottomRef is honestly false.
    act(() => {
      set(SCROLLED_AWAY);
      el.dispatchEvent(new Event("scroll"));
    });
    expect(result.current.pillVisible).toBe(true);

    act(() => result.current.jumpToBottom());
    scrollToIndex.mockClear(); // drop the jump's own scrollToIndex call

    // An item arrives in the click -> landing-confirmation window: it must be
    // counted on the pill, NOT auto-stuck. Auto-sticking here is exactly the
    // yank an optimistic wasAtBottomRef caused - the jump's arrival has not
    // been confirmed by any scroll event yet.
    rerender({ model: model([turn("t1", ["i1"]), turn("t2", ["i2"]), turn("t3", ["i3"])]) });
    expect(scrollToIndex).not.toHaveBeenCalled();
    expect(result.current.pillCount).toBe(1);

    // The landing's scroll event confirms arrival at the bottom: the pill
    // clears...
    act(() => {
      set(AT_BOTTOM);
      el.dispatchEvent(new Event("scroll"));
    });
    expect(result.current.pillVisible).toBe(false);
    expect(result.current.pillCount).toBe(0);

    // ...and from then on appends stick to the bottom again.
    scrollToIndex.mockClear();
    rerender({
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"]), turn("t3", ["i3"]), turn("t4", ["i4"])]),
    });
    expect(scrollToIndex).toHaveBeenCalledWith(3, { align: "end" });
  });

  test("a jump with stale at-bottom trackers (DOM moved without a scroll event) still measures the reader as away", () => {
    // Mounted at the bottom: both trackers say at-bottom. Then the DOM moves
    // WITHOUT a scroll event (content growth above the viewport, measurement
    // corrections): the seam now reads scrolled-away, but the trackers are
    // stale - exactly the state roborev's race describes.
    const { result, rerender, scrollToIndex, set } = mountScroll({
      metrics: AT_BOTTOM,
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
    });
    expect(result.current.pillVisible).toBe(false);

    set(SCROLLED_AWAY); // no scroll event: the trackers do not observe this

    // The click's pre-jump measurement is authoritative: the reader is away,
    // so the pill goes on offer immediately...
    act(() => result.current.jumpToBottom());
    expect(result.current.pillVisible).toBe(true);

    // ...and an append in the landing window counts on the pill instead of
    // auto-sticking on the stale at-bottom state.
    scrollToIndex.mockClear();
    rerender({ model: model([turn("t1", ["i1"]), turn("t2", ["i2"]), turn("t3", ["i3"])]) });
    expect(scrollToIndex).not.toHaveBeenCalled();
    expect(result.current.pillCount).toBe(1);
  });
});

describe("jumpToBottom landing reliability", () => {
  test("jumpToBottom pins the scroll element to its true DOM maximum, not only the virtualizer's estimate-derived offset", () => {
    const { result, el, scrollToIndex } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
    });
    scrollToIndex.mockClear(); // drop the initial-mount positioning call

    act(() => result.current.jumpToBottom());

    // The virtualizer scroll is still requested (it engages measurement and
    // the end-anchor machinery)...
    expect(scrollToIndex).toHaveBeenCalledWith(1, { align: "end" });
    // ...and the scroll element is pinned to the TRUE bottom by real DOM
    // geometry (scrollHeight - clientHeight), exact regardless of how wrong
    // the virtualizer's estimates for unmeasured rows are.
    expect(el.scrollTop).toBe(SCROLLED_AWAY.scrollHeight - SCROLLED_AWAY.clientHeight);
  });

  // The transcript scroll guard's "pill is visible at mount" failure, root-caused
  // in headless Chrome: the virtualizer's scroll-to-end reconcile loop settles
  // after ONE frame whose target stopped moving (virtual-core 3.17
  // reconcileScroll, STABLE_FRAMES = 1), so a measurement batch landing after
  // that frame grows the content with the loop already torn down. The end-anchor
  // that is meant to hold the end then follows only part of the growth - measured
  // there as scrollHeight 17076 -> 17221 while the offset moved 16374 -> 16432,
  // leaving 87px - and 87px is far past its own 4px threshold, so it disengages
  // for good. The geometry then never moves again (the guard held it still for
  // 3s), and a session the reader has not touched sits short of the latest
  // content offering a jump-to-latest pill.
  test("content measured in below a transcript already at the bottom re-pins to the new bottom rather than reading as the reader leaving", () => {
    const { result, el, set } = mountScroll({
      metrics: { scrollTop: 16374, scrollHeight: 17076, clientHeight: 702 },
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
    });
    el.scrollTop = 16374;
    expect(result.current.pillVisible).toBe(false);

    act(() => {
      el.scrollTop = 16432;
      set({ scrollTop: 16432, scrollHeight: 17221 });
      el.dispatchEvent(new Event("scroll"));
    });

    expect(el.scrollTop).toBe(17221 - 702);
    expect(result.current.pillVisible).toBe(false);
  });

  // The window round 1's geometry-only classifier left open (roborev, medium, on
  // 448e8a4): a native scroll event can coalesce the reader's own upward delta
  // with a virtualizer correction that EXCEEDS it, so the event's net geometry -
  // more content, offset advanced - is byte-identical to a pure correction.
  // Geometry cannot tell those apart at all; only the input that produced the
  // event can, which is why the classifier now takes a reader gesture in the
  // same frame as a veto.
  test("an upward gesture coalesced with a larger forward correction leaves the reader where they scrolled", () => {
    const { result, el, set } = mountScroll({
      metrics: { scrollTop: 16374, scrollHeight: 17076, clientHeight: 702 },
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
    });
    el.scrollTop = 16374;
    expect(result.current.pillVisible).toBe(false);

    act(() => {
      el.dispatchEvent(new WheelEvent("wheel", { deltaY: -120 }));
      // The DOM and the measurement seam move TOGETHER, as they do in a
      // browser: by the time the listener runs, the event's net offset is
      // already committed. The veto's job is not to restore the pre-event
      // offset - nothing can, the reader is where the event left them - it is
      // to leave that offset alone instead of pinning it to the bottom.
      el.scrollTop = 16432;
      set({ scrollTop: 16432, scrollHeight: 17221 });
      el.dispatchEvent(new Event("scroll"));
    });

    expect(el.scrollTop).toBe(16432);
    expect(el.scrollTop).not.toBe(17221 - 702);
    expect(result.current.pillVisible).toBe(true);
  });

  test.each([
    [
      "a touch drag",
      (el: HTMLElement) => {
        el.dispatchEvent(touchEvent("touchstart", 400));
        el.dispatchEvent(touchEvent("touchmove", 460));
      },
    ],
    [
      "a pointer drag",
      (el: HTMLElement) => {
        el.dispatchEvent(pointerEvent("pointerdown", MOUSE_DOWN));
        el.dispatchEvent(pointerEvent("pointermove", MOUSE_DRAG));
      },
    ],
  ])("%s in the same frame vetoes the correction re-pin too", (_label, gesture) => {
    const { result, el, set } = mountScroll({
      metrics: { scrollTop: 16374, scrollHeight: 17076, clientHeight: 702 },
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
    });
    el.scrollTop = 16374;

    act(() => {
      gesture(el);
      el.scrollTop = 16432;
      set({ scrollTop: 16432, scrollHeight: 17221 });
      el.dispatchEvent(new Event("scroll"));
    });

    expect(el.scrollTop).toBe(16432);
    expect(result.current.pillVisible).toBe(true);
  });

  test("a transcript scroll action routed through markGesture vetoes the correction re-pin", () => {
    // The app's own Alt+Arrow scroll chords are dispatched from `window` by
    // useTranscriptScrollKeys, which then writes scrollTop directly - a port
    // listener never sees them (roborev medium 1 on f998582). So the marker is
    // exposed and called at the source instead of inferred from key names.
    const { result, el, set } = mountScroll({
      metrics: { scrollTop: 16374, scrollHeight: 17076, clientHeight: 702 },
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
    });
    el.scrollTop = 16374;

    act(() => {
      result.current.markGesture();
      el.scrollTop = 16432;
      set({ scrollTop: 16432, scrollHeight: 17221 });
      el.dispatchEvent(new Event("scroll"));
    });

    expect(el.scrollTop).toBe(16432);
    expect(result.current.pillVisible).toBe(true);
  });

  test("Space on a focused control inside the transcript is not a scroll - the correction still re-pins", () => {
    // roborev medium 2 on f998582. Space activates a focused button and types a
    // space in the ask dock's input (the port's own trailing row); neither
    // scrolls the transcript. A veto here is a FALSE veto, and a false veto is
    // not neutral - the fall-through marks the reader away from the bottom, so
    // every later correction fails the at-bottom clause and the strand this PR
    // fixes comes back for good.
    const { el, set } = mountScroll({
      metrics: { scrollTop: 16374, scrollHeight: 17076, clientHeight: 702 },
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
    });
    const input = document.createElement("input");
    el.appendChild(input);
    el.scrollTop = 16374;

    act(() => {
      input.dispatchEvent(new KeyboardEvent("keydown", { key: " ", bubbles: true }));
      el.scrollTop = 16432;
      set({ scrollTop: 16432, scrollHeight: 17221 });
      el.dispatchEvent(new Event("scroll"));
    });

    expect(el.scrollTop).toBe(17221 - 702);
  });

  test("a bare click is not a gesture - the correction still re-pins", () => {
    // The veto must stay narrow: a pointerdown with no movement - a click, or
    // the start of a text selection - leaves the mount fix working. A veto that
    // fired on it would put the strand back. (Keystrokes are no longer part of
    // this: the port has no keydown listener at all since the marker moved to
    // useTranscriptScrollKeys, which the Space test above pins.)
    const { el, set } = mountScroll({
      metrics: { scrollTop: 16374, scrollHeight: 17076, clientHeight: 702 },
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
    });
    el.scrollTop = 16374;

    act(() => {
      el.dispatchEvent(pointerEvent("pointerdown", MOUSE_DOWN));
      el.scrollTop = 16432;
      set({ scrollTop: 16432, scrollHeight: 17221 });
      el.dispatchEvent(new Event("scroll"));
    });

    expect(el.scrollTop).toBe(17221 - 702);
  });

  test("a drag released outside the transcript stops marking gestures (roborev low 1)", () => {
    // pointerdown lands on the port, but a mouse pointer gets no implicit
    // capture, so a selection drag released over the composer or another pane
    // never delivers pointerup here. Tracking "a drag is in progress" from those
    // two events alone therefore latches on forever, and every later pointermove
    // over the transcript marks a gesture - which, because a veto marks the
    // reader away from the bottom, disarms the correction for good.
    const { el, set } = mountScroll({
      metrics: { scrollTop: 16374, scrollHeight: 17076, clientHeight: 702 },
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
    });
    el.scrollTop = 16374;

    act(() => {
      el.dispatchEvent(pointerEvent("pointerdown", MOUSE_DOWN));
      // The release happens elsewhere: the port sees no pointerup at all.
    });

    act(() => {
      // A plain move with no button held - the pointer is just passing over.
      el.dispatchEvent(pointerEvent("pointermove", { ...MOUSE_DRAG, buttons: 0 }));
      el.scrollTop = 16432;
      set({ scrollTop: 16432, scrollHeight: 17221 });
      el.dispatchEvent(new Event("scroll"));
    });

    expect(el.scrollTop).toBe(17221 - 702);
  });

  test("a stalled animation frame cannot leave a gesture vetoing later corrections (roborev low 2)", () => {
    // requestAnimationFrame does not run in a hidden tab, so the frame-boundary
    // clear can be arbitrarily late. The gesture is therefore also consumed by
    // the scroll event it explains: here the gesture's own event is still at the
    // bottom (nothing to correct), and the correction that follows must re-pin.
    const raf = vi.spyOn(window, "requestAnimationFrame").mockImplementation(() => 0);
    try {
      const { el, set } = mountScroll({
        metrics: { scrollTop: 16374, scrollHeight: 17076, clientHeight: 702 },
        model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
      });
      el.scrollTop = 16374;

      act(() => {
        el.dispatchEvent(new WheelEvent("wheel", { deltaY: -120 }));
        el.dispatchEvent(new Event("scroll"));
      });

      act(() => {
        el.scrollTop = 16432;
        set({ scrollTop: 16432, scrollHeight: 17221 });
        el.dispatchEvent(new Event("scroll"));
      });

      expect(el.scrollTop).toBe(17221 - 702);
    } finally {
      raf.mockRestore();
    }
  });

  // Every marker that can fire without the port actually moving is a false-veto
  // path, and a false veto disarms the correction until the reader returns to
  // the bottom. These pin the ones that can be made exact from the event alone.
  test.each([
    ["a horizontal wheel", (el: HTMLElement) => el.dispatchEvent(new WheelEvent("wheel", { deltaX: -120, deltaY: 0 }))],
    [
      "a sideways touch drag",
      (el: HTMLElement) => {
        el.dispatchEvent(touchEvent("touchstart", 400));
        el.dispatchEvent(touchEvent("touchmove", 400));
      },
    ],
    [
      // The drag began on the transcript and left it; a later move with a
      // button still held is someone else's drag passing over, not this
      // transcript being scrolled.
      "a drag that left the transcript",
      (el: HTMLElement) => {
        el.dispatchEvent(pointerEvent("pointerdown", MOUSE_DOWN));
        el.dispatchEvent(pointerEvent("pointerleave", MOUSE_DRAG));
        el.dispatchEvent(pointerEvent("pointermove", MOUSE_DRAG));
      },
    ],
  ])("%s does not scroll the transcript - the correction still re-pins", (_label, notAScroll) => {
    const { el, set } = mountScroll({
      metrics: { scrollTop: 16374, scrollHeight: 17076, clientHeight: 702 },
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
    });
    el.scrollTop = 16374;

    act(() => {
      notAScroll(el);
      el.scrollTop = 16432;
      set({ scrollTop: 16432, scrollHeight: 17221 });
      el.dispatchEvent(new Event("scroll"));
    });

    expect(el.scrollTop).toBe(17221 - 702);
  });

  // --- a gesture that cannot move the port is not a gesture ---------------
  //
  // Over-marking is the harmful direction: one false veto records the reader as
  // away from the bottom, which disarms the correction until they return there.
  // These cover input that reaches the port but moves nothing - it is already at
  // that limit, or an independently scrollable descendant consumes it.
  const PORT_AT_BOTTOM: ScrollMetrics = { scrollTop: 16519, scrollHeight: 17221, clientHeight: 702 };
  const PORT_AFTER_GROWTH: ScrollMetrics = { scrollTop: 16577, scrollHeight: 17366, clientHeight: 702 };
  const TRUE_BOTTOM_AFTER_GROWTH = PORT_AFTER_GROWTH.scrollHeight - PORT_AFTER_GROWTH.clientHeight;
  const FITS_AT_BOTH_LIMITS: ScrollMetrics = { scrollTop: 0, scrollHeight: 702, clientHeight: 702 };

  function mountAtBottom(start: ScrollMetrics = PORT_AT_BOTTOM) {
    const { result, el, set, rerender } = mountScroll({
      metrics: start,
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
    });
    definePort(el, start);
    return { el, set, result, rerender };
  }

  /** The late measurement correction the gesture markers must not veto. */
  function landCorrection(el: HTMLElement, set: (m: Partial<ScrollMetrics>) => void) {
    definePort(el, PORT_AFTER_GROWTH);
    set(PORT_AFTER_GROWTH);
    el.dispatchEvent(new Event("scroll"));
  }

  /** Hides the document as a background tab does, returning the restore. */
  function hideDocument(): () => void {
    const original = Object.getOwnPropertyDescriptor(Document.prototype, "visibilityState");
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => "hidden" });
    return () => {
      Reflect.deleteProperty(document, "visibilityState");
      if (original) Object.defineProperty(Document.prototype, "visibilityState", original);
    };
  }

  /** Stalls animation frames as a hidden tab does, returning the restore. */
  function stallFrames(): () => void {
    const raf = vi.spyOn(window, "requestAnimationFrame").mockImplementation(() => 0);
    return () => raf.mockRestore();
  }

  test("a wheel into the bottom the port is already at marks nothing", () => {
    const { el, set } = mountAtBottom();

    act(() => {
      el.dispatchEvent(new WheelEvent("wheel", { deltaY: 120, bubbles: true }));
      landCorrection(el, set);
    });

    expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
  });

  test("a wheel into the top the port is already at marks nothing", () => {
    // A transcript that exactly fits its port is at BOTH limits at once, which
    // is the only way to be at the top with the correction still armed: a
    // scrollable port sitting at the top is not at the bottom, so wasAtBottom is
    // already false and nothing could be vetoed there anyway.
    const fits: ScrollMetrics = { scrollTop: 0, scrollHeight: 702, clientHeight: 702 };
    const { el, set } = mountAtBottom(fits);

    act(() => {
      el.dispatchEvent(new WheelEvent("wheel", { deltaY: -120, bubbles: true }));
      landCorrection(el, set);
    });

    expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
  });

  test("a wheel a nested scroller can still answer marks nothing", () => {
    const { el, set } = mountAtBottom();
    const inner = nestedScroller(el, { scrollTop: 500, scrollHeight: 2000, clientHeight: 400 });

    act(() => {
      inner.dispatchEvent(new WheelEvent("wheel", { deltaY: -120, bubbles: true }));
      landCorrection(el, set);
    });

    expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
  });

  // A nested scroller with only a FEW pixels of room is still a scroller that
  // answers the input. isAtBottom's 4px band is the safe direction on the port
  // (it under-marks), but the unsafe one here: reading "at its limit" lets the
  // walk pass, the port marks, the nested scroller eats the wheel, and the port
  // never moves - the false veto the predicate's own comment rules out.
  //
  // Reachable only downward, and only in this PR's own scenario: the port clause
  // needs room below the port, which means content grew there since the last
  // scroll event while wasAtBottom is still true.
  const NESTED_3PX_FROM_ITS_BOTTOM: ScrollMetrics = { scrollTop: 1597, scrollHeight: 2000, clientHeight: 400 };

  /** Content measured in below the port, with no scroll event yet. */
  function growBelow(el: HTMLElement, set: (m: Partial<ScrollMetrics>) => void) {
    const grown = { ...PORT_AT_BOTTOM, scrollHeight: PORT_AFTER_GROWTH.scrollHeight };
    definePort(el, grown);
    set(grown);
  }

  test("a wheel a nested scroller can still answer by 3px marks nothing", () => {
    const { el, set } = mountAtBottom();
    const inner = nestedScroller(el, NESTED_3PX_FROM_ITS_BOTTOM);

    act(() => {
      growBelow(el, set);
      inner.dispatchEvent(new WheelEvent("wheel", { deltaY: 120, bubbles: true }));
      landCorrection(el, set);
    });

    expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
  });

  test("a finger a nested scroller can still answer by 3px marks nothing", () => {
    const { el, set } = mountAtBottom();
    const inner = nestedScroller(el, NESTED_3PX_FROM_ITS_BOTTOM);

    act(() => {
      growBelow(el, set);
      // Finger moving UP pushes content down: the same direction as the wheel above.
      inner.dispatchEvent(touchEvent("touchstart", 460));
      inner.dispatchEvent(touchEvent("touchmove", 400));
      landCorrection(el, set);
    });

    expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
  });

  test("a wheel over a nested scroller at its OWN limit reaches the port and marks", () => {
    // The suppression must stay narrow: a nested scroller that cannot move in
    // this direction passes the input on, and that really is a reader scroll.
    const { el, set, result } = mountAtBottom();
    const inner = nestedScroller(el, { scrollTop: 0, scrollHeight: 2000, clientHeight: 400 });

    act(() => {
      inner.dispatchEvent(new WheelEvent("wheel", { deltaY: -120, bubbles: true }));
      landCorrection(el, set);
    });

    expect(el.scrollTop).toBe(PORT_AFTER_GROWTH.scrollTop);
    expect(result.current.pillVisible).toBe(true);
  });

  test("a finger swiping into the bottom the port is already at marks nothing", () => {
    const { el, set } = mountAtBottom();

    act(() => {
      // Finger moving UP pushes content down: scrollTop would increase.
      el.dispatchEvent(touchEvent("touchstart", 460));
      el.dispatchEvent(touchEvent("touchmove", 400));
      landCorrection(el, set);
    });

    expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
  });

  test("a finger a nested scroller can still answer marks nothing", () => {
    const { el, set } = mountAtBottom();
    const inner = nestedScroller(el, { scrollTop: 500, scrollHeight: 2000, clientHeight: 400 });

    act(() => {
      inner.dispatchEvent(touchEvent("touchstart", 400));
      inner.dispatchEvent(touchEvent("touchmove", 460));
      landCorrection(el, set);
    });

    expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
  });

  test("a horizontal swipe delivered as BOTH touch and pointer events marks nothing", () => {
    // A finger produces both streams. The touch path ignores sideways movement;
    // the pointer path must not adopt the same finger as a drag and mark it.
    const { el, set } = mountAtBottom();
    const finger: PointerEventInit = { pointerType: "touch", button: 0, buttons: 1, isPrimary: true };

    act(() => {
      el.dispatchEvent(touchEvent("touchstart", 400));
      el.dispatchEvent(pointerEvent("pointerdown", finger));
      el.dispatchEvent(touchEvent("touchmove", 400));
      el.dispatchEvent(pointerEvent("pointermove", { ...finger, button: -1 }));
      landCorrection(el, set);
    });

    expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
  });

  test("a middle-button autoscroll marks, so a correction does not snap the reader back", () => {
    // Middle-button autoscroll produces a STREAM of scroll events, so leaving it
    // unmarked is not a one-frame cost: every correction that lands while the
    // reader is autoscrolling re-pins over them.
    const { el, set, result } = mountAtBottom();

    act(() => {
      el.dispatchEvent(pointerEvent("pointerdown", MIDDLE_DOWN));
      el.dispatchEvent(pointerEvent("pointermove", MIDDLE_DRAG));
      landCorrection(el, set);
    });

    expect(el.scrollTop).toBe(PORT_AFTER_GROWTH.scrollTop);
    expect(result.current.pillVisible).toBe(true);
  });

  // Native autoscroll keeps scrolling the port while the pointer sits still, so
  // there are no further pointermoves to mark and the one from the initial move
  // has long expired. These run that expiry explicitly through the frame stub
  // rather than waiting on a real frame.
  function holdButtonThenLetTheMarkExpire(el: HTMLElement, down: PointerEventInit, drag: PointerEventInit) {
    const frames = captureFrames();
    const forMove = frames.scheduledBy(() =>
      act(() => {
        el.dispatchEvent(pointerEvent("pointerdown", down));
        el.dispatchEvent(pointerEvent("pointermove", drag));
      }),
    );
    act(() => frames.run(forMove));
    frames.restore();
  }

  test("a held middle button keeps vetoing while the pointer sits still", () => {
    const { el, set, result } = mountAtBottom();

    holdButtonThenLetTheMarkExpire(el, MIDDLE_DOWN, MIDDLE_DRAG);
    act(() => landCorrection(el, set));

    expect(el.scrollTop).toBe(PORT_AFTER_GROWTH.scrollTop);
    expect(result.current.pillVisible).toBe(true);
  });

  test("a held PRIMARY button is not a standing veto - the correction still re-pins", () => {
    // A selection drag holds the primary button for as long as the reader is
    // choosing text, and it scrolls nothing while they pause.
    const { el, set } = mountAtBottom();

    holdButtonThenLetTheMarkExpire(el, MOUSE_DOWN, MOUSE_DRAG);
    act(() => landCorrection(el, set));

    expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
  });

  test("releasing the middle button ends the standing veto", () => {
    const { el, set } = mountAtBottom();

    holdButtonThenLetTheMarkExpire(el, MIDDLE_DOWN, MIDDLE_DRAG);
    act(() => el.dispatchEvent(pointerEvent("pointerup", { ...MIDDLE_DRAG, button: 1, buttons: 0 })));
    act(() => landCorrection(el, set));

    expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
  });

  test("the window losing focus ends the standing veto", () => {
    // The release lands wherever focus went, so the port never sees pointerup.
    // Nothing else bounds this state, and every correction vetoed meanwhile
    // disarms the re-pin until the reader returns to the bottom.
    const { el, set } = mountAtBottom();

    holdButtonThenLetTheMarkExpire(el, MIDDLE_DOWN, MIDDLE_DRAG);
    act(() => window.dispatchEvent(new Event("blur")));
    act(() => landCorrection(el, set));

    expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
  });

  test("the document becoming hidden ends the standing veto", () => {
    const original = Object.getOwnPropertyDescriptor(Document.prototype, "visibilityState");
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => "hidden" });
    try {
      const { el, set } = mountAtBottom();

      holdButtonThenLetTheMarkExpire(el, MIDDLE_DOWN, MIDDLE_DRAG);
      act(() => document.dispatchEvent(new Event("visibilitychange")));
      act(() => landCorrection(el, set));

      expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
    } finally {
      Reflect.deleteProperty(document, "visibilityState");
      if (original) Object.defineProperty(Document.prototype, "visibilityState", original);
    }
  });

  // A pointer drag marks without producing any scroll event of its own - the
  // least exact marker, deliberately kept - and the clearing frame does not run
  // while the document is hidden. So a marker set just before the tab goes away
  // survives until the first scroll event after return, which after content grew
  // meanwhile is the measurement correction it then vetoes.
  //
  // requestAnimationFrame is stubbed to never fire, which is what a hidden
  // document does to it.
  function dragMarksWhileFramesAreStalled(el: HTMLElement) {
    act(() => {
      el.dispatchEvent(pointerEvent("pointerdown", MOUSE_DOWN));
      el.dispatchEvent(pointerEvent("pointermove", MOUSE_DRAG));
    });
  }

  test("a marker pending when the document goes hidden does not veto the correction after return", () => {
    const raf = vi.spyOn(window, "requestAnimationFrame").mockImplementation(() => 0);
    const original = Object.getOwnPropertyDescriptor(Document.prototype, "visibilityState");
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => "hidden" });
    try {
      const { el, set } = mountAtBottom();

      dragMarksWhileFramesAreStalled(el);
      act(() => document.dispatchEvent(new Event("visibilitychange")));
      act(() => landCorrection(el, set));

      expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
    } finally {
      Reflect.deleteProperty(document, "visibilityState");
      if (original) Object.defineProperty(Document.prototype, "visibilityState", original);
      raf.mockRestore();
    }
  });

  test("the hidden document cancels the pending clearing frame and frees its handle", () => {
    // Same reason the session switch does it: without the null, markGesture sees
    // a non-null handle on the next gesture, returns early, and that marker
    // never gets a clearing frame at all.
    const frames = captureFrames();
    const original = Object.getOwnPropertyDescriptor(Document.prototype, "visibilityState");
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => "hidden" });
    try {
      const { el, set } = mountAtBottom();

      const forFirst = frames.scheduledBy(() => dragMarksWhileFramesAreStalled(el));
      expect(forFirst).toHaveLength(1);

      act(() => document.dispatchEvent(new Event("visibilitychange")));
      expect(frames.cancelled).toContain(forFirst[0]);

      const forSecond = frames.scheduledBy(() => dragMarksWhileFramesAreStalled(el));
      expect(forSecond).toHaveLength(1);

      act(() => frames.run(forSecond));
      act(() => landCorrection(el, set));

      expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
    } finally {
      Reflect.deleteProperty(document, "visibilityState");
      if (original) Object.defineProperty(Document.prototype, "visibilityState", original);
      frames.restore();
    }
  });

  test("a visibilitychange back to visible leaves a pending marker alone", () => {
    // The counterpart of the standing-veto control below: the marker's clear is
    // for the hidden edge too, not for any visibilitychange.
    const raf = vi.spyOn(window, "requestAnimationFrame").mockImplementation(() => 0);
    try {
      const { el, set, result } = mountAtBottom();

      dragMarksWhileFramesAreStalled(el);
      act(() => document.dispatchEvent(new Event("visibilitychange")));
      act(() => landCorrection(el, set));

      expect(el.scrollTop).toBe(PORT_AFTER_GROWTH.scrollTop);
      expect(result.current.pillVisible).toBe(true);
    } finally {
      raf.mockRestore();
    }
  });

  test("a visibilitychange back to visible does NOT end the standing veto", () => {
    // The clear is for the hidden edge only: a tab coming back to the front
    // while the reader still holds the button is still an autoscroll.
    const { el, set, result } = mountAtBottom();

    holdButtonThenLetTheMarkExpire(el, MIDDLE_DOWN, MIDDLE_DRAG);
    act(() => document.dispatchEvent(new Event("visibilitychange")));
    act(() => landCorrection(el, set));

    expect(el.scrollTop).toBe(PORT_AFTER_GROWTH.scrollTop);
    expect(result.current.pillVisible).toBe(true);
  });

  test("a move that no longer carries the middle button ends the standing veto", () => {
    // The release can arrive as a plain move whose buttons have dropped the
    // middle bit, with no pointerup on the port at all.
    const { el, set } = mountAtBottom();

    holdButtonThenLetTheMarkExpire(el, MIDDLE_DOWN, MIDDLE_DRAG);
    act(() => el.dispatchEvent(pointerEvent("pointermove", { ...MIDDLE_DRAG, buttons: 0 })));
    act(() => landCorrection(el, set));

    expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
  });

  test("a ctrl-wheel is zoom, not a scroll - the correction still re-pins", () => {
    // Browser zoom, and what a macOS trackpad pinch arrives as. It never moves
    // the port, so marking it is pure over-marking.
    const { el, set } = mountAtBottom();

    act(() => {
      el.dispatchEvent(new WheelEvent("wheel", { deltaY: -120, ctrlKey: true, bubbles: true }));
      landCorrection(el, set);
    });

    expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
  });

  test("a shift-wheel is horizontal - the correction still re-pins", () => {
    // Shift+wheel scrolls horizontally, and engines differ on how they say so:
    // some zero deltaY and fill deltaX, others keep a non-zero deltaY with
    // shiftKey set. The port is overflow-x:clip (virtuallist.module.css), so
    // horizontal input moves it in neither case.
    const { el, set } = mountAtBottom();

    act(() => {
      el.dispatchEvent(new WheelEvent("wheel", { deltaY: -120, shiftKey: true, bubbles: true }));
      landCorrection(el, set);
    });

    expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
  });

  test("a wheel a descendant already claimed does not reach the port - the correction still re-pins", () => {
    const { el, set } = mountAtBottom();
    // A plain child, deliberately not a scroller: the nested walk must not be
    // what saves this, or the test would pass for the wrong reason.
    const child = document.createElement("div");
    el.appendChild(child);
    child.addEventListener("wheel", (event) => event.preventDefault());

    act(() => {
      child.dispatchEvent(new WheelEvent("wheel", { deltaY: -120, bubbles: true, cancelable: true }));
      landCorrection(el, set);
    });

    expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
  });

  test("the same wheel from the same child, unclaimed, DOES mark", () => {
    // The sibling of the case above, and what makes its point self-verifying:
    // the child is not a scroller, so the nested walk is not what suppressed
    // that one - preventDefault was.
    const { el, set, result } = mountAtBottom();
    const child = document.createElement("div");
    el.appendChild(child);

    act(() => {
      child.dispatchEvent(new WheelEvent("wheel", { deltaY: -120, bubbles: true, cancelable: true }));
      landCorrection(el, set);
    });

    expect(el.scrollTop).toBe(PORT_AFTER_GROWTH.scrollTop);
    expect(result.current.pillVisible).toBe(true);
  });

  test("a secondary-button drag cannot inherit a primary drag the port never saw end", () => {
    // The drag flag is set for the primary button and read on any move with a
    // button held, so a secondary drag can pick up a primary drag that was never
    // ended here. Getting there needs the port to miss the release: press
    // primary inside it, lose focus with the cursor still and inside (no
    // pointerup, no pointerleave, no button-free move), release elsewhere, come
    // back and drag with the right button.
    const { el, set } = mountAtBottom();

    act(() => {
      el.dispatchEvent(pointerEvent("pointerdown", MOUSE_DOWN));
      window.dispatchEvent(new Event("blur"));
    });

    act(() => {
      const right: PointerEventInit = { pointerType: "mouse", button: 2, buttons: 2, isPrimary: true };
      el.dispatchEvent(pointerEvent("pointerdown", right));
      el.dispatchEvent(pointerEvent("pointermove", { ...right, button: -1 }));
      landCorrection(el, set);
    });

    expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
  });

  test("a right-button drag marks nothing", () => {
    const { el, set } = mountAtBottom();
    const right: PointerEventInit = { pointerType: "mouse", button: 2, buttons: 2, isPrimary: true };

    act(() => {
      el.dispatchEvent(pointerEvent("pointerdown", right));
      el.dispatchEvent(pointerEvent("pointermove", { ...right, button: -1 }));
      landCorrection(el, set);
    });

    expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
  });

  test.each([
    { end: "touchend", detached: false },
    { end: "touchend", detached: true },
    { end: "touchcancel", detached: true },
  ])("a new outside touch does not inherit the previous touch after %o", ({ end, detached }) => {
    const { el, set } = mountAtBottom();
    const row = el.appendChild(document.createElement("div"));

    act(() => {
      row.dispatchEvent(touchEvent("touchstart", 400));
      row.dispatchEvent(touchEvent("touchmove", 460));
      // A scroll event that is not a correction consumes that legitimate mark.
      el.dispatchEvent(new Event("scroll"));
      if (detached) row.remove();
      row.dispatchEvent(touchEvent(end, 460));
    });

    act(() => {
      el.dispatchEvent(touchEvent("touchmove", 500));
      landCorrection(el, set);
    });

    expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
  });

  test("a touch that ends with only a pointer-up delivered does not mark a later start-less move", () => {
    const { el, set } = mountAtBottom();

    act(() => {
      el.dispatchEvent(touchEvent("touchstart", 400));
      el.dispatchEvent(touchEvent("touchmove", 460));
      // A touch's start target can leave the tree mid-gesture (VirtualList
      // unmounts rows under the finger), so its touchend never reaches this
      // port while the pointer end still can. Without that clear the recorded
      // Y survives and the next move that reaches this port is fabricated into
      // a mark.
      el.dispatchEvent(new Event("scroll"));
      el.dispatchEvent(pointerEvent("pointerup", { pointerType: "touch", button: 0, buttons: 0, isPrimary: true }));
    });

    act(() => {
      el.dispatchEvent(touchEvent("touchmove", 500));
      landCorrection(el, set);
    });

    expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
  });

  // --- a session switch is nobody's gesture -------------------------------
  //
  // A marker exists to veto the event its own gesture caused. The first scroll
  // event a newly-opened session gets is its mount's scroll-to-end - the most
  // consequential one it will ever get, and the one this PR exists to land at
  // the true bottom. No gesture aimed at the previous transcript can be
  // responsible for it, so a switch must not leave a marker standing.
  //
  // requestAnimationFrame is stubbed out in these: the clearing frame not having
  // run is exactly the reachable window (a wheel and a sidebar click in one
  // frame, or a wheel just as the tab is hidden, where rAF does not run at all).
  function mountSwitchable() {
    const { rerender, el, set } = mountScroll({
      metrics: PORT_AT_BOTTOM,
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
    });
    definePort(el, PORT_AT_BOTTOM);
    return { el, set, rerender };
  }

  test.each([
    ["a wheel", (el: HTMLElement) => el.dispatchEvent(new WheelEvent("wheel", { deltaY: -120, bubbles: true }))],
    [
      "a finger",
      (el: HTMLElement) => {
        el.dispatchEvent(touchEvent("touchstart", 400));
        el.dispatchEvent(touchEvent("touchmove", 460));
      },
    ],
    [
      "a mouse drag",
      (el: HTMLElement) => {
        el.dispatchEvent(pointerEvent("pointerdown", MOUSE_DOWN));
        el.dispatchEvent(pointerEvent("pointermove", MOUSE_DRAG));
      },
    ],
  ])("%s left pending by a session switch does not veto the new session's correction", (_label, gesture) => {
    const raf = vi.spyOn(window, "requestAnimationFrame").mockImplementation(() => 0);
    try {
      const { el, set, rerender } = mountSwitchable();

      act(() => gesture(el));
      act(() => rerender({ ref: "ref_b" }));
      act(() => landCorrection(el, set));

      expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
    } finally {
      raf.mockRestore();
    }
  });

  // The no-op stub the cases above use never schedules a frame, so it cannot see
  // the other half of the switch's cleanup: cancelling the old session's
  // clearing frame AND nulling its handle, so the new session's first gesture
  // can schedule a frame of its own. Without the null, markGesture sees a
  // non-null handle, returns early, and session B's marker is never cleared at
  // all - a permanently pending veto, the failure this PR exists to prevent.
  // So this case uses captureFrames, which keeps the callbacks.

  test("a session switch cancels the old clearing frame and lets the new session schedule its own", () => {
    const frames = captureFrames();
    try {
      const { el, set, rerender } = mountSwitchable();
      const wheelUp = () => el.dispatchEvent(new WheelEvent("wheel", { deltaY: -120, bubbles: true }));

      const forA = frames.scheduledBy(() => act(() => wheelUp()));
      expect(forA).toHaveLength(1);

      act(() => rerender({ ref: "ref_b" }));
      expect(frames.cancelled).toContain(forA[0]);

      // The handle was nulled too, so this gesture gets a frame of its own.
      const forB = frames.scheduledBy(() => act(() => wheelUp()));
      expect(forB).toHaveLength(1);

      act(() => frames.run(forB));
      act(() => landCorrection(el, set));

      expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
    } finally {
      frames.restore();
    }
  });

  test("a session switch ends a drag in progress, so a later move marks nothing", () => {
    const raf = vi.spyOn(window, "requestAnimationFrame").mockImplementation(() => 0);
    try {
      const { el, set, rerender } = mountSwitchable();

      act(() => el.dispatchEvent(pointerEvent("pointerdown", MOUSE_DOWN)));
      act(() => rerender({ ref: "ref_b" }));
      act(() => {
        // The button is still down, but this drag belongs to the session that
        // is no longer on screen.
        el.dispatchEvent(pointerEvent("pointermove", MOUSE_DRAG));
        landCorrection(el, set);
      });

      expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
    } finally {
      raf.mockRestore();
    }
  });

  test("a session switch forgets the touch position, so a move with no start marks nothing", () => {
    const raf = vi.spyOn(window, "requestAnimationFrame").mockImplementation(() => 0);
    try {
      const { el, set, rerender } = mountSwitchable();

      act(() => el.dispatchEvent(touchEvent("touchstart", 400)));
      act(() => rerender({ ref: "ref_b" }));
      act(() => {
        el.dispatchEvent(touchEvent("touchmove", 460));
        landCorrection(el, set);
      });

      expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
    } finally {
      raf.mockRestore();
    }
  });

  test("a reader scrolling back while content is still measuring in keeps their position and gets the pill", () => {
    // The same growth, but the offset moved BACKWARDS - only the reader moves a
    // transcript away from the bottom, so this must not be re-pinned. This is
    // the discriminator the correction above turns on; without it the correction
    // would fire on any scroll-away that happened to carry grown geometry.
    const { result, el, set } = mountScroll({
      metrics: { scrollTop: 16374, scrollHeight: 17076, clientHeight: 702 },
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
    });
    el.scrollTop = 12000;

    act(() => {
      set({ scrollTop: 12000, scrollHeight: 17221 });
      el.dispatchEvent(new Event("scroll"));
    });

    expect(el.scrollTop).toBe(12000);
    expect(result.current.pillVisible).toBe(true);
  });

  test("a scroll port that changed size is not a content correction - the reader keeps the pill", () => {
    // The correction above reads "more content in the same box". A clientHeight
    // that moved means the box itself changed (a resized pane, or geometry
    // measured for the first time), which this must not silently re-pin away
    // from: the reader ends up away from the bottom and needs the offer.
    const { result, el, set } = mountScroll({
      metrics: { scrollTop: 16374, scrollHeight: 17076, clientHeight: 702 },
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
    });
    el.scrollTop = 16374;

    act(() => {
      set({ scrollHeight: 17221, clientHeight: 400 });
      el.dispatchEvent(new Event("scroll"));
    });

    expect(el.scrollTop).toBe(16374);
    expect(result.current.pillVisible).toBe(true);
  });

  test("the error-anchor jump does NOT pin to the bottom - it lands on the failed turn", () => {
    const { result, rerender, el } = mountScroll({ metrics: SCROLLED_AWAY, model: model([turn("t1", ["i1"])]) });
    rerender({ model: model([turn("t1", ["i1"]), turn("t2", ["i2"], { status: "failed" })]) });
    expect(result.current.pillError).toBe(true);

    act(() => result.current.jumpToBottom());

    expect(el.scrollTop).toBe(0);
  });

  type MountedScroll = ReturnType<typeof mountAtBottom>;
  type GestureInput = MountedScroll & { target: HTMLElement };
  type GestureRow = [
    name: string,
    start: ScrollMetrics,
    prepare: ((mounted: MountedScroll, cleanup: (restore: () => void) => void) => HTMLElement | undefined) | undefined,
    input: (context: GestureInput) => void,
    expectedScrollTop: number,
    expectedPillVisible: boolean,
  ];

  // Every reader gesture lands, then the late measurement correction arrives.
  // A gesture that marks leaves the port at the event's own offset (16577)
  // with the pill; one that does not marks nothing and the correction re-pins
  // to the true bottom (17366 - 702 = 16664). Each row pins its own branch in
  // useReaderGestures.ts.
  test.each([
    // The window round 1's geometry-only classifier left open (roborev, medium,
    // on 448e8a4): a native scroll event can coalesce the reader's own upward
    // delta with a virtualizer correction that EXCEEDS it, so the event's net
    // geometry - more content, offset advanced - is byte-identical to a pure
    // correction. Geometry cannot tell those apart at all; only the input that
    // produced the event can, which is why the classifier now takes a reader
    // gesture in the same frame as a veto.
    [
      "an upward gesture coalesced with a larger forward correction leaves the reader where they scrolled",
      PORT_AT_BOTTOM,
      undefined,
      ({ el }) => el.dispatchEvent(new WheelEvent("wheel", { deltaY: -120, bubbles: true })),
      16577,
      true,
    ],
    [
      "a touch drag in the same frame vetoes the correction re-pin too",
      PORT_AT_BOTTOM,
      undefined,
      ({ el }) => {
        el.dispatchEvent(touchEvent("touchstart", 400));
        el.dispatchEvent(touchEvent("touchmove", 460));
      },
      16577,
      true,
    ],
    [
      "a pointer drag in the same frame vetoes the correction re-pin too",
      PORT_AT_BOTTOM,
      undefined,
      ({ el }) => {
        el.dispatchEvent(pointerEvent("pointerdown", MOUSE_DOWN));
        el.dispatchEvent(pointerEvent("pointermove", MOUSE_DRAG));
      },
      16577,
      true,
    ],
    // The app's own Alt+Arrow scroll chords are dispatched from `window` by
    // useTranscriptScrollKeys, which then writes scrollTop directly - a port
    // listener never sees them (roborev medium 1 on f998582). So the marker is
    // exposed and called at the source instead of inferred from key names.
    [
      "a transcript scroll action routed through markGesture vetoes the correction re-pin",
      PORT_AT_BOTTOM,
      undefined,
      ({ result }) => result.current.markGesture(),
      16577,
      true,
    ],
    // roborev medium 2 on f998582. Space activates a focused button and types a
    // space in the ask dock's input (the port's own trailing row); neither
    // scrolls the transcript. A veto here is a FALSE veto, and a false veto is
    // not neutral - the fall-through marks the reader away from the bottom, so
    // every later correction fails the at-bottom clause and the strand this PR
    // fixes comes back for good.
    [
      "Space on a focused control inside the transcript is not a scroll - the correction still re-pins",
      PORT_AT_BOTTOM,
      (mounted) => {
        const input = document.createElement("input");
        mounted.el.appendChild(input);
        return input;
      },
      ({ target }) => target.dispatchEvent(new KeyboardEvent("keydown", { key: " ", bubbles: true })),
      16664,
      false,
    ],
    // The veto must stay narrow: a pointerdown with no movement - a click, or
    // the start of a text selection - leaves the mount fix working. A veto that
    // fired on it would put the strand back. (Keystrokes are no longer part of
    // this: the port has no keydown listener at all since the marker moved to
    // useTranscriptScrollKeys, which the Space test above pins.)
    [
      "a bare click is not a gesture - the correction still re-pins",
      PORT_AT_BOTTOM,
      undefined,
      ({ el }) => el.dispatchEvent(pointerEvent("pointerdown", MOUSE_DOWN)),
      16664,
      false,
    ],
    // pointerdown lands on the port, but a mouse pointer gets no implicit
    // capture, so a selection drag released over the composer or another pane
    // never delivers pointerup here. Tracking "a drag is in progress" from those
    // two events alone therefore latches on forever, and every later pointermove
    // over the transcript marks a gesture - which, because a veto marks the
    // reader away from the bottom, disarms the correction for good.
    [
      "a drag released outside the transcript stops marking gestures",
      PORT_AT_BOTTOM,
      undefined,
      ({ el }) => {
        el.dispatchEvent(pointerEvent("pointerdown", MOUSE_DOWN));
        // The release happens elsewhere: the port sees no pointerup at all.
        // A plain move with no button held - the pointer is just passing over.
        el.dispatchEvent(pointerEvent("pointermove", { ...MOUSE_DRAG, buttons: 0 }));
      },
      16664,
      false,
    ],
    // requestAnimationFrame does not run in a hidden tab, so the frame-boundary
    // clear can be arbitrarily late. The gesture is therefore also consumed by
    // the scroll event it explains: here the gesture's own event is still at the
    // bottom (nothing to correct), and the correction that follows must re-pin.
    [
      "a stalled animation frame cannot leave a gesture vetoing later corrections",
      PORT_AT_BOTTOM,
      (_mounted, cleanup) => {
        cleanup(stallFrames());
        return undefined;
      },
      ({ el }) => {
        el.dispatchEvent(new WheelEvent("wheel", { deltaY: -120 }));
        el.dispatchEvent(new Event("scroll"));
      },
      16664,
      false,
    ],
    // Every marker that can fire without the port actually moving is a false-veto
    // path, and a false veto disarms the correction until the reader returns to
    // the bottom. These pin the ones that can be made exact from the event alone.
    [
      "a horizontal wheel does not scroll the transcript - the correction still re-pins",
      PORT_AT_BOTTOM,
      undefined,
      ({ el }) => el.dispatchEvent(new WheelEvent("wheel", { deltaX: -120, deltaY: 0 })),
      16664,
      false,
    ],
    [
      "a sideways touch drag does not scroll the transcript - the correction still re-pins",
      PORT_AT_BOTTOM,
      undefined,
      ({ el }) => {
        el.dispatchEvent(touchEvent("touchstart", 400));
        el.dispatchEvent(touchEvent("touchmove", 400));
      },
      16664,
      false,
    ],
    // The drag began on the transcript and left it; a later move with a
    // button still held is someone else's drag passing over, not this
    // transcript being scrolled.
    [
      "a drag that left the transcript does not scroll the transcript - the correction still re-pins",
      PORT_AT_BOTTOM,
      undefined,
      ({ el }) => {
        el.dispatchEvent(pointerEvent("pointerdown", MOUSE_DOWN));
        el.dispatchEvent(pointerEvent("pointerleave", MOUSE_DRAG));
        el.dispatchEvent(pointerEvent("pointermove", MOUSE_DRAG));
      },
      16664,
      false,
    ],
    [
      "a wheel into the bottom the port is already at marks nothing",
      PORT_AT_BOTTOM,
      undefined,
      ({ el }) => el.dispatchEvent(new WheelEvent("wheel", { deltaY: 120, bubbles: true })),
      16664,
      false,
    ],
    // A transcript that exactly fits its port is at BOTH limits at once, which
    // is the only way to be at the top with the correction still armed: a
    // scrollable port sitting at the top is not at the bottom, so wasAtBottom is
    // already false and nothing could be vetoed there anyway.
    [
      "a wheel into the top the port is already at marks nothing",
      FITS_AT_BOTH_LIMITS,
      undefined,
      ({ el }) => el.dispatchEvent(new WheelEvent("wheel", { deltaY: -120, bubbles: true })),
      16664,
      false,
    ],
    [
      "a wheel a nested scroller can still answer marks nothing",
      PORT_AT_BOTTOM,
      (mounted) => nestedScroller(mounted.el, { scrollTop: 500, scrollHeight: 2000, clientHeight: 400 }),
      ({ target }) => target.dispatchEvent(new WheelEvent("wheel", { deltaY: -120, bubbles: true })),
      16664,
      false,
    ],
    [
      "a wheel a nested scroller can still answer by 3px marks nothing",
      PORT_AT_BOTTOM,
      (mounted) => {
        growBelow(mounted.el, mounted.set);
        return nestedScroller(mounted.el, NESTED_3PX_FROM_ITS_BOTTOM);
      },
      ({ target }) => target.dispatchEvent(new WheelEvent("wheel", { deltaY: 120, bubbles: true })),
      16664,
      false,
    ],
    [
      "a finger a nested scroller can still answer by 3px marks nothing",
      PORT_AT_BOTTOM,
      (mounted) => {
        growBelow(mounted.el, mounted.set);
        return nestedScroller(mounted.el, NESTED_3PX_FROM_ITS_BOTTOM);
      },
      ({ target }) => {
        // Finger moving UP pushes content down: the same direction as the wheel above.
        target.dispatchEvent(touchEvent("touchstart", 460));
        target.dispatchEvent(touchEvent("touchmove", 400));
      },
      16664,
      false,
    ],
    // The suppression must stay narrow: a nested scroller that cannot move in
    // this direction passes the input on, and that really is a reader scroll.
    [
      "a wheel over a nested scroller at its OWN limit reaches the port and marks",
      PORT_AT_BOTTOM,
      (mounted) => nestedScroller(mounted.el, { scrollTop: 0, scrollHeight: 2000, clientHeight: 400 }),
      ({ target }) => target.dispatchEvent(new WheelEvent("wheel", { deltaY: -120, bubbles: true })),
      16577,
      true,
    ],
    [
      "a finger swiping into the bottom the port is already at marks nothing",
      PORT_AT_BOTTOM,
      undefined,
      ({ el }) => {
        // Finger moving UP pushes content down: scrollTop would increase.
        el.dispatchEvent(touchEvent("touchstart", 460));
        el.dispatchEvent(touchEvent("touchmove", 400));
      },
      16664,
      false,
    ],
    [
      "a finger a nested scroller can still answer marks nothing",
      PORT_AT_BOTTOM,
      (mounted) => nestedScroller(mounted.el, { scrollTop: 500, scrollHeight: 2000, clientHeight: 400 }),
      ({ target }) => {
        target.dispatchEvent(touchEvent("touchstart", 400));
        target.dispatchEvent(touchEvent("touchmove", 460));
      },
      16664,
      false,
    ],
    // A finger produces both streams. The touch path ignores sideways movement;
    // the pointer path must not adopt the same finger as a drag and mark it.
    [
      "a horizontal swipe delivered as BOTH touch and pointer events marks nothing",
      PORT_AT_BOTTOM,
      undefined,
      ({ el }) => {
        const finger: PointerEventInit = { pointerType: "touch", button: 0, buttons: 1, isPrimary: true };
        el.dispatchEvent(touchEvent("touchstart", 400));
        el.dispatchEvent(pointerEvent("pointerdown", finger));
        el.dispatchEvent(touchEvent("touchmove", 400));
        el.dispatchEvent(pointerEvent("pointermove", { ...finger, button: -1 }));
      },
      16664,
      false,
    ],
    // Middle-button autoscroll produces a STREAM of scroll events, so leaving it
    // unmarked is not a one-frame cost: every correction that lands while the
    // reader is autoscrolling re-pins over them.
    [
      "a middle-button autoscroll marks, so a correction does not snap the reader back",
      PORT_AT_BOTTOM,
      undefined,
      ({ el }) => {
        el.dispatchEvent(pointerEvent("pointerdown", MIDDLE_DOWN));
        el.dispatchEvent(pointerEvent("pointermove", MIDDLE_DRAG));
      },
      16577,
      true,
    ],
    [
      "a held middle button keeps vetoing while the pointer sits still",
      PORT_AT_BOTTOM,
      (mounted) => {
        holdButtonThenLetTheMarkExpire(mounted.el, MIDDLE_DOWN, MIDDLE_DRAG);
        return undefined;
      },
      () => {},
      16577,
      true,
    ],
    // A selection drag holds the primary button for as long as the reader is
    // choosing text, and it scrolls nothing while they pause.
    [
      "a held PRIMARY button is not a standing veto - the correction still re-pins",
      PORT_AT_BOTTOM,
      (mounted) => {
        holdButtonThenLetTheMarkExpire(mounted.el, MOUSE_DOWN, MOUSE_DRAG);
        return undefined;
      },
      () => {},
      16664,
      false,
    ],
    [
      "releasing the middle button ends the standing veto",
      PORT_AT_BOTTOM,
      (mounted) => {
        holdButtonThenLetTheMarkExpire(mounted.el, MIDDLE_DOWN, MIDDLE_DRAG);
        return undefined;
      },
      ({ el }) => el.dispatchEvent(pointerEvent("pointerup", { ...MIDDLE_DRAG, button: 1, buttons: 0 })),
      16664,
      false,
    ],
    // The release lands wherever focus went, so the port never sees pointerup.
    // Nothing else bounds this state, and every correction vetoed meanwhile
    // disarms the re-pin until the reader returns to the bottom.
    [
      "the window losing focus ends the standing veto",
      PORT_AT_BOTTOM,
      (mounted) => {
        holdButtonThenLetTheMarkExpire(mounted.el, MIDDLE_DOWN, MIDDLE_DRAG);
        return undefined;
      },
      () => window.dispatchEvent(new Event("blur")),
      16664,
      false,
    ],
    [
      "the document becoming hidden ends the standing veto",
      PORT_AT_BOTTOM,
      (mounted, cleanup) => {
        cleanup(hideDocument());
        holdButtonThenLetTheMarkExpire(mounted.el, MIDDLE_DOWN, MIDDLE_DRAG);
        return undefined;
      },
      () => document.dispatchEvent(new Event("visibilitychange")),
      16664,
      false,
    ],
    // A pointer drag marks without producing any scroll event of its own - the
    // least exact marker, deliberately kept - and the clearing frame does not run
    // while the document is hidden. So a marker set just before the tab goes away
    // survives until the first scroll event after return, which after content grew
    // meanwhile is the measurement correction it then vetoes.
    //
    // requestAnimationFrame is stubbed to never fire, which is what a hidden
    // document does to it.
    [
      "a marker pending when the document goes hidden does not veto the correction after return",
      PORT_AT_BOTTOM,
      (mounted, cleanup) => {
        cleanup(stallFrames());
        cleanup(hideDocument());
        dragMarksWhileFramesAreStalled(mounted.el);
        return undefined;
      },
      () => document.dispatchEvent(new Event("visibilitychange")),
      16664,
      false,
    ],
    // The counterpart of the standing-veto control below: the marker's clear is
    // for the hidden edge too, not for any visibilitychange.
    [
      "a visibilitychange back to visible leaves a pending marker alone",
      PORT_AT_BOTTOM,
      (mounted, cleanup) => {
        cleanup(stallFrames());
        dragMarksWhileFramesAreStalled(mounted.el);
        return undefined;
      },
      () => document.dispatchEvent(new Event("visibilitychange")),
      16577,
      true,
    ],
    // The clear is for the hidden edge only: a tab coming back to the front
    // while the reader still holds the button is still an autoscroll.
    [
      "a visibilitychange back to visible does NOT end the standing veto",
      PORT_AT_BOTTOM,
      (mounted) => {
        holdButtonThenLetTheMarkExpire(mounted.el, MIDDLE_DOWN, MIDDLE_DRAG);
        return undefined;
      },
      () => document.dispatchEvent(new Event("visibilitychange")),
      16577,
      true,
    ],
    // The release can arrive as a plain move whose buttons have dropped the
    // middle bit, with no pointerup on the port at all.
    [
      "a move that no longer carries the middle button ends the standing veto",
      PORT_AT_BOTTOM,
      (mounted) => {
        holdButtonThenLetTheMarkExpire(mounted.el, MIDDLE_DOWN, MIDDLE_DRAG);
        return undefined;
      },
      ({ el }) => el.dispatchEvent(pointerEvent("pointermove", { ...MIDDLE_DRAG, buttons: 0 })),
      16664,
      false,
    ],
    // Browser zoom, and what a macOS trackpad pinch arrives as. It never moves
    // the port, so marking it is pure over-marking.
    [
      "a ctrl-wheel is zoom, not a scroll - the correction still re-pins",
      PORT_AT_BOTTOM,
      undefined,
      ({ el }) => el.dispatchEvent(new WheelEvent("wheel", { deltaY: -120, ctrlKey: true, bubbles: true })),
      16664,
      false,
    ],
    // Shift+wheel scrolls horizontally, and engines differ on how they say so:
    // some zero deltaY and fill deltaX, others keep a non-zero deltaY with
    // shiftKey set. The port is overflow-x:clip (virtuallist.module.css), so
    // horizontal input moves it in neither case.
    [
      "a shift-wheel is horizontal - the correction still re-pins",
      PORT_AT_BOTTOM,
      undefined,
      ({ el }) => el.dispatchEvent(new WheelEvent("wheel", { deltaY: -120, shiftKey: true, bubbles: true })),
      16664,
      false,
    ],
    // A plain child, deliberately not a scroller: the nested walk must not be
    // what saves this, or the test would pass for the wrong reason.
    [
      "a wheel a descendant already claimed does not reach the port - the correction still re-pins",
      PORT_AT_BOTTOM,
      undefined,
      ({ el }) => {
        const child = document.createElement("div");
        el.appendChild(child);
        child.addEventListener("wheel", (event) => event.preventDefault());
        child.dispatchEvent(new WheelEvent("wheel", { deltaY: -120, bubbles: true, cancelable: true }));
      },
      16664,
      false,
    ],
    // The sibling of the case above, and what makes its point self-verifying:
    // the child is not a scroller, so the nested walk is not what suppressed
    // that one - preventDefault was.
    [
      "the same wheel from the same child, unclaimed, DOES mark",
      PORT_AT_BOTTOM,
      undefined,
      ({ el }) => {
        const child = document.createElement("div");
        el.appendChild(child);
        child.dispatchEvent(new WheelEvent("wheel", { deltaY: -120, bubbles: true, cancelable: true }));
      },
      16577,
      true,
    ],
    // The drag flag is set for the primary button and read on any move with a
    // button held, so a secondary drag can pick up a primary drag that was never
    // ended here. Getting there needs the port to miss the release: press
    // primary inside it, lose focus with the cursor still and inside (no
    // pointerup, no pointerleave, no button-free move), release elsewhere, come
    // back and drag with the right button.
    [
      "a secondary-button drag cannot inherit a primary drag the port never saw end",
      PORT_AT_BOTTOM,
      undefined,
      ({ el }) => {
        el.dispatchEvent(pointerEvent("pointerdown", MOUSE_DOWN));
        window.dispatchEvent(new Event("blur"));
        const right: PointerEventInit = { pointerType: "mouse", button: 2, buttons: 2, isPrimary: true };
        el.dispatchEvent(pointerEvent("pointerdown", right));
        el.dispatchEvent(pointerEvent("pointermove", { ...right, button: -1 }));
      },
      16664,
      false,
    ],
    [
      "a right-button drag marks nothing",
      PORT_AT_BOTTOM,
      undefined,
      ({ el }) => {
        const right: PointerEventInit = { pointerType: "mouse", button: 2, buttons: 2, isPrimary: true };
        el.dispatchEvent(pointerEvent("pointerdown", right));
        el.dispatchEvent(pointerEvent("pointermove", { ...right, button: -1 }));
      },
      16664,
      false,
    ],
    [
      "a new outside touch does not inherit the previous touch after an attached row's touchend",
      PORT_AT_BOTTOM,
      undefined,
      ({ el }) => {
        const row = el.appendChild(document.createElement("div"));
        row.dispatchEvent(touchEvent("touchstart", 400));
        row.dispatchEvent(touchEvent("touchmove", 460));
        // A scroll event that is not a correction consumes that legitimate mark.
        el.dispatchEvent(new Event("scroll"));
        row.dispatchEvent(touchEvent("touchend", 460));
        el.dispatchEvent(touchEvent("touchmove", 500));
      },
      16664,
      false,
    ],
    [
      "a new outside touch does not inherit the previous touch after a detached row's touchend",
      PORT_AT_BOTTOM,
      undefined,
      ({ el }) => {
        const row = el.appendChild(document.createElement("div"));
        row.dispatchEvent(touchEvent("touchstart", 400));
        row.dispatchEvent(touchEvent("touchmove", 460));
        // A scroll event that is not a correction consumes that legitimate mark.
        el.dispatchEvent(new Event("scroll"));
        row.remove();
        row.dispatchEvent(touchEvent("touchend", 460));
        el.dispatchEvent(touchEvent("touchmove", 500));
      },
      16664,
      false,
    ],
    [
      "a new outside touch does not inherit the previous touch after a detached row's touchcancel",
      PORT_AT_BOTTOM,
      undefined,
      ({ el }) => {
        const row = el.appendChild(document.createElement("div"));
        row.dispatchEvent(touchEvent("touchstart", 400));
        row.dispatchEvent(touchEvent("touchmove", 460));
        // A scroll event that is not a correction consumes that legitimate mark.
        el.dispatchEvent(new Event("scroll"));
        row.remove();
        row.dispatchEvent(touchEvent("touchcancel", 460));
        el.dispatchEvent(touchEvent("touchmove", 500));
      },
      16664,
      false,
    ],
    [
      "a touch that ends with only a pointer-up delivered does not mark a later start-less move",
      PORT_AT_BOTTOM,
      undefined,
      ({ el }) => {
        el.dispatchEvent(touchEvent("touchstart", 400));
        el.dispatchEvent(touchEvent("touchmove", 460));
        // A touch's start target can leave the tree mid-gesture (VirtualList
        // unmounts rows under the finger), so its touchend never reaches this
        // port while the pointer end still can. Without that clear the recorded
        // Y survives and the next move that reaches this port is fabricated into
        // a mark.
        el.dispatchEvent(new Event("scroll"));
        el.dispatchEvent(pointerEvent("pointerup", { pointerType: "touch", button: 0, buttons: 0, isPrimary: true }));
        el.dispatchEvent(touchEvent("touchmove", 500));
      },
      16664,
      false,
    ],
    [
      "a wheel left pending by a session switch does not veto the new session's correction",
      PORT_AT_BOTTOM,
      (mounted, cleanup) => {
        cleanup(stallFrames());
        act(() => mounted.el.dispatchEvent(new WheelEvent("wheel", { deltaY: -120, bubbles: true })));
        act(() => mounted.rerender({ ref: "ref_b" }));
        return undefined;
      },
      () => {},
      16664,
      false,
    ],
    [
      "a finger left pending by a session switch does not veto the new session's correction",
      PORT_AT_BOTTOM,
      (mounted, cleanup) => {
        cleanup(stallFrames());
        act(() => {
          mounted.el.dispatchEvent(touchEvent("touchstart", 400));
          mounted.el.dispatchEvent(touchEvent("touchmove", 460));
        });
        act(() => mounted.rerender({ ref: "ref_b" }));
        return undefined;
      },
      () => {},
      16664,
      false,
    ],
    [
      "a mouse drag left pending by a session switch does not veto the new session's correction",
      PORT_AT_BOTTOM,
      (mounted, cleanup) => {
        cleanup(stallFrames());
        act(() => {
          mounted.el.dispatchEvent(pointerEvent("pointerdown", MOUSE_DOWN));
          mounted.el.dispatchEvent(pointerEvent("pointermove", MOUSE_DRAG));
        });
        act(() => mounted.rerender({ ref: "ref_b" }));
        return undefined;
      },
      () => {},
      16664,
      false,
    ],
    [
      "a session switch ends a drag in progress, so a later move marks nothing",
      PORT_AT_BOTTOM,
      (mounted, cleanup) => {
        cleanup(stallFrames());
        act(() => mounted.el.dispatchEvent(pointerEvent("pointerdown", MOUSE_DOWN)));
        act(() => mounted.rerender({ ref: "ref_b" }));
        return undefined;
      },
      ({ el }) => {
        // The button is still down, but this drag belongs to the session that
        // is no longer on screen.
        el.dispatchEvent(pointerEvent("pointermove", MOUSE_DRAG));
      },
      16664,
      false,
    ],
    [
      "a session switch forgets the touch position, so a move with no start marks nothing",
      PORT_AT_BOTTOM,
      (mounted, cleanup) => {
        cleanup(stallFrames());
        act(() => mounted.el.dispatchEvent(touchEvent("touchstart", 400)));
        act(() => mounted.rerender({ ref: "ref_b" }));
        return undefined;
      },
      ({ el }) => el.dispatchEvent(touchEvent("touchmove", 460)),
      16664,
      false,
    ],
  ] as GestureRow[])("%s", (_name, start, prepare, input, expectedScrollTop, expectedPillVisible) => {
    const mounted = mountAtBottom(start);
    const restores: (() => void)[] = [];
    try {
      const target = prepare?.(mounted, (restore) => restores.push(restore)) ?? mounted.el;
      act(() => {
        input({ ...mounted, target });
        landCorrection(mounted.el, mounted.set);
      });
      expect(mounted.el.scrollTop).toBe(expectedScrollTop);
      expect(mounted.result.current.pillVisible).toBe(expectedPillVisible);
    } finally {
      for (const restore of restores.reverse()) restore();
    }
  });
});

// Opening a session lands at the end from size estimates and measures once;
// nothing re-anchors that landing afterwards without a scroll event or an
// item-count change. A webfont that swaps in AFTER the landing grows
// scrollHeight with scrollTop pinned (measured 11466 -> 11487 at
// document.fonts.ready), and a late-arriving row measurement can do the
// same - either way the reader is left a few pixels short of the true
// bottom with wasAtBottomRef still true, so no pill offers a way back.
// Re-anchor once the fonts settle and on every resize of the scroll content,
// while the reader was at the bottom before the change.
describe("late content growth with no scroll event", () => {
  // The issue's figures: the mount landed at the true bottom (16519 =
  // 17221 - 702), then the content grew below while the offset stayed pinned.
  const MOUNTED_AT_BOTTOM: ScrollMetrics = { scrollTop: 16519, scrollHeight: 17221, clientHeight: 702 };
  const GREW_AT_BOTTOM: ScrollMetrics = { scrollTop: 16519, scrollHeight: 17366, clientHeight: 702 };
  const TRUE_BOTTOM_AFTER_GROWTH = GREW_AT_BOTTOM.scrollHeight - GREW_AT_BOTTOM.clientHeight;

  // jsdom implements neither document.fonts nor ResizeObserver; both are
  // stubbed here so the hook's production triggers run, with the promise and
  // the observer callback driven explicitly so "after the growth, with no
  // scroll event" is exactly what each test stages.
  function installFonts() {
    let resolve!: () => void;
    const ready = new Promise<void>((r) => {
      resolve = r;
    });
    Object.defineProperty(document, "fonts", { value: { ready }, configurable: true });
    return {
      resolve,
      restore: () => Reflect.deleteProperty(document, "fonts"),
    };
  }

  function installResizeObserver() {
    RecordingResizeObserver.reset();
    globalThis.ResizeObserver = RecordingResizeObserver as unknown as typeof ResizeObserver;
    return {
      observers: RecordingResizeObserver.instances,
      trigger: () => {
        for (const observer of RecordingResizeObserver.instances) observer.resize();
      },
      restore: () => {
        Reflect.deleteProperty(globalThis, "ResizeObserver");
        RecordingResizeObserver.reset();
      },
    };
  }

  function mountWithContent(start: ScrollMetrics = MOUNTED_AT_BOTTOM, initialViewCapture?: CapturedTranscriptView) {
    const { ref, el } = makeListHandle();
    // The scroll content VirtualList renders inside the port (its sizer): a
    // webfont swap resizes THIS, not the port, so the observer must watch it.
    const content = document.createElement("div");
    el.appendChild(content);
    const { measure, set } = makeMeasure(start);
    const view = renderHook(() =>
      useTranscriptScroll({
        ref: "ref_a",
        model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
        listRef: ref,
        loadOlder: vi.fn(() => Promise.resolve()),
        measure,
        initialViewCapture,
      }),
    );
    definePort(el, start);
    return { el, content, set, result: view.result };
  }

  test("re-anchors to the true bottom when document.fonts.ready resolves after a webfont swap grew the content", async () => {
    const fonts = installFonts();
    try {
      const { el, set } = mountWithContent();

      // The swap: content grew below the fold, the offset stayed pinned and
      // NO scroll event fired (the exact 21px stranding the issue measured).
      definePort(el, GREW_AT_BOTTOM);
      set(GREW_AT_BOTTOM);
      expect(el.scrollTop).toBe(MOUNTED_AT_BOTTOM.scrollTop);

      await act(async () => {
        fonts.resolve();
        await Promise.resolve();
      });

      expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
    } finally {
      fonts.restore();
    }
  });

  test("re-anchors when a ResizeObserver tick reports the scroll content grew", () => {
    const resizeObserver = installResizeObserver();
    try {
      const { el, content, set } = mountWithContent();
      expect(resizeObserver.observers[0]?.targets).toContain(content);

      definePort(el, GREW_AT_BOTTOM);
      set(GREW_AT_BOTTOM);
      expect(el.scrollTop).toBe(MOUNTED_AT_BOTTOM.scrollTop);

      act(() => resizeObserver.trigger());

      expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
    } finally {
      resizeObserver.restore();
    }
  });

  // A remounted reader mounts on estimates that fit the port, and its retained
  // restore lands after the rows measure. Growth reported before that landing's
  // scroll event is the reader's place, not an end the reader was following.
  test("a retained placement is not re-anchored when a ResizeObserver tick reports the content grew", () => {
    const resizeObserver = installResizeObserver();
    try {
      const { el, set, result } = mountWithContent(
        { scrollTop: 0, scrollHeight: 192, clientHeight: 400 },
        RETAINED_AWAY_FROM_BOTTOM,
      );
      definePort(el, { scrollTop: 100, scrollHeight: 1700, clientHeight: 400 });
      set({ scrollTop: 100, scrollHeight: 1700 });

      act(() => resizeObserver.trigger());

      expect(el.scrollTop).toBe(100);
      expect(result.current.pillVisible).toBe(true);
    } finally {
      resizeObserver.restore();
    }
  });

  // The port itself can shrink under a reader at the bottom: something above
  // or below the transcript grows (the pane header's cadence trace appearing
  // grew the header 6px -> 10px, measured in the transcript scroll guard as
  // clientHeight 671 -> 667; a composer growing a line as the reader types).
  // scrollTop stays put, so no scroll event fires and the content never
  // resized - the reader is left short of the latest lines by exactly the
  // shrink, with wasAtBottomRef still true and no pill. A 4px shrink even
  // still reads as "at the bottom" to isAtBottom's rounding tolerance, so
  // nothing but a re-anchor on the port's own resize can recover it.
  test.each([
    ["the cadence trace's 4px header growth", 4],
    ["a composer line's 20px", 20],
  ])("re-anchors when the scroll port shrinks under a reader at the bottom (%s)", (_label, shrink) => {
    const resizeObserver = installResizeObserver();
    try {
      const { el, set } = mountWithContent();
      expect(resizeObserver.observers.flatMap((observer) => observer.targets)).toContain(el);

      const shrunk: ScrollMetrics = { ...MOUNTED_AT_BOTTOM, clientHeight: MOUNTED_AT_BOTTOM.clientHeight - shrink };
      definePort(el, shrunk);
      set(shrunk);
      expect(el.scrollTop).toBe(MOUNTED_AT_BOTTOM.scrollTop);

      act(() => resizeObserver.trigger());

      expect(el.scrollTop).toBe(shrunk.scrollHeight - shrunk.clientHeight);
    } finally {
      resizeObserver.restore();
    }
  });

  // A browser dispatches scroll events before it delivers ResizeObserver
  // callbacks in the same frame, so a shrink that lands alongside a scroll
  // event (the pill's own landing, say) is first seen by the scroll listener.
  // A 4px shortfall reads as at-bottom there and becomes the baseline; the
  // observer that follows must still see a reader short of the true end.
  test("re-anchors a port shrink the scroll listener saw first", () => {
    const resizeObserver = installResizeObserver();
    try {
      const { el, set } = mountWithContent();

      const shrunk: ScrollMetrics = { ...MOUNTED_AT_BOTTOM, clientHeight: MOUNTED_AT_BOTTOM.clientHeight - 4 };
      definePort(el, shrunk);
      set(shrunk);
      act(() => {
        el.dispatchEvent(new Event("scroll"));
      });
      act(() => resizeObserver.trigger());

      expect(el.scrollTop).toBe(shrunk.scrollHeight - shrunk.clientHeight);
    } finally {
      resizeObserver.restore();
    }
  });

  test("a reader scrolled away keeps their position when the scroll port shrinks", () => {
    const resizeObserver = installResizeObserver();
    try {
      const away: ScrollMetrics = { scrollTop: 1000, scrollHeight: 5000, clientHeight: 500 };
      const { el, set } = mountWithContent(away);

      const shrunk: ScrollMetrics = { ...away, clientHeight: 480 };
      definePort(el, shrunk);
      set(shrunk);
      act(() => resizeObserver.trigger());

      expect(el.scrollTop).toBe(away.scrollTop);
    } finally {
      resizeObserver.restore();
    }
  });

  test("a reader scrolled away keeps their position when the fonts settle", async () => {
    const fonts = installFonts();
    try {
      const away: ScrollMetrics = { scrollTop: 0, scrollHeight: 5000, clientHeight: 500 };
      const awayGrown: ScrollMetrics = { scrollTop: 0, scrollHeight: 5100, clientHeight: 500 };
      const { el, set } = mountWithContent(away);

      definePort(el, awayGrown);
      set(awayGrown);

      await act(async () => {
        fonts.resolve();
        await Promise.resolve();
      });

      expect(el.scrollTop).toBe(0);
    } finally {
      fonts.restore();
    }
  });

  test("the observer is disconnected when the mount effect tears down", () => {
    const resizeObserver = installResizeObserver();
    try {
      const { ref, el } = makeListHandle();
      el.appendChild(document.createElement("div"));
      const { measure } = makeMeasure(MOUNTED_AT_BOTTOM);
      const view = renderHook(() =>
        useTranscriptScroll({
          ref: "ref_a",
          model: model([turn("t1", ["i1"])]),
          listRef: ref,
          loadOlder: vi.fn(() => Promise.resolve()),
          measure,
        }),
      );

      expect(resizeObserver.observers[0]?.disconnected).toBe(false);
      view.unmount();
      expect(resizeObserver.observers[0]?.disconnected).toBe(true);
    } finally {
      resizeObserver.restore();
    }
  });

  // The no-scroll-event paths carry the same gesture veto as the scroll
  // listener: a reader mid-gesture whose content grows must not be yanked to
  // the bottom. The marker is read, not consumed, in the re-anchor (a growth
  // fires no scroll event), so it must survive for the gesture's own scroll
  // event - these stub rAF to keep the one-frame marker pending for the test.
  const GESTURES: Array<[string, (el: HTMLElement) => void]> = [
    ["wheel", (el) => el.dispatchEvent(new WheelEvent("wheel", { deltaY: -120, bubbles: true }))],
    [
      "touch",
      (el) => {
        el.dispatchEvent(touchEvent("touchstart", 400));
        el.dispatchEvent(touchEvent("touchmove", 460));
      },
    ],
    ["middle-button autoscroll", (el) => el.dispatchEvent(pointerEvent("pointerdown", MIDDLE_DOWN))],
  ];

  test.each(GESTURES)(
    "a %s gesture vetoes the fonts re-anchor so the reader is not yanked",
    async (_label, gesture) => {
      const raf = vi.spyOn(window, "requestAnimationFrame").mockImplementation(() => 0);
      const fonts = installFonts();
      try {
        const { el, set } = mountWithContent();
        act(() => gesture(el));

        definePort(el, GREW_AT_BOTTOM);
        set(GREW_AT_BOTTOM);

        await act(async () => {
          fonts.resolve();
          await Promise.resolve();
        });

        expect(el.scrollTop).toBe(MOUNTED_AT_BOTTOM.scrollTop);
      } finally {
        fonts.restore();
        raf.mockRestore();
      }
    },
  );

  test("a wheel gesture vetoes the ResizeObserver re-anchor too", () => {
    const raf = vi.spyOn(window, "requestAnimationFrame").mockImplementation(() => 0);
    const resizeObserver = installResizeObserver();
    try {
      const { el, set } = mountWithContent();
      act(() => el.dispatchEvent(new WheelEvent("wheel", { deltaY: -120, bubbles: true })));

      definePort(el, GREW_AT_BOTTOM);
      set(GREW_AT_BOTTOM);
      act(() => resizeObserver.trigger());

      expect(el.scrollTop).toBe(MOUNTED_AT_BOTTOM.scrollTop);
    } finally {
      resizeObserver.restore();
      raf.mockRestore();
    }
  });

  test("a compositor-applied wheel whose marker expired retires follow before its scroll", async () => {
    const frames = controllableFrames();
    const resizeObserver = installResizeObserver();
    try {
      const { el, set, result } = mountWithContent();
      // The compositor applies the wheel before the passive handler runs: the
      // live metrics are already away, the previous measurement is the bottom.
      const away: ScrollMetrics = {
        scrollTop: MOUNTED_AT_BOTTOM.scrollTop - 120,
        scrollHeight: MOUNTED_AT_BOTTOM.scrollHeight,
        clientHeight: MOUNTED_AT_BOTTOM.clientHeight,
      };
      definePort(el, away);
      set(away);
      act(() => el.dispatchEvent(new WheelEvent("wheel", { deltaY: -120, bubbles: true })));
      // The marker frame passes before the wheel's scroll event.
      act(() => frames.runAll());
      // The resize observation lands first; the recorded departure must retire
      // follow instead of pinning the reader back.
      await act(async () => resizeObserver.trigger());
      expect(result.current.isFollowingBottom()).toBe(false);
      expect(result.current.pillVisible).toBe(true);
      expect(el.scrollTop).toBe(away.scrollTop);
    } finally {
      resizeObserver.restore();
      frames.restore();
    }
  });

  // A gesture that never produces a scroll event (a selection drag, a
  // stationary middle-button hold) must not consume the growth as the new
  // baseline, or the correction is permanently missed and the reader is
  // stranded with no pill. The frame boundary that clears the marker is also
  // when the deferred retry runs, so recovery needs no further resize/font
  // event. This queue is driven by hand to stage that exact ordering.
  function controllableFrames() {
    const scheduled: FrameRequestCallback[] = [];
    const raf = vi.spyOn(window, "requestAnimationFrame").mockImplementation((callback) => {
      scheduled.push(callback);
      return scheduled.length;
    });
    return {
      runAll() {
        for (const callback of scheduled.splice(0)) callback(0);
      },
      restore: () => raf.mockRestore(),
    };
  }

  test("a growth vetoed by a gesture re-anchors once the gesture's frame clears, with no later resize/font event", () => {
    const frames = controllableFrames();
    const resizeObserver = installResizeObserver();
    try {
      const { el, set } = mountWithContent();
      act(() => el.dispatchEvent(new WheelEvent("wheel", { deltaY: -120, bubbles: true })));

      definePort(el, GREW_AT_BOTTOM);
      set(GREW_AT_BOTTOM);
      act(() => resizeObserver.trigger());
      expect(el.scrollTop).toBe(MOUNTED_AT_BOTTOM.scrollTop);

      // The frame boundary clears the gesture marker, then the deferred retry
      // (still holding the uncorrected baseline) re-anchors to the true bottom.
      act(() => frames.runAll());

      expect(el.scrollTop).toBe(TRUE_BOTTOM_AFTER_GROWTH);
    } finally {
      resizeObserver.restore();
      frames.restore();
    }
  });
});

// The error anchor (contracts-transcript-scroll-liveness.md §5, lines
// 113-114): a failed turn arriving while the reader is scrolled away is
// remembered so the pill can point at it and jump straight there, instead
// of the usual "scroll to bottom" - see NewContentPill.tsx for the danger-
// tone rendering this state drives (precedence: error > needs-you > plain
// count, resolved there, not here - the hook exposes independent booleans).
describe("the error anchor (failed turn)", () => {
  test.each([false, true])("a failed source turn targets its transformed row (detached: %s)", (detached) => {
    const { ref, scrollToIndex } = makeListHandle();
    const { measure } = makeMeasure(SCROLLED_AWAY);
    const earlier = model([turn("past", ["old"], { status: "failed" })]);
    const returnToLive = vi.fn();
    const { result, rerender } = renderHook(
      ({ m, rowCount, rowIndexes, hasNewer }) =>
        useTranscriptScroll({
          ref: "ref_a",
          model: hasNewer ? earlier : m,
          tail: m,
          hasNewer,
          returnToLive: hasNewer ? returnToLive : undefined,
          listRef: ref,
          loadOlder: vi.fn(() => Promise.resolve()),
          measure,
          renderedRowCount: hasNewer ? 1 : rowCount,
          sourceTurnRowIndexes: hasNewer ? new Map([["past", 0]]) : rowIndexes,
        }),
      {
        initialProps: {
          hasNewer: detached,
          m: model([turn("t1", ["i1"]), turn("t2", ["i2"]), turn("t3", ["i3"])]),
          rowCount: 1,
          rowIndexes: new Map([
            ["t1", 0],
            ["t2", 0],
            ["t3", 0],
          ]),
        },
      },
    );

    expect(result.current.pillError).toBe(false);
    const failed = {
      m: model([turn("t1", ["i1"]), turn("t2", ["i2"]), turn("t3", ["i3"], { status: "failed" })]),
      rowCount: 2,
      rowIndexes: new Map([
        ["t1", 0],
        ["t2", 0],
        ["t3", 1],
      ]),
    };
    rerender({ ...failed, hasNewer: detached });

    expect(result.current.pillError).toBe(true);
    scrollToIndex.mockClear();
    act(() => result.current.jumpToBottom());
    if (detached) {
      expect(returnToLive).toHaveBeenCalledTimes(1);
      expect(scrollToIndex).not.toHaveBeenCalled();
      rerender({ ...failed, hasNewer: false });
    }
    expect(scrollToIndex).toHaveBeenCalledWith(1, { align: "start" });
    expect(result.current.pillError).toBe(true);
  });

  test("a failed turn appended while scrolled away becomes the error anchor", () => {
    const { result, rerender } = mountScroll({ metrics: SCROLLED_AWAY, model: model([turn("t1", ["i1"])]) });

    rerender({ model: model([turn("t1", ["i1"]), turn("t2", ["i2"], { status: "failed" })]) });

    expect(result.current.pillError).toBe(true);
  });

  // Wire-true siblings (review finding): the test above constructs t2
  // already-failed-with-an-item in one step. The REAL turn/completed
  // EventError path settles with a BARE stamp instead - itemsView:"", no
  // items array (see reducer.test.ts's own failed-turn coverage) - so
  // itemCount never grows because of the failing turn itself, either at
  // all (this first test) or at the moment it actually fails (the second,
  // which streams a real item first). Both must still anchor.
  test("a turn that fails via a bare stamp (itemsView:'', no items ever - the real wire's EventError shape) still becomes the error anchor", () => {
    const { result, rerender } = mountScroll({ metrics: SCROLLED_AWAY, model: model([turn("t1", ["i1"])]) });

    rerender({
      model: model([turn("t1", ["i1"]), { id: "t2", status: "failed", items: [], error: { message: "boom" } }]),
    });

    expect(result.current.pillError).toBe(true);
    // No items ever attached to t2 - count stays 0, the failure alone is
    // the news (NewContentPill's own render gate handles this - see its
    // test file).
    expect(result.current.pillCount).toBe(0);
  });

  test("a turn that streamed an item earlier, then settles via a bare failed stamp (no NEW items at the settle itself), still becomes the error anchor", () => {
    const { result, rerender } = mountScroll({ metrics: SCROLLED_AWAY, model: model([turn("t1", ["i1"])]) });

    // t2 streams one item while inProgress - itemCount grows, so the
    // EXISTING itemCount dependency fires the effect here too. This render
    // must not "use up" its only chance to notice t2's LATER failure - the
    // regression a position-watermark-based scan would miss (it fires here
    // once, finds t2 not-yet-failed, and would never look at t2 again).
    rerender({ model: model([turn("t1", ["i1"]), { id: "t2", status: "inProgress", items: [item("i2", "t2")] }]) });
    expect(result.current.pillError).toBe(false);

    // t2 settles as failed - the settle stamp itself is bare (itemsView:"",
    // no items), so itemCount is UNCHANGED from the line above even though
    // the turn now fails.
    rerender({
      model: model([
        turn("t1", ["i1"]),
        { id: "t2", status: "failed", items: [item("i2", "t2")], error: { message: "boom" } },
      ]),
    });

    expect(result.current.pillError).toBe(true);
  });

  test("a turn carrying an error object (status not necessarily 'failed') also anchors", () => {
    const { result, rerender } = mountScroll({ metrics: SCROLLED_AWAY, model: model([turn("t1", ["i1"])]) });

    rerender({ model: model([turn("t1", ["i1"]), turn("t2", ["i2"], { error: { message: "rate limited" } })]) });

    expect(result.current.pillError).toBe(true);
  });

  test("a failed turn arriving while the reader is at the bottom never creates an anchor", () => {
    const { result, rerender } = mountScroll({ metrics: AT_BOTTOM, model: model([turn("t1", ["i1"])]) });

    rerender({ model: model([turn("t1", ["i1"]), turn("t2", ["i2"], { status: "failed" })]) });

    expect(result.current.pillError).toBe(false);
    expect(result.current.pillCount).toBe(0);
  });

  test("a bare-stamp failure (no item growth at all) arriving at the bottom still never anchors", () => {
    const { result, rerender } = mountScroll({ metrics: AT_BOTTOM, model: model([turn("t1", ["i1"])]) });

    rerender({
      model: model([turn("t1", ["i1"]), { id: "t2", status: "failed", items: [], error: { message: "boom" } }]),
    });

    expect(result.current.pillError).toBe(false);
  });

  test("the FIRST failed turn is remembered; a later failure does not overwrite the active anchor", () => {
    const { result, rerender, scrollToIndex } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"])]),
    });
    rerender({ model: model([turn("t1", ["i1"]), turn("t2", ["i2"], { status: "failed" })]) });
    rerender({
      model: model([
        turn("t1", ["i1"]),
        turn("t2", ["i2"], { status: "failed" }),
        turn("t3", ["i3"], { status: "failed" }),
      ]),
    });
    scrollToIndex.mockClear();

    act(() => result.current.jumpToBottom());

    expect(scrollToIndex).toHaveBeenCalledWith(1, { align: "start" }); // t2 (first), not t3
  });

  test("a landing on something already in view ends bottom-following without moving the reader", () => {
    const { result, scrollToIndex } = mountScroll({
      metrics: AT_BOTTOM,
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
    });
    expect(result.current.isFollowingBottom()).toBe(true);
    scrollToIndex.mockClear();

    act(() => result.current.holdPosition());

    expect(scrollToIndex).not.toHaveBeenCalled();
    // New output must not carry the reader off what they chose to look at.
    expect(result.current.isFollowingBottom()).toBe(false);
    expect(result.current.pillVisible).toBe(true);
  });

  test("a held place stays held where the whole transcript fits, until the reader goes to the end", () => {
    const { result, el, set } = mountScroll({
      metrics: { scrollTop: 0, scrollHeight: 50, clientHeight: 50 },
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
    });
    expect(result.current.isFollowingBottom()).toBe(true);
    expect(result.current.holdsPlace).toBe(false);

    act(() => result.current.holdPosition());
    // Nothing has scrolled and nothing can: the end is in view, and a scroll
    // event the reader did not cause still must not read as arriving there.
    act(() => {
      el.dispatchEvent(new Event("scroll"));
    });
    expect(result.current.isFollowingBottom()).toBe(false);
    expect(result.current.holdsPlace).toBe(true);

    // Output grows past the port. The reader is still where they were.
    set({ scrollHeight: 400 });
    act(() => {
      el.dispatchEvent(new Event("scroll"));
    });
    expect(result.current.isFollowingBottom()).toBe(false);
    expect(result.current.holdsPlace).toBe(true);

    // Going to the end themselves is how following comes back.
    act(() => result.current.markGesture());
    set({ scrollTop: 350 });
    act(() => {
      el.dispatchEvent(new Event("scroll"));
    });
    expect(result.current.holdsPlace).toBe(false);
    expect(result.current.isFollowingBottom()).toBe(true);
  });

  test("a popout wheel to the end releases a Find hold and resumes following", () => {
    const frame = document.createElement("iframe");
    document.body.append(frame);
    try {
      const popdoc = frame.contentDocument;
      const popup = frame.contentWindow;
      if (!popdoc || !popup) throw new Error("missing popout document");
      const popEvents = popup as Window & { Event: typeof Event; WheelEvent: typeof WheelEvent };
      const { ref, el } = makeListHandle(popdoc);
      popdoc.body.append(el);
      const { measure, set } = makeMeasure({ scrollTop: 0, scrollHeight: 50, clientHeight: 50 });
      definePort(el, { scrollTop: 0, scrollHeight: 50, clientHeight: 50 });
      const { result, unmount } = renderHook(() =>
        useTranscriptScroll({
          ref: "ref_a",
          listRef: ref,
          model: model([]),
          loadOlder: vi.fn(() => Promise.resolve()),
          measure,
        }),
      );
      try {
        act(() => result.current.holdPosition());
        set({ scrollHeight: 400 });
        definePort(el, { scrollTop: 0, scrollHeight: 400, clientHeight: 50 });
        act(() => el.dispatchEvent(new popEvents.Event("scroll")));
        expect(result.current.holdsPlace).toBe(true);
        expect(result.current.isFollowingBottom()).toBe(false);

        act(() => {
          el.dispatchEvent(new popEvents.WheelEvent("wheel", { deltaY: 350, bubbles: true }));
          set({ scrollTop: 350 });
          el.scrollTop = 350;
          el.dispatchEvent(new popEvents.Event("scroll"));
        });
        expect(result.current.holdsPlace).toBe(false);
        expect(result.current.isFollowingBottom()).toBe(true);
      } finally {
        unmount();
      }
    } finally {
      frame.remove();
    }
  });

  test("a scroll command that moved the port before reporting it ends a held place", () => {
    const { result, el, set } = mountScroll({
      metrics: { scrollTop: 0, scrollHeight: 400, clientHeight: 50 },
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
    });
    act(() => result.current.holdPosition());
    expect(result.current.holdsPlace).toBe(true);

    // The keyboard scroll commands write the offset first and report after,
    // naming where the port was.
    act(() => {
      el.scrollTop = 350;
      set({ scrollTop: 350 });
      result.current.markGesture(true, 0);
      el.dispatchEvent(new Event("scroll"));
    });

    expect(result.current.holdsPlace).toBe(false);
    expect(result.current.isFollowingBottom()).toBe(true);
  });

  test("giving a held place back resumes following at the end, and nowhere else", () => {
    const { result, set } = mountScroll({
      metrics: { scrollTop: 0, scrollHeight: 50, clientHeight: 50 },
      model: model([turn("t1", ["i1"])]),
    });
    act(() => result.current.holdPosition());
    act(() => result.current.releaseHold());
    expect(result.current.holdsPlace).toBe(false);
    expect(result.current.isFollowingBottom()).toBe(true);
    expect(result.current.pillVisible).toBe(false);

    act(() => result.current.holdPosition());
    set({ scrollHeight: 400 });
    act(() => result.current.releaseHold());
    expect(result.current.holdsPlace).toBe(false);
    expect(result.current.isFollowingBottom()).toBe(false);
    expect(result.current.pillVisible).toBe(true);
  });

  test("jumping to latest ends a held place", () => {
    const { result } = mountScroll({
      metrics: { scrollTop: 0, scrollHeight: 50, clientHeight: 50 },
      model: model([turn("t1", ["i1"])]),
    });
    act(() => result.current.holdPosition());
    expect(result.current.holdsPlace).toBe(true);

    act(() => result.current.jumpToBottom());

    expect(result.current.holdsPlace).toBe(false);
    expect(result.current.isFollowingBottom()).toBe(true);
  });

  test("a jump to a row lands there and ends bottom-following, so nothing pulls the reader back", () => {
    const onReaderIntent = vi.fn();
    const { result, scrollToIndex } = mountScroll({
      metrics: AT_BOTTOM,
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"]), turn("t3", ["i3"])]),
      onReaderIntent,
    });
    expect(result.current.isFollowingBottom()).toBe(true);
    scrollToIndex.mockClear();

    act(() => result.current.jumpToRow(1));

    expect(scrollToIndex).toHaveBeenCalledWith(1, { align: "start" });
    expect(result.current.isFollowingBottom()).toBe(false);
    // A jump the reader asked for supersedes any retained placement.
    expect(onReaderIntent).toHaveBeenCalled();
    // The landing is inside the transcript: the way back to latest is offered.
    expect(result.current.pillVisible).toBe(true);
  });

  test("clicking with an active error anchor jumps to the failed turn's index (align start), not the bottom, clears the count, and keeps the anchor until the failed row actually reaches the viewport", () => {
    const { result, rerender, el, scrollToIndex, setVisibleRange } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"])]),
    });
    rerender({ model: model([turn("t1", ["i1"]), turn("t2", ["i2"], { status: "failed" })]) });
    expect(result.current.pillError).toBe(true);
    scrollToIndex.mockClear();

    act(() => result.current.jumpToBottom());

    expect(scrollToIndex).toHaveBeenCalledWith(1, { align: "start" });
    // Not seen yet: the click only asked to go there. The anchor stays, so
    // the pill still offers the jump until the landing's own geometry says
    // the failed row is in view.
    expect(result.current.pillError).toBe(true);
    expect(result.current.pillCount).toBe(0);
    // The anchor jump lands mid-transcript, NOT at the bottom: the plain
    // jump-to-latest pill must remain on offer.
    expect(result.current.pillVisible).toBe(true);

    act(() => {
      setVisibleRange({ startIndex: 1, endIndex: 1 }); // t2 (index 1) now on screen
      el.dispatchEvent(new Event("scroll"));
    });
    expect(result.current.pillError).toBe(false);
  });

  test("after jumping to an error anchor, the next append does not auto-stick to bottom (the reader is not actually there)", () => {
    const { result, rerender, scrollToIndex } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"])]),
    });
    rerender({ model: model([turn("t1", ["i1"]), turn("t2", ["i2"], { status: "failed" })]) });
    act(() => result.current.jumpToBottom());
    scrollToIndex.mockClear();

    rerender({
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"], { status: "failed" }), turn("t3", ["i3"])]),
    });

    expect(scrollToIndex).not.toHaveBeenCalled();
    expect(result.current.pillCount).toBe(1);
  });

  test("the anchor clears when the failed row scrolls into the visible range on its own, without clearing the rest of the pill", () => {
    // SCROLLED_AWAY's scrollTop (0) is also near-top, so the dispatched
    // scroll below fires the existing loadOlder call too - mockResolvedValue
    // (matching the "near-top triggers loadOlder" describe block's own
    // idiom) so its .catch(() => {}) has a real promise to attach to.
    const { result, rerender, el, setVisibleRange } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"])]),
      loadOlder: vi.fn(() => Promise.resolve()).mockResolvedValue(undefined),
    });
    rerender({ model: model([turn("t1", ["i1"]), turn("t2", ["i2"], { status: "failed" })]) });
    expect(result.current.pillError).toBe(true);

    act(() => {
      setVisibleRange({ startIndex: 1, endIndex: 1 }); // t2 (index 1) now on screen
      el.dispatchEvent(new Event("scroll"));
    });

    expect(result.current.pillError).toBe(false);
    expect(result.current.pillCount).toBe(1); // still unseen - only the ANCHOR cleared, not the whole pill
  });

  test("a scroll that does not cover the anchor's index leaves it set", () => {
    // See the loadOlder comment in the previous test - same reason.
    const { result, rerender, el, setVisibleRange } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"])]),
      loadOlder: vi.fn(() => Promise.resolve()).mockResolvedValue(undefined),
    });
    rerender({ model: model([turn("t1", ["i1"]), turn("t2", ["i2"], { status: "failed" })]) });

    act(() => {
      setVisibleRange({ startIndex: 5, endIndex: 9 }); // t2 (index 1) not in range
      el.dispatchEvent(new Event("scroll"));
    });

    expect(result.current.pillError).toBe(true);
  });

  test("the pill's arrow points down when there is no error anchor", () => {
    const { result, rerender, el, setVisibleRange } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"])]),
      loadOlder: vi.fn(() => Promise.resolve()).mockResolvedValue(undefined),
    });

    rerender({ model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]) });
    expect(result.current.pillCount).toBe(1);
    expect(result.current.pillError).toBe(false); // No error anchor

    act(() => {
      setVisibleRange({ startIndex: 0, endIndex: 0 });
      el.dispatchEvent(new Event("scroll"));
    });

    expect(result.current.pillArrowDirection).toBe("down");
  });

  test("the pill's arrow points up when the error anchor is above the visible range", () => {
    const { result, rerender, el, setVisibleRange } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"])]),
      loadOlder: vi.fn(() => Promise.resolve()).mockResolvedValue(undefined),
    });

    rerender({ model: model([turn("t1", ["i1"]), turn("t2", ["i2"], { status: "failed" })]) });
    expect(result.current.pillError).toBe(true);
    expect(result.current.pillArrowDirection).toBe("down"); // Initially no visible range

    // Scroll so the visible range is far below the anchor (index 1)
    act(() => {
      setVisibleRange({ startIndex: 5, endIndex: 9 });
      el.dispatchEvent(new Event("scroll"));
    });

    expect(result.current.pillArrowDirection).toBe("up"); // Anchor (index 1) is above visible range
  });

  test("the arrow stops pointing up once the landing brings the failed row into view and the anchor clears", () => {
    const { result, rerender, el, setVisibleRange } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"])]),
    });

    rerender({ model: model([turn("t1", ["i1"]), turn("t2", ["i2"], { status: "failed" })]) });
    expect(result.current.pillError).toBe(true);

    // Scroll so the anchor (index 1) is above the visible range: arrow up.
    act(() => {
      setVisibleRange({ startIndex: 5, endIndex: 9 });
      el.dispatchEvent(new Event("scroll"));
    });
    expect(result.current.pillArrowDirection).toBe("up");

    // The click only requests the jump: the anchor is still active until the
    // landing shows the failed row, so the arrow still points at where it is.
    act(() => result.current.jumpToBottom());
    expect(result.current.pillError).toBe(true);
    expect(result.current.pillVisible).toBe(true);
    expect(result.current.pillArrowDirection).toBe("up");

    // The landing arrives: the failed row is on screen, so the anchor is
    // resolved and the pill's next jump heads DOWN to the bottom - the arrow
    // must not stay stale at "up".
    act(() => {
      setVisibleRange({ startIndex: 1, endIndex: 1 });
      el.dispatchEvent(new Event("scroll"));
    });
    expect(result.current.pillError).toBe(false);
    expect(result.current.pillArrowDirection).toBe("down");
  });

  test("the pill's arrow points down when the error anchor is within or below the visible range", () => {
    const { result, rerender, el, setVisibleRange } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"])]),
      loadOlder: vi.fn(() => Promise.resolve()).mockResolvedValue(undefined),
    });

    rerender({ model: model([turn("t1", ["i1"]), turn("t2", ["i2"], { status: "failed" })]) });
    expect(result.current.pillError).toBe(true);

    // Scroll so the visible range includes the anchor (index 1)
    act(() => {
      setVisibleRange({ startIndex: 1, endIndex: 1 });
      el.dispatchEvent(new Event("scroll"));
    });

    expect(result.current.pillArrowDirection).toBe("down"); // Anchor is in visible range
  });

  test("the pill's arrow points down when the error anchor is below the visible range", () => {
    const { result, rerender, el, setVisibleRange } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"])]),
      loadOlder: vi.fn(() => Promise.resolve()).mockResolvedValue(undefined),
    });

    rerender({ model: model([turn("t1", ["i1"]), turn("t2", ["i2"], { status: "failed" })]) });
    expect(result.current.pillError).toBe(true);

    // Scroll so the visible range is above the anchor (index 1)
    act(() => {
      setVisibleRange({ startIndex: 0, endIndex: 0 });
      el.dispatchEvent(new Event("scroll"));
    });

    expect(result.current.pillArrowDirection).toBe("down"); // Anchor is below visible range
  });
});

describe("the needs-you upgrade", () => {
  test.each(["awaiting", "warning", "restartRequired"] as const)(
    "the %s pill upgrades to needs-you in place when the status flip lands in a LATER render than the content that produced it",
    (statusType) => {
      const { result, rerender } = mountScroll({
        metrics: SCROLLED_AWAY,
        model: model([turn("t1", ["i1"])], { status: { type: "idle" } }),
      });

      rerender({ model: model([turn("t1", ["i1"]), turn("t2", ["i2"])], { status: { type: "idle" } }) });
      expect(result.current.pillCount).toBe(1);
      expect(result.current.pillNeedsYou).toBe(false);

      // Same content, later render: status alone requires attention.
      rerender({
        model: model([turn("t1", ["i1"]), turn("t2", ["i2"])], {
          status: { type: statusType },
          askPending: statusType === "awaiting",
        }),
      });

      expect(result.current.pillCount).toBe(1); // unchanged - no new content in this render
      expect(result.current.pillNeedsYou).toBe(true);
    },
  );

  test("askPending alone (independent of status.type) also upgrades the pill", () => {
    const { result, rerender } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"])], { askPending: false }),
    });

    rerender({
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])], { askPending: true, status: { type: "idle" } }),
    });

    expect(result.current.pillNeedsYou).toBe(true);
  });

  test("needsYou is false while the pill is empty (nothing to upgrade)", () => {
    const { result } = mountScroll({ metrics: AT_BOTTOM, model: model([turn("t1", ["i1"])], { askPending: true }) });

    expect(result.current.pillCount).toBe(0);
    expect(result.current.pillNeedsYou).toBe(false);
  });
});

describe("near-top triggers loadOlder", () => {
  test("a scroll event landing near the top calls loadOlder", () => {
    const loadOlder = vi.fn().mockResolvedValue(undefined);
    const { el, set } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"])], { olderCursor: "cursor" }),
      loadOlder,
    });

    wheelUpAndScroll(el, set, 800, 50);

    expect(loadOlder).toHaveBeenCalled();
  });

  // Vitest fails the run on an unhandled rejection, which is what a rejected
  // page becomes if the hook does not catch it. loadOlder is a plain function
  // because vi.fn handles the promises it returns.
  test("a page that fails to load leaves near-top paging working", async () => {
    let calls = 0;
    const loadOlder = async () => {
      calls += 1;
      if (calls === 1) throw new Error("offline");
    };
    const { el, set } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"])], { olderCursor: "cursor" }),
      loadOlder,
    });

    wheelUpAndScroll(el, set, 800, 50);
    expect(calls).toBe(1);
    await act(async () => {});
    wheelUpAndScroll(el, set, 800, 50);
    expect(calls).toBe(2);
  });

  test("a scroll event NOT near the top does not call loadOlder", () => {
    const loadOlder = vi.fn().mockResolvedValue(undefined);
    const { el, set } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"])], { olderCursor: "cursor" }),
      loadOlder,
    });

    act(() => {
      set({ scrollTop: 500 });
      el.dispatchEvent(new Event("scroll"));
    });

    expect(loadOlder).not.toHaveBeenCalled();
  });

  // The real entry-slice opening: the pane's mount/measurement scroll has the
  // transcript painting its rows, so scrollTop sits at 0 with the virtualizer's
  // rendered rows still unmeasured. That reads as "reader at the top of a short
  // transcript" and would page in history over the network during a local-only
  // opening. The trigger holds until measurement lands, then resumes - the
  // existing "a scroll event landing near the top calls loadOlder" test above
  // proves ordinary near-top paging is unchanged for an already-measured port.
  test("does not page while the rendered rows are unmeasured, then resumes once they measure", () => {
    const { ref, el } = makeListHandle();
    const { measure, set } = makeMeasure(SCROLLED_AWAY);
    const loadOlder = vi.fn().mockResolvedValue(undefined);
    const sizer = document.createElement("div");
    el.appendChild(sizer);
    const rows = [0, 1, 2].map(() => {
      const row = document.createElement("div");
      sizer.appendChild(row);
      return row;
    });
    renderHook(() =>
      useTranscriptScroll({
        ref: "ref_a",
        model: model([turn("t1", ["i1"])], { olderCursor: "cursor" }),
        listRef: ref,
        loadOlder,
        measure,
      }),
    );

    wheelUpAndScroll(el, set, 800, 50);
    expect(loadOlder).not.toHaveBeenCalled();

    // The browser's real partial state: one row measured while the rest are
    // still zero. A single measured row must not unblock the trigger.
    Object.defineProperty(rows[0]!, "offsetHeight", { configurable: true, value: 53 });
    act(() => {
      el.dispatchEvent(new Event("scroll"));
    });
    expect(loadOlder).not.toHaveBeenCalled();

    // Measurement lands for every rendered row: the port's own geometry
    // genuinely is short, so near-top paging resumes.
    for (const row of rows) Object.defineProperty(row, "offsetHeight", { configurable: true, value: 40 });
    act(() => {
      el.dispatchEvent(new Event("scroll"));
    });
    expect(loadOlder).toHaveBeenCalledTimes(1);
  });

  // The store-owned recorded opening: while the entry-backed reader is still
  // restoring bodies, the pane's rows measure zero but paging must hold. The
  // hold comes from the store's own opening state, not row geometry, so it
  // holds even a row the virtualizer HAS measured at zero. When the opening
  // settles (success, failure or no model) the store publishes, the hold lifts
  // and the hook's one-shot re-check resumes ordinary paging.
  test("holds near-top paging while the store reports the recorded opening, then resumes when it settles", () => {
    const loadOlder = vi.fn().mockResolvedValue(undefined);
    const markOpening = (pending: boolean) =>
      threadsStore.setState((state) => {
        const localOpenings = new Map(state.localOpenings);
        if (pending) localOpenings.set("ref_a", 1);
        else localOpenings.delete("ref_a");
        return { localOpenings };
      });
    markOpening(true);
    try {
      const { el, set } = mountScroll({
        metrics: SCROLLED_AWAY,
        model: model([turn("t1", ["i1"])], { olderCursor: "cursor" }),
        loadOlder,
      });

      wheelUpAndScroll(el, set, 800, 50);
      expect(loadOlder).not.toHaveBeenCalled();

      act(() => {
        markOpening(false);
      });
      expect(loadOlder).toHaveBeenCalledTimes(1);
    } finally {
      markOpening(false);
    }
  });

  // N2: Session persists across ref changes. An unkeyed previous-pending flag
  // would read the next session's ordinary state as the previous session's
  // opening settling, and submit the NEXT ref's older-page demand before its
  // own initial scroll placement. The transition memory is keyed to ref+port,
  // so navigation takes no load action. B's port is overflowing here, so no
  // short-page demand fires either; the bug is the near-top branch alone.
  test("a same-pane switch from a pending ref to an ordinary ref submits no demand for the new ref", () => {
    const handleA = makeListHandle();
    const handleB = makeListHandle();
    const measureA = makeMeasure(SCROLLED_AWAY);
    const measureB = makeMeasure(SCROLLED_AWAY); // scrollTop 0, overflowing port
    const loadA = vi.fn().mockResolvedValue(undefined);
    const loadB = vi.fn().mockResolvedValue(undefined);
    setLocalOpening("ref_a", true);
    try {
      const { rerender } = renderHook(
        ({ r, handle, loadOlder, measure }) =>
          useTranscriptScroll({
            ref: r,
            model: model([turn("t1", ["i1"])], { olderCursor: "cursor" }),
            listRef: handle.ref,
            loadOlder,
            measure,
          }),
        {
          initialProps: { r: "ref_a", handle: handleA, loadOlder: loadA, measure: measureA.measure },
        },
      );

      // A is pending: its near-top scroll is held.
      act(() => {
        measureA.set({ scrollTop: 50 });
        handleA.el.dispatchEvent(new Event("scroll"));
      });
      expect(loadA).not.toHaveBeenCalled();

      // Same mounted pane, ordinary B. B never had an opening, so the hold's
      // lift is not B's settlement: no B demand before B's own placement.
      rerender({ r: "ref_b", handle: handleB, loadOlder: loadB, measure: measureB.measure });
      expect(loadB).not.toHaveBeenCalled();
      expect(handleB.el.hasAttribute("data-opening-hold")).toBe(false);
    } finally {
      setLocalOpening("ref_a", false);
    }
  });

  // N2: the resume re-check must keep the readiness gates the normal triggers
  // use. Releasing the hold while a rendered row is still unmeasured must not
  // page; after genuine measurement, the ordinary near-top trigger resumes.
  test("releasing the opening hold with an unmeasured row does not page, then measurement resumes paging", () => {
    const { ref, el } = makeListHandle();
    const { measure, set } = makeMeasure(SCROLLED_AWAY);
    const loadOlder = vi.fn().mockResolvedValue(undefined);
    const sizer = document.createElement("div");
    el.appendChild(sizer);
    const row = document.createElement("div"); // offsetHeight 0: unmeasured
    sizer.appendChild(row);
    setLocalOpening("ref_a", true);
    try {
      renderHook(() =>
        useTranscriptScroll({
          ref: "ref_a",
          model: model([turn("t1", ["i1"])], { olderCursor: "cursor" }),
          listRef: ref,
          loadOlder,
          measure,
        }),
      );

      wheelUpAndScroll(el, set, 800, 50);
      expect(loadOlder).not.toHaveBeenCalled();

      // The opening settles while the row is still unmeasured: the resume's
      // near-top branch must keep the unmeasured guard and hold.
      act(() => {
        setLocalOpening("ref_a", false);
      });
      expect(loadOlder).not.toHaveBeenCalled();

      // Genuine measurement recovery: the ordinary trigger resumes.
      Object.defineProperty(row, "offsetHeight", { configurable: true, value: 40 });
      act(() => {
        el.dispatchEvent(new Event("scroll"));
      });
      expect(loadOlder).toHaveBeenCalledTimes(1);
    } finally {
      setLocalOpening("ref_a", false);
    }
  });

  // The short-page branch of the resume, distinct from the near-top branch: the
  // port does not overflow (scrollHeight <= clientHeight) but the reader is NOT
  // near the top, so only shouldAutoLoadOlder can resume the demand.
  test("releasing the opening hold on a short, not-near-top port resumes through shouldAutoLoadOlder", () => {
    const { ref, el } = makeListHandle();
    const { measure } = makeMeasure({ scrollTop: 500, scrollHeight: 300, clientHeight: 500 });
    const loadOlder = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(el, "offsetHeight", { configurable: true, value: 500 });
    Object.defineProperty(el, "clientHeight", { configurable: true, value: 500 });
    Object.defineProperty(el, "scrollHeight", { configurable: true, value: 300 });
    setLocalOpening("ref_a", true);
    try {
      renderHook(() =>
        useTranscriptScroll({
          ref: "ref_a",
          model: model([turn("t1", ["i1"])], { olderCursor: "cursor" }),
          listRef: ref,
          loadOlder,
          measure,
        }),
      );
      act(() => {
        setLocalOpening("ref_a", false);
      });
      expect(loadOlder).toHaveBeenCalledTimes(1);
    } finally {
      setLocalOpening("ref_a", false);
    }
  });
});

describe("prepend anchoring (loadOlder resolving)", () => {
  test("a prepend (first turn id changes) does not bump the pill, even while scrolled away", () => {
    const { result, rerender } = mountScroll({ metrics: SCROLLED_AWAY, model: model([turn("t2", ["i2"])]) });

    // t1 (3 items) prepended above the existing t2 - this must read as
    // history backfilled by loadOlder, not "3 new items arrived below".
    rerender({ model: model([turn("t1", ["i1a", "i1b", "i1c"]), turn("t2", ["i2"])]) });

    expect(result.current.pillCount).toBe(0);
  });

  test("a prepend does NOT write scrollTop itself - the end-anchored VirtualList owns position anchoring across a prepend", () => {
    // Ownership split (2026-08): the virtualizer's anchorTo:"end" re-anchors
    // the visible row across a prepend using REAL per-item geometry; this
    // hook's old hand-rolled "scrollTop += scrollHeight delta" compensation
    // ran on top of it and double-shifted the viewport. What this hook still
    // owns on a prepend is pure bookkeeping (baseline/pill, error-anchor
    // index shift - the other tests in this block); the DOM's scrollTop is
    // the list's to move, never the hook's. The sentinel below would be
    // stomped by the old math (200 + (800 - 500) = 500); it must survive.
    const { rerender, el, set } = mountScroll({
      metrics: { scrollTop: 200, scrollHeight: 500, clientHeight: 100 },
      model: model([turn("t2", ["i2"])]),
    });
    el.scrollTop = 200;

    set({ scrollHeight: 800 });
    rerender({ model: model([turn("t1", ["i1a", "i1b", "i1c"]), turn("t2", ["i2"])]) });

    expect(el.scrollTop).toBe(200);
  });

  test("an append (no first-turn-id change) does NOT run the prepend scroll correction", () => {
    const { rerender, el, set } = mountScroll({ metrics: AT_BOTTOM, model: model([turn("t1", ["i1"])]) });
    el.scrollTop = 111; // arbitrary sentinel the stick/no-op path must not touch via the prepend math

    set({ scrollHeight: 2000 });
    rerender({ model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]) });

    // The stick-to-bottom path uses scrollToIndex (asserted elsewhere), not
    // a raw scrollTop write - this proves the PREPEND correction code path
    // specifically didn't also fire and stomp scrollTop on an append.
    expect(el.scrollTop).toBe(111);
  });

  test("a prepend while following the bottom re-targets the end", () => {
    // The mount's scrollToIndex(count-1, {align:"end"}) starts virtual-core's
    // reconcile loop, which keeps re-targeting the row INDEX it was handed. A
    // prepend shifts every row's index, so that index now names a row a page
    // above the true end, and the reconcile drags the viewport up there
    // (reproduced in the browser), leaving the reader short of the latest
    // with the jump-to-latest pill showing. Re-issuing the end target with
    // the NEW last row is what keeps the reconcile pointed at the bottom.
    const { rerender, scrollToIndex } = mountScroll({
      metrics: AT_BOTTOM,
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
    });
    scrollToIndex.mockClear(); // drop the initial-mount positioning call

    // t0 prepended above t1-t2, the reader still at the bottom.
    rerender({ model: model([turn("t0", ["i0"]), turn("t1", ["i1"]), turn("t2", ["i2"])]) });

    expect(scrollToIndex).toHaveBeenCalledWith(2, { align: "end" });
  });

  test("a prepend while scrolled away does NOT re-target the end", () => {
    const { rerender, scrollToIndex } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
    });
    scrollToIndex.mockClear();

    rerender({ model: model([turn("t0", ["i0"]), turn("t1", ["i1"]), turn("t2", ["i2"])]) });

    expect(scrollToIndex).not.toHaveBeenCalled();
  });

  // Not named in the brief's own test list, but a direct consequence of
  // storing the error anchor as an absolute turn INDEX (see "the error
  // anchor" describe block above): a prepend shifts every existing turn's
  // index by the prepended count, exactly like baselineItemCountRef already
  // does for the item count above - an anchor left un-shifted would silently
  // point at the wrong turn (or the wrong row entirely) the next time it's
  // clicked. Covered here rather than skipped since it's the same file,
  // same function, same class of staleness bug the existing prepend tests
  // already guard against for other refs.
  test("a prepend shifts an active error anchor's index to keep pointing at the same turn", () => {
    const { result, rerender, scrollToIndex } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"])]),
    });
    rerender({ model: model([turn("t1", ["i1"]), turn("t2", ["i2"], { status: "failed" })]) });
    expect(result.current.pillError).toBe(true);

    // loadOlder prepends t0 above t1 - t2 (the anchor, at index 1) must now
    // read as index 2.
    rerender({ model: model([turn("t0", ["i0"]), turn("t1", ["i1"]), turn("t2", ["i2"], { status: "failed" })]) });
    scrollToIndex.mockClear();

    act(() => result.current.jumpToBottom());

    expect(scrollToIndex).toHaveBeenCalledWith(2, { align: "start" });
  });

  // Review finding follow-up: the error-anchor scan tracks "already
  // accounted for" turns by ID (not a scan position), so a prepend bringing
  // in ALREADY-failed historical turns must explicitly mark them resolved -
  // otherwise a later, unrelated append-triggered scan would find that old
  // history as "the first unresolved failed turn" and wrongly anchor on
  // stale, already-known history instead of (or ahead of) a genuinely new,
  // live failure.
  test("a prepend bringing in an already-failed historical turn does not retroactively anchor it", () => {
    const { result, rerender, scrollToIndex } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t2", ["i2"])]),
    });

    // loadOlder pages in t0 (already-failed HISTORY) and t1 above t2 - a
    // past error the reader is only now scrolling up into, not a live event.
    rerender({
      model: model([
        turn("t0", ["i0"], { status: "failed", error: { message: "old" } }),
        turn("t1", ["i1"]),
        turn("t2", ["i2"]),
      ]),
    });
    expect(result.current.pillError).toBe(false);

    // A genuinely NEW, live failure afterward must still anchor correctly -
    // proving the prepend didn't corrupt tracking, just correctly ignored
    // the historical one.
    rerender({
      model: model([
        turn("t0", ["i0"], { status: "failed", error: { message: "old" } }),
        turn("t1", ["i1"]),
        turn("t2", ["i2"]),
        turn("t3", ["i3"], { status: "failed" }),
      ]),
    });
    expect(result.current.pillError).toBe(true);
    scrollToIndex.mockClear();

    act(() => result.current.jumpToBottom());

    expect(scrollToIndex).toHaveBeenCalledWith(3, { align: "start" }); // t3, not the historical t0
  });
});

describe("opening at the unseen reply", () => {
  const THREE_TURNS = () => model([turn("t1", ["i1"]), turn("t2", ["i2"]), turn("t3", ["i3"])]);

  // makeListHandle has no scrollToOffset; the landing's absolute placement is
  // observed through this spy.
  function withScrollToOffset(list: ReturnType<typeof makeListHandle>) {
    const scrollToOffset = vi.fn();
    const handle = list.ref.current;
    if (handle) handle.scrollToOffset = scrollToOffset;
    return scrollToOffset;
  }

  function mountOpening(
    options: {
      openAtRow?: number;
      measureUnseenLanding?: (el: HTMLElement) => number | undefined;
      initialViewCapture?: CapturedTranscriptView;
      metrics?: ScrollMetrics;
    } = {},
  ) {
    const list = makeListHandle();
    const scrollToOffset = withScrollToOffset(list);
    const measured = makeMeasure(options.metrics ?? SCROLLED_AWAY);
    const hook = renderHook(
      ({ r, m, openAtRow }: { r: string; m: ThreadModel | undefined; openAtRow: number | undefined }) =>
        useTranscriptScroll({
          ref: r,
          model: m,
          listRef: list.ref,
          loadOlder: vi.fn(() => Promise.resolve()),
          measure: measured.measure,
          openAtRow,
          measureUnseenLanding: options.measureUnseenLanding,
          initialViewCapture: options.initialViewCapture,
        }),
      {
        initialProps: {
          r: "ref_a",
          m: THREE_TURNS() as ThreadModel | undefined,
          openAtRow: ("openAtRow" in options ? options.openAtRow : 1) as number | undefined,
        },
      },
    );
    return { ...list, ...hook, ...measured, scrollToOffset };
  }

  test("a fresh open with an unseen reply lands at that row's start, not the end, with the pill on offer", () => {
    const { scrollToIndex, result } = mountOpening({ metrics: AT_BOTTOM });

    expect(scrollToIndex).toHaveBeenCalledWith(1, { align: "start" });
    expect(scrollToIndex).not.toHaveBeenCalledWith(expect.anything(), { align: "end" });
    expect(result.current.pillVisible).toBe(true);
  });

  test("the row-anchored opening gate lasts only until the landing settles", () => {
    let offset: number | undefined;
    const { result } = mountOpening({ measureUnseenLanding: () => offset });
    expect(result.current.openingAtRow).toBe(true);

    offset = 120;
    act(() => result.current.restoreViewAnchorAfterMeasurement());

    expect(result.current.openingAtRow).toBe(false);
  });

  test("the landing is finished by the divider's measured offset once its row renders", () => {
    let offset: number | undefined;
    const { el, result, scrollToOffset } = mountOpening({ measureUnseenLanding: () => offset });
    expect(scrollToOffset).not.toHaveBeenCalled();

    offset = 120;
    act(() => result.current.restoreViewAnchorAfterMeasurement());

    expect(el.scrollTop).toBe(120);
    expect(scrollToOffset).toHaveBeenCalledWith(120);
    expect(result.current.pillVisible).toBe(true);
  });

  test("a landing measured past the end of the transcript stops at the end", () => {
    let offset: number | undefined;
    const { el, result, scrollToOffset } = mountOpening({ measureUnseenLanding: () => offset });

    // SCROLLED_AWAY: 5000px of content in a 500px port, so the end is 4500.
    el.scrollTop = 4400;
    offset = 300;
    act(() => result.current.restoreViewAnchorAfterMeasurement());

    expect(el.scrollTop).toBe(4500);
    expect(scrollToOffset).toHaveBeenCalledWith(4500);
  });

  test("a list that reports committed geometry keeps the landing pending until a committed layout finds it in place", () => {
    let offset: number | undefined;
    const { el, ref, result, scrollToOffset } = mountOpening({ measureUnseenLanding: () => offset });
    const handle = ref.current;
    if (handle) handle.isMeasurementReady = () => true;
    const cancelPendingScroll = vi.fn();
    const layout = { isCurrent: () => true, cancelPendingScroll } as unknown as CommittedVirtualListLayout;

    // The first placement brings rows into the window that measure far from
    // their estimates, so the landing has moved by the next measurement.
    offset = 120;
    act(() => result.current.restoreViewAnchorAfterMeasurement(layout));
    expect(el.scrollTop).toBe(120);
    offset = 900;
    act(() => result.current.restoreViewAnchorAfterMeasurement(layout));
    expect(el.scrollTop).toBe(1020);
    expect(cancelPendingScroll).not.toHaveBeenCalled();

    // In place, but reported before the layout committed: still pending.
    offset = 0;
    act(() => result.current.restoreViewAnchorAfterMeasurement());
    expect(cancelPendingScroll).not.toHaveBeenCalled();

    // In place on a committed layout: settled, and the virtualizer's own
    // target is retired so its next reconcile cannot return to it.
    act(() => result.current.restoreViewAnchorAfterMeasurement(layout));
    expect(cancelPendingScroll).toHaveBeenCalledTimes(1);
    expect(scrollToOffset).toHaveBeenLastCalledWith(1020);

    // Settled means later measurements leave the reader alone.
    offset = 400;
    act(() => result.current.restoreViewAnchorAfterMeasurement(layout));
    expect(el.scrollTop).toBe(1020);
  });

  test("a landing clamped to the end of a still-estimated sizer does not start following the end", () => {
    let offset: number | undefined;
    const { el, result, set, rerender, scrollToIndex } = mountOpening({ measureUnseenLanding: () => offset });

    // The row's scroll request overshoots a sizer shorter than its estimate:
    // the port reads at its end for a frame while the landing is in flight.
    set({ scrollTop: 4500 });
    act(() => {
      el.dispatchEvent(new Event("scroll"));
    });
    expect(result.current.isFollowingBottom()).toBe(false);

    // Content appended meanwhile is not followed either.
    scrollToIndex.mockClear();
    rerender({
      r: "ref_a",
      m: model([turn("t1", ["i1"]), turn("t2", ["i2"]), turn("t3", ["i3"]), turn("t4", ["i4"])]),
      openAtRow: 1,
    });
    expect(scrollToIndex).not.toHaveBeenCalledWith(expect.anything(), { align: "end" });
    expect(result.current.pillVisible).toBe(true);
  });

  test("a landing waits for a transcript whose recorded bodies are still being restored", () => {
    // The restore's first paint is the evicted snapshot: empty turns that
    // still render the divider, in a transcript short enough to read as its
    // own end. Settling there would follow the end once the bodies arrive.
    setLocalOpening("ref_a", true);
    let offset: number | undefined = 0;
    const { el, result, set, rerender, scrollToIndex } = mountOpening({
      measureUnseenLanding: () => offset,
      metrics: AT_BOTTOM,
    });
    act(() => result.current.restoreViewAnchorAfterMeasurement());
    expect(result.current.isFollowingBottom()).toBe(false);
    expect(result.current.pillVisible).toBe(true);

    // The bodies restore: the landing is placed against the real geometry,
    // and the reader is not carried to the end.
    act(() => setLocalOpening("ref_a", false));
    set(SCROLLED_AWAY);
    offset = 300;
    act(() => result.current.restoreViewAnchorAfterMeasurement());
    expect(el.scrollTop).toBe(300);
    expect(result.current.isFollowingBottom()).toBe(false);

    scrollToIndex.mockClear();
    rerender({
      r: "ref_a",
      m: model([turn("t1", ["i1"]), turn("t2", ["i2"]), turn("t3", ["i3"]), turn("t4", ["i4"])]),
      openAtRow: 1,
    });
    expect(scrollToIndex).not.toHaveBeenCalledWith(expect.anything(), { align: "end" });
  });

  test("a pending landing follows the unseen reply to a new row when the rows above it change", () => {
    // Rows above the reply can coalesce or be prepended before its row has
    // rendered: the same turn is then a different row, outside the window
    // the first request brought in.
    let offset: number | undefined;
    const { el, result, rerender, scrollToIndex } = mountOpening({ measureUnseenLanding: () => offset, openAtRow: 2 });
    expect(scrollToIndex).toHaveBeenLastCalledWith(2, { align: "start" });

    rerender({ r: "ref_a", m: THREE_TURNS(), openAtRow: 1 });
    expect(scrollToIndex).toHaveBeenLastCalledWith(1, { align: "start" });

    offset = 60;
    act(() => result.current.restoreViewAnchorAfterMeasurement());
    expect(el.scrollTop).toBe(60);

    // Once landed, a later change of row is not a reason to move the reader.
    scrollToIndex.mockClear();
    rerender({ r: "ref_a", m: THREE_TURNS(), openAtRow: 0 });
    expect(scrollToIndex).not.toHaveBeenCalled();
  });

  test("a landing still in flight yields to the live end when something starts waiting there", () => {
    // A question surfaces while the reply's row has not rendered: the live
    // end, where the dock is, takes the opening back.
    let offset: number | undefined;
    const { el, result, rerender, scrollToIndex } = mountOpening({ measureUnseenLanding: () => offset });

    rerender({ r: "ref_a", m: THREE_TURNS(), openAtRow: undefined });
    expect(scrollToIndex).toHaveBeenLastCalledWith(2, { align: "end" });
    expect(result.current.isFollowingBottom()).toBe(true);

    // The withdrawn landing no longer places the reader.
    offset = 120;
    act(() => result.current.restoreViewAnchorAfterMeasurement());
    expect(el.scrollTop).toBe(0);
  });

  test("a landing measured above the port's top never lands before the start", () => {
    let offset: number | undefined;
    const { el, result, scrollToOffset } = mountOpening({ measureUnseenLanding: () => offset });

    el.scrollTop = 200;
    offset = -300;
    act(() => result.current.restoreViewAnchorAfterMeasurement());

    expect(el.scrollTop).toBe(0);
    expect(scrollToOffset).toHaveBeenCalledWith(0);
  });

  test("the landing waits while the divider is not rendered, then lands when it is", () => {
    let offset: number | undefined;
    const { el, result, scrollToOffset } = mountOpening({ measureUnseenLanding: () => offset });

    act(() => result.current.restoreViewAnchorAfterMeasurement());
    expect(el.scrollTop).toBe(0);
    expect(scrollToOffset).not.toHaveBeenCalled();

    offset = 80;
    act(() => result.current.restoreViewAnchorAfterMeasurement());
    expect(el.scrollTop).toBe(80);
    expect(scrollToOffset).toHaveBeenCalledWith(80);
  });

  test("a retained place away from the bottom wins over the unseen reply", () => {
    const { el, result, scrollToIndex, scrollToOffset } = mountOpening({
      initialViewCapture: RETAINED_AWAY_FROM_BOTTOM,
      measureUnseenLanding: () => 120,
    });

    act(() => result.current.restoreViewAnchorAfterMeasurement());

    expect(scrollToIndex).not.toHaveBeenCalledWith(1, { align: "start" });
    expect(scrollToOffset).not.toHaveBeenCalled();
    expect(el.scrollTop).toBe(0);
  });

  test("a reader's wheel before the divider renders cancels the landing", () => {
    let offset: number | undefined;
    const { el, result, set, scrollToOffset } = mountOpening({ measureUnseenLanding: () => offset });

    act(() => {
      el.dispatchEvent(new WheelEvent("wheel", { deltaY: 100, bubbles: true }));
      el.scrollTop = 40;
      set({ scrollTop: 40 });
      el.dispatchEvent(new Event("scroll"));
    });
    offset = 200;
    act(() => result.current.restoreViewAnchorAfterMeasurement());

    expect(el.scrollTop).toBe(40);
    expect(scrollToOffset).not.toHaveBeenCalled();
  });

  test("a landing that measures at the bottom follows the end from then on", async () => {
    let offset: number | undefined;
    const { result, set, rerender, scrollToIndex } = mountOpening({ measureUnseenLanding: () => offset });
    expect(result.current.pillVisible).toBe(true);

    offset = 120;
    set(AT_BOTTOM);
    await act(async () => {
      result.current.restoreViewAnchorAfterMeasurement();
    });
    expect(result.current.pillVisible).toBe(false);

    scrollToIndex.mockClear();
    rerender({
      r: "ref_a",
      m: model([turn("t1", ["i1"]), turn("t2", ["i2"]), turn("t3", ["i3"]), turn("t4", ["i4"])]),
      openAtRow: 1,
    });
    expect(scrollToIndex).toHaveBeenCalledWith(3, { align: "end" });
  });

  test("a same-session remount lands at the end, not at the unseen reply again", () => {
    const list = makeListHandle();
    withScrollToOffset(list);
    const handle = list.ref.current;
    const { measure } = makeMeasure(SCROLLED_AWAY);
    const { result, rerender } = renderHook(
      ({ m }: { m: ThreadModel | undefined }) =>
        useTranscriptScroll({
          ref: "ref_a",
          model: m,
          listRef: list.ref,
          loadOlder: vi.fn(() => Promise.resolve()),
          measure,
          openAtRow: 1,
          measureUnseenLanding: () => 120,
        }),
      { initialProps: { m: THREE_TURNS() as ThreadModel | undefined } },
    );
    expect(list.scrollToIndex).toHaveBeenCalledWith(1, { align: "start" });
    list.scrollToIndex.mockClear();

    (list.ref as { current: VirtualListHandle | null }).current = null;
    rerender({ m: undefined });
    expect(result.current.pillNeedsYou).toBe(false);
    (list.ref as { current: VirtualListHandle | null }).current = handle;
    rerender({ m: THREE_TURNS() });

    expect(list.scrollToIndex).toHaveBeenCalledWith(2, { align: "end" });
    expect(list.scrollToIndex).not.toHaveBeenCalledWith(1, { align: "start" });
  });

  test("switching to another session opens it at that session's own unseen reply", () => {
    const { rerender, scrollToIndex } = mountOpening({ openAtRow: 1 });
    scrollToIndex.mockClear();

    rerender({ r: "ref_b", m: THREE_TURNS(), openAtRow: 2 });

    expect(scrollToIndex).toHaveBeenCalledWith(2, { align: "start" });
    expect(scrollToIndex).not.toHaveBeenCalledWith(expect.anything(), { align: "end" });
  });
});

describe("mount positioning", () => {
  // A remounted reader restores its retained place after its rows measure, so
  // the mount saw only estimates that fit the port. The restore's own landing
  // grows the content below an offset that advanced from 0; that is the
  // reader's place, not a correction below an end they were following.
  test("a retained placement's landing is the reader's place, not content measured in below the end", () => {
    const { result, el, set } = mountScroll({
      metrics: { scrollTop: 0, scrollHeight: 192, clientHeight: 400 },
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
      initialViewCapture: RETAINED_AWAY_FROM_BOTTOM,
    });

    act(() => {
      el.scrollTop = 100;
      set({ scrollTop: 100, scrollHeight: 1700 });
      el.dispatchEvent(new Event("scroll"));
    });

    expect(el.scrollTop).toBe(100);
    expect(result.current.pillVisible).toBe(true);
  });

  test("a fresh ref with no saved scroll position starts at the bottom", () => {
    const { scrollToIndex } = mountScroll({
      metrics: AT_BOTTOM,
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
      ref: "ref_never_seen",
    });

    expect(scrollToIndex).toHaveBeenCalledWith(1, { align: "end" });
  });

  test("kata cmjb: reopening a session lands at the end even when the viewport was left scrolled away", () => {
    // Pre-cmjb, a per-ref scroll offset persisted across close/reopen
    // (threads.ts scrollPositions + a debounced writer here) and was
    // restored on mount in preference to the bottom. Jesse's call on the
    // kata: clicking into a session defaults to the latest content, always
    // — so the whole persistence was removed, and mount unconditionally
    // scrolls to the last turn. SCROLLED_AWAY metrics stand in for "the
    // reader left this pane mid-history"; el.scrollTop staying 0 proves no
    // stored offset was written back.
    const { el, scrollToIndex } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
    });

    expect(scrollToIndex).toHaveBeenCalledWith(1, { align: "end" });
    expect(el.scrollTop).toBe(0);
  });

  test("hydration opens at the final transcript turn after content becomes available, past an interstitial marker", () => {
    const list = makeListHandle();
    const handle = list.ref.current;
    (list.ref as { current: VirtualListHandle | null }).current = null;
    const { measure } = makeMeasure(AT_BOTTOM);
    const { rerender } = renderHook(
      ({ m }) =>
        useTranscriptScroll({
          ref: "ref_hydrating",
          model: m,
          listRef: list.ref,
          loadOlder: vi.fn(() => Promise.resolve()),
          measure,
        }),
      { initialProps: { m: undefined as ThreadModel | undefined } },
    );

    (list.ref as { current: VirtualListHandle | null }).current = handle;
    rerender({
      m: model([turn("t1", ["i1"]), { id: "interstitial", status: "completed", items: [] }, turn("t2", ["i2"])]),
    });

    expect(list.scrollToIndex).toHaveBeenCalledWith(2, { align: "end" });
  });
});

// The Session pane is NOT keyed by ref (DockHost's PaneHost renders
// <Component params=...> with no key), so clicking a different session in the
// sidebar updates params.ref on the SAME mounted component instance. Without
// a reset, useTranscriptScroll's per-mount refs (initializedRef,
// wasAtBottomRef, baselineItemCountRef, firstTurnIdRef,
// resolvedFailedTurnIdsRef, errorAnchorIndex) all persist across the ref
// change, so the new session opens wherever the virtualizer defaults (the
// scroll-to-bottom is skipped) and stick-to-bottom / pill counts are
// computed against the PREVIOUS session's scroll state. These tests prove the
// ref change re-initializes all of that.
describe("ref change on a persistent pane instance (sidebar click to a different session)", () => {
  test("changing ref cancels a pending view anchor before the fresh-open scroll-to-bottom", () => {
    const { ref, el, scrollToIndex } = makeListHandle();
    scrollToIndex.mockImplementation((_index, options) => {
      if (options.align === "end") el.scrollTop = 900;
    });
    const { measure } = makeMeasure({ scrollTop: 300, scrollHeight: 1200, clientHeight: 300 });
    let positions: ViewAnchorPosition[] = [
      { id: "ref-a-tool", sourceIndex: 4, index: 4, offset: -18, height: 40, isMessage: false },
    ];
    const { result, rerender } = renderHook(
      ({ r }) =>
        useTranscriptScroll({
          ref: r,
          model: model([turn("t1", ["i1"])]),
          listRef: ref,
          loadOlder: vi.fn(() => Promise.resolve()),
          measure,
          measureAnchors: () => positions,
        }),
      { initialProps: { r: "ref_a" } },
    );

    act(() => result.current.captureViewAnchor());
    positions = [{ id: "ref-b-message", sourceIndex: 5, index: 0, offset: 0, height: 96, isMessage: true }];
    rerender({ r: "ref_b" });
    act(() => result.current.restoreViewAnchorAfterMeasurement());

    expect(el.scrollTop).toBe(900);
  });

  test("changing ref re-runs the scroll-to-bottom for the new session", () => {
    const { rerender, scrollToIndex } = mountScroll({
      metrics: AT_BOTTOM,
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
      ref: "ref_a",
    });
    // Initial mount scrolled to bottom for ref_a.
    expect(scrollToIndex).toHaveBeenCalledWith(1, { align: "end" });
    scrollToIndex.mockClear();

    // Sidebar click to a different session reuses the same hook instance.
    rerender({ ref: "ref_b" });

    // The new session must also land at the bottom.
    expect(scrollToIndex).toHaveBeenCalledWith(1, { align: "end" });
  });

  test("changing ref resets the pill count and baseline, so the new session doesn't inherit the old one's unseen count", () => {
    const { result, rerender, scrollToIndex } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"])]),
      ref: "ref_a",
    });
    // Append while scrolled away -> pill counts for ref_a.
    rerender({ ref: "ref_a", model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]) });
    expect(result.current.pillCount).toBe(1);

    // Switch to ref_b (sidebar click). Pill must reset to 0 and the scroll-to-bottom must fire.
    scrollToIndex.mockClear();
    rerender({ ref: "ref_b", model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]) });

    expect(result.current.pillCount).toBe(0);
    expect(scrollToIndex).toHaveBeenCalledWith(1, { align: "end" });
  });

  test("changing ref clears an active error anchor so the new session doesn't inherit the old one's failed-turn anchor", () => {
    const { result, rerender, scrollToIndex } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"])]),
      ref: "ref_a",
    });
    // Append a failed turn on ref_a (scrolled away) -> becomes the error anchor.
    rerender({ ref: "ref_a", model: model([turn("t1", ["i1"]), turn("t2", ["i2"], { status: "failed" })]) });
    expect(result.current.pillError).toBe(true);

    // Switch to ref_b (no failed turn). The error anchor must clear.
    scrollToIndex.mockClear();
    rerender({ ref: "ref_b", model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]) });

    expect(result.current.pillError).toBe(false);
    expect(scrollToIndex).toHaveBeenCalledWith(1, { align: "end" });
  });
});

// A same-ref remount (the model briefly goes undefined - e.g. a store resync
// that clears the thread, or the same ref re-hydrating - so VirtualList
// unmounts then remounts) must also re-run the scroll-to-bottom.
// initializedRef was left true from the first hydration; without a reset the
// remount skips the scroll-to-bottom and strands the reader at the top.
describe("same-ref remount (model undefined -> defined on the same ref)", () => {
  test("re-hydrating the same ref after the model went undefined re-runs the scroll-to-bottom", () => {
    const list = makeListHandle();
    const handle = list.ref.current;
    const { measure } = makeMeasure(AT_BOTTOM);
    const { result, rerender } = renderHook(
      ({ m }) =>
        useTranscriptScroll({
          ref: "ref_a",
          model: m,
          listRef: list.ref,
          loadOlder: vi.fn(() => Promise.resolve()),
          measure,
        }),
      { initialProps: { m: model([turn("t1", ["i1"]), turn("t2", ["i2"])]) as ThreadModel | undefined } },
    );
    // Initial mount scrolled to bottom.
    expect(list.scrollToIndex).toHaveBeenCalledWith(1, { align: "end" });
    list.scrollToIndex.mockClear();

    // Model goes undefined (VirtualList unmounts). listRef reads null.
    (list.ref as { current: VirtualListHandle | null }).current = null;
    rerender({ m: undefined as ThreadModel | undefined });
    expect(result.current.pillCount).toBe(0);

    // Model re-hydrates (VirtualList remounts). Must scroll to bottom again.
    (list.ref as { current: VirtualListHandle | null }).current = handle;
    rerender({ m: model([turn("t1", ["i1"]), turn("t2", ["i2"])]) });

    expect(list.scrollToIndex).toHaveBeenCalledWith(1, { align: "end" });
  });
});

describe("view-mode anchor preservation", () => {
  test("exact and nearest restoration stay within transformed row indexes", () => {
    const transformedAnchors: ViewAnchorPosition[] = [
      { id: "tool-1", sourceIndex: 1, index: 0, offset: 0, isMessage: false },
      { id: "agent-2", sourceIndex: 2, index: 0, offset: 0, isMessage: true },
      { id: "agent-4", sourceIndex: 4, index: 1, offset: 0, isMessage: true },
    ];
    const firstAnchor = transformedAnchors[0];
    if (!firstAnchor) throw new Error("missing transformed test anchor");

    expect(restoreTopAnchor(captureTopAnchor(firstAnchor), transformedAnchors)).toEqual({
      id: "tool-1",
      index: 0,
      offset: 0,
    });
    expect(
      restoreTopAnchor(
        captureTopAnchor({ id: "hidden", sourceIndex: 3, index: 0, offset: 18, isMessage: false }),
        transformedAnchors,
      ),
    ).toEqual({ id: "agent-2", index: 0, offset: 18 });
    expect(transformedAnchors.every((anchor) => anchor.index >= 0 && anchor.index < 2)).toBe(true);
  });

  test("an anchor captured on a call that has since folded restores to its run row", () => {
    // roborev on PR #947: only the first folded entry's id used to map to the
    // run; the second and third had no anchor to restore to.
    const positions: ViewAnchorPosition[] = [
      { id: "run:a", sourceIndex: 0, index: 0, offset: 0, isMessage: false, members: ["a", "b", "c"] },
      { id: "agent-4", sourceIndex: 4, index: 1, offset: 0, isMessage: true },
    ];
    expect(
      restoreTopAnchor(
        captureTopAnchor({ id: "b", sourceIndex: 1, index: 0, offset: 12, isMessage: false }),
        positions,
      ),
    ).toEqual({ id: "run:a", index: 0, offset: 12 });
  });

  // roborev on PR #947 (round seven): one source item wears a different id
  // per view - intent:<id> in Intent, <id> in Tools/Full, run:<id> once it
  // folds - so a restore across a view change has to match by source
  // identity (with the source index agreeing), not by the literal id.
  test("a position captured on an intent proxy restores to the same source item in a tool-call view", () => {
    const positions: ViewAnchorPosition[] = [
      { id: "a", sourceIndex: 0, index: 0, offset: 0, isMessage: false },
      { id: "b", sourceIndex: 1, index: 1, offset: 0, isMessage: false },
      { id: "agent-4", sourceIndex: 4, index: 2, offset: 0, isMessage: true },
    ];
    expect(
      restoreTopAnchor(
        captureTopAnchor({ id: "intent:b", sourceIndex: 1, index: 0, offset: 7, isMessage: false }),
        positions,
      ),
    ).toEqual({ id: "b", index: 1, offset: 7 });
  });

  test("a position captured on an intent proxy restores to the folded run that now holds its source item", () => {
    const positions: ViewAnchorPosition[] = [
      { id: "run:a", sourceIndex: 0, index: 0, offset: 0, isMessage: false, members: ["a", "b", "c"] },
      { id: "agent-4", sourceIndex: 4, index: 1, offset: 0, isMessage: true },
    ];
    expect(
      restoreTopAnchor(
        captureTopAnchor({ id: "intent:b", sourceIndex: 1, index: 0, offset: 7, isMessage: false }),
        positions,
      ),
    ).toEqual({ id: "run:a", index: 0, offset: 7 });
  });

  test("a tool-call view position restores to its intent proxy in Intent view", () => {
    const positions: ViewAnchorPosition[] = [
      { id: "intent:b", sourceIndex: 1, index: 3, offset: 0, isMessage: false },
      { id: "agent-4", sourceIndex: 4, index: 4, offset: 0, isMessage: true },
    ];
    expect(
      restoreTopAnchor(captureTopAnchor({ id: "b", sourceIndex: 1, index: 0, offset: 7, isMessage: false }), positions),
    ).toEqual({ id: "intent:b", index: 3, offset: 7 });
  });

  test("the same identity at a different source index is another item: the nearest message wins instead", () => {
    const positions: ViewAnchorPosition[] = [
      { id: "agent-0", sourceIndex: 0, index: 0, offset: 0, isMessage: true },
      { id: "intent:b", sourceIndex: 5, index: 1, offset: 0, isMessage: false },
    ];
    expect(
      restoreTopAnchor(captureTopAnchor({ id: "b", sourceIndex: 1, index: 0, offset: 7, isMessage: false }), positions),
    ).toEqual({ id: "agent-0", index: 0, offset: 7 });
  });

  test("captures and restores the same stable entry and viewport offset", () => {
    const anchor = captureTopAnchor({ id: "turn-4", sourceIndex: 4, index: 4, offset: 18, isMessage: true });

    expect(restoreTopAnchor(anchor, [{ id: "turn-4", sourceIndex: 4, index: 2, offset: 18, isMessage: true }])).toEqual(
      { id: "turn-4", index: 2, offset: 18 },
    );
  });

  test("captures the stable row crossing the viewport top, not the first rendered overscan row", () => {
    let positions: ViewAnchorPosition[] = [
      { id: "overscan-1", sourceIndex: 1, index: 1, offset: -220, height: 80, isMessage: true },
      { id: "turn-4", sourceIndex: 4, index: 4, offset: -18, height: 96, isMessage: true },
      { id: "turn-5", sourceIndex: 5, index: 5, offset: 78, height: 96, isMessage: true },
    ];
    const { result, rerender, ref } = mountScroll({
      metrics: { scrollTop: 500, scrollHeight: 2000, clientHeight: 400 },
      model: model([turn("t1", ["i1"])]),
      viewKey: "everything",
      measureAnchors: () => positions,
    });
    const el = ref.current?.getScrollElement();
    if (el) el.scrollTop = 500;

    act(() => result.current.captureViewAnchor());
    positions = [{ id: "turn-4", sourceIndex: 4, index: 2, offset: -70, height: 96, isMessage: true }];
    rerender({ viewKey: "intent" });

    expect(ref.current?.getScrollElement()?.scrollTop).toBe(448);
  });

  test("falls forward when the following user or agent entry is the nearest surviving message", () => {
    const anchor = captureTopAnchor({ id: "tool-4", sourceIndex: 4, index: 4, offset: 18, isMessage: false });

    expect(
      restoreTopAnchor(anchor, [
        { id: "user-2", sourceIndex: 2, index: 1, offset: 70, isMessage: true },
        { id: "agent-5", sourceIndex: 5, index: 2, offset: -30, isMessage: true },
      ]),
    ).toEqual({ id: "agent-5", index: 2, offset: 18 });
  });

  test("a hidden anchor falls back to the preceding message when it is closer than the following message", () => {
    const anchor = captureTopAnchor({
      id: "tool-9",
      sourceIndex: 9,
      index: 9,
      offset: 18,
      height: 40,
      isMessage: false,
    });

    expect(
      restoreTopAnchor(anchor, [
        { id: "user-8", sourceIndex: 8, index: 3, offset: 70, height: 40, isMessage: true },
        { id: "agent-12", sourceIndex: 12, index: 4, offset: -30, height: 40, isMessage: true },
      ]),
    ).toEqual({ id: "user-8", index: 3, offset: 18 });
  });

  test("a mode switch restores the stable entry after hidden tool rows change the list height", () => {
    let positions: ViewAnchorPosition[] = [{ id: "turn-4", sourceIndex: 4, index: 4, offset: 18, isMessage: true }];
    const measureAnchors = () => positions;
    const { result, rerender, el, scrollToIndex } = mountScroll({
      metrics: { scrollTop: 300, scrollHeight: 1200, clientHeight: 300 },
      model: model([turn("t1", ["i1"]), turn("turn-4", ["i4"])]),
      viewKey: "everything",
      measureAnchors,
    });
    scrollToIndex.mockClear();
    el.scrollTop = 300;

    act(() => result.current.captureViewAnchor());
    positions = [{ id: "turn-4", sourceIndex: 4, index: 1, offset: -82, isMessage: true }];
    rerender({ viewKey: "intent" });

    expect(scrollToIndex).not.toHaveBeenCalled();
    expect(el.scrollTop).toBe(200);
  });

  test("a mixed turn restores its actual top-visible message instead of the turn's first entry", () => {
    let positions: ViewAnchorPosition[] = [
      { id: "user-1", sourceIndex: 8, index: 3, offset: -240, height: 60, isMessage: true },
      { id: "tool-1", sourceIndex: 9, index: 3, offset: -180, height: 162, isMessage: false },
      { id: "agent-1", sourceIndex: 10, index: 3, offset: -18, height: 96, isMessage: true },
    ];
    const anchorEntries = [
      { id: "user-1", sourceIndex: 8, index: 3, isMessage: true },
      { id: "tools:tool-1:tool-1", sourceIndex: 9, index: 3, isMessage: false },
      { id: "agent-1", sourceIndex: 10, index: 3, isMessage: true },
    ];
    const { result, rerender, el, scrollToIndex } = mountScroll({
      metrics: { scrollTop: 300, scrollHeight: 1200, clientHeight: 300 },
      model: model([turn("mixed-turn", ["user-1", "tool-1", "agent-1"])]),
      viewKey: "everything",
      anchorEntries,
      measureAnchors: () => positions,
    });
    scrollToIndex.mockClear();
    el.scrollTop = 300;

    act(() => result.current.captureViewAnchor());
    positions = [
      { id: "user-1", sourceIndex: 8, index: 3, offset: -130, height: 60, isMessage: true },
      { id: "tools:tool-1:tool-1", sourceIndex: 9, index: 3, offset: -70, height: 40, isMessage: false },
      { id: "agent-1", sourceIndex: 10, index: 3, offset: -30, height: 96, isMessage: true },
    ];
    rerender({ viewKey: "intent" });

    expect(scrollToIndex).not.toHaveBeenCalled();
    expect(el.scrollTop).toBe(288);
  });

  test("uses normalized scroll proportion when no surrounding message survives", () => {
    const { ref, el, scrollToIndex } = makeListHandle();
    const metrics = makeMeasure({ scrollTop: 450, scrollHeight: 1200, clientHeight: 300 });
    let positions: ViewAnchorPosition[] = [{ id: "tool-only", sourceIndex: 4, index: 4, offset: 18, isMessage: false }];
    const { result, rerender } = renderHook(
      ({ viewKey }) =>
        useTranscriptScroll({
          ref: "ref_a",
          model: model([turn("t1", ["i1"])]),
          listRef: ref,
          loadOlder: vi.fn(() => Promise.resolve()),
          measure: metrics.measure,
          viewKey,
          measureAnchors: () => positions,
        }),
      { initialProps: { viewKey: "everything" } },
    );
    scrollToIndex.mockClear();

    act(() => result.current.captureViewAnchor());
    positions = [];
    metrics.set({ scrollTop: 0, scrollHeight: 600, clientHeight: 300 });
    rerender({ viewKey: "intent" });

    expect(scrollToIndex).not.toHaveBeenCalled();
    expect(el.scrollTop).toBe(150);
  });

  test("applies the saved pixel offset after an initially unmeasured fallback row is measured", () => {
    let positions: ViewAnchorPosition[] = [
      { id: "tool-4", sourceIndex: 4, index: 4, offset: 18, height: 40, isMessage: false },
    ];
    const anchorEntries = [{ id: "agent-5", sourceIndex: 5, index: 5, isMessage: true }];
    const { result, rerender, el, scrollToIndex } = mountScroll({
      metrics: { scrollTop: 300, scrollHeight: 1200, clientHeight: 300 },
      model: model([turn("t1", ["i1"])]),
      viewKey: "everything",
      anchorEntries,
      measureAnchors: () => positions,
    });

    act(() => result.current.captureViewAnchor());
    positions = [];
    rerender({ viewKey: "intent" });
    expect(scrollToIndex).toHaveBeenCalledWith(5, { align: "start" });

    el.scrollTop = 480;
    positions = [{ id: "agent-5", sourceIndex: 5, index: 5, offset: 0, height: 96, isMessage: true }];
    act(() => result.current.restoreViewAnchorAfterMeasurement());

    expect(el.scrollTop).toBe(462);
  });
});

test.each([
  ["zero", "useful"],
  ["shells", "useful"],
  ["partial", "useful"],
  ["zero", "empty"],
  ["partial", "empty"],
  ["shells", "reader-intent"],
  ["shells", "disposed"],
])("retained older placement waits for the opening through %s projection, settling %s", async (projection, outcome) => {
  setLocalOpening("delayed-thread", true);
  const geometry = { width: 500, viewportHeight: 300, rowHeights: [0, projection === "partial" ? 600 : 0] };
  const external = installTranscriptGeometry(() => geometry);
  const ref = createRef<VirtualListHandle>();
  const lifetime = conversationPaneLifetime({
    id: "delayed-retained-reader",
    type: "transcript",
    params: { ref: "delayed-thread" },
    slot: "main",
  });
  const view = retainedTranscriptReadView(lifetime, "delayed-thread", "transcript");
  let registration: ReturnType<typeof useTranscriptViewRegistration>;
  const initial: CapturedTranscriptView = {
    anchorId: "older-entry",
    anchorOffset: -100,
    normalizedOffset: 100 / 900,
    followingBottom: false,
    readingPoint: { entryHeight: 600, viewportHeight: 300, viewportWidth: 1000 },
  };
  function Reader({ ready }: { ready: boolean }) {
    const useful = ready && outcome !== "empty";
    const count = ready ? (useful ? 2 : 0) : projection !== "zero" ? 2 : 0;
    registration = useTranscriptViewRegistration({
      enabled: true,
      id: "delayed-retained-reader",
      logicalRef: "delayed-thread",
      readView: view,
      listRef: ref,
      initialViewCapture: initial,
      renderedRowCount: count,
      anchorEntries: useful
        ? [{ id: "older-entry", index: 0, sourceIndex: 0, isMessage: true }]
        : !ready && projection === "partial"
          ? [{ id: "latest-entry", index: 1, sourceIndex: 1, isMessage: true }]
          : [],
    });
    return createElement(
      "section",
      { "data-testid": "transcript-virtual-list" },
      createElement(VirtualList, {
        ref,
        count,
        dynamic: true,
        anchorToEnd: !registration.hasRetainedPlacement(),
        estimateSize: () => 600,
        getItemKey: (index) => index,
        renderRow: (index) =>
          useful || (!ready && projection === "partial" && index === 1)
            ? createElement(
                "div",
                {
                  "data-view-anchor-id": index === 0 ? "older-entry" : "latest-entry",
                  "data-view-anchor-index": index,
                  "data-view-anchor-source-index": index,
                  "data-view-anchor-message": "true",
                },
                `Message ${index}`,
              )
            : null,
        onLayout: registration.restoreAfterLayout,
      }),
    );
  }
  const mounted = await act(async () => render(createElement(Reader, { ready: false })));
  try {
    await act(async () => external.notify());
    expect(ref.current?.getScrollElement()?.scrollTop).toBe(0);
    expect(registration!.hasRetainedPlacement()).toBe(true);
    if (outcome === "reader-intent") act(() => view.supersedePositioning());
    if (outcome === "disposed") act(() => view.dispose());
    geometry.rowHeights = [900, 600];
    await act(async () => mounted.rerender(createElement(Reader, { ready: true })));
    await act(async () => external.notify());
    if (outcome === "useful" || outcome === "empty") expect(ref.current?.getScrollElement()?.scrollTop).toBe(0);
    else {
      // A newer choice is never replaced by the old reading point at settlement.
      act(() => {
        if (ref.current?.getScrollElement()) ref.current.getScrollElement()!.scrollTop = 400;
      });
    }
    // Settlement alone must retry already committed geometry, without another
    // resize, body publication or parent layout effect. Existing width reflow
    // keeps 100/(600-300) of the new 900-300 usable reading depth: 200px.
    await act(async () => setLocalOpening("delayed-thread", false));
    expect(ref.current?.getScrollElement()?.scrollTop).toBe(outcome === "empty" ? 0 : outcome === "useful" ? 200 : 400);
    expect(registration!.hasRetainedPlacement()).toBe(false);
    if (outcome === "useful")
      expect(
        ref.current?.getScrollElement()?.querySelector('[data-view-anchor-id="older-entry"]')?.getBoundingClientRect()
          .top,
      ).toBe(-200);
  } finally {
    mounted.unmount();
    view.dispose();
    external.restore();
  }
});

async function renderRegistrationList() {
  const geometry = { width: 500, viewportHeight: 300, rowHeights: [600, 600] };
  const external = installTranscriptGeometry(
    () => geometry,
    (element) => {
      const port = element.closest("[data-test-registration-list]")?.firstElementChild;
      return port instanceof HTMLElement ? port : undefined;
    },
  );
  const ref = createRef<VirtualListHandle>();
  let layout: CommittedVirtualListLayout | undefined;
  const mounted = await act(async () =>
    render(
      createElement(
        "section",
        { "data-test-registration-list": true },
        createElement(VirtualList, {
          ref,
          count: 2,
          dynamic: true,
          estimateSize: () => 600,
          renderRow: (index) => createElement("div", null, `Message ${index}`),
          onLayout: (next) => {
            layout = next;
          },
        }),
      ),
    ),
  );
  const handle = ref.current;
  const el = handle?.getScrollElement();
  if (!handle || !el) throw new Error("Real registration list has no scroll port");
  const scrollToIndex = vi.spyOn(handle, "scrollToIndex");
  return {
    ref,
    el,
    geometry,
    scrollToIndex,
    commit(registration: ReturnType<typeof useTranscriptViewRegistration>) {
      external.notify();
      if (!layout?.isCurrent()) throw new Error("Real registration list has no committed geometry");
      registration.restoreAfterLayout(layout);
    },
    dispose() {
      mounted.unmount();
      external.restore();
    },
  };
}

describe("registered transcript view preservation", () => {
  test("a viewport reflow preserves following-bottom intent from the reader", async () => {
    const list = await renderRegistrationList();
    try {
      const positions = [{ id: "row-0", sourceIndex: 0, index: 0, offset: -100, height: 600, isMessage: true }];
      const { result } = renderHook(() =>
        useTranscriptViewRegistration({
          enabled: true,
          id: "following-reflow",
          listRef: list.ref,
          measureAnchors: () => positions,
          anchorEntries: [{ id: "row-0", sourceIndex: 0, index: 0, isMessage: true }],
          renderedRowCount: 2,
          followingBottom: () => true,
        }),
      );
      list.el.scrollTop = 500;
      await act(async () => list.commit(result.current));
      expect(captureElementView(list.el).followingBottom).toBe(false);

      list.geometry.width = 352;
      await act(async () => list.commit(result.current));
      expect(list.el.scrollTop).toBe(list.el.scrollHeight - list.el.clientHeight);
    } finally {
      cleanup();
      list.dispose();
    }
  });

  test("captures the visible anchor and refreshes focus without scanning entries when focus leaves them", () => {
    const el = document.createElement("div");
    const anchor = document.createElement("div");
    anchor.dataset.viewAnchorId = "agent-4";
    anchor.dataset.viewAnchorSourceIndex = "4";
    const focusedDescendant = document.createElement("button");
    anchor.append(focusedDescendant);
    el.append(anchor);
    document.body.append(el);
    focusedDescendant.focus();

    const captured = captureElementView(
      el,
      () => ({ scrollTop: 950, scrollHeight: 1000, clientHeight: 50 }),
      () => [{ id: "agent-4", sourceIndex: 4, index: 2, offset: 18, height: 96, isMessage: true }],
    );

    expect(captured).toMatchObject({
      anchorId: "agent-4",
      anchorOffset: 18,
      normalizedOffset: 1,
      followingBottom: true,
      focusedEntryId: "agent-4",
    });
    const scans = vi.spyOn(el, "querySelectorAll");
    el.tabIndex = -1;
    el.focus();
    const onPort = captureTranscriptFocus(el, captured);
    expect(onPort.focusedEntryId).toBeUndefined();
    const composer = document.createElement("textarea");
    document.body.append(composer);
    composer.focus();
    const outside = captureTranscriptFocus(el, captured);
    expect(outside.focusedEntryId).toBeUndefined();
    expect(outside.anchorId).toBe(captured.anchorId);
    expect(scans).not.toHaveBeenCalled();
    focusedDescendant.focus();
    expect(captureTranscriptFocus(el, outside).focusedEntryId).toBe(captured.focusedEntryId);
    composer.remove();
    el.remove();
  });

  test("restores a surviving focused entry and focuses the stable fallback when it disappears", async () => {
    const list = await renderRegistrationList();
    try {
      const oldAnchor = document.createElement("div");
      oldAnchor.dataset.viewAnchorId = "tool-old";
      oldAnchor.dataset.viewAnchorSourceIndex = "4";
      const oldEntry = document.createElement("button");
      oldAnchor.append(oldEntry);
      list.el.append(oldAnchor);
      const fallback = document.createElement("div");
      fallback.tabIndex = -1;
      document.body.append(fallback);
      oldEntry.focus();

      let positions: ViewAnchorPosition[] = [
        { id: "tool-old", sourceIndex: 4, index: 1, offset: 18, height: 40, isMessage: false },
      ];
      const anchorEntries = [{ id: "tool-old", sourceIndex: 4, index: 1, isMessage: false }];
      const { result, rerender } = renderHook(
        ({ viewKey, entries }) =>
          useTranscriptViewRegistration({
            enabled: true,
            id: "pane",
            layout: "desktop",
            viewKey,
            listRef: list.ref,
            measureAnchors: () => positions,
            anchorEntries: entries,
            renderedRowCount: 2,
            focusFallback: () => fallback.focus(),
          }),
        { initialProps: { viewKey: "everything", entries: anchorEntries } },
      );
      await act(async () => list.commit(result.current));

      positions = [{ id: "tool-old", sourceIndex: 4, index: 0, offset: 2, height: 40, isMessage: false }];
      act(() => {
        transitionTranscriptViews(
          () => rerender({ viewKey: "intent", entries: anchorEntries }),
          "Transcript display changed",
        );
      });
      expect(document.activeElement).toBe(oldEntry);

      positions = [{ id: "tool-old", sourceIndex: 4, index: 0, offset: 2, height: 40, isMessage: false }];
      act(() => {
        transitionTranscriptViews(() => {
          oldAnchor.remove();
          positions = [{ id: "agent-new", sourceIndex: 5, index: 1, offset: 0, height: 96, isMessage: true }];
          rerender({
            viewKey: "tools",
            entries: [{ id: "agent-new", sourceIndex: 5, index: 1, isMessage: true }],
          });
        }, "Transcript display changed again");
      });
      expect(document.activeElement).toBe(fallback);
      list.el.remove();
      fallback.remove();
    } finally {
      cleanup();
      list.dispose();
    }
  });

  test("waits for a virtualized source alias and restores the same descendant from Intent to Tools", async () => {
    const list = await renderRegistrationList();
    try {
      const intentAnchor = document.createElement("div");
      intentAnchor.dataset.viewAnchorId = "intent:tool-1";
      intentAnchor.dataset.viewAnchorSourceIndex = "4";
      const intentButton = document.createElement("button");
      intentAnchor.append(intentButton);
      list.el.append(intentAnchor);
      const focusFallback = vi.fn();
      intentButton.focus();

      let positions: ViewAnchorPosition[] = [
        { id: "intent:tool-1", sourceIndex: 4, index: 0, offset: 18, height: 40, isMessage: false },
      ];
      const intentEntries = [{ id: "intent:tool-1", sourceIndex: 4, index: 0, isMessage: false }];
      const { result, rerender } = renderHook(
        ({ viewKey, entries }) =>
          useTranscriptViewRegistration({
            enabled: true,
            id: "alias-pane",
            layout: "desktop",
            viewKey,
            listRef: list.ref,
            measureAnchors: () => positions,
            anchorEntries: entries,
            renderedRowCount: 2,
            focusFallback,
          }),
        { initialProps: { viewKey: "intent", entries: intentEntries } },
      );
      await act(async () => list.commit(result.current));

      act(() => {
        transitionTranscriptViews(() => {
          intentAnchor.remove();
          positions = [];
          rerender({
            viewKey: "tools",
            entries: [{ id: "tool-1", sourceIndex: 4, index: 1, isMessage: false }],
          });
        }, "Transcript display changed");
      });
      expect(list.scrollToIndex).toHaveBeenCalledWith(1, { align: "start" });
      expect(focusFallback).not.toHaveBeenCalled();
      await act(async () => list.commit(result.current));
      expect(list.el.scrollTop).toBe(600);

      const toolAnchor = document.createElement("div");
      toolAnchor.dataset.viewAnchorId = "tool-1";
      toolAnchor.dataset.viewAnchorSourceIndex = "4";
      const toolButton = document.createElement("button");
      toolAnchor.append(toolButton);
      list.el.append(toolAnchor);
      positions = [{ id: "tool-1", sourceIndex: 4, index: 1, offset: 18, height: 40, isMessage: false }];
      act(() => result.current.restoreAfterMeasurement());

      expect(document.activeElement).toBe(toolButton);
      expect(focusFallback).not.toHaveBeenCalled();
      list.el.remove();
    } finally {
      cleanup();
      list.dispose();
    }
  });

  test("restores focus to the summary of a remounted disclosure", async () => {
    const list = await renderRegistrationList();
    try {
      const anchor = document.createElement("div");
      anchor.dataset.viewAnchorId = "watch-1";
      anchor.dataset.viewAnchorSourceIndex = "4";
      const disclosure = document.createElement("details");
      const summary = document.createElement("summary");
      summary.textContent = "job_watch";
      disclosure.append(summary);
      anchor.append(disclosure);
      list.el.append(anchor);
      const focusFallback = vi.fn();
      summary.focus();
      expect(document.activeElement).toBe(summary);

      const positions: ViewAnchorPosition[] = [
        { id: "watch-1", sourceIndex: 4, index: 0, offset: 18, height: 40, isMessage: false },
      ];
      const entries = [{ id: "watch-1", sourceIndex: 4, index: 0, isMessage: false }];
      const { result, rerender } = renderHook(
        ({ viewKey }) =>
          useTranscriptViewRegistration({
            enabled: true,
            id: "remounted-summary-pane",
            layout: "desktop",
            viewKey,
            listRef: list.ref,
            measureAnchors: () => positions,
            anchorEntries: entries,
            renderedRowCount: 2,
            focusFallback,
          }),
        { initialProps: { viewKey: "desktop" } },
      );
      await act(async () => list.commit(result.current));

      act(() => {
        transitionTranscriptViews(() => {
          const remounted = document.createElement("details");
          const remountedSummary = document.createElement("summary");
          remountedSummary.textContent = "job_watch";
          remounted.append(remountedSummary);
          anchor.replaceChildren(remounted);
          rerender({ viewKey: "phone" });
        }, "Transcript display changed");
      });
      await act(async () => list.commit(result.current));
      act(() => result.current.restoreAfterMeasurement());

      const remountedSummary = anchor.querySelector("summary");
      expect(remountedSummary).not.toBeNull();
      expect(document.activeElement).toBe(remountedSummary);
      expect(focusFallback).not.toHaveBeenCalled();
      list.el.remove();
    } finally {
      cleanup();
      list.dispose();
    }
  });
});

// A requestAnimationFrame stub that keeps the callbacks instead of dropping
// them, and only ever runs the ones a test names, so React's own frames are
// left alone.
function captureFrames() {
  const scheduled = new Map<number, FrameRequestCallback>();
  const cancelled: number[] = [];
  let nextHandle = 0;
  const raf = vi.spyOn(window, "requestAnimationFrame").mockImplementation((callback) => {
    nextHandle += 1;
    scheduled.set(nextHandle, callback);
    return nextHandle;
  });
  const caf = vi.spyOn(window, "cancelAnimationFrame").mockImplementation((handle) => {
    cancelled.push(handle);
    scheduled.delete(handle);
  });
  const pending = () => [...scheduled.keys()];
  return {
    cancelled,
    pending,
    /** Handles that appeared while `schedule` ran and are still uncancelled. */
    scheduledBy(schedule: () => void): number[] {
      const before = pending();
      schedule();
      return pending().filter((handle) => !before.includes(handle));
    },
    run(handles: number[]) {
      for (const handle of handles) {
        const callback = scheduled.get(handle);
        scheduled.delete(handle);
        callback?.(0);
      }
    },
    restore() {
      raf.mockRestore();
      caf.mockRestore();
    },
  };
}

// A native scrolling key's smooth scroll starts a frame or two AFTER the key:
// Chrome dispatched Shift-Space's first scroll event 20ms after its keydown,
// after the gesture's one-frame clear had already run (#3880), and once 37.8ms
// after it (#4065). Unrecorded, the reader's backward movement left
// VirtualList's size-change rule unprotected.
describe("native key scrolling that begins a frame later", () => {
  const PORT: ScrollMetrics = { scrollTop: 900, scrollHeight: 2000, clientHeight: 500 };

  function mountKeyReader(port: ScrollMetrics = PORT) {
    const frames = captureFrames();
    const onReaderMovement = vi.fn();
    const { measure, rerender, el, set } = mountScroll({
      metrics: port,
      model: model([turn("t1", ["i1"]), turn("t2", ["i2"])]),
      onReaderMovement,
    });
    definePort(el, port);
    const mountFrames = frames.pending();
    return {
      el,
      onReaderMovement,
      rerender,
      set,
      shiftSpace: () =>
        act(() => {
          el.dispatchEvent(new KeyboardEvent("keydown", { key: " ", shiftKey: true, bubbles: true, cancelable: true }));
        }),
      wheelUp: () => act(() => el.dispatchEvent(new WheelEvent("wheel", { deltaY: -120, bubbles: true }))),
      runFrame: () => act(() => frames.run(frames.pending().filter((handle) => !mountFrames.includes(handle)))),
      scrollTo: (scrollTop: number) =>
        act(() => {
          el.scrollTop = scrollTop;
          set({ scrollTop });
          el.dispatchEvent(new Event("scroll"));
        }),
      // The virtualizer keeping the reader's row in place as a row above the
      // viewport grows: content and offset move together.
      growAbove: (delta: number) =>
        act(() => {
          const metrics = measure();
          el.scrollTop = metrics.scrollTop + delta;
          set({ scrollTop: metrics.scrollTop + delta, scrollHeight: metrics.scrollHeight + delta });
          el.dispatchEvent(new Event("scroll"));
        }),
      // Content measured in below the viewport: the offset holds.
      growBelow: (delta: number) =>
        act(() => {
          const scrollHeight = measure().scrollHeight + delta;
          definePort(el, { ...measure(), scrollHeight });
          set({ scrollHeight });
          el.dispatchEvent(new Event("scroll"));
        }),
      restore: frames.restore,
    };
  }

  test("the key's first scroll event, one frame late, is recorded as the reader's movement", () => {
    const reader = mountKeyReader();
    try {
      reader.shiftSpace();
      reader.runFrame();
      reader.scrollTo(880);

      expect(reader.onReaderMovement).toHaveBeenCalledWith(900);
    } finally {
      reader.restore();
    }
  });

  // Chrome sometimes starts the smooth scroll a frame later still: 37.8ms
  // after Shift-Space's keydown in cascadeguard, against about 20ms usually
  // (#4065).
  test("the key's first scroll event, on the third frame, is recorded as the reader's movement", () => {
    const reader = mountKeyReader();
    try {
      reader.shiftSpace();
      reader.runFrame();
      reader.runFrame();
      reader.scrollTo(880);

      expect(reader.onReaderMovement).toHaveBeenCalledWith(900);
    } finally {
      reader.restore();
    }
  });

  test("a measurement correction between the key and its scroll leaves the key's movement recorded", () => {
    const reader = mountKeyReader();
    try {
      reader.shiftSpace();
      reader.growAbove(100);
      reader.runFrame();
      reader.scrollTo(980);

      expect(reader.onReaderMovement).toHaveBeenCalledTimes(1);
      expect(reader.onReaderMovement).toHaveBeenCalledWith(1000);
    } finally {
      reader.restore();
    }
  });

  test("a key whose scroll never starts stops counting as a gesture after its third frame", () => {
    const reader = mountKeyReader();
    try {
      reader.shiftSpace();
      reader.runFrame();
      reader.runFrame();
      reader.runFrame();
      reader.scrollTo(880);

      expect(reader.onReaderMovement).not.toHaveBeenCalled();
    } finally {
      reader.restore();
    }
  });

  // Over-marking is the harmful direction: a key whose scroll never starts
  // must not veto the bottom-hold correction once its frames are over.
  test("a correction after an un-scrolled key's three frames is still applied", () => {
    const reader = mountKeyReader({ scrollTop: 1500, scrollHeight: 2000, clientHeight: 500 });
    try {
      reader.shiftSpace();
      reader.runFrame();
      reader.runFrame();
      reader.runFrame();
      reader.growBelow(300);

      expect(reader.el.scrollTop).toBe(1800);
    } finally {
      reader.restore();
    }
  });

  test("a key whose instant scroll consumed its marker lends no extra frames to the next gesture", () => {
    const reader = mountKeyReader();
    try {
      reader.shiftSpace();
      reader.scrollTo(880);
      reader.wheelUp();
      reader.runFrame();
      reader.scrollTo(860);

      expect(reader.onReaderMovement).not.toHaveBeenCalledWith(880);
    } finally {
      reader.restore();
    }
  });

  // A key's marker forgotten before its frames run must not lend its extra
  // frames to the next gesture: a wheel's marker still lasts one frame.
  test.each([
    [
      "the document going hidden",
      () => {
        Object.defineProperty(document, "visibilityState", { configurable: true, get: () => "hidden" });
        try {
          act(() => document.dispatchEvent(new Event("visibilitychange")));
        } finally {
          Reflect.deleteProperty(document, "visibilityState");
        }
      },
    ],
    ["a session switch", (reader: ReturnType<typeof mountKeyReader>) => act(() => reader.rerender({ ref: "ref_b" }))],
  ])("%s forgets the key's extra frames", (_label, forget) => {
    const reader = mountKeyReader();
    try {
      reader.shiftSpace();
      forget(reader);
      reader.wheelUp();
      reader.runFrame();
      reader.scrollTo(880);

      expect(reader.onReaderMovement).not.toHaveBeenCalled();
    } finally {
      reader.restore();
    }
  });
});

// A frame marker cannot bound the key's smooth scroll: the first scroll event
// can arrive after the marker's frames (#4065: 37.8ms late once, 54.4ms
// another time, about 20ms usually), and then the reader's movement is never
// recorded and VirtualList's size-change rule is never armed. The key knows its
// direction at keydown, so the rule is armed there instead of waiting for the
// event.
describe("a native backward key arms the reading-point rule at keydown", () => {
  test("a row measurement between the key and its smooth scroll leaves the reading point in place", async () => {
    const scene = await act(async () =>
      mountReaderScene("shift-space-arms-backward", [1600, 1000], {
        estimate: 500,
        viewportHeight: 400,
      }),
    );
    try {
      await scene.start(900);
      const port = scene.port();
      expect(port.scrollTop).toBe(900);
      // A row above the reading point grows on the key's own commit, and the
      // smooth scroll has delivered no scroll event yet.
      scene.geometry.rowHeights[0] = 1700;
      await act(async () => {
        port.dispatchEvent(new KeyboardEvent("keydown", { key: " ", shiftKey: true, bubbles: true, cancelable: true }));
        scene.external.notify((target) => target.dataset.index === "0");
      });
      await act(async () => scene.frames.release());
      expect(port.scrollTop).toBe(900);
    } finally {
      scene.dispose();
    }
  });
});

describe("no-model / not-yet-mounted safety", () => {
  test("model undefined (thread still loading): no crash, empty result", () => {
    const { result } = mountScroll({ metrics: AT_BOTTOM, model: undefined });

    expect(result.current.pillCount).toBe(0);
    expect(result.current.pillNeedsYou).toBe(false);
    expect(() => result.current.jumpToBottom()).not.toThrow();
  });

  test("listRef.current null (VirtualList not yet mounted, e.g. an empty transcript): no crash", () => {
    const notMountedRef = createRef<VirtualListHandle>() as React.RefObject<VirtualListHandle | null>;
    const { result } = renderHook(() =>
      useTranscriptScroll({
        ref: "ref_a",
        model: model([]),
        listRef: notMountedRef,
        loadOlder: vi.fn(() => Promise.resolve()),
      }),
    );

    expect(result.current.pillCount).toBe(0);
  });
});

describe("ask dock activation edge (roborev PR #854)", () => {
  // The pending-questions dock is a virtual row now (TranscriptBody's
  // trailingRow), and an in-progress ask_user item COMPLETING activates it
  // without any turn/item shape change - neither itemCount nor firstTurnId
  // nor failedTurns moves, so the content-changed effect never fires for
  // it. Without a dedicated edge, the dock would appear invisibly below a
  // scrolled-away reader while the composer's input row is hidden, leaving
  // no visible path to the answer controls.
  test("a dock activating while the reader is scrolled away surfaces the new-content pill as needs-you", () => {
    const { result, rerender, scrollToIndex } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"])]),
      loadOlder: vi.fn(),
      askDockPending: false,
      askDockActivationEpoch: 0,
      renderedRowCount: 1,
    });
    expect(result.current.pillCount).toBe(0);

    // The item completes: the transcript's shape is unchanged, only the
    // dock activates (and the wire's askPending flips, which is what makes
    // the pill needs-you). The row count grows by the synthetic dock row.
    rerender({
      model: model([turn("t1", ["i1"])], { askPending: true }),
      askDockPending: true,
      askDockActivationEpoch: 1,
      renderedRowCount: 2,
    });

    expect(result.current.pillCount).toBe(1);
    expect(result.current.pillNeedsYou).toBe(true);

    // The pill's jump lands on the dock row itself (the count fix's half).
    act(() => result.current.jumpToBottom());
    expect(scrollToIndex).toHaveBeenLastCalledWith(1, { align: "end" });
    expect(result.current.pillCount).toBe(0);
  });

  test("a dock activating while the reader is at the bottom adds no pill", () => {
    const { result, rerender } = mountScroll({
      metrics: AT_BOTTOM,
      model: model([turn("t1", ["i1"])]),
      loadOlder: vi.fn(),
      askDockPending: false,
      askDockActivationEpoch: 0,
    });

    rerender({
      model: model([turn("t1", ["i1"])], { askPending: true }),
      askDockPending: true,
      askDockActivationEpoch: 1,
    });

    // The end-anchored list already followed the appended row into view -
    // a pill would claim there is something unseen when there is not.
    expect(result.current.pillCount).toBe(0);
  });

  test("a session opened with an already-pending ask does not fire the edge", () => {
    const { result } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"])], { askPending: true }),
      loadOlder: vi.fn(),
      askDockPending: true,
      askDockActivationEpoch: 1,
    });
    // Initial mount scrolls to the end (the dock row is visible) - nothing
    // is unseen, so no pill.
    expect(result.current.pillCount).toBe(0);
  });

  test("an atomic pending-set replacement re-fires the edge for a scrolled-away reader", () => {
    // Pending throughout: a snapshot resync swapped the old (answered
    // elsewhere) batch for a new one. askDockPending never leaves true,
    // so a boolean edge could never re-fire - the epoch is the signal.
    const { result, rerender } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"])], { askPending: true }),
      loadOlder: vi.fn(),
      askDockPending: true,
      askDockActivationEpoch: 1,
    });
    expect(result.current.pillCount).toBe(0); // mount: no edge

    rerender({ model: model([turn("t1", ["i1"])], { askPending: true }), askDockActivationEpoch: 2 });

    expect(result.current.pillCount).toBe(1);
    expect(result.current.pillNeedsYou).toBe(true);
  });
});

test("the pill is needs-you on the dock edge even when the wire's snapshot-only askPending has not landed", () => {
  // model.askPending stays FALSE throughout: the field is
  // snapshot-authoritative (only hydrateThread sets it - no notification
  // carries it, per reducer.test.ts), so a live-arriving ask leaves it
  // unset until the next snapshot. The dock's own pending signal is the
  // live one.
  const { result, rerender } = mountScroll({
    metrics: SCROLLED_AWAY,
    model: model([turn("t1", ["i1"])]),
    loadOlder: vi.fn(),
    askDockPending: false,
    askDockActivationEpoch: 0,
  });

  rerender({ model: model([turn("t1", ["i1"])]), askDockPending: true, askDockActivationEpoch: 1 });

  expect(result.current.pillCount).toBe(1);
  expect(result.current.pillNeedsYou).toBe(true);
});

// The transcript's paging triggers used to fire on POSITION alone: any scroll
// that left scrollTop small - the mount's own placement, a measurement
// correction, a session opened near the top - read as "the reader wants older
// turns". The gate is the reader's own upward movement (and the keyboard chords
// that cannot be observed from the port): only then does the 3-viewport band
// above the top authorize a page.
describe("gated upward lookahead", () => {
  test("an overflowing opening that settles near the top pages nothing without reader movement", () => {
    const { ref, el } = makeListHandle();
    const { measure } = makeMeasure({ scrollTop: 100, scrollHeight: 600, clientHeight: 500 });
    const loadOlder = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(el, "offsetHeight", { configurable: true, value: 500 });
    Object.defineProperty(el, "clientHeight", { configurable: true, value: 500 });
    Object.defineProperty(el, "scrollHeight", { configurable: true, value: 600 });
    setLocalOpening("ref_a", true);
    try {
      renderHook(() =>
        useTranscriptScroll({
          ref: "ref_a",
          model: model([turn("t1", ["i1"])], { olderCursor: "cursor" }),
          listRef: ref,
          loadOlder,
          measure,
        }),
      );

      // scrollTop 100 of a 600px transcript in a 500px viewport: the reader is
      // at its bottom, and the near-top band is 1500px wide. Only the mount
      // scroll put them there.
      act(() => {
        setLocalOpening("ref_a", false);
      });

      expect(loadOlder).not.toHaveBeenCalled();
    } finally {
      setLocalOpening("ref_a", false);
    }
  });

  test("an upward request made during the opening pages once the restored transcript settles", () => {
    const { ref, el } = makeListHandle();
    const { measure } = makeMeasure({ scrollTop: 100, scrollHeight: 600, clientHeight: 500 });
    const loadOlder = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(el, "offsetHeight", { configurable: true, value: 500 });
    Object.defineProperty(el, "clientHeight", { configurable: true, value: 500 });
    Object.defineProperty(el, "scrollHeight", { configurable: true, value: 600 });
    setLocalOpening("ref_a", true);
    try {
      const { result } = renderHook(() =>
        useTranscriptScroll({
          ref: "ref_a",
          model: model([turn("t1", ["i1"])], { olderCursor: "cursor" }),
          listRef: ref,
          loadOlder,
          measure,
        }),
      );

      act(() => {
        result.current.pageAtBoundary(-1);
      });

      // The restore is still painting its rows: the demand waits.
      expect(loadOlder).not.toHaveBeenCalled();

      act(() => {
        setLocalOpening("ref_a", false);
      });

      expect(loadOlder).toHaveBeenCalledTimes(1);
    } finally {
      setLocalOpening("ref_a", false);
    }
  });

  test("markReaderScrolledUp authorizes the band, and a jump to latest or a new ref retires it", () => {
    const handleA = makeListHandle();
    const handleB = makeListHandle();
    const measureA = makeMeasure(SCROLLED_AWAY);
    const measureB = makeMeasure(SCROLLED_AWAY);
    const loadA = vi.fn().mockResolvedValue(undefined);
    const loadB = vi.fn().mockResolvedValue(undefined);
    const { result, rerender } = renderHook(
      ({ r, handle, loadOlder, measure }) =>
        useTranscriptScroll({
          ref: r,
          model: model([turn("t1", ["i1"])], { olderCursor: "cursor" }),
          listRef: handle.ref,
          loadOlder,
          measure,
        }),
      { initialProps: { r: "ref_a", handle: handleA, loadOlder: loadA, measure: measureA.measure } },
    );
    expect(result.current.isReaderScrolledUp()).toBe(false);

    // The transcript's own keyboard chords write scrollTop from `window`, so no
    // port listener sees them; they report the reader's direction here.
    act(() => result.current.markReaderScrolledUp());
    expect(result.current.isReaderScrolledUp()).toBe(true);
    act(() => {
      measureA.set({ scrollTop: 400 });
      handleA.el.dispatchEvent(new Event("scroll"));
    });
    expect(loadA).toHaveBeenCalledTimes(1);

    // Asking for the live end is not reading history.
    act(() => result.current.jumpToBottom());
    expect(result.current.isReaderScrolledUp()).toBe(false);

    act(() => result.current.markReaderScrolledUp());
    expect(result.current.isReaderScrolledUp()).toBe(true);
    rerender({ r: "ref_b", handle: handleB, loadOlder: loadB, measure: measureB.measure });
    expect(result.current.isReaderScrolledUp()).toBe(false);
  });

  test("a genuine upward scroll pages inside the three-viewport band and not outside it", () => {
    const loadOlder = vi.fn().mockResolvedValue(undefined);
    const { el, set } = mountScroll({
      metrics: { scrollTop: 3000, scrollHeight: 9000, clientHeight: 500 },
      model: model([turn("t1", ["i1"])], { olderCursor: "cursor" }),
      loadOlder,
    });

    // 1600px from the top of a 500px viewport: the band is three viewports
    // (1500px), so the reader is still outside it.
    wheelUpAndScroll(el, set, 3000, 1600);
    expect(loadOlder).not.toHaveBeenCalled();

    // The reader keeps going: 1450px is inside the band, and the band stays
    // armed across the movement.
    set({ scrollTop: 1450 });
    act(() => {
      el.dispatchEvent(new Event("scroll"));
    });
    expect(loadOlder).toHaveBeenCalledTimes(1);
  });
});

describe("the error anchor's viewport intersection", () => {
  // The virtualizer renders rows at `data-index`, and the failed turn's end cap
  // carries `data-turn-error`. jsdom performs no layout, so the rects are
  // defined outright: the port's box is the viewport the reader sees.
  function mountErrorRow(el: HTMLDivElement, top: number, bottom: number): void {
    const row = document.createElement("div");
    row.setAttribute("data-index", "1");
    const cap = document.createElement("div");
    cap.setAttribute("data-turn-error", "");
    row.appendChild(cap);
    el.appendChild(row);
    const rect = new DOMRect(0, top, 100, bottom - top);
    Object.defineProperty(row, "getBoundingClientRect", { configurable: true, value: () => rect });
    Object.defineProperty(cap, "getBoundingClientRect", { configurable: true, value: () => rect });
  }

  function mountViewport(el: HTMLDivElement): void {
    Object.defineProperty(el, "getBoundingClientRect", {
      configurable: true,
      value: () => new DOMRect(0, 0, 300, 500),
    });
  }

  function anchored(handle: ReturnType<typeof makeListHandle>) {
    const seam = makeMeasure(SCROLLED_AWAY);
    const rendered = renderHook(
      ({ m }) =>
        useTranscriptScroll({
          ref: "ref_a",
          model: m,
          listRef: handle.ref,
          loadOlder: vi.fn(() => Promise.resolve()).mockResolvedValue(undefined),
          measure: seam.measure,
        }),
      { initialProps: { m: model([turn("t1", ["i1"])]) } },
    );
    rendered.rerender({ m: model([turn("t1", ["i1"]), turn("t2", ["i2"], { status: "failed" })]) });
    return { ...rendered, set: seam.set };
  }

  test("a failed row inside the virtualizer's overscan but below the viewport does not resolve the anchor", () => {
    const handle = makeListHandle();
    mountViewport(handle.el);
    mountErrorRow(handle.el, 600, 640); // rendered, far below the port's box
    const { result, set } = anchored(handle);

    act(() => {
      // The virtualizer reports the row as rendered (it is in the overscan),
      // which the old range check took as "seen".
      handle.setVisibleRange({ startIndex: 1, endIndex: 1 });
      set({ scrollTop: 0 });
      handle.el.dispatchEvent(new Event("scroll"));
    });

    expect(result.current.pillError).toBe(true);
    expect(result.current.pillArrowDirection).toBe("down");
  });

  test("the anchor resolves once its error cap is actually inside the viewport", () => {
    const handle = makeListHandle();
    mountViewport(handle.el);
    mountErrorRow(handle.el, 100, 140);
    const { result } = anchored(handle);

    act(() => {
      handle.setVisibleRange({ startIndex: 1, endIndex: 1 });
      handle.el.dispatchEvent(new Event("scroll"));
    });

    expect(result.current.pillError).toBe(false);
    // Only the anchor cleared: the failed turn's own item is still unseen
    // content below the reader.
    expect(result.current.pillCount).toBe(1);
  });

  test("reaching the bottom with the failed row above clears the count but not the anchor", () => {
    const handle = makeListHandle();
    mountViewport(handle.el);
    mountErrorRow(handle.el, -200, -160); // a page up, out of the viewport
    const { result, set } = anchored(handle);

    act(() => {
      handle.setVisibleRange({ startIndex: 2, endIndex: 4 });
      handle.el.dispatchEvent(new Event("scroll"));
    });
    expect(result.current.pillArrowDirection).toBe("up");

    // The reader reaches the true bottom while the failure is still higher up.
    act(() => {
      set({ scrollTop: 500, scrollHeight: 1000, clientHeight: 500 });
      handle.el.dispatchEvent(new Event("scroll"));
    });

    expect(result.current.pillCount).toBe(0);
    expect(result.current.pillError).toBe(true);
    expect(result.current.pillArrowDirection).toBe("up");
  });

  test("an unmounted failed row above the visible range points the arrow up", () => {
    const handle = makeListHandle();
    mountViewport(handle.el);
    const other = document.createElement("div");
    other.setAttribute("data-index", "5");
    handle.el.appendChild(other); // rows exist; the anchor's row does not
    const { result } = anchored(handle);

    act(() => {
      handle.setVisibleRange({ startIndex: 5, endIndex: 9 });
      handle.el.dispatchEvent(new Event("scroll"));
    });

    expect(result.current.pillError).toBe(true);
    expect(result.current.pillArrowDirection).toBe("up");
  });

  test("jumping to an unmounted failed row resolves the anchor once committed layout mounts its cap inside the viewport", () => {
    const handle = makeListHandle();
    mountViewport(handle.el);
    const other = document.createElement("div");
    other.setAttribute("data-index", "0");
    handle.el.appendChild(other);
    const { result } = anchored(handle);

    // Click the error pill and let the scroll event arrive before row 1 mounts.
    act(() => {
      result.current.jumpToBottom();
      handle.setVisibleRange({ startIndex: 0, endIndex: 0 });
      handle.el.dispatchEvent(new Event("scroll"));
    });
    expect(result.current.pillError).toBe(true);

    // Row 1 mounts offscreen first: a committed layout must keep the anchor active.
    mountErrorRow(handle.el, 600, 640);
    const committedLayout = { isCurrent: () => true } as unknown as CommittedVirtualListLayout;
    act(() => {
      handle.setVisibleRange({ startIndex: 1, endIndex: 1 });
      result.current.restoreViewAnchorAfterMeasurement(committedLayout);
    });
    expect(result.current.pillError).toBe(true);
    expect(result.current.pillArrowDirection).toBe("down");

    // Once the destination row is inside the viewport, a non-current layout waits
    // and the committed layout clears the error anchor with no second scroll event.
    const row = handle.el.querySelector<HTMLElement>('[data-index="1"]');
    const cap = row?.querySelector<HTMLElement>("[data-turn-error]");
    if (!row || !cap) throw new Error("expected mounted error row and cap");
    const visibleRect = new DOMRect(0, 100, 100, 40);
    Object.defineProperty(row, "getBoundingClientRect", { configurable: true, value: () => visibleRect });
    Object.defineProperty(cap, "getBoundingClientRect", { configurable: true, value: () => visibleRect });

    const pendingLayout = { isCurrent: () => false } as unknown as CommittedVirtualListLayout;
    act(() => {
      result.current.restoreViewAnchorAfterMeasurement(pendingLayout);
    });
    expect(result.current.pillError).toBe(true);

    act(() => {
      result.current.restoreViewAnchorAfterMeasurement(committedLayout);
    });
    expect(result.current.pillError).toBe(false);

    // A subsequent click now heads to the live end instead of repeating the jump to row 1.
    handle.scrollToIndex.mockClear();
    act(() => {
      result.current.jumpToBottom();
    });
    expect(handle.scrollToIndex).toHaveBeenCalledWith(expect.any(Number), { align: "end" });
  });
});

// A prepend can leave the leading turn's id untouched (items arrive above the
// reader inside that turn) or move it while the reader's first loaded item stays
// put (a whole turn inserted above an empty leading turn). The first ITEM's
// stable identity catches both; backfill must not inflate the pill or yank a
// reader who is scrolled away.
describe("prepend detection across the first item's identity", () => {
  const keyed = (id: string, turnId: string) => item(id, turnId, { transcriptKey: `k-${id}` });
  const keyedTurn = (id: string, ids: string[]): TurnModel => ({
    id,
    status: "completed",
    items: ids.map((each) => keyed(each, id)),
  });

  test.each([
    {
      name: "a split turn prepending items above the reader inside the leading turn",
      before: [keyedTurn("t1", ["i2", "i3"])],
      after: [keyedTurn("t1", ["i1", "i2", "i3"])],
    },
    {
      name: "a whole turn prepended above an empty leading turn",
      before: [turn("t1", []), keyedTurn("t2", ["i2"])],
      after: [keyedTurn("t0", ["i0"]), turn("t1", []), keyedTurn("t2", ["i2"])],
    },
    {
      name: "a split turn behind a prepended empty leading turn",
      before: [turn("t0", []), keyedTurn("t2", ["i2", "i3"])],
      after: [turn("t0", []), keyedTurn("t2", ["i1", "i2", "i3"])],
    },
  ])("$name is backfill, not new content", ({ before, after }) => {
    const { result, rerender, scrollToIndex } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model(before, { olderCursor: "cursor" }),
    });
    scrollToIndex.mockClear();

    rerender({ model: model(after, { olderCursor: "cursor" }) });

    expect(result.current.pillCount).toBe(0);
    // A reader who is scrolled away is left where they are reading.
    expect(scrollToIndex).not.toHaveBeenCalled();
  });

  // A bare-stamp failure settles with NO items (the real wire's EventError
  // shape), so a page of history can prepend a turn that changes only the
  // leading turn's id. Its failure is history the reader is paging into, not a
  // live failure to anchor the pill on.
  test("an item-less failed turn prepended above a non-empty leading turn is backfill, not a live failure", () => {
    const { result, rerender, scrollToIndex } = mountScroll({
      metrics: SCROLLED_AWAY,
      model: model([turn("t1", ["i1"])], { olderCursor: "cursor" }),
    });
    scrollToIndex.mockClear();

    rerender({
      model: model([{ id: "t0", status: "failed", items: [], error: { message: "boom" } }, turn("t1", ["i1"])], {
        olderCursor: "cursor",
      }),
    });

    expect(result.current.pillError).toBe(false);
    expect(result.current.pillCount).toBe(0);
    expect(scrollToIndex).not.toHaveBeenCalled();
  });
});

describe("bounded reader window bindings", () => {
  test("a bounded window stays off-tail and jump to latest waits for the warm view", () => {
    const { ref, scrollToIndex } = makeListHandle();
    const { measure, set } = makeMeasure({ scrollTop: 700, scrollHeight: 1000, clientHeight: 300 });
    const returnToLive = vi.fn();
    const live = (...ids: string[]) => model([turn("live", ids)]);
    const initial = live("i1", "i2", "i3");
    const older = model([turn("past", ["a", "b", "c"])], { olderCursor: "cursor" });
    const initialProps: { tail: ThreadModel; page?: ThreadModel } = { tail: initial };
    const { result, rerender } = renderHook(
      ({ tail, page }) =>
        useTranscriptScroll({
          ref: "ref_a",
          model: page ?? tail,
          tail,
          listRef: ref,
          loadOlder: vi.fn(() => Promise.resolve()),
          measure,
          hasNewer: !!page,
          returnToLive: page ? returnToLive : undefined,
          renderedRowCount: 3,
        }),
      { initialProps },
    );
    expect(result.current.isFollowingBottom()).toBe(true);
    expect(result.current.pillVisible).toBe(false);

    rerender({ tail: initial, page: older });
    expect(result.current.isFollowingBottom()).toBe(false);
    expect(result.current.pillVisible).toBe(true);
    expect(result.current.pillCount).toBe(0);

    set({ scrollTop: 700 });
    act(() => {
      ref.current?.getScrollElement()?.dispatchEvent(new Event("scroll"));
    });

    expect(result.current.isFollowingBottom()).toBe(false);
    expect(result.current.pillVisible).toBe(true);
    set({ scrollTop: 100 });
    act(() => {
      ref.current?.getScrollElement()?.dispatchEvent(new Event("scroll"));
    });
    rerender({ tail: live("i2", "i3", "i4"), page: older });
    expect(result.current.pillCount).toBe(1);
    const edited = live("i2", "i3", "i4");
    edited.turns[0]!.items[2]!.text = "updated";
    rerender({ tail: edited, page: model([turn("past", ["a", "b", "c", "d"])]) });
    expect(result.current.pillCount).toBe(1);
    rerender({ tail: live("i4", "i5", "i6"), page: older });
    const latest = live("i5", "i6", "i7");
    rerender({ tail: latest, page: older });
    expect(result.current.pillCount).toBe(4);
    scrollToIndex.mockClear();

    act(() => result.current.jumpToBottom());
    expect(returnToLive).toHaveBeenCalledTimes(1);
    expect(scrollToIndex).not.toHaveBeenCalled();

    rerender({ tail: latest });
    expect(result.current.pillCount).toBe(0);
    expect(returnToLive).toHaveBeenCalledTimes(1);
    expect(scrollToIndex).toHaveBeenCalledWith(2, { align: "end" });
  });

  test("a row jump still lands on its row while newer history exists", () => {
    const returnToLive = vi.fn();
    const { result, scrollToIndex } = mountScroll({
      metrics: { scrollTop: 100, scrollHeight: 1000, clientHeight: 300 },
      model: model([turn("t1", ["i1", "i2", "i3"])]),
      hasNewer: true,
      returnToLive,
    });
    scrollToIndex.mockClear();

    act(() => result.current.jumpToRow(1));

    expect(scrollToIndex).toHaveBeenCalledWith(1, { align: "start" });
    expect(returnToLive).not.toHaveBeenCalled();
    expect(result.current.holdsPlace).toBe(true);
    expect(result.current.pillVisible).toBe(true);
  });

  test("jump to latest releases a held page that still includes the tail", () => {
    const { ref, scrollToIndex } = makeListHandle();
    const { measure } = makeMeasure({ scrollTop: 100, scrollHeight: 1000, clientHeight: 300 });
    const returnToLive = vi.fn();
    const { result, rerender } = renderHook(
      ({ expanded }: { expanded: boolean }) =>
        useTranscriptScroll({
          ref: "ref_a",
          model: model([turn("t1", expanded ? ["i1", "i2", "i3", "i4", "i5"] : ["i3", "i4", "i5"])]),
          listRef: ref,
          loadOlder: vi.fn(() => Promise.resolve()),
          measure,
          hasNewer: false,
          returnToLive: expanded ? returnToLive : undefined,
          renderedRowCount: expanded ? 5 : 3,
        }),
      { initialProps: { expanded: true } },
    );
    scrollToIndex.mockClear();

    act(() => result.current.jumpToBottom());
    expect(returnToLive).toHaveBeenCalledTimes(1);
    expect(scrollToIndex).not.toHaveBeenCalled();

    rerender({ expanded: false });
    expect(returnToLive).toHaveBeenCalledTimes(1);
    expect(scrollToIndex).toHaveBeenCalledWith(2, { align: "end" });
  });
});
