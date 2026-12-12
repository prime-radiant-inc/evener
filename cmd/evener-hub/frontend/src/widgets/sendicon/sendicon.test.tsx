import { render } from "@testing-library/react";
import { expect, test, vi } from "vitest";
import { SendIcon } from ".";

// The button beside the glyph carries the verb ("Send" / "Start") as its
// accessible name - on mobile it is the only thing that does - so the glyph
// itself stays decorative; naming it would make a screen reader say it twice.
test("is decorative - no accessible name of its own", () => {
  const { container } = render(<SendIcon />);
  const el = container.querySelector("svg");
  expect(el).toBeTruthy();
  expect(el?.getAttribute("aria-hidden")).toBe("true");
  expect(el?.getAttribute("aria-label")).toBeNull();
  expect(el?.getAttribute("role")).toBeNull();
});

// Drawn as an SVG glyph from the icon family so it inherits the button
// variant's currentColor rather than hardcoding a token of its own.
test("draws the family's plane stroked with currentColor", () => {
  const { container } = render(<SendIcon />);
  const svg = container.querySelector("svg");
  expect(svg?.getAttribute("viewBox")).toBe("0 0 24 24");
  expect(svg?.getAttribute("fill")).toBe("none");
  expect(svg?.getAttribute("stroke")).toBe("currentColor");
});

test("uses the same paper airplane on each platform", () => {
  const stub = vi.spyOn(navigator, "platform", "get");
  try {
    const drawings = ["iPhone", "MacIntel", "Linux armv8l"].map((platform) => {
      stub.mockReturnValue(platform);
      const svg = render(<SendIcon />).container.querySelector("svg");
      // The plane's own glyph, not an upright submit arrow or a platform's
      // emoji substitution.
      expect(svg?.getAttribute("class")).toContain("lucide-send");
      return svg?.innerHTML;
    });
    expect(new Set(drawings).size).toBe(1);
  } finally {
    stub.mockRestore();
  }
});
