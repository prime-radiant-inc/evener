// @vitest-environment node
import { beforeEach, describe, expect, test, vi } from "vitest";
import { blocked, isBlocked } from "./blocked";
import { commandScore, fuzzyScore } from "./commandScore";
import { computeMode } from "./mode";
import {
  closePalette,
  openPalette,
  openPaletteFromTrigger,
  openSearchPalette,
  openSearchPaletteFromTrigger,
  paletteStore,
} from "./paletteController";

describe("blocked", () => {
  test("blocked builds the {paletteBlocked, message} sentinel", () => {
    expect(blocked("no active turn")).toEqual({ paletteBlocked: true, message: "no active turn" });
  });

  test("isBlocked recognizes only the sentinel shape", () => {
    expect(isBlocked(blocked("x"))).toBe(true);
    expect(isBlocked({ paletteBlocked: true, message: "x" })).toBe(true);
  });

  test("isBlocked rejects everything that is not the sentinel", () => {
    expect(isBlocked(undefined)).toBe(false);
    expect(isBlocked(null)).toBe(false);
    expect(isBlocked("blocked")).toBe(false);
    expect(isBlocked({})).toBe(false);
    expect(isBlocked({ paletteBlocked: false, message: "x" })).toBe(false);
    expect(isBlocked({ ok: true })).toBe(false);
  });
});

describe("computeMode", () => {
  test("a selected command forces command-args mode, regardless of the query text", () => {
    expect(computeMode({ query: "", hasSelectedCommand: true })).toBe("command-args");
    expect(computeMode({ query: "anything", hasSelectedCommand: true })).toBe("command-args");
    expect(computeMode({ query: "/model", hasSelectedCommand: true })).toBe("command-args");
  });

  test("a leading slash with no selected command is command-filter mode", () => {
    expect(computeMode({ query: "/", hasSelectedCommand: false })).toBe("command-filter");
    expect(computeMode({ query: "/mod", hasSelectedCommand: false })).toBe("command-filter");
  });

  test("anything else is search mode", () => {
    expect(computeMode({ query: "", hasSelectedCommand: false })).toBe("search");
    expect(computeMode({ query: "hello", hasSelectedCommand: false })).toBe("search");
    expect(computeMode({ query: "a/b", hasSelectedCommand: false })).toBe("search");
  });
});

describe("commandScore", () => {
  test("fuzzyScore is 0 for an empty needle", () => {
    expect(fuzzyScore("", "model")).toBe(0);
  });

  test("fuzzyScore returns -1 when the needle is not a subsequence", () => {
    expect(fuzzyScore("xyz", "model")).toBe(-1);
  });

  test("fuzzyScore rewards a word-boundary first char over a mid-word one", () => {
    // 'd' at index 0 of "drain": 10 base + 8 boundary + 4 streak - 0 gap = 22.
    expect(fuzzyScore("d", "drain")).toBe(22);
    // 'r' at index 1 of "drain": 10 base + 0 boundary + 0 streak - 1 gap = 9.
    expect(fuzzyScore("r", "drain")).toBe(9);
  });

  test("fuzzyScore accumulates the consecutive-character streak", () => {
    // m(22) + o(18) + d(22) = 62.
    expect(fuzzyScore("mod", "model")).toBe(62);
  });

  test("commandScore is 0 for an empty query", () => {
    expect(commandScore({ id: "model", title: "Switch model", keywords: [] }, "")).toBe(0);
  });

  test("commandScore prefers an exact substring worth 200 - matchIndex", () => {
    expect(commandScore({ id: "model", title: "Switch model", keywords: [] }, "model")).toBe(200);
    expect(commandScore({ id: "model", title: "Switch model", keywords: [] }, "odel")).toBe(199);
  });

  test("commandScore searches keywords, not just id and title", () => {
    expect(
      commandScore({ id: "help", title: "Show keyboard shortcuts", keywords: ["?", "keys", "shortcuts"] }, "keys"),
    ).toBe(200);
  });

  test("commandScore is negative when no field matches, so the command is excluded", () => {
    expect(commandScore({ id: "new", title: "New session", keywords: [] }, "zzz")).toBeLessThan(0);
  });
});

describe("paletteController", () => {
  beforeEach(() => {
    paletteStore.setState({ open: false, query: "", searchFirst: false });
  });

  test("openPalette opens the palette with an empty query by default", () => {
    openPalette();
    expect(paletteStore.getState().open).toBe(true);
    expect(paletteStore.getState().query).toBe("");
  });

  test("openPalette seeds the initial query (the leading-slash composer entry)", () => {
    openPalette("/");
    expect(paletteStore.getState().open).toBe(true);
    expect(paletteStore.getState().query).toBe("/");
  });

  test("closePalette closes the palette", () => {
    openPalette("/model");
    closePalette();
    expect(paletteStore.getState().open).toBe(false);
  });

  test("re-opening with no argument reseeds the query to empty", () => {
    openPalette("/model");
    closePalette();
    openPalette();
    expect(paletteStore.getState().query).toBe("");
  });

  test("openPaletteFromTrigger and openSearchPaletteFromTrigger focus an unfocused trigger with preventScroll before opening", () => {
    const focus = vi.fn();
    const trigger = { focus, ownerDocument: { activeElement: null } };
    openPaletteFromTrigger(trigger as unknown as HTMLElement);
    expect(focus).toHaveBeenCalledWith({ preventScroll: true });
    expect(paletteStore.getState()).toMatchObject({ open: true, query: "", searchFirst: false });

    focus.mockClear();
    openSearchPaletteFromTrigger(trigger as unknown as HTMLElement);
    expect(focus).toHaveBeenCalledWith({ preventScroll: true });
    expect(paletteStore.getState()).toMatchObject({ open: true, query: "", searchFirst: true });

    focus.mockClear();
    const activeTrigger = { focus, ownerDocument: { activeElement: null as unknown } };
    activeTrigger.ownerDocument.activeElement = activeTrigger;
    openSearchPaletteFromTrigger(activeTrigger as unknown as HTMLElement);
    expect(focus).not.toHaveBeenCalled();

    openSearchPalette("needle");
    expect(paletteStore.getState()).toMatchObject({ open: true, query: "needle", searchFirst: true });
    closePalette();
    expect(paletteStore.getState()).toMatchObject({ open: false, query: "", searchFirst: false });
  });
});
