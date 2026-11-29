import { expect, test } from "vitest";
import { pruneKeyedBookkeeping } from "./keyedBookkeeping";

test("a rolling window drops the keys it replaced even when the count is unchanged", () => {
  const bookkeeping = {
    estimates: new Map([
      ["job:output:0", 20],
      ["job:output:40", 20],
      ["job:output:80", 20],
    ]),
    measured: new Set(["job:output:0", "job:output:40", "job:output:80"]),
  };
  pruneKeyedBookkeeping(bookkeeping, (index) => `job:output:${[40, 80, 120][index]}`, 3);
  expect([...bookkeeping.estimates.keys()]).toEqual(["job:output:40", "job:output:80"]);
  expect([...bookkeeping.measured]).toEqual(["job:output:40", "job:output:80"]);
});

test("a row that is still in the list keeps its bookkeeping outside the rendered window", () => {
  const bookkeeping = { estimates: new Map([["row-150", 96]]), measured: new Set(["row-150"]) };
  pruneKeyedBookkeeping(bookkeeping, (index) => `row-${index}`, 200);
  expect(bookkeeping.estimates.get("row-150")).toBe(96);
  expect(bookkeeping.measured.has("row-150")).toBe(true);
});
