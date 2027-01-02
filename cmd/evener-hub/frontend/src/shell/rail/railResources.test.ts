import type { NavigationReadParams } from "@evener/appwire-client";
import {
  decodeNavigationResponse,
  keyID,
  navigationParamsToResourceKey,
  type ResourceState,
  snapshotResource,
} from "@evener/appwire-client/state/navigation";
import { wireSnapshot } from "@evener/appwire-client/testing/navigation";
import { renderHook } from "@testing-library/react";
import { describe, expect, test, vi } from "vitest";
import { navigationStore } from "../../stores/navigation/store";
import { compareSessionsByOrder } from "../sessionOrder";
import { overrideLookup, type RailProject, type RailSession } from "./railNodes";
import {
  holdProjectRows,
  projectRootKeyID,
  projectRootOrder,
  projectWireSortKey,
  railResources,
} from "./railResources";
import { isConfirmedCrashedSession, isTopLevelSession } from "./sessionKind";
import { useProjectRootLoads } from "./useProjectRootLoads";

describe("nested session kinds", () => {
  test("names exactly the two kinds that are never top-level", () => {
    expect(isTopLevelSession({ kind: "subagent" })).toBe(false);
    expect(isTopLevelSession({ kind: "fork" })).toBe(false);
    expect(isTopLevelSession({ kind: "session" })).toBe(true);
  });
});

describe("isConfirmedCrashedSession", () => {
  test("recognizes an errored session with the crashed navigation cause", () => {
    expect(isConfirmedCrashedSession({ state: "errored", failure: { cause_kind: "crashed" } })).toBe(true);
  });

  test("does not treat ordinary errors or other states as confirmed crashes", () => {
    expect(isConfirmedCrashedSession({ state: "errored", failure: { cause_kind: "provider" } })).toBe(false);
    expect(isConfirmedCrashedSession({ state: "idle", failure: { cause_kind: "crashed" } })).toBe(false);
    expect(isConfirmedCrashedSession({ state: "errored" })).toBe(false);
  });
});

function row(overrides: Partial<RailSession>): RailSession {
  return {
    ref: "local:a",
    row_id: "navigation:local:a",
    host_id: "local",
    session_id: "a",
    title: "Session A",
    project: "Proj",
    state: "idle",
    kind: "session",
    live: true,
    children: [],
    ...overrides,
  };
}

function projectCatalog(count: number) {
  const resources = new Map<string, ResourceState>();
  function load(read: Omit<NavigationReadParams, "representationVersion">, data: unknown = {}) {
    const params = { ...read, representationVersion: 3 };
    const key = navigationParamsToResourceKey(params);
    const decoded = decodeNavigationResponse(key, undefined, wireSnapshot(params, data));
    if (decoded.status !== "snapshot") throw new Error(decoded.status);
    resources.set(keyID(key), {
      key,
      data,
      normalized: snapshotResource(key, decoded),
      loadedRevision: decoded.version.revision,
      targetRevision: null,
      generationID: decoded.version.generationId,
      etag: decoded.version.etag,
      forceToken: 0,
      loading: false,
      stale: false,
      error: null,
    });
  }
  const projects = Array.from({ length: count }, (_, i) => ({ key: `p${i}`, name: `p${i}` }));
  load({ resource: "catalog", catalog: "projects" }, { projects });
  for (const { key: projectKey } of projects) {
    load({ resource: "project", projectKey });
    load({ resource: "project_page", projectKey, tier: "current", offset: 1 });
  }
  return { state: { ...navigationStore.getState(), resources }, load };
}

test("the root loader consults only expanded, nonempty projects on a catalog refresh", () => {
  const { state, load } = projectCatalog(1);
  load(
    { resource: "catalog", catalog: "projects" },
    {
      projects: [
        { key: "p0", name: "p0", session_count: 1, default_expanded: true },
        { key: "p1", name: "p1", session_count: 1 },
        { key: "p2", name: "p2", session_count: 0, default_expanded: true },
      ],
    },
  );
  const resources = railResources(state);
  const previous = navigationStore.getState().resources;
  navigationStore.setState({ resources: state.resources });
  try {
    const reads = vi.spyOn(state.resources, "get");
    const { unmount } = renderHook(() => useProjectRootLoads(resources, "v3", overrideLookup(new Map()), "flat", ""));
    unmount();
    expect(reads.mock.calls).toEqual([[projectRootKeyID("p0", "")]]);
  } finally {
    navigationStore.setState({ resources: previous });
  }
});

test("bounds page and catalog key reads on a warm projection", () => {
  const n = 32;
  const { state } = projectCatalog(n);
  const first = railResources(state).projects;
  let pageReads = 0;
  for (const { key } of state.resources.values()) {
    if (key.kind !== "project_page") continue;
    const { projectKey } = key;
    Object.defineProperty(key, "projectKey", {
      get: () => {
        pageReads++;
        return projectKey;
      },
    });
  }
  let catalogReads = 0;
  for (const project of first) {
    const { key } = project;
    Object.defineProperty(project, "key", {
      get: () => {
        catalogReads++;
        return key;
      },
    });
  }
  const warm = railResources(state).projects;
  expect(warm).toHaveLength(n);
  warm.forEach((project, i) => {
    expect(project).toBe(first[i]);
    expect(project.nextOffsets?.current).toBe(1);
  });
  expect(pageReads).toBeLessThanOrEqual(8 * n);
  expect(catalogReads).toBeLessThanOrEqual(8 * n);
});

test("keeps the first summary per catalog and scopes unresolved folders' pages", () => {
  const { state, load } = projectCatalog(1);
  const folder = { key: "no-project", name: "folder" };
  const projects = [{ key: "p0", name: "p0", favorite: true }, folder];
  load({ resource: "catalog", catalog: "projects", offset: 1 }, { projects });
  load({ resource: "catalog", catalog: "archived_projects" }, { projects });
  for (const catalog of [undefined, "archived_projects"]) {
    const address = { projectKey: folder.key, catalog };
    load({ resource: "project", ...address });
    load({ resource: "project_page", ...address, tier: "current", offset: catalog ? 7 : 2 });
  }
  const rail = railResources(state);
  expect(rail.projects.map((project) => project.key)).toEqual(["p0", "no-project"]);
  expect(rail.projects[0]?.favorite).toBeUndefined();
  expect(rail.projects[1]?.nextOffsets?.current).toBe(2);
  expect(rail.archivedProjects.map((project) => project.key)).toEqual(["p0", "archived_projects:no-project"]);
  expect(rail.archivedProjects[1]?.nextOffsets?.current).toBe(7);
});

test("keeps coalesced project members on active and archived projections", () => {
  const { state, load } = projectCatalog(1);
  const members = [
    { key: "local-key", source: "local", working_dir: "/repo/local" },
    { key: "host-key", source: "host-a", working_dir: "/repo/host" },
  ];
  load({ resource: "catalog", catalog: "projects" }, { projects: [{ key: "p0", name: "p0", members }] });
  load({ resource: "catalog", catalog: "archived_projects" }, { projects: [{ key: "old", name: "old", members }] });

  const rail = railResources(state);
  expect(rail.projects[0]?.members).toEqual(members);
  expect(rail.archivedProjects[0]?.members).toEqual(members);
});

test("continues each tier in the answering root's order and refreshes changed pages", () => {
  const { state, load } = projectCatalog(1);
  const page = { resource: "project_page", projectKey: "p0", tier: "current" };
  load({ ...page, offset: 5 });
  load({ ...page, offset: 3 });
  load({ ...page, tier: "recent", offset: 2 });
  const preferred = { ...page, sortKey: "lastActivity", offset: 8 };
  load(preferred);
  const project = () => railResources(state, { wireSortKey: "lastActivity" }).projects[0];
  expect(project()?.nextOffsets).toEqual({ current: 5, recent: 2 });
  load({ resource: "project", projectKey: "p0", sortKey: "lastActivity" });
  expect(project()?.nextOffsets).toEqual({ current: 8, recent: 0 });
  load(preferred, { remaining: 7 });
  expect(project()?.more_current).toBe(7);
});

describe("project session order", () => {
  test("joins the current and recent tiers newest-created first", () => {
    const current = row({
      ref: "local:current",
      row_id: "navigation:local:current",
      title: "Current",
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-11-05T00:00:00Z",
    });
    const recent = row({
      ref: "local:recent",
      row_id: "navigation:local:recent",
      title: "Recent",
      created_at: "2026-06-01T00:00:00Z",
      updated_at: "2026-06-02T00:00:00Z",
    });
    expect([current, recent].sort(compareSessionsByOrder)).toEqual([recent, current]);
  });

  test("a later update does not move a row past a newer-created one", () => {
    const olderCreated = row({
      ref: "local:older",
      row_id: "navigation:local:older",
      title: "Older",
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-11-05T12:00:00Z",
    });
    const newerCreated = row({
      ref: "local:newer",
      row_id: "navigation:local:newer",
      title: "Newer",
      created_at: "2026-06-01T00:00:00Z",
      updated_at: "2026-06-01T00:00:00Z",
    });
    expect([olderCreated, newerCreated].sort(compareSessionsByOrder)).toEqual([newerCreated, olderCreated]);
  });

  test("falls back to updated_at for a hub without created_at", () => {
    const older = row({ row_id: "navigation:old", updated_at: "2026-01-01T00:00:00Z" });
    const newer = row({ row_id: "navigation:new", updated_at: "2026-06-01T00:00:00Z" });
    expect([older, newer].sort(compareSessionsByOrder)).toEqual([newer, older]);
  });

  test("places an untimestamped row after every timestamped row", () => {
    const timestamped = row({ row_id: "navigation:timestamped", created_at: "2026-01-01T00:00:00Z" });
    const untimestamped = row({ row_id: "navigation:untimestamped" });
    expect([untimestamped, timestamped].sort(compareSessionsByOrder)).toEqual([timestamped, untimestamped]);
  });

  test("recent activity orders by updated_at, not created_at", () => {
    const olderCreated = row({
      ref: "local:older",
      row_id: "navigation:local:older",
      title: "Older",
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-11-05T12:00:00Z",
    });
    const newerCreated = row({
      ref: "local:newer",
      row_id: "navigation:local:newer",
      title: "Newer",
      created_at: "2026-06-01T00:00:00Z",
      updated_at: "2026-06-01T00:00:00Z",
    });
    const order = (a: RailSession, b: RailSession) => compareSessionsByOrder(a, b, "lastActivity");
    expect([newerCreated, olderCreated].sort(order)).toEqual([olderCreated, newerCreated]);
  });

  test("recent activity falls back to created_at and keeps untimestamped rows last", () => {
    const createdOnly = row({ row_id: "navigation:created", created_at: "2026-03-01T00:00:00Z" });
    const updated = row({ row_id: "navigation:updated", updated_at: "2026-06-01T00:00:00Z" });
    const untimestamped = row({ row_id: "navigation:none" });
    const order = (a: RailSession, b: RailSession) => compareSessionsByOrder(a, b, "lastActivity");
    expect([untimestamped, createdOnly, updated].sort(order)).toEqual([updated, createdOnly, untimestamped]);
  });

  test("a live Project Manager leads combined project rows under both orders", () => {
    const pm = row({
      ref: "local:pm",
      row_id: "navigation:local:pm",
      title: "Manager",
      manager: true,
      project_manager: true,
      live: true,
      created_at: "2026-01-01T00:00:00Z",
      updated_at: "2026-01-02T00:00:00Z",
    });
    const activityFirst = row({
      ref: "local:activity",
      row_id: "navigation:local:activity",
      title: "Activity",
      created_at: "2026-02-01T00:00:00Z",
      updated_at: "2026-05-01T00:00:00Z",
    });
    const createdFirst = row({
      ref: "local:created",
      row_id: "navigation:local:created",
      title: "Created",
      created_at: "2026-03-01T00:00:00Z",
      updated_at: "2026-04-01T00:00:00Z",
    });
    const { state, load } = projectCatalog(1);
    load(
      { resource: "project", projectKey: "p0" },
      { current: { sessions: [createdFirst] }, recent: { sessions: [activityFirst, pm] } },
    );
    const refs = (order: "createdAt" | "lastActivity") =>
      railResources(state, { order }).projects[0]?.sessions.map((session) => session.ref);
    expect(refs("createdAt")).toEqual(["local:pm", "local:created", "local:activity"]);
    expect(refs("lastActivity")).toEqual(["local:pm", "local:activity", "local:created"]);
  });

  test("non-live and global Managers keep ordinary order, including undated rows", () => {
    const timestamped = (ref: string, day: number, overrides: Partial<RailSession> = {}) =>
      row({
        ref,
        row_id: `navigation:${ref}`,
        title: ref,
        created_at: `2026-05-${String(day).padStart(2, "0")}T00:00:00Z`,
        updated_at: `2026-05-${String(day).padStart(2, "0")}T00:00:00Z`,
        ...overrides,
      });
    const worker = timestamped("local:worker", 9);
    const ended = timestamped("local:ended", 8, {
      manager: true,
      project_manager: true,
      live: false,
      state: "ended",
    });
    const past = timestamped("local:past", 7, { manager: true, project_manager: true, live: false });
    const global = timestamped("local:global", 6, { manager: true, live: true });
    const pm = timestamped("local:pm", 1, { manager: true, project_manager: true, live: true });
    const undated = row({ ref: "local:undated", row_id: "navigation:local:undated", title: "Undated" });
    const undatedPm = row({
      ref: "local:undated-pm",
      row_id: "navigation:local:undated-pm",
      title: "Undated PM",
      manager: true,
      project_manager: true,
      live: true,
    });
    for (const mode of ["createdAt", "lastActivity"] as const) {
      expect(
        [worker, global, past, ended, pm, undated]
          .sort((a, b) => compareSessionsByOrder(a, b, mode))
          .map((session) => session.ref),
      ).toEqual(["local:pm", "local:worker", "local:ended", "local:past", "local:global", "local:undated"]);
      expect(
        [undated, undatedPm].sort((a, b) => compareSessionsByOrder(a, b, mode)).map((session) => session.ref),
      ).toEqual(["local:undated-pm", "local:undated"]);
    }
    expect(
      [worker, undatedPm].sort((a, b) => compareSessionsByOrder(a, b, "createdAt")).map((session) => session.ref),
    ).toEqual(["local:undated-pm", "local:worker"]);
  });
});

describe("project wire sort key", () => {
  test("asks for recent activity only when the hub supports it and the reader chose it", () => {
    expect(projectWireSortKey("lastActivity", true)).toBe("lastActivity");
    expect(projectWireSortKey("lastActivity", false)).toBe("");
    expect(projectWireSortKey("createdAt", true)).toBe("");
    expect(projectWireSortKey("createdAt", false)).toBe("");
  });

  test("continues the order the project root actually answered under", () => {
    const stateWith = (...ids: string[]) =>
      ({ resources: new Map(ids.map((id) => [id, { normalized: {} }])) }) as never;
    expect(projectRootOrder(stateWith(), "p", "lastActivity")).toBe("");
    // Only the default root answered, so pages continue the default order
    // rather than asking for an order no reader can see.
    expect(projectRootOrder(stateWith(projectRootKeyID("p", "")), "p", "lastActivity")).toBe("");
    expect(projectRootOrder(stateWith(projectRootKeyID("p", "lastActivity")), "p", "lastActivity")).toBe(
      "lastActivity",
    );
  });

  test("renders the other order's root until the reader's own order answers", () => {
    const stateWith = (...ids: string[]) =>
      ({ resources: new Map(ids.map((id) => [id, { normalized: {} }])) }) as never;
    expect(projectRootOrder(stateWith(projectRootKeyID("p", "lastActivity")), "p", "")).toBe("lastActivity");
    expect(projectRootOrder(stateWith(), "p", "")).toBe("");
  });
});

describe("holding a project's rows while its dialog is open", () => {
  const project = (key: string, rows: RailSession[]): RailProject =>
    ({ key, name: key, session_count: rows.length, sessions: rows, loaded: true }) as RailProject;

  test("keeps the row a refreshed root dropped, after the rows it kept", () => {
    const edited = row({ ref: "local:edited", row_id: "navigation:local:edited" });
    const kept = row({ ref: "local:kept", row_id: "navigation:local:kept" });
    const held = holdProjectRows([project("p", [edited, kept])], [project("p", [kept])]);
    expect(held[0]?.sessions.map((session) => session.ref)).toEqual(["local:kept", "local:edited"]);
  });

  test("leaves every project whose rows all survived untouched", () => {
    const before = project("p", [row({})]);
    const current = project("p", [row({})]);
    expect(holdProjectRows([before], [current])[0]).toBe(current);
  });
});
