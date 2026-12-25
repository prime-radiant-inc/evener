import { render } from "@testing-library/react";
import { expect, test } from "vitest";
import TypeSpecimen from "./TypeSpecimen";

// ThemeFlip renders the whole specimen once per theme.
test("mounts the specimen in both themes", () => {
  render(<TypeSpecimen />);
  expect(document.querySelectorAll('[data-theme="light"]')).toHaveLength(1);
  expect(document.querySelectorAll('[data-theme="dark"]')).toHaveLength(1);
});
