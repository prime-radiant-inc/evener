import { ACTIONS } from "@evener/appwire-client";
import { act, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { createRef } from "react";
import { createPortal } from "react-dom";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { keybindingsRegistry } from "../../../keybindings/appRegistry";
import { appendPopout } from "../../../widgets/internal/popoutTestUtils";
import { SpeakerHeader } from "./messages/SpeakerHeader";
import { SelectionQuote } from "./SelectionQuote";
import type { SelectionFormats } from "./selectionClipboard";

// jsdom's window.getSelection() exists but performs no real layout/range
// geometry (SelectionQuote.tsx's own header comment), so every test here
// installs a fake Selection - just enough of the interface this component
// actually reads (isCollapsed/rangeCount/toString/getRangeAt) - rather than
// depending on jsdom's real (very thin) selection APIs. The range itself is a
// native Range over the anchor text with only getBoundingClientRect stubbed,
// as the rendered-format test below does: jsdom performs no layout, so every
// real call returns an all-zero rect.
function fakeRect(overrides: Partial<DOMRect> = {}): DOMRect {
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
    ...overrides,
  } as DOMRect;
}

function withRect(range: Range, rect = fakeRect()): Range {
  Object.defineProperty(range, "getBoundingClientRect", { value: () => rect });
  return range;
}

function fakeSelection(ranges: Range[], text = ranges.map((range) => range.toString()).join("\n")): Selection {
  return {
    isCollapsed: false,
    rangeCount: ranges.length,
    toString: () => text,
    getRangeAt: (index: number) => ranges[index] ?? ranges[0],
  } as unknown as Selection;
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

// Renders a transcript container with one marked "message content" node
// (data-view-anchor-message="true", the same attribute TurnBlock.tsx and
// Session.tsx stamp on real message wrappers) and one unmarked "chrome" node,
// so containment tests can select text under each and assert different
// outcomes. Returns the container ref SelectionQuote is given, plus both
// target text nodes to use as a fake selection's anchorNode.
function renderHarness(onInvoke: (selection: SelectionFormats) => void) {
  const containerRef = createRef<HTMLDivElement>();
  render(
    <div ref={containerRef} data-testid="transcript-container">
      <div data-view-anchor-message="true" data-testid="message-node">
        quoted prose
      </div>
      <div data-view-anchor-message="false" data-testid="chrome-node">
        turn separator chrome
      </div>
      <SelectionQuote
        containerRef={containerRef}
        actions={[{ label: "Quote in reply", keyboardShortcut: true, onInvoke }]}
      />
    </div>,
  );
  const messageNode = screen.getByTestId("message-node").firstChild as Text;
  const chromeNode = screen.getByTestId("chrome-node").firstChild as Text;
  return { containerRef, messageNode, chromeNode };
}

beforeEach(() => {
  for (const el of document.querySelectorAll("*")) {
    vi.spyOn(el, "getBoundingClientRect").mockReturnValue(fakeRect());
  }
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

test("renders nothing when there is no active selection", () => {
  installFakeSelection(null);
  renderHarness(() => {});
  expect(screen.queryByRole("toolbar", { name: "Selection actions" })).toBeNull();
});

test("stays hidden when no actions are available", () => {
  const containerRef = createRef<HTMLDivElement>();
  render(
    <div ref={containerRef} data-testid="transcript-container">
      <div data-view-anchor-message="true" data-testid="message-node">
        quoted prose
      </div>
      <SelectionQuote containerRef={containerRef} actions={[]} />
    </div>,
  );
  const messageNode = screen.getByTestId("message-node").firstChild as Text;
  installFakeSelection({ anchorNode: messageNode });
  act(() => {
    containerRef.current?.dispatchEvent(new Event("pointerup", { bubbles: true }));
  });
  expect(screen.queryByRole("toolbar", { name: "Selection actions" })).toBeNull();
});

test("shows the bar with its action once a selection lands inside marked message content", () => {
  const { messageNode, containerRef } = renderHarness(() => {});
  installFakeSelection({ anchorNode: messageNode });
  act(() => {
    containerRef.current?.dispatchEvent(new Event("pointerup", { bubbles: true }));
  });
  expect(screen.getByRole("toolbar", { name: "Selection actions" })).toBeTruthy();
  expect(screen.getByRole("button", { name: "Quote in reply" })).toBeTruthy();
});

test("stays hidden for a selection outside marked message content (transcript chrome)", () => {
  const { chromeNode, containerRef } = renderHarness(() => {});
  installFakeSelection({ anchorNode: chromeNode });
  act(() => {
    containerRef.current?.dispatchEvent(new Event("pointerup", { bubbles: true }));
  });
  expect(screen.queryByRole("toolbar", { name: "Selection actions" })).toBeNull();
});

test("stays hidden for a collapsed (empty) selection", () => {
  const { containerRef } = renderHarness(() => {});
  installFakeSelection(null);
  act(() => {
    containerRef.current?.dispatchEvent(new Event("pointerup", { bubbles: true }));
  });
  expect(screen.queryByRole("toolbar", { name: "Selection actions" })).toBeNull();
});

test("clicking the action invokes it with the captured selected text, then clears the bar", () => {
  const onInvoke = vi.fn();
  const { messageNode, containerRef } = renderHarness(onInvoke);
  installFakeSelection({ anchorNode: messageNode });
  act(() => {
    containerRef.current?.dispatchEvent(new Event("pointerup", { bubbles: true }));
  });

  fireEvent.click(screen.getByRole("button", { name: "Quote in reply" }));

  expect(onInvoke).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({ text: "quoted prose", html: "quoted prose", markdown: "quoted prose" }),
  );
  expect(screen.queryByRole("toolbar", { name: "Selection actions" })).toBeNull();
});

test("each action in the bar can be clicked independently", () => {
  const first = vi.fn();
  const second = vi.fn();
  const containerRef = createRef<HTMLDivElement>();
  render(
    <div ref={containerRef} data-testid="transcript-container">
      <div data-view-anchor-message="true" data-testid="message-node">
        quoted prose
      </div>
      <SelectionQuote
        containerRef={containerRef}
        actions={[
          { label: "First action", onInvoke: first },
          { label: "Second action", onInvoke: second },
        ]}
      />
    </div>,
  );
  const messageNode = screen.getByTestId("message-node").firstChild as Text;
  installFakeSelection({ anchorNode: messageNode });
  act(() => {
    containerRef.current?.dispatchEvent(new Event("pointerup", { bubbles: true }));
  });

  fireEvent.click(screen.getByRole("button", { name: "Second action" }));

  expect(first).not.toHaveBeenCalled();
  expect(second).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({ text: "quoted prose", html: "quoted prose", markdown: "quoted prose" }),
  );
});

test("captures rendered markdown formats for the selected range", () => {
  const onInvoke = vi.fn();
  const containerRef = createRef<HTMLDivElement>();
  render(
    <div ref={containerRef} data-testid="transcript-container">
      <div data-view-anchor-message="true">
        <p data-testid="message-node">
          Hello <strong>bold</strong>
        </p>
      </div>
      <SelectionQuote containerRef={containerRef} actions={[{ label: "Custom action", onInvoke }]} />
    </div>,
  );
  const bold = screen.getByTestId("message-node").querySelector("strong")?.firstChild;
  if (!bold) throw new Error("fixture has no bold text");
  const range = document.createRange();
  range.setStart(bold, 0);
  range.setEnd(bold, 4);
  Object.defineProperty(range, "getBoundingClientRect", { value: () => fakeRect() });
  vi.spyOn(window, "getSelection").mockReturnValue({
    isCollapsed: false,
    rangeCount: 1,
    toString: () => "bold",
    getRangeAt: () => range,
  } as unknown as Selection);

  act(() => {
    containerRef.current?.dispatchEvent(new Event("pointerup", { bubbles: true }));
  });
  fireEvent.click(screen.getByRole("button", { name: "Custom action" }));

  expect(onInvoke).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({ text: "bold", html: "<p><strong>bold</strong></p>", markdown: "**bold**" }),
  );
});

test("pressing Escape dismisses the bar", () => {
  const { messageNode, containerRef } = renderHarness(() => {});
  installFakeSelection({ anchorNode: messageNode });
  act(() => {
    containerRef.current?.dispatchEvent(new Event("pointerup", { bubbles: true }));
  });
  expect(screen.getByRole("toolbar", { name: "Selection actions" })).toBeTruthy();

  fireEvent.keyDown(document, { key: "Escape" });

  expect(screen.queryByRole("toolbar", { name: "Selection actions" })).toBeNull();
});

test("dismissing the bar claims the Escape, so later listeners (the activity sidebar) stand down", () => {
  // The app-wide claim contract: a surface that consumes Esc preventDefaults
  // it (Menu/Popover/OverlayPanel's precedent), and the sidebar's window-
  // level listener reads defaultPrevented and stands. Without the claim one
  // Esc dismisses both surfaces.
  const { messageNode, containerRef } = renderHarness(() => {});
  installFakeSelection({ anchorNode: messageNode });
  act(() => {
    containerRef.current?.dispatchEvent(new Event("pointerup", { bubbles: true }));
  });
  // fireEvent returns false when the event was preventDefaulted.
  expect(fireEvent.keyDown(document, { key: "Escape" })).toBe(false);
  expect(screen.queryByRole("toolbar", { name: "Selection actions" })).toBeNull();
});

test("with nothing captured, Escape is not claimed", () => {
  renderHarness(() => {});
  expect(fireEvent.keyDown(document, { key: "Escape" })).toBe(true);
});

test("scrolling dismisses a visible bar - it is position:fixed and does not track the selection", () => {
  const { messageNode, containerRef } = renderHarness(() => {});
  installFakeSelection({ anchorNode: messageNode });
  act(() => {
    containerRef.current?.dispatchEvent(new Event("pointerup", { bubbles: true }));
  });
  expect(screen.getByRole("toolbar", { name: "Selection actions" })).toBeTruthy();

  act(() => {
    document.dispatchEvent(new Event("scroll", { bubbles: true }));
  });

  expect(screen.queryByRole("toolbar", { name: "Selection actions" })).toBeNull();
});

test("Mod+' invokes the first action directly with the captured selection, then clears the bar", () => {
  const onInvoke = vi.fn();
  const { messageNode, containerRef } = renderHarness(onInvoke);
  installFakeSelection({ anchorNode: messageNode });
  act(() => {
    containerRef.current?.dispatchEvent(new Event("pointerup", { bubbles: true }));
  });
  expect(screen.getByRole("toolbar", { name: "Selection actions" })).toBeTruthy();

  fireEvent.keyDown(document, { key: "'", metaKey: true });

  expect(onInvoke).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({ text: "quoted prose", html: "quoted prose", markdown: "quoted prose" }),
  );
  expect(screen.queryByRole("toolbar", { name: "Selection actions" })).toBeNull();
});

test("Mod+' with ctrlKey also invokes the first action", () => {
  const onInvoke = vi.fn();
  const { messageNode, containerRef } = renderHarness(onInvoke);
  installFakeSelection({ anchorNode: messageNode });
  act(() => {
    containerRef.current?.dispatchEvent(new Event("pointerup", { bubbles: true }));
  });

  fireEvent.keyDown(document, { key: "'", ctrlKey: true });

  expect(onInvoke).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({ text: "quoted prose", html: "quoted prose", markdown: "quoted prose" }),
  );
});

test("Mod+' does nothing when there is no captured selection", () => {
  const onInvoke = vi.fn();
  renderHarness(onInvoke);
  installFakeSelection(null);

  fireEvent.keyDown(document, { key: "'", metaKey: true });

  expect(onInvoke).not.toHaveBeenCalled();
});

test("Mod+' with altKey set is ignored (AltGr types a literal ' on some layouts)", () => {
  const onInvoke = vi.fn();
  const { messageNode, containerRef } = renderHarness(onInvoke);
  installFakeSelection({ anchorNode: messageNode });
  act(() => {
    containerRef.current?.dispatchEvent(new Event("pointerup", { bubbles: true }));
  });

  // AltGr is reported by browsers as ctrlKey+altKey both true.
  fireEvent.keyDown(document, { key: "'", ctrlKey: true, altKey: true });

  expect(onInvoke).not.toHaveBeenCalled();
  expect(screen.getByRole("toolbar", { name: "Selection actions" })).toBeTruthy();
});

test("Mod+' is ignored once another handler has already called preventDefault on the keydown", () => {
  const onInvoke = vi.fn();
  const { messageNode, containerRef } = renderHarness(onInvoke);
  installFakeSelection({ anchorNode: messageNode });
  act(() => {
    containerRef.current?.dispatchEvent(new Event("pointerup", { bubbles: true }));
  });
  const preventIt = (event: globalThis.KeyboardEvent) => event.preventDefault();
  document.addEventListener("keydown", preventIt, true);

  try {
    fireEvent.keyDown(document, { key: "'", metaKey: true });
  } finally {
    document.removeEventListener("keydown", preventIt, true);
  }

  expect(onInvoke).not.toHaveBeenCalled();
});

// BLOCKER fix: onInvoke used to run INSIDE the setSelection updater
// function, which React calls twice under StrictMode - see SelectionQuote.
// tsx's own comment on this fix. Rendering under React.StrictMode and
// confirming exactly one invocation (not two) is the regression test for
// that double-insert bug.
test("Mod+' invokes the action exactly once under React.StrictMode (no impure double-invoke)", async () => {
  const { StrictMode } = await import("react");
  const onInvoke = vi.fn();
  const containerRef = createRef<HTMLDivElement>();
  render(
    <StrictMode>
      <div ref={containerRef} data-testid="transcript-container">
        <div data-view-anchor-message="true" data-testid="message-node">
          quoted prose
        </div>
        <SelectionQuote
          containerRef={containerRef}
          actions={[{ label: "Quote in reply", keyboardShortcut: true, onInvoke }]}
        />
      </div>
    </StrictMode>,
  );
  const messageNode = screen.getByTestId("message-node").firstChild as Text;
  installFakeSelection({ anchorNode: messageNode });
  act(() => {
    containerRef.current?.dispatchEvent(new Event("pointerup", { bubbles: true }));
  });
  expect(screen.getByRole("toolbar", { name: "Selection actions" })).toBeTruthy();

  fireEvent.keyDown(document, { key: "'", metaKey: true });

  expect(onInvoke).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({ text: "quoted prose", html: "quoted prose", markdown: "quoted prose" }),
  );
});

test('plain "\'" with no modifier is not treated as the quote chord', () => {
  const onInvoke = vi.fn();
  const { messageNode, containerRef } = renderHarness(onInvoke);
  installFakeSelection({ anchorNode: messageNode });
  act(() => {
    containerRef.current?.dispatchEvent(new Event("pointerup", { bubbles: true }));
  });

  fireEvent.keyDown(document, { key: "'" });

  expect(onInvoke).not.toHaveBeenCalled();
  expect(screen.getByRole("toolbar", { name: "Selection actions" })).toBeTruthy();
});

test("mousedown on the bar is prevented, so clicking its action never collapses the live text selection first", () => {
  const { messageNode, containerRef } = renderHarness(() => {});
  installFakeSelection({ anchorNode: messageNode });
  act(() => {
    containerRef.current?.dispatchEvent(new Event("pointerup", { bubbles: true }));
  });

  const event = fireEvent.mouseDown(screen.getByRole("toolbar", { name: "Selection actions" }));
  expect(event).toBe(false); // fireEvent returns false when preventDefault() was called
});

// Multi-pane workspaces mount one SelectionQuote per session pane
// (Session.tsx), and each instance registers the selection.quote action.
// These two tests pin the multi-instance contract against the two ways a
// shared registry can break it: the LAST-registered instance clobbering the
// one holding the selection, and an instance's unmount deadening the chord
// for every remaining instance.
function renderInstance(label: string, onInvoke: (selection: SelectionFormats) => void) {
  const containerRef = createRef<HTMLDivElement>();
  const rendered = render(
    <div ref={containerRef} data-testid={`${label}-container`}>
      <div data-view-anchor-message="true" data-testid={`${label}-message`}>
        quoted prose
      </div>
      <SelectionQuote
        containerRef={containerRef}
        actions={[{ label: "Quote in reply", keyboardShortcut: true, onInvoke }]}
      />
    </div>,
  );
  return {
    containerRef,
    unmount: rendered.unmount,
    messageNode: screen.getByTestId(`${label}-message`).firstChild as Text,
  };
}

test("two mounted instances: the one holding the selection handles Mod+', not the last-registered", () => {
  const onInvokeA = vi.fn();
  const onInvokeB = vi.fn();
  const a = renderInstance("a", onInvokeA);
  renderInstance("b", onInvokeB);
  installFakeSelection({ anchorNode: a.messageNode });
  act(() => {
    a.containerRef.current?.dispatchEvent(new Event("pointerup", { bubbles: true }));
  });

  fireEvent.keyDown(document, { key: "'", metaKey: true });

  expect(onInvokeA).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({ text: "quoted prose", html: "quoted prose", markdown: "quoted prose" }),
  );
  expect(onInvokeB).not.toHaveBeenCalled();
});

test("unmounting the last-registered instance does not deaden Mod+' for the remaining ones", () => {
  const onInvokeA = vi.fn();
  const onInvokeB = vi.fn();
  const a = renderInstance("a", onInvokeA);
  const b = renderInstance("b", onInvokeB);
  b.unmount();
  installFakeSelection({ anchorNode: a.messageNode });
  act(() => {
    a.containerRef.current?.dispatchEvent(new Event("pointerup", { bubbles: true }));
  });

  fireEvent.keyDown(document, { key: "'", metaKey: true });

  expect(onInvokeA).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({ text: "quoted prose", html: "quoted prose", markdown: "quoted prose" }),
  );
});

test("Mod+' does nothing when no action claims the keyboard shortcut", () => {
  const onInvoke = vi.fn();
  const containerRef = createRef<HTMLDivElement>();
  render(
    <div ref={containerRef} data-testid="transcript-container">
      <div data-view-anchor-message="true" data-testid="message-node">
        quoted prose
      </div>
      <SelectionQuote containerRef={containerRef} actions={[{ label: "Copy", onInvoke }]} />
    </div>,
  );
  const messageNode = screen.getByTestId("message-node").firstChild as Text;
  installFakeSelection({ anchorNode: messageNode });
  act(() => {
    containerRef.current?.dispatchEvent(new Event("pointerup", { bubbles: true }));
  });

  fireEvent.keyDown(document, { key: "'", metaKey: true });

  expect(onInvoke).not.toHaveBeenCalled();
  expect(screen.getByRole("toolbar", { name: "Selection actions" })).toBeTruthy();
});

test("captures all selected ranges in the message in document order", () => {
  const onInvoke = vi.fn();
  const containerRef = createRef<HTMLDivElement>();
  render(
    <div ref={containerRef} data-testid="transcript-container">
      <div data-view-anchor-message="true">
        <p data-testid="first">
          first <strong>bold</strong>
        </p>
        <p data-testid="second">
          <em>italic</em> last
        </p>
      </div>
      <SelectionQuote containerRef={containerRef} actions={[{ label: "Copy", onInvoke }]} />
    </div>,
  );
  const bold = screen.getByTestId("first").querySelector("strong")?.firstChild;
  const italic = screen.getByTestId("second").querySelector("em")?.firstChild;
  if (!bold || !italic) throw new Error("fixture has no selected inline text");
  const makeRange = (node: Text, offset: number) => {
    const range = document.createRange();
    range.setStart(node, 0);
    range.setEnd(node, offset);
    Object.defineProperty(range, "getBoundingClientRect", { value: () => fakeRect() });
    return range;
  };
  const first = makeRange(bold as Text, 4);
  const second = makeRange(italic as Text, 6);
  vi.spyOn(window, "getSelection").mockReturnValue({
    isCollapsed: false,
    rangeCount: 2,
    toString: () => "bold italic",
    getRangeAt: (index: number) => (index === 0 ? second : first),
  } as unknown as Selection);

  act(() => {
    containerRef.current?.dispatchEvent(new Event("pointerup", { bubbles: true }));
  });
  fireEvent.click(screen.getByRole("button", { name: "Copy" }));

  expect(onInvoke).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({
      text: "bold\nitalic",
      browserText: "bold italic",
      html: "<p><strong>bold</strong></p>\n<p><em>italic</em></p>",
      markdown: "**bold**\n\n*italic*",
    }),
  );
});

test("captures selected ranges across separate messages", () => {
  const onInvoke = vi.fn();
  const containerRef = createRef<HTMLDivElement>();
  render(
    <div ref={containerRef} data-testid="transcript-container">
      <div data-view-anchor-message="true" data-testid="message-one">
        <p>
          first <strong>bold</strong>
        </p>
      </div>
      <div data-view-anchor-message="true" data-testid="message-two">
        <p>
          <em>italic</em> last
        </p>
      </div>
      <SelectionQuote containerRef={containerRef} actions={[{ label: "Copy", onInvoke }]} />
    </div>,
  );
  const bold = screen.getByTestId("message-one").querySelector("strong")?.firstChild;
  const italic = screen.getByTestId("message-two").querySelector("em")?.firstChild;
  if (!bold || !italic) throw new Error("fixture has no selected inline text");
  const makeRange = (node: Text, offset: number) => {
    const range = document.createRange();
    range.setStart(node, 0);
    range.setEnd(node, offset);
    Object.defineProperty(range, "getBoundingClientRect", { value: () => fakeRect() });
    return range;
  };
  const first = makeRange(bold as Text, 4);
  const second = makeRange(italic as Text, 6);
  vi.spyOn(window, "getSelection").mockReturnValue({
    isCollapsed: false,
    rangeCount: 2,
    toString: () => "bold italic",
    getRangeAt: (index: number) => (index === 0 ? first : second),
  } as unknown as Selection);

  act(() => {
    containerRef.current?.dispatchEvent(new Event("pointerup", { bubbles: true }));
  });
  fireEvent.click(screen.getByRole("button", { name: "Copy" }));

  expect(onInvoke).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({
      text: "bold\nitalic",
      html: "<p><strong>bold</strong></p>\n<p><em>italic</em></p>",
      markdown: "**bold**\n\n*italic*",
    }),
  );
});

test("offers copy for one continuous range spanning separate messages and excludes chrome", () => {
  const onInvoke = vi.fn();
  const containerRef = createRef<HTMLDivElement>();
  render(
    <div ref={containerRef} data-testid="transcript-container">
      <div data-view-anchor-message="true">
        <p>first</p>
      </div>
      <div data-view-anchor-message="false">CHROME</div>
      <div data-view-anchor-message="true">
        <p>second</p>
      </div>
      <SelectionQuote containerRef={containerRef} actions={[{ label: "Copy", onInvoke }]} />
    </div>,
  );
  const first = screen.getByText("first").firstChild;
  const second = screen.getByText("second").firstChild;
  if (!first || !second) throw new Error("fixture has no message text");
  const range = document.createRange();
  range.setStart(first, 0);
  range.setEnd(second, 6);
  Object.defineProperty(range, "getBoundingClientRect", { value: () => fakeRect() });
  vi.spyOn(window, "getSelection").mockReturnValue({
    isCollapsed: false,
    rangeCount: 1,
    toString: () => "first CHROME second",
    getRangeAt: () => range,
  } as unknown as Selection);

  act(() => {
    containerRef.current?.dispatchEvent(new Event("pointerup", { bubbles: true }));
  });
  fireEvent.click(screen.getByRole("button", { name: "Copy" }));

  expect(onInvoke).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({
      text: "first\nsecond",
      html: "<p>first</p>\n<p>second</p>",
      markdown: "first\n\nsecond",
    }),
  );
});

test("filters code-block chrome from clipboard plain text while keeping browser text for quoting", () => {
  const onInvoke = vi.fn();
  const containerRef = createRef<HTMLDivElement>();
  render(
    <div ref={containerRef} data-testid="transcript-container">
      <div data-view-anchor-message="true">
        <p data-testid="prose">Intro</p>
        <div data-code-block="">
          <div data-code-header="">
            <span>go</span>
          </div>
          <pre data-code-language="go">
            <code data-testid="code-label">{"func main() {}"}</code>
          </pre>
        </div>
      </div>
      <SelectionQuote containerRef={containerRef} actions={[{ label: "Copy", onInvoke }]} />
    </div>,
  );
  const prose = screen.getByTestId("prose").firstChild;
  const code = screen.getByTestId("code-label").firstChild;
  if (!prose || !code) throw new Error("fixture has no prose and code text");
  const range = withRect(document.createRange());
  range.setStart(prose, 0);
  range.setEnd(code, (code.textContent ?? "").length);
  vi.spyOn(window, "getSelection").mockReturnValue(fakeSelection([range], "Intro\ngo\nfunc main() {}"));

  act(() => {
    containerRef.current?.dispatchEvent(new PointerEvent("pointerup", { bubbles: true }));
  });
  fireEvent.click(screen.getByRole("button", { name: "Copy" }));

  expect(onInvoke).toHaveBeenCalledExactlyOnceWith(
    expect.objectContaining({
      text: "Intro\nfunc main() {}",
      browserText: "Intro\ngo\nfunc main() {}",
    }),
  );
});

test("offers only actions whose filtered payload has content", () => {
  const quote = vi.fn();
  const copy = vi.fn();
  const copyMarkdown = vi.fn();
  const containerRef = createRef<HTMLDivElement>();
  render(
    <div ref={containerRef} data-testid="transcript-container">
      <div data-view-anchor-message="true">
        <div data-code-block="">
          <div data-code-header="" data-testid="code-header">
            <span>go</span>
          </div>
          <pre data-code-language="go">
            <code>{"func main() {}"}</code>
          </pre>
        </div>
      </div>
      <SelectionQuote
        containerRef={containerRef}
        actions={[
          {
            label: "Quote in reply",
            keyboardShortcut: true,
            isAvailable: (selection) => (selection.browserText ?? selection.text).trim() !== "",
            onInvoke: quote,
          },
          {
            label: "Copy",
            isAvailable: (selection) => selection.html !== "" || selection.text !== "",
            onInvoke: copy,
          },
          {
            label: "Copy Markdown",
            isAvailable: (selection) => selection.markdown !== "",
            onInvoke: copyMarkdown,
          },
        ]}
      />
    </div>,
  );
  const label = screen.getByTestId("code-header").querySelector("span")?.firstChild;
  if (!label) throw new Error("fixture has no code language label");
  const range = withRect(document.createRange());
  range.setStart(label, 0);
  range.setEnd(label, 2);
  vi.spyOn(window, "getSelection").mockReturnValue(fakeSelection([range], "go"));

  act(() => {
    containerRef.current?.dispatchEvent(new PointerEvent("pointerup", { bubbles: true }));
  });

  expect(screen.getByRole("button", { name: "Quote in reply" })).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Copy" })).toBeNull();
  expect(screen.queryByRole("button", { name: "Copy Markdown" })).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Quote in reply" }));
  expect(quote).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ text: "", browserText: "go" }));
  expect(copy).not.toHaveBeenCalled();
  expect(copyMarkdown).not.toHaveBeenCalled();
});

test("separates a speaker header from the following reply in cross-message plain text", () => {
  const onInvoke = vi.fn();
  const containerRef = createRef<HTMLDivElement>();
  render(
    <div ref={containerRef} data-testid="transcript-container">
      <div data-view-anchor-message="true">
        <p data-testid="user-message">Question</p>
      </div>
      <div data-view-anchor-message="true">
        <SpeakerHeader name="Agent" meta="10:00" />
        <div data-message-body="">
          <p data-testid="agent-message">Reply text</p>
        </div>
      </div>
      <SelectionQuote containerRef={containerRef} actions={[{ label: "Copy", onInvoke }]} />
    </div>,
  );
  const question = screen.getByTestId("user-message").firstChild;
  const reply = screen.getByTestId("agent-message").firstChild;
  if (!question || !reply) throw new Error("fixture has no message text");
  const range = withRect(document.createRange());
  range.setStart(question, 0);
  range.setEnd(reply, 5);
  vi.spyOn(window, "getSelection").mockReturnValue(fakeSelection([range], "QuestionAgent 10:00Reply"));

  act(() => {
    containerRef.current?.dispatchEvent(new PointerEvent("pointerup", { bubbles: true }));
  });
  fireEvent.click(screen.getByRole("button", { name: "Copy" }));

  expect(onInvoke).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ text: "Question\nAgent 10:00\nReply" }));
});

test.each(["start", "end"] as const)(
  "stays hidden when a selection's %s endpoint is outside the transcript container",
  (outsideEnd) => {
    const { messageNode, containerRef } = renderHarness(() => {});
    const outside = document.createElement("p");
    outside.textContent = "outside";
    if (outsideEnd === "start") {
      document.body.insertBefore(outside, containerRef.current?.parentElement ?? null);
    } else {
      document.body.appendChild(outside);
    }
    const outsideText = outside.firstChild as Text;
    const range = withRect(document.createRange());
    if (outsideEnd === "start") {
      range.setStart(outsideText, 0);
      range.setEnd(messageNode, messageNode.length);
    } else {
      range.setStart(messageNode, 0);
      range.setEnd(outsideText, outsideText.length);
    }
    vi.spyOn(window, "getSelection").mockReturnValue(fakeSelection([range], "outside quoted prose"));
    try {
      act(() => {
        containerRef.current?.dispatchEvent(new PointerEvent("pointerup", { bubbles: true }));
      });
      expect(screen.queryByRole("toolbar", { name: "Selection actions" })).toBeNull();
    } finally {
      outside.remove();
    }
  },
);

test("captures selections from the pane's popout document", () => {
  vi.useFakeTimers();
  const { frame, doc, win } = appendPopout();
  const onInvoke = vi.fn();
  const openerText = document.createElement("p");
  openerText.textContent = "opener selection";
  document.body.appendChild(openerText);
  let view: ReturnType<typeof render> | undefined;
  try {
    const containerRef = createRef<HTMLDivElement>();
    view = render(
      createPortal(
        <div ref={containerRef} data-testid="popout-transcript">
          <div data-view-anchor-message="true">
            <p data-testid="popout-message">quoted prose</p>
          </div>
          <SelectionQuote containerRef={containerRef} ownerDocument={doc} actions={[{ label: "Copy", onInvoke }]} />
        </div>,
        doc.body,
      ),
    );
    const message = doc.querySelector('[data-testid="popout-message"]')?.firstChild;
    if (!message) throw new Error("fixture has no popout message text");
    const openerRange = withRect(document.createRange());
    const openerTextNode = openerText.firstChild as Text;
    openerRange.setStart(openerTextNode, 0);
    openerRange.setEnd(openerTextNode, 6);
    vi.spyOn(window, "getSelection").mockReturnValue(fakeSelection([openerRange], "opener"));
    const popoutRange = withRect(doc.createRange());
    popoutRange.setStart(message, 0);
    popoutRange.setEnd(message, 12);
    vi.spyOn(win, "getSelection").mockReturnValue(fakeSelection([popoutRange], "quoted prose"));

    act(() => {
      doc.dispatchEvent(new win.Event("selectionchange"));
      vi.advanceTimersByTime(150);
    });
    expect(doc.querySelector('[role="toolbar"]')).toBeTruthy();
    const button = doc.querySelector("button");
    if (!button) throw new Error("popout action button did not render");
    act(() => {
      button.dispatchEvent(new win.MouseEvent("click", { bubbles: true }));
    });

    expect(onInvoke).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ text: "quoted prose" }));
  } finally {
    view?.unmount();
    openerText.remove();
    frame.remove();
    vi.useRealTimers();
  }
});

test("Mod+' only accepts an event from the document that owns the capture", () => {
  const { frame, doc, win } = appendPopout();
  const openerOnInvoke = vi.fn();
  const popoutOnInvoke = vi.fn();
  let popoutView: ReturnType<typeof render> | undefined;
  try {
    const openerRef = createRef<HTMLDivElement>();
    render(
      <div ref={openerRef} data-testid="transcript-container">
        <div data-view-anchor-message="true" data-testid="opener-message">
          opener prose
        </div>
        <SelectionQuote
          containerRef={openerRef}
          actions={[{ label: "Quote", keyboardShortcut: true, onInvoke: openerOnInvoke }]}
        />
      </div>,
    );
    const openerText = screen.getByTestId("opener-message").firstChild as Text;
    installFakeSelection({ anchorNode: openerText });
    act(() => openerRef.current?.dispatchEvent(new PointerEvent("pointerup", { bubbles: true })));
    const popoutRef = createRef<HTMLDivElement>();
    popoutView = render(
      createPortal(
        <div ref={popoutRef} data-testid="popout-transcript">
          <div data-view-anchor-message="true" data-testid="popout-message">
            popout prose
          </div>
          <SelectionQuote
            containerRef={popoutRef}
            ownerDocument={doc}
            actions={[{ label: "Quote", keyboardShortcut: true, onInvoke: popoutOnInvoke }]}
          />
        </div>,
        doc.body,
      ),
    );
    const popoutText = doc.querySelector('[data-testid="popout-message"]')?.firstChild;
    if (!popoutText) throw new Error("fixture has no popout message text");
    const popoutRange = withRect(doc.createRange());
    popoutRange.setStart(popoutText, 0);
    popoutRange.setEnd(popoutText, 12);
    vi.spyOn(win, "getSelection").mockReturnValue(fakeSelection([popoutRange], "popout prose"));
    act(() => popoutRef.current?.dispatchEvent(new win.Event("pointerup", { bubbles: true })));

    let captured: KeyboardEvent | null = null;
    const capture = (event: KeyboardEvent) => {
      captured = event;
    };
    doc.addEventListener("keydown", capture);
    act(() => {
      doc.dispatchEvent(new win.KeyboardEvent("keydown", { key: "'", metaKey: true }));
    });
    doc.removeEventListener("keydown", capture);
    if (!captured) throw new Error("fixture captured no keydown event");
    const keyEvent = captured;

    let accepted = false;
    const runners = keybindingsRegistry.getState().actions.get(ACTIONS.selectionQuote) ?? [];
    act(() => {
      for (const run of runners) {
        if (run(keyEvent) !== false) {
          accepted = true;
          break;
        }
      }
    });
    expect(accepted).toBe(true);
    expect(openerOnInvoke).not.toHaveBeenCalled();
    expect(popoutOnInvoke).toHaveBeenCalledExactlyOnceWith(expect.objectContaining({ text: "popout prose" }));
  } finally {
    popoutView?.unmount();
    frame.remove();
  }
});

test("rebinds selection listeners when the pane moves documents", () => {
  const { frame, doc } = appendPopout();
  try {
    const containerRef = createRef<HTMLDivElement>();
    const tree = (ownerDocument: Document) => (
      <div ref={containerRef} data-testid="transcript-container">
        <div data-view-anchor-message="true">quoted prose</div>
        <SelectionQuote containerRef={containerRef} ownerDocument={ownerDocument} actions={[]} />
      </div>
    );
    const view = render(tree(document));
    const add = vi.spyOn(doc, "addEventListener");
    const remove = vi.spyOn(document, "removeEventListener");
    view.rerender(tree(doc));
    const added = add.mock.calls.map(([type]) => type);
    const removed = remove.mock.calls.map(([type]) => type);
    expect(added).toEqual(expect.arrayContaining(["selectionchange", "keydown", "scroll"]));
    expect(removed).toEqual(expect.arrayContaining(["selectionchange", "keydown", "scroll"]));
    view.unmount();
  } finally {
    frame.remove();
  }
});
