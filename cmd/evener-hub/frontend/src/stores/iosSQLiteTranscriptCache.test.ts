import type { CachedItemBody, CachedSessionMeta, CacheFence, OutlineCacheWrite } from "@evener/appwire-client";
import { IDBFactory, IDBKeyRange } from "fake-indexeddb";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  createTranscriptCacheBridge,
  type HubTranscriptCacheBackend,
  type TranscriptCacheBridge,
} from "../../../../../mobile-native/src/hubWeb/transcriptCacheBridge";
import { IOSQLiteTranscriptCachePort } from "./iosSQLiteTranscriptCache";
import {
  currentTranscriptCachePort,
  openCachedOutline,
  resetOutlineTranscriptSyncForTests,
  transcriptCacheHubScope,
} from "./outlineTranscriptSync";
import { SESSION_CACHE_DATABASE_NAME } from "./sessionCacheSchema";
import { MemoryTranscriptCachePort, transcriptCacheKey } from "./transcriptCachePort";

const HUB = transcriptCacheHubScope();
const REF = "ref-1";
const HOST = "host-1";
const SESSION = "session-1";
const INCARNATION = "inc-1";
const CACHE_KEY = transcriptCacheKey(HUB, HOST, SESSION, INCARNATION);
const NOW = 1_000;
const encoder = new TextEncoder();

type Frame = Record<string, unknown>;

function fenceFor(refs: readonly string[]): CacheFence {
  return { clearEpoch: 0, refGenerations: Object.fromEntries(refs.map((ref) => [ref, 0])) };
}

function sessionMeta(): CachedSessionMeta {
  return {
    cacheKey: CACHE_KEY,
    hubScope: HUB,
    hostId: HOST,
    sessionId: SESSION,
    requestedRefs: [REF],
    resolvedIdentity: { hubScope: HUB, hostId: HOST, sessionId: SESSION, incarnation: INCARNATION },
    incarnation: INCARNATION,
    bootGeneration: "1",
    epoch: 1,
    snapshotLength: 10,
    outlineComplete: false,
    oldestOutlinePosition: { entry: 1, item: 0 },
    savedAt: NOW,
    accessedAt: NOW,
    outlineBytes: 0,
    bodyBytes: 0,
  };
}

function outlineWrite(overrides: Partial<OutlineCacheWrite> = {}): OutlineCacheWrite {
  return {
    hubScope: HUB,
    cacheKey: CACHE_KEY,
    mode: "replace",
    fence: fenceFor([REF]),
    sourceAuthority: { bootGeneration: "1", epoch: 1, incarnation: INCARNATION, snapshotLength: 10 },
    meta: sessionMeta(),
    items: [
      {
        transcriptKey: "t1",
        position: { entry: 1, item: 0 },
        version: 1,
        item: { id: "i1", turnId: "turn-1", type: "agentMessage", text: "hello" },
      },
    ],
    turns: [],
    ...overrides,
  };
}

function body(transcriptKey: string, text: string): CachedItemBody {
  return {
    transcriptKey,
    version: 1,
    encodedBytes: encoder.encode(text).byteLength,
    accessedAt: NOW,
    item: { id: transcriptKey, turnId: "turn-1", type: "agentMessage", text },
  };
}

function windowMessage(
  data: unknown,
  options: { origin?: string; source?: MessageEventSource | null } = {},
): MessageEvent {
  return new MessageEvent("message", {
    data: JSON.stringify(data),
    origin: options.origin ?? "",
    source: options.source ?? null,
  });
}

function pageShow(persisted: boolean): Event {
  const event = new Event("pageshow");
  Object.defineProperty(event, "persisted", { configurable: true, value: persisted });
  return event;
}

function memoryBackend(memory: MemoryTranscriptCachePort): HubTranscriptCacheBackend {
  return {
    readFence: (hubId, refs) => memory.readFence(hubId, refs),
    getSessionByRef: (hubId, ref) => memory.getSessionByRef(hubId, ref),
    putOutline: async (_hubId, write) => ({ outcome: await memory.putOutline(write) }),
    getBodies: async (hubId, cacheKey, keys) => ({ bodies: [...(await memory.getBodies(hubId, cacheKey, keys))] }),
    putBodies: async (hubId, cacheKey, bodies, fence, requestedRefs) => ({
      outcome: await memory.putBodies(hubId, cacheKey, bodies, fence, requestedRefs),
    }),
    deleteSessionsByRefs: async (hubId, refs) => {
      await memory.deleteSessionsByRefs(hubId, refs);
      return { ok: true };
    },
    clear: (hubId) => memory.clear(hubId),
    count: async (hubId) => ({ count: (await memory.count(hubId)) ?? null }),
  };
}

interface HarnessOptions {
  readonly deliver?: boolean;
  readonly backend?: Partial<HubTranscriptCacheBackend>;
  readonly timeoutMs?: number;
  readonly maxChunkBytes?: number;
  readonly createDocNonce?: () => string;
  readonly createRequestId?: () => string;
}

interface Harness {
  readonly port: IOSQLiteTranscriptCachePort;
  readonly bridge: TranscriptCacheBridge;
  readonly memory: MemoryTranscriptCachePort;
  readonly webFrames: Frame[];
  readonly nativeFrames: Frame[];
  close(): void;
}

const harnesses: Harness[] = [];

afterEach(() => {
  for (const harness of harnesses.splice(0)) harness.close();
  vi.restoreAllMocks();
});

function harness(options: HarnessOptions = {}): Harness {
  const webFrames: Frame[] = [];
  const nativeFrames: Frame[] = [];
  const memory = new MemoryTranscriptCachePort({ now: () => NOW });
  const backend: HubTranscriptCacheBackend = { ...memoryBackend(memory), ...options.backend };
  const bridge = createTranscriptCacheBridge({
    hubId: HUB,
    backend,
    now: () => NOW,
    postMessage: (message) => {
      nativeFrames.push(message);
      window.dispatchEvent(windowMessage(message));
    },
  });
  const port = new IOSQLiteTranscriptCachePort({
    timeoutMs: options.timeoutMs,
    maxChunkBytes: options.maxChunkBytes,
    createDocNonce: options.createDocNonce,
    createRequestId: options.createRequestId,
    postMessage: (json) => {
      const frame = JSON.parse(json) as Frame;
      webFrames.push(frame);
      if (options.deliver !== false) bridge.handleMessage(frame);
    },
  });
  const opened: Harness = {
    port,
    bridge,
    memory,
    webFrames,
    nativeFrames,
    close: () => {
      port.close();
      bridge.dispose();
    },
  };
  harnesses.push(opened);
  return opened;
}

async function waitForFrame(frames: readonly Frame[], index = 0): Promise<Frame> {
  await vi.waitFor(() => expect(frames.length).toBeGreaterThan(index));
  const frame = frames[index];
  if (frame === undefined) throw new Error("missing frame");
  return frame;
}

it("round-trips every cache operation through the native bridge", async () => {
  const harnessed = harness();
  const writes: number[] = [];
  harnessed.port.subscribeWrites(() => writes.push(1));
  expect(await harnessed.port.readFence(HUB, [REF])).toEqual({ clearEpoch: 0, refGenerations: { [REF]: 0 } });
  const write = outlineWrite();
  expect(await harnessed.port.putOutline(write)).toBe("applied");
  expect(writes).toHaveLength(1);
  const byRef = await harnessed.port.getSessionByRef(HUB, REF);
  expect(byRef.session?.meta.cacheKey).toBe(write.cacheKey);
  expect(byRef.fence).toEqual(fenceFor([REF]));
  expect((await harnessed.port.getBodies(HUB, write.cacheKey, ["t1"])).size).toBe(0);
  const item = body("t1", "cached body");
  expect(await harnessed.port.putBodies(HUB, write.cacheKey, [item], write.fence, [REF])).toBe("applied");
  expect(writes).toHaveLength(2);
  const found = await harnessed.port.getBodies(HUB, write.cacheKey, ["t1"]);
  expect(found.get("t1")?.item).toEqual(item.item);
  expect(await harnessed.port.count(HUB)).toBe(1);
  await harnessed.port.deleteSessionsByRefs(HUB, [REF]);
  expect(writes).toHaveLength(3);
  expect((await harnessed.port.getSessionByRef(HUB, REF)).session).toBeUndefined();
  expect((await harnessed.port.readFence(HUB, [REF])).refGenerations[REF]).toBe(1);
  expect(await harnessed.port.clear(HUB)).toEqual({ committed: true, epoch: 1 });
  expect(writes).toHaveLength(4);
  expect(await harnessed.port.count(HUB)).toBe(0);
});

it("chunks a large body write and a large body read", async () => {
  const harnessed = harness();
  const write = outlineWrite();
  expect(await harnessed.port.putOutline(write)).toBe("applied");
  const text = "🙂".repeat(100_000);
  const big = body("big", text);
  expect(await harnessed.port.putBodies(HUB, write.cacheKey, [big], write.fence, [REF])).toBe("applied");
  expect(harnessed.webFrames.some((frame) => frame.type === "transcriptCacheReqChunk")).toBe(true);
  const found = await harnessed.port.getBodies(HUB, write.cacheKey, ["big"]);
  expect(found.get("big")?.item.text).toBe(text);
  expect(harnessed.nativeFrames.some((frame) => frame.type === "transcriptCacheChunk")).toBe(true);
});

it("ignores replies from another origin or another window", async () => {
  const harnessed = harness({ deliver: false });
  const pending = harnessed.port.readFence(HUB, [REF]);
  const request = await waitForFrame(harnessed.webFrames);
  const docNonce = request.docNonce as string;
  const id = request.id as string;
  const reply = {
    type: "transcriptCacheRes",
    docNonce,
    id,
    ok: true,
    result: { clearEpoch: 99, refGenerations: {} },
  };
  window.dispatchEvent(windowMessage(reply, { origin: "https://evil.example" }));
  window.dispatchEvent(windowMessage(reply, { source: window as unknown as MessageEventSource }));
  window.dispatchEvent(windowMessage({ ...reply, result: { clearEpoch: 7, refGenerations: { [REF]: 2 } } }));
  expect(await pending).toEqual({ clearEpoch: 7, refGenerations: { [REF]: 2 } });
});

it("drops a reply whose document nonce is stale", async () => {
  const harnessed = harness({ deliver: false, createDocNonce: () => "nonce-1" });
  const pending = harnessed.port.readFence(HUB, [REF]);
  const request = await waitForFrame(harnessed.webFrames);
  const reply = {
    type: "transcriptCacheRes",
    docNonce: "nonce-0",
    id: request.id,
    ok: true,
    result: { clearEpoch: 99, refGenerations: {} },
  };
  window.dispatchEvent(windowMessage(reply));
  window.dispatchEvent(windowMessage({ ...reply, docNonce: "nonce-1", result: { clearEpoch: 7, refGenerations: {} } }));
  expect(await pending).toEqual({ clearEpoch: 7, refGenerations: {} });
});

it("rotates the document nonce and rejects in-flight requests on a bfcache restore", async () => {
  const nonces = ["nonce-1", "nonce-2", "nonce-3"];
  let nonceIndex = 0;
  const harnessed = harness({
    deliver: false,
    createDocNonce: () => {
      const next = nonces[nonceIndex];
      nonceIndex += 1;
      return next ?? `nonce-${nonceIndex}`;
    },
  });
  const pending = harnessed.port.getBodies(HUB, "cache-key", ["key"]);
  const request = await waitForFrame(harnessed.webFrames);
  const docNonce = request.docNonce as string;
  const id = request.id as string;
  expect(docNonce).toBe("nonce-1");
  const envelope = JSON.stringify({ ok: true, result: { bodies: [] } });
  const head = envelope.slice(0, Math.ceil(envelope.length / 2));
  const tail = envelope.slice(head.length);
  window.dispatchEvent(windowMessage({ type: "transcriptCacheChunk", docNonce, id, index: 0, total: 2, data: head }));
  window.dispatchEvent(pageShow(true));
  await expect(pending).rejects.toThrow();
  window.dispatchEvent(windowMessage({ type: "transcriptCacheChunk", docNonce, id, index: 1, total: 2, data: tail }));
  const next = harnessed.port.readFence(HUB, [REF]);
  const nextRequest = await waitForFrame(harnessed.webFrames, 1);
  expect(nextRequest.docNonce).toBe("nonce-2");
  window.dispatchEvent(
    windowMessage({
      type: "transcriptCacheRes",
      docNonce: nextRequest.docNonce,
      id: nextRequest.id,
      ok: true,
      result: { clearEpoch: 1, refGenerations: {} },
    }),
  );
  expect(await next).toEqual({ clearEpoch: 1, refGenerations: {} });
});

it("keeps the document nonce on an ordinary pageshow", async () => {
  const harnessed = harness({ deliver: false, createDocNonce: () => "nonce-1" });
  const first = harnessed.port.readFence(HUB, [REF]);
  const firstRequest = await waitForFrame(harnessed.webFrames);
  window.dispatchEvent(pageShow(false));
  const second = harnessed.port.readFence(HUB, [REF]);
  const secondRequest = await waitForFrame(harnessed.webFrames, 1);
  expect(secondRequest.docNonce).toBe("nonce-1");
  expect(secondRequest.docNonce).toBe(firstRequest.docNonce);
  for (const request of [firstRequest, secondRequest]) {
    window.dispatchEvent(
      windowMessage({
        type: "transcriptCacheRes",
        docNonce: request.docNonce,
        id: request.id,
        ok: true,
        result: fenceFor([REF]),
      }),
    );
  }
  expect(await first).toEqual(fenceFor([REF]));
  expect(await second).toEqual(fenceFor([REF]));
});

it("falls back to misses on a bridge timeout while a session lookup rejects", async () => {
  const harnessed = harness({ deliver: false, timeoutMs: 20 });
  const fenceRead = expect(harnessed.port.readFence(HUB, [REF])).rejects.toThrow("timed out");
  const sessionLookup = expect(harnessed.port.getSessionByRef(HUB, REF)).rejects.toThrow("timed out");
  const [bodies, outline, putBodies, cleared, counted] = await Promise.all([
    harnessed.port.getBodies(HUB, "cache-key", ["key"]),
    harnessed.port.putOutline(outlineWrite()),
    harnessed.port.putBodies(HUB, "cache-key", [body("key", "text")], fenceFor([REF]), [REF]),
    harnessed.port.clear(HUB),
    harnessed.port.count(HUB),
  ]);
  await fenceRead;
  await sessionLookup;
  expect(bodies.size).toBe(0);
  expect(outline).toBe("skipped");
  expect(putBodies).toBe("skipped");
  expect(cleared).toEqual({ committed: false, epoch: 0 });
  expect(counted).toBeUndefined();
  await expect(harnessed.port.deleteSessionsByRefs(HUB, [REF])).resolves.toBeUndefined();
});

it("keeps every serialized request frame within the byte cap", async () => {
  const harnessed = harness({ maxChunkBytes: 100, createDocNonce: () => "n", createRequestId: () => "r" });
  expect((await harnessed.port.getBodies(HUB, "cache-key", ["key"])).size).toBe(0);
  const frames = harnessed.webFrames;
  expect(frames.some((frame) => frame.type === "transcriptCacheReqChunk")).toBe(true);
  for (const frame of frames) {
    expect(encoder.encode(JSON.stringify(frame)).byteLength).toBeLessThanOrEqual(100);
  }
});

it("releases a chunked reply buffer when its request times out", async () => {
  const harnessed = harness({
    deliver: false,
    timeoutMs: 20,
    createDocNonce: () => "nonce-1",
    createRequestId: () => "shared-id",
  });
  const first = harnessed.port.getBodies(HUB, "cache-key", ["key"]);
  const firstRequest = await waitForFrame(harnessed.webFrames);
  const docNonce = firstRequest.docNonce as string;
  const id = firstRequest.id as string;
  window.dispatchEvent(
    windowMessage({
      type: "transcriptCacheChunk",
      docNonce,
      id,
      index: 0,
      total: 2,
      data: '{"ok":true,"result":{"bodies":[["leaked","x"]]',
    }),
  );
  expect((await first).size).toBe(0);
  // A late chunk after the deadline has no pending request to complete.
  window.dispatchEvent(windowMessage({ type: "transcriptCacheChunk", docNonce, id, index: 1, total: 2, data: "}}" }));
  const second = harnessed.port.getBodies(HUB, "cache-key", ["key"]);
  await waitForFrame(harnessed.webFrames, 1);
  window.dispatchEvent(windowMessage({ type: "transcriptCacheChunk", docNonce, id, index: 1, total: 2, data: "}}" }));
  expect((await second).size).toBe(0);
});

it("falls back to misses when the backend reports storage failures", async () => {
  const failing = (): never => {
    throw new Error("sqlite unavailable");
  };
  const harnessed = harness({
    backend: {
      readFence: failing,
      getSessionByRef: failing,
      putOutline: failing,
      getBodies: failing,
      putBodies: failing,
      deleteSessionsByRefs: failing,
      clear: failing,
      count: failing,
    },
  });
  await expect(harnessed.port.readFence(HUB, [REF])).rejects.toThrow("sqlite unavailable");
  await expect(harnessed.port.getSessionByRef(HUB, REF)).rejects.toThrow("sqlite unavailable");
  expect((await harnessed.port.getBodies(HUB, "cache-key", ["key"])).size).toBe(0);
  expect(await harnessed.port.putOutline(outlineWrite())).toBe("skipped");
  expect(await harnessed.port.putBodies(HUB, "cache-key", [body("key", "text")], fenceFor([REF]), [REF])).toBe(
    "skipped",
  );
  await expect(harnessed.port.deleteSessionsByRefs(HUB, [REF])).resolves.toBeUndefined();
  expect(await harnessed.port.clear(HUB)).toEqual({ committed: false, epoch: 0 });
  expect(await harnessed.port.count(HUB)).toBeUndefined();
});

it("turns a refused bridge reply into a cache miss", async () => {
  const harnessed = harness({ deliver: false });
  const pending = harnessed.port.getBodies(HUB, "cache-key", ["key"]);
  const request = await waitForFrame(harnessed.webFrames);
  window.dispatchEvent(
    windowMessage({
      type: "transcriptCacheRes",
      docNonce: request.docNonce,
      id: request.id,
      ok: false,
      error: "refused",
    }),
  );
  expect((await pending).size).toBe(0);
});

it("rejects in-flight requests and ignores later messages after close", async () => {
  const harnessed = harness({ deliver: false, timeoutMs: 1_000 });
  const pending = harnessed.port.getBodies(HUB, "cache-key", ["key"]);
  const request = await waitForFrame(harnessed.webFrames);
  const settled = expect(pending).rejects.toThrow();
  harnessed.port.close();
  await settled;
  await expect(harnessed.port.readFence(HUB, [REF])).rejects.toThrow();
  window.dispatchEvent(
    windowMessage({
      type: "transcriptCacheRes",
      docNonce: request.docNonce,
      id: request.id,
      ok: true,
      result: { bodies: [] },
    }),
  );
  expect(harnessed.webFrames).toHaveLength(1);
});

describe("default transcript cache port selection", () => {
  afterEach(() => {
    resetOutlineTranscriptSyncForTests();
    vi.unstubAllGlobals();
  });

  it("opens a cached outline through the iOS SQLite port when the native bridge advertises it", async () => {
    resetOutlineTranscriptSyncForTests();
    const cache = harness();
    const write = outlineWrite({
      meta: {
        ...sessionMeta(),
        cachedHeader: {
          ref: REF,
          threadId: "thread-1",
          name: "Cached",
          modelProvider: "fake",
          model: "fake-model",
          savedAt: NOW,
        },
      },
      turns: [{ turnId: "turn-1", version: 1, metadata: {} as never }],
    });
    expect(await cache.port.putOutline(write)).toBe("applied");
    const posted: string[] = [];
    vi.stubGlobal("ReactNativeWebView", {
      postMessage: (json: string) => {
        posted.push(json);
        cache.bridge.handleMessage(JSON.parse(json) as Frame);
      },
    });
    vi.spyOn(navigator, "userAgent", "get").mockReturnValue("EvenerNative/1 EvenerSQLiteCache/1");
    vi.stubGlobal("indexedDB", undefined);
    vi.stubGlobal("IDBKeyRange", undefined);
    expect(globalThis.indexedDB).toBeUndefined();

    const port = currentTranscriptCachePort();

    expect(port).toBeInstanceOf(IOSQLiteTranscriptCachePort);
    expect(port.kind).toBe("ios-sqlite");

    const opened = await openCachedOutline(
      { initializeResult: { features: { historyOutlineV1: true } } } as never,
      REF,
    );
    expect(opened?.fence).toEqual(fenceFor([REF]));
    expect(opened?.model?.history?.turns[0]?.items[0]?.text).toBe("hello");
    expect(posted.length).toBeGreaterThan(0);
  });

  it("keeps IndexedDB on the native host without the SQLite cache token", () => {
    resetOutlineTranscriptSyncForTests();
    vi.stubGlobal("ReactNativeWebView", { postMessage: vi.fn() });
    vi.spyOn(navigator, "userAgent", "get").mockReturnValue("EvenerNative/1");
    vi.stubGlobal("indexedDB", new IDBFactory());
    vi.stubGlobal("IDBKeyRange", IDBKeyRange);

    expect(currentTranscriptCachePort().kind).toBe("indexeddb");
  });

  it("keeps IndexedDB for a browser without the native host", () => {
    resetOutlineTranscriptSyncForTests();
    vi.stubGlobal("ReactNativeWebView", undefined);
    vi.spyOn(navigator, "userAgent", "get").mockReturnValue("Mozilla/5.0");
    vi.stubGlobal("indexedDB", new IDBFactory());
    vi.stubGlobal("IDBKeyRange", IDBKeyRange);

    expect(currentTranscriptCachePort().kind).toBe("indexeddb");
  });

  it("discards the legacy IndexedDB transcript database when adopting the native port", async () => {
    const factory = new IDBFactory();
    vi.stubGlobal("indexedDB", factory);
    vi.stubGlobal("IDBKeyRange", IDBKeyRange);
    await new Promise<void>((resolve, reject) => {
      const request = factory.open(SESSION_CACHE_DATABASE_NAME, 4);
      request.onupgradeneeded = () => request.result.createObjectStore("records");
      request.onsuccess = () => {
        request.result.close();
        resolve();
      };
      request.onerror = () => reject(request.error);
    });
    expect((await factory.databases()).map((database) => database.name)).toContain(SESSION_CACHE_DATABASE_NAME);

    resetOutlineTranscriptSyncForTests();
    vi.stubGlobal("ReactNativeWebView", { postMessage: vi.fn() });
    vi.spyOn(navigator, "userAgent", "get").mockReturnValue("EvenerNative/1 EvenerSQLiteCache/1");
    expect(currentTranscriptCachePort().kind).toBe("ios-sqlite");

    await vi.waitFor(async () => {
      expect((await factory.databases()).map((database) => database.name)).not.toContain(SESSION_CACHE_DATABASE_NAME);
    });
  });
});
