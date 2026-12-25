// @vitest-environment node
import type {
  CachedItemBody,
  CacheFence,
  CacheWriteOutcome,
  ItemModel,
  ThreadHistoryItemsFetchParams,
  ThreadHistoryItemsFetchResponse,
  ThreadItem,
  ThreadItemPosition,
} from "@evener/appwire-client";
import {
  backgroundJobIdOf,
  htmlDisplayID,
  hydrateThread,
  itemIsIdentityOnly,
  itemTextPresence,
  markItemIdentityOnly,
  markItemTextOmitted,
  parseMemoryContext,
  WireError,
  wireItemToModel,
  withDisplay,
} from "@evener/appwire-client";
import { FakeClient } from "@evener/appwire-client/testing/fakeClient";
import { wireThread } from "@evener/appwire-client/testing/notifications";
import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import { hydrateThreadModel } from "../panes/session/transcript/bodyHydration";
import {
  BODY_HYDRATOR_BATCH_MS,
  BODY_HYDRATOR_MAX_BATCH,
  BODY_HYDRATOR_MAX_CONCURRENT,
  BODY_HYDRATOR_MAX_ITEMS,
  BODY_HYDRATOR_MAX_PER_CONNECTION,
  BODY_HYDRATOR_RETRY_MAX_MS,
  BODY_HYDRATOR_RETRY_MS,
  BodyHydrator,
  layerHydratedItem,
  layerHydratedTurns,
  normalizeItemToOutline,
} from "./bodyHydrator";
import type { EntryWriteAdmission } from "./entryWriteAdmission";
import type { TranscriptCachePort } from "./transcriptCachePort";

const at = (entry: number, item = 0): ThreadItemPosition => ({ entry, item });

function wireItem(entry: number, text = `BODY_${entry}`, extra: Partial<ThreadItem> = {}): ThreadItem {
  return {
    id: `i${entry}`,
    turnId: "turn_1",
    type: "agentMessage",
    transcriptKey: `tk${entry}`,
    position: at(entry),
    version: entry + 1,
    text,
    ...extra,
  };
}

function bodyOf(item: ThreadItem): ItemModel {
  return wireItemToModel(item);
}

function cachedBody(item: ThreadItem): CachedItemBody {
  const body = bodyOf(item);
  return {
    transcriptKey: item.transcriptKey ?? item.id,
    version: body.version ?? 0,
    item: body,
    encodedBytes: JSON.stringify(body).length,
    accessedAt: 0,
  };
}

function fakePort(overrides: Partial<TranscriptCachePort> = {}): TranscriptCachePort {
  const emptyFence: CacheFence = { clearEpoch: 0, refGenerations: {} };
  return {
    kind: "memory",
    readFence: async () => emptyFence,
    getSessionByRef: async () => ({ fence: emptyFence }),
    putOutline: async () => "applied" as CacheWriteOutcome,
    getBodies: async () => new Map(),
    putBodies: async () => "applied" as CacheWriteOutcome,
    deleteSessionsByRefs: async () => {},
    clear: async () => ({ committed: true, epoch: 1 }),
    count: async () => 0,
    subscribeWrites: () => () => {},
    close: () => {},
    ...overrides,
  };
}

function fakeClient(
  handler: (
    params: ThreadHistoryItemsFetchParams,
  ) => ThreadHistoryItemsFetchResponse | Promise<ThreadHistoryItemsFetchResponse>,
) {
  const calls: ThreadHistoryItemsFetchParams[] = [];
  const client = {
    threadHistoryItemsFetch: vi.fn(async (params: ThreadHistoryItemsFetchParams) => {
      calls.push(params);
      return handler(params);
    }),
  };
  return { client, calls };
}

function makeHydrator(
  options: {
    handler?: (
      params: ThreadHistoryItemsFetchParams,
    ) => ThreadHistoryItemsFetchResponse | Promise<ThreadHistoryItemsFetchResponse>;
    port?: TranscriptCachePort;
    admission?: Pick<EntryWriteAdmission, "retain" | "release">;
    maxItems?: number;
    maxBytes?: number;
    storageStallMs?: number;
  } = {},
) {
  const { client, calls } = fakeClient(
    options.handler ?? ((params) => ({ items: params.positions.map((position) => wireItem(position.entry)) })),
  );
  const hydrator = new BodyHydrator({
    client,
    incarnation: "inc_1",
    threadId: "thread_1",
    ref: "ref_1",
    port: options.port,
    hubScope: "hub",
    cacheKey: "cache_key",
    requestedRefs: ["ref_1"],
    admission: options.admission as EntryWriteAdmission | undefined,
    admissionOwner: {},
    maxItems: options.maxItems,
    maxBytes: options.maxBytes,
    storageStallMs: options.storageStallMs,
  });
  return { hydrator, client, calls };
}

beforeEach(() => {
  vi.useFakeTimers();
});

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
});

describe("BodyHydrator", () => {
  test("coalesces requests for 16 ms into one batch of at most 64 positions, visible before overscan", async () => {
    const { hydrator, calls } = makeHydrator();
    const overscan = Array.from({ length: 3 }, (_, i) => at(100 + i));
    const visible = Array.from({ length: BODY_HYDRATOR_MAX_BATCH }, (_, i) => at(i));
    for (const position of visible) hydrator.request([{ position }], "visible");
    hydrator.request(
      overscan.map((position) => ({ position })),
      "overscan",
    );

    expect(calls).toHaveLength(0);
    await vi.advanceTimersByTimeAsync(15);
    expect(calls).toHaveLength(0);
    await vi.advanceTimersByTimeAsync(1);

    expect(calls.length).toBeGreaterThan(0);
    for (const call of calls) expect(call.positions.length).toBeLessThanOrEqual(BODY_HYDRATOR_MAX_BATCH);
    // Visible work leads; no overscan position may ride ahead of it.
    const firstOverscan = calls.findIndex((call) => call.positions.some((position) => position.entry >= 100));
    for (const call of calls.slice(0, firstOverscan === -1 ? calls.length : firstOverscan)) {
      expect(call.positions.every((position) => position.entry < 100)).toBe(true);
    }
    expect(calls.flatMap((call) => call.positions)).toEqual(
      expect.arrayContaining([...visible.slice(0, 64), ...overscan]),
    );
    expect(hydrator.remainingPositions).toEqual([]);
  });

  test("keeps at most two items/fetch RPCs in flight per session", async () => {
    const pending: Array<(response: ThreadHistoryItemsFetchResponse) => void> = [];
    const { hydrator, calls } = makeHydrator({
      handler: () =>
        new Promise<ThreadHistoryItemsFetchResponse>((resolve) => {
          pending.push(resolve);
        }),
    });
    const positions = Array.from({ length: BODY_HYDRATOR_MAX_BATCH * 3 }, (_, i) => at(i));
    hydrator.request(
      positions.map((position) => ({ position })),
      "visible",
    );
    await vi.advanceTimersByTimeAsync(16);

    expect(calls).toHaveLength(BODY_HYDRATOR_MAX_CONCURRENT);
    const first = pending[0];
    const second = pending[1];
    if (!first || !second) throw new Error("missing in-flight fetches");
    first({ items: [] });
    second({ items: [] });
    await vi.advanceTimersByTimeAsync(0);

    expect(calls).toHaveLength(3);
  });

  test("drops queued overscan when the viewport scrolls to a new window", async () => {
    const { hydrator, calls } = makeHydrator();
    hydrator.request([{ position: at(1) }, { position: at(2) }], "overscan");
    hydrator.request([{ position: at(50) }, { position: at(51) }], "overscan");
    hydrator.request([{ position: at(90) }], "visible");
    await vi.advanceTimersByTimeAsync(16);

    expect(calls).toHaveLength(1);
    expect(calls[0]?.positions.map((position) => position.entry)).toEqual([90]);
  });

  test("reads bodies from the transcript cache before the network", async () => {
    const cached = wireItem(7, "FROM_CACHE");
    const getBodies = vi.fn(async () => new Map([[cached.transcriptKey ?? "tk7", cachedBody(cached)]]));
    const putBodies = vi.fn(async (): Promise<CacheWriteOutcome> => "applied");
    const { hydrator, calls } = makeHydrator({ port: fakePort({ getBodies, putBodies }) });
    const item = bodyOf(wireItem(7, ""));

    hydrator.requestItems([item], "visible");
    await vi.advanceTimersByTimeAsync(16);

    expect(getBodies).toHaveBeenCalledWith("hub", "cache_key", ["tk7"]);
    expect(calls).toHaveLength(0);
    expect(hydrator.bodyFor(item)?.text).toBe("FROM_CACHE");

    hydrator.requestItems([item], "disclosure");
    await vi.advanceTimersByTimeAsync(0);
    await vi.advanceTimersByTimeAsync(0);

    expect(putBodies).not.toHaveBeenCalled();
    expect(hydrator.bodyFor(item)?.text).toBe("FROM_CACHE");
  });

  test("serves cached bodies from the cache port and resolves misses to undefined without a live client", async () => {
    const cached = wireItem(7, "OFFLINE_CACHED_BODY");
    const getBodies = vi.fn(async () => new Map([[cached.transcriptKey ?? "tk7", cachedBody(cached)]]));
    const hydrator = new BodyHydrator({
      incarnation: "inc_1",
      threadId: "thread_1",
      ref: "ref_1",
      port: fakePort({ getBodies }),
      hubScope: "hub",
      cacheKey: "cache_key",
      requestedRefs: ["ref_1"],
    });
    const hitItem = bodyOf(wireItem(7, ""));
    const missItem = bodyOf(wireItem(8, ""));

    const hitPromise = hydrator.ensureBody(hitItem);
    const missPromise = hydrator.ensureBody(missItem);
    await vi.advanceTimersByTimeAsync(16);

    await expect(hitPromise).resolves.toMatchObject({ text: "OFFLINE_CACHED_BODY" });
    await expect(missPromise).resolves.toBeUndefined();
    expect(getBodies).toHaveBeenCalledWith("hub", "cache_key", ["tk7", "tk8"]);
    expect(hydrator.bodyFor(hitItem)?.text).toBe("OFFLINE_CACHED_BODY");
    expect(hydrator.remainingPositions).toEqual([]);
  });

  test("treats a cached body older than the requested version as a miss and fetches", async () => {
    const stale = wireItem(7, "STALE");
    stale.version = 1;
    const getBodies = vi.fn(async () => new Map([[stale.transcriptKey ?? "tk7", cachedBody(stale)]]));
    const { hydrator, calls } = makeHydrator({ port: fakePort({ getBodies }) });
    const item = bodyOf(wireItem(7, ""));

    hydrator.requestItems([item], "visible");
    await vi.advanceTimersByTimeAsync(16);
    await vi.advanceTimersByTimeAsync(0);

    expect(calls).toHaveLength(1);
    expect(calls[0]?.positions).toEqual([at(7)]);
    expect(hydrator.bodyFor(item)?.text).toBe("BODY_7");
  });

  test("keeps incomplete skeletons out of resident bodies and refetches a cached skeleton", async () => {
    const { hydrator } = makeHydrator();
    const skeleton = markItemIdentityOnly(markItemTextOmitted(bodyOf(wireItem(1, ""))));
    hydrator.remember([skeleton]);
    expect(hydrator.bodyFor(skeleton)).toBeUndefined();
    const cached: CachedItemBody = {
      transcriptKey: "tk7",
      version: 8,
      item: { ...bodyOf(wireItem(7, "")), text: "", bodyOmitted: true },
      encodedBytes: 12,
      accessedAt: 0,
    };
    const getBodies = vi.fn(async () => new Map([[cached.transcriptKey, cached]]));
    const second = makeHydrator({ port: fakePort({ getBodies }) });
    const item = bodyOf(wireItem(7, ""));
    second.hydrator.requestItems([item], "visible");
    await vi.advanceTimersByTimeAsync(16);
    await vi.advanceTimersByTimeAsync(0);
    expect(second.calls).toHaveLength(1);
    expect(second.hydrator.bodyFor(item)?.text).toBe("BODY_7");
  });

  test("fetches on a cache miss, persists the result, and hydrates even when the write is refused", async () => {
    const putBodies = vi.fn(async (): Promise<CacheWriteOutcome> => "session-missing");
    const { hydrator } = makeHydrator({ port: fakePort({ putBodies }) });
    const item = bodyOf(wireItem(3, ""));

    hydrator.requestItems([item], "visible");
    await vi.advanceTimersByTimeAsync(16);
    await vi.advanceTimersByTimeAsync(0);

    expect(hydrator.bodyFor(item)?.text).toBe("BODY_3");
    expect(putBodies).toHaveBeenCalledTimes(1);
    const written = putBodies.mock.calls[0] as unknown as [string, string, CachedItemBody[]];
    expect(written[2][0]?.transcriptKey).toBe("tk3");

    hydrator.requestItems([item], "disclosure");
    await vi.advanceTimersByTimeAsync(0);
    await vi.advanceTimersByTimeAsync(0);

    expect(putBodies).toHaveBeenCalledTimes(1);
    expect(hydrator.bodyFor(item)?.text).toBe("BODY_3");
  });

  test("keeps remainingPositions pending for the next bounded fetch and resolves only on a body or missingPositions", async () => {
    const first = wireItem(1, "ONE");
    const second = wireItem(2, "TWO");
    const { hydrator } = makeHydrator({
      handler: (params) =>
        params.positions.length > 1
          ? { items: [first], remainingPositions: [at(2)], missingPositions: [] }
          : { items: [second] },
    });
    const itemOne = bodyOf(wireItem(1, ""));
    const itemTwo = bodyOf(wireItem(2, ""));
    const one = hydrator.ensureBody(itemOne);
    const two = hydrator.ensureBody(itemTwo);
    await vi.advanceTimersByTimeAsync(16);

    await expect(one).resolves.toMatchObject({ text: "ONE" });
    expect(hydrator.remainingPositions).toEqual([at(2)]);
    let twoSettled = false;
    void two.then(() => {
      twoSettled = true;
    });
    await vi.advanceTimersByTimeAsync(0);
    expect(twoSettled).toBe(false);

    await vi.advanceTimersByTimeAsync(16);
    await expect(two).resolves.toMatchObject({ text: "TWO" });
    expect(hydrator.remainingPositions).toEqual([]);
  });

  test("resolves a requested position missing from the server without retrying", async () => {
    const { hydrator, calls } = makeHydrator({
      handler: () => ({ items: [], missingPositions: [at(4)] }),
    });
    const item = bodyOf(wireItem(4, ""));
    const body = hydrator.ensureBody(item);
    await vi.advanceTimersByTimeAsync(16);

    await expect(body).resolves.toBeUndefined();
    await vi.advanceTimersByTimeAsync(64);
    expect(calls).toHaveLength(1);
  });

  test("evicts the least recently used unpinned body at the item cap", () => {
    const { hydrator } = makeHydrator({ maxItems: 2 });
    const bodies = [1, 2, 3].map((entry) => bodyOf(wireItem(entry)));
    const first = bodies[0];
    const second = bodies[1];
    const third = bodies[2];
    if (!first || !second || !third) throw new Error("missing bodies");
    hydrator.remember([first]);
    hydrator.pin("disclosure", "tk1");
    hydrator.remember([second]);
    const outlineSecond = bodyOf(wireItem(2, ""));
    const secondTurn = { id: "turn_1", status: "completed", items: [outlineSecond] };
    expect(layerHydratedTurns([secondTurn], hydrator)[0]?.items[0]?.text).toBe("BODY_2");
    hydrator.remember([third]);

    expect(hydrator.bodyFor(first)).toBeDefined();
    expect(hydrator.bodyFor(second)).toBeUndefined();
    expect(hydrator.bodyFor(third)?.text).toBe("BODY_3");
    expect(layerHydratedTurns([secondTurn], hydrator)[0]?.items[0]?.text).toBe("");
    hydrator.unpin("disclosure", "tk1");
    hydrator.remember([bodyOf(wireItem(4))]);
    expect(hydrator.bodyFor(first)).toBeUndefined();
  });

  test("layering history leaves the reader's most recently used body hot", () => {
    const { hydrator } = makeHydrator({ maxItems: 2 });
    const first = bodyOf(wireItem(1));
    const second = bodyOf(wireItem(2));
    hydrator.remember([first, second]);
    expect(hydrator.bodyFor(first)).toBe(first);
    const turns = [{ id: "turn_1", status: "completed", items: [bodyOf(wireItem(1, "")), bodyOf(wireItem(2, ""))] }];
    expect(layerHydratedTurns(turns, hydrator)[0]?.items[1]?.text).toBe("BODY_2");
    hydrator.remember([bodyOf(wireItem(3))]);
    expect(hydrator.bodyFor(first)).toBe(first);
    expect(layerHydratedTurns(turns, hydrator)[0]?.items[1]?.text).toBe("");
  });

  test("reclaiming unpinned bodies drops cached layers even for pinned turns", () => {
    const { hydrator } = makeHydrator();
    const pinnedOutline = bodyOf(wireItem(1, ""));
    const pinnedBody = bodyOf(wireItem(1));
    const unpinnedBody = bodyOf(wireItem(2));
    hydrator.remember([pinnedBody, unpinnedBody]);
    hydrator.pin("disclosure", "tk1");
    const turns = [{ id: "turn_1", status: "completed", items: [pinnedOutline] }];
    const previous = layerHydratedTurns(turns, hydrator);
    expect(previous[0]?.items[0]?.text).toBe("BODY_1");

    hydrator.evictUnpinned();
    expect(hydrator.bodyFor(pinnedOutline)).toBeDefined();
    const next = layerHydratedTurns(turns, hydrator);
    expect(next[0]).not.toBe(previous[0]);
    expect(next[0]?.items[0]?.text).toBe("BODY_1");
  });

  test("the display and its recorded outline do not take turns rehydrating the same message", () => {
    const { hydrator } = makeHydrator();
    const turnId = "turn_1";
    const notice = {
      key: "notice:1",
      kind: "notice",
      turnId,
      anchor: at(0),
      item: { id: "n", turnId, type: "systemMessage" },
    };
    const thread = wireThread("ref_1", {
      turns: [{ id: turnId, itemsView: "outline", items: [wireItem(1, "")], status: "inProgress" }],
    });
    const model = hydrateThread(
      { thread, overlay: [notice], snapshot: { incarnation: "inc_1", length: 2 } },
      "ref_1",
      1,
    );
    if (!model.history) throw new Error("missing history");
    hydrator.remember([bodyOf(wireItem(1))]);
    const layer = vi.spyOn(hydrator, "layerItem");
    const first = hydrateThreadModel(model, hydrator);
    expect(first.turns[0]?.items[1]?.text).toBe("BODY_1");
    expect.soft(first.history).toBe(model.history);
    const stream = {
      key: "stream:1",
      kind: "stream",
      turnId,
      item: { id: "s", turnId, type: "agentMessage", text: "a" },
    };
    const live = withDisplay(model, model.history, { notice, stream });
    const next = hydrateThreadModel(live, hydrator);
    expect(next.turns[0]?.items[1]).toBe(first.turns[0]?.items[1]);
    expect(next.turns[0]?.items[2]?.text).toBe("a");
    expect(layer.mock.calls.filter(([item]) => item.transcriptKey === "tk1")).toHaveLength(1);
    hydrator.remember([bodyOf(wireItem(1, "new"))]);
    expect(hydrateThreadModel(live, hydrator).turns[0]?.items[1]?.text).toBe("new");
  });

  test("a resident body keeps the status the display gives its row, until the body is newer", () => {
    const call = (entry: number, status: string) =>
      wireItem(entry, "", {
        type: "commandExecution",
        toolName: "shell",
        callId: `call_${entry}`,
        output: "OUT",
        status,
      });
    const thread = wireThread("ref_1", {
      status: { type: "notLoaded" },
      turns: [
        { id: "turn_1", itemsView: "full", items: [call(1, "inProgress"), call(2, "completed")], status: "inProgress" },
      ],
    });
    const model = hydrateThread({ thread, snapshot: { incarnation: "inc_1", length: 3 } }, "ref_1", 1);
    const { hydrator } = makeHydrator();
    hydrator.remember([bodyOf(call(1, "inProgress")), bodyOf(call(2, "completed"))]);
    const shown = () => hydrateThreadModel(model, hydrator).turns[0]?.items.map((item) => item.status);
    expect(model.turns[0]?.items.map((item) => item.status)).toEqual(["interrupted", "completed"]);
    expect(shown()).toEqual(["interrupted", "completed"]);

    hydrator.remember([bodyOf({ ...call(1, "completed"), version: 9 })]);
    expect(shown()).toEqual(["completed", "completed"]);
  });

  test("streaming a reply reuses hydrated history and the settled items beside it", () => {
    const { hydrator } = makeHydrator();
    const prior = bodyOf(wireItem(1, ""));
    let priorItemReads = 0;
    const countedPrior = new Proxy(prior, {
      get(target, property, receiver) {
        priorItemReads += 1;
        return Reflect.get(target, property, receiver);
      },
    });
    let siblingReads = 0;
    const sibling = new Proxy(bodyOf(wireItem(2, "", { turnId: "turn_2" })), {
      get(target, property, receiver) {
        siblingReads += 1;
        return Reflect.get(target, property, receiver);
      },
    });
    const history = { id: "turn_1", status: "completed", items: [countedPrior] };
    const reply = (text: string) => bodyOf(wireItem(3, text, { turnId: "turn_2", status: "inProgress" }));
    const tail = { id: "turn_2", status: "inProgress", items: [sibling, reply("a")] };
    hydrator.remember([bodyOf(wireItem(1)), bodyOf(wireItem(2, "BODY_2", { turnId: "turn_2" }))]);

    const turns = [history, tail];
    const previous = layerHydratedTurns(turns, hydrator);
    expect(previous[0]?.items[0]?.text).toBe("BODY_1");
    expect(previous[1]?.items[0]?.text).toBe("BODY_2");
    const update = { ...tail, items: [sibling, reply("ab")] };
    siblingReads = 0;
    const streamed = layerHydratedTurns([history, update], hydrator);
    expect(streamed[1]?.items[1]?.text).toBe("ab");
    expect(streamed[0]).toBe(previous[0]);
    expect(streamed[1]?.items[0]).toBe(previous[1]?.items[0]);
    expect.soft(siblingReads).toBe(0);
    expect(layerHydratedTurns(turns, hydrator)).toBe(previous);

    hydrator.remember([reply("abc")]);
    siblingReads = 0;
    const recorded = layerHydratedTurns([history, { ...update }], hydrator);
    expect(recorded[1]?.items[1]?.text).toBe("abc");
    expect(recorded[1]?.items[0]).toBe(previous[1]?.items[0]);
    expect.soft(siblingReads).toBe(0);

    siblingReads = 0;
    const refreshed = layerHydratedTurns([{ ...history }, { ...update }], hydrator);
    expect(refreshed[0]?.items[0]?.text).toBe("BODY_1");
    expect(refreshed[1]?.items[0]).toBe(previous[1]?.items[0]);
    expect(siblingReads).toBe(0);

    priorItemReads = 0;
    hydrator.remember([bodyOf(wireItem(2, "BODY_2_LATEST", { turnId: "turn_2", version: 9 }))]);
    const next = layerHydratedTurns(turns, hydrator);
    expect(next[0]).toBe(previous[0]);
    expect(priorItemReads).toBe(0);
    expect(next[1]?.items[0]?.text).toBe("BODY_2_LATEST");

    hydrator.remember([bodyOf(wireItem(1, "REPLACEMENT"))]);
    expect(layerHydratedTurns(turns, hydrator)[0]?.items[0]?.text).toBe("REPLACEMENT");
    hydrator.evictUnpinned();
    expect(layerHydratedTurns(turns, hydrator)).toBe(turns);
    hydrator.remember([bodyOf(wireItem(1))]);
    expect(layerHydratedTurns(turns, hydrator)[0]?.items[0]?.text).toBe("BODY_1");
    hydrator.close();
    expect(layerHydratedTurns(turns, hydrator)).toBe(turns);
  });

  test("honors the byte cap and never mutates layer inputs", () => {
    const { hydrator } = makeHydrator({ maxBytes: 600 });
    const big = (entry: number) => bodyOf(wireItem(entry, "x".repeat(300)));
    const first = big(1);
    const second = big(2);
    hydrator.remember([first]);
    hydrator.pin("find", "tk1");
    hydrator.remember([second]);

    expect(hydrator.bodyFor(first)).toBeDefined();
    expect(hydrator.bodyFor(second)).toBeUndefined();
    expect(BODY_HYDRATOR_MAX_ITEMS).toBe(200);

    const hydrator2 = makeHydrator();
    const outline = bodyOf(wireItem(9, ""));
    hydrator2.hydrator.remember([bodyOf(wireItem(9, "FULL"))]);
    const layered = layerHydratedItem(outline, hydrator2.hydrator);
    expect(layered.text).toBe("FULL");
    expect(outline.text).toBe("");
    const turns = [{ id: "turn_1", status: "completed", items: [outline] }];
    const plainTurns = [{ id: "turn_2", status: "completed", items: [] }];
    expect(layerHydratedTurns(plainTurns, undefined)).toBe(plainTurns);
    const layeredTurns = layerHydratedTurns(turns, hydrator2.hydrator);
    expect(layeredTurns[0]?.items[0]).not.toBe(outline);
  });

  test("releases a liveWrite pin when admission refuses the body write", async () => {
    const retain = vi.fn(() => false);
    const release = vi.fn();
    const putBodies = vi.fn(async (): Promise<CacheWriteOutcome> => "applied");
    const { hydrator } = makeHydrator({
      port: fakePort({ putBodies }),
      admission: { retain, release },
    });
    const pinSpy = vi.spyOn(hydrator, "pin");
    hydrator.requestItems([bodyOf(wireItem(5, ""))], "visible");
    await vi.advanceTimersByTimeAsync(16);
    await vi.advanceTimersByTimeAsync(0);

    expect(pinSpy).toHaveBeenCalledWith("liveWrite", "tk5");
    expect(retain).toHaveBeenCalledTimes(1);
    expect(putBodies).not.toHaveBeenCalled();
    expect(hydrator.isPinned("liveWrite", "tk5")).toBe(false);
  });

  test("releases a liveWrite pin when the storage write stalls", async () => {
    const putBodies = vi.fn(() => new Promise<CacheWriteOutcome>(() => {}));
    const { hydrator } = makeHydrator({ port: fakePort({ putBodies }), storageStallMs: 25 });
    hydrator.requestItems([bodyOf(wireItem(6, ""))], "visible");
    await vi.advanceTimersByTimeAsync(16);
    await vi.advanceTimersByTimeAsync(0);
    expect(hydrator.isPinned("liveWrite", "tk6")).toBe(true);

    await vi.advanceTimersByTimeAsync(25);
    expect(hydrator.isPinned("liveWrite", "tk6")).toBe(false);
  });

  test("offers a scanned body to the cache without making it resident", async () => {
    const putBodies = vi.fn(async (): Promise<CacheWriteOutcome> => "applied");
    const { hydrator } = makeHydrator({ port: fakePort({ putBodies }) });
    const scanned = bodyOf(wireItem(7, "SCANNED BODY"));

    hydrator.offerToCache([scanned]);
    await vi.advanceTimersByTimeAsync(0);
    await vi.advanceTimersByTimeAsync(0);

    expect(putBodies).toHaveBeenCalledTimes(1);
    expect(hydrator.bodyFor(scanned)).toBeUndefined();
    expect(hydrator.isPinned("liveWrite", "tk7")).toBe(false);
  });

  test("persists a resident body once for each resident item lifetime", async () => {
    const putBodies = vi.fn(async (): Promise<CacheWriteOutcome> => "applied");
    const { hydrator } = makeHydrator({ port: fakePort({ putBodies }) });
    const resident = bodyOf(wireItem(9, "FULL BODY"));
    hydrator.remember([resident]);
    const request = bodyOf(wireItem(9, ""));

    hydrator.requestItems([request], "disclosure");
    hydrator.requestItems([request], "disclosure");
    await vi.advanceTimersByTimeAsync(0);
    await vi.advanceTimersByTimeAsync(0);

    expect(putBodies).toHaveBeenCalledTimes(1);

    const replacement = bodyOf(wireItem(9, "REPLACED BODY"));
    hydrator.remember([replacement]);
    hydrator.requestItems([request], "disclosure");
    await vi.advanceTimersByTimeAsync(0);
    await vi.advanceTimersByTimeAsync(0);

    expect(putBodies).toHaveBeenCalledTimes(2);
    expect(hydrator.bodyFor(request)?.text).toBe("REPLACED BODY");
  });
});

describe("a body an open row wants", () => {
  const FETCH = "evener/thread/history/items/fetch";
  const LONG = 10 * BODY_HYDRATOR_RETRY_MAX_MS;
  const open: BodyHydrator[] = [];

  afterEach(() => {
    for (const hydrator of open.splice(0)) hydrator.close();
    expect(vi.getTimerCount()).toBe(0);
  });

  const row = (entry: number, version = entry + 1): ItemModel => ({
    ...bodyOf(wireItem(entry, "", { version })),
    bodyOmitted: true,
  });
  const served = (params: ThreadHistoryItemsFetchParams): ThreadHistoryItemsFetchResponse => ({
    items: params.positions.map((position) => wireItem(position.entry)),
  });
  const refusal = () =>
    new WireError("full", -32014, { evenerErrorInfo: "connectionBackpressure", retryDisposition: "none" });

  /** A hub whose answers the test scripts, recording when each read arrives. */
  function hub(answer: (params: ThreadHistoryItemsFetchParams) => unknown) {
    const client = new FakeClient("ready");
    const reads: { at: number; entries: number[] }[] = [];
    client.on(FETCH, (params) => {
      reads.push({ at: performance.now(), entries: params.positions.map((position) => position.entry) });
      return answer(params) as ThreadHistoryItemsFetchResponse;
    });
    return { client, reads };
  }

  function session(client: FakeClient, ref = "ref_1"): BodyHydrator {
    const hydrator = new BodyHydrator({ client, incarnation: "inc_1", ref });
    open.push(hydrator);
    return hydrator;
  }

  /** What a disclosure's effect does on open; the result closes it. */
  function openRow(hydrator: BodyHydrator, item: ItemModel): () => void {
    const key = item.transcriptKey ?? "";
    hydrator.pin("disclosure", key);
    hydrator.requestItems([item], "disclosure", true);
    return () => hydrator.unpin("disclosure", key);
  }

  test("is asked for again with growing pauses until it arrives, then never again", async () => {
    let failing = 8;
    const { client, reads } = hub((params) => {
      if (failing-- > 0) throw new Error("hub away");
      return served(params);
    });
    const hydrator = session(client);
    const arrived = vi.fn();
    hydrator.subscribe(arrived);
    openRow(hydrator, row(1));
    await vi.advanceTimersByTimeAsync(LONG);

    expect(hydrator.bodyFor(row(1))?.text).toBe("BODY_1");
    expect(arrived).toHaveBeenCalledTimes(1);
    expect(reads).toHaveLength(9);
    const pauses = reads.slice(1).map((read, index) => read.at - (reads[index]?.at ?? 0));
    expect(pauses[0]).toBe(BODY_HYDRATOR_RETRY_MS);
    expect(pauses[1]).toBeGreaterThan(pauses[0] ?? 0);
    expect(pauses).toEqual([...pauses].sort((a, b) => a - b));
    expect(pauses.at(-1)).toBe(BODY_HYDRATOR_RETRY_MAX_MS);
    expect(vi.getTimerCount()).toBe(0);
    await vi.advanceTimersByTimeAsync(LONG);
    expect(reads).toHaveLength(9);
  });

  test("a redraw neither shortens the pause nor asks twice", async () => {
    const { client, reads } = hub(() => {
      throw new Error("hub away");
    });
    const hydrator = session(client);
    let close = openRow(hydrator, row(1));
    await vi.advanceTimersByTimeAsync(BODY_HYDRATOR_RETRY_MS / 2);
    for (let redraw = 0; redraw < 5; redraw += 1) {
      close();
      close = openRow(hydrator, row(1));
      hydrator.requestItems([row(1)], "overscan");
      await vi.advanceTimersByTimeAsync(BODY_HYDRATOR_BATCH_MS);
    }
    expect(reads).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(BODY_HYDRATOR_RETRY_MS / 2);
    expect(reads).toHaveLength(2);
  });

  test("a redraw during a read that fails waits out the pause with it", async () => {
    let fail: (reason: Error) => void = () => {};
    const { client, reads } = hub(
      () =>
        new Promise((_resolve, reject) => {
          fail = reject;
        }),
    );
    const hydrator = session(client);
    const close = openRow(hydrator, row(1));
    await vi.advanceTimersByTimeAsync(0);
    hydrator.requestItems([row(1)], "overscan");
    fail(new Error("hub away"));
    await vi.advanceTimersByTimeAsync(BODY_HYDRATOR_RETRY_MS - 1);
    expect(reads).toHaveLength(1);
    await vi.advanceTimersByTimeAsync(1);
    expect(reads).toHaveLength(2);
    close();
  });

  test("many open rows arrive in portions when the hub refuses reads beyond its limit", async () => {
    let running = 0;
    let peak = 0;
    const { client, reads } = hub(async (params) => {
      expect(params.positions.length).toBeLessThanOrEqual(BODY_HYDRATOR_MAX_BATCH);
      if (running >= 1) throw refusal();
      running += 1;
      peak = Math.max(peak, running);
      await new Promise((resolve) => setTimeout(resolve, 5));
      running -= 1;
      return served(params);
    });
    const hydrator = session(client);
    const rows = Array.from({ length: BODY_HYDRATOR_MAX_ITEMS }, (_, entry) => row(entry));
    for (const item of rows) openRow(hydrator, item);
    await vi.advanceTimersByTimeAsync(LONG);

    expect(rows.filter((item) => hydrator.bodyFor(item) === undefined)).toEqual([]);
    expect(peak).toBe(1);
    const settled = reads.length;
    await vi.advanceTimersByTimeAsync(LONG);
    expect(reads).toHaveLength(settled);
  });

  test("sessions sharing a connection share its room, and every row is served", async () => {
    let running = 0;
    let peak = 0;
    const { client } = hub(async (params) => {
      running += 1;
      peak = Math.max(peak, running);
      await new Promise((resolve) => setTimeout(resolve, 5));
      running -= 1;
      return served(params);
    });
    const sessions = Array.from({ length: 3 * BODY_HYDRATOR_MAX_PER_CONNECTION }, (_, index) =>
      session(client, `ref_${index}`),
    );
    for (const hydrator of sessions) openRow(hydrator, row(1));
    await vi.advanceTimersByTimeAsync(LONG);
    expect(peak).toBe(BODY_HYDRATOR_MAX_PER_CONNECTION);
    expect(sessions.every((hydrator) => hydrator.bodyFor(row(1)) !== undefined)).toBe(true);
  });

  test("a reconnect asks at once, whatever pause was running", async () => {
    const { client, reads } = hub(served);
    const hydrator = session(client);
    client.emitStateChange("reconnecting");
    openRow(hydrator, row(1));
    await vi.advanceTimersByTimeAsync(LONG);
    expect(reads).toHaveLength(0);

    const back = performance.now();
    client.emitReady();
    await vi.advanceTimersByTimeAsync(0);
    expect(reads).toEqual([{ at: back, entries: [1] }]);
    expect(hydrator.bodyFor(row(1))?.text).toBe("BODY_1");
  });

  test("ends when the hub says it does not exist, until the row has a newer version", async () => {
    let exists = false;
    const { client, reads } = hub((params) =>
      exists
        ? { items: params.positions.map((position) => wireItem(position.entry, "NEW", { version: 9 })) }
        : { items: [], missingPositions: params.positions },
    );
    const hydrator = session(client);
    openRow(hydrator, row(1));
    await vi.advanceTimersByTimeAsync(LONG);
    hydrator.requestItems([row(1)], "overscan");
    client.emitReady();
    await vi.advanceTimersByTimeAsync(LONG);
    expect(reads).toHaveLength(1);
    expect(vi.getTimerCount()).toBe(0);

    exists = true;
    hydrator.requestItems([row(1, 9)], "disclosure", true);
    await vi.advanceTimersByTimeAsync(0);
    expect(hydrator.bodyFor(row(1, 9))?.text).toBe("NEW");
  });

  test("stays wanted when the hub answers with an older version than the row shows", async () => {
    let version = 2;
    const { client, reads } = hub((params) => ({
      items: params.positions.map((position) => wireItem(position.entry, `V${version}`, { version })),
    }));
    const hydrator = session(client);
    openRow(hydrator, row(1, 3));
    await vi.advanceTimersByTimeAsync(0);
    expect(hydrator.bodyFor(row(1, 3))).toBeUndefined();
    version = 3;
    await vi.advanceTimersByTimeAsync(BODY_HYDRATOR_RETRY_MS);
    expect(hydrator.bodyFor(row(1, 3))?.text).toBe("V3");
    expect(reads).toHaveLength(2);
  });

  test("a row closed while pending asks nothing more, and asks at once when reopened", async () => {
    const { client, reads } = hub(() => {
      throw new Error("hub away");
    });
    const hydrator = session(client);
    const close = openRow(hydrator, row(1));
    await vi.advanceTimersByTimeAsync(0);
    expect(vi.getTimerCount()).toBe(1);
    close();
    await vi.advanceTimersByTimeAsync(0);
    expect(vi.getTimerCount()).toBe(0);
    client.emitReady();
    await vi.advanceTimersByTimeAsync(LONG);
    expect(reads).toHaveLength(1);

    openRow(hydrator, row(1));
    await vi.advanceTimersByTimeAsync(0);
    expect(reads).toHaveLength(2);
  });

  test("a row closed while its read runs is not asked for again when that read fails", async () => {
    let fail: (reason: Error) => void = () => {};
    const { client, reads } = hub(
      () =>
        new Promise((_resolve, reject) => {
          fail = reject;
        }),
    );
    const hydrator = session(client);
    const close = openRow(hydrator, row(1));
    await vi.advanceTimersByTimeAsync(0);
    close();
    fail(new Error("hub away"));
    await vi.advanceTimersByTimeAsync(LONG);
    expect(reads).toHaveLength(1);
  });

  test("a row closed during its cache lookup never reaches the hub", async () => {
    const { client, reads } = hub(served);
    let finish: (found: Map<string, CachedItemBody>) => void = () => {};
    const port = fakePort({
      getBodies: () =>
        new Promise((resolve) => {
          finish = resolve;
        }),
    });
    const hydrator = new BodyHydrator({ client, incarnation: "inc_1", port, hubScope: "hub", cacheKey: "key" });
    open.push(hydrator);
    const close = openRow(hydrator, row(1));
    close();
    finish(new Map());
    await vi.advanceTimersByTimeAsync(LONG);
    expect(reads).toHaveLength(0);
  });

  test("a row open in two panes stays wanted when one of them closes it", async () => {
    let failing = true;
    const { client } = hub((params) => {
      if (failing) throw new Error("hub away");
      return served(params);
    });
    const hydrator = session(client);
    const closeFirst = openRow(hydrator, row(1));
    openRow(hydrator, row(1));
    await vi.advanceTimersByTimeAsync(0);
    closeFirst();
    failing = false;
    await vi.advanceTimersByTimeAsync(BODY_HYDRATOR_RETRY_MS);
    expect(hydrator.bodyFor(row(1))?.text).toBe("BODY_1");
  });

  test("closing the conversation leaves no timer, listener or read behind", async () => {
    const { client, reads } = hub(() => {
      throw new Error("hub away");
    });
    const before = client.listenerCount;
    const hydrator = session(client);
    openRow(hydrator, row(1));
    await vi.advanceTimersByTimeAsync(0);
    hydrator.close();
    expect(vi.getTimerCount()).toBe(0);
    expect(client.listenerCount).toBe(before);
    client.emitReady();
    await vi.advanceTimersByTimeAsync(LONG);
    expect(reads).toHaveLength(1);
  });
});

describe("normalizeItemToOutline", () => {
  test("keeps the omitted-text and identity-only markers on a bodyless skeleton", () => {
    const item = markItemIdentityOnly(markItemTextOmitted(bodyOf(wireItem(1, ""))));
    const outline = normalizeItemToOutline(item);

    expect(itemTextPresence(outline)).toBe("omitted");
    expect(itemIsIdentityOnly(outline)).toBe(true);
  });

  test("keeps a pruned command skeleton marked body-omitted", () => {
    const item = bodyOf(
      wireItem(1, "", {
        type: "commandExecution",
        toolName: "read_file",
        argumentsJson: "",
        output: "",
        bodyOmitted: true,
      }),
    );
    const outline = normalizeItemToOutline(item);

    expect(outline.bodyOmitted).toBe(true);
  });

  test("strips an oversized agent message to a 512-byte preview plus the first substantive line", () => {
    const text = `${"# Heading\n\n"}${"word ".repeat(4000)}`;
    const item = bodyOf(wireItem(1, text));
    const outline = normalizeItemToOutline(item);

    expect(outline.bodyOmitted).toBe(true);
    expect(outline.bodyBytes).toBe(new TextEncoder().encode(text).byteLength);
    expect(new TextEncoder().encode(outline.text).byteLength).toBeLessThanOrEqual(512);
    expect(outline.outlineMeta?.firstSubstantiveLine?.startsWith("word")).toBe(true);
    expect(item.text).toBe(text);
  });

  test("keeps the hub's first substantive line on an oversized agent message", () => {
    const text = `${"# Heading\n\n"}${"word ".repeat(4000)}`;
    const item = bodyOf(wireItem(1, text, { outlineMeta: { firstSubstantiveLine: "Hub's opening line." } }));
    const outline = normalizeItemToOutline(item);

    expect(outline.outlineMeta?.firstSubstantiveLine).toBe("Hub's opening line.");
  });

  test("keeps a complete inline command bodyOmitted false", () => {
    const item = bodyOf(
      wireItem(1, "", {
        type: "commandExecution",
        toolName: "read_file",
        argumentsJson: JSON.stringify({ path: "a.go" }),
        output: "small output",
      }),
    );
    const outline = normalizeItemToOutline(item);
    expect(outline.bodyOmitted).toBe(false);
    expect(outline.argumentsJSON).toBe(item.argumentsJSON);
    expect(outline.output).toBe(item.output);
  });

  test("strips oversized command arguments and output at the wire thresholds", () => {
    const args = JSON.stringify({ content: "x".repeat(3000) });
    const item = bodyOf(
      wireItem(1, "", {
        type: "commandExecution",
        toolName: "write_file",
        argumentsJson: args,
        output: "y".repeat(600),
      }),
    );
    const outline = normalizeItemToOutline(item);
    expect(outline.argumentsJSON).toBe("");
    expect(outline.output).toBe("");
    expect(outline.bodyOmitted).toBe(true);
    expect(item.argumentsJSON).toBe(args);
  });

  test("preserves a shell background receipt when stripping output", () => {
    const jobId = "job_03596RDbbLd3edN0mLdwAG_MVM479l0rYd5";
    const output = `${"working\n".repeat(100)}[running in background as ${jobId}]\n13132 bytes`;
    const item = bodyOf(
      wireItem(1, "", {
        type: "commandExecution",
        toolName: "shell",
        argumentsJson: JSON.stringify({ command: "sleep 100" }),
        output,
      }),
    );
    const outline = normalizeItemToOutline(item);

    expect(outline.output).toBe(`[running in background as ${jobId}]`);
    expect(outline.bodyOmitted).toBe(true);
    expect(outline.bodyBytes).toBe(new TextEncoder().encode(output).byteLength);
    expect(backgroundJobIdOf(outline)).toBe(jobId);
    expect(item.output).toBe(output);
  });

  test.each(["exec_command", "run_shell_command"])(
    "keeps only the bounded shell receipt for an on-demand %s outline",
    (toolName) => {
      const jobId = "job_prom_wait";
      const output =
        `waited\n[the foreground wait ended after 2s · read_transcript(transcript_ref="job:${jobId}") · ` +
        `completion arrives by notification — do not relaunch or poll · still running as ${jobId}]`;
      const item = bodyOf(
        wireItem(1, "", {
          type: "commandExecution",
          toolName,
          argumentsJson: JSON.stringify({ cmd: "sleep 100" }),
          output,
        }),
      );
      const outline = normalizeItemToOutline(item, "on-demand");

      expect(outline.output).toBe(`[still running as ${jobId}]`);
      expect(outline.argumentsJSON).toBe("");
      expect(outline.bodyOmitted).toBe(true);
      expect(backgroundJobIdOf(outline)).toBe(jobId);
    },
  );

  test("does not keep a receipt on a non-shell tool", () => {
    const output = `${"working\n".repeat(100)}[running in background as job_not_shell]`;
    const item = bodyOf(
      wireItem(1, "", {
        type: "commandExecution",
        toolName: "read_file",
        argumentsJson: JSON.stringify({ path: "a.go" }),
        output,
      }),
    );
    const outline = normalizeItemToOutline(item);

    expect(outline.output).toBe("");
    expect(outline.bodyOmitted).toBe(true);
  });

  test.each([
    { label: "a short path", path: "reports/status.html", beyondRawLimit: false },
    { label: "a long path beyond the raw limit", path: `${"reports/".repeat(300)}status.html`, beyondRawLimit: true },
  ])("keeps a completed HTML display descriptor with $label on an on-demand outline", ({ path, beyondRawLimit }) => {
    const displayID = "c".repeat(64);
    const descriptor = {
      version: 1,
      display_id: displayID,
      snapshot_ref: `html:${displayID}`,
      path,
      blob_oid: "d".repeat(40),
      size_bytes: 1024,
    };
    const item = bodyOf(
      wireItem(1, "", {
        type: "commandExecution",
        toolName: "display_html",
        status: "completed",
        argumentsJson: JSON.stringify({ path }),
        output: "published",
        raw: descriptor,
      }),
    );
    if (beyondRawLimit) {
      expect(new TextEncoder().encode(JSON.stringify(descriptor)).byteLength).toBeGreaterThan(2 << 10);
    }
    const outline = normalizeItemToOutline(item, "on-demand");

    expect(htmlDisplayID(outline)).toBe(displayID);
    expect(outline.raw).toEqual(beyondRawLimit ? { version: 1, display_id: displayID } : descriptor);
    expect(outline.argumentsJSON).toBe("");
    expect(outline.output).toBe("");
    if (beyondRawLimit) {
      const renorm = normalizeItemToOutline(outline, "on-demand");
      expect(htmlDisplayID(renorm)).toBe(displayID);
      expect(renorm.raw).toEqual({ version: 1, display_id: displayID });
    }
  });

  test("strips ordinary tool payloads on an on-demand outline", () => {
    const ordinary = bodyOf(
      wireItem(2, "", {
        type: "commandExecution",
        toolName: "read_file",
        status: "completed",
        argumentsJson: JSON.stringify({ path: "a.go" }),
        output: "file contents",
        raw: { result: "payload" },
      }),
    );
    const ordinaryOutline = normalizeItemToOutline(ordinary, "on-demand");
    expect(htmlDisplayID(ordinaryOutline)).toBeUndefined();
    expect(ordinaryOutline.raw).toBeUndefined();
    expect(ordinaryOutline.argumentsJSON).toBe("");
    expect(ordinaryOutline.output).toBe("");
    expect(ordinaryOutline.bodyOmitted).toBe(true);
  });

  test.each([
    ["pwd\necho done", "pwd"],
    [`${"x".repeat(118)}🦉`, "x".repeat(118)],
  ])("keeps only a bounded first command line when storing shell detail on demand", (cmd, target) => {
    const item = bodyOf(
      wireItem(1, "", { type: "commandExecution", toolName: "exec_command", argumentsJson: JSON.stringify({ cmd }) }),
    );
    const outline = normalizeItemToOutline(item, "on-demand");
    expect(outline.outlineMeta?.summaryTarget).toBe(target);
    expect(outline.argumentsJSON).toBe("");
  });

  test("keeps a use_skill companion doc distinct from the skill target", () => {
    const item = bodyOf(
      wireItem(1, "", {
        type: "commandExecution",
        toolName: "use_skill",
        argumentsJson: JSON.stringify({ skill_name: "using-code-mode", doc: "references/api-reference.md" }),
      }),
    );
    const outline = normalizeItemToOutline(item, "on-demand");
    expect(outline.outlineMeta).toMatchObject({
      summaryTarget: "using-code-mode",
      summaryDetail: "references/api-reference.md",
    });
  });

  test("keeps ask_user arguments up to its wider limit without inventing outline metadata", () => {
    const args = JSON.stringify({ questions: [{ header: "Pick", question: "Which?" }] });
    const item = bodyOf(wireItem(1, "", { type: "commandExecution", toolName: "ask_user", argumentsJson: args }));
    const outline = normalizeItemToOutline(item);
    expect(outline.argumentsJSON).toBe(args);
    expect(outline.bodyOmitted).toBe(false);
    expect(outline.outlineMeta).toBeUndefined();
  });

  test("empties oversized reasoning and keeps its thought metadata", () => {
    const text = "line\n".repeat(300);
    const item = bodyOf(wireItem(1, text, { type: "reasoning" }));
    const outline = normalizeItemToOutline(item);
    expect(outline.text).toBe("");
    expect(outline.reasoningSummaries).toEqual([]);
    expect(outline.bodyOmitted).toBe(true);
    expect(outline.outlineMeta?.thoughtCharCount).toBe(Array.from(text).length);
    expect(outline.outlineMeta?.thoughtPreview).toBe("line");
  });

  test("keeps hub thought metadata when a live reasoning outline is normalized", () => {
    const text = `Use ordinary_path_name here.\n${"x".repeat(600)}`;
    const item = bodyOf(
      wireItem(1, text, {
        type: "reasoning",
        outlineMeta: { thoughtCharCount: 4_000, thoughtPreview: "The hub's preview" },
      }),
    );
    const outline = normalizeItemToOutline(item);
    expect(outline.outlineMeta?.thoughtCharCount).toBe(4_000);
    expect(outline.outlineMeta?.thoughtPreview).toBe("The hub's preview");
  });

  test("live reasoning fallback preview keeps identifiers and clips with an ellipsis", () => {
    const text = `${"filler\n".repeat(80)}Use ordinary_path_name here. ${"x".repeat(150)}`;
    const outline = normalizeItemToOutline(bodyOf(wireItem(1, text, { type: "reasoning" })));
    expect(outline.outlineMeta?.thoughtPreview).toBe(`Use ordinary_path_name here. ${"x".repeat(91)}…`);
  });

  test("oversized agent message first substantive line keeps identifiers in plain Markdown", () => {
    const text = `- **Use** ordinary_path_name here. \`code\`\n${"word ".repeat(4000)}`;
    const outline = normalizeItemToOutline(bodyOf(wireItem(1, text)));
    expect(outline.outlineMeta?.firstSubstantiveLine).toBe("Use ordinary_path_name here. code");
  });

  test("keeps an oversized memory-context raw decodable with an empty content", () => {
    const raw = {
      memoryContext: {
        scope: "personal",
        state: "current",
        truncated: true,
        content: "index ".repeat(600),
      },
    };
    const item = bodyOf(wireItem(1, "section text", { type: "systemMessage", eventKind: "memory-context", raw }));
    const outline = normalizeItemToOutline(item);

    expect(outline.bodyOmitted).toBe(true);
    expect(outline.raw).toBeDefined();
    expect(parseMemoryContext(outline.raw)).toEqual({
      scope: "personal",
      state: "current",
      truncated: true,
      content: "",
    });
    expect(new TextEncoder().encode(JSON.stringify(outline.raw)).byteLength).toBeLessThanOrEqual(2 << 10);
  });

  test("preserves hub-attached watch records instead of rebuilding them from raw", () => {
    const watchRecords = [
      {
        id: "watch_1",
        state: "watching",
        source: "self",
        condition: "output_match: done",
        deliveries: 2,
      },
    ];
    const item = bodyOf(
      wireItem(1, "", {
        type: "commandExecution",
        toolName: "job_watch",
        argumentsJson: JSON.stringify({ action: "list" }),
        output: "{}",
        raw: { watches: [{ watch_id: "watch_1" }] },
        outlineMeta: { watchRecords },
      }),
    );
    const outline = normalizeItemToOutline(item);

    expect(outline.outlineMeta?.watchRecords).toEqual(watchRecords);
  });

  test("clears oversized notification steering text when the hub attached headers", () => {
    const text = `<job-notification job_id="job_1" status="completed" intent="Ship it">payload</job-notification>${"x".repeat(17000)}`;
    const item = bodyOf(
      wireItem(1, text, {
        type: "steering",
        outlineMeta: {
          routineNotification: true,
          notificationHeaders: [{ type: "job", title: "Ship it", tone: "success" }],
        },
      }),
    );
    const outline = normalizeItemToOutline(item);

    expect(outline.text).toBe("");
    expect(outline.bodyOmitted).toBe(true);
    expect(outline.bodyBytes).toBe(new TextEncoder().encode(text).byteLength);
    expect(outline.outlineMeta?.routineNotification).toBe(true);
    expect(outline.outlineMeta?.notificationHeaders).toEqual([{ type: "job", title: "Ship it", tone: "success" }]);
  });

  test("strips notification tag bodies from oversized non-header steering text", () => {
    const text = `<delegate-notification delegate_id="dlg_1">noise</delegate-notification>${"y".repeat(17000)}`;
    const item = bodyOf(wireItem(1, text, { type: "steering" }));
    const outline = normalizeItemToOutline(item);

    expect(outline.bodyOmitted).toBe(true);
    expect(new TextEncoder().encode(outline.text).byteLength).toBeLessThanOrEqual(512);
    expect(outline.text).not.toContain("delegate-notification");
    expect(outline.text.startsWith("y")).toBe(true);
  });

  test("promotes a legacy exit footer before stripping oversized command output", () => {
    const output = `${"line\n".repeat(200)}[exit 3]`;
    const item = bodyOf(wireItem(1, "", { type: "commandExecution", toolName: "shell", argumentsJson: "{}", output }));
    const outline = normalizeItemToOutline(item);

    expect(outline.exitCode).toBe(3);
    expect(outline.output).toBe("");
    expect(outline.bodyOmitted).toBe(true);
  });

  test("promotes a legacy exit footer only for shell commands", () => {
    const output = "file contents\n[exit 3]";
    const read = bodyOf(
      wireItem(2, "", { type: "commandExecution", toolName: "read_file", argumentsJson: "{}", output }),
    );

    expect(normalizeItemToOutline(read).exitCode).toBeUndefined();

    const explicit = bodyOf(
      wireItem(3, "", {
        type: "commandExecution",
        toolName: "read_file",
        argumentsJson: "{}",
        output,
        exitCode: 4,
      }),
    );
    expect(normalizeItemToOutline(explicit).exitCode).toBe(4);
  });

  test("layerHydratedItem preserves overlay-owned streaming output, status, and images on a running tool row", () => {
    const hydrator = new BodyHydrator({
      client: { threadHistoryItemsFetch: async () => ({ items: [] }) },
      incarnation: "inc-1",
    });
    const recordedBody = bodyOf(
      wireItem(1, "", {
        type: "commandExecution",
        toolName: "run_shell_command",
        callId: "call_1",
        argumentsJson: JSON.stringify({ command: "make test" }),
        output: "stale recorded output",
        status: "inProgress",
      }),
    );
    hydrator.remember([recordedBody]);
    const liveOverlayRow: ItemModel = {
      ...normalizeItemToOutline(recordedBody),
      overlayKey: "tool:call_1",
      output: "live streaming chunk 1\nchunk 2",
      status: "inProgress",
      outputImages: [{ src: "blob:live-frame", name: "live.png" }],
    };

    const layered = layerHydratedItem(liveOverlayRow, hydrator);
    expect(layered.argumentsJSON).toBe(JSON.stringify({ command: "make test" }));
    expect(layered.overlayKey).toBe("tool:call_1");
    expect(layered.output).toBe("live streaming chunk 1\nchunk 2");
    expect(layered.status).toBe("inProgress");
    expect(layered.outputImages).toEqual([{ src: "blob:live-frame", name: "live.png" }]);
    expect(layerHydratedItem(liveOverlayRow, hydrator)).toBe(layered);
    expect(layerHydratedItem(layered, hydrator)).toBe(layered);
    const update = { ...liveOverlayRow, output: "chunk 3" };
    expect(layerHydratedItem(update, hydrator).output).toBe(update.output);
  });

  test("layerHydratedItem keeps a running code cell's live phase raw", () => {
    const recordedBody = bodyOf(
      wireItem(1, "", {
        type: "commandExecution",
        toolName: "run_code",
        callId: "call_code",
        argumentsJson: JSON.stringify({ code: "const settled = 1;" }),
        output: "recorded output",
        status: "completed",
        raw: { code_call: { phases: [{ phase: "done" }] } },
      }),
    );
    const hydrator = new BodyHydrator({
      client: { threadHistoryItemsFetch: async () => ({ items: [] }) },
      incarnation: "inc-1",
    });
    hydrator.remember([recordedBody]);
    const liveRaw = { code_call: { phases: [{ phase: "scan" }] } };
    const liveOverlayRow: ItemModel = {
      ...normalizeItemToOutline(recordedBody),
      overlayKey: "tool:call_code",
      raw: liveRaw,
      output: "live streaming output",
      status: "inProgress",
    };

    const layered = layerHydratedItem(liveOverlayRow, hydrator);
    expect(layered.raw).toEqual(liveRaw);
    expect(layered.argumentsJSON).toBe(JSON.stringify({ code: "const settled = 1;" }));
    expect(layered.output).toBe("live streaming output");
    expect(layered.status).toBe("inProgress");
  });

  test("layerHydratedItem keeps a non-code overlay raw off the hydrated body", () => {
    const recordedRaw = { code_call: { phases: [{ phase: "done" }] } };
    const recordedBody = bodyOf(
      wireItem(1, "", {
        type: "commandExecution",
        toolName: "run_shell_command",
        callId: "call_shell",
        argumentsJson: JSON.stringify({ command: "make test" }),
        output: "recorded output",
        status: "completed",
        raw: recordedRaw,
      }),
    );
    const hydrator = new BodyHydrator({
      client: { threadHistoryItemsFetch: async () => ({ items: [] }) },
      incarnation: "inc-1",
    });
    hydrator.remember([recordedBody]);
    const liveOverlayRow: ItemModel = {
      ...normalizeItemToOutline(recordedBody),
      overlayKey: "tool:call_shell",
      raw: { code_call: { phases: [{ phase: "scan" }] } },
      output: "live streaming output",
      status: "inProgress",
    };

    const layered = layerHydratedItem(liveOverlayRow, hydrator);
    expect(layered.raw).toEqual(recordedRaw);
  });

  test("automatic body reads held by a typing landing run after release", async () => {
    const { hydrator, calls } = makeHydrator();
    hydrator.holdFetches();
    hydrator.request([{ position: at(1), transcriptKey: "tk1", version: 2 }]);
    expect(calls).toHaveLength(0);

    // The window expiring is not the reader acting: typing alone stays local.
    await vi.advanceTimersByTimeAsync(2000);
    expect(calls).toHaveLength(0);

    hydrator.releaseFetchHold();
    await vi.advanceTimersByTimeAsync(16);
    expect(calls).toHaveLength(1);
  });
});
