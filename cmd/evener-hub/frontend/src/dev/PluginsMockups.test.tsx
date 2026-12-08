import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expect, test } from "vitest";
import PluginsMockups from "./PluginsMockups";

function catalogRows(container: HTMLElement): HTMLElement[] {
  return [...container.querySelectorAll('[data-kind="plugin-row"][data-mode="catalog"]')].filter(
    (row): row is HTMLElement => row instanceof HTMLElement,
  );
}

test("every catalog row the mockup renders is one whole-button target with no Install of its own", async () => {
  const user = userEvent.setup();
  const { container } = render(<PluginsMockups />);
  await user.click(screen.getByRole("radio", { name: "Browse" }));
  const rows = catalogRows(container);
  expect(rows.length).toBeGreaterThan(1);
  for (const row of rows) {
    // The shipped sheet-opener contract: the row itself is the button, and
    // the one Install lives in the sheet it opens - never on the row.
    expect(row.tagName).toBe("BUTTON");
    expect(within(row).queryByRole("button", { name: "Install" })).toBeNull();
  }
});

test("a shipped catalog row's one target fires its open and stays a single button", async () => {
  const user = userEvent.setup();
  const { container } = render(<PluginsMockups />);
  await user.click(screen.getByRole("radio", { name: "Browse" }));
  const wrapper = container.querySelector("[data-open-clicks]");
  if (!(wrapper instanceof HTMLElement)) throw new Error("no shipped catalog row rendered");
  const row = wrapper.querySelector('[data-kind="plugin-row"][data-mode="catalog"]');
  if (!(row instanceof HTMLElement)) throw new Error("no catalog row inside the wrapper");
  expect(wrapper.getAttribute("data-open-clicks")).toBe("0");
  expect(row.tagName).toBe("BUTTON");
  expect(within(row).queryByRole("button", { name: "Install" })).toBeNull();
  await user.click(row);
  // The row's one target reached its open handler, and the row owns nothing
  // but that target: still exactly one button, still in place.
  expect(wrapper.getAttribute("data-open-clicks")).toBe("1");
  expect(wrapper.querySelectorAll("button")).toHaveLength(1);
  expect(row.isConnected).toBe(true);
});

test("every folded catalog row in the organized segment is a single target with no Install of its own", () => {
  render(<PluginsMockups />);
  // Every rendered sosumi-ai catalog fold (the organized segment opens one
  // on the page) holds whole-button rows only: the row opens the plugin sheet
  // and carries no trailing Install of its own - the sheet it opens holds the
  // one Install, so the affordance never appears twice on one flow.
  const folds = screen.getAllByRole("list", { name: "sosumi-ai catalog" });
  let sawRow = false;
  for (const fold of folds) {
    for (const row of within(fold).queryAllByRole("button")) {
      sawRow = true;
      expect(row.tagName).toBe("BUTTON");
      expect(within(row).queryByRole("button", { name: "Install" })).toBeNull();
    }
  }
  expect(sawRow).toBe(true);
});
