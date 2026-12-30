import { afterEach, expect, test } from "vitest";
import { resetNavigationStoreForTests } from "../../stores/navigation/store";
import { setNavigationTitle } from "./sessionTestUtils";
import { resolveThreadName } from "./threadTitle";

afterEach(resetNavigationStoreForTests);

test("prefers the live thread name when hydrated", () => {
  const live = crypto.randomUUID();
  setNavigationTitle("ref_a", crypto.randomUUID());
  expect(resolveThreadName("ref_a", live)).toBe(live);
});
test("falls back to the navigation location summary", () => {
  const title = crypto.randomUUID();
  setNavigationTitle("ref_a", title);
  expect(resolveThreadName("ref_a", undefined)).toBe(title);
});
test("a thread read before the session had a name goes by the title navigation has now", () => {
  const standIn = "session a1B2c3";
  expect(resolveThreadName("ref_a", standIn)).toBe(standIn);
  const title = crypto.randomUUID();
  setNavigationTitle("ref_a", title);
  expect(resolveThreadName("ref_a", standIn)).toBe(title);
  expect(resolveThreadName("ref_a", "")).toBe(title);
});
test("returns undefined when neither source has a name", () => {
  expect(resolveThreadName("ref_a", undefined)).toBeUndefined();
});
