import { expect, onTestFinished, test, vi } from "vitest";
import { WireError } from "../../errors";
import { deferred } from "../../testing/deferred";
import { FakeClient } from "../../testing/fakeClient";
import { capability, completeSession, wireSnapshot } from "../../testing/navigation";
import {
  emptyManifest,
  flush,
  generation,
  init,
  initialize,
  registerNavigationStoreLifecycle,
  store,
} from "../../testing/navigationStore";
import { navigationInvalidatedNotification } from "../../testing/notifications";
import type {
  InitializeResponse,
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
  selectPinSectionSummaries,
  selectPinSections,
  selectProjectPage,
  selectProjectResource,
  selectSources,
} from "./selectors";
import {
  keyID,
  navigationOwnedContainerKey,
  navigationRootContainerKey,
  navigationViewScope,
  type ResourceState,
} from "./types";

// The navigation store's contract suite, run against createNavigationStore
// directly: boot and manifest fan-out, reconnect and generation reset,
// invalidation fencing and sequence gaps, gone tombstones, project recovery,
// pagination, and convergence. Each test gets its own store over an in-memory
// persistence port and a FakeClient, so nothing here depends on a browser, a
// framework or a module singleton.
//
// The web adapter keeps only what is adapter-specific: the localStorage
// persistence wiring and the rail-shaped selectors.

registerNavigationStoreLifecycle();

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
  ["absent selects error with no manifest reads", null, "error", [], true, "navigation capability not available"],
  [
    "v1 selects error with no manifest reads",
    { version: 1, generationId: generation, sequence: 0 },
    "error",
    [],
    true,
    "navigation server does not advertise representation v3",
  ],
  [
    "v3 selects v3 with one manifest read",
    capability(),
    "v3",
    [{ method: "evener/navigation/read", params: { resource: "manifest", representationVersion: 3 } }],
    false,
    null,
  ],
  [
    "unsupported selects error with no manifest reads",
    capability(generation, 2),
    "error",
    [],
    true,
    "unsupported navigation capability version 2",
  ],
] as const)("capability %s", async (_name, cap, mode, expectedCalls, manifestNull, protocolError) => {
  const client = new FakeClient("ready");
  client.on("evener/navigation/read", (params) => wireSnapshot(params, emptyManifest()));
  store.init(client, cap);
  await flush();
  expect(store.getState().mode).toBe(mode);
  expect(client.calls).toEqual(expectedCalls);
  expect(store.getState().manifest === null).toBe(manifestNull);
  expect(store.getState().protocolError?.message ?? null).toBe(protocolError);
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

test("navigation reads require the advertised version 3 representation", async () => {
  const client = new FakeClient("ready");
  client.on("evener/navigation/read", (params: NavigationReadParams) => wireSnapshot(params, emptyManifest()));
  store.init(client, { ...capability(), readVersions: [3] });
  await flush();
  expect(store.getState().protocolError).toBeNull();
  expect(client.calls[0]?.params).toMatchObject({ representationVersion: 3 });
});

test("a stale client's attention notification cannot mutate the active generation", async () => {
  let releaseOld!: (value: InitializeResponse) => void;
  const old = new FakeClient("ready");
  old.scriptConnect(
    () =>
      new Promise<InitializeResponse>((resolve) => {
        releaseOld = resolve;
      }),
  );
  const active = new FakeClient("ready");
  store.init(old);
  store.init(active, capability("active"));
  await flush();
  expect(store.getState().clientGenerationID).toBe("active");

  releaseOld({
    ...initialize(capability("stale")),
    serverInfo: { name: "old", version: "1" },
    sourceId: "old",
  });
  old.emitNotification({
    method: "evener/attention/changed",
    params: {
      changed: [{ threadId: "stale", title: "stale", project: "", level: "error", askPending: false, prevLevel: "" }],
      summary: { needsYou: 0, error: 9, working: 0 },
    },
  });
  await flush();
  expect(store.getState().clientGenerationID).toBe("active");
  expect(store.getState().attention.summary).toBeNull();
});
