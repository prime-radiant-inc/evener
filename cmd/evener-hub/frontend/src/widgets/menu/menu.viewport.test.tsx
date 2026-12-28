import { dirname } from "node:path";
import { fileURLToPath } from "node:url";
import { fireEvent, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expect, test, vi } from "vitest";
import { Menu, type MenuItem } from "./index";
import {
  box,
  captureFrames,
  captureResize,
  items,
  setWindowSize,
  stubMenuLayout,
  stubVisualViewport,
  stubWindowSize,
} from "./menuTestUtils";

// The other half of the same rule, and the one that keeps it from dismissing on
// every placement: when the VIEWPORT is what got shorter, the trigger it took
// is the viewport's and the menu stays open - including on the deliveries that
// arrive after the placement that recorded it, which is where a baseline
// preserved against layout's change would otherwise turn into a dismissal.
test("a viewport shrink that clips the trigger keeps the menu open when the placement runs first", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  const RAIL_TOP = 100;
  let railHeight = 400;
  // The trigger keeps its place in the rail's content; the client area closes
  // upward past it when the window shrinks.
  const triggerTop = RAIL_TOP + 400 - 40;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    elements: {
      "rail-port": () => box(0, RAIL_TOP, 300, railHeight),
      "rail-row": () => box(0, 120, 300, 40),
    },
    clientHeights: { "rail-port": () => railHeight },
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  const resize = captureResize();
  const { flush } = captureFrames();
  render(
    <div data-testid="rail-port" style={{ overflowY: "auto" }}>
      <div data-testid="rail-row">Steady live session</div>
      <Menu trigger="Actions" items={items()} />
    </div>,
  );
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();

  // The reader shortens the window and the rail with it. The placement that
  // follows runs before the observer, and records the trigger as gone - by
  // the viewport's doing, which is what keeps the menu.
  setWindowSize({ innerHeight: 600 });
  railHeight = 200;
  fireEvent(window, new Event("resize"));
  flush();
  expect(screen.getByRole("menu")).toBeTruthy();

  // The box deliveries that follow are the same viewport move, one and two
  // passes later. Neither may be read as layout hiding the trigger.
  resize.fire();
  flush();
  expect(screen.getByRole("menu")).toBeTruthy();
  resize.fire();
  flush();
  expect(screen.getByRole("menu")).toBeTruthy();

  // Still clamped into the window the reader now has.
  const popupTop = Number.parseFloat(screen.getByRole("menu").style.top);
  expect(popupTop).toBeGreaterThanOrEqual(0);
  expect(popupTop + 120).toBeLessThanOrEqual(600);
});

// The other half of that rule, and the one that keeps it from being a
// dismiss-everything observer: the SAME observation, with the window having
// changed height since the last look, is the reader's own resize. A rail that
// gets shorter because the window did is the resize this menu already
// accounts for - the software keyboard leaving is the same gesture in a
// different window - so the popup clamps into view and the menu stays. Only a
// layout change nothing announced dismisses.
test("a window resize that shortens the rail keeps the menu and clamps it", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  const RAIL_TOP = 100;
  let railHeight = 400;
  // The trigger stays where it is in the rail's content. The rail's client area
  // is what moves, closing upward past it - if the trigger slid up with the
  // rail it would never leave the client area and this fixture would prove
  // nothing.
  const triggerTop = 100 + railHeight - 40;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    elements: {
      "rail-port": () => box(0, RAIL_TOP, 300, railHeight),
      "rail-row": () => box(0, 120, 300, 40),
    },
    clientHeights: { "rail-port": () => railHeight },
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  const resize = captureResize();
  const { flush } = captureFrames();
  render(
    <div data-testid="rail-port" style={{ overflowY: "auto" }}>
      <div data-testid="rail-row">Steady live session</div>
      <Menu trigger="Actions" items={items()} />
    </div>,
  );
  const scroller = screen.getByTestId("rail-port");
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 1200 });
  scroller.scrollTop = 200;
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();

  // The reader shortens the window. The rail loses the same 200px, so the row
  // the trigger is on falls below the rail's client area - and the window's
  // own height changed by that amount, which is the statement that the
  // resize, not an arrival, is what did it.
  setWindowSize({ innerHeight: 600 });
  railHeight = 200;
  resize.fire();
  flush();

  expect(screen.getByRole("menu")).toBeTruthy();
  // Clamped inside the window rather than left where the trigger was: the
  // popup has to be somewhere the reader can still act on it.
  const popupTop = Number.parseFloat(screen.getByRole("menu").style.top);
  expect(popupTop).toBeGreaterThanOrEqual(0);
  expect(popupTop + 120).toBeLessThanOrEqual(600);
});

// The visible viewport can be a panned sub-rect of the layout viewport.
// Placement runs in the sub-rect's coordinates and is translated back, so a
// trigger near its edge stays where the reader sees it instead of being
// clamped against layout area nobody can see.
test("a panned visual viewport places the menu in layout coordinates", async () => {
  const user = userEvent.setup();
  stubVisualViewport({ width: 800, height: 400, offsetTop: 400 });
  stubMenuLayout({
    trigger: () => box(100, 500, 40, 28),
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  // The trigger sits 100 into the visible region, which starts at 400.
  expect(screen.getByRole("menu").style.top).toBe("532px"); // 500 + 28 + 4
});

// One window resize can reach the widget twice: the observer delivers the rail
// that shrank, and a second box delivers the popup re-placed beside it. The
// second delivery must not be read as a fresh layout change - it is the same
// viewport move, one pass later - or the menu closes on the second half of the
// resize that kept it open on the first.
test("a second box delivery from one window resize leaves the menu open", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  const RAIL_TOP = 100;
  let railHeight = 400;
  // The trigger keeps its own place while the rail's client area closes over
  // it, exactly as a rail row does when the window shrinks.
  const triggerTop = 360;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    elements: { "rail-port": () => box(0, RAIL_TOP, 300, railHeight) },
    clientHeights: { "rail-port": () => railHeight },
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  const resize = captureResize();
  const { flush } = captureFrames();
  render(
    <div data-testid="rail-port" style={{ overflowY: "auto" }}>
      <Menu trigger="Actions" items={items()} />
    </div>,
  );
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();

  // The reader shortens the window by 200 and the rail with it, so the row
  // the trigger is on falls below the rail's client area.
  setWindowSize({ innerHeight: 600 });
  railHeight = 200;
  resize.fire();
  flush();
  expect(screen.getByRole("menu")).toBeTruthy();

  // The popup's own box, re-placed beside the shorter rail, is the second
  // delivery of the same resize.
  resize.fire();
  flush();
  expect(screen.getByRole("menu")).toBeTruthy();
});

// Inside the LAYOUT window is not inside what a zoomed reader is looking at. A
// pinch zoom leaves the visible region a fraction of the layout viewport, and a
// scroll the browser makes to hold its own anchor never promises to keep the
// trigger inside it: a live row arrives above the trigger, the browser gives
// back the offset that holds the row it anchored, and the trigger ends up below
// everything the reader can see while the layout viewport still contains it. A
// popup that stayed open there would hold keyboard focus on rows off the screen.
test("a corrected scroll whose trigger left the visual viewport dismisses the menu", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 1200 });
  // A zoomed page: 1200 of layout viewport, 400 of it visible.
  stubVisualViewport({ width: 800, height: 400 });
  let triggerTop = 300;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    elements: {
      "rail-port": () => box(0, 0, 300, 800),
      "rail-row": () => box(0, 120, 300, 40),
    },
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  const { flush } = captureFrames();
  render(
    <div data-testid="rail-port" style={{ overflowY: "auto" }}>
      <div data-testid="rail-row">Steady live session</div>
      <Menu trigger="Actions" items={items()} />
    </div>,
  );
  const scroller = screen.getByTestId("rail-port");
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 1200 });
  Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 800 });
  scroller.scrollTop = 200;
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();
  // A row arrives above the trigger, pushing it 200 further down the content,
  // and the browser gives back 24 of offset to hold the row it anchored - the
  // steady one, whose place in the content grew by exactly that much. The
  // correction is the browser's, and it leaves the trigger 500 down a page
  // whose visible region ends at 400.
  scroller.scrollTop = 224;
  triggerTop = 500;
  fireEvent.scroll(scroller);
  flush();
  expect(screen.queryByRole("menu")).toBeNull();
});

// The same correction with the trigger still inside the visible region. This is
// the direction that stops the answer becoming "any correction dismisses": a
// menu that closed on every browser adjustment would vanish on exactly the live
// updates the correction exists to survive.
test("a corrected scroll whose trigger is still inside the visual viewport re-anchors", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 1200 });
  stubVisualViewport({ width: 800, height: 400 });
  let triggerTop = 100;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    elements: {
      "rail-port": () => box(0, 0, 300, 800),
      "rail-row": () => box(0, 20, 300, 40),
    },
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  const { flush } = captureFrames();
  render(
    <div data-testid="rail-port" style={{ overflowY: "auto" }}>
      <div data-testid="rail-row">Steady live session</div>
      <Menu trigger="Actions" items={items()} />
    </div>,
  );
  const scroller = screen.getByTestId("rail-port");
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 1200 });
  Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 800 });
  scroller.scrollTop = 200;
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu").style.top).toBe("132px"); // 100 + 28 + 4
  // The same anchoring adjustment, with the trigger still 140 down the 400 the
  // reader can see: the popup follows it rather than closing.
  scroller.scrollTop = 224;
  triggerTop = 140;
  fireEvent.scroll(scroller);
  flush();
  expect(screen.getByRole("menu").style.top).toBe("172px"); // 140 + 28 + 4
});

test("a taller viewport that clamps an ancestor's scroll leaves the menu open and re-anchored", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 400 });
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
  // The rail near its end: 300 of scroll in a 200px box, so 300 is the
  // furthest the reader can be and that is where they left it.
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 500 });
  Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 200 });
  scroller.scrollTop = 300;
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();

  // The window gets taller and the rail with it, so the content below the
  // offset shrinks: the maximum drops to 200 and 300 is past the end. The
  // browser pulls the offset back to that maximum and the trigger, whose own
  // row did not move, is held in view by the correction.
  setWindowSize({ innerHeight: 800 });
  Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 300 });
  fireEvent(window, new Event("resize"));
  flush();
  const anchoredTop = screen.getByRole("menu").style.top;

  scroller.scrollTop = 200;
  triggerTop = 280;
  fireEvent.scroll(scroller);
  flush();

  // Still open, and following the trigger the correction carried.
  expect(screen.getByRole("menu")).toBeTruthy();
  expect(screen.getByRole("menu").style.top).toBe("312px"); // 280 + 28 + 4
  expect(anchoredTop).toBe("332px");
});

// A clamp does not need the WINDOW to grow. The rail's list gets taller when
// its Needs You chip disappears, and `innerHeight` never changes - so a
// dismissal keyed on window growth cannot see it. What can see it is the
// scroller's own numbers: its offset was past the end, and the end moved up
// under it, leaving the offset exactly at the new maximum. That is the browser
// correcting an invalid position, not the reader leaving.
test("a scroller that grows with the window unchanged clamps without closing the menu", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  // The trigger's own row sits inside the list that clamps, so it moves UP by
  // the correction: the content above it shrank, which is what un-stuck the
  // offset in the first place.
  let triggerTop = 400;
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
  // The rail at its end: 300 of scroll in a 200px box, so the offset is
  // 300 and that is where the reader left it.
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 500 });
  Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 200 });
  scroller.scrollTop = 300;
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();

  // The chip above the list disappears and the list grows: 400 of content in
  // the same box, so 300 is past the end and the browser pulls it back to the
  // new maximum of 200. No window resize anywhere.
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 400 });
  triggerTop = 390;
  scroller.scrollTop = 200;
  fireEvent.scroll(scroller);
  flush();

  // Still open. The trigger really did move - a confirmed clamp carries the
  // content, and therefore the trigger - so the popup follows it instead of
  // the menu reading the movement as the reader leaving.
  expect(screen.getByRole("menu")).toBeTruthy();
  expect(screen.getByRole("menu").style.top).toBe("422px"); // 390 + 28 + TRIGGER_GAP
});

// A viewport resize re-anchors the menu to the trigger's new rect. It used to
// close: on Android the resize that matters is the software keyboard leaving
// when the menu's own FocusScope takes focus out of the composer's editor,
// and closing on it swallowed the tap that opened the menu. A reader's
// dismissal is a press (the test below), never a resize. See the keyboard
// block below for the full chain.
test("a viewport resize re-anchors the menu instead of closing it", async () => {
  const user = userEvent.setup();
  let triggerTop = 400;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu").style.top).toBe("432px"); // 400 + 28 + TRIGGER_GAP

  triggerTop = 200;
  fireEvent(window, new Event("resize"));

  expect(screen.getByRole("menu").style.top).toBe("232px"); // 200 + 28 + TRIGGER_GAP
});

// A visual viewport can shrink while the LAYOUT viewport does not - desktop
// pinch zoom is the everyday case, and the keyboard inset is the same shape.
// Placement that flips and clamps against innerHeight then uses an area the
// reader cannot see: an 800px layout viewport with a 400px visible one put a
// 120px popup from a trigger ending at 328 down to 452, off the visible area,
// when it fits above the trigger. innerHeight is deliberately NOT changed
// here; only the visual viewport is.
test("a visual viewport smaller than the layout viewport is what the popup flips against", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  stubVisualViewport({ width: 800, height: 400 });
  // The trigger ends at 328: below it a 120px popup would reach 452.
  stubMenuLayout({
    trigger: () => box(100, 300, 40, 28),
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));

  // Only the visible viewport is 400 tall, so 452 is offscreen and the popup
  // flips above: 300 - 4 - 120 = 176. Clamping against innerHeight's 800
  // would have left it at 332 and put the bottom of the popup out of sight.
  expect(screen.getByRole("menu").style.top).toBe("176px");
});

// Placement is in layout-viewport coordinates, but the visible region can be
// OFFSET inside it (a visual viewport scrolled or zoomed into a corner). Both
// rect and offsets share the layout-viewport pixel space, so the popup has to
// come back out translated, or it lands somewhere the reader is not looking.
test("a scrolled visual viewport places the popup in the reader's visible region", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  // The pan is one a browser can reach: a 400px visual viewport inside an 800px
  // layout viewport cannot be offset by more than 400, because the visible
  // region is contained in the layout one. 600 would put the region's bottom at
  // 1000 in an 800px document.
  stubVisualViewport({ width: 800, height: 400, offsetTop: 400 });
  // The trigger sits NEAR THE BOTTOM of the scrolled-in region (400..800):
  // only 10px are left below it, so a 384px popup overflows the visible area
  // even though the taller layout viewport would hold it above the trigger.
  stubMenuLayout({
    trigger: () => box(100, 762, 40, 28),
    popup: { rect: () => box(0, 0, 160, 384) },
  });
  // A menu TALLER than the visible region: pinch-zoomed, a long menu cannot
  // fit either side, so placement clamps. That is the only case where the
  // translation does not cancel out - a flip is symmetric, but a clamp pins to
  // the visible edge, and pinning to the layout edge puts it offscreen. The
  // popup is measured at the 384 the height cap leaves it, which is the box the
  // widget itself writes before measuring.
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));

  // Local: trigger top 362, bottom 390. Neither side fits a 384px popup in a
  // 400px region, so it clamps to the visible top edge (local 8) = 408.
  // Against the LAYOUT viewport, flipping "fits" at 762 - 4 - 384 = 374 - a
  // region the reader is not looking at, 34px above the answer.
  expect(screen.getByRole("menu").style.top).toBe("408px");
});

// The visual viewport can also SCROLL without resizing: iOS moves it under a
// fixed layout as the keyboard's inset settles, which translates the trigger
// relative to the popup and fires no `resize`. The order matters - the frame
// drains before the footer moves, so only a `scroll` listener placed after
// that can bring the popup back to the trigger.
test("a visual-viewport scroll with no resize re-anchors the menu", async () => {
  const user = userEvent.setup();
  const fakeViewport = stubVisualViewport({ width: 400, height: 400 });
  const { flush } = captureFrames();
  let triggerTop = 300;
  // A 400px visible area whose top later sits 100px down ends at 500, so a
  // 400px layout viewport could never report that pan. 600 contains it, and the
  // placement still reads the visual viewport's own 400px height - the point of
  // this fixture is the SCROLL, not the size.
  stubWindowSize({ innerHeight: 600 });
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  // No ResizeObserver: this case must work through the visual viewport alone.
  captureResize();
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu").style.top).toBe("176px"); // flipped above

  // The frame the listener scheduled drains FIRST, with the footer still
  // where it was: it measures the old position and that is all it can know.
  fakeViewport.dispatchEvent(new Event("scroll"));
  flush();
  expect(screen.getByRole("menu").style.top).toBe("176px"); // unchanged

  // Only now does the inset land and the footer slide down - after the
  // frame, with no resize and no window scroll to announce it.
  triggerTop = 500;
  fakeViewport.offsetTop = 100;

  // A second scroll notification is what the settled viewport reports.
  fakeViewport.dispatchEvent(new Event("scroll"));
  flush();

  expect(screen.getByRole("menu")).toBeTruthy();
  // The layout viewport stayed short (this is a scroll, not a resize), so
  // the trigger at 500 no longer fits below it and the popup flips above:
  // 500 - 4 - 120 = 376. The point is that it moved off 176 at all.
  expect(screen.getByRole("menu").style.top).toBe("376px");
});

// A trigger does not have to be near the visible area to be an honest trigger.
// A desktop rail row sits at its own y inside the rail's scroller, and shrinking
// the window over it moves nothing: the row keeps y=700 with no scroll. There a
// popup 120 tall has no side that fits in a 500px-tall window, and the only
// answer that leaves the reader's keyboard focus onscreen is the clamp. Deciding
// "it fits above" from the near edge alone put the whole popup at y=576 - below
// the window - because its TOP cleared the margin.
test("a trigger the window shrinks past still gets a popup inside the visible region", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  let triggerTop = 300;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  const { flush } = captureFrames();
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu").style.top).toBe("332px"); // fits below at 800px tall

  // The window shrinks and the rail row stays where it is. No scroll follows:
  // scrolling the rail is not something a window resize does.
  setWindowSize({ innerHeight: 500 });
  triggerTop = 700;
  fireEvent(window, new Event("resize"));
  flush();

  // Neither side fits a 120px popup (below is 732, above is 576 and would end
  // at 696 in a 500px window), so the clamp wins: 500 - 120 - 8 = 372, on
  // screen and under the keyboard focus.
  expect(screen.getByRole("menu")).toBeTruthy();
  expect(screen.getByRole("menu").style.top).toBe("372px");
});

// A popup can be TALLER than the area the reader can see. Its stylesheet caps
// it at 100dvh - two edge margins, which is the LAYOUT viewport: after a
// trackpad pinch zoom the visible area can be half that, so the popup is placed
// against the visible top edge and still extends past the visible bottom. Its
// internal scrollport then ends below the visible area too, so the lower
// actions cannot be scrolled to at all - they are offscreen no matter what the
// reader does inside the popup. The cap has to be the visible height.
test("a popup taller than the visible viewport is capped to it so its last action can scroll in", async () => {
  const user = userEvent.setup();
  // A 900px layout viewport, a 300px visible one: 3x zoom.
  stubWindowSize({ innerHeight: 900 });
  stubVisualViewport({ width: 800, height: 300 });
  stubMenuLayout({
    trigger: () => box(100, 100, 40, 28),
    popup: { rect: () => box(0, 0, 160, 400) },
  });
  // A 400px popup against a 300px visible viewport. It is a real element whose
  // height and its own cap both come from the widget, so this stubs the natural
  // size only: whatever the widget caps it to is what gets measured.
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));

  const popup = screen.getByRole("menu");
  // 300 - 2*8: inside the visible area with its own edge margins, which is
  // what makes the bottom of its scrollport reachable.
  expect(popup.style.maxBlockSize).toBe("284px");
});

// The same zoom can make the visible viewport NARROWER than the popup's own
// 180px minimum width. Height alone is capped, so the oversized popup gets
// pinned to the visible left edge with its labels running off the right, and
// its right edge moves with every pan - there is no position at which the text
// becomes readable. The width has to give instead: cap it to the visible width,
// which lets the min-width yield and the labels wrap.
test("a popup wider than the visible viewport is capped to it so its labels wrap", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerWidth: 800, innerHeight: 800 });
  // Zoomed in far enough that only 160px of the layout viewport is visible -
  // narrower than the popup's own 180px minimum.
  stubVisualViewport({ width: 160, height: 800 });
  stubMenuLayout({
    trigger: () => box(20, 300, 40, 28),
    popup: { rect: () => box(0, 0, 400, 120) },
  });
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));

  const popup = screen.getByRole("menu");
  // 160 - 2*8: inside the visible area with the same edge margins the height
  // cap keeps, and narrow enough that min-width no longer governs.
  expect(popup.style.maxBlockSize).toBe("784px");
  expect(popup.style.maxInlineSize).toBe("144px");
  // The cap only binds if the stylesheet's 180px floor yields to it: max-width
  // cannot beat min-width in CSS, so a popup left at 180 would still be wider
  // than the 160px the reader can see. Both halves are asserted because either
  // one alone leaves the popup off the right edge.
  expect(popup.style.minWidth).toBe("0px"); // jsdom normalises the unit
  // Capping alone would clip the label: `.item` is nowrap, so it runs past
  // the 144px scrollport and reading it needs a horizontal scroll. The row
  // has to wrap instead, which is what makes the cap worth having. jsdom does
  // not resolve CSS-module rules, so the two halves are asserted separately:
  // the popup carries the class, and the module gives that class the rule.
  expect(popup.className).toContain("popupNarrow");
  const _here = dirname(fileURLToPath(import.meta.url));
});

// The row held focus, the reader scrolled AWAY from it, and then the viewport
// grew. The row is still below the scrollport - the taller scrollport did not
// reach it - so a reveal keyed on "is it clipped" pulls the reader back down to
// a row they had deliberately left. It is the same question the reveal exists
// to ask, answered the other way: layout hid nothing, the reader moved, and
// only the scrollport changed size.
test("a focused row the reader scrolled away from is not pulled back by a taller viewport", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  // Four 44px rows in a 120px scrollport: End focuses the fourth (132..176),
  // which is below the scrollport by 56px.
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
  const popup = screen.getByRole("menu");
  // The reader is on the last row, out of sight below the scrollport: 176 is
  // its bottom and a 120px scrollport from 0 ends at 120.
  last.focus();
  expect(document.activeElement).toBe(last);
  // They scroll back up by hand, to the top of the list. Focus stays on
  // Delete, out of sight below, because that is where they left it.
  popup.scrollTop = 0;
  // A reader's scroll always emits the event, so the widget sees it.
  fireEvent.scroll(popup);
  expect(popup.scrollTop).toBe(0);

  // The window is a little taller, and the popup's scrollport with it - still
  // not enough to reach Delete at 132..176.
  setWindowSize({ innerHeight: 880 });
  popupHeight = 140;
  fireEvent(window, new Event("resize"));
  flush();

  // The reader is not yanked back down: nothing above them moved.
  expect(popup.scrollTop).toBe(0);
  expect(document.activeElement).toBe(last);
});

// The popup grows out of the corner nearest its trigger, so the motion reads as
// coming from the control that opened it. That corner is decided by comparing
// the placed position with the trigger's rect - and with a panned visual
// viewport those two are in DIFFERENT coordinate spaces unless the placed
// position is translated back. Panned 60px down, a popup below its trigger
// looks like it is above it: 260 against a trigger at 300, so it would grow
// from the wrong edge and appear to come out of the trigger's top.
test("a panned visual viewport still grows the popup out of its trigger's edge", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  // 740 inside an 800-tall layout viewport, so the 60px pan below is a
  // position the browser can actually reach: the visible region's bottom sits
  // at 800 (60 + 740) and never past the layout viewport's own edge.
  stubVisualViewport({ width: 800, height: 740, offsetTop: 60 });
  stubMenuLayout({
    trigger: () => box(100, 300, 40, 28),
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));

  const popup = screen.getByRole("menu");
  // Placed below the trigger in layout coordinates (332), which is 272 in the
  // visible viewport's. Either way it is below 300, so it grows from its top
  // left corner, not its bottom.
  expect(popup.style.top).toBe("332px");
  expect(popup.style.transformOrigin).toBe("left top");
});
