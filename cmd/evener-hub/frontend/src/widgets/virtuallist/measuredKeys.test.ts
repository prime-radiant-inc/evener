import { expect, test } from "vitest";
import { pruneMeasuredKeys } from "./measuredKeys";

test("a rolling window drops the keys it replaced even when the count is unchanged", () => {
  const measured = new Set(["job:output:0", "job:output:40", "job:output:80"]);
  pruneMeasuredKeys(measured, (index) => `job:output:${[40, 80, 120][index]}`, 3);
  expect([...measured]).toEqual(["job:output:40", "job:output:80"]);
});

test("a row that is still in the list keeps its record outside the rendered window", () => {
  const measured = new Set(["row-150"]);
  pruneMeasuredKeys(measured, (index) => `row-${index}`, 200);
  expect(measured.has("row-150")).toBe(true);
});
