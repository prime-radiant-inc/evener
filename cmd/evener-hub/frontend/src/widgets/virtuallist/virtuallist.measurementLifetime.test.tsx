import type { Virtualizer } from "@tanstack/react-virtual";
import { act, cleanup, render } from "@testing-library/react";
import { createRef, StrictMode } from "react";
import { expect, test, vi } from "vitest";
import { useTranscriptScroll } from "../../panes/session/transcript/flow/useTranscriptScroll";
import {
  holdReaderFrames,
  installTranscriptGeometry,
} from "../../panes/session/transcript/transcriptReadingGeometryTestUtils";
import { makeTranscriptPreviewModel } from "../../transcriptDisplay/previewFixture";
import { VirtualList, type VirtualListHandle } from "./index";
import { holdVirtualListMeasurementMicrotasks } from "./measurementTestUtils";

function installListGeometry(rowHeights: number[]) {
  const geometry = { width: 800, viewportHeight: 500, rowHeights };
  const external = installTranscriptGeometry(
    () => geometry,
    (element) =>
      element.closest<HTMLElement>("[data-measurement-fixture]")?.firstElementChild as HTMLElement | undefined,
  );
  return { geometry, external };
}

test("following a growing row settles before the browser echoes the adjustment", async () => {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
  const { geometry, external } = installListGeometry([500]);
  const frames = holdReaderFrames();
  const ref = createRef<VirtualListHandle>();
  const placements: number[] = [];
  try {
    render(
      <div data-measurement-fixture>
        <VirtualList
          ref={ref}
          dynamic
          anchorToEnd
          count={1}
          estimateSize={() => 500}
          renderRow={() => <div />}
          onLayout={({ virtualizer }) => placements.push(virtualizer.scrollOffset ?? -1)}
        />
      </div>,
    );
    await act(async () => external.notify());
    const port = ref.current?.getScrollElement();
    if (!port) throw new Error("missing list port");
    let scrolls = 0;
    port.addEventListener("scroll", () => scrolls++);
    geometry.rowHeights[0] = 640;
    await act(async () => external.notify());
    expect(port.scrollTop).toBe(140);
    expect(placements.at(-1)).toBe(140);
    placements.length = 0;
    await act(async () => frames.release());
    await act(async () => vi.runOnlyPendingTimers());
    expect(scrolls).toBe(1);
    expect(placements).toEqual([]);
    port.scrollTop -= 1;
    await act(async () => frames.release());
    expect(placements.at(-1)).toBe(139);
  } finally {
    cleanup();
    frames.restore();
    external.restore();
    vi.useRealTimers();
  }
});

function holdMeasurements() {
  const { pending, restore } = holdVirtualListMeasurementMicrotasks();
  return {
    drain() {
      let deliveries = 0;
      while (pending.length) {
        if (++deliveries > 100) throw new Error("measurement lifetime tripwire");
        pending.shift()?.();
      }
    },
    restore,
  };
}

test.each(["disable", "remove row", "unmount", "strict replay"] as const)(
  "queued measurements respect %s and a fresh mount still measures",
  async (action) => {
    const { external } = installListGeometry([120]);
    const microtasks = holdMeasurements();
    const ref = createRef<VirtualListHandle>();
    let instance: Virtualizer<HTMLDivElement, HTMLDivElement> | undefined;
    const list = (dynamic = true, count = 1) => (
      <div data-measurement-fixture>
        <VirtualList
          ref={ref}
          dynamic={dynamic}
          count={count}
          estimateSize={() => 96}
          getItemKey={() => "row"}
          onChange={(current) => {
            instance = current;
          }}
          renderRow={() => <div data-lifetime-row />}
        />
      </div>
    );
    try {
      const view = render(action === "strict replay" ? <StrictMode>{list()}</StrictMode> : list());
      const oldRow = view.container.querySelector("[data-lifetime-row]")?.parentElement;
      expect(oldRow?.hasAttribute("data-measured")).toBe(false);
      if (action === "disable") view.rerender(list(false));
      else if (action === "remove row") view.rerender(list(true, 0));
      else if (action === "unmount") view.unmount();
      await act(async () => microtasks.drain());
      if (action === "strict replay") {
        expect(oldRow?.hasAttribute("data-measured")).toBe(true);
        expect(instance?.itemSizeCache.get("row")).toBe(120);
      } else {
        expect(oldRow?.hasAttribute("data-measured")).toBe(false);
        expect(instance?.elementsCache.size).toBe(0);
      }
      cleanup();
      const fresh = render(list());
      await act(async () => microtasks.drain());
      expect(fresh.container.querySelector("[data-lifetime-row]")?.parentElement?.hasAttribute("data-measured")).toBe(
        true,
      );
      expect(instance?.itemSizeCache.get("row")).toBe(120);
    } finally {
      cleanup();
      external.restore();
      microtasks.restore();
    }
  },
);

test("a successful short-row prepend settles without recursive attachment updates", async () => {
  vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
  // Returning to synchronous ref measurement must trip React's nested-update
  // guard here: every collapsing overscan window attaches another window.
  let rows = [50, 70, 80].map((height, index) => ({ key: `present-${index}`, height }));
  const { geometry, external } = installListGeometry(rows.map((row) => row.height));
  const frames = holdReaderFrames();
  const ref = createRef<VirtualListHandle>();
  let instance: Virtualizer<HTMLDivElement, HTMLDivElement> | undefined;
  let changes = 0;
  const rowAt = (index: number) => {
    const row = rows[index];
    if (!row) throw new Error(`missing fixture row ${index}`);
    return row;
  };
  function List() {
    const model = {
      ...makeTranscriptPreviewModel(),
      ref: "prepend-loop",
      turns: rows.map((row) => ({
        id: row.key,
        status: "completed",
        items: [{ id: `${row.key}-item`, turnId: row.key, type: "userMessage", text: row.key, status: "completed" }],
      })),
    };
    const flow = useTranscriptScroll({ ref: model.ref, model, listRef: ref, loadOlder: async () => {} });
    return (
      <div data-measurement-fixture>
        <VirtualList
          ref={ref}
          dynamic
          anchorToEnd
          count={rows.length}
          estimateSize={() => 96}
          getItemKey={(index) => rowAt(index).key}
          onChange={(value) => {
            instance = value;
            if (++changes > 10_000) throw new Error("measurement notification tripwire");
            flow.restoreViewAnchorAfterMeasurement();
          }}
          renderRow={(index) => <div data-row-key={rowAt(index).key} />}
        />
      </div>
    );
  }
  const settle = async () => {
    let deliveries = 0;
    do {
      if (++deliveries > 1000) throw new Error("measurement settlement tripwire");
      await act(async () => {
        external.notify();
        // The virtualizer clears its "scrolling" flag on a debounced timer
        // (`isScrollingResetDelay`, 150ms, via window.setTimeout - which this
        // test fakes). While the flag is set, a row's ref attachment only
        // starts observing that row and defers its measurement to a later
        // frame, so a round that never advances the timer adds rows to observe
        // without measuring them and the loop grows the window frame by frame.
        // Running the pending reset inside the round lets each round measure
        // what it attached, so settling ends in a couple of rounds instead of
        // spinning until the test's wall-clock budget runs out.
        await vi.runOnlyPendingTimersAsync();
      });
    } while (frames.pending.size > 0 || !ref.current?.isMeasurementReady?.());
  };
  try {
    const view = render(<List />);
    const port = ref.current?.getScrollElement();
    if (!port) throw new Error("missing list port");
    Object.defineProperty(port, "scrollHeight", {
      configurable: true,
      get: () => Math.max(500, Number.parseFloat((port.firstElementChild as HTMLElement).style.height)),
    });
    await settle();
    expect(port.scrollTop).toBe(Math.max(0, port.scrollHeight - 500));
    await act(async () => vi.runOnlyPendingTimers());
    expect(instance?.isScrolling).toBe(false);
    const retained = port.querySelector<HTMLElement>('[data-row-key="present-0"]')?.parentElement;
    if (!retained) throw new Error("missing retained row");
    const beforeTop = retained.getBoundingClientRect().top;
    expect(beforeTop).toBe(0);
    const beforeChanges = changes;
    // The count is the stress this test reproduces, not a layout number: only
    // the first three rows have height, so any count leaves the same 380px of
    // content and the same 180px prefix. It has to be large enough that the
    // collapsing overscan window attaches rows across more frames than React's
    // 50-update nested-update ceiling, because that is exactly what #4918 was
    // about: with synchronous ref measurement this fails at 525 or more rows
    // ("Maximum update depth exceeded") and passes at 510 or fewer, checked by
    // running the old measurement against each count. 600 keeps real headroom
    // over that floor: the floor depends on the window's overscan constant, so
    // a change that makes each frame attach more rows raises it, and a count
    // sitting just above 525 would then stop reproducing #4918 while still
    // passing. Do not lower this to make a loaded host's run faster.
    const older = Array.from({ length: 600 }, (_, index) => ({
      key: `older-${index}`,
      height: [30, 60, 90][index] ?? 0,
    }));
    rows = [...older, ...rows];
    geometry.rowHeights = rows.map((row) => row.height);
    view.rerender(<List />);
    await settle();
    expect(ref.current?.getScrollElement()).toBe(port);
    expect(port.querySelector('[data-row-key="present-0"]')?.parentElement).toBe(retained);
    // All measured content is only 380px tall. The browser cannot scroll;
    // the existing row follows the real 180px prefix instead of overlapping it.
    expect(port.scrollTop).toBe(0);
    expect(retained.getBoundingClientRect().top).toBe(180);
    expect(retained.style.transform).toBe("translateY(180px)");
    expect(port.querySelector('[data-row-key="older-1"]')?.parentElement?.style.transform).toBe("translateY(30px)");
    expect(instance?.itemSizeCache.get("present-0")).toBe(50);
    expect(instance?.itemSizeCache.get("present-1")).toBe(70);
    expect(changes - beforeChanges).toBeLessThan(4000);
    const settledChanges = changes;
    await act(async () => external.notify());
    expect(changes).toBe(settledChanges);
  } finally {
    cleanup();
    external.restore();
    frames.restore();
    vi.useRealTimers();
  }
});
