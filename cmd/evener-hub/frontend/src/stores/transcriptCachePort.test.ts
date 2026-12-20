import type {
  CachedItemBody,
  CachedOutlineItem,
  CachedSessionMeta,
  CachedSessionOutline,
  CachedTurnScalars,
  CacheFence,
  CacheSourceAuthority,
  OutlineCacheWrite,
  ThreadItemPosition,
} from "@evener/appwire-client";
import { IDBDatabase, IDBFactory, IDBIndex, IDBKeyRange, IDBObjectStore } from "fake-indexeddb";
import { afterEach, describe, expect, it, vi } from "vitest";
import { requestResult } from "./idbConnection";
import {
  IndexedDBTranscriptCachePort,
  isQuotaExceededError,
  TRANSCRIPT_CACHE_DATABASE_VERSION,
  upgradeTranscriptCache,
} from "./indexedDBTranscriptCache";
import {
  cachedModel,
  outlineCacheArchiveLookup,
  setOutlineArchivedReader,
  transcriptCacheHubScope,
} from "./outlineTranscriptSync";
import { SESSION_CACHE_DATABASE_VERSION } from "./sessionCacheSchema";
import {
  bumpCacheEpochRow,
  CACHE_STATE_STORE,
  holdIndexedDBEvent,
  holdNextTransaction,
  holdNextWriteTransaction,
  neverSettlingFactory,
  nextRealTask,
} from "./testing/stalledIndexedDB";
import {
  MemoryTranscriptCachePort,
  outlineRow,
  type TranscriptCacheArchiveLookup,
  type TranscriptCachePort,
  transcriptCacheKey,
  turnRow,
} from "./transcriptCachePort";

const HUB = "hub-1";
const OTHER_HUB = "hub-2";
const HOST = "host-1";
const SESSION = "session-1";
const REF = "ref-1";
const INCARNATION = "inc-1";
const NOW = 1_000;

interface CacheTestOptions {
  maxBytes?: number;
  ttlMs?: number;
  now?: () => number;
  lookupDeadlineMs?: number;
  archiveLookup?: TranscriptCacheArchiveLookup;
}

interface CacheHarness {
  readonly port: CachePortWithSessionLookup;
  dispose(): Promise<void>;
}

/** The storage suites read sessions by key; the port contract no longer carries it. */
interface CachePortWithSessionLookup extends TranscriptCachePort {
  getSession(hubScope: string, cacheKey: string): Promise<{ fence: CacheFence; session?: CachedSessionOutline }>;
}

function deleteDatabase(indexedDB: IDBFactory, name: string): Promise<void> {
  return new Promise((resolve, reject) => {
    const request = indexedDB.deleteDatabase(name);
    request.addEventListener("success", () => resolve(), { once: true });
    request.addEventListener("error", () => reject(request.error), { once: true });
    request.addEventListener("blocked", () => reject(new Error(`${name} database deletion blocked`)), { once: true });
  });
}

function openDatabase(indexedDB: IDBFactory, name: string): Promise<IDBDatabase> {
  return new Promise((resolve, reject) => {
    const request = indexedDB.open(name);
    request.addEventListener("success", () => resolve(request.result), { once: true });
    request.addEventListener("error", () => reject(request.error), { once: true });
  });
}

function transactionDone(transaction: IDBTransaction): Promise<void> {
  return new Promise((resolve, reject) => {
    transaction.addEventListener("complete", () => resolve(), { once: true });
    transaction.addEventListener("error", () => reject(transaction.error), { once: true });
    transaction.addEventListener("abort", () => reject(transaction.error), { once: true });
  });
}

function memoryHarness(options: CacheTestOptions = {}): CacheHarness {
  const port = new MemoryTranscriptCachePort({ now: () => NOW, ...options });
  return { port, dispose: async () => port.close() };
}

function indexedDBHarness(options: CacheTestOptions = {}): CacheHarness {
  const indexedDB = new IDBFactory();
  const name = `transcript-cache-${crypto.randomUUID()}`;
  const port = new IndexedDBTranscriptCachePort({
    indexedDB,
    keyRange: IDBKeyRange,
    databaseName: name,
    now: () => NOW,
    ...options,
  });
  return {
    port,
    async dispose() {
      port.close();
      await deleteDatabase(indexedDB, name);
    },
  };
}

function makePort(
  indexedDB: IDBFactory,
  databaseName: string,
  options: CacheTestOptions = {},
): IndexedDBTranscriptCachePort {
  return new IndexedDBTranscriptCachePort({
    indexedDB,
    keyRange: IDBKeyRange,
    databaseName,
    now: () => NOW,
    ...options,
  });
}

/** Writes one item body with the fence a fresh write at `ref` must carry. */
async function putBody(
  cache: CachePortWithSessionLookup,
  cacheKey: string,
  row: CachedItemBody,
  ref: string = REF,
): ReturnType<CachePortWithSessionLookup["putBodies"]> {
  return cache.putBodies(HUB, cacheKey, [row], await cache.readFence(HUB, [ref]), [ref]);
}

/** Writes one item body under a fence the caller already read. */
function putBodyWith(
  cache: CachePortWithSessionLookup,
  cacheKey: string,
  row: CachedItemBody,
  fence: CacheFence,
  ref: string = REF,
): ReturnType<CachePortWithSessionLookup["putBodies"]> {
  return cache.putBodies(HUB, cacheKey, [row], fence, [ref]);
}

/** Writes a second session's outline, keyed by its own ref and incarnation. */
async function putOtherSession(
  cache: CachePortWithSessionLookup,
  cacheKey: string,
  sessionId: string,
  ref: string,
  incarnation: string,
  accessedAt?: number,
): ReturnType<CachePortWithSessionLookup["putOutline"]> {
  return cache.putOutline(
    outlineWrite({
      cacheKey,
      fence: await cache.readFence(HUB, [ref]),
      sourceAuthority: authority({ incarnation }),
      meta: sessionMeta(incarnation, {
        cacheKey,
        sessionId,
        requestedRefs: [ref],
        resolvedIdentity: { hubScope: HUB, hostId: HOST, sessionId, incarnation },
        ...(accessedAt === undefined ? {} : { savedAt: accessedAt, accessedAt }),
      }),
      items: [outlineItem(1)],
    }),
  );
}

const CACHE_CASES = [
  ["memory", memoryHarness],
  ["indexeddb", indexedDBHarness],
] as const;

function position(entry: number, item = 0, sub?: number): ThreadItemPosition {
  return sub === undefined ? { entry, item } : { entry, item, sub };
}

function authority(overrides: Partial<CacheSourceAuthority> = {}): CacheSourceAuthority {
  return {
    bootGeneration: "1",
    epoch: 1,
    incarnation: INCARNATION,
    snapshotLength: 10,
    ...overrides,
  };
}

function sessionMeta(incarnation = INCARNATION, overrides: Partial<CachedSessionMeta> = {}): CachedSessionMeta {
  return {
    cacheKey: transcriptCacheKey(HUB, HOST, SESSION, incarnation),
    hubScope: HUB,
    hostId: HOST,
    sessionId: SESSION,
    requestedRefs: [REF],
    resolvedIdentity: { hubScope: HUB, hostId: HOST, sessionId: SESSION, incarnation },
    incarnation,
    bootGeneration: "1",
    epoch: 1,
    snapshotLength: 10,
    outlineComplete: false,
    oldestOutlinePosition: position(1),
    savedAt: NOW,
    accessedAt: NOW,
    outlineBytes: 0,
    bodyBytes: 0,
    ...overrides,
  };
}

function outlineItem(entry: number, overrides: Partial<CachedOutlineItem> = {}): CachedOutlineItem {
  return {
    transcriptKey: `transcript-${entry}`,
    position: position(entry),
    version: 1,
    item: { id: `item-${entry}`, turnId: `turn-${entry}`, type: "agentMessage", text: `text-${entry}` },
    ...overrides,
  };
}

function rowAt(pos: ThreadItemPosition, key: string, turnId: string, version = 1, text = key): CachedOutlineItem {
  const base = outlineItem(pos.entry);
  return { ...base, transcriptKey: key, position: pos, version, item: { ...base.item, id: key, turnId, text } };
}

type OrderedRow = [number, number, number, string, number];

function outlineOrder(items: readonly CachedOutlineItem[] | undefined): OrderedRow[] {
  return (items ?? []).map((row) => [
    row.position.entry,
    row.position.item,
    row.position.sub ?? 0,
    row.transcriptKey,
    row.version,
  ]);
}

function turn(turnId: string, version = 1): CachedTurnScalars {
  return { turnId, version, metadata: { status: "completed", startedAt: undefined } };
}

function body(
  transcriptKey: string,
  version: number,
  encodedBytes: number,
  text = transcriptKey,
  type: "commandExecution" | "agentMessage" = "commandExecution",
): CachedItemBody {
  return {
    transcriptKey,
    version,
    encodedBytes,
    accessedAt: NOW,
    item: { id: transcriptKey, turnId: "turn-1", type, text },
  };
}

function abortBodyWritesWithQuota(
  shouldAbort: (store: IDBObjectStore) => boolean = (store) => store.name === "itemBodies",
): ReturnType<typeof vi.spyOn> {
  const put = IDBObjectStore.prototype.put;
  return vi.spyOn(IDBObjectStore.prototype, "put").mockImplementation(function (
    this: IDBObjectStore,
    ...args: Parameters<IDBObjectStore["put"]>
  ) {
    const request = put.apply(this, args) as IDBRequest;
    if (shouldAbort(this)) {
      // fake-indexeddb queues each put as an operation run by the real
      // transaction. Replacing that operation makes the transaction itself
      // abort with a QuotaExceededError, the storage rejection a browser
      // delivers when its quota is full.
      const requests = (
        this.transaction as unknown as {
          _requests: { request: IDBRequest; operation: () => unknown }[];
        }
      )._requests;
      const queued = requests.find((entry) => entry.request === request);
      if (queued !== undefined) {
        queued.operation = () => {
          throw new DOMException("storage full", "QuotaExceededError");
        };
      }
    }
    return request;
  });
}

/** Counts outline rows delivered and any request touching a body store on real IndexedDB. */
function countIndexedDBReads() {
  const counts = { outlineRows: 0, bodyReads: 0 };
  type ReadSource = IDBObjectStore | IDBIndex;
  type ReadMethod = (this: ReadSource, ...args: unknown[]) => IDBRequest;
  const spyOn = vi.spyOn as unknown as (target: object, method: string) => { mockImplementation(fn: ReadMethod): void };
  for (const method of ["openCursor", "get", "getKey", "getAll", "getAllKeys"] as const) {
    for (const proto of [IDBObjectStore.prototype, IDBIndex.prototype]) {
      const original = proto[method] as ReadMethod;
      spyOn(proto, method).mockImplementation(function (this: ReadSource, ...args: unknown[]) {
        const request = Reflect.apply(original, this, args) as IDBRequest;
        const store = "objectStore" in this ? this.objectStore.name : this.name;
        request.addEventListener("success", () => {
          const value = request.result as unknown;
          const rows = Array.isArray(value) ? value.length : value == null ? 0 : 1;
          if (store === "outlineItems") counts.outlineRows += rows;
          else if (store === "itemBodies" || store === "messageText") counts.bodyReads += rows || 1;
        });
        return request;
      });
    }
  }
  return {
    outlineRows: () => counts.outlineRows,
    bodyReads: () => counts.bodyReads,
    reset: () => Object.assign(counts, { outlineRows: 0, bodyReads: 0 }),
    restore: () => vi.restoreAllMocks(),
  };
}

function outlineWrite(overrides: Partial<OutlineCacheWrite> = {}): OutlineCacheWrite {
  const incarnation = overrides.sourceAuthority?.incarnation ?? INCARNATION;
  return {
    hubScope: HUB,
    cacheKey: transcriptCacheKey(HUB, HOST, SESSION, incarnation),
    mode: "replace",
    fence: { clearEpoch: 0, refGenerations: { [REF]: 0 } },
    sourceAuthority: authority({ incarnation }),
    meta: sessionMeta(incarnation),
    items: [],
    turns: [],
    ...overrides,
  };
}

function windowReader(port: CachePortWithSessionLookup) {
  const read = port.readOutlineWindow?.bind(port);
  if (read === undefined) throw new Error("IndexedDB port must implement readOutlineWindow");
  return read;
}

function writeFor(incarnation: string, overrides: Partial<OutlineCacheWrite> = {}): OutlineCacheWrite {
  return outlineWrite({
    cacheKey: transcriptCacheKey(HUB, HOST, SESSION, incarnation),
    sourceAuthority: authority({ incarnation }),
    meta: sessionMeta(incarnation),
    ...overrides,
  });
}

function otherSessionWrite(
  key: string,
  ref: string,
  sessionId: string,
  incarnation: string,
  archived?: boolean,
  items: readonly CachedOutlineItem[] = [outlineItem(1)],
  accessedAt = NOW,
): OutlineCacheWrite {
  return outlineWrite({
    hubScope: HUB,
    cacheKey: key,
    sourceAuthority: authority({ incarnation }),
    meta: sessionMeta(incarnation, {
      cacheKey: key,
      sessionId,
      requestedRefs: [ref],
      resolvedIdentity: { hubScope: HUB, hostId: HOST, sessionId, incarnation },
      accessedAt,
      ...(archived === undefined ? {} : { archived }),
    }),
    items,
  });
}

function entries(items: readonly CachedOutlineItem[]): number[] {
  return items.map((item) => item.position.entry);
}

it("outlineCacheArchiveLookup maps meta refs and limits lookup to the current hub scope", () => {
  const hub = transcriptCacheHubScope();
  const seen: string[] = [];
  setOutlineArchivedReader((ref) => {
    seen.push(ref);
    return ref === "local:s1" ? false : undefined;
  });
  try {
    const canonical = sessionMeta(INCARNATION, {
      hubScope: hub,
      sessionId: "local:s1",
      requestedRefs: ["local:s1", "s1"],
    });
    expect(outlineCacheArchiveLookup(canonical)).toBe(false);
    const fallbackRef = sessionMeta(INCARNATION, {
      hubScope: hub,
      sessionId: "session-1",
      requestedRefs: ["local:s1"],
    });
    expect(outlineCacheArchiveLookup(fallbackRef)).toBe(false);
    const otherHub = sessionMeta(INCARNATION, {
      hubScope: "other-hub",
      sessionId: "local:s1",
      requestedRefs: ["local:s1"],
    });
    expect(outlineCacheArchiveLookup(otherHub)).toBeUndefined();
    expect(seen).toEqual(["local:s1", "session-1", "local:s1"]);
  } finally {
    setOutlineArchivedReader(() => undefined);
  }
});

describe.each(CACHE_CASES)("%s transcript cache", (_kind, create) => {
  const opened: CacheHarness[] = [];

  afterEach(async () => {
    for (const harness of opened.splice(0)) await harness.dispose();
  });

  function port(options: CacheTestOptions = {}): CachePortWithSessionLookup {
    const harness = create(options);
    opened.push(harness);
    return harness.port;
  }

  it("reads and advances fences, scopes clear to one hub, and notifies write listeners", async () => {
    const cache = port();
    const fence: CacheFence = await cache.readFence(HUB, [REF]);
    expect(fence).toEqual({ clearEpoch: 0, refGenerations: { [REF]: 0 } });
    let writes = 0;
    const stop = cache.subscribeWrites(() => {
      writes += 1;
    });
    expect(await cache.putOutline(outlineWrite({ items: [outlineItem(1)] }))).toBe("applied");
    expect(writes).toBe(1);
    const otherHubKey = transcriptCacheKey(OTHER_HUB, HOST, SESSION, INCARNATION);
    expect(
      await cache.putOutline(
        outlineWrite({
          hubScope: OTHER_HUB,
          cacheKey: otherHubKey,
          meta: sessionMeta(INCARNATION, {
            hubScope: OTHER_HUB,
            cacheKey: otherHubKey,
            resolvedIdentity: { hubScope: OTHER_HUB, hostId: HOST, sessionId: SESSION, incarnation: INCARNATION },
          }),
          items: [outlineItem(1)],
        }),
      ),
    ).toBe("applied");
    expect(writes).toBe(2);
    const stale = outlineWrite({ fence, items: [outlineItem(2)] });
    expect(await cache.clear(HUB)).toEqual({ committed: true, epoch: 1 });
    expect(writes).toBe(3);
    expect((await cache.readFence(HUB, [REF])).clearEpoch).toBe(1);
    expect((await cache.getSession(HUB, transcriptCacheKey(HUB, HOST, SESSION, INCARNATION))).session).toBeUndefined();
    expect(await cache.count(HUB)).toBe(0);
    expect(await cache.count(OTHER_HUB)).toBe(1);
    expect(await cache.putOutline(stale)).toBe("stale-fence");
    stop();
  });

  it("finds a session by ref with its ref fence", async () => {
    const cache = port();
    const cacheKey = transcriptCacheKey(HUB, HOST, SESSION, INCARNATION);
    expect(await cache.putOutline(outlineWrite({ items: [outlineItem(1)] }))).toBe("applied");
    const found = await cache.getSessionByRef(HUB, REF);
    expect(found.session?.meta.cacheKey).toBe(cacheKey);
    expect(found.fence.clearEpoch).toBe(0);
    expect(found.fence.refGenerations[REF]).toBe(0);
    expect((await cache.getSessionByRef(HUB, "missing-ref")).session).toBeUndefined();
  });

  it("uses a live archive lookup for lookups and falls back to the stored flag", async () => {
    let live: boolean | undefined = false;
    const hubs: string[] = [];
    const cache = port({
      archiveLookup: (meta) => {
        hubs.push(meta.hubScope);
        return meta.sessionId === SESSION ? live : undefined;
      },
    });
    const key = transcriptCacheKey(HUB, HOST, SESSION, INCARNATION);
    expect(
      await cache.putOutline(
        outlineWrite({ meta: sessionMeta(INCARNATION, { archived: true }), items: [outlineItem(1)] }),
      ),
    ).toBe("applied");
    expect((await cache.getSession(HUB, key)).session?.meta.archived).toBe(false);
    expect((await cache.getSessionByRef(HUB, REF)).session?.meta.archived).toBe(false);
    live = undefined;
    expect((await cache.getSession(HUB, key)).session?.meta.archived).toBe(true);
    expect(hubs).toContain(HUB);
  });

  it("refuses writes captured before a ref deletion and keeps the tombstone across deletion", async () => {
    const cache = port();
    const beforeDelete = await cache.readFence(HUB, [REF]);
    await cache.deleteSessionsByRefs(HUB, [REF]);
    const afterDelete = await cache.readFence(HUB, [REF]);
    expect(afterDelete.refGenerations[REF]).toBe(1);
    expect(await cache.putOutline(outlineWrite({ fence: beforeDelete, items: [outlineItem(1)] }))).toBe("stale-fence");
    expect(await cache.count(HUB)).toBe(0);
    expect(await cache.putOutline(outlineWrite({ fence: afterDelete, items: [outlineItem(1)] }))).toBe("applied");
    const otherRef = "ref-2";
    const otherKey = transcriptCacheKey(HUB, HOST, "session-2", "inc-2");
    expect(await putOtherSession(cache, otherKey, "session-2", otherRef, "inc-2")).toBe("applied");
    expect((await cache.getSession(HUB, transcriptCacheKey(HUB, HOST, SESSION, INCARNATION))).session).toBeDefined();
    await cache.deleteSessionsByRefs(HUB, [REF]);
    expect((await cache.getSession(HUB, transcriptCacheKey(HUB, HOST, SESSION, INCARNATION))).session).toBeUndefined();
    expect((await cache.getSession(HUB, otherKey)).session).toBeDefined();
    expect((await cache.readFence(HUB, [REF])).refGenerations[REF]).toBe(2);
    expect((await cache.readFence(HUB, [otherRef])).refGenerations[otherRef]).toBe(0);
  });

  it("orders source authority by boot, epoch, incarnation and snapshot length", async () => {
    const cache = port();
    const key = transcriptCacheKey(HUB, HOST, SESSION, INCARNATION);
    const boot2 = authority({ bootGeneration: "2", epoch: 3, snapshotLength: 5 });
    expect(await cache.putOutline(outlineWrite({ sourceAuthority: boot2, items: [outlineItem(1)] }))).toBe("applied");
    expect(
      await cache.putOutline(
        outlineWrite({
          sourceAuthority: authority({ bootGeneration: "1", epoch: 9, snapshotLength: 9 }),
          items: [outlineItem(2)],
        }),
      ),
    ).toBe("ignored");
    expect(
      await cache.putOutline(
        writeFor("inc-2", {
          sourceAuthority: authority({ bootGeneration: "2", epoch: 2, incarnation: "inc-2" }),
          items: [outlineItem(2)],
        }),
      ),
    ).toBe("source-authority");
    expect(
      await cache.putOutline(
        outlineWrite({ sourceAuthority: authority({ bootGeneration: "2", epoch: 3, snapshotLength: 4 }) }),
      ),
    ).toBe("source-authority");
    expect(
      await cache.putOutline(
        outlineWrite({ sourceAuthority: authority({ bootGeneration: "2", epoch: 3, snapshotLength: 6 }) }),
      ),
    ).toBe("applied");
    expect(
      await cache.putOutline(
        outlineWrite({ sourceAuthority: authority({ bootGeneration: "3", epoch: 0, snapshotLength: 3 }) }),
      ),
    ).toBe("applied");
    expect((await cache.getSession(HUB, key)).session?.meta.epoch).toBe(0);
    const replacement = writeFor("inc-3", {
      sourceAuthority: authority({ bootGeneration: "3", epoch: 0, incarnation: "inc-3", snapshotLength: 3 }),
      items: [outlineItem(4)],
    });
    expect(await cache.putOutline(replacement)).toBe("applied");
    expect((await cache.getSession(HUB, key)).session).toBeUndefined();
    expect((await cache.getSession(HUB, replacement.cacheKey)).session?.meta.incarnation).toBe("inc-3");
  });

  it("replaces rows, prunes superseded incarnations and their bodies, and preserves the incoming key bodies", async () => {
    const cache = port();
    const key = transcriptCacheKey(HUB, HOST, SESSION, INCARNATION);
    const supersededKey = transcriptCacheKey(HUB, HOST, SESSION, "inc-old");
    const fence = await cache.readFence(HUB, [REF]);
    expect(
      await cache.putOutline(
        writeFor("inc-old", {
          sourceAuthority: authority({ incarnation: "inc-old", epoch: 0 }),
          meta: sessionMeta("inc-old", { epoch: 0 }),
          items: [outlineItem(1)],
        }),
      ),
    ).toBe("applied");
    expect(await putBodyWith(cache, supersededKey, body("transcript-1", 1, 10), fence, REF)).toBe("applied");
    expect(
      await cache.putOutline(outlineWrite({ items: [outlineItem(1), outlineItem(2)], turns: [turn("turn-1")] })),
    ).toBe("applied");
    expect((await cache.getSession(HUB, supersededKey)).session).toBeUndefined();
    expect((await cache.getBodies(HUB, supersededKey, ["transcript-1"])).size).toBe(0);
    expect(await putBodyWith(cache, key, body("transcript-2", 1, 10), fence, REF)).toBe("applied");
    expect(await cache.putOutline(outlineWrite({ items: [outlineItem(5)], turns: [turn("turn-5")] }))).toBe("applied");
    const session = (await cache.getSession(HUB, key)).session;
    expect(session === undefined ? [] : entries(session.items)).toEqual([5]);
    expect(session?.turns.map((row) => row.turnId)).toEqual(["turn-5"]);
    expect((await cache.getBodies(HUB, key, ["transcript-2"])).has("transcript-2")).toBe(true);
  });

  it("merges contiguous and overlapping deltas, refuses gaps, and filters non-durable rows", async () => {
    const cache = port();
    const key = transcriptCacheKey(HUB, HOST, SESSION, INCARNATION);
    const fence = await cache.readFence(HUB, [REF]);
    expect(
      await cache.putOutline(
        outlineWrite({
          sourceAuthority: authority({ snapshotLength: 5 }),
          items: [outlineItem(1), outlineItem(2), outlineItem(3, { version: 2 })],
        }),
      ),
    ).toBe("applied");
    const ephemeral = outlineItem(7, {
      item: { id: "item-7", turnId: "turn-7", type: "toolCall", text: "", ephemeralFlush: true },
    });
    expect(
      await cache.putOutline(
        outlineWrite({
          mode: "delta",
          fence,
          sourceAuthority: authority({ snapshotLength: 8 }),
          baseSnapshotLength: 5,
          items: [
            outlineItem(4),
            outlineItem(5, { version: 2 }),
            outlineItem(6, { version: 2 }),
            ephemeral,
            outlineItem(0),
          ],
        }),
      ),
    ).toBe("applied");
    let session = (await cache.getSession(HUB, key)).session;
    expect(session?.meta.snapshotLength).toBe(8);
    expect(session === undefined ? [] : entries(session.items)).toEqual([1, 2, 3, 4, 5, 6]);
    expect(
      await cache.putOutline(
        outlineWrite({
          mode: "delta",
          fence,
          sourceAuthority: authority({ snapshotLength: 9 }),
          baseSnapshotLength: 4,
          items: [outlineItem(5, { version: 1 }), outlineItem(6, { version: 5 }), outlineItem(7)],
        }),
      ),
    ).toBe("applied");
    session = (await cache.getSession(HUB, key)).session;
    const item = (entry: number) => session?.items.find((row) => row.position.entry === entry);
    expect(item(5)?.version).toBe(2);
    expect(item(6)?.version).toBe(5);
    expect(item(7)?.version).toBe(1);
    expect(
      await cache.putOutline(
        outlineWrite({
          mode: "delta",
          fence,
          sourceAuthority: authority({ snapshotLength: 10 }),
          baseSnapshotLength: 10,
          items: [outlineItem(8)],
        }),
      ),
    ).toBe("predecessor-gap");
    expect(
      await cache.putOutline(
        outlineWrite({
          mode: "delta",
          fence,
          sourceAuthority: authority({ snapshotLength: 8 }),
          baseSnapshotLength: 9,
          items: [],
        }),
      ),
    ).toBe("source-authority");
    expect(
      await cache.putOutline(
        outlineWrite({
          mode: "delta",
          fence,
          sourceAuthority: authority({ incarnation: "other", snapshotLength: 10 }),
          baseSnapshotLength: 9,
          items: [],
        }),
      ),
    ).toBe("incarnation-mismatch");
    const missingKey = transcriptCacheKey(HUB, HOST, "session-missing", "inc-missing");
    const missingSession = outlineWrite({
      cacheKey: missingKey,
      mode: "delta",
      sourceAuthority: authority({ incarnation: "inc-missing", snapshotLength: 10 }),
      baseSnapshotLength: 0,
      meta: sessionMeta("inc-missing", {
        cacheKey: missingKey,
        sessionId: "session-missing",
        resolvedIdentity: { hubScope: HUB, hostId: HOST, sessionId: "session-missing", incarnation: "inc-missing" },
      }),
      items: [],
    });
    expect(await cache.putOutline(missingSession)).toBe("session-missing");
    expect(
      await cache.putOutline(
        outlineWrite({
          mode: "delta",
          fence,
          sourceAuthority: authority({ bootGeneration: "2", epoch: 0, snapshotLength: 10 }),
          baseSnapshotLength: 9,
          items: [outlineItem(9)],
        }),
      ),
    ).toBe("applied");
    session = (await cache.getSession(HUB, key)).session;
    expect(session?.meta.bootGeneration).toBe("2");
    expect(session?.meta.epoch).toBe(0);
    expect(session?.meta.snapshotLength).toBe(10);
  });

  it("prepends older rows only at the expected frontier and at the stored cut", async () => {
    const cache = port();
    const key = transcriptCacheKey(HUB, HOST, SESSION, INCARNATION);
    expect(
      await cache.putOutline(
        outlineWrite({
          sourceAuthority: authority({ snapshotLength: 10 }),
          items: [outlineItem(5), outlineItem(6)],
          meta: sessionMeta(INCARNATION, { oldestOutlinePosition: position(5) }),
        }),
      ),
    ).toBe("applied");
    const fence = await cache.readFence(HUB, [REF]);
    const prepend = (overrides: Partial<OutlineCacheWrite>) =>
      outlineWrite({
        mode: "prepend",
        fence,
        sourceAuthority: authority({ snapshotLength: 10 }),
        expectedOldestPosition: position(5),
        pageSnapshotLength: 10,
        items: [outlineItem(3), outlineItem(4)],
        ...overrides,
      });
    expect(await cache.putOutline(prepend({ expectedOldestPosition: position(4) }))).toBe("prepend-position");
    expect(await cache.putOutline(prepend({ pageSnapshotLength: 9 }))).toBe("page-authority");
    expect(
      await cache.putOutline(
        prepend({ meta: sessionMeta(INCARNATION, { outlineComplete: true, oldestOutlinePosition: position(5) }) }),
      ),
    ).toBe("applied");
    const session = (await cache.getSession(HUB, key)).session;
    expect(session?.meta.snapshotLength).toBe(10);
    expect(session?.meta.oldestOutlinePosition).toEqual(position(3));
    expect(session?.meta.outlineComplete).toBe(true);
    expect(session === undefined ? [] : entries(session.items)).toEqual([3, 4, 5, 6]);
  });

  it("refuses body rows without a committed session and merges them by version", async () => {
    const cache = port();
    const key = transcriptCacheKey(HUB, HOST, SESSION, INCARNATION);
    const fence = await cache.readFence(HUB, [REF]);
    expect(await putBodyWith(cache, key, body("transcript-1", 1, 100), fence, REF)).toBe("session-missing");
    expect(
      await cache.putOutline(
        outlineWrite({
          items: [
            outlineItem(1, {
              item: { id: "item-1", turnId: "turn-1", type: "commandExecution", text: "" },
            }),
          ],
        }),
      ),
    ).toBe("applied");
    expect((await cache.getBodies(HUB, key, ["transcript-1"])).size).toBe(0);
    expect(await putBodyWith(cache, key, body("transcript-1", 1, 100), fence, REF)).toBe("applied");
    const fresh = await cache.readFence(HUB, [REF]);
    expect(await putBodyWith(cache, key, body("transcript-2", 2, 100), fresh, REF)).toBe("applied");
    expect((await cache.getBodies(HUB, key, ["transcript-2"])).get("transcript-2")?.version).toBe(2);
    expect(
      await cache.putBodies(HUB, key, [body("transcript-2", 2, 100), body("transcript-2", 3, 100, "newer")], fresh, [
        REF,
      ]),
    ).toBe("applied");
    expect((await cache.getBodies(HUB, key, ["transcript-2"])).get("transcript-2")?.version).toBe(3);
    expect((await cache.getBodies(HUB, key, ["transcript-2"])).get("transcript-2")?.item.text).toBe("newer");
    expect(await putBodyWith(cache, key, body("transcript-2", 3, 100, "ignored"), fresh, REF)).toBe("applied");
    expect((await cache.getBodies(HUB, key, ["transcript-2"])).get("transcript-2")?.item.text).toBe("newer");
    const replacement = writeFor("inc-2", {
      sourceAuthority: authority({ incarnation: "inc-2", epoch: 2 }),
      items: [outlineItem(1)],
    });
    expect(await cache.putOutline(replacement)).toBe("applied");
    expect(await putBodyWith(cache, key, body("transcript-2", 4, 100), fresh, REF)).toBe("session-missing");
  });

  // The memory port keeps the legacy strict budget and TTL policy. The web
  // port makes the same decisions in metadata-only housekeeping, covered by
  // its own checks below.
  if (create === memoryHarness) {
    it("evicts expired sessions, then non-active bodies, active bodies, and whole non-active sessions", async () => {
      let now = NOW;
      const expiring = port({ ttlMs: 1_000, now: () => now });
      expect(
        await expiring.putOutline(
          outlineWrite({ meta: sessionMeta(INCARNATION, { archived: true }), items: [outlineItem(1)] }),
        ),
      ).toBe("applied");
      now = NOW + 5_000;
      const secondKey = transcriptCacheKey(HUB, HOST, "session-2", "inc-2");
      expect(await putOtherSession(expiring, secondKey, "session-2", "ref-2", "inc-2", now)).toBe("applied");
      expect(
        (await expiring.getSession(HUB, transcriptCacheKey(HUB, HOST, SESSION, INCARNATION))).session,
      ).toBeUndefined();
      expect(await expiring.count(HUB)).toBe(1);

      const budget = 80_000;
      const bodies = port({ maxBytes: budget });
      const keyA = transcriptCacheKey(HUB, HOST, SESSION, INCARNATION);
      const keyB = transcriptCacheKey(HUB, HOST, "session-2", "inc-2");
      expect(await bodies.putOutline(outlineWrite({ items: [outlineItem(1)] }))).toBe("applied");
      expect(await putBody(bodies, keyA, body("a-1", 1, 50_000), REF)).toBe("applied");
      expect(await putOtherSession(bodies, keyB, "session-2", "ref-2", "inc-2")).toBe("applied");
      expect(
        await bodies.putBodies(HUB, keyB, [body("b-1", 1, 50_000)], await bodies.readFence(HUB, ["ref-2"]), ["ref-2"]),
      ).toBe("applied");
      expect((await bodies.getBodies(HUB, keyA, ["a-1"])).size).toBe(0);
      expect((await bodies.getBodies(HUB, keyB, ["b-1"])).has("b-1")).toBe(true);
      expect((await bodies.getSession(HUB, keyA)).session).toBeDefined();
      expect(await putBody(bodies, keyA, body("a-2", 1, 50_000), REF)).toBe("applied");
      expect((await bodies.getBodies(HUB, keyA, ["a-1"])).size).toBe(0);
      expect((await bodies.getBodies(HUB, keyA, ["a-2"])).has("a-2")).toBe(true);
      expect((await bodies.getSession(HUB, keyA)).session).toBeDefined();
      expect(await putBody(bodies, keyA, body("a-3", 1, 50_000), REF)).toBe("applied");
      expect((await bodies.getBodies(HUB, keyA, ["a-2"])).size).toBe(0);
      expect((await bodies.getBodies(HUB, keyA, ["a-3"])).has("a-3")).toBe(true);
      expect((await bodies.getSession(HUB, keyA)).session).toBeDefined();

      const tiny = port({ maxBytes: 200 });
      const tinyKeyA = transcriptCacheKey(HUB, HOST, SESSION, INCARNATION);
      const tinyKeyB = transcriptCacheKey(HUB, HOST, "session-2", "inc-2");
      expect(await tiny.putOutline(outlineWrite({ items: [outlineItem(1)] }))).toBe("applied");
      expect(await putOtherSession(tiny, tinyKeyB, "session-2", "ref-2", "inc-2")).toBe("applied");
      expect((await tiny.getSession(HUB, tinyKeyA)).session).toBeUndefined();
      expect((await tiny.getSession(HUB, tinyKeyB)).session).toBeDefined();
      expect(await tiny.putOutline(outlineWrite({ items: [outlineItem(1)] }))).toBe("applied");
      const tinySession = (await tiny.getSession(HUB, tinyKeyA)).session;
      expect(tinySession === undefined ? 0 : tinySession.meta.outlineBytes).toBeGreaterThan(200);
      expect(await putBody(tiny, tinyKeyA, body("a-1", 1, 10), REF)).toBe("skipped");
      expect((await tiny.getBodies(HUB, tinyKeyA, ["a-1"])).size).toBe(0);
    });

    it("skips a body write that cannot fit after eviction", async () => {
      const cache = port({ maxBytes: 50 });
      const key = transcriptCacheKey(HUB, HOST, SESSION, INCARNATION);
      expect(await cache.putOutline(outlineWrite({ items: [outlineItem(1)] }))).toBe("applied");
      const outline = (await cache.getSession(HUB, key)).session;
      expect(outline === undefined ? 0 : outline.meta.outlineBytes).toBeGreaterThan(50);
      expect(await putBody(cache, key, body("a-1", 1, 10), REF)).toBe("skipped");
      expect((await cache.getBodies(HUB, key, ["a-1"])).size).toBe(0);
    });

    it("evicts a whole non-active session to fit a body write", async () => {
      const maxBytes = 4_000;
      const cache = port({ maxBytes });
      const keyA = transcriptCacheKey(HUB, HOST, SESSION, INCARNATION);
      const keyB = transcriptCacheKey(HUB, HOST, "session-2", "inc-2");
      expect(await cache.putOutline(outlineWrite({ items: [outlineItem(1)] }))).toBe("applied");
      expect(await putOtherSession(cache, keyB, "session-2", "ref-2", "inc-2")).toBe("applied");
      const outlineBytesA = (await cache.getSession(HUB, keyA)).session?.meta.outlineBytes ?? 0;
      // This body fits only once the other session's outline is gone.
      const size = maxBytes - outlineBytesA;
      expect(size).toBeGreaterThan(0);
      expect(await putBody(cache, keyA, body("a-1", 1, size), REF)).toBe("applied");
      expect((await cache.getSession(HUB, keyB)).session).toBeUndefined();
      expect((await cache.getBodies(HUB, keyA, ["a-1"])).has("a-1")).toBe(true);
    });

    it("keeps a replaced body out of eviction and skips net growth that still exceeds the cap", async () => {
      const maxBytes = 4_000;
      const cache = port({ maxBytes });
      const key = transcriptCacheKey(HUB, HOST, SESSION, INCARNATION);
      expect(await cache.putOutline(outlineWrite({ items: [outlineItem(1)] }))).toBe("applied");
      const outlineBytes = (await cache.getSession(HUB, key)).session?.meta.outlineBytes ?? 0;
      expect(await putBody(cache, key, body("a-1", 1, 50), REF)).toBe("applied");
      const grown = maxBytes - outlineBytes + 10;
      expect(grown).toBeGreaterThan(50);
      expect(grown).toBeLessThanOrEqual(maxBytes);
      expect(await putBody(cache, key, body("a-1", 2, grown), REF)).toBe("skipped");
      const stored = (await cache.getBodies(HUB, key, ["a-1"])).get("a-1");
      expect(stored?.version).toBe(1);
      expect(stored?.encodedBytes).toBe(50);
    });

    it("expires archived sessions past the TTL while keeping and counting unarchived sessions", async () => {
      let now = NOW;
      const cache = port({ ttlMs: 1_000, now: () => now });
      const archivedKey = transcriptCacheKey(HUB, HOST, "session-archived", "inc-a");
      const unarchivedKey = transcriptCacheKey(HUB, HOST, "session-unarchived", "inc-u");
      expect(
        await cache.putOutline(otherSessionWrite(archivedKey, "ref-archived", "session-archived", "inc-a", true)),
      ).toBe("applied");
      expect(
        await cache.putOutline(otherSessionWrite(unarchivedKey, "ref-unarchived", "session-unarchived", "inc-u")),
      ).toBe("applied");
      now = NOW + 5_000;
      expect(await cache.count(HUB)).toBe(1);
      const freshKey = transcriptCacheKey(HUB, HOST, "session-fresh", "inc-f");
      expect(await cache.putOutline(otherSessionWrite(freshKey, "ref-fresh", "session-fresh", "inc-f"))).toBe(
        "applied",
      );
      expect((await cache.getSession(HUB, archivedKey)).session).toBeUndefined();
      expect((await cache.getSession(HUB, unarchivedKey)).session).toBeDefined();
      expect((await cache.getSession(HUB, freshKey)).session).toBeDefined();
      expect(await cache.count(HUB)).toBe(2);
    });

    it("uses the live archive lookup for TTL expiry and falls back to the stored flag", async () => {
      let now = NOW;
      let live: boolean | undefined = false;
      const cache = port({
        ttlMs: 1_000,
        now: () => now,
        archiveLookup: (meta) => (meta.sessionId === "session-archived" ? live : undefined),
      });
      const archivedKey = transcriptCacheKey(HUB, HOST, "session-archived", "inc-a");
      const unarchivedKey = transcriptCacheKey(HUB, HOST, "session-unarchived", "inc-u");
      expect(
        await cache.putOutline(otherSessionWrite(archivedKey, "ref-archived", "session-archived", "inc-a", true)),
      ).toBe("applied");
      expect(
        await cache.putOutline(otherSessionWrite(unarchivedKey, "ref-unarchived", "session-unarchived", "inc-u")),
      ).toBe("applied");
      now = NOW + 5_000;
      expect(await cache.count(HUB)).toBe(2);
      live = undefined;
      expect(await cache.count(HUB)).toBe(1);
      const freshKey = transcriptCacheKey(HUB, HOST, "session-fresh", "inc-f");
      expect(await cache.putOutline(otherSessionWrite(freshKey, "ref-fresh", "session-fresh", "inc-f"))).toBe(
        "applied",
      );
      expect((await cache.getSession(HUB, archivedKey)).session).toBeUndefined();
      expect((await cache.getSession(HUB, unarchivedKey)).session).toBeDefined();
    });
  }

  it("marks a cached session archived by ref and ignores uncached refs", async () => {
    const cache = port();
    const key = transcriptCacheKey(HUB, HOST, SESSION, INCARNATION);
    expect(await cache.putOutline(outlineWrite({ items: [outlineItem(1)] }))).toBe("applied");
    let writes = 0;
    const stop = cache.subscribeWrites(() => {
      writes += 1;
    });
    await cache.setSessionArchived?.(HUB, [REF, REF, "missing"], true);
    expect(writes).toBe(1);
    expect((await cache.getSession(HUB, key)).session?.meta.archived).toBe(true);
    await cache.setSessionArchived?.(HUB, [REF], true);
    expect(writes).toBe(1);
    await cache.setSessionArchived?.(HUB, [REF], false);
    expect(writes).toBe(2);
    expect((await cache.getSession(HUB, key)).session?.meta.archived).toBe(false);
    await expect(cache.setSessionArchived?.(HUB, ["missing"], true)).resolves.toBeUndefined();
    expect(writes).toBe(2);
    stop();
  });
});

describe("IndexedDBTranscriptCachePort", () => {
  const opened: CacheHarness[] = [];

  afterEach(async () => {
    for (const harness of opened.splice(0)) await harness.dispose();
  });

  function port(options: CacheTestOptions = {}): CachePortWithSessionLookup {
    const harness = indexedDBHarness(options);
    opened.push(harness);
    return harness.port;
  }

  async function settleHousekeeping(delay = 30_000): Promise<void> {
    const hold = holdNextWriteTransaction([
      "sessionMeta",
      "itemBodies",
      "messageText",
      "sessionRefs",
      "outlineItems",
      "turns",
    ]);
    await vi.advanceTimersByTimeAsync(delay);
    await hold.reached;
    hold.release();
  }

  it("drops every legacy v4 store on the v6 upgrade and opens usable v6 stores", async () => {
    expect(SESSION_CACHE_DATABASE_VERSION).toBe(6);
    expect(TRANSCRIPT_CACHE_DATABASE_VERSION).toBe(6);
    const indexedDB = new IDBFactory();
    const name = `transcript-cache-upgrade-${crypto.randomUUID()}`;
    // The synthetic predecessor is a literal v4 database, so the port's open
    // exercises the same upgrade a browser holding v4 rows performs.
    const legacyVersion = 4;
    const seed = new Promise<void>((resolve, reject) => {
      const request = indexedDB.open(name, legacyVersion);
      request.addEventListener(
        "upgradeneeded",
        () => {
          const database = request.result;
          const meta = database.createObjectStore("meta", { keyPath: "historyKey" });
          meta.createIndex("current", "current");
          database.createObjectStore("records", { keyPath: "historyKey" });
          database.createObjectStore("currentMeta", { keyPath: "historyKey" });
          database.createObjectStore("current", { keyPath: "historyKey" });
          database.createObjectStore("transcriptItems", { keyPath: ["historyKey", "transcriptKey"] });
          database.createObjectStore("transcriptTurns", { keyPath: ["historyKey", "turnId"] });
          database.createObjectStore("transcriptCoverage", { keyPath: ["historyKey", "rangeId"] });
          database.createObjectStore("transcriptMeta", { keyPath: "historyKey" });
        },
        { once: true },
      );
      request.addEventListener(
        "success",
        () => {
          const database = request.result;
          const transaction = database.transaction(["transcriptCoverage", "transcriptItems"], "readwrite");
          const done = transactionDone(transaction);
          transaction.objectStore("transcriptCoverage").put({
            historyKey: "legacy",
            rangeId: "range",
            kind: "read",
            start: null,
            end: null,
            representedSnapshot: 0,
            boundary: "boundary",
          });
          transaction.objectStore("transcriptItems").put({
            historyKey: "legacy",
            transcriptKey: "transcript-1",
            position: { entry: 1, item: 0 },
            version: 1,
            item: { id: "item-1", turnId: "turn-1", type: "agentMessage", text: "legacy" },
          });
          done.then(() => {
            database.close();
            resolve();
          }, reject);
        },
        { once: true },
      );
      request.addEventListener("error", () => reject(request.error), { once: true });
    });
    await seed;
    const cache = makePort(indexedDB, name);
    try {
      expect(await cache.readFence(HUB, [REF])).toEqual({ clearEpoch: 0, refGenerations: { [REF]: 0 } });
      expect(await cache.putOutline(outlineWrite({ items: [outlineItem(1)] }))).toBe("applied");
      const database = await openDatabase(indexedDB, name);
      expect(database.version).toBe(TRANSCRIPT_CACHE_DATABASE_VERSION);
      expect(Array.from(database.objectStoreNames).sort()).toEqual([
        "cacheState",
        "itemBodies",
        "messageText",
        "outlineItems",
        "refGenerations",
        "sessionMeta",
        "sessionRefs",
        "turns",
      ]);
      database.close();
    } finally {
      cache.close();
      await deleteDatabase(indexedDB, name);
    }
  });

  it("resets v5 derived rows on the v6 upgrade while keeping both fences", async () => {
    const indexedDB = new IDBFactory();
    const name = `transcript-cache-v5-reset-${crypto.randomUUID()}`;
    const key = transcriptCacheKey(HUB, HOST, SESSION, INCARNATION);
    const seed = new Promise<void>((resolve, reject) => {
      const request = indexedDB.open(name, 5);
      request.addEventListener(
        "upgradeneeded",
        () => {
          upgradeTranscriptCache(request.result);
          request.result.deleteObjectStore("messageText");
          request.result.createObjectStore("unrelated").put(73, 1);
        },
        { once: true },
      );
      request.addEventListener(
        "success",
        () => {
          const database = request.result;
          const transaction = database.transaction(
            ["cacheState", "refGenerations", "sessionMeta", "sessionRefs", "outlineItems", "turns", "itemBodies"],
            "readwrite",
          );
          transaction.objectStore("cacheState").put({ hubScope: HUB, clearEpoch: 7 });
          transaction.objectStore("refGenerations").put({ hubScope: HUB, ref: REF, generation: 3 });
          transaction.objectStore("sessionMeta").put(sessionMeta());
          transaction.objectStore("sessionRefs").put({ hubScope: HUB, ref: REF, cacheKey: key, updatedAt: NOW });
          transaction.objectStore("outlineItems").put(outlineRow(key, outlineItem(1)));
          transaction.objectStore("turns").put(turnRow(key, turn("turn-1")));
          transaction.objectStore("itemBodies").put({ cacheKey: key, ...body("transcript-1", 1, 100) });
          transactionDone(transaction).then(() => {
            database.close();
            resolve();
          }, reject);
        },
        { once: true },
      );
      request.addEventListener("error", () => reject(request.error), { once: true });
    });
    await seed;
    const cache = makePort(indexedDB, name);
    try {
      expect(await cache.readFence(HUB, [REF])).toEqual({ clearEpoch: 7, refGenerations: { [REF]: 3 } });
      expect(await cache.count(HUB)).toBe(0);
      expect((await cache.getSessionByRef(HUB, REF)).session).toBeUndefined();
      expect(await cache.putOutline(outlineWrite({ fence: await cache.readFence(HUB, [REF]) }))).toBe("applied");
      expect(await cache.count(HUB)).toBe(1);
      const database = await openDatabase(indexedDB, name);
      try {
        expect(await requestResult(database.transaction("unrelated").objectStore("unrelated").get(1))).toBe(73);
      } finally {
        database.close();
      }
    } finally {
      cache.close();
      await deleteDatabase(indexedDB, name);
    }
  });

  it("bumps the stored clear epoch through the v6 cacheState row", async () => {
    const indexedDB = new IDBFactory();
    const name = `transcript-cache-epoch-${crypto.randomUUID()}`;
    const cache = new IndexedDBTranscriptCachePort({ indexedDB, keyRange: IDBKeyRange, databaseName: name });
    try {
      // Create the v6 stores through the port, then move the epoch row behind
      // its back the way a sibling tab's committed clear would.
      expect(await cache.readFence(HUB, [REF])).toEqual({ clearEpoch: 0, refGenerations: { [REF]: 0 } });
      await bumpCacheEpochRow(indexedDB, 7, HUB, name);
      const database = await openDatabase(indexedDB, name);
      const transaction = database.transaction(CACHE_STATE_STORE, "readonly");
      const row = await new Promise<{ hubScope: string; clearEpoch: number } | undefined>((resolve, reject) => {
        const request = transaction.objectStore(CACHE_STATE_STORE).get(HUB);
        request.addEventListener(
          "success",
          () => resolve(request.result as { hubScope: string; clearEpoch: number } | undefined),
          {
            once: true,
          },
        );
        request.addEventListener("error", () => reject(request.error), { once: true });
      });
      database.close();
      expect(row).toEqual({ hubScope: HUB, clearEpoch: 7 });
      // The port's own epoch read agrees with the row the bumper wrote.
      expect((await cache.readFence(HUB, [REF])).clearEpoch).toBe(7);
    } finally {
      cache.close();
      await deleteDatabase(indexedDB, name);
    }
  });

  it("a read deadline spares a sibling write and keeps their connection reusable", async () => {
    const indexedDB = new IDBFactory();
    const name = `transcript-cache-deadline-${crypto.randomUUID()}`;
    const cache = makePort(indexedDB, name, { lookupDeadlineMs: 25 });
    const open = vi.spyOn(indexedDB, "open");
    const hold = holdNextTransaction(["cacheState", "refGenerations"], "readonly");
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    try {
      const timedOut = expect(cache.readFence(HUB, [REF])).rejects.toBeInstanceOf(Error);
      await hold.reached;
      const sibling = cache.putOutline(outlineWrite({ items: [outlineItem(1)] }));
      await vi.advanceTimersByTimeAsync(25);
      await timedOut;
      expect(await sibling).toBe("applied");
      expect((await cache.getSessionByRef(HUB, REF)).session?.items).toHaveLength(1);
      expect(open).toHaveBeenCalledTimes(1);
    } finally {
      hold.release();
      cache.close();
      vi.useRealTimers();
      await deleteDatabase(indexedDB, name);
    }
  });

  it("applies the lookup deadline while the database open is stalled", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const cache = new IndexedDBTranscriptCachePort({
      indexedDB: neverSettlingFactory(),
      keyRange: IDBKeyRange,
      databaseName: `transcript-cache-open-deadline-${crypto.randomUUID()}`,
      lookupDeadlineMs: 25,
    });
    let settled: unknown;
    try {
      void cache.readFence(HUB, [REF]).then(
        () => {
          settled = "resolved";
        },
        (error: unknown) => {
          settled = error;
        },
      );
      await vi.advanceTimersByTimeAsync(25);
      expect(settled).toBeInstanceOf(Error);
    } finally {
      cache.close();
      vi.useRealTimers();
    }
  });

  it("round-trips paged outline rows across a reopen and keeps them without a write-time sweep", async () => {
    const indexedDB = new IDBFactory();
    const name = `transcript-cache-reopen-${crypto.randomUUID()}`;
    const open = (options: CacheTestOptions = {}) => makePort(indexedDB, name, options);
    const first = open();
    try {
      expect(
        await first.putOutline(
          outlineWrite({
            meta: sessionMeta(INCARNATION, { oldestOutlinePosition: position(5) }),
            items: [outlineItem(5), outlineItem(6)],
          }),
        ),
      ).toBe("applied");
      const fence = await first.readFence(HUB, [REF]);
      expect(
        await first.putOutline(
          outlineWrite({
            mode: "prepend",
            fence,
            sourceAuthority: authority(),
            expectedOldestPosition: position(5),
            pageSnapshotLength: 10,
            items: [outlineItem(3), outlineItem(4)],
          }),
        ),
      ).toBe("applied");
    } finally {
      first.close();
    }
    // A fresh port over the same database serves the paged rows the closed
    // port committed, oldest frontier included.
    const second = open();
    try {
      const session = (await second.getSessionByRef(HUB, REF)).session;
      expect(session?.meta.oldestOutlinePosition).toEqual(position(3));
      expect(session === undefined ? [] : entries(session.items)).toEqual([3, 4, 5, 6]);
    } finally {
      second.close();
    }
    // A small configured target is a soft idle-cleanup target, not a write-time
    // cap: writing another session keeps both until housekeeping says otherwise.
    const third = open({ maxBytes: 200 });
    try {
      expect(await third.count(HUB)).toBe(1);
      const otherKey = transcriptCacheKey(HUB, HOST, "session-other", "inc-2");
      expect(await putOtherSession(third, otherKey, "session-other", "ref-other", "inc-2")).toBe("applied");
    } finally {
      third.close();
    }
    const fourth = open();
    try {
      const session = (await fourth.getSessionByRef(HUB, REF)).session;
      expect(session === undefined ? [] : entries(session.items)).toEqual([3, 4, 5, 6]);
      expect(await fourth.count(HUB)).toBe(2);
    } finally {
      fourth.close();
      await deleteDatabase(indexedDB, name);
    }
  });

  it("foreground lookup shares reads", async () => {
    const cache = port();
    await cache.putOutline(outlineWrite({ items: [outlineItem(1)] }));
    const transactions = vi.spyOn(IDBDatabase.prototype, "transaction");
    try {
      const { session } = await cache.getSessionByRef(HUB, REF, true);
      expect(session?.items).toHaveLength(1);
      await nextRealTask();
      const sameHourWriters = transactions.mock.results.filter(({ value }) => value.mode === "readwrite").length;
      expect(sameHourWriters).toBe(0);
    } finally {
      transactions.mockRestore();
    }
  });

  it("rolls back a stalled hourly recency write so later lookups can read", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    let now = NOW;
    const cache = port({ now: () => now, lookupDeadlineMs: 25 });
    let keepAlive = true;
    const put = IDBObjectStore.prototype.put;
    const puts = vi.spyOn(IDBObjectStore.prototype, "put");
    try {
      await cache.putOutline(outlineWrite({ items: [outlineItem(1)] }));
      await settleHousekeeping();
      now += 60 * 60 * 1000;
      const writing = new Promise<void>((resolve) => {
        puts.mockImplementationOnce(function (this: IDBObjectStore, ...args) {
          // Pending requests keep the actual writer lock until abort or release.
          const pulse = () => {
            if (keepAlive) this.count().addEventListener("success", pulse);
          };
          pulse();
          const request = put.apply(this, args);
          request.addEventListener("success", () => resolve());
          return request;
        });
      });
      const lookup = cache.getSessionByRef(HUB, REF, true);
      await writing;
      const opened = await Promise.race([lookup, nextRealTask().then(() => undefined)]);
      expect(opened?.session?.meta.accessedAt).toBe(now);
      const queued = expect(cache.getSessionByRef(HUB, REF)).rejects.toBeInstanceOf(Error);
      await vi.advanceTimersByTimeAsync(25);
      await queued;
      await vi.advanceTimersByTimeAsync(15_000 - 25);
      keepAlive = false;
      expect((await cache.getSessionByRef(HUB, REF)).session?.meta.accessedAt).toBe(NOW);
    } finally {
      keepAlive = false;
      puts.mockRestore();
      vi.useRealTimers();
    }
  });

  it.each(["archive", "clear", "delete and recreate", "foreground open"])(
    "keeps a newer %s when an hourly read finishes late",
    async (change) => {
      let now = NOW;
      const cache = port({ now: () => now });
      const write = outlineWrite({ items: [outlineItem(1)] });
      await cache.putOutline(write);
      now += 60 * 60 * 1000;
      const openedAt = now;
      const hold = holdNextTransaction(
        ["cacheState", "refGenerations", "sessionRefs", "sessionMeta", "outlineItems", "turns"],
        "readonly",
      );
      try {
        const lookup = cache.getSessionByRef(HUB, REF, true);
        expect(await Promise.race([hold.reached.then(() => true), lookup.then(() => false)])).toBe(true);
        if (change === "archive") await cache.setSessionArchived?.(HUB, [REF], true);
        else if (change === "clear") await cache.clear(HUB);
        else if (change === "foreground open") {
          now += 60 * 60 * 1000;
          await cache.getSessionByRef(HUB, REF, true);
          await nextRealTask();
        } else {
          await cache.deleteSessionsByRefs(HUB, [REF]);
          now = NOW;
          await cache.putOutline({ ...write, fence: await cache.readFence(HUB, [REF]) });
        }
        const { session: latest } = await cache.getSessionByRef(HUB, REF);
        hold.release();
        expect((await lookup).session?.items).toHaveLength(1);
        await nextRealTask();
        const reopened = await cache.getSessionByRef(HUB, REF);
        if (change === "archive") {
          expect(latest?.meta.archived).toBe(true);
          expect(reopened.session).toEqual({ ...latest, meta: { ...latest?.meta, accessedAt: openedAt } });
        } else if (change === "clear") {
          expect(reopened.session).toBeUndefined();
          expect(await cache.count(HUB)).toBe(0);
        } else {
          expect(latest?.meta.accessedAt).toBe(now);
          expect(reopened.session).toEqual(latest);
        }
      } finally {
        hold.release();
      }
    },
  );

  it("refreshes recency only for foreground opens and at most once an hour", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    let now = NOW;
    const cache = port({ now: () => now });
    const puts = vi.spyOn(IDBObjectStore.prototype, "put");
    try {
      await cache.putOutline(outlineWrite({ items: [outlineItem(1)] }));
      await settleHousekeeping();
      puts.mockClear();
      now += 2 * 60 * 60 * 1000;
      expect((await cache.getSessionByRef(HUB, REF)).session?.meta.accessedAt).toBe(NOW);
      await nextRealTask();
      expect((await cache.getSessionByRef(HUB, REF, true)).session?.meta.accessedAt).toBe(now);
      expect(puts).not.toHaveBeenCalled();
      await nextRealTask();
      const refreshed = now;
      now += 60 * 1000;
      expect((await cache.getSessionByRef(HUB, REF, true)).session?.meta.accessedAt).toBe(refreshed);
      expect(puts).toHaveBeenCalledTimes(1);
      expect(vi.getTimerCount()).toBe(0);
    } finally {
      puts.mockRestore();
      vi.useRealTimers();
    }
  });

  it("counts a cold archived session instead of expiring it on read", async () => {
    let now = NOW;
    const cache = port({ now: () => now });
    await cache.putOutline(
      outlineWrite({ meta: sessionMeta(INCARNATION, { archived: true }), items: [outlineItem(1)] }),
    );
    now += 365 * 24 * 60 * 60 * 1000;
    expect(await cache.count(HUB)).toBe(1);
    expect((await cache.getSessionByRef(HUB, REF)).session).toBeDefined();
  });

  it("keeps old sessions and optional bodies while total size stays between passes", async () => {
    let now = NOW;
    const cache = port({ maxBytes: 100, now: () => now });
    const archivedKey = transcriptCacheKey(HUB, HOST, "session-archived", "inc-a");
    const unarchivedKey = transcriptCacheKey(HUB, HOST, "session-unarchived", "inc-u");
    expect(
      await cache.putOutline(otherSessionWrite(archivedKey, "ref-archived", "session-archived", "inc-a", true)),
    ).toBe("applied");
    expect(
      await cache.putOutline(otherSessionWrite(unarchivedKey, "ref-unarchived", "session-unarchived", "inc-u")),
    ).toBe("applied");
    const unarchivedFence = await cache.readFence(HUB, ["ref-unarchived"]);
    expect(
      await cache.putBodies(HUB, unarchivedKey, [body("optional-1", 1, 60)], unarchivedFence, ["ref-unarchived"]),
    ).toBe("applied");
    now += 365 * 24 * 60 * 60 * 1000;
    expect(await cache.count(HUB)).toBe(2);
    expect((await cache.getSession(HUB, archivedKey)).session).toBeDefined();
    expect((await cache.getBodies(HUB, unarchivedKey, ["optional-1"])).has("optional-1")).toBe(true);
  });

  it("keeps the complete long message when housekeeping clears cold optional payloads", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    try {
      const now = 2 * 60 * 60 * 1000;
      const cache = port({ maxBytes: 100, now: () => now });
      const coldKey = transcriptCacheKey(HUB, HOST, "session-cold", "inc-c");
      const coldRef = "ref-cold";
      const text = "retained conversation ".repeat(1_000);
      expect(
        await cache.putOutline(
          otherSessionWrite(coldKey, coldRef, "session-cold", "inc-c", false, [
            outlineItem(1, {
              item: { id: "item-1", turnId: "turn-1", type: "agentMessage", text },
            }),
          ]),
        ),
      ).toBe("applied");
      expect(
        await cache.putBodies(HUB, coldKey, [body("optional-1", 1, 60)], await cache.readFence(HUB, [coldRef]), [
          coldRef,
        ]),
      ).toBe("applied");
      expect(await cache.putOutline(outlineWrite({ items: [outlineItem(1)] }))).toBe("applied");

      await settleHousekeeping();

      expect((await cache.getBodies(HUB, coldKey, ["optional-1"])).size).toBe(0);
      const cold = (await cache.getSession(HUB, coldKey)).session;
      expect(cold?.meta.bodyBytes).toBe(0);
      expect(cold?.items[0]?.item.bodyOmitted).toBe(true);
      expect((await cache.getBodies(HUB, coldKey, ["transcript-1"])).get("transcript-1")?.item.text).toBe(text);
    } finally {
      vi.useRealTimers();
    }
  });

  it.each([15 * 60_000, 60 * 60_000 - 1])(
    "reclaims cold detail after growth during the cooldown at +%i ms",
    async (elapsed) => {
      vi.useFakeTimers({ now: NOW, toFake: ["setTimeout", "clearTimeout", "Date"] });
      try {
        const cache = port({ maxBytes: 1_000_000, now: Date.now });
        const coldKey = transcriptCacheKey(HUB, HOST, "session-cold", "inc-c");
        const coldRef = "ref-cold";
        expect(
          await cache.putOutline(otherSessionWrite(coldKey, coldRef, "session-cold", "inc-c", false, [outlineItem(1)])),
        ).toBe("applied");
        expect(
          await cache.putBodies(HUB, coldKey, [body("cold-1", 1, 60)], await cache.readFence(HUB, [coldRef]), [
            coldRef,
          ]),
        ).toBe("applied");
        expect(await cache.putOutline(outlineWrite({ items: [outlineItem(1)] }))).toBe("applied");
        await settleHousekeeping();
        expect((await cache.getBodies(HUB, coldKey, ["cold-1"])).has("cold-1")).toBe(true);
        expect((await cache.getSession(HUB, coldKey)).session?.meta.bodyBytes).toBeGreaterThan(0);

        const active = (await cache.getSessionByRef(HUB, REF, true)).session!;
        await vi.advanceTimersByTimeAsync(elapsed);
        expect(
          await cache.putBodies(
            HUB,
            active.meta.cacheKey,
            [body("opened", 1, 1_000_000)],
            await cache.readFence(HUB, [REF]),
            [REF],
          ),
        ).toBe("applied");
        const remaining = Math.max(30_000, 60 * 60_000 - elapsed);
        await vi.advanceTimersByTimeAsync(remaining - 1);
        expect((await cache.getBodies(HUB, coldKey, ["cold-1"])).size).toBe(1);
        await vi.advanceTimersByTimeAsync(1);
        expect((await cache.getBodies(HUB, coldKey, ["cold-1"])).size).toBe(0);
        expect((await cache.getBodies(HUB, active.meta.cacheKey, ["opened"])).size).toBe(1);
        expect((await cache.getSession(HUB, coldKey)).session?.items).toHaveLength(1);
      } finally {
        vi.useRealTimers();
      }
    },
  );

  it("clears archived optional bodies first and bounds one pass", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    try {
      let now = NOW;
      const cache = port({ maxBytes: 10, now: () => now });
      const archivedKey = transcriptCacheKey(HUB, HOST, "session-archived", "inc-a");
      const archivedRef = "ref-archived";
      now = NOW - 1_000;
      expect(
        await cache.putOutline(
          otherSessionWrite(archivedKey, archivedRef, "session-archived", "inc-a", true, [outlineItem(1)]),
        ),
      ).toBe("applied");
      expect(
        await cache.putBodies(HUB, archivedKey, [body("archived-1", 1, 1)], await cache.readFence(HUB, [archivedRef]), [
          archivedRef,
        ]),
      ).toBe("applied");
      const liveKeys: string[] = [];
      for (let index = 0; index < 19; index += 1) {
        now = NOW + index;
        const key = transcriptCacheKey(HUB, HOST, `live-${index}`, "inc");
        const ref = `ref-${index}`;
        liveKeys.push(key);
        expect(
          await cache.putOutline(
            otherSessionWrite(key, ref, `live-${index}`, "inc", false, [outlineItem(1)], NOW + index),
          ),
        ).toBe("applied");
        expect(await putBody(cache, key, body(`body-${index}`, 1, 1), ref)).toBe("applied");
      }
      now = 2 * 60 * 60 * 1000;
      expect(await cache.putOutline(outlineWrite({ items: [outlineItem(1)] }))).toBe("applied");
      await settleHousekeeping();

      expect((await cache.getBodies(HUB, archivedKey, ["archived-1"])).size).toBe(0);
      expect((await cache.getBodies(HUB, liveKeys[0]!, ["body-0"])).size).toBe(0);
      expect((await cache.getBodies(HUB, liveKeys[18]!, ["body-18"])).has("body-18")).toBe(true);
      let remaining = 0;
      for (const [index, key] of liveKeys.entries()) {
        if ((await cache.getBodies(HUB, key, [`body-${index}`])).size > 0) remaining += 1;
      }
      expect(remaining).toBe(4);
    } finally {
      vi.useRealTimers();
    }
  });

  it("uses the live archive lookup to rank housekeeping victims", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    try {
      let now = NOW;
      const archivedKey = transcriptCacheKey(HUB, HOST, "session-archived", "inc-a");
      const archivedRef = "ref-archived";
      const cache = port({
        maxBytes: 10,
        now: () => now,
        archiveLookup: (meta) => (meta.requestedRefs.includes(archivedRef) ? false : undefined),
      });
      const liveKeys: string[] = [];
      for (let index = 0; index < 19; index += 1) {
        now = NOW + index;
        const key = transcriptCacheKey(HUB, HOST, `live-${index}`, "inc");
        const ref = `ref-${index}`;
        liveKeys.push(key);
        expect(
          await cache.putOutline(
            otherSessionWrite(key, ref, `live-${index}`, "inc", false, [outlineItem(1)], NOW + index),
          ),
        ).toBe("applied");
        expect(await putBody(cache, key, body(`body-${index}`, 1, 1), ref)).toBe("applied");
      }
      now = NOW + 100;
      expect(
        await cache.putOutline(
          otherSessionWrite(archivedKey, archivedRef, "session-archived", "inc-a", true, [outlineItem(1)], now),
        ),
      ).toBe("applied");
      expect(await putBody(cache, archivedKey, body("archived-1", 1, 1), archivedRef)).toBe("applied");
      now = NOW + 200;
      expect(await cache.putOutline(outlineWrite({ items: [outlineItem(1)] }))).toBe("applied");
      await settleHousekeeping();

      expect((await cache.getBodies(HUB, archivedKey, ["archived-1"])).has("archived-1")).toBe(true);
      expect((await cache.getBodies(HUB, liveKeys[0]!, ["body-0"])).size).toBe(0);
    } finally {
      vi.useRealTimers();
    }
  });

  it("reclaims optional bodies past the oldest empty sessions", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    try {
      let now = NOW;
      const cache = port({ maxBytes: 10, now: () => now });
      for (let index = 0; index < 16; index += 1) {
        now = NOW + index;
        const key = transcriptCacheKey(HUB, HOST, `empty-${index}`, "inc");
        const ref = `ref-empty-${index}`;
        expect(
          await cache.putOutline(
            otherSessionWrite(key, ref, `empty-${index}`, "inc", false, [outlineItem(1)], NOW + index),
          ),
        ).toBe("applied");
      }
      const detailedKeys: string[] = [];
      for (let index = 16; index < 20; index += 1) {
        now = NOW + index;
        const key = transcriptCacheKey(HUB, HOST, `detailed-${index}`, "inc");
        const ref = `ref-detailed-${index}`;
        detailedKeys.push(key);
        expect(
          await cache.putOutline(
            otherSessionWrite(key, ref, `detailed-${index}`, "inc", false, [outlineItem(1)], NOW + index),
          ),
        ).toBe("applied");
        expect(await putBody(cache, key, body(`body-${index}`, 1, 1), ref)).toBe("applied");
      }
      now = 2 * 60 * 60 * 1000;
      expect(await cache.putOutline(outlineWrite({ items: [outlineItem(1)] }))).toBe("applied");
      await settleHousekeeping();

      for (const [index, key] of detailedKeys.entries()) {
        expect((await cache.getBodies(HUB, key, [`body-${index + 16}`])).size).toBe(0);
      }
    } finally {
      vi.useRealTimers();
    }
  });

  it("clears optional bodies before a quota pass deletes any conversation", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    let putSpy: ReturnType<typeof vi.spyOn> | undefined;
    try {
      let now = NOW;
      const cache = port({ maxBytes: 10_000, now: () => now });
      const emptyKeys: string[] = [];
      for (let index = 0; index < 16; index += 1) {
        now = NOW + index;
        const key = transcriptCacheKey(HUB, HOST, `empty-${index}`, "inc");
        const ref = `ref-empty-${index}`;
        emptyKeys.push(key);
        expect(
          await cache.putOutline(
            otherSessionWrite(key, ref, `empty-${index}`, "inc", false, [outlineItem(1)], NOW + index),
          ),
        ).toBe("applied");
      }
      const detailKeys: string[] = [];
      for (let index = 16; index < 20; index += 1) {
        now = NOW + index;
        const key = transcriptCacheKey(HUB, HOST, `detailed-${index}`, "inc");
        const ref = `ref-detailed-${index}`;
        detailKeys.push(key);
        expect(
          await cache.putOutline(
            otherSessionWrite(key, ref, `detailed-${index}`, "inc", false, [outlineItem(1)], NOW + index),
          ),
        ).toBe("applied");
        expect(await putBody(cache, key, body(`body-${index}`, 1, 5_000), ref)).toBe("applied");
      }
      now = NOW + 100;
      expect(await cache.putOutline(outlineWrite({ items: [outlineItem(1)] }))).toBe("applied");

      putSpy = abortBodyWritesWithQuota();
      const hold = holdNextWriteTransaction([
        "sessionMeta",
        "itemBodies",
        "messageText",
        "sessionRefs",
        "outlineItems",
        "turns",
      ]);
      try {
        expect(
          await cache.putBodies(
            HUB,
            transcriptCacheKey(HUB, HOST, SESSION, INCARNATION),
            [body("active", 1, 100)],
            await cache.readFence(HUB, [REF]),
            [REF],
          ),
        ).toBe("skipped");
        putSpy.mockRestore();
        putSpy = undefined;

        await hold.reached;
      } finally {
        hold.release();
      }

      for (const key of emptyKeys) expect((await cache.getSession(HUB, key)).session).toBeDefined();
      for (const [index, key] of detailKeys.entries()) {
        expect((await cache.getBodies(HUB, key, [`body-${index + 16}`])).size).toBe(0);
      }
      expect(await cache.count(HUB)).toBe(21);
    } finally {
      putSpy?.mockRestore();
      vi.useRealTimers();
    }
  });

  it.each([false, true])(
    "protects the foreground through quota backoff (already cached: %s)",
    async (alreadyCached) => {
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
      let now = NOW;
      const cache = port({ maxBytes: 1_000, now: () => now });
      const coldKey = transcriptCacheKey(HUB, HOST, "session-cold", "inc-c");
      const coldRef = "ref-cold";
      const largeKey = transcriptCacheKey(HUB, HOST, "session-large", "inc-l");
      const largeRef = "ref-large";
      const activeKey = transcriptCacheKey(HUB, HOST, SESSION, INCARNATION);
      let cleanupPasses = 0;
      let cleanupCommitted = Promise.resolve();
      let transactionSpy: ReturnType<typeof vi.spyOn> | undefined;
      let putSpy: ReturnType<typeof vi.spyOn> | undefined;
      try {
        const foregroundKey = transcriptCacheKey(HUB, HOST, "session-foreground", "inc-f");
        const foregroundRef = "ref-foreground";
        now = NOW - 1_000;
        if (!alreadyCached) expect((await cache.getSessionByRef(HUB, foregroundRef, true)).session).toBeUndefined();
        expect(
          await cache.putOutline(
            otherSessionWrite(foregroundKey, foregroundRef, "session-foreground", "inc-f", false, [outlineItem(1)]),
          ),
        ).toBe("applied");
        if (alreadyCached) expect((await cache.getSessionByRef(HUB, foregroundRef, true)).session).toBeDefined();
        now = NOW;
        expect(
          await cache.putOutline(otherSessionWrite(coldKey, coldRef, "session-cold", "inc-c", false, [outlineItem(1)])),
        ).toBe("applied");
        expect(
          await cache.putBodies(HUB, coldKey, [body("cold-1", 1, 100)], await cache.readFence(HUB, [coldRef]), [
            coldRef,
          ]),
        ).toBe("applied");
        expect(
          await cache.putOutline(
            otherSessionWrite(largeKey, largeRef, "session-large", "inc-l", false, [
              outlineItem(1, {
                item: { id: "item-1", turnId: "turn-1", type: "agentMessage", text: "x".repeat(5_000) },
              }),
            ]),
          ),
        ).toBe("applied");
        expect(await cache.putOutline(outlineWrite({ items: [outlineItem(1)] }))).toBe("applied");

        const transact = IDBDatabase.prototype.transaction;
        transactionSpy = vi.spyOn(IDBDatabase.prototype, "transaction").mockImplementation(function (
          this: IDBDatabase,
          ...args: Parameters<IDBDatabase["transaction"]>
        ) {
          const transaction = transact.apply(this, args);
          if (
            transaction.mode === "readwrite" &&
            transaction.objectStoreNames.contains("itemBodies") &&
            !transaction.objectStoreNames.contains("cacheState")
          ) {
            cleanupPasses += 1;
            cleanupCommitted = new Promise<void>((resolve, reject) => {
              transaction.addEventListener("complete", () => resolve(), { once: true });
              transaction.addEventListener("abort", () => reject(transaction.error), { once: true });
            });
          }
          return transaction;
        });
        putSpy = abortBodyWritesWithQuota();
        const fence = await cache.readFence(HUB, [REF]);
        expect(await putBodyWith(cache, activeKey, body("active-fail-1", 1, 100), fence, REF)).toBe("skipped");
        expect(await putBodyWith(cache, activeKey, body("active-fail-2", 1, 100), fence, REF)).toBe("skipped");
        const chat = outlineItem(2);
        const preview = { ...chat, item: { ...chat.item, text: "", bodyOmitted: true } };
        expect(await cache.putOutline(outlineWrite({ items: [preview] }))).toBe("applied");
        const text = "reply".repeat(5_000);
        expect(
          await cache.putBodies(
            HUB,
            activeKey,
            [body(chat.transcriptKey, 1, text.length, text, "agentMessage")],
            fence,
            [REF],
          ),
        ).toBe("applied");
        expect((await cache.getBodies(HUB, activeKey, [chat.transcriptKey])).get(chat.transcriptKey)?.item.text).toBe(
          text,
        );

        putSpy.mockRestore();
        putSpy = undefined;
        now += 1_000;
        expect(await putBodyWith(cache, activeKey, body("active-backoff", 1, 60), fence, REF)).toBe("skipped");
        await vi.advanceTimersByTimeAsync(100);
        await cleanupCommitted;
        const passesAfterRejection = cleanupPasses;
        transactionSpy.mockRestore();
        transactionSpy = undefined;
        expect(passesAfterRejection).toBe(1);
        expect((await cache.getBodies(HUB, coldKey, ["cold-1"])).size).toBe(0);
        expect((await cache.getSession(HUB, coldKey)).session).toBeUndefined();
        expect((await cache.getSession(HUB, largeKey)).session).toBeUndefined();
        expect((await cache.getSession(HUB, foregroundKey)).session).toBeDefined();
        expect((await cache.getSession(HUB, activeKey)).session).toBeDefined();
        expect(await cache.count(HUB)).toBe(2);

        now += 61_000;
        expect(await putBody(cache, activeKey, body("active-1", 1, 60), REF)).toBe("applied");
        expect((await cache.getBodies(HUB, activeKey, ["active-1"])).has("active-1")).toBe(true);
      } finally {
        putSpy?.mockRestore();
        transactionSpy?.mockRestore();
        vi.useRealTimers();
      }
    },
  );

  it("reclaims cold storage before putOutline returns skipped so immediate repair applies", async () => {
    let now = NOW;
    const cache = port({ maxBytes: 1_000, now: () => now });
    const coldKey = transcriptCacheKey(HUB, HOST, "session-cold", "inc-c");
    const coldRef = "ref-cold";
    const activeKey = transcriptCacheKey(HUB, HOST, SESSION, INCARNATION);
    expect(
      await cache.putOutline(
        otherSessionWrite(coldKey, coldRef, "session-cold", "inc-c", false, [
          outlineItem(1, {
            item: { id: "item-cold", turnId: "turn-cold", type: "agentMessage", text: "c".repeat(4_000) },
          }),
        ]),
      ),
    ).toBe("applied");
    expect(
      await cache.putBodies(HUB, coldKey, [body("cold-body", 1, 100)], await cache.readFence(HUB, [coldRef]), [
        coldRef,
      ]),
    ).toBe("applied");
    now += 1_000;
    expect(
      await cache.putOutline(
        outlineWrite({ sourceAuthority: authority({ snapshotLength: 10 }), items: [outlineItem(1)] }),
      ),
    ).toBe("applied");
    expect((await cache.getSessionByRef(HUB, REF, true)).session).toBeDefined();
    const fence = await cache.readFence(HUB, [REF]);

    let quotaFull = true;
    let abortBodies = true;
    let cleanupPasses = 0;
    let armHold: ((hold: ReturnType<typeof holdIndexedDBEvent>) => void) | undefined;
    let activeHold: ReturnType<typeof holdIndexedDBEvent> | undefined;
    let onOutlineAbort: (() => void) | undefined;
    const transact = IDBDatabase.prototype.transaction;
    const txSpy = vi.spyOn(IDBDatabase.prototype, "transaction").mockImplementation(function (
      this: IDBDatabase,
      ...args: Parameters<IDBDatabase["transaction"]>
    ) {
      const transaction = transact.apply(this, args);
      if (transaction.mode === "readwrite" && transaction.objectStoreNames.contains("cacheState"))
        transaction.addEventListener("abort", () => onOutlineAbort?.(), { once: true });
      if (
        transaction.mode === "readwrite" &&
        transaction.objectStoreNames.contains("itemBodies") &&
        !transaction.objectStoreNames.contains("cacheState")
      ) {
        cleanupPasses += 1;
        if (armHold !== undefined) {
          const notify = armHold;
          armHold = undefined;
          activeHold = holdIndexedDBEvent(transaction, "complete");
          notify(activeHold);
        }
      }
      return transaction;
    });
    const del = IDBObjectStore.prototype.delete;
    const deleteSpy = vi.spyOn(IDBObjectStore.prototype, "delete").mockImplementation(function (
      this: IDBObjectStore,
      ...args: Parameters<IDBObjectStore["delete"]>
    ) {
      if (this.name === "sessionMeta" && args[0] === coldKey) {
        this.transaction.addEventListener(
          "complete",
          () => {
            quotaFull = false;
          },
          { once: true },
        );
      }
      return del.apply(this, args);
    });
    const putSpy = abortBodyWritesWithQuota(
      (store) =>
        (abortBodies && store.name === "itemBodies") ||
        (quotaFull &&
          store.transaction.objectStoreNames.contains("cacheState") &&
          (store.name === "outlineItems" || store.name === "sessionMeta")),
    );
    try {
      // putBodies starts shared pressure cleanup immediately without waiting;
      // putOutline awaits that same cleanup before returning "skipped".
      const cleanupHoldReady = new Promise<ReturnType<typeof holdIndexedDBEvent>>((resolve) => {
        armHold = resolve;
      });
      expect(await putBodyWith(cache, activeKey, body("tool-q", 1, 100), fence, REF)).toBe("skipped");
      abortBodies = false;
      const cleanupHold = await cleanupHoldReady;
      await cleanupHold.reached;
      const delta11 = outlineWrite({
        mode: "delta",
        fence,
        sourceAuthority: authority({ snapshotLength: 11 }),
        baseSnapshotLength: 10,
        items: [outlineItem(2)],
      });
      const aborted = new Promise<void>((resolve) => {
        onOutlineAbort = resolve;
      });
      let outlineSettled = false;
      const firstOutline = cache.putOutline(delta11).then((outcome) => {
        outlineSettled = true;
        return outcome;
      });
      await aborted;
      await nextRealTask();
      onOutlineAbort = undefined;
      expect(outlineSettled).toBe(false);
      cleanupHold.release();
      expect(await firstOutline).toBe("skipped");
      expect(quotaFull).toBe(false);
      expect(await cache.putOutline(delta11)).toBe("applied");
      expect((await cache.getSession(HUB, coldKey)).session).toBeUndefined();
      const active = (await cache.getSession(HUB, activeKey)).session;
      expect(active?.meta.snapshotLength).toBe(11);
      expect(active === undefined ? [] : entries(active.items)).toEqual([1, 2]);

      // Persistent quota denial stays bounded to one cleanup pass and Clear still fences.
      quotaFull = true;
      now += 1_000;
      const delta12 = outlineWrite({
        mode: "delta",
        fence,
        sourceAuthority: authority({ snapshotLength: 12 }),
        baseSnapshotLength: 11,
        items: [outlineItem(3)],
      });
      expect(await cache.putOutline(delta12)).toBe("skipped");
      expect(await cache.putOutline(delta12)).toBe("skipped");
      expect(cleanupPasses).toBe(1);
      expect(await cache.clear(HUB)).toEqual({ committed: true, epoch: 1 });
      expect(await cache.putOutline(delta12)).toBe("stale-fence");
    } finally {
      activeHold?.release();
      putSpy.mockRestore();
      deleteSpy.mockRestore();
      txSpy.mockRestore();
    }
  });

  it("does not strand putOutline when closed during in-flight quota cleanup", async () => {
    const cache = port({ maxBytes: 1_000 });
    const fence = await cache.readFence(HUB, [REF]);
    expect(await cache.putOutline(outlineWrite({ fence, items: [outlineItem(1)] }))).toBe("applied");
    const putSpy = abortBodyWritesWithQuota(
      (store) =>
        store.transaction.objectStoreNames.contains("cacheState") &&
        (store.name === "outlineItems" || store.name === "sessionMeta"),
    );
    const holdCleanup = holdNextWriteTransaction([
      "sessionMeta",
      "itemBodies",
      "messageText",
      "sessionRefs",
      "outlineItems",
      "turns",
    ]);
    try {
      const pending = cache.putOutline(
        outlineWrite({
          mode: "delta",
          fence,
          sourceAuthority: authority({ snapshotLength: 11 }),
          baseSnapshotLength: 10,
          items: [outlineItem(2)],
        }),
      );
      await holdCleanup.reached;
      cache.close();
      holdCleanup.release();
      expect(await pending).toBe("skipped");
    } finally {
      holdCleanup.release();
      putSpy.mockRestore();
    }
  });

  it("recognizes only a quota rejection as storage pressure", () => {
    expect(isQuotaExceededError(new DOMException("full", "QuotaExceededError"))).toBe(true);
    expect(isQuotaExceededError(new Error("full"))).toBe(false);
    expect(isQuotaExceededError({ name: "QuotaExceededError" })).toBe(false);
  });
});

describe("incremental browser transcript storage", () => {
  const stores = (contexts: readonly unknown[]): string[] => contexts.map((store) => (store as IDBObjectStore).name);

  it.each([10, 100])("touches only incoming records in a session with %i items and turns", async (size) => {
    const { port, dispose } = indexedDBHarness();
    const items = Array.from({ length: size }, (_, i) => outlineItem(i + 1));
    const turns = items.map((row) => turn(row.item.turnId));
    try {
      await port.putOutline(outlineWrite({ items, turns }));
      const puts = vi.spyOn(IDBObjectStore.prototype, "put");
      const deletes = vi.spyOn(IDBObjectStore.prototype, "delete");
      const reads = vi.spyOn(IDBObjectStore.prototype, "get");
      const scans = vi.spyOn(IDBObjectStore.prototype, "getAll");
      const indexed = vi.spyOn(IDBIndex.prototype, "getAll");
      const keys = vi.spyOn(IDBIndex.prototype, "getAllKeys");
      const delta = outlineWrite({ mode: "delta", baseSnapshotLength: 10 });
      expect(await port.putOutline(delta)).toBe("applied");
      expect(stores(puts.mock.contexts)).toEqual(["sessionMeta"]);
      expect(deletes).not.toHaveBeenCalled();
      expect(scans).not.toHaveBeenCalled();
      expect(indexed).not.toHaveBeenCalled();
      expect(keys).not.toHaveBeenCalled();
      expect(stores(reads.mock.contexts)).toEqual(expect.not.arrayContaining(["itemBodies"]));
      expect(stores(reads.mock.contexts).filter((s) => s === "outlineItems" || s === "turns")).toEqual([]);

      puts.mockClear();
      reads.mockClear();
      const changed = outlineItem(1, { version: 2 });
      expect(await port.putOutline({ ...delta, items: [changed], turns: [turn("turn-1", 2)] })).toBe("applied");
      expect(stores(puts.mock.contexts).sort()).toEqual(["outlineItems", "sessionMeta", "turns"]);
      expect(stores(reads.mock.contexts).filter((s) => s === "outlineItems" || s === "turns")).toHaveLength(2);
      expect(deletes).not.toHaveBeenCalled();
      expect(scans).not.toHaveBeenCalled();
      expect(indexed).not.toHaveBeenCalled();
      expect(keys).not.toHaveBeenCalled();
      puts.mockClear();
      await port.putOutline({ ...delta, items: [changed], turns: [turn("turn-1", 2)] });
      expect(stores(puts.mock.contexts)).toEqual(["sessionMeta"]);
      const restored = (await port.getSessionByRef(HUB, REF)).session;
      expect(restored?.items).toHaveLength(size);
      expect(restored?.turns).toHaveLength(size);
      expect(restored?.items[0]?.version).toBe(2);

      reads.mockClear();
      expect(await port.putOutline(outlineWrite({ items, turns }))).toBe("applied");
      expect(stores(reads.mock.contexts).filter((s) => s === "turns")).toHaveLength(0);
      const replaced = (await port.getSessionByRef(HUB, REF)).session;
      expect(replaced?.turns).toHaveLength(size);
      expect(replaced?.turns.find((row) => row.turnId === "turn-1")?.version).toBe(1);
    } finally {
      vi.restoreAllMocks();
      await dispose();
    }
  });

  it("compares duplicate touches against the stored session key once", async () => {
    const { port, dispose } = indexedDBHarness();
    const held = outlineItem(1, { version: 3 });
    const write = outlineWrite({ items: [held], turns: [turn("turn-1", 3)] });
    try {
      await port.putOutline(write);
      const before = (await port.getSessionByRef(HUB, REF)).session;
      for (const cacheKey of [write.cacheKey, "other-requested-key"]) {
        const older = outlineItem(1, { version: 2 });
        expect(
          await port.putOutline({
            ...write,
            cacheKey,
            mode: "delta",
            baseSnapshotLength: 10,
            items: [older, older],
            turns: [turn("turn-1", 2), turn("turn-1", 2)],
          }),
        ).toBe("applied");
        const after = (await port.getSessionByRef(HUB, REF)).session;
        expect(after?.items).toEqual(before?.items);
        expect(after?.turns).toEqual(before?.turns);
        expect(after?.meta.outlineBytes).toBe(before?.meta.outlineBytes);
      }
    } finally {
      await dispose();
    }
  });

  it("enriches a short chat in its one row and keeps it across matching preview replays", async () => {
    const { port, dispose } = indexedDBHarness();
    const fullText = "界".repeat(400);
    const row = outlineItem(1);
    const preview = { ...row, item: { ...row.item, text: fullText.slice(0, 120), bodyOmitted: true } };
    const write = outlineWrite({ items: [preview] });
    const full = { ...body(row.transcriptKey, 1, fullText.length * 3), item: { ...row.item, text: fullText } };
    try {
      await port.putOutline(write);
      const puts = vi.spyOn(IDBObjectStore.prototype, "put");
      expect(await port.putBodies(HUB, write.cacheKey, [full], write.fence, [REF])).toBe("applied");
      expect(stores(puts.mock.contexts)).toContain("outlineItems");
      expect(stores(puts.mock.contexts)).not.toContain("itemBodies");
      expect((await port.getBodies(HUB, write.cacheKey, [row.transcriptKey])).get(row.transcriptKey)?.item.text).toBe(
        fullText,
      );
      expect(await port.putBodies(OTHER_HUB, write.cacheKey, [full], write.fence, [REF])).toBe("session-missing");
      for (const replay of [{ ...write, mode: "delta" as const, baseSnapshotLength: 10 }, write]) {
        expect(await port.putOutline(replay)).toBe("applied");
        const held = (await port.getSessionByRef(HUB, REF)).session?.items;
        expect(held).toHaveLength(1);
        expect(held?.[0]?.item.text).toBe(fullText);
        expect(held?.[0]?.item.bodyOmitted).not.toBe(true);
      }
      await port.putOutline({ ...write, items: [{ ...preview, version: 2 }] });
      await port.putBodies(HUB, write.cacheKey, [full], write.fence, [REF]);
      const newer = (await port.getSessionByRef(HUB, REF)).session?.items[0];
      expect(newer?.version).toBe(2);
      expect(newer?.item.bodyOmitted).toBe(true);
    } finally {
      vi.restoreAllMocks();
      await dispose();
    }
  });

  it.each(["recorded", "hydrated"])(
    "restores %s oversized chat on demand without loading full text on open",
    async (arrival) => {
      const { port, dispose } = indexedDBHarness();
      const row = outlineItem(1);
      const text = "界".repeat(20_000);
      const item = { ...row.item, position: row.position, transcriptKey: row.transcriptKey, text };
      const full = {
        ...body(row.transcriptKey, row.version, new TextEncoder().encode(JSON.stringify(item)).length),
        item,
      };
      const preview = { ...row, item: { ...item, text: text.slice(0, 100), bodyOmitted: true, bodyBytes: 60_000 } };
      const write = outlineWrite({ items: [arrival === "recorded" ? { ...row, item } : preview] });
      const hydrate = () => port.getBodies(HUB, write.cacheKey, [row.transcriptKey]);
      try {
        const puts = vi.spyOn(IDBObjectStore.prototype, "put");
        await port.putOutline(write);
        if (arrival === "hydrated") {
          expect((await hydrate()).size).toBe(0);
          await port.putBodies(HUB, write.cacheKey, [full], write.fence, [REF]);
        }
        const fullPuts = () => puts.mock.calls.filter(([value]) => JSON.stringify(value).includes(text));
        expect(fullPuts()).toHaveLength(1);
        const reads = vi.spyOn(IDBObjectStore.prototype, "get");
        const scans = vi.spyOn(IDBIndex.prototype, "getAll");
        const held = (await port.getSessionByRef(HUB, REF)).session?.items[0];
        expect(held?.item.bodyOmitted).toBe(true);
        expect(held?.item.text.length).toBeGreaterThan(0);
        expect(new TextEncoder().encode(held?.item.text).length).toBeLessThanOrEqual(512);
        expect(stores(reads.mock.contexts)).not.toContain("messageText");
        expect(scans.mock.contexts.map((index) => (index as IDBIndex).objectStore.name)).not.toContain("messageText");
        expect((await hydrate()).get(row.transcriptKey)?.item.text).toBe(text);
        for (const replay of [{ ...write, mode: "delta" as const, baseSnapshotLength: 10 }, write]) {
          await port.putOutline({ ...replay, items: [preview] });
          const before = (await port.getSessionByRef(HUB, REF)).session?.meta.outlineBytes;
          await port.putBodies(HUB, write.cacheKey, [full], write.fence, [REF]);
          expect((await hydrate()).get(row.transcriptKey)?.item.text).toBe(text);
          expect((await port.getSessionByRef(HUB, REF)).session?.meta.outlineBytes).toBe(before);
        }
        expect(fullPuts()).toHaveLength(1);
        await port.putOutline({ ...write, items: [{ ...preview, version: 2 }] });
        await port.putBodies(HUB, write.cacheKey, [full], write.fence, [REF]);
        expect((await hydrate()).size).toBe(0);
        const wrongPosition = { ...full, version: 2, item: { ...item, position: position(2) } };
        await port.putBodies(HUB, write.cacheKey, [wrongPosition], write.fence, [REF]);
        expect((await hydrate()).size).toBe(0);
        await port.deleteSessionsByRefs(HUB, [REF]);
        expect((await hydrate()).size).toBe(0);
        const fence = await port.readFence(HUB, [REF]);
        await port.putOutline({ ...write, fence, items: [preview] });
        expect((await hydrate()).size).toBe(0);
      } finally {
        vi.restoreAllMocks();
        await dispose();
      }
    },
  );

  it("prunes orphaned oversized chat text on same-key replace without scanning payloads", async () => {
    const indexedDB = new IDBFactory();
    const name = `transcript-cache-replace-${crypto.randomUUID()}`;
    const port = new IndexedDBTranscriptCachePort({ indexedDB, keyRange: IDBKeyRange, databaseName: name });
    const [row1, row2, text1, text2] = [outlineItem(1), outlineItem(2), "界".repeat(20_000), "世".repeat(20_000)];
    const full = (r: CachedOutlineItem, text: string) => ({ ...r, item: { ...r.item, text } });
    const preview2 = { ...row2, item: { ...row2.item, text: text2.slice(0, 100), bodyOmitted: true } };
    const write = outlineWrite({ items: [full(row1, text1), full(row2, text2)] });
    const ops = (s: { mock: { contexts: unknown[] } }) => stores(s.mock.contexts).filter((n) => n === "messageText");
    const auth = (snapshotLength: number) => authority({ snapshotLength });
    let db: IDBDatabase | undefined;
    try {
      expect(await port.putOutline(write)).toBe("applied");
      const sp = ["get", "getAll", "getAllKeys", "delete"].map((m) => vi.spyOn(IDBObjectStore.prototype, m as "get"));
      const idxAll = vi.spyOn(IDBIndex.prototype, "getAll");
      expect(await port.putOutline({ ...write, fence: { clearEpoch: 1, refGenerations: {} } })).toBe("stale-fence");
      expect(await port.putOutline({ ...write, sourceAuthority: auth(5) })).toBe("source-authority");
      const hdr = { ref: REF, threadId: SESSION, name: "n", modelProvider: "p", model: "m", savedAt: NOW };
      const delta = outlineWrite({ mode: "delta", baseSnapshotLength: 10, sourceAuthority: auth(11) });
      expect(await port.putOutline({ ...delta, meta: { ...delta.meta, cachedHeader: hdr } })).toBe("applied");
      expect((await port.getSessionByRef(HUB, REF)).session?.items).toHaveLength(2);
      for (const spy of sp) expect(ops(spy)).toEqual([]);
      expect(idxAll.mock.contexts.filter((i) => (i as IDBIndex).objectStore.name === "messageText")).toEqual([]);
      expect(await port.putOutline(outlineWrite({ sourceAuthority: auth(12), items: [preview2] }))).toBe("applied");
      const counts = sp.map((spy) => ops(spy).length);
      vi.restoreAllMocks();
      db = await openDatabase(indexedDB, name);
      const actualKeys = await requestResult(db.transaction("messageText").objectStore("messageText").getAllKeys());
      expect(actualKeys).toEqual([[write.cacheKey, row2.transcriptKey, "2:0:0", 1]]);
      expect(counts).toEqual([0, 0, 1, 1]);
      const got = await port.getBodies(HUB, write.cacheKey, [row1.transcriptKey, row2.transcriptKey]);
      expect([got.has(row1.transcriptKey), got.get(row2.transcriptKey)?.item.text]).toEqual([false, text2]);
    } finally {
      vi.restoreAllMocks();
      db?.close();
      port.close();
      await deleteDatabase(indexedDB, name);
    }
  });

  it("reads tool detail without writing or crossing hub scopes", async () => {
    const { port, dispose } = indexedDBHarness();
    const write = outlineWrite({ items: [outlineItem(1)] });
    const detail = { ...body("tool-key", 1, 256), item: { ...outlineItem(1).item, type: "commandExecution" } };
    try {
      await port.putOutline(write);
      await port.putBodies(HUB, write.cacheKey, [detail], write.fence, [REF]);
      const puts = vi.spyOn(IDBObjectStore.prototype, "put");
      expect(
        (await port.getBodies(HUB, write.cacheKey, [detail.transcriptKey])).get(detail.transcriptKey)?.version,
      ).toBe(1);
      expect((await port.getBodies(OTHER_HUB, write.cacheKey, [detail.transcriptKey])).size).toBe(0);
      expect(puts).not.toHaveBeenCalled();
    } finally {
      vi.restoreAllMocks();
      await dispose();
    }
  });
});

describe("windowed IndexedDB outline reads", () => {
  const LIMIT = 3;
  const header = { ref: REF, threadId: SESSION, name: "n", modelProvider: "p", model: "m", savedAt: NOW };
  const longText = "界".repeat(9_000);
  type Edge = { before: ThreadItemPosition } | { after: ThreadItemPosition };
  const metaAt = (oldest: ThreadItemPosition) =>
    sessionMeta(INCARNATION, {
      outlineComplete: false,
      oldestOutlinePosition: oldest,
      cachedHeader: header,
    });

  it("reads bounded ordered windows both ways and keeps scalar-only turns until their first item", async () => {
    const { port, dispose } = indexedDBHarness();
    const rows = [
      rowAt(position(1, 0, 0), "split-0", "turn-split", 1, "first part"),
      rowAt(position(1, 0, 1), "split-1", "turn-split", 2, "second part"),
      outlineItem(2),
      rowAt(position(3), "transcript-3", "turn-late", 3),
      outlineItem(4),
      outlineItem(5),
      rowAt(position(6), "transcript-6", "turn-long", 1, longText),
      outlineItem(7, { version: 2 }),
      outlineItem(8),
      outlineItem(9, { version: 4 }),
      outlineItem(10),
      outlineItem(11, { version: 3 }),
    ];
    const scalarTurns = [
      ...new Map(
        rows
          .filter((row) => row.item.turnId !== "turn-late")
          .map((row) => [row.item.turnId, turn(row.item.turnId, row.version)]),
      ).values(),
    ];
    const emptyTurn: CachedTurnScalars = {
      turnId: "turn-empty",
      version: 1,
      metadata: { status: "inProgress", startedAt: undefined },
    };
    try {
      expect(
        await port.putOutline(
          outlineWrite({
            sourceAuthority: authority({ snapshotLength: 20 }),
            meta: metaAt(position(1, 0, 0)),
            items: rows,
            turns: [...scalarTurns, emptyTurn],
          }),
        ),
      ).toBe("applied");
      const readWindow = windowReader(port);
      const reads = countIndexedDBReads();
      try {
        const read = async (edge?: Edge) => {
          reads.reset();
          const result = await readWindow(HUB, REF, LIMIT, edge);
          expect(reads.outlineRows()).toBeLessThanOrEqual(LIMIT + 1);
          expect(reads.bodyReads()).toBe(0);
          return result;
        };

        const tail = await read();
        expect(tail.more).toBe(true);
        expect(tail.window?.meta.outlineValidated).toBe(true);
        expect(outlineOrder(tail.window?.items)).toEqual(outlineOrder(rows.slice(-3)));
        expect(tail.window?.turns.map((row) => row.turnId).sort()).toEqual(
          [...rows.slice(-3).map((row) => row.item.turnId), emptyTurn.turnId].sort(),
        );
        if (tail.window === undefined) throw new Error("expected a tail window");
        const tailModel = cachedModel(tail.window, NOW);
        const empty = tailModel.history?.turns.find((candidate) => candidate.id === emptyTurn.turnId);
        expect(empty?.status).toBe("inProgress");
        expect(empty?.items).toEqual([]);

        const pages = [];
        for (const [edge, order, more] of [
          [{ before: position(9) }, rows.slice(6, 9), true],
          [{ before: position(6) }, rows.slice(3, 6), true],
          [{ before: position(3) }, rows.slice(0, 3), false],
        ] as [Edge, CachedOutlineItem[], boolean][]) {
          const page = await read(edge);
          expect(outlineOrder(page.window?.items)).toEqual(outlineOrder(order));
          expect(page.more).toBe(more);
          pages.push(page);
        }
        const [page2, page3, page4] = pages;
        expect(page2?.window?.items[0]?.item.bodyOmitted).toBe(true);
        expect(page2?.window?.items[0]?.item.text.length).toBeLessThan(longText.length);
        if (page3?.window === undefined) throw new Error("expected a middle window");
        const page3Model = cachedModel(page3.window, NOW);
        const late = page3Model.history?.turns.find((candidate) => candidate.id === "turn-late");
        expect(late?.status).toBe("inProgress");
        expect(late?.items.map((item) => item.id)).toEqual(["transcript-3"]);
        if (page4?.window === undefined) throw new Error("expected an oldest window");
        const page4Model = cachedModel(page4.window, NOW);
        const split = page4Model.history?.turns.find((candidate) => candidate.id === "turn-split");
        expect(split?.version).toBe(2);
        expect(split?.items.map((item) => item.id)).toEqual(["split-0", "split-1"]);

        for (const [edge, order, more] of [
          [{ after: position(2) }, rows.slice(3, 6), true],
          [{ after: position(5) }, rows.slice(6, 9), true],
          [{ after: position(8) }, rows.slice(9, 12), false],
          [{ after: position(1, 0, 0) }, rows.slice(1, 4), true],
        ] as [Edge, CachedOutlineItem[], boolean][]) {
          const page = await read(edge);
          expect(outlineOrder(page.window?.items)).toEqual(outlineOrder(order));
          expect(page.more).toBe(more);
        }
        const beforeSplit = await read({ before: position(1, 0, 1) });
        expect(outlineOrder(beforeSplit.window?.items)).toEqual(outlineOrder(rows.slice(0, 1)));
        expect(beforeSplit.more).toBe(false);

        const arrivedRow = rowAt(position(12), "transcript-12", "turn-empty", 2, "arrived");
        expect(
          await port.putOutline(
            outlineWrite({
              mode: "delta",
              fence: await port.readFence(HUB, [REF]),
              sourceAuthority: authority({ snapshotLength: 21 }),
              baseSnapshotLength: 20,
              meta: metaAt(position(1, 0, 0)),
              items: [arrivedRow],
              turns: [{ turnId: "turn-empty", version: 2, metadata: { status: "completed", startedAt: undefined } }],
            }),
          ),
        ).toBe("applied");
        const arrived = await read();
        expect(outlineOrder(arrived.window?.items)).toEqual(outlineOrder([...rows.slice(-2), arrivedRow]));
        expect(arrived.window?.turns.find((row) => row.turnId === "turn-empty")?.version).toBe(2);

        reads.reset();
        const full = await port.getSessionByRef(HUB, REF);
        expect(full.session?.items).toHaveLength(rows.length + 1);
        expect(reads.outlineRows()).toBe(rows.length + 1);
        expect(full.session?.meta.outlineValidated).toBe(true);
      } finally {
        reads.restore();
      }
    } finally {
      await dispose();
    }
  });

  it("does not certify a tail window from an identity-only row outside it", async () => {
    const { port, dispose } = indexedDBHarness();
    const realRows = [6, 7, 8].map((entry) => outlineItem(entry));
    const realTurns = realRows.map((row) => turn(row.item.turnId));
    const identityOnly = outlineItem(1, {
      textOmitted: true,
      identityOnly: true,
      item: { ...outlineItem(1).item, text: "" },
    });
    try {
      expect(
        await port.putOutline(
          outlineWrite({
            sourceAuthority: authority({ snapshotLength: 10 }),
            meta: metaAt(position(1)),
            items: [identityOnly, ...realRows],
            turns: [turn(identityOnly.item.turnId), ...realTurns],
          }),
        ),
      ).toBe("applied");
      const replaced = await windowReader(port)(HUB, REF, 3);
      expect(outlineOrder(replaced.window?.items)).toEqual(outlineOrder(realRows));
      expect(replaced.window?.meta.outlineValidated).not.toBe(true);
    } finally {
      await dispose();
    }
  });

  it("remembers a provisional scalar for an item before its turn metadata", async () => {
    const { port, dispose } = indexedDBHarness();
    const stores = (spy: { mock: { contexts: unknown[] } }) =>
      spy.mock.contexts.map((context) => (context as IDBObjectStore).name).sort();
    try {
      expect(
        await port.putOutline(
          outlineWrite({
            sourceAuthority: authority({ snapshotLength: 10 }),
            meta: metaAt(position(1)),
            items: [outlineItem(1), outlineItem(3)],
            turns: [turn("turn-1"), turn("turn-3")],
          }),
        ),
      ).toBe("applied");
      const fence = await port.readFence(HUB, [REF]);
      const itemFirst = outlineWrite({
        mode: "delta",
        fence,
        sourceAuthority: authority({ snapshotLength: 11 }),
        baseSnapshotLength: 10,
        meta: metaAt(position(1)),
        items: [outlineItem(2)],
        turns: [],
      });
      const puts = vi.spyOn(IDBObjectStore.prototype, "put");
      expect(await port.putOutline(itemFirst)).toBe("applied");
      expect(stores(puts)).toEqual(["outlineItems", "sessionMeta"]);
      const readWindow = windowReader(port);
      const provisional = await readWindow(HUB, REF, 1, { before: position(2) });
      expect(provisional.window?.meta.provisionalTurnIds).toEqual(["turn-2"]);
      puts.mockClear();
      expect(await port.putOutline(itemFirst)).toBe("applied");
      expect(stores(puts)).toEqual(["sessionMeta"]);
      puts.mockClear();
      const reads = countIndexedDBReads();
      try {
        expect(
          await port.putOutline(
            outlineWrite({
              mode: "delta",
              fence,
              sourceAuthority: authority({ snapshotLength: 11 }),
              baseSnapshotLength: 11,
              meta: metaAt(position(1)),
              items: [],
              turns: [turn("turn-2")],
            }),
          ),
        ).toBe("applied");
        expect(stores(puts)).toEqual(["sessionMeta", "turns"]);
        expect(reads.outlineRows()).toBe(0);
        expect(reads.bodyReads()).toBe(0);
        const older = await readWindow(HUB, REF, 1, { before: position(2) });
        expect(outlineOrder(older.window?.items)).toEqual(outlineOrder([outlineItem(1)]));
        expect(older.window?.turns.map((row) => row.turnId)).toEqual(["turn-1"]);
        const late = await readWindow(HUB, REF, 1, { before: position(3) });
        expect(late.window?.turns.find((row) => row.turnId === "turn-2")).toMatchObject({
          cacheKey: itemFirst.cacheKey,
          turnId: "turn-2",
          version: 1,
          metadata: { status: "completed" },
        });
        expect(late.window?.meta.provisionalTurnIds ?? []).not.toContain("turn-2");
        expect(late.window?.meta.scalarOnlyTurnIds ?? []).not.toContain("turn-2");
      } finally {
        reads.restore();
      }
    } finally {
      await dispose();
    }
  });

  it("returns the requested refs' fence from a window lookup", async () => {
    const { port, dispose } = indexedDBHarness();
    const alias = "ref-alias";
    try {
      expect(
        await port.putOutline(
          outlineWrite({
            meta: sessionMeta(INCARNATION, { requestedRefs: [REF, alias] }),
            items: [outlineItem(1)],
          }),
        ),
      ).toBe("applied");
      const readWindow = windowReader(port);
      const opened = await readWindow(HUB, alias, 10);
      expect(opened.window?.items).toHaveLength(1);
      expect(opened.more).toBe(false);
      expect(opened.fence.refGenerations).toEqual({ [REF]: 0, [alias]: 0 });
      await port.deleteSessionsByRefs(HUB, [alias]);
      const deleted = await readWindow(HUB, alias, 10);
      expect(deleted.window).toBeUndefined();
      expect(deleted.more).toBe(false);
      expect(deleted.fence.refGenerations[alias]).toBe(1);
    } finally {
      await dispose();
    }
  });
});
