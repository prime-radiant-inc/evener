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

// Drawn as SVG in the app's stroke grammar so it inherits the button
// variant's currentColor rather than hardcoding a token of its own.
test("draws an SVG stroked with currentColor", () => {
  const { container } = render(<SendIcon />);
  const svg = container.querySelector("svg");
  const [, , width = NaN, height = NaN] = (svg?.getAttribute("viewBox") ?? "").split(" ").map(Number);
  expect(width).toBeGreaterThan(height);
  expect(svg?.getAttribute("fill")).toBe("none");
  expect(svg?.getAttribute("stroke")).toBe("currentColor");
});

test("uses the same paper airplane on each platform", () => {
  const stub = vi.spyOn(navigator, "platform", "get");
  try {
    const paths = ["iPhone", "MacIntel", "Linux armv8l"].map((platform) => {
      stub.mockReturnValue(platform);
      return render(<SendIcon />)
        .container.querySelector("path")
        ?.getAttribute("d");
    });
    // The drawn shape itself: the plane's outline and its fold line. An
    // upright submit arrow would not pass.
    expect(paths[0]).toBe("M12.8 1.2 8.8 12.8 6.4 7.6 1.2 5.2Z M12.8 1.2 6.4 7.6");
    expect(new Set(paths).size).toBe(1);
  } finally {
    stub.mockRestore();
  }
});
