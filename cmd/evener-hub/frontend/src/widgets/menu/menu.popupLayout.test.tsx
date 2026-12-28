import { act, fireEvent, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { useEffect, useState } from "react";
import { expect, test, vi } from "vitest";
import { Menu, type MenuItem } from "./index";
import {
  box,
  ComposerLikeSurface,
  captureFrames,
  captureMutations,
  captureResize,
  items,
  sessionActionsItems,
  setWindowSize,
  stubMenuLayout,
  stubVisualViewport,
  stubWindowSize,
} from "./menuTestUtils";

// A pinch zoom moves the trigger out of the visual viewport and caps the
// popup's width in one gesture. The resize path answers it by re-placing, and
// the cap then changes the POPUP's own box - which the observer also sees.
// That observation is placement's own consequence, so it can never be the
// dismissal: judging it by the trigger's visibility closed the menu on a
// viewport move, which is the class of bug this widget exists to avoid. The
// trigger was in sight when the popup was placed; the zoom, not layout, took it
// out.
test("a pinch zoom that caps the popup leaves the menu open", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 1200 });
  const fakeViewport = stubVisualViewport({ width: 800, height: 400 });
  // The trigger sits at 300, inside the 0..400 the reader sees.
  stubMenuLayout({
    trigger: () => box(100, 300, 40, 28),
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  const resize = captureResize();
  const { flush } = captureFrames();
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();

  // The reader pinches, and the visible region shrinks under the trigger: the
  // trigger is now past the visible bottom, and the narrow cap makes the
  // popup wrap. The resize path re-places the popup there.
  fakeViewport.width = 120;
  fakeViewport.height = 200;
  fakeViewport.dispatchEvent(new Event("resize"));
  flush();

  // The popup's own box changed with the cap, and the observer reports it.
  const popup = screen.getByRole("menu");
  resize.fire([{ target: popup } as unknown as ResizeObserverEntry]);
  flush();

  // Still open: the viewport moved, and a viewport move re-anchors.
  expect(screen.getByRole("menu")).toBeTruthy();
});

// The mirror of that dismissal, and the reason "is it visible now" cannot make
// it on its own. The reader shrinks the window, the rail closes over the
// trigger, and the menu stays open and re-anchors - that is what this widget
// does. Then a live row arrives ABOVE the browser's scroll anchor: scroll
// anchoring holds the row the reader was looking at exactly where it is on
// screen and moves the offset to pay for the insertion. The trigger does not
// move by a pixel. The scroll handler sees a genuine correction - the geometry
// says so - and dismisses on it, which takes the menu away for the very resize
// that just kept it open.
//
// Nothing here changes the trigger's position: not the shrink, not the
// insertion, not the correction. Both ends of the sequence are offscreen, so
// only "was it visible when the popup was placed" separates the correction that
// follows a resize from the one that follows nothing at all.
test("a scroll correction after a resize clipped the trigger leaves the menu open", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  // The rail's box runs 100..(100 + railHeight); the trigger sits at 360, in
  // sight until the window shrinks.
  const RAIL_TOP = 100;
  let railHeight = 400;
  const triggerTop = 360;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    elements: {
      "rail-port": () => box(0, RAIL_TOP, 300, railHeight),
      "rail-row": () => box(0, 20, 300, 40),
    },
    clientHeights: { "rail-port": () => railHeight },
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  // Both observers stay silent. The shrink reaches the widget through the
  // window's own resize, and the anchoring correction through the scroll the
  // browser emits for it - which is the whole path under test.
  captureResize();
  captureMutations();
  const { flush } = captureFrames();
  const view = render(
    <div data-testid="rail-port" style={{ overflowY: "auto" }}>
      <div data-testid="rail-row">Steady live session</div>
      <Menu trigger="Actions" items={items()} />
    </div>,
  );
  const scroller = screen.getByTestId("rail-port");
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 1200 });
  // 340 of scroll in a 400px box: the offset sits inside the range, so the
  // correction below is an anchoring adjustment and not a clamp.
  scroller.scrollTop = 340;
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();

  // The reader shortens the window and the rail with it, so the trigger falls
  // below the rail's client area. The menu stays - and this is the placement
  // that records the trigger as already out of sight.
  setWindowSize({ innerHeight: 600 });
  railHeight = 200;
  fireEvent(window, new Event("resize"));
  flush();
  expect(screen.getByRole("menu")).toBeTruthy();

  // A live row arrives ABOVE the anchored row. The browser holds the anchored
  // row still on screen and moves the offset by the row's height, so the
  // trigger - below both - does not move at all. Inserted into the DOM for
  // real, so nothing about this sequence is a handler call.
  const railRow = screen.getByTestId("rail-row");
  const arriving = document.createElement("div");
  arriving.textContent = "Session that just went live";
  railRow.before(arriving);
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 1240 });
  scroller.scrollTop = 380;
  fireEvent.scroll(scroller);
  flush();

  expect(screen.getByRole("menu")).toBeTruthy();
  view.unmount();
});

// A scroller emits `scroll` when a LIVE list grows above the reader too, and
// that one must not take the menu away. A row arriving in the rail's Live
// section moves the pinned section - and the trigger inside it - deeper into
// the rail's content, and the browser answers by moving the offset by the same
// amount, which is what holds the reader's view still. The offset is inside
// the valid range the whole time and no window ever grew, so neither a clamp
// nor a resize explains it. What explains it is the geometry: the offset moved
// by exactly as much as the trigger moved inside the content.
test("a live row arriving above the trigger anchors the scroll and leaves the menu open", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  // The trigger's own screen position: the browser's adjustment exists to hold
  // it still, so it does not move.
  const triggerTop = 300;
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
  // The rail scrolled past Live: 300 of 300 available in a 200px box.
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 500 });
  Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 200 });
  scroller.scrollTop = 300;
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu").style.top).toBe("332px"); // 300 + 28 + 4

  // A session enters Live above the visible area. The rail's content grows by
  // the 40px the row takes, and the browser moves the offset by the same 40
  // to keep the pinned section where the reader is looking: 340 of a new
  // 360. Inside the range, with no clamp and no resize anywhere.
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 560 });
  scroller.scrollTop = 340;
  fireEvent.scroll(scroller);
  flush();

  // The trigger never left the reader's screen, so the menu is still theirs -
  // still open, and still sitting on the trigger.
  expect(screen.getByRole("menu")).toBeTruthy();
  expect(screen.getByRole("menu").style.top).toBe("332px");
});

// The row and the offset are read at different precisions: `offsetTop` is an
// integer, `scrollTop` is not. A browser's anchoring correction can be the
// fractional half of that pair, and an exact comparison then reads 37 against
// 36.5 as a swipe - judging the earlier look at an offset nobody chose and
// reading a loss no layout produced. Two looks half a pixel apart show the same
// part of the row, so the reader keeps their place.
test("a fractional anchoring adjustment does not read as a swipe", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  const PORT = 120;
  const ROW = 44;
  // A 100px leading block above five 44px rows: 320 of content in a 120px
  // scrollport, so the reader can reach 200.
  let leading = 100;
  stubMenuLayout({
    trigger: () => box(100, 300, 40, 28),
    popup: {
      rect: () => box(0, 0, 160, PORT),
      rows: { height: ROW, top: (index) => Math.round(leading + index * ROW) },
    },
  });
  // offsetTop reports WHOLE pixels - that is the whole difficulty. The
  // fractional leading block the browser actually laid out arrives here
  // rounded, and it is the offset that carries the half.
  const { flush } = captureFrames();
  const five: MenuItem[] = [
    { id: "rename", label: "Rename", onSelect: vi.fn() },
    { id: "duplicate", label: "Duplicate", onSelect: vi.fn() },
    { id: "archive", label: "Archive", onSelect: vi.fn() },
    { id: "delete", label: "Delete", onSelect: vi.fn() },
    { id: "pin", label: "Pin", onSelect: vi.fn() },
  ];
  render(<Menu trigger="Actions" items={five} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  const focused = screen.getByRole("menuitem", { name: "Archive" });
  const popup = screen.getByRole("menu");
  Object.defineProperty(popup, "scrollHeight", { configurable: true, value: leading + 5 * ROW });
  focused.focus();
  expect(document.activeElement).toBe(focused);
  // Archive spans 188..232. The reader is at 196, so the visible area runs
  // 196..316 and the row's first 8px are above it - clipped, and left there
  // deliberately.
  popup.scrollTop = 196;
  fireEvent.scroll(popup);
  expect(popup.scrollTop).toBe(196);

  // A live update inserts 36.5 above it. The browser gives back exactly that
  // 36.5 of offset to hold the view, and `offsetTop` reports the row's own
  // move as 36 - the nearest whole pixel - while the offset carries the .5.
  // Half a pixel is the entire difference between the two looks, and the
  // visible interval moves by that half: 8px clipped becomes 7.5px. Only a
  // comparison that reads both at the same precision can see that as the same
  // view; an exact one calls it a swipe, rebases the earlier look onto
  // 159.5, finds the row fully visible there and 7.5px clipped now, and
  // scrolls back to a row the reader had scrolled past.
  leading = 63.5;
  Object.defineProperty(popup, "scrollHeight", { configurable: true, value: leading + 5 * ROW });
  popup.scrollTop = 159.5;
  fireEvent.scroll(popup);
  flush();

  // The reader keeps the offset they chose, and focus stays on their row.
  expect(popup.scrollTop).toBe(159.5);
  expect(document.activeElement).toBe(focused);
});

// A clamp can move the row and the offset up by the same amount, and then the
// same part of the row is on screen at both looks.
//
// Four rows of 44 below an 88px leading group: 264 of content in a 120px
// scrollport, so the end of the range is 144 and that is where the reader is.
// Rename, the second row, spans 132..176, so the scrollport clips its first 12
// pixels and shows 144..176 - its last 32. It is clipped rather than whole only
// because three rows follow it: a row must sit at least a scrollport's worth of
// content from the end for a bottom-of-range offset to cut into its top.
//
// The leading group then shrinks by 44: every row moves up 44, the content ends
// at 220, the new maximum is 100, and the browser clamps 144 down to it. Rename
// now spans 88..132 and the scrollport runs 100..220, showing 100..132 - the
// same 12..44 of the row, so the same 32 pixels of it. Absolute coordinates name
// different numbers in both looks; relative to the row, the two are identical.
test("a clamp that moves the row and the offset together keeps the reader's place", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  const PORT = 120;
  const rowHeight = 44;
  // The leading Stop/Steer block, which a turn's end shrinks.
  let leadingRows = 88;
  stubMenuLayout({
    trigger: () => box(100, 300, 40, 28),
    popup: {
      rect: () => box(0, 0, 160, PORT),
      rows: { height: rowHeight, top: (index) => leadingRows + index * rowHeight },
    },
  });
  const { flush } = captureFrames();
  const four: MenuItem[] = [
    { id: "overview", label: "Overview", onSelect: vi.fn() },
    { id: "rename", label: "Rename", onSelect: vi.fn() },
    { id: "delete", label: "Delete", onSelect: vi.fn() },
    { id: "pin", label: "Pin", onSelect: vi.fn() },
  ];
  render(<Menu trigger="Actions" items={four} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  const focused = screen.getByRole("menuitem", { name: "Rename" });
  const popup = screen.getByRole("menu");
  // 88 + four rows of 44 = 264 of content in a 120px scrollport.
  Object.defineProperty(popup, "scrollHeight", { configurable: true, value: 264 });
  focused.focus();
  expect(document.activeElement).toBe(focused);
  // The reader scrolls to the end, 144 of 144, and Rename's top is clipped.
  popup.scrollTop = 144;
  fireEvent.scroll(popup);
  expect(popup.scrollTop).toBe(144);

  // A turn ends: 44px of leading content goes, every row moves up with it, and
  // the offset is past the new maximum of 100 - so the browser clamps it.
  leadingRows = 44;
  Object.defineProperty(popup, "scrollHeight", { configurable: true, value: 220 });
  popup.scrollTop = 100;
  fireEvent(window, new Event("resize"));
  flush();

  // The same 12..44 of Rename is on screen as before the update.
  expect(popup.scrollTop).toBe(100);
  expect(document.activeElement).toBe(focused);
});

// The reader's scroll and the list change race, and the list change can win.
// They swipe the popup toward the lower actions and a session update adds an
// entry in the same tick, before the popup's own `scroll` event is delivered.
// The offset is already the new one and the recorded look still has the old
// one, so a comparison across the two reads the reader's own movement as the
// layout having clipped their row - and scrolls them back to the top, away
// from the actions they were reaching for.
test("a list change that lands before the popup's scroll event leaves the reader alone", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  const PORT = 120;
  stubMenuLayout({
    trigger: () => box(100, 300, 40, 28),
    popup: {
      rect: () => box(0, 0, 160, PORT),
      rows: { height: 44, top: (index) => index * 44 },
    },
  });
  const { flush } = captureFrames();
  // Four rows: three 44px rows in a 120px scrollport would allow only 12px of
  // scrolling, so the 40px swipe below would be a position no browser could
  // reach. Four give 56px of range, which holds it.
  const three: MenuItem[] = [
    { id: "overview", label: "Overview", onSelect: vi.fn() },
    { id: "archive", label: "Archive", onSelect: vi.fn() },
    { id: "rename", label: "Rename", onSelect: vi.fn() },
    { id: "pin", label: "Pin", onSelect: vi.fn() },
  ];
  function WithDelete({ added }: { added: boolean }) {
    const extra: MenuItem[] = added ? [{ id: "delete", label: "Delete", onSelect: vi.fn() }] : [];
    return <Menu trigger="Actions" items={[...three, ...extra]} />;
  }
  const view = render(<WithDelete added={false} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  const focused = screen.getByRole("menuitem", { name: "Overview" });
  expect(document.activeElement).toBe(focused);
  const popup = screen.getByRole("menu");

  // The reader swipes down to the lower actions and the offset lands on 40.
  // The popup's own `scroll` event has NOT been delivered yet: that ordering
  // is the whole point, so it is forced here by not firing it.
  popup.scrollTop = 40;

  // A session update adds Delete, below everything, so it is appended after
  // the swipe. The list change re-runs the effect at the new offset.
  view.rerender(<WithDelete added />);
  flush();

  // The reader keeps the place they swiped to: their row and the scrollport
  // are exactly as they were, and nothing above them changed.
  expect(popup.scrollTop).toBe(40);
  expect(document.activeElement).toBe(focused);
});

// A Live session moving from Idle to Working crosses the row the browser is
// anchoring on. Both bands stay populated and the moved row keeps its height,
// so the series of rows above the trigger is exactly as tall as it was: the
// trigger's place in the content does not move at all. The browser still
// corrects the offset to keep the row it anchored where the reader is looking.
// A classifier that reads only the trigger sees an unexplained offset change
// and takes that for a drag, closing a menu whose trigger has not moved.
//
// The fixture nests the rail the way it really nests, because a FLAT one asks
// the wrong question. The real rail is a Live heading, then the rows under it.
// The heading is a boxed leaf and comes first in document order, but the reader
// has scrolled past it - it is above the scrollport - and it does not move in
// the content when a row changes bands beneath it. A witness taken there
// reports that nothing happened while the browser corrects the offset around
// the row it is actually looking at, so the reference has to be a row the
// reader can see.
test("a live row changing bands leaves the menu open on its trigger", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  // The rail as it actually nests: a Live SECTION wrapper holding the band's
  // heading and the row the browser anchors on. The wrapper and the heading are
  // fixed in the CONTENT - the rows move between bands inside the section, so
  // neither grows nor moves relative to the rail - which means their content
  // positions are unchanged while the offset moves. The heading sits above the
  // scrollport, exactly as it does once the reader has scrolled past it, and
  // the row inside the section is the only reference that can answer.
  let sectionTop = 100;
  let headingTop = -40;
  let witnessTop = 120;
  let triggerTop = 300;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    elements: {
      "live-section": () => box(100, sectionTop, 200, 200),
      "live-heading": () => box(100, headingTop, 200, 20),
      "live-row": () => box(100, witnessTop, 200, 40),
    },
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  const { flush } = captureFrames();
  render(
    <div data-testid="owning-scroller" style={{ overflowY: "auto" }}>
      <div data-testid="live-section">
        <div data-testid="live-heading">Live</div>
        <div data-testid="live-row">Live session</div>
      </div>
      <Menu trigger="Actions" items={items()} />
    </div>,
  );
  const scroller = screen.getByTestId("owning-scroller");
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 600 });
  Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 200 });
  scroller.scrollTop = 340;
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu").style.top).toBe("332px"); // 300 + 28 + 4

  // The session crosses from Idle into Working. Nothing changes height, so the
  // trigger sits at exactly the same place in the CONTENT - but the browser
  // holds the row it anchored at the same place on SCREEN, and gives back 24
  // of offset to do it. The trigger slides down those 24 on screen, and the
  // section wrapper and its heading - both fixed in the content - slide down
  // with the offset so that their own content positions stay exactly where
  // they were. Only the row inside the section explains the offset.
  scroller.scrollTop = 316;
  triggerTop = 324;
  sectionTop = 124;
  headingTop = -16;
  fireEvent.scroll(scroller);
  flush();

  // Still on screen and still the reader's: nothing they did moved it.
  expect(screen.getByRole("menu")).toBeTruthy();
  expect(screen.getByRole("menu").style.top).toBe("356px"); // 324 + 28 + TRIGGER_GAP

  // The reading above must not turn into "a scroll never dismisses". The
  // reader drags the rail 40px: the content is untouched, so every row -
  // including the one the browser held still a moment ago - moves up the
  // screen by 40 while its place in the content stays put, and the trigger
  // slides out from under the popup.
  scroller.scrollTop = 356;
  triggerTop = 284;
  witnessTop = 80;
  headingTop = -56;
  sectionTop = 84;
  fireEvent.scroll(scroller);
  flush();
  expect(screen.queryByRole("menu")).toBeNull();
});

// The rail's session rows carry the Actions trigger, so the trigger sits INSIDE
// the Live band - the same section the browser's anchor row is in, not a
// sibling of it. A witness scan that skips any group holding the trigger
// therefore walks past the only section the anchor can be in, finds nothing,
// and reports an unexplained offset change: the menu closes on a band change
// that never moved its trigger. The anchor's own row is the answer, and it is
// reachable only by descending INTO the section the trigger lives in, with the
// trigger's own subtree excluded.
test("a band change inside the trigger's own section leaves the menu open", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  // The heading is above the scrollport, exactly as it is once the reader has
  // scrolled past it: it cannot speak for the row the browser is holding.
  let headingTop = -40;
  let witnessTop = 120;
  let triggerTop = 300;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    elements: {
      "live-heading": () => box(100, headingTop, 200, 20),
      "live-row": () => box(100, witnessTop, 200, 40),
    },
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  const { flush } = captureFrames();
  render(
    <div data-testid="owning-scroller" style={{ overflowY: "auto" }}>
      <div data-testid="live-section">
        <div data-testid="live-heading">Live</div>
        <div data-testid="live-row">Live session</div>
        <div data-testid="trigger-row">
          <Menu trigger="Actions" items={items()} />
        </div>
      </div>
    </div>,
  );
  const scroller = screen.getByTestId("owning-scroller");
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 600 });
  Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 200 });
  scroller.scrollTop = 340;
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu").style.top).toBe("332px"); // 300 + 28 + 4

  // The session in the row above crosses from Idle into Working. Nothing
  // changes height, so the trigger keeps its place in the CONTENT - but the
  // browser holds its anchor at the same place on SCREEN and gives back 24 of
  // offset to do it. Only the row it held explains that: its own content
  // position moved by exactly the offset the browser gave back.
  scroller.scrollTop = 316;
  triggerTop = 324;
  headingTop = -16;
  fireEvent.scroll(scroller);
  flush();

  // Still the reader's: nothing they did moved it, and the popup followed the
  // trigger to where it now sits.
  expect(screen.getByRole("menu")).toBeTruthy();
  expect(screen.getByRole("menu").style.top).toBe("356px"); // 324 + 28 + 4

  // The reading above must not turn into "a scroll never dismisses". The
  // reader drags the rail 40px: content untouched, so the trigger and the row
  // the browser held a moment ago both move up the screen with their places
  // in the content exactly where they were.
  scroller.scrollTop = 356;
  triggerTop = 284;
  witnessTop = 80;
  headingTop = -56;
  fireEvent.scroll(scroller);
  flush();
  expect(screen.queryByRole("menu")).toBeNull();
});

// A rail does not stand still: rows arrive and leave on every update, so the
// row the browser anchored on a moment ago is often gone by the next one. A
// witness set carried over from the survivors is, after a few updates, a set of
// rows the browser no longer looks at - and the row it is holding now has never
// been recorded, because a set built only from what survived never adds
// anything. The correction then has no element that moved with it, and the menu
// closes on an update nobody caused.
//
// The surviving row is what makes this discriminating: with nothing left, a
// fresh set is taken anyway and the defect hides. Here the band's second row
// stays, so a survivor-only set stays non-empty - and stale.
test("a live update that replaces the anchored row still leaves the menu open", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  let triggerTop = 300;
  // The row the browser holds still sits at 120 on screen. It is replaced by a
  // DIFFERENT element after the first update, so only a set retaken then can
  // name it. The row below survives both updates but CANNOT stand in for it:
  // a second session arrives between the two, so the survivor slides DOWN the
  // screen while the offset comes down - its place in the content moved the
  // opposite way from the offset, which is what tells the classifier it is not
  // the row being held.
  const anchorTop = 120;
  let survivorTop = 160;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    elements: {
      "anchor-row": () => box(100, anchorTop, 200, 40),
      "survivor-row": () => box(100, survivorTop, 200, 40),
    },
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  const resize = captureResize();
  const { flush } = captureFrames();
  function Rail({ anchorLabel }: { anchorLabel: string }) {
    return (
      <div data-testid="owning-scroller" style={{ overflowY: "auto" }}>
        <div data-testid="live-band">
          {/* keyed by the label so a new session is a DIFFERENT element: React
              would otherwise reuse the node and only change its text, which is
              not the replacement this fixture is about. */}
          <div data-testid="anchor-row" key={anchorLabel}>
            {anchorLabel}
          </div>
          <div data-testid="survivor-row">Steady live session</div>
        </div>
        <Menu trigger="Actions" items={items()} />
      </div>
    );
  }
  const view = render(<Rail anchorLabel="First live session" />);
  const scroller = screen.getByTestId("owning-scroller");
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 600 });
  Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 200 });
  scroller.scrollTop = 340;
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();

  // First update: the row the browser was holding ends and a DIFFERENT row
  // arrives in the same slot. Nothing changes height, so nothing scrolls and
  // the trigger does not move. The pane reports the reflow, and the placement
  // pass is where a settled baseline is recorded - the pass that has to take
  // a fresh set, because the row now in that slot has never been in one.
  view.rerender(<Rail anchorLabel="Second live session" />);
  resize.fire();
  flush();
  expect(screen.getByRole("menu")).toBeTruthy();

  // Second update: a session changes bands across the row the browser is
  // holding NOW - the replacement - and corrects the offset by 24 to hold it
  // still. The trigger's place in the content does not change, and the
  // surviving row does not move either, so the replacement is the only
  // element that explains those 24. A set carried over from the survivors
  // reads this as a reader's scroll and closes the menu.
  scroller.scrollTop = 316;
  triggerTop = 324;
  // The browser holds the anchor exactly where it is on screen (120), which
  // is its content position moving by the 24 the offset gave back. A session
  // arriving between the two rows pushes the survivor DOWN to 200, so its
  // content position rises by 16 while the offset falls by 24.
  survivorTop = 200;
  fireEvent.scroll(scroller);
  flush();

  expect(screen.getByRole("menu")).toBeTruthy();
  expect(screen.getByRole("menu").style.top).toBe("356px"); // 324 + 28 + TRIGGER_GAP
});

// The mirror of the reading above, and the reason it cannot be one-directional:
// a rail loses rows as well as gaining them. A session ends, its Live row goes
// above the visible area, and the browser lowers the offset by the height that
// left so the pinned section stays where the reader is looking. Both offsets
// are inside the range, so nothing was clamped, and the trigger never moved on
// screen. A classifier that only accepts a GROWING offset reads this as the
// reader scrolling and takes the menu away on a live update they did not cause.
test("a live row leaving above the trigger anchors the scroll and leaves the menu open", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  const triggerTop = 300;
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
  // The rail scrolled deep into Live: 340 of 400 available in a 200px box, so
  // the offset sits well inside the range rather than at its end.
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 600 });
  Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 200 });
  scroller.scrollTop = 340;
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu").style.top).toBe("332px"); // 300 + 28 + 4

  // A session ends and its Live row leaves above the visible area. The rail's
  // content shrinks by the 40 the row took, and the browser lowers the offset
  // by the same 40 to hold the pinned section still: 300 of a new 360. The
  // previous offset of 340 was inside that range too, so the browser is not
  // correcting an invalid position - this is anchoring, and only the
  // direction of the offset change separates it from a reader's scroll.
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 560 });
  scroller.scrollTop = 300;
  fireEvent.scroll(scroller);
  flush();

  // The trigger is exactly where the reader left it, so the menu stays.
  expect(screen.getByRole("menu")).toBeTruthy();
  expect(screen.getByRole("menu").style.top).toBe("332px");
});

// A rail scrolls SIDEWAYS when a deeply nested row is wider than it is. The row
// that made it wide can then disappear while the rail is at its inline limit,
// and the browser clamps `scrollLeft` - with `scrollTop` untouched. A
// classifier that reads only the vertical offset finds no change at all, so it
// cannot tell that correction from nothing happening, and the menu of an
// untouched, still-visible row closes because something left elsewhere in the
// rail. Both numbers come from the scroller itself, so a reader scrolling
// sideways to a legal place is still the reader.
test("a horizontal clamp from a vanished wide row leaves the menu open", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  stubMenuLayout({
    trigger: () => box(100, 300, 40, 28),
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
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 600 });
  // The box above is 600 tall with no border, so the client area is that
  // whole height: a browser cannot report a client area smaller than its
  // border box, and a 300px one would put the trigger at y=300 outside the
  // rail before anything horizontal happened.
  Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 600 });
  // The rail is 300 wide and its widest row makes 500 of content, so 200 is
  // the furthest inline offset - and that is where the reader left it.
  Object.defineProperty(scroller, "scrollWidth", { configurable: true, value: 500 });
  Object.defineProperty(scroller, "clientWidth", { configurable: true, value: 300 });
  scroller.scrollLeft = 200;
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();
  // The wide row disappears, so the rail's inline range falls to 80 and the
  // browser pulls scrollLeft back to it. The trigger never moved and the
  // vertical offset is untouched throughout.
  Object.defineProperty(scroller, "scrollWidth", { configurable: true, value: 380 });
  scroller.scrollLeft = 80;
  fireEvent.scroll(scroller);
  flush();
  expect(screen.getByRole("menu")).toBeTruthy();
  // A reader scrolling sideways to a place that was already legal is not a
  // clamp: the offset arrives from inside the range, so the reading that
  // separates them cannot excuse it.
  Object.defineProperty(scroller, "scrollWidth", { configurable: true, value: 500 });
  scroller.scrollLeft = 120;
  fireEvent.scroll(scroller);
  flush();
  expect(screen.queryByRole("menu")).toBeNull();
});

// The other side of that reading, and the one that keeps this a fix rather than
// a suppression: a scroll that really does slide the trigger out from under the
// popup still closes the menu. Here the rail's content is untouched and the
// reader scrolled 40px down it, so the trigger ends 40px HIGHER on screen while
// the offset gains exactly those 40 - its place in the content is unmoved, and
// that is what makes the offset change the reader's.
// An inline correction does not excuse movement on the OTHER axis. The wide row
// leaves, so the browser gives back the inline offset the moment the reader is
// also scrolling down: the inline half is the browser's, the vertical half is
// theirs. Reading the clamp first and returning on it kept the menu open with
// keyboard focus through a scroll the reader did make.
test("an inline clamp does not excuse a vertical scroll the reader made", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  let triggerTop = 300;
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
  scroller.scrollLeft = 200;
  scroller.scrollTop = 100;
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();

  // The wide row goes: the inline range falls to 80, so 200 is past it and
  // 80 is the endpoint. In the same moment the reader scrolls 40 down, so the
  // trigger rises 40 on screen while its place in the content grows by 100 -
  // no correction explains that, and the vertical range was never clamped.
  Object.defineProperty(scroller, "scrollWidth", { configurable: true, value: 380 });
  scroller.scrollLeft = 80;
  scroller.scrollTop = 140;
  triggerTop = 260;
  fireEvent.scroll(scroller);
  flush();

  expect(screen.queryByRole("menu")).toBeNull();
});

// A live update can move the trigger twice before any scroll is classified, and
// only the SECOND of those movements is the browser's correction. A row
// arriving inside the visible area moves the trigger down while the offset
// stays put; the menu re-anchors around it. A later insertion above the visible
// area then makes the browser move the offset to hold the trigger where it now
// is, and that step has to be judged against the RE-ANCHORED position. Judged
// against the position from before the first insertion, both shifts land in one
// comparison, the offset step looks like a reader's scroll, and the menu closes.
test("a clamp after a live insertion still leaves the menu open and re-anchored", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  // The trigger's screen position, moved by the first insertion and then held
  // still by the browser's correction.
  let triggerTop = 300;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  // The menu follows the first insertion through this observer: no scroll
  // event is emitted for it, which is the whole difficulty.
  const resize = captureResize();
  const { flush } = captureFrames();
  render(
    <div data-testid="owning-scroller" style={{ overflowY: "auto" }}>
      <Menu trigger="Actions" items={items()} />
    </div>,
  );
  const scroller = screen.getByTestId("owning-scroller");
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 500 });
  Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 200 });
  scroller.scrollTop = 300;
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu").style.top).toBe("332px"); // 300 + 28 + 4

  // A session enters Live INSIDE the visible area: the trigger slides 40
  // down the content, and the offset is untouched. The pane reports a reflow
  // and the popup follows to 340 + 28 + 4.
  triggerTop = 340;
  resize.fire();
  flush();
  expect(screen.getByRole("menu").style.top).toBe("372px");

  // Now a second session enters ABOVE the visible area. The content grows by
  // 40, and the browser moves the offset by the same 40 so the trigger stays
  // where the reader is looking: 340 of a new 580.
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 580 });
  scroller.scrollTop = 340;
  fireEvent.scroll(scroller);
  flush();

  // The correction is the browser's, not the reader's: the menu is still
  // open and still on its trigger.
  expect(screen.getByRole("menu")).toBeTruthy();
  expect(screen.getByRole("menu").style.top).toBe("372px");
});

// The other side of that reading, and the one that keeps this a fix rather than
// a suppression: a scroll that really does slide the trigger out from under the
// popup still closes the menu. Here the rail's content is untouched and the
// reader scrolled 40px down it, so the trigger ends 40px HIGHER on screen while
// the offset gains exactly those 40 - its place in the content is unmoved, and
// that is what makes the offset change the reader's.
// One rail refresh can insert ABOVE the row the browser is anchoring on and
// BETWEEN that row and the trigger. The browser then moves the offset by what
// arrived above its anchor, while the trigger - which sits below both
// insertions - moves deeper by the sum of them. Requiring the offset step to
// EQUAL the trigger's movement dismisses exactly this case, even though the
// trigger is still on screen and the content above it did all the moving. The
// offset is a lower bound: it grew, and the content explains at least that much.
test("a refresh that inserts on both sides of the anchor still leaves the menu open", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  let triggerTop = 300;
  // The row the browser holds: 120 on screen before the correction and 120
  // after it, so its place in the content rises by exactly the 24 the offset
  // gives back. That is the evidence the unequal trigger movement is paid for
  // by something the browser held, rather than by the insertion alone.
  const anchorTop = 120;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    elements: { "anchor-row": () => box(100, anchorTop, 200, 40) },
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  // The pane's own layout notification, fired by hand: this is the reflow pass
  // that must refresh the recorded content position while the offset stays put.
  const resize = captureResize();
  const { flush } = captureFrames();
  render(
    <div data-testid="owning-scroller" style={{ overflowY: "auto" }}>
      <div data-testid="anchor-row">Pinned section</div>
      <Menu trigger="Actions" items={items()} />
    </div>,
  );
  const scroller = screen.getByTestId("owning-scroller");
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 500 });
  Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 200 });
  scroller.scrollTop = 300;
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();

  // A refresh inserts 40px above the visible area with the offset untouched:
  // the trigger slides 40 deeper into the content while the browser holds the
  // anchor where it was. The menu follows, and this is the pass that must
  // refresh the recorded content position - nothing has scrolled yet, so the
  // position from before it would be stale from here on.
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 620 });
  triggerTop = 260;
  resize.fire();
  flush();
  expect(screen.getByRole("menu").style.top).toBe("292px"); // 260 + 28 + TRIGGER_GAP

  // Now the browser's adjustment: it raises the offset by 24 to hold the
  // anchor, so 324 of a new 620. The trigger moves 40 deeper into the content
  // in total, so it slides a further 16 DOWN the screen (260 -> 276) while the
  // offset gives back 24 - the 16 arrived between the anchor and the trigger,
  // below the row the browser held. That is what makes the two numbers differ:
  // 40 of content movement against a 24 step. A classifier that required them
  // to be EQUAL would dismiss this, and so would one reading from the STALE
  // position, where 40 moved against a 24 step with the refresh missing. Only
  // "the content explains at least the step" from the refreshed position keeps
  // the menu open.
  scroller.scrollTop = 324;
  triggerTop = 276;
  fireEvent.scroll(scroller);
  flush();

  // Nobody dragged the rail: the trigger did not leave the screen, and the
  // popup followed the 16 it moved beyond the offset step.
  expect(screen.getByRole("menu")).toBeTruthy();
  expect(screen.getByRole("menu").style.top).toBe("308px"); // 276 + 28 + TRIGGER_GAP
});

// An insertion of its own moves every row below it, so it can make the trigger's
// content position grow by more than the offset in the same gesture a reader is
// scrolling - and "grew by at least as much" accepted that as the browser
// holding a row still. The row it actually held has not moved at all here, and
// that is the difference: the correction is paid for by the held row, never by
// the trigger alone. The menu is the reader's to close by scrolling, so this
// one must close.
test("a reader's scroll is not excused by a row arriving below the anchor", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  let triggerTop = 300;
  // The row the browser was holding. A reader's drag slides it UP the screen and
  // leaves its place in the content alone, which is the opposite of a
  // correction: the browser holds a row still on screen while the content moves
  // under it. This row reports nothing the reader did not do.
  let anchorTop = 120;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    elements: { "anchor-row": () => box(100, anchorTop, 200, 40) },
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  const { flush } = captureFrames();
  render(
    <div data-testid="owning-scroller" style={{ overflowY: "auto" }}>
      <div data-testid="anchor-row">Pinned section</div>
      <Menu trigger="Actions" items={items()} />
    </div>,
  );
  const scroller = screen.getByTestId("owning-scroller");
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 600 });
  Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 200 });
  scroller.scrollTop = 300;
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();

  // A 40px live row arrives BELOW the anchor and above the trigger, and the
  // reader drags 12px down the rail in the same pass. The trigger's place in
  // the content grows by the row's 40 - the drag adds nothing to a content
  // position - while the offset grows by 12. "Grew by at least as much" is
  // satisfied by exactly the 40 an insertion produces on its own, and 12 of
  // reader is hidden inside it. The row that was held moved 0 in the content
  // while sliding 12 up the screen, so nothing the browser held accounts for
  // the offset, and the menu goes.
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 640 });
  scroller.scrollTop = 312;
  triggerTop = 328;
  anchorTop = 108;
  fireEvent.scroll(scroller);
  flush();

  expect(screen.queryByRole("menu")).toBeNull();
});

// The correction can land a fraction short of the endpoint the whole-pixel
// `scrollHeight - clientHeight` describes: layout endpoints are fractional and
// those two properties are integers, so a browser makes 199.5 of a stated 200.
// An exact equality reads that as a reader's scroll and closes the menu while
// its trigger is still on screen. The tolerance must not become a licence,
// though: the offset still has to have been PAST the range it now allows, which
// a reader scrolling to the end never was.
test("a clamp that lands a fraction short of the endpoint still leaves the menu open", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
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
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 500 });
  Object.defineProperty(scroller, "clientHeight", { configurable: true, value: 200 });
  scroller.scrollTop = 300;
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu")).toBeTruthy();

  // The chip above the list disappears, so 500 of content becomes 400 in the
  // same 200px box: 300 is past the new 200, and the browser lands at 199.5
  // instead of 200 because its own endpoint is fractional.
  Object.defineProperty(scroller, "scrollHeight", { configurable: true, value: 400 });
  scroller.scrollTop = 199.5;
  triggerTop = 390;
  fireEvent.scroll(scroller);
  flush();

  // Still open, and following the trigger the correction moved.
  expect(screen.getByRole("menu")).toBeTruthy();
  expect(screen.getByRole("menu").style.top).toBe("422px"); // 390 + 28 + 4
});

// A row that was fully hidden stays fully hidden however it grows. The reader
// focused Overview, then scrolled down to the lower actions with focus still on
// it: all 44px of Overview are above a scrollport starting at 100. A live
// activity count then arrives and wraps its label onto a second line, so it is
// 60px tall - still entirely above the scrollport. A comparison that only counts
// hidden pixels calls that 44px hidden becoming 60px hidden, and scrolls back up
// to a row that was never on screen while the reader was reading Archive.
test("a label that wraps above a fully hidden focused row does not pull the reader back", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  let overviewHeight = 44;
  stubMenuLayout({
    trigger: () => box(100, 300, 40, 28),
    popup: {
      rect: () => box(0, 0, 160, 120),
      rows: {
        height: (index) => (index === 0 ? overviewHeight : 44),
        top: (index) => {
          let top = 0;
          for (let i = 0; i < index; i += 1) top += i === 0 ? overviewHeight : 44;
          return top;
        },
      },
    },
  });
  const { flush } = captureFrames();
  // Five 44px rows in a 120px scrollport give 100px of scroll range, so the
  // offset below is one a browser can actually reach. Four would have allowed
  // only 56px, and the test would have exercised a position the fixture's own
  // geometry forbids.
  const five: MenuItem[] = [
    { id: "overview", label: "Overview", onSelect: vi.fn() },
    { id: "archive", label: "Archive", onSelect: vi.fn() },
    { id: "rename", label: "Rename", onSelect: vi.fn() },
    { id: "delete", label: "Delete", onSelect: vi.fn() },
    { id: "pin", label: "Pin", onSelect: vi.fn() },
  ];
  render(<Menu trigger="Actions" items={five} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  // Focus stays on Overview, at 0..44. The reader scrolls down to 100, which
  // puts all of Overview above the scrollport.
  const first = screen.getByRole("menuitem", { name: "Overview" });
  expect(document.activeElement).toBe(first);
  const popup = screen.getByRole("menu");
  popup.scrollTop = 100;
  // A reader's scroll always emits the event, so the widget sees it.
  fireEvent.scroll(popup);
  expect(popup.scrollTop).toBe(100);

  // The activity count arrives and wraps the Overview label. Overview is 60px
  // now, so it spans -60..0 above the scrollport: still nothing visible.
  overviewHeight = 60;
  setWindowSize({ innerHeight: 801 });
  fireEvent(window, new Event("resize"));
  flush();

  // The reader stays where they were, reading the lower actions.
  expect(popup.scrollTop).toBe(100);
  expect(document.activeElement).toBe(first);
});

// --- iOS resizes only the VISUAL viewport ----------------------------------
// The mobile shell spends a visual-viewport shrink as `--keyboard-inset`
// padding, which slides the composer and this trigger down. No window
// `resize` fires for it, so a menu listening only on the window stayed at the
// coordinates it measured while the keyboard was still up.
test("the keyboard restoring the document's pan re-anchors the menu and a reader scroll still closes it", async () => {
  const user = userEvent.setup();
  const fakeViewport = stubVisualViewport({ width: 400, height: 484, offsetTop: 328 });
  vi.stubGlobal("scrollY", 328);
  const { flush } = captureFrames();
  let triggerTop = 398;
  stubWindowSize({ innerHeight: 812 });
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  render(<ComposerLikeSurface />);
  await user.click(screen.getByRole("textbox"));
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu").style.top).toBe("430px");

  // WebKit restores the pan it applied to reveal the active editor. It
  // delivers a document scroll between the visual viewport events.
  triggerTop = 726;
  fakeViewport.height = 812;
  fakeViewport.offsetTop = 0;
  vi.stubGlobal("scrollY", 0);
  fakeViewport.dispatchEvent(new Event("resize"));
  fireEvent.scroll(document);
  fakeViewport.dispatchEvent(new Event("scroll"));
  flush();

  expect(screen.getByRole("menu").style.top).toBe("602px");
  expect(screen.getAllByRole("menuitem")[0]).toBe(document.activeElement);
  triggerTop -= 20;
  vi.stubGlobal("scrollY", 20);
  fireEvent.scroll(document);
  expect(screen.queryByRole("menu")).toBeNull();
});

// A caller that changes the item set changes the popup's HEIGHT without
// touching the trigger. For an upward-opening popup the top is computed from
// that height, so a stale height leaves the popup overlapping its trigger.
// Observing the popup's own box is what catches it (Popup does the same for
// its asynchronously-sized panel).
test("a change to the popup's own height re-anchors an upward-opening menu", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 400 });
  let popupHeight = 120;
  stubMenuLayout({
    trigger: () => box(100, 300, 40, 28),
    popup: { rect: () => box(0, 0, 160, popupHeight) },
  });
  const observers = new Map<Element, () => void>();
  class RecordingResizeObserver {
    constructor(private readonly callback: () => void) {}
    observe(target: Element): void {
      observers.set(target, this.callback);
    }
    unobserve() {}
    disconnect() {}
  }
  vi.stubGlobal("ResizeObserver", RecordingResizeObserver);
  const { flush } = captureFrames();
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  expect(screen.getByRole("menu").style.top).toBe("176px"); // 300 - 4 - 120

  // The caller adds an entry: the popup grows to 200px. The trigger has not
  // moved and its box is unchanged, so ONLY the popup's own observation
  // fires. Firing the trigger's as well would re-measure anything, and the
  // test would pass with the popup unobserved.
  popupHeight = 200;
  const popupCallback = [...observers].find(([element]) => element.tagName === "UL")?.[1];
  act(() => {
    popupCallback?.();
  });
  flush();

  // 300 - 4 - 200: the grown popup now clears its trigger instead of
  // keeping the 176px top its old height had earned.
  expect(screen.getByRole("menu").style.top).toBe("96px");
});

// A zoom can leave the cap fractional - 180.25 for this visual viewport - while
// offsetWidth reports the rounded integer. Comparing them exactly would leave
// wrapping off in the one case that still needs it, so a popup within a pixel
// of its cap counts as capped.
test("a fractional width cap still wraps the labels it forces to the break", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerWidth: 800 });
  // 196.25 - 16 = 180.25: the cap, while the rounded measurement reports 180.
  stubVisualViewport({ width: 196.25, height: 800 });
  stubMenuLayout({
    trigger: () => box(20, 300, 40, 28),
    popup: {
      rect: () => box(0, 0, 400, 120),
      layout: { width: 180 },
    },
  });
  render(
    <Menu
      trigger="Actions"
      items={[{ id: "archive", label: "Archive all ten sessions in this workspace", onSelect: vi.fn() }]}
    />,
  );
  await user.click(screen.getByRole("button", { name: "Actions" }));

  const popup = screen.getByRole("menu");
  expect(popup.style.maxInlineSize).toBe("180.25px");
  expect(popup.className).toContain("popupNarrow");
});

// A list change can push a row that SURVIVED out of the scrollport: a turn
// starting adds Stop and Steer above the inspection group, and the popup's own
// box does not change at all (it is height-capped, so it stays capped at the
// same size). No placement pass sees it, because nothing about the menu's
// geometry moved - only what sits above the row holding focus.
// The mirror of the case above, and the one a hidden-pixel count gets wrong. The
// reader scrolled 50px past the first row, which is 44px tall: all of it is
// hidden. The popup then narrows and that row's label wraps to 60px, so the
// same 50px offset leaves the row's LAST 10px showing. It went from entirely
// out of sight to partly in sight without the reader touching the scroll - and
// a count of hidden pixels calls 50 worse than 44 and yanks them back to the
// top, out of the actions they were reading.
test("a wrap that brings part of a hidden row into view leaves the reader's scroll alone", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  const PORT = 120;
  // Four rows; the first is 44px, or 60px once its label wraps.
  let firstHeight = 44;
  stubMenuLayout({
    trigger: () => box(100, 300, 40, 28),
    popup: {
      rect: () => box(0, 0, 160, PORT),
      rows: {
        height: (index) => (index === 0 ? firstHeight : 44),
        top: (index) => (index === 0 ? 0 : firstHeight + (index - 1) * 44),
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
  const first = screen.getByRole("menuitem", { name: "Overview" });
  // Focus stays on Overview, and the reader scrolls to 50: the row spans
  // 0..44, so all 44 of its pixels are above a scrollport starting at 50.
  expect(document.activeElement).toBe(first);
  const popup = screen.getByRole("menu");
  popup.scrollTop = 50;
  // A reader's scroll always emits the event, so the widget sees it.
  fireEvent.scroll(popup);
  expect(popup.scrollTop).toBe(50);

  // The popup narrows and Overview's label wraps. The row is 60px now, so it
  // spans 0..60 and the scrollport at 50 shows its last 10px. Nothing the
  // reader did moved; layout brought part of the row INTO view.
  firstHeight = 60;
  stubWindowSize({ innerWidth: 600 });
  fireEvent(window, new Event("resize"));
  flush();

  // They stay where they were, reading the lower actions.
  expect(popup.scrollTop).toBe(50);
  expect(document.activeElement).toBe(first);
});

// A row that grows downward does not take anything away from the reader. They
// scrolled down to the turn controls with Overview still holding focus, and the
// scrollport shows exactly its FIRST 20px at the bottom edge. An activity count
// arrives, the label wraps, and Overview is 60px: the same first 20px are on
// screen, and 40 more sit below the fold where nothing was visible before.
// Counting hidden pixels calls that 60 against 20 and scrolls the reader away
// from Stop and Steer.
//
// Overview sits AFTER the turn controls and is clipped at its BOTTOM, which is
// what makes the reading discriminate. First in the list it would be clipped at
// its top, and the wrap would increase the visible portion from 20px to 36px -
// a regression that reveals a row merely for gaining hidden content below the
// scrollport would pass a fixture built that way.
test("a partly visible focused row that grows does not pull the reader away", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  const PORT = 120;
  // Three turn rows above Overview, which starts at 132.
  const CONTROLS = 132;
  let overviewHeight = 44;
  stubMenuLayout({
    trigger: () => box(100, 300, 40, 28),
    popup: {
      rect: () => box(0, 0, 160, PORT),
      rows: {
        height: (index) => (index === 3 ? overviewHeight : 44),
        top: (index) => (index === 3 ? CONTROLS : index * 44),
      },
    },
  });
  const { flush } = captureFrames();
  const four: MenuItem[] = [
    { id: "stop", label: "Stop", onSelect: vi.fn() },
    { id: "steer", label: "Steer", onSelect: vi.fn() },
    { id: "delete", label: "Delete", onSelect: vi.fn() },
    { id: "overview", label: "Overview", onSelect: vi.fn() },
    { id: "archive", label: "Archive", onSelect: vi.fn() },
  ];
  render(<Menu trigger="Actions" items={four} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  const focused = screen.getByRole("menuitem", { name: "Overview" });
  focused.focus();
  const popup = screen.getByRole("menu");
  expect(document.activeElement).toBe(focused);
  // 132 + 44 + 120 = 296 of content in a 120px scrollport, so the reader can
  // reach 176. At 32 the scrollport runs 32..152 and Overview - 132..176 -
  // shows its first 20px at the bottom edge.
  Object.defineProperty(popup, "scrollHeight", { configurable: true, value: 296 });
  popup.scrollTop = 32;
  fireEvent.scroll(popup);
  expect(popup.scrollTop).toBe(32);

  // The activity count arrives and Overview is 60px: 132..192, still the same
  // first 20px on screen, with the new line below the fold.
  overviewHeight = 60;
  setWindowSize({ innerHeight: 801 });
  fireEvent(window, new Event("resize"));
  flush();

  // Stop and Steer are where the reader left them.
  expect(popup.scrollTop).toBe(32);
  expect(document.activeElement).toBe(focused);
});

// A shrinking list does not move a reader. A local session stops: Stop and
// Steer leave from ABOVE the reader, Delete arrives BELOW them, and the popup's
// content shrinks by less than the rows above it took with them. The maximum
// offset falls, so the browser pulls the offset back - but by LESS than the
// focused row moved up. Unequal deltas are exactly what a reader's own swipe
// looks like too, so a comparison that treats "the two did not move together"
// as "the reader scrolled" judges the row against a view nobody chose and
// scrolls back to it, taking the lower actions away.
test("a list that shrinks under the offset does not pull the reader back to its row", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  const PORT = 120;
  const ROW = 44;
  // Every number below comes from these two, so the fixture cannot describe a
  // scroll position the geometry forbids. While the turn runs the menu holds
  // seven rows - Stop, Steer, Rename, Duplicate, Delete, Archive, Pin - and
  // that is 308 of content in a 120px port, so the reader can reach 188.
  const MAX_BEFORE = 7 * ROW - PORT; // 188
  // A turn's end takes Stop and Steer away from above the reader and Delete
  // with them - it is the turn's own action - leaving four rows of 44. The
  // content is 176, so the maximum offset falls to 56, and the browser pulls
  // the offset back by 132.
  const MAX_AFTER = 4 * ROW - PORT; // 56
  stubMenuLayout({
    trigger: () => box(100, 300, 40, 28),
    popup: {
      rect: () => box(0, 0, 160, PORT),
      rows: { height: ROW, top: (index) => index * ROW },
    },
  });
  const { flush } = captureFrames();
  const rename: MenuItem = { id: "rename", label: "Rename", onSelect: vi.fn() };
  const duplicate: MenuItem = { id: "duplicate", label: "Duplicate", onSelect: vi.fn() };
  const remove: MenuItem = { id: "delete", label: "Delete", onSelect: vi.fn() };
  const archive: MenuItem = { id: "archive", label: "Archive", onSelect: vi.fn() };
  const pin: MenuItem = { id: "pin", label: "Pin", onSelect: vi.fn() };
  const turn: MenuItem[] = [
    { id: "turn-stop", label: "Stop", onSelect: vi.fn() },
    { id: "turn-steer", label: "Steer", onSelect: vi.fn() },
  ];
  // While the turn runs: the turn controls, Rename, and the actions under it.
  // When it ends the controls and Delete both leave, so the content loses more
  // than the leading block - and the clamp gives back more than the row moved.
  function SessionMenu({ ended }: { ended: boolean }) {
    const entries: MenuItem[] = ended
      ? [rename, duplicate, archive, pin]
      : [...turn, rename, duplicate, remove, archive, pin];
    return <Menu trigger="Actions" items={entries} />;
  }
  const view = render(<SessionMenu ended={false} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  const row = screen.getByRole("menuitem", { name: "Rename" });
  row.focus();
  const popup = screen.getByRole("menu");
  expect(document.activeElement).toBe(row);
  // Seven rows of 44 = 308 in a 120px port, so 188 is the furthest the offset
  // can go and the reader is there. Rename spans 88..132, entirely ABOVE that
  // view at 188..308 - they are looking at the actions below it.
  Object.defineProperty(popup, "scrollHeight", { configurable: true, value: 7 * ROW });
  popup.scrollTop = MAX_BEFORE;
  fireEvent.scroll(popup);
  expect(popup.scrollTop).toBe(MAX_BEFORE);

  // The turn ends: Stop, Steer and Delete all leave, so the content is 176
  // and the maximum falls from 188 to 56. The browser pulls the offset back
  // the whole 132 while Rename moved up only 88, to 0 - the two did NOT
  // travel together, which is also what a swipe looks like. Read at the
  // offsets each look was actually taken at, the row was off the top of the
  // view both times: 88..132 above 188..308, and 0..44 above 56..176. So
  // nothing was lost and the reader keeps the place they were reading.
  // Reading the earlier look at the later offset instead would call the row
  // fully visible before and clipped after, and scroll back to it.
  Object.defineProperty(popup, "scrollHeight", { configurable: true, value: 4 * ROW });
  popup.scrollTop = MAX_AFTER;
  view.rerender(<SessionMenu ended />);
  flush();

  // The reader keeps the place they were reading.
  expect(popup.scrollTop).toBe(MAX_AFTER);
  expect(document.activeElement).toBe(row);
});

// A row that loses height is not a row that got hidden. The reader focused
// Overview and scrolled 35px past its top, leaving 25 of its 60px showing. The
// window widens, the label unwraps back to 44px at the same offset, and the
// same 35px now leaves 9 pixels on screen - fewer, although the row is 16px
// shorter rather than 16px more hidden. Counting visible pixels calls that a
// loss and scrolls back to Overview; the reader's offset is theirs, and the
// scrollport clips no more of the row than it did before.
test("a focused row that unwraps above the scrollport keeps the reader's offset", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  const PORT = 120;
  let overviewHeight = 60;
  stubMenuLayout({
    trigger: () => box(100, 300, 40, 28),
    popup: {
      rect: () => box(0, 0, 160, PORT),
      rows: {
        height: (index) => (index === 0 ? overviewHeight : 44),
        top: (index) => (index === 0 ? 0 : overviewHeight + (index - 1) * 44),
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
  // Overview is 0..60 and the reader scrolls to 35, so 25 of its pixels show.
  popup.scrollTop = 35;
  // A reader's scroll always emits the event, so the widget sees it.
  fireEvent.scroll(popup);

  // The window widens and the label unwraps: Overview is 0..44, and the same
  // 35px offset leaves 9 pixels of it on screen.
  overviewHeight = 44;
  stubWindowSize({ innerWidth: 900 });
  fireEvent(window, new Event("resize"));
  flush();

  // Nothing was hidden that was not already: the reader keeps their offset.
  expect(popup.scrollTop).toBe(35);
  expect(document.activeElement).toBe(focused);
});

// A popup that loses rows loses scroll range with them, and the browser pulls
// an offset that no longer fits back to the new maximum. The focused row,
// Rename, was already above the scrollport when the reader scrolled to the
// bottom to reach the lower actions; the clamp moves the WHOLE list down, so
// Rename is still entirely hidden. Judged at the clamped offset against the
// frame recorded before it, the row looks as though it had been in sight - and
// the reveal scrolls back to it, taking the actions the reader reached for.
test("a clamp leaves an already hidden focused row hidden", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  const PORT = 120;
  const rowHeight = 44;
  // A leading group sits above Rename - the Stop/Steer block a turn's end takes
  // away - and it is 100px of it that disappears.
  let leadingRows = 0;
  stubMenuLayout({
    trigger: () => box(100, 300, 40, 28),
    popup: {
      rect: () => box(0, 0, 160, PORT),
      rows: { height: rowHeight, top: (index) => leadingRows + index * rowHeight },
    },
  });
  // Every row sits below the leading group, whose disappearance is what shrinks
  // the content and clamps the offset.
  const { flush } = captureFrames();
  const four: MenuItem[] = [
    { id: "rename", label: "Rename", onSelect: vi.fn() },
    { id: "duplicate", label: "Duplicate", onSelect: vi.fn() },
    { id: "archive", label: "Archive", onSelect: vi.fn() },
    { id: "delete", label: "Delete", onSelect: vi.fn() },
  ];
  render(<Menu trigger="Actions" items={four} />);
  // Four 44px rows under a 300px leading group: 476 of content in a 120px
  // scrollport, so the reader can be at 356 and that is the end of the range.
  // Rename spans 300..344 there, entirely above the scrollport.
  leadingRows = 300;
  await user.click(screen.getByRole("button", { name: "Actions" }));
  const focused = screen.getByRole("menuitem", { name: "Rename" });
  const popup = screen.getByRole("menu");
  Object.defineProperty(popup, "scrollHeight", { configurable: true, value: 476 });
  focused.focus();
  expect(document.activeElement).toBe(focused);
  popup.scrollTop = 356;
  fireEvent.scroll(popup);
  expect(popup.scrollTop).toBe(356);

  // The turn ends, the Stop group above leaves, and the content shrinks by
  // 100. Rename moves up with it to 200..244, the range ends at 256, and the
  // browser clamps the offset to that - so the row is still entirely hidden.
  leadingRows = 200;
  Object.defineProperty(popup, "scrollHeight", { configurable: true, value: 376 });
  popup.scrollTop = 256;
  fireEvent(window, new Event("resize"));
  flush();

  // Still at the clamp, not scrolled back: no pixel of Rename came into view
  // that the reader had not already scrolled past.
  expect(popup.scrollTop).toBe(256);
  expect(document.activeElement).toBe(focused);
});

// The popup's own scroll event is the only thing that tells the reveal where
// the reader is. It arrives a task later than the swipe that caused it, so a
// turn adding rows in that same window is judged against the PRE-swipe look -
// and a row the reader had already scrolled past reads as a row that layout
// just clipped. Comparing the earlier look at the offset the reader is at now
// takes their own scroll back out of the comparison, which is what keeps the
// reveal answering "did LAYOUT hide this row" rather than "is this row on
// screen".
// The reader's swipe and a reflow can land in the same undelivered window, and
// the two leave different traces. A swipe moves the offset; a reflow moves the
// row's BOX. A guard that asks only "did the top move" returns whenever the two
// coincide - and, worse, saves that frame as the baseline, so no later pass has
// an intact frame to compare against and the row stays clipped while Enter
// still invokes it.
test("a scrollport that shrinks while the reader swipes is still judged", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 400 });
  // The popup's own height: a capped SessionMenu whose cap tightens as the
  // keyboard inset grows. Its rows are untouched.
  let portHeight = 200;
  stubMenuLayout({
    trigger: () => box(100, 100, 40, 28),
    popup: {
      rect: () => box(0, 0, 160, 120),
      layout: { height: () => portHeight },
      rows: { height: 44, top: (index) => index * 44 },
    },
  });
  const { flush } = captureFrames();
  const five: MenuItem[] = [
    { id: "overview", label: "Overview", onSelect: vi.fn() },
    { id: "archive", label: "Archive", onSelect: vi.fn() },
    { id: "rename", label: "Rename", onSelect: vi.fn() },
    { id: "delete", label: "Delete", onSelect: vi.fn() },
    { id: "pin", label: "Pin", onSelect: vi.fn() },
  ];
  render(<Menu trigger="Actions" items={five} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  const overview = screen.getByRole("menuitem", { name: "Overview" });
  overview.focus();
  const popup = screen.getByRole("menu");
  expect(document.activeElement).toBe(overview);

  // Overview spans 0..44 of the content and the popup shows 200 of it, so all
  // 44 pixels of the row are on screen at offset 0.
  expect(popup.scrollTop).toBe(0);
  // In one undelivered frame the reader swipes 5px down AND the cap tightens
  // from 200 to 30. The row's top is exactly where it was - content position
  // 0, the reader's swipe moved the offset under it - so a guard that watches
  // only the top treats this as a purely reader's scroll. Judged at the
  // reader's own new offset it is not: the row ends at 44 and the scrollport
  // now stops at 35, so 9px of the label - the bottom of the action Enter
  // invokes - went out of sight when the cap tightened.
  popup.scrollTop = 5;
  portHeight = 30;
  flush();
  fireEvent(window, new Event("resize"));
  flush();

  // Revealed to the row's own top, because 44px of row cannot fit in a 30px
  // scrollport and the beginning is what the reader reads first. A guard that
  // returned on the unchanged top also saved this clipped frame as the
  // baseline, so no later pass could have recovered it.
  expect(popup.scrollTop).toBe(0);
  expect(document.activeElement).toBe(overview);
});

test("a swipe the popup has not reported yet is not undone by rows arriving above", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 400 });
  stubMenuLayout({
    trigger: () => box(100, 100, 40, 28),
    popup: {
      rect: () => box(0, 0, 160, 120),
      rows: { height: 44, top: (index) => index * 44 },
    },
  });
  const { flush } = captureFrames();
  const six: MenuItem[] = [
    { id: "overview", label: "Overview", onSelect: vi.fn() },
    { id: "rename", label: "Rename", onSelect: vi.fn() },
    { id: "duplicate", label: "Duplicate", onSelect: vi.fn() },
    { id: "pin", label: "Pin", onSelect: vi.fn() },
    { id: "archive", label: "Archive", onSelect: vi.fn() },
    { id: "delete", label: "Delete", onSelect: vi.fn() },
  ];
  function GrowingMenu({ turning }: { turning: boolean }) {
    const leading: MenuItem[] = turning
      ? [
          { id: "turn-stop", label: "Stop", onSelect: vi.fn() },
          { id: "turn-steer", label: "Steer", onSelect: vi.fn() },
        ]
      : [];
    return <Menu trigger="Actions" items={[...leading, ...six]} />;
  }
  const view = render(<GrowingMenu turning={false} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  const overview = screen.getByRole("menuitem", { name: "Overview" });
  overview.focus();
  expect(document.activeElement).toBe(overview);
  const popup = screen.getByRole("menu");
  // Six 44px rows in a 120px scrollport: the reader can reach 144, and does -
  // to the lower actions, away from Overview. The popup's `scroll` event is
  // deliberately NOT fired: this is the window before a scroll is reported,
  // where the widget's recorded look is still the pre-swipe one.
  popup.scrollTop = 144;

  // A turn starts. Stop and Steer arrive ABOVE Overview, which moves to
  // 88..132 with the popup's port unchanged. At 144 the reader cannot see it,
  // and they could not see it at 144 before the insertion either - it was at
  // 0..44 - so layout hid nothing they had.
  view.rerender(<GrowingMenu turning />);
  flush();

  expect(screen.getByRole("menuitem", { name: "Stop" })).toBeTruthy();
  expect(document.activeElement).toBe(overview);
  // The reader's place, not the row's: revealing Overview here would scroll
  // back to 88 and take the lower actions away from them.
  expect(popup.scrollTop).toBe(144);
});

// Revealing the focused row is only ever an answer to a scrollport that got
// SHORTER. A reader who scrolls down to the lower actions has deliberately
// moved away from the row that still holds focus, and every other placement
// pass - a pan, a row inserted above, a trigger moving - must leave that scroll
// alone, or the actions they just reached jump back out of reach.
// The same rule holds for the list-change effect: a row arriving BELOW the
// focused row moves nothing the reader can see, so it must not scroll the
// popup back toward the row that still holds focus.
test("a row inserted below the focused row leaves the reader's scroll where they put it", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 400 });
  stubMenuLayout({
    trigger: () => box(100, 100, 40, 28),
    popup: {
      rect: () => box(0, 0, 160, 120),
      rows: { height: 44, top: (index) => index * 44 },
    },
  });
  const { flush } = captureFrames();
  // Five 44px rows in a 120px scrollport give 100px of scroll range, so the
  // 40px offset below is one a browser can actually reach. Three rows would
  // allow only 12px and the test would assert a position its own fixture
  // forbids.
  const five: MenuItem[] = [
    ...items(),
    { id: "archive", label: "Archive", onSelect: vi.fn() },
    { id: "pin", label: "Pin", onSelect: vi.fn() },
  ];
  function GrowingBelow({ trailing }: { trailing: boolean }) {
    const extra: MenuItem[] = trailing ? [{ id: "turn-stop", label: "Stop", onSelect: vi.fn() }] : [];
    return <Menu trigger="Actions" items={[...five, ...extra]} />;
  }
  const view = render(<GrowingBelow trailing={false} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  // Focus stays on the first row, and the reader scrolls down to the last.
  const first = screen.getByRole("menuitem", { name: "Rename" });
  expect(document.activeElement).toBe(first);
  const popup = screen.getByRole("menu");
  popup.scrollTop = 40;
  fireEvent.scroll(popup);
  expect(popup.scrollTop).toBe(40);

  // A turn starts under the menu: Stop arrives BELOW Delete, so the row
  // holding focus does not move at all.
  view.rerender(<GrowingBelow trailing />);
  flush();

  expect(screen.getByRole("menuitem", { name: "Stop" })).toBeTruthy();
  expect(document.activeElement).toBe(first);
  // Still where the reader put it: nothing above their row moved.
  expect(popup.scrollTop).toBe(40);
});

test("a position-only placement leaves the reader's scroll where they put it", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 400 });
  let triggerTop = 300;
  stubMenuLayout({
    trigger: () => box(100, triggerTop, 40, 28),
    popup: { rect: () => box(0, 0, 160, 120) },
  });
  const reveal = vi.spyOn(Element.prototype, "scrollIntoView").mockImplementation(() => {});
  const { flush } = captureFrames();
  // Five 44px rows in a 120px scrollport, so the 40px offset the reader takes
  // below is inside the 100px the fixture actually allows.
  const rows: MenuItem[] = [
    ...items(),
    { id: "archive", label: "Archive", onSelect: vi.fn() },
    { id: "pin", label: "Pin", onSelect: vi.fn() },
  ];
  render(<Menu trigger="Actions" items={rows} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  // Focus stays on the first row; the reader scrolls down to the last one.
  expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Rename" }));
  const popup = screen.getByRole("menu");
  popup.scrollTop = 40;
  fireEvent.scroll(popup);
  reveal.mockClear();

  // The trigger moves and the popup follows - the popup's own height does
  // not change, so nothing has been hidden.
  triggerTop = 200;
  fireEvent(window, new Event("resize"));
  flush();

  expect(screen.getByRole("menu").style.top).toBe("232px"); // followed
  expect(popup.scrollTop).toBe(40); // still where the reader put it
  expect(reveal).not.toHaveBeenCalled();
});

// A wider popup is not a moved row. An activity count on a label BELOW the
// focused one can widen the popup without wrapping anything: the row holding
// focus keeps its own top and height, and the scrollport is as tall as it was.
// A guard that treats any changed box as movement then scrolls back up to the
// focused row and takes the reader's own place in the list away from them.
test("a width-only change leaves the reader's scroll where they put it", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerWidth: 800, innerHeight: 800 });
  let popupWidth = 160;
  stubMenuLayout({
    trigger: () => box(20, 100, 40, 28),
    popup: {
      rect: () => box(0, 0, popupWidth, 120),
      rows: { height: 44, top: (index) => index * 44 },
    },
  });
  const { flush } = captureFrames();
  // Five 44px rows in a 120px scrollport give 100px of scroll range, so the
  // reader's 40px offset below is one the fixture can actually hold. Three
  // rows would allow only 12px, a position a browser would clamp away.
  const rows: MenuItem[] = [
    ...items(),
    { id: "archive", label: "Archive", onSelect: vi.fn() },
    { id: "pin", label: "Pin", onSelect: vi.fn() },
  ];
  render(<Menu trigger="Actions" items={rows} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  // Focus stays on the first row, and the reader scrolls down to the last.
  const first = screen.getByRole("menuitem", { name: "Rename" });
  expect(document.activeElement).toBe(first);
  const popup = screen.getByRole("menu");
  popup.scrollTop = 40;
  fireEvent.scroll(popup);
  expect(popup.scrollTop).toBe(40);

  // A label further down the list widens the popup. No row's top or height
  // changes, and the scrollport is exactly as tall as it was.
  popupWidth = 200;
  fireEvent(window, new Event("resize"));
  flush();

  // Still where the reader put it: nothing they can see moved.
  expect(popup.scrollTop).toBe(40);
  expect(document.activeElement).toBe(first);
});

function ReturningFindMenu({ onFind, onOverview }: { onFind: () => void; onOverview: () => void }) {
  const [showFind, setShowFind] = useState(() => window.innerHeight >= 480);
  useEffect(() => {
    const onResize = () => setShowFind(window.innerHeight >= 480);
    window.addEventListener("resize", onResize);
    return () => window.removeEventListener("resize", onResize);
  }, []);
  const list: MenuItem[] = sessionActionsItems(showFind).map((entry) =>
    entry.id === "find"
      ? { ...entry, onSelect: onFind }
      : entry.id === "overview"
        ? { ...entry, onSelect: onOverview }
        : entry,
  );
  return <Menu trigger="Actions" items={list} />;
}

test("an entry that leaves and comes back cannot retarget Enter away from the row the reader then chose", async () => {
  const user = userEvent.setup();
  const onFind = vi.fn();
  const onOverview = vi.fn();
  const originalInnerHeight = Object.getOwnPropertyDescriptor(window, "innerHeight");
  try {
    render(<ReturningFindMenu onFind={onFind} onOverview={onOverview} />);
    await user.click(screen.getByRole("button", { name: "Actions" }));
    // Focus Find itself - the entry that is about to leave.
    await user.keyboard("{ArrowDown}");
    expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Find in session…" }));

    Object.defineProperty(window, "innerHeight", { configurable: true, value: 400 });
    fireEvent(window, new Event("resize"));
    expect(screen.queryByRole("menuitem", { name: "Find in session…" })).toBeNull();
    // Focus stayed inside the menu but on no ROW: choosing a replacement on the
    // reader's behalf is what could land it on Stop during a live turn.
    expect(document.activeElement).toBe(screen.getByRole("menu"));

    // The reader makes an explicit choice. That is what arms a row, and the
    // roving step starts from the list rather than from the removed entry.
    await user.keyboard("{ArrowDown}");
    expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Overview" }));

    // Find comes back. Focus is still on Overview, so Enter must activate
    // Overview - not the entry the id still named while focus moved.
    Object.defineProperty(window, "innerHeight", { configurable: true, value: 800 });
    fireEvent(window, new Event("resize"));
    expect(screen.getByRole("menuitem", { name: "Find in session…" })).toBeTruthy();
    expect(document.activeElement).toBe(screen.getByRole("menuitem", { name: "Overview" }));

    await user.keyboard("{Enter}");
  } finally {
    if (originalInnerHeight) Object.defineProperty(window, "innerHeight", originalInnerHeight);
  }

  expect(onOverview).toHaveBeenCalledOnce();
  expect(onFind).not.toHaveBeenCalled();
});

// The other direction, and the reason the reveal reads the POPUP's overflow
// instead of comparing the row's width with the popup's: a row the reader can
// already read from its start is left alone. The popup's content still runs
// past it, and a reveal that hunted the far end would take the reader's own
// horizontal scroll away every time a label grew.
test("a row readable from its start keeps the reader's own horizontal scroll", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  const PORT_WIDTH = 36;
  stubMenuLayout({
    trigger: () => box(100, 300, 30, 28),
    popup: {
      rect: () => box(0, 300, PORT_WIDTH, 120),
      rows: { height: 44, top: 0, width: 30, left: 10 },
    },
    scrollWidth: 96,
    clientWidth: () => PORT_WIDTH,
  });
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  // The row starts 10 in from the content's start with 26 to spare, so its
  // opening words are on screen and the popup's scroll stays where the
  // reader had it.
  expect(screen.getByRole("menu").scrollLeft).toBe(0);
});

// The reader's own horizontal drag, on the axis the reveal also uses. A capped
// popup leaves a glyph wider than its scrollport, and the only way to read the
// rest of it is to drag the popup sideways. The popup's own scroll event runs
// the reveal, and a vertically whole row takes the inline branch - which would
// pull the offset straight back to the row's start and make the far end of the
// glyph unreachable, one notch per drag.
test("a reader's own horizontal drag survives the popup's scroll event", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  const PORT_WIDTH = 36;
  stubMenuLayout({
    trigger: () => box(100, 300, 30, 28),
    popup: {
      rect: () => box(0, 300, PORT_WIDTH, 120),
      rows: { height: 44, top: 0, width: 30, left: 10 },
    },
    scrollWidth: 96,
    clientWidth: () => PORT_WIDTH,
  });
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  const popup = screen.getByRole("menu");
  // The reader drags to the far end - 60 - and the browser reports it. The
  // row is vertically whole and its own box never changed, so nothing but
  // the reader moved: the offset is theirs to keep.
  popup.scrollLeft = 60;
  fireEvent.scroll(popup);
  expect(popup.scrollLeft).toBe(60);
});

// A drag is followed by passes that change nothing. The reader drags a capped
// popup to the far end of an overflowing label, and then the visual viewport
// pans - which re-places the popup with its own geometry untouched. Comparing
// the offset against the previous look sees two equal numbers on that pass, so
// an offset-equality guard reads "nothing moved" and the reveal pulls the
// reader back to the row's start, one pan at a time. The question is not
// whether the offset changed since the last look: it is whether the start was
// ALREADY out of view when that look was taken.
test("a placement pass after the reader's drag does not pull them back", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  const PORT_WIDTH = 36;
  const fakeViewport = stubVisualViewport({ width: 400, height: 800 });
  stubMenuLayout({
    trigger: () => box(100, 300, 30, 28),
    popup: {
      rect: () => box(0, 300, PORT_WIDTH, 120),
      rows: { height: 44, top: 0, width: 30, left: 10 },
    },
    scrollWidth: 96,
    clientWidth: () => PORT_WIDTH,
  });
  const { flush } = captureFrames();
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  const popup = screen.getByRole("menu");
  // The reader drags to the far end and the browser reports it.
  popup.scrollLeft = 60;
  fireEvent.scroll(popup);
  expect(popup.scrollLeft).toBe(60);
  // The visual viewport pans. The popup's own geometry is unchanged and the
  // trigger is still where it was, so this pass has nothing to repair.
  fakeViewport.offsetTop = 40;
  act(() => {
    fakeViewport.dispatchEvent(new Event("scroll"));
  });
  flush();
  expect(screen.getByRole("menu").scrollLeft).toBe(60);
});

// A classic vertical scrollbar is part of the popup's OUTER width and none of
// its client width. Recording the outer one makes a popup whose content runs
// between the two report its overflow as smaller than it is: a reader who
// dragged past the start of an overflowing label is then judged to still have
// that start on screen, and the next position-only pass - a visual-viewport pan
// leaves the geometry alone - scrolls them back to it. The width the reveal
// reads is the one the reader can see, which is the client width.
test("a scrollbar's width does not make a reader's drag look like a reveal", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  // 96 of content in a 60-wide popup of which 36 is client width: 24 of that
  // outer width is the scrollbar. The focused row starts at 70, so at the
  // reader's offset of 20 the start is out of view at 36 of visible width and
  // only looks present at 60.
  const SCROLLBAR_WIDTH = 24;
  const POPUP_OUTER_WIDTH = 60;
  const PORT_WIDTH = POPUP_OUTER_WIDTH - SCROLLBAR_WIDTH;
  const ROW_START = 70;
  const fakeViewport = stubVisualViewport({ width: 400, height: 800 });
  stubMenuLayout({
    trigger: () => box(100, 300, 30, 28),
    popup: {
      rect: () => box(0, 300, PORT_WIDTH, 120),
      layout: { width: () => POPUP_OUTER_WIDTH },
      rows: { height: 44, width: ROW_START, left: ROW_START },
    },
    scrollWidth: 96,
    clientWidth: () => PORT_WIDTH,
  });
  const { flush } = captureFrames();
  render(<Menu trigger="Actions" items={items()} />);
  await user.click(screen.getByRole("button", { name: "Actions" }));
  const popup = screen.getByRole("menu");
  // The reader drags sideways past the start of the label and the browser
  // reports it. Nothing about the geometry changed - they moved the view.
  popup.scrollLeft = 20;
  fireEvent.scroll(popup);
  expect(popup.scrollLeft).toBe(20);
  // The visual viewport pans, so the popup is placed again with its own
  // geometry untouched. The start was already out of the reader's view when
  // this pass began, so the reveal is not this pass's to make.
  fakeViewport.offsetTop = 40;
  act(() => {
    fakeViewport.dispatchEvent(new Event("scroll"));
  });
  flush();
  expect(screen.getByRole("menu").scrollLeft).toBe(20);
});

// The direction requirement must not swallow the case it was written for: a
// genuinely fractional correction moves the content the way the offset went,
// and it is still the browser holding the reader's view rather than the reader
// leaving. 36.5 of adjustment against a 36.5 move in the content.
test("a fractional correction that carries the content still keeps the menu open", async () => {
  const user = userEvent.setup();
  stubWindowSize({ innerHeight: 800 });
  const triggerTop = 300;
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
  // A live row arrives above the trigger and the browser gives back exactly
  // what that row took. The trigger holds its place ON SCREEN - that is what
  // holding the view still means - so the offset and its content position
  // move by the same fractional amount, and the reading is a correction
  // rather than a swipe. `offsetTop` reports whole pixels, which is why this
  // needs a tolerance at all.
  scroller.scrollTop = 376.5;
  fireEvent.scroll(scroller);
  flush();
  expect(screen.getByRole("menu")).toBeTruthy();
});
