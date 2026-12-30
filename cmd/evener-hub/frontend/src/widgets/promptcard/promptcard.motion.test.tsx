import { act, render, screen } from "@testing-library/react";
import { afterAll, afterEach, beforeEach, expect, test, vi } from "vitest";
import { PromptCard } from "./index";

// These run the real animation library, whose writes land in later frames. The
// library keeps the requestAnimationFrame it finds when it loads, so the clock
// is in place before the imports, and only the tests move it. The heights are
// stubbed: jsdom has no layout.
vi.hoisted(() => vi.useFakeTimers({ toFake: ["requestAnimationFrame", "cancelAnimationFrame", "performance"] }));
afterAll(() => {
  vi.useRealTimers();
});

let naturalOffsetHeight: PropertyDescriptor | undefined;
beforeEach(() => {
  naturalOffsetHeight = Object.getOwnPropertyDescriptor(HTMLElement.prototype, "offsetHeight");
  Object.defineProperty(HTMLElement.prototype, "offsetHeight", {
    configurable: true,
    get(this: HTMLElement) {
      return Number.parseFloat(this.style.height) || (this.getAttribute("data-folded") === "true" ? 38 : 90);
    },
  });
});

afterEach(() => {
  if (naturalOffsetHeight) Object.defineProperty(HTMLElement.prototype, "offsetHeight", naturalOffsetHeight);
});

const card = () => screen.getByTestId("card");
const nextFrame = () =>
  act(async () => {
    vi.advanceTimersToNextFrame();
  });

function foldedCard(folded: boolean) {
  return <PromptCard data-testid="card" folded={folded} field={<span />} />;
}

async function foldPartly() {
  const view = render(foldedCard(false));
  view.rerender(foldedCard(true));
  for (let frame = 0; frame < 5; frame += 1) await nextFrame();
  const height = Number.parseFloat(card().style.height);
  expect(height).toBeGreaterThan(38);
  expect(height).toBeLessThan(90);
  return view;
}

test("a card that unfolds while it folds keeps no height of the fold", async () => {
  const { rerender } = await foldPartly();
  // Between two frames: an animation stopped later than its last frame
  // computes one more value.
  await act(async () => {
    vi.advanceTimersByTime(5);
  });
  rerender(foldedCard(false));
  // The library writes in the frame after the one that asked for it.
  for (let frame = 0; frame < 3; frame += 1) {
    expect(card().style.height).toBe("");
    await nextFrame();
  }
  expect(card().style.height).toBe("");
  expect(card().hasAttribute("data-animating")).toBe(false);
});

test("a card that has folded sizes itself again", async () => {
  await foldPartly();
  // Far more frames than the fold takes.
  for (let frame = 0; frame < 60; frame += 1) await nextFrame();
  expect(card().hasAttribute("data-animating")).toBe(false);
  expect(card().style.height).toBe("");
});
