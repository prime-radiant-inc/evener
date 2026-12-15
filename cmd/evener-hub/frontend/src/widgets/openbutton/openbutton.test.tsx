import { fireEvent, render, screen } from "@testing-library/react";
import { expect, test, vi } from "vitest";
import { OpenButton, OpenIcon } from ".";

// The repo's CSS-source test idiom (difftable.test.tsx, select.test.tsx):
// jsdom has no layout, so geometry contracts are pinned by reading the
// stylesheet's own source.

test("the button form is icon-only: named by label, tooltip defaults to the one word 'Open'", () => {
  const onClick = vi.fn();
  const { container } = render(<OpenButton label="Open transcript" onClick={onClick} />);
  const button = screen.getByRole("button", { name: "Open transcript" });
  expect(button.textContent).toBe("");
  expect(button.getAttribute("title")).toBe("Open");
  expect(container.querySelector("svg")?.getAttribute("aria-hidden")).toBe("true");
  // The surfaces' geometry hook (dense rows cap the hit height at the row's).
  expect(container.querySelector("[data-open-shell]")).toBeTruthy();
  fireEvent.click(button);
  expect(onClick).toHaveBeenCalledTimes(1);
});

test("the accessible name falls back to 'Open' when no label is given", () => {
  render(<OpenButton onClick={() => {}} />);
  expect(screen.getByRole("button", { name: "Open" })).toBeTruthy();
});

test("describedBy forwards to the button and stays unset by default", () => {
  const { rerender } = render(<OpenButton label="Open transcript" onClick={() => {}} />);
  expect(screen.getByRole("button", { name: "Open transcript" }).getAttribute("aria-describedby")).toBeNull();

  rerender(<OpenButton label="Open transcript" describedBy="entity-card" onClick={() => {}} />);
  expect(screen.getByRole("button", { name: "Open transcript" }).getAttribute("aria-describedby")).toBe("entity-card");
});

test("a click never reaches the enclosing row - the affordance rides disclosures", () => {
  const onParentClick = vi.fn();
  render(
    // biome-ignore lint/a11y/useKeyWithClickEvents: a stand-in disclosure row, not the component under test
    // biome-ignore lint/a11y/noStaticElementInteractions: same
    <div onClick={onParentClick}>
      <OpenButton label="Open subagent" onClick={() => {}} />
    </div>,
  );
  fireEvent.click(screen.getByRole("button", { name: "Open subagent" }));
  expect(onParentClick).not.toHaveBeenCalled();
});

test("the anchor form renders a real link to an external target, glyph following the words", () => {
  const onParentClick = vi.fn();
  const { container } = render(
    // biome-ignore lint/a11y/useKeyWithClickEvents: a stand-in disclosure row, not the component under test
    // biome-ignore lint/a11y/noStaticElementInteractions: same
    <div onClick={onParentClick}>
      <OpenButton href="vscode://file/src/agents/foo.md" word="open in editor" />
    </div>,
  );
  const link = screen.getByRole("link", { name: "open in editor" });
  expect(link.getAttribute("href")).toBe("vscode://file/src/agents/foo.md");
  expect(link.getAttribute("target")).toBe("_blank");
  expect(link.getAttribute("rel")).toContain("noopener");
  // The tooltip is the one word everywhere - the anchor form included.
  expect(link.getAttribute("title")).toBe("Open");
  expect(container.querySelector("svg")?.getAttribute("aria-hidden")).toBe("true");
  fireEvent.click(link);
  expect(onParentClick).not.toHaveBeenCalled();
});

test("tabIndex forwards to the underlying control (dense tree rows take -1)", () => {
  render(<OpenButton label="Open transcript" tabIndex={-1} onClick={() => {}} />);
  expect(screen.getByRole("button", { name: "Open transcript" }).tabIndex).toBe(-1);
});

test("OpenIcon renders the box-arrow glyph on the icon family's grid", () => {
  const { container } = render(<OpenIcon />);
  const svg = container.querySelector("svg");
  expect(svg?.getAttribute("viewBox")).toBe("0 0 24 24");
  expect(svg?.getAttribute("aria-hidden")).toBe("true");
});
