import { makeTranscriptDisplayConfig, type ThreadModel, type TurnModel } from "@evener/appwire-client";
import { act, cleanup, render } from "@testing-library/react";
import { createRef } from "react";
import { afterEach, expect, test, vi } from "vitest";
import { useStore } from "zustand";
import { conversationPaneLifetime } from "../../../shell/paneLifetime";
import { resetThreadsStoreForTests, threadsStore } from "../../../stores/threads";
import { makeTranscriptPreviewModel } from "../../../transcriptDisplay/previewFixture";
import type { VirtualListHandle } from "../../../widgets";
import { resetDisclosureStoreForTests } from "../../../widgets/disclosure/disclosureStore";
import { holdVirtualListMeasurementMicrotasks } from "../../../widgets/virtuallist/measurementTestUtils";
import {
  type CapturedTranscriptView,
  captureTranscriptView,
  resetTranscriptViewRegistryForTests,
} from "./flow/transcriptViewRegistry";
import { useTranscriptScroll } from "./flow/useTranscriptScroll";
import { TranscriptBody } from "./TranscriptBody";
import { holdReaderFrames, installTranscriptGeometry } from "./transcriptReadingGeometryTestUtils";
import { retainedTranscriptReadView } from "./transcriptReadView";
import "./TurnBlock";

const CHAT = makeTranscriptDisplayConfig({ kind: "preset", level: "chat" });
const REF = "measurement-opening";
const EMPTY: TurnModel = {
  id: "filtered",
  status: "interrupted",
  items: [
    {
      id: "interrupted-steer",
      turnId: "filtered",
      type: "steering",
      text: "",
      steeringKind: "interrupted",
      status: "completed",
    },
  ],
};

function restoredTurn(index: number): TurnModel {
  const id = `restored-${index}`;
  return {
    id,
    status: "completed",
    items: [{ id: `${id}-entry`, turnId: id, type: "userMessage", text: id, status: "completed" }],
  };
}

// Hold only microtasks scheduled directly by the widget. React's own act and
// scheduling microtasks still run normally. Baseline synchronous refs need no drain.
function holdMeasurementMicrotasks() {
  const { pending, restore } = holdVirtualListMeasurementMicrotasks();
  return {
    drain() {
      while (pending.length) pending.shift()?.();
    },
    restore,
  };
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  resetThreadsStoreForTests();
  resetDisclosureStoreForTests();
  resetTranscriptViewRegistryForTests();
});

test.each([
  { count: 10, restored: true },
  { count: 2, restored: true },
  { count: 2, restored: false },
])("same-port opening settlement preserves measured placement: %o", async ({ count, restored }) => {
  const initial: CapturedTranscriptView | undefined = restored
    ? {
        anchorId: "restored-3-entry",
        anchorOffset: 0,
        normalizedOffset: 0,
        followingBottom: false,
      }
    : undefined;
  const turns = [...Array.from({ length: count }, (_, index) => restoredTurn(index)), EMPTY];
  const initialModel: ThreadModel = { ...makeTranscriptPreviewModel(), ref: REF, turns: restored ? [EMPTY] : turns };
  threadsStore.setState({ threads: new Map([[REF, initialModel]]), localOpenings: new Map([[REF, 1]]) });
  const heights = Array<number>(count).fill(96);
  const geometry = { width: 500, viewportHeight: 600, rowHeights: restored ? [0] : heights };
  const external = installTranscriptGeometry(() => geometry);
  const frames = holdReaderFrames();
  const microtasks = holdMeasurementMicrotasks();
  const listRef = createRef<VirtualListHandle>();
  const lifetime = conversationPaneLifetime({ id: REF, type: "transcript", params: { ref: REF }, slot: "main" });
  const view = retainedTranscriptReadView(lifetime, REF, "transcript");
  const demandReadiness: boolean[] = [];
  const loadOlder = vi.fn(async () => {
    demandReadiness.push(
      listRef.current?.isLayoutCurrent?.() === true && !threadsStore.getState().localOpenings.has(REF),
    );
  });
  function Parent() {
    const model = useStore(threadsStore, (state) => state.threads.get(REF));
    if (!model) throw new Error("Missing fixture model");
    const flow = useTranscriptScroll({
      ref: REF,
      model,
      listRef,
      initialViewCapture: initial,
      renderedRowCount: model.turns.length,
      loadOlder,
      onReaderIntent: view.supersedePositioning,
      onReaderMovement: view.syncPositioningMovement,
    });
    return (
      <TranscriptBody
        model={model}
        config={CHAT}
        surface="readOnly"
        disclosureScope={view.id}
        viewId={view.id}
        readView={view}
        initialViewCapture={initial}
        listRef={listRef}
        historyPosition={flow.historyPosition}
        onMeasurementsChange={flow.restoreViewAnchorAfterMeasurement}
      />
    );
  }
  view.setReadable(true);
  const mounted = render(<Parent />);
  try {
    const port = listRef.current?.getScrollElement();
    if (!port) throw new Error("Missing real scroll port");
    // Browser scrollHeight cannot be less than the viewport, even for an empty
    // sizer. Keep the shared helper's browser-clamped scrolling and row geometry.
    Object.defineProperty(port, "scrollHeight", {
      configurable: true,
      get: () =>
        Math.max(port.clientHeight, Number.parseFloat((port.firstElementChild as HTMLElement).style.height) || 0),
    });
    await act(async () => {
      external.notify();
      microtasks.drain();
    });
    // The interrupted steer turn projects to no rows at Chat, so it reserves no
    // footer and contributes no wrapper.
    expect(port.querySelector('[data-row-id="turn-footer:filtered"]')).toBeNull();
    expect(port.hasAttribute("data-opening-hold")).toBe(true);
    expect(loadOlder).not.toHaveBeenCalled();

    // A disk miss settles the opening without replacing or resizing any row.
    geometry.rowHeights = heights;
    act(() =>
      threadsStore.setState({
        ...(restored && { threads: new Map([[REF, { ...initialModel, turns }]]) }),
        localOpenings: new Map(),
      }),
    );
    expect(listRef.current?.getScrollElement()).toBe(port);
    if (count === 10) expect(loadOlder).not.toHaveBeenCalled();
    // No synthetic scroll event or resize repairs the opening publication.
    await act(async () => microtasks.drain());
    expect(listRef.current?.getScrollElement()).toBe(port);
    expect(port.hasAttribute("data-opening-hold")).toBe(false);
    expect(listRef.current?.isLayoutCurrent?.()).toBe(true);
    expect(port.scrollHeight - port.clientHeight).toBe(count === 10 ? 10 * 96 - 600 : 0);
    // The restored turn's item row follows one row per earlier turn.
    expect(port.scrollTop).toBe(count === 10 ? 3 * 96 : 0);
    if (count === 10) {
      expect(port.querySelector('[data-view-anchor-id="restored-3-entry"]')?.getBoundingClientRect().top).toBe(0);
      expect(loadOlder).not.toHaveBeenCalled();
    } else {
      expect(loadOlder).toHaveBeenCalledTimes(1);
      expect(demandReadiness.every(Boolean)).toBe(true);
    }
  } finally {
    mounted.unmount();
    lifetime.dispose();
    external.restore();
    frames.restore();
    microtasks.restore();
  }
});

test("a committed empty plan keeps a retained anchor armed for the first rows", async () => {
  const initial: CapturedTranscriptView = {
    anchorId: "restored-3-entry",
    anchorOffset: -48,
    normalizedOffset: 0,
    followingBottom: false,
  };
  const initialModel: ThreadModel = { ...makeTranscriptPreviewModel(), ref: REF, turns: [EMPTY] };
  threadsStore.setState({ threads: new Map([[REF, initialModel]]), localOpenings: new Map() });
  const geometry = { width: 500, viewportHeight: 400, rowHeights: [0] };
  const external = installTranscriptGeometry(() => geometry);
  const frames = holdReaderFrames();
  const microtasks = holdMeasurementMicrotasks();
  const listRef = createRef<VirtualListHandle>();
  const lifetime = conversationPaneLifetime({ id: REF, type: "transcript", params: { ref: REF }, slot: "main" });
  const view = retainedTranscriptReadView(lifetime, REF, "transcript");
  const loadOlder = vi.fn(async () => {});
  function Parent() {
    const model = useStore(threadsStore, (state) => state.threads.get(REF));
    if (!model) throw new Error("Missing fixture model");
    const flow = useTranscriptScroll({
      ref: REF,
      model,
      listRef,
      initialViewCapture: initial,
      renderedRowCount: model.turns.length,
      loadOlder,
      onReaderIntent: view.supersedePositioning,
      onReaderMovement: view.syncPositioningMovement,
    });
    return (
      <TranscriptBody
        model={model}
        config={CHAT}
        surface="readOnly"
        disclosureScope={view.id}
        viewId={view.id}
        readView={view}
        initialViewCapture={initial}
        listRef={listRef}
        onMeasurementsChange={flow.restoreViewAnchorAfterMeasurement}
      />
    );
  }
  view.setReadable(true);
  const mounted = render(<Parent />);
  try {
    const port = listRef.current?.getScrollElement();
    if (!port) throw new Error("Missing real scroll port");
    Object.defineProperty(port, "scrollHeight", {
      configurable: true,
      get: () =>
        Math.max(port.clientHeight, Number.parseFloat((port.firstElementChild as HTMLElement).style.height) || 0),
    });
    // The model's only turn projects to no rows, so the first committed plan
    // has no candidate that could answer for the captured row.
    await act(async () => {
      external.notify();
      microtasks.drain();
    });
    expect(port.querySelector('[data-view-anchor-id="restored-3-entry"]')).toBeNull();
    expect(captureTranscriptView(view.id)).toMatchObject({ anchorId: "restored-3-entry", followingBottom: false });
    // The rows arrive later; the captured row must still take its offset.
    geometry.rowHeights = [...Array<number>(10).fill(96)];
    act(() =>
      threadsStore.setState({
        threads: new Map([
          [REF, { ...initialModel, turns: [...Array.from({ length: 10 }, (_, index) => restoredTurn(index)), EMPTY] }],
        ]),
        localOpenings: new Map(),
      }),
    );
    await act(async () => {
      external.notify();
      microtasks.drain();
    });
    await act(async () => microtasks.drain());
    expect(port.scrollTop).toBe(3 * 96 + 48);
    expect(port.querySelector('[data-view-anchor-id="restored-3-entry"]')?.getBoundingClientRect().top).toBe(-48);
  } finally {
    mounted.unmount();
    lifetime.dispose();
    external.restore();
    frames.restore();
    microtasks.restore();
  }
});
