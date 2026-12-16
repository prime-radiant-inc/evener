import { render } from "@testing-library/react";
import { expect, test } from "vitest";
import { GLYPHS, ToolIcon, type ToolIconKind } from ".";

// Derived from the widget's exported GLYPHS, not hand-maintained: the Record's
// type keeps the union and the drawings exhaustive against each other, so this
// list can never silently drop a kind and shrink the "every kind draws"
// coverage below.
const ALL_KINDS: ToolIconKind[] = Object.keys(GLYPHS) as ToolIconKind[];

const DRAWING_NODES = "path, circle, rect, line, polyline, polygon, ellipse";

function svgOf(container: HTMLElement): SVGSVGElement {
  const svg = container.querySelector("svg");
  if (!svg) throw new Error("ToolIcon rendered no svg");
  return svg;
}

// Same load-bearing property as widgets/chevron: a square box whose painted
// size can never surprise a wrapping flex row (the transcript's old text
// glyph's non-square line box is what once escaped a row into a pane-wide
// horizontal scrollbar - see chevron's own header for the full story).
test("the icon box is square at the default size", () => {
  const { container } = render(<ToolIcon kind="terminal" />);
  const svg = svgOf(container);
  expect(svg.getAttribute("width")).toBe(svg.getAttribute("height"));
  expect(svg.getAttribute("viewBox")).toBe("0 0 24 24");
});

test("size sets both dimensions, keeping the box square at any size", () => {
  const { container } = render(<ToolIcon kind="file" size={24} />);
  const svg = svgOf(container);
  expect(svg.getAttribute("width")).toBe("24");
  expect(svg.getAttribute("height")).toBe("24");
});

test("the svg is a block box, so no line-height gap pads it back out of square", () => {
  const { container } = render(<ToolIcon kind="search" />);
  expect(svgOf(container).style.display).toBe("block");
});

// Every kind must actually draw - a typo'd kind rendering nothing would fail
// silently in the transcript (the row would just have a gap).
test("every kind draws a distinct, non-empty drawing", () => {
  const drawings = new Set<string>();
  for (const kind of ALL_KINDS) {
    const { container, unmount } = render(<ToolIcon kind={kind} />);
    const svg = svgOf(container);
    expect(svg.querySelectorAll(DRAWING_NODES).length, `kind ${kind} drew nothing`).toBeGreaterThan(0);
    drawings.add(svg.innerHTML);
    unmount();
  }
  expect(drawings.size).toBe(ALL_KINDS.length);
});

// The mapping is the design decision here; the drawing machinery is not. A
// transposition (file <-> transcript, job <-> send, alert <-> shield) still
// renders distinct drawings, so each kind's glyph is pinned by name. `mark`
// draws the product mark instead and so names no lucide glyph.
const LUCIDE_KIND: Record<ToolIconKind, string | null> = {
  terminal: "terminal",
  file: "file-text",
  memory: "bookmark",
  edit: "pencil",
  search: "search",
  folder: "folder",
  globe: "globe",
  link: "link",
  ask: "message-circle-question",
  tasks: "list-checks",
  delegate: "sparkles",
  transcript: "scroll-text",
  job: "activity",
  send: "send",
  skill: "book-open",
  fold: "chevrons-down-up",
  person: "user",
  wrench: "wrench",
  thought: "lightbulb",
  check: "check",
  cross: "x",
  alert: "triangle-alert",
  info: "info",
  mark: null,
  shield: "shield",
};

test("each kind still draws its own glyph", () => {
  for (const kind of ALL_KINDS) {
    const { container, unmount } = render(<ToolIcon kind={kind} />);
    const classes = (svgOf(container).getAttribute("class") ?? "").split(/\s+/);
    const expected = LUCIDE_KIND[kind];
    if (expected === null)
      expect(
        classes.filter((name) => name.startsWith("lucide-")),
        kind,
      ).toEqual([]);
    else expect(classes, kind).toContain(`lucide-${expected}`);
    unmount();
  }
});

// The product mark is not a themed glyph: the rail's brand tile and the
// agent avatar draw it from here, and it must not change when the icon family
// changes.
test("the product mark keeps a drawing of its own", () => {
  const mark = svgOf(render(<ToolIcon kind="mark" />).container);
  expect(mark.getAttribute("class") ?? "").not.toContain("lucide");
  expect(mark.querySelectorAll(DRAWING_NODES).length).toBeGreaterThan(0);
});

// Decoration beside a row whose text already names the action - exposing the
// glyph would make a screen reader announce the same fact twice.
test("the icon is decorative: aria-hidden, never focusable, no title", () => {
  const { container } = render(<ToolIcon kind="wrench" />);
  const svg = svgOf(container);
  expect(svg.getAttribute("aria-hidden")).toBe("true");
  expect(svg.getAttribute("focusable")).toBe("false");
  expect(svg.querySelector("title")).toBeNull();
});

// Single-colour line art by construction: currentColor stroke, no fill, so a
// consumer's ink token governs the glyph and no colour literal is needed
// outside tokens.css (styles/token-contract).
test("every kind is single-colour line art: currentColor stroke, fill none", () => {
  for (const kind of ALL_KINDS) {
    const { container, unmount } = render(<ToolIcon kind={kind} />);
    const svg = svgOf(container);
    expect(svg.getAttribute("stroke"), `kind ${kind}`).toBe("currentColor");
    expect(svg.getAttribute("fill"), `kind ${kind}`).toBe("none");
    unmount();
  }
});

// One optical weight at every box size: the stroke is declared in CSS pixels
// and exempted from the 24-unit grid's scale, so a 12px glyph and a 24px glyph
// paint the same thickness instead of thinning as they shrink.
test("every size paints one optical stroke weight", () => {
  for (const size of [12, 14, 16, 24]) {
    const { container, unmount } = render(<ToolIcon kind="job" size={size} />);
    const svg = svgOf(container);
    expect(svg.getAttribute("stroke-width"), `size ${size}`).toBe("1.5");
    for (const node of svg.querySelectorAll(DRAWING_NODES)) {
      expect(node.getAttribute("vector-effect"), `size ${size} ${node.tagName}`).toBe("non-scaling-stroke");
    }
    unmount();
  }
});

// tone: a state hue for a glyph whose colour IS the state (the activity
// sidebar's agent and job rows). The drawing stays currentColor; the tone is
// reported on the svg so a reader of the DOM sees which state it carries.
test.each(["alive", "attention", "danger"] as const)("tone %s is reported on the icon", (tone) => {
  const { container } = render(<ToolIcon kind="job" tone={tone} />);
  expect(container.querySelector("svg")?.getAttribute("data-tone")).toBe(tone);
  expect(container.querySelector("svg")?.getAttribute("stroke")).toBe("currentColor");
});

test("without a tone the icon carries no tone and inherits its ink", () => {
  const { container } = render(<ToolIcon kind="job" />);
  expect(container.querySelector("svg")?.hasAttribute("data-tone")).toBe(false);
});
