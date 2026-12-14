import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createRef } from "react";
import { expect, test, vi } from "vitest";
import { CountButton } from "./index";

const baseProps = {
  glyph: <span data-testid="glyph" />,
  label: "Agents",
  count: "3/4",
  accessibleLabel: "Agents, 3 of 4 active",
};

test("renders a decorative glyph, the label, and the count under the accessible label", () => {
  render(<CountButton {...baseProps} />);
  const button = screen.getByRole("button", { name: "Agents, 3 of 4 active" });
  expect(button.textContent).toContain("Agents");
  expect(button.textContent).toContain("3/4");
  const glyph = screen.getByTestId("glyph");
  expect(glyph.closest('[aria-hidden="true"]')).not.toBeNull();
});

test("pressed reports the open state as aria-expanded and holds the wash", () => {
  const { rerender } = render(<CountButton {...baseProps} pressed={false} />);
  const button = screen.getByRole("button");
  expect(button.getAttribute("aria-expanded")).toBe("false");
  expect(button.hasAttribute("data-pressed")).toBe(false);

  rerender(<CountButton {...baseProps} pressed />);
  expect(button.getAttribute("aria-expanded")).toBe("true");
  expect(button.getAttribute("data-pressed")).toBe("true");
});

test("an unpressed count has no aria-expanded attribute at all", () => {
  render(<CountButton {...baseProps} />);
  expect(screen.getByRole("button").hasAttribute("aria-expanded")).toBe(false);
});

test("compact keeps the label in the DOM but hides it from the layout", () => {
  render(<CountButton {...baseProps} compact />);
  const button = screen.getByRole("button", { name: "Agents, 3 of 4 active" });
  expect(button.getAttribute("data-compact")).toBe("true");
  expect(screen.getByText("Agents")).toBeTruthy();
});

test("column orientation stacks the glyph over the count", () => {
  render(<CountButton {...baseProps} orientation="column" compact />);
  const button = screen.getByRole("button");
  expect(button.getAttribute("data-orientation")).toBe("column");
});

test("pill chrome grounds the counter on the canvas, wash chrome does not", () => {
  const { rerender } = render(<CountButton {...baseProps} chrome="pill" />);
  expect(screen.getByRole("button").getAttribute("data-chrome")).toBe("pill");

  rerender(<CountButton {...baseProps} />);
  expect(screen.getByRole("button").getAttribute("data-chrome")).toBe("wash");
});

test("forwards its ref and spreads data-* and aria-* onto the button", () => {
  const ref = createRef<HTMLButtonElement>();
  render(
    <CountButton
      {...baseProps}
      ref={ref}
      data-activity-tab="agents"
      data-pane-id="pane-1"
      data-session-ref="remote:one"
      aria-haspopup="dialog"
      title="Agents"
    />,
  );
  const button = screen.getByRole("button");
  expect(ref.current).toBe(button);
  expect(button.dataset.activityTab).toBe("agents");
  expect(button.dataset.paneId).toBe("pane-1");
  expect(button.dataset.sessionRef).toBe("remote:one");
  expect(button.getAttribute("aria-haspopup")).toBe("dialog");
  expect(button.getAttribute("title")).toBe("Agents");
});

test("defaults to type=button and runs its onClick", async () => {
  const user = userEvent.setup();
  const onClick = vi.fn();
  render(<CountButton {...baseProps} onClick={onClick} />);
  const button = screen.getByRole("button");
  expect(button.getAttribute("type")).toBe("button");
  await user.click(button);
  expect(onClick).toHaveBeenCalledOnce();
});

test("an aria-disabled refusal swallows the click but keeps focus", async () => {
  const user = userEvent.setup();
  const onClick = vi.fn();
  render(<CountButton {...baseProps} aria-disabled={true} onClick={onClick} />);
  const button = screen.getByRole("button");
  await user.click(button);
  expect(onClick).not.toHaveBeenCalled();
  expect(document.activeElement).toBe(button);
});
