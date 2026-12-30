import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, expect, test, vi } from "vitest";
import { Loader } from "./index";
import styles from "./loader.module.css";

afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

test("always renders a 9-cell pixel grid", () => {
  render(<Loader />);
  expect(screen.getAllByTestId("loader-cell")).toHaveLength(9);
});

test("the grid is decorative (hidden from assistive tech)", () => {
  render(<Loader />);
  expect(screen.getByTestId("loader-grid").getAttribute("aria-hidden")).toBe("true");
});

test("announces itself as loading by default, for assistive tech", () => {
  render(<Loader />);
  expect(screen.getByRole("status", { name: "Loading" })).toBeTruthy();
});

test("uses the label as its accessible name when given", () => {
  render(<Loader label="Starting agent" />);
  expect(screen.getByRole("status", { name: "Starting agent" })).toBeTruthy();
});

test("renders the label text visibly when given", () => {
  render(<Loader label="Starting agent" />);
  expect(screen.getByText("Starting agent")).toBeTruthy();
});

test("renders no label text when not given", () => {
  render(<Loader />);
  expect(screen.queryByTestId("loader-label")).toBeNull();
});

test("renders no elapsed readout when startedAt/now are not given", () => {
  render(<Loader />);
  expect(screen.queryByTestId("loader-elapsed")).toBeNull();
});

test("renders no elapsed readout when only one of startedAt/now is given", () => {
  render(<Loader startedAt={1_000} />);
  expect(screen.queryByTestId("loader-elapsed")).toBeNull();
  render(<Loader now={1_000} />);
  expect(screen.queryAllByTestId("loader-elapsed")).toHaveLength(0);
});

test("renders elapsed mm:ss when startedAt and now are both given", () => {
  render(<Loader startedAt={0} now={5_000} />);
  expect(screen.getByTestId("loader-elapsed").textContent).toBe("0:05");
});

test("elapsed rolls over into minutes past 60s", () => {
  render(<Loader startedAt={0} now={65_000} />);
  expect(screen.getByTestId("loader-elapsed").textContent).toBe("1:05");
});

test("elapsed seconds are zero-padded under 10", () => {
  render(<Loader startedAt={0} now={61_000} />);
  expect(screen.getByTestId("loader-elapsed").textContent).toBe("1:01");
});

test("elapsed clamps to 0:00 when now precedes startedAt (clock-skew guard)", () => {
  render(<Loader startedAt={5_000} now={0} />);
  expect(screen.getByTestId("loader-elapsed").textContent).toBe("0:00");
});

test("never re-renders on its own - no internal timers (now is fully prop-driven)", () => {
  vi.useFakeTimers();
  render(<Loader startedAt={0} now={5_000} />);
  const before = screen.getByTestId("loader-elapsed").textContent;
  vi.advanceTimersByTime(120_000); // 2 minutes of virtual time; nothing is scheduled
  const after = screen.getByTestId("loader-elapsed").textContent;
  expect(after).toEqual(before);
});

// Motion law (Direction, Global Constraints): idle animation is banned, and
// Cadence's honest-liveness stance means agent liveness is never faked with
// motion. Loader's grid animation is the one deliberate exception - reserved
// for genuinely indeterminate user-initiated waits - and even then it must
// stay opt-in behind prefers-reduced-motion: no-preference, never running
// --- rail mode: the transcript's icon-rail seating ---------------------------
// The content-free "Thinking…" row (ThinkBlock) seats the pulsing grid in the
// same rail column the live/settled rows seat their thought bubble glyph in. jsdom
// cannot measure the seat, so the geometry is pinned at the declaration
// level - the same source-reading technique as the motion test above.

test("rail sets the variant class on the row; the default loader does not", () => {
  const { unmount } = render(<Loader label="Thinking…" rail />);
  expect(screen.getByRole("status").className).toContain(styles.rail);
  unmount();
  render(<Loader label="Thinking…" />);
  expect(screen.getByRole("status").className).not.toContain(styles.rail);
});
