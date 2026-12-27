import { afterEach, beforeEach, expect, onTestFinished, test, vi } from "vitest";
import { APPWIRE_PROTOCOL_VERSION } from "../../client";
import { WireError } from "../../errors";
import { deferred } from "../../testing/deferred";
import { FakeClient } from "../../testing/fakeClient";
import {
  capability,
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
  NavigationReadParams,
  NavigationReadResponse,
} from "../../types.gen";
import { selectGlobalRows, selectLocation } from "./selectors";
import { createNavigationStore, type NavigationStore } from "./store";
import { isNavigationUnavailable, keyID, navigationRootContainerKey } from "./types";

// One store per test: the contract is about a store instance, not a singleton.
let store: NavigationStore;

beforeEach(() => {
  store = createNavigationStore({ persistence: memoryNavigationPersistence() });
});

const generation = "generation_test";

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
