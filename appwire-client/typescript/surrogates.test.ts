// @vitest-environment node
import { expect, test } from "vitest";
import { isHighSurrogate, isLowSurrogate } from "./surrogates";

test("isHighSurrogate covers exactly D800 through DBFF", () => {
  expect(isHighSurrogate(0xd7ff)).toBe(false);
  expect(isHighSurrogate(0xd800)).toBe(true);
  expect(isHighSurrogate(0xdbff)).toBe(true);
  expect(isHighSurrogate(0xdc00)).toBe(false);
});

test("isLowSurrogate covers exactly DC00 through DFFF", () => {
  expect(isLowSurrogate(0xdbff)).toBe(false);
  expect(isLowSurrogate(0xdc00)).toBe(true);
  expect(isLowSurrogate(0xdfff)).toBe(true);
  expect(isLowSurrogate(0xe000)).toBe(false);
});

test("neither predicate admits a code unit outside the surrogate range", () => {
  expect(isHighSurrogate(0x61)).toBe(false);
  expect(isLowSurrogate(0x61)).toBe(false);
  expect(isHighSurrogate(0x10000)).toBe(false);
  expect(isLowSurrogate(0x10000)).toBe(false);
  expect(isHighSurrogate(Number.NaN)).toBe(false);
  expect(isLowSurrogate(Number.NaN)).toBe(false);
});
