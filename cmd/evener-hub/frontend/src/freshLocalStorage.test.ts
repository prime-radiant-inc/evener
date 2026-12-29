import { expect, test } from "vitest";

// Each test file runs in its own isolated context, so its local storage starts
// empty without an install.
test("a test file starts with empty local storage", () => {
  expect(localStorage.length).toBe(0);
});
