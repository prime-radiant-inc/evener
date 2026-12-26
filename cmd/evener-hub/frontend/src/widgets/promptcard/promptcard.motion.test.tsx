import { act, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, test } from "vitest";
import { PromptCard } from "./index";

// These run the real animation library, whose writes land in later frames. Only
// the heights are stubbed: jsdom has no layout.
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
const nextFrame = () => act(() => new Promise<void>((resolve) => requestAnimationFrame(() => resolve())));

function foldedCard(folded: boolean) {
  return <PromptCard data-testid="card" folded={folded} field={<span />} />;
}

async function foldPartly() {
  const view = render(foldedCard(false));
  view.rerender(foldedCard(true));
  await waitFor(() => {
    const height = Number.parseFloat(card().style.height);
    expect(height).toBeGreaterThan(38);
    expect(height).toBeLessThan(90);
  });
  return view;
}

test("a card that unfolds while it folds keeps no height of the fold", async () => {
  const { rerender } = await foldPartly();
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
  await waitFor(() => expect(card().hasAttribute("data-animating")).toBe(false));
  await nextFrame();
  expect(card().style.height).toBe("");
});
