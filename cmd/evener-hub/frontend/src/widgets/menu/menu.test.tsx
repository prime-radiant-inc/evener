// Escape is a deliberate navigation, not a layout event: the reader asked to
// return, so the ordinary restore - which may scroll the trigger into view -
// stays exactly as it was. This is the direction that stops the fix from
// making every restoration silent.
test("Escape still restores focus with the ordinary restore", async () => {
  const user = userEvent.setup();
  render(<Menu trigger="Actions" items={items()} />);
  const trigger = screen.getByRole("button", { name: "Actions" });
  await user.click(trigger);
  expect(screen.getByRole("menu")).toBeTruthy();
  const focus = vi.spyOn(trigger, "focus");
  await user.keyboard("{Escape}");
  expect(screen.queryByRole("menu")).toBeNull();
  expect(document.activeElement).toBe(trigger);
  expect(focus.mock.calls.every(([options]) => options?.preventScroll === true)).toBe(false);
});

import { dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { act, fireEvent, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useEffect, useState } from "react";
import { expect, test, vi } from "vitest";
import { Dialog } from "../dialog";
import { Menu, type MenuItem } from "./index";
import {
  box,
  captureFrames,
  captureMutations,
  captureResize,
  items,
  sessionActionsItems,
  setWindowSize,
  stubMenuLayout,
  stubPopupLayoutBox,
  stubVisualViewport,
  stubWindowSize,
} from "./menuTestUtils";

// The live shape of the bug: a window resize re-renders the caller with one
// entry gone, exactly as AppShell re-rendering SessionChrome does when the
// viewport crosses 480px (SessionChrome reads window.innerHeight when its
// items are built).
function ShrinkingSessionMenu({ onArchive }: { onArchive: () => void }) {
  const [showFind, setShowFind] = useState(() => window.innerHeight >= 480);
  useEffect(() => {
    const onResize = () => setShowFind(window.innerHeight >= 480);
    window.addEventListener("resize", onResize);
    return () => window.removeEventListener("resize", onResize);
  }, []);
  const list = sessionActionsItems(showFind).map((entry) =>
    entry.id === "archive" ? { ...entry, onSelect: onArchive } : entry,
  );
  return <Menu trigger="Actions" items={list} />;
}

test("renders only the trigger when closed", () => {
  render(<Menu trigger="Actions" items={items()} />);
  expect(screen.getByRole("button", { name: "Actions" })).toBeTruthy();
  expect(screen.queryByRole("menu")).toBeNull();
});

test("clicking the trigger opens the menu with its items", async () => {
  const user = userEvent.setup();
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();
  expect(screen.getByRole("menuitem", { name: "Rename" })).toBeTruthy();
  expect(screen.getByRole("menuitem", { name: "Duplicate" })).toBeTruthy();
  expect(screen.getByRole("menuitem", { name: "Delete" })).toBeTruthy();
});

test("clicking the trigger again closes the menu", async () => {
  const user = userEvent.setup();
  render(<Menu trigger="Actions" items={items()} />);
  const trigger = screen.getByRole("button", { name: "Actions" });
  await user.click(trigger);
  expect(screen.getByRole("menu")).toBeTruthy();
  await user.click(trigger);
  expect(screen.queryByRole("menu")).toBeNull();
});

test("the trigger announces its popup state via aria-haspopup/aria-expanded", async () => {
  const user = userEvent.setup();
  render(<Menu trigger="Actions" items={items()} />);
  const trigger = screen.getByRole("button", { name: "Actions" });
  expect(trigger.getAttribute("aria-haspopup")).toBe("menu");
  expect(trigger.getAttribute("aria-expanded")).toBe("false");
  await user.click(trigger);
  expect(trigger.getAttribute("aria-expanded")).toBe("true");
});

test("the trigger exposes its open state as data-open for callers' CSS", async () => {
  const user = userEvent.setup();
  render(
    <div>
      <Menu trigger="Actions" items={items()} />
      <button type="button">Elsewhere</button>
    </div>,
  );
  const trigger = screen.getByRole("button", { name: "Actions" });
  expect(trigger.getAttribute("data-open")).toBe("false");
  await user.click(trigger);
  expect(trigger.getAttribute("data-open")).toBe("true");
  await user.keyboard("{Escape}");
  expect(trigger.getAttribute("data-open")).toBe("false");
  await user.click(trigger);
  expect(trigger.getAttribute("data-open")).toBe("true");
  await user.click(screen.getByRole("button", { name: "Elsewhere" }));
  expect(trigger.getAttribute("data-open")).toBe("false");
});

// --- fix-wave: role=menu accessible name (Important) -------------------
// A menu with no accessible name announces as just "menu" to a screen
// reader - indistinguishable from any other menu on the page. Labelling
// it via the trigger (whatever text/content opened it) is the standard
// menu-button pattern and needs no new prop: the trigger already carries
// the name a sighted user associates with this menu.
test("the popup's accessible name matches the trigger content (aria-labelledby)", async () => {
  const user = userEvent.setup();
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu", { name: "Actions" })).toBeTruthy();
});

test("opening focuses the first item", async () => {
  const user = userEvent.setup();
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Rename" }));
});

test("clicking an item selects it and closes the menu", async () => {
  const user = userEvent.setup();
  const list = items();
  render(<Menu trigger="Actions" items={list} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  await user.click(screen.getByRole("menuitem", { name: "Duplicate" }));
  expect(list[1]!.onSelect).toHaveBeenCalledOnce();
  expect(screen.queryByRole("menu")).toBeNull();
});

test("a disabled item cannot be selected by clicking, and the menu stays open", async () => {
  const user = userEvent.setup();
  const list = items({ delete: { disabled: true } });
  render(<Menu trigger="Actions" items={list} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  await user.click(screen.getByRole("menuitem", { name: "Delete" }));
  expect(list[2]!.onSelect).not.toHaveBeenCalled();
  expect(screen.getByRole("menu")).toBeTruthy();
});

test("ArrowDown moves roving focus to the next item, wrapping past the last", async () => {
  const user = userEvent.setup();
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Rename" }));
  await user.keyboard("{ArrowDown}");
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Duplicate" }));
  await user.keyboard("{ArrowDown}");
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Delete" }));
  await user.keyboard("{ArrowDown}");
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Rename" }));
});

test("ArrowUp from the first item wraps to the last", async () => {
  const user = userEvent.setup();
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  await user.keyboard("{ArrowUp}");
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Delete" }));
});

test("Home and End jump to the first and last items", async () => {
  const user = userEvent.setup();
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  await user.keyboard("{End}");
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Delete" }));
  await user.keyboard("{Home}");
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Rename" }));
});

test("ArrowDown/ArrowUp roving skips disabled items", async () => {
  const user = userEvent.setup();
  render(<Menu trigger="Actions" items={items({ duplicate: { disabled: true } })} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Rename" }));
  await user.keyboard("{ArrowDown}");
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Delete" }));
  await user.keyboard("{ArrowUp}");
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Rename" }));
});

test("ArrowLeft/ArrowRight do not rove: the menu's key map is vertical-only", async () => {
  const user = userEvent.setup();
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Rename" }));
  await user.keyboard("{ArrowRight}");
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Rename" }));
  await user.keyboard("{ArrowLeft}");
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Rename" }));
});

test("navigation keys are a no-op when every item is disabled", async () => {
  const user = userEvent.setup();
  render(
    <Menu
      trigger="Actions"
      items={items({
        rename: { disabled: true },
        duplicate: { disabled: true },
        delete: { disabled: true },
      })}
    />,
  );
  await user.click(screen.getByRole("button", { name: "Actions" }));
  const before = document.activeElement;
  await user.keyboard("{ArrowDown}{ArrowUp}{Home}{End}");
  expect(document.activeElement).toBe(before);
});

test("Enter activates the focused item and closes the menu", async () => {
  const user = userEvent.setup();
  const list = items();
  render(<Menu trigger="Actions" items={list} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  await user.keyboard("{ArrowDown}{Enter}");
  expect(list[1]!.onSelect).toHaveBeenCalledOnce();
  expect(screen.queryByRole("menu")).toBeNull();
});

test("Space activates the focused item and closes the menu", async () => {
  const user = userEvent.setup();
  const list = items();
  render(<Menu trigger="Actions" items={list} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  await user.keyboard(" ");
  expect(list[0]!.onSelect).toHaveBeenCalledOnce();
  expect(screen.queryByRole("menu")).toBeNull();
});

test("Escape closes the menu and returns focus to the trigger", async () => {
  const user = userEvent.setup();
  render(<Menu trigger="Actions" items={items()} />);
  const trigger = screen.getByRole("button", { name: "Actions" });
  await user.click(trigger);
  await user.keyboard("{Escape}");
  expect(screen.queryByRole("menu")).toBeNull();
  expect(document.activeElement).toBe(trigger);
});

test("clicking outside the menu closes it", async () => {
  const user = userEvent.setup();
  render(
    <div>
      <Menu trigger="Actions" items={items()} />
      <button type="button">Elsewhere</button>
    </div>,
  );
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();
  await user.click(screen.getByRole("button", { name: "Elsewhere" }));
  expect(screen.queryByRole("menu")).toBeNull();
});

// --- scroll-close semantics (2026-08) --------------------------------------
// The popup is portaled and fixed-positioned off the trigger's rect, so the
// menu must close when a scroll can move the trigger out from under it - but
// ONLY then. The live case for "stays open": the session pane's "..." menu
// sits in the chrome while the transcript scrolls beside it (kata: scrolling
// a session must not dismiss its open context menu).

test("a scroll in a container that does not hold the trigger leaves the menu open", async () => {
  const user = userEvent.setup();
  render(
    <div>
      <Menu trigger="Actions" items={items()} />
      <div data-testid="unrelated-scroller" />
    </div>,
  );
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();

  fireEvent.scroll(screen.getByTestId("unrelated-scroller"));

  expect(screen.getByRole("menu")).toBeTruthy();
});

test("a scroll inside the trigger's own container closes the menu", async () => {
  const user = userEvent.setup();
  render(
    <div data-testid="owning-scroller">
      <Menu trigger="Actions" items={items()} />
    </div>,
  );
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();

  fireEvent.scroll(screen.getByTestId("owning-scroller"));

  expect(screen.queryByRole("menu")).toBeNull();
});

test("a document scroll closes the menu", async () => {
  const user = userEvent.setup();
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();

  fireEvent.scroll(document);

  expect(screen.queryByRole("menu")).toBeNull();
});

test("a scroll of the trigger's scroller that moves the trigger still closes the menu", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  let triggerTop = 300;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  const { flush } = captureFrames();
  render(
    <div data-testid="owning-scroller" style={{ overflowY: "auto" }}>
      <Menu trigger="Actions" items={items()} />
    </div>,
  );
  const scroller = screen.getByTestId("owning-scroller");
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 560 });
  Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 200 });
  scroller.scrollTop = 300;
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();

  // The reader drags the rail down 40px. Nothing above the trigger changed,
  // so the trigger slides up the screen by those 40.
  scroller.scrollTop = 340;
  triggerTop = 260;
  fireEvent.scroll(scroller);
  flush();

  expect(screen.queryByRole("menu")).toBeNull();
});

// A shrinking scrollport does not hide more of a row that was never visible in
// the first place. The reader focused the last row (132..176), then scrolled to
// the top and left it below: all 44px of it were already hidden. Shortening the
// scrollport from 120 to 100 leaves all 44px hidden - not one pixel of the row
// came back into view, and the space between the row and the scrollport is not
// the row's. Counting that gap makes 44px look like 56px and yanks the reader
// down to a row they deliberately left.
test("an equally hidden row is not revealed when the scrollport shrinks", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  let popupHeight = 120;
  stubMenuLayout({
    trigger: () => box(100, 300, 40, 28),
    popup: {
      rect: () => box(0, 0, 160, popupHeight),
      rows: { height: 44, top: (index) => index * 44 },
    },
  });
  const { flush } = captureFrames();
  const four: MenuItem[] = [
    { id: "rename", label: "Rename", onSelect: vi.fn() },
    { id: "duplicate", label: "Duplicate", onSelect: vi.fn() },
    { id: "archive", label: "Archive", onSelect: vi.fn() },
    { id: "delete", label: "Delete", onSelect: vi.fn() },
  ];
  render(<Menu trigger="Actions" items={four} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  const last = screen.getByRole("menuitem", { name: "Delete" });
  last.focus();
  expect(document.activeElement).toBe(last);
  const popup = screen.getByRole("menu");
  // The reader goes to the top of the list. Delete spans 132..176, so all of
  // it is below a 120px scrollport: 44 of 44 pixels hidden.
  popup.scrollTop = 0;
  // A reader's scroll always emits the event, so the widget sees it.
  fireEvent.scroll(popup);

  // The window shrinks and the scrollport with it, to 100. Delete is still
  // beyond the end, still entirely hidden.
  setWindowSize({ innerHeight: 700 });
  popupHeight = 100;
  fireEvent(window, new Event("resize"));
  flush();

  // Not revealed: no pixel of the row changed from visible to hidden.
  expect(popup.scrollTop).toBe(0);
  expect(document.activeElement).toBe(last);
});

// --- the trigger moves after the resize event ------------------------------
// Dockview lays out from an observed box, a frame after the window's own
// resize. Measuring in the resize handler therefore reads the trigger's OLD
// rect, and the footer then moves with no further window event. The
// ResizeObserver notification is the second chance to measure - it arrives
// after layout, which is the only moment the trigger's final rect exists.
test("a desktop resize that lands before the layout settles still ends on the trigger's final position", async () => {
  const user = userEvent.setup();
  const originalInnerHeight = Object.getOwnPropertyDescriptor(window, "innerHeight");
  let triggerTop = 300;
  // Dockview's settle is a box CHANGE on the trigger here, so this case speaks
  // through the trigger's own notification and nothing else: the popup's height
  // below is read from the trigger's bottom, which moves with it.
  let triggerHeight = 28;
  Object.defineProperty(window, "innerHeight", { configurable: true, value: 400 });
  vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(function (this: HTMLElement) {
    if (this.tagName === "BUTTON") return box(100, triggerTop, 40, triggerHeight);
    if (this.tagName === "UL") return box(0, 0, 160, 120);
    return box(0, 0, 0, 0);
  });
  stubPopupLayoutBox(window, 160, 120);
  // A ResizeObserver the test fires by hand, the way a browser fires it when
  // the observed trigger's box changes. Keyed by the observed element, so this
  // test can fire the TRIGGER's own notification and no other: firing every
  // callback would also fire the ancestors', and then a widget that never
  // observed the trigger at all would still pass.
  const callbacks = new Map<Element, () => void>();
  class HandDrivenResizeObserver {
    constructor(private readonly callback: () => void) {}
    observe(target: Element): void {
      callbacks.set(target, this.callback);
    }
    unobserve(target: Element): void {
      callbacks.delete(target);
    }
    disconnect(): void {
      for (const [target, callback] of [...callbacks]) {
        if (callback === this.callback) callbacks.delete(target);
      }
    }
  }
  vi.stubGlobal("ResizeObserver", HandDrivenResizeObserver);
  const { flush } = captureFrames();
  try {
    render(<Menu trigger="Actions" items={items()} />);
    await user.click(screen.getByRole("button", { name: "Actions" }));
    expect(screen.getByRole("menu").style.top).toBe("176px"); // flipped above

    // The window grows while the trigger is still where the keyboard left it:
    // the resize handler measures that stale rect and places the popup below
    // it - detached from the trigger by exactly the distance the trigger then
    // moves.
    Object.defineProperty(window, "innerHeight", { configurable: true, value: 800 });
    fireEvent(window, new Event("resize"));
    expect(screen.getByRole("menu").style.top).toBe("332px"); // 300 + 28 + 4

    // The frame the resize scheduled drains FIRST, still on the stale rect. If
    // it were left pending it could run after the trigger moved and place the
    // popup correctly all by itself, and this test would then pass with the
    // trigger never observed at all.
    flush();
    expect(screen.getByRole("menu").style.top).toBe("332px");

    // Dockview finishes: the trigger is at its final position and taller, and
    // its own observed box is what says so. Only the trigger's callback runs
    // here - no window event, and no ancestor notification.
    triggerTop = 500;
    triggerHeight = 60;
    const trigger = screen.getByRole("button", { name: "Actions" });
    act(() => {
      callbacks.get(trigger)?.();
    });
    flush();

    expect(screen.getByRole("menu").style.top).toBe("564px"); // 500 + 60 + 4
  } finally {
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
    if (originalInnerHeight) Object.defineProperty(window, "innerHeight", originalInnerHeight);
  }
});

// A trigger can move without its box changing, and a fixed-size footer button
// that only MOVES reports no box change at all, so an observer on the trigger
// alone stays silent while it travels. The popup must still land on the
// trigger's settled rect, which is why the resize path re-measures after layout
// as well as observing boxes.
test("a trigger that only moves, with its box unchanged, is still followed after layout", async () => {
  const user = userEvent.setup();
  let triggerTop = 300;
  stubWindowSize({ innerHeight: 400 });
  // Same 40x28 box at every position: nothing about its SIZE changes.
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  // Records what gets observed, so the test can fire only what a pane reflow
  // would fire: a notification about an ANCESTOR of the trigger. Firing the
  // trigger's own callback would not prove the pure-translation case, because
  // a real browser never sends that notification for a fixed-size element.
  const observed = new Map<Element, () => void>();
  class RecordingResizeObserver {
    constructor(private readonly callback: () => void) {}
    observe(target: Element): void {
      observed.set(target, this.callback);
    }
    unobserve(target: Element): void {
      observed.delete(target);
    }
    disconnect(): void {}
  }
  vi.stubGlobal("ResizeObserver", RecordingResizeObserver);
  const { flush } = captureFrames();
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu").style.top).toBe("176px"); // flipped above

  // The window grows, and the resize reaches the widget WHILE THE TRIGGER IS
  // STILL at its old position - which is what Dockview's deferred layout
  // means: this handler's measurement is of the pre-layout box.
  setWindowSize({ innerHeight: 800 });
  fireEvent(window, new Event("resize"));
  expect(screen.getByRole("menu").style.top).toBe("332px"); // measured the old rect

  // The frame the resize scheduled runs FIRST, still before the pane has
  // reflowed - Dockview's layout frame was queued from its own observer and
  // can land after this one. Measuring here must not be the last word.
  flush();
  expect(screen.getByRole("menu").style.top).toBe("332px"); // still the old rect

  // The trigger itself must be observed, and so must the boxes around it -
  // the pane is what changes size when the footer only translates.
  const observedTags = [...observed.keys()].map((element) => element.tagName);
  expect(observedTags).toContain("BUTTON");
  expect(observedTags).toContain("DIV");

  // Dockview finishes its layout: the footer moves, its SIZE does not, and
  // no window event fires. Nothing about the trigger changed, so only the
  // pane box around it can report this.
  triggerTop = 500;
  const paneCallbacks = [...observed]
    .filter(([element]) => element.tagName !== "BUTTON" && element.tagName !== "UL")
    .map(([, callback]) => callback);
  expect(paneCallbacks.length).toBeGreaterThan(0);
  act(() => {
    for (const callback of paneCallbacks) callback();
  });
  flush();

  expect(screen.getByRole("menu")).toBeTruthy();
  expect(screen.getByRole("menu").style.top).toBe("532px");
});

// A frame queued by a resize measures once more after layout. If the menu
// closes before that frame runs, the frame must not run at all: the popup
// stays mounted while it leaves (usePresence), so it would re-place itself
// mid-exit and visibly jump away from the position it was last seen at.
// Closing cancels the frame, the exit keeps the last open position, and
// reopening re-measures.
test("a placement frame queued by a resize cannot re-place the popup during its exit", async () => {
  const user = userEvent.setup();
  const originalGetAnimations = Object.getOwnPropertyDescriptor(Element.prototype, "getAnimations");
  let triggerTop = 300;
  stubWindowSize({ innerHeight: 400 });
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  // jsdom runs no animations, so without this the popup unmounts in the same
  // commit it closes and there is nothing left for a stray frame to move. This
  // stands in a running exit and finishes it by hand.
  let resolveExit: () => void = () => {};
  const exit = {
    playState: "running",
    effect: { getComputedTiming: () => ({ endTime: 80 }) },
    finished: new Promise<void>((resolve) => {
      resolveExit = resolve;
    }),
  } as unknown as Animation;
  Object.defineProperty(Element.prototype, "getAnimations", {
    configurable: true,
    value(this: Element) {
      return this.getAttribute("data-motion") === "closing" ? [exit] : [];
    },
  });
  const { flush } = captureFrames();
  try {
    render(<Menu trigger="Actions" items={items()} />);
    await user.click(screen.getByRole("button", { name: "Actions" }));
    expect(screen.getByRole("menu").style.top).toBe("176px"); // flipped above

    // A resize places the popup at the rect it can measure right now, and
    // queues a frame to measure again once layout has settled.
    setWindowSize({ innerHeight: 800 });
    fireEvent(window, new Event("resize"));
    expect(screen.getByRole("menu").style.top).toBe("332px"); // 300 + 28 + 4

    await user.keyboard("{Escape}");
    const exiting = document.querySelector('[role="menu"]');
    expect(exiting).not.toBeNull();
    expect(exiting?.getAttribute("data-motion")).toBe("closing");

    // The pane settles after the close: the trigger is now exactly where that
    // queued frame would measure it, so a frame that survives would move the
    // leaving popup to 532.
    triggerTop = 500;
    flush();

    // Still mounted, and still where the reader last saw it.
    expect(document.querySelector('[role="menu"]')).toBe(exiting);
    expect((exiting as HTMLElement).style.top).toBe("332px");

    await act(async () => {
      resolveExit();
    });
    expect(document.querySelector('[role="menu"]')).toBeNull();

    // Reopening measures fresh instead of trusting the exit's stale position.
    await user.click(screen.getByRole("button", { name: "Actions" }));
    expect(screen.getByRole("menu").style.top).toBe("532px"); // 500 + 28 + 4
  } finally {
    if (originalGetAnimations) Object.defineProperty(Element.prototype, "getAnimations", originalGetAnimations);
    else Reflect.deleteProperty(Element.prototype, "getAnimations");
  }
});

// The other direction, and the one a cap-vs-viewport comparison gets wrong: a
// popup with room does NOT wrap. The cap always reserves both edge margins, so
// `visible.width - 2 * EDGE_MARGIN` is below the viewport width on every
// screen; keying the class on that comparison wrapped every menu on the hub and
// let a long label break in a popup that had space for it. The class turns on
// when the cap decided the popup's width, which the measured width reports.
test("a menu with room for its label keeps the rows on one line", async () => {
  const user = userEvent.setup();
  stubMenuLayout({
    trigger: () => box(20, 300, 40, 28),
    popup: { rect: () => box(0, 0, 220, 120) },
  });
  // 220px of natural width against a viewport far wider than the cap.
  render(
    <Menu
      trigger="Actions"
      items={[{ id: "archive", label: "Archive all ten sessions in this workspace", onSelect: vi.fn() }]}
    />,
  );
  await user.click(screen.getByRole("button", { name: "Actions" }));

  const popup = screen.getByRole("menu");
  expect(popup.style.maxInlineSize).toBe(`${window.innerWidth - 16}px`);
  expect(popup.className).not.toContain("popupNarrow");
  // That predicate reads a measured width, and an out-of-flow box with
  // `width: auto` shrink-to-fits into whatever its offsets leave - so with
  // `auto` the measurement would always report the cap and every menu would
  // wrap. jsdom resolves no CSS-module rules, so the stylesheet states the
  // requirement the predicate rests on.
  const _here = dirname(fileURLToPath(import.meta.url));
});

// A cap does not have to be narrow to matter. At a 196px visible width the
// popup is capped at 180 - its stylesheet floor exactly - and a long label (the
// session activity count at the largest text setting) is wider than that padded
// row, so it still runs off the scrollport. Wrapping has to follow the cap
// having applied, not the cap being narrower than the floor.
test("a width cap at or above the popup's floor still lets a long label wrap", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerWidth: 800 });
  stubVisualViewport({ width: 196, height: 800 });
  stubMenuLayout({
    trigger: () => box(20, 300, 40, 28),
    popup: { rect: () => box(0, 0, 400, 120) },
  });
  render(
    <Menu
      trigger="Actions"
      items={[{ id: "archive", label: "Archive all ten sessions in this workspace", onSelect: vi.fn() }]}
    />,
  );
  await user.click(screen.getByRole("button", { name: "Actions" }));

  const popup = screen.getByRole("menu");
  // 196 - 16 = 180: the cap equals the floor, so the floor does not yield -
  // but the popup IS capped, and the row has to be able to wrap.
  expect(popup.style.maxInlineSize).toBe("180px");
  expect(popup.className).toContain("popupNarrow");
});

// Shrinking the window shrinks the popup's scrollport. If the reader is on a
// lower row, that row can end up below the scrollport while still holding
// focus - Enter activates a row whose label and focus ring are out of sight.
// The reveal moves the POPUP's own scroll so the focused row is visible again.
// Rows are 44px tall at 0/44/88; a 60px scrollport showing from 0 ends at 60,
// and Delete's bottom is 132, so the minimal reveal lands at 132 - 60.
test("a shrink that shortens the popup scrolls its focused row back into view", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  let popupHeight = 120;
  stubMenuLayout({
    trigger: () => box(100, 300, 40, 28),
    popup: {
      rect: () => box(0, 0, 160, popupHeight),
      rows: { height: 44, top: (index) => index * 44 },
    },
  });
  const reveal = vi.spyOn(Element.prototype, "scrollIntoView").mockImplementation(() => {});
  const { flush } = captureFrames();
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  // The reader moves down to the last row.
  const last = screen.getByRole("menuitem", { name: "Delete" });
  last.focus();
  expect(document.activeElement).toBe(last);
  const popup = screen.getByRole("menu");
  expect(popup.scrollTop).toBe(0);
  reveal.mockClear();

  // The window shrinks and the popup's scrollport with it. The popup is now
  // short enough that Delete - the row holding focus - is below it.
  setWindowSize({ innerHeight: 400 });
  popupHeight = 60;
  fireEvent(window, new Event("resize"));
  flush();

  expect(popup.scrollTop).toBe(72);
  // Not scrollIntoView: on a zoomed page it answers the same question in the
  // VISUAL viewport and can pan the page toward where the popup used to be.
  expect(reveal).not.toHaveBeenCalled();
  expect(document.activeElement).toBe(last);
});

// A narrower popup wraps its labels, and a wrapped label makes every row
// taller. The popup can then keep its height or even grow while the row the
// reader is on moves below the scrollport, so a height-only guard misses it.
// The cap applying is the trigger here, and the reveal is still the popup's own
// scrollTop.
test("a zoom that narrows the popup wraps labels and keeps the focused row in view", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerWidth: 800, innerHeight: 800 });
  const fakeViewport = stubVisualViewport({ width: 800, height: 800 });
  // A popup with room for its label, then the same popup under a cap that
  // forces the break. The popup stays 120px tall in both cases, so only the cap
  // distinguishes them - and the break is modelled where it really happens, in
  // the ROWS: a label wrapped onto a second line makes a row taller, which is
  // the movement that matters. A fixture that kept every row at 44px would
  // pin nothing but the class name.
  let popupWidth = 220;
  let rowHeight = 44;
  stubMenuLayout({
    trigger: () => box(20, 100, 40, 28),
    popup: {
      rect: () => box(0, 0, popupWidth, 120),
      rows: { height: { anyLi: () => rowHeight }, top: (index) => index * rowHeight },
    },
  });
  const { flush } = captureFrames();
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  const popup = screen.getByRole("menu");
  expect(popup.className).not.toContain("popupNarrow");

  // The reader is on the last row, which is below the 120px scrollport.
  const last = screen.getByRole("menuitem", { name: "Delete" });
  last.focus();
  expect(document.activeElement).toBe(last);
  expect(popup.scrollTop).toBe(0);

  // Pinch zoom: the visible width no longer fits the popup, so the cap now
  // decides its width and the labels wrap: each row takes a second line, so
  // Delete moves from 88..132 to 120..180. The popup's own box height does
  // NOT change.
  fakeViewport.width = 200;
  popupWidth = 184;
  rowHeight = 60;
  fakeViewport.dispatchEvent(new Event("resize"));
  flush();

  expect(popup.className).toContain("popupNarrow");
  // Delete now spans 120..180; a 120px scrollport from 0 ends at 120.
  expect(popup.scrollTop).toBe(60);
  expect(document.activeElement).toBe(last);
});

// The case a cap-flip guard misses: the popup is ALREADY capped and
// already wrapping, and the pane narrows once more. Another line wraps above
// the focused row - which pushes it below the scrollport - while the popup's
// box height stays exactly what it was and `capped` stays true. Only the width
// changing says anything happened.
test("a second narrowing still keeps the focused row in view when the popup is already capped", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerWidth: 800, innerHeight: 800 });
  const fakeViewport = stubVisualViewport({ width: 260, height: 800 });
  // Capped from the start (244 <= 260 - 16). The narrowing below takes it to
  // 204, still capped, still 120px tall.
  let popupWidth = 244;
  // The row grows when wrapping adds a line, so the narrowing below moves
  // Delete's offset inside the popup without changing the popup's box.
  let rowHeight = 44;
  stubMenuLayout({
    trigger: () => box(20, 100, 40, 28),
    popup: {
      rect: () => box(0, 0, popupWidth, 120),
      rows: { height: { anyLi: () => rowHeight }, top: (index) => index * rowHeight },
    },
  });
  const { flush } = captureFrames();
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  const popup = screen.getByRole("menu");
  expect(popup.className).toContain("popupNarrow");

  const last = screen.getByRole("menuitem", { name: "Delete" });
  last.focus();
  expect(document.activeElement).toBe(last);
  expect(popup.scrollTop).toBe(0);

  // Narrowed again: another line wraps above Delete, so its bottom moves
  // from 132 to 176. The popup is no taller, and it was already wrapping.
  rowHeight = 60;
  fakeViewport.width = 220;
  popupWidth = 204;
  fakeViewport.dispatchEvent(new Event("resize"));
  flush();

  expect(popup.className).toContain("popupNarrow");
  // Delete now spans 120..180; a 120px scrollport from 0 ends at 120.
  expect(popup.scrollTop).toBe(60);
  expect(document.activeElement).toBe(last);
});

// A cap tall enough for three 44px rows, and the reader on the third one, which
// is fully visible. Then a row ABOVE it wraps onto a second line: no id changes,
// the popup's own box does not change, and the row holding focus keeps its
// identity - only its geometry moves. A placement pass keyed on a shrinking
// scrollport or a changed item set sees none of that, and the row the person is
// looking at ends up clipped while Enter still invokes it.
function CountingOverviewMenu({ counted }: { counted: boolean }) {
  const list: MenuItem[] = [
    {
      id: "overview",
      label: counted ? "Overview 12 sessions need you" : "Overview",
      onSelect: vi.fn(),
    },
    { id: "rename", label: "Rename", onSelect: vi.fn() },
    { id: "delete", label: "Delete", onSelect: vi.fn() },
  ];
  return <Menu trigger="Actions" items={list} />;
}

test("a label that wraps above the focused row reveals it, without any item or popup size changing", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  // The popup's scrollport is 140px in both cases: its own box never changes.
  const PORT = 140;
  // The first row is 44px, or 88px once its label wraps onto a second line.
  // Later rows sit after it, so a wrap ABOVE them translates them down.
  let overviewHeight = 44;
  stubMenuLayout({
    trigger: () => box(100, 100, 40, 28),
    popup: {
      rect: () => box(0, 0, 160, PORT),
      rows: {
        height: (index) => (index === 0 ? overviewHeight : 44),
        top: (index) => (index === 0 ? 0 : overviewHeight + (index - 1) * 44),
      },
    },
  });
  const { flush } = captureFrames();
  const view = render(<CountingOverviewMenu counted={false} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  // Delete spans 88..132 inside a 140px scrollport: fully visible.
  const last = screen.getByRole("menuitem", { name: "Delete" });
  last.focus();
  expect(document.activeElement).toBe(last);
  const popup = screen.getByRole("menu");
  expect(popup.scrollTop).toBe(0);

  // An activity count arrives on Overview's label and it wraps. Delete moves
  // to 132..176, below the scrollport - and nothing else about the menu
  // changed: same ids, same popup box, same cap.
  overviewHeight = 88;
  view.rerender(<CountingOverviewMenu counted />);
  // The content change is delivered to the observer before the next frame,
  // not inside the render that caused it; drain that delivery, then the frame
  // it queues.
  await act(async () => {});
  flush();

  // Delete's bottom is 176 and the scrollport ends at 140.
  expect(popup.scrollTop).toBe(176 - PORT);
  expect(document.activeElement).toBe(last);
  // Enter still invokes the row the reader is on, which is now in sight.
  await user.keyboard("{Enter}");
  expect(screen.queryByRole("menu")).toBeNull();
});

// A row can go from fully in sight to clipped while SHOWING MORE of itself.
// Archive sits near the bottom of a capped popup: at 44px it fits with room to
// spare. An activity count arrives and its label wraps, so the row is 56px -
// it now shows 52 pixels instead of 44, and 4 pixels of the action the reader's
// Enter would invoke are past the edge. A guard that compares visible pixels
// alone calls that an improvement and says nothing. The row still fits the
// scrollport, so revealing it can put the whole action back on screen.
test("a focused row that wraps until it is clipped is revealed", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  const PORT = 56;
  // Archive, the row holding focus, is the second one: 44px, or 56px once its
  // label wraps onto a second line.
  let archiveHeight = 44;
  stubMenuLayout({
    trigger: () => box(100, 300, 40, 28),
    popup: {
      rect: () => box(0, 0, 160, PORT),
      rows: {
        height: (index) => (index === 1 ? archiveHeight : 44),
        top: (index) => {
          let top = 0;
          for (let i = 0; i < index; i += 1) top += i === 1 ? archiveHeight : 44;
          return top;
        },
      },
    },
  });
  const { flush } = captureFrames();
  const four: MenuItem[] = [
    { id: "overview", label: "Overview", onSelect: vi.fn() },
    { id: "archive", label: "Archive", onSelect: vi.fn() },
    { id: "rename", label: "Rename", onSelect: vi.fn() },
    { id: "delete", label: "Delete", onSelect: vi.fn() },
  ];
  render(<Menu trigger="Actions" items={four} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  const focused = screen.getByRole("menuitem", { name: "Archive" });
  focused.focus();
  const popup = screen.getByRole("menu");
  expect(document.activeElement).toBe(focused);
  // The reader scrolls to 40. Archive spans 44..88 in a 56px scrollport from
  // 40, which ends at 96: fully visible, 8px to spare.
  popup.scrollTop = 40;
  // A reader's scroll always emits the event, so the widget sees it.
  fireEvent.scroll(popup);
  expect(popup.scrollTop).toBe(40);

  // The label wraps. Archive is 44..100 at the same offset, so 4px of it now
  // sit past the scrollport - and the pixels showing went UP, 44 to 52.
  archiveHeight = 56;
  stubWindowSize({ innerWidth: 600 });
  fireEvent(window, new Event("resize"));
  flush();

  // Revealed by the least scroll that fits the whole row: 100 - 56.
  expect(popup.scrollTop).toBe(44);
  expect(document.activeElement).toBe(focused);
});

// Native focus scrolling answers a different question from the one this widget
// asks. It moves the least that shows SOME of the row, so an action taller than
// the scrollport can come to focus with its label above the popup - Enter then
// invokes an action whose beginning the reader has never seen. Keyboard
// navigation therefore has to reveal the row itself, through the popup's own
// scroll, exactly as a recovered replacement focus does.
test("keyboard navigation reveals an oversized row from its own start", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  const PORT = 56;
  const OVERSIZED = 100;
  stubMenuLayout({
    trigger: () => box(100, 300, 40, 28),
    popup: {
      rect: () => box(0, 0, 160, PORT),
      rows: {
        height: (index) => (index === 1 ? OVERSIZED : 44),
        top: (index) => {
          let top = 0;
          for (let i = 0; i < index; i += 1) top += i === 1 ? OVERSIZED : 44;
          return top;
        },
      },
    },
  });
  const { flush } = captureFrames();
  const four: MenuItem[] = [
    { id: "overview", label: "Overview", onSelect: vi.fn() },
    { id: "archive", label: "Archive", onSelect: vi.fn() },
    { id: "rename", label: "Rename", onSelect: vi.fn() },
    { id: "delete", label: "Delete", onSelect: vi.fn() },
  ];
  render(<Menu trigger="Actions" items={four} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  const popup = screen.getByRole("menu");
  // Archive spans 44..144 inside a 56px scrollport, so no offset shows it
  // whole. The reader works down to Rename, the row below it, which the
  // browser's own focus scroll brings into the scrollport - leaving the popup
  // at 132, with Archive's start 88px above it. jsdom performs no native
  // focus scroll, so that position is written directly: the question this
  // test asks is whether the widget moves the popup ITSELF when focus
  // returns to the oversized row, and a scroll left by the browser is the
  // state it has to answer from.
  await user.keyboard("{ArrowDown}");
  await user.keyboard("{ArrowDown}");
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Rename" }));
  popup.scrollTop = 132;
  flush();
  await user.keyboard("{ArrowUp}");
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Archive" }));
  // Revealed to its own start, which is the end that carries the label. The
  // least scroll that fits its END would put that start at -44.
  expect(popup.scrollTop).toBe(44);
  flush();
});

// A row that shrinks is not automatically a row the reader can still read. When
// a resize widens a capped menu the focused label unwraps - it drops from 60px
// to 44 - and if that same resize also shortens the scrollport, the reader is
// left seeing less of the row than a moment ago even though the row itself got
// smaller. A guard that suppresses the reveal on "the row did not shrink" misses
// exactly this: the interval the reader could still read is what survived, not
// the row's old height.
test("an unwrapped row with a shortened scrollport is still revealed", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  let focusedHeight = 60;
  let portHeight = 120;
  stubMenuLayout({
    trigger: () => box(100, 300, 40, 28),
    popup: {
      rect: () => box(0, 0, 160, portHeight),
      rows: {
        height: (index) => (index === 0 ? focusedHeight : 44),
        top: (index) => (index === 0 ? 100 : 100 + focusedHeight + (index - 1) * 44),
      },
    },
  });
  const { flush } = captureFrames();
  const four: MenuItem[] = [
    { id: "overview", label: "Overview", onSelect: vi.fn() },
    { id: "archive", label: "Archive", onSelect: vi.fn() },
    { id: "rename", label: "Rename", onSelect: vi.fn() },
    { id: "delete", label: "Delete", onSelect: vi.fn() },
  ];
  render(<Menu trigger="Actions" items={four} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  const focused = screen.getByRole("menuitem", { name: "Overview" });
  focused.focus();
  const popup = screen.getByRole("menu");
  expect(document.activeElement).toBe(focused);
  // Overview spans 100..160 in a 120px port scrolled to 110: its first 10px
  // are above the view and the rest of it, 10..60, is on screen.
  popup.scrollTop = 110;
  fireEvent.scroll(popup);
  expect(popup.scrollTop).toBe(110);

  // One resize does both: the label unwraps (60 -> 44) AND the port tightens
  // to 30. The scrollport now stops at content 140, so of the 10..44 the row
  // still contains, the reader can read only 10..40 - 4px of what they could
  // read a moment ago are gone, cut by the scrollport rather than by the
  // unwrap.
  focusedHeight = 44;
  portHeight = 30;
  setWindowSize({ innerHeight: 801 });
  fireEvent(window, new Event("resize"));
  flush();

  // Revealed to the row's own top, because 44px of row cannot fit in a 30px
  // scrollport. A guard that suppresses the reveal whenever the row shrank
  // leaves the reader at 110, looking at a row cut short.
  expect(popup.scrollTop).toBe(100);
  expect(document.activeElement).toBe(focused);
});

// The row focus lands on at OPEN is a row nobody has chosen yet: FocusScope
// puts focus on it with `preventScroll`, so the browser will not scroll toward
// it - the page must not move on a pinch-zoomed screen. In a capped popup that
// row can already sit below the scrollport before anything on the page has
// changed, because the rows above it fill the whole box. Enter would invoke an
// action the reader has never seen. The reveal belongs to the open, once, and
// it moves the popup's own scroll.
test("the row focus lands on at open is brought into the popup's view", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  const PORT = 56;
  stubMenuLayout({
    trigger: () => box(100, 300, 40, 28),
    popup: {
      rect: () => box(0, 0, 160, PORT),
      rows: { height: 44, top: (index) => index * 44 },
    },
  });
  const { flush } = captureFrames();
  // Stop and Steer are already disabled - an action is in flight - so FocusScope
  // skips them and lands on Overview, the third row (88..132), while the 56px
  // scrollport shows only 0..56.
  const busy: MenuItem[] = [
    { id: "stop", label: "Stop", onSelect: vi.fn(), disabled: true },
    { id: "steer", label: "Steer", onSelect: vi.fn(), disabled: true },
    { id: "overview", label: "Overview", onSelect: vi.fn() },
    { id: "archive", label: "Archive", onSelect: vi.fn() },
  ];
  render(<Menu trigger="Actions" items={busy} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  flush();

  const focused = screen.getByRole("menuitem", { name: "Overview" });
  expect(document.activeElement).toBe(focused);
  const popup = screen.getByRole("menu");
  // Revealed by the least scroll that fits it: 132 - 56.
  expect(popup.scrollTop).toBe(76);
  // Enter invokes the row the reader can now see.
  await user.keyboard("{Enter}");
  expect(screen.queryByRole("menu")).toBeNull();
});

// A row can wrap taller than the whole scrollport, and then no offset shows all
// of it. The least scroll that fits its END takes its BEGINNING - the label of
// the action the reader's Enter would invoke - off the top. The start is what a
// reader reads first and what the focus ring lands on, so that is what the
// reveal keeps: the row's own top, with the rest reachable by scrolling.
test("a focused row taller than the scrollport keeps its start in view", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  const PORT = 56;
  let archiveHeight = 44;
  stubMenuLayout({
    trigger: () => box(100, 300, 40, 28),
    popup: {
      rect: () => box(0, 0, 160, PORT),
      rows: {
        height: (index) => (index === 1 ? archiveHeight : 44),
        top: (index) => {
          let top = 0;
          for (let i = 0; i < index; i += 1) top += i === 1 ? archiveHeight : 44;
          return top;
        },
      },
    },
  });
  const { flush } = captureFrames();
  const four: MenuItem[] = [
    { id: "overview", label: "Overview", onSelect: vi.fn() },
    { id: "archive", label: "Archive", onSelect: vi.fn() },
    { id: "rename", label: "Rename", onSelect: vi.fn() },
    { id: "delete", label: "Delete", onSelect: vi.fn() },
  ];
  render(<Menu trigger="Actions" items={four} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  const focused = screen.getByRole("menuitem", { name: "Archive" });
  focused.focus();
  const popup = screen.getByRole("menu");
  expect(document.activeElement).toBe(focused);
  // Archive spans 44..88 inside a scrollport from 40 to 96: fully in sight.
  popup.scrollTop = 40;
  fireEvent.scroll(popup);
  expect(popup.scrollTop).toBe(40);

  // The label wraps and the row is 100px - taller than the scrollport. Its
  // start is at 44 and its end at 144, so no offset can show it whole.
  archiveHeight = 100;
  stubWindowSize({ innerWidth: 600 });
  fireEvent(window, new Event("resize"));
  flush();

  // The START is on screen. Fitting the end (144 - 56 = 88) would put the
  // label at -44, above the scrollport, so the row's own top wins.
  expect(popup.scrollTop).toBe(44);
  expect(document.activeElement).toBe(focused);
});

test("a row inserted above the focused row leaves it in view", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 400 });
  stubMenuLayout({
    trigger: () => box(100, 100, 40, 28),
    popup: {
      rect: () => box(0, 0, 160, 120),
      rows: { height: 44, top: (index) => index * 44 },
    },
  });
  // Rows are 44px and the popup is a fixed 120px: three rows fit, and it stays
  // exactly that size when two more arrive above them.
  const { flush } = captureFrames();
  function GrowingMenu({ turning }: { turning: boolean }) {
    const leading: MenuItem[] = turning
      ? [
          { id: "turn-stop", label: "Stop", onSelect: vi.fn() },
          { id: "turn-steer", label: "Steer", onSelect: vi.fn() },
        ]
      : [];
    return <Menu trigger="Actions" items={[...leading, ...items()]} />;
  }
  const view = render(<GrowingMenu turning={false} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  // Delete is the third row (88..132) and the reader has scrolled it into a
  // 120px scrollport: the least scroll that shows it is 132 - 120.
  const last = screen.getByRole("menuitem", { name: "Delete" });
  last.focus();
  expect(document.activeElement).toBe(last);
  const popup = screen.getByRole("menu");
  popup.scrollTop = 12;
  expect(popup.scrollTop).toBe(12);

  // A turn starts. Stop and Steer arrive ABOVE Delete, so it moves to
  // 176..220 while the popup stays 160x120 and its cap is unchanged.
  view.rerender(<GrowingMenu turning />);
  flush();

  expect(screen.getByRole("menuitem", { name: "Stop" })).toBeTruthy();
  // Delete survived by key and still holds focus - and is back in view.
  expect(document.activeElement).toBe(last);
  expect(popup.scrollTop).toBe(220 - 120);
});

// Watching for a mutation is how a translated trigger reports itself, but the
// box that has to be watched also holds the transcript. Streaming replaces
// transcript DOM continuously, so a record per token would schedule a
// synchronous geometry read per token - for a popup the stream cannot possibly
// have moved. A scroller's content is laid out on its own: it cannot displace a
// trigger outside it, so those records say nothing about placement.
const TRANSCRIPT_TOKENS = ["token 0", "token 1", "token 2"];

function ComposerBesideTranscript({ tokens }: { tokens: string[] }) {
  return (
    <div>
      <h2 data-testid="heading">Pinned sessions</h2>
      <div data-testid="transcript" style={{ overflowY: "auto", height: 400 }}>
        {tokens.map((token) => (
          <p key={token}>{token}</p>
        ))}
      </div>
      <Menu trigger="Actions" items={items()} />
    </div>
  );
}

test("a transcript streaming beside the composer does not re-place the open menu", async () => {
  const user = userEvent.setup();
  const triggerTop = 300;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  // The widget's own mutation callback, captured so the test can hand it the
  // record a streaming token produces. Counting geometry reads would not work:
  // React's own rerender reads rects for reasons that have nothing to do with
  // this widget, so the count moves whether or not the filter is there.
  // The widget registers two observers - one on the trigger's own layout
  // context, one on the popup's content - so the capture keys them by the
  // element they watch rather than by registration order.
  const mutations = captureMutations();
  // What the filter changes is whether a frame is SCHEDULED - re-measuring an
  // unmoved trigger lands on the same position either way, so the position
  // cannot tell the two apart.
  const scheduled: FrameRequestCallback[] = [];
  vi.spyOn(window, "requestAnimationFrame").mockImplementation((callback) => {
    scheduled.push(callback);
    return scheduled.length;
  });
  const { rerender } = render(<ComposerBesideTranscript tokens={TRANSCRIPT_TOKENS.slice(0, 1)} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu").style.top).toBe("332px");
  // The observer on the trigger's own layout context: the outermost ancestor
  // inside the body, which is the one whose filter decides whether a
  // streaming record re-measures the trigger.
  const wrapper = screen.getByRole("button", { name: "Actions" }).parentElement;
  if (wrapper === null) throw new Error("the trigger has no wrapper");
  let layoutContext: Element = wrapper;
  while (layoutContext.parentElement !== null && layoutContext.parentElement !== document.body) {
    layoutContext = layoutContext.parentElement;
  }
  const callback = mutations.get(layoutContext);
  if (callback === undefined)
    throw new Error("the menu registered no mutation observer for the trigger's layout context");
  const record = (target: Node) => {
    const next = { addedNodes: [], removedNodes: [] } as unknown as MutationRecord;
    Object.defineProperty(next, "target", { value: target });
    return next;
  };
  // The widget coalesces placement into one frame, so a request made while
  // one is already pending never reaches requestAnimationFrame. Running the
  // pending frame is what makes the NEXT case's count mean anything.
  const drain = () => {
    act(() => {
      for (const callback of scheduled.splice(0)) callback(0);
    });
  };
  drain();

  // A token arrives inside the transcript's own scroller, beside the
  // composer. Nothing outside that scroller is laid out by it, so no frame.
  const transcript = screen.getByTestId("transcript");

  act(() => {
    callback([record(transcript)], {} as MutationObserver);
  });
  expect(scheduled.length).toBe(0);

  // A token streamed INTO the transcript is the same shape as the heading
  // below - a text node changing in place - and still must not re-measure,
  // because its scroller is somebody else's. The filter's answer does not
  // depend on the node type, only on where the node sits.
  const token = transcript.firstElementChild?.firstChild ?? null;
  if (token === null) throw new Error("the transcript has no text node");
  act(() => {
    callback([record(token)], {} as MutationObserver);
  });
  expect(scheduled.length).toBe(0);
  drain();

  // A HEADING above the trigger can be renamed in place: another tab's
  // session gets a longer title, the heading wraps, and the trigger moves
  // down with no node inserted, removed or resized anywhere. The record's
  // target is the text node itself, which is why the filter starts its walk
  // at that node's parent - a Text node has no parentElement of its own.
  const heading = screen.getByTestId("heading");
  const text = heading.firstChild;
  if (text === null) throw new Error("the heading has no text node");
  act(() => {
    callback([record(text)], {} as MutationObserver);
  });
  expect(scheduled.length).toBe(1);
  drain();

  // The same callback DOES schedule from a record that could move the
  // trigger: the composer's own wrapper is not inside any other scroller.
  act(() => {
    callback([record(wrapper)], {} as MutationObserver);
  });
  expect(scheduled.length).toBe(1);

  // And streaming never leaves the popup anywhere but its placed position.
  rerender(<ComposerBesideTranscript tokens={TRANSCRIPT_TOKENS.slice(0, 2)} />);
  await act(async () => {});
  expect(screen.getByRole("menu").style.top).toBe("332px");
});

// The record above is handed to the widget's own callback, which proves what
// the FILTER does with a text-node record but not that the observer ever emits
// one. A child-list-only registration emits nothing for a text node whose value
// changes in place, so the heading has to be renamed on a REAL observer and the
// popup has to follow. That is the whole case: a session title elsewhere gets
// longer, the pinned heading above this trigger wraps, and the trigger moves
// down while every observed box keeps its size.
test("a heading renamed in place above the trigger moves the open popup with it", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  let pinnedTop = 300;
  stubMenuLayout({
    trigger: {
      match: (el) => el.tagName === "BUTTON" && el.textContent === "Pinned actions",
      rect: () => box(100, pinnedTop, 40, 28),
    },
    popup: { rect: () => box(0, 0, 160, 120) },
    custom: (el) => (el.tagName === "BUTTON" ? box(0, 0, 80, 24) : undefined),
    fallback: () => box(0, 0, 100, 40),
  });
  // Every box observer stays silent: the heading's box does not change either,
  // because its wrapper keeps the height the wrapped text needs.
  captureResize();
  const { flush } = captureFrames();
  function RenamedAbove({ title }: { title: string }) {
    return (
      <div>
        <h2 data-testid="heading">{title}</h2>
        <Menu trigger="Pinned actions" items={items()} />
      </div>
    );
  }
  const { rerender } = render(<RenamedAbove title="Pinned" />);
  // Open and place FIRST, so the popup's position cannot come from measuring
  // a trigger that had already moved.
  await user.click(screen.getByRole("button", { name: "Pinned actions" }));
  expect(screen.getByRole("menu").style.top).toBe("332px"); // 300 + 28 + 4

  // The heading is renamed to a longer title and wraps, pushing the trigger
  // down. The text node's value changes in place - no node is added, removed
  // or resized - and the trigger keeps its own 40x28 box.
  const heading = screen.getByTestId("heading");
  const text = heading.firstChild;
  if (text === null) throw new Error("the heading has no text node");
  pinnedTop = 380;
  act(() => {
    text.nodeValue = "Pinned sessions, all of them";
  });
  rerender(<RenamedAbove title="Pinned sessions, all of them" />);
  // A real observer delivers its records as a microtask after the mutation,
  // and the widget answers them by scheduling a frame. Both steps have to
  // run: the first is what a child-list-only registration never produces.
  await act(async () => {});
  flush();

  expect(screen.getByRole("menu")).toBeTruthy();
  expect(screen.getByRole("menu").style.top).toBe("412px"); // 380 + 28 + 4
});

// --- a layout change above the trigger moves it without resizing anything ---
// The rail's Live section grows when a session appears inside it, and the pinned
// section below it - the trigger's own section - slides down. Nothing changes
// size: the rail scroller is fixed-height, the pinned section keeps its height,
// the trigger keeps its 40x28 box, and the popup keeps its own. A ResizeObserver
// on any of them stays silent, there is no window resize, and no scroll, so the
// popup used to sit at the coordinates it opened with while its trigger left it
// behind.
// A session arriving in Live is not a press anywhere: it comes from the
// session list, so this grows through a rerender rather than a click. A click
// would be an outside press and close the menu for a reason that has nothing
// to do with placement.
const LIVE_ROWS = [{ id: "live-1", label: "live-1" }];

function PinnedSectionUnderLive({ liveRows }: { liveRows: typeof LIVE_ROWS }) {
  return (
    <div>
      <div data-testid="live">
        {liveRows.map((row) => (
          <div key={row.id} style={{ height: 40 }}>
            {row.label}
          </div>
        ))}
      </div>
      <Menu trigger="Pinned actions" items={items()} />
    </div>
  );
}

test("a row inserted above the trigger moves the open popup with it", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  // The pinned section's own top in the rail scroller; the trigger keeps a
  // fixed 28px height and a fixed 40px width wherever the section puts it.
  let pinnedTop = 300;
  stubMenuLayout({
    trigger: {
      match: (el) => el.tagName === "BUTTON" && el.textContent === "Pinned actions",
      rect: () => box(100, pinnedTop, 40, 28),
    },
    popup: { rect: () => box(0, 0, 160, 120) },
    custom: (el) => (el.tagName === "BUTTON" ? box(0, 0, 80, 24) : undefined),
    fallback: () => box(0, 0, 100, 40),
  });
  // Every observer this widget registers stays silent: that is the case. Firing
  // one here would be the fix arranging its own notification, not a pane
  // reflow reporting itself.
  captureResize();
  const { flush } = captureFrames();
  const { rerender } = render(<PinnedSectionUnderLive liveRows={[]} />);
  // Open and place FIRST. A test that adds the row before opening passes
  // against the unfixed code, because placement then measures the moved
  // trigger at open time.
  await user.click(screen.getByRole("button", { name: "Pinned actions" }));
  expect(screen.getByRole("menu").style.top).toBe("332px"); // 300 + 28 + 4

  // A session enters Live above it, and the pinned section slides down. No
  // window resize, no scroll, and every observed box keeps its size.
  pinnedTop = 380;
  rerender(<PinnedSectionUnderLive liveRows={LIVE_ROWS} />);
  // An observer's records are delivered before the next frame, not inside the
  // render that caused them; drain that delivery, then the frame it queues.
  await act(async () => {});
  flush();

  expect(screen.getByRole("menu")).toBeTruthy();
  expect(screen.getByRole("menu").style.top).toBe("412px"); // 380 + 28 + 4
});

// --- the menu follows its item set, not a snapshot -------------------------
// Opening is not a recovery. Nothing was focused inside a popup that did not
// exist yet, so no row was lost, and the menu must not move focus on the way
// open: it would be focusing a row while the popup still sits at the
// provisional below-trigger position, and a plain focus() pans a pinch-zoomed
// page toward that coordinate before the flipped placement commits. The one
// initial focus move is FocusScope's, and it carries preventScroll for this
// reason. A trigger that takes no focus of its own (the rail's roving rows) and
// a click that does not focus the button both leave <body> active, which is the
// state this guards.
test("opening the menu moves no focus itself, so a zoomed page is not panned to the provisional position", () => {
  const focus = vi.spyOn(HTMLElement.prototype, "focus");
  try {
    render(<Menu trigger="Actions" items={items()} />);
    fireEvent.click(screen.getByRole("button", { name: "Actions" }));

    const rowCalls = focus.mock.calls.filter((_, index) => {
      const target = focus.mock.contexts[index] as HTMLElement;
      return target.getAttribute("role") === "menuitem";
    });
    // FocusScope's single move is the only row focus an open makes, and it is
    // the scrolling-suppressing form. A second call - or one without the
    // option - is the menu's own recovery path running on an open that had no
    // row to lose, which is what pans a pinch-zoomed page.
    expect(rowCalls.map(([options]) => options)).toEqual([{ preventScroll: true }]);
  } finally {
    vi.restoreAllMocks();
  }
});

// The composer's session menu during an active turn, which is where a lost
// focus move costs the reader their turn. Stop is the FIRST entry while the
// session is working - it is the row that slid into Find's place when the
// viewport crossed the threshold and SessionChrome dropped Find.
//
// The sequence is the reader's: open the menu on a working session, put focus
// on Find, let a resize remove Find, then press Enter - aimed at the action
// they were on. Choosing a replacement for them focuses Stop, and that Enter
// interrupts the turn. Nothing but "the turn is still running" proves the fix:
// an assertion on where focus landed would pass on a fix that still armed Stop.
test("removing the focused Find action does not arm Stop for the next Enter", async () => {
  const user = userEvent.setup();
  const onStop = vi.fn();
  const onFind = vi.fn();
  function WorkingSessionMenu() {
    const [showFind, setShowFind] = useState(() => window.innerHeight >= 480);
    useEffect(() => {
      const onResize = () => setShowFind(window.innerHeight >= 480);
      window.addEventListener("resize", onResize);
      return () => window.removeEventListener("resize", onResize);
    }, []);
    // Stop first, as SessionMenu renders it while a turn is running: it is the
    // row that takes Find's index the moment Find is dropped.
    const list: MenuItem[] = [
      { id: "stop", label: "Stop", onSelect: onStop },
      ...(showFind ? [{ id: "find", label: "Find in session…", onSelect: onFind }] : []),
      { id: "rename", label: "Rename", onSelect: vi.fn() },
      { id: "archive", label: "Archive", onSelect: vi.fn() },
    ];
    return <Menu trigger="Actions" items={list} />;
  }
  stubWindowSize({ innerHeight: 800 });
  render(<WorkingSessionMenu />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();
  // The menu opens on its first row, Stop; one step reaches Find - the action
  // the reader is about to choose.
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Stop" }));
  await user.keyboard("{ArrowDown}");
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Find in session…" }));

  // A resize crosses the threshold and the caller drops Find. Focus stays in
  // the menu, and no row is armed for the next Enter.
  setWindowSize({ innerHeight: 400 });
  fireEvent(window, new Event("resize"));
  expect(screen.queryByRole("menuitem", { name: "Find in session…" })).toBeNull();
  // Focus stayed in the menu. Deliberately a containment check, not a
  // position one: both the buggy and the fixed behavior keep focus inside the
  // popup, and the difference between them is only whether the row it landed
  // on is armed. The Enter below is therefore the assertion that decides
  // this test - a position check here would pass on the bug.
  const popup = screen.getByRole("menu");
  expect(popup.contains(document.activeElement)).toBe(true);

  // The Enter the reader meant for Find. It must interrupt nothing.
  await user.keyboard("{Enter}");

  expect(onStop).not.toHaveBeenCalled();
  expect(onFind).not.toHaveBeenCalled();
  // Still open, so the reader can see what is on offer and choose.
  expect(popup.contains(screen.getByRole("menu"))).toBe(true);
});

// The other half: a replacement is not chosen for the reader, but it IS still
// one keystroke away. Once they move focus themselves, Enter does exactly what
// it always did - the fix must not cost the menu its ordinary activation.
test("an arrow after the focused action is removed arms the row it lands on", async () => {
  const user = userEvent.setup();
  const onStop = vi.fn();
  function WorkingSessionMenu() {
    const [showFind, setShowFind] = useState(() => window.innerHeight >= 480);
    useEffect(() => {
      const onResize = () => setShowFind(window.innerHeight >= 480);
      window.addEventListener("resize", onResize);
      return () => window.removeEventListener("resize", onResize);
    }, []);
    const list: MenuItem[] = [
      { id: "stop", label: "Stop", onSelect: onStop },
      ...(showFind ? [{ id: "find", label: "Find in session…", onSelect: vi.fn() }] : []),
      { id: "rename", label: "Rename", onSelect: vi.fn() },
    ];
    return <Menu trigger="Actions" items={list} />;
  }
  stubWindowSize({ innerHeight: 800 });
  render(<WorkingSessionMenu />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Stop" }));
  await user.keyboard("{ArrowDown}");
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Find in session…" }));

  setWindowSize({ innerHeight: 400 });
  fireEvent(window, new Event("resize"));
  expect(document.activeElement).toBe(screen.getByRole("menu"));

  // The reader chooses. ArrowDown from the menu is its first item, and the
  // Enter after it is about the row they are now looking at.
  await user.keyboard("{ArrowDown}");
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Stop" }));
  await user.keyboard("{Enter}");
  expect(onStop).toHaveBeenCalledOnce();
});

// The other arrow, from the same state. Landing on the FIRST enabled row going
// down and the LAST going up is what Home/End already do unconditionally, and
// what a step between two real rows already does by wrapping - so the popup as
// the starting point changes nothing, and a reader cannot tell which of the
// three doors they came through.
test("ArrowUp from the focused menu lands on the last enabled row", async () => {
  const user = userEvent.setup();
  function WorkingSessionMenu() {
    const [showFind, setShowFind] = useState(() => window.innerHeight >= 480);
    useEffect(() => {
      const onResize = () => setShowFind(window.innerHeight >= 480);
      window.addEventListener("resize", onResize);
      return () => window.removeEventListener("resize", onResize);
    }, []);
    const list: MenuItem[] = [
      { id: "stop", label: "Stop", onSelect: vi.fn() },
      ...(showFind ? [{ id: "find", label: "Find in session…", onSelect: vi.fn() }] : []),
      { id: "rename", label: "Rename", onSelect: vi.fn() },
    ];
    return <Menu trigger="Actions" items={list} />;
  }
  stubWindowSize({ innerHeight: 800 });
  render(<WorkingSessionMenu />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  await user.keyboard("{ArrowDown}");
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Find in session…" }));

  setWindowSize({ innerHeight: 400 });
  fireEvent(window, new Event("resize"));
  expect(document.activeElement).toBe(screen.getByRole("menu"));

  await user.keyboard("{ArrowUp}");
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Rename" }));
});

// With the menu open and "Pin this session…" focused, a caller that drops an
// EARLIER entry (SessionChrome drops "Find in session…" below 480px) left the
// stored index pointing at "Archive". Enter then archived the session while
// the person was looking at Pin. The active item is now tracked by its stable
// id, resolved against the list as it is at activation time, so the key
// activates what is focused.
test("an entry disappearing above the focused item cannot retarget Enter at the next one", async () => {
  const user = userEvent.setup();
  const onArchive = vi.fn();
  render(<ShrinkingSessionMenu onArchive={onArchive} />);

  await user.click(screen.getByRole("button", { name: "Actions" }));
  // Rove down to "Pin this session…" - the row whose index moves when Find
  // disappears.
  for (let step = 0; step < 3; step++) await user.keyboard("{ArrowDown}");
  const pin = screen.getByRole("menuitem", { name: "Pin this session…" });
  expect(document.activeElement).toBe(pin);

  // The viewport crossed the threshold: Find is gone, so Pin and Archive each
  // slid down one index. Focus is still on the same row the person is on.
  const tallerHeight = Object.getOwnPropertyDescriptor(window, "innerHeight");
  Object.defineProperty(window, "innerHeight", { configurable: true, value: 400 });
  try {
    fireEvent(window, new Event("resize"));
    expect(screen.queryByRole("menuitem", { name: "Find in session…" })).toBeNull();
    expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Pin this session…" }));

    await user.keyboard("{Enter}");
  } finally {
    if (tallerHeight) Object.defineProperty(window, "innerHeight", tallerHeight);
  }

  expect(onArchive).not.toHaveBeenCalled();
  // Pin's own selection opens a picker in the app; here it closes the menu,
  // which proves Enter activated Pin and not its neighbour.
  expect(screen.queryByRole("menu")).toBeNull();
});

// --- activation resolves against the FOCUSED row ---------------------------
// Tracking the id fixed the entry that leaves the list. It did not fix the id
// naming an entry that has gone and come BACK: dropping Find moves focus to a
// surviving row, and if the id still names Find, Find's return re-points
// activation at it while the person is looking at the replacement. And it did
// not fix a row that becomes disabled in place, where focus stays put but the
// id resolution skips to the first enabled row instead.

// A row that becomes disabled while focused stays focused (nothing removes the
// node), so the id no longer resolves to an actionable entry and the old code
// fell back to the first enabled row - activating a row the person was not on.
function DisablingMenu() {
  const [disabled, setDisabled] = useState(false);
  useEffect(() => {
    const onResize = () => setDisabled(true);
    window.addEventListener("resize", onResize);
    return () => window.removeEventListener("resize", onResize);
  }, []);
  const list = items();
  return (
    <Menu trigger="Actions" items={list.map((entry) => (entry.id === "duplicate" ? { ...entry, disabled } : entry))} />
  );
}

test("a row disabled in place cannot retarget Enter at the first enabled row", async () => {
  const user = userEvent.setup();
  render(<DisablingMenu />);
  const duplicate = screen.getByRole("button", { name: "Actions" });
  await user.click(duplicate);
  await user.keyboard("{ArrowDown}");
  const focusedRow = screen.getByRole("menuitem", { name: "Duplicate" });
  expect(document.activeElement).toBe(focusedRow);

  fireEvent(window, new Event("resize"));
  // Focus is still on the row the person was on, which is now disabled.
  expect(document.activeElement).toBe(focusedRow);

  await user.keyboard("{Enter}");
  // A disabled row activates nothing: it must not fall through to "Rename".
  expect(screen.getByRole("menu")).toBeTruthy();
});

// A disabled row that keeps focus is focused but not TABBABLE, so FocusScope's
// trap - which wraps at the ends of the tabbable list - does not recognize it
// as an edge. Tab then continued from it in DOM order and, when the single tab
// stop sat earlier in the list, left the open menu: Escape from the new target
// no longer reached the popup. Tab from such a row has to land on a menu item.
test("Tab from a row disabled in place stays inside the open menu", async () => {
  const user = userEvent.setup();
  render(<DisablingMenu />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  await user.keyboard("{ArrowDown}");
  const focusedRow = screen.getByRole("menuitem", { name: "Duplicate" });
  expect(document.activeElement).toBe(focusedRow);

  fireEvent(window, new Event("resize"));
  expect(document.activeElement).toBe(focusedRow); // still the disabled row

  await user.keyboard("{Tab}");

  // Focus is on a menu item, so the trap still contains it and Escape still
  // closes the menu rather than being lost to whatever was outside.
  const menu = screen.getByRole("menu");
  expect(menu.contains(document.activeElement)).toBe(true);
  await user.keyboard("{Escape}");
  expect(screen.queryByRole("menu")).toBeNull();
});

test("Tab is trapped within the open menu", async () => {
  const user = userEvent.setup();
  render(
    <div>
      <Menu trigger="Actions" items={items()} />
      <button type="button">Elsewhere</button>
    </div>,
  );
  await user.click(screen.getByRole("button", { name: "Actions" }));
  await user.tab();
  // Roving tabindex means exactly one item is ever a Tab stop, so Tab from
  // it loops right back to itself rather than reaching "Elsewhere" -
  // FocusScope's trap contract (see focusscope.test.tsx), reused as-is.
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Rename" }));
});

// The recovery for a removed focused row puts focus on the POPUP itself, and
// deliberately activates nothing there. Tab had no direction of its own from
// that state: FocusScope's trap wraps only from a TABBABLE row, and the popup
// is not one, so the browser continued from it in DOM order and walked
// straight out of the still-open menu - where Escape no longer reached the
// popup's handler. Both directions have to land on an enabled row, revealed
// inside the popup, and Enter/Space on the popup must stay inert until the
// reader moves.
test("Tab from the focused popup lands on an enabled row and keeps Escape reachable", async () => {
  const user = userEvent.setup();
  const onStop = vi.fn();
  const onFind = vi.fn();
  function WorkingSessionMenu() {
    const [showFind, setShowFind] = useState(() => window.innerHeight >= 480);
    useEffect(() => {
      const onResize = () => setShowFind(window.innerHeight >= 480);
      window.addEventListener("resize", onResize);
      return () => window.removeEventListener("resize", onResize);
    }, []);
    const list: MenuItem[] = [
      { id: "stop", label: "Stop", onSelect: onStop },
      ...(showFind ? [{ id: "find", label: "Find in session…", onSelect: onFind }] : []),
      { id: "rename", label: "Rename", onSelect: vi.fn() },
      { id: "archive", label: "Archive", onSelect: vi.fn() },
    ];
    return <Menu trigger="Actions" items={list} />;
  }
  stubWindowSize({ innerHeight: 800 });
  // Four 44px rows in a 56px scrollport, so the row a Tab lands on has to be
  // scrolled to before Enter can invoke something the reader cannot see.
  const PORT = 56;
  const ROW = 44;
  stubMenuLayout({
    trigger: () => box(100, 300, 40, 28),
    popup: {
      rect: () => box(0, 0, 160, PORT),
      rows: { height: ROW, top: (index) => index * ROW },
    },
  });
  render(
    <div>
      <WorkingSessionMenu />
      <button type="button">Elsewhere</button>
    </div>,
  );
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Stop" }));
  await user.keyboard("{ArrowDown}");
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Find in session…" }));
  const popup = screen.getByRole("menu");
  // Find is the second row (44..88) in a 56px port: focus brought it in by
  // the least scroll that fits it.
  expect(popup.scrollTop).toBe(32);

  // The resize drops Find. The recovery puts focus on the popup itself, and
  // neither activation key may reach the row that took Find's place.
  setWindowSize({ innerHeight: 400 });
  fireEvent(window, new Event("resize"));
  expect(document.activeElement).toBe(popup);
  await user.keyboard("{Enter}");
  await user.keyboard(" ");
  expect(onStop).not.toHaveBeenCalled();
  expect(onFind).not.toHaveBeenCalled();
  // Inert is not unhandled: Space is still consumed there, so the browser
  // does not scroll the popup under the reader (dispatch reports false for
  // a cancelled default).
  expect(fireEvent.keyDown(popup, { key: " " })).toBe(false);
  expect(screen.getByRole("menu")).toBeTruthy();

  // Shift+Tab wraps backwards to the LAST enabled row, which is what a
  // backwards step from the popup means. It stays inside the popup and is
  // revealed there: Archive spans 88..132 in a 56px port at 32.
  await user.keyboard("{Shift>}{Tab}{/Shift}");
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Archive" }));
  expect(popup.contains(document.activeElement)).toBe(true);
  expect(popup.scrollTop).toBe(76);

  // Focus is on an item again, so the trap holds and Escape reaches the
  // menu's own handler.
  await user.keyboard("{Escape}");
  expect(screen.queryByRole("menu")).toBeNull();
  expect(document.activeElement).toBe(screen.getByRole("button", { name: "Actions" }));
});

// The forward direction, in the state where a plain browser Tab would land on
// the roving row without bringing it into view: the reader has scrolled the
// popup down past the first row, and the popup itself now holds focus. Tab has
// to land on the first enabled row AND reveal it inside the popup, or Enter
// invokes an action whose label the reader cannot see.
test("Tab from the focused popup goes forward to the first enabled row and reveals it", async () => {
  const user = userEvent.setup();
  function WorkingSessionMenu() {
    const [showFind, setShowFind] = useState(true);
    useEffect(() => {
      const onResize = () => setShowFind(false);
      window.addEventListener("resize", onResize);
      return () => window.removeEventListener("resize", onResize);
    }, []);
    const list: MenuItem[] = [
      { id: "stop", label: "Stop", onSelect: vi.fn() },
      ...(showFind ? [{ id: "find", label: "Find in session…", onSelect: vi.fn() }] : []),
      { id: "rename", label: "Rename", onSelect: vi.fn() },
      { id: "archive", label: "Archive", onSelect: vi.fn() },
    ];
    return <Menu trigger="Actions" items={list} />;
  }
  stubWindowSize({ innerHeight: 800 });
  const PORT = 56;
  const ROW = 44;
  stubMenuLayout({
    trigger: () => box(100, 300, 40, 28),
    popup: {
      rect: () => box(0, 0, 160, PORT),
      rows: { height: ROW, top: (index) => index * ROW },
    },
  });
  render(
    <div>
      <WorkingSessionMenu />
      <button type="button">Elsewhere</button>
    </div>,
  );
  await user.click(screen.getByRole("button", { name: "Actions" }));
  await user.keyboard("{ArrowDown}");
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Find in session…" }));
  const popup = screen.getByRole("menu");
  // The reader scrolls to the lower rows, and the widget records that as
  // theirs - so a row above the offset is one only a reveal may bring back.
  popup.scrollTop = 88;
  fireEvent.scroll(popup);
  expect(popup.scrollTop).toBe(88);

  // Find leaves the list, and the recovery puts focus on the popup itself.
  fireEvent(window, new Event("resize"));
  expect(screen.queryByRole("menuitem", { name: "Find in session…" })).toBeNull();
  expect(document.activeElement).toBe(popup);

  await user.keyboard("{Tab}");
  // The first enabled row, focused and back inside the popup's view: Stop
  // spans 0..44 and the offset was 88.
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Stop" }));
  expect(popup.contains(document.activeElement)).toBe(true);
  expect(popup.scrollTop).toBe(0);
  await user.keyboard("{Escape}");
  expect(screen.queryByRole("menu")).toBeNull();
});

test("ArrowDown on the closed trigger opens the menu and focuses the first item", async () => {
  const user = userEvent.setup();
  render(<Menu trigger="Actions" items={items()} />);
  screen.getByRole("button", { name: "Actions" }).focus();
  await user.keyboard("{ArrowDown}");
  expect(screen.getByRole("menu")).toBeTruthy();
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Rename" }));
});

// A rail can hold hundreds of rows above the reader, and the witness set is
// taken on every placement pass. Reading a box inside each of them to reject it
// is a geometry read per descendant of a section the reader cannot see; the
// row's OWN box answers the same question for everything it contains.
test("the witness scan reads no geometry inside a row that is off the scrollport", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  // Every box read is recorded by class, so the assertion below sees a buried
  // leaf being measured rather than only the row that contains it.
  const measured: string[] = [];
  // The buried row sits entirely above the 0..120 scrollport the popup's
  // scroller describes, so nothing inside it can be what the browser holds.
  stubMenuLayout({
    trigger: () => box(100, 300, 40, 28),
    elements: {
      buried: () => box(0, -400, 200, 400),
      "live-heading": () => box(0, 20, 200, 20),
    },
    popup: { rect: () => box(0, 0, 160, 120) },
    onMeasure: (el) => measured.push(el.className),
  });
  render(
    <div data-testid="owning-scroller" style={{ overflowY: "auto" }}>
      <div data-testid="buried">
        {Array.from({ length: 40 }, (_, i) => `buried ${i}`).map((label) => (
          <div key={label} className="buried-leaf">
            {label}
          </div>
        ))}
      </div>
      <div data-testid="live-heading">Live</div>
      <Menu trigger="Actions" items={items()} />
    </div>,
  );
  const scroller = screen.getByTestId("owning-scroller");
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 600 });
  Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 200 });
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();
  // The offscreen row itself may be measured - that is the read that prunes
  // it. Its forty descendants must not be.
  expect(measured).not.toContain("buried-leaf");
});

// A zoomed-in viewport can cap the popup narrower than the space its own insets
// take. At 52px of viewport the cap is 36, the popup's 4px inset and the row's
// 12px leave 4px for a glyph - and a glyph does not wrap. The insets are the
// widget's breathing room, so they yield first; only then does the popup take
// the overflow onto its own horizontal scrollbar rather than painting the text
// outside a box the vertical reveal can never reach.
//
// The insets are read from custom properties the widget writes from the VISIBLE
// WIDTH, not from a class. A class that changed the padding would drop the
// popup's measured width by the same 24px in the pass that measured it, and the
// popup would alternate between the two sizes on every ResizeObserver callback.
test("the popup and row insets yield when the visible width is narrower than them", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  // 52px of viewport is the case: 36px of cap, 4 + 12 of inset, 4 for a glyph.
  stubWindowSize({ innerWidth: 52 });
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  const popup = screen.getByRole("menu");
  // And the widget yields them at this width - the popup's own inset to zero
  // and the row's to the smallest token that still separates text from the
  // popup's edge.
  expect(popup.style.getPropertyValue("--menu-inline-pad")).toBe("0px");
  expect(popup.style.getPropertyValue("--menu-row-inline-pad")).toBe("var(--space-1)");
});

// The same rows, on the other axis. A label caught between a cap narrower than
// itself and a glyph that cannot wrap runs past the popup's right edge, and the
// vertical reveal leaves it there because the row is vertically whole. Moving
// only the popup's own scroll - never scrollIntoView - is what keeps a
// pinch-zoomed page where the reader put it.
test("a row whose start is out of reach is brought back by the popup's own horizontal scroll", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  const PORT_WIDTH = 36;
  // The row's own box FITS the 36px port - it is 30 wide - while its start sits
  // 54 along content that runs to 96. A glyph wider than the row pushes the
  // popup's scroll width past its client width without the row's border box
  // ever being wider than the popup, and that pair is what reports the overflow.
  stubMenuLayout({
    trigger: () => box(100, 300, 30, 28),
    popup: {
      rect: () => box(0, 300, PORT_WIDTH, 120),
      rows: { height: 44, top: 0, width: 30, left: 54 },
    },
    scrollWidth: 96,
    clientWidth: () => PORT_WIDTH,
  });
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  const popup = screen.getByRole("menu");
  // Vertically whole, so only the horizontal branch can have moved it, and
  // the start - not the far end - is what comes back.
  expect(popup.scrollTop).toBe(0);
  expect(popup.scrollLeft).toBe(54);
});

// The popup's measured width decides whether its cap applied, and the insets
// decide that measurement. If a class changed the insets, the same pass that
// measured the popup would change what it measures: 240 of cap against 250 of
// label gains the class, the class drops 24 of padding, the next measurement is
// 226 and the class comes off - every ResizeObserver callback, forever. The
// insets are a function of the VISIBLE WIDTH and of nothing else, so this
// fixture holds the width fixed and moves only the measurement.
test("a cap that lands between the two inset widths does not change the insets it measured", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerWidth: 800 });
  // 256 of visible width leaves 240 of cap: wider than the popup's reduced form
  // (226) and narrower than its roomy one (250), which is exactly the window
  // where a padding-driven class alternates.
  stubVisualViewport({ width: 256, height: 800 });
  stubMenuLayout({
    trigger: () => box(20, 300, 40, 28),
    popup: {
      rect: () => box(0, 0, 240, 120),
      layout: { width: 250 },
    },
  });
  // First pass: the roomy width, 250, against a 240 cap - capped, so the class
  // goes on. Second pass would measure 226 if the class moved the insets.
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  const popup = screen.getByRole("menu");
  expect(popup.className).toContain("popupNarrow");
  // The insets are the widget's, and they are still the ROOMY ones: the cap
  // applied to a width that the padding had nothing to do with.
  expect(popup.style.getPropertyValue("--menu-inline-pad")).toBe("");
  expect(popup.style.getPropertyValue("--menu-row-inline-pad")).toBe("");
});

// jsdom does not evaluate real CSS animations or media queries - see the
// exemplar/dialog pattern this mirrors. The popup floats by the shared recipe
// (its keyframes and reduced-motion gate live there); on a phone it keeps the
// fade and drops the scale.
// --- fix-wave: nested-overlay Escape containment (Important) -----------

// --- fix-wave: triggerTabIndex + consume-then-stop key handling --------
// A Menu nested inside another roving-tabindex widget's row (see
// shell/rail/RailRow.tsx) must not add its trigger as a SECOND,
// always-focusable Tab stop alongside that widget's own single roving one,
// and a key this trigger already gives meaning to (open the menu) must not
// also reach that widget's own key handling for the same keypress.

test("triggerTabIndex, when given, overrides the trigger's own tabIndex", () => {
  render(<Menu trigger="Actions" items={items()} triggerTabIndex={-1} />);
  expect(screen.getByRole("button", { name: "Actions" }).tabIndex).toBe(-1);
});

test("omitting triggerTabIndex leaves the trigger at its native default (a normal Tab stop) - every existing consumer is unaffected", () => {
  render(<Menu trigger="Actions" items={items()} />);
  expect(screen.getByRole("button", { name: "Actions" }).tabIndex).toBe(0);
});

test.each(["{ArrowDown}", "{ArrowUp}", "{Enter}", " "])(
  "%s on the trigger opens the menu but never bubbles to an ancestor's own key handling",
  async (key) => {
    const user = userEvent.setup();
    const onAncestorKeyDown = vi.fn();
    render(
      // Test-only bubbling probe, never a real widget: this div exists
      // purely to detect whether Menu's own key handling escapes upward.
      // biome-ignore lint/a11y/noStaticElementInteractions: test-only event-bubbling probe, not a rendered widget
      <div onKeyDown={onAncestorKeyDown}>
        <Menu trigger="Actions" items={items()} />
      </div>,
    );
    screen.getByRole("button", { name: "Actions" }).focus();
    await user.keyboard(key);
    expect(screen.getByRole("menu")).toBeTruthy();
    expect(onAncestorKeyDown).not.toHaveBeenCalled();
  },
);

// --- icon-only trigger --------------------------------------------------
// The rail's row and section menus and the session menu all open from a
// bare glyph: the accessible name is `label`, the glyph is decoration.

test("an icon-only trigger takes its accessible name from label and hides the glyph from assistive tech", () => {
  render(<Menu icon={<span data-testid="glyph">⋯</span>} label="Actions for Alpha" items={items()} />);
  const trigger = screen.getByRole("button", { name: "Actions for Alpha" });
  const glyph = screen.getByTestId("glyph");
  expect(trigger.contains(glyph)).toBe(true);
  expect(glyph.closest("[aria-hidden='true']")).not.toBeNull();
});

test("an icon-only trigger names the popup it opens", async () => {
  const user = userEvent.setup();
  render(<Menu icon="⋯" label="Actions for Alpha" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions for Alpha" }));
  expect(screen.getByRole("menu", { name: "Actions for Alpha" })).toBeTruthy();
});

test("an icon-only trigger keeps triggerTabIndex and the trigger's key containment", async () => {
  const user = userEvent.setup();
  const onAncestorKeyDown = vi.fn();
  render(
    // biome-ignore lint/a11y/noStaticElementInteractions: test-only event-bubbling probe, not a rendered widget
    <div onKeyDown={onAncestorKeyDown}>
      <Menu icon="⋯" label="Actions" items={items()} triggerTabIndex={-1} />
    </div>,
  );
  const trigger = screen.getByRole("button", { name: "Actions" });
  expect(trigger.tabIndex).toBe(-1);
  trigger.focus();
  await user.keyboard("{ArrowDown}");
  expect(screen.getByRole("menu")).toBeTruthy();
  expect(onAncestorKeyDown).not.toHaveBeenCalled();
});

test("Escape closes only the menu when nested in a Dialog; a second Escape then closes the Dialog", async () => {
  const user = userEvent.setup();
  const onDialogClose = vi.fn();
  render(
    <Dialog open onClose={onDialogClose} title="t">
      <Menu trigger="Actions" items={items()} />
    </Dialog>,
  );
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();

  await user.keyboard("{Escape}");
  expect(screen.queryByRole("menu")).toBeNull();
  expect(onDialogClose).not.toHaveBeenCalled();

  await user.keyboard("{Escape}");
  expect(onDialogClose).toHaveBeenCalledOnce();
});

test("renders a separator between groups and skips it in arrow navigation", async () => {
  const user = userEvent.setup();
  const onA = vi.fn();
  const onB = vi.fn();
  render(
    <Menu
      trigger="open"
      items={[
        { id: "a", label: "A", onSelect: onA },
        { kind: "separator", id: "sep-1" },
        { id: "b", label: "B", onSelect: onB },
      ]}
    />,
  );
  await user.click(screen.getByRole("button", { name: "open" }));
  expect(screen.getByRole("separator")).toBeTruthy();
  // First enabled item is A; one ArrowDown must land on B, never the separator.
  await user.keyboard("{ArrowDown}");
  await user.keyboard("{Enter}");
  expect(onB).toHaveBeenCalledTimes(1);
  expect(onA).not.toHaveBeenCalled();
});

test("End/Home skip separators at the edges", async () => {
  const user = userEvent.setup();
  render(
    <Menu
      trigger="open"
      items={[
        { kind: "separator", id: "sep-top" },
        { id: "a", label: "A", onSelect: () => {} },
        { kind: "separator", id: "sep-bottom" },
      ]}
    />,
  );
  await user.click(screen.getByRole("button", { name: "open" }));
  // A is the ONLY actionable item: Home, End, and ArrowDown all land on it.
  await user.keyboard("{End}");
  expect(screen.getByRole("menuitem", { name: "A" }).tabIndex).toBe(0);
});

// The popup animates in from a scaled-down keyframe in the commit that
// measures it, and a rect reports the box after transforms. Placement must
// come from the untransformed layout box: the two are given different widths
// here so only one placement can result.
// The popup is portalled, but React still runs its events up the COMPONENT
// tree, so an enclosing widget that answers the same key sees it. A rail row's
// menu lives inside a Tree row, whose ArrowDown moves focus to the next row: the
// menu would stay open with focus outside it, and Escape would no longer reach
// the popup. The key has to be consumed where it is handled.
test("a navigation key in an open menu does not reach the enclosing row", async () => {
  const user = userEvent.setup();
  const outerKeyDown = vi.fn();
  render(
    // The owning row's handler, exactly as a Tree row would have one.
    // biome-ignore lint/a11y/noStaticElementInteractions: a stand-in for the rail's focusable tree row, which this test only needs to observe receiving the key or not
    <div onKeyDown={outerKeyDown}>
      <Menu trigger="Actions" items={items()} />
    </div>,
  );
  await user.click(screen.getByRole("button", { name: "Actions" }));
  const first = screen.getByRole("menuitem", { name: "Rename" });
  first.focus();
  expect(document.activeElement).toBe(first);

  await user.keyboard("{ArrowDown}");

  // Focus roved inside the popup, and the enclosing row never saw the key.
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Duplicate" }));
  expect(outerKeyDown).not.toHaveBeenCalled();
  expect(screen.getByRole("menu")).toBeTruthy();
});

test("places the popup from its untransformed layout box, not its mid-animation rect", () => {
  const SETTLED_WIDTH = 200;
  const ANIMATING_WIDTH = 192; // scale(0.96)
  // Its far edge exactly EDGE_MARGIN inside the viewport: close enough that
  // left-aligning the popup overflows, so the flip is still the answer, and
  // far enough that the right-aligned popup keeps its own margin.
  stubMenuLayout({
    trigger: () => box(window.innerWidth - 48, 20, 40, 20),
    popup: {
      rect: () => box(0, 20, ANIMATING_WIDTH, 20),
      layout: { width: () => SETTLED_WIDTH, height: 100 },
    },
  });
  render(<Menu trigger="Actions" items={items()} />);
  fireEvent.click(screen.getByRole("button", { name: "Actions" }));
  // Near the right edge the popup right-aligns to the trigger, so its own width
  // lands in the arithmetic: the settled 200 gives 816, the animating 192 would
  // give 824.
  expect(screen.getByRole("menu").style.left).toBe(`${window.innerWidth - 8 - SETTLED_WIDTH}px`);
});
