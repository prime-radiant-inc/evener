import { fireEvent, render, screen } from "@testing-library/react";
import { ArrowDown, ArrowUp } from "lucide-react";
import { expect, test, vi } from "vitest";
import { accessibleName } from "../../../../accessibleNameTestUtils";
import { NewContentPill } from "./NewContentPill";

test("renders nothing when count is 0 and not needsYou", () => {
  render(<NewContentPill count={0} needsYou={false} onClick={() => {}} />);
  expect(screen.queryByTestId("new-content-pill")).toBeNull();
});

test("renders the plain jump-to-latest form when visible with count 0 - scrolled back, nothing new yet", () => {
  render(<NewContentPill visible count={0} needsYou={false} onClick={() => {}} />);
  const pill = screen.getByTestId("new-content-pill");
  expect(pill.getAttribute("data-kind")).toBe("latest");
  // No numeric badge in the plain form - there is nothing to count.
  expect(pill.textContent).not.toMatch(/\d/);
});

test("visible with count 0 and needsYou names the jump destination (an awaiting flip can land after the reader scrolled away)", () => {
  render(<NewContentPill visible count={0} needsYou={true} onClick={() => {}} />);
  const pill = screen.getByTestId("new-content-pill");
  expect(pill.getAttribute("data-kind")).toBe("needs-you");
});

test("visible still shows the count form once new items arrive", () => {
  render(<NewContentPill visible count={3} needsYou={false} onClick={() => {}} />);
  const pill = screen.getByTestId("new-content-pill");
  expect(pill.getAttribute("data-kind")).toBe("count");
  expect(pill.textContent).toContain("3");
});

test("renders nothing when count is 0 even if needsYou is (defensively) true", () => {
  render(<NewContentPill count={0} needsYou={true} onClick={() => {}} />);
  expect(screen.queryByTestId("new-content-pill")).toBeNull();
});

test("shows the plain count via Badge when not needsYou", () => {
  render(<NewContentPill count={5} needsYou={false} onClick={() => {}} />);
  const pill = screen.getByTestId("new-content-pill");
  expect(pill.getAttribute("data-kind")).toBe("count");
  expect(pill.textContent).toContain("5");
});

test("names the jump destination instead of the plain count when needsYou is true, without duplicating the session queue", () => {
  render(<NewContentPill count={5} needsYou={true} onClick={() => {}} />);
  const pill = screen.getByTestId("new-content-pill");
  expect(pill.getAttribute("data-kind")).toBe("needs-you");
  expect(accessibleName(pill)).toBe("Jump to latest");
  expect(pill.textContent).toBe("");
  expect(pill.textContent).not.toContain("5");
});

test('is a real, keyboard-focusable <button type="button">, not a clickable span', () => {
  render(<NewContentPill count={3} needsYou={false} onClick={() => {}} />);
  const pill = screen.getByTestId("new-content-pill");
  expect(pill.tagName).toBe("BUTTON");
  expect(pill.getAttribute("type")).toBe("button");
});

test("clicking calls onClick", () => {
  const onClick = vi.fn();
  render(<NewContentPill count={3} needsYou={false} onClick={onClick} />);

  fireEvent.click(screen.getByTestId("new-content-pill"));

  expect(onClick).toHaveBeenCalledTimes(1);
});

test("caps a very large count via Badge's own 99+ display, without the pill inventing its own cap", () => {
  render(<NewContentPill count={500} needsYou={false} onClick={() => {}} />);
  expect(screen.getByTestId("new-content-pill").textContent).toContain("99+");
});

test("renders the pill when count is 0 but error is true - an itemless failed turn is itself the news", () => {
  render(<NewContentPill count={0} needsYou={false} error={true} onClick={() => {}} />);
  const pill = screen.getByTestId("new-content-pill");
  expect(pill.getAttribute("data-kind")).toBe("failed-turn");
});

test("shows the danger variant when error is true", () => {
  render(<NewContentPill count={5} needsYou={false} error={true} onClick={() => {}} />);
  const pill = screen.getByTestId("new-content-pill");
  expect(pill.getAttribute("data-kind")).toBe("failed-turn");
});

test("error outranks needsYou when both are true, per the pinned precedence contract", () => {
  render(<NewContentPill count={5} needsYou={true} error={true} onClick={() => {}} />);
  const pill = screen.getByTestId("new-content-pill");
  expect(pill.getAttribute("data-kind")).toBe("failed-turn");
});

test("the error variant does not show a numeric count - matches the legacy pill's bare 'error' label, no digit", () => {
  render(<NewContentPill count={5} needsYou={false} error={true} onClick={() => {}} />);
  expect(screen.getByTestId("new-content-pill").textContent).not.toContain("5");
});

test("the error variant never renders a literal ✕ character", () => {
  render(<NewContentPill count={5} needsYou={false} error={true} onClick={() => {}} />);
  expect(screen.getByTestId("new-content-pill").textContent).not.toContain("✕");
});

// data-kind is invisible to a screen reader: the pill's accessible name is what
// tells a failed turn from a needs-you flip from a plain jump to latest.
test("each pill form announces a distinct, non-empty name", () => {
  const forms = [
    { needsYou: false, error: true },
    { needsYou: true, error: false },
    { needsYou: false, error: false },
  ];
  const names = forms.map((form) => {
    const { unmount } = render(<NewContentPill visible count={0} {...form} onClick={() => {}} />);
    const name = accessibleName(screen.getByRole("button")).trim();
    unmount();
    return name;
  });
  for (const name of names) expect(name).not.toBe("");
  expect(new Set(names).size).toBe(names.length);
});

test("error defaults to false - existing count/needsYou-only callers are unaffected", () => {
  render(<NewContentPill count={5} needsYou={true} onClick={() => {}} />);
  const pill = screen.getByTestId("new-content-pill");
  expect(pill.getAttribute("data-kind")).toBe("needs-you");
});

test.each(["down", "up"] as const)("keeps the %s arrow when a count arrives", (direction) => {
  const Arrow = direction === "up" ? ArrowUp : ArrowDown;
  const { container, unmount } = render(<Arrow />);
  const expected = container.querySelector("path")?.getAttribute("d");
  unmount();
  const props = { visible: true, needsYou: false, pillArrowDirection: direction, onClick: vi.fn() };
  const { rerender } = render(<NewContentPill {...props} count={0} />);
  const button = screen.getByRole("button", { name: "Jump to latest message" });
  expect(button.querySelector("path")?.getAttribute("d")).toBe(expected);
  rerender(<NewContentPill {...props} count={5} />);
  expect(screen.getByRole("button", { name: "Jump to latest, 5 new items" })).toBe(button);
  expect(button.querySelector("path")?.getAttribute("d")).toBe(expected);
});

test.each(["question", "approval"] as const)(
  "names the pending %s without repeating the queue label",
  (destination) => {
    render(<NewContentPill visible count={0} needsYou destination={destination} onClick={() => {}} />);
    expect(screen.getByRole("button", { name: `Jump to ${destination}` })).toBeTruthy();
  },
);
