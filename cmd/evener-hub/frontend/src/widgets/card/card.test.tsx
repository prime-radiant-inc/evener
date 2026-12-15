import { fireEvent, render, screen } from "@testing-library/react";
import { expect, test, vi } from "vitest";
import { requireClass } from "../internal/requireClass";
import rawStyles from "./card.module.css";
import { Card, type CardProps } from "./index";

const styles = {
  card: requireClass(rawStyles.card, "card.module.css", "card"),
  outlined: requireClass(rawStyles.outlined, "card.module.css", "outlined"),
  attention: requireClass(rawStyles.attention, "card.module.css", "attention"),
  none: requireClass(rawStyles.none, "card.module.css", "none"),
};

test("renders its children", () => {
  render(
    <Card>
      <p>Hello</p>
    </Card>,
  );
  expect(screen.getByText("Hello")).toBeTruthy();
});

test("wraps children in a single container carrying the card class", () => {
  render(
    <Card>
      <span data-testid="child" />
    </Card>,
  );
  const child = screen.getByTestId("child");
  expect(child.parentElement?.classList.contains(styles.card)).toBe(true);
});

test("the flat card is the default: no outlined or attention surface", () => {
  render(<Card aria-label="plain">body</Card>);
  const card = screen.getByLabelText("plain");
  expect(card.classList.contains(styles.outlined)).toBe(false);
  expect(card.classList.contains(styles.attention)).toBe(false);
});

test('variant="outlined" draws the bordered surface', () => {
  render(
    <Card variant="outlined" aria-label="outlined">
      body
    </Card>,
  );
  expect(screen.getByLabelText("outlined").classList.contains(styles.outlined)).toBe(true);
});

test("padding defaults to the surface's own inset and adds no none class", () => {
  render(<Card aria-label="padded">body</Card>);
  expect(screen.getByLabelText("padded").classList.contains(styles.none)).toBe(false);
});

test('padding="none" zeroes the surface inset for a card whose own sections own their padding', () => {
  render(
    <Card variant="outlined" padding="none" aria-label="flush">
      body
    </Card>,
  );
  const card = screen.getByLabelText("flush");
  expect(card.classList.contains(styles.card)).toBe(true);
  expect(card.classList.contains(styles.outlined)).toBe(true);
  expect(card.classList.contains(styles.none)).toBe(true);
});

test('tone="attention" draws the "a human is needed" envelope in the attention hue', () => {
  render(
    <Card tone="attention" aria-label="needs you">
      body
    </Card>,
  );
  expect(screen.getByLabelText("needs you").classList.contains(styles.attention)).toBe(true);
});

test("native attributes reach the card's element, so a caller can make it a labelled group with its own keys", () => {
  const onKeyDown = vi.fn();
  render(
    <Card tone="attention" role="group" aria-label="Approval" data-batch="b1" tabIndex={-1} onKeyDown={onKeyDown}>
      <button type="button">Allow</button>
    </Card>,
  );
  const group = screen.getByRole("group", { name: "Approval" });
  expect(group.dataset.batch).toBe("b1");
  expect(group.tabIndex).toBe(-1);
  fireEvent.keyDown(screen.getByRole("button", { name: "Allow" }), { key: "Enter" });
  expect(onKeyDown).toHaveBeenCalledTimes(1);
});

test("a caller-supplied className arriving via untyped spread does not override the card's own classes", () => {
  const conflicting = { children: "x", className: "caller-injected", "aria-label": "spread" } as unknown as CardProps;
  render(<Card {...conflicting} />);
  const card = screen.getByLabelText("spread");
  expect(card.classList.contains(styles.card)).toBe(true);
  expect(card.className).not.toContain("caller-injected");
});
