import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, expect, test } from "vitest";
import { ThemeFlip } from "./ThemeFlip";
import TypeSpecimen from "./TypeSpecimen";

afterEach(() => {
  cleanup();
  document.documentElement.removeAttribute("data-theme");
});

test("renders its children twice: once under data-theme=dark, once under data-theme=light", () => {
  render(
    <ThemeFlip>
      <button type="button">Go</button>
    </ThemeFlip>,
  );
  const buttons = screen.getAllByRole("button", { name: "Go" });
  expect(buttons).toHaveLength(2);

  const lightWrapper = buttons[1]!.closest('[data-theme="light"]');
  expect(lightWrapper).not.toBeNull();

  const darkWrapper = buttons[0]!.closest('[data-theme="light"]');
  expect(darkWrapper).toBeNull();
});

test("explicitly scopes both panes when the gallery is nested under a light root", () => {
  document.documentElement.dataset.theme = "light";
  render(
    <ThemeFlip>
      <span data-testid="content" />
    </ThemeFlip>,
  );

  const scopes = screen
    .getAllByTestId("content")
    .map((content) => content.closest("[data-theme]")?.getAttribute("data-theme"));
  expect(scopes).toEqual(["dark", "light"]);
});

// ThemeFlip renders the whole specimen once per theme.
test("mounts the specimen in both themes", () => {
  render(<TypeSpecimen />);
  expect(document.querySelectorAll('[data-theme="light"]')).toHaveLength(1);
  expect(document.querySelectorAll('[data-theme="dark"]')).toHaveLength(1);
});
