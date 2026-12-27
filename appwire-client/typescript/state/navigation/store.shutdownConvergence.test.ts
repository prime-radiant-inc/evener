import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { deferred } from "../../testing/deferred";
import { FakeClient } from "../../testing/fakeClient";
import { capability, manifest, wireSnapshot } from "../../testing/navigation";
import { memoryNavigationPersistence } from "../../testing/navigationPersistence";
import { navigationInvalidatedNotification } from "../../testing/notifications";
import type { NavigationInvalidatedPayload, NavigationReadParams, NavigationReadResponse } from "../../types.gen";
import { selectGlobalRows } from "./selectors";
import { createNavigationStore, type NavigationStore } from "./store";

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

afterEach(() => {
  store.reset();
  vi.unstubAllGlobals();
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
