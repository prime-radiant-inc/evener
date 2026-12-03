import { expect, test } from "vitest";
import type { NavigationManifest, NavigationSessionSummary } from "../../types.gen";
import { normalizedGraphFromSnapshot } from "./codec";
import {
  quotaWaitRemainingMs,
  quotaWaitState,
  selectDisplaySources,
  selectProjectPage,
  selectProjectResource,
  selectSectionCanDemand,
  selectSectionRemaining,
  selectSources,
  subagentTallyToShow,
} from "./selectors";
import type { NavigationStoreState } from "./store";
import { isSettledGone, keyID, navigationViewScope, type ResourceKey, type ResourceState } from "./types";

test.each([
  [
    { kind: "project_page", projectKey: "项目/a|b", tier: "recent", offset: 2, limit: 7 },
    "nav3/project_page///6aG555uuL2F8Yg/cmVjZW50/2/7",
  ],
  [{ kind: "location", ref: "源/α:β|?" }, "nav3/location/5rqQL86xOs6yfD8////0/0"],
  [
    { kind: "pin_section", sectionId: "pins/研发|?", offset: 3, limit: 11 },
    "nav3/pin_section//cGlucy_noJTlj5F8Pw///3/11",
  ],
  [{ kind: "section", section: "live", offset: 4, limit: 0 }, "nav3/live/////4/50"],
  [
    { kind: "project_page", projectKey: "project", tier: "current", offset: 5, limit: 51 },
    "nav3/project_page///cHJvamVjdA/Y3VycmVudA/5/50",
  ],
  [{ kind: "pin_catalog", offset: 6, limit: 0 }, "nav3/pin_catalog/////6/100"],
  [{ kind: "catalog", catalog: "projects", offset: 7, limit: 101 }, "nav3/projects/////7/100"],
  [
    { kind: "project", projectKey: "no-project", catalog: "test_runs" },
    "nav3/project///bm8tcHJvamVjdA//0/0/catalog/test_runs",
  ],
  [
    {
      kind: "project_page",
      projectKey: "no-project",
      catalog: "archived_projects",
      tier: "current",
      offset: 1,
      limit: 2,
    },
    "nav3/project_page///bm8tcHJvamVjdA/Y3VycmVudA/1/2/catalog/archived_projects",
  ],
  [{ kind: "project", projectKey: "p", sortKey: "lastActivity" }, "nav3/project///cA//0/0/sort/lastActivity"],
  [
    { kind: "project_page", projectKey: "p", tier: "current", offset: 0, limit: 50, sortKey: "lastActivity" },
    "nav3/project_page///cA/Y3VycmVudA/0/50/sort/lastActivity",
  ],
] as const)("navigation view scope matches Go parity vector %#", (key, expected) => {
  expect(navigationViewScope(key as ResourceKey)).toBe(expected);
});

// A project read under the recent-activity order is its own resource: the
// selector for that order finds it and the default order's selector does not,
// so a page read under one order never answers the other.
test("project selectors address the order they were asked for", () => {
  const projectKey = { kind: "project", projectKey: "p", sortKey: "lastActivity" } as const;
  const pageKey = {
    kind: "project_page",
    projectKey: "p",
    tier: "current",
    offset: 0,
    limit: 50,
    sortKey: "lastActivity",
  } as const;
  const state = {
    resources: new Map<string, { key: ResourceKey }>([
      [keyID(projectKey), { key: projectKey }],
      [keyID(pageKey), { key: pageKey }],
    ]),
  } as unknown as NavigationStoreState;
  expect(selectProjectResource("p", "lastActivity")(state)?.key).toEqual(projectKey);
  expect(selectProjectResource("p")(state)).toBeUndefined();
  expect(selectProjectPage("p", "current", 0, 50, "lastActivity")(state)?.key).toEqual(pageKey);
  expect(selectProjectPage("p", "current")(state)).toBeUndefined();
});

// The tri-state view the pane's quota line reads: a recorded instant is one
// wait, counting while it is ahead and pending once it has passed — null
// only when no instant is recorded at all, so a wait the daemon still holds
// past its reset never disappears for lack of a countdown. The countdown view
// above stays as the row's countdown-only rule.
test("quotaWaitState splits a wait's countdown from its pending past-reset half", () => {
  const now = Date.parse("2026-11-07T12:00:00Z");
  expect(quotaWaitState("2026-11-07T14:30:00Z", now)).toEqual({ phase: "counting", remainingMs: 150 * 60_000 });
  // The instant itself reads pending: the call cannot resume in the past.
  expect(quotaWaitState("2026-11-07T12:00:00Z", now)).toEqual({ phase: "pending" });
  expect(quotaWaitState("2026-11-07T11:00:00Z", now)).toEqual({ phase: "pending" });
  expect(quotaWaitState(undefined, now)).toBeNull();
});

const key = { kind: "section", section: "live", offset: 0, limit: 50 } as const;

function tombstone(stale: boolean): ResourceState {
  return {
    key,
    data: null,
    loadedRevision: 2,
    targetRevision: null,
    forceToken: 0,
    etag: '"gone"',
    loading: false,
    stale,
    error: null,
    generationID: stale ? "generation_next" : "generation_test",
    normalized: {
      key,
      graph: normalizedGraphFromSnapshot({ metadata: {}, entities: [], containers: [] }),
      version: { generationId: "generation_test", revision: 2, etag: '"gone"' },
      presence: "gone",
    },
  };
}

test("a settled gone tombstone counts, a stale retained one does not", () => {
  expect(isSettledGone(tombstone(false))).toBe(true);
  expect(isSettledGone(tombstone(true))).toBe(false);
  expect(isSettledGone(undefined)).toBe(false);
  expect(isSettledGone(null)).toBe(false);
});

// selectSources feeds the host picker and the spawn form's launch target, so a
// retained snapshot must not be read as a launchable host list: on an
// invalidation or reconnect the resource keeps its previous data while
// loading/stale - and that data can list a host the fresh manifest has since
// removed or taken offline. Only a settled manifest may expose sources.
const manifestData: NavigationManifest = {
  generation_id: "generation_test",
  revision: 1,
  sources: [
    { id: "local", label: "Local", kind: "local", online: true },
    { id: "buildbox", label: "buildbox", kind: "ssh", online: true },
  ],
  attentionSummary: { needsYou: 0, error: 0, working: 0 },
  sections: { live: { count: 0 }, needs_you: { count: 0 }, pin_sections: { count: 0 } },
  catalogs: { projects: { count: 0 }, archived_projects: { count: 0 }, test_runs: { count: 0 } },
};
function manifestResource(
  overrides: Partial<ResourceState<NavigationManifest>> = {},
): ResourceState<NavigationManifest> {
  return {
    key: { kind: "manifest" },
    data: manifestData,
    loadedRevision: 1,
    targetRevision: null,
    forceToken: 0,
    etag: '"test"',
    loading: false,
    stale: false,
    error: null,
    generationID: "generation_test",
    ...overrides,
  };
}
const sourcesOf = (manifest: ResourceState<NavigationManifest> | null) =>
  selectSources({ manifest } as unknown as Parameters<typeof selectSources>[0]);

test("selectSources exposes a settled manifest's sources and withholds an unsettled one", () => {
  expect(sourcesOf(manifestResource()).map((source) => source.id)).toEqual(["local", "buildbox"]);
  // A retained snapshot with no settled authority exposes nothing: loading,
  // stale (invalidation/reconnect), and errored all read as no sources.
  for (const overrides of [{ loading: true }, { stale: true }, { error: new Error("read failed") }]) {
    expect(sourcesOf(manifestResource(overrides))).toEqual([]);
  }
  expect(sourcesOf(null)).toEqual([]);
});

test("selectSources returns the same empty snapshot whenever it withholds sources", () => {
  // useSyncExternalStore compares snapshots by identity, so every withheld
  // state must share one stable array rather than allocate a fresh one.
  const withheld = sourcesOf(manifestResource({ stale: true }));
  expect(sourcesOf(manifestResource({ loading: true }))).toBe(withheld);
  expect(sourcesOf(manifestResource({ error: new Error("read failed") }))).toBe(withheld);
  expect(sourcesOf(null)).toBe(withheld);
});

// ...and the DISPLAY view beside it, which answers the other question: what does
// the reader's screen already know about the hosts? Withholding the retained
// snapshot there hid the host picker and flipped every remote row's offline
// badge to ONLINE for the length of the refresh (round nine).
const displaySourcesOf = (manifest: ResourceState<NavigationManifest> | null) =>
  selectDisplaySources({ manifest } as unknown as Parameters<typeof selectDisplaySources>[0]);

test("selectDisplaySources keeps the last-known sources while the manifest is unsettled", () => {
  for (const overrides of [{ loading: true }, { stale: true }, { error: new Error("read failed") }]) {
    expect(displaySourcesOf(manifestResource(overrides)).map((source) => source.id)).toEqual(["local", "buildbox"]);
  }
  // Nothing has ever been read: there is no last-known reading to display.
  expect(displaySourcesOf(manifestResource({ data: null }))).toEqual([]);
  expect(displaySourcesOf(null)).toEqual([]);
});

test("selectDisplaySources hands back the store's own array, so snapshots stay identical", () => {
  // Same useSyncExternalStore contract as selectSources: a fresh array (or a
  // fresh copy) on every read would re-render the store's subscribers forever.
  expect(displaySourcesOf(manifestResource())).toBe(manifestData.sources);
  const retained = displaySourcesOf(manifestResource({ stale: true }));
  expect(displaySourcesOf(manifestResource({ loading: true }))).toBe(retained);
});

test("the two views differ exactly where settledness does", () => {
  // A settled manifest: launch decisions and display agree.
  const settled = manifestResource();
  expect(displaySourcesOf(settled)).toBe(sourcesOf(settled));
  // Unsettled: only the display read keeps describing the hosts.
  const stale = manifestResource({ stale: true });
  expect(sourcesOf(stale)).toEqual([]);
  expect(displaySourcesOf(stale).map((source) => source.id)).toEqual(["local", "buildbox"]);
});

// D6: only a live root shows its subagent tally, and only when something in it
// is worth a glance. Done subagents are history, so a tally of all done shows
// nothing.
test("subagentTallyToShow shows a live root's running and failed counts and hides the rest", () => {
  const row = (overrides: Partial<NavigationSessionSummary>): NavigationSessionSummary => ({
    ref: "local:s",
    host_id: "local",
    session_id: "s",
    title: "t",
    project: "p",
    state: "active",
    kind: "session",
    live: true,
    children: [],
    ...overrides,
  });
  expect(subagentTallyToShow(row({ subagents: { running: 3, failed: 1, done: 5 } }))).toEqual({
    running: 3,
    failed: 1,
  });
  expect(subagentTallyToShow(row({ subagents: { running: 0, failed: 2, done: 0 } }))).toEqual({
    running: 0,
    failed: 2,
  });
  expect(subagentTallyToShow(row({ subagents: { running: 0, failed: 0, done: 4 } }))).toBeNull();
  expect(subagentTallyToShow(row({}))).toBeNull();
  expect(subagentTallyToShow(row({ live: false, subagents: { running: 3, failed: 0, done: 0 } }))).toBeNull();
});

// A row whose model call waits out a usage limit says how long until it
// resumes, only while that time is still ahead: the call resumes then, and the
// row may refresh a little after it.
test("quotaWaitRemainingMs counts down to a waiting row's resume time and stops there", () => {
  const now = Date.parse("2026-11-07T12:00:00Z");
  const row = (failure: NavigationSessionSummary["failure"]): NavigationSessionSummary => ({
    ref: "local:s",
    host_id: "local",
    session_id: "s",
    title: "t",
    project: "p",
    state: "active",
    kind: "session",
    live: true,
    children: [],
    failure,
  });
  const quota = { title: "Usage limit reached", cause_kind: "provider", status: 429 };
  expect(quotaWaitRemainingMs(row({ ...quota, resumes_at: "2026-11-07T14:30:00Z" }), now)).toBe(150 * 60_000);
  expect(quotaWaitRemainingMs(row({ ...quota, resumes_at: "2026-11-07T12:00:00Z" }), now)).toBeNull();
  expect(quotaWaitRemainingMs(row({ ...quota, resumes_at: "2026-11-07T11:00:00Z" }), now)).toBeNull();
  expect(quotaWaitRemainingMs(row(quota), now)).toBeNull();
  expect(quotaWaitRemainingMs(row(undefined), now)).toBeNull();
});

// selectSectionCanDemand is the one rule every navigation surface asks before
// spending a page read: a settled page owns completion, remaining rows keep
// demand, a failed page keeps demand, and the manifest count decides only
// while no page has settled.
function sectionPage(
  section: "live" | "needs_you",
  options: { remaining?: number; rows?: string[] } & Partial<ResourceState> = {},
): ResourceState {
  const { remaining = 0, rows = [], ...overrides } = options;
  return {
    key: { kind: "section", section, offset: 0, limit: 50 },
    data: { sessions: rows.map((ref) => ({ ref })), remaining },
    loadedRevision: 1,
    targetRevision: null,
    forceToken: 0,
    etag: '"page"',
    loading: false,
    stale: false,
    error: null,
    generationID: "generation_test",
    ...overrides,
  };
}

function demandState(
  pages: ResourceState[],
  manifest: ResourceState<NavigationManifest> | null,
  visible: "all" | "none" = "all",
): NavigationStoreState {
  return {
    resources: new Map(pages.map((page) => [keyID(page.key), page])),
    visibleResourceKeys: new Set(visible === "all" ? pages.map((page) => keyID(page.key)) : []),
    manifest,
  } as unknown as NavigationStoreState;
}

function manifestWithCount(section: "live" | "needs_you", count: number): ResourceState<NavigationManifest> {
  const sections = { ...manifestData.sections, [section]: { count } };
  return manifestResource({ data: { ...manifestData, sections } });
}

test("selectSectionCanDemand demands before a manifest reports any count", () => {
  for (const section of ["live", "needs_you"] as const) {
    expect(selectSectionCanDemand(section, demandState([], null))).toBe(true);
  }
});

test("a settled page with no remaining rows owns completion despite a larger manifest count", () => {
  for (const section of ["live", "needs_you"] as const) {
    const state = demandState([sectionPage(section, { rows: ["a", "b"] })], manifestWithCount(section, 9));
    expect(selectSectionRemaining(section, state)).toBe(0);
    expect(selectSectionCanDemand(section, state)).toBe(false);
  }
});

test("a page that reports remaining rows may demand another page", () => {
  for (const section of ["live", "needs_you"] as const) {
    const state = demandState([sectionPage(section, { rows: ["a"], remaining: 1 })], manifestWithCount(section, 0));
    expect(selectSectionCanDemand(section, state)).toBe(true);
  }
});

// A page that answered with no data is a settled tombstone: the section has
// nothing more to fetch, so a stale-high manifest count must not keep demand
// alive.
test("a settled page with no data owns completion", () => {
  for (const section of ["live", "needs_you"] as const) {
    const state = demandState([sectionPage(section, { data: null })], manifestWithCount(section, 3));
    expect(selectSectionCanDemand(section, state)).toBe(false);
  }
});

test("a failed page keeps demand even when no rows remain", () => {
  for (const section of ["live", "needs_you"] as const) {
    const state = demandState(
      [sectionPage(section, { data: null, error: new Error("read failed") })],
      manifestWithCount(section, 0),
    );
    expect(selectSectionCanDemand(section, state)).toBe(true);
  }
});

test("an unsettled page falls back to the manifest count against the loaded rows", () => {
  for (const section of ["live", "needs_you"] as const) {
    const retrying = sectionPage(section, { rows: ["a"], loading: true });
    expect(selectSectionCanDemand(section, demandState([retrying], manifestWithCount(section, 2)))).toBe(true);
    expect(selectSectionCanDemand(section, demandState([retrying], manifestWithCount(section, 1)))).toBe(false);
    const empty = sectionPage(section, { data: null, loading: true });
    expect(selectSectionCanDemand(section, demandState([empty], manifestWithCount(section, 1)))).toBe(true);
  }
});

test("a settled page the reader cannot see does not own completion", () => {
  // Only live pages load without visibility (the background lease); a needs_you
  // page is always registered as the reader's, so the hidden case is live's.
  const state = demandState([sectionPage("live", { rows: ["a"] })], manifestWithCount("live", 4), "none");
  expect(selectSectionCanDemand("live", state)).toBe(true);
});
