import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import { installLocalStorage, MemoryStorage } from "../storageTestUtils";
import {
  keepRecentEntries,
  parseStorageJSON,
  readStorageJSON,
  readStorageRaw,
  removeStorageRaw,
  writeStorageJSON,
  writeStorageRaw,
} from "./localStoragePort";

beforeEach(() => {
  installLocalStorage(new MemoryStorage());
});

// The throwing-storage spies below patch MemoryStorage.prototype, which
// outlives any one instance; restore them or every later read throws too.
afterEach(() => {
  vi.restoreAllMocks();
});

describe("readStorageRaw / writeStorageRaw / removeStorageRaw", () => {
  test("round-trips a raw string under the caller's own key", () => {
    expect(readStorageRaw("caller.owns.key")).toBeNull();
    writeStorageRaw("caller.owns.key", "plain text");
    expect(readStorageRaw("caller.owns.key")).toBe("plain text");
    removeStorageRaw("caller.owns.key");
    expect(readStorageRaw("caller.owns.key")).toBeNull();
  });

  test("storage that throws reads as null, and writes and removes never throw", () => {
    vi.spyOn(MemoryStorage.prototype, "getItem").mockImplementation(() => {
      throw new Error("SecurityError");
    });
    expect(readStorageRaw("k")).toBeNull();
    vi.spyOn(MemoryStorage.prototype, "setItem").mockImplementation(() => {
      throw new Error("QuotaExceededError");
    });
    expect(() => writeStorageRaw("k", "v")).not.toThrow();
    vi.spyOn(MemoryStorage.prototype, "removeItem").mockImplementation(() => {
      throw new Error("SecurityError");
    });
    expect(() => removeStorageRaw("k")).not.toThrow();
  });
});

describe("parseStorageJSON", () => {
  test("parses valid JSON and distinguishes a stored null from an absent key", () => {
    expect(parseStorageJSON('{"a":1}')).toEqual({ a: 1 });
    expect(parseStorageJSON("null")).toBeNull(); // a stored JSON null: the key is present
    expect(parseStorageJSON(null)).toBeUndefined(); // absent key
  });

  test("malformed text parses as undefined rather than throwing", () => {
    expect(parseStorageJSON("{not json")).toBeUndefined();
  });
});

describe("readStorageJSON", () => {
  test("reads stored JSON and yields undefined for absent or malformed values", () => {
    expect(readStorageJSON("k")).toBeUndefined();
    writeStorageRaw("k", '{"b":[1,2]}');
    expect(readStorageJSON("k")).toEqual({ b: [1, 2] });
    writeStorageRaw("k", "not json at all");
    expect(readStorageJSON("k")).toBeUndefined();
  });

  test("unavailable storage reads as undefined rather than throwing", () => {
    vi.spyOn(MemoryStorage.prototype, "getItem").mockImplementation(() => {
      throw new Error("SecurityError");
    });
    expect(readStorageJSON("k")).toBeUndefined();
  });
});

describe("writeStorageJSON", () => {
  test("encodes, stores, and returns the encoded string for a caller that caches it", () => {
    const encoded = writeStorageJSON("k", { a: 1 });
    expect(typeof encoded).toBe("string");
    expect(readStorageRaw("k")).toBe(encoded);
    expect(JSON.parse(encoded ?? "")).toEqual({ a: 1 });
  });

  test("a write the storage refuses yields null instead of throwing", () => {
    vi.spyOn(MemoryStorage.prototype, "setItem").mockImplementation(() => {
      throw new Error("QuotaExceededError");
    });
    expect(writeStorageJSON("k", { a: 1 })).toBeNull();
  });

  test("a value JSON cannot encode yields null", () => {
    const cycle: { self?: unknown } = {};
    cycle.self = cycle;
    expect(writeStorageJSON("k", cycle)).toBeNull();
  });
});

describe("keepRecentEntries", () => {
  test("keeps every entry when at or under the limit, in insertion order", () => {
    const entries: [string, boolean][] = [
      ["a", true],
      ["b", false],
    ];
    expect(keepRecentEntries(entries, 5)).toEqual(entries);
    expect(keepRecentEntries(entries, 2)).toEqual(entries);
  });

  test("over the limit keeps the most recently inserted tail", () => {
    const entries: [string, boolean][] = [
      ["old", true],
      ["mid", false],
      ["new", true],
    ];
    expect(keepRecentEntries(entries, 2)).toEqual([
      ["mid", false],
      ["new", true],
    ]);
  });

  test("a limit of zero keeps nothing", () => {
    expect(
      keepRecentEntries(
        [
          ["a", true],
          ["b", false],
        ],
        0,
      ),
    ).toEqual([]);
  });
});
