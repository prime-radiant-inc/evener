import { versionedReadResponse as readResponse } from "./threadHydrationTestUtils";
import "fake-indexeddb/auto";
import { act, cleanup, renderHook } from "@testing-library/react";
import { IDBFactory, IDBKeyRange } from "fake-indexeddb";
import { afterEach, beforeEach, describe, expect, test, vi } from "vitest";
import { connectReadyFakeClient } from "../testing/connectionTestUtils";
import { resetConnectionStoreForTests } from "./connection";
import { IndexedDBTranscriptCachePort } from "./indexedDBTranscriptCache";
import { setTranscriptCachePortForTests } from "./outlineTranscriptSync";
import { resetThreadsStoreForTests, threadsStore, useThreadsStore } from "./threads";
import { appendFrameTime, FRAME_TIMES_MAX_ENTRIES, FRAME_TIMES_WINDOW_MS } from "./threadsErrors";

let cache: IndexedDBTranscriptCachePort;
beforeEach(() => {
  resetConnectionStoreForTests();
  resetThreadsStoreForTests();
  cache = new IndexedDBTranscriptCachePort({
    indexedDB: new IDBFactory(),
    keyRange: IDBKeyRange,
    databaseName: `foreground-frame-times-${crypto.randomUUID()}`,
  });
  setTranscriptCachePortForTests(cache);
});
afterEach(() => {
  cleanup();
  resetThreadsStoreForTests();
  cache.close();
  vi.restoreAllMocks();
});
const connectFakeClient = () => connectReadyFakeClient((fake) => fake.on("thread/unsubscribe", () => ({})));

async function flushUntil(done: () => boolean, maxTurns = 20): Promise<void> {
  for (let i = 0; i < maxTurns && !done(); i += 1) await Promise.resolve();
}

describe("useThreadsStore hook", () => {
  test("reflects store state and updates when the tracked threads map changes", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", (params) => readResponse("ref_a", {}, params.requestGeneration));

    const { result } = renderHook(() => useThreadsStore((s) => s.threads.has("ref_a")));
    expect(result.current).toBe(false);

    await act(async () => {
      await threadsStore.getState().ensureThread("ref_a");
    });

    expect(result.current).toBe(true);
  });
});

// appendFrameTime is the pure ring-buffer step behind the frameTimes
// tracking below: expiry (evict anything older than the 60s trace window
// widgets/cadence's own Cadence renders) and the 64-entry cap are both unit
// tested directly here, with no client/store machinery involved.
describe("appendFrameTime", () => {
  test("appends to an empty ring", () => {
    expect(appendFrameTime([], 1000)).toEqual([1000]);
  });

  test("appends after existing entries, preserving order", () => {
    expect(appendFrameTime([100, 200], 300)).toEqual([100, 200, 300]);
  });

  test("keeps an entry exactly at the 60s window boundary (matches Cadence's own age>WINDOW_MS exclusion)", () => {
    const now = 100_000;
    expect(appendFrameTime([now - FRAME_TIMES_WINDOW_MS], now)).toEqual([now - FRAME_TIMES_WINDOW_MS, now]);
  });

  test("evicts entries older than the 60s window relative to now", () => {
    const now = 100_000;
    const times = [now - FRAME_TIMES_WINDOW_MS - 1, now - 60_000, now - 1000];
    expect(appendFrameTime(times, now)).toEqual([now - 60_000, now - 1000, now]);
  });

  test("a full burst makes room without reading arrivals the cap excludes", () => {
    const now = 100_000;
    const times = Array.from({ length: FRAME_TIMES_MAX_ENTRIES }, (_, i) => now - (FRAME_TIMES_MAX_ENTRIES - i));
    const expected = [...times.slice(1), now];
    let oldestReads = 0;
    Object.defineProperty(times, 0, {
      get() {
        oldestReads++;
        return now - FRAME_TIMES_MAX_ENTRIES;
      },
    });
    expect(appendFrameTime(times, now)).toEqual(expected);
    expect(oldestReads).toBe(0);
  });

  test("an expired arrival inside a full burst leaves room for the first one", () => {
    const now = 100_000;
    const times = Array.from({ length: FRAME_TIMES_MAX_ENTRIES }, (_, i) => now - i);
    times[2] = now - FRAME_TIMES_WINDOW_MS - 1;
    const expected = [now, now - 1, ...times.slice(3), now];
    Object.freeze(times);
    expect(appendFrameTime(times, now)).toEqual(expected);
  });

  test("does not cap below 64 entries", () => {
    expect(appendFrameTime([1, 2, 3], 4)).toEqual([1, 2, 3, 4]);
  });

  test("unsorted input is accepted as-is (no re-sort) - Cadence's own contract already tolerates that", () => {
    expect(appendFrameTime([300, 100, 200], 400)).toEqual([300, 100, 200, 400]);
  });
});

describe("frameTimes tracking (threads store)", () => {
  test("starts with no entry for a freshly-hydrated ref - only live notifications populate it", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", (params) => readResponse("ref_a", {}, params.requestGeneration));
    await threadsStore.getState().ensureThread("ref_a");

    expect(threadsStore.getState().frameTimes.get("ref_a")).toBeUndefined();
  });

  test("appends the notification's own timestamp on every applied notification - not a fresh Date.now() read", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", (params) => readResponse("ref_a", {}, params.requestGeneration));
    await threadsStore.getState().ensureThread("ref_a");

    vi.spyOn(Date, "now").mockReturnValue(5_000_000);
    fake.emitNotification({
      method: "thread/status/changed",
      params: { threadId: "thr_ref_a", ref: "ref_a", status: { type: "active" } },
    });

    expect(threadsStore.getState().frameTimes.get("ref_a")).toEqual([5_000_000]);
  });

  test("accumulates across multiple applied notifications, in arrival order", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", (params) => readResponse("ref_a", {}, params.requestGeneration));
    await threadsStore.getState().ensureThread("ref_a");

    const dateNowSpy = vi.spyOn(Date, "now");
    for (const t of [1000, 2000, 3000]) {
      dateNowSpy.mockReturnValue(t);
      fake.emitNotification({
        method: "thread/status/changed",
        params: { threadId: "thr_ref_a", ref: "ref_a", status: { type: "active" } },
      });
    }

    expect(threadsStore.getState().frameTimes.get("ref_a")).toEqual([1000, 2000, 3000]);
  });

  test("a notification for an untracked ref creates no frameTimes entry", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", (params) => readResponse("ref_tracked", {}, params.requestGeneration));
    await threadsStore.getState().ensureThread("ref_tracked");

    fake.emitNotification({
      method: "thread/status/changed",
      params: { threadId: "thr_untracked", ref: "ref_untracked", status: { type: "active" } },
    });

    expect(threadsStore.getState().frameTimes.has("ref_untracked")).toBe(false);
  });

  test("a matched notification the reducer treats as a same-reference no-op does not append a frame time", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", (params) => readResponse("ref_a", {}, params.requestGeneration));
    await threadsStore.getState().ensureThread("ref_a");

    // An unrecognized method still carries a matching ref (passes
    // notificationTargetsThread) but falls through the reducer's `default:`
    // case, which returns the exact same model reference - handleNotification
    // must not treat that as "applied" for frameTimes purposes either.
    fake.emitUnknownNotification({ method: "totally/unknown", params: { ref: "ref_a" } });

    expect(threadsStore.getState().frameTimes.get("ref_a")).toBeUndefined();
  });

  test("a reconnect re-hydrate does not reset or otherwise touch existing frameTimes", async () => {
    const fake = connectFakeClient();
    fake.on("thread/read", (params) => readResponse("ref_a", {}, params.requestGeneration));
    await threadsStore.getState().ensureThread("ref_a");
    vi.spyOn(Date, "now").mockReturnValue(1000);
    fake.emitNotification({
      method: "thread/status/changed",
      params: { threadId: "thr_ref_a", ref: "ref_a", status: { type: "active" } },
    });
    expect(threadsStore.getState().frameTimes.get("ref_a")).toEqual([1000]);

    const hydrationsBefore = threadsStore.getState().hydrations.get("ref_a") ?? 0;
    fake.emitStateChange("reconnecting");
    fake.emitReady();
    await flushUntil(() => fake.calls.filter((c) => c.method === "thread/read").length > 1);
    await vi.waitFor(() => expect(threadsStore.getState().hydrations.get("ref_a")).toBe(hydrationsBefore + 1));

    expect(threadsStore.getState().frameTimes.get("ref_a")).toEqual([1000]);
  });
});
