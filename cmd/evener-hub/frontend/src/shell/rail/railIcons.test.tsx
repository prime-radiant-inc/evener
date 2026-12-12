import { render } from "@testing-library/react";
import { expect, test } from "vitest";
import {
  GearIcon,
  HostGlyph,
  MoreIcon,
  OverviewIcon,
  PlusIcon,
  SearchIcon,
  SidebarIcon,
  TuneIcon,
  WatchGlyph,
} from "./railIcons";

function svgOf(container: HTMLElement): SVGSVGElement {
  const svg = container.querySelector("svg");
  if (!svg) throw new Error("the rail icon rendered no svg");
  return svg;
}

const GLYPHS = [
  ["HostGlyph", <HostGlyph key="host" />, "lucide-server"],
  ["WatchGlyph", <WatchGlyph key="watch" className="c" testId="watch" />, "lucide-clock"],
  ["GearIcon", <GearIcon key="gear" />, "lucide-settings"],
  ["PlusIcon", <PlusIcon key="plus" />, "lucide-plus"],
  ["SearchIcon", <SearchIcon key="search" />, "lucide-search"],
  ["SidebarIcon", <SidebarIcon key="sidebar" />, "lucide-panel-left"],
  ["OverviewIcon", <OverviewIcon key="overview" />, "lucide-panel-right"],
  ["MoreIcon", <MoreIcon key="more" />, "lucide-ellipsis"],
  ["TuneIcon", <TuneIcon key="tune" />, "lucide-sliders-horizontal"],
] as const;

test.each(GLYPHS)("%s draws the icon family's glyph", (_name, element, glyphClass) => {
  const svg = svgOf(render(element).container);
  expect(svg.getAttribute("class") ?? "").toContain(glyphClass);
});

// The whole rail is IconButtons, whose label is the only accessible name:
// exposing the glyph would make a screen reader announce the action twice.
test.each(GLYPHS)("%s is decorative", (_name, element) => {
  const svg = svgOf(render(element).container);
  expect(svg.getAttribute("aria-hidden")).toBe("true");
  expect(svg.getAttribute("focusable")).toBe("false");
});

// A square box whose painted size cannot surprise a flex row, at the rail's
// one box edge.
test.each(GLYPHS)("%s is a square 16px box", (_name, element) => {
  const svg = svgOf(render(element).container);
  expect(svg.getAttribute("width")).toBe("16");
  expect(svg.getAttribute("height")).toBe("16");
  expect(svg.getAttribute("viewBox")).toBe("0 0 24 24");
});

// One optical weight: the stroke is declared in CSS pixels and exempted from
// the 24-unit grid's scale, so the rail's glyphs match the transcript's,
// whatever box each is drawn into.
test.each(GLYPHS)("%s paints the family's one stroke weight", (_name, element) => {
  const svg = svgOf(render(element).container);
  expect(svg.getAttribute("stroke-width")).toBe("1.5");
  for (const node of svg.querySelectorAll("path, circle, rect, line, polyline, polygon")) {
    expect(node.getAttribute("vector-effect"), node.tagName).toBe("non-scaling-stroke");
  }
});

// The rail's two panel toggles are a matched pair, not one glyph drawn twice:
// the Sessions rail marks its leading edge, Overview its trailing edge.
test("the panel toggles are a mirrored pair", () => {
  const sessions = svgOf(render(<SidebarIcon />).container).getAttribute("class") ?? "";
  const overview = svgOf(render(<OverviewIcon />).container).getAttribute("class") ?? "";
  expect(sessions).not.toBe(overview);
  expect(sessions).toContain("panel-left");
  expect(overview).toContain("panel-right");
});

// Callers pass their own module class and test id for layout and testing;
// the glyph must not swallow either.
test("a caller's class and test id reach the svg", () => {
  const svg = svgOf(render(<WatchGlyph className="caller-class" testId="watch-glyph" />).container);
  expect(svg.getAttribute("class")).toContain("caller-class");
  expect(svg.getAttribute("data-testid")).toBe("watch-glyph");
});

// Lucide always emits `lucide lucide-<name>`, so the class being present proves
// nothing. The box class is the token beyond those two, and it is the same
// token the other rail glyphs carry: without it the host glyph would paint at
// the 16px attribute and shrink out of the action-symbol box.
function boxClasses(svg: Element): string[] {
  return [...svg.classList].filter((name) => !name.startsWith("lucide")).sort();
}

test("a host glyph defaults to the shared action-symbol box", () => {
  const host = svgOf(render(<HostGlyph testId="host" />).container);
  const gear = svgOf(render(<GearIcon />).container);
  expect(boxClasses(host)).toHaveLength(1);
  expect(boxClasses(host)).toEqual(boxClasses(gear));
});
