import { render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { expect, test } from "vitest";
import PluginsMockups from "./PluginsMockups";

/** The row-family section's installed-row list, named by its aria-label. */
function installedRowsList(): HTMLElement {
  return screen.getByRole("list", { name: "Row family: installed" });
}

/** The row-family section's catalog-row list, named by its aria-label. */
function catalogRowsList(): HTMLElement {
  return screen.getByRole("list", { name: "Row family: catalog" });
}

test("the row family renders both modes as whole-button sheet openers with no Install of their own", () => {
  render(<PluginsMockups />);
  // The v2-era segment page (Installed/Browse) is gone: the row family is
  // documented as rows, and the shipped page composition lives in the
  // organized-by-marketplace section.
  expect(screen.queryByRole("radio", { name: "Browse" })).toBeNull();
  const installedRows = within(installedRowsList()).getAllByRole("button");
  expect(installedRows.length).toBeGreaterThan(0);
  for (const row of installedRows) {
    expect(row.getAttribute("data-kind")).toBe("plugin-row");
    expect(row.getAttribute("data-mode")).toBe("installed");
    expect(within(row).queryByRole("button", { name: "Install" })).toBeNull();
  }
  const catalogRows = within(catalogRowsList()).getAllByRole("button");
  expect(catalogRows.length).toBeGreaterThan(0);
  for (const row of catalogRows) {
    // The shipped sheet-opener contract: the row itself is the one button,
    // and the one Install lives in the sheet it opens - never on the row.
    expect(row.tagName).toBe("BUTTON");
    expect(within(row).queryByRole("button", { name: "Install" })).toBeNull();
  }
});

test("the row family's catalog row fires its open and stays a single button", async () => {
  const user = userEvent.setup();
  render(<PluginsMockups />);
  const list = catalogRowsList();
  const wrapper = list.querySelector("[data-open-clicks]");
  if (!(wrapper instanceof HTMLElement)) throw new Error("no shipped catalog row rendered");
  const row = wrapper.querySelector('[data-kind="plugin-row"][data-mode="catalog"]');
  if (!(row instanceof HTMLElement)) throw new Error("no catalog row inside the wrapper");
  expect(wrapper.getAttribute("data-open-clicks")).toBe("0");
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
