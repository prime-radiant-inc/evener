// The v5 transcript cache's store seam: the cached-shell load path, the
// cross-tab deletion and clear fences, the Settings count/clear actions, and
// the bounded lookup that keeps a stalled IndexedDB open from stalling an
// open. The v4 entry-cache machinery (repository, coverage ranges, recorded
// authority) is retired; these tests exercise the durable v5 stores through
// the same public seams the app uses.
import "fake-indexeddb/auto";
import type {
  CachedOutlineItem,
  CachedSessionMeta,
  CachedTurnScalars,
  CacheSourceAuthority,
  OutlineCacheWrite,
  ThreadItem,
  ThreadItemPosition,
  ThreadReadResponse,
} from "@evener/appwire-client";
import { wireItemToModel } from "@evener/appwire-client";
import { deferred } from "@evener/appwire-client/testing/deferred";
import type { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { connectReadyFakeClient } from "../testing/connectionTestUtils";
import { setCacheChannelFactoryForTests } from "./cacheLifetime";
import { resetConnectionStoreForTests } from "./connection";
import { IndexedDBTranscriptCachePort } from "./indexedDBTranscriptCache";
import {
  openCachedOutline,
  outlineCacheKey,
  outlineSessionForTests,
  resetOutlineTranscriptSyncForTests,
  setTranscriptCachePortForTests,
  transcriptCacheHubScope,
} from "./outlineTranscriptSync";
import { deleteIndexedDatabase, neverSettlingFactory, nextRealTask } from "./testing/stalledIndexedDB";
import {
  clearCachedSessions,
  countCachedSessions,
  markCacheSessionsDeleted,
  putThreadModel,
  resetThreadsStoreForTests,
  settleEntryTranscriptForTests,
  threadsStore,
} from "./threads";

const HUB = transcriptCacheHubScope();
const INCARNATION = "inc-1";

function position(entry: number, item = 0): ThreadItemPosition {
  return { entry, item };
}

function authority(overrides: Partial<CacheSourceAuthority> = {}): CacheSourceAuthority {
  return { bootGeneration: "1", epoch: 1, incarnation: INCARNATION, snapshotLength: 40, ...overrides };
}

function messageItem(ref: string, text: string): ThreadItem {
  return {
    type: "agentMessage",
    id: `item_${ref}`,
    transcriptKey: `transcript_${ref}`,
    turnId: "turn_seed",
    position: position(1),
    version: 1,
    text,
  } as ThreadItem;
}

function sessionMeta(ref: string, cacheKey: string): CachedSessionMeta {
  return {
    cacheKey,
    hubScope: HUB,
    hostId: HUB,
    sessionId: ref,
    requestedRefs: [ref],
    resolvedIdentity: { hubScope: HUB, hostId: HUB, sessionId: ref, incarnation: INCARNATION },
    incarnation: INCARNATION,
    bootGeneration: "1",
    epoch: 1,
    snapshotLength: 40,
    outlineComplete: true,
    oldestOutlinePosition: position(1),
    cachedHeader: {
      ref,
      threadId: `thr_${ref}`,
      name: "Cached",
      modelProvider: "fake",
      model: "fake-model",
      savedAt: 1,
    },
    savedAt: 1,
    accessedAt: 1,
    outlineBytes: 0,
    bodyBytes: 0,
  };
}

function outlineItem(ref: string): CachedOutlineItem {
  return {
    transcriptKey: `transcript_${ref}`,
    position: position(1),
    version: 1,
    item: wireItemToModel(messageItem(ref, "cached body")),
  };
}

function turn(_ref: string): CachedTurnScalars {
  return { turnId: "turn_seed", version: 1, metadata: { status: "completed" } };
}

async function seedSession(port: IndexedDBTranscriptCachePort, ref: string, keyRef = ref): Promise<OutlineCacheWrite> {
  const cacheKey = outlineCacheKey(HUB, keyRef, INCARNATION);
  const write: OutlineCacheWrite = {
    hubScope: HUB,
    cacheKey,
    mode: "replace",
    fence: await port.readFence(HUB, [ref]),
    sourceAuthority: authority(),
    meta: sessionMeta(ref, cacheKey),
    items: [outlineItem(ref)],
    turns: [turn(ref)],
  };
  expect(await port.putOutline(write)).toBe("applied");
  return write;
}

function outlineFeatureInitialize(): never {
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
  } as never;
}

function connectOutlineClient(configure?: (fake: FakeClient) => void): FakeClient {
  return connectReadyFakeClient((fake) => {
    fake.scriptHandshake(outlineFeatureInitialize());
    configure?.(fake);
  });
}

function readResponse(ref: string, requestGeneration?: number): ThreadReadResponse {
  const item = {
    type: "agentMessage",
    id: `wire_${ref}`,
    transcriptKey: `wire_transcript_${ref}`,
    turnId: "turn_wire",
    position: position(1),
    version: 1,
    text: "from the wire",
  };
  return {
    thread: {
      id: `thr_${ref}`,
      sessionId: `sess_${ref}`,
      preview: "",
      ephemeral: false,
      modelProvider: "fake",
      createdAt: 1,
      updatedAt: 1,
      status: { type: "idle" },
      cwd: "/w/p",
      cliVersion: "test",
      source: "evener",
      name: "Wire",
      turns: [
        {
          id: "turn_wire",
          itemsView: "full",
          status: "completed",
          version: 1,
          items: [item as never],
        },
      ],
      evener: {
        ref,
        capabilities: {
          send: false,
          steer: false,
          interrupt: false,
          compact: false,
          clear: false,
          forkFromTurn: false,
          shutdown: false,
          changeModel: false,
          changeVisionModel: false,
          queue: false,
          goal: false,
          sharedNotes: false,
          rename: false,
        },
        queue: { revision: 0 },
      },
    },
    requestGeneration,
    bootGeneration: "1",
    epoch: 1,
    snapshot: { incarnation: INCARNATION, length: 40 },
  } as ThreadReadResponse;
}

afterEach(() => {
  resetOutlineTranscriptSyncForTests();
  vi.useRealTimers();
  vi.restoreAllMocks();
});

beforeEach(() => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  resetOutlineTranscriptSyncForTests();
});

describe("Settings cache seam", () => {
  it("counts and clears v5 sessions through the port without any cache-in-use guard", async () => {
    const name = `session-cache-settings-${crypto.randomUUID()}`;
    const port = new IndexedDBTranscriptCachePort({ databaseName: name });
    setTranscriptCachePortForTests(port);
    try {
      await seedSession(port, "local:one");
      await seedSession(port, "local:two");
      expect(await countCachedSessions()).toBe(2);
      expect(await clearCachedSessions()).toEqual({ committed: true });
      expect(await countCachedSessions()).toBe(0);
    } finally {
      await deleteIndexedDatabase(name);
    }
  });
});

describe("cross-tab cache fences", () => {
  const CACHE_CHANNEL_NAME = "evener.session-cache.v1";

  class TestBroadcastChannel extends EventTarget {
    constructor(
      readonly name: string,
      private readonly peers: Set<TestBroadcastChannel>,
      private readonly onPosted?: (message: unknown) => void,
    ) {
      super();
      this.peers.add(this);
    }

    postMessage(message: unknown): void {
      this.onPosted?.(message);
      for (const peer of this.peers) {
        if (peer !== this && peer.name === this.name) {
          peer.dispatchEvent(new MessageEvent("message", { data: message }));
        }
      }
    }

    close(): void {
      this.peers.delete(this);
    }
  }

  function installTestCacheChannel(): { peer: { post(message: unknown): void }; posted: unknown[] } {
    const peers = new Set<TestBroadcastChannel>();
    const posted: unknown[] = [];
    const peer = new TestBroadcastChannel(CACHE_CHANNEL_NAME, peers);
    setCacheChannelFactoryForTests(
      (name: string) =>
        new TestBroadcastChannel(name, peers, (message: unknown) => {
          posted.push(message);
        }) as unknown as BroadcastChannel,
    );
    return { peer: { post: (message: unknown) => peer.postMessage(message) }, posted };
  }

  async function seedForChannel(): Promise<{
    port: IndexedDBTranscriptCachePort;
    name: string;
    ref: string;
  }> {
    const name = `session-cache-channel-${crypto.randomUUID()}`;
    const port = new IndexedDBTranscriptCachePort({ databaseName: name });
    setTranscriptCachePortForTests(port);
    const ref = "local:channel";
    await seedSession(port, ref);
    return { port, name, ref };
  }

  it("ignores wrong versions, malformed payloads and its own source id, and heals rows on a valid deletion", async () => {
    const { port, name, ref } = await seedForChannel();
    try {
      const { peer, posted } = installTestCacheChannel();
      markCacheSessionsDeleted(["local:source-id"]);
      const own = posted[0] as { sourceId: string };
      const message = { version: 1, sourceId: "peer", kind: "deletion", refs: [ref] };
      for (const invalid of [
        null,
        { ...message, version: 2 },
        { ...message, sourceId: "" },
        { ...message, sourceId: undefined },
        { ...message, sourceId: own.sourceId },
        { ...message, kind: "unknown" },
        { ...message, refs: ref },
        { version: 1, sourceId: "peer", kind: "clear", epoch: "1" },
      ])
        peer.post(invalid);
      expect(threadsStore.getState().cacheLifetimes.get(ref)?.suppressed).toBeUndefined();
      expect((await port.getSessionByRef(HUB, ref)).session).toBeDefined();
      peer.post(message);
      await vi.waitFor(async () => expect((await port.getSessionByRef(HUB, ref)).session).toBeUndefined());
      expect(threadsStore.getState().cacheLifetimes.get(ref)?.suppressed).toBe(true);
    } finally {
      await deleteIndexedDatabase(name);
    }
  });

  it("deletes locally with no BroadcastChannel and nothing throws", async () => {
    const { port, name, ref } = await seedForChannel();
    try {
      setCacheChannelFactoryForTests(() => null);
      markCacheSessionsDeleted([ref]);
      await vi.waitFor(async () => expect((await port.getSessionByRef(HUB, ref)).session).toBeUndefined());
      expect(threadsStore.getState().deletedRefs.has(ref)).toBe(true);
    } finally {
      await deleteIndexedDatabase(name);
    }
  });

  it("fences a cached open and a pre-clear write against a sibling tab's committed clear", async () => {
    const { port, name, ref } = await seedForChannel();
    const fake = connectOutlineClient();
    try {
      expect((await openCachedOutline(fake, ref))?.session).toBeDefined();
      const beforeClear = await port.readFence(HUB, [ref]);
      expect(await port.clear(HUB)).toMatchObject({ committed: true });
      // The post-clear open may still return the live fence, but it cannot
      // paint a session or model the cache no longer holds.
      const reopened = await openCachedOutline(fake, ref);
      expect(reopened?.session).toBeUndefined();
      expect(reopened?.model).toBeUndefined();
      const write = await seedWrite(port, ref, beforeClear);
      expect(await port.putOutline(write)).toBe("stale-fence");
    } finally {
      await deleteIndexedDatabase(name);
    }
  });

  async function seedWrite(
    _port: IndexedDBTranscriptCachePort,
    ref: string,
    fence: OutlineCacheWrite["fence"],
  ): Promise<OutlineCacheWrite> {
    const cacheKey = outlineCacheKey(HUB, ref, INCARNATION);
    return {
      hubScope: HUB,
      cacheKey,
      mode: "replace",
      fence,
      sourceAuthority: authority(),
      meta: sessionMeta(ref, cacheKey),
      items: [outlineItem(ref)],
      turns: [turn(ref)],
    };
  }
});

describe("cached shell load seam", () => {
  it("validates a foreground preview before its hourly recency write", async () => {
    const name = `session-cache-recency-${crypto.randomUUID()}`;
    let now = 1;
    const port = new IndexedDBTranscriptCachePort({ databaseName: name, now: () => now });
    setTranscriptCachePortForTests(port);
    const ref = "local:hourly";
    try {
      await seedSession(port, ref);
      now += 60 * 60 * 1000;
      const puts = vi.spyOn(IDBObjectStore.prototype, "put");
      const preview = await openCachedOutline(undefined, ref, { readerOpened: true });
      expect(preview?.model?.turns[0]?.items[0]?.id).toBe(`item_${ref}`);
      expect(puts).not.toHaveBeenCalled();
      await nextRealTask();
      expect((await port.getSessionByRef(HUB, ref)).session?.meta.accessedAt).toBe(now);
      expect(puts).toHaveBeenCalledTimes(1);
    } finally {
      await deleteIndexedDatabase(name);
    }
  });

  it("a miss arms the ordinary cold hydration with no heldSnapshot", async () => {
    const name = `session-cache-miss-${crypto.randomUUID()}`;
    setTranscriptCachePortForTests(new IndexedDBTranscriptCachePort({ databaseName: name }));
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", (params) => readResponse(params.ref ?? "local:cold", params.requestGeneration));
    });
    try {
      await threadsStore.getState().ensureThread("local:cold");
      const call = fake.calls.find((c) => c.method === "thread/read");
      expect((call?.params as { heldSnapshot?: unknown } | undefined)?.heldSnapshot).toBeUndefined();
    } finally {
      await deleteIndexedDatabase(name);
    }
  });

  it("bounds a stalled cache open and a later open recovers the stored outline", async () => {
    const stalledName = `session-cache-stalled-${crypto.randomUUID()}`;
    const recoverName = `session-cache-recover-${crypto.randomUUID()}`;
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const wedged = new IndexedDBTranscriptCachePort({
      indexedDB: neverSettlingFactory(),
      databaseName: stalledName,
    });
    setTranscriptCachePortForTests(wedged);
    const stalledClient = connectOutlineClient((client) => {
      client.on("thread/read", (params) => readResponse(params.ref ?? "local:stalled", params.requestGeneration));
    });
    try {
      // The wedged open never settles; the ordinary read proceeds without it
      // and publishes the wire answer.
      const opening = threadsStore.getState().ensureThread("local:stalled");
      await vi.advanceTimersByTimeAsync(15_000);
      await opening;
      const stalledReads = stalledClient.calls.filter((call) => call.method === "thread/read");
      expect(stalledReads).toHaveLength(1);
      expect(stalledReads[0]?.params).not.toHaveProperty("heldSnapshot");
      expect(threadsStore.getState().threads.get("local:stalled")?.name).toBe("Wire");
    } finally {
      wedged.close();
      vi.useRealTimers();
    }

    resetThreadsStoreForTests();
    resetOutlineTranscriptSyncForTests();
    resetConnectionStoreForTests();
    const recovered = new IndexedDBTranscriptCachePort({ databaseName: recoverName });
    setTranscriptCachePortForTests(recovered);
    const ref = "local:recovered";
    const seeded = await seedSession(recovered, ref);
    const parked = deferred<ThreadReadResponse>();
    const entered = deferred<number | undefined>();
    const recoveredClient = connectOutlineClient((client) => {
      client.on("thread/read", (params) => {
        entered.resolve(params.requestGeneration);
        return parked.promise;
      });
    });
    try {
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
      const opening = threadsStore.getState().ensureThread(ref);
      const generation = await entered.promise;
      expect(threadsStore.getState().threads.get(ref)).toBeDefined();
      // The cached shell paints before the parked read answers, which is the
      // recovery the stalled lookup could not perform.
      expect(threadsStore.getState().threads.get(ref)?.name).toBe(seeded.meta.cachedHeader?.name);
      parked.resolve({ ...readResponse(ref, generation), replacedHeldHistory: true });
      await opening;
      await settleEntryTranscriptForTests(ref);
      expect(outlineSessionForTests(ref)?.cacheKey).toBe(seeded.cacheKey);
      // The cached window painted before the read landed; the authoritative
      // answer then publishes the source's own window.
      const reads = recoveredClient.calls.filter((call) => call.method === "thread/read");
      expect(reads).toHaveLength(1);
      expect(reads[0]?.params).toMatchObject({ heldSnapshot: { incarnation: INCARNATION, length: 40 } });
      expect(threadsStore.getState().threads.get(ref)?.turns[0]?.items[0]?.id).toBe(`wire_${ref}`);
    } finally {
      await deleteIndexedDatabase(recoverName);
      await deleteIndexedDatabase(stalledName);
    }
  });

  it.each([true, false])("a complete cached outline still reads live fields (matching key: %s)", async (matches) => {
    const name = `session-cache-live-fields-${crypto.randomUUID()}`;
    const port = new IndexedDBTranscriptCachePort({ databaseName: name });
    setTranscriptCachePortForTests(port);
    const ref = "local:live-fields";
    await seedSession(port, ref, matches ? ref : "local:other");
    const skills = [
      {
        name: "cascade-source",
        description: "test skill",
        disableModelInvocation: false,
        userInvocable: true,
        available: true,
      },
    ];
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", (params) => {
        const response = readResponse(params.ref ?? ref, params.requestGeneration);
        response.thread.evener.diagnostics = { skills };
        return response;
      });
    });
    try {
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
      await threadsStore.getState().ensureThread(ref);
      const calls = fake.calls.filter((c) => c.method === "thread/read");
      expect(calls).toHaveLength(1);
      if (matches) expect(calls[0]?.params).toMatchObject({ heldSnapshot: { incarnation: INCARNATION, length: 40 } });
      else expect(calls[0]?.params).not.toHaveProperty("heldSnapshot");
      expect(threadsStore.getState().threads.get(ref)?.skills).toEqual(skills);
    } finally {
      await deleteIndexedDatabase(name);
    }
  });

  it("a display painted from the durable cache still confirms against the source", async () => {
    const name = `session-cache-cache-painted-${crypto.randomUUID()}`;
    const port = new IndexedDBTranscriptCachePort({ databaseName: name });
    setTranscriptCachePortForTests(port);
    const ref = "local:cache-painted";
    await seedSession(port, ref);
    const skills = [
      {
        name: "cascade-source",
        description: "test skill",
        disableModelInvocation: false,
        userInvocable: true,
        available: true,
      },
    ];
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", (params) => {
        const response = readResponse(params.ref ?? ref, params.requestGeneration);
        response.thread.evener.diagnostics = { skills };
        return response;
      });
    });
    try {
      // A background watcher paints the complete outline before the pane's
      // foreground claim starts. The cached model carries bodies but no live
      // status, and it cannot answer live-only session fields.
      const opened = await openCachedOutline(fake, ref);
      if (opened?.model === undefined) throw new Error("cached outline produced no model");
      putThreadModel(ref, opened.model);
      expect(threadsStore.getState().threads.get(ref)?.history).toBeDefined();
      expect(threadsStore.getState().threads.get(ref)?.status.type).toBe("");
      await threadsStore.getState().ensureThread(ref);
      const call = fake.calls.find((c) => c.method === "thread/read");
      expect(call).toBeDefined();
      expect(threadsStore.getState().threads.get(ref)?.skills).toEqual(skills);
    } finally {
      await deleteIndexedDatabase(name);
    }
  });
});
