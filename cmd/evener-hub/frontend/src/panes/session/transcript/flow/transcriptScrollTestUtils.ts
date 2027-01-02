import type { ItemModel, ThreadModel, TurnModel } from "@evener/appwire-client";
import { renderHook } from "@testing-library/react";
import { createRef } from "react";
import { onTestFinished, vi } from "vitest";
import { testThreadModel } from "../../../../threadTestUtils";
import type { VirtualListHandle } from "../../../../widgets/virtuallist";
import { NO_CAPABILITIES } from "../transcriptTestUtils";
import type { ScrollMetrics } from "./scrollMetrics";
import { type UseTranscriptScrollOptions, useTranscriptScroll } from "./useTranscriptScroll";

// --- fixtures ------------------------------------------------------------

export function item(id: string, turnId: string, overrides: Partial<ItemModel> = {}): ItemModel {
  return { id, turnId, type: "agentMessage", text: "x", status: "completed", ...overrides };
}

export function turn(id: string, itemIds: string[], overrides: Partial<TurnModel> = {}): TurnModel {
  return { id, status: "completed", items: itemIds.map((iid) => item(iid, id)), ...overrides };
}

// This suite exercises scroll behavior, not capability gating - every field
// here is false/empty, a plausible-but-inert snapshot.
export function model(turns: TurnModel[], overrides: Partial<ThreadModel> = {}): ThreadModel {
  return testThreadModel({
    name: "test",
    modelProvider: "anthropic/claude",
    model: "anthropic/claude",
    capabilities: NO_CAPABILITIES,
    turns,
    ...overrides,
  });
}

// A fake VirtualListHandle: getScrollElement returns a real (bare) <div> so
// scrollTop assignments are genuinely observable (jsdom's scrollTop is a
// plain, real read/write slot - unlike offsetHeight/scrollHeight/
// clientHeight, which jsdom hardcodes to 0 with no real layout behind them;
// see VirtualList's own test suite doc comment). scrollToIndex is a spy -
// this suite proves WHAT the hook asks the widget to do, not react-virtual's
// own offset math (already covered by virtuallist.test.tsx).
export function makeListHandle(ownerDocument: Document = document): {
  ref: React.RefObject<VirtualListHandle | null>;
  el: HTMLDivElement;
  scrollToIndex: ReturnType<typeof vi.fn>;
  setVisibleRange: (range: { startIndex: number; endIndex: number } | null) => void;
} {
  const el = ownerDocument.createElement("div");
  const scrollToIndex = vi.fn();
  // getVisibleRange: scriptable, like makeMeasure below - defaults to null
  // ("unknown/not visible"), which is exactly what every scenario that
  // doesn't care about visibility wants (VirtualList itself already proves
  // the REAL getVirtualItems()-backed answer - see virtuallist.test.tsx;
  // this suite proves what the HOOK does with whatever answer it gets).
  let visibleRange: { startIndex: number; endIndex: number } | null = null;
  const ref = createRef<VirtualListHandle>() as React.RefObject<VirtualListHandle | null>;
  (ref as { current: VirtualListHandle }).current = {
    scrollToIndex,
    getScrollElement: () => el,
    isLayoutCurrent: () => true,
    getVisibleRange: () => visibleRange,
  };
  return {
    ref,
    el,
    scrollToIndex,
    setVisibleRange: (range) => {
      visibleRange = range;
    },
  };
}

// The injectable measurement seam (this task's own binding constraint:
// "design the hook so the measurement seam is injectable and honestly test
// the logic" - jsdom performs no real layout). Ignores the element argument
// entirely and returns from test-controlled, freely-mutable state instead of
// jsdom's fixed zeros.
export function makeMeasure(initial: ScrollMetrics) {
  let current = initial;
  return {
    measure: () => current,
    set: (next: Partial<ScrollMetrics>) => {
      current = { ...current, ...next };
    },
  };
}

// jsdom computes no layout, so the port's own geometry is defined outright -
// the marker predicate reads it from the DOM, not through the `measure` seam.
// Kept in step with what `measure` reports, since a browser could not disagree.
export function definePort(el: HTMLElement, metrics: ScrollMetrics): void {
  Object.defineProperty(el, "scrollHeight", { value: metrics.scrollHeight, configurable: true });
  Object.defineProperty(el, "clientHeight", { value: metrics.clientHeight, configurable: true });
  el.scrollTop = metrics.scrollTop;
}

// An independently scrollable descendant, like the sandbox-escalation panel
// (tools/sandboxescalation.module.css is overflow-y:auto inside the transcript).
export function nestedScroller(port: HTMLElement, metrics: ScrollMetrics): HTMLElement {
  const inner = document.createElement("div");
  inner.style.overflowY = "auto";
  port.appendChild(inner);
  // An element outside the document has no computed style.
  document.body.append(port);
  onTestFinished(() => port.remove());
  definePort(inner, metrics);
  return inner;
}

export interface MountScrollOptions
  extends Omit<UseTranscriptScrollOptions, "ref" | "model" | "listRef" | "loadOlder" | "measure"> {
  metrics: ScrollMetrics;
  model: ThreadModel | undefined;
  ref?: string;
  loadOlder?: UseTranscriptScrollOptions["loadOlder"];
}

// Mounts the scroll hook over a fake list handle and injectable measurement
// seam, returning both the hook result and the controls scenarios drive.
// `rerender` merges the given options into the mount and re-renders the same
// hook instance.
export function mountScroll({
  metrics,
  model,
  ref = "ref_a",
  loadOlder = vi.fn(() => Promise.resolve()),
  ...options
}: MountScrollOptions) {
  const list = makeListHandle();
  const measured = makeMeasure(metrics);
  let current: UseTranscriptScrollOptions = {
    ...options,
    ref,
    model,
    listRef: list.ref,
    loadOlder,
    measure: measured.measure,
  };
  const hook = renderHook(useTranscriptScroll, { initialProps: current });
  const rerender = (update: Partial<UseTranscriptScrollOptions>) => {
    current = { ...current, ...update };
    hook.rerender(current);
  };
  return { ...list, ...measured, result: hook.result, rerender, unmount: hook.unmount };
}
