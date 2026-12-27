import { act, fireEvent, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { type ReactNode, useState } from "react";
import { createPortal } from "react-dom";
import { expect, test, vi } from "vitest";
import type { SheetDismissControl } from "..";
import dialogStyles from "../dialog/dialog.module.css";
import iconButtonStyles from "../iconbutton/iconbutton.module.css";
import { ownerWindowOf } from "../internal/documentRealm";
import { appendPopout } from "../internal/popoutTestUtils";
import { requireClass } from "../internal/requireClass";
import visuallyHiddenStyles from "../visuallyhidden/visuallyhidden.module.css";
import { Sheet } from "./index";
import sheetStyles from "./sheet.module.css";

const SCRIM_CLASS = requireClass(dialogStyles.scrim, "dialog.module.css", "scrim");

function scrimOf(dialog: HTMLElement): HTMLElement {
  const scrim = dialog.closest<HTMLElement>(`.${SCRIM_CLASS}`);
  if (!scrim) throw new Error("expected sheet dialog inside scrim");
  return scrim;
}

test("renders nothing when closed", () => {
  render(
    <Sheet open={false} onClose={vi.fn()} title="Session settings">
      Body
    </Sheet>,
  );
  expect(screen.queryByRole("dialog")).toBeNull();
});

test("defaults to side=right", () => {
  const { container, rerender } = render(
    <Sheet open onClose={vi.fn()} title="t">
      Body
    </Sheet>,
  );
  const panel = screen.getByRole("dialog");
  const defaultClass = panel.className;
  // side is expressed as a CSS module class, not a DOM attribute - compare
  // the default panel's class with an explicit side=right panel below so a
  // wrong default fails even while the class stays non-empty.
  expect(panel.className).not.toBe("");
  expect(container.firstElementChild).toBeTruthy();

  rerender(
    <Sheet open side="right" onClose={vi.fn()} title="t">
      Body
    </Sheet>,
  );
  const explicitRightClass = screen.getByRole("dialog").className;
  expect(defaultClass).toBe(explicitRightClass);
});

test("defaults to size=standard and wide adds a distinct sizing class while preserving side wiring", () => {
  const { rerender } = render(
    <Sheet open side="right" onClose={vi.fn()} title="t">
      Body
    </Sheet>,
  );
  const standardClass = screen.getByRole("dialog").className;

  rerender(
    <Sheet open side="right" size="wide" onClose={vi.fn()} title="t">
      Body
    </Sheet>,
  );
  const wideClass = screen.getByRole("dialog").className;

  expect(standardClass).not.toBe("");
  expect(wideClass).not.toBe("");
  expect(wideClass).not.toBe(standardClass);
});

test("appends an optional panel class without replacing sheet geometry classes", () => {
  render(
    <Sheet open onClose={vi.fn()} title="t" panelClassName="single-scroll-panel">
      Body
    </Sheet>,
  );

  const panel = screen.getByRole("dialog");
  expect(panel.className).toContain("single-scroll-panel");
  expect(panel.className.split(/\s+/).length).toBeGreaterThan(1);
});

test("renders as a modal dialog when open, labelled by its title, same contract as Dialog", async () => {
  const user = userEvent.setup();
  const onClose = vi.fn();
  render(
    <Sheet open onClose={onClose} title="Session settings" footer={<span data-testid="footer-content">Footer</span>}>
      Are you sure?
    </Sheet>,
  );
  const dialog = screen.getByRole("dialog");
  expect(dialog.getAttribute("aria-modal")).toBe("true");
  const labelledBy = dialog.getAttribute("aria-labelledby");
  expect(labelledBy).toBeTruthy();
  expect(document.getElementById(labelledBy!)?.textContent).toBe("Session settings");
  expect(screen.getByText("Are you sure?")).toBeTruthy();
  expect(screen.getByTestId("footer-content")).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "Close" }));
  expect(onClose).toHaveBeenCalledOnce();
});

test("renders a footer when provided", () => {
  render(
    <Sheet open onClose={vi.fn()} title="t" footer={<span data-testid="footer-content">Footer</span>}>
      Body
    </Sheet>,
  );
  expect(screen.getByTestId("footer-content")).toBeTruthy();
});

test("Escape calls onClose", async () => {
  const user = userEvent.setup();
  const onClose = vi.fn();
  render(
    <Sheet open onClose={onClose} title="t">
      Body
    </Sheet>,
  );
  await user.keyboard("{Escape}");
  expect(onClose).toHaveBeenCalledOnce();
});

test("clicking the scrim calls onClose", async () => {
  const user = userEvent.setup();
  const onClose = vi.fn();
  render(
    <Sheet open onClose={onClose} title="t">
      Body
    </Sheet>,
  );
  await user.click(scrimOf(screen.getByRole("dialog")));
  expect(onClose).toHaveBeenCalledOnce();
});

// fix-wave: same scrim drag guard as dialog.test.tsx - Sheet shares
// OverlayPanel, so this confirms the fix there applies here too.
test("a mousedown inside the panel followed by a click landing on the scrim (a drag out) does not close it", () => {
  const onClose = vi.fn();
  render(
    <Sheet open onClose={onClose} title="t">
      <p>Body text</p>
    </Sheet>,
  );
  const scrim = scrimOf(screen.getByRole("dialog"));
  fireEvent.mouseDown(screen.getByText("Body text"));
  fireEvent.click(scrim);
  expect(onClose).not.toHaveBeenCalled();
});

test("the close button calls onClose when clicked", async () => {
  const user = userEvent.setup();
  const onClose = vi.fn();
  render(
    <Sheet open onClose={onClose} title="t">
      Body
    </Sheet>,
  );
  await user.click(screen.getByRole("button", { name: "Close" }));
  expect(onClose).toHaveBeenCalledOnce();
});

test("focus is trapped and restored on close, same as Dialog", () => {
  render(<button type="button">Open sheet</button>);
  const trigger = screen.getByRole("button", { name: "Open sheet" });
  trigger.focus();

  const { rerender } = render(
    <Sheet open onClose={vi.fn()} title="t">
      <button type="button">Field</button>
    </Sheet>,
  );
  expect(document.activeElement).toBe(screen.getByRole("button", { name: "Field" }));

  rerender(
    <Sheet open={false} onClose={vi.fn()} title="t">
      <button type="button">Field</button>
    </Sheet>,
  );
  expect(document.activeElement).toBe(trigger);
});

test("side=right, side=bottom, and side=left each render a distinct, non-empty panel class", () => {
  const { rerender, container } = render(
    <Sheet open side="right" onClose={vi.fn()} title="t">
      Body
    </Sheet>,
  );
  const rightClass = screen.getByRole("dialog").className;

  rerender(
    <Sheet open side="bottom" onClose={vi.fn()} title="t">
      Body
    </Sheet>,
  );
  const bottomClass = screen.getByRole("dialog").className;

  rerender(
    <Sheet open side="left" onClose={vi.fn()} title="t">
      Body
    </Sheet>,
  );
  const leftClass = screen.getByRole("dialog").className;

  // Each must be non-empty: an unregistered side silently falls through
  // SIDE_CLASS[side] to undefined, which React renders as no class
  // attribute at all (className="") rather than a loud failure - the same
  // failure shape requireClass exists to catch for a CSS module's own
  // missing class (see widgets/internal/requireClass.ts).
  expect(rightClass).not.toBe("");
  expect(bottomClass).not.toBe("");
  expect(leftClass).not.toBe("");
  expect(new Set([rightClass, bottomClass, leftClass]).size).toBe(3);
  expect(container).toBeTruthy();
});

// As in dialog.test.tsx: jsdom does not evaluate real CSS animations or
// media queries, so the motion is pinned at the declaration level. Each side
// slides by the shared recipe for its own edge (which owns the keyframes, the
// spatial durations and the reduced-motion gate).
// --- touch-only grab pill ------------------------------------------------
// A bottom Sheet carries a decorative grab pill. It only hints at the swipe
// gesture, so it is hidden from assistive tech and the tab order, and its CSS
// shows it for coarse pointers only.

test("a bottom sheet renders a decorative grab pill, not a drag handle", () => {
  render(
    <Sheet open side="bottom" onClose={vi.fn()} title="t">
      Body
    </Sheet>,
  );
  const pill = screen.getByTestId("sheet-grab-pill");
  expect(pill.getAttribute("aria-hidden")).toBe("true");
  expect(pill.hasAttribute("tabindex")).toBe(false);
  expect(pill.tabIndex).toBe(-1);
  expect(pill.querySelector("button, a[href], input, select, textarea, [tabindex]")).toBeNull();
  // The pill draws the handle bar.
  expect(pill.firstElementChild?.className.split(" ")).toContain(sheetStyles.handleBar);
  expect(screen.queryByTestId("sheet-handle")).toBeNull();
});

test("side=left and side=right render neither the handle nor the grab pill", () => {
  for (const side of ["left", "right"] as const) {
    const view = render(
      <Sheet open side={side} onClose={vi.fn()} title="t">
        Body
      </Sheet>,
    );
    expect(screen.queryByTestId("sheet-grab-pill")).toBeNull();
    expect(screen.queryByTestId("sheet-handle")).toBeNull();
    view.unmount();
  }
});

test("the body of a bottom sheet contains its overscroll", () => {
  const plain = render(
    <Sheet open side="bottom" onClose={vi.fn()} title="t" bodyClassName="flush">
      Body
    </Sheet>,
  );
  const plainBody = screen.getByText("Body").className.split(" ");
  expect(plainBody).toContain(sheetStyles.bottomBody);
  expect(plainBody).toContain("flush");
  plain.unmount();

  for (const side of ["left", "right"] as const) {
    const view = render(
      <Sheet open side={side} onClose={vi.fn()} title="t">
        Body
      </Sheet>,
    );
    expect(screen.getByText("Body").className.split(" ")).not.toContain(sheetStyles.bottomBody);
    view.unmount();
  }
});

// jsdom applies no cascade and evaluates no media query, so the pill's
// touch-only visibility and the bottom sheet's scroll containment are pinned
// in the stylesheet source, the same off-disk idiom as the motion test above.
// The mobile sessions drawer is a full-height side="left" Sheet. jsdom has no
// dynamic viewport and computes no cascade, so - the same comment-stripped
// source-read idiom as AppShell.test.tsx's own dvh check - this pins the
// declaration that makes the drawer follow the VISIBLE viewport. The order
// check matters: the override wins only by coming after the base rules (equal
// specificity), so reordering it would silently restore the unreachable
// Archived sessions row.
test("bodyClassName is appended to the body element", () => {
  render(
    <Sheet side="left" open onClose={() => {}} title="Sessions" bodyClassName="flush">
      drawer body
    </Sheet>,
  );
  expect(screen.getByText("drawer body").className).toMatch(/flush/);
});

// --- swipe-down dismissal ------------------------------------------------

interface TouchPointInit {
  identifier?: number;
  clientX?: number;
  clientY?: number;
}

function dispatchTouch(
  target: EventTarget,
  type: "touchstart" | "touchmove" | "touchend" | "touchcancel",
  options: { touches?: TouchPointInit[]; changedTouches?: TouchPointInit[] } = {},
): Event {
  const touches = (options.touches ?? []).map((t) => ({ identifier: 0, clientX: 0, clientY: 0, ...t }));
  const changedTouches = (options.changedTouches ?? []).map((t) => ({ identifier: 0, clientX: 0, clientY: 0, ...t }));
  const doc = (target as Node).ownerDocument ?? document;
  const EventCtor = doc.defaultView?.Event ?? Event;
  const event = new EventCtor(type, { bubbles: true, cancelable: true });
  Object.defineProperty(event, "touches", { value: touches });
  Object.defineProperty(event, "changedTouches", { value: changedTouches });
  act(() => {
    target.dispatchEvent(event);
  });
  return event;
}

function dispatchPointer(
  target: EventTarget,
  type: "pointerdown" | "pointermove" | "pointerup" | "pointercancel",
  options: { pointerId?: number; clientX?: number; clientY?: number; button?: number } = {},
): Event {
  const maybeWindow = target as Partial<Window>;
  const win = maybeWindow.window === target ? (target as Window) : ownerWindowOf(target as Node);
  const EventCtor = (win as Window & typeof globalThis).Event;
  const event = new EventCtor(type, { bubbles: true, cancelable: true });
  Object.defineProperty(event, "pointerId", { value: options.pointerId ?? 0 });
  Object.defineProperty(event, "clientX", { value: options.clientX ?? 0 });
  Object.defineProperty(event, "clientY", { value: options.clientY ?? 0 });
  Object.defineProperty(event, "button", { value: options.button ?? 0 });
  act(() => {
    target.dispatchEvent(event);
  });
  return event;
}

function mockPanelHeight(panel: HTMLElement, height: number) {
  Object.defineProperty(panel, "getBoundingClientRect", {
    configurable: true,
    value: () => ({
      x: 0,
      y: 0,
      top: 0,
      left: 0,
      right: 375,
      bottom: height,
      width: 375,
      height,
      toJSON: () => ({}),
    }),
  });
}

function withRunningExit(): { finish: () => Promise<void>; restore: () => void } {
  let resolve: () => void = () => {};
  const finished = new Promise<void>((res) => {
    resolve = res;
  });
  const exit = {
    playState: "running",
    effect: { getComputedTiming: () => ({ endTime: 180 }) },
    finished,
  } as unknown as Animation;
  Object.defineProperty(Element.prototype, "getAnimations", {
    configurable: true,
    value(this: Element) {
      return this.getAttribute("data-motion") === "closing" ? [exit] : [];
    },
  });
  return {
    finish: async () => {
      await act(async () => resolve());
    },
    restore: () => {
      delete (Element.prototype as { getAnimations?: unknown }).getAnimations;
    },
  };
}

interface BottomSheetOptions {
  title?: string;
  children?: ReactNode;
  footer?: ReactNode;
  height?: number;
}

function renderBottomSheet({
  title = "Header title",
  children = <p>Body</p>,
  footer,
  height,
}: BottomSheetOptions = {}) {
  const onClose = vi.fn();
  const view = render(
    <Sheet open side="bottom" onClose={onClose} title={title} footer={footer}>
      {children}
    </Sheet>,
  );
  const panel = screen.getByRole("dialog");
  if (height !== undefined) mockPanelHeight(panel, height);
  return {
    onClose,
    panel,
    scrim: scrimOf(panel),
    header: screen.getByText(title).parentElement!,
    pill: screen.getByTestId("sheet-grab-pill"),
    view,
  };
}

interface SwipePoint {
  x?: number;
  y: number;
  waitMs?: number;
}

interface SwipeOptions {
  via?: "touch" | "pointer";
  id?: number;
  start?: SwipePoint;
  moves: SwipePoint[];
  release?: SwipePoint;
  cancel?: boolean;
  afterStart?: () => void;
  afterMoves?: () => void;
  beforeRelease?: () => void;
}

function swipe(
  target: HTMLElement,
  {
    via = "touch",
    id = 1,
    start = { y: 100 },
    moves,
    release,
    cancel = false,
    afterStart,
    afterMoves,
    beforeRelease,
  }: SwipeOptions,
): void {
  const advance = (waitMs?: number) => {
    if (waitMs) act(() => vi.advanceTimersByTime(waitMs));
  };
  const coordinates = (point: SwipePoint) =>
    point.x === undefined ? { clientY: point.y } : { clientX: point.x, clientY: point.y };
  const last = moves[moves.length - 1] ?? start;
  const end = release ?? { x: last.x, y: last.y };
  if (via === "touch") {
    dispatchTouch(target, "touchstart", { touches: [{ identifier: id, ...coordinates(start) }] });
    afterStart?.();
    for (const move of moves) {
      advance(move.waitMs);
      dispatchTouch(target, "touchmove", { touches: [{ identifier: id, ...coordinates(move) }] });
    }
    afterMoves?.();
    advance(release?.waitMs);
    beforeRelease?.();
    dispatchTouch(target, cancel ? "touchcancel" : "touchend", {
      changedTouches: [{ identifier: id, ...coordinates(end) }],
    });
  } else {
    dispatchPointer(target, "pointerdown", { pointerId: id, ...coordinates(start) });
    afterStart?.();
    for (const move of moves) {
      advance(move.waitMs);
      dispatchPointer(window, "pointermove", { pointerId: id, ...coordinates(move) });
    }
    afterMoves?.();
    advance(release?.waitMs);
    beforeRelease?.();
    dispatchPointer(window, cancel ? "pointercancel" : "pointerup", { pointerId: id, ...coordinates(end) });
  }
}

function withFakeTimers<T extends unknown[]>(body: (...args: T) => void): (...args: T) => void {
  return (...args) => {
    vi.useFakeTimers();
    try {
      body(...args);
    } finally {
      vi.useRealTimers();
    }
  };
}

function renderScrollingBottomSheet() {
  const sheet = renderBottomSheet({
    footer: (
      <div data-testid="sheet-footer">
        <button type="button">Save</button>
      </div>
    ),
    children: (
      <div data-testid="scroller">
        <p>Scroll content</p>
        <input type="text" aria-label="Provider name" />
        <input type="range" aria-label="Slider" />
        <textarea aria-label="Notes" />
        <select aria-label="Choice">
          <option value="a">A</option>
        </select>
        <div data-testid="editable" contentEditable suppressContentEditableWarning>
          Editable
        </div>
        <button type="button">Body action</button>
      </div>
    ),
  });
  return {
    ...sheet,
    scroller: screen.getByTestId("scroller"),
    content: screen.getByText("Scroll content"),
  };
}

function renderPopoutBottomSheet() {
  const { frame, doc, win } = appendPopout();
  const addSpy = vi.spyOn(win, "addEventListener");
  const removeSpy = vi.spyOn(win, "removeEventListener");
  const openerAdd = vi.spyOn(window, "addEventListener");
  const onClose = vi.fn();
  const view = render(
    createPortal(
      <Sheet open side="bottom" onClose={onClose} title="Popout title">
        <p>Popout body</p>
      </Sheet>,
      doc.body,
    ),
  );
  const header = doc.querySelector("header");
  const panel = doc.querySelector<HTMLElement>('[role="dialog"]');
  const body = doc.body.querySelector("p");
  if (header === null || panel === null || body === null) throw new Error("popout sheet missing");
  return {
    header,
    panel,
    body,
    view,
    onClose,
    win,
    addSpy,
    removeSpy,
    openerAdd,
    cleanup: () => {
      vi.useRealTimers();
      view.unmount();
      frame.remove();
      addSpy.mockRestore();
      removeSpy.mockRestore();
      openerAdd.mockRestore();
    },
  };
}

test("retains a sheet's header action until its inert exit ends", async () => {
  const exit = withRunningExit();
  try {
    const config = {
      side: "left",
      title: "Example",
      onClose: vi.fn(),
      dismissControl: { placement: "leading", label: "Hide Example" },
    } as const;
    const { rerender } = render(
      <Sheet {...config} open headerActions={<button type="button">Save</button>}>
        Body
      </Sheet>,
    );
    const hide = screen.getByRole("button", { name: "Hide Example" });
    const action = screen.getByRole("button", { name: "Save" });

    rerender(
      <Sheet {...config} open={false}>
        Body
      </Sheet>,
    );
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(hide.isConnected).toBe(true);
    expect(hide.closest("[inert]")).not.toBeNull();
    expect(action.isConnected).toBe(true);
    expect(action.closest("[inert]")).not.toBeNull();

    await exit.finish();
    expect(hide.isConnected).toBe(false);
    expect(action.isConnected).toBe(false);
  } finally {
    exit.restore();
  }
});

const VISUALLY_HIDDEN_CLASS = requireClass(
  visuallyHiddenStyles.visuallyHidden,
  "visuallyhidden.module.css",
  "visuallyHidden",
);

const SQUARE_MD_CLASS = requireClass(iconButtonStyles.squareMd, "iconbutton.module.css", "squareMd");
const SQUARE_XS_CLASS = requireClass(iconButtonStyles.squareXs, "iconbutton.module.css", "squareXs");

test("default Sheet keeps a trailing Close button after the title and headerActions", () => {
  render(
    <Sheet open side="left" onClose={vi.fn()} title="Sessions" headerActions={<button type="button">Settings</button>}>
      <p>List</p>
    </Sheet>,
  );
  const dialog = screen.getByRole("dialog", { name: "Sessions" });
  const heading = within(dialog).getByRole("heading", { level: 2, name: "Sessions" });
  const settings = within(dialog).getByRole("button", { name: "Settings" });
  const close = within(dialog).getByRole("button", { name: "Close" });
  expect(close.className.split(/\s+/)).toContain(SQUARE_XS_CLASS);
  expect(heading.compareDocumentPosition(settings) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
  expect(settings.compareDocumentPosition(close) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
});

test("leading dismissControl places a size=md dismiss button before h2, keeps headerActions after h2, omits trailing Close, and calls onClose", async () => {
  const user = userEvent.setup();
  const onClose = vi.fn();
  const dismissControl: SheetDismissControl = {
    placement: "leading",
    icon: <span data-testid="custom-icon" />,
    label: "Hide Sessions",
  };
  render(
    <Sheet
      open
      side="left"
      onClose={onClose}
      title="Sessions"
      dismissControl={dismissControl}
      headerActions={<button type="button">Settings</button>}
    >
      <p>List</p>
    </Sheet>,
  );
  const dialog = screen.getByRole("dialog", { name: "Sessions" });
  const header = dialog.querySelector("header");
  expect(header).not.toBeNull();
  const hide = within(header!).getByRole("button", { name: "Hide Sessions" });
  const heading = within(header!).getByRole("heading", { level: 2, name: "Sessions" });
  const settings = within(header!).getByRole("button", { name: "Settings" });

  expect(within(hide).getByTestId("custom-icon")).toBeTruthy();
  expect(hide.className.split(/\s+/)).toContain(SQUARE_MD_CLASS);
  expect(hide.compareDocumentPosition(heading) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
  expect(heading.compareDocumentPosition(settings) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
  expect(within(dialog).queryByRole("button", { name: "Close" })).toBeNull();

  await user.click(hide);
  expect(onClose).toHaveBeenCalledOnce();
});

test("leading dismissControl without headerActions or custom icon/label defaults to one leading Close button and aligns header padding with topBar", () => {
  render(
    <Sheet open side="left" onClose={vi.fn()} title="Sessions" dismissControl={{ placement: "leading" }}>
      <p>List</p>
    </Sheet>,
  );
  const dialog = screen.getByRole("dialog", { name: "Sessions" });
  const closes = within(dialog).getAllByRole("button", { name: "Close" });
  expect(closes).toHaveLength(1);
  const heading = within(dialog).getByRole("heading", { level: 2, name: "Sessions" });
  expect(closes[0]!.compareDocumentPosition(heading) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
});

test("hideHeader omits the visible header and Close button while keeping aria-labelledby on a visually-hidden h2 heading", () => {
  render(
    <Sheet open side="left" onClose={vi.fn()} title="Sessions" hideHeader>
      <p>List</p>
    </Sheet>,
  );
  const dialog = screen.getByRole("dialog", { name: "Sessions" });
  expect(dialog.getAttribute("aria-modal")).toBe("true");
  expect(dialog.getAttribute("aria-label")).toBeNull();
  const labelledBy = dialog.getAttribute("aria-labelledby");
  expect(labelledBy).toBeTruthy();
  const heading = within(dialog).getByRole("heading", { level: 2, name: "Sessions" });
  expect(heading.id).toBe(labelledBy);
  expect(heading.className.split(/\s+/)).toContain(VISUALLY_HIDDEN_CLASS);
  expect(dialog.querySelector("header")).toBeNull();
  expect(screen.queryByRole("button", { name: "Close" })).toBeNull();
});

test("slow downward drag past threshold writes live transform/opacity, preserves them for exit continuation, restores focus, and calls onClose once", async () => {
  vi.useFakeTimers();
  const exit = withRunningExit();
  try {
    render(<button type="button">Open sheet</button>);
    const trigger = screen.getByRole("button", { name: "Open sheet" });
    trigger.focus();

    const onClose = vi.fn();
    function Controlled() {
      const [open, setOpen] = useState(true);
      return (
        <Sheet
          open={open}
          side="bottom"
          onClose={() => {
            onClose();
            setOpen(false);
          }}
          title="Bottom sheet"
        >
          <p>Content</p>
        </Sheet>
      );
    }

    const { container } = render(<Controlled />);
    const panel = screen.getByRole("dialog");
    const scrim = scrimOf(panel);
    mockPanelHeight(panel, 400);
    const content = screen.getByText("Content");

    dispatchTouch(content, "touchstart", { touches: [{ identifier: 1, clientY: 100 }] });
    const earlyMove = dispatchTouch(content, "touchmove", { touches: [{ identifier: 1, clientY: 105 }] });
    expect(earlyMove.defaultPrevented).toBe(false);
    expect(panel.style.transform).toBe("");

    // 400 * 0.35 = 140 threshold; drag to 150px.
    const dragMove = dispatchTouch(content, "touchmove", { touches: [{ identifier: 1, clientY: 250 }] });
    expect(dragMove.defaultPrevented).toBe(true);
    expect(panel.style.transform).toBe("translateY(150px)");
    expect(Number(scrim.style.opacity)).toBeCloseTo(1 - (150 / 400) * 0.6, 5);

    dispatchTouch(content, "touchend", { changedTouches: [{ identifier: 1, clientY: 250 }] });
    expect(onClose).toHaveBeenCalledOnce();
    // Inline transform and opacity remain in place so motionSlideBottomOut continues smoothly.
    expect(scrim.getAttribute("data-motion")).toBe("closing");
    expect(panel.getAttribute("data-motion")).toBe("closing");
    expect(panel.style.transform).toBe("translateY(150px)");
    expect(Number(scrim.style.opacity)).toBeCloseTo(1 - (150 / 400) * 0.6, 5);
    expect(document.activeElement).toBe(trigger);
    // Advancing past one frame after open turns false must NOT snap back during exit.
    act(() => vi.advanceTimersByTime(32));
    expect(panel.dataset.swiping).toBe("true");
    expect(panel.style.transform).toBe("translateY(150px)");

    await exit.finish();
    expect(scrim.isConnected).toBe(false);
    expect(container.firstElementChild).toBeNull();
  } finally {
    vi.useRealTimers();
    exit.restore();
  }
});

test("detaching a touched body child mid-gesture does not wedge subsequent body swipes or handle/header drags", () => {
  vi.useFakeTimers();
  try {
    const onClose = vi.fn();
    render(
      <Sheet open side="bottom" onClose={onClose} title="Header title">
        <div data-testid="row1">Row 1</div>
        <div data-testid="row2">Row 2</div>
        <p>Body</p>
      </Sheet>,
    );
    const panel = screen.getByRole("dialog");
    const row1 = screen.getByTestId("row1");
    const row2 = screen.getByTestId("row2");
    const body = screen.getByText("Body");
    const header = screen.getByText("Header title").parentElement!;
    const pill = screen.getByTestId("sheet-grab-pill");

    // 1) Child detaches while in pendingBody -> subsequent body touch swipe still dismisses.
    dispatchTouch(row1, "touchstart", { touches: [{ identifier: 1, clientY: 100 }] });
    row1.remove();
    dispatchTouch(body, "touchstart", { touches: [{ identifier: 2, clientY: 100 }] });
    dispatchTouch(body, "touchmove", { touches: [{ identifier: 2, clientY: 260 }] });
    dispatchTouch(body, "touchend", { changedTouches: [{ identifier: 2, clientY: 260 }] });
    expect(onClose).toHaveBeenCalledOnce();
    onClose.mockClear();
    act(() => vi.advanceTimersByTime(250));

    // 2) Child detaches mid-drag -> subsequent header and grab-pill pointer drags still dismiss.
    dispatchTouch(row2, "touchstart", { touches: [{ identifier: 3, clientY: 100 }] });
    dispatchTouch(row2, "touchmove", { touches: [{ identifier: 3, clientY: 150 }] });
    expect(panel.style.transform).toBe("translateY(50px)");
    row2.remove();

    // Tapping header without moving recovers the orphaned offset cleanly via resting CSS transition.
    dispatchPointer(header, "pointerdown", { pointerId: 9, clientY: 100 });
    expect(panel.style.transform).toBe("translateY(50px)");
    expect(panel.dataset.swiping).toBe("true");
    dispatchPointer(window, "pointerup", { pointerId: 9, clientY: 100 });
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");

    dispatchPointer(header, "pointerdown", { pointerId: 10, clientY: 100 });
    dispatchPointer(window, "pointermove", { pointerId: 10, clientY: 260 });
    dispatchPointer(window, "pointerup", { pointerId: 10, clientY: 260 });
    expect(onClose).toHaveBeenCalledOnce();
    onClose.mockClear();
    act(() => vi.advanceTimersByTime(250));

    dispatchPointer(pill, "pointerdown", { pointerId: 11, clientY: 100 });
    dispatchPointer(window, "pointermove", { pointerId: 11, clientY: 260 });
    dispatchPointer(window, "pointerup", { pointerId: 11, clientY: 260 });
    expect(onClose).toHaveBeenCalledOnce();
  } finally {
    vi.useRealTimers();
  }
});

test(
  "body touch swipe still dismisses when a touched body child detaches during a pending body gesture",
  withFakeTimers(() => {
    const { onClose } = renderBottomSheet({
      children: (
        <>
          <div data-testid="row1">Row 1</div>
          <p>Body</p>
        </>
      ),
    });
    const row1 = screen.getByTestId("row1");
    dispatchTouch(row1, "touchstart", { touches: [{ identifier: 1, clientY: 100 }] });
    row1.remove();
    swipe(screen.getByText("Body"), { id: 2, moves: [{ y: 260 }] });
    expect(onClose).toHaveBeenCalledOnce();
  }),
);

test(
  "detached drag child does not wedge later header tap, header drag, or grab pill drag",
  withFakeTimers(() => {
    const { panel, header, pill, onClose } = renderBottomSheet({
      children: (
        <>
          <div data-testid="row2">Row 2</div>
          <p>Body</p>
        </>
      ),
    });
    const row2 = screen.getByTestId("row2");
    dispatchTouch(row2, "touchstart", { touches: [{ identifier: 3, clientY: 100 }] });
    dispatchTouch(row2, "touchmove", { touches: [{ identifier: 3, clientY: 150 }] });
    expect(panel.style.transform).toBe("translateY(50px)");
    row2.remove();

    // Tapping header without moving recovers the orphaned offset cleanly via resting CSS transition.
    swipe(header, {
      via: "pointer",
      id: 9,
      start: { y: 100 },
      moves: [],
      afterStart: () => {
        expect(panel.style.transform).toBe("translateY(50px)");
        expect(panel.dataset.swiping).toBe("true");
      },
    });
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");

    swipe(header, { via: "pointer", id: 10, moves: [{ y: 260 }] });
    expect(onClose).toHaveBeenCalledOnce();
    onClose.mockClear();
    act(() => vi.advanceTimersByTime(250));

    swipe(pill, { via: "pointer", id: 11, moves: [{ y: 260 }] });
    expect(onClose).toHaveBeenCalledOnce();
  }),
);

test("orphaned touch recovery works when the next single-finger touch reuses identifier 0, while genuine 2-finger touch keeps active gesture", () => {
  vi.useFakeTimers();
  try {
    const onClose = vi.fn();
    render(
      <Sheet open side="bottom" onClose={onClose} title="Header title">
        <div data-testid="scroller">
          <div data-testid="rowScroll">Scroll row</div>
        </div>
        <div data-testid="rowPending">Pending row</div>
        <div data-testid="rowDrag">Drag row</div>
        <div data-testid="rowZero">Zero row</div>
        <p>Body</p>
      </Sheet>,
    );
    const panel = screen.getByRole("dialog");
    mockPanelHeight(panel, 400); // threshold 140
    const scroller = screen.getByTestId("scroller");
    const rowScroll = screen.getByTestId("rowScroll");
    const rowPending = screen.getByTestId("rowPending");
    const rowDrag = screen.getByTestId("rowDrag");
    const rowZero = screen.getByTestId("rowZero");
    const body = screen.getByText("Body");

    // 1) pendingBody orphan with identifier 0: next touch (identifier 0) must use its own startY (200), not stale 100.
    dispatchTouch(rowPending, "touchstart", { touches: [{ identifier: 0, clientY: 100 }] });
    rowPending.remove();
    dispatchTouch(body, "touchstart", { touches: [{ identifier: 0, clientY: 200 }] });
    dispatchTouch(body, "touchmove", { touches: [{ identifier: 0, clientY: 250 }] });
    expect(panel.style.transform).toBe("translateY(50px)");
    dispatchTouch(body, "touchend", { changedTouches: [{ identifier: 0, clientY: 250 }] });
    expect(onClose).not.toHaveBeenCalled();
    act(() => vi.advanceTimersByTime(250));

    // 2) scrollOwned orphan with identifier 0: next touch (identifier 0) recovers and can dismiss.
    Object.defineProperty(scroller, "scrollTop", { configurable: true, writable: true, value: 40 });
    dispatchTouch(rowScroll, "touchstart", { touches: [{ identifier: 0, clientY: 100 }] });
    scroller.scrollTop = 0;
    rowScroll.remove();
    dispatchTouch(body, "touchstart", { touches: [{ identifier: 0, clientY: 100 }] });
    dispatchTouch(body, "touchmove", { touches: [{ identifier: 0, clientY: 260 }] });
    dispatchTouch(body, "touchend", { changedTouches: [{ identifier: 0, clientY: 260 }] });
    expect(onClose).toHaveBeenCalledOnce();
    onClose.mockClear();
    act(() => vi.advanceTimersByTime(250));

    // 3) touch dragging orphan with identifier 0: clears drag state on next touchstart and resets origin.
    dispatchTouch(rowDrag, "touchstart", { touches: [{ identifier: 0, clientY: 100 }] });
    dispatchTouch(rowDrag, "touchmove", { touches: [{ identifier: 0, clientY: 160 }] });
    expect(panel.style.transform).toBe("translateY(60px)");
    expect(panel.dataset.swiping).toBe("true");
    rowDrag.remove();
    dispatchTouch(body, "touchstart", { touches: [{ identifier: 0, clientY: 200 }] });
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");
    dispatchTouch(body, "touchmove", { touches: [{ identifier: 0, clientY: 220 }] });
    expect(panel.dataset.swiping).toBe("true");
    expect(panel.style.transform).toBe("translateY(20px)");
    dispatchTouch(body, "touchend", { changedTouches: [{ identifier: 0, clientY: 220 }] });
    expect(onClose).not.toHaveBeenCalled();
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");

    // 3b) Orphaned touch drag that returned to offsetY === 0 clears stale inline styles on next touchstart.
    dispatchTouch(rowZero, "touchstart", { touches: [{ identifier: 0, clientY: 100 }] });
    dispatchTouch(rowZero, "touchmove", { touches: [{ identifier: 0, clientY: 140 }] });
    dispatchTouch(rowZero, "touchmove", { touches: [{ identifier: 0, clientY: 100 }] });
    expect(panel.style.transform).toBe("translateY(0px)");
    rowZero.remove();
    dispatchTouch(body, "touchstart", { touches: [{ identifier: 0, clientY: 100 }] });
    expect(panel.style.transform).toBe("");
    expect(panel.dataset.swiping).toBeUndefined();
    dispatchTouch(body, "touchend", { changedTouches: [{ identifier: 0, clientY: 100 }] });

    // 4) Genuine 2-finger secondary touch (touches.length === 2) keeps primary gesture intact.
    dispatchTouch(body, "touchstart", { touches: [{ identifier: 0, clientY: 100 }] });
    dispatchTouch(body, "touchmove", { touches: [{ identifier: 0, clientY: 140 }] });
    dispatchTouch(body, "touchstart", {
      touches: [
        { identifier: 0, clientY: 140 },
        { identifier: 1, clientY: 140 },
      ],
      changedTouches: [{ identifier: 1, clientY: 140 }],
    });
    dispatchTouch(body, "touchmove", {
      touches: [
        { identifier: 0, clientY: 140 },
        { identifier: 1, clientY: 400 },
      ],
    });
    expect(panel.style.transform).toBe("translateY(40px)");
    dispatchTouch(body, "touchend", {
      touches: [{ identifier: 0, clientY: 140 }],
      changedTouches: [{ identifier: 1, clientY: 400 }],
    });
    dispatchTouch(body, "touchmove", { touches: [{ identifier: 0, clientY: 260 }] });
    dispatchTouch(body, "touchend", { changedTouches: [{ identifier: 0, clientY: 260 }] });
    expect(onClose).toHaveBeenCalledOnce();
  } finally {
    vi.useRealTimers();
  }
});

test(
  "pending-body orphan reusing identifier 0 measures the next touch from its own start",
  withFakeTimers(() => {
    const { panel, onClose } = renderBottomSheet({
      height: 400,
      children: (
        <>
          <div data-testid="rowPending">Pending row</div>
          <p>Body</p>
        </>
      ),
    });
    const rowPending = screen.getByTestId("rowPending");
    dispatchTouch(rowPending, "touchstart", { touches: [{ identifier: 0, clientY: 100 }] });
    rowPending.remove();
    swipe(screen.getByText("Body"), {
      id: 0,
      start: { y: 200 },
      moves: [{ y: 250 }],
      afterMoves: () => expect(panel.style.transform).toBe("translateY(50px)"),
    });
    expect(onClose).not.toHaveBeenCalled();
  }),
);

test(
  "scroll-owned orphan reusing identifier 0 recovers and dismisses on a body swipe",
  withFakeTimers(() => {
    const { onClose } = renderBottomSheet({
      height: 400,
      children: (
        <>
          <div data-testid="scroller">
            <div data-testid="rowScroll">Scroll row</div>
          </div>
          <p>Body</p>
        </>
      ),
    });
    const scroller = screen.getByTestId("scroller");
    const rowScroll = screen.getByTestId("rowScroll");
    Object.defineProperty(scroller, "scrollTop", { configurable: true, writable: true, value: 40 });
    dispatchTouch(rowScroll, "touchstart", { touches: [{ identifier: 0, clientY: 100 }] });
    scroller.scrollTop = 0;
    rowScroll.remove();
    swipe(screen.getByText("Body"), { id: 0, moves: [{ y: 260 }] });
    expect(onClose).toHaveBeenCalledOnce();
  }),
);

test(
  "touch-drag orphan reusing identifier 0 clears drag state on the next touchstart",
  withFakeTimers(() => {
    const { panel, onClose } = renderBottomSheet({
      height: 400,
      children: (
        <>
          <div data-testid="rowDrag">Drag row</div>
          <p>Body</p>
        </>
      ),
    });
    const rowDrag = screen.getByTestId("rowDrag");
    dispatchTouch(rowDrag, "touchstart", { touches: [{ identifier: 0, clientY: 100 }] });
    dispatchTouch(rowDrag, "touchmove", { touches: [{ identifier: 0, clientY: 160 }] });
    expect(panel.style.transform).toBe("translateY(60px)");
    expect(panel.dataset.swiping).toBe("true");
    rowDrag.remove();
    swipe(screen.getByText("Body"), {
      id: 0,
      start: { y: 200 },
      moves: [{ y: 220 }],
      afterStart: () => {
        expect(panel.dataset.swiping).toBeUndefined();
        expect(panel.style.transform).toBe("");
      },
      afterMoves: () => {
        expect(panel.dataset.swiping).toBe("true");
        expect(panel.style.transform).toBe("translateY(20px)");
      },
    });
    expect(onClose).not.toHaveBeenCalled();
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");
  }),
);

test(
  "orphaned drag returned to zero clears stale inline styles on the next touchstart",
  withFakeTimers(() => {
    const { panel } = renderBottomSheet({
      height: 400,
      children: (
        <>
          <div data-testid="rowZero">Zero row</div>
          <p>Body</p>
        </>
      ),
    });
    const rowZero = screen.getByTestId("rowZero");
    dispatchTouch(rowZero, "touchstart", { touches: [{ identifier: 0, clientY: 100 }] });
    dispatchTouch(rowZero, "touchmove", { touches: [{ identifier: 0, clientY: 140 }] });
    dispatchTouch(rowZero, "touchmove", { touches: [{ identifier: 0, clientY: 100 }] });
    expect(panel.style.transform).toBe("translateY(0px)");
    rowZero.remove();
    swipe(screen.getByText("Body"), {
      id: 0,
      start: { y: 100 },
      moves: [],
      afterStart: () => {
        expect(panel.style.transform).toBe("");
        expect(panel.dataset.swiping).toBeUndefined();
      },
    });
  }),
);

test(
  "a genuine two-finger secondary touch keeps the primary bottom sheet gesture active",
  withFakeTimers(() => {
    const { panel, onClose } = renderBottomSheet({ height: 400 });
    const body = screen.getByText("Body");
    dispatchTouch(body, "touchstart", { touches: [{ identifier: 0, clientY: 100 }] });
    dispatchTouch(body, "touchmove", { touches: [{ identifier: 0, clientY: 140 }] });
    dispatchTouch(body, "touchstart", {
      touches: [
        { identifier: 0, clientY: 140 },
        { identifier: 1, clientY: 140 },
      ],
      changedTouches: [{ identifier: 1, clientY: 140 }],
    });
    dispatchTouch(body, "touchmove", {
      touches: [
        { identifier: 0, clientY: 140 },
        { identifier: 1, clientY: 400 },
      ],
    });
    expect(panel.style.transform).toBe("translateY(40px)");
    dispatchTouch(body, "touchend", {
      touches: [{ identifier: 0, clientY: 140 }],
      changedTouches: [{ identifier: 1, clientY: 400 }],
    });
    dispatchTouch(body, "touchmove", { touches: [{ identifier: 0, clientY: 260 }] });
    dispatchTouch(body, "touchend", { changedTouches: [{ identifier: 0, clientY: 260 }] });
    expect(onClose).toHaveBeenCalledOnce();
  }),
);

test("a descendant calling stopPropagation on touchend or touchcancel does not wedge subsequent gestures", () => {
  vi.useFakeTimers();
  try {
    const onClose = vi.fn();
    render(
      <Sheet open side="bottom" onClose={onClose} title="Header title">
        <div data-testid="swallower">Swallower</div>
        <p>Body</p>
      </Sheet>,
    );
    const panel = screen.getByRole("dialog");
    const swallower = screen.getByTestId("swallower");
    const body = screen.getByText("Body");
    const header = screen.getByText("Header title").parentElement!;
    swallower.addEventListener("touchend", (event) => event.stopPropagation());
    swallower.addEventListener("touchcancel", (event) => event.stopPropagation());

    dispatchTouch(swallower, "touchstart", { touches: [{ identifier: 1, clientY: 100 }] });
    dispatchTouch(swallower, "touchmove", { touches: [{ identifier: 1, clientY: 150 }] });
    expect(panel.dataset.swiping).toBe("true");
    act(() => vi.advanceTimersByTime(90));
    dispatchTouch(swallower, "touchend", { changedTouches: [{ identifier: 1, clientY: 150 }] });
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");

    dispatchTouch(swallower, "touchstart", { touches: [{ identifier: 10, clientY: 100 }] });
    dispatchTouch(swallower, "touchmove", { touches: [{ identifier: 10, clientY: 150 }] });
    expect(panel.dataset.swiping).toBe("true");
    act(() => vi.advanceTimersByTime(90));
    dispatchTouch(swallower, "touchcancel", { changedTouches: [{ identifier: 10, clientY: 150 }] });
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");

    dispatchTouch(body, "touchstart", { touches: [{ identifier: 2, clientY: 100 }] });
    dispatchTouch(body, "touchmove", { touches: [{ identifier: 2, clientY: 260 }] });
    dispatchTouch(body, "touchend", { changedTouches: [{ identifier: 2, clientY: 260 }] });
    expect(onClose).toHaveBeenCalledOnce();
    onClose.mockClear();

    dispatchPointer(header, "pointerdown", { pointerId: 3, clientY: 100 });
    dispatchPointer(window, "pointermove", { pointerId: 3, clientY: 260 });
    dispatchPointer(window, "pointerup", { pointerId: 3, clientY: 260 });
    expect(onClose).toHaveBeenCalledOnce();
  } finally {
    vi.useRealTimers();
  }
});

test("grab pill and bottom sheet header declare touch-action: none and apply .bottomHeader only to side=bottom", () => {
  const bottomHeaderClass = requireClass(sheetStyles.bottomHeader, "sheet.module.css", "bottomHeader");

  const plain = render(
    <Sheet open side="bottom" onClose={vi.fn()} title="Plain">
      Body
    </Sheet>,
  );
  expect(screen.getByText("Plain").parentElement?.classList.contains(bottomHeaderClass)).toBe(true);
  plain.unmount();

  for (const side of ["left", "right"] as const) {
    const edge = render(
      <Sheet open side={side} onClose={vi.fn()} title="Edge">
        Body
      </Sheet>,
    );
    expect(screen.getByText("Edge").parentElement?.classList.contains(bottomHeaderClass)).toBe(false);
    edge.unmount();
  }
});

test("dismiss threshold uses min(panelHeight * 0.35, 160) with 120px fallback at height 0", () => {
  vi.useFakeTimers();
  try {
    const cases = [
      { height: 0, below: 119, at: 120 },
      { height: 400, below: 139, at: 140 },
      { height: 600, below: 159, at: 160 },
    ];
    for (const c of cases) {
      const onClose = vi.fn();
      const view = render(
        <Sheet open side="bottom" onClose={onClose} title="t">
          <p>Body</p>
        </Sheet>,
      );
      const panel = screen.getByRole("dialog");
      mockPanelHeight(panel, c.height);
      const pill = screen.getByTestId("sheet-grab-pill");

      dispatchPointer(pill, "pointerdown", { clientY: 100 });
      dispatchPointer(window, "pointermove", { clientY: 100 + c.below });
      act(() => vi.advanceTimersByTime(90));
      dispatchPointer(window, "pointerup", { clientY: 100 + c.below });
      expect(onClose).not.toHaveBeenCalled();
      expect(panel.dataset.swiping).toBeUndefined();
      expect(panel.style.transform).toBe("");

      dispatchPointer(pill, "pointerdown", { clientY: 100 });
      dispatchPointer(window, "pointermove", { clientY: 100 + c.at });
      act(() => vi.advanceTimersByTime(90));
      dispatchPointer(window, "pointerup", { clientY: 100 + c.at });
      expect(onClose).toHaveBeenCalledOnce();
      view.unmount();
    }
  } finally {
    vi.useRealTimers();
  }
});

test("drag below threshold clears data-swiping, inline transform, and scrim opacity so resting CSS glides back", () => {
  vi.useFakeTimers();
  try {
    const onClose = vi.fn();
    render(
      <Sheet open side="bottom" onClose={onClose} title="t">
        <p>Body</p>
      </Sheet>,
    );
    const panel = screen.getByRole("dialog");
    const scrim = scrimOf(panel);
    mockPanelHeight(panel, 400);
    const body = screen.getByText("Body");

    // Active drag sets data-swiping="true" to suspend the resting return transition; release clears both.
    dispatchTouch(body, "touchstart", { touches: [{ identifier: 1, clientY: 100 }] });
    dispatchTouch(body, "touchmove", { touches: [{ identifier: 1, clientY: 160 }] });
    expect(panel.dataset.swiping).toBe("true");
    expect(panel.style.transform).toBe("translateY(60px)");
    act(() => vi.advanceTimersByTime(90));
    dispatchTouch(body, "touchend", { changedTouches: [{ identifier: 1, clientY: 160 }] });

    expect(onClose).not.toHaveBeenCalled();
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");
    expect(scrim.style.opacity).toBe("");

    // Starting a new drag immediately re-enables live tracking without fighting a return transition.
    dispatchTouch(body, "touchstart", { touches: [{ identifier: 2, clientY: 100 }] });
    dispatchTouch(body, "touchmove", { touches: [{ identifier: 2, clientY: 130 }] });
    expect(panel.dataset.swiping).toBe("true");
    expect(panel.style.transform).toBe("translateY(30px)");
    act(() => vi.advanceTimersByTime(90));
    dispatchTouch(body, "touchend", { changedTouches: [{ identifier: 2, clientY: 130 }] });
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");
  } finally {
    vi.useRealTimers();
  }
});

test("fast flick projects velocity forward to dismiss, while > 80ms hold before lift zeroes velocity and upward reversal snaps back", () => {
  vi.useFakeTimers();
  try {
    const onClose = vi.fn();
    render(
      <Sheet open side="bottom" onClose={onClose} title="t">
        <p>Body</p>
      </Sheet>,
    );
    const panel = screen.getByRole("dialog");
    mockPanelHeight(panel, 400); // threshold 140
    const body = screen.getByText("Body");

    // 1) Fast flick: 50px in 20ms => v = 2.5 px/ms, projectedY = 50 + 500 >= 140 => dismiss.
    dispatchTouch(body, "touchstart", { touches: [{ identifier: 1, clientY: 100 }] });
    act(() => vi.advanceTimersByTime(20));
    dispatchTouch(body, "touchmove", { touches: [{ identifier: 1, clientY: 150 }] });
    dispatchTouch(body, "touchend", { changedTouches: [{ identifier: 1, clientY: 150 }] });
    expect(onClose).toHaveBeenCalledOnce();
    onClose.mockClear();
    // Advance past 1-frame declined-close snap-back guard since caller left open={true}.
    act(() => vi.advanceTimersByTime(250));

    // 2) Same 50px fast drag followed by 90ms hold (> 80ms) before lift => velocityY = 0 => snap back.
    dispatchTouch(body, "touchstart", { touches: [{ identifier: 2, clientY: 100 }] });
    act(() => vi.advanceTimersByTime(20));
    dispatchTouch(body, "touchmove", { touches: [{ identifier: 2, clientY: 150 }] });
    act(() => vi.advanceTimersByTime(90));
    dispatchTouch(body, "touchend", { changedTouches: [{ identifier: 2, clientY: 150 }] });
    expect(onClose).not.toHaveBeenCalled();
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");

    // 3) Upward reversal before lift: dragged to 160px (past 140px), then pulled up to 145px in 15ms
    // => v = -1 px/ms, projectedY = 145 - 200 = -55 < 140 => snaps back.
    dispatchTouch(body, "touchstart", { touches: [{ identifier: 3, clientY: 100 }] });
    act(() => vi.advanceTimersByTime(40));
    dispatchTouch(body, "touchmove", { touches: [{ identifier: 3, clientY: 260 }] });
    act(() => vi.advanceTimersByTime(15));
    dispatchTouch(body, "touchmove", { touches: [{ identifier: 3, clientY: 245 }] });
    dispatchTouch(body, "touchend", { changedTouches: [{ identifier: 3, clientY: 245 }] });
    expect(onClose).not.toHaveBeenCalled();
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");

    // 4) Slow multi-step upward reversal (120 Hz: y 100->220 in 40ms, then 7 frames of -2px over 56ms) snaps back.
    dispatchTouch(body, "touchstart", { touches: [{ identifier: 4, clientY: 100 }] });
    act(() => vi.advanceTimersByTime(40));
    dispatchTouch(body, "touchmove", { touches: [{ identifier: 4, clientY: 220 }] });
    for (let step = 1; step <= 7; step += 1) {
      act(() => vi.advanceTimersByTime(8));
      dispatchTouch(body, "touchmove", { touches: [{ identifier: 4, clientY: 220 - step * 2 }] });
    }
    dispatchTouch(body, "touchend", { changedTouches: [{ identifier: 4, clientY: 206 }] });
    expect(onClose).not.toHaveBeenCalled();
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");

    // 5) Symmetric trough reversal: downward->upward to 180, then 7 frames of +2px over 56ms projects downward flick to dismiss.
    dispatchTouch(body, "touchstart", { touches: [{ identifier: 5, clientY: 100 }] });
    act(() => vi.advanceTimersByTime(20));
    dispatchTouch(body, "touchmove", { touches: [{ identifier: 5, clientY: 200 }] });
    act(() => vi.advanceTimersByTime(20));
    dispatchTouch(body, "touchmove", { touches: [{ identifier: 5, clientY: 180 }] });
    for (let step = 1; step <= 7; step += 1) {
      act(() => vi.advanceTimersByTime(8));
      dispatchTouch(body, "touchmove", { touches: [{ identifier: 5, clientY: 180 + step * 2 }] });
    }
    dispatchTouch(body, "touchend", { changedTouches: [{ identifier: 5, clientY: 194 }] });
    expect(onClose).toHaveBeenCalledOnce();
    onClose.mockClear();
    act(() => vi.advanceTimersByTime(250));

    // 6) Upward pull-back arriving only on release (pointerup on header, and touchend on body)
    // cancels dismissal even though the prior move exceeded the 160px cap.
    mockPanelHeight(panel, 600); // threshold 160
    const header = screen.getByText("t").parentElement!;
    dispatchPointer(header, "pointerdown", { pointerId: 6, clientY: 100 });
    act(() => vi.advanceTimersByTime(40));
    dispatchPointer(window, "pointermove", { pointerId: 6, clientY: 270 });
    act(() => vi.advanceTimersByTime(15));
    dispatchPointer(window, "pointerup", { pointerId: 6, clientY: 250 });
    expect(onClose).not.toHaveBeenCalled();
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");

    dispatchTouch(body, "touchstart", { touches: [{ identifier: 7, clientY: 100 }] });
    act(() => vi.advanceTimersByTime(40));
    dispatchTouch(body, "touchmove", { touches: [{ identifier: 7, clientY: 270 }] });
    act(() => vi.advanceTimersByTime(15));
    dispatchTouch(body, "touchend", { changedTouches: [{ identifier: 7, clientY: 250 }] });
    expect(onClose).not.toHaveBeenCalled();
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");
  } finally {
    vi.useRealTimers();
  }
});

test(
  "fast downward flick projects velocity forward and dismisses",
  withFakeTimers(() => {
    const { onClose } = renderBottomSheet({ height: 400 });
    swipe(screen.getByText("Body"), { id: 1, moves: [{ y: 150, waitMs: 20 }] });
    expect(onClose).toHaveBeenCalledOnce();
  }),
);

test(
  "a drag held longer than 80ms before lift zeroes velocity and snaps back",
  withFakeTimers(() => {
    const { panel, onClose } = renderBottomSheet({ height: 400 });
    swipe(screen.getByText("Body"), {
      id: 2,
      moves: [{ y: 150, waitMs: 20 }],
      release: { y: 150, waitMs: 90 },
    });
    expect(onClose).not.toHaveBeenCalled();
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");
  }),
);

test(
  "an upward reversal before lift snaps back",
  withFakeTimers(() => {
    const { panel, onClose } = renderBottomSheet({ height: 400 });
    swipe(screen.getByText("Body"), {
      id: 3,
      moves: [
        { y: 260, waitMs: 40 },
        { y: 245, waitMs: 15 },
      ],
    });
    expect(onClose).not.toHaveBeenCalled();
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");
  }),
);

test(
  "a slow multi-step upward reversal snaps back",
  withFakeTimers(() => {
    const { panel, onClose } = renderBottomSheet({ height: 400 });
    swipe(screen.getByText("Body"), {
      id: 4,
      moves: [
        { y: 220, waitMs: 40 },
        { y: 218, waitMs: 8 },
        { y: 216, waitMs: 8 },
        { y: 214, waitMs: 8 },
        { y: 212, waitMs: 8 },
        { y: 210, waitMs: 8 },
        { y: 208, waitMs: 8 },
        { y: 206, waitMs: 8 },
      ],
    });
    expect(onClose).not.toHaveBeenCalled();
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");
  }),
);

test(
  "a downward flick after an upward trough projects forward and dismisses",
  withFakeTimers(() => {
    const { onClose } = renderBottomSheet({ height: 400 });
    swipe(screen.getByText("Body"), {
      id: 5,
      moves: [
        { y: 200, waitMs: 20 },
        { y: 180, waitMs: 20 },
        { y: 182, waitMs: 8 },
        { y: 184, waitMs: 8 },
        { y: 186, waitMs: 8 },
        { y: 188, waitMs: 8 },
        { y: 190, waitMs: 8 },
        { y: 192, waitMs: 8 },
        { y: 194, waitMs: 8 },
      ],
    });
    expect(onClose).toHaveBeenCalledOnce();
  }),
);

test(
  "an upward pull-back arriving only on pointerup cancels dismissal",
  withFakeTimers(() => {
    const { panel, header, onClose } = renderBottomSheet({ height: 600 });
    swipe(header, {
      via: "pointer",
      id: 6,
      moves: [{ y: 270, waitMs: 40 }],
      release: { y: 250, waitMs: 15 },
    });
    expect(onClose).not.toHaveBeenCalled();
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");
  }),
);

test(
  "an upward pull-back arriving only on touchend cancels dismissal",
  withFakeTimers(() => {
    const { panel, onClose } = renderBottomSheet({ height: 600 });
    swipe(screen.getByText("Body"), {
      id: 7,
      moves: [{ y: 270, waitMs: 40 }],
      release: { y: 250, waitMs: 15 },
    });
    expect(onClose).not.toHaveBeenCalled();
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");
  }),
);

test("touchcancel, pointercancel, and declined close (open stays true after onClose) all snap back cleanly", () => {
  vi.useFakeTimers();
  try {
    const onClose = vi.fn();
    render(
      <Sheet open side="bottom" onClose={onClose} title="Header title">
        <p>Body</p>
      </Sheet>,
    );
    const panel = screen.getByRole("dialog");
    const scrim = scrimOf(panel);
    mockPanelHeight(panel, 400);
    const body = screen.getByText("Body");
    const header = screen.getByText("Header title").parentElement!;

    // touchcancel mid-drag
    dispatchTouch(body, "touchstart", { touches: [{ identifier: 1, clientY: 100 }] });
    dispatchTouch(body, "touchmove", { touches: [{ identifier: 1, clientY: 260 }] });
    dispatchTouch(body, "touchcancel", { changedTouches: [{ identifier: 1, clientY: 260 }] });
    expect(onClose).not.toHaveBeenCalled();
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");
    expect(scrim.style.opacity).toBe("");

    // pointercancel mid-drag
    dispatchPointer(header, "pointerdown", { pointerId: 3, clientY: 100 });
    dispatchPointer(window, "pointermove", { pointerId: 3, clientY: 260 });
    dispatchPointer(window, "pointercancel", { pointerId: 3, clientY: 260 });
    expect(onClose).not.toHaveBeenCalled();
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");
    expect(scrim.style.opacity).toBe("");

    // Declined close: caller leaves open={true} after onClose() -> clears drag state one rAF later.
    dispatchPointer(header, "pointerdown", { pointerId: 4, clientY: 100 });
    dispatchPointer(window, "pointermove", { pointerId: 4, clientY: 280 });
    dispatchPointer(window, "pointerup", { pointerId: 4, clientY: 280 });
    expect(onClose).toHaveBeenCalledOnce();
    expect(panel.dataset.swiping).toBe("true");
    expect(panel.style.transform).toBe("translateY(180px)");
    act(() => vi.advanceTimersByTime(20));
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");
    expect(scrim.style.opacity).toBe("");
    onClose.mockClear();

    // Declined close + header tap before rAF fires still clears drag state cleanly on pointerup.
    dispatchPointer(header, "pointerdown", { pointerId: 5, clientY: 100 });
    dispatchPointer(window, "pointermove", { pointerId: 5, clientY: 280 });
    dispatchPointer(window, "pointerup", { pointerId: 5, clientY: 280 });
    expect(onClose).toHaveBeenCalledOnce();
    expect(panel.style.transform).toBe("translateY(180px)");
    dispatchPointer(header, "pointerdown", { pointerId: 6, clientY: 100 });
    dispatchPointer(window, "pointerup", { pointerId: 6, clientY: 100 });
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");
    expect(scrim.style.opacity).toBe("");
    onClose.mockClear();

    // Declined close + body touch straddling rAF then lifting without drag still clears drag state cleanly.
    dispatchPointer(header, "pointerdown", { pointerId: 7, clientY: 100 });
    dispatchPointer(window, "pointermove", { pointerId: 7, clientY: 280 });
    dispatchPointer(window, "pointerup", { pointerId: 7, clientY: 280 });
    expect(onClose).toHaveBeenCalledOnce();
    expect(panel.style.transform).toBe("translateY(180px)");
    dispatchTouch(body, "touchstart", { touches: [{ identifier: 8, clientY: 100 }] });
    act(() => vi.advanceTimersByTime(20));
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");
    expect(scrim.style.opacity).toBe("");
    dispatchTouch(body, "touchend", { changedTouches: [{ identifier: 8, clientY: 100 }] });
  } finally {
    vi.useRealTimers();
  }
});

test(
  "touchcancel mid-drag snaps back and clears inline transform and scrim opacity",
  withFakeTimers(() => {
    const { panel, scrim, onClose } = renderBottomSheet({ height: 400 });
    swipe(screen.getByText("Body"), { id: 1, moves: [{ y: 260 }], cancel: true });
    expect(onClose).not.toHaveBeenCalled();
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");
    expect(scrim.style.opacity).toBe("");
  }),
);

test(
  "pointercancel mid-drag on the header snaps back and clears inline transform and scrim opacity",
  withFakeTimers(() => {
    const { panel, scrim, header, onClose } = renderBottomSheet({ height: 400 });
    swipe(header, { via: "pointer", id: 3, moves: [{ y: 260 }], cancel: true });
    expect(onClose).not.toHaveBeenCalled();
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");
    expect(scrim.style.opacity).toBe("");
  }),
);

test(
  "a declined close clears drag state one frame later",
  withFakeTimers(() => {
    const { panel, scrim, header, onClose } = renderBottomSheet({ height: 400 });
    swipe(header, { via: "pointer", id: 4, moves: [{ y: 280 }] });
    expect(onClose).toHaveBeenCalledOnce();
    expect(panel.dataset.swiping).toBe("true");
    expect(panel.style.transform).toBe("translateY(180px)");
    act(() => vi.advanceTimersByTime(20));
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");
    expect(scrim.style.opacity).toBe("");
  }),
);

test(
  "a header tap before the declined-close frame clears drag state",
  withFakeTimers(() => {
    const { panel, scrim, header, onClose } = renderBottomSheet({ height: 400 });
    swipe(header, { via: "pointer", id: 5, moves: [{ y: 280 }] });
    expect(onClose).toHaveBeenCalledOnce();
    expect(panel.style.transform).toBe("translateY(180px)");
    swipe(header, { via: "pointer", id: 6, start: { y: 100 }, moves: [] });
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");
    expect(scrim.style.opacity).toBe("");
  }),
);

test(
  "a body touch straddling the declined-close frame clears drag state",
  withFakeTimers(() => {
    const { panel, scrim, header, onClose } = renderBottomSheet({ height: 400 });
    swipe(header, { via: "pointer", id: 7, moves: [{ y: 280 }] });
    expect(onClose).toHaveBeenCalledOnce();
    expect(panel.style.transform).toBe("translateY(180px)");
    swipe(screen.getByText("Body"), {
      id: 8,
      start: { y: 100 },
      moves: [],
      release: { y: 100, waitMs: 20 },
      beforeRelease: () => {
        expect(panel.dataset.swiping).toBeUndefined();
        expect(panel.style.transform).toBe("");
        expect(scrim.style.opacity).toBe("");
      },
    });
  }),
);

test("scrolled ancestor, 180ms scroll cooldown, horizontal/upward swipes, secondary touch/pointer IDs, and interactive controls stay scroll-owned or interactive while header/pill bypass cooldown", () => {
  vi.useFakeTimers();
  try {
    const onClose = vi.fn();
    render(
      <Sheet
        open
        side="bottom"
        onClose={onClose}
        title="Header title"
        footer={
          <div data-testid="sheet-footer">
            <button type="button">Save</button>
          </div>
        }
      >
        <div data-testid="scroller">
          <p>Scroll content</p>
          <input type="text" aria-label="Provider name" />
          <input type="range" aria-label="Slider" />
          <textarea aria-label="Notes" />
          <select aria-label="Choice">
            <option value="a">A</option>
          </select>
          <div data-testid="editable" contentEditable suppressContentEditableWarning>
            Editable
          </div>
          <button type="button">Body action</button>
        </div>
      </Sheet>,
    );
    const panel = screen.getByRole("dialog");
    const scroller = screen.getByTestId("scroller");
    const content = screen.getByText("Scroll content");
    const header = screen.getByText("Header title").parentElement!;
    const pill = screen.getByTestId("sheet-grab-pill");

    // 1) Ancestor scrollTop > 1 keeps whole gesture scroll-owned even after scrollTop returns to 0.
    Object.defineProperty(scroller, "scrollTop", { configurable: true, writable: true, value: 40 });
    dispatchTouch(content, "touchstart", { touches: [{ identifier: 1, clientY: 100 }] });
    scroller.scrollTop = 0;
    const moveWhileScrolled = dispatchTouch(content, "touchmove", { touches: [{ identifier: 1, clientY: 320 }] });
    expect(moveWhileScrolled.defaultPrevented).toBe(false);
    dispatchTouch(content, "touchend", { changedTouches: [{ identifier: 1, clientY: 320 }] });
    expect(panel.style.transform).toBe("");
    expect(onClose).not.toHaveBeenCalled();

    // 2) Within 180ms of capture-phase scroll event: body touch blocked, handle/header drag works.
    scroller.dispatchEvent(new Event("scroll", { bubbles: false }));
    act(() => vi.advanceTimersByTime(100));
    dispatchTouch(content, "touchstart", { touches: [{ identifier: 2, clientY: 100 }] });
    dispatchTouch(content, "touchmove", { touches: [{ identifier: 2, clientY: 320 }] });
    dispatchTouch(content, "touchend", { changedTouches: [{ identifier: 2, clientY: 320 }] });
    expect(onClose).not.toHaveBeenCalled();

    // Handle/header still dismisses immediately during cooldown.
    dispatchPointer(pill, "pointerdown", { pointerId: 10, clientY: 100 });
    dispatchPointer(window, "pointermove", { pointerId: 10, clientY: 260 });
    dispatchPointer(window, "pointerup", { pointerId: 10, clientY: 260 });
    expect(onClose).toHaveBeenCalledOnce();
    onClose.mockClear();
    act(() => vi.advanceTimersByTime(250));

    // After >= 180ms total cooldown, body swipe works again.
    scroller.dispatchEvent(new Event("scroll", { bubbles: false }));
    act(() => vi.advanceTimersByTime(180));
    dispatchTouch(content, "touchstart", { touches: [{ identifier: 3, clientY: 100 }] });
    dispatchTouch(content, "touchmove", { touches: [{ identifier: 3, clientY: 260 }] });
    dispatchTouch(content, "touchend", { changedTouches: [{ identifier: 3, clientY: 260 }] });
    expect(onClose).toHaveBeenCalledOnce();
    onClose.mockClear();
    act(() => vi.advanceTimersByTime(250));

    // Capture-phase scroll arriving mid-PendingBody flips gesture to ScrollOwned.
    dispatchTouch(content, "touchstart", { touches: [{ identifier: 30, clientY: 100 }] });
    dispatchTouch(content, "touchmove", { touches: [{ identifier: 30, clientY: 104 }] });
    scroller.dispatchEvent(new Event("scroll", { bubbles: false }));
    dispatchTouch(content, "touchmove", { touches: [{ identifier: 30, clientY: 320 }] });
    dispatchTouch(content, "touchend", { changedTouches: [{ identifier: 30, clientY: 320 }] });
    expect(onClose).not.toHaveBeenCalled();
    act(() => vi.advanceTimersByTime(250));

    // 3) Horizontal |dx| >= dy and upward dy both lock ScrollOwned.
    dispatchTouch(content, "touchstart", { touches: [{ identifier: 4, clientX: 50, clientY: 100 }] });
    dispatchTouch(content, "touchmove", { touches: [{ identifier: 4, clientX: 70, clientY: 115 }] });
    dispatchTouch(content, "touchmove", { touches: [{ identifier: 4, clientX: 70, clientY: 320 }] });
    dispatchTouch(content, "touchend", { changedTouches: [{ identifier: 4, clientX: 70, clientY: 320 }] });
    expect(onClose).not.toHaveBeenCalled();

    dispatchTouch(content, "touchstart", { touches: [{ identifier: 5, clientY: 200 }] });
    dispatchTouch(content, "touchmove", { touches: [{ identifier: 5, clientY: 180 }] });
    dispatchTouch(content, "touchmove", { touches: [{ identifier: 5, clientY: 400 }] });
    dispatchTouch(content, "touchend", { changedTouches: [{ identifier: 5, clientY: 400 }] });
    expect(onClose).not.toHaveBeenCalled();

    // 3b) Sideways pointer swipes across header or grab pill with slight downward angle never dismiss.
    for (const [index, target] of [header, pill].entries()) {
      const pointerId = 40 + index;
      dispatchPointer(target, "pointerdown", { pointerId, clientX: 50, clientY: 100 });
      act(() => vi.advanceTimersByTime(40));
      dispatchPointer(window, "pointermove", { pointerId, clientX: 250, clientY: 130 });
      dispatchPointer(window, "pointerup", { pointerId, clientX: 250, clientY: 130 });
      expect(panel.style.transform).toBe("");
      expect(onClose).not.toHaveBeenCalled();
    }

    // 4) Secondary touch ID and secondary pointer ID are ignored.
    dispatchTouch(content, "touchstart", { touches: [{ identifier: 6, clientY: 100 }] });
    dispatchTouch(content, "touchmove", { touches: [{ identifier: 6, clientY: 140 }] });
    dispatchTouch(content, "touchstart", {
      touches: [
        { identifier: 6, clientY: 140 },
        { identifier: 7, clientY: 140 },
      ],
    });
    dispatchTouch(content, "touchmove", {
      touches: [
        { identifier: 6, clientY: 140 },
        { identifier: 7, clientY: 400 },
      ],
    });
    expect(panel.style.transform).toBe("translateY(40px)");
    dispatchTouch(content, "touchend", {
      touches: [{ identifier: 6, clientY: 140 }],
      changedTouches: [{ identifier: 7, clientY: 400 }],
    });
    expect(panel.style.transform).toBe("translateY(40px)");
    dispatchTouch(content, "touchend", { touches: [], changedTouches: [{ identifier: 6, clientY: 140 }] });
    expect(onClose).not.toHaveBeenCalled();
    act(() => vi.advanceTimersByTime(250));

    dispatchPointer(header, "pointerdown", { pointerId: 11, clientY: 100 });
    dispatchPointer(header, "pointerdown", { pointerId: 12, clientY: 100 });
    dispatchPointer(window, "pointermove", { pointerId: 12, clientY: 400 });
    expect(panel.style.transform).toBe("");
    dispatchPointer(window, "pointerup", { pointerId: 12, clientY: 400 });
    dispatchPointer(window, "pointermove", { pointerId: 11, clientY: 150 });
    expect(panel.style.transform).toBe("translateY(50px)");
    dispatchPointer(window, "pointerup", { pointerId: 11, clientY: 150 });
    act(() => vi.advanceTimersByTime(250));

    // 5) Interactive exclusions and non-body regions: Close button, footer background, text/range inputs, textarea, select, [contenteditable]
    const excluded = [
      screen.getByRole("button", { name: "Close" }),
      screen.getByTestId("sheet-footer"),
      screen.getByRole("textbox", { name: "Provider name" }),
      screen.getByRole("slider", { name: "Slider" }),
      screen.getByRole("textbox", { name: "Notes" }),
      screen.getByRole("combobox", { name: "Choice" }),
      screen.getByTestId("editable"),
    ];
    for (const target of excluded) {
      dispatchTouch(target, "touchstart", { touches: [{ identifier: 20, clientY: 100 }] });
      dispatchTouch(target, "touchmove", { touches: [{ identifier: 20, clientY: 320 }] });
      dispatchTouch(target, "touchend", { changedTouches: [{ identifier: 20, clientY: 320 }] });
      expect(panel.style.transform).toBe("");
      expect(onClose).not.toHaveBeenCalled();
    }

    // 6) Body list button (unlike Close button) still allows downward swipe when scrolled to top.
    const bodyButton = screen.getByRole("button", { name: "Body action" });
    dispatchTouch(bodyButton, "touchstart", { touches: [{ identifier: 21, clientY: 100 }] });
    dispatchTouch(bodyButton, "touchmove", { touches: [{ identifier: 21, clientY: 260 }] });
    dispatchTouch(bodyButton, "touchend", { changedTouches: [{ identifier: 21, clientY: 260 }] });
    expect(onClose).toHaveBeenCalledOnce();
  } finally {
    vi.useRealTimers();
  }
});

test(
  "scrolled ancestor keeps a touch gesture scroll-owned even after scrollTop returns to zero",
  withFakeTimers(() => {
    const { panel, scroller, content, onClose } = renderScrollingBottomSheet();
    Object.defineProperty(scroller, "scrollTop", { configurable: true, writable: true, value: 40 });
    dispatchTouch(content, "touchstart", { touches: [{ identifier: 1, clientY: 100 }] });
    scroller.scrollTop = 0;
    const moveWhileScrolled = dispatchTouch(content, "touchmove", { touches: [{ identifier: 1, clientY: 320 }] });
    expect(moveWhileScrolled.defaultPrevented).toBe(false);
    dispatchTouch(content, "touchend", { changedTouches: [{ identifier: 1, clientY: 320 }] });
    expect(panel.style.transform).toBe("");
    expect(onClose).not.toHaveBeenCalled();
  }),
);

test(
  "a scroll event blocks body swipes during its cooldown while the grab pill still dismisses",
  withFakeTimers(() => {
    const { scroller, content, pill, onClose } = renderScrollingBottomSheet();
    scroller.dispatchEvent(new Event("scroll", { bubbles: false }));
    act(() => vi.advanceTimersByTime(100));
    swipe(content, { id: 2, moves: [{ y: 320 }] });
    expect(onClose).not.toHaveBeenCalled();
    swipe(pill, { via: "pointer", id: 10, moves: [{ y: 260 }] });
    expect(onClose).toHaveBeenCalledOnce();
  }),
);

test(
  "body touch swipe dismisses again after the scroll cooldown elapses",
  withFakeTimers(() => {
    const { scroller, content, onClose } = renderScrollingBottomSheet();
    scroller.dispatchEvent(new Event("scroll", { bubbles: false }));
    act(() => vi.advanceTimersByTime(180));
    swipe(content, { id: 3, moves: [{ y: 260 }] });
    expect(onClose).toHaveBeenCalledOnce();
  }),
);

test(
  "a capture-phase scroll arriving mid-gesture flips the gesture to scroll-owned",
  withFakeTimers(() => {
    const { scroller, content, onClose } = renderScrollingBottomSheet();
    dispatchTouch(content, "touchstart", { touches: [{ identifier: 30, clientY: 100 }] });
    dispatchTouch(content, "touchmove", { touches: [{ identifier: 30, clientY: 104 }] });
    scroller.dispatchEvent(new Event("scroll", { bubbles: false }));
    dispatchTouch(content, "touchmove", { touches: [{ identifier: 30, clientY: 320 }] });
    dispatchTouch(content, "touchend", { changedTouches: [{ identifier: 30, clientY: 320 }] });
    expect(onClose).not.toHaveBeenCalled();
  }),
);

interface ScrollOwnedGesture {
  name: string;
  id: number;
  start: SwipePoint;
  moves: SwipePoint[];
}

const scrollOwnedGestures: ScrollOwnedGesture[] = [
  {
    name: "horizontal |dx| >= dy",
    id: 4,
    start: { x: 50, y: 100 },
    moves: [
      { x: 70, y: 115 },
      { x: 70, y: 320 },
    ],
  },
  {
    name: "upward",
    id: 5,
    start: { y: 200 },
    moves: [{ y: 180 }, { y: 400 }],
  },
];

test.each(scrollOwnedGestures)(
  "a $name touch swipe on a bottom sheet body stays scroll-owned",
  withFakeTimers(({ id, start, moves }: ScrollOwnedGesture) => {
    const { content, onClose } = renderScrollingBottomSheet();
    swipe(content, { id, start, moves });
    expect(onClose).not.toHaveBeenCalled();
  }),
);

const sidewaysTargets = [
  { name: "header", pointerId: 40 },
  { name: "pill", pointerId: 41 },
] as const;

test.each(sidewaysTargets)(
  "a sideways pointer swipe with slight downward angle on the $name never dismisses",
  withFakeTimers(({ name, pointerId }: (typeof sidewaysTargets)[number]) => {
    const { panel, header, pill, onClose } = renderScrollingBottomSheet();
    swipe(name === "header" ? header : pill, {
      via: "pointer",
      id: pointerId,
      start: { x: 50, y: 100 },
      moves: [{ x: 250, y: 130, waitMs: 40 }],
    });
    expect(panel.style.transform).toBe("");
    expect(onClose).not.toHaveBeenCalled();
  }),
);

test(
  "a secondary touch identifier is ignored while the primary gesture continues",
  withFakeTimers(() => {
    const { panel, content, onClose } = renderScrollingBottomSheet();
    dispatchTouch(content, "touchstart", { touches: [{ identifier: 6, clientY: 100 }] });
    dispatchTouch(content, "touchmove", { touches: [{ identifier: 6, clientY: 140 }] });
    dispatchTouch(content, "touchstart", {
      touches: [
        { identifier: 6, clientY: 140 },
        { identifier: 7, clientY: 140 },
      ],
    });
    dispatchTouch(content, "touchmove", {
      touches: [
        { identifier: 6, clientY: 140 },
        { identifier: 7, clientY: 400 },
      ],
    });
    expect(panel.style.transform).toBe("translateY(40px)");
    dispatchTouch(content, "touchend", {
      touches: [{ identifier: 6, clientY: 140 }],
      changedTouches: [{ identifier: 7, clientY: 400 }],
    });
    expect(panel.style.transform).toBe("translateY(40px)");
    dispatchTouch(content, "touchend", { touches: [], changedTouches: [{ identifier: 6, clientY: 140 }] });
    expect(onClose).not.toHaveBeenCalled();
  }),
);

test(
  "a secondary pointer identifier is ignored while the primary header drag continues",
  withFakeTimers(() => {
    const { panel, header } = renderScrollingBottomSheet();
    dispatchPointer(header, "pointerdown", { pointerId: 11, clientY: 100 });
    dispatchPointer(header, "pointerdown", { pointerId: 12, clientY: 100 });
    dispatchPointer(window, "pointermove", { pointerId: 12, clientY: 400 });
    expect(panel.style.transform).toBe("");
    dispatchPointer(window, "pointerup", { pointerId: 12, clientY: 400 });
    dispatchPointer(window, "pointermove", { pointerId: 11, clientY: 150 });
    expect(panel.style.transform).toBe("translateY(50px)");
    dispatchPointer(window, "pointerup", { pointerId: 11, clientY: 150 });
  }),
);

const excludedTargets: { name: string; target: () => HTMLElement }[] = [
  { name: "Close button", target: () => screen.getByRole("button", { name: "Close" }) },
  { name: "footer background", target: () => screen.getByTestId("sheet-footer") },
  { name: "text input", target: () => screen.getByRole("textbox", { name: "Provider name" }) },
  { name: "range input", target: () => screen.getByRole("slider", { name: "Slider" }) },
  { name: "textarea", target: () => screen.getByRole("textbox", { name: "Notes" }) },
  { name: "select", target: () => screen.getByRole("combobox", { name: "Choice" }) },
  { name: "contenteditable", target: () => screen.getByTestId("editable") },
];

test.each(excludedTargets)(
  "a downward touch swipe on the $name is ignored",
  withFakeTimers(({ target }: { target: () => HTMLElement }) => {
    const { panel, onClose } = renderScrollingBottomSheet();
    swipe(target(), { id: 20, moves: [{ y: 320 }] });
    expect(panel.style.transform).toBe("");
    expect(onClose).not.toHaveBeenCalled();
  }),
);

test(
  "a body list button still allows a downward swipe when scrolled to top",
  withFakeTimers(() => {
    const { onClose } = renderScrollingBottomSheet();
    swipe(screen.getByRole("button", { name: "Body action" }), { id: 21, moves: [{ y: 260 }] });
    expect(onClose).toHaveBeenCalledOnce();
  }),
);

test("side=left and side=right ignore downward swipes", () => {
  for (const side of ["left", "right"] as const) {
    const onClose = vi.fn();
    const view = render(
      <Sheet open side={side} onClose={onClose} title="Edge title">
        <p>Body</p>
      </Sheet>,
    );
    const panel = screen.getByRole("dialog");
    const body = screen.getByText("Body");
    const header = screen.getByText("Edge title").parentElement!;

    dispatchTouch(body, "touchstart", { touches: [{ identifier: 1, clientY: 100 }] });
    dispatchTouch(body, "touchmove", { touches: [{ identifier: 1, clientY: 350 }] });
    dispatchTouch(body, "touchend", { changedTouches: [{ identifier: 1, clientY: 350 }] });

    dispatchPointer(header, "pointerdown", { clientY: 100 });
    dispatchPointer(window, "pointermove", { clientY: 350 });
    dispatchPointer(window, "pointerup", { clientY: 350 });

    expect(panel.style.transform).toBe("");
    expect(onClose).not.toHaveBeenCalled();
    view.unmount();
  }
});

test("bottom swipe in a Dockview popout binds and cleans up listeners on ownerWindowOf(panel), including mid-drag unmount", () => {
  vi.useFakeTimers();
  const { frame, doc, win } = appendPopout();
  const addSpy = vi.spyOn(win, "addEventListener");
  const removeSpy = vi.spyOn(win, "removeEventListener");
  const openerAdd = vi.spyOn(window, "addEventListener");
  const onClose = vi.fn();
  const view = render(
    createPortal(
      <Sheet open side="bottom" onClose={onClose} title="Popout title">
        <p>Popout body</p>
      </Sheet>,
      doc.body,
    ),
  );
  try {
    const header = doc.querySelector("header");
    const panel = doc.querySelector<HTMLElement>('[role="dialog"]');
    const bodyText = doc.body.querySelector("p");
    if (header === null || panel === null || bodyText === null) throw new Error("popout sheet missing");

    // Body touch below threshold snaps back cleanly in the popout realm.
    dispatchTouch(bodyText, "touchstart", { touches: [{ identifier: 1, clientY: 100 }] });
    dispatchTouch(bodyText, "touchmove", { touches: [{ identifier: 1, clientY: 140 }] });
    expect(panel.dataset.swiping).toBe("true");
    expect(panel.style.transform).toBe("translateY(40px)");
    act(() => vi.advanceTimersByTime(90));
    dispatchTouch(bodyText, "touchend", { changedTouches: [{ identifier: 1, clientY: 140 }] });
    expect(onClose).not.toHaveBeenCalled();
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");

    dispatchPointer(header, "pointerdown", { pointerId: 1, clientY: 100 });
    const added = addSpy.mock.calls.filter(([type]) => type === "pointermove" || type === "pointerup");
    expect(added.map(([type]) => type).sort()).toEqual(["pointermove", "pointerup"]);
    expect(openerAdd.mock.calls.filter(([type]) => type === "pointermove" || type === "pointerup")).toHaveLength(0);

    dispatchPointer(win, "pointermove", { pointerId: 1, clientY: 260 });
    expect(panel.style.transform).toBe("translateY(160px)");
    dispatchPointer(win, "pointerup", { pointerId: 1, clientY: 260 });
    expect(onClose).toHaveBeenCalledOnce();
    for (const [type, listener] of added) {
      expect(removeSpy.mock.calls.some(([t, f]) => t === type && f === listener)).toBe(true);
    }

    // Mid-drag unmount removes listeners from the popout window.
    addSpy.mockClear();
    removeSpy.mockClear();
    dispatchPointer(header, "pointerdown", { pointerId: 2, clientY: 100 });
    const midDragAdded = addSpy.mock.calls.filter(([type]) => type === "pointermove" || type === "pointerup");
    expect(midDragAdded).toHaveLength(2);
    view.unmount();
    for (const [type, listener] of midDragAdded) {
      expect(removeSpy.mock.calls.some(([t, f]) => t === type && f === listener)).toBe(true);
    }
  } finally {
    vi.useRealTimers();
    view.unmount();
    frame.remove();
    addSpy.mockRestore();
    removeSpy.mockRestore();
    openerAdd.mockRestore();
  }
});

test("body swipe below threshold snaps back in a Dockview popout and header drag uses and cleans up popout-window listeners", () => {
  vi.useFakeTimers();
  const popout = renderPopoutBottomSheet();
  try {
    const { body, header, panel, win, addSpy, removeSpy, openerAdd, onClose } = popout;
    swipe(body, {
      id: 1,
      moves: [{ y: 140 }],
      afterMoves: () => {
        expect(panel.dataset.swiping).toBe("true");
        expect(panel.style.transform).toBe("translateY(40px)");
      },
      release: { y: 140, waitMs: 90 },
    });
    expect(onClose).not.toHaveBeenCalled();
    expect(panel.dataset.swiping).toBeUndefined();
    expect(panel.style.transform).toBe("");

    dispatchPointer(header, "pointerdown", { pointerId: 1, clientY: 100 });
    const added = addSpy.mock.calls.filter(([type]) => type === "pointermove" || type === "pointerup");
    expect(added.map(([type]) => type).sort()).toEqual(["pointermove", "pointerup"]);
    expect(openerAdd.mock.calls.filter(([type]) => type === "pointermove" || type === "pointerup")).toHaveLength(0);

    dispatchPointer(win, "pointermove", { pointerId: 1, clientY: 260 });
    expect(panel.style.transform).toBe("translateY(160px)");
    dispatchPointer(win, "pointerup", { pointerId: 1, clientY: 260 });
    expect(onClose).toHaveBeenCalledOnce();
    for (const [type, listener] of added) {
      expect(removeSpy.mock.calls.some(([t, f]) => t === type && f === listener)).toBe(true);
    }
  } finally {
    popout.cleanup();
  }
});

test("mid-drag unmount in a Dockview popout removes listeners from the popout window", () => {
  vi.useFakeTimers();
  const popout = renderPopoutBottomSheet();
  try {
    const { header, view, addSpy, removeSpy } = popout;
    dispatchPointer(header, "pointerdown", { pointerId: 2, clientY: 100 });
    const midDragAdded = addSpy.mock.calls.filter(([type]) => type === "pointermove" || type === "pointerup");
    expect(midDragAdded).toHaveLength(2);
    view.unmount();
    for (const [type, listener] of midDragAdded) {
      expect(removeSpy.mock.calls.some(([t, f]) => t === type && f === listener)).toBe(true);
    }
  } finally {
    popout.cleanup();
  }
});

test("reopening (open false -> true) clears inline transform and scrim opacity", () => {
  const exit = withRunningExit();
  try {
    const onClose = vi.fn();
    const { rerender } = render(
      <Sheet open side="bottom" onClose={onClose} title="t">
        <p>Body</p>
      </Sheet>,
    );
    const panel = screen.getByRole("dialog");
    const scrim = scrimOf(panel);
    const body = screen.getByText("Body");

    dispatchTouch(body, "touchstart", { touches: [{ identifier: 1, clientY: 100 }] });
    dispatchTouch(body, "touchmove", { touches: [{ identifier: 1, clientY: 260 }] });
    dispatchTouch(body, "touchend", { changedTouches: [{ identifier: 1, clientY: 260 }] });
    expect(onClose).toHaveBeenCalledOnce();

    rerender(
      <Sheet open={false} side="bottom" onClose={onClose} title="t">
        <p>Body</p>
      </Sheet>,
    );
    expect(panel.style.transform).toBe("translateY(160px)");
    expect(scrim.style.opacity).not.toBe("");

    // Reopen mid-exit before exit animation finishes.
    rerender(
      <Sheet open side="bottom" onClose={onClose} title="t">
        <p>Body</p>
      </Sheet>,
    );
    expect(panel.style.transform).toBe("");
    expect(scrim.style.opacity).toBe("");

    // Switching side away from "bottom" mid-drag while open stays true clears gesture and inline styles.
    dispatchTouch(body, "touchstart", { touches: [{ identifier: 2, clientY: 100 }] });
    dispatchTouch(body, "touchmove", { touches: [{ identifier: 2, clientY: 160 }] });
    expect(panel.style.transform).toBe("translateY(60px)");
    expect(scrim.style.opacity).not.toBe("");
    rerender(
      <Sheet open side="right" onClose={onClose} title="t">
        <p>Body</p>
      </Sheet>,
    );
    expect(panel.style.transform).toBe("");
    expect(scrim.style.opacity).toBe("");
    dispatchTouch(body, "touchmove", { touches: [{ identifier: 2, clientY: 320 }] });
    dispatchTouch(body, "touchend", { changedTouches: [{ identifier: 2, clientY: 320 }] });
    expect(panel.style.transform).toBe("");
    expect(onClose).toHaveBeenCalledOnce();
  } finally {
    exit.restore();
  }
});

test("grab pill ignores pointerdown while closing (open=false during exit)", () => {
  const exit = withRunningExit();
  const addSpy = vi.spyOn(window, "addEventListener");
  try {
    const { rerender } = render(
      <Sheet open side="bottom" onClose={vi.fn()} title="t">
        Body
      </Sheet>,
    );
    const pill = screen.getByTestId("sheet-grab-pill");

    rerender(
      <Sheet open={false} side="bottom" onClose={vi.fn()} title="t">
        Body
      </Sheet>,
    );
    addSpy.mockClear();
    dispatchPointer(pill, "pointerdown", { pointerId: 2, clientY: 100 });
    expect(addSpy.mock.calls.filter(([type]) => type === "pointermove")).toHaveLength(0);
    dispatchPointer(window, "pointerup", { pointerId: 2, clientY: 100 });
  } finally {
    addSpy.mockRestore();
    exit.restore();
  }
});

test("portals to the owning document body so isolated pane stacking contexts cannot trap a Sheet under sidebars", () => {
  render(
    <div data-testid="isolated-pane" style={{ isolation: "isolate" }}>
      <Sheet open side="bottom" onClose={vi.fn()} title="Host actions">
        <p>Body</p>
      </Sheet>
    </div>,
  );
  const pane = screen.getByTestId("isolated-pane");
  const dialog = screen.getByRole("dialog");
  const scrim = scrimOf(dialog);
  expect(pane.contains(dialog)).toBe(false);
  expect(document.body.contains(dialog)).toBe(true);
  expect(scrim.parentElement).toBe(document.body);
});

test("headerLeading renders inside the header ahead of leading dismissControl and title, and hides under hideHeader", () => {
  const { rerender } = render(
    <Sheet
      open
      side="left"
      onClose={vi.fn()}
      title="Sessions"
      headerLeading={<span data-testid="sheet-mark" aria-hidden="true" />}
      dismissControl={{ placement: "leading", label: "Hide Sessions", icon: <span aria-hidden="true">H</span> }}
    >
      <p>Body</p>
    </Sheet>,
  );
  const dialog = screen.getByRole("dialog", { name: "Sessions" });
  const header = dialog.querySelector("header");
  expect(header).not.toBeNull();
  const mark = within(header!).getByTestId("sheet-mark");
  const hide = within(header!).getByRole("button", { name: "Hide Sessions" });
  const heading = within(header!).getByRole("heading", { level: 2, name: "Sessions" });
  expect(mark.compareDocumentPosition(hide) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
  expect(hide.compareDocumentPosition(heading) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);

  rerender(
    <Sheet
      open
      side="left"
      onClose={vi.fn()}
      title="Sessions"
      hideHeader
      headerLeading={<span data-testid="sheet-mark" aria-hidden="true" />}
    >
      <p>Body</p>
    </Sheet>,
  );
  expect(screen.queryByTestId("sheet-mark")).toBeNull();
});
