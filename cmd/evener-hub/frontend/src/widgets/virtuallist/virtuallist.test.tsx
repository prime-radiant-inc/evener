import { _resetIOSDetectionForTests, observeElementRect, type Virtualizer } from "@tanstack/react-virtual";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { type ComponentProps, createRef, type ReactNode, useState } from "react";
import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import {
  holdReaderFrames,
  installTranscriptGeometry,
} from "../../panes/session/transcript/transcriptReadingGeometryTestUtils";
import { requireClass } from "../internal/requireClass";
import { type CommittedVirtualListLayout, VirtualList, type VirtualListHandle } from "./index";
import rawStyles from "./virtuallist.module.css";

// jsdom performs no real layout: every element's offsetHeight/offsetWidth
// is 0 and it has no ResizeObserver at all (@tanstack/react-virtual reads
// offsetHeight - see its getRect() - and falls back to a one-time initial
// read with no further updates when ResizeObserver is absent, per its own
// observeElementRect()). Without a mocked measurement the virtualizer
// would see a 0px-tall viewport and never render a single row, which
// wouldn't exercise anything - so every test here overrides offsetHeight
// on HTMLElement.prototype for a fixed CONTAINER_HEIGHT before rendering.
// This proves the virtualizer WIRING (row windowing, positions, total
// size, scrollToIndex's computed offset) against that fixed, fake
// viewport - it does NOT and CANNOT prove real browser scrolling/layout
// behavior, which jsdom has no way to exercise. Don't read the numeric
// assertions below as "scrolling works"; read them as "given this
// viewport height, the virtualizer computes the range/offsets react-virtual
// promises to compute". The scrollToIndex test mocks two more properties
// (scrollHeight/clientHeight) for the same reason, on the one element that
// needs them - see the comment at that test.
const CONTAINER_HEIGHT = 500;
let offsetHeightDescriptor: PropertyDescriptor | undefined;

beforeEach(() => {
  offsetHeightDescriptor = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "offsetHeight");
  Object.defineProperty(HTMLElement.prototype, "offsetHeight", {
    configurable: true,
    value: CONTAINER_HEIGHT,
  });
});

afterEach(() => {
  cleanup();
  if (offsetHeightDescriptor) {
    Object.defineProperty(HTMLElement.prototype, "offsetHeight", offsetHeightDescriptor);
  }
});

const styles = {
  root: requireClass(rawStyles.root, "virtuallist.module.css", "root"),
};

const ROW_HEIGHT = 50;

function rootOf(container: HTMLElement): HTMLElement {
  return container.querySelector(`.${styles.root}`) as HTMLElement;
}

test("renders a windowed subset of rows, not all of a large count", () => {
  render(<VirtualList count={10_000} estimateSize={() => ROW_HEIGHT} renderRow={(i) => <div key={i}>row {i}</div>} />);
  const rendered = screen.getAllByText(/^row \d+$/);
  // 500px viewport / 50px rows = 10 fully visible + overscan on top; well
  // under the full 10,000, which is the property being proven here.
  expect(rendered.length).toBeGreaterThan(0);
  expect(rendered.length).toBeLessThan(100);
});

test("the initial window starts at index 0 and is contiguous", () => {
  render(<VirtualList count={10_000} estimateSize={() => ROW_HEIGHT} renderRow={(i) => <div key={i}>row {i}</div>} />);
  const rendered = screen.getAllByText(/^row \d+$/).map((el) => Number(el.textContent!.replace("row ", "")));
  expect(rendered[0]).toBe(0);
  for (let i = 1; i < rendered.length; i++) {
    expect(rendered[i]).toBe(rendered[i - 1]! + 1);
  }
});

test("renderRow is called with the row's own index, not a window-relative one", () => {
  render(<VirtualList count={20} estimateSize={() => ROW_HEIGHT} renderRow={(i) => <div key={i}>row {i}</div>} />);
  expect(screen.getByText("row 0")).toBeTruthy();
});

test("the sizer's total height reflects count * row height for a uniform estimateSize", () => {
  const count = 200;
  const { container } = render(
    <VirtualList count={count} estimateSize={() => ROW_HEIGHT} renderRow={(i) => <div key={i}>row {i}</div>} />,
  );
  const sizer = rootOf(container).firstElementChild as HTMLElement;
  expect(sizer.style.height).toBe(`${count * ROW_HEIGHT}px`);
});

test("the sizer's total height sums a non-uniform estimateSize correctly", () => {
  const count = 4;
  const sizes = [10, 20, 30, 40];
  const { container } = render(
    <VirtualList count={count} estimateSize={(i) => sizes[i]!} renderRow={(i) => <div key={i}>row {i}</div>} />,
  );
  const sizer = rootOf(container).firstElementChild as HTMLElement;
  expect(sizer.style.height).toBe(`${10 + 20 + 30 + 40}px`);
});

test("each rendered row is positioned at index * row height for a uniform estimateSize", () => {
  const { container } = render(
    <VirtualList count={10_000} estimateSize={() => ROW_HEIGHT} renderRow={(i) => <div key={i}>row {i}</div>} />,
  );
  const rowEls = Array.from(rootOf(container).querySelectorAll("[data-index]"));
  for (const el of rowEls) {
    const index = Number((el as HTMLElement).dataset.index);
    expect((el as HTMLElement).style.transform).toBe(`translateY(${index * ROW_HEIGHT}px)`);
  }
});

test("uses a sane nonzero overscan (renders more than exactly the visible count)", () => {
  render(<VirtualList count={10_000} estimateSize={() => ROW_HEIGHT} renderRow={(i) => <div key={i}>row {i}</div>} />);
  const rendered = screen.getAllByText(/^row \d+$/);
  const exactlyVisible = CONTAINER_HEIGHT / ROW_HEIGHT; // 10
  expect(rendered.length).toBeGreaterThan(exactlyVisible);
});

test("count=0 renders no rows and does not crash", () => {
  const { container } = render(
    <VirtualList count={0} estimateSize={() => ROW_HEIGHT} renderRow={(i) => <div key={i}>row {i}</div>} />,
  );
  expect(rootOf(container).querySelectorAll("[data-index]")).toHaveLength(0);
});

test("ref.current.scrollToIndex computes the align=start offset for the target index and issues it to the scroll container", () => {
  const count = 10_000;
  const ref = createRef<VirtualListHandle>();
  const { container } = render(
    <VirtualList
      ref={ref}
      count={count}
      estimateSize={() => ROW_HEIGHT}
      renderRow={(i) => <div key={i}>row {i}</div>}
    />,
  );
  const root = rootOf(container);
  // jsdom has no Element.scrollTo of its own to spy on; installing one is
  // the wiring seam this test is actually about - see the file-level
  // comment on why this can't be (and doesn't try to be) a real scroll
  // assertion.
  const scrollTo = vi.fn();
  root.scrollTo = scrollTo;
  // scrollToIndex clamps its target against the scroll element's real
  // scrollHeight/clientHeight (not against anything the virtualizer
  // computes itself), so - like offsetHeight above - these need mocking
  // too, or every target clamps down to jsdom's default 0/0 = maxOffset 0.
  Object.defineProperty(root, "scrollHeight", { configurable: true, value: count * ROW_HEIGHT });
  Object.defineProperty(root, "clientHeight", { configurable: true, value: CONTAINER_HEIGHT });

  expect(ref.current).not.toBeNull();
  ref.current!.scrollToIndex(500, { align: "start" });

  expect(scrollTo).toHaveBeenCalledExactlyOnceWith({ top: 500 * ROW_HEIGHT, behavior: "auto" });
});

// dynamic mode (transcript turns have wildly variable height - one tool call
// vs. a long streamed response - so estimateSize alone is not good enough
// for that consumer). Opt-in and off by default so every existing
// fixed-height consumer above is completely unaffected: measureElement's
// default measurement reads element.offsetHeight, so a per-element getter
// (rather than the flat stub the tests above use) is what lets these two
// tests tell "the estimate" and "the real measured height" apart.
describe("dynamic sizing", () => {
  const MEASURED_HEIGHT = 120;

  function stubPerElementOffsetHeight(styles: { root: string }) {
    Object.defineProperty(HTMLElement.prototype, "offsetHeight", {
      configurable: true,
      get(this: HTMLElement) {
        return this.classList.contains(styles.root) ? CONTAINER_HEIGHT : MEASURED_HEIGHT;
      },
    });
  }

  test("dynamic omitted (default false) never measures - the estimate stays authoritative even when the real height differs", () => {
    stubPerElementOffsetHeight(styles);
    const count = 10; // all 10 fit the 500px viewport at the 50px estimate, so all 10 mount
    const { container } = render(
      <VirtualList count={count} estimateSize={() => ROW_HEIGHT} renderRow={(i) => <div key={i}>row {i}</div>} />,
    );
    const sizer = rootOf(container).firstElementChild as HTMLElement;
    expect(sizer.style.height).toBe(`${count * ROW_HEIGHT}px`);
  });

  test("dynamic=true measures each rendered row's real height and corrects the total", async () => {
    stubPerElementOffsetHeight(styles);
    const count = 10;
    const { container } = await act(async () =>
      render(
        <VirtualList
          dynamic
          count={count}
          estimateSize={() => ROW_HEIGHT}
          renderRow={(i) => <div key={i}>row {i}</div>}
        />,
      ),
    );
    const sizer = rootOf(container).firstElementChild as HTMLElement;
    expect(sizer.style.height).toBe(`${count * MEASURED_HEIGHT}px`);
  });

  test("dynamic=true still positions rows correctly (each translateY reflects the corrected running total, not index * estimate)", async () => {
    stubPerElementOffsetHeight(styles);
    const { container } = await act(async () =>
      render(
        <VirtualList dynamic count={5} estimateSize={() => ROW_HEIGHT} renderRow={(i) => <div key={i}>row {i}</div>} />,
      ),
    );
    const rowEls = Array.from(rootOf(container).querySelectorAll("[data-index]"));
    for (const el of rowEls) {
      const index = Number((el as HTMLElement).dataset.index);
      expect((el as HTMLElement).style.transform).toBe(`translateY(${index * MEASURED_HEIGHT}px)`);
    }
  });

  // The live defect this pins (T5b, verified against a real browser):
  // measureElement reads offsetHeight off the SAME element the virtualizer
  // itself writes `height: item.size` onto - so the read always plays back
  // exactly what was just written, ResizeObserver never sees a box-size
  // change, and a row's real content height (e.g. a long streamed turn) is
  // never adopted; the row stays pinned at its estimate forever, overlapping
  // whatever renders after it. jsdom can't lay out real content to prove the
  // height NUMBER is right (see this file's own top comment) - so this
  // proves the STRUCTURAL precondition dynamic remeasurement actually needs:
  // the measured element must carry no inline height of the virtualizer's
  // own, ever, so its rendered box is free to be exactly its content's
  // natural height and a real ResizeObserver can see it change.
  test("dynamic=true: the measured element carries no inline height - its box is sized by content, never by the virtualizer's own size write", async () => {
    stubPerElementOffsetHeight(styles);
    const count = 10;
    const { container } = await act(async () =>
      render(
        <VirtualList
          dynamic
          count={count}
          estimateSize={() => ROW_HEIGHT}
          renderRow={(i) => <div key={i}>row {i}</div>}
        />,
      ),
    );
    const rowEls = Array.from(rootOf(container).querySelectorAll("[data-index]"));
    expect(rowEls.length).toBeGreaterThan(0);
    for (const el of rowEls) {
      expect((el as HTMLElement).style.height).toBe("");
    }
  });

  // data-measured must mean "the virtualizer currently owns and measured this
  // row's PRESENT element", not a historical size it remembers for the key.
  // raw-item-size-paging review: itemSizeCache is delta-gated (resizeItem
  // writes only when the measured size differs), so a row whose real height
  // equals the estimate never enters it. Marking from itemSizeCache would read
  // that measured row as unmeasured. Here every row measures exactly the
  // estimate (ROW_HEIGHT), the delta-0 case, and each must still be marked.
  test("dynamic=true marks each row measured even when its height equals the estimate (resizeItem's delta-0 stores nothing)", async () => {
    Object.defineProperty(HTMLElement.prototype, "offsetHeight", {
      configurable: true,
      get(this: HTMLElement) {
        return this.classList.contains(styles.root) ? CONTAINER_HEIGHT : ROW_HEIGHT;
      },
    });
    const { container } = await act(async () =>
      render(
        <VirtualList
          dynamic
          count={10}
          estimateSize={() => ROW_HEIGHT}
          renderRow={(i) => <div key={i}>row {i}</div>}
        />,
      ),
    );
    const rowEls = Array.from(rootOf(container).querySelectorAll("[data-index]")) as HTMLElement[];
    expect(rowEls.length).toBeGreaterThan(0);
    for (const el of rowEls) {
      expect(el.hasAttribute("data-measured")).toBe(true);
    }
  });
});

// getItemKey (wave 4 T4): the transcript pane prepends older turns above the
// live content (loadOlder paging - stores/threads.ts's prependOlderTurns).
// Without a stable per-row key, react-virtual falls back to keying rows by
// raw index, so a prepend that shifts every existing row's index makes React
// reuse each row's DOM identity for a DIFFERENT logical row - the class of
// bug this test proves directly, using an uncontrolled <input>'s live value
// as the "did React actually reuse THIS row's own DOM node" tell (an
// uncontrolled input's value survives a re-render only if React kept the
// same underlying element - defaultValue is not re-applied on update).
describe("getItemKey", () => {
  // getItemKey (when keyed=true) closes over the component's OWN, always-
  // current `ids` state - exactly like Session.tsx's real usage closes over
  // the current model.turns - rather than a fixed snapshot, so it keeps
  // returning the right id for an index whose meaning just shifted.
  function PrependableList({ keyed }: { keyed?: boolean }) {
    const [ids, setIds] = useState(["a", "b", "c"]);
    return (
      <div>
        <button type="button" onClick={() => setIds((prev) => ["z", ...prev])}>
          prepend
        </button>
        <VirtualList
          count={ids.length}
          estimateSize={() => ROW_HEIGHT}
          getItemKey={keyed ? (i) => ids[i]! : undefined}
          renderRow={(i) => <input data-testid={`input-${ids[i]}`} defaultValue={ids[i]} />}
        />
      </div>
    );
  }

  test("omitted (default): a prepend reassigns an existing row's DOM identity by index, corrupting live (uncontrolled) row state", () => {
    render(<PrependableList />);
    fireEvent.change(screen.getByTestId("input-a"), { target: { value: "hello" } });

    fireEvent.click(screen.getByText("prepend"));

    // react-virtual's default index-based key means the DOM node born at
    // index 0 (typed into as "a") is reused for whatever's NOW at index 0
    // ("z"), while the node born at index 1 ("b", never touched) is reused
    // for "a"'s new slot at index 1 - so "input-a" resolves to the recycled
    // "b" node and shows its stale, untouched content ("b"), not "hello":
    // the edit didn't just vanish, it landed on the wrong row entirely.
    expect((screen.getByTestId("input-a") as HTMLInputElement).value).toBe("b");
  });

  test("provided: a prepend preserves each row's own DOM identity (and therefore its live state) across the index shift", () => {
    render(<PrependableList keyed />);
    fireEvent.change(screen.getByTestId("input-a"), { target: { value: "hello" } });

    fireEvent.click(screen.getByText("prepend"));

    // "a" now renders at index 1, but keyed identically ("a") both before
    // and after - React must reuse its exact DOM node, carrying "hello"
    // forward regardless of the index shift.
    expect((screen.getByTestId("input-a") as HTMLInputElement).value).toBe("hello");
  });
});

// getScrollElement (wave 4 T4): the transcript pane's flow/ hooks need
// read/write access to the real scrollable node (scrollTop/scrollHeight/
// clientHeight, plus a native `scroll` listener) to implement stick-to-
// bottom, near-top paging, and prepend scroll-anchor correction - none of
// which VirtualList itself owns or should own (it's a windowing primitive,
// not a scroll-behavior one). Exposing the already-existing internal
// scrollRef via the handle is the minimal additive surface for that,
// alongside the already-existing scrollToIndex.
test("ref.current.getScrollElement() returns the actual scrolling root node", () => {
  const ref = createRef<VirtualListHandle>();
  const { container } = render(
    <VirtualList ref={ref} count={10} estimateSize={() => ROW_HEIGHT} renderRow={(i) => <div key={i}>row {i}</div>} />,
  );

  expect(ref.current?.getScrollElement()).toBe(rootOf(container));
});

test("ref.current.getScrollElement() returns null before mount (no ref attached)", () => {
  const ref = createRef<VirtualListHandle>();
  expect(ref.current).toBeNull();
});

// getVisibleRange (wave 4 T5a): the session transcript's error-anchor pill
// clears once its failed turn is on screen, so the answer is the rows the
// viewport intersects, not the wider overscan window mounted to premeasure
// them (see useTranscriptScroll.ts).
test("ref.current.getVisibleRange() covers only rows intersecting the viewport", () => {
  const ref = createRef<VirtualListHandle>();
  const { container } = render(
    <VirtualList
      ref={ref}
      count={10_000}
      estimateSize={() => ROW_HEIGHT}
      renderRow={(i) => <div key={i}>row {i}</div>}
    />,
  );

  const rendered = Array.from(rootOf(container).querySelectorAll("[data-index]")).map((el) =>
    Number((el as HTMLElement).dataset.index),
  );
  const range = ref.current?.getVisibleRange();
  const lastVisible = Math.ceil(CONTAINER_HEIGHT / ROW_HEIGHT) - 1;

  expect(range).toEqual({ startIndex: 0, endIndex: lastVisible });
  // The wider rendered window is what premeasures rows below the viewport.
  expect(Math.max(...rendered)).toBeGreaterThan(lastVisible);
});

test("ref.current.getVisibleRange() returns null when count=0 (nothing rendered)", () => {
  const ref = createRef<VirtualListHandle>();
  render(
    <VirtualList ref={ref} count={0} estimateSize={() => ROW_HEIGHT} renderRow={(i) => <div key={i}>row {i}</div>} />,
  );

  expect(ref.current?.getVisibleRange()).toBeNull();
});

test("ref.current.getVisibleRange() returns null before mount (no ref attached)", () => {
  const ref = createRef<VirtualListHandle>();
  expect(ref.current).toBeNull();
});

// anchorToEnd (session transcript, 2026-08): opt-in end-anchored following,
// backed by virtual-core's anchorTo:"end" + followOnAppend (already in the
// locked dependency tree via react-virtual 3.14.7's own virtual-core 3.17.5
// pin). The behaviors those options buy - staying pinned to the TRUE end
// while dynamic measurement settles, following appends only while the reader
// is at the end, anchoring the visible row across a prepend - are real-
// geometry behaviors jsdom cannot exercise (see this file's top comment).
// What CAN be proven here, honestly, is the wiring: the real virtualizer
// instance (captured through the onChange seam) must resolve exactly these
// options with the prop on, and exactly upstream's defaults with it off.
describe("anchorToEnd", () => {
  type ResolvedOptions = {
    options: { anchorTo: string; followOnAppend: unknown; scrollEndThreshold: number };
  };

  function captureResolvedOptions(anchorToEnd?: boolean, followEnd?: boolean): ResolvedOptions {
    let captured: ResolvedOptions | undefined;
    render(
      <VirtualList
        count={10}
        estimateSize={() => ROW_HEIGHT}
        getItemKey={(i) => `row-${i}`}
        anchorToEnd={anchorToEnd}
        followEnd={followEnd}
        onChange={(instance) => {
          captured = instance as unknown as ResolvedOptions;
        }}
        renderRow={(i) => <div key={i}>row {i}</div>}
      />,
    );
    if (!captured) throw new Error("onChange never fired - the virtualizer never resolved its options");
    return captured;
  }

  test("on: the virtualizer anchors to the end, follows appends, and uses the 4px end threshold", () => {
    const resolved = captureResolvedOptions(true);
    expect(resolved.options.anchorTo).toBe("end");
    expect(resolved.options.followOnAppend).toBe(true);
    // Same "truly at the bottom" 4px threshold as the transcript scroll metrics'
    // AT_BOTTOM_THRESHOLD_PX - see END_ANCHOR_THRESHOLD_PX in ./index.tsx.
    // A few pixels (rounding-safe, far smaller than one line of text ~20px) so
    // a reader scrolled back even one line is NOT treated as following the tail.
    expect(resolved.options.scrollEndThreshold).toBe(4);
  });

  test("on without following: rows stay keyed to the end, but no reader position counts as at the end", () => {
    const resolved = captureResolvedOptions(true, false);
    // Prepends are still compensated by key.
    expect(resolved.options.anchorTo).toBe("end");
    expect(resolved.options.followOnAppend).toBe(false);
    // The core's distance from the end is never negative, so a negative
    // threshold is one no position satisfies: a growing row cannot pin the
    // port to the end either.
    expect(resolved.options.scrollEndThreshold).toBeLessThan(0);
  });

  test("off (default): upstream defaults hold - start-anchored, no append following", () => {
    const resolved = captureResolvedOptions();
    expect(resolved.options.anchorTo).toBe("start");
    expect(resolved.options.followOnAppend).toBe(false);
  });

  type ReaderLayout = CommittedVirtualListLayout;

  async function renderMeasuredList(
    anchorToEnd: boolean,
    clampScrollWrites = false,
    reader?: { onLayout(layout: ReaderLayout): void; count?: number; estimate?: number },
    options?: {
      readingPoint?: () =>
        | {
            row: number;
            id: string;
            offset: number;
            offsetInRow: number;
            height: number;
            width: number;
            viewport: number;
          }
        | undefined;
      renderRow?: (index: number) => ReactNode;
    },
  ) {
    const ref = createRef<VirtualListHandle>();
    let virtualizer: Virtualizer<HTMLDivElement, HTMLDivElement> | undefined;
    const current = () => {
      if (!virtualizer) throw new Error("the actual virtualizer did not mount");
      return virtualizer;
    };
    const { container } = render(
      <VirtualList
        ref={ref}
        dynamic
        anchorToEnd={anchorToEnd}
        count={reader?.count ?? 5}
        estimateSize={() => reader?.estimate ?? ROW_HEIGHT}
        getItemKey={(index) => `row-${index}`}
        onChange={(instance) => {
          virtualizer = instance;
        }}
        {...(reader ? { onLayout: reader.onLayout } : {})}
        {...(options?.readingPoint ? { readingPoint: options.readingPoint } : {})}
        renderRow={options?.renderRow ?? ((index) => <div>row {index}</div>)}
      />,
    );
    const root = rootOf(container);
    Object.defineProperty(root, "scrollHeight", { configurable: true, value: 2500 });
    Object.defineProperty(root, "clientHeight", { configurable: true, value: CONTAINER_HEIGHT });
    if (clampScrollWrites) {
      const sizer = root.firstElementChild as HTMLElement;
      Object.defineProperty(root, "scrollHeight", {
        configurable: true,
        get: () => Number.parseFloat(sizer.style.height),
      });
    }
    // Apply the real virtualizer's scroll writes to jsdom's geometry seam.
    // The native cascade guard checks the corresponding physical resize.
    root.scrollTo = (optionsOrX: ScrollToOptions | number = {}, y?: number) => {
      const target = typeof optionsOrX === "number" ? (y ?? root.scrollTop) : (optionsOrX.top ?? root.scrollTop);
      root.scrollTop = clampScrollWrites
        ? Math.max(0, Math.min(target, root.scrollHeight - root.clientHeight))
        : target;
    };
    // Mount measurements run after attachment, before browser observations.
    await act(async () => {});
    return { root, current, ref };
  }

  test.each([
    {
      name: "backward growth above the viewport",
      anchorToEnd: true,
      from: 1200,
      to: 1000,
      size: 600,
      row: 2,
      wantScroll: 1100,
      wantStart: 1100,
    },
    {
      name: "backward shrink above the viewport",
      anchorToEnd: true,
      from: 1200,
      to: 1000,
      size: 400,
      row: 2,
      wantScroll: 900,
      wantStart: 900,
    },
    {
      name: "backward growth within the visible row",
      anchorToEnd: true,
      from: 300,
      to: 250,
      size: 600,
      row: 0,
      wantScroll: 250,
      wantStart: 0,
    },
    {
      name: "forward growth within the visible row",
      anchorToEnd: true,
      from: 200,
      to: 250,
      size: 600,
      row: 0,
      wantScroll: 350,
      wantStart: 0,
    },
    {
      name: "growth while following the bottom",
      anchorToEnd: true,
      from: 1900,
      to: 2000,
      size: 600,
      row: 4,
      wantScroll: 2100,
      wantStart: 2100,
    },
    {
      name: "start-anchored backward growth keeps upstream behavior",
      anchorToEnd: false,
      from: 1200,
      to: 1000,
      size: 600,
      row: 2,
      wantScroll: 1000,
      wantStart: 1100,
    },
  ])("$name", async ({ anchorToEnd, from, to, size, row, wantScroll, wantStart }) => {
    const { root, current } = await renderMeasuredList(anchorToEnd);
    root.scrollTop = from;
    fireEvent.scroll(root);
    root.scrollTop = to;
    fireEvent.scroll(root);
    expect(current().scrollDirection).toBe(from > to ? "backward" : "forward");
    expect(root.querySelector(`[data-index="${row}"]`)?.getAttribute("style")).toContain(`translateY(${row * 500}px)`);

    act(() => current().resizeItem(0, size));

    expect(root.scrollTop).toBe(wantScroll);
    expect(root.querySelector(`[data-index="${row}"]`)?.getAttribute("style")).toContain(`translateY(${wantStart}px)`);
  });

  // A reader keeps the completion while anchorToEnd is off, as TranscriptBody
  // does while a retained placement is pending.
  test.each([
    { name: "end-anchored list", anchorToEnd: true, reader: undefined },
    { name: "reader with anchorToEnd off", anchorToEnd: false, reader: { onLayout: () => {} } },
  ])(
    "$name: batched growth above the viewport keeps its logical row when DOM scroll writes clamp",
    async ({ anchorToEnd, reader }) => {
      // Native writes can clamp before React commits the new sizer height.
      // Only this layout boundary is modeled; the virtualizer stays real.
      const { root, current } = await renderMeasuredList(anchorToEnd, true, reader);
      root.scrollTop = 1700;
      fireEvent.scroll(root);
      root.scrollTop = 1500;
      fireEvent.scroll(root);
      expect(current().range?.startIndex).toBe(3);

      act(() => {
        for (const index of [0, 1, 2]) current().resizeItem(index, 1500);
      });

      expect(current().range?.startIndex).toBe(3);
      expect(current().scrollOffset).toBe(4500);
      expect(root.querySelector('[data-index="3"]')?.getAttribute("style")).toContain("translateY(4500px)");
      expect(root.scrollTop).toBe(4500);
      fireEvent.scroll(root);
      expect(current().range?.startIndex).toBe(3);
      expect(current().scrollOffset).toBe(4500);
    },
  );

  test("a newer native gesture supersedes a clamped measurement before its sizer commit", async () => {
    const { root, current } = await renderMeasuredList(true, true);
    root.scrollTop = 1700;
    fireEvent.scroll(root);
    root.scrollTop = 1500;
    fireEvent.scroll(root);

    act(() => {
      current().resizeItem(0, 1500);
      root.scrollTop = 1000;
      fireEvent.scroll(root);
    });

    expect(root.scrollTop).toBe(1000);
    expect(current().scrollOffset).toBe(1000);
    expect(current().range?.startIndex).toBe(0);
  });

  test("a clamped adjustment records its reading baseline only after the flush", async () => {
    const readings: number[] = [];
    const holder: { root?: HTMLElement } = {};
    const geometry = { width: 500, viewportHeight: CONTAINER_HEIGHT, rowHeights: [500, 500, 500, 500, 500] };
    const external = installTranscriptGeometry(
      () => geometry,
      (element) => element.closest<HTMLElement>(`.${styles.root}`) ?? undefined,
    );
    try {
      const { root } = await renderMeasuredList(
        false,
        true,
        { onLayout: () => {} },
        {
          readingPoint: () => {
            readings.push(holder.root?.scrollTop ?? -1);
            return undefined;
          },
        },
      );
      holder.root = root;
      await act(async () => external.notify());
      root.scrollTop = 1700;
      fireEvent.scroll(root);
      root.scrollTop = 1500;
      fireEvent.scroll(root);
      readings.length = 0;

      act(() => {
        geometry.rowHeights[0] = 1500;
        geometry.rowHeights[1] = 1500;
        geometry.rowHeights[2] = 1500;
        external.notify((target) => ["0", "1", "2"].includes(target.dataset.index ?? ""));
      });

      // The browser-clamped position the port held while the sizer was still
      // short never becomes the baseline; the commit flush records the
      // intended offset last.
      expect(readings).not.toContain(2000);
      expect(readings.at(-1)).toBe(4500);
    } finally {
      cleanup();
      external.restore();
    }
  });

  test("a newer explicit offset supersedes a clamped measurement before its sizer commit", async () => {
    const { root, current } = await renderMeasuredList(true, true);
    root.scrollTop = 1700;
    fireEvent.scroll(root);
    root.scrollTop = 1500;
    fireEvent.scroll(root);

    act(() => {
      current().resizeItem(0, 1500);
      current().scrollToOffset(1000);
      fireEvent.scroll(root);
    });

    expect(root.scrollTop).toBe(1000);
    expect(current().scrollOffset).toBe(1000);
    expect(current().range?.startIndex).toBe(0);
  });

  function installMeasuredGeometry(rowHeights: number[], scrollbarWidth = 0) {
    const geometry = { width: 500, scrollbarWidth, viewportHeight: CONTAINER_HEIGHT, rowHeights };
    const external = installTranscriptGeometry(
      () => geometry,
      (element) => element.closest<HTMLElement>(`.${styles.root}`) ?? undefined,
    );
    return { geometry, ...external };
  }

  function placeEntry(element: HTMLElement, top: number, height: number) {
    const bounds = {
      top,
      bottom: top + height,
      height,
      width: 300,
      left: 0,
      right: 300,
      x: 0,
      y: top,
      toJSON: () => ({}),
    } as DOMRect;
    Object.defineProperty(element, "getBoundingClientRect", { configurable: true, value: () => bounds });
    return element;
  }

  async function renderReaderEntry() {
    const external = installMeasuredGeometry([6000, 1000, 6000, 6000, 6000]);
    const frames = holdReaderFrames();
    const entry = { top: -100, height: 400, width: 0, viewport: 0 };
    const { root, current } = await renderMeasuredList(true, true, undefined, {
      readingPoint: () => ({
        row: 1,
        id: "entry-1",
        offset: entry.top,
        offsetInRow: entry.top,
        height: entry.height,
        width: entry.width,
        viewport: entry.viewport,
      }),
      renderRow: (index) => (
        <div>
          <span data-view-anchor-id={`entry-${index}`}>row {index}</span>
        </div>
      ),
    });
    await act(async () => external.notify());
    await act(async () => current().scrollToIndex(1, { align: "start" }));
    entry.width = root.clientWidth;
    entry.viewport = root.clientHeight;
    const anchor = root.querySelector<HTMLElement>('[data-view-anchor-id="entry-1"]');
    if (!anchor) throw new Error("the reading entry did not render");
    placeEntry(anchor, entry.top, entry.height);
    await act(async () => {
      root.scrollTop = 6100;
      frames.release();
    });
    await act(async () => external.notify());
    return {
      external,
      frames,
      entry,
      anchor,
      root,
      restore: () => {
        cleanup();
        external.restore();
        frames.restore();
      },
    };
  }

  test("growth after the reading entry inside its row holds the reader", async () => {
    const scene = await renderReaderEntry();
    try {
      expect(scene.root.scrollTop).toBe(6100);
      scene.external.geometry.rowHeights[1] = 1400;
      await act(async () => scene.external.notify());
      expect(scene.root.scrollTop).toBe(6100);
    } finally {
      scene.restore();
    }
  });

  test("reader layout observes committed sizer and rejects later unmeasured DOM", async () => {
    const external = installMeasuredGeometry([500, 500, 500, 500, 500]);
    const observed: { layout: ReaderLayout; sizer: number; secondRow: string | undefined }[] = [];
    try {
      const { root } = await renderMeasuredList(true, true, {
        onLayout: (layout) => {
          const port = layout.virtualizer.scrollElement;
          observed.push({
            layout,
            sizer: Number.parseFloat(
              port?.firstElementChild?.getAttribute("style")?.match(/height:\s*([\d.]+)px/)?.[1] ?? "0",
            ),
            secondRow: port?.querySelector<HTMLElement>('[data-index="1"]')?.style.transform,
          });
        },
      });
      await act(async () => external.notify());
      expect(observed.at(-1)?.sizer).toBe(2500);
      expect(observed.at(-1)?.secondRow).toBe("translateY(500px)");
      const committed = observed.at(-1)?.layout;
      expect(committed?.isCurrent()).toBe(true);
      external.geometry.rowHeights[0] = 700;
      expect(root.querySelector('[data-index="0"]')?.getBoundingClientRect().height).toBe(700);
      expect(committed?.isCurrent()).toBe(false);
      await act(async () => external.notify());
      expect(observed.at(-1)?.sizer).toBe(2700);
      expect(observed.at(-1)?.secondRow).toBe("translateY(700px)");
      expect(observed.at(-1)?.layout.isCurrent()).toBe(true);
    } finally {
      cleanup();
      external.restore();
    }
  });

  test("reader layout accepts measured filtered rows and rejects their unobserved expansion", async () => {
    const external = installMeasuredGeometry([500, 0, 500, 0, 500]);
    const frames = holdReaderFrames();
    let committed: ReaderLayout | undefined;
    try {
      const { root } = await renderMeasuredList(true, true, {
        onLayout: (layout) => {
          committed = layout;
        },
      });
      await act(async () => external.notify());
      expect(root.querySelector('[data-index="1"]')?.getBoundingClientRect().height).toBe(0);
      expect(committed?.isCurrent()).toBe(true);
      await act(async () => committed?.scrollToOffset(100));
      expect(root.scrollTop).toBe(100);
      await act(async () => frames.release());
      external.geometry.rowHeights[1] = 30;
      expect(committed?.isCurrent()).toBe(false);
      await act(async () => external.notify());
      expect(committed?.isCurrent()).toBe(true);
      expect(root.querySelector('[data-index="2"]')?.getBoundingClientRect().top).toBe(430);
      expect(root.querySelector('[data-index="2"]')?.textContent).toBe("row 2");
    } finally {
      cleanup();
      external.restore();
      frames.restore();
    }
  });

  test("reader layout keeps fractional-height rows from overlapping", async () => {
    const external = installMeasuredGeometry([500.171875, 29.3125, 500.171875, 500.171875, 500.171875]);
    let committed: ReaderLayout | undefined;
    try {
      const { root } = await renderMeasuredList(true, true, {
        onLayout: (layout) => {
          committed = layout;
        },
      });
      await act(async () => external.notify());
      expect(committed?.isCurrent()).toBe(true);
      const first = root.querySelector('[data-index="0"]');
      const second = root.querySelector('[data-index="1"]');
      if (!first || !second) throw new Error("Real fractional rows are missing");
      expect(first.getBoundingClientRect().bottom).toBeLessThanOrEqual(second.getBoundingClientRect().top);
      expect(first.textContent).toBe("row 0");
      expect(second.textContent).toBe("row 1");
    } finally {
      cleanup();
      external.restore();
    }
  });

  test("reader layout accepts a native scrollbar and rejects an unobserved border-width change", async () => {
    const external = installMeasuredGeometry([500, 500, 500, 500, 500], 15);
    let committed: ReaderLayout | undefined;
    try {
      const { root } = await renderMeasuredList(true, true, {
        onLayout: (layout) => {
          committed = layout;
        },
      });
      await act(async () => external.notify());
      expect(root.clientWidth).toBe(485);
      expect(root.offsetWidth).toBe(500);
      expect(committed?.isCurrent()).toBe(true);
      await act(async () => committed?.scrollToOffset(100));
      expect(root.scrollTop).toBe(100);
      external.geometry.width = 600;
      expect(committed?.isCurrent()).toBe(false);
      await act(async () => external.notify());
      expect(root.clientWidth).toBe(585);
      expect(committed?.isCurrent()).toBe(true);
      expect(root.scrollTop).toBe(100);
      expect(root.querySelector('[data-index="0"]')?.textContent).toBe("row 0");
    } finally {
      cleanup();
      external.restore();
    }
  });

  test("reader layout wakes on first equal-estimate observer measurement skipped during user scrolling", async () => {
    const external = installMeasuredGeometry(Array.from({ length: 200 }, () => 96));
    const frames = holdReaderFrames();
    let release = false;
    try {
      const { root, current } = await renderMeasuredList(true, true, {
        count: 200,
        estimate: 96,
        onLayout: (layout) => {
          if (release && layout.isCurrent() && layout.virtualizer.scrollElement?.scrollTop !== 5011)
            layout.scrollToOffset(5011);
        },
      });
      await act(async () => external.notify());
      await act(async () => {
        root.scrollTop = 4992;
        fireEvent.scroll(root);
      });
      expect(root.querySelector('[data-index="46"]')?.textContent).toBe("row 46");
      expect(current().itemSizeCache.has("row-46")).toBe(false);
      expect(root.scrollTop).toBe(4992);
      release = true;
      await act(async () => external.notify());
      expect(root.scrollTop).toBe(5011);
      await act(async () => frames.release());
      expect(current().scrollOffset).toBe(5011);
      expect(current().itemSizeCache.has("row-46")).toBe(false);
    } finally {
      cleanup();
      external.restore();
      frames.restore();
    }
  });

  test.each([
    { placement: "settled", cancel: true, displacement: 1 },
    { placement: "pending", cancel: true, displacement: 1 },
    { placement: "repeated", cancel: true, displacement: 1 },
    { placement: "settled", cancel: false, displacement: 1 },
    { placement: "settled", cancel: true, displacement: 2 },
  ])(
    "reader movement survives a $placement index placement (cancel=$cancel, displacement=$displacement)",
    async ({ placement, cancel, displacement }) => {
      const external = installMeasuredGeometry([500, 500, 500, 500, 500]);
      const frames = holdReaderFrames();
      let layout: ReaderLayout | undefined;
      try {
        const { root, current } = await renderMeasuredList(true, true, {
          estimate: 500,
          onLayout: (value) => {
            layout = value;
          },
        });
        await act(async () => external.notify());
        expect(root.scrollTop).toBe(0);
        await act(async () => current().scrollToIndex(4, { align: "end" }));
        if (placement !== "pending") await act(async () => frames.release());
        if (placement === "repeated") {
          await act(async () => current().scrollToIndex(4, { align: "end" }));
          await act(async () => frames.release());
        }
        expect(root.scrollTop).toBe(2000);
        expect(frames.pending.size > 0).toBe(placement === "pending");
        await act(async () => {
          if (cancel) layout?.cancelPendingScroll();
          root.scrollTop = 2000 - displacement;
          frames.release();
        });
        expect(root.scrollTop).toBe(2000 - displacement);
        expect(current().scrollOffset).toBe(2000 - displacement);
      } finally {
        cleanup();
        external.restore();
        frames.restore();
      }
    },
  );

  test("reader cancellation replaces an outstanding actual index reconciliation", async () => {
    const external = installMeasuredGeometry([500, 500, 500, 500, 500]);
    const frames = holdReaderFrames();
    let layout: ReaderLayout | undefined;
    try {
      const { root, current } = await renderMeasuredList(true, true, {
        onLayout: (value) => {
          layout = value;
        },
      });
      await act(async () => external.notify());
      await act(async () => current().scrollToIndex(4, { align: "start" }));
      expect(root.scrollTop).toBe(2000);
      expect(frames.pending.size).toBeGreaterThan(0);
      await act(async () => {
        root.scrollTop = 1000;
        layout?.cancelPendingScroll();
      });
      external.geometry.rowHeights[3] = 1000;
      await act(async () => external.notify((target) => target.dataset.index === "3"));
      await act(async () => frames.release());
      expect(root.scrollTop).toBe(1000);
      expect(current().scrollOffset).toBe(1000);
      expect(root.querySelector('[data-index="2"]')?.getBoundingClientRect().top).toBe(0);
      expect(root.querySelector('[data-index="2"]')?.textContent).toBe("row 2");
    } finally {
      cleanup();
      external.restore();
      frames.restore();
    }
  });

  test("reader cancellation drops queued clamped replay without DOM movement or a native scroll event", async () => {
    const external = installMeasuredGeometry([300, 300, 300, 300, 300]);
    const frames = holdReaderFrames();
    let layout: ReaderLayout | undefined;
    try {
      const { root, current } = await renderMeasuredList(true, true, {
        onLayout: (value) => {
          layout = value;
        },
      });
      await act(async () => external.notify());
      await act(async () => {
        root.scrollTop = 1000;
        fireEvent.scroll(root);
      });
      // The movement's own scroll event arrives in the next frame.
      await act(async () => frames.release());
      let scrollEvents = 0;
      root.addEventListener("scroll", () => {
        scrollEvents++;
      });
      await act(async () => {
        external.geometry.rowHeights[0] = 1300;
        external.notify((target) => target.dataset.index === "0");
        expect(root.scrollTop).toBe(1000);
        layout?.cancelPendingScroll();
      });
      await act(async () => frames.release());
      expect(root.scrollTop).toBe(1000);
      expect(current().scrollOffset).toBe(1000);
      expect(scrollEvents).toBe(0);
      expect(root.querySelector('[data-index="0"]')?.getBoundingClientRect().top).toBe(-1000);
      expect(root.querySelector('[data-index="0"]')?.textContent).toBe("row 0");
    } finally {
      cleanup();
      external.restore();
      frames.restore();
    }
  });

  // A transcript with a retained placement pending renders without
  // anchorToEnd; the reader's movement record must protect it all the same.
  test.each([{ anchorToEnd: true }, { anchorToEnd: false }])(
    "reader signed movement protects a backward partial shrink after cancellation and observer idle, anchorToEnd $anchorToEnd",
    async ({ anchorToEnd }) => {
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
      const external = installMeasuredGeometry([1600, 500, 500, 500, 500]);
      const frames = holdReaderFrames();
      let layout: ReaderLayout | undefined;
      try {
        const { root, current } = await renderMeasuredList(anchorToEnd, true, {
          onLayout: (value) => {
            layout = value;
          },
        });
        await act(async () => external.notify());
        await act(async () => current().scrollToIndex(1, { align: "start" }));
        expect(root.scrollTop).toBe(1600);
        expect(frames.pending.size).toBeGreaterThan(0);
        external.geometry.rowHeights[0] = 700;
        const beforeOffset = root.scrollTop;
        await act(async () => {
          root.scrollTop = 100;
          layout?.cancelPendingScroll();
          layout?.syncReaderMovement(beforeOffset);
        });
        await act(async () => frames.release());
        await act(async () => vi.advanceTimersByTime(current().options.isScrollingResetDelay));
        expect(current().scrollDirection).toBeNull();
        await act(async () => external.notify((target) => target.dataset.index === "0"));
        await act(async () => frames.release());
        expect(root.scrollTop).toBe(100);
        expect(current().scrollOffset).toBe(100);
        expect(root.querySelector('[data-index="0"]')?.getBoundingClientRect().top).toBe(-100);
        expect(root.querySelector('[data-index="0"]')?.textContent).toBe("row 0");
      } finally {
        cleanup();
        external.restore();
        frames.restore();
        vi.useRealTimers();
      }
    },
  );

  // A native backward key knows its direction before any scroll event arrives,
  // and its smooth scroll can deliver that event after the gesture marker's
  // frames have expired (#4065). The handle declares the direction directly, so
  // the rule protects the reading point even though the earlier record was
  // cleared by the keydown's own cancellation.
  test("a declared backward movement protects a backward partial shrink after observer idle", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const external = installMeasuredGeometry([1600, 500, 500, 500, 500]);
    const frames = holdReaderFrames();
    let layout: ReaderLayout | undefined;
    try {
      const { root, current, ref } = await renderMeasuredList(true, true, {
        onLayout: (value) => {
          layout = value;
        },
      });
      await act(async () => external.notify());
      await act(async () => current().scrollToIndex(1, { align: "start" }));
      expect(root.scrollTop).toBe(1600);
      external.geometry.rowHeights[0] = 700;
      await act(async () => {
        root.scrollTop = 100;
        // The reader intent supersedes the pending capture first; the key's own
        // direction is declared after it and must survive the cancellation.
        layout?.cancelPendingScroll();
        ref.current?.noteBackwardMovement?.();
      });
      await act(async () => frames.release());
      await act(async () => vi.advanceTimersByTime(current().options.isScrollingResetDelay));
      expect(current().scrollDirection).toBeNull();
      await act(async () => external.notify((target) => target.dataset.index === "0"));
      await act(async () => frames.release());
      expect(root.scrollTop).toBe(100);
      expect(current().scrollOffset).toBe(100);
      expect(root.querySelector('[data-index="0"]')?.getBoundingClientRect().top).toBe(-100);
    } finally {
      cleanup();
      external.restore();
      frames.restore();
      vi.useRealTimers();
    }
  });

  test.each([
    { command: "absolute", requested: 300, want: 0, wantTop: 0 },
    { command: "index", requested: 1100, want: 200, wantTop: -200 },
  ])("reader $command command releases earlier backward protection", async ({ command, requested, want, wantTop }) => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const external = installMeasuredGeometry([1600, 500, 500, 500, 500]);
    const frames = holdReaderFrames();
    let layout: ReaderLayout | undefined;
    try {
      const { root, current, ref } = await renderMeasuredList(true, true, {
        onLayout: (value) => {
          layout = value;
        },
      });
      await act(async () => external.notify());
      await act(async () => {
        root.scrollTop = 900;
        fireEvent.scroll(root);
      });
      external.geometry.rowHeights[0] = 700;
      await act(async () => {
        root.scrollTop = 100;
        layout?.cancelPendingScroll();
        layout?.syncReaderMovement(900);
      });
      await act(async () => {
        if (command === "absolute") layout?.scrollToOffset(300);
        else ref.current?.scrollToIndex(0, { align: "end" });
      });
      expect(root.scrollTop).toBe(requested);
      await act(async () => frames.release());
      await act(async () => vi.advanceTimersByTime(current().options.isScrollingResetDelay));
      expect(current().scrollDirection).toBeNull();
      await act(async () => external.notify((target) => target.dataset.index === "0"));
      expect(root.scrollTop).toBe(want);
      expect(current().scrollOffset).toBe(want);
      expect(root.querySelector('[data-index="0"]')?.getBoundingClientRect().top).toBe(wantTop);
    } finally {
      cleanup();
      external.restore();
      frames.restore();
      vi.useRealTimers();
    }
  });

  test("reader observer disposal retires movement and native read-backs with its port", async () => {
    const external = installMeasuredGeometry([1600, 500, 500, 500, 500]);
    const frames = holdReaderFrames();
    let layout: ReaderLayout | undefined;
    try {
      const { root, current } = await renderMeasuredList(true, true, {
        onLayout: (value) => {
          layout = value;
        },
      });
      await act(async () => external.notify());
      await act(async () => {
        root.scrollTop = 900;
        fireEvent.scroll(root);
      });
      external.geometry.rowHeights[0] = 700;
      await act(async () => {
        root.scrollTop = 100;
        layout?.cancelPendingScroll();
        layout?.syncReaderMovement(900);
      });
      expect(current().scrollOffset).toBe(100);
      cleanup();
      expect(layout?.isCurrent()).toBe(false);
      await act(async () => {
        root.scrollTop = 200;
        fireEvent.scroll(root);
        layout?.syncReaderMovement(100);
        layout?.cancelPendingScroll();
        external.notify();
        frames.release();
      });
      expect(current().scrollElement).toBeNull();
      expect(current().scrollOffset).toBe(100);
    } finally {
      cleanup();
      external.restore();
      frames.restore();
    }
  });

  test("reader cancellation does not call scrollTo or clear scrolling state during active scrolling", async () => {
    const external = installMeasuredGeometry([500, 500, 500, 500, 500]);
    const frames = holdReaderFrames();
    let layout: ReaderLayout | undefined;
    try {
      const { root, current } = await renderMeasuredList(true, true, {
        onLayout: (value) => {
          layout = value;
        },
      });
      await act(async () => external.notify());
      await act(async () => {
        root.scrollTop = 200;
        fireEvent.scroll(root);
      });
      await act(async () => {
        root.scrollTop = 400;
        fireEvent.scroll(root);
      });
      expect(current().isScrolling).toBe(true);
      expect(current().scrollDirection).toBe("forward");

      const scrollToSpy = vi.spyOn(root, "scrollTo");
      // Active scroll with no pending programmatic target: cancellation must
      // neither call scrollTo nor clear isScrolling/scrollDirection.
      await act(async () => {
        layout?.cancelPendingScroll();
      });
      expect(scrollToSpy).not.toHaveBeenCalled();
      expect(current().isScrolling).toBe(true);
      expect(current().scrollDirection).toBe("forward");

      // When the port offset moved ahead of the virtualizer without a scroll
      // event (such as a layout clamp or compositor step), cancellation syncs
      // scrollOffset without calling scrollTo.
      await act(async () => {
        root.scrollTop = 480;
        layout?.cancelPendingScroll();
      });
      expect(scrollToSpy).not.toHaveBeenCalled();
      expect(current().scrollOffset).toBe(480);

      // A completed placement cannot retire a later native drag.
      await act(async () => current().scrollToIndex(2, { align: "start" }));
      await act(async () => frames.release());
      await act(async () => {
        root.scrollTop = 900;
        frames.release();
      });
      expect(current().scrollDirection).toBe("backward");
      await act(async () => layout?.cancelPendingScroll());
      expect(current().isScrolling).toBe(true);
      expect(current().scrollDirection).toBe("backward");

      // An active scrollToIndex reconcile is still cancelled without issuing a
      // DOM scrollTo write on cancellation.
      await act(async () => current().scrollToIndex(4, { align: "start" }));
      scrollToSpy.mockClear();
      await act(async () => {
        root.scrollTop = 1000;
        layout?.cancelPendingScroll();
      });
      expect(scrollToSpy).not.toHaveBeenCalled();
      external.geometry.rowHeights[3] = 1000;
      await act(async () => external.notify((target) => target.dataset.index === "3"));
      await act(async () => frames.release());
      expect(root.scrollTop).toBe(1000);
      expect(current().scrollOffset).toBe(1000);
    } finally {
      cleanup();
      external.restore();
      frames.restore();
    }
  });

  // Hardened measurement readiness: a dynamic row whose real height equals its
  // estimate (delta 0) is measured, so readiness must not depend on the
  // delta-gated itemSizeCache. Heights are compared with the observed DOM
  // height and the virtualizer's current item size within a subpixel.
  function installListGeometry(rowHeights: number[]) {
    const geometry = { width: 500, viewportHeight: CONTAINER_HEIGHT, rowHeights };
    const external = installTranscriptGeometry(
      () => geometry,
      (element) => element.closest<HTMLElement>(`.${styles.root}`) ?? undefined,
    );
    return { geometry, ...external };
  }

  async function renderReadinessList(options: { rowHeights: number[]; estimate: number; onLayout?: boolean }) {
    const external = installListGeometry(options.rowHeights);
    const ref = createRef<VirtualListHandle>();
    let instance: Virtualizer<HTMLDivElement, HTMLDivElement> | undefined;
    const tree = (onChange: (value: Virtualizer<HTMLDivElement, HTMLDivElement>) => void) => (
      <VirtualList
        ref={ref}
        dynamic
        count={options.rowHeights.length}
        estimateSize={() => options.estimate}
        {...(options.onLayout ? { onLayout: () => {} } : {})}
        onChange={onChange}
        renderRow={(index) => <div>row {index}</div>}
      />
    );
    const onChange = (value: Virtualizer<HTMLDivElement, HTMLDivElement>) => {
      instance = value;
    };
    let view: ReturnType<typeof render> | undefined;
    try {
      view = render(tree(onChange));
      await act(async () => external.notify());
    } catch (error) {
      cleanup();
      external.restore();
      throw error;
    }
    const current = () => {
      if (!instance) throw new Error("the virtualizer did not mount");
      return instance;
    };
    return {
      ref,
      current,
      // Re-render commits the sizer height the virtualizer now reports.
      rerender: () => {
        if (!view) throw new Error("the list did not mount");
        view.rerender(tree(onChange));
      },
      restore: () => {
        cleanup();
        external.restore();
      },
    };
  }

  test("a reader whose rows measure exactly their estimate is measurement-ready", async () => {
    const scene = await renderReadinessList({ rowHeights: [50, 50, 50, 50, 50], estimate: 50, onLayout: true });
    try {
      expect(scene.ref.current?.isMeasurementReady?.()).toBe(true);
    } finally {
      scene.restore();
    }
  });

  test("layout checks use the mounted rows without searching their contents", async ({ onTestFinished }) => {
    const scene = await renderReadinessList({ rowHeights: [50, 50, 50], estimate: 50, onLayout: true });
    onTestFinished(() => scene.restore());
    const list = scene.ref.current;
    const sizer = list?.getScrollElement()?.firstElementChild;
    const row = sizer?.firstElementChild;
    if (!list || !sizer || !(row instanceof HTMLElement)) throw new Error("Expected a mounted row");
    const scans = vi.spyOn(sizer, "querySelectorAll");
    onTestFinished(() => scans.mockRestore());
    expect(list.isLayoutCurrent?.()).toBe(true);
    row.dataset.index = "4";
    expect.soft(list.isLayoutCurrent?.()).toBe(false);
    row.dataset.index = "0";
    row.remove();
    expect.soft(list.isLayoutCurrent?.()).toBe(false);
    sizer.prepend(row);
    expect(list.isLayoutCurrent?.()).toBe(true);
    expect(scans).not.toHaveBeenCalled();
  });

  test("a dynamic-only reader with fractional rows within a subpixel of their estimate is measurement-ready", async () => {
    const scene = await renderReadinessList({
      rowHeights: [96.4, 96.4, 96.4, 96.4, 96.4],
      estimate: 96,
    });
    try {
      expect(scene.ref.current?.isMeasurementReady?.()).toBe(true);
    } finally {
      scene.restore();
    }
  });

  test("a dynamic-only reader with measured rows taller than their estimate is measurement-ready", async () => {
    const scene = await renderReadinessList({ rowHeights: [120, 120, 120, 120, 120], estimate: 50 });
    try {
      expect(scene.ref.current?.isMeasurementReady?.()).toBe(true);
    } finally {
      scene.restore();
    }
  });

  test("a measured row whose current item size is stale by more than a subpixel is not measurement-ready", async () => {
    const scene = await renderReadinessList({ rowHeights: [120, 120, 120, 120, 120], estimate: 50 });
    try {
      expect(scene.ref.current?.isMeasurementReady?.()).toBe(true);
      act(() => scene.current().resizeItem(3, 500));
      act(() => scene.rerender());
      // The committed sizer now matches getTotalSize(), so the sizer gate is
      // satisfied; only the item-size term can still report not-ready while the
      // row's own DOM height stays 120.
      const row = scene.ref.current?.getScrollElement()?.querySelector('[data-index="3"]');
      expect(row?.getBoundingClientRect().height).toBe(120);
      expect(scene.current().measurementsCache[3]?.size).toBe(500);
      expect(scene.ref.current?.isMeasurementReady?.()).toBe(false);
    } finally {
      scene.restore();
    }
  });

  // measuredKeysRef: a row whose real height equals its estimate never enters
  // itemSizeCache, yet it HAS been measured. A later growth of that row during
  // a backward scroll is a re-measurement, so it keeps the existing
  // partial-row protection instead of being treated as a first measurement.
  const MEASUREMENT_ROWS = Array.from({ length: 50 }, () => 96);

  test("a row first measured at its estimate is a re-measurement when it grows during a backward scroll", async () => {
    const external = installMeasuredGeometry([...MEASUREMENT_ROWS]);
    const frames = holdReaderFrames();
    try {
      const { root, current } = await renderMeasuredList(true, true, {
        count: 50,
        estimate: 96,
        onLayout: () => {},
      });
      await act(async () => external.notify());
      await act(async () => {
        root.scrollTop = 1000;
        fireEvent.scroll(root);
      });
      await act(async () => {
        root.scrollTop = 700;
        fireEvent.scroll(root);
      });
      expect(current().scrollDirection).toBe("backward");
      external.geometry.rowHeights[7] = 116;
      await act(async () => external.notify((target) => target.dataset.index === "7"));
      expect(root.scrollTop).toBe(700);
    } finally {
      cleanup();
      external.restore();
      frames.restore();
    }
  });

  test("a row measured during a smooth scroll is tracked for its later re-measurement", async () => {
    const external = installMeasuredGeometry([...MEASUREMENT_ROWS]);
    const frames = holdReaderFrames();
    try {
      const { root, current } = await renderMeasuredList(true, true, {
        count: 50,
        estimate: 96,
        onLayout: () => {},
      });
      await act(async () => external.notify());
      // A smooth scroll skips the size-change predicate entirely, so only the
      // measureElement wrapper itself can record that row 30 was measured.
      await act(async () => current().scrollToIndex(20, { behavior: "smooth" }));
      await act(async () => external.notify((target) => target.dataset.index === "30"));
      await act(async () => frames.release());
      // An absolute command replaces the smooth state, so the size-change
      // predicate applies again from here on.
      await act(async () => current().scrollToOffset(current().scrollOffset ?? 0));
      await act(async () => {
        root.scrollTop = 3000;
        fireEvent.scroll(root);
      });
      await act(async () => {
        root.scrollTop = 2900;
        fireEvent.scroll(root);
      });
      expect(current().scrollDirection).toBe("backward");
      external.geometry.rowHeights[30] = 116;
      await act(async () => external.notify((target) => target.dataset.index === "30"));
      expect(root.scrollTop).toBe(2900);
    } finally {
      cleanup();
      external.restore();
      frames.restore();
    }
  });

  // Leaf-block backward partial-row compensation. The default geometry has rows
  // [6000, 1000, 6000, 6000, 6000]; the reader sits at 6100 with row 1
  // crossing the viewport top and its leaf paragraph at the reading line.
  type EntryBoxes = Record<string, { top: number; height: number }>;
  type DefaultEntryBoxes = { p: { top: number; height: number } };
  type ReadingPoint = NonNullable<ComponentProps<typeof VirtualList>["readingPoint"]>;
  type CrossingReadingPoint = (element: HTMLElement | undefined) => ReturnType<ReadingPoint>;

  function rowReadingPoint(element: HTMLElement | undefined): ReturnType<ReadingPoint> {
    if (!element) return undefined;
    const rowElement = element.querySelector<HTMLElement>('[data-index="1"]');
    if (!rowElement) return undefined;
    const rowRect = rowElement.getBoundingClientRect();
    return {
      row: 1,
      id: "entry-1",
      offset: rowRect.top - element.getBoundingClientRect().top,
      offsetInRow: 0,
      height: rowRect.height,
      width: element.clientWidth,
      viewport: element.clientHeight,
    };
  }

  function renderTwoLeafRow(index: number) {
    return (
      <div data-view-anchor-id={`entry-${index}`}>
        <div data-message-body="">
          <p data-first="">first {index}</p>
          <p data-second="">second {index}</p>
        </div>
      </div>
    );
  }

  function installCrossingGeometry<Boxes extends EntryBoxes = DefaultEntryBoxes>(
    rowHeights: number[],
    entryBoxes: Boxes = { p: { top: 100, height: 40 } } as Boxes,
  ) {
    const geometry = {
      width: 500,
      viewportHeight: CONTAINER_HEIGHT,
      rowHeights,
      entryBoxes,
    };
    const external = installTranscriptGeometry(
      () => geometry,
      (element) => element.closest<HTMLElement>(`.${styles.root}`) ?? undefined,
    );
    return { geometry, ...external };
  }

  async function renderCrossingRow<Boxes extends EntryBoxes = DefaultEntryBoxes>(
    rowHeights: number[],
    options?: {
      entryBoxes?: Boxes;
      renderRow?: (index: number) => ReactNode;
      readingPoint?: false | CrossingReadingPoint;
      ios?: boolean;
      timers?: boolean;
      onLayout?(layout: ReaderLayout): void;
    },
  ) {
    const fakeTimers = options?.ios === true || options?.timers === true;
    if (fakeTimers) vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const restoreUserAgent = options?.ios ? installIosUserAgent() : undefined;
    const { geometry, ...external } = installCrossingGeometry<Boxes>(rowHeights, options?.entryBoxes);
    const frames = holdReaderFrames();
    const ref = createRef<VirtualListHandle>();
    let instance: Virtualizer<HTMLDivElement, HTMLDivElement> | undefined;
    let port: HTMLElement | undefined;
    const readingPoint =
      options?.readingPoint === false ? undefined : () => (options?.readingPoint ?? rowReadingPoint)(port);
    const view = render(
      <VirtualList
        ref={ref}
        dynamic
        anchorToEnd
        count={rowHeights.length}
        estimateSize={() => 96}
        getItemKey={(index) => `row-${index}`}
        {...(readingPoint ? { readingPoint } : {})}
        {...(options?.onLayout ? { onLayout: options.onLayout } : {})}
        onChange={(value) => {
          instance = value;
        }}
        renderRow={
          options?.renderRow ??
          ((index) => (
            <div data-view-anchor-id={`entry-${index}`}>
              <div data-message-body="">
                <div>
                  <p>leaf {index}</p>
                </div>
              </div>
            </div>
          ))
        }
      />,
    );
    const root = ref.current?.getScrollElement();
    if (!root) throw new Error("the list port did not mount");
    port = root;
    const current = () => {
      if (!instance) throw new Error("the virtualizer did not mount");
      return instance;
    };
    const restore = () => {
      cleanup();
      external.restore();
      frames.restore();
      restoreUserAgent?.();
      if (fakeTimers) vi.useRealTimers();
    };
    try {
      await act(async () => external.notify());
    } catch (error) {
      restore();
      throw error;
    }
    const scroll = async (offset: number) => {
      await act(async () => {
        root.scrollTop = offset;
        fireEvent.scroll(root);
      });
    };
    const grow = async (heightDelta: number, leafShift: number, index = 1) => {
      geometry.rowHeights[index] = (geometry.rowHeights[index] ?? 0) + heightDelta;
      (geometry.entryBoxes as DefaultEntryBoxes).p.top += leafShift;
      await act(async () => external.notify((target) => target.dataset.index === String(index)));
    };
    return {
      geometry,
      external,
      frames,
      view,
      root,
      current,
      scroll,
      grow,
      restore,
    };
  }

  test("a diagram growing above the visible paragraph inside the crossing row keeps the paragraph at the reading line", async () => {
    const scene = await renderCrossingRow([6000, 1000, 6000, 6000, 6000]);
    try {
      await scene.scroll(6500);
      await scene.scroll(6100);
      expect(scene.current().scrollDirection).toBe("backward");
      await scene.grow(120, 120);
      expect(scene.root.scrollTop).toBe(6220);
      expect(scene.root.querySelector('[data-index="1"] p')?.getBoundingClientRect().top).toBe(0);
    } finally {
      scene.restore();
    }
  });

  test("a gallery growing below the visible paragraph inside the crossing row shifts nothing", async () => {
    const scene = await renderCrossingRow([6000, 1000, 6000, 6000, 6000]);
    try {
      await scene.scroll(6500);
      await scene.scroll(6100);
      await scene.grow(200, 0);
      expect(scene.root.scrollTop).toBe(6100);
      expect(scene.current().scrollOffset).toBe(6100);
      expect(scene.root.querySelector('[data-index="1"] p')?.getBoundingClientRect().top).toBe(0);
    } finally {
      scene.restore();
    }
  });

  test("mixed growth inside the crossing row compensates only the growth above the reading line", async () => {
    const scene = await renderCrossingRow([6000, 1000, 6000, 6000, 6000]);
    try {
      await scene.scroll(6500);
      await scene.scroll(6100);
      const scrollToOffset = vi.spyOn(scene.current(), "scrollToOffset");
      await scene.grow(100, 30);
      expect(scene.root.scrollTop).toBe(6130);
      expect(scene.current().scrollOffset).toBe(6130);
      expect(scrollToOffset).not.toHaveBeenCalled();
      await act(async () => scene.external.notify());
      expect(scene.current().scrollDirection).toBe("backward");
      expect(scene.root.querySelector('[data-index="1"] p')?.getBoundingClientRect().top).toBe(0);
    } finally {
      scene.restore();
    }
  });

  test("consecutive mixed growth across layout commits accumulates without double-counting", async () => {
    const scene = await renderCrossingRow([6000, 1000, 6000, 6000, 6000]);
    try {
      await scene.scroll(6500);
      await scene.scroll(6100);
      await scene.grow(100, 20);
      expect(scene.root.scrollTop).toBe(6120);
      await scene.grow(100, 10);
      expect(scene.root.scrollTop).toBe(6130);
      expect(scene.current().scrollOffset).toBe(6130);
    } finally {
      scene.restore();
    }
  });

  test("a reader without a reading point keeps the existing backward partial-row behavior", async () => {
    const scene = await renderCrossingRow([6000, 1000, 6000, 6000, 6000], { readingPoint: false });
    try {
      await scene.scroll(6500);
      await scene.scroll(6100);
      await scene.grow(120, 120);
      expect(scene.root.scrollTop).toBe(6100);
    } finally {
      scene.restore();
    }
  });

  // A crossing row keeps its top edge when it shrinks: only rows ending above
  // the viewport move the reader's origin. Subtracting a shrink from the whole
  // offset pushes the viewport above the row that still contains the reading
  // line, even to zero.
  test("a crossing row shrinking during a forward scroll leaves the port where the reader put it", async () => {
    const scene = await renderCrossingRow([6000, 4000, 6000, 6000, 6000]);
    try {
      await scene.scroll(6100);
      await scene.scroll(6500);
      expect(scene.current().scrollDirection).toBe("forward");
      await scene.grow(-600, 0);
      expect(scene.root.scrollTop).toBe(6500);
      expect(scene.current().scrollOffset).toBe(6500);
    } finally {
      scene.restore();
    }
  });

  test("a diagram settling shorter above the visible paragraph keeps the paragraph at the reading line", async () => {
    const scene = await renderCrossingRow([6000, 1000, 6000, 6000, 6000]);
    try {
      await scene.scroll(6500);
      await scene.scroll(6100);
      expect(scene.current().scrollDirection).toBe("backward");
      // The row loses 120px, 60 of it above the paragraph and 60 below it.
      await scene.grow(-120, -60);
      expect(scene.root.scrollTop).toBe(6040);
      expect(scene.root.querySelector('[data-index="1"] p')?.getBoundingClientRect().top).toBe(0);
    } finally {
      scene.restore();
    }
  });

  const IPHONE_USER_AGENT =
    "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1";

  function installIosUserAgent() {
    const original = navigator.userAgent;
    const install = (userAgent: string) =>
      Object.defineProperty(navigator, "userAgent", { configurable: true, get: () => userAgent });
    install(IPHONE_USER_AGENT);
    _resetIOSDetectionForTests();
    return () => {
      install(original);
      _resetIOSDetectionForTests();
    };
  }

  test("a partial-only growth during iOS touch defers until the gesture settles", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const restoreUserAgent = installIosUserAgent();
    const scene = await renderCrossingRow([6000, 1000, 6000, 6000, 6000]);
    try {
      await scene.scroll(6500);
      await scene.scroll(6100);
      await act(async () => vi.advanceTimersByTime(200));
      fireEvent.touchStart(scene.root);
      await scene.grow(100, 30);
      expect(scene.root.scrollTop).toBe(6100);
      fireEvent.touchEnd(scene.root);
      await act(async () => vi.advanceTimersByTime(200));
      expect(scene.root.scrollTop).toBe(6130);
      expect(scene.current().scrollOffset).toBe(6130);
    } finally {
      scene.restore();
      restoreUserAgent();
      vi.useRealTimers();
    }
  });

  test("a cancelled iOS touch ends the deferral and applies the pending adjustment", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const restoreUserAgent = installIosUserAgent();
    const scene = await renderCrossingRow([6000, 1000, 6000, 6000, 6000]);
    try {
      await scene.scroll(6500);
      await scene.scroll(6100);
      await act(async () => vi.advanceTimersByTime(200));
      fireEvent.touchStart(scene.root);
      await scene.grow(100, 30);
      expect(scene.root.scrollTop).toBe(6100);
      // The browser cancels the gesture instead of ending it.
      fireEvent.touchCancel(scene.root);
      await act(async () => vi.advanceTimersByTime(200));
      expect(scene.root.scrollTop).toBe(6130);
      expect(scene.current().scrollOffset).toBe(6130);
    } finally {
      scene.restore();
      restoreUserAgent();
      vi.useRealTimers();
    }
  });

  test.each(["above first", "crossing first", "reader cancels placement"] as const)(
    "iOS touch defers an above-viewport full resize and a crossing partial resize (%s) into one settled adjustment",
    async (order) => {
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
      const restoreUserAgent = installIosUserAgent();
      let layout: ReaderLayout | undefined;
      const scene = await renderCrossingRow([6000, 1000, 6000, 6000, 6000], {
        onLayout: (value) => {
          layout = value;
        },
      });
      try {
        if (order === "reader cancels placement") {
          await act(async () => layout?.scrollToOffset(6500));
          await act(async () => scene.frames.release());
          expect(scene.root.scrollTop).toBe(6500);
        } else {
          await scene.scroll(6500);
        }
        await scene.scroll(6100);
        await act(async () => vi.advanceTimersByTime(200));
        fireEvent.touchStart(scene.root);
        if (order === "above first") {
          await scene.grow(30, 0, 0);
          await scene.grow(100, 10);
        } else {
          await scene.grow(100, 10);
          await scene.grow(30, 0, 0);
        }
        if (order === "reader cancels placement") await act(async () => layout?.cancelPendingScroll());
        expect(scene.root.scrollTop).toBe(6100);
        fireEvent.touchEnd(scene.root);
        await act(async () => vi.advanceTimersByTime(200));
        expect(scene.root.scrollTop).toBe(6140);
        expect(scene.current().scrollOffset).toBe(6140);
      } finally {
        scene.restore();
        restoreUserAgent();
        vi.useRealTimers();
      }
    },
  );

  test("a crossing-row growth during an iOS momentum fling waits for the settled offset", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const restoreUserAgent = installIosUserAgent();
    const scene = await renderCrossingRow([6000, 1000, 6000, 6000, 6000]);
    try {
      await scene.scroll(6500);
      await scene.scroll(6100);
      fireEvent.touchStart(scene.root);
      fireEvent.touchEnd(scene.root);
      // The touch's own settle tail ends well before a long fling does; the
      // core keeps isScrolling true for 150ms after the last scroll event.
      await act(async () => vi.advanceTimersByTime(200));
      await scene.scroll(6090);
      expect(scene.current().isScrolling).toBe(true);

      await scene.grow(100, 30);
      expect(scene.root.scrollTop).toBe(6090);

      await act(async () => vi.advanceTimersByTime(200));
      expect(scene.root.scrollTop).toBe(6120);
      expect(scene.current().scrollOffset).toBe(6120);
    } finally {
      scene.restore();
      restoreUserAgent();
      vi.useRealTimers();
    }
  });

  test.each(["mixed", "full"] as const)(
    "a deferred %s crossing-row growth is dropped when the fling carries the reader above the row",
    async (growth) => {
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
      const restoreUserAgent = installIosUserAgent();
      const scene = await renderCrossingRow([6000, 1000, 6000, 6000, 6000]);
      try {
        await scene.scroll(6500);
        await scene.scroll(6100);
        fireEvent.touchStart(scene.root);
        fireEvent.touchEnd(scene.root);
        await act(async () => vi.advanceTimersByTime(200));
        // The growth is deferred while the fling still owns the port.
        await scene.scroll(6090);
        await scene.grow(100, growth === "full" ? 100 : 30);
        expect(scene.root.scrollTop).toBe(6090);
        // The reader flings past the crossing row's top: it now sits below the
        // viewport, so compensating its growth would drag them back down.
        await scene.scroll(5900);
        expect(scene.root.scrollTop).toBe(5900);
        expect(scene.current().isScrolling).toBe(true);

        await act(async () => vi.advanceTimersByTime(200));
        expect(scene.root.scrollTop).toBe(5900);
        expect(scene.current().scrollOffset).toBe(5900);
      } finally {
        scene.restore();
        restoreUserAgent();
        vi.useRealTimers();
      }
    },
  );

  test("a touch whose row leaves the tree ends on the touch target's own end", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const restoreUserAgent = installIosUserAgent();
    const scene = await renderCrossingRow([6000, 1000, 6000, 6000, 6000]);
    try {
      await scene.scroll(6500);
      await scene.scroll(6100);
      await act(async () => vi.advanceTimersByTime(200));
      const leaf = scene.root.querySelector<HTMLElement>('[data-index="1"] p');
      if (!leaf) throw new Error("the reading leaf did not render");
      fireEvent.touchStart(leaf);
      await scene.grow(100, 30);
      expect(scene.root.scrollTop).toBe(6100);
      // The touched row unmounts mid-gesture, so its touchend bubbles through a
      // detached subtree and never reaches the port. The touch keeps the target
      // it started on, and that target still receives the end.
      fireEvent.touchEnd(leaf, { bubbles: false });
      await act(async () => vi.advanceTimersByTime(200));
      expect(scene.root.scrollTop).toBe(6130);
      expect(scene.current().scrollOffset).toBe(6130);
    } finally {
      scene.restore();
      restoreUserAgent();
      vi.useRealTimers();
    }
  });

  test("a WebKit pointercancel during native-scroll takeover does not end the touch deferral", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const restoreUserAgent = installIosUserAgent();
    const scene = await renderCrossingRow([6000, 1000, 6000, 6000, 6000]);
    try {
      await scene.scroll(6500);
      await scene.scroll(6100);
      await act(async () => vi.advanceTimersByTime(200));
      const leaf = scene.root.querySelector<HTMLElement>('[data-index="1"] p');
      if (!leaf) throw new Error("the reading leaf did not render");
      fireEvent.touchStart(leaf);
      await scene.grow(100, 30);
      expect(scene.root.scrollTop).toBe(6100);
      // WebKit cancels the pointer because it took the drag over for native
      // scrolling; the finger is still down, so the correction keeps waiting.
      fireEvent.pointerCancel(scene.root, { pointerType: "touch" });
      await act(async () => vi.advanceTimersByTime(200));
      expect(scene.root.scrollTop).toBe(6100);
      fireEvent.touchEnd(leaf, { bubbles: false });
      await act(async () => vi.advanceTimersByTime(200));
      expect(scene.root.scrollTop).toBe(6130);
      expect(scene.current().scrollOffset).toBe(6130);
    } finally {
      scene.restore();
      restoreUserAgent();
      vi.useRealTimers();
    }
  });

  // The reader can leave the deferred leaf without leaving its row: a row may
  // hold several entries, and a fling can land on an earlier one.
  test.each([
    // The reader can leave the deferred leaf without leaving its row: a row may
    // hold several entries, and a fling can land on an earlier one. The fling
    // lands on the earlier paragraph, still inside the same row.
    {
      name: "a fling that lands on an earlier leaf in the same crossing row",
      entryBoxes: {
        "[data-first]": { top: 40, height: 40 },
        "[data-second]": { top: 140, height: 40 },
      },
      restingOffset: 6140,
      landedOffset: 6040,
    },
    // The flick landed inside the preceding paragraph, 20px above the deferred
    // paragraph's original top and so within one paragraph height of it. The
    // absolute-distance check treated that line as the deferred paragraph and
    // moved the viewport by the growth once the flick ended. The flick lands in
    // the preceding paragraph, still within one leaf height of the deferred
    // paragraph's recorded top.
    {
      name: "a flick into the preceding paragraph within one leaf height",
      entryBoxes: {
        "[data-first]": { top: 40, height: 50 },
        "[data-second]": { top: 100, height: 40 },
      },
      restingOffset: 6100,
      landedOffset: 6080,
    },
  ])("$name drops the deferred correction", async ({ entryBoxes, restingOffset, landedOffset }) => {
    const scene = await renderCrossingRow([6000, 1000, 6000, 6000, 6000], {
      entryBoxes,
      renderRow: renderTwoLeafRow,
      ios: true,
    });
    try {
      // The reader rests on the second paragraph at the top of the viewport.
      await scene.scroll(restingOffset);
      fireEvent.touchStart(scene.root);
      scene.geometry.rowHeights[1] = (scene.geometry.rowHeights[1] ?? 0) + 100;
      scene.geometry.entryBoxes["[data-second]"].top += 100;
      await act(async () => scene.external.notify((target) => target.dataset.index === "1"));
      expect(scene.root.scrollTop).toBe(restingOffset);
      await scene.scroll(landedOffset);
      fireEvent.touchEnd(scene.root);
      await act(async () => vi.advanceTimersByTime(200));
      expect(scene.root.scrollTop).toBe(landedOffset);
      expect(scene.current().scrollOffset).toBe(landedOffset);
    } finally {
      scene.restore();
    }
  });

  test("a fling that lands on an earlier leaf in the same crossing row drops the deferred correction", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const restoreUserAgent = installIosUserAgent();
    const geometry = {
      width: 500,
      viewportHeight: CONTAINER_HEIGHT,
      rowHeights: [6000, 1000, 6000, 6000, 6000],
      entryBoxes: {
        "[data-first]": { top: 40, height: 40 },
        "[data-second]": { top: 140, height: 40 },
      },
    };
    const external = installTranscriptGeometry(
      () => geometry,
      (element) => element.closest<HTMLElement>(`.${styles.root}`) ?? undefined,
    );
    const frames = holdReaderFrames();
    const ref = createRef<VirtualListHandle>();
    let instance: Virtualizer<HTMLDivElement, HTMLDivElement> | undefined;
    let port: HTMLElement | undefined;
    const readingPoint = () => {
      const element = port;
      if (!element) return undefined;
      const rowElement = element.querySelector<HTMLElement>('[data-index="1"]');
      if (!rowElement) return undefined;
      const rowRect = rowElement.getBoundingClientRect();
      return {
        row: 1,
        id: "entry-1",
        offset: rowRect.top - element.getBoundingClientRect().top,
        offsetInRow: 0,
        height: rowRect.height,
        width: element.clientWidth,
        viewport: element.clientHeight,
      };
    };
    render(
      <VirtualList
        ref={ref}
        dynamic
        anchorToEnd
        count={geometry.rowHeights.length}
        estimateSize={() => 96}
        getItemKey={(index) => `row-${index}`}
        readingPoint={readingPoint}
        onChange={(value) => {
          instance = value;
        }}
        renderRow={(index) => (
          <div data-view-anchor-id={`entry-${index}`}>
            <div data-message-body="">
              <p data-first="">first {index}</p>
              <p data-second="">second {index}</p>
            </div>
          </div>
        )}
      />,
    );
    const root = ref.current?.getScrollElement();
    if (!root) throw new Error("the list port did not mount");
    port = root;
    const current = () => {
      if (!instance) throw new Error("the virtualizer did not mount");
      return instance;
    };
    const scroll = async (offset: number) => {
      await act(async () => {
        root.scrollTop = offset;
        fireEvent.scroll(root);
      });
    };
    try {
      await act(async () => external.notify());
      // The reader rests on the second paragraph at the top of the viewport.
      await scroll(6140);
      fireEvent.touchStart(root);
      geometry.rowHeights[1] = (geometry.rowHeights[1] ?? 0) + 100;
      geometry.entryBoxes["[data-second]"].top += 100;
      await act(async () => external.notify((target) => target.dataset.index === "1"));
      expect(root.scrollTop).toBe(6140);
      // The fling lands on the earlier paragraph, still inside the same row.
      await scroll(6040);
      fireEvent.touchEnd(root);
      await act(async () => vi.advanceTimersByTime(200));
      expect(root.scrollTop).toBe(6040);
      expect(current().scrollOffset).toBe(6040);
    } finally {
      cleanup();
      external.restore();
      frames.restore();
      restoreUserAgent();
      vi.useRealTimers();
    }
  });

  // The flick landed inside the preceding paragraph, 20px above the deferred
  // paragraph's original top and so within one paragraph height of it. The
  // absolute-distance check treated that line as the deferred paragraph and
  // moved the viewport by the growth once the flick ended.
  test("a flick into the preceding paragraph within one leaf height drops the deferred correction", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const restoreUserAgent = installIosUserAgent();
    const geometry = {
      width: 500,
      viewportHeight: CONTAINER_HEIGHT,
      rowHeights: [6000, 1000, 6000, 6000, 6000],
      entryBoxes: {
        "[data-first]": { top: 40, height: 50 },
        "[data-second]": { top: 100, height: 40 },
      },
    };
    const external = installTranscriptGeometry(
      () => geometry,
      (element) => element.closest<HTMLElement>(`.${styles.root}`) ?? undefined,
    );
    const frames = holdReaderFrames();
    const ref = createRef<VirtualListHandle>();
    let instance: Virtualizer<HTMLDivElement, HTMLDivElement> | undefined;
    let port: HTMLElement | undefined;
    const readingPoint = () => {
      const element = port;
      if (!element) return undefined;
      const rowElement = element.querySelector<HTMLElement>('[data-index="1"]');
      if (!rowElement) return undefined;
      const rowRect = rowElement.getBoundingClientRect();
      return {
        row: 1,
        id: "entry-1",
        offset: rowRect.top - element.getBoundingClientRect().top,
        offsetInRow: 0,
        height: rowRect.height,
        width: element.clientWidth,
        viewport: element.clientHeight,
      };
    };
    render(
      <VirtualList
        ref={ref}
        dynamic
        anchorToEnd
        count={geometry.rowHeights.length}
        estimateSize={() => 96}
        getItemKey={(index) => `row-${index}`}
        readingPoint={readingPoint}
        onChange={(value) => {
          instance = value;
        }}
        renderRow={(index) => (
          <div data-view-anchor-id={`entry-${index}`}>
            <div data-message-body="">
              <p data-first="">first {index}</p>
              <p data-second="">second {index}</p>
            </div>
          </div>
        )}
      />,
    );
    const root = ref.current?.getScrollElement();
    if (!root) throw new Error("the list port did not mount");
    port = root;
    const current = () => {
      if (!instance) throw new Error("the virtualizer did not mount");
      return instance;
    };
    const scroll = async (offset: number) => {
      await act(async () => {
        root.scrollTop = offset;
        fireEvent.scroll(root);
      });
    };
    try {
      await act(async () => external.notify());
      // The reader rests on the second paragraph at the top of the viewport.
      await scroll(6100);
      fireEvent.touchStart(root);
      geometry.rowHeights[1] = (geometry.rowHeights[1] ?? 0) + 100;
      geometry.entryBoxes["[data-second]"].top += 100;
      await act(async () => external.notify((target) => target.dataset.index === "1"));
      expect(root.scrollTop).toBe(6100);
      // The flick lands in the preceding paragraph, still within one leaf
      // height of the deferred paragraph's recorded top.
      await scroll(6080);
      fireEvent.touchEnd(root);
      await act(async () => vi.advanceTimersByTime(200));
      expect(root.scrollTop).toBe(6080);
      expect(current().scrollOffset).toBe(6080);
    } finally {
      cleanup();
      external.restore();
      frames.restore();
      restoreUserAgent();
      vi.useRealTimers();
    }
  });

  // A message row holds a diagram entry above a paragraph entry. The diagram
  // grows into the reading line while the flick is still carrying the reader
  // inside the paragraph, and the producer's reading point then names the
  // diagram. The correction belongs to the paragraph the reader never left.
  test("a fling that stays on the deferred paragraph while a diagram above it grows keeps the correction", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const restoreUserAgent = installIosUserAgent();
    const geometry = {
      width: 500,
      viewportHeight: CONTAINER_HEIGHT,
      rowHeights: [6000, 1000, 6000, 6000, 6000],
      entryBoxes: {
        "[data-diagram-entry]": { top: 20, height: 60 },
        "[data-diagram]": { top: 20, height: 60 },
        "[data-paragraph-entry]": { top: 100, height: 40 },
        "[data-paragraph]": { top: 100, height: 40 },
      },
    };
    const external = installTranscriptGeometry(
      () => geometry,
      (element) => element.closest<HTMLElement>(`.${styles.root}`) ?? undefined,
    );
    const frames = holdReaderFrames();
    const ref = createRef<VirtualListHandle>();
    let instance: Virtualizer<HTMLDivElement, HTMLDivElement> | undefined;
    let port: HTMLElement | undefined;
    const readingPoint = () => {
      const element = port;
      if (!element) return undefined;
      const rowElement = element.querySelector<HTMLElement>('[data-index="1"]');
      if (!rowElement) return undefined;
      const viewportTop = element.getBoundingClientRect().top;
      const entries = Array.from(rowElement.querySelectorAll<HTMLElement>("[data-view-anchor-id]")).filter((node) => {
        const rect = node.getBoundingClientRect();
        return rect.width > 0 && rect.height > 0 && rect.bottom > viewportTop;
      });
      const crossing = entries.filter((node) => node.getBoundingClientRect().top <= viewportTop);
      const entry = crossing[0] ?? entries[0];
      if (!entry) return undefined;
      const rect = entry.getBoundingClientRect();
      return {
        row: 1,
        id: entry.dataset.viewAnchorId ?? "",
        offset: rect.top - viewportTop,
        offsetInRow: rect.top - rowElement.getBoundingClientRect().top,
        height: rect.height,
        width: element.clientWidth,
        viewport: element.clientHeight,
      };
    };
    render(
      <VirtualList
        ref={ref}
        dynamic
        anchorToEnd
        count={geometry.rowHeights.length}
        estimateSize={() => 96}
        getItemKey={(index) => `row-${index}`}
        readingPoint={readingPoint}
        onChange={(value) => {
          instance = value;
        }}
        renderRow={(index) => (
          <>
            <div data-view-anchor-id={`diagram-${index}`} data-diagram-entry="">
              <p data-diagram="">diagram {index}</p>
            </div>
            <div data-view-anchor-id={`paragraph-${index}`} data-paragraph-entry="">
              <p data-paragraph="">text {index}</p>
            </div>
          </>
        )}
      />,
    );
    const root = ref.current?.getScrollElement();
    if (!root) throw new Error("the list port did not mount");
    port = root;
    const current = () => {
      if (!instance) throw new Error("the virtualizer did not mount");
      return instance;
    };
    const scroll = async (offset: number) => {
      await act(async () => {
        root.scrollTop = offset;
        fireEvent.scroll(root);
      });
    };
    try {
      await act(async () => external.notify());
      // The reader rests on the paragraph at the top of the viewport.
      await scroll(6120);
      fireEvent.touchStart(root);
      geometry.rowHeights[1] = (geometry.rowHeights[1] ?? 0) + 120;
      // The diagram above the paragraph grows, moving the paragraph down the row
      // without moving the reader.
      geometry.entryBoxes["[data-diagram-entry]"].height += 120;
      geometry.entryBoxes["[data-diagram]"].height += 120;
      geometry.entryBoxes["[data-paragraph-entry]"].top += 120;
      geometry.entryBoxes["[data-paragraph]"].top += 120;
      await act(async () => external.notify((target) => target.dataset.index === "1"));
      expect(root.scrollTop).toBe(6120);
      // The remaining momentum moves the reader ten pixels, still inside the
      // paragraph, though the shifted layout now puts the diagram at the line.
      await scroll(6110);
      fireEvent.touchEnd(root);
      await act(async () => vi.advanceTimersByTime(200));
      expect(root.scrollTop).toBe(6230);
      expect(current().scrollOffset).toBe(6230);
    } finally {
      cleanup();
      external.restore();
      frames.restore();
      restoreUserAgent();
      vi.useRealTimers();
    }
  });

  // A turn row can hold several entries. The reading point names the entry
  // the reader is looking at, and a later entry's movement is content below
  // them, not growth above their reading line.
  async function renderSplitEntryRow() {
    const geometry = {
      width: 500,
      viewportHeight: CONTAINER_HEIGHT,
      rowHeights: [6000, 1000, 6000, 6000, 6000],
      entryBoxes: {
        "[data-tool-summary]": { top: 20, height: 0 },
        "[data-reply]": { top: 100, height: 40 },
      },
    };
    const external = installTranscriptGeometry(
      () => geometry,
      (element) => element.closest<HTMLElement>(`.${styles.root}`) ?? undefined,
    );
    const frames = holdReaderFrames();
    const ref = createRef<VirtualListHandle>();
    let instance: Virtualizer<HTMLDivElement, HTMLDivElement> | undefined;
    let port: HTMLElement | undefined;
    const readingPoint = () => {
      const element = port;
      if (!element) return undefined;
      const rowElement = element.querySelector<HTMLElement>('[data-index="1"]');
      if (!rowElement) return undefined;
      return {
        row: 1,
        id: "entry-1-a",
        offset: rowElement.getBoundingClientRect().top - element.getBoundingClientRect().top,
        offsetInRow: 0,
        height: rowElement.getBoundingClientRect().height,
        width: element.clientWidth,
        viewport: element.clientHeight,
      };
    };
    render(
      <VirtualList
        ref={ref}
        dynamic
        anchorToEnd
        count={geometry.rowHeights.length}
        estimateSize={() => 96}
        getItemKey={(index) => `row-${index}`}
        readingPoint={readingPoint}
        onChange={(value) => {
          instance = value;
        }}
        renderRow={(index) => (
          <>
            <div data-view-anchor-id={`entry-${index}-a`}>
              <div data-message-body="">
                <div data-tool-summary="">tool {index}</div>
              </div>
            </div>
            <div data-view-anchor-id={`entry-${index}-b`}>
              <div data-message-body="">
                <div>
                  <p data-reply="">reply {index}</p>
                </div>
              </div>
            </div>
          </>
        )}
      />,
    );
    const root = ref.current?.getScrollElement();
    if (!root) throw new Error("the list port did not mount");
    port = root;
    const current = () => {
      if (!instance) throw new Error("the virtualizer did not mount");
      return instance;
    };
    try {
      await act(async () => external.notify());
    } catch (error) {
      cleanup();
      external.restore();
      frames.restore();
      throw error;
    }
    const scroll = async (offset: number) => {
      await act(async () => {
        root.scrollTop = offset;
        fireEvent.scroll(root);
      });
    };
    const expandTool = async (heightDelta: number) => {
      geometry.rowHeights[1] = (geometry.rowHeights[1] ?? 0) + heightDelta;
      geometry.entryBoxes["[data-reply]"].top += heightDelta;
      await act(async () => external.notify((target) => target.dataset.index === "1"));
    };
    return {
      geometry,
      external,
      frames,
      root,
      current,
      scroll,
      expandTool,
      restore: () => {
        cleanup();
        external.restore();
        frames.restore();
      },
    };
  }

  // A reader who flicked past the turn's start is reading the content before
  // it. A growth inside the turn must not pull them back in, even when their
  // line is still within one leaf height of the leaf they were reading.
  test("a flick that carries the reader just above a growing turn drops the deferred correction", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const restoreUserAgent = installIosUserAgent();
    const geometry = {
      width: 500,
      viewportHeight: CONTAINER_HEIGHT,
      rowHeights: [6000, 1000, 6000, 6000, 6000],
      entryBoxes: {
        "[data-diagram-entry]": { top: 0, height: 20 },
        "[data-diagram]": { top: 0, height: 20 },
        "[data-paragraph-entry]": { top: 20, height: 40 },
        "[data-paragraph]": { top: 20, height: 40 },
      },
    };
    const external = installTranscriptGeometry(
      () => geometry,
      (element) => element.closest<HTMLElement>(`.${styles.root}`) ?? undefined,
    );
    const frames = holdReaderFrames();
    const ref = createRef<VirtualListHandle>();
    let instance: Virtualizer<HTMLDivElement, HTMLDivElement> | undefined;
    let port: HTMLElement | undefined;
    const readingPoint = () => {
      const element = port;
      if (!element) return undefined;
      const rowElement = element.querySelector<HTMLElement>('[data-index="1"]');
      if (!rowElement) return undefined;
      const viewportTop = element.getBoundingClientRect().top;
      const entries = Array.from(rowElement.querySelectorAll<HTMLElement>("[data-view-anchor-id]")).filter((node) => {
        const rect = node.getBoundingClientRect();
        return rect.width > 0 && rect.height > 0 && rect.bottom > viewportTop;
      });
      const crossing = entries.filter((node) => node.getBoundingClientRect().top <= viewportTop);
      const entry = crossing[0] ?? entries[0];
      if (!entry) return undefined;
      const rect = entry.getBoundingClientRect();
      return {
        row: 1,
        id: entry.dataset.viewAnchorId ?? "",
        offset: rect.top - viewportTop,
        offsetInRow: rect.top - rowElement.getBoundingClientRect().top,
        height: rect.height,
        width: element.clientWidth,
        viewport: element.clientHeight,
      };
    };
    render(
      <VirtualList
        ref={ref}
        dynamic
        anchorToEnd
        count={geometry.rowHeights.length}
        estimateSize={() => 96}
        getItemKey={(index) => `row-${index}`}
        readingPoint={readingPoint}
        onChange={(value) => {
          instance = value;
        }}
        renderRow={(index) => (
          <>
            <div data-view-anchor-id={`diagram-${index}`} data-diagram-entry="">
              <p data-diagram="">diagram {index}</p>
            </div>
            <div data-view-anchor-id={`paragraph-${index}`} data-paragraph-entry="">
              <p data-paragraph="">text {index}</p>
            </div>
          </>
        )}
      />,
    );
    const root = ref.current?.getScrollElement();
    if (!root) throw new Error("the list port did not mount");
    port = root;
    const current = () => {
      if (!instance) throw new Error("the virtualizer did not mount");
      return instance;
    };
    const scroll = async (offset: number) => {
      await act(async () => {
        root.scrollTop = offset;
        fireEvent.scroll(root);
      });
    };
    try {
      await act(async () => external.notify());
      await scroll(6040);
      fireEvent.touchStart(root);
      geometry.rowHeights[1] = (geometry.rowHeights[1] ?? 0) + 120;
      geometry.entryBoxes["[data-diagram-entry]"].height += 120;
      geometry.entryBoxes["[data-diagram]"].height += 120;
      geometry.entryBoxes["[data-paragraph-entry]"].top += 120;
      geometry.entryBoxes["[data-paragraph]"].top += 120;
      await act(async () => external.notify((target) => target.dataset.index === "1"));
      expect(root.scrollTop).toBe(6040);
      // The flick carries the reader five pixels above the turn's start.
      await scroll(5995);
      fireEvent.touchEnd(root);
      await act(async () => vi.advanceTimersByTime(200));
      expect(root.scrollTop).toBe(5995);
      expect(current().scrollOffset).toBe(5995);
    } finally {
      cleanup();
      external.restore();
      frames.restore();
      restoreUserAgent();
      vi.useRealTimers();
    }
  });

  // A diagram in a later entry settles shorter while the reader is inside an
  // earlier entry of the same long turn. The reading entry did not move, so the
  // row's shrink must not scroll the reader.
  test("a later entry shrinking below the reading line leaves a forward reader where they are", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const geometry = {
      width: 500,
      viewportHeight: CONTAINER_HEIGHT,
      rowHeights: [6000, 6000, 6000, 6000, 6000],
      entryBoxes: {
        "[data-paragraph-entry]": { top: 900, height: 40 },
        "[data-paragraph]": { top: 900, height: 40 },
        "[data-diagram-entry]": { top: 1100, height: 180 },
        "[data-diagram]": { top: 1100, height: 180 },
      },
    };
    const external = installTranscriptGeometry(
      () => geometry,
      (element) => element.closest<HTMLElement>(`.${styles.root}`) ?? undefined,
    );
    const frames = holdReaderFrames();
    const ref = createRef<VirtualListHandle>();
    let instance: Virtualizer<HTMLDivElement, HTMLDivElement> | undefined;
    let port: HTMLElement | undefined;
    const readingPoint = () => {
      const element = port;
      if (!element) return undefined;
      const rowElement = element.querySelector<HTMLElement>('[data-index="1"]');
      if (!rowElement) return undefined;
      const viewportTop = element.getBoundingClientRect().top;
      const entries = Array.from(rowElement.querySelectorAll<HTMLElement>("[data-view-anchor-id]")).filter((node) => {
        const rect = node.getBoundingClientRect();
        return rect.width > 0 && rect.height > 0 && rect.bottom > viewportTop;
      });
      const crossing = entries.filter((node) => node.getBoundingClientRect().top <= viewportTop);
      const entry = crossing[0] ?? entries[0];
      if (!entry) return undefined;
      const rect = entry.getBoundingClientRect();
      return {
        row: 1,
        id: entry.dataset.viewAnchorId ?? "",
        offset: rect.top - viewportTop,
        offsetInRow: rect.top - rowElement.getBoundingClientRect().top,
        height: rect.height,
        width: element.clientWidth,
        viewport: element.clientHeight,
      };
    };
    render(
      <VirtualList
        ref={ref}
        dynamic
        anchorToEnd
        count={geometry.rowHeights.length}
        estimateSize={() => 96}
        getItemKey={(index) => `row-${index}`}
        readingPoint={readingPoint}
        onChange={(value) => {
          instance = value;
        }}
        renderRow={(index) => (
          <>
            <div data-view-anchor-id={`paragraph-${index}`} data-paragraph-entry="">
              <p data-paragraph="">text {index}</p>
            </div>
            <div data-view-anchor-id={`diagram-${index}`} data-diagram-entry="">
              <p data-diagram="">diagram {index}</p>
            </div>
          </>
        )}
      />,
    );
    const root = ref.current?.getScrollElement();
    if (!root) throw new Error("the list port did not mount");
    port = root;
    const current = () => {
      if (!instance) throw new Error("the virtualizer did not mount");
      return instance;
    };
    const scroll = async (offset: number) => {
      await act(async () => {
        root.scrollTop = offset;
        fireEvent.scroll(root);
      });
    };
    try {
      await act(async () => external.notify());
      await scroll(6800);
      await scroll(6900);
      expect(current().scrollDirection).toBe("forward");
      // The placeholder settles from 180px to 20px, below the reading line.
      geometry.rowHeights[1] = (geometry.rowHeights[1] ?? 0) - 160;
      geometry.entryBoxes["[data-diagram-entry]"].height = 20;
      geometry.entryBoxes["[data-diagram]"].height = 20;
      await act(async () => external.notify((target) => target.dataset.index === "1"));
      expect(root.scrollTop).toBe(6900);
      expect(current().scrollOffset).toBe(6900);
    } finally {
      cleanup();
      external.restore();
      frames.restore();
      vi.useRealTimers();
    }
  });

  // A long reply ends in a Mermaid diagram inside the same entry, so the
  // entry's own height changes with the diagram. The prose paragraph the
  // reader is on does not move, which is what the leaf check measures.
  test("a diagram shrinking below the prose of the reply being read leaves a forward reader where they are", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const geometry = {
      width: 500,
      viewportHeight: CONTAINER_HEIGHT,
      rowHeights: [6000, 6000, 6000, 6000, 6000],
      entryBoxes: {
        "[data-prose]": { top: 900, height: 40 },
        "[data-diagram]": { top: 1100, height: 180 },
      },
    };
    const external = installTranscriptGeometry(
      () => geometry,
      (element) => element.closest<HTMLElement>(`.${styles.root}`) ?? undefined,
    );
    const frames = holdReaderFrames();
    const ref = createRef<VirtualListHandle>();
    let instance: Virtualizer<HTMLDivElement, HTMLDivElement> | undefined;
    let port: HTMLElement | undefined;
    const readingPoint = () => {
      const element = port;
      if (!element) return undefined;
      const rowElement = element.querySelector<HTMLElement>('[data-index="1"]');
      const entry = rowElement?.querySelector<HTMLElement>('[data-view-anchor-id="entry-1"]');
      if (!rowElement || !entry) return undefined;
      const rect = entry.getBoundingClientRect();
      return {
        row: 1,
        id: "entry-1",
        offset: rect.top - element.getBoundingClientRect().top,
        offsetInRow: rect.top - rowElement.getBoundingClientRect().top,
        height: rect.height,
        width: element.clientWidth,
        viewport: element.clientHeight,
      };
    };
    render(
      <VirtualList
        ref={ref}
        dynamic
        anchorToEnd
        count={geometry.rowHeights.length}
        estimateSize={() => 96}
        getItemKey={(index) => `row-${index}`}
        readingPoint={readingPoint}
        onChange={(value) => {
          instance = value;
        }}
        renderRow={(index) => (
          <div data-view-anchor-id={`entry-${index}`}>
            <p data-prose="">prose {index}</p>
            <p data-diagram="">diagram {index}</p>
          </div>
        )}
      />,
    );
    const root = ref.current?.getScrollElement();
    if (!root) throw new Error("the list port did not mount");
    port = root;
    const current = () => {
      if (!instance) throw new Error("the virtualizer did not mount");
      return instance;
    };
    const scroll = async (offset: number) => {
      await act(async () => {
        root.scrollTop = offset;
        fireEvent.scroll(root);
      });
    };
    try {
      await act(async () => external.notify());
      await scroll(6800);
      await scroll(6900);
      expect(current().scrollDirection).toBe("forward");
      // The placeholder settles from 180px to 20px, below the prose.
      geometry.rowHeights[1] = (geometry.rowHeights[1] ?? 0) - 160;
      geometry.entryBoxes["[data-diagram]"].height = 20;
      await act(async () => external.notify((target) => target.dataset.index === "1"));
      expect(root.scrollTop).toBe(6900);
      expect(current().scrollOffset).toBe(6900);
    } finally {
      cleanup();
      external.restore();
      frames.restore();
      vi.useRealTimers();
    }
  });

  test("expanding a collapsed tool above the reader does not follow a later entry's movement", async () => {
    const scene = await renderSplitEntryRow();
    try {
      await scene.scroll(6500);
      await scene.scroll(6100);
      expect(scene.root.scrollTop).toBe(6100);
      await scene.expandTool(100);
      // The tool call the reader is looking at sits above the viewport; its
      // expansion belongs above them, and the reply later in the turn moves
      // down without carrying the reader with it.
      expect(scene.root.scrollTop).toBe(6100);
      expect(scene.root.querySelector('[data-index="1"] [data-reply]')?.getBoundingClientRect().top).toBe(100);
    } finally {
      scene.restore();
    }
  });

  // An expanded run can put the reading line on a call summary with no leaf
  // block. An older page inserting calls above that member moves it inside the
  // row, and the correction shares the leaf path's iOS gesture deferral.
  async function renderMemberAnchorRow() {
    const geometry = {
      width: 500,
      viewportHeight: CONTAINER_HEIGHT,
      rowHeights: [6000, 1000, 6000, 6000, 6000],
      entryBoxes: {
        "[data-member]": { top: 100, height: 40 },
      },
    };
    const external = installTranscriptGeometry(
      () => geometry,
      (element) => element.closest<HTMLElement>(`.${styles.root}`) ?? undefined,
    );
    const frames = holdReaderFrames();
    const ref = createRef<VirtualListHandle>();
    let instance: Virtualizer<HTMLDivElement, HTMLDivElement> | undefined;
    let port: HTMLElement | undefined;
    const readingPoint = () => {
      const element = port;
      if (!element) return undefined;
      const rowElement = element.querySelector<HTMLElement>('[data-index="1"]');
      const member = rowElement?.querySelector<HTMLElement>("[data-member]");
      if (!rowElement || !member) return undefined;
      const rect = member.getBoundingClientRect();
      return {
        row: 1,
        id: "member-1",
        offset: rect.top - element.getBoundingClientRect().top,
        offsetInRow: rect.top - rowElement.getBoundingClientRect().top,
        height: rect.height,
        width: element.clientWidth,
        viewport: element.clientHeight,
      };
    };
    render(
      <VirtualList
        ref={ref}
        dynamic
        anchorToEnd
        count={geometry.rowHeights.length}
        estimateSize={() => 96}
        getItemKey={(index) => `row-${index}`}
        readingPoint={readingPoint}
        onChange={(value) => {
          instance = value;
        }}
        renderRow={(index) => (
          <div>
            <div data-call-above="" />
            <div data-view-anchor-id={`member-${index}`} data-member="" />
          </div>
        )}
      />,
    );
    const root = ref.current?.getScrollElement();
    if (!root) throw new Error("the list port did not mount");
    port = root;
    const current = () => {
      if (!instance) throw new Error("the virtualizer did not mount");
      return instance;
    };
    try {
      await act(async () => external.notify());
    } catch (error) {
      cleanup();
      external.restore();
      frames.restore();
      throw error;
    }
    const scroll = async (offset: number) => {
      await act(async () => {
        root.scrollTop = offset;
        fireEvent.scroll(root);
      });
    };
    const grow = async () => {
      geometry.rowHeights[1] = (geometry.rowHeights[1] ?? 0) + 100;
      geometry.entryBoxes["[data-member]"].top += 100;
      await act(async () => external.notify((target) => target.dataset.index === "1"));
    };
    return {
      root,
      current,
      scroll,
      grow,
      restore: () => {
        cleanup();
        external.restore();
        frames.restore();
      },
    };
  }

  test("a member-anchored row growing during an iOS fling defers until momentum settles", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const restoreUserAgent = installIosUserAgent();
    const scene = await renderMemberAnchorRow();
    try {
      await scene.scroll(6100);
      fireEvent.touchStart(scene.root);
      fireEvent.touchEnd(scene.root);
      await act(async () => vi.advanceTimersByTime(200));
      // The fling still owns the port and lands inside the reading member.
      await scene.scroll(6110);
      expect(scene.current().isScrolling).toBe(true);

      await scene.grow();
      expect(scene.root.scrollTop).toBe(6110);

      await act(async () => vi.advanceTimersByTime(200));
      expect(scene.root.scrollTop).toBe(6210);
      expect(scene.current().scrollOffset).toBe(6210);
    } finally {
      scene.restore();
      restoreUserAgent();
      vi.useRealTimers();
    }
  });

  test("a member-anchored correction is dropped when the fling leaves the member", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const restoreUserAgent = installIosUserAgent();
    const scene = await renderMemberAnchorRow();
    try {
      await scene.scroll(6100);
      fireEvent.touchStart(scene.root);
      fireEvent.touchEnd(scene.root);
      await act(async () => vi.advanceTimersByTime(200));
      // The fling carries the reading line above the member's own top.
      await scene.scroll(6090);
      expect(scene.current().isScrolling).toBe(true);

      await scene.grow();
      expect(scene.root.scrollTop).toBe(6090);

      await act(async () => vi.advanceTimersByTime(200));
      expect(scene.root.scrollTop).toBe(6090);
      expect(scene.current().scrollOffset).toBe(6090);
    } finally {
      scene.restore();
      restoreUserAgent();
      vi.useRealTimers();
    }
  });

  test("a member-anchored row growing on desktop corrects immediately", async () => {
    const scene = await renderMemberAnchorRow();
    try {
      await scene.scroll(6100);
      await scene.grow();
      expect(scene.root.scrollTop).toBe(6200);
      expect(scene.current().scrollOffset).toBe(6200);
    } finally {
      scene.restore();
    }
  });

  // TanStack keeps its own itemSizeCache across estimateSize callback changes.
  // A cached size from another width bucket or estimator must not survive, or
  // an offscreen row remounts at a stale estimate.
  async function renderInvalidationList(options: {
    rowHeights: number[];
    estimate: () => number;
    count: number;
    anchorToEnd?: boolean;
  }) {
    const geometry = { width: 500, viewportHeight: CONTAINER_HEIGHT, rowHeights: options.rowHeights };
    const keyOf = (index: number) => `row-${index}`;
    const external = installTranscriptGeometry(
      () => geometry,
      (element) => element.closest<HTMLElement>(`.${styles.root}`) ?? undefined,
    );
    const ref = createRef<VirtualListHandle>();
    let instance: Virtualizer<HTMLDivElement, HTMLDivElement> | undefined;
    try {
      render(
        <VirtualList
          ref={ref}
          dynamic
          anchorToEnd={options.anchorToEnd}
          count={options.count}
          estimateSize={options.estimate}
          getItemKey={keyOf}
          onChange={(value) => {
            instance = value;
          }}
          renderRow={(index) => <div>row {index}</div>}
        />,
      );
      const root = ref.current?.getScrollElement();
      if (!root) throw new Error("the list port did not mount");
      await act(async () => external.notify());
      await act(async () => {
        root.scrollTop = options.anchorToEnd ? root.scrollHeight - root.clientHeight : 6000;
        fireEvent.scroll(root);
      });
      const current = () => {
        if (!instance) throw new Error("the virtualizer did not mount");
        return instance;
      };
      return {
        root,
        current,
        geometry,
        external,
      };
    } catch (error) {
      cleanup();
      external.restore();
      throw error;
    }
  }

  test("an offscreen row re-estimates when the viewport width bucket changes", async () => {
    const scene = await renderInvalidationList({
      rowHeights: Array.from({ length: 200 }, () => 120),
      estimate: () => 96,
      count: 200,
    });
    try {
      expect(scene.current().itemSizeCache.get("row-0")).toBe(120);
      scene.geometry.width = 700;
      await act(async () => scene.external.notify());
      expect(scene.current().measurementsCache[0]?.size).toBe(96);
    } finally {
      cleanup();
      scene.external.restore();
    }
  });

  test("an offscreen row re-estimates when the estimator changes at the same width", async () => {
    const geometry = {
      width: 500,
      viewportHeight: CONTAINER_HEIGHT,
      rowHeights: Array.from({ length: 200 }, () => 120),
    };
    const external = installTranscriptGeometry(
      () => geometry,
      (element) => element.closest<HTMLElement>(`.${styles.root}`) ?? undefined,
    );
    const ref = createRef<VirtualListHandle>();
    let instance: Virtualizer<HTMLDivElement, HTMLDivElement> | undefined;
    const list = (estimate: () => number) => (
      <VirtualList
        ref={ref}
        dynamic
        count={200}
        estimateSize={estimate}
        getItemKey={(index) => `row-${index}`}
        onChange={(value) => {
          instance = value;
        }}
        renderRow={(index) => <div>row {index}</div>}
      />
    );
    try {
      const view = render(list(() => 96));
      const root = ref.current?.getScrollElement();
      if (!root) throw new Error("the list port did not mount");
      await act(async () => external.notify());
      await act(async () => {
        root.scrollTop = 6000;
        fireEvent.scroll(root);
      });
      const current = () => {
        if (!instance) throw new Error("the virtualizer did not mount");
        return instance;
      };
      expect(current().itemSizeCache.get("row-0")).toBe(120);
      // Switching the transcript detail preset hands the widget a new
      // estimator at the same width; an offscreen row's old measured height
      // must not survive it.
      view.rerender(list(() => 200));
      expect(current().measurementsCache[0]?.size).toBe(200);
    } finally {
      cleanup();
      external.restore();
    }
  });

  test("a viewport width change leaves mounted rows' measured sizes alone", async () => {
    const scene = await renderInvalidationList({
      rowHeights: Array.from({ length: 200 }, () => 120),
      estimate: () => 96,
      count: 200,
    });
    try {
      await act(async () => {});
      const instance = scene.current();
      const items = instance.getVirtualItems();
      const target = items[Math.floor(items.length / 2)];
      const element = target === undefined ? undefined : instance.elementsCache.get(target.key);
      if (target === undefined || element === undefined) throw new Error("no row is mounted at the scrolled offset");
      await act(async () => scene.external.notify((node) => node === element));
      expect(instance.itemSizeCache.get(target.key)).toBe(120);
      scene.geometry.width = 700;
      await act(async () => scene.external.notify());
      // The ResizeObserver owns a mounted row's present height; the width
      // change must not discard it and fall back to the estimate.
      expect(scene.current().itemSizeCache.get(target.key)).toBe(120);
      expect(scene.current().measurementsCache[0]?.size).toBe(96);
    } finally {
      cleanup();
      scene.external.restore();
    }
  });

  test("a dynamic list observes its rectangle so a width change commits a re-seed", async () => {
    // The core only notifies when a rectangle change moves its range, so a
    // dynamic list without onLayout would never re-seed offscreen rows after a
    // width change in a browser. The widget's own rectangle observer requests
    // that commit; the option must not fall back to the plain one.
    const scene = await renderInvalidationList({
      rowHeights: Array.from({ length: 200 }, () => 120),
      estimate: () => 96,
      count: 200,
    });
    try {
      expect(scene.current().options.observeElementRect).not.toBe(observeElementRect);
    } finally {
      cleanup();
      scene.external.restore();
    }
  });

  test("a width change re-seeds every offscreen row and leaves an end-anchored reader at the end", async () => {
    const scene = await renderInvalidationList({
      rowHeights: Array.from({ length: 200 }, () => 120),
      estimate: () => 96,
      count: 200,
      anchorToEnd: true,
    });
    try {
      expect(scene.root.scrollTop).toBe(scene.root.scrollHeight - scene.root.clientHeight);
      scene.geometry.width = 700;
      await act(async () => scene.external.notify());
      // Every offscreen row took the new estimate, and the end anchor carried
      // the reader with the extent as it shrank: they are still at the end,
      // not stranded short of it by a per-row compensation chain.
      expect(scene.current().measurementsCache[0]?.size).toBe(96);
      expect(scene.root.scrollTop).toBe(scene.root.scrollHeight - scene.root.clientHeight);
    } finally {
      cleanup();
      scene.external.restore();
    }
  });

  // followEnd=false makes no position "at the end" (scrollEndThreshold -1), so
  // a held reader must keep the per-row size-change rule during a width-bucket
  // re-seed. Treating the end distance alone as following the tail disables
  // that rule and strands the reader.
  test("a held reader at the end keeps per-row compensation while a width change re-seeds offscreen rows", async () => {
    const geometry = {
      width: 500,
      viewportHeight: CONTAINER_HEIGHT,
      rowHeights: Array.from({ length: 400 }, () => 120),
    };
    const external = installTranscriptGeometry(
      () => geometry,
      (element) => element.closest<HTMLElement>(`.${styles.root}`) ?? undefined,
    );
    const ref = createRef<VirtualListHandle>();
    let instance: Virtualizer<HTMLDivElement, HTMLDivElement> | undefined;
    let armed = false;
    const decisions: boolean[] = [];
    const estimate = () => {
      const rule = instance?.shouldAdjustScrollPositionOnItemSizeChange;
      if (armed && rule) {
        // An unmeasured item above the reader is exactly the case the rule
        // compensates; the re-seed's temporary suppressor returns false for it.
        decisions.push(
          rule(
            { index: 0, key: "probe", start: 0, end: 10, size: 10, lane: 0 },
            0,
            instance as Virtualizer<HTMLDivElement, HTMLDivElement>,
          ),
        );
      }
      return 96;
    };
    const tree = () => (
      <VirtualList
        ref={ref}
        dynamic
        anchorToEnd
        followEnd={false}
        count={200}
        estimateSize={estimate}
        getItemKey={(index) => `row-${index}`}
        onChange={(value) => {
          instance = value;
        }}
        renderRow={(index) => <div>row {index}</div>}
      />
    );
    try {
      const view = render(tree());
      const port = ref.current?.getScrollElement();
      if (!port) throw new Error("the list port did not mount");
      await act(async () => external.notify());
      const current = () => {
        if (!instance) throw new Error("the virtualizer did not mount");
        return instance;
      };
      // Measure a window at the top, then hold the reader at the true end so
      // those measured rows sit cached and unmounted behind it.
      await act(async () => {
        port.scrollTop = 0;
        fireEvent.scroll(port);
      });
      await act(async () => external.notify());
      const endDistance = () =>
        current().getTotalSize() - (current().scrollRect?.height ?? 0) - (current().scrollOffset ?? 0);
      // Measurement settling grows the extent, so land on the true end again
      // until it holds.
      for (let attempt = 0; attempt < 3 && endDistance() > 4; attempt += 1) {
        await act(async () => {
          port.scrollTop = port.scrollHeight - port.clientHeight;
          fireEvent.scroll(port);
        });
        await act(async () => external.notify());
      }
      expect(endDistance()).toBeLessThanOrEqual(4);

      armed = true;
      geometry.width = 700;
      await act(async () => view.rerender(tree()));
      armed = false;

      expect(decisions.length).toBeGreaterThan(0);
      expect(decisions.every((decision) => decision)).toBe(true);
    } finally {
      cleanup();
      external.restore();
    }
  });

  // A prepend shifts every index. The reseed must resolve the row it means by
  // the current key/index pair, not by an index remembered before the shift.
  async function renderPrependInvalidationList(options: { rowHeights: number[]; estimate: (index: number) => number }) {
    const keys = options.rowHeights.map((_, index) => `row-${index}`);
    const geometry = { width: 500, viewportHeight: CONTAINER_HEIGHT, rowHeights: options.rowHeights };
    const external = installTranscriptGeometry(
      () => geometry,
      (element) => element.closest<HTMLElement>(`.${styles.root}`) ?? undefined,
    );
    const ref = createRef<VirtualListHandle>();
    let instance: Virtualizer<HTMLDivElement, HTMLDivElement> | undefined;
    const tree = (renderKeys: string[]) => (
      <VirtualList
        ref={ref}
        dynamic
        count={renderKeys.length}
        estimateSize={options.estimate}
        getItemKey={(index) => renderKeys[index] ?? `missing-${index}`}
        onChange={(value) => {
          instance = value;
        }}
        renderRow={(index) => <div>row {index}</div>}
      />
    );
    try {
      const view = render(tree(keys));
      const root = ref.current?.getScrollElement();
      if (!root) throw new Error("the list port did not mount");
      await act(async () => external.notify());
      await act(async () => {
        root.scrollTop = 6000;
        fireEvent.scroll(root);
      });
      const current = () => {
        if (!instance) throw new Error("the virtualizer did not mount");
        return instance;
      };
      return {
        geometry,
        external,
        current,
        prepend: (key: string, height: number) => {
          keys.unshift(key);
          geometry.rowHeights.unshift(height);
          view.rerender(tree(keys));
        },
      };
    } catch (error) {
      cleanup();
      external.restore();
      throw error;
    }
  }

  test("a prepended row shifts an offscreen row's reseed to its own new index", async () => {
    const scene = await renderPrependInvalidationList({
      rowHeights: Array.from({ length: 200 }, () => 120),
      estimate: () => 96,
    });
    try {
      const offscreen = scene
        .current()
        .measurementsCache.filter(
          (item) =>
            scene.current().itemSizeCache.has(item.key) &&
            scene.current().elementsCache.get(item.key)?.isConnected !== true,
        );
      const top = offscreen.at(-1);
      if (top === undefined) throw new Error("no measured offscreen row to shift");
      expect(scene.current().itemSizeCache.get(top.key)).toBe(120);
      scene.prepend("prepended", 120);
      scene.geometry.width = 700;
      await act(async () => scene.external.notify());
      const shifted = scene.current().measurementsCache.find((item) => item.key === top.key);
      expect(shifted?.index).toBe(top.index + 1);
      expect(shifted?.size).toBe(96);
    } finally {
      cleanup();
      scene.external.restore();
    }
  });
});

// A preset switch (Chat -> Tools) or a prepend can insert rows above the
// reader's row in one commit. React keys rows by getItemKey, so a row left out
// of the rendered window unmounts and later remounts as a NEW node: focus,
// text selection and any external reference to that node die with it. The
// widget keeps the reading row rendered across the count change until the
// window reaches it again.
describe("reading row across a count change", () => {
  const ROW_HEIGHT_PX = 50;

  async function renderKeyedList(initialKeys: string[], readingRow: number) {
    const geometry = {
      width: 800,
      viewportHeight: 500,
      rowHeights: initialKeys.map(() => ROW_HEIGHT_PX),
    };
    const external = installTranscriptGeometry(
      () => geometry,
      (element) => element.closest<HTMLElement>(`.${styles.root}`) ?? undefined,
    );
    const ref = createRef<VirtualListHandle>();
    const tree = (keys: string[]) => (
      <VirtualList
        ref={ref}
        dynamic
        count={keys.length}
        estimateSize={() => ROW_HEIGHT_PX}
        getItemKey={(index) => keys[index] ?? `missing-${index}`}
        readingPoint={() => ({
          row: readingRow,
          id: `row-${readingRow}`,
          offset: 0,
          offsetInRow: 0,
          height: ROW_HEIGHT_PX,
          width: geometry.width,
          viewport: geometry.viewportHeight,
        })}
        renderRow={(index) => <div data-row-key={keys[index]}>row {keys[index]}</div>}
      />
    );
    const view = render(tree(initialKeys));
    const port = ref.current?.getScrollElement();
    if (!port) throw new Error("the list port did not mount");
    await act(async () => external.notify());
    return {
      external,
      port,
      rerender: (keys: string[]) => {
        geometry.rowHeights = keys.map(() => ROW_HEIGHT_PX);
        view.rerender(tree(keys));
      },
    };
  }

  test("the reading row's exact DOM element stays connected when 50 rows insert above it", async () => {
    const keys = ["a", "b", "c", "d", "e"];
    const scene = await renderKeyedList(keys, 1);
    try {
      const retained = scene.port.querySelector<HTMLElement>('[data-row-key="b"]')?.parentElement;
      if (!retained) throw new Error("the reading row did not render");
      expect(retained.isConnected).toBe(true);

      const older = Array.from({ length: 50 }, (_, index) => `inserted-${index}`);
      await act(async () => scene.rerender([...older, ...keys]));

      const current = scene.port.querySelector<HTMLElement>('[data-row-key="b"]')?.parentElement;
      expect(current).toBe(retained);
      expect(retained.isConnected).toBe(true);
      expect(retained.dataset.index).toBe("51");
    } finally {
      cleanup();
      scene.external.restore();
    }
  });
});
