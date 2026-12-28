import { act, fireEvent, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expect, test, vi } from "vitest";
import { Button } from "../button";
import { Menu } from "./index";
import {
  box,
  ComposerLikeSurface,
  captureFrames,
  captureMutations,
  captureResize,
  items,
  setWindowSize,
  stubMenuLayout,
  stubVisualViewport,
  stubWindowSize,
} from "./menuTestUtils";

// A classic scrollbar is laid out inside the rail's border box and is not
// content anybody can read into. A Live insertion can leave a trigger's only
// overlap with its rail inside that strip, which reads as "still visible" when
// the check uses the outer rectangle - and then the popup stays open holding
// keyboard focus after its trigger has disappeared from the reader's view. The
// answer comes from the client area.
test("a trigger whose only overlap with the rail is the scrollbar strip is hidden", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  let triggerTop = 300;
  // The rail's border box runs 100..400, and 16 of that at the bottom is a
  // horizontal scrollbar: the client area really ends at 384.
  const RAIL_BOTTOM = 400;
  const SCROLLBAR = 16;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    elements: {
      "rail-port": () => box(0, 100, 300, RAIL_BOTTOM - 100),
      "rail-row": () => box(0, 120, 300, 40),
    },
    clientHeights: { "rail-port": () => RAIL_BOTTOM - 100 - SCROLLBAR },
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  const callbacks = captureMutations();
  const { flush } = captureFrames();
  render(
    <div data-testid="rail-port" style={{ overflowY: "auto", overflowX: "auto" }}>
      <div data-testid="rail-row">Steady live session</div>
      <Menu trigger="Actions" items={items()} />
    </div>,
  );
  const scroller = screen.getByTestId("rail-port");
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 1200 });
  Object.defineProperty(scroller, "scrollWidth", { configurable: true, value: 900 });
  Object.defineProperty(scroller, "clientWidth", { configurable: true, value: 300 });
  scroller.scrollTop = 200;
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();
  const onRailChange = callbacks.get(scroller);
  if (onRailChange === undefined) throw new Error("the menu observed no mutation for the rail scroller");
  // The trigger now spans 388..416: entirely past the 384 of client area,
  // and overlapping the border box only where the scrollbar is drawn.
  triggerTop = 388;
  act(() => {
    const record = { addedNodes: [], removedNodes: [] } as unknown as MutationRecord;
    Object.defineProperty(record, "target", { value: scroller });
    onRailChange([record], {} as MutationObserver);
  });
  flush();
  expect(screen.queryByRole("menu")).toBeNull();
});

// Focus has to go back to the trigger, but focusing an element the reader
// cannot see scrolls its containers to reveal it. A live insertion that pushes
// the trigger behind the rail's header would then drag the rail away from the
// rows the reader was reading. The focus is moved BEFORE the scope's own
// restore, with preventScroll, so the restore finds focus already where it
// wanted it and the browser never scrolls anything.
test("a layout dismissal focuses the trigger without letting the rail scroll", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  let triggerTop = 300;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    elements: {
      "rail-port": () => box(0, 100, 300, 300),
      "rail-row": () => box(0, 120, 300, 40),
    },
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  const callbacks = captureMutations();
  const { flush } = captureFrames();
  render(
    <div data-testid="rail-port" style={{ overflowY: "auto" }}>
      <div data-testid="rail-row">Steady live session</div>
      <Menu trigger="Actions" items={items()} />
    </div>,
  );
  const scroller = screen.getByTestId("rail-port");
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 1200 });
  Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 300 });
  scroller.scrollTop = 200;
  const trigger = screen.getByRole("button", { name: "Actions" });
  const focus = vi.spyOn(trigger, "focus");
  await user.click(trigger);
  expect(screen.getByRole("menu")).toBeTruthy();
  const onRailChange = callbacks.get(scroller);
  if (onRailChange === undefined) throw new Error("the menu observed no mutation for the rail scroller");
  focus.mockClear();
  const offsetBefore = scroller.scrollTop;
  // The insertion pushes the trigger past the scrollport's 100..400 while
  // the offset never moves.
  triggerTop = 500;
  act(() => {
    const record = { addedNodes: [], removedNodes: [] } as unknown as MutationRecord;
    Object.defineProperty(record, "target", { value: scroller });
    onRailChange([record], {} as MutationObserver);
  });
  flush();
  expect(screen.queryByRole("menu")).toBeNull();
  // The trigger takes focus back, and the focus that does it is the one that
  // cannot scroll: the scope's later restore finds it already focused and
  // moves nothing, which is what keeps the rail where the reader left it.
  expect(document.activeElement).toBe(trigger);
  expect(focus).toHaveBeenCalledWith({ preventScroll: true });
  expect(scroller.scrollTop).toBe(offsetBefore);
});

// A box that shrinks can hide the trigger with nothing else to announce it. A
// chip appearing above the desktop rail takes height out of the rail's own
// scrollport, so the row nearest its bottom leaves the client area: no session
// arrived, no scroll happened, and the chip is outside everything this widget
// watches. The rail's own box is observed, and that is the notification the
// visibility question is asked on.
test("a rail scrollport that shrinks past the trigger dismisses without moving the rail", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  const RAIL_TOP = 100;
  // The trigger sits near the bottom of a 300px rail: the last row the reader
  // can see. Its box never changes; the rail around it does.
  let railHeight = 300;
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
  // The client area is the box: no border, no scrollbar in this rail.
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
  const offsetBefore = scroller.scrollTop;
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();

  // The chip arrives above the rail and takes 60px out of its box. The row
  // the trigger is on now ends past the client bottom; nothing scrolled.
  railHeight = 240;
  resize.fire();
  flush();
  expect(screen.queryByRole("menu")).toBeNull();
  expect(scroller.scrollTop).toBe(offsetBefore);
});

// The dismissal question is "did LAYOUT hide a trigger that was in sight at
// the last placement", and a placement frame can run BETWEEN the layout change
// and the observation that reports it. A chip arriving above the rail clips
// the trigger with the viewport standing still; the rail's ResizeObserver is
// what names that change. If the pending frame records the newly clipped
// trigger as "already hidden at placement", the observation that follows reads
// as a repeat of a change already classified and skips its dismissal - leaving
// the popup open and focused after its trigger has gone. Until the change is
// classified, the last VISIBLE baseline has to stand.
test("a placement frame that runs before the rail's observer still dismisses for a clipped trigger", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  const RAIL_TOP = 100;
  let railHeight = 300;
  // The trigger sits in the rail's last visible row - 360..388 of a 100..400
  // client area - and its own box never changes.
  const triggerTop = RAIL_TOP + 300 - 40;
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
  const offsetBefore = scroller.scrollTop;
  const trigger = screen.getByRole("button", { name: "Actions" });
  const focus = vi.spyOn(trigger, "focus");
  await user.click(trigger);
  expect(screen.getByRole("menu")).toBeTruthy();
  focus.mockClear();

  // A window event queues the after-layout frame. The window's own height
  // does not change, and the rail still shows the trigger when the resize
  // handler places the popup - so this frame is the one that will run after
  // the chip beneath it.
  fireEvent(window, new Event("resize"));

  // The Needs You chip arrives above the rail and takes 60px out of its
  // client area. Nothing scrolled and the viewport is untouched; the trigger
  // is now past the client bottom. The PENDING placement frame runs first,
  // before the rail's observer has said anything at all.
  railHeight = 240;
  flush();
  expect(screen.getByRole("menu")).toBeTruthy();

  // The observer now delivers the rail's new box - the first notification
  // that can name the change - and it is layout's, so the menu dismisses.
  resize.fire();
  flush();
  expect(screen.queryByRole("menu")).toBeNull();
  expect(document.activeElement).toBe(trigger);
  expect(focus).toHaveBeenCalledWith({ preventScroll: true });
  expect(scroller.scrollTop).toBe(offsetBefore);
});

// The dismissal must not scroll the page through a SECOND path. Focusing the
// trigger with preventScroll makes the scope's later restore a no-op only when
// the trigger is what the scope recorded. A pointer click on the trigger does
// not focus it, so the scope records whatever WAS focused - a control that a
// live layout change can leave offscreen. The scope's plain focus() would then
// scroll the rail or page to it during a dismissal nobody asked to navigate.
test("a layout dismissal does not scroll back to a recorded control that left the screen", async () => {
  stubWindowSize({ innerHeight: 800 });
  // Inside the scroller's 0..300 client area at the open, because the case this
  // test drives is an insertion pushing the trigger OUT of it: a trigger that
  // began outside was never in sight, and its dismissal is the viewport's to
  // excuse rather than this change's to make.
  let triggerTop = 260;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    elements: { "owning-scroller": () => box(0, 0, 300, 300) },
    clientHeights: { "owning-scroller": 300 },
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  const callbacks = captureMutations();
  const { flush } = captureFrames();
  render(
    <div data-testid="owning-scroller" style={{ overflowY: "auto" }}>
      <Button type="button">Remembered control</Button>
      <Menu trigger="Actions" items={items()} />
    </div>,
  );
  const scroller = screen.getByTestId("owning-scroller");
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 1200 });
  Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 300 });
  scroller.scrollTop = 200;
  scroller.scrollTo = vi.fn();

  // The reader's focus is on another control, not the trigger, exactly as a
  // pointer click on the trigger leaves it.
  const remembered = screen.getByRole("button", { name: "Remembered control" });
  remembered.focus();
  expect(document.activeElement).toBe(remembered);
  const rememberedFocus = vi.spyOn(remembered, "focus");
  const trigger = screen.getByRole("button", { name: "Actions" });
  // A pointer press on the trigger opens the menu WITHOUT focusing it: the
  // browser's own focus move is on mousedown, and the widget's portal takes
  // focus from there, so the scope records the control focus was on before.
  fireEvent.click(trigger);
  expect(screen.getByRole("menu")).toBeTruthy();
  const triggerFocus = vi.spyOn(trigger, "focus");

  // A live insertion pushes the trigger past the scrollport's 300px while the
  // offset never moves. The dismissal gives focus back - and the control it
  // was recorded from is one the reader has scrolled past.
  triggerTop = 500;
  const onRailChange = callbacks.get(scroller);
  if (onRailChange === undefined) throw new Error("the menu observed no mutation for the rail scroller");
  act(() => {
    const record = { addedNodes: [], removedNodes: [] } as unknown as MutationRecord;
    Object.defineProperty(record, "target", { value: scroller });
    onRailChange([record], {} as MutationObserver);
  });
  flush();
  expect(screen.queryByRole("menu")).toBeNull();

  // The trigger takes focus without scrolling, and the recorded control -
  // possibly offscreen - is restored without scrolling too.
  expect(triggerFocus).toHaveBeenCalledWith({ preventScroll: true });
  // Non-vacuous: the scope really did restore to the recorded control, so the
  // "every call carried preventScroll" below is a statement about a call that
  // happened, not an empty list.
  expect(rememberedFocus).toHaveBeenCalled();
  expect(rememberedFocus.mock.calls.every(([options]) => options?.preventScroll === true)).toBe(true);
});

// A correction that leaves the trigger off screen still dismisses, and how it
// restores focus matters there for the same reason it does when layout hides
// the trigger: the browser has just moved the rail to hold the reader's place,
// and a plain focus() would move it straight back to reveal a row they cannot
// see. The reader's own scroll is the other case, and keeps the ordinary close.
test("a correction that clips the trigger dismisses without scrolling the rail back", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  // Inside the rail's 0..200 client area at the open, because the case this
  // test drives is a correction that carries the trigger OUT of it. A trigger
  // already outside was never in sight, and a correction is not allowed to
  // dismiss one the viewport had already taken - that is the resize path this
  // widget exists to survive.
  let triggerTop = 150;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    elements: { "rail-port": () => box(0, 0, 300, 200) },
    clientHeights: { "rail-port": 200 },
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  const { flush } = captureFrames();
  render(
    <div data-testid="rail-port" style={{ overflowY: "auto" }}>
      <Menu trigger="Actions" items={items()} />
    </div>,
  );
  const scroller = screen.getByTestId("rail-port");
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 600 });
  scroller.scrollTop = 340;
  const trigger = screen.getByRole("button", { name: "Actions" });
  const focus = vi.spyOn(trigger, "focus");
  await user.click(trigger);
  expect(screen.getByRole("menu")).toBeTruthy();

  // A live update removes content, so the rail's range contracts from 400 to
  // 100 and the browser pulls the offset back to the endpoint it now allows.
  // The trigger, held where it was on screen for a moment, ends above the
  // rail's client area once the correction lands. Nothing the reader did.
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 300 });
  scroller.scrollTop = 100;
  triggerTop = -40;
  fireEvent.scroll(scroller);
  flush();

  expect(screen.queryByRole("menu")).toBeNull();
  expect(document.activeElement).toBe(trigger);
  expect(focus).toHaveBeenCalledWith({ preventScroll: true });
});

// A scroller emits `scroll` for two reasons, and only one takes the trigger
// away. The reader scrolling it slides a trigger out from under a popup that is
// fixed in the viewport's coordinates. A browser CLAMPING the offset does not:
// make the window taller and the rail's maximum offset drops, so the browser
// pulls scrollTop back to a valid place with no user behind it. A popup asked to
// trust the event rather than the geometry closes on that correction, which is
// the menu vanishing because the window got taller.
// Inside the window is not the same as inside what the reader can see. A rail
// holds its rows in a scrollport under a fixed header, and a Live reorder can
// push the trigger above that scrollport while the browser holds another row
// steady. The trigger is still inside the window's bounds - the header covers
// it - so a menu that trusts the window follows a trigger no reader can see,
// with keyboard focus still trapped in it. The scroll correction itself is the
// browser's, which is why a window-bounds check kept it open.
test("a corrected scroll whose trigger the rail has clipped dismisses the menu", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  let triggerTop = 300;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    elements: {
      "rail-port": () => box(0, 100, 300, 300),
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
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 500 });
  Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 300 });
  scroller.scrollTop = 200;
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();
  // The browser corrects the offset to hold the row it anchored (its content
  // position moved by exactly what the offset gave back) - but the trigger
  // has been pushed ABOVE the 100..400 scrollport, behind the header.
  scroller.scrollTop = 176;
  triggerTop = 60;
  fireEvent.scroll(scroller);
  flush();
  expect(screen.queryByRole("menu")).toBeNull();
});

// The other pairing of those two axes, and the one the clamp-first reading got
// backwards. Here the VERTICAL range contracts while the reader drags sideways:
// the browser gives back a vertical offset it can no longer honour, and the
// reader's inline movement rides the same event. A vertical reading on its own
// is a textbook clamp - the offset arrives from past the new endpoint, exactly
// on it - so returning on it re-anchored the popup to a row the reader had just
// scrolled away from. The inline offset is the witness: it moved to a place
// that was legal before the event, and only the reader moves a scroller to a
// place that was already legal.
test("an inline drag in the same event as a vertical clamp dismisses the menu", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  // The browser holds the row the trigger is on exactly where it is on screen
  // while it gives back the vertical offset, which is what makes the clamp a
  // clamp - and also what makes the anchoring branch below it agree.
  const triggerTop = 300;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    elements: { "rail-port": () => box(0, 0, 300, 600) },
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  const { flush } = captureFrames();
  render(
    <div data-testid="rail-port" style={{ overflowY: "auto", overflowX: "auto" }}>
      <Menu trigger="Actions" items={items()} />
    </div>,
  );
  const scroller = screen.getByTestId("rail-port");
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 1200 });
  Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 600 });
  Object.defineProperty(scroller, "scrollWidth", { configurable: true, value: 500 });
  Object.defineProperty(scroller, "clientWidth", { configurable: true, value: 300 });
  scroller.scrollTop = 500;
  // 200 is the furthest inline offset the rail allows, and that is where the
  // reader left it, so the next inline offset is judged against 200.
  scroller.scrollLeft = 200;
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();

  // The rail's list gets SHORTER, so its vertical range falls from 600 to
  // 200 and the browser pulls 500 back to the new endpoint. In the same
  // moment the reader drags 80 sideways - to 120, which the rail allowed
  // before the event and still allows, so the inline half is theirs.
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 800 });
  scroller.scrollTop = 200;
  scroller.scrollLeft = 120;
  fireEvent.scroll(scroller);
  flush();

  expect(screen.queryByRole("menu")).toBeNull();
});

// The dismissal above is right, and it is right for one reason: the trigger was
// IN SIGHT when the popup was placed. Take that away and the same reading
// inverts. A window resize (or a pinch zoom) shrinks what the reader can see
// under a rail row, the menu stays open and re-anchors - that is what this
// widget does - and the rail's next timestamp update lands a beat later. Asking
// only "is the trigger hidden" closes the menu there, for a row the viewport
// took and a content change did not, one frame after the resize kept it open.
// The trigger never moved. This is the bug the whole change exists to fix,
// arriving through the mutation path instead of the resize one.
test("a rail content change after a resize clipped the row leaves the menu open", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  const RAIL_TOP = 100;
  let railHeight = 400;
  // The trigger keeps its own screen position throughout: the viewport moved
  // under it, and then a text node changed. Nothing moved it.
  const triggerTop = 360;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    elements: { "rail-port": () => box(0, RAIL_TOP, 300, railHeight) },
    clientHeights: { "rail-port": () => railHeight },
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  const callbacks = captureMutations();
  // Every box stays silent: the resize reaches the widget through the window's
  // own event, and the mutation is the only other notification this test hands
  // it. What the boxes would have said is already in the resize handler.
  captureResize();
  const { flush } = captureFrames();
  render(
    <div data-testid="rail-port" style={{ overflowY: "auto" }}>
      <Menu trigger="Actions" items={items()} />
    </div>,
  );
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();
  const onRailChange = callbacks.get(screen.getByTestId("rail-port"));
  if (onRailChange === undefined) throw new Error("the menu observed no mutation for the rail scroller");

  // The reader shortens the window by 200 and the rail with it, so the row
  // the trigger sits on falls below the rail's client area. The menu stays
  // open and re-anchors - the placement pass that does it is the one that
  // records the trigger as already out of sight.
  setWindowSize({ innerHeight: 600 });
  railHeight = 200;
  fireEvent(window, new Event("resize"));
  flush();
  expect(screen.getByRole("menu")).toBeTruthy();

  // The rail's timestamp update for the row that just changed, arriving after
  // the resize. The trigger is hidden, and it was hidden when the popup was
  // placed: no layout change of this update's did that.
  act(() => {
    const record = { addedNodes: [], removedNodes: [] } as unknown as MutationRecord;
    Object.defineProperty(record, "target", { value: screen.getByTestId("rail-port") });
    onRailChange([record], {} as MutationObserver);
  });
  flush();

  expect(screen.getByRole("menu")).toBeTruthy();
});

// The half of that reading a window resize cannot stand in for. A PINCH ZOOM
// moves the visual viewport and leaves both `innerHeight` and every observed
// box exactly as they were, so the rail's own client area still holds the
// trigger and only the region the reader is looking at does not. The zoom's
// re-placement is a frame, and the rail's next content change lands before it:
// at that moment the recorded visibility still says "in sight", because it
// describes the placement from before the zoom. The viewport signature the
// placement pass recorded is then the only fact that separates this move from
// layout - without it the trigger reads as newly hidden and the menu closes on
// a gesture that is supposed to keep it.
test("a rail content change after a pinch zoom clipped the row leaves the menu open", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  const fakeViewport = stubVisualViewport({ width: 800, height: 400 });
  // The trigger sits at 300: inside the 0..400 the reader sees at the open, and
  // outside the 0..200 the zoom leaves them. The rail's own client area runs
  // 0..600 throughout, so the rail clips nothing either side of the gesture.
  const triggerTop = 300;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    elements: { "rail-port": () => box(0, 0, 300, 600) },
    clientHeights: { "rail-port": 600 },
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  const callbacks = captureMutations();
  captureResize();
  const { flush } = captureFrames();
  render(
    <div data-testid="rail-port" style={{ overflowY: "auto" }}>
      <Menu trigger="Actions" items={items()} />
    </div>,
  );
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();
  const onRailChange = callbacks.get(screen.getByTestId("rail-port"));
  if (onRailChange === undefined) throw new Error("the menu observed no mutation for the rail scroller");

  // The reader pinches, and the visible region shrinks under the trigger. The
  // queued re-placement has NOT run when the next record arrives.
  fakeViewport.width = 800;
  fakeViewport.height = 200;
  fakeViewport.dispatchEvent(new Event("resize"));
  act(() => {
    const record = { addedNodes: [], removedNodes: [] } as unknown as MutationRecord;
    Object.defineProperty(record, "target", { value: screen.getByTestId("rail-port") });
    onRailChange([record], {} as MutationObserver);
  });
  flush();

  expect(screen.getByRole("menu")).toBeTruthy();
});

// A content change can carry the trigger out of sight with no scroll behind it.
// An insertion BELOW the row the browser anchors pushes everything under it
// down, so a trigger near the bottom of the rail's scrollport slides behind the
// header while `scrollTop` never moves - no event to classify, nothing to
// classify it from, and the popup is re-positioned and left holding keyboard
// focus on a trigger no reader can see. The visibility question has to be asked
// after the change itself, and it separates the two answers a change has.
test("a rail content change that clips the trigger dismisses the menu without scrolling the rail", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  let triggerTop = 300;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    elements: {
      "rail-port": () => box(0, 100, 300, 300),
      "rail-row": () => box(0, 120, 300, 40),
    },
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  const callbacks = captureMutations();
  const { flush } = captureFrames();
  render(
    <div data-testid="rail-port" style={{ overflowY: "auto" }}>
      <div data-testid="rail-row">Steady live session</div>
      <Menu trigger="Actions" items={items()} />
    </div>,
  );
  const scroller = screen.getByTestId("rail-port");
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 1200 });
  Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 300 });
  scroller.scrollTop = 200;
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();
  const onRailChange = callbacks.get(scroller);
  if (onRailChange === undefined) throw new Error("the menu observed no mutation for the rail scroller");
  const offsetBefore = scroller.scrollTop;
  // A live session arrives below the anchored row and pushes the trigger out
  // of the scrollport, which ends at 400. The offset does not move: this is
  // the change the browser makes no correction for, and the popup's own
  // re-anchoring pass would otherwise follow the trigger behind the header.
  triggerTop = 500;
  act(() => {
    const record = { addedNodes: [], removedNodes: [] } as unknown as MutationRecord;
    Object.defineProperty(record, "target", { value: scroller });
    onRailChange([record], {} as MutationObserver);
  });
  flush();
  expect(screen.queryByRole("menu")).toBeNull();
  // Dismissed, and the rail's own offset is where the reader left it - the
  // menu's dismissal is never allowed to move the page under them.
  expect(scroller.scrollTop).toBe(offsetBefore);
});

// The other direction, so the answer is not "a rail content change dismisses":
// a change that moves the trigger while leaving it inside the scrollport is a
// live update the menu has to survive and follow.
test("a rail content change that leaves the trigger visible re-anchors the menu", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  let triggerTop = 300;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    elements: {
      "rail-port": () => box(0, 100, 300, 300),
      "rail-row": () => box(0, 120, 300, 40),
    },
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  const callbacks = captureMutations();
  const { flush } = captureFrames();
  render(
    <div data-testid="rail-port" style={{ overflowY: "auto" }}>
      <div data-testid="rail-row">Steady live session</div>
      <Menu trigger="Actions" items={items()} />
    </div>,
  );
  const scroller = screen.getByTestId("rail-port");
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 1200 });
  Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 300 });
  scroller.scrollTop = 200;
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu").style.top).toBe("332px"); // 300 + 28 + 4
  const onRailChange = callbacks.get(scroller);
  if (onRailChange === undefined) throw new Error("the menu observed no mutation for the rail scroller");
  // The insertion pushes the trigger 40 down the screen, still well inside
  // the scrollport's 100..400: the menu follows it and stays open.
  triggerTop = 340;
  act(() => {
    const record = { addedNodes: [], removedNodes: [] } as unknown as MutationRecord;
    Object.defineProperty(record, "target", { value: scroller });
    onRailChange([record], {} as MutationObserver);
  });
  flush();
  expect(screen.getByRole("menu").style.top).toBe("372px"); // 340 + 28 + 4
});

// --- the software keyboard is not a dismiss gesture -----------------------
// index.html sets `interactive-widget=resizes-content`, so on Android Chrome
// the layout viewport grows back when the keyboard closes, and the window
// fires `resize` for it. Opening this menu from the composer's control row is
// what closes the keyboard: FocusScope moves focus out of the editor. That
// resize carries no pointer press, so it is not the reader dismissing
// anything. The menu must stay open AND follow the trigger (a fix that merely
// stopped closing could leave it detached).
test("a keyboard-dismissal resize leaves the composer's menu open and re-anchored", async () => {
  const user = userEvent.setup();
  // Geometry chosen so the placement can only come out right if BOTH the
  // trigger's new rect and the new viewport height are read after the resize.
  // Popup 160x120, TRIGGER_GAP 4, EDGE_MARGIN 8.
  //
  //   keyboard up   (height 400): trigger top 300 -> below overflows, flips
  //                               above: 300 - 4 - 120 = 176
  //   keyboard gone (height 800): trigger top 500 -> below fits: 528 + 4 = 532
  //
  // A stale trigger rect (300) with the new height still flips to 176; a stale
  // viewport (400) with the new rect overflows and flips to 376. Only the
  // fresh measurement gives 532, so this test fails on either stale input.
  let triggerTop = 300;
  stubWindowSize({ innerHeight: 400 });
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  render(<ComposerLikeSurface />);

  const editor = screen.getByRole("textbox", { name: "Message" });
  await user.click(editor);
  expect(document.activeElement).toBe(editor);

  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();
  // The focus move that dismisses the Android keyboard: the editor the
  // person was typing in no longer has focus, and a menu item has it.
  expect(document.activeElement).not.toBe(editor);
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Rename" }));
  expect(screen.getByRole("menu").style.top).toBe("176px"); // flipped above

  // The keyboard is gone: the layout viewport grew by its height, the
  // composer moved down with it, and the browser reports both.
  triggerTop = 500;
  setWindowSize({ innerHeight: 800 });
  fireEvent(window, new Event("resize"));

  expect(screen.getByRole("menu")).toBeTruthy();
  expect(screen.getByRole("menu").style.top).toBe("532px"); // fits below again
});

// The negative direction: the menu is still live after that resize, and a
// genuine press outside still dismisses it. Without this, a fix that simply
// stopped closing the menu would pass the test above.
test("an outside press still closes the menu after a keyboard-dismissal resize", async () => {
  const user = userEvent.setup();
  render(
    <>
      <ComposerLikeSurface />
      <Button type="button">Elsewhere</Button>
    </>,
  );
  await user.click(screen.getByRole("textbox", { name: "Message" }));
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();

  fireEvent(window, new Event("resize"));
  expect(screen.getByRole("menu")).toBeTruthy();

  await user.click(screen.getByRole("button", { name: "Elsewhere" }));
  expect(screen.queryByRole("menu")).toBeNull();
});

// A slow drag is still a drag. A trackpad advances the rail one CSS pixel per
// event and leaves the trigger exactly where it was in the content, so the only
// thing that moved is the reader. The rounding tolerance exists for a browser's
// correction, which carries the content the way the offset went - a correction
// it can only make by moving something. Without that direction requirement
// every 1px event falls inside the tolerance, the baseline is refreshed each
// time, and one slow gesture scrolls the rail a long way with the menu still
// open and focus trapped in it.
test("a one-pixel rail scroll dismisses the menu", async () => {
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
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 600 });
  Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 200 });
  scroller.scrollTop = 340;
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();
  // One pixel, and the trigger slides one pixel UP the screen as it does for
  // a real scroll: its place in the content is unchanged, which is what makes
  // this the reader leaving rather than the browser holding the view.
  scroller.scrollTop = 341;
  triggerTop = 299;
  fireEvent.scroll(scroller);
  flush();
  expect(screen.queryByRole("menu")).toBeNull();
});
