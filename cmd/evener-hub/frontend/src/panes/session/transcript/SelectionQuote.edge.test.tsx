// Edge cases for SelectionQuote.tsx that close the remaining uncovered lines:
// - container null (lines 91-92)
// - whitespace-only selection text (lines 101-102)

import { act, cleanup, render, screen } from "@testing-library/react";
import { createRef } from "react";
import { afterEach, expect, test, vi } from "vitest";
import { SelectionQuote } from "./SelectionQuote";

function fakeRect(): DOMRect {
  return {
    x: 0,
    y: 0,
    width: 100,
    height: 20,
    top: 100,
    left: 100,
    right: 200,
    bottom: 120,
    toJSON: () => ({}),
  } as DOMRect;
}

function installFakeSelection(options: { anchorNode: Text; rect?: DOMRect } | null) {
  let selection: Selection;
  if (options) {
    const { anchorNode, rect } = options;
    const range = document.createRange();
    range.setStart(anchorNode, 0);
    range.setEnd(anchorNode, anchorNode.textContent?.length ?? 0);
    Object.defineProperty(range, "getBoundingClientRect", { value: () => rect ?? fakeRect() });
    selection = {
      isCollapsed: false,
      rangeCount: 1,
      toString: () => range.toString(),
      getRangeAt: () => range,
    } as unknown as Selection;
  } else {
    selection = { isCollapsed: true, rangeCount: 0, toString: () => "" } as unknown as Selection;
  }
  vi.spyOn(window, "getSelection").mockReturnValue(selection);
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

test("a lost container clears an action bar created by an earlier selection", () => {
  const containerRef = createRef<HTMLDivElement>();
  render(
    <div ref={containerRef}>
      <div data-view-anchor-message="true" data-testid="message-node">
        selectable text
      </div>
      <SelectionQuote containerRef={containerRef} actions={[{ label: "Quote", onInvoke: () => {} }]} />
    </div>,
  );

  const container = containerRef.current;
  if (!container) throw new Error("transcript container was not attached");
  const messageNode = screen.getByTestId("message-node");
  installFakeSelection({ anchorNode: messageNode.firstChild as Text });

  act(() => container.dispatchEvent(new PointerEvent("pointerup", { bubbles: true })));
  expect(screen.getByRole("button", { name: "Quote" })).toBeTruthy();

  containerRef.current = null;
  act(() => container.dispatchEvent(new PointerEvent("pointerup", { bubbles: true })));

  expect(screen.queryByRole("button", { name: "Quote" })).toBeNull();
});

test("a whitespace-only selection does not show the action bar", () => {
  const containerRef = createRef<HTMLDivElement>();

  render(
    <div ref={containerRef} data-testid="transcript-container">
      <div data-view-anchor-message="true" data-testid="message-node">
        {"   "}
      </div>
      <SelectionQuote containerRef={containerRef} actions={[{ label: "Quote", onInvoke: () => {} }]} />
    </div>,
  );

  const messageNode = screen.getByTestId("message-node");
  installFakeSelection({ anchorNode: messageNode.firstChild as Text });

  // Trigger evaluate via pointerup
  act(() => {
    containerRef.current?.dispatchEvent(new PointerEvent("pointerup", { bubbles: true }));
  });

  // No action bar should appear
  expect(screen.queryByRole("button", { name: /Quote/i })).toBeNull();
});
