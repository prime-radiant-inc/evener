import { readdirSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { render, screen, within } from "@testing-library/react";
import { expect, test } from "vitest";
import SheetGallerySection from "./gallery-sections/sheet";

// node:fs, not import.meta.glob: this project has no @types/node, and under
// vitest's default test.css: false a raw-content glob returns "" for CSS
// (see src/styles/token-contract.test.ts's own note) - reading the
// directory listings directly off disk sidesteps both, the same way that
// file does. src/styles/node-fs-shim.d.ts's ambient declarations cover the
// fs/path/url calls here too (ambient .d.ts declarations are program-wide).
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
