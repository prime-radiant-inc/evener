import type { AnyNotification, ThreadItem, ThreadReadResponse } from "@evener/appwire-client";
import { currentRead } from "@evener/appwire-client/testing/currentTranscript";
import { deferred } from "@evener/appwire-client/testing/deferred";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { IDBFactory, IDBKeyRange } from "fake-indexeddb";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { DEFAULT_BACKGROUND_TRANSCRIPT_OPTIONS } from "./backgroundTranscriptOptions";
import { IndexedDBTranscriptCachePort } from "./indexedDBTranscriptCache";
import { MutationOutboxIndexedDB } from "./mutationOutboxIndexedDB";
import { SESSION_CACHE_DATABASE_NAME } from "./sessionCacheSchema";

const ref = "local:identity-regression";
const tabs: Array<{
  threads: typeof import("./threads");
  outline: typeof import("./outlineTranscriptSync");
  connection: typeof import("./connection");
  port: IndexedDBTranscriptCachePort;
}> = [];
const ports: IndexedDBTranscriptCachePort[] = [];
let factory: IDBFactory;

beforeEach(() => {
  factory = new IDBFactory();
  vi.stubGlobal("indexedDB", factory);
  vi.stubGlobal("IDBKeyRange", IDBKeyRange);
});
afterEach(() => {
  for (const tab of tabs.splice(0)) {
    tab.threads.resetThreadsStoreForTests();
    tab.connection.connectionStore.setState({ client: null, state: "idle" });
  }
  for (const port of ports.splice(0)) port.close();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  vi.resetModules();
});

function item(entry: number): ThreadItem {
  return {
    id: `row-${entry}`,
    transcriptKey: `row-${entry}`,
    turnId: "turn_1",
    type: "agentMessage",
    text: `body-${entry}`,
    position: { entry, item: 0 },
    version: entry,
  };
}

function read(length = 1): ThreadReadResponse {
  const response = currentRead(ref);
  return {
    ...response,
    olderCursor: undefined,
    overlay: [],
    snapshot: { incarnation: "inc-1", length },
    thread: {
      ...response.thread,
      turns: [{ id: "turn_1", status: "completed", itemsView: "full", version: length, items: [item(length)] }],
    },
  };
}

function _suffix(entry: number): AnyNotification {
  return {
    method: "history/updated",
    params: {
      ref,
      threadId: read().thread.id,
      bootGeneration: "1",
      epoch: 1,
      snapshot: { incarnation: "inc-1", length: entry },
      items: [item(entry)],
    },
  };
}

async function openTab(hydrate = true, mutationStorage?: MutationOutboxIndexedDB) {
  // Separate module graphs model separate browser lifetimes, not the isolated
  // fixture route. Both ordinary stores use the same IndexedDB factory/name.
  vi.resetModules();
  const threads = await import("./threads");
  const outline = await import("./outlineTranscriptSync");
  const connection = await import("./connection");
  const { setCacheChannelFactoryForTests } = await import("./cacheLifetime");
  threads.resetThreadsStoreForTests();
  if (mutationStorage) threads.setMutationStorageForTests(mutationStorage);
  setCacheChannelFactoryForTests(() => null);
  const port = new IndexedDBTranscriptCachePort({
    databaseName: SESSION_CACHE_DATABASE_NAME,
    indexedDB: factory,
    keyRange: IDBKeyRange,
  });
  ports.push(port);
  outline.setTranscriptCachePortForTests(port);
  const client = new FakeClient("ready");
  client.scriptHandshake({ features: { historyOutlineV1: true, threadTurnsList: true } } as never);
  client.on("thread/read", (params) => ({ ...read(), requestGeneration: params.requestGeneration }));
  client.on("thread/unsubscribe", () => ({}));
  connection.connectionStore.getState().connect(client);
  const tab = { threads, outline, connection, client, port };
  tabs.push(tab);
  if (hydrate) {
    await threads.threadsStore.getState().ensureThread(ref);
    await threads.settleEntryTranscriptForTests(ref);
  }
  return tab;
}

it("unsubscribes after background release and pane close before initial hydration settles", async () => {
  const tab = await openTab(false);
  const gate = deferred<void>();
  const entered = deferred<void>();
  let reads = 0;
  // The first subscribe stays on the wire until the pane is gone, so the
  // release has to retire the acquisition and still tear the membership down
  // once the answer lands.
  tab.client.on("thread/read", async (params) => {
    if (reads++ === 0) {
      entered.resolve();
      await gate.promise;
    }
    return { ...read(), requestGeneration: params.requestGeneration };
  });
  const pane = tab.threads.threadsStore.getState().ensureThread(ref);
  await entered.promise;
  const background = tab.threads.acquireBackgroundThread(ref);
  try {
    await background.release();
    expect(tab.client.calls.filter((call) => call.method === "thread/unsubscribe")).toHaveLength(0);
    tab.threads.threadsStore.getState().releaseThread(ref);
    gate.resolve(undefined);
    await vi.waitFor(() =>
      expect(tab.client.calls.filter((call) => call.method === "thread/unsubscribe")).toHaveLength(1),
    );
  } finally {
    gate.resolve(undefined);
    await pane;
    await background.ready;
  }
});

it("same-client reconnect replaces hydrations held at cache authorities and retires outgoing queued work", async () => {
  const tab = await openTab(false);
  const refs = [ref, "local:reconnect-two", "local:reconnect-queued"];
  const held = deferred<void>();
  let heldReads = 0;
  const reads: string[] = [];
  let active = 0;
  let maximum = 0;
  tab.client.on("thread/read", async (params) => {
    const target = params.ref!;
    reads.push(target);
    maximum = Math.max(maximum, ++active);
    try {
      if (heldReads < 2) {
        heldReads += 1;
        await held.promise;
      }
      const response = currentRead(target);
      return {
        ...response,
        olderCursor: undefined,
        overlay: [],
        snapshot: { incarnation: "inc-1", length: 6 },
        thread: { ...response.thread, turns: read(6).thread.turns },
        requestGeneration: params.requestGeneration,
      };
    } finally {
      active -= 1;
    }
  });
  const backgrounds = refs.map((target) => tab.threads.acquireBackgroundThread(target));
  try {
    await vi.waitFor(() => expect(reads).toEqual(refs.slice(0, 2)));
    expect(tab.threads.backgroundTranscriptSnapshotForTests().networkHydrations).toBe(2);
    expect(tab.threads.backgroundTranscriptSnapshotForTests().queuedHydrationRefs).toEqual([refs[2]]);
    // Deliberately no disconnected residency transition, only this client's onReady.
    tab.client.emitStateChange("reconnecting");
    tab.client.emitReady();
    expect(tab.threads.backgroundTranscriptSnapshotForTests().networkHydrations).toBe(2);
    expect(reads).toEqual(refs.slice(0, 2));
    held.resolve();
    await vi.waitFor(() => {
      for (const target of refs) expect(tab.threads.threadsStore.getState().threads.has(target)).toBe(true);
    });
    expect(reads).toHaveLength(5);
    expect(new Set(reads)).toEqual(new Set([...refs.slice(0, 2), ...refs]));
    expect(maximum).toBeLessThanOrEqual(DEFAULT_BACKGROUND_TRANSCRIPT_OPTIONS.networkHydrations);
    for (const target of refs) {
      await tab.threads.settleEntryTranscriptForTests(target);
      const session = tab.outline.outlineSessionForTests(target);
      const stored = await tab.port.getSession(tab.outline.transcriptCacheHubScope(), session!.cacheKey);
      const storedTexts = stored.session?.items.map((row) => row.item.text) ?? [];
      expect(storedTexts).toContain("body-6");
      expect(storedTexts).not.toContain("body-2");
    }
  } finally {
    held.resolve();
    await Promise.all(backgrounds.map((background) => background.release()));
  }
});

it("rejects a pre-deletion hydration and repopulates only from a subsequent source read", async () => {
  const tab = await openTab();
  const session = tab.outline.outlineSessionForTests(ref)!;
  const historyKey = session.cacheKey;
  const hubScope = tab.outline.transcriptCacheHubScope();
  expect((await tab.port.getSession(hubScope, historyKey)).session?.items.map((row) => row.transcriptKey)).toEqual([
    "row-1",
  ]);
  const reply = deferred<ThreadReadResponse>();
  const entered = deferred<void>();
  tab.client.on("thread/read", async (params) => {
    entered.resolve();
    return { ...(await reply.promise), requestGeneration: params.requestGeneration };
  });
  tab.client.emitNotification({ method: "evener/thread/resync", params: { ref, threadId: read().thread.id } });
  await entered.promise;
  await tab.port.deleteSessionsByRefs(hubScope, [ref]);
  expect((await tab.port.getSession(hubScope, historyKey)).session).toBeUndefined();
  reply.resolve(read(2));
  await tab.threads.settleEntryTranscriptForTests(ref);
  // The pre-deletion write is attempted through its captured fence and
  // rejected: the durable session stays gone.
  expect((await tab.port.getSession(hubScope, historyKey)).session).toBeUndefined();

  const readsBefore = tab.client.calls.filter((call) => call.method === "thread/read").length;
  tab.client.on("thread/read", (params) => ({ ...read(3), requestGeneration: params.requestGeneration }));
  tab.client.emitNotification({ method: "evener/thread/resync", params: { ref, threadId: read().thread.id } });
  await tab.threads.settleEntryTranscriptForTests(ref);
  const reads = tab.client.calls.filter((call) => call.method === "thread/read");
  expect(reads).toHaveLength(readsBefore + 1);
  const repopulated = tab.outline.outlineSessionForTests(ref);
  const stored = await tab.port.getSession(hubScope, repopulated!.cacheKey);
  // The deleted predecessor cannot support a delta. Only a fresh window
  // can seed the cache under the post-deletion generation.
  expect(reads.at(-1)?.params).not.toHaveProperty("heldSnapshot");
  expect(stored.session?.items.map((row) => row.transcriptKey)).toContain("row-3");
});

it("keeps a delivered mutation held across a delta resync", async () => {
  const storage = new MutationOutboxIndexedDB({
    indexedDB: factory,
    databaseName: "delta-authority-outbox",
    createMutationId: () => "m-held-delivered",
  });
  const tab = await openTab(true, storage);
  // The held row records the delivery after the opening read: the delta that
  // follows repeats none of the held rows.
  tab.client.emitNotification({
    method: "history/updated",
    params: {
      ref,
      threadId: read().thread.id,
      bootGeneration: "1",
      epoch: 1,
      snapshot: { incarnation: "inc-1", length: 1 },
      items: [{ ...item(1), clientMutationId: "m-held-delivered", version: 2 }],
    },
  });
  await tab.threads.settleEntryTranscriptForTests(ref);
  await storage.enqueueIntent({
    targetRef: ref,
    method: "turn/queue",
    payload: { ref, input: [{ type: "text", text: "hello" }] },
    attachments: [],
    optimisticDisplay: { text: "hello" },
  });
  await storage.markUnknown("m-held-delivered", "blockedUnknown");
  const restore = vi.spyOn(storage, "restoreProvenAbsent");
  let reads = 0;
  tab.client.on("thread/read", (params) => {
    reads += 1;
    const delta = read(2);
    return {
      ...delta,
      requestGeneration: params.requestGeneration,
      deltaOnly: true,
      changes: { turns: [], items: [] },
      thread: {
        ...delta.thread,
        evener: { ...delta.thread.evener, mutationStateAuthoritative: true },
        turns: [],
      },
    } as ThreadReadResponse;
  });
  expect(
    tab.threads.threadsStore
      .getState()
      .threads.get(ref)
      ?.history?.turns.flatMap((turn) => turn.items.map((row) => row.id)),
  ).toContain("row-1");

  tab.client.emitNotification({ method: "evener/thread/resync", params: { ref, threadId: read().thread.id } });
  await vi.waitFor(() => expect(reads).toBe(1));
  await vi.waitFor(() => expect(restore).toHaveBeenCalled());
  const [restoreRef, authoritative] = restore.mock.calls[0] ?? [];
  expect(restoreRef).toBe(ref);
  // The delta repeated none of the held rows, so the held identity is what
  // keeps the delivered entry from reading as proven absent.
  expect([...(authoritative ?? [])]).toContain("m-held-delivered");
  // And with the held identity proven present, the row retires as delivered
  // instead of being reopened for a duplicate dispatch.
  expect(await storage.getOutbox("m-held-delivered")).toBeUndefined();
});
