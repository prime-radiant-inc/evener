import { render, screen } from "@testing-library/react";
import { expect, test } from "vitest";
import { TaskCheck, type TaskTouch, TOUCHES } from "./taskCheck";

test("every touch renders one square, aria-hidden checkbox glyph tagged with its touch", () => {
  for (const touch of TOUCHES) {
    const { unmount } = render(<TaskCheck touch={touch} />);
    const svg = screen.getByTestId("task-check");
    expect(svg.getAttribute("data-touch")).toBe(touch);
    expect(svg.getAttribute("aria-hidden")).toBe("true");
    expect(svg.getAttribute("width")).toBe(svg.getAttribute("height"));
    // getAttribute("class"), not .className: under jsdom an SVG element's
    // className is an SVGAnimatedString, not a string.
    expect(svg.getAttribute("class")).toContain(touch); // per-touch color modifier class
    unmount();
  }
});

// The class only colours the box; the glyph is what names the state. Pinning
// each drawing keeps a transposed mapping from passing as "one glyph per
// state".
const DRAWING: Record<TaskTouch, string> = {
  added: "lucide-square-plus",
  done: "lucide-square-check",
  cancelled: "lucide-square-x",
  started: "lucide-square-arrow-up",
  pending: "lucide-square",
};

test("each touch draws its own state mark", () => {
  for (const touch of TOUCHES) {
    const { unmount } = render(<TaskCheck touch={touch} />);
    const classes = (screen.getByTestId("task-check").getAttribute("class") ?? "").split(/\s+/);
    expect(classes, touch).toContain(DRAWING[touch]);
    unmount();
  }
});

test("the default box is 16px and a caller can override the size", () => {
  const { unmount } = render(<TaskCheck touch="done" />);
  expect(screen.getByTestId("task-check").getAttribute("width")).toBe("16");
  unmount();
  render(<TaskCheck touch="done" size={20} />);
  expect(screen.getByTestId("task-check").getAttribute("width")).toBe("20");
});

// The glyph is chosen through a lookup table, so a source-level check cannot
// see it; this is the render coverage that holds its weight and exemption.
test("every touch paints the family's one stroke weight, exempt from the box", () => {
  for (const touch of TOUCHES) {
    const { unmount } = render(<TaskCheck touch={touch} />);
    const svg = screen.getByTestId("task-check");
    expect(svg.getAttribute("stroke-width"), touch).toBe("1.5");
    for (const node of svg.querySelectorAll("path, circle, rect, line, polyline, polygon")) {
      expect(node.getAttribute("vector-effect"), `${touch} ${node.tagName}`).toBe("non-scaling-stroke");
    }
    unmount();
  }
});
