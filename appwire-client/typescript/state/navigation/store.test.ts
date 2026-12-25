import { APPWIRE_PROTOCOL_VERSION } from "../../client";
// The navigation store's contract suite, run against createNavigationStore
// directly: boot and manifest fan-out, reconnect and generation reset,
// invalidation fencing and sequence gaps, gone tombstones, project recovery,
// pagination, and convergence. Each test gets its own store over an in-memory
// persistence port and a FakeClient, so nothing here depends on a browser, a
// framework or a module singleton.
//
// The web adapter keeps only what is adapter-specific: the localStorage
// persistence wiring and the rail-shaped selectors.

import { afterEach, beforeEach, expect, onTestFinished, test, vi } from "vitest";
import { WireError } from "../../errors";
import { FakeClient } from "../../testing/fakeClient";
import {
  capability,
  completeSession,
  manifest,
  reconnectLocationKey,
  reconnectManifestKey,
  reconnectSectionKey,
  reconnectSessionSnapshot,
  reconnectSnapshotResponse,
  wireSnapshot,
} from "../../testing/navigation";
import { memoryNavigationPersistence } from "../../testing/navigationPersistence";
import { navigationInvalidatedNotification } from "../../testing/notifications";
import type {
  InitializeResponse,
  NavigationCapability,
  NavigationInvalidatedPayload,
  NavigationReadParams,
  NavigationReadResponse,
  NavigationSnapshot,
} from "../../types.gen";
import {
  findSessionNode,
  selectDisplaySources,
  selectExpanded,
  selectGlobalRows,
  selectLocation,
  selectNeedsYouCount,
  selectNeedsYouRows,
  selectNextSectionOffset,
  selectPinSectionSummaries,
  selectPinSections,
  selectProjectPage,
  selectProjectResource,
  selectSectionRemaining,
  selectSources,
} from "./selectors";
import { createNavigationStore, type NavigationStore, projectNodeExpansionKey } from "./store";
import {
  isNavigationUnavailable,
  keyID,
  navigationOwnedContainerKey,
  navigationRootContainerKey,
  navigationViewScope,
  nextNavigationOffset,
  type ResourceState,
} from "./types";

// One store per test: the contract is about a store instance, not a singleton.
let store: NavigationStore;
beforeEach(() => {
  store = createNavigationStore({ persistence: memoryNavigationPersistence() });
});

const generation = "generation_test";
const flush = async () => {
  for (let i = 0; i < 64; i++) await Promise.resolve();
};
const deferred = <T>() => {
  let resolve!: (value: T) => void;
  let reject!: (reason?: unknown) => void;
  const promise = new Promise<T>((r, j) => {
    resolve = r;
    reject = j;
  });
  return { promise, resolve, reject };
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
const initialize = (navigation: NavigationCapability): InitializeResponse => ({
  serverInfo: { name: "fake", version: "1" },
  protocolVersion: APPWIRE_PROTOCOL_VERSION,
  sourceId: "fake",
  features: {
    threadList: false,
    threadTurnsList: false,
    turnStart: false,
    turnSteer: false,
    threadClear: false,
    threadShutdown: false,
    forkFromTurn: false,
    tasks: false,
    transcriptList: false,
    modelList: false,
    directoryComplete: false,
    auth: false,
  },
  navigation,
});
afterEach(() => {
  store.reset();
  vi.unstubAllGlobals();
});

test("navigation reads use the typed AppWire method and structured resource params", async () => {
  const client = new FakeClient("ready");
  client.on("evener/navigation/read", (params) => {
    expect(params).toEqual({ resource: "manifest", representationVersion: 3 });
    return wireSnapshot(params, emptyManifest());
  });
  vi.stubGlobal(
    "fetch",
    vi.fn(() => {
      throw new Error("navigation must not use fetch");
    }),
  );

  store.init(client, capability());
  await flush();

  expect(client.calls).toEqual([
    { method: "evener/navigation/read", params: { resource: "manifest", representationVersion: 3 } },
  ]);
  expect(store.getState().manifest?.data).toMatchObject(emptyManifest());
});

test.each([
  ["absent", null, "error"],
  ["v1", { version: 1, generationId: generation, sequence: 0 }, "error"],
  ["v3", capability(), "v3"],
  ["unsupported", capability(generation, 2), "error"],
] as const)("capability %s selects mode", async (_name, cap, mode) => {
  store.init(new FakeClient("ready"), cap);
  await flush();
  expect(store.getState().mode).toBe(mode);
});

test("manifest is read first, count-zero resources are skipped, and defaults are exact", async () => {
  const calls: NavigationReadParams[] = [];
  const m = emptyManifest({
    sections: { live: { count: 1 }, needs_you: { count: 0 }, pin_sections: { count: 0 } },
    catalogs: { projects: { count: 1 }, archived_projects: { count: 0 }, test_runs: { count: 0 } },
  });
  await init((params) => {
    calls.push(params);
    if (params.resource === "manifest") return wireSnapshot(params, m);
    if (params.resource === "section") return wireSnapshot(params, { sessions: [], remaining: 0, truncated: false });
    return wireSnapshot(params, { projects: [], remaining: 0 });
  });
  expect(calls[0]).toEqual({ resource: "manifest", representationVersion: 3 });
  expect(calls).toContainEqual({
    resource: "section",
    section: "live",
    offset: 0,
    limit: 50,
    representationVersion: 3,
  });
  expect(calls).toContainEqual({
    resource: "catalog",
    catalog: "projects",
    offset: 0,
    limit: 100,
    representationVersion: 3,
  });
  expect(
    calls.some((x) => x.section === "needs_you" || x.catalog === "archived_projects" || x.catalog === "test_runs"),
  ).toBe(false);
});

test("manifest invalidation hydrates resources that become nonempty", async () => {
  const calls: NavigationReadParams[] = [];
  const sectionRequested = deferred<void>();
  const catalogRequested = deferred<void>();
  let populated = false;
  const nextManifest = emptyManifest({
    sections: { live: { count: 1 }, needs_you: { count: 0 }, pin_sections: { count: 0 } },
    catalogs: { projects: { count: 1 }, archived_projects: { count: 0 }, test_runs: { count: 0 } },
  });
  const client = await init((params) => {
    calls.push(params);
    if (params.resource === "manifest")
      return wireSnapshot(
        params,
        populated ? nextManifest : emptyManifest(),
        populated ? '"two"' : '"one"',
        populated ? 2 : 1,
      );
    if (params.resource === "section") {
      sectionRequested.resolve();
      return wireSnapshot(params, { sessions: [], remaining: 0, truncated: false });
    }
    if (params.resource === "catalog") {
      catalogRequested.resolve();
      return wireSnapshot(params, { projects: [{ key: "project", default_expanded: false }], remaining: 0 });
    }
    return wireSnapshot(params, { sessions: [], remaining: 0 });
  });

  expect(calls).toEqual([{ resource: "manifest", representationVersion: 3 }]);
  populated = true;
  client.emitNotification(
    navigationInvalidatedNotification({
      generationId: generation,
      sequence: 1,
      targets: [{ kind: "manifest", revision: 2 }],
    }),
  );
  await Promise.all([sectionRequested.promise, catalogRequested.promise]);

  expect(calls).toContainEqual({
    resource: "section",
    section: "live",
    offset: 0,
    limit: 50,
    representationVersion: 3,
  });
  expect(calls).toContainEqual({
    resource: "catalog",
    catalog: "projects",
    offset: 0,
    limit: 100,
    representationVersion: 3,
  });
});

test("repeat same-revision manifest invalidation retries after a failed manifest read and updates sources", async () => {
  const offlineSource = { id: "remote", label: "Remote", kind: "ssh" as const, online: false };
  const onlineSource = { id: "remote", label: "Remote", kind: "ssh" as const, online: true };
  let manifestCalls = 0;
  const client = await init((params) => {
    if (params.resource !== "manifest") throw new Error(`unexpected navigation read ${params.resource}`);
    manifestCalls++;
    if (manifestCalls === 1) {
      return wireSnapshot(params, emptyManifest({ revision: 1, sources: [offlineSource] }), '"manifest-1"', 1);
    }
    if (manifestCalls === 2) {
      throw new Error("manifest timeout");
    }
    return wireSnapshot(params, emptyManifest({ revision: 1, sources: [onlineSource] }), '"manifest-1-online"', 1);
  });

  expect(manifestCalls).toBe(1);
  expect(selectSources(store.getState())).toEqual([offlineSource]);

  client.emitNotification(
    navigationInvalidatedNotification({
      generationId: generation,
      sequence: 1,
      targets: [{ kind: "manifest", revision: 1 }],
    }),
  );
  await flush();
  expect(manifestCalls).toBe(2);
  expect(store.getState().manifest?.error).not.toBeNull();
  expect(store.getState().manifest?.stale).toBe(true);
  expect(selectDisplaySources(store.getState())).toEqual([offlineSource]);
  expect(selectSources(store.getState())).toEqual([]);

  client.emitNotification(
    navigationInvalidatedNotification({
      generationId: generation,
      sequence: 2,
      targets: [{ kind: "manifest", revision: 1 }],
    }),
  );
  await flush();
  expect(manifestCalls).toBe(3);
  expect(store.getState().manifest?.error).toBeNull();
  expect(store.getState().manifest?.stale).toBe(false);
  expect(selectDisplaySources(store.getState())).toEqual([onlineSource]);
  expect(selectSources(store.getState())).toEqual([onlineSource]);
});

test("a failed section page keeps demand after the manifest count drains to zero", async () => {
  const calls: NavigationReadParams[] = [];
  const retried = deferred<void>();
  let attempts = 0;
  let drained = false;
  const client = await init((params) => {
    calls.push(params);
    if (params.resource === "manifest")
      return wireSnapshot(
        params,
        drained
          ? emptyManifest()
          : emptyManifest({ sections: { live: { count: 1 }, needs_you: { count: 0 }, pin_sections: { count: 0 } } }),
        drained ? '"two"' : '"one"',
        drained ? 2 : 1,
      );
    if (params.resource === "section") {
      attempts += 1;
      if (attempts === 1) throw new Error("section read failed");
      retried.resolve();
      return wireSnapshot(params, { sessions: [], remaining: 0, truncated: false });
    }
    return wireSnapshot(params, { projects: [], remaining: 0 });
  });

  // Boot advertises one live session, so the fan-out loads the section; the
  // scripted refusal leaves the page in the store holding an error.
  await flush();
  expect(attempts).toBe(1);
  const sectionKey = { kind: "section", section: "live", offset: 0, limit: 50 } as const;
  const failed = store.getState().resources.get(keyID(sectionKey));
  expect(failed?.error).toBeInstanceOf(Error);

  // The refreshed manifest advertises the section as drained (count 0). The
  // shared can-demand rule — not the manifest count — owns the failed page,
  // so the fan-out retries the section instead of skipping it.
  drained = true;
  client.emitNotification(
    navigationInvalidatedNotification({
      generationId: generation,
      sequence: 1,
      targets: [{ kind: "manifest", revision: 2 }],
    }),
  );
  await retried.promise;
  await flush();
  expect(calls.filter((c) => c.resource === "manifest")).toHaveLength(2);
  expect(calls.filter((c) => c.resource === "section")).toHaveLength(2);
  const recovered = store.getState().resources.get(keyID(sectionKey));
  expect(recovered?.error).toBeNull();
  expect(recovered?.data).not.toBeNull();
});

test("validated manifest attention seeds the v3 summary before notifications", async () => {
  await init((params) =>
    params.resource === "manifest"
      ? wireSnapshot(params, emptyManifest({ attentionSummary: { needsYou: 2, error: 1, working: 3 } }))
      : wireSnapshot(params, { sessions: [], remaining: 0 }),
  );
  expect(store.getState().attention.summary).toEqual({ needsYou: 2, error: 1, working: 3 });
});

test("needs-you selectors keep manifest count, first-occurrence order, short-page cursor, and remaining", () => {
  const row = (ref: string) => ({
    ref,
    host_id: "local",
    session_id: ref,
    title: ref,
    project: "",
    state: "awaiting",
    kind: "session",
    live: false,
    children: [],
  });
  const first = { kind: "section", section: "needs_you", offset: 0, limit: 50 } as const;
  const short = { kind: "section", section: "needs_you", offset: 2, limit: 50 } as const;
  const resources = new Map([
    [
      keyID(first),
      {
        key: first,
        data: {
          generation_id: generation,
          revision: 1,
          sessions: [row("a"), row("b")],
          remaining: 25,
          truncated: true,
        },
        loadedRevision: 1,
        targetRevision: 1,
        forceToken: 0,
        etag: "a",
        loading: false,
        stale: false,
        error: null,
        generationID: generation,
      },
    ],
    [
      keyID(short),
      {
        key: short,
        data: {
          generation_id: generation,
          revision: 1,
          sessions: [row("b"), row("c")],
          remaining: 0,
          truncated: false,
        },
        loadedRevision: 1,
        targetRevision: 1,
        forceToken: 0,
        etag: "b",
        loading: false,
        stale: false,
        error: null,
        generationID: generation,
      },
    ],
  ]);
  store.setState({
    mode: "v3",
    manifest: {
      key: { kind: "manifest" },
      data: emptyManifest({ sections: { live: { count: 0 }, needs_you: { count: 75 }, pin_sections: { count: 0 } } }),
      loadedRevision: 1,
      targetRevision: 1,
      forceToken: 0,
      etag: "m",
      loading: false,
      stale: false,
      error: null,
      generationID: generation,
    },
    resources,
    visibleResourceKeys: new Set(resources.keys()),
  });
  const state = store.getState();
  expect(selectNeedsYouCount(state)).toBe(75);
  expect(selectNeedsYouRows(state).map((item) => item.ref)).toEqual(["a", "b", "c"]);
  expect(selectSectionRemaining("needs_you", state)).toBe(0);
  expect(nextNavigationOffset(2, 2)).toBe(4); // not 2 + requested limit 50
  expect(selectNextSectionOffset("needs_you", state)).toBe(4);
});

// A generation change keeps the previous manifest's data and marks it stale
// while the fresh read lands, and any failed read leaves the data in place with
// an error. Either way the count is the previous generation's answer, and the
// badge that renders it would claim a queue the store has already replaced.
test("needs-you count refuses a manifest from a replaced generation", () => {
  for (const carried of [
    { stale: true, loading: true, error: null },
    { stale: true, loading: false, error: new Error("read failed") },
  ]) {
    store.setState({
      mode: "v3",
      manifest: {
        key: { kind: "manifest" },
        data: emptyManifest({ sections: { live: { count: 0 }, needs_you: { count: 75 }, pin_sections: { count: 0 } } }),
        loadedRevision: null,
        targetRevision: 1,
        forceToken: 0,
        etag: "m",
        generationID: generation,
        ...carried,
      },
      resources: new Map(),
      visibleResourceKeys: new Set(),
    });
    expect(selectNeedsYouCount(store.getState())).toBe(0);
  }
});

// A refresh inside one generation is not a replaced queue: the manifest keeps
// its loadedRevision while it re-reads, so the count it already announced stands
// instead of dropping to whatever rows happen to be loaded.
test("needs-you count survives a refresh within one generation", () => {
  store.setState({
    mode: "v3",
    manifest: {
      key: { kind: "manifest" },
      data: emptyManifest({ sections: { live: { count: 0 }, needs_you: { count: 75 }, pin_sections: { count: 0 } } }),
      loadedRevision: 1,
      targetRevision: 2,
      forceToken: 0,
      etag: "m",
      loading: true,
      stale: true,
      error: null,
      generationID: generation,
    },
    resources: new Map(),
    visibleResourceKeys: new Set(),
  });
  expect(selectNeedsYouCount(store.getState())).toBe(75);
});

// The rows are not settled evidence on their own: a generation change marks the
// carried-over pages stale with loadedRevision null, and a failed re-read keeps
// them behind an error. The badge must not count those, or it announces the
// replaced queue for as long as the re-read takes - and for good if it fails.
// A same-generation refresh keeps loadedRevision, so it must keep counting.
test("needs-you count ignores rows carried over from a replaced generation", () => {
  const key = { kind: "section", section: "needs_you", offset: 0, limit: 50 } as const;
  const row = (ref: string) => ({
    ref,
    host_id: "local",
    session_id: ref,
    title: ref,
    project: "",
    state: "awaiting",
    kind: "session",
    live: false,
    children: [],
  });
  const page = (loadedRevision: number | null, extra: Record<string, unknown> = {}) => ({
    key,
    data: { generation_id: generation, revision: 1, sessions: [row("a"), row("b")], remaining: 0, truncated: false },
    loadedRevision,
    targetRevision: 1,
    forceToken: 0,
    etag: "a",
    loading: false,
    stale: false,
    error: null,
    generationID: generation,
    ...extra,
  });
  const staleManifest = {
    key: { kind: "manifest" } as const,
    data: emptyManifest({ sections: { live: { count: 0 }, needs_you: { count: 2 }, pin_sections: { count: 0 } } }),
    loadedRevision: null,
    targetRevision: 1,
    forceToken: 0,
    etag: "m",
    loading: false,
    stale: true,
    error: null,
    generationID: generation,
  };

  for (const carried of [page(null, { stale: true }), page(null, { error: new Error("read failed") })]) {
    store.setState({
      mode: "v3",
      manifest: staleManifest,
      resources: new Map([[keyID(key), carried]]),
      visibleResourceKeys: new Set([keyID(key)]),
    });
    expect(selectNeedsYouCount(store.getState())).toBe(0);
  }

  // A refresh within the same generation keeps the loaded revision: the rows
  // are still this generation's, so the count stands rather than blinking.
  store.setState({
    mode: "v3",
    manifest: staleManifest,
    resources: new Map([[keyID(key), page(1, { stale: true })]]),
    visibleResourceKeys: new Set([keyID(key)]),
  });
  expect(selectNeedsYouCount(store.getState())).toBe(2);
});

test("needs-you cursor uses limit as the same-offset canonical tie-break", () => {
  const row = (ref: string) => ({
    ref,
    host_id: "local",
    session_id: ref,
    title: ref,
    project: "",
    state: "awaiting",
    kind: "session",
    live: false,
    children: [],
  });
  const narrow = { kind: "section", section: "needs_you", offset: 10, limit: 10 } as const;
  const wide = { kind: "section", section: "needs_you", offset: 10, limit: 20 } as const;
  store.setState({
    mode: "v3",
    resources: new Map([
      [
        keyID(narrow),
        {
          key: narrow,
          data: { sessions: [row("a")], remaining: 1 },
          loadedRevision: 1,
          targetRevision: 1,
          forceToken: 0,
          etag: "a",
          loading: false,
          stale: false,
          error: null,
          generationID: generation,
        },
      ],
      [
        keyID(wide),
        {
          key: wide,
          data: { sessions: [row("b"), row("c")], remaining: 2 },
          loadedRevision: 1,
          targetRevision: 1,
          forceToken: 0,
          etag: "b",
          loading: false,
          stale: false,
          error: null,
          generationID: generation,
        },
      ],
    ]),
    visibleResourceKeys: new Set([keyID(narrow), keyID(wide)]),
  });
  const state = store.getState();
  expect(selectSectionRemaining("needs_you", state)).toBe(2);
  // The last page by offset/limit tie-break is wide, but it returned two rows.
  expect(selectNextSectionOffset("needs_you", state)).toBe(12);
});

test("resource keys map to exact AppWire params and preserve decoded identifiers", async () => {
  const client = await init((params) => {
    if (params.resource === "manifest") return wireSnapshot(params, emptyManifest());
    if (params.resource === "section") return wireSnapshot(params, { sessions: [], remaining: 0, truncated: false });
    if (params.resource === "pin_catalog") return wireSnapshot(params, { pin_sections: [], remaining: 0 });
    if (params.resource === "pin_section")
      return wireSnapshot(params, { sessions: [], remaining: 0, truncated: false });
    if (params.resource === "catalog") return wireSnapshot(params, { projects: [], remaining: 0 });
    if (params.resource === "project_page")
      return wireSnapshot(params, {
        key: "p/a ?",
        tier: "recent",
        offset: 6,
        sessions: [],
        remaining: 0,
        truncated: false,
      });
    if (params.resource === "project")
      return wireSnapshot(params, {
        key: "p/a ?",
        current: { sessions: [], remaining: 0 },
        recent: { sessions: [], remaining: 0 },
        archived: { sessions: [], remaining: 0 },
        truncated: false,
      });
    return wireSnapshot(params, { ref: params.ref, top_level_ref: params.ref, top_level: true });
  });
  const s = store.getState();
  await s.loadSection("needs_you", 3, 7);
  await s.loadPinCatalog(4, 8);
  await s.loadPinSection("a/b ?", 2, 9);
  await s.loadCatalog("archived_projects", 5, 10);
  await s.loadProject("p/a ?");
  await s.loadProjectPage("p/a ?", "recent", 6, 11);
  await s.lookupLocation("r/a ?");
  expect(client.calls.map((call) => call.params)).toEqual([
    { resource: "manifest", representationVersion: 3 },
    { resource: "section", section: "needs_you", offset: 3, limit: 7, representationVersion: 3 },
    { resource: "pin_catalog", offset: 4, limit: 8, representationVersion: 3 },
    { resource: "pin_section", sectionId: "a/b ?", offset: 2, limit: 9, representationVersion: 3 },
    { resource: "catalog", catalog: "archived_projects", offset: 5, limit: 10, representationVersion: 3 },
    { resource: "project", projectKey: "p/a ?", representationVersion: 3 },
    { resource: "project_page", projectKey: "p/a ?", tier: "recent", offset: 6, limit: 11, representationVersion: 3 },
    { resource: "location", ref: "local:r/a ?", representationVersion: 3 },
  ]);
  const callCount = client.calls.length;
  await s.loadSection("needs_you", 3, 7);
  expect(client.calls).toHaveLength(callCount);
  s.setExpanded("p", false);
});

// A project read under the recent-activity order names it on the wire and is
// cached under its own key; the default order sends no sortKey at all, whether
// the caller says nothing or names "createdAt".
test("project reads carry lastActivity on the wire and keep the default order's params unchanged", async () => {
  const client = await init((params) => {
    if (params.resource === "manifest") return wireSnapshot(params, emptyManifest());
    if (params.resource === "project")
      return wireSnapshot(params, {
        key: "p",
        current: { sessions: [], remaining: 0 },
        recent: { sessions: [], remaining: 0 },
        archived: { sessions: [], remaining: 0 },
        truncated: false,
      });
    if (params.resource === "project_page")
      return wireSnapshot(params, {
        key: "p",
        tier: "current",
        offset: 0,
        sessions: [],
        remaining: 0,
        truncated: false,
      });
    throw new Error(`unexpected resource ${params.resource}`);
  });
  const s = store.getState();
  const before = client.calls.length;
  await s.loadProject("p", "lastActivity");
  await s.loadProjectPage("p", "current", 0, 50, "lastActivity");
  expect(client.calls.slice(before).map((call) => call.params)).toEqual([
    { resource: "project", projectKey: "p", sortKey: "lastActivity", representationVersion: 3 },
    {
      resource: "project_page",
      projectKey: "p",
      tier: "current",
      offset: 0,
      limit: 50,
      sortKey: "lastActivity",
      representationVersion: 3,
    },
  ]);
  expect(selectProjectResource("p", "lastActivity")(store.getState())?.key).toEqual({
    kind: "project",
    projectKey: "p",
    sortKey: "lastActivity",
  });
  expect(selectProjectPage("p", "current", 0, 50, "lastActivity")(store.getState())?.key).toEqual({
    kind: "project_page",
    projectKey: "p",
    tier: "current",
    offset: 0,
    limit: 50,
    sortKey: "lastActivity",
  });

  const defaultCalls = client.calls.length;
  await s.loadProject("p");
  expect(client.calls.slice(defaultCalls).map((call) => call.params)).toEqual([
    { resource: "project", projectKey: "p", representationVersion: 3 },
  ]);
  const createdAtCalls = client.calls.length;
  await s.loadProject("p", "createdAt");
  // "createdAt" is the default read, so it resolves to the root already
  // settled above instead of asking again.
  expect(client.calls).toHaveLength(createdAtCalls);
  expect(selectProjectResource("p")(store.getState())?.key).toEqual({ kind: "project", projectKey: "p" });
});

test("qualified remote and local location refs remain unchanged", async () => {
  const locationRefs: string[] = [];
  await init((params) => {
    if (params.resource === "manifest") return wireSnapshot(params, emptyManifest());
    if (params.resource !== "location") throw new Error(`unexpected resource ${params.resource}`);
    if (typeof params.ref !== "string") throw new Error("qualified location request omitted ref");
    locationRefs.push(params.ref);
    return wireSnapshot(params, { ref: params.ref, top_level_ref: params.ref, top_level: true });
  });

  onTestFinished(store.getState().retainLocation("remote:session"));
  await store.getState().lookupLocation("remote:session");
  onTestFinished(store.getState().retainLocation("local:qualified"));
  await store.getState().lookupLocation("local:qualified");

  expect(locationRefs).toEqual(["remote:session", "local:qualified"]);
  expect(selectLocation("remote:session")(store.getState())?.key).toEqual({
    kind: "location",
    ref: "remote:session",
  });
  expect(selectLocation("local:qualified")(store.getState())?.key).toEqual({
    kind: "location",
    ref: "local:qualified",
  });
});

test("bare and canonical local location aliases coalesce through canonical v3 requests and scopes", async () => {
  const canonicalKey = { kind: "location", ref: "local:v3-session" } as const;
  const locationRefs: string[] = [];
  const client = new FakeClient("ready");
  client.on("evener/navigation/read", (params) => {
    if (params.resource === "manifest") {
      return {
        status: "ok",
        representation: "snapshot",
        generationId: generation,
        revision: 1,
        etag: '"manifest-v3"',
        data: {
          metadata: emptyManifest(),
          entities: [],
          containers: [
            {
              key: navigationRootContainerKey({ kind: "manifest" }, "manifest"),
              owner: { kind: "resource_root", slot: "manifest" },
              children: [],
            },
          ],
        },
      };
    }
    if (params.resource !== "location") throw new Error(`unexpected resource ${params.resource}`);
    if (params.ref !== canonicalKey.ref) throw new Error(`uncanonical location ref ${params.ref}`);
    locationRefs.push(params.ref);
    const entityKey = `${navigationViewScope(canonicalKey)}/entity/${"8".repeat(64)}`;
    return {
      status: "ok",
      representation: "snapshot",
      generationId: generation,
      revision: 2,
      etag: '"location-v3"',
      data: {
        metadata: {
          generation_id: generation,
          revision: 2,
          ref: canonicalKey.ref,
          top_level_ref: canonicalKey.ref,
          top_level: true,
        },
        entities: [{ key: entityKey, kind: "session", value: completeSession({ ref: canonicalKey.ref }) }],
        containers: [
          {
            key: navigationRootContainerKey(canonicalKey, "session"),
            owner: { kind: "resource_root", slot: "session" },
            children: [entityKey],
          },
          {
            key: navigationOwnedContainerKey(entityKey, "children"),
            owner: { kind: "entity", entityKey, slot: "children" },
            children: [],
          },
        ],
      },
    };
  });
  store.init(client, capability());
  await flush();

  onTestFinished(store.getState().retainLocation(canonicalKey.ref));
  const bare = await store.getState().lookupLocation("v3-session");
  const canonical = await store.getState().lookupLocation(canonicalKey.ref);

  expect(locationRefs).toEqual([canonicalKey.ref]);
  expect(bare).toBe(canonical);
  expect(bare).toMatchObject({ key: canonicalKey, error: null });
  expect(bare.normalized?.key).toEqual(canonicalKey);
  expect(bare.normalized?.graph.containers.has(navigationRootContainerKey(canonicalKey, "session"))).toBe(true);
  expect(selectLocation("v3-session")(store.getState())).toBe(bare);
});

// A session's subagents page reads like the location beside it: a bare local
// ref canonicalizes to the same key the qualified ref builds, so the two
// forms coalesce into one request and one resource - and the page keeps the
// child tree the flat lists no longer carry.

test("pin catalog page loading preserves every assignment target", async () => {
  const client = await init((params) => {
    if (params.resource === "manifest") return wireSnapshot(params, emptyManifest());
    if (params.resource !== "pin_catalog") throw new Error(`unexpected resource ${params.resource}`);
    if (params.offset === 0)
      return wireSnapshot(params, { pin_sections: [{ id: "first", name: "First", count: 0 }], remaining: 1 });
    if (params.offset === 1)
      return wireSnapshot(params, { pin_sections: [{ id: "second", name: "Second", count: 2 }], remaining: 0 });
    throw new Error(`unexpected pin catalog offset ${params.offset}`);
  });

  await store.getState().loadPinCatalogPages();

  expect(
    client.calls
      .map((call) => call.params as NavigationReadParams)
      .filter((params) => params.resource === "pin_catalog"),
  ).toEqual([
    { resource: "pin_catalog", offset: 0, limit: 100, representationVersion: 3 },
    { resource: "pin_catalog", offset: 1, limit: 100, representationVersion: 3 },
  ]);
  expect(selectPinSectionSummaries(store.getState())).toEqual([
    { id: "first", name: "First", member_count: 0 },
    { id: "second", name: "Second", member_count: 2 },
  ]);
});

test("forced pin catalog page loading replaces every fresh cached page", async () => {
  let refreshed = false;
  const client = await init((params) => {
    if (params.resource === "manifest") return wireSnapshot(params, emptyManifest());
    if (params.resource === "pin_catalog" && params.offset === 0)
      return refreshed
        ? wireSnapshot(params, { pin_sections: [{ id: "section", name: "After", count: 0 }], remaining: 0 })
        : wireSnapshot(params, { pin_sections: [{ id: "section", name: "Before", count: 0 }], remaining: 1 });
    if (params.resource === "pin_catalog" && params.offset === 1)
      return refreshed
        ? wireSnapshot(params, { pin_sections: [], remaining: 0 })
        : wireSnapshot(params, { pin_sections: [{ id: "deleted", name: "Deleted", count: 1 }], remaining: 0 });
    throw new Error(`unexpected resource ${params.resource}`);
  });

  await store.getState().loadPinCatalogPages();
  refreshed = true;
  await store.getState().loadPinCatalogPages(true);

  expect(
    client.calls
      .map((call) => call.params as NavigationReadParams)
      .filter((params) => params.resource === "pin_catalog"),
  ).toHaveLength(4);
  expect(selectPinSectionSummaries(store.getState())).toEqual([{ id: "section", name: "After", member_count: 0 }]);
});

test.each([
  { list: "leaves it out", remaining: 0, fails: false, kept: false },
  { list: "leaves it out but has more pages", remaining: 1, fails: false, kept: true },
  { list: "cannot be read", remaining: 0, fails: true, kept: true },
])(
  "a pin section the hub refuses is kept and asked for again: $kept, when the section list $list",
  async (scenario) => {
    let returned = false;
    const refused = new WireError("refused", -32014, { evenerErrorInfo: "actionUnavailable" });
    const session = completeSession({ ref: "local:a", session_id: "a", title: "A" });
    const client = await init((params) => {
      const answer = (data: unknown) =>
        wireSnapshot(params, data, returned ? '"after"' : '"before"', 1, returned ? "generation_next" : generation);
      if (params.resource === "manifest") return answer(emptyManifest());
      if (params.resource === "pin_section") {
        if (returned) throw refused;
        return answer({ sessions: [session], remaining: 0 });
      }
      if (params.resource !== "pin_catalog") throw new Error(`unexpected resource ${params.resource}`);
      if (!returned) return answer({ pin_sections: [{ id: "old", name: "Old", count: 1 }], remaining: 0 });
      if (scenario.fails) throw new Error("catalog read failed");
      return answer({
        pin_sections: scenario.remaining ? [{ id: "other", name: "Other", count: 0 }] : [],
        remaining: scenario.remaining,
      });
    });
    await store.getState().loadPinCatalog();
    await store.getState().loadPinSection("old");
    const id = keyID({ kind: "pin_section", sectionId: "old", offset: 0, limit: 50 });

    returned = true;
    const reconnect = async () => {
      client.calls.length = 0;
      client.emitStateChange("reconnecting");
      client.emitReady(initialize(capability("generation_next")));
      await flush();
      return client.calls.filter((call) => (call.params as NavigationReadParams).resource === "pin_section").length;
    };
    await reconnect();
    expect(store.getState().resources.has(id)).toBe(scenario.kept);
    expect(store.getState().visibleResourceKeys.has(id)).toBe(scenario.kept);
    expect(await reconnect()).toBe(scenario.kept ? 1 : 0);
  },
);

test("AppWire envelope status and conditional reads preserve cached navigation", async () => {
  let manifestCalls = 0;
  const client = await init((params) => {
    if (params.resource === "manifest") {
      manifestCalls++;
      return wireSnapshot(params, emptyManifest(), '"a"', 3);
    }
    return wireSnapshot(params, { sessions: [], remaining: 0 }, '"section"', 3);
  });
  expect(store.getState().manifest?.etag).toBe('"a"');
  await store.getState().loadSection("live");
  client.on("evener/navigation/read", (params) =>
    params.resource === "section"
      ? wireSnapshot(params, { sessions: [], remaining: 0 }, '"section"', 4)
      : wireSnapshot(params, emptyManifest(), '"a"', 3),
  );
  client.emitNotification({
    method: "evener/navigation/invalidated",
    params: { generationId: generation, sequence: 1, targets: [{ kind: "section", section: "live", revision: 4 }] },
  } as never);
  await flush();
  const sectionCall = client.calls
    .filter(({ params }) => (params as NavigationReadParams).resource === "section")
    .at(-1);
  expect(sectionCall?.params).toEqual({
    resource: "section",
    section: "live",
    offset: 0,
    limit: 50,
    representationVersion: 3,
    base: { generationId: generation, revision: 3, etag: '"section"' },
  });
  expect(
    [...store.getState().resources.values()].find(
      (resource) => resource.key.kind === "section" && resource.key.section === "live",
    )?.stale,
  ).toBe(false);
  expect(manifestCalls).toBeGreaterThan(0);
});

test("v3 manifest deltas apply against the retained manifest snapshot", async () => {
  const manifestKey = { kind: "manifest" } as const;
  const metadata = (revision: number, needsYou: number) =>
    emptyManifest({ revision, attentionSummary: { needsYou, error: 0, working: 0 } });
  const bases: Array<NavigationReadParams["base"]> = [];
  let calls = 0;
  const client = new FakeClient("ready");
  client.on("evener/navigation/read", (params) => {
    expect(params.resource).toBe("manifest");
    calls++;
    bases.push(params.base);
    if (calls === 1)
      return {
        status: "ok",
        representation: "snapshot",
        generationId: generation,
        revision: 1,
        etag: "manifest-1",
        data: {
          metadata: metadata(1, 0),
          entities: [],
          containers: [
            {
              key: navigationRootContainerKey(manifestKey, "manifest"),
              owner: { kind: "resource_root", slot: "manifest" },
              children: [],
            },
          ],
        },
      } as NavigationReadResponse;
    return {
      status: "ok",
      representation: "delta",
      generationId: generation,
      revision: 2,
      etag: "manifest-2",
      base: params.base,
      data: {
        metadata: metadata(2, 1),
        upsertedEntities: [],
        removedEntityKeys: [],
        upsertedContainers: [],
        removedContainerKeys: [],
      },
    } as NavigationReadResponse;
  });
  store.init(client, capability());
  await flush();

  client.emitNotification(
    navigationInvalidatedNotification({
      generationId: generation,
      sequence: 1,
      targets: [{ kind: "manifest", revision: 2 }],
    }),
  );
  await flush();

  const current = store.getState();
  expect(calls).toBe(2);
  expect(bases).toEqual([undefined, { generationId: generation, revision: 1, etag: "manifest-1" }]);
  expect(current.manifest?.error).toBeNull();
  expect(current.manifest?.stale).toBe(false);
  expect(current.manifest?.data?.attentionSummary.needsYou).toBe(1);
  expect(current.manifest?.normalized?.version).toEqual({
    generationId: generation,
    revision: 2,
    etag: "manifest-2",
  });
  expect(current.protocolError).toBeNull();
});

test("v3 gone tombstones clear visible rows, retain the exact base, and reappear from current snapshot", async () => {
  const manifestKey = { kind: "manifest" } as const;
  const sectionKey = { kind: "section", section: "live", offset: 0, limit: 50 } as const;
  const sessionKey = `${navigationViewScope(sectionKey)}/entity/${"1".repeat(64)}`;
  const manifestSnapshot: NavigationSnapshot = {
    metadata: emptyManifest(),
    entities: [],
    containers: [
      {
        key: navigationRootContainerKey(manifestKey, "manifest"),
        owner: { kind: "resource_root", slot: "manifest" },
        children: [],
      },
    ],
  };
  const sectionSnapshot = (title: string, revision: number): NavigationSnapshot => ({
    metadata: { generation_id: generation, revision, offset: 0, limit: 50, remaining: 0, truncated: false },
    entities: [
      {
        key: sessionKey,
        kind: "session",
        value: completeSession({ ref: `local:${title.toLowerCase()}`, title, children: [] }),
      },
    ],
    containers: [
      {
        key: navigationRootContainerKey(sectionKey, "sessions"),
        owner: { kind: "resource_root", slot: "sessions" },
        children: [sessionKey],
      },
      {
        key: navigationOwnedContainerKey(sessionKey, "children"),
        owner: { kind: "entity", entityKey: sessionKey, slot: "children" },
        children: [],
      },
    ],
  });
  let sectionCalls = 0;
  const client = new FakeClient("ready");
  client.on("evener/navigation/read", (params) => {
    if (params.resource === "manifest")
      return {
        status: "ok",
        representation: "snapshot",
        generationId: generation,
        revision: 1,
        etag: "manifest-1",
        data: manifestSnapshot,
      } as NavigationReadResponse;
    if (params.resource !== "section") throw new Error(`unexpected resource ${params.resource}`);
    sectionCalls++;
    if (sectionCalls === 1)
      return {
        status: "ok",
        representation: "snapshot",
        generationId: generation,
        revision: 1,
        etag: "section-1",
        data: sectionSnapshot("Present", 1),
      } as NavigationReadResponse;
    if (sectionCalls === 2)
      return { status: "gone", generationId: generation, revision: 2, etag: "section-2" } as NavigationReadResponse;
    if (sectionCalls === 3)
      return {
        status: "not_modified",
        generationId: generation,
        revision: 2,
        etag: "section-2",
      } as NavigationReadResponse;
    return {
      status: "ok",
      representation: "snapshot",
      generationId: generation,
      revision: 3,
      etag: "section-3",
      data: sectionSnapshot("Reappeared", 3),
    } as NavigationReadResponse;
  });
  store.init(client, capability());
  await flush();

  const initial = await store.getState().loadSection("live");
  expect(initial.error).toBeNull();
  expect(selectGlobalRows(store.getState()).map((row) => row.title)).toEqual(["Present"]);

  client.emitNotification(
    navigationInvalidatedNotification({
      generationId: generation,
      sequence: 1,
      targets: [{ kind: "section", section: "live", revision: 2 }],
    }),
  );
  await flush();
  const gone = store.getState().resources.get(keyID(sectionKey));
  expect(gone?.data).toBeNull();
  expect(gone?.normalized?.presence).toBe("gone");
  expect(gone?.normalized?.graph.entities.size).toBe(0);
  expect(gone?.normalized?.version).toEqual({ generationId: generation, revision: 2, etag: "section-2" });
  expect(selectGlobalRows(store.getState())).toEqual([]);

  expect(await store.getState().loadSection("live")).toBe(gone);
  expect(sectionCalls).toBe(2);

  client.emitNotification(
    navigationInvalidatedNotification({
      generationId: generation,
      sequence: 2,
      targets: [{ kind: "section", section: "live", revision: 2 }],
    }),
  );
  await flush();
  const retainedTombstone = store.getState().resources.get(keyID(sectionKey));
  expect(retainedTombstone?.normalized?.presence).toBe("gone");
  expect(retainedTombstone?.normalized?.version).toEqual({ generationId: generation, revision: 2, etag: "section-2" });
  expect(retainedTombstone?.stale).toBe(false);

  client.emitNotification(
    navigationInvalidatedNotification({
      generationId: generation,
      sequence: 3,
      targets: [{ kind: "section", section: "live", revision: 3 }],
    }),
  );
  await flush();
  const reappeared = store.getState().resources.get(keyID(sectionKey));
  expect(reappeared?.data).not.toBeNull();
  expect(reappeared?.normalized?.presence).toBe("present");
  expect(reappeared?.normalized?.graph.entities.size).toBe(1);
  expect(reappeared?.normalized?.version).toEqual({ generationId: generation, revision: 3, etag: "section-3" });
  expect(selectGlobalRows(store.getState()).map((row) => row.title)).toEqual(["Reappeared"]);
  expect(sectionCalls).toBe(4);
});

test("invalid AppWire envelopes and resource bodies become resource errors", async () => {
  let mode = "status";
  const client = await init((params) => {
    if (params.resource === "manifest") return wireSnapshot(params, emptyManifest());
    const response = wireSnapshot(params, { sessions: [], remaining: 0, truncated: false }, '"x"');
    if (mode === "status") return { ...response, status: "partial" } as NavigationReadResponse;
    if (mode === "generation") return { ...response, generationId: "" };
    if (mode === "etag") return { ...response, etag: "" };
    if (mode === "not_modified") return { ...response, status: "not_modified" };
    return wireSnapshot(params, { sessions: [{ ref: 123 }], remaining: 0 });
  });
  const status = await store.getState().loadSection("live");
  expect(status.error).toBeTruthy();
  mode = "generation";
  const type = await store.getState().loadSection("needs_you");
  expect(type.error).toBeTruthy();
  mode = "etag";
  const etag = await store.getState().loadCatalog("projects");
  expect(etag.error).toBeTruthy();
  mode = "not_modified";
  expect((await store.getState().loadPinSection("invalid-envelope")).error).toBeTruthy();
  mode = "body";
  expect((await store.getState().loadPinSection("invalid-body")).error).toBeTruthy();
  expect(client.calls.every(({ method }) => method === "evener/navigation/read")).toBe(true);
});

test("rejects malformed job counts in navigation session summaries", async () => {
  await init((params) =>
    params.resource === "manifest"
      ? wireSnapshot(params, emptyManifest())
      : wireSnapshot(params, {
          sessions: [{ ref: "local:bad", running_job_count: {} }],
          remaining: 0,
          truncated: false,
        }),
  );
  const resource = await store.getState().loadSection("live");
  expect(resource.error).toBeTruthy();
});

// Distinct from the malformed-INITIAL-body cases above: this section loads
// successfully, and only the invalidation-triggered REFRESH comes back
// malformed. Revalidation must not clobber the installed graph while
// loading, nor when the refresh fails.
test("a malformed refresh response preserves the installed graph while recording a protocol error", async () => {
  const sectionKey = { kind: "section", section: "live", offset: 0, limit: 50 } as const;
  const refresh = deferred<NavigationReadResponse>();
  let sectionCalls = 0;
  const client = new FakeClient("ready");
  client.on("evener/navigation/read", (params) => {
    if (params.resource === "manifest") return wireSnapshot(params, emptyManifest());
    if (params.resource !== "section") throw new Error("unexpected navigation resource");
    sectionCalls++;
    if (sectionCalls > 1) return refresh.promise;
    return wireSnapshot(params, { sessions: [{ ref: "local:stable", children: [] }], remaining: 0, truncated: false });
  });
  store.init(client, capability());
  await flush();
  const installed = await store.getState().loadSection("live");
  if (!installed.normalized) throw new Error("normalized section did not install");
  const installedGraph = installed.normalized.graph;
  const installedData = installed.data;

  client.emitNotification(
    navigationInvalidatedNotification({
      generationId: generation,
      sequence: 1,
      targets: [{ kind: "section", section: "live", revision: 2 }],
    }),
  );
  await flush();
  const loading = store.getState().resources.get(keyID(sectionKey));
  expect(loading?.loading).toBe(true);
  expect(loading?.data).toBe(installedData);
  expect(loading?.normalized?.graph).toBe(installedGraph);

  refresh.resolve({
    status: "ok",
    representation: "snapshot",
    generationId: generation,
    revision: 2,
    etag: "section-2",
    data: {},
  } as NavigationReadResponse);
  await flush();
  const failed = store.getState().resources.get(keyID(sectionKey));
  const failure = failed?.error;
  expect(failure).toBeInstanceOf(Error);
  if (!(failure instanceof Error)) throw new Error("expected malformed response error");
  expect(failure).toMatchObject({ message: "navigation protocol: invalid v3 response" });
  expect(failure).toBe(store.getState().protocolError);
  expect(failure.cause).toBeInstanceOf(Error);
  expect(failed?.data).toBe(installedData);
  expect(failed?.normalized?.graph).toBe(installedGraph);
});

test("stale client completion cannot overwrite newer client", async () => {
  const old = deferred<NavigationReadResponse>();
  const first = new FakeClient("ready");
  first.on("evener/navigation/read", () => old.promise);
  store.init(first, capability("old"));
  await flush();
  const second = new FakeClient("ready");
  second.on("evener/navigation/read", (params) => wireSnapshot(params, emptyManifest({}), '"new"', 1, "new"));
  store.init(second, capability("new"));
  await flush();
  old.resolve(wireSnapshot({ resource: "manifest", representationVersion: 3 }, emptyManifest(), '"old"', 1, "old"));
  await flush();
  expect(store.getState().clientGenerationID).toBe("new");
  expect(store.getState().manifest?.generationID).not.toBe("old");
});

test("same-generation reconnect during manifest load continues booting resources", async () => {
  const firstManifest = deferred<NavigationReadResponse>();
  const calls: NavigationReadParams[] = [];
  let manifestCalls = 0;
  const m = emptyManifest({
    sections: { live: { count: 1 }, needs_you: { count: 0 }, pin_sections: { count: 0 } },
    catalogs: { projects: { count: 1 }, archived_projects: { count: 0 }, test_runs: { count: 0 } },
  });
  const client = new FakeClient("ready");
  client.on("evener/navigation/read", (params) => {
    calls.push(params);
    if (params.resource === "manifest") {
      manifestCalls++;
      return manifestCalls === 1 ? firstManifest.promise : wireSnapshot(params, m);
    }
    if (params.resource === "section") return wireSnapshot(params, { sessions: [], remaining: 0, truncated: false });
    return wireSnapshot(params, { projects: [], remaining: 0 });
  });
  client.scriptConnect(() => ({
    serverInfo: { name: "fake", version: "1" },
    protocolVersion: APPWIRE_PROTOCOL_VERSION,
    sourceId: "fake",
    features: {} as never,
    navigation: capability(),
  }));

  store.init(client, capability());
  await flush();
  client.emitStateChange("reconnecting");
  client.emitReady();
  await flush();
  firstManifest.resolve(wireSnapshot({ resource: "manifest", representationVersion: 3 }, m));
  await flush();

  expect(calls).toContainEqual({
    resource: "section",
    section: "live",
    offset: 0,
    limit: 50,
    representationVersion: 3,
  });
  expect(calls).toContainEqual({
    resource: "catalog",
    catalog: "projects",
    offset: 0,
    limit: 100,
    representationVersion: 3,
  });
});

test("a stale malformed response cannot poison or force the active client", async () => {
  const old = deferred<NavigationReadResponse>();
  const oldClient = new FakeClient("ready");
  oldClient.on("evener/navigation/read", () => old.promise);
  store.init(oldClient, capability("old"));
  await flush();
  const newClient = new FakeClient("ready");
  newClient.on("evener/navigation/read", (params) => wireSnapshot(params, emptyManifest(), '"new"', 1, "new"));
  store.init(newClient, capability("new"));
  await flush();

  old.resolve({ status: "not_modified", generationId: "old", revision: 1, etag: '"old"' });
  await flush();

  expect(store.getState().protocolError).toBeNull();
  expect(newClient.calls).toHaveLength(1);
  expect(store.getState().clientGenerationID).toBe("new");
});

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

test("notification fencing rejects duplicate, wrong generation, and gaps while locations stay retained", async () => {
  const client = new FakeClient("ready");
  client.on("evener/navigation/read", (params) =>
    params.resource === "manifest"
      ? wireSnapshot(params, emptyManifest())
      : wireSnapshot(params, { session: { ref: "x", children: [] } }),
  );
  store.init(client, capability());
  await flush();
  onTestFinished(store.getState().retainLocation("x"));
  await store.getState().lookupLocation("x");
  const before = store.getState().lastSequence;
  client.emitNotification({
    method: "evener/navigation/invalidated",
    params: { generationId: generation, sequence: before, targets: [] },
  } as never);
  expect(store.getState().protocolError).toBeInstanceOf(Error);
  client.emitNotification({
    method: "evener/navigation/invalidated",
    params: { generationId: generation, sequence: before + 2, targets: [] },
  } as never);
  await flush();
  expect(store.getState().lastSequence).toBe(before + 2);
});

test("terminal location failures are retained without an automatic retry or project expansion", async () => {
  const client = new FakeClient("ready");
  let locationCalls = 0;
  client.on("evener/navigation/read", (params) => {
    if (params.resource === "manifest") return wireSnapshot(params, emptyManifest());
    locationCalls++;
    throw new WireError("location unavailable", -32014, { evenerErrorInfo: "actionUnavailable" });
  });
  store.init(client, capability());
  await flush();
  const first = await store.getState().lookupLocation("missing");
  await flush();
  expect(first.error).toMatchObject({ code: -32014 });
  expect(locationCalls).toBe(1);
  expect([...store.getState().resources.values()].some((resource) => resource.key.kind === "project")).toBe(false);
  await flush();
  expect(locationCalls).toBe(1);
  await store.getState().lookupLocation("missing");
  expect(locationCalls).toBe(2);
});

test("reopening a retired route reads its new carrier and then its deletion", async () => {
  const ref = "local:child";
  let carrier: string | null = "local:first";
  const calls: NavigationReadParams[] = [];
  await init((params) => {
    if (params.resource !== "location") return wireSnapshot(params, emptyManifest());
    calls.push(params);
    if (carrier === null) return { status: "gone", generationId: generation, revision: 3, etag: "gone" };
    return wireSnapshot(params, { ref, top_level_ref: carrier, top_level: false, session: { ref } });
  });
  for (carrier of ["local:first", "local:second", null]) {
    const release = store.getState().retainLocation(ref);
    const result = await store.getState().lookupLocation(ref);
    if (carrier === null) expect(result.normalized?.presence).toBe("gone");
    else expect(result.data?.top_level_ref).toBe(carrier);
    release();
    expect(selectLocation(ref)(store.getState())).toBeUndefined();
  }
  expect(calls).toEqual(Array(3).fill({ resource: "location", ref, representationVersion: 3 }));
});

test("a pending mutation receipt keeps placement until its forced read settles", async () => {
  const ref = "local:pending";
  const location = deferred<NavigationReadResponse>();
  const targets = [{ kind: "section", section: "live" } as const];
  let reads = 0;
  const client = await init((params) => {
    if (params.resource !== "location") return wireSnapshot(params, emptyManifest());
    if (++reads === 2) return location.promise;
    return wireSnapshot(params, { session: { ref } });
  });
  const release = store.getState().retainLocation(ref);
  await store.getState().lookupLocation(ref);
  const convergence = store.awaitConvergence(store.getState().awaitNavigationInvalidation(), targets);
  release();
  client.emitNotification(navigationInvalidatedNotification({ generationId: generation, sequence: 1, targets }));
  await flush();
  expect(selectLocation(ref)(store.getState())?.loading).toBe(true);
  expect(reads).toBe(2);
  location.resolve({ status: "gone", generationId: generation, revision: 2, etag: "gone" });
  await convergence;
  expect(selectLocation(ref)(store.getState())).toBeUndefined();
});

test("a stopped mutation confirmation releases its closed location without restarting reads", async () => {
  const ref = "local:stopped";
  const locationKey = keyID({ kind: "location", ref });
  const pendingLocations: Array<() => void> = [];
  const pendingManifests: Array<() => void> = [];
  let locationReads = 0;
  let manifestReads = 0;
  const client = await init(async (params) => {
    if (params.resource === "manifest") {
      manifestReads++;
      await new Promise<void>((resolve) => pendingManifests.push(resolve));
      return wireSnapshot(params, emptyManifest(), '"manifest-9"', 9);
    }
    if (params.resource === "location") {
      locationReads++;
      if (locationReads > 1) await new Promise<void>((resolve) => pendingLocations.push(resolve));
      return wireSnapshot(params, { session: { ref } }, `"loc-${locationReads}"`, locationReads);
    }
    throw new Error(`unexpected navigation read ${JSON.stringify(params)}`);
  });
  const release = store.getState().retainLocation(ref);
  await store.getState().lookupLocation(ref);
  const controller = new AbortController();
  let settled = false;
  const convergence = store
    .getState()
    .applyNavigationMutation(
      { generation_id: generation, targets: [{ kind: "manifest", revision: 2 }] },
      { signal: controller.signal },
    )
    .then(() => {
      settled = true;
    });
  await flush();
  expect(manifestReads).toBe(1);
  expect(locationReads).toBe(2);
  release();
  client.emitNotification(
    navigationInvalidatedNotification({
      generationId: generation,
      sequence: 1,
      targets: [{ kind: "manifest", revision: 3 }],
    }),
  );
  await flush();
  controller.abort();
  await flush();
  expect(store.getState().resources.has(locationKey)).toBe(false);
  pendingLocations.shift()?.();
  await flush();
  expect(locationReads).toBe(2);
  client.emitNotification(
    navigationInvalidatedNotification({
      generationId: generation,
      sequence: 2,
      targets: [{ kind: "manifest", revision: 4 }],
    }),
  );
  await flush();
  expect(locationReads).toBe(2);
  expect(settled).toBe(false);
  for (const resolve of pendingManifests.splice(0)) resolve();
  await convergence;
  expect(settled).toBe(true);
  expect(store.getState().resources.has(locationKey)).toBe(false);
});

test("stopping one mutation confirmation preserves another active location owner", async () => {
  const ref = "local:shared";
  const locationKey = keyID({ kind: "location", ref });
  let locationReads = 0;
  let holdManifest = false;
  const pendingManifests: Array<() => void> = [];
  const client = await init(async (params) => {
    if (params.resource === "manifest") {
      if (holdManifest) await new Promise<void>((resolve) => pendingManifests.push(resolve));
      return wireSnapshot(
        params,
        emptyManifest(),
        holdManifest ? '"manifest-9"' : '"manifest-1"',
        holdManifest ? 9 : 1,
      );
    }
    if (params.resource === "location") {
      locationReads++;
      return wireSnapshot(params, { session: { ref } }, `"loc-${locationReads}"`, locationReads);
    }
    throw new Error(`unexpected navigation read ${JSON.stringify(params)}`);
  });
  const releasePane = store.getState().retainLocation(ref);
  const releaseOther = store.getState().retainLocation(ref);
  await store.getState().lookupLocation(ref);
  holdManifest = true;
  const controller = new AbortController();
  let settled = false;
  const convergence = store
    .getState()
    .applyNavigationMutation(
      { generation_id: generation, targets: [{ kind: "manifest", revision: 2 }] },
      { signal: controller.signal },
    )
    .then(() => {
      settled = true;
    });
  await flush();
  expect(settled).toBe(false);
  expect(locationReads).toBe(2);
  releasePane();
  controller.abort();
  await flush();
  expect(store.getState().resources.has(locationKey)).toBe(true);
  expect(settled).toBe(false);
  client.emitNotification(
    navigationInvalidatedNotification({
      generationId: generation,
      sequence: 1,
      targets: [{ kind: "manifest", revision: 3 }],
    }),
  );
  await flush();
  expect(locationReads).toBe(3);
  for (const resolve of pendingManifests.splice(0)) resolve();
  await convergence;
  expect(settled).toBe(true);
  expect(store.getState().resources.has(locationKey)).toBe(true);
  releaseOther();
  expect(store.getState().resources.has(locationKey)).toBe(false);
});

test("a route released during foreground publication cannot restart a retired location", async () => {
  const ref = "local:released";
  const id = keyID({ kind: "location", ref });
  const client = await init((request) => wireSnapshot(request, emptyManifest()));
  const release = store.getState().retainLocation(ref);
  const unsubscribe = store.subscribe((state) => {
    if (state.visibleResourceKeys.has(id)) release();
  });
  try {
    await store
      .getState()
      .lookupLocation(ref, "retained")
      .catch(() => undefined);
    expect(
      client.calls.filter(
        ({ method, params }) => method === "evener/navigation/read" && (params as NavigationReadParams).ref === ref,
      ),
    ).toEqual([]);
    expect(selectLocation(ref)(store.getState())).toBeUndefined();
  } finally {
    unsubscribe();
  }
});

test("overlapping one-shot callers receive the shared placement after the route leaves", async () => {
  const ref = "local:overlap";
  const pending = deferred<NavigationReadResponse>();
  let reads = 0;
  await init((request) => {
    if (request.resource !== "location") return wireSnapshot(request, emptyManifest());
    reads++;
    return pending.promise;
  });
  const releaseRoute = store.getState().retainLocation(ref);
  const lookups = [store.getState().lookupLocation(ref), store.getState().lookupLocation(ref)];
  releaseRoute();
  pending.resolve(wireSnapshot({ resource: "location", representationVersion: 3, ref }, { ref, session: { ref } }));
  expect((await Promise.all(lookups)).map((state) => state.data?.ref)).toEqual([ref, ref]);
  expect(reads).toBe(1);
  expect(selectLocation(ref)(store.getState())).toBeUndefined();
});

test("a late one-shot response cannot retire the replacement client's lookup", async () => {
  const ref = "local:one-shot";
  const params = { resource: "location", representationVersion: 3, ref } as const;
  const previous = deferred<NavigationReadResponse>();
  const current = deferred<NavigationReadResponse>();
  await init((request) =>
    request.resource === "location" ? previous.promise : wireSnapshot(request, emptyManifest()),
  );
  const oldLookup = store.getState().lookupLocation(ref);
  await init((request) => (request.resource === "location" ? current.promise : wireSnapshot(request, emptyManifest())));
  const newLookup = store.getState().lookupLocation(ref);
  previous.resolve(wireSnapshot(params, { ref, session: { ref } }));
  await oldLookup;
  current.resolve(wireSnapshot(params, { ref, session: { ref } }));
  expect((await newLookup).data?.ref).toBe(ref);
  expect(selectLocation(ref)(store.getState())).toBeUndefined();
});

test("navigation unavailable uses the AppWire action-unavailable discriminator", () => {
  expect(
    isNavigationUnavailable(new WireError("location unavailable", -32014, { evenerErrorInfo: "actionUnavailable" })),
  ).toBe(true);
  expect(isNavigationUnavailable(new WireError("launch failed", -32014, { evenerErrorInfo: "hubLaunch" }))).toBe(false);
});

test("sequence gaps revalidate demanded locations", async () => {
  const client = new FakeClient("ready");
  client.scriptConnect(() => ({
    serverInfo: { name: "fake", version: "1" },
    protocolVersion: APPWIRE_PROTOCOL_VERSION,
    sourceId: "fake",
    features: {} as never,
    navigation: capability(),
  }));
  let locationCalls = 0;
  client.on("evener/navigation/read", (params) => {
    if (params.resource === "manifest") return wireSnapshot(params, emptyManifest());
    locationCalls++;
    return wireSnapshot(params, { ref: "x", top_level_ref: "x", top_level: true });
  });
  store.init(client);
  await flush();
  onTestFinished(store.getState().retainLocation("x"));
  await store.getState().lookupLocation("x");
  expect(locationCalls).toBe(1);

  client.emitNotification({
    method: "evener/navigation/invalidated",
    params: { generationId: generation, sequence: 2, targets: [] },
  } as never);
  await flush();
  expect(locationCalls).toBe(2);
});

test("same-generation equal-sequence reconnect updates capability without broad reload", async () => {
  const initialCapability = { ...capability(), sequence: 2 };
  const reconnectCapability = { ...initialCapability };
  const client = new FakeClient("ready");
  client.scriptConnect(() => initialize(initialCapability));
  client.on("evener/navigation/read", (params) => wireSnapshot(params, emptyManifest()));
  store.init(client);
  await flush();
  const callsBeforeReconnect = client.calls.length;

  client.emitStateChange("reconnecting");
  client.emitReady(initialize(reconnectCapability));
  await flush();

  const state = store.getState();
  expect(state.capability).toEqual(reconnectCapability);
  expect(state.mode).toBe("v3");
  expect(state.lastSequence).toBe(2);
  expect(client.calls).toHaveLength(callsBeforeReconnect);
  expect(state.protocolError).toBeNull();
});

test("same-generation v3-to-v3 equal reconnect keeps entries until invalidation, then deltas from the base", async () => {
  const initialCapability = { ...capability(), sequence: 2 };
  const reconnectCapability = { ...initialCapability };
  const calls: NavigationReadParams[] = [];
  let sectionV2Reads = 0;
  const client = new FakeClient("ready");
  client.on("evener/navigation/read", (params) => {
    calls.push(params);
    if (params.resource === "manifest") return wireSnapshot(params, emptyManifest());
    if (params.resource !== "section") throw new Error(`unexpected resource ${params.resource}`);
    sectionV2Reads++;
    if (sectionV2Reads === 1) {
      expect(params.base).toBeUndefined();
      return {
        status: "ok",
        representation: "snapshot",
        generationId: generation,
        revision: 3,
        etag: "section-v3-snapshot",
        data: reconnectSessionSnapshot(
          reconnectSectionKey,
          { generation_id: generation, revision: 3, offset: 0, limit: 50, remaining: 0, truncated: false },
          "sessions",
        ),
      };
    }
    expect(params.base).toEqual({ generationId: generation, revision: 3, etag: "section-v3-snapshot" });
    return {
      status: "ok",
      representation: "delta",
      generationId: generation,
      revision: 4,
      etag: "section-v3-delta",
      base: params.base,
      data: {
        metadata: { generation_id: generation, revision: 4, offset: 0, limit: 50, remaining: 0, truncated: false },
        upsertedEntities: [],
        removedEntityKeys: [],
        upsertedContainers: [],
        removedContainerKeys: [],
      },
    };
  });
  store.init(client, initialCapability);
  await flush();
  await store.getState().loadSection("live");
  const callsBeforeReconnect = calls.length;

  client.emitStateChange("reconnecting");
  client.emitReady(initialize(reconnectCapability));
  await flush();
  expect(calls).toHaveLength(callsBeforeReconnect);
  expect(store.getState().mode).toBe("v3");

  client.emitNotification(
    navigationInvalidatedNotification({
      generationId: generation,
      sequence: 4,
      targets: [{ kind: "section", section: "live", revision: 4 }],
    }),
  );
  await store.getState().loadSection("live");
  const firstV2 = calls.filter((params) => params.resource === "section").at(-1);
  expect(firstV2).toEqual({
    resource: "section",
    section: "live",
    offset: 0,
    limit: 50,
    representationVersion: 3,
    base: { generationId: generation, revision: 3, etag: "section-v3-snapshot" },
  });
  expect(store.getState().resources.get(keyID(reconnectSectionKey))?.normalized?.version).toEqual({
    generationId: generation,
    revision: 4,
    etag: "section-v3-delta",
  });
  expect(store.getState().protocolError).toBeNull();
});

test("same-generation higher-sequence v3-to-v3 reconnect forces loaded entries with fresh snapshots", async () => {
  const initialCapability = { ...capability(), sequence: 2 };
  const reconnectCapability = { ...initialCapability, sequence: 5 };
  const client = new FakeClient("ready");
  client.on("evener/navigation/read", (params) => {
    expect(params.representationVersion).toBe(3);
    return reconnectSnapshotResponse(params);
  });
  store.init(client, initialCapability);
  await flush();
  await store.getState().loadSection("live");
  const callsBeforeReconnect = client.calls.length;

  client.emitStateChange("reconnecting");
  client.emitReady(initialize(reconnectCapability));
  await flush();

  expect(client.calls.slice(callsBeforeReconnect).map((call) => call.params)).toEqual([
    {
      resource: "manifest",
      representationVersion: 3,
      base: { generationId: generation, revision: 11, etag: '"manifest-v3"' },
    },
    {
      resource: "section",
      section: "live",
      offset: 0,
      limit: 50,
      representationVersion: 3,
      base: { generationId: generation, revision: 22, etag: '"section-v3"' },
    },
  ]);
  expect(store.getState().protocolError).toBeNull();
});

test("pending v3 read stays bound across a same-generation reconnect", async () => {
  const initialCapability = { ...capability(), sequence: 2 };
  const reconnectCapability = { ...initialCapability };
  const pendingSection = deferred<NavigationReadResponse>();
  const client = new FakeClient("ready");
  client.on("evener/navigation/read", (params) => {
    if (params.resource === "manifest") return reconnectSnapshotResponse(params);
    if (params.resource === "section") return pendingSection.promise;
    throw new Error(`unexpected resource ${params.resource}`);
  });
  store.init(client, initialCapability);
  await flush();

  const pendingLoad = store.getState().loadSection("live");
  expect(client.calls.at(-1)).toEqual({
    method: "evener/navigation/read",
    params: { resource: "section", section: "live", offset: 0, limit: 50, representationVersion: 3 },
  });

  client.emitStateChange("reconnecting");
  client.emitReady(initialize(reconnectCapability));
  await flush();
  expect(store.getState().mode).toBe("v3");

  pendingSection.resolve(
    wireSnapshot(
      { resource: "section", section: "live", offset: 0, limit: 50, representationVersion: 3 },
      { sessions: [{ ref: "local:representation-bound", children: [] }], remaining: 0, truncated: false },
    ),
  );
  const loaded = await pendingLoad;
  await flush();

  expect(loaded.error).toBeNull();
  expect((loaded.data as { sessions: Array<{ ref: string }> }).sessions.map((session) => session.ref)).toEqual([
    "local:representation-bound",
  ]);
  expect(selectGlobalRows(store.getState()).map((session) => session.ref)).toEqual(["local:representation-bound"]);
  expect(store.getState().protocolError).toBeNull();
  expect(store.getState().mode).toBe("v3");
});

test("different-generation capability without v3 enters error mode without reading", async () => {
  const nextGeneration = "generation_nov3_reconnect";
  const initialCapability = capability();
  const reconnectCapability = { version: 1, generationId: nextGeneration, sequence: 0 };
  const client = new FakeClient("ready");
  client.on("evener/navigation/read", (params) => reconnectSnapshotResponse(params));
  store.init(client, initialCapability);
  await flush();
  await store.getState().loadSection("live");
  const callsBeforeReconnect = client.calls.length;

  client.emitStateChange("reconnecting");
  client.emitReady(initialize(reconnectCapability));
  await flush();

  const state = store.getState();
  expect(client.calls).toHaveLength(callsBeforeReconnect);
  expect(state.capability).toEqual(reconnectCapability);
  expect(state.mode).toBe("error");
  expect(state.protocolError?.message).toContain("representation v3");
});

test("different-generation upgrade restarts every loaded resource in v3 and keeps last-good data provisional", async () => {
  const nextGeneration = "generation_v3_reconnect";
  const initialCapability = capability();
  const reconnectCapability = capability(nextGeneration);
  const nextManifest = deferred<NavigationReadResponse>();
  const nextSection = deferred<NavigationReadResponse>();
  let reconnecting = false;
  const client = new FakeClient("ready");
  client.on("evener/navigation/read", (params) => {
    if (!reconnecting) {
      if (params.resource === "manifest") return wireSnapshot(params, emptyManifest());
      if (params.resource === "section")
        return wireSnapshot(params, {
          sessions: [{ ref: "local:last-good", children: [] }],
          remaining: 0,
          truncated: false,
        });
    }
    if (params.resource === "manifest") return nextManifest.promise;
    if (params.resource === "section") return nextSection.promise;
    throw new Error(`unexpected reconnect resource ${params.resource}`);
  });
  store.init(client, initialCapability);
  await flush();
  const installed = await store.getState().loadSection("live");
  const lastGoodData = installed.data;
  const callsBeforeReconnect = client.calls.length;
  const publications: Array<{
    mode: string;
    clientGenerationID: string;
    resourceGenerationID: string | undefined;
    version: unknown;
    data: unknown;
  }> = [];
  const unsubscribe = store.subscribe((state) => {
    const section = state.resources.get(keyID(reconnectSectionKey));
    if (section)
      publications.push({
        mode: state.mode,
        clientGenerationID: state.clientGenerationID,
        resourceGenerationID: section.generationID,
        version: section.version,
        data: section.data,
      });
  });

  reconnecting = true;
  client.emitStateChange("reconnecting");
  client.emitReady(initialize(reconnectCapability));
  unsubscribe();

  expect(client.calls.slice(callsBeforeReconnect)).toEqual([
    {
      method: "evener/navigation/read",
      params: { resource: "manifest", representationVersion: 3 },
    },
    {
      method: "evener/navigation/read",
      params: { resource: "section", section: "live", offset: 0, limit: 50, representationVersion: 3 },
    },
  ]);
  expect(publications.length).toBeGreaterThan(0);
  for (const publication of publications) {
    expect(publication).toEqual({
      mode: "v3",
      clientGenerationID: nextGeneration,
      resourceGenerationID: nextGeneration,
      version: undefined,
      data: lastGoodData,
    });
  }
  const provisional = store.getState().resources.get(keyID(reconnectSectionKey));
  expect(provisional).toMatchObject({
    generationID: nextGeneration,
    loadedRevision: null,
    targetRevision: null,
    etag: null,
    stale: true,
    loading: true,
    error: null,
    data: lastGoodData,
  });
  expect(provisional?.version).toBeUndefined();

  nextManifest.resolve({
    status: "ok",
    representation: "snapshot",
    generationId: nextGeneration,
    revision: 1,
    etag: '"manifest-v3-next"',
    data: {
      metadata: emptyManifest({ generation_id: nextGeneration, revision: 1 }),
      entities: [],
      containers: [
        {
          key: navigationRootContainerKey(reconnectManifestKey, "manifest"),
          owner: { kind: "resource_root", slot: "manifest" },
          children: [],
        },
      ],
    },
  });
  nextSection.resolve({
    status: "ok",
    representation: "snapshot",
    generationId: nextGeneration,
    revision: 2,
    etag: '"section-v3-next"',
    data: reconnectSessionSnapshot(
      reconnectSectionKey,
      { generation_id: nextGeneration, revision: 2, offset: 0, limit: 50, remaining: 0, truncated: false },
      "sessions",
    ),
  });
  await flush();

  const state = store.getState();
  const section = state.resources.get(keyID(reconnectSectionKey));
  expect(state.capability).toEqual(reconnectCapability);
  expect(state.mode).toBe("v3");
  expect(state.clientGenerationID).toBe(nextGeneration);
  expect(section).toMatchObject({ generationID: nextGeneration, loadedRevision: 2, stale: false, error: null });
  expect(section?.normalized?.version).toEqual({
    generationId: nextGeneration,
    revision: 2,
    etag: '"section-v3-next"',
  });
  expect(selectGlobalRows(state).map((session) => session.ref)).toEqual(["x"]);
  await flush();
  expect(client.calls).toHaveLength(callsBeforeReconnect + 2);
});

test("client replacement clears prior navigation ownership during bootstrap but preserves expansion", async () => {
  const oldClient = new FakeClient("ready");
  oldClient.on("evener/navigation/read", (params) => {
    if (params.resource === "manifest")
      return wireSnapshot(
        params,
        emptyManifest({
          sections: { live: { count: 1 }, needs_you: { count: 0 }, pin_sections: { count: 0 } },
        }),
        '"old-manifest"',
        1,
        "old",
      );
    if (params.resource === "section")
      return wireSnapshot(
        params,
        { sessions: [{ ref: "local:old-client", children: [] }], remaining: 0, truncated: false },
        '"old-section"',
        1,
        "old",
      );
    throw new Error(`unexpected old-client resource ${params.resource}`);
  });
  store.init(oldClient, capability("old"));
  await flush();
  store.getState().setExpanded("remembered-project", true);
  const retainedExpansion = store.getState().expanded;
  expect(selectGlobalRows(store.getState()).map((session) => session.ref)).toEqual(["local:old-client"]);
  expect(store.getState().manifest?.version).toEqual({
    generationId: "old",
    revision: 1,
    etag: '"old-manifest"',
  });

  let disposalError: unknown;
  void store
    .getState()
    .awaitNavigationTargets([{ kind: "section", section: "live", revision: 99 }], "old")
    .catch((error) => {
      disposalError = error;
    });
  const newManifest = deferred<NavigationReadResponse>();
  const newClient = new FakeClient("ready");
  newClient.on("evener/navigation/read", (params) => {
    if (params.resource !== "manifest") throw new Error(`unexpected new-client resource ${params.resource}`);
    return newManifest.promise;
  });

  store.init(newClient, capability("new"));
  await flush();

  const bootstrapping = store.getState();
  expect(bootstrapping.resources.size).toBe(0);
  expect(selectGlobalRows(bootstrapping)).toEqual([]);
  expect(bootstrapping.manifest?.data ?? null).toBeNull();
  expect(bootstrapping.manifest?.normalized).toBeUndefined();
  expect(bootstrapping.manifest?.version).toBeUndefined();
  expect(bootstrapping.capability).toEqual(capability("new"));
  expect(bootstrapping.clientGenerationID).toBe("new");
  expect(bootstrapping.expanded).toBe(retainedExpansion);
  expect(bootstrapping.expanded.get("remembered-project")).toBe(true);
  expect(disposalError).toEqual(expect.objectContaining({ message: "navigation protocol: revalidator disposed" }));

  newManifest.resolve(
    wireSnapshot({ resource: "manifest", representationVersion: 3 }, emptyManifest(), '"new-manifest"', 1, "new"),
  );
  await flush();
  const installed = store.getState();
  expect(installed.manifest?.generationID).toBe("new");
  expect(installed.resources.size).toBe(0);
  expect(selectGlobalRows(installed)).toEqual([]);
  expect(installed.expanded.get("remembered-project")).toBe(true);
});

test("same-generation higher-sequence reconnect advances and forces every loaded v3 base exactly once", async () => {
  const initialCapability = { ...capability(), sequence: 2 };
  const reconnectCapability = { ...initialCapability, sequence: 5 };
  const client = new FakeClient("ready");
  client.scriptConnect(() => initialize(initialCapability));
  client.on("evener/navigation/read", reconnectSnapshotResponse);
  store.init(client);
  await flush();
  await store.getState().loadSection("live");
  onTestFinished(store.getState().retainLocation("x"));
  await store.getState().lookupLocation("x");
  const callsBeforeReconnect = client.calls.length;

  client.emitStateChange("reconnecting");
  client.emitReady(initialize(reconnectCapability));
  await flush();

  const state = store.getState();
  expect(state.capability).toEqual(reconnectCapability);
  expect(state.mode).toBe("v3");
  expect(state.lastSequence).toBe(5);
  expect(state.protocolError).toBeNull();
  expect(client.calls.slice(callsBeforeReconnect)).toEqual([
    {
      method: "evener/navigation/read",
      params: {
        resource: "manifest",
        representationVersion: 3,
        base: { generationId: generation, revision: 11, etag: '"manifest-v3"' },
      },
    },
    {
      method: "evener/navigation/read",
      params: {
        resource: "section",
        section: "live",
        offset: 0,
        limit: 50,
        representationVersion: 3,
        base: { generationId: generation, revision: 22, etag: '"section-v3"' },
      },
    },
    {
      method: "evener/navigation/read",
      params: {
        resource: "location",
        ref: "local:x",
        representationVersion: 3,
        base: { generationId: generation, revision: 33, etag: '"location-v3"' },
      },
    },
  ]);
});

test("same-generation equal-sequence reconnect retries one settled error with its installed v3 base", async () => {
  const initialCapability = { ...capability(), sequence: 2 };
  const reconnectCapability = { ...initialCapability, sequence: 3 };
  const sectionBases: unknown[] = [];
  let refreshing = false;
  let sectionRefreshes = 0;
  let authorityDuringRetry: unknown;
  const client = new FakeClient("ready");
  client.scriptConnect(() => initialize(initialCapability));
  client.on("evener/navigation/read", (params) => {
    if (!refreshing) return reconnectSnapshotResponse(params);
    if (params.resource === "section") {
      sectionBases.push(params.base);
      sectionRefreshes++;
      if (sectionRefreshes === 1) throw new Error("offline");
      authorityDuringRetry = store.getState().resources.get(keyID(reconnectSectionKey))?.normalized?.version;
      return {
        status: "ok",
        representation: "snapshot",
        generationId: generation,
        revision: 23,
        etag: '"section-v3-23"',
        data: reconnectSessionSnapshot(
          reconnectSectionKey,
          { generation_id: generation, revision: 23, offset: 0, limit: 50, remaining: 0, truncated: false },
          "sessions",
        ),
      } as NavigationReadResponse;
    }
    throw new Error(`unexpected reconnect resource ${params.resource}`);
  });
  store.init(client);
  await flush();
  await store.getState().loadSection("live");
  const initial = store.getState();
  const initialSection = initial.resources.get(keyID(reconnectSectionKey));
  if (!initialSection?.normalized) throw new Error("expected installed v3 section");

  refreshing = true;
  client.emitNotification(
    navigationInvalidatedNotification({
      generationId: generation,
      sequence: 3,
      targets: [{ kind: "section", section: "live", revision: 23 }],
    }),
  );
  await flush();
  expect(store.getState().resources.get(keyID(reconnectSectionKey))).toMatchObject({
    loading: false,
    stale: true,
    error: new Error("offline"),
  });
  const callsBeforeReconnect = client.calls.length;

  client.emitStateChange("reconnecting");
  client.emitReady(initialize(reconnectCapability));
  await flush();

  expect(client.calls.slice(callsBeforeReconnect)).toEqual([
    {
      method: "evener/navigation/read",
      params: {
        resource: "section",
        section: "live",
        offset: 0,
        limit: 50,
        representationVersion: 3,
        base: { generationId: generation, revision: 22, etag: '"section-v3"' },
      },
    },
  ]);
  expect(sectionBases).toEqual([
    { generationId: generation, revision: 22, etag: '"section-v3"' },
    { generationId: generation, revision: 22, etag: '"section-v3"' },
  ]);
  expect(authorityDuringRetry).toBe(initialSection.normalized.version);
  expect(store.getState().manifest).toBe(initial.manifest);
});

test("shutdown convergence follows the invalidation receipt when one arrives", async () => {
  let revision = 1;
  const client = await init((params) => {
    if (params.resource === "manifest") return wireSnapshot(params, emptyManifest());
    return wireSnapshot(params, { sessions: [], remaining: 0, truncated: false }, `"section-${revision}"`, revision);
  });
  await store.getState().loadSection("live");
  const waiter = store.getState().awaitNavigationInvalidation(() => true);
  const converged = store.awaitConvergence(waiter, [{ kind: "section", section: "live" }], { timeoutMs: 10_000 });
  revision = 2;
  client.emitNotification(
    navigationInvalidatedNotification({
      generationId: generation,
      sequence: 1,
      targets: [{ kind: "section", section: "live", revision: 2 }],
    }),
  );
  await converged;
  expect(store.getState().lastSequence).toBe(1);
});

test("shutdown convergence keeps its entry foreground snapshot across receipts", async () => {
  let revision = 1;
  const client = await init((params) => {
    if (params.resource === "manifest") return wireSnapshot(params, emptyManifest());
    if (params.offset === 2) throw new Error("newly foreground page unavailable");
    return wireSnapshot(params, { sessions: [], remaining: 0, truncated: false }, `"section-${revision}"`, revision);
  });
  await store.getState().loadSection("live", 0, 2);

  const firstWaiter = store.getState().awaitNavigationInvalidation(() => true);
  const firstConvergence = store.awaitConvergence(firstWaiter, [{ kind: "section", section: "live" }], {
    timeoutMs: 10_000,
  });
  const newlyForeground = await store.getState().loadSection("live", 2, 2);
  expect((newlyForeground.error as Error | null)?.message).toBe("newly foreground page unavailable");
  revision = 2;
  client.emitNotification(
    navigationInvalidatedNotification({
      generationId: generation,
      sequence: 1,
      targets: [{ kind: "section", section: "live", revision: 2 }],
    }),
  );
  await expect(firstConvergence).resolves.toBeUndefined();

  const nextWaiter = store.getState().awaitNavigationInvalidation(() => true);
  const nextConvergence = store.awaitConvergence(nextWaiter, [{ kind: "section", section: "live" }], {
    timeoutMs: 10_000,
  });
  client.emitNotification(
    navigationInvalidatedNotification({
      generationId: generation,
      sequence: 2,
      targets: [{ kind: "section", section: "live", revision: 2 }],
    }),
  );
  await expect(nextConvergence).rejects.toThrow("target convergence failed");
});

test.each(["settles", "fails"] as const)(
  "a reentrant ordinary mutation keeps its own project scope when the convergence snapshot %s",
  async (projectOutcome) => {
    const projectRefreshGateStarted = deferred<void>();
    const subscriberFired = deferred<void>();
    const finishProjectRefresh = deferred<void>();
    let liveRevision = 1;
    let projectRevision = 1;
    let projectReads = 0;
    let projectRefreshStarted = false;
    const client = await init(async (params) => {
      if (params.resource === "manifest") return wireSnapshot(params, emptyManifest());
      if (params.resource === "section")
        return wireSnapshot(
          params,
          { sessions: [], remaining: 0, truncated: false },
          `"live-${liveRevision}"`,
          liveRevision,
        );
      if (params.resource === "project") {
        projectReads++;
        if (projectReads > 1) {
          projectRefreshStarted = true;
          projectRefreshGateStarted.resolve();
          await finishProjectRefresh.promise;
          if (projectOutcome === "fails") throw new Error("scoped project refresh failed");
          projectRevision = 2;
        }
        return wireSnapshot(
          params,
          {
            current: { sessions: [], remaining: 0 },
            recent: { sessions: [], remaining: 0 },
            archived: { sessions: [], remaining: 0 },
          },
          `"project-${projectRevision}"`,
          projectRevision,
        );
      }
      throw new Error(`unexpected navigation read ${JSON.stringify(params)}`);
    });

    await store.getState().loadSection("live");
    const receipt = deferred<NavigationInvalidatedPayload>();
    const waiter = { promise: receipt.promise, cancel: () => {} };
    const convergenceA = store.awaitConvergence(waiter, [{ kind: "section", section: "live" }], { timeoutMs: 10_000 });
    await store.getState().loadProject("project-key");

    let mutationB: Promise<void> | undefined;
    let observedMutationB: Promise<void> | undefined;
    let mutationBSettled = false;
    let invoked = false;
    const unsubscribe = store.subscribe((state) => {
      const live = [...state.resources.values()].find(
        (resource) => resource.key.kind === "section" && resource.key.section === "live",
      );
      if (invoked || !live?.loading) return;
      invoked = true;
      subscriberFired.resolve();
      mutationB = store.getState().applyNavigationMutation({
        generation_id: generation,
        targets: [{ kind: "project", projectKey: "project-key", revision: 2 }],
      });
      observedMutationB = mutationB.then(
        () => {
          mutationBSettled = true;
        },
        (error: unknown) => {
          mutationBSettled = true;
          throw error;
        },
      );
    });

    liveRevision = 2;
    receipt.resolve({
      generationId: generation,
      sequence: 1,
      targets: [{ kind: "section", section: "live", revision: 2 }],
    });
    await subscriberFired.promise;
    unsubscribe();
    await convergenceA;
    expect(invoked).toBe(true);
    expect(mutationB).toBeDefined();
    expect(projectRefreshStarted).toBe(true);
    expect(mutationBSettled).toBe(false);
    finishProjectRefresh.resolve();
    if (projectOutcome === "fails") await expect(observedMutationB!).rejects.toThrow("target convergence failed");
    else await observedMutationB;
    expect(mutationBSettled).toBe(true);
    client.close();
  },
);

test("shutdown convergence re-arms past unrelated receipts until its session settles", async () => {
  let revision = 1;
  let listed = true;
  const client = await init((params) => {
    if (params.resource === "manifest") return wireSnapshot(params, emptyManifest());
    return wireSnapshot(
      params,
      { sessions: listed ? [{ ref: "local:doomed", children: [] }] : [], remaining: 0, truncated: false },
      `"section-${revision}"`,
      revision,
    );
  });
  await store.getState().loadSection("live");
  const matches = () => true;
  const waiter = store.getState().awaitNavigationInvalidation(matches);
  const rearmed: unknown[] = [];
  const converged = store.awaitConvergence(waiter, [{ kind: "section", section: "live" }], {
    timeoutMs: 10_000,
    settled: () => !selectGlobalRows(store.getState()).some((row) => row.ref === "local:doomed"),
    rearm: () => {
      const next = store.getState().awaitNavigationInvalidation(matches);
      rearmed.push(next);
      return next;
    },
  });
  // An unrelated change lands first: the session is still listed, so the
  // helper must re-arm instead of returning early.
  revision = 2;
  client.emitNotification(
    navigationInvalidatedNotification({
      generationId: generation,
      sequence: 1,
      targets: [{ kind: "section", section: "live", revision: 2 }],
    }),
  );
  await flush();
  expect(rearmed).toHaveLength(1);
  // The shutdown's own change lands next: the row is gone, so convergence
  // completes.
  revision = 3;
  listed = false;
  client.emitNotification(
    navigationInvalidatedNotification({
      generationId: generation,
      sequence: 2,
      targets: [{ kind: "section", section: "live", revision: 3 }],
    }),
  );
  await converged;
  expect(store.getState().lastSequence).toBe(2);
});

test("shutdown convergence treats revalidator disposal as converged", async () => {
  await init((params) => {
    if (params.resource === "manifest") return wireSnapshot(params, emptyManifest());
    return wireSnapshot(params, { sessions: [], remaining: 0, truncated: false });
  });
  await store.getState().loadSection("live");
  const waiter = store.getState().awaitNavigationInvalidation(() => true);
  const converged = store.awaitConvergence(waiter, [{ kind: "section", section: "live" }], { timeoutMs: 10_000 });
  // Client replacement tears down the revalidator mid-wait: the waiter
  // rejects, but the replacement reboots navigation, so convergence must
  // resolve instead of reporting a shutdown failure.
  store.reset();
  await converged;
  expect(store.getState().protocolError).toBeNull();
});

test("shutdown convergence is a no-op when navigation is not initialized", async () => {
  store.reset();
  let settled = false;
  const waiter = {
    promise: new Promise<never>(() => undefined),
    cancel: () => {},
  };
  await store.awaitConvergence(waiter, [{ kind: "section", section: "live" }], { timeoutMs: 20 }).then(() => {
    settled = true;
  });
  expect(settled).toBe(true);
  expect(store.getState().protocolError).toBeNull();
});

test("shutdown convergence refreshes targets directly when no invalidation arrives", async () => {
  const calls: NavigationReadParams[] = [];
  await init((params) => {
    calls.push(params);
    if (params.resource === "manifest") return wireSnapshot(params, emptyManifest());
    return wireSnapshot(params, { sessions: [], remaining: 0, truncated: false });
  });
  await store.getState().loadSection("live");
  const waiter = store.getState().awaitNavigationInvalidation(() => true);
  // No invalidation is ever delivered: a short timeout must bound the wait
  // and the fallback refresh must still converge the section.
  await store.awaitConvergence(waiter, [{ kind: "section", section: "live" }], { timeoutMs: 20 });
  expect(calls.filter((params) => params.resource === "section")).toHaveLength(2);
});

test("same-generation lower-sequence reconnect preserves installed v3 authority and identities without a read", async () => {
  const initialCapability = { ...capability(), sequence: 2 };
  const reconnectCapability = { ...capability(), sequence: 1 };
  const client = new FakeClient("ready");
  client.scriptConnect(() => initialize(initialCapability));
  client.on("evener/navigation/read", reconnectSnapshotResponse);
  store.init(client);
  await flush();
  await store.getState().loadSection("live");
  onTestFinished(store.getState().retainLocation("x"));
  await store.getState().lookupLocation("x");
  const before = store.getState();
  const beforeManifest = before.manifest;
  const beforeSection = before.resources.get(keyID(reconnectSectionKey));
  const beforeLocation = before.resources.get(keyID(reconnectLocationKey));
  if (!beforeManifest?.version || !beforeSection?.version || !beforeLocation?.version) {
    throw new Error("expected installed v3 reconnect bases");
  }
  const callsBeforeReconnect = client.calls.length;

  client.emitStateChange("reconnecting");
  client.emitReady(initialize(reconnectCapability));
  await flush();

  const state = store.getState();
  expect(state.capability).toBe(before.capability);
  expect(state.capability).toEqual(initialCapability);
  expect(state.capability).not.toEqual(reconnectCapability);
  expect(state.mode).toBe(before.mode);
  expect(state.mode).toBe("v3");
  expect(state.clientGenerationID).toBe(before.clientGenerationID);
  expect(state.clientGenerationID).toBe(generation);
  expect(state.lastSequence).toBe(2);
  expect(state.protocolError).toBeInstanceOf(Error);
  expect(client.calls).toHaveLength(callsBeforeReconnect);
  expect(state.manifest).toBe(beforeManifest);
  expect(state.resources).toBe(before.resources);
  expect(state.resources.get(keyID(reconnectSectionKey))).toBe(beforeSection);
  expect(state.resources.get(keyID(reconnectLocationKey))).toBe(beforeLocation);
  expect(state.manifest?.data).toBe(beforeManifest.data);
  expect(state.resources.get(keyID(reconnectSectionKey))?.data).toBe(beforeSection.data);
  expect(state.resources.get(keyID(reconnectLocationKey))?.data).toBe(beforeLocation.data);
  expect(state.manifest?.version).toBe(beforeManifest.version);
  expect(state.resources.get(keyID(reconnectSectionKey))?.version).toBe(beforeSection.version);
  expect(state.resources.get(keyID(reconnectLocationKey))?.version).toBe(beforeLocation.version);
  expect([
    state.manifest?.version,
    state.resources.get(keyID(reconnectSectionKey))?.version,
    state.resources.get(keyID(reconnectLocationKey))?.version,
  ]).toEqual([
    { generationId: generation, revision: 11, etag: '"manifest-v3"' },
    { generationId: generation, revision: 22, etag: '"section-v3"' },
    { generationId: generation, revision: 33, etag: '"location-v3"' },
  ]);
});

test("selectors expose every loaded global/pin page, location, project/page resources and expansion", async () => {
  await init((params) => {
    if (params.resource === "manifest") return wireSnapshot(params, emptyManifest());
    if (params.resource === "section")
      return wireSnapshot(params, {
        sessions: [{ ref: params.offset === 50 ? "s2" : "s", children: [] }],
        remaining: 0,
      });
    if (params.resource === "pin_catalog")
      return wireSnapshot(params, { pin_sections: [{ id: "pin", name: "Pinned", count: 2 }], remaining: 0 });
    if (params.resource === "pin_section")
      return wireSnapshot(params, {
        sessions: [{ ref: params.offset === 50 ? "p2" : "p1", children: [] }],
        remaining: 0,
      });
    if (params.resource === "location") return wireSnapshot(params, { session: { ref: params.ref, children: [] } });
    return wireSnapshot(params, { sessions: [], remaining: 0 });
  });
  await store.getState().loadSection("live");
  await store.getState().loadSection("live", 50, 50);
  await store.getState().loadPinCatalog();
  await store.getState().loadPinSection("pin");
  await store.getState().loadPinSection("pin", 50, 50);
  onTestFinished(store.getState().retainLocation("loc"));
  await store.getState().lookupLocation("loc");
  const state = store.getState();
  expect(selectGlobalRows(state).map((row) => row.ref)).toEqual(["s", "s2"]);
  expect(selectPinSectionSummaries(state)).toEqual([{ id: "pin", name: "Pinned", member_count: 2 }]);
  expect(selectPinSections(state).map((section) => [section.id, section.sessions.map((row) => row.ref)])).toEqual([
    ["pin", ["p1", "p2"]],
  ]);
  expect(selectLocation("loc")(state)?.data).toMatchObject({ session: { ref: "local:loc" } });
  expect(selectProjectResource("p")(state)).toBeUndefined();
  expect(selectProjectPage("p", "current")(state)).toBeUndefined();
  expect(selectExpanded("p")(state)).toBe(false);
  expect(findSessionNode("s", state)?.ref).toBe("s");
});

test("boot keeps one global four-request budget through first resources, pin sections, and expanded roots", async () => {
  const projects = ["p1", "p2", "p3", "p4"].map((key) => ({
    key,
    default_expanded: true,
  }));
  const pinSections = Array.from({ length: 6 }, (_, i) => ({ id: `pin-${i}`, count: 1 }));
  const m = emptyManifest({
    sections: { live: { count: 1 }, needs_you: { count: 1 }, pin_sections: { count: 1 } },
    catalogs: { projects: { count: 1 }, archived_projects: { count: 1 }, test_runs: { count: 1 } },
  });
  const calls: NavigationReadParams[] = [];
  const pending: Array<{ params: NavigationReadParams; resolve: (value: NavigationReadResponse) => void }> = [];
  let active = 0;
  let maximum = 0;
  const release = () => {
    const batch = pending.splice(0);
    for (const request of batch) {
      active--;
      request.resolve(
        request.params.resource === "catalog" && request.params.catalog === "projects"
          ? wireSnapshot(request.params, { projects, remaining: 0 })
          : request.params.resource === "catalog"
            ? wireSnapshot(request.params, { projects: [], remaining: 0 })
            : request.params.resource === "pin_catalog"
              ? wireSnapshot(request.params, { pin_sections: pinSections, remaining: 0 })
              : request.params.resource === "project"
                ? wireSnapshot(request.params, {
                    key: request.params.projectKey,
                    current: { sessions: [], remaining: 1 },
                    recent: { sessions: [], remaining: 1 },
                    archived: { sessions: [], remaining: 1 },
                  })
                : wireSnapshot(request.params, { sessions: [], remaining: 0 }),
      );
    }
  };
  await init((params) => {
    calls.push(params);
    if (params.resource === "manifest") return wireSnapshot(params, m);
    let resolve!: (value: NavigationReadResponse) => void;
    const promise = new Promise<NavigationReadResponse>((r) => {
      resolve = r;
    });
    pending.push({ params, resolve });
    active++;
    maximum = Math.max(maximum, active);
    if (pending.length === 4) release();
    return promise;
  });
  // Finish each short tail of a phase, allowing the next phase to start.
  for (let i = 0; i < 128; i++) {
    if (pending.length > 0) release();
    await flush();
    if (
      pending.length === 0 &&
      active === 0 &&
      calls.some((params) => params.resource === "project" && params.projectKey === "p4")
    )
      break;
  }
  expect(maximum).toBeLessThanOrEqual(4);
  expect(calls.filter((params) => params.resource === "pin_section").length).toBe(6);
  expect(calls.filter((params) => params.resource === "project").length).toBe(4);
  expect(calls.filter((params) => params.resource === "project_page").length).toBe(0);
  expect(active).toBe(0);
});

test("boot hydrates default-expanded projects in catalog order, not resource-map order", async () => {
  const m = emptyManifest({
    sections: { live: { count: 0 }, needs_you: { count: 0 }, pin_sections: { count: 0 } },
    catalogs: { projects: { count: 1 }, archived_projects: { count: 1 }, test_runs: { count: 1 } },
  });
  // The store's resource map can hold the catalogs in any order (an
  // invalidation or reconnect that loads a page first leaves an out-of-order
  // insertion). Seed them out of catalog order to prove the boot fan-out still
  // hydrates in the deterministic catalog order (projects, archived_projects,
  // test_runs).
  const catalogsByPosition = ["test_runs", "archived_projects", "projects"] as const;
  const seeded = new Map<string, ResourceState>();
  for (const catalog of catalogsByPosition) {
    const key = { kind: "catalog", catalog, offset: 0, limit: 100 } as const;
    seeded.set(keyID(key), {
      key,
      data: { projects: [{ key: catalog, default_expanded: true }] },
      loadedRevision: 1,
      targetRevision: 1,
      forceToken: 0,
      etag: null,
      loading: false,
      stale: false,
      error: null,
      generationID: generation,
    });
  }
  store.setState({ resources: seeded });
  const projectCalls: string[] = [];
  await init((params) => {
    if (params.resource === "manifest") return wireSnapshot(params, m);
    if (params.resource === "catalog" && params.catalog)
      return wireSnapshot(params, {
        projects: [{ key: params.catalog, default_expanded: true }],
        remaining: 0,
      });
    if (params.resource === "project" && params.projectKey) {
      projectCalls.push(params.projectKey);
      return wireSnapshot(params, {
        key: params.projectKey,
        current: { sessions: [], remaining: 0 },
        recent: { sessions: [], remaining: 0 },
        archived: { sessions: [], remaining: 0 },
      });
    }
    return wireSnapshot(params, { sessions: [], remaining: 0 });
  });
  await flush();
  expect(projectCalls).toEqual(["projects", "archived_projects", "test_runs"]);
});

test("boot hydrates default-expanded unresolved folders in each catalog", async () => {
  const m = emptyManifest({
    catalogs: { projects: { count: 1 }, archived_projects: { count: 1 }, test_runs: { count: 1 } },
  });
  const key = "no-project";
  await init((params) => {
    if (params.resource === "manifest") return wireSnapshot(params, m);
    if (params.resource === "catalog") return wireSnapshot(params, { projects: [{ key, default_expanded: true }] });
    if (params.resource === "project") {
      const empty = { sessions: [], remaining: 0 };
      return wireSnapshot(params, { key, current: empty, recent: empty, archived: empty });
    }
    return wireSnapshot(params, { sessions: [], remaining: 0 });
  });
  await flush();
  const roots = [...store.getState().resources.values()].filter((r) => r.key.kind === "project" && r.data);
  expect(roots.map((r) => r.key)).toEqual([
    { kind: "project", projectKey: key },
    { kind: "project", projectKey: key, catalog: "archived_projects" },
    { kind: "project", projectKey: key, catalog: "test_runs" },
  ]);
});

test("zero-count pin descriptors and collapsed projects do not issue requests", async () => {
  const m = emptyManifest({
    sections: { live: { count: 0 }, needs_you: { count: 0 }, pin_sections: { count: 1 } },
    catalogs: { projects: { count: 1 }, archived_projects: { count: 0 }, test_runs: { count: 0 } },
  });
  const calls: NavigationReadParams[] = [];
  await init((params) => {
    calls.push(params);
    if (params.resource === "manifest") return wireSnapshot(params, m);
    if (params.resource === "pin_catalog")
      return wireSnapshot(params, { pin_sections: [{ id: "empty", count: 0 }], remaining: 0 });
    return wireSnapshot(params, { projects: [{ key: "collapsed", default_expanded: false }], remaining: 0 });
  });
  expect(calls.some((params) => params.resource === "pin_section")).toBe(false);
  expect(calls.some((params) => params.resource === "project" && params.projectKey === "collapsed")).toBe(false);
});

test("tracking an unseen empty pin section lets its first assignment converge in one targeted read", async () => {
  let assigned = false;
  const calls: NavigationReadParams[] = [];
  await init((params) => {
    calls.push(params);
    if (params.resource === "manifest")
      return wireSnapshot(
        params,
        emptyManifest({ sections: { live: { count: 0 }, needs_you: { count: 0 }, pin_sections: { count: 1 } } }),
      );
    if (params.resource === "pin_catalog")
      return wireSnapshot(
        params,
        { pin_sections: [{ id: "empty", count: assigned ? 1 : 0 }], remaining: 0 },
        assigned ? '"catalog-two"' : '"catalog-one"',
        assigned ? 2 : 1,
      );
    if (params.resource === "pin_section")
      return wireSnapshot(
        params,
        { sessions: assigned ? [{ ref: "local:a", children: [] }] : [], remaining: 0 },
        '"section-two"',
        2,
      );
    throw new Error(`unexpected navigation read: ${JSON.stringify(params)}`);
  });
  expect(calls.filter((params) => params.resource === "pin_section")).toHaveLength(0);

  store.getState().trackPinSection("empty");
  assigned = true;
  await store.getState().applyNavigationMutation({
    generation_id: generation,
    targets: [
      { kind: "pin_catalog", revision: 2 },
      { kind: "pin_section", sectionId: "empty", revision: 2 },
    ],
  });

  expect(calls.filter((params) => params.resource === "pin_section")).toHaveLength(1);
  expect(selectPinSections(store.getState())[0]?.sessions.map((session) => session.ref)).toEqual(["local:a"]);
});

test("unavailable project recovery refreshes its owning loaded catalog once and retries once", async () => {
  let projectCalls = 0;
  let catalogCalls = 0;
  const project = {
    key: "p",
    current: { sessions: [], remaining: 0 },
    recent: { sessions: [], remaining: 0 },
    archived: { sessions: [], remaining: 0 },
  };
  const catalog = { projects: [{ key: "p" }], remaining: 0 };
  const client = await init((params) => {
    if (params.resource === "manifest")
      return wireSnapshot(
        params,
        emptyManifest({
          catalogs: { projects: { count: 1 }, archived_projects: { count: 0 }, test_runs: { count: 0 } },
        }),
      );
    if (params.resource === "catalog" && params.catalog === "projects") {
      catalogCalls++;
      return wireSnapshot(params, catalog, catalogCalls === 1 ? '"catalog-1"' : '"catalog-2"', catalogCalls);
    }
    if (params.resource === "project" && params.projectKey === "p") {
      projectCalls++;
      if (projectCalls === 1)
        throw new WireError("project unavailable", -32014, { evenerErrorInfo: "actionUnavailable" });
      return wireSnapshot(params, project);
    }
    return wireSnapshot(params, { sessions: [], remaining: 0 });
  });
  const result = await store.getState().loadProject("p");
  expect(result.data).toMatchObject(project);
  expect(projectCalls).toBe(2);
  expect(catalogCalls).toBe(2);
  const catalogRequest = client.calls
    .filter(({ params }) => {
      const value = params as NavigationReadParams;
      return value.resource === "catalog" && value.catalog === "projects";
    })
    .at(-1);
  expect(catalogRequest?.params).toEqual({
    resource: "catalog",
    catalog: "projects",
    offset: 0,
    limit: 100,
    representationVersion: 3,
    base: { generationId: generation, revision: 1, etag: '"catalog-1"' },
  });
});

test("uncertain project membership refreshes every loaded catalog before retry", async () => {
  let projectCalls = 0;
  const catalogs = new Map([
    ["projects", 0],
    ["archived-projects", 0],
  ]);
  const project = {
    key: "p",
    current: { sessions: [], remaining: 0 },
    recent: { sessions: [], remaining: 0 },
    archived: { sessions: [], remaining: 0 },
  };
  await init((params) => {
    if (params.resource === "manifest")
      return wireSnapshot(
        params,
        emptyManifest({
          catalogs: { projects: { count: 1 }, archived_projects: { count: 1 }, test_runs: { count: 0 } },
        }),
      );
    if (params.resource === "catalog" && params.catalog === "projects") {
      catalogs.set("projects", catalogs.get("projects")! + 1);
      return wireSnapshot(params, { projects: catalogs.get("projects") === 1 ? [] : [{ key: "p" }], remaining: 0 });
    }
    if (params.resource === "catalog" && params.catalog === "archived_projects") {
      catalogs.set("archived-projects", catalogs.get("archived-projects")! + 1);
      return wireSnapshot(params, { projects: [], remaining: 0 });
    }
    if (params.resource === "project" && params.projectKey === "p") {
      projectCalls++;
      if (projectCalls === 1)
        throw new WireError("project unavailable", -32014, { evenerErrorInfo: "actionUnavailable" });
      return wireSnapshot(params, project);
    }
    return wireSnapshot(params, { sessions: [], remaining: 0 });
  });
  expect((await store.getState().loadProject("p")).data).toMatchObject(project);
  expect(projectCalls).toBe(2);
  expect(catalogs.get("projects")).toBe(2);
  expect(catalogs.get("archived-projects")).toBe(2);
});

test("unavailable project recovery discovers nonempty catalogs after a forced manifest refresh", async () => {
  let manifestCalls = 0;
  let projectCalls = 0;
  let catalogCalls = 0;
  const project = {
    key: "late",
    current: { sessions: [], remaining: 0 },
    recent: { sessions: [], remaining: 0 },
    archived: { sessions: [], remaining: 0 },
  };
  await init((params) => {
    if (params.resource === "manifest") {
      manifestCalls++;
      return wireSnapshot(
        params,
        emptyManifest({
          catalogs: {
            projects: { count: manifestCalls === 1 ? 0 : 1 },
            archived_projects: { count: 0 },
            test_runs: { count: 0 },
          },
        }),
        `"manifest-${manifestCalls}"`,
        manifestCalls,
      );
    }
    if (params.resource === "catalog" && params.catalog === "projects") {
      catalogCalls++;
      return wireSnapshot(params, { projects: [{ key: "late" }], remaining: 0 });
    }
    if (params.resource === "project" && params.projectKey === "late") {
      projectCalls++;
      if (projectCalls === 1)
        throw new WireError("project unavailable", -32014, { evenerErrorInfo: "actionUnavailable" });
      return wireSnapshot(params, project);
    }
    return wireSnapshot(params, { projects: [], remaining: 0 });
  });

  expect((await store.getState().loadProject("late")).data).toMatchObject(project);
  expect(manifestCalls).toBe(2);
  expect(catalogCalls).toBe(1);
  expect(projectCalls).toBe(2);
});

test.each([
  ["section", () => store.getState().loadSection("live")],
  ["pin catalog", () => store.getState().loadPinCatalog()],
  ["pin section", () => store.getState().loadPinSection("p")],
  ["catalog", () => store.getState().loadCatalog("projects")],
  ["project", () => store.getState().loadProject("p")],
  ["project page", () => store.getState().loadProjectPage("p", "current")],
  ["location", () => store.getState().lookupLocation("p")],
] as const)("malformed %s bodies fail closed without leaving v3 mode", async (_name, operation) => {
  await init((params) => {
    if (params.resource === "manifest") return wireSnapshot(params, emptyManifest());
    if (params.resource === "pin_catalog") return wireSnapshot(params, { pin_sections: [{ id: 123 }], remaining: 0 });
    if (params.resource === "catalog") return wireSnapshot(params, { projects: [{ key: 123 }], remaining: 0 });
    if (params.resource === "project")
      return wireSnapshot(params, { current: { sessions: [{ ref: 123 }] }, remaining: 0 });
    if (params.resource === "location") return wireSnapshot(params, { session: { ref: 123 } });
    return wireSnapshot(params, { sessions: [{ ref: 123 }], remaining: 0 });
  });
  const result = await operation();
  expect(result.error).toBeInstanceOf(Error);
  expect(result.data).toBeNull();
  expect(store.getState().mode).toBe("v3");
  expect(store.getState().protocolError).toBeInstanceOf(Error);
});

test("v3 successful pages must advance when remaining is positive", async () => {
  const manifestKey = { kind: "manifest" } as const;
  const sectionKey = { kind: "section", section: "live", offset: 0, limit: 50 } as const;
  let sectionCalls = 0;
  const client = new FakeClient("ready");
  client.on("evener/navigation/read", (params) => {
    if (params.resource === "manifest") {
      return {
        status: "ok",
        representation: "snapshot",
        generationId: generation,
        revision: 1,
        etag: '"manifest"',
        data: {
          metadata: emptyManifest({ revision: 1 }),
          entities: [],
          containers: [
            {
              key: navigationRootContainerKey(manifestKey, "manifest"),
              owner: { kind: "resource_root", slot: "manifest" },
              children: [],
            },
          ],
        },
      } as NavigationReadResponse;
    }
    if (params.resource !== "section") throw new Error("unexpected navigation resource");
    sectionCalls++;
    return {
      status: "ok",
      representation: "snapshot",
      generationId: generation,
      revision: sectionCalls,
      etag: `"section-${sectionCalls}"`,
      data: {
        metadata: {
          generation_id: generation,
          revision: sectionCalls,
          offset: 0,
          limit: 50,
          remaining: 3,
          truncated: true,
        },
        entities: [],
        containers: [
          {
            key: navigationRootContainerKey(sectionKey, "sessions"),
            owner: { kind: "resource_root", slot: "sessions" },
            children: [],
          },
        ],
      },
    } as NavigationReadResponse;
  });
  store.init(client, capability());
  await flush();

  const first = await store.getState().loadSection("live");
  const second = await store.getState().loadSection("live");

  expect(first.error).toBeInstanceOf(Error);
  expect(second.error).toBeInstanceOf(Error);
  expect(first.data).toBeNull();
  expect(second.data).toBeNull();
  expect(sectionCalls).toBe(2);
});

test("a malformed manifest body is never committed", async () => {
  await init((params) => wireSnapshot(params, { sessions: [{ ref: 123 }], remaining: 0 }));
  expect(store.getState().manifest?.data).toBeNull();
  expect(store.getState().manifest?.error).toBeInstanceOf(Error);
  expect(store.getState().mode).toBe("v3");
});

test("authoritative project unavailability preserves last-good state without retry loops", async () => {
  let projectCalls = 0;
  let catalogCalls = 0;
  const project = {
    key: "p",
    current: { sessions: [], remaining: 0 },
    recent: { sessions: [], remaining: 0 },
    archived: { sessions: [], remaining: 0 },
  };
  const client = await init((params) => {
    if (params.resource === "manifest")
      return wireSnapshot(
        params,
        emptyManifest({
          catalogs: { projects: { count: 1 }, archived_projects: { count: 0 }, test_runs: { count: 0 } },
        }),
      );
    if (params.resource === "catalog" && params.catalog === "projects") {
      catalogCalls++;
      if (catalogCalls === 1) return wireSnapshot(params, { projects: [{ key: "p" }], remaining: 0 });
      throw new WireError("catalog unavailable", -32014, { evenerErrorInfo: "actionUnavailable" });
    }
    if (params.resource === "project" && params.projectKey === "p") {
      projectCalls++;
      if (projectCalls === 1) return wireSnapshot(params, project);
      throw new WireError("project unavailable", -32014, { evenerErrorInfo: "actionUnavailable" });
    }
    return wireSnapshot(params, { sessions: [], remaining: 0 });
  });
  expect((await store.getState().loadProject("p")).data).toMatchObject(project);
  client.emitNotification({
    method: "evener/navigation/invalidated",
    params: { generationId: generation, sequence: 1, targets: [{ kind: "project", projectKey: "p", revision: 2 }] },
  } as never);
  const result = await store.getState().loadProject("p");
  expect(result.error).toMatchObject({ code: -32014 });
  expect(result.data).toMatchObject(project);
  expect(projectCalls).toBe(2);
  expect(catalogCalls).toBe(2);
});

test("catalog refresh failure preserves stale catalog and project data", async () => {
  let projectCalls = 0;
  let catalogCalls = 0;
  const project = {
    key: "p",
    current: { sessions: [], remaining: 0 },
    recent: { sessions: [], remaining: 0 },
    archived: { sessions: [], remaining: 0 },
  };
  const client = await init((params) => {
    if (params.resource === "manifest")
      return wireSnapshot(
        params,
        emptyManifest({
          catalogs: { projects: { count: 1 }, archived_projects: { count: 0 }, test_runs: { count: 0 } },
        }),
      );
    if (params.resource === "catalog" && params.catalog === "projects") {
      catalogCalls++;
      if (catalogCalls === 1) return wireSnapshot(params, { projects: [{ key: "p" }], remaining: 0 });
      throw new WireError("catalog unavailable", -32014, { evenerErrorInfo: "actionUnavailable" });
    }
    if (params.resource === "project" && params.projectKey === "p") {
      projectCalls++;
      if (projectCalls === 1) return wireSnapshot(params, project);
      throw new WireError("project unavailable", -32014, { evenerErrorInfo: "actionUnavailable" });
    }
    return wireSnapshot(params, { sessions: [], remaining: 0 });
  });
  const first = await store.getState().loadProject("p");
  expect(first.data).toMatchObject(project);
  client.emitNotification({
    method: "evener/navigation/invalidated",
    params: { generationId: generation, sequence: 1, targets: [{ kind: "project", projectKey: "p", revision: 2 }] },
  } as never);
  const result = await store.getState().loadProject("p");
  expect(result.data).toMatchObject(project);
  expect(
    [...store.getState().resources.values()].find((resource) => resource.key.kind === "catalog")?.data,
  ).toMatchObject({ projects: [{ key: "p" }], remaining: 0 });
  expect(projectCalls).toBe(2);
  expect(catalogCalls).toBe(2);
});

test("targeted updates are immutable and preserve unrelated resource identity", async () => {
  let sectionRevision = 1;
  const client = await init((params) => {
    if (params.resource === "manifest")
      return wireSnapshot(
        params,
        emptyManifest({
          sections: { live: { count: 1 }, needs_you: { count: 0 }, pin_sections: { count: 0 } },
          catalogs: { projects: { count: 1 }, archived_projects: { count: 0 }, test_runs: { count: 0 } },
        }),
      );
    if (params.resource === "section" && params.section === "live")
      return wireSnapshot(
        params,
        { sessions: [{ ref: `s${sectionRevision}`, children: [] }], remaining: 0 },
        `"section-${sectionRevision}"`,
        sectionRevision,
      );
    if (params.resource === "catalog" && params.catalog === "projects")
      return wireSnapshot(params, { projects: [], remaining: 0 });
    return wireSnapshot(params, { sessions: [], remaining: 0 });
  });
  await store.getState().loadSection("live");
  await store.getState().loadCatalog("projects");
  const before = store.getState();
  const catalog = [...before.resources.values()].find((resource) => resource.key.kind === "catalog")!;
  const section = [...before.resources.values()].find((resource) => resource.key.kind === "section")!;
  sectionRevision = 2;
  client.emitNotification({
    method: "evener/navigation/invalidated",
    params: { generationId: generation, sequence: 1, targets: [{ kind: "section", section: "live", revision: 2 }] },
  } as never);
  await flush();
  const after = store.getState();
  expect(after.resources).not.toBe(before.resources);
  expect(after.resources.get(JSON.stringify({ kind: "catalog", catalog: "projects", limit: 100, offset: 0 }))).toBe(
    catalog,
  );
  expect(after.resources.get(JSON.stringify({ kind: "section", limit: 50, offset: 0, section: "live" }))).not.toBe(
    section,
  );
  expect(catalog.data).toMatchObject({ projects: [], remaining: 0 });
});

test("strict invalid delta recovery retains the installed graph and converges through one full snapshot", async () => {
  const manifestKey = { kind: "manifest" } as const;
  const sectionKey = { kind: "section", section: "live", offset: 0, limit: 50 } as const;
  const manifestSnapshot = {
    metadata: {
      generation_id: generation,
      revision: 1,
      sources: [],
      attentionSummary: { needsYou: 0, error: 0, working: 0 },
      sections: { live: { count: 1 }, needs_you: { count: 0 }, pin_sections: { count: 0 } },
      catalogs: { projects: { count: 0 }, archived_projects: { count: 0 }, test_runs: { count: 0 } },
    },
    entities: [],
    containers: [
      {
        key: navigationRootContainerKey(manifestKey, "manifest"),
        owner: { kind: "resource_root", slot: "manifest" },
        children: [],
      },
    ],
  };
  const installedEntityKey = `${navigationViewScope(sectionKey)}/entity/${"1".repeat(64)}`;
  const orphanEntityKey = `${navigationViewScope(sectionKey)}/entity/${"9".repeat(64)}`;
  const sessionValue = (ref: string) => ({
    ref,
    host_id: "local",
    session_id: ref.slice(ref.indexOf(":") + 1),
    title: "Session",
    project: "project",
    state: "idle",
    kind: "session",
    live: false,
    children: [],
  });
  const sectionSnapshot = (revision: number) => ({
    metadata: { generation_id: generation, revision, offset: 0, limit: 50, remaining: 0, truncated: false },
    entities: [{ key: installedEntityKey, kind: "session", value: sessionValue("local:installed") }],
    containers: [
      {
        key: navigationRootContainerKey(sectionKey, "sessions"),
        owner: { kind: "resource_root", slot: "sessions" },
        children: [installedEntityKey],
      },
      {
        key: navigationOwnedContainerKey(installedEntityKey, "children"),
        owner: { kind: "entity", entityKey: installedEntityKey, slot: "children" },
        children: [],
      },
    ],
  });
  const sectionBases: Array<NavigationReadParams["base"]> = [];
  let sectionCalls = 0;
  let graphDuringRecovery: unknown;
  const client = new FakeClient("ready");
  client.on("evener/navigation/read", (params) => {
    if (params.resource === "manifest")
      return {
        status: "ok",
        representation: "snapshot",
        generationId: generation,
        revision: 1,
        etag: "manifest-1",
        data: manifestSnapshot,
      } as NavigationReadResponse;
    if (params.resource !== "section") throw new Error("unexpected navigation resource");
    sectionCalls++;
    sectionBases.push(params.base);
    if (sectionCalls === 1)
      return {
        status: "ok",
        representation: "snapshot",
        generationId: generation,
        revision: 1,
        etag: "section-1",
        data: sectionSnapshot(1),
      } as NavigationReadResponse;
    if (sectionCalls === 2)
      return {
        status: "ok",
        representation: "delta",
        generationId: generation,
        revision: 2,
        etag: "section-2",
        base: params.base,
        data: {
          metadata: { ...sectionSnapshot(2).metadata },
          upsertedEntities: [{ key: orphanEntityKey, kind: "session", value: sessionValue("local:private-orphan") }],
          removedEntityKeys: [],
          upsertedContainers: [
            {
              key: navigationOwnedContainerKey(orphanEntityKey, "children"),
              owner: { kind: "entity", entityKey: orphanEntityKey, slot: "children" },
              children: [],
            },
          ],
          removedContainerKeys: [],
        },
      } as NavigationReadResponse;
    graphDuringRecovery = store.getState().resources.get(keyID(sectionKey))?.normalized?.graph;
    return {
      status: "ok",
      representation: "snapshot",
      generationId: generation,
      revision: 2,
      etag: "section-2",
      data: sectionSnapshot(2),
    } as NavigationReadResponse;
  });
  store.init(client, capability());
  await flush();
  const installed = store.getState().resources.get(keyID(sectionKey));
  const installedNormalized = installed?.normalized;
  const installedGraph = installed?.normalized?.graph;
  const installedEntities = installedGraph?.entities;
  const installedContainers = installedGraph?.containers;
  const installedEntity = installedEntities?.get(installedEntityKey);
  expect(installedGraph).toBeTruthy();

  client.emitNotification(
    navigationInvalidatedNotification({
      generationId: generation,
      sequence: 1,
      targets: [{ kind: "section", section: "live", revision: 2 }],
    }),
  );
  await flush();

  expect(sectionCalls).toBe(3);
  expect(sectionBases).toEqual([undefined, { generationId: generation, revision: 1, etag: "section-1" }, undefined]);
  expect(graphDuringRecovery).toBe(installedGraph);
  const recovered = store.getState().resources.get(keyID(sectionKey));
  expect(recovered?.error).toBeNull();
  expect(recovered?.stale).toBe(false);
  expect(recovered?.loadedRevision).toBe(2);
  expect(recovered?.normalized).not.toBe(installedNormalized);
  expect(recovered?.normalized?.graph).not.toBe(installedGraph);
  expect(recovered?.normalized?.graph.entities).toBe(installedEntities);
  expect(recovered?.normalized?.graph.containers).toBe(installedContainers);
  expect(recovered?.normalized?.graph.entities.get(installedEntityKey)).toBe(installedEntity);
  expect(recovered?.normalized?.graph.entities.has(orphanEntityKey)).toBe(false);
  expect(recovered?.normalized?.version).toEqual({ generationId: generation, revision: 2, etag: "section-2" });
  expect(Object.isFrozen(recovered?.normalized?.version)).toBe(true);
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

test("navigation reads require the advertised version 3 representation", async () => {
  const client = new FakeClient("ready");
  client.on("evener/navigation/read", (params: NavigationReadParams) => wireSnapshot(params, emptyManifest()));
  store.init(client, { ...capability(), readVersions: [3] });
  await flush();
  expect(store.getState().protocolError).toBeNull();
  expect(client.calls[0]?.params).toMatchObject({ representationVersion: 3 });
});
