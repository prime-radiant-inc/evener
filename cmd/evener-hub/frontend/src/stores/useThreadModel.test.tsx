import "fake-indexeddb/auto";
import type {
  CachedItemBody,
  InitializeResponse,
  OutlineCacheWrite,
  ThreadItem,
  ThreadReadResponse,
  Turn,
} from "@evener/appwire-client";
import { wireItemToModel } from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { act, render, waitFor } from "@testing-library/react";
import { IDBFactory, IDBKeyRange } from "fake-indexeddb";
import { afterEach, beforeEach, expect, test, vi } from "vitest";
import { connectReadyFakeClient } from "../testing/connectionTestUtils";
import { type TestThreadOverrides, testThread } from "../threadTestUtils";
import { connectionStore, resetConnectionStoreForTests } from "./connection";
import { IndexedDBTranscriptCachePort } from "./indexedDBTranscriptCache";
import {
  outlineCacheKey,
  outlineHydratorFor,
  outlineSessionForTests,
  setTranscriptCachePortForTests,
  settleOutlineWritesForTests,
  transcriptCacheHubScope,
} from "./outlineTranscriptSync";
import { foregroundHolds } from "./threadOwners";
import {
  clearCachedSessions,
  markCacheSessionsDeleted,
  previewCachedThread,
  releaseCachedThreadPreview,
  resetThreadsStoreForTests,
  threadsStore,
  useOutlineHydrator,
} from "./threads";
import { useThreadClaim } from "./useThreadModel";

function readResponse(ref: string, overrides: TestThreadOverrides = {}, requestGeneration = 1): ThreadReadResponse {
  return {
    thread: testThread(ref, overrides),
    bootGeneration: "1",
    epoch: 1,
    snapshot: { incarnation: "inc-1", length: 0 },
    requestGeneration,
  };
}

function ClaimingSession({ ref }: { ref: string }) {
  useThreadClaim(ref);
  return null;
}

function ClaimingWithHydrator({
  ref,
  onHydrator,
}: {
  ref: string;
  onHydrator?: (hydrator: ReturnType<typeof useOutlineHydrator>) => void;
}) {
  useThreadClaim(ref);
  const hydrator = useOutlineHydrator(ref);
  onHydrator?.(hydrator);
  return null;
}

const HUB = transcriptCacheHubScope();
const INCARNATION = "inc-offline";

function outlineInitialize(): InitializeResponse {
  return {
    serverInfo: { name: "outline-fake", version: "0.0.0" },
    protocolVersion: 1,
    sourceId: "outline-test",
    features: {
      threadList: false,
      threadTurnsList: true,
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
      historyOutlineV1: true,
    },
  } as InitializeResponse;
}

function wireItem(overrides: Partial<ThreadItem> & Pick<ThreadItem, "id" | "turnId">): ThreadItem {
  return {
    type: "agentMessage",
    text: "wire body",
    position: { entry: 1, item: 0 },
    transcriptKey: overrides.id,
    version: 1,
    ...overrides,
  } as ThreadItem;
}

async function seedCachedOutlineWithBody(
  port: IndexedDBTranscriptCachePort,
  ref: string,
  options: { cachedBodyText?: string; snapshotLength?: number } = {},
): Promise<{ cacheKey: string }> {
  const snapshotLength = options.snapshotLength ?? 40;
  const cacheKey = outlineCacheKey(HUB, ref, INCARNATION);
  const fence = await port.readFence(HUB, [ref]);
  const outlineItem = wireItemToModel(
    wireItem({
      id: "item_1",
      turnId: "turn_0",
      transcriptKey: "tk_1",
      position: { entry: 1, item: 0 },
      version: 1,
      text: "preview...",
      bodyOmitted: true,
    }),
  );
  const uncachedItem = wireItemToModel(
    wireItem({
      id: "item_2",
      turnId: "turn_0",
      transcriptKey: "tk_2",
      position: { entry: 2, item: 0 },
      version: 1,
      text: "preview 2...",
      bodyOmitted: true,
    }),
  );
  const write: OutlineCacheWrite = {
    hubScope: HUB,
    cacheKey,
    mode: "replace",
    fence,
    sourceAuthority: { bootGeneration: "1", epoch: 1, incarnation: INCARNATION, snapshotLength },
    meta: {
      cacheKey,
      hubScope: HUB,
      hostId: HUB,
      sessionId: ref,
      requestedRefs: [ref],
      resolvedIdentity: { hubScope: HUB, hostId: HUB, sessionId: ref, incarnation: INCARNATION },
      incarnation: INCARNATION,
      bootGeneration: "1",
      epoch: 1,
      snapshotLength,
      outlineComplete: true,
      cachedHeader: {
        ref,
        threadId: `thr_${ref}`,
        name: "Cached Preview",
        modelProvider: "fake",
        model: "fake-model",
        savedAt: 1,
      },
      savedAt: 1,
      accessedAt: 1,
      outlineBytes: 0,
      bodyBytes: 0,
    },
    items: [
      { transcriptKey: "tk_1", position: { entry: 1, item: 0 }, version: 1, item: outlineItem },
      { transcriptKey: "tk_2", position: { entry: 2, item: 0 }, version: 1, item: uncachedItem },
    ],
    turns: [{ turnId: "turn_0", version: 1, metadata: { status: "completed" } }],
  };
  expect(await port.putOutline(write)).toBe("applied");
  if (options.cachedBodyText !== undefined) {
    const fullBody = wireItemToModel(
      wireItem({
        id: "item_1",
        turnId: "turn_0",
        transcriptKey: "tk_1",
        position: { entry: 1, item: 0 },
        version: 1,
        text: options.cachedBodyText,
      }),
    );
    const bodyEntry: CachedItemBody = {
      transcriptKey: "tk_1",
      version: 1,
      item: fullBody,
      encodedBytes: JSON.stringify(fullBody).length,
      accessedAt: 1,
    };
    expect(await port.putBodies(HUB, cacheKey, [bodyEntry], fence, [ref])).toBe("applied");
  }
  return { cacheKey };
}

async function flushUntil(done: () => boolean, maxTurns = 50): Promise<void> {
  for (let i = 0; i < maxTurns && !done(); i += 1) {
    await act(async () => {
      await Promise.resolve();
    });
  }
}

let cache: IndexedDBTranscriptCachePort;
beforeEach(() => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  cache = new IndexedDBTranscriptCachePort({
    indexedDB: new IDBFactory(),
    keyRange: IDBKeyRange,
    databaseName: `thread-claim-${crypto.randomUUID()}`,
  });
  setTranscriptCachePortForTests(cache);
});
afterEach(() => {
  resetThreadsStoreForTests();
  cache.close();
  vi.restoreAllMocks();
});

test("an unmount after a rejected claim never releases another reader's hold", async () => {
  const ref = "ref_claim_guard";
  // The doomed reader mounts while the connection reports ready with no
  // wired client behind it - the latent window: tryStart passes the ready
  // check and calls ensureThread, whose first line throws for the missing
  // client, so the hook's ensure promise rejects and nothing is acquired.
  connectionStore.setState({ state: "ready" });
  const doomed = render(<ClaimingSession ref={ref} />);
  await act(async () => {
    await Promise.resolve();
  });
  expect(foregroundHolds(ref)).toBe(0);

  // A second reader acquires the ref on a real client.
  const b = new FakeClient("ready");
  b.on("thread/read", (params: { requestGeneration?: number }) => readResponse(ref, {}, params.requestGeneration ?? 1));
  b.on("thread/unsubscribe", () => ({}));
  await act(async () => {
    await b.connect();
    connectionStore.getState().connect(b);
  });
  const survivor = render(<ClaimingSession ref={ref} />);
  await vi.waitFor(() => expect(threadsStore.getState().threads.has(ref)).toBe(true));
  expect(foregroundHolds(ref)).toBe(1);

  // Unmounting the doomed reader must not touch the survivor's claim: its
  // ensure rejected, so it never acquired anything to release.
  act(() => {
    doomed.unmount();
  });
  expect(foregroundHolds(ref)).toBe(1);
  expect(threadsStore.getState().threads.has(ref)).toBe(true);

  // The survivor still owns its claim and releases it on its own unmount.
  act(() => {
    survivor.unmount();
  });
  expect(foregroundHolds(ref)).toBe(0);
});

test("mounting useThreadClaim while connecting or reconnecting paints the cached outline and serves cached bodies without holding foreground", async () => {
  for (const state of ["connecting", "reconnecting"] as const) {
    resetConnectionStoreForTests();
    resetThreadsStoreForTests();
    const freshCache = new IndexedDBTranscriptCachePort({
      indexedDB: new IDBFactory(),
      keyRange: IDBKeyRange,
      databaseName: `thread-claim-${state}-${crypto.randomUUID()}`,
    });
    setTranscriptCachePortForTests(freshCache);
    try {
      const ref = `ref_preview_${state}`;
      await seedCachedOutlineWithBody(freshCache, ref, { cachedBodyText: "FULL_CACHED_BODY" });
      const client = new FakeClient(state);
      connectionStore.getState().connect(client);
      expect(connectionStore.getState().state).toBe(state);

      let observedHydrator: ReturnType<typeof useOutlineHydrator>;
      const view = render(
        <ClaimingWithHydrator
          ref={ref}
          onHydrator={(hydrator) => {
            observedHydrator = hydrator;
          }}
        />,
      );
      await waitFor(() => expect(threadsStore.getState().threads.get(ref)?.name).toBe("Cached Preview"));

      const preview = threadsStore.getState().threads.get(ref);
      expect(preview?.status.type).toBe("");
      expect(foregroundHolds(ref)).toBe(0);
      expect(observedHydrator).toBe(outlineHydratorFor(ref));
      expect(observedHydrator).toBeDefined();
      const item1 = preview?.turns[0]?.items.find((item) => item.transcriptKey === "tk_1");
      const item2 = preview?.turns[0]?.items.find((item) => item.transcriptKey === "tk_2");
      expect(item1).toBeDefined();
      expect(item2).toBeDefined();
      if (item1 === undefined || item2 === undefined) throw new Error("missing cached items");
      const hydratedHit = await observedHydrator?.ensureBody(item1);
      const hydratedMiss = await observedHydrator?.ensureBody(item2);
      expect(hydratedHit?.text).toBe("FULL_CACHED_BODY");
      expect(hydratedMiss).toBeUndefined();
      expect(client.calls).toHaveLength(0);

      act(() => {
        view.unmount();
      });
    } finally {
      resetThreadsStoreForTests();
      freshCache.close();
    }
  }
});

test("unmounting a pre-ready cache preview cleans up the preview model and outline session without touching another owner", async () => {
  const ref = "ref_preview_unmount";
  await seedCachedOutlineWithBody(cache, ref, { cachedBodyText: "BODY_A" });
  const client = new FakeClient("connecting");
  connectionStore.getState().connect(client);

  const first = render(<ClaimingSession ref={ref} />);
  await vi.waitFor(() => expect(threadsStore.getState().threads.has(ref)).toBe(true));
  expect(outlineSessionForTests(ref)).toBeDefined();
  expect(foregroundHolds(ref)).toBe(0);

  // A second pre-ready mount shares the preview; unmounting the first keeps it alive.
  const second = render(<ClaimingSession ref={ref} />);
  act(() => {
    first.unmount();
  });
  expect(threadsStore.getState().threads.has(ref)).toBe(true);
  expect(outlineSessionForTests(ref)).toBeDefined();
  expect(foregroundHolds(ref)).toBe(0);

  // Unmounting the last pre-ready reader drops the unconfirmed preview and closes the outline session.
  act(() => {
    second.unmount();
  });
  expect(threadsStore.getState().threads.has(ref)).toBe(false);
  expect(outlineSessionForTests(ref)).toBeUndefined();
  expect(foregroundHolds(ref)).toBe(0);
});

test("transitioning from connecting to ready on an outline peer upgrades the hydrator, sends heldSnapshot, confirms deltaOnly, and commits under a valid fence", async () => {
  const ref = "ref_preview_ready_outline";
  await seedCachedOutlineWithBody(cache, ref, { cachedBodyText: "CACHED_1", snapshotLength: 40 });
  const readCalls: Array<{ itemsView?: string; heldSnapshot?: unknown; requestGeneration?: number }> = [];
  const fetchCalls: Array<{ positions: readonly { entry: number; item: number }[] }> = [];
  const skills = [
    {
      name: "live-skill",
      description: "live skill desc",
      disableModelInvocation: false,
      userInvocable: true,
      available: true,
    },
  ];
  const client = new FakeClient("connecting");
  client.scriptHandshake(outlineInitialize());
  client.on("thread/read", (params) => {
    readCalls.push({
      itemsView: params.itemsView,
      heldSnapshot: params.heldSnapshot,
      requestGeneration: params.requestGeneration,
    });
    const resp = readResponse(ref, { name: "Live Confirmed" }, params.requestGeneration ?? 1);
    resp.snapshot = { incarnation: INCARNATION, length: 41 };
    resp.deltaOnly = true;
    resp.thread.evener.diagnostics = { skills };
    resp.changes = {
      turns: [
        {
          id: "turn_1",
          status: "completed",
          itemsView: "outline",
          version: 1,
          items: [],
        } as Turn,
      ],
      items: [
        wireItem({
          id: "item_3",
          turnId: "turn_1",
          transcriptKey: "tk_3",
          position: { entry: 3, item: 0 },
          text: "delta row",
        }),
      ],
    };
    return resp;
  });
  client.on("evener/thread/history/items/fetch", (params) => {
    fetchCalls.push({ positions: params.positions });
    return {
      items: [
        wireItem({
          id: "item_2",
          turnId: "turn_0",
          transcriptKey: "tk_2",
          position: { entry: 2, item: 0 },
          text: "LIVE_FETCHED_2",
        }),
      ],
    };
  });
  client.on("thread/unsubscribe", () => ({}));
  connectionStore.getState().connect(client);

  let observedHydrator: ReturnType<typeof useOutlineHydrator>;
  const view = render(
    <ClaimingWithHydrator
      ref={ref}
      onHydrator={(hydrator) => {
        observedHydrator = hydrator;
      }}
    />,
  );
  await waitFor(() => expect(threadsStore.getState().threads.get(ref)?.name).toBe("Cached Preview"));
  const offlineHydrator = outlineHydratorFor(ref);
  expect(offlineHydrator).toBeDefined();
  expect(outlineSessionForTests(ref)?.client).toBeUndefined();
  expect(foregroundHolds(ref)).toBe(0);

  act(() => {
    client.emitReady(outlineInitialize());
  });
  await waitFor(() => expect(threadsStore.getState().threads.get(ref)?.status.type).toBe("idle"));
  await settleOutlineWritesForTests();

  expect(foregroundHolds(ref)).toBe(1);
  expect(readCalls).toHaveLength(1);
  expect(readCalls[0]).toMatchObject({
    itemsView: "outline",
    heldSnapshot: { incarnation: INCARNATION, length: 40 },
  });
  expect(threadsStore.getState().threads.get(ref)?.skills).toEqual(skills);
  expect(outlineSessionForTests(ref)?.client).toBe(client);
  expect(outlineHydratorFor(ref)).toBeDefined();
  expect(outlineHydratorFor(ref)).not.toBe(offlineHydrator);
  expect(observedHydrator).toBe(outlineHydratorFor(ref));

  // The upgraded hydrator now fetches previously uncached bodies from the live peer.
  const fetched = await observedHydrator?.ensureBody({
    position: { entry: 2, item: 0 },
    transcriptKey: "tk_2",
    version: 1,
  });
  expect(fetched?.text).toBe("LIVE_FETCHED_2");
  expect(fetchCalls).toHaveLength(1);

  // The delta committed under a valid fence, updating the durable outline snapshot.
  const stored = await cache.getSessionByRef(HUB, ref);
  expect(stored.session?.meta.snapshotLength).toBe(41);
  expect(stored.session?.items.some((row) => row.transcriptKey === "tk_3")).toBe(true);

  act(() => {
    view.unmount();
  });
  expect(foregroundHolds(ref)).toBe(0);
});

test("transitioning from connecting to ready on a legacy peer replaces the cache preview with a full-view read", async () => {
  const ref = "ref_preview_ready_legacy";
  await seedCachedOutlineWithBody(cache, ref, { cachedBodyText: "CACHED_1" });
  const readCalls: Array<{ itemsView?: string; heldSnapshot?: unknown }> = [];
  const client = new FakeClient("connecting");
  client.on("thread/read", (params) => {
    readCalls.push({ itemsView: params.itemsView, heldSnapshot: params.heldSnapshot });
    return readResponse(
      ref,
      {
        name: "Legacy Live",
        turns: [
          {
            id: "turn_legacy",
            status: "completed",
            itemsView: "full",
            version: 1,
            items: [
              wireItem({
                id: "item_legacy",
                turnId: "turn_legacy",
                transcriptKey: "tk_legacy",
                text: "LEGACY_FULL_BODY",
              }),
            ],
          } as Turn,
        ],
      },
      params.requestGeneration ?? 1,
    );
  });
  client.on("thread/unsubscribe", () => ({}));
  connectionStore.getState().connect(client);

  const view = render(<ClaimingSession ref={ref} />);
  await vi.waitFor(() => expect(threadsStore.getState().threads.get(ref)?.name).toBe("Cached Preview"));
  expect(outlineSessionForTests(ref)).toBeDefined();

  act(() => {
    client.emitReady();
  });
  await vi.waitFor(() => expect(threadsStore.getState().threads.get(ref)?.name).toBe("Legacy Live"));

  expect(readCalls).toHaveLength(1);
  expect(readCalls[0]?.itemsView).toBe("full");
  expect(readCalls[0]?.heldSnapshot).toBeUndefined();
  expect(threadsStore.getState().threads.get(ref)?.turns[0]?.items[0]?.text).toBe("LEGACY_FULL_BODY");
  expect(outlineSessionForTests(ref)).toBeUndefined();
  expect(outlineHydratorFor(ref)).toBeUndefined();

  act(() => {
    view.unmount();
  });
});

test("clearing cached sessions or deleting a ref drops active pre-ready previews and suppresses new ones", async () => {
  const clearRef = "ref_preview_clear";
  const deleteRef = "ref_preview_delete";
  const blockedRef = "ref_preview_blocked";
  await seedCachedOutlineWithBody(cache, clearRef);
  await seedCachedOutlineWithBody(cache, deleteRef);
  await seedCachedOutlineWithBody(cache, blockedRef);

  const client = new FakeClient("connecting");
  connectionStore.getState().connect(client);

  // Active preview is dropped when Clear commits.
  const clearView = render(<ClaimingSession ref={clearRef} />);
  await vi.waitFor(() => expect(threadsStore.getState().threads.has(clearRef)).toBe(true));
  expect(outlineSessionForTests(clearRef)).toBeDefined();
  expect(await clearCachedSessions()).toEqual({ committed: true });
  expect(threadsStore.getState().threads.has(clearRef)).toBe(false);
  expect(outlineSessionForTests(clearRef)).toBeUndefined();
  act(() => {
    clearView.unmount();
  });

  // Re-seed for deletion tests after Clear.
  await seedCachedOutlineWithBody(cache, deleteRef);
  await seedCachedOutlineWithBody(cache, blockedRef);

  // Active preview is dropped when its ref is deleted, preserving deletedRefs.
  const deleteView = render(<ClaimingSession ref={deleteRef} />);
  await vi.waitFor(() => expect(threadsStore.getState().threads.has(deleteRef)).toBe(true));
  expect(outlineSessionForTests(deleteRef)).toBeDefined();
  act(() => {
    markCacheSessionsDeleted([deleteRef]);
  });
  expect(threadsStore.getState().threads.has(deleteRef)).toBe(false);
  expect(outlineSessionForTests(deleteRef)).toBeUndefined();
  expect(threadsStore.getState().deletedRefs.has(deleteRef)).toBe(true);
  act(() => {
    deleteView.unmount();
  });

  // A deleted ref mounting before readiness never reads or paints from cache.
  markCacheSessionsDeleted([blockedRef]);
  const getSessionSpy = vi.spyOn(cache, "getSessionByRef");
  await previewCachedThread(blockedRef);
  releaseCachedThreadPreview(blockedRef);
  const blockedView = render(<ClaimingSession ref={blockedRef} />);
  expect(getSessionSpy).not.toHaveBeenCalled();
  expect(threadsStore.getState().threads.has(blockedRef)).toBe(false);
  expect(outlineSessionForTests(blockedRef)).toBeUndefined();
  act(() => {
    blockedView.unmount();
  });
});

test("a reader mounted during reconnect and unmounted before readiness releases nothing", async () => {
  const ref = "ref_claim_reconnect";
  const owner = connectReadyFakeClient((fake) => {
    fake.on("thread/read", (params: { requestGeneration?: number }) =>
      readResponse(ref, {}, params.requestGeneration ?? 1),
    );
    fake.on("thread/unsubscribe", () => ({}));
  });
  const holder = render(<ClaimingSession ref={ref} />);
  await vi.waitFor(() => expect(threadsStore.getState().threads.has(ref)).toBe(true));
  expect(foregroundHolds(ref)).toBe(1);

  // The connection drops: a second reader mounts into the reconnect window
  // and unmounts before readiness ever returns. It never called ensureThread,
  // so its cleanup must not touch the owner's hold.
  act(() => {
    owner.emitStateChange("closed");
  });
  const transient = render(<ClaimingSession ref={ref} />);
  expect(connectionStore.getState().state).not.toBe("ready");
  act(() => {
    transient.unmount();
  });
  expect(foregroundHolds(ref)).toBe(1);
  expect(threadsStore.getState().threads.has(ref)).toBe(true);

  act(() => {
    holder.unmount();
  });
  expect(foregroundHolds(ref)).toBe(0);
});

test("a claim that acquires still releases on unmount", async () => {
  const ref = "ref_claim_release";
  connectReadyFakeClient((fake) => {
    fake.on("thread/read", (params: { requestGeneration?: number }) =>
      readResponse(ref, {}, params.requestGeneration ?? 1),
    );
    fake.on("thread/unsubscribe", () => ({}));
  });
  const holder = render(<ClaimingSession ref={ref} />);
  await flushUntil(() => threadsStore.getState().threads.has(ref));
  expect(foregroundHolds(ref)).toBe(1);

  act(() => {
    holder.unmount();
  });
  expect(foregroundHolds(ref)).toBe(0);
});
