import type { SessionActivityContext } from "@evener/appwire-client";
import { expect, test } from "vitest";
import { activityContext } from "../../stores/sessionActivityTestUtils";
import {
  type CascadeScope,
  deriveCascadePath,
  drillZoomIntent,
  firstReadableIndex,
  parseZoomParams,
  phoneScopes,
  popZoomIntent,
  renderedScopes,
  type SessionZoomParams,
} from "./intent";

const child: SessionZoomParams = {
  ref: "child",
  source: { type: "session", params: { ref: "root" } },
  edges: [{ ownerRef: "root", childRef: "child", delegateId: "d1" }],
};
const deep: SessionZoomParams = {
  ...child,
  ref: "grandchild",
  edges: [...child.edges, { ownerRef: "child", childRef: "grandchild", delegateId: "d2" }],
};

function context(overrides: Partial<SessionActivityContext> = {}): SessionActivityContext {
  return { ...activityContext("grandchild"), sessionId: "grandchild-id", rootRef: "root", ...overrides };
}

function scopes(refs: string[]): CascadeScope[] {
  return refs.map((requestedRef) => ({ requestedRef, title: requestedRef }));
}

test("a live origin parent renders nowhere readable: only the leaf stays readable", () => {
  expect(firstReadableIndex(scopes(["root", "child"]), "root")).toBe(1);
});

test("a deeper drill keeps two readable columns above the removed origin", () => {
  expect(firstReadableIndex(scopes(["root", "child", "grandchild"]), "root")).toBe(1);
});

test("any live origin renders unreadable as the immediate parent, not only the root", () => {
  expect(firstReadableIndex(scopes(["root", "child", "grandchild"]), "child")).toBe(2);
});

test("a cascade without a live origin keeps the readable parent column", () => {
  expect(firstReadableIndex(scopes(["root", "child"]), null)).toBe(0);
});

test("a live origin scope never renders, readable or spine", () => {
  // A cascade whose only scope is the live origin would render an empty
  // track; popAgentCascade refuses that pop, so the shape stays unreachable.
  expect(firstReadableIndex(scopes(["root"]), "root")).toBe(0);
  expect(renderedScopes(scopes(["root"]), "root")).toEqual([]);
});

test("opening from a nested session excludes the origin and all its ancestors", () => {
  expect(renderedScopes(scopes(["root", "child"]), "root")).toEqual(scopes(["child"]));
  expect(renderedScopes(scopes(["root", "child", "grandchild"]), "root")).toEqual(scopes(["child", "grandchild"]));
  expect(renderedScopes(scopes(["owner", "child", "grandchild"]), "child")).toEqual(scopes(["grandchild"]));
});

test("the phone renders the selected leaf alone", () => {
  const path = scopes(["root", "child", "grandchild"]);
  expect(phoneScopes(path, renderedScopes(path, null))).toEqual(scopes(["grandchild"]));
});

test("the phone keeps only the Return path when the removed origin is the leaf", () => {
  // An origin replacement can pop the selection onto the never-rendering
  // origin, leaving the nearest ancestor as the last rendered column: the
  // phone must not show that non-leaf column under the leaf's title.
  const path = scopes(["root", "child"]);
  expect(phoneScopes(path, renderedScopes(path, "child"))).toEqual([]);
  expect(phoneScopes(scopes(["root"]), renderedScopes(scopes(["root"]), "root"))).toEqual([]);
});

test("a detached accordion excludes the root but keeps an unresolved leaf", () => {
  expect(renderedScopes(scopes(["root", "child"]), null)).toEqual(scopes(["child"]));
  expect(renderedScopes(scopes(["root", "child"]), "unrelated")).toEqual(scopes(["child"]));
  expect(renderedScopes(scopes(["leaf"]), null)).toEqual(scopes(["leaf"]));
});

test("valid intent retains only requested bindings and exact conversation return params", () => {
  expect(parseZoomParams(deep)).toEqual(deep);
  // A legacy source naming the read-only transcript reads as the session it
  // always was: parentRef left the schema with that surface, so parsing keeps
  // only the conversation ref, whatever parentRef carried.
  const legacy = { ...child, source: { type: "transcript", params: { ref: "root", parentRef: "previous" } } };
  expect(parseZoomParams(legacy)).toEqual(child);
  const junkParent = { ...child, source: { type: "transcript", params: { ref: "root", parentRef: 42 } } };
  expect(parseZoomParams(junkParent)).toEqual(child);
});

test("separated inspection retains its locator and owns the conversation source", () => {
  const parsed = parseZoomParams({
    ref: "child",
    source: { type: "session", params: { ref: "root" } },
    edges: [{ ownerRef: "root", childRef: "child", delegateId: "d1" }],
    inspection: { origin: { paneId: "original-root", type: "session", ref: "root" } },
  });
  expect(parsed).toEqual({
    ref: "child",
    source: { type: "session", params: { ref: "root" } },
    edges: [{ ownerRef: "root", childRef: "child", delegateId: "d1" }],
    inspection: { origin: { paneId: "original-root", type: "session", ref: "root" } },
  });
});

test.each([
  undefined,
  null,
  false,
  {},
  { origin: {} },
  { origin: { paneId: "", type: "session", ref: "root" } },
  { origin: { paneId: "  ", type: "session", ref: "root" } },
  { origin: { paneId: "original-root", type: "session", ref: "job:output" } },
  { origin: { paneId: "original-root", type: "sessionZoom", ref: "root" } },
  { origin: { paneId: "original-root", type: "session", ref: "unrelated" } },
])("separated inspection preserves readable intent with an unusable locator, case %#", (inspection) => {
  expect(parseZoomParams({ ...child, inspection })).toEqual({
    ref: "child",
    source: { type: "session", params: { ref: "root" } },
    edges: [{ ownerRef: "root", childRef: "child", delegateId: "d1" }],
    inspection: { origin: null },
  });
});

test("separated inspection retains its conversation source and locator through drill and pop", () => {
  const parsed = parseZoomParams({
    ref: "child",
    source: { type: "transcript", params: { ref: "root", parentRef: "previous" } },
    edges: [{ ownerRef: "root", childRef: "child", delegateId: "d1" }],
    inspection: { origin: { paneId: "original-root", type: "transcript", ref: "root" } },
  });
  if (!parsed) throw new Error("Expected readable separated inspection");
  const drilled = drillZoomIntent(parsed, { ownerRef: "child", childRef: "grandchild", delegateId: "d2" });
  expect(drilled).toEqual({
    ref: "grandchild",
    source: { type: "session", params: { ref: "root" } },
    edges: [
      { ownerRef: "root", childRef: "child", delegateId: "d1" },
      { ownerRef: "child", childRef: "grandchild", delegateId: "d2" },
    ],
    inspection: { origin: { paneId: "original-root", type: "session", ref: "root" } },
  });
  expect(popZoomIntent(drilled, "root", deriveCascadePath(drilled, null))).toEqual({
    ref: "root",
    source: { type: "session", params: { ref: "root" } },
    edges: [],
    inspection: { origin: { paneId: "original-root", type: "session", ref: "root" } },
  });
});

test.each([
  null,
  {},
  { ref: "job:output" },
  { ...child, ref: "" },
  { ...child, ref: "  " },
  { ...child, ref: 42 },
  { ...child, source: null },
  { ...child, source: { type: "sessionZoom", params: { ref: "root" } } },
  { ...child, source: { type: "session", params: { ref: "job:output" } } },
  { ...child, source: { type: "session", params: { ref: false } } },
])("invalid base intent is rejected locally, case %#", (value) => {
  expect(parseZoomParams(value)).toBeNull();
});

test.each([
  null,
  {},
  [null],
  [{ ownerRef: "root", childRef: "child", delegateId: 1 }],
  [{ ownerRef: "root", childRef: "job:output", delegateId: "d1" }],
  [...child.edges, { ownerRef: "unrelated", childRef: "grandchild", delegateId: "d2" }],
  [...child.edges, { ownerRef: "child", childRef: "root", delegateId: "d2" }],
  [...child.edges, ...child.edges],
  [{ ownerRef: "root", childRef: "other", delegateId: "d1" }],
])("malformed edge segments preserve usable leaf and source, case %#", (edges) => {
  expect(parseZoomParams({ ...child, edges })).toEqual({ ...child, edges: [] });
});

test("unknown ancestry displays only the contiguous clicked segment and does not certify a root", () => {
  const expected = {
    ancestryKnown: false,
    scopes: [
      { requestedRef: "root", title: "root" },
      { requestedRef: "child", title: "child" },
      { requestedRef: "grandchild", title: "grandchild" },
    ],
  };
  expect(deriveCascadePath(deep, null)).toEqual(expected);
  expect(
    deriveCascadePath(
      deep,
      context({ ancestryKnown: false, ancestors: [{ ref: "unproven", sessionId: "x", title: "X" }] }),
    ),
  ).toEqual(expected);
});

test("authoritative ancestry overrides stale clicked presentation without adding unrelated source scopes", () => {
  const authority = context({
    rootRef: "actual-root",
    ancestors: [
      { ref: "actual-root", sessionId: "actual-root-id", title: "Actual root" },
      {
        ref: "actual-parent",
        sessionId: "actual-parent-id",
        delegateId: "actual-parent-delegate",
        title: "Actual parent",
      },
    ],
    delegateId: "actual-leaf-delegate",
  });
  expect(deriveCascadePath(deep, authority)).toEqual({
    ancestryKnown: true,
    scopes: [
      { requestedRef: "actual-root", sessionId: "actual-root-id", title: "Actual root" },
      { requestedRef: "actual-parent", sessionId: "actual-parent-id", title: "Actual parent" },
      { requestedRef: "grandchild", sessionId: "grandchild-id", title: "grandchild" },
    ],
  });
});

test("authoritative path keeps a requested owner alias when the clicked delegation proves its position", () => {
  const aliased: SessionZoomParams = {
    ...child,
    source: { type: "session", params: { ref: "root-alias" } },
    edges: [{ ownerRef: "root-alias", childRef: "child", delegateId: "d1" }],
  };
  const authority = context({
    ref: "canonical-child",
    sessionId: "child-id",
    delegateId: "d1",
    ancestors: [{ ref: "canonical-root", sessionId: "root-id", title: "Root" }],
  });
  expect(deriveCascadePath(aliased, authority)).toEqual({
    ancestryKnown: true,
    scopes: [
      { requestedRef: "root-alias", sessionId: "root-id", title: "Root" },
      { requestedRef: "child", sessionId: "child-id", title: "child" },
    ],
  });
});

test("root authority is distinguishable from an unavailable or mismatched context", () => {
  const root = { ...child, ref: "root", edges: [] };
  expect(deriveCascadePath(root, { ...activityContext("root"), sessionId: "root-id" })).toEqual({
    ancestryKnown: true,
    scopes: [{ requestedRef: "root", sessionId: "root-id", title: "root" }],
  });
  expect(deriveCascadePath(root, null)).toEqual({
    ancestryKnown: false,
    scopes: [{ requestedRef: "root", title: "root" }],
  });
});

test("deeper drill extends the accepted segment and an ancestor sibling replaces the old suffix", () => {
  expect(
    drillZoomIntent(child, deep.edges[1] ?? { ownerRef: "child", childRef: "grandchild", delegateId: "d2" }),
  ).toEqual(deep);
  expect(drillZoomIntent(deep, { ownerRef: "root", childRef: "sibling", delegateId: "d3" })).toEqual({
    ...child,
    ref: "sibling",
    edges: [{ ownerRef: "root", childRef: "sibling", delegateId: "d3" }],
  });
});

test("pop trims the selected branch and keeps the source return binding unchanged", () => {
  const path = deriveCascadePath(deep, null);
  expect(popZoomIntent(deep, "child", path)).toEqual(child);
  expect(popZoomIntent(deep, "root", path)).toEqual({ ...child, ref: "root", edges: [] });
  expect(popZoomIntent(deep, "unrelated", path)).toBe(deep);
});

test("pop can select an authoritative ancestor absent from the clicked segment", () => {
  const path = {
    ancestryKnown: true,
    scopes: [
      { requestedRef: "earlier-root", sessionId: "earlier-id", title: "Earlier" },
      { requestedRef: "child", sessionId: "child-id", title: "Child" },
      { requestedRef: "grandchild", sessionId: "grandchild-id", title: "Grandchild" },
    ],
  };
  expect(popZoomIntent(deep, "earlier-root", path)).toEqual({ ...deep, ref: "earlier-root", edges: [] });
});

test("loading the full ancestry keeps the same columns after a nested launch", () => {
  const visible = scopes(["regression", "boundary", "validation"]);
  const initial = [...scopes(["review"]), ...visible];
  expect(renderedScopes(initial, "review")).toEqual(visible);
  expect(renderedScopes([...scopes(["root"]), ...initial], "review")).toEqual(visible);
  expect(renderedScopes([...scopes(["root"]), ...initial], "boundary")).toEqual(scopes(["validation"]));
});
