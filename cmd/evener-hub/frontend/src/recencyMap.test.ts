import { expect, test } from "vitest";
import { createRecencyMap } from "./recencyMap";

// The contract every caller relies on: a read or a write moves an entry to the
// newest end, the oldest entries go first, and a key larger than the whole
// character budget still stays so a single long block is not a no-op.

test("a read promotes a hit to the newest end", () => {
  const map = createRecencyMap<number>({ maxEntries: 2 });
  map.set("a", 1);
  map.set("b", 2);
  expect(map.get("a")).toBe(1);
  map.set("c", 3);
  expect(map.get("b")).toBeUndefined();
  expect(map.get("a")).toBe(1);
  expect(map.get("c")).toBe(3);
});

test("a write past the entry limit evicts the oldest entry", () => {
  const map = createRecencyMap<number>({ maxEntries: 2 });
  map.set("a", 1);
  map.set("b", 2);
  map.set("c", 3);
  expect(map.get("a")).toBeUndefined();
  expect(map.get("b")).toBe(2);
  expect(map.get("c")).toBe(3);
});

test("rewriting a key counts its characters once", () => {
  const map = createRecencyMap<number>({ maxEntries: 4, maxKeyCharacters: 4 });
  map.set("ab", 1);
  map.set("ab", 2);
  map.set("cd", 3);
  expect(map.get("ab")).toBe(2);
  expect(map.get("cd")).toBe(3);
});

test("the key-character budget evicts the oldest entries", () => {
  const map = createRecencyMap<number>({ maxEntries: 10, maxKeyCharacters: 4 });
  map.set("ab", 1);
  map.set("cd", 2);
  map.set("ef", 3);
  expect(map.get("ab")).toBeUndefined();
  expect(map.get("cd")).toBe(2);
  expect(map.get("ef")).toBe(3);
});

test("one key larger than the whole budget stays", () => {
  const map = createRecencyMap<number>({ maxEntries: 10, maxKeyCharacters: 1 });
  map.set("abc", 1);
  expect(map.get("abc")).toBe(1);
});

test("clear drops every entry and the characters it counted", () => {
  const map = createRecencyMap<number>({ maxEntries: 10, maxKeyCharacters: 6 });
  map.set("ab", 1);
  map.set("cd", 2);
  map.clear();
  map.set("ef", 3);
  map.set("gh", 4);
  expect(map.get("ab")).toBeUndefined();
  expect(map.get("ef")).toBe(3);
  expect(map.get("gh")).toBe(4);
});
