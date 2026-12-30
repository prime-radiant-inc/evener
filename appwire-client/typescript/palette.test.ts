import { describe, expect, it } from "vitest";
import { mix } from "./palette";

describe("tints", () => {
  it("mix blends in OKLab, as CSS color-mix does, and rounds each channel", () => {
    expect(mix("#000000", "#FFFFFF", 0.5)).toBe("#636363");
    expect(mix("#F59E0B", "#FCFBF8", 0.15)).toBe("#FCEEDC");
  });
});
