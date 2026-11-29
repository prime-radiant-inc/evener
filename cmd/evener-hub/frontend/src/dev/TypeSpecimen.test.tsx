import { render, screen } from "@testing-library/react";
import { beforeEach, expect, test } from "vitest";
import TypeSpecimen from "./TypeSpecimen";
import styles from "./typespecimen.module.css";

// testSetup unmounts after every test, so each test renders its own specimen.
beforeEach(() => {
  render(<TypeSpecimen />);
});

// The whole specimen is wrapped in ThemeFlip, which renders its children
// once per theme, so every label on the page appears exactly twice.
// Asserting the count (rather than getByText, which throws on the second
// match) is what pins "both themes render" - the point of the route.
const THEMES = 2;

const RAMP_LABELS = ["caption 12", "ui 13", "body 15", "prose 16", "pane-title 20", "page-title 26", "display 34"];
const LEADING_LABELS = ["line-height-ui", "line-height-body", "line-height-prose", "line-height-title"];
const MEASURE_LABELS = ["44rem", "64rem"];

test.each(["Schibsted Grotesk Variable", "Source Serif 4 Variable", "JetBrains Mono Variable"])(
  "demonstrates the face %s in both themes",
  (face) => {
    expect(screen.getAllByText(face)).toHaveLength(THEMES);
  },
);

test("shows the prose step in both themes", () => {
  expect(screen.getAllByText("prose 16")).toHaveLength(THEMES);
});

test("renders without throwing, with the intro note", () => {
  expect(screen.getByText(/type specimen/i)).toBeTruthy();
});

test.each(RAMP_LABELS)("shows the ramp step %s in both themes", (label) => {
  expect(screen.getAllByText(label)).toHaveLength(THEMES);
});

test.each(LEADING_LABELS)("shows the line-height sample %s in both themes", (label) => {
  expect(screen.getAllByText(label)).toHaveLength(THEMES);
});

test.each(["light", "dark"])("renders each rhythm step once in the %s theme", (theme) => {
  const pane = document.querySelector(`[data-theme="${theme}"]`);
  for (const step of [styles.barLine, styles.barItem, styles.barGroup, styles.barExchange]) {
    expect(pane?.querySelectorAll(`.${styles.rhythmBar}.${step}`)).toHaveLength(1);
  }
});

test.each(MEASURE_LABELS)("shows a paragraph at the %s measure in both themes", (label) => {
  expect(screen.getAllByText(label)).toHaveLength(THEMES);
});

test("shows the eyebrow recipe rendered in itself", () => {
  expect(screen.getAllByText("Recommended")).toHaveLength(THEMES);
});

test("the measure paragraph is the same 600-character text in both columns", () => {
  const paragraphs = screen.getAllByText(/A session is a conversation with an agent/);
  // one per measure, per theme
  expect(paragraphs).toHaveLength(2 * THEMES);
  for (const paragraph of paragraphs) {
    expect(paragraph.textContent?.length).toBe(600);
  }
});
