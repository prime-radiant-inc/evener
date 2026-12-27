import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { FakeClient } from "../../testing/fakeClient";
import { capability, manifest, wireSnapshot } from "../../testing/navigation";
import { memoryNavigationPersistence } from "../../testing/navigationPersistence";
import type { NavigationReadParams, NavigationReadResponse } from "../../types.gen";
import { createNavigationStore, type NavigationStore, projectNodeExpansionKey } from "./store";

// One store per test: the contract is about a store instance, not a singleton.
let store: NavigationStore;

beforeEach(() => {
  store = createNavigationStore({ persistence: memoryNavigationPersistence() });
});

const flush = async () => {
  for (let i = 0; i < 64; i++) await Promise.resolve();
};

const emptyManifest = (overrides = {}) => manifest(overrides);

type NavigationScript = (params: NavigationReadParams) => NavigationReadResponse | Promise<NavigationReadResponse>;

const init = async (script: NavigationScript) => {
  const client = new FakeClient("ready");
  client.on("evener/navigation/read", script);
  store.init(client, capability());
  await flush();
  return client;
};

afterEach(() => {
  store.reset();
  vi.unstubAllGlobals();
});

// The instance capabilities the contract above does not reach: two stores at
// once, and the persistence port's own reads and writes.
const catalogOfOne = (projectKey: string, defaultExpanded: boolean) => (params: NavigationReadParams) => {
  if (params.resource === "manifest")
    return wireSnapshot(
      params,
      manifest({ catalogs: { projects: { count: 1 }, archived_projects: { count: 0 }, test_runs: { count: 0 } } }),
    );
  if (params.resource === "catalog" && params.catalog === "projects")
    return wireSnapshot(params, { projects: [{ key: projectKey, default_expanded: defaultExpanded }], remaining: 0 });
  if (params.resource === "project")
    return wireSnapshot(params, {
      key: projectKey,
      current: { sessions: [], remaining: 0 },
      recent: { sessions: [], remaining: 0 },
      archived: { sessions: [], remaining: 0 },
    });
  return wireSnapshot(params, { sessions: [], remaining: 0 });
};

const booted = async (store: NavigationStore, script: (p: NavigationReadParams) => NavigationReadResponse) => {
  const client = new FakeClient("ready");
  client.on("evener/navigation/read", script);
  store.init(client, capability());
  await flush();
  return client;
};

test("expanded and default projects hydrate complete tiers and post-action expansion", async () => {
  const calls: NavigationReadParams[] = [];
  const project = (key: string) => ({
    key,
    default_expanded: key === "default",
    current: { sessions: [], remaining: 1 },
    recent: { sessions: [], remaining: 0 },
    archived: { sessions: [], remaining: 1 },
  });
  const m = emptyManifest({
    catalogs: { projects: { count: 1 }, archived_projects: { count: 0 }, test_runs: { count: 0 } },
  });
  await init((params) => {
    calls.push(params);
    if (params.resource === "manifest") return wireSnapshot(params, m);
    if (params.resource === "catalog" && params.catalog === "projects")
      return wireSnapshot(params, { projects: [project("default"), project("closed")], remaining: 0 });
    if (params.resource === "project_page" && params.projectKey === "default")
      return wireSnapshot(params, { sessions: [], remaining: 0, truncated: false });
    if (params.resource === "project" && params.projectKey === "default")
      return wireSnapshot(params, project("default"));
    return wireSnapshot(params, { sessions: [], remaining: 0 });
  });
  expect(calls.some((params) => params.resource === "project_page")).toBe(false);
  expect(calls.some((params) => params.resource === "project" && params.projectKey === "closed")).toBe(false);
  store.getState().setExpanded("closed", true);
  await flush();
  expect(calls.some((params) => params.resource === "project" && params.projectKey === "closed")).toBe(true);
  expect(calls.some((params) => params.resource === "project_page" && params.projectKey === "closed")).toBe(false);
  await store.getState().loadProjectPage("default", "current", 0, 50);
  expect(calls).toContainEqual({
    resource: "project_page",
    projectKey: "default",
    tier: "current",
    offset: 0,
    limit: 50,
    representationVersion: 3,
  });
});

test("setExpanded issues a v3 project read with the raw key and representation version 2", async () => {
  const projectKey = "raw/project key";
  const calls: NavigationReadParams[] = [];
  await init((params) => {
    calls.push(params);
    if (params.resource === "manifest") return wireSnapshot(params, emptyManifest());
    throw new Error(`scripted project read ${params.resource}`);
  });
  store.getState().setExpanded(projectKey, true);
  await flush();

  expect(store.getState().expanded.get(projectKey)).toBe(true);
  expect(calls.filter((params) => params.resource === "project")).toEqual([
    { resource: "project", projectKey, representationVersion: 3 },
  ]);
});

test("two stores keep their own expansion, their own port and their own connection", async () => {
  const firstPort = memoryNavigationPersistence([["a", true]]);
  const secondPort = memoryNavigationPersistence();
  const first = createNavigationStore({ persistence: firstPort });
  const second = createNavigationStore({ persistence: secondPort });

  expect([...first.getState().expanded]).toEqual([["a", true]]);
  expect(second.getState().expanded.size).toBe(0);

  first.getState().setExpanded("b", true);
  expect(second.getState().expanded.size).toBe(0);
  expect(secondPort.writes).toEqual([]);
  expect(firstPort.writes).toEqual([{ a: true, b: true }]);

  await booted(first, catalogOfOne("p", false));
  expect(first.getState().mode).toBe("v3");
  expect(second.getState().mode).toBe("unknown");
  expect(second.getState().manifest).toBeNull();
});

test("expansion is read from the port when the store is built and again on reset", () => {
  const port = memoryNavigationPersistence([["a", true]]);
  const store = createNavigationStore({ persistence: port });
  expect(port.reads).toBe(1);
  store.getState().setExpanded("b", true);
  expect(port.stored()).toEqual(
    new Map([
      ["a", true],
      ["b", true],
    ]),
  );
  // Something else changed what the host holds, and the store is not told.
  port.writeExpansion(new Map([["c", true]]));
  store.reset();
  expect(port.reads).toBe(2);
  // A rebuilt store holds what the host holds now, not its own last value.
  expect([...store.getState().expanded]).toEqual([["c", true]]);
});

test("both expansion actions publish before they hand the map to the port", () => {
  const published: Array<Array<[string, boolean]>> = [];
  let store: NavigationStore | undefined;
  const port = memoryNavigationPersistence([["a", true]], () => {
    published.push([...(store?.getState().expanded ?? [])]);
  });
  store = createNavigationStore({ persistence: port });

  store.getState().setExpanded("b", false);
  store.getState().toggleExpanded("a");

  expect(port.writes).toEqual([
    { a: true, b: false },
    { a: false, b: false },
  ]);
  // Persistence is best-effort: the store's own state is already the new one
  // by the time the host is asked to keep it.
  expect(published).toEqual([
    [
      ["a", true],
      ["b", false],
    ],
    [
      ["a", false],
      ["b", false],
    ],
  ]);
});

test("setRowExpanded records a rail row id without issuing a project read", async () => {
  const port = memoryNavigationPersistence();
  const store = createNavigationStore({ persistence: port });
  const calls: NavigationReadParams[] = [];
  await booted(store, (params) => {
    calls.push(params);
    return catalogOfOne("p", false)(params);
  });
  calls.length = 0;

  store.getState().setRowExpanded(projectNodeExpansionKey("p"), true);
  await flush();

  expect(store.getState().expanded.get(projectNodeExpansionKey("p"))).toBe(true);
  expect(port.writes).toEqual([{ "projectnode:p": true }]);
  expect(calls).toEqual([]);
});

test("setRowExpanded publishes before it hands the map to the port", () => {
  const published: Array<Array<[string, boolean]>> = [];
  let store: NavigationStore | undefined;
  const port = memoryNavigationPersistence([], () => {
    published.push([...(store?.getState().expanded ?? [])]);
  });
  store = createNavigationStore({ persistence: port });

  store.getState().setRowExpanded("section:live", false);

  expect(port.writes).toEqual([{ "section:live": false }]);
  expect(published).toEqual([[["section:live", false]]]);
});

test("a persisted project-node key overrides the catalog's default_expanded at boot", async () => {
  const projectKey = "persisted/project";
  const store = createNavigationStore({
    persistence: memoryNavigationPersistence([[projectNodeExpansionKey(projectKey), true]]),
  });
  const reads: NavigationReadParams[] = [];
  await booted(store, (params) => {
    reads.push(params);
    return catalogOfOne(projectKey, false)(params);
  });
  await flush();
  expect(reads.filter((p) => p.resource === "project" && p.projectKey === projectKey)).toHaveLength(1);
});

test("a store reset mid-boot fences the fan-out its manifest would have started", async () => {
  const store = createNavigationStore({ persistence: memoryNavigationPersistence() });
  const client = new FakeClient("ready");
  let releaseManifest: (() => void) | undefined;
  client.on("evener/navigation/read", async (params: NavigationReadParams) => {
    if (params.resource === "manifest") {
      await new Promise<void>((resolve) => {
        releaseManifest = resolve;
      });
    }
    return catalogOfOne("p", true)(params);
  });
  store.init(client, capability());
  await flush();

  store.reset();
  releaseManifest?.();
  await flush();

  expect(store.getState().mode).toBe("unknown");
  expect(store.getState().manifest).toBeNull();
  expect(store.getState().resources.size).toBe(0);
});
