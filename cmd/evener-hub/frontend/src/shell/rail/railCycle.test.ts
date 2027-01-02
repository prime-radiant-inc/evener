// @vitest-environment jsdom

import { afterEach, describe, expect, test } from "vitest";
import "../../panes/session";
import { openAttentionSession } from "../attentionHistory";
import { sessionSummary } from "../needsYouTestUtils";
import { resetWorkspaceStoreForTests, workspaceStore } from "../workspace";
import { adjacentLiveSessionRef } from "./liveSessionCycle";
import { needsYouRefs, nextNeedsYouRef } from "./needsYouCycle";

afterEach(() => {
  window.history.pushState({}, "", "/");
  window.history.replaceState({}, "", "/");
  resetWorkspaceStoreForTests();
});

const awaitingRow = (ref: string) => sessionSummary({ ref, session_id: ref, title: ref, state: "awaiting" });

describe("liveSessionCycle", () => {
  test("next advances in list order and wraps from the last to the first", () => {
    expect(adjacentLiveSessionRef(["a", "b", "c"], "a", "next")).toBe("b");
    expect(adjacentLiveSessionRef(["a", "b", "c"], "b", "next")).toBe("c");
    expect(adjacentLiveSessionRef(["a", "b", "c"], "c", "next")).toBe("a");
  });

  test("previous steps backward and wraps from the first to the last", () => {
    expect(adjacentLiveSessionRef(["a", "b", "c"], "c", "previous")).toBe("b");
    expect(adjacentLiveSessionRef(["a", "b", "c"], "b", "previous")).toBe("a");
    expect(adjacentLiveSessionRef(["a", "b", "c"], "a", "previous")).toBe("c");
  });

  test("next lands on the first and previous on the last without a matching current", () => {
    expect(adjacentLiveSessionRef(["a", "b", "c"], null, "next")).toBe("a");
    expect(adjacentLiveSessionRef(["a", "b", "c"], "missing", "next")).toBe("a");
    expect(adjacentLiveSessionRef(["a", "b", "c"], null, "previous")).toBe("c");
    expect(adjacentLiveSessionRef(["a", "b", "c"], "missing", "previous")).toBe("c");
  });

  test("returns null for an empty live list", () => {
    expect(adjacentLiveSessionRef([], "a", "next")).toBeNull();
    expect(adjacentLiveSessionRef([], null, "previous")).toBeNull();
  });

  test("a single live session is a no-op, not a self-cycle", () => {
    // Cycling the one live session onto itself must return null so the shell
    // never issues a refocus that steals focus on a no-op press.
    expect(adjacentLiveSessionRef(["a"], "a", "next")).toBeNull();
    expect(adjacentLiveSessionRef(["a"], "a", "previous")).toBeNull();
  });
});

describe("needsYouCycle", () => {
  test("needsYouRefs preserves bounded server order", () => {
    expect(needsYouRefs([awaitingRow("local:a"), awaitingRow("local:b"), awaitingRow("local:c")])).toEqual([
      "local:a",
      "local:b",
      "local:c",
    ]);
  });

  test("needsYouRefs is empty before resources load", () => expect(needsYouRefs(null)).toEqual([]));

  test("nextNeedsYouRef advances and wraps", () => {
    expect(nextNeedsYouRef(["a", "b", "c"], "a")).toBe("b");
    expect(nextNeedsYouRef(["a", "b", "c"], "c")).toBe("a");
  });

  test("nextNeedsYouRef starts at first without a matching focus", () => {
    expect(nextNeedsYouRef(["a", "b", "c"], null)).toBe("a");
    expect(nextNeedsYouRef(["a", "b", "c"], "missing")).toBe("a");
  });

  test("nextNeedsYouRef returns null for an empty list", () => expect(nextNeedsYouRef([], "a")).toBeNull());

  test("nextNeedsYouRef excludes its only current session and duplicate rows", () => {
    expect(nextNeedsYouRef(["a"], "a")).toBeNull();
    expect(nextNeedsYouRef(["a", "b", "b", "c"], "b")).toBe("c");
  });

  test("openAttentionSession navigates to encoded session URL", () => {
    openAttentionSession("local:ny1");
    expect(window.location.pathname).toBe("/s/local%3Any1");
  });

  test("openAttentionSession records an attention step even for the current URL", () => {
    window.history.pushState({}, "", "/s/local%3Any1");
    workspaceStore.getState().openPane("session", { ref: "local:ny1" });
    const initialLength = window.history.length;
    let popped = false;
    window.addEventListener("popstate", () => (popped = true), { once: true });
    openAttentionSession("local:ny1");
    expect(window.history.length).toBe(initialLength + 1);
    expect((window.history.state as Record<string, unknown>).__evenerAttention).toMatchObject({
      generation: expect.any(String),
      id: expect.any(String),
    });
    expect(popped).toBe(true);
  });
});
