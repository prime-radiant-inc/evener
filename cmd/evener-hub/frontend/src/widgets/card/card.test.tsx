import { fireEvent, render, screen } from "@testing-library/react";
import { expect, test, vi } from "vitest";
import { Card } from "./index";

test("renders its children", () => {
  render(
    <Card>
      <p>Hello</p>
    </Card>,
  );
  expect(screen.getByText("Hello")).toBeTruthy();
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
