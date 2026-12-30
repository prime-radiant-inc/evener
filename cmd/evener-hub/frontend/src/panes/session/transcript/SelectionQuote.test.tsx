import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { createRef } from "react";
import { afterEach, expect, test, vi } from "vitest";
import { SelectionQuote } from "./SelectionQuote";

// jsdom doesn't lay out the range or its transcript container.
const rect = new DOMRect(100, 100, 100, 20);

function installFakeSelection(options: { text: string; anchorNode: Node } | null) {
  const selection = options
    ? ({
        isCollapsed: false,
        rangeCount: 1,
        toString: () => options.text,
        getRangeAt: () => ({
          commonAncestorContainer: options.anchorNode,
          getBoundingClientRect: () => rect,
        }),
      } as unknown as Selection)
    : ({ isCollapsed: true, rangeCount: 0, toString: () => "" } as unknown as Selection);
  vi.spyOn(window, "getSelection").mockReturnValue(selection);
}

function renderHarness({ withAction = true, reactStrictMode = false } = {}) {
  const containerRef = createRef<HTMLDivElement>();
  const onInvoke = vi.fn();
  const actions = withAction ? [{ label: "Quote in reply", onInvoke }] : [];
  const { unmount } = render(
    <div ref={containerRef}>
      <div data-view-anchor-message="true" data-testid="message-node">
        selectable message prose
      </div>
      <div data-view-anchor-message="false" data-testid="chrome-node">
        turn separator chrome
      </div>
      <SelectionQuote containerRef={containerRef} actions={actions} />
    </div>,
    { reactStrictMode },
  );
  const container = containerRef.current;
  if (!container) throw new Error("transcript container was not attached");
  vi.spyOn(container, "getBoundingClientRect").mockReturnValue(rect);
  const messageNode = within(container).getByTestId("message-node").firstChild as Text;
  const chromeNode = within(container).getByTestId("chrome-node").firstChild as Text;

  const select = (text: string | null = "quoted prose", anchorNode = messageNode) => {
    installFakeSelection(text === null ? null : { text, anchorNode });
    fireEvent.pointerUp(container);
  };
  return { container, containerRef, chromeNode, onInvoke, select, unmount };
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

test("renders nothing when there is no active selection", () => {
  installFakeSelection(null);
  renderHarness();
  expect(screen.queryByRole("toolbar")).toBeNull();
});

test("stays hidden when no actions are available", () => {
  renderHarness({ withAction: false }).select();
  expect(screen.queryByRole("toolbar")).toBeNull();
});

test("shows the bar with its action once a selection lands inside marked message content", () => {
  renderHarness().select();
  const bar = screen.getByRole("toolbar", { name: /\S/ });
  expect(within(bar).getByRole("button", { name: /\S/ })).toBeTruthy();
});

test("a lost container clears an action bar created by an earlier selection", () => {
  const { container, containerRef, select } = renderHarness();
  select("selected");
  expect(screen.getByRole("button", { name: /\S/ })).toBeTruthy();

  // The listener stays attached to the original node after the ref is lost.
  containerRef.current = null;
  fireEvent.pointerUp(container);

  expect(screen.queryByRole("toolbar")).toBeNull();
  expect(screen.queryByRole("button")).toBeNull();
});

test("a whitespace-only selection does not show the action bar", () => {
  renderHarness().select("   ");
  expect(screen.queryByRole("toolbar")).toBeNull();
  expect(screen.queryByRole("button")).toBeNull();
});

test("stays hidden for a selection outside marked message content (transcript chrome)", () => {
  const { chromeNode, select } = renderHarness();
  select("chrome text", chromeNode);
  expect(screen.queryByRole("toolbar")).toBeNull();
});

test("stays hidden for a collapsed (empty) selection", () => {
  renderHarness().select(null);
  expect(screen.queryByRole("toolbar")).toBeNull();
});

test("clicking the action invokes it with the captured selected text, then clears the bar", () => {
  const { onInvoke, select } = renderHarness();
  select();

  fireEvent.click(screen.getByRole("button", { name: "Quote in reply" }));

  expect(onInvoke).toHaveBeenCalledExactlyOnceWith("quoted prose");
  expect(screen.queryByRole("toolbar")).toBeNull();
});

test("pressing Escape dismisses the bar", () => {
  renderHarness().select();
  expect(screen.getByRole("toolbar", { name: /\S/ })).toBeTruthy();

  fireEvent.keyDown(document, { key: "Escape" });

  expect(screen.queryByRole("toolbar")).toBeNull();
});

test("dismissing the bar claims the Escape, so later listeners (the activity sidebar) stand down", () => {
  // The app-wide claim contract: a surface that consumes Esc preventDefaults
  // it (Menu/Popover/OverlayPanel's precedent), and the sidebar's window-
  // level listener reads defaultPrevented and stands. Without the claim one
  // Esc dismisses both surfaces.
  renderHarness().select();
  // fireEvent returns false when the event was preventDefaulted.
  expect(fireEvent.keyDown(document, { key: "Escape" })).toBe(false);
  expect(screen.queryByRole("toolbar")).toBeNull();
});

test("with nothing captured, Escape is not claimed", () => {
  renderHarness();
  expect(fireEvent.keyDown(document, { key: "Escape" })).toBe(true);
});

test("scrolling dismisses a visible bar - it is position:fixed and does not track the selection", () => {
  renderHarness().select();
  expect(screen.getByRole("toolbar", { name: /\S/ })).toBeTruthy();

  act(() => {
    document.dispatchEvent(new Event("scroll", { bubbles: true }));
  });

  expect(screen.queryByRole("toolbar")).toBeNull();
});

test("Mod+' invokes the first action directly with the captured selection, then clears the bar", () => {
  const { onInvoke, select } = renderHarness();
  select();
  expect(screen.getByRole("toolbar", { name: /\S/ })).toBeTruthy();

  fireEvent.keyDown(document, { key: "'", metaKey: true });

  expect(onInvoke).toHaveBeenCalledExactlyOnceWith("quoted prose");
  expect(screen.queryByRole("toolbar")).toBeNull();
});

test("Mod+' with ctrlKey also invokes the first action", () => {
  const { onInvoke, select } = renderHarness();
  select();

  fireEvent.keyDown(document, { key: "'", ctrlKey: true });

  expect(onInvoke).toHaveBeenCalledExactlyOnceWith("quoted prose");
});

test("Mod+' does nothing when there is no captured selection", () => {
  const { onInvoke } = renderHarness();
  installFakeSelection(null);

  fireEvent.keyDown(document, { key: "'", metaKey: true });

  expect(onInvoke).not.toHaveBeenCalled();
});

test("Mod+' with altKey set is ignored (AltGr types a literal ' on some layouts)", () => {
  const { onInvoke, select } = renderHarness();
  select();

  // AltGr is reported by browsers as ctrlKey+altKey both true.
  fireEvent.keyDown(document, { key: "'", ctrlKey: true, altKey: true });

  expect(onInvoke).not.toHaveBeenCalled();
  expect(screen.getByRole("toolbar", { name: /\S/ })).toBeTruthy();
});

test("Mod+' is ignored once another handler has already called preventDefault on the keydown", () => {
  const { onInvoke, select } = renderHarness();
  select();
  const preventIt = (event: globalThis.KeyboardEvent) => event.preventDefault();
  document.addEventListener("keydown", preventIt, true);

  try {
    fireEvent.keyDown(document, { key: "'", metaKey: true });
  } finally {
    document.removeEventListener("keydown", preventIt, true);
  }

  expect(onInvoke).not.toHaveBeenCalled();
});

// StrictMode runs state updaters twice, so the quote action must run outside them.
test("Mod+' invokes the action exactly once under React.StrictMode (no impure double-invoke)", () => {
  const { onInvoke, select } = renderHarness({ reactStrictMode: true });
  select();
  expect(screen.getByRole("toolbar", { name: /\S/ })).toBeTruthy();

  fireEvent.keyDown(document, { key: "'", metaKey: true });

  expect(onInvoke).toHaveBeenCalledExactlyOnceWith("quoted prose");
});

test('plain "\'" with no modifier is not treated as the quote chord', () => {
  const { onInvoke, select } = renderHarness();
  select();

  fireEvent.keyDown(document, { key: "'" });

  expect(onInvoke).not.toHaveBeenCalled();
  expect(screen.getByRole("toolbar", { name: /\S/ })).toBeTruthy();
});

test("mousedown on the bar is prevented, so clicking its action never collapses the live text selection first", () => {
  renderHarness().select();

  const event = fireEvent.mouseDown(screen.getByRole("toolbar", { name: /\S/ }));
  expect(event).toBe(false); // fireEvent returns false when preventDefault() was called
});

// Multi-pane workspaces mount one SelectionQuote per session pane
// (Session.tsx), and each instance registers the selection.quote action.
// These two tests pin the multi-instance contract against the two ways a
// shared registry can break it: the LAST-registered instance clobbering the
// one holding the selection, and an instance's unmount deadening the chord
// for every remaining instance.
test("two mounted instances: the one holding the selection handles Mod+', not the last-registered", () => {
  const a = renderHarness();
  const b = renderHarness();
  a.select();

  fireEvent.keyDown(document, { key: "'", metaKey: true });

  expect(a.onInvoke).toHaveBeenCalledExactlyOnceWith("quoted prose");
  expect(b.onInvoke).not.toHaveBeenCalled();
});

test("unmounting the last-registered instance does not deaden Mod+' for the remaining ones", () => {
  const a = renderHarness();
  const b = renderHarness();
  b.unmount();
  a.select();

  fireEvent.keyDown(document, { key: "'", metaKey: true });

  expect(a.onInvoke).toHaveBeenCalledExactlyOnceWith("quoted prose");
});
