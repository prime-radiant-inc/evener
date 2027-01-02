import "fake-indexeddb/auto";
import type {
  ItemModel,
  OverlayItem,
  ThreadItem,
  ThreadModel,
  ThreadReadResponse,
  TurnModel,
} from "@evener/appwire-client";
import {
  ErrorTranscriptHistoryFailed,
  itemIsIdentityOnly,
  pruneBackgroundHistoryBodies,
  WireError,
  wireItemToModel,
} from "@evener/appwire-client";
import { deferred } from "@evener/appwire-client/testing/deferred";
import { nextMacrotask } from "@evener/appwire-client/testing/macrotask";
import { act, renderHook } from "@testing-library/react";
import { IDBFactory } from "fake-indexeddb";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { useTranscript } from "../panes/session/transcript/useTranscript";
import { connectReadyFakeClient } from "../testing/connectionTestUtils";
import { testThread } from "../threadTestUtils";
import { resetConnectionStoreForTests } from "./connection";
import { IndexedDBTranscriptCachePort } from "./indexedDBTranscriptCache";
import {
  captureOutlineHistory,
  flushLiveWrite,
  openCachedOutline,
  outlineCacheKey,
  outlineHydratorFor,
  outlineSessionForTests,
  prefetchOlderOutlineAtMidpoint,
  prefetchOlderOutlineChunk,
  setTranscriptCachePortForTests,
  settleOutlineWritesForTests,
} from "./outlineTranscriptSync";
import { holdNextTransaction } from "./testing/stalledIndexedDB";
import {
  acquireBackgroundThread,
  clearCachedSessions,
  installHydrationRetrySchedulerForTests,
  markCacheSessionsDeleted,
  putThreadModel,
  resetThreadsStoreForTests,
  threadsStore,
} from "./threads";
import {
  connectOutlineClient,
  emitHistory,
  emitOverlayDelta,
  emitOverlayReset,
  emitOverlayUpsert,
  flushUntil,
  HUB,
  heldHistory,
  INCARNATION,
  itemFixture,
  liveSession,
  metaFor,
  RecordingPort,
  resetOutlineTestEnv,
  responseFixture,
  seedCachedOutline,
  servedOutline,
  teardownOutlineTestEnv,
  turnFixture,
  turnsFromRows,
} from "./threads.outlineCacheTestUtils";

let REF = "";
let THREAD_ID = "";
let port: RecordingPort;

beforeEach(() => {
  ({ ref: REF, threadId: THREAD_ID, port } = resetOutlineTestEnv());
});

afterEach(() => {
  teardownOutlineTestEnv();
});

describe("cached outline reopen, repair, and persistence", () => {
  it("subscribes a background owner after painting a complete cached outline so live updates arrive", async () => {
    await seedCachedOutline(port, 40);

    const readGate = deferred<ThreadReadResponse>();
    const started = deferred<void>();
    const reads: Array<{ subscribe?: boolean; heldSnapshot?: { incarnation: string; length: number } }> = [];
    const client = connectOutlineClient((fake) => {
      fake.on("thread/read", (params) => {
        reads.push({ subscribe: params.subscribe, heldSnapshot: params.heldSnapshot });
        started.resolve();
        return readGate.promise;
      });
    });

    const lease = acquireBackgroundThread(REF);
    try {
      // The cached outline paints immediately while the subscribing confirmation read is still in flight.
      await started.promise;
      expect(threadsStore.getState().threads.get(REF)?.turns[0]?.items[0]?.text).toBe("cached hello");
      expect(reads).toHaveLength(1);
      expect(reads[0]).toMatchObject({ subscribe: true });
      expect(reads[0]?.heldSnapshot).toEqual({ incarnation: INCARNATION, length: 40 });

      readGate.resolve(
        responseFixture({
          response: { deltaOnly: true },
          snapshot: { incarnation: INCARNATION, length: 40 },
        }),
      );
      await lease.ready;

      emitHistory(client, {
        length: 41,
        items: [
          itemFixture({
            id: "item_live",
            turnId: "turn_1",
            position: { entry: 2, item: 0 },
            transcriptKey: "key_live",
            text: "live update",
          }),
        ],
      });
      const historyItem = threadsStore
        .getState()
        .threads.get(REF)
        ?.history?.turns.flatMap((turn) => turn.items)
        .find((item) => item.id === "item_live");
      expect(historyItem).toBeDefined();
      if (historyItem === undefined) throw new Error("missing live item");
      expect(historyItem.text).toBe("live update");
      expect(outlineHydratorFor(REF)?.bodyFor(historyItem)).toBeUndefined();
    } finally {
      await lease.release();
    }
  });

  it("applies a prefetched older outline page on loadOlderTurns without re-downloading it", async () => {
    const listCursors: string[] = [];
    connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          response: { olderCursor: "older-1" },
          turns: [
            turnFixture("turn_2", [
              itemFixture({ id: "item_2", turnId: "turn_2", position: { entry: 20, item: 0 }, text: "newer" }),
            ]),
          ],
        }),
      );
      client.on("thread/turns/list", (params) => {
        listCursors.push(String(params.cursor ?? ""));
        return {
          data: [
            turnFixture("turn_1", [
              itemFixture({
                id: "item_1",
                turnId: "turn_1",
                position: { entry: 10, item: 0 },
                text: "prefetched older",
              }),
            ]),
          ],
          bootGeneration: "1",
          epoch: 1,
          snapshot: { incarnation: INCARNATION, length: 40 },
        };
      });
    });

    await threadsStore.getState().ensureThread(REF);
    await prefetchOlderOutlineChunk(REF, "older-1");
    expect(listCursors).toEqual(["older-1"]);

    await threadsStore.getState().loadOlderTurns(REF);
    expect(listCursors).toEqual(["older-1"]);
    const texts = (threadsStore.getState().threads.get(REF)?.turns ?? []).flatMap((turn) =>
      turn.items.map((item) => item.text),
    );
    expect(texts).toContain("prefetched older");
  });

  async function seedColdTwoTabCache(
    indexedDB: IDBFactory,
    windowItem: ThreadItem,
    olderItem: ThreadItem,
    options: { retained?: "complete" | "deeper"; snapshotLength?: number } = {},
  ): Promise<IndexedDBTranscriptCachePort> {
    const firstTab = new IndexedDBTranscriptCachePort({ indexedDB });
    setTranscriptCachePortForTests(firstTab);
    connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          response: { olderCursor: "older-1" },
          turns: [turnFixture("turn_2", [windowItem])],
        }),
      );
      client.on("thread/turns/list", () => ({
        data: [turnFixture("turn_1", [olderItem])],
        ...(options.retained === "deeper" ? { nextCursor: "older-2" } : {}),
        bootGeneration: "1",
        epoch: 1,
        snapshot: { incarnation: INCARNATION, length: 40 },
      }));
    });
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    await prefetchOlderOutlineChunk(REF, "older-1");
    if (options.snapshotLength !== undefined && options.snapshotLength !== 40) {
      await firstTab.putOutline({
        hubScope: HUB,
        cacheKey: outlineCacheKey(HUB, REF, INCARNATION),
        mode: "delta",
        fence: await firstTab.readFence(HUB, [REF]),
        sourceAuthority: {
          bootGeneration: "1",
          epoch: 1,
          incarnation: INCARNATION,
          snapshotLength: options.snapshotLength,
        },
        baseSnapshotLength: 40,
        meta: {
          ...metaFor(outlineCacheKey(HUB, REF, INCARNATION), options.snapshotLength),
          outlineComplete: true,
          oldestOutlinePosition: olderItem.position,
        },
        items: [],
        turns: [],
      });
    }
    await settleOutlineWritesForTests();
    return firstTab;
  }

  it.each(["unchanged", "delta", "stale"] as const)("cold reopen holds the committed rows: %s", async (reply) => {
    const indexedDB = new IDBFactory();
    const row = (entry: number) =>
      itemFixture({ id: `item_${entry}`, turnId: entry === 3 ? "turn_1" : "turn_2", position: { entry, item: 0 } });
    const [older, latest, added] = [row(3), row(17), row(51)];
    const committed = { incarnation: INCARNATION, length: 40 };
    const { snapshot, ids } = {
      unchanged: { snapshot: committed, ids: [older.id, latest.id] },
      delta: { snapshot: { incarnation: INCARNATION, length: 88 }, ids: [older.id, latest.id, added.id] },
      stale: { snapshot: { incarnation: "other", length: 88 }, ids: [added.id] },
    }[reply];
    await seedColdTwoTabCache(indexedDB, latest, older, { retained: "deeper" });
    resetConnectionStoreForTests();
    resetThreadsStoreForTests();
    const disk = new IndexedDBTranscriptCachePort({ indexedDB });
    setTranscriptCachePortForTests(disk);
    const lookups = vi.spyOn(disk, "readOutlineWindow");
    const fullReads = vi.spyOn(disk, "getSessionByRef");
    const requests: Array<{ heldSnapshot?: unknown }> = [];
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", (params) => {
        requests.push(params);
        if (reply === "stale" && !params.heldSnapshot) return responseFixture({ turns: turnsFromRows([added]) });
        return responseFixture({
          snapshot,
          response: {
            deltaOnly: true,
            changes: { items: reply === "delta" ? [added] : [] },
          },
        });
      });
    });
    // Let IndexedDB finish before the grace timer, independent of host load.
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    try {
      await threadsStore.getState().ensureThread(REF);
    } finally {
      vi.useRealTimers();
    }
    await settleOutlineWritesForTests();
    expect(lookups).toHaveBeenCalledTimes(1);
    expect(fullReads).not.toHaveBeenCalled();
    expect(requests.map((r) => r.heldSnapshot)).toEqual(reply === "stale" ? [committed, undefined] : [committed]);
    const model = threadsStore.getState().threads.get(REF);
    expect(model?.turns.flatMap((turn) => turn.items.map((item) => item.id))).toEqual(ids);
    expect(model?.olderCursor).toBe(reply === "stale" ? undefined : "older-2");
    if (reply !== "unchanged") return;
    await threadsStore.getState().ensureThread(REF);
    expect(requests).toHaveLength(1);
    fake.emitStateChange("reconnecting");
    fake.emitReady();
    await nextMacrotask();
    expect(requests.map((r) => r.heldSnapshot)).toEqual([committed, committed]);
    expect(lookups).toHaveBeenCalledTimes(1);
  });

  it.each([
    { first: "cache", replacement: false, fallback: false, retained: "complete" },
    { first: "hub", replacement: false, fallback: false, retained: "complete" },
    { first: "hub+append", replacement: false, fallback: false, retained: "complete" },
    { first: "cache", replacement: false, fallback: false, retained: "deeper" },
    { first: "hub", replacement: false, fallback: false, retained: "deeper" },
    { first: "hub+append", replacement: false, fallback: false, retained: "deeper" },
    { first: "cache", replacement: false, fallback: true, retained: "complete" },
    { first: "cache", replacement: false, fallback: true, retained: "deeper" },
    { first: "cache", replacement: true, fallback: false, retained: "complete" },
    { first: "hub", replacement: true, fallback: false, retained: "complete" },
    { first: "cache", replacement: true, fallback: false, retained: "deeper" },
    { first: "hub", replacement: true, fallback: false, retained: "deeper" },
  ] as const)(
    "reopens older pages $first first, $retained cache, replacement $replacement, fallback $fallback",
    async (row) => {
      const { first, replacement, fallback, retained } = row;
      const indexedDB = new IDBFactory();
      const windowItem = itemFixture({
        id: "item_2",
        turnId: "turn_2",
        position: { entry: 20, item: 0 },
        text: "newer",
      });
      const olderItem = itemFixture({
        id: "item_1",
        turnId: "turn_1",
        position: { entry: 10, item: 0 },
        text: "older page",
      });
      const fallbackNewer = itemFixture({
        id: "item_3",
        turnId: "turn_3",
        position: { entry: 30, item: 0 },
        text: "fallback added",
      });
      const latest = responseFixture({
        response: { olderCursor: "older-1", servedFrom: "live-daemon", asOf: "2026-12-11T00:00:00Z" } as never,
        turns: [turnFixture("turn_2", [windowItem])],
      });
      const firstTab = await seedColdTwoTabCache(indexedDB, windowItem, olderItem, { retained });
      const seeded = (await firstTab.getSessionByRef(HUB, REF)).session;
      expect(seeded?.meta.oldestOutlinePosition).toEqual({ entry: 10, item: 0 });

      // A cold tab keeps only the disk contents. The hub serves the latest window.
      resetConnectionStoreForTests();
      resetThreadsStoreForTests();
      const disk = new IndexedDBTranscriptCachePort({ indexedDB });
      setTranscriptCachePortForTests(disk);
      const answer = deferred<ThreadReadResponse>();
      const readStarted = deferred<void>();
      const readParams: Array<{ heldSnapshot?: unknown }> = [];
      const fake = connectOutlineClient((client) => {
        if (fallback && retained === "deeper")
          client.on("thread/turns/list", () => ({
            data: [
              turnFixture("turn_0", [itemFixture({ id: "item_0", turnId: "turn_0", position: { entry: 1, item: 0 } })]),
            ],
            servedFrom: "saved-index",
            fallbackReason: "live-read-failed",
            asOf: "2026-12-11T00:00:00Z",
            bootGeneration: "daemonless",
            epoch: 1,
            snapshot: { incarnation: INCARNATION, length: 40 },
          }));
        client.on("thread/read", (params) => {
          readParams.push({ heldSnapshot: params.heldSnapshot });
          readStarted.resolve();
          return answer.promise;
        });
      });
      const hold = first !== "cache" ? holdNextTransaction(["cacheState", "refGenerations"], "readonly") : undefined;
      const append =
        first === "hub+append"
          ? [itemFixture({ id: "item_3", turnId: "turn_2", position: { entry: 40, item: 0 } })]
          : [];
      vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
      const reopening = threadsStore.getState().ensureThread(REF);
      try {
        if (hold) {
          await hold.reached;
          await vi.advanceTimersByTimeAsync(50);
        }
        await readStarted.promise;
        if (first === "cache") {
          const preview = threadsStore.getState().threads.get(REF);
          expect(preview?.turns.flatMap((turn) => turn.items.map((item) => item.id))).toContain(olderItem.id);
        }
        answer.resolve(
          fallback
            ? responseFixture({
                turns: [turnFixture("turn_2", [windowItem]), turnFixture("turn_3", [fallbackNewer])],
                response: {
                  olderCursor: "older-1",
                  servedFrom: "saved-index",
                  fallbackReason: "live-read-failed",
                  bootGeneration: "daemonless",
                  asOf: "2026-12-11T00:00:00Z",
                } as never,
              })
            : { ...latest, replacedHeldHistory: replacement },
        );
        await reopening;
        if (hold) expect(threadsStore.getState().threads.get(REF)?.olderCursor).toBe("older-1");
        if (append.length) emitHistory(fake, { length: 41, items: append });
      } finally {
        hold?.release();
        vi.useRealTimers();
      }
      await settleOutlineWritesForTests();
      if (append.length) await flushLiveWrite(liveSession());

      expect(readParams).toHaveLength(1);
      expect(readParams[0]?.heldSnapshot).toEqual(first === "cache" ? latest.snapshot : undefined);
      const visible = threadsStore.getState().threads.get(REF);
      const visibleIds = (visible?.turns ?? []).flatMap((turn) => turn.items.map((item) => item.id));
      const keepsVisibleOlder = first === "cache" && !replacement;
      const tailIds = [windowItem.id, ...append.map((item) => item.id)];
      const expectedCursor = replacement ? "older-1" : retained === "deeper" ? "older-2" : undefined;
      expect(visible?.status.type).not.toBe("");
      expect(visibleIds).toEqual(
        fallback
          ? [olderItem.id, windowItem.id, fallbackNewer.id]
          : keepsVisibleOlder
            ? [olderItem.id, ...tailIds]
            : tailIds,
      );
      expect(visible?.olderCursor).toBe(expectedCursor);
      expect(visible?.olderFrontier).toBe(expectedCursor ?? "none");
      if (fallback && retained === "deeper") {
        const { result, unmount } = renderHook(() => useTranscript(REF));
        if (!visible) throw new Error("missing saved history");
        await act(async () => {
          result.current.onVisiblePosition?.(olderItem.position, windowItem.position);
          prefetchOlderOutlineAtMidpoint(REF, visible, olderItem.position);
          await settleOutlineWritesForTests();
        });
        await act(() => result.current.loadOlder());
        const paged = result.current.model;
        unmount();
        expect(
          fake.calls.filter((call) => call.method === "thread/turns/list").map((call) => call.params),
        ).toMatchObject([{ itemsView: "full", before: olderItem.position }]);
        expect(paged?.turns.flatMap((turn) => turn.items.map((item) => item.id))).toEqual(["item_0", ...visibleIds]);
        expect(paged?.olderFrontier).toBe("none");
        await settleOutlineWritesForTests();
        expect((await disk.getSessionByRef(HUB, REF)).session?.items).toEqual(seeded?.items);
      }
      if (fallback) return;

      const reloaded = (await disk.getSessionByRef(HUB, REF)).session;
      const expectedComplete = !replacement && retained === "complete";
      const expected = replacement ? tailIds : [olderItem.id, ...tailIds];
      expect(reloaded?.meta.snapshotLength).toBe(40 + append.length);
      const offline = await openCachedOutline(undefined, REF);
      expect(reloaded?.items.map((row) => row.transcriptKey)).toEqual(expected);
      expect(reloaded?.meta.oldestOutlinePosition).toEqual(replacement ? windowItem.position : olderItem.position);
      expect(reloaded?.meta.cachedHeader?.olderCursor).toBe(expectedCursor);
      expect(reloaded?.meta.outlineComplete).toBe(expectedComplete);
      const offlineIds = (offline?.model?.history?.turns ?? []).flatMap((turn) => turn.items.map((item) => item.id));
      expect(offlineIds).toEqual(expected);
      expect(offline?.model?.olderCursor).toBe(expectedCursor);
      expect(offline?.model?.olderFrontier).toBe(expectedCursor ?? "none");
      expect(offline?.model?.history?.outlineComplete).toBe(expectedComplete);
      if (hold && !replacement) {
        const cursors: unknown[] = [];
        const oldest = itemFixture({ id: "item_0", turnId: "turn_0", position: { entry: 1, item: 0 } });
        fake.on("thread/turns/list", ({ cursor }) => {
          cursors.push(cursor);
          return {
            data: turnsFromRows([cursor === "older-1" ? olderItem : oldest]),
            ...(cursor === "older-1" && retained === "deeper" ? { nextCursor: "older-2" } : {}),
            bootGeneration: "1",
            epoch: 1,
            snapshot: { incarnation: INCARNATION, length: 40 + append.length },
          };
        });
        await threadsStore.getState().loadOlderTurns(REF);
        await threadsStore.getState().loadOlderTurns(REF);
        expect(cursors).toEqual(retained === "deeper" ? ["older-2"] : []);
        expect(threadsStore.getState().threads.get(REF)?.olderFrontier).toBe("none");
      }
    },
  );

  it.each([
    { control: "advanced-cut" as const },
    { control: "different-incarnation" as const },
    { control: "newer-epoch" as const },
    { control: "newer-boot" as const },
    { control: "shorter-authoritative" as const },
  ])("replaces cold painted older rows when the authoritative response diverges ($control)", async ({ control }) => {
    const indexedDB = new IDBFactory();
    const windowItem = itemFixture({ id: "item_2", turnId: "turn_2", position: { entry: 20, item: 0 }, text: "newer" });
    const olderItem = itemFixture({
      id: "item_1",
      turnId: "turn_1",
      position: { entry: 10, item: 0 },
      text: "older page",
    });
    await seedColdTwoTabCache(indexedDB, windowItem, olderItem, {
      ...(control === "shorter-authoritative" ? { snapshotLength: 50 } : {}),
    });

    resetConnectionStoreForTests();
    resetThreadsStoreForTests();
    setTranscriptCachePortForTests(new IndexedDBTranscriptCachePort({ indexedDB }));
    const answer = deferred<ThreadReadResponse>();
    connectOutlineClient((client) => {
      client.on("thread/read", () => answer.promise);
    });
    const reopening = threadsStore.getState().ensureThread(REF);
    await flushUntil(
      () =>
        threadsStore
          .getState()
          .threads.get(REF)
          ?.turns.some((turn) => turn.items.some((item) => item.id === olderItem.id)) === true,
      "cold older cached row to paint",
    );
    const replyByControl: Record<typeof control, ThreadReadResponse> = {
      "advanced-cut": responseFixture({
        turns: [turnFixture("turn_2", [windowItem])],
        snapshot: { incarnation: INCARNATION, length: 45 },
        response: { olderCursor: "older-1", servedFrom: "live-daemon", asOf: "2026-12-11T00:00:00Z" } as never,
      }),
      "different-incarnation": responseFixture({
        turns: [turnFixture("turn_2", [windowItem])],
        snapshot: { incarnation: "inc-2", length: 40 },
        response: { olderCursor: "older-1", servedFrom: "live-daemon" } as never,
      }),
      "newer-epoch": responseFixture({
        turns: [turnFixture("turn_2", [windowItem])],
        response: { olderCursor: "older-1", epoch: 2, servedFrom: "live-daemon" } as never,
      }),
      "newer-boot": responseFixture({
        turns: [turnFixture("turn_2", [windowItem])],
        response: { olderCursor: "older-1", bootGeneration: "2", servedFrom: "live-daemon" } as never,
      }),
      "shorter-authoritative": responseFixture({
        turns: [turnFixture("turn_2", [windowItem])],
        snapshot: { incarnation: INCARNATION, length: 40 },
        response: { olderCursor: "older-1", servedFrom: "live-daemon" } as never,
      }),
    };
    answer.resolve(replyByControl[control]);
    await reopening;

    const visible = threadsStore.getState().threads.get(REF);
    expect(visible?.status.type).not.toBe("");
    expect((visible?.turns ?? []).flatMap((turn) => turn.items.map((item) => item.id))).toEqual([windowItem.id]);
    expect(visible?.olderCursor).toBe("older-1");
    expect(visible?.olderFrontier).toBe("older-1");
  });

  it("drops painted cold cached older rows across Clear and deletion", async () => {
    const indexedDB = new IDBFactory();
    const windowItem = itemFixture({ id: "item_2", turnId: "turn_2", position: { entry: 20, item: 0 }, text: "newer" });
    const olderItem = itemFixture({ id: "item_1", turnId: "turn_1", position: { entry: 10, item: 0 }, text: "older" });
    await seedColdTwoTabCache(indexedDB, windowItem, olderItem);

    // Settings Clear while an open's cache lookup is in flight blocks painting older cached rows.
    resetConnectionStoreForTests();
    resetThreadsStoreForTests();
    setTranscriptCachePortForTests(new IndexedDBTranscriptCachePort({ indexedDB }));
    const parked = deferred<ThreadReadResponse>();
    connectOutlineClient((client) => {
      client.on("thread/read", () => parked.promise);
    });
    const hold = holdNextTransaction(["cacheState", "refGenerations"], "readonly");
    const opening = threadsStore.getState().ensureThread(REF);
    await hold.reached;
    const clearing = clearCachedSessions();
    hold.release();
    await clearing;
    parked.resolve(
      responseFixture({
        response: { olderCursor: "older-1", servedFrom: "live-daemon" } as never,
        turns: [turnFixture("turn_2", [windowItem])],
      }),
    );
    await opening;
    const afterClear = threadsStore.getState().threads.get(REF);
    expect((afterClear?.turns ?? []).flatMap((turn) => turn.items.map((item) => item.id))).toEqual([windowItem.id]);
    expect(afterClear?.olderCursor).toBe("older-1");
    expect(afterClear?.olderFrontier).toBe("older-1");

    // Deletion removes the visible model and ignores a late hub answer.
    resetConnectionStoreForTests();
    resetThreadsStoreForTests();
    const deletePort = new RecordingPort();
    setTranscriptCachePortForTests(deletePort);
    await seedCachedOutline(deletePort);
    const deleteRead = deferred<ThreadReadResponse>();
    connectOutlineClient((client) => {
      client.on("thread/read", () => deleteRead.promise);
    });
    const openingDelete = threadsStore.getState().ensureThread(REF);
    await flushUntil(() => threadsStore.getState().threads.get(REF)?.name === "Cached", "cached paint before delete");
    markCacheSessionsDeleted([REF]);
    expect(threadsStore.getState().deletedRefs.has(REF)).toBe(true);
    deleteRead.resolve(
      responseFixture({
        response: { olderCursor: "older-1", servedFrom: "live-daemon" } as never,
        turns: [turnFixture("turn_2", [windowItem])],
      }),
    );
    await openingDelete;
    const afterDelete = threadsStore.getState().threads.get(REF);
    expect(afterDelete?.turns.flatMap((turn) => turn.items.map((item) => item.id))).not.toContain(windowItem.id);
    expect(threadsStore.getState().deletedRefs.has(REF)).toBe(true);
    threadsStore.getState().releaseThread(REF);
    expect(threadsStore.getState().threads.has(REF)).toBe(false);
  });

  it("reuses a prefetched older page when only a newer live watermark prevented caching it", async () => {
    const listCursors: string[] = [];
    const olderOneGate = deferred<void>();
    const olderOneStarted = deferred<void>();
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          response: { olderCursor: "older-1" },
          turns: [
            turnFixture("turn_2", [
              itemFixture({ id: "item_2", turnId: "turn_2", position: { entry: 20, item: 0 }, text: "newer" }),
            ]),
          ],
        }),
      );
      client.on("thread/turns/list", async (params) => {
        const cursor = String(params.cursor ?? "");
        listCursors.push(cursor);
        if (cursor === "older-1") {
          olderOneStarted.resolve();
          await olderOneGate.promise;
          return {
            data: [
              turnFixture("turn_1", [
                itemFixture({
                  id: "item_1",
                  turnId: "turn_1",
                  position: { entry: 10, item: 0 },
                  text: "prefetched older 1",
                }),
              ]),
            ],
            nextCursor: "older-2",
            bootGeneration: "1",
            epoch: 1,
            snapshot: { incarnation: INCARNATION, length: 40 },
          };
        }
        return {
          data: [
            turnFixture("turn_0", [
              itemFixture({
                id: "item_0",
                turnId: "turn_0",
                position: { entry: 5, item: 0 },
                text: "prefetched older 2",
              }),
            ]),
          ],
          bootGeneration: "1",
          epoch: 1,
          snapshot: { incarnation: INCARNATION, length: 41 },
        };
      });
    });

    await threadsStore.getState().ensureThread(REF);
    const session = liveSession();

    // Start prefetching older-1 (stamped at length 40), then commit a live write at length 41 before it stores.
    const prefetchPromise = prefetchOlderOutlineChunk(REF, "older-1");
    await olderOneStarted.promise;
    emitHistory(fake, {
      length: 41,
      items: [
        itemFixture({
          id: "item_live",
          turnId: "turn_2",
          position: { entry: 21, item: 0 },
          transcriptKey: "key_live",
          text: "live output",
        }),
      ],
    });
    await flushLiveWrite(session as never);
    olderOneGate.resolve();
    const outcome = await prefetchPromise;
    expect(outcome).toBe("source-authority");

    // Durable cache freshness: older-1 is not prepended past watermark 41.
    const cachedAfterLive = await port.getSessionByRef(HUB, REF);
    expect(cachedAfterLive.session?.meta.snapshotLength).toBe(41);
    expect(cachedAfterLive.session?.meta.oldestOutlinePosition).toEqual({ entry: 20, item: 0 });

    // Scrolling into older-1 consumes the in-memory prefetched page without re-downloading older-1.
    await threadsStore.getState().loadOlderTurns(REF);
    expect(listCursors.filter((cursor) => cursor === "older-1")).toEqual(["older-1"]);
    const afterFirstScroll = (threadsStore.getState().threads.get(REF)?.turns ?? []).flatMap((turn) =>
      turn.items.map((item) => item.id),
    );
    expect(afterFirstScroll).toContain("item_1");
    await settleOutlineWritesForTests();

    // Follow-up prefetch of older-2 must not create a gap in durable storage by skipping unpersisted older-1.
    const cachedAfterSecondPrefetch = await port.getSessionByRef(HUB, REF);
    expect(cachedAfterSecondPrefetch.session?.meta.oldestOutlinePosition).toEqual({ entry: 20, item: 0 });

    // Scrolling into older-2 still applies without re-downloading older-2.
    await threadsStore.getState().loadOlderTurns(REF);
    expect(listCursors.filter((cursor) => cursor === "older-2")).toEqual(["older-2"]);
    const afterSecondScroll = (threadsStore.getState().threads.get(REF)?.turns ?? []).flatMap((turn) =>
      turn.items.map((item) => item.id),
    );
    expect(afterSecondScroll).toContain("item_0");
  });

  it("preserves the durable olderCursor on delta refresh after consuming an unpersisted prefetched page", async () => {
    const fake = connectOutlineClient((client) => {
      let readCount = 0;
      client.on("thread/read", () => {
        readCount += 1;
        if (readCount === 1) {
          return responseFixture({
            response: { olderCursor: "older-1" },
            turns: [
              turnFixture("turn_2", [
                itemFixture({ id: "item_2", turnId: "turn_2", position: { entry: 20, item: 0 }, text: "newer" }),
              ]),
            ],
          });
        }
        if (readCount === 2) {
          return responseFixture({
            turns: [],
            response: {
              deltaOnly: true,
              snapshot: { incarnation: INCARNATION, length: 42 },
              changes: {
                items: [
                  itemFixture({
                    id: "item_delta",
                    turnId: "turn_2",
                    position: { entry: 22, item: 0 },
                    transcriptKey: "key_delta",
                    text: "delta after scroll",
                  }),
                ],
              },
            },
          });
        }
        return servedOutline(port);
      });
      client.on("thread/turns/list", () => ({
        data: [
          turnFixture("turn_1", [
            itemFixture({
              id: "item_1",
              turnId: "turn_1",
              position: { entry: 10, item: 0 },
              text: "in-memory older 1",
            }),
          ]),
        ],
        nextCursor: "older-2",
        bootGeneration: "1",
        epoch: 1,
        snapshot: { incarnation: INCARNATION, length: 40 },
      }));
    });

    await threadsStore.getState().ensureThread(REF);
    const session = liveSession();

    // Advance durable watermark to 41 so prefetching older-1 at 40 stays in memory only.
    emitHistory(fake, {
      length: 41,
      items: [
        itemFixture({
          id: "item_live",
          turnId: "turn_2",
          position: { entry: 21, item: 0 },
          transcriptKey: "key_live",
          text: "live output",
        }),
      ],
    });
    await flushLiveWrite(session as never);
    expect(await prefetchOlderOutlineChunk(REF, "older-1")).toBe("source-authority");

    // Scrolling into older-1 advances the display model's olderCursor to older-2,
    // while durable storage still stops at entry 20 / older-1.
    await threadsStore.getState().loadOlderTurns(REF);
    expect(threadsStore.getState().threads.get(REF)?.olderCursor).toBe("older-2");
    await settleOutlineWritesForTests();

    // A delta refresh commits length 42 without overwriting cachedHeader.olderCursor with older-2.
    await threadsStore.getState().refreshThread(REF);
    await settleOutlineWritesForTests();
    const stored = await port.getSessionByRef(HUB, REF);
    expect(stored.session?.meta.snapshotLength).toBe(42);
    expect(stored.session?.meta.oldestOutlinePosition).toEqual({ entry: 20, item: 0 });
    expect(stored.session?.meta.cachedHeader?.olderCursor).toBe("older-1");

    // Reopening against an empty delta resumes paging at older-1 instead of skipping it.
    threadsStore.getState().releaseThread(REF);
    await settleOutlineWritesForTests();
    await threadsStore.getState().ensureThread(REF);
    expect(threadsStore.getState().threads.get(REF)?.olderCursor).toBe("older-1");
  });

  it("falls through to a fresh fetch when a retained prefetched page has since become stale", async () => {
    const listCursors: string[] = [];
    let pageLength = 40;
    let pageText = "stale prefetched older";
    const fake = connectOutlineClient((client) => {
      let readCount = 0;
      client.on("thread/read", () => {
        readCount += 1;
        if (readCount === 1) {
          return responseFixture({
            response: { olderCursor: "older-1" },
            turns: [
              turnFixture("turn_2", [
                itemFixture({ id: "item_2", turnId: "turn_2", position: { entry: 20, item: 0 }, text: "newer" }),
              ]),
            ],
          });
        }
        return responseFixture({
          turns: [],
          response: {
            deltaOnly: true,
            snapshot: { incarnation: INCARNATION, length: 45 },
            changes: {
              items: [
                itemFixture({
                  id: "item_fresh",
                  turnId: "turn_2",
                  position: { entry: 22, item: 0 },
                  transcriptKey: "key_fresh",
                  text: "after read",
                }),
              ],
            },
          },
        });
      });
      client.on("thread/turns/list", (params) => {
        listCursors.push(String(params.cursor ?? ""));
        return {
          data: [
            turnFixture("turn_1", [
              itemFixture({
                id: pageLength === 40 ? "item_stale" : "item_refetched",
                turnId: "turn_1",
                position: { entry: 10, item: 0 },
                text: pageText,
              }),
            ]),
          ],
          bootGeneration: "1",
          epoch: 1,
          snapshot: { incarnation: INCARNATION, length: pageLength },
        };
      });
    });

    await threadsStore.getState().ensureThread(REF);
    const session = liveSession();

    // Live update advances durable cache to 41 so the length-40 prefetch is retained in memory only.
    emitHistory(fake, {
      length: 41,
      items: [
        itemFixture({
          id: "item_live",
          turnId: "turn_2",
          position: { entry: 21, item: 0 },
          transcriptKey: "key_live",
          text: "live output",
        }),
      ],
    });
    await flushLiveWrite(session as never);
    expect(await prefetchOlderOutlineChunk(REF, "older-1")).toBe("source-authority");
    expect(listCursors).toEqual(["older-1"]);

    // A fresh delta latest-window read advances length to 45 and resets readLength,
    // making the retained length-40 prefetched page stale under pageDisposition.
    await threadsStore.getState().refreshThread(REF);
    expect(threadsStore.getState().threads.get(REF)?.history?.length).toBe(45);
    expect(threadsStore.getState().threads.get(REF)?.history?.readLength).toBeUndefined();

    pageLength = 45;
    pageText = "freshly fetched older";
    await threadsStore.getState().loadOlderTurns(REF);
    expect(listCursors).toEqual(["older-1", "older-1"]);
    const texts = (threadsStore.getState().threads.get(REF)?.turns ?? []).flatMap((turn) =>
      turn.items.map((item) => item.text),
    );
    expect(texts).toContain("freshly fetched older");
    expect(texts).not.toContain("stale prefetched older");
  });

  it("retires the outline session and body hydrator when the last owner releases the ref", async () => {
    connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          turns: [turnFixture("turn_0", [itemFixture({ id: "item_0", turnId: "turn_0", text: "saved" })])],
        }),
      );
    });

    await threadsStore.getState().ensureThread(REF);
    await threadsStore.getState().ensureThread(REF);
    const hydrator = outlineHydratorFor(REF);
    expect(hydrator).toBeDefined();

    // Releasing one of two holders keeps the shared hydrator alive.
    threadsStore.getState().releaseThread(REF);
    expect(outlineHydratorFor(REF)).toBe(hydrator);

    // Releasing the last holder retires the session and closes its hydrator.
    threadsStore.getState().releaseThread(REF);
    expect(outlineSessionForTests(REF)).toBeUndefined();
    expect(outlineHydratorFor(REF)).toBeUndefined();
  });

  it("preserves a running tool overlay when captureOutlineHistory normalizes the recorded row", async () => {
    connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          turns: [turnFixture("turn_0", [itemFixture({ id: "item_0", turnId: "turn_0" })])],
        }),
      );
    });
    await threadsStore.getState().ensureThread(REF);

    const bigArgs = JSON.stringify({ command: `echo ${"x".repeat(3000)}` });
    const recordedCall: ItemModel = {
      ...wireItemToModel(
        itemFixture({
          id: "cmd_1",
          turnId: "turn_1",
          type: "commandExecution",
          toolName: "run_shell_command",
          callId: "call_cmd_1",
          argumentsJson: bigArgs,
          output: "",
          status: "inProgress",
          position: { entry: 2, item: 0 },
          transcriptKey: "key_cmd_1",
          version: 1,
        }),
      ),
      transcriptKey: "key_cmd_1",
      version: 1,
    };
    const runningOverlay: OverlayItem = {
      key: "tool:call_cmd_1",
      kind: "tool",
      turnId: "turn_1",
      historyKey: "key_cmd_1",
      item: {
        id: "cmd_1",
        turnId: "turn_1",
        type: "commandExecution",
        toolName: "run_shell_command",
        callId: "call_cmd_1",
        output: "streaming stdout line 1\nline 2",
        status: "inProgress",
      } as ThreadItem,
    };
    const model = { ...testThread(REF), ref: REF, threadId: THREAD_ID } as unknown as ThreadModel;
    model.overlay = { [runningOverlay.key]: runningOverlay };
    heldHistory(model, 41, [{ id: "turn_1", status: "inProgress", items: [recordedCall] }]);
    model.turns = [
      {
        id: "turn_1",
        status: "inProgress",
        items: [{ ...recordedCall, output: "streaming stdout line 1\nline 2", overlayKey: runningOverlay.key }],
      } as never,
    ];

    const captured = captureOutlineHistory(REF, model, undefined, false);
    const displayItem = captured.turns[0]?.items[0];
    expect(displayItem?.overlayKey).toBe("tool:call_cmd_1");
    expect(displayItem?.output).toBe("streaming stdout line 1\nline 2");
    expect(displayItem?.status).toBe("inProgress");
    expect(captured.history?.turns[0]?.items[0]?.bodyOmitted).toBe(true);
  });

  it("does not install an ownerless outline session when an initial read resolves after the last pane closes", async () => {
    const readGate = deferred<ThreadReadResponse>();
    const readStarted = deferred<void>();
    connectOutlineClient((client) => {
      client.on("thread/read", () => {
        readStarted.resolve();
        return readGate.promise;
      });
    });

    const opening = threadsStore.getState().ensureThread(REF);
    await readStarted.promise;
    threadsStore.getState().releaseThread(REF);

    readGate.resolve(
      responseFixture({
        turns: [turnFixture("turn_0", [itemFixture({ id: "item_late", turnId: "turn_0", text: "late reply" })])],
      }),
    );
    await opening;
    await settleOutlineWritesForTests();

    expect(outlineSessionForTests(REF)).toBeUndefined();
    expect(outlineHydratorFor(REF)).toBeUndefined();
  });

  it("persists the advanced cursor on prepend and restores olderFrontier as none once complete", async () => {
    let pageCall = 0;
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          response: { olderCursor: "older-1" },
          turns: [
            turnFixture("turn_3", [
              itemFixture({ id: "item_3", turnId: "turn_3", position: { entry: 30, item: 0 }, text: "newest" }),
            ]),
          ],
        }),
      );
      client.on("thread/turns/list", () => {
        pageCall += 1;
        if (pageCall === 1) {
          return {
            data: [
              turnFixture("turn_2", [
                itemFixture({ id: "item_2", turnId: "turn_2", position: { entry: 20, item: 0 }, text: "middle" }),
              ]),
            ],
            nextCursor: "older-2",
            bootGeneration: "1",
            epoch: 1,
            snapshot: { incarnation: INCARNATION, length: 40 },
          };
        }
        return {
          data: [
            turnFixture("turn_1", [
              itemFixture({ id: "item_1", turnId: "turn_1", position: { entry: 10, item: 0 }, text: "oldest" }),
            ]),
          ],
          bootGeneration: "1",
          epoch: 1,
          snapshot: { incarnation: INCARNATION, length: 40 },
        };
      });
    });

    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();

    // First prepend advances the durable cursor from older-1 to older-2.
    await prefetchOlderOutlineChunk(REF, "older-1");
    await settleOutlineWritesForTests();
    const midOpen = await openCachedOutline(fake, REF);
    expect(midOpen?.model?.olderCursor).toBe("older-2");
    expect(midOpen?.model?.olderFrontier).toBe("older-2");

    // Final prepend exhausts history; reopen must mark the frontier exhausted, not unknown.
    await prefetchOlderOutlineChunk(REF, "older-2");
    await settleOutlineWritesForTests();
    const finalOpen = await openCachedOutline(fake, REF);
    expect(finalOpen?.session?.outlineComplete).toBe(true);
    expect(finalOpen?.model?.olderCursor).toBeUndefined();
    expect(finalOpen?.model?.olderFrontier).toBe("none");
  });

  it("restores a stripped >512 B outlined shell row on warm reopen over a background-pruned model", async () => {
    const shellOutline = wireItemToModel(
      itemFixture({
        id: "cmd_big",
        turnId: "turn_0",
        type: "commandExecution",
        toolName: "run_shell_command",
        callId: "call_big_shell",
        text: "",
        output: "",
        bodyOmitted: true,
        status: "completed",
        position: { entry: 1, item: 0 },
        transcriptKey: "key_big_shell",
        version: 1,
        outlineMeta: { toolSummary: "make test" } as never,
      }),
    );
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          turns: [
            turnFixture("turn_0", [
              itemFixture({
                id: "cmd_big",
                turnId: "turn_0",
                type: "commandExecution",
                toolName: "run_shell_command",
                callId: "call_big_shell",
                text: "",
                output: "",
                bodyOmitted: true,
                status: "completed",
                position: { entry: 1, item: 0 },
                transcriptKey: "key_big_shell",
                version: 1,
                outlineMeta: { toolSummary: "make test" } as never,
              }),
            ]),
          ],
        }),
      );
    });

    // Background owner warms the session; its slim outline row stays in memory.
    const bg = acquireBackgroundThread(REF);
    try {
      await bg.ready;
      await settleOutlineWritesForTests();
      const backgroundItem = threadsStore.getState().threads.get(REF)?.history?.turns[0]?.items[0];
      expect(backgroundItem).toBeDefined();
      if (backgroundItem === undefined) throw new Error("missing background shell item");
      expect(itemIsIdentityOnly(backgroundItem)).toBe(false);
      expect(backgroundItem.bodyOmitted).toBe(true);

      // A model pruned by an earlier background pass must still restore its
      // shell metadata from the durable outline on a foreground open.
      const current = threadsStore.getState().threads.get(REF);
      if (current === undefined) throw new Error("missing background model");
      putThreadModel(REF, pruneBackgroundHistoryBodies(current));

      // Opening from foreground reads once, then merges the cached outline's shell metadata.
      const readsBefore = fake.calls.filter((call) => call.method === "thread/read").length;
      await threadsStore.getState().ensureThread(REF);
      expect(fake.calls.filter((call) => call.method === "thread/read")).toHaveLength(readsBefore + 1);
      const restored = threadsStore.getState().threads.get(REF)?.turns[0]?.items[0];
      expect(restored).toBeDefined();
      if (restored === undefined) throw new Error("missing restored shell item");
      expect(itemIsIdentityOnly(restored)).toBe(false);
      expect(restored.toolName).toBe(shellOutline.toolName);
      expect(restored.status).toBe("completed");
      expect(restored.outlineMeta).toEqual(shellOutline.outlineMeta);
      threadsStore.getState().releaseThread(REF);
    } finally {
      await bg.release();
    }
  });

  it("queues full chat rows across a >64-item burst while resident bodies stay evictable", async () => {
    connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          turns: [turnFixture("turn_0", [itemFixture({ id: "item_0", turnId: "turn_0" })])],
        }),
      );
    });
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    const session = liveSession();

    const bigText = "burst payload ".repeat(2000);
    const burstItems: ItemModel[] = Array.from({ length: 70 }, (_, idx) => ({
      ...wireItemToModel(
        itemFixture({
          id: `burst_${idx}`,
          turnId: "turn_1",
          position: { entry: idx + 2, item: 0 },
          transcriptKey: `key_burst_${idx}`,
          text: bigText,
          version: 1,
        }),
      ),
      transcriptKey: `key_burst_${idx}`,
      version: 1,
    }));
    const model = { ...testThread(REF), ref: REF, threadId: THREAD_ID } as unknown as ThreadModel;
    model.turns = [{ id: "turn_1", items: burstItems } as never];
    heldHistory(model, 120, [{ id: "turn_1", items: burstItems }]);

    captureOutlineHistory(REF, model, undefined, true);

    // Pending durable rows keep the whole recorded chat; live bodies are not
    // pinned by a cache write.
    const queuedRow = session.pending.items.get("key_burst_0");
    expect(queuedRow?.text).toBe(bigText);
    expect(queuedRow?.bodyOmitted).not.toBe(true);
    expect(session.hydrator.isPinned("liveWrite", "key_burst_0")).toBe(false);
    const filler: ItemModel[] = Array.from({ length: 210 }, (_, idx) => ({
      ...wireItemToModel(
        itemFixture({
          id: `fill_${idx}`,
          turnId: "turn_2",
          position: { entry: idx + 200, item: 0 },
          transcriptKey: `key_fill_${idx}`,
          text: "short",
          version: 1,
        }),
      ),
      transcriptKey: `key_fill_${idx}`,
      version: 1,
    }));
    expect(session.hydrator.bodyFor({ transcriptKey: "key_burst_0", version: 1 })).toBeDefined();
    session.hydrator.remember(filler);
    expect(session.hydrator.bodyFor({ transcriptKey: "key_burst_0", version: 1 })).toBeUndefined();
    expect(session.hydrator.bodyFor({ transcriptKey: "key_burst_69", version: 1 })).toBeUndefined();
  });

  it("queues only a changed turn when a preserved sibling turn is unchanged", async () => {
    connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          turns: [turnFixture("turn_seed", [itemFixture({ id: "item_seed", turnId: "turn_seed" })])],
        }),
      );
    });
    await threadsStore.getState().ensureThread(REF);
    await settleOutlineWritesForTests();
    const session = liveSession();

    const previousTurns = ["turn_0", "turn_1", "turn_2"].map(
      (turnId, index) =>
        ({
          id: turnId,
          status: "completed",
          itemsView: "full",
          version: 1,
          items: [
            wireItemToModel(
              itemFixture({
                id: `item_${index}`,
                turnId,
                position: { entry: index + 1, item: 0 },
                transcriptKey: `key_${index}`,
                text: `body ${index}`,
                version: 1,
              }),
            ),
          ],
        }) as TurnModel,
    );
    const previous = { ...testThread(REF), ref: REF, threadId: THREAD_ID } as unknown as ThreadModel;
    previous.turns = previousTurns;
    previous.history = {
      bootGeneration: "1",
      epoch: 1,
      incarnation: INCARNATION,
      length: 40,
      appliedGeneration: 0,
      issuedGeneration: 0,
      deferredPages: [],
      turns: previousTurns,
    };

    const nextTurns = previousTurns.map((turn) => ({
      ...turn,
      items: turn.items.map((item) => ({ ...item })),
    }));
    nextTurns[1]!.version = 2;
    nextTurns[1]!.items[0]!.version = 2;
    nextTurns[1]!.items[0]!.text = "confirmed body";
    const next = {
      ...previous,
      turns: nextTurns,
      history: { ...previous.history, turns: nextTurns },
    } as ThreadModel;

    captureOutlineHistory(REF, next, previous, true);

    expect([...session.pending.turns.keys()]).toEqual(["turn_1"]);
    await flushLiveWrite(session);
    expect(port.outlines.at(-1)?.turns.map((turn) => turn.turnId)).toEqual(["turn_1"]);
  });

  it("keeps a background multi-page session's slim rows in memory and avoids heldSnapshot empty-delta when a pruned cache is missing", async () => {
    const readCalls: Array<{ heldSnapshot?: unknown }> = [];
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", (params) => {
        readCalls.push({ heldSnapshot: params.heldSnapshot });
        if (params.heldSnapshot !== undefined) {
          return responseFixture({
            response: { deltaOnly: true, olderCursor: "older-1" },
          });
        }
        return responseFixture({
          response: { olderCursor: "older-1" },
          turns: [
            turnFixture("turn_2", [
              itemFixture({
                id: "item_multi",
                turnId: "turn_2",
                position: { entry: 20, item: 0 },
                transcriptKey: "key_multi",
                text: "multi page body",
              }),
            ]),
          ],
        });
      });
    });

    // Background warms a multi-page session (outlineComplete=false) and keeps
    // its slim outline rows resident instead of pruning them to identity.
    const bg = acquireBackgroundThread(REF);
    try {
      await bg.ready;
      await settleOutlineWritesForTests();
      expect(outlineSessionForTests(REF)?.outlineComplete).toBe(false);
      const backgroundRows = threadsStore.getState().threads.get(REF)?.history?.turns[0]?.items[0];
      expect(backgroundRows && itemIsIdentityOnly(backgroundRows)).toBe(false);
      expect(backgroundRows?.text).toBe("multi page body");

      // Foreground promotion keeps those rows even though older pages remain.
      const readsBeforePromotion = readCalls.length;
      await threadsStore.getState().ensureThread(REF);
      expect(readCalls).toHaveLength(readsBeforePromotion);
      const restored = threadsStore.getState().threads.get(REF)?.turns[0]?.items[0];
      expect(restored?.text).toBe("multi page body");
      expect(restored && itemIsIdentityOnly(restored)).toBe(false);
      threadsStore.getState().releaseThread(REF);

      // Now re-prune in background and clear the cache: foreground open cannot
      // restore locally, so it must omit heldSnapshot and fetch a fresh window
      // instead of sending a heldSnapshot empty delta over pruned rows.
      const beforePrune = threadsStore.getState().threads.get(REF);
      if (beforePrune === undefined) throw new Error("missing restored model");
      putThreadModel(REF, pruneBackgroundHistoryBodies(beforePrune));
      await port.clear(HUB);
      const callsBefore = readCalls.length;
      await threadsStore.getState().ensureThread(REF);
      expect(readCalls.length).toBeGreaterThan(callsBefore);
      expect(readCalls[callsBefore]?.heldSnapshot).toBeUndefined();
      const refetched = threadsStore.getState().threads.get(REF)?.turns[0]?.items[0];
      expect(refetched?.text).toBe("multi page body");
      expect(fake.calls.some((call) => call.method === "thread/read")).toBe(true);
      threadsStore.getState().releaseThread(REF);
    } finally {
      await bg.release();
    }
  });

  it("normalizes heavy bodies in a background legacy session and re-reads its full window on foreground open", async () => {
    const fullLegacyText = "legacy full body ".repeat(1200);
    const readParams: Array<{ itemsView?: string; heldSnapshot?: unknown }> = [];
    connectReadyFakeClient((client) => {
      client.on("thread/read", (params) => {
        readParams.push({ itemsView: params.itemsView, heldSnapshot: params.heldSnapshot });
        return responseFixture({
          turns: [turnFixture("turn_0", [itemFixture({ id: "item_legacy", turnId: "turn_0", text: fullLegacyText })])],
        });
      });
    });

    const bg = acquireBackgroundThread(REF);
    try {
      await bg.ready;
      // A legacy background session keeps its row and only drops the heavy
      // body; it never becomes an identity-only shell.
      const normalized = threadsStore.getState().threads.get(REF)?.history?.turns[0]?.items[0];
      expect(normalized && itemIsIdentityOnly(normalized)).toBe(false);
      expect(normalized?.bodyOmitted).toBe(true);
      expect(normalized?.text).not.toBe(fullLegacyText);
      expect(normalized?.text.startsWith("legacy full body")).toBe(true);

      const readsBefore = readParams.length;
      await threadsStore.getState().ensureThread(REF);
      expect(readParams.length).toBe(readsBefore + 1);
      expect(readParams[readsBefore]?.itemsView).toBe("full");
      expect(readParams[readsBefore]?.heldSnapshot).toBeUndefined();
      expect(threadsStore.getState().threads.get(REF)?.turns[0]?.items[0]?.text).toBe(fullLegacyText);
      threadsStore.getState().releaseThread(REF);
    } finally {
      await bg.release();
    }
  });

  it("publishes a terminal history failure against a background-normalized legacy model", async () => {
    const fullLegacyText = "legacy full body ".repeat(1200);
    const readParams: Array<{ heldSnapshot?: unknown }> = [];
    let failing = false;
    connectReadyFakeClient((client) => {
      client.on("thread/read", (params) => {
        readParams.push({ heldSnapshot: params.heldSnapshot });
        if (failing) {
          throw new WireError("thread history failed", -32603, {
            evenerErrorInfo: ErrorTranscriptHistoryFailed,
          });
        }
        return responseFixture({
          turns: [turnFixture("turn_0", [itemFixture({ id: "item_legacy", turnId: "turn_0", text: fullLegacyText })])],
        });
      });
    });

    const bg = acquireBackgroundThread(REF);
    try {
      await bg.ready;
      const preview = threadsStore.getState().threads.get(REF)?.history?.turns[0]?.items[0];
      expect(preview?.bodyOmitted).toBe(true);
      expect(preview?.text.startsWith("legacy full body")).toBe(true);

      const retries: Array<() => void> = [];
      const restoreScheduler = installHydrationRetrySchedulerForTests((_attempt, retry) => {
        retries.push(retry);
        return () => {};
      });
      try {
        failing = true;
        const readsBefore = readParams.length;
        await threadsStore
          .getState()
          .refreshThread(REF)
          .catch(() => undefined);
        await nextMacrotask();
        // Flush anything the failed attempt re-armed; a settled failure has none.
        for (const retry of retries.splice(0)) retry();
        await nextMacrotask();

        expect(readParams.length).toBe(readsBefore + 1);
        expect(readParams[readsBefore]?.heldSnapshot).toBeUndefined();
        expect(retries).toHaveLength(0);
        const current = threadsStore.getState().threads.get(REF);
        expect(current?.history?.failed).toBeDefined();
        const shown = current?.turns[0]?.items[0];
        expect(shown?.bodyOmitted).toBe(true);
        expect(shown?.text.startsWith("legacy full body")).toBe(true);
      } finally {
        restoreScheduler();
      }
    } finally {
      await bg.release();
    }
  });

  it("proceeds with thread/read and hydrates omitted bodies when IndexedDB is unavailable", async () => {
    setTranscriptCachePortForTests(undefined);
    const savedIDB = globalThis.indexedDB;
    // Simulate a browser profile where IndexedDB is disabled.
    Object.defineProperty(globalThis, "indexedDB", { value: undefined, configurable: true });
    try {
      const fullText = `Full reply ${"body ".repeat(80)}hydrated without idb`;
      connectOutlineClient((client) => {
        client.on("thread/read", () =>
          responseFixture({
            turns: [
              turnFixture("turn_0", [
                itemFixture({
                  id: "item_omitted",
                  turnId: "turn_0",
                  text: "Preview",
                  bodyOmitted: true,
                  position: { entry: 1, item: 0 },
                  transcriptKey: "key_no_idb",
                  version: 1,
                }),
              ]),
            ],
          }),
        );
        client.on("evener/thread/history/items/fetch", () => ({
          items: [
            itemFixture({
              id: "item_omitted",
              turnId: "turn_0",
              text: fullText,
              position: { entry: 1, item: 0 },
              transcriptKey: "key_no_idb",
              version: 1,
            }),
          ],
        }));
      });

      await threadsStore.getState().ensureThread(REF);
      const item = threadsStore.getState().threads.get(REF)?.turns[0]?.items[0];
      expect(item?.id).toBe("item_omitted");
      const hydrator = outlineHydratorFor(REF);
      expect(hydrator).toBeDefined();
      const fetched = await hydrator?.ensureBody({
        position: { entry: 1, item: 0 },
        transcriptKey: "key_no_idb",
        version: 1,
      });
      expect(fetched?.text).toBe(fullText);
      threadsStore.getState().releaseThread(REF);
    } finally {
      Object.defineProperty(globalThis, "indexedDB", { value: savedIDB, configurable: true });
      setTranscriptCachePortForTests(port);
    }
  });

  it("reclaims unpinned hydrated bodies while keeping background rows and liveWrite pins when releasing to background-only", async () => {
    connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          turns: [
            turnFixture("turn_0", [
              itemFixture({
                id: "item_bg_prune",
                turnId: "turn_0",
                position: { entry: 1, item: 0 },
                transcriptKey: "key_bg_prune",
                text: "completed prose",
              }),
            ]),
          ],
        }),
      );
    });

    const bg = acquireBackgroundThread(REF);
    try {
      await bg.ready;
      await settleOutlineWritesForTests();
      await threadsStore.getState().ensureThread(REF);
      const hydrator = outlineHydratorFor(REF);
      expect(hydrator).toBeDefined();
      const evictableItem: ItemModel = {
        ...wireItemToModel(
          itemFixture({
            id: "item_evict",
            turnId: "turn_0",
            position: { entry: 2, item: 0 },
            transcriptKey: "key_evict",
            text: "evictable resident body",
          }),
        ),
        transcriptKey: "key_evict",
        version: 1,
      };
      const pinnedItem: ItemModel = {
        ...wireItemToModel(
          itemFixture({
            id: "item_pin",
            turnId: "turn_0",
            position: { entry: 3, item: 0 },
            transcriptKey: "key_pin",
            text: "pinned live write body",
          }),
        ),
        transcriptKey: "key_pin",
        version: 1,
      };
      hydrator?.remember([evictableItem]);
      hydrator?.remember([pinnedItem], { pin: "liveWrite" });

      // Closing the only foreground pane while the background lease stays active
      // keeps the background owner's outline rows (useThreadClaim.handoff.test.tsx)
      // while immediately reclaiming evictable hydrated bodies and preserving liveWrite pins.
      threadsStore.getState().releaseThread(REF);
      const historyItem = threadsStore.getState().threads.get(REF)?.history?.turns[0]?.items[0];
      expect(historyItem?.id).toBe("item_bg_prune");
      expect(outlineHydratorFor(REF)).toBe(hydrator);
      expect(hydrator?.bodyFor(evictableItem)).toBeUndefined();
      expect(hydrator?.bodyFor(pinnedItem)?.text).toBe("pinned live write body");
    } finally {
      await bg.release();
    }
  });

  it("re-seeds the durable outline cache and accepts live updates on a fresh foreground open after Settings Clear", async () => {
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", () =>
        responseFixture({
          turns: [
            turnFixture("turn_0", [
              itemFixture({
                id: "item_initial",
                turnId: "turn_0",
                position: { entry: 1, item: 0 },
                transcriptKey: "key_initial",
                text: "initial body",
              }),
            ]),
          ],
        }),
      );
    });

    const bg = acquireBackgroundThread(REF);
    try {
      await bg.ready;
      await settleOutlineWritesForTests();
      expect((await port.getSessionByRef(HUB, REF)).session).toBeDefined();

      // Clear cached sessions while the background lease holds the session.
      const cleared = await clearCachedSessions();
      expect(cleared.committed).toBe(true);
      expect((await port.getSessionByRef(HUB, REF)).session).toBeUndefined();

      // Fresh explicit foreground open lifts suppression and re-seeds the cache.
      await threadsStore.getState().ensureThread(REF);
      await settleOutlineWritesForTests();
      expect((await port.getSessionByRef(HUB, REF)).session).toBeDefined();
      expect(outlineSessionForTests(REF)?.paused).toBe(false);

      // Subsequent live updates persist into the rebuilt outline cache.
      emitHistory(fake, {
        length: 41,
        items: [
          itemFixture({
            id: "item_after_clear",
            turnId: "turn_1",
            position: { entry: 2, item: 0 },
            transcriptKey: "key_after_clear",
            text: "after clear update",
          }),
        ],
      });
      await flushLiveWrite(liveSession());
      await settleOutlineWritesForTests();
      const rebuilt = await port.getSessionByRef(HUB, REF);
      expect(rebuilt.session?.items.some((row) => row.transcriptKey === "key_after_clear")).toBe(true);
      threadsStore.getState().releaseThread(REF);
    } finally {
      await bg.release();
    }
  });

  it("performs only one cache lookup on cold foreground and unsubscribed background opens", async () => {
    await seedCachedOutline(port, 40);
    let lookups = 0;
    const origGet = port.getSessionByRef.bind(port);
    port.getSessionByRef = async (...args) => {
      lookups += 1;
      return origGet(...args);
    };
    connectOutlineClient((client) => {
      client.on("thread/read", () => responseFixture({ response: { deltaOnly: true } }));
    });

    // Cold foreground open looks up the durable outline once (inside readThreadHydration).
    await threadsStore.getState().ensureThread(REF);
    expect(lookups).toBe(1);
    threadsStore.getState().releaseThread(REF);

    // Cold unsubscribed background open also looks up the durable outline once.
    lookups = 0;
    const bg = acquireBackgroundThread(REF);
    try {
      await bg.ready;
      expect(lookups).toBe(1);
    } finally {
      await bg.release();
    }
  });

  it("opens offline outlines when client is omitted, gates on outline capability when a client is supplied, and restores live-confirmed pruned multi-page sessions with live fields intact", async () => {
    await seedCachedOutline(port, 40);
    const offlineOpen = await openCachedOutline(undefined, REF);
    expect(offlineOpen?.model?.name).toBe("Cached");
    expect(offlineOpen?.session?.client).toBeUndefined();
    expect(await openCachedOutline({ initializeResult: { features: {} } } as never, REF)).toBeUndefined();
    await port.clear(HUB);

    const skills = [
      {
        name: "preserved-skill",
        description: "kept across pruned restore",
        disableModelInvocation: false,
        userInvocable: true,
        available: true,
      },
    ];
    const readCalls: Array<{ heldSnapshot?: unknown }> = [];
    const cutGate = deferred<void>();
    let holdNextRead = false;
    let overlayAtCut: OverlayItem[] = [];
    const streamHello: OverlayItem = {
      key: "stream:1:agentMessage",
      kind: "stream",
      turnId: "turn_2",
      streamId: "1",
      item: itemFixture({ id: "stream_1", turnId: "turn_2", text: "Hello" }),
    };
    const noticeBg: OverlayItem = {
      key: "notice:bg",
      kind: "notice",
      turnId: "turn_2",
      item: itemFixture({ id: "notice:bg", turnId: "turn_2", type: "systemMessage", text: "withheld notice" }),
    };
    const streamReset: OverlayItem = {
      key: "stream:reset:agentMessage",
      kind: "stream",
      turnId: "turn_2",
      streamId: "reset",
      item: itemFixture({ id: "stream_reset", turnId: "turn_2", text: "discarded draft" }),
    };
    const streamRetry: OverlayItem = {
      key: "stream:retry:agentMessage",
      kind: "stream",
      turnId: "turn_2",
      streamId: "retry",
      item: itemFixture({ id: "stream_retry", turnId: "turn_2", text: "retry reply" }),
    };
    const fake = connectOutlineClient((client) => {
      client.on("thread/read", async (params) => {
        readCalls.push({ heldSnapshot: params.heldSnapshot });
        if (holdNextRead) {
          holdNextRead = false;
          await cutGate.promise;
        }
        const resp = responseFixture({
          response: { olderCursor: "older-cursor-1" },
          turns: [
            turnFixture("turn_2", [
              itemFixture({
                id: "item_long",
                turnId: "turn_2",
                position: { entry: 20, item: 0 },
                transcriptKey: "key_long",
                text: "long session row",
              }),
            ]),
          ],
        });
        resp.thread.evener.diagnostics = { skills };
        resp.thread.evener.capabilities.send = true;
        resp.overlay = overlayAtCut;
        return resp;
      });
    });

    const bg = acquireBackgroundThread(REF);
    try {
      await bg.ready;
      await settleOutlineWritesForTests();
      expect(outlineSessionForTests(REF)?.outlineComplete).toBe(false);
      const backgroundModel = threadsStore.getState().threads.get(REF);
      expect(
        backgroundModel?.history?.turns[0]?.items[0] && itemIsIdentityOnly(backgroundModel.history.turns[0].items[0]),
      ).toBe(false);

      // A model pruned by an earlier background pass still restores from the
      // durable outline on a foreground open, with live fields intact.
      if (backgroundModel === undefined) throw new Error("missing background model");
      putThreadModel(REF, pruneBackgroundHistoryBodies(backgroundModel));

      // Seed both a live streaming overlay and a notice before foreground open.
      emitOverlayUpsert(fake, noticeBg);
      emitOverlayUpsert(fake, streamHello);
      emitOverlayUpsert(fake, streamReset);
      await flushUntil(
        () =>
          threadsStore.getState().threads.get(REF)?.overlay?.["stream:1:agentMessage"]?.item.text === "Hello" &&
          threadsStore.getState().threads.get(REF)?.overlay?.["stream:reset:agentMessage"]?.item.text ===
            "discarded draft",
        "streaming overlay applied",
      );
      const outlineSession = outlineSessionForTests(REF);
      if (outlineSession === undefined) throw new Error("missing outline session");
      await flushLiveWrite(outlineSession);
      await settleOutlineWritesForTests();
      const storedOverlay = (await port.getSessionByRef(HUB, REF)).session?.meta.cachedHeader?.overlay;
      expect(storedOverlay?.["notice:bg"]?.item.id).toBe("notice:bg");
      expect(storedOverlay?.["stream:reset:agentMessage"]).toBeUndefined();
      expect(storedOverlay?.["stream:1:agentMessage"]).toBeUndefined();

      // Returning to the live-confirmed background-pruned session while an
      // overlay/delta arrives mid-lookup opens the cached history, keeps the
      // latest streamed delta, and restores withheld notices.
      const origGet = port.getSessionByRef.bind(port);
      const lookupGate = deferred<Awaited<ReturnType<typeof origGet>>>();
      let lookupStarted = false;
      port.getSessionByRef = async () => {
        lookupStarted = true;
        port.getSessionByRef = origGet;
        return lookupGate.promise;
      };
      const readsBefore = readCalls.length;
      holdNextRead = true;
      const opening = threadsStore.getState().ensureThread(REF);
      await flushUntil(() => lookupStarted, "pruned cache lookup started");
      emitOverlayDelta(fake, "stream:1:agentMessage", " world");
      emitOverlayReset(fake, "reset");
      emitOverlayUpsert(fake, streamRetry);
      // The read's cut answers after these frames, so the response carries the
      // streamed text and the retry slot the frames produced, and no reset slot.
      overlayAtCut = [{ ...streamHello, item: { ...streamHello.item, text: "Hello world" } }, noticeBg, streamRetry];
      cutGate.resolve();
      lookupGate.resolve(await origGet(HUB, REF));
      await opening;
      expect(readCalls).toHaveLength(readsBefore + 1);
      const restored = threadsStore.getState().threads.get(REF);
      const restoredLong = restored?.turns[0]?.items.find((item) => item.id === "item_long");
      expect(restoredLong?.text).toBe("long session row");
      expect(restoredLong && itemIsIdentityOnly(restoredLong)).toBe(false);
      expect(restored?.overlay?.["stream:reset:agentMessage"]).toBeUndefined();
      expect(restored?.overlay?.["stream:retry:agentMessage"]?.item.text).toBe("retry reply");
      expect(restored?.overlay?.["stream:1:agentMessage"]?.item.text).toBe("Hello world");
      expect(restored?.overlay?.["notice:bg"]?.item.id).toBe("notice:bg");
      emitOverlayDelta(fake, "stream:1:agentMessage", "!");
      await flushUntil(
        () =>
          threadsStore.getState().threads.get(REF)?.overlay?.["stream:1:agentMessage"]?.item.text === "Hello world!",
        "post-restore overlay delta",
      );
      expect(restored?.olderCursor).toBe("older-cursor-1");
      expect(restored?.olderFrontier).toBe("older-cursor-1");
      expect(restored?.skills).toEqual(skills);
      expect(restored?.capabilities.send).toBe(true);
      threadsStore.getState().releaseThread(REF);

      // When the live model's snapshot length diverges from the cached outline
      // while outlineComplete is false, a confirming read still runs.
      const current = threadsStore.getState().threads.get(REF);
      if (current?.history === undefined) throw new Error("missing model history");
      putThreadModel(
        REF,
        pruneBackgroundHistoryBodies({
          ...current,
          history: { ...current.history, length: current.history.length + 5 },
        }),
      );
      const readsBeforeMismatch = readCalls.length;
      await threadsStore.getState().ensureThread(REF);
      expect(readCalls.length).toBeGreaterThan(readsBeforeMismatch);
      threadsStore.getState().releaseThread(REF);
    } finally {
      await bg.release();
    }
  });
});
