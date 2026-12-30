import { readdirSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { fireEvent, render, screen, within } from "@testing-library/react";
import { expect, test } from "vitest";
import PromptCardGallerySection from "./gallery-sections/promptcard";
import SheetGallerySection from "./gallery-sections/sheet";
import TabsSection from "./gallery-sections/tabs";

// Compare directory entries on disk, including widgets with no imported examples.
const HERE = dirname(fileURLToPath(import.meta.url)); // src/dev
const WIDGETS_DIR = join(HERE, "..", "widgets");
const GALLERY_SECTIONS_DIR = join(HERE, "gallery-sections");

function widgetDirNames(): string[] {
  return readdirSync(WIDGETS_DIR, { withFileTypes: true })
    .filter((entry) => entry.isDirectory() && entry.name !== "internal")
    .map((entry) => entry.name)
    .sort();
}

function gallerySectionNames(): string[] {
  // `*.test.tsx` modules are intentionally excluded: they test gallery
  // sections but are not themselves real sections discovered by WidgetGallery.
  return readdirSync(GALLERY_SECTIONS_DIR, { withFileTypes: true })
    .filter((entry) => entry.isFile() && entry.name.endsWith(".tsx") && !entry.name.endsWith(".test.tsx"))
    .map((entry) => entry.name.replace(/\.tsx$/, ""))
    .sort();
}

// This is a completeness guard, not a bugfix - src/widgets/* and
// src/dev/gallery-sections/*.tsx already match 1:1 as of this test's
// writing. Its job is to fail CI the day that stops being true: a future
// widget added without a gallery section, or a section left behind after
// its widget is removed. internal/ is excluded - it's implementation
// machinery (requireClass), not a widget with states to show.
test("every src/widgets/* directory (excluding internal/) has a matching gallery section", () => {
  const widgets = widgetDirNames();
  const sections = gallerySectionNames();

  const missingSections = widgets.filter((name) => !sections.includes(name));
  const orphanSections = sections.filter((name) => !widgets.includes(name));

  expect({ missingSections, orphanSections }).toEqual({ missingSections: [], orphanSections: [] });
});

test("Sheet gallery section renders leading-dismiss and hidden-header states in both themes", () => {
  render(<SheetGallerySection />);
  const leadingDialogs = screen.getAllByRole("dialog", { name: "Side: left (leading dismiss)" });
  expect(leadingDialogs).toHaveLength(2);
  for (const dialog of leadingDialogs) {
    const hide = within(dialog).getByRole("button", { name: "Hide Sessions" });
    const heading = within(dialog).getByRole("heading", { level: 2, name: "Side: left (leading dismiss)" });
    expect(hide.compareDocumentPosition(heading) & Node.DOCUMENT_POSITION_FOLLOWING).not.toBe(0);
  }
});

test("changing an Overview example keeps the Sessions filter and the other theme independent", () => {
  render(<TabsSection />);
  const filters = screen.getAllByRole("group", { name: "Session status" });
  const views = screen.getAllByRole("tablist", { name: "Overview" });
  const firstFilter = within(filters[0]!).getByRole("button", { pressed: true });
  fireEvent.keyDown(firstFilter, { key: "End" });
  const firstTab = within(views[0]!).getByRole("tab", { selected: true });
  const otherTab = within(views[1]!).getByRole("tab", { selected: true });
  fireEvent.keyDown(firstTab, { key: "ArrowRight" });
  expect(within(views[0]!).getByRole("tab", { selected: true })).not.toBe(firstTab);
  expect(within(views[1]!).getByRole("tab", { selected: true })).toBe(otherTab);
  expect(within(filters[0]!).getByRole("button", { pressed: true })).not.toBe(firstFilter);
});

test("each theme shows a resting Stop and keeps its own composer drafts", () => {
  render(<PromptCardGallerySection />);
  const stops = screen.getAllByRole("button", { name: "Stop" });
  expect(stops).toHaveLength(2);
  for (const stop of stops) {
    const card = stop.closest<HTMLElement>("[data-prompt-card]")!;
    expect(card.dataset.folded).toBe("true");
    fireEvent.change(within(card).getByRole("textbox"), { target: { value: "Check the diff." } });
    expect(card.dataset.folded).toBeUndefined();
    expect(within(card).queryByRole("button", { name: "Stop" })).toBeNull();
    expect(within(card).getByRole<HTMLButtonElement>("button", { name: "Send" }).disabled).toBe(false);
  }
  const prompts = screen.getAllByRole<HTMLTextAreaElement>("textbox", { name: "Prompt (gallery)" });
  expect(prompts).toHaveLength(2);
  fireEvent.change(prompts[0]!, { target: { value: "Check the rounding tests." } });
  expect(prompts[0]?.value).toBe("Check the rounding tests.");
  expect(prompts[1]?.value).toBe("");
});
